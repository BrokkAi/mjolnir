use super::*;
use std::sync::OnceLock;
use std::sync::atomic::{AtomicU64, Ordering};

/// Claude Code's switch for its auto-memory directory and memory reminder.
pub const CLAUDE_DISABLE_AUTO_MEMORY_ENV: &str = "CLAUDE_CODE_DISABLE_AUTO_MEMORY";

pub fn project_memory_launch(
    session: &mj_core::state::SessionRecord,
    checkout: &mj_core::state::Checkout<'_>,
    bundle: Option<&ProjectBundle>,
    workspace: &(String, Vec<String>),
    target_profile_home: &str,
    parent_worktree: Option<&mj_core::state::ManagedWorktree>,
    pinned_key: Option<&str>,
) -> Result<ProjectMemoryLaunchConfig> {
    // A sub-agent works in its owner's checkout. For an isolated owner that is
    // the owner's own clone, not the project, so the child takes the owner's
    // checkout for its identity and shares the owner's memory (R10-4).
    let project_key = if let Some(project) = &session.project {
        project.memory_identity()?.key()?
    } else if let Some(key) = pinned_key {
        key.to_owned()
    } else {
        ProjectMemoryIdentity::for_legacy_session(session, checkout, bundle, parent_worktree)?
            .key()?
    };
    let replica_slug = project_memory_replica_slug(&project_key, &session.id);
    let project_root = mj_core::target_path::join(
        Path::new(target_profile_home),
        &Path::new("projects").join(replica_slug),
    );
    let root = mj_core::target_path::join(&project_root, Path::new("memory"));
    let baseline_root =
        mj_core::target_path::join(&project_root, Path::new(".hel-memory-baseline"));
    let mut repository_roots = std::collections::BTreeMap::new();
    if let Some(bundle) = bundle {
        let target_roots =
            std::iter::once(workspace.0.as_str()).chain(workspace.1.iter().map(String::as_str));
        let repositories = std::iter::once(bundle.primary().context("bundle primary is missing")?)
            .chain(
                bundle
                    .repositories
                    .iter()
                    .filter(|repository| repository.id != bundle.primary_repo),
            );
        repository_roots.extend(
            repositories
                .zip(target_roots)
                .map(|(repository, root)| (repository.id.clone(), PathBuf::from(root))),
        );
    }
    Ok(ProjectMemoryLaunchConfig {
        history_socket: None,
        project_key,
        root,
        baseline_root,
        repository_roots,
        mcp_delivery: ProjectMemoryMcpDelivery::Acp,
    })
}

pub fn project_memory_replica_slug(project_key: &str, session_id: &str) -> String {
    format!("hel-{}-{session_id}", &project_key[..16])
}

pub fn project_memory_mcp_delivery(
    harness: mj_core::config::HarnessKind,
    target: &targets::TargetLocator,
) -> ProjectMemoryMcpDelivery {
    if harness == mj_core::config::HarnessKind::Kimi
        && !matches!(target, targets::TargetLocator::LocalBare { .. })
    {
        ProjectMemoryMcpDelivery::HarnessProfile
    } else {
        ProjectMemoryMcpDelivery::Acp
    }
}

pub fn canonical_memory_root(project_key: &str) -> PathBuf {
    DataLayout::current()
        .projects_dir()
        .join(project_key)
        .join("memory")
}

pub fn stage_memory_seed(memory: &ProjectMemoryLaunchConfig, seed: &Path) -> Result<()> {
    let snapshot =
        mj_core::project_memory::read_canonical(&canonical_memory_root(&memory.project_key))?;
    // An empty snapshot still needs a directory to transfer to the worker.
    std::fs::create_dir_all(seed)?;
    mj_core::project_memory::render_memory_tree(seed, &snapshot, false)?;
    Ok(())
}

/// Read the canonical-memory snapshot already copied into this launch's stage.
pub fn staged_memory_index(seed: &Path) -> Result<Option<String>> {
    mj_core::project_memory::ProjectMemoryStore::new(seed).startup_index()
}

/// Final entry of a complete seed stream. The target scripts name the same file.
const SEED_COMPLETE_MARKER: &str = ".memory-seed-complete";

/// The start of every target script: derives `parent` from the destination
/// (`$1`) and takes the exclusive lock on `.memory-seed.lock` (fd 9, held
/// until the shell exits).
macro_rules! seed_lock_prelude {
    () => {
        r#"set -e
umask 077
case "$1" in
    */*) parent=${1%/*}; [ -n "$parent" ] || parent=/ ;;
    *) parent=. ;;
esac
mkdir -p -- "$parent"
lock="${parent%/}/.memory-seed.lock"
exec 9>>"$lock"
if command -v flock >/dev/null 2>&1; then
    flock -x 9 </dev/null
elif command -v perl >/dev/null 2>&1; then
    perl -MFcntl=:flock -e 'open(my $f, ">>&=", 9) or die $!; flock($f, LOCK_EX) or die $!' </dev/null
elif command -v python3 >/dev/null 2>&1; then
    python3 -c 'import fcntl; fcntl.flock(9, fcntl.LOCK_EX)' </dev/null
else
    echo "install_memory_seed requires flock, perl, or python3 to serialize target staging" >&2
    exit 1
fi
"#
    };
}

/// Refuses an attempt that a newer publication of this daemon already
/// overtook. `.memory-seed.lock` holds `<boot> <seq>` of the last publication,
/// written in place (never unlinked). `$3` is this daemon's boot id and `$4`
/// the attempt's sequence number: ordering needs no clock, only that a daemon's
/// attempts count up. A lock file that is empty or malformed overtakes nothing.
macro_rules! seed_attempt_guard {
    () => {
        r#"prev_boot=
prev_seq=
read -r prev_boot prev_seq < "$lock" || true
case "$prev_seq" in ''|*[!0-9]*) prev_boot=; prev_seq= ;; esac
if [ "$prev_boot" = "$3" ] && [ "$4" -lt "$prev_seq" ]; then
    echo "project memory seed attempt was superseded by a newer publication" >&2
    exit 1
fi
"#
    };
}

/// Step 1, with the tar on stdin: extract into `$2` and check the stream was
/// whole. Sweeps only this daemon's older attempts (`$3` boot, `$4` sequence),
/// so a delayed stage of an overtaken or earlier-daemon attempt can never
/// delete the staged tree of the attempt that is about to publish. Never
/// touches `$1`.
const STAGE_SCRIPT: &str = concat!(
    seed_lock_prelude!(),
    seed_attempt_guard!(),
    r#"for stale in "${parent%/}"/.memory-seed-stage-*; do
    [ -e "$stale" ] || [ -L "$stale" ] || continue
    rest=${stale##*/}
    rest=${rest#.memory-seed-stage-}
    case "$rest" in *-*) ;; *) continue ;; esac
    eb=${rest%-*}
    es=${rest##*-}
    case "$es" in ''|*[!0-9]*) continue ;; esac
    if [ "$eb" = "$3" ] && [ "$es" -lt "$4" ]; then
        rm -rf -- "$stale"
    fi
done
tmp="${parent%/}/$2"
mkdir -- "$tmp"
trap 'rm -rf -- "$tmp"' EXIT
trap 'exit 1' HUP INT TERM
tar -xf - -C "$tmp"
if [ ! -f "$tmp/.memory-seed-complete" ]; then
    echo "the project memory seed stream ended early" >&2
    exit 1
fi
trap - EXIT HUP INT TERM"#
);

/// Step 2: replace `$1` with the staged `$2`, if it is still the staged,
/// complete tree and no newer attempt of this daemon published. Records the
/// publication and sweeps staging directories that are not a newer attempt's.
const PUBLISH_SCRIPT: &str = concat!(
    seed_lock_prelude!(),
    seed_attempt_guard!(),
    r#"tmp="${parent%/}/$2"
if [ ! -d "$tmp" ] || [ ! -f "$tmp/.memory-seed-complete" ]; then
    echo "project memory seed staging was superseded or removed before publication" >&2
    exit 1
fi
rm -f -- "$tmp/.memory-seed-complete"
rm -rf -- "$1"
mv -- "$tmp" "$1"
printf '%s %s\n' "$3" "$4" > "$lock"
for stale in "${parent%/}"/.memory-seed-stage-* "${parent%/}"/.memory-seed-stage.*; do
    [ -e "$stale" ] || [ -L "$stale" ] || continue
    name=${stale##*/}
    case "$name" in
        .memory-seed-stage-*)
            rest=${name#.memory-seed-stage-}
            case "$rest" in
                *-*)
                    eb=${rest%-*}
                    es=${rest##*-}
                    case "$es" in
                        ''|*[!0-9]*) ;;
                        *) if [ "$eb" = "$3" ] && [ "$es" -gt "$4" ]; then continue; fi ;;
                    esac
                    ;;
            esac
            ;;
    esac
    rm -rf -- "$stale"
done"#
);

/// Discards this attempt's own staging directory, whatever its state.
const DISCARD_SCRIPT: &str = concat!(seed_lock_prelude!(), r#"rm -rf -- "${parent%/}/$2""#);

/// The seed as a tar stream whose last entry proves it is whole. `tar -x`
/// accepts a stream that ends between entries, so a cut stream would stage
/// part of the tree; only a complete one reaches the marker.
fn seed_archive(seed: &Path) -> Result<Vec<u8>> {
    let mut archive = tar::Builder::new(Vec::new());
    archive.append_dir_all(".", seed)?;
    let mut marker = tar::Header::new_gnu();
    marker.set_size(0);
    marker.set_mode(0o600);
    archive.append_data(&mut marker, SEED_COMPLETE_MARKER, std::io::empty())?;
    Ok(archive.into_inner()?)
}

/// Random identity of this process for the target's attempt ordering. It has no
/// `-`, which the scripts use to split a staging name.
fn seed_boot_id() -> Result<&'static str> {
    static BOOT: OnceLock<String> = OnceLock::new();
    if let Some(boot) = BOOT.get() {
        return Ok(boot);
    }
    let mut bytes = [0_u8; 8];
    getrandom::fill(&mut bytes)
        .map_err(|error| anyhow::anyhow!("generate the project memory seed boot id: {error}"))?;
    Ok(BOOT.get_or_init(|| mj_core::hex::lower_hex(bytes)))
}

/// Transfer the seed independently of the profile overlay.
///
/// Two target commands, each under the target's `.memory-seed.lock`. Stage
/// extracts the stream into a private directory and reports success only after
/// the whole stream, including the gzip trailer an SSH link adds, was
/// accepted. Publish then swaps that directory in, and refuses unless it is
/// still the complete staged tree. Attempts are ordered by `(boot, sequence)`,
/// not by time: a stage removes only this daemon's earlier attempts and
/// refuses to run after a newer one published, so a delayed command of an
/// abandoned attempt can never delete the directory its retry is about to
/// publish, and publish never installs an overtaken attempt. A failed attempt
/// discards its own directory.
pub fn install_memory_seed(
    executor: &impl CommandExecutor,
    locator: &targets::TargetLocator,
    session_id: &str,
    seed: &Path,
    destination: &Path,
) -> Result<()> {
    static STAGING_COUNTER: AtomicU64 = AtomicU64::new(0);

    let bytes = seed_archive(seed)?;
    let boot = seed_boot_id()?;
    let sequence = STAGING_COUNTER.fetch_add(1, Ordering::Relaxed) + 1;
    let staging_name = format!(".memory-seed-stage-{boot}-{sequence}");
    // The lock serializes stage, publish and discard. The local
    // `worker_lifecycle` owner does not cover a cancelled or disconnected SSH
    // command that is still finishing on the target: a retry could otherwise
    // sweep the previous shell's staging directory or remove the retry's newly
    // installed seed. The lock lives on fd 9 for the whole script, so the
    // kernel releases it when the shell (and any inherited `tar`) exits, even
    // after SIGKILL. Never unlink the lock file: a new inode would no longer
    // exclude an overlapping holder.
    let command = |class, script: &str, purpose: &'static str| {
        targets::command_on_locator(
            class,
            locator,
            session_id,
            vec![
                "sh".into(),
                "-c".into(),
                script.into(),
                "mj-memory-seed".into(),
                destination.to_string_lossy().into_owned(),
                staging_name.clone(),
                boot.to_owned(),
                sequence.to_string(),
            ],
            purpose,
        )
    };
    // The stream crosses SSH gzipped: the SSH host's `gzip -d` runs outside
    // the target script and its status joins the command's.
    let stage = command(
        mj_core::targets::SshTrafficClass::Bulk,
        STAGE_SCRIPT,
        "install project memory seed",
    )?
    .gzip_ssh_stdin();
    let publish = command(
        mj_core::targets::SshTrafficClass::Control,
        PUBLISH_SCRIPT,
        "publish project memory seed",
    )?;
    let installed = (|| -> Result<()> {
        // The byte stream takes as long as the link needs, so the operation
        // deadline excludes it. Cancellation still stops it, and the daemon's
        // byte-progress stall bound covers a transfer that stops moving.
        let output = targets::WithoutDeadline::new(executor)
            .execute_with_stdin(&stage, &mut bytes.as_slice())?;
        targets::checked_command_output(&stage, output)?;
        // The swap is quick metadata work and stays under the deadline.
        let output = executor.execute(&publish)?;
        targets::checked_command_output(&publish, output)?;
        Ok(())
    })();
    if installed.is_err() {
        // The next stage sweeps whatever this cleanup cannot remove.
        let discard = command(
            mj_core::targets::SshTrafficClass::Control,
            DISCARD_SCRIPT,
            "discard staged project memory seed",
        )?;
        match executor.execute_cleanup(&discard) {
            Ok(output) if output.status == 0 => {}
            other => tracing::warn!(result = ?other, "project memory seed cleanup failed"),
        }
    }
    installed
}

#[cfg(all(test, unix))]
mod tests {
    use super::*;
    use std::sync::{Mutex, mpsc};

    enum Transfer {
        Paused {
            reached: mpsc::Sender<()>,
            release: Mutex<mpsc::Receiver<()>>,
            /// Replaces `PATH` for the target command, to exercise a branch of
            /// the lock acquisition that the host's own `PATH` would not take.
            restricted_path: Option<std::path::PathBuf>,
        },
        Truncated,
        /// Another attempt sweeps this one's staging directory before its
        /// publish step runs.
        Superseded {
            parent: std::path::PathBuf,
        },
    }

    struct LocalTransfer(Transfer);

    /// Releases a paused transfer when dropped, so a failed assertion cannot
    /// leave its thread waiting forever.
    struct ReleaseOnDrop(Option<mpsc::Sender<()>>);

    impl ReleaseOnDrop {
        fn release(&mut self) {
            if let Some(tx) = self.0.take() {
                let _ = tx.send(());
            }
        }
    }

    impl Drop for ReleaseOnDrop {
        fn drop(&mut self) {
            self.release();
        }
    }

    /// Pauses the stdin stream once it has fed `tar` enough to have started
    /// extracting, then waits until the test releases it.
    struct PausedRead<'a> {
        input: &'a mut (dyn Read + Send),
        reached: &'a mpsc::Sender<()>,
        release: &'a Mutex<mpsc::Receiver<()>>,
        sent: usize,
        paused: bool,
    }

    impl Read for PausedRead<'_> {
        fn read(&mut self, buf: &mut [u8]) -> std::io::Result<usize> {
            if self.sent >= 128 * 1024 && !self.paused {
                self.paused = true;
                self.reached.send(()).unwrap();
                let _ = self.release.lock().unwrap().recv();
            }
            let read = self.input.read(buf)?;
            self.sent += read;
            Ok(read)
        }
    }

    fn execute_with_stdin(
        command: &CommandSpec,
        input: &mut (dyn Read + Send),
        restricted_path: Option<&std::path::Path>,
    ) -> Result<targets::CommandOutput> {
        match restricted_path {
            Some(path) => {
                let mut command = command.clone();
                command
                    .env
                    .insert("PATH".into(), path.to_string_lossy().into_owned());
                targets::ProcessExecutor.execute_with_stdin(&command, input)
            }
            None => targets::ProcessExecutor.execute_with_stdin(command, input),
        }
    }

    fn staging_names(parent: &std::path::Path) -> Vec<String> {
        let mut names = std::fs::read_dir(parent)
            .unwrap()
            .map(|entry| entry.unwrap().file_name().to_string_lossy().into_owned())
            .filter(|name| name.starts_with(".memory-seed-stage"))
            .collect::<Vec<_>>();
        names.sort();
        names
    }

    /// Whether another process holds the target's staging lock, probed from a
    /// process that is not the transfer's shell.
    fn target_lock_is_held(lock: &std::path::Path) -> bool {
        match std::process::Command::new("flock")
            .arg("-n")
            .arg(lock)
            .arg("true")
            .stdout(std::process::Stdio::null())
            .stderr(std::process::Stdio::null())
            .status()
        {
            Ok(status) => return !status.success(),
            Err(error) if error.kind() == std::io::ErrorKind::NotFound => {}
            Err(error) => panic!("probe the memory seed lock: {error}"),
        }
        // macOS has no `flock` utility; the transfer's own lock branch uses
        // perl there, so probe the same way.
        let status = std::process::Command::new("perl")
            .args([
                "-MFcntl=:flock",
                "-e",
                r#"open(my $f, "<", $ARGV[0]) or die $!; exit(flock($f, LOCK_EX|LOCK_NB) ? 3 : 0)"#,
            ])
            .arg(lock)
            .status()
            .expect("the platform lock probe needs perl");
        status.code() == Some(0)
    }

    fn executable_on_path(name: &str) -> Option<std::path::PathBuf> {
        let path = std::env::var_os("PATH")?;
        std::env::split_paths(&path)
            .map(|directory| directory.join(name))
            .find(|candidate| candidate.is_file())
    }

    /// A `PATH` holding the tools the seed transfer needs but not `flock`, as a
    /// macOS host has, so the perl lock branch runs on every platform.
    fn path_without_flock(root: &std::path::Path) -> std::path::PathBuf {
        let bin = root.join("bin");
        std::fs::create_dir_all(&bin).unwrap();
        for name in ["sh", "tar", "mkdir", "rm", "mv", "perl"] {
            let tool = executable_on_path(name)
                .unwrap_or_else(|| panic!("the seed transfer test needs {name} on PATH"));
            std::os::unix::fs::symlink(tool, bin.join(name)).unwrap();
        }
        assert!(!bin.join("flock").exists());
        bin
    }

    impl CommandExecutor for LocalTransfer {
        fn execute(&self, command: &CommandSpec) -> Result<targets::CommandOutput> {
            match &self.0 {
                Transfer::Paused {
                    restricted_path: Some(path),
                    ..
                } => {
                    let mut command = command.clone();
                    command
                        .env
                        .insert("PATH".into(), path.to_string_lossy().into_owned());
                    targets::ProcessExecutor.execute(&command)
                }
                Transfer::Superseded { parent } if command.purpose.contains("publish") => {
                    for name in staging_names(parent) {
                        std::fs::remove_dir_all(parent.join(name)).unwrap();
                    }
                    targets::ProcessExecutor.execute(command)
                }
                _ => targets::ProcessExecutor.execute(command),
            }
        }

        fn execute_without_deadline(
            &self,
            command: &CommandSpec,
        ) -> Result<targets::CommandOutput> {
            self.execute(command)
        }

        fn execute_with_stdin_without_deadline(
            &self,
            command: &CommandSpec,
            input: &mut (dyn Read + Send),
        ) -> Result<targets::CommandOutput> {
            self.execute_with_stdin(command, input)
        }

        fn cancellation_requested_without_deadline(&self) -> bool {
            false
        }

        fn pause_deadline(&self) -> targets::DeadlinePause {
            targets::DeadlinePause::none()
        }

        fn execute_with_stdin(
            &self,
            command: &CommandSpec,
            input: &mut (dyn Read + Send),
        ) -> Result<targets::CommandOutput> {
            match &self.0 {
                Transfer::Superseded { .. } => {
                    targets::ProcessExecutor.execute_with_stdin(command, input)
                }
                Transfer::Truncated => {
                    let mut bytes = Vec::new();
                    input.read_to_end(&mut bytes)?;
                    bytes.truncate(128 * 1024);
                    targets::ProcessExecutor.execute_with_stdin(command, &mut bytes.as_slice())
                }
                Transfer::Paused {
                    reached,
                    release,
                    restricted_path,
                } => execute_with_stdin(
                    command,
                    &mut PausedRead {
                        input,
                        reached,
                        release,
                        sent: 0,
                        paused: false,
                    },
                    restricted_path.as_deref(),
                ),
            }
        }
    }

    /// Feeds the seed after a delay, as a slow link does, through a real
    /// deadline-bearing executor.
    struct SlowLink(targets::CancellableProcessExecutor);

    struct DelayedRead<'a> {
        input: &'a mut (dyn Read + Send),
        delay: Option<Duration>,
    }

    impl Read for DelayedRead<'_> {
        fn read(&mut self, buf: &mut [u8]) -> std::io::Result<usize> {
            if let Some(delay) = self.delay.take() {
                std::thread::sleep(delay);
            }
            self.input.read(buf)
        }
    }

    impl SlowLink {
        fn delayed(input: &mut (dyn Read + Send)) -> DelayedRead<'_> {
            DelayedRead {
                input,
                delay: Some(Duration::from_millis(900)),
            }
        }
    }

    impl CommandExecutor for SlowLink {
        fn execute(&self, command: &CommandSpec) -> Result<targets::CommandOutput> {
            self.0.execute(command)
        }

        fn execute_without_deadline(
            &self,
            command: &CommandSpec,
        ) -> Result<targets::CommandOutput> {
            self.0.execute_without_deadline(command)
        }

        fn execute_with_stdin(
            &self,
            command: &CommandSpec,
            input: &mut (dyn Read + Send),
        ) -> Result<targets::CommandOutput> {
            self.0
                .execute_with_stdin(command, &mut Self::delayed(input))
        }

        fn execute_with_stdin_without_deadline(
            &self,
            command: &CommandSpec,
            input: &mut (dyn Read + Send),
        ) -> Result<targets::CommandOutput> {
            self.0
                .execute_with_stdin_without_deadline(command, &mut Self::delayed(input))
        }

        fn cancellation_requested_without_deadline(&self) -> bool {
            self.0.cancellation_requested_without_deadline()
        }

        fn pause_deadline(&self) -> targets::DeadlinePause {
            self.0.pause_deadline()
        }
    }

    /// An SSH target whose `ssh` is a shim that records the stream it
    /// receives on the wire, then runs the remote command line in a local
    /// shell, as the remote side would. A `replace` file is sent instead of the
    /// real stream. Commands without a stream (publish, discard) run plainly and
    /// are listed in `plain`; a `fail_discard` file makes the discard fail as
    /// a dropped connection would.
    struct ShimSsh {
        directory: tempfile::TempDir,
        plain: Mutex<Vec<String>>,
    }

    static SSH_SHARING: Mutex<()> = Mutex::new(());

    impl ShimSsh {
        fn new() -> Self {
            let directory = tempfile::tempdir().unwrap();
            let script = r#"#!/bin/sh
dir=$(dirname "$0")
for last; do :; done
if [ -n "$MJ_SHIM_PLAIN" ]; then
  exec sh -c "$last" < /dev/null
fi
# The stream is not sent until the remote command prints its start marker, so
# the remote command must run while stdin is still being read.
if [ -e "$dir/replace" ]; then
  cat <&0 > /dev/null &
  cat "$dir/replace" | sh -c "$last"
  status=$?
  wait
  exit $status
else
  tee "$dir/wire" | sh -c "$last"
fi
"#;
            let path = directory.path().join("ssh");
            std::fs::write(&path, script).unwrap();
            use std::os::unix::fs::PermissionsExt as _;
            std::fs::set_permissions(&path, std::fs::Permissions::from_mode(0o755)).unwrap();
            Self {
                directory,
                plain: Mutex::new(Vec::new()),
            }
        }

        fn locator(session: &str) -> targets::TargetLocator {
            targets::TargetLocator::SshBare {
                worker_id: None,
                ssh: targets::SshTarget {
                    destination: "fake-host".into(),
                    ssh_args: Vec::new(),
                    os: Default::default(),
                },
                workspace: format!("/srv/mj/{session}"),
            }
        }

        fn wire(&self) -> Vec<u8> {
            std::fs::read(self.directory.path().join("wire")).unwrap()
        }

        fn shimmed(&self, command: &CommandSpec) -> CommandSpec {
            let mut command = command.clone();
            let path = std::env::var("PATH").unwrap_or_default();
            command.env.insert(
                "PATH".into(),
                format!("{}:{path}", self.directory.path().display()),
            );
            command
        }

        fn run_plain(&self, command: &CommandSpec) -> Result<targets::CommandOutput> {
            self.plain.lock().unwrap().push(command.purpose.clone());
            let mut command = self.shimmed(command);
            command.env.insert("MJ_SHIM_PLAIN".into(), "1".into());
            targets::ProcessExecutor.execute(&command)
        }

        fn take_plain(&self) -> Vec<String> {
            std::mem::take(&mut *self.plain.lock().unwrap())
        }
    }

    impl CommandExecutor for ShimSsh {
        fn execute(&self, command: &CommandSpec) -> Result<targets::CommandOutput> {
            self.run_plain(command)
        }

        fn execute_cleanup(&self, command: &CommandSpec) -> Result<targets::CommandOutput> {
            if self.directory.path().join("fail_discard").exists() {
                self.plain.lock().unwrap().push(command.purpose.clone());
                anyhow::bail!("the connection dropped during cleanup");
            }
            self.run_plain(command)
        }

        fn execute_without_deadline(&self, _: &CommandSpec) -> Result<targets::CommandOutput> {
            unreachable!("the seed install streams stdin")
        }

        fn execute_with_stdin_without_deadline(
            &self,
            command: &CommandSpec,
            input: &mut (dyn Read + Send),
        ) -> Result<targets::CommandOutput> {
            targets::ProcessExecutor.execute_with_stdin(&self.shimmed(command), input)
        }

        fn cancellation_requested_without_deadline(&self) -> bool {
            false
        }

        fn pause_deadline(&self) -> targets::DeadlinePause {
            targets::DeadlinePause::none()
        }
    }

    /// Every file under `root`, by relative path.
    fn files_under(root: &Path) -> std::collections::BTreeMap<String, Vec<u8>> {
        fn walk(
            root: &Path,
            directory: &Path,
            files: &mut std::collections::BTreeMap<String, Vec<u8>>,
        ) {
            for entry in std::fs::read_dir(directory).unwrap() {
                let path = entry.unwrap().path();
                if path.is_dir() {
                    walk(root, &path, files);
                } else {
                    files.insert(
                        path.strip_prefix(root)
                            .unwrap()
                            .to_string_lossy()
                            .into_owned(),
                        std::fs::read(&path).unwrap(),
                    );
                }
            }
        }
        let mut files = Default::default();
        walk(root, root, &mut files);
        files
    }

    #[test]
    fn install_memory_seed_gzips_over_ssh_and_publishes_nothing_from_a_cut_or_damaged_stream() {
        const SESSION: &str = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa";
        let _sharing = SSH_SHARING
            .lock()
            .unwrap_or_else(std::sync::PoisonError::into_inner);
        targets::set_ssh_connection_sharing_for_test(Some(targets::SshSharingForTest::Disabled));
        let _restore = RestoreSharing;

        let temp = tempfile::tempdir().unwrap();
        let seed = temp.path().join("source");
        std::fs::create_dir_all(seed.join("notes")).unwrap();
        for index in 0..12 {
            std::fs::write(
                seed.join(format!("note-{index}.md")),
                format!("memory note {index} about the build\n").repeat(800),
            )
            .unwrap();
        }
        std::fs::write(seed.join("notes/with space.md"), "spaced\n".repeat(900)).unwrap();

        // A destination with spaces in its path, holding an older seed.
        let parent = temp.path().join("profile dir/projects/replica space");
        let destination = parent.join(".hel-memory-seed");
        std::fs::create_dir_all(&destination).unwrap();
        std::fs::write(destination.join("old.md"), "old").unwrap();
        let locator = ShimSsh::locator(SESSION);
        let ssh = ShimSsh::new();

        // The target scripts never decompress: the SSH host does.
        for script in [STAGE_SCRIPT, PUBLISH_SCRIPT, DISCARD_SCRIPT] {
            assert!(!script.contains("gzip"));
        }

        // The stream crosses the wire compressed and extracts exactly.
        install_memory_seed(&ssh, &locator, SESSION, &seed, &destination).unwrap();
        assert_eq!(ssh.take_plain(), ["publish project memory seed"]);
        let wire = ssh.wire();
        assert_eq!(&wire[..2], &[0x1f, 0x8b], "the wire is gzip");
        let mut inflated = Vec::new();
        flate2::read::GzDecoder::new(wire.as_slice())
            .read_to_end(&mut inflated)
            .unwrap();
        assert!(inflated.len() > 256 * 1024, "{}", inflated.len());
        assert!(
            wire.len() < inflated.len() / 4,
            "wire {} bytes for a {} byte tar",
            wire.len(),
            inflated.len()
        );
        let entries = tar::Archive::new(inflated.as_slice())
            .entries()
            .unwrap()
            .map(|entry| {
                entry
                    .unwrap()
                    .path()
                    .unwrap()
                    .to_string_lossy()
                    .into_owned()
            })
            .collect::<Vec<_>>();
        assert_eq!(entries.last().unwrap(), SEED_COMPLETE_MARKER);
        assert_eq!(files_under(&destination), files_under(&seed));
        assert!(staging_names(&parent).is_empty());

        // No stream that is cut or damaged, however late, reaches publish,
        // replaces the previous seed or leaves a staging directory behind. The
        // marker is checked in the cut prefixes: a cut inside the 8-byte gzip
        // trailer still inflates to a whole tar, which the stage script alone
        // would accept.
        std::fs::write(destination.join("kept.md"), "kept").unwrap();
        let mut expected = files_under(&seed);
        expected.insert("kept.md".into(), b"kept".to_vec());
        let marker = SEED_COMPLETE_MARKER.as_bytes();
        let mut corrupt_crc = wire.clone();
        corrupt_crc[wire.len() - 6] ^= 0x01;
        let damaged_streams = [
            ("half the stream", wire[..wire.len() / 2].to_vec(), false),
            (
                "the trailer's last byte",
                wire[..wire.len() - 1].to_vec(),
                true,
            ),
            ("half the trailer", wire[..wire.len() - 4].to_vec(), true),
            ("a flipped checksum bit", corrupt_crc, true),
        ];
        let unchanged = |name: &str| {
            let remaining = files_under(&destination);
            assert_eq!(
                remaining.keys().collect::<Vec<_>>(),
                expected.keys().collect::<Vec<_>>(),
                "{name} changed the published seed"
            );
            assert!(remaining == expected, "{name} changed a surviving file");
        };
        for (name, damaged, whole_tar_before_failure) in &damaged_streams {
            let mut prefix = Vec::new();
            let _ = flate2::read::GzDecoder::new(damaged.as_slice()).read_to_end(&mut prefix);
            assert_eq!(
                prefix.windows(marker.len()).any(|window| window == marker),
                *whole_tar_before_failure,
                "{name}: the test must cut where it means to"
            );
            std::fs::write(ssh.directory.path().join("replace"), damaged).unwrap();
            install_memory_seed(&ssh, &locator, SESSION, &seed, &destination)
                .expect_err(&format!("{name} must fail the install"));
            assert_eq!(
                ssh.take_plain(),
                ["discard staged project memory seed"],
                "{name} must not reach publish"
            );
            unchanged(name);
            assert!(staging_names(&parent).is_empty(), "{name} left staging");
        }

        // A discard that itself fails leaves the staged directory for the next
        // stage to sweep, and does not hide why the install failed.
        std::fs::write(ssh.directory.path().join("fail_discard"), "").unwrap();
        std::fs::write(ssh.directory.path().join("replace"), &damaged_streams[2].1).unwrap();
        let error = install_memory_seed(&ssh, &locator, SESSION, &seed, &destination)
            .expect_err("a late cut must fail the install");
        assert!(
            !format!("{error:#}").contains("during cleanup"),
            "the install's own failure was masked: {error:#}"
        );
        assert_eq!(ssh.take_plain(), ["discard staged project memory seed"]);
        unchanged("a late cut with a failed discard");
        assert_eq!(
            staging_names(&parent).len(),
            1,
            "the extracted tree is left"
        );
        std::fs::remove_file(ssh.directory.path().join("fail_discard")).unwrap();
        std::fs::remove_file(ssh.directory.path().join("replace")).unwrap();
        install_memory_seed(&ssh, &locator, SESSION, &seed, &destination).unwrap();
        assert_eq!(files_under(&destination), files_under(&seed));
        assert!(staging_names(&parent).is_empty(), "the next stage sweeps");

        // A local target takes the raw stream: no gzip runs or is needed.
        let local = tempfile::tempdir().unwrap();
        let local_destination = local.path().join("seed");
        std::fs::create_dir_all(&local_destination).unwrap();
        std::fs::write(local_destination.join("old.md"), "old").unwrap();
        let local_locator = targets::TargetLocator::LocalBare {
            worker_root: local.path().join(SESSION).to_string_lossy().into_owned(),
        };
        install_memory_seed(
            &targets::ProcessExecutor,
            &local_locator,
            SESSION,
            &seed,
            &local_destination,
        )
        .unwrap();
        assert_eq!(files_under(&local_destination), files_under(&seed));
    }

    /// Restores connection sharing resolution when dropped.
    struct RestoreSharing;

    impl Drop for RestoreSharing {
        fn drop(&mut self) {
            targets::set_ssh_connection_sharing_for_test(None);
        }
    }

    // Hard-won: 3b3be86bf: an unpark's 600 s operation deadline cut off a progressing memory seed transfer, failing 13 sub-agent wakes on a slow link.
    #[test]
    fn install_memory_seed_outlives_and_does_not_spend_the_operation_deadline() {
        let temp = tempfile::tempdir().unwrap();
        let seed = temp.path().join("source");
        let destination = temp
            .path()
            .join("profile/projects/replica/.hel-memory-seed");
        std::fs::create_dir_all(&seed).unwrap();
        std::fs::write(seed.join("note.md"), vec![b'x'; 512 * 1024]).unwrap();
        let locator = targets::TargetLocator::LocalBare {
            worker_root: temp.path().join("session-1").to_string_lossy().into_owned(),
        };
        let executor = SlowLink(targets::CancellableProcessExecutor::with_timeout(
            Duration::from_millis(400),
        ));

        install_memory_seed(&executor, &locator, "session-1", &seed, &destination)
            .expect("a transfer slower than the operation deadline must finish");

        assert_eq!(
            std::fs::read(destination.join("note.md")).unwrap().len(),
            512 * 1024
        );
        assert!(
            !executor.0.is_cancelled(),
            "the transfer's wall time must not spend the operation's deadline"
        );
    }

    #[test]
    fn seed_transfer_publishes_only_after_extraction_and_cleans_corrupt_tar() {
        let temp = tempfile::tempdir().unwrap();
        let seed = temp.path().join("source");
        let parent = temp.path().join("profile/projects/replica");
        let destination = parent.join(".hel-memory-seed");
        std::fs::create_dir_all(&seed).unwrap();
        std::fs::create_dir_all(&destination).unwrap();
        std::fs::write(seed.join("note.md"), vec![b'x'; 512 * 1024]).unwrap();
        std::fs::write(destination.join("old.md"), "old").unwrap();
        let locator = targets::TargetLocator::LocalBare {
            worker_root: temp.path().join("session-1").to_string_lossy().into_owned(),
        };
        let (reached, waiting) = mpsc::channel();
        let (release, released) = mpsc::channel();
        let executor = LocalTransfer(Transfer::Paused {
            reached,
            release: Mutex::new(released),
            restricted_path: None,
        });
        std::thread::scope(|scope| {
            let mut release = ReleaseOnDrop(Some(release));
            let work = scope.spawn(|| {
                install_memory_seed(&executor, &locator, "session-1", &seed, &destination)
            });
            if waiting.recv_timeout(Duration::from_secs(10)).is_err() {
                release.release();
                panic!("seed transfer did not reach its gate: {:?}", work.join());
            }
            assert_eq!(
                std::fs::read_to_string(destination.join("old.md")).unwrap(),
                "old"
            );
            assert!(!destination.join("note.md").exists());
            release.release();
            work.join().unwrap().unwrap();
        });
        assert_eq!(
            std::fs::read(destination.join("note.md")).unwrap().len(),
            512 * 1024
        );
        assert!(!destination.join("old.md").exists());
        let error = install_memory_seed(
            &LocalTransfer(Transfer::Truncated),
            &locator,
            "session-1",
            &seed,
            &destination,
        );
        assert!(error.is_err());
        assert_eq!(
            std::fs::read(destination.join("note.md")).unwrap().len(),
            512 * 1024
        );
        assert!(std::fs::read_dir(&parent).unwrap().all(|entry| {
            !entry
                .unwrap()
                .file_name()
                .to_string_lossy()
                .starts_with(".memory-seed-stage")
        }));
    }

    #[test]
    fn install_memory_seed_sweeps_abandoned_staging_directories() {
        let temp = tempfile::tempdir().unwrap();
        let seed = temp.path().join("source");
        let parent = temp.path().join("profile/projects/replica");
        let destination = parent.join(".hel-memory-seed");
        std::fs::create_dir_all(seed.join("nested")).unwrap();
        std::fs::write(seed.join("note.md"), "new").unwrap();
        std::fs::write(seed.join("nested/deep.md"), "deep").unwrap();
        std::fs::create_dir_all(&destination).unwrap();
        std::fs::write(destination.join("old.md"), "old").unwrap();
        for stale in [
            ".memory-seed-stage-1234-0-5678",
            ".memory-seed-stage.deadbeef",
        ] {
            let partial = parent.join(stale).join("nested");
            std::fs::create_dir_all(&partial).unwrap();
            std::fs::write(partial.join("partial.md"), vec![b'x'; 1024]).unwrap();
        }
        let memory = parent.join("memory");
        std::fs::create_dir_all(memory.join("topic")).unwrap();
        std::fs::write(memory.join("index.md"), "keep").unwrap();
        std::fs::write(memory.join("topic/topic.md"), "keep topic").unwrap();
        let baseline = parent.join(".hel-memory-baseline");
        std::fs::create_dir_all(baseline.join("topic")).unwrap();
        std::fs::write(baseline.join("index.md"), "keep baseline").unwrap();
        let locator = targets::TargetLocator::LocalBare {
            worker_root: temp.path().join("session-1").to_string_lossy().into_owned(),
        };

        install_memory_seed(
            &targets::ProcessExecutor,
            &locator,
            "session-1",
            &seed,
            &destination,
        )
        .unwrap();

        assert_eq!(
            std::fs::read_to_string(destination.join("note.md")).unwrap(),
            "new"
        );
        assert_eq!(
            std::fs::read_to_string(destination.join("nested/deep.md")).unwrap(),
            "deep"
        );
        assert!(!destination.join("old.md").exists());
        assert_eq!(
            std::fs::read_to_string(memory.join("index.md")).unwrap(),
            "keep"
        );
        assert_eq!(
            std::fs::read_to_string(memory.join("topic/topic.md")).unwrap(),
            "keep topic"
        );
        assert_eq!(
            std::fs::read_to_string(baseline.join("index.md")).unwrap(),
            "keep baseline"
        );
        let mut names = std::fs::read_dir(&parent)
            .unwrap()
            .map(|entry| entry.unwrap().file_name().to_string_lossy().into_owned())
            .collect::<Vec<_>>();
        names.sort();
        assert_eq!(
            names,
            vec![
                ".hel-memory-baseline".to_owned(),
                ".hel-memory-seed".to_owned(),
                ".memory-seed.lock".to_owned(),
                "memory".to_owned(),
            ]
        );
    }

    #[test]
    fn concurrent_memory_seed_transfers_serialize_through_publication() {
        let temp = tempfile::tempdir().unwrap();
        let first = temp.path().join("first");
        let second = temp.path().join("second");
        let parent = temp.path().join("profile/projects/replica");
        let destination = parent.join(".hel-memory-seed");
        std::fs::create_dir_all(&first).unwrap();
        std::fs::create_dir_all(&second).unwrap();
        std::fs::create_dir_all(&destination).unwrap();
        std::fs::write(first.join("first.md"), vec![b'a'; 512 * 1024]).unwrap();
        std::fs::write(second.join("second.md"), "newer").unwrap();
        std::fs::write(destination.join("old.md"), "old").unwrap();
        let locator = targets::TargetLocator::LocalBare {
            worker_root: temp.path().join("session-1").to_string_lossy().into_owned(),
        };
        let (reached, waiting) = mpsc::channel();
        let (release, released) = mpsc::channel();
        let executor = LocalTransfer(Transfer::Paused {
            reached,
            release: Mutex::new(released),
            restricted_path: None,
        });
        let lock = parent.join(".memory-seed.lock");
        std::thread::scope(|scope| {
            let mut release = ReleaseOnDrop(Some(release));
            let first_work = scope.spawn(|| {
                install_memory_seed(&executor, &locator, "session-1", &first, &destination)
            });
            if waiting.recv_timeout(Duration::from_secs(10)).is_err() {
                release.release();
                panic!(
                    "the first seed transfer did not reach its gate: {:?}",
                    first_work.join()
                );
            }
            let staging = staging_names(&parent);
            assert_eq!(
                staging.len(),
                1,
                "the first transfer is extracting into its staging directory"
            );
            assert!(
                target_lock_is_held(&lock),
                "the first transfer holds the target lock while extracting"
            );
            let second_work = scope.spawn(|| {
                install_memory_seed(
                    &targets::ProcessExecutor,
                    &locator,
                    "session-1",
                    &second,
                    &destination,
                )
            });
            std::thread::sleep(Duration::from_secs(1));
            assert!(
                !second_work.is_finished(),
                "the second transfer waits for the first to publish"
            );
            assert_eq!(
                staging_names(&parent),
                staging,
                "the waiting transfer must not sweep the live staging directory"
            );
            assert_eq!(
                std::fs::read_to_string(destination.join("old.md")).unwrap(),
                "old",
                "neither transfer has published while the first is paused"
            );
            release.release();
            // The waiting transfer takes the lock as soon as the first stage
            // ends and sweeps the first's staging directory; or the first
            // publishes before that. Either way no stale publish overwrites it.
            let first_result = first_work.join().unwrap();
            second_work.join().unwrap().unwrap();
            if let Err(error) = first_result {
                assert!(
                    format!("{error:#}").contains("superseded"),
                    "an overtaken transfer must say so: {error:#}"
                );
            }
        });
        assert_eq!(
            std::fs::read_to_string(destination.join("second.md")).unwrap(),
            "newer"
        );
        assert!(!destination.join("first.md").exists());
        assert!(!destination.join("old.md").exists());
        assert!(!destination.join(SEED_COMPLETE_MARKER).exists());
        assert!(
            staging_names(&parent).is_empty(),
            "neither transfer leaves a staging directory behind"
        );
        assert!(
            !target_lock_is_held(&lock),
            "the kernel releases the lock when the last shell exits"
        );
    }

    #[test]
    fn a_publish_whose_staging_was_swept_fails_closed_and_keeps_the_destination() {
        let temp = tempfile::tempdir().unwrap();
        let seed = temp.path().join("source");
        let parent = temp.path().join("profile/projects/replica");
        let destination = parent.join(".hel-memory-seed");
        std::fs::create_dir_all(&seed).unwrap();
        std::fs::create_dir_all(&destination).unwrap();
        std::fs::write(seed.join("note.md"), "new").unwrap();
        std::fs::write(destination.join("kept.md"), "kept").unwrap();
        let locator = targets::TargetLocator::LocalBare {
            worker_root: temp.path().join("session-1").to_string_lossy().into_owned(),
        };
        let executor = LocalTransfer(Transfer::Superseded {
            parent: parent.clone(),
        });

        let error = install_memory_seed(&executor, &locator, "session-1", &seed, &destination)
            .expect_err("a swept staging directory must not be published");
        assert!(format!("{error:#}").contains("superseded"), "{error:#}");
        assert_eq!(
            std::fs::read_to_string(destination.join("kept.md")).unwrap(),
            "kept"
        );
        assert!(!destination.join("note.md").exists());
        assert!(staging_names(&parent).is_empty());
    }

    /// One target command of an attempt, run directly: `(succeeded, stderr)`.
    fn run_seed_script(
        script: &str,
        destination: &Path,
        name: &str,
        boot: &str,
        sequence: u64,
        stdin: &[u8],
    ) -> (bool, String) {
        let scratch = tempfile::tempdir().unwrap();
        std::fs::write(scratch.path().join("stdin"), stdin).unwrap();
        let status = std::process::Command::new("sh")
            .args(["-c", script, "mj-memory-seed"])
            .arg(destination)
            .args([name, boot, &sequence.to_string()])
            .stdin(std::fs::File::open(scratch.path().join("stdin")).unwrap())
            .stderr(std::fs::File::create(scratch.path().join("stderr")).unwrap())
            .status()
            .unwrap();
        (
            status.success(),
            std::fs::read_to_string(scratch.path().join("stderr")).unwrap(),
        )
    }

    fn stage_name(boot: &str, sequence: u64) -> String {
        format!(".memory-seed-stage-{boot}-{sequence}")
    }

    /// A seed stream holding `files`, and the same cut after `keep` bytes.
    fn seed_stream(files: &[(&str, &str)]) -> Vec<u8> {
        let directory = tempfile::tempdir().unwrap();
        for (name, content) in files {
            std::fs::write(directory.path().join(name), content).unwrap();
        }
        seed_archive(directory.path()).unwrap()
    }

    /// A destination holding `kept.md` under a fresh parent.
    fn seed_target() -> (tempfile::TempDir, std::path::PathBuf, std::path::PathBuf) {
        let temp = tempfile::tempdir().unwrap();
        let parent = temp.path().join("profile/projects/replica");
        let destination = parent.join(".hel-memory-seed");
        std::fs::create_dir_all(&destination).unwrap();
        std::fs::write(destination.join("kept.md"), "kept").unwrap();
        (temp, parent, destination)
    }

    #[test]
    fn a_delayed_cancelled_stage_cannot_delete_its_retrys_staged_tree() {
        let (_temp, parent, destination) = seed_target();
        let newer = seed_stream(&[("new.md", "newer")]);
        let abandoned = seed_stream(&[("old-attempt.md", &"x".repeat(4096))]);

        // The retry (sequence 2) staged; the cancelled first attempt's stage
        // now reaches the lock and fails on its cut stream.
        let (staged, error) = run_seed_script(
            STAGE_SCRIPT,
            &destination,
            &stage_name("aaaa", 2),
            "aaaa",
            2,
            &newer,
        );
        assert!(staged, "{error}");
        let (stale_ok, _) = run_seed_script(
            STAGE_SCRIPT,
            &destination,
            &stage_name("aaaa", 1),
            "aaaa",
            1,
            &abandoned[..700],
        );
        assert!(!stale_ok);
        assert_eq!(staging_names(&parent), [stage_name("aaaa", 2)]);
        assert!(
            parent
                .join(stage_name("aaaa", 2))
                .join(SEED_COMPLETE_MARKER)
                .exists()
        );

        let (published, error) = run_seed_script(
            PUBLISH_SCRIPT,
            &destination,
            &stage_name("aaaa", 2),
            "aaaa",
            2,
            &[],
        );
        assert!(published, "{error}");
        assert_eq!(
            std::fs::read_to_string(destination.join("new.md")).unwrap(),
            "newer"
        );
        assert!(!destination.join("kept.md").exists());
        assert!(staging_names(&parent).is_empty());
    }

    #[test]
    fn a_zombie_stage_of_an_earlier_daemon_cannot_delete_the_current_daemons_staged_tree() {
        let (_temp, parent, destination) = seed_target();
        let newer = seed_stream(&[("new.md", "newer")]);
        let zombie = seed_stream(&[("zombie.md", &"z".repeat(4096))]);

        // A third daemon's completed, never-published stage is left over.
        let (left, error) = run_seed_script(
            STAGE_SCRIPT,
            &destination,
            &stage_name("dead", 9),
            "dead",
            9,
            &zombie,
        );
        assert!(left, "{error}");
        let (staged, error) = run_seed_script(
            STAGE_SCRIPT,
            &destination,
            &stage_name("new0", 5),
            "new0",
            5,
            &newer,
        );
        assert!(staged, "{error}");
        // Another stage of the earlier daemon arrives late, with a higher
        // sequence than the current daemon's, and fails.
        let (late_ok, _) = run_seed_script(
            STAGE_SCRIPT,
            &destination,
            &stage_name("old0", 10),
            "old0",
            10,
            &zombie[..700],
        );
        assert!(!late_ok);
        assert_eq!(
            staging_names(&parent),
            [stage_name("dead", 9), stage_name("new0", 5)],
            "no other daemon's stage deletes the current daemon's, or each other's"
        );

        let (published, error) = run_seed_script(
            PUBLISH_SCRIPT,
            &destination,
            &stage_name("new0", 5),
            "new0",
            5,
            &[],
        );
        assert!(published, "{error}");
        assert_eq!(
            std::fs::read_to_string(destination.join("new.md")).unwrap(),
            "newer"
        );
        assert!(!destination.join("zombie.md").exists());
        assert!(
            staging_names(&parent).is_empty(),
            "publication reclaims the earlier daemon's leftovers"
        );
    }

    #[test]
    fn an_attempt_overtaken_by_a_newer_publication_neither_stages_nor_publishes() {
        let (_temp, parent, destination) = seed_target();
        let newer = seed_stream(&[("new.md", "newer")]);
        let older = seed_stream(&[("older.md", "older")]);

        // Sequence 1 staged, then sequence 2 staged and published.
        let (ok, error) = run_seed_script(
            STAGE_SCRIPT,
            &destination,
            &stage_name("aaaa", 1),
            "aaaa",
            1,
            &older,
        );
        assert!(ok, "{error}");
        let (ok, error) = run_seed_script(
            STAGE_SCRIPT,
            &destination,
            &stage_name("aaaa", 2),
            "aaaa",
            2,
            &newer,
        );
        assert!(ok, "{error}");
        assert_eq!(staging_names(&parent), [stage_name("aaaa", 2)]);
        let (ok, error) = run_seed_script(
            PUBLISH_SCRIPT,
            &destination,
            &stage_name("aaaa", 2),
            "aaaa",
            2,
            &[],
        );
        assert!(ok, "{error}");

        // The first attempt's delayed commands arrive after that publication.
        let (staged, error) = run_seed_script(
            STAGE_SCRIPT,
            &destination,
            &stage_name("aaaa", 1),
            "aaaa",
            1,
            &older,
        );
        assert!(!staged);
        assert!(error.contains("superseded"), "{error}");
        let (published, error) = run_seed_script(
            PUBLISH_SCRIPT,
            &destination,
            &stage_name("aaaa", 1),
            "aaaa",
            1,
            &[],
        );
        assert!(!published);
        assert!(error.contains("superseded"), "{error}");
        assert_eq!(
            std::fs::read_to_string(destination.join("new.md")).unwrap(),
            "newer"
        );
        assert!(staging_names(&parent).is_empty(), "no staging debris");
    }

    #[test]
    fn install_memory_seed_locks_through_perl_when_flock_is_unavailable() {
        let temp = tempfile::tempdir().unwrap();
        let bin = path_without_flock(temp.path());
        let seed = temp.path().join("source");
        let parent = temp.path().join("profile/projects/replica");
        let destination = parent.join(".hel-memory-seed");
        std::fs::create_dir_all(&seed).unwrap();
        std::fs::create_dir_all(&destination).unwrap();
        std::fs::write(seed.join("note.md"), vec![b'x'; 512 * 1024]).unwrap();
        std::fs::write(destination.join("old.md"), "old").unwrap();
        let locator = targets::TargetLocator::LocalBare {
            worker_root: temp.path().join("session-1").to_string_lossy().into_owned(),
        };
        let (reached, waiting) = mpsc::channel();
        let (release, released) = mpsc::channel();
        let executor = LocalTransfer(Transfer::Paused {
            reached,
            release: Mutex::new(released),
            restricted_path: Some(bin),
        });
        let lock = parent.join(".memory-seed.lock");
        std::thread::scope(|scope| {
            let mut release = ReleaseOnDrop(Some(release));
            let work = scope.spawn(|| {
                install_memory_seed(&executor, &locator, "session-1", &seed, &destination)
            });
            if waiting.recv_timeout(Duration::from_secs(10)).is_err() {
                release.release();
                panic!(
                    "the seed transfer did not reach its gate: {:?}",
                    work.join()
                );
            }
            assert!(
                target_lock_is_held(&lock),
                "a PATH without flock must acquire the target lock through perl"
            );
            release.release();
            work.join().unwrap().unwrap();
        });
        assert_eq!(
            std::fs::read(destination.join("note.md")).unwrap().len(),
            512 * 1024
        );
        assert!(!destination.join("old.md").exists());
        assert!(
            !target_lock_is_held(&lock),
            "the perl-acquired lock is released when the shell exits"
        );
    }
}
