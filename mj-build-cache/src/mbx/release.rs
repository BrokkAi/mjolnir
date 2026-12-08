//! Telling mbx that a workspace Mjolnir removed will never be built again.
//!
//! mbx keys a managed target directory and its learned incremental state by
//! the workspace path and nothing else. It collects them on its own only when
//! it can prove the checkout is gone from the filesystem that holds its target
//! root. A container's `/workspace/<id>` never passes that test from the host
//! or from another container, and neither does a checkout on a different
//! filesystem from the target root, so their build output would wait for
//! `target.max_age` (30 days by default) or for disk pressure. The code that
//! removes a workspace therefore says so, with `mbx clean --under <root>`.
//!
//! [`BuildStateRelease`] is the one place that decides what to release and how.
//! A release runs after the workspace and every process that could build in it
//! are gone: the worker's process group, the container, then the files, and
//! only then mbx's state. A build can no longer recreate what it removes, and
//! `mbx clean --under` removes state recorded for the workspace and nested
//! worktrees. A release is bounded by its own deadline, and
//! a failure is reported, never returned: it must not fail or block the
//! teardown that asked for it.

use std::io::Write as _;
use std::path::{Path, PathBuf};
use std::time::Duration;

use super::{CacheHost, host_for_locator};
use crate::targets::{self, CommandExecutor, SshTarget};
use mj_core::config::Config;
use mj_core::state::SessionRecord;

/// `$0` for the release script, so it is recognizable in a process list.
const LABEL: &str = "mj-mbx-release";

/// Remote cleanup can take longer than ordinary teardown commands, especially
/// when mbx is running over SSH.
const RELEASE_TIMEOUT: Duration = Duration::from_secs(120);

/// What `stdout` says when a bare host has no mbx at all, so there is no build
/// state to release.
const ABSENT: &str = "mj-mbx: absent";

/// The journal starts over past this size; it reports recent failures, not
/// history.
const FAILURES_MAX_BYTES: u64 = 256 * 1024;

/// How long `mj doctor` keeps reporting a failed release. mbx's own age limit
/// reclaims the output after 30 days by default.
pub const FAILURE_REPORT_SECS: u64 = 14 * 24 * 60 * 60;

/// `$1` mode (`native` or `shared`), `$2` the shared cache directory, `$3`
/// the session's recorded target root (empty in `native` mode, or for a legacy
/// shared-cache record that predates recording in-cache target roots), `$4` the
/// old local binary root, `$5` the optional workspace root; the remaining
/// arguments are workspaces for older mbx versions.
///
/// Both modes search the host's own mbx in the same locations as the native
/// host probe. A shared cache then runs it with the recorded `MBX_CACHE_DIR`
/// and `MBX_TARGET_ROOT` over the host's ordinary configuration, so cleanup
/// reaches the store the session's container mounted and needs nothing from
/// the container, which can already be gone.
///
/// A bare workspace path is resolved through its nearest existing ancestor,
/// because mbx records the physical path Cargo reported from inside the
/// checkout, and the checkout itself is already gone. A container root is
/// passed as written: it was never a path on this host.
///
/// The script starts in the home directory, which a removed checkout cannot
/// be, so neither the shell nor mbx inherits a deleted working directory. A
/// bare SSH workspace is relative to that home.
const RELEASE_SCRIPT: &str = r#"cd "${HOME:-/}" 2>/dev/null || cd / || exit 1
trap '' HUP
set -u
mode=$1 cache=$2 target_root=$3 legacy_root=$4 under_root=$5
shift 5
mbx=
consider() {
    [ -z "$mbx" ] || return 0
    [ -n "$1" ] && [ -x "$1" ] || return 0
    "$1" --version >/dev/null 2>&1 || return 0
    mbx=$1
}
physical() {
    dir=$1 rest=
    while [ ! -d "$dir" ]; do
        parent=$(dirname -- "$dir")
        [ "$parent" != "$dir" ] || break
        rest=/$(basename -- "$dir")$rest
        dir=$parent
    done
    resolved=$(CDPATH= cd -- "$dir" && pwd -P) || return 1
    printf '%s%s\n' "${resolved%/}" "$rest"
}
consider "$(command -v mbx 2>/dev/null || true)"
consider "$HOME/.local/bin/mbx"
consider "$HOME/.cargo/bin/mbx"
if [ -z "$mbx" ] && [ "$mode" = shared ]; then
    if [ -n "$legacy_root" ]; then
        for candidate in "$legacy_root"/*/*/mbx; do
            consider "$candidate"
        done
    else
        for candidate in "$HOME/.cache/mjolnir/mbx"/*/mbx; do
            consider "$candidate"
        done
    fi
fi
if [ -z "$mbx" ]; then
    if [ "$mode" = native ]; then
        echo 'mj-mbx: absent'
        exit 0
    fi
    echo 'no mbx on this host can release the shared build cache' >&2
    exit 3
fi
if [ "$mode" = shared ] && [ -z "$target_root" ]; then
    configured=$(unset MBX_TARGET_ROOT; MBX_CACHE_DIR=$cache "$mbx" settings get target.root 2>/dev/null || true)
    case "$configured" in
        ''|..|../*|*/..|*/../*) ;;
        /*)
            case "${configured%/}/" in
                "${cache%/}/"*) target_root=$configured ;;
            esac
            ;;
        *)
            target_root=${cache%/}/$configured
            ;;
    esac
    if [ -z "$target_root" ]; then
        target_root=${cache%/}/targets
    fi
fi
run_mbx() {
    if [ "$mode" != shared ]; then
        "$mbx" "$@"
    elif [ -n "$target_root" ]; then
        MBX_CACHE_DIR=$cache MBX_TARGET_ROOT=$target_root "$mbx" "$@"
    else
        MBX_CACHE_DIR=$cache "$mbx" "$@"
    fi
}
run_clean() (
    output_dir=$(mktemp -d "${TMPDIR:-/tmp}/mj-mbx-release.XXXXXX") || {
        echo 'could not create temporary output directory for mbx clean' >&2
        return 1
    }
    run_mbx clean "$@" </dev/null >"$output_dir/stdout" 2>"$output_dir/stderr"
    clean_status=$?
    cat "$output_dir/stdout"
    cat "$output_dir/stderr" >&2
    rm -rf "$output_dir"
    return "$clean_status"
)
status=0
if [ -n "$under_root" ]; then
    help=$(run_mbx clean --help 2>&1 || true)
    case "$help" in
        *--under*)
            if [ "$mode" = shared ]; then
                root=$under_root
            elif root=$(physical "$under_root"); then
                :
            else
                echo "could not resolve $under_root" >&2
                exit 1
            fi
            run_clean --under "$root" || status=$?
            exit "$status"
            ;;
    esac
fi
for workspace in "$@"; do
    if [ "$mode" = shared ]; then
        run_clean "$workspace" || status=$?
    elif path=$(physical "$workspace"); then
        run_clean "$path" || status=$?
    else
        echo "could not resolve $workspace" >&2
        status=1
    fi
done
exit "$status""#;

/// Which mbx owns the build state of the released workspaces.
#[derive(Debug, Clone, PartialEq, Eq)]
enum Store {
    /// A bare host's own mbx, with its own configuration.
    Native,
    /// The cache directory a host's containers mount at the same path, and
    /// the session's recorded target root. A legacy record with `None` predates
    /// recording in-cache roots, so the release script resolves any in-cache
    /// host `target.root` and falls back to `<directory>/targets` otherwise.
    Shared {
        directory: PathBuf,
        target_root: Option<PathBuf>,
    },
}

impl Store {
    /// The recorded target root passed to `RELEASE_SCRIPT`, or `None` for
    /// native hosts and legacy records that predate recording in-cache roots.
    fn release_target_root(&self) -> Option<&Path> {
        match self {
            Store::Native => None,
            Store::Shared { target_root, .. } => target_root.as_deref(),
        }
    }
}

/// The build state of workspaces Mjolnir has removed, and where it lives.
#[derive(Debug, Clone)]
pub struct BuildStateRelease {
    host: CacheHost,
    store: Store,
    /// The old per-version cache used by local shared-cache sessions. Remote
    /// copies remain under the SSH user's home directory.
    legacy_mbx_root: Option<PathBuf>,
    /// The session's own workspace root. Newer mbx can release every target
    /// and incremental directory recorded at or below this path.
    cleanup_root: Option<PathBuf>,
    /// Repository paths used when the host has an older mbx without
    /// `clean --under`.
    workspaces: Vec<PathBuf>,
}

impl BuildStateRelease {
    /// A managed clone or linked worktree, on this machine or an SSH host.
    pub fn managed_checkout(ssh: Option<SshTarget>, root: &Path) -> Self {
        Self {
            host: ssh.map_or(CacheHost::Local, CacheHost::Ssh),
            store: Store::Native,
            legacy_mbx_root: None,
            cleanup_root: Some(root.to_path_buf()),
            workspaces: vec![root.to_path_buf()],
        }
    }

    /// The workspace root and fallback repository paths for a session's own
    /// target: an SSH workspace, or a container that mounted the shared build
    /// cache. `None` for a target another session owns, one that never had
    /// build state Mjolnir can name, and a container that ran without the cache.
    #[cfg(all(test, unix))]
    pub fn for_target(
        session: &SessionRecord,
        backend: &targets::TargetLocator,
        config: &Config,
    ) -> Option<Self> {
        Self::for_environment(
            &session.id,
            &crate::database::EnvironmentPlacement::from_session(session),
            backend,
            config,
        )
    }

    pub fn for_environment(
        session_id: &str,
        placement: &crate::database::EnvironmentPlacement,
        backend: &targets::TargetLocator,
        config: &Config,
    ) -> Option<Self> {
        let (host, root) = environment_workspace_root(session_id, placement, backend)?;
        let store = match backend {
            targets::TargetLocator::SshBare { .. } => Store::Native,
            _ => {
                let cache = placement.build_cache.as_ref()?;
                if host.key() != cache.host {
                    tracing::warn!(
                        session_id = %session_id,
                        recorded = %cache.host,
                        actual = %host.key(),
                        "the build cache was recorded on another host, so its state is not released"
                    );
                    return None;
                }
                Store::Shared {
                    directory: cache.directory.clone(),
                    target_root: cache.target_root.clone(),
                }
            }
        };
        let repositories = placement.repositories.clone().or_else(|| {
            config.bundles.get(&placement.bundle_id).map(|bundle| {
                bundle
                    .repositories
                    .iter()
                    .map(|repository| repository.destination.clone())
                    .collect()
            })
        })?;
        let workspaces = repositories
            .iter()
            .map(|destination| mj_core::target_path::join(&root, destination))
            .collect::<Vec<_>>();
        let legacy_mbx_root = match (&store, &host) {
            (Store::Shared { .. }, CacheHost::Local) => {
                Some(mj_core::config::DataLayout::current().mbx_dir())
            }
            _ => None,
        };
        (!workspaces.is_empty()).then_some(Self {
            host,
            store,
            legacy_mbx_root,
            cleanup_root: Some(root),
            workspaces,
        })
    }

    /// This release without anything under the workspace root of `live`, the
    /// target the session goes on running in, when that is on the same host.
    ///
    /// mbx keys state by path alone, and a session keeps its id when it moves,
    /// so the target a Move retires can hold the same paths as the one the
    /// session continues in. Any path under the live root is kept, whether or
    /// not the live target has the build cache.
    pub fn excluding(
        mut self,
        live: Option<(&SessionRecord, &targets::TargetLocator)>,
    ) -> Option<Self> {
        if let Some((host, root)) =
            live.and_then(|(session, backend)| workspace_root(session, backend))
            && host.key() == self.host.key()
        {
            if self.cleanup_root.as_ref().is_some_and(|release_root| {
                release_root.starts_with(&root) || root.starts_with(release_root)
            }) {
                self.cleanup_root = None;
            }
            self.workspaces
                .retain(|workspace| !workspace.starts_with(&root));
        }
        (!self.workspaces.is_empty() || self.cleanup_root.is_some()).then_some(self)
    }

    /// Release the target root, or each known workspace for older mbx. Never
    /// fails: a release that does not complete is logged, shown to the person,
    /// and recorded for `mj doctor`.
    pub fn run(&self, executor: &impl CommandExecutor) {
        if !enabled() {
            return;
        }
        let command = self.command();
        let (failure, not_confirmed) =
            match executor.execute_cleanup_with_timeout(&command, RELEASE_TIMEOUT) {
                Ok(output) if output.status == 0 => {
                    let stdout = String::from_utf8_lossy(&output.stdout);
                    if stdout.trim() == ABSENT {
                        tracing::debug!(
                            host = %self.host.key(),
                            "no mbx on this host, so there is no build state to release"
                        );
                    } else {
                        // mbx exits 0 when it keeps a target a running command
                        // holds, and says so on stderr.
                        tracing::info!(
                            host = %self.host.key(),
                            workspaces = ?self.workspaces,
                            output = %stdout.trim(),
                            warnings = %String::from_utf8_lossy(&output.stderr).trim(),
                            "released the mbx build state of removed workspaces"
                        );
                    }
                    return;
                }
                Ok(output) => (
                    format!(
                        "exit status {}: {}",
                        output.status,
                        String::from_utf8_lossy(&output.stderr).trim()
                    ),
                    false,
                ),
                Err(error) if cleanup_was_interrupted(&error) => (
                    format!("mj stopped waiting for mbx clean; it may still be running: {error:#}"),
                    true,
                ),
                Err(error) => (format!("{error:#}"), false),
            };
        let workspaces = self
            .workspaces
            .iter()
            .map(|workspace| workspace.display().to_string())
            .collect::<Vec<_>>()
            .join(", ");
        if not_confirmed {
            tracing::warn!(
                host = %self.host.key(),
                workspaces,
                error = failure,
                "mj stopped waiting for mbx clean; it may still be running"
            );
            executor.notify_notice(&format!(
                "mj stopped waiting for mbx clean on {}; it may still be running. \
                 `mj doctor` shows how to retry it for {workspaces}.",
                self.host.key()
            ));
        } else {
            tracing::warn!(
                host = %self.host.key(),
                workspaces,
                error = failure,
                "mbx kept the build state of removed workspaces"
            );
            executor.notify_notice(&format!(
                "The Rust build cache on {} still holds build output for {workspaces}: {failure}. \
                 `mj doctor` shows how to remove it.",
                self.host.key()
            ));
        }
        if let Err(error) = record_failure(self, &failure) {
            tracing::warn!(
                error = format!("{error:#}"),
                "could not record the failed mbx release for mj doctor"
            );
        }
    }

    fn command(&self) -> targets::CommandSpec {
        let target_root = self
            .store
            .release_target_root()
            .map(|root| root.to_string_lossy().into_owned())
            .unwrap_or_default();
        let (mode, directory) = match &self.store {
            Store::Native => ("native", String::new()),
            Store::Shared { directory, .. } => ("shared", directory.to_string_lossy().into_owned()),
        };
        let arguments = [
            mode.to_owned(),
            directory,
            target_root,
            self.legacy_mbx_root
                .as_ref()
                .map(|root| root.to_string_lossy().into_owned())
                .unwrap_or_default(),
        ]
        .into_iter()
        .chain(std::iter::once(
            self.cleanup_root
                .as_ref()
                .map(|root| root.to_string_lossy().into_owned())
                .unwrap_or_default(),
        ))
        .chain(
            self.workspaces
                .iter()
                .map(|workspace| workspace.to_string_lossy().into_owned()),
        );
        self.host
            .shell_command(
                RELEASE_SCRIPT,
                LABEL,
                arguments,
                "release the mbx build state of removed workspaces",
            )
            .preserve_children_on_cancel()
    }

    /// The remediation `mj doctor` prints for this release.
    fn remediation(&self) -> String {
        let environment = match &self.store {
            Store::Native => String::new(),
            Store::Shared {
                directory,
                target_root: Some(root),
            } => format!(
                "MBX_CACHE_DIR={} MBX_TARGET_ROOT={} ",
                directory.display(),
                root.display()
            ),
            Store::Shared {
                directory,
                target_root: None,
            } => format!("MBX_CACHE_DIR={} ", directory.display()),
        };
        let fallback = self
            .workspaces
            .iter()
            .map(|workspace| format!("{environment}mbx clean {}", workspace.display()))
            .collect::<Vec<_>>()
            .join("; ");
        self.cleanup_root.as_ref().map_or(fallback.clone(), |root| {
            format!(
                "{environment}mbx clean --under {} (older mbx: {fallback})",
                root.display()
            )
        })
    }
}

/// The host and directory under which a session's own target checks out its
/// repositories, for the targets whose build state Mjolnir can name: an SSH
/// workspace of a bundle session, and a container's per-session workspace.
/// A borrowed target belongs to another session and has none of its own.
fn workspace_root(
    session: &SessionRecord,
    backend: &targets::TargetLocator,
) -> Option<(CacheHost, PathBuf)> {
    environment_workspace_root(
        &session.id,
        &crate::database::EnvironmentPlacement::from_session(session),
        backend,
    )
}

fn environment_workspace_root(
    session_id: &str,
    placement: &crate::database::EnvironmentPlacement,
    backend: &targets::TargetLocator,
) -> Option<(CacheHost, PathBuf)> {
    if targets::is_borrowed(backend) {
        return None;
    }
    match backend {
        // The root is released with `mbx clean --under`, so it must be this
        // session's alone: a shared directory would release every session in
        // it.
        targets::TargetLocator::SshBare { ssh, workspace, .. }
            if placement.project_directory.is_none()
                && placement.managed_worktree.is_none()
                && targets::verify_session_workspace(workspace, session_id).is_ok() =>
        {
            Some((CacheHost::Ssh(ssh.clone()), PathBuf::from(workspace)))
        }
        // Only a per-session workspace: the legacy shared `/workspace` would
        // name every legacy session's checkout at once.
        targets::TargetLocator::LocalPodman { .. }
        | targets::TargetLocator::LocalDocker { .. }
        | targets::TargetLocator::SshPodman { .. }
        | targets::TargetLocator::SshDocker { .. }
        | targets::TargetLocator::SshAppleContainer { .. } => {
            let workspace = placement.container_workspace.clone()?;
            (workspace == targets::new_container_workspace(session_id).ok()?).then_some(())?;
            Some((host_for_locator(backend)?, workspace))
        }
        _ => None,
    }
}

#[derive(serde::Serialize, serde::Deserialize)]
struct Failure {
    at_secs: u64,
    host: String,
    error: String,
    remediation: String,
}

/// Failed releases, one JSON object per line, under the data directory.
fn failures_path() -> PathBuf {
    mj_core::config::DataLayout::current().mbx_release_failures()
}

/// Append one line. A line this short is one `write` on an append-mode file,
/// so concurrent teardowns do not interleave.
fn record_failure(release: &BuildStateRelease, error: &str) -> anyhow::Result<()> {
    let path = failures_path();
    if let Some(parent) = path.parent() {
        std::fs::create_dir_all(parent)?;
    }
    let restart =
        std::fs::metadata(&path).is_ok_and(|metadata| metadata.len() > FAILURES_MAX_BYTES);
    let mut file = std::fs::OpenOptions::new()
        .create(true)
        .append(!restart)
        .write(true)
        .truncate(restart)
        .open(&path)?;
    let mut line = serde_json::to_vec(&Failure {
        at_secs: now_secs(),
        host: release.host.key(),
        error: error.chars().take(512).collect(),
        remediation: release.remediation(),
    })?;
    line.push(b'\n');
    file.write_all(&line)?;
    Ok(())
}

fn now_secs() -> u64 {
    std::time::SystemTime::now()
        .duration_since(std::time::UNIX_EPOCH)
        .map_or(0, |since| since.as_secs())
}

fn cleanup_was_interrupted(error: &anyhow::Error) -> bool {
    error
        .chain()
        .any(|cause| cause.to_string().starts_with("operation cancelled"))
}

/// A release that failed recently, for `mj doctor`.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct ReleaseFailure {
    pub host: String,
    pub error: String,
    pub remediation: String,
}

/// Releases that failed within [`FAILURE_REPORT_SECS`], newest last.
pub fn recent_release_failures() -> Vec<ReleaseFailure> {
    let Ok(text) = std::fs::read_to_string(failures_path()) else {
        return Vec::new();
    };
    let since = now_secs().saturating_sub(FAILURE_REPORT_SECS);
    text.lines()
        .filter_map(|line| serde_json::from_str::<Failure>(line).ok())
        .filter(|failure| failure.at_secs >= since)
        .map(|failure| ReleaseFailure {
            host: failure.host,
            error: failure.error,
            remediation: failure.remediation,
        })
        .collect()
}

// Most controller tests tear sessions down through the real process
// executor, and a release would then run this machine's own mbx against the
// developer's live build cache. Releases stay off in unit tests unless a test
// turns them on for its thread.
thread_local! {
    static ENABLED: std::cell::Cell<bool> = const { std::cell::Cell::new(false) };
}

fn enabled() -> bool {
    if cfg!(test) || mj_core::test_hooks::test_fixtures_enabled() {
        ENABLED.with(std::cell::Cell::get)
    } else {
        true
    }
}

/// Turn releases on for the current test thread until the guard drops.
#[doc(hidden)]
pub fn enable_for_test() -> impl Drop {
    struct Guard;
    impl Drop for Guard {
        fn drop(&mut self) {
            ENABLED.with(|enabled| enabled.set(false));
        }
    }
    ENABLED.with(|enabled| enabled.set(true));
    Guard
}

#[cfg(all(test, unix))]
mod tests {
    use super::*;
    use crate::mbx::MBX_VERSION;
    use crate::targets::{CancellableProcessExecutor, ProcessExecutor};

    /// A directory with a test-only `mbx` that logs each `clean` or rejects
    /// execution, plus a home with nothing in it.
    struct Sandbox {
        root: tempfile::TempDir,
    }

    impl Sandbox {
        fn new(with_mbx: bool) -> Self {
            Self::with_under_support(with_mbx, false)
        }

        fn with_under_support(with_mbx: bool, supports_under: bool) -> Self {
            let root = tempfile::tempdir().unwrap();
            std::fs::create_dir_all(root.path().join("home")).unwrap();
            std::fs::create_dir_all(root.path().join("bin")).unwrap();
            let mbx = root.path().join("bin/mbx");
            let contents = if with_mbx {
                format!(
                    "#!/bin/sh\nif [ \"$1\" = --version ]; then echo 'mbx {MBX_VERSION}'; exit 0; fi\n\
                         if [ \"$1\" = settings ]; then exit 0; fi\n\
                         if [ \"$1\" = clean ] && [ \"${{2:-}}\" = --help ]; then\n\
                             {}\n\
                             exit 0\n\
                         fi\n\
                         printf '%s|%s|%s|%s\\n' \"$*\" \"${{MBX_CACHE_DIR:-}}\" \"${{MBX_TARGET_ROOT:-}}\" \"${{XDG_CONFIG_HOME:-}}\" >> '{}'\n",
                    if supports_under {
                        "echo 'Usage: mbx clean [--under ROOT] [WORKSPACE]'"
                    } else {
                        "echo 'Usage: mbx clean WORKSPACE'"
                    },
                    root.path().join("log").display()
                )
            } else {
                "#!/bin/sh\nexit 1\n".to_owned()
            };
            std::fs::write(&mbx, contents).unwrap();
            use std::os::unix::fs::PermissionsExt as _;
            std::fs::set_permissions(&mbx, std::fs::Permissions::from_mode(0o755)).unwrap();
            Self { root }
        }

        fn path(&self, relative: &str) -> PathBuf {
            self.root.path().join(relative)
        }

        /// Prepare a release command with this sandbox's `PATH` and home.
        fn command(&self, release: &BuildStateRelease) -> targets::CommandSpec {
            let mut command = release.command();
            command.env.insert(
                "PATH".into(),
                format!("{}:/usr/bin:/bin", self.path("bin").display()),
            );
            command
                .env
                .insert("HOME".into(), self.path("home").display().to_string());
            command.env.insert("MBX_CACHE_DIR".into(), String::new());
            command.env.insert("MBX_TARGET_ROOT".into(), String::new());
            // The host's own configuration home must reach mbx untouched.
            command
                .env
                .insert("XDG_CONFIG_HOME".into(), "/host/xdg".into());
            command
        }

        /// Run `release` with this sandbox's `PATH` and home.
        fn run(&self, release: &BuildStateRelease) -> targets::CommandOutput {
            ProcessExecutor.execute(&self.command(release)).unwrap()
        }

        fn log(&self) -> String {
            std::fs::read_to_string(self.path("log")).unwrap_or_default()
        }

        fn install_legacy_mbx(&self, path: &Path) {
            std::fs::create_dir_all(path.parent().unwrap()).unwrap();
            std::fs::write(
                path,
                format!(
                    "#!/bin/sh\n[ \"$1\" = --version ] && {{ echo 'mbx 1.19.0'; exit 0; }}\n\
                     [ \"$1\" = settings ] && exit 0\n\
                     printf '%s|%s|%s|%s\\n' \"$*\" \"${{MBX_CACHE_DIR:-}}\" \"${{MBX_TARGET_ROOT:-}}\" \"${{XDG_CONFIG_HOME:-}}\" >> '{}'\n",
                    self.path("log").display()
                ),
            )
            .unwrap();
            use std::os::unix::fs::PermissionsExt as _;
            std::fs::set_permissions(path, std::fs::Permissions::from_mode(0o755)).unwrap();
        }
    }

    fn shared(workspaces: &[&str]) -> BuildStateRelease {
        BuildStateRelease {
            host: CacheHost::Local,
            store: Store::Shared {
                directory: "/srv/cache".into(),
                target_root: None,
            },
            legacy_mbx_root: None,
            cleanup_root: None,
            workspaces: workspaces.iter().map(PathBuf::from).collect(),
        }
    }

    #[derive(Default)]
    struct CleanupTimeoutRecorder {
        timeout: std::cell::Cell<Option<Duration>>,
    }

    impl CommandExecutor for CleanupTimeoutRecorder {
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

        fn execute(
            &self,
            _command: &targets::CommandSpec,
        ) -> anyhow::Result<targets::CommandOutput> {
            Ok(targets::CommandOutput {
                status: 0,
                stdout: b"released".to_vec(),
                stderr: Vec::new(),
            })
        }

        fn execute_cleanup_with_timeout(
            &self,
            command: &targets::CommandSpec,
            timeout: Duration,
        ) -> anyhow::Result<targets::CommandOutput> {
            self.timeout.set(Some(timeout));
            self.execute(command)
        }
    }

    #[test]
    fn release_uses_its_own_cleanup_timeout() {
        let _enabled = enable_for_test();
        let executor = CleanupTimeoutRecorder::default();

        BuildStateRelease::managed_checkout(None, Path::new("/gone")).run(&executor);

        assert_eq!(executor.timeout.get(), Some(Duration::from_secs(120)));
    }

    #[test]
    fn only_an_interrupted_command_is_reported_as_not_confirmed() {
        assert!(cleanup_was_interrupted(&anyhow::anyhow!(
            "operation cancelled while release"
        )));
        assert!(!cleanup_was_interrupted(&anyhow::anyhow!(
            "run sh for release: No such file or directory"
        )));
    }

    #[test]
    fn a_removed_bare_checkout_is_cleaned_by_its_physical_path() {
        let sandbox = Sandbox::new(true);
        std::fs::create_dir_all(sandbox.path("real/clones")).unwrap();
        std::os::unix::fs::symlink(sandbox.path("real"), sandbox.path("link")).unwrap();
        let release = BuildStateRelease::managed_checkout(None, &sandbox.path("link/clones/gone"));

        let output = sandbox.run(&release);

        assert_eq!(output.status, 0, "{output:?}");
        let physical = std::fs::canonicalize(sandbox.path("real")).unwrap();
        assert_eq!(
            sandbox.log(),
            format!("clean {}/clones/gone|||/host/xdg\n", physical.display())
        );
    }

    #[test]
    fn a_managed_checkout_root_is_cleaned_by_its_physical_path() {
        let sandbox = Sandbox::with_under_support(true, true);
        std::fs::create_dir_all(sandbox.path("real/clones")).unwrap();
        std::os::unix::fs::symlink(sandbox.path("real"), sandbox.path("link")).unwrap();
        let release = BuildStateRelease::managed_checkout(None, &sandbox.path("link/clones/gone"));

        let output = sandbox.run(&release);

        assert_eq!(output.status, 0, "{output:?}");
        let physical = std::fs::canonicalize(sandbox.path("real")).unwrap();
        assert_eq!(
            sandbox.log(),
            format!(
                "clean --under {}/clones/gone|||/host/xdg\n",
                physical.display()
            )
        );
    }

    #[test]
    fn release_script_recovers_from_a_deleted_starting_directory() {
        let sandbox = Sandbox::new(true);
        let release = BuildStateRelease::managed_checkout(None, &sandbox.path("gone"));
        let deleted_cwd = sandbox.path("cwd/vanish");
        std::fs::create_dir_all(&deleted_cwd).unwrap();
        let cwd_log = sandbox.path("cwd.log");
        std::fs::write(
            sandbox.path("bin/mbx"),
            format!(
                "#!/bin/sh\nif [ \"$1\" = --version ]; then pwd >/dev/null 2>&1 || exit 1; echo 'mbx {MBX_VERSION}'; exit 0; fi\n\
                 if [ \"$1\" = clean ] && [ \"$2\" = --help ]; then echo 'Usage: mbx clean WORKSPACE'; exit 0; fi\n\
                 pwd >> '{}'\nprintf '%s|%s|%s|%s\\n' \"$*\" \"${{MBX_CACHE_DIR:-}}\" \"${{MBX_TARGET_ROOT:-}}\" \"${{XDG_CONFIG_HOME:-}}\" >> '{}'\n",
                cwd_log.display(),
                sandbox.path("log").display()
            ),
        )
        .unwrap();
        use std::os::unix::fs::PermissionsExt as _;
        std::fs::set_permissions(
            sandbox.path("bin/mbx"),
            std::fs::Permissions::from_mode(0o755),
        )
        .unwrap();

        let mut command = sandbox.command(&release);
        let original_args = command.args.clone();
        command.cwd = Some(deleted_cwd.clone());
        command.args = vec![
            "-c".into(),
            "directory=$1; script=$2; shift 2; rmdir \"$directory\" || exit 1; exec sh -c \"$script\" \"$@\"".into(),
            "cwd-remover".into(),
            deleted_cwd.to_string_lossy().into_owned(),
            original_args[1].clone(),
        ];
        command.args.extend_from_slice(&original_args[2..]);

        let output = ProcessExecutor.execute(&command).unwrap();

        assert_eq!(output.status, 0, "{output:?}");
        let cwd = std::fs::read_to_string(cwd_log).unwrap();
        assert_eq!(
            std::fs::canonicalize(cwd.trim_end()).unwrap(),
            std::fs::canonicalize(sandbox.path("home")).unwrap()
        );
    }

    #[test]
    fn mbx_output_is_captured_after_clean_completes() {
        let sandbox = Sandbox::new(true);
        std::fs::write(
            sandbox.path("bin/mbx"),
            format!(
                "#!/bin/sh\n[ \"$1\" = --version ] && {{ echo 'mbx {MBX_VERSION}'; exit 0; }}\n\
                 [ \"$1\" = settings ] && exit 0\n\
                 echo 'clean output'\necho 'clean warning' >&2\n"
            ),
        )
        .unwrap();
        use std::os::unix::fs::PermissionsExt as _;
        std::fs::set_permissions(
            sandbox.path("bin/mbx"),
            std::fs::Permissions::from_mode(0o755),
        )
        .unwrap();

        let output = sandbox.run(&shared(&["/workspace/abc/app"]));

        assert_eq!(output.status, 0, "{output:?}");
        assert_eq!(
            String::from_utf8_lossy(&output.stdout).trim(),
            "clean output"
        );
        assert_eq!(
            String::from_utf8_lossy(&output.stderr).trim(),
            "clean warning"
        );
    }

    // A wall-clock deadline cannot be ordered after `mbx clean` starts: under
    // load the script spends longer than a short deadline on its probes, and
    // the shell is killed before it launches mbx. Cancellation ends the wait
    // through the same check as the deadline, so the release is cancelled only
    // once the fake mbx reports that it started, and mbx finishes only after
    // the release has stopped waiting for it.
    #[test]
    fn mbx_clean_survives_its_interrupted_release_and_is_not_confirmed() {
        use std::sync::Arc;
        use std::sync::atomic::{AtomicBool, Ordering};
        use std::time::Instant;

        let sandbox = Sandbox::new(true);
        std::fs::create_dir_all(sandbox.path("tmp")).unwrap();
        let started = sandbox.path("started");
        let proceed = sandbox.path("proceed");
        // The wait for `proceed` is bounded so a failed test leaves no
        // process behind.
        std::fs::write(
            sandbox.path("bin/mbx"),
            format!(
                "#!/bin/sh\n[ \"$1\" = --version ] && {{ echo 'mbx {MBX_VERSION}'; exit 0; }}\n\
                 [ \"$1\" = settings ] && exit 0\n\
                 : > '{}'\nwaited=0\n\
                 while [ ! -e '{}' ] && [ \"$waited\" -lt 3000 ]; do sleep 0.02; waited=$((waited + 1)); done\n\
                 printf done > '{}'/completed\nprintf 'mbx output\\n'\nprintf 'mbx warning\\n' >&2\n",
                started.display(),
                proceed.display(),
                sandbox.path("tmp").display()
            ),
        )
        .unwrap();
        use std::os::unix::fs::PermissionsExt as _;
        std::fs::set_permissions(
            sandbox.path("bin/mbx"),
            std::fs::Permissions::from_mode(0o755),
        )
        .unwrap();
        let release = shared(&["/workspace/abc/app"]);
        let mut command = sandbox.command(&release);
        command
            .env
            .insert("TMPDIR".into(), sandbox.path("tmp").display().to_string());

        let cancelled = Arc::new(AtomicBool::new(false));
        let canceller = {
            let cancelled = cancelled.clone();
            let started = started.clone();
            std::thread::spawn(move || {
                // Stops early if the release returned without starting mbx.
                while !started.exists() && !cancelled.load(Ordering::Acquire) {
                    std::thread::sleep(Duration::from_millis(10));
                }
                cancelled.store(true, Ordering::Release);
            })
        };
        let result = CancellableProcessExecutor::new(cancelled.clone())
            .execute_cleanup_with_timeout(&command, RELEASE_TIMEOUT);
        cancelled.store(true, Ordering::Release);
        canceller.join().unwrap();
        std::fs::write(&proceed, "").unwrap();

        assert!(started.exists(), "the release never started mbx clean");
        let error = result.unwrap_err();
        assert!(cleanup_was_interrupted(&error), "{error:#}");
        let deadline = Instant::now() + Duration::from_secs(60);
        while (!sandbox.path("tmp/completed").exists()
            || std::fs::read_dir(sandbox.path("tmp")).unwrap().count() != 1)
            && std::time::Instant::now() < deadline
        {
            std::thread::sleep(Duration::from_millis(20));
        }
        assert!(sandbox.path("tmp/completed").exists());
        assert_eq!(std::fs::read_dir(sandbox.path("tmp")).unwrap().count(), 1);
    }

    // Hard-won: 741163fe: container workspace cleanup lost the cache mount policy and left stale build state
    #[test]
    fn a_container_workspace_is_cleaned_as_written_with_the_shared_cache_policy() {
        let sandbox = Sandbox::new(true);

        let output = sandbox.run(&shared(&["/workspace/abc/app", "/workspace/abc/lib"]));

        assert_eq!(output.status, 0, "{output:?}");
        assert_eq!(
            sandbox.log(),
            "clean /workspace/abc/app|/srv/cache|/srv/cache/targets|/host/xdg\n\
             clean /workspace/abc/lib|/srv/cache|/srv/cache/targets|/host/xdg\n"
        );
    }

    #[test]
    fn a_container_session_releases_everything_under_its_workspace_root() {
        let sandbox = Sandbox::with_under_support(true, true);
        let (session, backend) = container_session("0123456789abcdef0123456789abcdef", None);
        let config = bundle_config(&["app", "nested/lib"]);
        let release = BuildStateRelease::for_target(&session, &backend, &config).unwrap();

        let output = sandbox.run(&release);

        assert_eq!(output.status, 0, "{output:?}");
        assert_eq!(
            sandbox.log(),
            format!(
                "clean --under {}|/srv/cache|/srv/cache/targets|/host/xdg\n",
                session.container_workspace.as_ref().unwrap().display()
            )
        );
        assert!(
            release
                .remediation()
                .contains("mbx clean --under /workspace/0123456789abcdef0123456789abcdef")
        );
        assert!(release.remediation().contains("older mbx: MBX_CACHE_DIR="));
        assert!(
            release
                .remediation()
                .contains("mbx clean /workspace/0123456789abcdef0123456789abcdef/app")
        );
    }

    #[test]
    fn older_mbx_falls_back_to_each_repository_workspace() {
        let sandbox = Sandbox::new(true);
        let mut release = shared(&["/workspace/abc/app", "/workspace/abc/nested/lib"]);
        release.cleanup_root = Some("/workspace/abc".into());

        let output = sandbox.run(&release);

        assert_eq!(output.status, 0, "{output:?}");
        assert_eq!(
            sandbox.log(),
            "clean /workspace/abc/app|/srv/cache|/srv/cache/targets|/host/xdg\n\
             clean /workspace/abc/nested/lib|/srv/cache|/srv/cache/targets|/host/xdg\n"
        );
    }

    #[test]
    fn shared_cache_cleanup_passes_the_recorded_store_and_target_root_over_host_configuration() {
        let sandbox = Sandbox::new(true);
        let mut release = shared(&["/workspace/abc/app"]);
        release.store = Store::Shared {
            directory: "/srv/cache".into(),
            target_root: Some("/mnt/targets".into()),
        };

        let output = sandbox.run(&release);

        assert_eq!(output.status, 0, "{output:?}");
        assert_eq!(
            sandbox.log(),
            "clean /workspace/abc/app|/srv/cache|/mnt/targets|/host/xdg\n"
        );
        let remediation = release.remediation();
        assert!(
            remediation.contains("MBX_CACHE_DIR=/srv/cache MBX_TARGET_ROOT=/mnt/targets mbx clean"),
            "{remediation}"
        );
        assert!(!remediation.contains("XDG_CONFIG_HOME"), "{remediation}");
    }

    #[test]
    fn shared_cache_cleanup_always_names_the_sessions_target_root_even_in_the_cache() {
        let sandbox = Sandbox::new(true);
        // A root recorded inside the cache releases what the session wrote,
        // wherever the host's configuration points today.
        let mut release = shared(&["/workspace/abc/app"]);
        release.store = Store::Shared {
            directory: "/srv/cache".into(),
            target_root: Some("/srv/cache/views".into()),
        };
        let output = sandbox.run(&release);
        assert_eq!(output.status, 0, "{output:?}");
        assert_eq!(
            sandbox.log(),
            "clean /workspace/abc/app|/srv/cache|/srv/cache/views|/host/xdg\n"
        );
        assert!(
            release
                .remediation()
                .contains("MBX_TARGET_ROOT=/srv/cache/views mbx clean"),
            "{}",
            release.remediation()
        );

        // A legacy record (`target_root: None`) honors a configured host
        // `target.root` inside the cache (such as `views`) and falls back to
        // `<cache>/targets` when the host root is unset or escapes the cache.
        for (configured, expected) in [
            ("", "/srv/cache/targets"),
            ("views", "/srv/cache/views"),
            ("/srv/cache/views", "/srv/cache/views"),
            ("/mnt/new-targets", "/srv/cache/targets"),
            ("../outside", "/srv/cache/targets"),
            ("/srv/cache/../outside", "/srv/cache/targets"),
        ] {
            let legacy_sandbox = Sandbox::new(true);
            std::fs::write(
                legacy_sandbox.path("bin/mbx"),
                format!(
                    "#!/bin/sh\nif [ \"$1\" = --version ]; then echo 'mbx {MBX_VERSION}'; exit 0; fi\n\
                     if [ \"$1\" = settings ] && [ \"$2\" = get ] && [ \"$3\" = target.root ]; then printf '%s\\n' '{configured}'; exit 0; fi\n\
                     printf '%s|%s|%s|%s\\n' \"$*\" \"${{MBX_CACHE_DIR:-}}\" \"${{MBX_TARGET_ROOT:-}}\" \"${{XDG_CONFIG_HOME:-}}\" >> '{}'\n",
                    legacy_sandbox.path("log").display()
                ),
            )
            .unwrap();
            use std::os::unix::fs::PermissionsExt as _;
            std::fs::set_permissions(
                legacy_sandbox.path("bin/mbx"),
                std::fs::Permissions::from_mode(0o755),
            )
            .unwrap();
            let legacy = shared(&["/workspace/abc/app"]);
            let output = legacy_sandbox.run(&legacy);
            assert_eq!(output.status, 0, "configured={configured:?}: {output:?}");
            assert_eq!(
                legacy_sandbox.log(),
                format!("clean /workspace/abc/app|/srv/cache|{expected}|/host/xdg\n"),
                "configured={configured:?}"
            );
            assert!(
                legacy
                    .remediation()
                    .contains("MBX_CACHE_DIR=/srv/cache mbx clean"),
                "{}",
                legacy.remediation()
            );
        }
    }

    #[test]
    fn legacy_local_cleanup_finds_any_versioned_private_binary() {
        let sandbox = Sandbox::new(false);
        let legacy_root = sandbox.path("data/mbx");
        sandbox.install_legacy_mbx(&legacy_root.join("1.19.0/x86_64-unknown-linux-musl/mbx"));
        let mut release = shared(&["/workspace/abc/app"]);
        release.legacy_mbx_root = Some(legacy_root);

        let output = sandbox.run(&release);

        assert_eq!(output.status, 0, "{output:?}");
        assert_eq!(
            sandbox.log(),
            "clean /workspace/abc/app|/srv/cache|/srv/cache/targets|/host/xdg\n"
        );
    }

    #[test]
    fn shared_remote_cleanup_finds_legacy_digest_directory_copies() {
        let sandbox = Sandbox::new(false);
        sandbox.install_legacy_mbx(&sandbox.path("home/.cache/mjolnir/mbx/sha256-old/mbx"));
        let release = shared(&["/workspace/abc/app"]);

        let output = sandbox.run(&release);

        assert_eq!(output.status, 0, "{output:?}");
        assert_eq!(
            sandbox.log(),
            "clean /workspace/abc/app|/srv/cache|/srv/cache/targets|/host/xdg\n"
        );
    }

    #[test]
    fn a_bare_host_without_mbx_has_nothing_to_release() {
        let sandbox = Sandbox::new(false);
        let release = BuildStateRelease::managed_checkout(None, &sandbox.path("gone"));

        let output = sandbox.run(&release);

        assert_eq!(output.status, 0, "{output:?}");
        assert_eq!(String::from_utf8_lossy(&output.stdout).trim(), ABSENT);
    }

    #[test]
    fn a_shared_cache_without_mbx_is_a_failure() {
        let sandbox = Sandbox::new(false);

        let output = sandbox.run(&shared(&["/workspace/abc/app"]));

        assert_eq!(output.status, 3, "{output:?}");
    }

    fn bundle_config(destinations: &[&str]) -> Config {
        let mut config = Config::default();
        config.bundles.insert(
            "project".into(),
            mj_core::config::ProjectBundle {
                primary_repo: "app".into(),
                repositories: destinations
                    .iter()
                    .enumerate()
                    .map(|(index, destination)| mj_core::config::ProjectRepository {
                        id: if index == 0 {
                            "app".into()
                        } else {
                            format!("repo{index}")
                        },
                        github: Some(format!("owner/repo{index}")),
                        destination: (*destination).into(),
                        ..Default::default()
                    })
                    .collect(),
            },
        );
        config
    }

    fn container_session(
        id: &str,
        backend_host: Option<&str>,
    ) -> (SessionRecord, targets::TargetLocator) {
        let mut session = crate::database::test_fixtures::checkpoint_test_session(id);
        session.container_workspace = Some(mj_core::targets::new_container_workspace(id).unwrap());
        session.build_cache = Some(mj_core::state::SessionBuildCache {
            host: backend_host.map_or_else(|| "local".to_owned(), |host| format!("ssh:{host}")),
            directory: "/srv/cache".into(),
            max_size: None,
            target_root: None,
        });
        let container_id = targets::resource_name(id).unwrap();
        let workspace_storage = targets::PodmanWorkspaceLocator::ContainerLayer;
        let backend = match backend_host {
            None => targets::TargetLocator::LocalPodman {
                borrowed_from: None,
                container_id,
                workspace_storage,
            },
            Some(host) => targets::TargetLocator::SshPodman {
                ssh: SshTarget {
                    destination: host.into(),
                    ssh_args: Vec::new(),
                    os: Default::default(),
                },
                container_id,
                workspace_storage,
                borrowed_from: None,
            },
        };
        (session, backend)
    }

    #[test]
    fn a_moved_session_keeps_the_build_state_its_live_target_shares() {
        let id = "0123456789abcdef0123456789abcdef";
        let config = bundle_config(&["app"]);
        let (retired, retired_backend) = container_session(id, None);
        let release =
            || BuildStateRelease::for_target(&retired, &retired_backend, &config).unwrap();

        // A destination container on the same host checks out at the same path.
        let (live, live_backend) = container_session(id, None);
        assert!(release().excluding(Some((&live, &live_backend))).is_none());

        // One on another host does not share the retired host's cache.
        let (live, live_backend) = container_session(id, Some("build.test"));
        let kept = release().excluding(Some((&live, &live_backend))).unwrap();
        assert_eq!(
            kept.workspaces,
            [PathBuf::from(format!("/workspace/{id}/app"))]
        );
    }

    #[test]
    fn a_nested_live_root_disables_prefix_cleanup_and_filters_fallback_paths() {
        let id = "0123456789abcdef0123456789abcdef";
        let config = bundle_config(&["app", "lib"]);
        let (retired, retired_backend) = container_session(id, None);
        let mut release =
            BuildStateRelease::for_target(&retired, &retired_backend, &config).unwrap();
        // `for_target` only names a session's own root; this covers a root
        // that would contain the live one anyway.
        release.cleanup_root = Some("/workspace".into());
        release.workspaces = vec![
            PathBuf::from(format!("/workspace/{id}/app")),
            PathBuf::from("/workspace/other/lib"),
        ];
        let (live, live_backend) = container_session(id, None);

        let kept = release.excluding(Some((&live, &live_backend))).unwrap();

        assert_eq!(kept.cleanup_root, None);
        assert_eq!(kept.workspaces, [PathBuf::from("/workspace/other/lib")]);

        let sandbox = Sandbox::with_under_support(true, true);
        let output = sandbox.run(&kept);

        assert_eq!(output.status, 0, "{output:?}");
        assert_eq!(
            sandbox.log(),
            "clean /workspace/other/lib|/srv/cache|/srv/cache/targets|/host/xdg\n"
        );
    }

    #[test]
    fn a_release_root_nested_under_the_live_root_is_discarded() {
        let id = "0123456789abcdef0123456789abcdef";
        let config = bundle_config(&["app"]);
        let (retired, retired_backend) = container_session(id, None);
        let mut release =
            BuildStateRelease::for_target(&retired, &retired_backend, &config).unwrap();
        release.cleanup_root = Some(format!("/workspace/{id}/retired").into());
        release.workspaces = vec![PathBuf::from(format!("/workspace/{id}/retired/app"))];
        let (live, live_backend) = container_session(id, None);

        assert!(release.excluding(Some((&live, &live_backend))).is_none());
    }

    #[test]
    fn move_exclusion_compares_path_components_not_prefix_text() {
        let id = "0123456789abcdef0123456789abcdef";
        let config = bundle_config(&["app"]);
        let (retired, retired_backend) = container_session(id, None);
        let release = BuildStateRelease::for_target(&retired, &retired_backend, &config).unwrap();
        let (mut live, live_backend) = container_session(id, None);
        live.container_workspace = Some(format!("/workspace/{id}-live").into());

        let kept = release.excluding(Some((&live, &live_backend))).unwrap();

        assert_eq!(
            kept.cleanup_root,
            Some(PathBuf::from(format!("/workspace/{id}")))
        );
    }

    #[test]
    fn an_ssh_bare_bundle_uses_its_workspace_as_the_release_root() {
        let id = "0123456789abcdef0123456789abcdef";
        let config = bundle_config(&["app", "nested/lib"]);
        let session = crate::database::test_fixtures::checkpoint_test_session(id);
        let backend = targets::TargetLocator::SshBare {
            ssh: SshTarget {
                destination: "builder.test".into(),
                ssh_args: Vec::new(),
                os: Default::default(),
            },
            workspace: format!(".local/share/hel/workspaces/{id}"),
            worker_id: None,
        };

        let release = BuildStateRelease::for_target(&session, &backend, &config).unwrap();

        assert_eq!(
            release.cleanup_root,
            Some(PathBuf::from(format!(".local/share/hel/workspaces/{id}")))
        );
        assert_eq!(
            release.workspaces,
            [
                PathBuf::from(format!(".local/share/hel/workspaces/{id}/app")),
                PathBuf::from(format!(".local/share/hel/workspaces/{id}/nested/lib")),
            ]
        );
    }

    #[test]
    fn a_workspace_that_is_not_the_sessions_own_has_no_release_root() {
        let id = "0123456789abcdef0123456789abcdef";
        let config = bundle_config(&["app"]);
        let session = crate::database::test_fixtures::checkpoint_test_session(id);
        let shared_bare = targets::TargetLocator::SshBare {
            ssh: SshTarget {
                destination: "builder.test".into(),
                ssh_args: Vec::new(),
                os: Default::default(),
            },
            workspace: "/srv/mj/workspaces".into(),
            worker_id: None,
        };
        assert!(BuildStateRelease::for_target(&session, &shared_bare, &config).is_none());
        let host_bare = targets::TargetLocator::SshHostBare {
            ssh: SshTarget {
                destination: "builder.test".into(),
                ssh_args: Vec::new(),
                os: Default::default(),
            },
            data_root: "/source/data".into(),
        };
        assert!(BuildStateRelease::for_target(&session, &host_bare, &config).is_none());

        let (mut legacy, backend) = container_session(id, None);
        legacy.container_workspace = Some("/workspace".into());
        assert!(BuildStateRelease::for_target(&legacy, &backend, &config).is_none());
    }

    #[test]
    fn a_relative_bare_workspace_resolves_against_home() {
        let sandbox = Sandbox::with_under_support(true, true);
        let release = BuildStateRelease::managed_checkout(
            None,
            Path::new(".local/share/hel/workspaces/gone"),
        );

        let output = sandbox.run(&release);

        assert_eq!(output.status, 0, "{output:?}");
        let home = std::fs::canonicalize(sandbox.path("home")).unwrap();
        assert_eq!(
            sandbox.log(),
            format!(
                "clean --under {}/.local/share/hel/workspaces/gone|||/host/xdg\n",
                home.display()
            )
        );
    }

    #[test]
    fn borrowed_and_unmanaged_targets_have_no_release_root() {
        let id = "0123456789abcdef0123456789abcdef";
        let config = bundle_config(&["app"]);
        let (session, mut borrowed_backend) = container_session(id, None);
        match &mut borrowed_backend {
            targets::TargetLocator::LocalPodman { borrowed_from, .. } => {
                *borrowed_from = Some("owner".into());
            }
            _ => unreachable!(),
        }
        assert!(BuildStateRelease::for_target(&session, &borrowed_backend, &config).is_none());

        let mut unmanaged = crate::database::test_fixtures::checkpoint_test_session(id);
        unmanaged.project_directory = Some("/home/user/project".into());
        let bare_backend = targets::TargetLocator::SshBare {
            ssh: SshTarget {
                destination: "builder.test".into(),
                ssh_args: Vec::new(),
                os: Default::default(),
            },
            workspace: "/home/user/project".into(),
            worker_id: None,
        };
        assert!(BuildStateRelease::for_target(&unmanaged, &bare_backend, &config).is_none());

        // A managed checkout records no project directory either, but it is
        // not a bundle workspace: its root is the checkout, not the bare
        // target's per-session workspace.
        let mut managed = crate::database::test_fixtures::checkpoint_test_session(id);
        managed.project_directory = None;
        managed.managed_worktree = Some(Box::new(mj_core::state::ManagedWorktree {
            kind: mj_core::state::ManagedCheckoutKind::Clone,
            source_project_directory: "/home/user/project".into(),
            source_repository: "/home/user/project".into(),
            worktree_root: format!("/home/user/project/.mj/clones/{id}").into(),
            branch: "main".into(),
            target: mj_core::state::ManagedWorktreeTarget::Local,
            base_commit: None,
        }));
        let workspace_backend = targets::TargetLocator::SshBare {
            ssh: SshTarget {
                destination: "builder.test".into(),
                ssh_args: Vec::new(),
                os: Default::default(),
            },
            workspace: format!(".local/share/hel/workspaces/{id}"),
            worker_id: None,
        };
        assert!(BuildStateRelease::for_target(&managed, &workspace_backend, &config).is_none());
    }
}
