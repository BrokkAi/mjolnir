//! Linux worker ancestry used by daemon launch and diagnostics.

use std::path::PathBuf;

/// The nearest worker which can adopt this process's descendants.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct WorkerAncestor {
    pub pid: u32,
    pub root: PathBuf,
}

/// Find a worker among a process's ancestors.
#[cfg(target_os = "linux")]
pub fn worker_ancestor(pid: u32) -> Option<WorkerAncestor> {
    let mut pid = pid;
    while pid > 1 {
        let stat = std::fs::read_to_string(format!("/proc/{pid}/stat"))
            .map_err(|error| tracing::debug!(pid, %error, "could not read process ancestry"))
            .ok()?;
        pid = stat
            .rsplit_once(')')?
            .1
            .split_whitespace()
            .nth(1)?
            .parse()
            .ok()?;
        if pid <= 1 {
            break;
        }
        let command = std::fs::read(format!("/proc/{pid}/cmdline"))
            .map_err(|error| tracing::debug!(pid, %error, "could not read ancestor command"))
            .ok()?;
        if let Some(root) = worker_root_from_command(&command) {
            return Some(WorkerAncestor { pid, root });
        }
    }
    None
}

#[cfg(target_os = "linux")]
fn worker_root_from_command(command: &[u8]) -> Option<PathBuf> {
    use std::os::unix::ffi::OsStringExt;
    let args: Vec<_> = command.split(|byte| *byte == 0).collect();
    let index = args
        .windows(3)
        .position(|args| args == [&b"worker"[..], &b"run"[..], &b"--root"[..]])?;
    let root = args.get(index + 3)?;
    (!root.is_empty()).then(|| std::ffi::OsString::from_vec(root.to_vec()).into())
}

#[cfg(all(test, target_os = "linux"))]
mod tests {
    // v2.65.0's mj-controller/src/targets/worker_daemon.rs matches this form.
    #[test]
    fn recognizes_the_frozen_worker_command_with_non_utf8_root() {
        let root = super::worker_root_from_command(
            b"/opt/hel\0worker\0run\0--root\0/worker/\xff\0--config\0file\0",
        )
        .unwrap();
        use std::os::unix::ffi::OsStrExt;
        assert_eq!(root.as_os_str().as_bytes(), b"/worker/\xff");
        assert!(
            super::worker_root_from_command(b"/opt/hel\0worker\0stop\0--root\0/worker/1\0")
                .is_none()
        );
    }
}

#[cfg(not(target_os = "linux"))]
pub fn worker_ancestor(_pid: u32) -> Option<WorkerAncestor> {
    None
}

/// Describe the operational risk to a user.
pub fn warning(worker: &WorkerAncestor) -> String {
    let session = worker
        .root
        .file_name()
        .unwrap_or(worker.root.as_os_str())
        .to_string_lossy();
    format!(
        "the daemon is a descendant of session {session}'s worker; stopping that session can stop the daemon. Restart the daemon from a terminal outside any session."
    )
}
