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

// Windows descriptors rely on the inherited %USERPROFILE% ACL, as does the
// daemon loopback token (#1788). Mutual authentication protects stale descriptors.
#[cfg(unix)]
type Stream = tokio::net::UnixStream;
#[cfg(windows)]
type Stream = tokio::net::TcpStream;
#[cfg(unix)]
type Listener = tokio::net::UnixListener;
#[cfg(windows)]
type Listener = tokio::net::TcpListener;

#[cfg(unix)]
type ReadHalf = tokio::net::unix::OwnedReadHalf;
#[cfg(unix)]
type WriteHalf = tokio::net::unix::OwnedWriteHalf;
#[cfg(windows)]
type ReadHalf = tokio::net::tcp::OwnedReadHalf;
#[cfg(windows)]
type WriteHalf = tokio::net::tcp::OwnedWriteHalf;

#[cfg(any(unix, windows))]
pub struct LocalListener {
    inner: Listener,
    #[cfg(windows)]
    secret: [u8; 32],
}
#[cfg(any(unix, windows))]
pub struct LocalPendingConn {
    stream: Stream,
    #[cfg(windows)]
    secret: [u8; 32],
}
#[cfg(any(unix, windows))]
pub struct LocalStream {
    inner: Stream,
}
#[cfg(any(unix, windows))]
pub struct LocalReadHalf {
    inner: ReadHalf,
}
#[cfg(any(unix, windows))]
pub struct LocalWriteHalf {
    inner: WriteHalf,
}

#[cfg(any(unix, windows))]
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
#[cfg(any(unix, windows))]
impl LocalWriteHalf {
    pub fn try_write(&self, bytes: &[u8]) -> std::io::Result<usize> {
        self.inner.try_write(bytes)
    }
    pub async fn writable(&self) -> std::io::Result<()> {
        self.inner.writable().await
    }
}
#[cfg(any(unix, windows))]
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
#[cfg(any(unix, windows))]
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
#[cfg(any(unix, windows))]
impl_read!(LocalStream);
#[cfg(any(unix, windows))]
impl_read!(LocalReadHalf);
#[cfg(any(unix, windows))]
impl_write!(LocalStream);
#[cfg(any(unix, windows))]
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
#[cfg(windows)]
#[derive(serde::Serialize, serde::Deserialize)]
struct Descriptor {
    port: u16,
    token: String,
    pid: u32,
    birth: String,
}

#[cfg(windows)]
fn read_descriptor(path: &Path) -> Result<Descriptor> {
    let descriptor: Descriptor = serde_json::from_slice(&std::fs::read(path)?)?;
    anyhow::ensure!(
        descriptor.port != 0
            && descriptor.pid != 0
            && !descriptor.birth.is_empty()
            && descriptor.token.len() == 64
            && descriptor
                .token
                .bytes()
                .all(|b| b.is_ascii_digit() || (b'a'..=b'f').contains(&b)),
        "invalid local socket descriptor"
    );
    decode_secret(&descriptor.token)?;
    Ok(descriptor)
}

#[cfg(windows)]
fn decode_secret(token: &str) -> Result<[u8; 32]> {
    anyhow::ensure!(token.len() == 64, "invalid local socket token");
    let mut secret = [0; 32];
    for (i, chunk) in token.as_bytes().as_chunks::<2>().0.iter().enumerate() {
        fn nibble(b: u8) -> Option<u8> {
            match b {
                b'0'..=b'9' => Some(b - b'0'),
                b'a'..=b'f' => Some(b - b'a' + 10),
                _ => None,
            }
        }
        secret[i] = nibble(chunk[0]).context("invalid local socket token")? << 4
            | nibble(chunk[1]).context("invalid local socket token")?;
    }
    Ok(secret)
}

#[cfg(windows)]
fn auth_message(label: &[u8], client: &[u8], server: &[u8]) -> Vec<u8> {
    [label, client, server].concat()
}

#[cfg(windows)]
pub fn descriptor_owner(path: &Path) -> Option<(u32, String)> {
    let descriptor = read_descriptor(path).ok()?;
    Some((descriptor.pid, descriptor.birth))
}

#[cfg(windows)]
pub fn bind_owned_local_listener(path: &Path) -> Result<(LocalListener, SocketGuard)> {
    let path = if path.is_absolute() {
        path.to_owned()
    } else {
        std::env::current_dir()?.join(path)
    };
    let listener = std::net::TcpListener::bind("127.0.0.1:0")?;
    listener.set_nonblocking(true)?;
    let port = listener.local_addr()?.port();
    let inner = Listener::from_std(listener)?;
    let mut random = [0u8; 32];
    getrandom::fill(&mut random)
        .map_err(|e| anyhow::anyhow!("generate local socket token: {e}"))?;
    let mut token = [0u8; 64];
    const HEX: &[u8; 16] = b"0123456789abcdef";
    for (i, byte) in random.into_iter().enumerate() {
        token[2 * i] = HEX[(byte >> 4) as usize];
        token[2 * i + 1] = HEX[(byte & 15) as usize];
    }
    let pid = std::process::id();
    let descriptor = Descriptor {
        port,
        token: std::str::from_utf8(&token)?.to_owned(),
        pid,
        birth: crate::subprocess::process_birth_identity(pid)?,
    };
    crate::config::atomic_write(&path, &serde_json::to_vec(&descriptor)?)?;
    Ok((
        LocalListener {
            inner,
            secret: random,
        },
        SocketGuard(path),
    ))
}
#[cfg(any(unix, windows))]
impl LocalListener {
    pub async fn accept_pending(&self) -> std::io::Result<LocalPendingConn> {
        let (stream, _) = self.inner.accept().await?;
        #[cfg(windows)]
        let _ = stream.set_nodelay(true);
        Ok(LocalPendingConn {
            stream,
            #[cfg(windows)]
            secret: self.secret,
        })
    }
}
// Loopback clients send the fixed preface immediately; bound only unauthenticated peers.
#[cfg(windows)]
const AUTH_HANDSHAKE_TIMEOUT: std::time::Duration = std::time::Duration::from_secs(5);

#[cfg(any(unix, windows))]
impl LocalPendingConn {
    pub async fn finish(self) -> Result<LocalStream> {
        #[cfg(windows)]
        {
            self.finish_within(AUTH_HANDSHAKE_TIMEOUT).await
        }
        #[cfg(unix)]
        {
            Ok(LocalStream { inner: self.stream })
        }
    }

    #[cfg(windows)]
    async fn finish_within(mut self, timeout: std::time::Duration) -> Result<LocalStream> {
        use tokio::io::{AsyncReadExt, AsyncWriteExt};
        tokio::time::timeout(timeout, async {
            let mut client = [0u8; 32];
            self.stream
                .read_exact(&mut client)
                .await
                .context("unauthorized local socket client")?;
            let mut server = [0u8; 32];
            getrandom::fill(&mut server)
                .map_err(|e| anyhow::anyhow!("generate server nonce: {e}"))?;
            let key = ring::hmac::Key::new(ring::hmac::HMAC_SHA256, &self.secret);
            let tag =
                ring::hmac::sign(&key, &auth_message(b"mj-local-server-v1", &client, &server));
            self.stream.write_all(&server).await?;
            self.stream.write_all(tag.as_ref()).await?;
            self.stream.flush().await?;
            let mut client_tag = [0u8; 32];
            self.stream
                .read_exact(&mut client_tag)
                .await
                .context("unauthorized local socket client")?;
            ring::hmac::verify(
                &key,
                &auth_message(b"mj-local-client-v1", &client, &server),
                &client_tag,
            )
            .map_err(|_| anyhow::anyhow!("unauthorized local socket client"))?;
            Ok(LocalStream { inner: self.stream })
        })
        .await
        .map_err(|_| anyhow::anyhow!("local socket authentication timed out"))?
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
#[cfg(windows)]
pub async fn connect_local_stream(path: &Path) -> Result<LocalStream> {
    connect_local_stream_within(path, AUTH_HANDSHAKE_TIMEOUT).await
}

#[cfg(windows)]
async fn connect_local_stream_within(
    path: &Path,
    timeout: std::time::Duration,
) -> Result<LocalStream> {
    use tokio::io::{AsyncReadExt, AsyncWriteExt};
    let descriptor = read_descriptor(path)?;
    let secret = decode_secret(&descriptor.token)?;
    tokio::time::timeout(timeout, async {
        let mut stream = Stream::connect(("127.0.0.1", descriptor.port)).await?;
        let _ = stream.set_nodelay(true);
        let mut client = [0u8; 32];
        getrandom::fill(&mut client).map_err(|e| anyhow::anyhow!("generate client nonce: {e}"))?;
        stream.write_all(&client).await?;
        stream.flush().await?;
        let mut response = [0u8; 64];
        stream
            .read_exact(&mut response)
            .await
            .context("unauthorized local socket server")?;
        let (server, tag) = response.split_at(32);
        let key = ring::hmac::Key::new(ring::hmac::HMAC_SHA256, &secret);
        ring::hmac::verify(
            &key,
            &auth_message(b"mj-local-server-v1", &client, server),
            tag,
        )
        .map_err(|_| anyhow::anyhow!("unauthorized local socket server"))?;
        let tag = ring::hmac::sign(&key, &auth_message(b"mj-local-client-v1", &client, server));
        stream.write_all(tag.as_ref()).await?;
        stream.flush().await?;
        Ok(LocalStream { inner: stream })
    })
    .await
    .map_err(|_| anyhow::anyhow!("local socket authentication timed out"))?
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

#[cfg(all(test, windows))]
mod windows_tests {
    use super::*;
    use tokio::io::{AsyncReadExt, AsyncWriteExt};
    use tokio::time::{Duration, timeout};
    async fn bounded<T>(f: impl std::future::Future<Output = T>) -> T {
        timeout(Duration::from_secs(5), f)
            .await
            .expect("socket timeout")
    }
    #[tokio::test]
    async fn mutual_auth_preserves_pipelined_bytes_and_half_close() {
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("control.sock");
        let (listener, guard) = bind_owned_local_listener(&path).unwrap();
        let other = dir.path().join("other.sock");
        let (_other_listener, other_guard) = bind_owned_local_listener(&other).unwrap();
        let descriptor = read_descriptor(&path).unwrap();
        let key = ring::hmac::Key::new(
            ring::hmac::HMAC_SHA256,
            &decode_secret(&descriptor.token).unwrap(),
        );
        let mut client = bounded(Stream::connect(("127.0.0.1", descriptor.port)))
            .await
            .unwrap();
        let pending = bounded(listener.accept_pending()).await.unwrap();
        let server = crate::runtime::spawn(async move {
            let mut stream = bounded(pending.finish()).await.unwrap();
            let mut payload = [0; 7];
            bounded(stream.read_exact(&mut payload)).await.unwrap();
            assert_eq!(&payload, b"payload");
            assert_eq!(bounded(stream.read(&mut [0; 1])).await.unwrap(), 0);
            bounded(stream.write_all(&vec![7; 256 * 1024]))
                .await
                .unwrap();
        });
        let nonce = [4u8; 32];
        bounded(client.write_all(&nonce)).await.unwrap();
        let mut response = [0; 64];
        bounded(client.read_exact(&mut response)).await.unwrap();
        let (server_nonce, tag) = response.split_at(32);
        ring::hmac::verify(
            &key,
            &auth_message(b"mj-local-server-v1", &nonce, server_nonce),
            tag,
        )
        .unwrap();
        let tag = ring::hmac::sign(
            &key,
            &auth_message(b"mj-local-client-v1", &nonce, server_nonce),
        );
        let mut data = tag.as_ref().to_vec();
        data.extend_from_slice(b"payload");
        bounded(client.write_all(&data)).await.unwrap();
        bounded(client.shutdown()).await.unwrap();
        let mut reply = vec![0; 256 * 1024];
        bounded(client.read_exact(&mut reply)).await.unwrap();
        assert!(reply.iter().all(|b| *b == 7));
        bounded(server).await.unwrap();
        drop(guard);
        assert!(!path.exists());
        assert!(other.exists());
        drop(other_guard);
    }
    #[tokio::test]
    async fn invalid_and_reflected_client_tags_are_rejected() {
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("socket");
        let (listener, _guard) = bind_owned_local_listener(&path).unwrap();
        let descriptor = read_descriptor(&path).unwrap();
        for reflected in [false, true] {
            let mut client = bounded(Stream::connect(("127.0.0.1", descriptor.port)))
                .await
                .unwrap();
            let pending = bounded(listener.accept_pending()).await.unwrap();
            let task = crate::runtime::spawn(async move { pending.finish().await });
            bounded(client.write_all(&[3; 32])).await.unwrap();
            let mut response = [0; 64];
            bounded(client.read_exact(&mut response)).await.unwrap();
            let tag = if reflected {
                &response[32..]
            } else {
                &[0u8; 32]
            };
            bounded(client.write_all(tag)).await.unwrap();
            assert!(bounded(task).await.unwrap().is_err());
        }
    }
    #[tokio::test]
    async fn rogue_server_cannot_obtain_client_authentication() {
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("socket");
        for mode in 0..4 {
            let listener = Listener::bind(("127.0.0.1", 0)).await.unwrap();
            let token = "1a".repeat(32);
            let descriptor = Descriptor {
                port: listener.local_addr().unwrap().port(),
                token: token.clone(),
                pid: 1,
                birth: "win:1".into(),
            };
            std::fs::write(&path, serde_json::to_vec(&descriptor).unwrap()).unwrap();
            let task = crate::runtime::spawn(async move {
                let (mut stream, _) = listener.accept().await.unwrap();
                let mut nonce = [0; 32];
                bounded(stream.read_exact(&mut nonce)).await.unwrap();
                let mut response = [0u8; 64];
                match mode {
                    0 => response[..3].copy_from_slice(b"OK\n"),
                    1 => response.fill(0x55),
                    2 => {
                        response[..32].copy_from_slice(&nonce);
                        response[32..].copy_from_slice(&nonce);
                    }
                    _ => {
                        response[..32].fill(7);
                        let wrong = ring::hmac::Key::new(ring::hmac::HMAC_SHA256, &[9; 32]);
                        let tag = ring::hmac::sign(
                            &wrong,
                            &auth_message(b"mj-local-server-v1", &nonce, &response[..32]),
                        );
                        response[32..].copy_from_slice(tag.as_ref());
                    }
                }
                bounded(stream.write_all(&response)).await.unwrap();
                let mut extra = [0; 32];
                assert_eq!(bounded(stream.read(&mut extra)).await.unwrap(), 0);
                assert_ne!(nonce, decode_secret(&token).unwrap());
            });
            let error = bounded(connect_local_stream(&path)).await.err().unwrap();
            assert!(format!("{error:#}").contains("unauthorized local socket server"));
            bounded(task).await.unwrap();
        }
    }
    #[tokio::test]
    async fn handshake_timeouts_do_not_limit_authenticated_idle_streams() {
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("socket");
        let (listener, _guard) = bind_owned_local_listener(&path).unwrap();
        let descriptor = read_descriptor(&path).unwrap();
        let mut stalled = bounded(Stream::connect(("127.0.0.1", descriptor.port)))
            .await
            .unwrap();
        bounded(stalled.write_all(&[1; 8])).await.unwrap();
        let pending = bounded(listener.accept_pending()).await.unwrap();
        let error = timeout(
            Duration::from_secs(2),
            pending.finish_within(Duration::from_millis(100)),
        )
        .await
        .unwrap()
        .err()
        .unwrap();
        assert!(error.to_string().contains("timed out"));
        let server = crate::runtime::spawn(async move {
            let pending = bounded(listener.accept_pending()).await.unwrap();
            let mut stream = pending
                .finish_within(Duration::from_millis(100))
                .await
                .unwrap();
            let mut buf = [0; 7];
            bounded(stream.read_exact(&mut buf)).await.unwrap();
            assert_eq!(&buf, b"payload");
        });
        let mut client = bounded(connect_local_stream_within(
            &path,
            Duration::from_millis(100),
        ))
        .await
        .unwrap();
        tokio::time::sleep(Duration::from_millis(200)).await;
        bounded(client.write_all(b"payload")).await.unwrap();
        bounded(server).await.unwrap();
        let rogue = Listener::bind(("127.0.0.1", 0)).await.unwrap();
        let desc = Descriptor {
            port: rogue.local_addr().unwrap().port(),
            token: "1a".repeat(32),
            pid: 1,
            birth: "win:1".into(),
        };
        std::fs::write(&path, serde_json::to_vec(&desc).unwrap()).unwrap();
        let task = crate::runtime::spawn(async move {
            let (_stream, _) = rogue.accept().await.unwrap();
            tokio::time::sleep(Duration::from_millis(300)).await;
        });
        let error = timeout(
            Duration::from_secs(2),
            connect_local_stream_within(&path, Duration::from_millis(100)),
        )
        .await
        .unwrap()
        .err()
        .unwrap();
        assert!(error.to_string().contains("timed out"));
        bounded(task).await.unwrap();
    }
}
