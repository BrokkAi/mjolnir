use super::*;

/// HTTP API v1 clients reject the call ID in a permission form.
pub(super) fn to_v1_elicitation(request: &mut mj_core::elicitation::ElicitationRequest) {
    if let Some(form) = request.tool_permission.as_mut() {
        form.tool_call_id = None;
    }
}

pub(super) fn v1_elicitations(
    requests: &[mj_core::elicitation::ElicitationRequest],
) -> Vec<mj_core::elicitation::ElicitationRequest> {
    let mut requests = requests.to_vec();
    requests.iter_mut().for_each(to_v1_elicitation);
    requests
}

fn serialize_v1_elicitations<S: serde::Serializer>(
    requests: &[mj_core::elicitation::ElicitationRequest],
    serializer: S,
) -> std::result::Result<S::Ok, S::Error> {
    serde::Serialize::serialize(&v1_elicitations(requests), serializer)
}

/// An externally produced item waiting in a session's durable mailbox.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct MailboxEventRequest {
    /// Idempotency key chosen by the producer.
    pub key: String,
    /// Untrusted event text shown to the session.
    pub text: String,
    #[serde(default)]
    pub wake: bool,
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct MailboxEventResponse {
    pub key: String,
    /// False when this exact event was already accepted into the outbox.
    pub inserted: bool,
}

/// Result of delivering one message to a session: through its mailbox, as a
/// queued prompt for an older worker, or, for a message from the user, as the
/// user's prompt (`via: "turn"`).
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct SessionMessageResponse {
    pub session_id: String,
    pub via: String,
    /// Worker-reported delivery timing for mailbox messages. Omitted when
    /// the live worker has not published this capability.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub mailbox_delivery: Option<mj_core::mailbox::MailboxDeliveryMode>,
    /// Human-readable explanation when delivery waits for the recipient turn.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub note: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub turn_id: Option<u64>,
    /// Internal routing detail used to preserve the shipped child-tool result
    /// shape. It is not part of the HTTP response contract.
    #[serde(skip)]
    pub managed_child: bool,
    #[serde(skip)]
    pub uncertain_reason: Option<String>,
    #[serde(skip)]
    pub event_key: Option<String>,
}

/// A message sent by the CLI or another authenticated API client.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct SessionMessageRequest {
    /// Stable identity across retries after an uncertain response. For a
    /// message from the user it is the prompt's command ID.
    pub request_id: String,
    pub text: String,
    /// Session asserted by the local caller, when this process runs inside a
    /// session worker. The daemon verifies that it exists and is top-level.
    /// Without it the message is from the user and is submitted as the
    /// user's prompt.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub sender_session_id: Option<String>,
}

/// Query selecting the GitHub App installation whose token should be returned.
#[derive(Debug, Default)]
pub struct GithubTokenQuery {
    pub owner: Option<String>,
    pub repo: Vec<String>,
}

/// A currently valid installation access token. Callers must keep it out of
/// logs and persistent session state.
#[derive(Debug, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct GithubTokenResponse {
    pub token: String,
}

/// Comparison and representation requested for a session's working-tree diff.
#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct DiffOptions {
    pub base: Option<String>,
    #[serde(default)]
    pub json: bool,
    #[serde(default)]
    pub paths: Vec<String>,
}

/// One session as the API presents it. This is a narrower, more stable shape
/// than the viewer's own session projection, which changes whenever the browser
/// needs something new.
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct ApiSession {
    /// Time at which the daemon published the latest live checkpoint.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub live_checkpoint_published_at: Option<String>,
    #[serde(default)]
    pub attention: mj_core::attention::SessionAttention,
    /// Tasks currently observed by the daemon, including their stop capability.
    #[serde(default)]
    pub background_tasks: Vec<crate::server::ViewerBackgroundTask>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub assessment: Option<mj_core::assessment::Summary>,
    #[serde(default)]
    pub subagents: mj_core::subagent::SubagentPolicy,
    /// Immutable starting selection, named as `StartSessionRequest` names
    /// it; session readiness verifies preparation.
    /// Commit the workspace started checked out at, when one was named.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub at: Option<String>,
    /// Branch created at `at`, or the existing branch checked out without it.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub branch: Option<String>,
    /// Diff base the session was started with; `at` unless another was named.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub base: Option<String>,
    /// Whether the workspace started with `at`, `base` and their ancestors
    /// only, as `StartSessionRequest::no_later_history` asked.
    #[serde(default, skip_serializing_if = "std::ops::Not::not")]
    pub no_later_history: bool,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub background_work: Option<ApiBackgroundWork>,
    pub id: String,
    pub workspace_id: String,
    pub title: String,
    pub harness_kind: String,
    pub profile_id: String,
    pub target_id: String,
    pub bundle_id: String,
    pub state: String,
    pub lifecycle: ViewerLifecycleCategory,
    pub chat_phase: crate::server::ViewerChatPhase,
    /// Whether this session’s own worker is idle.
    pub is_idle: bool,
    #[serde(default)]
    pub subtree_idle: bool,
    #[serde(default)]
    pub working_subagents: usize,
    /// What this session is doing, in more detail than `chat_phase`'s four
    /// values allow: in particular it can say that the daemon cannot see the
    /// worker and report what it last knew, rather than claiming idleness it
    /// cannot prove.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub activity_state: Option<mj_core::activity::ActivityState>,
    /// Active lifecycle operation and its current stages, on session detail.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub operation: Option<crate::server::ViewerOperation>,
    /// The daemon's worker connection, on session detail when observed.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub relay: Option<RelayHealth>,
    pub has_error: bool,
    /// A launch failure or a safe lifecycle failure, including a failed Move.
    /// Raw runtime error text is deliberately not published for a running
    /// session. Why a *turn* failed travels in `last_turn_diagnostic`,
    /// which a single-session query fills.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub error: Option<String>,
    /// Why this session's target cannot take writes: its disk is full.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub storage_problem: Option<String>,
    /// Profile login failure reported by the daemon, when available.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub profile_login_error: Option<String>,
    pub created_at: String,
    pub updated_at: String,
    /// How the last finished prompt ended. Absent unless the caller asked for
    /// one session by id or waited on it, because the dashboard projection the
    /// list is built from does not carry turn identity.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub last_turn_outcome: Option<MaterializedTurnOutcome>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub last_turn_diagnostic: Option<mj_core::diagnostic::TurnDiagnostic>,
    #[serde(default)]
    pub config_options: Vec<crate::server::ViewerConfigOption>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub turn_controls: Option<mj_core::relay::TurnControls>,
    #[serde(
        default,
        skip_serializing_if = "Vec::is_empty",
        serialize_with = "serialize_v1_elicitations"
    )]
    pub pending_elicitations: Vec<mj_core::elicitation::ElicitationRequest>,
}

impl From<&ViewerSession> for ApiSession {
    fn from(session: &ViewerSession) -> Self {
        Self {
            live_checkpoint_published_at: None,
            attention: session.attention,
            background_tasks: session.background_tasks.clone(),
            assessment: None,
            subagents: session.subagents.clone(),
            background_work: None,
            at: session.at.clone(),
            branch: session.branch.clone(),
            base: session.base.clone(),
            no_later_history: session.no_later_history,
            id: session.id.clone(),
            workspace_id: session.workspace_id.clone(),
            title: session.title.clone(),
            harness_kind: session.harness_kind.clone(),
            profile_id: session.profile_id.clone(),
            target_id: session.target_id.clone(),
            bundle_id: session.bundle_id.clone(),
            state: session.state.clone(),
            lifecycle: session.lifecycle,
            chat_phase: session.chat_phase,
            is_idle: session.is_idle,
            subtree_idle: session.is_idle && !session.verdict.working,
            working_subagents: session.verdict.working_descendants,
            activity_state: session.activity_state.clone(),
            operation: None,
            relay: None,
            has_error: session.has_error,
            error: session.launch_error.clone(),
            storage_problem: session.storage_problem.clone(),
            profile_login_error: None,
            created_at: session.created_at.clone(),
            updated_at: session.updated_at.clone(),
            last_turn_outcome: None,
            last_turn_diagnostic: None,
            config_options: session.config_options.clone(),
            turn_controls: session.turn_controls.as_deref().cloned(),
            pending_elicitations: session.pending_elicitations.clone(),
        }
    }
}

pub use mj_client::http::StopBackgroundTaskRequest;

#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct SessionListResponse {
    pub sessions: Vec<ApiSession>,
}

/// The workspaces the daemon holds, newest opening first, exactly as the
/// terminal's workspace tabs and the viewer's list see them.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct WorkspaceListResponse {
    pub workspaces: Vec<mj_core::workspace::WorkspaceRecord>,
}

/// Name the workspace to work in. The name is the identity: it is trimmed, at
/// most 64 characters, and unique case-insensitively, so naming one that
/// already exists returns it rather than making a second.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct CreateWorkspaceRequest {
    pub name: String,
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct CreateWorkspaceResponse {
    pub workspace: mj_core::workspace::WorkspaceRecord,
}

/// Create a session and, optionally, send its first prompt. Served in M2.
///
/// `profile_id` and `target_id` may be omitted, and each resolves
/// independently: a caller may name a profile and take the saved default
/// target. When `model` is supplied without `profile_id`, the daemon considers
/// all configured, usable profiles and ranks them by quota, using the saved
/// default profile as the tie-breaking anchor. An omitted
/// identifier otherwise comes from the pair the user last saved with the
/// `mj go` workflow, which the first setup also becomes, so a caller that has
/// never read `config.toml` can create a session by naming neither. The
/// controller still receives two explicit identifiers, because a session
/// whose profile was implicit would be a session nobody can explain later.
#[derive(Debug, Clone, Default, PartialEq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct StartSessionRequest {
    /// Save this session's container size as the default for its physical
    /// host. False preserves the existing saved size or the baseline.
    #[serde(default, skip_serializing_if = "std::ops::Not::not")]
    pub remember_container_size: bool,
    #[serde(default)]
    pub create_managed_worktree: Option<bool>,
    /// Full commit object ID to start the workspace at: an exact checkout of
    /// the bundle's primary repository, detached unless `branch` is given.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub at: Option<String>,
    /// With `at`, the new branch created there; otherwise the existing branch
    /// to check out in a new isolated workspace.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub branch: Option<String>,
    /// Diff base, when it is not `at`. Without `at`, also the starting
    /// revision for a raw managed worktree.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub base: Option<String>,
    /// With `at`, start the workspace with `at`, `base` and their ancestors
    /// only: no `origin` remote, remote-tracking refs, tags, or clone-cache
    /// objects. `base` must then be a full commit object ID, and the bundle
    /// must hold one repository. Resume and Move keep this limit: the
    /// workspace gets back only that history and the session's own work.
    #[serde(default, skip_serializing_if = "std::ops::Not::not")]
    pub no_later_history: bool,
    /// Omitted tries Mjolnir and may fall back to the selected harness's default.
    #[serde(default)]
    pub subagents: Option<mj_core::subagent::SubagentPolicy>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub oracle: Option<bool>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub oracle_choice: Option<mj_core::config::SubagentChoice>,
    /// Review for this session: `off`, `push` or `inherit`. Omitted follows
    /// `[review]`.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    #[serde(deserialize_with = "super::super::actions::deserialize_api_session_review")]
    pub review: Option<mj_core::config::SessionReview>,
    /// Start the session with no project memory: nothing from the workspace's
    /// project memory is injected and the harness is offered no memory
    /// directory. Omitted or false keeps the workspace's project memory.
    #[serde(default, skip_serializing_if = "std::ops::Not::not")]
    pub no_project_memory: bool,
    /// Exclude this session and its children from GitHub watcher delivery targets.
    #[serde(default, skip_serializing_if = "std::ops::Not::not")]
    pub no_github_events: bool,
    /// Withhold GitHub credentials; inherited by children.
    #[serde(default, skip_serializing_if = "std::ops::Not::not")]
    pub no_github_credentials: bool,
    /// Start the session with notifications ignored, as if `Ignore Session`
    /// had been chosen at creation.
    #[serde(default, skip_serializing_if = "std::ops::Not::not")]
    pub notifications_ignored: bool,
    #[serde(default)]
    pub workspace_id: Option<String>,
    /// Omitted follows the saved default, or anchors model-based profile
    /// selection when `model` is supplied.
    #[serde(default)]
    pub profile_id: Option<String>,
    /// Omitted follows the saved default. See the type's own documentation.
    #[serde(default)]
    pub target_id: Option<String>,
    #[serde(default)]
    pub bundle_id: Option<String>,
    /// A directory on the bare target, or a checkout on the controller host
    /// from which to discover a bundle for an isolated target.
    #[serde(default)]
    pub project_directory: Option<PathBuf>,
    #[serde(default)]
    pub title: Option<String>,
    #[serde(default)]
    pub model: Option<String>,
    #[serde(default)]
    pub effort: Option<String>,
    #[serde(default)]
    pub prompt: Option<String>,
    /// Container CPU limit, at least 2. Omitted takes the target's default
    /// size, the one the viewer's create form selects. Container targets only.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub cpus: Option<u64>,
    /// Container memory limit in bytes, at least 4 GiB, defaulted like `cpus`.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub memory_bytes: Option<u64>,
}

/// Resume a stopped, lost, or failed session. Every field is optional: the
/// session's own record supplies what the caller does not name, which is what
/// makes `POST .../resume` with no body the scriptable "continue this session"
/// call.
#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct ResumeSessionRequest {
    /// Profile to resume on. Defaults to the one the session last ran.
    #[serde(default)]
    pub profile_id: Option<String>,
    /// Target template to provision. Defaults to the session's own.
    #[serde(default)]
    pub target_id: Option<String>,
    /// Workspace the resumed session belongs to. Defaults to its own.
    #[serde(default)]
    pub workspace_id: Option<String>,
    /// Whether prompts queued when the session stopped are started or
    /// discarded. Defaults to `start`, which is what the terminal's own resume
    /// wizard defaults to.
    #[serde(default)]
    pub queue: Option<mj_core::state::ResumeQueueDisposition>,
}

/// What a resume was accepted as: the settings it will actually use, resolved
/// from the request and the session's record.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct ResumeSessionResponse {
    pub session_id: String,
    pub workspace_id: String,
    pub profile_id: String,
    pub target_id: String,
}

/// What a suspend was accepted as. A suspend stops the session's active
/// Mjolnir sub-agents without a checkpoint and suspends the session alone.
#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
pub struct SuspendSessionResponse {
    #[serde(default)]
    pub session_id: String,
    /// Active sub-agents the suspend stops.
    #[serde(default)]
    pub stopped_subagents: usize,
    /// How many of those have not handed back their report.
    #[serde(default)]
    pub subagents_not_handed_back: usize,
    /// "N sub-agents have not handed back; suspending stops them", when any
    /// have not.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub warning: Option<String>,
}

#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct StartSessionResponse {
    pub session_id: String,
    /// The turn the follow-up prompt was accepted as, once it has been
    /// submitted. Creation answers before that, so it is usually absent.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub turn_id: Option<u64>,
    /// Something to tell the person about the session as created, such as
    /// review being turned off because its folder has no Git commits.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub notice: Option<String>,
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct SpawnSubagentRequest {
    /// Withhold credentials from this child; a parent's opt-out is always inherited.
    #[serde(default, skip_serializing_if = "std::ops::Not::not")]
    pub no_github_credentials: bool,
    pub task_name: String,
    pub instructions: String,
    #[serde(default)]
    pub task_type: Option<mj_core::subagent::SubagentTaskType>,
    #[serde(default)]
    pub working_directory: Option<PathBuf>,
}

pub use mj_accounts::profile_scheduler::{CandidateQuota, SubagentCandidate, SubagentCandidates};

#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct SubagentView {
    pub parent_session_id: String,
    pub task_name: String,
    pub session: ApiSession,
}

#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct SubagentListResponse {
    pub subagents: Vec<SubagentView>,
}

#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct PromptRequest {
    pub text: String,
    /// Caller-chosen relay command identity for recovery after a lost reply.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub command_id: Option<String>,
}

#[derive(Debug, Clone, Default, PartialEq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct ClearQueueRequest {
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub command_id: Option<String>,
}

#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct PromptResponse {
    /// The relay acceptance ordinal for this prompt, which is what `wait`
    /// takes as `turn_id`.
    pub turn_id: u64,
}

#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct WaitCapacityRetry {
    pub attempt: u32,
    pub retry_at_ms: i64,
}

impl From<&CapacityRetry> for WaitCapacityRetry {
    fn from(retry: &CapacityRetry) -> Self {
        Self {
            attempt: retry.attempt,
            retry_at_ms: retry.retry_at_ms,
        }
    }
}

/// How the daemon's live view of a session's relay is doing.
///
/// This reports; it never decides an outcome. A caller that gets `timeout`
/// needs to tell "the turn is still working" from "the daemon cannot see the
/// worker at all", and those look identical without it.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum RelayState {
    /// The daemon is attached to the worker and following its events.
    Connected,
    /// Not attached, with no error recorded yet: attaching, or between tries.
    Disconnected,
    /// The worker could not be reached.
    Unreachable,
    /// The session's target is gone.
    TargetMissing,
    /// The event stream did not line up with what the daemon had projected.
    ProjectionIntegrity,
}

impl RelayState {
    pub fn of(connected: bool, error: Option<&mj_client::session::ViewError>) -> Self {
        use mj_client::session::ViewError;
        // A recorded error outranks the connection flag.
        match error {
            Some(ViewError::Unreachable(_)) => Self::Unreachable,
            Some(ViewError::TargetMissing(_)) => Self::TargetMissing,
            Some(ViewError::ProjectionIntegrity(_)) => Self::ProjectionIntegrity,
            None if connected => Self::Connected,
            None => Self::Disconnected,
        }
    }
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct RelayHealth {
    pub state: RelayState,
    /// The view's own description of the problem, when it recorded one.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub detail: Option<String>,
}

impl From<&mj_client::session::ManagedSessionView> for RelayHealth {
    fn from(view: &mj_client::session::ManagedSessionView) -> Self {
        let state = RelayState::of(view.connected, view.error.as_ref());
        let detail = match &view.error {
            Some(error) => Some(error.detail().to_owned()),
            None if view.connected => view
                .snapshot
                .as_ref()
                .and_then(|snapshot| snapshot.subagent_queue_error.clone()),
            None => None,
        };
        Self { state, detail }
    }
}

#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct WaitResponse {
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub diagnostic: Option<mj_core::diagnostic::TurnDiagnostic>,

    #[serde(
        default,
        skip_serializing_if = "Vec::is_empty",
        serialize_with = "serialize_v1_elicitations"
    )]
    pub pending_elicitations: Vec<mj_core::elicitation::ElicitationRequest>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub usage: Option<mj_core::usage::TokenUsage>,
    pub outcome: WaitOutcome,
    /// The harness's own stop reason, when the turn reached one.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub stop_reason: Option<String>,
    /// Why the wait ended this way, when there is something to say.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub message: Option<String>,
    /// The agent's last message of the turn, flattened to text. For a
    /// sub-agent child it is the report the child handed back, when it did.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub final_message: Option<String>,
    /// For a sub-agent child: `handback` when `final_message` is the report
    /// the child handed back, `last_message` when it is the turn's last
    /// message. Absent for every other session.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub report_source: Option<String>,
    /// The turn this answer is about: the latest turn that ended at or after
    /// the requested one, since a session keeps only its latest turn's outcome.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub turn_id: Option<u64>,
    /// The turn the request named, so a caller can see when `turn_id` is a
    /// later one.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub requested_turn_id: Option<u64>,
    /// What the session is doing as the wait answers, as the worker's activity
    /// state, when that is not idle. A wait on a turn answers when that turn
    /// ends, so this is where a turn the harness started itself, background
    /// work or an expected continuation shows. Absent when the session is
    /// idle. A top-level field because older v1 clients reject unknown fields
    /// inside the shared turn type.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub next: Option<mj_core::activity::ActivityState>,
    /// One-based position of this turn in the conversation.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub turn_number: Option<u64>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub elapsed_ms: Option<i64>,
    /// How many tool calls the turn made. Absent when the wait ended without a
    /// finished turn.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub tool_calls: Option<u64>,
    /// Legacy alias for a worker-owned server retry, retained for older clients.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub capacity_retry: Option<WaitCapacityRetry>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub server_retry: Option<WaitCapacityRetry>,
    #[serde(default)]
    pub retry_assessment_pending: bool,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub quota_recovery: Option<mj_core::continuation::QuotaRecovery>,
    /// The health of the daemon's live view of this session. Absent when no
    /// live actor holds the session, because there is then no view to report
    /// on and inventing one would be worse than saying nothing.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub relay: Option<RelayHealth>,
    pub session: ApiSession,
}

/// How many transcript items a page carries when the caller names no limit,
/// and the most it may ask for. A caller that asks for more gets the ceiling
/// rather than an error: paging is the point, and refusing a large limit would
/// only make the caller retry with a smaller one.
pub const DEFAULT_TRANSCRIPT_LIMIT: usize = 200;
pub const MAX_TRANSCRIPT_LIMIT: usize = 1_000;

#[derive(Debug, Clone, Default, PartialEq, Serialize)]
pub struct TranscriptQuery {
    pub role: Vec<mj_core::transcript::TranscriptRole>,
    /// Return only closed agent messages and keep the cursor before any open one.
    pub finished_only: bool,
    /// Resume from the highest sequence the caller has already seen.
    pub after_seq: Option<u64>,
    pub limit: Option<usize>,
}

impl<'de> serde::Deserialize<'de> for TranscriptQuery {
    fn deserialize<D>(deserializer: D) -> Result<Self, D::Error>
    where
        D: serde::Deserializer<'de>,
    {
        struct TranscriptQueryVisitor;

        impl<'de> serde::de::Visitor<'de> for TranscriptQueryVisitor {
            type Value = TranscriptQuery;

            fn expecting(&self, formatter: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
                formatter.write_str("transcript query parameters")
            }

            fn visit_map<M>(self, mut map: M) -> Result<Self::Value, M::Error>
            where
                M: serde::de::MapAccess<'de>,
            {
                let mut role = Vec::new();
                let mut finished_only = None;
                let mut after_seq = None;
                let mut limit = None;

                while let Some(key) = map.next_key::<String>()? {
                    match key.as_str() {
                        "role" => role.push(map.next_value()?),
                        "finished_only" => {
                            if finished_only.replace(map.next_value()?).is_some() {
                                return Err(serde::de::Error::duplicate_field("finished_only"));
                            }
                        }
                        "after_seq" => {
                            if after_seq.replace(map.next_value()?).is_some() {
                                return Err(serde::de::Error::duplicate_field("after_seq"));
                            }
                        }
                        "limit" => {
                            if limit.replace(map.next_value()?).is_some() {
                                return Err(serde::de::Error::duplicate_field("limit"));
                            }
                        }
                        _ => {
                            let _: serde::de::IgnoredAny = map.next_value()?;
                        }
                    }
                }

                Ok(TranscriptQuery {
                    role,
                    finished_only: finished_only.unwrap_or_default(),
                    after_seq,
                    limit,
                })
            }
        }

        deserializer.deserialize_map(TranscriptQueryVisitor)
    }
}

#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct TranscriptItemView {
    pub stable_id: String,
    #[serde(default)]
    pub tool_detail_trimmed: bool,
    pub position: u64,
    /// What to pass as the next `after_seq`. It is the position for everything
    /// but an agent message, which carries the ordinal of its latest content.
    pub seq: u64,
    pub role: String,
    /// The item flattened to text, which is what a reading caller wants.
    pub text: String,
    pub created_at_ms: i64,
    pub last_changed_at_ms: i64,
    /// The stored body, for a caller that needs the structure behind the text.
    pub body: mj_core::transcript::TranscriptBody,
}

#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct TranscriptResponse {
    #[serde(default)]
    pub next_after_seq: u64,
    pub session_id: String,
    /// The newest sequence in the whole transcript. A page whose last item
    /// reaches this is up to date.
    pub latest_seq: u64,
    pub execution: MaterializedExecutionState,
    pub items: Vec<TranscriptItemView>,
}

// ---------------------------------------------------------------------------
// Backend
// ---------------------------------------------------------------------------

/// Where a session stands turn by turn, read from the durable projection when
/// no live actor holds the session.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct TurnState {
    pub last_command_result: Option<mj_core::event_outcome::CommandResult>,
    pub execution: MaterializedExecutionState,
    pub active_turn: Option<MaterializedTurn>,
    pub last_turn_outcome: Option<MaterializedTurnOutcome>,
    pub queued_command_ids: Vec<String>,
}

pub use mj_store::database::TurnSummary;

pub use mj_store::database::StartFollowup;

/// A page of transcript items, read from the durable projection.
pub use mj_store::database::TranscriptPage;

/// A branch the daemon pushed on the caller's behalf.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct PushedBranch {
    pub branch: String,
    pub remote: String,
}

/// Which path on the session's target to read or list.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct FileQuery {
    /// Relative to the directory the session's agent runs in, or absolute.
    pub path: String,
    /// Answer a JSON listing of the path instead of its content.
    #[serde(default)]
    pub list: bool,
}

/// What form the caller wants the session's work in.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum ExportKind {
    /// A unified diff, as `GET /diff` returns.
    Patch,
    /// A branch pushed to the repository's push remote.
    Branch,
    /// The git bundle of the session's committed work.
    Bundle,
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct ExportRequest {
    pub kind: ExportKind,
    /// The branch to push. Required when `kind` is `branch`.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub branch: Option<String>,
}

/// Response header carrying [`ExportPatch::notice`].
pub const EXPORT_NOTICE_HEADER: &str = "x-mj-export-notice";

/// A unified patch of the session's tracked work, exactly as Git wrote it.
/// File content need not be UTF-8, so the patch is bytes.
#[derive(Debug, Clone, Default)]
pub struct ExportPatch {
    pub bytes: Vec<u8>,
    /// One line telling the caller what the patch is relative to, when that is
    /// not the session's launch base.
    pub notice: Option<String>,
}

/// A git bundle of the session's work.
#[derive(Debug, Clone)]
pub struct BundleExport {
    pub repository: String,
    pub bytes: Vec<u8>,
}

/// Why an export could not be produced. Served in M4.
#[derive(Debug)]
pub enum ExportError {
    /// The session is in a state where this export is not possible. The caller
    /// can act on it, so it answers 409.
    Refused(String),
    /// The export was attempted and failed.
    Failed(anyhow::Error),
}

impl From<ExportError> for ApiFailure {
    fn from(error: ExportError) -> Self {
        match error {
            ExportError::Refused(message) => Self::conflict(message),
            ExportError::Failed(error) => Self::from(error),
        }
    }
}

/// What `POST /sessions/{id}/review` was accepted as: the review of the turn
/// the session just finished has started.
#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
pub struct StartReviewResponse {
    pub session_id: String,
    pub started: bool,
}

/// The turn review a session has open, as `GET /sessions/{id}/review`
/// reports it: the same view a phone renders, or `None` when no review is
/// open (none was asked for, or the last one has closed).
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct ReviewStatusResponse {
    pub trigger: mj_core::config::ReviewTrigger,
    pub session_id: String,
    #[serde(default)]
    pub review: Option<crate::server::ViewerTurnReview>,
}

/// Selects the finished review `GET /sessions/{id}/reviews` returns. Without
/// `review`, the most recently finished review is returned.
#[derive(Debug, Default, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct FinishedReviewQuery {
    #[serde(default)]
    pub review: Option<String>,
}

/// A finished review's per-reviewer output, readable after the reviewer
/// sessions have been destroyed.
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct FinishedReviewResponse {
    pub session_id: String,
    #[serde(default)]
    pub review: Option<mj_store::database::FinishedReview>,
}

// ---------------------------------------------------------------------------
// SessionWiki
// ---------------------------------------------------------------------------

#[derive(Debug, Default, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct WikiSearchQuery {
    #[serde(default)]
    pub q: Option<String>,
    #[serde(default)]
    pub limit: Option<usize>,
}

#[derive(Debug, Default, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct WikiBriefQuery {
    #[serde(default)]
    pub max_chars: Option<usize>,
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct WikiBriefResponse {
    pub markdown: String,
}

/// The query for the matching passages of one indexed session.
#[derive(Debug, Default, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct WikiHitsQuery {
    pub q: String,
    #[serde(default)]
    pub context_messages: Option<usize>,
    #[serde(default)]
    pub per_message_chars: Option<usize>,
}

/// The fields of a start request a restore needs. The archived session decides
/// the rest: its title, and the project it ran in when the caller names none.
pub use mj_client::http::{WikiRestoreBody, WikiRestoreResponse};

// ---------------------------------------------------------------------------
// Launch options
// ---------------------------------------------------------------------------

/// What a caller may choose when it starts a session, and which pair to use
/// when it chooses nothing.
///
/// Served by `GET /api/v1/options` so a caller that has never read
/// `config.toml` can enumerate the profiles and targets this daemon knows,
/// learn whether each host answered its last check, and read the remembered
/// default. It is the public projection in `server/viewer_types.rs`, narrowed
/// to what a launch decision needs: no harness home, no SSH host or key, no
/// container environment, no AWS detail, and no controller-side path.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct LaunchOptions {
    /// The projection revision these lists came from. Two reads carrying the
    /// same revision describe the same configuration, so a caller can build a
    /// form without mixing halves of two different worlds.
    pub revision: u64,
    #[serde(default)]
    pub primary_configured: bool,
    pub profiles: Vec<LaunchProfile>,
    pub targets: Vec<LaunchTarget>,
    pub bundles: Vec<LaunchBundle>,
    /// One entry per host that has published a capacity reading. The label is
    /// how a person names the host; it is never a locator or an address.
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub hosts: Vec<LaunchHost>,
    /// The pair the user last saved as their default, which the first setup
    /// also becomes. Absent when nothing has ever been saved, and never an
    /// error: a caller that cannot read a preference still has the lists.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub default: Option<LaunchDefault>,
}

/// One account this daemon can run work under.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct LaunchProfile {
    pub id: String,
    /// The harness kind, such as `codex` or `claude`. Which account it is, and
    /// where its credentials live, stay on the controller.
    pub harness: String,
}

/// One runtime template a session can run on.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct LaunchTarget {
    pub id: String,
    /// The runtime kind, such as `local-bare` or `ssh-podman`.
    pub kind: String,
    /// Whether this target needs an existing project directory on its machine
    /// instead of provisioning repositories into a workspace.
    pub requires_project_directory: bool,
    pub availability: LaunchAvailability,
    /// The daemon's launch-availability reason.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub unavailable_reason: Option<String>,
    /// Whether the target's runtime (Docker, Podman) is not installed on the
    /// daemon's host. That is permanent for the host, unlike a host that did
    /// not answer its last check: a picker leaves such a target out, and a
    /// request that names it is refused with `unavailable_reason`.
    #[serde(default, skip_serializing_if = "std::ops::Not::not")]
    pub runtime_missing: bool,
    /// Whether the target is a default candidate Mjolnir supplies, not one
    /// the user wrote in `config.toml`. With `runtime_missing` it means the
    /// user has no such runtime and never asked for the target, so a client
    /// should not list it.
    #[serde(default, skip_serializing_if = "std::ops::Not::not")]
    pub default_candidate: bool,
    /// How a person names the host, when a reading covers this target.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub host: Option<String>,
}

/// The launch verdict for a configured profile or target.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "lowercase")]
pub enum LaunchAvailability {
    /// A check found the entry usable.
    Ready,
    /// Historical host-capacity status accepted when reading older replies.
    Stale,
    /// A check found the entry missing or its engine is absent.
    Unavailable,
    /// The current configuration has no completed check. Offer the entry.
    Unknown,
}

/// One repository set a managed target can provision.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct LaunchBundle {
    pub id: String,
    pub primary_repository: String,
    pub repositories: Vec<LaunchRepository>,
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct LaunchRepository {
    pub id: String,
    /// The Git URL or GitHub shorthand, when this repository has one. A repository sourced
    /// from a local directory publishes nothing here, because that source is a
    /// path on the controller.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub github: Option<String>,
    pub destination: String,
}

/// One host or fleet, as much as a caller needs to explain an unavailable
/// target. The probe's own error text is deliberately absent.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct LaunchHost {
    pub id: String,
    pub label: String,
    /// The targets this reading covers.
    pub targets: Vec<String>,
    pub stale: bool,
    pub refreshing: bool,
    pub has_error: bool,
}

/// Decide the profile and target of a new session from what the caller named,
/// the saved default, and what is configured. The daemon's start route and
/// `mj new` both call it, so a caller that is told what to name is told by
/// the rule that would have chosen for it.
///
/// A choice left unnamed takes the saved default, else the only candidate.
/// Every choice that remains open is reported together, each with its
/// candidates, so the caller can fix them in one step. `need_profile` is false
/// for a model-first request, where the profile is only a quota tie-break and
/// the saved profile, when there is one, is returned as it stands.
pub fn resolve_launch_choices<'a>(
    profile: Option<&str>,
    target: Option<&str>,
    need_profile: bool,
    profiles: impl IntoIterator<Item = &'a str>,
    targets: impl IntoIterator<Item = &'a str>,
    saved: Option<&LaunchDefault>,
) -> Result<(Option<String>, String), Vec<String>> {
    let mut open = Vec::new();
    let mut choose =
        |field: &str, named: Option<&str>, saved: Option<&str>, candidates: Vec<&str>| {
            if let Some(value) = named.or(saved) {
                return Some(value.to_owned());
            }
            if let [only] = candidates[..] {
                return Some(only.to_owned());
            }
            open.push(match candidates.is_empty() {
                true => format!("a {field} (none is configured)"),
                false => format!("a {field} (one of: {})", candidates.join(", ")),
            });
            None
        };
    let profile_id = if need_profile {
        choose(
            "profile_id",
            profile,
            saved.map(|saved| saved.profile_id.as_str()),
            profiles.into_iter().collect(),
        )
    } else {
        profile
            .map(str::to_owned)
            .or_else(|| saved.map(|saved| saved.profile_id.clone()))
    };
    let target_id = choose(
        "target_id",
        target,
        saved.map(|saved| saved.target_id.as_str()),
        targets.into_iter().collect(),
    );
    match target_id {
        Some(target_id) if open.is_empty() => Ok((profile_id, target_id)),
        _ => Err(open),
    }
}

/// The pair a caller may leave unnamed when it starts a session.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct LaunchDefault {
    pub profile_id: String,
    pub target_id: String,
}
