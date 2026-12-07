use super::*;

const BRIDGE_STDIN_SHUTDOWN_WAIT: std::time::Duration = std::time::Duration::from_secs(1);
const BRIDGE_GRACE_WAIT: std::time::Duration = std::time::Duration::from_secs(2);
const BRIDGE_CLEANUP_WAIT: std::time::Duration = std::time::Duration::from_secs(2);
const SUPERVISOR_EXIT_MARGIN: std::time::Duration = std::time::Duration::from_secs(1);
// The caller must outwait stdin shutdown, bridge grace, and tree cleanup.
pub(crate) const SUPERVISOR_SHUTDOWN_WAIT: std::time::Duration = std::time::Duration::from_secs(
    BRIDGE_STDIN_SHUTDOWN_WAIT.as_secs()
        + BRIDGE_GRACE_WAIT.as_secs()
        + BRIDGE_CLEANUP_WAIT.as_secs()
        + SUPERVISOR_EXIT_MARGIN.as_secs(),
);
const _: () = assert!(
    BRIDGE_STDIN_SHUTDOWN_WAIT.as_secs()
        + BRIDGE_GRACE_WAIT.as_secs()
        + BRIDGE_CLEANUP_WAIT.as_secs()
        < SUPERVISOR_SHUTDOWN_WAIT.as_secs()
);

pub(crate) const PROXY_INITIAL_INPUT_TIMEOUT: std::time::Duration =
    std::time::Duration::from_secs(30);

pub(crate) async fn stop_peer_and_return(
    peer: &mut mj_core::runtime::JoinHandle<Result<()>>,
    shutdown: &tokio_util::sync::CancellationToken,
    error: anyhow::Error,
    context: &'static str,
) -> Result<()> {
    shutdown.cancel();
    // The peer owns a supervisor process, which in turn owns the harness
    // group. Aborting the peer would kill that owner before it can clean up.
    let error = match peer.await {
        Ok(Ok(())) => error,
        Ok(Err(cleanup)) => error.context(format!("ACP cleanup also failed: {cleanup:#}")),
        Err(cleanup) => error.context(format!("ACP cleanup task failed: {cleanup}")),
    };
    Err(error.context(context))
}

pub(crate) async fn stop_failed_coordinator<T: 'static>(
    peer: &mut mj_core::runtime::JoinHandle<Result<T>>,
) {
    peer.abort();
    match peer.await {
        Ok(Ok(_)) => {}
        Err(error) if error.is_cancelled() => {}
        Ok(Err(error)) => tracing::warn!(%error, "relay coordinator failed during shutdown"),
        Err(error) => tracing::warn!(%error, "relay coordinator task failed during shutdown"),
    }
}

pub(crate) async fn await_coordinator_after_acp(
    peer: &mut mj_core::runtime::JoinHandle<
        Result<Option<mj_core::worker_suspend::SuspendRequest>>,
    >,
    acp_exited: &CancellationToken,
) -> Result<Option<mj_core::worker_suspend::SuspendRequest>> {
    acp_exited.cancel();
    peer.await.context("relay event task stopped")?
}

pub(crate) async fn read_bounded_line(
    reader: &mut (impl AsyncBufRead + Unpin),
    maximum_bytes: usize,
) -> Result<Option<String>> {
    use mj_core::bounded_frame::{BoundedFrame, BoundedFrameError};
    let line = match mj_core::bounded_frame::read_bounded_frame(reader, maximum_bytes).await {
        Ok(BoundedFrame::Line(line) | BoundedFrame::Truncated(line)) => line,
        Ok(BoundedFrame::End) => return Ok(None),
        Err(BoundedFrameError::TooLarge) => bail!("relay request frame is too large"),
        Err(BoundedFrameError::Io(error)) => {
            return Err(anyhow::Error::new(error).context("read relay request"));
        }
    };
    String::from_utf8(line)
        .context("relay request is not UTF-8")
        .map(Some)
}

/// A durable write can only fail permanently because the worker root is
/// gone: session teardown removed it under this daemon. Nothing served
/// afterwards could ever be persisted, so the daemon has to stop.
pub(crate) fn worker_root_was_removed(body: &RelayResponseBody, root: &std::path::Path) -> bool {
    matches!(
        body,
        RelayResponseBody::Error {
            error: RelayProtocolError {
                code: RelayErrorCode::Internal,
                ..
            }
        }
    ) && !root.is_dir()
}

pub(crate) async fn forward_proxy_streams(
    mut client_read: impl tokio::io::AsyncRead + Unpin,
    mut client_write: impl tokio::io::AsyncWrite + Unpin,
    mut relay_read: impl tokio::io::AsyncRead + Unpin,
    mut relay_write: impl tokio::io::AsyncWrite + Unpin,
) -> Result<()> {
    use tokio::io::{AsyncReadExt, AsyncWriteExt};

    // The proxy must die with its client. Joining both copy directions
    // left the process alive forever after stdin EOF (a killed `podman
    // exec` client), leaking one thread-heavy process per poll inside the
    // container. Exit as soon as either side closes. An idle connection
    // is intentional: it may own a checkpoint barrier while the
    // controller transfers a large archive. Before the first request,
    // however, a bounded deadline prevents a detached Podman conmon from
    // holding the target-side proxy forever after the controller kills a
    // launcher whose handshake timed out.
    let mut client_buf = [0_u8; 64 * 1024];
    let mut relay_buf = [0_u8; 64 * 1024];
    let first_count = match tokio::time::timeout(
        PROXY_INITIAL_INPUT_TIMEOUT,
        client_read.read(&mut client_buf),
    )
    .await
    {
        Ok(read) => read.context("read initial proxy stdin")?,
        Err(_) => {
            tracing::debug!(
                operation = "proxy_initial_input",
                "relay proxy client sent no initial frame before the idle deadline"
            );
            return Ok(());
        }
    };
    if first_count == 0 {
        if let Err(error) = relay_write.shutdown().await {
            tracing::debug!(
                operation = "proxy_shutdown",
                %error,
                "could not close relay socket after proxy client EOF"
            );
        }
        return Ok(());
    }
    relay_write
        .write_all(&client_buf[..first_count])
        .await
        .context("forward initial request to worker")?;

    loop {
        tokio::select! {
            read = client_read.read(&mut client_buf) => {
                let count = read.context("read proxy stdin")?;
                if count == 0 {
                    // Client is gone; flush any final in-flight response
                    // briefly, then exit.
                    if let Err(error) = relay_write.shutdown().await {
                        tracing::debug!(
                            operation = "proxy_shutdown",
                            %error,
                            "could not close relay socket after proxy client EOF"
                        );
                    }
                    if let Err(error) = tokio::time::timeout(
                        std::time::Duration::from_millis(500),
                        tokio::io::copy(&mut relay_read, &mut client_write),
                    )
                    .await
                    {
                        tracing::debug!(
                            operation = "proxy_final_response",
                            %error,
                            "could not forward the final relay response before proxy shutdown"
                        );
                    }
                    return Ok(());
                }
                relay_write
                    .write_all(&client_buf[..count])
                    .await
                    .context("forward request to worker")?;
            }
            read = relay_read.read(&mut relay_buf) => {
                let count = read.context("read worker socket")?;
                if count == 0 {
                    return Ok(());
                }
                client_write
                    .write_all(&relay_buf[..count])
                    .await
                    .context("forward response to client")?;
                client_write.flush().await.context("flush proxy stdout")?;
            }
        }
    }
}

pub async fn proxy(root: PathBuf) -> Result<()> {
    let socket = root.join("control.sock");
    let stream = mj_core::local_sockets::connect_local_stream(&socket)
        .await
        .with_context(|| format!("connect worker socket {}", socket.display()))?;
    let (socket_read, socket_write) = stream.into_split();
    let outcome = forward_proxy_streams(
        tokio::io::stdin(),
        tokio::io::stdout(),
        socket_read,
        socket_write,
    )
    .await;

    // Leave now instead of returning into runtime shutdown. Tokio's global
    // stdin reader holds a blocking pool thread in a read that cannot be
    // cancelled, and a client that is waiting for a response keeps the
    // proxy's stdin open, so dropping the runtime would wait forever. A
    // proxy whose worker socket is gone has nothing left to carry: the
    // client must see this process exit and its stdout close, not a live
    // proxy with no worker behind it.
    let mut stdout = tokio::io::stdout();
    if let Err(error) = stdout.flush().await {
        tracing::debug!(
            operation = "proxy_flush",
            %error,
            "could not flush proxy stdout before exit"
        );
    }
    match outcome {
        Ok(()) => std::process::exit(0),
        Err(error) => {
            // The client reads this proxy's stderr into its own log.
            tracing::error!(
                operation = "proxy",
                error = format!("{error:#}"),
                "relay proxy stopped with an error"
            );
            std::process::exit(1);
        }
    }
}

/// Own the ACP bridge's process group.  The daemon communicates only with
/// this supervisor; if the daemon is killed, stdin reaches EOF and the
/// complete bridge process tree is terminated and reaped.
#[cfg(unix)]
pub async fn run_acp_supervisor(spec: AcpSupervisorSpec) -> Result<()> {
    use std::os::fd::{FromRawFd, OwnedFd};

    // This hidden subcommand exclusively owns its stdio pipes. Tokio's global
    // stdin reader uses a non-cancellable blocking read, which can keep the
    // supervisor process alive after its ACP child has already been reaped.
    // SAFETY: ownership of each process fd is transferred exactly once here.
    let stdin = unsafe { OwnedFd::from_raw_fd(libc::STDIN_FILENO) };
    // SAFETY: stdout is likewise owned exclusively by this subcommand.
    let stdout = unsafe { OwnedFd::from_raw_fd(libc::STDOUT_FILENO) };
    let stdin = tokio::net::unix::pipe::Receiver::from_owned_fd(stdin)
        .context("open ACP supervisor stdin pipe")?;
    let stdout = tokio::net::unix::pipe::Sender::from_owned_fd(stdout)
        .context("open ACP supervisor stdout pipe")?;
    run_acp_supervisor_with_streams(spec, stdin, stdout).await
}

#[cfg(windows)]
pub async fn run_acp_supervisor(spec: AcpSupervisorSpec) -> Result<()> {
    use std::io::{Read, Write};
    use std::os::windows::io::AsHandle;
    use tokio::io::AsyncReadExt as _;
    // A blocked writer must not hold Rust's global stdout lock during shutdown.
    let output = std::io::stdout();
    let output = output
        .as_handle()
        .try_clone_to_owned()
        .context("duplicate ACP supervisor stdout")?;
    let runtime = tokio::runtime::Handle::current();
    let (stdin, mut stdin_writer) = tokio::io::duplex(64 * 1024);
    let input_runtime = runtime.clone();
    std::thread::spawn(move || {
        let mut input = std::io::stdin().lock();
        let mut bytes = [0u8; 8192];
        loop {
            let count = match input.read(&mut bytes) {
                Ok(count) => count,
                Err(error) => {
                    tracing::warn!(%error, "read ACP supervisor stdin");
                    break;
                }
            };
            if count == 0
                || input_runtime
                    .block_on(stdin_writer.write_all(&bytes[..count]))
                    .is_err()
            {
                break;
            }
        }
    });
    let (mut stdout_reader, stdout) = tokio::io::duplex(64 * 1024);
    let (done_tx, done_rx) = tokio::sync::oneshot::channel();
    std::thread::spawn(move || {
        let result = (|| -> std::io::Result<()> {
            let mut output = std::fs::File::from(output);
            let mut bytes = [0u8; 8192];
            loop {
                let count = runtime.block_on(stdout_reader.read(&mut bytes))?;
                if count == 0 {
                    break;
                }
                output.write_all(&bytes[..count])?;
            }
            output.flush()
        })();
        if let Err(Err(error)) = done_tx.send(result) {
            tracing::debug!(%error, "write ACP supervisor stdout after retirement");
        }
    });
    let (result, flush_deadline) =
        run_acp_supervisor_with_streams_outcome(spec, stdin, stdout).await;
    let flush_result = if let Some(deadline) = flush_deadline {
        match tokio::time::timeout_at(deadline, done_rx).await {
            Ok(Ok(result)) => result.context("write ACP supervisor output"),
            Ok(Err(error)) => Err(error).context("ACP supervisor output thread stopped"),
            Err(_) => Err(anyhow::anyhow!("timed out flushing ACP supervisor output")),
        }
    } else {
        Ok(())
    };
    result.and(flush_result)
}

struct SupervisedBridgeTree {
    #[cfg(unix)]
    pid: i32,
    #[cfg(unix)]
    _group: mj_core::subprocess::ProcessGroupGuard,
    #[cfg(unix)]
    _harness_lease: Option<mj_core::file_lock::FileLock>,
    #[cfg(unix)]
    _node_lease: Option<mj_core::file_lock::FileLock>,
    #[cfg(windows)]
    job: mj_core::subprocess::OwnedJob,
}

impl SupervisedBridgeTree {
    async fn spawn(spec: &AcpSupervisorSpec) -> Result<(tokio::process::Child, Self)> {
        #[cfg(unix)]
        let harness_lease = spec
            .harness_lease
            .as_deref()
            .map(super::super::harness::acquire_supervisor_lease)
            .transpose()?;
        #[cfg(unix)]
        let node_lease = spec
            .node_lease
            .as_deref()
            .map(super::super::harness::acquire_supervisor_lease)
            .transpose()?;
        #[cfg(unix)]
        let inherited = mj_harness_install::login_environment::resolve()
            .await?
            .clone();
        #[cfg(windows)]
        let inherited = std::env::vars().collect();
        let mut environment =
            super::super::harness_launch::supervisor_environment(spec, &inherited);
        for name in ["GH_TOKEN", "GITHUB_TOKEN"] {
            super::super::harness_launch::remove_env_key(&mut environment, name);
        }
        let mut command = tokio::process::Command::new(&spec.command);
        command
            .args(&spec.args)
            .env_clear()
            .envs(&environment)
            .current_dir(&spec.cwd)
            .stdin(std::process::Stdio::piped())
            .stdout(std::process::Stdio::piped())
            .stderr(std::process::Stdio::inherit())
            .kill_on_drop(true);
        #[cfg(unix)]
        let (child, tree) = {
            command.process_group(0);
            let child =
                mj_core::subprocess::spawn_async_child(&mut command).with_context(|| {
                    format!("launch supervised ACP bridge {}", spec.command.display())
                })?;
            let group = mj_core::subprocess::ProcessGroupGuard::new(child.id());
            let pid = child
                .id()
                .context("supervised ACP bridge has no process ID")? as i32;
            (
                child,
                Self {
                    pid,
                    _group: group,
                    _harness_lease: harness_lease,
                    _node_lease: node_lease,
                },
            )
        };
        #[cfg(windows)]
        let (child, tree) = {
            let (child, job) = mj_core::subprocess::spawn_async_child_in_job(&mut command)
                .with_context(|| {
                    format!("launch supervised ACP bridge {}", spec.command.display())
                })?;
            (child, Self { job })
        };
        Ok((child, tree))
    }
    fn request_graceful_stop(&self) {
        #[cfg(unix)]
        terminate_process_group(self.pid, libc::SIGTERM);
    }
    fn force_terminate(&self) {
        #[cfg(unix)]
        terminate_process_group(self.pid, libc::SIGKILL);
    }
    async fn finish_cleanup(self) -> Result<()> {
        #[cfg(unix)]
        {
            self.force_terminate();
            wait_for_bridge_group_exit(self.pid).await
        }
        #[cfg(windows)]
        {
            mj_core::runtime::spawn_blocking(move || {
                self.job.terminate_and_wait(1, BRIDGE_CLEANUP_WAIT)
            })
            .await
            .context("join ACP job cleanup")?
        }
    }
}

#[cfg(any(unix, test))]
pub(crate) async fn run_acp_supervisor_with_streams<R, W>(
    spec: AcpSupervisorSpec,
    parent_stdin: R,
    parent_stdout: W,
) -> Result<()>
where
    R: tokio::io::AsyncRead + Unpin,
    W: tokio::io::AsyncWrite + Unpin,
{
    run_acp_supervisor_with_streams_outcome(spec, parent_stdin, parent_stdout)
        .await
        .0
}

async fn run_acp_supervisor_with_streams_outcome<R, W>(
    spec: AcpSupervisorSpec,
    parent_stdin: R,
    parent_stdout: W,
) -> (Result<()>, Option<tokio::time::Instant>)
where
    R: tokio::io::AsyncRead + Unpin,
    W: tokio::io::AsyncWrite + Unpin,
{
    run_acp_supervisor_with_streams_inner(spec, parent_stdin, parent_stdout)
        .await
        .unwrap_or_else(|error| (Err(error), None))
}

async fn run_acp_supervisor_with_streams_inner<R, W>(
    spec: AcpSupervisorSpec,
    mut parent_stdin: R,
    mut parent_stdout: W,
) -> Result<(Result<()>, Option<tokio::time::Instant>)>
where
    R: tokio::io::AsyncRead + Unpin,
    W: tokio::io::AsyncWrite + Unpin,
{
    use tokio::io::AsyncWriteExt;
    let (mut child, tree) = SupervisedBridgeTree::spawn(&spec).await?;
    let mut tree = Some(tree);
    let mut input = child.stdin.take().context("ACP bridge stdin unavailable")?;
    let mut output = child
        .stdout
        .take()
        .context("ACP bridge stdout unavailable")?;
    enum Completion {
        InputEnded,
        OutputEnded,
        ChildExited(std::process::ExitStatus),
    }
    let (bridge_ended, status, mut forwarding_error, mut drain_timeout_error, deadline) = {
        // Preserve the copy future, including any bytes already buffered inside it.
        let output_copy = tokio::io::copy(&mut output, &mut parent_stdout);
        tokio::pin!(output_copy);
        let (completion, mut error) = tokio::select! {
            result = tokio::io::copy(&mut parent_stdin, &mut input) => (
                Completion::InputEnded,
                result.err().map(|e| anyhow::Error::new(e).context("forward ACP supervisor input")),
            ),
            result = &mut output_copy => (
                Completion::OutputEnded,
                result.err().map(|e| anyhow::Error::new(e).context("forward ACP supervisor output")),
            ),
            result = child.wait() => match result {
                Ok(status) => (Completion::ChildExited(status), None),
                Err(e) => (
                    Completion::InputEnded,
                    Some(anyhow::Error::new(e).context("wait for supervised ACP bridge")),
                ),
            },
        };
        if !matches!(completion, Completion::ChildExited(_)) {
            match tokio::time::timeout(BRIDGE_STDIN_SHUTDOWN_WAIT, input.shutdown()).await {
                Ok(Ok(())) => {}
                Ok(Err(e)) => tracing::debug!(%e, "could not close ACP bridge stdin"),
                Err(_) => tracing::warn!("timed out closing ACP bridge stdin before termination"),
            }
        }
        drop(input);
        if let Some(tree) = &tree {
            tree.request_graceful_stop();
        }
        let mut deadline = tokio::time::Instant::now() + BRIDGE_GRACE_WAIT;
        let mut drain_timeout_error = None;
        let (bridge_ended, status) = match completion {
            Completion::ChildExited(status) => {
                if let Some(tree) = tree.take() {
                    tree.finish_cleanup().await?;
                }
                deadline = tokio::time::Instant::now() + BRIDGE_GRACE_WAIT;
                match tokio::time::timeout_at(deadline, &mut output_copy).await {
                    Ok(Ok(_)) => {}
                    Ok(Err(e)) => {
                        error.get_or_insert_with(|| {
                            anyhow::Error::new(e).context("forward ACP supervisor output")
                        });
                    }
                    Err(_) => {
                        drain_timeout_error = Some(anyhow::anyhow!(
                            "timed out draining ACP supervisor output after bridge exit"
                        ));
                    }
                }
                (true, Some(status))
            }
            Completion::InputEnded | Completion::OutputEnded => {
                // On InputEnded (e.g. planned reload), the caller may already have closed stdout;
                // stop forwarding late output and only wait for the bridge tree to retire.
                let bridge_ended = matches!(completion, Completion::OutputEnded);
                match tokio::time::timeout_at(deadline, child.wait()).await {
                    Ok(Ok(status)) => (bridge_ended, Some(status)),
                    Ok(Err(e)) => {
                        error.get_or_insert_with(|| {
                            anyhow::Error::new(e).context("wait for supervised ACP bridge")
                        });
                        (bridge_ended, None)
                    }
                    Err(_) => (bridge_ended, None),
                }
            }
        };
        (bridge_ended, status, error, drain_timeout_error, deadline)
    };
    if bridge_ended && forwarding_error.is_none() {
        match tokio::time::timeout_at(deadline, parent_stdout.flush()).await {
            Ok(Ok(())) => {}
            Ok(Err(e)) => {
                forwarding_error.get_or_insert_with(|| {
                    anyhow::Error::new(e).context("flush ACP supervisor output")
                });
            }
            Err(_) => {
                drain_timeout_error.get_or_insert_with(|| {
                    anyhow::anyhow!("timed out flushing ACP supervisor output")
                });
            }
        }
    }
    if status.is_none() {
        if let Some(tree) = &tree {
            tree.force_terminate();
        }
        #[cfg(unix)]
        if let Err(e) = child.wait().await {
            forwarding_error
                .get_or_insert_with(|| anyhow::Error::new(e).context("reap supervised ACP bridge"));
        }
    }
    if let Some(tree) = tree.take() {
        tree.finish_cleanup().await?;
    }
    let flush_deadline = (bridge_ended && drain_timeout_error.is_none()).then_some(deadline);
    let result = if let Some(error) = forwarding_error {
        Err(error)
    } else if bridge_ended
        && let Some(status) = status
        && !status.success()
    {
        Err(anyhow::anyhow!(
            "supervised ACP bridge exited with {status}"
        ))
    } else if bridge_ended && status.is_none() {
        Err(anyhow::anyhow!(
            "supervised ACP bridge did not exit after closing stdout"
        ))
    } else if let Some(error) = drain_timeout_error {
        Err(error)
    } else {
        Ok(())
    };
    Ok((result, flush_deadline))
}

// SIGKILL delivery is asynchronous. Only a vanished group acknowledges that
// the retired bridge can no longer write into its staged home.
#[cfg(unix)]
async fn wait_for_bridge_group_exit(pid: i32) -> Result<()> {
    // The leader already had its grace period; this wait covers remaining KILLs.
    let deadline = tokio::time::Instant::now() + BRIDGE_CLEANUP_WAIT;
    loop {
        loop {
            // SAFETY: the negative pid selects only the bridge group we own.
            // Its leader was already awaited; only adopted descendants remain.
            // Never reap unrelated children or steal another Tokio wait owner.
            let reaped = unsafe { libc::waitpid(-pid, std::ptr::null_mut(), libc::WNOHANG) };
            if reaped > 0 {
                continue;
            }
            if reaped < 0 {
                let error = std::io::Error::last_os_error();
                if !matches!(error.raw_os_error(), Some(libc::ECHILD | libc::EINTR)) {
                    return Err(error).context("reap retired ACP bridge descendants");
                }
            }
            break;
        }
        // SAFETY: signal zero probes existence without changing the owned group.
        if unsafe { libc::kill(-pid, 0) } < 0 {
            let error = std::io::Error::last_os_error();
            if error.raw_os_error() == Some(libc::ESRCH) {
                return Ok(());
            }
            if !matches!(error.raw_os_error(), Some(libc::EPERM | libc::EINTR)) {
                return Err(error).context("probe retired ACP bridge process group");
            }
        }
        if tokio::time::Instant::now() >= deadline {
            bail!("ACP bridge process group {pid} did not terminate");
        }
        tokio::time::sleep(std::time::Duration::from_millis(10)).await;
    }
}

/// Make this process lead its own session, so session teardown can stop
/// the whole worker tree with a single process-group signal. Failing means
/// the process already leads its group, which is the state we wanted.
///
/// Only the real daemon entry point may call this: it detaches the caller
/// from its controlling terminal.
pub fn lead_process_group() {
    #[cfg(unix)]
    // SAFETY: setsid takes no arguments and changes only this process's
    // own session and process-group membership.
    unsafe {
        libc::setsid();
    }
}

#[cfg(all(test, windows))]
mod windows_tests {
    use super::*;
    struct BlockedOutput;
    impl tokio::io::AsyncWrite for BlockedOutput {
        fn poll_write(
            self: std::pin::Pin<&mut Self>,
            _: &mut std::task::Context<'_>,
            _: &[u8],
        ) -> std::task::Poll<std::io::Result<usize>> {
            std::task::Poll::Pending
        }
        fn poll_flush(
            self: std::pin::Pin<&mut Self>,
            _: &mut std::task::Context<'_>,
        ) -> std::task::Poll<std::io::Result<()>> {
            std::task::Poll::Pending
        }
        fn poll_shutdown(
            self: std::pin::Pin<&mut Self>,
            _: &mut std::task::Context<'_>,
        ) -> std::task::Poll<std::io::Result<()>> {
            std::task::Poll::Ready(Ok(()))
        }
    }
    #[tokio::test]
    async fn acp_supervisor_reports_timeout_for_blocked_output_after_bridge_exit() {
        let root = tempfile::tempdir().unwrap();
        let spec = AcpSupervisorSpec {
            command: "powershell.exe".into(),
            args: vec![
                "-NoProfile".into(),
                "-NonInteractive".into(),
                "-Command".into(),
                "[Console]::Out.Write('marker'); [Console]::Out.Flush(); exit 0".into(),
            ],
            environment: Default::default(),
            excluded_environment: vec![],
            cwd: root.path().to_owned(),
            harness_lease: None,
            node_lease: None,
        };
        let (input, _held_input) = tokio::io::duplex(64);
        let error = tokio::time::timeout(
            std::time::Duration::from_secs(20),
            run_acp_supervisor_with_streams(spec, input, BlockedOutput),
        )
        .await
        .unwrap()
        .unwrap_err();
        assert!(format!("{error:#}").contains("timed out draining ACP supervisor output"));
    }
}
