use super::*;
use agent_client_protocol::v1::schema::SystemPrompt;
use std::path::Path;

/// One observed identity shared by credential installation and prompt dispatch.
/// Sampling supplemental recovery evidence never performs filesystem I/O.
#[derive(Debug, Clone, Default)]
pub struct ClaudeLoginIdentity(Arc<ClaudeLoginState>);

#[derive(Debug, Default)]
struct ClaudeLoginState {
    #[cfg_attr(not(unix), allow(dead_code))]
    installation: tokio::sync::Mutex<()>,
    observed: Mutex<(u64, Option<String>)>,
    file_fingerprint: Mutex<Option<String>>,
}

#[cfg_attr(not(unix), allow(dead_code))]
impl ClaudeLoginIdentity {
    pub(crate) fn snapshot(&self) -> (u64, Option<String>) {
        self.0
            .observed
            .lock()
            .expect("Claude login identity lock poisoned")
            .clone()
    }

    pub(crate) fn observe(&self, expected: u64, fingerprint: Option<String>) {
        let mut observed = self
            .0
            .observed
            .lock()
            .expect("Claude login identity lock poisoned");
        if observed.0 == expected {
            observed.1 = fingerprint;
        }
    }

    pub(crate) fn installed(&self, fingerprint: Option<String>) {
        let mut observed = self
            .0
            .observed
            .lock()
            .expect("Claude login identity lock poisoned");
        observed.0 = observed
            .0
            .checked_add(1)
            .expect("Claude login revision exhausted");
        observed.1 = fingerprint;
    }

    pub(crate) fn file_fingerprint(&self) -> Option<String> {
        self.0
            .file_fingerprint
            .lock()
            .expect("worker credential identity lock poisoned")
            .clone()
    }

    pub(crate) fn observe_file(&self, fingerprint: Option<String>) {
        *self
            .0
            .file_fingerprint
            .lock()
            .expect("worker credential identity lock poisoned") = fingerprint;
    }

    pub(crate) async fn installation(&self) -> tokio::sync::MutexGuard<'_, ()> {
        self.0.installation.lock().await
    }
}

/// A canceled filesystem operation must not hold Tokio shutdown.
pub(super) async fn file_read_off_runtime<T: Send + 'static>(
    name: &'static str,
    read: impl FnOnce() -> Result<T> + Send + std::panic::UnwindSafe + 'static,
) -> Result<T> {
    let (completed, result) = oneshot::channel();
    // Dropping this handle deliberately does not join a stalled filesystem.
    // Results and panics are reported even if the async caller has stopped.
    let _reader = std::thread::Builder::new()
        .name(name.into())
        .spawn(move || {
            let read =
                std::panic::catch_unwind(read).unwrap_or_else(|_| Err(anyhow!("{name} panicked")));
            if let Err(Err(error)) = completed.send(read) {
                tracing::warn!(%error, reader = name, "filesystem operation failed after its caller stopped");
            }
        })
        .with_context(|| format!("start {name}"))?;
    result.await.with_context(|| format!("receive {name}"))?
}

pub(crate) async fn read_claude_login_fingerprint(path: PathBuf) -> Result<Option<String>> {
    file_read_off_runtime("claude-login-read", move || {
        let (_, bytes) = mj_core::credentials::read_credential_file(HarnessKind::Claude, &path)?;
        Ok(mj_core::credentials::claude_access_token_fingerprint(
            &bytes,
        ))
    })
    .await
}

/// The worker's sub-agent socket and the `mj-agents` role it backs: a parent
/// delegates through it, a child only hands its report back.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct SubagentMcpSocket {
    pub path: PathBuf,
    pub role: mj_core::subagent::SubagentMcpRole,
    pub oracle: bool,
    pub orchestrators_enabled: bool,
    /// Whether a parent's spawn tool offers the subtle task type.
    pub subtle_subagents: bool,
    /// Whether this launch offers the `mj-review` server beside `mj-agents`.
    pub review_tools: bool,
    /// Actual profile registration outcome. Legacy shared Codex homes use ACP;
    /// shared Claude homes skip these tools entirely.
    pub profile_registration: bool,
}

pub(crate) fn launch_subagent_policy(
    config: &mj_core::worker_launch::WorkerLaunchConfig,
) -> mj_core::subagent::SubagentPolicy {
    if config.handback_tool {
        mj_core::subagent::SubagentPolicy::None
    } else {
        config.subagents.clone()
    }
}

pub(crate) fn launch_extra_mcp_servers(
    config: &mj_core::worker_launch::WorkerLaunchConfig,
) -> Vec<ReviewerMcpServer> {
    // Reviewer-specific entries win over a global server of the same name:
    // the review launch is the more specific configuration.
    let mut servers = config
        .mcp_servers
        .iter()
        .cloned()
        .map(|server| (server.name.clone(), server))
        .collect::<std::collections::BTreeMap<_, _>>();
    if let Some(reviewer) = &config.reviewer_launch {
        for server in &reviewer.mcp_servers {
            servers.insert(server.name.clone(), server.clone());
        }
    }
    servers
        .into_values()
        .map(|server| {
            let approved = writer_approves_server(config.reviewer_launch.as_ref(), &server.name);
            ReviewerMcpServer { server, approved }
        })
        .collect()
}

pub(super) fn writer_approves_server(
    review: Option<&mj_core::worker_launch::ReviewerLaunchConfig>,
    name: &str,
) -> bool {
    review.is_some_and(|review| {
        review.role == mj_core::worker_launch::ReviewChildRole::BriefWriter
            && review.mcp_servers.iter().any(|server| server.name == name)
    })
}

pub(crate) fn launch_util_mcp_socket(
    root: &Path,
    harness: HarnessKind,
    github_subscribe: bool,
    profile_registration: bool,
) -> Option<UtilMcpSocket> {
    if !crate::worker_runtime::supports_worker_integrations() {
        return None;
    }
    if mj_core::util_mcp::UtilMcpCapabilities::for_launch(harness, github_subscribe).is_empty() {
        return None;
    }
    Some(UtilMcpSocket {
        path: root.join(crate::worker_runtime::util_mcp::UTIL_MCP_SOCKET),
        github_subscribe,
        profile_registration,
    })
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct UtilMcpSocket {
    pub path: PathBuf,
    pub github_subscribe: bool,
    pub profile_registration: bool,
}

pub(crate) fn launch_subagent_mcp_socket(
    root: &std::path::Path,
    config: &mj_core::worker_launch::WorkerLaunchConfig,
    role: Option<mj_core::subagent::SubagentMcpRole>,
    profile_registration: bool,
) -> Option<SubagentMcpSocket> {
    if !crate::worker_runtime::supports_worker_integrations() {
        return None;
    }
    role.map(|role| SubagentMcpSocket {
        path: root.join(crate::worker_runtime::subagents::SUBAGENT_SOCKET),
        role,
        oracle: config.oracle,
        orchestrators_enabled: config.orchestrators_enabled,
        subtle_subagents: config.subtle_subagents,
        review_tools: config.review_tools(),
        profile_registration,
    })
}

/// One configured MCP server exposed to the reviewer harness.
#[derive(Debug, Clone)]
pub struct ReviewerMcpServer {
    server: mj_core::worker_launch::ReviewMcpServer,
    pub(super) approved: bool,
}

impl ReviewerMcpServer {
    pub fn new(server: mj_core::worker_launch::ReviewMcpServer) -> Self {
        Self {
            server,
            approved: false,
        }
    }
}

#[derive(Debug, Clone)]
pub struct LaunchSpec {
    pub login_identity: ClaudeLoginIdentity,
    /// Live availability shared with the worker control connection.
    pub operator_away: OperatorAway,
    pub clear_context_request: Option<ContextReset>,
    /// Settings to restore when a failed clear reloads the old conversation.
    pub context_restore: Option<ContextReset>,
    pub goal_recovery: Arc<Mutex<mj_core::goal::GoalRecoveryContext>>,
    pub command: PathBuf,
    pub args: Vec<String>,
    pub environment: BTreeMap<String, String>,
    pub cwd: PathBuf,
    pub additional_directories: Vec<PathBuf>,
    pub project_memory: Option<ProjectMemoryLaunchConfig>,

    /// Extra stdio MCP servers this session gets beyond project memory.
    /// Reviewers can receive configured servers here; the primary gets none.
    pub extra_mcp_servers: Vec<ReviewerMcpServer>,
    /// Delegation policy independently controls native tool suppression.
    pub subagent_policy: mj_core::subagent::SubagentPolicy,
    /// This session belongs to another Mjolnir session, independently of its MCP role.
    pub managed_subagent: bool,
    pub instruction_role: Option<InstructionRole>,
    /// Private Mjolnir socket: parent delegation or child handback.
    pub subagent_mcp_socket: Option<SubagentMcpSocket>,
    pub util_mcp_socket: Option<crate::acp::UtilMcpSocket>,
    /// The supervisor spec the bridge command reads, when this launch has
    /// one. It is rewritten from `accepted_config` before every bridge start,
    /// so a harness that can only take a selector before it opens a session
    /// gets the value this session accepted at *this* launch rather than the
    /// one it held when the worker started.
    pub bridge_spec_path: Option<PathBuf>,
    pub resume_session: Option<String>,
    /// History evidence for the native thread named by `resume_session`.
    pub native_session_history: NativeSessionHistory,
    /// Accepted selectors for this logical session, shared across native
    /// bridge replacements. Workers seed this from their durable relay.
    pub accepted_config: Arc<Mutex<AcceptedSessionConfig>>,
    /// The model this session was created for, from the launch config. See
    /// [`LaunchSpec::startup_model`].
    pub initial_model: Option<String>,
    pub harness: HarnessKind,
    /// For OpenCode, the staged logins this bridge's launch imported; the
    /// idle session reloads once they change. Set when the bridge starts.
    pub imported_logins: Option<super::ImportedLogins>,
    pub execution_policy: ExecutionPolicy,
    /// A discovery probe enumerates choices without selecting a policy mode.
    pub discovery: bool,
    /// The profile's approval choices from the launch config: the Claude
    /// permission mode, read only through `session_enforcement`, and whether
    /// the Mjolnir guardian reviews, read only through `Guardian::for_launch`.
    pub approval_choices: mj_core::config::ApprovalChoices,
    pub acp_activity: AcpActivityClock,
    /// When the step the agent is on began. Marked from the same handlers as
    /// `acp_activity`, but only where a new step actually starts.
    pub step_clock: StepClock,
    /// The tool calls the agent has open, shared with the durable relay that
    /// records them. The turn stall watchdog reads this: a turn blocked in a
    /// long tool call is working, however silent the protocol is (#1020).
    pub tools_in_flight: mj_core::activity::ToolsInFlight,
    /// Primary workers admit terminals and native resumes through the cut owner.
    /// Scratch ACP connections have no relay and leave this unset.
    pub terminal_owner: Option<std::sync::Weak<crate::relay::RelayCell>>,
    /// How long a running turn may go without a sign of life. `None` reads the
    /// process environment, which is what every launch does; a test sets it
    /// directly so it does not have to reach for a global.
    pub turn_context: mj_transcript::turn_context::TurnContext,
    /// Retained for source compatibility. Active ACP turns never consult Jev;
    /// completed-turn classification belongs to the durable relay coordinator.
    pub verdict: Option<VerdictSource>,
    pub stall_policy: Option<mj_core::activity::StallPolicy>,
}

impl LaunchSpec {
    /// The model the harness opens its session on: the one this session
    /// accepted, else the one it was created for.
    ///
    /// A harness that can only take its model before the session opens
    /// (Codex through `CODEX_CONFIG`, Claude through `session/new`) otherwise
    /// starts a new session on the profile default and is switched before
    /// its first turn. Codex prewarms its Responses connection with the
    /// default, and a sub-agent's first request for another model over that
    /// connection was refused (issue 1217). The accepted model wins as soon
    /// as there is one, so a model chosen later is never replaced by the one
    /// the session was created with.
    pub fn startup_model(&self) -> Option<String> {
        self.accepted_config
            .lock()
            .expect("accepted session configuration lock poisoned")
            .model
            .clone()
            .or_else(|| self.initial_model.clone())
    }
}

/// The project-history server's name.
const MEMORY_MCP_SERVER: &str = mj_core::worker_launch::MEMORY_MCP_SERVER;

pub(super) fn project_history_mcp(spec: &LaunchSpec) -> Vec<McpServer> {
    if !crate::worker_runtime::supports_worker_integrations() {
        return Vec::new();
    }
    if spec
        .project_memory
        .as_ref()
        .is_some_and(|memory| memory.mcp_delivery == ProjectMemoryMcpDelivery::HarnessProfile)
    {
        return Vec::new();
    }
    let Some(memory) = &spec.project_memory else {
        return Vec::new();
    };
    if spec.harness == HarnessKind::Claude && memory.history_socket.is_none() {
        return Vec::new();
    }
    let mut args = vec!["worker".into(), "memory-mcp".into()];
    if let Some(socket) = &memory.history_socket {
        args.extend([
            "--history-socket".into(),
            socket.to_string_lossy().into_owned(),
        ]);
    }
    vec![McpServer::Stdio(approve_owned_mcp(
        spec,
        McpServerStdio::new(MEMORY_MCP_SERVER, spec.command.clone()).args(args),
    ))]
}

pub(super) fn session_request_meta(
    spec: &LaunchSpec,
    include_history_tools: bool,
    reopening: bool,
) -> Option<serde_json::Map<String, serde_json::Value>> {
    if spec.harness == HarnessKind::Codex {
        // Codex can start an active stored goal during native open, before
        // Mjolnir can deliver its queued prompts.
        let pause_goal = reopening
            || spec
                .goal_recovery
                .lock()
                .expect("goal lock poisoned")
                .asking();
        let mut meta = serde_json::Map::from_iter([(
            "jetbrains".into(),
            serde_json::json!({"air":{"goal":{"resumePolicy": if pause_goal {"pause"} else {"preserve"}}}}),
        )]);
        // The launch policy owns suppression independently of MCP exposure:
        // None and children suppress native delegation without a parent socket.
        if spec.subagent_policy.suppresses_native() {
            meta.insert(
                "codex".into(),
                serde_json::json!({"options":{"disallowedTools":["spawn_agent"]}}),
            );
        }
        return Some(meta);
    }
    if spec.harness != HarnessKind::Claude {
        return None;
    }
    // Raw results cover cycles without an AIR task. Foreground prompts end
    // at PromptResponse, and announced autonomous turns at their task end.
    let mut claude_code = serde_json::Map::from_iter([(
        "emitRawSDKMessages".to_owned(),
        serde_json::json!([
            {"type": "result"},
        ]),
    )]);
    let mut options = serde_json::Map::from_iter([(
        "perTaskStopAffordance".to_owned(),
        serde_json::Value::Bool(true),
    )]);
    // Claude builds its resume catalogue before ACP selector restoration. With
    // setup-token auth, only an explicit startup pin retains the 1M model row.
    if let Some(model) = spec.startup_model() {
        options.insert("model".to_owned(), serde_json::Value::String(model));
    }
    if let Some(enabled) = super::session_config::session_enforcement(spec)
        .and_then(mj_core::config::ExecutionEnforcement::session_sandbox)
    {
        options.insert(
            "sandbox".to_owned(),
            serde_json::json!({ "enabled": enabled }),
        );
    }
    // Hide native discovery, messaging/resumption and workflow orchestration too.
    // TaskStop stays because it also manages background shell commands.
    if spec.subagent_policy.suppresses_native() {
        options.insert(
            "disallowedTools".to_owned(),
            serde_json::json!(["Agent", "Task", "ListAgents", "SendMessage", "Workflow"]),
        );
    }
    if spec.execution_policy == ExecutionPolicy::ConfiguredApprovals {
        // A harness whose approval destination is this request supplies the
        // rule here, so the grant is scoped to the session even when the home
        // is not one Mjolnir staged (see `HarnessKind::gh_approval`).
        let mut allowed = match spec.harness.gh_approval() {
            mj_core::config::GhApproval::SessionOptions => {
                vec![mj_core::config::HarnessKind::CLAUDE_GH_RULE.to_owned()]
            }
            _ => Vec::new(),
        };
        if include_history_tools {
            for server in project_history_mcp(spec) {
                if let McpServer::Stdio(server) = server {
                    allowed.push(format!("mcp__{}__*", server.name));
                }
            }
        }
        if let Some(socket) = &spec.subagent_mcp_socket {
            allowed.extend(
                socket
                    .role
                    .tool_names(socket.oracle, socket.orchestrators_enabled)
                    .iter()
                    .map(|tool| format!("mcp__{}__{tool}", mj_core::subagent::SUBAGENT_MCP_SERVER)),
            );
        }
        if spec
            .subagent_mcp_socket
            .as_ref()
            .is_some_and(|socket| socket.review_tools)
        {
            allowed.extend(
                mj_core::subagent::REVIEW_MCP_TOOLS
                    .iter()
                    .map(|tool| format!("mcp__{}__{tool}", mj_core::subagent::REVIEW_MCP_SERVER)),
            );
        }
        if let Some(socket) = &spec.util_mcp_socket {
            allowed.extend(
                mj_core::util_mcp::UtilMcpCapabilities::for_launch(
                    spec.harness,
                    socket.github_subscribe,
                )
                .tool_names()
                .iter()
                .map(|tool| format!("mcp__{}__{tool}", mj_core::util_mcp::UTIL_MCP_SERVER)),
            );
        }
        if !allowed.is_empty() {
            options.insert("allowedTools".to_owned(), serde_json::json!(allowed));
        }
    }
    claude_code.insert("options".to_owned(), serde_json::Value::Object(options));
    Some(serde_json::Map::from_iter([(
        "claudeCode".to_owned(),
        serde_json::Value::Object(claude_code),
    )]))
}

fn claude_acp_mcp(spec: &LaunchSpec) -> Option<McpServer> {
    let socket = spec.util_mcp_socket.as_ref()?;
    let capabilities =
        mj_core::util_mcp::UtilMcpCapabilities::for_launch(spec.harness, socket.github_subscribe);
    if socket.profile_registration || capabilities.is_empty() {
        return None;
    }
    let worker = std::env::current_exe().expect("locate worker for Claude MCP");
    Some(McpServer::Stdio(approve_owned_mcp(
        spec,
        McpServerStdio::new(mj_core::util_mcp::UTIL_MCP_SERVER, worker).args(
            mj_core::util_mcp::UtilMcpCapabilities::server_args(
                &socket.path,
                spec.harness,
                socket.github_subscribe,
            ),
        ),
    )))
}

/// The reviewer's configured MCP servers, for harnesses that accept a server
/// over ACP. Claude and Kimi read their staged profile instead, which the
/// controller writes while staging the reviewer.
pub(super) fn extra_mcp(spec: &LaunchSpec) -> Vec<McpServer> {
    let mut servers = if mj_core::worker_launch::ReviewMcpDelivery::for_harness(spec.harness)
        == mj_core::worker_launch::ReviewMcpDelivery::Acp
    {
        spec.extra_mcp_servers
            .iter()
            .map(|entry| {
                let server = &entry.server;
                let env = server
                    .env
                    .iter()
                    .map(|(name, value)| {
                        agent_client_protocol::v1::schema::EnvVariable::new(
                            name.clone(),
                            value.clone(),
                        )
                    })
                    .collect();
                let registration = McpServerStdio::new(server.name.clone(), server.command.clone())
                    .args(server.args.clone())
                    .env(env);
                McpServer::Stdio(if entry.approved {
                    approve_owned_mcp(spec, registration)
                } else {
                    registration
                })
            })
            .collect()
    } else {
        Vec::new()
    };
    servers.extend(subagent_acp_mcp(spec));
    servers.extend(review_acp_mcp(spec));
    servers.extend(claude_acp_mcp(spec));
    servers
}

/// The `mj-agents` server, when this launch delivers it over ACP. The worker
/// decides delivery after checking profile ownership. Legacy shared Codex
/// homes keep ACP delivery until the controller restages them.
fn subagent_acp_mcp(spec: &LaunchSpec) -> Option<McpServer> {
    if spec.harness == HarnessKind::Claude {
        return None;
    }
    let socket = spec.subagent_mcp_socket.as_ref()?;
    if socket.profile_registration {
        return None;
    }
    let worker = std::env::current_exe().unwrap_or_else(|_| PathBuf::from("hel"));
    let mut args = vec![
        "worker".into(),
        "subagent-mcp".into(),
        "--socket".into(),
        socket.path.to_string_lossy().into_owned(),
        // The server bounds a `wait` by what this harness's own MCP
        // client will hold open.
        "--harness".into(),
        spec.harness.id().to_owned(),
        "--role".into(),
        socket.role.id().to_owned(),
    ];
    if !socket.subtle_subagents {
        // Only the non-default value is passed, for older workers.
        args.extend(["--subtle-subagents".into(), "false".into()]);
    }
    Some(McpServer::Stdio(approve_owned_mcp(
        spec,
        McpServerStdio::new(mj_core::subagent::SUBAGENT_MCP_SERVER, worker).args(args),
    )))
}

/// The `mj-review` server, when this launch offers it and delivers it over
/// ACP, on the same terms as `mj-agents`.
fn review_acp_mcp(spec: &LaunchSpec) -> Option<McpServer> {
    if spec.harness == HarnessKind::Claude {
        return None;
    }
    let socket = spec.subagent_mcp_socket.as_ref()?;
    if socket.profile_registration || !socket.review_tools {
        return None;
    }
    let worker = std::env::current_exe().unwrap_or_else(|_| PathBuf::from("hel"));
    let args = socket
        .role
        .review_server_args(&socket.path, spec.harness.id());
    Some(McpServer::Stdio(approve_owned_mcp(
        spec,
        McpServerStdio::new(mj_core::subagent::REVIEW_MCP_SERVER, worker).args(args),
    )))
}

/// The Mjolnir-owned MCP servers this launch registers over ACP, each with the
/// tools it lists: project history, delegation and review. Reviewer servers a
/// person configured are not Mjolnir's, so they are never in this list.
pub(super) fn owned_acp_mcp_tools(spec: &LaunchSpec) -> Vec<(String, Vec<String>)> {
    let names = |tools: &[&str]| tools.iter().map(|tool| (*tool).to_owned()).collect();
    let mut owned = Vec::new();
    for server in project_history_mcp(spec) {
        if let McpServer::Stdio(server) = server {
            // The history server lists its tools only with a history socket.
            let tools = spec
                .project_memory
                .as_ref()
                .is_some_and(|memory| memory.history_socket.is_some())
                .then(mj_worker_mcp::memory_mcp::tool_names)
                .unwrap_or_default();
            owned.push((server.name, tools));
        }
    }
    if let (Some(McpServer::Stdio(server)), Some(socket)) =
        (subagent_acp_mcp(spec), &spec.subagent_mcp_socket)
    {
        owned.push((
            server.name,
            names(
                &socket
                    .role
                    .tool_names(socket.oracle, socket.orchestrators_enabled),
            ),
        ));
    }
    if let Some(McpServer::Stdio(server)) = review_acp_mcp(spec) {
        owned.push((server.name, names(mj_core::subagent::REVIEW_MCP_TOOLS)));
    }
    if let Some(McpServer::Stdio(server)) = claude_acp_mcp(spec) {
        owned.push((
            server.name,
            names(
                &mj_core::util_mcp::UtilMcpCapabilities::for_launch(
                    spec.harness,
                    spec.util_mcp_socket
                        .as_ref()
                        .expect("registered utility socket")
                        .github_subscribe,
                )
                .tool_names(),
            ),
        ));
    }
    owned
}

/// Only owned registrations opt in; yolo and other harnesses stay unchanged.
fn approve_owned_mcp(spec: &LaunchSpec, server: McpServerStdio) -> McpServerStdio {
    if spec.harness == HarnessKind::Codex
        && spec.execution_policy == ExecutionPolicy::ConfiguredApprovals
    {
        server.meta(serde_json::Map::from_iter([(
            "codex".into(),
            serde_json::json!({"defaultToolsApprovalMode": "approve"}),
        )]))
    } else {
        server
    }
}

/// The project agy runs every ACP conversation in (its log says
/// "Conversation using project ID: default-cli-project"). agy reads that
/// project's permission grants from `config/projects/<id>.json` under its
/// `--gemini-dir`.
const ANTIGRAVITY_PROJECT_ID: &str = "default-cli-project";

/// Every server name Mjolnir may register, so a grant left by an earlier
/// launch for a server this launch no longer registers is removed.
const OWNED_MCP_SERVERS: [&str; 5] = [
    MEMORY_MCP_SERVER,
    mj_core::util_mcp::UTIL_MCP_SERVER,
    mj_core::util_mcp::LEGACY_CLAUDE_MCP_SERVER,
    mj_core::subagent::SUBAGENT_MCP_SERVER,
    mj_core::subagent::REVIEW_MCP_SERVER,
];

/// agy's rule for commands whose first word is `gh`. Its Auto mode sends a
/// `gh` call that leaves the sandbox to its reviewer, and the worker grants
/// the command so an agent's GitHub work does not interrupt a person. agy
/// keeps a person's own `deny` rules above this one.
const ANTIGRAVITY_GH_GRANT: &str = "command(gh)";

/// Trust the Mjolnir-owned MCP servers this launch registered over ACP, for
/// agy in its guardian (Auto) mode, which asks a person before every MCP tool
/// call. agy names a call `mcp_<server>_<tool>` and the request says nothing
/// more, so the title cannot tell `mj-agents`/`send_message` from a foreign
/// server `mj-agents_send`/`message`. agy's own grant rule
/// `mcp(<server>/*)` names the server, and agy matches it against the server
/// that owns the tool, so the lookalike still asks (checked against agy 1.5.15;
/// `tests/e2e/antigravity_owned_mcp_grants.py` repeats the check). That is the
/// whole mechanism: the worker answers none of agy's permission requests for
/// these servers. Claude's allowed tools and Codex's server approval mode do
/// the same for those harnesses.
///
/// Also grant reads below the home directory agy sees in its launch environment.
/// A trailing directory separator allows nested files and keeps sibling paths
/// outside the grant (checked against agy 1.5.15). This grants no home writes
/// or commands; agy keeps applying its Auto-mode policy to those tools. One
/// command grant is staged: `command(gh)`, Mjolnir's GitHub CLI approval, so
/// an agent's issue and pull-request work reaches no person. A person's own
/// `deny` rules stay above it.
///
/// Also grant `write_file(<dir>/)` for each of the session's additional
/// directories. In agy's terminal sandbox (1.5.15) the working directory stays
/// writable but an additional directory is read-only unless such a grant
/// exists, so a borrowed child's owner clone, extra repositories, mounts,
/// project memory, and tool caches would otherwise be read-only there. A
/// directory's own `.git` stays read-only whatever agy is granted (checked
/// against agy 1.5.15).
///
/// Unconstrained targets run agy with `--dangerously-skip-permissions`, which
/// already approves every call.
pub(super) fn stage_antigravity_grants(spec: &LaunchSpec) -> Result<()> {
    if spec.harness != HarnessKind::Antigravity
        || spec.execution_policy != ExecutionPolicy::ConfiguredApprovals
    {
        return Ok(());
    }
    let home = spec
        .environment
        .get(spec.harness.home_env())
        .map(|value| spec.harness.home_from_environment(value))
        .with_context(|| {
            format!(
                "the Antigravity launch has no {}, so its permission grants cannot be staged",
                spec.harness.home_env()
            )
        })?;
    // agy uses Go's os.UserHomeDir: USERPROFILE on Windows, HOME elsewhere.
    // Its process receives exactly spec.environment, without worker inheritance.
    let home_variable = if cfg!(windows) { "USERPROFILE" } else { "HOME" };
    let user_home = PathBuf::from(spec.environment.get(home_variable).with_context(|| {
        format!(
            "the Antigravity launch has no {home_variable}, so its home read grant cannot be staged"
        )
    })?);
    anyhow::ensure!(
        user_home.is_absolute() && user_home.parent().is_some(),
        "Antigravity {home_variable} must name an absolute home directory below the filesystem root: {}",
        user_home.display()
    );
    let path = home
        .join("config/projects")
        .join(format!("{ANTIGRAVITY_PROJECT_ID}.json"));
    let existing: Option<serde_json::Value> = match std::fs::read(&path) {
        Ok(bytes) => Some(
            serde_json::from_slice(&bytes)
                .with_context(|| format!("parse Antigravity project file {}", path.display()))?,
        ),
        Err(error) if error.kind() == std::io::ErrorKind::NotFound => None,
        Err(error) => {
            return Err(error)
                .with_context(|| format!("read Antigravity project file {}", path.display()));
        }
    };
    // Every home read rule a launch has staged into this profile, so a later
    // launch with another home removes the earlier rule instead of keeping
    // both homes readable. It is written before the project file, so a rule
    // can never reach the project file without being recorded here first.
    // It lives outside agy's config directory, which agy reads as its own.
    let staged_path = home.join("mj-home-read-grants.json");
    let mut staged_reads = read_staged_rules(&staged_path)?;
    let read_rule = home_read_rule(&user_home)?;
    if !staged_reads.contains(&read_rule) {
        staged_reads.push(read_rule.clone());
        write_staged_rules(&staged_path, &staged_reads)?;
    }
    // The write rules follow the same ordering for the same reason: recorded
    // first, so a launch with other directories later removes them. Each
    // launch records the union with the earlier rules before the project
    // file changes, and trims the record to its own rules after. A rule the
    // project file already holds that no launch recorded is a person's own:
    // it stays in `allow` and is never recorded, so no later launch removes it.
    let staged_writes_path = home.join("mj-staged-write-grants.json");
    let mut staged_writes = read_staged_rules(&staged_writes_path)?;
    let mut recorded = staged_writes.clone();
    let allowed = existing
        .as_ref()
        .and_then(|project| project.pointer("/permissionGrants/permissionGrants/allow"))
        .and_then(serde_json::Value::as_array);
    let mut write_rules = Vec::new();
    for directory in &spec.additional_directories {
        let rule = directory_write_rule(directory)?;
        let persons_own = !staged_writes.contains(&rule)
            && allowed.is_some_and(|allow| allow.iter().any(|entry| entry.as_str() == Some(&rule)));
        if !persons_own && !write_rules.contains(&rule) {
            write_rules.push(rule);
        }
    }
    for rule in &write_rules {
        if !staged_writes.contains(rule) {
            staged_writes.push(rule.clone());
        }
    }
    if staged_writes != recorded {
        write_staged_rules(&staged_writes_path, &staged_writes)?;
        recorded = staged_writes.clone();
    }
    let servers = owned_acp_mcp_tools(spec)
        .into_iter()
        .map(|(server, _)| server)
        .collect::<Vec<_>>();
    let mut project = with_antigravity_grants(
        existing,
        &servers,
        &read_rule,
        &staged_reads,
        &write_rules,
        &staged_writes,
    )
    .with_context(|| format!("update Antigravity project file {}", path.display()))?;
    project.push(b'\n');
    mj_core::config::atomic_write(&path, &project)
        .with_context(|| format!("write Antigravity project file {}", path.display()))?;
    if recorded != write_rules {
        write_staged_rules(&staged_writes_path, &write_rules)?;
    }
    Ok(())
}

/// The rules a launch has staged into the profile, in `path`; none if no
/// launch has staged any yet. It lives outside agy's config directory, which
/// agy reads as its own.
fn read_staged_rules(path: &Path) -> Result<Vec<String>> {
    match std::fs::read(path) {
        Ok(bytes) => {
            serde_json::from_slice(&bytes).with_context(|| format!("parse {}", path.display()))
        }
        Err(error) if error.kind() == std::io::ErrorKind::NotFound => Ok(Vec::new()),
        Err(error) => Err(error).with_context(|| format!("read {}", path.display())),
    }
}

fn write_staged_rules(path: &Path, rules: &[String]) -> Result<()> {
    let mut bytes =
        serde_json::to_vec_pretty(rules).context("serialize the staged Antigravity grants")?;
    bytes.push(b'\n');
    mj_core::config::atomic_write(path, &bytes).with_context(|| format!("write {}", path.display()))
}

/// agy's rule for writes below an additional directory, with the same
/// trailing-separator boundary as `home_read_rule`. A relative directory or
/// the filesystem root fails visibly instead of granting writes elsewhere.
fn directory_write_rule(directory: &Path) -> Result<String> {
    anyhow::ensure!(
        directory.is_absolute() && directory.parent().is_some(),
        "an Antigravity additional directory must be an absolute path below the filesystem root: {}",
        directory.display()
    );
    Ok(format!(
        "write_file({})",
        directory.join("").to_str().with_context(|| format!(
            "Antigravity additional directory is not UTF-8: {}",
            directory.display()
        ))?
    ))
}

/// agy's rule for reads below `user_home`. The trailing separator keeps
/// same-prefix siblings such as `/home/al2` outside a grant for `/home/al`.
fn home_read_rule(user_home: &Path) -> Result<String> {
    Ok(format!(
        "read_file({})",
        user_home
            .join("")
            .to_str()
            .context("Antigravity home is not UTF-8")?
    ))
}

/// agy's project file with `mcp(<server>/*)` allowed for `servers` and for no
/// other Mjolnir server, plus `read_rule` and `write_rules` and none of the
/// earlier `staged_reads` or `staged_writes`. Other project entries and
/// grants, including a person's own `write_file` rules, are preserved.
fn with_antigravity_grants(
    existing: Option<serde_json::Value>,
    servers: &[String],
    read_rule: &str,
    staged_reads: &[String],
    write_rules: &[String],
    staged_writes: &[String],
) -> Result<Vec<u8>> {
    fn object<'a>(
        parent: &'a mut serde_json::Map<String, serde_json::Value>,
        key: &str,
    ) -> Result<&'a mut serde_json::Map<String, serde_json::Value>> {
        parent
            .entry(key)
            .or_insert_with(|| serde_json::Value::Object(serde_json::Map::new()))
            .as_object_mut()
            .with_context(|| format!("{key} is not a JSON object"))
    }
    let rule = |server: &str| format!("mcp({server}/*)");
    let mut project = existing.unwrap_or_else(|| serde_json::Value::Object(serde_json::Map::new()));
    let root = project
        .as_object_mut()
        .context("the project file is not a JSON object")?;
    let grants = object(root, "permissionGrants")?;
    let config = object(grants, "permissionGrants")?;
    let allow = config
        .entry("allow")
        .or_insert_with(|| serde_json::Value::Array(Vec::new()))
        .as_array_mut()
        .context("allow is not a JSON array")?;
    let owned = OWNED_MCP_SERVERS.map(rule);
    allow.retain(|entry| {
        !entry.as_str().is_some_and(|rule| {
            rule == read_rule
                || rule == ANTIGRAVITY_GH_GRANT
                || staged_reads.iter().any(|staged| staged == rule)
                || staged_writes.iter().any(|staged| staged == rule)
                || write_rules.iter().any(|staged| staged == rule)
                || owned.iter().any(|owned| owned == rule)
        })
    });
    allow.extend(
        servers
            .iter()
            .map(|server| serde_json::Value::String(rule(server))),
    );
    allow.push(serde_json::Value::String(read_rule.to_owned()));
    allow.extend(write_rules.iter().cloned().map(serde_json::Value::String));
    allow.push(serde_json::Value::String(ANTIGRAVITY_GH_GRANT.to_owned()));
    serde_json::to_vec_pretty(&project).context("serialize the project file")
}

fn session_mcp(spec: &LaunchSpec, include_history_tools: bool) -> Vec<McpServer> {
    let mut servers = extra_mcp(spec);
    if include_history_tools {
        servers.extend(project_history_mcp(spec));
    }
    servers
}

/// Environment variables that name Mjolnir's build-tool cache directories. The
/// worker adds these to the session's additional directories, and the notice
/// for directories a harness cannot take uses them to say what was dropped.
pub(crate) const TOOL_CACHE_DIRECTORY_VARIABLES: [&str; 3] =
    ["MJ_TOOL_CACHE_DIR", "MJ_NX_HOME_DIR", "MJ_TOOL_CACHE_HOME"];

/// The additional directories one ACP connection can take, and what could not
/// be passed.
///
/// An agent that accepts `additionalDirectories` says so in
/// `sessionCapabilities`. One that does not rejects a non-empty list and
/// fails session creation (Grok Build: "a session works only in its cwd",
/// #1433), so the list is withheld from it and the session starts with its
/// working directory alone.
pub(super) struct SessionDirectories {
    pub accepted: Vec<PathBuf>,
    /// Set when directories were withheld: what the person should know.
    pub notice: Option<String>,
}

impl SessionDirectories {
    pub(super) fn negotiate(
        spec: &LaunchSpec,
        capabilities: &agent_client_protocol::v1::schema::SessionCapabilities,
    ) -> Self {
        if capabilities.additional_directories.is_some() || spec.additional_directories.is_empty() {
            return Self {
                accepted: spec.additional_directories.clone(),
                notice: None,
            };
        }
        let tool_cache = TOOL_CACHE_DIRECTORY_VARIABLES
            .iter()
            .filter_map(|name| spec.environment.get(*name).map(PathBuf::from))
            .collect::<Vec<_>>();
        let described = spec
            .additional_directories
            .iter()
            .map(|directory| {
                let kind = if spec
                    .project_memory
                    .as_ref()
                    .is_some_and(|memory| &memory.root == directory)
                {
                    "project memory"
                } else if tool_cache.contains(directory) {
                    "tool cache"
                } else {
                    "workspace directory"
                };
                format!("{kind} {}", directory.display())
            })
            .collect::<Vec<_>>()
            .join("; ");
        Self {
            accepted: Vec::new(),
            notice: Some(format!(
                "{} does not accept additional directories over ACP and limits a session to its working directory, so this session starts without them: {described}. The agent may not be able to read or write these directories.",
                spec.harness.display_name()
            )),
        }
    }
}

/// Keep vendor prompt shapes at the ACP request boundary.
#[derive(Debug, Clone)]
pub(super) enum SystemPromptAppend {
    Standard(SystemPrompt),
    Antigravity(String),
}

fn system_prompt_parameters(
    mut meta: Option<serde_json::Map<String, serde_json::Value>>,
    prompt: Option<SystemPromptAppend>,
) -> (
    Option<serde_json::Map<String, serde_json::Value>>,
    Option<SystemPrompt>,
) {
    match prompt {
        Some(SystemPromptAppend::Standard(prompt)) => (meta, Some(prompt)),
        Some(SystemPromptAppend::Antigravity(text)) => {
            let vendor = meta
                .get_or_insert_with(Default::default)
                .entry("antigravity")
                .or_insert_with(|| serde_json::json!({}));
            vendor
                .as_object_mut()
                .expect("Antigravity metadata must be an object")
                .insert("systemPrompt".into(), serde_json::json!({"append":text}));
            (meta, None)
        }
        None => (meta, None),
    }
}

pub(super) fn new_session_request(
    spec: &LaunchSpec,
    directories: &[PathBuf],
    include_history_tools: bool,
    system_prompt: Option<SystemPromptAppend>,
) -> NewSessionRequest {
    let (meta, system_prompt) = system_prompt_parameters(
        session_request_meta(spec, include_history_tools, false),
        system_prompt,
    );
    let request = NewSessionRequest::new(spec.cwd.clone())
        .system_prompt(system_prompt)
        .additional_directories(directories.to_vec())
        .meta(meta);
    request.mcp_servers(session_mcp(spec, include_history_tools))
}

pub(super) fn load_session_request(
    spec: &LaunchSpec,
    directories: &[PathBuf],
    session_id: SessionId,
    system_prompt: Option<SystemPromptAppend>,
) -> LoadSessionRequest {
    let (meta, system_prompt) =
        system_prompt_parameters(session_request_meta(spec, true, true), system_prompt);
    LoadSessionRequest::new(session_id, spec.cwd.clone())
        .system_prompt(system_prompt)
        .additional_directories(directories.to_vec())
        // The servers Mjolnir owns travel on every launch, because a bridge
        // that opens the session again is a new harness process: Codex builds
        // the resumed thread's MCP set from this request and recovers nothing
        // it was not given (#1085). Replay filtering belongs to the notification
        // handler; omitting history here removes its tools after restart.
        .mcp_servers(session_mcp(spec, true))
        .meta(meta)
}

pub(super) fn resume_session_request(
    spec: &LaunchSpec,
    directories: &[PathBuf],
    session_id: SessionId,
    system_prompt: Option<SystemPromptAppend>,
) -> ResumeSessionRequest {
    let (meta, system_prompt) =
        system_prompt_parameters(session_request_meta(spec, true, true), system_prompt);
    ResumeSessionRequest::new(session_id, spec.cwd.clone())
        .system_prompt(system_prompt)
        .additional_directories(directories.to_vec())
        .mcp_servers(session_mcp(spec, true))
        .meta(meta)
}

/// Settings captured from the old native conversation before retiring it.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct ContextReset {
    pub request_id: String,
    pub selectors: Vec<(String, String)>,
    pub mode: Option<String>,
}
