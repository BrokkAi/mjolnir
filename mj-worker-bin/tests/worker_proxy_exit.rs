//! A relay proxy whose worker dies must exit, even while its client still
//! holds the proxy's stdin open.
//!
//! Before the fix the proxy finished forwarding and then hung in Tokio
//! runtime shutdown: the global stdin reader owns a blocking pool thread
//! whose read cannot be cancelled, and the controller does not close the
//! proxy's stdin while it waits for a reply. The proxy stayed alive with no
//! worker behind it, its stdout never closed, and the controller waited out
//! its full relay timeout before noticing.

#![cfg(any(unix, windows))]

mj_core::enable_test_fixtures_on_startup!();

use mj_core::local_sockets::{LocalListener, LocalStream, bind_owned_local_listener};
use std::io::{Read, Write};
use std::process::{Child, Command, Stdio};
use std::time::{Duration, Instant};
use tokio::io::{AsyncReadExt, AsyncWriteExt};

const ACCEPT_WAIT: Duration = Duration::from_secs(10);
const EXIT_WAIT: Duration = Duration::from_secs(10);

/// The proxy under test is a real process. Kill it however the test ends.
struct ReapChild(Child);

impl Drop for ReapChild {
    fn drop(&mut self) {
        if self.0.try_wait().ok().flatten().is_none() {
            let _ = self.0.kill();
            let _ = self.0.wait();
        }
    }
}

fn drain_stderr(mut stderr: std::process::ChildStderr) -> std::sync::mpsc::Receiver<String> {
    let (tx, rx) = std::sync::mpsc::channel();
    std::thread::spawn(move || {
        let mut bytes = Vec::new();
        let _ = stderr.read_to_end(&mut bytes);
        let _ = tx.send(String::from_utf8_lossy(&bytes).into_owned());
    });
    rx
}

async fn accept_within(
    listener: &LocalListener,
    proxy: &mut ReapChild,
    stderr: &std::sync::mpsc::Receiver<String>,
    wait: Duration,
) -> LocalStream {
    let deadline = tokio::time::Instant::now() + wait;
    let accept = async { listener.accept_pending().await?.finish().await };
    tokio::pin!(accept);
    loop {
        tokio::select! {
            result = &mut accept => {
                return result.expect("accept the relay proxy connection");
            }
            _ = tokio::time::sleep(Duration::from_millis(50)) => {
                if let Some(status) = proxy.0.try_wait().expect("poll relay proxy before connect") {
                    let stderr_text = stderr.recv_timeout(Duration::from_secs(2)).unwrap_or_default();
                    panic!("relay proxy exited before connecting: {status}\nstderr:\n{stderr_text}");
                }
                if tokio::time::Instant::now() >= deadline {
                    let _ = proxy.0.kill();
                    let status = proxy.0.wait().ok();
                    let stderr_text = stderr.recv_timeout(Duration::from_secs(2)).unwrap_or_default();
                    panic!("relay proxy connection timed out (status: {status:?})\nstderr:\n{stderr_text}");
                }
            }
        }
    }
}

// Hard-won: 5dc31b4: a dead worker left its proxy waiting for the 900-second relay timeout.
#[tokio::test]
async fn a_proxy_exits_when_its_worker_dies_while_its_client_holds_stdin_open() {
    let root = tempfile::tempdir().expect("create a proxy test root");
    let (listener, _guard) = bind_owned_local_listener(&root.path().join("control.sock"))
        .expect("bind a fake control socket");

    let mut command = Command::new(env!("CARGO_BIN_EXE_mj-worker"));
    command
        .args(["worker", "proxy", "--root"])
        .arg(root.path())
        .env("MJ_DATA_DIR", root.path().join("data"))
        .env("MJ_CONFIG_DIR", root.path().join("config"))
        .stdin(Stdio::piped())
        .stdout(Stdio::piped())
        .stderr(Stdio::piped());
    let mut proxy = ReapChild(command.spawn().expect("start the relay proxy"));
    let mut client_stdin = proxy.0.stdin.take().expect("relay proxy stdin");
    // Hold the read end open: a closed stdout would end the proxy for the
    // wrong reason.
    let _client_stdout = proxy.0.stdout.take().expect("relay proxy stdout");
    let stderr = drain_stderr(proxy.0.stderr.take().expect("relay proxy stderr"));

    let mut worker = accept_within(&listener, &mut proxy, &stderr, ACCEPT_WAIT).await;
    // The proxy forwards nothing until its client speaks first.
    client_stdin
        .write_all(b"hello\n")
        .expect("send the first request");
    client_stdin.flush().expect("flush the first request");
    let mut request = [0_u8; 6];
    tokio::time::timeout(ACCEPT_WAIT, worker.read_exact(&mut request))
        .await
        .unwrap()
        .expect("the proxy forwards the first request");
    assert_eq!(&request, b"hello\n");

    // The worker dies. Its client does not: it still owns the proxy's stdin,
    // waiting for a response that will never arrive.
    drop(worker);
    drop(listener);

    let deadline = Instant::now() + EXIT_WAIT;
    let status = loop {
        if let Some(status) = proxy.0.try_wait().expect("poll the relay proxy") {
            break status;
        }
        assert!(
            Instant::now() < deadline,
            "relay proxy stayed alive after its worker closed the control socket"
        );
        std::thread::sleep(Duration::from_millis(50));
    };
    assert!(
        status.success(),
        "a proxy that outlives its worker exits cleanly, got {status}"
    );
    drop(client_stdin);
}

#[tokio::test]
async fn proxy_stdin_eof_half_closes_worker_socket() {
    let root = tempfile::tempdir().unwrap();
    let (listener, _guard) = bind_owned_local_listener(&root.path().join("control.sock")).unwrap();
    let mut command = Command::new(env!("CARGO_BIN_EXE_mj-worker"));
    command
        .args(["worker", "proxy", "--root"])
        .arg(root.path())
        .env("MJ_DATA_DIR", root.path().join("data"))
        .env("MJ_CONFIG_DIR", root.path().join("config"))
        .stdin(Stdio::piped())
        .stdout(Stdio::piped())
        .stderr(Stdio::piped());
    let mut proxy = ReapChild(command.spawn().unwrap());
    let mut stdin = proxy.0.stdin.take().unwrap();
    let mut stdout = proxy.0.stdout.take().unwrap();
    let stderr = drain_stderr(proxy.0.stderr.take().unwrap());
    let (output_sender, output) = std::sync::mpsc::channel();
    std::thread::spawn(move || {
        let mut bytes = Vec::new();
        let _ = output_sender.send(stdout.read_to_end(&mut bytes).map(|_| bytes));
    });
    let mut worker = accept_within(&listener, &mut proxy, &stderr, ACCEPT_WAIT).await;
    stdin.write_all(b"request").unwrap();
    let mut request = [0; 7];
    tokio::time::timeout(ACCEPT_WAIT, worker.read_exact(&mut request))
        .await
        .unwrap()
        .unwrap();
    drop(stdin);
    let mut byte = [0; 1];
    assert_eq!(
        tokio::time::timeout(ACCEPT_WAIT, worker.read(&mut byte))
            .await
            .unwrap()
            .unwrap(),
        0
    );
    // A half-close, not a full close: the reply written after EOF still
    // reaches the client whole, across more than one 64 KiB pipe buffer.
    let reply: Vec<u8> = (0..256 * 1024).map(|index| (index % 251) as u8).collect();
    tokio::time::timeout(ACCEPT_WAIT, worker.write_all(&reply))
        .await
        .unwrap()
        .unwrap();
    drop(worker);
    let output = output
        .recv_timeout(EXIT_WAIT)
        .expect("the proxy closes stdout after its worker closes")
        .unwrap();
    assert!(
        output == reply,
        "received {} of {} reply bytes",
        output.len(),
        reply.len()
    );
}
