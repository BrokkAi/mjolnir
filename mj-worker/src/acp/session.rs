use super::*;

/// Only an explicitly retryable stale turn, or an upstream runtime failure,
/// warrants replacing MiniMax's bridge after its prompt has returned.
fn mcode_prompt_needs_restart(
    harness: HarnessKind,
    error: &agent_client_protocol::Error,
    has_pending_elicitations: bool,
    cancelling: bool,
) -> bool {
    if harness != HarnessKind::Mcode || has_pending_elicitations || cancelling {
        return false;
    }
    let mut diagnostic = mj_core::diagnostic::TurnDiagnostic::from_acp(error);
    let raw = error.to_string();
    diagnostic.message = raw.clone();
    if matches!(
        error.code,
        agent_client_protocol::ErrorCode::AUTH_REQUIRED
            | agent_client_protocol::ErrorCode::REQUEST_CANCELLED
    ) || diagnostic.is_usage_limit()
        || mj_core::credentials::turn_diagnostic_reports_auth_failure(&diagnostic)
        || mj_core::credentials::auth_failure_signature(harness, &raw)
    {
        return false;
    }
    if let Some(data) = error.data.as_ref()
        && data.get("code").and_then(serde_json::Value::as_str) == Some("local_session_busy")
    {
        return mcode_stale_turn_timeout(error);
    }
    error.code == agent_client_protocol::ErrorCode::INTERNAL_ERROR
        && raw.contains("MiniMax Code Runtime failed:")
        && raw.contains("upstream error:")
}

fn mcode_stale_turn_timeout(error: &agent_client_protocol::Error) -> bool {
    error.data.as_ref().is_some_and(|data| {
        data.get("code").and_then(serde_json::Value::as_str) == Some("local_session_busy")
            && data.get("retryable").and_then(serde_json::Value::as_bool) == Some(true)
            && data.get("reason").and_then(serde_json::Value::as_str) == Some("turn-wait-timeout")
    })
}

fn mcode_restart_after_prompt(
    harness: HarnessKind,
    response: &std::result::Result<PromptResponse, agent_client_protocol::Error>,
    pending: bool,
    cancelling: bool,
    already_restarted: &mut bool,
) -> bool {
    let stale = matches!(response, Err(error) if mcode_stale_turn_timeout(error));
    let restart = matches!(response, Err(error) if mcode_prompt_needs_restart(harness, error, pending, cancelling))
        && !(stale && *already_restarted);
    if !stale {
        *already_restarted = false;
    } else if restart {
        *already_restarted = true;
    }
    restart
}

async fn fold_antigravity_segment(
    events: &crate::runtime_event_channel::RuntimeEventSender,
    accumulated: &mut Option<mj_core::usage::TokenUsage>,
    response: &PromptResponse,
    whole_turn: bool,
) -> Result<()> {
    let Some(raw) = response.usage.clone() else {
        return Ok(());
    };
    let meta = raw.meta.clone();
    let mut usage = mj_core::usage::TokenUsage::from_acp(HarnessKind::Antigravity, raw);
    if whole_turn && let Err(error) = antigravity_usage::normalize(&mut usage, meta.as_ref()) {
        emit_runtime_event(events, RuntimeEvent::Warning { message: format!("Antigravity usage could not be reconciled; turn accounting is incomplete: {error:#}") }).await?;
    }
    merge_segment_usage(accumulated, Some(usage));
    Ok(())
}

fn merge_segment_usage(
    accumulated: &mut Option<mj_core::usage::TokenUsage>,
    usage: Option<mj_core::usage::TokenUsage>,
) {
    let Some(usage) = usage else { return };
    let Some(total) = accumulated.as_mut() else {
        *accumulated = Some(usage);
        return;
    };
    total.total_tokens = total.total_tokens.saturating_add(usage.total_tokens);
    total.input_tokens = total.input_tokens.saturating_add(usage.input_tokens);
    total.output_tokens = total.output_tokens.saturating_add(usage.output_tokens);
    fn sum(a: Option<u64>, b: Option<u64>) -> Option<u64> {
        match (a, b) {
            (None, None) => None,
            (a, b) => Some(a.unwrap_or(0).saturating_add(b.unwrap_or(0))),
        }
    }
    total.thought_tokens = sum(total.thought_tokens, usage.thought_tokens);
    total.cached_read_tokens = sum(total.cached_read_tokens, usage.cached_read_tokens);
    total.cached_write_tokens = sum(total.cached_write_tokens, usage.cached_write_tokens);
    if total.scope != mj_core::usage::UsageScope::Turn
        || usage.scope != mj_core::usage::UsageScope::Turn
    {
        total.scope = mj_core::usage::UsageScope::Unspecified;
    }
    total.provider_details = None;
}

enum SteerOutcome {
    Rpc(std::result::Result<serde_json::Value, agent_client_protocol::Error>),
    Preparing(std::result::Result<Vec<ContentBlock>, String>),
    Sent(std::result::Result<PromptResponse, agent_client_protocol::Error>),
}

async fn settle_prompt_steer_response(
    events: &crate::runtime_event_channel::RuntimeEventSender,
    request_id: String,
    queued_command_id: String,
    response: &PromptResponse,
) -> Result<()> {
    let event = if mj_core::diagnostic::SessionFailure::from_meta(response.meta.as_ref())
        .filter(mj_core::diagnostic::SessionFailure::is_error)
        .is_some()
    {
        RuntimeEvent::CommandInterrupted {
            request_id,
            reason: mj_core::event_outcome::OutcomeReason::RuntimeFailure,
            message: "Steering delivery is unconfirmed: the harness reported a session failure"
                .into(),
        }
    } else if response.stop_reason == StopReason::Cancelled {
        RuntimeEvent::CommandInterrupted {
            request_id,
            reason: mj_core::event_outcome::OutcomeReason::RequestedCancellation,
            message: "Steering delivery is unconfirmed: the steering prompt was cancelled; queued input is held for review"
                .into(),
        }
    } else {
        RuntimeEvent::SteerApplied {
            request_id,
            queued_command_id,
        }
    };
    emit_runtime_event(events, event).await
}

async fn return_preparing_steer(
    events: &crate::runtime_event_channel::RuntimeEventSender,
    pending_steer: &mut Option<PendingSteer>,
    steering_deadline: &mut Option<tokio::time::Instant>,
) -> Result<()> {
    if pending_steer
        .as_ref()
        .is_some_and(|pending| matches!(pending.mode, PendingSteerMode::PromptPreparing(_)))
    {
        let pending = pending_steer.take().expect("preparing steer present");
        *steering_deadline = None;
        emit_runtime_event(
            events,
            RuntimeEvent::SteerReturned {
                request_id: pending.request_id,
                queued_command_id: pending.queued_command_id,
            },
        )
        .await?;
    }
    Ok(())
}

async fn report_prompt_steer_error(
    events: &crate::runtime_event_channel::RuntimeEventSender,
    request_id: String,
    error: &agent_client_protocol::Error,
) -> Result<()> {
    let definite = matches!(
        error.code,
        agent_client_protocol::ErrorCode::INVALID_REQUEST
            | agent_client_protocol::ErrorCode::INVALID_PARAMS
            | agent_client_protocol::ErrorCode::METHOD_NOT_FOUND
            | agent_client_protocol::ErrorCode::AUTH_REQUIRED
    ) || error.message.contains("Can't add this prompt to session")
        || error
            .message
            .contains("waiting for a permission or question answer");
    let event = if definite {
        RuntimeEvent::CommandRejected {
            request_id,
            reason: mj_core::event_outcome::OutcomeReason::CommandFailed,
            message: format!("Steering failed: {error}. The prompt remains queued."),
        }
    } else {
        RuntimeEvent::CommandInterrupted {
            request_id,
            reason: mj_core::event_outcome::OutcomeReason::RuntimeFailure,
            message: format!("Steering delivery is unconfirmed: {error}"),
        }
    };
    emit_runtime_event(events, event).await
}

async fn report_previous_prompt(
    events: &crate::runtime_event_channel::RuntimeEventSender,
    accumulated: &mut Option<mj_core::usage::TokenUsage>,
    response: &std::result::Result<PromptResponse, agent_client_protocol::Error>,
    whole_turn: bool,
    harness: HarnessKind,
    last_message: &str,
) -> Result<()> {
    match response {
        Ok(resp) => {
            fold_antigravity_segment(events, accumulated, resp, whole_turn).await?;
            if let Some(failure) =
                mj_core::diagnostic::SessionFailure::from_meta(resp.meta.as_ref())
                    .filter(mj_core::diagnostic::SessionFailure::is_error)
            {
                let diagnostic =
                    mj_core::diagnostic::TurnDiagnostic::from_session_failure(&failure);
                let (_, message) = session_failure_outcome(&diagnostic);
                emit_runtime_event(events, RuntimeEvent::Warning { message }).await?;
            }
        }
        Err(error) => {
            let diagnostic = mj_core::diagnostic::TurnDiagnostic::from_acp(error);
            let (_, warning) = prompt_error_outcome(harness, error, &diagnostic, last_message);
            if let Some(message) = warning {
                emit_runtime_event(events, RuntimeEvent::Warning { message }).await?;
            }
        }
    }
    Ok(())
}

/// Keep evidence from the ACP response before the worker records a text error.
fn startup_request_error(error: agent_client_protocol::Error, step: &str) -> anyhow::Error {
    let diagnostic = mj_core::diagnostic::TurnDiagnostic::from_acp(&error);
    let auth_failure = !diagnostic.is_usage_limit()
        && (error.code == agent_client_protocol::ErrorCode::AUTH_REQUIRED
            || mj_core::credentials::turn_diagnostic_reports_auth_failure(&diagnostic));
    let error = anyhow::Error::new(error);
    if auth_failure {
        error.context(format!(
            "{step} ({})",
            mj_core::acp::PROMPT_AUTH_REQUIRED_MARKER
        ))
    } else {
        error.context(step.to_owned())
    }
}

/// The name the worker gives an agent as its ACP client. It is the name of
/// the package that ships the worker program, which this library was once
/// part of; agents and their logs have always seen this name.
pub(super) const CLIENT_NAME: &str = "brokk-mj-worker";

/// Record possible native history only when the prompt is ready to be sent.
async fn record_prompt_use(
    opened: &Arc<Mutex<Option<OpenedSession>>>,
    events: &crate::runtime_event_channel::RuntimeEventSender,
) -> Result<()> {
    // Mark before sending: even a failed reply cannot prove the
    // agent did not receive and persist this prompt.
    let mut first_use = false;
    if let Some(opened) = opened
        .lock()
        .expect("opened session lock poisoned")
        .as_mut()
    {
        first_use = !opened.native_session_used.swap(true, Ordering::AcqRel);
    }
    // Persist the same fact durably, once, so a restart after this
    // prompt never treats the thread as an empty one to replace.
    if first_use {
        emit_runtime_event(events, RuntimeEvent::NativeSessionUsed).await?;
    }
    Ok(())
}

/// Marks the boundary between a provider's replay of old history and the live
/// history of this connection. Loading suppresses conversation replay, while
/// current session metadata always passes. Every open path marks this boundary
/// before accepting new conversation content.
pub(super) fn accept_live_history(live_history_enabled: &AtomicBool) {
    live_history_enabled.store(true, Ordering::Release);
}

/// Sends `session/load` and decides the replay boundary where its response sits
/// in the connection's incoming message order.
///
/// The SDK's dispatch loop hands the next notification to its handler as soon
/// as the response has been routed. A bridge that sends live updates right
/// behind the response (Claude Code cycles that ran before the first prompt,
/// for example) would therefore reach the notification handler before this
/// session task resumed and flipped a flag. An ordered result callback runs
/// inside the dispatch loop and holds it, so `ReplayCommit` and the flag change
/// happen before any later notification is handled and every earlier one was
/// handled as replay. The notification handler reads the flag; this callback
/// is its only writer for `session/load`. A failed load decides nothing: the
/// caller owns that error path.
async fn load_at_replay_boundary(
    connection: &ConnectionTo<Agent>,
    request: LoadSessionRequest,
    events: &crate::runtime_event_channel::RuntimeEventSender,
    native_children: bool,
    live_history_enabled: &Arc<AtomicBool>,
) -> std::result::Result<
    <LoadSessionRequest as agent_client_protocol::JsonRpcRequest>::Response,
    agent_client_protocol::Error,
> {
    let (result_tx, result_rx) = tokio::sync::oneshot::channel();
    let events = events.clone();
    let live_history_enabled = live_history_enabled.clone();
    connection
        .prepare_request(request)
        .on_receiving_result(async move |result| {
            if result.is_ok() {
                if native_children
                    && events
                        .send(RuntimeEvent::NativeAgent {
                            event: mj_core::native_agent::NativeAgentEvent::ReplayCommit,
                        })
                        .await
                        .is_err()
                {
                    // Give the session task the real cause; a dropped sender
                    // would read as the connection ending.
                    let _ = result_tx.send(Err(relay_event_channel_error()));
                    return Err(relay_event_channel_error());
                }
                accept_live_history(&live_history_enabled);
            }
            // The session task may have gone away; the connection ends then.
            let _ = result_tx.send(result);
            Ok(())
        })?;
    result_rx.await.map_err(|_| {
        agent_client_protocol::Error::internal_error().data(serde_json::Value::String(
            "ACP connection ended before the session/load response was delivered".into(),
        ))
    })?
}

/// How long after a session opens OpenCode needs before its tool registry has
/// reloaded for the MCP servers it was given: its 100 ms debounce, doubled and
/// rounded up.
const OPENCODE_TOOL_REGISTRY_SETTLE: Duration = Duration::from_millis(250);

/// Whether an OpenCode that named itself `agent_version` in `initialize` may
/// still start a turn before its MCP tools are registered. OpenCode 2.2.6 and
/// later wait for starting MCP servers before each model call
/// (anomalyco/opencode#60490); an older one, such as the 2.2.1 in a container
/// built from an older image, does not. A missing or unparseable version takes
/// the safe side and counts as older.
fn opencode_may_miss_first_prompt_tools(agent_version: Option<&str>) -> bool {
    const FIXED_IN: [u64; 3] = [2, 2, 6];
    let parsed = agent_version.and_then(|version| {
        let mut parts = version.trim_start_matches('v').splitn(3, '.');
        let mut next = |last: bool| {
            let part = parts.next()?;
            let digits = if last {
                part.split(['-', '+']).next()?
            } else {
                part
            };
            digits.parse::<u64>().ok()
        };
        Some([next(false)?, next(false)?, next(true)?])
    });
    parsed.is_none_or(|version| version < FIXED_IN)
}

#[allow(clippy::too_many_arguments)]
pub(super) async fn serve_session(
    connection: &ConnectionTo<Agent>,
    spec: &LaunchSpec,
    requests: &mut mpsc::Receiver<CommandRequest>,
    events: &crate::runtime_event_channel::RuntimeEventSender,
    terminals: &TerminalRegistry,
    pending_elicitations: &PendingElicitations,
    plan_implementation_slot: &PlanImplementationSlot,
    opened: Arc<Mutex<Option<OpenedSession>>>,
    agent_output_count: &AgentOutputCount,
    last_agent_message: &LastAgentMessage,
    live_history_enabled: &Arc<AtomicBool>,
    native_session_used: Arc<AtomicBool>,
    session_open: BridgeSessionOpen<'_>,
    grok_usage: &grok_usage::Collector,
) -> Result<Option<SessionRestart>> {
    let mut meta = serde_json::Map::new();
    meta.insert("terminal_output".into(), serde_json::Value::Bool(true));
    meta.insert(
        "terminal_output_delta".into(),
        serde_json::Value::Bool(true),
    );
    if spec.harness == HarnessKind::Codex {
        meta.insert("execution".into(), serde_json::json!({"version":1}));
    }
    if matches!(spec.harness, HarnessKind::Claude | HarnessKind::Codex) {
        let mut air_capabilities = vec!["asyncTasks", "nativeSubagentSessions", "sessionFailure"];
        if spec.harness == HarnessKind::Claude {
            air_capabilities.push("backgroundSubagents");
        }
        meta.insert(
            "jetbrains".into(),
            serde_json::json!({
                "air": {
                    "version": 1,
                    // `sessionFailure` makes adapters report a failed turn
                    // with a typed record instead of an ordinary end of turn
                    // whose error is agent text (issue 1217).
                    "capabilities": air_capabilities
                }
            }),
        );
    }
    // Kimi routes every shell call through the client's terminal surface and
    // has no local fallback, so this capability is what makes Bash work.
    let capabilities = ClientCapabilities::new()
        .terminal(true)
        .elicitation(ElicitationCapabilities::new().form(ElicitationFormCapabilities::new()))
        .meta(meta);
    let initialized = connection
        .send_request(
            InitializeRequest::new(ProtocolVersion::V1)
                .client_info(
                    Implementation::new(CLIENT_NAME, env!("CARGO_PKG_VERSION")).title("Mjolnir"),
                )
                .client_capabilities(capabilities),
        )
        .block_task()
        .await;
    spec.acp_activity.mark();
    let initialized =
        initialized.map_err(|error| startup_request_error(error, "initialize ACP bridge"))?;
    if initialized.protocol_version != ProtocolVersion::V1 {
        bail!(
            "ACP bridge negotiated unsupported protocol {:?}",
            initialized.protocol_version
        );
    }
    let advertised_air_capabilities = initialized
        .meta
        .as_ref()
        .and_then(|meta| meta.get("jetbrains"))
        .and_then(|value| value.get("air"))
        .and_then(|value| value.get("capabilities"))
        .and_then(serde_json::Value::as_array);
    let native_children_supported = advertised_air_capabilities.is_some_and(|capabilities| {
        capabilities
            .iter()
            .any(|value| value == "nativeSubagentSessions")
    });
    let background_subagents_supported = advertised_air_capabilities.is_some_and(|capabilities| {
        capabilities
            .iter()
            .any(|value| value == "backgroundSubagents")
    });
    let meta_steering_supported = steering_supported_from_meta(initialized.meta.as_ref());
    let use_prompt_steering = spec.harness == HarnessKind::Antigravity && !meta_steering_supported;
    let steering_supported = meta_steering_supported || use_prompt_steering;
    let availability_supported = initialized
        .meta
        .as_ref()
        .and_then(|m| m.get("nativeSubagentAvailability"))
        .and_then(|v| v.get("supported"))
        .and_then(serde_json::Value::as_bool)
        == Some(true);

    let opencode_whole_turns = spec.harness == HarnessKind::OpenCode
        && opencode_usage::reports_whole_turns(
            initialized
                .agent_info
                .as_ref()
                .map(|info| info.version.as_str()),
        );
    let antigravity_whole_turns = spec.harness == HarnessKind::Antigravity
        && antigravity_usage::reports_whole_turns(
            initialized
                .agent_info
                .as_ref()
                .map(|info| info.version.as_str()),
        );

    emit_runtime_event(
        events,
        RuntimeEvent::Connected {
            agent_name: initialized
                .agent_info
                .as_ref()
                .map(|info| info.name.clone()),
            agent_version: initialized
                .agent_info
                .as_ref()
                .map(|info| info.version.clone()),
            protocol_version: Some(initialized.protocol_version),
            capabilities: Some(Box::new(initialized.agent_capabilities.clone())),
            agent_info: initialized.agent_info.clone(),
            steering_supported: Some(steering_supported),
        },
    )
    .await?;

    let mcp_available = !spec.harness.mcp_servers_need_advertised_http()
        || initialized.agent_capabilities.mcp_capabilities.http;
    let instructions = instructions::compose(spec, mcp_available, events).await?;
    let system_prompt = instructions::deliver(
        spec,
        &initialized.agent_capabilities,
        initialized
            .agent_info
            .as_ref()
            .map(|info| info.version.as_str()),
        instructions,
        events,
    )
    .await?;

    let directories =
        SessionDirectories::negotiate(spec, &initialized.agent_capabilities.session_capabilities);
    if let Some(message) = directories.notice.clone() {
        emit_runtime_event(events, RuntimeEvent::Warning { message }).await?;
    }

    if spec.harness == HarnessKind::Claude && !background_subagents_supported {
        emit_runtime_event(events, RuntimeEvent::Warning {
            message: "This Claude adapter does not advertise backgroundSubagents. Foreground completion requires claude-agent-acp 0.95.0 or later; upgrade the container or worker to let prompts finish while background agents run.".into(),
        }).await?;
    }

    if matches!(spec.harness, HarnessKind::Claude | HarnessKind::Codex)
        && !native_children_supported
    {
        emit_runtime_event(events, RuntimeEvent::Warning {
            message: "This adapter does not advertise native agent sessions; native agent details are unavailable.".into(),
        }).await?;
    }

    let air_goal = initialized
        .meta
        .as_ref()
        .and_then(|meta| meta.get("jetbrains"))
        .and_then(|jetbrains| jetbrains.get("air"))
        .and_then(|air| air.get("goal"));
    let capability = air_goal.and_then(|value| {
        match serde_json::from_value::<mj_core::goal::GoalCapability>(value.clone()) {
            Ok(capability) => Some(capability),
            Err(error) => {
                tracing::warn!(%error, "adapter advertised malformed goal controls");
                None
            }
        }
    });
    let goal_pause_supported = capability
        .as_ref()
        .is_some_and(|capability| capability.supports(mj_core::goal::GoalControlAction::Pause))
        && air_goal
            .and_then(|goal| goal.get("resumePolicies"))
            .and_then(serde_json::Value::as_array)
            .is_some_and(|policies| policies.iter().any(|policy| policy == "pause"));
    let goal_resume_supported = capability
        .as_ref()
        .is_some_and(|capability| capability.supports(mj_core::goal::GoalControlAction::Resume));
    let reopening_codex = spec.harness == HarnessKind::Codex
        && spec.resume_session.is_some()
        && !session_open.replace_unused_codex_thread;
    let (asking_goal_recovery, has_active_goal) = {
        let recovery = spec.goal_recovery.lock().expect("goal lock poisoned");
        (
            recovery.asking(),
            recovery
                .state
                .snapshot
                .as_ref()
                .is_some_and(mj_core::goal::GoalSnapshot::active),
        )
    };
    let needs_goal_pause = (reopening_codex && capability.is_some() && has_active_goal)
        || (goal_resume_supported && asking_goal_recovery);
    ensure!(
        !needs_goal_pause || goal_pause_supported,
        "the installed adapter cannot pause a stored goal before reopening; update the adapter"
    );
    let goal_recovery_supported = goal_pause_supported && goal_resume_supported;
    goal::publish(
        spec,
        events,
        serde_json::json!({"mjGoalCapability": &capability}),
    )
    .await?;

    // Kept on the wire for older workers; no harness can lose native
    // continuity this way any more.
    let native_continuity_lost = false;
    // The MCP servers the request that opened the session carried.
    let mut offered_mcp_servers = 0;
    let has_goal = codex_has_goal(spec);
    let loaded_session = if let Some(existing) = &spec.resume_session
        && session_open.replace_unused_codex_thread
    {
        // This bridge starts a new app-server. Codex keeps an unused thread
        // in the old process until its first turn writes a rollout. The
        // history evidence proves no turn reached this thread, so there is no history
        // to recover and no need to ask Codex to load it.
        emit_runtime_event(
            events,
            RuntimeEvent::Warning {
                message: format!(
                    "Codex session {existing} was never used; continuing in a new empty session"
                ),
            },
        )
        .await?;
        if native_children_supported {
            // Publish the empty replay the missing-thread fallback publishes,
            // so staging left by an abandoned load cannot hide the
            // replacement's native children.
            for event in [
                mj_core::native_agent::NativeAgentEvent::ReplayBegin,
                mj_core::native_agent::NativeAgentEvent::ReplayCommit,
            ] {
                emit_runtime_event(events, RuntimeEvent::NativeAgent { event }).await?;
            }
        }
        None
    } else if let Some(existing) = &spec.resume_session {
        let session_id = SessionId::from(existing.clone());
        // Native children require replay to recover identity and transcripts.
        // Other adapters can resume without replaying the parent's history.
        let native_children = native_children_supported
            && matches!(spec.harness, HarnessKind::Claude | HarnessKind::Codex);
        if native_children {
            emit_runtime_event(
                events,
                RuntimeEvent::NativeAgent {
                    event: mj_core::native_agent::NativeAgentEvent::ReplayBegin,
                },
            )
            .await?;
        }
        let reloaded = if !native_children
            && initialized
                .agent_capabilities
                .session_capabilities
                .resume
                .is_some()
        {
            // `session/resume` does not replay, so everything it sends is live.
            accept_live_history(live_history_enabled);
            let request = resume_session_request(
                spec,
                &directories.accepted,
                session_id.clone(),
                system_prompt.clone(),
            );
            offered_mcp_servers = request.mcp_servers.len();
            let resumed = connection.send_request(request).block_task().await;
            spec.acp_activity.mark();
            resumed
                .with_context(|| format!("resume ACP session {existing}"))
                .map(|resumed| (resumed.meta, resumed.config_options, resumed.modes))
        } else {
            let request = load_session_request(
                spec,
                &directories.accepted,
                session_id.clone(),
                system_prompt.clone(),
            );
            offered_mcp_servers = request.mcp_servers.len();
            let loaded = load_at_replay_boundary(
                connection,
                request,
                events,
                native_children,
                live_history_enabled,
            )
            .await;
            spec.acp_activity.mark();
            loaded
                .with_context(|| format!("load ACP session {existing}"))
                .map(|loaded| (loaded.meta, loaded.config_options, loaded.modes))
        };
        // For threads that must be loaded first, a typed missing-session
        // error can confirm that the harness has no record of an unused thread.
        let reloaded = match reloaded {
            // The replay boundary, including its `ReplayCommit`, was already
            // decided where the load response arrived.
            Ok(reloaded) => Some(reloaded),
            Err(error) => {
                if !harness_reports_missing_native_session(spec, &error) {
                    return Err(error);
                }
                let harness = spec.harness.display_name();
                if spec.native_session_history == NativeSessionHistory::MayHaveHistory || has_goal {
                    return Err(error.context(format!(
                        "{harness} has no native history for session {existing}; the existing \
                         conversation or goal cannot be resumed. The session, checkout, and \
                         Mjolnir transcript were kept; read the transcript, export any work, and \
                         start a fresh session instead of retrying Resume."
                    )));
                }
                emit_runtime_event(
                    events,
                    RuntimeEvent::Warning {
                        message: format!(
                            "{harness} has no native session {existing} and this session never \
                             used it; continuing in a new empty session"
                        ),
                    },
                )
                .await?;
                if native_children {
                    // The missing session was proven unused. Publish the empty
                    // replay before routing children of its replacement live.
                    emit_runtime_event(
                        events,
                        RuntimeEvent::NativeAgent {
                            event: mj_core::native_agent::NativeAgentEvent::ReplayCommit,
                        },
                    )
                    .await?;
                }
                None
            }
        };
        match reloaded {
            Some((loaded_meta, config_options, modes)) => {
                if capability.is_some()
                    && let Some(meta) = loaded_meta.as_ref()
                {
                    goal::publish(spec, events, serde_json::Value::Object(meta.clone())).await?;
                }
                Some((session_id, config_options, modes))
            }
            None => None,
        }
    } else {
        None
    };
    let (session_id, config_options, modes, resumed) = if let Some((id, options, modes)) =
        loaded_session
    {
        (id, options, modes, true)
    } else {
        // A new native session has no history to replay, whether this is a
        // first launch or a resume that replaced an unused session. Without
        // this, a fallback from a failed reload dropped every reply the new
        // session sent for the rest of the worker's life (R8-1).
        accept_live_history(live_history_enabled);
        let request = new_session_request(spec, &directories.accepted, true, system_prompt.clone());
        offered_mcp_servers = request.mcp_servers.len();
        let created = connection.send_request(request).block_task().await;
        spec.acp_activity.mark();
        let created =
            created.map_err(|error| startup_request_error(error, "create ACP session"))?;
        if capability.is_some()
            && let Some(meta) = created.meta.as_ref()
        {
            goal::publish(spec, events, serde_json::Value::Object(meta.clone())).await?;
        }
        (
            created.session_id,
            created.config_options,
            created.modes,
            false,
        )
    };
    // OpenCode before 2.2.6 reloads its tool registry on a 100 ms debounce
    // after an MCP server connects, and signals nobody when it is done. A
    // prompt that starts a turn inside that window misses the `mj-agents` and
    // `mj-memory` tools (measured on 2.2.1: prompts 0-80 ms after `tools/list`
    // missed them almost always, prompts at 120 ms or later had them). So the
    // first prompt to such a bridge waits until OPENCODE_TOOL_REGISTRY_SETTLE
    // has passed since the open returned.
    let mut first_prompt_not_before = (spec.harness == HarnessKind::OpenCode
        && opencode_may_miss_first_prompt_tools(
            initialized
                .agent_info
                .as_ref()
                .map(|info| info.version.as_str()),
        ))
    .then(|| tokio::time::Instant::now() + OPENCODE_TOOL_REGISTRY_SETTLE);

    // An adapter that withholds the servers it was offered says so only in
    // its log. Checked after the open, because a Muse host that could not
    // start also withholds the grant, and the open's error carries that host's
    // own diagnostic. A container keeps the adapter it was created with, so a
    // session from an older image continues without the tools and says so. A
    // reviewer does not: it is told to inspect the change with its analyzer
    // tools, and reviewing without them is the degraded review the review
    // design refuses.
    if offered_mcp_servers > 0 && !mcp_available {
        let remedy = format!(
            "Managed targets install muse-acp {}; on a container target, suspend and resume the session after updating its image to one with a compatible Muse runtime",
            mj_core::harness_runtime::MUSE_ACP_VERSION
        );
        if !spec.extra_mcp_servers.is_empty() {
            bail!(
                "this Muse runtime does not accept MCP servers, so a Muse reviewer here would run without its analyzer tools. {remedy}."
            );
        }
        emit_runtime_event(
            events,
            RuntimeEvent::Warning {
                message: format!(
                    "This session's Muse runtime does not accept MCP servers, so Mjolnir's session-history and other MCP tools are unavailable in it. {remedy}."
                ),
            },
        )
        .await?;
    }

    if availability_supported {
        native_agents::refresh_availability(connection, &session_id, events).await?;
    }

    // Launch flags and environment are applied before the bridge starts. ACP
    // modes are selected after the session exists, before any prompt can run.
    let enforcement = session_enforcement(spec);
    let mut config_options = config_options.unwrap_or_default();
    normalize_config_options(spec.harness, &mut config_options)?;
    let mut modes = modes;
    // Model selection can replace the effort catalogue. Both must be
    // restored before SessionConfigured releases queued prompts. They are
    // restored before the execution mode, because a harness judges a mode
    // against the model the session runs: the Claude adapter answers Auto on
    // a model without it with Accept edits. On `session/new` that adapter
    // describes its default model until a model is selected, whatever model
    // Claude Code started on, so a mode asked for first was judged against
    // the wrong model and Claude Code refused it (R8-2).
    let mut dropped_selectors: Vec<(&'static str, String)> = Vec::new();
    let mut selector_failures = Vec::new();
    let mut normalized_selectors = Vec::new();
    {
        let accepted = spec
            .accepted_config
            .lock()
            .map_err(|_| anyhow!("accepted session configuration lock was poisoned"))?
            .clone();
        for (key, value) in [("model", accepted.model), ("effort", accepted.effort)] {
            let Some(value) = value else { continue };
            let applied = apply_session_selector(
                connection,
                &session_id,
                &mut config_options,
                spec.harness,
                key,
                &value,
            )
            .await;
            if let Ok(applied) = &applied
                && applied != &value
            {
                normalized_selectors.push((key, applied.clone()));
            }
            if let Err(error) = applied {
                // Model selection is recoverable even when the catalogue lists
                // it: API validation can refuse a listed model. Keep the worker
                // reachable so the operator can choose another model below.
                if key != "model"
                    && (spec.clear_context_request.is_some()
                        || selector_value_is_offered(&config_options, key, &value))
                {
                    return Err(
                        error.context(format!("restore this session's accepted {key} {value:?}"))
                    );
                }
                tracing::warn!(
                    selector = key,
                    value,
                    error = format!("{error:#}"),
                    "could not restore saved session selector"
                );
                selector_failures.push(format!("{key} {value:?}: {error:#}"));
                dropped_selectors.push((key, value));
            }
        }
    }
    if let Some(reset) = spec
        .clear_context_request
        .as_ref()
        .or(spec.context_restore.as_ref())
    {
        for (key, value) in &reset.selectors {
            let applied = apply_session_selector(
                connection,
                &session_id,
                &mut config_options,
                spec.harness,
                key,
                value,
            )
            .await;
            let Err(error) = applied else { continue };
            // These values are what the previous bridge reported, not what
            // the user chose (the accepted configuration above carries that).
            // A resumed Claude bridge reports its model as a raw id it does
            // not list, and it refuses that id when it is sent back. Such a
            // value cannot be restored, so the new conversation keeps the
            // bridge's own value. The rollback after a failed clear never
            // fails on a selector: it must leave a usable session.
            if spec.clear_context_request.is_some()
                && key != "model"
                && selector_value_is_offered(&config_options, key, value)
            {
                return Err(error.context(format!("restore {key} after clear")));
            }
            tracing::warn!(
                selector = key.as_str(),
                value = value.as_str(),
                error = format!("{error:#}"),
                "kept the bridge's value after clear because the reported value could not be restored"
            );
            if key == "model" {
                emit_runtime_event(
                    events,
                    RuntimeEvent::Warning {
                        message: format!(
                            "Could not restore model {value:?} after clear ({error:#}). You can change the model while this worker is running."
                        ),
                    },
                )
                .await?;
            }
        }
    }
    if let Some(mode) = spec
        .clear_context_request
        .as_ref()
        .or(spec.context_restore.as_ref())
        .and_then(|reset| reset.mode.as_ref())
        // A saved mode counts only as evidence that Plan was on when policy owns it.
        .filter(|mode| {
            mode.as_str() == "plan"
                || enforcement
                    .and_then(ExecutionEnforcement::acp_mode)
                    .is_none()
        })
    {
        enforce_execution_mode(
            connection,
            &session_id,
            spec.harness,
            None,
            mode,
            &mut config_options,
            &mut modes,
        )
        .await?;
    }
    // Every open selects the policy, so a loaded session cannot keep an
    // earlier one. Only Plan carried over from a resumed session or a saved
    // context stays on. Muse's auto-review is off in every session muse-acp
    // opens, so the policy setting is selected on every open too.
    // A cleared or restored context put Plan back above, through its saved
    // mode or its saved selectors; a new session does not start in it.
    let sync = if (resumed
        || spec
            .clear_context_request
            .as_ref()
            .or(spec.context_restore.as_ref())
            .is_some())
        && current_session_mode(&config_options, &modes).as_deref() == Some("plan")
    {
        PolicySync::IfDrifted
    } else {
        PolicySync::Always
    };
    if let Some(refusal) = reassert_execution_policy(
        connection,
        &session_id,
        spec.harness,
        enforcement,
        &mut config_options,
        &mut modes,
        sync,
    )
    .await?
    {
        // A session the harness refuses the mode for stays usable rather than
        // failing the worker, which left a resumed session suspended on every
        // retry (R8-2). Select a known protective alternative when available.
        // Otherwise a new session may keep its mode after a request refusal;
        // a reloaded session or an unoffered policy mode fails visibly.
        let message = match take_safe_mode(
            connection,
            &session_id,
            spec.harness,
            enforcement,
            &mut config_options,
            &mut modes,
            &refusal,
        )
        .await?
        {
            Some(message) => message,
            None if resumed || refusal.unoffered => return Err(refusal.error),
            None => refused_policy_warning(
                spec.harness,
                enforcement,
                &refusal,
                modes.as_ref(),
                &config_options,
            ),
        };
        emit_runtime_event(events, RuntimeEvent::Warning { message }).await?;
    }
    // Startup failures must retain their cause rather than being classified
    // as a dead running bridge and retried with the same invalid settings.
    *opened.lock().expect("opened session lock poisoned") = Some(OpenedSession {
        native_session_id: session_id.to_string(),
        started_at: tokio::time::Instant::now(),
        resumed,
        native_session_used,
    });
    // Drop anything the worker queued for the bridge this one replaced. The
    // worker dispatches only while it believes the session is configured; it
    // clears that flag on `HarnessRestarting` and sets it again only after this
    // bridge's `SessionConfigured`, which has not been sent yet. So every
    // request still in the channel was dispatched before the worker saw the
    // restart and is already in the set the worker interrupted. Emitting a
    // runtime event for one would interrupt it twice and fail the coordinator's
    // `require_in_flight`; delivering it would run it untracked on the fresh
    // session. A first start drains nothing: out-of-band senders such as
    // compaction are not gated on the session being configured, so a request
    // that arrives while the very first bridge is still handshaking is a live
    // request for this session, not a leftover.
    if session_open.replacing_previous_bridge {
        drain_requests_from_the_previous_bridge(requests);
    }

    if let Some(reset) = &spec.clear_context_request {
        emit_runtime_event(
            events,
            RuntimeEvent::ContextCleared {
                request_id: reset.request_id.clone(),
                native_session_id: session_id.to_string(),
                memory: None,
            },
        )
        .await?;
    } else {
        // A failed load or the Codex shortcut can replace a recorded thread.
        // Each replacement reports the first ID so restore can match its archive.
        let replaced_unused_native_session_id = spec
            .resume_session
            .as_ref()
            .filter(|_| !resumed)
            .map(|existing| {
                session_open
                    .first_replaced_unused_native_session_id
                    .get_or_insert_with(|| existing.clone())
                    .clone()
            });
        emit_runtime_event(
            events,
            RuntimeEvent::SessionStarted {
                native_session_id: session_id.to_string(),
                resumed,
                execution_mode: enforcement.map(|enforcement| enforcement.label().to_owned()),
                native_continuity_lost,
                replaced_unused_native_session_id,
            },
        )
        .await?;
    }
    for (key, value) in &normalized_selectors {
        spec.accepted_config
            .lock()
            .map_err(|_| anyhow!("accepted session configuration lock was poisoned"))?
            .remember(key, value, &config_options);
    }
    emit_runtime_event(
        events,
        RuntimeEvent::SessionConfigured {
            config_options: config_options.clone(),
        },
    )
    .await?;
    if let Some(resolved) = session_open.pending_reload_ack.take() {
        let _ = resolved.send(ReloadResolution::Started);
    }

    emit_runtime_event(
        events,
        RuntimeEvent::SessionModesConfigured {
            modes: modes.clone(),
        },
    )
    .await?;

    // A successful restore can map a saved transcript ID onto the current
    // picker alias. Persist that accepted spelling only after startup is ready;
    // ConfigApplied also publishes a configured session to the relay.
    for (key, value) in normalized_selectors {
        emit_runtime_event(
            events,
            RuntimeEvent::ConfigApplied {
                request_id: String::new(),
                key: key.to_owned(),
                value,
                config_options: config_options.clone(),
            },
        )
        .await?;
    }

    // The transcript keeps the evidence that this session changed selector
    // even after the question below is answered and gone.
    let mut config_recovery = None;
    if !dropped_selectors.is_empty() {
        emit_runtime_event(
            events,
            RuntimeEvent::Warning {
                message: format!(
                    "{} You can change the selection while this worker is running. {}",
                    dropped_selector_warning(&dropped_selectors, &config_options),
                    selector_failures.join("; ")
                ),
            },
        )
        .await?;
        if let Some(request) = session_config_recovery_request(&dropped_selectors, &config_options)
        {
            let request = pending_elicitations.register_command_loop(request);
            emit_runtime_event(
                events,
                RuntimeEvent::ElicitationRequested {
                    request: (*request).clone(),
                },
            )
            .await?;
            // Its local wrapper registers liveness with the shared owner;
            // the command loop below still owns the recovery answer path.
            config_recovery = Some(request);
        }
    }

    let mut goal_question = goal::recover(
        goal_recovery_supported,
        connection,
        &session_id,
        spec,
        events,
        pending_elicitations,
        config_recovery.is_some(),
    )
    .await?;
    let mut goal_controls = goal::PendingControls::default();
    // An idle OpenCode session reloads to import changed logins. Only here,
    // between commands, and only with nothing waiting on an answer, the same
    // conditions /clear needs: a reload never interrupts a turn, and a command
    // that arrives meanwhile waits for the fresh bridge.
    let mut logins_check = tokio::time::interval(super::opencode_logins::CHECK_INTERVAL);
    logins_check.set_missed_tick_behavior(tokio::time::MissedTickBehavior::Delay);
    loop {
        // This task owns these; only the open questions change beside it.
        let may_reload = spec.imported_logins.is_some()
            && goal_controls.is_empty()
            && config_recovery.is_none()
            && goal_question.is_none();
        let request = tokio::select! {
            event = goal_controls.next(), if !goal_controls.is_empty() => {
                emit_runtime_event(events, event).await?;
                continue;
            }
            _ = logins_check.tick(), if may_reload => {
                let imported = spec.imported_logins.as_ref().expect("guarded by may_reload");
                // Decided under the lock that registers questions, with nothing
                // awaited in between: a question registered first holds the
                // reload back, and one registered later belongs to a bridge
                // being replaced, which cancels it as every replacement does.
                if imported.changed().await?
                    && pending_elicitations.is_empty()
                {
                    return Ok(Some(SessionRestart::ReloadLogins(session_id.to_string())));
                }
                continue;
            }
            request = requests.recv() => match request { Some(request) => request, None => break },
        };
        let request = match request {
            CommandRequest::PromptAttachments {
                request_id,
                mut prompt,
                root,
            } => {
                match mj_core::runtime::spawn_blocking(move || -> Result<Vec<ContentBlock>> {
                    mj_core::attachment::AttachmentStore::worker(&root).resolve(&mut prompt)?;
                    Ok(prompt)
                })
                .await
                {
                    Ok(Ok(prompt)) => CommandRequest::Prompt { request_id, prompt },
                    result => {
                        let message = match result {
                            Ok(Err(error)) => {
                                format!("could not load prompt attachments: {error:#}")
                            }
                            Err(error) => format!("attachment loading task failed: {error}"),
                            Ok(Ok(_)) => unreachable!(),
                        };
                        emit_runtime_event(
                            events,
                            RuntimeEvent::CommandRejected {
                                reason: mj_core::event_outcome::OutcomeReason::CommandFailed,
                                request_id,
                                message,
                            },
                        )
                        .await?;
                        continue;
                    }
                }
            }
            request => request,
        };
        match request {
            CommandRequest::PromptAttachments { .. } => {
                unreachable!("resolved before ACP dispatch")
            }
            CommandRequest::ClearContext { request_id } => {
                if !pending_elicitations.is_empty()
                    || config_recovery.is_some()
                    || goal_question.is_some()
                {
                    emit_runtime_event(
                        events,
                        RuntimeEvent::CommandRejected {
                            reason: mj_core::event_outcome::OutcomeReason::AdmissionRejected,
                            request_id,
                            message: if pending_elicitations.only_reviews() {
                                "/clear waits for the Mjolnir guardian to finish reviewing a tool request, which takes at most 90 seconds; send it again then"
                            } else {
                                "/clear requires all pending interactions to be resolved"
                            }
                            .into(),
                        },
                    )
                    .await?;
                    continue;
                }
                let mut options: Vec<_> = config_options.iter().collect();
                options.sort_by_key(|option| match option.category {
                    Some(SessionConfigOptionCategory::Model) => 0,
                    Some(SessionConfigOptionCategory::ThoughtLevel) => 1,
                    _ => 2,
                });
                let selectors = options
                    .into_iter()
                    .filter_map(|option| {
                        let SessionConfigKind::Select(select) = &option.kind else {
                            return None;
                        };
                        Some((option.id.to_string(), select.current_value.to_string()))
                    })
                    .collect();
                return Ok(Some(SessionRestart::Clear {
                    reset: ContextReset {
                        request_id,
                        selectors,
                        mode: modes
                            .as_ref()
                            .map(|modes| modes.current_mode_id.to_string()),
                    },
                    previous: session_id.to_string(),
                }));
            }
            CommandRequest::Prompt { request_id, prompt } => {
                if mj_core::continuation::GeneratedPrompt::of(&request_id).is_none() {
                    *session_open.mcode_stale_turn_restarted = false;
                }
                if prompt.is_empty() {
                    emit_runtime_event(
                        events,
                        RuntimeEvent::CommandRejected {
                            reason: mj_core::event_outcome::OutcomeReason::AdmissionRejected,
                            request_id,
                            message: "ACP prompt has no content blocks".into(),
                        },
                    )
                    .await?;
                    continue;
                }
                if let Some(not_before) = first_prompt_not_before.take() {
                    tokio::time::sleep_until(not_before).await;
                }
                let prompt = prompt_for_harness(spec.harness, prompt);
                let mut updates_before = agent_output_count.get();
                last_agent_message.clear();
                // A prompt asking the harness to compact its context is
                // answered by compacting, and the bridges report that with
                // banners rather than with agent output. Judging such a turn
                // as unanswered would report the compaction that was asked for
                // as a failure (#970).
                let mut asked_to_compact = mj_core::acp::prompt_requests_compaction(&prompt);
                let prompt_text = prompt
                    .iter()
                    .filter_map(|block| match block {
                        ContentBlock::Text(text) => Some(text.text.as_str()),
                        _ => None,
                    })
                    .collect::<Vec<_>>()
                    .join("\n");
                spec.turn_context.reset(Some(&request_id), &prompt_text);
                pending_elicitations.end_withdrawal();
                spec.step_clock.begin_turn();
                if spec.harness == HarnessKind::Grok {
                    grok_usage.begin(session_id.to_string());
                }
                // Start the stall clock at send time so the watchdog measures
                // silence within this turn, not idle time carried from before.
                spec.acp_activity.mark();
                // One policy for every harness, off unless the operator set a
                // bound. No harness ends the turn Mjolnir reports without the
                // `session/prompt` reply, so there is no harness that is safe
                // to exempt and nothing left to special-case.
                let stall_policy = spec.stall_policy.unwrap_or_else(turn_stall_policy);
                let login_fingerprint = spec.login_identity.snapshot().1;
                record_prompt_use(&opened, events).await?;
                let prompt_started_at = tokio::time::Instant::now();
                let mut prompt: ActivePrompt = Box::pin(
                    connection
                        .send_request(PromptRequest::new(session_id.clone(), prompt))
                        .block_task(),
                );
                let (implementation_tx, mut implementation_rx) = mpsc::unbounded_channel();
                *plan_implementation_slot
                    .lock()
                    .expect("plan implementation lock poisoned") = Some(implementation_tx);
                let _active_implementation =
                    ActivePlanImplementation(plan_implementation_slot.clone());
                let mut approved_plan = None;
                let mut implementation_deadline = None;
                let mut mode_restoration: Option<PlanModeRestoration<'_>> = None;
                let mut prompt_running = true;
                let mut cancel_deadline = None;
                let mut cancel_send_outcome: Option<String> = None;
                let mut pending_steer: Option<PendingSteer> = None;
                let mut accumulated_usage = None;
                let mut completed_steer_response: Option<PromptResponse> = None;
                let mut unsettled_promoted_steer: Option<(String, String)> = None;
                let mut steering_deadline = None;
                // The pending ACP request owns this turn. Jev may assess
                // unfinished work after the harness replies, never complete
                // an active request based on silence or historical text.
                loop {
                    tokio::select! {
                        biased;
                        event = goal_controls.next(), if !goal_controls.is_empty() => {
                            emit_runtime_event(events, event).await?;
                        }
                        Some(plan) = implementation_rx.recv(), if cancel_deadline.is_none() && approved_plan.is_none() && mode_restoration.is_none() => {
                            approved_plan = Some(plan);
                            implementation_deadline = Some(tokio::time::Instant::now() + CANCEL_ACK_TIMEOUT);
                            emit_runtime_event(events, RuntimeEvent::Warning {
                                message: "Plan approved; waiting for Claude to finish planning before restoring the policy mode.".into(),
                            }).await?;
                        }
                        steer_outcome = async {
                            match &mut pending_steer.as_mut().expect("guarded").mode {
                                PendingSteerMode::Rpc(response) => SteerOutcome::Rpc(response.await),
                                PendingSteerMode::PromptPreparing(response) => SteerOutcome::Preparing(response.await),
                                PendingSteerMode::PromptSent(response) => SteerOutcome::Sent(response.await),
                            }
                        }, if pending_steer.is_some() => {
                            let pending = pending_steer.take().expect("guarded");
                            match steer_outcome {
                                SteerOutcome::Preparing(Ok(blocks)) => {
                                    if cancel_deadline.is_some() {
                                        steering_deadline = None;
                                        emit_runtime_event(events, RuntimeEvent::SteerReturned { request_id: pending.request_id, queued_command_id: pending.queued_command_id }).await?;
                                    } else {
                                        pending_steer = Some(PendingSteer { mode: PendingSteerMode::PromptSent(Box::pin(connection.send_request(PromptRequest::new(session_id.clone(), blocks)).block_task())), ..pending });
                                    }
                                }
                                SteerOutcome::Preparing(Err(message)) => {
                                    steering_deadline = None;
                                    emit_runtime_event(events, RuntimeEvent::CommandRejected { request_id: pending.request_id, reason: mj_core::event_outcome::OutcomeReason::CommandFailed, message: format!("Steering failed: {message}. The prompt remains queued.") }).await?;
                                }
                                SteerOutcome::Rpc(outcome) => { steering_deadline = None; settle_steer(events, pending, outcome).await?; }
                                SteerOutcome::Sent(Err(error)) => {
                                    steering_deadline = None;
                                    report_prompt_steer_error(events, pending.request_id, &error).await?;
                                }
                                SteerOutcome::Sent(Ok(response)) => {
                                    steering_deadline = None;
                                    settle_prompt_steer_response(events, pending.request_id, pending.queued_command_id, &response).await?;
                                    completed_steer_response = Some(response);
                                }
                            }
                        }
                        response = &mut prompt, if prompt_running => {
                            spec.acp_activity.mark();
                            let mut response = response;
                            if let Some(steer_response) = completed_steer_response.take() {
                                report_previous_prompt(events, &mut accumulated_usage, &response, antigravity_whole_turns, spec.harness, &last_agent_message.text()).await?;
                                response = Ok(steer_response);
                            } else if pending_steer.as_ref().is_some_and(|pending| !matches!(pending.mode, PendingSteerMode::Rpc(_))) {
                                let pending = pending_steer.take().expect("prompt steer present");
                                steering_deadline = None;
                                match pending.mode {
                                    PendingSteerMode::PromptPreparing(_) => {
                                        emit_runtime_event(events, RuntimeEvent::SteerReturned { request_id: pending.request_id, queued_command_id: pending.queued_command_id }).await?;
                                    }
                                    PendingSteerMode::PromptSent(next) => {
                                        let clean = matches!(&response, Ok(resp) if resp.stop_reason == StopReason::EndTurn && mj_core::diagnostic::SessionFailure::from_meta(resp.meta.as_ref()).filter(mj_core::diagnostic::SessionFailure::is_error).is_none()) && cancel_deadline.is_none();
                                        report_previous_prompt(events, &mut accumulated_usage, &response, antigravity_whole_turns, spec.harness, &last_agent_message.text()).await?;
                                        if cancel_deadline.is_some() { connection.send_notification(CancelNotification::new(session_id.clone()))?; }
                                        prompt = next;
                                        // agy acp has no steer-ack RPC; accepting #2 ends #1 with EndTurn.
                                        if clean {
                                            emit_runtime_event(events, RuntimeEvent::SteerApplied { request_id: pending.request_id, queued_command_id: pending.queued_command_id }).await?;
                                        } else {
                                            unsettled_promoted_steer = Some((pending.request_id, pending.queued_command_id));
                                        }
                                        continue;
                                    }
                                    PendingSteerMode::Rpc(_) => unreachable!(),
                                }
                            }
                            if let Some((steer_id, queued_command_id)) = unsettled_promoted_steer.take() {
                                match &response {
                                    Err(error) => report_prompt_steer_error(events, steer_id, error).await?,
                                    Ok(resp) => settle_prompt_steer_response(events, steer_id, queued_command_id, resp).await?,
                                }
                            }
                            spec.step_clock.end_turn();
                            // A cancelled turn is over once its prompt answers.
                            pending_elicitations.end_withdrawal();
                            if approved_plan.is_some() && cancel_deadline.is_none() {
                                if matches!(&response, Ok(response) if matches!(response.stop_reason, StopReason::EndTurn | StopReason::Cancelled)) {
                                    prompt_running = false;
                                    let implementation = approved_plan.take().expect("approved plan is present");
                                    mode_restoration = Some(Box::pin(restore_plan_execution_mode(connection, session_id.clone(), RestoredPlanMode {
                                        config_options: config_options.clone(), modes: modes.clone(), plan: implementation.plan, warning: None,
                                    }, implementation.permission_sent, enforcement)));
                                    continue;
                                }
                                emit_runtime_event(events, RuntimeEvent::Warning {
                                    message: "Plan implementation stopped because Claude did not finish the planning turn successfully.".into(),
                                }).await?;
                            }
                            settle_steer_at_turn_end(events, &mut pending_steer).await?;
                            let restarting_harness = mcode_restart_after_prompt(
                                spec.harness, &response, !pending_elicitations.is_empty(),
                                cancel_deadline.is_some(), session_open.mcode_stale_turn_restarted,
                            );
                            // A rejected prompt fails the turn, not the worker: the
                            // bridge can still serve later prompts. A JSON-RPC
                            // error stays on this connection; a dead transport
                            // is recovered by `run_bridge` via child exit or a
                            // protocol error after the session is open.
                            let mut usage = None;
                            let mut diagnostic = None;
                            let stop_reason = match response {
                                Ok(response) => {
                                    let usage_meta = response.usage.as_ref().and_then(|usage| usage.meta.clone());
                                    usage = response.usage.map(|usage| mj_core::usage::TokenUsage::from_acp(spec.harness, usage));
                                    if spec.harness == HarnessKind::Claude
                                        && let Some(usage) = usage.as_mut()
                                        && let Err(error) = claude_usage::attach_provider_details(usage, response.meta.as_ref())
                                    {
                                        usage.scope = mj_core::usage::UsageScope::Unspecified;
                                        emit_runtime_event(events, RuntimeEvent::Warning {
                                            message: format!("Claude per-model usage could not be recorded; turn accounting is incomplete: {error:#}"),
                                        }).await?;
                                    }
                                    if spec.harness == HarnessKind::Muse {
                                        usage = usage.map(|usage| muse_usage::attach_provider_details(usage, usage_meta.as_ref()));
                                    }
                                    if opencode_whole_turns
                                        && let Some(usage) = usage.as_mut()
                                        && let Err(error) = opencode_usage::normalize(usage, usage_meta.as_ref())
                                    {
                                        emit_runtime_event(events, RuntimeEvent::Warning {
                                            message: format!("OpenCode usage could not be reconciled; turn accounting is incomplete: {error:#}"),
                                        }).await?;
                                    }
                                    if antigravity_whole_turns
                                        && let Some(usage) = usage.as_mut()
                                        && let Err(error) = antigravity_usage::normalize(usage, usage_meta.as_ref())
                                    {
                                        emit_runtime_event(events, RuntimeEvent::Warning {
                                            message: format!("Antigravity usage could not be reconciled; turn accounting is incomplete: {error:#}"),
                                        }).await?;
                                    }
                                    if spec.harness == HarnessKind::Grok {
                                        match grok_usage.complete(response.meta.as_ref(), usage.clone()).await {
                                            Ok(reported) => usage = reported,
                                            Err(error) => emit_runtime_event(events, RuntimeEvent::Warning {
                                                message: format!("Grok usage report was not recorded: {error:#}"),
                                            }).await?,
                                        }
                                    }
                                    let failure = mj_core::diagnostic::SessionFailure::from_meta(response.meta.as_ref())
                                        .filter(mj_core::diagnostic::SessionFailure::is_error);
                                    if let Some(failure) = failure {
                                        // The bridge failed the turn; its stop
                                        // reason says end_turn only because ACP
                                        // has no failed one.
                                        tracing::warn!(harness = ?spec.harness, category = %failure.category, title = %failure.title, "prompt failed");
                                        let failed = mj_core::diagnostic::TurnDiagnostic::from_session_failure(&failure);
                                        let (stop_reason, message) = session_failure_outcome(&failed);
                                        emit_runtime_event(events, RuntimeEvent::Warning { message }).await?;
                                        diagnostic = Some(failed);
                                        stop_reason
                                    } else if !asked_to_compact
                                        && prompt_returned_without_updates(
                                            &response.stop_reason,
                                            updates_before,
                                            agent_output_count.get(),
                                        )
                                    {
                                        // The harness called this a successful
                                        // turn but produced nothing at all, so
                                        // reporting it as finished would tell
                                        // the person and every waiting script
                                        // that work happened (#970). Fail the
                                        // turn under its own stop reason, and
                                        // leave the session serving so the
                                        // prompt can be resent by hand.
                                        let message = prompt_unanswered_message(spec.harness);
                                        emit_runtime_event(
                                            events,
                                            RuntimeEvent::Warning {
                                                message: message.clone(),
                                            },
                                        )
                                        .await?;
                                        diagnostic = Some(mj_core::diagnostic::TurnDiagnostic {
                                            message,
                                            code: Some(PROMPT_UNANSWERED_STOP_REASON.to_owned()),
                                            http_status: None,
                                            reset_at: None,
                                            retry_after_seconds: None,
                                            login_fingerprint: None,
                                        });
                                        PROMPT_UNANSWERED_STOP_REASON.to_owned()
                                    } else {
                                        format!("{:?}", response.stop_reason)
                                    }
                                }
                                Err(error) => {
                                    grok_usage.clear();
                                    // The raw error, JSON data and all, goes to
                                    // the log; the conversation gets one line.
                                    tracing::warn!(harness = ?spec.harness, error = %error, "prompt failed");
                                    let failed = mj_core::diagnostic::TurnDiagnostic::from_acp(&error);
                                    let (stop_reason, warning) = prompt_error_outcome(
                                        spec.harness,
                                        &error,
                                        &failed,
                                        &last_agent_message.text(),
                                    );
                                    diagnostic = Some(failed);
                                    if let Some(message) = warning {
                                        emit_runtime_event(
                                            events,
                                            RuntimeEvent::Warning { message },
                                        )
                                        .await?;
                                    }
                                    stop_reason
                                }
                            };
                            merge_segment_usage(&mut accumulated_usage, usage);
                            let usage = accumulated_usage.take();
                            if let Some(diagnostic) = diagnostic.as_mut()
                                && mj_core::credentials::turn_diagnostic_reports_auth_failure(diagnostic)
                            {
                                diagnostic.login_fingerprint = login_fingerprint.clone();
                            }
                            if restarting_harness {
                                spec.operator_away.restart_after_prompt(request_id.clone());
                            }
                            emit_runtime_event(
                                events,
                                RuntimeEvent::PromptFinished {
                                    request_id,
                                    stop_reason,
                                    usage,
                                    diagnostic,
                                },
                            )
                            .await?;
                            if restarting_harness {
                                return Ok(Some(SessionRestart::Resume(session_id.to_string())));
                            }
                            // An acknowledged cancel leaves the bridge in
                            // place; the next prompt goes to the same session.
                            break;
                        }
                        verdict = async {
                            // Keep waiting as long as the harness shows a sign
                            // of life. A tool call is a sign of life: a turn
                            // blocked in a twenty-minute build sends nothing at
                            // all, and failing it for that lost real work
                            // (#1020). Only the much longer tool-call bound can
                            // end such a turn.
                            loop {
                                let facts = turn_stall_facts(spec);
                                let now_ms = mj_core::clock::epoch_millis();
                                let verdict = mj_core::activity::stall_verdict(&facts, stall_policy, now_ms);
                                // At most one line a second, and the only
                                // record of why a turn was or was not failed
                                // for going quiet. A turn that is wrongly
                                // failed is diagnosed from exactly these
                                // facts (#1020).
                                tracing::debug!(
                                    session_id = %session_id,
                                    tools_in_flight = ?facts
                                        .tools_in_flight
                                        .iter()
                                        .map(|tool| (
                                            tool.tool_call_id.as_str(),
                                            tool.status,
                                            now_ms.saturating_sub(tool.started_at_ms),
                                        ))
                                        .collect::<Vec<_>>(),
                                    silent_ms = facts
                                        .last_acp_activity_at_ms
                                        .map(|last| now_ms.saturating_sub(last)),
                                    ?verdict,
                                    policy = ?stall_policy,
                                    "turn stall check"
                                );
                                match verdict {
                                    mj_core::activity::StallVerdict::Live => {
                                        tokio::time::sleep(stall_policy.next_check(&facts, now_ms)).await;
                                    }
                                    verdict => break verdict,
                                }
                            }
                        }, if prompt_running && stall_policy.enabled() => {
                            tracing::warn!(
                                session_id = %session_id,
                                harness = ?spec.harness,
                                verdict = ?verdict,
                                "turn stopped responding; failing the turn"
                            );
                            let message = turn_stall_message(spec.harness, &verdict);
                            emit_runtime_event(
                                events,
                                RuntimeEvent::Warning {
                                    message: message.clone(),
                                },
                            )
                            .await?;
                            // Fail the turn so it leaves Running and `mj wait`
                            // returns; leave the session serving so a resend or
                            // a late recovery still works. The reason travels
                            // with the outcome, not only in the transcript, so
                            // `mj wait` and the session summary can say why.
                            emit_runtime_event(
                                events,
                                RuntimeEvent::PromptFinished {
                                    request_id,
                                    stop_reason: TURN_STALLED_STOP_REASON.to_owned(),
                                    usage: None,
                                    diagnostic: Some(mj_core::diagnostic::TurnDiagnostic {
                                        message,
                                        code: Some(TURN_STALLED_STOP_REASON.to_owned()),
                                        http_status: None,
                                        reset_at: None,
                                        retry_after_seconds: None,
                                        login_fingerprint: None,
                                    }),
                                },
                            )
                            .await?;
                            break;
                        }
                        _ = async {
                            tokio::time::sleep_until(implementation_deadline.expect("implementation deadline branch is guarded")).await;
                        }, if implementation_deadline.is_some() => {
                            let message = "Plan implementation timed out while finishing planning or restoring the policy mode; restarting the harness without submitting the continuation.";
                            emit_runtime_event(events, RuntimeEvent::Warning { message: message.into() }).await?;
                            emit_runtime_event(events, RuntimeEvent::CommandInterrupted { request_id, message: message.into() , reason: mj_core::event_outcome::OutcomeReason::TimedOut }).await?;
                            return Ok(Some(SessionRestart::Resume(session_id.to_string())));
                        }
                        _ = async {
                            tokio::time::sleep_until(
                                cancel_deadline.expect("cancel deadline branch is guarded"),
                            )
                            .await;
                        }, if cancel_deadline.is_some() => {
                            let facts = turn_stall_facts(spec);
                            let now_ms = mj_core::clock::epoch_millis();
                            tracing::warn!(
                                harness = ?spec.harness,
                                session_id = %session_id,
                                request_id = %request_id,
                                prompt_elapsed_ms = prompt_started_at.elapsed().as_millis() as u64,
                                updates_received = agent_output_count.get().saturating_sub(updates_before),
                                silent_ms = ?facts.last_acp_activity_at_ms.map(|last| now_ms.saturating_sub(last)),
                                tools_in_flight = ?facts.tools_in_flight.iter().map(|tool| (
                                    tool.tool_call_id.as_str(), tool.status, now_ms.saturating_sub(tool.started_at_ms),
                                )).collect::<Vec<_>>(),
                                pending_steer = ?pending_steer.as_ref().map(|steer| steer.request_id.as_str()),
                                cancel_send = cancel_send_outcome.as_deref().unwrap_or("unknown"),
                                "ACP cancel was not acknowledged within timeout; restarting bridge"
                            );
                            emit_runtime_event(
                                events,
                                RuntimeEvent::Warning {
                                    message: CANCEL_UNACKED_WARNING.to_owned(),
                                },
                            )
                            .await?;
                            emit_runtime_event(
                                events,
                                RuntimeEvent::CommandInterrupted { reason: mj_core::event_outcome::OutcomeReason::RequestedCancellation,
                                    request_id,
                                    message: CANCEL_UNACKED_WARNING.to_owned(),
                                },
                            )
                            .await?;
                            return Ok(Some(SessionRestart::Resume(session_id.to_string())));
                        }
                        _ = async { tokio::time::sleep_until(steering_deadline.expect("guarded steering deadline")).await }, if steering_deadline.is_some() && pending_steer.is_some() => {
                            steering_deadline = None;
                            emit_runtime_event(events, RuntimeEvent::SteeringUnconfirmed {
                                request_id: pending_steer.as_ref().expect("pending steering").request_id.clone(),
                                message: "No steering acknowledgment after 30s. Delivery is unconfirmed; the prompt remains held.".into(),
                            }).await?;
                        }
                        command = requests.recv() => match command {
                            Some(CommandRequest::CancelTurnFor { request_id: cancel_id, active_prompt_id }) => {
                                if active_prompt_id != request_id || !prompt_running || cancel_deadline.is_some() {
                                    emit_runtime_event(events, RuntimeEvent::CommandRejected { request_id: cancel_id, message: "The requested turn is no longer available for cancellation".into() , reason: mj_core::event_outcome::OutcomeReason::AdmissionRejected }).await?;
                                } else {
                                    implementation_rx.close(); approved_plan = None; implementation_deadline = None;
                                    return_preparing_steer(events, &mut pending_steer, &mut steering_deadline).await?;
                                    let send_err = apply_cancel(connection, &session_id, cancel_id, events, terminals, pending_elicitations).await?;
                                    cancel_send_outcome = Some(match send_err { None => "ok".into(), Some(err) => format!("err: {err}") });
                                    cancel_deadline = Some(tokio::time::Instant::now() + CANCEL_ACK_TIMEOUT);
                                }
                            }
                            Some(CommandRequest::CancelUnpromptedTurn { request_id, .. }) => {
                                emit_runtime_event(events, RuntimeEvent::CommandRejected {
                                    reason: mj_core::event_outcome::OutcomeReason::AdmissionRejected,
                                    request_id,
                                    message: "The requested turn is no longer running".into(),
                                }).await?;
                            }
                            Some(CommandRequest::Steer { request_id: steer_id, active_prompt_id, steering_prompt }) => {
                                if active_prompt_id != request_id || !prompt_running || cancel_deadline.is_some() || pending_steer.is_some() || completed_steer_response.is_some() || unsettled_promoted_steer.is_some() || !steering_supported {
                                    emit_runtime_event(events, RuntimeEvent::CommandRejected {
                                        request_id: steer_id,
                                        message: if !steering_supported { "This harness does not support steering" } else { "The requested turn is no longer available for steering" }.into(),
                                     reason: mj_core::event_outcome::OutcomeReason::AdmissionRejected }).await?;
                                } else {
                                    pending_steer = Some(start_steer(connection, &session_id, steer_id, steering_prompt, use_prompt_steering));
                                    steering_deadline = Some(tokio::time::Instant::now() + Duration::from_secs(30));
                                }
                            }
                            Some(CommandRequest::Cancel {
                                request_id: cancel_id,
                                steering_prompt,
                            }) => {
                                if steering_prompt.is_some() && (pending_steer.is_some() || completed_steer_response.is_some() || unsettled_promoted_steer.is_some()) {
                                    emit_runtime_event(events, RuntimeEvent::CommandRejected { request_id: cancel_id, message: "Steering is already pending".into() , reason: mj_core::event_outcome::OutcomeReason::AdmissionRejected }).await?;
                                    continue;
                                }
                                implementation_rx.close();
                                approved_plan = None;
                                implementation_deadline = None;
                                if !prompt_running {
                                    apply_cancel(connection, &session_id, cancel_id, events, terminals, pending_elicitations).await?;
                                    // No turn runs, so none stays withdrawn.
                                    pending_elicitations.end_withdrawal();
                                    emit_runtime_event(events, RuntimeEvent::PromptFinished {
                                        request_id, stop_reason: "Cancelled".into(), usage: None, diagnostic: None }).await?;
                                    break;
                                }
                                if let Some(steering_prompt) = steering_prompt {
                                    if !steering_supported || cancel_deadline.is_some() {
                                        emit_runtime_event(events, RuntimeEvent::CommandRejected {
                                            request_id: cancel_id,
                                            message: "Steering is not available. The prompt remains queued; cancel the turn explicitly to apply it next.".into(),
                                         reason: mj_core::event_outcome::OutcomeReason::AdmissionRejected }).await?;
                                    } else {
                                        pending_steer = Some(start_steer(connection, &session_id, cancel_id, steering_prompt, use_prompt_steering));
                                        steering_deadline = Some(tokio::time::Instant::now() + Duration::from_secs(30));
                                    }
                                } else {
                                    return_preparing_steer(events, &mut pending_steer, &mut steering_deadline).await?;
                                    let send_err = apply_cancel(connection, &session_id, cancel_id, events, terminals, pending_elicitations).await?;
                                    cancel_send_outcome = Some(match send_err { None => "ok".into(), Some(err) => format!("err: {err}") });
                                    if cancel_deadline.is_none() {
                                        cancel_deadline = Some(tokio::time::Instant::now() + CANCEL_ACK_TIMEOUT);
                                    }
                                }
                            }
                            Some(CommandRequest::Close { request_id: close_id }) => {
                                if let Err(error) = connection.send_notification(CancelNotification::new(session_id.clone())) {
                                    emit_runtime_event(
                                        events,
                                        RuntimeEvent::Warning {
                                            message: format!("cancel ACP prompt before close: {error}"),
                                        },
                                    )
                                    .await?;
                                }
                                emit_runtime_event(
                                    events,
                                    RuntimeEvent::CommandInterrupted { reason: mj_core::event_outcome::OutcomeReason::RequestedCancellation,
                                        request_id: request_id.clone(),
                                        message: "prompt interrupted because the session was closed".into(),
                                    },
                                )
                                .await?;
                                let outcome = connection
                                    .send_request(CloseSessionRequest::new(session_id.clone()))
                                    .block_task()
                                    .await;
                                emit_close_outcome(events, close_id, outcome).await?;
                                return Ok(None);
                            }
                            None => {
                                let cancellation = connection
                                    .send_notification(CancelNotification::new(session_id.clone()));
                                emit_runtime_event(
                                    events,
                                    RuntimeEvent::CommandInterrupted { reason: mj_core::event_outcome::OutcomeReason::RuntimeStopped,
                                        request_id: request_id.clone(),
                                        message: "ACP command channel closed while the prompt was running".into(),
                                    },
                                )
                                .await?;
                                cancellation.context("cancel ACP prompt during runtime shutdown")?;
                                return Ok(None);
                            }
                            Some(CommandRequest::Prompt { request_id, .. } | CommandRequest::PromptAttachments { request_id, .. }) => {
                                emit_runtime_event(
                                    events,
                                    RuntimeEvent::CommandRejected { reason: mj_core::event_outcome::OutcomeReason::AdmissionRejected,
                                        request_id,
                                        message: "a prompt is already running".into(),
                                    },
                                )
                                .await?;
                            }
                            Some(CommandRequest::GoalControl { request_id, action }) => {
                                if goal::prepare_control(spec, events, &mut goal_question, config_recovery.is_some(), &request_id, action).await? {
                                    let expected = goal::control_identity(spec, &request_id);
                                    goal_controls.start(spec, events, connection, &session_id, (request_id, action), expected);
                                }
                            }
                            Some(CommandRequest::ClearContext { request_id }) |
                            Some(CommandRequest::RestoreExecutionMode { request_id }) |
                            Some(CommandRequest::SetConfig { request_id, .. }) => {
                                emit_runtime_event(
                                    events,
                                    RuntimeEvent::CommandRejected { reason: mj_core::event_outcome::OutcomeReason::AdmissionRejected,
                                        request_id,
                                        message: "configuration can only be changed while the agent is idle".into(),
                                    },
                                )
                                .await?;
                            }
                            Some(CommandRequest::SetSessionMode { request_id, .. }) => {
                                emit_runtime_event(
                                    events,
                                    RuntimeEvent::CommandRejected { reason: mj_core::event_outcome::OutcomeReason::AdmissionRejected,
                                        request_id,
                                        message: "the session mode can only be changed while the agent is idle".into(),
                                    },
                                )
                                .await?;
                            }
                            Some(CommandRequest::ResolveElicitation {
                                elicitation_id,
                                response,
                                resolved,
                            }) => {
                                if let Some(permission) = prompt_running.then(|| pending_elicitations.take_turn_cancel(&elicitation_id, &response)).flatten() {
                                    // Cancel on a tool permission stops the turn,
                                    // as an interrupt does. Cancelling it answers
                                    // the request `cancelled`. With no turn
                                    // running, the request alone is cancelled.
                                    implementation_rx.close(); approved_plan = None; implementation_deadline = None;
                                    let outcome = cancel_prompt_turn(connection, &session_id, terminals, pending_elicitations)
                                        .map_err(|error| format!("cancel ACP prompt: {error}"));
                                    cancel_send_outcome = Some(match &outcome { Ok(()) => "ok".into(), Err(err) => format!("err: {err}") });
                                    permission.cancel();
                                    if outcome.is_ok() && cancel_deadline.is_none() {
                                        cancel_deadline = Some(tokio::time::Instant::now() + CANCEL_ACK_TIMEOUT);
                                    }
                                    if resolved.send(outcome).is_err() {
                                        tracing::debug!(
                                            session_id = %session_id,
                                            operation = "resolve_elicitation",
                                            %elicitation_id,
                                            "elicitation resolution receiver was already closed"
                                        );
                                    }
                                } else {
                                    let goal_outcome = goal::resolve(connection, &session_id, spec, events, &mut goal_question, config_recovery.is_some(), (&elicitation_id, &response)).await?;
                                    let outcome = if let Some(outcome) = goal_outcome {
                                        outcome
                                    } else { match resolve_session_config_recovery(
                                        connection,
                                        &session_id,
                                        spec,
                                        events,
                                        &mut config_options,
                                        &mut config_recovery,
                                        false,
                                        &elicitation_id,
                                        &response,
                                    )
                                    .await?
                                    {
                                        Some(outcome) => outcome,
                                        None => resolve_pending_elicitation(
                                            pending_elicitations,
                                            &elicitation_id,
                                            response,
                                        ),
                                    }};
                                    if resolved.send(outcome).is_err() {
                                        tracing::debug!(
                                            session_id = %session_id,
                                            operation = "resolve_elicitation",
                                            %elicitation_id,
                                            "elicitation resolution receiver was already closed"
                                        );
                                    }
                                }
                            }
                            Some(CommandRequest::StopBackgroundTask { target, resolved }) => {
                                resolve_background_task_stop(
                                    connection,
                                    &session_id,
                                    terminals,
                                    target,
                                    resolved,
                                )
                                .await;
                            }
                            Some(CommandRequest::ReloadLaunchConfig { resolved, .. }) => {
                                let _ = resolved.send(ReloadResolution::refused(
                                    "cannot reload launch configuration while a turn is active"
                                        .into(),
                                ));
                            }
                        },
                        restored = async {
                            mode_restoration.as_mut().expect("mode restoration branch is guarded").await
                        }, if mode_restoration.is_some() && requests.is_empty() => {
                            mode_restoration = None;
                            implementation_deadline = None;
                            match restored {
                                Ok(state) => {
                                    config_options = state.config_options;
                                    modes = state.modes;
                                    if let Some(message) = state.warning {
                                        emit_runtime_event(events, RuntimeEvent::Warning { message }).await?;
                                    }
                                    emit_runtime_event(events, RuntimeEvent::SessionConfigured { config_options: config_options.clone() }).await?;
                                    emit_runtime_event(events, RuntimeEvent::SessionModesConfigured { modes: modes.clone() }).await?;
                                    let plan = state.plan;
                                    let continuation = format!("The user approved the following plan. Implement it now; the preceding permission cancellation was mj's mode-transition handling.\n\n{plan}");
                                    updates_before = agent_output_count.get();
                                    last_agent_message.clear();
                                    asked_to_compact = false;
                                    spec.step_clock.begin_turn();
                                    prompt = Box::pin(connection.send_request(PromptRequest::new(session_id.clone(), vec![ContentBlock::Text(TextContent::new(continuation))])).block_task());
                                    prompt_running = true;
                                }
                                Err(error) => {
                                    emit_runtime_event(events, RuntimeEvent::Warning { message: format!("Plan implementation stopped: could not restore the policy mode: {error:#}") }).await?;
                                    emit_runtime_event(events, RuntimeEvent::PromptFinished { request_id, stop_reason: PROMPT_ERROR_STOP_REASON.into(), usage: None, diagnostic: None }).await?;
                                    break;
                                }
                            }
                        }
                    }
                }
            }
            CommandRequest::GoalControl { request_id, action } => {
                if goal::prepare_control(
                    spec,
                    events,
                    &mut goal_question,
                    config_recovery.is_some(),
                    &request_id,
                    action,
                )
                .await?
                {
                    let expected = goal::control_identity(spec, &request_id);
                    goal_controls.start(
                        spec,
                        events,
                        connection,
                        &session_id,
                        (request_id, action),
                        expected,
                    );
                }
            }
            CommandRequest::SetConfig {
                request_id,
                key,
                value,
            } => {
                if !policy_permits(enforcement, &config_options, Some(&key), &value) {
                    emit_runtime_event(
                        events,
                        RuntimeEvent::CommandRejected {
                            reason: mj_core::event_outcome::OutcomeReason::CommandFailed,
                            request_id,
                            message: POLICY_OWNED_MODE.into(),
                        },
                    )
                    .await?;
                    continue;
                }
                let previous_model = session_model(&config_options);
                // A model change, even one the bridge then refuses and rolls
                // back, can move the bridge's mode, so the policy follows it.
                let model_change =
                    mj_core::acp::find_session_config_option(&config_options, &key).is_some_and(
                        |option| option.category == Some(SessionConfigOptionCategory::Model),
                    ) || key == "model";
                let applied = apply_session_selector(
                    connection,
                    &session_id,
                    &mut config_options,
                    spec.harness,
                    &key,
                    &value,
                )
                .await;
                match applied {
                    Ok(value) => {
                        if model_change || previous_model != session_model(&config_options) {
                            reconcile_execution_policy(
                                connection,
                                &session_id,
                                spec.harness,
                                enforcement,
                                &mut config_options,
                                &mut modes,
                                events,
                            )
                            .await?;
                        }
                        spec.accepted_config
                            .lock()
                            .map_err(|_| {
                                anyhow!("accepted session configuration lock was poisoned")
                            })?
                            .remember(&key, &value, &config_options);
                        emit_runtime_event(
                            events,
                            RuntimeEvent::ConfigApplied {
                                request_id,
                                key,
                                value,
                                config_options: config_options.clone(),
                            },
                        )
                        .await?;
                    }
                    Err(error) => {
                        if model_change {
                            reconcile_execution_policy(
                                connection,
                                &session_id,
                                spec.harness,
                                enforcement,
                                &mut config_options,
                                &mut modes,
                                events,
                            )
                            .await?;
                            emit_runtime_event(
                                events,
                                RuntimeEvent::SessionConfigured {
                                    config_options: config_options.clone(),
                                },
                            )
                            .await?;
                            emit_runtime_event(
                                events,
                                RuntimeEvent::SessionModesConfigured {
                                    modes: modes.clone(),
                                },
                            )
                            .await?;
                        }
                        emit_runtime_event(
                            events,
                            RuntimeEvent::CommandRejected {
                                reason: mj_core::event_outcome::OutcomeReason::CommandFailed,
                                request_id,
                                message: format!("{error:#}"),
                            },
                        )
                        .await?;
                    }
                }
            }
            CommandRequest::RestoreExecutionMode { request_id } => {
                let applied = async {
                    let warning = leave_plan_for_policy(
                        connection,
                        &session_id,
                        spec.harness,
                        enforcement,
                        &mut config_options,
                        &mut modes,
                    )
                    .await?;
                    current_session_mode(&config_options, &modes)
                        .context("the policy mode was not reported")
                        .map(|value| (value, warning))
                }
                .await;
                match applied {
                    Ok((value, warning)) => {
                        if let Some(message) = warning {
                            emit_runtime_event(events, RuntimeEvent::Warning { message }).await?;
                        }
                        emit_runtime_event(
                            events,
                            RuntimeEvent::SessionModesConfigured {
                                modes: modes.clone(),
                            },
                        )
                        .await?;
                        emit_runtime_event(
                            events,
                            RuntimeEvent::ConfigApplied {
                                request_id,
                                key: "mode".into(),
                                value,
                                config_options: config_options.clone(),
                            },
                        )
                        .await?;
                    }
                    Err(error) => {
                        emit_runtime_event(
                            events,
                            RuntimeEvent::CommandRejected {
                                reason: mj_core::event_outcome::OutcomeReason::CommandFailed,
                                request_id,
                                message: format!("restore execution mode: {error:#}"),
                            },
                        )
                        .await?;
                    }
                }
            }
            CommandRequest::SetSessionMode {
                request_id,
                mode_id,
            } => {
                if !policy_permits(enforcement, &config_options, None, &mode_id) {
                    emit_runtime_event(
                        events,
                        RuntimeEvent::CommandRejected {
                            reason: mj_core::event_outcome::OutcomeReason::CommandFailed,
                            request_id,
                            message: POLICY_OWNED_MODE.into(),
                        },
                    )
                    .await?;
                    continue;
                }
                let advertised = modes.as_ref().is_some_and(|state| {
                    state
                        .available_modes
                        .iter()
                        .any(|mode| mode.id.to_string() == mode_id)
                });
                let grok_plan_fallback =
                    grok::permits_unadvertised_plan_mode(spec.harness, &mode_id);
                let applied = if advertised || grok_plan_fallback {
                    connection
                        .send_request(SetSessionModeRequest::new(
                            session_id.clone(),
                            mode_id.clone(),
                        ))
                        .block_task()
                        .await
                        .map(|_| ())
                        .with_context(|| format!("set session mode to {mode_id}"))
                } else {
                    Err(anyhow!("{mode_id:?} is not an available session mode"))
                };
                match applied {
                    Ok(()) => {
                        if let Some(state) = modes.as_mut() {
                            state.current_mode_id = mode_id.clone().into();
                        }
                        emit_runtime_event(
                            events,
                            RuntimeEvent::SessionModeApplied {
                                request_id,
                                mode_id,
                                config_options: config_options.clone(),
                                modes: modes.clone(),
                            },
                        )
                        .await?;
                    }
                    Err(error) => {
                        emit_runtime_event(
                            events,
                            RuntimeEvent::CommandRejected {
                                reason: mj_core::event_outcome::OutcomeReason::CommandFailed,
                                request_id,
                                message: format!("{error:#}"),
                            },
                        )
                        .await?;
                    }
                }
            }
            CommandRequest::CancelTurnFor { request_id, .. }
            | CommandRequest::Steer { request_id, .. } => {
                emit_runtime_event(
                    events,
                    RuntimeEvent::CommandRejected {
                        reason: mj_core::event_outcome::OutcomeReason::AdmissionRejected,
                        request_id,
                        message: "The requested turn is no longer running".into(),
                    },
                )
                .await?;
            }
            CommandRequest::CancelUnpromptedTurn { request_id, target } => {
                let outcome = if let Some(relay) = spec
                    .terminal_owner
                    .as_ref()
                    .and_then(|owner| owner.upgrade())
                {
                    let connection = connection.clone();
                    let sid = session_id.clone();
                    let terminals = terminals.clone();
                    let pending = pending_elicitations.clone();
                    relay
                        .read(move |relay| {
                            // Keep the relay's turn identity pinned until the
                            // non-blocking ACP cancel notification is queued,
                            // without pausing the relay writer on another task.
                            relay.owns_unprompted_interrupt(&target).then(|| {
                                cancel_prompt_turn(&connection, &sid, &terminals, &pending)
                            })
                        })
                        .await
                } else {
                    None
                };
                if let Some(outcome) = outcome {
                    pending_elicitations.end_withdrawal();
                    report_cancel(events, request_id, outcome).await?;
                } else {
                    emit_runtime_event(
                        events,
                        RuntimeEvent::CommandRejected {
                            reason: mj_core::event_outcome::OutcomeReason::AdmissionRejected,
                            request_id,
                            message: "The requested turn is no longer running".into(),
                        },
                    )
                    .await?;
                }
            }
            CommandRequest::Cancel { request_id, .. } => {
                apply_cancel(
                    connection,
                    &session_id,
                    request_id,
                    events,
                    terminals,
                    pending_elicitations,
                )
                .await?;
                // No prompt runs, so no turn stays withdrawn.
                pending_elicitations.end_withdrawal();
            }
            CommandRequest::ResolveElicitation {
                elicitation_id,
                response,
                resolved,
            } => {
                let goal_outcome = goal::resolve(
                    connection,
                    &session_id,
                    spec,
                    events,
                    &mut goal_question,
                    config_recovery.is_some(),
                    (&elicitation_id, &response),
                )
                .await?;
                let outcome = if let Some(outcome) = goal_outcome {
                    outcome
                } else {
                    let previous_model = session_model(&config_options);
                    let recovered = resolve_session_config_recovery(
                        connection,
                        &session_id,
                        spec,
                        events,
                        &mut config_options,
                        &mut config_recovery,
                        true,
                        &elicitation_id,
                        &response,
                    )
                    .await?;
                    // The answer can change the model like SetConfig does.
                    if previous_model != session_model(&config_options) {
                        reconcile_execution_policy(
                            connection,
                            &session_id,
                            spec.harness,
                            enforcement,
                            &mut config_options,
                            &mut modes,
                            events,
                        )
                        .await?;
                        // The answer published its own configuration before
                        // the policy was restored.
                        emit_runtime_event(
                            events,
                            RuntimeEvent::SessionConfigured {
                                config_options: config_options.clone(),
                            },
                        )
                        .await?;
                        emit_runtime_event(
                            events,
                            RuntimeEvent::SessionModesConfigured {
                                modes: modes.clone(),
                            },
                        )
                        .await?;
                    }
                    match recovered {
                        Some(outcome) => outcome,
                        None => resolve_pending_elicitation(
                            pending_elicitations,
                            &elicitation_id,
                            response,
                        ),
                    }
                };
                if resolved.send(outcome).is_err() {
                    tracing::debug!(
                        session_id = %session_id,
                        operation = "resolve_elicitation",
                        %elicitation_id,
                        "elicitation resolution receiver was already closed"
                    );
                }
            }
            CommandRequest::StopBackgroundTask { target, resolved } => {
                resolve_background_task_stop(connection, &session_id, terminals, target, resolved)
                    .await;
            }
            CommandRequest::ReloadLaunchConfig {
                launch_config,
                subagent_mcp_socket,
                util_mcp_socket,
                managed_subagent,
                environment,
                command,
                args,
                additional_directories,
                supervisor_spec,
                leases,
                #[cfg(unix)]
                on_restart,
                resolved,
            } => {
                let resume_session = launch_config.native_session_id.clone();
                return Ok(Some(SessionRestart::ReloadLaunchConfig {
                    launch_config,
                    subagent_mcp_socket,
                    util_mcp_socket,
                    managed_subagent,
                    environment,
                    command,
                    args,
                    additional_directories,
                    supervisor_spec,
                    leases,
                    #[cfg(unix)]
                    on_restart,
                    resume_session,
                    resolved,
                }));
            }
            CommandRequest::Close { request_id } => {
                let outcome = connection
                    .send_request(CloseSessionRequest::new(session_id.clone()))
                    .block_task()
                    .await;
                emit_close_outcome(events, request_id, outcome).await?;
                break;
            }
        }
    }
    Ok(None)
}

pub(super) fn should_replace_unused_codex_thread(spec: &LaunchSpec) -> bool {
    spec.harness == HarnessKind::Codex
        && spec.resume_session.is_some()
        && spec.native_session_history == NativeSessionHistory::CreatedHereUnused
        && !codex_has_goal(spec)
}

fn codex_has_goal(spec: &LaunchSpec) -> bool {
    spec.harness == HarnessKind::Codex
        && spec
            .goal_recovery
            .lock()
            .expect("goal lock poisoned")
            .state
            .snapshot
            .is_some()
}

#[cfg(test)]
mod mcode_restart_tests {
    use super::*;

    // Hard-won: #1751: a failed MiniMax prompt left its runtime turn active.
    #[test]
    fn mcode_only_restarts_for_recoverable_failures_without_pending_input() {
        let busy = agent_client_protocol::Error::internal_error().data(serde_json::json!({
            "code": "local_session_busy", "retryable": true, "reason": "turn-wait-timeout"
        }));
        assert!(mcode_prompt_needs_restart(
            HarnessKind::Mcode,
            &busy,
            false,
            false
        ));
        assert!(!mcode_prompt_needs_restart(
            HarnessKind::Mcode,
            &busy,
            true,
            false
        ));
        assert!(!mcode_prompt_needs_restart(
            HarnessKind::Mcode,
            &busy,
            false,
            true
        ));
        assert!(!mcode_prompt_needs_restart(
            HarnessKind::Codex,
            &busy,
            false,
            false
        ));
        let not_retryable =
            agent_client_protocol::Error::internal_error().data(serde_json::json!({
                "code": "local_session_busy", "retryable": false, "reason": "turn-wait-timeout"
            }));
        assert!(!mcode_prompt_needs_restart(
            HarnessKind::Mcode,
            &not_retryable,
            false,
            false
        ));
        let decision_blocked =
            agent_client_protocol::Error::internal_error().data(serde_json::json!({
                "code": "local_session_busy", "retryable": true, "reason": "turn-awaiting-decision"
            }));
        assert!(!mcode_prompt_needs_restart(
            HarnessKind::Mcode,
            &decision_blocked,
            false,
            false
        ));
        let upstream = agent_client_protocol::Error::internal_error().data(serde_json::json!(
            "MiniMax Code Runtime failed: BYOK provider minimax_api upstream error: terminated"
        ));
        assert!(mcode_prompt_needs_restart(
            HarnessKind::Mcode,
            &upstream,
            false,
            false
        ));
        let mut restarted = false;
        let failed = Err(busy);
        assert!(mcode_restart_after_prompt(
            HarnessKind::Mcode,
            &failed,
            false,
            false,
            &mut restarted
        ));
        assert!(!mcode_restart_after_prompt(
            HarnessKind::Mcode,
            &failed,
            false,
            false,
            &mut restarted
        ));
        assert!(!mcode_restart_after_prompt(
            HarnessKind::Mcode,
            &Err(not_retryable),
            false,
            false,
            &mut restarted
        ));
        assert!(!restarted);
    }
}
