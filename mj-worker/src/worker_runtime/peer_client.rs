//! Colocated worker-to-worker `SubmitPeerMailbox` client.
//!
//! A parent and its own borrowed children run under the same OS user, inside
//! the same host or container, with sibling worker roots under
//! `worker_root.parent()`. That makes the sibling's `control.sock` reachable
//! without the daemon, which is what lets a `send_message` arrive immediately
//! while the daemon is down. This module owns the strict identity checks that
//! make that safe and the protocol framing; the caller owns the durable queue
//! bookkeeping.

use anyhow::{Context, Result};
use mj_core::mailbox::{self, MailboxDeliveryMode, MailboxEvent, MailboxEventBody, Sender};
use mj_core::relay::{
    RELAY_COLOCATED_P2P_PROTOCOL, RELAY_PROTOCOL_VERSION, RelayRequest, RelayRequestEnvelope,
    RelayResponseBody, RelayResponseEnvelope, RelayResponsePayload, RelayVersionRange,
};
use mj_core::subagent::SubagentKind;
use mj_core::worker_launch::{WORKER_PEER_FILE, WorkerOwnership, WorkerPeerInfo};
use serde::de::DeserializeOwned;
use std::path::{Path, PathBuf};
use std::time::Duration;
use tokio::io::{AsyncBufReadExt, AsyncWriteExt, BufReader};

use super::subagents::SOCKET_IO_DEADLINE;

const CONTROL_SOCKET: &str = "control.sock";
const OWNERSHIP_FILE: &str = "ownership.json";

#[cfg(unix)]
async fn connect_peer_socket(socket: &Path) -> Result<mj_core::local_sockets::LocalStream> {
    if socket.as_os_str().as_encoded_bytes().len()
        <= mj_core::local_sockets::unix_socket_path_limit()
    {
        return Ok(tokio::net::UnixStream::connect(socket).await?.into());
    }

    let socket = socket.to_owned();
    let (temp_dir, short_socket) = mj_core::runtime::spawn_blocking(move || -> Result<_> {
        let parent = socket
            .parent()
            .context("peer socket path has no parent directory")?;
        let name = socket
            .file_name()
            .context("peer socket path has no file name")?;
        let parent = std::fs::canonicalize(parent)
            .with_context(|| format!("canonicalize peer socket parent {}", parent.display()))?;
        let temp_dir = tempfile::Builder::new()
            .prefix("mj-p-")
            .tempdir_in("/tmp")
            .context("create short peer socket directory")?;
        let alias_dir = temp_dir.path().join("d");
        std::os::unix::fs::symlink(&parent, &alias_dir).with_context(|| {
            format!(
                "symlink short peer socket directory {} to {}",
                alias_dir.display(),
                parent.display()
            )
        })?;
        Ok((temp_dir, alias_dir.join(name)))
    })
    .await
    .context("join peer socket alias setup")??;
    let stream = tokio::net::UnixStream::connect(&short_socket).await?;
    drop(temp_dir);
    Ok(stream.into())
}

#[cfg(windows)]
async fn connect_peer_socket(socket: &Path) -> Result<mj_core::local_sockets::LocalStream> {
    mj_core::local_sockets::connect_local_stream(socket).await
}

/// How long a sender waits for the target relay's answer after writing the
/// `SubmitPeerMailbox` frame.
///
/// This is an operational bound, not a correctness bound: the target syncs its
/// relay journal to disk under the relay mutex before it can reply, and that
/// `fsync` can be slow under disk or host load. Expiry therefore routes
/// strictly to [`PeerSubmitOutcome::LostAck`], which resubmits the exact same
/// idempotent `command_id` before ever withdrawing, so a wrong guess costs
/// only latency, never correctness or a duplicate delivery.
pub(crate) const PEER_SUBMIT_READ_TIMEOUT: Duration = Duration::from_secs(15);

/// The outcome of one `SubmitPeerMailbox` attempt.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub(crate) enum PeerSubmitOutcome {
    /// The target relay accepted the event (possibly returning the ordinal of
    /// an earlier identical submission).
    Accepted {
        /// The target relay's acceptance ordinal for the event.
        ordinal: u64,
        mailbox_delivery: Option<MailboxDeliveryMode>,
    },
    /// This attempt did not reach the relay or was explicitly refused.
    ///
    /// `target_refused` is true only for an explicit `RelayProtocolError`
    /// answer to the `SubmitPeerMailbox` frame. A refusal says nothing about
    /// an earlier attempt whose acknowledgement was lost.
    ExplicitFallback { target_refused: bool },
    /// The `SubmitPeerMailbox` frame was written, but no valid reply arrived
    /// (read timeout, EOF, connection reset, or an unreadable reply). The
    /// target may have accepted the event; only an idempotent resubmit can
    /// decide.
    LostAck,
}

/// A worker's own immutable peer identity and instance scope.
#[derive(Clone, Debug)]
pub(crate) struct LocalPeer {
    root: PathBuf,
    peer: WorkerPeerInfo,
    instance_id: String,
}

/// A sibling worker that this worker may reach directly.
#[derive(Clone, Debug)]
pub(crate) struct PeerTarget {
    pub(crate) root: PathBuf,
    pub(crate) peer: WorkerPeerInfo,
    /// True for this worker's own borrowed child; false for this worker's
    /// parent.
    pub(crate) own_child: bool,
}

/// The durable event and deterministic identity of one accelerated send.
#[derive(Clone, Debug)]
pub(crate) struct PreparedPeerSend {
    pub(crate) target: PeerTarget,
    pub(crate) event_key: String,
    pub(crate) event: MailboxEvent,
}

impl LocalPeer {
    /// This worker's immutable launch identity.
    pub(crate) fn info(&self) -> &WorkerPeerInfo {
        &self.peer
    }

    /// Resolve the parent worker this session may message directly.
    pub(crate) fn resolve_parent(&self) -> Option<PeerTarget> {
        let parent = self.peer.parent_session_id.as_deref()?;
        self.resolve_target(parent)
    }

    /// Resolve `target_id` to a colocated sibling this worker is allowed to
    /// reach directly.
    ///
    /// Only an exact 32-character hexadecimal ID is considered; a short
    /// prefix falls through to the daemon so it can apply its global
    /// ambiguity check. The sibling must belong to the same Mjolnir instance,
    /// and the relationship must be either this worker's own borrowed child
    /// or this worker's parent. Reviewers, oracles, and unrelated sessions
    /// fall through to the daemon.
    pub(crate) fn resolve_target(&self, target_id: &str) -> Option<PeerTarget> {
        let target_id = canonical_colocated_id(target_id)?;
        if target_id == self.peer.session_id {
            return None;
        }
        // The exact-32-hex guard above is also the path-safety guard: such an
        // ID cannot contain a separator or `..`, so the sibling root cannot
        // escape `worker_root.parent()`.
        let sibling_root = self.root.parent()?.join(&target_id);
        let peer: WorkerPeerInfo = read_optional_json(&sibling_root.join(WORKER_PEER_FILE))?;
        if peer.session_id != target_id {
            return None;
        }
        let ownership: WorkerOwnership = read_optional_json(&sibling_root.join(OWNERSHIP_FILE))?;
        if ownership.session_id != target_id {
            return None;
        }
        if ownership.instance_id.as_deref() != Some(self.instance_id.as_str()) {
            return None;
        }
        let own_child = peer.parent_session_id.as_deref() == Some(self.peer.session_id.as_str())
            && peer.subagent_kind == Some(SubagentKind::Worker)
            && !peer.oracle;
        // A reviewer or oracle session reports to its parent through the
        // daemon's review/oracle path, never through a parent mailbox.
        let own_parent = self.peer.parent_session_id.as_deref() == Some(peer.session_id.as_str())
            && self.peer.subagent_kind == Some(SubagentKind::Worker)
            && !self.peer.oracle;
        if !own_child && !own_parent {
            return None;
        }
        Some(PeerTarget {
            root: sibling_root,
            peer,
            own_child,
        })
    }

    /// Build the mailbox event a `send_message` to `target_id` carries.
    ///
    /// The event bodies match what the daemon's own handler writes, so the
    /// daemon's later catch-up deduplicates the same `command_id` on the
    /// target and no second turn starts.
    pub(crate) fn prepare_send_message(
        &self,
        target_id: &str,
        request_id: &str,
        text: &str,
        created_at_ms: i64,
    ) -> Option<PreparedPeerSend> {
        let target = self.resolve_target(target_id)?;
        let created_at_ms = created_at_ms.max(0) as u64;
        let (event_key, source, body) = if target.own_child {
            (
                mailbox::parent_message_event_key(request_id),
                "parent",
                MailboxEventBody::ParentMessage {
                    text: text.to_owned(),
                },
            )
        } else {
            let from = Sender::Session {
                id: self.peer.session_id.clone(),
                title: self
                    .peer
                    .task_name
                    .clone()
                    .unwrap_or_else(|| self.peer.session_id.clone()),
            };
            (
                mailbox::session_message_event_key(request_id),
                "session_message",
                MailboxEventBody::SessionMessage {
                    from,
                    text: text.to_owned(),
                },
            )
        };
        Some(PreparedPeerSend {
            target,
            event_key: event_key.clone(),
            event: MailboxEvent {
                key: event_key,
                source: source.to_owned(),
                wake: true,
                created_at_ms,
                body,
            },
        })
    }
}

/// Load `{worker_root}/peer.json` and `{worker_root}/ownership.json`.
///
/// Missing files, an unreadable file, or an older `ownership.json` without an
/// `instance_id` disable the local accelerator cleanly: every send then takes
/// the daemon path, exactly as before this feature existed.
pub(crate) fn load_local_peer(root: &Path) -> Option<LocalPeer> {
    let peer: WorkerPeerInfo = read_optional_json(&root.join(WORKER_PEER_FILE))?;
    let ownership: WorkerOwnership = read_optional_json(&root.join(OWNERSHIP_FILE))?;
    let instance_id = ownership.instance_id?;
    if ownership.session_id != peer.session_id {
        tracing::warn!(
            path = %root.display(),
            peer_session_id = %peer.session_id,
            ownership_session_id = %ownership.session_id,
            "ignoring mismatched worker peer identity; colocated P2P is disabled"
        );
        return None;
    }
    Some(LocalPeer {
        root: root.to_path_buf(),
        peer,
        instance_id,
    })
}

/// Submit `event` to `target`, committing its durable route first.
///
/// `before_submit` runs only after the target proved a compatible protocol
/// and before the first byte of the `SubmitPeerMailbox` frame is written. A
/// caller persists the mailbox-route commitment and delivery uncertainty
/// there, so a sender crash after the write cannot make the daemon choose a
/// legacy prompt route for the same request. A failure in the callback means
/// nothing was written and the caller must fall back.
pub(crate) async fn submit_peer_mailbox_with_commit(
    target: &PeerTarget,
    event: &MailboxEvent,
    after_event_keys: &[String],
    before_submit: impl FnOnce() -> Result<()>,
) -> Result<PeerSubmitOutcome> {
    let socket = target.root.join(CONTROL_SOCKET);
    let stream = match tokio::time::timeout(SOCKET_IO_DEADLINE, connect_peer_socket(&socket)).await
    {
        Ok(Ok(stream)) => stream,
        Ok(Err(error)) => {
            tracing::debug!(%error, socket = %socket.display(), "colocated peer is not reachable");
            return Ok(PeerSubmitOutcome::ExplicitFallback {
                target_refused: false,
            });
        }
        Err(_) => {
            tracing::debug!(socket = %socket.display(), "colocated peer connect timed out");
            return Ok(PeerSubmitOutcome::ExplicitFallback {
                target_refused: false,
            });
        }
    };
    let command_id = mailbox::mailbox_command_id(&event.key);
    let (read, mut write) = stream.into_split();
    let mut reader = BufReader::new(read);
    let hello = RelayRequestEnvelope {
        request_id: format!("{command_id}-hello"),
        protocol_version: RELAY_PROTOCOL_VERSION,
        request: RelayRequest::Hello {
            controller_version: env!("CARGO_PKG_VERSION").to_owned(),
            supported: RelayVersionRange {
                min: RELAY_COLOCATED_P2P_PROTOCOL,
                max: RELAY_PROTOCOL_VERSION,
            },
        },
    };
    // A stalled target must never hold the caller past the frame deadline.
    // Nothing of the submit frame has been written yet, so a failed hello is
    // a clean fallback.
    if !matches!(
        tokio::time::timeout(SOCKET_IO_DEADLINE, write_frame(&mut write, &hello)).await,
        Ok(Ok(()))
    ) {
        return Ok(PeerSubmitOutcome::ExplicitFallback {
            target_refused: false,
        });
    }
    // A hello is a cheap in-memory answer, so the ordinary frame deadline
    // covers it. Anything slower is treated as unreachable and safely falls
    // back to the daemon route.
    let hello_reply = match tokio::time::timeout(
        SOCKET_IO_DEADLINE,
        read_reply(&mut reader, &hello.request_id),
    )
    .await
    {
        Ok(Ok(reply)) => reply,
        _ => {
            return Ok(PeerSubmitOutcome::ExplicitFallback {
                target_refused: false,
            });
        }
    };
    let negotiated = match hello_reply.body {
        RelayResponseBody::Ok {
            payload: RelayResponsePayload::Hello { negotiated, .. },
        } => negotiated,
        // An incompatible or failed hello happened before the submit frame:
        // nothing was accepted, so the daemon route is safe.
        _ => {
            return Ok(PeerSubmitOutcome::ExplicitFallback {
                target_refused: false,
            });
        }
    };
    if !mj_core::mailbox::delivery_machine::peer_protocol_supports_mailbox(
        negotiated,
        event.body.minimum_relay_protocol(),
    ) {
        return Ok(PeerSubmitOutcome::ExplicitFallback {
            target_refused: false,
        });
    }
    // The target proved the compatible protocol. Persist the mailbox route
    // and its delivery uncertainty before the frame can reach it.
    before_submit()?;
    let submit = RelayRequestEnvelope {
        request_id: format!("{command_id}-submit"),
        protocol_version: negotiated,
        request: RelayRequest::SubmitPeerMailbox {
            command_id,
            event: event.clone(),
            after_event_keys: after_event_keys.to_vec(),
        },
    };
    // A timeout or reset can still leave the newline-terminated frame with
    // the target's line reader (the bytes may have been accepted before the
    // write returned), so this is a lost ACK: only an idempotent resubmit of
    // the same command ID can decide whether the target accepted it.
    if !matches!(
        tokio::time::timeout(SOCKET_IO_DEADLINE, write_frame(&mut write, &submit)).await,
        Ok(Ok(()))
    ) {
        return Ok(PeerSubmitOutcome::LostAck);
    }
    let reply = match tokio::time::timeout(
        PEER_SUBMIT_READ_TIMEOUT,
        read_reply(&mut reader, &submit.request_id),
    )
    .await
    {
        Ok(Ok(reply)) => reply,
        _ => return Ok(PeerSubmitOutcome::LostAck),
    };
    Ok(match reply.body {
        RelayResponseBody::Ok {
            payload:
                RelayResponsePayload::PeerMailboxAccepted {
                    ordinal,
                    mailbox_delivery,
                    ..
                },
        } => PeerSubmitOutcome::Accepted {
            ordinal,
            mailbox_delivery,
        },
        RelayResponseBody::Error { .. } => PeerSubmitOutcome::ExplicitFallback {
            target_refused: true,
        },
        // Anything else is a protocol anomaly after the frame was written:
        // the target's decision is unknown, so it must be resubmitted rather
        // than assumed refused.
        RelayResponseBody::Ok { .. } => PeerSubmitOutcome::LostAck,
    })
}

/// Submit `event` without an extra durable commitment step.
pub(crate) async fn submit_peer_mailbox(
    target: &PeerTarget,
    event: &MailboxEvent,
    after_event_keys: &[String],
) -> PeerSubmitOutcome {
    submit_peer_mailbox_with_commit(target, event, after_event_keys, || Ok(()))
        .await
        .expect("a peer submit without a commit step cannot fail")
}

/// Submit an already-built event to this worker's parent, when that parent is
/// a colocated sibling. Milestone 4's local `SubagentFinished` delivery uses
/// this same framing.
#[allow(dead_code)] // Milestone 4 calls this for a local `SubagentFinished`.
pub(crate) async fn submit_peer_mailbox_to_parent(
    local: &LocalPeer,
    event: &MailboxEvent,
    after_event_keys: &[String],
) -> PeerSubmitOutcome {
    let Some(target) = local.resolve_parent() else {
        return PeerSubmitOutcome::ExplicitFallback {
            target_refused: false,
        };
    };
    submit_peer_mailbox(&target, event, after_event_keys).await
}

fn canonical_colocated_id(target_id: &str) -> Option<String> {
    if target_id.len() != 32 || !target_id.bytes().all(|byte| byte.is_ascii_hexdigit()) {
        return None;
    }
    Some(target_id.to_ascii_lowercase())
}

fn read_optional_json<T: DeserializeOwned>(path: &Path) -> Option<T> {
    let body = match std::fs::read(path) {
        Ok(body) => body,
        Err(error) if error.kind() == std::io::ErrorKind::NotFound => return None,
        Err(error) => {
            tracing::warn!(path = %path.display(), %error, "could not read colocated peer identity");
            return None;
        }
    };
    match serde_json::from_slice(&body) {
        Ok(value) => Some(value),
        Err(error) => {
            tracing::warn!(path = %path.display(), %error, "could not parse colocated peer identity");
            None
        }
    }
}

async fn write_frame(
    write: &mut (impl AsyncWriteExt + Unpin),
    envelope: &RelayRequestEnvelope,
) -> Result<()> {
    let mut body = serde_json::to_vec(envelope)?;
    body.push(b'\n');
    write.write_all(&body).await?;
    write.flush().await?;
    Ok(())
}

async fn read_reply(
    reader: &mut (impl AsyncBufReadExt + Unpin),
    request_id: &str,
) -> Result<RelayResponseEnvelope> {
    let line =
        crate::worker_runtime::unix::read_bounded_line(reader, mj_core::relay::MAX_FRAME_BYTES)
            .await?
            .context("colocated peer closed the connection before replying")?;
    let envelope: RelayResponseEnvelope =
        serde_json::from_str(&line).context("parse colocated peer relay reply")?;
    anyhow::ensure!(
        envelope.request_id == request_id,
        "colocated peer relay reply identity mismatch"
    );
    Ok(envelope)
}

#[cfg(all(test, unix))]
pub(crate) mod test_support {
    use super::*;
    use crate::relay::{DurableRelay, RelayCell};
    use std::collections::VecDeque;
    use std::sync::{Arc, Mutex};
    use tokio::sync::{mpsc, oneshot};

    pub(crate) const INSTANCE: &str = "instance-a";
    pub(crate) const PARENT_ID: &str = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa";
    pub(crate) const CHILD_ID: &str = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb";
    pub(crate) const ORACLE_ID: &str = "cccccccccccccccccccccccccccccccc";
    pub(crate) const REVIEWER_ID: &str = "dddddddddddddddddddddddddddddddd";
    pub(crate) const UNRELATED_ID: &str = "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee";

    /// One observed `SubmitPeerMailbox` frame.
    #[derive(Clone, Debug)]
    pub(crate) struct PeerAttempt {
        pub(crate) command_id: String,
        pub(crate) event_key: String,
        pub(crate) event: MailboxEvent,
        pub(crate) after_event_keys: Vec<String>,
    }

    /// What the test target does with one submit frame.
    pub(crate) enum PeerStep {
        /// Run the real relay admission and reply.
        Relay,
        /// Close the connection without running the relay.
        DropConnection,
        /// Run the real relay admission, then close without replying.
        AcceptThenDrop,
        /// Explicitly refuse a submit after the route was committed.
        Refuse,
        /// Wait for the test, then run the real relay admission and reply.
        Delay(oneshot::Receiver<()>),
        /// Refuse the hello negotiation as an older protocol would.
        IncompatibleProtocol,
    }

    /// A sibling worker's `control.sock` backed by a real [`DurableRelay`].
    pub(crate) struct TestPeer {
        pub(crate) relay: Arc<RelayCell>,
        attempts: mpsc::UnboundedReceiver<PeerAttempt>,
        task: mj_core::runtime::JoinHandle<()>,
    }

    impl TestPeer {
        /// Serve every connection, one at a time, until dropped.
        pub(crate) async fn spawn(root: PathBuf, session_id: &str, steps: Vec<PeerStep>) -> Self {
            Self::start(root, session_id, steps, false, false).await
        }

        /// Answer `Hello`, then stop reading so a large submit frame fills
        /// the socket buffer. Exercises the bounded frame write.
        pub(crate) async fn spawn_stalled(root: PathBuf, session_id: &str) -> Self {
            Self::start(root, session_id, Vec::new(), false, true).await
        }

        /// Accept exactly one connection, then drop the listener before the
        /// connection handler runs. A later resubmit cannot connect, which is
        /// how a target that died after a post-write failure looks.
        pub(crate) async fn spawn_once(
            root: PathBuf,
            session_id: &str,
            steps: Vec<PeerStep>,
        ) -> Self {
            Self::start(root, session_id, steps, true, false).await
        }

        async fn start(
            root: PathBuf,
            session_id: &str,
            steps: Vec<PeerStep>,
            once: bool,
            stall_after_hello: bool,
        ) -> Self {
            std::fs::create_dir_all(&root).unwrap();
            let relay = Arc::new(RelayCell::new(
                DurableRelay::open(&root, session_id, "test").unwrap(),
            ));
            let steps = Arc::new(Mutex::new(VecDeque::from(steps)));
            let (attempts_tx, attempts) = mpsc::unbounded_channel();
            let listener = tokio::net::UnixListener::bind(root.join(CONTROL_SOCKET)).unwrap();
            let served_relay = relay.clone();
            let task = mj_core::runtime::spawn(async move {
                let mut listener = Some(listener);
                loop {
                    let Some(active) = listener.as_ref() else {
                        return;
                    };
                    let Ok((stream, _)) = active.accept().await else {
                        return;
                    };
                    if once {
                        // Drop the socket before the connection handler runs,
                        // so a later resubmit cannot connect.
                        listener = None;
                    }
                    serve_connection(
                        stream,
                        served_relay.clone(),
                        steps.clone(),
                        attempts_tx.clone(),
                        stall_after_hello,
                    )
                    .await;
                    if once {
                        return;
                    }
                }
            });
            Self {
                relay,
                attempts,
                task,
            }
        }

        pub(crate) async fn next_attempt(&mut self) -> PeerAttempt {
            tokio::time::timeout(Duration::from_secs(5), self.attempts.recv())
                .await
                .expect("the peer should receive a submit frame")
                .expect("the peer attempt channel should stay open")
        }

        pub(crate) async fn no_attempt(&mut self) {
            // A finished one-shot target closes its attempt channel; that is
            // still proof that no submit frame arrived.
            if let Ok(Some(attempt)) =
                tokio::time::timeout(Duration::from_millis(100), self.attempts.recv()).await
            {
                panic!("the accelerator must not submit to this target: {attempt:?}");
            }
        }

        pub(crate) fn shutdown(self) {
            self.task.abort();
        }
    }

    async fn serve_connection(
        stream: tokio::net::UnixStream,
        relay: Arc<RelayCell>,
        steps: Arc<Mutex<VecDeque<PeerStep>>>,
        attempts: mpsc::UnboundedSender<PeerAttempt>,
        stall_after_hello: bool,
    ) {
        let (read, mut write) = stream.into_split();
        let mut reader = BufReader::new(read);
        loop {
            let line = match crate::worker_runtime::unix::read_bounded_line(
                &mut reader,
                mj_core::relay::MAX_FRAME_BYTES,
            )
            .await
            {
                Ok(Some(line)) => line,
                _ => return,
            };
            let Ok(envelope) = serde_json::from_str::<RelayRequestEnvelope>(&line) else {
                return;
            };
            let request_id = envelope.request_id.clone();
            let protocol_version = envelope.protocol_version;
            match &envelope.request {
                RelayRequest::Hello { .. } => {
                    let incompatible = matches!(
                        steps.lock().unwrap().front(),
                        Some(PeerStep::IncompatibleProtocol)
                    );
                    let body = if incompatible {
                        steps.lock().unwrap().pop_front();
                        RelayResponseBody::Error {
                            error: mj_core::relay::RelayProtocolError {
                                code: mj_core::relay::RelayErrorCode::IncompatibleProtocol,
                                message: "test target speaks an older protocol".into(),
                                retryable: false,
                                detail: None,
                            },
                        }
                    } else {
                        relay
                            .write({
                                let envelope = envelope.clone();
                                move |relay| relay.handle(envelope).body
                            })
                            .await
                    };
                    let reply = RelayResponseEnvelope {
                        request_id,
                        protocol_version,
                        body,
                    };
                    if write_reply(&mut write, &reply).await.is_err() {
                        return;
                    }
                    if stall_after_hello {
                        // Keep both halves open but never read again, so a
                        // later submit frame can only fill the socket buffer.
                        std::future::pending::<()>().await;
                    }
                }
                RelayRequest::SubmitPeerMailbox {
                    command_id,
                    event,
                    after_event_keys,
                } => {
                    attempts
                        .send(PeerAttempt {
                            command_id: command_id.clone(),
                            event_key: event.key.clone(),
                            event: event.clone(),
                            after_event_keys: after_event_keys.clone(),
                        })
                        .ok();
                    let step = steps.lock().unwrap().pop_front().unwrap_or(PeerStep::Relay);
                    let body = match step {
                        PeerStep::Relay => {
                            relay.write(move |relay| relay.handle(envelope).body).await
                        }
                        PeerStep::DropConnection | PeerStep::IncompatibleProtocol => return,
                        PeerStep::AcceptThenDrop => {
                            let _ = relay.write(move |relay| relay.handle(envelope)).await;
                            return;
                        }
                        PeerStep::Refuse => RelayResponseBody::Error {
                            error: mj_core::relay::RelayProtocolError {
                                code: mj_core::relay::RelayErrorCode::InvalidState,
                                message: "test refusal".into(),
                                retryable: false,
                                detail: None,
                            },
                        },
                        PeerStep::Delay(release) => {
                            if release.await.is_err() {
                                return;
                            }
                            relay.write(move |relay| relay.handle(envelope).body).await
                        }
                    };
                    let reply = RelayResponseEnvelope {
                        request_id,
                        protocol_version,
                        body,
                    };
                    if write_reply(&mut write, &reply).await.is_err() {
                        return;
                    }
                }
                _ => return,
            }
        }
    }

    async fn write_reply(
        write: &mut tokio::net::unix::OwnedWriteHalf,
        envelope: &RelayResponseEnvelope,
    ) -> Result<()> {
        let mut body = serde_json::to_vec(envelope)?;
        body.push(b'\n');
        write.write_all(&body).await?;
        write.flush().await?;
        Ok(())
    }

    pub(crate) fn write_worker_identity(
        root: &Path,
        session_id: &str,
        parent_session_id: Option<&str>,
        kind: Option<SubagentKind>,
        oracle: bool,
        instance_id: &str,
    ) {
        std::fs::create_dir_all(root).unwrap();
        let peer = WorkerPeerInfo {
            session_id: session_id.to_owned(),
            parent_session_id: parent_session_id.map(str::to_owned),
            subagent_kind: kind,
            orchestrator: false,
            oracle,
            task_name: parent_session_id.map(|_| format!("task-{session_id}")),
            report_dir: None,
        };
        std::fs::write(
            root.join(WORKER_PEER_FILE),
            serde_json::to_vec(&peer).unwrap(),
        )
        .unwrap();
        let ownership = WorkerOwnership {
            version: WorkerOwnership::VERSION,
            no_github_credentials: false,
            workspace_id: mj_core::workspace::DEFAULT_WORKSPACE_ID.to_owned(),
            session_id: session_id.to_owned(),
            profile_id: "test".into(),
            bundle_id: "bundle".into(),
            target_template_id: "local".into(),
            instance_id: Some(instance_id.to_owned()),
        };
        std::fs::write(
            root.join(OWNERSHIP_FILE),
            serde_json::to_vec(&ownership).unwrap(),
        )
        .unwrap();
    }

    /// A parent worker root and its borrowed child's sibling root.
    pub(crate) struct WorkerPair {
        pub(crate) temporary: tempfile::TempDir,
        pub(crate) parent_root: PathBuf,
        pub(crate) child_root: PathBuf,
    }

    impl WorkerPair {
        pub(crate) fn new(instance_id: &str) -> Self {
            let temporary = tempfile::tempdir_in("/tmp").expect("short peer socket directory");
            let parent_root = temporary.path().join(PARENT_ID);
            let child_root = temporary.path().join(CHILD_ID);
            write_worker_identity(&parent_root, PARENT_ID, None, None, false, instance_id);
            write_worker_identity(
                &child_root,
                CHILD_ID,
                Some(PARENT_ID),
                Some(SubagentKind::Worker),
                false,
                instance_id,
            );
            Self {
                temporary,
                parent_root,
                child_root,
            }
        }
    }

    /// A step that blocks the target until the returned sender fires.
    pub(crate) fn delayed() -> (PeerStep, oneshot::Sender<()>) {
        let (release, wait) = oneshot::channel();
        (PeerStep::Delay(wait), release)
    }
}

#[cfg(all(test, unix))]
mod tests {
    use super::test_support::*;
    use super::*;

    fn local(root: &Path) -> LocalPeer {
        load_local_peer(root).expect("the worker root stages its peer identity")
    }

    fn parent_message(event_key: &str) -> MailboxEvent {
        MailboxEvent {
            key: event_key.to_owned(),
            source: "parent".into(),
            wake: true,
            created_at_ms: 7,
            body: MailboxEventBody::ParentMessage {
                text: "carry on".into(),
            },
        }
    }

    #[test]
    fn exact_hex_ids_resolve_while_prefixes_and_self_fall_through() {
        let pair = WorkerPair::new(INSTANCE);
        let peer = local(&pair.parent_root);

        let target = peer.resolve_target(CHILD_ID).expect("own borrowed child");
        assert!(target.own_child);
        assert_eq!(target.root, pair.child_root);

        // The daemon's IDs are lowercase, but a caller may send uppercase hex.
        let uppercase = peer
            .resolve_target(&CHILD_ID.to_ascii_uppercase())
            .expect("normalized exact id");
        assert_eq!(uppercase.root, pair.child_root);

        for prefix in ["", "b", &CHILD_ID[..16]] {
            assert!(
                peer.resolve_target(prefix).is_none(),
                "a short prefix must use the daemon's global ambiguity check"
            );
        }
        assert!(
            peer.resolve_target(&format!("{CHILD_ID}/..")).is_none(),
            "path text is never a session id"
        );
        assert!(peer.resolve_target(PARENT_ID).is_none(), "no self-send");
    }

    #[test]
    fn own_parent_resolves_only_from_its_child() {
        let pair = WorkerPair::new(INSTANCE);
        let parent = local(&pair.child_root);
        let target = parent.resolve_parent().expect("colocated parent");
        assert!(!target.own_child);
        assert_eq!(target.peer.session_id, PARENT_ID);
        assert_eq!(target.root, pair.parent_root);

        // The parent does not resolve its parent: it has none.
        assert!(local(&pair.parent_root).resolve_parent().is_none());
    }

    #[test]
    fn cross_instance_ownership_never_resolves() {
        let pair = WorkerPair::new(INSTANCE);
        write_worker_identity(
            &pair.child_root,
            CHILD_ID,
            Some(PARENT_ID),
            Some(SubagentKind::Worker),
            false,
            "another-instance",
        );
        assert!(local(&pair.parent_root).resolve_target(CHILD_ID).is_none());
    }

    /// A reviewer or oracle child reports through the daemon's review/oracle
    /// path; it must never message its parent over the parent's mailbox.
    #[test]
    fn reviewer_and_oracle_children_never_resolve_a_direct_parent() {
        let pair = WorkerPair::new(INSTANCE);
        for (id, kind, oracle) in [
            (REVIEWER_ID, SubagentKind::Reviewer, false),
            (ORACLE_ID, SubagentKind::Oracle, true),
        ] {
            let root = pair.temporary.path().join(id);
            write_worker_identity(&root, id, Some(PARENT_ID), Some(kind), oracle, INSTANCE);
            let child = local(&root);
            assert!(
                child.resolve_parent().is_none(),
                "{kind:?} must use the daemon for parent messages"
            );
            assert!(
                child.resolve_target(PARENT_ID).is_none(),
                "{kind:?} must not bypass daemon routing"
            );
        }
    }

    #[test]
    fn reviewer_oracle_and_unrelated_siblings_fall_through() {
        let pair = WorkerPair::new(INSTANCE);
        let peer = local(&pair.parent_root);
        for (id, kind, oracle) in [
            (REVIEWER_ID, SubagentKind::Reviewer, false),
            (ORACLE_ID, SubagentKind::Oracle, true),
        ] {
            let root = pair.temporary.path().join(id);
            write_worker_identity(&root, id, Some(PARENT_ID), Some(kind), oracle, INSTANCE);
            assert!(
                peer.resolve_target(id).is_none(),
                "{kind:?} must not receive direct peer mail"
            );
        }
        let unrelated = pair.temporary.path().join(UNRELATED_ID);
        write_worker_identity(
            &unrelated,
            UNRELATED_ID,
            None,
            Some(SubagentKind::Worker),
            false,
            INSTANCE,
        );
        assert!(peer.resolve_target(UNRELATED_ID).is_none());
    }

    #[test]
    fn missing_or_older_identity_disables_the_accelerator_cleanly() {
        let temporary = tempfile::tempdir().unwrap();
        assert!(load_local_peer(temporary.path()).is_none());

        // A root written before `peer.json` existed stays on the daemon path.
        let old = temporary.path().join("old-root");
        std::fs::create_dir_all(&old).unwrap();
        std::fs::write(old.join(OWNERSHIP_FILE), br#"{"version":3,"workspace_id":"w","session_id":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","profile_id":"p","bundle_id":"b","target_template_id":"t"}"#).unwrap();
        assert!(load_local_peer(&old).is_none());

        // A malformed peer identity is ignored, not fatal to the worker.
        let broken = temporary.path().join("broken-root");
        std::fs::create_dir_all(&broken).unwrap();
        std::fs::write(broken.join(WORKER_PEER_FILE), b"{").unwrap();
        assert!(load_local_peer(&broken).is_none());
    }

    #[tokio::test]
    async fn connect_peer_socket_handles_long_paths_without_changing_current_directory() {
        let peer_root = tempfile::tempdir_in("/tmp").expect("short peer socket test root");
        let mut long_root = peer_root.path().to_path_buf();
        while long_root
            .join(CONTROL_SOCKET)
            .as_os_str()
            .as_encoded_bytes()
            .len()
            <= 150
        {
            long_root.push("deep-peer-socket-component");
            std::fs::create_dir(&long_root).unwrap();
        }
        let socket = long_root.join(CONTROL_SOCKET);
        assert!(socket.as_os_str().as_encoded_bytes().len() > 150);

        let short_root = tempfile::tempdir_in("/tmp").expect("short socket alias directory");
        let aliased_root = short_root.path().join("peer");
        std::os::unix::fs::symlink(&long_root, &aliased_root).unwrap();
        let listener_path = aliased_root.join(CONTROL_SOCKET);
        assert!(
            listener_path.as_os_str().as_encoded_bytes().len()
                <= mj_core::local_sockets::unix_socket_path_limit()
        );
        let listener = tokio::net::UnixListener::bind(&listener_path).unwrap();

        let original_directory = std::env::current_dir().unwrap();
        let stream = connect_peer_socket(&socket).await.unwrap();
        assert_eq!(std::env::current_dir().unwrap(), original_directory);
        let (accepted, _) = listener.accept().await.unwrap();
        drop((stream, accepted));
    }

    #[tokio::test]
    async fn submit_peer_mailbox_delivers_once_across_idempotent_resubmits() {
        let pair = WorkerPair::new(INSTANCE);
        let mut peer = TestPeer::spawn(pair.child_root.clone(), CHILD_ID, Vec::new()).await;
        let send = local(&pair.parent_root)
            .prepare_send_message(CHILD_ID, "request-1", "keep going", 7)
            .unwrap();
        assert_eq!(send.event_key, "subagent-message-request-1");

        let first = submit_peer_mailbox(&send.target, &send.event, &[]).await;
        assert!(matches!(first, PeerSubmitOutcome::Accepted { .. }));
        let attempt = peer.next_attempt().await;
        assert_eq!(
            attempt.command_id,
            mailbox::mailbox_command_id(&send.event_key)
        );
        assert_eq!(attempt.event_key, send.event_key);
        assert_eq!(
            attempt.event.body,
            MailboxEventBody::ParentMessage {
                text: "keep going".into()
            }
        );

        // A lost-ACK resubmit of the same event returns Accepted from the
        // target's Layer-1 ledger and must not add a second wake.
        let second = submit_peer_mailbox(&send.target, &send.event, &[]).await;
        assert!(matches!(second, PeerSubmitOutcome::Accepted { .. }));
        assert_eq!(peer.next_attempt().await.command_id, attempt.command_id);
        assert_eq!(
            peer.relay
                .read(|relay| relay.operational_state().undelivered_mailbox_event_keys)
                .await,
            vec![send.event_key]
        );
        peer.shutdown();
    }

    /// A peer that answers `Hello` and then stops reading must not hold the
    /// sender past the frame deadline: a large submit frame fills the socket
    /// buffer, the bounded write expires, and the ambiguous frame is reported
    /// as a lost ACK so the idempotent resubmit decides.
    #[tokio::test]
    async fn stalled_peer_bounds_the_submit_write_and_reports_a_lost_ack() {
        let pair = WorkerPair::new(INSTANCE);
        let peer = TestPeer::spawn_stalled(pair.child_root.clone(), CHILD_ID).await;
        let text = "x".repeat(2 * 1024 * 1024);
        let send = local(&pair.parent_root)
            .prepare_send_message(CHILD_ID, "request-big", &text, 7)
            .unwrap();
        let started = std::time::Instant::now();
        let outcome = submit_peer_mailbox(&send.target, &send.event, &[]).await;
        let elapsed = started.elapsed();
        assert_eq!(outcome, PeerSubmitOutcome::LostAck);
        assert!(
            elapsed >= SOCKET_IO_DEADLINE,
            "the bounded write must wait for its deadline: {elapsed:?}"
        );
        assert!(
            elapsed < SOCKET_IO_DEADLINE * 4,
            "the write must not hang past its deadline: {elapsed:?}"
        );
        peer.shutdown();
    }

    #[tokio::test]
    async fn older_protocol_sibling_falls_back_before_the_submit_frame() {
        let pair = WorkerPair::new(INSTANCE);
        let mut peer = TestPeer::spawn(
            pair.child_root.clone(),
            CHILD_ID,
            vec![PeerStep::IncompatibleProtocol],
        )
        .await;
        let send = local(&pair.parent_root)
            .prepare_send_message(CHILD_ID, "request-1", "keep going", 7)
            .unwrap();
        let outcome = submit_peer_mailbox(&send.target, &send.event, &[]).await;
        assert_eq!(
            outcome,
            PeerSubmitOutcome::ExplicitFallback {
                target_refused: false
            }
        );
        peer.no_attempt().await;
        peer.shutdown();
    }

    #[tokio::test]
    async fn submit_peer_mailbox_to_parent_uses_the_childs_parent_identity() {
        let pair = WorkerPair::new(INSTANCE);
        let mut peer = TestPeer::spawn(pair.parent_root.clone(), PARENT_ID, Vec::new()).await;
        let event = parent_message(&mailbox::session_message_event_key("request-2"));
        let child = local(&pair.child_root);
        let outcome = submit_peer_mailbox_to_parent(&child, &event, &[]).await;
        assert!(matches!(outcome, PeerSubmitOutcome::Accepted { .. }));
        let attempt = peer.next_attempt().await;
        assert_eq!(attempt.event_key, event.key);
        peer.shutdown();
    }
}
