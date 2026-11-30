//! Mjolnir-owned delegation tools for Claude, Codex, DSH, and OpenCode sessions.

use std::io::{BufRead, Write};
use std::path::{Path, PathBuf};
use std::time::Duration;

use anyhow::{Context, Result, bail};
use serde::{Deserialize, Serialize};
use serde_json::{Value, json};

use mj_core::config::HarnessKind;
use mj_core::subagent::{SubagentMcpRole, SubagentToolAction, SubagentToolRequest};
use mj_core::worker_launch::ReviewChildRole;

/// A child's advice when Mjolnir has not confirmed its report. Calling again
/// is safe: a report that did arrive is refused as already delivered.
const HANDBACK_UNANSWERED_ADVICE: &str = "It may still be recorded; call handback again with the same report. An answer that it was already delivered means the first call arrived.";

/// A review whose preparation outlasts the reply window keeps preparing; no
/// deadline stops it (#1503). Calling again is safe: Mjolnir refuses it while
/// that review prepares or runs, and starts one if that review did not start.
const REVIEW_UNANSWERED_ADVICE: &str = "The review may still be preparing. Call request_review again to find out: it answers that a review is already open while this one prepares or runs, and starts a new review if this one did not start.";

/// What the model is told when Mjolnir has not answered a request: it may
/// still run, so repeating it blindly could spawn a second child or send the
/// same input twice. `list_agents` shows what actually happened.
const UNANSWERED_ADVICE: &str =
    "It may still run; call list_agents to see the children's state before repeating this call.";

const SPAWN_LOOKUP_ADVICE: &str = "Use list_agents to look up this exact request_id in pending_spawns[].request_id or agents[].spawn_request_id before spawning a replacement.";

fn is_spawn(action: &SubagentToolAction) -> bool {
    matches!(
        action,
        SubagentToolAction::Spawn { .. } | SubagentToolAction::SpawnOrchestrator { .. }
    )
}

/// What to do about a request Mjolnir has not answered, for this action.
fn unanswered_advice(action: &SubagentToolAction) -> &'static str {
    match action {
        SubagentToolAction::Handback { .. } => HANDBACK_UNANSWERED_ADVICE,
        SubagentToolAction::Fetch { .. } => {
            "The fetch is safe to repeat; call fetch again for its result."
        }
        SubagentToolAction::RequestReview { .. } => REVIEW_UNANSWERED_ADVICE,
        _ if is_spawn(action) => SPAWN_LOOKUP_ADVICE,
        _ => UNANSWERED_ADVICE,
    }
}

/// What the worker can say about a request the daemon has not answered. The
/// worker sends it with an answer that has no result.
#[derive(Clone, Copy, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct DaemonContact {
    /// Whether the daemon has read the worker's queue since this request
    /// joined it.
    pub picked_up: bool,
    /// Seconds since the daemon last read the queue; absent when it has not
    /// read it since the worker started.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub last_collected_seconds_ago: Option<u64>,
}

impl DaemonContact {
    /// Read it from a worker answer. An older worker does not send it.
    fn from_reply(reply: &Value) -> Option<Self> {
        serde_json::from_value(reply.get("daemon")?.clone()).ok()
    }
}

/// The degraded answer when the worker has taken the request but the daemon
/// has not completed it in time. The request stays queued; the model must
/// check on it itself, because nothing is ever pushed into its conversation.
///
/// A daemon that has not collected the queue for the whole presence grace no
/// longer reaches this path: the worker answers `daemon_unavailable` itself.
fn pending_reply(
    request_id: &str,
    action: &SubagentToolAction,
    daemon: Option<DaemonContact>,
) -> (Value, bool) {
    let status = if daemon.is_some() {
        "Mjolnir picked up this request but has not finished it."
    } else {
        "Mjolnir has not answered this request yet."
    };
    let mut reply = json!({
        "request_id": request_id,
        "accepted": true,
        "note": format!("{status} {}", unanswered_advice(action)),
    });
    if is_spawn(action) {
        reply["status"] = "pending".into();
    }
    (reply, false)
}

/// How long an action may take to be answered. The daemon
/// must notice the queued request, run the action (a spawn may provision a
/// child session) and complete it back to the worker. The worker answers a
/// little sooner by itself, so it can say whether the daemon picked it up.
pub const REPLY_TIMEOUT: Duration = Duration::from_secs(120);

/// The answer to a `close` Mjolnir has not confirmed within the call's budget.
///
/// A close is finished when the child's process tree is gone, which is later
/// than the moment the request was taken: it cancels whatever owned the session,
/// checkpoints, seals the relay and tears the target down. Calling that
/// "accepted" told a parent nothing it could act on, and a parent that then
/// spawned the replacement child stacked both process trees inside one
/// container until it ran out of process slots (#1087). So say what is true —
/// the close may still be running — and name the one tool that can observe the
/// child being gone.
fn still_closing_reply(request_id: &str, child_session_id: &str, reason: &str) -> Value {
    json!({
        "request_id":request_id,
        "child_session_id":child_session_id,
        "closed":false,
        "status":"still_closing",
        "note":reason,
        "next_action":"Use list_agents to observe all of your children. This child may remain in state stopping until teardown reaches stopped. Do not spawn a replacement child before then."
    })
}

/// Calls use the same bounded reply window.
fn reply_timeout(_action: &SubagentToolAction, _harness: Option<HarnessKind>) -> Duration {
    REPLY_TIMEOUT
}

/// Explain an unconfirmed close or a request with no reply.
fn unanswered_reply(
    request_id: &str,
    action: &SubagentToolAction,
    waited: Duration,
) -> (Value, bool) {
    if let SubagentToolAction::CloseAgent { child_session_id } = action {
        return (
            still_closing_reply(
                request_id,
                child_session_id,
                &format!(
                    "Mjolnir did not confirm this close within {} seconds. The close may still be running, so this child is not known to be gone.",
                    waited.as_secs()
                ),
            ),
            false,
        );
    }
    let mut reply = json!({
        "request_id": request_id,
        "error": format!(
            "Mjolnir did not answer this request within {} seconds. {}",
            waited.as_secs(),
            unanswered_advice(action)
        )
    });
    if is_spawn(action) {
        reply["status"] = "confirmation_timed_out".into();
    }
    (reply, true)
}

/// What the model reads for one answer. The daemon and the worker both put the
/// answer's own JSON into `SubagentToolResult.message`, so handing the envelope
/// back would leave the model parsing JSON out of a string inside a wrapper.
/// Unwrap it, keeping `request_id` alongside the answer.
fn model_facing(request_id: &str, result: &Value) -> Value {
    let Some(message) = result.get("message").and_then(Value::as_str) else {
        return result.clone();
    };
    match serde_json::from_str::<Value>(message) {
        Ok(Value::Object(mut payload)) => {
            payload
                .entry("request_id".to_owned())
                .or_insert_with(|| json!(request_id));
            Value::Object(payload)
        }
        _ => result.clone(),
    }
}

/// What a parent's tool set offers, from the worker's launch configuration.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct ParentTools {
    pub oracle: bool,
    /// Whether `spawn` offers the subtle task type. Without it, `spawn` has
    /// no `task_type` and every child uses the straightforward choice.
    pub subtle_subagents: bool,
    /// Whether a top-level parent can start standalone orchestrators.
    pub orchestrators_enabled: bool,
}

impl Default for ParentTools {
    fn default() -> Self {
        Self {
            oracle: false,
            subtle_subagents: true,
            orchestrators_enabled: false,
        }
    }
}

/// Every harness already supplies the worker socket. Its adjacent launch file
/// carries controller-authored settings even when the harness filters its env.
struct ChildReportBudget {
    directory: PathBuf,
    limit: u64,
}

impl ChildReportBudget {
    fn from_launch(launch: &Value) -> Result<Option<Self>> {
        let environment = &launch["environment"];
        let (Some(directory), Some(limit)) = (
            environment[mj_core::subagent::CHILD_REPORT_DIR_ENV].as_str(),
            environment[mj_core::subagent::CHILD_REPORT_LIMIT_ENV].as_str(),
        ) else {
            // Older controllers did not configure a report budget.
            return Ok(None);
        };
        Ok(Some(Self {
            directory: directory.into(),
            limit: limit.parse().context("parse child report byte limit")?,
        }))
    }

    fn note(&self) -> String {
        format!("Report directory limit: {} bytes.", self.limit)
    }

    fn check(&self) -> Result<()> {
        let mut pending = vec![self.directory.clone()];
        let mut total = 0_u64;
        let mut largest = Vec::new();
        while let Some(path) = pending.pop() {
            let metadata = match std::fs::symlink_metadata(&path) {
                Ok(metadata) => metadata,
                Err(error) if error.kind() == std::io::ErrorKind::NotFound => continue,
                Err(error) => {
                    return Err(error)
                        .with_context(|| format!("inspect report {}", path.display()));
                }
            };
            if metadata.is_dir() {
                for entry in std::fs::read_dir(&path)
                    .with_context(|| format!("read report directory {}", path.display()))?
                {
                    pending.push(
                        entry
                            .with_context(|| format!("read report entry in {}", path.display()))?
                            .path(),
                    );
                }
            } else if metadata.is_file() {
                let size = metadata.len();
                total = total.saturating_add(size);
                largest.push((size, path));
                largest.sort_by(|a, b| b.0.cmp(&a.0).then_with(|| a.1.cmp(&b.1)));
                largest.truncate(10);
            }
            // symlink_metadata never follows links, including directory links.
        }
        if total > self.limit {
            let files = largest
                .into_iter()
                .map(|(size, path)| {
                    format!(
                        "  {size} bytes: {}",
                        path.strip_prefix(&self.directory)
                            .unwrap_or(&path)
                            .display()
                    )
                })
                .collect::<Vec<_>>()
                .join("\n");
            bail!(
                "Handback refused: report directory {} holds {total} bytes; limit is {} bytes. Largest files:\n{files}\nDelete build outputs, binaries and downloads; keep only text evidence (logs, tables, findings), then call handback again.",
                self.directory.display(),
                self.limit
            );
        }
        Ok(())
    }
}

pub fn run_mcp_stdio(
    socket: &Path,
    harness: Option<HarnessKind>,
    role: SubagentMcpRole,
    options: ParentTools,
) -> Result<()> {
    let stdin = std::io::stdin();
    run_with_options(
        stdin.lock(),
        std::io::stdout(),
        socket,
        harness,
        role,
        options,
    )
}

/// Serve MCP over `reader`/`writer` against the worker `socket`. Calls are
/// dispatched concurrently, each on its own socket connection, so startup
/// cannot block a later status request. `harness` selects the instructions.
/// `role` picks the tool set: a parent delegates, a child hands back.
#[cfg(test)]
fn run<R: BufRead, W: Write + Send + Sync + 'static>(
    reader: R,
    writer: W,
    socket: &Path,
    harness: Option<HarnessKind>,
    role: SubagentMcpRole,
) -> Result<()> {
    run_with_options(
        reader,
        writer,
        socket,
        harness,
        role,
        ParentTools::default(),
    )
}

fn run_with_options<R: BufRead, W: Write + Send + Sync + 'static>(
    reader: R,
    writer: W,
    socket: &Path,
    harness: Option<HarnessKind>,
    role: SubagentMcpRole,
    mut options: ParentTools,
) -> Result<()> {
    let socket = socket.to_path_buf();
    let launch = read_launch_settings(&socket)?;
    let report_budget = match &launch {
        Some(launch) if matches!(role, SubagentMcpRole::Child | SubagentMcpRole::Orchestrator) => {
            ChildReportBudget::from_launch(launch)?
        }
        _ => None,
    };
    if let Some(launch) = &launch {
        options.oracle |= launch["oracle"] == true;
        options.orchestrators_enabled |= launch["supervisors_enabled"] == true;
    }
    let review_role = launch
        .as_ref()
        .and_then(|launch| launch.get("reviewer_launch"))
        .filter(|launch| !launch.is_null())
        .map(|launch| {
            launch
                .get("role")
                .map_or(Ok(ReviewChildRole::Reviewer), |role| {
                    serde_json::from_value::<ReviewChildRole>(role.clone())
                })
        })
        .transpose()
        .context("read review child MCP output contract")?;
    let review_instructions =
        review_role.map(mj_core::session_instructions::review_child_output_contract);
    let mut tools = role_tool_definitions(role, options);
    if let Some(handback) = tools.iter_mut().find(|tool| tool["name"] == "handback") {
        if let Some(budget) = &report_budget {
            let description = handback["description"].as_str().unwrap();
            handback["description"] = json!(format!("{description} {}", budget.note()));
        }
        if let Some(instructions) = review_instructions {
            handback["description"] = json!(instructions);
            handback["inputSchema"]["properties"]["message"]["description"] = json!(instructions);
        }
    }
    crate::mcp_stdio::serve(
        reader,
        writer,
        crate::mcp_stdio::McpServer {
            instructions: None,
            name: mj_core::subagent::SUBAGENT_MCP_SERVER,
            tools,
            progress_interval: crate::mcp_stdio::PROGRESS_INTERVAL,
            call: move |params: Option<&Value>, progress: &crate::mcp_stdio::Progress| {
                call_with_budget_and_options(
                    &socket,
                    role,
                    params,
                    progress,
                    |action| reply_timeout(action, harness),
                    options,
                    report_budget.as_ref(),
                )
            },
        },
    )
}

#[derive(Deserialize)]
struct CallParams {
    name: String,
    #[serde(default)]
    arguments: Value,
}

/// Reject obsolete arguments rather than silently discarding assignment text.
#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct SpawnArgs {
    #[serde(default)]
    no_github_credentials: bool,
    task_name: String,
    instructions: String,
    /// Required when the subtle type is offered. Without it, the spawn tool
    /// has no task type and a call that omits one is straightforward.
    #[serde(default)]
    task_type: Option<mj_core::subagent::WorkerTaskType>,
    #[serde(default)]
    working_directory: PathBuf,
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct SpawnOrchestratorArgs {
    task_name: String,
    instructions: String,
    target: Option<String>,
    repos: Option<Vec<String>>,
    #[serde(default)]
    no_github_credentials: bool,
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct ListTargetsArgs {}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct ChildArgs {
    child_session_id: String,
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct SendMessageArgs {
    session_id: String,
    message: String,
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct FetchArgs {
    session_id: String,
    path: PathBuf,
    #[serde(default)]
    ls: bool,
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct HandbackArgs {
    message: String,
}

#[cfg(test)]
fn call(
    socket: &Path,
    harness: Option<HarnessKind>,
    role: SubagentMcpRole,
    params: Option<&Value>,
    progress: &crate::mcp_stdio::Progress,
) -> Result<(Value, bool)> {
    call_with_options(
        socket,
        harness,
        role,
        params,
        progress,
        ParentTools::default(),
    )
}

#[cfg(test)]
fn call_with_options(
    socket: &Path,
    harness: Option<HarnessKind>,
    role: SubagentMcpRole,
    params: Option<&Value>,
    progress: &crate::mcp_stdio::Progress,
    options: ParentTools,
) -> Result<(Value, bool)> {
    let launch = read_launch_settings(socket)?;
    let report_budget = if matches!(role, SubagentMcpRole::Child | SubagentMcpRole::Orchestrator) {
        launch
            .as_ref()
            .map(ChildReportBudget::from_launch)
            .transpose()?
            .flatten()
    } else {
        None
    };
    call_with_budget_and_options(
        socket,
        role,
        params,
        progress,
        |action| reply_timeout(action, harness),
        options,
        report_budget.as_ref(),
    )
}

/// Answer one tool call, waiting for the worker as long as `budget` allows
/// for the call's action.
#[cfg(test)]
fn call_with_budget(
    socket: &Path,
    _harness: Option<HarnessKind>,
    role: SubagentMcpRole,
    params: Option<&Value>,
    progress: &crate::mcp_stdio::Progress,
    budget: impl Fn(&SubagentToolAction) -> Duration,
) -> Result<(Value, bool)> {
    call_with_budget_and_options(
        socket,
        role,
        params,
        progress,
        budget,
        ParentTools::default(),
        None,
    )
}

fn call_with_budget_and_options(
    socket: &Path,
    role: SubagentMcpRole,
    params: Option<&Value>,
    progress: &crate::mcp_stdio::Progress,
    budget: impl Fn(&SubagentToolAction) -> Duration,
    options: ParentTools,
    report_budget: Option<&ChildReportBudget>,
) -> Result<(Value, bool)> {
    let params: CallParams = serde_json::from_value(params.cloned().context("missing params")?)?;
    if !role
        .tool_names(options.oracle, options.orchestrators_enabled)
        .contains(&params.name.as_str())
    {
        bail!("unknown sub-agent tool {:?} for {role}", params.name);
    }
    let action = match params.name.as_str() {
        "fetch" => {
            let args: FetchArgs = serde_json::from_value(params.arguments)?;
            SubagentToolAction::Fetch {
                session_id: args.session_id,
                path: args.path,
                ls: args.ls,
            }
        }
        "spawn_worker" => {
            if ["files", "context"]
                .iter()
                .any(|key| params.arguments.get(key).is_some())
            {
                bail!(
                    "spawn no longer accepts files or context; put context and file, symbol, line-range or earlier-report pointers in instructions"
                );
            }
            let args: SpawnArgs = serde_json::from_value(params.arguments)?;
            let instructions = args.instructions.trim();
            if instructions.is_empty() {
                bail!("spawn instructions cannot be empty");
            }
            // An absolute path stands alone, so it still works after the
            // parent's own directory was deleted or renamed.
            let resolved_working_directory = if args.working_directory.is_absolute() {
                args.working_directory.clone()
            } else {
                let parent_directory = std::env::current_dir().context(
                    "the parent's working directory is gone; pass an absolute working_directory",
                )?;
                if args.working_directory.as_os_str().is_empty() {
                    parent_directory
                } else {
                    mj_core::target_path::join(&parent_directory, &args.working_directory)
                }
            };
            if !resolved_working_directory.is_dir() {
                bail!(
                    "spawn working directory {} does not exist or is not a directory; pass an existing directory (relative paths resolve against the parent's working directory)",
                    resolved_working_directory.display()
                );
            }
            // A subtle request without a subtle choice still reaches the
            // daemon: the configuration may have gained one since launch.
            let task_type = match args.task_type {
                Some(task_type) => task_type,
                None if !options.subtle_subagents => {
                    mj_core::subagent::WorkerTaskType::Straightforward
                }
                None => bail!("missing field `task_type`"),
            };
            SubagentToolAction::Spawn {
                no_github_credentials: args.no_github_credentials,
                task_name: args.task_name,
                instructions: instructions.to_owned(),
                task_type: task_type.into(),
                working_directory: args.working_directory,
                // Legacy accepted requests keep these wire fields; new calls omit them.
                context: None,
                files: Vec::new(),
            }
        }
        "spawn_orchestrator" => {
            let args: SpawnOrchestratorArgs = serde_json::from_value(params.arguments)?;
            let instructions = args.instructions.trim();
            if instructions.is_empty() {
                bail!("spawn_orchestrator instructions cannot be empty");
            }
            SubagentToolAction::SpawnOrchestrator {
                task_name: args.task_name,
                instructions: instructions.to_owned(),
                target: args.target,
                repos: args.repos,
                no_github_credentials: args.no_github_credentials,
            }
        }
        "ask_oracle" => SubagentToolAction::AskOracle {
            message: serde_json::from_value::<AskOracleArgs>(params.arguments)?.message,
        },
        "list_agents" => SubagentToolAction::ListAgents,
        "list_targets" => {
            if !params.arguments.is_null() {
                let _: ListTargetsArgs = serde_json::from_value(params.arguments)?;
            }
            SubagentToolAction::ListTargets
        }
        "send_message" => {
            if params.arguments.get("child_session_id").is_some() {
                bail!("unknown parameter `child_session_id`; use `session_id`");
            }
            let args: SendMessageArgs = serde_json::from_value(params.arguments)?;
            SubagentToolAction::SendMessage {
                child_session_id: args.session_id,
                message: args.message,
            }
        }
        "close" => {
            let args: ChildArgs = serde_json::from_value(params.arguments)?;
            SubagentToolAction::CloseAgent {
                child_session_id: args.child_session_id,
            }
        }
        "handback" => {
            if let Some(budget) = report_budget
                && let Err(error) = budget.check()
            {
                return Ok((json!({"error": format!("{error:#}")}), true));
            }
            let args: HandbackArgs = serde_json::from_value(params.arguments)?;
            SubagentToolAction::Handback {
                message: args.message,
            }
        }
        other => bail!("unknown sub-agent tool {other:?}"),
    };
    execute(socket, action, progress, budget)
}

/// Send one action to the worker's request queue and turn its answer into what
/// the model reads. Both MCP servers use it, so every tool shares one path to
/// the daemon.
fn execute(
    socket: &Path,
    action: SubagentToolAction,
    progress: &crate::mcp_stdio::Progress,
    budget: impl Fn(&SubagentToolAction) -> Duration,
) -> Result<(Value, bool)> {
    // Each call is its own request. The id keeps the worker's queue and the
    // daemon from running one request twice; it is never the model's to set.
    let request_id = mj_core::state::new_session_id()?;
    let timeout = budget(&action);
    let request = SubagentToolRequest {
        originating_command_id: None,
        request_id: request_id.clone(),
        created_at_ms: mj_core::clock::epoch_millis(),
        action,
    };
    let Some(reply) = send(socket, &request, timeout, progress)? else {
        return Ok(unanswered_reply(&request_id, &request.action, timeout));
    };
    if let Some(result) = reply.get("result").filter(|value| !value.is_null()) {
        return Ok((
            model_facing(&request_id, result),
            result
                .get("is_error")
                .and_then(Value::as_bool)
                .unwrap_or(false),
        ));
    }
    let daemon = DaemonContact::from_reply(&reply);
    if let SubagentToolAction::CloseAgent { child_session_id } = &request.action {
        return Ok((
            still_closing_reply(
                &request_id,
                child_session_id,
                "Mjolnir took this close but has not confirmed it, so this child is not known to be gone.",
            ),
            false,
        ));
    }
    Ok(pending_reply(&request_id, &request.action, daemon))
}

/// Send the request and wait for the worker's answer, reporting progress while
/// it is outstanding. `None` means the worker did not answer within `timeout`.
///
/// The exchange runs on its own thread so this one can keep reporting: a
/// harness can abandon a silent request before a long operation finishes.
fn send(
    socket: &Path,
    request: &SubagentToolRequest,
    timeout: Duration,
    progress: &crate::mcp_stdio::Progress,
) -> Result<Option<Value>> {
    let started = std::time::Instant::now();
    let (sender, receiver) = std::sync::mpsc::channel();
    let exchange = {
        let socket = socket.to_path_buf();
        let request = request.clone();
        std::thread::spawn(move || {
            let reply: Result<Option<Value>> =
                crate::mcp_stdio::socket_request(&socket, &request, "sub-agent", timeout);
            if reply
                .as_ref()
                .ok()
                .and_then(|reply| reply.as_ref())
                .is_some_and(|reply| reply["acknowledgment_required"] == true)
            {
                match crate::mcp_stdio::socket_request::<_, Value>(
                    &socket,
                    &serde_json::json!({"acknowledge_result": request.request_id}),
                    "sub-agent reply acknowledgment",
                    Duration::from_secs(2),
                ) {
                    Ok(Some(reply)) if reply["accepted"] == true => {}
                    Ok(_) => tracing::warn!(
                        "sub-agent reply acknowledgment was not confirmed; its body remains durable"
                    ),
                    Err(error) => {
                        tracing::warn!(%error, "could not acknowledge sub-agent reply; its body remains durable")
                    }
                }
            }
            let _ = sender.send(reply);
        })
    };
    let answer = loop {
        match receiver.recv_timeout(progress.interval()) {
            Ok(answer) => break answer,
            Err(std::sync::mpsc::RecvTimeoutError::Timeout) => {
                progress.notify(
                    started.elapsed().as_secs(),
                    None,
                    "Mjolnir is processing this request",
                );
            }
            Err(std::sync::mpsc::RecvTimeoutError::Disconnected) => {
                anyhow::bail!("the sub-agent socket thread ended without a result")
            }
        }
    };
    if exchange.join().is_err() {
        anyhow::bail!("the sub-agent socket thread panicked");
    }
    answer
}

#[cfg(test)]
fn tool_definitions(_harness: Option<HarnessKind>) -> Vec<Value> {
    tool_definitions_with_options(_harness, ParentTools::default())
}

/// How `spawn` opens when the parent chooses between two task types.
const SPAWN_TWO_TASK_TYPES: &str = "Start a child in your target and filesystem using the task type's configured model and effort. Use `task_type` `straightforward` for bounded work with one clear path: mapping code, running exact build, test, or gate commands, and small mechanical edits. Use `subtle` for multi-file implementation (even from a settled design), multi-stage operational runs or troubleshooting, ambiguous diagnosis, design choices, and work with a high risk of subtle bugs. A subtle task gets a smarter, more expensive agent. Judge by scope and branching, not brief length or command runtime. Escalate stalled or incomplete `straightforward` work to `subtle` after one correction.";

/// How `spawn` opens when only the straightforward type is configured: the
/// parent delegates straightforward work and keeps work needing judgment.
const SPAWN_ONE_TASK_TYPE: &str = "Start a child in your target and filesystem using the configured model and effort. Delegate straightforward work: bounded tasks with a single clear path, including locating and mapping code, running exact build, test, or gate commands, and small mechanical edits. Keep multi-file implementation, troubleshooting, ambiguous diagnosis, design choices, and changes with a high risk of hard-to-detect bugs yourself. Judge by scope and branching, not brief length or command runtime.";

/// The parent's `spawn` tool. With only the straightforward type configured
/// there is no choice to make, so it has no `task_type`.
fn spawn_tool(subtle_subagents: bool) -> Value {
    let (lead, selection) = if subtle_subagents {
        (
            SPAWN_TWO_TASK_TYPES,
            "the task type's configured model and effort",
        )
    } else {
        (SPAWN_ONE_TASK_TYPE, "the configured model and effort")
    };
    let mut properties = json!({
        "no_github_credentials":{"type":"boolean","description":"Withhold GitHub credentials from this child and its descendants. A parent's credential opt-out is always inherited."},
        "task_name":{"type":"string"},
        "instructions":{"type":"string","description":"The assignment, context, constraints and required evidence. Point to relevant files, symbols, line ranges and earlier reports; the child reads them in the shared filesystem."},
        "working_directory":{"type":"string","description":"Launch directory on the parent's target. Absolute paths are used as-is; relative paths resolve against the parent's working directory. The directory must exist. Defaults to the parent's working directory."}
    });
    let mut required = vec!["task_name", "instructions"];
    if subtle_subagents {
        properties["task_type"] = json!({
            "type":"string",
            "enum":["straightforward","subtle"],
            "description":"`straightforward` is for bounded work with a single clear path, such as locating and mapping code, running exact build, test, or gate commands, and small mechanical edits. `subtle` gets a smarter, more expensive agent for multi-file implementation, multi-stage operational runs or troubleshooting, ambiguous diagnosis, design choices, or work with a high risk of subtle bugs."
        });
        required.push("task_type");
    }
    tool(
        "spawn_worker",
        &format!(
            "{lead} Returns child_session_id and report_dir immediately; registration does not mean startup succeeded. Reports and startup errors arrive as messages from Mjolnir; use list_agents for status. Reports are short and point to files in report_dir. Supply the assignment and file, symbol, line-range or earlier-report pointers in instructions. Use send_message for follow-up work when an idle child's context helps. Mjolnir selects an enabled profile with the most quota, API-priced profiles last, supporting {selection}. An unavailable model, effort or login is an error, never replaced by another selection. Only children holding processes count against the live children limit; finished children are parked. Close children you no longer need, including failed children after reading the error. Failed-start cleanup must finish before a replacement can use its slot. A child whose record is in error, lost or stopped cannot be re-prompted; a child whose last turn failed can: send_message resumes it. A login the provider has refused stays unavailable until repaired with `mj login`."
        ),
        json!({
            "type":"object",
            "properties":properties,
            "required":required,"additionalProperties":false
        }),
    )
}

#[cfg(test)]
fn tool_definitions_with_options(
    _harness: Option<HarnessKind>,
    options: ParentTools,
) -> Vec<Value> {
    role_tool_definitions(SubagentMcpRole::Parent, options)
}

fn role_tool_definitions(role: SubagentMcpRole, options: ParentTools) -> Vec<Value> {
    role.tool_names(options.oracle, options.orchestrators_enabled)
        .into_iter()
        .map(|name| match name {
            "spawn_worker" => spawn_tool(options.subtle_subagents),
            "spawn_orchestrator" => tool(
                name,
                "Start an orchestrator in its own environment. Use list_targets to choose an enabled target. Omit target to use your target. Omit repos to inherit your project's bundle, image and tooling. Supply repos to create or reuse a project bundle for those URLs. Bare targets require an existing directory, so choose a container target for URL-only repos. Use list_agents for startup status and the report directory, then fetch remote files before closing. Close checkpoints tracked commits, discards untracked files, and tears down the container and report directory.",
                json!({"type":"object","properties":{
                    "task_name":{"type":"string"},
                    "instructions":{"type":"string"},
                    "target":{"type":"string"},
                    "repos":{"type":"array","items":{"type":"string"}},
                    "no_github_credentials":{"type":"boolean"}
                },"required":["task_name","instructions"],"additionalProperties":false}),
            ),
            "list_agents" => read_only(tool(
            "list_agents",
            "List this parent's Mjolnir child sessions and status, including each resolved effort, pending_messages and recent message_deliveries. Each delivery says whether it used mailbox or turn routing. A failed delivery does not change the child's state. A child whose last turn failed and whose entry has promptable true can be resumed with send_message. A finished child has parked true when its worker was stopped; parking stops the harness and the processes under it, and a detached process may keep running. An entry has facts when Mjolnir recorded what the child's worker observed: facts.finish lists the processes the child's agent had left running and its working tree when its turn ended. The facts are Mjolnir's observation, not the child's claim; read them against its report. A refused login reports failure kind login_invalid; its output names `mj login` and is not about the task.",
            json!({"type":"object","additionalProperties":false}),
        )),
            "list_targets" => read_only(tool(
                name,
                "List enabled execution targets, their default container sizes, and recent and hourly host capacity observations.",
                json!({"type":"object","properties":{},"additionalProperties":false}),
            )),
            "close" => tool(
                name,
                "Stop a child by its full ID or unique hexadecimal prefix of at least 8 characters, retaining its conversation. Closing a standalone orchestrator checkpoints tracked commits, discards untracked files, and tears down the container and report directory. A borrowed worker's report directory is kept. Closed children cannot receive messages. If cleanup is pending, use list_agents to confirm the child is stopped before replacing it.",
                json!({"type":"object","properties":{"child_session_id":{"type":"string"}},"required":["child_session_id"],"additionalProperties":false}),
            ),
            "fetch" => fetch_tool(),
            "send_message" => send_message_tool(),
            "handback" => handback_tool(),
            "ask_oracle" => ask_oracle_tool(),
            _ => unreachable!("unknown capability {name}"),
        })
        .collect()
}

// Treat fields from older or newer launch files as optional.
fn read_launch_settings(socket: &Path) -> Result<Option<Value>> {
    let path = socket.with_file_name("launch.json");
    match std::fs::read(&path) {
        Ok(bytes) => serde_json::from_slice(&bytes)
            .map(Some)
            .with_context(|| format!("parse {}", path.display())),
        Err(error) if error.kind() == std::io::ErrorKind::NotFound => Ok(None),
        Err(error) => Err(error).with_context(|| format!("read {}", path.display())),
    }
}

fn ask_oracle_tool() -> Value {
    tool(
        "ask_oracle",
        "Consult a strong read-only advisor about a decision before you commit to it. Consult when a choice is hard to reverse or affects more than your change, and you cannot state what it must satisfy, why your choice satisfies each requirement (beyond \"tests pass\"), and what would fail if you were wrong. Also consult before giving up, escalating to a human, or a third attempt at something that failed twice. Check facts yourself first; never use it for routine work. Send the decision, options, and evidence. The oracle remembers your earlier questions and its answers, so a follow-up can build on them.",
        json!({"type":"object","properties":{"message":{"type":"string","description":"The decision, the options and your evidence, with file, symbol and line pointers. The oracle reads the shared workspace but not your conversation."}},"required":["message"],"additionalProperties":false}),
    )
}

#[derive(serde::Deserialize)]
#[serde(deny_unknown_fields)]
struct AskOracleArgs {
    message: String,
}

/// The tools of the separate `mj-review` server.
fn review_tool_definitions() -> Vec<Value> {
    vec![
        tool(
            "request_review",
            "Request review of committed work before pushing. Reviews HEAD of each worktree in `paths` together, in one review (default: the repository that contains your working directory). The verdict arrives later as a Mjolnir message.",
            json!({"type":"object","properties":{"paths":{"type":"array","minItems":1,"items":{"type":"string"},"description":"Worktrees of workspace repositories to review together."}},"additionalProperties":false}),
        ),
        tool(
            "override_review",
            "Record before-push review findings you will not fix. Pass one entry per finding: the finding in your words and why you will not fix it. Call it as soon as the verdict arrives, before committing any change; it applies only to the exact reviewed commits and is refused once they change. Later reviews are told not to report these findings again. It allows pushing the reviewed commits, but does not move the review baseline. When more than one verdict is outstanding, pass `path`, a worktree that verdict covers.",
            json!({
                "type":"object",
                "properties":{"overrides":{
                    "type":"array",
                    "minItems":1,
                    "items":{
                        "type":"object",
                        "properties":{
                            "finding":{"type":"string","description":"The finding, in enough words that a later reviewer recognizes it."},
                            "reason":{"type":"string","description":"Why this finding does not need fixing."}
                        },
                        "required":["finding","reason"],
                        "additionalProperties":false
                    }
                },
                "path":{"type":"string","description":"A worktree the outstanding verdict covers. Needed only when more than one verdict is outstanding."}},
                "required":["overrides"],
                "additionalProperties":false
            }),
        ),
        tool(
            "set_baseline",
            "Mark commits through `commit` as reviewed, so later reviews cover only later changes. Accepted only for a commit whose tree a review has passed, clean or by override_review. A clean review already does this. Pass `path` for another worktree.",
            json!({
                "type":"object",
                "properties":{
                    "commit":{"type":"string","description":"The reviewed commit; commits through it are marked reviewed."},
                    "path":{"type":"string","description":"A worktree of a workspace repository (default: the session working directory)."}
                },
                "required":["commit"],
                "additionalProperties":false
            }),
        ),
    ]
}

#[derive(serde::Deserialize)]
#[serde(deny_unknown_fields)]
struct RequestReviewArgs {
    paths: Option<Vec<String>>,
}

#[derive(serde::Deserialize)]
#[serde(deny_unknown_fields)]
struct OverrideReviewArgs {
    overrides: Vec<OverrideEntry>,
    path: Option<String>,
}

#[derive(serde::Deserialize)]
#[serde(deny_unknown_fields)]
struct OverrideEntry {
    finding: String,
    reason: String,
}

#[derive(serde::Deserialize)]
#[serde(deny_unknown_fields)]
struct SetReviewBaselineArgs {
    commit: String,
    path: Option<String>,
}

/// Build the action for one review tool call, refusing empty values.
fn review_action(name: &str, arguments: Value) -> Result<SubagentToolAction> {
    Ok(match name {
        "request_review" => {
            if arguments.get("path").is_some() {
                bail!("request_review now takes `paths`, a list of worktrees to review together");
            }
            let paths = serde_json::from_value::<RequestReviewArgs>(arguments)?.paths;
            if paths.as_ref().is_some_and(Vec::is_empty) {
                bail!(
                    "request_review paths cannot be empty; omit it for the repository of your working directory"
                );
            }
            let paths = paths.unwrap_or_default();
            if paths.iter().any(|path| path.trim().is_empty()) {
                bail!("request_review paths cannot contain an empty path");
            }
            SubagentToolAction::RequestReview { paths }
        }
        "override_review" => {
            if arguments.get("reason").is_some() && arguments.get("overrides").is_none() {
                bail!(
                    "override_review now takes `overrides`, a list of {{finding, reason}} entries, one per finding you will not fix"
                );
            }
            let args: OverrideReviewArgs = serde_json::from_value(arguments)?;
            if args.overrides.is_empty() {
                bail!("override_review needs at least one entry in `overrides`");
            }
            let mut overrides = Vec::with_capacity(args.overrides.len());
            for (index, entry) in args.overrides.iter().enumerate() {
                let number = index + 1;
                let finding = entry.finding.trim();
                if finding.is_empty() {
                    bail!("override_review overrides[{number}].finding cannot be empty");
                }
                let reason = entry.reason.trim();
                if reason.is_empty() {
                    bail!("override_review overrides[{number}].reason cannot be empty");
                }
                overrides.push(mj_core::subagent::ReviewOverride {
                    finding: finding.to_owned(),
                    reason: reason.to_owned(),
                });
            }
            let path = match args.path {
                Some(path) if path.trim().is_empty() => {
                    bail!(
                        "override_review path cannot be empty; omit it when one verdict is outstanding"
                    )
                }
                other => other,
            };
            SubagentToolAction::OverrideReview { overrides, path }
        }
        "set_baseline" => {
            let args: SetReviewBaselineArgs = serde_json::from_value(arguments)?;
            let commit = args.commit.trim();
            if commit.is_empty() {
                bail!("set_baseline commit cannot be empty");
            }
            let path = match args.path {
                Some(path) if path.trim().is_empty() => {
                    bail!(
                        "set_baseline path cannot be empty; omit it for the session working directory"
                    )
                }
                other => other,
            };
            SubagentToolAction::SetReviewBaseline {
                commit: commit.to_owned(),
                path,
            }
        }
        other => bail!("unknown review tool {other:?}"),
    })
}

/// Answer one call to the review server.
fn call_review(
    socket: &Path,
    params: Option<&Value>,
    progress: &crate::mcp_stdio::Progress,
    budget: impl Fn(&SubagentToolAction) -> Duration,
) -> Result<(Value, bool)> {
    let params: CallParams = serde_json::from_value(params.cloned().context("missing params")?)?;
    if !mj_core::subagent::REVIEW_MCP_TOOLS.contains(&params.name.as_str()) {
        bail!("unknown review tool {:?}", params.name);
    }
    let action = review_action(&params.name, params.arguments)?;
    execute(socket, action, progress, budget)
}

/// Serve the before-push review tools over MCP stdio as `mj-review`. The tools
/// reach the controller through the same worker queue as `mj-agents`.
pub fn run_review_mcp_stdio(
    socket: &Path,
    harness: Option<HarnessKind>,
    role: SubagentMcpRole,
) -> Result<()> {
    let stdin = std::io::stdin();
    run_review(stdin.lock(), std::io::stdout(), socket, harness, role)
}

fn run_review<R: BufRead, W: Write + Send + Sync + 'static>(
    reader: R,
    writer: W,
    socket: &Path,
    harness: Option<HarnessKind>,
    _role: SubagentMcpRole,
) -> Result<()> {
    let socket = socket.to_path_buf();
    crate::mcp_stdio::serve(
        reader,
        writer,
        crate::mcp_stdio::McpServer {
            instructions: None,
            name: mj_core::subagent::REVIEW_MCP_SERVER,
            tools: review_tool_definitions(),
            progress_interval: crate::mcp_stdio::PROGRESS_INTERVAL,
            call: move |params: Option<&Value>, progress: &crate::mcp_stdio::Progress| {
                call_review(&socket, params, progress, |action| {
                    reply_timeout(action, harness)
                })
            },
        },
    )
}

fn send_message_tool() -> Value {
    tool(
        "send_message",
        "Send a message to another Mjolnir session, including managed children, by `session_id`, using its full ID or a unique case-insensitive hexadecimal prefix of at least 8 characters. Mjolnir refuses your own session, an unknown or destroyed target, and a stopped (suspended) target. A parked child is restarted before delivery. The parked child starts a turn and can take tens of seconds. Peer mailbox delivery requires a protocol-36 worker. Supported mid-turn harnesses, including OpenAI-backed Codex, deliver to a busy recipient at the next tool boundary without turn cancellation. Codex using the DeepSeek API receives the message after the current turn ends to preserve provider tool-call ordering. An idle recipient wakes. When mailbox delivery is unavailable, Mjolnir queues a turn. A session that is still starting accepts the message and queues it until startup ends. If startup fails, you are told the message was not delivered. The response includes the resolved full session ID and delivery timing when the worker reports it. The recipient sees your full session ID and a reply instruction; they can use send_message with that ID or its unique prefix. Do not poll, and do not resend an acknowledged message.",
        json!({
            "type":"object",
            "properties":{
                "session_id":{"type":"string","description":"Full ID or unique case-insensitive hexadecimal prefix (at least 8 characters) of a Mjolnir session, including managed children."},
                "message":{"type":"string"}
            },
            "required":["session_id","message"],
            "additionalProperties":false
        }),
    )
}

fn fetch_tool() -> Value {
    read_only(tool(
        "fetch",
        "Copy a file or directory from a Mjolnir session's target into your target's temporary directory, like `mj fetch`. Returns the local path, source path, kind and byte count; directories are saved as zip archives. Set ls to true to return a structured listing with sizes and modification times instead. Relative paths resolve in the source session's working directory; absolute paths must lie in its workspace, sub-agent reports or temporary directory. Symlinks cannot escape those boundaries.",
        json!({"type":"object","properties":{
            "session_id":{"type":"string","description":"Source session's full ID."},
            "path":{"type":"string","description":"File or directory on the source session's target."},
            "ls":{"type":"boolean","description":"List the path instead of copying its content.","default":false}
        },"required":["session_id","path"],"additionalProperties":false}),
    ))
}

#[cfg(test)]
fn child_tool_definitions() -> Vec<Value> {
    role_tool_definitions(SubagentMcpRole::Child, ParentTools::default())
}

fn handback_tool() -> Value {
    read_only(tool(
        "handback",
        &format!(
            "Hand back once, as your last action. Repeats in one turn are refused. {}",
            mj_core::subagent::HANDBACK_REPORT_RULES.as_str()
        ),
        json!({"type":"object","properties":{"message":{"type":"string","description":format!("Your report, at most {} characters for workers or {} for oracles and reviewers; details go in files in your report directory.", mj_core::subagent::SubagentKind::Worker.max_handback_chars(), mj_core::subagent::SubagentKind::Oracle.max_handback_chars())}},"required":["message"],"additionalProperties":false}),
    ))
}

fn tool(name: &str, description: &str, input_schema: Value) -> Value {
    json!({"name":name,"description":description,"inputSchema":input_schema})
}

/// Marks a tool that changes nothing. Claude's plan mode asks before every MCP
/// tool without this hint, even one its allowed tools list names.
fn read_only(mut tool: Value) -> Value {
    tool["annotations"] = json!({"readOnlyHint":true});
    tool
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::sync::{Arc, Mutex};

    fn test_call_with_options(
        socket: &Path,
        _harness: Option<HarnessKind>,
        role: SubagentMcpRole,
        params: Option<&Value>,
        progress: &crate::mcp_stdio::Progress,
        budget: impl Fn(&SubagentToolAction) -> Duration,
        options: ParentTools,
    ) -> Result<(Value, bool)> {
        call_with_budget_and_options(socket, role, params, progress, budget, options, None)
    }

    const PARENT_WITHOUT_ORACLE: ParentTools = ParentTools {
        oracle: false,
        subtle_subagents: true,
        orchestrators_enabled: false,
    };

    const STRAIGHTFORWARD_ONLY: ParentTools = ParentTools {
        oracle: false,
        subtle_subagents: false,
        orchestrators_enabled: false,
    };

    fn spawn_definition(options: ParentTools) -> Value {
        tool_definitions_with_options(None, options)
            .into_iter()
            .find(|tool| tool["name"] == "spawn_worker")
            .unwrap()
    }

    #[test]
    fn spawn_offering_both_task_types_keeps_its_description() {
        let spawn = spawn_definition(ParentTools::default());
        assert_eq!(
            spawn["description"],
            "Start a child in your target and filesystem using the task type's configured model and effort. Use `task_type` `straightforward` for bounded work with one clear path: mapping code, running exact build, test, or gate commands, and small mechanical edits. Use `subtle` for multi-file implementation (even from a settled design), multi-stage operational runs or troubleshooting, ambiguous diagnosis, design choices, and work with a high risk of subtle bugs. A subtle task gets a smarter, more expensive agent. Judge by scope and branching, not brief length or command runtime. Escalate stalled or incomplete `straightforward` work to `subtle` after one correction. Returns child_session_id and report_dir immediately; registration does not mean startup succeeded. Reports and startup errors arrive as messages from Mjolnir; use list_agents for status. Reports are short and point to files in report_dir. Supply the assignment and file, symbol, line-range or earlier-report pointers in instructions. Use send_message for follow-up work when an idle child's context helps. Mjolnir selects an enabled profile with the most quota, API-priced profiles last, supporting the task type's configured model and effort. An unavailable model, effort or login is an error, never replaced by another selection. Only children holding processes count against the live children limit; finished children are parked. Close children you no longer need, including failed children after reading the error. Failed-start cleanup must finish before a replacement can use its slot. A child whose record is in error, lost or stopped cannot be re-prompted; a child whose last turn failed can: send_message resumes it. A login the provider has refused stays unavailable until repaired with `mj login`."
        );
        let task_type = &spawn["inputSchema"]["properties"]["task_type"];
        assert_eq!(task_type["enum"], json!(["straightforward", "subtle"]));
        let description = task_type["description"].as_str().unwrap();
        assert!(
            description.contains("`straightforward` is for bounded work with a single clear path")
        );
        assert!(description.contains(
            "multi-file implementation, multi-stage operational runs or troubleshooting"
        ));
        assert!(!description.contains("`orchestrator`"));
    }

    #[test]
    fn spawn_with_only_straightforward_offers_no_task_type() {
        let spawn = spawn_definition(STRAIGHTFORWARD_ONLY);
        let description = spawn["description"].as_str().unwrap();
        assert!(!description.contains("task_type"), "{description}");
        assert!(!description.contains("subtle"), "{description}");
        assert!(!description.contains("task type"), "{description}");
        assert!(
            description.starts_with(
                "Start a child in your target and filesystem using the configured model and effort. Delegate straightforward work: "
            ),
            "{description}"
        );
        assert!(
            description.contains("Keep multi-file implementation, troubleshooting, ambiguous diagnosis, design choices, and changes with a high risk of hard-to-detect bugs yourself."),
            "{description}"
        );
        assert!(
            spawn["inputSchema"]["properties"]
                .get("task_type")
                .is_none()
        );
        assert_eq!(
            spawn["inputSchema"]["required"],
            json!(["task_name", "instructions"])
        );
    }

    #[test]
    fn observations_are_read_only() {
        let read_only = tool_definitions(None)
            .into_iter()
            .filter(|tool| tool["annotations"]["readOnlyHint"] == true)
            .map(|tool| tool["name"].clone())
            .collect::<Vec<_>>();
        assert_eq!(read_only, vec![json!("list_agents"), json!("fetch")]);
    }

    #[test]
    fn handback_is_read_only_so_plan_mode_reviewers_can_report() {
        let tools = child_tool_definitions();
        assert_eq!(tools[0]["name"], "handback");
        assert_eq!(tools[0]["annotations"]["readOnlyHint"], true);
    }

    #[test]
    fn spawn_offering_both_task_types_requires_one() {
        let error = call(
            Path::new("unused.sock"),
            None,
            SubagentMcpRole::Parent,
            Some(
                &json!({"name":"spawn_worker", "arguments":{"task_name":"t", "instructions":"i"}}),
            ),
            &crate::mcp_stdio::Progress::silent(Duration::from_secs(1)),
        )
        .unwrap_err();
        assert!(
            error.to_string().contains("missing field `task_type`"),
            "{error:#}"
        );
    }

    #[cfg(unix)]
    #[test]
    fn spawn_with_only_straightforward_sends_straightforward() {
        use std::io::{BufRead, BufReader, Write};
        use std::os::unix::net::UnixListener;
        let directory = tempfile::tempdir().unwrap();
        let socket = directory.path().join("subagents.sock");
        let listener = UnixListener::bind(&socket).unwrap();
        let worker = std::thread::spawn(move || {
            let (stream, _) = listener.accept().unwrap();
            let mut reader = BufReader::new(stream);
            let mut line = String::new();
            reader.read_line(&mut line).unwrap();
            let request: SubagentToolRequest = serde_json::from_str(&line).unwrap();
            assert!(matches!(
                request.action,
                SubagentToolAction::Spawn {
                    task_type: mj_core::subagent::SubagentTaskType::Straightforward,
                    no_github_credentials: true,
                    ..
                }
            ));
            reader
                .into_inner()
                .write_all(b"{\"result\":{\"child_session_id\":\"child\"}}\n")
                .unwrap();
        });
        let (value, is_error) = test_call_with_options(
            &socket,
            None,
            SubagentMcpRole::Parent,
            Some(&json!({"name":"spawn_worker", "arguments":{"task_name":"t", "instructions":"i", "no_github_credentials":true}})),
            &crate::mcp_stdio::Progress::silent(Duration::from_secs(1)),
            |_| Duration::from_secs(5),
            STRAIGHTFORWARD_ONLY,
        )
        .unwrap();
        worker.join().unwrap();
        assert!(!is_error, "{value}");
        assert_eq!(value["child_session_id"], "child");
    }

    #[cfg(unix)]
    // Hard-won: 32d96d199: sessions without delegation could not request push reviews under their own role.
    #[test]
    fn review_tools_send_durable_actions_through_the_same_request_path() {
        use std::io::{BufRead, BufReader, Write};
        use std::os::unix::net::UnixListener;
        for (params, action) in [
            (
                json!({"name":"request_review","arguments":{"paths":["/workspace","/other"]}}),
                SubagentToolAction::RequestReview {
                    paths: vec!["/workspace".into(), "/other".into()],
                },
            ),
            (
                json!({"name":"request_review","arguments":{}}),
                SubagentToolAction::RequestReview { paths: Vec::new() },
            ),
            (
                json!({"name":"override_review","arguments":{"overrides":[
                    {"finding":"  the parser accepts a bare tab ","reason":" it is a documented extension "},
                    {"finding":"error text names the wrong file","reason":"the file is generated"}
                ]}}),
                SubagentToolAction::OverrideReview {
                    overrides: vec![
                        mj_core::subagent::ReviewOverride {
                            finding: "the parser accepts a bare tab".into(),
                            reason: "it is a documented extension".into(),
                        },
                        mj_core::subagent::ReviewOverride {
                            finding: "error text names the wrong file".into(),
                            reason: "the file is generated".into(),
                        },
                    ],
                    path: None,
                },
            ),
            (
                json!({"name":"set_baseline","arguments":{"commit":" abc1234 ","path":"/other"}}),
                SubagentToolAction::SetReviewBaseline {
                    commit: "abc1234".into(),
                    path: Some("/other".into()),
                },
            ),
            (
                json!({"name":"set_baseline","arguments":{"commit":"abc1234"}}),
                SubagentToolAction::SetReviewBaseline {
                    commit: "abc1234".into(),
                    path: None,
                },
            ),
        ] {
            let directory = tempfile::tempdir().unwrap();
            let socket = directory.path().join("subagents.sock");
            let listener = UnixListener::bind(&socket).unwrap();
            let worker = std::thread::spawn(move || {
                let (stream, _) = listener.accept().unwrap();
                let mut reader = BufReader::new(stream);
                let mut line = String::new();
                reader.read_line(&mut line).unwrap();
                let request: SubagentToolRequest = serde_json::from_str(&line).unwrap();
                assert_eq!(request.action, action);
                reader
                    .into_inner()
                    .write_all(b"{\"result\":{\"accepted\":true}}\n")
                    .unwrap();
            });
            let (value, is_error) = call_review(
                &socket,
                Some(&params),
                &crate::mcp_stdio::Progress::silent(Duration::from_secs(1)),
                |_| Duration::from_secs(5),
            )
            .unwrap();
            worker.join().unwrap();
            assert!(!is_error);
            assert_eq!(value["accepted"], true);
        }
    }

    #[test]
    fn review_tool_arguments_are_validated_with_clear_errors() {
        let refused = |name: &str, arguments: Value| {
            let error = call_review(
                Path::new("unused.sock"),
                Some(&json!({"name":name,"arguments":arguments})),
                &crate::mcp_stdio::Progress::silent(Duration::from_millis(1)),
                |_| Duration::from_millis(1),
            )
            .unwrap_err();
            format!("{error:#}")
        };
        assert!(
            refused("override_review", json!({"overrides":[]}))
                .contains("needs at least one entry")
        );
        assert!(
            refused(
                "override_review",
                json!({"overrides":[{"finding":"  ","reason":"fine"}]})
            )
            .contains("overrides[1].finding cannot be empty")
        );
        assert!(
            refused(
                "override_review",
                json!({"overrides":[
                    {"finding":"ok","reason":"ok"},
                    {"finding":"second","reason":" \n"}
                ]})
            )
            .contains("overrides[2].reason cannot be empty")
        );
        assert!(
            refused(
                "override_review",
                json!({"overrides":[{"finding":"only a finding"}]})
            )
            .contains("missing field `reason`")
        );
        assert!(
            refused(
                "override_review",
                json!({"overrides":[{"finding":"f","reason":"r","extra":1}]})
            )
            .contains("unknown field `extra`")
        );
        assert!(refused("override_review", json!({})).contains("missing field `overrides`"));
        // A model that remembers the old single-reason shape is told the new one.
        assert!(
            refused("override_review", json!({"reason":"unreasonable"}))
                .contains("now takes `overrides`")
        );
        assert!(refused("set_baseline", json!({"commit":" "})).contains("commit cannot be empty"));
        assert!(
            refused("set_baseline", json!({"commit":"abc","path":" "}))
                .contains("path cannot be empty")
        );
        assert!(refused("set_baseline", json!({})).contains("missing field `commit`"));
        assert!(
            refused("set_baseline", json!({"commit":"abc","extra":true}))
                .contains("unknown field `extra`")
        );
        assert!(refused("request_review", json!({"extra":true})).contains("unknown field"));
        assert!(
            refused("request_review", json!({"path":"/workspace"})).contains("now takes `paths`")
        );
        assert!(refused("spawn_worker", json!({})).contains("unknown review tool"));
    }

    fn mcp_exchange(
        server: impl FnOnce(&[u8], ContractWriter) -> Result<()>,
    ) -> (Value, Vec<Value>) {
        let input = format!(
            "{}\n{}\n",
            json!({"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}),
            json!({"jsonrpc":"2.0","id":2,"method":"tools/list"})
        );
        let output = Arc::new(Mutex::new(Vec::new()));
        server(input.as_bytes(), ContractWriter(output.clone())).unwrap();
        let output = output.lock().unwrap();
        let replies: Vec<Value> = std::str::from_utf8(&output)
            .unwrap()
            .lines()
            .map(|line| serde_json::from_str(line).unwrap())
            .collect();
        let initialize = replies.iter().find(|r| r["id"] == 1).unwrap()["result"].clone();
        let tools = replies.iter().find(|r| r["id"] == 2).unwrap()["result"]["tools"]
            .as_array()
            .unwrap()
            .clone();
        (initialize, tools)
    }

    #[test]
    fn the_review_server_lists_tools_without_initialization_guidance() {
        let (initialize, tools) = mcp_exchange(|input, writer| {
            run_review(
                input,
                writer,
                Path::new("unused.sock"),
                Some(HarnessKind::Claude),
                SubagentMcpRole::Parent,
            )
        });
        assert_eq!(initialize["serverInfo"]["name"], "mj-review");
        let names: Vec<_> = tools
            .iter()
            .map(|tool| tool["name"].as_str().unwrap())
            .collect();
        assert_eq!(names, mj_core::subagent::REVIEW_MCP_TOOLS);
        assert!(initialize.get("instructions").is_none());
        for role in [SubagentMcpRole::Child, SubagentMcpRole::FetchOnly] {
            let (initialize, _) = mcp_exchange(|input, writer| {
                run_review(
                    input,
                    writer,
                    Path::new("unused.sock"),
                    Some(HarnessKind::Claude),
                    role,
                )
            });
            assert!(initialize.get("instructions").is_none());
        }

        let by_name = |name: &str| tools.iter().find(|tool| tool["name"] == name).unwrap();
        let override_review = by_name("override_review");
        assert!(
            override_review["description"]
                .as_str()
                .unwrap()
                .starts_with("Record before-push review findings you will not fix.")
        );
        let schema = &override_review["inputSchema"];
        assert_eq!(schema["required"], json!(["overrides"]));
        let overrides = &schema["properties"]["overrides"];
        assert_eq!(overrides["type"], "array");
        assert_eq!(overrides["minItems"], 1);
        assert_eq!(overrides["items"]["required"], json!(["finding", "reason"]));
        assert_eq!(
            overrides["items"]["properties"]["finding"]["description"],
            "The finding, in enough words that a later reviewer recognizes it."
        );
        assert_eq!(
            overrides["items"]["properties"]["reason"]["description"],
            "Why this finding does not need fixing."
        );
        let baseline = by_name("set_baseline");
        assert_eq!(baseline["inputSchema"]["required"], json!(["commit"]));
        assert!(baseline["inputSchema"]["properties"].get("path").is_some());
        assert!(
            baseline["description"]
                .as_str()
                .unwrap()
                .starts_with("Mark commits through `commit` as reviewed")
        );
        let request = &by_name("request_review")["inputSchema"]["properties"];
        assert_eq!(request["paths"]["type"], "array");
        assert!(request.get("path").is_none());
    }

    #[test]
    fn list_targets_schema_and_calls_require_an_orchestrator_enabled_parent() {
        let directory = tempfile::tempdir().unwrap();
        let socket = directory.path().join("control.sock");
        let launch = socket.with_file_name("launch.json");
        for (role, enabled, offered) in [
            (SubagentMcpRole::Parent, true, true),
            (SubagentMcpRole::Parent, false, false),
            (SubagentMcpRole::Child, true, false),
            (SubagentMcpRole::Orchestrator, true, false),
        ] {
            std::fs::write(&launch, json!({"supervisors_enabled": enabled}).to_string()).unwrap();
            let (_, tools) = mcp_exchange(|input, output| {
                run_with_options(input, output, &socket, None, role, ParentTools::default())
            });
            let tool = tools.iter().find(|tool| tool["name"] == "list_targets");
            assert_eq!(tool.is_some(), offered, "{role}");
            if let Some(tool) = tool {
                assert_eq!(tool["annotations"]["readOnlyHint"], true);
                assert_eq!(
                    tool["inputSchema"],
                    json!({"type":"object","properties":{},"additionalProperties":false})
                );
            }
            let spawn = tools
                .iter()
                .find(|tool| tool["name"] == "spawn_orchestrator");
            assert_eq!(spawn.is_some(), offered, "{role}");
            for field in [
                "task_type",
                "working_directory",
                "profile",
                "model",
                "effort",
                "cpus",
                "memory",
            ] {
                if let Some(spawn) = spawn {
                    assert!(spawn["inputSchema"]["properties"].get(field).is_none());
                    assert_eq!(spawn["inputSchema"]["additionalProperties"], false);
                }
                let error = test_call_with_options(
                    &socket,
                    None,
                    role,
                    Some(&json!({"name": "spawn_orchestrator", "arguments": {
                        "task_name": "t", "instructions": "i", (field): "unexpected"
                    }})),
                    &crate::mcp_stdio::Progress::silent(Duration::from_millis(1)),
                    |_| Duration::from_millis(1),
                    ParentTools {
                        orchestrators_enabled: enabled,
                        ..Default::default()
                    },
                )
                .unwrap_err();
                assert!(error.to_string().contains(if offered {
                    "unknown field"
                } else {
                    "unknown sub-agent tool"
                }));
            }
            if matches!(
                role,
                SubagentMcpRole::Parent | SubagentMcpRole::Orchestrator
            ) {
                let error = test_call_with_options(
                    &socket,
                    None,
                    role,
                    Some(&json!({"name": "spawn_worker", "arguments": {
                        "task_name": "t", "instructions": "i", "task_type": "orchestrator"
                    }})),
                    &crate::mcp_stdio::Progress::silent(Duration::from_millis(1)),
                    |_| Duration::from_millis(1),
                    ParentTools {
                        orchestrators_enabled: enabled,
                        ..Default::default()
                    },
                )
                .unwrap_err();
                assert!(error.to_string().contains("unknown variant `orchestrator`"));
            }
            let error = test_call_with_options(
                &socket,
                None,
                role,
                Some(&json!({"name":"list_targets","arguments":{"target":"unexpected"}})),
                &crate::mcp_stdio::Progress::silent(Duration::from_millis(1)),
                |_| Duration::from_millis(1),
                ParentTools {
                    orchestrators_enabled: enabled,
                    ..Default::default()
                },
            )
            .unwrap_err();
            assert!(error.to_string().contains(if offered {
                "unknown field"
            } else {
                "unknown sub-agent tool"
            }));
        }
    }

    #[cfg(unix)]
    #[test]
    fn spawn_orchestrator_dispatches_the_new_wire_action() {
        use std::io::{BufReader, Write};
        use std::os::unix::net::UnixListener;
        let directory = tempfile::tempdir().unwrap();
        let socket = directory.path().join("subagents.sock");
        let listener = UnixListener::bind(&socket).unwrap();
        let worker = std::thread::spawn(move || {
            let (stream, _) = listener.accept().unwrap();
            let mut reader = BufReader::new(stream);
            let mut line = String::new();
            reader.read_line(&mut line).unwrap();
            let request: SubagentToolRequest = serde_json::from_str(&line).unwrap();
            assert_eq!(
                request.action,
                SubagentToolAction::SpawnOrchestrator {
                    task_name: "plan".into(),
                    instructions: "coordinate".into(),
                    target: Some("remote".into()),
                    repos: Some(vec!["https://example.com/code.git".into()]),
                    no_github_credentials: true,
                }
            );
            reader
                .into_inner()
                .write_all(b"{\"result\":{\"child_session_id\":\"child\"}}\n")
                .unwrap();
        });
        let (value, is_error) = test_call_with_options(
            &socket,
            None,
            SubagentMcpRole::Parent,
            Some(&json!({"name":"spawn_orchestrator","arguments":{
                "task_name":"plan", "instructions":"coordinate", "target":"remote",
                "repos":["https://example.com/code.git"], "no_github_credentials":true
            }})),
            &crate::mcp_stdio::Progress::silent(Duration::from_secs(1)),
            |_| Duration::from_secs(5),
            ParentTools {
                orchestrators_enabled: true,
                ..Default::default()
            },
        )
        .unwrap();
        worker.join().unwrap();
        assert!(!is_error);
        assert_eq!(value["child_session_id"], "child");
    }

    #[test]
    fn delegation_servers_no_longer_carry_review_tools_or_guidance() {
        for role in [
            SubagentMcpRole::Parent,
            SubagentMcpRole::Child,
            SubagentMcpRole::MessageOnly,
            SubagentMcpRole::FetchOnly,
        ] {
            let (initialize, tools) = mcp_exchange(|input, writer| {
                run_with_options(
                    input,
                    writer,
                    Path::new("unused.sock"),
                    Some(HarnessKind::Claude),
                    role,
                    ParentTools::default(),
                )
            });
            assert_eq!(initialize["serverInfo"]["name"], "mj-agents");
            for name in ["send_message", "fetch"] {
                assert!(tools.iter().any(|tool| tool["name"] == name));
            }
            assert!(initialize.get("instructions").is_none());
            for tool in &tools {
                let name = tool["name"].as_str().unwrap();
                assert!(!mj_core::subagent::REVIEW_MCP_TOOLS.contains(&name));
            }
            if role != SubagentMcpRole::Parent {
                for name in ["spawn_worker", "list_agents", "close"] {
                    assert!(tools.iter().all(|tool| tool["name"] != name));
                }
            }
            for name in mj_core::subagent::REVIEW_MCP_TOOLS {
                let error = test_call_with_options(
                    Path::new("unused.sock"),
                    None,
                    role,
                    Some(&json!({"name":name,"arguments":{}})),
                    &crate::mcp_stdio::Progress::silent(Duration::from_millis(1)),
                    |_| Duration::from_millis(1),
                    ParentTools::default(),
                )
                .unwrap_err();
                assert!(error.to_string().contains("unknown sub-agent tool"));
            }
        }
    }

    #[cfg(unix)]
    #[test]
    fn worker_reply_acknowledgment_follows_the_complete_large_reply() {
        use std::io::{BufRead, BufReader, Write};
        use std::os::unix::net::UnixListener;
        let directory = tempfile::tempdir().unwrap();
        let socket = directory.path().join("subagents.sock");
        let listener = UnixListener::bind(&socket).unwrap();
        let report = "large report λ".repeat(10_000);
        let expected = report.clone();
        let worker = std::thread::spawn(move || {
            let (stream, _) = listener.accept().unwrap();
            let mut reader = BufReader::new(stream);
            let mut line = String::new();
            reader.read_line(&mut line).unwrap();
            let request: Value = serde_json::from_str(&line).unwrap();
            let body = json!({"accepted":true,"acknowledgment_required":true,"result":{
                "request_id":request["request_id"],"completed_at_ms":2,"is_error":false,
                "message":json!({"report":report}).to_string()
            }})
            .to_string()
                + "\n";
            reader.get_mut().write_all(body.as_bytes()).unwrap();
            let (stream, _) = listener.accept().unwrap();
            let mut reader = BufReader::new(stream);
            line.clear();
            reader.read_line(&mut line).unwrap();
            let acknowledgment: Value = serde_json::from_str(&line).unwrap();
            assert_eq!(acknowledgment["acknowledge_result"], request["request_id"]);
            reader
                .get_mut()
                .write_all(b"{\"accepted\":true}\n")
                .unwrap();
        });
        let (reply, error) = call_with_budget(
            &socket,
            None,
            SubagentMcpRole::Parent,
            Some(&json!({"name":"list_agents"})),
            &crate::mcp_stdio::Progress::silent(Duration::from_millis(50)),
            |_| Duration::from_secs(5),
        )
        .unwrap();
        worker.join().unwrap();
        assert!(!error);
        assert_eq!(reply["report"], expected);
    }

    // Hard-won: 5fc728617: the brief writer received the reviewer's findings-only MCP contract.
    #[test]
    fn reviewer_mcp_instructions_preserve_the_full_rubric_budget() {
        for role in [None, Some(ReviewChildRole::BriefWriter)] {
            let root = tempfile::tempdir().unwrap();
            let mut launch = json!({"reviewer_launch":{},"environment":{}});
            if let Some(role) = role {
                launch["reviewer_launch"]["role"] = json!(role);
            }
            std::fs::write(
                root.path().join("launch.json"),
                serde_json::to_vec(&launch).unwrap(),
            )
            .unwrap();
            let input = format!(
                "{}\n{}\n",
                json!({"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}),
                json!({"jsonrpc":"2.0","id":2,"method":"tools/list"})
            );
            let output = Arc::new(Mutex::new(Vec::new()));
            run(
                input.as_bytes(),
                ContractWriter(output.clone()),
                &root.path().join("subagents.sock"),
                Some(HarnessKind::Claude),
                SubagentMcpRole::Child,
            )
            .unwrap();
            let output = String::from_utf8(output.lock().unwrap().clone()).unwrap();
            let replies: Vec<Value> = output
                .lines()
                .map(|line| serde_json::from_str(line).unwrap())
                .collect();
            assert!(replies[0]["result"].get("instructions").is_none());
            let handback = &replies[1]["result"]["tools"][0];
            let instructions = handback["description"].as_str().unwrap();
            assert_eq!(handback["description"], instructions);
            assert_eq!(
                handback["inputSchema"]["properties"]["message"]["description"],
                instructions
            );
            assert!(
                instructions.contains(
                    &mj_core::subagent::SubagentKind::Reviewer
                        .max_handback_chars()
                        .to_string()
                )
            );
            if role == Some(ReviewChildRole::BriefWriter) {
                assert!(instructions.contains("relation brief"));
                assert!(!instructions.contains("plain-text findings"));
                assert!(!output.contains("No findings."));
            } else {
                assert!(instructions.contains("plain-text findings"));
                assert!(instructions.contains("No findings."));
            }
        }
    }

    struct ContractWriter(Arc<Mutex<Vec<u8>>>);

    impl Write for ContractWriter {
        fn write(&mut self, bytes: &[u8]) -> std::io::Result<usize> {
            self.0.lock().unwrap().extend_from_slice(bytes);
            Ok(bytes.len())
        }
        fn flush(&mut self) -> std::io::Result<()> {
            Ok(())
        }
    }

    #[test]
    fn initialize_and_tool_list_deliver_concise_parent_and_child_contracts() {
        for role in [
            SubagentMcpRole::Parent,
            SubagentMcpRole::FetchOnly,
            SubagentMcpRole::MessageOnly,
            SubagentMcpRole::Child,
        ] {
            for harness in HarnessKind::ALL {
                let input = format!(
                    "{}\n{}\n",
                    json!({"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}),
                    json!({"jsonrpc":"2.0","id":2,"method":"tools/list"})
                );
                let output = Arc::new(Mutex::new(Vec::new()));
                run(
                    input.as_bytes(),
                    ContractWriter(output.clone()),
                    Path::new("unused.sock"),
                    Some(harness),
                    role,
                )
                .unwrap();
                let output = output.lock().unwrap();
                let replies: Vec<Value> = std::str::from_utf8(&output)
                    .unwrap()
                    .lines()
                    .map(|line| serde_json::from_str(line).unwrap())
                    .collect();
                assert!(
                    replies.iter().find(|r| r["id"] == 1).unwrap()["result"]
                        .get("instructions")
                        .is_none()
                );
                let tools = replies.iter().find(|r| r["id"] == 2).unwrap()["result"]["tools"]
                    .as_array()
                    .unwrap();
                for tool in tools {
                    let description = tool["description"].as_str().unwrap();
                    assert!(
                        description.len() <= 1800,
                        "{role} {harness:?} {} description is {} bytes",
                        tool["name"],
                        description.len()
                    );
                    assert!(
                        !description.contains(mj_core::session_instructions::DELEGATION_ROUTING)
                    );
                }
                let fetch = tools.iter().find(|t| t["name"] == "fetch").unwrap();
                assert_eq!(
                    fetch["inputSchema"]["required"],
                    json!(["session_id", "path"])
                );
                assert_eq!(fetch["annotations"]["readOnlyHint"], true);
                match role {
                    SubagentMcpRole::FetchOnly => {
                        assert_eq!(
                            tools
                                .iter()
                                .map(|tool| tool["name"].as_str().unwrap())
                                .collect::<Vec<_>>(),
                            ["fetch", "send_message"]
                        );
                    }
                    SubagentMcpRole::Child => {
                        assert_eq!(
                            tools
                                .iter()
                                .map(|tool| tool["name"].as_str().unwrap())
                                .collect::<Vec<_>>(),
                            ["handback", "fetch", "send_message"]
                        );
                    }
                    SubagentMcpRole::MessageOnly => {
                        assert_eq!(
                            tools
                                .iter()
                                .map(|tool| tool["name"].as_str().unwrap())
                                .collect::<Vec<_>>(),
                            ["send_message", "fetch"]
                        );
                        let send_message = &tools[0];
                        assert_eq!(
                            send_message["inputSchema"]["required"],
                            json!(["session_id", "message"])
                        );
                        assert_eq!(send_message["inputSchema"]["additionalProperties"], false);
                        let description = send_message["description"].as_str().unwrap();
                        for behavior in [
                            "another Mjolnir session",
                            "stopped (suspended)",
                            "full session ID",
                        ] {
                            assert!(description.contains(behavior), "{description}");
                        }
                        assert!(!description.contains("child_session_id"));
                    }
                    SubagentMcpRole::Parent | SubagentMcpRole::Orchestrator => {
                        let spawn = tools.iter().find(|t| t["name"] == "spawn_worker").unwrap();
                        let props = &spawn["inputSchema"]["properties"];
                        assert!(props.get("files").is_none() && props.get("context").is_none());
                        let mut keys = props
                            .as_object()
                            .unwrap()
                            .keys()
                            .map(String::as_str)
                            .collect::<Vec<_>>();
                        keys.sort();
                        assert_eq!(
                            keys,
                            [
                                "instructions",
                                "no_github_credentials",
                                "task_name",
                                "task_type",
                                "working_directory"
                            ]
                        );
                        assert_eq!(
                            props["task_type"]["enum"],
                            json!(["straightforward", "subtle"])
                        );
                        assert!(spawn["description"].as_str().unwrap().contains(
                            "Judge by scope and branching, not brief length or command runtime"
                        ));
                        assert_eq!(spawn["inputSchema"]["additionalProperties"], false);
                        assert_eq!(
                            tools
                                .iter()
                                .filter(|tool| tool["name"] == "send_message")
                                .count(),
                            1
                        );
                        assert!(!tools.iter().any(|tool| tool["name"] == "send_input"));
                        assert!(!tools.iter().any(|t| t["name"] == "interrupt"));
                        let send_message =
                            tools.iter().find(|t| t["name"] == "send_message").unwrap();
                        assert_eq!(
                            send_message["inputSchema"]["required"],
                            json!(["session_id", "message"])
                        );
                        assert_eq!(send_message["inputSchema"]["additionalProperties"], false);
                        let description = send_message["description"].as_str().unwrap();
                        for behavior in [
                            "another Mjolnir session",
                            "stopped (suspended)",
                            "next tool boundary",
                            "without turn cancellation",
                            "idle recipient wakes",
                            "queues a turn",
                            "full session ID",
                        ] {
                            assert!(description.contains(behavior), "{description}");
                        }
                        assert!(!description.contains("child_session_id"));
                    }
                }
            }
        }
    }

    #[test]
    fn send_message_rejects_the_old_public_target_name() {
        let error = call_with_budget(
            Path::new("unused.sock"),
            None,
            SubagentMcpRole::Parent,
            Some(&json!({
                "name":"send_message",
                "arguments":{"child_session_id":"peer","message":"hello"}
            })),
            &crate::mcp_stdio::Progress::silent(Duration::from_secs(1)),
            |_| Duration::from_secs(1),
        )
        .unwrap_err();
        assert_eq!(
            format!("{error:#}"),
            "unknown parameter `child_session_id`; use `session_id`"
        );
    }

    #[test]
    fn legacy_mailbox_flag_keeps_peer_tools_available() {
        let input = format!(
            "{}\n{}\n",
            json!({"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}),
            json!({"jsonrpc":"2.0","id":2,"method":"tools/list"})
        );
        for role in [SubagentMcpRole::Parent, SubagentMcpRole::MessageOnly] {
            let output = Arc::new(Mutex::new(Vec::new()));
            run_with_options(
                input.as_bytes(),
                ContractWriter(output.clone()),
                Path::new("unused.sock"),
                Some(HarnessKind::Codex),
                role,
                PARENT_WITHOUT_ORACLE,
            )
            .unwrap();
            let output = output.lock().unwrap();
            let replies: Vec<Value> = std::str::from_utf8(&output)
                .unwrap()
                .lines()
                .map(|line| serde_json::from_str(line).unwrap())
                .collect();
            let tools = replies.iter().find(|reply| reply["id"] == 2).unwrap()["result"]["tools"]
                .as_array()
                .unwrap();
            assert!(tools.iter().any(|tool| tool["name"] == "send_message"));
            assert!(
                replies.iter().find(|reply| reply["id"] == 1).unwrap()["result"]
                    .get("instructions")
                    .is_none()
            );
        }
    }

    #[test]
    fn parent_requires_task_type_and_refuses_hidden_tools_and_selector_overrides() {
        let tools = tool_definitions(None);
        assert!(!tools.iter().any(|tool| tool["name"] == "list_profiles"));
        assert!(tools.iter().any(|tool| tool["name"] == "send_message"));
        assert!(!tools.iter().any(|tool| tool["name"] == "send_input"));
        assert!(!tools.iter().any(|tool| tool["name"] == "interrupt"));
        let spawn = tools
            .iter()
            .find(|tool| tool["name"] == "spawn_worker")
            .unwrap();
        assert_eq!(
            spawn["inputSchema"]["required"],
            json!(["task_name", "instructions", "task_type"])
        );
        let mut calls = vec![json!({"name":"list_profiles", "arguments":{}})];
        for key in ["profile_id", "model", "effort"] {
            assert!(spawn["inputSchema"]["properties"].get(key).is_none());
            let mut args = json!({"task_name":"probe", "instructions":"report", "task_type":"straightforward"});
            args[key] = json!("override");
            calls.push(json!({"name":"spawn_worker", "arguments":args}));
        }
        for params in calls {
            let error = call(
                Path::new("unused.sock"),
                None,
                SubagentMcpRole::Parent,
                Some(&params),
                &crate::mcp_stdio::Progress::silent(Duration::from_secs(1)),
            )
            .unwrap_err();
            assert!(
                error.to_string().contains("unknown sub-agent tool")
                    || error.to_string().contains("unknown field"),
                "{error:#}"
            );
        }
    }

    /// #1160: a parent read a child's failed login as the child's report and
    /// gave up on the profile. The tools say what a refused login looks like
    /// and what to do about it.
    // Hard-won: #1160: a refused provider login was mistaken for a child report.
    #[test]
    fn list_and_spawn_say_what_a_refused_login_looks_like() {
        let description = |name: &str| {
            tool_definitions(None)
                .into_iter()
                .find(|tool| tool["name"] == name)
                .and_then(|tool| tool["description"].as_str().map(str::to_owned))
                .unwrap()
        };
        let wait = description("list_agents");
        assert!(wait.contains("failure kind login_invalid"), "{wait}");
        assert!(wait.contains("`mj login`"), "{wait}");
        assert!(wait.contains("not about the task"), "{wait}");
        let spawn = description("spawn_worker");
        assert!(spawn.contains("login the provider has refused"), "{spawn}");
    }

    /// #1161: a child that handed back is parked. The parent has to know
    /// that such a child holds no processes, that `send_message` starts it
    /// again and can take a while, and that the cap counts live children.
    // Hard-won: #1161: idle sub-agent process trees exhausted the container.
    #[test]
    fn the_tools_explain_parked_children_and_the_live_child_limit() {
        let description = |name: &str| {
            tool_definitions(None)
                .into_iter()
                .find(|tool| tool["name"] == name)
                .and_then(|tool| tool["description"].as_str().map(str::to_owned))
                .unwrap()
        };
        let send_message = description("send_message");
        assert!(send_message.contains("unique case-insensitive hexadecimal prefix"));
        assert!(send_message.contains("at least 8 characters"));
        assert!(send_message.contains("resolved full session ID"));
        assert!(
            send_message.contains("parked child is restarted"),
            "{send_message}"
        );
        assert!(
            send_message.contains("parked child starts a turn"),
            "{send_message}"
        );
        assert!(send_message.contains("tens of seconds"), "{send_message}");
        let wait = description("list_agents");
        assert!(wait.contains("parked true"), "{wait}");
        let spawn = description("spawn_worker");
        assert!(spawn.contains("live children"), "{spawn}");
        assert!(spawn.contains("finished children are parked"), "{spawn}");
        assert!(
            mj_core::session_instructions::standing_instructions(
                SubagentMcpRole::Parent,
                HarnessKind::Claude,
                None
            )
            .contains("Finished children are parked")
        );
        assert!(
            mj_core::session_instructions::standing_instructions(
                SubagentMcpRole::Parent,
                HarnessKind::Claude,
                None
            )
            .contains("send_message resumes one")
        );
    }

    // Hard-won: cc7e6a2a: oversized handbacks overwhelmed parent context.
    #[test]
    fn the_child_is_told_the_same_report_rules_everywhere() {
        struct SharedWriter(Arc<Mutex<Vec<u8>>>);

        impl Write for SharedWriter {
            fn write(&mut self, buf: &[u8]) -> std::io::Result<usize> {
                self.0.lock().unwrap().extend_from_slice(buf);
                Ok(buf.len())
            }

            fn flush(&mut self) -> std::io::Result<()> {
                Ok(())
            }
        }

        // Exercise the instructions the harness actually receives, not just
        // the constants and tool constructors used to build them.
        let input = format!(
            "{}\n{}\n",
            json!({"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}),
            json!({"jsonrpc":"2.0","id":2,"method":"tools/list"}),
        );
        let directory = tempfile::tempdir().unwrap();
        std::fs::write(
            directory.path().join("launch.json"),
            serde_json::to_vec(&json!({"environment": {
                (mj_core::subagent::CHILD_REPORT_DIR_ENV): directory.path().join("reports"),
                (mj_core::subagent::CHILD_REPORT_LIMIT_ENV): "11184810"
            }}))
            .unwrap(),
        )
        .unwrap();
        let output = Arc::new(Mutex::new(Vec::new()));
        run(
            input.as_bytes(),
            SharedWriter(Arc::clone(&output)),
            &directory.path().join("subagents.sock"),
            None,
            SubagentMcpRole::Child,
        )
        .unwrap();
        let output = output.lock().unwrap();
        let responses: Vec<Value> = std::str::from_utf8(&output)
            .unwrap()
            .lines()
            .map(|line| serde_json::from_str(line).unwrap())
            .collect();
        let initialized = responses.iter().find(|reply| reply["id"] == 1).unwrap();
        let listed = responses.iter().find(|reply| reply["id"] == 2).unwrap();
        let handback = listed["result"]["tools"]
            .as_array()
            .unwrap()
            .iter()
            .find(|tool| tool["name"] == "handback")
            .unwrap();
        assert!(
            handback["description"]
                .as_str()
                .unwrap()
                .contains("Report directory limit: 11184810 bytes")
        );
        assert!(handback["description"].as_str().unwrap().len() <= 1800);
        assert!(initialized["result"].get("instructions").is_none());
        let prompt = mj_core::subagent::handback_prompt_note("/workspace/reports/child");
        for instructions in [prompt.as_str(), handback["description"].as_str().unwrap()] {
            assert!(
                instructions.contains(mj_core::subagent::HANDBACK_REPORT_RULES.as_str()),
                "{instructions}"
            );
        }
    }

    /// Answer one spawn the way a worker does when the daemon has not
    /// finished it: accepted, no result, and what the worker knows about the
    /// daemon.
    #[cfg(unix)]
    fn spawn_answered_by_worker(daemon: Value) -> (Value, bool) {
        use std::io::{BufReader, Write};
        use std::os::unix::net::UnixListener;

        let dir = tempfile::tempdir().unwrap();
        let socket = dir.path().join("subagents.sock");
        let listener = UnixListener::bind(&socket).unwrap();
        let worker = std::thread::spawn(move || {
            let (stream, _) = listener.accept().unwrap();
            let mut reader = BufReader::new(stream);
            let mut line = String::new();
            reader.read_line(&mut line).unwrap();
            let mut stream = reader.into_inner();
            let mut body =
                serde_json::to_vec(&json!({"accepted": true, "daemon": daemon})).unwrap();
            body.push(b'\n');
            stream.write_all(&body).unwrap();
        });
        let answer = call_with_budget(
            &socket,
            None,
            SubagentMcpRole::Parent,
            Some(&json!({"name": "spawn_worker", "arguments": {"task_name": "t", "instructions": "i", "task_type":"straightforward"}})),
            &crate::mcp_stdio::Progress::silent(Duration::from_millis(50)),
            |_| Duration::from_secs(30),
        )
        .unwrap();
        worker.join().unwrap();
        answer
    }

    /// Answer one spawn with an arbitrary worker reply, shaped like the
    /// worker's `SocketReply`.
    #[cfg(unix)]
    fn answered_by_worker(reply: Value) -> (Value, bool) {
        use std::io::{BufReader, Write};
        use std::os::unix::net::UnixListener;

        let dir = tempfile::tempdir().unwrap();
        let socket = dir.path().join("subagents.sock");
        let listener = UnixListener::bind(&socket).unwrap();
        let worker = std::thread::spawn(move || {
            let (stream, _) = listener.accept().unwrap();
            let mut reader = BufReader::new(stream);
            let mut line = String::new();
            reader.read_line(&mut line).unwrap();
            let mut stream = reader.into_inner();
            let mut body = serde_json::to_vec(&reply).unwrap();
            body.push(b'\n');
            stream.write_all(&body).unwrap();
        });
        let answer = call_with_budget(
            &socket,
            None,
            SubagentMcpRole::Parent,
            Some(&json!({"name": "spawn_worker", "arguments": {"task_name": "t", "instructions": "i", "task_type":"straightforward"}})),
            &crate::mcp_stdio::Progress::silent(Duration::from_millis(50)),
            |_| Duration::from_secs(30),
        )
        .unwrap();
        worker.join().unwrap();
        answer
    }

    /// The worker answers a refused daemon-only call with the structured
    /// `daemon_unavailable` payload in place of a result; the model must read
    /// it as a tool error, not as a queued request.
    #[cfg(unix)]
    #[test]
    fn a_daemon_unavailable_refusal_reaches_the_model_as_a_tool_error() {
        let payload = json!({
            "status": "daemon_unavailable",
            "accepted": false,
            "tool": "spawn_worker",
            "daemon_disconnected_seconds": 45,
            "will_notify_on_return": true,
            "error": "Mjolnir is not collecting this session's requests (for 45s), so spawn_worker was not queued or executed. Continue with local work or wait; Mjolnir will notify you via mailbox as soon as the daemon resumes collecting requests so you can retry."
        });
        let (value, is_error) = answered_by_worker(json!({
            "accepted": false,
            "acknowledgment_required": false,
            "result": {"is_error": true, "message": payload.to_string()},
        }));
        assert!(is_error, "{value}");
        assert_eq!(value["status"], "daemon_unavailable");
        assert_eq!(value["accepted"], false);
        assert_eq!(value["tool"], "spawn_worker");
        assert_eq!(value["daemon_disconnected_seconds"], 45);
        assert_eq!(value["will_notify_on_return"], true);
        assert!(
            value["error"]
                .as_str()
                .unwrap()
                .contains("was not queued or executed"),
            "{value}"
        );
    }

    /// A request the daemon claimed before it stopped has an unknown outcome.
    /// The model must see that it was accepted and must not blindly retry it.
    #[cfg(unix)]
    #[test]
    fn a_daemon_unavailable_outcome_unknown_reaches_the_model_as_a_tool_error() {
        let payload = json!({
            "status": "daemon_unavailable_outcome_unknown",
            "accepted": true,
            "claimed": true,
            "request_id": "claimed-request",
            "tool": "spawn_worker",
            "daemon_disconnected_seconds": 45,
            "will_notify_on_return": true,
            "error": "The Mjolnir daemon claimed this spawn_worker request before stopping collection, so its outcome is unknown. Do not retry a mutating call; wait for the daemon-return mailbox notification and then inspect state with list_agents."
        });
        let (value, is_error) = answered_by_worker(json!({
            "accepted": true,
            "acknowledgment_required": false,
            "result": {"is_error": true, "message": payload.to_string()},
        }));
        assert!(is_error, "{value}");
        assert_eq!(value["status"], "daemon_unavailable_outcome_unknown");
        assert_eq!(value["accepted"], true);
        assert_eq!(value["claimed"], true);
        assert_eq!(value["will_notify_on_return"], true);
        assert!(
            value["error"]
                .as_str()
                .unwrap()
                .contains("Do not retry a mutating call"),
            "{value}"
        );
    }

    #[cfg(unix)]
    #[test]
    fn a_spawn_the_daemon_picked_up_but_did_not_finish_is_still_pending() {
        let (value, is_error) =
            spawn_answered_by_worker(json!({"picked_up": true, "last_collected_seconds_ago": 2}));
        assert!(!is_error, "{value}");
        assert_eq!(value["accepted"], true);
        assert_eq!(value["status"], "pending");
        assert!(!value["request_id"].as_str().unwrap().is_empty());
        let note = value["note"].as_str().expect("note text");
        assert!(
            note.contains("pending_spawns[].request_id")
                && note.contains("agents[].spawn_request_id")
        );
        assert!(
            note.contains("picked up this request but has not finished it")
                && note.contains("list_agents"),
            "{note}"
        );
    }

    #[cfg(unix)]
    // Hard-won: #1037: the shim blocked forever after a lost worker reply.
    #[test]
    fn an_unanswered_call_becomes_a_tool_error_instead_of_hanging() {
        use std::io::{BufReader, Read};
        use std::os::unix::net::UnixListener;

        let dir = tempfile::tempdir().unwrap();
        let socket = dir.path().join("subagents.sock");
        // Fake worker: consume the request, then hold the connection open
        // without ever answering.
        let listener = UnixListener::bind(&socket).unwrap();
        std::thread::spawn(move || {
            let (stream, _) = listener.accept().unwrap();
            let mut reader = BufReader::new(stream);
            let mut line = String::new();
            reader.read_line(&mut line).unwrap();
            std::thread::sleep(Duration::from_secs(2));
            let _ = reader.into_inner().read(&mut [0u8; 1]);
        });

        let started = std::time::Instant::now();
        let (value, is_error) = call_with_budget_and_options(
            &socket,
            SubagentMcpRole::Parent,
            Some(&json!({"name": "spawn_orchestrator", "arguments": {"task_name": "audit", "instructions": "audit deps"}})),
            &crate::mcp_stdio::Progress::silent(Duration::from_millis(50)),
            |_| Duration::from_millis(200),
            ParentTools { orchestrators_enabled: true, ..ParentTools::default() },
            None,
        )
        .unwrap();
        assert!(
            started.elapsed() < Duration::from_millis(1500),
            "the call must give up at its budget, took {:?}",
            started.elapsed()
        );
        assert!(is_error, "{value}");
        assert_eq!(value["status"], "confirmation_timed_out");
        let error = value["error"].as_str().unwrap();
        assert!(
            error.contains("pending_spawns[].request_id")
                && error.contains("agents[].spawn_request_id")
        );
        assert!(
            !value["request_id"].as_str().unwrap_or_default().is_empty(),
            "{value}"
        );
        let error = value["error"].as_str().expect("error text");
        assert!(
            error.contains("did not answer")
                && error.contains("list_agents")
                && !error.contains("request_key"),
            "{error}"
        );
    }

    #[test]
    fn the_models_answer_is_the_payload_itself_not_the_result_envelope() {
        let envelope = json!({
            "request_id": "r-1",
            "completed_at_ms": 7,
            "is_error": false,
            "message": "{\"status\":\"reported\",\"agents\":[]}"
        });
        let value = model_facing("r-1", &envelope);
        assert_eq!(value["status"], "reported");
        assert_eq!(value["request_id"], "r-1");
        assert!(
            value.get("message").is_none(),
            "the payload must not stay wrapped in a stringified message: {value}"
        );

        // A message that is not JSON, such as an error string, is left alone.
        let plain = json!({"request_id":"r-2","is_error":true,"message":"child not found"});
        assert_eq!(model_facing("r-2", &plain), plain);
    }

    #[test]
    fn a_child_gets_handback_and_common_tools_without_delegation() {
        let tools = child_tool_definitions();
        let names = tools
            .iter()
            .map(|tool| tool["name"].as_str().unwrap_or_default())
            .collect::<Vec<_>>();
        assert_eq!(names, ["handback", "fetch", "send_message"]);
        assert_eq!(
            tools[0]["inputSchema"]["required"],
            json!(["message"]),
            "{}",
            tools[0]
        );
        assert!(
            tool_definitions(None)
                .iter()
                .all(|tool| tool["name"] != "handback"),
            "a parent has no report to hand back"
        );
    }

    /// A Claude profile is staged with an allow rule for each tool in
    /// `tool_names`, so a tool listed here and missing there would make Claude
    /// ask a person before running it (R11-1).
    // Hard-won: 91244ea1: Claude sub-agent handback stalled on an unapproved MCP tool.
    #[test]
    fn each_role_lists_exactly_the_tools_its_harness_is_allowed() {
        let names = |tools: Vec<Value>| {
            tools
                .iter()
                .map(|tool| tool["name"].as_str().unwrap_or_default().to_owned())
                .collect::<Vec<_>>()
        };
        let expected = SubagentMcpRole::Parent.tool_names(false, false);
        assert_eq!(names(tool_definitions(None)), expected);
        let oracle = tool_definitions_with_options(
            None,
            ParentTools {
                oracle: true,
                orchestrators_enabled: true,
                ..Default::default()
            },
        );
        assert_eq!(
            names(oracle),
            SubagentMcpRole::Parent.tool_names(true, true)
        );
        assert_eq!(
            names(child_tool_definitions()),
            SubagentMcpRole::Child.tool_names(false, false)
        );
    }

    #[test]
    fn optional_tools_are_read_from_the_launch_file_as_plain_json() {
        let directory = tempfile::tempdir().unwrap();
        let socket = directory.path().join("control.sock");
        assert!(
            read_launch_settings(&socket).unwrap().is_none(),
            "no launch file"
        );
        let launch = directory.path().join("launch.json");
        for (body, expected) in [
            (json!({"session_id": "s"}), false),
            (json!({"session_id": "s", "oracle": true}), true),
            // A field this build does not know, or a retired one, changes nothing.
            (
                json!({"oracle": true, "future_field": 1, "bifrost_binary": "x"}),
                true,
            ),
            (json!({"oracle": false}), false),
        ] {
            std::fs::write(&launch, body.to_string()).unwrap();
            assert_eq!(
                read_launch_settings(&socket).unwrap().unwrap()["oracle"] == true,
                expected,
                "{body}"
            );
        }
    }

    #[test]
    fn oracle_tool_is_gated_and_not_read_only_hinted() {
        let off = tool_definitions_with_options(None, ParentTools::default());
        assert!(off.iter().all(|tool| tool["name"] != "ask_oracle"));
        let on = tool_definitions_with_options(
            None,
            ParentTools {
                oracle: true,
                ..Default::default()
            },
        );
        let oracle = on.iter().find(|tool| tool["name"] == "ask_oracle").unwrap();
        assert!(oracle.get("annotations").is_none());
        let description = oracle["description"].as_str().unwrap();
        assert!(description.len() <= 1800, "{} bytes", description.len());
        assert!(description.starts_with("Consult a strong read-only advisor about a decision"));
        assert!(description.ends_with(
            "The oracle remembers your earlier questions and its answers, so a follow-up can build on them."
        ));
        assert_eq!(
            oracle["inputSchema"]["properties"]["message"]["description"],
            "The decision, the options and your evidence, with file, symbol and line pointers. The oracle reads the shared workspace but not your conversation."
        );
        assert_eq!(oracle["inputSchema"]["required"], json!(["message"]));
        assert!(
            child_tool_definitions()
                .iter()
                .all(|tool| tool["name"] != "ask_oracle")
        );
    }

    #[test]
    fn oracle_is_listed_for_each_primary_role_only_when_enabled() {
        for role in [
            SubagentMcpRole::Parent,
            SubagentMcpRole::Orchestrator,
            SubagentMcpRole::MessageOnly,
            SubagentMcpRole::FetchOnly,
            SubagentMcpRole::Child,
        ] {
            for oracle in [false, true] {
                let input = format!(
                    "{}\n{}\n",
                    json!({"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}),
                    json!({"jsonrpc":"2.0","id":2,"method":"tools/list"})
                );
                let output = Arc::new(Mutex::new(Vec::new()));
                run_with_options(
                    input.as_bytes(),
                    ContractWriter(output.clone()),
                    Path::new("unused.sock"),
                    None,
                    role,
                    ParentTools {
                        oracle,
                        ..Default::default()
                    },
                )
                .unwrap();
                let lines = output.lock().unwrap();
                let replies: Vec<Value> = std::str::from_utf8(&lines)
                    .unwrap()
                    .lines()
                    .map(|line| serde_json::from_str(line).unwrap())
                    .collect();
                let tools =
                    replies.iter().find(|reply| reply["id"] == 2).unwrap()["result"]["tools"]
                        .as_array()
                        .unwrap();
                assert_eq!(
                    tools.iter().any(|tool| tool["name"] == "ask_oracle"),
                    oracle && role != SubagentMcpRole::Child,
                    "{role:?}"
                );
            }
        }
    }

    #[test]
    fn each_role_refuses_the_other_roles_tools() {
        let progress = crate::mcp_stdio::Progress::silent(Duration::from_millis(50));
        let socket = Path::new("/nonexistent/subagents.sock");
        let child = call_with_budget(
            socket,
            None,
            SubagentMcpRole::Child,
            Some(&json!({"name": "spawn_worker", "arguments": {"task_name": "t", "instructions": "i", "task_type":"straightforward"}})),
            &progress,
            |_| Duration::from_millis(50),
        )
        .expect_err("a child cannot spawn");
        assert!(
            format!("{child:#}").contains("unknown sub-agent tool"),
            "{child:#}"
        );
        let parent = call_with_budget(
            socket,
            None,
            SubagentMcpRole::Parent,
            Some(&json!({"name": "handback", "arguments": {"message": "done"}})),
            &progress,
            |_| Duration::from_millis(50),
        )
        .expect_err("a parent cannot hand back");
        assert!(
            format!("{parent:#}").contains("unknown sub-agent tool"),
            "{parent:#}"
        );
    }

    // Hard-won: #1331: binary artifacts silently displaced report evidence in checkpoints.
    #[test]
    fn handback_refuses_oversized_reports_and_lists_the_ten_largest_files() {
        let dir = tempfile::tempdir().unwrap();
        let reports = dir.path().join("reports");
        std::fs::create_dir_all(reports.join("nested")).unwrap();
        for size in 1..=12 {
            std::fs::File::create(reports.join("nested").join(format!("artifact-{size:02}")))
                .unwrap()
                .set_len(size)
                .unwrap();
        }
        let socket = dir.path().join("subagents.sock");
        std::fs::write(
            dir.path().join("launch.json"),
            serde_json::to_vec(&json!({
                "environment": {
                    (mj_core::subagent::CHILD_REPORT_DIR_ENV): reports,
                    (mj_core::subagent::CHILD_REPORT_LIMIT_ENV): "77"
                }
            }))
            .unwrap(),
        )
        .unwrap();
        let (value, is_error) = call(
            &socket,
            None,
            SubagentMcpRole::Child,
            Some(&json!({"name":"handback", "arguments":{"message":"done"}})),
            &crate::mcp_stdio::Progress::silent(Duration::from_secs(1)),
        )
        .unwrap();
        assert!(is_error, "{value}");
        let error = value["error"].as_str().unwrap();
        assert!(
            error.contains("holds 78 bytes; limit is 77 bytes"),
            "{error}"
        );
        let files = error
            .lines()
            .filter(|line| line.starts_with("  "))
            .collect::<Vec<_>>();
        assert_eq!(files.len(), 10, "{error}");
        assert!(
            files[0].contains("12 bytes: nested") && files[0].ends_with("artifact-12"),
            "{error}"
        );
        assert!(files[9].ends_with("artifact-03"), "{error}");
        assert!(!error.contains("artifact-02"), "{error}");
        assert!(
            error.contains("Delete build outputs, binaries and downloads"),
            "{error}"
        );
        assert!(error.contains("call handback again"), "{error}");
    }

    #[test]
    fn older_launch_files_without_both_report_settings_skip_the_budget() {
        let dir = tempfile::tempdir().unwrap();
        let socket = dir.path().join("subagents.sock");
        assert!(
            read_launch_settings(&socket)
                .unwrap()
                .as_ref()
                .map(ChildReportBudget::from_launch)
                .transpose()
                .unwrap()
                .flatten()
                .is_none()
        );
        for environment in [
            json!({}),
            json!({
                (mj_core::subagent::CHILD_REPORT_DIR_ENV): "/missing"
            }),
            json!({
                (mj_core::subagent::CHILD_REPORT_LIMIT_ENV): "1"
            }),
        ] {
            std::fs::write(
                dir.path().join("launch.json"),
                serde_json::to_vec(&json!({"environment":environment})).unwrap(),
            )
            .unwrap();
            assert!(
                read_launch_settings(&socket)
                    .unwrap()
                    .as_ref()
                    .map(ChildReportBudget::from_launch)
                    .transpose()
                    .unwrap()
                    .flatten()
                    .is_none()
            );
        }
    }

    #[cfg(unix)]
    #[test]
    fn report_budget_does_not_follow_file_or_directory_symlinks() {
        let dir = tempfile::tempdir().unwrap();
        let reports = dir.path().join("reports");
        let outside = dir.path().join("outside");
        std::fs::create_dir(&reports).unwrap();
        std::fs::create_dir(&outside).unwrap();
        std::fs::File::create(outside.join("large"))
            .unwrap()
            .set_len(1_000_000)
            .unwrap();
        std::os::unix::fs::symlink(&outside, reports.join("directory-link")).unwrap();
        std::os::unix::fs::symlink(outside.join("large"), reports.join("file-link")).unwrap();
        std::os::unix::fs::symlink(outside.join("missing"), reports.join("broken-link")).unwrap();
        ChildReportBudget {
            directory: reports,
            limit: 0,
        }
        .check()
        .unwrap();
    }

    #[cfg(unix)]
    #[test]
    fn a_child_sends_its_report_as_a_handback_request() {
        for configured in [false, true] {
            child_sends_its_report(configured);
        }
    }

    #[cfg(unix)]
    fn child_sends_its_report(configured: bool) {
        use std::io::{BufReader, Read};
        use std::os::unix::net::UnixListener;

        let dir = tempfile::tempdir().unwrap();
        let socket = dir.path().join("subagents.sock");
        if configured {
            let reports = dir.path().join("reports");
            std::fs::create_dir(&reports).unwrap();
            std::fs::write(reports.join("evidence.log"), "evidence").unwrap();
            std::fs::write(
                dir.path().join("launch.json"),
                serde_json::to_vec(&json!({
                    "environment": {
                        (mj_core::subagent::CHILD_REPORT_DIR_ENV): reports,
                        (mj_core::subagent::CHILD_REPORT_LIMIT_ENV): "8"
                    }
                }))
                .unwrap(),
            )
            .unwrap();
        }
        let listener = UnixListener::bind(&socket).unwrap();
        let (sent, received) = std::sync::mpsc::channel::<Value>();
        std::thread::spawn(move || {
            let (stream, _) = listener.accept().unwrap();
            let mut reader = BufReader::new(stream);
            let mut line = String::new();
            reader.read_line(&mut line).unwrap();
            let request: Value = serde_json::from_str(line.trim()).unwrap();
            let request_id = request["request_id"].clone();
            sent.send(request).unwrap();
            let reply = json!({"accepted": true, "result": {
                "request_id": request_id, "completed_at_ms": 1, "is_error": false,
                "message": "{\"delivered\":true}"
            }});
            let mut body = serde_json::to_vec(&reply).unwrap();
            body.push(b'\n');
            let mut stream = reader.into_inner();
            stream.write_all(&body).unwrap();
            stream.flush().unwrap();
            let _ = stream.read(&mut [0u8; 1]);
        });
        let (value, is_error) = call_with_budget(
            &socket,
            None,
            SubagentMcpRole::Child,
            Some(&json!({"name": "handback", "arguments": {"message": "the report"}})),
            &crate::mcp_stdio::Progress::silent(Duration::from_millis(50)),
            |_| Duration::from_secs(5),
        )
        .unwrap();
        assert!(!is_error, "{value}");
        assert_eq!(value["delivered"], true, "{value}");
        let request = received.recv().unwrap();
        assert_eq!(
            request["action"],
            json!({"action": "handback", "params": {"message": "the report"}})
        );
    }

    #[test]
    fn new_mcp_refuses_the_old_send_input_name() {
        let error = call(
            Path::new("unused.sock"),
            None,
            SubagentMcpRole::Parent,
            Some(&json!({
                "name":"send_input",
                "arguments":{"child_session_id":"child","message":"keep going"}
            })),
            &crate::mcp_stdio::Progress::silent(Duration::from_millis(1)),
        )
        .unwrap_err();
        assert!(error.to_string().contains("unknown sub-agent tool"));
    }

    #[test]
    fn an_unanswered_handback_tells_the_child_to_call_again() {
        let (value, is_error) = unanswered_reply(
            "request-1",
            &SubagentToolAction::Handback {
                message: "r".into(),
            },
            Duration::from_secs(120),
        );
        assert!(is_error, "{value}");
        let error = value["error"].as_str().expect("error text");
        assert!(
            error.contains("call handback again") && !error.contains("list_agents"),
            "{error}"
        );
    }

    #[test]
    fn spawn_takes_no_caller_chosen_key() {
        let spawn = tool_definitions(None)
            .into_iter()
            .find(|tool| tool["name"] == "spawn_worker")
            .expect("spawn definition");
        assert!(
            spawn["inputSchema"]["properties"]
                .get("request_key")
                .is_none(),
            "{spawn}"
        );
        assert!(
            !spawn["description"]
                .as_str()
                .unwrap_or_default()
                .contains("request_key"),
            "{spawn}"
        );
        let refused = call_with_budget(
            Path::new("/nonexistent/subagents.sock"),
            None,
            SubagentMcpRole::Parent,
            Some(&json!({"name": "spawn_worker", "arguments": {
                "task_name": "t", "instructions": "i", "task_type":"straightforward", "request_key": "k"
            }})),
            &crate::mcp_stdio::Progress::silent(Duration::from_millis(50)),
            |_| Duration::from_millis(50),
        )
        .expect_err("a spawn naming request_key must be refused");
        assert!(
            format!("{refused:#}").contains("unknown field `request_key`"),
            "{refused:#}"
        );
    }

    #[cfg(unix)]
    #[test]
    fn a_slow_tool_call_does_not_block_a_later_one() {
        use std::io::{BufReader, Read};
        use std::os::unix::net::UnixListener;
        use std::sync::mpsc;

        // Observe output after `run` consumes the writer, and announce the
        // response the fake worker is waiting for. The writer is the one place
        // that knows a response has been written, so releasing the slow call
        // from here orders the two responses by events: no sleep, and no
        // assumption about how fast either thread runs.
        struct SharedWriter {
            written: Arc<Mutex<Vec<u8>>>,
            cheap_call_answered: mpsc::Sender<()>,
        }

        impl Write for SharedWriter {
            fn write(&mut self, buf: &[u8]) -> std::io::Result<usize> {
                self.written
                    .lock()
                    .expect("shared writer poisoned")
                    .extend_from_slice(buf);
                // `write_line` writes one whole response per call.
                if String::from_utf8_lossy(buf).contains("\"id\":2") {
                    let _ = self.cheap_call_answered.send(());
                }
                Ok(buf.len())
            }
            fn flush(&mut self) -> std::io::Result<()> {
                Ok(())
            }
        }

        let dir = tempfile::tempdir().unwrap();
        let socket = dir.path().join("subagents.sock");
        let (cheap_call_answered, answered) = mpsc::channel::<()>();
        // One receiver, taken by whichever connection carries the `spawn`.
        let answered = Arc::new(Mutex::new(answered));

        // Fake worker: reply to any non-spawn call at once, and hold the
        // `spawn` reply until the cheap call has been answered. Each
        // accepted connection is served on its own thread so the held reply
        // cannot serialize the two calls at the socket layer.
        let listener = UnixListener::bind(&socket).unwrap();
        std::thread::spawn(move || {
            for _ in 0..2 {
                let (stream, _) = listener.accept().unwrap();
                let answered = Arc::clone(&answered);
                std::thread::spawn(move || {
                    let mut reader = BufReader::new(stream);
                    let mut line = String::new();
                    reader.read_line(&mut line).unwrap();
                    let request: Value = serde_json::from_str(line.trim()).unwrap();
                    let action = request["action"]["action"]
                        .as_str()
                        .unwrap_or_default()
                        .to_owned();
                    if action == "spawn" {
                        answered
                            .lock()
                            .expect("handshake receiver poisoned")
                            .recv()
                            .expect("the cheap call must be answered while the spawn is open");
                    }
                    let reply = json!({"accepted": true, "result": {"action": action}});
                    let mut body = serde_json::to_vec(&reply).unwrap();
                    body.push(b'\n');
                    let mut stream = reader.into_inner();
                    stream.write_all(&body).unwrap();
                    stream.flush().unwrap();
                    // Hold the connection open until the client has read the
                    // reply, mirroring the real worker's `serve_one`.
                    let _ = stream.read(&mut [0u8; 1]);
                });
            }
        });

        // The slow `spawn` is sent first, the cheap `list_agents` second. Only
        // concurrent dispatch can answer the cheap call first, because the
        // `spawn`'s reply is released by that answer being written. A dispatcher
        // that ran the calls in order would answer the `spawn` first — nothing
        // releases it, so it would fall back to its own budget — and the two
        // responses would come back the other way round.
        let input = format!(
            "{}\n{}\n",
            json!({"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"spawn_worker","arguments":{"task_name":"slow","instructions":"work","task_type":"straightforward"}}}),
            json!({"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"list_agents"}}),
        );
        let buffer = Arc::new(Mutex::new(Vec::<u8>::new()));
        run(
            input.as_bytes(),
            SharedWriter {
                written: Arc::clone(&buffer),
                cheap_call_answered,
            },
            &socket,
            None,
            SubagentMcpRole::Parent,
        )
        .unwrap();

        let written = buffer.lock().unwrap();
        let text = std::str::from_utf8(&written).unwrap();
        // Progress notifications carry no id; only the two responses do.
        let answered_ids = text
            .lines()
            .filter_map(|line| serde_json::from_str::<Value>(line).ok())
            .filter_map(|response| response["id"].as_u64())
            .collect::<Vec<_>>();
        assert_eq!(
            answered_ids,
            vec![2, 1],
            "the cheap list_agents response must be written before the slow spawn: {text}"
        );
    }

    /// A close is not finished when it is taken: the child is checkpointed, its
    /// transcript sealed and its process tree torn down, and until that ends the
    /// child still holds its share of the target's processes. Answering
    /// "accepted" let a parent spawn the replacement child on top of the one
    /// leaving, which exhausted a container's process slots (#1087). An
    /// unconfirmed close must say it is still closing and name the tool that can
    /// observe the child being gone.
    #[cfg(unix)]
    // Hard-won: #1087: premature close completion let replacement process trees overlap.
    #[test]
    fn an_unconfirmed_close_says_it_is_still_closing_rather_than_accepted() {
        use std::io::{BufReader, Read};
        use std::os::unix::net::UnixListener;

        let dir = tempfile::tempdir().unwrap();
        let socket = dir.path().join("subagents.sock");
        // Fake worker: take the close and never confirm it.
        let listener = UnixListener::bind(&socket).unwrap();
        std::thread::spawn(move || {
            let (stream, _) = listener.accept().unwrap();
            let mut reader = BufReader::new(stream);
            let mut line = String::new();
            reader.read_line(&mut line).unwrap();
            std::thread::sleep(Duration::from_secs(2));
            let _ = reader.into_inner().read(&mut [0u8; 1]);
        });

        let (value, is_error) = call_with_budget(
            &socket,
            None,
            SubagentMcpRole::Parent,
            Some(&json!({"name":"close","arguments":{"child_session_id":"c1"}})),
            &crate::mcp_stdio::Progress::silent(Duration::from_millis(50)),
            |_| Duration::from_millis(200),
        )
        .unwrap();

        assert!(
            !is_error,
            "an unconfirmed close is an answer with a next step, not a tool error: {value}"
        );
        assert_eq!(value["status"], "still_closing", "{value}");
        assert_eq!(value["closed"], false, "{value}");
        assert_eq!(value["child_session_id"], "c1", "{value}");
        let next = value["next_action"].as_str().expect("next_action text");
        assert!(
            next.contains("list_agents")
                && next.contains("stopped")
                && next.contains("replacement"),
            "{next}"
        );
    }

    /// A close only answers once Mjolnir has confirmed it, so the confirmed
    /// answer is the one a parent may act on. Nothing may manufacture an
    /// "accepted" answer while the close is still outstanding.
    #[cfg(unix)]
    // Hard-won: #1087: close was reported finished while teardown was still running.
    #[test]
    fn a_close_answers_only_once_mjolnir_confirms_the_child_is_gone() {
        use std::io::{BufReader, Read};
        use std::os::unix::net::UnixListener;
        use std::sync::mpsc;

        let dir = tempfile::tempdir().unwrap();
        let socket = dir.path().join("subagents.sock");
        let (child_is_gone, gone) = mpsc::channel::<()>();
        // Fake worker: hold the close until the test says the child is gone.
        let listener = UnixListener::bind(&socket).unwrap();
        std::thread::spawn(move || {
            let (stream, _) = listener.accept().unwrap();
            let mut reader = BufReader::new(stream);
            let mut line = String::new();
            reader.read_line(&mut line).unwrap();
            gone.recv().expect("the close must stay open until then");
            let reply = json!({
                "accepted": true,
                "result": {"is_error": false, "message": "{\"child_session_id\":\"c1\",\"closed\":true}"}
            });
            let mut body = serde_json::to_vec(&reply).unwrap();
            body.push(b'\n');
            let mut stream = reader.into_inner();
            stream.write_all(&body).unwrap();
            stream.flush().unwrap();
            let _ = stream.read(&mut [0u8; 1]);
        });

        let (answered, answer) = mpsc::channel();
        let closing = {
            let socket = socket.clone();
            std::thread::spawn(move || {
                let reply = call_with_budget(
                    &socket,
                    None,
                    SubagentMcpRole::Parent,
                    Some(&json!({"name":"close","arguments":{"child_session_id":"c1"}})),
                    &crate::mcp_stdio::Progress::silent(Duration::from_millis(50)),
                    |_| Duration::from_secs(30),
                );
                let _ = answered.send(());
                reply
            })
        };

        // The close cannot have been answered yet: the only reply it can get is
        // the one the fake worker is still holding.
        assert!(
            matches!(answer.try_recv(), Err(mpsc::TryRecvError::Empty)),
            "the close answered before the child was gone"
        );
        child_is_gone.send(()).unwrap();
        let (value, is_error) = closing.join().expect("close thread").unwrap();
        assert!(!is_error, "{value}");
        assert_eq!(value["closed"], true, "{value}");
    }
}
