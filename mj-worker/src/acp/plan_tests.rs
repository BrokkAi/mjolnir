use super::*;
use serde_json::{Value, json};
use tokio::io::{
    AsyncBufReadExt, AsyncWriteExt, BufReader, DuplexStream, Lines, ReadHalf, WriteHalf,
};

fn plan_action(action: &str) -> ElicitationResponse {
    ElicitationResponse::Accept {
        content: BTreeMap::from([(
            PLAN_REVIEW_ACTION.into(),
            ElicitationValue::String(action.into()),
        )]),
    }
}

fn implement() -> ElicitationResponse {
    plan_action("implement")
}

fn bridge_plan_request(harness: HarnessKind) -> Option<(Value, &'static str)> {
    // Claude v0.108.0: src/tests/acp-scenarios/__snapshots__/air/exit-plan-approve.jsonl
    // Codex v1.15.0: src/__tests__/scenarios/data/air/plan-review-permission.jsonl
    let (fixture, reject) = match harness {
        HarnessKind::Claude => (
            include_str!("testdata/plan-permissions/claude-0.108.0-air.json"),
            "reject",
        ),
        HarnessKind::Codex => (
            include_str!("testdata/plan-permissions/codex-1.15.0-air.json"),
            "revise_plan",
        ),
        _ => return None,
    };
    let mut params: Value = serde_json::from_str(fixture).unwrap();
    params["sessionId"] = json!("plan-session");
    Some((params, reject))
}

fn permission(plan: &str, options: &[&str]) -> Value {
    let (mut request, _) = bridge_plan_request(HarnessKind::Claude).unwrap();
    request["toolCall"]["rawInput"]["plan"] = json!(plan);
    let offered = request["options"].as_array().unwrap();
    request["options"] = options.iter().map(|id| {
        offered.iter().find(|option| option["optionId"] == *id).cloned().unwrap_or_else(|| {
            assert_eq!(*id, "exit-plan-clear-bypass");
            json!({"optionId": id, "name": "Yes, clear context and bypass permissions", "kind": "allow_always"})
        })
    }).collect::<Vec<_>>().into();
    request
}

fn mode_config(current: &str) -> Value {
    json!([{
        "id": "mode", "name": "Mode", "category": "mode", "type": "select", "currentValue": current,
        "options": [
            {"value": "default", "name": "Default"}, {"value": "plan", "name": "Plan"},
            {"value": "auto", "name": "Auto"}, {"value": "acceptEdits", "name": "Accept edits"},
            {"value": "bypassPermissions", "name": "Bypass"}
        ]
    }])
}

#[tokio::test]
async fn codex_yolo_suppresses_only_the_bundled_bubblewrap_startup_warning() {
    let warning = "Codex could not find bubblewrap on PATH. Install bubblewrap with your OS package manager. See the sandbox prerequisites: https://developers.openai.com/codex/concepts/sandboxing#prerequisites. Codex will use the bundled bubblewrap in the meantime.";
    for (harness, policy, suppress_prerequisite) in [
        (HarnessKind::Codex, ExecutionPolicy::Unconstrained, true),
        (
            HarnessKind::Codex,
            ExecutionPolicy::ConfiguredApprovals,
            false,
        ),
        (HarnessKind::Claude, ExecutionPolicy::Unconstrained, false),
    ] {
        let mut probe = PlanProbe::with_harness(policy, false, harness).await;
        for (severity, title, details, suppressed) in [
            ("warning", warning, None, suppress_prerequisite),
            ("error", warning, None, false),
            (
                "warning",
                warning,
                Some("Additional sandbox failure"),
                false,
            ),
            (
                "warning",
                "bubblewrap could not create a user namespace",
                None,
                false,
            ),
        ] {
            let failure = json!({
                "id": "startup-warning", "revision": 1, "category": "unknown",
                "severity": severity, "title": title, "details": details, "actions": []
            });
            let mut update = json!({
                "sessionUpdate": "session_info_update", "title": "Session title",
                "_meta": {"jetbrains": {"air": {"version": 1, "sessionFailure": failure}}}
            });
            probe
                .send(json!({
                    "jsonrpc": "2.0", "method": "session/update",
                    "params": {"sessionId": "plan-session", "update": update}
                }))
                .await;
            let received = loop {
                if let RuntimeEvent::SessionUpdate { update } = probe.event().await
                    && update["title"] == "Session title"
                {
                    break update;
                }
            };
            if suppressed {
                update["_meta"]["jetbrains"]["air"]
                    .as_object_mut()
                    .unwrap()
                    .remove("sessionFailure");
            }
            assert_eq!(
                received, update,
                "{harness:?} {policy:?} {severity} {title}"
            );
        }
    }
}

async fn set_claude_config_mode(probe: &mut PlanProbe, request_id: &str, mode: &str) {
    probe
        .commands
        .send(CommandRequest::SetConfig {
            request_id: request_id.into(),
            key: "mode".into(),
            value: mode.into(),
        })
        .await
        .unwrap();
    let request = probe.message().await;
    assert_eq!(request["method"], "session/set_config_option");
    assert_eq!(request["params"]["value"], mode);
    probe
        .result(&request, json!({"configOptions": mode_config(mode)}))
        .await;
    loop {
        if let RuntimeEvent::ConfigApplied { key, value, .. } = probe.event().await {
            assert_eq!(key, "mode");
            assert_eq!(value, mode);
            break;
        }
    }
}

// Hard-won: f8bb425: Leaving Claude Plan mode forced bypassPermissions under Guardian.
#[tokio::test]
async fn claude_plan_mode_stays_active_and_exit_restores_the_policy_mode() {
    for (policy, desired) in [
        (ExecutionPolicy::ConfiguredApprovals, "auto"),
        (ExecutionPolicy::Unconstrained, "bypassPermissions"),
    ] {
        for config in [false, true] {
            let mut probe = PlanProbe::with_config(policy, config).await;
            if config {
                set_claude_config_mode(&mut probe, "enter-plan", "plan").await;
            } else {
                probe
                    .commands
                    .send(CommandRequest::SetSessionMode {
                        request_id: "enter-plan".into(),
                        mode_id: "plan".into(),
                    })
                    .await
                    .unwrap();
                let entering = probe.message().await;
                assert_eq!(entering["params"]["modeId"], "plan");
                probe.result(&entering, json!({})).await;
                loop {
                    if let RuntimeEvent::SessionModeApplied { request_id, .. } = probe.event().await
                    {
                        assert_eq!(request_id, "enter-plan");
                        break;
                    }
                }
            }
            // Entering Plan must not immediately send another request that
            // restores the launch policy.
            probe.no_message().await;
            probe
                .commands
                .send(CommandRequest::RestoreExecutionMode {
                    request_id: "exit-plan".into(),
                })
                .await
                .unwrap();
            let restoring = probe.message().await;
            if config {
                assert_eq!(restoring["method"], "session/set_config_option");
                assert_eq!(restoring["params"]["value"], desired);
            } else {
                assert_eq!(restoring["method"], "session/set_mode");
                assert_eq!(restoring["params"]["modeId"], desired);
            }
            while let Ok(event) = probe.events.try_recv() {
                assert!(!matches!(event, RuntimeEvent::ConfigApplied { .. }));
            }
            probe
                .result(
                    &restoring,
                    if config {
                        json!({"configOptions": mode_config(desired)})
                    } else {
                        json!({})
                    },
                )
                .await;
            loop {
                if let RuntimeEvent::ConfigApplied {
                    request_id,
                    key,
                    value,
                    ..
                } = probe.event().await
                {
                    assert_eq!(request_id, "exit-plan");
                    assert_eq!(key, "mode");
                    assert_eq!(value, desired);
                    break;
                }
            }
            probe.no_message().await;
            probe.close().await;
        }
    }
}

/// The worker owns the mode it enforces: a caller outside it, such as an
/// older controller, cannot select another mode, and nothing reaches Claude.
/// Plan stays available.
// Hard-won: 9249142: a Guardian session put in bypassPermissions stayed there when Claude refused Auto
#[tokio::test]
async fn a_caller_outside_the_worker_cannot_move_a_policy_owned_mode() {
    let mut probe = PlanProbe::with_config(ExecutionPolicy::ConfiguredApprovals, true).await;
    for (request_id, value) in [
        ("accept-edits", "acceptEdits"),
        ("bypass", "bypassPermissions"),
    ] {
        probe
            .commands
            .send(CommandRequest::SetConfig {
                request_id: request_id.into(),
                key: "mode".into(),
                value: value.into(),
            })
            .await
            .unwrap();
        loop {
            match probe.event().await {
                RuntimeEvent::CommandRejected {
                    request_id: rejected,
                    message,
                    ..
                } => {
                    assert_eq!(rejected, request_id);
                    assert!(message.contains("permission policy"), "{message}");
                    break;
                }
                RuntimeEvent::ConfigApplied { .. } => panic!("{value} must be refused"),
                _ => {}
            }
        }
        probe.no_message().await;
    }
    set_claude_config_mode(&mut probe, "enter-plan", "plan").await;
    probe.close().await;
}

/// `mode` reaches a bridge's Mode selector whatever its id, so the policy's
/// ownership follows the same resolution.
// Hard-won: 853cd39: the `mode` alias reached a differently named policy selector unchecked
#[test]
fn a_mode_alias_is_checked_against_the_selector_it_reaches() {
    let options: Vec<SessionConfigOption> = serde_json::from_value(json!([{
        "id": "interaction_mode", "name": "Mode", "category": "mode", "type": "select",
        "currentValue": "auto", "options": [
            {"value": "auto", "name": "Auto"}, {"value": "plan", "name": "Plan"},
            {"value": "bypassPermissions", "name": "Bypass"}
        ]
    }]))
    .unwrap();
    let guardian = HarnessKind::Claude.execution_enforcement(ExecutionPolicy::ConfiguredApprovals);
    for key in ["mode", "interaction_mode"] {
        assert!(
            !policy_permits(guardian, &options, Some(key), "bypassPermissions"),
            "{key}"
        );
        assert!(
            policy_permits(guardian, &options, Some(key), "plan"),
            "{key}"
        );
    }
}

/// On a model without Auto the bridge does not list it, and the mode selector
/// must stay the policy's: no other mode can be chosen then either.
// Hard-won: 49cecf8: without Auto on offer the mode selector stopped being owned
#[test]
fn a_guardian_mode_selector_stays_owned_without_auto_on_offer() {
    let options: Vec<SessionConfigOption> = serde_json::from_value(json!([{
        "id": "mode", "name": "Mode", "category": "mode", "type": "select",
        "currentValue": "default", "options": [
            {"value": "default", "name": "Default"}, {"value": "plan", "name": "Plan"},
            {"value": "bypassPermissions", "name": "Bypass"}
        ]
    }]))
    .unwrap();
    let guardian = HarnessKind::Claude.execution_enforcement(ExecutionPolicy::ConfiguredApprovals);
    assert_eq!(
        guardian.unwrap().owned_config_keys(&options),
        vec!["mode".to_owned()]
    );
    assert!(!policy_permits(
        guardian,
        &options,
        Some("mode"),
        "bypassPermissions"
    ));
    assert!(policy_permits(guardian, &options, Some("mode"), "plan"));
}

/// A `mode` selector without the optional Mode category is still the one a
/// SetConfig for `mode` reaches, so the policy owns it.
// Hard-won: 9888b76: a `mode` selector without the Mode category was not owned
#[test]
fn an_uncategorized_mode_selector_is_policy_owned() {
    let options: Vec<SessionConfigOption> = serde_json::from_value(json!([{
        "id": "mode", "name": "Mode", "type": "select", "currentValue": "auto",
        "options": [
            {"value": "auto", "name": "Auto"}, {"value": "plan", "name": "Plan"},
            {"value": "bypassPermissions", "name": "Bypass"}
        ]
    }]))
    .unwrap();
    let guardian = HarnessKind::Claude.execution_enforcement(ExecutionPolicy::ConfiguredApprovals);
    assert_eq!(
        guardian.unwrap().owned_config_keys(&options),
        vec!["mode".to_owned()]
    );
    assert!(!policy_permits(
        guardian,
        &options,
        Some("mode"),
        "bypassPermissions"
    ));
}

/// A model whose catalogue omits Auto has refused it as plainly as an error
/// answer: leaving Plan takes Claude's default mode with a warning.
// Hard-won: d33f5a5: an unadvertised policy mode failed the command instead of keeping the session usable
#[tokio::test]
async fn leaving_plan_without_auto_on_offer_takes_claudes_default_mode() {
    let without_auto = json!([{
        "id": "mode", "name": "Mode", "category": "mode", "type": "select", "currentValue": "plan",
        "options": [
            {"value": "default", "name": "Default"}, {"value": "plan", "name": "Plan"},
            {"value": "acceptEdits", "name": "Accept edits"}
        ]
    }]);
    let mut probe = PlanProbe::config_only(ExecutionPolicy::ConfiguredApprovals).await;
    probe
        .commands
        .send(CommandRequest::SetConfig {
            request_id: "enter-plan".into(),
            key: "mode".into(),
            value: "plan".into(),
        })
        .await
        .unwrap();
    let entering = probe.message().await;
    probe
        .result(&entering, json!({"configOptions": without_auto}))
        .await;
    probe
        .commands
        .send(CommandRequest::RestoreExecutionMode {
            request_id: "exit-plan".into(),
        })
        .await
        .unwrap();
    let default = probe.message().await;
    assert_eq!(default["params"]["value"], "default");
    let mut left = without_auto.clone();
    left[0]["currentValue"] = json!("default");
    probe.result(&default, json!({"configOptions": left})).await;
    let mut warned = false;
    loop {
        match probe.event().await {
            RuntimeEvent::Warning { message } if message.contains("does not offer") => {
                warned = true;
            }
            RuntimeEvent::ConfigApplied {
                request_id, value, ..
            } if request_id == "exit-plan" => {
                assert_eq!(value, "default");
                break;
            }
            RuntimeEvent::CommandRejected { message, .. } => panic!("{message}"),
            RuntimeEvent::Stopped => panic!("leaving Plan ended the session"),
            _ => {}
        }
    }
    assert!(warned);
    probe.no_message().await;
    probe.close().await;
}

/// Kimi carries its execution mode on the Plan selector, like Claude, so it
/// leaves Plan through the worker, which restores the policy's own mode.
// Hard-won: ac3b724: refusing every mode but Plan and the policy's left Kimi stuck in Plan
#[tokio::test]
async fn kimi_leaves_plan_for_the_policy_mode() {
    let mut probe =
        PlanProbe::with_harness(ExecutionPolicy::Unconstrained, true, HarnessKind::Kimi).await;
    set_claude_config_mode(&mut probe, "enter-plan", "plan").await;
    let mut surface = mj_core::acp::surface::AcpSessionSurface::default();
    surface.set_harness_kind(HarnessKind::Kimi);
    surface.set_config_options(&serde_json::from_value::<Vec<_>>(mode_config("plan")).unwrap());
    assert_eq!(
        surface.plan_control(false),
        Ok(mj_core::acp::PlanControl::RestoreExecutionMode)
    );
    probe
        .commands
        .send(CommandRequest::RestoreExecutionMode {
            request_id: "exit-plan".into(),
        })
        .await
        .unwrap();
    let restoring = probe.message().await;
    assert_eq!(restoring["method"], "session/set_config_option");
    assert_eq!(restoring["params"]["value"], "auto");
    // Hard-won: ce521dc: Kimi answers with the configuration it held before
    // the change, so a strict confirmation failed every Plan exit.
    probe
        .result(&restoring, json!({"configOptions": mode_config("plan")}))
        .await;
    loop {
        match probe.event().await {
            RuntimeEvent::ConfigApplied {
                request_id, value, ..
            } if request_id == "exit-plan" => {
                assert_eq!(value, "auto");
                break;
            }
            RuntimeEvent::CommandRejected { message, .. } => panic!("{message}"),
            _ => {}
        }
    }
    probe.no_message().await;
    probe.close().await;
}

// Hard-won: 734385a: a refused approval mode skipped Muse's guardian auto-review
#[tokio::test]
async fn muse_guardian_keeps_auto_review_when_the_bridge_refuses_its_approval_mode() {
    // The probe's handshake asserts that `auto_review on` follows the refused
    // approval mode; the session then reports the refusal and keeps serving.
    let mut probe = PlanProbe::refusing_policy_mode(
        ExecutionPolicy::ConfiguredApprovals,
        false,
        HarnessKind::Muse,
    )
    .await;
    loop {
        if let RuntimeEvent::Warning { message } = probe.event().await {
            assert!(message.contains("this bridge refuses it"), "{message}");
            break;
        }
    }
    probe.no_message().await;
    probe.close().await;
}

// Hard-won: 734385a: leaving Plan only retried a refused Auto, so Plan could not be left
#[tokio::test]
async fn leaving_plan_takes_claudes_default_mode_when_auto_is_refused() {
    let mut probe = PlanProbe::refusing_policy_mode(
        ExecutionPolicy::ConfiguredApprovals,
        true,
        HarnessKind::Claude,
    )
    .await;
    set_claude_config_mode(&mut probe, "enter-plan", "plan").await;
    probe
        .commands
        .send(CommandRequest::RestoreExecutionMode {
            request_id: "exit-plan".into(),
        })
        .await
        .unwrap();
    let auto = probe.message().await;
    assert_eq!(auto["params"]["value"], "auto");
    probe.refuse(&auto).await;
    let default = probe.message().await;
    assert_eq!(default["method"], "session/set_config_option");
    assert_eq!(default["params"]["value"], "default");
    probe
        .result(&default, json!({"configOptions": mode_config("default")}))
        .await;
    let mut warned = false;
    loop {
        match probe.event().await {
            RuntimeEvent::Warning { message } if message.contains("this bridge refuses it") => {
                warned = true;
            }
            RuntimeEvent::ConfigApplied {
                request_id, value, ..
            } if request_id == "exit-plan" => {
                assert_eq!(value, "default");
                break;
            }
            RuntimeEvent::CommandRejected { message, .. } => panic!("{message}"),
            _ => {}
        }
    }
    assert!(warned, "leaving Plan for another mode must say why");
    probe.no_message().await;
    probe.close().await;
}

#[tokio::test]
async fn a_refused_claude_plan_exit_reports_failure_without_continuing() {
    let mut probe = PlanProbe::with_config(ExecutionPolicy::ConfiguredApprovals, true).await;
    set_claude_config_mode(&mut probe, "enter-plan", "plan").await;
    probe
        .commands
        .send(CommandRequest::RestoreExecutionMode {
            request_id: "exit-plan".into(),
        })
        .await
        .unwrap();
    let restoring = probe.message().await;
    // An acknowledgement that still reports Plan is not a successful exit.
    probe
        .result(&restoring, json!({"configOptions": mode_config("plan")}))
        .await;
    loop {
        match probe.event().await {
            RuntimeEvent::ConfigApplied { .. } => panic!("unconfirmed mode must not succeed"),
            RuntimeEvent::CommandRejected {
                request_id,
                message,
                ..
            } => {
                assert_eq!(request_id, "exit-plan");
                assert!(message.contains("reports"), "{message}");
                break;
            }
            _ => {}
        }
    }
    probe.no_message().await;
}

/// A real ACP transport with the agent side controlled by the test. No fake
/// depends on runtime implementation order beyond the protocol under test.
struct PlanProbe {
    operator_away: OperatorAway,
    input: Lines<BufReader<ReadHalf<DuplexStream>>>,
    output: WriteHalf<DuplexStream>,
    commands: mpsc::Sender<CommandRequest>,
    events: mpsc::Receiver<RuntimeEvent>,
    driver: mj_core::runtime::JoinHandle<Result<Option<SessionRestart>>>,
}

impl Drop for PlanProbe {
    fn drop(&mut self) {
        self.driver.abort();
    }
}

impl PlanProbe {
    async fn new(policy: ExecutionPolicy) -> Self {
        Self::with_config(policy, false).await
    }

    async fn with_config(policy: ExecutionPolicy, config: bool) -> Self {
        Self::with_harness(policy, config, HarnessKind::Claude).await
    }

    async fn with_harness(policy: ExecutionPolicy, config: bool, harness: HarnessKind) -> Self {
        Self::with_ownership(policy, config, harness, false).await
    }

    async fn with_ownership(
        policy: ExecutionPolicy,
        config: bool,
        harness: HarnessKind,
        managed_subagent: bool,
    ) -> Self {
        Self::open(policy, config, harness, managed_subagent, false, true).await
    }

    /// A Claude probe whose bridge carries its modes only on the `mode`
    /// config option, with no legacy mode list.
    async fn config_only(policy: ExecutionPolicy) -> Self {
        Self::open(policy, true, HarnessKind::Claude, false, false, false).await
    }

    /// A probe whose bridge answers the startup request for the policy mode
    /// with a refusal, as Claude Code does when a model cannot use Auto.
    async fn refusing_policy_mode(
        policy: ExecutionPolicy,
        config: bool,
        harness: HarnessKind,
    ) -> Self {
        Self::open(policy, config, harness, false, true, true).await
    }

    async fn open(
        policy: ExecutionPolicy,
        config: bool,
        harness: HarnessKind,
        managed_subagent: bool,
        refuse_mode: bool,
        legacy_modes: bool,
    ) -> Self {
        let (client, agent) = tokio::io::duplex(4096);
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
            managed_subagent,
            instruction_role: None,
            subagent_mcp_socket: None,
            util_mcp_socket: None,
            clear_context_request: None,
            context_restore: None,
            goal_recovery: Default::default(),
            command: "plan-probe".into(),
            args: vec![],
            environment: BTreeMap::new(),
            cwd: PathBuf::from("/workspace"),
            additional_directories: vec![],
            extra_mcp_servers: vec![],
            project_memory: None,
            resume_session: None,
            native_session_history: NativeSessionHistory::LoadBeforeReplace,
            accepted_config: Default::default(),
            initial_model: None,
            harness,
            execution_policy: policy,
            // These probes exercise the person's permission form.
            discovery: false,
            approval_choices: mj_core::config::ApprovalChoices {
                mjolnir_guardian: false,
                ..Default::default()
            },
            acp_activity: AcpActivityClock::default(),
            step_clock: StepClock::default(),
            tools_in_flight: Default::default(),
            terminal_owner: None,
            turn_context: Default::default(),
            verdict: Some(crate::acp::VerdictSource::Disabled),
            stall_policy: None,
        };
        let operator_away = spec.operator_away.clone();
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
            operator_away,
            input: BufReader::new(agent_read).lines(),
            output: agent_write,
            commands,
            events,
            driver,
        };
        let init = probe.message().await;
        assert_eq!(init["method"], "initialize");
        probe.result(&init, json!({
            "protocolVersion": 1,
            "_meta": {"jetbrains": {"air": {"version": 1, "capabilities": ["nativeSubagentSessions", "backgroundSubagents"]}}}
        })).await;
        let enforcement = harness.execution_enforcement(policy);
        // Muse advertises its approval policy the way muse-acp does:
        // `approval_mode` plus the `auto_review` selector. Every other
        // harness in this probe uses the legacy mode list.
        let mut options = if harness == HarnessKind::Muse {
            crate::acp::tests::muse_policy_options()
        } else if config {
            mode_config("plan")
        } else {
            json!([])
        };
        // dsh-acp carries its permission policy on its own selector.
        if harness == HarnessKind::Dsh {
            options.as_array_mut().unwrap().push(json!(
                {"id": "permission_mode", "name": "Tool permissions", "type": "select",
                 "currentValue": "ask", "options": [
                    {"value": "ask", "name": "Ask before sensitive tools"},
                    {"value": "allow", "name": "Allow sensitive tools"},
                    {"value": "deny", "name": "Deny sensitive tools"}
                ]}
            ));
        }
        let new = probe.message().await;
        assert_eq!(new["method"], "session/new");
        // Hard-won: 49d62f2d8: the all-harness fixture omitted Antigravity's default mode.
        probe
            .result(
                &new,
                if legacy_modes {
                    let mut modes = json!([
                        {"id": "plan", "name": "Plan"}, {"id": "auto", "name": "Auto"},
                        {"id": "bypassPermissions", "name": "Bypass"},
                        {"id": "agent", "name": "Agent"},
                        {"id": "agent-full-access", "name": "Full access"},
                        {"id": "allowAll", "name": "Allow all"}
                    ]);
                    if harness == HarnessKind::Antigravity {
                        modes
                            .as_array_mut()
                            .unwrap()
                            .push(json!({"id": "default", "name": "Default"}));
                    }
                    json!({"sessionId": "plan-session", "configOptions": options.clone(), "modes": {
                        "currentModeId": "plan", "availableModes": modes
                    }})
                } else {
                    json!({"sessionId": "plan-session", "configOptions": options.clone()})
                },
            )
            .await;
        // A harness that carries its approval policy on a config selector
        // (Muse on `approval_mode`) is driven through `set_config_option`
        // whatever the probe's `config` flag says; the rest use the flag.
        let enforced = enforcement.and_then(|mode| mode.acp_mode());
        if let Some(enforced) = enforced
            && let Some(selector) = enforcement.and_then(|mode| mode.acp_mode_selector())
        {
            let mode = probe.message().await;
            assert_eq!(mode["method"], "session/set_config_option");
            assert_eq!(mode["params"]["configId"], selector);
            assert_eq!(mode["params"]["value"], enforced);
            if refuse_mode {
                probe.refuse(&mode).await;
            } else {
                crate::acp::tests::select_option(
                    &mut options,
                    &json!({"configId": selector, "value": enforced}),
                );
                probe
                    .result(&mode, json!({"configOptions": options.clone()}))
                    .await;
            }
        } else if let Some(enforced) = enforced
            && config
        {
            let mode = probe.message().await;
            assert_eq!(mode["method"], "session/set_config_option");
            assert_eq!(mode["params"]["value"], enforced);
            if refuse_mode {
                probe.refuse(&mode).await;
                // Claude answers a refusal by taking its default mode.
                if harness == HarnessKind::Claude {
                    let default = probe.message().await;
                    assert_eq!(default["method"], "session/set_config_option");
                    assert_eq!(default["params"]["value"], "default");
                    probe
                        .result(&default, json!({"configOptions": mode_config("default")}))
                        .await;
                }
            } else {
                probe
                    .result(&mode, json!({"configOptions": mode_config(enforced)}))
                    .await;
            }
        } else if let Some(enforced) = enforced {
            let mode = probe.message().await;
            assert_eq!(mode["method"], "session/set_mode");
            assert_eq!(mode["params"]["modeId"], enforced);
            probe.result(&mode, json!({})).await;
        }
        // Muse's auto-review is off in every session the bridge opens, and
        // dsh-acp keeps a session's permission policy in its record, so the
        // worker selects each on every open that enforces it.
        if let Some((key, value)) = enforcement.and_then(|mode| mode.acp_setting()) {
            let setting = probe.message().await;
            assert_eq!(setting["method"], "session/set_config_option");
            assert_eq!(setting["params"]["configId"], key);
            assert_eq!(setting["params"]["value"], value);
            crate::acp::tests::select_option(
                &mut options,
                &json!({"configId": key, "value": value}),
            );
            probe
                .result(&setting, json!({"configOptions": options}))
                .await;
        }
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

    /// Answer a mode request the way Claude Code refuses Auto.
    async fn refuse(&mut self, request: &Value) {
        self.send(json!({"jsonrpc": "2.0", "id": request["id"], "error": {
            "code": -32603, "message": "Internal error",
            "data": {"details": "Cannot set permission mode: this bridge refuses it"}
        }}))
        .await;
    }

    /// Finish a prompt the way a working harness does: one line of answer,
    /// then the result. A turn that produces nothing at all is reported as
    /// unanswered rather than finished (#970).
    async fn answered(&mut self, request: &Value) {
        self.send(json!({
            "jsonrpc": "2.0",
            "method": "session/update",
            "params": {
                "sessionId": "plan-session",
                "update": {
                    "sessionUpdate": "agent_message_chunk",
                    "content": {"type": "text", "text": "done"},
                },
            },
        }))
        .await;
        self.result(request, json!({"stopReason": "end_turn"}))
            .await;
    }

    async fn event(&mut self) -> RuntimeEvent {
        tokio::time::timeout(Duration::from_secs(5), self.events.recv())
            .await
            .expect("runtime event timed out")
            .expect("runtime stopped")
    }

    async fn approve(&mut self, plan: &str, options: &[&str]) -> (Value, String, Value) {
        self.commands
            .send(CommandRequest::Prompt {
                request_id: "original-prompt".into(),
                prompt: vec![ContentBlock::Text(TextContent::new("Make a plan"))],
            })
            .await
            .unwrap();
        let prompt = self.message().await;
        assert_eq!(prompt["method"], "session/prompt");
        self.send(json!({"jsonrpc": "2.0", "id": "permission-1", "method": "session/request_permission", "params": permission(plan, options)})).await;
        let id = loop {
            if let RuntimeEvent::ElicitationRequested { request } = self.event().await {
                break request.id;
            }
        };
        self.answer(&id).await.unwrap();
        let answer = self.message().await;
        assert_eq!(answer["id"], "permission-1");
        (prompt, id, answer)
    }

    async fn answer(&mut self, id: &str) -> std::result::Result<(), String> {
        self.answer_with(id, implement()).await
    }

    async fn answer_with(
        &mut self,
        id: &str,
        answer: ElicitationResponse,
    ) -> std::result::Result<(), String> {
        let (resolved, response) = oneshot::channel();
        self.commands
            .send(CommandRequest::ResolveElicitation {
                elicitation_id: id.into(),
                response: answer,
                resolved,
            })
            .await
            .unwrap();
        response.await.unwrap()
    }

    async fn no_message(&mut self) {
        let message = tokio::time::timeout(Duration::from_millis(30), self.input.next_line()).await;
        assert!(
            message.is_err(),
            "unexpected ACP request before its prerequisite: {message:?}"
        );
    }

    async fn finished(&mut self) -> String {
        loop {
            if let RuntimeEvent::PromptFinished {
                request_id,
                stop_reason,
                ..
            } = self.event().await
            {
                assert_eq!(request_id, "original-prompt");
                return stop_reason;
            }
        }
    }

    async fn sdk_result(&mut self, message: Value) {
        self.send(json!({
            "jsonrpc": "2.0",
            "method": "_claude/sdkMessage",
            "params": {"sessionId": "plan-session", "message": message},
        }))
        .await;
    }

    async fn claude_result(&mut self) -> mj_core::acp::ClaudeTurnResult {
        loop {
            if let RuntimeEvent::ClaudeTurnResult(result) = self.event().await {
                return result;
            }
        }
    }

    async fn no_finish(&mut self) {
        let deadline = tokio::time::Instant::now() + Duration::from_millis(100);
        while let Ok(Some(event)) = tokio::time::timeout_at(deadline, self.events.recv()).await {
            assert!(
                !matches!(event, RuntimeEvent::PromptFinished { .. }),
                "the prompt must keep running: {event:?}"
            );
        }
    }

    async fn close(&mut self) {
        self.commands
            .send(CommandRequest::Close {
                request_id: "close".into(),
            })
            .await
            .unwrap();
        let mut close = self.message().await;
        if close["method"] == "session/cancel" {
            close = self.message().await;
        }
        assert_eq!(close["method"], "session/close");
        self.result(&close, json!({})).await;
        assert!(
            tokio::time::timeout(Duration::from_secs(5), &mut self.driver)
                .await
                .unwrap()
                .unwrap()
                .unwrap()
                .is_none()
        );
    }
}

#[tokio::test]
async fn approved_plan_waits_for_turn_and_mode_ack_then_continues_once_in_same_session() {
    let mut probe = PlanProbe::new(ExecutionPolicy::Unconstrained).await;
    let plan = "Implement the parser and its behavior tests.\n".repeat(2048);
    assert!(plan.len() > 65536);
    let (prompt, id, answer) = probe
        .approve(
            &plan,
            &[
                "exit-plan-clear-auto",
                "exit-plan-default",
                "exit-plan-auto",
                "reject",
            ],
        )
        .await;
    assert_eq!(answer["result"]["outcome"]["outcome"], "cancelled");
    assert!(
        probe.answer(&id).await.is_err(),
        "a duplicate answer must not schedule another continuation"
    );
    probe.no_message().await;
    probe
        .result(&prompt, json!({"stopReason": "end_turn"}))
        .await;
    let mode = probe.message().await;
    assert_eq!(mode["method"], "session/set_mode");
    assert_eq!(mode["params"]["modeId"], "bypassPermissions");
    probe.no_message().await;
    while let Ok(event) = probe.events.try_recv() {
        assert!(
            !matches!(event, RuntimeEvent::PromptFinished { .. }),
            "the relay command must stay active through the transition"
        );
    }
    probe.result(&mode, json!({})).await;
    let continuation = probe.message().await;
    assert_eq!(continuation["method"], "session/prompt");
    assert_eq!(continuation["params"]["sessionId"], "plan-session");
    let text = continuation["params"]["prompt"][0]["text"]
        .as_str()
        .unwrap();
    assert!(text.starts_with("The user approved"));
    assert!(text.ends_with(&plan));
    probe.answered(&continuation).await;
    assert_eq!(probe.finished().await, "EndTurn");
    probe.no_message().await;
    probe.close().await;
}

/// Claude answers a cancelled plan review with "Tool use aborted", so the
/// planning cycle can end with an ordinary result rather than an interruption
/// report. Neither that result nor a late relay of it may end the prompt the
/// approved plan continues; the implementation prompt's response ends it.
#[tokio::test]
async fn a_planning_result_never_ends_the_prompt_an_approved_plan_continues() {
    let result = json!({
        "type": "result", "subtype": "success", "is_error": false, "num_turns": 3,
        "stop_reason": "end_turn", "result": "done",
        "usage": {"input_tokens": 10, "output_tokens": 5},
        "origin": {"kind": "human"},
    });
    for relayed_late in [false, true] {
        let mut probe = PlanProbe::new(ExecutionPolicy::Unconstrained).await;
        let (prompt, _, _) = probe.approve("Plan", &["exit-plan-auto", "reject"]).await;
        probe.sdk_result(result.clone()).await;
        probe.claude_result().await;
        if !relayed_late {
            probe.sdk_result(result.clone()).await;
            probe.no_finish().await;
        }
        probe
            .result(&prompt, json!({"stopReason": "end_turn"}))
            .await;
        let mode = probe.message().await;
        assert_eq!(mode["method"], "session/set_mode");
        probe.result(&mode, json!({})).await;
        let continuation = probe.message().await;
        assert_eq!(continuation["method"], "session/prompt");
        if relayed_late {
            probe.sdk_result(result.clone()).await;
            probe.no_finish().await;
        }
        probe
            .send(json!({"jsonrpc": "2.0", "method": "session/update", "params": {
                "sessionId": "plan-session",
                "update": {"sessionUpdate": "agent_message_chunk", "content": {"type": "text", "text": "implemented"}},
            }}))
            .await;
        probe.sdk_result(result.clone()).await;
        probe.claude_result().await;
        probe.no_finish().await;
        probe
            .result(&continuation, json!({"stopReason":"end_turn"}))
            .await;
        assert_eq!(probe.finished().await, "EndTurn", "{relayed_late}");
        probe.no_message().await;
        probe.no_finish().await;
        probe.close().await;
    }
}

#[tokio::test]
async fn guardian_approval_uses_auto_without_a_followup_prompt() {
    let mut probe = PlanProbe::new(ExecutionPolicy::ConfiguredApprovals).await;
    let (prompt, _, answer) = probe
        .approve(
            "Plan",
            &[
                "exit-plan-default",
                "exit-plan-clear-auto",
                "exit-plan-auto",
                "reject",
            ],
        )
        .await;
    assert_eq!(answer["result"]["outcome"]["optionId"], "exit-plan-auto");
    probe
        .result(&prompt, json!({"stopReason": "end_turn"}))
        .await;
    assert_eq!(probe.finished().await, "EndTurn");
    probe.no_message().await;
    probe.close().await;
}

#[tokio::test]
async fn rejected_mode_change_never_submits_the_approved_plan() {
    let mut probe = PlanProbe::new(ExecutionPolicy::Unconstrained).await;
    let (prompt, _, _) = probe.approve("Plan", &["exit-plan-auto", "reject"]).await;
    probe
        .result(&prompt, json!({"stopReason": "cancelled"}))
        .await;
    let mode = probe.message().await;
    probe.send(json!({"jsonrpc":"2.0", "id": mode["id"], "error": {"code": -32603, "message": "mode unavailable"}})).await;
    let mut warned = false;
    loop {
        match probe.event().await {
            RuntimeEvent::Warning { message }
                if message.contains("could not restore the policy mode") =>
            {
                warned = true
            }
            RuntimeEvent::PromptFinished { stop_reason, .. } => {
                assert_eq!(stop_reason, "error");
                break;
            }
            _ => {}
        }
    }
    assert!(warned);
    probe.no_message().await;
    probe.close().await;
}

#[tokio::test]
async fn cancelling_during_mode_restoration_discards_the_continuation() {
    let mut probe = PlanProbe::new(ExecutionPolicy::Unconstrained).await;
    let (prompt, _, _) = probe.approve("Plan", &["exit-plan-auto", "reject"]).await;
    probe
        .result(&prompt, json!({"stopReason": "end_turn"}))
        .await;
    let mode = probe.message().await;
    probe
        .commands
        .send(CommandRequest::Cancel {
            request_id: "cancel".into(),
            steering_prompt: None,
        })
        .await
        .unwrap();
    assert_eq!(probe.message().await["method"], "session/cancel");
    assert_eq!(probe.finished().await, "Cancelled");
    let cancelled_request = probe.message().await;
    assert_eq!(cancelled_request["method"], "$/cancel_request");
    assert_eq!(cancelled_request["params"]["requestId"], mode["id"]);
    probe.result(&mode, json!({})).await;
    probe.no_message().await;
    probe.close().await;
}

#[tokio::test]
async fn closing_during_mode_restoration_discards_the_continuation() {
    let mut probe = PlanProbe::new(ExecutionPolicy::Unconstrained).await;
    let (prompt, _, _) = probe.approve("Plan", &["exit-plan-auto", "reject"]).await;
    probe
        .result(&prompt, json!({"stopReason": "end_turn"}))
        .await;
    assert_eq!(probe.message().await["method"], "session/set_mode");
    probe.close().await;
}

#[tokio::test]
async fn failed_planning_turn_does_not_restore_mode_or_continue() {
    let mut probe = PlanProbe::new(ExecutionPolicy::Unconstrained).await;
    let (prompt, _, _) = probe.approve("Plan", &["exit-plan-auto", "reject"]).await;
    probe.send(json!({"jsonrpc":"2.0", "id": prompt["id"], "error": {"code": -32603, "message": "planning failed"}})).await;
    assert_eq!(probe.finished().await, "error");
    probe.no_message().await;
    probe.close().await;
}

#[tokio::test]
async fn cancelling_while_waiting_for_the_planning_turn_prevents_mode_restoration() {
    let mut probe = PlanProbe::new(ExecutionPolicy::Unconstrained).await;
    let (prompt, _, _) = probe.approve("Plan", &["exit-plan-auto", "reject"]).await;
    probe
        .commands
        .send(CommandRequest::Cancel {
            request_id: "cancel".into(),
            steering_prompt: None,
        })
        .await
        .unwrap();
    assert_eq!(probe.message().await["method"], "session/cancel");
    probe
        .result(&prompt, json!({"stopReason": "cancelled"}))
        .await;
    assert_eq!(probe.finished().await, "Cancelled");
    probe.no_message().await;
    probe.close().await;
}

#[tokio::test]
async fn plan_transition_timeout_requests_a_restart_without_replaying_implementation() {
    for awaiting_mode in [false, true] {
        let mut probe = PlanProbe::new(ExecutionPolicy::Unconstrained).await;
        let (prompt, _, _) = probe.approve("Plan", &["exit-plan-auto", "reject"]).await;
        if awaiting_mode {
            probe
                .result(&prompt, json!({"stopReason": "end_turn"}))
                .await;
            assert_eq!(probe.message().await["method"], "session/set_mode");
        }
        loop {
            if let RuntimeEvent::Warning { message } = probe.event().await
                && message.contains("waiting for Claude")
            {
                break;
            }
        }
        tokio::time::pause();
        tokio::time::advance(CANCEL_ACK_TIMEOUT + Duration::from_secs(1)).await;
        let mut warned = false;
        loop {
            match probe.event().await {
                RuntimeEvent::Warning { message }
                    if message.contains("Plan implementation timed out") =>
                {
                    warned = true
                }
                RuntimeEvent::CommandInterrupted { request_id, .. } => {
                    assert_eq!(request_id, "original-prompt");
                    break;
                }
                RuntimeEvent::PromptFinished { .. } => panic!("timeout must interrupt the command"),
                _ => {}
            }
        }
        assert!(warned);
        assert_eq!(
            (&mut probe.driver).await.unwrap().unwrap(),
            Some(super::SessionRestart::Resume("plan-session".into()))
        );
        tokio::time::resume();
        while let Some(line) = probe.input.next_line().await.unwrap() {
            let message: Value = serde_json::from_str(&line).unwrap();
            assert_ne!(message["method"], "session/prompt");
        }
    }
}

#[tokio::test]
async fn dropping_bridge_connection_discards_a_pending_implementation() {
    let mut probe = PlanProbe::new(ExecutionPolicy::Unconstrained).await;
    let (prompt, _, _) = probe.approve("Plan", &["exit-plan-auto", "reject"]).await;
    probe
        .result(&prompt, json!({"stopReason": "end_turn"}))
        .await;
    assert_eq!(probe.message().await["method"], "session/set_mode");
    // run_bridge drops the driver when its child exits; exercise that same
    // teardown while the mode acknowledgement is still outstanding.
    probe.driver.abort();
    tokio::time::timeout(Duration::from_secs(5), &mut probe.driver)
        .await
        .expect("transport loss must stop the connection")
        .expect_err("the driver must be cancelled");
    while let Some(line) = probe.input.next_line().await.unwrap() {
        let message: Value = serde_json::from_str(&line).unwrap();
        assert_ne!(message["method"], "session/prompt");
    }
}

#[tokio::test]
async fn guardian_without_auto_uses_a_permitted_manual_mode() {
    let mut probe = PlanProbe::new(ExecutionPolicy::ConfiguredApprovals).await;
    let params = permission(
        "Plan",
        &["exit-plan-default", "exit-plan-clear-auto", "reject"],
    );
    probe
        .send(json!({
            "jsonrpc": "2.0", "id": "exit-plan-default", "method": "session/request_permission",
            "params": params
        }))
        .await;
    let request = loop {
        if let RuntimeEvent::ElicitationRequested { request } = probe.event().await {
            break request;
        }
    };
    let ElicitationFieldKind::SingleSelect { options, .. } = &request.fields[0].kind else {
        panic!("the permission approval is a select")
    };
    let selected = options[0].value.clone();
    let (resolved, response) = oneshot::channel();
    probe
        .commands
        .send(CommandRequest::ResolveElicitation {
            elicitation_id: request.id,
            response: ElicitationResponse::Accept {
                content: BTreeMap::from([(
                    "choice".into(),
                    ElicitationValue::String(selected.clone()),
                )]),
            },
            resolved,
        })
        .await
        .unwrap();
    assert_eq!(response.await.unwrap(), Ok(()));
    let answer = probe.message().await;
    assert_eq!(answer["result"]["outcome"]["optionId"], selected);
    probe.close().await;
}

#[tokio::test]
async fn offered_bypass_is_selected_without_cancelling_the_plan_turn() {
    let mut probe = PlanProbe::new(ExecutionPolicy::Unconstrained).await;
    let (prompt, _, answer) = probe
        .approve(
            "Plan",
            &[
                "exit-plan-clear-bypass",
                "exit-plan-default",
                "exit-plan-bypass",
                "exit-plan-auto",
                "reject",
            ],
        )
        .await;
    assert_eq!(answer["result"]["outcome"]["optionId"], "exit-plan-bypass");
    probe
        .result(&prompt, json!({"stopReason": "end_turn"}))
        .await;
    probe.finished().await;
    probe.no_message().await;
    probe.close().await;
}

#[tokio::test]
async fn config_mode_restoration_checks_the_mode_returned_by_claude() {
    for returned_mode in ["bypassPermissions", "auto"] {
        let mut probe = PlanProbe::with_config(ExecutionPolicy::Unconstrained, true).await;
        let (prompt, _, _) = probe
            .approve("The approved plan", &["exit-plan-auto", "reject"])
            .await;
        probe
            .result(&prompt, json!({"stopReason": "end_turn"}))
            .await;
        let mode = probe.message().await;
        assert_eq!(mode["method"], "session/set_config_option");
        assert_eq!(mode["params"]["value"], "bypassPermissions");
        probe.no_message().await;
        probe
            .result(&mode, json!({"configOptions": mode_config(returned_mode)}))
            .await;
        if returned_mode == "bypassPermissions" {
            let continuation = probe.message().await;
            assert_eq!(continuation["method"], "session/prompt");
            probe.answered(&continuation).await;
            assert_eq!(probe.finished().await, "EndTurn");
        } else {
            assert_eq!(probe.finished().await, "error");
        }
        probe.no_message().await;
        probe.close().await;
    }
}

// Hard-won: b81228f: ZCode close retries left the session permanently stuck in closing when session/close was unsupported.
#[tokio::test]
async fn close_is_applied_when_the_harness_lacks_session_close() {
    for (code, applied) in [(-32601, true), (-32603, false)] {
        let mut probe = PlanProbe::new(ExecutionPolicy::ConfiguredApprovals).await;
        probe
            .commands
            .send(CommandRequest::Close {
                request_id: "close".into(),
            })
            .await
            .unwrap();
        let mut close = probe.message().await;
        if close["method"] == "session/cancel" {
            close = probe.message().await;
        }
        assert_eq!(close["method"], "session/close");
        probe
            .send(json!({
                "jsonrpc": "2.0", "id": close["id"],
                "error": {"code": code, "message": "Method not found"}
            }))
            .await;

        let mut warned = false;
        let mut outcome = None;
        while outcome.is_none() {
            match probe.event().await {
                RuntimeEvent::Warning { message } if message.contains("session/close") => {
                    warned = true;
                }
                event @ (RuntimeEvent::CloseApplied { .. }
                | RuntimeEvent::CommandRejected { .. }) => outcome = Some(event),
                _ => {}
            }
        }
        match outcome.unwrap() {
            RuntimeEvent::CloseApplied { request_id } => {
                assert!(applied, "error {code} must not report the close as applied");
                assert_eq!(request_id, "close");
                assert!(warned, "an unimplemented session/close must be reported");
            }
            RuntimeEvent::CommandRejected { request_id, .. } => {
                assert!(!applied, "method not found must apply the close");
                assert_eq!(request_id, "close");
            }
            event => panic!("unexpected close outcome: {event:?}"),
        }
        assert!(
            tokio::time::timeout(Duration::from_secs(5), &mut probe.driver)
                .await
                .unwrap()
                .unwrap()
                .unwrap()
                .is_none()
        );
    }
}

#[tokio::test]
async fn unconstrained_tool_permissions_are_auto_approved_for_every_harness() {
    let once = json!({"optionId": "one-time-id", "name": "Approve", "kind": "allow_once"});
    let always = json!({"optionId": "persistent-id", "name": "Approve", "kind": "allow_always"});
    let reject = json!({"optionId": "reject", "name": "No", "kind": "reject_once"});
    for harness in HarnessKind::ALL {
        let mut probe =
            PlanProbe::with_harness(ExecutionPolicy::Unconstrained, false, harness).await;
        probe.operator_away.set(mj_core::state::OperatorPresence {
            away: true,
            revision: 1,
        });
        for (options, expected) in [
            (
                vec![always.clone(), reject.clone(), once.clone()],
                "one-time-id",
            ),
            (vec![once.clone(), always.clone()], "one-time-id"),
            (vec![reject.clone(), always.clone()], "persistent-id"),
        ] {
            // Claude's live requests both included wildcard deletion in /tmp/snip.
            // Display names deliberately agree: approval must use kind and ID.
            probe
                .send(json!({
                    "jsonrpc": "2.0", "id": "delete-ask", "method": "session/request_permission",
                    "params": {
                        "sessionId": "plan-session",
                        "toolCall": {
                            "toolCallId": "delete-tool", "kind": "execute",
                            "title": "cd /tmp/snip && rm -f *",
                            "rawInput": {"command": "cd /tmp/snip && rm -f *"}
                        },
                        "options": options
                    }
                }))
                .await;
            let answer = probe.message().await;
            assert_eq!(answer["id"], "delete-ask");
            assert_eq!(answer["result"]["outcome"]["outcome"], "selected");
            assert_eq!(answer["result"]["outcome"]["optionId"], expected);
        }
        // Published form events below reveal any accidental pending approval;
        // answering an invented ID would only prove that ID is absent.
        probe.close().await;
        while let Ok(event) = probe.events.try_recv() {
            assert!(
                !matches!(
                    event,
                    RuntimeEvent::ElicitationRequested { .. } | RuntimeEvent::Warning { .. }
                ),
                "unexpected permission event: {event:?}"
            );
        }
    }
}

#[tokio::test]
async fn unconstrained_permission_without_allow_reports_error_without_waiting() {
    for options in [
        json!([]),
        json!([{"optionId": "reject", "name": "No", "kind": "reject_once"}]),
    ] {
        let mut probe = PlanProbe::new(ExecutionPolicy::Unconstrained).await;
        probe.send(json!({
            "jsonrpc": "2.0", "id": "no-allow", "method": "session/request_permission",
            "params": {
                "sessionId": "plan-session",
                "toolCall": {"toolCallId": "no-allow-tool", "kind": "execute", "title": "Run command"},
                "options": options
            }
        })).await;
        let answer = probe.message().await;
        assert_eq!(answer["id"], "no-allow");
        assert_eq!(answer["error"]["code"], -32602);
        assert!(
            answer["error"]["data"]
                .as_str()
                .unwrap()
                .contains("without offering an allow response")
        );
        probe.close().await;
        let mut warned = false;
        while let Ok(event) = probe.events.try_recv() {
            match event {
                RuntimeEvent::Warning { message } => {
                    assert!(
                        message.contains("Claude Code")
                            && message.contains("plan-session")
                            && message.contains("no-allow-tool"),
                        "{message}"
                    );
                    warned = true;
                }
                RuntimeEvent::ElicitationRequested { .. } => {
                    panic!("an unanswerable request must not leave a form")
                }
                _ => {}
            }
        }
        assert!(warned, "the malformed request must be reported");
    }
}

#[tokio::test]
async fn unconstrained_native_child_tool_permissions_are_auto_approved() {
    let mut probe = PlanProbe::new(ExecutionPolicy::Unconstrained).await;
    probe.operator_away.set(mj_core::state::OperatorPresence {
        away: true,
        revision: 1,
    });
    probe
        .send(json!({
            "jsonrpc": "2.0", "method": "session/update",
            "params": {"sessionId": "plan-session", "update": {
                "sessionUpdate": "subagent_spawned", "subagentSessionId": "child",
                "name": "worker", "task": "inspect", "capabilities": {}
            }}
        }))
        .await;
    loop {
        if let RuntimeEvent::NativeAgent { .. } = probe.event().await {
            break;
        }
    }
    probe
        .send(json!({
            "jsonrpc": "2.0", "id": "child-ask", "method": "session/request_permission",
            "params": {
                "sessionId": "child",
                "toolCall": {"toolCallId": "child-tool", "kind": "execute", "title": "Run command"},
                "options": [{"optionId": "allow-once", "name": "Yes", "kind": "allow_once"}]
            }
        }))
        .await;
    let answer = probe.message().await;
    assert_eq!(answer["id"], "child-ask");
    assert_eq!(answer["result"]["outcome"]["optionId"], "allow-once");
    probe.close().await;
    while let Ok(event) = probe.events.try_recv() {
        assert!(
            !matches!(
                event,
                RuntimeEvent::ElicitationRequested { .. } | RuntimeEvent::Warning { .. }
            ),
            "unexpected child permission event: {event:?}"
        );
    }
}

#[tokio::test]
async fn pinned_plan_permissions_wait_for_consent_and_select_exact_bridge_options() {
    for (harness, policy, approve) in [
        (
            HarnessKind::Claude,
            ExecutionPolicy::ConfiguredApprovals,
            "exit-plan-auto",
        ),
        (
            HarnessKind::Claude,
            ExecutionPolicy::Unconstrained,
            "exit-plan-bypass",
        ),
        (
            HarnessKind::Codex,
            ExecutionPolicy::Unconstrained,
            "implement_plan",
        ),
    ] {
        let (mut params, reject) = bridge_plan_request(harness).unwrap();
        // Only rawInput.plan can supply the proposal, even with decoy plan text.
        params["toolCall"]["rawInput"]["nested"] = json!({"planContent": "A different plan"});
        params["_meta"]["plan"] = json!("Another plan");
        let mut probe = PlanProbe::with_harness(policy, false, harness).await;
        for (action, expected) in [
            ("implement", approve),
            ("revise", reject),
            ("keep_planning", reject),
            ("exit", reject),
        ] {
            probe
                .send(json!({
                    "jsonrpc": "2.0", "id": action, "method": "session/request_permission",
                    "params": params
                }))
                .await;
            let request = loop {
                match probe.event().await {
                    RuntimeEvent::ElicitationRequested { request } => break request,
                    RuntimeEvent::Warning { message } => panic!("{harness:?}: {message}"),
                    _ => {}
                }
            };
            assert_eq!(
                plan_review_proposal(&request),
                params
                    .pointer("/toolCall/rawInput/plan")
                    .and_then(Value::as_str)
            );
            probe.no_message().await;
            probe
                .answer_with(&request.id, plan_action(action))
                .await
                .unwrap();
            let answer = probe.message().await;
            assert_eq!(answer["id"], action);
            assert_eq!(answer["result"]["outcome"]["optionId"], expected);
            let permission_decision = loop {
                if let RuntimeEvent::ElicitationResolved {
                    elicitation_id,
                    permission_decision,
                    ..
                } = probe.event().await
                    && elicitation_id == request.id
                {
                    break permission_decision;
                }
            };
            use mj_core::guardian::ManualPermissionDecision::{Allowed, Rejected};
            assert_eq!(
                permission_decision,
                Some(if action == "implement" {
                    Allowed
                } else {
                    Rejected
                })
            );
        }
        probe.close().await;
    }
}

#[tokio::test]
async fn unconstrained_user_questions_still_wait_for_an_answer() {
    let mut probe = PlanProbe::new(ExecutionPolicy::Unconstrained).await;
    probe
        .send(json!({
            "jsonrpc": "2.0", "id": "question", "method": "elicitation/create",
            "params": {
                "sessionId": "plan-session", "mode": "form", "message": "Which file?",
                "requestedSchema": {"type": "object", "required": ["file"], "properties": {
                    "file": {"type": "string", "title": "File", "enum": ["a.c", "b.c"]}
                }}
            }
        }))
        .await;
    let request = loop {
        if let RuntimeEvent::ElicitationRequested { request } = probe.event().await {
            break request;
        }
    };
    assert_eq!(request.message, "Which file?");
    probe.no_message().await;
    probe
        .answer_with(
            &request.id,
            ElicitationResponse::Accept {
                content: BTreeMap::from([("file".into(), ElicitationValue::String("b.c".into()))]),
            },
        )
        .await
        .unwrap();
    let answer = probe.message().await;
    assert_eq!(answer["id"], "question");
    assert_eq!(answer["result"]["action"], "accept");
    assert_eq!(answer["result"]["content"]["file"], "b.c");
    probe.close().await;
}

/// A tool permission request that is not a plan review must reach the user as
/// a form instead of being cancelled, which the adapter reports to the agent
/// as "Tool use aborted".
// Hard-won: c607200: Guardian Claude tool asks were cancelled because no execution mode was selected.
#[tokio::test]
async fn a_non_plan_permission_request_is_answered_by_the_user() {
    let mut probe = PlanProbe::new(ExecutionPolicy::ConfiguredApprovals).await;
    probe
        .send(json!({
            "jsonrpc": "2.0", "id": "permission-2", "method": "session/request_permission",
            "params": {
                "sessionId": "plan-session",
                "toolCall": {
                    "toolCallId": "fetch-1", "kind": "fetch",
                    "title": "Fetch https://example.com/docs",
                    "rawInput": {"payload": [{
                        "title": "exit plan mode", "name": "implement this plan",
                        "planFilePath": "/workspace/plan.md", "optionId": "implement_plan"
                    }]}
                },
                "options": [
                    {"optionId": "allow_once", "name": "Allow once", "kind": "allow_once"},
                    {"optionId": "allow_always", "name": "Always allow", "kind": "allow_always"},
                    {"optionId": "reject_once", "name": "Reject", "kind": "reject_once"}
                ]
            }
        }))
        .await;
    let request = loop {
        if let RuntimeEvent::ElicitationRequested { request } = probe.event().await {
            break request;
        }
    };
    assert!(
        request.id.starts_with("tool-permission-"),
        "a generic permission form, not a plan review: {}",
        request.id
    );
    assert_eq!(
        request.message,
        "Claude Code requests permission:\nFetch https://example.com/docs"
    );
    let field = &request.fields[0];
    assert_eq!(field.id, "choice");
    let ElicitationFieldKind::SingleSelect { options, .. } = &field.kind else {
        panic!("a permission form offers the harness options as a select")
    };
    assert_eq!(
        options
            .iter()
            .map(|option| option.value.as_str())
            .collect::<Vec<_>>(),
        ["allow_once", "allow_always", "reject_once"]
    );

    let (resolved, response) = oneshot::channel();
    probe
        .commands
        .send(CommandRequest::ResolveElicitation {
            elicitation_id: request.id,
            response: ElicitationResponse::Accept {
                content: BTreeMap::from([(
                    "choice".into(),
                    ElicitationValue::String("allow_once".into()),
                )]),
            },
            resolved,
        })
        .await
        .unwrap();
    assert_eq!(response.await.unwrap(), Ok(()));
    let answer = probe.message().await;
    assert_eq!(answer["id"], "permission-2");
    assert_eq!(answer["result"]["outcome"]["outcome"], "selected");
    assert_eq!(answer["result"]["outcome"]["optionId"], "allow_once");
    probe.close().await;
}

// Hard-won: ebb2e9611: a late old bridge resolution cancelled a reused permission ID.
#[tokio::test]
async fn permission_ids_survive_bridge_restart_without_consuming_the_new_question() {
    use mj_core::relay::{RelayCommand, RelayObservation};
    let root = tempfile::tempdir().unwrap();
    let mut relay =
        crate::relay::DurableRelay::open(root.path(), "permission-restart", "test").unwrap();
    relay
        .append_relay_event(
            Some("original-permission-turn"),
            RelayObservation::CommandQueued {
                command_id: "original-permission-turn".into(),
                command: RelayCommand::Prompt {
                    prompt: vec![ContentBlock::from("run tests")],
                },
                created_at_ms: 1,
                insert_at_front: false,
            },
        )
        .unwrap();
    relay
        .record_observation(RelayObservation::CommandStarted {
            command_id: "original-permission-turn".into(),
            started_at_ms: 2,
        })
        .unwrap();
    relay.claim_pending_commands(true).unwrap();
    let ask = async |probe: &mut PlanProbe| {
        probe
            .send(json!({
                "jsonrpc":"2.0", "id":"permission-ask", "method":"session/request_permission",
                "params": {"sessionId":"plan-session", "toolCall": {
                    "toolCallId":"execute-test", "kind":"execute", "title":"cargo test"
                }, "options":[{"optionId":"allow", "name":"Allow", "kind":"allow_once"},
                    {"optionId":"reject", "name":"Reject", "kind":"reject_once"}]}
            }))
            .await;
        loop {
            if let RuntimeEvent::ElicitationRequested { request } = probe.event().await {
                break request;
            }
        }
    };
    let mut first = PlanProbe::new(ExecutionPolicy::ConfiguredApprovals).await;
    let old = ask(&mut first).await;
    relay
        .record_observation(RelayObservation::ElicitationRequested {
            request: old.clone(),
        })
        .unwrap();
    first.driver.abort();
    assert!((&mut first.driver).await.unwrap_err().is_cancelled());
    drop(first);
    relay
        .record_command_interrupted(
            "original-permission-turn",
            mj_core::event_outcome::OutcomeReason::WorkerRestarted,
            "bridge died",
        )
        .unwrap();
    relay
        .record_observation(RelayObservation::SessionRestarted)
        .unwrap();
    relay
        .record_observation(RelayObservation::SessionConfigured {
            config_options: vec![],
        })
        .unwrap();
    let continued = relay.claim_pending_commands(true).unwrap()[0]
        .command_id
        .clone();

    let mut second = PlanProbe::new(ExecutionPolicy::ConfiguredApprovals).await;
    let new = ask(&mut second).await;
    assert_ne!(
        old.id, new.id,
        "each bridge's first permission is a different journal identity"
    );
    relay
        .record_observation(RelayObservation::ElicitationRequested {
            request: new.clone(),
        })
        .unwrap();
    relay
        .record_observation(RelayObservation::ElicitationResolved {
            elicitation_id: old.id.clone(),
            action: "cancel".into(),
            reply: None,
            answers: None,
            permission_decision: None,
        })
        .unwrap();
    assert_eq!(relay.operational_state().cancelling_prompt_id, None);
    assert!(
        second
            .answer_with(&old.id, ElicitationResponse::Cancel)
            .await
            .is_err()
    );
    // The old response did not consume the new durable question either.
    relay
        .record_observation(RelayObservation::ElicitationResolved {
            elicitation_id: new.id.clone(),
            action: "cancel".into(),
            reply: None,
            answers: None,
            permission_decision: None,
        })
        .unwrap();
    assert_eq!(
        relay.operational_state().cancelling_prompt_id.as_deref(),
        Some(continued.as_str())
    );
    second
        .answer_with(&new.id, ElicitationResponse::Decline)
        .await
        .unwrap();
    assert_eq!(second.message().await["id"], "permission-ask");
    second.close().await;
}

/// ACP keeps `cancelled` for a cancelled turn. Skip rejects the tool call
/// alone: it selects the first one-time rejection, here codex-acp's "No,
/// continue without running it", and the turn keeps running. A request with
/// no one-time rejection offers no Skip. Cancel stops the turn, so the agent
/// receives `session/cancel` before its request is answered `cancelled`.
// Hard-won: #1313: Skip and Cancel on a permission form both told the agent its turn was cancelled.
// Hard-won: 00050db89: user permission Cancel and bridge withdrawal need distinct durable actions.
#[tokio::test]
async fn skip_rejects_only_the_tool_call_and_cancel_cancels_the_turn() {
    let mut probe = PlanProbe::with_harness(
        ExecutionPolicy::ConfiguredApprovals,
        false,
        HarnessKind::Codex,
    )
    .await;
    probe
        .commands
        .send(CommandRequest::Prompt {
            request_id: "original-prompt".into(),
            prompt: vec![ContentBlock::Text(TextContent::new("Run the tests"))],
        })
        .await
        .unwrap();
    let prompt = probe.message().await;
    assert_eq!(prompt["method"], "session/prompt");
    // The options codex-acp 1.13.7 builds for a command approval that offers
    // both of Codex's refusals, sorted allow first.
    let codex_options = json!([
        {"optionId": "approved", "name": "Yes, proceed", "kind": "allow_once"},
        {"optionId": "approved-for-session", "name": "Yes, and don't ask again for this command in this session", "kind": "allow_always"},
        {"optionId": "decline", "name": "No, continue without running it", "kind": "reject_once"},
        {"optionId": "abort", "name": "No, and tell Codex what to do differently", "kind": "reject_once"}
    ]);
    let network_options = json!([
        {"optionId": "network_policy_amendment:0", "name": "Yes, and allow this host in the future", "kind": "allow_always"},
        {"optionId": "network_policy_amendment:1", "name": "No, and block this host in the future", "kind": "reject_always"}
    ]);
    let ask = async |probe: &mut PlanProbe, id: &str, options: &Value| {
        probe
            .send(json!({
                "jsonrpc": "2.0", "id": id, "method": "session/request_permission",
                "params": {
                    "sessionId": "plan-session",
                    "toolCall": {"toolCallId": id, "kind": "execute", "title": "cargo test"},
                    "options": options
                }
            }))
            .await;
        loop {
            if let RuntimeEvent::ElicitationRequested { request } = probe.event().await {
                break request;
            }
        }
    };

    let form = ask(&mut probe, "skip-ask", &codex_options).await;
    assert_eq!(
        form.tool_permission,
        Some(ToolPermissionForm {
            skip: true,
            tool_call_id: Some("skip-ask".into())
        })
    );
    probe
        .answer_with(&form.id, ElicitationResponse::Decline)
        .await
        .unwrap();
    let answer = probe.message().await;
    assert_eq!(answer["id"], "skip-ask");
    assert_eq!(
        answer["result"]["outcome"],
        json!({"outcome": "selected", "optionId": "decline"})
    );
    probe.no_finish().await;

    let form = ask(&mut probe, "network-ask", &network_options).await;
    assert_eq!(
        form.tool_permission,
        Some(ToolPermissionForm {
            skip: false,
            tool_call_id: Some("network-ask".into())
        })
    );
    assert!(
        probe
            .answer_with(&form.id, ElicitationResponse::Decline)
            .await
            .is_err(),
        "Skip must never select reject_always, which persists a rule"
    );
    probe.no_message().await;
    probe
        .answer_with(
            &form.id,
            ElicitationResponse::Accept {
                content: BTreeMap::from([(
                    "choice".into(),
                    ElicitationValue::String("network_policy_amendment:1".into()),
                )]),
            },
        )
        .await
        .unwrap();
    let answer = probe.message().await;
    assert_eq!(answer["id"], "network-ask");
    assert_eq!(answer["result"]["outcome"]["outcome"], "selected");

    // A harness withdrawal is not a user stop and must not poison restart recovery.
    let withdrawn = ask(&mut probe, "withdraw-ask", &codex_options).await;
    probe.send(json!({"jsonrpc":"2.0", "method":"$/cancel_request", "params":{"requestId":"withdraw-ask"}})).await;
    let answer = probe.message().await;
    assert_eq!(answer["id"], "withdraw-ask");
    assert_eq!(answer["result"]["outcome"], json!({"outcome":"cancelled"}));
    loop {
        if let RuntimeEvent::ElicitationResolved {
            elicitation_id,
            action,
            ..
        } = probe.event().await
            && elicitation_id == withdrawn.id
        {
            assert_eq!(action, "closed");
            break;
        }
    }
    probe.no_finish().await;

    let form = ask(&mut probe, "cancel-ask", &codex_options).await;
    probe
        .answer_with(&form.id, ElicitationResponse::Cancel)
        .await
        .unwrap();
    let cancel = probe.message().await;
    assert_eq!(cancel["method"], "session/cancel");
    let answer = probe.message().await;
    assert_eq!(answer["id"], "cancel-ask");
    assert_eq!(answer["result"]["outcome"], json!({"outcome": "cancelled"}));
    loop {
        if let RuntimeEvent::ElicitationResolved {
            elicitation_id,
            action,
            reply,
            ..
        } = probe.event().await
            && elicitation_id == form.id
        {
            assert_eq!(action, "cancel");
            assert!(reply.is_none());
            break;
        }
    }
    probe
        .result(&prompt, json!({"stopReason": "cancelled"}))
        .await;
    assert_eq!(probe.finished().await, "Cancelled");
    probe.close().await;
}

/// Derive the planless and YOLO variants of the pinned AIR snapshot.
fn bridge_exit_plan_request(policy: ExecutionPolicy, plan: bool) -> Value {
    let (mut request, _) = bridge_plan_request(HarnessKind::Claude).unwrap();
    let options = request["options"].as_array_mut().unwrap();
    if !plan {
        request["toolCall"]["rawInput"] = json!({"nested": {"plan": "A decoy plan"}});
        request["options"].as_array_mut().unwrap().remove(1);
    } else if policy.is_unconstrained() {
        options[1] = json!({
            "optionId": "exit-plan-clear-bypass",
            "name": "Yes, clear context and bypass permissions", "kind": "allow_always"
        });
    }
    request
}

fn offered(request: &Value, policy: ExecutionPolicy) -> Vec<(String, String)> {
    let request: RequestPermissionRequest = serde_json::from_value(request.clone()).unwrap();
    permission_choices(
        &request,
        PlanPermission::recognize(&request, HarnessKind::Claude),
        HarnessKind::Claude.execution_enforcement(policy),
        false,
    )
    .choices
    .into_iter()
    .map(|choice| (choice.option_id.to_string(), choice.title))
    .collect()
}

fn pairs(expected: &[(&str, &str)]) -> Vec<(String, String)> {
    expected
        .iter()
        .map(|(id, title)| ((*id).to_owned(), (*title).to_owned()))
        .collect()
}

// Hard-won: 42d0e02: Guardian plan approval exposed an option that switched Claude to bypassPermissions.
#[test]
fn claude_plan_approval_offers_yes_under_the_session_policy_and_no_bypass_in_guardian() {
    let guardian = ExecutionPolicy::ConfiguredApprovals;
    let yolo = ExecutionPolicy::Unconstrained;
    // The policy owns the mode, so approving a plan offers only the policy's
    // own option, with and without clearing the context.
    assert_eq!(
        offered(&bridge_exit_plan_request(guardian, false), guardian),
        pairs(&[("exit-plan-auto", "Yes"), ("reject", "No, keep planning")])
    );
    assert_eq!(
        offered(&bridge_exit_plan_request(guardian, true), guardian),
        pairs(&[
            ("exit-plan-auto", "Yes"),
            ("exit-plan-clear-auto", "Yes, clear context"),
            ("reject", "No, keep planning"),
        ])
    );
    assert_eq!(
        offered(&bridge_exit_plan_request(yolo, false), yolo),
        pairs(&[("exit-plan-bypass", "Yes"), ("reject", "No, keep planning")])
    );
    assert_eq!(
        offered(&bridge_exit_plan_request(yolo, true), yolo),
        pairs(&[
            ("exit-plan-bypass", "Yes"),
            ("exit-plan-clear-bypass", "Yes, clear context"),
            ("reject", "No, keep planning"),
        ])
    );
    // Only the policy's clear-context option is on offer: it still rules out
    // every other mode.
    let mut clear_only = bridge_exit_plan_request(guardian, true);
    clear_only["options"]
        .as_array_mut()
        .unwrap()
        .retain(|option| option["optionId"] != "exit-plan-auto");
    assert_eq!(
        offered(&clear_only, guardian),
        pairs(&[
            ("exit-plan-clear-auto", "Yes, clear context"),
            ("reject", "No, keep planning"),
        ])
    );
    // A Guardian session whose bridge led with bypass still gets no option
    // above its policy.
    assert_eq!(
        offered(&bridge_exit_plan_request(yolo, true), guardian),
        pairs(&[("exit-plan-auto", "Yes"), ("reject", "No, keep planning")])
    );
}

/// The published form and the accepted answers come from the same decision:
/// Yes selects the bridge option for the session's policy, and an answer
/// naming the hidden bypass option is refused without reaching Claude.
// Hard-won: 42d0e02: A crafted Guardian answer could select an unoffered bypass mode.
#[tokio::test]
async fn claude_plan_approval_form_selects_the_policy_mode_and_refuses_hidden_bypass() {
    for (policy, yes) in [
        (ExecutionPolicy::ConfiguredApprovals, "exit-plan-auto"),
        (ExecutionPolicy::Unconstrained, "exit-plan-bypass"),
    ] {
        let mut probe = PlanProbe::new(policy).await;
        probe
            .send(json!({
                "jsonrpc": "2.0", "id": "exit-plan", "method": "session/request_permission",
                "params": bridge_exit_plan_request(policy, false)
            }))
            .await;
        let request = loop {
            match probe.event().await {
                RuntimeEvent::ElicitationRequested { request } => break request,
                RuntimeEvent::Warning { message } => {
                    panic!("plan approval must not warn: {message}")
                }
                _ => {}
            }
        };
        assert!(request.tool_permission.is_some());
        let ElicitationFieldKind::SingleSelect { options, .. } = &request.fields[0].kind else {
            panic!("the approval is a select")
        };
        assert_eq!(options[0].value, yes);
        assert_eq!(options[0].title, "Yes");
        assert!(
            options
                .iter()
                .all(|option| !option.title.contains("bypass"))
        );
        let choose = |value: &str| ElicitationResponse::Accept {
            content: BTreeMap::from([("choice".into(), ElicitationValue::String(value.into()))]),
        };
        if !policy.is_unconstrained() {
            let (resolved, response) = oneshot::channel();
            probe
                .commands
                .send(CommandRequest::ResolveElicitation {
                    elicitation_id: request.id.clone(),
                    response: choose("exit-plan-bypass"),
                    resolved,
                })
                .await
                .unwrap();
            assert!(response.await.unwrap().is_err());
            probe.no_message().await;
        }
        let (resolved, response) = oneshot::channel();
        probe
            .commands
            .send(CommandRequest::ResolveElicitation {
                elicitation_id: request.id,
                response: choose(yes),
                resolved,
            })
            .await
            .unwrap();
        assert_eq!(response.await.unwrap(), Ok(()));
        let answer = probe.message().await;
        assert_eq!(answer["id"], "exit-plan");
        assert_eq!(answer["result"]["outcome"]["optionId"], yes);
        probe.close().await;
    }
}

#[tokio::test]
async fn claude_plan_without_auto_mode_uses_policy_filtered_permission_form() {
    let mut probe = PlanProbe::new(ExecutionPolicy::ConfiguredApprovals).await;
    let (mut params, _) = bridge_plan_request(HarnessKind::Claude).unwrap();
    params["toolCall"]["rawInput"]["plan"] = json!("Ship the feature");
    let available = params["options"].as_array().unwrap().clone();
    params["options"] = [
        json!({"optionId": "exit-plan-bypass", "name": "Yes, bypass permissions", "kind": "allow_always"}),
        json!({"optionId": "exit-plan-accept-edits", "name": "Yes, accept edits", "kind": "allow_once"}),
        json!({"optionId": "exit-plan-default", "name": "Yes, default mode", "kind": "allow_once"}),
        available.iter().find(|option| option["optionId"] == "reject").unwrap().clone(),
    ].into();
    probe
        .send(json!({
            "jsonrpc": "2.0", "id": "exit-plan-lower-mode", "method": "session/request_permission",
            "params": params
        }))
        .await;
    let request = loop {
        match probe.event().await {
            RuntimeEvent::ElicitationRequested { request } => break request,
            RuntimeEvent::Warning { message } => {
                panic!("plan permission must not warn: {message}")
            }
            _ => {}
        }
    };
    assert!(request.tool_permission.is_some());
    assert!(!request.id.starts_with("plan-review-"));
    let ElicitationFieldKind::SingleSelect { options, .. } = &request.fields[0].kind else {
        panic!("the permission approval is a select")
    };
    let option_ids = options
        .iter()
        .map(|option| option.value.as_str())
        .collect::<Vec<_>>();
    assert_eq!(
        option_ids,
        ["exit-plan-accept-edits", "exit-plan-default", "reject"]
    );

    let (resolved, response) = oneshot::channel();
    probe
        .commands
        .send(CommandRequest::ResolveElicitation {
            elicitation_id: request.id,
            response: ElicitationResponse::Accept {
                content: BTreeMap::from([(
                    "choice".into(),
                    ElicitationValue::String("exit-plan-accept-edits".into()),
                )]),
            },
            resolved,
        })
        .await
        .unwrap();
    assert_eq!(response.await.unwrap(), Ok(()));
    let answer = probe.message().await;
    assert_eq!(answer["id"], "exit-plan-lower-mode");
    assert_eq!(
        answer["result"]["outcome"]["optionId"],
        "exit-plan-accept-edits"
    );
    probe.close().await;
}

/// Exercise the actual ACP callbacks, including the harness-specific plan
/// envelopes, while keeping question ownership independent of harness kind.
/// A parent agent answers questions with a message but cannot grant
/// approvals, so tool permissions and plan reviews stay open for a person,
/// and so do secrets, which a message would keep in plain text.
#[tokio::test]
async fn managed_children_cancel_questions_and_keep_approvals_for_a_person() {
    for harness in HarnessKind::ALL {
        for policy in [
            ExecutionPolicy::ConfiguredApprovals,
            ExecutionPolicy::Unconstrained,
        ] {
            let mut probe = PlanProbe::with_ownership(policy, false, harness, true).await;
            probe.operator_away.set(mj_core::state::OperatorPresence {
                away: true,
                revision: 1,
            });
            let question = json!({
                "jsonrpc":"2.0", "id":"ask", "method":"elicitation/create", "params":{
                    "sessionId":"plan-session", "mode":"form", "message":"Which file?",
                    "requestedSchema":{"type":"object", "properties":{"file":{"type":"string", "title":"File"}}}
                }
            });
            let secret = json!({
                "jsonrpc":"2.0", "id":"secret", "method":"elicitation/create", "params":{
                    "sessionId":"plan-session", "mode":"form", "message":"Paste the token",
                    "requestedSchema":{"type":"object", "properties":{"token":{"type":"string", "title":"Secret token", "_meta":{"codex":{"isSecret":true}}}}}
                }
            });
            let tool_ask = json!({
                "jsonrpc":"2.0", "id":"permission", "method":"session/request_permission", "params":{
                    "sessionId":"plan-session", "toolCall":{"toolCallId":"tool", "kind":"execute", "title":"Run command"},
                    "options":[{"optionId":"allow", "name":"Allow once", "kind":"allow_once"}, {"optionId":"reject", "name":"Reject", "kind":"reject_once"}]
                }
            });
            let mut approvals = vec![secret];
            if let Some((params, _)) = bridge_plan_request(harness) {
                approvals.push(json!({"jsonrpc":"2.0", "id":"plan", "method":"session/request_permission", "params":params}));
            }
            if policy.is_unconstrained() {
                probe.send(tool_ask).await;
                let answer = probe.message().await;
                assert_eq!(
                    answer["result"]["outcome"]["optionId"], "allow",
                    "full-access children retain automatic tool approval"
                );
                probe.send(json!({
                    "jsonrpc":"2.0", "id":"no-allow", "method":"session/request_permission", "params":{
                        "sessionId":"plan-session", "toolCall":{"toolCallId":"no-allow", "kind":"execute", "title":"Run command"},
                        "options":[{"optionId":"reject", "name":"Reject", "kind":"reject_once"}]
                    }
                })).await;
                assert!(
                    probe.message().await["error"].is_object(),
                    "an unanswerable full-access request keeps its original error path"
                );
                loop {
                    match probe.event().await {
                        RuntimeEvent::Warning { message } => {
                            assert!(message.contains("without offering an allow response"));
                            break;
                        }
                        RuntimeEvent::ElicitationRequested { .. } => {
                            panic!("automatic approval must not publish a human form")
                        }
                        _ => {}
                    }
                }
            } else {
                approvals.push(tool_ask);
            }
            if harness == HarnessKind::Grok {
                approvals.push(json!({"jsonrpc":"2.0", "id":"grok-plan", "method":"x.ai/exit_plan_mode", "params":{"sessionId":"plan-session", "plan":"Proposed plan"}}));
            }
            {
                let ask = question;
                let id = ask["id"].clone();
                probe.send(ask.clone()).await;
                let request = loop {
                    match probe.event().await {
                        RuntimeEvent::ElicitationRequested { request } => break request,
                        RuntimeEvent::Warning { message } => panic!("{harness:?}: {message}"),
                        _ => {}
                    }
                };
                let answer = probe.message().await;
                assert_eq!(
                    answer["id"], id,
                    "{harness:?}: answer belongs to the original request"
                );
                assert_eq!(answer["result"]["action"], "cancel");
                loop {
                    if let RuntimeEvent::ElicitationResolved {
                        elicitation_id,
                        action,
                        reply,
                        ..
                    } = probe.event().await
                    {
                        assert_eq!(elicitation_id, request.id);
                        assert_eq!(action, "cancel");
                        assert!(reply.is_none(), "cancellation is not a parent answer");
                        break;
                    }
                }
                assert!(
                    probe
                        .answer_with(&request.id, ElicitationResponse::Cancel)
                        .await
                        .is_err(),
                    "the form must no longer be externally answerable"
                );
            }
            // With the person present, nothing answers an approval but them.
            probe.operator_away.set(mj_core::state::OperatorPresence {
                away: false,
                revision: 2,
            });
            for ask in approvals {
                let id = ask["id"].clone();
                probe.send(ask).await;
                let request = loop {
                    match probe.event().await {
                        RuntimeEvent::ElicitationRequested { request } => break request,
                        RuntimeEvent::Warning { message } => panic!("{harness:?}: {message}"),
                        _ => {}
                    }
                };
                assert!(
                    !request.goes_to_parent(),
                    "{harness:?}: {id} stays with a person"
                );
                probe
                    .answer_with(&request.id, ElicitationResponse::Cancel)
                    .await
                    .unwrap_or_else(|error| {
                        panic!("{harness:?}: a person must be able to answer {id}: {error:#}")
                    });
                assert_eq!(
                    probe.message().await["id"],
                    id,
                    "{harness:?}: the person's answer reaches the original request"
                );
            }
            probe.close().await;
        }
    }
}

impl PlanProbe {
    async fn away_refusal(&mut self, ask: Value, expected: Value) {
        let id = ask["id"].clone();
        self.send(ask).await;
        let question = loop {
            if let RuntimeEvent::ElicitationRequested { request } = self.event().await {
                break request;
            }
        };
        match self.event().await {
            RuntimeEvent::ElicitationResolved {
                elicitation_id,
                action,
                reply,
                ..
            } => {
                assert_eq!(elicitation_id, question.id);
                assert_eq!(action, mj_core::elicitation::OPERATOR_AWAY_ACTION);
                assert!(reply.is_none());
            }
            event => panic!("away refusal must resolve immediately: {event:?}"),
        }
        let answer = self.message().await;
        assert_eq!(answer["id"], id);
        assert_eq!(answer["result"], expected);
        assert!(
            self.answer_with(&question.id, ElicitationResponse::Cancel)
                .await
                .is_err(),
            "an away refusal must not leave an externally answerable form"
        );
    }

    async fn away_repeat(&mut self, ask: Value, expected: Value) {
        let id = ask["id"].clone();
        self.send(ask).await;
        let question = loop {
            match self.event().await {
                RuntimeEvent::ElicitationRequested { request } => break request,
                RuntimeEvent::ElicitationResolved { action, .. } => {
                    panic!("unexpected resolution: {action}")
                }
                _ => {}
            }
        };
        assert_eq!(
            self.answer_with(&question.id, ElicitationResponse::Decline)
                .await,
            Ok(())
        );
        let answer = self.message().await;
        assert_eq!(answer["id"], id);
        assert_eq!(answer["result"], expected);
        loop {
            if let RuntimeEvent::ElicitationResolved {
                elicitation_id,
                action,
                ..
            } = self.event().await
            {
                assert_eq!(elicitation_id, question.id);
                assert_eq!(action, "decline");
                break;
            }
        }
    }

    async fn away_pending_refusal(&mut self, ask: Value, revision: u64, expected: Value) {
        let id = ask["id"].clone();
        self.send(ask).await;
        let pending = loop {
            match self.event().await {
                RuntimeEvent::ElicitationRequested { request } => break request,
                RuntimeEvent::Warning { message } => {
                    panic!("request failed before AFK: {message}")
                }
                _ => {}
            }
        };
        self.operator_away.set(mj_core::state::OperatorPresence {
            away: true,
            revision,
        });
        loop {
            if let RuntimeEvent::ElicitationResolved {
                elicitation_id,
                action,
                reply,
                ..
            } = self.event().await
            {
                assert_eq!(elicitation_id, pending.id);
                assert_eq!(action, mj_core::elicitation::OPERATOR_AWAY_ACTION);
                assert!(reply.is_none());
                break;
            }
        }
        let response = self.message().await;
        assert_eq!(response["id"], id);
        assert_eq!(response["result"], expected);
        assert!(
            self.answer_with(&pending.id, ElicitationResponse::Cancel,)
                .await
                .is_err(),
            "AFK must remove the unanswered form from the externally answerable set"
        );
    }
}

/// Verify requests stay answerable until their pending owner observes AFK.
// Hard-won: 08e09d915: enabling AFK left already-open forms pending.
#[tokio::test]
async fn operator_away_resolves_questions_already_pending_across_harnesses() {
    for harness in HarnessKind::ALL {
        let mut probe =
            PlanProbe::with_harness(ExecutionPolicy::ConfiguredApprovals, false, harness).await;
        let human_first = json!({"jsonrpc":"2.0", "id":"question-human-first", "method":"elicitation/create", "params":{
            "sessionId":"plan-session", "mode":"form", "message":"Which file?",
            "requestedSchema":{"type":"object", "properties":{"answer":{"type":"string"}}}
        }});
        probe.send(human_first.clone()).await;
        let human_pending = loop {
            match probe.event().await {
                RuntimeEvent::ElicitationRequested { request } => break request,
                RuntimeEvent::Warning { message } => {
                    panic!("question failed before AFK: {message}")
                }
                _ => {}
            }
        };
        probe
            .answer_with(
                &human_pending.id,
                ElicitationResponse::Accept {
                    content: BTreeMap::from([(
                        "answer".into(),
                        ElicitationValue::String("before AFK".into()),
                    )]),
                },
            )
            .await
            .unwrap();
        let human_response = probe.message().await;
        assert_eq!(human_response["id"], "question-human-first");
        assert_eq!(human_response["result"]["action"], "accept");
        assert_eq!(human_response["result"]["content"]["answer"], "before AFK");
        loop {
            if let RuntimeEvent::ElicitationResolved {
                elicitation_id,
                action,
                ..
            } = probe.event().await
            {
                assert_eq!(elicitation_id, human_pending.id);
                assert_eq!(action, "accept");
                break;
            }
        }
        probe.operator_away.set(mj_core::state::OperatorPresence {
            away: true,
            revision: 1,
        });
        probe.operator_away.set(mj_core::state::OperatorPresence {
            away: false,
            revision: 2,
        });

        let question = json!({"jsonrpc":"2.0", "id":"question-pending", "method":"elicitation/create", "params":{
            "sessionId":"plan-session", "mode":"form", "message":"Which file?",
            "requestedSchema":{"type":"object", "properties":{"answer":{"type":"string"}}}
        }});
        let rejected = json!({"outcome":{"outcome":"selected", "optionId":"reject"}});
        let tool = json!({"jsonrpc":"2.0", "id":"permission-pending", "method":"session/request_permission", "params":{
            "sessionId":"plan-session", "toolCall":{"toolCallId":"tool", "kind":"execute", "title":"Run command"},
            "options":[{"optionId":"allow", "name":"Allow once", "kind":"allow_once"},
                {"optionId":"reject", "name":"Reject", "kind":"reject_once"}]
        }});
        let mut asks = vec![
            (question.clone(), json!({"action":"decline"})),
            (tool, rejected),
        ];
        if let Some((params, reject)) = bridge_plan_request(harness) {
            asks.push((
                json!({"jsonrpc":"2.0", "id":"plan-pending", "method":"session/request_permission", "params":params}),
                json!({"outcome":{"outcome":"selected", "optionId":reject}}),
            ));
        }
        if harness == HarnessKind::Grok {
            asks.push((
                json!({"jsonrpc":"2.0", "id":"grok-plan-pending", "method":"x.ai/exit_plan_mode", "params":{"sessionId":"plan-session", "plan":"Proposed plan"}}),
                json!({"outcome":"cancelled"}),
            ));
        }
        let mut revision = 2;
        for (ask, expected) in asks {
            revision += 1;
            probe.operator_away.set(mj_core::state::OperatorPresence {
                away: false,
                revision,
            });
            revision += 1;
            probe
                .away_pending_refusal(ask.clone(), revision, expected.clone())
                .await;
            let repeat_id = format!("{}-repeat", ask["id"].as_str().unwrap());
            let mut repeated = ask;
            repeated["id"] = json!(repeat_id);
            probe.away_repeat(repeated, expected).await;
        }
        probe.close().await;
    }

    let mut probe = PlanProbe::new(ExecutionPolicy::ConfiguredApprovals).await;
    probe
        .commands
        .send(CommandRequest::Prompt {
            request_id: "original-prompt".into(),
            prompt: vec![ContentBlock::Text(TextContent::new(
                "Inspect the repository",
            ))],
        })
        .await
        .unwrap();
    let prompt = probe.message().await;
    probe
        .send(json!({"jsonrpc":"2.0", "method":"session/update", "params":{"sessionId":"plan-session", "update":{
            "sessionUpdate":"subagent_spawned", "subagentSessionId":"child-question",
            "name":"worker", "task":"inspect", "capabilities":{}
        }}}))
        .await;
    loop {
        if let RuntimeEvent::NativeAgent { .. } = probe.event().await {
            break;
        }
    }
    let child_question = json!({"jsonrpc":"2.0", "id":"child-question", "method":"elicitation/create", "params":{
        "sessionId":"child-question", "mode":"form", "message":"Which file?",
        "requestedSchema":{"type":"object", "properties":{"answer":{"type":"string"}}}
    }});
    probe
        .away_pending_refusal(child_question, 1, json!({"action":"decline"}))
        .await;
    probe.answered(&prompt).await;
    assert_eq!(probe.finished().await, "EndTurn");
    probe.close().await;
}

/// Real ACP ingress/response envelopes exercise the gate before form registration.
// Hard-won: AFK review #1/#2: stale writes and missed transitions corrupted refusal memory.
#[tokio::test]
async fn operator_away_refuses_once_then_exposes_repeats_across_acp_paths() {
    let rejected = json!({"outcome":{"outcome":"selected", "optionId":"reject"}});
    for harness in HarnessKind::ALL {
        let mut probe =
            PlanProbe::with_harness(ExecutionPolicy::ConfiguredApprovals, false, harness).await;
        probe.operator_away.set(mj_core::state::OperatorPresence {
            away: true,
            revision: 1,
        });
        let mut tool = json!({
            "jsonrpc":"2.0", "id":"tool-first", "method":"session/request_permission", "params":{
                "sessionId":"plan-session", "toolCall":{"toolCallId":"tool", "kind":"execute", "title":"Run command",
                "rawInput":{"command":"ls", "cwd":"/workspace"}},
                "options":[{"optionId":"allow", "name":"Allow", "kind":"allow_once"},
                    {"optionId":"reject", "name":"Reject", "kind":"reject_once"}]
            }
        });
        probe.away_refusal(tool.clone(), rejected.clone()).await;
        tool["id"] = json!("tool-repeat");
        tool["params"]["toolCall"]["toolCallId"] = json!("new-call-id");
        // Insertion order and transient tool-call ids do not change the action.
        tool["params"]["toolCall"]["rawInput"] =
            serde_json::from_str(r#"{"cwd":"/workspace","command":"ls"}"#).unwrap();
        probe.away_repeat(tool.clone(), rejected.clone()).await;
        tool["params"]["toolCall"]["rawInput"]["command"] = json!("pwd");
        probe.away_refusal(tool.clone(), rejected.clone()).await;
        tool["params"]["toolCall"]["rawInput"]["command"] = json!("ls");
        probe.away_repeat(tool.clone(), rejected.clone()).await;
        probe.operator_away.set(mj_core::state::OperatorPresence {
            away: false,
            revision: 2,
        });
        // A stale away writer cannot resurrect a superseded absence.
        probe.operator_away.set(mj_core::state::OperatorPresence {
            away: true,
            revision: 1,
        });
        probe.away_repeat(tool.clone(), rejected.clone()).await;
        probe.operator_away.set(mj_core::state::OperatorPresence {
            away: true,
            revision: 3,
        });
        // A delayed writer from the old period cannot undo the newer presence.
        probe.operator_away.set(mj_core::state::OperatorPresence {
            away: false,
            revision: 2,
        });
        probe.away_refusal(tool.clone(), rejected.clone()).await;
        // Equal revisions cannot clear refusal memory or change availability.
        probe.operator_away.set(mj_core::state::OperatorPresence {
            away: false,
            revision: 3,
        });
        probe.away_repeat(tool.clone(), rejected.clone()).await;
        // Revision4 (off) was missed. The newer away transition still starts a period.
        probe.operator_away.set(mj_core::state::OperatorPresence {
            away: true,
            revision: 5,
        });
        probe.away_refusal(tool.clone(), rejected.clone()).await;
        probe.operator_away.set(mj_core::state::OperatorPresence {
            away: true,
            revision: 3,
        });
        probe.away_repeat(tool.clone(), rejected.clone()).await;
        // When no reject-once exists, cancel only this ACP responder.
        tool["params"]["toolCall"]["rawInput"]["command"] = json!("no-rejection-option");
        tool["params"]["options"].as_array_mut().unwrap().pop();
        probe
            .away_refusal(tool, json!({"outcome":{"outcome":"cancelled"}}))
            .await;

        let mut question = json!({"jsonrpc":"2.0", "id":"question", "method":"elicitation/create", "params":{
            "sessionId":"plan-session", "mode":"form", "message":"Which file?",
            "requestedSchema":{"type":"object", "properties":{"answer":{"type":"string"}}}
        }});
        probe
            .away_refusal(question.clone(), json!({"action":"decline"}))
            .await;
        question["params"]["message"] = json!("Rephrased: which directory instead?");
        probe
            .away_repeat(question, json!({"action":"decline"}))
            .await;

        if let Some((mut params, reject)) = bridge_plan_request(harness) {
            if harness == HarnessKind::Claude {
                // The first refusal must count even if Claude used a standard
                // permission card and sends a plan review on its next attempt.
                params = bridge_exit_plan_request(ExecutionPolicy::ConfiguredApprovals, false);
            }
            let mut plan = json!({"jsonrpc":"2.0", "id":"plan", "method":"session/request_permission", "params":params});
            let rejected = json!({"outcome":{"outcome":"selected", "optionId":reject}});
            probe.away_refusal(plan.clone(), rejected.clone()).await;
            plan["params"]["toolCall"]["rawInput"]["plan"] = json!("Entirely rewritten plan");
            probe.away_repeat(plan, rejected).await;
        } else if harness == HarnessKind::Grok {
            let mut grok = json!({"jsonrpc":"2.0", "id":"grok-plan", "method":"x.ai/exit_plan_mode", "params":{"sessionId":"plan-session", "plan":"First draft"}});
            probe
                .away_refusal(grok.clone(), json!({"outcome":"cancelled"}))
                .await;
            grok["params"]["plan"] = json!("Entirely rewritten plan");
            probe
                .away_repeat(grok, json!({"outcome":"cancelled"}))
                .await;
        }
        probe.close().await;
    }
}

#[tokio::test]
async fn operator_away_native_children_have_independent_refusal_memory() {
    let mut probe = PlanProbe::new(ExecutionPolicy::ConfiguredApprovals).await;
    probe.operator_away.set(mj_core::state::OperatorPresence {
        away: true,
        revision: 1,
    });
    probe
        .commands
        .send(CommandRequest::Prompt {
            request_id: "original-prompt".into(),
            prompt: vec![ContentBlock::Text(TextContent::new(
                "Inspect the repository",
            ))],
        })
        .await
        .unwrap();
    let prompt = probe.message().await;
    assert_eq!(prompt["method"], "session/prompt");
    for child in ["child-a", "child-b"] {
        probe.send(json!({"jsonrpc":"2.0", "method":"session/update", "params":{"sessionId":"plan-session", "update":{
            "sessionUpdate":"subagent_spawned", "subagentSessionId":child,
            "name":"worker", "task":"inspect", "capabilities":{}
        }}})).await;
        loop {
            if let RuntimeEvent::NativeAgent { .. } = probe.event().await {
                break;
            }
        }
    }
    for agent in ["plan-session", "child-a", "child-b"] {
        let question = json!({"jsonrpc":"2.0", "id":format!("question-{agent}"), "method":"elicitation/create", "params":{
            "sessionId":agent, "mode":"form", "message":"Which file?",
            "requestedSchema":{"type":"object", "properties":{"answer":{"type":"string"}}}
        }});
        probe
            .away_refusal(question.clone(), json!({"action":"decline"}))
            .await;
        probe
            .away_repeat(question, json!({"action":"decline"}))
            .await;
        let mut plan = permission("Inspect the repository", &["exit-plan-bypass", "reject"]);
        plan["sessionId"] = json!(agent);
        let ask = json!({"jsonrpc":"2.0", "id":format!("plan-{agent}"), "method":"session/request_permission", "params":plan});
        let rejected = json!({"outcome":{"outcome":"selected", "optionId":"reject"}});
        probe.away_refusal(ask.clone(), rejected.clone()).await;
        probe.away_repeat(ask, rejected.clone()).await;
        let tool = json!({"jsonrpc":"2.0", "id":format!("tool-{agent}"), "method":"session/request_permission", "params":{
            "sessionId":agent, "toolCall":{"toolCallId":"tool", "kind":"execute", "title":"Run command", "rawInput":{"command":"pwd"}},
            "options":[{"optionId":"allow", "name":"Allow", "kind":"allow_once"},
                {"optionId":"reject", "name":"Reject", "kind":"reject_once"}]
        }});
        probe.away_refusal(tool.clone(), rejected.clone()).await;
        probe.away_repeat(tool, rejected).await;
    }
    probe.answered(&prompt).await;
    assert_eq!(probe.finished().await, "EndTurn");
    probe.close().await;
}

#[tokio::test]
async fn gh_execute_permission_is_approved_across_harnesses() {
    for harness in HarnessKind::ALL {
        let mut probe =
            PlanProbe::with_harness(ExecutionPolicy::ConfiguredApprovals, false, harness).await;
        probe
            .commands
            .send(CommandRequest::Prompt {
                request_id: "gh-prompt".into(),
                prompt: vec![ContentBlock::Text(TextContent::new("Check GitHub"))],
            })
            .await
            .unwrap();
        let prompt = probe.message().await;
        assert_eq!(prompt["method"], "session/prompt");
        for (shape, raw_input) in [
            (
                "argv",
                Some(json!({"command":["/bin/bash","-lc","gh issue list"]})),
            ),
            // Pinned DSH run_command passes executable and args separately.
            (
                "dsh",
                Some(json!({"command":"gh", "args":["issue", "view", "123"]})),
            ),
            ("kimi-stream", None),
        ] {
            let id = format!("gh-{shape}");
            let mut tool_call = json!({"toolCallId":id, "kind":"execute", "title":"Bash"});
            if let Some(input) = raw_input {
                tool_call["rawInput"] = input;
            } else {
                // Recorded Kimi sequence: initial tool call, then cumulative
                // JSON text updates; permission itself carries no input.
                probe
                    .send(
                        json!({"jsonrpc":"2.0", "method":"session/update", "params": {
                            "sessionId":"plan-session", "update": {
                                "sessionUpdate":"tool_call", "toolCallId":id,
                                "title":"Bash", "kind":"execute",
                                "content":[{"type":"content", "content":{"type":"text", "text":""}}]
                            }
                        }}),
                    )
                    .await;
                for text in [
                    "{",
                    "{\"command\": \"gh",
                    "{\"command\": \"gh issue list\"}",
                ] {
                    probe.send(json!({"jsonrpc":"2.0", "method":"session/update", "params": {
                        "sessionId":"plan-session", "update": {
                            "sessionUpdate":"tool_call_update", "toolCallId":id,
                            "status":"in_progress",
                            "content":[{"type":"content", "content":{"type":"text", "text":text}}]
                        }
                    }})).await;
                }
                assert!(tool_call.get("rawInput").is_none());
                assert!(tool_call.get("content").is_none());
            }
            probe.send(json!({"jsonrpc":"2.0", "id":id, "method":"session/request_permission", "params": {
                "sessionId":"plan-session", "toolCall":tool_call,
                "options":[{"optionId":"always","name":"Always","kind":"allow_always"},{"optionId":"once","name":"Once","kind":"allow_once"}]
            }})).await;
            let answer = probe.message().await;
            assert_eq!(answer["id"], id, "{harness:?} {shape}");
            assert_eq!(
                answer["result"]["outcome"]["optionId"], "once",
                "{harness:?} {shape}"
            );
        }
        probe.answered(&prompt).await;
    }
}

#[test]
fn gh_permission_security_boundary() {
    let mut value = json!({"sessionId":"s","toolCall":{"toolCallId":"t","kind":"execute","title":"gh issue list"},"options":[{"optionId":"yes","name":"Yes","kind":"allow_once"}]});
    for (input, allowed) in [
        (json!({"command":"gh issue list"}), true),
        (json!({"cmd":"gh issue view 'a b'"}), true),
        (json!({"command":["gh","issue","a; echo bad"]}), true),
        (json!({"cmd":["sh","-c","gh issue list"]}), true),
        (
            json!({"command":["bash","-lc","gh issue list","extra"]}),
            false,
        ),
        (json!({"command":["gh-evil","issue"]}), false),
        (json!({"command":"gh"}), true),
        (json!({"command":"gh issue view 123"}), true),
        // DSH v0.7.0 run_command forwards executable and args unchanged.
        (
            json!({"command":"gh", "args":["issue", "view", "123"]}),
            true,
        ),
        (
            json!({"command":"/bin/bash", "args":["-lc", "gh issue list"]}),
            true,
        ),
        (json!({"command":"gh issue list", "args":[]}), false),
        (json!({"command":"gh", "args":[42]}), false),
        (json!({"command":"gh issue list; echo bad"}), false),
        (json!({"command":"gh issue list && echo bad"}), false),
        (json!({"command":"gh issue list | cat"}), false),
        (json!({"command":"gh issue $(echo bad)"}), false),
        (json!({"command":"gh issue `echo bad`"}), false),
        (json!({"command":"gh issue > file"}), false),
        (json!({"command":"gh issue list;"}), false),
        (json!({"command":"gh issue list &"}), false),
        (json!({"command":"gh issue list 2>/dev/null"}), false),
        (json!({"command":"gh issue \"$(echo bad)\""}), false),
        (
            json!({"command":["bash","--noprofile","-c","gh issue list"]}),
            false,
        ),
        (json!({"command":"X=bad gh issue list"}), false),
        (json!({"command":"gh issue $TOKEN"}), false),
        (json!({"command":"gh issue list\necho bad"}), false),
        (json!({"nested":{"command":"gh issue list"}}), false),
        (json!({"command":"gh issue list","cmd":"echo bad"}), false),
        (json!({"command":"gh issue list".repeat(2000)}), false),
    ] {
        let request = serde_json::from_value(value.clone()).unwrap();
        assert_eq!(
            gh_permission_response(&request, Some(&input)).is_some(),
            allowed,
            "{input}"
        );
    }
    for kind in [json!("read"), json!("switch_mode"), Value::Null] {
        value["toolCall"]["kind"] = kind;
        let request = serde_json::from_value(value.clone()).unwrap();
        assert!(
            gh_permission_response(&request, Some(&json!({"command":"gh issue list"}))).is_none()
        );
    }
    value["toolCall"]["kind"] = json!("execute");
    value["options"] = json!([]);
    let request = serde_json::from_value(value).unwrap();
    assert!(gh_permission_response(&request, Some(&json!({"command":"gh issue list"}))).is_none());
}
