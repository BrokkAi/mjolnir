//! Deferred child input uses the parent's existing durable request queue.

use super::*;
use mj_client::session::ViewError;

const START_DEADLINE: Duration = Duration::from_secs(30 * 60);
const INPUT_POLL: Duration = Duration::from_millis(250);
const MIN_SESSION_ID_PREFIX_LENGTH: usize = mj_core::state::SHORT_ID_LEN;
pub(crate) const QUEUED_UNTIL_STARTUP_NOTE: &str = "Queued until startup ends.";
pub(crate) const QUEUED_UNTIL_MOVE_NOTE: &str =
    "Target session is moving; message queued in its mailbox for delivery when the move finishes.";
use mj_core::subagent::{SubagentToolAction, SubagentToolRequest};

pub(super) enum SubagentInputDelivery {
    Mailbox,
    MailboxUncertain,
    Turn { ordinal: u64 },
}

#[derive(Debug)]
pub(super) struct InputDeliveryFailure {
    pub via: &'static str,
    source: anyhow::Error,
}

impl std::fmt::Display for InputDeliveryFailure {
    fn fmt(&self, formatter: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        write!(formatter, "{} delivery failed: {:#}", self.via, self.source)
    }
}

impl std::error::Error for InputDeliveryFailure {
    fn source(&self) -> Option<&(dyn std::error::Error + 'static)> {
        Some(self.source.as_ref())
    }
}

impl SubagentInputDelivery {
    pub(super) const fn via(&self) -> &'static str {
        match self {
            Self::Mailbox | Self::MailboxUncertain => "mailbox",
            Self::Turn { .. } => "turn",
        }
    }
}

pub(super) fn ensure_subagent_child_can_receive_work(
    record: &mj_core::state::SessionRecord,
    work: &str,
) -> Result<()> {
    if record.state.can_receive_child_work() {
        return Ok(());
    }
    let mut error = anyhow!(
        "child session is {:?}; queued {work} was not delivered{}",
        record.state,
        record
            .last_error
            .as_ref()
            .map(|error| format!(": {error}"))
            .unwrap_or_default()
    );
    if matches!(record.state, SessionState::Error | SessionState::Lost) {
        error = error.context(mj_core::subagent::FAILED_CHILD_CLOSE_GUIDANCE);
    }
    if matches!(
        record.state,
        SessionState::StartupCleanup | SessionState::Closing
    ) {
        error =
            error.context("Wait for cleanup to finish (check list_agents) before replacing it.");
    }
    Err(error)
}

pub(super) async fn parent_unsealed_move_guidance(
    child: &str,
    error: anyhow::Error,
) -> anyhow::Error {
    let id = child.to_owned();
    let unsealed = blocking("inspect child Move", move || {
        let record = mj_controller::database::load_session_record(&id)?;
        let operation = mj_controller::database::load_move_operation(&id)?;
        Ok(
            record.is_some_and(|record| record.state == SessionState::Error)
                && operation.as_ref().is_some_and(
                    mj_controller::controller::move_session::is_unsealed_cancelled_move,
                ),
        )
    })
    .await;
    match unsealed {
        Ok(true) => anyhow!(
            "The child is already in Error and no longer blocks parent handback once any pending finish settles. A human must run `mj resume` with its current profile and target, or `mj destroy --session {child}`, instead of retrying close."
        ),
        Ok(false) => error,
        Err(problem) => {
            tracing::warn!(%problem, "could not inspect child Move for parent guidance");
            error
        }
    }
}

impl ApiBackend {
    /// One authorization and routing operation shared by MCP and the
    /// authenticated HTTP/CLI surface for a message one session sends.
    /// Sender identity is supplied by the caller context, never by MCP tool
    /// arguments. A message from the user has no sender and is the user's
    /// prompt, which the HTTP route submits as one.
    pub(super) async fn deliver_session_message(
        &self,
        sender_session_id: String,
        requested_target_id: String,
        text: String,
        request_id: String,
        created_at_ms: i64,
        peer_accepted: impl Into<mj_core::mailbox::delivery_machine::PeerEvidence>,
    ) -> Result<crate::server::api::SessionMessageResponse> {
        self.deliver_session_message_with_peer_event_key(
            sender_session_id,
            requested_target_id,
            text,
            request_id,
            created_at_ms,
            peer_accepted,
            None,
        )
        .await
    }

    #[allow(clippy::too_many_arguments)]
    pub(super) async fn deliver_session_message_with_peer_event_key(
        &self,
        sender_session_id: String,
        requested_target_id: String,
        text: String,
        request_id: String,
        created_at_ms: i64,
        peer_accepted: impl Into<mj_core::mailbox::delivery_machine::PeerEvidence>,
        peer_event_key: Option<String>,
    ) -> Result<crate::server::api::SessionMessageResponse> {
        let peer_accepted = peer_accepted.into();
        let peer_bypass =
            mj_core::mailbox::delivery_machine::peer_bypasses_admission(peer_accepted);
        let requested_target_for_auth = requested_target_id.clone();
        let sender_for_auth = sender_session_id.clone();
        let (authorized, missing_child) =
            blocking("authorize session message", move || {
            let state = Controller::load()?.state;
            let sender = state.sessions.get(&sender_for_auth).ok_or_else(|| {
                anyhow::Error::new(mj_core::refusal::Refusal::unusable(format!(
                    "sender session {sender_for_auth} does not exist"
                )))
            })?;
            let target_id = match resolve_session_target(
                &state,
                TargetResolutionScope::AgentPeer,
                &requested_target_for_auth,
            ) {
                Ok(target) => target,
                Err(error) => {
                    if !peer_bypass {
                        return Err(error);
                    }
                    let relation = mj_controller::database::load_subagent(&requested_target_for_auth)?;
                    let matches_existing = state.sessions.keys().any(|id| session_id_matches(id, &requested_target_for_auth));
                    if requested_target_for_auth != sender_for_auth
                        && requested_target_for_auth.len() >= MIN_SESSION_ID_PREFIX_LENGTH
                        && !matches_existing
                        && !relation.as_ref().is_some_and(|r| r.kind.is_hidden_from_agents())
                    {
                        let own_child = relation.is_some_and(|r| r.parent_session_id == sender_for_auth);
                        return Ok((None, own_child));
                    }
                    return Err(error);
                }
            };
            if mj_controller::database::load_subagent(&target_id)?
                .is_some_and(|relation| relation.kind.is_hidden_from_agents())
            {
                anyhow::bail!(mj_core::refusal::Refusal::unusable(format!(
                    "target session {} does not exist or was destroyed",
                    requested_target_for_auth
                )));
            }
            let target = state.sessions.get(&target_id).cloned().ok_or_else(|| {
                anyhow::Error::new(mj_core::refusal::Refusal::unusable(format!(
                    "target session {} does not exist or was destroyed",
                    requested_target_for_auth
                )))
            })?;
            if sender_for_auth == target_id {
                anyhow::bail!(mj_core::refusal::Refusal::unusable(
                    "a session cannot send a message to itself"
                ));
            }
            let own_child = state.is_subagent_session(&target_id)
                && state
                    .subagents
                    .get(&target_id)
                    .is_some_and(|relation| relation.parent_session_id == sender_for_auth);
            let managed_child = state.subagents.contains_key(&target_id);
            let moving = !own_child && target.state != SessionState::DestroyedWithDataLoss
                && mj_controller::database::load_move_operation(&target_id)?
                    .is_some_and(|operation| operation.is_active());
            use mj_core::mailbox::delivery_machine::{admit, Admission};
            match admit(target.state, own_child, managed_child, moving) {
                _ if peer_bypass => {},
                Admission::Allowed => {},
                Admission::Destroyed => anyhow::bail!(mj_core::refusal::Refusal::precondition(
                    "target session was destroyed and cannot receive messages"
                )),
                Admission::Stopped => {
                    anyhow::bail!(mj_core::refusal::Refusal::precondition(
                        "target session is stopped (suspended); resume it before sending a message"
                    ));
                },
                Admission::Unavailable => {
                    anyhow::bail!(mj_core::refusal::Refusal::precondition(format!(
                        "target session is {:?} and cannot receive messages{}",
                        target.state,
                        match target.state {
                            SessionState::Error | SessionState::Lost => ". An error or lost session cannot be re-prompted; close a failed child and spawn a replacement if needed.",
                            SessionState::StartupCleanup | SessionState::Closing => ". Wait for cleanup to finish (check list_agents) before replacing it.",
                            _ => "",
                        }
                    )));
                },
            }
            Ok((Some((
                target_id,
                own_child,
                managed_child,
                sender.message_name(),
                target.state,
                moving,
            )), false))
        })
        .await?;
        let Some((target_session_id, own_child, managed_child, sender_title, target_state, moving)) =
            authorized
        else {
            return Ok(crate::server::api::SessionMessageResponse {
                session_id: requested_target_id,
                via: "mailbox".into(),
                mailbox_delivery: None,
                note: Some(format!(
                    "{}; delivery is uncertain",
                    mj_core::mailbox::DESTROYED_DELIVERY_UNCERTAINTY
                )),
                turn_id: None,
                managed_child: missing_child
                    || peer_event_key.as_deref()
                        == Some(mj_core::mailbox::parent_message_event_key(&request_id).as_str()),
                event_key: peer_event_key,
                uncertain_reason: Some(mj_core::mailbox::DESTROYED_DELIVERY_UNCERTAINTY.into()),
            });
        };

        if own_child {
            return self
                .deliver_to_own_child(
                    target_session_id,
                    text,
                    request_id,
                    created_at_ms,
                    peer_accepted,
                )
                .await;
        }

        if managed_child && !peer_bypass {
            let close_blocks_peer = match self.exports.in_progress_close_kind(&target_session_id) {
                Some(mj_core::state::move_machine::CloseKind::Close) => true,
                Some(_) => !moving,
                None => false,
            };
            ensure!(
                !close_blocks_peer,
                "child session is closing; queued message was not delivered"
            );
            if !moving {
                self.unpark_child(&target_session_id).await?;
            }
        }

        let sender = mj_core::mailbox::Sender::Session {
            id: sender_session_id,
            title: sender_title,
        };
        // The request id is the durable mailbox idempotency key; the row's
        // target is the resolved full session ID.
        let event_key = mj_core::mailbox::session_message_event_key(&request_id);
        let mailbox_route_exists = {
            let event_key = event_key.clone();
            blocking("check existing session-message route", move || {
                mj_controller::database::mailbox_event_exists(&event_key)
            })
            .await?
        };
        let event = mj_core::mailbox::MailboxEvent {
            key: event_key.clone(),
            source: "session_message".into(),
            wake: true,
            created_at_ms: created_at_ms.max(0) as u64,
            body: mj_core::mailbox::MailboxEventBody::SessionMessage { from: sender, text },
        };

        if mj_core::mailbox::delivery_machine::message_route(
            mailbox_route_exists,
            peer_bypass,
            false,
            None,
        ) == mj_core::mailbox::delivery_machine::MessageRoute::Mailbox
        {
            let target_gone = self
                .enqueue_session_message(
                    &target_session_id,
                    &event,
                    &event_key,
                    managed_child,
                    peer_bypass.then_some(request_id.as_str()),
                )
                .await?;
            let mailbox_delivery = self.published_mailbox_delivery(&target_session_id).await;
            let note = if target_gone {
                Some("target session was destroyed before delivery could be confirmed; delivery is uncertain".to_owned())
            } else if moving {
                Some(QUEUED_UNTIL_MOVE_NOTE.to_owned())
            } else {
                mailbox_delivery_note(mailbox_delivery.as_ref())
            };
            return Ok(crate::server::api::SessionMessageResponse {
                session_id: target_session_id,
                via: "mailbox".into(),
                note,
                mailbox_delivery,
                turn_id: None,
                managed_child: false,
                event_key: None,
                uncertain_reason: target_gone
                    .then(|| mj_core::mailbox::DESTROYED_DELIVERY_UNCERTAINTY.to_owned()),
            });
        }

        let command_id =
            mj_core::continuation::GeneratedPrompt::SessionMessageTurn.command_id(&request_id);
        let prior_turn = prompt_acceptance(&target_session_id, &command_id).await?;
        if let (mj_core::mailbox::delivery_machine::MessageRoute::Turn, Some(ordinal)) = (
            mj_core::mailbox::delivery_machine::message_route(
                false,
                false,
                prior_turn.is_some(),
                None,
            ),
            prior_turn,
        ) {
            return Ok(crate::server::api::SessionMessageResponse {
                session_id: target_session_id,
                via: "turn".into(),
                mailbox_delivery: None,
                note: None,
                turn_id: Some(ordinal),
                managed_child: false,
                event_key: None,
                uncertain_reason: None,
            });
        }

        let (sender_id, message_text) = session_message_identity(&event)?;
        if let Some(response) = self
            .session_message_startup_receipt(
                &target_session_id,
                &command_id,
                sender_id,
                message_text,
            )
            .await?
        {
            return Ok(response);
        }

        // A session with an active Move may temporarily be Closing, Stopped, or
        // disconnected while transitioning to its destination worker. Queue the
        // message durably in its mailbox instead of reporting Closing (#1341).
        if mj_core::mailbox::delivery_machine::message_route(false, moving, false, None)
            == mj_core::mailbox::delivery_machine::MessageRoute::Mailbox
        {
            self.enqueue_session_message(
                &target_session_id,
                &event,
                &event_key,
                managed_child,
                None,
            )
            .await?;
            let mailbox_delivery = self.published_mailbox_delivery(&target_session_id).await;
            return Ok(crate::server::api::SessionMessageResponse {
                session_id: target_session_id,
                via: "mailbox".into(),
                note: Some(QUEUED_UNTIL_MOVE_NOTE.to_owned()),
                mailbox_delivery,
                turn_id: None,
                managed_child: false,
                event_key: None,
                uncertain_reason: None,
            });
        }

        // A peer message sent while startup is still running joins that queue.
        // Mailing it immediately would land before the first prompt, and
        // refusing it makes the sender retry until the message is lost (#1553).
        // A committed peer mailbox route bypasses startup queueing so the
        // message keeps its mailbox route and deterministic command ID.
        if !peer_accepted.mailbox
            && let Some(queued) = self
                .queue_session_message_until_startup(
                    &target_session_id,
                    target_state,
                    &request_id,
                    &command_id,
                    &event,
                )
                .await?
        {
            return Ok(queued);
        }

        let protocol = {
            match self.sessions.session(target_session_id.clone()).await {
                Ok(handle) => {
                    mj_controller::mailbox_outbox::published_worker_relay_protocol(&handle.view())
                }
                Err(error) => {
                    tracing::debug!(
                        target_session_id,
                        error = %format!("{error:#}"),
                        "target worker protocol is not published; session message will use a turn"
                    );
                    None
                }
            }
        };
        // A target worker that already accepted this event keeps the mailbox
        // route even before its relay protocol is published. That route waits
        // in `mailbox_outbox` for the target and hits its Layer-1 command-ID
        // dedup; a turn here would deliver the same text a second time.
        let mailbox_supported = protocol
            .is_some_and(|protocol| protocol >= mj_core::relay::RELAY_SESSION_MESSAGE_PROTOCOL);
        if mj_core::mailbox::delivery_machine::message_route(
            false,
            peer_accepted.mailbox,
            false,
            Some(mailbox_supported),
        ) == mj_core::mailbox::delivery_machine::MessageRoute::Mailbox
        {
            self.enqueue_session_message(
                &target_session_id,
                &event,
                &event_key,
                managed_child,
                None,
            )
            .await?;
            let mailbox_delivery = self.published_mailbox_delivery(&target_session_id).await;
            return Ok(crate::server::api::SessionMessageResponse {
                session_id: target_session_id,
                via: "mailbox".into(),
                note: mailbox_delivery_note(mailbox_delivery.as_ref()),
                mailbox_delivery,
                turn_id: None,
                managed_child: false,
                event_key: None,
                uncertain_reason: None,
            });
        }

        let text = mj_core::mailbox::render_mailbox_event(&event);
        let turn_id = self
            .prompt_with_id(target_session_id.clone(), text, Some(command_id))
            .await?;
        Ok(crate::server::api::SessionMessageResponse {
            session_id: target_session_id,
            via: "turn".into(),
            mailbox_delivery: None,
            note: None,
            turn_id: Some(turn_id),
            managed_child: false,
            event_key: None,
            uncertain_reason: None,
        })
    }

    /// A parent's message to one of its children: through the child's mailbox,
    /// waking it when parked, or as a turn, keyed by the request for replay.
    pub(super) async fn deliver_to_own_child(
        &self,
        child_session_id: String,
        text: String,
        request_id: String,
        created_at_ms: i64,
        peer_accepted: impl Into<mj_core::mailbox::delivery_machine::PeerEvidence>,
    ) -> Result<crate::server::api::SessionMessageResponse> {
        let peer_accepted = peer_accepted.into();
        let request = SubagentToolRequest {
            originating_command_id: None,
            request_id,
            created_at_ms,
            action: SubagentToolAction::SendMessage {
                child_session_id: child_session_id.clone(),
                message: text.clone(),
            },
        };
        let delivery = self
            .deliver_subagent_input(&child_session_id, &text, &request, peer_accepted)
            .await?;
        let uncertain = matches!(delivery, SubagentInputDelivery::MailboxUncertain);
        let via = delivery.via();
        let turn_id = match delivery {
            SubagentInputDelivery::Mailbox | SubagentInputDelivery::MailboxUncertain => None,
            SubagentInputDelivery::Turn { ordinal } => Some(ordinal),
        };
        let mailbox_delivery = if via == "mailbox" {
            self.published_mailbox_delivery(&child_session_id).await
        } else {
            None
        };
        Ok(crate::server::api::SessionMessageResponse {
            session_id: child_session_id,
            via: via.into(),
            note: if uncertain {
                Some("target session was destroyed before delivery could be confirmed; delivery is uncertain".into())
            } else {
                mailbox_delivery_note(mailbox_delivery.as_ref())
            },
            mailbox_delivery,
            turn_id,
            managed_child: true,
            event_key: None,
            uncertain_reason: uncertain
                .then(|| mj_core::mailbox::DESTROYED_DELIVERY_UNCERTAINTY.to_owned()),
        })
    }

    /// Read the capability from the worker state already published by its
    /// session actor. Older or disconnected workers leave it unknown.
    pub(super) async fn published_mailbox_delivery(
        &self,
        session_id: &str,
    ) -> Option<mj_core::mailbox::MailboxDeliveryMode> {
        self.sessions
            .session(session_id.to_owned())
            .await
            .ok()
            .and_then(|handle| handle.view().snapshot)
            .and_then(|snapshot| snapshot.operational.mailbox_delivery)
    }

    async fn enqueue_session_message(
        &self,
        target: &str,
        event: &mj_core::mailbox::MailboxEvent,
        event_key: &str,
        unpark: bool,
        peer_request_id: Option<&str>,
    ) -> Result<bool> {
        let peer_request_id = peer_request_id.map(str::to_owned);
        let peer_bypass = peer_request_id.is_some();
        let event_json = serde_json::to_string(event)?;
        let event_key = event_key.to_owned();
        let target = target.to_owned();
        let admission =
            mj_controller::upgrade::activity_unless_draining("session message outbox write")?;
        let recipient = target.clone();
        let enqueued = blocking("enqueue session message", move || {
            let _admission = admission;
            match peer_request_id {
                Some(request_id) => mj_controller::database::enqueue_peer_mailbox_event(
                    &event_key,
                    &target,
                    &event_json,
                    true,
                    unpark,
                    &request_id,
                ),
                None => mj_controller::database::enqueue_mailbox_event(
                    &event_key,
                    &target,
                    &event_json,
                    true,
                    unpark,
                ),
            }
        })
        .await?;
        anyhow::ensure!(
            peer_bypass || enqueued != mj_controller::database::Enqueued::TargetGone,
            "session {recipient} no longer exists, so the message was not delivered"
        );
        Ok(enqueued == mj_controller::database::Enqueued::TargetGone)
    }

    /// Queue `event` when `target` cannot take it yet. `None` means deliver now.
    /// Existing startup receipts are checked before routing in
    /// `deliver_session_message`; this handles the remaining new-step race.
    async fn queue_session_message_until_startup(
        &self,
        target: &str,
        target_state: SessionState,
        request_id: &str,
        command_id: &str,
        event: &mj_core::mailbox::MailboxEvent,
    ) -> Result<Option<crate::server::api::SessionMessageResponse>> {
        let (sender_id, message_text) = session_message_identity(event)?;
        let eligible = matches!(
            target_state,
            SessionState::Provisioning
                | SessionState::Running
                | SessionState::Disconnected
                | SessionState::Checkpointing
        );
        if !eligible {
            return Ok(None);
        }
        let (group_id, status) = self.exports.startup_context(target.to_owned()).await?;
        let target_id = target.to_owned();
        let in_progress = blocking("read startup queue", move || {
            Ok(
                mj_controller::database::next_startup_delivery(&target_id)?.is_some_and(|step| {
                    matches!(step.phase.as_str(), "pending" | "delivering" | "accepted")
                }),
            )
        })
        .await?;
        let pending = matches!(status, Some(crate::server::api::StartStatus::Pending));
        let provisioning = target_state == SessionState::Provisioning;
        let actor_missing = !(provisioning || pending || in_progress)
            && self.sessions.session(target.to_owned()).await.is_err();
        if !(provisioning || pending || in_progress || actor_missing) {
            return Ok(None);
        }
        // A sticky failed startup must not block a later message once the
        // session can take work. Only a message queued behind a still-pending
        // group remembers that group, and only that group can retire it.
        let waited_on_group = pending.then_some(group_id).flatten();
        let message = crate::daemon::startup_followup::QueuedSessionMessage {
            request_id: request_id.to_owned(),
            sender_id: sender_id.to_owned(),
            sender_title: session_message_title(event)?,
            text: message_text.to_owned(),
            created_at_ms: event.created_at_ms,
            waited_on_group,
        };
        let queued = queued_session_message_response(target.to_owned());
        match Arc::clone(&self.exports)
            .queue_startup_session_message(target.to_owned(), message)
            .await
        {
            Ok(()) => Ok(Some(queued)),
            Err(error) if error.is::<mj_client::daemon::StartupPromptIdentityConflict>() => self
                .session_message_startup_receipt(target, command_id, sender_id, message_text)
                .await?
                .context("startup command ID was reused with a different payload")
                .map(Some),
            Err(error) => Err(error),
        }
    }

    /// What a retry of `command_id` should answer. `None` when no step exists.
    async fn session_message_startup_receipt(
        &self,
        target: &str,
        command_id: &str,
        sender_id: &str,
        message_text: &str,
    ) -> Result<Option<crate::server::api::SessionMessageResponse>> {
        let command_id = command_id.to_owned();
        let existing = blocking("read session-message startup step", move || {
            mj_controller::database::load_startup_delivery(&command_id)
        })
        .await?;
        let Some(existing) = existing else {
            return Ok(None);
        };
        if existing.session_id != target {
            return Err(session_message_identity_conflict());
        }
        let stored: crate::daemon::StartupStep = serde_json::from_str(&existing.step_json)
            .context("stored session message could not be read")?;
        let crate::daemon::StartupStep::SessionMessage {
            sender_id: stored_sender,
            text,
            ..
        } = &stored
        else {
            return Err(session_message_identity_conflict());
        };
        if stored_sender != sender_id || text != message_text {
            return Err(session_message_identity_conflict());
        }
        match existing.phase.as_str() {
            "failed" | "rejecting" => bail!(
                "{}",
                existing
                    .error
                    .unwrap_or_else(|| "the message was not delivered".to_owned())
            ),
            "pending" | "delivering" | "accepted" | "cancelling" => {
                Ok(Some(queued_session_message_response(target.to_owned())))
            }
            "done" | "dismissed" => {
                bail!("the message was already settled but its delivery receipt is missing")
            }
            other => bail!("session message is in an unknown startup phase {other}"),
        }
    }

    /// The parent's messages to its children and what became of them. The
    /// mailbox's part comes from the store. The part kept in the parent's
    /// worker queue is unknown while the parent has no session actor or its
    /// actor has no snapshot yet; see [`InputProgress::queue_known`].
    pub(super) async fn subagent_input_progress(&self, parent: &str) -> Result<InputProgress> {
        let snapshot = self.subagent_queue_snapshot(parent).await?;
        self.input_progress_with_mailbox(parent, snapshot.as_ref())
            .await
    }

    pub(super) async fn subagent_queue_snapshot(
        &self,
        parent: &str,
    ) -> Result<Option<mj_core::state::ManagedSessionSnapshot>> {
        let snapshot = self
            .session_handle(parent.to_owned())
            .await?
            .and_then(|handle| handle.view().snapshot);
        if let Some(error) = snapshot
            .as_ref()
            .and_then(|snapshot| snapshot.subagent_queue_error.as_ref())
        {
            if error == mj_core::state::DELEGATION_QUEUE_CONNECTING {
                return Err(DelegationQueueConnecting.into());
            }
            anyhow::bail!("{error}");
        }
        Ok(snapshot)
    }

    pub(super) async fn input_progress_with_mailbox(
        &self,
        parent: &str,
        snapshot: Option<&mj_core::state::ManagedSessionSnapshot>,
    ) -> Result<InputProgress> {
        // The snapshot that scheduled these tools includes preceding requests.
        // The actor publishes completion updates; forcing a sync here would
        // race the lease used to deliver those very completions.
        let mut progress = snapshot
            .map(InputProgress::from_snapshot)
            .unwrap_or_default();
        let parent = parent.to_owned();
        let (messages, projected) = blocking("read sub-agent mailbox delivery status", move || {
            let messages = mj_controller::database::subagent_mailbox_messages(&parent)?;
            let children = mj_controller::database::list_subagent_ids(&parent)?;
            let projected = children
                .into_iter()
                .map(|child| {
                    Ok((
                        child.clone(),
                        mj_controller::database::projected_mailbox_deliveries(&child)?,
                    ))
                })
                .collect::<Result<BTreeMap<_, _>>>()?;
            Ok((messages, projected))
        })
        .await?;
        progress.add_mailbox_messages(messages, projected);
        Ok(progress)
    }

    pub(super) async fn deliver_subagent_input(
        &self,
        child: &str,
        message: &str,
        request: &SubagentToolRequest,
        peer_accepted: impl Into<mj_core::mailbox::delivery_machine::PeerEvidence>,
    ) -> Result<SubagentInputDelivery> {
        let peer_accepted = peer_accepted.into();
        let peer_bypass =
            mj_core::mailbox::delivery_machine::peer_bypasses_admission(peer_accepted);
        let picked_up = tokio::time::Instant::now();
        if peer_bypass {
            let event_key = mj_core::mailbox::parent_message_event_key(&request.request_id);
            let gone = self
                .enqueue_parent_message(
                    child,
                    message,
                    request,
                    &event_key,
                    Some(&request.request_id),
                )
                .await?;
            return Ok(if gone {
                SubagentInputDelivery::MailboxUncertain
            } else {
                SubagentInputDelivery::Mailbox
            });
        }
        let record = self
            .exports
            .session_record(child)
            .context("child session no longer exists")?;
        ensure!(
            !self.exports.close_is_requested(child),
            "child session is closing; queued message was not delivered"
        );
        if let Some(StartStatus::Failed { message }) =
            self.exports.startup_status(child.to_owned()).await?
        {
            bail!("child startup failed: {message}");
        }
        if let Err(error) = ensure_subagent_child_can_receive_work(&record, "message") {
            return Err(parent_unsealed_move_guidance(child, error).await);
        }

        let event_key = mj_core::mailbox::parent_message_event_key(&request.request_id);
        // Retries keep the first durable route even after config or worker changes.
        let mailbox_route_exists = {
            let event_key = event_key.clone();
            blocking("check existing parent-message route", move || {
                mj_controller::database::mailbox_event_exists(&event_key)
            })
            .await?
        };
        if mj_core::mailbox::delivery_machine::message_route(
            mailbox_route_exists,
            peer_accepted.mailbox,
            false,
            None,
        ) == mj_core::mailbox::delivery_machine::MessageRoute::Mailbox
        {
            self.enqueue_parent_message(child, message, request, &event_key, None)
                .await?;
            return Ok(SubagentInputDelivery::Mailbox);
        }

        let command_id =
            mj_core::continuation::GeneratedPrompt::subagent_input_id(&request.request_id);
        // A prior accepted turn fixes the route before checking the current
        // worker protocol.
        let prior_turn = prompt_acceptance(child, &command_id).await?;
        if let (mj_core::mailbox::delivery_machine::MessageRoute::Turn, Some(ordinal)) = (
            mj_core::mailbox::delivery_machine::message_route(
                false,
                false,
                prior_turn.is_some(),
                None,
            ),
            prior_turn,
        ) {
            return Ok(SubagentInputDelivery::Turn { ordinal });
        }

        // A known mailbox-capable worker can accept the durable outbox now.
        // When the worker is absent, wait for readiness before deciding
        // whether the resumed worker needs the legacy prompt route.
        let route = self.sessions.parent_message_route(child.to_owned()).await?;
        let deliver_via_mailbox = parent_message_uses_mailbox(route);
        if deliver_via_mailbox {
            self.enqueue_parent_message(child, message, request, &event_key, None)
                .await?;
            return Ok(SubagentInputDelivery::Mailbox);
        }

        // The window runs from this daemon's first look at the request. The
        // request's own creation stamp is not the start: it comes from the
        // parent's clock, and a request that waited in the durable queue while
        // the daemon was away (#1445) has spent no time with a child yet.
        let deadline = picked_up + START_DEADLINE;
        loop {
            ensure!(
                !self.exports.close_is_requested(child),
                "child session is closing; queued message was not delivered"
            );
            let record = self
                .exports
                .session_record(child)
                .context("child session no longer exists")?;
            // A child whose startup failed is recorded as failed too; the
            // startup's own cause is the answer either way.
            let start = self.start_status(child.to_owned()).await?;
            if let Some(StartStatus::Failed { message }) = &start {
                bail!("child startup failed: {message}");
            }
            if let Err(error) = ensure_subagent_child_can_receive_work(&record, "message") {
                return Err(parent_unsealed_move_guidance(child, error).await);
            }
            ensure!(
                tokio::time::Instant::now() < deadline,
                "child was not ready for queued message within 30 minutes"
            );
            if matches!(start, Some(StartStatus::Pending)) {
                tokio::time::sleep(INPUT_POLL).await;
                continue;
            }
            if mj_controller::upgrade::is_draining() {
                tokio::time::sleep(Duration::from_millis(250)).await;
                continue;
            }
            if record.state == SessionState::Parked || self.exports.subagent_park_running(child) {
                match self.unpark_child(child).await {
                    Err(error)
                        if mj_core::refusal::Refusal::of(&error).is_some_and(|refusal| {
                            refusal.code() == Some(mj_controller::upgrade::HANDOFF_REFUSAL_CODE)
                        }) =>
                    {
                        tracing::debug!(child, %error, "child wake admission deferred; retaining queued input");
                        tokio::time::sleep(Duration::from_millis(250)).await;
                    }
                    // The wake was accepted and the child is starting under
                    // its durable boot intent; slow readiness is not a failed
                    // delivery. Wait for it within the delivery deadline. A
                    // reattach can fail at once, so pause before asking again
                    // rather than restarting the worker in a tight loop.
                    Err(error) if error.downcast_ref::<super::WakeNotReady>().is_some() => {
                        tracing::debug!(child, %error, "accepted child wake is not ready yet; retaining queued input");
                        tokio::time::sleep(INPUT_POLL).await;
                    }
                    result => {
                        result?;
                    }
                }
                continue;
            }
            let Some(mut handle) = self.session_handle(child.to_owned()).await? else {
                tokio::time::sleep(Duration::from_millis(250)).await;
                continue;
            };
            let view = handle.view();
            if let Some(ViewError::TargetMissing(detail)) = view.error {
                bail!("child lost its target: {detail}");
            }
            if !view.connected
                || !view
                    .snapshot
                    .as_ref()
                    .is_some_and(|s| s.operational.native_session_is_ready())
            {
                if let Ok(Err(error)) = tokio::time::timeout(START_POLL, handle.changed()).await {
                    tracing::debug!(child, %error, "reacquiring child actor while input is queued");
                    tokio::time::sleep(Duration::from_millis(100)).await;
                }
                continue;
            }
            let Ok(_submission) =
                mj_controller::upgrade::activity_unless_draining("subagent input delivery")
            else {
                continue;
            };
            // Synchronization materializes every accepted prompt before we
            // decide whether this request still needs a relay submission.
            if let Err(error) = handle.sync_now().await {
                if matches!(
                    handle.view().error,
                    Some(ViewError::ProjectionIntegrity(_) | ViewError::TargetMissing(_))
                ) {
                    return Err(error);
                }
                // Sync has no delivery side effect. A park may reserve the
                // actor after our view was read; wait for its new owner.
                tracing::debug!(child, %error, "child not available for queued input yet");
                drop(_submission);
                tokio::time::sleep(Duration::from_millis(100)).await;
                continue;
            }
            let prior_turn = prompt_acceptance(child, &command_id).await?;
            if let (mj_core::mailbox::delivery_machine::MessageRoute::Turn, Some(ordinal)) = (
                mj_core::mailbox::delivery_machine::message_route(
                    false,
                    false,
                    prior_turn.is_some(),
                    None,
                ),
                prior_turn,
            ) {
                return Ok(SubagentInputDelivery::Turn { ordinal });
            }
            let route = self.sessions.parent_message_route(child.to_owned()).await?;
            if parent_message_uses_mailbox(route) {
                drop(_submission);
                match self
                    .enqueue_parent_message(child, message, request, &event_key, None)
                    .await
                {
                    Err(error)
                        if mj_core::refusal::Refusal::of(&error).is_some_and(|refusal| {
                            refusal.code() == Some(mj_controller::upgrade::HANDOFF_REFUSAL_CODE)
                        }) =>
                    {
                        tokio::time::sleep(Duration::from_millis(250)).await;
                        continue;
                    }
                    result => {
                        result?;
                    }
                }
                return Ok(SubagentInputDelivery::Mailbox);
            }
            ensure!(
                !self.exports.close_is_requested(child),
                "child session is closing; queued message was not delivered"
            );
            let prior_ordinal = handle
                .view()
                .snapshot
                .as_ref()
                .map_or(0, |snapshot| snapshot.materialized.applied_event_ordinal);
            let result = handle
                .submit(
                    command_id.clone(),
                    RelayCommand::Prompt {
                        prompt: vec![ContentBlock::Text(TextContent::new(message))],
                    },
                )
                .await;
            match result {
                Ok(ordinal) => {
                    if ordinal > prior_ordinal {
                        self.exports.record_supervisor_checkin(child);
                    }
                    return Ok(SubagentInputDelivery::Turn { ordinal });
                }
                Err(error)
                    if error
                        .downcast_ref::<mj_client::session::DeliveryUnconfirmed>()
                        .is_some() =>
                {
                    // Never treat a missing acknowledgement as permission to
                    // make a new prompt. Expose the uncertainty to the parent.
                    return Err(error.context(
                        "input delivery is unconfirmed; do not resend without checking the child",
                    ));
                }
                Err(error) => {
                    if self
                        .exports
                        .session_record(child)
                        .is_some_and(|r| r.state == SessionState::Parked)
                        || self.exports.subagent_park_running(child)
                    {
                        // The existing park admission explicitly refused the
                        // command. Re-enter readiness with the same identity.
                        drop(_submission);
                        tokio::time::sleep(Duration::from_millis(100)).await;
                        continue;
                    }
                    return Err(error);
                }
            }
        }
    }

    async fn enqueue_parent_message(
        &self,
        child: &str,
        message: &str,
        request: &SubagentToolRequest,
        event_key: &str,
        peer_request_id: Option<&str>,
    ) -> Result<bool> {
        let peer_request_id = peer_request_id.map(str::to_owned);
        let peer_bypass = peer_request_id.is_some();
        let event = mj_core::mailbox::MailboxEvent {
            key: event_key.to_owned(),
            source: "parent".into(),
            wake: true,
            created_at_ms: request.created_at_ms.max(0) as u64,
            body: mj_core::mailbox::MailboxEventBody::ParentMessage {
                text: message.to_owned(),
            },
        };
        let event_json = serde_json::to_string(&event).map_err(|error| InputDeliveryFailure {
            via: "mailbox",
            source: error.into(),
        })?;
        let event_key = event_key.to_owned();
        let target = child.to_owned();
        let admission = mj_controller::upgrade::activity_unless_draining(
            "subagent parent-message outbox write",
        )
        .map_err(|source| InputDeliveryFailure {
            via: "mailbox",
            source,
        })?;
        let recipient = target.clone();
        let enqueued = blocking("enqueue parent message for child", move || {
            let _admission = admission;
            match peer_request_id {
                Some(request_id) => mj_controller::database::enqueue_peer_mailbox_event(
                    &event_key,
                    &target,
                    &event_json,
                    true,
                    true,
                    &request_id,
                ),
                None => mj_controller::database::enqueue_mailbox_event(
                    &event_key,
                    &target,
                    &event_json,
                    true,
                    true,
                ),
            }
        })
        .await
        .map_err(|source| InputDeliveryFailure {
            via: "mailbox",
            source,
        })?;
        if !peer_bypass && enqueued == mj_controller::database::Enqueued::TargetGone {
            return Err(InputDeliveryFailure {
                via: "mailbox",
                source: anyhow::anyhow!(
                    "session {recipient} no longer exists, so the message was not delivered"
                ),
            }
            .into());
        }
        if enqueued == mj_controller::database::Enqueued::Inserted {
            self.exports.record_supervisor_checkin(child);
        }
        Ok(enqueued == mj_controller::database::Enqueued::TargetGone)
    }
}

fn parent_message_uses_mailbox(route: mj_client::session::ParentMessageRoute) -> bool {
    let supported = match route {
        // Launch registration owns a worker built for this daemon.
        mj_client::session::ParentMessageRoute::Starting => Some(true),
        mj_client::session::ParentMessageRoute::Published(protocol) => protocol.map(|protocol| {
            mj_controller::mailbox_outbox::trusted_parent_message_protocol_error(Some(protocol))
                .is_none()
        }),
        mj_client::session::ParentMessageRoute::Unmanaged => None,
    };
    mj_core::mailbox::delivery_machine::message_route(false, false, false, supported)
        == mj_core::mailbox::delivery_machine::MessageRoute::Mailbox
}

pub(super) fn mailbox_delivery_note(
    delivery: Option<&mj_core::mailbox::MailboxDeliveryMode>,
) -> Option<String> {
    mj_core::mailbox::mailbox_delivery_note(delivery.copied())
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(in crate::server_runtime) enum TargetResolutionScope<'a> {
    Human,
    AgentPeer,
    AgentChild { owner: &'a str },
}

fn session_id_matches(id: &str, requested: &str) -> bool {
    id == requested
        || (requested.bytes().all(|byte| byte.is_ascii_hexdigit())
            && id.bytes().all(|byte| byte.is_ascii_hexdigit())
            && id
                .get(..requested.len())
                .is_some_and(|value| value.eq_ignore_ascii_case(requested)))
}

/// Resolve a target within the caller's visibility and authorization scope.
pub(super) fn resolve_session_target(
    state: &mj_core::state::State,
    scope: TargetResolutionScope<'_>,
    requested_id: &str,
) -> Result<String> {
    if state.sessions.contains_key(requested_id) {
        if scope != TargetResolutionScope::Human
            && state
                .subagents
                .get(requested_id)
                .is_some_and(|relation| relation.kind.is_hidden_from_agents())
        {
            return Err(mj_core::refusal::Refusal::unusable(format!(
                "target session {requested_id} does not exist or was destroyed"
            ))
            .into());
        }
        return Ok(requested_id.to_owned());
    }

    if requested_id.len() < MIN_SESSION_ID_PREFIX_LENGTH {
        return Err(mj_core::refusal::Refusal::unusable(format!(
            "session id must be a full id or a prefix of at least {MIN_SESSION_ID_PREFIX_LENGTH} hexadecimal characters"
        ))
        .into());
    }

    let is_hex_prefix = requested_id.bytes().all(|byte| byte.is_ascii_hexdigit());
    let mut permitted_matches = Vec::new();
    let mut refused_matches = Vec::new();
    if is_hex_prefix {
        for (id, record) in &state.sessions {
            if !session_id_matches(id, requested_id) {
                continue;
            }

            if scope != TargetResolutionScope::Human
                && state
                    .subagents
                    .get(id)
                    .is_some_and(|relation| relation.kind.is_hidden_from_agents())
            {
                continue;
            }
            if let TargetResolutionScope::AgentChild { owner } = scope {
                let is_subagent = state.is_subagent_session(id);
                let is_own_child = state
                    .subagents
                    .get(id)
                    .is_some_and(|relation| relation.parent_session_id == owner);
                if is_subagent && !is_own_child {
                    refused_matches.push((id.as_str(), record, "foreign_subagent"));
                    continue;
                }
                if !is_subagent && id == owner {
                    refused_matches.push((id.as_str(), record, "self"));
                    continue;
                }
            }
            permitted_matches.push((id.as_str(), record));
        }
    }

    match permitted_matches.as_slice() {
        [(id, _)] => Ok((*id).to_owned()),
        [] if refused_matches.len() == 1 => match refused_matches[0].2 {
            "self" => Err(mj_core::refusal::Refusal::unusable(
                "a session cannot send a message to itself",
            )
            .into()),
            "foreign_subagent" => Err(mj_core::refusal::Refusal::unusable(
                "a session cannot message another session's sub-agent",
            )
            .into()),
            _ => unreachable!("all refused prefix matches have a refusal kind"),
        },
        [] => Err(mj_core::refusal::Refusal::unusable(format!(
            "target session {requested_id} does not exist or was destroyed"
        ))
        .into()),
        _ => {
            let candidates = permitted_matches
                .iter()
                .map(|(id, record)| format!("{id} ({:?})", record.message_name()))
                .collect::<Vec<_>>()
                .join(", ");
            Err(mj_core::refusal::Refusal::unusable(format!(
                "session id prefix {requested_id:?} is ambiguous; matching sessions: {candidates}"
            ))
            .into())
        }
    }
}

fn queued_session_message_response(
    session_id: String,
) -> crate::server::api::SessionMessageResponse {
    crate::server::api::SessionMessageResponse {
        session_id,
        via: "queued".into(),
        note: Some(QUEUED_UNTIL_STARTUP_NOTE.into()),
        mailbox_delivery: None,
        turn_id: None,
        managed_child: false,
        event_key: None,
        uncertain_reason: None,
    }
}

fn session_message_identity_conflict() -> anyhow::Error {
    anyhow::Error::new(mj_client::daemon::StartupPromptIdentityConflict)
}

fn session_message_identity(event: &mj_core::mailbox::MailboxEvent) -> Result<(&str, &str)> {
    match &event.body {
        mj_core::mailbox::MailboxEventBody::SessionMessage {
            from: mj_core::mailbox::Sender::Session { id, .. },
            text,
        } => Ok((id.as_str(), text.as_str())),
        _ => bail!("session message is missing its sender"),
    }
}

fn session_message_title(event: &mj_core::mailbox::MailboxEvent) -> Result<String> {
    match &event.body {
        mj_core::mailbox::MailboxEventBody::SessionMessage {
            from: mj_core::mailbox::Sender::Session { title, .. },
            ..
        } => Ok(title.clone()),
        _ => bail!("session message is missing its sender"),
    }
}

async fn prompt_acceptance(child: &str, command: &str) -> Result<Option<u64>> {
    let child = child.to_owned();
    let command = command.to_owned();
    blocking("reconcile sub-agent input", move || {
        mj_controller::database::load_prompt_acceptance(&child, &command)
    })
    .await
}

#[derive(Default)]
pub(super) struct InputProgress {
    pending: BTreeMap<String, Vec<String>>,
    deliveries: BTreeMap<String, Vec<serde_json::Value>>,
    /// See [`Self::queue_known`]. The default is unknown.
    queue_known: bool,
}

impl InputProgress {
    pub(super) fn from_snapshot(snapshot: &mj_core::state::ManagedSessionSnapshot) -> Self {
        let mut progress = Self {
            queue_known: true,
            ..Self::default()
        };
        let mut requests = snapshot.subagent_requests.iter().collect::<Vec<_>>();
        requests.sort_by_key(|r| (r.created_at_ms, &r.request_id));
        for request in requests {
            match &request.action {
                SubagentToolAction::SendInput {
                    child_session_id, ..
                }
                | SubagentToolAction::SendMessage {
                    child_session_id, ..
                } => progress
                    .pending
                    .entry(child_session_id.clone())
                    .or_default()
                    .push(request.request_id.clone()),
                _ => {}
            }
        }
        for result in snapshot.subagent_completions.iter() {
            let Some(mut value) = result.input_delivery.clone() else {
                continue;
            };
            let Some(child) = value
                .get("child_session_id")
                .and_then(|v| v.as_str())
                .map(str::to_owned)
            else {
                continue;
            };
            // These fields distinguish message results from spawn/close/wait.
            if value.get("created_at_ms").is_none() || value.get("status").is_none() {
                continue;
            }
            value["request_id"] = result.request_id.clone().into();
            let via = value
                .get("via")
                .and_then(serde_json::Value::as_str)
                .map(str::to_owned)
                .unwrap_or_else(|| {
                    if value["kind"] == "message" {
                        "mailbox".to_owned()
                    } else {
                        "turn".to_owned()
                    }
                });
            value["via"] = via.clone().into();
            // A historical completion cannot prove semantic mailbox delivery.
            if via == "mailbox" {
                if value.get("event_key").is_none() {
                    value["event_key"] = format!("subagent-message-{}", result.request_id).into();
                }
                if value["status"] != "failed" {
                    value["status"] = "unknown".into();
                }
            }
            progress.deliveries.entry(child).or_default().push(value);
        }
        progress.sort_deliveries();
        progress
    }

    pub(super) fn add_mailbox_messages(
        &mut self,
        messages: Vec<mj_controller::database::SubagentMailboxMessage>,
        projected: BTreeMap<String, Vec<mj_controller::database::ProjectedMailboxDelivery>>,
    ) {
        let mut timestamps = BTreeMap::new();
        for row in messages {
            if let Ok(event) =
                serde_json::from_str::<mj_core::mailbox::MailboxEvent>(&row.event_json)
            {
                timestamps.insert((row.target_session_id, row.event_key), event.created_at_ms);
            }
        }
        for (child, deliveries) in projected {
            for delivery in deliveries
                .into_iter()
                .filter(|delivery| delivery.from_parent || delivery.sender_session_id.is_some())
            {
                let key = &delivery.event_key;
                let request_id = key.strip_prefix("subagent-message-").unwrap_or(key);
                self.remove_delivery(&child, request_id);
                let status =
                    serde_json::to_value(delivery.status).expect("mailbox status serializes");
                let created_at_ms = delivery
                    .created_at_ms
                    .or_else(|| timestamps.get(&(child.clone(), key.clone())).copied())
                    .unwrap_or(0);
                let mut value = serde_json::json!({"request_id": request_id, "event_key": key, "created_at_ms": created_at_ms, "status":status, "via":"mailbox"});
                if let Some(path) = delivery.delivery_path {
                    value["delivery_path"] = match path {
                        mj_core::storage::ProjectedMailboxPath::Wake => "wake",
                        mj_core::storage::ProjectedMailboxPath::Prompt => "prompt",
                        mj_core::storage::ProjectedMailboxPath::ToolHook => "tool_hook",
                        mj_core::storage::ProjectedMailboxPath::Steering => "steering",
                    }
                    .into();
                }
                if let Some(command) = delivery.carrier_command_id {
                    value["command_id"] = command.into();
                }
                if let Some(ordinal) = delivery.accepted_ordinal {
                    value["accepted_ordinal"] = ordinal.into();
                }
                if let Some(reason) = delivery.reason {
                    value["error"] = reason.into();
                }
                if delivery.status == mj_core::storage::ProjectedMailboxStatus::Queued {
                    self.pending
                        .entry(child.clone())
                        .or_default()
                        .push(request_id.to_owned());
                } else if let Some(pending) = self.pending.get_mut(&child) {
                    pending.retain(|id| id != request_id);
                }
                self.deliveries
                    .entry(child.clone())
                    .or_default()
                    .push(value);
            }
        }
        for pending in self.pending.values_mut() {
            pending.sort();
            pending.dedup();
        }
        self.pending.retain(|_, pending| !pending.is_empty());
        self.sort_deliveries();
    }

    fn remove_delivery(&mut self, child: &str, request_id: &str) {
        if let Some(deliveries) = self.deliveries.get_mut(child) {
            deliveries.retain(|delivery| delivery["request_id"] != request_id);
        }
    }

    fn sort_deliveries(&mut self) {
        for deliveries in self.deliveries.values_mut() {
            deliveries.sort_by(|a, b| {
                (a["created_at_ms"].as_i64(), a["request_id"].as_str())
                    .cmp(&(b["created_at_ms"].as_i64(), b["request_id"].as_str()))
            });
        }
    }

    /// The child's state with queued messages taken into account. A message
    /// that is queued for a child that can take it means the child is about
    /// to run, whatever its last turn said. Nothing else changes the state: a
    /// delivery that failed is a fact about the message (see
    /// [`Self::failed_deliveries`]), not about the child, whose record
    /// alone says whether it can be given work (#1381).
    pub fn status(
        &self,
        child: &str,
        record: Option<&mj_core::state::SessionRecord>,
        current: (String, Option<String>, bool),
    ) -> (String, Option<String>, bool) {
        // `stopping` is how `subagent_status` reports an accepted close while
        // the record is still `Running`; a queued message cannot run then.
        if matches!(current.0.as_str(), "stopping" | "stopped")
            || !record.is_some_and(|record| record.state.can_receive_child_work())
        {
            return current;
        }
        if self
            .pending
            .get(child)
            .is_some_and(|requests| !requests.is_empty())
        {
            return ("running".into(), None, false);
        }
        current
    }

    /// Whether the parent's worker queue was read: the messages still queued
    /// in it and the outcome of every delivery made through it. It is not
    /// read while the parent has no session actor, or its actor has no
    /// snapshot yet, and then this progress holds only the mailbox's part.
    /// Unknown is not empty: a failure in the unread queue is not absent.
    pub fn queue_known(&self) -> bool {
        self.queue_known
    }

    /// Every message delivery to the child that failed, oldest first. A
    /// delivery that succeeded later does not undo one that failed: the work
    /// in the failed message is still lost, so each one is news (#1459).
    pub fn failed_deliveries(&self, child: &str) -> impl Iterator<Item = FailedDelivery<'_>> {
        self.deliveries
            .get(child)
            .into_iter()
            .flatten()
            .filter(|delivery| {
                delivery["status"] == "failed"
                    && !(delivery["via"] == "mailbox"
                        && delivery
                            .get("delivery_path")
                            .and_then(serde_json::Value::as_str)
                            .is_some())
            })
            .map(|delivery| FailedDelivery {
                request_id: delivery["request_id"].as_str().unwrap_or_default(),
                error: delivery["error"].as_str().unwrap_or("delivery failed"),
                delivery,
            })
    }

    pub fn annotate(&self, child: &str, entry: &mut serde_json::Value) {
        self.annotate_pending(child, entry);
        if let Some(deliveries) = self.deliveries.get(child) {
            let deliveries = serde_json::json!(deliveries);
            entry["message_deliveries"] = deliveries.clone();
            // Earlier parents already consume these field names.
            entry["input_deliveries"] = deliveries;
        }
    }

    pub fn annotate_pending(&self, child: &str, entry: &mut serde_json::Value) {
        if let Some(pending) = self.pending.get(child) {
            let pending = serde_json::json!(pending);
            entry["pending_messages"] = pending.clone();
            // Earlier parents already consume these field names.
            entry["pending_inputs"] = pending;
        }
    }
}

/// One failed message delivery, as `list_agents` shows it.
pub(super) struct FailedDelivery<'a> {
    pub request_id: &'a str,
    pub error: &'a str,
    pub delivery: &'a serde_json::Value,
}

#[cfg(test)]
mod tests {
    use super::*;

    // Hard-won: 60adf13fe: a queued message turned a child whose close was running back to "running".
    #[test]
    fn a_queued_message_does_not_hide_a_running_close() {
        let mut record = mj_controller::controller::test_support::checkpoint_test_session("child");
        record.state = SessionState::Running;
        let progress = InputProgress {
            pending: BTreeMap::from([("child".to_owned(), vec!["message-1".to_owned()])]),
            deliveries: BTreeMap::new(),
            queue_known: true,
        };
        assert_eq!(
            progress.status("child", Some(&record), ("stopping".into(), None, false)),
            ("stopping".into(), None, false)
        );
        assert_eq!(
            progress.status("child", Some(&record), ("completed".into(), None, true)),
            ("running".into(), None, false),
            "a child that can take the queued message is about to run"
        );
    }
    #[test]
    fn mailbox_projection_reports_each_status_and_path_without_stale_delivery() {
        use mj_core::storage::{ProjectedMailboxPath as Path, ProjectedMailboxStatus as Status};
        let mut progress = InputProgress::default();
        progress.deliveries.insert(
            "child".into(),
            vec![serde_json::json!({"request_id":"unknown","status":"delivered","via":"mailbox"})],
        );
        let make = |key: &str, status, path| mj_controller::database::ProjectedMailboxDelivery {
            event_key: format!("subagent-message-{key}"),
            created_at_ms: None,
            sender_session_id: None,
            from_parent: true,
            delivery_path: path,
            status,
            carrier_command_id: None,
            accepted_ordinal: None,
            reason: (status == Status::Failed).then(|| "transport failed".into()),
        };
        let deliveries = vec![
            make("queued", Status::Queued, None),
            make("accepted", Status::Accepted, None),
            make("sent", Status::Sent, Some(Path::Wake)),
            make("ack", Status::Acknowledged, Some(Path::ToolHook)),
            make("steering", Status::Acknowledged, Some(Path::Steering)),
            make("unanswered", Status::Unanswered, Some(Path::Prompt)),
            make("failed", Status::Failed, None),
            make("carrier-failed", Status::Failed, Some(Path::Wake)),
            make("unknown", Status::Unknown, None),
        ];
        progress.add_mailbox_messages(Vec::new(), BTreeMap::from([("child".into(), deliveries)]));
        let mut value = serde_json::json!({});
        progress.annotate("child", &mut value);
        let values = value["message_deliveries"].as_array().unwrap();
        for (request, status) in [
            ("queued", "queued"),
            ("accepted", "accepted"),
            ("sent", "sent"),
            ("ack", "acknowledged"),
            ("steering", "acknowledged"),
            ("unanswered", "unanswered"),
            ("failed", "failed"),
            ("unknown", "unknown"),
        ] {
            let item = values.iter().find(|v| v["request_id"] == request).unwrap();
            assert_eq!(item["status"], status);
            assert_eq!(item["event_key"], format!("subagent-message-{request}"));
        }
        assert_eq!(
            values.iter().find(|v| v["request_id"] == "ack").unwrap()["delivery_path"],
            "tool_hook"
        );
        assert_eq!(
            values
                .iter()
                .find(|v| v["request_id"] == "steering")
                .unwrap()["delivery_path"],
            "steering"
        );
        assert_eq!(
            progress
                .failed_deliveries("child")
                .map(|d| d.request_id)
                .collect::<Vec<_>>(),
            ["failed"]
        );
    }

    #[test]
    fn older_parent_and_peer_deliveries_keep_outbox_timestamps_and_order() {
        use mj_core::mailbox::{MailboxEvent, MailboxEventBody, Sender};
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("store.sqlite3");
        let child = mj_controller::controller::test_support::checkpoint_test_session("child");
        mj_controller::database::save_session_to(&path, &child).unwrap();
        let conn = rusqlite::Connection::open(&path).unwrap();
        let mut recent = Vec::new();
        for index in 0..66 {
            let parent = index != 1;
            let event = MailboxEvent {
                key: if parent {
                    format!("subagent-message-{index:02}")
                } else {
                    "peer-message".into()
                },
                source: "fixture".into(),
                wake: true,
                created_at_ms: match index {
                    0 => 100,
                    1 => 250,
                    _ => 300 + index,
                },
                body: if parent {
                    MailboxEventBody::ParentMessage {
                        text: "parent".into(),
                    }
                } else {
                    MailboxEventBody::SessionMessage {
                        from: Sender::Session {
                            id: "peer".into(),
                            title: "Peer".into(),
                        },
                        text: "peer".into(),
                    }
                },
            };
            let json = serde_json::to_string(&event).unwrap();
            conn.execute("INSERT INTO mailbox_outbox(event_key,target_session_id,event_json,wake,created_at) VALUES (?1,'child',?2,1,?3)", rusqlite::params![event.key,json,format!("{index:02}")]).unwrap();
            if index < 2 {
                conn.execute("INSERT INTO mailbox_delivery_state(session_id,event_key,updated_at_ms) VALUES ('child',?1,1)", [&event.key]).unwrap();
            } else {
                recent.push(mj_controller::database::SubagentMailboxMessage {
                    event_key: event.key,
                    target_session_id: "child".into(),
                    event_json: json,
                    accepted: false,
                    failure: None,
                    accepted_command_id: None,
                    accepted_ordinal: None,
                });
            }
        }
        assert_eq!(recent.len(), 64);
        let projected =
            mj_controller::database::load_projected_mailbox_deliveries(&conn, "child").unwrap();
        let mut progress = InputProgress::default();
        progress.add_mailbox_messages(recent, BTreeMap::from([("child".into(), projected)]));
        let mut listed = serde_json::json!({});
        progress.annotate("child", &mut listed);
        let rows = listed["message_deliveries"].as_array().unwrap();
        assert_eq!(rows.len(), 66);
        assert_eq!(rows[0]["event_key"], "subagent-message-00");
        assert_eq!(rows[0]["created_at_ms"], 100);
        assert_eq!(rows[1]["event_key"], "peer-message");
        assert_eq!(rows[1]["created_at_ms"], 250);
        assert_eq!(rows[2]["created_at_ms"], 302);
        assert!(
            rows.windows(2)
                .all(|pair| pair[0]["created_at_ms"].as_u64().unwrap()
                    <= pair[1]["created_at_ms"].as_u64().unwrap())
        );
    }
}
