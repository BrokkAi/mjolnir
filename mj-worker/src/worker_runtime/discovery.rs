//! A short-lived harness that discovers configuration without a prompt.

use std::sync::{Arc, Mutex};
use std::time::Duration;

use crate::acp::{self, AcceptedSessionConfig, CommandRequest, LaunchSpec, RuntimeEvent};
use crate::relay::NativeSessionHistory;
use anyhow::{Context, Result};
use mj_core::config::{ExecutionPolicy, HarnessKind};
use mj_core::worker_launch::{ProfileConfig, ProfileProbeSpec};
use std::path::Path;
use tokio::sync::mpsc;

use super::AcpSupervisorSpec;

pub async fn discover_profile_config(spec: ProfileProbeSpec) -> Result<ProfileConfig> {
    let policy = ExecutionPolicy::ConfiguredApprovals;
    // Discovery probes a fresh target before any session launch exists. Resolve
    // the account's login environment first so nvm/Homebrew Node installations
    // and the cache root (`HOME` or `XDG_CACHE_HOME`) are visible to the
    // system-or-managed Node decision.
    let mut environment =
        mj_harness_install::login_environment::with_overrides(&spec.environment).await?;
    let managed_node = if spec.harness_runtime.may_install()
        && super::harness_launch::needs_node_runtime(spec.harness, &environment).await?
    {
        super::harness::ensure_node_runtime_for(spec.harness, &mut environment)
            .await
            .with_context(|| {
                format!(
                    "prepare Node.js for {} discovery",
                    spec.harness.display_name()
                )
            })?
    } else {
        None
    };
    // The probe runs from a staged copy of the profile, like a session, and
    // starts the harness a local session would.
    spec.harness
        .configure_home_environment(&spec.profile_home, &mut environment);
    let (built_in_command, built_in_args) =
        mj_core::harness_runtime::fallback_launch(spec.harness, policy);
    let located = super::harness::locate(
        spec.harness_runtime,
        spec.harness,
        policy,
        Path::new(&built_in_command),
        &built_in_args,
        &environment,
    )
    .await?;
    let lease_path = located
        .managed
        .as_ref()
        .and_then(|managed| managed.lease_path.clone());
    let (command, args, managed_environment) = (located.command, located.args, located.environment);
    let managed = located.managed;
    environment.extend(managed_environment);
    let mut session_environment = environment.clone();
    super::exclude_from_harness_environment(
        spec.harness,
        &spec.excluded_environment,
        &session_environment,
        &mut environment,
    );
    for name in &spec.excluded_environment {
        session_environment.remove(name);
    }
    let supervisor = spec.cwd.join("acp-supervisor.json");
    let mut prepared = super::harness_launch::PreparedHarnessLaunch {
        spec: AcpSupervisorSpec {
            command,
            args,
            environment: environment.clone(),
            excluded_environment: spec.excluded_environment.clone(),
            cwd: spec.cwd.clone(),
            harness_lease: lease_path,
            node_lease: managed_node
                .as_ref()
                .and_then(|node| node.lease_path().map(Path::to_path_buf)),
        },
        environment: environment.clone(),
        managed,
        managed_node,
    };
    let _setup = freeze_discovery_entrypoints(&mut prepared, &mut session_environment).await?;
    prepared.spec.write_spec(&supervisor)?;
    let launch = LaunchSpec {
        operator_away: Default::default(),
        imported_logins: None,
        login_identity: Default::default(),
        subagent_policy: mj_core::subagent::SubagentPolicy::Native,
        managed_subagent: false,
        instruction_role: None,
        subagent_mcp_socket: None,
        util_mcp_socket: None,
        clear_context_request: None,
        context_restore: None,
        goal_recovery: Default::default(),
        command: std::env::current_exe()?,
        args: vec![
            "--login-environment-ready".into(),
            "worker".into(),
            "acp-supervisor".into(),
            "--spec".into(),
            supervisor.to_string_lossy().into_owned(),
        ],
        environment: session_environment,
        // mcode needs its instruction-file argument on the supervised CLI.
        bridge_spec_path: (spec.harness == HarnessKind::Mcode).then_some(supervisor.clone()),
        cwd: spec.cwd,
        additional_directories: vec![],
        project_memory: None,
        extra_mcp_servers: vec![],
        resume_session: None,
        native_session_history: NativeSessionHistory::LoadBeforeReplace,
        accepted_config: Arc::new(Mutex::new(AcceptedSessionConfig::default())),
        initial_model: None,
        harness: spec.harness,
        execution_policy: policy,
        discovery: true,
        approval_choices: Default::default(),
        acp_activity: Default::default(),
        step_clock: Default::default(),
        tools_in_flight: Default::default(),
        terminal_owner: None,
        turn_context: Default::default(),
        verdict: None,
        stall_policy: None,
    };
    let result = probe(launch, spec.model).await;
    // The installation leases last until the probe's harness has stopped.
    drop(prepared);
    result
}

async fn freeze_discovery_entrypoints(
    prepared: &mut super::harness_launch::PreparedHarnessLaunch,
    session_environment: &mut std::collections::BTreeMap<String, String>,
) -> Result<tempfile::TempDir> {
    let setup = tempfile::tempdir_in(&prepared.spec.cwd)?;
    let before = prepared.spec.environment.clone();
    let setup = super::harness_launch::freeze_node_entrypoints(setup, prepared).await?;
    for (name, value) in &prepared.spec.environment {
        if before.get(name) != Some(value) {
            session_environment.insert(name.clone(), value.clone());
        }
    }
    Ok(setup)
}

async fn probe(launch: LaunchSpec, model: Option<String>) -> Result<ProfileConfig> {
    probe_with_close_timeout(launch, model, Duration::from_secs(15)).await
}

async fn probe_with_close_timeout(
    launch: LaunchSpec,
    model: Option<String>,
    close_timeout: Duration,
) -> Result<ProfileConfig> {
    let harness = launch.harness;
    let (commands, requests) = mpsc::channel(8);
    let (events, mut updates) = mpsc::channel(128);
    let shutdown = tokio_util::sync::CancellationToken::new();
    let mut task = mj_core::runtime::spawn(acp::run_with_shutdown(
        launch,
        requests,
        events,
        shutdown.clone(),
    ));
    let discovery = tokio::time::timeout(Duration::from_secs(240), async {
        let mut warning = String::new();
        let mut fault = String::new();
        let mut initial_models = None;
        loop {
            let Some(event) = updates.recv().await else {
                return DiscoveryOutcome::HarnessStopped { warning, fault };
            };
            match event {
                RuntimeEvent::SessionConfigured { config_options } if initial_models.is_none() => {
                    let models = acp::session_config_choices(&config_options, "model");
                    // An advertised value is probed as given: the daemon
                    // passes values it already resolved. Any other request
                    // resolves as sub-agent spawning resolves it, so a name or
                    // family reports the efforts of the model it runs.
                    if let Some(value) = model.as_deref().and_then(|model| {
                        models
                            .iter()
                            .find(|choice| choice.value == model)
                            .map(|choice| choice.value.clone())
                            .or_else(|| {
                                mj_core::model_catalog::resolve(&models, model)
                                    .map(|offer| offer.value)
                            })
                    }) {
                        initial_models = Some(models);
                        let sent = commands
                            .send(CommandRequest::SetConfig {
                                request_id: "discover-model".into(),
                                key: "model".into(),
                                value,
                            })
                            .await;
                        if sent.is_err() {
                            return DiscoveryOutcome::HarnessStopped { warning, fault };
                        }
                    } else {
                        return DiscoveryOutcome::Ready(discovered(
                            harness,
                            config_options,
                            models,
                        ));
                    }
                }
                RuntimeEvent::ConfigApplied {
                    request_id,
                    config_options,
                    ..
                } if request_id == "discover-model" => {
                    return DiscoveryOutcome::Ready(discovered(
                        harness,
                        config_options,
                        initial_models.take().unwrap_or_default(),
                    ));
                }
                RuntimeEvent::CommandRejected { message, .. }
                | RuntimeEvent::CommandInterrupted { message, .. } => {
                    return DiscoveryOutcome::Failed(anyhow::anyhow!(
                        "discover model configuration: {message}"
                    ));
                }
                RuntimeEvent::Warning { message } => warning = message,
                RuntimeEvent::SessionFault { message } => fault = message,
                RuntimeEvent::Stopped => {
                    return DiscoveryOutcome::HarnessStopped { warning, fault };
                }
                _ => {}
            }
        }
    })
    .await
    .unwrap_or_else(|_| DiscoveryOutcome::Failed(anyhow::anyhow!("profile discovery timed out")));
    // Keep draining while the runtime shuts down; it can emit more than one
    // channel's worth of final events. The supervisor owns process cleanup.
    let cleanup = async {
        let close = commands.send(CommandRequest::Close {
            request_id: "discovery-close".into(),
        });
        tokio::pin!(close);
        let mut sent = false;
        loop {
            tokio::select! {
                _ = &mut close, if !sent => sent = true,
                result = &mut task => return result.context("discovery task panicked")?,
                event = updates.recv() => if event.is_none() { return (&mut task).await.context("discovery task panicked")?; },
            }
        }
    };
    let cleanup = match tokio::time::timeout(close_timeout, cleanup).await {
        Ok(result) => CleanupResult::Runtime(result),
        Err(_) => CleanupResult::TimedOut({
            shutdown.cancel();
            // Closing the transport lets the supervisor terminate its process group.
            let stopped = async {
                loop {
                    tokio::select! {
                        result = &mut task => return result.context("discovery shutdown task panicked")?,
                        event = updates.recv() => if event.is_none() { return (&mut task).await.context("discovery shutdown task panicked")?; },
                    }
                }
            };
            match tokio::time::timeout(Duration::from_secs(10), stopped).await {
                Ok(Ok(())) => {
                    anyhow::anyhow!("profile discovery close timed out; harness terminated")
                }
                Ok(Err(error)) => error.context("terminate profile discovery after close timeout"),
                Err(_) => {
                    task.abort();
                    match task.await {
                        Ok(Err(error)) => {
                            tracing::error!(error = %format!("{error:#}"), "profile discovery failed during forced shutdown")
                        }
                        Err(error) if !error.is_cancelled() => {
                            tracing::error!(%error, "profile discovery task failed during forced shutdown")
                        }
                        _ => {}
                    }
                    anyhow::anyhow!("profile discovery forced shutdown timed out")
                }
            }
        }),
    };
    preserve_discovery(discovery, cleanup)
}

/// How the discovery conversation with the harness ended.
enum DiscoveryOutcome {
    Ready(ProfileConfig),
    Failed(anyhow::Error),
    /// The harness exited or closed its event stream first. The real cause
    /// is whatever the runtime task returned, so it is read from cleanup.
    HarnessStopped {
        warning: String,
        /// The runtime's report of its own failure. When cleanup returns the
        /// failure itself, this repeats it.
        fault: String,
    },
}

/// How shutting the harness down ended.
enum CleanupResult {
    /// The runtime task completed; an error is the harness's own failure.
    Runtime(Result<()>),
    /// The harness did not close in time and was terminated.
    TimedOut(anyhow::Error),
}

fn preserve_discovery(
    discovery: DiscoveryOutcome,
    cleanup: CleanupResult,
) -> Result<ProfileConfig> {
    let warn_cleanup = |discovery_succeeded: bool, error: &anyhow::Error| {
        tracing::warn!(discovery_succeeded, error = %format!("{error:#}"), "profile discovery cleanup failed");
    };
    match discovery {
        DiscoveryOutcome::Ready(config) => {
            if let CleanupResult::Runtime(Err(error)) | CleanupResult::TimedOut(error) = &cleanup {
                warn_cleanup(true, error);
            }
            Ok(config)
        }
        DiscoveryOutcome::Failed(error) => {
            if let CleanupResult::Runtime(Err(cleanup)) | CleanupResult::TimedOut(cleanup) =
                &cleanup
            {
                warn_cleanup(false, cleanup);
            }
            Err(error)
        }
        DiscoveryOutcome::HarnessStopped { warning, fault } => match cleanup {
            CleanupResult::Runtime(Err(cause)) => {
                // The bridge's raw stderr is for the log; the caller gets
                // the cause alone.
                tracing::warn!(error = %acp::worker_exit_reason(&cause), "profile discovery harness failed");
                let mut reason = acp::worker_exit_cause(&cause);
                if !warning.is_empty() && !reason.contains(&warning) {
                    reason = format!("{warning}: {reason}");
                }
                Err(anyhow::anyhow!("{reason}"))
            }
            cleanup => {
                if let CleanupResult::TimedOut(error) = &cleanup {
                    warn_cleanup(false, error);
                }
                let detail = if fault.is_empty() { warning } else { fault };
                if detail.is_empty() {
                    Err(anyhow::anyhow!(
                        "discovery harness stopped before reporting choices"
                    ))
                } else {
                    Err(anyhow::anyhow!(
                        "discovery harness stopped before reporting choices: {detail}"
                    ))
                }
            }
        },
    }
}

fn discovered(
    harness: mj_core::config::HarnessKind,
    options: Vec<agent_client_protocol::v1::schema::SessionConfigOption>,
    models: Vec<acp::SessionConfigChoice>,
) -> ProfileConfig {
    let facts =
        acp::AcpSessionFacts::from_operational(harness, &Default::default(), &options, None);
    ProfileConfig {
        model: facts.current_model().map(str::to_owned),
        models,
        efforts: acp::session_config_choices(&options, "effort"),
        observed_at: std::time::SystemTime::now()
            .duration_since(std::time::UNIX_EPOCH)
            .unwrap_or_default()
            .as_secs() as i64,
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    #[cfg(unix)]
    #[tokio::test]
    async fn discovery_freezes_node_and_provider_in_neutral_cwd() {
        use std::collections::BTreeMap;
        let root = tempfile::tempdir().unwrap();
        let bin = root.path().join("bin");
        std::fs::create_dir(&bin).unwrap();
        let entry = bin.join("dsh-acp");
        let provider = bin.join("provider");
        std::fs::write(&entry, "#!/usr/bin/env node\n").unwrap();
        std::fs::write(&provider, "#!/usr/bin/env node\n").unwrap();
        mj_core::test_hooks::install_fake_command(
            &bin,
            "node",
            "#!/bin/sh\n[ \"$PWD\" = / ] || exit 1\necho /opt/node/bin/node\n",
        );
        let environment = BTreeMap::from([
            ("PATH".into(), bin.display().to_string()),
            ("CODEX_PATH".into(), provider.display().to_string()),
        ]);
        let mut session_environment = environment.clone();
        let mut prepared = super::super::harness_launch::PreparedHarnessLaunch {
            spec: AcpSupervisorSpec {
                command: entry.clone(),
                args: Vec::new(),
                environment: environment.clone(),
                excluded_environment: Vec::new(),
                cwd: root.path().to_owned(),
                harness_lease: None,
                node_lease: None,
            },
            environment,
            managed: None,
            managed_node: None,
        };
        let setup = freeze_discovery_entrypoints(&mut prepared, &mut session_environment)
            .await
            .unwrap();
        assert_eq!(prepared.spec.command, Path::new("/opt/node/bin/node"));
        assert_eq!(prepared.spec.args, [entry.display().to_string()]);
        let frozen_provider = &prepared.spec.environment["CODEX_PATH"];
        assert_eq!(session_environment["CODEX_PATH"], *frozen_provider);
        assert!(Path::new(frozen_provider).starts_with(setup.path()));
        assert!(
            std::fs::read_to_string(frozen_provider)
                .unwrap()
                .contains("/opt/node/bin/node")
        );
    }

    #[test]
    fn discovery_cleanup_errors_do_not_replace_results() {
        let config = discovered(mj_core::config::HarnessKind::Kimi, vec![], vec![]);
        assert!(
            preserve_discovery(
                DiscoveryOutcome::Ready(config),
                CleanupResult::Runtime(Err(anyhow::anyhow!("cleanup failure")))
            )
            .is_ok()
        );
        let error = preserve_discovery(
            DiscoveryOutcome::Failed(anyhow::anyhow!("original discovery failure")),
            CleanupResult::Runtime(Err(anyhow::anyhow!("cleanup failure"))),
        )
        .unwrap_err();
        assert_eq!(error.to_string(), "original discovery failure");
    }

    fn test_launch(root: &Path, script: &Path) -> LaunchSpec {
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
            environment: Default::default(),
            cwd: root.to_owned(),
            additional_directories: vec![],
            project_memory: None,
            extra_mcp_servers: vec![],
            resume_session: None,
            native_session_history: NativeSessionHistory::LoadBeforeReplace,
            accepted_config: Arc::new(Mutex::new(AcceptedSessionConfig::default())),
            initial_model: None,
            harness: mj_core::config::HarnessKind::Kimi,
            execution_policy: ExecutionPolicy::ConfiguredApprovals,
            discovery: false,
            approval_choices: Default::default(),
            acp_activity: Default::default(),
            step_clock: Default::default(),
            tools_in_flight: Default::default(),
            terminal_owner: None,
            turn_context: Default::default(),
            verdict: None,
            stall_policy: None,
        }
    }

    // Hard-won: #1801: discovery replaced the bridge's startup error with
    // "discovery harness stopped before reporting choices".
    #[cfg(unix)]
    #[tokio::test]
    async fn discovery_reports_bridge_startup_cause_without_raw_stderr() {
        let root = tempfile::tempdir().unwrap();
        let script = root.path().join("harness.py");
        std::fs::write(
            &script,
            "import sys\nsys.stderr.write('token sk-secret-diagnostic\\n')\nsys.stderr.flush()\nsys.exit(3)\n",
        )
        .unwrap();
        let error = probe(test_launch(root.path(), &script), None)
            .await
            .unwrap_err();
        let text = format!("{error:#}");
        assert!(!text.contains("stopped before reporting choices"), "{text}");
        assert!(!text.contains("ACP runtime failed:"), "{text}");
        // Raw bridge stderr is for the log, never the returned error.
        assert!(!text.contains("ACP bridge stderr"), "{text}");
        assert!(!text.contains("sk-secret-diagnostic"), "{text}");
        // The runtime may observe the exit itself or see the stream end first;
        // both reports carry the exit status and must name the bridge.
        assert!(
            text.contains("ACP bridge exited") && text.contains("exit status: 3"),
            "{text}"
        );
    }

    #[tokio::test]
    async fn discovery_reads_model_specific_efforts_without_sending_a_prompt() {
        let root = tempfile::tempdir().unwrap();
        let script = root.path().join("harness.py");
        std::fs::write(&script, r#"
import json, sys, os, time
model = 'default'
def options():
    return [
      {'id':'model_id','name':'Model','category':'model','type':'select', 'currentValue':model,
       'options':[{'value':'default','name':'chosen'},{'value':'chosen','name':'Chosen Model'}]},
      {'id':'thinking','name':'Thinking','category':'thought_level','type':'select',
       'currentValue':'high' if model == 'chosen' else 'low',
       'options':[{'value':x,'name':x} for x in (['high','max'] if model == 'chosen' else ['low'])]}]
for line in sys.stdin:
    request = json.loads(line)
    method, ident = request.get('method'), request.get('id')
    assert method != 'session/prompt', 'discovery must never spend a turn'
    if ident is None: continue
    if method == 'initialize': result = {'protocolVersion':1}
    elif method == 'session/new': result = {'sessionId':'probe','configOptions':options()}
    elif method == 'session/close' and os.environ.get('HANG_CLOSE'):
        for i in range(300):
            print(json.dumps({'jsonrpc':'2.0','method':'session/update','params':{'sessionId':'probe','update':{'sessionUpdate':'agent_message_chunk','content':{'type':'text','text':'x'*1024}}}}), flush=True)
        time.sleep(60)
        continue
    elif method == 'session/set_config_option':
        if os.environ.get('FAIL_CONFIG'):
            print(json.dumps({'jsonrpc':'2.0','id':ident,'error':{'code':-32603,'message':'original model failure'}}), flush=True)
            continue
        assert request['params']['configId'] == 'model_id'
        model = request['params']['value']
        result = {'configOptions':options()}
    else: result = {}
    print(json.dumps({'jsonrpc':'2.0','id':ident,'result':result}), flush=True)
"#).unwrap();
        let launch = test_launch(root.path(), &script);
        let defaults = probe(launch.clone(), None).await.unwrap();
        assert_eq!(defaults.model.as_deref(), Some("default"));
        assert_eq!(defaults.efforts[0].value, "low");
        let chosen = probe(launch.clone(), Some("chosen".into())).await.unwrap();
        assert_eq!(chosen.model.as_deref(), Some("chosen"));
        assert_eq!(
            chosen
                .efforts
                .iter()
                .map(|choice| choice.value.as_str())
                .collect::<Vec<_>>(),
            ["high", "max"]
        );
        // A display name resolves as sub-agent spawning resolves it.
        let mut fresh = launch.clone();
        fresh.accepted_config = Arc::new(Mutex::new(AcceptedSessionConfig::default()));
        let named = probe(fresh, Some("chosen model".into())).await.unwrap();
        assert_eq!(named.model.as_deref(), Some("chosen"));
        assert_eq!(named.efforts, chosen.efforts);
        let mut hanging = launch;
        hanging.accepted_config = Arc::new(Mutex::new(AcceptedSessionConfig::default()));
        hanging.environment.insert("HANG_CLOSE".into(), "1".into());
        let result = tokio::time::timeout(
            Duration::from_secs(12),
            probe_with_close_timeout(hanging.clone(), None, Duration::from_millis(200)),
        )
        .await
        .unwrap()
        .unwrap();
        assert_eq!(result.model.as_deref(), Some("default"));
        hanging.environment.insert("FAIL_CONFIG".into(), "1".into());
        let error = tokio::time::timeout(
            Duration::from_secs(12),
            probe_with_close_timeout(hanging, Some("chosen".into()), Duration::from_millis(200)),
        )
        .await
        .unwrap()
        .unwrap_err();
        assert!(
            format!("{error:#}").contains("original model failure"),
            "{error:#}"
        );
    }
}
