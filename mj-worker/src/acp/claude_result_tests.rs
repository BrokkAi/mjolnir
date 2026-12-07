//! Claude foreground prompts end only at PromptResponse; raw results still serve autonomous turns.

use super::*;
use serde_json::{Value, json};
use tokio::io::{
    AsyncBufReadExt, AsyncWriteExt, BufReader, DuplexStream, Lines, ReadHalf, WriteHalf,
};

const SESSION: &str = "claude-session";

struct ClaudeProbe {
    input: Lines<BufReader<ReadHalf<DuplexStream>>>,
    output: WriteHalf<DuplexStream>,
    commands: mpsc::Sender<CommandRequest>,
    events: mpsc::Receiver<RuntimeEvent>,
    driver: mj_core::runtime::JoinHandle<Result<Option<SessionRestart>>>,
}

impl Drop for ClaudeProbe {
    fn drop(&mut self) {
        self.driver.abort();
    }
}

impl ClaudeProbe {
    async fn new() -> Self {
        Self::open(false, None).await
    }

    async fn open(
        replay: bool,
        terminal_owner: Option<std::sync::Weak<crate::relay::RelayCell>>,
    ) -> Self {
        let (client, agent) = tokio::io::duplex(64 * 1024);
        let (client_read, client_write) = tokio::io::split(client);
        let (agent_read, agent_write) = tokio::io::split(agent);
        let (commands, mut requests) = mpsc::channel(16);
        let (event_tx, events) = mpsc::channel(128);
        let spec = LaunchSpec {
            operator_away: Default::default(),
            imported_logins: None,
            login_identity: Default::default(),
            bridge_spec_path: None,
            subagent_policy: mj_core::subagent::SubagentPolicy::Native,
            managed_subagent: false,
            instruction_role: None,
            subagent_mcp_socket: None,
            util_mcp_socket: None,
            clear_context_request: None,
            context_restore: None,
            goal_recovery: Default::default(),
            command: "claude-probe".into(),
            args: vec![],
            environment: BTreeMap::new(),
            cwd: PathBuf::from("/workspace"),
            additional_directories: vec![],
            extra_mcp_servers: vec![],
            project_memory: None,
            resume_session: replay.then(|| SESSION.to_owned()),
            native_session_history: NativeSessionHistory::LoadBeforeReplace,
            accepted_config: Default::default(),
            initial_model: None,
            harness: HarnessKind::Claude,
            execution_policy: ExecutionPolicy::ConfiguredApprovals,
            // These probes exercise the person's permission form.
            discovery: false,
            approval_choices: mj_core::config::ApprovalChoices {
                mjolnir_guardian: false,
                ..Default::default()
            },
            acp_activity: AcpActivityClock::default(),
            step_clock: StepClock::default(),
            tools_in_flight: Default::default(),
            terminal_owner,
            turn_context: Default::default(),
            verdict: Some(crate::acp::VerdictSource::Disabled),
            stall_policy: None,
        };
        let driver = mj_core::runtime::spawn(async move {
            drive(
                ByteStreams::new(client_write.compat_write(), client_read.compat()),
                spec,
                &mut requests,
                event_tx,
                Arc::new(Mutex::new(None)),
                false,
            )
            .await
        });
        let mut probe = Self {
            input: BufReader::new(agent_read).lines(),
            output: agent_write,
            commands,
            events,
            driver,
        };
        let init = probe.message().await;
        assert_eq!(init["method"], "initialize");
        assert!(
            init["params"]["clientCapabilities"]["_meta"]["jetbrains"]["air"]["capabilities"]
                .as_array()
                .unwrap()
                .iter()
                .any(|value| value == "backgroundSubagents")
        );
        probe
            .result(
                &init,
                json!({"protocolVersion": 1, "agentCapabilities": {"loadSession": true}, "_meta": {"steering": {"supported": true}, "jetbrains": {"air": {"capabilities": ["nativeSubagentSessions", "backgroundSubagents"]}}}}),
            )
            .await;
        let new = probe.message().await;
        assert_eq!(
            new["method"],
            if replay {
                "session/load"
            } else {
                "session/new"
            }
        );
        if !replay {
            assert_eq!(
                new["params"]["_meta"]["claudeCode"]["emitRawSDKMessages"],
                json!([{"type":"result"}])
            );
        }
        if replay {
            probe.autonomous_turn("replayed-turn").await;
        }
        probe
            .result(
                &new,
                json!({"sessionId": SESSION, "modes": {
                    "currentModeId": "default", "availableModes": [
                        {"id": "default", "name": "Default"}, {"id": "auto", "name": "Auto"},
                    ]
                }}),
            )
            .await;
        let mode = probe.message().await;
        assert_eq!(mode["method"], "session/set_mode");
        probe.result(&mode, json!({})).await;
        probe
    }

    async fn message(&mut self) -> Value {
        let line = tokio::time::timeout(Duration::from_secs(5), self.input.next_line())
            .await
            .expect("ACP message timed out")
            .unwrap()
            .expect("ACP closed unexpectedly");
        serde_json::from_str(&line).unwrap()
    }

    /// Nothing reaches the adapter for a moment. In particular, no
    /// `$/cancel_request` for a reply the adapter is holding.
    async fn no_message(&mut self) {
        let message = tokio::time::timeout(Duration::from_millis(50), self.input.next_line()).await;
        assert!(
            message.is_err(),
            "unexpected ACP message to the adapter: {message:?}"
        );
    }

    async fn send(&mut self, message: Value) {
        self.output
            .write_all(format!("{message}\n").as_bytes())
            .await
            .unwrap();
    }

    async fn result(&mut self, request: &Value, result: Value) {
        self.send(json!({"jsonrpc": "2.0", "id": request["id"], "result": result}))
            .await;
    }

    async fn chunk(&mut self, text: &str) {
        self.send(json!({
            "jsonrpc": "2.0",
            "method": "session/update",
            "params": {"sessionId": SESSION, "update": {
                "sessionUpdate": "agent_message_chunk",
                "content": {"type": "text", "text": text},
            }},
        }))
        .await;
    }

    async fn autonomous_turn(&mut self, task_id: &str) {
        self.send(json!({
            "jsonrpc": "2.0", "method": "session/update",
            "params": {"sessionId": SESSION, "update": {
                "sessionUpdate": "async_task_spawned", "asyncTaskId": task_id,
                "name": "Claude is working", "taskType": "turn",
                "showInTranscript": false, "canStop": true,
            }},
        }))
        .await;
    }

    async fn sdk_result(&mut self, message: Value) {
        self.send(json!({
            "jsonrpc": "2.0",
            "method": "_claude/sdkMessage",
            "params": {"sessionId": SESSION, "message": message},
        }))
        .await;
    }

    async fn prompt(&mut self, request_id: &str, text: &str) -> Value {
        self.commands
            .send(CommandRequest::Prompt {
                request_id: request_id.into(),
                prompt: vec![ContentBlock::Text(TextContent::new(text))],
            })
            .await
            .unwrap();
        let prompt = self.message().await;
        assert_eq!(prompt["method"], "session/prompt");
        prompt
    }

    async fn event(&mut self) -> RuntimeEvent {
        tokio::time::timeout(Duration::from_secs(5), self.events.recv())
            .await
            .expect("runtime event timed out")
            .expect("runtime stopped")
    }

    /// Wait until `request_id` finishes, and return its stop reason
    /// and usage. Any other prompt finishing first fails the test.
    async fn finished(&mut self, request_id: &str) -> (String, Option<mj_core::usage::TokenUsage>) {
        loop {
            let event = self.event().await;
            if let RuntimeEvent::PromptFinished {
                request_id: finished,
                stop_reason,
                usage,
                ..
            } = &event
            {
                assert_eq!(finished, request_id, "the wrong prompt finished");
                return (stop_reason.clone(), usage.clone());
            }
        }
    }

    /// Drain events for a moment and require that no prompt finishes.
    async fn no_finish(&mut self, _running_prompt: &str) {
        let deadline = tokio::time::Instant::now() + Duration::from_millis(100);
        while let Ok(Some(event)) = tokio::time::timeout_at(deadline, self.events.recv()).await {
            assert!(
                !matches!(event, RuntimeEvent::PromptFinished { .. }),
                "no prompt may finish yet: {event:?}"
            );
        }
    }

    async fn close(mut self) {
        self.commands
            .send(CommandRequest::Close {
                request_id: "close".into(),
            })
            .await
            .unwrap();
        let close = loop {
            let message = self.message().await;
            assert_ne!(message["method"], "$/cancel_request");
            if message["method"] == "session/close" {
                break message;
            }
        };
        self.result(&close, json!({})).await;
        let result = tokio::time::timeout(Duration::from_secs(5), &mut self.driver)
            .await
            .expect("the runtime exits after close")
            .expect("the runtime does not panic");
        assert!(result.expect("close succeeds").is_none());
    }
}

#[cfg(unix)]
struct RelayPeer {
    probe: ClaudeProbe,
    relay: Arc<crate::relay::RelayCell>,
    in_flight: BTreeMap<String, crate::relay::RelayCommand>,
    _directory: tempfile::TempDir,
}

#[cfg(unix)]
impl RelayPeer {
    async fn new() -> Self {
        use crate::relay::{BackgroundWorkPolicy, DurableRelay, HarnessTurnPolicy};
        let directory = tempfile::tempdir().unwrap();
        let mut durable = DurableRelay::open(directory.path(), SESSION, "test").unwrap();
        durable.set_harness_turn_policy(HarnessTurnPolicy::ClaudeAdapter);
        durable.set_background_work_policy(BackgroundWorkPolicy::AirTasks);
        let relay = Arc::new(crate::relay::RelayCell::new(durable));
        let mut peer = Self {
            probe: ClaudeProbe::open(false, Some(Arc::downgrade(&relay))).await,
            relay,
            in_flight: BTreeMap::new(),
            _directory: directory,
        };
        loop {
            if matches!(peer.event().await, RuntimeEvent::SessionConfigured { .. }) {
                break;
            }
        }
        peer
    }

    async fn event(&mut self) -> RuntimeEvent {
        let event = self.probe.event().await;
        crate::worker_runtime::record_runtime_event(
            &self.relay,
            &mut self.in_flight,
            event.clone(),
        )
        .unwrap();
        event
    }

    async fn prompt(&mut self) -> Value {
        let command = crate::relay::RelayCommand::Prompt {
            prompt: vec![ContentBlock::Text(TextContent::new(
                "start background work",
            ))],
        };
        let relay_command = command.clone();
        self.relay
            .write(move |relay| {
                crate::relay::test_support::submit_relay(relay, "prompt-1", relay_command);
                assert_eq!(relay.claim_pending_commands(true).unwrap().len(), 1);
            })
            .await;
        self.in_flight.insert("prompt-1".into(), command);
        self.probe.prompt("prompt-1", "start background work").await
    }

    async fn finished(&mut self) {
        loop {
            if matches!(self.event().await, RuntimeEvent::PromptFinished { .. }) {
                break;
            }
        }
    }
}

#[cfg(unix)]
#[tokio::test]
async fn autonomous_interrupt_rechecks_the_turn_in_the_acp_inbox() {
    use mj_core::relay::{RelayCommand, RelayObservation, TurnInterruptTarget};

    for settled in [false, true] {
        let mut peer = RelayPeer::new().await;
        let start_ordinal = {
            peer.relay
                .write(move |relay| {
                    let start_ordinal = relay
                        .record_observation(RelayObservation::HarnessTurnStarted {
                            started_at_ms: 1,
                        })
                        .unwrap();
                    crate::relay::test_support::submit_relay(
                        relay,
                        "exact-interrupt",
                        RelayCommand::CancelTurnTarget {
                            target: TurnInterruptTarget::Autonomous { start_ordinal },
                        },
                    );
                    assert_eq!(relay.claim_pending_commands(true).unwrap().len(), 1);
                    if settled {
                        relay
                            .record_observation(RelayObservation::HarnessTurnSettled {
                                origin: None,
                                autonomous: None,
                                prompt_in_flight: false,
                            })
                            .unwrap();
                        relay
                            .record_observation(RelayObservation::HarnessTurnStarted {
                                started_at_ms: 2,
                            })
                            .unwrap();
                    }
                    start_ordinal
                })
                .await
        };
        peer.probe
            .commands
            .send(CommandRequest::CancelUnpromptedTurn {
                request_id: "exact-interrupt".into(),
                target: TurnInterruptTarget::Autonomous { start_ordinal },
            })
            .await
            .unwrap();
        let event = loop {
            let event = peer.probe.event().await;
            if matches!(&event,
                RuntimeEvent::CommandRejected { request_id, .. }
                | RuntimeEvent::CancelApplied { request_id } if request_id == "exact-interrupt")
            {
                break event;
            }
        };
        if settled {
            assert!(
                matches!(event, RuntimeEvent::CommandRejected { request_id, .. } if request_id == "exact-interrupt")
            );
        } else {
            assert!(
                matches!(event, RuntimeEvent::CancelApplied { request_id } if request_id == "exact-interrupt")
            );
            assert_eq!(peer.probe.message().await["method"], "session/cancel");
        }
    }
}

/// Notification ingress can outrun the prompt loop even though the adapter
/// emits the response first. The relay restores that order before queue claims.
#[cfg(unix)]
#[tokio::test]
async fn an_autonomous_spawn_waits_for_the_prompt_boundary_unless_it_already_ended() {
    use crate::relay::RelayCommand;
    use mj_core::relay::{RELAY_EVENT_GENESIS_DIGEST, RelayExecutionState, RelayObservation};
    for ended_first in [false, true] {
        let mut peer = RelayPeer::new().await;
        let prompt = peer.prompt().await;
        peer.probe.chunk("Started background work.").await;
        peer.probe.sdk_result(success("human")).await;
        loop {
            if matches!(peer.event().await, RuntimeEvent::ClaudeTurnResult(_)) {
                break;
            }
        }
        {
            let state = peer.relay.read(|relay| relay.operational_state()).await;
            assert!(state.active_prompt.is_some());
            assert!(state.harness_turn.is_none());
            assert_eq!(state.execution, RelayExecutionState::Running);
        }
        peer.probe.autonomous_turn("next-turn").await;
        loop {
            if matches!(peer.event().await, RuntimeEvent::AirTaskChanged { .. }) {
                break;
            }
        }
        if ended_first {
            peer.probe
                .send(
                    json!({"jsonrpc":"2.0", "method":"session/update", "params": {
                        "sessionId": SESSION, "update": {"sessionUpdate":"async_task_state_update",
                        "asyncTaskId":"next-turn", "state":"completed"}
                    }}),
                )
                .await;
            loop {
                if matches!(peer.event().await, RuntimeEvent::AirTaskChanged { .. }) {
                    break;
                }
            }
        }
        {
            peer.relay
                .write(move |relay| {
                    assert!(relay.operational_state().harness_turn.is_none());
                    crate::relay::test_support::submit_relay(
                        relay,
                        "queued-prompt",
                        RelayCommand::Prompt {
                            prompt: vec![ContentBlock::Text(TextContent::new("next request"))],
                        },
                    );
                    assert!(relay.claim_pending_commands(true).unwrap().is_empty());
                    let controls = relay.operational_state().turn_controls.unwrap();
                    assert_eq!(controls.interrupt, Some(RelayCommand::CancelTurn));
                    assert_eq!(controls.primary.unwrap().command, RelayCommand::CancelTurn);
                })
                .await;
        }
        peer.probe
            .result(&prompt, json!({"stopReason":"end_turn"}))
            .await;
        peer.finished().await;
        {
            peer.relay.write(move |relay| {
            assert_eq!(
                relay.operational_state().harness_turn.is_some(),
                !ended_first
            );
            let events = relay.events_after(0, RELAY_EVENT_GENESIS_DIGEST).unwrap();
            let boundary = events.iter().position(|event| matches!(event.observation,
                RelayObservation::CommandCompleted { ref command_id, .. } if command_id == "prompt-1")).unwrap();
            let start = events.iter().position(|event| {
                matches!(
                    event.observation,
                    RelayObservation::HarnessTurnStarted { .. }
                )
            });
            if ended_first {
                assert!(start.is_none());
                assert_eq!(
                    relay.claim_pending_commands(true).unwrap()[0].command_id,
                    "queued-prompt"
                );
            } else {
                assert!(start.unwrap() > boundary);
                assert!(relay.claim_pending_commands(true).unwrap().is_empty());
            }
            }).await;
        }
        if !ended_first {
            peer.probe.chunk("Autonomous answer").await;
            peer.probe.sdk_result(success("task-notification")).await;
            loop {
                if matches!(peer.event().await, RuntimeEvent::ClaudeTurnResult(_)) {
                    break;
                }
            }
            assert!(
                peer.relay
                    .write(|relay| relay.claim_pending_commands(true).unwrap().is_empty())
                    .await
            );
            peer.probe
                .send(
                    json!({"jsonrpc":"2.0", "method":"session/update", "params": {
                        "sessionId": SESSION, "update": {"sessionUpdate":"async_task_state_update",
                        "asyncTaskId":"next-turn", "state":"completed"}
                    }}),
                )
                .await;
            loop {
                if matches!(peer.event().await, RuntimeEvent::AirTaskChanged { .. }) {
                    break;
                }
            }
            assert_eq!(
                peer.relay
                    .write(|relay| relay.claim_pending_commands(true).unwrap()[0]
                        .command_id
                        .clone())
                    .await,
                "queued-prompt"
            );
        }
        peer.probe.close().await;
    }
}

#[cfg(unix)]
#[tokio::test]
async fn a_native_child_can_send_output_and_request_permission_after_the_prompt_response() {
    use mj_core::native_agent::{NativeAgentEvent, NativeAgentState};
    let mut peer = RelayPeer::new().await;
    let prompt = peer.prompt().await;
    peer.probe.send(json!({"jsonrpc":"2.0", "method":"session/update", "params": {
        "sessionId":SESSION, "update":{"sessionUpdate":"subagent_spawned", "subagentSessionId":"child",
        "name":"review", "task":"inspect source", "capabilities":{}}
    }})).await;
    peer.probe.chunk("The child is reviewing.").await;
    peer.probe
        .result(&prompt, json!({"stopReason":"end_turn"}))
        .await;
    peer.finished().await;
    {
        let state = peer.relay.read(|relay| relay.operational_state()).await;
        assert!(state.active_prompt.is_none());
        assert_eq!(
            state
                .native_agents
                .iter()
                .find(|agent| agent.session_id == "child")
                .unwrap()
                .state,
            NativeAgentState::Running
        );
    }
    peer.probe
        .send(
            json!({"jsonrpc":"2.0", "method":"session/update", "params": {
                "sessionId":"child", "update":{"sessionUpdate":"agent_message_chunk",
                "content":{"type":"text", "text":"Still reviewing."}}
            }}),
        )
        .await;
    loop {
        if matches!(
            peer.event().await,
            RuntimeEvent::NativeAgent {
                event: NativeAgentEvent::Update { .. }
            }
        ) {
            break;
        }
    }
    peer.probe.send(json!({"jsonrpc":"2.0", "id":"child-permission", "method":"session/request_permission",
        "params":{"sessionId":"child", "toolCall":{"toolCallId":"child-read", "title":"Read source", "kind":"read"},
        "options":[{"optionId":"approve", "name":"Approve once", "kind":"allow_once"},
        {"optionId":"reject", "name":"Reject", "kind":"reject_once"}]}
    })).await;
    let request = loop {
        if let RuntimeEvent::ElicitationRequested { request } = peer.event().await {
            break request;
        }
    };
    assert!(request.message.contains("child"));
    // Hard-won: 509af374e: a child's call ID can match an unrelated parent row.
    assert_eq!(request.tool_permission.unwrap().tool_call_id, None);
    let (resolved, response) = oneshot::channel();
    peer.probe
        .commands
        .send(CommandRequest::ResolveElicitation {
            elicitation_id: request.id,
            response: ElicitationResponse::Decline,
            resolved,
        })
        .await
        .unwrap();
    response.await.unwrap().unwrap();
    let answer = peer.probe.message().await;
    assert_eq!(answer["id"], "child-permission");
    assert_eq!(answer["result"]["outcome"]["optionId"], "reject");
    {
        let state = peer.relay.read(|relay| relay.operational_state()).await;
        assert!(state.active_prompt.is_none());
        assert!(state.harness_turn.is_none());
        assert_eq!(
            state
                .native_agents
                .iter()
                .find(|agent| agent.session_id == "child")
                .unwrap()
                .state,
            NativeAgentState::Running
        );
    }
    peer.probe.close().await;
}

fn success(origin: &str) -> Value {
    json!({
        "type": "result",
        "subtype": "success",
        "is_error": false,
        "num_turns": 2,
        "stop_reason": "end_turn",
        "result": "done",
        "usage": {
            "input_tokens": 100,
            "output_tokens": 7,
            "cache_read_input_tokens": 1000,
            "cache_creation_input_tokens": 10,
        },
        "origin": {"kind": origin},
    })
}

/// The report of a cycle that a steer interrupted.
fn steer_interruption() -> Value {
    json!({
        "type": "result",
        "subtype": "error_during_execution",
        "is_error": true,
        "num_turns": 1,
        "stop_reason": null,
        "errors": ["[ede_diagnostic] result_type=user last_content_type=n/a stop_reason=null"],
        "usage": {"input_tokens": 50, "output_tokens": 3},
        "origin": {"kind": "human"},
        "queued_turn_count": 1,
    })
}

// Hard-won: 53fdab4c1: Claude native sub-agent usage was discarded with the prompt response metadata.
#[tokio::test]
async fn claude_prompt_usage_includes_native_agents_without_recounting_the_parent() {
    let mut probe = ClaudeProbe::new().await;
    let prompt = probe.prompt("with-agents", "delegate to Sonnet").await;
    probe.chunk("Done.").await;
    probe
        .result(
            &prompt,
            json!({
                "stopReason":"end_turn",
                "usage":{"totalTokens":1117,"inputTokens":100,"outputTokens":7,
                    "cachedReadTokens":1000,"cachedWriteTokens":10},
                "_meta":{"quota":{
                    "token_count":{"totalTokens":1117,"inputTokens":100,"outputTokens":7,
                        "cachedInputTokens":1000,"cachedWriteTokens":10,"reasoningOutputTokens":0},
                    "model_usage":[
                        {"model":"claude-opus-5-5","token_count":{"totalTokens":1117,
                            "inputTokens":100,"outputTokens":7,"cachedInputTokens":1000,
                            "cachedWriteTokens":10,"reasoningOutputTokens":0}},
                        {"model":"claude-sonnet-5-5","token_count":{"totalTokens":2234,
                            "inputTokens":200,"outputTokens":14,"cachedInputTokens":2000,
                            "cachedWriteTokens":20,"reasoningOutputTokens":0}}
                    ]}}
            }),
        )
        .await;
    let (_, usage) = probe.finished("with-agents").await;
    let usage = usage.unwrap();
    assert_eq!(usage.scope, mj_core::usage::UsageScope::Turn);
    assert_eq!(
        (usage.total_tokens, usage.input_tokens, usage.output_tokens),
        (3351, 300, 21)
    );
    assert_eq!(
        (usage.cached_read_tokens, usage.cached_write_tokens),
        (Some(3000), Some(30))
    );
    let models = &usage.provider_details.as_ref().unwrap().model_usage;
    assert_eq!(models["claude-opus-5-5"].total_tokens, 1117);
    assert_eq!(models["claude-sonnet-5-5"].total_tokens, 2234);

    // A partial breakdown must retain the known main-loop remainder instead
    // of shrinking the total or assigning that remainder to the parent model.
    let partial = probe.prompt("partial", "reply directly").await;
    probe.chunk("Done.").await;
    probe
        .result(
            &partial,
            json!({"stopReason":"end_turn",
                "usage":{"totalTokens":1117,"inputTokens":100,"outputTokens":7,
                    "cachedReadTokens":1000,"cachedWriteTokens":10},
                "_meta":{"quota":{"model_usage":[{"model":"claude-opus-5-5",
                    "token_count":{"totalTokens":111,"inputTokens":10,"outputTokens":1,
                        "cachedInputTokens":100,"cachedWriteTokens":0}}]}}
            }),
        )
        .await;
    let (_, usage) = probe.finished("partial").await;
    let usage = usage.unwrap();
    assert_eq!(usage.total_tokens, 1117);
    assert_eq!(
        usage.provider_details.unwrap().model_usage["claude-opus-5-5"].total_tokens,
        111
    );

    // Older adapters and turns with no breakdown retain their flat usage,
    // and never inherit the preceding turn's native-agent rows.
    let next = probe.prompt("without-agents", "reply directly").await;
    probe.chunk("Done.").await;
    probe
        .result(
            &next,
            json!({"stopReason":"end_turn",
                "usage":{"totalTokens":11,"inputTokens":8,"outputTokens":3},
                "_meta":{"quota":{"model_usage":[]}}
            }),
        )
        .await;
    let (_, usage) = probe.finished("without-agents").await;
    let usage = usage.unwrap();
    assert_eq!(usage.total_tokens, 11);
    assert!(usage.provider_details.is_none());
    probe.close().await;
}

// Hard-won: #1106: Claude session-limit turns lost usage before AIR sessionFailure preserved response usage
#[tokio::test]
async fn claude_session_failure_preserves_whole_turn_usage() {
    let mut probe = ClaudeProbe::new().await;
    let prompt = probe
        .prompt("quota-limited", "Run the delegated work")
        .await;
    let title = "The Claude account has no available quota.";
    probe
        .result(
            &prompt,
            json!({
                "stopReason": "end_turn",
                "usage": {"totalTokens":1117,"inputTokens":100,"outputTokens":7,
                    "cachedReadTokens":1000,"cachedWriteTokens":10},
                "_meta": {
                    "jetbrains": {"air": {"version": 1, "sessionFailure": {
                        "id": "turn-1:error", "revision": 1, "category": "limit",
                        "severity": "error", "actions": [], "title": title
                    }}},
                    "quota": {
                        "token_count":{"totalTokens":1117,"inputTokens":100,"outputTokens":7,
                            "cachedInputTokens":1000,"cachedWriteTokens":10,"reasoningOutputTokens":0},
                        "model_usage": [
                            {"model":"claude-opus-5-5","token_count":{"totalTokens":1117,
                                "inputTokens":100,"outputTokens":7,"cachedInputTokens":1000,
                                "cachedWriteTokens":10,"reasoningOutputTokens":0}},
                            {"model":"claude-sonnet-5-5","token_count":{"totalTokens":2234,
                                "inputTokens":200,"outputTokens":14,"cachedInputTokens":2000,
                                "cachedWriteTokens":20,"reasoningOutputTokens":0}}
                        ]
                    }
                }
            }),
        )
        .await;

    let (stop_reason, diagnostic, usage) = loop {
        if let RuntimeEvent::PromptFinished {
            request_id,
            stop_reason,
            diagnostic,
            usage,
            ..
        } = probe.event().await
        {
            assert_eq!(request_id, "quota-limited");
            break (stop_reason, diagnostic, usage);
        }
    };
    assert_eq!(stop_reason, mj_core::diagnostic::QUOTA_STOP_REASON);
    let diagnostic = diagnostic.expect("quota failure carries a diagnostic");
    assert_eq!(diagnostic.message, title);
    assert_eq!(diagnostic.code.as_deref(), Some("usageLimitExceeded"));

    let usage = usage.expect("the failed prompt still reported usage");
    assert_eq!(usage.scope, mj_core::usage::UsageScope::Turn);
    assert_eq!(
        (usage.total_tokens, usage.input_tokens, usage.output_tokens),
        (3351, 300, 21)
    );
    assert_eq!(
        (usage.cached_read_tokens, usage.cached_write_tokens),
        (Some(3000), Some(30))
    );
    let models = usage.provider_details.unwrap().model_usage;
    assert_eq!(models.len(), 2);
    assert_eq!(models["claude-opus-5-5"].total_tokens, 1117);
    assert_eq!(models["claude-sonnet-5-5"].total_tokens, 2234);
    probe.close().await;
}

#[tokio::test]
async fn malformed_claude_model_accounting_reports_incomplete_usage() {
    let mut probe = ClaudeProbe::new().await;
    // Missing counters, inconsistent totals, duplicate rows and overflow must
    // not silently become complete usage attributed to the selected model.
    let valid = json!({"model":"claude-sonnet-5-5","token_count":{
        "totalTokens":11,"inputTokens":8,"outputTokens":3,
        "cachedInputTokens":0,"cachedWriteTokens":0}});
    let mut inconsistent = valid.clone();
    inconsistent["token_count"]["totalTokens"] = json!(12);
    let mut overflow = valid.clone();
    overflow["token_count"]["inputTokens"] = json!(u64::MAX);
    for rows in [
        json!([{"model":"claude-sonnet-5-5","token_count":{"totalTokens":11}}]),
        json!([inconsistent]),
        json!([valid.clone(), valid]),
        json!([overflow]),
    ] {
        let prompt = probe.prompt("bad-accounting", "reply directly").await;
        probe.chunk("Done.").await;
        probe
            .result(
                &prompt,
                json!({"stopReason":"end_turn",
                    "usage":{"totalTokens":11,"inputTokens":8,"outputTokens":3},
                    "_meta":{"quota":{"model_usage":rows}}
                }),
            )
            .await;
        loop {
            match probe.event().await {
                RuntimeEvent::Warning { message }
                    if message.starts_with("Claude per-model usage") =>
                {
                    break;
                }
                RuntimeEvent::PromptFinished { .. } => {
                    panic!("malformed accounting must report its failure")
                }
                _ => {}
            }
        }
        let (_, usage) = probe.finished("bad-accounting").await;
        let usage = usage.unwrap();
        assert_eq!(usage.scope, mj_core::usage::UsageScope::Unspecified);
        assert_eq!(usage.total_tokens, 11);
        assert!(usage.provider_details.is_none());
    }
    probe.close().await;
}

// Hard-won: 65a7390: Claude prompts stayed running because the result from their answer cycle did not end them.
#[tokio::test]
async fn a_claude_prompt_ends_at_its_response_while_background_work_continues() {
    let mut probe = ClaudeProbe::new().await;
    let first = probe.prompt("prompt-1", "start a background agent").await;
    probe.chunk("Started it; I will report back.").await;
    probe.sdk_result(success("human")).await;
    probe.no_finish("prompt-1").await;
    probe
        .result(
            &first,
            json!({"stopReason":"end_turn", "usage": {
                "totalTokens":1117, "inputTokens":100, "outputTokens":7,
                "cachedReadTokens":1000, "cachedWriteTokens":10
            }}),
        )
        .await;
    let (stop_reason, usage) = probe.finished("prompt-1").await;
    assert_eq!(stop_reason, "EndTurn");
    let usage = usage.expect("the response's usage is recorded");
    assert_eq!(usage.output_tokens, 7);
    assert_eq!(usage.total_tokens, 1117);
    probe.no_message().await;
    let second = probe.prompt("prompt-2", "what did it find?").await;
    probe.chunk("It found three files.").await;
    probe.sdk_result(success("human")).await;
    probe.no_finish("prompt-2").await;
    probe
        .result(&second, json!({"stopReason":"max_tokens"}))
        .await;
    assert_eq!(probe.finished("prompt-2").await.0, "MaxTokens");
    probe.close().await;
}

#[tokio::test]
async fn the_adapter_reply_still_ends_a_prompt_that_no_result_ended() {
    let mut probe = ClaudeProbe::new().await;
    let first = probe.prompt("prompt-1", "/context").await;
    probe.chunk("Context: 12k tokens").await;
    probe
        .result(&first, json!({"stopReason": "end_turn"}))
        .await;
    assert_eq!(probe.finished("prompt-1").await.0, "EndTurn");
    // A result the coordinator relays after the reply won the race is for a
    // prompt that already ended.
    probe.sdk_result(success("human")).await;
    probe.no_finish("prompt-1").await;
    let second = probe.prompt("prompt-2", "carry on").await;
    probe.chunk("ok").await;
    probe
        .result(&second, json!({"stopReason": "end_turn"}))
        .await;
    assert_eq!(probe.finished("prompt-2").await.0, "EndTurn");
    probe.close().await;
}

#[tokio::test]
async fn a_cancel_in_flight_lets_the_reply_end_the_prompt() {
    let mut probe = ClaudeProbe::new().await;
    let prompt = probe.prompt("prompt-1", "go").await;
    probe
        .commands
        .send(CommandRequest::Cancel {
            request_id: "cancel-1".into(),
            steering_prompt: None,
        })
        .await
        .unwrap();
    assert_eq!(probe.message().await["method"], "session/cancel");
    probe.sdk_result(success("human")).await;
    probe.no_finish("prompt-1").await;
    probe
        .result(&prompt, json!({"stopReason": "cancelled"}))
        .await;
    assert_eq!(probe.finished("prompt-1").await.0, "Cancelled");
    probe.close().await;
}

/// #1137: the cancellation acknowledgement and an SDK cycle result can arrive
/// while Claude's prompt is still running. Only the prompt response lets the
/// worker claim the Move's checkpoint; the controller needs no idle guess.
#[cfg(unix)]
#[tokio::test]
async fn a_move_checkpoint_waits_for_the_cancelled_claude_prompt_response() {
    use crate::relay::{DurableRelay, HarnessTurnPolicy, RelayCommand, test_support::submit_relay};
    use crate::worker_runtime::record_runtime_event;

    let directory = tempfile::tempdir().unwrap();
    let mut durable = DurableRelay::open(directory.path(), SESSION, "test").unwrap();
    durable.set_harness_turn_policy(HarnessTurnPolicy::ClaudeAdapter);
    let relay = Arc::new(crate::relay::RelayCell::new(durable));
    let mut in_flight = BTreeMap::new();
    let mut probe = ClaudeProbe::new().await;
    loop {
        let event = probe.event().await;
        let configured = matches!(event, RuntimeEvent::SessionConfigured { .. });
        record_runtime_event(&relay, &mut in_flight, event).unwrap();
        if configured {
            break;
        }
    }
    let command = RelayCommand::Prompt {
        prompt: vec![ContentBlock::Text(TextContent::new("go"))],
    };
    {
        let relay_command = command.clone();
        relay
            .write(move |durable| {
                submit_relay(durable, "prompt-1", relay_command);
                assert_eq!(
                    durable.claim_pending_commands(true).unwrap()[0].command_id,
                    "prompt-1"
                );
                submit_relay(
                    durable,
                    "move-cut",
                    RelayCommand::BeginCheckpoint {
                        reason: Some("Move".into()),
                        preserves_uncertain_steering: false,
                    },
                );
                submit_relay(durable, "cancel-1", RelayCommand::CancelTurn);
                let claimed = durable.claim_pending_commands(true).unwrap();
                assert_eq!(claimed.len(), 1);
                assert_eq!(claimed[0].command_id, "cancel-1");
            })
            .await;
    }
    in_flight.insert("prompt-1".into(), command);
    in_flight.insert("cancel-1".into(), RelayCommand::CancelTurn);
    let prompt = probe.prompt("prompt-1", "go").await;
    probe
        .commands
        .send(CommandRequest::Cancel {
            request_id: "cancel-1".into(),
            steering_prompt: None,
        })
        .await
        .unwrap();
    assert_eq!(probe.message().await["method"], "session/cancel");
    probe.sdk_result(success("human")).await;
    // Cross the pipe buffer boundary while the cancelled prompt still owns work.
    probe.chunk(&"still working ".repeat(8192)).await;
    let mut acknowledged = false;
    let mut cycle_result = false;
    let mut output_received = false;
    while !(acknowledged && cycle_result && output_received) {
        let event = probe.event().await;
        acknowledged |= matches!(event, RuntimeEvent::CancelApplied { .. });
        cycle_result |= matches!(event, RuntimeEvent::ClaudeTurnResult(_));
        output_received |= matches!(&event, RuntimeEvent::SessionUpdate { update } if update["sessionUpdate"] == "agent_message_chunk");
        assert!(!matches!(event, RuntimeEvent::PromptFinished { .. }));
        record_runtime_event(&relay, &mut in_flight, event).unwrap();
        relay
            .write(|durable| {
                assert!(durable.claim_pending_commands(true).unwrap().is_empty());
                assert!(durable.operational_state().checkpoint_ready.is_none());
                assert!(durable.operational_state().active_prompt.is_some());
            })
            .await;
    }
    probe
        .result(&prompt, json!({"stopReason": "cancelled"}))
        .await;
    loop {
        let event = probe.event().await;
        let finished = matches!(event, RuntimeEvent::PromptFinished { .. });
        record_runtime_event(&relay, &mut in_flight, event).unwrap();
        if finished {
            break;
        }
    }
    {
        relay
            .write(|durable| {
                let claimed = durable.claim_pending_commands(true).unwrap();
                assert_eq!(claimed.len(), 1);
                assert_eq!(claimed[0].command_id, "move-cut");
                durable.record_checkpoint_ready("move-cut").unwrap();
                assert!(durable.operational_state().checkpoint_ready.is_some());
                assert!(durable.operational_state().active_prompt.is_none());
            })
            .await;
    }
    probe.close().await;
}

#[tokio::test]
async fn background_and_interrupted_cycles_do_not_end_the_prompt() {
    let mut probe = ClaudeProbe::new().await;
    let prompt = probe.prompt("prompt-1", "go").await;
    probe.sdk_result(success("task-notification")).await;
    probe.sdk_result(steer_interruption()).await;
    probe.no_finish("prompt-1").await;
    probe.chunk("done").await;
    probe.sdk_result(success("human")).await;
    probe.no_finish("prompt-1").await;
    probe
        .result(&prompt, json!({"stopReason": "end_turn"}))
        .await;
    assert_eq!(probe.finished("prompt-1").await.0, "EndTurn");
    probe.close().await;
}

async fn steer(probe: &mut ClaudeProbe) -> Value {
    probe
        .commands
        .send(CommandRequest::Steer {
            request_id: "steer-1".into(),
            active_prompt_id: "prompt-1".into(),
            steering_prompt: ClaimedSteeringPrompt {
                attachment_root: None,
                queued_command_id: "queued-1".into(),
                prompt: vec![ContentBlock::Text(TextContent::new("use the other file"))],
            },
        })
        .await
        .unwrap();
    let steering = probe.message().await;
    assert_eq!(steering["method"], SESSION_STEERING_METHOD);
    steering
}

async fn steer_applied(probe: &mut ClaudeProbe) {
    loop {
        match probe.event().await {
            RuntimeEvent::SteerApplied { request_id, .. } => {
                assert_eq!(request_id, "steer-1");
                return;
            }
            RuntimeEvent::PromptFinished { .. } => {
                panic!("the prompt finished before the steer was applied")
            }
            _ => {}
        }
    }
}

// Hard-won: 65a7390: A steered Claude cycle could finish without settling the prompt when no interruption flag arrived.
#[tokio::test]
async fn the_steered_cycle_ends_the_prompt_whether_or_not_an_interruption_is_reported() {
    for interrupted in [true, false] {
        let mut probe = ClaudeProbe::new().await;
        let prompt = probe.prompt("prompt-1", "go").await;
        probe.chunk("Working on the first file").await;
        let steering = steer(&mut probe).await;
        probe
            .result(&steering, json!({"outcome": "injected"}))
            .await;
        steer_applied(&mut probe).await;
        if interrupted {
            probe.sdk_result(steer_interruption()).await;
        }
        probe.no_finish("prompt-1").await;
        probe.chunk("Switched to the other file.").await;
        probe.sdk_result(success("human")).await;
        probe.no_finish("prompt-1").await;
        probe
            .result(&prompt, json!({"stopReason":"end_turn"}))
            .await;
        assert_eq!(
            probe.finished("prompt-1").await.0,
            "EndTurn",
            "{interrupted}"
        );
        probe.close().await;
    }
}

#[tokio::test]
async fn a_steer_still_waiting_for_its_acknowledgement_is_settled_before_the_prompt_ends() {
    let mut probe = ClaudeProbe::new().await;
    let prompt = probe.prompt("prompt-1", "go").await;
    let steering = steer(&mut probe).await;
    probe.chunk("done").await;
    probe.sdk_result(success("human")).await;
    probe
        .result(&prompt, json!({"stopReason":"end_turn"}))
        .await;
    // The loop waits briefly for the steer's answer before ending the prompt.
    probe
        .result(&steering, json!({"outcome": "injected"}))
        .await;
    steer_applied(&mut probe).await;
    assert_eq!(probe.finished("prompt-1").await.0, "EndTurn");
    probe.close().await;
}

#[tokio::test]
async fn autonomous_turn_spawns_are_live_edges_and_not_replayed_history() {
    let mut probe = ClaudeProbe::open(true, None).await;
    probe.autonomous_turn("live-turn").await;
    let mut replay_seen = false;
    loop {
        if let RuntimeEvent::AirTaskChanged {
            session_id,
            update: AirTaskUpdate::TurnSpawned { task_id, replayed },
        } = probe.event().await
        {
            assert_eq!(session_id, "claude-session");
            if task_id == "replayed-turn" {
                assert!(replayed);
                replay_seen = true;
            } else {
                assert_eq!(task_id, "live-turn");
                assert!(!replayed);
                assert!(replay_seen);
                break;
            }
        }
    }
    probe.close().await;
}

/// Stop while Claude Code works on its own reaches the adapter as
/// `session/cancel`. The relay ends that turn at the interrupted cycle's
/// result, which the runtime forwards like any other.
// Hard-won: 4c379ac: Escape did nothing while Claude continued its own background work.
#[tokio::test]
async fn stop_while_claude_works_on_its_own_sends_session_cancel() {
    let mut probe = ClaudeProbe::new().await;
    probe.autonomous_turn("silent-turn").await;
    probe
        .commands
        .send(CommandRequest::Cancel {
            request_id: "stop-1".into(),
            steering_prompt: None,
        })
        .await
        .unwrap();
    assert_eq!(probe.message().await["method"], "session/cancel");
    loop {
        match probe.event().await {
            RuntimeEvent::CancelApplied { request_id } => {
                assert_eq!(request_id, "stop-1");
                break;
            }
            RuntimeEvent::CommandRejected { message, .. } => panic!("Stop was refused: {message}"),
            _ => {}
        }
    }
    let mut interrupted = success("task-notification");
    interrupted["subtype"] = json!("error_during_execution");
    interrupted["is_error"] = json!(true);
    probe.sdk_result(interrupted).await;
    loop {
        if let RuntimeEvent::ClaudeTurnResult(result) = probe.event().await {
            assert_eq!(result.origin_kind.as_deref(), Some("task-notification"));
            break;
        }
    }
    probe.close().await;
}

/// A local command such as `/context` makes no model call. The adapter sends
/// its text after the result and then answers the prompt, so the reply ends
/// the prompt and the text is recorded inside it.
#[tokio::test]
async fn a_local_command_ends_at_the_reply_after_its_text() {
    let mut probe = ClaudeProbe::new().await;
    let prompt = probe.prompt("prompt-1", "/context").await;
    let mut local = success("human");
    local["num_turns"] = json!(0);
    local["usage"]["output_tokens"] = json!(0);
    local["local_command"] = json!("/context");
    local["result"] = json!("Context: 12k of 200k tokens");
    probe.sdk_result(local).await;
    probe.chunk("Context: 12k of 200k tokens").await;
    probe
        .result(&prompt, json!({"stopReason": "end_turn"}))
        .await;
    let mut text_seen = false;
    loop {
        let event = probe.event().await;
        match &event {
            RuntimeEvent::SessionUpdate { update }
                if update["sessionUpdate"] == "agent_message_chunk" =>
            {
                text_seen = true;
            }
            RuntimeEvent::PromptFinished {
                request_id,
                stop_reason,
                ..
            } => {
                assert_eq!(request_id, "prompt-1");
                assert_eq!(stop_reason, "EndTurn");
                assert!(text_seen, "the command's text belongs to its prompt");
                break;
            }
            _ => {}
        }
    }
    probe.close().await;
}

/// R4-3: a session that only ever changed its model made the adapter send
/// "Auto mode unavailable" as agent text. Claude Code wrote no transcript,
/// because no model cycle ran, yet that text marked the session used, and
/// the worker that replaced it refused to start a fresh session. Only a
/// cycle's result, or a prompt, is evidence that Claude Code wrote one.
// Hard-won: f70600d: An adapter notice marked a never-prompted Claude session used and caused resume crash loops.
#[tokio::test]
async fn adapter_text_outside_any_cycle_does_not_mark_the_session_used() {
    let mut probe = ClaudeProbe::new().await;
    probe
        .chunk(
            "**Auto mode unavailable:** the selected model does not support Auto mode; using Accept edits instead.",
        )
        .await;
    loop {
        match probe.event().await {
            RuntimeEvent::NativeSessionUsed => {
                panic!("adapter text with no cycle marked the native session used")
            }
            RuntimeEvent::SessionUpdate { update }
                if update["sessionUpdate"] == "agent_message_chunk" =>
            {
                break;
            }
            _ => {}
        }
    }

    // A result is a cycle Claude Code ran, and wrote down.
    probe.sdk_result(success("task-notification")).await;
    let mut used = false;
    loop {
        match probe.event().await {
            RuntimeEvent::NativeSessionUsed => used = true,
            RuntimeEvent::ClaudeTurnResult(_) => break,
            _ => {}
        }
    }
    assert!(used, "the result must be reported before it is relayed");
    probe.close().await;
}
