//! ACP runtime and normalized session controls used by a Hel session worker.
//!
//! The worker owns exactly one harness process and one foreground session.  It
//! deliberately does not know about orchestration, turn reviews, or subagents;
//! [`surface`] projects protocol capabilities for the chat control surface.

mod air_tasks;
pub(crate) mod drive;
mod guardian;
mod instructions;
mod launch;
pub use instructions::InstructionRole;
mod native_agents;
mod opencode_logins;
mod operator_away;
mod permissions;
pub use operator_away::OperatorAway;
use operator_away::*;
mod session;
mod session_config;
pub(crate) mod verdict_client;
use air_tasks::*;
use drive::*;
#[cfg(unix)]
pub(crate) use launch::TOOL_CACHE_DIRECTORY_VARIABLES;
#[cfg(unix)]
pub(crate) use launch::read_claude_login_fingerprint;
use launch::*;
pub use launch::{
    ClaudeLoginIdentity, ContextReset, LaunchSpec, ReviewerMcpServer, SubagentMcpSocket,
    UtilMcpSocket,
};
pub(crate) use launch::{launch_extra_mcp_servers, launch_subagent_policy};
#[cfg(unix)]
pub(crate) use launch::{launch_subagent_mcp_socket, launch_util_mcp_socket};
pub use opencode_logins::ImportedLogins;
use permissions::*;
use session::*;
use session_config::*;
pub use verdict_client::VerdictSource;

use crate::relay::NativeSessionHistory;
#[cfg(unix)]
use crate::worker_runtime::{HarnessReload, HarnessReloadTransition};
use mj_core::acp::dialect::grok;
pub use mj_core::acp::*;

#[cfg(unix)]
pub type RuntimeEvent = mj_core::acp::RuntimeEventWithReload<HarnessReload>;

pub mod antigravity_tasks;
mod antigravity_usage;
mod claude_usage;
mod goal;
mod grok_usage;
#[cfg(test)]
mod grok_usage_tests;
mod kimi_tasks;
mod muse_usage;
mod opencode_usage;
#[cfg(test)]
mod session_directories_tests;
pub use kimi_tasks::resolve_session_dir as resolve_kimi_session_dir;
pub use kimi_tasks::*;
#[cfg(test)]
mod claude_result_tests;
#[cfg(test)]
mod plan_tests;
#[cfg(test)]
mod session_config_tests;
use std::collections::{BTreeMap, BTreeSet};
use std::future::Future;
use std::path::PathBuf;
use std::pin::Pin;
use std::process::Stdio;
use std::sync::atomic::{AtomicBool, AtomicU64, Ordering};
use std::sync::{Arc, Mutex};
use std::time::Duration;

use agent_client_protocol::schema::ProtocolVersion;
use agent_client_protocol::v1::ConnectionTo;
use agent_client_protocol::v1::schema::TextContent;
use agent_client_protocol::v1::schema::{
    CancelNotification, ClientCapabilities, CloseSessionRequest, ContentBlock,
    CreateTerminalRequest, CreateTerminalResponse, ElicitationCapabilities,
    ElicitationFormCapabilities, EmbeddedResource, EmbeddedResourceResource, Implementation,
    InitializeRequest, KillTerminalRequest, KillTerminalResponse, LoadSessionRequest, McpServer,
    McpServerStdio, NewSessionRequest, PermissionOptionKind, PromptRequest, PromptResponse,
    ReleaseTerminalRequest, ReleaseTerminalResponse, RequestPermissionOutcome,
    RequestPermissionRequest, RequestPermissionResponse, ResumeSessionRequest,
    SelectedPermissionOutcome, SessionConfigKind, SessionConfigOption, SessionConfigOptionCategory,
    SessionConfigValueId, SessionId, SessionModeState, SessionUpdate,
    SetSessionConfigOptionRequest, SetSessionModeRequest, StopReason, TerminalExitStatus,
    TerminalId, TerminalOutputRequest, TerminalOutputResponse, ToolCallUpdateFields,
    WaitForTerminalExitRequest, WaitForTerminalExitResponse,
};
use agent_client_protocol::{Agent, ByteStreams, Client, ConnectTo, UntypedMessage};
use anyhow::{Context, Result, anyhow, bail, ensure};
use serde::{Deserialize, Serialize};
use tokio::io::AsyncReadExt;
use tokio::process::Command;
use tokio::sync::{mpsc, oneshot};
use tokio_util::compat::{TokioAsyncReadCompatExt, TokioAsyncWriteCompatExt};

use crate::terminal::{
    DEFAULT_TERMINAL_OUTPUT_BYTES, TerminalExit, TerminalRegistry, TerminalSpawn,
};
use mj_core::config::{ExecutionEnforcement, ExecutionPolicy, HarnessKind};
use mj_core::elicitation::{
    ElicitationField, ElicitationFieldKind, ElicitationOption, ElicitationRequest,
    ElicitationResponse, ElicitationValue, ToolPermissionForm,
};
use mj_core::relay::{AcpActivityClock, ClaimedSteeringPrompt};
use mj_core::worker_launch::{ProjectMemoryLaunchConfig, ProjectMemoryMcpDelivery};

/// Heads the context a failed bridge's stderr tail is attached as.
const BRIDGE_STDERR_CONTEXT: &str = "ACP bridge stderr:";

/// What a worker's exit record says it stopped on: the error chain on one
/// line, then the bridge's stderr tail when there is one.
///
/// The tail is the outermost context of a bridge failure, so the plain chain
/// began with "ACP bridge stderr:" and dozens of bridge log lines, and the
/// cause came last. A resume that failed this way stored the whole dump as
/// the session's error (R8-2). With the cause first, the record's first line
/// says why the worker stopped.
pub fn worker_exit_reason(error: &anyhow::Error) -> String {
    let (tails, causes): (Vec<String>, Vec<String>) = error
        .chain()
        .map(ToString::to_string)
        .partition(|text| text.starts_with(BRIDGE_STDERR_CONTEXT));
    let cause = error
        .downcast_ref::<mj_core::relay::WorkerHarnessStartupFailure>()
        .map_or_else(
            || {
                causes
                    .iter()
                    .map(|text| text.split_whitespace().collect::<Vec<_>>().join(" "))
                    .collect::<Vec<_>>()
                    .join(": ")
            },
            |failure| failure.message.clone(),
        );
    tails
        .into_iter()
        .fold(cause, |reason, tail| format!("{reason}\n{tail}"))
}

/// The first block of a prompt the relay attached controller-only context to
/// (project memory, shell results, a hand-off): an embedded resource named
/// [`mj_core::relay::HIDDEN_PROMPT_CONTEXT_URI`]. [`prompt_for_harness`]
/// decides the form the harness's bridge receives.
#[cfg(any(unix, test))]
pub(crate) fn hidden_context_block(text: String) -> ContentBlock {
    use agent_client_protocol::v1::schema::TextResourceContents;

    ContentBlock::Resource(EmbeddedResource::new(
        EmbeddedResourceResource::TextResourceContents(TextResourceContents::new(
            text,
            mj_core::relay::HIDDEN_PROMPT_CONTEXT_URI,
        )),
    ))
}

/// A prompt as the harness's bridge receives it.
///
/// Codex receives the hidden context as the embedded resource. codex-acp
/// titles a new thread from the text blocks of its first prompt alone; given
/// the context as the first text block, it named sessions after Mjolnir's
/// project memory ("Project memory instructions") instead of the user's
/// request (launch finding I2-1). The model still reads the resource, which
/// codex-acp passes on as `{uri}\n<context ref="{uri}">\n{text}\n</context>`.
///
/// Every other harness receives the context as the text block it always has.
/// Only Codex was seen to title a session after the memory, and ACP lets a
/// client send embedded resources only to an agent that advertises them.
pub(crate) fn prompt_for_harness(
    harness: HarnessKind,
    prompt: Vec<ContentBlock>,
) -> Vec<ContentBlock> {
    if harness == HarnessKind::Codex {
        return prompt;
    }
    prompt
        .into_iter()
        .map(|block| match block {
            ContentBlock::Resource(EmbeddedResource {
                resource: EmbeddedResourceResource::TextResourceContents(resource),
                ..
            }) if resource.uri == mj_core::relay::HIDDEN_PROMPT_CONTEXT_URI => {
                ContentBlock::Text(TextContent::new(resource.text))
            }
            block => block,
        })
        .collect()
}

/// Keep terminal output for live calls, while rejecting delayed history from
/// `session/load` and private metadata that has no transcript projection.
fn session_update_is_relay_visible(
    update: &SessionUpdate,
    live_tool_calls: &Mutex<BTreeSet<String>>,
    session_id: &str,
) -> bool {
    match update {
        // The accepted command is the authoritative user message. Agent echoes
        // have no projection and must not put image bytes back into the journal.
        SessionUpdate::UserMessageChunk(_) => false,
        SessionUpdate::ToolCall(call) => {
            live_tool_calls
                .lock()
                .expect("live ACP tool-call set lock poisoned")
                .insert(call.tool_call_id.to_string());
            true
        }
        SessionUpdate::ToolCallUpdate(update)
            if update.fields == ToolCallUpdateFields::default()
                && !update.meta.as_ref().is_some_and(|meta| {
                    ["terminal_output", "terminal_output_delta", "terminal_exit"]
                        .iter()
                        .any(|key| meta.contains_key(*key))
                }) =>
        {
            false
        }
        SessionUpdate::ToolCallUpdate(update) => {
            let created_live = live_tool_calls
                .lock()
                .expect("live ACP tool-call set lock poisoned")
                .contains(&update.tool_call_id.to_string());
            if !created_live {
                tracing::warn!(
                    %session_id,
                    tool_call_id = %update.tool_call_id,
                    "ignored delayed ACP update for a tool call not created on this live connection"
                );
            }
            created_live
        }
        _ => true,
    }
}

fn suppress_codex_sandbox_warning(
    harness: HarnessKind,
    policy: ExecutionPolicy,
    update: &mut SessionUpdate,
) {
    if harness != HarnessKind::Codex || !policy.is_unconstrained() {
        return;
    }
    let SessionUpdate::SessionInfoUpdate(info) = update else {
        return;
    };
    let Some(failure) = mj_core::diagnostic::SessionFailure::from_meta(info.meta.as_ref()) else {
        return;
    };
    if failure.severity != "warning"
        || failure.details.is_some()
        || failure.title
            != "Codex could not find bubblewrap on PATH. \
            Install bubblewrap with your OS package manager. See the sandbox prerequisites: \
            https://developers.openai.com/codex/concepts/sandboxing#prerequisites. \
            Codex will use the bundled bubblewrap in the meantime."
    {
        return;
    }
    // Codex checks sandbox prerequisites before opening a full-access thread.
    remove_session_failure(update);
    tracing::debug!("suppressed Codex bubblewrap prerequisite warning in YOLO mode");
}

/// Keep any title, goal, or other state carried alongside a suppressed notice.
fn remove_session_failure(update: &mut SessionUpdate) {
    if let SessionUpdate::SessionInfoUpdate(info) = update
        && let Some(air) = info
            .meta
            .as_mut()
            .and_then(|meta| meta.get_mut("jetbrains"))
            .and_then(|jetbrains| jetbrains.get_mut("air"))
            .and_then(serde_json::Value::as_object_mut)
    {
        air.remove("sessionFailure");
    }
}

#[derive(Debug)]
pub enum ReloadResolution {
    Started,
    RefusedBeforeCommit(String),
    FailedAfterCommit(String),
}

impl ReloadResolution {
    fn failed(committed: bool, message: String) -> Self {
        if committed {
            Self::FailedAfterCommit(message)
        } else {
            Self::RefusedBeforeCommit(message)
        }
    }
    fn refused(message: String) -> Self {
        Self::RefusedBeforeCommit(message)
    }
}

#[derive(Debug)]
pub enum CommandRequest {
    ClearContext {
        request_id: String,
    },
    PromptAttachments {
        request_id: String,
        prompt: Vec<ContentBlock>,
        root: PathBuf,
    },
    Prompt {
        request_id: String,
        prompt: Vec<ContentBlock>,
    },
    SetConfig {
        request_id: String,
        key: String,
        value: String,
    },
    /// Apply native goal control independently of the current prompt.
    GoalControl {
        request_id: String,
        action: mj_core::goal::GoalControlAction,
    },
    /// Select an ACP session mode through `session/set_mode`.
    SetSessionMode {
        request_id: String,
        mode_id: String,
    },
    RestoreExecutionMode {
        request_id: String,
    },
    /// Connection-only answer to an in-flight ACP elicitation. The content is
    /// deliberately never put in the durable relay command ledger.
    ResolveElicitation {
        elicitation_id: String,
        response: ElicitationResponse,
        resolved: oneshot::Sender<std::result::Result<(), String>>,
    },
    StopBackgroundTask {
        target: mj_core::relay::BackgroundTaskStopTarget,
        resolved: oneshot::Sender<std::result::Result<(), String>>,
    },
    /// Restart only the harness bridge process under a new launch configuration
    /// without stopping the worker daemon or its non-harness processes.
    ReloadLaunchConfig {
        launch_config: Box<mj_core::worker_launch::WorkerLaunchConfig>,
        subagent_mcp_socket: Option<SubagentMcpSocket>,
        util_mcp_socket: Option<crate::acp::UtilMcpSocket>,
        managed_subagent: bool,
        environment: BTreeMap<String, String>,
        command: Option<PathBuf>,
        args: Option<Vec<String>>,
        additional_directories: Vec<PathBuf>,
        supervisor_spec: Option<Box<(PathBuf, crate::worker_runtime::AcpSupervisorSpec)>>,
        leases: Option<Box<dyn std::fmt::Debug + Send + Sync>>,
        #[cfg(unix)]
        on_restart: Option<Box<HarnessReloadTransition>>,
        resolved: oneshot::Sender<ReloadResolution>,
    },
    CancelTurnFor {
        request_id: String,
        active_prompt_id: String,
    },
    CancelUnpromptedTurn {
        request_id: String,
        target: mj_core::relay::TurnInterruptTarget,
    },
    Steer {
        request_id: String,
        active_prompt_id: String,
        steering_prompt: ClaimedSteeringPrompt,
    },
    Cancel {
        request_id: String,
        steering_prompt: Option<ClaimedSteeringPrompt>,
    },
    Close {
        request_id: String,
    },
}

type ActivePrompt = Pin<
    Box<
        dyn Future<Output = std::result::Result<PromptResponse, agent_client_protocol::Error>>
            + Send,
    >,
>;

impl Drop for ActivePlanImplementation {
    fn drop(&mut self) {
        self.0
            .lock()
            .expect("plan implementation lock poisoned")
            .take();
    }
}

pub async fn run(
    spec: LaunchSpec,
    requests: mpsc::Receiver<CommandRequest>,
    events: mpsc::Sender<RuntimeEvent>,
) -> Result<()> {
    run_with_shutdown(
        spec,
        requests,
        events,
        tokio_util::sync::CancellationToken::new(),
    )
    .await
}

/// Stop protocol work cooperatively while retaining bridge process cleanup.
pub async fn run_with_shutdown(
    spec: LaunchSpec,
    requests: mpsc::Receiver<CommandRequest>,
    events: mpsc::Sender<RuntimeEvent>,
    shutdown: tokio_util::sync::CancellationToken,
) -> Result<()> {
    run_with_guardian(spec, requests, events, shutdown, None).await
}

pub(crate) async fn run_with_guardian(
    spec: LaunchSpec,
    requests: mpsc::Receiver<CommandRequest>,
    events: mpsc::Sender<RuntimeEvent>,
    shutdown: tokio_util::sync::CancellationToken,
    guardian_endpoint: Option<Arc<crate::worker_runtime::guardian_endpoint::GuardianEndpoint>>,
) -> Result<()> {
    let result = if spec.harness == HarnessKind::Mcode {
        let (raw_events, mut incoming) = mpsc::channel(128);
        let forward = async {
            while let Some(mut event) = incoming.recv().await {
                project_mcode_event(&mut event)?;
                emit_runtime_event(&events, event).await?;
            }
            Ok::<(), anyhow::Error>(())
        };
        let (result, forwarded) = tokio::join!(
            run_inner(spec, requests, raw_events, shutdown, guardian_endpoint),
            forward
        );
        forwarded?;
        result
    } else {
        run_inner(spec, requests, events.clone(), shutdown, guardian_endpoint).await
    };
    if let Err(error) = &result {
        emit_runtime_event(
            &events,
            RuntimeEvent::SessionFault {
                message: format!("ACP runtime failed: {}", worker_exit_reason(error)),
            },
        )
        .await
        .with_context(|| format!("report ACP runtime failure: {error:#}"))?;
    }
    emit_runtime_event(&events, RuntimeEvent::Stopped).await?;
    result
}

// Keep the bridge's options intact for selector validation and resume. Only
// the ordered stream published to discovery and the relay is projected.
fn project_mcode_event(event: &mut RuntimeEvent) -> Result<()> {
    fn project(options: &mut serde_json::Value) {
        let Some(options) = options.as_array_mut() else {
            return;
        };
        for option in options {
            if option.get("category").and_then(|v| v.as_str()) != Some("model") {
                continue;
            }
            let Some(choices) = option.get_mut("options").and_then(|v| v.as_array_mut()) else {
                continue;
            };
            let mut pairs = std::collections::HashMap::new();
            for choice in choices.iter() {
                let (Some(value), Some(name)) = (
                    choice.get("value").and_then(|v| v.as_str()),
                    choice.get("name").and_then(|v| v.as_str()),
                ) else {
                    continue;
                };
                if let Some(base) = value.strip_prefix("m:").and_then(|s| s.strip_suffix(":v:"))
                    && base.split_once(':').is_some()
                {
                    pairs.insert(base.to_owned(), name.to_owned());
                }
            }
            let thinking: std::collections::HashSet<String> = choices
                .iter()
                .filter_map(|choice| {
                    let value = choice.get("value")?.as_str()?;
                    let base = value.strip_prefix("m:")?.strip_suffix(":v:thinking")?;
                    pairs.contains_key(base).then(|| base.to_owned())
                })
                .collect();
            choices.retain_mut(|choice| {
                let Some(value) = choice.get("value").and_then(|v| v.as_str()) else {
                    return true;
                };
                if let Some(base) = value.strip_prefix("m:").and_then(|s| s.strip_suffix(":v:"))
                    && thinking.contains(base)
                {
                    return false;
                }
                if let Some(base) = value
                    .strip_prefix("m:")
                    .and_then(|s| s.strip_suffix(":v:thinking"))
                    && thinking.contains(base)
                {
                    choice["name"] = pairs[base].clone().into();
                }
                true
            });
        }
    }
    match event {
        RuntimeEvent::SessionConfigured { config_options }
        | RuntimeEvent::ConfigApplied { config_options, .. }
        | RuntimeEvent::SessionModeApplied { config_options, .. } => {
            let mut value = serde_json::to_value(&*config_options)?;
            project(&mut value);
            *config_options = serde_json::from_value(value)?;
        }
        RuntimeEvent::SessionUpdate { update }
            if update.get("sessionUpdate").and_then(|v| v.as_str())
                == Some("config_option_update") =>
        {
            if let Some(options) = update.get_mut("configOptions") {
                project(options);
            }
        }
        _ => {}
    }
    Ok(())
}

#[derive(Clone)]
struct OpenedSession {
    native_session_id: String,
    started_at: tokio::time::Instant,
    resumed: bool,
    /// Set when a prompt may have reached the thread or Claude ran a model cycle.
    native_session_used: Arc<AtomicBool>,
}

#[derive(Debug)]
pub(super) enum SessionRestart {
    Resume(String),
    /// Reload the idle native session on a fresh bridge that imports the
    /// changed staged logins (OpenCode).
    ReloadLogins(String),
    /// Restart only the harness bridge under a new launch configuration.
    ReloadLaunchConfig {
        launch_config: Box<mj_core::worker_launch::WorkerLaunchConfig>,
        subagent_mcp_socket: Option<SubagentMcpSocket>,
        util_mcp_socket: Option<crate::acp::UtilMcpSocket>,
        managed_subagent: bool,
        environment: BTreeMap<String, String>,
        command: Option<PathBuf>,
        args: Option<Vec<String>>,
        additional_directories: Vec<PathBuf>,
        supervisor_spec: Option<Box<(PathBuf, crate::worker_runtime::AcpSupervisorSpec)>>,
        leases: Option<Box<dyn std::fmt::Debug + Send + Sync>>,
        #[cfg(unix)]
        on_restart: Option<Box<HarnessReloadTransition>>,
        resume_session: Option<String>,
        resolved: oneshot::Sender<ReloadResolution>,
    },
    Clear {
        reset: ContextReset,
        previous: String,
    },
}

impl PartialEq for SessionRestart {
    fn eq(&self, other: &Self) -> bool {
        match (self, other) {
            (Self::Resume(a), Self::Resume(b)) => a == b,
            (Self::ReloadLogins(a), Self::ReloadLogins(b)) => a == b,
            (
                Self::ReloadLaunchConfig {
                    resume_session: a, ..
                },
                Self::ReloadLaunchConfig {
                    resume_session: b, ..
                },
            ) => a == b,
            (
                Self::Clear {
                    reset: ra,
                    previous: pa,
                },
                Self::Clear {
                    reset: rb,
                    previous: pb,
                },
            ) => ra == rb && pa == pb,
            _ => false,
        }
    }
}

impl Eq for SessionRestart {}

struct LaunchConfigReload {
    launch_config: Box<mj_core::worker_launch::WorkerLaunchConfig>,
    subagent_mcp_socket: Option<SubagentMcpSocket>,
    util_mcp_socket: Option<crate::acp::UtilMcpSocket>,
    managed_subagent: bool,
    environment: BTreeMap<String, String>,
    command: Option<PathBuf>,
    args: Option<Vec<String>>,
    additional_directories: Vec<PathBuf>,
    supervisor_spec: Option<Box<(PathBuf, crate::worker_runtime::AcpSupervisorSpec)>>,
    leases: Option<Box<dyn std::fmt::Debug + Send + Sync>>,
    #[cfg(unix)]
    on_restart: Option<Box<HarnessReloadTransition>>,
    resolved: oneshot::Sender<ReloadResolution>,
}

struct BridgeRestart {
    clear_context: Option<(ContextReset, String)>,
    resume_session: Option<String>,
    reload_launch_config: Option<LaunchConfigReload>,
    /// Carried into the next bridge's spec: what the dead bridge saw is the
    /// evidence for whether its thread may be replaced.
    native_session_used: bool,
    session_age: Duration,
    notice: BridgeRestartNotice,
}

enum BridgeRestartNotice {
    Planned(&'static str),
    Unexpected,
}

struct BridgeSessionOpen<'a> {
    replacing_previous_bridge: bool,
    replace_unused_codex_thread: bool,
    first_replaced_unused_native_session_id: &'a mut Option<String>,
    pending_reload_ack: &'a mut Option<oneshot::Sender<ReloadResolution>>,
}

async fn run_inner(
    mut spec: LaunchSpec,
    mut requests: mpsc::Receiver<CommandRequest>,
    events: mpsc::Sender<RuntimeEvent>,
    shutdown: tokio_util::sync::CancellationToken,
    guardian_endpoint: Option<Arc<crate::worker_runtime::guardian_endpoint::GuardianEndpoint>>,
) -> Result<()> {
    spec.environment =
        mj_harness_install::login_environment::with_overrides(&spec.environment).await?;
    let mut rapid_deaths = 0_u32;
    let mut replacing_previous_bridge = false;
    let mut restart_notice = None;
    // A new worker starts from the relay journal's latest native session ID.
    // Within this worker, restore readiness can first see any replacement.
    let mut first_replaced_unused_native_session_id = None;
    let mut pending_reload_ack: Option<oneshot::Sender<ReloadResolution>> = None;
    #[cfg(unix)]
    let mut pending_reload_transition: Option<Box<HarnessReloadTransition>> = None;
    let mut _active_reload_leases: Option<Box<dyn std::fmt::Debug + Send + Sync>> = None;
    let mut rollback = None;
    let mut reload_committed = false;
    let mut pending_supervisor_spec: Option<
        Box<(PathBuf, crate::worker_runtime::AcpSupervisorSpec)>,
    > = None;
    loop {
        if shutdown.is_cancelled() {
            if let Some(resolved) = pending_reload_ack.take() {
                let _ = resolved.send(ReloadResolution::failed(
                    reload_committed,
                    "ACP runtime shut down before replacement bridge opened".into(),
                ));
            }
            return Ok(());
        }
        let replace_unused_codex_thread = should_replace_unused_codex_thread(&spec);
        if let Some(notice) = restart_notice.take() {
            let message = match notice {
                BridgeRestartNotice::Planned(message) => message,
                BridgeRestartNotice::Unexpected if replace_unused_codex_thread => {
                    "The agent stopped before its first prompt; restarting with a new empty thread."
                }
                BridgeRestartNotice::Unexpected => ACP_BRIDGE_LOST_WARNING,
            };
            #[cfg(unix)]
            let (reload, applied) = match pending_reload_transition.take() {
                Some(transition) => {
                    let (reload, applied) = HarnessReload::new(*transition);
                    (Some(reload), Some(applied))
                }
                None => (None, None),
            };
            let restarting = RuntimeEvent::HarnessRestarting {
                message: message.to_owned(),
                #[cfg(unix)]
                reload,
                #[cfg(not(unix))]
                reload: None,
            };
            #[cfg(unix)]
            let notification = if let Some(applied) = applied {
                // The replacement can run native hooks as soon as it starts.
                // Wait for the coordinator to retire the old state and install
                // the new harness state before starting the process.
                // Once handed to the coordinator, retirement is owned by that
                // decision. Wait for its typed outcome even during shutdown.
                async {
                    emit_runtime_event(&events, restarting).await?;
                    match applied
                        .await
                        .context("coordinator stopped while applying harness reload")?
                    {
                        Ok(Some(runtime)) => {
                            reload_committed = runtime.committed;
                            pending_supervisor_spec = None;
                            spec.environment = runtime.environment;
                            spec.subagent_mcp_socket = runtime.subagent_mcp_socket;
                            spec.util_mcp_socket = runtime.util_mcp_socket;
                            spec.managed_subagent = runtime.managed_subagent;
                            Ok(())
                        }
                        Ok(None) => Ok(()),
                        Err(resolution) => {
                            if let Some(resolved) = pending_reload_ack.take() {
                                let _ = resolved.send(resolution);
                            }
                            anyhow::bail!("coordinator could not apply harness reload")
                        }
                    }
                }
                .await
            } else {
                emit_runtime_event(&events, restarting).await
            };
            #[cfg(not(unix))]
            let notification = emit_runtime_event(&events, restarting).await;
            if let Err(error) = notification {
                if let Some(resolved) = pending_reload_ack.take() {
                    let _ = resolved.send(ReloadResolution::failed(
                        reload_committed,
                        format!("{error:#}"),
                    ));
                }
                return Err(error);
            }
        }
        if let Some(supervisor) = pending_supervisor_spec.take() {
            let (path, spec) = *supervisor;
            // Staged transitions wrote the finalized spec in the coordinator.
            // Legacy callers without a transition still publish after retirement.
            spec.write_spec(&path)?;
        }
        let opened = Arc::new(Mutex::new(None));
        let result = run_bridge(
            &spec,
            &mut requests,
            &events,
            opened.clone(),
            BridgeSessionOpen {
                replacing_previous_bridge,
                replace_unused_codex_thread,
                first_replaced_unused_native_session_id:
                    &mut first_replaced_unused_native_session_id,
                pending_reload_ack: &mut pending_reload_ack,
            },
            &shutdown,
            guardian_endpoint.clone(),
        )
        .await;
        let opened_as_resume = opened
            .lock()
            .expect("opened session lock poisoned")
            .as_ref()
            .map(|opened| opened.resumed);
        if let Some(resumed) = opened_as_resume {
            spec.context_restore = None;
            if !resumed {
                // session/new establishes the proof for this new identity,
                // including when it just replaced another unused thread.
                spec.native_session_history = NativeSessionHistory::CreatedHereUnused;
            } else if spec.native_session_history == NativeSessionHistory::CreatedHereUnused {
                spec.native_session_history = NativeSessionHistory::LoadBeforeReplace;
            }
            if spec.clear_context_request.take().is_some() {
                rollback = None;
            }
        }
        let restart = match result {
            Err(error) if spec.clear_context_request.is_some() => {
                let reset = spec.clear_context_request.take().expect("pending clear");
                let request_id = reset.request_id.clone();
                spec.context_restore = Some(reset);
                emit_runtime_event(&events, RuntimeEvent::CommandRejected {
                    request_id, message: format!("Could not clear context; restoring the previous conversation: {error:#}"),
                 reason: mj_core::event_outcome::OutcomeReason::CommandFailed }).await?;
                let (previous, history, goal) = rollback.take().expect("clear rollback identity");
                spec.resume_session = Some(previous);
                spec.native_session_history = history;
                spec.goal_recovery = goal;
                replacing_previous_bridge = true;
                continue;
            }
            result => match result {
                Ok(None) => {
                    if let Some(resolved) = pending_reload_ack.take() {
                        let _ = resolved.send(ReloadResolution::failed(
                            reload_committed,
                            "ACP runtime stopped before replacement bridge opened".into(),
                        ));
                    }
                    return Ok(());
                }
                Ok(Some(restart)) => restart,
                Err(error) => {
                    if let Some(resolved) = pending_reload_ack.take() {
                        let _ = resolved.send(ReloadResolution::failed(
                            reload_committed,
                            format!("{error:#}"),
                        ));
                    }
                    return Err(error);
                }
            },
        };
        if restart.native_session_used {
            spec.native_session_history = NativeSessionHistory::MayHaveHistory;
        }
        if let Some((request_id, previous)) = restart.clear_context {
            // run_bridge has reaped the old process. Retire its relay-owned
            // work before either the replacement or rollback bridge opens.
            emit_runtime_event(
                &events,
                RuntimeEvent::ContextClearing {
                    request_id: request_id.request_id.clone(),
                },
            )
            .await?;
            rollback = Some((
                previous,
                spec.native_session_history,
                spec.goal_recovery.clone(),
            ));
            spec.goal_recovery = Arc::new(Mutex::new(Default::default()));
            spec.clear_context_request = Some(request_id);
            spec.resume_session = None;
            spec.native_session_history = NativeSessionHistory::LoadBeforeReplace;
            replacing_previous_bridge = true;
            continue;
        }
        if matches!(restart.notice, BridgeRestartNotice::Unexpected) {
            if restart.session_age < RAPID_BRIDGE_WINDOW {
                rapid_deaths += 1;
                ensure!(
                    rapid_deaths < RAPID_BRIDGE_RESTART_LIMIT,
                    "ACP bridge exited repeatedly during startup; giving up"
                );
            } else {
                rapid_deaths = 0;
            }
        }
        restart_notice = Some(restart.notice);
        if let Some(LaunchConfigReload {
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
        }) = restart.reload_launch_config
        {
            let resolved_environment = if supervisor_spec.is_some() {
                // `prepare_harness_launch` already merged login_environment and
                // applied `exclude_from_harness_environment`; re-running
                // `with_overrides` would re-introduce excluded shell variables.
                Ok(environment)
            } else {
                mj_harness_install::login_environment::with_overrides(&environment).await
            };
            pending_supervisor_spec = supervisor_spec;
            match resolved_environment {
                Ok(environment) => {
                    spec.environment = environment;
                    if let Some(command) = command {
                        spec.command = command;
                    }
                    if let Some(args) = args {
                        spec.args = args;
                    }
                    spec.cwd = launch_config.cwd.clone();
                    spec.additional_directories = additional_directories;
                    spec.harness = launch_config.harness;
                    spec.initial_model = launch_config.initial_model.clone();
                    spec.execution_policy = launch_config.execution_policy;
                    spec.approval_choices = launch_config.approval_choices();
                    spec.instruction_role = InstructionRole::from_launch(&launch_config);
                    spec.project_memory = launch_config.project_memory.clone();
                    spec.subagent_mcp_socket = subagent_mcp_socket;
                    spec.util_mcp_socket = util_mcp_socket;
                    spec.managed_subagent = managed_subagent;
                    spec.subagent_policy = launch_subagent_policy(&launch_config);
                    spec.extra_mcp_servers = launch_extra_mcp_servers(&launch_config);
                    _active_reload_leases = leases;
                    reload_committed = false;
                    pending_reload_ack = Some(resolved);
                    #[cfg(unix)]
                    {
                        pending_reload_transition = on_restart;
                    }
                }
                Err(error) => {
                    let _ = resolved.send(ReloadResolution::failed(
                        reload_committed,
                        format!("{error:#}"),
                    ));
                    return Err(error);
                }
            }
        }
        spec.goal_recovery
            .lock()
            .expect("goal lock poisoned")
            .state
            .restart();
        spec.resume_session = restart.resume_session;
        replacing_previous_bridge = true;
    }
}

/// Run one ACP bridge process. `Some` means reopen the native session on a
/// fresh bridge: a cancel that never acked, or a dead ACP child.
async fn run_bridge(
    spec: &LaunchSpec,
    requests: &mut mpsc::Receiver<CommandRequest>,
    events: &mpsc::Sender<RuntimeEvent>,
    opened: Arc<Mutex<Option<OpenedSession>>>,
    session_open: BridgeSessionOpen<'_>,
    shutdown: &tokio_util::sync::CancellationToken,
    guardian_endpoint: Option<Arc<crate::worker_runtime::guardian_endpoint::GuardianEndpoint>>,
) -> Result<Option<BridgeRestart>> {
    let mut spec = spec.clone();
    if spec.harness.keeps_logins_in_database() {
        let environment = spec.environment.clone();
        spec.imported_logins = Some(
            mj_core::runtime::spawn_blocking(move || {
                opencode_logins::ImportedLogins::prepare(&environment)
            })
            .await
            .context("prepare the OpenCode session's logins")??,
        );
    }
    // Agy reads its grants at startup. Publish the accepted model and
    // temporary-directory record before the session bridge starts as well.
    {
        let staged = spec.clone();
        mj_core::runtime::spawn_blocking(move || {
            stage_antigravity_grants(&staged)?;
            #[cfg(unix)]
            crate::worker_runtime::harness_launch::finalize_session_bridge(&staged)?;
            Ok::<_, anyhow::Error>(())
        })
        .await
        .context("finalize ACP bridge launch task failed")??;
    }
    let instruction_file = if spec.harness == HarnessKind::Mcode {
        use std::io::Write;
        let mut text = instructions::compose(&spec, true, events).await?;
        if let Some(home) = spec.environment.get(spec.harness.home_env()) {
            let path = PathBuf::from(home).join("AGENTS.md");
            match tokio::fs::read_to_string(&path).await {
                Ok(staged) => {
                    text.insert_str(0, &format!("{staged}\n\n"));
                }
                Err(error) if error.kind() == std::io::ErrorKind::NotFound => {}
                Err(error) => return Err(error).context("read mcode session instructions"),
            }
        }
        if text.trim().is_empty() {
            None
        } else {
            let parent = spec
                .subagent_mcp_socket
                .as_ref()
                .and_then(|socket| socket.path.parent());
            let mut file = match parent {
                Some(parent) => tempfile::NamedTempFile::new_in(parent)?,
                None => tempfile::NamedTempFile::new()?,
            };
            file.write_all(text.as_bytes())?;
            Some(file)
        }
    } else {
        None
    };
    let spec = &spec;
    let mut command = Command::new(&spec.command);
    command.args(&spec.args);
    if spec.harness == HarnessKind::Mcode {
        if let Some(supervisor_path) = &spec.bridge_spec_path {
            let mut supervisor = crate::worker_runtime::AcpSupervisorSpec::read(supervisor_path)?;
            if let Some(index) = supervisor
                .args
                .iter()
                .position(|arg| arg == "--append-system-prompt-file")
            {
                supervisor
                    .args
                    .drain(index..(index + 2).min(supervisor.args.len()));
            }
            if let Some(file) = &instruction_file {
                supervisor.args.push("--append-system-prompt-file".into());
                supervisor
                    .args
                    .push(file.path().to_string_lossy().into_owned());
            }
            supervisor.write_spec(supervisor_path)?;
        } else if let Some(file) = &instruction_file {
            command.arg("--append-system-prompt-file").arg(file.path());
        }
    }
    command
        .env_clear()
        .envs(&spec.environment)
        .current_dir(&spec.cwd)
        .stdin(Stdio::piped())
        .stdout(Stdio::piped())
        .stderr(Stdio::piped())
        .kill_on_drop(true);
    let mut child = mj_core::subprocess::spawn_async_child(&mut command)
        .map_err(|error| {
            if error.kind() == std::io::ErrorKind::NotFound && !spec.cwd.is_dir() {
                anyhow::anyhow!(
                    "ACP bridge working directory {} does not exist or is not a directory: {error}",
                    spec.cwd.display()
                )
            } else if error.kind() == std::io::ErrorKind::NotFound {
                anyhow::anyhow!(
                    "ACP bridge executable {} was not found while starting in working directory {}: {error}",
                    spec.command.display(),
                    spec.cwd.display()
                )
            } else {
                anyhow::anyhow!(
                    "launch ACP bridge {} in working directory {}: {error}",
                    spec.command.display(),
                    spec.cwd.display()
                )
            }
        })?;
    let child_pid = child.id();
    let stdin = child.stdin.take().context("ACP bridge stdin unavailable")?;
    let stdout = child
        .stdout
        .take()
        .context("ACP bridge stdout unavailable")?;
    let stderr = child
        .stderr
        .take()
        .context("ACP bridge stderr unavailable")?;
    let stderr_task = mj_core::runtime::spawn(read_stderr_tail(stderr));
    let transport = ByteStreams::new(stdin.compat_write(), skip_stdout_preamble(stdout).compat());

    let terminals = TerminalRegistry::new()?;
    // Like the terminals, the guardian's reviewer outlives the protocol
    // driver: it is stopped below, after this bridge's own teardown, on every
    // exit path, so the next bridge never starts beside a live reviewer.
    let guardian = guardian::Guardian::for_launch(spec, guardian_endpoint);
    let (mut result, child_reaped) = {
        let drive = drive_with_terminals(
            transport,
            spec.clone(),
            requests,
            events.clone(),
            opened.clone(),
            session_open,
            BridgeOwned {
                terminals: terminals.clone(),
                guardian: guardian.clone(),
            },
        );
        tokio::pin!(drive);
        tokio::select! {
            biased;
            () = shutdown.cancelled() => (Ok(None), false),
            result = &mut drive => (result, false),
            waited = child.wait() => {
                let result = match waited {
                    Ok(status) => Err(anyhow!(
                        "ACP bridge exited before the protocol runtime completed with {status}; \
                         {BRIDGE_STDOUT_RULE}"
                    )),
                    Err(error) => Err(error).context("wait for ACP bridge"),
                };
                (result, true)
            }
        }
    };
    let opened_now = opened.lock().expect("opened session lock poisoned").clone();
    let planned_reload = matches!(&result, Ok(Some(SessionRestart::ReloadLaunchConfig { .. })));
    let mut retirement_error = None;
    let mut retirement = if child_reaped {
        "exited_before_shutdown".to_owned()
    } else {
        "not_restarted".to_owned()
    };
    let restarting = matches!(&result, Ok(Some(_))) || (result.is_err() && opened_now.is_some());
    // Dropping the transport closes the supervisor's stdin. Give it time to
    // terminate and reap the complete bridge process group before killing the
    // supervisor itself as a last resort. Planned reloads require its successful
    // retirement acknowledgement; killing that owner cannot prove its writers
    // are gone and must never authorize destructive promotion.
    if !child_reaped {
        if restarting {
            let exited = match tokio::time::timeout(Duration::from_secs(5), child.wait()).await {
                Ok(Ok(status)) => {
                    retirement = format!("exited:{status}");
                    if planned_reload && !status.success() {
                        retirement_error = Some(anyhow!(
                            "ACP supervisor did not confirm bridge retirement: {status}"
                        ));
                    }
                    true
                }
                Ok(Err(error)) => {
                    retirement = format!("wait_error:{error};killed");
                    if planned_reload {
                        retirement_error =
                            Some(anyhow!("wait for retiring ACP supervisor: {error}"));
                    } else {
                        tracing::warn!(%error, "wait for retiring ACP supervisor");
                    }
                    false
                }
                Err(_) => {
                    retirement = "killed_after_5s_timeout".to_owned();
                    if planned_reload {
                        retirement_error = Some(anyhow!(
                            "ACP supervisor timed out before confirming bridge retirement"
                        ));
                    }
                    false
                }
            };
            if !exited {
                if let Err(error) = child.kill().await {
                    if planned_reload {
                        retirement_error = Some(anyhow!("could not retire ACP bridge: {error}"));
                    } else {
                        tracing::warn!(%error, "could not kill ACP bridge during restart");
                    }
                }
                if let Err(error) = child.wait().await {
                    if planned_reload {
                        retirement_error = Some(anyhow!("could not retire ACP bridge: {error}"));
                    } else {
                        tracing::warn!(%error, "could not reap ACP bridge during restart");
                    }
                }
            }
        } else {
            let cleanup =
                match tokio::time::timeout(std::time::Duration::from_secs(5), child.wait()).await {
                    Ok(Ok(status)) if status.success() => Ok(()),
                    Ok(Ok(status)) => Err(anyhow!(
                        "ACP bridge exited with {status} after the protocol runtime completed"
                    )),
                    Ok(Err(error)) => Err(error).context("wait for ACP bridge shutdown"),
                    Err(_) => {
                        let killed = child.kill().await.context("kill unresponsive ACP bridge");
                        let waited = child
                            .wait()
                            .await
                            .context("reap killed ACP bridge")
                            .map(|_| ());
                        match (killed, waited) {
                            (Ok(()), Ok(())) => Ok(()),
                            (Err(error), Ok(())) | (Ok(()), Err(error)) => Err(error),
                            (Err(error), Err(wait_error)) => Err(error.context(format!(
                                "also failed to reap killed ACP bridge: {wait_error:#}"
                            ))),
                        }
                    }
                };
            if let Err(error) = cleanup {
                merge_drive_error(&mut result, error);
            }
        }
    }
    // The bridge lifetime owner also covers cancellation of drive before its
    // ordinary shutdown path; no terminal from this connection may outlive it.
    terminals.shutdown(events).await;
    // Nor may its guardian reviewer: the next bridge prepares the same staged
    // home (OpenCode's login database included) only after this one is gone.
    if let Some(guardian) = &guardian {
        guardian.shutdown().await;
    }
    emit_runtime_event(
        events,
        RuntimeEvent::BridgeRetired {
            terminal_connection_id: terminals.connection_id().to_owned(),
        },
    )
    .await?;
    let stderr_tail = match stderr_task.await {
        Ok(Ok(tail)) => tail,
        Ok(Err(error)) => {
            merge_drive_error(&mut result, error);
            String::new()
        }
        Err(error) => {
            merge_drive_error(
                &mut result,
                anyhow!("ACP stderr collector task failed: {error}"),
            );
            String::new()
        }
    };
    if matches!(&result, Ok(Some(SessionRestart::Resume(_))))
        || (result.is_err() && opened_now.is_some())
    {
        tracing::warn!(
            harness = ?spec.harness,
            session_id = ?opened_now.as_ref().map(|opened| &opened.native_session_id),
            child_pid = ?child_pid,
            retirement = %retirement,
            restart_reason = if result.is_err() { "bridge_error" } else { "forced_resume" },
            error = ?result.as_ref().err().map(|error| format!("{error:#}")),
            stderr_bytes = stderr_tail.len(),
            stderr_tail = actionable_stderr_tail(&stderr_tail).as_deref().unwrap_or(""),
            "ACP bridge retired before restart"
        );
    }
    if !restarting && let Some(stderr_tail) = actionable_stderr_tail(&stderr_tail) {
        result = result
            .map_err(|error| error.context(format!("{BRIDGE_STDERR_CONTEXT}\n{stderr_tail}")));
    }
    if let Some(error) = retirement_error {
        if let Ok(Some(SessionRestart::ReloadLaunchConfig { resolved, .. })) = result {
            let _ = resolved.send(ReloadResolution::refused(format!("{error:#}")));
        }
        return Err(error);
    }
    match result {
        Ok(None) => Ok(None),
        Ok(Some(SessionRestart::Clear { reset, previous })) => Ok(Some(BridgeRestart {
            clear_context: Some((reset, previous)),
            resume_session: None,
            reload_launch_config: None,
            native_session_used: opened_now
                .as_ref()
                .is_some_and(|opened| opened.native_session_used.load(Ordering::Acquire)),
            session_age: Duration::ZERO,
            notice: BridgeRestartNotice::Planned("Clearing context"),
        })),
        Ok(Some(SessionRestart::ReloadLaunchConfig {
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
        })) => Ok(Some(BridgeRestart {
            clear_context: None,
            resume_session,
            reload_launch_config: Some(LaunchConfigReload {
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
            }),
            native_session_used: opened_now
                .as_ref()
                .is_some_and(|opened| opened.native_session_used.load(Ordering::Acquire)),
            session_age: opened_now
                .map(|opened| opened.started_at.elapsed())
                .unwrap_or(Duration::ZERO),
            notice: BridgeRestartNotice::Planned(
                "Restarting harness under updated launch configuration",
            ),
        })),
        Ok(Some(restart @ (SessionRestart::Resume(_) | SessionRestart::ReloadLogins(_)))) => {
            let (native_session_id, message) = match restart {
                SessionRestart::Resume(id) => (id, ACP_BRIDGE_RESTART_WARNING),
                SessionRestart::ReloadLogins(id) => (id, OPENCODE_LOGINS_RELOAD_MESSAGE),
                SessionRestart::Clear { .. } | SessionRestart::ReloadLaunchConfig { .. } => {
                    unreachable!("matched above")
                }
            };
            Ok(Some(BridgeRestart {
                clear_context: None,
                resume_session: Some(native_session_id),
                reload_launch_config: None,
                native_session_used: opened_now
                    .as_ref()
                    .is_some_and(|opened| opened.native_session_used.load(Ordering::Acquire)),
                session_age: opened_now
                    .map(|opened| opened.started_at.elapsed())
                    .unwrap_or(Duration::ZERO),
                notice: BridgeRestartNotice::Planned(message),
            }))
        }
        Err(error) => match opened_now {
            None => Err(error),
            Some(opened) => Ok(Some(BridgeRestart {
                clear_context: None,
                // Carry the identity even if we can replace it. The next
                // session open decides whether to load or replace the thread.
                resume_session: Some(opened.native_session_id),
                reload_launch_config: None,
                native_session_used: opened.native_session_used.load(Ordering::Acquire),
                session_age: opened.started_at.elapsed(),
                notice: BridgeRestartNotice::Unexpected,
            })),
        },
    }
}

const ACP_STDERR_TAIL_BYTES: usize = 16 * 1024;
/// Chatter the Claude bridge logs for SDK events it does not model, for example
/// `Unexpected case: {"type":"vcs_state_changed"}`. It arrives often enough to
/// fill the whole stderr tail and bury the real failure in worker exit records.
const ADAPTER_CHATTER_PREFIX: &str = "Unexpected case: ";
/// Kimi 0.37.x logs this for response-shaped startup frames with a null id.
/// It is adapter routing noise and commonly precedes a useful ACP error.
const KIMI_NULL_RESPONSE_CHATTER: &str = "Got response to unknown request null";

fn unsupported_client_request_report(method: &str) -> String {
    format!(
        "The agent sent the client request {method}, which Hel does not implement. \
         Hel answered with a method-not-found error rather than leaving the agent waiting."
    )
}

/// The part of a bridge stderr tail worth attaching to a failing result.
/// Returns `None` when only adapter chatter was captured, so a failure keeps
/// its own error text instead of gaining misleading context.
fn actionable_stderr_tail(tail: &str) -> Option<String> {
    let kept = tail
        .lines()
        .filter(|line| {
            let line = line.trim();
            !line.starts_with(ADAPTER_CHATTER_PREFIX) && line != KIMI_NULL_RESPONSE_CHATTER
        })
        .collect::<Vec<_>>()
        .join("\n");
    let kept = kept.trim();
    (!kept.is_empty()).then(|| kept.to_owned())
}

async fn emit_runtime_event(
    events: &mpsc::Sender<RuntimeEvent>,
    event: RuntimeEvent,
) -> Result<()> {
    events
        .send(event)
        .await
        .map_err(|_| anyhow!("relay event coordinator stopped"))
}

/// Publish human evidence before handing control back to the harness.
async fn emit_elicitation_resolution(
    events: &mpsc::Sender<RuntimeEvent>,
    turn_context: &mj_transcript::turn_context::TurnContext,
    form: &ElicitationRequest,
    action: &str,
    response: Option<&ElicitationResponse>,
    permission_decision: Option<mj_core::guardian::ManualPermissionDecision>,
) -> Result<()> {
    let permit = events
        .reserve()
        .await
        .map_err(|_| anyhow!("relay event coordinator stopped"))?;
    let reply = response.map(|response| form.reply_text(response));
    let answers = response
        .filter(|response| **response != ElicitationResponse::Cancel)
        .map(|response| form.trusted_answers(response));
    let input = mj_core::guardian::TrustedUserInput::from_elicitation(
        format!("pending:0:{}", form.id),
        &form.id,
        Some(form),
        action,
        permission_decision,
        reply.as_deref(),
        answers.as_deref(),
    );
    let publish = || {
        permit.send(RuntimeEvent::ElicitationResolved {
            elicitation_id: form.id.clone(),
            action: action.to_owned(),
            reply,
            answers,
            permission_decision,
        })
    };
    if let Some(input) = input {
        turn_context.record_pending_trusted_user_input(&form.id, input, publish);
    } else {
        publish();
    }
    Ok(())
}

/// Emit the runtime events for a finished `session/close` request.
///
/// A harness that answers "method not found" does not implement
/// `session/close`, so it has no session state to release and the worker tears
/// its runtime down after this either way. Treat that answer as applied;
/// rejecting it leaves the session stuck in "closing" forever.
async fn emit_close_outcome<T>(
    events: &mpsc::Sender<RuntimeEvent>,
    request_id: String,
    outcome: std::result::Result<T, agent_client_protocol::Error>,
) -> Result<()> {
    match outcome {
        Ok(_) => emit_runtime_event(events, RuntimeEvent::CloseApplied { request_id }).await,
        Err(error) if error.code == agent_client_protocol::ErrorCode::METHOD_NOT_FOUND => {
            emit_runtime_event(
                events,
                RuntimeEvent::Warning {
                    message: "the harness has no session/close method; closing its runtime instead"
                        .into(),
                },
            )
            .await?;
            emit_runtime_event(events, RuntimeEvent::CloseApplied { request_id }).await
        }
        Err(error) => {
            emit_runtime_event(
                events,
                RuntimeEvent::CommandRejected {
                    reason: mj_core::event_outcome::OutcomeReason::CommandFailed,
                    request_id,
                    message: format!("close ACP session: {error}"),
                },
            )
            .await
        }
    }
}

/// Answer for a `terminal/*` request naming a terminal this connection does
/// not have, most often one the agent already released.
fn unknown_terminal_error(terminal_id: &str) -> agent_client_protocol::Error {
    agent_client_protocol::Error::invalid_params().data(serde_json::Value::String(format!(
        "unknown terminal {terminal_id}"
    )))
}

fn terminal_exit_status(exit: &TerminalExit) -> TerminalExitStatus {
    TerminalExitStatus::new()
        .exit_code(exit.exit_code)
        .signal(exit.signal.clone())
}

fn relay_event_channel_error() -> agent_client_protocol::Error {
    agent_client_protocol::Error::internal_error().data(serde_json::Value::String(
        "relay event coordinator stopped".into(),
    ))
}

fn merge_drive_error(result: &mut Result<Option<SessionRestart>>, additional: anyhow::Error) {
    let previous = std::mem::replace(result, Ok(None));
    *result = match previous {
        Ok(_) => Err(additional),
        Err(error) => Err(error.context(format!("additional ACP runtime error: {additional:#}"))),
    };
}

/// What a bridge's stdout may carry, for errors that follow a broken transport.
pub(super) const BRIDGE_STDOUT_RULE: &str = "bridge stdout must contain only JSON-RPC frames once the \
     first frame arrives; non-JSON lines before it are logged and skipped";

/// Passes a bridge's stdout through to the ACP transport, dropping the
/// non-JSON lines a launcher or login shell prints before the bridge's first
/// JSON-RPC frame. Each dropped line is logged. The ACP transport answers every
/// unparsable line with a parse error, and a Kimi launcher's installer output
/// ended a session that way (#1136). From the first frame on, bytes pass
/// through unchanged, so the transport stays strict. A bridge that never sends
/// a frame still fails at the initialize timeout.
pub(super) fn skip_stdout_preamble<R>(stdout: R) -> tokio::io::DuplexStream
where
    R: tokio::io::AsyncRead + Unpin + Send + 'static,
{
    use tokio::io::{AsyncBufReadExt, AsyncWriteExt};

    let (reader, mut writer) = tokio::io::duplex(64 * 1024);
    mj_core::runtime::spawn(async move {
        let mut stdout = tokio::io::BufReader::new(stdout);
        let mut line = Vec::new();
        loop {
            line.clear();
            match stdout.read_until(b'\n', &mut line).await {
                Ok(0) => return,
                Ok(_) => {}
                Err(error) => {
                    tracing::warn!(%error, "read ACP bridge stdout before its first frame");
                    return;
                }
            }
            let text = line.trim_ascii();
            if serde_json::from_slice::<serde_json::Value>(text).is_ok() {
                if writer.write_all(&line).await.is_err() {
                    return;
                }
                break;
            }
            if !text.is_empty() {
                tracing::warn!(
                    line = %String::from_utf8_lossy(text),
                    "skipping non-JSON ACP bridge output before its first JSON-RPC frame"
                );
            }
        }
        if let Err(error) = tokio::io::copy_buf(&mut stdout, &mut writer).await {
            tracing::debug!(%error, "ACP bridge stdout relay ended");
        }
    });
    reader
}

async fn read_stderr_tail(mut stderr: tokio::process::ChildStderr) -> Result<String> {
    let mut tail = Vec::new();
    let mut buffer = [0_u8; 4096];
    loop {
        match stderr.read(&mut buffer).await {
            Ok(0) => break,
            Ok(read) => {
                tail.extend_from_slice(&buffer[..read]);
                if tail.len() > ACP_STDERR_TAIL_BYTES {
                    tail.drain(..tail.len() - ACP_STDERR_TAIL_BYTES);
                }
            }
            Err(error) => {
                return Err(error).context("read ACP bridge stderr");
            }
        }
    }
    Ok(String::from_utf8_lossy(&tail).trim().to_owned())
}

const ACP_BRIDGE_LOST_WARNING: &str = "ACP bridge exited; reloading the native session";
const ACP_BRIDGE_RESTART_WARNING: &str = "ACP bridge restarting; reloading the native session";
const OPENCODE_LOGINS_RELOAD_MESSAGE: &str =
    "The profile's OpenCode logins changed; reloading the session to use them";

#[cfg(all(test, unix))]
pub(crate) mod muse_tests;
#[cfg(test)]
pub(crate) mod tests;
