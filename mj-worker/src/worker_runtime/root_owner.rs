//! Exclusive ownership of every mutable file in a worker root.

#[cfg(unix)]
use std::fs::File;
use std::fs::{OpenOptions, TryLockError};
use std::path::{Path, PathBuf};

use anyhow::{Context, Result, bail};
use mj_core::file_lock::FileLock;

/// Serializes every exit-record writer for one worker run (ordinary errors,
/// clean shutdown, and panics on any thread) so only the first writer writes
/// and no second write can overlap or clobber it.
#[derive(Clone, Default)]
pub struct ExitRecordGate(std::sync::Arc<std::sync::Mutex<bool>>);

impl ExitRecordGate {
    /// Run `write` under the gate if no exit record has been written yet.
    pub fn record_once(&self, write: impl FnOnce()) -> bool {
        let mut recorded = self
            .0
            .lock()
            .unwrap_or_else(std::sync::PoisonError::into_inner);
        if *recorded {
            return false;
        }
        *recorded = true;
        write();
        true
    }

    /// Non-blocking variant for panic hooks: serializes against ordinary exit
    /// writes, skips if an exit record is already being written or has been
    /// recorded (avoiding both overlap and same-thread re-entrant deadlock),
    /// and does not permanently seal the gate so a recovered task panic can
    /// still be superseded by the worker's actual exit record.
    pub fn record_once_nonblocking(&self, write: impl FnOnce()) -> bool {
        let recorded = match self.0.try_lock() {
            Ok(guard) => guard,
            Err(std::sync::TryLockError::Poisoned(poisoned)) => poisoned.into_inner(),
            Err(std::sync::TryLockError::WouldBlock) => return false,
        };
        if *recorded {
            return false;
        }
        write();
        true
    }
}

pub struct WorkerRootOwner {
    root: PathBuf,
    _file: FileLock,
    exit_gate: ExitRecordGate,
}

const PROBE_HOLD_ALLOWANCE: std::time::Duration = std::time::Duration::from_millis(250);

pub enum RootLockProbe<T> {
    Missing,
    Unlocked(T),
    Held,
}

impl WorkerRootOwner {
    /// Whether a worker holds the lock of `root` right now. A missing lock file
    /// means no worker has ever run there, which is the same answer. The probe
    /// takes a shared lock and drops it at once, so concurrent probes agree and
    /// only a starting worker could notice it (see `acquire`).
    pub fn is_held(root: &Path) -> Result<bool> {
        Ok(matches!(
            Self::probe_unlocked(root, || ())?,
            RootLockProbe::Held
        ))
    }

    pub fn probe_unlocked<T>(root: &Path, inspect: impl FnOnce() -> T) -> Result<RootLockProbe<T>> {
        let path = root.join("worker.lock");
        let file = match OpenOptions::new().read(true).open(&path) {
            Ok(file) => file,
            Err(error) if error.kind() == std::io::ErrorKind::NotFound => {
                return Ok(RootLockProbe::Missing);
            }
            Err(error) => return Err(error).with_context(|| format!("open {}", path.display())),
        };
        match file.try_lock_shared() {
            Ok(()) => {
                let value = inspect();
                file.unlock().context("release the worker lock probe")?;
                Ok(RootLockProbe::Unlocked(value))
            }
            Err(TryLockError::WouldBlock) => Ok(RootLockProbe::Held),
            Err(TryLockError::Error(error)) => {
                Err(error).with_context(|| format!("probe {}", path.display()))
            }
        }
    }

    pub fn acquire(root: &Path) -> Result<Self> {
        mj_core::config::create_owner_only_directory(root)
            .with_context(|| format!("create worker root {}", root.display()))?;
        let root = std::fs::canonicalize(root)?;
        let file = OpenOptions::new()
            .create(true)
            .truncate(false)
            .read(true)
            .write(true)
            .open(root.join("worker.lock"))?;
        // A lock probe briefly holds a shared lock while inspecting the root.
        // A worker starting then sees a held lock that is not a worker's,
        // so it asks again before concluding that
        // another worker owns the root. The window is far longer than a probe
        // holds the lock and short enough that a real owner is still reported
        // at once.
        let deadline = std::time::Instant::now() + PROBE_HOLD_ALLOWANCE;
        loop {
            match file.try_lock() {
                Ok(()) => break,
                Err(TryLockError::WouldBlock) if std::time::Instant::now() < deadline => {
                    std::thread::sleep(std::time::Duration::from_millis(5));
                }
                Err(TryLockError::WouldBlock) => {
                    bail!("a worker already owns {}", root.display());
                }
                Err(TryLockError::Error(error)) => {
                    return Err(error).context("lock worker root");
                }
            }
        }
        let file = FileLock::new(file);
        // Legacy workers do not hold worker.lock. Never take their files away
        // during the first upgrade to a worker that enforces root ownership.
        #[cfg(unix)]
        if mj_core::local_sockets::connect_unix_stream(&root.join("control.sock")).is_ok() {
            bail!("a worker is already running at {}", root.display());
        }
        Ok(Self::new(root, file))
    }

    fn new(root: PathBuf, file: FileLock) -> Self {
        Self {
            root,
            _file: file,
            exit_gate: ExitRecordGate::default(),
        }
    }

    pub fn root(&self) -> &Path {
        &self.root
    }

    /// Shared exit-record gate for this worker run (used by panic hooks and
    /// clean shutdown beside [`Self::record_exit_error`]).
    pub fn exit_gate(&self) -> ExitRecordGate {
        self.exit_gate.clone()
    }

    /// Record `error` as this worker's exit, unless an exit was already
    /// recorded. Returns whether this call wrote it.
    pub fn record_exit_error(&self, error: &anyhow::Error) -> bool {
        self.exit_gate
            .record_once(|| crate::exit_record::record_worker_error(&self.root, error))
    }

    /// The descriptor is inherited only by login re-exec, never by harnesses.
    #[cfg(unix)]
    pub fn set_reexec_inheritance(&self, inherit: bool) -> Result<i32> {
        use std::os::fd::AsRawFd;
        let fd = self._file.file().as_raw_fd();
        let flags = if inherit { 0 } else { libc::FD_CLOEXEC };
        // SAFETY: this owner keeps fd alive; F_SETFD only changes descriptor flags.
        if unsafe { libc::fcntl(fd, libc::F_SETFD, flags) } < 0 {
            return Err(std::io::Error::last_os_error()).context("set worker lock inheritance");
        }
        Ok(fd)
    }

    /// Recover the descriptor carried by the worker's own login re-exec.
    #[cfg(unix)]
    pub fn from_reexec(root: &Path, fd: i32) -> Result<Self> {
        use std::os::fd::FromRawFd;
        use std::os::unix::fs::MetadataExt;
        anyhow::ensure!(fd >= 3, "invalid worker root lock descriptor");
        // Check existence before constructing the descriptor's owning File.
        // SAFETY: F_GETFD inspects an integer descriptor without dereferencing it.
        anyhow::ensure!(
            unsafe { libc::fcntl(fd, libc::F_GETFD) } >= 0,
            "worker root lock descriptor was not inherited"
        );
        // SAFETY: the hidden CLI argument transfers this descriptor exactly once.
        let file = FileLock::new(unsafe { File::from_raw_fd(fd) });
        let root = std::fs::canonicalize(root)?;
        let actual = file.file().metadata()?;
        let expected = std::fs::metadata(root.join("worker.lock"))?;
        anyhow::ensure!(
            actual.dev() == expected.dev() && actual.ino() == expected.ino(),
            "inherited worker lock belongs to another root"
        );
        file.file()
            .try_lock()
            .context("retain inherited worker root ownership")?;
        let owner = Self::new(root, file);
        owner.set_reexec_inheritance(false)?;
        Ok(owner)
    }

    /// Clear records left by an earlier owner of this root.
    pub fn clear_startup_records(&self) {
        for name in [super::WORKER_EXIT_FILE, super::WORKER_STARTUP_FILE] {
            match std::fs::remove_file(self.root.join(name)) {
                Ok(()) => {}
                Err(error) if error.kind() == std::io::ErrorKind::NotFound => {}
                Err(error) => mj_core::diagnostic_stderr!(
                    "Mjolnir: could not clear worker diagnostic {name}: {error}"
                ),
            }
        }
    }

    /// Only the owner may replace the shared diagnostic log or startup records.
    #[cfg(unix)]
    pub fn prepare_startup(&self, reexec: bool) -> Result<()> {
        use std::os::fd::AsRawFd;
        if !reexec {
            self.clear_startup_records();
        }
        let log = OpenOptions::new()
            .create(true)
            .write(true)
            .append(reexec)
            .truncate(!reexec)
            .open(self.root.join("worker.log"));
        let log = match log {
            Ok(log) => log,
            Err(error) => {
                mj_core::diagnostic_stderr!(
                    "Mjolnir: could not open worker.log; retaining inherited stderr: {error}"
                );
                return Ok(());
            }
        };
        // SAFETY: dup2 installs the open log as stderr; log remains valid here.
        if unsafe { libc::dup2(log.as_raw_fd(), libc::STDERR_FILENO) } < 0 {
            mj_core::diagnostic_stderr!(
                "Mjolnir: could not redirect worker log: {}",
                std::io::Error::last_os_error()
            );
        }
        Ok(())
    }
}

#[cfg(all(test, unix))]
pub(crate) struct ForkedPreExecChild {
    control: std::os::unix::net::UnixStream,
    child: std::thread::JoinHandle<()>,
}

#[cfg(all(test, unix))]
impl ForkedPreExecChild {
    pub(crate) fn start() -> Self {
        use std::io::Read;
        use std::os::fd::AsRawFd;
        use std::os::unix::net::UnixStream;
        use std::os::unix::process::CommandExt;

        let (parent, child_control) = UnixStream::pair().unwrap();
        let child = std::thread::spawn(move || {
            let child_fd = child_control.as_raw_fd();
            // `/bin/true` does not exist on macOS; `/usr/bin/true` is on every
            // Unix under test (Windows CI compiles tests without running them).
            let mut command = std::process::Command::new("/usr/bin/true");
            // Hold the forked copy of the lock until the parent allows exec.
            // SAFETY: the hook uses only async-signal-safe read/write syscalls.
            unsafe {
                command.pre_exec(move || {
                    let ready = b'r';
                    if libc::write(child_fd, (&ready as *const u8).cast(), 1) != 1 {
                        return Err(std::io::Error::last_os_error());
                    }
                    let mut release = 0u8;
                    if libc::read(child_fd, (&mut release as *mut u8).cast(), 1) != 1 {
                        return Err(std::io::Error::last_os_error());
                    }
                    Ok(())
                });
            }
            let output = mj_core::subprocess::run_capturing_stdout(&mut command).unwrap();
            assert!(output.status.success());
        });
        let mut ready = [0u8; 1];
        (&parent).read_exact(&mut ready).unwrap();
        assert_eq!(ready, [b'r']);
        Self {
            control: parent,
            child,
        }
    }

    pub(crate) fn release_after(self, delay: std::time::Duration) -> std::thread::JoinHandle<()> {
        use std::io::Write;

        let Self { mut control, child } = self;
        std::thread::spawn(move || {
            std::thread::sleep(delay);
            control.write_all(b"e").unwrap();
            child.join().unwrap();
        })
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    // The worker root holds the session transcript and harness homes; it must
    // never be traversable by other local users (#1409).
    #[cfg(unix)]
    #[test]
    fn acquired_worker_root_is_owner_only() {
        use std::os::unix::fs::PermissionsExt;

        let parent = tempfile::tempdir().unwrap();
        let root = parent.path().join("worker-root");
        let _owner = WorkerRootOwner::acquire(&root).unwrap();
        let mode = std::fs::metadata(&root).unwrap().permissions().mode();
        assert_eq!(mode & 0o777, 0o700);
    }

    // Hard-won: #1257: a forked pre-exec child keeps the flock after the Rust owner drops.
    #[test]
    fn root_is_exclusive_before_a_control_socket_exists_and_released_on_drop() {
        let root = tempfile::tempdir().unwrap();
        let owner = WorkerRootOwner::acquire(root.path()).unwrap();
        assert!(WorkerRootOwner::acquire(root.path()).is_err());
        let other = tempfile::tempdir().unwrap();
        let _independent = WorkerRootOwner::acquire(other.path()).unwrap();
        #[cfg(unix)]
        let acquired = {
            let child = ForkedPreExecChild::start();
            drop(owner);
            let acquired = WorkerRootOwner::acquire(root.path());
            child
                .release_after(std::time::Duration::ZERO)
                .join()
                .unwrap();
            acquired
        };
        #[cfg(not(unix))]
        let acquired = {
            drop(owner);
            WorkerRootOwner::acquire(root.path())
        };
        assert!(acquired.is_ok());
    }

    #[test]
    fn a_refused_owner_cannot_modify_the_incumbents_files() {
        let root = tempfile::tempdir().unwrap();
        let _owner = WorkerRootOwner::acquire(root.path()).unwrap();
        for name in [
            "worker.log",
            "worker-startup.json",
            "worker-exit.json",
            "worker.pid",
        ] {
            std::fs::write(root.path().join(name), "incumbent").unwrap();
        }
        assert!(WorkerRootOwner::acquire(root.path()).is_err());
        for name in [
            "worker.log",
            "worker-startup.json",
            "worker-exit.json",
            "worker.pid",
        ] {
            assert_eq!(
                std::fs::read_to_string(root.path().join(name)).unwrap(),
                "incumbent"
            );
        }
    }
}

#[cfg(all(test, unix))]
mod process_tests {
    use super::*;
    use std::os::unix::process::CommandExt;

    const CHILD: &str = "MJ_ROOT_OWNER_CHILD";

    #[test]
    fn worker_root_process_child() {
        let Some(root) = std::env::var_os(CHILD) else {
            return;
        };
        let root = PathBuf::from(root);
        match std::env::var("MJ_ROOT_OWNER_MODE").unwrap().as_str() {
            "contender" => {
                assert!(WorkerRootOwner::acquire(&root).is_err());
            }
            "reexec" => {
                let owner = WorkerRootOwner::acquire(&root).unwrap();
                let fd = owner.set_reexec_inheritance(true).unwrap();
                let error = std::process::Command::new(std::env::current_exe().unwrap())
                    .args([
                        "--exact",
                        "worker_runtime::root_owner::process_tests::worker_root_process_child",
                        "--nocapture",
                    ])
                    .env("MJ_ROOT_OWNER_MODE", "inherited")
                    .env("MJ_ROOT_OWNER_FD", fd.to_string())
                    .exec();
                panic!("re-exec failed: {error}");
            }
            "exit-without-drop" => {
                let owner = WorkerRootOwner::acquire(&root).unwrap();
                std::fs::write(owner.root().join("unclean-exit"), "owned").unwrap();
                std::process::exit(0);
            }
            "inherited" => {
                let fd = std::env::var("MJ_ROOT_OWNER_FD").unwrap().parse().unwrap();
                let owner = WorkerRootOwner::from_reexec(&root, fd).unwrap();
                assert!(WorkerRootOwner::acquire(&root).is_err());
                // Harness subprocesses must not retain ownership after the
                // worker exits. The adopted descriptor is close-on-exec.
                assert_eq!(
                    unsafe { libc::fcntl(fd, libc::F_GETFD) } & libc::FD_CLOEXEC,
                    libc::FD_CLOEXEC
                );
                std::fs::write(owner.root().join("inherited"), "owned").unwrap();
            }
            mode => panic!("unknown root owner child mode {mode}"),
        }
    }

    fn child(root: &Path, mode: &str) {
        let mut command = std::process::Command::new(std::env::current_exe().unwrap());
        command
            .args([
                "--exact",
                "worker_runtime::root_owner::process_tests::worker_root_process_child",
                "--nocapture",
            ])
            .env(CHILD, root)
            .env("MJ_ROOT_OWNER_MODE", mode);
        let output = mj_core::subprocess::run_capturing_stdout(&mut command).unwrap();
        assert!(
            output.status.success(),
            "{}",
            String::from_utf8_lossy(&output.stderr)
        );
    }

    #[test]
    fn a_separate_process_cannot_touch_the_incumbent_before_socket_bind() {
        let root = tempfile::tempdir().unwrap();
        let _owner = WorkerRootOwner::acquire(root.path()).unwrap();
        let journal = root.path().join("relay-events.jsonl");
        std::fs::write(&journal, "incumbent journal").unwrap();
        child(root.path(), "contender");
        assert_eq!(
            std::fs::read_to_string(journal).unwrap(),
            "incumbent journal"
        );
    }

    #[test]
    fn process_exit_releases_ownership_without_rust_cleanup() {
        let root = tempfile::tempdir().unwrap();
        child(root.path(), "exit-without-drop");
        assert!(root.path().join("unclean-exit").exists());
        assert!(WorkerRootOwner::acquire(root.path()).is_ok());
    }

    #[test]
    fn root_ownership_survives_reexec_and_is_released_when_the_process_exits() {
        let root = tempfile::tempdir().unwrap();
        child(root.path(), "reexec");
        assert_eq!(
            std::fs::read_to_string(root.path().join("inherited")).unwrap(),
            "owned"
        );
        assert!(WorkerRootOwner::acquire(root.path()).is_ok());
    }

    #[test]
    fn exit_record_gate_serializes_ordinary_and_panic_writers() {
        let gate = ExitRecordGate::default();
        let mut writes = Vec::new();
        assert!(gate.record_once(|| {
            writes.push("ordinary");
            // A panic while the gate is held must neither deadlock nor overlap.
            assert!(!gate.record_once_nonblocking(|| writes.push("reentrant-panic")));
        }));
        assert!(!gate.record_once_nonblocking(|| writes.push("later-panic")));
        assert!(!gate.record_once(|| writes.push("later-ordinary")));
        assert_eq!(writes, ["ordinary"]);

        // A recovered task panic writes if nothing final has been recorded yet,
        // but does not block the worker's actual exit record from superseding it.
        let panic_first = ExitRecordGate::default();
        let mut order = Vec::new();
        assert!(panic_first.record_once_nonblocking(|| order.push("panic")));
        assert!(panic_first.record_once(|| order.push("ordinary")));
        assert!(!panic_first.record_once_nonblocking(|| order.push("post-exit-panic")));
        assert_eq!(order, ["panic", "ordinary"]);
    }
}
