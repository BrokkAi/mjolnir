//! Installing a worker on a Windows SSH host.
//!
//! A Windows host has no `sh`, `ln`, `sha256sum` or `chmod`, so none of the
//! POSIX install scripts run there. This is the one place that knows how a
//! worker binary, its three private files and its profile reach one:
//!
//! - the binary is stored once per build at
//!   `.local\share\hel\worker-binaries\<sha256>\hel.exe` and hard-linked (or
//!   copied) to `<worker-root>\hel.exe`, so a build uploads at most once;
//! - an upload streams the binary as a gzipped tar into `tar.exe`, which
//!   PowerShell lets inherit its stdin, and PowerShell then verifies the
//!   SHA-256 before publishing it;
//! - `launch.json`, `ownership.json` and `peer.json` stream as one tar into
//!   `tar.exe` too. No script reads its own stdin: PowerShell's
//!   `[Console]::OpenStandardInput()` stalls after a few KiB over Windows
//!   OpenSSH;
//! - the profile is a gzipped tar that `tar.exe` unpacks into the profile
//!   home. Windows inherits the user's profile ACL, so nothing narrows file
//!   permissions.
//!
//! Collecting unused store entries is not done on Windows.

use super::*;
use mj_core::targets::{SshTrafficClass, powershell_literal, ssh_windows_powershell_command};

/// PowerShell that sets `$tar` to the Windows `tar.exe` of the host's system
/// directory (`GetSystemDirectoryW`), wherever Windows is installed. It is by
/// absolute path so a `PATH` entry (Git for Windows ships a GNU tar) cannot
/// change what unpacks the archive.
const WINDOWS_TAR: &str = "$tar = [IO.Path]::Combine([Environment]::SystemDirectory, 'tar.exe'); ";

/// A PowerShell statement that unpacks the tar on its stdin into `directory`
/// (relative to the profile directory) with `flags` (`-xf` or `-xzf`). `tar.exe`
/// inherits PowerShell's stdin; see [`ensure_published`].
fn unpack_command(
    ssh: &SshTarget,
    class: SshTrafficClass,
    flags: &str,
    directory: &str,
    purpose: &'static str,
) -> CommandSpec {
    let script = (|| -> Result<String> {
        Ok(format!(
            "{home}{WINDOWS_TAR}$d = P {directory}; & $tar {flags} - -C $d; \
             if ($LASTEXITCODE -ne 0) {{ exit $LASTEXITCODE }}",
            directory = powershell_literal(directory)?,
            home = targets::POWERSHELL_HOME_PATH,
        ))
    })();
    ssh_windows_powershell_command(class, ssh, script).purpose(purpose)
}

/// Link script statuses, as for the POSIX store: the entry is missing, or its
/// bytes do not match the build.
const LINK_MISSING: i32 = 75;
const LINK_DIGEST_MISMATCH: i32 = 77;

/// The SSH target of a locator that is a Windows host.
pub fn windows_host(locator: &targets::TargetLocator) -> Option<&SshTarget> {
    match locator {
        targets::TargetLocator::SshBare { ssh, .. } if ssh.os.is_windows() => Some(ssh),
        _ => None,
    }
}

fn windows_text(path: &Path) -> String {
    mj_core::target_path::text_for_ssh(targets::SshHostOs::Windows, path)
}

fn windows_join(base: &str, name: &str) -> String {
    windows_text(&mj_core::target_path::join_for_ssh(
        targets::SshHostOs::Windows,
        Path::new(base),
        Path::new(name),
    ))
}

/// Install `source` as `destination` (a path under the session's worker root).
pub(super) fn install_windows_worker_binary(
    executor: &impl CommandExecutor,
    ssh: &SshTarget,
    locator: &targets::TargetLocator,
    session_id: &str,
    source: &Path,
    destination: &str,
) -> Result<()> {
    let digest = mj_core::worker_launch::worker_executable_digest(source)?;
    let store = windows_text(&super::store::store_root(locator, session_id)?);
    let published = windows_join(&windows_join(&store, &digest), "hel.exe");
    let mut publish = false;
    for _ in 0..3 {
        if publish {
            ensure_published(executor, ssh, locator, session_id, source, &store, &digest)?;
        }
        let output = executor.execute(&link_command(ssh, &published, destination, &digest))?;
        match output.status {
            0 => return Ok(()),
            LINK_MISSING | LINK_DIGEST_MISMATCH => publish = true,
            _ => bail!(
                "install shared Mjolnir worker: {}",
                String::from_utf8_lossy(&output.stderr).trim()
            ),
        }
    }
    bail!("shared Mjolnir worker repeatedly failed verification during installation")
}

/// Hard-link (else copy) the published build to `destination`, verifying its
/// digest first.
fn link_command(ssh: &SshTarget, published: &str, destination: &str, digest: &str) -> CommandSpec {
    let script = (|| -> Result<String> {
        let published = powershell_literal(published)?;
        let destination = powershell_literal(destination)?;
        let digest = powershell_literal(digest)?;
        Ok(format!(
            "{home}$s = P {published}; $d = P {destination}; {check} \
             New-Item -ItemType Directory -Force -Path (Split-Path -Parent $d) | Out-Null; \
             $t = $d + '.next'; if (Test-Path -LiteralPath $t) {{ Remove-Item -LiteralPath $t -Force }}; \
             try {{ New-Item -ItemType HardLink -Path $t -Target $s | Out-Null }} catch {{ Copy-Item -LiteralPath $s -Destination $t }}; \
             Move-Item -LiteralPath $t -Destination $d -Force",
            check = published_check(&digest),
            home = targets::POWERSHELL_HOME_PATH,
        ))
    })();
    ssh_windows_powershell_command(SshTrafficClass::Control, ssh, script)
        .purpose("link shared Mjolnir worker into session")
}

/// PowerShell that leaves the script when `$s` is not a file holding the build
/// `digest` (a quoted literal): the link statuses above.
fn published_check(digest: &str) -> String {
    format!(
        "if (-not (Test-Path -LiteralPath $s -PathType Leaf)) {{ exit {LINK_MISSING} }}; \
         if ((Get-FileHash -LiteralPath $s -Algorithm SHA256).Hash.ToLowerInvariant() -ne {digest}) {{ exit {LINK_DIGEST_MISMATCH} }}; "
    )
}

/// Whether `published` already holds the build, which another transfer may
/// have put there while this one waited for the gate.
fn already_published(
    executor: &impl CommandExecutor,
    ssh: &SshTarget,
    published: &str,
    digest: &str,
) -> Result<bool> {
    let script = (|| -> Result<String> {
        Ok(format!(
            "{home}$s = P {published}; {check}",
            published = powershell_literal(published)?,
            check = published_check(&powershell_literal(digest)?),
            home = targets::POWERSHELL_HOME_PATH,
        ))
    })();
    let command = ssh_windows_powershell_command(SshTrafficClass::Control, ssh, script)
        .purpose("check the shared Mjolnir worker store");
    let output = executor.execute(&command)?;
    match output.status {
        0 => Ok(true),
        LINK_MISSING | LINK_DIGEST_MISMATCH => Ok(false),
        _ => bail!(
            "check the shared Mjolnir worker store: {}",
            String::from_utf8_lossy(&output.stderr).trim()
        ),
    }
}

/// Upload a build into the store unless another transfer already did.
fn ensure_published(
    executor: &impl CommandExecutor,
    ssh: &SshTarget,
    locator: &targets::TargetLocator,
    session_id: &str,
    source: &Path,
    store: &str,
    digest: &str,
) -> Result<()> {
    let directory = windows_join(store, digest);
    let gate = super::store::store_gate(locator, &directory);
    let _guard = super::store::lock_gate(executor, &gate, session_id, "publish a worker build")?;
    // Whoever held the gate before this may have published the build.
    if already_published(executor, ssh, &windows_join(&directory, "hel.exe"), digest)? {
        return Ok(());
    }
    let upload = windows_join(
        store,
        &format!(
            ".upload-{}",
            mj_core::relay::new_command_id("worker-store")?
        ),
    );
    let script = (|| -> Result<String> {
        let store = powershell_literal(store)?;
        let upload = powershell_literal(&upload)?;
        let digest = powershell_literal(digest)?;
        Ok(format!(
            "{home}{WINDOWS_TAR}$store = P {store}; $up = P {upload}; $dg = {digest}; \
             function Sha256Of($f) {{ (Get-FileHash -LiteralPath $f -Algorithm SHA256).Hash.ToLowerInvariant() }}; \
             New-Item -ItemType Directory -Force -Path $up | Out-Null; \
             try {{ \
             $f = Join-Path $up 'hel.exe'; \
             & $tar -xzf - -C $up; if ($LASTEXITCODE -ne 0) {{ exit $LASTEXITCODE }}; \
             if ((Sha256Of $f) -ne $dg) {{ [Console]::Error.WriteLine('uploaded Mjolnir worker digest mismatch'); exit 77 }}; \
             $pub = Join-Path $store $dg; $pf = Join-Path $pub 'hel.exe'; \
             $lf = Join-Path $store ('.' + $dg + '.lock'); $lk = $null; $backoff = 50; \
             while (-not $lk) {{ try {{ $lk = [IO.File]::Open($lf, [IO.FileMode]::OpenOrCreate, [IO.FileAccess]::ReadWrite, [IO.FileShare]::None) }} \
             catch {{ $e = if ($_.Exception.InnerException) {{ $_.Exception.InnerException }} else {{ $_.Exception }}; \
             if (-not ($e -is [IO.IOException]) -or (($e.HResult -band 0xFFFF) -notin 32, 33)) {{ throw }}; \
             Start-Sleep -Milliseconds $backoff; if ($backoff -lt 250) {{ $backoff += 50 }} }} }}; \
             try {{ \
             if (-not ((Test-Path -LiteralPath $pf -PathType Leaf) -and ((Sha256Of $pf) -eq $dg))) {{ \
             if (Test-Path -LiteralPath $pub) {{ Remove-Item -LiteralPath $pub -Recurse -Force }}; \
             [IO.Directory]::Move($up, $pub) }} \
             }} finally {{ $lk.Dispose() }} \
             }} finally {{ if (Test-Path -LiteralPath $up) {{ Remove-Item -LiteralPath $up -Recurse -Force }} }}",
            home = targets::POWERSHELL_HOME_PATH,
        ))
    })();
    let command = ssh_windows_powershell_command(SshTrafficClass::Bulk, ssh, script)
        .purpose("stage replacement Mjolnir worker");
    // The bytes go to `tar.exe`, which inherits PowerShell's stdin. A PowerShell
    // read of its own stdin (`[Console]::OpenStandardInput()`) stalls after a
    // few KiB over Windows OpenSSH, so no script reads the stream itself. The
    // remote end has no `gzip`, so the archive is gzipped here.
    let mut input = files_archive(&[(source.to_path_buf(), "hel.exe")], true)
        .with_context(|| format!("archive worker binary {}", source.display()))?;
    let output =
        targets::WithoutDeadline::new(executor).execute_with_stdin(&command, &mut input)?;
    targets::checked_command_output(&command, output)?;
    Ok(())
}

/// Create the worker root and profile home, then stream the worker's private
/// files and the profile into them.
#[allow(clippy::too_many_arguments)]
pub(super) fn install_worker_over_windows_ssh(
    executor: &impl CommandExecutor,
    ssh: &SshTarget,
    worker_root: &str,
    profile_home: &str,
    launch_config: &Path,
    ownership: &Path,
    profile_stage: &Path,
) -> Result<()> {
    let directories = (|| -> Result<String> {
        Ok(format!(
            "{home}foreach ($d in @({}, {})) {{ New-Item -ItemType Directory -Force -Path (P $d) | Out-Null }}",
            powershell_literal(worker_root)?,
            powershell_literal(profile_home)?,
            home = targets::POWERSHELL_HOME_PATH,
        ))
    })();
    execute_checked(
        executor,
        ssh_windows_powershell_command(SshTrafficClass::Control, ssh, directories)
            .purpose("create SSH worker directories"),
    )?;
    // One archive for the three files, unpacked straight into the new worker
    // root: no worker runs there yet, so nothing reads them half-written.
    let mut private = files_archive(
        &[
            (launch_config.to_path_buf(), "launch.json"),
            (ownership.to_path_buf(), "ownership.json"),
            (
                ownership.with_file_name(mj_core::worker_launch::WORKER_PEER_FILE),
                "peer.json",
            ),
        ],
        false,
    )?;
    let command = unpack_command(
        ssh,
        SshTrafficClass::Control,
        "-xf",
        worker_root,
        "upload SSH worker files",
    );
    let output = executor
        .execute_with_stdin(&command, &mut private)
        .context("stream private worker files")?;
    targets::checked_command_output(&command, output)?;
    // `profile_home` is the directory the tar unpacks into, created above.
    let mut archive = profile_archive(profile_stage)?;
    let command = unpack_command(
        ssh,
        SshTrafficClass::Bulk,
        "-xzf",
        profile_home,
        "install SSH harness profile allowlist",
    )
    .stage(ProvisionStage::Syncing);
    // The byte stream takes as long as the link needs; an operation deadline
    // would cut a progressing transfer off (#1571). A cancellation still stops it.
    let output = executor
        .execute_with_stdin_without_deadline(&command, &mut archive)
        .context("stream staged harness profile archive")?;
    targets::checked_command_output(&command, output)?;
    Ok(())
}

/// A tar of `files` (source path, name inside), gzipped when `gzip`. It is a
/// temporary file, so it is complete before the first byte is sent.
fn files_archive(files: &[(PathBuf, &str)], gzip: bool) -> Result<std::fs::File> {
    use std::io::Seek;
    let mut file = tempfile::tempfile().context("create private archive")?;
    if gzip {
        let encoder = flate2::write::GzEncoder::new(&mut file, flate2::Compression::fast());
        let mut archive = tar::Builder::new(encoder);
        append_files(&mut archive, files)?;
        archive.into_inner()?.finish().context("finish archive")?;
    } else {
        let mut archive = tar::Builder::new(&mut file);
        append_files(&mut archive, files)?;
        archive.finish().context("finish archive")?;
    }
    file.rewind()?;
    Ok(file)
}

fn append_files<W: std::io::Write>(
    archive: &mut tar::Builder<W>,
    files: &[(PathBuf, &str)],
) -> Result<()> {
    for (source, name) in files {
        archive
            .append_path_with_name(source, name)
            .with_context(|| format!("archive {}", source.display()))?;
    }
    Ok(())
}

/// The staged profile as a gzipped tar of its files. Links are followed, so a
/// shared login or skill arrives as the file it names.
fn profile_archive(stage: &Path) -> Result<std::fs::File> {
    use std::io::Seek;
    let mut file = tempfile::tempfile().context("create private profile archive")?;
    let gzip = flate2::write::GzEncoder::new(&mut file, flate2::Compression::fast());
    let mut archive = tar::Builder::new(gzip);
    archive.follow_symlinks(true);
    archive.append_dir_all(".", stage)?;
    archive
        .into_inner()?
        .finish()
        .context("finish profile archive")?;
    file.rewind()?;
    Ok(file)
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::io::Read;
    use std::sync::Mutex;

    /// A Windows host that answers each command from a script of statuses and
    /// keeps what the daemon sent: the decoded script (or command line) and
    /// the stdin bytes.
    struct Host {
        link_statuses: Mutex<Vec<i32>>,
        /// What the check of the published entry answers, in order; a build
        /// nobody published meanwhile (75) after that.
        check_statuses: Mutex<Vec<i32>>,
        seen: Mutex<Vec<(String, Vec<u8>)>>,
    }

    impl Host {
        fn new(link_statuses: &[i32]) -> Self {
            Self::with_checks(link_statuses, &[])
        }

        fn with_checks(link_statuses: &[i32], check_statuses: &[i32]) -> Self {
            Self {
                link_statuses: Mutex::new(link_statuses.to_vec()),
                check_statuses: Mutex::new(check_statuses.to_vec()),
                seen: Mutex::default(),
            }
        }
    }

    impl CommandExecutor for Host {
        fn pause_deadline(&self) -> mj_core::targets::DeadlinePause {
            mj_core::targets::DeadlinePause::none()
        }

        fn cancellation_requested_without_deadline(&self) -> bool {
            false
        }

        fn execute_without_deadline(
            &self,
            command: &CommandSpec,
        ) -> Result<mj_core::targets::CommandOutput> {
            self.execute(command)
        }

        fn execute_with_stdin_without_deadline(
            &self,
            command: &CommandSpec,
            input: &mut (dyn Read + Send),
        ) -> Result<mj_core::targets::CommandOutput> {
            self.execute_with_stdin(command, input)
        }

        fn execute(&self, command: &CommandSpec) -> Result<mj_core::targets::CommandOutput> {
            self.execute_with_stdin(command, &mut std::io::empty())
        }

        fn execute_with_stdin(
            &self,
            command: &CommandSpec,
            input: &mut (dyn Read + Send),
        ) -> Result<mj_core::targets::CommandOutput> {
            // Every command this install makes must be one a Windows host accepts.
            command.refuse_unsupported_host(targets::SshHostOs::Windows)?;
            let mut bytes = Vec::new();
            input.read_to_end(&mut bytes)?;
            let line = command.args.last().cloned().unwrap_or_default();
            let script = targets::decode_powershell_command(&line).unwrap_or(line);
            let status = if script.contains("HardLink") {
                self.link_statuses.lock().unwrap().remove(0)
            } else if script.contains("Get-FileHash") && !script.contains("& $tar") {
                let mut checks = self.check_statuses.lock().unwrap();
                if checks.is_empty() {
                    75
                } else {
                    checks.remove(0)
                }
            } else {
                0
            };
            self.seen.lock().unwrap().push((script, bytes));
            Ok(mj_core::targets::CommandOutput {
                status,
                stdout: Vec::new(),
                stderr: Vec::new(),
            })
        }
    }

    fn windows_locator() -> targets::TargetLocator {
        targets::TargetLocator::SshBare {
            ssh: SshTarget {
                destination: "dev@win.test".into(),
                ssh_args: Vec::new(),
                os: targets::SshHostOs::Windows,
            },
            workspace: r".local\share\hel\workspaces\0123456789abcdef".into(),
            worker_id: None,
        }
    }

    const SESSION: &str = "0123456789abcdef";

    // The worker is 300 KiB, well over a 64 KiB pipe buffer, so the gzip
    // stream is only complete if it is fed and drained concurrently.
    /// The characters of the `powershell.exe -EncodedCommand` line a script
    /// becomes: the preferences it is given, in UTF-16 base64.
    fn command_line_length(script: &str) -> usize {
        let text = format!(
            "$ProgressPreference = 'SilentlyContinue'; $ErrorActionPreference = 'Stop'; {script}"
        );
        "powershell.exe -NoProfile -NonInteractive -InputFormat None -OutputFormat Text -EncodedCommand ".len()
            + text.encode_utf16().count() * 2 * 4 / 3
    }

    #[test]
    fn a_build_missing_from_the_windows_store_is_uploaded_once_verified_and_linked() {
        let directory = tempfile::tempdir().unwrap();
        let source = directory.path().join("mj-worker.exe");
        let payload: Vec<u8> = (0..300 * 1024)
            .map(|index| (index * 31 % 251) as u8)
            .collect();
        std::fs::write(&source, &payload).unwrap();
        let digest = mj_core::worker_launch::worker_executable_digest(&source).unwrap();
        let destination = format!(r".local\share\hel\workers\{SESSION}\hel.exe");

        // Cache miss, then published: link (missing), recheck under the gate
        // (still missing), upload, link.
        let host = Host::new(&[75, 0]);
        install_windows_worker_binary(
            &host,
            windows_host(&windows_locator()).unwrap(),
            &windows_locator(),
            SESSION,
            &source,
            &destination,
        )
        .unwrap();
        let seen = host.seen.lock().unwrap();
        assert_eq!(seen.len(), 4);
        let (upload_script, upload_input) = &seen[2];
        // `tar.exe` of the system directory reads the stream; PowerShell never
        // reads its own stdin.
        assert!(
            upload_script.contains("[Environment]::SystemDirectory")
                && upload_script.contains("& $tar -xzf - -C $up")
                && upload_script.contains(&digest)
        );
        assert!(
            !upload_script.contains("OpenStandardInput"),
            "{upload_script}"
        );
        // Another daemon may publish the same build to the same login: the
        // check and the move happen under a lock file no one else can open,
        // waited for only while it is held, and released on every exit.
        let at = |needle: &str| {
            upload_script
                .find(needle)
                .unwrap_or_else(|| panic!("{needle}: {upload_script}"))
        };
        assert!(upload_script.contains("[IO.FileShare]::None"));
        assert!(upload_script.contains("($e.HResult -band 0xFFFF) -notin 32, 33"));
        assert!(
            upload_script.contains("{ throw }"),
            "other errors do not spin"
        );
        assert!(
            upload_script.contains("$_.Exception.InnerException"),
            "PowerShell 5.1 wraps it"
        );
        assert!(
            !upload_script.contains("Remove-Item -LiteralPath $lf"),
            "the lock file stays"
        );
        let lock = at("[IO.File]::Open($lf");
        let recheck = at("(Sha256Of $pf) -eq $dg");
        let replace = at("Remove-Item -LiteralPath $pub");
        let rename = at("[IO.Directory]::Move($up, $pub)");
        let release = at("$lk.Dispose()");
        assert!(lock < recheck && recheck < replace && replace < rename && rename < release);
        // The line, with the start marker added, must fit cmd.exe's limit.
        assert!(command_line_length(upload_script) + 1500 < 8191);
        let mut entries = tar::Archive::new(flate2::read::GzDecoder::new(upload_input.as_slice()));
        let mut decoded = Vec::new();
        let mut entry = entries.entries().unwrap().next().unwrap().unwrap();
        assert_eq!(entry.path().unwrap().to_string_lossy(), "hel.exe");
        entry.read_to_end(&mut decoded).unwrap();
        assert_eq!(decoded, payload);
        for (script, _) in [&seen[0], &seen[3]] {
            assert!(
                script.contains(&format!(
                    r".local\share\hel\worker-binaries\{digest}\hel.exe"
                )),
                "{script}"
            );
            assert!(script.contains(&digest) && script.contains(&destination));
        }

        // Another transfer published the build while this one waited for the
        // gate: nothing is archived or sent, and the build still links.
        let raced = Host::with_checks(&[75, 0], &[0]);
        install_windows_worker_binary(
            &raced,
            windows_host(&windows_locator()).unwrap(),
            &windows_locator(),
            SESSION,
            &source,
            &destination,
        )
        .unwrap();
        let seen = raced.seen.lock().unwrap();
        assert_eq!(seen.len(), 3, "link, recheck, link");
        assert!(
            seen.iter()
                .all(|(script, input)| input.is_empty() && !script.contains("-xzf"))
        );
        assert!(seen[2].0.contains("HardLink"));
        drop(seen);

        // A published build links without any upload.
        let hit = Host::new(&[0]);
        install_windows_worker_binary(
            &hit,
            windows_host(&windows_locator()).unwrap(),
            &windows_locator(),
            SESSION,
            &source,
            &destination,
        )
        .unwrap();
        assert_eq!(hit.seen.lock().unwrap().len(), 1);

        // A store entry that never verifies is reported, not retried forever.
        let corrupt = Host::new(&[77, 77, 77]);
        let error = install_windows_worker_binary(
            &corrupt,
            windows_host(&windows_locator()).unwrap(),
            &windows_locator(),
            SESSION,
            &source,
            &destination,
        )
        .unwrap_err();
        assert!(error.to_string().contains("repeatedly failed verification"));
    }

    #[test]
    fn a_windows_session_gets_its_private_files_and_profile_without_a_posix_command() {
        let directory = tempfile::tempdir().unwrap();
        let launch = directory.path().join("launch.json");
        let ownership = directory.path().join("ownership.json");
        std::fs::write(&launch, br#"{"cwd":"C:\\repo"}"#).unwrap();
        std::fs::write(&ownership, b"{\"session_id\":\"s\"}").unwrap();
        std::fs::write(
            directory
                .path()
                .join(mj_core::worker_launch::WORKER_PEER_FILE),
            b"{\"peer\":1}",
        )
        .unwrap();
        let profile = directory.path().join("profile");
        std::fs::create_dir_all(profile.join("skills/one")).unwrap();
        std::fs::write(profile.join("config.toml"), "model = \"m\"\n").unwrap();
        // A link is installed as the file it names, whatever the host's links are.
        let shared = directory.path().join("shared-login");
        std::fs::write(&shared, "login").unwrap();
        // (Creating a symlink on Windows needs a privilege CI does not hold.)
        #[cfg(unix)]
        std::os::unix::fs::symlink(&shared, profile.join("auth.json")).unwrap();
        #[cfg(not(unix))]
        std::fs::copy(&shared, profile.join("auth.json")).unwrap();
        std::fs::write(profile.join("skills/one/SKILL.md"), "skill").unwrap();

        let host = Host::new(&[]);
        let root = format!(r".local\share\hel\workers\{SESSION}");
        let home = format!(r".local\share\hel\profiles\{SESSION}");
        install_worker_over_windows_ssh(
            &host,
            windows_host(&windows_locator()).unwrap(),
            &root,
            &home,
            &launch,
            &ownership,
            &profile,
        )
        .unwrap();
        let seen = host.seen.lock().unwrap();
        assert_eq!(seen.len(), 3);
        assert!(seen[0].0.contains("New-Item -ItemType Directory"));
        let (private, files) = &seen[1];
        assert!(
            private.contains(&format!(
                "$tar = [IO.Path]::Combine([Environment]::SystemDirectory, 'tar.exe'); $d = P '{root}'; & $tar -xf - -C $d; if ($LASTEXITCODE -ne 0) {{ exit $LASTEXITCODE }}"
            )),
            "{private}"
        );
        // Anchored to the profile directory, and no hard-coded Windows path.
        assert!(private.contains("$env:USERPROFILE") && !private.contains(r"C:\WINDOWS"));
        let mut unpacked = std::collections::BTreeMap::new();
        for entry in tar::Archive::new(files.as_slice()).entries().unwrap() {
            let mut entry = entry.unwrap();
            let mut bytes = Vec::new();
            entry.read_to_end(&mut bytes).unwrap();
            unpacked.insert(entry.path().unwrap().to_string_lossy().into_owned(), bytes);
        }
        assert_eq!(unpacked["launch.json"], br#"{"cwd":"C:\\repo"}"#);
        assert_eq!(unpacked["ownership.json"], b"{\"session_id\":\"s\"}");
        assert_eq!(unpacked["peer.json"], b"{\"peer\":1}");
        let (tar, archive) = &seen[2];
        assert!(
            tar.contains(&format!(
                "$tar = [IO.Path]::Combine([Environment]::SystemDirectory, 'tar.exe'); $d = P '{home}'; & $tar -xzf - -C $d; if ($LASTEXITCODE -ne 0) {{ exit $LASTEXITCODE }}"
            )),
            "{tar}"
        );
        let mut unpacked = std::collections::BTreeMap::new();
        let mut entries = tar::Archive::new(flate2::read::GzDecoder::new(archive.as_slice()));
        for entry in entries.entries().unwrap() {
            let mut entry = entry.unwrap();
            let mut text = String::new();
            let _ = entry.read_to_string(&mut text);
            unpacked.insert(entry.path().unwrap().to_string_lossy().into_owned(), text);
        }
        assert_eq!(unpacked["config.toml"], "model = \"m\"\n");
        assert_eq!(unpacked["auth.json"], "login");
        assert_eq!(unpacked["skills/one/SKILL.md"], "skill");
    }

    // The worker's root is relative to the profile directory, which OpenSSH
    // need not start in.
    #[test]
    fn the_installed_worker_probe_changes_into_the_profile_directory() {
        let host = Host::new(&[]);
        let root = format!(r".local\share\hel\workers\{SESSION}");
        assert!(
            super::super::process::worker_binary_probe_failure(&host, &windows_locator(), &root)
                .is_none()
        );
        let seen = host.seen.lock().unwrap();
        assert_eq!(
            seen[0].0,
            format!(r#"cd /d "%USERPROFILE%" && "{root}\hel.exe" "--version""#)
        );
    }
}
