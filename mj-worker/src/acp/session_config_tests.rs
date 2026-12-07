//! Exercise real ACP startup against a harness that forgets all selectors on load.

use super::*;
use crate::relay::{DurableRelay, RelayCommand, RelayCommandOutcome, RelayObservation};
use agent_client_protocol::v1::schema::TextContent;

fn reset_on_load_harness(root: &std::path::Path) -> PathBuf {
    let script = root.join("reset_config.py");
    std::fs::write(
        &script,
        r#"
import json, os, sys
model, effort, report_raw_model = 'default', 'low', False
def options():
    efforts = ['medium', 'high'] if model == 'chosen' else ['low']
    return [
      {'id':'model_id','name':'Model','category':'model','type':'select',
       'currentValue':model + '-transcript-id' if report_raw_model else model,'options':[{'value':x,'name':x} for x in ['default','chosen']]},
      {'id':'thinking','name':'Thinking','category':'thought_level','type':'select',
       'currentValue':effort,'options':[{'value':x,'name':x} for x in efforts]}]
for line in sys.stdin:
    request = json.loads(line)
    method, ident = request.get('method'), request.get('id')
    if ident is None: continue
    params = request.get('params', {})
    if method == 'initialize': result = {'protocolVersion':1}
    elif method in ('session/new','session/load'):
        result = {'sessionId':'native','configOptions':options(),
                  'modes':{'currentModeId':'default','availableModes':[
                      {'id':'default','name':'Default'},{'id':'auto','name':'Auto'}]}}
    elif method == 'session/set_config_option':
        key, value = params['configId'], params['value']
        if key == 'model_id':
            assert value in ['default','chosen'], 'a transcript id is not a selectable model'
            model = value
            report_raw_model = False
            effort = 'high' if model == 'chosen' else 'low'
        elif key == 'thinking':
            assert model == 'chosen', 'effort was applied before model'
            assert value in ['medium','high']
            effort = value
            report_raw_model = 'raw' in sys.argv[1:]
        else: raise AssertionError(key)
        result = {'configOptions':options()}
    elif method == 'session/prompt':
        text = params['prompt'][0]['text']
        if text == 'restart': os._exit(0)
        assert (model,effort) == ('chosen','medium'), (model,effort)
        print(json.dumps({'jsonrpc':'2.0','method':'session/update','params':{'sessionId':'native','update':{'sessionUpdate':'agent_message_chunk','content':{'type':'text','text':'ok'}}}}), flush=True)
        result = {'stopReason':'end_turn'}
    else: result = {}
    print(json.dumps({'jsonrpc':'2.0','id':ident,'result':result}), flush=True)
"#,
    )
    .unwrap();
    script
}

/// A harness whose model catalogue never contains the value this session
/// saved, and which rejects one model it does list.
fn dropped_model_harness(root: &std::path::Path) -> PathBuf {
    let script = root.join("dropped_model.py");
    std::fs::write(
        &script,
        r#"
import json, sys
MODELS = ['default', 'chosen', 'broken']
model, effort = 'default', 'low'
def efforts():
    return ['medium', 'high'] if model == 'chosen' else ['low']
def options():
    return [
      {'id':'model_id','name':'Model','category':'model','type':'select',
       'currentValue':model,'options':[{'value':x,'name':x.title()} for x in MODELS]},
      {'id':'thinking','name':'Thinking','category':'thought_level','type':'select',
       'currentValue':effort,'options':[{'value':x,'name':x} for x in efforts()]}]
for line in sys.stdin:
    request = json.loads(line)
    method, ident = request.get('method'), request.get('id')
    if ident is None: continue
    params, error, result = request.get('params', {}), None, {}
    if method == 'initialize': result = {'protocolVersion':1}
    elif method in ('session/new','session/load'):
        result = {'sessionId':'native','configOptions':options()}
    elif method == 'session/set_config_option':
        key, value = params['configId'], params['value']
        if key == 'model_id' and value == 'broken':
            error = {'code':-32603,'message':'this model is listed but unusable'}
        elif key == 'model_id':
            model = value
            effort = efforts()[0]
            result = {'configOptions':options()}
        elif key == 'thinking':
            assert value in efforts(), value
            effort = value
            result = {'configOptions':options()}
        else: raise AssertionError(key)
    elif method == 'session/prompt':
        # A real harness answers; a turn with no output at all is
        # reported as unanswered (#970).
        print(json.dumps({'jsonrpc':'2.0','method':'session/update','params':{'sessionId':'native','update':{'sessionUpdate':'agent_message_chunk','content':{'type':'text','text':'ok'}}}}), flush=True)
        result = {'stopReason':'end_turn'}
    reply = {'jsonrpc':'2.0','id':ident}
    reply['error' if error else 'result'] = error or result
    print(json.dumps(reply), flush=True)
"#,
    )
    .unwrap();
    script
}

/// A harness that answers a successful model change with the configuration it
/// held before the change, the way Codex and Kimi do, and that caps an effort
/// request to a lower value it reports straight away.
fn stale_answer_harness(root: &std::path::Path) -> PathBuf {
    let script = root.join("stale_answer.py");
    std::fs::write(
        &script,
        r#"
import json, sys
model, effort = 'default', 'low'
def options():
    return [
      {'id':'model_id','name':'Model','category':'model','type':'select',
       'currentValue':model,'options':[{'value':x,'name':x} for x in ['default','chosen']]},
      {'id':'thinking','name':'Thinking','category':'thought_level','type':'select',
       'currentValue':effort,'options':[{'value':x,'name':x} for x in ['low','high','max']]}]
for line in sys.stdin:
    request = json.loads(line)
    method, ident = request.get('method'), request.get('id')
    if ident is None: continue
    params = request.get('params', {})
    if method == 'initialize': result = {'protocolVersion':1}
    elif method in ('session/new','session/load'):
        result = {'sessionId':'native','configOptions':options()}
    elif method == 'session/set_config_option':
        key, value = params['configId'], params['value']
        if key == 'model_id':
            # Applied, but answered with the configuration from before it.
            answer = options()
            model = value
        elif key == 'thinking':
            effort = 'high' if value == 'max' else value
            answer = options()
        else: raise AssertionError(key)
        result = {'configOptions':answer}
    elif method == 'session/prompt':
        # A real harness answers; a turn with no output at all is
        # reported as unanswered (#970).
        print(json.dumps({'jsonrpc':'2.0','method':'session/update','params':{'sessionId':'native','update':{'sessionUpdate':'agent_message_chunk','content':{'type':'text','text':'ok'}}}}), flush=True)
        result = {'stopReason':'end_turn'}
    else: result = {}
    print(json.dumps({'jsonrpc':'2.0','id':ident,'result':result}), flush=True)
"#,
    )
    .unwrap();
    script
}

/// A harness that applies a selector change and answers with no configuration
/// at all, saying nothing about what the session now uses.
fn silent_answer_harness(root: &std::path::Path) -> PathBuf {
    let script = root.join("silent_answer.py");
    std::fs::write(
        &script,
        r#"
import json, sys
model, effort = 'default', 'low'
def options():
    return [
      {'id':'model_id','name':'Model','category':'model','type':'select',
       'currentValue':model,'options':[{'value':x,'name':x} for x in ['default','chosen']]},
      {'id':'thinking','name':'Thinking','category':'thought_level','type':'select',
       'currentValue':effort,'options':[{'value':x,'name':x} for x in ['low','high','max']]}]
for line in sys.stdin:
    request = json.loads(line)
    method, ident = request.get('method'), request.get('id')
    if ident is None: continue
    params = request.get('params', {})
    if method == 'initialize': result = {'protocolVersion':1}
    elif method in ('session/new','session/load'):
        result = {'sessionId':'native','configOptions':options()}
    elif method == 'session/set_config_option':
        key, value = params['configId'], params['value']
        if key == 'model_id': model = value
        elif key == 'thinking': effort = value
        else: raise AssertionError(key)
        # Applied, and answered with nothing.
        result = {'configOptions':[]}
    elif method == 'session/prompt':
        print(json.dumps({'jsonrpc':'2.0','method':'session/update','params':{'sessionId':'native','update':{'sessionUpdate':'agent_message_chunk','content':{'type':'text','text':'ok'}}}}), flush=True)
        result = {'stopReason':'end_turn'}
    else: result = {}
    print(json.dumps({'jsonrpc':'2.0','id':ident,'result':result}), flush=True)
"#,
    )
    .unwrap();
    script
}

fn launch(root: &std::path::Path, script: PathBuf, saved: AcceptedSessionConfig) -> LaunchSpec {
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
        cwd: root.to_owned(),
        additional_directories: Vec::new(),
        project_memory: None,
        extra_mcp_servers: Vec::new(),
        resume_session: Some("native".into()),
        native_session_history: NativeSessionHistory::LoadBeforeReplace,
        accepted_config: Arc::new(Mutex::new(saved)),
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
    }
}

/// Muse's review follows the runtime's policy alone. A launch written by an
/// older controller for a profile that opted back into review
/// (`MUSE_APPROVAL_MODE=promptUnmatched`, 2.60 to 2.71) still runs an
/// unconstrained session without permission checks, and guardian Muse always
/// reviews.
#[test]
fn muse_session_enforcement_ignores_a_legacy_launch_approval_mode() {
    let root = std::env::temp_dir();
    let mut spec = launch(&root, root.join("bridge.py"), Default::default());
    spec.harness = HarnessKind::Muse;
    spec.execution_policy = ExecutionPolicy::Unconstrained;
    spec.environment
        .insert("MUSE_APPROVAL_MODE".into(), "promptUnmatched".into());
    let enforcement = session_enforcement(&spec).expect("Muse enforces a policy");
    assert_eq!(enforcement.acp_mode(), Some("allowAll"));
    assert_eq!(enforcement.acp_setting(), Some(("auto_review", "off")));

    spec.execution_policy = ExecutionPolicy::ConfiguredApprovals;
    let enforcement = session_enforcement(&spec).expect("guardian enforces a policy");
    assert_eq!(enforcement.acp_mode(), Some("promptUnmatched"));
    assert_eq!(enforcement.acp_setting(), Some(("auto_review", "on")));
}

async fn next(events: &mut mpsc::Receiver<RuntimeEvent>) -> RuntimeEvent {
    tokio::time::timeout(Duration::from_secs(10), events.recv())
        .await
        .expect("the fake adapter must make progress")
        .expect("runtime remains alive")
}

async fn configured(events: &mut mpsc::Receiver<RuntimeEvent>) {
    loop {
        match next(events).await {
            RuntimeEvent::SessionConfigured { .. } => return,
            RuntimeEvent::Stopped => panic!("adapter stopped before configuration completed"),
            _ => {}
        }
    }
}

async fn prompt(commands: &mpsc::Sender<CommandRequest>, text: &str) {
    commands
        .send(CommandRequest::Prompt {
            request_id: text.into(),
            prompt: vec![ContentBlock::Text(TextContent::new(text))],
        })
        .await
        .unwrap();
}

#[tokio::test]
async fn mcode_model_and_effort_use_thinking_variant() {
    let root = tempfile::tempdir().unwrap();
    let script = root.path().join("mcode.py");
    std::fs::write(&script, r#"
import json, sys
model, effort = 'm:minimax:MiniMax-M4:v:', 'default'
def options():
    result = [{'id':'model','name':'Model','category':'model','type':'select','currentValue':model,'options':[
        {'value':'m:minimax:MiniMax-M4:v:','name':'M4'},
        {'value':'m:minimax:MiniMax-M4:v:thinking','name':'M4 · thinking'},
        {'value':'m:minimax:MiniMax-M4:v:none-thinking','name':'M4 · none-thinking'},
        {'value':'m:other:Solo:v:','name':'Solo'}]}]
    if model.endswith(':thinking'):
        result.append({'id':'thinkingEffort','name':'Thinking effort','category':'thought_level','type':'select','currentValue':effort,'options':[{'value':v,'name':v} for v in ['default','low','high']]})
    return result
for line in sys.stdin:
    r = json.loads(line)
    if 'id' not in r: continue
    method, p = r['method'], r.get('params', {})
    if method == 'initialize': result = {'protocolVersion':1}
    elif method in ('session/new','session/load'): result = {'sessionId':'native','configOptions':options()}
    elif method == 'session/set_config_option':
        if p['configId'] == 'model': model = p['value']
        elif p['configId'] == 'thinkingEffort': effort = p['value']
        else: raise AssertionError(p)
        result = {'configOptions':options()}
    elif method == 'session/prompt':
        assert (model, effort) in [('m:minimax:MiniMax-M4:v:', 'default'), ('m:minimax:MiniMax-M4:v:thinking', 'high')]
        print(json.dumps({'jsonrpc':'2.0','method':'session/update','params':{'sessionId':'native','update':{'sessionUpdate':'config_option_update','configOptions':options()}}}), flush=True)
        print(json.dumps({'jsonrpc':'2.0','method':'session/update','params':{'sessionId':'native','update':{'sessionUpdate':'agent_message_chunk','content':{'type':'text','text':'ok'}}}}), flush=True)
        result = {'stopReason':'end_turn'}
    else: result = {}
    print(json.dumps({'jsonrpc':'2.0','id':r['id'],'result':result}), flush=True)
"#).unwrap();
    let mut spec = launch(
        root.path(),
        script,
        AcceptedSessionConfig {
            model: Some("m:minimax:MiniMax-M4:v:".into()),
            ..Default::default()
        },
    );
    spec.harness = HarnessKind::Mcode;
    let (commands, requests) = mpsc::channel(8);
    let (events_tx, mut events) = mpsc::channel(64);
    let runtime = mj_core::runtime::spawn(run(spec, requests, events_tx));
    let options = loop {
        match next(&mut events).await {
            RuntimeEvent::SessionConfigured { config_options } => break config_options,
            RuntimeEvent::Stopped => panic!("session stopped"),
            _ => {}
        }
    };
    assert_eq!(reported(&options, "model"), "m:minimax:MiniMax-M4:v:");
    prompt(&commands, "restored").await;
    let mut saw_update = false;
    loop {
        match next(&mut events).await {
            RuntimeEvent::SessionUpdate { update }
                if update["sessionUpdate"] == "config_option_update" =>
            {
                assert_eq!(
                    update["configOptions"][0]["options"][0]["name"],
                    "M4 · default"
                );
                assert_eq!(update["configOptions"][0]["options"][1]["name"], "M4");
                saw_update = true;
            }
            RuntimeEvent::PromptFinished { .. } => break,
            _ => {}
        }
    }
    assert!(saw_update);
    let choices = session_config_choices(&options, "model");
    let names = choices
        .iter()
        .map(|choice| (choice.value.as_str(), choice.name.as_str()))
        .collect::<Vec<_>>();
    assert_eq!(
        names,
        [
            ("m:minimax:MiniMax-M4:v:", "M4 · default"),
            ("m:minimax:MiniMax-M4:v:thinking", "M4"),
            ("m:minimax:MiniMax-M4:v:none-thinking", "M4 · none-thinking"),
            ("m:other:Solo:v:", "Solo"),
        ]
    );
    let offer = mj_core::model_catalog::resolve(&choices, "m4").unwrap();
    assert_eq!(offer.value, "m:minimax:MiniMax-M4:v:thinking");
    // Selecting by the published name picks the same value as resolution.
    let options = set_config(&commands, &mut events, "model", "M4").await;
    assert_eq!(reported(&options, "model"), offer.value);
    assert_eq!(session_config_choices(&options, "model")[1].name, "M4");
    assert!(
        session_config_choices(&options, "effort")
            .iter()
            .any(|choice| choice.value == "default")
    );
    let options = set_config(&commands, &mut events, "effort", "default").await;
    assert_eq!(reported(&options, "effort"), "default");
    let options = set_config(&commands, &mut events, "effort", "high").await;
    assert_eq!(reported(&options, "effort"), "high");
    prompt(&commands, "check").await;
    loop {
        if matches!(next(&mut events).await, RuntimeEvent::PromptFinished { .. }) {
            break;
        }
    }
    drop(commands);
    runtime.await.unwrap().unwrap();
}

#[tokio::test]
async fn grok_native_session_config_has_one_effort_selector_and_uses_its_wire_id() {
    let root = tempfile::tempdir().unwrap();
    let recording = root.path().join("grok-opens.jsonl");
    std::fs::write(
        &recording,
        include_str!("testdata/project-memory/grok-opens.jsonl"),
    )
    .unwrap();
    let script = root.path().join("grok.py");
    std::fs::write(
        &script,
        r#"
import json, sys
with open(sys.argv[1]) as recording:
    replies = {entry['method']: entry['result'] for entry in map(json.loads, recording)}
options = replies['session/new']['configOptions']
for line in sys.stdin:
    request = json.loads(line)
    if 'method' not in request or 'id' not in request:
        continue
    method = request['method']
    if method == 'session/set_config_option':
        params = request['params']
        assert params['sessionId'] == replies['session/new']['sessionId'], params
        assert params['configId'] == 'reasoning_effort', params
        assert params['value'] in ('medium', 'low'), params
        effort = next(option for option in options if option['id'] == 'reasoning_effort')
        effort['currentValue'] = params['value']
        result = {'configOptions': options}
    else:
        result = replies[method]
    print(json.dumps({'jsonrpc': '2.0', 'id': request['id'], 'result': result}), flush=True)
"#,
    )
    .unwrap();
    let mut spec = launch(root.path(), script, AcceptedSessionConfig::default());
    spec.harness = HarnessKind::Grok;
    spec.resume_session = None;
    spec.args.push(recording.to_string_lossy().into_owned());
    let (commands, requests) = mpsc::channel(8);
    let (events_tx, mut events) = mpsc::channel(64);
    let runtime = mj_core::runtime::spawn(run(spec, requests, events_tx));
    loop {
        match next(&mut events).await {
            RuntimeEvent::SessionConfigured { config_options } => {
                let ids: Vec<_> = config_options
                    .iter()
                    .map(|option| option.id.to_string())
                    .collect();
                assert_eq!(ids, ["model", "reasoning_effort"]);
                break;
            }
            RuntimeEvent::Stopped => panic!("Grok stopped before configuration completed"),
            _ => {}
        }
    }
    for (key, wanted) in [("reasoning_effort", "medium"), ("effort", "low")] {
        commands
            .send(CommandRequest::SetConfig {
                request_id: key.into(),
                key: key.into(),
                value: wanted.into(),
            })
            .await
            .unwrap();
        loop {
            match next(&mut events).await {
                RuntimeEvent::ConfigApplied {
                    request_id,
                    value,
                    config_options,
                    ..
                } => {
                    assert_eq!(request_id, key);
                    assert_eq!(value, wanted);
                    assert_eq!(
                        surface::config_current_value(&config_options, "effort").as_deref(),
                        Some(wanted)
                    );
                    break;
                }
                RuntimeEvent::CommandRejected { message, .. } => panic!("{message}"),
                RuntimeEvent::Stopped => panic!("Grok stopped before applying {key}"),
                _ => {}
            }
        }
    }
    drop(commands);
    runtime.await.unwrap().unwrap();
}

// Hard-won: 21f785d: an effort response replaced the accepted picker model with a transcript ID.
#[tokio::test]
async fn accepted_selectors_survive_bridge_and_worker_restarts_before_the_next_prompt() {
    let root = tempfile::tempdir().unwrap();
    let script = reset_on_load_harness(root.path());
    let journal = root.path().join("relay");
    let mut relay =
        DurableRelay::open(&journal, "0123456789abcdef0123456789abcdef", "test").unwrap();
    let (commands, requests) = mpsc::channel(8);
    let (events_tx, mut events) = mpsc::channel(64);
    let mut spec = launch(
        root.path(),
        script.clone(),
        AcceptedSessionConfig::default(),
    );
    spec.args.push("raw".into());
    let saved = spec.accepted_config.clone();
    let runtime = mj_core::runtime::spawn(run(spec, requests, events_tx));
    configured(&mut events).await;
    for (index, (key, value)) in [
        ("model", "default"),
        ("model_id", "chosen"),
        ("effort", "high"),
        ("thinking", "medium"),
    ]
    .into_iter()
    .enumerate()
    {
        let request_id = format!("config-{index}");
        crate::relay::test_support::submit_relay(
            &mut relay,
            &request_id,
            RelayCommand::SetConfig {
                key: key.into(),
                value: value.into(),
            },
        );
        assert_eq!(relay.claim_pending_commands(true).unwrap().len(), 1);
        commands
            .send(CommandRequest::SetConfig {
                request_id,
                key: key.into(),
                value: value.into(),
            })
            .await
            .unwrap();
        loop {
            match next(&mut events).await {
                RuntimeEvent::ConfigApplied {
                    request_id,
                    key,
                    value,
                    config_options,
                } => {
                    // These are the same accepted observations the worker
                    // records, including adapter-specific selector ids.
                    relay
                        .record_observation(RelayObservation::ConfigurationUpdated { key, value })
                        .unwrap();
                    relay
                        .record_observation(RelayObservation::SessionConfigured { config_options })
                        .unwrap();
                    relay
                        .record_command_completed(&request_id, RelayCommandOutcome::Configured)
                        .unwrap();
                    break;
                }
                RuntimeEvent::CommandRejected { message, .. } => panic!("{message}"),
                _ => {}
            }
        }
    }
    let accepted = saved.lock().unwrap().clone();
    assert_eq!(accepted.model.as_deref(), Some("chosen"));
    commands
        .send(CommandRequest::SetConfig {
            request_id: "rejected".into(),
            key: "model".into(),
            value: "unavailable".into(),
        })
        .await
        .unwrap();
    loop {
        if matches!(next(&mut events).await, RuntimeEvent::CommandRejected { request_id, .. } if request_id == "rejected")
        {
            break;
        }
    }
    assert_eq!(
        *saved.lock().unwrap(),
        accepted,
        "a rejected change must not replace accepted choices"
    );

    prompt(&commands, "restart").await;
    configured(&mut events).await;
    prompt(&commands, "check-after-bridge").await;
    loop {
        if matches!(next(&mut events).await, RuntimeEvent::PromptFinished { request_id, .. } if request_id == "check-after-bridge")
        {
            break;
        }
    }
    drop(commands);
    tokio::time::timeout(Duration::from_secs(10), runtime)
        .await
        .unwrap()
        .unwrap()
        .unwrap();
    drop(relay);

    let relay = DurableRelay::open(&journal, "0123456789abcdef0123456789abcdef", "test").unwrap();
    let state = relay.operational_state();
    let restored = AcceptedSessionConfig::from_configuration(&state.config, &state.config_options);
    assert_eq!(
        restored, accepted,
        "worker startup recovers accepted selectors from its journal"
    );
    let (commands, requests) = mpsc::channel(8);
    let (events_tx, mut events) = mpsc::channel(64);
    // Queue before startup. The fake fails if this prompt sees profile defaults.
    prompt(&commands, "check-after-worker").await;
    let runtime = mj_core::runtime::spawn(run(
        launch(root.path(), script, restored),
        requests,
        events_tx,
    ));
    let mut ready = false;
    loop {
        match next(&mut events).await {
            RuntimeEvent::SessionConfigured { .. } => ready = true,
            RuntimeEvent::PromptFinished { .. } => {
                assert!(ready);
                break;
            }
            RuntimeEvent::Stopped => panic!("restored worker must run the queued prompt"),
            _ => {}
        }
    }
    drop(commands);
    tokio::time::timeout(Duration::from_secs(10), runtime)
        .await
        .unwrap()
        .unwrap()
        .unwrap();
}

// Hard-won: f822699: API validation refused a listed saved model and killed the worker before users could change it.
#[tokio::test]
async fn a_refused_saved_model_keeps_the_worker_live_for_model_changes() {
    let root = tempfile::tempdir().unwrap();
    let spec = launch(
        root.path(),
        dropped_model_harness(root.path()),
        AcceptedSessionConfig {
            model: Some("broken".into()),
            effort: None,
        },
    );
    let (commands, requests) = mpsc::channel(8);
    let (events_tx, mut events) = mpsc::channel(64);
    let saved = spec.accepted_config.clone();
    let runtime = mj_core::runtime::spawn(run(spec, requests, events_tx));
    let mut configured = false;
    let mut warned = false;
    let request = loop {
        match next(&mut events).await {
            RuntimeEvent::SessionConfigured { config_options } => {
                assert_eq!(reported(&config_options, "model"), "default");
                configured = true;
            }
            RuntimeEvent::Warning { message } => {
                assert!(message.contains("broken"), "{message}");
                assert!(
                    message.contains("this model is listed but unusable"),
                    "{message}"
                );
                warned = true;
            }
            RuntimeEvent::ElicitationRequested { request } => {
                assert!(configured && warned);
                break request;
            }
            RuntimeEvent::Stopped => panic!("a refused model must not stop the worker"),
            _ => {}
        }
    };
    answer_recovery(&commands, &request.id, ElicitationResponse::Decline).await;
    commands
        .send(CommandRequest::SetConfig {
            request_id: "refused-live".into(),
            key: "model".into(),
            value: "broken".into(),
        })
        .await
        .unwrap();
    loop {
        match next(&mut events).await {
            RuntimeEvent::CommandRejected {
                request_id,
                message,
                ..
            } if request_id == "refused-live" => {
                assert!(message.contains("this model is listed but unusable"));
                break;
            }
            RuntimeEvent::Stopped => panic!("a live model refusal must not stop the worker"),
            _ => {}
        }
    }
    assert_eq!(saved.lock().unwrap().model.as_deref(), Some("broken"));
    let options = set_config(&commands, &mut events, "model", "chosen").await;
    assert_eq!(reported(&options, "model"), "chosen");
    assert_eq!(saved.lock().unwrap().model.as_deref(), Some("chosen"));
    prompt(&commands, "after-model-change").await;
    loop {
        match next(&mut events).await {
            RuntimeEvent::PromptFinished { request_id, .. }
                if request_id == "after-model-change" =>
            {
                break;
            }
            RuntimeEvent::Stopped => panic!("the repaired session must run its prompt"),
            _ => {}
        }
    }
    drop(commands);
    tokio::time::timeout(Duration::from_secs(10), runtime)
        .await
        .unwrap()
        .unwrap()
        .unwrap();
}

/// Drive startup until it raises the recovery question, checking on the way
/// that it warned about the dropped value and reached a configured session.
async fn recovery_question(events: &mut mpsc::Receiver<RuntimeEvent>) -> ElicitationRequest {
    let mut warned = false;
    let mut configured = false;
    loop {
        match next(events).await {
            RuntimeEvent::Warning { message } => {
                assert!(message.contains("withdrawn-model"), "{message}");
                assert!(message.contains("Could not restore"), "{message}");
                assert!(
                    message.contains("currently reports model \"default\""),
                    "{message}"
                );
                assert!(!message.contains("harness default"), "{message}");
                warned = true;
            }
            RuntimeEvent::SessionConfigured { .. } => configured = true,
            RuntimeEvent::ElicitationRequested { request } => {
                assert!(warned, "the dropped value must reach the transcript");
                assert!(configured, "the session must be usable before it is asked");
                return request;
            }
            RuntimeEvent::Stopped => panic!("startup must survive a withdrawn model"),
            _ => {}
        }
    }
}

async fn answer_recovery(
    commands: &mpsc::Sender<CommandRequest>,
    elicitation_id: &str,
    response: ElicitationResponse,
) {
    let (resolved, resolution) = oneshot::channel();
    commands
        .send(CommandRequest::ResolveElicitation {
            elicitation_id: elicitation_id.to_owned(),
            response,
            resolved,
        })
        .await
        .unwrap();
    resolution.await.unwrap().unwrap();
}

// Hard-won: f822699: A withdrawn saved model left sessions suspended and unreachable instead of using the default.
#[tokio::test]
async fn a_withdrawn_saved_model_starts_on_the_default_and_its_replacement_survives_a_restart() {
    let root = tempfile::tempdir().unwrap();
    let script = dropped_model_harness(root.path());
    let journal = root.path().join("relay");
    let mut relay =
        DurableRelay::open(&journal, "0123456789abcdef0123456789abcdef", "test").unwrap();
    let spec = launch(
        root.path(),
        script.clone(),
        AcceptedSessionConfig {
            model: Some("withdrawn-model".into()),
            effort: None,
        },
    );
    let saved = spec.accepted_config.clone();
    let (commands, requests) = mpsc::channel(8);
    let (events_tx, mut events) = mpsc::channel(64);
    let runtime = mj_core::runtime::spawn(run(spec, requests, events_tx));

    let request = recovery_question(&mut events).await;
    assert_eq!(request.id, SESSION_CONFIG_RECOVERY_ID);
    let [field] = request.fields.as_slice() else {
        panic!(
            "one dropped selector asks one question: {:?}",
            request.fields
        );
    };
    assert_eq!(field.id, "model");
    let ElicitationFieldKind::SingleSelect { options, default } = &field.kind else {
        panic!("a model choice is a single select");
    };
    assert_eq!(
        options
            .iter()
            .map(|option| option.value.as_str())
            .collect::<Vec<_>>(),
        ["default", "chosen", "broken"],
        "the question carries what the harness offers now"
    );
    assert_eq!(default.as_deref(), Some("default"));

    answer_recovery(
        &commands,
        &request.id,
        ElicitationResponse::Accept {
            content: BTreeMap::from([(
                "model".to_owned(),
                ElicitationValue::String("chosen".into()),
            )]),
        },
    )
    .await;
    let mut resolved = false;
    loop {
        match next(&mut events).await {
            RuntimeEvent::ElicitationResolved {
                elicitation_id,
                action,
                ..
            } => {
                assert_eq!(elicitation_id, SESSION_CONFIG_RECOVERY_ID);
                assert_eq!(action, "accept");
                resolved = true;
            }
            RuntimeEvent::ConfigApplied {
                request_id,
                key,
                value,
                config_options,
            } => {
                assert!(
                    request_id.is_empty(),
                    "a recovered selector completes no relay command"
                );
                assert_eq!((key.as_str(), value.as_str()), ("model", "chosen"));
                // The same observations the worker records for a change no
                // relay command asked for.
                relay
                    .record_observation(RelayObservation::SessionConfigured { config_options })
                    .unwrap();
                relay
                    .record_observation(RelayObservation::ConfigurationUpdated { key, value })
                    .unwrap();
                break;
            }
            RuntimeEvent::Stopped => panic!("answering must not stop the session"),
            _ => {}
        }
    }
    assert!(resolved);
    let accepted = saved.lock().unwrap().clone();
    assert_eq!(
        accepted,
        AcceptedSessionConfig {
            model: Some("chosen".into()),
            effort: Some("medium".into())
        },
        "the chosen model brings its own effort catalogue with it"
    );
    drop(commands);
    tokio::time::timeout(Duration::from_secs(10), runtime)
        .await
        .unwrap()
        .unwrap()
        .unwrap();
    drop(relay);

    let relay = DurableRelay::open(&journal, "0123456789abcdef0123456789abcdef", "test").unwrap();
    let state = relay.operational_state();
    let restored = AcceptedSessionConfig::from_configuration(&state.config, &state.config_options);
    assert_eq!(restored, accepted, "the answer must outlive the worker");

    let (commands, requests) = mpsc::channel(8);
    let (events_tx, mut events) = mpsc::channel(64);
    prompt(&commands, "after-recovery").await;
    let runtime = mj_core::runtime::spawn(run(
        launch(root.path(), script, restored),
        requests,
        events_tx,
    ));
    loop {
        match next(&mut events).await {
            RuntimeEvent::ElicitationRequested { .. } => {
                panic!("the withdrawn model must not be replayed and asked about again")
            }
            RuntimeEvent::PromptFinished { .. } => break,
            RuntimeEvent::Stopped => panic!("the recovered session must run its prompt"),
            _ => {}
        }
    }
    drop(commands);
    tokio::time::timeout(Duration::from_secs(10), runtime)
        .await
        .unwrap()
        .unwrap()
        .unwrap();
}

#[tokio::test]
async fn declining_the_recovery_question_keeps_the_harness_default_and_clears_the_question() {
    let root = tempfile::tempdir().unwrap();
    let spec = launch(
        root.path(),
        dropped_model_harness(root.path()),
        AcceptedSessionConfig {
            model: Some("withdrawn-model".into()),
            effort: None,
        },
    );
    let saved = spec.accepted_config.clone();
    let (commands, requests) = mpsc::channel(8);
    let (events_tx, mut events) = mpsc::channel(64);
    let runtime = mj_core::runtime::spawn(run(spec, requests, events_tx));

    let request = recovery_question(&mut events).await;
    answer_recovery(&commands, &request.id, ElicitationResponse::Decline).await;
    let mut resolved = false;
    prompt(&commands, "after-decline").await;
    loop {
        match next(&mut events).await {
            RuntimeEvent::ElicitationResolved {
                elicitation_id,
                action,
                ..
            } => {
                assert_eq!(elicitation_id, SESSION_CONFIG_RECOVERY_ID);
                assert_eq!(action, "decline");
                resolved = true;
            }
            RuntimeEvent::ConfigApplied { .. } => panic!("declining changes nothing"),
            RuntimeEvent::PromptFinished { .. } => break,
            RuntimeEvent::Stopped => panic!("declining must leave the session usable"),
            _ => {}
        }
    }
    assert!(
        resolved,
        "the question must stop asking once it is answered"
    );
    assert_eq!(
        saved.lock().unwrap().model.as_deref(),
        Some("withdrawn-model"),
        "declining defers the choice rather than discarding what was stored"
    );
    drop(commands);
    tokio::time::timeout(Duration::from_secs(10), runtime)
        .await
        .unwrap()
        .unwrap()
        .unwrap();
}

/// Send one selector change and return the configuration the worker reports
/// with the `ConfigApplied` event that answers it.
async fn set_config(
    commands: &mpsc::Sender<CommandRequest>,
    events: &mut mpsc::Receiver<RuntimeEvent>,
    key: &str,
    value: &str,
) -> Vec<SessionConfigOption> {
    commands
        .send(CommandRequest::SetConfig {
            request_id: format!("{key}-{value}"),
            key: key.into(),
            value: value.into(),
        })
        .await
        .unwrap();
    loop {
        match next(events).await {
            RuntimeEvent::ConfigApplied { config_options, .. } => return config_options,
            RuntimeEvent::CommandRejected { message, .. } => panic!("{message}"),
            RuntimeEvent::Stopped => panic!("the session must survive a selector change"),
            _ => {}
        }
    }
}

fn reported(options: &[SessionConfigOption], key: &str) -> String {
    let option = find_session_config_option(options, key).expect("the selector stays advertised");
    let SessionConfigKind::Select(select) = &option.kind else {
        panic!("{key} is a select");
    };
    select.current_value.to_string()
}

// Hard-won: 1c3e8e3: Codex and Kimi reported a successful config change while retaining the old value.
#[tokio::test]
async fn a_change_the_harness_answers_with_its_old_configuration_is_reported_as_applied() {
    let root = tempfile::tempdir().unwrap();
    let spec = launch(
        root.path(),
        stale_answer_harness(root.path()),
        AcceptedSessionConfig::default(),
    );
    let (commands, requests) = mpsc::channel(8);
    let (events_tx, mut events) = mpsc::channel(64);
    let runtime = mj_core::runtime::spawn(run(spec, requests, events_tx));
    configured(&mut events).await;

    let options = set_config(&commands, &mut events, "model", "chosen").await;
    assert_eq!(
        reported(&options, "model"),
        "chosen",
        "a successful change is reported as applied, not as the value it replaced"
    );

    // The harness answered this one with a value of its own choosing. That is a
    // real mismatch and it has to stay visible.
    let options = set_config(&commands, &mut events, "effort", "max").await;
    assert_eq!(reported(&options, "effort"), "high");

    drop(commands);
    tokio::time::timeout(Duration::from_secs(10), runtime)
        .await
        .unwrap()
        .unwrap()
        .unwrap();
}

// Hard-won: 582d09d: An empty config response erased the accepted selectors after a successful change.
#[tokio::test]
async fn a_change_the_harness_answers_with_no_configuration_keeps_the_selectors_and_the_new_value()
{
    let root = tempfile::tempdir().unwrap();
    let spec = launch(
        root.path(),
        silent_answer_harness(root.path()),
        AcceptedSessionConfig::default(),
    );
    let (commands, requests) = mpsc::channel(8);
    let (events_tx, mut events) = mpsc::channel(64);
    let runtime = mj_core::runtime::spawn(run(spec, requests, events_tx));
    configured(&mut events).await;

    let options = set_config(&commands, &mut events, "model", "chosen").await;
    assert_eq!(
        reported(&options, "model"),
        "chosen",
        "an empty answer must not hide the value the call applied"
    );
    assert_eq!(
        reported(&options, "effort"),
        "low",
        "an empty answer must not drop the selectors the session still has"
    );

    let options = set_config(&commands, &mut events, "effort", "max").await;
    assert_eq!(reported(&options, "effort"), "max");
    assert_eq!(reported(&options, "model"), "chosen");

    drop(commands);
    tokio::time::timeout(Duration::from_secs(10), runtime)
        .await
        .unwrap()
        .unwrap()
        .unwrap();
}

#[test]
fn permission_and_plan_configuration_are_not_restored_as_session_selectors() {
    let saved = AcceptedSessionConfig::from_configuration(
        &BTreeMap::from([
            ("mode".into(), "bypassPermissions".into()),
            ("collaboration_mode".into(), "plan".into()),
        ]),
        &[],
    );
    assert_eq!(saved, AcceptedSessionConfig::default());
}

/// Model menus under Claude setup-token auth retain the 1M alias only when
/// the native process receives the accepted model before resuming history.
#[tokio::test]
async fn claude_resume_pins_the_saved_model_before_catalogue_and_queued_prompt() {
    let root = tempfile::tempdir().unwrap();
    let script = reset_on_load_harness(root.path());
    let source = std::fs::read_to_string(&script).unwrap()
        .replace("'chosen'", "'opus[1m]'")
        .replace("model, effort = 'default', 'low'", "model, effort = 'default', 'low'\npinned = False")
        .replace("['default','opus[1m]']", "(['default','opus[1m]'] if pinned else ['default','opus'])")
        .replace("('session/new','session/load'):", "('session/new','session/load'):\n        pinned = params.get('_meta',{}).get('claudeCode',{}).get('options',{}).get('model') == 'opus[1m]'");
    std::fs::write(&script, source).unwrap();
    let mut spec = launch(
        root.path(),
        script,
        AcceptedSessionConfig {
            model: Some("opus[1m]".into()),
            effort: Some("medium".into()),
        },
    );
    spec.harness = HarnessKind::Claude;
    let (commands, requests) = mpsc::channel(8);
    let (events_tx, mut events) = mpsc::channel(64);
    prompt(&commands, "queued-before-startup").await;
    let runtime = mj_core::runtime::spawn(run(spec, requests, events_tx));
    for turn in 0..3 {
        let mut ready = false;
        loop {
            let event = next(&mut events).await;
            match event {
                RuntimeEvent::SessionConfigured { config_options } => {
                    let option = find_session_config_option(&config_options, "model").unwrap();
                    let SessionConfigKind::Select(select) = &option.kind else {
                        panic!("select")
                    };
                    assert_eq!(select.current_value.to_string(), "opus[1m]");
                    ready = true;
                    if turn > 0 {
                        prompt(&commands, "after-restart").await;
                    }
                }
                RuntimeEvent::PromptFinished { stop_reason, .. } if stop_reason == "EndTurn" => {
                    assert!(ready, "prompts wait for restored model and effort");
                    break;
                }
                RuntimeEvent::ElicitationRequested { request } => {
                    panic!("unexpected recovery: {request:?}")
                }
                RuntimeEvent::Stopped => panic!("Claude startup failed"),
                _ => {}
            }
        }
        if turn < 2 {
            prompt(&commands, "restart").await;
        }
    }
    drop(commands);
    tokio::time::timeout(Duration::from_secs(10), runtime)
        .await
        .unwrap()
        .unwrap()
        .unwrap();
}

#[tokio::test]
async fn claude_startup_errors_are_not_reported_as_model_replacement() {
    for cause in [
        "authentication expired",
        "requested startup model is unavailable",
    ] {
        let root = tempfile::tempdir().unwrap();
        let script = dropped_model_harness(root.path());
        let source = std::fs::read_to_string(&script).unwrap().replace(
            "result = {'sessionId':'native','configOptions':options()}",
            &format!("error = {{'code':-32603,'message':{cause:?}}}"),
        );
        std::fs::write(&script, source).unwrap();
        let mut spec = launch(
            root.path(),
            script,
            AcceptedSessionConfig {
                model: Some("opus[1m]".into()),
                effort: None,
            },
        );
        spec.harness = HarnessKind::Claude;
        let (commands, requests) = mpsc::channel(8);
        let (events_tx, mut events) = mpsc::channel(64);
        prompt(&commands, "must-not-run").await;
        let error = tokio::time::timeout(Duration::from_secs(10), run(spec, requests, events_tx))
            .await
            .unwrap()
            .unwrap_err();
        assert!(format!("{error:#}").contains(cause), "{error:#}");
        while let Some(event) = events.recv().await {
            assert!(!matches!(
                event,
                RuntimeEvent::SessionConfigured { .. }
                    | RuntimeEvent::ElicitationRequested { .. }
                    | RuntimeEvent::PromptFinished { .. }
            ));
        }
    }
}

/// Codex reads its model out of the bridge environment at startup, so the pin
/// has to carry the value this session holds at *this* launch. A session that
/// accepts its model after the worker started -- which every session created
/// with an explicit model does -- resumed every later bridge on the profile
/// default while the supervisor spec was written once and never updated.
// Hard-won: 21f785d: A resumed Codex session reverted an accepted model to the profile default.
#[cfg(unix)]
#[tokio::test]
async fn a_codex_bridge_restart_starts_on_a_model_accepted_after_the_worker_did() {
    use crate::worker_runtime::AcpSupervisorSpec;

    let root = tempfile::tempdir().unwrap();
    let spec_path = root.path().join("acp-supervisor.json");
    let launches = root.path().join("launched-on.txt");
    let script = root.path().join("codex_like.py");
    std::fs::write(
        &script,
        r#"
import json, os, sys
spec = json.load(open(sys.argv[1]))
pinned = spec['environment'].get('CODEX_CONFIG')
with open(sys.argv[2], 'a') as log:
    log.write((json.loads(pinned)['model'] if pinned else 'unpinned') + '\n')
model = 'default'
def options():
    return [{'id':'model','name':'Model','category':'model','type':'select',
             'currentValue':model,
             'options':[{'value':x,'name':x} for x in ['default','chosen']]}]
for line in sys.stdin:
    request = json.loads(line)
    method, ident = request.get('method'), request.get('id')
    if ident is None: continue
    params = request.get('params', {})
    if method == 'initialize': result = {'protocolVersion':1}
    elif method in ('session/new','session/load'):
        result = {'sessionId':'native','configOptions':options(),
                  'modes':{'currentModeId':'agent',
                           'availableModes':[{'id':'agent','name':'Agent'}]}}
    elif method == 'session/set_config_option':
        model = params['value']
        result = {'configOptions':options()}
    elif method == 'session/prompt':
        if params['prompt'][0]['text'] == 'restart': os._exit(0)
        print(json.dumps({'jsonrpc':'2.0','method':'session/update','params':{'sessionId':'native','update':{'sessionUpdate':'agent_message_chunk','content':{'type':'text','text':'ok'}}}}), flush=True)
        result = {'stopReason':'end_turn'}
    else: result = {}
    print(json.dumps({'jsonrpc':'2.0','id':ident,'result':result}), flush=True)
"#,
    )
    .unwrap();
    AcpSupervisorSpec {
        command: "python3".into(),
        args: vec![script.to_string_lossy().into_owned()],
        environment: BTreeMap::new(),
        excluded_environment: Vec::new(),
        cwd: root.path().to_owned(),
        harness_lease: None,
        node_lease: None,
    }
    .write_spec(&spec_path)
    .unwrap();

    let mut spec = launch(
        root.path(),
        script.clone(),
        AcceptedSessionConfig::default(),
    );
    spec.harness = HarnessKind::Codex;
    spec.native_session_history = NativeSessionHistory::MayHaveHistory;
    spec.bridge_spec_path = Some(spec_path.clone());
    spec.args = vec![
        script.to_string_lossy().into_owned(),
        spec_path.to_string_lossy().into_owned(),
        launches.to_string_lossy().into_owned(),
    ];
    let (commands, requests) = mpsc::channel(8);
    let (events_tx, mut events) = mpsc::channel(64);
    let runtime = mj_core::runtime::spawn(run(spec, requests, events_tx));
    configured(&mut events).await;

    commands
        .send(CommandRequest::SetConfig {
            request_id: "choose".into(),
            key: "model".into(),
            value: "chosen".into(),
        })
        .await
        .unwrap();
    loop {
        match next(&mut events).await {
            RuntimeEvent::ConfigApplied { request_id, .. } if request_id == "choose" => break,
            RuntimeEvent::CommandRejected { message, .. } => panic!("{message}"),
            _ => {}
        }
    }

    prompt(&commands, "restart").await;
    configured(&mut events).await;
    drop(commands);
    tokio::time::timeout(Duration::from_secs(10), runtime)
        .await
        .unwrap()
        .unwrap()
        .unwrap();

    assert_eq!(
        std::fs::read_to_string(&launches).unwrap(),
        "unpinned\nchosen\n",
        "the replacement bridge must start on the accepted model"
    );
}

/// A harness shaped like claude-agent-acp 0.81.0: it advertises short model
/// values with display names, and resolves a full model id sent to
/// `session/set_config_option` to the advertised value that runs it, the way
/// the bridge's `resolveModelPreference` does. Its fuzzy last resort places
/// text it cannot resolve on the catch-all `default` entry, as R4 saw for
/// `not-a-model` (the title became "default · high"). Anything else is
/// refused with the bridge's own error text. Every requested value is
/// appended to `claude_alias.log`.
fn claude_alias_harness(root: &std::path::Path) -> PathBuf {
    let script = root.join("claude_alias.py");
    std::fs::write(
        &script,
        r#"
import json, os, sys
log = os.path.join(os.path.dirname(os.path.abspath(__file__)), 'claude_alias.log')
model = 'default'
choices = [('default','Default (recommended)'),('opus[1m]','Opus 5.5 (1M context)'),('sonnet','Sonnet 5')]
resolved = {'claude-opus-5-5':'opus[1m]','claude-opus-5-5[1m]':'opus[1m]','claude-sonnet-5':'sonnet',
            'not-a-model':'default'}
def options():
    return [{'id':'model','name':'Model','category':'model','type':'select',
       'currentValue':model,'options':[{'value':v,'name':n} for v,n in choices]}]
for line in sys.stdin:
    request = json.loads(line)
    method, ident = request.get('method'), request.get('id')
    if ident is None: continue
    params = request.get('params', {})
    error = None
    if method == 'initialize': result = {'protocolVersion':1}
    elif method in ('session/new','session/load','session/resume'):
        result = {'sessionId':'native','configOptions':options(),
                  'modes':{'currentModeId':'default','availableModes':[
                      {'id':'default','name':'Default'},{'id':'auto','name':'Auto'}]}}
    elif method == 'session/set_config_option':
        value = params['value']
        with open(log, 'a') as output:
            output.write(value + '\n')
        value = resolved.get(value, value)
        if value in [v for v,_ in choices]:
            model = value
            result = {'configOptions':options()}
        else:
            result = None
            error = {'code':-32603,'message':'Invalid value for config option model: ' + params['value']}
    else: result = {}
    reply = {'jsonrpc':'2.0','id':ident}
    reply['error' if error else 'result'] = error or result
    print(json.dumps(reply), flush=True)
"#,
    )
    .unwrap();
    script
}

async fn set_model_outcome(
    commands: &mpsc::Sender<CommandRequest>,
    events: &mut mpsc::Receiver<RuntimeEvent>,
    value: &str,
) -> Result<(String, Vec<SessionConfigOption>), String> {
    commands
        .send(CommandRequest::SetConfig {
            request_id: format!("model-{value}"),
            key: "model".into(),
            value: value.into(),
        })
        .await
        .unwrap();
    loop {
        match next(events).await {
            RuntimeEvent::ConfigApplied {
                value,
                config_options,
                ..
            } => return Ok((value, config_options)),
            RuntimeEvent::CommandRejected { message, .. } => return Err(message),
            RuntimeEvent::Stopped => panic!("the session must survive a selector change"),
            _ => {}
        }
    }
}

// Hard-won: bc7495e: Claude rejected a valid full model id and gave no useful accepted values.
#[tokio::test]
async fn claude_model_accepts_full_model_ids_and_display_names_and_lists_values_on_refusal() {
    let root = tempfile::tempdir().unwrap();
    let mut spec = launch(
        root.path(),
        claude_alias_harness(root.path()),
        AcceptedSessionConfig {
            model: Some("claude-opus-5-5".into()),
            effort: None,
        },
    );
    spec.harness = HarnessKind::Claude;
    let accepted = spec.accepted_config.clone();
    let (commands, requests) = mpsc::channel(8);
    let (events_tx, mut events) = mpsc::channel(64);
    let runtime = mj_core::runtime::spawn(run(spec, requests, events_tx));
    let journal = root.path().join("relay");
    let mut relay =
        DurableRelay::open(&journal, "0123456789abcdef0123456789abcdef", "test").unwrap();
    let mut ready = false;
    loop {
        match next(&mut events).await {
            RuntimeEvent::SessionConfigured { .. } => ready = true,
            RuntimeEvent::ConfigApplied {
                request_id,
                key,
                value,
                config_options,
            } if request_id.is_empty() => {
                assert!(
                    ready,
                    "normalization must not publish readiness before startup completes"
                );
                assert_eq!((key.as_str(), value.as_str()), ("model", "opus[1m]"));
                relay
                    .record_observation(RelayObservation::SessionConfigured { config_options })
                    .unwrap();
                relay
                    .record_observation(RelayObservation::ConfigurationUpdated { key, value })
                    .unwrap();
                break;
            }
            RuntimeEvent::Stopped => panic!("restoring a full model ID must stay usable"),
            _ => {}
        }
    }
    assert_eq!(accepted.lock().unwrap().model.as_deref(), Some("opus[1m]"));
    drop(relay);
    let relay = DurableRelay::open(&journal, "0123456789abcdef0123456789abcdef", "test").unwrap();
    let state = relay.operational_state();
    assert_eq!(
        AcceptedSessionConfig::from_configuration(&state.config, &state.config_options)
            .model
            .as_deref(),
        Some("opus[1m]")
    );
    drop(relay);

    // I1-3: the id commit 44957c9f says can be selected.
    let (value, options) = set_model_outcome(&commands, &mut events, "claude-opus-5-5")
        .await
        .expect("the bridge resolves a full model id");
    assert_eq!(value, "opus[1m]", "the applied value is the advertised one");
    assert_eq!(reported(&options, "model"), "opus[1m]");
    assert_eq!(
        accepted.lock().unwrap().model.as_deref(),
        Some("opus[1m]"),
        "restarts replay the advertised value, not the alias"
    );

    // The display name the picker shows selects its value.
    let (value, _) = set_model_outcome(&commands, &mut events, "sonnet 5")
        .await
        .expect("a display name selects its value");
    assert_eq!(value, "sonnet");

    let refusal = set_model_outcome(&commands, &mut events, "gpt-9")
        .await
        .expect_err("an unknown model is refused");
    assert!(
        refusal.contains("\"default\"")
            && refusal.contains("\"opus[1m]\"")
            && refusal.contains("\"sonnet\""),
        "the refusal lists the accepted values: {refusal}"
    );

    drop(commands);
    tokio::time::timeout(Duration::from_secs(10), runtime)
        .await
        .unwrap()
        .unwrap()
        .unwrap();
}

/// R4-1: `/model not-a-model` answered "model set to not-a-model" and the
/// session silently ran the default model, because the bridge places text it
/// cannot resolve on `default`. The value is refused as before bc7495e4 and
/// the model the session had stays selected; full ids still resolve.
// Hard-won: 9fb470e: The worker reported a Claude model selection that the bridge silently placed on its default.
#[tokio::test]
async fn a_claude_model_the_bridge_cannot_place_is_refused_and_the_model_kept() {
    let root = tempfile::tempdir().unwrap();
    let mut spec = launch(
        root.path(),
        claude_alias_harness(root.path()),
        AcceptedSessionConfig::default(),
    );
    spec.harness = HarnessKind::Claude;
    let accepted = spec.accepted_config.clone();
    let (commands, requests) = mpsc::channel(8);
    let (events_tx, mut events) = mpsc::channel(64);
    let runtime = mj_core::runtime::spawn(run(spec, requests, events_tx));
    configured(&mut events).await;

    let (value, _) = set_model_outcome(&commands, &mut events, "claude-opus-5-5")
        .await
        .expect("the bridge resolves a full model id");
    assert_eq!(value, "opus[1m]");

    let refusal = set_model_outcome(&commands, &mut events, "not-a-model")
        .await
        .expect_err("a value the bridge can only place on its default is refused");
    assert!(
        refusal.contains("\"not-a-model\" is not an available model value")
            && refusal.contains("\"opus[1m]\""),
        "{refusal}"
    );
    assert_eq!(
        accepted.lock().unwrap().model.as_deref(),
        Some("opus[1m]"),
        "restarts keep replaying the model the session had"
    );
    let requested = std::fs::read_to_string(root.path().join("claude_alias.log")).unwrap();
    assert_eq!(
        requested.lines().collect::<Vec<_>>(),
        ["claude-opus-5-5", "not-a-model", "opus[1m]"],
        "the previous model is selected again on the bridge"
    );

    // Asking for the default by name is still a model change.
    let (value, _) = set_model_outcome(&commands, &mut events, "default")
        .await
        .expect("the default is a listed value");
    assert_eq!(value, "default");

    drop(commands);
    tokio::time::timeout(Duration::from_secs(10), runtime)
        .await
        .unwrap()
        .unwrap()
        .unwrap();
}

#[tokio::test]
async fn an_unlisted_value_is_refused_with_the_accepted_values() {
    let root = tempfile::tempdir().unwrap();
    let spec = launch(
        root.path(),
        stale_answer_harness(root.path()),
        AcceptedSessionConfig::default(),
    );
    let (commands, requests) = mpsc::channel(8);
    let (events_tx, mut events) = mpsc::channel(64);
    let runtime = mj_core::runtime::spawn(run(spec, requests, events_tx));
    configured(&mut events).await;
    let refusal = set_model_outcome(&commands, &mut events, "claude-opus-5-5")
        .await
        .expect_err("harnesses without id resolution only take listed values");
    assert!(
        refusal.contains("\"default\"") && refusal.contains("\"chosen\""),
        "{refusal}"
    );
    drop(commands);
    tokio::time::timeout(Duration::from_secs(10), runtime)
        .await
        .unwrap()
        .unwrap()
        .unwrap();
}

/// A harness shaped like claude-agent-acp 0.81.0 around Auto mode, for a
/// session whose recorded native session is gone. `session/load` reports the
/// session missing, so the worker opens a new one (R7-5). On `session/new`
/// Claude Code starts on the model the request names, but the adapter reports
/// its default model until one is selected (`getAvailableModels` reads only the
/// environment, settings and a resumed transcript). A request for Auto is then
/// judged against the reported model: the adapter maps it to Accept edits with
/// its notice when that model has no Auto mode (`SessionModeManager.selectMode`),
/// and otherwise passes it to Claude Code, which refuses it for haiku. A model
/// change away from Auto mode does the same mapping (`reconcileForModel`).
/// With `refuse_auto` set, every request for Auto is refused.
fn claude_auto_mode_harness(root: &std::path::Path, refuse_auto: bool) -> PathBuf {
    claude_mode_harness(root, refuse_auto, false)
}

fn claude_mode_harness(root: &std::path::Path, refuse_auto: bool, resume_plan: bool) -> PathBuf {
    let script = root.join("claude_auto_mode.py");
    std::fs::write(
        &script,
        r#"
import json, sys
REFUSE_AUTO = __REFUSE_AUTO__
RESUME_PLAN = __RESUME_PLAN__
NO_AUTO = ['haiku']
session, running, model, mode = 'replacement', 'default', 'default', 'default'
NOTICE = '**Auto mode unavailable:** the selected model does not support Auto mode; using Accept edits instead.'
def options():
    return [
      {'id':'mode','name':'Mode','category':'mode','type':'select','currentValue':mode,
       'options':[{'value':x,'name':x} for x in ['default','acceptEdits','plan','auto']]},
      {'id':'model','name':'Model','category':'model','type':'select','currentValue':model,
       'options':[{'value':x,'name':x} for x in ['default','sonnet','haiku']]}]
def modes():
    return {'currentModeId':mode,'availableModes':[
        {'id':x,'name':x} for x in ['default','acceptEdits','plan','auto']]}
def notify(update):
    print(json.dumps({'jsonrpc':'2.0','method':'session/update',
                      'params':{'sessionId':session,'update':update}}), flush=True)
def fall_back_from_auto():
    global mode
    mode = 'acceptEdits'
    notify({'sessionUpdate':'current_mode_update','currentModeId':mode})
    notify({'sessionUpdate':'agent_message_chunk','content':{'type':'text','text':NOTICE}})
for line in sys.stdin:
    request = json.loads(line)
    method, ident = request.get('method'), request.get('id')
    if ident is None: continue
    params, error, result = request.get('params', {}), None, {}
    if method == 'initialize':
        result = {'protocolVersion':1,'agentCapabilities':{'loadSession':True}}
    elif method == 'session/load':
        if RESUME_PLAN:
            model = running = 'sonnet'
            mode = 'plan'
            result = {'configOptions':options(),'modes':modes()}
        else:
            error = {'code':-32002,'message':'Resource not found: ' + params['sessionId'],
                     'data':{'uri':params['sessionId']}}
    elif method == 'session/new':
        running = params.get('_meta',{}).get('claudeCode',{}).get('options',{}).get('model') or 'default'
        model, mode = 'default', 'default'
        result = {'sessionId':session,'configOptions':options(),'modes':modes()}
    elif method == 'session/set_config_option':
        key, value = params['configId'], params['value']
        if key == 'mode' and value == 'auto' and REFUSE_AUTO:
            error = {'code':-32603,'message':'Internal error',
                     'data':{'details':'Cannot set permission mode to auto: this bridge refuses it'}}
        elif key == 'mode' and value == 'auto' and model in NO_AUTO:
            fall_back_from_auto()
        elif key == 'mode' and value == 'auto' and running in NO_AUTO:
            error = {'code':-32603,'message':'Internal error',
                     'data':{'details':'Cannot set permission mode to auto: auto mode unavailable for this model'}}
        elif key == 'mode':
            mode = value
        elif key == 'model':
            model = running = value
            if mode == 'auto' and value in NO_AUTO:
                fall_back_from_auto()
        else: raise AssertionError(key)
        if error is None:
            result = {'configOptions':options()}
    elif method == 'session/prompt':
        notify({'sessionUpdate':'agent_message_chunk','content':{'type':'text','text':'ok'}})
        result = {'stopReason':'end_turn'}
    reply = {'jsonrpc':'2.0','id':ident}
    reply['error' if error else 'result'] = error or result
    print(json.dumps(reply), flush=True)
"#
        .replace(
            "__REFUSE_AUTO__",
            if refuse_auto { "True" } else { "False" },
        ).replace("__RESUME_PLAN__", if resume_plan { "True" } else { "False" }),
    )
    .unwrap();
    script
}

/// What a Claude session whose native session is gone reports while it
/// resumes on haiku: every warning, the mode it settled in, and whether the
/// queued prompt was answered.
struct HaikuFallbackResume {
    warnings: Vec<String>,
    mode: Option<String>,
    answered: bool,
}

async fn resume_a_missing_haiku_session(refuse_auto: bool) -> HaikuFallbackResume {
    resume_haiku_then_switch(refuse_auto, false).await
}

async fn resume_haiku_then_switch(refuse_auto: bool, switch_model: bool) -> HaikuFallbackResume {
    let root = tempfile::tempdir().unwrap();
    let mut spec = launch(
        root.path(),
        claude_auto_mode_harness(root.path(), refuse_auto),
        AcceptedSessionConfig {
            model: Some("haiku".into()),
            effort: None,
        },
    );
    spec.harness = HarnessKind::Claude;
    spec.resume_session = Some("missing-session".into());
    spec.native_session_history = NativeSessionHistory::LoadBeforeReplace;
    let (commands, requests) = mpsc::channel(8);
    let (events_tx, mut events) = mpsc::channel(64);
    prompt(&commands, "queued-before-startup").await;
    let runtime = mj_core::runtime::spawn(run(spec, requests, events_tx));
    let mut resumed = HaikuFallbackResume {
        warnings: Vec::new(),
        mode: None,
        answered: false,
    };
    loop {
        match next(&mut events).await {
            RuntimeEvent::Warning { message } => resumed.warnings.push(message),
            RuntimeEvent::SessionModesConfigured { modes } => {
                resumed.mode = modes.map(|modes| modes.current_mode_id.to_string());
            }
            RuntimeEvent::PromptFinished { stop_reason, .. } => {
                resumed.answered = stop_reason == "EndTurn";
                break;
            }
            RuntimeEvent::Stopped => break,
            _ => {}
        }
    }
    if switch_model {
        assert_eq!(
            resumed.mode.as_deref(),
            Some(if refuse_auto {
                "default"
            } else {
                "acceptEdits"
            })
        );
        commands
            .send(CommandRequest::SetConfig {
                request_id: "switch-to-sonnet".into(),
                key: "model".into(),
                value: "sonnet".into(),
            })
            .await
            .unwrap();
        loop {
            match next(&mut events).await {
                RuntimeEvent::ConfigApplied { config_options, .. } => {
                    resumed.mode = surface::config_current_value(&config_options, "mode");
                    break;
                }
                RuntimeEvent::CommandRejected { message, .. } => panic!("{message}"),
                RuntimeEvent::Warning { message } => resumed.warnings.push(message),
                RuntimeEvent::Stopped => panic!("the model change ended the session"),
                _ => {}
            }
        }
    }
    drop(commands);
    tokio::time::timeout(Duration::from_secs(10), runtime)
        .await
        .unwrap()
        .unwrap()
        .unwrap();
    resumed
}

// Hard-won: aaa4c484: a model switch left the Auto fallback (acceptEdits) in place
#[tokio::test]
async fn switching_from_haiku_to_sonnet_reasserts_guardian_auto_mode() {
    let resumed = resume_haiku_then_switch(false, true).await;
    assert_eq!(resumed.mode.as_deref(), Some("auto"));
}

/// A bridge that refuses Auto keeps its own mode after a model change too:
/// the reassertion warns again instead of ending the session.
// Hard-won: 60f44f8: reasserting a refused policy mode after a model change ended the session
#[tokio::test]
async fn a_model_change_keeps_a_session_whose_bridge_refuses_the_policy_mode() {
    let resumed = resume_haiku_then_switch(true, true).await;
    assert_eq!(resumed.mode.as_deref(), Some("default"));
    let refusals = resumed
        .warnings
        .iter()
        .filter(|warning| warning.contains("this bridge refuses it"))
        .count();
    assert_eq!(refusals, 2, "{:?}", resumed.warnings);
}

/// R8-2: a never-prompted Claude session on haiku could not be resumed. Its
/// new native session was asked for Auto while the adapter still described
/// its default model, so the adapter passed Auto on and Claude Code refused it
/// for haiku; the worker exited on every retry. Selecting the model first lets
/// the adapter apply its own Accept edits fallback, as it does on load.
// Hard-won: e794b25: Never-prompted Haiku sessions entered a permanent retry loop when the bridge refused Auto.
#[tokio::test]
async fn a_new_haiku_session_takes_the_adapters_auto_fallback_instead_of_failing() {
    let resumed = resume_a_missing_haiku_session(false).await;
    assert!(
        resumed.answered,
        "the resumed session must take its queued prompt: {:?}",
        resumed.warnings
    );
    assert_eq!(resumed.mode.as_deref(), Some("acceptEdits"));
    assert!(
        !resumed
            .warnings
            .iter()
            .any(|warning| warning.contains("refused")),
        "{:?}",
        resumed.warnings
    );
}

/// R8-2: when the harness refuses the policy's mode for a new session, the
/// session keeps the harness's own mode and says so once, rather than the
/// worker exiting and the session staying suspended.
// Hard-won: e794b25: A refused mode change stopped session startup instead of retaining the harness default.
#[tokio::test]
async fn a_mode_the_harness_refuses_for_a_new_session_leaves_its_default_mode_and_one_warning() {
    let resumed = resume_a_missing_haiku_session(true).await;
    assert!(
        resumed.answered,
        "the session must keep serving: {:?}",
        resumed.warnings
    );
    assert_eq!(resumed.mode.as_deref(), Some("default"));
    let refusals = resumed
        .warnings
        .iter()
        .filter(|warning| warning.contains("auto"))
        .collect::<Vec<_>>();
    assert_eq!(refusals.len(), 1, "{:?}", resumed.warnings);
    assert!(
        refusals[0].contains("Cannot set permission mode to auto: this bridge refuses it")
            && refusals[0].contains("default"),
        "{}",
        refusals[0]
    );
}

#[tokio::test]
async fn resume_and_context_restore_preserve_only_active_plan_under_guardian() {
    // A bridge that offers Plan only on its `mode` selector saves it among
    // the selectors, not as the context's mode. A bridge that refuses Auto
    // would leave a restored bypassPermissions behind; the session takes
    // Claude's default mode instead.
    let selector = |value: &str| vec![("mode".to_owned(), value.to_owned())];
    for (resume_plan, saved_mode, saved_selectors, refuse_auto, expected) in [
        (true, None, vec![], false, "plan"),
        (false, Some("plan"), vec![], false, "plan"),
        (false, None, selector("plan"), false, "plan"),
        (false, Some("acceptEdits"), vec![], false, "auto"),
        (false, None, selector("bypassPermissions"), true, "default"),
    ] {
        let root = tempfile::tempdir().unwrap();
        let mut spec = launch(
            root.path(),
            claude_mode_harness(root.path(), refuse_auto, resume_plan),
            AcceptedSessionConfig {
                model: Some("sonnet".into()),
                effort: None,
            },
        );
        spec.harness = HarnessKind::Claude;
        if resume_plan {
            spec.resume_session = Some("native-plan".into());
        }
        if saved_mode.is_some() || !saved_selectors.is_empty() {
            spec.context_restore = Some(ContextReset {
                request_id: "restore".into(),
                selectors: saved_selectors,
                mode: saved_mode.map(Into::into),
            });
        }
        let (commands, requests) = mpsc::channel(8);
        let (events_tx, mut events) = mpsc::channel(64);
        let runtime = mj_core::runtime::spawn(run(spec, requests, events_tx));
        loop {
            if let RuntimeEvent::SessionConfigured { config_options } = next(&mut events).await {
                assert_eq!(
                    surface::config_current_value(&config_options, "mode").as_deref(),
                    Some(expected)
                );
                break;
            }
        }
        drop(commands);
        tokio::time::timeout(Duration::from_secs(10), runtime)
            .await
            .unwrap()
            .unwrap()
            .unwrap();
    }
}

// Hard-won: ba25f84: adoption hid a model-recovery form still owned by the command loop.
#[cfg(unix)]
#[tokio::test]
async fn worker_owned_model_recovery_survives_adoption_until_answer_or_bridge_exit() {
    for answer in [true, false] {
        let root = tempfile::tempdir().unwrap();
        let mut relay =
            DurableRelay::open(root.path().join("relay"), "model-recovery-cut", "test").unwrap();
        let mut spec = launch(
            root.path(),
            dropped_model_harness(root.path()),
            AcceptedSessionConfig {
                model: Some("withdrawn-model".into()),
                effort: None,
            },
        );
        spec.operator_away = relay.operator_away.clone();
        spec.operator_away.set(mj_core::state::OperatorPresence {
            away: true,
            revision: 1,
        });
        let saved = spec.accepted_config.clone();
        let (commands, requests) = mpsc::channel(8);
        let (events_tx, mut events) = mpsc::channel(64);
        let runtime = mj_core::runtime::spawn(run(spec, requests, events_tx));
        let request = recovery_question(&mut events).await;
        relay
            .record_observation(RelayObservation::ElicitationRequested {
                request: request.clone(),
            })
            .unwrap();
        let cut = relay.live_session_baseline().unwrap();
        assert_eq!(cut.questions, vec![request.clone()]);
        let adopted =
            mj_transcript::projection::materialized_session_from_live_baseline(&cut).unwrap();
        assert_eq!(adopted.pending_elicitations, vec![request.clone()]);
        if answer {
            answer_recovery(
                &commands,
                &request.id,
                ElicitationResponse::Accept {
                    content: BTreeMap::from([(
                        "model".into(),
                        ElicitationValue::String("chosen".into()),
                    )]),
                },
            )
            .await;
            assert_eq!(saved.lock().unwrap().model.as_deref(), Some("chosen"));
            // The owner retires it before its resolved event needs replaying.
            assert!(relay.live_session_baseline().unwrap().questions.is_empty());
        }
        drop(commands);
        let drain = mj_core::runtime::spawn(async move { while events.recv().await.is_some() {} });
        let (runtime_result, drain_result) = tokio::join!(runtime, drain);
        runtime_result.unwrap().unwrap();
        drain_result.unwrap();
        assert!(relay.live_session_baseline().unwrap().questions.is_empty());
    }
}

#[tokio::test]
async fn antigravity_unoffered_auto_selects_protective_mode_or_reports_failure() {
    for (offer_default, discovery) in [(true, false), (false, false), (false, true)] {
        let root = tempfile::tempdir().unwrap();
        let script = root.path().join("modes.py");
        std::fs::write(&script, r#"
import json, sys
modes = ['default', 'accept-edits', 'plan'] if sys.argv[1] == 'yes' else ['accept-edits', 'plan']
for line in sys.stdin:
    req = json.loads(line)
    if 'id' not in req: continue
    method = req.get('method')
    result = {}
    if method == 'initialize': result = {'protocolVersion': 1}
    elif method == 'session/new':
        result = {'sessionId':'native', 'modes':{'currentModeId':modes[0], 'availableModes':[{'id':m,'name':m} for m in modes]}}
    elif method == 'session/set_mode': assert req['params']['modeId'] == 'default'
    print(json.dumps({'jsonrpc':'2.0','id':req['id'],'result':result}), flush=True)
"#).unwrap();
        let mut spec = launch(root.path(), script, AcceptedSessionConfig::default());
        spec.harness = HarnessKind::Antigravity;
        spec.environment.insert(
            "MJ_ANTIGRAVITY_HOME".into(),
            root.path().to_string_lossy().into_owned(),
        );
        spec.resume_session = None;
        spec.discovery = discovery;
        spec.args
            .push(if offer_default { "yes" } else { "no" }.into());
        let (commands, requests) = mpsc::channel(8);
        let (tx, mut events) = mpsc::channel(64);
        let runtime = mj_core::runtime::spawn(run(spec, requests, tx));
        let mut warning = None;
        let mut fault = None;
        let mut mode = None;
        loop {
            match next(&mut events).await {
                RuntimeEvent::Warning { message } => warning = Some(message),
                RuntimeEvent::SessionFault { message } => fault = Some(message),
                RuntimeEvent::SessionModesConfigured { modes } => {
                    mode = modes.map(|m| m.current_mode_id.to_string());
                    if offer_default {
                        break;
                    }
                }
                RuntimeEvent::SessionConfigured { .. } if discovery => break,
                RuntimeEvent::Stopped => break,
                _ => {}
            }
        }
        if offer_default {
            assert_eq!(
                mode.as_deref(),
                Some("default"),
                "fault: {fault:?}, warning: {warning:?}"
            );
            let warning = warning.expect("fallback notice");
            assert!(
                warning.contains("auto")
                    && warning.contains("default")
                    && warning.contains("does not offer"),
                "{warning}"
            );
        } else if discovery {
            assert!(fault.is_none());
        } else {
            assert!(
                fault
                    .expect("visible failure")
                    .contains("does not offer the auto mode")
            );
        }
        drop(commands);
        let result = tokio::time::timeout(Duration::from_secs(10), runtime)
            .await
            .unwrap()
            .unwrap();
        assert_eq!(result.is_ok(), offer_default || discovery);
    }
}
