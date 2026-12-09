//! The ssh-agent socket a local client handed to this process.
//!
//! A daemon outlives the login session that started it, and OpenSSH 10.6
//! gives every `ssh-agent` start a fresh socket path. The `SSH_AUTH_SOCK` the
//! daemon inherited at launch can therefore name an agent that no longer
//! exists while the user's current agent holds the key. Clients send their
//! live socket with each API request (see `mj_client::http`); the daemon
//! prefers it for `ssh` and `scp` children when it is a live socket owned by
//! this user, and otherwise keeps using its own environment. A remote or
//! container daemon never sees the client's path as a live socket on its own
//! host, so it keeps its own agent.
//!
//! One daemon serves one user, and the latest authenticated client is the best
//! evidence of which agent that person is using now, so this is process-wide.

use std::path::{Path, PathBuf};
use std::sync::Mutex;

use super::CommandSpec;

static CLIENT_SOCKET: Mutex<Option<PathBuf>> = Mutex::new(None);

fn client_socket() -> std::sync::MutexGuard<'static, Option<PathBuf>> {
    CLIENT_SOCKET
        .lock()
        .unwrap_or_else(std::sync::PoisonError::into_inner)
}

/// Record the `SSH_AUTH_SOCK` an authenticated client reported.
///
/// A path that is not a live socket owned by this user is ignored, so a stale
/// terminal or a different host cannot replace a working agent. Repeating the
/// same path costs no filesystem access.
pub fn record_client_socket(path: &Path) -> bool {
    let mut slot = client_socket();
    if slot.as_deref() == Some(path) {
        return true;
    }
    let Some(live) = live_socket(path) else {
        return false;
    };
    *slot = Some(live);
    true
}

/// The agent socket to use for an SSH command: the local client's reported
/// socket while it is live, otherwise this process's own `SSH_AUTH_SOCK`.
pub fn resolved_socket() -> Option<PathBuf> {
    if let Some(path) = client_socket().as_deref().and_then(live_socket) {
        return Some(path);
    }
    std::env::var_os("SSH_AUTH_SOCK").and_then(|path| live_socket(Path::new(&path)))
}

/// The agent socket an `ssh` or `scp` child for `spec` should use.
///
/// A command that clears its environment or sets `SSH_AUTH_SOCK` itself is
/// left alone: those callers deliberately choose the agent the child sees.
pub fn ssh_child_socket(spec: &CommandSpec) -> Option<PathBuf> {
    if !is_ssh_program(std::ffi::OsStr::new(&spec.program)) {
        return None;
    }
    if spec.clear_env
        || spec.env.contains_key("SSH_AUTH_SOCK")
        || spec.env_remove.iter().any(|name| name == "SSH_AUTH_SOCK")
    {
        return None;
    }
    resolved_socket()
}

fn is_ssh_program(program: &std::ffi::OsStr) -> bool {
    Path::new(program)
        .file_name()
        .and_then(std::ffi::OsStr::to_str)
        .is_some_and(|name| matches!(name, "ssh" | "scp"))
}

/// A socket this user can actually use, not just a path that exists.
///
/// A socket file outlives an agent that crashed, and a path mounted into a
/// container can name a socket in another network namespace. Both look present
/// to `metadata`; connecting is what proves the agent is reachable.
#[cfg(unix)]
fn live_socket(path: &Path) -> Option<PathBuf> {
    use std::os::unix::fs::{FileTypeExt as _, MetadataExt as _};

    if !path.is_absolute() {
        return None;
    }
    let metadata = std::fs::metadata(path).ok()?;
    if !metadata.file_type().is_socket() {
        return None;
    }
    // SAFETY: geteuid only reads the caller's effective user ID.
    if metadata.uid() != unsafe { libc::geteuid() } {
        return None;
    }
    std::os::unix::net::UnixStream::connect(path).ok()?;
    Some(path.to_owned())
}

/// Windows OpenSSH does not use `SSH_AUTH_SOCK`; every candidate is refused.
#[cfg(not(unix))]
fn live_socket(_path: &Path) -> Option<PathBuf> {
    None
}

#[cfg(all(test, unix))]
pub(crate) fn reset_for_test() {
    *client_socket() = None;
}

#[cfg(all(test, unix))]
mod tests {
    use super::*;
    use std::os::unix::net::UnixListener;

    /// The socket is process-wide state, so the tests that change it take
    /// turns.
    static TEST_LOCK: Mutex<()> = Mutex::new(());

    #[test]
    fn a_live_client_socket_wins_until_the_agent_goes_away() {
        let _guard = TEST_LOCK
            .lock()
            .unwrap_or_else(std::sync::PoisonError::into_inner);
        reset_for_test();
        // A short directory keeps the socket path inside the Unix limit.
        let dir = tempfile::tempdir_in("/tmp").unwrap();
        let socket = dir.path().join("agent.sock");
        let listener = UnixListener::bind(&socket).unwrap();

        assert!(record_client_socket(&socket));
        assert_eq!(resolved_socket(), Some(socket.clone()));

        // A path that is not a socket never replaces the live one.
        let regular = dir.path().join("not-a-socket");
        std::fs::write(&regular, b"x").unwrap();
        assert!(!record_client_socket(&regular));
        assert_eq!(resolved_socket(), Some(socket.clone()));

        // Once the agent is gone the recorded path is not offered again.
        drop(listener);
        std::fs::remove_file(&socket).unwrap();
        assert_ne!(resolved_socket(), Some(socket));

        reset_for_test();
    }
}
