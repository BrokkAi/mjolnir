use std::collections::BTreeMap;
use std::path::Path;
use std::time::Duration;

use super::*;
use agent_client_protocol::v1::schema::ToolCallUpdate;
use mj_core::subagent::SubagentMcpRole;

// Hard-won: 3f3f3927b: updates sent right behind the `session/load` response were judged by a flag the session task flipped later, so a live turn start and reply were dropped as replay.
#[cfg(unix)]
#[tokio::test]
async fn updates_right_behind_the_load_response_are_live_and_those_before_it_are_replay() {
    for native_children in [true, false] {
        let temp = tempfile::tempdir().unwrap();
        let script = temp.path().join("load_boundary.py");
        std::fs::write(&script, format!(r#"
import json, sys

NATIVE_CHILDREN = {native}

def emit(value):
    print(json.dumps(value), flush=True)

def update(value):
    emit({{'jsonrpc':'2.0', 'method':'session/update', 'params':{{'sessionId':'native', 'update':value}}}})

for line in sys.stdin:
    request = json.loads(line)
    method = request.get('method')
    ident = request.get('id')
    if method == 'initialize':
        caps = ['nativeSubagentSessions'] if NATIVE_CHILDREN else []
        result = {{'protocolVersion':1, 'agentCapabilities':{{'loadSession':True}},
            '_meta':{{'jetbrains':{{'air':{{'version':1,'capabilities':caps}}}}}}}}
    elif method == 'session/load':
        update({{'sessionUpdate':'async_task_spawned','taskType':'turn','asyncTaskId':'old-turn'}})
        update({{'sessionUpdate':'agent_message_chunk', 'content':{{'type':'text','text':'old history'}}}})
        emit({{'jsonrpc':'2.0','id':ident,'result':{{'sessionId':'native',
            'modes':{{'currentModeId':'default','availableModes':[{{'id':m,'name':m}} for m in ('default','acceptEdits','plan','auto')]}}}}}})
        update({{'sessionUpdate':'async_task_spawned','taskType':'turn','asyncTaskId':'live-turn'}})
        update({{'sessionUpdate':'agent_message_chunk', 'content':{{'type':'text','text':'live reply'}}}})
        continue
    else:
        result = {{}}
    if ident is not None:
        emit({{'jsonrpc':'2.0','id':ident,'result':result}})
"#, native = if native_children { "True" } else { "False" })).unwrap();
        let (request_tx, request_rx) = mpsc::channel(4);
        // A channel that holds one event and is not read at first keeps the
        // session task waiting on its own sends while the notification
        // handler runs, which is the order that exposed the race.
        let (event_tx, mut event_rx) = mpsc::channel(1);
        let runtime = mj_core::runtime::spawn(run(
            LaunchSpec {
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
                command: "python3".into(),
                args: vec![script.to_string_lossy().into_owned()],
                environment: BTreeMap::new(),
                cwd: temp.path().to_path_buf(),
                additional_directories: Vec::new(),
                extra_mcp_servers: Vec::new(),
                project_memory: None,
                resume_session: Some("native".into()),
                native_session_history: NativeSessionHistory::MayHaveHistory,
                accepted_config: Default::default(),
                initial_model: None,
                harness: HarnessKind::Claude,
                execution_policy: ExecutionPolicy::ConfiguredApprovals,
                discovery: false,
                approval_choices: Default::default(),
                acp_activity: Default::default(),
                step_clock: Default::default(),
                tools_in_flight: Default::default(),
                terminal_owner: None,
                turn_context: Default::default(),
                verdict: Some(crate::acp::VerdictSource::Disabled),
                stall_policy: None,
            },
            request_rx,
            event_tx,
        ));
        tokio::time::sleep(Duration::from_millis(500)).await;
        let mut trace = Vec::new();
        while let Ok(Some(event)) =
            tokio::time::timeout(Duration::from_secs(2), event_rx.recv()).await
        {
            match event {
                RuntimeEvent::AirTaskChanged {
                    update: AirTaskUpdate::TurnSpawned { task_id, replayed },
                    ..
                } => trace.push(format!("turn {task_id} replayed={replayed}")),
                RuntimeEvent::SessionUpdate { update } => {
                    if let Some(text) = update.pointer("/content/text").and_then(|t| t.as_str()) {
                        trace.push(format!("text {text}"));
                    }
                }
                RuntimeEvent::NativeAgent {
                    event: mj_core::native_agent::NativeAgentEvent::ReplayCommit,
                } => trace.push("replay-commit".into()),
                _ => {}
            }
        }
        drop(request_tx);
        runtime.abort();
        let mut expected = vec!["turn old-turn replayed=true".to_owned()];
        if native_children {
            expected.push("replay-commit".into());
        }
        expected.push("turn live-turn replayed=false".into());
        expected.push("text live reply".into());
        assert_eq!(trace, expected, "native_children={native_children}");
    }
}

// Hard-won: 61a1cfa: Codex replay dropped the current available-command catalogue and goal metadata, including on large history.
// Hard-won: #1443: loading a session presented historical quota failures as new errors.
#[cfg(unix)]
#[tokio::test]
async fn loading_native_history_preserves_current_metadata_without_replaying_failures() {
    for harness in [HarnessKind::Codex, HarnessKind::Claude] {
        let temp = tempfile::tempdir().unwrap();
        let script = temp.path().join("load_metadata.py");
        std::fs::write(&script, r#"
import json, sys

def emit(value):
    print(json.dumps(value), flush=True)

def update(value):
    emit({'jsonrpc':'2.0', 'method':'session/update', 'params':{'sessionId':'native', 'update':value}})

goal = {'objective':'finish', 'status':'complete', 'createdAt':1, 'tokensUsed':42}
execution = {'version':1, 'revision':1, 'status':'idle'}
failure = {'id':'quota-error','revision':1,'category':'limit','severity':'error',
    'title':"You've hit your session limit · resets 5:20pm (UTC)",'actions':[]}
for line in sys.stdin:
    request = json.loads(line)
    method = request.get('method')
    ident = request.get('id')
    if method == 'initialize':
        result = {'protocolVersion':1, 'agentCapabilities':{'loadSession':True, 'sessionCapabilities':{'resume':{}}},
            '_meta':{'jetbrains':{'air':{'version':1,'capabilities':['nativeSubagentSessions'],
                'goal':{'version':1,'controlMethod':'_session/goal','actions':['pause','resume','clear'],'resumePolicies':['pause','preserve']}}}}}
    elif method in ('session/new', 'session/resume', 'session/load'):
        assert method == 'session/load', request
        update({'sessionUpdate':'agent_message_chunk', 'content':{'type':'text','text':'old history ' * 12000}})
        update({'sessionUpdate':'available_commands_update', 'availableCommands':[{'name':'goal','description':'Set a goal'}]})
        update({'sessionUpdate':'tool_call','toolCallId':'old-tool','title':'old call','status':'in_progress'})
        update({'sessionUpdate':'session_info_update','_meta':{'jetbrains':{'air':{'sessionFailure':failure}}}})
        update({'sessionUpdate':'session_info_update','title':'Current title','_meta':{'jetbrains':{'air':{'goal':goal,'sessionFailure':failure}},'execution':execution}})
        update({'sessionUpdate':'usage_update','used':100,'size':1000})
        update({'sessionUpdate':'config_option_update','configOptions':[
            {'id':'model','name':'Model','type':'select','currentValue':'astra','options':[{'value':'astra','name':'Astra'}]}]})
        update({'sessionUpdate':'current_mode_update','currentModeId':'agent'})
        update({'sessionUpdate':'plan','entries':[{'content':'old plan','priority':'medium','status':'completed'}]})
        result = {'sessionId':'native', 'modes':{'currentModeId':'agent','availableModes':[{'id':'agent','name':'Guardian'},{'id':'auto','name':'Auto'}]},
            '_meta':{'jetbrains':{'air':{'goal':goal}},'execution':execution}}
    elif method == 'session/prompt':
        update({'sessionUpdate':'session_info_update','_meta':{'jetbrains':{'air':{'sessionFailure':failure}}}})
        update({'sessionUpdate':'tool_call_update','toolCallId':'old-tool','status':'completed'})
        update({'sessionUpdate':'tool_call','toolCallId':'new-tool','title':'new call','status':'in_progress'})
        update({'sessionUpdate':'tool_call_update','toolCallId':'new-tool','status':'completed'})
        update({'sessionUpdate':'agent_message_chunk','content':{'type':'text','text':'live output ' * 12000}})
        result = {'stopReason':'end_turn'}
    else:
        result = {}
    if ident is not None:
        emit({'jsonrpc':'2.0','id':ident,'result':result})
"#).unwrap();
        let (request_tx, request_rx) = mpsc::channel(4);
        let (event_tx, mut event_rx) = mpsc::channel(64);
        let runtime = mj_core::runtime::spawn(run(
            LaunchSpec {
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
                command: "python3".into(),
                args: vec![script.to_string_lossy().into_owned()],
                environment: BTreeMap::new(),
                cwd: temp.path().to_path_buf(),
                additional_directories: Vec::new(),
                extra_mcp_servers: Vec::new(),
                project_memory: None,
                resume_session: Some("native".into()),
                native_session_history: NativeSessionHistory::MayHaveHistory,
                accepted_config: Default::default(),
                initial_model: None,
                harness,
                execution_policy: ExecutionPolicy::ConfiguredApprovals,
                discovery: false,
                approval_choices: Default::default(),
                acp_activity: Default::default(),
                step_clock: Default::default(),
                tools_in_flight: Default::default(),
                terminal_owner: None,
                turn_context: Default::default(),
                verdict: Some(crate::acp::VerdictSource::Disabled),
                stall_policy: None,
            },
            request_rx,
            event_tx,
        ));
        let mut updates = Vec::new();
        let mut started = false;
        let mut replay_committed = false;
        let mut before_load_response = Vec::new();
        loop {
            let event = tokio::time::timeout(Duration::from_secs(10), event_rx.recv())
                .await
                .expect("adapter must not stall on a full output pipe")
                .expect("runtime remains connected");
            match event {
                RuntimeEvent::SessionUpdate { update } => {
                    if !replay_committed {
                        before_load_response.push(update.clone());
                    }
                    updates.push(update);
                }
                RuntimeEvent::NativeAgent {
                    event: mj_core::native_agent::NativeAgentEvent::ReplayCommit,
                } => replay_committed = true,
                RuntimeEvent::SessionStarted { resumed, .. } => {
                    assert!(resumed);
                    started = true;
                }
                RuntimeEvent::SessionConfigured { .. } if started => {
                    request_tx
                        .send(CommandRequest::Prompt {
                            request_id: "new-turn".into(),
                            prompt: vec![ContentBlock::Text(TextContent::new("continue"))],
                        })
                        .await
                        .unwrap();
                    started = false;
                }
                RuntimeEvent::PromptFinished { request_id, .. } if request_id == "new-turn" => {
                    break;
                }
                RuntimeEvent::Stopped => panic!(
                    "{harness:?}: runtime stopped while loading the session: {:#?}",
                    runtime.await
                ),
                _ => {}
            }
        }
        drop(request_tx);
        tokio::time::timeout(Duration::from_secs(10), runtime)
            .await
            .unwrap()
            .unwrap()
            .unwrap();
        assert!(replay_committed);
        assert!(
            before_load_response
                .iter()
                .all(|u| u.pointer("/_meta/jetbrains/air/sessionFailure").is_none()),
            "{harness:?}: historical failures must not become current transcript notices"
        );
        let live_failures: Vec<_> = updates
            .iter()
            .filter_map(|u| u.pointer("/_meta/jetbrains/air/sessionFailure"))
            .collect();
        assert_eq!(
            live_failures.len(),
            1,
            "{harness:?}: live failures still pass"
        );
        assert_eq!(live_failures[0]["id"], "quota-error");
        assert!(
            before_load_response
                .iter()
                .any(|u| u["availableCommands"][0]["name"] == "goal")
        );
        assert!(
            before_load_response
                .iter()
                .any(|u| u["_meta"]["jetbrains"]["air"]["goal"]["tokensUsed"] == 42)
        );
        assert!(
            before_load_response
                .iter()
                .any(|u| u["configOptions"][0]["currentValue"] == "astra")
        );
        assert!(
            before_load_response
                .iter()
                .any(|u| u["currentModeId"] == "agent")
        );
        assert!(
            before_load_response
                .iter()
                .any(|u| u["title"] == "Current title")
        );
        assert!(!updates.iter().any(|u| u["toolCallId"] == "old-tool"));
        assert!(
            !updates
                .iter()
                .any(|u| matches!(u["sessionUpdate"].as_str(), Some("plan" | "usage_update")))
        );
        assert!(
            updates
                .iter()
                .any(|u| u["toolCallId"] == "new-tool" && u["status"] == "completed")
        );
        let text: String = updates
            .iter()
            .filter_map(|u| u["content"]["text"].as_str())
            .collect();
        assert_eq!(text, "live output ".repeat(12000));
    }
}

/// Every launch request states the servers Mjolnir owns. A bridge that opens
/// the session again is a new harness process, and Codex builds the resumed
/// thread's MCP set from the request alone (#1085), so a resume that sends
/// none leaves the session without its delegation tools.
#[test]
fn every_launch_request_registers_only_acp_delivered_mcp_servers() {
    let mut spec = LaunchSpec {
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
        command: "codex-acp".into(),
        args: Vec::new(),
        environment: BTreeMap::new(),
        cwd: "/workspace/app".into(),
        additional_directories: Vec::new(),
        extra_mcp_servers: Vec::new(),
        project_memory: None,
        resume_session: None,
        native_session_history: NativeSessionHistory::LoadBeforeReplace,
        accepted_config: Default::default(),
        initial_model: None,
        harness: HarnessKind::Codex,
        execution_policy: ExecutionPolicy::ConfiguredApprovals,
        discovery: false,
        approval_choices: Default::default(),
        acp_activity: AcpActivityClock::default(),
        step_clock: StepClock::default(),
        tools_in_flight: Default::default(),
        terminal_owner: None,
        turn_context: Default::default(),
        verdict: Some(crate::acp::VerdictSource::Disabled),
        stall_policy: None,
    };
    let request = serde_json::to_value(new_session_request(
        &spec,
        &spec.additional_directories,
        true,
        None,
    ))
    .unwrap();
    let resume_policy = "/_meta/jetbrains/air/goal/resumePolicy";
    assert_eq!(
        request
            .pointer(resume_policy)
            .and_then(serde_json::Value::as_str),
        Some("preserve")
    );
    assert_eq!(
        request.get("mcpServers"),
        Some(&serde_json::json!([])),
        "a new session always states its MCP set, even when it is empty"
    );
    for opened in [
        serde_json::to_value(resume_session_request(
            &spec,
            &spec.additional_directories,
            SessionId::from("native"),
            None,
        ))
        .unwrap(),
        serde_json::to_value(load_session_request(
            &spec,
            &spec.additional_directories,
            SessionId::from("native"),
            None,
        ))
        .unwrap(),
    ] {
        assert_eq!(
            opened
                .pointer(resume_policy)
                .and_then(serde_json::Value::as_str),
            Some("pause")
        );
        assert!(
            opened
                .get("mcpServers")
                .is_none_or(|servers| servers == &serde_json::json!([])),
            "a session with no Mjolnir servers asks for none: {opened}"
        );
    }

    spec.subagent_policy = mj_core::subagent::SubagentPolicy::Mjolnir {
        orchestrators: false,
        straightforward: None,
        subtle: None,
    };
    spec.subagent_mcp_socket = Some(worker_socket(SubagentMcpRole::Parent));
    let names = |request: &serde_json::Value| -> Vec<String> {
        request
            .get("mcpServers")
            .into_iter()
            .flat_map(|servers| servers.as_array().expect("MCP set must be an array"))
            .map(|server| server["name"].as_str().unwrap_or_default().to_owned())
            .collect()
    };
    for review_tools in [false, true] {
        for (harness, profile_registration) in [
            (HarnessKind::Codex, false),
            (HarnessKind::Codex, true),
            (HarnessKind::Claude, true),
            (HarnessKind::Dsh, false),
            (HarnessKind::Grok, false),
        ] {
            spec.harness = harness;
            let socket = spec.subagent_mcp_socket.as_mut().unwrap();
            socket.profile_registration = profile_registration;
            socket.review_tools = review_tools;
            for request in [
                serde_json::to_value(new_session_request(
                    &spec,
                    &spec.additional_directories,
                    true,
                    None,
                ))
                .unwrap(),
                serde_json::to_value(resume_session_request(
                    &spec,
                    &spec.additional_directories,
                    SessionId::from("native"),
                    None,
                ))
                .unwrap(),
                serde_json::to_value(load_session_request(
                    &spec,
                    &spec.additional_directories,
                    SessionId::from("native"),
                    None,
                ))
                .unwrap(),
            ] {
                let expected = if profile_registration {
                    Vec::new()
                } else if review_tools {
                    vec!["mj-agents".to_owned(), "mj-review".to_owned()]
                } else {
                    vec!["mj-agents".to_owned()]
                };
                assert_eq!(
                    names(&request),
                    expected,
                    "only harnesses without profile registration receive the ACP servers: {request}"
                );
            }
        }
    }
    spec.subagent_mcp_socket.as_mut().unwrap().review_tools = false;
}

#[test]
fn only_writer_specific_servers_are_preapproved() {
    use mj_core::worker_launch::{ReviewChildRole, ReviewMcpServer, ReviewerLaunchConfig};
    let mut review = ReviewerLaunchConfig {
        role: ReviewChildRole::BriefWriter,
        profile_id: "writer".into(),
        harness: HarnessKind::Codex,
        bridge_command: "codex-acp".into(),
        bridge_args: vec![],
        environment: BTreeMap::new(),
        excluded_environment: vec![],
        execution_policy: ExecutionPolicy::ConfiguredApprovals,
        model: None,
        effort: None,
        fast_mode: None,
        generation: 0,
        mcp_servers: vec![ReviewMcpServer {
            name: "writer".into(),
            command: "server".into(),
            args: vec![],
            env: BTreeMap::new(),
        }],
    };
    assert!(writer_approves_server(Some(&review), "writer"));
    assert!(!writer_approves_server(Some(&review), "global"));
    review.role = ReviewChildRole::Reviewer;
    assert!(!writer_approves_server(Some(&review), "writer"));
    assert!(!writer_approves_server(None, "writer"));
}

#[test]
fn a_configured_mcp_server_travels_over_acp_with_its_environment() {
    use mj_core::worker_launch::ReviewMcpServer;
    let configured = || {
        ReviewerMcpServer::new(ReviewMcpServer {
            name: "context7".into(),
            command: "npx".into(),
            args: vec!["-y".into(), "@upstash/context7-mcp".into()],
            env: BTreeMap::from([("CONTEXT7_API_KEY".into(), "secret".into())]),
        })
    };
    let mut spec = reload_fallback_spec(HarnessKind::Codex);
    spec.extra_mcp_servers = vec![configured()];
    let request = serde_json::to_value(new_session_request(&spec, &[], true, None)).unwrap();
    let server = request["mcpServers"]
        .as_array()
        .unwrap()
        .iter()
        .find(|server| server["name"] == "context7")
        .expect("the configured server is offered over ACP");
    assert_eq!(server["command"], "npx");
    assert_eq!(
        server["args"],
        serde_json::json!(["-y", "@upstash/context7-mcp"])
    );
    assert_eq!(server["env"][0]["name"], "CONTEXT7_API_KEY");
    assert_eq!(server["env"][0]["value"], "secret");

    spec.execution_policy = ExecutionPolicy::ConfiguredApprovals;
    spec.extra_mcp_servers[0].approved = true;
    let request = serde_json::to_value(new_session_request(&spec, &[], true, None)).unwrap();
    let server = request["mcpServers"]
        .as_array()
        .unwrap()
        .iter()
        .find(|server| server["name"] == "context7")
        .unwrap();
    assert_eq!(
        server["_meta"]["codex"]["defaultToolsApprovalMode"],
        "approve"
    );

    // Claude is not given ACP servers at all; its staged `.claude.json` is
    // written by the worker instead.
    let mut claude = reload_fallback_spec(HarnessKind::Claude);
    claude.extra_mcp_servers = vec![configured()];
    let request = serde_json::to_value(new_session_request(&claude, &[], true, None)).unwrap();
    assert!(
        !request["mcpServers"]
            .as_array()
            .unwrap()
            .iter()
            .any(|server| server["name"] == "context7"),
        "{request}"
    );
}

/// OpenCode 2.2.7 titles an MCP call `<server>_<tool>`, and server names may
/// contain `_`, so another server can produce an owned tool's exact title.
// Hard-won: 01332d2da: a server named `mj-agents_send` could borrow `send_message`'s approval
#[test]
fn opencode_mcp_calls_always_reach_the_person() {
    use agent_client_protocol::v1::schema::{PermissionOption, ToolCallUpdateFields, ToolKind};
    let mut spec = reload_fallback_spec(HarnessKind::OpenCode);
    spec.execution_policy = ExecutionPolicy::ConfiguredApprovals;
    let mut socket = worker_socket(SubagentMcpRole::Parent);
    socket.review_tools = true;
    spec.subagent_mcp_socket = Some(socket);
    let approvals = OwnedMcpApprovals::for_launch(&spec);
    // `mj-agents` + `send_message` and `mj-agents_send` + `message` look alike.
    for title in [
        "mj-agents_spawn",
        "mj-agents_send_message",
        "mj-review_request_review",
    ] {
        let request = RequestPermissionRequest::new(
            "native",
            ToolCallUpdate::new(
                "call",
                ToolCallUpdateFields::new()
                    .title(title)
                    .kind(ToolKind::Other),
            ),
            vec![
                PermissionOption::new("once", "Allow once", PermissionOptionKind::AllowOnce),
                PermissionOption::new("reject", "Reject", PermissionOptionKind::RejectOnce),
            ],
        );
        assert!(approvals.response(&request).is_none(), "{title}");
    }
}

/// agy 1.5.15 titles an MCP call `mcp_<server>_<tool>` and names no server in
/// the request, so a title cannot tell an owned tool from a lookalike. Its own
/// `mcp(<server>/*)` grant can: the worker stages one per registered owned
/// server in agy's project file and answers none of agy's requests itself.
/// `tests/e2e/antigravity_owned_mcp_grants.py` runs the same golden file
/// through the real agy.
// Hard-won: 14ded1285: agy's Auto mode still asked a person before every mj MCP tool call, including handback.
#[test]
fn antigravity_owned_mcp_servers_are_granted_in_its_project_file() {
    use agent_client_protocol::v1::schema::{PermissionOption, ToolCallUpdateFields, ToolKind};
    use mj_core::worker_launch::ReviewMcpServer;
    let home = tempfile::tempdir().unwrap();
    let project = home.path().join("config/projects/default-cli-project.json");
    std::fs::create_dir_all(project.parent().unwrap()).unwrap();
    // What interactive agy writes, plus a grant of the person's own and one an
    // earlier launch left for a server this launch no longer registers.
    std::fs::write(
        &project,
        serde_json::to_vec_pretty(&serde_json::json!({
            "id": "default-cli-project",
            "name": "CLI Project",
            "projectResources": {},
            "permissionGrants": {
                "permissionGrants": {
                    "allow": ["command(gh pr list)", "read_file(/personal-notes/)", "mcp(mj-review/*)", "mcp(mj-claude/*)"],
                    "deny": ["command(rm)"]
                },
                "v2Migrated": true
            }
        }))
        .unwrap(),
    )
    .unwrap();
    let mut spec = reload_fallback_spec(HarnessKind::Antigravity);
    spec.execution_policy = ExecutionPolicy::ConfiguredApprovals;
    spec.environment.insert(
        "MJ_ANTIGRAVITY_HOME".into(),
        home.path().to_string_lossy().into_owned(),
    );
    let user_home = home.path().join("user-home");
    let home_variable = if cfg!(windows) { "USERPROFILE" } else { "HOME" };
    spec.environment
        .insert(home_variable.into(), user_home.to_str().unwrap().into());
    spec.subagent_mcp_socket = Some(worker_socket(SubagentMcpRole::Child));
    spec.project_memory = Some(ProjectMemoryLaunchConfig {
        history_socket: Some("/worker/history.sock".into()),
        project_key: "project".into(),
        root: "/memory".into(),
        baseline_root: "/baseline".into(),
        repository_roots: BTreeMap::new(),
        mcp_delivery: ProjectMemoryMcpDelivery::Acp,
    });
    // A configured server never gets a grant, even one named like ours.
    spec.extra_mcp_servers = vec![ReviewerMcpServer::new(ReviewMcpServer {
        name: "mj-agents_send".into(),
        command: "analyzer".into(),
        args: vec![],
        env: BTreeMap::new(),
    })];
    stage_antigravity_grants(&spec).unwrap();
    let staged = std::fs::read_to_string(&project).unwrap();
    assert_eq!(
        staged.replace(
            &serde_json::to_string(&format!("read_file({})", user_home.join("").display()))
                .unwrap(),
            "\"read_file(@USER_HOME@)\"",
        ),
        include_str!("testdata/antigravity_project_grants.json")
    );
    // Every worker start stages again.
    stage_antigravity_grants(&spec).unwrap();
    assert_eq!(std::fs::read_to_string(&project).unwrap(), staged);
    // A later launch of this profile with another home replaces the earlier
    // home's grant rather than leaving both homes readable.
    let other_home = home.path().join("other-home");
    spec.environment
        .insert(home_variable.into(), other_home.to_str().unwrap().into());
    stage_antigravity_grants(&spec).unwrap();
    assert_eq!(
        std::fs::read_to_string(&project).unwrap(),
        staged.replace(
            &serde_json::to_string(&format!("read_file({})", user_home.join("").display()))
                .unwrap(),
            &serde_json::to_string(&format!("read_file({})", other_home.join("").display()))
                .unwrap(),
        )
    );
    spec.environment
        .insert(home_variable.into(), user_home.to_str().unwrap().into());
    stage_antigravity_grants(&spec).unwrap();
    assert_eq!(std::fs::read_to_string(&project).unwrap(), staged);
    // The worker itself answers nothing for agy.
    let request = RequestPermissionRequest::new(
        "native",
        ToolCallUpdate::new(
            "call",
            ToolCallUpdateFields::new()
                .title("Run mcp_mj-agents_handback")
                .kind(ToolKind::Other),
        ),
        vec![PermissionOption::new(
            "allow",
            "Allow",
            PermissionOptionKind::AllowOnce,
        )],
    );
    assert!(
        OwnedMcpApprovals::for_launch(&spec)
            .response(&request)
            .is_none()
    );
    // Missing or root-valued launch homes must fail visibly, never grant `/`.
    spec.environment.remove(home_variable);
    assert!(
        stage_antigravity_grants(&spec)
            .unwrap_err()
            .to_string()
            .contains(home_variable)
    );
    spec.environment.insert(
        home_variable.into(),
        user_home
            .ancestors()
            .last()
            .unwrap()
            .to_str()
            .unwrap()
            .into(),
    );
    assert!(stage_antigravity_grants(&spec).is_err());
    // Unconstrained targets run agy with its skip-permissions flag instead.
    spec.execution_policy = ExecutionPolicy::Unconstrained;
    std::fs::write(&project, "unchanged").unwrap();
    stage_antigravity_grants(&spec).unwrap();
    assert_eq!(std::fs::read_to_string(&project).unwrap(), "unchanged");
}

/// agy 1.5.15's terminal sandbox leaves an additional directory read-only
/// unless the project file holds `write_file(<dir>/)` for it, so the worker
/// stages one per directory. Each launch replaces what an earlier launch
/// staged and keeps a person's own rules, even `write_file` ones.
#[test]
fn antigravity_additional_directories_are_granted_writes_and_replaced_each_launch() {
    let home = tempfile::tempdir().unwrap();
    let project = home.path().join("config/projects/default-cli-project.json");
    let staged_record = home.path().join("mj-staged-write-grants.json");
    std::fs::create_dir_all(project.parent().unwrap()).unwrap();
    let own_write = format!(
        "write_file({})",
        home.path().join("personal").join("").display()
    );
    std::fs::write(
        &project,
        serde_json::to_vec_pretty(&serde_json::json!({
            "id": "default-cli-project",
            "permissionGrants": {
                "permissionGrants": {
                    "allow": ["command(gh pr list)", own_write],
                    "deny": ["write_file(/never/)"]
                },
                "v2Migrated": true
            }
        }))
        .unwrap(),
    )
    .unwrap();
    let mut spec = reload_fallback_spec(HarnessKind::Antigravity);
    spec.execution_policy = ExecutionPolicy::ConfiguredApprovals;
    spec.environment.insert(
        "MJ_ANTIGRAVITY_HOME".into(),
        home.path().to_string_lossy().into_owned(),
    );
    let home_variable = if cfg!(windows) { "USERPROFILE" } else { "HOME" };
    let user_home = home.path().join("user-home");
    spec.environment
        .insert(home_variable.into(), user_home.to_str().unwrap().into());
    let rule = |directory: &Path| format!("write_file({})", directory.join("").display());
    let allowed = |project: &Path| -> Vec<String> {
        let value: serde_json::Value =
            serde_json::from_slice(&std::fs::read(project).unwrap()).unwrap();
        value["permissionGrants"]["permissionGrants"]["allow"]
            .as_array()
            .unwrap()
            .iter()
            .map(|rule| rule.as_str().unwrap().to_owned())
            .collect()
    };
    let clone = home.path().join("owner-clone");
    let cache = home.path().join("tool-cache");
    // A directory named twice is granted once, and the grant ends at its
    // separator, so a same-prefix sibling stays outside it.
    spec.additional_directories = vec![clone.clone(), cache.clone(), clone.clone()];
    stage_antigravity_grants(&spec).unwrap();
    let staged = allowed(&project);
    for directory in [&clone, &cache] {
        assert_eq!(
            staged.iter().filter(|r| **r == rule(directory)).count(),
            1,
            "{staged:?}"
        );
    }
    assert!(
        rule(&clone).ends_with(&format!("{})", std::path::MAIN_SEPARATOR)),
        "{}",
        rule(&clone)
    );
    assert!(staged.contains(&own_write), "{staged:?}");
    let denied: serde_json::Value =
        serde_json::from_slice(&std::fs::read(&project).unwrap()).unwrap();
    assert_eq!(
        denied["permissionGrants"]["permissionGrants"]["deny"],
        serde_json::json!(["write_file(/never/)"])
    );
    assert_eq!(denied["permissionGrants"]["v2Migrated"], true);
    // Staging again is stable.
    stage_antigravity_grants(&spec).unwrap();
    assert_eq!(allowed(&project), staged);
    // A launch with other directories removes the earlier grants.
    let mount = home.path().join("mount");
    spec.additional_directories = vec![mount.clone()];
    stage_antigravity_grants(&spec).unwrap();
    let replaced = allowed(&project);
    assert!(replaced.contains(&rule(&mount)), "{replaced:?}");
    assert!(replaced.contains(&own_write), "{replaced:?}");
    for directory in [&clone, &cache] {
        assert!(!replaced.contains(&rule(directory)), "{replaced:?}");
    }
    assert_eq!(
        serde_json::from_slice::<Vec<String>>(&std::fs::read(&staged_record).unwrap()).unwrap(),
        vec![rule(&mount)]
    );
    // A directory the person already granted themselves stays theirs: it is
    // never recorded, so a later launch without it keeps the rule.
    let granted = home.path().join("granted");
    let mut own: serde_json::Value =
        serde_json::from_slice(&std::fs::read(&project).unwrap()).unwrap();
    own["permissionGrants"]["permissionGrants"]["allow"]
        .as_array_mut()
        .unwrap()
        .push(rule(&granted).into());
    std::fs::write(&project, serde_json::to_vec(&own).unwrap()).unwrap();
    spec.additional_directories = vec![granted.clone(), mount.clone()];
    stage_antigravity_grants(&spec).unwrap();
    let both = allowed(&project);
    assert_eq!(
        both.iter().filter(|r| **r == rule(&granted)).count(),
        1,
        "{both:?}"
    );
    assert!(both.contains(&rule(&mount)), "{both:?}");
    assert_eq!(
        serde_json::from_slice::<Vec<String>>(&std::fs::read(&staged_record).unwrap()).unwrap(),
        vec![rule(&mount)]
    );
    spec.additional_directories = vec![mount.clone()];
    stage_antigravity_grants(&spec).unwrap();
    assert!(allowed(&project).contains(&rule(&granted)));
    // A launch with none leaves only the person's own write rules.
    spec.additional_directories.clear();
    stage_antigravity_grants(&spec).unwrap();
    let cleared = allowed(&project);
    assert!(cleared.contains(&own_write), "{cleared:?}");
    assert!(!cleared.iter().any(|r| r == &rule(&mount)), "{cleared:?}");
    // A rule recorded by a launch that crashed before it reached the project
    // file is still removed once it did.
    std::fs::write(&staged_record, serde_json::to_vec(&[rule(&clone)]).unwrap()).unwrap();
    let mut crashed: serde_json::Value =
        serde_json::from_slice(&std::fs::read(&project).unwrap()).unwrap();
    crashed["permissionGrants"]["permissionGrants"]["allow"]
        .as_array_mut()
        .unwrap()
        .push(rule(&clone).into());
    std::fs::write(&project, serde_json::to_vec(&crashed).unwrap()).unwrap();
    stage_antigravity_grants(&spec).unwrap();
    assert!(!allowed(&project).contains(&rule(&clone)));
    // A relative directory or the filesystem root fails visibly and changes
    // nothing, instead of granting writes below the wrong directory.
    let before = std::fs::read_to_string(&project).unwrap();
    for bad in [
        PathBuf::from("relative/directory"),
        home.path().ancestors().last().unwrap().to_path_buf(),
    ] {
        spec.additional_directories = vec![mount.clone(), bad.clone()];
        let error = stage_antigravity_grants(&spec).unwrap_err().to_string();
        assert!(error.contains("additional directory"), "{bad:?}: {error}");
        assert_eq!(std::fs::read_to_string(&project).unwrap(), before);
    }
}

#[test]
fn guardian_preapproves_trusted_gh_and_owned_mcp_on_every_session_open() {
    use agent_client_protocol::v1::schema::{PermissionOption, ToolCallUpdateFields};
    use mj_core::worker_launch::ReviewMcpServer;
    // A DSH permission request, titled and offering options as dsh-acp 0.2.0
    // does, and the option the worker selects for it without asking.
    let dsh_answer = |approvals: &OwnedMcpApprovals, title: &str| {
        let request = RequestPermissionRequest::new(
            "native",
            ToolCallUpdate::new("call", ToolCallUpdateFields::new().title(title)),
            vec![
                PermissionOption::new("allow_once", "Allow once", PermissionOptionKind::AllowOnce),
                PermissionOption::new(
                    "allow_always",
                    "Allow for this session",
                    PermissionOptionKind::AllowAlways,
                ),
                PermissionOption::new("reject_once", "Deny", PermissionOptionKind::RejectOnce),
            ],
        );
        approvals
            .response(&request)
            .map(|response| serde_json::to_value(response).unwrap()["outcome"]["optionId"].clone())
    };
    for harness in [HarnessKind::Codex, HarnessKind::Claude, HarnessKind::Dsh] {
        for policy in [
            ExecutionPolicy::ConfiguredApprovals,
            ExecutionPolicy::Unconstrained,
        ] {
            for role in [
                SubagentMcpRole::Parent,
                SubagentMcpRole::Orchestrator,
                SubagentMcpRole::MessageOnly,
                SubagentMcpRole::FetchOnly,
                SubagentMcpRole::Child,
            ] {
                let mut spec = reload_fallback_spec(harness);
                spec.execution_policy = policy;
                let mut socket = worker_socket(role);
                socket.review_tools = true;
                let oracle = role == SubagentMcpRole::Orchestrator;
                let orchestrators_enabled = role == SubagentMcpRole::Parent;
                socket.oracle = oracle;
                socket.orchestrators_enabled = orchestrators_enabled;
                spec.subagent_mcp_socket = Some(socket);
                spec.project_memory = Some(ProjectMemoryLaunchConfig {
                    history_socket: Some("/worker/history.sock".into()),
                    project_key: "project".into(),
                    root: "/memory".into(),
                    baseline_root: "/baseline".into(),
                    repository_roots: BTreeMap::new(),
                    mcp_delivery: ProjectMemoryMcpDelivery::Acp,
                });
                // The running executable can have a different canonical path.
                spec.command = "/canonical/worker/hel".into();
                spec.extra_mcp_servers = vec![
                    ReviewMcpServer {
                        name: "mj-tools".into(),
                        command: "tool-server".into(),
                        args: vec![],
                        env: BTreeMap::new(),
                    },
                    // A name resembling our namespace must not imply ownership.
                    ReviewMcpServer {
                        name: "mj-third-party".into(),
                        command: "analyzer".into(),
                        args: vec![],
                        env: BTreeMap::new(),
                    },
                ]
                .into_iter()
                .map(ReviewerMcpServer::new)
                .collect();
                let guardian = policy == ExecutionPolicy::ConfiguredApprovals;
                // The launch's review_tools flag, not the role, decides.
                let offers_review = true;
                for request in [
                    serde_json::to_value(new_session_request(
                        &spec,
                        &spec.additional_directories,
                        true,
                        None,
                    ))
                    .unwrap(),
                    serde_json::to_value(load_session_request(
                        &spec,
                        &spec.additional_directories,
                        SessionId::from("native"),
                        None,
                    ))
                    .unwrap(),
                    serde_json::to_value(resume_session_request(
                        &spec,
                        &spec.additional_directories,
                        SessionId::from("native"),
                        None,
                    ))
                    .unwrap(),
                ] {
                    let servers = request["mcpServers"].as_array().unwrap();
                    if harness != HarnessKind::Claude {
                        let delegation = servers
                            .iter()
                            .find(|server| server["name"] == "mj-agents")
                            .unwrap();
                        let args = delegation["args"].as_array().unwrap();
                        assert!(
                            !args
                                .iter()
                                .any(|arg| arg == "--review-gate" || arg == "--review-server"),
                            "{request}"
                        );
                        let review = servers.iter().find(|server| server["name"] == "mj-review");
                        assert_eq!(review.is_some(), offers_review, "{request}");
                        if let Some(review) = review {
                            let args: Vec<_> = review["args"]
                                .as_array()
                                .unwrap()
                                .iter()
                                .map(|arg| arg.as_str().unwrap())
                                .collect();
                            assert_eq!(&args[..2], ["worker", "subagent-mcp"]);
                            assert!(args.contains(&"--socket"));
                            assert!(args.contains(&harness.id()));
                            if matches!(
                                role,
                                SubagentMcpRole::Child
                                    | SubagentMcpRole::FetchOnly
                                    | SubagentMcpRole::Orchestrator
                            ) {
                                assert_eq!(
                                    args[args.len() - 3..],
                                    ["--review-server", "--role", role.id()]
                                );
                            } else {
                                assert_eq!(args.last(), Some(&"--review-server"));
                                assert!(!args.contains(&"--role"));
                            }
                        }
                    }
                    let owned_servers = 4 + usize::from(offers_review);
                    if harness == HarnessKind::Dsh {
                        // DSH has no approval setting to send; the worker
                        // answers its permission requests instead (below).
                        assert_eq!(servers.len(), owned_servers);
                        assert!(
                            servers.iter().all(|server| server.get("_meta").is_none()),
                            "{request}"
                        );
                        assert!(request.get("_meta").is_none(), "{request}");
                    } else if harness == HarnessKind::Codex {
                        assert_eq!(servers.len(), owned_servers);
                        for server in servers {
                            let expected = (guardian
                                && matches!(
                                    server["name"].as_str(),
                                    Some("mj-memory" | "mj-agents" | "mj-review")
                                ))
                            .then(|| serde_json::json!("approve"));
                            assert_eq!(
                                server.pointer("/_meta/codex/defaultToolsApprovalMode"),
                                expected.as_ref(),
                                "{request}"
                            );
                        }
                    } else {
                        assert_eq!(
                            servers.len(),
                            1,
                            "review and delegation connections remain in the staged profile"
                        );
                        let allowed = request.pointer("/_meta/claudeCode/options/allowedTools");
                        if guardian {
                            let mut expected =
                                vec!["Bash(gh:*)".to_owned(), "mcp__mj-memory__*".to_owned()];
                            expected.extend(
                                role.tool_names(oracle, orchestrators_enabled)
                                    .iter()
                                    .map(|tool| format!("mcp__mj-agents__{tool}")),
                            );
                            if offers_review {
                                expected.extend(
                                    ["request_review", "override_review", "set_baseline"]
                                        .map(|tool| format!("mcp__mj-review__{tool}")),
                                );
                            }
                            assert_eq!(allowed, Some(&serde_json::json!(expected)), "{request}");
                        } else {
                            assert!(
                                allowed.is_none(),
                                "yolo must not receive new allow rules: {request}"
                            );
                        }
                    }
                }
                if harness == HarnessKind::Dsh {
                    let approvals = OwnedMcpApprovals::for_launch(&spec);
                    let offers = |tool: &str| {
                        role.tool_names(oracle, orchestrators_enabled)
                            .contains(&tool)
                    };
                    for (title, owned) in [
                        ("mcp  mj-agents  spawn worker", offers("spawn_worker")),
                        ("mcp  mj-agents  spawn orchestrator", orchestrators_enabled),
                        ("mcp  mj-agents  ask oracle", oracle),
                        ("mcp  mj-agents  list agents", offers("list_agents")),
                        ("mcp  mj-agents  list targets", offers("list_targets")),
                        ("mcp  mj-review  request review", offers_review),
                        ("mcp  mj-review  override review", offers_review),
                        ("mcp  mj-review  set baseline", offers_review),
                        ("mcp  mj-review_  request review", false),
                        ("mcp  mj-agents  handback", offers("handback")),
                        ("mcp  mj-memory  read session abc123", true),
                        // A configured reviewer server is not Mjolnir's,
                        // whatever its name.
                        ("mcp  mj-tools  run", false),
                        ("mcp  mj-third-party  scan", false),
                        // `mj-agents_` only begins with an owned name.
                        ("mcp  mj-agents   spawn", false),
                        ("mcp  mj-agents  x  spawn", false),
                        ("mcp  mj-agents  spawn  x", false),
                        ("mcp  mj-agents  delete", false),
                        ("mcp  mj-memory  delete file x", false),
                        ("mcp  mj-agents  ", false),
                        ("Run rm -rf build", false),
                        ("write file mcp  mj-agents  spawn", false),
                    ] {
                        assert_eq!(
                            dsh_answer(&approvals, title),
                            (guardian && owned).then(|| serde_json::json!("allow_once")),
                            "{policy:?} {role}: {title}"
                        );
                    }
                }
                spec.subagent_mcp_socket = None;
                if harness == HarnessKind::Dsh {
                    // Without the socket this launch registers no delegation
                    // server, so nothing named after it is approved.
                    let approvals = OwnedMcpApprovals::for_launch(&spec);
                    assert_eq!(dsh_answer(&approvals, "mcp  mj-agents  spawn"), None);
                    assert_eq!(
                        dsh_answer(&approvals, "mcp  mj-review  request review"),
                        None
                    );
                    assert_eq!(
                        dsh_answer(&approvals, "mcp  mj-memory  search history").is_some(),
                        guardian
                    );
                }
                spec.extra_mcp_servers.clear();
                let without_memory = serde_json::to_value(new_session_request(
                    &spec,
                    &spec.additional_directories,
                    false,
                    None,
                ))
                .unwrap();
                assert!(without_memory["mcpServers"].as_array().unwrap().is_empty());
                // The `gh` approval is session-scoped, so it is sent even
                // when no owned server or history tool needs an allow entry.
                let expected = (harness == HarnessKind::Claude && guardian)
                    .then(|| serde_json::json!(["Bash(gh:*)"]));
                assert_eq!(
                    without_memory.pointer("/_meta/claudeCode/options/allowedTools"),
                    expected.as_ref(),
                    "{without_memory}"
                );
                spec.project_memory = None;
                let absent = serde_json::to_value(new_session_request(
                    &spec,
                    &spec.additional_directories,
                    true,
                    None,
                ))
                .unwrap();
                assert!(absent["mcpServers"].as_array().unwrap().is_empty());
                assert_eq!(
                    absent.pointer("/_meta/claudeCode/options/allowedTools"),
                    expected.as_ref(),
                    "{absent}"
                );
            }
        }
    }

    for policy in [
        ExecutionPolicy::ConfiguredApprovals,
        ExecutionPolicy::Unconstrained,
    ] {
        let mut spec = reload_fallback_spec(HarnessKind::Claude);
        spec.execution_policy = policy;
        spec.project_memory = None;
        spec.subagent_mcp_socket = None;
        spec.extra_mcp_servers.clear();
        for (method, request) in [
            (
                "session/new",
                serde_json::to_value(new_session_request(
                    &spec,
                    &spec.additional_directories,
                    true,
                    None,
                ))
                .unwrap(),
            ),
            (
                "session/load",
                serde_json::to_value(load_session_request(
                    &spec,
                    &spec.additional_directories,
                    SessionId::from("native"),
                    None,
                ))
                .unwrap(),
            ),
            (
                "session/resume",
                serde_json::to_value(resume_session_request(
                    &spec,
                    &spec.additional_directories,
                    SessionId::from("native"),
                    None,
                ))
                .unwrap(),
            ),
        ] {
            // The protocol's optional field is serialized only when nonempty;
            // no MCP servers is represented by either omission or an empty list.
            assert!(
                request
                    .get("mcpServers")
                    .is_none_or(|servers| servers.as_array().is_some_and(Vec::is_empty)),
                "{method} unexpectedly registered MCP servers: {request}"
            );
            let allowed = request.pointer("/_meta/claudeCode/options/allowedTools");
            if policy == ExecutionPolicy::ConfiguredApprovals {
                assert_eq!(
                    allowed,
                    Some(&serde_json::json!(["Bash(gh:*)"])),
                    "{method}: {request}"
                );
            } else {
                assert!(
                    allowed.is_none(),
                    "YOLO must not receive native allow rules for {method}: {request}"
                );
            }
        }
    }
}

/// A fake Codex bridge that titles a thread the way codex-acp 1.13.2 does:
/// from the text blocks of the prompt, joined with spaces
/// (`params.prompt.filter((b) => b.type === "text")` in its prompt handler,
/// which feeds both the fallback title and the title model). Any other block
/// is left out. It reports each prompt it receives, then the title, then one
/// agent message so the test knows the title has been handled.
async fn titling_codex_bridge(
    stream: tokio::io::DuplexStream,
    prompts: mpsc::UnboundedSender<serde_json::Value>,
) {
    use tokio::io::{AsyncBufReadExt, AsyncWriteExt, BufReader};

    let (read, mut write) = tokio::io::split(stream);
    let mut lines = BufReader::new(read).lines();
    while let Ok(Some(line)) = lines.next_line().await {
        let request: serde_json::Value =
            serde_json::from_str(&line).expect("fake adapter input is JSON-RPC");
        let Some(method) = request.get("method").and_then(serde_json::Value::as_str) else {
            continue;
        };
        let id = request
            .get("id")
            .cloned()
            .unwrap_or(serde_json::Value::Null);
        let messages = match method {
            "initialize" => vec![serde_json::json!({
                "jsonrpc": "2.0", "id": id, "result": {"protocolVersion": 1}
            })],
            "session/new" => vec![serde_json::json!({
                "jsonrpc": "2.0", "id": id, "result": {
                    "sessionId": "titled",
                    "modes": {
                        "currentModeId": "agent",
                        "availableModes": [{"id": "agent", "name": "Agent"}],
                    },
                }
            })],
            "session/prompt" => {
                let prompt = request["params"]["prompt"].clone();
                let title = prompt
                    .as_array()
                    .into_iter()
                    .flatten()
                    .filter(|block| block["type"] == "text")
                    .filter_map(|block| block["text"].as_str())
                    .collect::<Vec<_>>()
                    .join(" ");
                let _ = prompts.send(prompt);
                let mut messages = [
                    serde_json::json!({
                        "sessionUpdate": "session_info_update",
                        "title": title.trim(),
                    }),
                    serde_json::json!({
                        "sessionUpdate": "agent_message_chunk",
                        "content": {"type": "text", "text": "pong"},
                    }),
                ]
                .into_iter()
                .map(|update| {
                    serde_json::json!({
                        "jsonrpc": "2.0",
                        "method": "session/update",
                        "params": {"sessionId": "titled", "update": update},
                    })
                })
                .collect::<Vec<_>>();
                messages.push(serde_json::json!({
                    "jsonrpc": "2.0", "id": id, "result": {"stopReason": "end_turn"}
                }));
                messages
            }
            _ if !id.is_null() => vec![serde_json::json!({
                "jsonrpc": "2.0", "id": id, "result": {}
            })],
            _ => continue,
        };
        for message in messages {
            if write
                .write_all(format!("{message}\n").as_bytes())
                .await
                .is_err()
            {
                return;
            }
        }
    }
}

/// Drive a new Codex session through one prompt against
/// [`titling_codex_bridge`]. Returns the prompt the bridge received and the
/// titles the worker relayed.
async fn codex_session_titles(
    project_memory: Option<&Path>,
    prompt: Vec<ContentBlock>,
) -> (serde_json::Value, Vec<String>) {
    let (client_stream, bridge_stream) = tokio::io::duplex(64 * 1024);
    let (prompts_tx, mut prompts_rx) = mpsc::unbounded_channel();
    let bridge = mj_core::runtime::spawn(titling_codex_bridge(bridge_stream, prompts_tx));
    let (client_read, client_write) = tokio::io::split(client_stream);
    let transport = ByteStreams::new(client_write.compat_write(), client_read.compat());
    let (request_tx, mut request_rx) = mpsc::channel(4);
    let (event_tx, mut event_rx) = mpsc::channel(64);
    let mut spec = reload_fallback_spec(HarnessKind::Codex);
    spec.resume_session = None;
    spec.project_memory = project_memory.map(|root| ProjectMemoryLaunchConfig {
        history_socket: None,
        project_key: "abc".into(),
        root: root.join("memory"),
        baseline_root: root.join("baseline"),
        repository_roots: BTreeMap::new(),
        mcp_delivery: ProjectMemoryMcpDelivery::Acp,
    });
    let driver = mj_core::runtime::spawn(async move {
        drive(
            transport,
            spec,
            &mut request_rx,
            event_tx,
            Arc::new(Mutex::new(None)),
            false,
        )
        .await
    });
    request_tx
        .send(CommandRequest::Prompt {
            request_id: "first".into(),
            prompt,
        })
        .await
        .unwrap();

    let mut titles = Vec::new();
    loop {
        let Some(event) = tokio::time::timeout(Duration::from_secs(5), event_rx.recv())
            .await
            .expect("the runtime keeps reporting")
        else {
            panic!("the runtime stopped: {:?}", driver.await);
        };
        let RuntimeEvent::SessionUpdate { update } = event else {
            continue;
        };
        if update["sessionUpdate"] == "agent_message_chunk" {
            break;
        }
        if update["sessionUpdate"] == "session_info_update"
            && let Some(title) = update["title"].as_str()
        {
            titles.push(title.to_owned());
        }
    }
    let received = prompts_rx
        .recv()
        .await
        .expect("the bridge received the prompt");
    driver.abort();
    bridge.abort();
    (received, titles)
}

/// Launch finding I2-1: a new Codex session prompted "Reply with the single
/// word pong." was titled "Project memory instructions". codex-acp titles a
/// thread from the text blocks of its first prompt, and Mjolnir sent the
/// project memory as the first of them. The memory now travels as an embedded
/// resource: the model still reads all of it, and the title comes from the
/// user's words.
#[tokio::test]
async fn a_codex_session_given_project_memory_is_titled_from_the_users_prompt() {
    let temp = tempfile::tempdir().unwrap();
    let memory = mj_core::project_memory::startup_prompt_context(
        &mj_core::project_memory::ProjectMemoryStore::new(temp.path().join("memory")),
        &BTreeMap::new(),
    )
    .unwrap();
    let request = "Reply with the single word pong.";

    let (received, titles) = codex_session_titles(
        Some(temp.path()),
        vec![
            hidden_context_block(memory.clone()),
            ContentBlock::Text(TextContent::new(request)),
        ],
    )
    .await;

    assert_eq!(titles, [request]);
    assert_eq!(
        received,
        serde_json::json!([
            {
                "type": "resource",
                "resource": {
                    "uri": mj_core::relay::HIDDEN_PROMPT_CONTEXT_URI,
                    "text": memory,
                },
            },
            {"type": "text", "text": request},
        ])
    );
}

/// Only Codex receives the hidden context as a resource. Every other harness
/// gets the same text block as before; its bridge may not accept embedded
/// resources at all.
#[test]
fn only_codex_receives_hidden_context_as_a_resource() {
    let context = "<mj-project-memory>notes</mj-project-memory>";
    let user = ContentBlock::Text(TextContent::new("ship it"));
    let prompt = vec![hidden_context_block(context.into()), user.clone()];

    let codex = prompt_for_harness(HarnessKind::Codex, prompt.clone());
    assert!(matches!(&codex[0], ContentBlock::Resource(_)), "{codex:?}");
    assert_eq!(codex[1], user);
    for harness in [
        HarnessKind::Claude,
        HarnessKind::Grok,
        HarnessKind::Kimi,
        HarnessKind::Muse,
    ] {
        assert_eq!(
            prompt_for_harness(harness, prompt.clone()),
            vec![ContentBlock::Text(TextContent::new(context)), user.clone()],
            "{harness:?}"
        );
    }
    for harness in HarnessKind::ALL {
        assert_eq!(
            prompt_for_harness(harness, vec![user.clone()]),
            vec![user.clone()],
            "{harness:?}"
        );
    }
}

// Hard-won: c823ba502: metadata-only live terminal output was discarded before reaching the TUI.
#[test]
fn only_updates_for_tool_calls_created_on_the_live_connection_are_relayed() {
    let live_tool_calls = Mutex::new(BTreeSet::new());
    let metadata_only = SessionUpdate::ToolCallUpdate(
        ToolCallUpdate::new("old-tool", ToolCallUpdateFields::default()).meta(
            serde_json::Map::from_iter([(
                "terminal_output_delta".into(),
                serde_json::json!({"data": "replayed output"}),
            )]),
        ),
    );
    assert!(!session_update_is_relay_visible(
        &metadata_only,
        &live_tool_calls,
        "session-1"
    ));

    let delayed = SessionUpdate::ToolCallUpdate(ToolCallUpdate::new(
        "old-tool",
        ToolCallUpdateFields::new().title("updated"),
    ));
    assert!(!session_update_is_relay_visible(
        &delayed,
        &live_tool_calls,
        "session-1"
    ));

    let created = SessionUpdate::ToolCall(agent_client_protocol::v1::schema::ToolCall::new(
        "live-tool",
        "read",
    ));
    assert!(session_update_is_relay_visible(
        &created,
        &live_tool_calls,
        "session-1"
    ));
    let visible = SessionUpdate::ToolCallUpdate(ToolCallUpdate::new(
        "live-tool",
        ToolCallUpdateFields::new().title("updated"),
    ));
    assert!(session_update_is_relay_visible(
        &visible,
        &live_tool_calls,
        "session-1"
    ));

    for key in [
        "terminal_output",
        "terminal_output_delta",
        "terminal_exit",
        "private",
    ] {
        let update = SessionUpdate::ToolCallUpdate(
            ToolCallUpdate::new("live-tool", ToolCallUpdateFields::default()).meta(
                serde_json::Map::from_iter([(
                    key.into(),
                    serde_json::json!({
                        "terminal_id": "exec-1", "data": "command failed", "exit_code": 1
                    }),
                )]),
            ),
        );
        assert_eq!(
            session_update_is_relay_visible(&update, &live_tool_calls, "session-1"),
            key != "private"
        );
        assert!(!session_update_is_relay_visible(
            &metadata_only,
            &live_tool_calls,
            "session-1"
        ));
    }
}

/// Suppression follows the stored policy, including None without an MCP socket.
#[test]
fn native_delegation_follows_policy_independently_of_the_mcp_socket() {
    let mut spec = LaunchSpec {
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
        command: "/worker/mj".into(),
        args: Vec::new(),
        environment: BTreeMap::new(),
        cwd: "/workspace/app".into(),
        additional_directories: Vec::new(),
        extra_mcp_servers: Vec::new(),
        project_memory: None,
        resume_session: None,
        native_session_history: NativeSessionHistory::LoadBeforeReplace,
        accepted_config: Default::default(),
        initial_model: None,
        harness: HarnessKind::Claude,
        execution_policy: ExecutionPolicy::ConfiguredApprovals,
        discovery: false,
        approval_choices: Default::default(),
        acp_activity: AcpActivityClock::default(),
        step_clock: StepClock::default(),
        tools_in_flight: Default::default(),
        terminal_owner: None,
        turn_context: Default::default(),
        verdict: Some(crate::acp::VerdictSource::Disabled),
        stall_policy: None,
    };

    for harness in [HarnessKind::Claude, HarnessKind::Codex] {
        spec.harness = harness;

        spec.subagent_policy = mj_core::subagent::SubagentPolicy::Native;
        spec.subagent_mcp_socket = None;
        let meta = serde_json::Value::Object(session_request_meta(&spec, true, false).unwrap());
        assert!(
            meta.pointer("/claudeCode/options/disallowedTools")
                .is_none(),
            "{harness:?} without a socket must keep its native tools: {meta}"
        );
        assert!(
            meta.pointer("/codex/options/disallowedTools").is_none(),
            "{harness:?} without a socket must keep its native tools: {meta}"
        );

        spec.subagent_policy = mj_core::subagent::SubagentPolicy::Mjolnir {
            orchestrators: false,
            straightforward: None,
            subtle: None,
        };
        spec.subagent_mcp_socket = Some(worker_socket(SubagentMcpRole::Parent));
        let meta = serde_json::Value::Object(session_request_meta(&spec, true, false).unwrap());
        let hidden = match harness {
            HarnessKind::Claude => meta.pointer("/claudeCode/options/disallowedTools"),
            _ => meta.pointer("/codex/options/disallowedTools"),
        };
        let expected = match harness {
            HarnessKind::Claude => {
                serde_json::json!(["Agent", "Task", "ListAgents", "SendMessage", "Workflow"])
            }
            _ => serde_json::json!(["spawn_agent"]),
        };
        assert_eq!(hidden, Some(&expected), "{harness:?}: {meta}");
        for policy in [
            mj_core::subagent::SubagentPolicy::None,
            mj_core::subagent::SubagentPolicy::Mjolnir {
                orchestrators: false,
                straightforward: None,
                subtle: None,
            },
        ] {
            spec.subagent_policy = policy;
            spec.subagent_mcp_socket = None;
            let meta = serde_json::Value::Object(session_request_meta(&spec, true, false).unwrap());
            let path = if harness == HarnessKind::Claude {
                "/claudeCode/options/disallowedTools"
            } else {
                "/codex/options/disallowedTools"
            };
            assert_eq!(meta.pointer(path), Some(&expected));
            assert!(extra_mcp(&spec).is_empty());
        }
    }
}

#[test]
fn project_history_mcp_and_non_claude_file_memory_are_delivered() {
    let mut spec = LaunchSpec {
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
        command: "/worker/hel".into(),
        args: Vec::new(),
        environment: BTreeMap::new(),
        cwd: "/workspace/app".into(),
        additional_directories: vec![
            "/workspace/api".into(),
            "/profile/projects/abc/memory".into(),
        ],
        extra_mcp_servers: Vec::new(),
        project_memory: Some(ProjectMemoryLaunchConfig {
            history_socket: None,
            project_key: "abc".into(),
            root: "/profile/projects/abc/memory".into(),
            baseline_root: "/profile/projects/abc/.hel-memory-baseline".into(),
            repository_roots: BTreeMap::from([
                ("app".into(), "/workspace/app".into()),
                ("api".into(), "/workspace/api".into()),
            ]),
            mcp_delivery: ProjectMemoryMcpDelivery::Acp,
        }),
        resume_session: None,
        native_session_history: NativeSessionHistory::LoadBeforeReplace,
        accepted_config: Default::default(),
        initial_model: None,
        harness: HarnessKind::Codex,
        execution_policy: ExecutionPolicy::ConfiguredApprovals,
        discovery: false,
        approval_choices: Default::default(),
        acp_activity: AcpActivityClock::default(),
        step_clock: crate::acp::StepClock::default(),
        tools_in_flight: Default::default(),
        terminal_owner: None,
        turn_context: Default::default(),
        verdict: Some(crate::acp::VerdictSource::Disabled),
        stall_policy: None,
    };
    let servers = project_history_mcp(&spec);
    let [McpServer::Stdio(server)] = servers.as_slice() else {
        panic!("non-Claude sessions receive exactly one memory MCP server");
    };
    assert_eq!(server.name, "mj-memory");
    assert_eq!(server.command, Path::new("/worker/hel"));
    assert_eq!(server.args, ["worker", "memory-mcp"]);
    let request = serde_json::to_value(new_session_request(
        &spec,
        &spec.additional_directories,
        true,
        None,
    ))
    .unwrap();
    assert_eq!(
        request["additionalDirectories"],
        serde_json::json!(["/workspace/api", "/profile/projects/abc/memory"])
    );
    assert!(
        !server
            .args
            .iter()
            .any(|argument| argument.contains("store")),
        "the model-facing service must not expose store selection"
    );

    spec.project_memory.as_mut().unwrap().mcp_delivery = ProjectMemoryMcpDelivery::HarnessProfile;
    assert!(project_history_mcp(&spec).is_empty());
    spec.project_memory.as_mut().unwrap().mcp_delivery = ProjectMemoryMcpDelivery::Acp;

    let mut claude = spec;
    claude.harness = HarnessKind::Claude;
    assert!(project_history_mcp(&claude).is_empty());
    claude.project_memory.as_mut().unwrap().history_socket = Some("/worker/control.sock".into());
    let servers = project_history_mcp(&claude);
    let [McpServer::Stdio(server)] = servers.as_slice() else {
        panic!("Claude receives history tools");
    };
    assert!(!server.args.contains(&"--root".into()));
    assert!(server.args.contains(&"/worker/control.sock".into()));
    claude.harness = HarnessKind::Codex;
    let servers = project_history_mcp(&claude);
    let [McpServer::Stdio(server)] = servers.as_slice() else {
        panic!("Codex receives history");
    };
    assert!(!server.args.contains(&"--root".into()));
    claude.harness = HarnessKind::Muse;
    let servers = project_history_mcp(&claude);
    let [McpServer::Stdio(server)] = servers.as_slice() else {
        panic!("Muse receives history");
    };
    assert!(!server.args.contains(&"--root".into()));
}

fn worker_socket(role: SubagentMcpRole) -> SubagentMcpSocket {
    SubagentMcpSocket {
        path: "/worker/subagents.sock".into(),
        role,
        oracle: false,
        orchestrators_enabled: false,
        subtle_subagents: true,
        review_tools: false,
        profile_registration: false,
    }
}

/// Children retain handback while native delegation is disabled.
#[test]
fn a_child_socket_serves_handback_and_hides_native_tools() {
    let mut spec = LaunchSpec {
        operator_away: Default::default(),
        imported_logins: None,
        login_identity: Default::default(),
        bridge_spec_path: None,
        subagent_policy: mj_core::subagent::SubagentPolicy::None,
        managed_subagent: false,
        instruction_role: None,
        subagent_mcp_socket: Some(worker_socket(SubagentMcpRole::Child)),
        util_mcp_socket: None,
        clear_context_request: None,
        context_restore: None,
        goal_recovery: Default::default(),
        command: "codex-acp".into(),
        args: Vec::new(),
        environment: BTreeMap::new(),
        cwd: "/workspace/app".into(),
        additional_directories: Vec::new(),
        extra_mcp_servers: Vec::new(),
        project_memory: None,
        resume_session: None,
        native_session_history: NativeSessionHistory::LoadBeforeReplace,
        accepted_config: Default::default(),
        initial_model: None,
        harness: HarnessKind::Codex,
        execution_policy: ExecutionPolicy::ConfiguredApprovals,
        discovery: false,
        approval_choices: Default::default(),
        acp_activity: AcpActivityClock::default(),
        step_clock: StepClock::default(),
        tools_in_flight: Default::default(),
        terminal_owner: None,
        turn_context: Default::default(),
        verdict: None,
        stall_policy: None,
    };
    for harness in [HarnessKind::Claude, HarnessKind::Codex] {
        spec.harness = harness;
        let meta =
            serde_json::Value::Object(session_request_meta(&spec, true, false).unwrap_or_default());
        let (pointer, expected) = match harness {
            HarnessKind::Claude => (
                "/claudeCode/options/disallowedTools",
                serde_json::json!(["Agent", "Task", "ListAgents", "SendMessage", "Workflow"]),
            ),
            _ => (
                "/codex/options/disallowedTools",
                serde_json::json!(["spawn_agent"]),
            ),
        };
        assert_eq!(meta.pointer(pointer), Some(&expected));
    }
    spec.harness = HarnessKind::Codex;
    let servers = extra_mcp(&spec);
    let [McpServer::Stdio(server)] = servers.as_slice() else {
        panic!("a Codex child receives the Mjolnir sub-agent MCP server");
    };
    assert_eq!(server.name, "mj-agents");
    assert_eq!(
        server.args.iter().rev().take(2).collect::<Vec<_>>(),
        ["child", "--role"]
    );
}

// Hard-won: a02d1c6: child task updates must not become warning rows in the parent transcript.
#[tokio::test]
async fn air_tasks_from_root_and_child_sessions_stop_through_the_owning_adapter() {
    use mj_core::acp::AirTaskUpdate;
    use tokio::io::{AsyncBufReadExt, AsyncWriteExt, BufReader};
    for harness in [HarnessKind::Codex, HarnessKind::Claude] {
        let (client_stream, bridge_stream) = tokio::io::duplex(64 * 1024);
        let bridge = mj_core::runtime::spawn(async move {
            let (read, mut write) = tokio::io::split(bridge_stream);
            let mut lines = BufReader::new(read).lines();
            while let Some(line) = lines.next_line().await.unwrap() {
                let request: serde_json::Value = serde_json::from_str(&line).unwrap();
                let Some(method) = request["method"].as_str() else {
                    continue;
                };
                let mut updates = Vec::new();
                let result = match method {
                    "initialize" => serde_json::json!({"protocolVersion":1}),
                    "session/new" => {
                        updates.push(("scripted", serde_json::json!({"sessionUpdate":"subagent_spawned", "subagentSessionId":"child", "name":"review", "task":"review source", "capabilities":{}})));
                        for owner in ["scripted", "child"] {
                            let id = if owner == "child" && harness == HarnessKind::Codex {
                                "child:task"
                            } else {
                                "task"
                            };
                            let mut spawn = serde_json::json!({"sessionUpdate":"async_task_spawned", "asyncTaskId":id, "name":"sleep 600", "taskType":"shell", "showInTranscript":false, "canStop":true});
                            if harness == HarnessKind::Claude {
                                spawn["description"] = serde_json::json!("Background sleeper");
                            }
                            updates.push((owner, spawn));
                            updates.push((owner, serde_json::json!({"sessionUpdate":"async_task_progress", "asyncTaskId":id, "description":format!("{owner} sleeper")})));
                            updates.push((owner, serde_json::json!({"sessionUpdate":"async_task_state_update", "asyncTaskId":id, "state":"paused"})));
                        }
                        updates.push(("scripted", serde_json::json!({"sessionUpdate":"async_task_spawned", "asyncTaskId":"turn", "name":"autonomous turn", "taskType":"turn", "canStop":true})));
                        updates.push(("scripted", serde_json::json!({"sessionUpdate":"async_task_state_update", "asyncTaskId":"turn", "state":"completed"})));
                        serde_json::json!({"sessionId":"scripted", "modes":{"currentModeId":"default", "availableModes":[{"id":"default", "name":"Default"},{"id":"auto", "name":"Auto"},{"id":"agent", "name":"Agent"}]}})
                    }
                    "session/set_mode" => serde_json::json!({}),
                    "_session/async_task/stop" => {
                        let owner = request["params"]["sessionId"].as_str().unwrap();
                        let task = request["params"]["asyncTaskId"].as_str().unwrap();
                        assert!(matches!(owner, "scripted" | "child"));
                        assert_eq!(
                            task,
                            if owner == "child" && harness == HarnessKind::Codex {
                                "child:task"
                            } else {
                                "task"
                            }
                        );
                        let update = serde_json::json!({"jsonrpc":"2.0", "method":"session/update", "params":{"sessionId":owner, "update":{"sessionUpdate":"async_task_state_update", "asyncTaskId":task, "state":"stopped"}}});
                        write
                            .write_all(format!("{update}\n").as_bytes())
                            .await
                            .unwrap();
                        serde_json::json!({"stopped":true})
                    }
                    _ => continue,
                };
                for (owner, update) in updates {
                    let notification = serde_json::json!({"jsonrpc":"2.0", "method":"session/update", "params":{"sessionId":owner,"update":update}});
                    write
                        .write_all(format!("{notification}\n").as_bytes())
                        .await
                        .unwrap();
                }
                let response =
                    serde_json::json!({"jsonrpc":"2.0", "id":request["id"], "result":result});
                write
                    .write_all(format!("{response}\n").as_bytes())
                    .await
                    .unwrap();
            }
        });
        let (client_read, client_write) = tokio::io::split(client_stream);
        let transport = ByteStreams::new(client_write.compat_write(), client_read.compat());
        let (request_tx, mut request_rx) = mpsc::channel(4);
        let (event_tx, mut event_rx) = mpsc::channel(32);
        let step_clock = StepClock::default();
        let observed_step_clock = step_clock.clone();
        let spec = LaunchSpec {
            operator_away: Default::default(),
            imported_logins: None,
            login_identity: Default::default(),
            bridge_spec_path: None,
            tools_in_flight: Default::default(),
            terminal_owner: None,
            turn_context: Default::default(),
            verdict: Some(crate::acp::VerdictSource::Disabled),
            stall_policy: None,
            subagent_policy: mj_core::subagent::SubagentPolicy::Native,
            managed_subagent: false,
            instruction_role: None,
            subagent_mcp_socket: None,
            util_mcp_socket: None,
            clear_context_request: None,
            context_restore: None,
            goal_recovery: Default::default(),
            command: "scripted".into(),
            args: Vec::new(),
            environment: BTreeMap::new(),
            cwd: std::env::current_dir().unwrap(),
            additional_directories: Vec::new(),
            extra_mcp_servers: Vec::new(),
            project_memory: None,
            resume_session: None,
            native_session_history: NativeSessionHistory::LoadBeforeReplace,
            accepted_config: Default::default(),
            initial_model: None,
            harness,
            execution_policy: ExecutionPolicy::ConfiguredApprovals,
            discovery: false,
            approval_choices: Default::default(),
            acp_activity: AcpActivityClock::default(),
            step_clock,
        };
        let driver = mj_core::runtime::spawn(async move {
            drive(
                transport,
                spec,
                &mut request_rx,
                event_tx,
                Arc::new(Mutex::new(None)),
                false,
            )
            .await
        });
        let root = tempfile::tempdir().unwrap();
        let mut relay = crate::relay::DurableRelay::open(root.path(), "air-test", "test").unwrap();
        relay.set_background_work_policy(crate::relay::BackgroundWorkPolicy::AirTasks);
        relay.set_harness_turn_policy(if harness == HarnessKind::Claude {
            crate::relay::HarnessTurnPolicy::ClaudeAdapter
        } else {
            crate::relay::HarnessTurnPolicy::CodexAdapter
        });
        let mut paused = 0;
        while paused < 2 {
            let event = tokio::time::timeout(Duration::from_secs(5), event_rx.recv())
                .await
                .unwrap()
                .unwrap();
            match event {
                RuntimeEvent::AirTaskChanged { session_id, update } => {
                    if matches!(&update, AirTaskUpdate::Spawned { .. }) {
                        let AirTaskUpdate::Spawned { description, .. } = &update else {
                            unreachable!()
                        };
                        assert_eq!(
                            description,
                            if harness == HarnessKind::Claude {
                                "Background sleeper"
                            } else {
                                "sleep 600"
                            }
                        );
                    }
                    if matches!(
                        &update,
                        AirTaskUpdate::Changed {
                            description: None,
                            ..
                        }
                    ) {
                        paused += 1;
                    }
                    relay.air_task_changed(session_id, update).unwrap();
                }
                RuntimeEvent::Warning { message } => {
                    assert!(!message.contains("async_task"), "{message}")
                }
                _ => {}
            }
        }
        assert_eq!(observed_step_clock.started_at_ms(), None);
        let commands = relay.operational_state().background_commands;
        assert_eq!(commands.len(), 2);
        for command in commands {
            assert!(command.can_stop);
            assert!(command.command.ends_with(" sleeper"));
            let target = relay.background_task_stop_target(&command.id).unwrap();
            let (resolved, resolution) = oneshot::channel();
            request_tx
                .send(CommandRequest::StopBackgroundTask { target, resolved })
                .await
                .unwrap();
            tokio::time::timeout(Duration::from_secs(5), resolution)
                .await
                .unwrap()
                .unwrap()
                .unwrap();
            loop {
                let event = tokio::time::timeout(Duration::from_secs(5), event_rx.recv())
                    .await
                    .unwrap()
                    .unwrap();
                match event {
                    RuntimeEvent::AirTaskChanged { session_id, update } => {
                        let finished = matches!(update, AirTaskUpdate::Finished { .. });
                        relay.air_task_changed(session_id, update).unwrap();
                        if finished
                            && relay
                                .operational_state()
                                .background_commands
                                .iter()
                                .all(|entry| entry.id != command.id)
                        {
                            break;
                        }
                    }
                    RuntimeEvent::Warning { message } => {
                        assert!(!message.contains("async_task"), "{message}")
                    }
                    _ => {}
                }
            }
        }
        assert!(relay.operational_state().background_commands.is_empty());
        assert!(relay.activity_facts().task_settled_at_ms.is_none());
        drop(request_tx);
        tokio::time::timeout(Duration::from_secs(5), driver)
            .await
            .unwrap()
            .unwrap()
            .unwrap();
        bridge.abort();
    }
}

#[test]
fn unconstrained_permission_prefers_a_one_time_allow_and_never_cancels() {
    use agent_client_protocol::v1::schema::{
        PermissionOption, ToolCallUpdate, ToolCallUpdateFields,
    };

    let request = RequestPermissionRequest::new(
        "session-1",
        ToolCallUpdate::new("tool-1", ToolCallUpdateFields::new().title("Run command")),
        vec![
            PermissionOption::new("abort", "Abort", PermissionOptionKind::RejectOnce),
            PermissionOption::new("always", "Always allow", PermissionOptionKind::AllowAlways),
            PermissionOption::new("allow_once", "Allow once", PermissionOptionKind::AllowOnce),
        ],
    );

    let response = allow_permission_response(&request).unwrap();
    assert_eq!(
        serde_json::to_value(response).unwrap()["outcome"]["optionId"],
        "allow_once"
    );

    let rejected_only = RequestPermissionRequest::new(
        "session-1",
        ToolCallUpdate::new("tool-2", ToolCallUpdateFields::default()),
        vec![PermissionOption::new(
            "abort",
            "Abort",
            PermissionOptionKind::RejectOnce,
        )],
    );
    assert!(allow_permission_response(&rejected_only).is_none());
}

#[tokio::test]
async fn runtime_event_delivery_waits_for_bounded_channel_capacity() {
    let (events_tx, mut events_rx) = mpsc::channel(1);
    emit_runtime_event(
        &events_tx.clone().into(),
        RuntimeEvent::Warning {
            message: "first".into(),
        },
    )
    .await
    .unwrap();

    let blocked_tx = events_tx.clone();
    let blocked = mj_core::runtime::spawn(async move {
        emit_runtime_event(
            &blocked_tx.into(),
            RuntimeEvent::Warning {
                message: "second".into(),
            },
        )
        .await
    });
    tokio::task::yield_now().await;
    assert!(
        !blocked.is_finished(),
        "event producer bypassed bounded-channel backpressure"
    );

    assert!(matches!(
        events_rx.recv().await,
        Some(RuntimeEvent::Warning { message }) if message == "first"
    ));
    blocked.await.unwrap().unwrap();
    assert!(matches!(
        events_rx.recv().await,
        Some(RuntimeEvent::Warning { message }) if message == "second"
    ));
}

/// Launch finding J-25: a Codex quota error showed in the system row as
/// `warning: prompt failed: Internal error: { "message": ..., "codexErrorInfo":
/// "usageLimitExceeded" }`. The warning is the provider's sentence on one
/// line, and the turn ends as a quota stop, as Kimi's limit already does.
// Hard-won: cd2f1b6: Codex quota limits surfaced as raw JSON and repeated the same warning.
#[test]
fn a_codex_usage_limit_ends_as_a_quota_stop_with_a_readable_warning() {
    let error = agent_client_protocol::Error::internal_error().data(serde_json::json!({
        "message": "You’ve hit your usage limit. Visit https://chatgpt.com/codex/settings/usage to purchase more credits\nor try again at Sep 29th, 2026 10:20 PM.",
        "codexErrorInfo": "usageLimitExceeded"
    }));
    let diagnostic = mj_core::diagnostic::TurnDiagnostic::from_acp(&error);
    let (stop_reason, warning) = prompt_error_outcome(HarnessKind::Codex, &error, &diagnostic, "");
    assert_eq!(stop_reason, mj_core::diagnostic::QUOTA_STOP_REASON);
    assert_eq!(
        warning.as_deref(),
        Some(
            "prompt failed: You’ve hit your usage limit. Visit https://chatgpt.com/codex/settings/usage to purchase more credits or try again at Sep 29th, 2026 10:20 PM."
        )
    );

    // Claude JSON-RPC errors use the same trusted provider diagnostic.
    let claude = agent_client_protocol::Error::internal_error().data(serde_json::json!({
        "message": "Your usage limit has been reached", "code": "usage_limit"
    }));
    let (stop_reason, _) = prompt_error_outcome(
        HarnessKind::Claude,
        &claude,
        &mj_core::diagnostic::TurnDiagnostic::from_acp(&claude),
        "",
    );
    assert_eq!(stop_reason, mj_core::diagnostic::QUOTA_STOP_REASON);

    // Another Codex error names its kind when it has no sentence of its own.
    let bare = agent_client_protocol::Error::internal_error()
        .data(serde_json::json!({"codexErrorInfo": "responseStreamDisconnected"}));
    let (stop_reason, warning) = prompt_error_outcome(
        HarnessKind::Codex,
        &bare,
        &mj_core::diagnostic::TurnDiagnostic::from_acp(&bare),
        "",
    );
    assert_eq!(stop_reason, PROMPT_ERROR_STOP_REASON);
    assert_eq!(
        warning.as_deref(),
        Some("prompt failed: Internal error (responseStreamDisconnected)")
    );

    // An error whose data carries an authentication code keeps its text:
    // credential sync reads that code from the warning.
    let auth = agent_client_protocol::Error::internal_error().data(serde_json::json!({
        "message": "Request failed", "type": "authentication_error"
    }));
    let (_, warning) = prompt_error_outcome(
        HarnessKind::Claude,
        &auth,
        &mj_core::diagnostic::TurnDiagnostic::from_acp(&auth),
        "Request failed",
    );
    let warning = warning.expect("a warning that carries an auth code is never left out");
    assert!(
        mj_core::credentials::auth_failure_signature(HarnessKind::Claude, &warning),
        "{warning}"
    );
}

#[test]
fn an_auth_required_prompt_failure_carries_the_credential_marker() {
    let auth = prompt_failure_warning(
        HarnessKind::Claude,
        &agent_client_protocol::Error::auth_required(),
    );
    assert!(auth.contains("prompt failed"), "{auth}");
    assert!(mj_core::credentials::auth_failure_signature(
        HarnessKind::Claude,
        &auth
    ));

    let other = prompt_failure_warning(
        HarnessKind::Claude,
        &agent_client_protocol::Error::internal_error(),
    );
    assert!(other.contains("prompt failed"), "{other}");
    assert!(!mj_core::credentials::auth_failure_signature(
        HarnessKind::Claude,
        &other
    ));
}

/// R4-7: Kimi fails a prompt past its weekly limit with ACP `auth_required`
/// and a 403 usage-limit message (`cli/1136-11-prompt.txt`). The turn ended
/// as QuotaLimit, but the conversation said "prompt failed (ACP
/// auth_required)", which also reads as a sign-in failure.
// Hard-won: 88ef8fc: Kimi weekly quota errors were labeled authentication failures and suggested re-login.
#[test]
fn a_usage_limit_sent_as_auth_required_is_labelled_a_usage_limit() {
    let mut error = agent_client_protocol::Error::auth_required();
    error.message = "Authentication required: 403 You've reached your weekly (7-day) usage \
        limit. Your quota will reset when the current 7-day window ends. To continue now, \
        purchase extra usage or upgrade your plan: \
        https://www.kimi.com/membership/subscription?tab=quota"
        .into();
    let label = prompt_failure_warning(HarnessKind::Kimi, &error);
    assert!(
        label.starts_with("prompt failed (usage limit reached): Authentication required: 403"),
        "{label}"
    );
    assert!(
        !mj_core::credentials::auth_failure_signature(HarnessKind::Kimi, &label),
        "a usage limit is not a sign-in failure: {label}"
    );
}

// Hard-won: a1d7b48: Compaction failures were reported as finished turns, causing clients to resend unproductive prompts.
#[test]
fn only_a_finished_turn_that_produced_nothing_counts_as_unanswered() {
    assert!(prompt_returned_without_updates(&StopReason::EndTurn, 7, 7));
    assert!(!prompt_returned_without_updates(&StopReason::EndTurn, 7, 8));
    assert!(!prompt_returned_without_updates(
        &StopReason::Cancelled,
        7,
        7
    ));
    // A turn that ended for a reason of its own already reports that reason.
    // Relabelling it "unanswered" would hide why it really ended.
    for stop_reason in [
        StopReason::MaxTokens,
        StopReason::MaxTurnRequests,
        StopReason::Refusal,
    ] {
        assert!(
            !prompt_returned_without_updates(&stop_reason, 7, 7),
            "{stop_reason:?} must keep its own stop reason"
        );
    }
}

/// Answers `initialize` and `session/new`, then fails the first
/// `session/prompt` with a JSON-RPC error and completes the second.
async fn scripted_bridge(
    stream: tokio::io::DuplexStream,
    login_path: PathBuf,
    login_identity: ClaudeLoginIdentity,
) -> usize {
    use tokio::io::{AsyncBufReadExt, AsyncWriteExt, BufReader};

    let (read, mut write) = tokio::io::split(stream);
    let mut lines = BufReader::new(read).lines();
    let mut prompts = 0_usize;
    while let Some(line) = lines.next_line().await.expect("read scripted bridge input") {
        let request: serde_json::Value =
            serde_json::from_str(&line).expect("bridge input must be JSON-RPC");
        let Some(method) = request.get("method").and_then(serde_json::Value::as_str) else {
            continue;
        };
        let id = request
            .get("id")
            .cloned()
            .unwrap_or(serde_json::Value::Null);
        let response = match method {
            "initialize" => {
                serde_json::json!({"jsonrpc": "2.0", "id": id, "result": {"protocolVersion": 1}})
            }
            "session/new" => serde_json::json!({
                "jsonrpc": "2.0", "id": id,
                "result": {"sessionId": "scripted", "modes": {
                    "currentModeId": "default",
                    "availableModes": [{"id": "default", "name": "Default"}, {"id": "auto", "name": "Auto"}]
                }}
            }),
            "session/set_mode" => {
                serde_json::json!({"jsonrpc": "2.0", "id": id, "result": {}})
            }
            "session/prompt" => {
                prompts += 1;
                if prompts == 1 {
                    // Delivery precedes failure: the diagnostic must retain
                    // the login from before this prompt, not reread this one.
                    std::fs::write(
                        &login_path,
                        br#"{"claudeAiOauth":{"accessToken":"new-access","expiresAt":2000}}"#,
                    )
                    .unwrap();
                    login_identity.installed(Some(mj_core::credentials::credential_fingerprint(
                        b"new-access",
                    )));
                    serde_json::json!({
                        "jsonrpc": "2.0",
                        "id": id,
                        "error": {"code": -32000, "message": "Authentication required"},
                    })
                } else {
                    if prompts == 3 {
                        let update = serde_json::json!({
                            "jsonrpc": "2.0",
                            "method": "session/update",
                            "params": {
                                "sessionId": "scripted",
                                "update": {
                                    "sessionUpdate": "agent_message_chunk",
                                    "content": {"type": "text", "text": "answer"}
                                }
                            }
                        });
                        write
                            .write_all(format!("{update}\n").as_bytes())
                            .await
                            .expect("write scripted session update");
                    }
                    serde_json::json!({"jsonrpc": "2.0", "id": id, "result": {"stopReason": "end_turn", "usage": {"totalTokens": 30, "inputTokens": 20, "outputTokens": 10}}})
                }
            }
            _ => continue,
        };
        if write
            .write_all(format!("{response}\n").as_bytes())
            .await
            .is_err()
        {
            break;
        }
    }
    prompts
}

/// Answers `initialize` and `session/new`, then — while the prompt is in
/// flight — sends the client an ext request and publishes the answer as
/// soon as it arrives, so a silent client shows up as a timeout.
async fn ext_request_bridge(
    stream: tokio::io::DuplexStream,
    method: &'static str,
    answered: tokio::sync::oneshot::Sender<serde_json::Value>,
) {
    use tokio::io::{AsyncBufReadExt, AsyncWriteExt, BufReader};

    let (read, mut write) = tokio::io::split(stream);
    let mut lines = BufReader::new(read).lines();
    let mut answered = Some(answered);
    while let Some(line) = lines.next_line().await.expect("read bridge input") {
        let message: serde_json::Value =
            serde_json::from_str(&line).expect("bridge input must be JSON-RPC");
        if message.get("id").and_then(serde_json::Value::as_str) == Some("ext-1") {
            if let Some(answered) = answered.take() {
                let _ = answered.send(message);
            }
            continue;
        }
        let Some(request_method) = message.get("method").and_then(serde_json::Value::as_str) else {
            continue;
        };
        let id = message
            .get("id")
            .cloned()
            .unwrap_or(serde_json::Value::Null);
        let response = match request_method {
            "initialize" => {
                serde_json::json!({"jsonrpc": "2.0", "id": id, "result": {"protocolVersion": 1}})
            }
            "session/new" => {
                serde_json::json!({"jsonrpc": "2.0", "id": id, "result": {"sessionId": "scripted"}})
            }
            // Ask the client to leave plan mode without answering the
            // prompt: the turn only ends once the client replies, which is
            // exactly the hang this guards against.
            "session/prompt" => serde_json::json!({
                "jsonrpc": "2.0",
                "id": "ext-1",
                "method": method,
                "params": {
                    "sessionId": "scripted",
                    "toolCallId": "call-1",
                    "planContent": "1. do the thing",
                },
            }),
            _ => continue,
        };
        if write
            .write_all(format!("{response}\n").as_bytes())
            .await
            .is_err()
        {
            break;
        }
    }
}

async fn answer_to_ext_request(
    method: &'static str,
    execution_policy: ExecutionPolicy,
) -> serde_json::Value {
    let (client_stream, bridge_stream) = tokio::io::duplex(64 * 1024);
    let (answered_tx, answered_rx) = tokio::sync::oneshot::channel();
    let bridge = mj_core::runtime::spawn(ext_request_bridge(bridge_stream, method, answered_tx));
    let (client_read, client_write) = tokio::io::split(client_stream);
    let transport = ByteStreams::new(client_write.compat_write(), client_read.compat());

    let (request_tx, mut request_rx) = mpsc::channel(4);
    let (event_tx, mut event_rx) = mpsc::channel(64);
    // Drain events so a full channel can never be mistaken for silence.
    let events = mj_core::runtime::spawn(async move { while event_rx.recv().await.is_some() {} });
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
        command: "scripted".into(),
        args: Vec::new(),
        environment: BTreeMap::new(),
        cwd: std::env::current_dir().unwrap(),
        additional_directories: Vec::new(),
        extra_mcp_servers: Vec::new(),
        project_memory: None,
        resume_session: None,
        native_session_history: NativeSessionHistory::LoadBeforeReplace,
        accepted_config: Default::default(),
        initial_model: None,
        harness: HarnessKind::Grok,
        execution_policy,
        discovery: false,
        approval_choices: Default::default(),
        acp_activity: AcpActivityClock::default(),
        step_clock: crate::acp::StepClock::default(),
        tools_in_flight: Default::default(),
        terminal_owner: None,
        turn_context: Default::default(),
        verdict: Some(crate::acp::VerdictSource::Disabled),
        stall_policy: None,
    };
    let driver = mj_core::runtime::spawn(async move {
        drive(
            transport,
            spec,
            &mut request_rx,
            event_tx,
            Arc::new(Mutex::new(None)),
            false,
        )
        .await
    });
    request_tx
        .send(CommandRequest::Prompt {
            request_id: "first".into(),
            prompt: vec![ContentBlock::Text(TextContent::new("plan it"))],
        })
        .await
        .unwrap();

    let answer = tokio::time::timeout(std::time::Duration::from_secs(5), answered_rx)
        .await
        .expect("Hel must answer every incoming request instead of leaving the agent waiting")
        .expect("the bridge must publish the answer");

    drop(request_tx);
    let _ = tokio::time::timeout(std::time::Duration::from_secs(5), driver).await;
    bridge.abort();
    events.abort();
    answer
}

fn architecture_form() -> serde_json::Value {
    serde_json::json!({
        "jsonrpc": "2.0",
        "id": "ask-1",
        "method": "elicitation/create",
        "params": {
            "sessionId": "scripted",
            "toolCallId": "question-tool",
            "mode": "form",
            "message": "Choose an architecture",
            "requestedSchema": {
                "type": "object",
                "required": ["architecture"],
                "properties": {
                    "architecture": {
                        "type": "string",
                        "title": "Architecture",
                        "oneOf": [
                            {"const": "thin", "title": "Thin callers"},
                            {"const": "dynamic", "title": "Dynamic matrix"}
                        ]
                    },
                    "token": {
                        "type": "string",
                        "title": "Access token",
                        "_meta": {"codex": {"isSecret": true}}
                    }
                }
            }
        }
    })
}

/// Scripts one prompt that asks the architecture question.
async fn elicitation_bridge(
    stream: tokio::io::DuplexStream,
    initialized: oneshot::Sender<serde_json::Value>,
    answered: oneshot::Sender<serde_json::Value>,
    finish_before_answer: bool,
) {
    use tokio::io::{AsyncBufReadExt, AsyncWriteExt, BufReader};

    let (read, mut write) = tokio::io::split(stream);
    let mut lines = BufReader::new(read).lines();
    let mut initialized = Some(initialized);
    let mut answered = Some(answered);
    let mut prompt_id = None;
    while let Some(line) = lines.next_line().await.expect("read bridge input") {
        let message: serde_json::Value = serde_json::from_str(&line).expect("valid JSON-RPC");
        if message.get("id").and_then(serde_json::Value::as_str) == Some("ask-1") {
            if let Some(answered) = answered.take() {
                let _ = answered.send(message);
            }
            if let Some(prompt_id) = prompt_id.take() {
                let response = serde_json::json!({
                    "jsonrpc": "2.0",
                    "id": prompt_id,
                    "result": {"stopReason": "end_turn"},
                });
                write
                    .write_all(format!("{response}\n").as_bytes())
                    .await
                    .expect("finish prompt");
            }
            continue;
        }
        let Some(method) = message.get("method").and_then(serde_json::Value::as_str) else {
            continue;
        };
        let id = message
            .get("id")
            .cloned()
            .unwrap_or(serde_json::Value::Null);
        let response = match method {
            "initialize" => {
                if let Some(initialized) = initialized.take() {
                    let _ = initialized.send(message.clone());
                }
                serde_json::json!({
                    "jsonrpc": "2.0",
                    "id": id,
                    "result": {"protocolVersion": 1},
                })
            }
            "session/new" => serde_json::json!({
                "jsonrpc": "2.0",
                "id": id,
                "result": {"sessionId": "scripted", "modes": {
                    "currentModeId": "default",
                    "availableModes": [{"id": "default", "name": "Default"}, {"id": "auto", "name": "Auto"}, {"id": "agent", "name": "Guardian"}]
                }},
            }),
            "session/set_mode" => serde_json::json!({"jsonrpc": "2.0", "id": id, "result": {}}),
            "session/prompt" => {
                prompt_id = Some(id);
                architecture_form()
            }
            _ => continue,
        };
        if write
            .write_all(format!("{response}\n").as_bytes())
            .await
            .is_err()
        {
            break;
        }
        if method == "session/prompt" && finish_before_answer {
            let response = serde_json::json!({
                "jsonrpc": "2.0", "id": prompt_id.take().unwrap(),
                "result": {"stopReason": "end_turn"},
            });
            write
                .write_all(format!("{response}\n").as_bytes())
                .await
                .unwrap();
        }
    }
}

// Hard-won: #1265: an async question must remain answerable after its originating turn ends.
#[tokio::test]
async fn form_elicitation_is_advertised_rendered_and_answered() {
    answer_architecture_form(HarnessKind::Claude, false).await;
    answer_architecture_form(HarnessKind::Codex, true).await;
}

/// Drives one prompt whose question the person answers. It fails if any
/// form other than the architecture question reaches the person first.
async fn answer_architecture_form(harness: HarnessKind, finish_before_answer: bool) {
    let (client_stream, bridge_stream) = tokio::io::duplex(64 * 1024);
    let (initialized_tx, initialized_rx) = oneshot::channel();
    let (answered_tx, answered_rx) = oneshot::channel();
    let bridge = mj_core::runtime::spawn(elicitation_bridge(
        bridge_stream,
        initialized_tx,
        answered_tx,
        finish_before_answer,
    ));
    let (client_read, client_write) = tokio::io::split(client_stream);
    let transport = ByteStreams::new(client_write.compat_write(), client_read.compat());
    let (request_tx, mut request_rx) = mpsc::channel(4);
    let (event_tx, mut event_rx) = mpsc::channel(64);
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
        command: "scripted".into(),
        args: Vec::new(),
        environment: BTreeMap::new(),
        cwd: std::env::current_dir().unwrap(),
        additional_directories: Vec::new(),
        extra_mcp_servers: Vec::new(),
        project_memory: None,
        resume_session: None,
        native_session_history: NativeSessionHistory::LoadBeforeReplace,
        accepted_config: Default::default(),
        initial_model: None,
        harness,
        execution_policy: ExecutionPolicy::ConfiguredApprovals,
        discovery: false,
        approval_choices: Default::default(),
        acp_activity: AcpActivityClock::default(),
        step_clock: crate::acp::StepClock::default(),
        tools_in_flight: Default::default(),
        terminal_owner: None,
        turn_context: Default::default(),
        verdict: Some(crate::acp::VerdictSource::Disabled),
        stall_policy: None,
    };
    let driver = mj_core::runtime::spawn(async move {
        drive(
            transport,
            spec,
            &mut request_rx,
            event_tx,
            Arc::new(Mutex::new(None)),
            false,
        )
        .await
    });
    let initialized = tokio::time::timeout(Duration::from_secs(5), initialized_rx)
        .await
        .expect("runtime initializes")
        .expect("bridge observes initialization");
    assert!(initialized["params"]["clientCapabilities"]["elicitation"]["form"].is_object());

    request_tx
        .send(CommandRequest::Prompt {
            request_id: "prompt-1".into(),
            prompt: vec![ContentBlock::Text(TextContent::new("plan it"))],
        })
        .await
        .unwrap();
    let mut prompt_finished = false;
    let request = loop {
        let event = tokio::time::timeout(Duration::from_secs(5), event_rx.recv())
            .await
            .expect("elicitation arrives")
            .expect("runtime event channel stays open");
        if let RuntimeEvent::PromptFinished {
            ref stop_reason, ..
        } = event
        {
            assert_eq!(stop_reason, "EndTurn");
            prompt_finished = true;
        }
        if let RuntimeEvent::ElicitationRequested { request } = event {
            break request;
        }
    };
    assert_eq!(request.message, "Choose an architecture");
    assert_eq!(request.fields[0].title, "Architecture");
    if finish_before_answer && !prompt_finished {
        loop {
            let event = tokio::time::timeout(Duration::from_secs(5), event_rx.recv())
                .await
                .expect("async questions must not block the prompt finishing")
                .unwrap();
            if let RuntimeEvent::PromptFinished { stop_reason, .. } = event {
                assert_eq!(stop_reason, "EndTurn");
                break;
            }
            assert!(!matches!(event, RuntimeEvent::ElicitationResolved { .. }));
        }
    }
    let (refused_tx, refused_rx) = oneshot::channel();
    request_tx
        .send(CommandRequest::ResolveElicitation {
            elicitation_id: request.id.clone(),
            response: ElicitationResponse::Accept {
                content: BTreeMap::from([(
                    "architecture".into(),
                    ElicitationValue::String("unoffered".into()),
                )]),
            },
            resolved: refused_tx,
        })
        .await
        .unwrap();
    assert!(refused_rx.await.unwrap().is_err());

    let (resolved_tx, resolved_rx) = oneshot::channel();
    request_tx
        .send(CommandRequest::ResolveElicitation {
            elicitation_id: request.id.clone(),
            response: ElicitationResponse::Accept {
                content: BTreeMap::from([
                    (
                        "architecture".into(),
                        ElicitationValue::String("thin".into()),
                    ),
                    (
                        "token".into(),
                        ElicitationValue::String("private-token".into()),
                    ),
                ]),
            },
            resolved: resolved_tx,
        })
        .await
        .unwrap();
    assert_eq!(resolved_rx.await.unwrap(), Ok(()));
    let answered = tokio::time::timeout(Duration::from_secs(5), answered_rx)
        .await
        .expect("bridge receives answer")
        .expect("answer is published");
    assert_eq!(answered["result"]["action"], "accept");
    assert_eq!(answered["result"]["content"]["architecture"], "thin");
    assert_eq!(answered["result"]["content"]["token"], "private-token");

    let resolution = loop {
        let event = tokio::time::timeout(Duration::from_secs(5), event_rx.recv())
            .await
            .expect("the accepted reply reaches conversation history")
            .unwrap();
        if let RuntimeEvent::ElicitationResolved { .. } = event {
            break event;
        }
    };
    assert!(
        !serde_json::to_string(&resolution)
            .unwrap()
            .contains("private-token")
    );
    let RuntimeEvent::ElicitationResolved {
        elicitation_id,
        action,
        reply,
        answers,
        permission_decision,
    } = resolution
    else {
        unreachable!()
    };
    assert_eq!(elicitation_id, request.id);
    assert_eq!(action, "accept");
    assert_eq!(
        reply.as_deref(),
        Some("Choose an architecture\n\nArchitecture: Thin callers\nAccess token: [hidden]")
    );

    let temp = tempfile::tempdir().unwrap();
    let mut relay =
        crate::relay::DurableRelay::open(temp.path(), "elicitation-echo", "1.0.0").unwrap();
    relay
        .record_observation(mj_core::relay::RelayObservation::ElicitationRequested {
            request: request.clone(),
        })
        .unwrap();
    relay
        .record_observation(mj_core::relay::RelayObservation::ElicitationResolved {
            elicitation_id,
            action,
            reply,
            answers,
            permission_decision,
        })
        .unwrap();
    let mut session = mj_core::state::MaterializedSession::empty("elicitation-echo");
    for event in relay
        .events_after(0, mj_core::relay::RELAY_EVENT_GENESIS_DIGEST)
        .unwrap()
    {
        let projected = mj_transcript::projection::project_relay_event(&session, &event).unwrap();
        mj_transcript::projection::apply_committed_projection_event(
            &mut session,
            &event,
            projected.mutation,
        )
        .unwrap();
    }
    assert!(session.pending_elicitations.is_empty());
    assert_eq!(session.transcript.len(), 1);
    assert!(matches!(
        session.transcript[0].body,
        mj_core::state::TranscriptBody::User { .. }
    ));
    assert!(!session.transcript[0].is_turn_start());
    assert_eq!(
        mj_transcript::transcript::transcript_item_text(&session.transcript[0]),
        "Choose an architecture\n\nArchitecture: Thin callers\nAccess token: [hidden]"
    );

    let (duplicate_tx, duplicate_rx) = oneshot::channel();
    request_tx
        .send(CommandRequest::ResolveElicitation {
            elicitation_id: request.id,
            response: ElicitationResponse::Cancel,
            resolved: duplicate_tx,
        })
        .await
        .unwrap();
    assert!(duplicate_rx.await.unwrap().is_err());
    while let Ok(event) = event_rx.try_recv() {
        assert!(
            !matches!(event, RuntimeEvent::ElicitationResolved { .. }),
            "a duplicate answer must not echo twice"
        );
    }

    drop(request_tx);
    tokio::time::timeout(Duration::from_secs(5), driver)
        .await
        .expect("runtime exits")
        .expect("runtime task does not panic")
        .expect("runtime exits cleanly");
    bridge.await.unwrap();
}

#[test]
fn grok_plan_review_answers_are_user_selected() {
    let review = normalized_plan_review(
        "plan-review-grok-1".into(),
        &serde_json::json!({"plan_content": "Do nothing"}),
    );
    let encoded = serde_json::to_value(&review).unwrap();
    assert_eq!(
        serde_json::from_value::<ElicitationRequest>(encoded).unwrap(),
        review,
        "normalized reviews must survive the durable relay journal"
    );
    assert_eq!(
        review.fields[1].custom_answer_for.as_deref(),
        Some("action")
    );
    assert_eq!(
        review.fields[1].custom_answer_option.as_deref(),
        Some("revise")
    );
    let mut content = BTreeMap::new();
    content.insert(
        PLAN_REVIEW_ACTION.into(),
        ElicitationValue::String("implement".into()),
    );
    assert_eq!(
        grok::plan_response(ElicitationResponse::Accept { content }),
        serde_json::json!({"outcome": "approved"})
    );
}

#[tokio::test]
async fn an_unknown_client_request_is_answered_with_an_error_rather_than_silence() {
    let answer =
        answer_to_ext_request("_someone.example/unknown", ExecutionPolicy::Unconstrained).await;
    assert!(
        answer.get("result").is_none(),
        "an unimplemented request must not be answered with a result: {answer}"
    );
    assert_eq!(
        answer["error"]["code"], -32601,
        "expected a method-not-found error: {answer}"
    );
}

#[derive(Clone, Copy)]
enum ModeSurface {
    Both,
}

/// `ignored_mode` is the startup enforcement selection a test treats as setup
/// rather than as the mode change it is observing.
async fn mode_change_bridge(
    stream: tokio::io::DuplexStream,
    surface: ModeSurface,
    ignored_mode: Option<&str>,
    observed: tokio::sync::oneshot::Sender<serde_json::Value>,
) {
    use tokio::io::{AsyncBufReadExt, AsyncWriteExt, BufReader};

    let mode_option = |current: &str| {
        serde_json::json!({
            "id": "interaction_mode",
            "name": "Mode",
            "category": "mode",
            "type": "select",
            "currentValue": current,
            "options": [
                {"value": "default", "name": "Default"},
                {"value": "acceptEdits", "name": "Accept edits"},
                {"value": "plan", "name": "Plan"},
                {"value": "agent", "name": "Agent"},
                {"value": "auto", "name": "Auto"},
                {"value": "bypassPermissions", "name": "Bypass"},
                {"value": "agent-full-access", "name": "Full access"}
            ]
        })
    };
    let modes = serde_json::json!({
        // The target policy must be selected before exposing the session.
        "currentModeId": "agent",
            "availableModes": [
                {"id": "default", "name": "Default"},
                {"id": "acceptEdits", "name": "Accept edits"},
                {"id": "plan", "name": "Plan"},
                {"id": "agent", "name": "Agent"},
                {"id": "auto", "name": "Auto"},
                {"id": "bypassPermissions", "name": "Bypass"},
                {"id": "agent-full-access", "name": "Full access"}
        ]
    });
    let is_ignored = |message: &serde_json::Value| {
        ignored_mode.is_some_and(|mode| {
            ["value", "modeId"]
                .iter()
                .any(|key| message["params"][key] == mode)
        })
    };
    let (read, mut write) = tokio::io::split(stream);
    let mut lines = BufReader::new(read).lines();
    let mut observed = Some(observed);
    while let Some(line) = lines.next_line().await.expect("read bridge input") {
        let message: serde_json::Value = serde_json::from_str(&line).unwrap();
        let Some(method) = message.get("method").and_then(serde_json::Value::as_str) else {
            continue;
        };
        let id = message.get("id").cloned().unwrap_or_default();
        let response = match method {
            "initialize" => serde_json::json!({
                "jsonrpc": "2.0", "id": id,
                "result": {"protocolVersion": 1, "agentCapabilities": {"loadSession": true}}
            }),
            "session/new" | "session/load" => {
                let mut result = serde_json::json!({"sessionId": "scripted"});
                if matches!(surface, ModeSurface::Both) {
                    result["configOptions"] = serde_json::json!([mode_option("agent")]);
                }
                if matches!(surface, ModeSurface::Both) {
                    result["modes"] = modes.clone();
                }
                serde_json::json!({"jsonrpc": "2.0", "id": id, "result": result})
            }
            "session/set_config_option" => {
                if !is_ignored(&message)
                    && let Some(observed) = observed.take()
                {
                    let _ = observed.send(message.clone());
                }
                let selected = message["params"]["value"].as_str().unwrap_or("default");
                serde_json::json!({
                    "jsonrpc": "2.0", "id": id,
                    "result": {"configOptions": [mode_option(selected)]}
                })
            }
            _ => {
                if !is_ignored(&message)
                    && let Some(observed) = observed.take()
                {
                    let _ = observed.send(message.clone());
                }
                serde_json::json!({"jsonrpc": "2.0", "id": id, "result": {}})
            }
        };
        if write
            .write_all(format!("{response}\n").as_bytes())
            .await
            .is_err()
        {
            break;
        }
    }
}
async fn policy_is_enforced_before_session_is_reported(
    harness: HarnessKind,
    execution_policy: ExecutionPolicy,
    claude_permission_mode: mj_core::config::ClaudePermissionMode,
    resume_session: Option<&str>,
) {
    let (client_stream, bridge_stream) = tokio::io::duplex(64 * 1024);
    let (observed_tx, observed_rx) = tokio::sync::oneshot::channel();
    let bridge = mj_core::runtime::spawn(mode_change_bridge(
        bridge_stream,
        ModeSurface::Both,
        None,
        observed_tx,
    ));
    let (client_read, client_write) = tokio::io::split(client_stream);
    let transport = ByteStreams::new(client_write.compat_write(), client_read.compat());
    let (request_tx, mut request_rx) = mpsc::channel(1);
    let (event_tx, mut event_rx) = mpsc::channel(16);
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
        command: "scripted".into(),
        args: Vec::new(),
        environment: BTreeMap::new(),
        cwd: std::env::current_dir().unwrap(),
        additional_directories: Vec::new(),
        extra_mcp_servers: Vec::new(),
        project_memory: None,
        resume_session: resume_session.map(str::to_owned),
        native_session_history: if resume_session.is_some() {
            NativeSessionHistory::MayHaveHistory
        } else {
            NativeSessionHistory::LoadBeforeReplace
        },
        accepted_config: Default::default(),
        initial_model: None,
        harness,
        execution_policy,
        discovery: false,
        approval_choices: mj_core::config::ApprovalChoices {
            claude_permission_mode,
            ..Default::default()
        },
        acp_activity: AcpActivityClock::default(),
        step_clock: crate::acp::StepClock::default(),
        tools_in_flight: Default::default(),
        terminal_owner: None,
        turn_context: Default::default(),
        verdict: Some(crate::acp::VerdictSource::Disabled),
        stall_policy: None,
    };
    let driver = mj_core::runtime::spawn(async move {
        drive(
            transport,
            spec,
            &mut request_rx,
            event_tx,
            Arc::new(Mutex::new(None)),
            false,
        )
        .await
    });

    use mj_core::config::ClaudePermissionMode;
    let (expected_mode, expected_label) = match (harness, execution_policy) {
        (HarnessKind::Codex, ExecutionPolicy::ConfiguredApprovals) => ("agent", "agent / guardian"),
        (HarnessKind::Codex, ExecutionPolicy::Unconstrained) => {
            ("agent-full-access", "agent-full-access")
        }
        (HarnessKind::Claude, ExecutionPolicy::ConfiguredApprovals) => match claude_permission_mode
        {
            ClaudePermissionMode::Auto => ("auto", "auto / guardian"),
            ClaudePermissionMode::AcceptEdits => ("acceptEdits", "acceptEdits / guardian"),
            ClaudePermissionMode::Manual => ("default", "default / guardian"),
        },
        (HarnessKind::Claude, ExecutionPolicy::Unconstrained) => {
            ("bypassPermissions", "bypassPermissions / sandbox-off")
        }
        (harness, policy) => panic!("unscripted harness {harness:?} under {policy:?}"),
    };
    let request = tokio::time::timeout(std::time::Duration::from_secs(5), observed_rx)
        .await
        .expect("Hel must enforce the target execution policy")
        .expect("the bridge must publish the request");
    assert_eq!(request["method"], "session/set_config_option");
    assert_eq!(request["params"]["value"], expected_mode);

    let mut reported_mode = None;
    let mut reported_resumed = None;
    let mut configured_mode = None;
    while reported_mode.is_none() || configured_mode.is_none() {
        let event = tokio::time::timeout(std::time::Duration::from_secs(5), event_rx.recv())
            .await
            .expect("the configured session must be reported")
            .expect("the runtime must keep its event channel open");
        match event {
            RuntimeEvent::SessionStarted {
                execution_mode,
                resumed,
                ..
            } => {
                reported_mode = execution_mode;
                reported_resumed = Some(resumed);
            }
            RuntimeEvent::SessionConfigured { config_options } => {
                configured_mode = Some(
                    serde_json::to_value(config_options).unwrap()[0]["currentValue"]
                        .as_str()
                        .unwrap()
                        .to_owned(),
                );
            }
            _ => {}
        }
    }
    assert_eq!(reported_mode.as_deref(), Some(expected_label));
    assert_eq!(reported_resumed, Some(resume_session.is_some()));
    assert_eq!(configured_mode.as_deref(), Some(expected_mode));

    drop(request_tx);
    let _ = tokio::time::timeout(std::time::Duration::from_secs(5), driver).await;
    bridge.abort();
}

#[tokio::test]
async fn codex_selects_guardian_for_a_new_session() {
    policy_is_enforced_before_session_is_reported(
        HarnessKind::Codex,
        ExecutionPolicy::ConfiguredApprovals,
        Default::default(),
        None,
    )
    .await;
}

#[tokio::test]
async fn codex_selects_target_policy_when_loading_a_session() {
    policy_is_enforced_before_session_is_reported(
        HarnessKind::Codex,
        ExecutionPolicy::ConfiguredApprovals,
        Default::default(),
        Some("native-session"),
    )
    .await;
}

#[tokio::test]
async fn unconstrained_policy_is_enforced_before_the_session_is_reported() {
    policy_is_enforced_before_session_is_reported(
        HarnessKind::Codex,
        ExecutionPolicy::Unconstrained,
        Default::default(),
        None,
    )
    .await;
}

/// Claude's guardian policy is the profile's permission mode (Auto unless
/// the profile picks another), which it must select before the session is
/// reported; unconstrained sessions take bypassPermissions whatever the
/// profile picked.
#[tokio::test]
async fn claude_selects_the_profile_mode_for_guardian_and_bypass_when_unconstrained() {
    use mj_core::config::ClaudePermissionMode;
    for policy in [
        ExecutionPolicy::ConfiguredApprovals,
        ExecutionPolicy::Unconstrained,
    ] {
        for mode in [
            ClaudePermissionMode::Auto,
            ClaudePermissionMode::AcceptEdits,
            ClaudePermissionMode::Manual,
        ] {
            policy_is_enforced_before_session_is_reported(HarnessKind::Claude, policy, mode, None)
                .await;
        }
    }
}

/// A harness that answers the mode request while still reporting another mode
/// has not applied the policy, so the session must fail instead of running
/// prompts under the permissions the operator did not ask for.
async fn stubborn_mode_bridge(stream: tokio::io::DuplexStream) {
    use tokio::io::{AsyncBufReadExt, AsyncWriteExt, BufReader};

    let mode_option = serde_json::json!({
        "id": "interaction_mode",
        "name": "Mode",
        "category": "mode",
        "type": "select",
        // Never moves, whatever is selected.
        "currentValue": "default",
        "options": [
            {"value": "default", "name": "Default"},
            {"value": "bypassPermissions", "name": "Bypass"}
        ]
    });
    let (read, mut write) = tokio::io::split(stream);
    let mut lines = BufReader::new(read).lines();
    while let Some(line) = lines.next_line().await.expect("read bridge input") {
        let message: serde_json::Value = serde_json::from_str(&line).unwrap();
        let Some(method) = message.get("method").and_then(serde_json::Value::as_str) else {
            continue;
        };
        let id = message.get("id").cloned().unwrap_or_default();
        let result = match method {
            "initialize" => serde_json::json!({"protocolVersion": 1}),
            "session/new" => serde_json::json!({
                "sessionId": "scripted",
                "configOptions": [mode_option.clone()]
            }),
            "session/set_config_option" => {
                serde_json::json!({"configOptions": [mode_option.clone()]})
            }
            _ => serde_json::json!({}),
        };
        let response = serde_json::json!({"jsonrpc": "2.0", "id": id, "result": result});
        if write
            .write_all(format!("{response}\n").as_bytes())
            .await
            .is_err()
        {
            break;
        }
    }
}

/// A Muse bridge whose approval selector offers only `allowAll`: a Guardian
/// session has no approval mode to run in. With `plan`, it also carries
/// Plan on its separate `mode` selector.
async fn allow_all_only_muse_bridge(stream: tokio::io::DuplexStream, plan: bool) {
    use tokio::io::{AsyncBufReadExt, AsyncWriteExt, BufReader};

    let mut options = serde_json::json!([
        {"id": "approval_mode", "name": "Approvals", "type": "select",
         "currentValue": "allowAll", "options": [{"value": "allowAll", "name": "Allow all"}]},
        {"id": "auto_review", "name": "Auto-review", "type": "select",
         "currentValue": "off", "options": [
            {"value": "off", "name": "Off"}, {"value": "on", "name": "On"}
        ]}
    ]);
    if plan {
        options.as_array_mut().unwrap().push(serde_json::json!(
            {"id": "mode", "name": "Mode", "category": "mode", "type": "select",
             "currentValue": "default", "options": [
                {"value": "default", "name": "Default"}, {"value": "plan", "name": "Plan"}
            ]}
        ));
    }
    let (read, mut write) = tokio::io::split(stream);
    let mut lines = BufReader::new(read).lines();
    while let Some(line) = lines.next_line().await.expect("read bridge input") {
        let message: serde_json::Value = serde_json::from_str(&line).unwrap();
        let Some(method) = message.get("method").and_then(serde_json::Value::as_str) else {
            continue;
        };
        let id = message.get("id").cloned().unwrap_or_default();
        let result = match method {
            "initialize" => serde_json::json!({"protocolVersion": 1}),
            "session/new" => serde_json::json!({"sessionId": "scripted", "configOptions": options}),
            "session/set_config_option" => {
                select_option(&mut options, &message["params"]);
                serde_json::json!({"configOptions": options})
            }
            _ => serde_json::json!({}),
        };
        let response = serde_json::json!({"jsonrpc": "2.0", "id": id, "result": result});
        if write
            .write_all(format!("{response}\n").as_bytes())
            .await
            .is_err()
        {
            break;
        }
    }
}

// Hard-won: 26a181b: a Guardian Muse session started with approvals off when promptUnmatched was not offered
#[tokio::test]
async fn a_guardian_muse_whose_bridge_offers_only_allow_all_fails_the_session() {
    guardian_muse_offering_only_allow_all_fails(false).await;
}

/// Muse keeps Plan on its `mode` selector, apart from `approval_mode`, so a
/// context restored in Plan must not stand in for the approval policy.
// Hard-won: 46cea84: a Guardian Muse session restored in Plan started with approvals off
#[tokio::test]
async fn a_guardian_muse_restored_in_plan_still_needs_its_approval_mode() {
    guardian_muse_offering_only_allow_all_fails(true).await;
}

async fn guardian_muse_offering_only_allow_all_fails(plan: bool) {
    let (client_stream, bridge_stream) = tokio::io::duplex(64 * 1024);
    let bridge = mj_core::runtime::spawn(allow_all_only_muse_bridge(bridge_stream, plan));
    let (client_read, client_write) = tokio::io::split(client_stream);
    let transport = ByteStreams::new(client_write.compat_write(), client_read.compat());
    let (request_tx, mut request_rx) = mpsc::channel(1);
    let (event_tx, event_rx) = mpsc::channel(16);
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
        context_restore: plan.then(|| crate::acp::ContextReset {
            request_id: "restore".into(),
            selectors: Vec::new(),
            mode: Some("plan".into()),
        }),
        goal_recovery: Default::default(),
        command: "scripted".into(),
        args: Vec::new(),
        environment: BTreeMap::new(),
        cwd: std::env::current_dir().unwrap(),
        additional_directories: Vec::new(),
        extra_mcp_servers: Vec::new(),
        project_memory: None,
        resume_session: None,
        native_session_history: NativeSessionHistory::LoadBeforeReplace,
        accepted_config: Default::default(),
        initial_model: None,
        harness: HarnessKind::Muse,
        execution_policy: ExecutionPolicy::ConfiguredApprovals,
        discovery: false,
        approval_choices: Default::default(),
        acp_activity: AcpActivityClock::default(),
        step_clock: crate::acp::StepClock::default(),
        tools_in_flight: Default::default(),
        terminal_owner: None,
        turn_context: Default::default(),
        verdict: Some(crate::acp::VerdictSource::Disabled),
        stall_policy: None,
    };
    let driver = mj_core::runtime::spawn(async move {
        drive(
            transport,
            spec,
            &mut request_rx,
            event_tx,
            Arc::new(Mutex::new(None)),
            false,
        )
        .await
    });

    let error = tokio::time::timeout(std::time::Duration::from_secs(5), driver)
        .await
        .expect("the session must stop instead of waiting for prompts")
        .expect("the driver task must not panic")
        .expect_err("a Guardian Muse session without an approval mode must fail");
    let message = format!("{error:#}");
    assert!(
        message.contains("does not offer the promptUnmatched mode"),
        "{message}"
    );
    drop(request_tx);
    drop(event_rx);
    bridge.abort();
}

// Hard-won: eed6c53: A harness could acknowledge a permission mode but run under a different, unsafe mode.
#[tokio::test]
async fn a_mode_the_harness_acknowledges_but_does_not_apply_fails_the_session() {
    let (client_stream, bridge_stream) = tokio::io::duplex(64 * 1024);
    let bridge = mj_core::runtime::spawn(stubborn_mode_bridge(bridge_stream));
    let (client_read, client_write) = tokio::io::split(client_stream);
    let transport = ByteStreams::new(client_write.compat_write(), client_read.compat());
    let (request_tx, mut request_rx) = mpsc::channel(1);
    let (event_tx, mut event_rx) = mpsc::channel(16);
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
        command: "scripted".into(),
        args: Vec::new(),
        environment: BTreeMap::new(),
        cwd: std::env::current_dir().unwrap(),
        additional_directories: Vec::new(),
        extra_mcp_servers: Vec::new(),
        project_memory: None,
        resume_session: None,
        native_session_history: NativeSessionHistory::LoadBeforeReplace,
        accepted_config: Default::default(),
        initial_model: None,
        harness: HarnessKind::Claude,
        execution_policy: ExecutionPolicy::Unconstrained,
        discovery: false,
        approval_choices: Default::default(),
        acp_activity: AcpActivityClock::default(),
        step_clock: crate::acp::StepClock::default(),
        tools_in_flight: Default::default(),
        terminal_owner: None,
        turn_context: Default::default(),
        verdict: Some(crate::acp::VerdictSource::Disabled),
        stall_policy: None,
    };
    let driver = mj_core::runtime::spawn(async move {
        drive(
            transport,
            spec,
            &mut request_rx,
            event_tx,
            Arc::new(Mutex::new(None)),
            false,
        )
        .await
    });

    let error = tokio::time::timeout(std::time::Duration::from_secs(5), driver)
        .await
        .expect("the session must stop instead of waiting for prompts")
        .expect("the driver task must not panic")
        .expect_err("an unapplied execution mode must fail the session");
    let message = format!("{error:#}");
    assert!(
        message.contains("acknowledged execution mode bypassPermissions")
            && message.contains("default"),
        "the failure must name the requested and the reported mode: {message}"
    );
    while let Ok(event) = event_rx.try_recv() {
        assert!(
            !matches!(event, RuntimeEvent::SessionStarted { .. }),
            "no session may be reported once the mode was refused"
        );
    }
    drop(request_tx);
    bridge.abort();
}

/// Codex's error when OpenAI rejects its refresh token (R14-1; reverify-14
/// cli/011, cli/013).
const CODEX_REFRESH_FAILURE: &str =
    "Your access token could not be refreshed. Please log out and sign in again.";

/// Fails every prompt the way codex-acp 1.13.3 failed one in reverify-14
/// (tmux/012): Codex's own account of the turn arrives as agent text, then
/// the prompt fails with the same sentence and `codexErrorInfo:
/// "unauthorized"`. The first prompt streams that text, the second streams
/// nothing, and the third streams the sentence and then a thought, which ends
/// that agent message.
async fn codex_refresh_failure_bridge(stream: tokio::io::DuplexStream) {
    use tokio::io::{AsyncBufReadExt, AsyncWriteExt, BufReader};

    let (read, mut write) = tokio::io::split(stream);
    let mut lines = BufReader::new(read).lines();
    let mut prompts = 0;
    while let Ok(Some(line)) = lines.next_line().await {
        let request: serde_json::Value =
            serde_json::from_str(&line).expect("fake adapter input is JSON-RPC");
        let Some(method) = request.get("method").and_then(serde_json::Value::as_str) else {
            continue;
        };
        let id = request
            .get("id")
            .cloned()
            .unwrap_or(serde_json::Value::Null);
        let messages = match method {
            "initialize" => vec![serde_json::json!({
                "jsonrpc": "2.0", "id": id, "result": {"protocolVersion": 1}
            })],
            "session/new" => vec![serde_json::json!({
                "jsonrpc": "2.0", "id": id, "result": {
                    "sessionId": "refresh-failure",
                    "modes": {
                        "currentModeId": "agent",
                        "availableModes": [{"id": "agent", "name": "Agent"}],
                    },
                }
            })],
            "session/prompt" => {
                prompts += 1;
                let streamed = match prompts {
                    1 => vec![
                        serde_json::json!({
                            "sessionUpdate": "agent_message_chunk",
                            "content": {"type": "text", "text": "Warning: Falling back from WebSockets to HTTPS transport. stream disconnected before completion: websocket closed by server before response.completed\n\n"},
                        }),
                        serde_json::json!({
                            "sessionUpdate": "agent_message_chunk",
                            "content": {"type": "text", "text": CODEX_REFRESH_FAILURE},
                        }),
                    ],
                    2 => Vec::new(),
                    _ => vec![
                        serde_json::json!({
                            "sessionUpdate": "agent_message_chunk",
                            "content": {"type": "text", "text": CODEX_REFRESH_FAILURE},
                        }),
                        serde_json::json!({
                            "sessionUpdate": "agent_thought_chunk",
                            "content": {"type": "text", "text": "Retrying."},
                        }),
                    ],
                };
                let mut messages = streamed
                    .into_iter()
                    .map(|update| {
                        serde_json::json!({
                            "jsonrpc": "2.0",
                            "method": "session/update",
                            "params": {"sessionId": "refresh-failure", "update": update},
                        })
                    })
                    .collect::<Vec<_>>();
                messages.push(serde_json::json!({
                    "jsonrpc": "2.0",
                    "id": id,
                    "error": {
                        "code": -32603,
                        "message": "Internal error",
                        "data": {
                            "message": CODEX_REFRESH_FAILURE,
                            "codexErrorInfo": "unauthorized",
                        },
                    },
                }));
                messages
            }
            _ if !id.is_null() => vec![serde_json::json!({
                "jsonrpc": "2.0", "id": id, "result": {}
            })],
            _ => continue,
        };
        for message in messages {
            if write
                .write_all(format!("{message}\n").as_bytes())
                .await
                .is_err()
            {
                return;
            }
        }
    }
}

/// R14-1: Codex could not refresh its login, streamed its sentence as agent
/// text and then failed the prompt with the same sentence. The conversation
/// showed it twice, as the agent's message and as Mjolnir's warning row, and
/// nothing recognized it as an auth failure. The warning now appears only
/// when the turn's last agent message does not already say it, it stays one
/// readable line that credential sync recognizes, and the failed turn carries
/// Codex's error kind either way.
// Hard-won: 1fb50fe: Codex refresh failures skipped credential reconciliation and duplicated their diagnostic.
#[tokio::test]
async fn a_failure_the_harness_already_streamed_is_not_repeated_as_a_warning() {
    let (client_stream, bridge_stream) = tokio::io::duplex(64 * 1024);
    let bridge = mj_core::runtime::spawn(codex_refresh_failure_bridge(bridge_stream));
    let (client_read, client_write) = tokio::io::split(client_stream);
    let transport = ByteStreams::new(client_write.compat_write(), client_read.compat());
    let (request_tx, mut request_rx) = mpsc::channel(4);
    let (event_tx, mut event_rx) = mpsc::channel(64);
    let mut spec = reload_fallback_spec(HarnessKind::Codex);
    spec.resume_session = None;
    let driver = mj_core::runtime::spawn(async move {
        drive(
            transport,
            spec,
            &mut request_rx,
            event_tx,
            Arc::new(Mutex::new(None)),
            false,
        )
        .await
    });

    let mut turn = async |request_id: &str| {
        request_tx
            .send(CommandRequest::Prompt {
                request_id: request_id.into(),
                prompt: vec![ContentBlock::Text(TextContent::new("Reply with pong."))],
            })
            .await
            .unwrap();
        let mut warnings = Vec::new();
        loop {
            let event = tokio::time::timeout(Duration::from_secs(5), event_rx.recv())
                .await
                .expect("the runtime keeps reporting")
                .expect("the runtime keeps its event channel");
            match event {
                // The session's opening warnings are not about the turn.
                RuntimeEvent::Warning { message } if message.starts_with("prompt failed") => {
                    warnings.push(message)
                }
                RuntimeEvent::PromptFinished {
                    stop_reason,
                    diagnostic,
                    ..
                } => {
                    assert_eq!(stop_reason, PROMPT_ERROR_STOP_REASON);
                    let diagnostic = diagnostic.expect("a failed prompt carries its diagnostic");
                    assert_eq!(diagnostic.code.as_deref(), Some("unauthorized"));
                    assert_eq!(diagnostic.message, CODEX_REFRESH_FAILURE);
                    return warnings;
                }
                _ => {}
            }
        }
    };

    // Streamed as the last agent message: no second copy.
    assert_eq!(turn("streamed").await, Vec::<String>::new());

    // Not streamed: the warning is the sentence on one line, and credential
    // sync recognizes it.
    let expected = format!("prompt failed: {CODEX_REFRESH_FAILURE}");
    let warnings = turn("silent").await;
    assert_eq!(warnings, vec![expected.clone()]);
    assert!(mj_core::credentials::auth_failure_signature(
        HarnessKind::Codex,
        &warnings[0]
    ));

    // A thought ended the message that said it, so the warning is not a
    // repeat of the last agent message.
    assert_eq!(turn("thought").await, vec![expected]);

    driver.abort();
    bridge.abort();
}

// Hard-won: #1515: delivery before the auth failure lost the rejected login's identity.
#[tokio::test]
async fn a_failed_prompt_fails_the_turn_and_the_runtime_keeps_serving() {
    let (client_stream, bridge_stream) = tokio::io::duplex(64 * 1024);
    let home = tempfile::tempdir().unwrap();
    let login_path = home.path().join(".credentials.json");
    std::fs::write(
        &login_path,
        br#"{"claudeAiOauth":{"accessToken":"old-access","expiresAt":1000}}"#,
    )
    .unwrap();
    let login_identity = ClaudeLoginIdentity::default();
    login_identity.installed(Some(mj_core::credentials::credential_fingerprint(
        b"old-access",
    )));
    let bridge = mj_core::runtime::spawn(scripted_bridge(
        bridge_stream,
        login_path,
        login_identity.clone(),
    ));
    let (client_read, client_write) = tokio::io::split(client_stream);
    let transport = ByteStreams::new(client_write.compat_write(), client_read.compat());

    let (request_tx, mut request_rx) = mpsc::channel(4);
    let (event_tx, mut event_rx) = mpsc::channel(16);
    let spec = LaunchSpec {
        operator_away: Default::default(),
        imported_logins: None,
        login_identity,
        bridge_spec_path: None,
        subagent_policy: mj_core::subagent::SubagentPolicy::Native,
        managed_subagent: false,
        instruction_role: None,
        subagent_mcp_socket: None,
        util_mcp_socket: None,
        clear_context_request: None,
        context_restore: None,
        goal_recovery: Default::default(),
        command: "scripted".into(),
        args: Vec::new(),
        environment: BTreeMap::from([(
            "CLAUDE_CONFIG_DIR".into(),
            home.path().to_string_lossy().into_owned(),
        )]),
        cwd: std::env::current_dir().unwrap(),
        additional_directories: Vec::new(),
        extra_mcp_servers: Vec::new(),
        project_memory: None,
        resume_session: None,
        native_session_history: NativeSessionHistory::LoadBeforeReplace,
        accepted_config: Default::default(),
        initial_model: None,
        harness: HarnessKind::Claude,
        execution_policy: ExecutionPolicy::ConfiguredApprovals,
        discovery: false,
        approval_choices: Default::default(),
        acp_activity: AcpActivityClock::default(),
        step_clock: crate::acp::StepClock::default(),
        tools_in_flight: Default::default(),
        terminal_owner: None,
        turn_context: Default::default(),
        verdict: Some(crate::acp::VerdictSource::Disabled),
        stall_policy: None,
    };
    let driver = mj_core::runtime::spawn(async move {
        drive(
            transport,
            spec,
            &mut request_rx,
            event_tx,
            Arc::new(Mutex::new(None)),
            false,
        )
        .await
    });

    let next_event = async |events: &mut mpsc::Receiver<RuntimeEvent>| {
        tokio::time::timeout(std::time::Duration::from_secs(5), events.recv())
            .await
            .expect("the runtime must keep emitting events after a failed prompt")
            .expect("the runtime must not drop its event channel")
    };

    request_tx
        .send(CommandRequest::Prompt {
            request_id: "first".into(),
            prompt: vec![ContentBlock::Text(TextContent::new("hello"))],
        })
        .await
        .unwrap();
    let mut warning = None;
    let failed = loop {
        match next_event(&mut event_rx).await {
            RuntimeEvent::Warning { message } => warning = Some(message),
            RuntimeEvent::PromptFinished {
                request_id,
                stop_reason,
                diagnostic,
                ..
            } => break (request_id, stop_reason, diagnostic),
            _ => {}
        }
    };
    assert_eq!(
        (&failed.0, &failed.1),
        (&"first".to_owned(), &"error".to_owned())
    );
    let diagnostic = failed.2.expect("auth failure retains its diagnostic");
    assert!(mj_core::credentials::turn_diagnostic_reports_auth_failure(
        &diagnostic
    ));
    assert_eq!(
        diagnostic.login_fingerprint,
        Some(mj_core::credentials::credential_fingerprint(b"old-access"))
    );
    let warning = warning.expect("a failed prompt must warn before it finishes the turn");
    assert!(warning.contains("Authentication required"), "{warning}");
    assert!(mj_core::credentials::auth_failure_signature(
        HarnessKind::Claude,
        &warning
    ));

    request_tx
        .send(CommandRequest::Prompt {
            request_id: "second".into(),
            prompt: vec![ContentBlock::Text(TextContent::new("still there?"))],
        })
        .await
        .unwrap();
    let mut empty_warning = None;
    let completed = loop {
        match next_event(&mut event_rx).await {
            RuntimeEvent::Warning { message } => empty_warning = Some(message),
            RuntimeEvent::PromptFinished {
                request_id,
                stop_reason,
                usage,
                ..
            } => break (request_id, stop_reason, usage),
            _ => {}
        }
    };
    // The bridge called this turn a success and produced nothing, so it is
    // reported under its own stop reason rather than as a finished turn (#970).
    assert_eq!(
        (&completed.0, &completed.1),
        (
            &"second".to_owned(),
            &PROMPT_UNANSWERED_STOP_REASON.to_owned()
        )
    );
    let usage = completed
        .2
        .expect("provider usage must survive ACP completion");
    assert_eq!(usage.total_tokens, 30);
    assert_eq!(usage.scope, mj_core::usage::UsageScope::Turn);
    assert_eq!(usage.thought_tokens, None);
    let empty_warning = empty_warning.expect("an unanswered turn must warn");
    assert!(
        empty_warning.contains(PROMPT_EMPTY_RESPONSE_MARKER),
        "{empty_warning}"
    );
    assert!(
        empty_warning.contains("may never have been acted on"),
        "{empty_warning}"
    );

    request_tx
        .send(CommandRequest::Prompt {
            request_id: "third".into(),
            prompt: vec![ContentBlock::Text(TextContent::new("answer this"))],
        })
        .await
        .unwrap();
    let mut saw_update = false;
    let mut warning = None;
    let completed = loop {
        match next_event(&mut event_rx).await {
            RuntimeEvent::SessionUpdate { .. } => saw_update = true,
            RuntimeEvent::Warning { message } => warning = Some(message),
            RuntimeEvent::PromptFinished {
                request_id,
                stop_reason,
                ..
            } => break (request_id, stop_reason),
            _ => {}
        }
    };
    assert_eq!(completed, ("third".to_owned(), "EndTurn".to_owned()));
    assert!(saw_update, "the scripted response must publish its update");
    assert_eq!(warning, None, "a response with output must not warn");

    drop(request_tx);
    tokio::time::timeout(std::time::Duration::from_secs(5), driver)
        .await
        .expect("closing the command channel must end the runtime")
        .expect("the runtime task must not panic")
        .expect("a failed prompt must not fail the runtime");
    assert_eq!(bridge.await.unwrap(), 3);
}

/// Answers `initialize` and `session/new`, then holds `session/prompt`
/// until the test completes it. Used to prove cancel waits for a real
/// prompt settlement and restarts when that settlement never arrives.
async fn stalled_prompt_bridge(
    stream: tokio::io::DuplexStream,
    observed: mpsc::UnboundedSender<String>,
    mut complete: mpsc::Receiver<()>,
) {
    use tokio::io::{AsyncBufReadExt, AsyncWriteExt, BufReader};

    let (read, mut write) = tokio::io::split(stream);
    let mut lines = BufReader::new(read).lines();
    let mut prompt_id = None;
    loop {
        tokio::select! {
            line = lines.next_line() => {
                let Some(line) = line.expect("read stalled bridge input") else {
                    break;
                };
                let request: serde_json::Value =
                    serde_json::from_str(&line).expect("bridge input must be JSON-RPC");
                let Some(method) = request.get("method").and_then(serde_json::Value::as_str) else {
                    continue;
                };
                let _ = observed.send(method.to_owned());
                let id = request
                    .get("id")
                    .cloned()
                    .unwrap_or(serde_json::Value::Null);
                let response = match method {
                    "initialize" => serde_json::json!({
                        "jsonrpc": "2.0",
                        "id": id,
                        "result": {"protocolVersion": 1},
                    }),
                    "session/new" | "session/load" => serde_json::json!({
                        "jsonrpc": "2.0",
                        "id": id,
                        "result": {"sessionId": "scripted"},
                    }),
                    "session/prompt" => {
                        prompt_id = Some(id);
                        continue;
                    }
                    _ => continue,
                };
                if write
                    .write_all(format!("{response}\n").as_bytes())
                    .await
                    .is_err()
                {
                    break;
                }
            }
            complete = complete.recv() => {
                if complete.is_none() {
                    break;
                }
                let Some(id) = prompt_id.take() else {
                    continue;
                };
                let response = serde_json::json!({
                    "jsonrpc": "2.0",
                    "id": id,
                    "result": {"stopReason": "cancelled"},
                });
                if write
                    .write_all(format!("{response}\n").as_bytes())
                    .await
                    .is_err()
                {
                    break;
                }
            }
        }
    }
}

/// muse-acp 0.10's policy selectors as a fake bridge reports them: approvals
/// on `approval_mode`, apart from Mode, and auto-review off in every session
/// it opens. A guardian Muse session selects `promptUnmatched` and `on`.
pub(crate) fn muse_policy_options() -> serde_json::Value {
    serde_json::json!([
        {"id": "approval_mode", "name": "Approvals", "type": "select",
         "currentValue": "allowAll", "options": [
            {"value": "allowAll", "name": "Allow all"},
            {"value": "promptUnmatched", "name": "Prompt unmatched"}
        ]},
        {"id": "auto_review", "name": "Auto-review", "type": "select",
         "currentValue": "off", "options": [
            {"value": "off", "name": "Off"},
            {"value": "on", "name": "On"}
        ]}
    ])
}

/// Apply a `session/set_config_option` request's params to `options`.
pub(crate) fn select_option(options: &mut serde_json::Value, params: &serde_json::Value) {
    for option in options.as_array_mut().expect("config options are a list") {
        if option["id"] == params["configId"] {
            option["currentValue"] = params["value"].clone();
        }
    }
}

/// A bridge that accepts a prompt, optionally announces one tool call, and
/// then goes silent for good. This is what a harness blocked in a long build
/// looks like from Mjolnir: an open tool call and no protocol traffic at all.
async fn silent_after_prompt_bridge(
    stream: tokio::io::DuplexStream,
    observed: mpsc::UnboundedSender<String>,
    open_a_tool_call: bool,
) {
    silent_after_prompt_bridge_with_late_reply(stream, observed, open_a_tool_call, false, false)
        .await;
}

async fn silent_after_prompt_bridge_with_late_reply(
    stream: tokio::io::DuplexStream,
    observed: mpsc::UnboundedSender<String>,
    open_a_tool_call: bool,
    late_reply: bool,
    child_traffic: bool,
) {
    use tokio::io::{AsyncBufReadExt, AsyncWriteExt, BufReader};

    let (read, mut write) = tokio::io::split(stream);
    let mut lines = BufReader::new(read).lines();
    let mut prior_prompt = None;
    let mut traffic = tokio::time::interval(Duration::from_millis(100));
    let mut child_started = false;
    let mut options = muse_policy_options();
    loop {
        let line = tokio::select! {
            line = lines.next_line() => match line.expect("read bridge input") {
                Some(line) => line,
                None => break,
            },
            _ = traffic.tick(), if child_started => {
                for (session, update) in [
                    ("scripted", serde_json::json!({"sessionUpdate":"subagent_state_update", "subagentSessionId":"heap", "state":"running"})),
                    ("heap", serde_json::json!({"sessionUpdate":"agent_message_chunk", "content":{"type":"text", "text":"Heap analysis continues."}})),
                    ("heap", serde_json::json!({"sessionUpdate":"tool_call", "toolCallId":"heap-tool", "title":"inspect heap", "status":"in_progress"})),
                ] {
                    let update = serde_json::json!({"jsonrpc":"2.0", "method":"session/update", "params":{"sessionId":session, "update":update}});
                    if write.write_all(format!("{update}\n").as_bytes()).await.is_err() { return; }
                }
                continue;
            }
        };
        let request: serde_json::Value =
            serde_json::from_str(&line).expect("bridge input must be JSON-RPC");
        let Some(method) = request.get("method").and_then(serde_json::Value::as_str) else {
            continue;
        };
        let _ = observed.send(method.to_owned());
        let id = request
            .get("id")
            .cloned()
            .unwrap_or(serde_json::Value::Null);
        let response = match method {
            "initialize" => serde_json::json!({
                "jsonrpc": "2.0",
                "id": id,
                "result": {"protocolVersion": 1},
            }),
            "session/new" | "session/load" if child_traffic => serde_json::json!({
                "jsonrpc":"2.0", "id":id,
                "result":{"sessionId":"scripted", "modes":{"currentModeId":"auto", "availableModes":[{"id":"auto", "name":"Auto"}]}},
            }),
            "session/set_mode" => serde_json::json!({"jsonrpc":"2.0", "id":id, "result":{}}),
            "session/new" | "session/load" => serde_json::json!({
                "jsonrpc": "2.0",
                "id": id,
                "result": {"sessionId": "scripted", "configOptions": options},
            }),
            "session/set_config_option" => {
                select_option(&mut options, &request["params"]);
                serde_json::json!({"jsonrpc":"2.0", "id":id, "result":{"configOptions":options}})
            }
            "session/prompt" => {
                if child_traffic && !child_started {
                    let spawn = serde_json::json!({"jsonrpc":"2.0", "method":"session/update", "params":{"sessionId":"scripted", "update":{"sessionUpdate":"subagent_spawned", "subagentSessionId":"heap", "name":"heap", "task":"Independent heap analysis", "capabilities":{}}}});
                    write
                        .write_all(format!("{spawn}\n").as_bytes())
                        .await
                        .unwrap();
                    child_started = true;
                }
                if late_reply && let Some(prior) = prior_prompt.replace(id) {
                    let update = serde_json::json!({"jsonrpc":"2.0", "method":"session/update", "params":{
                        "sessionId":"scripted",
                        "update":{"sessionUpdate":"agent_message_chunk", "content":{"type":"text", "text":"Late harness content remains visible."}}
                    }});
                    if write
                        .write_all(format!("{update}\n").as_bytes())
                        .await
                        .is_err()
                    {
                        break;
                    }
                    let reply = serde_json::json!({"jsonrpc":"2.0", "id":prior, "result":{"stopReason":"end_turn"}});
                    if write
                        .write_all(format!("{reply}\n").as_bytes())
                        .await
                        .is_err()
                    {
                        break;
                    }
                }
                if open_a_tool_call {
                    let update = serde_json::json!({
                        "jsonrpc": "2.0",
                        "method": "session/update",
                        "params": {
                            "sessionId": "scripted",
                            "update": {
                                "sessionUpdate": "tool_call",
                                "toolCallId": "long-build",
                                "title": "cargo nextest run",
                                "status": "in_progress",
                            },
                        },
                    });
                    if write
                        .write_all(format!("{update}\n").as_bytes())
                        .await
                        .is_err()
                    {
                        break;
                    }
                }
                // Never answer: the turn is now as silent as a harness
                // blocked inside one long tool call.
                continue;
            }
            _ => continue,
        };
        if write
            .write_all(format!("{response}\n").as_bytes())
            .await
            .is_err()
        {
            break;
        }
    }
}

pub(super) fn silent_bridge_spec(stall_policy: mj_core::activity::StallPolicy) -> LaunchSpec {
    LaunchSpec {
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
        command: "scripted".into(),
        args: Vec::new(),
        environment: BTreeMap::new(),
        cwd: std::env::current_dir().unwrap(),
        additional_directories: Vec::new(),
        extra_mcp_servers: Vec::new(),
        project_memory: None,
        resume_session: None,
        native_session_history: NativeSessionHistory::LoadBeforeReplace,
        accepted_config: Default::default(),
        initial_model: None,
        // Muse marks no turn end of its own, so the watchdog covers it.
        harness: HarnessKind::Muse,
        execution_policy: ExecutionPolicy::ConfiguredApprovals,
        discovery: false,
        approval_choices: Default::default(),
        acp_activity: AcpActivityClock::default(),
        step_clock: crate::acp::StepClock::default(),
        tools_in_flight: Default::default(),
        terminal_owner: None,
        turn_context: Default::default(),
        verdict: Some(crate::acp::VerdictSource::Disabled),
        stall_policy: Some(stall_policy),
    }
}

/// Issue #1020: a harness blocked inside one long tool call sends nothing at
/// all, and the watchdog used to fail the turn for it. The tool call is the
/// sign of life; only its own, much longer bound may end such a turn.
#[tokio::test(flavor = "current_thread")]
async fn a_turn_blocked_in_a_long_tool_call_is_not_failed() {
    let (client_stream, bridge_stream) = tokio::io::duplex(64 * 1024);
    let (observed_tx, mut observed_rx) = mpsc::unbounded_channel();
    let bridge =
        mj_core::runtime::spawn(silent_after_prompt_bridge(bridge_stream, observed_tx, true));
    let (client_read, client_write) = tokio::io::split(client_stream);
    let transport = ByteStreams::new(client_write.compat_write(), client_read.compat());
    let (request_tx, mut request_rx) = mpsc::channel(4);
    let (event_tx, mut event_rx) = mpsc::channel(64);
    let spec = silent_bridge_spec(mj_core::activity::StallPolicy {
        silence: Some(Duration::from_millis(200)),
        tool_call: Some(Duration::from_secs(3_600)),
    });
    // The relay records the tool call the bridge announced; the watchdog reads
    // the same handle, which is the whole of the fix.
    let tools = spec.tools_in_flight.clone();
    let driver = mj_core::runtime::spawn(async move {
        drive(
            transport,
            spec,
            &mut request_rx,
            event_tx,
            Arc::new(Mutex::new(None)),
            false,
        )
        .await
    });
    request_tx
        .send(CommandRequest::Prompt {
            request_id: "prompt-1".into(),
            prompt: vec![ContentBlock::Text(TextContent::new("build it"))],
        })
        .await
        .unwrap();
    let mut methods = Vec::new();
    wait_for_bridge_prompt(&mut observed_rx, &mut methods).await;
    // Record the tool call the bridge announced, exactly as the worker runtime
    // does when it applies the update to the relay.
    wait_for_runtime_event(&mut event_rx, |event| {
        matches!(event, RuntimeEvent::SessionUpdate { update, .. }
            if update.get("sessionUpdate").and_then(serde_json::Value::as_str) == Some("tool_call"))
    })
    .await;
    tools.observe_for_owner(
        &SessionUpdate::ToolCall(
            agent_client_protocol::v1::schema::ToolCall::new("long-build", "Long build")
                .status(agent_client_protocol::v1::schema::ToolCallStatus::InProgress),
        ),
        mj_core::clock::epoch_millis(),
        mj_core::activity::ForegroundOwner::Prompt("prompt-1".into()),
    );

    // Well past the silence bound, and nothing has arrived since the tool call.
    tokio::time::sleep(Duration::from_millis(1_500)).await;
    let finished = tokio::time::timeout(Duration::from_millis(200), event_rx.recv()).await;
    assert!(
        !matches!(
            finished,
            Ok(Some(RuntimeEvent::PromptFinished { .. })) | Ok(Some(RuntimeEvent::Warning { .. }))
        ),
        "a turn blocked in a tool call must not be failed: {finished:?}"
    );

    drop(request_tx);
    let _ = tokio::time::timeout(Duration::from_secs(5), driver).await;
    bridge.abort();
}

/// The tool call's own bound is the upper limit that still ends a turn, so a
/// bridge that dies leaving a tool card open cannot hold the turn forever.
/// It could not be forced in a live session — Muse keeps emitting Reminder
/// tool cards, which are activity — so it is covered here.
// Hard-won: a11622f: The watchdog slept past short tool calls, so the advertised tool-call timeout never fired.
#[tokio::test(flavor = "current_thread")]
async fn a_tool_call_that_outlives_its_bound_ends_the_turn() {
    let (client_stream, bridge_stream) = tokio::io::duplex(64 * 1024);
    let (observed_tx, mut observed_rx) = mpsc::unbounded_channel();
    let bridge =
        mj_core::runtime::spawn(silent_after_prompt_bridge(bridge_stream, observed_tx, true));
    let (client_read, client_write) = tokio::io::split(client_stream);
    let transport = ByteStreams::new(client_write.compat_write(), client_read.compat());
    let (request_tx, mut request_rx) = mpsc::channel(4);
    let (event_tx, mut event_rx) = mpsc::channel(64);
    let spec = silent_bridge_spec(mj_core::activity::StallPolicy {
        silence: Some(Duration::from_secs(3_600)),
        tool_call: Some(Duration::from_millis(400)),
    });
    let tools = spec.tools_in_flight.clone();
    let driver = mj_core::runtime::spawn(async move {
        drive(
            transport,
            spec,
            &mut request_rx,
            event_tx,
            Arc::new(Mutex::new(None)),
            false,
        )
        .await
    });
    request_tx
        .send(CommandRequest::Prompt {
            request_id: "prompt-1".into(),
            prompt: vec![ContentBlock::Text(TextContent::new("build it"))],
        })
        .await
        .unwrap();
    let mut methods = Vec::new();
    wait_for_bridge_prompt(&mut observed_rx, &mut methods).await;
    tools.observe_for_owner(
        &SessionUpdate::ToolCall(
            agent_client_protocol::v1::schema::ToolCall::new("long-build", "Long build")
                .status(agent_client_protocol::v1::schema::ToolCallStatus::InProgress),
        ),
        mj_core::clock::epoch_millis(),
        mj_core::activity::ForegroundOwner::Prompt("prompt-1".into()),
    );

    let warning = wait_for_runtime_event(&mut event_rx, |event| {
        matches!(event, RuntimeEvent::Warning { .. })
    })
    .await;
    let RuntimeEvent::Warning { message } = warning else {
        panic!("expected the stall warning");
    };
    assert!(
        message.contains("long-build"),
        "names the tool call: {message}"
    );
    assert!(
        message.contains("MJ_TURN_TOOL_STALL_TIMEOUT_MS"),
        "names the knob that raises the limit: {message}"
    );

    let finished = wait_for_runtime_event(&mut event_rx, |event| {
        matches!(event, RuntimeEvent::PromptFinished { .. })
    })
    .await;
    let RuntimeEvent::PromptFinished { stop_reason, .. } = finished else {
        panic!("expected the turn to be failed");
    };
    assert_eq!(stop_reason, TURN_STALLED_STOP_REASON);

    drop(request_tx);
    let _ = tokio::time::timeout(Duration::from_secs(5), driver).await;
    bridge.abort();
}

/// The other half: a harness that really has gone quiet, with nothing in
/// flight, still loses its turn, and the reason travels with the outcome
/// instead of living only in the transcript.
#[tokio::test(flavor = "current_thread")]
async fn a_silent_harness_fails_the_turn_with_a_reason() {
    let (client_stream, bridge_stream) = tokio::io::duplex(64 * 1024);
    let (observed_tx, mut observed_rx) = mpsc::unbounded_channel();
    let bridge = mj_core::runtime::spawn(silent_after_prompt_bridge(
        bridge_stream,
        observed_tx,
        false,
    ));
    let (client_read, client_write) = tokio::io::split(client_stream);
    let transport = ByteStreams::new(client_write.compat_write(), client_read.compat());
    let (request_tx, mut request_rx) = mpsc::channel(4);
    let (event_tx, mut event_rx) = mpsc::channel(64);
    let spec = silent_bridge_spec(mj_core::activity::StallPolicy {
        silence: Some(Duration::from_millis(200)),
        tool_call: Some(Duration::from_secs(3_600)),
    });
    let driver = mj_core::runtime::spawn(async move {
        drive(
            transport,
            spec,
            &mut request_rx,
            event_tx,
            Arc::new(Mutex::new(None)),
            false,
        )
        .await
    });
    request_tx
        .send(CommandRequest::Prompt {
            request_id: "prompt-1".into(),
            prompt: vec![ContentBlock::Text(TextContent::new("say something"))],
        })
        .await
        .unwrap();
    let mut methods = Vec::new();
    wait_for_bridge_prompt(&mut observed_rx, &mut methods).await;

    let warning = wait_for_runtime_event(&mut event_rx, |event| {
        matches!(event, RuntimeEvent::Warning { .. })
    })
    .await;
    let RuntimeEvent::Warning { message } = warning else {
        panic!("expected the stall warning");
    };
    assert!(
        message.contains("no tool call was open"),
        "the transcript says why the short bound applied: {message}"
    );

    let finished = wait_for_runtime_event(&mut event_rx, |event| {
        matches!(event, RuntimeEvent::PromptFinished { .. })
    })
    .await;
    let RuntimeEvent::PromptFinished {
        stop_reason,
        diagnostic,
        ..
    } = finished
    else {
        panic!("expected the turn to be failed");
    };
    assert_eq!(stop_reason, TURN_STALLED_STOP_REASON);
    let diagnostic = diagnostic.expect("the outcome carries the reason, not only the transcript");
    assert_eq!(diagnostic.code.as_deref(), Some(TURN_STALLED_STOP_REASON));
    assert!(
        diagnostic.message.contains("stopped responding"),
        "{diagnostic:?}"
    );

    drop(request_tx);
    let _ = tokio::time::timeout(Duration::from_secs(5), driver).await;
    bridge.abort();
}

/// Read scripted-bridge methods into `methods` until a `session/prompt`
/// arrives, so a test can assert what the bridge saw and in what order.
async fn wait_for_bridge_prompt(
    observed: &mut mpsc::UnboundedReceiver<String>,
    methods: &mut Vec<String>,
) {
    loop {
        let method = tokio::time::timeout(Duration::from_secs(5), observed.recv())
            .await
            .expect("the prompt must reach the bridge")
            .expect("the bridge must keep reporting methods");
        let is_prompt = method == "session/prompt";
        methods.push(method);
        if is_prompt {
            return;
        }
    }
}

/// Answers `initialize`, `session/load`, and every `session/prompt` at once,
/// reporting each prompt's text so a test can tell which prompts reached it.
async fn prompt_echoing_bridge(
    stream: tokio::io::DuplexStream,
    observed: mpsc::UnboundedSender<String>,
) {
    prompt_echoing_bridge_reporting(stream, observed, None).await;
}

/// `prompt_echoing_bridge` that names itself `agent_version` in `initialize`.
async fn prompt_echoing_bridge_reporting(
    stream: tokio::io::DuplexStream,
    observed: mpsc::UnboundedSender<String>,
    agent_version: Option<&str>,
) {
    use tokio::io::{AsyncBufReadExt, AsyncWriteExt, BufReader};

    let (read, mut write) = tokio::io::split(stream);
    let mut lines = BufReader::new(read).lines();
    while let Some(line) = lines.next_line().await.expect("read echoing bridge input") {
        let request: serde_json::Value =
            serde_json::from_str(&line).expect("bridge input must be JSON-RPC");
        let Some(method) = request.get("method").and_then(serde_json::Value::as_str) else {
            continue;
        };
        let id = request
            .get("id")
            .cloned()
            .unwrap_or(serde_json::Value::Null);
        let response = match method {
            "initialize" => {
                let _ = observed.send(method.to_owned());
                let mut result = serde_json::json!({"protocolVersion": 1});
                if let Some(version) = agent_version {
                    result["agentInfo"] =
                        serde_json::json!({"name": "opencode", "version": version});
                }
                serde_json::json!({"jsonrpc": "2.0", "id": id, "result": result})
            }
            "session/new" | "session/load" => {
                let _ = observed.send(method.to_owned());
                serde_json::json!({"jsonrpc": "2.0", "id": id, "result": {"sessionId": "scripted"}})
            }
            "session/prompt" => {
                let text = request
                    .pointer("/params/prompt/0/text")
                    .and_then(serde_json::Value::as_str)
                    .unwrap_or_default();
                let _ = observed.send(format!("session/prompt:{text}"));
                serde_json::json!({"jsonrpc": "2.0", "id": id, "result": {"stopReason": "end_turn"}})
            }
            _ => continue,
        };
        if write
            .write_all(format!("{response}\n").as_bytes())
            .await
            .is_err()
        {
            break;
        }
    }
}

/// OpenCode before 2.2.6 reloads its tool registry 100 ms after an MCP server
/// connects and signals nobody, so its first prompt waits 250 ms from the open
/// (a prompt queued at open is held; a later prompt is not). A version that
/// is missing or unparseable takes the same safe side. 2.2.6 and later wait
/// for the tools themselves (anomalyco/opencode#60490) and get no hold.
#[tokio::test(start_paused = true)]
async fn the_first_prompt_of_an_older_opencode_waits_for_the_tool_registry_and_2_2_6_does_not() {
    for (version, held) in [
        (Some("2.2.1"), true),
        (Some("2.2.5"), true),
        (Some("not-a-version"), true),
        (None, true),
        (Some("2.2.6"), false),
        (Some("2.3.0"), false),
    ] {
        let (client_stream, bridge_stream) = tokio::io::duplex(64 * 1024);
        let (observed_tx, mut observed_rx) = mpsc::unbounded_channel();
        let bridge = mj_core::runtime::spawn(prompt_echoing_bridge_reporting(
            bridge_stream,
            observed_tx,
            version,
        ));
        let (client_read, client_write) = tokio::io::split(client_stream);
        let transport = ByteStreams::new(client_write.compat_write(), client_read.compat());
        let mut spec = reload_fallback_spec(HarnessKind::OpenCode);
        spec.resume_session = None;
        let (request_tx, mut request_rx) = mpsc::channel(4);
        let (event_tx, mut event_rx) = mpsc::channel(64);
        let prompt = |request_id: &str| CommandRequest::Prompt {
            request_id: request_id.into(),
            prompt: vec![ContentBlock::Text(TextContent::new(request_id))],
        };
        request_tx.send(prompt("first")).await.unwrap();
        let driver = mj_core::runtime::spawn(async move {
            drive(
                transport,
                spec,
                &mut request_rx,
                event_tx,
                Arc::new(Mutex::new(None)),
                false,
            )
            .await
        });
        let mut observe = async |expected: &str| {
            loop {
                let method = observed_rx
                    .recv()
                    .await
                    .expect("the bridge keeps reporting");
                if method == expected {
                    return tokio::time::Instant::now();
                }
            }
        };
        let opened = observe("session/new").await;
        let first = observe("session/prompt:first").await;
        if held {
            assert!(
                first - opened >= Duration::from_millis(250),
                "the first prompt reached OpenCode {version:?} {:?} after the open",
                first - opened
            );
        } else {
            assert_eq!(
                first, opened,
                "OpenCode {version:?} must not hold its first prompt"
            );
        }
        wait_for_runtime_event(&mut event_rx, |event| {
            matches!(event, RuntimeEvent::PromptFinished { request_id, .. } if request_id == "first")
        })
        .await;
        let sent = tokio::time::Instant::now();
        request_tx.send(prompt("second")).await.unwrap();
        let second = observe("session/prompt:second").await;
        assert_eq!(second, sent, "a later prompt must not be delayed");
        drop(request_tx);
        tokio::time::timeout(Duration::from_secs(5), driver)
            .await
            .unwrap()
            .unwrap()
            .unwrap();
        bridge.abort();
    }
}

async fn wait_for_runtime_event<F>(
    events: &mut mpsc::Receiver<RuntimeEvent>,
    mut matches: F,
) -> RuntimeEvent
where
    F: FnMut(&RuntimeEvent) -> bool,
{
    loop {
        let event = crate::test_support::wait_for("runtime event", events.recv())
            .await
            .expect("runtime event channel stays open");
        if matches(&event) {
            return event;
        }
    }
}

async fn steering_bridge(
    stream: tokio::io::DuplexStream,
    observed: mpsc::UnboundedSender<serde_json::Value>,
    mut complete: mpsc::Receiver<()>,
    steering_outcome: &'static str,
) {
    use tokio::io::{AsyncBufReadExt, AsyncWriteExt, BufReader};

    let (read, mut write) = tokio::io::split(stream);
    let mut lines = BufReader::new(read).lines();
    let mut prompt_id = None;
    let mut held_steering_id = None;
    loop {
        tokio::select! {
            line = lines.next_line() => {
                let Some(line) = line.expect("read steering bridge input") else {
                    break;
                };
                let request: serde_json::Value =
                    serde_json::from_str(&line).expect("bridge input must be JSON-RPC");
                let Some(method) = request.get("method").and_then(serde_json::Value::as_str) else {
                    continue;
                };
                let _ = observed.send(request.clone());
                let id = request.get("id").cloned().unwrap_or(serde_json::Value::Null);
                let response = match method {
                    "initialize" => serde_json::json!({
                        "jsonrpc": "2.0",
                        "id": id,
                        "result": {
                            "protocolVersion": 1,
                            "_meta": {"steering": {"supported": true}},
                        },
                    }),
                    "session/new" => serde_json::json!({
                        "jsonrpc": "2.0",
                        "id": id,
                        "result": {
                            "sessionId": "steering-session",
                            "modes": {
                                "currentModeId": "agent",
                                "availableModes": [
                                    {"id": "agent", "name": "Agent"},
                                    {"id": "agent-full-access", "name": "Full access"},
                                ],
                            },
                        },
                    }),
                    "session/set_mode" => serde_json::json!({
                        "jsonrpc": "2.0", "id": id, "result": {},
                    }),
                    "session/prompt" => {
                        prompt_id = Some(id);
                        continue;
                    }
                    SESSION_STEERING_METHOD if steering_outcome == "hold" => {
                        held_steering_id = Some(id);
                        continue;
                    }
                    SESSION_STEERING_METHOD => serde_json::json!({
                        "jsonrpc": "2.0",
                        "id": id,
                        "result": {"outcome": steering_outcome},
                    }),
                    _ => continue,
                };
                if write.write_all(format!("{response}\n").as_bytes()).await.is_err() {
                    break;
                }
            }
            complete = complete.recv() => {
                if complete.is_none() {
                    break;
                }
                if let Some(id) = held_steering_id.take() {
                    let response = serde_json::json!({"jsonrpc":"2.0","id":id,"result":{"outcome":"injected"}});
                    write.write_all(format!("{response}\n").as_bytes()).await.unwrap();
                    continue;
                }
                let Some(id) = prompt_id.take() else {
                    continue;
                };
                let response = serde_json::json!({
                    "jsonrpc": "2.0",
                    "id": id,
                    "result": {"stopReason": "end_turn"},
                });
                if write.write_all(format!("{response}\n").as_bytes()).await.is_err() {
                    break;
                }
            }
        }
    }
}

#[tokio::test]
async fn cancel_steers_the_queued_prompt_when_the_agent_supports_it() {
    exercise_image_steering(false, "injected").await;
}

#[tokio::test]
async fn ten_large_photos_reach_acp_for_both_prompt_and_steering() {
    tokio::time::timeout(
        Duration::from_secs(20),
        exercise_image_steering(true, "injected"),
    )
    .await
    .expect("large image delivery must not deadlock");
}

async fn exercise_image_steering(with_images: bool, steering_outcome: &'static str) {
    use base64::Engine as _;
    let images_root = tempfile::tempdir().unwrap();
    let store = mj_core::attachment::AttachmentStore::worker(images_root.path());
    let mut image_blocks = Vec::new();
    let mut expected_images = Vec::new();
    if with_images {
        for index in 0..10 {
            let mut bytes = base64::engine::general_purpose::STANDARD.decode("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII=").unwrap();
            bytes.resize(mj_core::attachment::MAX_IMAGE_BYTES, index);
            let reference =
                mj_core::attachment::AttachmentRef::new(&bytes, "image/png".into(), 1, 1).unwrap();
            store.install(&reference, &bytes).unwrap();
            image_blocks.push(reference.content_block());
            expected_images.push(base64::engine::general_purpose::STANDARD.encode(bytes));
        }
    }
    let blocks = |text: &str| {
        let mut blocks = vec![ContentBlock::Text(TextContent::new(text))];
        blocks.extend(image_blocks.clone());
        blocks
    };
    let assert_images = |request: &serde_json::Value| {
        let prompt = request["params"]["prompt"].as_array().unwrap();
        assert_eq!(prompt.len(), expected_images.len() + 1);
        for (image, expected) in prompt.iter().skip(1).zip(&expected_images) {
            assert_eq!(image["data"].as_str(), Some(expected.as_str()));
            assert!(image["uri"].is_null());
        }
    };
    let (client_stream, bridge_stream) = tokio::io::duplex(64 * 1024);
    let (observed_tx, mut observed_rx) = mpsc::unbounded_channel();
    let (complete_tx, complete_rx) = mpsc::channel(1);
    let bridge = mj_core::runtime::spawn(steering_bridge(
        bridge_stream,
        observed_tx,
        complete_rx,
        steering_outcome,
    ));
    let (client_read, client_write) = tokio::io::split(client_stream);
    let transport = ByteStreams::new(client_write.compat_write(), client_read.compat());
    let (request_tx, mut request_rx) = mpsc::channel(4);
    let (event_tx, mut event_rx) = mpsc::channel(64);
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
        command: "scripted".into(),
        args: Vec::new(),
        environment: BTreeMap::new(),
        cwd: std::env::current_dir().unwrap(),
        additional_directories: Vec::new(),
        extra_mcp_servers: Vec::new(),
        project_memory: None,
        resume_session: None,
        native_session_history: NativeSessionHistory::LoadBeforeReplace,
        accepted_config: Default::default(),
        initial_model: None,
        harness: HarnessKind::Codex,
        execution_policy: ExecutionPolicy::ConfiguredApprovals,
        discovery: false,
        approval_choices: Default::default(),
        acp_activity: AcpActivityClock::default(),
        step_clock: crate::acp::StepClock::default(),
        tools_in_flight: Default::default(),
        terminal_owner: None,
        turn_context: Default::default(),
        verdict: Some(crate::acp::VerdictSource::Disabled),
        stall_policy: None,
    };
    let driver = mj_core::runtime::spawn(async move {
        drive(
            transport,
            spec,
            &mut request_rx,
            event_tx,
            Arc::new(Mutex::new(None)),
            false,
        )
        .await
    });

    assert!(matches!(
        event_rx.recv().await,
        Some(RuntimeEvent::Connected {
            steering_supported: Some(true),
            ..
        }),
    ));

    request_tx
        .send(if with_images {
            CommandRequest::PromptAttachments {
                request_id: "prompt-1".into(),
                prompt: blocks("start"),
                root: images_root.path().to_path_buf(),
            }
        } else {
            CommandRequest::Prompt {
                request_id: "prompt-1".into(),
                prompt: blocks("start"),
            }
        })
        .await
        .unwrap();
    loop {
        let request = observed_rx.recv().await.expect("prompt reaches bridge");
        if request["method"] == "session/prompt" {
            assert_images(&request);
            break;
        }
    }
    request_tx
        .send(CommandRequest::Steer {
            request_id: "cancel-1".into(),
            active_prompt_id: "prompt-1".into(),
            steering_prompt: ClaimedSteeringPrompt {
                attachment_root: with_images.then(|| images_root.path().to_path_buf()),
                queued_command_id: "queued-1".into(),
                prompt: blocks("change direction"),
            },
        })
        .await
        .unwrap();

    let steering = loop {
        let request = observed_rx.recv().await.expect("steer reaches bridge");
        if request["method"] == SESSION_STEERING_METHOD {
            break request;
        }
        assert_ne!(request["method"], "session/cancel");
    };
    assert_images(&steering);
    assert_eq!(steering["params"]["sessionId"], "steering-session");
    assert_eq!(steering["params"]["prompt"][0]["text"], "change direction");
    assert_eq!(
        steering["params"]["_meta"]["steering"]["idleBehavior"],
        "promptRequired"
    );
    if steering_outcome == "hold" {
        tokio::time::advance(Duration::from_secs(31)).await;
        wait_for_runtime_event(&mut event_rx, |event| {
            matches!(event, RuntimeEvent::SteeringUnconfirmed { .. })
        })
        .await;
        request_tx
            .send(CommandRequest::Steer {
                request_id: "steer-repeat".into(),
                active_prompt_id: "prompt-1".into(),
                steering_prompt: ClaimedSteeringPrompt {
                    attachment_root: None,
                    queued_command_id: "queued-1".into(),
                    prompt: blocks("change direction"),
                },
            })
            .await
            .unwrap();
        wait_for_runtime_event(&mut event_rx, |event| matches!(event, RuntimeEvent::CommandRejected { request_id, .. } if request_id == "steer-repeat")).await;
        assert!(
            observed_rx.try_recv().is_err(),
            "a repeated steer must not cancel or inject again"
        );
        complete_tx.send(()).await.unwrap();
    }
    if steering_outcome == "failed" {
        wait_for_runtime_event(&mut event_rx, |event| matches!(event, RuntimeEvent::CommandRejected { request_id, .. } if request_id == "cancel-1")).await;
    } else if steering_outcome == "startedNewTurn" {
        wait_for_runtime_event(&mut event_rx, |event| matches!(event, RuntimeEvent::CommandInterrupted { request_id, .. } if request_id == "cancel-1")).await;
    } else if steering_outcome == "promptRequired" {
        wait_for_runtime_event(&mut event_rx, |event| {
            matches!(
                event,
                RuntimeEvent::SteerReturned {
                    request_id,
                    queued_command_id,
                } if request_id == "cancel-1" && queued_command_id == "queued-1"
            )
        })
        .await;
    } else {
        wait_for_runtime_event(&mut event_rx, |event| {
            matches!(
                event,
                RuntimeEvent::SteerApplied {
                    request_id,
                    queued_command_id,
                } if request_id == "cancel-1" && queued_command_id == "queued-1"
            )
        })
        .await;
    }
    assert!(
        observed_rx.try_recv().is_err(),
        "steering must not send cancel"
    );

    complete_tx.send(()).await.unwrap();
    wait_for_runtime_event(&mut event_rx, |event| {
        matches!(
            event,
            RuntimeEvent::PromptFinished { request_id, .. } if request_id == "prompt-1"
        )
    })
    .await;
    drop(request_tx);
    tokio::time::timeout(Duration::from_secs(5), driver)
        .await
        .expect("runtime exits")
        .expect("runtime task does not panic")
        .expect("steering does not fail the runtime");
    bridge.abort();
}

#[tokio::test(start_paused = true)]
async fn steering_timeout_keeps_observing_and_repeated_escape_never_cancels() {
    exercise_image_steering(false, "hold").await;
}

#[tokio::test]
async fn failed_steering_does_not_fall_back_to_cancellation() {
    exercise_image_steering(false, "failed").await;
}

#[tokio::test]
async fn unexpected_steering_delivery_is_held_without_cancellation() {
    exercise_image_steering(false, "startedNewTurn").await;
}

#[tokio::test]
async fn returned_steering_leaves_the_prompt_to_mj_without_cancellation() {
    exercise_image_steering(false, "promptRequired").await;
}

// Hard-won: #1515: a cancelled spawn_blocking read still held Tokio runtime shutdown.
#[cfg(unix)]
#[tokio::test]
async fn a_stalled_login_read_does_not_hold_runtime_shutdown() {
    use std::io::Write as _;
    use std::os::fd::AsRawFd as _;

    let home = tempfile::tempdir().unwrap();
    let path = home.path().join(".credentials.json");
    let mut gate = crate::test_support::stalled_read_file(&path);
    gate.write_all(b"{").unwrap();
    let (stop, stopped) = oneshot::channel();
    let (exited, exit) = oneshot::channel();
    let owner = std::thread::spawn(move || {
        let runtime = tokio::runtime::Builder::new_current_thread()
            .enable_all()
            .build()
            .unwrap();
        runtime.block_on(async {
            tokio::select! {
                read = read_claude_login_fingerprint(path) => panic!("the gated read returned: {read:?}"),
                _ = stopped => {}
            }
        });
        drop(runtime);
        exited
            .send(())
            .expect("test still waits for runtime shutdown");
    });
    crate::test_support::wait_for("login reader to consume the FIFO header", async {
        loop {
            let mut bytes: libc::c_int = 0;
            // SAFETY: gate is a live descriptor and bytes points to an int.
            assert_eq!(
                unsafe { libc::ioctl(gate.as_raw_fd(), libc::FIONREAD as _, &mut bytes) },
                0
            );
            if bytes == 0 {
                break;
            }
            tokio::task::yield_now().await;
        }
    })
    .await;
    stop.send(()).unwrap();
    let shutdown = tokio::time::timeout(crate::test_support::IO_TIMEOUT, exit).await;
    // Keep the read blocked until the shutdown result is known. Release it on
    // failure too, so the fixture never strands its runtime owner thread.
    drop(gate);
    owner.join().unwrap();
    shutdown
        .expect("a stalled credential read held runtime shutdown")
        .unwrap();
}

// Hard-won: #1515: supplemental credential evidence became a prerequisite for every prompt.
#[cfg(unix)]
#[tokio::test]
async fn a_prompt_does_not_wait_for_a_stalled_login_observation() {
    let home = tempfile::tempdir().unwrap();
    let path = home.path().join(".credentials.json");
    let gate = crate::test_support::stalled_read_file(&path);
    let observation = mj_core::runtime::spawn(read_claude_login_fingerprint(path));
    let (client_stream, bridge_stream) = tokio::io::duplex(64 * 1024);
    let identity = ClaudeLoginIdentity::default();
    let bridge = mj_core::runtime::spawn(scripted_bridge(
        bridge_stream,
        home.path().join("harness-login"),
        identity.clone(),
    ));
    let (read, write) = tokio::io::split(client_stream);
    let transport = ByteStreams::new(write.compat_write(), read.compat());
    let (requests, mut request_rx) = mpsc::channel(4);
    let (events, mut event_rx) = mpsc::channel(64);
    let mut spec = silent_bridge_spec(mj_core::activity::StallPolicy {
        silence: None,
        tool_call: None,
    });
    spec.harness = HarnessKind::Claude;
    spec.login_identity = identity;
    spec.environment.insert(
        "CLAUDE_CONFIG_DIR".into(),
        home.path().to_string_lossy().into_owned(),
    );
    let driver = mj_core::runtime::spawn(async move {
        drive(
            transport,
            spec,
            &mut request_rx,
            events,
            Arc::new(Mutex::new(None)),
            false,
        )
        .await
    });
    requests
        .send(CommandRequest::Prompt {
            request_id: "native-work".into(),
            prompt: vec![ContentBlock::from("work")],
        })
        .await
        .unwrap();
    wait_for_runtime_event(&mut event_rx, |event| matches!(event,
        RuntimeEvent::PromptFinished { request_id, stop_reason, diagnostic:Some(diagnostic), .. }
            if request_id == "native-work" && stop_reason == "error" && diagnostic.login_fingerprint.is_none()
    )).await;
    drop(requests);
    crate::test_support::wait_for(
        "prompt dispatch with unavailable credential evidence",
        driver,
    )
    .await
    .unwrap()
    .unwrap();
    assert_eq!(
        bridge.await.unwrap(),
        1,
        "the harness must receive the prompt without waiting for metadata"
    );
    observation.abort();
    assert!(observation.await.unwrap_err().is_cancelled());
    drop(gate);
}

// Hard-won: 410851f: A Kimi bridge restarted unnecessarily after it acknowledged cancellation.
#[tokio::test(start_paused = true)]
async fn acknowledged_cancel_keeps_the_bridge_for_the_next_prompt() {
    let (client_stream, bridge_stream) = tokio::io::duplex(64 * 1024);
    let (observed_tx, mut observed_rx) = mpsc::unbounded_channel();
    let (complete_tx, complete_rx) = mpsc::channel(1);
    let bridge = mj_core::runtime::spawn(stalled_prompt_bridge(
        bridge_stream,
        observed_tx,
        complete_rx,
    ));
    let (client_read, client_write) = tokio::io::split(client_stream);
    let transport = ByteStreams::new(client_write.compat_write(), client_read.compat());
    let (request_tx, mut request_rx) = mpsc::channel(4);
    let (event_tx, mut event_rx) = mpsc::channel(64);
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
        command: "scripted".into(),
        args: Vec::new(),
        environment: BTreeMap::new(),
        cwd: std::env::current_dir().unwrap(),
        additional_directories: Vec::new(),
        extra_mcp_servers: Vec::new(),
        project_memory: None,
        resume_session: None,
        native_session_history: NativeSessionHistory::LoadBeforeReplace,
        accepted_config: Default::default(),
        initial_model: None,
        harness: HarnessKind::Kimi,
        execution_policy: ExecutionPolicy::ConfiguredApprovals,
        discovery: false,
        approval_choices: Default::default(),
        acp_activity: AcpActivityClock::default(),
        step_clock: crate::acp::StepClock::default(),
        tools_in_flight: Default::default(),
        terminal_owner: None,
        turn_context: Default::default(),
        verdict: Some(crate::acp::VerdictSource::Disabled),
        stall_policy: None,
    };
    let driver = mj_core::runtime::spawn(async move {
        drive(
            transport,
            spec,
            &mut request_rx,
            event_tx,
            Arc::new(Mutex::new(None)),
            false,
        )
        .await
    });
    let mut methods = Vec::new();
    request_tx
        .send(CommandRequest::Prompt {
            request_id: "prompt-1".into(),
            prompt: vec![ContentBlock::Text(TextContent::new("go"))],
        })
        .await
        .unwrap();
    wait_for_bridge_prompt(&mut observed_rx, &mut methods).await;
    request_tx
        .send(CommandRequest::Cancel {
            request_id: "cancel-1".into(),
            steering_prompt: None,
        })
        .await
        .unwrap();
    wait_for_runtime_event(&mut event_rx, |event| {
            matches!(event, RuntimeEvent::CancelApplied { request_id } if request_id == "cancel-1")
        })
        .await;
    tokio::time::advance(CANCEL_ACK_TIMEOUT - Duration::from_secs(1)).await;
    complete_tx.send(()).await.unwrap();
    wait_for_runtime_event(&mut event_rx, |event| {
        matches!(
            event,
            RuntimeEvent::PromptFinished { request_id, .. } if request_id == "prompt-1"
        )
    })
    .await;

    // The acknowledged cancel leaves the bridge in place, so the next prompt
    // runs on the same connection and the same native session.
    request_tx
        .send(CommandRequest::Prompt {
            request_id: "prompt-2".into(),
            prompt: vec![ContentBlock::Text(TextContent::new("carry on"))],
        })
        .await
        .unwrap();
    wait_for_bridge_prompt(&mut observed_rx, &mut methods).await;
    complete_tx.send(()).await.unwrap();
    wait_for_runtime_event(&mut event_rx, |event| {
        matches!(
            event,
            RuntimeEvent::PromptFinished { request_id, .. } if request_id == "prompt-2"
        )
    })
    .await;
    drop(request_tx);
    let restart = tokio::time::timeout(Duration::from_secs(5), driver)
        .await
        .expect("runtime exits")
        .expect("runtime task does not panic")
        .expect("a cancelled prompt must not fail the runtime");
    // `run_inner` emits `HarnessRestarting` exactly when the bridge asks for a
    // restart, so no restart request means no restart event.
    assert_eq!(
        restart, None,
        "an acknowledged cancel must not restart the bridge"
    );
    while let Ok(event) = event_rx.try_recv() {
        assert!(
            !matches!(event, RuntimeEvent::HarnessRestarting { .. }),
            "unexpected restart: {event:?}"
        );
    }
    assert_eq!(
        methods
            .iter()
            .filter(|method| *method == "initialize")
            .count(),
        1,
        "the second prompt must not re-handshake: {methods:?}"
    );
    assert_eq!(
        methods
            .iter()
            .filter(|method| *method == "session/new" || *method == "session/load")
            .count(),
        1,
        "the second prompt must reuse the open session: {methods:?}"
    );
    bridge.abort();
}

#[tokio::test]
async fn cancel_notification_outcomes_preserve_events_and_error() {
    let (events, mut received) = mpsc::channel(2);
    assert_eq!(
        report_cancel(&events.clone().into(), "sent".into(), Ok(()))
            .await
            .unwrap(),
        None
    );
    assert!(
        matches!(received.recv().await, Some(RuntimeEvent::CancelApplied { request_id }) if request_id == "sent")
    );

    let error = agent_client_protocol::Error::internal_error();
    let expected = error.to_string();
    assert_eq!(
        report_cancel(&events.clone().into(), "failed".into(), Err(error))
            .await
            .unwrap(),
        Some(expected.clone())
    );
    assert!(
        matches!(received.recv().await, Some(RuntimeEvent::CommandRejected { request_id, message, .. }) if request_id == "failed" && message == format!("cancel ACP prompt: {expected}"))
    );
}

#[tokio::test(start_paused = true)]
async fn unacked_cancel_restarts_the_harness_after_sixty_seconds() {
    let (client_stream, bridge_stream) = tokio::io::duplex(64 * 1024);
    let (observed_tx, mut observed_rx) = mpsc::unbounded_channel();
    let (_complete_tx, complete_rx) = mpsc::channel(1);
    let bridge = mj_core::runtime::spawn(stalled_prompt_bridge(
        bridge_stream,
        observed_tx,
        complete_rx,
    ));
    let (client_read, client_write) = tokio::io::split(client_stream);
    let transport = ByteStreams::new(client_write.compat_write(), client_read.compat());
    let (request_tx, mut request_rx) = mpsc::channel(4);
    let (event_tx, mut event_rx) = mpsc::channel(64);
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
        command: "scripted".into(),
        args: Vec::new(),
        environment: BTreeMap::new(),
        cwd: std::env::current_dir().unwrap(),
        additional_directories: Vec::new(),
        extra_mcp_servers: Vec::new(),
        project_memory: None,
        resume_session: None,
        native_session_history: NativeSessionHistory::LoadBeforeReplace,
        accepted_config: Default::default(),
        initial_model: None,
        harness: HarnessKind::Kimi,
        execution_policy: ExecutionPolicy::ConfiguredApprovals,
        discovery: false,
        approval_choices: Default::default(),
        acp_activity: AcpActivityClock::default(),
        step_clock: crate::acp::StepClock::default(),
        tools_in_flight: Default::default(),
        terminal_owner: None,
        turn_context: Default::default(),
        verdict: Some(crate::acp::VerdictSource::Disabled),
        stall_policy: None,
    };
    let driver = mj_core::runtime::spawn(async move {
        drive(
            transport,
            spec,
            &mut request_rx,
            event_tx,
            Arc::new(Mutex::new(None)),
            false,
        )
        .await
    });
    request_tx
        .send(CommandRequest::Prompt {
            request_id: "prompt-1".into(),
            prompt: vec![ContentBlock::Text(TextContent::new("go"))],
        })
        .await
        .unwrap();
    loop {
        let method = tokio::time::timeout(std::time::Duration::from_secs(5), observed_rx.recv())
            .await
            .expect("the prompt must reach the bridge")
            .expect("the bridge must keep reporting methods");
        if method == "session/prompt" {
            break;
        }
    }
    request_tx
        .send(CommandRequest::Cancel {
            request_id: "cancel-1".into(),
            steering_prompt: None,
        })
        .await
        .unwrap();
    wait_for_runtime_event(&mut event_rx, |event| {
            matches!(event, RuntimeEvent::CancelApplied { request_id } if request_id == "cancel-1")
        })
        .await;
    tokio::time::advance(CANCEL_ACK_TIMEOUT).await;
    let interrupted = wait_for_runtime_event(&mut event_rx, |event| {
        matches!(
            event,
            RuntimeEvent::CommandInterrupted { request_id, .. } if request_id == "prompt-1"
        )
    })
    .await;
    let RuntimeEvent::CommandInterrupted { message, .. } = interrupted else {
        panic!("expected interrupt: {interrupted:?}");
    };
    assert!(message.contains("60s"), "{message}");
    drop(request_tx);
    let restart = tokio::time::timeout(std::time::Duration::from_secs(5), driver)
        .await
        .expect("runtime exits after an unacked cancel")
        .expect("runtime task does not panic")
        .expect("an unacked cancel restarts instead of failing the runtime");
    assert_eq!(restart, Some(SessionRestart::Resume("scripted".into())));
    bridge.abort();
}

// Hard-won: 410851f: A queued Kimi prompt reached a replacement bridge untracked and desynchronized the relay.
#[tokio::test(start_paused = true)]
async fn a_request_queued_across_a_restart_never_reaches_the_fresh_bridge() {
    fn scripted_spec(resume_session: Option<String>) -> LaunchSpec {
        LaunchSpec {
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
            command: "scripted".into(),
            args: Vec::new(),
            environment: BTreeMap::new(),
            cwd: std::env::current_dir().unwrap(),
            additional_directories: Vec::new(),
            extra_mcp_servers: Vec::new(),
            project_memory: None,
            resume_session,
            native_session_history: NativeSessionHistory::LoadBeforeReplace,
            accepted_config: Default::default(),
            initial_model: None,
            harness: HarnessKind::Kimi,
            execution_policy: ExecutionPolicy::ConfiguredApprovals,
            discovery: false,
            approval_choices: Default::default(),
            acp_activity: AcpActivityClock::default(),
            step_clock: crate::acp::StepClock::default(),
            tools_in_flight: Default::default(),
            terminal_owner: None,
            turn_context: Default::default(),
            verdict: Some(crate::acp::VerdictSource::Disabled),
            stall_policy: None,
        }
    }

    // The first bridge stalls its prompt, so an unacknowledged cancel restarts
    // the harness the way `run_inner` would.
    let (first_client, first_bridge) = tokio::io::duplex(64 * 1024);
    let (first_observed_tx, mut first_observed_rx) = mpsc::unbounded_channel();
    let (_complete_tx, complete_rx) = mpsc::channel(1);
    let first = mj_core::runtime::spawn(stalled_prompt_bridge(
        first_bridge,
        first_observed_tx,
        complete_rx,
    ));
    let (first_read, first_write) = tokio::io::split(first_client);
    let first_transport = ByteStreams::new(first_write.compat_write(), first_read.compat());
    let (request_tx, request_rx) = mpsc::channel(4);
    let (event_tx, mut event_rx) = mpsc::channel(64);
    let first_events = event_tx.clone();
    let first_driver = mj_core::runtime::spawn(async move {
        let mut request_rx = request_rx;
        let result = drive(
            first_transport,
            scripted_spec(None),
            &mut request_rx,
            first_events,
            Arc::new(Mutex::new(None)),
            false,
        )
        .await;
        (result, request_rx)
    });
    request_tx
        .send(CommandRequest::Prompt {
            request_id: "prompt-1".into(),
            prompt: vec![ContentBlock::Text(TextContent::new("go"))],
        })
        .await
        .unwrap();
    let mut first_methods = Vec::new();
    wait_for_bridge_prompt(&mut first_observed_rx, &mut first_methods).await;
    request_tx
        .send(CommandRequest::Cancel {
            request_id: "cancel-1".into(),
            steering_prompt: None,
        })
        .await
        .unwrap();
    wait_for_runtime_event(&mut event_rx, |event| {
            matches!(event, RuntimeEvent::CancelApplied { request_id } if request_id == "cancel-1")
        })
        .await;
    tokio::time::advance(CANCEL_ACK_TIMEOUT).await;
    wait_for_runtime_event(&mut event_rx, |event| {
        matches!(
            event,
            RuntimeEvent::CommandInterrupted { request_id, .. } if request_id == "prompt-1"
        )
    })
    .await;
    let (restart, mut request_rx) = tokio::time::timeout(Duration::from_secs(5), first_driver)
        .await
        .expect("runtime exits after an unacked cancel")
        .expect("runtime task does not panic");
    let restart = restart.expect("an unacked cancel restarts instead of failing the runtime");
    assert_eq!(restart, Some(SessionRestart::Resume("scripted".into())));
    first.abort();

    // The worker queued this before it saw `HarnessRestarting`, so it is
    // already in the set the worker interrupted. The fresh bridge must drop it
    // instead of running it untracked on the reloaded session.
    request_tx
        .send(CommandRequest::Prompt {
            request_id: "late-prompt".into(),
            prompt: vec![ContentBlock::Text(TextContent::new("stale"))],
        })
        .await
        .unwrap();

    let (second_client, second_bridge) = tokio::io::duplex(64 * 1024);
    let (second_observed_tx, mut second_observed_rx) = mpsc::unbounded_channel();
    let second = mj_core::runtime::spawn(prompt_echoing_bridge(second_bridge, second_observed_tx));
    let (second_read, second_write) = tokio::io::split(second_client);
    let second_transport = ByteStreams::new(second_write.compat_write(), second_read.compat());
    let second_driver = mj_core::runtime::spawn(async move {
        drive(
            second_transport,
            scripted_spec(Some("scripted".into())),
            &mut request_rx,
            event_tx,
            Arc::new(Mutex::new(None)),
            true,
        )
        .await
    });
    wait_for_runtime_event(&mut event_rx, |event| {
        matches!(event, RuntimeEvent::SessionConfigured { .. })
    })
    .await;

    // A command dispatched after the worker sees the fresh session does run.
    request_tx
        .send(CommandRequest::Prompt {
            request_id: "after-restart".into(),
            prompt: vec![ContentBlock::Text(TextContent::new("fresh"))],
        })
        .await
        .unwrap();
    wait_for_runtime_event(&mut event_rx, |event| {
        matches!(
            event,
            RuntimeEvent::PromptFinished { request_id, .. } if request_id == "after-restart"
        )
    })
    .await;
    drop(request_tx);
    let restart = tokio::time::timeout(Duration::from_secs(5), second_driver)
        .await
        .expect("the second bridge exits when its requests end")
        .expect("runtime task does not panic")
        .expect("the second bridge must not fail the runtime");
    assert_eq!(restart, None);
    let mut second_methods = Vec::new();
    while let Ok(method) = second_observed_rx.try_recv() {
        second_methods.push(method);
    }
    assert_eq!(
        second_methods,
        vec![
            "initialize".to_owned(),
            "session/load".to_owned(),
            "session/prompt:fresh".to_owned(),
        ],
        "the queued prompt must never reach the fresh bridge"
    );
    second.abort();
}

/// Terminals run real children in real process groups, which only Unix has.
#[cfg(unix)]
mod terminals {
    use super::*;

    /// Every wait carries this bound, so a handler that stalls the dispatch
    /// loop or a child that deadlocks on a full pipe fails the test in
    /// seconds instead of hanging the suite.
    const ANSWER_TIMEOUT: std::time::Duration = std::time::Duration::from_secs(5);

    /// Answers `initialize` and `session/new`, writes the requests a test
    /// scripts, and republishes every answer Hel sends back.
    async fn client_request_bridge(
        stream: tokio::io::DuplexStream,
        mut scripted: mpsc::UnboundedReceiver<serde_json::Value>,
        answers: mpsc::UnboundedSender<serde_json::Value>,
    ) {
        use tokio::io::{AsyncBufReadExt, AsyncWriteExt, BufReader};

        let (read, mut write) = tokio::io::split(stream);
        let mut lines = BufReader::new(read).lines();
        loop {
            let outgoing = tokio::select! {
                line = lines.next_line() => {
                    let Some(line) = line.expect("read bridge input") else {
                        break;
                    };
                    let message: serde_json::Value =
                        serde_json::from_str(&line).expect("bridge input must be JSON-RPC");
                    let Some(method) =
                        message.get("method").and_then(serde_json::Value::as_str)
                    else {
                        // No method: an answer to one of the scripted requests.
                        if answers.send(message).is_err() {
                            break;
                        }
                        continue;
                    };
                    let id = message
                        .get("id")
                        .cloned()
                        .unwrap_or(serde_json::Value::Null);
                    match method {
                        "initialize" => serde_json::json!({
                            "jsonrpc": "2.0", "id": id, "result": {"protocolVersion": 1},
                        }),
                        "session/new" => serde_json::json!({
                            "jsonrpc": "2.0", "id": id, "result": {"sessionId": "scripted"},
                        }),
                        _ => continue,
                    }
                }
                request = scripted.recv() => {
                    let Some(request) = request else {
                        break;
                    };
                    request
                }
            };
            if write
                .write_all(format!("{outgoing}\n").as_bytes())
                .await
                .is_err()
            {
                break;
            }
        }
    }

    /// The agent side of a scripted connection. Answers are collected by
    /// id, so a test can keep one request in flight while it sends others.
    struct ScriptedAgent {
        scripted: mpsc::UnboundedSender<serde_json::Value>,
        answers: mpsc::UnboundedReceiver<serde_json::Value>,
        received: BTreeMap<String, serde_json::Value>,
        sent: usize,
    }

    impl ScriptedAgent {
        fn send(&mut self, method: &str, params: serde_json::Value) -> String {
            self.sent += 1;
            let id = format!("agent-{}", self.sent);
            self.scripted
                .send(serde_json::json!({
                    "jsonrpc": "2.0",
                    "id": id,
                    "method": method,
                    "params": params,
                }))
                .expect("the scripted bridge must accept requests");
            id
        }

        async fn answer(&mut self, id: &str) -> serde_json::Value {
            loop {
                if let Some(answer) = self.received.remove(id) {
                    return answer;
                }
                let answer = tokio::time::timeout(ANSWER_TIMEOUT, self.answers.recv())
                        .await
                        .expect(
                            "Hel must answer every terminal request instead of leaving the agent waiting",
                        )
                        .expect("the bridge must keep publishing answers");
                let answer_id = answer
                    .get("id")
                    .and_then(serde_json::Value::as_str)
                    .expect("an answer must carry the request id")
                    .to_owned();
                self.received.insert(answer_id, answer);
            }
        }

        async fn call(&mut self, method: &str, params: serde_json::Value) -> serde_json::Value {
            let id = self.send(method, params);
            self.answer(&id).await
        }
    }

    struct ScriptedRuntime {
        agent: ScriptedAgent,
        observed: Arc<Mutex<Vec<RuntimeEvent>>>,
        requests: mpsc::Sender<CommandRequest>,
        driver: mj_core::runtime::JoinHandle<Result<Option<SessionRestart>>>,
        bridge: mj_core::runtime::JoinHandle<()>,
        events: mj_core::runtime::JoinHandle<()>,
    }

    impl ScriptedRuntime {
        /// Close the command channel and wait for the runtime to finish,
        /// which is also what tears the terminals down.
        async fn stop(self) {
            drop(self.requests);
            let restart = tokio::time::timeout(ANSWER_TIMEOUT, self.driver)
                .await
                .expect("closing the command channel must end the runtime")
                .expect("the runtime task must not panic")
                .expect("terminal work must not fail the runtime");
            assert_eq!(restart, None);
            self.bridge.abort();
            self.events.abort();
        }
    }

    fn start_scripted_runtime() -> ScriptedRuntime {
        start_scripted_runtime_with_owner(None)
    }

    fn start_scripted_runtime_with_owner(
        terminal_owner: Option<std::sync::Weak<crate::relay::RelayCell>>,
    ) -> ScriptedRuntime {
        start_scripted_runtime_with_pause(terminal_owner, None)
    }

    fn start_scripted_runtime_with_pause(
        terminal_owner: Option<std::sync::Weak<crate::relay::RelayCell>>,
        mut pause: Option<(oneshot::Sender<()>, oneshot::Receiver<()>)>,
    ) -> ScriptedRuntime {
        let (client_stream, bridge_stream) = tokio::io::duplex(64 * 1024);
        let (scripted_tx, scripted_rx) = mpsc::unbounded_channel();
        let (answers_tx, answers_rx) = mpsc::unbounded_channel();
        let bridge = mj_core::runtime::spawn(client_request_bridge(
            bridge_stream,
            scripted_rx,
            answers_tx,
        ));
        let (client_read, client_write) = tokio::io::split(client_stream);
        let transport = ByteStreams::new(client_write.compat_write(), client_read.compat());

        let (request_tx, mut request_rx) = mpsc::channel(4);
        let (event_tx, mut event_rx) = mpsc::channel::<RuntimeEvent>(64);
        // Drain events so a full channel can never be mistaken for silence,
        // and keep them so a test can read what the runtime reported.
        let observed = Arc::new(Mutex::new(Vec::new()));
        let recorder = observed.clone();
        let event_owner = terminal_owner.clone();
        let events = mj_core::runtime::spawn(async move {
            let mut in_flight = BTreeMap::new();
            while let Some(event) = event_rx.recv().await {
                if matches!(&event, RuntimeEvent::SessionUpdate { update } if update.get("sessionUpdate").and_then(serde_json::Value::as_str) == Some("agent_message_chunk"))
                    && let Some((reached, release)) = pause.take()
                {
                    reached.send(()).unwrap();
                    release.await.unwrap();
                }
                if let Some(owner) = event_owner.as_ref().and_then(std::sync::Weak::upgrade) {
                    crate::worker_runtime::record_runtime_event(
                        &owner,
                        &mut in_flight,
                        event.clone(),
                    )
                    .unwrap();
                }
                recorder
                    .lock()
                    .expect("observed events lock poisoned")
                    .push(event);
            }
        });
        let tools_in_flight = terminal_owner
            .as_ref()
            .and_then(std::sync::Weak::upgrade)
            .map(|owner| owner.read_blocking(|owner| owner.tools_in_flight()))
            .unwrap_or_default();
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
            command: "scripted".into(),
            args: Vec::new(),
            environment: BTreeMap::new(),
            cwd: std::env::current_dir().unwrap(),
            additional_directories: Vec::new(),
            extra_mcp_servers: Vec::new(),
            project_memory: None,
            resume_session: None,
            native_session_history: NativeSessionHistory::LoadBeforeReplace,
            accepted_config: Default::default(),
            initial_model: None,
            harness: HarnessKind::Kimi,
            execution_policy: ExecutionPolicy::ConfiguredApprovals,
            discovery: false,
            approval_choices: Default::default(),
            acp_activity: AcpActivityClock::default(),
            step_clock: crate::acp::StepClock::default(),
            tools_in_flight,
            terminal_owner,
            turn_context: Default::default(),
            verdict: Some(crate::acp::VerdictSource::Disabled),
            stall_policy: None,
        };
        let driver = mj_core::runtime::spawn(async move {
            drive(
                transport,
                spec,
                &mut request_rx,
                event_tx,
                Arc::new(Mutex::new(None)),
                false,
            )
            .await
        });
        ScriptedRuntime {
            agent: ScriptedAgent {
                scripted: scripted_tx,
                answers: answers_rx,
                received: BTreeMap::new(),
                sent: 0,
            },
            observed,
            requests: request_tx,
            driver,
            bridge,
            events,
        }
    }

    fn terminal_params(terminal_id: &str) -> serde_json::Value {
        serde_json::json!({"sessionId": "scripted", "terminalId": terminal_id})
    }

    /// Every close report a terminal made. Waits for the first, then keeps
    /// watching: a second report would arrive right behind it.
    async fn terminal_close_reports(
        observed: &Arc<Mutex<Vec<RuntimeEvent>>>,
        terminal_id: &str,
    ) -> Vec<RuntimeEvent> {
        let reports = || {
            observed
                .lock()
                .expect("observed events lock poisoned")
                .iter()
                .filter(|event| {
                    matches!(event, RuntimeEvent::TerminalClosed { terminal_id: id, .. }
                            if id == terminal_id)
                })
                .cloned()
                .collect::<Vec<_>>()
        };
        for _ in 0..100 {
            if !reports().is_empty() {
                break;
            }
            tokio::time::sleep(std::time::Duration::from_millis(20)).await;
        }
        tokio::time::sleep(std::time::Duration::from_millis(200)).await;
        reports()
    }

    async fn create_terminal(agent: &mut ScriptedAgent, params: serde_json::Value) -> String {
        let created = agent.call("terminal/create", params).await;
        assert!(
            created.get("result").is_some(),
            "terminal/create must be answered with a result, not the catch-all's \
                 method-not-found error: {created}"
        );
        created["result"]["terminalId"]
            .as_str()
            .unwrap_or_else(|| panic!("terminal/create must return a terminal id: {created}"))
            .to_owned()
    }

    #[tokio::test]
    async fn quiescence_terminal_create_refuses_before_registration_and_fork() {
        let root = tempfile::tempdir().unwrap();
        let marker = root.path().join("spawned");
        let owner = Arc::new(crate::relay::RelayCell::new(
            crate::relay::DurableRelay::open(root.path(), "terminal-fence", "test").unwrap(),
        ));
        let mut runtime = start_scripted_runtime_with_owner(Some(Arc::downgrade(&owner)));
        let _ = runtime
            .agent
            .call("terminal/output", terminal_params("missing"))
            .await;
        owner.mutation_gate.state.lock().unwrap().quiesced = true;
        let answer = runtime
            .agent
            .call(
                "terminal/create",
                serde_json::json!({
                    "sessionId": "scripted", "command": "/bin/sh",
                    "args": ["-c", format!("touch '{}'", marker.display())]
                }),
            )
            .await;
        assert!(answer.get("error").is_some(), "{answer}");
        assert!(!marker.exists());
        assert!(
            owner
                .read(|relay| relay.operational_state().active_agent_terminals.is_empty())
                .await
        );
        runtime.stop().await;
    }

    #[tokio::test(flavor = "multi_thread", worker_threads = 4)]
    async fn quiescence_terminal_spawn_crossing_cut_waits_then_spoils_it() {
        const CHILD: &str = "MJ_TEST_TERMINAL_CUT_CHILD";
        if std::env::var_os(CHILD).is_none() {
            let mut command = std::process::Command::new(std::env::current_exe().unwrap());
            command.args(["--exact", "acp::tests::terminals::quiescence_terminal_spawn_crossing_cut_waits_then_spoils_it", "--nocapture"])
                .env(CHILD, "1");
            let output = mj_core::subprocess::run_with_input(&mut command, &[]).unwrap();
            assert!(
                output.status.success(),
                "{}",
                String::from_utf8_lossy(&output.stderr)
            );
            return;
        }
        let (reached, waiting) = oneshot::channel();
        let (release, released) = oneshot::channel();
        *crate::acp::drive::TERMINAL_SPAWN_TEST_GATE.lock().unwrap() =
            Some(crate::acp::drive::TerminalSpawnTestGate {
                reached,
                release: released,
            });
        let root = tempfile::tempdir().unwrap();
        let owner = Arc::new(crate::relay::RelayCell::new(
            crate::relay::DurableRelay::open(root.path(), "terminal-cut", "test").unwrap(),
        ));
        let mut runtime = start_scripted_runtime_with_owner(Some(Arc::downgrade(&owner)));
        let _ = runtime
            .agent
            .call("terminal/output", terminal_params("missing"))
            .await;
        let request_id = runtime.agent.send("terminal/create", serde_json::json!({"sessionId":"scripted", "command":"/bin/sh", "args":["-c", "sleep 30"]}));
        tokio::time::timeout(ANSWER_TIMEOUT, waiting)
            .await
            .unwrap()
            .unwrap();
        tokio::time::timeout(ANSWER_TIMEOUT, async {
            loop {
                if runtime
                    .observed
                    .lock()
                    .unwrap()
                    .iter()
                    .any(|event| matches!(event, RuntimeEvent::TerminalStarted { .. }))
                {
                    break;
                }
                tokio::time::sleep(std::time::Duration::from_millis(5)).await;
            }
        })
        .await
        .unwrap();
        let cut = owner
            .write(|state| crate::relay::test_support::ready_checkpoint(state, "barrier-1"))
            .await;
        let (_events, receiver) = crate::runtime_event_channel::channel(1);
        let gate = receiver.gate.as_ref().unwrap().clone();
        let mutation = owner.mutation_gate.clone();
        let request = crate::relay::RelayRequest::RequestQuiesce {
            operation: "operation".into(),
            checkout: root.path().into(),
            child_sessions: vec![],
            barrier_command_id: "barrier-1".into(),
            expected: cut,
        };
        let test_gate = gate.clone();
        let test_mutation = mutation.clone();
        let next = request.clone();
        assert!(matches!(
            owner
                .write(move |state| crate::worker_runtime::try_accept_quiesce(
                    state,
                    &test_gate,
                    &test_mutation,
                    next
                ))
                .await,
            crate::worker_runtime::QuiesceAttempt::DrainMore
        ));
        release.send(()).unwrap();
        let answer = runtime.agent.answer(&request_id).await;
        let terminal = answer["result"]["terminalId"]
            .as_str()
            .unwrap_or_else(|| panic!("terminal did not start: {answer}"))
            .to_owned();
        tokio::time::timeout(ANSWER_TIMEOUT, async {
            while mutation.state.lock().unwrap().in_flight != 0 {
                tokio::task::yield_now().await;
            }
        })
        .await
        .unwrap();
        let decision = owner
            .write(move |state| {
                crate::worker_runtime::try_accept_quiesce(state, &gate, &mutation, request)
            })
            .await;
        assert!(
            matches!(decision, crate::worker_runtime::QuiesceAttempt::Answer(body, None) if matches!(*body, crate::relay::RelayResponseBody::Error { error: crate::relay::RelayProtocolError { code: crate::relay::RelayErrorCode::InvalidState, .. } }))
        );
        runtime
            .agent
            .call("terminal/kill", terminal_params(&terminal))
            .await;
        runtime.stop().await;
    }

    // Hard-won: 1f0ee89: synchronous terminal card admission overtook an earlier ACP chunk.
    #[tokio::test]
    async fn terminal_admission_preserves_queued_assistant_output_order() {
        let root = tempfile::tempdir().unwrap();
        let owner = Arc::new(crate::relay::RelayCell::new(
            crate::relay::DurableRelay::open(root.path(), "terminal-order", "test").unwrap(),
        ));
        let (reached, paused) = oneshot::channel();
        let (release, resumed) = oneshot::channel();
        let mut runtime = start_scripted_runtime_with_pause(
            Some(Arc::downgrade(&owner)),
            Some((reached, resumed)),
        );
        runtime.agent.scripted.send(serde_json::json!({
            "jsonrpc":"2.0", "method":"session/update", "params":{"sessionId":"scripted", "update":{
                "sessionUpdate":"agent_message_chunk", "content":{"type":"text","text":"Introducing the terminal"}
            }}
        })).unwrap();
        tokio::time::timeout(ANSWER_TIMEOUT, paused)
            .await
            .unwrap()
            .unwrap();
        let terminal = create_terminal(
            &mut runtime.agent,
            serde_json::json!({
                "sessionId":"scripted", "command":"/bin/sh", "args":["-c", "sleep 600"]
            }),
        )
        .await;
        let mut cut = owner.write(|owner| owner.reserve_live_baseline()).await;
        assert!(
            cut.try_recv().is_err(),
            "inventory blocks the cut before the FIFO is drained"
        );
        release.send(()).unwrap();
        runtime
            .agent
            .call("terminal/kill", terminal_params(&terminal))
            .await;
        tokio::time::timeout(ANSWER_TIMEOUT, cut)
            .await
            .unwrap()
            .unwrap()
            .unwrap();
        let events = owner
            .read(|owner| owner.events_after(0, crate::relay::RELAY_EVENT_GENESIS_DIGEST))
            .await
            .unwrap();
        let chunk = events.iter().position(|event| matches!(&event.observation, mj_core::relay::RelayObservation::SessionUpdate { update } if matches!(update.as_ref(), SessionUpdate::AgentMessageChunk(_)))).unwrap();
        let card = events.iter().position(|event| matches!(&event.observation, mj_core::relay::RelayObservation::SessionUpdate { update } if matches!(update.as_ref(), SessionUpdate::ToolCall(_)))).unwrap();
        assert!(
            chunk < card,
            "a later terminal card cannot precede the queued introduction"
        );
        runtime.stop().await;
    }

    // Hard-won: 9a72411: a failed synthetic terminal opened an idle Claude turn with no result.
    #[tokio::test]
    async fn terminal_spawn_failure_releases_its_cut_registration() {
        let root = tempfile::tempdir().unwrap();
        let owner = Arc::new(crate::relay::RelayCell::new(
            crate::relay::DurableRelay::open(root.path(), "terminal-adoption", "test").unwrap(),
        ));
        owner
            .write(|owner| owner.set_turn_verdict_harness(mj_core::config::HarnessKind::Claude))
            .await;
        let mut runtime = start_scripted_runtime_with_owner(Some(Arc::downgrade(&owner)));
        let terminal = create_terminal(
            &mut runtime.agent,
            serde_json::json!({
                "sessionId":"scripted", "command":"/bin/sh", "args":["-c", "sleep 600"]
            }),
        )
        .await;
        let mut cut = owner.write(|owner| owner.reserve_live_baseline()).await;
        assert!(cut.try_recv().is_err());
        let failed = runtime.agent.call("terminal/create", serde_json::json!({
            "sessionId":"scripted", "command":"/bin/sh", "args":["-c", "exit 0"], "cwd":root.path().join("missing-directory")
        })).await;
        assert!(failed.get("error").is_some(), "{failed}");
        tokio::time::timeout(ANSWER_TIMEOUT, async {
            while owner
                .read(|owner| owner.operational_state().active_agent_terminals.len())
                .await
                != 1
            {
                tokio::task::yield_now().await;
            }
        })
        .await
        .unwrap();
        assert_eq!(
            owner
                .read(|owner| owner.operational_state().active_agent_terminals.len())
                .await,
            1
        );
        assert!(cut.try_recv().is_err());
        let stopped = runtime
            .agent
            .call("terminal/kill", terminal_params(&terminal))
            .await;
        assert!(stopped.get("result").is_some(), "{stopped}");
        let cut = tokio::time::timeout(ANSWER_TIMEOUT, cut)
            .await
            .unwrap()
            .unwrap()
            .unwrap();
        assert!(cut.state.active_agent_terminals.is_empty());
        assert!(owner.read(|owner| owner.tools_in_flight().is_empty()).await);
        runtime.stop().await;
    }

    #[tokio::test]
    async fn a_disappeared_terminal_owner_refuses_spawn() {
        let root = tempfile::tempdir().unwrap();
        let owner = Arc::new(crate::relay::RelayCell::new(
            crate::relay::DurableRelay::open(root.path(), "terminal-adoption", "test").unwrap(),
        ));
        let weak = Arc::downgrade(&owner);
        drop(owner);
        let mut runtime = start_scripted_runtime_with_owner(Some(weak));
        let marker = root.path().join("must-not-spawn");
        let failed = runtime.agent.call("terminal/create", serde_json::json!({
            "sessionId":"scripted", "command":"/bin/sh", "args":["-c", format!("touch {}", mj_core::targets::posix_quote(&marker.to_string_lossy()))]
        })).await;
        assert!(failed.get("error").is_some(), "{failed}");
        assert!(failed.to_string().contains("relay owner is gone"));
        assert!(!marker.exists());
        runtime.stop().await;
    }

    #[tokio::test]
    async fn terminal_output_keeps_the_last_bytes_when_a_child_exceeds_the_limit() {
        let mut runtime = start_scripted_runtime();
        // 512 KiB is far past the 64 KiB pipe buffer: a supervisor that did
        // not drain the pipes while the child ran would block it forever,
        // and the answer timeouts would report that as a failure.
        let script = "data=0123456789abcdef; \
                          while [ ${#data} -lt 524288 ]; do data=\"$data$data\"; done; \
                          printf '%s' \"$data\"; printf 'TAIL-MARKER'";
        let limit = 8 * 1024;
        let terminal_id = create_terminal(
            &mut runtime.agent,
            serde_json::json!({
                "sessionId": "scripted",
                "command": "/bin/sh",
                "args": ["-c", script],
                "outputByteLimit": limit,
            }),
        )
        .await;

        let exited = runtime
            .agent
            .call("terminal/wait_for_exit", terminal_params(&terminal_id))
            .await;
        assert_eq!(exited["result"]["exitCode"], 0, "{exited}");

        let output = runtime
            .agent
            .call("terminal/output", terminal_params(&terminal_id))
            .await;
        let text = output["result"]["output"]
            .as_str()
            .unwrap_or_else(|| panic!("terminal/output must serve text: {output}"));
        assert!(
            text.len() <= limit,
            "served {} bytes for a {limit} byte limit",
            text.len()
        );
        assert!(
            text.ends_with("TAIL-MARKER"),
            "the retained output must be the tail, ended with {:?}",
            &text[text.len().saturating_sub(32)..]
        );
        assert_eq!(output["result"]["truncated"], true, "{output}");

        runtime.stop().await;
    }

    #[tokio::test]
    async fn terminal_kill_reports_the_signal_and_keeps_output_readable() {
        let mut runtime = start_scripted_runtime();
        let terminal_id = create_terminal(
            &mut runtime.agent,
            serde_json::json!({
                "sessionId": "scripted",
                "command": "printf running; exec sleep 300",
                "args": [],
            }),
        )
        .await;

        // The wait stays outstanding while the terminal runs: an inline
        // wait would stall the dispatch loop and nothing below could be
        // answered.
        let waiting = runtime
            .agent
            .send("terminal/wait_for_exit", terminal_params(&terminal_id));
        let mut running = String::new();
        for _ in 0..100 {
            let polled = runtime
                .agent
                .call("terminal/output", terminal_params(&terminal_id))
                .await;
            running = polled["result"]["output"]
                .as_str()
                .unwrap_or_default()
                .to_owned();
            if running == "running" {
                break;
            }
            tokio::time::sleep(std::time::Duration::from_millis(20)).await;
        }
        assert_eq!(running, "running", "a live terminal must serve its output");

        let killed = runtime
            .agent
            .call("terminal/kill", terminal_params(&terminal_id))
            .await;
        assert!(killed.get("result").is_some(), "{killed}");

        let exited = runtime.agent.answer(&waiting).await;
        assert_eq!(exited["result"]["signal"], "SIGKILL", "{exited}");
        assert!(
            exited["result"].get("exitCode").is_none(),
            "a killed terminal has no exit code: {exited}"
        );

        // A kill does not release the terminal.
        let after = runtime
            .agent
            .call("terminal/output", terminal_params(&terminal_id))
            .await;
        assert_eq!(after["result"]["output"], "running");
        assert_eq!(after["result"]["exitStatus"]["signal"], "SIGKILL");

        let released = runtime
            .agent
            .call("terminal/release", terminal_params(&terminal_id))
            .await;
        assert!(released.get("result").is_some(), "{released}");

        // The transcript gets one report per terminal, from whichever of
        // kill, release, or teardown reaped the child.
        let observed = runtime.observed.clone();
        runtime.stop().await;
        let reports = terminal_close_reports(&observed, &terminal_id).await;
        assert_eq!(
            reports.len(),
            1,
            "a killed and released terminal must report its close once: {reports:?}"
        );
        let RuntimeEvent::TerminalClosed { output, signal, .. } = &reports[0] else {
            panic!("expected a terminal close report: {reports:?}");
        };
        assert_eq!(output, "running");
        assert_eq!(signal.as_deref(), Some("SIGKILL"));
    }

    #[tokio::test]
    async fn cancel_kills_live_client_terminals() {
        let mut runtime = start_scripted_runtime();
        let terminal_id = create_terminal(
            &mut runtime.agent,
            serde_json::json!({
                "sessionId": "scripted",
                "command": "printf running; exec sleep 300",
                "args": [],
            }),
        )
        .await;

        let waiting = runtime
            .agent
            .send("terminal/wait_for_exit", terminal_params(&terminal_id));
        let mut running = String::new();
        for _ in 0..100 {
            let polled = runtime
                .agent
                .call("terminal/output", terminal_params(&terminal_id))
                .await;
            running = polled["result"]["output"]
                .as_str()
                .unwrap_or_default()
                .to_owned();
            if running == "running" {
                break;
            }
            tokio::time::sleep(std::time::Duration::from_millis(20)).await;
        }
        assert_eq!(running, "running");

        runtime
            .requests
            .send(CommandRequest::Cancel {
                request_id: "cancel-terminals".into(),
                steering_prompt: None,
            })
            .await
            .unwrap();

        let exited = tokio::time::timeout(ANSWER_TIMEOUT, runtime.agent.answer(&waiting))
            .await
            .expect("cancel must kill the terminal so wait_for_exit can finish");
        assert_eq!(exited["result"]["signal"], "SIGKILL", "{exited}");

        runtime.stop().await;
    }

    /// A process still visible but already dead — a zombie waiting for its
    /// parent — counts as gone; the parent died with it.
    fn process_is_gone(pid: i32) -> bool {
        // SAFETY: signal 0 only probes whether the process exists.
        if unsafe { libc::kill(pid, 0) } != 0 {
            return true;
        }
        std::fs::read_to_string(format!("/proc/{pid}/stat"))
            .ok()
            .and_then(|stat| {
                stat.rsplit(')')
                    .next()
                    .map(|rest| rest.trim_start().starts_with('Z'))
            })
            .unwrap_or(false)
    }

    /// A shell that keeps a grandchild alive and publishes both pids, so a
    /// test can prove a kill reached the whole process group rather than
    /// only the shell Hel spawned.
    async fn start_terminal_with_a_grandchild(
        runtime: &mut ScriptedRuntime,
        pids_path: &std::path::Path,
    ) -> Vec<i32> {
        let script = format!(
            "sleep 300 & printf '%s %s' \"$$\" \"$!\" > '{}'; wait",
            pids_path.display()
        );
        create_terminal(
            &mut runtime.agent,
            serde_json::json!({
                "sessionId": "scripted",
                "command": "/bin/sh",
                "args": ["-c", script],
            }),
        )
        .await;

        let mut pids = Vec::new();
        for _ in 0..250 {
            if let Ok(recorded) = std::fs::read_to_string(pids_path) {
                pids = recorded
                    .split_whitespace()
                    .filter_map(|pid| pid.parse::<i32>().ok())
                    .collect();
                if pids.len() == 2 {
                    break;
                }
            }
            tokio::time::sleep(std::time::Duration::from_millis(20)).await;
        }
        assert_eq!(pids.len(), 2, "the terminal must report both of its pids");
        pids
    }

    async fn assert_processes_are_gone(pids: &[i32]) {
        for pid in pids {
            let mut gone = false;
            for _ in 0..250 {
                if process_is_gone(*pid) {
                    gone = true;
                    break;
                }
                tokio::time::sleep(std::time::Duration::from_millis(20)).await;
            }
            assert!(gone, "process {pid} survived the runtime that started it");
        }
    }

    #[tokio::test]
    async fn runtime_teardown_kills_terminal_process_groups() {
        let temp = tempfile::tempdir().unwrap();
        let pids_path = temp.path().join("pids");
        let mut runtime = start_scripted_runtime();
        // Nothing killed or released this terminal: teardown owns it.
        let pids = start_terminal_with_a_grandchild(&mut runtime, &pids_path).await;

        runtime.stop().await;

        assert_processes_are_gone(&pids).await;
    }

    #[tokio::test]
    async fn dropping_the_connection_kills_terminal_process_groups() {
        let temp = tempfile::tempdir().unwrap();
        let pids_path = temp.path().join("pids");
        let mut runtime = start_scripted_runtime();
        let pids = start_terminal_with_a_grandchild(&mut runtime, &pids_path).await;

        // A bridge that dies mid-session leaves the runtime dropping the
        // whole connection rather than ending its command loop, so orderly
        // teardown never runs and the terminals still must not survive.
        runtime.driver.abort();

        assert_processes_are_gone(&pids).await;
        runtime.bridge.abort();
        runtime.events.abort();
    }
}

#[cfg(unix)]
// Hard-won: 14b4b00de: a replacement bridge exiting before its first prompt reloaded the unwritten thread and aborted
#[tokio::test]
async fn unused_codex_bridge_restarts_with_a_new_thread() {
    codex_bridge_restart_preserves_only_used_threads(false).await;
}

#[cfg(unix)]
#[tokio::test]
async fn codex_bridge_restarts_with_the_used_thread_even_if_the_prompt_reply_was_lost() {
    codex_bridge_restart_preserves_only_used_threads(true).await;
}

#[cfg(unix)]
async fn codex_bridge_restart_preserves_only_used_threads(send_prompt: bool) {
    let temp = tempfile::tempdir().unwrap();
    let launches = temp.path().join("launches");
    let exit_requested = temp.path().join("exit-requested");
    let script = temp.path().join("codex_persistence.py");
    std::fs::write(&script, format!(r#"
import json, os, sys, time
launches = {launches:?}
exit_requested = {exit_requested:?}
used = {send_prompt}
launch = int(open(launches).read()) + 1 if os.path.exists(launches) else 1
with open(launches, "w") as counter:
    counter.write(str(launch))

def write(payload):
    print(json.dumps(payload), flush=True)

for line in sys.stdin:
    request = json.loads(line)
    ident = request.get("id")
    method = request.get("method")
    if method == "initialize":
        result = {{"protocolVersion": 1, "agentCapabilities": {{"loadSession": True}}, "_meta": {{"jetbrains": {{"air": {{"version": 1, "capabilities": ["nativeSubagentSessions"]}}}}}}}}
    elif method in ("session/new", "session/load", "session/resume"):
        if not used and method != "session/new":
            thread = request["params"]["sessionId"]
            write({{"jsonrpc": "2.0", "id": ident, "error": {{"code": -32603, "message": "Internal error", "data": {{"details": f"thread not loaded: {{thread}}"}}}}}})
            continue
        assert method == ("session/load" if launch > 1 and used else "session/new"), request
        result = {{"sessionId": "original" if used else f"thread-{{launch}}",
                   "modes": {{"currentModeId": "agent", "availableModes": [{{"id": "agent", "name": "Guardian"}}]}}}}
        write({{"jsonrpc": "2.0", "id": ident, "result": result}})
        continue
    elif method == "session/prompt":
        if used:
            assert launch == 1
            # Crash after consuming the prompt, before replying.
            break
        assert launch == 2 and request["params"]["sessionId"] == "thread-2", request
        write({{"jsonrpc": "2.0", "method": "session/update", "params": {{
            "sessionId": request["params"]["sessionId"],
            "update": {{"sessionUpdate": "agent_message_chunk",
                       "content": {{"type": "text", "text": "recovered reply"}}}}}}}})
        result = {{"stopReason": "end_turn"}}
    else:
        result = {{}}
    if ident is not None:
        write({{"jsonrpc": "2.0", "id": ident, "result": result}})
    if method == "session/set_mode" and not used and launch == 1:
        # Wait until the runtime has published this open before exiting.
        while not os.path.exists(exit_requested):
            time.sleep(0.01)
        break
"#, send_prompt = if send_prompt { "True" } else { "False" })).unwrap();
    let (request_tx, request_rx) = mpsc::channel(4);
    let (event_tx, mut event_rx) = mpsc::channel(64);
    let runtime = mj_core::runtime::spawn(run(
        LaunchSpec {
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
            command: "python3".into(),
            args: vec![script.to_string_lossy().into_owned()],
            environment: BTreeMap::new(),
            cwd: temp.path().to_path_buf(),
            additional_directories: Vec::new(),
            extra_mcp_servers: Vec::new(),
            project_memory: None,
            resume_session: (!send_prompt).then(|| "unused".into()),
            native_session_history: if send_prompt {
                NativeSessionHistory::LoadBeforeReplace
            } else {
                NativeSessionHistory::CreatedHereUnused
            },
            accepted_config: Default::default(),
            initial_model: None,
            harness: HarnessKind::Codex,
            execution_policy: ExecutionPolicy::ConfiguredApprovals,
            discovery: false,
            approval_choices: Default::default(),
            acp_activity: AcpActivityClock::default(),
            step_clock: crate::acp::StepClock::default(),
            tools_in_flight: Default::default(),
            terminal_owner: None,
            turn_context: Default::default(),
            verdict: Some(crate::acp::VerdictSource::Disabled),
            stall_policy: None,
        },
        request_rx,
        event_tx,
    ));
    let mut opened = Vec::new();
    let mut prompt_sent = false;
    let mut replay = Vec::new();
    let mut restart_messages = Vec::new();
    loop {
        let event = tokio::time::timeout(std::time::Duration::from_secs(10), event_rx.recv())
            .await
            .expect("the replacement bridge must become ready")
            .expect("the runtime must survive the first bridge's death");
        match event {
            RuntimeEvent::NativeAgent { event } => replay.push(event),
            RuntimeEvent::HarnessRestarting { message, .. } => restart_messages.push(message),
            RuntimeEvent::SessionStarted {
                native_session_id,
                resumed,
                replaced_unused_native_session_id,
                ..
            } => {
                opened.push((
                    native_session_id,
                    resumed,
                    replaced_unused_native_session_id,
                ));
            }
            RuntimeEvent::SessionConfigured { .. } => {
                if send_prompt && opened.len() == 2 {
                    break;
                }
                if !send_prompt && opened.len() == 1 {
                    std::fs::write(&exit_requested, "").unwrap();
                } else if !prompt_sent {
                    request_tx
                        .send(CommandRequest::Prompt {
                            request_id: "prompt-1".into(),
                            prompt: vec![ContentBlock::Text(TextContent::new("do work"))],
                        })
                        .await
                        .unwrap();
                    prompt_sent = true;
                }
            }
            RuntimeEvent::PromptFinished {
                request_id,
                stop_reason,
                ..
            } if request_id == "prompt-1" && !send_prompt => {
                assert_eq!(stop_reason, "EndTurn");
                break;
            }
            RuntimeEvent::Stopped => {
                panic!("runtime stopped instead of recovering: {:?}", runtime.await)
            }
            _ => {}
        }
    }
    assert_eq!(
        opened,
        if send_prompt {
            vec![
                ("original".into(), false, None),
                ("original".into(), true, None),
            ]
        } else {
            vec![
                ("thread-1".into(), false, Some("unused".into())),
                ("thread-2".into(), false, Some("unused".into())),
            ]
        }
    );
    assert_eq!(
        restart_messages,
        [if send_prompt {
            "ACP bridge exited; reloading the native session"
        } else {
            "The agent stopped before its first prompt; restarting with a new empty thread."
        }]
    );
    assert_eq!(
        replay,
        if send_prompt {
            vec![
                mj_core::native_agent::NativeAgentEvent::ReplayBegin,
                mj_core::native_agent::NativeAgentEvent::ReplayCommit,
            ]
        } else {
            vec![
                mj_core::native_agent::NativeAgentEvent::ReplayBegin,
                mj_core::native_agent::NativeAgentEvent::ReplayCommit,
                mj_core::native_agent::NativeAgentEvent::ReplayBegin,
                mj_core::native_agent::NativeAgentEvent::ReplayCommit,
            ]
        }
    );
    drop(request_tx);
    tokio::time::timeout(std::time::Duration::from_secs(5), runtime)
        .await
        .unwrap()
        .unwrap()
        .unwrap();
}

/// A replacement bridge is a fresh harness process, and Codex builds the
/// resumed thread's MCP set out of the `session/resume` request alone, so the
/// delegation server has to be stated again at every launch. Without this the
/// session's `mcp__mj_agents__*` tools disappeared after the first daemon or
/// bridge restart (#1085).
#[cfg(unix)]
#[tokio::test]
async fn a_relaunched_codex_session_keeps_delegation_and_history_tools() {
    let temp = tempfile::tempdir().unwrap();
    let marker = temp.path().join("second-bridge");
    let opens = temp.path().join("opens.txt");
    let script = temp.path().join("restarting_codex.py");
    std::fs::write(
        &script,
        format!(
            r#"
import json, os, sys, time
marker = {marker:?}
opens = {opens:?}

def write(payload):
    sys.stdout.write(json.dumps(payload) + "\n")
    sys.stdout.flush()

second = os.path.exists(marker)
mode = {{"id": "interaction_mode", "name": "Mode", "category": "mode",
        "type": "select", "currentValue": "agent",
        "options": [{{"value": "agent", "name": "Agent"}}]}}
for line in sys.stdin:
    request = json.loads(line)
    method, ident = request.get("method"), request.get("id")
    if ident is None:
        continue
    if method == "initialize":
        write({{"jsonrpc": "2.0", "id": ident, "result": {{
            "protocolVersion": 1,
            "agentCapabilities": {{"loadSession": True,
                                  "sessionCapabilities": {{"resume": {{}}}}}}}}}})
        continue
    if method in ("session/new", "session/resume", "session/load"):
        servers = request.get("params", {{}}).get("mcpServers")
        names = "none" if servers is None else ",".join(
            server["name"] for server in servers)
        with open(opens, "a") as log:
            log.write(method + " " + names + "\n")
        write({{"jsonrpc": "2.0", "id": ident, "result": {{
            "sessionId": "scripted", "configOptions": [mode],
            "modes": {{"currentModeId": "agent",
                      "availableModes": [{{"id": "agent", "name": "Agent"}}]}}}}}})
        continue
    if method == "session/set_config_option":
        write({{"jsonrpc": "2.0", "id": ident, "result": {{"configOptions": [mode]}}}})
        continue
    if method == "session/prompt":
        if not second:
            # The bridge dies on a thread that has been used, the way it does
            # when the daemon restarts underneath a live session.
            open(marker, "w").close()
            time.sleep(0.2)
            break
        write({{"jsonrpc": "2.0", "method": "session/update", "params": {{
            "sessionId": "scripted",
            "update": {{"sessionUpdate": "agent_message_chunk",
                       "content": {{"type": "text", "text": "ok"}}}}}}}})
        write({{"jsonrpc": "2.0", "id": ident, "result": {{"stopReason": "end_turn"}}}})
        continue
    write({{"jsonrpc": "2.0", "id": ident, "result": {{}}}})
"#,
        ),
    )
    .unwrap();

    let (request_tx, request_rx) = mpsc::channel(1);
    let (event_tx, mut event_rx) = mpsc::channel(64);
    let spec = LaunchSpec {
        operator_away: Default::default(),
        imported_logins: None,
        login_identity: Default::default(),
        bridge_spec_path: None,
        subagent_policy: mj_core::subagent::SubagentPolicy::Native,
        managed_subagent: false,
        instruction_role: None,
        util_mcp_socket: None,
        subagent_mcp_socket: Some(SubagentMcpSocket {
            path: temp.path().join("subagents.sock"),
            role: SubagentMcpRole::Parent,
            oracle: false,
            orchestrators_enabled: false,
            subtle_subagents: true,
            review_tools: false,
            profile_registration: false,
        }),
        clear_context_request: None,
        context_restore: None,
        goal_recovery: Default::default(),
        command: "python3".into(),
        args: vec![script.to_string_lossy().into_owned()],
        environment: BTreeMap::new(),
        cwd: temp.path().to_path_buf(),
        additional_directories: Vec::new(),
        extra_mcp_servers: Vec::new(),
        project_memory: Some(ProjectMemoryLaunchConfig {
            history_socket: None,
            project_key: "project".into(),
            root: temp.path().join("memory"),
            baseline_root: temp.path().join("baseline"),
            repository_roots: BTreeMap::new(),
            mcp_delivery: ProjectMemoryMcpDelivery::Acp,
        }),
        resume_session: None,
        native_session_history: NativeSessionHistory::LoadBeforeReplace,
        accepted_config: Default::default(),
        initial_model: None,
        harness: HarnessKind::Codex,
        execution_policy: ExecutionPolicy::ConfiguredApprovals,
        discovery: false,
        approval_choices: Default::default(),
        acp_activity: AcpActivityClock::default(),
        step_clock: crate::acp::StepClock::default(),
        tools_in_flight: Default::default(),
        terminal_owner: None,
        turn_context: Default::default(),
        verdict: Some(crate::acp::VerdictSource::Disabled),
        stall_policy: None,
    };
    let runtime = mj_core::runtime::spawn(run(spec, request_rx, event_tx));

    let mut started = Vec::new();
    let mut prompt_sent = false;
    loop {
        let event = tokio::time::timeout(std::time::Duration::from_secs(10), event_rx.recv())
            .await
            .expect("ACP runtime keeps reporting")
            .expect("event channel stays open");
        match event {
            RuntimeEvent::SessionStarted { resumed, .. } => started.push(resumed),
            RuntimeEvent::SessionConfigured { .. } => {
                if started.len() == 2 {
                    break;
                }
                if !prompt_sent {
                    // A thread is only resumed once it has been used.
                    request_tx
                        .send(CommandRequest::Prompt {
                            request_id: "prompt-1".into(),
                            prompt: vec![ContentBlock::Text(TextContent::new("do work"))],
                        })
                        .await
                        .unwrap();
                    prompt_sent = true;
                }
            }
            RuntimeEvent::Stopped => panic!("the worker stopped instead of relaunching"),
            _ => {}
        }
    }
    assert_eq!(started, vec![false, true], "the second open is a resume");

    drop(request_tx);
    tokio::time::timeout(std::time::Duration::from_secs(10), runtime)
        .await
        .expect("closing the command channel must end the runtime")
        .expect("runtime task does not panic")
        .expect("a relaunched bridge must not fail the worker");

    assert_eq!(
        std::fs::read_to_string(&opens).unwrap(),
        "session/new mj-agents,mj-memory\nsession/resume mj-agents,mj-memory\n",
        "every launch must carry delegation and history servers"
    );
}

// Hard-won: bd326e2bb: Bridge startup and recovery can exceed five seconds under parallel I/O load.
#[cfg(unix)]
#[tokio::test]
async fn dead_bridge_after_session_start_reloads_the_native_session() {
    let temp = tempfile::tempdir().unwrap();
    let marker = temp.path().join("second-bridge");
    let script = temp.path().join("dying_acp.py");
    std::fs::write(
        &script,
        format!(
            r#"
import json, os, sys
marker = {marker:?}

def read():
    line = sys.stdin.readline()
    return json.loads(line) if line else None

def write(payload):
    sys.stdout.write(json.dumps(payload) + "\n")
    sys.stdout.flush()

second = os.path.exists(marker)
while True:
    request = read()
    if request is None:
        break
    method = request.get("method")
    ident = request.get("id")
    if method == "initialize":
        write({{"jsonrpc": "2.0", "id": ident, "result": {{"protocolVersion": 1}}}})
    elif method in ("session/new", "session/load"):
        servers = request.get("params", {{}}).get("mcpServers", [])
        if method == "session/new":
            assert len(servers) == 1, request
        else:
            assert [server['name'] for server in servers] == ['mj-memory'], request
            write({{"jsonrpc": "2.0", "method": "session/update", "params": {{
                "sessionId": "scripted",
                "update": {{
                    "sessionUpdate": "agent_message_chunk",
                    "content": {{"type": "text", "text": "replayed old history"}}
                }}
            }}}})
        write({{"jsonrpc": "2.0", "id": ident, "result": {{"sessionId": "scripted"}}}})
        if method == "session/load":
            # Codex can finish dispatching an old tool completion after the
            # load response. Its creation belongs to pre-resume history and
            # was intentionally not injected into this connection.
            write({{"jsonrpc": "2.0", "method": "session/update", "params": {{
                "sessionId": "scripted",
                "update": {{
                    "sessionUpdate": "tool_call_update",
                    "toolCallId": "old-wait-tool",
                    "status": "completed",
                    "title": "wait"
                }}
            }}}})
        if not second:
            open(marker, "w").close()
            import time
            time.sleep(0.2)
            break
    elif ident is not None:
        write({{"jsonrpc": "2.0", "id": ident, "result": {{}}}})
"#,
        ),
    )
    .unwrap();

    let (request_tx, request_rx) = mpsc::channel(1);
    let (event_tx, mut event_rx) = mpsc::channel(64);
    let profile = temp.path().join("profile");
    std::fs::create_dir_all(&profile).unwrap();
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
        command: "python3".into(),
        args: vec![script.to_string_lossy().into_owned()],
        environment: BTreeMap::from([(
            "KIMI_CODE_HOME".into(),
            profile.to_string_lossy().into_owned(),
        )]),
        cwd: temp.path().to_path_buf(),
        additional_directories: Vec::new(),
        extra_mcp_servers: Vec::new(),
        project_memory: Some(ProjectMemoryLaunchConfig {
            history_socket: None,
            project_key: "abc".into(),
            root: temp.path().join("memory"),
            baseline_root: temp.path().join("baseline"),
            repository_roots: BTreeMap::new(),
            mcp_delivery: ProjectMemoryMcpDelivery::Acp,
        }),
        resume_session: None,
        native_session_history: NativeSessionHistory::LoadBeforeReplace,
        accepted_config: Default::default(),
        initial_model: None,
        harness: HarnessKind::Kimi,
        execution_policy: ExecutionPolicy::ConfiguredApprovals,
        discovery: false,
        approval_choices: Default::default(),
        acp_activity: AcpActivityClock::default(),
        step_clock: crate::acp::StepClock::default(),
        tools_in_flight: Default::default(),
        terminal_owner: None,
        turn_context: Default::default(),
        verdict: Some(crate::acp::VerdictSource::Disabled),
        stall_policy: None,
    };
    let runtime = mj_core::runtime::spawn(run(spec, request_rx, event_tx));

    let mut started = Vec::new();
    let mut saw_reload = false;
    let mut capability_updates = 0;
    loop {
        let event = tokio::time::timeout(crate::test_support::IO_TIMEOUT, event_rx.recv())
            .await
            .expect("ACP runtime keeps reporting")
            .expect("event channel stays open");
        match event {
            RuntimeEvent::SessionStarted {
                native_session_id,
                resumed,
                ..
            } => {
                assert_eq!(native_session_id, "scripted");
                started.push(resumed);
                if started.len() == 2 {
                    break;
                }
            }
            RuntimeEvent::HarnessRestarting { message, .. } => {
                assert!(
                    message.contains("reloading the native session"),
                    "{message}"
                );
                saw_reload = true;
            }
            RuntimeEvent::SessionUpdate { update } => {
                assert_eq!(
                    update,
                    serde_json::json!({"sessionUpdate":"session_info_update", "_meta":{"mjGoalCapability":null}}),
                    "resume replay leaked into the relay: {update}"
                );
                capability_updates += 1;
            }
            RuntimeEvent::Stopped => panic!("worker stopped before reloading the session"),
            _ => {}
        }
    }
    assert_eq!(
        capability_updates, 2,
        "each bridge refreshes its goal controls"
    );
    assert!(saw_reload, "a dead bridge after session start must reload");
    assert_eq!(started, vec![false, true], "the second open is a resume");

    drop(request_tx);
    tokio::time::timeout(crate::test_support::IO_TIMEOUT, runtime)
        .await
        .expect("closing the command channel must end the runtime")
        .expect("runtime task does not panic")
        .expect("a recovered bridge must not fail the worker");
}

// Hard-won: 410851f2d: Bridge startup is not bounded by the five-second fixture wait.
#[cfg(unix)]
#[tokio::test]
async fn an_acknowledged_cancel_keeps_the_running_bridge() {
    let temp = tempfile::tempdir().unwrap();
    let initializes = temp.path().join("initializes");
    let script = temp.path().join("cancelled_acp.py");
    std::fs::write(
        &script,
        format!(
            r#"
import json, sys
initializes = {initializes:?}

def read():
    line = sys.stdin.readline()
    return json.loads(line) if line else None

def write(payload):
    sys.stdout.write(json.dumps(payload) + "\n")
    sys.stdout.flush()

prompts = 0
while True:
    request = read()
    if request is None:
        break
    method = request.get("method")
    ident = request.get("id")
    if method == "initialize":
        with open(initializes, "a") as handle:
            handle.write("x")
        write({{"jsonrpc": "2.0", "id": ident, "result": {{"protocolVersion": 1}}}})
    elif method in ("session/new", "session/load"):
        write({{"jsonrpc": "2.0", "id": ident, "result": {{"sessionId": "scripted"}}}})
    elif method == "session/prompt":
        prompts += 1
        if prompts == 1:
            write({{"jsonrpc": "2.0", "method": "session/update", "params": {{
                "sessionId": "scripted", "update": {{"sessionUpdate": "agent_message_chunk",
                "content": {{"type": "text", "text": "prompt-ready"}}}}}}}})
            cancellation = read()
            assert cancellation.get("method") == "session/cancel", cancellation
            write({{"jsonrpc": "2.0", "id": ident, "result": {{"stopReason": "cancelled"}}}})
        else:
            write({{"jsonrpc": "2.0", "id": ident, "result": {{"stopReason": "end_turn"}}}})
    elif ident is not None:
        write({{"jsonrpc": "2.0", "id": ident, "result": {{}}}})
"#,
        ),
    )
    .unwrap();

    let (request_tx, request_rx) = mpsc::channel(4);
    let (event_tx, mut event_rx) = mpsc::channel(64);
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
        command: "python3".into(),
        args: vec![script.to_string_lossy().into_owned()],
        environment: BTreeMap::new(),
        cwd: temp.path().to_path_buf(),
        additional_directories: Vec::new(),
        extra_mcp_servers: Vec::new(),
        project_memory: None,
        resume_session: None,
        native_session_history: NativeSessionHistory::LoadBeforeReplace,
        accepted_config: Default::default(),
        initial_model: None,
        harness: HarnessKind::Kimi,
        execution_policy: ExecutionPolicy::ConfiguredApprovals,
        discovery: false,
        approval_choices: Default::default(),
        acp_activity: AcpActivityClock::default(),
        step_clock: crate::acp::StepClock::default(),
        tools_in_flight: Default::default(),
        terminal_owner: None,
        turn_context: Default::default(),
        verdict: Some(crate::acp::VerdictSource::Disabled),
        stall_policy: None,
    };
    let runtime = mj_core::runtime::spawn(run(spec, request_rx, event_tx));

    let mut finished = Vec::new();
    let wait_for_finished_prompt =
        async |event_rx: &mut mpsc::Receiver<RuntimeEvent>, finished: &mut Vec<String>| {
            loop {
                let event = tokio::time::timeout(crate::test_support::IO_TIMEOUT, event_rx.recv())
                    .await
                    .expect("the ACP runtime keeps reporting")
                    .expect("the event channel stays open");
                match event {
                    RuntimeEvent::HarnessRestarting { message, .. } => {
                        panic!("an acknowledged cancel must not restart the bridge: {message}")
                    }
                    RuntimeEvent::PromptFinished { request_id, .. } => {
                        finished.push(request_id);
                        return;
                    }
                    _ => {}
                }
            }
        };

    wait_for_runtime_event(&mut event_rx, |event| {
        matches!(event, RuntimeEvent::SessionStarted { resumed: false, .. })
    })
    .await;
    request_tx
        .send(CommandRequest::Prompt {
            request_id: "prompt-1".into(),
            prompt: vec![ContentBlock::Text(TextContent::new("go"))],
        })
        .await
        .unwrap();
    wait_for_runtime_event(&mut event_rx, |event| {
        matches!(event, RuntimeEvent::SessionUpdate { update }
            if update["content"]["text"] == "prompt-ready")
    })
    .await;
    request_tx
        .send(CommandRequest::Cancel {
            request_id: "cancel-1".into(),
            steering_prompt: None,
        })
        .await
        .unwrap();
    wait_for_finished_prompt(&mut event_rx, &mut finished).await;

    // The bridge that acknowledged the cancel serves the next prompt too.
    request_tx
        .send(CommandRequest::Prompt {
            request_id: "prompt-2".into(),
            prompt: vec![ContentBlock::Text(TextContent::new("carry on"))],
        })
        .await
        .unwrap();
    wait_for_finished_prompt(&mut event_rx, &mut finished).await;
    assert_eq!(finished, vec!["prompt-1".to_owned(), "prompt-2".to_owned()]);
    assert_eq!(
        std::fs::read_to_string(&initializes).unwrap(),
        "x",
        "the second prompt must run on the bridge that was already open"
    );

    drop(request_tx);
    tokio::time::timeout(crate::test_support::IO_TIMEOUT, runtime)
        .await
        .expect("closing the command channel ends the runtime")
        .expect("runtime task does not panic")
        .expect("an acknowledged cancel keeps the runtime healthy");
}

#[cfg(unix)]
#[tokio::test]
async fn bridge_exit_during_initialize_returns_an_actionable_error() {
    let (_request_tx, request_rx) = mpsc::channel(1);
    let (event_tx, mut event_rx) = mpsc::channel(16);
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
        command: "sh".into(),
        args: vec![
            "-c".into(),
            // Exit during initialize, after the request has reached the bridge.
            "IFS= read -r initialize; echo 'specific supervisor failure' >&2; exit 17".into(),
        ],
        environment: BTreeMap::new(),
        cwd: std::env::current_dir().unwrap(),
        additional_directories: Vec::new(),
        extra_mcp_servers: Vec::new(),
        project_memory: None,
        resume_session: None,
        native_session_history: NativeSessionHistory::LoadBeforeReplace,
        accepted_config: Default::default(),
        initial_model: None,
        harness: HarnessKind::Kimi,
        execution_policy: ExecutionPolicy::Unconstrained,
        discovery: false,
        approval_choices: Default::default(),
        acp_activity: AcpActivityClock::default(),
        step_clock: crate::acp::StepClock::default(),
        tools_in_flight: Default::default(),
        terminal_owner: None,
        turn_context: Default::default(),
        verdict: Some(crate::acp::VerdictSource::Disabled),
        stall_policy: None,
    };

    // `run` spawns a real `sh` and waits on its real stdout, and its own
    // cleanup path wraps `child.wait()` in a five-second `tokio::time::timeout`
    // that a paused clock would auto-advance past while that child is still
    // alive. So this test keeps a real clock, and the guard below only stops a
    // hang from becoming an unbounded one: the assertions are all on the error
    // text, none on how long the call took, so it can be generous enough for a
    // machine running other builds.
    let error = tokio::time::timeout(
        std::time::Duration::from_secs(120),
        run(spec, request_rx, event_tx),
    )
    .await
    .expect("an exited bridge must not leave ACP initialization hanging")
    .unwrap_err();
    let complete_error = format!("{error:#}");
    assert!(
        complete_error.contains("ACP bridge") && complete_error.contains("exit status: 17"),
        "unexpected error: {error:#}"
    );
    assert!(complete_error.contains("specific supervisor failure"));

    let events = std::iter::from_fn(|| event_rx.try_recv().ok()).collect::<Vec<_>>();
    assert!(events.iter().any(
        |event| matches!(event, RuntimeEvent::SessionFault { message } if
            message.contains("ACP runtime failed"))
    ));
    assert!(
        events
            .iter()
            .any(|event| matches!(event, RuntimeEvent::Stopped))
    );
}

#[cfg(unix)]
// Hard-won: #1379: ENOENT from current_dir was reported as a missing bridge executable.
#[tokio::test]
async fn bridge_launch_failure_is_reported_before_the_runtime_stops() {
    let temp = tempfile::tempdir().unwrap();
    for (bridge, cwd) in [
        (
            temp.path().join("missing-acp-bridge"),
            temp.path().to_path_buf(),
        ),
        (PathBuf::from("sh"), temp.path().join("missing-checkout")),
    ] {
        let (_request_tx, request_rx) = mpsc::channel(1);
        let (event_tx, mut event_rx) = mpsc::channel(16);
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
            command: bridge.clone(),
            args: Vec::new(),
            environment: BTreeMap::new(),
            cwd: cwd.clone(),
            additional_directories: Vec::new(),
            extra_mcp_servers: Vec::new(),
            project_memory: None,
            resume_session: None,
            native_session_history: NativeSessionHistory::LoadBeforeReplace,
            accepted_config: Default::default(),
            initial_model: None,
            harness: HarnessKind::Kimi,
            execution_policy: ExecutionPolicy::Unconstrained,
            discovery: false,
            approval_choices: Default::default(),
            acp_activity: AcpActivityClock::default(),
            step_clock: crate::acp::StepClock::default(),
            tools_in_flight: Default::default(),
            terminal_owner: None,
            turn_context: Default::default(),
            verdict: Some(crate::acp::VerdictSource::Disabled),
            stall_policy: None,
        };

        let error = run(spec, request_rx, event_tx).await.unwrap_err();
        let rendered = format!("{error:#}");
        if bridge == Path::new("sh") {
            assert!(rendered.contains(&format!(
                "working directory {} does not exist",
                cwd.display()
            )));
            assert!(!rendered.contains("executable sh was not found"));
        } else {
            assert!(rendered.contains(&format!("executable {} was not found", bridge.display())));
            assert!(rendered.contains(&format!("working directory {}", cwd.display())));
        }
        assert!(matches!(
            event_rx.recv().await,
            Some(RuntimeEvent::SessionFault { message }) if message.contains("ACP runtime failed")
        ));
        assert!(matches!(event_rx.recv().await, Some(RuntimeEvent::Stopped)));
    }
}

#[test]
fn echoed_user_images_do_not_reenter_the_relay_journal() {
    use agent_client_protocol::v1::schema::{ContentChunk, ImageContent};
    let update = SessionUpdate::UserMessageChunk(ContentChunk::new(ContentBlock::Image(
        ImageContent::new("x".repeat(700 * 1024), "image/png"),
    )));
    assert!(!session_update_is_relay_visible(
        &update,
        &Mutex::new(BTreeSet::new()),
        "session-1"
    ));
}

// Hard-won: be5abcc: An invalid ACP tool status left the UI card unsettled indefinitely.
#[test]
fn an_out_of_spec_tool_status_is_coerced_to_failed_so_the_card_settles() {
    // Muse's adapter can send an ACP-illegal `cancelled` status; the whole
    // notification used to be dropped, stranding the tool card in_progress.
    let mut update = serde_json::json!({
        "sessionUpdate": "tool_call_update",
        "toolCallId": "item-1",
        "status": "cancelled",
    });
    let replaced = coerce_tool_call_status(&mut update);
    assert_eq!(replaced.as_deref(), Some("cancelled"));
    assert_eq!(update["status"], "failed");
    // And it now parses into a real v1 update rather than being discarded.
    serde_json::from_value::<SessionUpdate>(update).expect("coerced update parses");
}

#[test]
fn salvage_settles_a_named_tool_and_ignores_the_rest() {
    // When a tool update cannot be represented at all, we still settle the
    // named tool as failed rather than drop it and strand the card.
    let raw = serde_json::json!({
        "sessionUpdate": "tool_call_update",
        "toolCallId": "item-2",
        "status": "completed",
        "content": [{"type": "from_the_future", "payload": 7}],
    });
    let salvaged = salvage_tool_call_update(&raw).expect("a named tool update is salvageable");
    match salvaged {
        SessionUpdate::ToolCallUpdate(update) => {
            assert_eq!(update.tool_call_id.0.as_ref(), "item-2");
        }
        other => panic!("expected a tool_call_update, got {other:?}"),
    }

    // Without a tool id there is nothing to settle, and a non-tool update is
    // left for the caller to drop.
    let no_id = serde_json::json!({"sessionUpdate": "tool_call_update", "status": "completed"});
    assert!(salvage_tool_call_update(&no_id).is_none());
    let message = serde_json::json!({"sessionUpdate": "agent_message_chunk"});
    assert!(salvage_tool_call_update(&message).is_none());
}

// Hard-won: be5abcc: Stalled turns lacked a clear cause and recovery action for the user.
#[test]
fn the_stall_message_says_what_happened_and_what_to_do() {
    let silent = turn_stall_message(
        HarnessKind::Muse,
        &mj_core::activity::StallVerdict::Silent { silent_ms: 630_000 },
    );
    assert!(silent.contains("stopped responding"));
    assert!(
        silent.contains("10 minute"),
        "reports the silence in minutes: {silent}"
    );
    assert!(
        silent.contains("no tool call was open"),
        "says why the short bound applied: {silent}"
    );
    assert!(silent.contains("Resend"), "tells the user how to continue");
    assert!(silent.contains("#1007"), "names the known issue");

    // A turn ended for one long tool call must name the call, how long it
    // ran, and the knob that raises or removes the limit.
    let tool = turn_stall_message(
        HarnessKind::Muse,
        &mj_core::activity::StallVerdict::ToolCall {
            tool_call_id: "job_output-7".into(),
            running_ms: 14_460_000,
            silent_ms: 14_400_000,
        },
    );
    assert!(tool.contains("job_output-7"), "names the tool call: {tool}");
    assert!(tool.contains("241 minute"), "how long it ran: {tool}");
    assert!(
        tool.contains("MJ_TURN_TOOL_STALL_TIMEOUT_MS"),
        "names the knob: {tool}"
    );
}

/// The message tells the user which variable raises the limit, and the code
/// has to read that same variable. It did not: the lookup said
/// `MJ_TURN_TOOL_CALL_TIMEOUT_MS` while the message, the documentation and the
/// daemon's passthrough all said `MJ_TURN_TOOL_STALL_TIMEOUT_MS`, so setting
/// the documented variable did nothing and the bound was always the four-hour
/// default. Nothing caught it because every test asserted on the message.
// Hard-won: db49943: The documented timeout variable was ignored, leaving tool calls with a four-hour bound.
#[test]
fn the_tool_call_bound_reads_the_variable_its_message_advertises() {
    let message = turn_stall_message(
        HarnessKind::Muse,
        &mj_core::activity::StallVerdict::ToolCall {
            tool_call_id: "bash-1".into(),
            running_ms: 1,
            silent_ms: 1,
        },
    );
    assert!(
        message.contains(TOOL_CALL_STALL_TIMEOUT_VARIABLE),
        "the message names the variable the code reads: {message}"
    );

    // And the daemon carries that same name to the workers it starts, which
    // is the only way it reaches a worker at all.
    let carried = std::fs::read_to_string(concat!(
        env!("CARGO_MANIFEST_DIR"),
        "/../mj-worker-staging/src/worker_binary/launch.rs"
    ))
    .expect("read the launch configuration that carries the knob");
    assert!(
        carried.contains(TOOL_CALL_STALL_TIMEOUT_VARIABLE),
        "the daemon carries the variable the worker reads"
    );
}

/// Fake bridge that rejects every attempt to reload a recorded session and
/// answers `session/new` with a fresh id.
async fn session_reload_rejecting_bridge(
    stream: tokio::io::DuplexStream,
    observed: mpsc::UnboundedSender<String>,
    advertised_resume: bool,
) {
    use tokio::io::{AsyncBufReadExt, AsyncWriteExt, BufReader};

    let (read, mut write) = tokio::io::split(stream);
    let mut lines = BufReader::new(read).lines();
    while let Some(line) = lines.next_line().await.expect("read fake adapter input") {
        let request: serde_json::Value =
            serde_json::from_str(&line).expect("fake adapter input is JSON-RPC");
        let Some(method) = request.get("method").and_then(serde_json::Value::as_str) else {
            continue;
        };
        let _ = observed.send(method.to_owned());
        let id = request
            .get("id")
            .cloned()
            .unwrap_or(serde_json::Value::Null);
        let response = match method {
            "initialize" => {
                let mut result = serde_json::json!({"protocolVersion": 1});
                if advertised_resume {
                    result["agentCapabilities"] = serde_json::json!({
                        "sessionCapabilities": {"resume": {}}
                    });
                }
                serde_json::json!({"jsonrpc": "2.0", "id": id, "result": result})
            }
            "session/load" | "session/resume" => serde_json::json!({
                "jsonrpc": "2.0",
                "id": id,
                "error": {
                    "code": -32602,
                    "message": "Session not found: it no longer exists in the backend",
                },
            }),
            "session/new" => serde_json::json!({
                "jsonrpc": "2.0",
                "id": id,
                "result": {
                    "sessionId": "fresh",
                    "modes": {
                        "currentModeId": "build",
                        "availableModes": [{"id": "build", "name": "Build"}],
                    },
                },
            }),
            // Anything else session setup sends (mode or config selection)
            // succeeds trivially.
            _ if !id.is_null() => serde_json::json!({"jsonrpc": "2.0", "id": id, "result": {}}),
            _ => continue,
        };
        if write
            .write_all(format!("{response}\n").as_bytes())
            .await
            .is_err()
        {
            break;
        }
    }
}

pub(super) fn reload_fallback_spec(harness: HarnessKind) -> LaunchSpec {
    LaunchSpec {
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
        command: "scripted".into(),
        args: Vec::new(),
        environment: BTreeMap::new(),
        cwd: std::env::current_dir().unwrap(),
        additional_directories: Vec::new(),
        extra_mcp_servers: Vec::new(),
        project_memory: None,
        resume_session: Some("gone".into()),
        native_session_history: if harness == HarnessKind::Codex {
            NativeSessionHistory::MayHaveHistory
        } else {
            NativeSessionHistory::LoadBeforeReplace
        },
        accepted_config: Default::default(),
        initial_model: None,
        harness,
        execution_policy: ExecutionPolicy::ConfiguredApprovals,
        discovery: false,
        approval_choices: Default::default(),
        acp_activity: AcpActivityClock::default(),
        step_clock: crate::acp::StepClock::default(),
        tools_in_flight: Default::default(),
        terminal_owner: None,
        turn_context: Default::default(),
        verdict: Some(crate::acp::VerdictSource::Disabled),
        stall_policy: None,
    }
}

#[tokio::test]
async fn codex_still_fails_when_the_recorded_session_cannot_be_reloaded() {
    let (observed_tx, mut observed_rx) = mpsc::unbounded_channel();
    let (client_stream, bridge_stream) = tokio::io::duplex(64 * 1024);
    let bridge = mj_core::runtime::spawn(session_reload_rejecting_bridge(
        bridge_stream,
        observed_tx,
        false,
    ));
    let (client_read, client_write) = tokio::io::split(client_stream);
    let transport = ByteStreams::new(client_write.compat_write(), client_read.compat());
    let (_request_tx, mut request_rx) = mpsc::channel(1);
    let (event_tx, mut event_rx) = mpsc::channel(32);
    let driver = mj_core::runtime::spawn(async move {
        drive(
            transport,
            reload_fallback_spec(HarnessKind::Codex),
            &mut request_rx,
            event_tx,
            Arc::new(Mutex::new(None)),
            false,
        )
        .await
    });

    let error = tokio::time::timeout(Duration::from_secs(5), driver)
        .await
        .expect("a failed load ends the runtime")
        .expect("the runtime task does not panic")
        .expect_err("a harness with restorable native state must not start fresh");
    assert!(
        format!("{error:#}").contains("load ACP session gone"),
        "unexpected error: {error:#}"
    );
    drop(event_rx.try_recv());
    let mut methods = Vec::new();
    while let Ok(method) = observed_rx.try_recv() {
        if matches!(
            method.as_str(),
            "session/new" | "session/load" | "session/resume"
        ) {
            methods.push(method);
        }
    }
    assert_eq!(methods, vec!["session/load".to_owned()]);
    bridge.abort();
}

#[test]
fn resume_failures_report_a_missing_native_session_per_harness() {
    fn spec(harness: HarnessKind) -> LaunchSpec {
        LaunchSpec {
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
            command: "agent".into(),
            args: Vec::new(),
            environment: BTreeMap::new(),
            cwd: "/workspace/app".into(),
            additional_directories: Vec::new(),
            extra_mcp_servers: Vec::new(),
            project_memory: None,
            resume_session: Some("native".into()),
            native_session_history: NativeSessionHistory::LoadBeforeReplace,
            accepted_config: Default::default(),
            initial_model: None,
            harness,
            execution_policy: ExecutionPolicy::ConfiguredApprovals,
            discovery: false,
            approval_choices: Default::default(),
            acp_activity: AcpActivityClock::default(),
            step_clock: crate::acp::StepClock::default(),
            tools_in_flight: Default::default(),
            terminal_owner: None,
            turn_context: Default::default(),
            verdict: Some(crate::acp::VerdictSource::Disabled),
            stall_policy: None,
        }
    }
    // The message as codex-acp wraps it.
    let missing_thread = anyhow::anyhow!(
        r#"Internal error: {{"details": "no rollout found for thread id native"}}"#
    )
    .context("resume ACP session native");
    // The ACP standard resource error as claude-agent-acp answers it.
    let missing_transcript = Err::<(), _>(
        agent_client_protocol::Error::new(-32002, "Resource not found")
            .data(serde_json::json!({"sessionId": "native"})),
    )
    .context("resume ACP session native")
    .unwrap_err();
    assert!(harness_reports_missing_native_session(
        &spec(HarnessKind::Codex),
        &missing_thread
    ));
    assert!(harness_reports_missing_native_session(
        &spec(HarnessKind::Claude),
        &missing_transcript
    ));
    // Each harness only recognizes its own wording.
    assert!(!harness_reports_missing_native_session(
        &spec(HarnessKind::Claude),
        &missing_thread
    ));
    assert!(!harness_reports_missing_native_session(
        &spec(HarnessKind::Codex),
        &missing_transcript
    ));
    // A harness that always materializes its session never reports one gone.
    assert!(!harness_reports_missing_native_session(
        &spec(HarnessKind::Kimi),
        &missing_thread
    ));
    // Any other failure keeps failing the resume.
    assert!(!harness_reports_missing_native_session(
        &spec(HarnessKind::Codex),
        &anyhow::anyhow!("Internal error: session store is locked")
    ));
    assert!(!harness_reports_missing_native_session(
        &spec(HarnessKind::Claude),
        &anyhow::anyhow!("resume ACP session native: connection closed")
    ));
}

/// A fake ACP bridge that refuses every reload of `missing-thread` with
/// `reload_error`, the JSON-RPC error the harness under test really answers,
/// and opens a fresh session for `session/new`.
#[cfg(unix)]
fn missing_native_session_script(
    directory: &Path,
    reload_error: &serde_json::Value,
) -> std::path::PathBuf {
    let script = directory.join("missing_native_session.py");
    let source = r#"
import json, sys

RELOAD_ERROR = json.loads(__RELOAD_ERROR__)

for line in sys.stdin:
    request = json.loads(line)
    ident = request.get("id")
    method = request.get("method")
    if method == "initialize":
        result = {"protocolVersion": 1, "agentCapabilities": {"loadSession": True}}
    elif method in ("session/load", "session/resume"):
        print(json.dumps({"jsonrpc": "2.0", "id": ident,
                          "error": RELOAD_ERROR}),
              flush=True)
        continue
    elif method == "session/new":
        # Both harnesses' guardian modes, so either can select its own.
        result = {"sessionId": "replacement",
                  "modes": {"currentModeId": "agent",
                            "availableModes": [{"id": "agent", "name": "Guardian"},
                                               {"id": "auto", "name": "Auto"}]}}
    elif method == "session/prompt":
        result = {"stopReason": "end_turn"}
    else:
        result = {}
    if ident is not None:
        print(json.dumps({"jsonrpc": "2.0", "id": ident, "result": result}), flush=True)
"#;
    // A JSON string literal is also a Python string literal, so the error
    // reaches the script exactly as the harness would send it.
    std::fs::write(
        &script,
        source.replace(
            "__RELOAD_ERROR__",
            &serde_json::to_string(&reload_error.to_string()).unwrap(),
        ),
    )
    .unwrap();
    script
}

/// Codex's wrapped refusal for a thread whose rollout was never written.
#[cfg(unix)]
fn missing_codex_thread_error() -> serde_json::Value {
    serde_json::json!({
        "code": -32603,
        "message": "Internal error",
        "data": {"details": "no rollout found for thread id missing-thread"}
    })
}

/// claude-agent-acp's ACP resource error for a session with no transcript on
/// disk, as 0.99 sends it.
#[cfg(unix)]
fn missing_claude_session_error() -> serde_json::Value {
    serde_json::json!({
        "code": -32002,
        "message": "Resource not found",
        "data": {"sessionId": "missing-thread"}
    })
}

#[cfg(unix)]
fn missing_native_session_spec(
    directory: &Path,
    script: &Path,
    harness: HarnessKind,
    native_session_history: NativeSessionHistory,
) -> LaunchSpec {
    LaunchSpec {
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
        command: "python3".into(),
        args: vec![script.to_string_lossy().into_owned()],
        environment: BTreeMap::new(),
        cwd: directory.to_path_buf(),
        additional_directories: Vec::new(),
        extra_mcp_servers: Vec::new(),
        project_memory: None,
        resume_session: Some("missing-thread".into()),
        native_session_history,
        accepted_config: Default::default(),
        initial_model: None,
        harness,
        execution_policy: ExecutionPolicy::ConfiguredApprovals,
        discovery: false,
        approval_choices: Default::default(),
        acp_activity: AcpActivityClock::default(),
        step_clock: crate::acp::StepClock::default(),
        tools_in_flight: Default::default(),
        terminal_owner: None,
        turn_context: Default::default(),
        verdict: Some(crate::acp::VerdictSource::Disabled),
        stall_policy: None,
    }
}

/// Drive the runtime against a bridge that cannot find `missing-thread`, with
/// Mjolnir's state showing the native session was never used, and prove the
/// queued work finishes on a replacement session in the same Mjolnir session.
#[cfg(unix)]
async fn assert_unused_native_session_is_replaced(
    harness: HarnessKind,
    reload_error: serde_json::Value,
) {
    let temp = tempfile::tempdir().unwrap();
    let script = missing_native_session_script(temp.path(), &reload_error);
    // An installed worker upgrades a snapshot whose original opening is
    // already behind its saved frontier, before ACP attempts native resume.
    let root = temp.path().join("legacy-relay");
    let mut relay = crate::relay::DurableRelay::open(&root, "upgrade-test", "old").unwrap();
    relay
        .record_observation(mj_core::relay::RelayObservation::SessionOpened {
            native_session_id: "missing-thread".into(),
            resumed: false,
            native_continuity_lost: false,
            replaced_unused_native_session_id: None,
        })
        .unwrap();
    drop(relay);
    let state = root.join(mj_core::relay::RELAY_STATE_FILE);
    let mut saved: serde_json::Value =
        serde_json::from_slice(&std::fs::read(&state).unwrap()).unwrap();
    saved.as_object_mut().unwrap().remove("native_session_used");
    saved
        .as_object_mut()
        .unwrap()
        .remove("native_session_opened_ordinal");
    std::fs::write(state, serde_json::to_vec(&saved).unwrap()).unwrap();
    let relay = crate::relay::DurableRelay::open(&root, "upgrade-test", "new").unwrap();
    let (request_tx, request_rx) = mpsc::channel(4);
    let (event_tx, mut event_rx) = mpsc::channel(64);
    // Work the worker queued before the session opened must survive the
    // replacement and run on the new thread.
    request_tx
        .send(CommandRequest::Prompt {
            request_id: "queued-prompt".into(),
            prompt: vec![ContentBlock::Text(TextContent::new("do the queued work"))],
        })
        .await
        .unwrap();
    let runtime = mj_core::runtime::spawn(run(
        missing_native_session_spec(
            temp.path(),
            &script,
            harness,
            relay.native_session_history(),
        ),
        request_rx,
        event_tx,
    ));

    let mut warnings = Vec::new();
    let mut opened = None;
    let mut finished = None;
    while finished.is_none() {
        let event = tokio::time::timeout(Duration::from_secs(10), event_rx.recv())
            .await
            .expect("the replacement thread must open")
            .expect("the runtime must keep serving the session");
        match event {
            RuntimeEvent::Warning { message } => warnings.push(message),
            RuntimeEvent::SessionStarted {
                native_session_id,
                resumed,
                replaced_unused_native_session_id,
                ..
            } => {
                assert_eq!(
                    replaced_unused_native_session_id.as_deref(),
                    Some("missing-thread")
                );
                opened = Some((native_session_id, resumed));
            }
            RuntimeEvent::PromptFinished { request_id, .. } => finished = Some(request_id),
            RuntimeEvent::Stopped => {
                panic!("the runtime stopped instead of replacing the session: {warnings:?}")
            }
            _ => {}
        }
    }
    assert_eq!(opened, Some(("replacement".into(), false)));
    assert_eq!(finished.as_deref(), Some("queued-prompt"));
    assert!(
        warnings
            .iter()
            .any(|warning| warning.contains("missing-thread")
                && warning.contains("new empty session")
                && warning.contains(harness.display_name())),
        "the replacement must be reported: {warnings:?}"
    );
    drop(request_tx);
    tokio::time::timeout(Duration::from_secs(10), runtime)
        .await
        .unwrap()
        .unwrap()
        .unwrap();
}

#[cfg(unix)]
// Hard-won: 710ffb643: Codex could still refuse to reload a never-prompted thread after an idle worker upgrade.
#[tokio::test]
async fn an_unused_codex_thread_is_replaced_in_the_same_session_after_upgrade() {
    assert_unused_native_session_is_replaced(
        HarnessKind::Codex,
        serde_json::json!({
            "code": -32603,
            "message": "Internal error",
            "data": {"details": "thread not loaded: missing-thread"}
        }),
    )
    .await;
}

#[cfg(unix)]
#[tokio::test]
async fn an_unused_claude_session_is_replaced_in_the_same_session_after_upgrade() {
    assert_unused_native_session_is_replaced(HarnessKind::Claude, missing_claude_session_error())
        .await;
}

#[cfg(unix)]
#[tokio::test]
async fn a_used_codex_thread_codex_cannot_find_fails_instead_of_starting_over() {
    let temp = tempfile::tempdir().unwrap();
    let script = missing_native_session_script(temp.path(), &missing_codex_thread_error());
    let (request_tx, request_rx) = mpsc::channel(4);
    let (event_tx, mut event_rx) = mpsc::channel(64);
    let runtime = mj_core::runtime::spawn(run(
        missing_native_session_spec(
            temp.path(),
            &script,
            HarnessKind::Codex,
            NativeSessionHistory::MayHaveHistory,
        ),
        request_rx,
        event_tx,
    ));

    let error = tokio::time::timeout(Duration::from_secs(10), runtime)
        .await
        .expect("the runtime must fail rather than hang")
        .unwrap()
        .unwrap_err();
    let error = format!("{error:#}");
    assert!(
        error.contains("no native history for session missing-thread"),
        "unexpected failure: {error}"
    );
    assert!(
        error.contains("start a fresh session instead of retrying Resume"),
        "the failure must tell the operator what to do next: {error}"
    );
    let mut events = Vec::new();
    while let Ok(event) = event_rx.try_recv() {
        events.push(event);
    }
    assert!(
        !events
            .iter()
            .any(|event| matches!(event, RuntimeEvent::SessionStarted { .. })),
        "a used thread must never be replaced: {events:?}"
    );
    drop(request_tx);
}

// Hard-won: d045ad87e: historical questions made Jev end unanswered active harness turns.
#[tokio::test(flavor = "current_thread")]
async fn active_harness_turn_is_authoritative_even_after_prolonged_silence() {
    use tokio::io::{AsyncBufReadExt, AsyncWriteExt, BufReader};
    let classifier = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
    let (client_stream, bridge_stream) = tokio::io::duplex(128 * 1024);
    let (started_tx, started_rx) = tokio::sync::oneshot::channel();
    let (release_tx, release_rx) = tokio::sync::oneshot::channel();
    let bridge = mj_core::runtime::spawn(async move {
        let (read, mut write) = tokio::io::split(bridge_stream);
        let mut lines = BufReader::new(read).lines();
        let mut gate = Some((started_tx, release_rx));
        while let Some(line) = lines.next_line().await.unwrap() {
            let request: serde_json::Value = serde_json::from_str(&line).unwrap();
            let result = match request["method"].as_str().unwrap_or("") {
                "initialize" => serde_json::json!({"protocolVersion": 1}),
                "session/new" => {
                    serde_json::json!({"sessionId":"scripted", "modes":{"currentModeId":"auto", "availableModes":[{"id":"auto", "name":"Auto"}]}})
                }
                "session/set_mode" => serde_json::json!({}),
                "session/prompt" => {
                    let (started, release) = gate.take().unwrap();
                    started.send(()).unwrap();
                    release.await.unwrap();
                    let update = serde_json::json!({"jsonrpc":"2.0", "method":"session/update", "params":{"sessionId":"scripted", "update":{"sessionUpdate":"agent_message_chunk", "content":{"type":"text", "text":"Here is the requested turn review."}}}});
                    write
                        .write_all(format!("{update}\n").as_bytes())
                        .await
                        .unwrap();
                    serde_json::json!({"stopReason":"end_turn"})
                }
                _ => continue,
            };
            let response =
                serde_json::json!({"jsonrpc":"2.0", "id":request["id"], "result":result});
            write
                .write_all(format!("{response}\n").as_bytes())
                .await
                .unwrap();
        }
    });
    let (read, write) = tokio::io::split(client_stream);
    let transport = ByteStreams::new(write.compat_write(), read.compat());
    let (request_tx, mut request_rx) = mpsc::channel(4);
    let (event_tx, mut event_rx) = mpsc::channel(64);
    let mut spec = silent_bridge_spec(mj_core::activity::StallPolicy {
        silence: None,
        tool_call: None,
    });
    spec.harness = HarnessKind::Claude;
    spec.verdict = Some(VerdictSource::Hosted {
        endpoint: format!("http://{}/", classifier.local_addr().unwrap()),
    });
    let context = spec.turn_context.clone();
    let driver = mj_core::runtime::spawn(async move {
        drive(
            transport,
            spec,
            &mut request_rx,
            event_tx,
            Arc::new(Mutex::new(None)),
            false,
        )
        .await
    });
    request_tx
        .send(CommandRequest::Prompt {
            request_id: "prompt-turn-review".into(),
            prompt: vec![ContentBlock::from("fable, turn review pls")],
        })
        .await
        .unwrap();
    tokio::time::timeout(Duration::from_secs(10), started_rx)
        .await
        .unwrap()
        .unwrap();
    // Cross both the old 60-second question check and 40-minute finish rule.
    context.mark_parent_activity_at(std::time::Instant::now() - Duration::from_secs(41 * 60));
    assert!(
        tokio::time::timeout(Duration::from_secs(2), classifier.accept())
            .await
            .is_err(),
        "an active harness turn must not be submitted for classifier completion"
    );
    while let Ok(event) = event_rx.try_recv() {
        assert!(
            !matches!(event, RuntimeEvent::PromptFinished { .. }),
            "premature completion: {event:?}"
        );
    }
    release_tx.send(()).unwrap();
    tokio::time::timeout(Duration::from_secs(10), async {
        let mut saw_reply = false;
        loop {
            match event_rx.recv().await.unwrap() {
                RuntimeEvent::SessionUpdate { update }
                    if update["content"]["text"] == "Here is the requested turn review." =>
                {
                    saw_reply = true
                }
                RuntimeEvent::PromptFinished {
                    request_id,
                    stop_reason,
                    ..
                } => {
                    assert!(saw_reply);
                    assert_eq!(request_id, "prompt-turn-review");
                    assert_eq!(stop_reason, "EndTurn");
                    break;
                }
                _ => {}
            }
        }
    })
    .await
    .unwrap();
    drop(request_tx);
    tokio::time::timeout(Duration::from_secs(10), driver)
        .await
        .unwrap()
        .unwrap()
        .unwrap();
    bridge.await.unwrap();
}

#[tokio::test]
async fn native_child_load_negotiates_and_routes_history_for_claude_and_codex() {
    use mj_core::native_agent::NativeAgentEvent;
    use tokio::io::{AsyncBufReadExt, AsyncWriteExt, BufReader};
    for (harness, missing) in [
        (HarnessKind::Claude, false),
        (HarnessKind::Codex, false),
        (HarnessKind::Codex, true),
    ] {
        let (client_stream, bridge_stream) = tokio::io::duplex(64 * 1024);
        let bridge = mj_core::runtime::spawn(async move {
            let (read, mut write) = tokio::io::split(bridge_stream);
            let mut lines = BufReader::new(read).lines();
            while let Some(line) = lines.next_line().await.unwrap() {
                let request: serde_json::Value = serde_json::from_str(&line).unwrap();
                let method = request["method"].as_str().unwrap_or("");
                let result = match method {
                    "initialize" => {
                        let mut expected =
                            vec!["asyncTasks", "nativeSubagentSessions", "sessionFailure"];
                        if harness == HarnessKind::Claude {
                            expected.push("backgroundSubagents");
                        }
                        assert_eq!(
                            request["params"]["clientCapabilities"]["_meta"]["jetbrains"]["air"]["capabilities"],
                            serde_json::json!(expected)
                        );
                        serde_json::json!({"protocolVersion":1,"agentCapabilities":{"sessionCapabilities":{"resume":{}}},
                            "_meta":{"jetbrains":{"air":{"version":1,"capabilities":["nativeSubagentSessions"]}}}})
                    }
                    "session/load" | "session/new" => {
                        assert_eq!(
                            method,
                            if missing {
                                "session/new"
                            } else {
                                "session/load"
                            }
                        );
                        // Exceed the pipe capacity so the driver must drain history
                        // concurrently with the load response.
                        for (address, update) in [
                            (
                                "root",
                                serde_json::json!({"sessionUpdate":"subagent_spawned","subagentSessionId":"child","name":"review","task":"inspect","capabilities":{}}),
                            ),
                            (
                                "child",
                                serde_json::json!({"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"x".repeat(80000)}}),
                            ),
                            (
                                "root",
                                serde_json::json!({"sessionUpdate":"subagent_state_update","subagentSessionId":"child","state":"completed"}),
                            ),
                        ] {
                            let notification = serde_json::json!({"jsonrpc":"2.0","method":"session/update","params":{"sessionId":address,"update":update}});
                            write
                                .write_all(format!("{notification}\n").as_bytes())
                                .await
                                .unwrap();
                        }
                        serde_json::json!({"sessionId":"replacement","modes":{"currentModeId":"auto","availableModes":[{"id":"auto","name":"Auto"},{"id":"agent","name":"Agent"}]}})
                    }
                    "session/resume" => panic!("native recovery must load child history"),
                    "session/set_mode" | "session/set_config_option" => serde_json::json!({}),
                    _ => continue,
                };
                let response =
                    serde_json::json!({"jsonrpc":"2.0","id":request["id"],"result":result});
                write
                    .write_all(format!("{response}\n").as_bytes())
                    .await
                    .unwrap();
            }
        });
        let (client_read, client_write) = tokio::io::split(client_stream);
        let transport = ByteStreams::new(client_write.compat_write(), client_read.compat());
        let (request_tx, mut request_rx) = mpsc::channel(1);
        let (event_tx, mut event_rx) = mpsc::channel(32);
        let step_clock = crate::acp::StepClock::default();
        let spec = LaunchSpec {
            operator_away: Default::default(),
            imported_logins: None,
            login_identity: Default::default(),
            bridge_spec_path: None,
            tools_in_flight: Default::default(),
            terminal_owner: None,
            turn_context: Default::default(),
            verdict: Some(crate::acp::VerdictSource::Disabled),
            stall_policy: None,
            subagent_policy: mj_core::subagent::SubagentPolicy::Native,
            managed_subagent: false,
            instruction_role: None,
            subagent_mcp_socket: None,
            util_mcp_socket: None,
            clear_context_request: None,
            context_restore: None,
            goal_recovery: Default::default(),
            command: "scripted".into(),
            args: Vec::new(),
            environment: BTreeMap::new(),
            cwd: std::env::current_dir().unwrap(),
            additional_directories: Vec::new(),
            extra_mcp_servers: Vec::new(),
            project_memory: None,
            resume_session: Some("root".into()),
            native_session_history: if missing {
                NativeSessionHistory::CreatedHereUnused
            } else {
                NativeSessionHistory::MayHaveHistory
            },
            accepted_config: Default::default(),
            initial_model: None,
            harness,
            execution_policy: ExecutionPolicy::ConfiguredApprovals,
            discovery: false,
            approval_choices: Default::default(),
            acp_activity: AcpActivityClock::default(),
            step_clock,
        };

        let driver = mj_core::runtime::spawn(async move {
            drive(
                transport,
                spec,
                &mut request_rx,
                event_tx,
                Arc::new(Mutex::new(None)),
                false,
            )
            .await
        });
        let mut children = Vec::new();
        let mut missing_background_capability = false;
        tokio::time::timeout(Duration::from_secs(10), async {
            while let Some(event) = event_rx.recv().await {
                match event {
                    RuntimeEvent::NativeAgent { event } => {
                        children.push(event);
                    }
                    RuntimeEvent::Warning { message }
                        if message.contains("backgroundSubagents") =>
                    {
                        assert!(message.contains("0.95.0") && message.contains("upgrade"));
                        missing_background_capability = true;
                    }
                    RuntimeEvent::SessionConfigured { .. } => break,
                    RuntimeEvent::SessionUpdate { update } => {
                        assert_ne!(update["sessionUpdate"], "agent_message_chunk")
                    }
                    _ => {}
                }
            }
        })
        .await
        .expect("child history load finishes");
        assert_eq!(
            missing_background_capability,
            harness == HarnessKind::Claude
        );
        let spawn_index = if missing {
            // Hard-won: 14b4b00de: replacing an unused thread skipped the replay boundary, so staging from an abandoned load hid later native children.
            assert_eq!(children.len(), 5);
            assert!(matches!(children[0], NativeAgentEvent::ReplayBegin));
            assert!(matches!(children[1], NativeAgentEvent::ReplayCommit));
            2
        } else {
            assert_eq!(children.len(), 5);
            assert!(matches!(children[0], NativeAgentEvent::ReplayBegin));
            assert!(matches!(children[4], NativeAgentEvent::ReplayCommit));
            1
        };
        assert!(matches!(
            children[spawn_index],
            NativeAgentEvent::Spawned { .. }
        ));
        assert!(matches!(
            children[spawn_index + 1],
            NativeAgentEvent::Update { .. }
        ));
        assert!(matches!(
            children[spawn_index + 2],
            NativeAgentEvent::State { .. }
        ));
        drop(request_tx);
        driver.await.unwrap().unwrap();
        bridge.abort();
    }
}

// Hard-won: 29a80b2d2: Correct bridge startup exceeded the fixture event deadline under load.
#[tokio::test]
async fn clear_replaces_the_native_session_without_forwarding_a_prompt() {
    exercise_context_clear(false, HarnessKind::Codex).await;
    exercise_context_clear(false, HarnessKind::Claude).await;
    exercise_context_clear(false, HarnessKind::Kimi).await;
}

/// I1-13: a resumed Claude session reports its model as a raw id that its own
/// catalogue does not list. Replaying that id after `/clear` must not fail the
/// clear or stop the runtime; the new conversation keeps the bridge's model.
// Hard-won: 2416c17: Clear stopped Claude permanently when a bridge no longer listed the saved model.
#[tokio::test]
async fn clear_skips_a_reported_model_the_bridge_does_not_list() {
    let temp = tempfile::tempdir().unwrap();
    let script = temp.path().join("clear.py");
    std::fs::write(&script, r#"
import json, os, sys
root = sys.argv[1]
count_path = os.path.join(root, 'generation')
generation = int(open(count_path).read()) + 1 if os.path.exists(count_path) else 1
with open(count_path, 'w') as f: f.write(str(generation))
current = 'claude-fable-5-1[1m]' if generation == 1 else 'default'
options = [{'id':'model','name':'Model','category':'model','type':'select','currentValue':current,'options':[{'value':'default','name':'Default'},{'value':'opus[1m]','name':'Opus'}]}]
for line in sys.stdin:
    request = json.loads(line)
    method = request.get('method')
    ident = request.get('id')
    with open(os.path.join(root, 'requests.jsonl'), 'a') as f:
        f.write(json.dumps(request) + '\n')
    if ident is None: continue
    if method == 'initialize':
        result = {'protocolVersion': 1, 'agentCapabilities': {'loadSession': True}}
    elif method in ('session/new', 'session/load', 'session/resume'):
        result = {'sessionId': 'original' if generation == 1 or method != 'session/new' else 'replacement',
                  'configOptions':options,
                  'modes': {'currentModeId':'auto','availableModes':[{'id':'agent','name':'Agent'},{'id':'plan','name':'Plan'},{'id':'auto','name':'Auto'}]}}
    elif method == 'session/set_config_option':
        value = request['params']['value']
        if value not in ('default', 'opus[1m]'):
            print(json.dumps({'jsonrpc':'2.0','id':ident,'error':{'code':-32603,'message':'unknown model'}}), flush=True)
            continue
        options[0]['currentValue'] = value
        result = {'configOptions':options}
    else:
        result = {}
    print(json.dumps({'jsonrpc':'2.0','id':ident,'result':result}), flush=True)
"#).unwrap();
    let mut spec = silent_bridge_spec(mj_core::activity::StallPolicy {
        silence: None,
        tool_call: None,
    });
    spec.command = "python3".into();
    spec.args = vec![
        script.to_string_lossy().into_owned(),
        temp.path().to_string_lossy().into_owned(),
    ];
    spec.cwd = temp.path().to_path_buf();
    spec.harness = HarnessKind::Claude;
    let (request_tx, request_rx) = mpsc::channel(4);
    let (event_tx, mut event_rx) = mpsc::channel(64);
    let runtime = mj_core::runtime::spawn(run(spec, request_rx, event_tx));
    wait_for_runtime_event(&mut event_rx, |event| {
        matches!(event, RuntimeEvent::SessionConfigured { .. })
    })
    .await;
    request_tx
        .send(CommandRequest::ClearContext {
            request_id: "clear-request".into(),
        })
        .await
        .unwrap();
    wait_for_runtime_event(&mut event_rx, |event| matches!(event, RuntimeEvent::ContextCleared { request_id, native_session_id, .. } if request_id == "clear-request" && native_session_id == "replacement")).await;
    wait_for_runtime_event(&mut event_rx, |event| {
        matches!(event, RuntimeEvent::SessionConfigured { .. })
    })
    .await;
    drop(request_tx);
    let drain = mj_core::runtime::spawn(async move { while event_rx.recv().await.is_some() {} });
    tokio::time::timeout(crate::test_support::IO_TIMEOUT, runtime)
        .await
        .unwrap()
        .unwrap()
        .unwrap();
    drain.await.unwrap();
}

// Hard-won: 29a80b2d2: Correct bridge replacement exceeded the fixture event deadline under load.
#[tokio::test]
async fn failed_clear_reloads_the_previous_native_session() {
    exercise_context_clear(true, HarnessKind::Codex).await;
    exercise_context_clear(true, HarnessKind::Claude).await;
    exercise_context_clear(true, HarnessKind::Kimi).await;
}

async fn exercise_context_clear(fail_replacement: bool, harness: HarnessKind) {
    let temp = tempfile::tempdir().unwrap();
    let script = temp.path().join("clear.py");
    std::fs::write(&script, r#"
import json, os, sys
root = sys.argv[1]
fail = sys.argv[2] == 'true'
count_path = os.path.join(root, 'generation')
generation = int(open(count_path).read()) + 1 if os.path.exists(count_path) else 1
with open(count_path, 'w') as f: f.write(str(generation))
options = [{'id':'fast','name':'Fast','type':'select','currentValue':'true' if generation == 1 else 'false','options':[{'value':'true','name':'On'},{'value':'false','name':'Off'}]}]
for line in sys.stdin:
    request = json.loads(line)
    method = request.get('method')
    ident = request.get('id')
    with open(os.path.join(root, 'requests.jsonl'), 'a') as f:
        f.write(json.dumps(request) + '\n')
    if ident is None: continue
    if method == 'initialize':
        result = {'protocolVersion': 1, 'agentCapabilities': {'loadSession': True}}
    elif method in ('session/new', 'session/load', 'session/resume'):
        if generation == 2 and fail:
            print(json.dumps({'jsonrpc':'2.0','id':ident,'error':{'code':-32603,'message':'replacement refused'}}), flush=True)
            continue
        result = {'sessionId': 'original' if generation == 1 or method != 'session/new' else 'replacement',
                  'configOptions':options,
                  'modes': {'currentModeId':'plan' if generation == 1 else 'agent','availableModes':[{'id':'agent','name':'Agent'},{'id':'plan','name':'Plan'},{'id':'auto','name':'Auto'}]}}
    elif method == 'session/set_config_option':
        options[0]['currentValue'] = request['params']['value']
        result = {'configOptions':options}
    else:
        result = {}
    print(json.dumps({'jsonrpc':'2.0','id':ident,'result':result}), flush=True)
"#).unwrap();
    let mut spec = silent_bridge_spec(mj_core::activity::StallPolicy {
        silence: None,
        tool_call: None,
    });
    spec.command = "python3".into();
    spec.args = vec![
        script.to_string_lossy().into_owned(),
        temp.path().to_string_lossy().into_owned(),
        fail_replacement.to_string(),
    ];
    spec.cwd = temp.path().to_path_buf();
    spec.harness = harness;
    let (request_tx, request_rx) = mpsc::channel(4);
    let (event_tx, mut event_rx) = mpsc::channel(64);
    let runtime = mj_core::runtime::spawn(run(spec, request_rx, event_tx));
    wait_for_runtime_event(&mut event_rx, |event| {
        matches!(event, RuntimeEvent::SessionConfigured { .. })
    })
    .await;
    request_tx
        .send(CommandRequest::SetSessionMode {
            request_id: "select-plan".into(),
            mode_id: "plan".into(),
        })
        .await
        .unwrap();
    wait_for_runtime_event(&mut event_rx, |event| matches!(event, RuntimeEvent::SessionModeApplied { request_id, .. } if request_id == "select-plan")).await;
    request_tx
        .send(CommandRequest::ClearContext {
            request_id: "clear-request".into(),
        })
        .await
        .unwrap();
    // Hard-won: ad4c24b: bridge retirement must be published before replacement startup.
    wait_for_runtime_event(&mut event_rx, |event| {
        matches!(event, RuntimeEvent::BridgeRetired { .. })
    })
    .await;
    // Hard-won: 2a0aae9: rollback skipped the old bridge's retirement signal.
    wait_for_runtime_event(&mut event_rx, |event| {
        matches!(event,
        RuntimeEvent::ContextClearing { request_id } if request_id == "clear-request")
    })
    .await;
    if fail_replacement {
        wait_for_runtime_event(&mut event_rx, |event| matches!(event, RuntimeEvent::CommandRejected { request_id, message , ..} if request_id == "clear-request" && message.contains("replacement refused"))).await;
        if harness == HarnessKind::Codex {
            // Codex keeps a never-prompted thread only in the app-server that
            // created it, and the rollback runs in a new bridge, so the
            // unused original is replaced rather than reloaded.
            wait_for_runtime_event(&mut event_rx, |event| matches!(event, RuntimeEvent::SessionStarted { native_session_id, resumed: false, replaced_unused_native_session_id: Some(previous), .. } if native_session_id == "replacement" && previous == "original")).await;
        } else {
            wait_for_runtime_event(&mut event_rx, |event| matches!(event, RuntimeEvent::SessionStarted { native_session_id, resumed: true, .. } if native_session_id == "original")).await;
        }
    } else {
        wait_for_runtime_event(&mut event_rx, |event| matches!(event, RuntimeEvent::ContextCleared { request_id, native_session_id, .. } if request_id == "clear-request" && native_session_id == "replacement")).await;
    }
    wait_for_runtime_event(&mut event_rx, |event| {
        matches!(event, RuntimeEvent::SessionConfigured { .. })
    })
    .await;
    drop(request_tx);
    // Drain the bounded event channel while shutdown completes.
    let drain = mj_core::runtime::spawn(async move { while event_rx.recv().await.is_some() {} });
    tokio::time::timeout(crate::test_support::IO_TIMEOUT, runtime)
        .await
        .unwrap()
        .unwrap()
        .unwrap();
    drain.await.unwrap();
    let requests = std::fs::read_to_string(temp.path().join("requests.jsonl")).unwrap();
    let methods: Vec<String> = requests
        .lines()
        .map(|line| {
            serde_json::from_str::<serde_json::Value>(line).unwrap()["method"]
                .as_str()
                .unwrap()
                .to_owned()
        })
        .collect();
    assert!(!methods.iter().any(|method| method == "session/prompt"));
    {
        let requests: Vec<serde_json::Value> = requests
            .lines()
            .map(|line| serde_json::from_str(line).unwrap())
            .collect();
        assert!(
            requests
                .iter()
                .any(|request| request["method"] == "session/set_config_option"
                    && request["params"]["configId"] == "fast"
                    && request["params"]["value"] == "true")
        );
        assert_eq!(
            requests
                .iter()
                .filter(|request| request["method"] == "session/set_mode"
                    && request["params"]["modeId"] == "plan")
                .count(),
            2
        );
    }
    assert_eq!(
        methods
            .iter()
            .filter(|method| method.as_str() == "session/new")
            .count(),
        if fail_replacement && harness == HarnessKind::Codex {
            3
        } else {
            2
        }
    );
    assert_eq!(
        methods
            .iter()
            .filter(|method| method.as_str() == "session/load")
            .count(),
        usize::from(fail_replacement && harness != HarnessKind::Codex)
    );
}

/// Opt-in authenticated adapter check; uses a disposable project and never opens
/// the controller database. Supply MJ_CLEAR_ADAPTER and MJ_CLEAR_HARNESS.
#[tokio::test]
#[ignore = "requires an authenticated ACP adapter and makes live provider requests"]
async fn live_adapter_compacts_and_replaces_context() {
    let temp = tempfile::tempdir().unwrap();
    let mut spec = silent_bridge_spec(mj_core::activity::StallPolicy {
        silence: None,
        tool_call: None,
    });
    spec.command = std::env::var("MJ_CLEAR_ADAPTER").unwrap().into();
    spec.harness = match std::env::var("MJ_CLEAR_HARNESS").unwrap().as_str() {
        "codex" => HarnessKind::Codex,
        "claude" => HarnessKind::Claude,
        other => panic!("unsupported live harness: {other}"),
    };
    spec.cwd = temp.path().to_path_buf();
    spec.verdict = None;
    let (tx, rx) = mpsc::channel(4);
    let (events_tx, mut events) = mpsc::channel(256);
    let runtime = mj_core::runtime::spawn(run(spec, rx, events_tx));
    let mut original = None;
    async fn next(events: &mut mpsc::Receiver<RuntimeEvent>) -> RuntimeEvent {
        tokio::time::timeout(Duration::from_secs(180), events.recv())
            .await
            .unwrap()
            .expect("adapter remains connected")
    }
    loop {
        match next(&mut events).await {
            RuntimeEvent::SessionStarted {
                native_session_id, ..
            } => original = Some(native_session_id),
            RuntimeEvent::SessionConfigured { .. } => break,
            _ => {}
        }
    }
    for (id, text) in [
        ("hello", "Reply with just hello. Do not use tools."),
        ("compact", "/compact"),
    ] {
        tx.send(CommandRequest::Prompt {
            request_id: id.into(),
            prompt: vec![ContentBlock::from(text)],
        })
        .await
        .unwrap();
        loop {
            match next(&mut events).await {
                RuntimeEvent::PromptFinished { request_id, .. } if request_id == id => break,
                RuntimeEvent::CommandRejected {
                    request_id,
                    message,
                    ..
                } if request_id == id => panic!("{id}: {message}"),
                _ => {}
            }
        }
        eprintln!("live adapter: {id} completed");
    }
    tx.send(CommandRequest::ClearContext {
        request_id: "clear".into(),
    })
    .await
    .unwrap();
    loop {
        match next(&mut events).await {
            RuntimeEvent::ContextCleared {
                native_session_id, ..
            } => {
                assert_ne!(Some(native_session_id), original);
                eprintln!("live adapter: native identity replaced");
            }
            RuntimeEvent::SessionConfigured { .. } => break,
            RuntimeEvent::CommandRejected { message, .. } => panic!("clear: {message}"),
            _ => {}
        }
    }
    drop(tx);
    while events.recv().await.is_some() {}
    runtime.await.unwrap().unwrap();
}

// Hard-won: 7c4a57a: Reviewers saw only “Bash” in Kimi permission forms, not the command being approved.
#[test]
fn a_permission_form_shows_the_command_it_approves() {
    // I2-5: Kimi's reviewer asked "requests permission: Bash" with no command.
    assert_eq!(
        permission_title_with_command("Bash", Some(&serde_json::json!({"command": "ls -la"}))),
        "Bash\n$ ls -la"
    );
    assert_eq!(
        permission_title_with_command(
            "Shell",
            Some(&serde_json::json!({"command": ["git", "status"]}))
        ),
        "Shell\n$ git status"
    );
    // A title that already names the command is not repeated.
    assert_eq!(
        permission_title_with_command(
            "Run ls -la",
            Some(&serde_json::json!({"command": "ls -la"}))
        ),
        "Run ls -la"
    );
    assert_eq!(
        permission_title_with_command("Edit a.py", None),
        "Edit a.py"
    );
}

/// R4-10: Kimi's Bash call carries no `rawInput`. The command exists only as
/// the call's streamed text content, `{"command": ...}`, so the form read
/// "Kimi Code requests permission: Bash" and nothing else. The recorded
/// updates are replayed from the reviewer journal R4 saved
/// (`reviewer-B-kimi-bash-permission.jsonl`), followed by a permission request
/// that names the call and carries no input, as Kimi's did. Kimi has no
/// guardian of its own, and the Mjolnir guardian's reviewer cannot start here
/// (there is no `kimi-probe`), so the request reaches the person's form with
/// the reason first.
// Hard-won: 11ace4e: Kimi permission forms omitted commands streamed in tool content rather than rawInput.
#[tokio::test]
async fn kimi_permission_form_shows_the_command_streamed_as_tool_content() {
    use serde_json::{Value, json};
    use tokio::io::{AsyncBufReadExt, AsyncWriteExt, BufReader};

    let (client, agent) = tokio::io::duplex(64 * 1024);
    let (client_read, client_write) = tokio::io::split(client);
    let (agent_read, mut agent_write) = tokio::io::split(agent);
    let (commands, mut requests) = mpsc::channel(16);
    let (event_tx, mut events) = mpsc::channel(256);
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
        command: "kimi-probe".into(),
        args: vec![],
        environment: BTreeMap::new(),
        cwd: "/workspace".into(),
        additional_directories: vec![],
        extra_mcp_servers: vec![],
        project_memory: None,
        resume_session: None,
        native_session_history: NativeSessionHistory::LoadBeforeReplace,
        accepted_config: Default::default(),
        initial_model: None,
        harness: HarnessKind::Kimi,
        execution_policy: ExecutionPolicy::ConfiguredApprovals,
        discovery: false,
        approval_choices: Default::default(),
        acp_activity: AcpActivityClock::default(),
        step_clock: StepClock::default(),
        tools_in_flight: Default::default(),
        terminal_owner: None,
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
    let mut input = BufReader::new(agent_read).lines();
    let mut next_message = async || -> Value {
        let line = tokio::time::timeout(Duration::from_secs(5), input.next_line())
            .await
            .expect("ACP message timed out")
            .unwrap()
            .expect("ACP closed unexpectedly");
        serde_json::from_str(&line).unwrap()
    };
    let mut send = async |message: Value| {
        agent_write
            .write_all(format!("{message}\n").as_bytes())
            .await
            .unwrap();
    };

    // Answer the session setup, whatever it asks for, until the prompt.
    commands
        .send(CommandRequest::Prompt {
            request_id: "review-1".into(),
            prompt: vec![ContentBlock::Text(TextContent::new("review the change"))],
        })
        .await
        .unwrap();
    loop {
        let message = next_message().await;
        let result = match message["method"].as_str() {
            Some("initialize") => json!({"protocolVersion": 1}),
            Some("session/new") => json!({"sessionId": "kimi-session"}),
            Some("session/prompt") => break,
            _ => json!({}),
        };
        if !message["id"].is_null() {
            send(json!({"jsonrpc": "2.0", "id": message["id"], "result": result})).await;
        }
    }

    let journal = include_str!("testdata/kimi_bash_permission.jsonl");
    let mut tool_call_id = None;
    for line in journal.lines() {
        let event: Value = serde_json::from_str(line).unwrap();
        let observation = &event["observation"];
        if observation["type"] != "session_update" {
            continue;
        }
        let update = observation["data"]["update"].clone();
        tool_call_id = update["toolCallId"].as_str().map(str::to_owned);
        send(json!({
            "jsonrpc": "2.0", "method": "session/update",
            "params": {"sessionId": "kimi-session", "update": update},
        }))
        .await;
    }
    send(json!({
        "jsonrpc": "2.0", "id": "permission-1", "method": "session/request_permission",
        "params": {
            "sessionId": "kimi-session",
            "toolCall": {"toolCallId": tool_call_id.unwrap(), "title": "Bash", "kind": "execute"},
            "options": [
                {"optionId": "approve_once", "name": "Approve once", "kind": "allow_once"},
                {"optionId": "reject", "name": "Reject", "kind": "reject_once"},
            ],
        },
    }))
    .await;

    let message = loop {
        let event = tokio::time::timeout(Duration::from_secs(5), events.recv())
            .await
            .expect("the permission form must be requested")
            .expect("runtime stopped");
        if let RuntimeEvent::ElicitationRequested { request } = event {
            break request.message;
        }
    };
    let (preface, request) = message
        .split_once("Answer it yourself.\n")
        .expect("the form names why the guardian handed it over");
    assert!(
        preface.starts_with("Mjolnir guardian could not decide this request (its review failed: "),
        "{preface}"
    );
    assert_eq!(
        request,
        "Kimi Code requests permission:\nBash\n$ git status --short && git ls-files && ls -a"
    );
    driver.abort();
}

// Hard-won: 536a8f8: Escape left Kimi permission forms open after the owning turn was cancelled.
#[test]
fn cancelling_a_turn_withdraws_its_pending_permission_forms() {
    // I2-15: after Escape, Kimi left its permission request pending and the
    // form stayed open on an idle session.
    let pending = PendingElicitations::default();
    let permission_id = format!("{TOOL_PERMISSION_ID_PREFIX}1");
    let mut permission_rx = pending.register(
        pending_test_question(&permission_id),
        String::new(),
        AwayRequest::Tool("permission".into()),
    );
    let mut question_rx = pending.register(
        pending_test_question("elicitation-1"),
        String::new(),
        AwayRequest::Question,
    );
    withdraw_tool_permissions(&pending);
    assert!(
        matches!(
            permission_rx.try_recv(),
            Err(oneshot::error::TryRecvError::Closed)
        ),
        "the permission's task answers the agent with cancelled"
    );
    assert!(matches!(
        question_rx.try_recv(),
        Err(oneshot::error::TryRecvError::Empty)
    ));
    assert!(!pending.is_empty());
    assert!(pending.remove("elicitation-1").is_some());
    assert!(pending.is_empty());
}

// Hard-won: 747336f25: AFK answered a permission while a cancelled turn was being withdrawn.
#[test]
fn afk_cannot_answer_a_permission_between_withdrawal_and_form_removal() {
    let owner = OperatorAway::default();
    let pending = owner.pending_for_bridge();
    let id = format!("{TOOL_PERMISSION_ID_PREFIX}1");
    let mut permission_rx = pending.register(
        pending_test_question(&id),
        String::new(),
        AwayRequest::Tool("permission".into()),
    );

    pending.begin_withdrawal();
    owner.set(mj_core::state::OperatorPresence {
        away: true,
        revision: 1,
    });
    assert!(
        matches!(
            permission_rx.try_recv(),
            Err(oneshot::error::TryRecvError::Empty)
        ),
        "the form remains for withdrawal to remove"
    );

    pending.withdraw_tool_permissions();
    assert!(matches!(
        permission_rx.try_recv(),
        Err(oneshot::error::TryRecvError::Closed)
    ));
}

fn pending_test_question(id: &str) -> ElicitationRequest {
    ElicitationRequest {
        id: id.to_owned(),
        message: String::new(),
        title: None,
        description: None,
        fields: Vec::new(),
        tool_permission: None,
    }
}

#[tokio::test]
async fn accepted_elicitation_replies_survive_concurrent_withdrawal() {
    for accepted in [true, false] {
        let pending = PendingElicitations::default();
        let received = pending.register(
            pending_test_question("question-1"),
            String::new(),
            AwayRequest::Question,
        );
        if accepted {
            resolve_pending_elicitation(
                &pending,
                "question-1",
                ElicitationResponse::Accept {
                    content: BTreeMap::new(),
                },
            )
            .unwrap();
        }
        let response =
            await_elicitation_response(&pending, "question-1", received, std::future::ready(()))
                .await;
        assert_eq!(response.is_some(), accepted);
        assert!(pending.is_empty());
        assert!(
            resolve_pending_elicitation(&pending, "question-1", ElicitationResponse::Cancel)
                .is_err()
        );
    }
}

#[tokio::test]
async fn pending_afk_arbitration_preserves_registration_order_and_bridge_scope() {
    let owner = OperatorAway::default();
    let old = owner.pending_for_bridge();
    let current = owner.pending_for_bridge();
    // Lexical id order differs from the order in which the worker accepted them.
    let first = old.register(
        pending_test_question("question-2"),
        String::new(),
        AwayRequest::Question,
    );
    let mut repeated = current.register(
        pending_test_question("question-10"),
        String::new(),
        AwayRequest::Question,
    );
    let human = current.register(
        pending_test_question("human"),
        "native-child".into(),
        AwayRequest::Question,
    );
    resolve_pending_elicitation(&current, "human", ElicitationResponse::Decline).unwrap();
    owner.set(mj_core::state::OperatorPresence {
        away: true,
        revision: 1,
    });
    assert!(matches!(
        await_elicitation_response(&old, "question-2", first, std::future::ready(())).await,
        Some(PendingAnswer::OperatorAway)
    ));
    assert!(matches!(
        await_elicitation_response(&current, "human", human, std::future::ready(())).await,
        Some(PendingAnswer::Human(ElicitationResponse::Decline))
    ));
    assert!(matches!(
        repeated.try_recv(),
        Err(oneshot::error::TryRecvError::Empty)
    ));
    // Same ids in different bridges cannot make an old bridge withdraw new work.
    let mut reused = current.register(
        pending_test_question("question-2"),
        String::new(),
        AwayRequest::Question,
    );
    old.close();
    assert!(matches!(
        reused.try_recv(),
        Err(oneshot::error::TryRecvError::Empty)
    ));
    let mut late = old.register(
        pending_test_question("late"),
        "another-child".into(),
        AwayRequest::Question,
    );
    assert!(matches!(
        late.try_recv(),
        Err(oneshot::error::TryRecvError::Closed)
    ));
    // A missed off revision still starts a new period, and registration order wins.
    owner.set(mj_core::state::OperatorPresence {
        away: true,
        revision: 3,
    });
    assert!(matches!(
        await_elicitation_response(&current, "question-10", repeated, std::future::ready(())).await,
        Some(PendingAnswer::OperatorAway)
    ));
    assert!(matches!(
        reused.try_recv(),
        Err(oneshot::error::TryRecvError::Empty)
    ));
    current.close();
    assert!(matches!(
        reused.try_recv(),
        Err(oneshot::error::TryRecvError::Closed)
    ));
    let next = owner.pending_for_bridge();
    let mut restarted = next.register(
        pending_test_question("question-2"),
        String::new(),
        AwayRequest::Question,
    );
    assert!(
        matches!(
            restarted.try_recv(),
            Err(oneshot::error::TryRecvError::Empty)
        ),
        "bridge cleanup retains the period's refusal memory"
    );
}

#[tokio::test]
async fn permission_cancel_and_afk_claim_the_pending_entry_once() {
    for cancel_first in [true, false] {
        let owner = OperatorAway::default();
        let pending = owner.pending_for_bridge();
        let id = format!("{TOOL_PERMISSION_ID_PREFIX}1");
        let received = pending.register(
            pending_test_question(&id),
            String::new(),
            AwayRequest::Tool("command".into()),
        );
        let cancelled = cancel_first.then(|| {
            pending
                .take_turn_cancel(&id, &ElicitationResponse::Cancel)
                .unwrap()
        });
        owner.set(mj_core::state::OperatorPresence {
            away: true,
            revision: 1,
        });
        assert!(
            pending
                .take_turn_cancel(&id, &ElicitationResponse::Cancel)
                .is_none()
        );
        assert!(resolve_pending_elicitation(&pending, &id, ElicitationResponse::Decline).is_err());
        // The cancellation owner retains the sender until session/cancel is sent.
        drop(cancelled);
        let answer =
            await_elicitation_response(&pending, &id, received, std::future::ready(())).await;
        assert_eq!(
            matches!(answer, Some(PendingAnswer::OperatorAway)),
            !cancel_first
        );
    }
}

// Hard-won: 710ffb6: Codex thread-not-found errors were mislabeled as stray ACP output.
#[test]
fn an_agent_error_is_not_blamed_on_stray_bridge_output() {
    // Launch finding I2-7: a missing Codex thread came back with a hint about
    // login-shell output that had nothing to do with it.
    let agent = protocol_failure(
        agent_client_protocol::Error::internal_error()
            .data(serde_json::json!("thread not found: t1")),
        false,
    )
    .to_string();
    assert!(agent.contains("thread not found"), "{agent}");
    assert!(!agent.contains("bridge stdout"), "{agent}");
    // Output the transport could not parse, or a connection that broke, is
    // what the hint is for.
    let garbage = protocol_failure(
        agent_client_protocol::Error::parse_error().data(serde_json::json!("x")),
        false,
    )
    .to_string();
    assert!(
        garbage.contains("bridge stdout must contain only JSON-RPC frames"),
        "{garbage}"
    );
    let closed = protocol_failure(agent_client_protocol::Error::internal_error(), true).to_string();
    assert!(
        closed.contains("bridge stdout must contain only JSON-RPC frames"),
        "{closed}"
    );
}

/// A Kimi launcher printed installer lines on the bridge's stdout before the
/// agent's first frame, and the transport answered each with a parse error
/// and never initialized (#1136). Those lines are skipped, not answered.
// Hard-won: 2fe3b29: Kimi installer text on stdout corrupted ACP initialization before its first frame.
#[tokio::test]
async fn launcher_lines_before_the_first_frame_do_not_break_initialize() {
    use tokio::io::{AsyncBufReadExt, AsyncWriteExt, BufReader};

    let (client_stream, bridge_stream) = tokio::io::duplex(64 * 1024);
    let (bridge_read, mut bridge_write) = tokio::io::split(bridge_stream);
    // What the client sent. Shared rather than returned: the stdout relay
    // keeps the client stream open, so the bridge never sees end of input.
    let received = Arc::new(Mutex::new(Vec::<serde_json::Value>::new()));
    let bridge_received = received.clone();
    let bridge = mj_core::runtime::spawn(async move {
        bridge_write
            .write_all(b"==> Detected target: linux-x64\n")
            .await
            .unwrap();
        let mut lines = BufReader::new(bridge_read).lines();
        while let Some(line) = lines.next_line().await.unwrap() {
            let message: serde_json::Value = serde_json::from_str(&line).unwrap();
            bridge_received.lock().unwrap().push(message.clone());
            let id = message["id"].clone();
            let response = match message["method"].as_str() {
                Some("initialize") => {
                    serde_json::json!({"jsonrpc": "2.0", "id": id, "result": {"protocolVersion": 1}})
                }
                Some("session/new") => serde_json::json!({
                    "jsonrpc": "2.0", "id": id, "result": {"sessionId": "scripted"}
                }),
                _ => continue,
            };
            bridge_write
                .write_all(format!("{response}\n").as_bytes())
                .await
                .unwrap();
        }
    });
    let (client_read, client_write) = tokio::io::split(client_stream);
    let transport = ByteStreams::new(
        client_write.compat_write(),
        crate::acp::skip_stdout_preamble(client_read).compat(),
    );
    let (request_tx, mut request_rx) = mpsc::channel(4);
    let (event_tx, mut event_rx) = mpsc::channel(64);
    let events = mj_core::runtime::spawn(async move { while event_rx.recv().await.is_some() {} });
    let opened = Arc::new(Mutex::new(None));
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
        command: "scripted".into(),
        args: Vec::new(),
        environment: BTreeMap::new(),
        cwd: std::env::current_dir().unwrap(),
        additional_directories: Vec::new(),
        extra_mcp_servers: Vec::new(),
        project_memory: None,
        resume_session: None,
        native_session_history: NativeSessionHistory::LoadBeforeReplace,
        accepted_config: Default::default(),
        initial_model: None,
        harness: HarnessKind::Kimi,
        execution_policy: ExecutionPolicy::ConfiguredApprovals,
        discovery: false,
        approval_choices: Default::default(),
        acp_activity: AcpActivityClock::default(),
        step_clock: crate::acp::StepClock::default(),
        tools_in_flight: Default::default(),
        terminal_owner: None,
        turn_context: Default::default(),
        verdict: Some(crate::acp::VerdictSource::Disabled),
        stall_policy: None,
    };
    let driver = mj_core::runtime::spawn({
        let opened = opened.clone();
        async move { drive(transport, spec, &mut request_rx, event_tx, opened, false).await }
    });
    tokio::time::timeout(Duration::from_secs(30), async {
        while opened.lock().unwrap().is_none() {
            tokio::time::sleep(Duration::from_millis(10)).await;
        }
    })
    .await
    .expect("the session must open despite the launcher's lines");
    drop(request_tx);
    driver.abort();
    let _ = driver.await;
    events.abort();
    bridge.abort();
    let received = received.lock().unwrap().clone();
    assert_eq!(received[0]["method"], "initialize");
    assert!(
        received
            .iter()
            .all(|message| message.get("error").is_none()),
        "the client answered launcher output with an error: {received:?}"
    );
}

/// R8-2: the exit record's first line names why the worker stopped. The
/// bridge's stderr tail used to come first, so a resume that failed on a
/// refused mode showed "ACP bridge stderr:" and the bridge's log lines.
// Hard-won: e794b25: Resume errors stored a 96-line diagnostics dump instead of the cause.
#[test]
fn a_worker_exit_reason_names_the_cause_before_the_bridge_stderr() {
    let error = anyhow::anyhow!(
        "Internal error: {{\n  \"details\": \"Cannot set permission mode to auto: auto mode \
         unavailable for this model\"\n}}"
    )
    .context("select required ACP execution mode auto")
    .context(format!(
        "{BRIDGE_STDERR_CONTEXT}\n[session/create] phase=models durationMs=1\n\
         [session/create] phase=register durationMs=1"
    ));

    let reason = worker_exit_reason(&error);
    let mut lines = reason.lines();
    assert_eq!(
        lines.next(),
        Some(
            "select required ACP execution mode auto: Internal error: { \"details\": \"Cannot \
             set permission mode to auto: auto mode unavailable for this model\" }"
        )
    );
    assert_eq!(lines.next(), Some(BRIDGE_STDERR_CONTEXT));
    assert!(reason.ends_with("[session/create] phase=register durationMs=1"));

    // The marker supplies the first line even when cleanup also reported
    // an error. The bridge stderr remains available below that cause.
    let error = anyhow::Error::new(mj_core::relay::WorkerHarnessStartupFailure {
        kind: None,
        message: "load ACP session failed".to_owned(),
    })
    .context(format!("{BRIDGE_STDERR_CONTEXT}\nbridge diagnostic"))
    .context("ACP cleanup also failed");
    assert_eq!(
        worker_exit_reason(&error),
        format!("load ACP session failed\n{BRIDGE_STDERR_CONTEXT}\nbridge diagnostic")
    );

    // A failure with no stderr is the chain on one line.
    let error = anyhow::anyhow!("durable relay open failed").context("start worker");
    assert_eq!(
        worker_exit_reason(&error),
        "start worker: durable relay open failed"
    );
}

/// A form the harness withdraws itself (`$/cancel_request` on its
/// `elicitation/create`) still resolves as cancelled. Keeping the classifier
/// away from open forms must not keep a withdrawn form alive (I1-6).
#[tokio::test(flavor = "current_thread")]
async fn a_form_the_harness_withdraws_still_resolves() {
    use tokio::io::{AsyncBufReadExt, AsyncWriteExt, BufReader};
    let (client_stream, bridge_stream) = tokio::io::duplex(64 * 1024);
    let bridge = mj_core::runtime::spawn(async move {
        let (read, mut write) = tokio::io::split(bridge_stream);
        let mut lines = BufReader::new(read).lines();
        let mut prompt_id = None;
        let mut options = muse_policy_options();
        while let Some(line) = lines.next_line().await.expect("read bridge input") {
            let message: serde_json::Value = serde_json::from_str(&line).expect("valid JSON-RPC");
            let id = message
                .get("id")
                .cloned()
                .unwrap_or(serde_json::Value::Null);
            if id == "ask-1" {
                let reply = serde_json::json!({
                    "jsonrpc": "2.0",
                    "id": prompt_id.take().expect("prompt id recorded"),
                    "result": {"stopReason": "cancelled"},
                });
                write
                    .write_all(format!("{reply}\n").as_bytes())
                    .await
                    .unwrap();
                continue;
            }
            let response = match message.get("method").and_then(serde_json::Value::as_str) {
                Some("initialize") => {
                    serde_json::json!({"jsonrpc":"2.0", "id":id, "result":{"protocolVersion":1}})
                }
                Some("session/new") => serde_json::json!({
                    "jsonrpc":"2.0", "id":id,
                    "result":{"sessionId":"scripted", "configOptions":options},
                }),
                Some("session/set_config_option") => {
                    select_option(&mut options, &message["params"]);
                    serde_json::json!({"jsonrpc":"2.0", "id":id, "result":{"configOptions":options}})
                }
                Some("session/prompt") => {
                    prompt_id = Some(id);
                    write
                        .write_all(format!("{}\n", architecture_form()).as_bytes())
                        .await
                        .unwrap();
                    serde_json::json!({
                        "jsonrpc": "2.0",
                        "method": "$/cancel_request",
                        "params": {"requestId": "ask-1"},
                    })
                }
                _ => continue,
            };
            if write
                .write_all(format!("{response}\n").as_bytes())
                .await
                .is_err()
            {
                break;
            }
        }
    });
    let (client_read, client_write) = tokio::io::split(client_stream);
    let transport = ByteStreams::new(client_write.compat_write(), client_read.compat());
    let (request_tx, mut request_rx) = mpsc::channel(4);
    let (event_tx, mut event_rx) = mpsc::channel(64);
    let spec = silent_bridge_spec(mj_core::activity::StallPolicy {
        silence: None,
        tool_call: None,
    });
    let mut driver = mj_core::runtime::spawn(async move {
        drive(
            transport,
            spec,
            &mut request_rx,
            event_tx,
            Arc::new(Mutex::new(None)),
            false,
        )
        .await
    });
    request_tx
        .send(CommandRequest::Prompt {
            request_id: "prompt-1".into(),
            prompt: vec![ContentBlock::from("Ask me which architecture to use")],
        })
        .await
        .unwrap();
    let (requested, resolved) = tokio::time::timeout(Duration::from_secs(5), async {
        let mut requested = None;
        loop {
            let Some(event) = event_rx.recv().await else {
                panic!("runtime stopped: {:?}", (&mut driver).await);
            };
            match event {
                RuntimeEvent::ElicitationRequested { request } => requested = Some(request.id),
                RuntimeEvent::ElicitationResolved {
                    elicitation_id,
                    action,
                    reply,
                    ..
                } => {
                    assert!(reply.is_none(), "harness withdrawal is not a user reply");
                    break (requested, (elicitation_id, action));
                }
                _ => {}
            }
        }
    })
    .await
    .expect("a withdrawn form resolves");
    let requested = requested.expect("the runtime published the form");
    assert!(requested.starts_with("elicitation-"));
    assert_eq!(resolved, (requested, "cancel".to_owned()));
    drop(request_tx);
    let _ = tokio::time::timeout(Duration::from_secs(5), driver).await;
    bridge.abort();
}

/// An adapter that, once asked for typed failures, ends the first prompt the
/// way it ended issue 1217's: `end_turn`, no agent text, and the provider's
/// error as a `sessionFailure` record on the response. Reports whether the
/// worker's `initialize` asked for the records.
async fn typed_failure_bridge(stream: tokio::io::DuplexStream, failure: serde_json::Value) -> bool {
    use tokio::io::{AsyncBufReadExt, AsyncWriteExt, BufReader};

    let (read, mut write) = tokio::io::split(stream);
    let mut lines = BufReader::new(read).lines();
    let mut asked = false;
    while let Ok(Some(line)) = lines.next_line().await {
        let request: serde_json::Value =
            serde_json::from_str(&line).expect("fake adapter input is JSON-RPC");
        let Some(method) = request.get("method").and_then(serde_json::Value::as_str) else {
            continue;
        };
        let id = request
            .get("id")
            .cloned()
            .unwrap_or(serde_json::Value::Null);
        let result = match method {
            "initialize" => {
                asked = request
                    .pointer("/params/clientCapabilities/_meta/jetbrains/air/capabilities")
                    .and_then(serde_json::Value::as_array)
                    .is_some_and(|names| names.iter().any(|name| name == "sessionFailure"));
                serde_json::json!({"protocolVersion": 1})
            }
            "session/new" => serde_json::json!({
                "sessionId": "typed-failure",
                "modes": {
                    "currentModeId": "agent",
                    "availableModes": [{"id": "agent", "name": "Agent"}, {"id": "auto", "name": "Auto"}],
                },
            }),
            "session/prompt" => serde_json::json!({
                "stopReason": "end_turn",
                "_meta": {"jetbrains": {"air": {"version": 1, "sessionFailure": failure}}},
            }),
            _ if !id.is_null() => serde_json::json!({}),
            _ => continue,
        };
        let message = serde_json::json!({"jsonrpc": "2.0", "id": id, "result": result});
        if write
            .write_all(format!("{message}\n").as_bytes())
            .await
            .is_err()
        {
            break;
        }
    }
    asked
}

// Hard-won: 03e1b5a: Codex model failures counted as completed turns and asked child agents for reports they had not written.
#[tokio::test]
async fn a_typed_bridge_failure_fails_the_turn_with_the_providers_reason() {
    for (harness, failure_kind, actions, expected_stop) in [
        (
            HarnessKind::Codex,
            None,
            vec!["retry"],
            PROMPT_ERROR_STOP_REASON,
        ),
        (
            HarnessKind::Claude,
            None,
            vec!["retry"],
            PROMPT_ERROR_STOP_REASON,
        ),
        (
            HarnessKind::Claude,
            Some("quota_exhausted"),
            vec![],
            mj_core::diagnostic::QUOTA_STOP_REASON,
        ),
        (
            HarnessKind::Claude,
            Some("rate_limited"),
            vec!["retry"],
            PROMPT_ERROR_STOP_REASON,
        ),
        (
            HarnessKind::Claude,
            Some("budget_exhausted"),
            vec!["new_session"],
            PROMPT_ERROR_STOP_REASON,
        ),
        (
            HarnessKind::Claude,
            Some("context_exhausted"),
            vec!["new_session"],
            PROMPT_ERROR_STOP_REASON,
        ),
    ] {
        let title = if failure_kind.is_some() {
            "This usage limit was reached"
        } else {
            r#"{"type":"error","error":{"message":"model 'gpt-6-luna' is not enabled in rustponsesapi"},"status":400}"#
        };
        let failure = serde_json::json!({"id":"turn-1:error", "revision":1,
        "category":if failure_kind.is_some() {"limit"} else {"service"},
        "severity":"error", "actions":actions, "title":title});
        let (client_stream, bridge_stream) = tokio::io::duplex(64 * 1024);
        let bridge = mj_core::runtime::spawn(typed_failure_bridge(bridge_stream, failure));
        let (client_read, client_write) = tokio::io::split(client_stream);
        let transport = ByteStreams::new(client_write.compat_write(), client_read.compat());
        let (request_tx, mut request_rx) = mpsc::channel(4);
        let (event_tx, mut event_rx) = mpsc::channel(64);
        let mut spec = reload_fallback_spec(harness);
        spec.resume_session = None;
        let driver = mj_core::runtime::spawn(async move {
            drive(
                transport,
                spec,
                &mut request_rx,
                event_tx,
                Arc::new(Mutex::new(None)),
                false,
            )
            .await
        });

        request_tx
            .send(CommandRequest::Prompt {
                request_id: "task".into(),
                prompt: vec![ContentBlock::Text(TextContent::new("Do the task."))],
            })
            .await
            .unwrap();
        let mut warnings = Vec::new();
        let (stop_reason, diagnostic) = loop {
            let event = tokio::time::timeout(Duration::from_secs(5), event_rx.recv())
                .await
                .expect("the runtime keeps reporting");
            let Some(event) = event else {
                panic!(
                    "{harness:?} {failure_kind:?}: driver ended before failure: {:?}",
                    driver.await
                );
            };
            match event {
                RuntimeEvent::Warning { message } if message.starts_with("prompt") => {
                    warnings.push(message)
                }
                RuntimeEvent::PromptFinished {
                    stop_reason,
                    diagnostic,
                    ..
                } => break (stop_reason, diagnostic),
                _ => {}
            }
        };
        assert_eq!(stop_reason, expected_stop);
        let diagnostic = diagnostic.expect("a failed turn carries its diagnostic");
        let expected_message = if failure_kind.is_some() {
            title
        } else {
            "model 'gpt-6-luna' is not enabled in rustponsesapi"
        };
        assert_eq!(diagnostic.message, expected_message);
        assert_eq!(
            diagnostic.http_status,
            failure_kind.is_none().then_some(400)
        );
        let label = if expected_stop == mj_core::diagnostic::QUOTA_STOP_REASON {
            "prompt failed (usage limit reached)"
        } else {
            "prompt failed"
        };
        assert_eq!(warnings, vec![format!("{label}: {expected_message}")]);

        drop(request_tx);
        let _ = tokio::time::timeout(Duration::from_secs(5), driver).await;
        assert!(
            bridge.await.unwrap(),
            "both adapters are asked for typed failures"
        );
    }
}

/// A fake OpenCode that opens one session and holds each prompt until
/// `release` fires.
async fn held_prompt_bridge(
    stream: tokio::io::DuplexStream,
    observed: mpsc::UnboundedSender<String>,
    mut release: mpsc::UnboundedReceiver<()>,
) {
    use tokio::io::{AsyncBufReadExt, AsyncWriteExt, BufReader};

    let (read, mut write) = tokio::io::split(stream);
    let mut lines = BufReader::new(read).lines();
    while let Some(line) = lines.next_line().await.expect("read fake adapter input") {
        let request: serde_json::Value =
            serde_json::from_str(&line).expect("fake adapter input is JSON-RPC");
        let Some(method) = request.get("method").and_then(serde_json::Value::as_str) else {
            continue;
        };
        let _ = observed.send(method.to_owned());
        let id = request
            .get("id")
            .cloned()
            .unwrap_or(serde_json::Value::Null);
        let result = match method {
            "initialize" => serde_json::json!({"protocolVersion": 1}),
            "session/new" => serde_json::json!({"sessionId": "ses_opencode"}),
            "session/prompt" => {
                release.recv().await;
                serde_json::json!({"stopReason": "end_turn"})
            }
            _ if !id.is_null() => serde_json::json!({}),
            _ => continue,
        };
        let response = serde_json::json!({"jsonrpc": "2.0", "id": id, "result": result});
        if write
            .write_all(format!("{response}\n").as_bytes())
            .await
            .is_err()
        {
            break;
        }
    }
}

/// Wait until the fake bridge has seen `method`.
async fn wait_for(observed: &mut mpsc::UnboundedReceiver<String>, method: &str) {
    tokio::time::timeout(Duration::from_secs(5), async {
        while let Some(seen) = observed.recv().await {
            if seen == method {
                return;
            }
        }
        panic!("the fake bridge stopped before {method}");
    })
    .await
    .unwrap_or_else(|_| panic!("no {method}"));
}

/// When the profile's OpenCode logins change, the session reloads on a fresh
/// bridge to import them: never in the middle of a turn, and always the same
/// native session.
#[tokio::test]
async fn opencode_reloads_its_session_for_changed_logins_only_between_turns() {
    let root = tempfile::tempdir().unwrap();
    let home = root.path().join("profile/opencode");
    let logins = home.join(HarnessKind::OpenCode.credential_file_name());
    std::fs::create_dir_all(logins.parent().unwrap()).unwrap();
    std::fs::write(&logins, r#"[{"id":"cred_first"}]"#).unwrap();
    let environment = BTreeMap::from([
        (
            "XDG_CONFIG_HOME".to_owned(),
            root.path().join("profile").to_string_lossy().into_owned(),
        ),
        (
            "XDG_DATA_HOME".to_owned(),
            home.join(".data").to_string_lossy().into_owned(),
        ),
    ]);
    let mut spec = reload_fallback_spec(HarnessKind::OpenCode);
    spec.resume_session = None;
    spec.imported_logins =
        Some(super::opencode_logins::ImportedLogins::prepare(&environment).unwrap());
    spec.environment = environment;

    let (observed_tx, mut observed_rx) = mpsc::unbounded_channel();
    let (release_tx, release_rx) = mpsc::unbounded_channel();
    let (client_stream, bridge_stream) = tokio::io::duplex(64 * 1024);
    let bridge =
        mj_core::runtime::spawn(held_prompt_bridge(bridge_stream, observed_tx, release_rx));
    let (client_read, client_write) = tokio::io::split(client_stream);
    let transport = ByteStreams::new(client_write.compat_write(), client_read.compat());
    let (request_tx, mut request_rx) = mpsc::channel(1);
    let (event_tx, mut event_rx) = mpsc::channel(256);
    let driver = mj_core::runtime::spawn(async move {
        drive(
            transport,
            spec,
            &mut request_rx,
            event_tx,
            Arc::new(Mutex::new(None)),
            false,
        )
        .await
    });
    wait_for(&mut observed_rx, "session/new").await;
    request_tx
        .send(CommandRequest::Prompt {
            request_id: "turn".into(),
            prompt: vec![ContentBlock::Text(TextContent::new("work"))],
        })
        .await
        .unwrap();
    wait_for(&mut observed_rx, "session/prompt").await;

    // The logins change while the turn runs; the turn is left alone.
    std::fs::write(&logins, r#"[{"id":"cred_second"}]"#).unwrap();
    tokio::time::sleep(super::opencode_logins::CHECK_INTERVAL * 10).await;
    assert!(!driver.is_finished(), "a reload interrupted the turn");

    release_tx.send(()).unwrap();
    let restart = tokio::time::timeout(Duration::from_secs(5), driver)
        .await
        .expect("the idle session reloads")
        .expect("the runtime task does not panic")
        .expect("the reload is not an error");
    assert!(
        matches!(&restart, Some(SessionRestart::ReloadLogins(session)) if session == "ses_opencode"),
        "{restart:?}"
    );
    let mut finished = false;
    while let Ok(event) = event_rx.try_recv() {
        finished |= matches!(event, RuntimeEvent::PromptFinished { request_id, .. } if request_id == "turn");
    }
    assert!(finished, "the turn finished before the reload");
    bridge.abort();
}

// Hard-won: ad4c24b: worker-local retirement must traverse the real FIFO without serialization.
#[cfg(unix)]
#[tokio::test]
async fn real_bridge_retirement_runs_through_worker_fifo_without_serialization() {
    let temp = tempfile::tempdir().unwrap();
    let relay = Arc::new(crate::relay::RelayCell::new(
        crate::relay::DurableRelay::open(temp.path(), "retirement-fifo", "test").unwrap(),
    ));
    let mut spec = silent_bridge_spec(mj_core::activity::StallPolicy {
        silence: None,
        tool_call: None,
    });
    spec.harness = HarnessKind::Codex;
    spec.command = "python3".into();
    spec.args = vec!["-u".into(), "-c".into(), r#"
import json, sys
for line in sys.stdin:
    request = json.loads(line)
    if 'method' not in request or 'id' not in request: continue
    method = request['method']
    result = {'protocolVersion':1} if method == 'initialize' else {'sessionId':'retirement-native', 'modes':{'currentModeId':'agent','availableModes':[{'id':'agent','name':'Agent'},{'id':'plan','name':'Plan'}]}} if method == 'session/new' else {}
    print(json.dumps({'jsonrpc':'2.0','id':request['id'],'result':result}), flush=True)
"#.into()];
    spec.cwd = temp.path().to_owned();
    spec.terminal_owner = Some(Arc::downgrade(&relay));
    let (commands, requests) = mpsc::channel(1);
    drop(commands);
    let (events, received) = mpsc::channel(64);
    let (_wake, wakes) = mpsc::channel(1);
    let (unused_commands, _unused_requests) = mpsc::channel(1);
    let (shell_events, _shell_received) = mpsc::channel(1);
    let shells = crate::user_shell::UserShellRegistry::new(
        temp.path().to_owned(),
        BTreeMap::new(),
        shell_events,
    );
    let coordinator =
        mj_core::runtime::spawn(crate::worker_runtime::run_relay_coordinator_with_verdict(
            relay.clone(),
            received,
            wakes,
            unused_commands,
            shells,
            None,
            None,
            None,
        ));
    let runtime = mj_core::runtime::spawn(run(spec, requests, events));
    // Join both even if either fails, so the fixture leaves no runtime behind.
    let (runtime_result, coordinator_result) = tokio::join!(runtime, coordinator);
    runtime_result.unwrap().unwrap();
    coordinator_result.unwrap().unwrap();
    let active_empty = relay
        .read(|state| state.operational_state().active_agent_terminals.is_empty())
        .await;
    assert!(active_empty);
    let opened = relay
        .read(|state| {
            state
                .events_after(0, crate::relay::RELAY_EVENT_GENESIS_DIGEST)
                .unwrap()
                .iter()
                .any(|event| {
                    matches!(
                        event.observation,
                        mj_core::relay::RelayObservation::SessionOpened { .. }
                    )
                })
        })
        .await;
    assert!(opened);
}

/// Replay pinned-adapter lifecycle replies (Claude source-derived) against real driver requests.
// Hard-won: 621276a78: the unsupported-adapter branch had no phase that reached it.
// Hard-won: 5fc951f2e: shared Claude profiles were told to use unregistered tools.
#[tokio::test]
async fn session_instructions_system_prompt_contract_replays_pinned_adapters() {
    use tokio::io::{AsyncBufReadExt, AsyncWriteExt, BufReader};
    for (harness, recording) in [
        (
            HarnessKind::Kimi,
            include_str!("testdata/project-memory/kimi-opens.jsonl"),
        ),
        (
            HarnessKind::OpenCode,
            include_str!("testdata/project-memory/opencode-opens.jsonl"),
        ),
        (
            HarnessKind::Grok,
            include_str!("testdata/project-memory/grok-opens.jsonl"),
        ),
        (
            HarnessKind::Claude,
            include_str!("testdata/project-memory/claude-opens.jsonl"),
        ),
        (
            HarnessKind::Codex,
            include_str!("testdata/project-memory/codex-opens.jsonl"),
        ),
        (
            HarnessKind::Muse,
            include_str!("testdata/project-memory/muse-opens.jsonl"),
        ),
        (
            HarnessKind::Dsh,
            include_str!("testdata/project-memory/dsh-opens.jsonl"),
        ),
        (
            HarnessKind::Antigravity,
            include_str!("testdata/project-memory/antigravity-opens.jsonl"),
        ),
    ] {
        let replies: BTreeMap<String, serde_json::Value> = recording
            .lines()
            .map(|line| {
                let value: serde_json::Value = serde_json::from_str(line).unwrap();
                (
                    value["method"].as_str().unwrap().into(),
                    value["result"].clone(),
                )
            })
            .collect();
        for phase in [
            "new",
            "unregistered-profile",
            "load",
            "resume",
            "clear",
            "unreadable-load",
            "fifo-load",
            "unsupported-adapter",
            "unsupported-brief-writer",
            "unsupported-reviewer",
        ] {
            if phase == "unregistered-profile" && harness != HarnessKind::Claude {
                continue;
            }
            #[cfg(not(unix))]
            if phase == "fifo-load" {
                continue;
            }
            let resumed = matches!(
                phase,
                "load" | "resume" | "unreadable-load" | "fifo-load" | "unsupported-adapter"
            );
            let temp = tempfile::tempdir().unwrap();
            let native_file = matches!(
                harness,
                HarnessKind::Kimi | HarnessKind::OpenCode | HarnessKind::Grok
            );
            if native_file
                && matches!(
                    phase,
                    "unsupported-adapter"
                        | "unsupported-brief-writer"
                        | "unsupported-reviewer"
                        | "unreadable-load"
                        | "fifo-load"
                )
            {
                continue;
            }
            let staged_home = harness.home_from_environment(temp.path().join("profile"));
            std::fs::create_dir_all(&staged_home).unwrap();
            let native_path = staged_home.join(harness.agent_instructions_file());
            std::fs::write(&native_path, "user profile instructions\r\n").unwrap();
            let mut spec = reload_fallback_spec(harness);
            spec.environment.insert(
                harness.home_env().into(),
                temp.path().join("profile").to_string_lossy().into(),
            );
            spec.resume_session = resumed.then(|| "native".into());
            spec.instruction_role = match phase {
                "unsupported-brief-writer" => Some(InstructionRole::BriefWriter),
                "unsupported-reviewer" => Some(InstructionRole::Reviewer),
                _ => None,
            };
            spec.subagent_mcp_socket = Some(worker_socket(SubagentMcpRole::MessageOnly));
            spec.subagent_mcp_socket
                .as_mut()
                .unwrap()
                .profile_registration =
                harness == HarnessKind::Claude && phase != "unregistered-profile";
            spec.subagent_mcp_socket.as_mut().unwrap().review_tools = true;
            spec.project_memory = Some(ProjectMemoryLaunchConfig {
                history_socket: None,
                project_key: "test".into(),
                root: temp.path().join("memory"),
                baseline_root: temp.path().join("baseline"),
                repository_roots: BTreeMap::new(),
                mcp_delivery: ProjectMemoryMcpDelivery::Acp,
            });
            let index = spec
                .project_memory
                .as_ref()
                .unwrap()
                .root
                .join(mj_core::project_memory::MEMORY_INDEX);
            if phase == "unreadable-load" {
                std::fs::create_dir_all(index.parent().unwrap()).unwrap();
                std::fs::write(&index, [0xff]).unwrap();
            }
            #[cfg(unix)]
            if phase == "fifo-load" {
                use std::os::unix::ffi::OsStrExt;
                std::fs::create_dir_all(index.parent().unwrap()).unwrap();
                let fifo = std::ffi::CString::new(index.as_os_str().as_bytes()).unwrap();
                assert_eq!(unsafe { libc::mkfifo(fifo.as_ptr(), 0o600) }, 0);
            }
            let (expected_events, _rx) = mpsc::channel(256);
            let expected = instructions::compose(&spec, true, &expected_events.clone().into())
                .await
                .unwrap();
            if phase == "unregistered-profile" {
                assert!(!expected.contains("send_message"));
                assert!(!expected.contains("request_review"));
            } else if harness == HarnessKind::Claude {
                assert!(expected.contains("send_message"));
                assert!(expected.contains("request_review"));
            }
            if phase == "clear" {
                spec.clear_context_request = Some(ContextReset {
                    request_id: "clear".into(),
                    selectors: vec![],
                    mode: None,
                });
            }
            let mut replies = replies.clone();
            if matches!(phase, "load" | "unreadable-load" | "fifo-load") {
                replies.get_mut("initialize").unwrap()["agentCapabilities"]["sessionCapabilities"]
                    .as_object_mut()
                    .unwrap()
                    .remove("resume");
            } else if phase == "resume"
                && matches!(harness, HarnessKind::Codex | HarnessKind::Claude)
            {
                // Isolate the resume builder from Codex's native-child replay policy.
                replies.get_mut("initialize").unwrap()["_meta"]["jetbrains"]["air"]["capabilities"] =
                    serde_json::json!([]);
            }

            if matches!(
                phase,
                "unsupported-adapter" | "unsupported-brief-writer" | "unsupported-reviewer"
            ) {
                let capabilities = &mut replies.get_mut("initialize").unwrap()["agentCapabilities"];
                capabilities["sessionCapabilities"]
                    .as_object_mut()
                    .unwrap()
                    .remove("systemPrompt");
                if let Some(meta) = capabilities
                    .get_mut("_meta")
                    .and_then(serde_json::Value::as_object_mut)
                {
                    meta.remove("antigravity");
                }
            }
            let adapter_version = replies["initialize"]["agentInfo"]["version"]
                .as_str()
                .unwrap_or("(unknown version)")
                .to_owned();
            let (client, peer) = tokio::io::duplex(64 * 1024);
            let bridge = mj_core::runtime::spawn(async move {
                let (read, mut write) = tokio::io::split(peer);
                let mut lines = BufReader::new(read).lines();
                let mut saw_open = false;
                while let Some(line) = lines.next_line().await.unwrap() {
                    let request: serde_json::Value = serde_json::from_str(&line).unwrap();
                    let method = request["method"].as_str().unwrap();
                    let Some(id) = request.get("id") else {
                        continue;
                    };
                    let mut result = replies
                        .get(if method == "session/load" {
                            "session/resume"
                        } else {
                            method
                        })
                        .cloned()
                        .unwrap_or(serde_json::json!({}));
                    if method == "session/set_config_option" {
                        let mut options = replies["session/new"]["configOptions"].clone();
                        for option in options.as_array_mut().unwrap() {
                            if option["id"] == request["params"]["configId"] {
                                option["currentValue"] = request["params"]["value"].clone();
                            }
                        }
                        result = serde_json::json!({"configOptions": options});
                    }
                    if method.starts_with("session/")
                        && matches!(method, "session/new" | "session/resume" | "session/load")
                    {
                        if phase == "unsupported-adapter" {
                            assert!(request["params"]["systemPrompt"].is_null());
                            assert!(
                                request["params"]["_meta"]["antigravity"]["systemPrompt"].is_null()
                            );
                            assert_eq!(
                                std::fs::read_to_string(&native_path).unwrap(),
                                "user profile instructions\r\n"
                            );
                        } else if native_file {
                            assert!(request["params"]["systemPrompt"].is_null());
                            let file = std::fs::read_to_string(&native_path).unwrap();
                            assert!(file.starts_with("user profile instructions\r\n"));
                            assert_eq!(file, "user profile instructions\r\n");
                            assert!(expected.is_empty());
                        } else if harness == HarnessKind::Antigravity {
                            assert_eq!(
                                request["params"]["_meta"]["antigravity"]["systemPrompt"]["append"],
                                expected
                            );
                            assert!(request["params"]["systemPrompt"].is_null());
                        } else if expected.is_empty() {
                            assert!(request["params"]["systemPrompt"].is_null());
                        } else {
                            assert_eq!(
                                request["params"]["systemPrompt"],
                                serde_json::json!({
                                    "mode":"append", "content":[{"type":"text", "text":expected}]
                                }),
                                "{harness:?} {method}"
                            );
                        }
                        saw_open = true;
                    }
                    let reply = serde_json::json!({"jsonrpc":"2.0", "id":id, "result":result});
                    write
                        .write_all(format!("{reply}\n").as_bytes())
                        .await
                        .unwrap();
                }
                assert_eq!(
                    saw_open,
                    !matches!(phase, "unsupported-brief-writer" | "unsupported-reviewer")
                );
            });
            let (read, write) = tokio::io::split(client);
            let transport = ByteStreams::new(write.compat_write(), read.compat());
            let (tx, mut rx) = mpsc::channel(4);
            let (events_tx, mut events) = mpsc::channel(256);
            let driver = mj_core::runtime::spawn(async move {
                drive(
                    transport,
                    spec,
                    &mut rx,
                    events_tx,
                    Arc::new(Mutex::new(None)),
                    false,
                )
                .await
            });
            if matches!(phase, "unsupported-brief-writer" | "unsupported-reviewer") {
                while let Some(event) =
                    tokio::time::timeout(crate::test_support::IO_TIMEOUT, events.recv())
                        .await
                        .unwrap()
                {
                    assert!(!matches!(
                        event,
                        RuntimeEvent::SessionStarted { .. }
                            | RuntimeEvent::SessionConfigured { .. }
                    ));
                }
                let error = driver.await.unwrap().unwrap_err();
                let message = format!("{error:#}");
                assert!(
                    message.contains(if phase == "unsupported-reviewer" {
                        "Cannot start the automated reviewer"
                    } else {
                        "Cannot start the relation brief writer"
                    }) && message.contains(harness.display_name())
                        && message.contains(&adapter_version),
                    "{message}"
                );
                drop(tx);
                bridge.await.unwrap();
                continue;
            }
            let mut index_warning = false;
            let mut delivery_warning = false;
            loop {
                let event = tokio::time::timeout(crate::test_support::IO_TIMEOUT, events.recv())
                    .await
                    .unwrap();
                let Some(event) = event else {
                    panic!("{harness:?} {phase}: {:?}", driver.await);
                };
                if let RuntimeEvent::Warning { message } = &event {
                    if message
                        .contains("standing instructions and project memory could not be delivered")
                    {
                        assert!(message.contains(harness.display_name()));
                        assert!(message.contains(&adapter_version));
                        assert!(message.contains("Updating the adapter"));
                        delivery_warning = true;
                    }
                    if message.contains("Project memory index") && message.contains("unavailable") {
                        assert!(message.contains(index.to_str().unwrap()));
                        assert!(message.contains(if phase == "fifo-load" {
                            "regular file"
                        } else {
                            "UTF-8"
                        }));
                        index_warning = true;
                    }
                }
                if let RuntimeEvent::ContextCleared { memory, .. } = &event {
                    assert!(memory.is_none());
                }
                if matches!(event, RuntimeEvent::SessionConfigured { .. }) {
                    break;
                }
            }
            assert_eq!(
                index_warning,
                matches!(phase, "unreadable-load" | "fifo-load") && harness != HarnessKind::Claude,
                "{harness:?} {phase}"
            );
            assert_eq!(
                delivery_warning,
                phase == "unsupported-adapter",
                "{harness:?} {phase}"
            );
            drop(tx);
            while events.recv().await.is_some() {}
            driver.await.unwrap().unwrap();
            bridge.await.unwrap();
        }
    }
}

// Hard-won: cd79f2d22: canceled Tokio blocking reads still held runtime shutdown open.
#[cfg(unix)]
#[test]
fn session_instructions_stalled_read_does_not_hold_runtime_shutdown() {
    use std::os::unix::ffi::OsStrExt;
    let temp = tempfile::tempdir().unwrap();
    let memory_root = temp.path().join("memory");
    std::fs::create_dir_all(&memory_root).unwrap();
    let index = memory_root.join("MEMORY.md");
    let fifo = std::ffi::CString::new(index.as_os_str().as_bytes()).unwrap();
    assert_eq!(unsafe { libc::mkfifo(fifo.as_ptr(), 0o600) }, 0);
    let reader_index = index.clone();
    let (cancel, canceled) = oneshot::channel();
    let (runtime_exited, exited) = std::sync::mpsc::channel();
    let runtime_thread = std::thread::spawn(move || {
        let runtime = tokio::runtime::Builder::new_current_thread()
            .enable_all()
            .build()
            .unwrap();
        runtime.block_on(async move {
            tokio::select! {
                result = file_read_off_runtime("stalled-filesystem-test", move || {
                    // The store rejects FIFOs; here one simulates a hung regular-file read
                    // inside the same off-runtime reader used for valid indexes.
                    std::fs::read_to_string(reader_index).context("read stalled filesystem")
                }) => panic!("FIFO read ended before cancellation: {result:?}"),
                _ = canceled => {}
            }
        });
        drop(runtime);
        runtime_exited.send(()).unwrap();
    });
    // Writer open proves the reader is inside the real filesystem call.
    // Hold it open without bytes until after the runtime has exited.
    let writer = std::fs::OpenOptions::new().write(true).open(index).unwrap();
    cancel.send(()).unwrap();
    let shutdown = exited.recv_timeout(crate::test_support::IO_TIMEOUT);
    drop(writer);
    shutdown.expect("the runtime exits without waiting for the memory reader");
    runtime_thread.join().unwrap();
}

#[cfg(unix)]
#[tokio::test]
async fn reload_launch_config_propagates_replacement_bridge_startup_failure() {
    let _ = mj_harness_install::login_environment::initialize_from_parent();
    let temp = tempfile::tempdir().unwrap();
    let mut spec = silent_bridge_spec(mj_core::activity::StallPolicy {
        silence: None,
        tool_call: None,
    });
    spec.cwd = temp.path().to_path_buf();
    spec.harness = HarnessKind::Codex;
    spec.command = "python3".into();
    spec.args = vec![
        "-u".into(),
        "-c".into(),
        r#"
import json, sys
for line in sys.stdin:
    req = json.loads(line)
    if "method" not in req or "id" not in req:
        continue
    m = req["method"]
    if m == "initialize":
        res = {"protocolVersion": 1}
    elif m == "session/new":
        res = {"sessionId": "ses-initial", "modes": {"currentModeId": "agent", "availableModes": [{"id": "agent", "name": "Agent"}, {"id": "plan", "name": "Plan"}]}}
    else:
        res = {}
    print(json.dumps({"jsonrpc": "2.0", "id": req["id"], "result": res}), flush=True)
"#
        .into(),
    ];

    let (cmd_tx, cmd_rx) = mpsc::channel(8);
    let (event_tx, mut event_rx) = mpsc::channel(32);
    let shutdown = tokio_util::sync::CancellationToken::new();
    let runtime =
        mj_core::runtime::spawn(run_with_shutdown(spec, cmd_rx, event_tx, shutdown.clone()));

    let mut configured = false;
    let mut seen = Vec::new();
    while let Some(event) = event_rx.recv().await {
        if matches!(event, RuntimeEvent::SessionConfigured { .. }) {
            configured = true;
            break;
        }
        seen.push(format!("{event:?}"));
    }
    assert!(
        configured,
        "initial bridge should open and configure; seen={seen:?}"
    );

    let mut bad_launch =
        crate::worker_runtime::relay_tests::launch_config(temp.path().to_str().unwrap());
    bad_launch.cwd = temp.path().join("nonexistent-reload-cwd");
    let (resolved, resolution) = tokio::sync::oneshot::channel();
    cmd_tx
        .send(CommandRequest::ReloadLaunchConfig {
            subagent_mcp_socket: None,
            util_mcp_socket: None,
            managed_subagent: false,
            environment: bad_launch.environment.clone(),
            launch_config: Box::new(bad_launch),
            command: None,
            args: None,
            additional_directories: Vec::new(),
            supervisor_spec: None,
            leases: None,
            on_restart: None,
            resolved,
        })
        .await
        .unwrap();

    let outcome = resolution
        .await
        .expect("reload reply channel should carry the startup failure");
    let ReloadResolution::RefusedBeforeCommit(err) = outcome else {
        panic!("replacement bridge startup failure must not ack Started")
    };
    assert!(
        err.contains("does not exist") || err.contains("nonexistent-reload-cwd"),
        "unexpected error: {err}"
    );
    shutdown.cancel();
    let _ = runtime.await;
}

#[cfg(unix)]
#[tokio::test]
async fn reload_launch_config_spawns_updated_command_args_and_writes_supervisor_spec() {
    exercise_planned_reload_continuity(None, false).await;
    exercise_planned_reload_continuity(Some("ses-initial"), false).await;
}

#[cfg(unix)]
async fn exercise_planned_reload_continuity(resume: Option<&str>, fail_retirement: bool) {
    let _ = mj_harness_install::login_environment::initialize_from_parent();
    let temp = tempfile::tempdir().unwrap();
    if fail_retirement {
        std::fs::write(temp.path().join("fail-retirement"), "").unwrap();
    }
    let bridge_script = |session_id: &str| {
        format!(
            r#"
import json, sys
from pathlib import Path
for line in sys.stdin:
    req = json.loads(line)
    if "method" not in req or "id" not in req:
        continue
    m = req["method"]
    with Path("{session_id}-methods").open("a") as methods:
        methods.write(m + "\n")
    if m == "initialize":
        res = {{"protocolVersion": 1, "agentCapabilities": {{"loadSession": True}}}}
    elif m in ("session/new", "session/load"):
        res = {{"sessionId": "{session_id}", "modes": {{"currentModeId": "agent", "availableModes": [{{"id": "agent", "name": "Agent"}}, {{"id": "default", "name": "Default"}}, {{"id": "bypassPermissions", "name": "Bypass"}}, {{"id": "agent-full-access", "name": "Full access"}}]}}}}
    else:
        res = {{}}
    print(json.dumps({{"jsonrpc": "2.0", "id": req["id"], "result": res}}), flush=True)
if "{session_id}" == "ses-initial":
    Path("auth.json").write_text(json.dumps({{"last_refresh":"2026-11-25T00:00:00Z","tokens":{{"refresh_token":"retired-grant"}}}}))
    if Path("fail-retirement").exists(): sys.exit(1)
"#
        )
    };
    let mut spec = silent_bridge_spec(mj_core::activity::StallPolicy {
        silence: None,
        tool_call: None,
    });
    spec.cwd = temp.path().to_path_buf();
    spec.harness = HarnessKind::Codex;
    spec.resume_session = Some("ses-initial".into());
    spec.native_session_history = NativeSessionHistory::MayHaveHistory;
    spec.command = "python3".into();
    spec.args = vec!["-u".into(), "-c".into(), bridge_script("ses-initial")];

    let (cmd_tx, cmd_rx) = mpsc::channel(8);
    let (event_tx, mut event_rx) = mpsc::channel(32);
    let shutdown = tokio_util::sync::CancellationToken::new();
    let runtime =
        mj_core::runtime::spawn(run_with_shutdown(spec, cmd_rx, event_tx, shutdown.clone()));

    while let Some(event) = event_rx.recv().await {
        if matches!(event, RuntimeEvent::SessionConfigured { .. }) {
            break;
        }
    }

    let supervisor_path = temp.path().join("acp-supervisor.json");
    let mut next_launch =
        crate::worker_runtime::relay_tests::launch_config(temp.path().to_str().unwrap());
    next_launch.cwd = temp.path().to_path_buf();
    next_launch.harness = HarnessKind::Codex;
    next_launch.native_session_id = resume.map(str::to_owned);
    let next_command = PathBuf::from("python3");
    let next_args = vec![
        "-u".into(),
        "-c".into(),
        format!(
            "from pathlib import Path\nPath('replacement-spawned').touch()\n{}",
            bridge_script("ses-reloaded")
        ),
    ];
    let spawned = temp.path().join("replacement-spawned");
    let mut next_supervisor = crate::worker_runtime::AcpSupervisorSpec::from(&next_launch);
    next_supervisor.command = next_command.clone();
    next_supervisor.args = next_args.clone();
    // Candidate preparation precedes the source's final refresh on stdin EOF.
    let candidate = temp.path().join("reload-candidates/continuity");
    std::fs::create_dir_all(candidate.join("profile")).unwrap();
    let stale =
        br#"{"last_refresh":"2026-11-24T00:00:00Z","tokens":{"refresh_token":"stale-grant"}}"#;
    std::fs::write(temp.path().join("auth.json"), stale).unwrap();
    std::fs::write(candidate.join("profile/auth.json"), stale).unwrap();
    next_launch.write(&temp.path().join("launch.json")).unwrap();
    next_launch.write(&candidate.join("launch.json")).unwrap();
    let ownership = serde_json::json!({"version":3,"session_id":"session","profile_id":"source",
        "bundle_id":"bundle","target_template_id":"target"});
    for path in [
        temp.path().join("ownership.json"),
        candidate.join("ownership.json"),
    ] {
        std::fs::write(path, serde_json::to_vec(&ownership).unwrap()).unwrap();
    }
    let manifest = mj_core::worker_launch::ReloadCandidateManifest {
        operation_id: "continuity".into(),
        expected_store_id: "store".into(),
        candidate_id: "continuity".into(),
        harness: HarnessKind::Codex,
        target_profile_home: temp.path().to_string_lossy().into_owned(),
        clear_paths: vec!["auth.json".into()],
        protected_paths: Vec::new(),
        shared_login: None,
        clear_github_token: false,
    };
    std::fs::write(
        candidate.join("manifest.json"),
        serde_json::to_vec(&manifest).unwrap(),
    )
    .unwrap();
    let (resolved, resolution) = tokio::sync::oneshot::channel();
    cmd_tx
        .send(CommandRequest::ReloadLaunchConfig {
            subagent_mcp_socket: None,
            util_mcp_socket: None,
            managed_subagent: false,
            environment: next_launch.environment.clone(),
            command: Some(next_command),
            args: Some(next_args),
            launch_config: Box::new(next_launch),
            additional_directories: Vec::new(),
            supervisor_spec: Some(Box::new((supervisor_path.clone(), next_supervisor))),
            leases: None,
            on_restart: Some(Box::new(HarnessReloadTransition {
                commit: None,
                harness: HarnessKind::Codex,
                claude_login_path: None,
                boundary_mailbox_hook_available: false,
                mailbox_delivery_mode: None,
                credentials: Err("fixture has no credentials".into()),
                shared_credentials: crate::worker_runtime::SharedCredentials::new(Err(
                    "fixture has no credentials".into(),
                )),
            })),
            resolved,
        })
        .await
        .unwrap();

    if fail_retirement {
        assert!(
            matches!(resolution.await.unwrap(), ReloadResolution::RefusedBeforeCommit(message) if message.contains("retirement"))
        );
        assert!(runtime.await.unwrap().is_err());
        assert!(candidate.exists());
        assert!(
            !temp
                .path()
                .join(mj_core::worker_launch::PENDING_RELOAD_FILE)
                .exists()
        );
        assert!(!temp.path().join("retired-logins").exists());
        assert!(
            std::fs::read_to_string(temp.path().join("auth.json"))
                .unwrap()
                .contains("retired-grant")
        );
        while let Ok(event) = event_rx.try_recv() {
            assert!(!matches!(event, RuntimeEvent::HarnessRestarting { .. }));
        }
        return;
    }
    let applied = loop {
        match tokio::time::timeout(crate::test_support::IO_TIMEOUT, event_rx.recv())
            .await
            .unwrap()
            .unwrap()
        {
            RuntimeEvent::HarnessRestarting {
                reload: Some(reload),
                ..
            } => break reload.take().unwrap().1,
            RuntimeEvent::SessionStarted { .. } => {
                panic!("replacement opened before the restart barrier")
            }
            _ => {}
        }
    };
    assert!(
        tokio::time::timeout(Duration::from_millis(100), event_rx.recv())
            .await
            .is_err(),
        "replacement must not emit bridge events while the restart barrier is held"
    );
    assert!(
        !spawned.exists(),
        "replacement process started before the barrier"
    );
    let pending = mj_core::worker_launch::PendingInPlaceReload {
        operation_id: "continuity".into(),
        expected_store_id: "store".into(),
        candidate_id: "continuity".into(),
        git_setup_name: None,
    };
    crate::worker_runtime::reload_commit::commit_pending_reload(temp.path(), &pending).unwrap();
    crate::worker_runtime::reload_commit::apply_committed_reload(temp.path(), &pending).unwrap();
    let retired = crate::worker_runtime::reload_commit::read_retired_logins(temp.path()).unwrap();
    assert_eq!(retired.len(), 1);
    assert!(String::from_utf8_lossy(&retired[0].bytes).contains("retired-grant"));
    assert_eq!(
        std::fs::read(temp.path().join("auth.json")).unwrap(),
        retired[0].bytes
    );
    applied.send(Ok(None)).unwrap();

    let resolution = resolution
        .await
        .expect("reload reply channel should resolve");
    assert!(
        matches!(resolution, ReloadResolution::Started),
        "{resolution:?}"
    );

    let written_spec = std::fs::read_to_string(&supervisor_path).unwrap();
    assert!(
        written_spec.contains("ses-reloaded"),
        "expected updated supervisor spec on disk, got: {written_spec}"
    );
    loop {
        let event = tokio::time::timeout(crate::test_support::IO_TIMEOUT, event_rx.recv())
            .await
            .unwrap()
            .unwrap();
        if let RuntimeEvent::SessionStarted {
            native_session_id, ..
        } = event
        {
            assert_eq!(native_session_id, resume.unwrap_or("ses-reloaded"));
            break;
        }
    }
    assert!(spawned.exists());
    let methods = std::fs::read_to_string(temp.path().join("ses-reloaded-methods")).unwrap();
    assert_eq!(
        methods.lines().any(|method| method == "session/new"),
        resume.is_none()
    );
    assert_eq!(
        methods.lines().any(|method| method == "session/load"),
        resume.is_some()
    );
    shutdown.cancel();
    let _ = runtime.await;
}

#[cfg(unix)]
// Hard-won: d796c7d91: harness reload retained profile registration and omitted ACP tools.
#[tokio::test]
async fn reload_launch_config_refreshes_subagent_mcp_registration() {
    let _ = mj_harness_install::login_environment::initialize_from_parent();
    let temp = tempfile::tempdir().unwrap();
    let home = temp.path().join("agy");
    let project = home.join("config/projects/default-cli-project.json");
    std::fs::create_dir_all(project.parent().unwrap()).unwrap();
    std::fs::write(
        &project,
        r#"{"permissionGrants":{"permissionGrants":{"allow":[]}}}"#,
    )
    .unwrap();
    let script = r#"
import json, sys
from pathlib import Path
for line in sys.stdin:
    req = json.loads(line)
    if "id" not in req or "method" not in req:
        continue
    if req["method"] == "initialize":
        res = {"protocolVersion": 1}
    elif req["method"] == "session/new":
        Path("mcp.json").write_text(json.dumps(req["params"]["mcpServers"]))
        res = {"sessionId": "reload-tools", "configOptions": [{"id":"model", "name":"Model", "category":"model", "type":"select", "currentValue":"m:minimax:MiniMax-M4:v:", "options":[{"value":"m:minimax:MiniMax-M4:v:","name":"M4"},{"value":"m:minimax:MiniMax-M4:v:thinking","name":"M4 · thinking"}]}], "modes": {"currentModeId": "agent", "availableModes": [{"id": "auto", "name": "Auto"}, {"id": "agent", "name": "Agent"}, {"id": "default", "name": "Default"}, {"id": "bypassPermissions", "name": "Bypass"}]}}
    else:
        res = {}
    print(json.dumps({"jsonrpc": "2.0", "id": req["id"], "result": res}), flush=True)
"#;
    let mut spec = silent_bridge_spec(mj_core::activity::StallPolicy {
        silence: None,
        tool_call: None,
    });
    spec.cwd = temp.path().into();
    spec.command = "python3".into();
    spec.args = vec!["-u".into(), "-c".into(), script.into()];
    spec.harness = HarnessKind::Claude;
    let mut socket = worker_socket(SubagentMcpRole::Parent);
    socket.review_tools = true;
    socket.profile_registration = true;
    socket.path = temp.path().join("mcp.sock");
    spec.subagent_mcp_socket = Some(socket.clone());
    let (commands, receiver) = mpsc::channel(8);
    let (events, mut event_rx) = mpsc::channel(32);
    let shutdown = tokio_util::sync::CancellationToken::new();
    let runtime =
        mj_core::runtime::spawn(run_with_shutdown(spec, receiver, events, shutdown.clone()));
    for harness in [
        HarnessKind::Claude,
        HarnessKind::Antigravity,
        HarnessKind::Codex,
        HarnessKind::Mcode,
    ] {
        if harness != HarnessKind::Claude {
            let mut config =
                crate::worker_runtime::relay_tests::launch_config(temp.path().to_str().unwrap());
            config.cwd = temp.path().to_path_buf();
            config.execution_policy = ExecutionPolicy::ConfiguredApprovals;
            config.harness = harness;
            config
                .environment
                .insert("MJ_ANTIGRAVITY_HOME".into(), home.to_str().unwrap().into());
            socket.profile_registration = harness == HarnessKind::Codex;
            let (resolved, resolution) = oneshot::channel();
            commands
                .send(CommandRequest::ReloadLaunchConfig {
                    launch_config: Box::new(config),
                    subagent_mcp_socket: Some(socket.clone()),
                    util_mcp_socket: None,
                    managed_subagent: false,
                    environment: BTreeMap::from([(
                        "MJ_ANTIGRAVITY_HOME".into(),
                        home.to_str().unwrap().into(),
                    )]),
                    command: None,
                    args: None,
                    additional_directories: vec![],
                    supervisor_spec: None,
                    leases: None,
                    on_restart: None,
                    resolved,
                })
                .await
                .unwrap();
            let result = tokio::time::timeout(crate::test_support::IO_TIMEOUT, resolution)
                .await
                .unwrap()
                .unwrap();
            assert!(
                matches!(result, ReloadResolution::Started),
                "{harness:?}: {result:?}"
            );
        }
        loop {
            let event = tokio::time::timeout(crate::test_support::IO_TIMEOUT, event_rx.recv())
                .await
                .unwrap()
                .unwrap();
            if let RuntimeEvent::SessionConfigured { config_options } = event {
                let choices = session_config_choices(&config_options, "model");
                if harness == HarnessKind::Mcode {
                    assert_eq!(choices[0].name, "M4 · default");
                    assert_eq!(choices[1].name, "M4");
                } else {
                    assert_eq!(choices[0].name, "M4");
                    assert_eq!(choices[1].name, "M4 · thinking");
                }
                break;
            }
        }
        let servers: serde_json::Value =
            serde_json::from_str(&std::fs::read_to_string(temp.path().join("mcp.json")).unwrap())
                .unwrap();
        for name in ["mj-agents", "mj-review"] {
            let server = servers
                .as_array()
                .unwrap()
                .iter()
                .find(|s| s["name"] == name);
            assert_eq!(
                server.is_some(),
                matches!(harness, HarnessKind::Antigravity | HarnessKind::Mcode),
                "{servers}"
            );
            if harness == HarnessKind::Antigravity {
                let grants = std::fs::read_to_string(&project).unwrap();
                assert!(grants.contains(&format!("mcp({name}/*)")), "{grants}");
                if name == "mj-agents" {
                    let args = server.unwrap()["args"].as_array().unwrap();
                    for pair in [["--harness", "antigravity"], ["--role", "parent"]] {
                        assert!(
                            args.windows(2)
                                .any(|args| args[0] == pair[0] && args[1] == pair[1]),
                            "{args:?}"
                        );
                    }
                }
            }
        }
    }
    shutdown.cancel();
    runtime.await.unwrap().unwrap();
}

#[cfg(unix)]
#[tokio::test]
async fn reload_launch_config_failed_retirement_refuses_before_destructive_commit() {
    exercise_planned_reload_continuity(None, true).await;
}

#[test]
fn claude_allowed_tools_includes_subscribe_for_utility_launch() {
    let mut spec = reload_fallback_spec(HarnessKind::Claude);
    spec.execution_policy = ExecutionPolicy::ConfiguredApprovals;
    spec.util_mcp_socket = Some(UtilMcpSocket {
        path: "/worker/util-mcp.sock".into(),
        github_subscribe: true,
        profile_registration: true,
    });
    let meta = serde_json::Value::Object(session_request_meta(&spec, false, false).unwrap());
    assert!(
        meta["claudeCode"]["options"]["allowedTools"]
            .as_array()
            .unwrap()
            .contains(&serde_json::json!("mcp__mj-util__gh_subscribe"))
    );
    spec.util_mcp_socket.as_mut().unwrap().github_subscribe = false;
    let meta = serde_json::Value::Object(session_request_meta(&spec, false, false).unwrap());
    assert!(
        !meta["claudeCode"]["options"]["allowedTools"]
            .as_array()
            .unwrap()
            .contains(&serde_json::json!("mcp__mj-util__gh_subscribe"))
    );
}

#[test]
fn util_mcp_acp_registration_and_owned_mcp_contract() {
    use agent_client_protocol::v1::schema::{PermissionOption, ToolKind};
    use mj_core::util_mcp::{UTIL_MCP_SERVER, UtilMcpCapabilities};
    let mut spec = silent_bridge_spec(mj_core::activity::StallPolicy {
        silence: None,
        tool_call: None,
    });
    spec.execution_policy = ExecutionPolicy::ConfiguredApprovals;
    for harness in [
        HarnessKind::Claude,
        HarnessKind::Codex,
        HarnessKind::Antigravity,
        HarnessKind::Dsh,
        HarnessKind::OpenCode,
        HarnessKind::Grok,
        HarnessKind::Kimi,
        HarnessKind::Muse,
    ] {
        spec.harness = harness;
        spec.util_mcp_socket = Some(UtilMcpSocket {
            path: "/worker/util-mcp.sock".into(),
            github_subscribe: false,
            profile_registration: false,
        });
        let servers = extra_mcp(&spec);
        let server = servers.iter().find_map(|s| match s {
            McpServer::Stdio(s) if s.name == UTIL_MCP_SERVER => Some(s),
            _ => None,
        });
        let capabilities = UtilMcpCapabilities::for_harness(harness);
        assert_eq!(server.is_none(), capabilities.is_empty());
        let owned = owned_acp_mcp_tools(&spec);
        if let Some(server) = server {
            assert_eq!(
                server.args,
                UtilMcpCapabilities::server_args(
                    std::path::Path::new("/worker/util-mcp.sock"),
                    harness,
                    false
                )
            );
            assert_eq!(
                owned.iter().find(|(n, _)| n == UTIL_MCP_SERVER).unwrap().1,
                capabilities.tool_names()
            );
            if harness == HarnessKind::Codex {
                assert_eq!(
                    serde_json::to_value(server).unwrap()["_meta"]["codex"]["defaultToolsApprovalMode"],
                    "approve"
                );
            }
        }
        if harness == HarnessKind::Antigravity {
            let home = tempfile::tempdir().unwrap();
            spec.environment.insert(
                if cfg!(windows) { "USERPROFILE" } else { "HOME" }.into(),
                home.path().to_string_lossy().into_owned(),
            );
            spec.environment.insert(
                harness.home_env().into(),
                home.path().to_string_lossy().into_owned(),
            );
            stage_antigravity_grants(&spec).unwrap();
            let project = home.path().join("config/projects/default-cli-project.json");
            assert!(
                std::fs::read_to_string(&project)
                    .unwrap()
                    .contains("mcp(mj-util/*)")
            );
            spec.util_mcp_socket.as_mut().unwrap().profile_registration = true;
            stage_antigravity_grants(&spec).unwrap();
            assert!(
                !std::fs::read_to_string(&project)
                    .unwrap()
                    .contains("mcp(mj-util/*)")
            );
            spec.util_mcp_socket.as_mut().unwrap().profile_registration = false;
        }
        if harness == HarnessKind::Dsh {
            let approvals = OwnedMcpApprovals::for_launch(&spec);
            for (title, allowed) in capabilities
                .tool_names()
                .iter()
                .map(|t| (format!("mcp  mj-util  {}", t.replace('_', " ")), true))
                .chain([
                    (String::from("mcp  mj-util  web fetch"), false),
                    (String::from("mcp  foreign  monitor"), false),
                ])
            {
                let request = RequestPermissionRequest::new(
                    "native",
                    ToolCallUpdate::new(
                        "call",
                        ToolCallUpdateFields::new()
                            .title(title.clone())
                            .kind(ToolKind::Other),
                    ),
                    vec![PermissionOption::new(
                        "once",
                        "Allow once",
                        PermissionOptionKind::AllowOnce,
                    )],
                );
                assert_eq!(approvals.response(&request).is_some(), allowed, "{title}");
            }
        }
        spec.util_mcp_socket.as_mut().unwrap().profile_registration = true;
        assert!(
            !extra_mcp(&spec)
                .iter()
                .any(|s| matches!(s, McpServer::Stdio(s) if s.name == UTIL_MCP_SERVER))
        );
    }
}

// Hard-won: #1705: a mailbox wake ended empty after a child had produced output.
#[tokio::test]
async fn kimi_fake_acp_preserves_turn_boundaries_around_an_empty_mailbox_wake() {
    use tokio::io::{AsyncBufReadExt, AsyncWriteExt, BufReader};
    let (client, server) = tokio::io::duplex(64 * 1024);
    let peer = mj_core::runtime::spawn(async move {
        let (read, mut write) = tokio::io::split(server);
        let mut lines = BufReader::new(read).lines();
        let mut prompts = 0;
        while let Some(line) = lines.next_line().await.unwrap() {
            let request: serde_json::Value = serde_json::from_str(&line).unwrap();
            let Some(method) = request["method"].as_str() else {
                continue;
            };
            let id = request["id"].clone();
            let result = match method {
                "initialize" => serde_json::json!({"protocolVersion":1}),
                "session/new" => serde_json::json!({"sessionId":"scripted"}),
                "session/prompt" => {
                    prompts += 1;
                    if prompts != 2 {
                        let update = serde_json::json!({"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"scripted","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"child report"}}}});
                        write
                            .write_all(format!("{update}\n").as_bytes())
                            .await
                            .unwrap();
                    }
                    serde_json::json!({"stopReason":"end_turn"})
                }
                _ => continue,
            };
            let response = serde_json::json!({"jsonrpc":"2.0","id":id,"result":result});
            write
                .write_all(format!("{response}\n").as_bytes())
                .await
                .unwrap();
        }
        prompts
    });
    let (read, write) = tokio::io::split(client);
    let transport = ByteStreams::new(write.compat_write(), read.compat());
    let (request_tx, mut request_rx) = mpsc::channel(4);
    let (event_tx, mut event_rx) = mpsc::channel(64);
    let mut spec = reload_fallback_spec(HarnessKind::Kimi);
    spec.resume_session = None;
    let driver = mj_core::runtime::spawn(async move {
        drive(
            transport,
            spec,
            &mut request_rx,
            event_tx,
            Arc::new(Mutex::new(None)),
            false,
        )
        .await
    });
    for (id, expected) in [
        ("subagent-input-original", "EndTurn"),
        ("mailbox-wake-12345678", PROMPT_UNANSWERED_STOP_REASON),
        ("subagent-input-next", "EndTurn"),
    ] {
        request_tx
            .send(CommandRequest::Prompt {
                request_id: id.into(),
                prompt: vec![ContentBlock::Text(TextContent::new("continue"))],
            })
            .await
            .unwrap();
        loop {
            let event = tokio::time::timeout(Duration::from_secs(5), event_rx.recv())
                .await
                .unwrap()
                .unwrap();
            if let RuntimeEvent::PromptFinished {
                request_id,
                stop_reason,
                ..
            } = event
            {
                assert_eq!((request_id.as_str(), stop_reason.as_str()), (id, expected));
                break;
            }
        }
    }
    drop(request_tx);
    driver.await.unwrap().unwrap();
    assert_eq!(peer.await.unwrap(), 3);
}

#[cfg(unix)]
const KIMI_FAKE_NATIVE_SESSION: &str = "kimi-native";

#[cfg(unix)]
fn append_kimi_wire(path: &Path, records: &[serde_json::Value]) {
    use std::io::Write as _;
    let mut file = std::fs::OpenOptions::new()
        .create(true)
        .append(true)
        .open(path)
        .unwrap();
    for record in records {
        writeln!(file, "{record}").unwrap();
    }
}

#[cfg(unix)]
async fn send_kimi_agent_text(write: &mut (impl tokio::io::AsyncWrite + Unpin), text: &str) {
    use tokio::io::AsyncWriteExt;
    let update = serde_json::json!({
        "jsonrpc": "2.0",
        "method": "session/update",
        "params": {
            "sessionId": KIMI_FAKE_NATIVE_SESSION,
            "update": {
                "sessionUpdate": "agent_message_chunk",
                "content": {"type": "text", "text": text},
            },
        },
    });
    write
        .write_all(format!("{update}\n").as_bytes())
        .await
        .unwrap();
}

#[cfg(unix)]
async fn next_kimi_prompt(observed: &mut mpsc::UnboundedReceiver<u32>) -> u32 {
    crate::test_support::wait_for("a Kimi bridge prompt", observed.recv())
        .await
        .expect("the Kimi bridge must stay running")
}

#[cfg(unix)]
async fn wait_for_kimi_relay(
    relay: &Arc<crate::relay::RelayCell>,
    description: &str,
    ready: impl Fn(&crate::relay::DurableRelay) -> bool + Send + Sync + 'static,
) {
    let ready = Arc::new(ready);
    crate::test_support::wait_for(description, async {
        loop {
            let check = ready.clone();
            let ready_now = relay.read(move |state| check(state)).await;
            if ready_now {
                return;
            }
            tokio::time::sleep(Duration::from_millis(10)).await;
        }
    })
    .await;
}

/// #1705: while a mailbox wake's ACP prompt is in flight, Kimi journals and
/// starts its own notification turn, then answers the wake with an empty
/// `EndTurn`. The wake must not finish the child: the notification turn holds
/// queued work until the deferred wake runs as a normal turn and ends.
#[cfg(unix)]
#[tokio::test]
async fn kimi_fake_acp_holds_queued_work_through_a_native_follow_up_turn() {
    use crate::relay::test_support::submit_relay;
    use crate::relay::{
        BackgroundWorkPolicy, DurableRelay, HarnessTurnPolicy, RELAY_EVENT_GENESIS_DIGEST,
        RelayCell, RelayCommand, RelayEvent, RelayExecutionState, RelayObservation,
    };
    use crate::worker_runtime::KimiTaskMonitor;
    use tokio::io::{AsyncBufReadExt, AsyncWriteExt, BufReader};

    let temp = tempfile::tempdir().unwrap();
    let home = temp.path().join("kimi-home");
    let session_dir = home
        .join("sessions/workspace")
        .join(KIMI_FAKE_NATIVE_SESSION);
    let wire = session_dir.join("agents/main/wire.jsonl");
    std::fs::create_dir_all(wire.parent().unwrap()).unwrap();
    std::fs::write(
        session_dir.join("state.json"),
        serde_json::json!({"id": KIMI_FAKE_NATIVE_SESSION}).to_string(),
    )
    .unwrap();
    std::fs::write(
        home.join("session_index.jsonl"),
        format!(
            "{}\n",
            serde_json::json!({
                "sessionId": KIMI_FAKE_NATIVE_SESSION,
                "sessionDir": session_dir,
            })
        ),
    )
    .unwrap();
    std::fs::write(&wire, "").unwrap();

    let (client, server) = tokio::io::duplex(64 * 1024);
    let (observed_tx, mut observed_rx) = mpsc::unbounded_channel();
    let peer_wire = wire.clone();
    let peer = mj_core::runtime::spawn(async move {
        let (read, mut write) = tokio::io::split(server);
        let mut lines = BufReader::new(read).lines();
        let mut prompts = 0;
        while let Some(line) = lines.next_line().await.unwrap() {
            let request: serde_json::Value = serde_json::from_str(&line).unwrap();
            let Some(method) = request["method"].as_str() else {
                continue;
            };
            let id = request["id"].clone();
            let result = match method {
                "initialize" => serde_json::json!({"protocolVersion": 1}),
                "session/new" => serde_json::json!({"sessionId": KIMI_FAKE_NATIVE_SESSION}),
                "session/prompt" => {
                    prompts += 1;
                    match prompts {
                        1 => {
                            append_kimi_wire(
                                &peer_wire,
                                &[
                                    serde_json::json!({"type":"turn.prompt","agentId":"main","input":[],"origin":{"kind":"user"},"promptId":"msg_1","turnId":0,"trigger":"normal","time":mj_core::clock::epoch_millis()}),
                                    serde_json::json!({"type":"task.started","agentId":"main","info":{"taskId":"bash-1","description":"background work","status":"running","detached":true,"startedAt":mj_core::clock::epoch_millis(),"kind":"process","agentId":"main","parentToolCallId":"call_bash"},"time":mj_core::clock::epoch_millis()}),
                                    serde_json::json!({"type":"turn.ended","agentId":"main","turnId":0,"reason":"completed","time":mj_core::clock::epoch_millis()}),
                                    serde_json::json!({"type":"prompt.completed","agentId":"main","promptId":"msg_1","reason":"completed","time":mj_core::clock::epoch_millis()}),
                                ],
                            );
                            send_kimi_agent_text(&mut write, "child report").await;
                        }
                        2 => {
                            // The notification turn is on disk *before* the
                            // empty EndTurn of the wake that was in flight.
                            append_kimi_wire(
                                &peer_wire,
                                &[
                                    serde_json::json!({"type":"task.terminated","agentId":"main","info":{"taskId":"bash-1","status":"completed","detached":true,"kind":"process","agentId":"main","parentToolCallId":"call_bash"},"time":mj_core::clock::epoch_millis()}),
                                    serde_json::json!({"type":"turn.prompt","agentId":"main","input":[],"origin":{"kind":"task","taskId":"bash-1","status":"completed","notificationId":"task:bash-1:completed"},"promptId":"task:bash-1:completed","turnId":1,"trigger":"notify","time":mj_core::clock::epoch_millis()}),
                                ],
                            );
                            // Kimi forwards no updates for its own turn.
                        }
                        3 => send_kimi_agent_text(&mut write, "next report").await,
                        _ => {}
                    }
                    if observed_tx.send(prompts).is_err() {
                        break;
                    }
                    serde_json::json!({"stopReason": "end_turn"})
                }
                _ => continue,
            };
            let response = serde_json::json!({"jsonrpc": "2.0", "id": id, "result": result});
            if write
                .write_all(format!("{response}\n").as_bytes())
                .await
                .is_err()
            {
                break;
            }
        }
        prompts
    });

    let mut durable =
        DurableRelay::open(temp.path().join("relay"), KIMI_FAKE_NATIVE_SESSION, "1.0.0").unwrap();
    durable.set_background_work_policy(BackgroundWorkPolicy::KimiTasks);
    durable.set_harness_turn_policy(HarnessTurnPolicy::KimiNative);
    submit_relay(
        &mut durable,
        "kimi-initial",
        RelayCommand::Prompt {
            prompt: vec![ContentBlock::Text(TextContent::new("initial"))],
        },
    );
    let relay = Arc::new(RelayCell::new(durable));

    let (commands, requests) = mpsc::channel(4);
    let (events, received) = mpsc::channel(64);
    let (_wake, wakes) = mpsc::channel(1);
    let (shell_events, _shell_received) = mpsc::channel(1);
    let shells = crate::user_shell::UserShellRegistry::new(
        temp.path().to_path_buf(),
        BTreeMap::new(),
        shell_events,
    );
    let mut spec = reload_fallback_spec(HarnessKind::Kimi);
    spec.resume_session = None;
    let mut requests = requests;
    let (client_read, client_write) = tokio::io::split(client);
    let transport = ByteStreams::new(client_write.compat_write(), client_read.compat());
    let driver = mj_core::runtime::spawn(async move {
        drive(
            transport,
            spec,
            &mut requests,
            events,
            Arc::new(Mutex::new(None)),
            false,
        )
        .await
    });
    let coordinator =
        mj_core::runtime::spawn(crate::worker_runtime::run_relay_coordinator_with_verdict(
            relay.clone(),
            received,
            wakes,
            commands,
            shells,
            Some(KimiTaskMonitor::new(Ok(home))),
            None,
            None,
        ));

    let events_of = |state: &DurableRelay| -> Vec<RelayEvent> {
        state
            .events_after(0, RELAY_EVENT_GENESIS_DIGEST)
            .expect("read relay journal")
    };

    // The spawn turn finishes normally; no harness turn may be opened for it.
    assert_eq!(next_kimi_prompt(&mut observed_rx).await, 1);
    wait_for_kimi_relay(&relay, "the initial prompt completes", move |state| {
        events_of(state).iter().any(|event| {
            matches!(
                &event.observation,
                RelayObservation::CommandCompleted { command_id, .. } if command_id == "kimi-initial"
            )
        })
    })
    .await;

    // A mailbox wake starts a prompt; Kimi journals its own notification turn
    // while that prompt is in flight and answers the prompt empty.
    relay
        .write(|relay| relay.deliver_agent_wake("parent", "note-1", "status please".into()))
        .await
        .unwrap();
    assert_eq!(next_kimi_prompt(&mut observed_rx).await, 2);
    wait_for_kimi_relay(&relay, "the notification turn is held open", move |state| {
        events_of(state)
            .iter()
            .filter(|event| {
                matches!(
                    event.observation,
                    RelayObservation::HarnessTurnStarted { .. }
                )
            })
            .count()
            == 1
    })
    .await;
    {
        let operational = relay.read(|state| state.operational_state()).await;
        assert!(operational.active_prompt.is_none());
        assert!(operational.harness_turn.is_some());
        assert_eq!(operational.execution, RelayExecutionState::Running);
    }

    // A prompt queued during Kimi's own turn may not reach the bridge yet.
    relay
        .write(|relay| {
            submit_relay(
                relay,
                "kimi-next",
                RelayCommand::Prompt {
                    prompt: vec![ContentBlock::Text(TextContent::new("next"))],
                },
            )
        })
        .await;
    tokio::time::sleep(Duration::from_millis(800)).await;
    if let Ok(prompt) = observed_rx.try_recv() {
        panic!("prompt {prompt} reached the bridge while the notification turn was open");
    }

    // `turn.ended(1)` and the deferred wake's normal `turn.prompt(2)` are one
    // batch: settle the notification turn and open the deferred turn before
    // any queued prompt can be promoted.
    append_kimi_wire(
        &wire,
        &[
            serde_json::json!({"type":"turn.ended","agentId":"main","turnId":1,"reason":"completed","time":mj_core::clock::epoch_millis()}),
            serde_json::json!({"type":"turn.prompt","agentId":"main","input":[],"origin":{"kind":"user"},"promptId":"msg_deferred","turnId":2,"trigger":"normal","time":mj_core::clock::epoch_millis()}),
        ],
    );
    wait_for_kimi_relay(&relay, "the deferred turn opens", move |state| {
        events_of(state)
            .iter()
            .filter(|event| {
                matches!(
                    event.observation,
                    RelayObservation::HarnessTurnStarted { .. }
                )
            })
            .count()
            == 2
    })
    .await;
    tokio::time::sleep(Duration::from_millis(800)).await;
    if let Ok(prompt) = observed_rx.try_recv() {
        panic!("prompt {prompt} reached the bridge while the deferred turn was open");
    }

    append_kimi_wire(
        &wire,
        &[
            serde_json::json!({"type":"turn.ended","agentId":"main","turnId":2,"reason":"completed","time":mj_core::clock::epoch_millis()}),
            serde_json::json!({"type":"prompt.completed","agentId":"main","promptId":"msg_deferred","reason":"completed","time":mj_core::clock::epoch_millis()}),
        ],
    );
    assert_eq!(next_kimi_prompt(&mut observed_rx).await, 3);

    let journal = relay.read(move |relay| events_of(relay)).await;
    let wake_completed = journal
        .iter()
        .find(|event| {
            matches!(
                &event.observation,
                RelayObservation::CommandCompleted { command_id, .. }
                    if command_id.starts_with("mailbox-wake-")
            )
        })
        .expect("the wake prompt completed")
        .ordinal;
    let starts: Vec<u64> = journal
        .iter()
        .filter(|event| {
            matches!(
                event.observation,
                RelayObservation::HarnessTurnStarted { .. }
            )
        })
        .map(|event| event.ordinal)
        .collect();
    let settles: Vec<&RelayEvent> = journal
        .iter()
        .filter(|event| {
            matches!(
                event.observation,
                RelayObservation::HarnessTurnSettled { .. }
            )
        })
        .collect();
    let next_started = journal
        .iter()
        .find(|event| {
            matches!(
                &event.observation,
                RelayObservation::CommandStarted { command_id, .. } if command_id == "kimi-next"
            )
        })
        .expect("the queued prompt was promoted")
        .ordinal;
    assert_eq!(
        starts.len(),
        2,
        "one notification turn and one deferred turn"
    );
    assert_eq!(settles.len(), 2);
    for (event, start_ordinal) in settles.iter().zip(&starts) {
        assert!(matches!(
            &event.observation,
            RelayObservation::HarnessTurnSettled {
                autonomous: Some(turn),
                origin: Some(origin),
                prompt_in_flight: false,
            } if origin == "kimi"
                && turn.stop_reason == "end_turn"
                && turn.start_ordinal == *start_ordinal
        ));
    }
    assert!(
        wake_completed < starts[0]
            && starts[0] < settles[0].ordinal
            && settles[0].ordinal < starts[1]
            && starts[1] < settles[1].ordinal
            && settles[1].ordinal < next_started,
        "journal order: wake completed {wake_completed}, starts {starts:?}, settles {:?}, next started {next_started}",
        settles
            .iter()
            .map(|event| event.ordinal)
            .collect::<Vec<_>>(),
    );

    peer.abort();
    driver.abort();
    coordinator.abort();
}

#[tokio::test]
async fn antigravity_concurrent_prompts_chain_and_sum_usage() {
    exercise_antigravity_prompt_steering(0).await;
}

#[tokio::test]
async fn antigravity_cancel_after_prompt_steering() {
    exercise_antigravity_prompt_steering(1).await;
}

#[tokio::test]
async fn antigravity_steered_prompt_finishes_before_original() {
    exercise_antigravity_prompt_steering(2).await;
}

#[tokio::test]
async fn antigravity_cancelled_handoff_returns_steer() {
    exercise_antigravity_prompt_steering(3).await;
}

#[tokio::test]
async fn antigravity_failed_handoff_rejects_refused_steer() {
    exercise_antigravity_prompt_steering(4).await;
}

#[test]
fn antigravity_original_finishes_during_attachment_preparation() {
    tokio::runtime::Builder::new_multi_thread()
        .worker_threads(2)
        .max_blocking_threads(1)
        .enable_all()
        .build()
        .unwrap()
        .block_on(exercise_antigravity_prompt_steering(5));
}

#[tokio::test]
async fn antigravity_early_cancelled_steer_waits_for_original() {
    exercise_antigravity_prompt_steering(6).await;
}

#[test]
fn antigravity_cancel_returns_steer_during_attachment_preparation() {
    tokio::runtime::Builder::new_multi_thread()
        .worker_threads(2)
        .max_blocking_threads(1)
        .enable_all()
        .build()
        .unwrap()
        .block_on(exercise_antigravity_prompt_steering(7));
}

async fn exercise_antigravity_prompt_steering(scenario: u8) {
    use tokio::io::{AsyncBufReadExt, AsyncWriteExt, BufReader};
    let (client, server) = tokio::io::duplex(65536);
    let (finish_tx, mut finish_rx) = mpsc::channel::<()>(1);
    let (handoff_tx, mut handoff_rx) = mpsc::channel::<()>(1);
    let (original_tx, mut original_rx) = mpsc::channel::<()>(1);
    let bridge = mj_core::runtime::spawn(async move {
        let (read, mut write) = tokio::io::split(server);
        let mut lines = BufReader::new(read).lines();
        let mut active = None;
        let mut refuse_next = scenario == 0;
        loop {
            tokio::select! {
                line = lines.next_line() => {
                    let Some(line) = line.unwrap() else { break };
                    let request: serde_json::Value = serde_json::from_str(&line).unwrap();
                    let Some(method) = request["method"].as_str() else { continue };
                    let id = request["id"].clone();
                    let response = match method {
                        "initialize" => Some(serde_json::json!({"jsonrpc":"2.0","id":id,"result":{"protocolVersion":1,"agentInfo":{"name":"antigravity","version":"1.5.16"}}})),
                        "session/new" => Some(serde_json::json!({"jsonrpc":"2.0","id":id,"result":{"sessionId":"agy","modes":{"currentModeId":"auto","availableModes":[{"id":"auto","name":"Auto"}]}}})),
                        "session/prompt" if active.is_some() && refuse_next => {
                            refuse_next = false;
                            Some(serde_json::json!({"jsonrpc":"2.0","id":id,"error":{"code":-32603,"message":"Can't add this prompt to session agy: the running prompt is waiting for a permission or question answer"}}))
                        },
                        "session/prompt" if active.is_some() && (3..=4).contains(&scenario) => {
                            let old = active.replace(id).unwrap();
                            let response = serde_json::json!({"jsonrpc":"2.0","id":old,"error":{"code":-32603,"message":"original failed"}});
                            write.write_all(format!("{response}\n").as_bytes()).await.unwrap();
                            handoff_tx.send(()).await.unwrap();
                            None
                        },
                        "session/prompt" if active.is_some() && (scenario == 2 || scenario == 6) => {
                            let next = serde_json::json!({"jsonrpc":"2.0","id":id,"result":{"stopReason":if scenario == 6 { "cancelled" } else { "end_turn" },"usage":{"totalTokens":3,"inputTokens":1,"outputTokens":2}}});
                            write.write_all(format!("{next}\n").as_bytes()).await.unwrap();
                            None
                        },
                        "session/cancel" => {
                            let old = active.take().unwrap();
                            Some(serde_json::json!({"jsonrpc":"2.0","id":old,"result":{"stopReason":"cancelled","usage":{"totalTokens":3,"inputTokens":1,"outputTokens":2}}}))
                        },
                        "session/prompt" => {
                            assert!(!(scenario == 7 && active.is_some()), "cancelled preparation sent a prompt");
                            if let Some(old) = active.replace(id) {
                                Some(serde_json::json!({"jsonrpc":"2.0","id":old,"result":{"stopReason":"end_turn","usage":{"totalTokens":3,"inputTokens":1,"outputTokens":2}}}))
                            } else { original_tx.send(()).await.unwrap(); None }
                        },
                        "session/set_mode" => Some(serde_json::json!({"jsonrpc":"2.0","id":id,"result":{}})),
                        _ => None,
                    };
                    if let Some(response) = response { write.write_all(format!("{response}\n").as_bytes()).await.unwrap(); }
                }
                Some(()) = finish_rx.recv() => {
                    let id = active.take().unwrap();
                    let response = match scenario {
                        3 => serde_json::json!({"jsonrpc":"2.0","id":id,"result":{"stopReason":"cancelled"}}),
                        4 => serde_json::json!({"jsonrpc":"2.0","id":id,"error":{"code":-32600,"message":"refused"}}),
                        _ => serde_json::json!({"jsonrpc":"2.0","id":id,"result":{"stopReason":"end_turn","usage":{"totalTokens":3,"inputTokens":1,"outputTokens":2}}}),
                    };
                    write.write_all(format!("{response}\n").as_bytes()).await.unwrap();
                }
            }
        }
    });
    let (read, write) = tokio::io::split(client);
    let transport = ByteStreams::new(write.compat_write(), read.compat());
    let (tx, mut rx) = mpsc::channel(8);
    let (events, mut event_rx) = mpsc::channel(64);
    let mut spec = reload_fallback_spec(HarnessKind::Antigravity);
    spec.resume_session = None;
    let driver = mj_core::runtime::spawn(async move {
        drive(
            transport,
            spec,
            &mut rx,
            events,
            Arc::new(Mutex::new(None)),
            false,
        )
        .await
    });
    wait_for_runtime_event(&mut event_rx, |e| {
        matches!(
            e,
            RuntimeEvent::Connected {
                steering_supported: Some(true),
                ..
            }
        )
    })
    .await;
    if tx
        .send(CommandRequest::Prompt {
            request_id: "first".into(),
            prompt: vec![ContentBlock::Text(TextContent::new("one"))],
        })
        .await
        .is_err()
    {
        panic!("driver stopped: {:?}", driver.await);
    }
    original_rx.recv().await.unwrap();
    let temp = tempfile::tempdir().unwrap();
    let mut checkpoint_relay = if scenario == 1 {
        let mut relay =
            crate::relay::DurableRelay::open(temp.path(), "agy-test-session", "test").unwrap();
        crate::relay::test_support::submit_relay(
            &mut relay,
            "prompt-first",
            mj_core::relay::RelayCommand::Prompt {
                prompt: vec![ContentBlock::from("one")],
            },
        );
        relay.claim_pending_commands(true).unwrap();
        crate::relay::test_support::submit_relay(
            &mut relay,
            "prompt-queued",
            mj_core::relay::RelayCommand::Prompt {
                prompt: vec![ContentBlock::from("second")],
            },
        );
        crate::relay::test_support::submit_relay(
            &mut relay,
            "steer-first",
            mj_core::relay::RelayCommand::Steer {
                active_prompt_id: "prompt-first".into(),
                queued_prompt_id: "prompt-queued".into(),
            },
        );
        relay.claim_pending_commands(true).unwrap();
        crate::relay::test_support::submit_relay(
            &mut relay,
            "checkpoint-first",
            mj_core::relay::RelayCommand::BeginCheckpoint {
                reason: None,
                preserves_uncertain_steering: true,
            },
        );
        Some(relay)
    } else {
        None
    };
    let (release_tx, release_rx) = std::sync::mpsc::channel::<()>();
    if scenario == 5 || scenario == 7 {
        let (started_tx, started_rx) = tokio::sync::oneshot::channel();
        mj_core::runtime::spawn_blocking(move || {
            let _ = started_tx.send(());
            let _ = release_rx.recv();
        });
        started_rx.await.unwrap();
    }
    if scenario == 0 {
        tx.send(CommandRequest::Steer {
            request_id: "refused".into(),
            active_prompt_id: "first".into(),
            steering_prompt: ClaimedSteeringPrompt {
                queued_command_id: "queued-refused".into(),
                attachment_root: None,
                prompt: vec![ContentBlock::Text(TextContent::new("refused"))],
            },
        })
        .await
        .unwrap();
        wait_for_runtime_event(&mut event_rx, |e| matches!(e, RuntimeEvent::CommandRejected { request_id, reason: mj_core::event_outcome::OutcomeReason::CommandFailed, .. } if request_id == "refused")).await;
    }
    let steers: &[&str] = if scenario == 0 {
        &["second", "third"]
    } else {
        &["second"]
    };
    for &id in steers {
        tx.send(CommandRequest::Steer {
            request_id: id.into(),
            active_prompt_id: "first".into(),
            steering_prompt: ClaimedSteeringPrompt {
                queued_command_id: id.into(),
                attachment_root: (scenario == 5 || scenario == 7)
                    .then(|| temp.path().to_path_buf()),
                prompt: vec![ContentBlock::Text(TextContent::new(id))],
            },
        })
        .await
        .unwrap();
        if scenario == 5 || scenario == 7 {
            tx.send(CommandRequest::Steer {
                request_id: "blocked".into(),
                active_prompt_id: "first".into(),
                steering_prompt: ClaimedSteeringPrompt {
                    queued_command_id: "blocked".into(),
                    attachment_root: None,
                    prompt: vec![ContentBlock::Text(TextContent::new("blocked"))],
                },
            })
            .await
            .unwrap();
            wait_for_runtime_event(&mut event_rx, |event| matches!(event, RuntimeEvent::CommandRejected { request_id, .. } if request_id == "blocked")).await;
            if scenario == 7 {
                tx.send(CommandRequest::CancelTurnFor {
                    request_id: "cancel".into(),
                    active_prompt_id: "first".into(),
                })
                .await
                .unwrap();
            } else {
                finish_tx.send(()).await.unwrap();
            }
            loop {
                let event = event_rx.recv().await.unwrap();
                assert!(!matches!(event, RuntimeEvent::SteerApplied { .. }));
                if matches!(event, RuntimeEvent::SteerReturned { request_id, .. } if request_id == id)
                {
                    break;
                }
            }
            let _ = release_tx.send(());
        } else if scenario == 6 {
            loop {
                let event = event_rx.recv().await.unwrap();
                assert!(!matches!(
                    event,
                    RuntimeEvent::SteerApplied { .. } | RuntimeEvent::PromptFinished { .. }
                ));
                if matches!(
                    event,
                    RuntimeEvent::CommandInterrupted {
                        request_id,
                        reason: mj_core::event_outcome::OutcomeReason::RequestedCancellation,
                        ..
                    } if request_id == id
                ) {
                    break;
                }
            }
        } else if scenario >= 3 {
            handoff_rx.recv().await.unwrap();
            loop {
                let event = event_rx.recv().await.unwrap();
                assert!(!matches!(event, RuntimeEvent::SteerApplied { .. }));
                if matches!(event, RuntimeEvent::Warning { .. }) {
                    break;
                }
            }
            finish_tx.send(()).await.unwrap();
            loop {
                let event = event_rx.recv().await.unwrap();
                assert!(
                    !matches!(event, RuntimeEvent::SteerApplied { .. }),
                    "premature application: {event:?}"
                );
                if matches!(&event, RuntimeEvent::CommandInterrupted { request_id, reason: mj_core::event_outcome::OutcomeReason::RequestedCancellation, .. } if scenario == 3 && request_id == id)
                    || matches!(&event, RuntimeEvent::CommandRejected { request_id, reason: mj_core::event_outcome::OutcomeReason::CommandFailed, .. } if scenario == 4 && request_id == id)
                {
                    break;
                }
            }
        } else {
            wait_for_runtime_event(
                &mut event_rx,
                |e| matches!(e, RuntimeEvent::SteerApplied { request_id, .. } if request_id == id),
            )
            .await;
            if let Some(relay) = checkpoint_relay.as_mut() {
                relay
                    .record_command_completed(
                        "steer-first",
                        mj_core::relay::RelayCommandOutcome::Steered {
                            queued_command_id: "prompt-queued".into(),
                        },
                    )
                    .unwrap();
            }
        }
    }
    if scenario == 0 || scenario == 2 || scenario == 6 {
        if scenario == 2 || scenario == 6 {
            tx.send(CommandRequest::Steer {
                request_id: "blocked".into(),
                active_prompt_id: "first".into(),
                steering_prompt: ClaimedSteeringPrompt {
                    queued_command_id: "blocked".into(),
                    attachment_root: None,
                    prompt: vec![ContentBlock::Text(TextContent::new("blocked"))],
                },
            })
            .await
            .unwrap();
            loop {
                let event = event_rx.recv().await.unwrap();
                assert!(
                    !matches!(event, RuntimeEvent::PromptFinished { .. }),
                    "original prompt finished before release"
                );
                if matches!(event, RuntimeEvent::CommandRejected { request_id, .. } if request_id == "blocked")
                {
                    break;
                }
            }
        }
        finish_tx.send(()).await.unwrap();
    }
    if scenario == 1 {
        tx.send(CommandRequest::CancelTurnFor {
            request_id: "cancel".into(),
            active_prompt_id: "first".into(),
        })
        .await
        .unwrap();
    }
    let result = wait_for_runtime_event(&mut event_rx, |e| {
        matches!(e, RuntimeEvent::PromptFinished { .. })
    })
    .await;
    if scenario >= 3 {
        drop(tx);
        driver.await.unwrap().unwrap();
        bridge.abort();
        return;
    }
    let RuntimeEvent::PromptFinished {
        usage: Some(usage),
        stop_reason,
        ..
    } = result
    else {
        panic!("missing usage")
    };
    assert_eq!(
        (usage.total_tokens, usage.input_tokens, usage.output_tokens),
        if scenario == 0 { (9, 3, 6) } else { (6, 2, 4) }
    );
    if scenario == 1 {
        assert_eq!(stop_reason, "Cancelled");
        let relay = checkpoint_relay.as_mut().unwrap();
        relay
            .record_command_completed(
                "prompt-first",
                mj_core::relay::RelayCommandOutcome::Prompt {
                    work_facts: None,
                    diagnostic: None,
                    stop_reason: stop_reason.clone(),
                    usage: None,
                },
            )
            .unwrap();
        let claimed = relay.claim_pending_commands(true).unwrap();
        assert_eq!(claimed[0].command_id, "checkpoint-first");
        relay.record_checkpoint_ready("checkpoint-first").unwrap();
        assert!(relay.operational_state().checkpoint_ready.is_some());
    }
    assert_eq!(usage.scope, mj_core::usage::UsageScope::Turn);
    drop(tx);
    driver.await.unwrap().unwrap();
    bridge.abort();
}

// Hard-won: #1751: a failed MiniMax prompt left its runtime turn active.
#[tokio::test]
async fn mcode_failed_prompt_requests_restart_after_publishing_completion() {
    use tokio::io::{AsyncBufReadExt, AsyncWriteExt, BufReader};
    let (client, bridge) = tokio::io::duplex(64 * 1024);
    let fake = mj_core::runtime::spawn(async move {
        let (read, mut write) = tokio::io::split(bridge);
        let mut lines = BufReader::new(read).lines();
        while let Some(line) = lines.next_line().await.unwrap() {
            let request: serde_json::Value = serde_json::from_str(&line).unwrap();
            let Some(id) = request.get("id") else {
                continue;
            };
            let method = request["method"].as_str().unwrap_or_default();
            let response = match method {
                "initialize" => {
                    serde_json::json!({"jsonrpc":"2.0","id":id,"result":{"protocolVersion":1}})
                }
                "session/new" => {
                    serde_json::json!({"jsonrpc":"2.0","id":id,"result":{"sessionId":"native"}})
                }
                "session/prompt" => {
                    serde_json::json!({"jsonrpc":"2.0","id":id,"error":{"code":-32603,"message":"Session already has an active Turn","data":{"code":"local_session_busy","retryable":true,"reason":"turn-wait-timeout"}}})
                }
                _ => serde_json::json!({"jsonrpc":"2.0","id":id,"result":{}}),
            };
            if write
                .write_all(format!("{response}\n").as_bytes())
                .await
                .is_err()
            {
                break;
            }
        }
    });
    let (read, write) = tokio::io::split(client);
    let transport = ByteStreams::new(write.compat_write(), read.compat());
    let (commands, mut requests) = mpsc::channel(4);
    let (events, mut received) = mpsc::channel(64);
    let mut spec = silent_bridge_spec(mj_core::activity::StallPolicy {
        silence: None,
        tool_call: None,
    });
    spec.harness = HarnessKind::Mcode;
    let shared = spec.operator_away.clone();
    let driver = mj_core::runtime::spawn(async move {
        drive(
            transport,
            spec,
            &mut requests,
            events,
            Arc::new(Mutex::new(None)),
            false,
        )
        .await
    });
    commands
        .send(CommandRequest::Prompt {
            request_id: "prompt-0001".into(),
            prompt: vec![ContentBlock::Text(TextContent::new("work"))],
        })
        .await
        .unwrap();
    wait_for_runtime_event(&mut received, |event| matches!(event, RuntimeEvent::PromptFinished { request_id, .. } if request_id == "prompt-0001")).await;
    assert!(shared.take_restart_after_prompt("prompt-0001"));
    let result = tokio::time::timeout(Duration::from_secs(5), driver)
        .await
        .unwrap()
        .unwrap()
        .unwrap();
    assert!(matches!(result, Some(SessionRestart::Resume(id)) if id == "native"));
    drop(commands);
    fake.await.unwrap();
}
