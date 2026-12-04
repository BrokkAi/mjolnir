//! Harness-hook client for draining the worker-owned session mailbox.

#[cfg(unix)]
use anyhow::Context;
use anyhow::{Result, bail};
use serde_json::json;
use std::io::{Read, Write};
use std::path::Path;
use std::time::{Duration, Instant};

/// Let a harness retain leased input before acknowledging it. Reuse the same
/// framed IPC, request deadline, and long Unix socket path handling as hooks.
pub fn request(socket: &Path) -> Result<()> {
    let request: mj_core::relay::RelayRequest = serde_json::from_reader(std::io::stdin().lock())?;
    anyhow::ensure!(
        matches!(
            request,
            mj_core::relay::RelayRequest::DrainMailbox { .. }
                | mj_core::relay::RelayRequest::AckMailbox { .. }
        ),
        "expected a mailbox drain or acknowledgement"
    );
    write_output(
        &mut std::io::stdout().lock(),
        &serde_json::to_value(send_request(
            socket,
            request,
            Instant::now() + hook_timeout(),
            &mut None,
            &mut None,
        )?)?,
    )
}

/// Output format expected by the calling harness's hook contract.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Default)]
pub enum HookOutputFormat {
    #[default]
    Standard,
    Antigravity,
}

/// Consume one harness hook request, write its response, then acknowledge the
/// relay lease. Relay unavailability is deliberately fail-open: an unacked
/// lease returns to the mailbox after its timeout or a worker restart.
pub fn run(socket: &Path, hook_event: &str) -> Result<()> {
    run_with_format(socket, hook_event, HookOutputFormat::Standard)
}

/// Consume one harness hook request using the specified hook output format.
pub fn run_with_format(socket: &Path, hook_event: &str, format: HookOutputFormat) -> Result<()> {
    run_hook(
        socket,
        hook_event,
        format,
        std::io::stdin().lock(),
        &mut std::io::stdout().lock(),
    )
}

fn hook_timeout() -> Duration {
    Duration::from_secs(mj_core::mailbox::MAILBOX_HOOK_REQUEST_TIMEOUT_SECS)
}

#[derive(serde::Serialize)]
struct HookTiming<'a> {
    ts_ms: i64,
    hook_event: &'a str,
    format: &'static str,
    outcome: &'static str,
    delivered_count: usize,
    leased: bool,
    stdin_eof_us: Option<u128>,
    drain_connect_us: Option<u128>,
    drain_rpc_us: Option<u128>,
    stdout_flush_us: Option<u128>,
    ack_connect_us: Option<u128>,
    ack_rpc_us: Option<u128>,
    total_us: u128,
    #[serde(skip)]
    start: Instant,
    #[serde(skip)]
    socket: &'a Path,
}

impl Drop for HookTiming<'_> {
    fn drop(&mut self) {
        self.total_us = self.start.elapsed().as_micros();
        let Some(root) = self.socket.parent().filter(|path| path.is_dir()) else {
            return;
        };
        let path = root.join("mailbox-hook-timing.jsonl");
        if path.metadata().is_ok_and(|m| m.len() > 1024 * 1024) {
            let _ = std::fs::rename(&path, root.join("mailbox-hook-timing.jsonl.1"));
        }
        let mut options = std::fs::OpenOptions::new();
        options.create(true).append(true);
        #[cfg(unix)]
        {
            use std::os::unix::fs::OpenOptionsExt;
            options.mode(0o600);
        }
        if let (Ok(mut file), Ok(mut line)) = (options.open(path), serde_json::to_vec(self)) {
            line.push(b'\n');
            let _ = file.write_all(&line);
        }
    }
}

#[cfg(unix)]
fn remaining(deadline: Instant) -> Result<Duration> {
    let remaining = deadline.saturating_duration_since(Instant::now());
    anyhow::ensure!(!remaining.is_zero(), "mailbox hook deadline timed out");
    Ok(remaining)
}

fn timed_empty(stdout: &mut impl Write, message: &str, timing: &mut HookTiming<'_>) -> Result<()> {
    let start = Instant::now();
    let result = write_empty_with_diagnostic(stdout, message);
    timing.stdout_flush_us = Some(start.elapsed().as_micros());
    result
}

fn run_hook(
    socket: &Path,
    hook_event: &str,
    format: HookOutputFormat,
    stdin: impl Read,
    stdout: &mut impl Write,
) -> Result<()> {
    run_hook_with_timeout(socket, hook_event, format, stdin, stdout, hook_timeout())
}

fn run_hook_with_timeout(
    socket: &Path,
    hook_event: &str,
    format: HookOutputFormat,
    mut stdin: impl Read,
    stdout: &mut impl Write,
    timeout: Duration,
) -> Result<()> {
    let start = Instant::now();
    let mut timing = HookTiming {
        ts_ms: mj_core::clock::epoch_millis(),
        hook_event,
        format: match format {
            HookOutputFormat::Standard => "standard",
            HookOutputFormat::Antigravity => "antigravity",
        },
        outcome: "error",
        delivered_count: 0,
        leased: false,
        stdin_eof_us: None,
        drain_connect_us: None,
        drain_rpc_us: None,
        stdout_flush_us: None,
        ack_connect_us: None,
        ack_rpc_us: None,
        total_us: 0,
        start,
        socket,
    };
    let hook_input = match serde_json::from_reader::<_, HookInput>(&mut stdin) {
        Ok(input) => input,
        Err(error) if error.is_io() => {
            return timed_empty(
                stdout,
                &format!("could not consume hook input: {error}"),
                &mut timing,
            );
        }
        Err(_) => HookInput::default(),
    };
    if let Err(error) = std::io::copy(&mut stdin, &mut std::io::sink()) {
        return timed_empty(
            stdout,
            &format!("could not consume hook input: {error}"),
            &mut timing,
        );
    }
    timing.stdin_eof_us = Some(start.elapsed().as_micros());
    if is_subagent_hook_input(&hook_input) {
        timing.outcome = "skipped_subagent";
        let flush = Instant::now();
        let result = write_output(stdout, &json!({}));
        timing.stdout_flush_us = Some(flush.elapsed().as_micros());
        return result;
    }

    if format == HookOutputFormat::Antigravity && hook_event == "Stop" {
        return match send_request(
            socket,
            mj_core::relay::RelayRequest::AntigravityStop {
                conversation_id: hook_input.conversation_id,
                fully_idle: hook_input.fully_idle,
                termination_reason: hook_input.termination_reason,
            },
            Instant::now() + timeout,
            &mut timing.drain_connect_us,
            &mut timing.drain_rpc_us,
        ) {
            Ok(mj_core::relay::RelayResponsePayload::AntigravityStopObserved) => {
                timing.outcome = "stop_observed";
                let flush = Instant::now();
                let result = write_output(stdout, &json!({}));
                timing.stdout_flush_us = Some(flush.elapsed().as_micros());
                result
            }
            Ok(other) => timed_empty(
                stdout,
                &format!("worker refused Stop: {other:?}"),
                &mut timing,
            ),
            Err(error) => {
                timing.outcome = if is_timeout(&error) {
                    "timeout"
                } else {
                    "error"
                };
                timed_empty(
                    stdout,
                    &format!("could not observe Stop: {error:#}"),
                    &mut timing,
                )
            }
        };
    }

    let (conversation_id, initial_num_steps) = match format {
        HookOutputFormat::Standard => (None, None),
        HookOutputFormat::Antigravity => (
            hook_input.conversation_id.as_deref(),
            hook_input.initial_num_steps,
        ),
    };

    match drain(
        socket,
        hook_event,
        conversation_id,
        initial_num_steps,
        Instant::now() + timeout,
        &mut timing.drain_connect_us,
        &mut timing.drain_rpc_us,
    ) {
        Ok((Some(text), count, Some(lease_id))) if count > 0 => {
            let output = match format {
                HookOutputFormat::Standard => json!({
                    "hookSpecificOutput": {
                        "hookEventName": hook_event,
                        "additionalContext": text,
                    }
                }),
                HookOutputFormat::Antigravity => json!({
                    "injectSteps": [
                        {
                            "systemMessage": {
                                "systemMessage": text,
                            }
                        }
                    ]
                }),
            };
            timing.delivered_count = count;
            timing.leased = true;
            timing.outcome = "delivered";
            let flush = Instant::now();
            let result = write_output(stdout, &output);
            timing.stdout_flush_us = Some(flush.elapsed().as_micros());
            result?;
            if let Err(error) = acknowledge(
                socket,
                &lease_id,
                Instant::now() + timeout,
                &mut timing.ack_connect_us,
                &mut timing.ack_rpc_us,
            ) {
                timing.outcome = if is_timeout(&error) {
                    "ack_timeout"
                } else {
                    "ack_error"
                };
                mj_core::diagnostic_stderr!(
                    "Mjolnir mailbox hook: could not acknowledge delivered events: {error:#}"
                );
            }
            Ok(())
        }
        Ok((None, 0, None)) => {
            timing.outcome = "empty";
            let flush = Instant::now();
            let result = write_output(stdout, &json!({}));
            timing.stdout_flush_us = Some(flush.elapsed().as_micros());
            result
        }
        Ok(_) => timed_empty(
            stdout,
            "worker returned an incomplete mailbox lease",
            &mut timing,
        ),
        Err(error) => {
            timing.outcome = if is_timeout(&error) {
                "timeout"
            } else {
                "error"
            };
            let flush = Instant::now();
            let result =
                write_empty_with_diagnostic(stdout, &format!("could not drain mailbox: {error:#}"));
            timing.stdout_flush_us = Some(flush.elapsed().as_micros());
            result
        }
    }
}

#[derive(Default, serde::Deserialize)]
struct HookInput {
    #[serde(default)]
    agent_id: Option<String>,
    #[serde(default, rename = "conversationId")]
    conversation_id: Option<String>,
    #[serde(default, rename = "initialNumSteps")]
    initial_num_steps: Option<i64>,
    #[serde(default, rename = "fullyIdle")]
    fully_idle: Option<bool>,
    #[serde(default, rename = "terminationReason")]
    termination_reason: Option<String>,
}

fn is_subagent_hook_input(input: &HookInput) -> bool {
    input
        .agent_id
        .as_deref()
        .is_some_and(|agent_id| !agent_id.is_empty())
}

fn drain(
    socket: &Path,
    hook_event: &str,
    conversation_id: Option<&str>,
    initial_num_steps: Option<i64>,
    deadline: Instant,
    connect_us: &mut Option<u128>,
    rpc_us: &mut Option<u128>,
) -> Result<(Option<String>, usize, Option<String>)> {
    anyhow::ensure!(
        matches!(hook_event, "PostToolUse" | "PostToolBatch"),
        "unsupported mailbox hook event"
    );
    match send_request(
        socket,
        mj_core::relay::RelayRequest::DrainMailbox {
            hook_event: hook_event.to_owned(),
            conversation_id: conversation_id.map(str::to_owned),
            initial_num_steps,
        },
        deadline,
        connect_us,
        rpc_us,
    )? {
        mj_core::relay::RelayResponsePayload::MailboxDrained {
            lease_id,
            text,
            count,
            ..
        } => Ok((text, count, lease_id)),
        other => bail!("worker refused mailbox hook request: {other:?}"),
    }
}

fn acknowledge(
    socket: &Path,
    lease_id: &str,
    deadline: Instant,
    connect_us: &mut Option<u128>,
    rpc_us: &mut Option<u128>,
) -> Result<()> {
    match send_request(
        socket,
        mj_core::relay::RelayRequest::AckMailbox {
            lease_id: lease_id.to_owned(),
        },
        deadline,
        connect_us,
        rpc_us,
    )? {
        mj_core::relay::RelayResponsePayload::MailboxAcknowledged { acknowledged: true } => Ok(()),
        mj_core::relay::RelayResponsePayload::MailboxAcknowledged {
            acknowledged: false,
        } => bail!("worker no longer holds the mailbox lease; it may be delivered again"),
        other => bail!("worker refused mailbox acknowledgement: {other:?}"),
    }
}

fn is_timeout(error: &anyhow::Error) -> bool {
    error.chain().any(|e| {
        e.downcast_ref::<std::io::Error>().is_some_and(|e| {
            matches!(
                e.kind(),
                std::io::ErrorKind::TimedOut | std::io::ErrorKind::WouldBlock
            )
        })
    }) || error.to_string().contains("deadline timed out")
}

#[cfg(unix)]
struct DeadlineStream<'a> {
    stream: &'a mut std::os::unix::net::UnixStream,
    deadline: Instant,
}

#[cfg(unix)]
impl DeadlineStream<'_> {
    fn remaining(&self) -> std::io::Result<Duration> {
        remaining(self.deadline)
            .map_err(|error| std::io::Error::new(std::io::ErrorKind::TimedOut, error))
    }

    fn arm_read_timeout(&mut self) -> std::io::Result<()> {
        let timeout = self.remaining()?;
        match self.stream.set_read_timeout(Some(timeout)) {
            Ok(()) => Ok(()),
            // macOS XNU returns EINVAL from setsockopt(SO_RCVTIMEO) on a Unix
            // domain socket after the peer has closed, even while reply bytes
            // remain buffered. In that state read() returns buffered bytes or
            // EOF immediately, and the initial timeout was armed right after
            // connect() before the request was sent.
            Err(error) if error.kind() == std::io::ErrorKind::InvalidInput => Ok(()),
            Err(error) => Err(error),
        }
    }

    fn arm_write_timeout(&mut self) -> std::io::Result<()> {
        let timeout = self.remaining()?;
        match self.stream.set_write_timeout(Some(timeout)) {
            Ok(()) => Ok(()),
            Err(error) if error.kind() == std::io::ErrorKind::InvalidInput => Ok(()),
            Err(error) => Err(error),
        }
    }
}

#[cfg(unix)]
impl Read for DeadlineStream<'_> {
    fn read(&mut self, buf: &mut [u8]) -> std::io::Result<usize> {
        self.arm_read_timeout()?;
        self.stream.read(buf)
    }
}

#[cfg(unix)]
impl Write for DeadlineStream<'_> {
    fn write(&mut self, buf: &[u8]) -> std::io::Result<usize> {
        self.arm_write_timeout()?;
        self.stream.write(buf)
    }

    fn flush(&mut self) -> std::io::Result<()> {
        self.stream.flush()
    }
}

#[cfg(unix)]
fn send_request(
    socket: &Path,
    request: mj_core::relay::RelayRequest,
    deadline: Instant,
    connect_us: &mut Option<u128>,
    rpc_us: &mut Option<u128>,
) -> Result<mj_core::relay::RelayResponsePayload> {
    let request_id = mj_core::state::new_session_id()?;
    remaining(deadline)?;
    let connect = Instant::now();
    // The shared connect helper is blocking; its elapsed time is recorded here.
    let stream = mj_core::local_sockets::connect_unix_stream(socket)
        .with_context(|| format!("connect to worker control socket {}", socket.display()));
    *connect_us = Some(connect.elapsed().as_micros());
    let mut stream = stream?;
    let rpc = Instant::now();
    let result = (|| {
        let mut stream = DeadlineStream {
            stream: &mut stream,
            deadline,
        };
        stream.arm_write_timeout()?;
        stream.arm_read_timeout()?;
        let envelope = mj_core::relay::RelayRequestEnvelope {
            request_id: request_id.clone(),
            protocol_version: mj_core::relay::RELAY_PROTOCOL_VERSION,
            request,
        };
        let mut frame = serde_json::to_vec(&envelope)?;
        frame.push(b'\n');
        stream.write_all(&frame)?;

        let mut reader = std::io::BufReader::new(stream);
        let mut line = Vec::new();
        let (read, complete) = mj_core::relay::read_bounded_line(
            &mut reader,
            &mut line,
            mj_core::relay::MAX_FRAME_BYTES,
        )?;
        anyhow::ensure!(read > 0, "worker closed the mailbox hook connection");
        anyhow::ensure!(complete, "worker returned an incomplete mailbox hook frame");
        let response: mj_core::relay::RelayResponseEnvelope = serde_json::from_slice(&line)?;
        anyhow::ensure!(
            response.request_id == request_id,
            "mailbox hook reply identity mismatch"
        );
        match response.body {
            mj_core::relay::RelayResponseBody::Ok { payload } => Ok(payload),
            other => bail!("worker refused mailbox hook request: {other:?}"),
        }
    })();
    *rpc_us = Some(rpc.elapsed().as_micros());
    result
}

/// Workers run on Unix; the hook command compiles everywhere so the CLI stays
/// one shape, and says plainly where it cannot run.
#[cfg(not(unix))]
fn send_request(
    socket: &Path,
    _request: mj_core::relay::RelayRequest,
    _deadline: Instant,
    _connect_us: &mut Option<u128>,
    _rpc_us: &mut Option<u128>,
) -> Result<mj_core::relay::RelayResponsePayload> {
    anyhow::bail!(
        "the mailbox hook socket {} needs a Unix platform",
        socket.display()
    )
}

fn write_output(stdout: &mut impl Write, value: &serde_json::Value) -> Result<()> {
    let mut output = serde_json::to_vec(value)?;
    output.push(b'\n');
    stdout.write_all(&output)?;
    stdout.flush()?;
    Ok(())
}

fn write_empty_with_diagnostic(stdout: &mut impl Write, message: &str) -> Result<()> {
    mj_core::diagnostic_stderr!("Mjolnir mailbox hook: {message}");
    write_output(stdout, &json!({}))
}

#[cfg(all(test, unix))]
mod tests {
    use super::*;
    use mj_core::relay::{
        RelayRequest, RelayRequestEnvelope, RelayResponseBody, RelayResponseEnvelope,
        RelayResponsePayload,
    };
    use std::io::{BufRead, BufReader};
    use std::os::unix::net::UnixListener;

    #[test]
    fn mailbox_hook_timing_deadline_and_json_output() {
        let root = tempfile::tempdir().unwrap();
        let socket = root.path().join("control.sock");
        let listener = UnixListener::bind(&socket).unwrap();
        let server = std::thread::spawn(move || {
            let (mut stream, _) = listener.accept().unwrap();
            let mut line = String::new();
            BufReader::new(&stream).read_line(&mut line).unwrap();
            let envelope: RelayRequestEnvelope = serde_json::from_str(&line).unwrap();
            serde_json::to_writer(
                &mut stream,
                &RelayResponseEnvelope {
                    request_id: envelope.request_id,
                    protocol_version: envelope.protocol_version,
                    body: RelayResponseBody::Ok {
                        payload: RelayResponsePayload::MailboxDrained {
                            lease_id: None,
                            text: None,
                            count: 0,
                            contexts: Vec::new(),
                        },
                    },
                },
            )
            .unwrap();
            stream.write_all(b"\n").unwrap();
        });
        let mut output = Vec::new();
        run_hook(
            &socket,
            "PostToolBatch",
            HookOutputFormat::Standard,
            b"{}".as_slice(),
            &mut output,
        )
        .unwrap();
        server.join().unwrap();
        assert_eq!(
            serde_json::from_slice::<serde_json::Value>(&output).unwrap(),
            json!({})
        );
        let record: serde_json::Value = serde_json::from_slice(
            &std::fs::read(root.path().join("mailbox-hook-timing.jsonl")).unwrap(),
        )
        .unwrap();
        assert_eq!(record["outcome"], "empty");
        assert!(record["stdin_eof_us"].as_u64().unwrap() <= record["total_us"].as_u64().unwrap());
        assert!(record["drain_connect_us"].is_number());
        assert!(record["drain_rpc_us"].is_number());
        assert!(record["stdout_flush_us"].is_number());
        assert!(record["ack_connect_us"].is_null());
        assert!(remaining(Instant::now() - Duration::from_secs(1)).is_err());
        assert!(
            remaining(Instant::now() + Duration::from_secs(1)).unwrap() <= Duration::from_secs(1)
        );
    }

    #[test]
    fn mailbox_hook_timing_delivered_and_acknowledged() {
        let root = tempfile::tempdir().unwrap();
        let socket = root.path().join("control.sock");
        let listener = UnixListener::bind(&socket).unwrap();
        let server = std::thread::spawn(move || {
            for payload in [
                RelayResponsePayload::MailboxDrained {
                    lease_id: Some("lease".into()),
                    text: Some("message".into()),
                    count: 1,
                    contexts: Vec::new(),
                },
                RelayResponsePayload::MailboxAcknowledged { acknowledged: true },
            ] {
                let (mut stream, _) = listener.accept().unwrap();
                let mut line = String::new();
                BufReader::new(&stream).read_line(&mut line).unwrap();
                let request: RelayRequestEnvelope = serde_json::from_str(&line).unwrap();
                serde_json::to_writer(
                    &mut stream,
                    &RelayResponseEnvelope {
                        request_id: request.request_id,
                        protocol_version: request.protocol_version,
                        body: RelayResponseBody::Ok { payload },
                    },
                )
                .unwrap();
                stream.write_all(b"\n").unwrap();
            }
        });
        let mut output = Vec::new();
        run_hook(
            &socket,
            "PostToolBatch",
            HookOutputFormat::Standard,
            b"{}".as_slice(),
            &mut output,
        )
        .unwrap();
        server.join().unwrap();
        let json: serde_json::Value = serde_json::from_slice(&output).unwrap();
        assert_eq!(json["hookSpecificOutput"]["additionalContext"], "message");
        assert!(json.get("total_us").is_none());
        let record: serde_json::Value = serde_json::from_slice(
            &std::fs::read(root.path().join("mailbox-hook-timing.jsonl")).unwrap(),
        )
        .unwrap();
        assert_eq!(record["outcome"], "delivered");
        assert_eq!(record["delivered_count"], 1);
        assert_eq!(record["leased"], true);
        assert!(record["ack_connect_us"].is_number());
        assert!(record["ack_rpc_us"].is_number());
    }

    #[test]
    fn mailbox_hook_timing_timeout_fails_open() {
        let root = tempfile::tempdir().unwrap();
        let socket = root.path().join("control.sock");
        let listener = UnixListener::bind(&socket).unwrap();
        let server = std::thread::spawn(move || {
            let (mut stream, _) = listener.accept().unwrap();
            let mut line = String::new();
            BufReader::new(&stream).read_line(&mut line).unwrap();
            for _ in 0..10 {
                if stream.write_all(b" ").is_err() {
                    break;
                }
                std::thread::sleep(Duration::from_millis(8));
            }
        });
        let mut output = Vec::new();
        let timeout = Duration::from_millis(20);
        run_hook_with_timeout(
            &socket,
            "PostToolBatch",
            HookOutputFormat::Standard,
            b"{}".as_slice(),
            &mut output,
            timeout,
        )
        .unwrap();
        server.join().unwrap();
        assert_eq!(
            serde_json::from_slice::<serde_json::Value>(&output).unwrap(),
            json!({})
        );
        let record: serde_json::Value = serde_json::from_slice(
            &std::fs::read(root.path().join("mailbox-hook-timing.jsonl")).unwrap(),
        )
        .unwrap();
        assert_eq!(record["outcome"], "timeout");
        assert!(record["drain_connect_us"].is_number());
        assert!(record["drain_rpc_us"].is_number());
        assert!(record["total_us"].as_u64().unwrap() >= timeout.as_micros() as u64);
    }

    #[test]
    fn mailbox_hook_slow_input_and_output_do_not_consume_rpc_deadlines() {
        struct SlowInput {
            inner: std::io::Cursor<&'static [u8]>,
            delayed: bool,
        }
        impl Read for SlowInput {
            fn read(&mut self, buffer: &mut [u8]) -> std::io::Result<usize> {
                if !self.delayed {
                    self.delayed = true;
                    std::thread::sleep(Duration::from_millis(550));
                }
                self.inner.read(buffer)
            }
        }
        struct SlowOutput(Vec<u8>);
        impl Write for SlowOutput {
            fn write(&mut self, buf: &[u8]) -> std::io::Result<usize> {
                self.0.write(buf)
            }
            fn flush(&mut self) -> std::io::Result<()> {
                std::thread::sleep(Duration::from_millis(550));
                Ok(())
            }
        }
        let root = tempfile::tempdir().unwrap();
        let socket = root.path().join("control.sock");
        let listener = UnixListener::bind(&socket).unwrap();
        listener.set_nonblocking(true).unwrap();
        let server = std::thread::spawn(move || {
            let deadline = Instant::now() + Duration::from_secs(3);
            for payload in [
                RelayResponsePayload::MailboxDrained {
                    lease_id: Some("lease".into()),
                    text: Some("message".into()),
                    count: 1,
                    contexts: Vec::new(),
                },
                RelayResponsePayload::MailboxAcknowledged { acknowledged: true },
            ] {
                let mut stream = loop {
                    match listener.accept() {
                        Ok((stream, _)) => break stream,
                        Err(error)
                            if error.kind() == std::io::ErrorKind::WouldBlock
                                && Instant::now() < deadline =>
                        {
                            std::thread::sleep(Duration::from_millis(1))
                        }
                        Err(error) => panic!("waiting for hook request: {error}"),
                    }
                };
                stream.set_nonblocking(false).unwrap();
                stream
                    .set_read_timeout(Some(Duration::from_secs(1)))
                    .unwrap();
                let mut line = String::new();
                BufReader::new(&stream).read_line(&mut line).unwrap();
                let request: RelayRequestEnvelope = serde_json::from_str(&line).unwrap();
                if matches!(request.request, RelayRequest::DrainMailbox { .. }) {
                    std::thread::sleep(Duration::from_millis(20));
                }
                serde_json::to_writer(
                    &mut stream,
                    &RelayResponseEnvelope {
                        request_id: request.request_id,
                        protocol_version: request.protocol_version,
                        body: RelayResponseBody::Ok { payload },
                    },
                )
                .unwrap();
                stream.write_all(b"\n").unwrap();
            }
        });
        let mut output = SlowOutput(Vec::new());
        run_hook_with_timeout(
            &socket,
            "PostToolBatch",
            HookOutputFormat::Standard,
            SlowInput {
                inner: std::io::Cursor::new(b"{}"),
                delayed: false,
            },
            &mut output,
            Duration::from_millis(500),
        )
        .unwrap();
        server.join().unwrap();
        let output: serde_json::Value = serde_json::from_slice(&output.0).unwrap();
        assert_eq!(output["hookSpecificOutput"]["additionalContext"], "message");
        let record: serde_json::Value = serde_json::from_slice(
            &std::fs::read(root.path().join("mailbox-hook-timing.jsonl")).unwrap(),
        )
        .unwrap();
        assert_eq!(record["outcome"], "delivered");
        assert!(record["ack_rpc_us"].is_number());
    }

    // Hard-won: eab4bed08: macOS inherited nonblocking mode on the fake Stop socket.
    #[test]
    fn mailbox_hook_antigravity_stop_observes_main_conversation_and_stays_passive() {
        let root = tempfile::tempdir().unwrap();
        let socket = root.path().join("control.sock");
        let listener = UnixListener::bind(&socket).unwrap();
        listener.set_nonblocking(true).unwrap();
        let server = std::thread::spawn(move || {
            let deadline = std::time::Instant::now() + std::time::Duration::from_secs(5);
            let mut stream = loop {
                match listener.accept() {
                    Ok((stream, _)) => break stream,
                    Err(error) if error.kind() == std::io::ErrorKind::WouldBlock => {
                        assert!(
                            std::time::Instant::now() < deadline,
                            "no Stop request arrived"
                        );
                        std::thread::sleep(std::time::Duration::from_millis(5));
                    }
                    Err(error) => panic!("accept Stop request: {error}"),
                }
            };
            // macOS accepted sockets inherit the listener's nonblocking mode.
            stream.set_nonblocking(false).unwrap();
            stream
                .set_read_timeout(Some(std::time::Duration::from_secs(5)))
                .unwrap();
            let mut line = String::new();
            BufReader::new(&stream).read_line(&mut line).unwrap();
            let envelope: RelayRequestEnvelope = serde_json::from_str(&line).unwrap();
            assert!(matches!(
                envelope.request,
                RelayRequest::AntigravityStop {
                    conversation_id: Some(id),
                    fully_idle: Some(false),
                    termination_reason: Some(reason),
                } if id == "main" && reason == "USER_CANCELED"
            ));
            serde_json::to_writer(
                &mut stream,
                &RelayResponseEnvelope {
                    request_id: envelope.request_id,
                    protocol_version: envelope.protocol_version,
                    body: RelayResponseBody::Ok {
                        payload: RelayResponsePayload::AntigravityStopObserved,
                    },
                },
            )
            .unwrap();
            stream.write_all(b"\n").unwrap();
            listener
        });

        let mut output = Vec::new();
        run_hook(
            &socket,
            "Stop",
            HookOutputFormat::Antigravity,
            br#"{"conversationId":"main","fullyIdle":false,"terminationReason":"USER_CANCELED"}"#
                .as_slice(),
            &mut output,
        )
        .unwrap();
        assert_eq!(output, b"{}\n");

        let listener = server.join().unwrap();
        output.clear();
        run_hook(
            &socket,
            "Stop",
            HookOutputFormat::Antigravity,
            br#"{"conversationId":"main","fullyIdle":true,"agent_id":"subagent"}"#.as_slice(),
            &mut output,
        )
        .unwrap();
        assert_eq!(output, b"{}\n");
        assert_eq!(
            listener.accept().unwrap_err().kind(),
            std::io::ErrorKind::WouldBlock
        );

        drop(listener);
        output.clear();
        run_hook(
            &socket,
            "Stop",
            HookOutputFormat::Antigravity,
            br#"{"conversationId":"main","fullyIdle":false}"#.as_slice(),
            &mut output,
        )
        .unwrap();
        assert_eq!(output, b"{}\n");
    }
}
