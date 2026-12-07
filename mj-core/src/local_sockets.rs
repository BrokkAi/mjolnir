//! Unix domain socket binding and connecting that tolerates long paths.
//!
//! The kernel copies the socket path into `sockaddr_un.sun_path`, which holds
//! 104 bytes on macOS and 108 on Linux. Worker sockets live under
//! `<data_dir>/workers/<32-hex session id>/`, which routinely exceeds the macOS
//! limit even though every individual component is short.
//!
//! The limit applies to the string handed to the kernel, not to the resolved
//! location, so a bare file name always fits. When a path is too long we
//! switch the process working directory to the socket's parent, bind or
//! connect the bare file name, and switch back. A process-wide mutex
//! serializes those switches and a drop guard restores the previous directory
//! on every exit path, so the switch is invisible to the rest of the process.
//! Callers must hold no other relative-path assumptions for the duration of
//! the call.

use std::path::{Path, PathBuf};

#[cfg(unix)]
use std::os::unix::ffi::OsStrExt;
#[cfg(unix)]
use std::os::unix::net::{UnixListener, UnixStream};
#[cfg(unix)]
use std::sync::Mutex;

#[cfg(unix)]
use anyhow::Context;
use anyhow::Result;

#[cfg(unix)]
static CWD_SWITCH: Mutex<()> = Mutex::new(());

/// Number of path bytes the platform accepts in a Unix socket address.
///
/// This is `sun_path`'s length minus the terminating NUL.
#[cfg(unix)]
pub fn unix_socket_path_limit() -> usize {
    // SAFETY: `sockaddr_un` is a plain C struct with no invalid bit patterns.
    let addr: libc::sockaddr_un = unsafe { std::mem::zeroed() };
    addr.sun_path.len() - 1
}

/// Bind a Unix listener at `path`, working around `sun_path` length limits.
#[cfg(unix)]
pub fn bind_unix_listener(path: &Path) -> Result<UnixListener> {
    with_short_socket_name(path, |short| UnixListener::bind(short))
        .with_context(|| format!("bind unix socket {}", path.display()))
}

#[cfg(unix)]
// Capture both sides: overlay filesystems can report a successful operation
// while subsequent path lookup still exposes an old inode.
pub fn log_socket_operation(
    path: &std::path::Path,
    operation: &str,
    error: Option<&anyhow::Error>,
) {
    use std::os::unix::fs::MetadataExt;
    let metadata = std::fs::symlink_metadata(path);
    let errno = error
        .and_then(|error| error.downcast_ref::<std::io::Error>())
        .and_then(std::io::Error::raw_os_error);
    let inode = metadata.as_ref().ok().map(MetadataExt::ino);
    let links = metadata.as_ref().ok().map(MetadataExt::nlink);
    let mode = metadata.as_ref().ok().map(MetadataExt::mode);
    let device = metadata.as_ref().ok().map(MetadataExt::dev);
    let file_type = metadata.as_ref().ok().map(|m| m.file_type());
    let lookup_errno = metadata
        .as_ref()
        .err()
        .and_then(std::io::Error::raw_os_error);
    tracing::info!(socket = %path.display(), operation, success = error.is_none(),
        ?errno, ?error, ?inode, ?links, ?mode, ?device, ?file_type, ?lookup_errno,
        pid = std::process::id(), "unix socket operation");
}

#[cfg(not(unix))]
pub fn log_socket_operation(path: &Path, operation: &str, error: Option<&anyhow::Error>) {
    let errno = error
        .and_then(|e| e.downcast_ref::<std::io::Error>())
        .and_then(std::io::Error::raw_os_error);
    tracing::info!(socket = %path.display(), operation, success = error.is_none(), ?errno, ?error, pid = std::process::id(), "local socket operation");
}

/// Owns the filesystem entry for a bound listener.
pub struct SocketGuard(PathBuf);

impl Drop for SocketGuard {
    fn drop(&mut self) {
        log_socket_operation(&self.0, "shutdown: before unlink", None);
        let result = std::fs::remove_file(&self.0).map_err(anyhow::Error::from);
        log_socket_operation(&self.0, "shutdown: unlink", result.as_ref().err());
        if let Err(error) = result {
            tracing::warn!(socket = %self.0.display(), %error, "unlink unix socket failed");
        }
    }
}

/// Bind an owner-only worker socket and retain its full path for cleanup.
#[cfg(unix)]
pub fn bind_owned_unix_listener(path: &Path) -> Result<(UnixListener, SocketGuard)> {
    use std::os::unix::fs::PermissionsExt;
    let path = if path.is_absolute() {
        path.to_path_buf()
    } else {
        std::env::current_dir()?.join(path)
    };
    let listener = bind_unix_listener(&path)?;
    let guard = SocketGuard(path);
    std::fs::set_permissions(&guard.0, std::fs::Permissions::from_mode(0o600))
        .with_context(|| format!("restrict unix socket {}", guard.0.display()))?;
    Ok((listener, guard))
}

/// Connect to a Unix socket at `path`, working around `sun_path` length limits.
#[cfg(unix)]
pub fn connect_unix_stream(path: &Path) -> Result<UnixStream> {
    with_short_socket_name(path, |short| UnixStream::connect(short))
        .with_context(|| format!("connect unix socket {}", path.display()))
}

/// Run `act` on a socket address short enough for `sun_path`.
///
/// Uses `path` directly when it already fits; otherwise runs `act` on the bare
/// file name with the process working directory moved to `path`'s parent.
#[cfg(unix)]
fn with_short_socket_name<T>(
    path: &Path,
    act: impl FnOnce(&Path) -> std::io::Result<T>,
) -> Result<T> {
    if path.as_os_str().as_bytes().len() <= unix_socket_path_limit() {
        return Ok(act(path)?);
    }

    let parent = path
        .parent()
        .with_context(|| format!("socket path has no parent directory: {}", path.display()))?;
    let name = path
        .file_name()
        .with_context(|| format!("socket path has no file name: {}", path.display()))?;

    let _serialized = CWD_SWITCH
        .lock()
        .unwrap_or_else(|poisoned| poisoned.into_inner());
    let _restore = WorkingDirectoryGuard::switch_to(parent)?;
    Ok(act(Path::new(name))?)
}

/// Restores the previous working directory when dropped.
#[cfg(unix)]
struct WorkingDirectoryGuard {
    previous: PathBuf,
}

#[cfg(unix)]
impl WorkingDirectoryGuard {
    fn switch_to(directory: &Path) -> Result<Self> {
        let previous = std::env::current_dir().context("read current working directory")?;
        std::env::set_current_dir(directory)
            .with_context(|| format!("enter socket directory {}", directory.display()))?;
        Ok(Self { previous })
    }
}

#[cfg(unix)]
impl Drop for WorkingDirectoryGuard {
    fn drop(&mut self) {
        if let Err(error) = std::env::set_current_dir(&self.previous) {
            tracing::error!(
                directory = %self.previous.display(),
                %error,
                "failed to restore working directory after binding a unix socket"
            );
        }
    }
}

#[cfg(not(unix))]
pub fn unix_socket_path_limit() -> usize {
    0
}

#[cfg(not(unix))]
pub fn bind_unix_listener(_path: &Path) -> Result<std::convert::Infallible> {
    anyhow::bail!("Unix domain sockets require Unix")
}

#[cfg(not(unix))]
pub fn connect_unix_stream(_path: &Path) -> Result<std::convert::Infallible> {
    anyhow::bail!("Unix domain sockets require Unix")
}

#[cfg(unix)]
type Stream = tokio::net::UnixStream;
#[cfg(unix)]
type Listener = tokio::net::UnixListener;

#[cfg(unix)]
type ReadHalf = tokio::net::unix::OwnedReadHalf;
#[cfg(unix)]
type WriteHalf = tokio::net::unix::OwnedWriteHalf;

#[cfg(unix)]
pub struct LocalListener {
    inner: Listener,
}
#[cfg(unix)]
pub struct LocalPendingConn {
    stream: Stream,
}
#[cfg(unix)]
pub struct LocalStream {
    inner: Stream,
}
#[cfg(unix)]
pub struct LocalReadHalf {
    inner: ReadHalf,
}
#[cfg(unix)]
pub struct LocalWriteHalf {
    inner: WriteHalf,
}

#[cfg(unix)]
impl LocalStream {
    pub fn into_split(self) -> (LocalReadHalf, LocalWriteHalf) {
        let (read, write) = self.inner.into_split();
        (
            LocalReadHalf { inner: read },
            LocalWriteHalf { inner: write },
        )
    }
}
#[cfg(unix)]
impl From<tokio::net::UnixStream> for LocalStream {
    fn from(inner: tokio::net::UnixStream) -> Self {
        Self { inner }
    }
}
#[cfg(unix)]
impl LocalWriteHalf {
    pub fn try_write(&self, bytes: &[u8]) -> std::io::Result<usize> {
        self.inner.try_write(bytes)
    }
    pub async fn writable(&self) -> std::io::Result<()> {
        self.inner.writable().await
    }
}
#[cfg(unix)]
macro_rules! impl_read {
    ($ty:ty) => {
        impl tokio::io::AsyncRead for $ty {
            fn poll_read(
                mut self: std::pin::Pin<&mut Self>,
                cx: &mut std::task::Context<'_>,
                buf: &mut tokio::io::ReadBuf<'_>,
            ) -> std::task::Poll<std::io::Result<()>> {
                std::pin::Pin::new(&mut self.inner).poll_read(cx, buf)
            }
        }
    };
}
#[cfg(unix)]
macro_rules! impl_write {
    ($ty:ty) => {
        impl tokio::io::AsyncWrite for $ty {
            fn poll_write(
                mut self: std::pin::Pin<&mut Self>,
                cx: &mut std::task::Context<'_>,
                buf: &[u8],
            ) -> std::task::Poll<std::io::Result<usize>> {
                std::pin::Pin::new(&mut self.inner).poll_write(cx, buf)
            }
            fn poll_flush(
                mut self: std::pin::Pin<&mut Self>,
                cx: &mut std::task::Context<'_>,
            ) -> std::task::Poll<std::io::Result<()>> {
                std::pin::Pin::new(&mut self.inner).poll_flush(cx)
            }
            fn poll_shutdown(
                mut self: std::pin::Pin<&mut Self>,
                cx: &mut std::task::Context<'_>,
            ) -> std::task::Poll<std::io::Result<()>> {
                std::pin::Pin::new(&mut self.inner).poll_shutdown(cx)
            }
        }
    };
}
#[cfg(unix)]
impl_read!(LocalStream);
#[cfg(unix)]
impl_read!(LocalReadHalf);
#[cfg(unix)]
impl_write!(LocalStream);
#[cfg(unix)]
impl_write!(LocalWriteHalf);

#[cfg(unix)]
pub fn bind_owned_local_listener(path: &Path) -> Result<(LocalListener, SocketGuard)> {
    let (listener, guard) = bind_owned_unix_listener(path)?;
    listener.set_nonblocking(true)?;
    Ok((
        LocalListener {
            inner: Listener::from_std(listener)?,
        },
        guard,
    ))
}
#[cfg(unix)]
impl LocalListener {
    pub async fn accept_pending(&self) -> std::io::Result<LocalPendingConn> {
        let (stream, _) = self.inner.accept().await?;
        Ok(LocalPendingConn { stream })
    }
}
#[cfg(unix)]
impl LocalPendingConn {
    pub async fn finish(self) -> Result<LocalStream> {
        Ok(LocalStream { inner: self.stream })
    }
}
#[cfg(unix)]
pub async fn connect_local_stream(path: &Path) -> Result<LocalStream> {
    let stream = connect_unix_stream(path)?;
    stream.set_nonblocking(true)?;
    Ok(LocalStream {
        inner: Stream::from_std(stream)?,
    })
}
#[cfg(all(test, unix))]
mod tests {
    use super::*;
    use std::io::{Read, Write};

    /// Nested directories whose joined length is guaranteed to exceed
    /// `sun_path` on every supported platform.
    fn deep_directory(base: &Path) -> PathBuf {
        let mut directory = base.to_path_buf();
        while directory.as_os_str().len() < 200 {
            directory.push("nested-directory-component");
        }
        std::fs::create_dir_all(&directory).expect("create nested directories");
        directory
    }

    // Hard-won: d1744be0: long Unix socket paths made most macOS and some Linux worker launches fail
    #[test]
    fn bind_and_connect_work_through_a_path_longer_than_sun_path() {
        // Changing cwd affects every thread, including concurrent subprocess
        // launches. Exercise the long-path fallback in its own process.
        const CHILD: &str = "MJ_LONG_SOCKET_PATH_TEST_CHILD";
        if std::env::var_os(CHILD).is_none() {
            let mut command = std::process::Command::new(std::env::current_exe().unwrap());
            command
                .args([
                    "--exact",
                    "local_sockets::tests::bind_and_connect_work_through_a_path_longer_than_sun_path",
                    "--nocapture",
                ])
                .env(CHILD, "1");
            let output = crate::subprocess::run_with_input(&mut command, &[]).unwrap();
            assert!(
                output.status.success(),
                "long socket path test failed: {}\n{}",
                String::from_utf8_lossy(&output.stdout),
                String::from_utf8_lossy(&output.stderr),
            );
            return;
        }
        let temporary = tempfile::tempdir().expect("tempdir");
        let socket = deep_directory(temporary.path()).join("control.sock");
        assert!(socket.as_os_str().len() > unix_socket_path_limit());

        let before = std::env::current_dir().expect("cwd");
        let listener = bind_unix_listener(&socket).expect("bind long path");
        assert_eq!(std::env::current_dir().expect("cwd"), before);

        let accepting = std::thread::spawn(move || {
            let (mut stream, _) = listener.accept().expect("accept");
            let mut byte = [0u8; 1];
            stream.read_exact(&mut byte).expect("read");
            byte[0]
        });

        let mut client = connect_unix_stream(&socket).expect("connect long path");
        assert_eq!(std::env::current_dir().expect("cwd"), before);
        client.write_all(&[7]).expect("write");
        drop(client);

        assert_eq!(accepting.join().expect("join"), 7);
    }
}
