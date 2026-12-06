use super::*;
use mj_core::guardian::ManualPermissionDecision;

#[cfg(test)]
pub(super) struct TerminalSpawnTestGate {
    pub reached: tokio::sync::oneshot::Sender<()>,
    pub release: tokio::sync::oneshot::Receiver<()>,
}

#[cfg(test)]
pub(super) static TERMINAL_SPAWN_TEST_GATE: std::sync::Mutex<Option<TerminalSpawnTestGate>> =
    std::sync::Mutex::new(None);

/// How long a `session/cancel` may take to settle `session/prompt` before Hel
/// kills the bridge and reloads the native session. A cooperative cancel can
/// flush thinking; this bound is for the case that never acks.
pub(super) const CANCEL_ACK_TIMEOUT: Duration = Duration::from_secs(60);

pub(super) const CANCEL_UNACKED_WARNING: &str =
    "cancel was not acknowledged within 60s; restarting the harness";

/// Give up if a freshly opened session dies this many times in a row before it
/// has lived for [`RAPID_BRIDGE_WINDOW`]. A later crash of a healthy session
/// resets the count.
pub(super) const RAPID_BRIDGE_RESTART_LIMIT: u32 = 3;

pub(super) const RAPID_BRIDGE_WINDOW: Duration = Duration::from_secs(5);

// Tests own their connection registry here; production holds it through process teardown.
#[cfg(test)]
pub(super) async fn drive<T: ConnectTo<Client>>(
    transport: T,
    spec: LaunchSpec,
    requests: &mut mpsc::Receiver<CommandRequest>,
    events: impl Into<crate::runtime_event_channel::RuntimeEventSender> + Send,
    opened: Arc<Mutex<Option<OpenedSession>>>,
    replacing_previous_bridge: bool,
) -> Result<Option<SessionRestart>> {
    let replace_unused_codex_thread = should_replace_unused_codex_thread(&spec);
    drive_bridge(
        transport,
        spec,
        requests,
        events.into(),
        opened,
        BridgeSessionOpen {
            replacing_previous_bridge,
            replace_unused_codex_thread,
            first_replaced_unused_native_session_id: &mut None,
            pending_reload_ack: &mut None,
            mcode_stale_turn_restarted: &mut false,
        },
    )
    .await
}

#[cfg(test)]
pub(super) async fn drive_bridge<T>(
    transport: T,
    spec: LaunchSpec,
    requests: &mut mpsc::Receiver<CommandRequest>,
    events: impl Into<crate::runtime_event_channel::RuntimeEventSender> + Send,
    opened: Arc<Mutex<Option<OpenedSession>>>,
    session_open: BridgeSessionOpen<'_>,
) -> Result<Option<SessionRestart>>
where
    T: ConnectTo<Client>,
{
    let guardian = guardian::Guardian::for_launch(&spec, None);
    let result = drive_with_terminals(
        transport,
        spec,
        requests,
        events.into(),
        opened,
        session_open,
        BridgeOwned {
            terminals: TerminalRegistry::new()?,
            guardian: guardian.clone(),
        },
    )
    .await;
    if let Some(guardian) = guardian {
        guardian.shutdown().await;
    }
    result
}

/// What a bridge's protocol driver uses but `run_bridge` owns, because it
/// must outlive the driver until the bridge's process teardown: the
/// connection's terminals, and the guardian whose reviewer is stopped after
/// the bridge on every exit path.
pub(super) struct BridgeOwned {
    pub(super) terminals: TerminalRegistry,
    pub(super) guardian: Option<Arc<guardian::Guardian>>,
}

pub(super) async fn drive_with_terminals<T>(
    transport: T,
    spec: LaunchSpec,
    requests: &mut mpsc::Receiver<CommandRequest>,
    events: crate::runtime_event_channel::RuntimeEventSender,
    opened: Arc<Mutex<Option<OpenedSession>>>,
    session_open: BridgeSessionOpen<'_>,
    owned: BridgeOwned,
) -> Result<Option<SessionRestart>>
where
    T: ConnectTo<Client>,
{
    let BridgeOwned {
        terminals,
        guardian,
    } = owned;
    // How many updates the agent produced by working, over the whole
    // connection. A turn reads it before and after to learn whether the
    // harness answered the prompt at all (#970).
    let agent_output_count = AgentOutputCount::default();
    let last_agent_message = LastAgentMessage::default();
    let notification_last_agent_message = last_agent_message.clone();
    let grok_usage = grok_usage::Collector::default();
    let grok_notification_usage = grok_usage.clone();
    let grok_notification_events = events.clone();
    let grok_notification_harness = spec.harness;
    let grok_notification_output_count = agent_output_count.clone();
    let notification_events = events.clone();
    let notification_parent_context = spec.turn_context.clone();
    let notification_activity = spec.acp_activity.clone();
    let notification_step_clock = spec.step_clock.clone();
    let notification_agent_output_count = agent_output_count.clone();
    // Codex writes a thread's rollout, and Claude Code a session's transcript,
    // only when a model turn runs, so the evidence is a prompt sent
    // (`session.rs`) or a Claude Code result. Agent output alone
    // is not: the Claude adapter publishes notices as agent text while it
    // answers a configuration request, and no turn runs for them (R4-3).
    let native_session_used = Arc::new(AtomicBool::new(false));
    let claude_sdk_native_session_used = native_session_used.clone();
    // A provider may replay the native transcript as `session/update`
    // notifications while answering `session/load`. Hel already owns that
    // history in its durable relay, so accepting the replay would duplicate
    // every old turn on every restart. State announcements still pass through.
    // New sessions have no old history.
    // `session::accept_live_history` turns them on however the
    // session opens, including a resume that falls back to `session/new`.
    let live_history_enabled = Arc::new(AtomicBool::new(spec.resume_session.is_none()));
    let notification_live_history_enabled = live_history_enabled.clone();
    // Codex can finish dispatching old tool updates after `session/load` has
    // already returned. Track only creations observed after the load boundary,
    // so those delayed updates cannot reintroduce historical tool state into
    // the durable relay. A live tool always announces its creation before its
    // updates on the same ACP connection.
    let live_tool_calls = Arc::new(Mutex::new(BTreeSet::<String>::new()));
    let notification_live_tool_calls = live_tool_calls.clone();
    // What an open tool call spelled out as its content, for the permission
    // form of a harness that sends no `rawInput` (R4-10).
    let tool_content = ToolCallContentInput::default();
    let notification_tool_content = tool_content.clone();
    let permission_tool_content = tool_content;
    let notification_goal = spec.goal_recovery.clone();
    let notification_harness = spec.harness;
    let notification_policy = spec.execution_policy;
    let claude_sdk_events = events.clone();
    let claude_sdk_harness = spec.harness;
    let permission_events = events.clone();
    let permission_parent_context = spec.turn_context.clone();
    let permission_activity = spec.acp_activity.clone();
    let permission_output_count = agent_output_count.clone();
    let permission_step_clock = spec.step_clock.clone();
    let ext_events = events.clone();
    let ext_parent_context = spec.turn_context.clone();
    let ext_activity = spec.acp_activity.clone();
    let ext_output_count = agent_output_count.clone();
    let ext_step_clock = spec.step_clock.clone();
    let ext_harness = spec.harness;
    let elicitation_events = events.clone();
    let pending_elicitations = spec
        .operator_away
        .pending_for_bridge_with_source(spec.verdict.clone(), Some(spec.turn_context.clone()));
    let _pending_bridge_lifetime = pending_elicitations.bridge_lifetime();
    let handler_elicitations = pending_elicitations.clone();
    let permission_elicitations = pending_elicitations.clone();
    // A bridge-local counter alone repeats after reload (and worker restart).
    // Use the same unique identity source as sessions, keeping the namespace.
    let bridge_elicitation_id = mj_core::state::new_session_id()?;
    let permission_id_prefix = format!("{TOOL_PERMISSION_ID_PREFIX}{bridge_elicitation_id}-");
    let permission_review_ids = Arc::new(AtomicU64::new(1));
    let ext_review_ids = Arc::new(AtomicU64::new(1));
    let session_elicitations = pending_elicitations.clone();
    let next_elicitation_id = Arc::new(AtomicU64::new(1));
    let managed_subagent = spec.managed_subagent;
    let permission_policy = spec.execution_policy;
    let permission_enforcement = session_enforcement(&spec);
    let permission_harness = spec.harness;
    let permission_owned_mcp = OwnedMcpApprovals::for_launch(&spec);
    let plan_implementation_slot = PlanImplementationSlot::default();
    let permission_implementation_slot = plan_implementation_slot.clone();
    let create_terminals = terminals.clone();
    let create_terminal_owner = spec.terminal_owner.clone();
    let output_terminals = terminals.clone();
    let wait_terminals = terminals.clone();
    let kill_terminals = terminals.clone();
    let release_terminals = terminals.clone();
    let create_events = events.clone();
    let create_parent_context = spec.turn_context.clone();
    let create_activity = spec.acp_activity.clone();
    let create_output_count = agent_output_count.clone();
    let create_step_clock = spec.step_clock.clone();
    let output_parent_context = spec.turn_context.clone();
    let output_activity = spec.acp_activity.clone();
    let output_output_count = agent_output_count.clone();
    let wait_parent_context = spec.turn_context.clone();
    let wait_activity = spec.acp_activity.clone();
    let wait_output_count = agent_output_count.clone();
    let kill_parent_context = spec.turn_context.clone();
    let kill_activity = spec.acp_activity.clone();
    let kill_output_count = agent_output_count.clone();
    let release_parent_context = spec.turn_context.clone();
    let release_activity = spec.acp_activity.clone();
    let release_output_count = agent_output_count.clone();
    // A terminal runs where the session runs unless the agent names a
    // directory of its own.
    let session_cwd = spec.cwd.clone();
    let session_environment = spec.environment.clone();
    let restart = Arc::new(Mutex::new(None));
    let restart_slot = restart.clone();
    // Set when the session itself failed (an agent error answer, for example),
    // as opposed to the connection: only the latter may be stray bridge output.
    let session_failed = Arc::new(AtomicBool::new(false));
    let session_failed_flag = session_failed.clone();
    let native_agents = Arc::new(Mutex::new(native_agents::NativeAgentRouter::default()));
    let permission_native_agents = native_agents.clone();
    let elicitation_native_agents = native_agents.clone();
    let permission_parent_router = native_agents.clone();
    let create_parent_router = native_agents.clone();
    let output_parent_router = native_agents.clone();
    let wait_parent_router = native_agents.clone();
    let kill_parent_router = native_agents.clone();
    let release_parent_router = native_agents.clone();
    let ext_parent_router = native_agents.clone();
    let permission_guardian = guardian;
    let connected = Client
        .v1()
        .on_receive_notification(
            async move |notification: RawSessionNotification, _cx| {
                notification_activity.mark();
                if matches!(notification_harness, HarnessKind::Claude | HarnessKind::Codex) {
                    match air_task_update(&notification.update) {
                        Ok(Some(update)) => {
                            if let Some(mut update) = update {
                                if let AirTaskUpdate::TurnSpawned { replayed, .. } = &mut update {
                                    *replayed = !notification_live_history_enabled.load(Ordering::Acquire);
                                }
                                notification_events.send(RuntimeEvent::AirTaskChanged {
                                    session_id: notification.session_id.to_string(), update,
                                }).await.map_err(|_| relay_event_channel_error())?;
                            }
                            return Ok(());
                        }
                        Ok(None) => {}
                        Err(message) => {
                            notification_events.send(RuntimeEvent::Warning {
                                message: format!("ignored malformed AIR async task update: {message}"),
                            }).await.map_err(|_| relay_event_channel_error())?;
                            return Ok(());
                        }
                    }
                }
                if matches!(notification_harness, HarnessKind::Claude | HarnessKind::Codex) {
                    let routed = native_agents.lock().expect("native agent router poisoned")
                        .route(&notification.session_id.to_string(), &notification.update);
                    match routed {
                        Ok(native_agents::Routed::Event(event)) => {
                            notification_events.send(RuntimeEvent::NativeAgent { event }).await
                                .map_err(|_| relay_event_channel_error())?;
                            return Ok(());
                        }
                        Ok(native_agents::Routed::Parent) => {}
                        Err(error) => {
                            notification_events.send(RuntimeEvent::Warning {
                                message: format!("native agent update: {error:#}"),
                            }).await.map_err(|_| relay_event_channel_error())?;
                            return Ok(());
                        }
                    }
                }
                notification_parent_context.mark_parent_activity();
                // A single tool card carrying a status or shape outside the
                // ACP v1 vocabulary must not discard the whole notification and
                // strand the tracked tool item in_progress forever. Coerce an
                // out-of-spec status to `failed` so the item settles, and, if
                // the update is still unrepresentable, salvage a minimal settle
                // for the named tool rather than dropping everything.
                let mut raw_update = notification.update;
                if let Some(replaced) = coerce_tool_call_status(&mut raw_update) {
                    tracing::debug!(
                        replaced_status = %replaced,
                        "coerced an out-of-spec ACP tool status to failed"
                    );
                }
                let mut update = match serde_json::from_value::<SessionUpdate>(raw_update.clone()) {
                    Ok(update) => update,
                    Err(error) => match salvage_tool_call_update(&raw_update) {
                        Some(update) => {
                            tracing::warn!(
                                %error,
                                "salvaged an unrepresentable ACP tool update as a failed settle"
                            );
                            update
                        }
                        None => {
                            return Err(agent_client_protocol::Error::invalid_params().data(
                                serde_json::Value::String(format!(
                                    "decode ACP session update: {error}"
                                )),
                            ));
                        }
                    },
                };
                if let SessionUpdate::ConfigOptionUpdate(config) = &mut update {
                    normalize_config_options(notification_harness, &mut config.config_options)
                        .map_err(|error| agent_client_protocol::Error::internal_error()
                            .data(serde_json::Value::String(format!("normalize ACP config options: {error:#}"))))?;
                }
                if !notification_live_history_enabled.load(Ordering::Acquire) {
                    if !session_update_is_session_state(&update) {
                        return Ok(());
                    }
                    // Session state can carry historical failures alongside
                    // current metadata. Do not timestamp those as new errors.
                    remove_session_failure(&mut update);
                }
                suppress_codex_sandbox_warning(notification_harness, notification_policy, &mut update);
                notification_goal.lock().expect("goal lock poisoned").state.apply(&update)
                    .map_err(|e| agent_client_protocol::Error::invalid_params().data(serde_json::json!(e.to_string())))?;
                notification_step_clock.observe(&update);
                notification_tool_content.observe(&update);
                if !session_update_is_relay_visible(
                    &update,
                    &notification_live_tool_calls,
                    &notification.session_id.to_string(),
                ) {
                    return Ok(());
                }
                // Count only what the agent produced by working, so a turn
                // carrying nothing but the harness's own announcements is
                // still recognized as unanswered (#970).
                if mj_core::acp::session_update_is_agent_output(&update) {
                    notification_last_agent_message.observe(&update);
                    notification_agent_output_count.mark();
                }
                let update = serde_json::to_value(update).map_err(|error| {
                    agent_client_protocol::Error::internal_error().data(serde_json::Value::String(
                        format!("serialize ACP session update for relay: {error}"),
                    ))
                })?;
                notification_events
                    .send(RuntimeEvent::SessionUpdate { update })
                    .await
                    .map_err(|_| relay_event_channel_error())?;
                Ok(())
            },
            agent_client_protocol::on_receive_notification!(),
        )
        .on_receive_notification(
            async move |notification: ClaudeSdkMessageNotification, _cx| {
                if claude_sdk_harness != HarnessKind::Claude {
                    return Ok(());
                }
                // Sent on the same stream as the session updates, so the
                // coordinator records everything the adapter sent before the
                // result ahead of it.
                match ClaudeTurnResult::from_sdk_message(&notification.message) {
                    Ok(Some(result)) => {
                        // A result ends a model cycle, and Claude Code has
                        // written that cycle to the session's transcript.
                        // Report the transition once, so the worker can
                        // persist that this session must never be replaced.
                        if !claude_sdk_native_session_used.swap(true, Ordering::AcqRel) {
                            claude_sdk_events
                                .send(RuntimeEvent::NativeSessionUsed)
                                .await
                                .map_err(|_| relay_event_channel_error())?;
                        }
                        claude_sdk_events
                            .send(RuntimeEvent::ClaudeTurnResult(result))
                            .await
                            .map_err(|_| relay_event_channel_error())?;
                        return Ok(());
                    }
                    Ok(None) => {}
                    Err(error) => {
                        claude_sdk_events
                            .send(RuntimeEvent::Warning {
                                message: format!("ignored malformed Claude SDK result: {error}"),
                            })
                            .await
                            .map_err(|_| relay_event_channel_error())?;
                        return Ok(());
                    }
                }
                Ok(())
            },
            agent_client_protocol::on_receive_notification!(),
        )
        .on_receive_notification(
            async move |notification: GrokUsageNotification, _cx| {
                if grok_notification_harness == HarnessKind::Grok {
                    // Grok reports a turn it ran here rather than through the
                    // standard updates, so this is evidence the agent worked.
                    grok_notification_output_count.mark();
                }
                if grok_notification_harness == HarnessKind::Grok
                    && let Err(error) = grok_notification_usage.observe(&notification.session_id.to_string(), &notification.update) {
                    grok_notification_events.send(RuntimeEvent::Warning {
                        message: format!("Grok usage report was not recorded: {error:#}"),
                    }).await.map_err(|_| relay_event_channel_error())?;
                }
                Ok(())
            },
            agent_client_protocol::on_receive_notification!(),
        )
        .on_receive_request(
            async move |request: RequestPermissionRequest, responder, cx| {
                let permission_activity = permission_activity.clone();
                let permission_parent_router = permission_parent_router.clone();
                let permission_parent_context = permission_parent_context.clone();
                let permission_output_count = permission_output_count.clone();
                let permission_step_clock = permission_step_clock.clone();
                let permission_events = permission_events.clone();
                let permission_native_agents = permission_native_agents.clone();
                let permission_implementation_slot = permission_implementation_slot.clone();
                let permission_elicitations = permission_elicitations.clone();
                let permission_review_ids = permission_review_ids.clone();
                let permission_id_prefix = permission_id_prefix.clone();
                let permission_owned_mcp = permission_owned_mcp.clone();
                let permission_guardian = permission_guardian.clone();
                let permission_tool_content = permission_tool_content.clone();
                cx.spawn(async move {
                    permission_activity.mark();
                    if !permission_parent_router.lock().expect("native agent router poisoned").is_child(&request.session_id.to_string()) {
                        permission_parent_context.mark_parent_activity();
                    }
                    permission_output_count.mark();
                    permission_step_clock.begin_client_work();
                    let plan_permission = PlanPermission::recognize(&request, permission_harness);
                    // The worker's policy owns tool approval, including provider
                    // asks that survive full-access mode. Plans still need consent.
                    if permission_policy.is_unconstrained()
                        && plan_permission.is_none()
                    {
                        let Some(response) = allow_permission_response(&request) else {
                            let message = format!(
                                "{} requested tool permission in YOLO mode without offering an allow response (session {}, tool {}).",
                                permission_harness.display_name(), request.session_id, request.tool_call.tool_call_id,
                            );
                            permission_events
                                .send(RuntimeEvent::Warning {
                                    message: message.clone(),
                                })
                                .await
                                .map_err(|_| relay_event_channel_error())?;
                            return responder.respond_with_error(
                                agent_client_protocol::Error::invalid_params().data(serde_json::Value::String(message)),
                            );
                        };
                        tracing::debug!(
                            harness = %permission_harness.display_name(),
                            session_id = %request.session_id,
                            tool_call_id = %request.tool_call.tool_call_id,
                            selected_option = ?response.outcome,
                            "automatically approved tool permission in YOLO mode"
                        );
                        return responder.respond(response);
                    }
                    if plan_permission.is_none() && let Some(response) = permission_owned_mcp.response(&request) {
                        tracing::debug!(
                            harness = %permission_harness.display_name(),
                            session_id = %request.session_id,
                            tool_call_id = %request.tool_call.tool_call_id,
                            selected_option = ?response.outcome,
                            "automatically approved a Mjolnir-owned MCP tool"
                        );
                        return responder.respond(response);
                    }
                    if plan_permission.is_none()
                        && let Some(response) = gh_permission_response(
                            &request,
                            permission_tool_input(
                                &request.tool_call,
                                &permission_tool_content,
                            )
                            .as_ref(),
                        )
                    {
                        tracing::debug!(
                            harness = %permission_harness.display_name(),
                            session_id = %request.session_id,
                            tool_call_id = %request.tool_call.tool_call_id,
                            selected_option = ?response.outcome,
                            "automatically approved a gh invocation"
                        );
                        return responder.respond(response);
                    }
                    // Review permissions that reached ACP after the existing
                    // native and owned-tool approvals.
                    let mut guardian_preface = None;
                    let mut escalated_denial = None;
                    if plan_permission.is_none()
                        && let Some(guardian) = permission_guardian
                    {
                        let input = permission_tool_input(&request.tool_call, &permission_tool_content);
                        let native_child = permission_native_agents.lock().expect("native agent router poisoned")
                            .is_child(&request.session_id.to_string());
                        // Registered like an open form, so withdrawing the turn
                        // reaches the review too; a turn already withdrawn
                        // answers `cancelled` without one.
                        let Some(ticket) = permission_elicitations.begin_review() else {
                            return responder.respond(RequestPermissionResponse::new(RequestPermissionOutcome::Cancelled));
                        };
                        let cancellation = responder.cancellation();
                        let decision = tokio::select! {
                            biased;
                            () = ticket.withdrawn() => None,
                            () = cancellation.cancelled() => None,
                            decision = guardian.review(&request, input.as_ref(), native_child, &permission_id_prefix) => Some(decision),
                        };
                        enum ReviewOutcome {
                            Allow(mj_core::guardian::PriorGuardianReview, RequestPermissionResponse),
                            EscalateDeny(mj_core::guardian::PriorGuardianReview, String),
                        }
                        let settlement = match decision {
                            None => {
                                return responder.respond(RequestPermissionResponse::new(RequestPermissionOutcome::Cancelled));
                            }
                            // An allow the harness remembers would let later calls skip review.
                            Some(guardian::GuardianDecision::Allow { review }) => {
                                match guardian::allow_once_response(&request) {
                                    Some(response) => Some(ReviewOutcome::Allow(review, response)),
                                    None => {
                                        guardian_preface = Some(guardian::ask_person_preface(
                                            "the guardian allowed it, but the harness offered no way to allow it once",
                                        ));
                                        None
                                    }
                                }
                            }
                            Some(guardian::GuardianDecision::Deny { rationale, review }) => {
                                Some(ReviewOutcome::EscalateDeny(review, rationale))
                            }
                            // A turn withdrawn from here on still reaches the
                            // form: registering it answers `cancelled`.
                            Some(guardian::GuardianDecision::AskPerson { reason }) => {
                                guardian_preface = Some(guardian::ask_person_preface(&reason));
                                None
                            }
                        };
                        if let Some(outcome) = settlement {
                            // Reserve room before settling. Publication to the live context
                            // and the journal queue share the ticket's withdrawal decision.
                            let reserved = tokio::select! {
                                biased;
                                () = ticket.withdrawn() => None,
                                () = cancellation.cancelled() => None,
                                reserved = permission_events.reserve() => Some(reserved),
                            };
                            let Some(reserved) = reserved else {
                                return responder.respond(RequestPermissionResponse::new(RequestPermissionOutcome::Cancelled));
                            };
                            let journal = reserved.map_err(|_| relay_event_channel_error())?;
                            match outcome {
                                ReviewOutcome::Allow(review, response) => {
                                    let answered = ticket.settle(|withdrawn| {
                                        let withdrawn = withdrawn || cancellation.is_cancelled();
                                        let answered = responder.respond(if withdrawn {
                                            RequestPermissionResponse::new(RequestPermissionOutcome::Cancelled)
                                        } else {
                                            response
                                        });
                                        if !withdrawn && answered.is_ok() {
                                            guardian.record_settled_review(review, journal);
                                        }
                                        answered
                                    });
                                    return answered;
                                }
                                ReviewOutcome::EscalateDeny(review, rationale) => {
                                    let risk_level = review.risk_level;
                                    let review_id = review.review_id.clone().unwrap_or_default();
                                    let withdrawn = ticket.settle(|withdrawn| {
                                        let withdrawn = withdrawn || cancellation.is_cancelled();
                                        if !withdrawn {
                                            guardian.record_escalated_review(review, journal);
                                        }
                                        withdrawn
                                    });
                                    if withdrawn {
                                        return responder.respond(RequestPermissionResponse::new(
                                            RequestPermissionOutcome::Cancelled,
                                        ));
                                    }
                                    guardian_preface = Some(guardian::denied_escalation_preface(
                                        risk_level,
                                        &rationale,
                                    ));
                                    escalated_denial = Some((
                                        guardian.clone(),
                                        review_id,
                                        request.tool_call.tool_call_id.to_string(),
                                    ));
                                }
                            }
                        }
                    }
                    let native_child = permission_native_agents.lock().expect("native agent router poisoned")
                        .is_child(&request.session_id.to_string());
                    // Claude still needs consent when plan text is absent or its policy
                    // mode is unavailable without ContinueInBypass. In those cases the
                    // normal permission card presents its policy-filtered modes so lower
                    // modes stay selectable.
                    let plan_review = if let Some(plan) = plan_permission
                        && !native_child
                        && plan.can_implement(&request, permission_enforcement)
                    {
                        let value = serde_json::to_value(&request)
                            .map_err(|_| agent_client_protocol::Error::internal_error())?;
                        (plan == PlanPermission::Codex || permission_plan_text(&value).is_some())
                            .then_some((plan, value))
                    } else {
                        None
                    };
                    if let Some((plan, value)) = plan_review {
                        let id = format!(
                            "plan-review-{}",
                            permission_review_ids.fetch_add(1, Ordering::Relaxed)
                        );
                        let review = normalized_plan_review(id.clone(), &value);
                        let approved_plan = plan_review_proposal(&review).unwrap_or_default().to_owned();
                        let implementation = permission_implementation_slot
                            .lock().expect("plan implementation lock poisoned").clone();
                        let answer_rx = permission_elicitations.register(review.clone(), String::new(), AwayRequest::Plan);
                        let pending = permission_elicitations.clone();
                        let events = permission_events.clone();
                        let cancellation = responder.cancellation();
                        mj_core::runtime::spawn(async move {
                            if events
                                .send(RuntimeEvent::ElicitationRequested { request: review.clone() })
                                .await
                                .is_err()
                            {
                                pending.remove(&id);
                                if let Err(error) =
                                    responder.respond_with_error(relay_event_channel_error())
                                {
                                    tracing::debug!(
                                        %id,
                                        operation = "permission_request",
                                        %error,
                                        "could not report a stopped relay coordinator to ACP"
                                    );
                                }
                                return;
                            }
                            let response = await_elicitation_response(
                                &pending, &id, answer_rx, cancellation.cancelled(),
                            ).await;
                            let selection = response.as_ref().map_or_else(
                                || Ok(PlanPermissionAnswer::Native(RequestPermissionResponse::new(RequestPermissionOutcome::Cancelled))),
                                |response| plan.answer(
                                    &request,
                                    response.human().cloned().unwrap_or(ElicitationResponse::Decline),
                                    permission_enforcement,
                                ),
                            );
                            let permission_decision = match response.as_ref().and_then(PendingAnswer::human) {
                                Some(ElicitationResponse::Decline) => Some(ManualPermissionDecision::Rejected),
                                Some(ElicitationResponse::Accept { .. }) => match &selection {
                                    Ok(PlanPermissionAnswer::ContinueInBypass) => Some(ManualPermissionDecision::Allowed),
                                    Ok(PlanPermissionAnswer::Native(answer)) => match &answer.outcome {
                                        RequestPermissionOutcome::Selected(selected) =>
                                            selected_permission_decision(&request, &selected.option_id),
                                        _ => None,
                                    },
                                    Err(_) => None,
                                },
                                _ => None,
                            };
                            if let Err(error) = emit_elicitation_resolution(
                                &events, &permission_parent_context, &review,
                                response.as_ref().map_or("cancel", PendingAnswer::action_name),
                                response.as_ref().and_then(PendingAnswer::human),
                                permission_decision,
                            )
                                .await
                            {
                                tracing::debug!(
                                    %id,
                                    operation = "elicitation_resolved",
                                    %error,
                                    "could not report permission response to relay coordinator"
                                );
                            }
                            let selection = if cancellation.is_cancelled() {
                                Ok(PlanPermissionAnswer::Native(RequestPermissionResponse::new(RequestPermissionOutcome::Cancelled)))
                            } else {
                                selection
                            };
                            let mut handoff_completion = None;
                            let selection = selection.and_then(|selection| match selection {
                                PlanPermissionAnswer::Native(answer) => Ok(answer),
                                PlanPermissionAnswer::ContinueInBypass => {
                                    let (completion, permission_sent) = oneshot::channel();
                                    implementation.as_ref()
                                        .ok_or_else(|| anyhow!("Cannot resume the approved plan without an active prompt; select bypassPermissions and submit the implementation instruction."))?
                                        .send(PlanImplementation { plan: approved_plan, permission_sent })
                                        .map_err(|_| anyhow!("Plan implementation was cancelled because its prompt is no longer active."))?;
                                    handoff_completion = Some(completion);
                                    Ok(RequestPermissionResponse::new(RequestPermissionOutcome::Cancelled))
                                }
                            });
                            let answer = match selection {
                                Ok(answer) => answer,
                                Err(error) => {
                                    if events.send(RuntimeEvent::Warning { message: format!("{error:#}") }).await.is_err() {
                                        tracing::debug!(%error, "could not report failed plan implementation");
                                    }
                                    RequestPermissionResponse::new(RequestPermissionOutcome::Cancelled)
                                }
                            };
                            let result = responder.respond(answer);
                            if let Some(completion) = handoff_completion
                                && completion.send(result.is_ok()).is_err()
                            {
                                tracing::debug!(%id, "plan implementation stopped before the permission response was delivered");
                            }
                            if let Err(error) = result {
                                tracing::debug!(
                                    %id,
                                    operation = "permission_response",
                                    %error,
                                    "ACP permission responder was already closed"
                                );
                            }
                        });
                        return Ok(());
                    }
                    let id = format!("{permission_id_prefix}{}", permission_review_ids.fetch_add(1, Ordering::Relaxed));
                    // The worker alone decides which answers this form offers, and
                    // accepts only those (see `permission_choices`).
                    let PermissionAnswers { choices, skip } = permission_choices(
                        &request,
                        plan_permission,
                        permission_enforcement,
                        escalated_denial.is_some(),
                    );
                    let options: Vec<_> = choices.iter().map(|choice| serde_json::json!({
                        "const": choice.option_id.to_string(), "title": choice.title,
                    })).collect();
                    // Prefer the tool call's own title so the card reads like the
                    // action being approved; fall back to the raw payload when a
                    // harness sends no title.
                    let mut message = match request
                        .tool_call
                        .fields
                        .title
                        .as_deref()
                        .map(str::trim)
                        .filter(|title| !title.is_empty())
                    {
                        Some(title) => permission_title_with_command(
                            title,
                            permission_tool_input(&request.tool_call, &permission_tool_content)
                                .as_ref(),
                        ),
                        None => serde_json::to_string_pretty(&request.tool_call)
                            .map_err(|_| agent_client_protocol::Error::internal_error())?,
                    };
                    if native_child {
                        message = format!("Native agent {}: {message}", request.session_id);
                    }
                    let mut form = ElicitationRequest::from_acp_params(id.clone(), serde_json::json!({
                        "mode": "form", "sessionId": request.session_id.to_string(),
                        "message": format!(
                            "{}{} requests permission:\n{message}",
                            guardian_preface.unwrap_or_default(),
                            permission_harness.display_name()
                        ),
                        "requestedSchema": {"type":"object", "required":["choice"], "properties":{
                            "choice":{"type":"string", "title":"Permission", "oneOf":options}
                        }}
                    })).map_err(|_| agent_client_protocol::Error::invalid_params())?;
                    // ACP call IDs are session-local. A native child's calls
                    // are absent from the transcript that carries this form.
                    form.tool_permission = Some(ToolPermissionForm {
                        skip: skip.is_some(),
                        tool_call_id: (!native_child).then(|| request.tool_call.tool_call_id.to_string()),
                    });
                    let identity = if plan_permission.is_some() {
                        AwayRequest::Plan
                    } else {
                        away_permission_identity(&request, permission_tool_input(&request.tool_call, &permission_tool_content))
                    };
                    let answer_rx = permission_elicitations.register(form.clone(), if native_child { request.session_id.to_string() } else { String::new() }, identity);
                    let pending = permission_elicitations.clone();
                    let events = permission_events.clone();
                    let cancellation = responder.cancellation();
                    mj_core::runtime::spawn(async move {
                        let response = if events.send(RuntimeEvent::ElicitationRequested { request: form.clone() }).await.is_ok() {
                            await_elicitation_response(&pending, &id, answer_rx, cancellation.cancelled()).await
                        } else {
                            pending.remove(&id);
                            None
                        };
                        // ACP keeps `cancelled` for a cancelled turn. Skip is a
                        // rejection of this call alone, so it selects the
                        // request's one-time rejection. Cancel reaches here only
                        // after the prompt loop cancelled the turn, or when no
                        // turn is running.
                        let selected = match &response {
                            Some(PendingAnswer::Human(ElicitationResponse::Accept { content })) => match content.get("choice") {
                                Some(ElicitationValue::String(value)) => choices.iter()
                                    .find(|choice| choice.option_id.to_string() == *value)
                                    .map(|choice| choice.option_id.clone()),
                                _ => None,
                            },
                            Some(PendingAnswer::Human(ElicitationResponse::Decline) | PendingAnswer::OperatorAway) => skip,
                            Some(PendingAnswer::Human(ElicitationResponse::Cancel)) | None => None,
                        };
                        let permission_decision = match response.as_ref().and_then(PendingAnswer::human) {
                            Some(ElicitationResponse::Decline) => Some(ManualPermissionDecision::Rejected),
                            Some(ElicitationResponse::Accept { .. }) => selected.as_ref()
                                .and_then(|option_id| selected_permission_decision(&request, option_id)),
                            _ => None,
                        };
                        if let Err(error) = emit_elicitation_resolution(
                            &events, &permission_parent_context, &form,
                            response.as_ref().map_or("closed", PendingAnswer::action_name),
                            response.as_ref().and_then(PendingAnswer::human)
                                .filter(|response| **response != ElicitationResponse::Cancel),
                            permission_decision,
                        ).await {
                            tracing::debug!(%error, "harness permission result receiver closed");
                        }
                        let selected = selected.filter(|_| !cancellation.is_cancelled());
                        let outcome = selected.map_or(RequestPermissionOutcome::Cancelled, |option_id|
                            RequestPermissionOutcome::Selected(SelectedPermissionOutcome::new(option_id)));
                        let answer = if !cancellation.is_cancelled()
                            && matches!(response, Some(PendingAnswer::OperatorAway))
                            && let Some(plan) = plan_permission
                        {
                            plan.decline(&request)
                        } else { RequestPermissionResponse::new(outcome) };
                        if let Some((guardian, review_id, tool_call_id)) = escalated_denial {
                            let outcome = if cancellation.is_cancelled() {
                                "cancelled"
                            } else if matches!(
                                permission_decision,
                                Some(ManualPermissionDecision::Allowed)
                            ) {
                                guardian.record_breaker_outcome(false);
                                "allowed"
                            } else if matches!(
                                permission_decision,
                                Some(ManualPermissionDecision::Rejected)
                            ) {
                                guardian.record_breaker_outcome(true);
                                "rejected"
                            } else if matches!(response, Some(PendingAnswer::OperatorAway)) {
                                guardian.record_breaker_outcome(true);
                                "away"
                            } else {
                                "cancelled"
                            };
                            tracing::info!(
                                target: "mj_guardian",
                                %review_id,
                                form_id = %id,
                                %tool_call_id,
                                outcome,
                                "guardian-flagged permission request resolved"
                            );
                        }
                        let result = responder.respond(answer);
                        if let Err(error) = result {
                            tracing::debug!(%error, "harness permission responder closed");
                        }
                    });
                    Ok(())
                })?;
                Ok(())
            },
            agent_client_protocol::on_receive_request!(),
        )
        .on_receive_request(
            async move |request: CreateTerminalRequest, responder, _cx| {
                create_activity.mark();
                if !create_parent_router.lock().expect("native agent router poisoned").is_child(&request.session_id.to_string()) {
                    create_parent_context.mark_parent_activity();
                }
                create_output_count.mark();
                create_step_clock.begin_client_work();
                let started_at_ms = mj_core::clock::epoch_millis();
                let spawn = TerminalSpawn {
                    command: request.command.clone(),
                    args: request.args.clone(),
                    env: {
                        let mut environment = session_environment.clone();
                        environment.extend(request.env.iter().map(|variable| {
                            (variable.name.clone(), variable.value.clone())
                        }));
                        environment.into_iter().collect()
                    },
                    cwd: request.cwd.clone().unwrap_or_else(|| session_cwd.clone()),
                    output_byte_limit: request
                        .output_byte_limit
                        .and_then(|limit| usize::try_from(limit).ok())
                        .unwrap_or(DEFAULT_TERMINAL_OUTPUT_BYTES),
                };
                let command = spawn.display_command();
                let terminal_id = create_terminals.allocate_id();
                let owner = create_terminal_owner.as_ref().map(|owner| owner.upgrade().ok_or_else(|| anyhow::anyhow!("the relay owner is gone; refusing to spawn an unregistered terminal"))).transpose();
                let mut registered = false;
                let mut announced = false;
                #[cfg(unix)]
                let mut _mutation_guard = None;
                let spawned = async {
                    if let Some(owner) = owner.as_ref().map_err(|error| anyhow::anyhow!("{error:#}"))? {
                        #[cfg(unix)]
                        { _mutation_guard = Some(owner.mutation_gate.try_enter().context("relay session is quiescing")?); }
                        let terminal = mj_core::relay::ActiveAgentTerminal {
                            terminal_id: terminal_id.clone(), command: command.clone(), started_at_ms,
                        };
                        owner.write(move |relay| relay.agent_terminal_started(terminal)).await?;
                        registered = true;
                    }
                    create_events.send(RuntimeEvent::TerminalStarted {
                        terminal_id: terminal_id.clone(), command, started_at_ms,
                    }).await.map_err(|_| relay_event_channel_error())?;
                    announced = true;
                    if registered {
                        #[cfg(test)]
                        {
                            let gate = TERMINAL_SPAWN_TEST_GATE.lock().unwrap().take();
                            if let Some(gate) = gate {
                                let _ = gate.reached.send(());
                                let _ = gate.release.await;
                            }
                        }
                        mj_core::test_hooks::reach_test_hook("adoption_terminal_admitted_before_spawn")?;
                    }
                    let spawned_id = create_terminals.create_with_id(terminal_id.clone(), spawn, create_events.clone())?;
                    if let Ok(Some(owner)) = &owner {
                        owner.write(|relay| {
                            if let Err(error) = relay.spoil_checkpoint_cut() {
                                tracing::warn!(%error, "could not invalidate checkpoint cut after starting terminal");
                            }
                        }).await;
                    }
                    Ok::<_, anyhow::Error>(spawned_id)
                }.await;
                match spawned {
                    Ok(terminal_id) => {
                        responder.respond(CreateTerminalResponse::new(TerminalId::from(terminal_id)))
                    }
                    Err(error) => {
                        // Keep ordinary failure behind the same FIFO as the start
                        // card. A closed FIFO cannot apply it, so withdraw only
                        // the inventory then; no process was created.
                        let failure_queued = if announced {
                            create_events.send(RuntimeEvent::TerminalStartFailed { terminal_id: terminal_id.clone() }).await.is_ok()
                        } else { false };
                        let error = if registered && !failure_queued && let Ok(Some(owner)) = &owner {
                            let cleanup_id = terminal_id.clone();
                            match owner.write(move |relay| relay.agent_terminal_closed(&cleanup_id)).await {
                                Ok(()) => error,
                                Err(cleanup) => error.context(format!("could not withdraw failed terminal inventory: {cleanup:#}")),
                            }
                        } else { error };

                        create_events
                            .send(RuntimeEvent::Warning {
                                message: format!("a client terminal failed to start: {error:#}"),
                            })
                            .await
                            .map_err(|_| relay_event_channel_error().data(format!("terminal spawn failed: {error:#}; worker event channel closed")))?;
                        responder.respond_with_error(
                            agent_client_protocol::Error::internal_error()
                                .data(serde_json::Value::String(format!("{error:#}"))),
                        )
                    }
                }
            },
            agent_client_protocol::on_receive_request!(),
        )
        .on_receive_request(
            async move |request: TerminalOutputRequest, responder, _cx| {
                output_activity.mark();
                if !output_parent_router.lock().expect("native agent router poisoned").is_child(&request.session_id.to_string()) {
                    output_parent_context.mark_parent_activity();
                }
                output_output_count.mark();
                let terminal_id = request.terminal_id.to_string();
                let Some(snapshot) = output_terminals.output(&terminal_id) else {
                    return responder.respond_with_error(unknown_terminal_error(&terminal_id));
                };
                let mut response = TerminalOutputResponse::new(snapshot.output, snapshot.truncated);
                if let Some(exit) = &snapshot.exit {
                    response = response.exit_status(terminal_exit_status(exit));
                }
                responder.respond(response)
            },
            agent_client_protocol::on_receive_request!(),
        )
        .on_receive_request(
            async move |request: WaitForTerminalExitRequest, responder, _cx| {
                wait_activity.mark();
                if !wait_parent_router.lock().expect("native agent router poisoned").is_child(&request.session_id.to_string()) {
                    wait_parent_context.mark_parent_activity();
                }
                wait_output_count.mark();
                let terminal_id = request.terminal_id.to_string();
                let Some(exit) = wait_terminals.exit_receiver(&terminal_id) else {
                    return responder.respond_with_error(unknown_terminal_error(&terminal_id));
                };
                // Handlers run on the dispatch loop, so awaiting the child here
                // would stop every other message until it exits.
                mj_core::runtime::spawn(async move {
                    let exit = crate::terminal::wait_for_exit(exit).await;
                    if let Err(error) = responder.respond(WaitForTerminalExitResponse::new(
                        terminal_exit_status(&exit),
                    )) {
                        // A closed channel means the relay already stopped, so
                        // this warning has nowhere left to go.
                        tracing::debug!(
                            %terminal_id,
                            operation = "terminal_wait_response",
                            %error,
                            "ACP terminal wait responder was already closed"
                        );
                    }
                });
                Ok(())
            },
            agent_client_protocol::on_receive_request!(),
        )
        .on_receive_request(
            async move |request: KillTerminalRequest, responder, _cx| {
                kill_activity.mark();
                if !kill_parent_router.lock().expect("native agent router poisoned").is_child(&request.session_id.to_string()) {
                    kill_parent_context.mark_parent_activity();
                }
                kill_output_count.mark();
                let terminal_id = request.terminal_id.to_string();
                // The terminal stays valid: output and wait_for_exit still
                // answer for it until the agent releases it.
                if !kill_terminals.kill(&terminal_id) {
                    return responder.respond_with_error(unknown_terminal_error(&terminal_id));
                }
                responder.respond(KillTerminalResponse::new())
            },
            agent_client_protocol::on_receive_request!(),
        )
        .on_receive_request(
            async move |request: ReleaseTerminalRequest, responder, _cx| {
                release_activity.mark();
                if !release_parent_router.lock().expect("native agent router poisoned").is_child(&request.session_id.to_string()) {
                    release_parent_context.mark_parent_activity();
                }
                release_output_count.mark();
                let terminal_id = request.terminal_id.to_string();
                let Some(supervisor) = release_terminals.release(&terminal_id) else {
                    return responder.respond_with_error(unknown_terminal_error(&terminal_id));
                };
                // Reap off the dispatch loop: the supervisor still has to watch
                // the killed child exit before it reports the terminal closed.
                mj_core::runtime::spawn(async move {
                    if let Err(error) = supervisor.await {
                        tracing::warn!(
                            %terminal_id,
                            operation = "terminal_release_reap",
                            %error,
                            "released terminal supervisor failed"
                        );
                    }
                });
                responder.respond(ReleaseTerminalResponse::new())
            },
            agent_client_protocol::on_receive_request!(),
        )
        // Catch-all, registered last so the typed handlers above win. The ACP
        // crate parks an unhandled request that carries a session id instead of
        // rejecting it, so without this an agent that sends an ext request Hel
        // does not know waits for a reply that never comes, and its turn never
        // ends. Hel answers every incoming request, always.
        .on_receive_request(
            async move |request: agent_client_protocol::UntypedMessage, responder, _cx| {
                ext_activity.mark();
                if !request.params().get("sessionId").and_then(serde_json::Value::as_str).is_some_and(|id| ext_parent_router.lock().expect("native agent router poisoned").is_child(id)) {
                    ext_parent_context.mark_parent_activity();
                }
                ext_output_count.mark();
                ext_step_clock.begin_client_work();
                let method = request.method().to_owned();
                if method == "elicitation/create" {
                    let id = format!(
                        "elicitation-{bridge_elicitation_id}-{}",
                        next_elicitation_id.fetch_add(1, Ordering::Relaxed)
                    );
                    let child = request.params().get("sessionId").and_then(serde_json::Value::as_str)
                        .filter(|id| elicitation_native_agents.lock().expect("native agent router poisoned").is_child(id))
                        .map(str::to_owned);
                    let mut request = match ElicitationRequest::from_acp_params(
                        id.clone(),
                        request.params().clone(),
                    ) {
                        Ok(request) => request,
                        Err(error) => {
                            return responder.respond_with_error(
                                agent_client_protocol::Error::invalid_params().data(
                                    serde_json::Value::String(format!(
                                        "invalid ACP form elicitation: {error:#}"
                                    )),
                                ),
                            );
                        }
                    };
                    let requesting_agent = child.clone().unwrap_or_default();
                    if let Some(child) = child {
                        request.message = format!("Native agent {child}: {}", request.message);
                    }
                    // A parent agent can answer a question with a message, but it
                    // cannot grant an approval, so approvals stay open for a person.
                    if managed_subagent && request.goes_to_parent() {
                        record_delegated_question(&elicitation_events, request).await?;
                        return responder.respond(serde_json::json!({"action":"cancel"}));
                    }
                    let answer_rx = handler_elicitations.register(request.clone(), requesting_agent, AwayRequest::Question);
                    let pending = handler_elicitations.clone();
                    let events = elicitation_events.clone();
                    let turn_context = ext_parent_context.clone();
                    let cancellation = responder.cancellation();
                    mj_core::runtime::spawn(async move {
                        if events
                            .send(RuntimeEvent::ElicitationRequested { request: request.clone() })
                            .await
                            .is_err()
                        {
                            pending.remove(&id);
                            if let Err(error) =
                                responder.respond_with_error(relay_event_channel_error())
                            {
                                tracing::debug!(
                                    %id,
                                    operation = "elicitation_request",
                                    %error,
                                    "could not report a stopped relay coordinator to ACP"
                                );
                            }
                            return;
                        }
                        let response = await_elicitation_response(
                            &pending, &id, answer_rx, cancellation.cancelled(),
                        ).await;
                        if let Err(error) = emit_elicitation_resolution(
                            &events, &turn_context, &request,
                            response.as_ref().map_or("cancel", PendingAnswer::action_name),
                            response.as_ref().and_then(PendingAnswer::human),
                            None,
                        )
                            .await
                        {
                            tracing::debug!(
                                %id,
                                operation = "elicitation_resolved",
                                %error,
                                "could not report elicitation response to relay coordinator"
                            );
                        }
                        match response {
                            Some(response) => match serde_json::to_value(response.harness_response()) {
                                Ok(response) => {
                                    if let Err(error) = responder.respond(response) {
                                        tracing::debug!(
                                            %id,
                                            operation = "elicitation_response",
                                            %error,
                                            "ACP elicitation responder was already closed"
                                        );
                                    }
                                }
                                Err(error) => {
                                    if let Err(error) = responder.respond_with_error(
                                        agent_client_protocol::Error::internal_error().data(
                                            serde_json::Value::String(format!(
                                                "serialize elicitation response: {error}"
                                            )),
                                        ),
                                    ) {
                                        tracing::debug!(
                                            %id,
                                            operation = "elicitation_response",
                                            %error,
                                            "ACP elicitation error responder was already closed"
                                        );
                                    }
                                }
                            },
                            None => {
                                if let Err(error) = responder.respond_with_error(
                                    agent_client_protocol::Error::request_cancelled(),
                                ) {
                                    tracing::debug!(
                                        %id,
                                        operation = "elicitation_cancel",
                                        %error,
                                        "ACP cancellation responder was already closed"
                                    );
                                }
                            }
                        }
                    });
                    return Ok(());
                }
                if grok::handles_exit_plan_mode(ext_harness, &method) {
                    let id = grok::plan_review_id(&bridge_elicitation_id, ext_review_ids.fetch_add(1, Ordering::Relaxed));
                    let review = normalized_plan_review(id.clone(), request.params());
                    let requesting_agent = request.params().get("sessionId")
                        .and_then(serde_json::Value::as_str)
                        .filter(|id| ext_parent_router.lock().expect("native agent router poisoned").is_child(id))
                        .unwrap_or_default().to_owned();
                    let answer_rx = handler_elicitations.register(review.clone(), requesting_agent, AwayRequest::Plan);
                    let pending = handler_elicitations.clone();
                    let events = ext_events.clone();
                    let turn_context = ext_parent_context.clone();
                    let cancellation = responder.cancellation();
                    mj_core::runtime::spawn(async move {
                        if events
                            .send(RuntimeEvent::ElicitationRequested { request: review.clone() })
                            .await
                            .is_err()
                        {
                            pending.remove(&id);
                            if let Err(error) =
                                responder.respond_with_error(relay_event_channel_error())
                            {
                                tracing::debug!(
                                    %id,
                                    operation = "plan_review_request",
                                    %error,
                                    "could not report a stopped relay coordinator to ACP"
                                );
                            }
                            return;
                        }
                        let response = await_elicitation_response(
                            &pending, &id, answer_rx, cancellation.cancelled(),
                        ).await;
                        if let Err(error) = emit_elicitation_resolution(
                            &events, &turn_context, &review,
                            response.as_ref().map_or("cancel", PendingAnswer::action_name),
                            response.as_ref().and_then(PendingAnswer::human),
                            None,
                        )
                            .await
                        {
                            tracing::debug!(
                                %id,
                                operation = "plan_review_resolved",
                                %error,
                                "could not report plan review response to relay coordinator"
                            );
                        }
                        if let Err(error) = responder.respond(response.map_or_else(
                            || serde_json::json!({ "outcome": "cancelled" }),
                            |response| grok::plan_response(response.harness_response()),
                        )) {
                            tracing::debug!(
                                %id,
                                operation = "plan_review_response",
                                %error,
                                "ACP plan review responder was already closed"
                            );
                        }
                    });
                    return Ok(());
                }
                ext_events
                    .send(RuntimeEvent::Warning {
                        message: unsupported_client_request_report(&method),
                    })
                    .await
                    .map_err(|_| relay_event_channel_error())?;
                responder.respond_with_error(
                    agent_client_protocol::Error::method_not_found()
                        .data(serde_json::Value::String(method)),
                )
            },
            agent_client_protocol::on_receive_request!(),
        )
        .connect_with(transport, |connection: ConnectionTo<Agent>| async move {
            match drive_connection(
                connection,
                &spec,
                requests,
                &events,
                terminals,
                session_elicitations,
                plan_implementation_slot,
                opened,
                agent_output_count,
                last_agent_message,
                live_history_enabled,
                native_session_used,
                session_open,
                grok_usage,
            )
            .await
            {
                Ok(native_session_id) => {
                    *restart_slot.lock().expect("ACP restart slot lock poisoned") =
                        native_session_id;
                    Ok(())
                }
                Err(error) => {
                    session_failed_flag.store(true, Ordering::Release);
                    Err(agent_client_protocol::Error::internal_error()
                        .data(serde_json::Value::String(format!("{error:#}"))))
                }
            }
        })
        .await;
    connected.map_err(|error| protocol_failure(error, !session_failed.load(Ordering::Acquire)))?;
    Ok(restart
        .lock()
        .expect("ACP restart slot lock poisoned")
        .take())
}

/// The input a tool call carried as text content, by tool call id, while the
/// call is open. Kimi sends no `rawInput` for a shell call: the input exists
/// only as a text block it streams as the call's content, growing to
/// `{"command": "..."}` (R4-10). The latest text replaces the earlier one,
/// and a finished call is forgotten.
#[derive(Clone, Default)]
pub(super) struct ToolCallContentInput(Arc<Mutex<BTreeMap<String, String>>>);

impl ToolCallContentInput {
    /// Open calls remembered at once; the oldest id is dropped past this.
    const OPEN_CALLS: usize = 64;

    pub(super) fn observe(&self, update: &SessionUpdate) {
        let (id, content, status) = match update {
            SessionUpdate::ToolCall(call) => {
                (&call.tool_call_id, Some(&call.content), Some(call.status))
            }
            SessionUpdate::ToolCallUpdate(call) => (
                &call.tool_call_id,
                call.fields.content.as_ref(),
                call.fields.status,
            ),
            _ => return,
        };
        let id = id.to_string();
        let mut texts = self.0.lock().expect("tool call input lock poisoned");
        if matches!(
            status,
            Some(
                agent_client_protocol::v1::schema::ToolCallStatus::Completed
                    | agent_client_protocol::v1::schema::ToolCallStatus::Failed
            )
        ) {
            texts.remove(&id);
            return;
        }
        if let Some(text) = content.and_then(|content| single_text_content(content)) {
            if !texts.contains_key(&id) && texts.len() >= Self::OPEN_CALLS {
                texts.pop_first();
            }
            texts.insert(id, text.to_owned());
        }
    }

    /// The JSON object the call's content spelled out, if it did.
    pub(super) fn input(&self, tool_call_id: &str) -> Option<serde_json::Value> {
        let texts = self.0.lock().expect("tool call input lock poisoned");
        json_object_text(texts.get(tool_call_id)?)
    }
}

fn single_text_content(
    content: &[agent_client_protocol::v1::schema::ToolCallContent],
) -> Option<&str> {
    match content {
        [agent_client_protocol::v1::schema::ToolCallContent::Content(block)] => {
            match &block.content {
                ContentBlock::Text(text) => Some(&text.text),
                _ => None,
            }
        }
        _ => None,
    }
}

fn json_object_text(text: &str) -> Option<serde_json::Value> {
    serde_json::from_str::<serde_json::Value>(text.trim())
        .ok()
        .filter(serde_json::Value::is_object)
}

/// What a permission request's tool call would run with: its `rawInput`, or
/// else the JSON its content spells out, in the request itself or streamed
/// for the same call before it.
pub(super) fn permission_tool_input(
    tool_call: &agent_client_protocol::v1::schema::ToolCallUpdate,
    streamed: &ToolCallContentInput,
) -> Option<serde_json::Value> {
    tool_call
        .fields
        .raw_input
        .clone()
        .or_else(|| {
            tool_call
                .fields
                .content
                .as_deref()
                .and_then(single_text_content)
                .and_then(json_object_text)
        })
        .or_else(|| streamed.input(&tool_call.tool_call_id.to_string()))
}

/// A permission form's text: the tool call's title, and the command it would
/// run when the title does not already show it. Kimi titles a shell request
/// just "Bash", which left the person approving a command they could not
/// see (I2-5).
pub(super) fn permission_title_with_command(
    title: &str,
    raw_input: Option<&serde_json::Value>,
) -> String {
    let command = raw_input.and_then(|input| {
        let value = input.get("command").or_else(|| input.get("cmd"))?;
        match value {
            serde_json::Value::String(command) => Some(command.trim().to_owned()),
            serde_json::Value::Array(parts) => {
                let parts: Vec<&str> = parts.iter().filter_map(serde_json::Value::as_str).collect();
                (!parts.is_empty()).then(|| parts.join(" "))
            }
            _ => None,
        }
    });
    match command {
        Some(command) if !command.is_empty() && !title.contains(&command) => {
            format!("{title}\n$ {command}")
        }
        _ => title.to_owned(),
    }
}

/// Cancels the session's prompt turn: stops its terminals, sends
/// `session/cancel`, then answers every pending tool permission request
/// `cancelled`. ACP requires that order of a client that cancels a turn, and
/// reserves `cancelled` for it.
pub(super) fn cancel_prompt_turn(
    connection: &ConnectionTo<Agent>,
    session_id: &SessionId,
    terminals: &TerminalRegistry,
    pending: &PendingElicitations,
) -> std::result::Result<(), agent_client_protocol::Error> {
    terminals.kill_live();
    pending.begin_withdrawal();
    let sent = connection.send_notification(CancelNotification::new(session_id.clone()));
    // Some agents (Kimi, I2-15) never withdraw the request themselves, which
    // left the form open on an idle session.
    withdraw_tool_permissions(pending);
    sent
}

/// Withdraws the turn's tool permission requests: every open form and every
/// Mjolnir guardian review in flight is answered `cancelled`, and so is one
/// that arrives later in the same turn (see
/// [`PendingElicitations::withdraw_tool_permissions`]).
pub(super) fn withdraw_tool_permissions(pending: &PendingElicitations) {
    pending.withdraw_tool_permissions();
}

/// The id prefix of a permission request shown as a form.
pub(super) use mj_core::elicitation::TOOL_PERMISSION_ID_PREFIX;

/// Describe a failed ACP connection. The hint about stray bridge output only
/// helps when the connection itself broke or could not parse what the bridge
/// wrote; an error the agent answered (such as a missing thread, I2-7) says
/// nothing about bridge stdout, and the hint would send the person the wrong
/// way.
pub(super) fn protocol_failure(
    error: agent_client_protocol::Error,
    connection_failed: bool,
) -> anyhow::Error {
    if connection_failed || error.code == agent_client_protocol::Error::parse_error().code {
        anyhow!(
            "ACP protocol failed: {error}; {}",
            super::BRIDGE_STDOUT_RULE
        )
    } else {
        anyhow!("ACP protocol failed: {error}")
    }
}

/// Stop reason reported for a turn the bridge rejected instead of finishing.
pub(crate) const PROMPT_ERROR_STOP_REASON: &str = "error";

/// The tool-call statuses ACP v1 defines. An adapter that sends anything else
/// (a Muse `cancelled`, say) makes the whole `session/update` unparseable.
pub(super) const ACP_TOOL_CALL_STATUSES: [&str; 4] =
    ["pending", "in_progress", "completed", "failed"];

/// If `update` is a `tool_call`/`tool_call_update` whose `status` is outside the
/// ACP v1 vocabulary, rewrite it to `failed` (the nearest legal terminal) in
/// place so the update parses and the tracked tool item settles instead of
/// stranding in_progress. Returns the replaced status when it coerced one.
pub(super) fn coerce_tool_call_status(update: &mut serde_json::Value) -> Option<String> {
    let object = update.as_object_mut()?;
    let kind = object
        .get("sessionUpdate")
        .and_then(|value| value.as_str())?;
    if kind != "tool_call" && kind != "tool_call_update" {
        return None;
    }
    let status = object
        .get("status")
        .and_then(|value| value.as_str())?
        .to_owned();
    if ACP_TOOL_CALL_STATUSES.contains(&status.as_str()) {
        return None;
    }
    object.insert(
        "status".to_owned(),
        serde_json::Value::String("failed".to_owned()),
    );
    Some(status)
}

/// Last resort when a tool update cannot be represented at all (for example an
/// unknown nested content type): build a minimal `tool_call_update` that
/// settles the named tool as `failed`, so a later completion the client can no
/// longer parse does not leave the card running forever.
pub(super) fn salvage_tool_call_update(update: &serde_json::Value) -> Option<SessionUpdate> {
    let object = update.as_object()?;
    let kind = object
        .get("sessionUpdate")
        .and_then(|value| value.as_str())?;
    if kind != "tool_call" && kind != "tool_call_update" {
        return None;
    }
    let tool_call_id = object.get("toolCallId").and_then(|value| value.as_str())?;
    serde_json::from_value(serde_json::json!({
        "sessionUpdate": "tool_call_update",
        "toolCallId": tool_call_id,
        "status": "failed",
    }))
    .ok()
}

/// The name of the silence bound's override, in one place.
pub(super) const TURN_STALL_TIMEOUT_VARIABLE: &str = "MJ_TURN_STALL_TIMEOUT_MS";

/// The name of the tool-call bound's override, in one place.
///
/// It was spelled one way here and another way in the message that tells a
/// user to set it, so the documented variable did nothing and the bound was
/// always the default. Everything that names it now reads this constant, and
/// `the_tool_call_bound_reads_the_variable_its_message_advertises` proves the
/// message and the lookup agree.
pub(super) const TOOL_CALL_STALL_TIMEOUT_VARIABLE: &str = "MJ_TURN_TOOL_STALL_TIMEOUT_MS";

/// A stall bound from the text of its environment variable.
///
/// Both bounds are opt-in. Unset, empty, unparseable and `0` all mean "no
/// bound"; only a positive number of milliseconds arms one. The permissive
/// parse is deliberate: a typo must not silently arm a watchdog that ends
/// turns. Pure so the rule can be tested without touching process-wide state.
pub(super) fn parse_stall_timeout(value: Option<&str>) -> Option<Duration> {
    let millis = value?.trim().parse::<u64>().unwrap_or_default();
    (millis > 0).then(|| Duration::from_millis(millis))
}

fn timeout_from_environment(name: &str) -> Option<Duration> {
    parse_stall_timeout(std::env::var(name).ok().as_deref())
}

/// The bounds a running turn is held to, both off unless configured.
///
/// Mjolnir does not guess that a quiet turn is a dead turn. Silence is not
/// evidence: a turn waiting on a slow first token or a twenty-minute build
/// sends nothing at all, and failing it destroys real work (#1020). The
/// optional turn classifier can identify an explicit request for user input; the
/// silence age is published as a fact for a person or an orchestrator to act
/// on (`mj_core::activity::ActivityState::silent_for_ms`).
///
/// An operator who wants a fixed timeout opts in per session, through the
/// worker's environment, by setting [`TURN_STALL_TIMEOUT_VARIABLE`] or
/// [`TOOL_CALL_STALL_TIMEOUT_VARIABLE`] to a positive number of milliseconds.
/// The bound then applies to every harness: none of them ends a turn Mjolnir
/// reports without the `session/prompt` reply, so none of them is a safe
/// exception.
pub(super) fn turn_stall_policy() -> mj_core::activity::StallPolicy {
    mj_core::activity::StallPolicy {
        silence: turn_stall_timeout(),
        tool_call: timeout_from_environment(TOOL_CALL_STALL_TIMEOUT_VARIABLE),
    }
}

pub(super) fn turn_stall_timeout() -> Option<Duration> {
    timeout_from_environment(TURN_STALL_TIMEOUT_VARIABLE)
}

/// What the watchdog knows about the running turn right now.
///
/// Only two facts bear on it, and both are shared handles the relay fills:
/// when anything last arrived, and which tool calls are open.
pub(super) fn turn_stall_facts(spec: &LaunchSpec) -> mj_core::activity::ActivityFacts {
    mj_core::activity::ActivityFacts {
        last_acp_activity_at_ms: spec.acp_activity.last_at_ms(),
        tools_in_flight: spec.tools_in_flight.snapshot(),
        ..mj_core::activity::ActivityFacts::default()
    }
}

/// The stop reason recorded for a turn the watchdog failed.
///
/// A reason of its own rather than the bare word "error", so `mj wait`, the
/// session summary and the recorded events all name what happened. Any stop
/// reason that is not a known completion already classifies as an error, so
/// nothing has to learn this string to keep working.
pub(super) const TURN_STALLED_STOP_REASON: &str = "harness_inactive";

/// The transcript message shown when a turn is failed for going silent. It says
/// what happened and what the user can do, because the work may already be
/// finished in the container even though mj never received it.
pub(super) fn turn_stall_message(
    harness: HarnessKind,
    verdict: &mj_core::activity::StallVerdict,
) -> String {
    let reason = match verdict {
        mj_core::activity::StallVerdict::Live => "mj stopped waiting for the harness".to_owned(),
        mj_core::activity::StallVerdict::Silent { silent_ms } => format!(
            "mj received no activity from the harness for {} while a turn was running and no \
             tool call was open, so it failed the turn",
            mj_core::activity::describe_duration(*silent_ms),
        ),
        mj_core::activity::StallVerdict::ToolCall {
            tool_call_id,
            running_ms,
            silent_ms,
        } => format!(
            "the tool call {tool_call_id} ran for {}, with no activity from the harness for {}, \
             which is past the limit on a single tool call, so mj failed the turn. Raise or \
             remove that limit with {TOOL_CALL_STALL_TIMEOUT_VARIABLE} (milliseconds, 0 removes \
             it)",
            mj_core::activity::describe_duration(*running_ms),
            mj_core::activity::describe_duration(*silent_ms),
        ),
    };
    turn_stall_transcript_message(harness, &reason)
}

fn turn_stall_transcript_message(harness: HarnessKind, reason: &str) -> String {
    format!(
        "The {name} turn stopped responding: {reason}. The work may already \
         be finished inside the container even though mj did not receive it.\n\
         - Inspect the workspace before discarding it: check `git status` and `git log` for edits \
         or a commit the model made.\n\
         - Resend your prompt to continue; the relay reconnects on the next prompt and clears any \
         tool card left running.\n\
         - If this keeps happening it is a known harness relay stall (mjolnir #1007).",
        name = harness.display_name(),
    )
}

/// The stop reason and the conversation warning for a prompt the harness
/// failed with a JSON-RPC error.
///
/// An exhausted usage limit ends the turn as `QuotaLimit`, the stop reason
/// that puts the session in the quota-blocked state with its notice, for
/// Claude, Kimi and Codex. Codex's bridge reports it as an internal error
/// naming `usageLimitExceeded` (launch finding J-25).
///
/// There is no warning when it would only repeat the turn's last agent
/// message: codex-acp streams Codex's own account of a failed turn as agent
/// text and then fails the prompt with the same sentence, which showed it
/// twice (R14-1). The turn's diagnostic still carries the error, and
/// credential sync reads it there when the warning is left out.
pub(super) fn prompt_error_outcome(
    harness: HarnessKind,
    error: &agent_client_protocol::Error,
    diagnostic: &mj_core::diagnostic::TurnDiagnostic,
    last_agent_message: &str,
) -> (String, Option<String>) {
    let stop_reason = failed_turn_stop_reason(harness, diagnostic);
    let warning = prompt_failure_warning(harness, error);
    let repeated = readable_prompt_error(error).is_some_and(|line| {
        warning == format!("prompt failed: {line}")
            && single_spaced(last_agent_message).contains(&line)
    });
    (stop_reason, (!repeated).then_some(warning))
}

/// The stop reason of a turn the bridge failed: a usage limit puts Claude,
/// Kimi and Codex sessions in the quota-blocked state, anything else is an error.
fn failed_turn_stop_reason(
    harness: HarnessKind,
    diagnostic: &mj_core::diagnostic::TurnDiagnostic,
) -> String {
    if matches!(
        harness,
        HarnessKind::Kimi | HarnessKind::Codex | HarnessKind::Claude
    ) && diagnostic.is_usage_limit()
    {
        mj_core::diagnostic::QUOTA_STOP_REASON.to_owned()
    } else {
        PROMPT_ERROR_STOP_REASON.to_owned()
    }
}

/// The stop reason and warning of a turn the bridge answered as an ordinary
/// end of turn but with a typed failure record (Claude and Codex do this
/// once Mjolnir asks for `sessionFailure`; issue 1217). The
/// bridge no longer streams the error as agent text, so the warning line is
/// the only place the conversation shows it.
pub(super) fn session_failure_outcome(
    diagnostic: &mj_core::diagnostic::TurnDiagnostic,
) -> (String, String) {
    let label = if diagnostic.is_usage_limit() {
        "prompt failed (usage limit reached)"
    } else {
        "prompt failed"
    };
    (
        if diagnostic.is_usage_limit() {
            mj_core::diagnostic::QUOTA_STOP_REASON.to_owned()
        } else {
            PROMPT_ERROR_STOP_REASON.to_owned()
        },
        format!("{label}: {}", single_spaced(&diagnostic.message)),
    )
}

/// The warning a failed prompt leaves in the conversation.
///
/// A bridge that puts its own sentence in the error's data (Codex does, with
/// `message` and `codexErrorInfo`) gets that sentence on one line rather than
/// "Internal error: " and the pretty-printed JSON; the caller logs the raw
/// error. When the raw text carries an authentication code and that line
/// does not, the warning keeps the raw text, because credential sync reads
/// the code from this warning.
pub(super) fn prompt_failure_warning(
    harness: HarnessKind,
    error: &agent_client_protocol::Error,
) -> String {
    // A usage limit is named as one before anything else: Kimi sends its
    // weekly limit as ACP `auth_required` with a 403 message (R4-7), and the
    // credential marker would both mislabel it and ask for a credential sync.
    if error.code == agent_client_protocol::ErrorCode::AUTH_REQUIRED {
        if mj_core::diagnostic::TurnDiagnostic::from_acp(error).is_usage_limit() {
            return format!("prompt failed (usage limit reached): {error}");
        }
        return format!("prompt failed ({PROMPT_AUTH_REQUIRED_MARKER}): {error}");
    }
    let raw = error.to_string();
    match readable_prompt_error(error) {
        // The raw text is kept only for an authentication code the readable
        // line would drop.
        Some(line)
            if mj_core::credentials::auth_failure_signature(harness, &line)
                || !mj_core::credentials::auth_failure_signature(harness, &raw) =>
        {
            format!("prompt failed: {line}")
        }
        _ => format!("prompt failed: {raw}"),
    }
}

/// One line for an error whose data says what went wrong: its `message`, or
/// the error's own message with the Codex error kind. `None` when the data
/// says nothing readable.
fn readable_prompt_error(error: &agent_client_protocol::Error) -> Option<String> {
    let data = error.data.as_ref()?;
    let line = match data.get("message").and_then(serde_json::Value::as_str) {
        Some(message) => message.to_owned(),
        None => format!(
            "{} ({})",
            error.message,
            mj_core::diagnostic::codex_error_kind(data)?
        ),
    };
    let line = single_spaced(&line);
    (!line.is_empty()).then_some(line)
}

/// `text` with every run of whitespace, line breaks included, as one space.
fn single_spaced(text: &str) -> String {
    text.split_whitespace().collect::<Vec<_>>().join(" ")
}

/// How much the agent has produced by working, over one ACP connection.
///
/// A turn reads it before and after to learn whether the harness did anything
/// the prompt asked for (#970). It is marked wherever the agent acts: the
/// session updates that carry its messages, thoughts, plans and tool calls,
/// and every request it makes of Mjolnir — a permission, a terminal, an
/// elicitation. Traffic a harness emits on its own schedule is excluded, so a
/// turn carrying only a command catalogue, a usage figure or a compaction
/// banner counts as having produced nothing.
#[derive(Clone, Default)]
pub(super) struct AgentOutputCount(Arc<AtomicU64>);

impl AgentOutputCount {
    pub(super) fn mark(&self) {
        self.0.fetch_add(1, Ordering::Release);
    }

    pub(super) fn get(&self) -> u64 {
        self.0.load(Ordering::Acquire)
    }
}

/// The text of the agent message the harness is streaming in this turn.
///
/// A failed prompt's warning is left out when it only repeats this message
/// (R14-1). A thought or a tool call ends the message, as it ends the agent's
/// row in the transcript, and each prompt starts with none.
#[derive(Clone, Default)]
pub(super) struct LastAgentMessage(Arc<Mutex<String>>);

impl LastAgentMessage {
    pub(super) fn observe(&self, update: &SessionUpdate) {
        let mut message = self.0.lock().expect("last agent message lock poisoned");
        match update {
            SessionUpdate::AgentMessageChunk(chunk) => {
                if let ContentBlock::Text(text) = &chunk.content {
                    message.push_str(&text.text);
                }
            }
            SessionUpdate::AgentThoughtChunk(_) | SessionUpdate::ToolCall(_) => message.clear(),
            _ => {}
        }
    }

    pub(super) fn clear(&self) {
        self.0
            .lock()
            .expect("last agent message lock poisoned")
            .clear();
    }

    pub(super) fn text(&self) -> String {
        self.0
            .lock()
            .expect("last agent message lock poisoned")
            .clone()
    }
}

/// What the person is told when the harness ended a turn without answering.
///
/// It leads with the stable marker `mj_core::credentials` matches on, then
/// says in plain language what happened and what to do. It deliberately does
/// not claim the prompt was dropped: Mjolnir cannot tell a prompt the harness
/// never acted on from one it acted on silently, and resending is the person's
/// decision because the harness may have done the work already.
pub(super) fn prompt_unanswered_message(harness: HarnessKind) -> String {
    format!(
        "{PROMPT_EMPTY_RESPONSE_MARKER}: {name} ended the turn without producing any message, \
         thought or tool call, so this prompt may never have been acted on. Check the workspace \
         before resending it, in case the work was done without being reported.",
        name = harness.display_name(),
    )
}

/// Whether the harness ended this turn without doing anything the prompt asked
/// for.
///
/// Only a turn the harness reported as finished is judged. A cancelled,
/// refused, token-limited or errored turn already reports its own ending, and
/// relabelling those would hide the reason they really ended. The counters
/// count agent output only (`mj_core::acp::session_update_is_agent_output`),
/// so a turn that ran a tool and said nothing counts as answered, while a turn
/// carrying only the harness's own banners counts as unanswered (#970).
pub(super) fn prompt_returned_without_updates(
    stop_reason: &StopReason,
    updates_before: u64,
    updates_after: u64,
) -> bool {
    *stop_reason == StopReason::EndTurn && updates_before == updates_after
}

#[allow(clippy::too_many_arguments)]
pub(super) async fn drive_connection(
    connection: ConnectionTo<Agent>,
    spec: &LaunchSpec,
    requests: &mut mpsc::Receiver<CommandRequest>,
    events: &crate::runtime_event_channel::RuntimeEventSender,
    terminals: TerminalRegistry,
    pending_elicitations: PendingElicitations,
    plan_implementation_slot: PlanImplementationSlot,
    opened: Arc<Mutex<Option<OpenedSession>>>,
    agent_output_count: AgentOutputCount,
    last_agent_message: LastAgentMessage,
    live_history_enabled: Arc<AtomicBool>,
    native_session_used: Arc<AtomicBool>,
    session_open: BridgeSessionOpen<'_>,
    grok_usage: grok_usage::Collector,
) -> Result<Option<SessionRestart>> {
    // Terminals belong to the connection. However the session ends — closed,
    // failed, or with its command channel dropped — their process groups must
    // not outlive it.
    let result = serve_session(
        &connection,
        spec,
        requests,
        events,
        &terminals,
        &pending_elicitations,
        &plan_implementation_slot,
        opened,
        &agent_output_count,
        &last_agent_message,
        &live_history_enabled,
        native_session_used,
        session_open,
        &grok_usage,
    )
    .await;
    pending_elicitations.close();
    terminals.shutdown(events).await;
    result
}

pub(super) async fn apply_cancel(
    connection: &ConnectionTo<Agent>,
    session_id: &SessionId,
    cancel_id: String,
    events: &crate::runtime_event_channel::RuntimeEventSender,
    terminals: &TerminalRegistry,
    pending: &PendingElicitations,
) -> Result<Option<String>> {
    let outcome = cancel_prompt_turn(connection, session_id, terminals, pending);
    report_cancel(events, cancel_id, outcome).await
}

pub(super) async fn report_cancel(
    events: &crate::runtime_event_channel::RuntimeEventSender,
    cancel_id: String,
    outcome: std::result::Result<(), agent_client_protocol::Error>,
) -> Result<Option<String>> {
    match outcome {
        Ok(()) => {
            emit_runtime_event(
                events,
                RuntimeEvent::CancelApplied {
                    request_id: cancel_id,
                },
            )
            .await?;
            Ok(None)
        }
        Err(error) => {
            tracing::warn!(%error, request_id = %cancel_id, "failed to send ACP cancel notification");
            let send_error = error.to_string();
            emit_runtime_event(
                events,
                RuntimeEvent::CommandRejected {
                    reason: mj_core::event_outcome::OutcomeReason::CommandFailed,
                    request_id: cancel_id,
                    message: format!("cancel ACP prompt: {error}"),
                },
            )
            .await?;
            Ok(Some(send_error))
        }
    }
}

pub(super) const SESSION_STEERING_METHOD: &str = "_session/steering";

pub(super) fn steering_supported_from_meta(
    meta: Option<&agent_client_protocol::v1::schema::Meta>,
) -> bool {
    meta.and_then(|meta| meta.get("steering"))
        .and_then(|steering| steering.get("supported"))
        .and_then(serde_json::Value::as_bool)
        .unwrap_or(false)
}

pub(super) enum PendingSteerMode {
    Rpc(
        Pin<
            Box<
                dyn Future<
                        Output = std::result::Result<
                            serde_json::Value,
                            agent_client_protocol::Error,
                        >,
                    > + Send,
            >,
        >,
    ),
    PromptPreparing(
        Pin<Box<dyn Future<Output = std::result::Result<Vec<ContentBlock>, String>> + Send>>,
    ),
    PromptSent(ActivePrompt),
}

pub(super) struct PendingSteer {
    pub(super) request_id: String,
    pub(super) queued_command_id: String,
    pub(super) mode: PendingSteerMode,
}

async fn resolve_steering_prompt(
    steering_prompt: ClaimedSteeringPrompt,
) -> std::result::Result<Vec<ContentBlock>, String> {
    let mut prompt = steering_prompt.prompt;
    if let Some(root) = steering_prompt.attachment_root {
        prompt = mj_core::runtime::spawn_blocking(move || -> Result<Vec<ContentBlock>> {
            mj_core::attachment::AttachmentStore::worker(&root).resolve(&mut prompt)?;
            Ok(prompt)
        })
        .await
        .map_err(|error| error.to_string())?
        .map_err(|error| error.to_string())?;
    }
    Ok(prompt)
}

pub(super) fn start_steer(
    connection: &ConnectionTo<Agent>,
    session_id: &SessionId,
    request_id: String,
    steering_prompt: ClaimedSteeringPrompt,
    use_prompt_steering: bool,
) -> PendingSteer {
    let connection = connection.clone();
    let session_id = session_id.clone();
    let queued_command_id = steering_prompt.queued_command_id.clone();
    let mode = if use_prompt_steering {
        if steering_prompt.attachment_root.is_some() {
            PendingSteerMode::PromptPreparing(Box::pin(resolve_steering_prompt(steering_prompt)))
        } else {
            PendingSteerMode::PromptSent(Box::pin(
                connection
                    .send_request(PromptRequest::new(session_id, steering_prompt.prompt))
                    .block_task(),
            ))
        }
    } else {
        PendingSteerMode::Rpc(Box::pin(async move {
            let prompt = resolve_steering_prompt(steering_prompt)
                .await
                .map_err(|error| {
                    agent_client_protocol::Error::internal_error()
                        .data(serde_json::Value::String(error))
                })?;
            let request = UntypedMessage {
                method: SESSION_STEERING_METHOD.to_owned(),
                params: serde_json::json!({ "sessionId": session_id, "prompt": prompt, "_meta": { "steering": { "idleBehavior": "promptRequired" } } }),
            };
            connection.send_request(request).block_task().await
        }))
    };
    PendingSteer {
        request_id,
        queued_command_id,
        mode,
    }
}

pub(super) async fn settle_steer(
    events: &crate::runtime_event_channel::RuntimeEventSender,
    pending: PendingSteer,
    outcome: std::result::Result<serde_json::Value, agent_client_protocol::Error>,
) -> Result<()> {
    match outcome
        .as_ref()
        .ok()
        .and_then(|value| value.get("outcome"))
        .and_then(serde_json::Value::as_str)
    {
        Some("injected") => {
            emit_runtime_event(
                events,
                RuntimeEvent::SteerApplied {
                    request_id: pending.request_id,
                    queued_command_id: pending.queued_command_id,
                },
            )
            .await?;
            Ok(())
        }
        // Sent with `idleBehavior: "promptRequired"`: the turn ended before
        // the bridge could inject, so the prompt stays queued for the next one.
        Some("promptRequired") => {
            emit_runtime_event(
                events,
                RuntimeEvent::SteerReturned {
                    request_id: pending.request_id,
                    queued_command_id: pending.queued_command_id,
                },
            )
            .await?;
            Ok(())
        }
        _ if outcome.as_ref().is_err_and(|error| {
            !matches!(
                error.code,
                agent_client_protocol::ErrorCode::INVALID_REQUEST
                    | agent_client_protocol::ErrorCode::INVALID_PARAMS
                    | agent_client_protocol::ErrorCode::METHOD_NOT_FOUND
                    | agent_client_protocol::ErrorCode::AUTH_REQUIRED
            )
        }) || outcome.as_ref().is_ok_and(|v| {
            !matches!(
                v.get("outcome").and_then(serde_json::Value::as_str),
                Some("failed")
            )
        }) =>
        {
            emit_runtime_event(
                events,
                RuntimeEvent::CommandInterrupted {
                    reason: mj_core::event_outcome::OutcomeReason::RuntimeFailure,
                    request_id: pending.request_id,
                    message: format!(
                        "Unexpected steering response; delivery is unconfirmed: {outcome:?}"
                    ),
                },
            )
            .await?;
            Ok(())
        }
        _ => {
            let message = match outcome {
                Ok(value) => {
                    format!("Steering was not confirmed: {value}. The prompt remains queued.")
                }
                Err(error) => format!("Steering failed: {error}. The prompt remains queued."),
            };
            emit_runtime_event(
                events,
                RuntimeEvent::CommandRejected {
                    reason: mj_core::event_outcome::OutcomeReason::CommandFailed,
                    request_id: pending.request_id,
                    message,
                },
            )
            .await?;
            Ok(())
        }
    }
}

/// Settle a steer still waiting for its acknowledgement when the prompt ends.
/// The acknowledgement normally follows at once; without it within two
/// seconds, delivery is reported as unconfirmed and the queued input is held.
pub(super) async fn settle_steer_at_turn_end(
    events: &crate::runtime_event_channel::RuntimeEventSender,
    pending_steer: &mut Option<PendingSteer>,
) -> Result<()> {
    let Some(mut pending) = pending_steer.take() else {
        return Ok(());
    };
    let PendingSteerMode::Rpc(ref mut response) = pending.mode else {
        unreachable!("prompt steering is promoted before turn end")
    };
    match tokio::time::timeout(Duration::from_secs(2), response.as_mut()).await {
        Ok(outcome) => settle_steer(events, pending, outcome).await,
        Err(_) => {
            emit_runtime_event(
                events,
                RuntimeEvent::CommandInterrupted { reason: mj_core::event_outcome::OutcomeReason::RuntimeFailure,
                    request_id: pending.request_id,
                    message: "Steering delivery unconfirmed after the turn ended; queued input is held for review".into(),
                },
            )
            .await
        }
    }
}

/// Discard requests left in the channel by the bridge that just restarted. See
/// the call site in [`serve_session`] for why nothing is reported back.
pub(super) fn drain_requests_from_the_previous_bridge(
    requests: &mut mpsc::Receiver<CommandRequest>,
) {
    while let Ok(request) = requests.try_recv() {
        let (variant, request_id) = match request {
            CommandRequest::Prompt { request_id, .. }
            | CommandRequest::PromptAttachments { request_id, .. } => ("Prompt", Some(request_id)),
            CommandRequest::ClearContext { request_id } => ("ClearContext", Some(request_id)),
            CommandRequest::SetConfig { request_id, .. } => ("SetConfig", Some(request_id)),
            CommandRequest::GoalControl { request_id, .. } => ("GoalControl", Some(request_id)),
            CommandRequest::SetSessionMode { request_id, .. } => {
                ("SetSessionMode", Some(request_id))
            }
            CommandRequest::RestoreExecutionMode { request_id } => {
                ("RestoreExecutionMode", Some(request_id))
            }
            CommandRequest::CancelTurnFor { request_id, .. } => ("CancelTurnFor", Some(request_id)),
            CommandRequest::CancelUnpromptedTurn { request_id, .. } => {
                ("CancelUnpromptedTurn", Some(request_id))
            }
            CommandRequest::Steer { request_id, .. } => ("Steer", Some(request_id)),
            CommandRequest::Cancel { request_id, .. } => ("Cancel", Some(request_id)),
            CommandRequest::Close { request_id } => ("Close", Some(request_id)),
            CommandRequest::ResolveElicitation { .. } => ("ResolveElicitation", None),
            CommandRequest::StopBackgroundTask { resolved, .. } => {
                let _ = resolved.send(Err("ACP bridge restarted before stopping task".into()));
                ("StopBackgroundTask", None)
            }
            CommandRequest::ReloadLaunchConfig { resolved, .. } => {
                let _ = resolved.send(ReloadResolution::refused(
                    "ACP bridge restarted before applying launch configuration".into(),
                ));
                ("ReloadLaunchConfig", None)
            }
        };
        tracing::debug!(
            operation = "acp_bridge_restart",
            variant,
            request_id = request_id.as_deref().unwrap_or("-"),
            "dropping a request queued for the previous ACP bridge"
        );
    }
}

/// Whether a failed `session/resume` or `session/load` failed because the
/// harness has no such native session. Only harnesses that defer writing a
/// session to disk until its first user message can report a session Mjolnir
/// believes it created; every other harness's reload failure means something
/// else, and the classifier answers `false` for them.
pub(super) fn harness_reports_missing_native_session(
    spec: &LaunchSpec,
    error: &anyhow::Error,
) -> bool {
    let Some(existing) = spec.resume_session.as_deref() else {
        return false;
    };
    mj_core::acp::error_reports_missing_native_session(spec.harness, existing, error)
}

fn selected_permission_decision(
    request: &RequestPermissionRequest,
    option_id: &agent_client_protocol::v1::schema::PermissionOptionId,
) -> Option<ManualPermissionDecision> {
    let option = request
        .options
        .iter()
        .find(|option| &option.option_id == option_id)?;
    match option.kind {
        PermissionOptionKind::AllowOnce | PermissionOptionKind::AllowAlways => {
            Some(ManualPermissionDecision::Allowed)
        }
        PermissionOptionKind::RejectOnce | PermissionOptionKind::RejectAlways => {
            Some(ManualPermissionDecision::Rejected)
        }
        _ => None,
    }
}

/// The original ACP responder closes the form; no later RPC can cancel a reused id.
async fn record_delegated_question(
    events: &crate::runtime_event_channel::RuntimeEventSender,
    request: ElicitationRequest,
) -> std::result::Result<(), agent_client_protocol::Error> {
    record_refused_question(events, request, "cancel").await
}

async fn record_refused_question(
    events: &crate::runtime_event_channel::RuntimeEventSender,
    request: ElicitationRequest,
    action: &str,
) -> std::result::Result<(), agent_client_protocol::Error> {
    let elicitation_id = request.id.clone();
    events
        .send(RuntimeEvent::ElicitationRequested { request })
        .await
        .map_err(|_| relay_event_channel_error())?;
    events
        .send(RuntimeEvent::ElicitationResolved {
            elicitation_id,
            action: action.into(),
            reply: None,
            answers: None,
            permission_decision: None,
        })
        .await
        .map_err(|_| relay_event_channel_error())
}
