//! Install the pinned native mbx binary on a local or SSH container host.

use std::io::Read;
use std::path::{Path, PathBuf};
use std::sync::atomic::{AtomicU64, Ordering};
use std::time::Duration;

use anyhow::{Context, Result, bail, ensure};
use sha2::{Digest, Sha256};

use super::super::cache_host::{CacheHost, HostPlatform};
use super::{MBX_VERSION, NativeMbx, probe_native_version};
use crate::targets::{self, CommandExecutor, CommandOutput, CommandSpec};
use mj_core::config::Machine;
use mj_core::state::{BuildCacheOff, BuildCachePreview};

const MBX_X86_64_SHA256: &str = "b523a9324d50fd434e355fc7a5af5f7155d62854dd6a5a74173d52655f168d45";
const MBX_AARCH64_SHA256: &str = "900844b980f9e3daf778d38a19046281cc35e07108a9c821befef6130846df1f";

const PROFILE_SCRIPT: &str = r#"set -eu
login_shell=
if command -v getent >/dev/null 2>&1 && command -v id >/dev/null 2>&1; then
    login_name=$(id -un 2>/dev/null || true)
    if [ -n "$login_name" ]; then
        login_shell=$(getent passwd "$login_name" 2>/dev/null | awk -F: 'NR == 1 { print $7; exit }' || true)
    fi
fi
[ -n "$login_shell" ] || login_shell=${SHELL:-sh}
shell_name=${login_shell##*/}
[ -n "$shell_name" ] || shell_name=sh
case "$shell_name" in
    zsh) profile=$HOME/.zprofile; shown='~/.zprofile'; shell_kind=posix ;;
    bash)
        if [ -e "$HOME/.bash_profile" ]; then
            profile=$HOME/.bash_profile; shown='~/.bash_profile'
        elif [ -e "$HOME/.bash_login" ]; then
            profile=$HOME/.bash_login; shown='~/.bash_login'
        else
            profile=$HOME/.profile; shown='~/.profile'
        fi
        shell_kind=posix
        ;;
    fish)
        config_home=${XDG_CONFIG_HOME:-$HOME/.config}
        case "$config_home" in /*) ;; *) config_home=$HOME/.config ;; esac
        config_home=${config_home%/}
        [ -n "$config_home" ] || config_home=/
        profile=$config_home/fish/conf.d/mbx.fish
        case "$profile" in
            "$HOME"/*) shown="~/${profile#"$HOME"/}" ;;
            *) shown=$profile ;;
        esac
        shell_kind=fish
        ;;
    *) profile=$HOME/.profile; shown='~/.profile'; shell_kind=unknown ;;
esac
binary_dir=$2
data_home=${XDG_DATA_HOME:-$HOME/.local/share}
case "$data_home" in /*) ;; *) data_home=$HOME/.local/share ;; esac
data_home=${data_home%/}
[ -n "$data_home" ] || data_home=/
shim_dir=$data_home/mbx/bin
action=$1
if [ "$action" = preview ]; then
    printf 'preview\n%s\n%s\n%s' "$shown" "$shell_kind" "$shim_dir"
    exit 0
fi
[ "$action" = update ] || { echo 'unknown profile action' >&2; exit 2; }
posix_block=$3
fish_block=$4
# Local callers hold this same host lock through Rust; SSH callers acquire it here.
lock=${5-"$HOME/.mbx.lock"}
if [ -n "$lock" ]; then
    exec 9>"$lock"
    flock -x 9
fi
if [ "$shell_kind" = fish ]; then block=$fish_block; else block=$posix_block; fi
existing=
if [ -e "$profile" ]; then
    # A sentinel preserves trailing newlines for exact owned-prefix comparisons.
    existing=$(cat -- "$profile" && printf '.')
    existing=${existing%.}
fi
start='# >>> mbx (added by Mjolnir) >>>'
end='# <<< mbx <<<'
# Inspect only the suffix after the last completed block.
trailing=${existing##*"$end"}
case "$trailing" in
    *"$start"*)
        fragment="$start${trailing#*"$start"}"
        prefix=${existing%"$fragment"}
        offset=$(printf '%s' "$prefix" | wc -c)
        line=$(printf '%s' "$prefix" | wc -l)
        line=$((line + 1))
        # Byte comparisons also handle a write interrupted halfway through a line.
        length=$(printf '%s' "$fragment" | wc -c)
        matched=$(printf '%s' "$fragment" | MBX_PROFILE_BLOCK="$block" MBX_PROFILE_LENGTH="$length" LC_ALL=C awk '
            { actual=actual $0 "\n" }
            END {
                actual=substr(actual, 1, ENVIRON["MBX_PROFILE_LENGTH"]+0)
                expected=ENVIRON["MBX_PROFILE_BLOCK"]
                n=length(actual); if (length(expected)<n) n=length(expected)
                for (i=1; i<=n && substr(actual,i,1)==substr(expected,i,1); i++) {}
                print i-1
            }')
        if [ "$matched" -ne "$length" ]; then
            first=$((offset + 1))
            last=$((offset + matched))
            printf '%s\n' "$profile: incomplete Mj block at line $line is followed by other content. Delete only bytes $first through $last (the incomplete Mj block prefix beginning with '$start'); preserve subsequent content, then run Install again." >&2
            exit 1
        fi
        # dd preserves the prefix and truncates in place at the seek offset,
        # following symlinks. No copy or rename can replace unrelated contents.
        if ! error=$(dd if=/dev/null of="$profile" bs=1 seek="$offset" 2>&1); then
            printf '%s\n' "repair $profile at line $line failed: $error" >&2
            exit 1
        fi
        existing=$prefix
        ;;
esac
case "$existing" in
    *"$block"*) status=unchanged ;;
    *)
        profile_dir=${profile%/*}
        mkdir -p -- "$profile_dir"
        # One append preserves user bytes and follows profile symlinks.
        block="
$block
"
        if ! printf '%s' "$block" >> "$profile"; then
            printf '%s\n' "append $profile failed with an I/O error; run Install again to repair the incomplete Mj block" >&2
            exit 1
        fi
        status=changed
        ;;
esac
printf '%s\n%s\n%s\n%s' "$status" "$shown" "$shell_kind" "$shim_dir"
"#;

static NEXT_TEMPORARY: AtomicU64 = AtomicU64::new(0);

/// Whether machine settings should offer an install or upgrade.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum MbxInstallKind {
    Install,
    Upgrade,
}

/// The verified result of an mbx installation.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct MbxInstallResult {
    pub program: PathBuf,
    pub version: String,
    pub profile_changed: bool,
    pub profile_file: String,
    pub profile_warning: Option<String>,
    pub manual_path_line: Option<String>,
    pub kind: MbxInstallKind,
}

#[derive(Debug, Clone, PartialEq, Eq)]
enum InstallDestination {
    Supported {
        program: PathBuf,
        kind: MbxInstallKind,
    },
    Unsupported {
        program: PathBuf,
    },
}

/// The login-profile change shown before and after installing mbx.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct MbxProfileDetails {
    pub file: String,
    pub warning: Option<String>,
    pub manual_path_line: Option<String>,
}

#[derive(Debug, Clone, PartialEq, Eq)]
struct ProfileSelection {
    file: String,
    shell_kind: String,
    shim_dir: PathBuf,
}

/// The install action to show for the current read-only cache preview.
pub fn install_kind(preview: &BuildCachePreview) -> Option<MbxInstallKind> {
    // A profile path is populated only when destination selection supports
    // installing or upgrading this host's mbx.
    preview.mbx_profile_file.as_ref()?;
    install_candidate_kind(preview)
}

pub fn install_candidate_kind(preview: &BuildCachePreview) -> Option<MbxInstallKind> {
    // The pinned release is a static Linux executable.
    if matches!(
        &preview.off_reason,
        Some(BuildCacheOff::UnsupportedPlatform(_))
    ) {
        return None;
    }
    match preview.native_mbx.as_deref() {
        None => Some(MbxInstallKind::Install),
        Some(version)
            if matches!(
                (semver::Version::parse(version), semver::Version::parse(MBX_VERSION)),
                (Ok(found), Ok(pinned)) if found > pinned
            ) =>
        {
            None
        }
        // A matching binary can still have interrupted setup/profile updates.
        // Keep the existing action available so rerunning always repairs them.
        Some(_) => Some(MbxInstallKind::Upgrade),
    }
}

/// A fully staged install. Dropping it removes unpublished files after executor teardown.
struct PreparedMbx {
    host: CacheHost,
    home: PathBuf,
    program: PathBuf,
    kind: MbxInstallKind,
    staged: Option<PathBuf>,
    ssh_shim_dir: Option<PathBuf>,
}

impl Drop for PreparedMbx {
    fn drop(&mut self) {
        if let Some(path) = &self.staged {
            if self.host.ssh().is_none() {
                if let Err(error) = std::fs::remove_file(path) {
                    tracing::warn!(%error, path = %path.display(), "remove staged mbx binary");
                }
            } else {
                cleanup_remote_staging(&self.host, path);
            }
        }
    }
}

/// Probe, fetch, verify and upload without publishing or holding handoff admission.
fn prepare_mbx(machine: &Machine, executor: &impl CommandExecutor) -> Result<PreparedMbx> {
    prepare_mbx_with(machine, executor, None, |triple| {
        pinned_linux_binary(triple, executor)
    })
}

/// Install from a standalone CLI operation without a daemon handoff owner.
pub fn install_mbx(machine: &Machine, executor: &impl CommandExecutor) -> Result<MbxInstallResult> {
    let prepared = prepare_mbx(machine, executor)?;
    prepared.publish(executor)
}

#[cfg(test)]
fn install_mbx_with(
    machine: &Machine,
    executor: &impl CommandExecutor,
    home_override: Option<&Path>,
    get_binary: impl FnOnce(&str) -> Result<PathBuf>,
) -> Result<MbxInstallResult> {
    prepare_mbx_with(machine, executor, home_override, get_binary)?.publish(executor)
}

fn prepare_mbx_with(
    machine: &Machine,
    executor: &impl CommandExecutor,
    home_override: Option<&Path>,
    get_binary: impl FnOnce(&str) -> Result<PathBuf>,
) -> Result<PreparedMbx> {
    let host = CacheHost::for_machine(machine)
        .context("this machine has no persistent container host where mbx can be installed")?;
    let (triple, home, existing, ssh_shim_dir) = if host.ssh().is_some() {
        let script = format!(
            r#"{}
probe platform uname -sm
probe arch uname -m
probe home sh -c 'set -e; cd -- "$HOME" && pwd -P; data_home=${{XDG_DATA_HOME:-$HOME/.local/share}}; case "$data_home" in /*) ;; *) data_home=$HOME/.local/share ;; esac; data_home=${{data_home%/}}; [ -n "$data_home" ] || data_home=/; printf "%s/mbx/bin\n" "$data_home"'
probe native sh -c {}
exit 0"#,
            mj_targets::targets::PROBE_HELPER_SH,
            shell_quote(super::NATIVE_VERSION_SCRIPT)
        );
        let command = host.shell_command(
            &script,
            "hel-mbx-discover",
            [],
            "discover the mbx installation host",
        );
        let output = checked(executor.execute(&command)?, &command)?;
        let probes = mj_targets::targets::parse_framed_probes(
            &output.stdout,
            mj_targets::targets::DEFAULT_PROBE_FRAMES,
        );
        let get = |key: &str| -> Result<&CommandOutput> {
            probes
                .get(key)
                .with_context(|| format!("missing mbx discovery probe {key}"))
        };
        let platform = get("platform")?;
        ensure!(
            platform.status == 0,
            "detect mbx host platform failed with status {}: {}",
            platform.status,
            String::from_utf8_lossy(&platform.stderr).trim()
        );
        ensure!(
            String::from_utf8_lossy(&platform.stdout).starts_with("Linux "),
            "mbx can only be installed on a Linux container host"
        );
        let arch = get("arch")?;
        ensure!(
            arch.status == 0,
            "detect mbx host architecture failed with status {}: {}",
            arch.status,
            String::from_utf8_lossy(&arch.stderr).trim()
        );
        let triple = match std::str::from_utf8(&arch.stdout)?.trim() {
            "x86_64" => "x86_64",
            "aarch64" => "aarch64",
            architecture => {
                bail!("no pinned static mbx release for Linux architecture {architecture:?}")
            }
        };
        let home_probe = get("home")?;
        ensure!(
            home_probe.status == 0,
            "resolve container host home failed with status {}: {}",
            home_probe.status,
            String::from_utf8_lossy(&home_probe.stderr).trim()
        );
        let home_stdout = std::str::from_utf8(&home_probe.stdout)?;
        let home = home_override
            .map(Path::to_path_buf)
            .unwrap_or(PathBuf::from(
                home_stdout
                    .lines()
                    .next()
                    .context("host home directory is empty")?,
            ));
        ensure!(
            mj_core::target_path::is_absolute(&home),
            "container host home is not an absolute path"
        );
        (
            triple,
            home,
            super::native_from_probe(get("native")?)?,
            Some(PathBuf::from(
                home_stdout
                    .lines()
                    .nth(1)
                    .context("host shim directory is empty")?,
            )),
        )
    } else {
        ensure!(
            host.platform(executor)? == HostPlatform::Linux,
            "mbx can only be installed on a Linux container host"
        );
        let triple = host_architecture(&host, executor)?;
        let home = match home_override {
            Some(home) => home.to_path_buf(),
            None => canonical_home(&host, executor)?,
        };

        check_cancelled(executor)?;
        let existing = probe_native_version(&host, executor)?;
        (triple, home, existing, None)
    };
    let (program, kind) = match destination(&home, existing.as_ref())? {
        InstallDestination::Supported { program, kind } => (program, kind),
        InstallDestination::Unsupported { program } => bail!(
            "mbx at {} is managed outside Mjolnir's install locations. Upgrade it with its package manager (for mise, run `mise upgrade`).",
            program.display()
        ),
    };
    ensure!(
        if host.ssh().is_some() {
            mj_core::target_path::is_absolute(&program)
        } else {
            program.is_absolute()
        },
        "the selected mbx destination is not absolute"
    );

    check_cancelled(executor)?;
    let binary = get_binary(triple)?;
    ensure!(
        binary.is_file(),
        "the verified mbx download is not a regular file"
    );
    check_cancelled(executor)?;
    let staged = stage_binary(&host, &home, &binary, &program, executor)?;
    Ok(PreparedMbx {
        host,
        home,
        program,
        kind,
        staged: Some(staged),
        ssh_shim_dir,
    })
}

impl PreparedMbx {
    /// Every Mj-owned mutation publishes a complete file; interruption is repaired by rerunning.
    fn publish(mut self, executor: &impl CommandExecutor) -> Result<MbxInstallResult> {
        let host = self.host.clone();
        let program = self.program.clone();
        let kind = self.kind;
        let staged = self
            .staged
            .as_ref()
            .context("mbx install has no staged binary")?;
        if let Some(shim_dir) = self.ssh_shim_dir.take() {
            let binary_dir = program
                .parent()
                .context("the selected mbx path has no parent directory")?;
            let script = format!(
                r#"{}
probe publish sh -c 'chmod -- 755 "$1" && mv -f -- "$1" "$2"' hel-mbx-publish {} {} || exit 0
probe setup {} setup --yes || exit 0
probe profile sh -c {} hel-mbx-profile update {} {} {} {} || exit 0
probe native sh -c {}
exit 0"#,
                mj_targets::targets::PROBE_HELPER_SH,
                shell_quote(&mj_core::target_path::text(staged)),
                shell_quote(&mj_core::target_path::text(&program)),
                shell_quote(&mj_core::target_path::text(&program)),
                shell_quote(PROFILE_SCRIPT),
                shell_quote(&mj_core::target_path::text(binary_dir)),
                shell_quote(&posix_profile_block(binary_dir, &shim_dir)),
                shell_quote(&fish_profile_block(binary_dir, &shim_dir)),
                shell_quote(&mj_core::target_path::text(&mj_core::target_path::join(
                    &self.home,
                    Path::new(".mbx.lock"),
                ))),
                shell_quote(super::NATIVE_VERSION_SCRIPT)
            );
            let command = host.shell_command(
                &script,
                "hel-mbx-install",
                [],
                "publish and configure the pinned mbx binary",
            );
            let output = checked(executor.execute(&command)?, &command)?;
            let probes = mj_targets::targets::parse_framed_probes(
                &output.stdout,
                mj_targets::targets::DEFAULT_PROBE_FRAMES,
            );
            let published = probes
                .get("publish")
                .context("mbx publish step returned no result")?;
            checked(published.clone(), &command)?;
            self.staged = None;
            for (key, purpose) in [
                ("setup", "run mbx setup"),
                (
                    "profile",
                    "add the mbx PATH block to the container host login profile",
                ),
            ] {
                let step = probes
                    .get(key)
                    .with_context(|| format!("{purpose} returned no result"))?;
                ensure!(
                    step.status == 0,
                    "{purpose} failed with status {}: {}",
                    step.status,
                    String::from_utf8_lossy(&step.stderr)
                );
            }
            let profile = &probes["profile"];
            let text = std::str::from_utf8(&profile.stdout)?;
            let mut lines = text.lines().map(str::to_owned);
            let status = lines.next().context("profile update returned no result")?;
            ensure!(
                matches!(status.as_str(), "changed" | "unchanged"),
                "profile update returned an unexpected result: {status:?}"
            );
            let profile = profile_details(&selection_from_lines(&mut lines)?, binary_dir);
            let verified = super::native_from_probe(
                probes
                    .get("native")
                    .context("mbx verification returned no result")?,
            )?
            .context("mbx was not found after installation")?;
            ensure!(
                verified.program == program,
                "mbx verification found {} instead of the installed path {}",
                verified.program.display(),
                program.display()
            );
            ensure!(
                verified.version == MBX_VERSION,
                "installed mbx reported version {}, expected {MBX_VERSION}",
                verified.version
            );
            return Ok(MbxInstallResult {
                program,
                version: verified.version,
                profile_changed: status == "changed",
                profile_file: profile.file,
                profile_warning: profile.warning,
                manual_path_line: profile.manual_path_line,
                kind,
            });
        }
        let command = host.shell_command(
            r#"chmod -- 755 "$1" && mv -f -- "$1" "$2""#,
            "hel-mbx-install-publish",
            [
                mj_core::target_path::text(staged),
                mj_core::target_path::text(&program),
            ],
            "publish the mbx binary atomically on the SSH host",
        );
        if host.ssh().is_none() {
            set_executable(staged)?;
            std::fs::rename(staged, &program).context("publish staged mbx binary")?;
        } else {
            checked(executor.execute(&command)?, &command)?;
        }
        self.staged = None;
        check_cancelled(executor)?;
        run_setup(&host, &program, executor)?;
        let (profile_changed, profile) = update_profile(&host, &self.home, &program, executor)?;

        check_cancelled(executor)?;
        let verified = probe_native_version(&host, executor)?
            .context("mbx was not found after installation")?;
        ensure!(
            verified.program == program,
            "mbx verification found {} instead of the installed path {}",
            verified.program.display(),
            program.display()
        );
        ensure!(
            verified.version == MBX_VERSION,
            "installed mbx reported version {}, expected {MBX_VERSION}",
            verified.version
        );
        Ok(MbxInstallResult {
            program: program.clone(),
            version: verified.version,
            profile_changed,
            profile_file: profile.file,
            profile_warning: profile.warning,
            manual_path_line: profile.manual_path_line,
            kind,
        })
    }
}

fn canonical_home(host: &CacheHost, executor: &impl CommandExecutor) -> Result<PathBuf> {
    let home = host.home(executor)?;
    let command = host.shell_command(
        r#"cd -- "$1" && pwd -P"#,
        "hel-mbx-home",
        [mj_core::target_path::text(&home)],
        "resolve the container host's physical home directory",
    );
    let output = checked(executor.execute(&command)?, &command)?;
    let text = String::from_utf8(output.stdout).context("host home directory is not UTF-8")?;
    let home = PathBuf::from(text.trim());
    ensure!(
        if host.ssh().is_some() {
            mj_core::target_path::is_absolute(&home)
        } else {
            home.is_absolute()
        },
        "container host home is not an absolute path"
    );
    Ok(home)
}

fn host_architecture(host: &CacheHost, executor: &impl CommandExecutor) -> Result<&'static str> {
    let command = host.command(
        vec!["uname".into(), "-m".into()],
        "detect mbx host architecture",
    );
    let output = checked(executor.execute(&command)?, &command)?;
    let architecture = std::str::from_utf8(&output.stdout)
        .context("decode mbx host architecture")?
        .trim();
    match architecture {
        "x86_64" => Ok("x86_64"),
        "aarch64" => Ok("aarch64"),
        _ => bail!("no pinned static mbx release for Linux architecture {architecture:?}"),
    }
}

fn destination(home: &Path, existing: Option<&NativeMbx>) -> Result<InstallDestination> {
    let Some(existing) = existing else {
        return Ok(InstallDestination::Supported {
            program: mj_core::target_path::join(home, Path::new(".local/bin/mbx")),
            kind: MbxInstallKind::Install,
        });
    };
    ensure!(
        mj_core::target_path::is_absolute(&existing.program),
        "native mbx probe returned a non-absolute path"
    );
    let allowed = [
        mj_core::target_path::join(home, Path::new(".local/bin")),
        mj_core::target_path::join(home, Path::new(".cargo/bin")),
    ];
    if allowed
        .iter()
        .any(|directory| existing.program.strip_prefix(directory).is_ok())
    {
        return Ok(InstallDestination::Supported {
            program: existing.program.clone(),
            kind: MbxInstallKind::Upgrade,
        });
    }
    Ok(InstallDestination::Unsupported {
        program: existing.program.clone(),
    })
}

fn stage_binary(
    host: &CacheHost,
    home: &Path,
    binary: &Path,
    program: &Path,
    executor: &impl CommandExecutor,
) -> Result<PathBuf> {
    let parent = program
        .parent()
        .context("the selected mbx path has no parent directory")?;
    if host.ssh().is_none() {
        std::fs::create_dir_all(parent)
            .with_context(|| format!("create mbx install directory {}", parent.display()))?;
        let mut temporary = tempfile::NamedTempFile::new_in(parent)
            .with_context(|| format!("create temporary mbx binary in {}", parent.display()))?;
        let mut source = std::fs::File::open(binary)
            .with_context(|| format!("open downloaded mbx binary {}", binary.display()))?;
        std::io::copy(&mut source, temporary.as_file_mut())
            .context("copy downloaded mbx binary into the install directory")?;
        check_cancelled(executor)?;
        temporary.as_file_mut().sync_all()?;
        set_executable(temporary.path())?;
        return temporary
            .keep()
            .map(|(_, path)| path)
            .map_err(|error| error.error)
            .context("retain staged mbx binary");
    }

    let sequence = NEXT_TEMPORARY.fetch_add(1, Ordering::Relaxed);
    let temporary = mj_core::target_path::join(
        parent,
        Path::new(&format!(
            ".mbx.mjolnir-{}-{sequence}.tmp",
            std::process::id()
        )),
    );
    temporary
        .strip_prefix(home)
        .context("mbx install directory is outside the SSH host home")?;
    let ssh = host.ssh().expect("the SSH host was checked");
    let upload = targets::ssh_command_owned(
        mj_core::targets::SshTrafficClass::Bulk,
        ssh,
        vec![
            "sh".into(),
            "-c".into(),
            "mkdir -p -- \"$1\" && cat > \"$2\"".into(),
            "hel-mbx-stage".into(),
            mj_core::target_path::text(parent),
            mj_core::target_path::text(&temporary),
        ],
    )
    .purpose("upload the pinned mbx binary to the SSH host")
    .gzip_ssh_stdin();
    let mut file = std::fs::File::open(binary)?;
    if let Err(error) = executor
        .execute_with_stdin(&upload, &mut file)
        .and_then(|output| checked(output, &upload))
    {
        cleanup_remote_staging(host, &temporary);
        return Err(error);
    }
    if let Err(error) = check_cancelled(executor) {
        cleanup_remote_staging(host, &temporary);
        return Err(error);
    }
    Ok(temporary)
}

fn cleanup_remote_staging(host: &CacheHost, path: &Path) {
    // Use the executor's existing 15-second cleanup bound, independent of the cancelled request.
    let cleanup = targets::CancellableProcessExecutor::new(std::sync::Arc::new(
        std::sync::atomic::AtomicBool::new(false),
    ));
    remove_remote_temporary(host, path, &cleanup);
}

fn remove_remote_temporary(host: &CacheHost, path: &Path, executor: &impl CommandExecutor) {
    let command = host.command(
        vec![
            "rm".into(),
            "-f".into(),
            "--".into(),
            mj_core::target_path::text(path),
        ],
        "remove partial mbx install upload",
    );
    match executor.execute_cleanup(&command) {
        Ok(output) if output.status == 0 => {}
        Ok(output) => tracing::warn!(
            status = output.status,
            "could not remove a partial mbx installation upload: {}",
            String::from_utf8_lossy(&output.stderr).trim()
        ),
        Err(error) => {
            tracing::warn!("could not remove a partial mbx installation upload: {error:#}")
        }
    }
}

#[cfg(unix)]
fn set_executable(path: &Path) -> Result<()> {
    use std::os::unix::fs::PermissionsExt;
    std::fs::set_permissions(path, std::fs::Permissions::from_mode(0o755))
        .context("make downloaded mbx executable")
}

#[cfg(not(unix))]
fn set_executable(_path: &Path) -> Result<()> {
    Ok(())
}

fn run_setup(host: &CacheHost, program: &Path, executor: &impl CommandExecutor) -> Result<()> {
    // Pre-existing mbx 1.30.0 defect: setup.rs:275–278 calls util.rs:125–141 to
    // rename the cargo launcher before setting its executable bit. Daemon handoff
    // and disconnect add ways to interrupt this existing window. Interruption
    // can leave it non-executable until Install runs again. The structural fix
    // belongs in mbx: set the temporary file's mode before persist, then bump our pin.
    let command = host.command(
        vec![
            mj_core::target_path::text(program),
            "setup".into(),
            "--yes".into(),
        ],
        "run mbx setup on the container host",
    );
    checked(executor.execute(&command)?, &command).map(|_| ())
}

pub fn login_profile_details(
    host: &CacheHost,
    executor: &impl CommandExecutor,
) -> Result<Option<MbxProfileDetails>> {
    let home = canonical_home(host, executor)?;
    let existing = probe_native_version(host, executor)?;
    let program = match destination(&home, existing.as_ref())? {
        InstallDestination::Supported { program, .. } => program,
        InstallDestination::Unsupported { .. } => return Ok(None),
    };
    let binary_dir = program
        .parent()
        .context("the selected mbx path has no parent directory")?;
    let selection = inspect_profile_selection(host, binary_dir, executor)?;
    Ok(Some(profile_details(&selection, binary_dir)))
}

fn inspect_profile_selection(
    host: &CacheHost,
    binary_dir: &Path,
    executor: &impl CommandExecutor,
) -> Result<ProfileSelection> {
    let command = host.shell_command(
        PROFILE_SCRIPT,
        "hel-mbx-profile",
        ["preview".into(), mj_core::target_path::text(binary_dir)],
        "resolve the host login profile for the mbx PATH block",
    );
    let output = checked(executor.execute(&command)?, &command)?;
    parse_profile_selection(&output.stdout)
}

fn lock_local_mbx(
    home: &Path,
    executor: &impl CommandExecutor,
) -> Result<mj_core::file_lock::FileLock> {
    let file = std::fs::OpenOptions::new()
        .create(true)
        .truncate(false)
        .read(true)
        .write(true)
        .open(home.join(".mbx.lock"))
        .context("open mbx install lock")?;
    loop {
        check_cancelled(executor)?;
        match file.try_lock() {
            Ok(()) => return Ok(mj_core::file_lock::FileLock::new(file)),
            Err(std::fs::TryLockError::WouldBlock) => std::thread::sleep(Duration::from_millis(25)),
            Err(std::fs::TryLockError::Error(error)) => {
                return Err(error).context("lock mbx profile installation");
            }
        }
    }
}

fn update_profile(
    host: &CacheHost,
    home: &Path,
    program: &Path,
    executor: &impl CommandExecutor,
) -> Result<(bool, MbxProfileDetails)> {
    let binary_dir = program
        .parent()
        .context("the selected mbx path has no parent directory")?;
    let _lock = if host.ssh().is_none() {
        Some(lock_local_mbx(home, executor)?)
    } else {
        None
    };
    let selection = inspect_profile_selection(host, binary_dir, executor)?;
    let posix_block = posix_profile_block(binary_dir, &selection.shim_dir);
    let fish_block = fish_profile_block(binary_dir, &selection.shim_dir);
    let command = host.shell_command(
        PROFILE_SCRIPT,
        "hel-mbx-profile",
        [
            "update".into(),
            mj_core::target_path::text(binary_dir),
            posix_block,
            fish_block,
            if _lock.is_some() {
                String::new()
            } else {
                mj_core::target_path::text(&mj_core::target_path::join(
                    home,
                    Path::new(".mbx.lock"),
                ))
            },
        ],
        "add the mbx PATH block to the container host login profile",
    );
    let output = checked(executor.execute(&command)?, &command)
        .with_context(|| format!("update shell profile {}", selection.file))?;
    let text = String::from_utf8(output.stdout).context("profile update result is not UTF-8")?;
    let mut lines = text.lines().map(str::to_owned);
    let status = lines.next().context("profile update returned no result")?;
    let updated_selection = selection_from_lines(&mut lines)?;
    let changed = match status.as_str() {
        "changed" => true,
        "unchanged" => false,
        _ => bail!("profile update returned an unexpected result: {status:?}"),
    };
    Ok((changed, profile_details(&updated_selection, binary_dir)))
}

fn parse_profile_selection(output: &[u8]) -> Result<ProfileSelection> {
    let text = std::str::from_utf8(output).context("host profile selection is not UTF-8")?;
    let mut lines = text.lines().map(str::to_owned);
    ensure!(
        lines.next().as_deref() == Some("preview"),
        "host profile selection returned an unexpected result"
    );
    selection_from_lines(&mut lines)
}

fn selection_from_lines(lines: &mut impl Iterator<Item = String>) -> Result<ProfileSelection> {
    let file = lines.next().context("profile selection returned no path")?;
    validate_profile_file(&file)?;
    let shell_kind = lines
        .next()
        .context("profile selection returned no shell kind")?;
    ensure!(
        matches!(shell_kind.as_str(), "posix" | "fish" | "unknown"),
        "host selected an unexpected login shell kind: {shell_kind:?}"
    );
    let shim_dir = lines
        .next()
        .context("profile selection returned no mbx shim directory")?;
    ensure!(
        mj_core::target_path::is_absolute(Path::new(&shim_dir)),
        "host selected a non-absolute mbx shim directory: {shim_dir:?}"
    );
    ensure!(
        lines.next().is_none(),
        "profile selection returned unexpected extra fields"
    );
    Ok(ProfileSelection {
        file,
        shell_kind,
        shim_dir: PathBuf::from(shim_dir),
    })
}

fn validate_profile_file(file: &str) -> Result<()> {
    ensure!(
        file.starts_with("~/") || mj_core::target_path::is_absolute(Path::new(file)),
        "host selected a non-absolute login profile path: {file:?}"
    );
    Ok(())
}

fn profile_details(selection: &ProfileSelection, binary_dir: &Path) -> MbxProfileDetails {
    let manual_path_line = (selection.shell_kind == "unknown").then(|| {
        let directories = format!(
            "{}:{}",
            mj_core::target_path::text(&selection.shim_dir),
            mj_core::target_path::text(binary_dir)
        );
        format!(
            "export PATH={}{}",
            shell_quote(&directories),
            "${PATH:+:$PATH}"
        )
    });
    let warning = manual_path_line.as_ref().map(|_| {
        "Your login shell may not read ~/.profile. Add this PATH line to a startup file it reads:"
            .to_owned()
    });
    MbxProfileDetails {
        file: selection.file.clone(),
        warning,
        manual_path_line,
    }
}

fn posix_profile_block(binary_dir: &Path, shim_dir: &Path) -> String {
    let binary_dir = shell_quote(&mj_core::target_path::text(binary_dir));
    let shim_dir = shell_quote(&mj_core::target_path::text(shim_dir));
    format!(
        r#"# >>> mbx (added by Mjolnir) >>>
_mjolnir_mbx_prepend_path() {{
    _mjolnir_mbx_dir=$1
    _mjolnir_mbx_rest=${{PATH-}}
    _mjolnir_mbx_new=
    _mjolnir_mbx_first=yes
    if [ -n "$_mjolnir_mbx_rest" ]; then
        while :; do
            case $_mjolnir_mbx_rest in
                *:*)
                    _mjolnir_mbx_entry=${{_mjolnir_mbx_rest%%:*}}
                    _mjolnir_mbx_rest=${{_mjolnir_mbx_rest#*:}}
                    _mjolnir_mbx_more=yes
                    ;;
                *)
                    _mjolnir_mbx_entry=$_mjolnir_mbx_rest
                    _mjolnir_mbx_more=no
                    ;;
            esac
            if [ "$_mjolnir_mbx_entry" != "$_mjolnir_mbx_dir" ]; then
                if [ "$_mjolnir_mbx_first" = yes ]; then
                    _mjolnir_mbx_new=$_mjolnir_mbx_entry
                    _mjolnir_mbx_first=no
                else
                    _mjolnir_mbx_new=$_mjolnir_mbx_new:$_mjolnir_mbx_entry
                fi
            fi
            [ "$_mjolnir_mbx_more" = yes ] || break
        done
    fi
    if [ "$_mjolnir_mbx_first" = yes ]; then
        PATH=$_mjolnir_mbx_dir
    else
        PATH=$_mjolnir_mbx_dir:$_mjolnir_mbx_new
    fi
}}
_mjolnir_mbx_prepend_path {binary_dir}
_mjolnir_mbx_prepend_path {shim_dir}
export PATH
# <<< mbx <<<"#
    )
}

fn fish_profile_block(binary_dir: &Path, shim_dir: &Path) -> String {
    let binary_dir = fish_quote(&mj_core::target_path::text(binary_dir));
    let shim_dir = fish_quote(&mj_core::target_path::text(shim_dir));
    format!(
        "# >>> mbx (added by Mjolnir) >>>\nfish_add_path --path --prepend --move -- {binary_dir}\nfish_add_path --path --prepend --move -- {shim_dir}\n# <<< mbx <<<"
    )
}

fn shell_quote(value: &str) -> String {
    format!("'{}'", value.replace('\'', "'\\''"))
}

fn fish_quote(value: &str) -> String {
    format!("'{}'", value.replace('\\', "\\\\").replace('\'', "\\'"))
}

fn check_cancelled(executor: &impl CommandExecutor) -> Result<()> {
    ensure!(
        !executor.cancellation_requested(),
        "mbx installation cancelled"
    );
    Ok(())
}

fn checked(output: CommandOutput, command: &CommandSpec) -> Result<CommandOutput> {
    ensure!(
        output.status == 0,
        "{} failed with status {}: {}",
        command.purpose,
        output.status,
        String::from_utf8_lossy(&output.stderr).trim()
    );
    Ok(output)
}

fn release_url(triple: &str) -> String {
    if let Some(url) = MBX_TEST_RELEASE_URL.get() {
        return url.clone();
    }
    format!(
        "https://github.com/jdx/mr-boxington/releases/download/v{MBX_VERSION}/mbx-{triple}-unknown-linux-musl.tar.gz"
    )
}

fn expected_digest(triple: &str) -> Result<&'static str> {
    match triple {
        "x86_64" => Ok(MBX_X86_64_SHA256),
        "aarch64" => Ok(MBX_AARCH64_SHA256),
        _ => bail!("no pinned mbx release for {triple}"),
    }
}

/// Async HTTP is cancelled by dropping its future; subprocesses retain their executor owner.
/// Materialize the verified Linux release for the target's architecture on
/// the controller, regardless of the controller's own OS and architecture.
pub fn pinned_linux_binary(triple: &str, executor: &impl CommandExecutor) -> Result<PathBuf> {
    let expected = expected_digest(triple)?;
    // Keep the original verified cache layout for offline retries and other hosts.
    let destination = mj_core::config::DataLayout::current()
        .mbx_dir()
        .join(MBX_VERSION)
        .join(triple)
        .join("mbx");
    if destination.is_file() {
        return Ok(destination);
    }
    let root = mj_core::config::DataLayout::current().mbx_download_dir();
    std::fs::create_dir_all(&root).context("create mbx download staging root")?;
    let directory = tempfile::tempdir_in(root).context("create mbx download staging directory")?;
    let url = release_url(triple);
    // Session staging can run inside a lifecycle future driven by Handle::block_on.
    // Release that runtime entry before waiting synchronously for the HTTP request.
    let archive = mj_core::runtime::off_async_worker(|| {
        mj_core::runtime::block_on(async {
            let fetch = fetch_archive(&url);
            tokio::pin!(fetch);
            loop {
                check_cancelled(executor)?;
                tokio::select! {
                    result = &mut fetch => return result,
                    // Match the cancellable subprocess executor's flag polling interval.
                    _ = tokio::time::sleep(Duration::from_millis(25)) => {}
                }
            }
        })
    })??;
    check_cancelled(executor)?;
    std::fs::write(directory.path().join("release.tar.gz"), &archive)
        .context("write staged mbx archive")?;
    let actual = mj_core::hex::lower_hex(Sha256::digest(&archive));
    ensure!(
        actual.eq_ignore_ascii_case(expected),
        "downloaded mbx checksum mismatch: expected {expected}, got {actual}"
    );
    let binary = extract_binary(&archive)?;
    check_cancelled(executor)?;
    retain_verified_download(&destination, &binary)
}

fn retain_verified_download(destination: &Path, binary: &[u8]) -> Result<PathBuf> {
    let parent = destination
        .parent()
        .context("verified mbx cache path has no parent")?;
    std::fs::create_dir_all(parent).context("create verified mbx cache directory")?;
    let mut temporary = tempfile::NamedTempFile::new_in(parent)?;
    std::io::Write::write_all(&mut temporary, binary)?;
    temporary.as_file_mut().sync_all()?;
    set_executable(temporary.path())?;
    match temporary.persist_noclobber(destination) {
        Ok(_) => Ok(destination.to_path_buf()),
        Err(error) if destination.is_file() => {
            // A concurrent verified download published the same pinned release first.
            drop(error);
            Ok(destination.to_path_buf())
        }
        Err(error) => Err(error.error).context("publish verified mbx download cache"),
    }
}

async fn fetch_archive(url: &str) -> Result<Vec<u8>> {
    // Preserve the original per-download deadline, including standalone EC2 installs.
    let response = reqwest::Client::builder()
        .timeout(Duration::from_secs(120))
        .build()?
        .get(url)
        .send()
        .await
        .with_context(|| format!("download {url}"))?
        .error_for_status()
        .with_context(|| format!("download {url}"))?;
    Ok(response
        .bytes()
        .await
        .context("read mbx release response")?
        .to_vec())
}

#[doc(hidden)]
pub static MBX_TEST_RELEASE_URL: std::sync::OnceLock<String> = std::sync::OnceLock::new();

/// Extract the archive's single binary; its licence texts are not installed.
fn extract_binary(archive: &[u8]) -> Result<Vec<u8>> {
    let mut reader = tar::Archive::new(flate2::read::GzDecoder::new(archive));
    for entry in reader.entries().context("read the mbx release archive")? {
        let mut entry = entry.context("read the mbx release archive")?;
        if entry.path().context("read an mbx archive path")?.as_ref() != Path::new("mbx") {
            continue;
        }
        let mut bytes = Vec::new();
        entry
            .read_to_end(&mut bytes)
            .context("read the mbx binary from its release archive")?;
        return Ok(bytes);
    }
    bail!("the mbx release archive contains no mbx binary")
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::collections::VecDeque;
    use std::sync::Mutex;

    use mj_core::config::{SshConnection, TargetBuildCache};

    #[derive(Default)]
    struct FakeExecutor {
        commands: Mutex<Vec<CommandSpec>>,
        probe_answers: Mutex<VecDeque<CommandOutput>>,
        setup_error: Option<String>,
        ssh_install: bool,
        uploaded: Mutex<Vec<u8>>,
    }

    impl FakeExecutor {
        fn with_probes(probes: impl IntoIterator<Item = CommandOutput>) -> Self {
            Self {
                commands: Mutex::new(Vec::new()),
                probe_answers: Mutex::new(probes.into_iter().collect()),
                setup_error: None,
                ..Self::default()
            }
        }

        fn failing_setup(probes: impl IntoIterator<Item = CommandOutput>) -> Self {
            Self {
                setup_error: Some("mbx setup failed".into()),
                ..Self::with_probes(probes)
            }
        }

        fn commands(&self) -> Vec<CommandSpec> {
            self.commands.lock().unwrap().clone()
        }
    }

    impl CommandExecutor for FakeExecutor {
        fn pause_deadline(&self) -> mj_core::targets::DeadlinePause {
            mj_core::targets::DeadlinePause::none()
        }

        fn cancellation_requested_without_deadline(&self) -> bool {
            self.cancellation_requested()
        }

        fn execute_without_deadline(
            &self,
            command: &mj_core::targets::CommandSpec,
        ) -> anyhow::Result<mj_core::targets::CommandOutput> {
            self.execute(command)
        }

        fn execute_with_stdin_without_deadline(
            &self,
            command: &mj_core::targets::CommandSpec,
            input: &mut (dyn std::io::Read + Send),
        ) -> anyhow::Result<mj_core::targets::CommandOutput> {
            self.execute_with_stdin(command, input)
        }

        fn execute(&self, command: &CommandSpec) -> Result<CommandOutput> {
            self.commands.lock().unwrap().push(command.clone());
            let output = match command.purpose.as_str() {
                "discover the mbx installation host" if self.ssh_install => CommandOutput {
                    status: 0,
                    stdout: targets::ssh_podman_probe_fixture(&[
                        ("platform", 0, "Linux x86_64\n", ""),
                        ("arch", 0, "x86_64\n", ""),
                        (
                            "home",
                            0,
                            "/home/build\n/home/build/.local/share/mbx/bin\n",
                            "",
                        ),
                        ("native", 1, "", ""),
                    ]),
                    stderr: Vec::new(),
                },
                "publish and configure the pinned mbx binary" if self.ssh_install => {
                    let version = format!("/home/build/.local/bin/mbx\nmbx {MBX_VERSION}\n");
                    CommandOutput {
                        status: 0,
                        stdout: targets::ssh_podman_probe_fixture(&[
                            ("publish", 0, "", ""),
                            ("setup", 0, "", ""),
                            (
                                "profile",
                                0,
                                "changed\n~/.profile\nposix\n/home/build/.local/share/mbx/bin\n",
                                "",
                            ),
                            ("native", 0, &version, ""),
                        ]),
                        stderr: Vec::new(),
                    }
                }
                "detect build cache host platform" => output(0, "Linux x86_64\n", ""),
                "detect mbx host architecture" => output(0, "x86_64\n", ""),
                "read the container host mbx version" => self
                    .probe_answers
                    .lock()
                    .unwrap()
                    .pop_front()
                    .expect("a probe answer was configured"),
                "run mbx setup on the container host" => self
                    .setup_error
                    .as_ref()
                    .map_or_else(|| output(0, "", ""), |error| output(7, "", error)),
                "resolve the host login profile for the mbx PATH block" => output(
                    0,
                    "preview\n~/.bash_profile\nposix\n/home/build/.local/share/mbx/bin",
                    "",
                ),
                "add the mbx PATH block to the container host login profile" => output(
                    0,
                    "changed\n~/.bash_profile\nposix\n/home/build/.local/share/mbx/bin",
                    "",
                ),
                _ => output(0, "", ""),
            };
            Ok(output)
        }

        fn execute_with_stdin(
            &self,
            command: &CommandSpec,
            input: &mut (dyn Read + Send),
        ) -> Result<CommandOutput> {
            self.commands.lock().unwrap().push(command.clone());
            input.read_to_end(&mut self.uploaded.lock().unwrap())?;
            Ok(output(0, "", ""))
        }
    }

    fn output(status: i32, stdout: &str, stderr: &str) -> CommandOutput {
        CommandOutput {
            status,
            stdout: stdout.as_bytes().to_vec(),
            stderr: stderr.as_bytes().to_vec(),
        }
    }

    fn local_machine() -> Machine {
        Machine::Local { build_cache: None }
    }

    fn ssh_machine() -> Machine {
        Machine::Ssh {
            ssh: SshConnection {
                host: "builder.example.test".into(),
                user: Some("build".into()),
                identity_file: None,
                extra_args: Vec::new(),
                os: Default::default(),
            },
            workspace_prefix: PathBuf::from(".local/share/mjolnir/workspaces"),
            build_cache: Some(TargetBuildCache::default()),
        }
    }

    fn absent_then(path: &Path, version: &str) -> [CommandOutput; 2] {
        [
            output(1, "", ""),
            output(0, &format!("{}\nmbx {version}\n", path.display()), ""),
        ]
    }

    fn cache_preview(
        native_mbx: Option<&str>,
        off_reason: Option<BuildCacheOff>,
    ) -> BuildCachePreview {
        BuildCachePreview {
            native_mbx: native_mbx.map(str::to_owned),
            mbx_profile_file: Some("~/.profile".into()),
            mbx_profile_warning: None,
            mbx_manual_path_line: None,
            directory: None,
            max_total_size: None,
            user_managed: false,
            application: mj_core::state::BuildCacheApplication::Pending,
            budget_note: None,
            stats: None,
            off_reason,
        }
    }

    #[test]
    fn install_offer_tracks_absent_old_compatible_and_unsupported_hosts() {
        assert_eq!(
            install_kind(&cache_preview(None, None)),
            Some(MbxInstallKind::Install)
        );
        assert_eq!(
            install_kind(&cache_preview(Some("1.21.0"), None)),
            Some(MbxInstallKind::Upgrade)
        );
        assert_eq!(
            install_kind(&cache_preview(Some("1.22.0"), None)),
            Some(MbxInstallKind::Upgrade)
        );
        assert_eq!(
            install_kind(&cache_preview(Some(MBX_VERSION), None)),
            Some(MbxInstallKind::Upgrade)
        );
        let mut external = cache_preview(Some("1.22.0"), None);
        external.mbx_profile_file = None;
        assert_eq!(install_kind(&external), None);
        // A Mac reports its own older mbx, which the Linux release cannot
        // replace, as well as having none.
        for native in [None, Some("1.16.0")] {
            assert_eq!(
                install_kind(&cache_preview(
                    native,
                    Some(BuildCacheOff::UnsupportedPlatform("macOS".into()))
                )),
                None
            );
        }
    }

    #[test]
    #[cfg_attr(
        windows,
        ignore = "#1293: mbx cache host paths and Linux-host checks assume a Unix controller"
    )]
    fn destination_installs_absent_mbx_and_replaces_only_managed_paths() {
        let home = Path::new("/home/build");
        assert_eq!(
            destination(home, None).unwrap(),
            InstallDestination::Supported {
                program: PathBuf::from("/home/build/.local/bin/mbx"),
                kind: MbxInstallKind::Install,
            }
        );
        for path in ["/home/build/.local/bin/mbx", "/home/build/.cargo/bin/mbx"] {
            assert_eq!(
                destination(
                    home,
                    Some(&NativeMbx {
                        program: PathBuf::from(path),
                        version: "1.21.0".into(),
                    })
                )
                .unwrap(),
                InstallDestination::Supported {
                    program: PathBuf::from(path),
                    kind: MbxInstallKind::Upgrade,
                }
            );
        }
        let unsupported = destination(
            home,
            Some(&NativeMbx {
                program: PathBuf::from("/home/build/.local/share/mise/installs/mbx/1.21/bin/mbx"),
                version: "1.21.0".into(),
            }),
        )
        .unwrap();
        assert_eq!(
            unsupported,
            InstallDestination::Unsupported {
                program: PathBuf::from("/home/build/.local/share/mise/installs/mbx/1.21/bin/mbx")
            }
        );
    }

    #[test]
    #[cfg_attr(
        windows,
        ignore = "#1293: mbx cache host paths and Linux-host checks assume a Unix controller"
    )]
    fn local_install_copies_atomically_runs_setup_and_verifies_the_version() {
        let temp = tempfile::tempdir().unwrap();
        let home = temp.path().join("home with ' quotes");
        std::fs::create_dir_all(&home).unwrap();
        let binary = temp.path().join("downloaded-mbx");
        std::fs::write(&binary, b"recorded mbx executable").unwrap();
        let program = home.join(".local/bin/mbx");
        let executor = FakeExecutor::with_probes(absent_then(&program, MBX_VERSION));

        let result = install_mbx_with(&local_machine(), &executor, Some(&home), |triple| {
            assert_eq!(triple, "x86_64");
            Ok(binary.clone())
        })
        .unwrap();

        assert_eq!(result.program, program);
        assert_eq!(result.version, MBX_VERSION);
        assert_eq!(result.kind, MbxInstallKind::Install);
        assert!(result.profile_changed);
        assert_eq!(result.profile_file, "~/.bash_profile");
        assert_eq!(std::fs::read(&program).unwrap(), b"recorded mbx executable");
        #[cfg(unix)]
        {
            use std::os::unix::fs::PermissionsExt;
            assert_eq!(
                std::fs::metadata(&program).unwrap().permissions().mode() & 0o777,
                0o755
            );
        }
        let commands = executor.commands();
        let setup = commands
            .iter()
            .find(|command| command.purpose == "run mbx setup on the container host")
            .unwrap();
        assert_eq!(setup.program, program.to_string_lossy());
        assert_eq!(setup.args, ["setup", "--yes"]);
        assert!(commands.iter().any(|command| {
            command.purpose == "add the mbx PATH block to the container host login profile"
        }));
    }

    #[test]
    fn ssh_install_preserves_posix_paths_in_discovery_upload_and_publication() {
        let directory = tempfile::tempdir().unwrap();
        let binary = directory.path().join("mbx");
        let bytes = vec![b'x'; 128 * 1024];
        std::fs::write(&binary, &bytes).unwrap();
        let executor = FakeExecutor {
            ssh_install: true,
            ..Default::default()
        };

        let result = install_mbx_with(&ssh_machine(), &executor, None, |_| Ok(binary)).unwrap();

        assert_eq!(
            result.program.to_string_lossy(),
            "/home/build/.local/bin/mbx"
        );
        assert_eq!(result.kind, MbxInstallKind::Install);
        assert_eq!(result.profile_file, "~/.profile");
        assert_eq!(*executor.uploaded.lock().unwrap(), bytes);
        let commands = executor.commands();
        assert_eq!(commands.len(), 3);
        assert!(commands[1].ssh_gzip_stdin);
        let upload = commands[1].args.last().unwrap();
        assert!(upload.contains("/home/build/.local/bin/.mbx.mjolnir-"));
        let publish = commands[2].args.last().unwrap();
        assert!(publish.contains("/home/build/.local/bin/mbx"));
        assert!(publish.contains("/home/build/.mbx.lock"));
        assert!(publish.contains("/home/build/.local/share/mbx/bin"));
    }

    #[test]
    #[cfg_attr(
        windows,
        ignore = "#1293: mbx cache host paths and Linux-host checks assume a Unix controller"
    )]
    fn ssh_install_batches_discovery_compressed_staging_and_publication() {
        struct ShellSsh {
            home: PathBuf,
            commands: std::sync::Mutex<Vec<CommandSpec>>,
        }
        impl CommandExecutor for ShellSsh {
            fn pause_deadline(&self) -> mj_core::targets::DeadlinePause {
                mj_core::targets::DeadlinePause::none()
            }
            fn cancellation_requested_without_deadline(&self) -> bool {
                false
            }
            fn execute_without_deadline(&self, c: &CommandSpec) -> Result<CommandOutput> {
                self.execute(c)
            }
            fn execute_with_stdin_without_deadline(
                &self,
                c: &CommandSpec,
                input: &mut (dyn Read + Send),
            ) -> Result<CommandOutput> {
                self.execute_with_stdin(c, input)
            }
            fn execute(&self, c: &CommandSpec) -> Result<CommandOutput> {
                self.execute_with_stdin(c, &mut std::io::empty())
            }
            fn execute_with_stdin(
                &self,
                c: &CommandSpec,
                input: &mut (dyn Read + Send),
            ) -> Result<CommandOutput> {
                self.commands.lock().unwrap().push(c.clone());
                let mut local = c.clone();
                local.ssh_session = None;
                local.program = "/bin/sh".into();
                local.args = vec!["-c".into(), c.args.last().unwrap().clone()];
                local
                    .env
                    .insert("HOME".into(), self.home.to_string_lossy().into_owned());
                local.env.insert("SHELL".into(), "/bin/sh".into());
                local.env.insert(
                    "PATH".into(),
                    format!("{}:/usr/bin:/bin", self.home.join("bin").display()),
                );
                local.env.insert(
                    "XDG_DATA_HOME".into(),
                    self.home.join("data").to_string_lossy().into_owned(),
                );
                if c.ssh_gzip_stdin {
                    use std::io::Write;
                    let mut compressed =
                        flate2::write::GzEncoder::new(Vec::new(), flate2::Compression::default());
                    std::io::copy(input, &mut compressed)?;
                    compressed.flush()?;
                    let bytes = compressed.finish()?;
                    local.ssh_gzip_stdin = false;
                    local.args[1] = format!("gzip -dc | {}", c.args.last().unwrap());
                    targets::ProcessExecutor
                        .execute_with_stdin(&local, &mut std::io::Cursor::new(bytes))
                } else {
                    targets::ProcessExecutor.execute_with_stdin(&local, input)
                }
            }
        }
        let temp = tempfile::tempdir().unwrap();
        let home = temp.path().join("remote home with quotes '");
        std::fs::create_dir_all(&home).unwrap();
        #[cfg(unix)]
        {
            let tools = home.join("bin");
            std::fs::create_dir(&tools).unwrap();
            mj_core::test_hooks::install_fake_command(
                &tools,
                "uname",
                "#!/bin/sh\ncase $1 in -sm) echo 'Linux x86_64';; -m) echo x86_64;; *) exit 1;; esac\n",
            );
            if cfg!(target_os = "macos") {
                // The simulated Linux host has flock; retain the real fd lock
                // when running its shell script on a Mac without that utility.
                mj_core::test_hooks::install_fake_command(
                    &tools,
                    "flock",
                    "#!/bin/sh\n[ \"$#\" = 2 ] && [ \"$1\" = -x ] && [ \"$2\" = 9 ] || exit 1\nexec /usr/bin/python3 -c 'import fcntl; fcntl.flock(9, fcntl.LOCK_EX)'\n",
                );
            }
        }
        let binary = temp.path().join("downloaded-mbx");
        let mut bytes = format!("#!/bin/sh\ncase $1 in --version) echo 'mbx {MBX_VERSION}';; setup) touch \"$HOME/setup-ran\";; esac\n").into_bytes();
        bytes.extend_from_slice(format!("#{}\n", "padding".repeat(20000)).as_bytes());
        std::fs::write(&binary, &bytes).unwrap();
        set_executable(&binary).unwrap();
        let executor = ShellSsh {
            home: home.clone(),
            commands: Default::default(),
        };
        for expected_changed in [true, false] {
            executor.commands.lock().unwrap().clear();
            let result =
                install_mbx_with(&ssh_machine(), &executor, None, |_| Ok(binary.clone())).unwrap();
            assert_eq!(result.profile_changed, expected_changed);
            assert_eq!(std::fs::read(&result.program).unwrap(), bytes);
            assert!(home.join("setup-ran").exists());
            let commands = executor.commands.lock().unwrap();
            assert_eq!(commands.len(), 3);
            assert!(commands[1].ssh_gzip_stdin);
            assert!(commands[2].args.last().unwrap().contains("mv -f"));
            assert!(commands[2].args.last().unwrap().contains("setup"));
        }
    }

    #[test]
    #[cfg_attr(
        windows,
        ignore = "#1293: mbx cache host paths and Linux-host checks assume a Unix controller"
    )]
    fn setup_failure_surfaces_stderr_and_stops_before_profile_changes() {
        let temp = tempfile::tempdir().unwrap();
        let home = temp.path().join("home");
        std::fs::create_dir_all(&home).unwrap();
        let binary = temp.path().join("downloaded-mbx");
        std::fs::write(&binary, b"recorded mbx executable").unwrap();
        let program = home.join(".local/bin/mbx");
        let executor = FakeExecutor::failing_setup([
            output(1, "", ""),
            output(0, &format!("{}\nmbx 1.21.0\n", program.display()), ""),
        ]);

        let error =
            install_mbx_with(&local_machine(), &executor, Some(&home), |_| Ok(binary)).unwrap_err();

        assert!(format!("{error:#}").contains("mbx setup failed"));
        assert!(!executor.commands().iter().any(|command| {
            command.purpose == "add the mbx PATH block to the container host login profile"
        }));
    }

    #[test]
    #[cfg_attr(
        windows,
        ignore = "#1293: mbx cache host paths and Linux-host checks assume a Unix controller"
    )]
    fn mise_install_refusal_happens_before_download_or_host_mutation() {
        let home = Path::new("/home/build");
        let executor = FakeExecutor::with_probes([output(
            0,
            "/home/build/.local/share/mise/installs/mbx/1.21/bin/mbx\nmbx 1.21.0\n",
            "",
        )]);
        let mut downloaded = false;

        let error = install_mbx_with(&local_machine(), &executor, Some(home), |_| {
            downloaded = true;
            bail!("download should not run")
        })
        .unwrap_err();

        assert!(format!("{error:#}").contains("mise upgrade"));
        assert!(!downloaded);
        assert!(executor.commands().iter().all(|command| {
            !command.purpose.starts_with("run mbx setup")
                && !command.purpose.starts_with("add the mbx PATH")
        }));
    }

    // Hard-won: #1514: disposable staging discarded verified binaries needed for offline repair.
    #[test]
    fn verified_download_cache_survives_staging_cleanup_and_supports_offline_retry() {
        const CHILD: &str = "MJ_MBX_OFFLINE_CACHE_TEST";
        if std::env::var_os(CHILD).is_none() {
            let root = tempfile::tempdir().unwrap();
            crate::test_isolation::IsolatedTest::new(crate::test_isolation::test_name(
                module_path!(),
                "verified_download_cache_survives_staging_cleanup_and_supports_offline_retry",
            ))
            .env(CHILD, "1")
            .env("MJ_INSTANCE", "mbx-offline-cache")
            .isolated_store(root.path())
            .run();
            return;
        }
        let destination = mj_core::config::DataLayout::current()
            .mbx_dir()
            .join(MBX_VERSION)
            .join("x86_64")
            .join("mbx");
        let bytes = b"recorded verified mbx executable";
        retain_verified_download(&destination, bytes).unwrap();
        // The real download entry point must reuse its durable cache with no runtime or network.
        MBX_TEST_RELEASE_URL
            .set("http://127.0.0.1:0/offline".into())
            .unwrap();
        let cached = pinned_linux_binary("x86_64", &targets::ProcessExecutor).unwrap();
        assert_eq!(cached, destination);
        assert_eq!(std::fs::read(cached).unwrap(), bytes);
    }

    // Hard-won: #1514: a short profile append left an open function that another append could not repair.
    #[cfg(unix)]
    #[test]
    fn short_profile_append_repairs_only_its_own_tail_on_retry() {
        use std::os::unix::fs::symlink;
        let root = tempfile::tempdir().unwrap();
        let home = root.path().join("home");
        let tools = root.path().join("tools");
        std::fs::create_dir_all(&home).unwrap();
        std::fs::create_dir_all(&tools).unwrap();
        for (name, path) in [
            ("sh", "/bin/sh"),
            ("cat", "/bin/cat"),
            ("wc", "/usr/bin/wc"),
            ("awk", "/usr/bin/awk"),
            ("dd", "/bin/dd"),
            ("mkdir", "/bin/mkdir"),
        ] {
            symlink(path, tools.join(name)).unwrap();
        }
        let target = root.path().join("profile-target");
        let profile = home.join(".profile");
        let original = b"# keep user bytes unchanged\n";
        std::fs::write(&target, original).unwrap();
        symlink(&target, &profile).unwrap();
        let binary_dir = home.join(".local/bin");
        let shim_dir = home.join("data/mbx/bin");
        let block = posix_profile_block(&binary_dir, &shim_dir);
        let fish = fish_profile_block(&binary_dir, &shim_dir);
        let executor = targets::ProcessExecutor;
        let _lock = lock_local_mbx(&home, &executor).unwrap();
        let mut append = CommandSpec::new(
            "/bin/sh",
            [
                "-c",
                PROFILE_SCRIPT,
                "mj-profile",
                "update",
                binary_dir.to_str().unwrap(),
                &block,
                &fish,
                "",
            ],
        );
        append
            .env
            .insert("HOME".into(), home.to_string_lossy().into_owned());
        append.env.insert("SHELL".into(), "/bin/sh".into());
        append
            .env
            .insert("PATH".into(), tools.to_string_lossy().into_owned());
        append.env.insert(
            "XDG_DATA_HOME".into(),
            home.join("data").to_string_lossy().into_owned(),
        );
        let mut limited = append.clone();
        let mut args = vec!["-c".to_owned(), "import os,resource,signal,sys; resource.setrlimit(resource.RLIMIT_FSIZE,(int(sys.argv[1]),int(sys.argv[1]))); signal.signal(signal.SIGXFSZ,signal.SIG_IGN); os.execv(sys.argv[2],sys.argv[2:])".into(), (original.len()+70).to_string(), limited.program.clone()];
        args.extend(limited.args);
        limited.program = "/usr/bin/python3".into();
        limited.args = args;
        let failed = executor.execute(&limited).unwrap();
        assert_ne!(failed.status, 0);
        let error = String::from_utf8(failed.stderr).unwrap();
        assert!(error.contains(profile.to_str().unwrap()), "{error}");
        assert!(error.contains("I/O error"), "{error}");
        let partial = std::fs::read(&target).unwrap();
        assert_eq!(partial.len(), original.len() + 70);
        let repaired = executor.execute(&append).unwrap();
        assert_eq!(
            repaired.status,
            0,
            "{}",
            String::from_utf8_lossy(&repaired.stderr)
        );
        assert!(
            std::fs::symlink_metadata(&profile)
                .unwrap()
                .file_type()
                .is_symlink()
        );
        let body = std::fs::read_to_string(&target).unwrap();
        assert!(body.as_bytes().starts_with(original));
        assert_eq!(body.matches("# >>> mbx (added by Mjolnir) >>>").count(), 1);
        assert_eq!(body.matches("# <<< mbx <<<").count(), 1);
        assert!(body.contains(&block));
        let syntax = executor
            .execute(&CommandSpec::new(
                "/bin/sh",
                ["-n", profile.to_str().unwrap()],
            ))
            .unwrap();
        assert_eq!(
            syntax.status,
            0,
            "{}",
            String::from_utf8_lossy(&syntax.stderr)
        );
        assert_eq!(executor.execute(&append).unwrap().status, 0);
        assert_eq!(std::fs::read_to_string(&target).unwrap(), body);
        let mut external = partial;
        external.extend_from_slice(b"\nexport OTHER_CONTENT=preserve\n");
        std::fs::write(&target, &external).unwrap();
        let refused = executor.execute(&append).unwrap();
        assert_ne!(refused.status, 0);
        let error = String::from_utf8(refused.stderr).unwrap();
        assert!(
            error.contains(profile.to_str().unwrap())
                && error.contains("line 3")
                && error.contains("Delete only bytes"),
            "{error}"
        );
        assert_eq!(std::fs::read(&target).unwrap(), external);
    }

    // Hard-won: #1514: interruption after publishing mbx must be repaired by rerunning Install.
    // This fixture installs on the local host; pinned mbx installs require Linux.
    #[cfg(target_os = "linux")]
    #[tokio::test(flavor = "multi_thread")]
    async fn interrupted_publication_rerun_converges_without_admission() {
        use std::os::unix::fs::PermissionsExt;
        use std::sync::{Arc, atomic::AtomicBool};
        use tokio::io::AsyncReadExt;
        struct FixtureExecutor {
            executor: targets::CancellableProcessExecutor,
            home: PathBuf,
        }
        impl CommandExecutor for FixtureExecutor {
            fn pause_deadline(&self) -> mj_core::targets::DeadlinePause {
                self.executor.pause_deadline()
            }

            fn cancellation_requested_without_deadline(&self) -> bool {
                self.cancellation_requested()
            }

            fn execute_without_deadline(
                &self,
                command: &mj_core::targets::CommandSpec,
            ) -> anyhow::Result<mj_core::targets::CommandOutput> {
                self.execute(command)
            }

            fn execute_with_stdin_without_deadline(
                &self,
                command: &mj_core::targets::CommandSpec,
                input: &mut (dyn std::io::Read + Send),
            ) -> anyhow::Result<mj_core::targets::CommandOutput> {
                self.execute_with_stdin(command, input)
            }

            fn execute(&self, command: &CommandSpec) -> Result<CommandOutput> {
                let mut command = command.clone();
                command
                    .env
                    .insert("HOME".into(), self.home.to_string_lossy().into_owned());
                command.env.insert(
                    "PATH".into(),
                    format!("{}:/usr/bin:/bin", self.home.join(".local/bin").display()),
                );
                command.env.insert(
                    "XDG_DATA_HOME".into(),
                    self.home.join("data").to_string_lossy().into_owned(),
                );
                command.env.insert(
                    "XDG_CONFIG_HOME".into(),
                    self.home.join("config").to_string_lossy().into_owned(),
                );
                // Read the recorded fixture through Python: concurrent test forks
                // can inherit a staging writer and make script exec return ETXTBSY.
                if command.purpose == "run mbx setup on the container host" {
                    command.args.insert(0, command.program.clone());
                    command.program = "/usr/bin/python3".into();
                } else if command.purpose == "read the container host mbx version" {
                    for argument in &mut command.args {
                        *argument = argument.replace(
                            "\"$resolved\" --version",
                            "/usr/bin/python3 \"$resolved\" --version",
                        );
                    }
                }
                self.executor.execute(&command)
            }
            fn cancellation_requested(&self) -> bool {
                self.executor.is_cancelled()
            }
        }
        let root = tempfile::tempdir().unwrap();
        let home = root.path().join("home");
        std::fs::create_dir_all(&home).unwrap();
        let marker = home.join("setup-started");
        let ready = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
        let binary = root.path().join("recorded-mbx");
        std::fs::write(
            &binary,
            format!(
                r#"#!/usr/bin/python3
import os, socket, sys
if '--version' in sys.argv:
    print('mbx {}')
else:
    marker = os.path.join(os.environ['HOME'], 'setup-started')
    if not os.path.exists(marker):
        open(marker, 'w').close()
        sys.stdout.buffer.write(b'x' * 131072)
        sys.stdout.buffer.flush()
        with socket.create_connection(('127.0.0.1', {})) as ready:
            ready.sendall(b'R')
            ready.recv(1)
"#,
                MBX_VERSION,
                ready.local_addr().unwrap().port()
            ),
        )
        .unwrap();
        std::fs::set_permissions(&binary, std::fs::Permissions::from_mode(0o755)).unwrap();
        let cancelled = Arc::new(AtomicBool::new(false));
        let executor = FixtureExecutor {
            executor: targets::CancellableProcessExecutor::new(cancelled.clone()),
            home: home.clone(),
        };
        let worker_home = home.clone();
        let worker_binary = binary.clone();
        let install = mj_core::runtime::spawn_blocking(move || {
            install_mbx_with(&local_machine(), &executor, Some(&worker_home), |_| {
                Ok(worker_binary)
            })
        });
        let (mut signal, _) = tokio::time::timeout(Duration::from_secs(30), ready.accept())
            .await
            .unwrap()
            .unwrap();
        assert_eq!(signal.read_u8().await.unwrap(), b'R');
        let program = home.join(".local/bin/mbx");
        assert_eq!(
            std::fs::read(&program).unwrap(),
            std::fs::read(&binary).unwrap()
        );
        assert!(marker.is_file());
        assert!(
            !mj_store::upgrade::active_labels()
                .iter()
                .any(|label| label.contains("mbx installation"))
        );
        cancelled.store(true, Ordering::Release);
        assert!(install.await.unwrap().is_err());
        assert_eq!(
            signal.read_u8().await.unwrap_err().kind(),
            std::io::ErrorKind::UnexpectedEof
        );
        let rerun_home = home.clone();
        let result = mj_core::runtime::spawn_blocking(move || {
            std::thread::scope(|scope| {
                let installs: Vec<_> = (0..2)
                    .map(|_| {
                        let home = rerun_home.clone();
                        let binary = binary.clone();
                        scope.spawn(move || {
                            let executor = FixtureExecutor {
                                executor: targets::CancellableProcessExecutor::new(Arc::new(
                                    AtomicBool::new(false),
                                )),
                                home: home.clone(),
                            };
                            install_mbx_with(&local_machine(), &executor, Some(&home), |_| {
                                Ok(binary)
                            })
                            .unwrap()
                        })
                    })
                    .collect();
                installs
                    .into_iter()
                    .map(|install| install.join().unwrap())
                    .collect::<Vec<_>>()
            })
        })
        .await
        .unwrap();
        assert!(result.iter().all(|install| install.version == MBX_VERSION));
        let result = &result[0];
        assert_eq!(result.version, MBX_VERSION);
        let profile = home.join(result.profile_file.trim_start_matches("~/"));
        let body = std::fs::read_to_string(profile).unwrap();
        assert_eq!(body.matches("# >>> mbx (added by Mjolnir) >>>").count(), 1);
        assert_eq!(body.matches("# <<< mbx <<<").count(), 1);
        assert!(body.contains(&posix_profile_block(
            program.parent().unwrap(),
            &home.join("data/mbx/bin")
        )));
        assert!(
            !std::fs::read_dir(program.parent().unwrap())
                .unwrap()
                .any(|entry| entry
                    .unwrap()
                    .file_name()
                    .to_string_lossy()
                    .ends_with(".tmp"))
        );
    }

    #[cfg(unix)]
    // Hard-won: 7f871fd03: inherited fixture writers made the shell probe silently select the wrong profile.
    #[test]
    fn profile_block_selects_and_updates_the_login_shell_file_idempotently() {
        struct Case {
            name: &'static str,
            login_shell: &'static str,
            existing: &'static [&'static str],
            selected: Option<&'static str>,
            shell_kind: &'static str,
        }
        let cases = [
            Case {
                name: "zsh",
                login_shell: "/bin/zsh",
                existing: &[".bash_profile"],
                selected: Some("~/.zprofile"),
                shell_kind: "posix",
            },
            Case {
                name: "bash-profile",
                login_shell: "/bin/bash",
                existing: &[".bash_profile", ".bash_login"],
                selected: Some("~/.bash_profile"),
                shell_kind: "posix",
            },
            Case {
                name: "bash-login",
                login_shell: "/usr/bin/bash",
                existing: &[".bash_login"],
                selected: Some("~/.bash_login"),
                shell_kind: "posix",
            },
            Case {
                name: "bash-default",
                login_shell: "/bin/bash",
                existing: &[],
                selected: Some("~/.profile"),
                shell_kind: "posix",
            },
            Case {
                name: "unknown",
                login_shell: "/usr/bin/nu",
                existing: &[".zprofile", ".bash_profile", ".bash_login"],
                selected: Some("~/.profile"),
                shell_kind: "unknown",
            },
            Case {
                name: "fish",
                login_shell: "/usr/bin/fish",
                existing: &[],
                selected: None,
                shell_kind: "fish",
            },
        ];

        for case in cases {
            let temp = tempfile::tempdir().unwrap();
            let home = temp
                .path()
                .join(format!("home {} with ' quotes", case.name));
            let tools = temp.path().join("tools");
            let xdg_config = temp.path().join("xdg config");
            let xdg_data = temp.path().join("xdg data with ' quote");
            let binary_dir = home.join(".local/bin");
            std::fs::create_dir_all(&home).unwrap();
            std::fs::create_dir_all(&tools).unwrap();
            mj_core::test_hooks::install_fake_command(
                &tools,
                "id",
                "#!/bin/sh\nprintf 'profile-test-user\\n'\n",
            );
            mj_core::test_hooks::install_fake_command(
                &tools,
                "getent",
                "#!/bin/sh\nprintf 'profile-test-user:x:1000:1000::/tmp:%s\\n' \"$PROFILE_TEST_LOGIN_SHELL\"\n",
            );
            // A concurrent fork can keep fixture writers open past setup.
            // Only the dispatcher is executed; these files are read by sh.
            let _writers: Vec<_> = ["id", "getent"]
                .into_iter()
                .map(|name| {
                    std::fs::OpenOptions::new()
                        .write(true)
                        .open(tools.join(format!("{name}.script")))
                        .unwrap()
                })
                .collect();
            for name in case.existing {
                std::fs::write(home.join(name), "export EXISTING_PROFILE=yes").unwrap();
            }
            let executor =
                targets::CancellableProcessExecutor::with_timeout(Duration::from_secs(5));
            let mut command = CommandSpec::new(
                "/bin/sh",
                [
                    "-c",
                    PROFILE_SCRIPT,
                    "mj-profile",
                    "preview",
                    binary_dir.to_str().unwrap(),
                ],
            );
            command
                .env
                .insert("HOME".into(), home.to_string_lossy().into_owned());
            command
                .env
                .insert("PATH".into(), format!("{}:/usr/bin:/bin", tools.display()));
            command
                .env
                .insert("PROFILE_TEST_LOGIN_SHELL".into(), case.login_shell.into());
            command.env.insert("SHELL".into(), "/bin/sh".into());
            command.env.insert(
                "XDG_CONFIG_HOME".into(),
                xdg_config.to_string_lossy().into_owned(),
            );
            command.env.insert(
                "XDG_DATA_HOME".into(),
                xdg_data.to_string_lossy().into_owned(),
            );
            let preview = executor.execute(&command).unwrap();
            let selection = parse_profile_selection(&preview.stdout).unwrap();
            let selected = case.selected.map(str::to_owned).unwrap_or_else(|| {
                xdg_config
                    .join("fish/conf.d/mbx.fish")
                    .to_string_lossy()
                    .into_owned()
            });
            assert_eq!(selection.file, selected);
            assert_eq!(selection.shell_kind, case.shell_kind);
            assert_eq!(selection.shim_dir, xdg_data.join("mbx/bin"));

            let posix_block = posix_profile_block(&binary_dir, &selection.shim_dir);
            let fish_block = fish_profile_block(&binary_dir, &selection.shim_dir);
            let update = CommandSpec::new(
                "/bin/sh",
                [
                    "-c",
                    PROFILE_SCRIPT,
                    "mj-profile",
                    "update",
                    binary_dir.to_str().unwrap(),
                    &posix_block,
                    &fish_block,
                    "", // The local test caller owns the host lock below.
                ],
            );
            let mut update = update;
            update.env.clone_from(&command.env);
            let _profile_lock = lock_local_mbx(&home, &executor).unwrap();
            let first_update = executor.execute(&update).unwrap();
            assert_eq!(
                std::str::from_utf8(&first_update.stdout).unwrap(),
                format!(
                    "changed\n{selected}\n{}\n{}",
                    case.shell_kind,
                    selection.shim_dir.display()
                )
            );
            let second_update = executor.execute(&update).unwrap();
            assert_eq!(
                std::str::from_utf8(&second_update.stdout).unwrap(),
                format!(
                    "unchanged\n{selected}\n{}\n{}",
                    case.shell_kind,
                    selection.shim_dir.display()
                )
            );
            let profile_path = if let Some(relative) = selected.strip_prefix("~/") {
                home.join(relative)
            } else {
                PathBuf::from(&selected)
            };
            let profile = std::fs::read_to_string(profile_path).unwrap();
            if case
                .existing
                .iter()
                .any(|name| selected == format!("~/{}", name))
            {
                assert!(profile.starts_with("export EXISTING_PROFILE=yes\n# >>> mbx"));
            }
            assert_eq!(
                profile.matches("# >>> mbx (added by Mjolnir) >>>").count(),
                1
            );
            assert_eq!(profile.matches("# <<< mbx <<<").count(), 1);
            for name in case.existing {
                if selected != format!("~/{}", name) {
                    assert!(
                        !std::fs::read_to_string(home.join(name))
                            .unwrap()
                            .contains("# >>> mbx")
                    );
                }
            }
            if case.shell_kind == "unknown" {
                let details = profile_details(&selection, &binary_dir);
                assert!(details.warning.unwrap().contains("may not read ~/.profile"));
                assert!(
                    details
                        .manual_path_line
                        .unwrap()
                        .starts_with("export PATH='")
                );
            }
            if case.shell_kind == "posix" {
                assert!(profile.contains(&shell_quote(&selection.shim_dir.to_string_lossy())));
                assert!(profile.contains(&shell_quote(&binary_dir.to_string_lossy())));
                assert!(!profile.contains("$HOME/.local/share/mbx/bin"));
            }
        }
    }

    #[cfg(unix)]
    #[test]
    fn profile_selection_falls_back_to_shell_then_sh() {
        use std::os::unix::fs::PermissionsExt;

        let temp = tempfile::tempdir().unwrap();
        let home = temp.path().join("home");
        let tools = temp.path().join("tools");
        let xdg_config = temp.path().join("xdg config");
        let xdg_data = temp.path().join("xdg data");
        std::fs::create_dir_all(&home).unwrap();
        std::fs::create_dir_all(&tools).unwrap();
        std::fs::write(tools.join("id"), "#!/bin/sh\nprintf 'test-user\\n'\n").unwrap();
        std::fs::write(tools.join("getent"), "#!/bin/sh\nexit 2\n").unwrap();
        for name in ["id", "getent"] {
            std::fs::set_permissions(tools.join(name), std::fs::Permissions::from_mode(0o755))
                .unwrap();
        }
        let executor = targets::CancellableProcessExecutor::with_timeout(Duration::from_secs(5));
        let binary_dir = home.join(".local/bin");
        let mut command = CommandSpec::new(
            "/bin/sh",
            [
                "-c",
                PROFILE_SCRIPT,
                "mj-profile",
                "preview",
                binary_dir.to_str().unwrap(),
            ],
        );
        command
            .env
            .insert("HOME".into(), home.to_string_lossy().into_owned());
        command
            .env
            .insert("PATH".into(), format!("{}:/usr/bin:/bin", tools.display()));
        command.env.insert("SHELL".into(), "/usr/bin/zsh".into());
        command.env.insert(
            "XDG_CONFIG_HOME".into(),
            xdg_config.to_string_lossy().into_owned(),
        );
        command.env.insert(
            "XDG_DATA_HOME".into(),
            xdg_data.to_string_lossy().into_owned(),
        );
        assert_eq!(
            parse_profile_selection(&executor.execute(&command).unwrap().stdout)
                .unwrap()
                .file,
            "~/.zprofile"
        );
        command.env.insert("SHELL".into(), "".into());
        assert_eq!(
            parse_profile_selection(&executor.execute(&command).unwrap().stdout)
                .unwrap()
                .file,
            "~/.profile"
        );
    }

    #[test]
    fn profile_preview_and_install_use_one_shared_rule_script() {
        assert!(PROFILE_SCRIPT.contains("getent passwd"));
        assert!(PROFILE_SCRIPT.contains("${SHELL:-sh}"));
        assert!(PROFILE_SCRIPT.contains("case \"$existing\" in"));
        assert!(PROFILE_SCRIPT.contains("fish/conf.d/mbx.fish"));
        assert!(PROFILE_SCRIPT.contains("XDG_DATA_HOME"));
        let directory = Path::new("/home/example/.local/bin");
        assert!(
            posix_profile_block(directory, Path::new("/home/example/.local/share/mbx/bin"))
                .contains("# >>> mbx (added by Mjolnir) >>>")
        );
        assert!(
            fish_profile_block(directory, Path::new("/home/example/.local/share/mbx/bin"))
                .contains("# <<< mbx <<<")
        );
    }

    #[test]
    #[cfg_attr(
        windows,
        ignore = "#1293: mbx cache host paths and Linux-host checks assume a Unix controller"
    )]
    fn posix_profile_moves_shim_and_binary_directories_ahead_of_existing_path_entries() {
        let temp = tempfile::tempdir().unwrap();
        let home = temp.path().join("home");
        let shim_dir = temp.path().join("xdg data's/mbx/bin");
        let binary_dir = temp.path().join("local bin's");
        std::fs::create_dir_all(&home).unwrap();
        let block = posix_profile_block(&binary_dir, &shim_dir);
        std::fs::write(home.join(".profile"), block).unwrap();
        let initial = format!(
            "/usr/bin:{}:/bin:{}:{}",
            binary_dir.display(),
            shim_dir.display(),
            binary_dir.display()
        );
        let mut command = CommandSpec::new(
            "/bin/sh",
            [
                "-c",
                ". \"$HOME/.profile\"; . \"$HOME/.profile\"; printf '%s' \"$PATH\"",
            ],
        );
        command
            .env
            .insert("HOME".into(), home.to_string_lossy().into_owned());
        command.env.insert("PATH".into(), initial);
        let output = targets::ProcessExecutor.execute(&command).unwrap();
        assert_eq!(
            String::from_utf8(output.stdout).unwrap(),
            format!(
                "{}:{}:/usr/bin:/bin",
                shim_dir.display(),
                binary_dir.display()
            )
        );
    }

    #[test]
    fn fish_profile_is_idempotent_when_fish_is_installed() {
        let probe = targets::ProcessExecutor.execute(&CommandSpec::new("fish", ["--version"]));
        let Ok(probe) = probe else {
            return;
        };
        if probe.status != 0 {
            return;
        }
        let temp = tempfile::tempdir().unwrap();
        let home = temp.path().join("home");
        let config = temp.path().join("xdg config");
        let data = temp.path().join("xdg data");
        let binary_dir = temp.path().join("binary");
        let shim_dir = temp.path().join("shim");
        std::fs::create_dir_all(config.join("fish/conf.d")).unwrap();
        std::fs::create_dir_all(&binary_dir).unwrap();
        std::fs::create_dir_all(&shim_dir).unwrap();
        let file = config.join("fish/conf.d/mbx.fish");
        std::fs::write(&file, fish_profile_block(&binary_dir, &shim_dir)).unwrap();
        let path = format!(
            "/usr/bin:{}:/bin:{}:{}",
            binary_dir.display(),
            shim_dir.display(),
            binary_dir.display()
        );
        let fish_script = format!(
            "source '{}'; source '{}'; string join ':' $PATH",
            file.display(),
            file.display()
        );
        let mut command = CommandSpec::new("fish", ["-c", fish_script.as_str()]);
        command
            .env
            .insert("HOME".into(), home.to_string_lossy().into_owned());
        command.env.insert(
            "XDG_CONFIG_HOME".into(),
            config.to_string_lossy().into_owned(),
        );
        command
            .env
            .insert("XDG_DATA_HOME".into(), data.to_string_lossy().into_owned());
        command.env.insert("PATH".into(), path);
        let output = targets::ProcessExecutor.execute(&command).unwrap();
        assert_eq!(
            output.status,
            0,
            "{}",
            String::from_utf8_lossy(&output.stderr)
        );
        assert_eq!(
            String::from_utf8(output.stdout).unwrap().trim(),
            format!(
                "{}:{}:/usr/bin:/bin",
                shim_dir.display(),
                binary_dir.display()
            )
        );
    }

    #[test]
    fn installer_scripts_cover_absolute_candidates_and_marked_profile_paths() {
        for expected in [
            "command -v mbx",
            "$HOME/.local/bin/mbx",
            "$HOME/.cargo/bin/mbx",
            "cd -P",
            "case \"$resolved\" in /*)",
        ] {
            assert!(
                super::super::NATIVE_VERSION_SCRIPT.contains(expected),
                "missing {expected:?}"
            );
        }
    }
}
