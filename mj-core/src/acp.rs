//! Normalized ACP data and controls shared by workers and control surfaces.
pub mod claude_result;
#[doc(hidden)]
pub mod dialect;
pub mod step_clock;
pub mod surface;
mod terminal_compat;
use crate::elicitation::*;
use agent_client_protocol::schema::ProtocolVersion;
use agent_client_protocol::v1::schema::*;
pub use claude_result::{ClaudeResultUsage, ClaudeTurnResult};
use dialect::grok;
use serde::{Deserialize, Serialize};
use std::collections::BTreeMap;
pub use step_clock::StepClock;
pub use surface::PlanControl;
pub use terminal_compat::*;
/// Identity prefix every normalized plan decision shares, whatever harness
/// dialect produced it.
pub const PLAN_REVIEW_ID_PREFIX: &str = "plan-review-";

/// Header [`normalized_plan_review`] puts in front of the harness's proposal
/// text. Reading the proposal back out is the inverse, so both live here.
pub const PLAN_REVIEW_MESSAGE_PREFIX: &str = "Review the agent's plan:\n\n";

pub const PLAN_REVIEW_ACTION: &str = "action";

pub const PLAN_REVIEW_FEEDBACK: &str = "feedback";

/// Marker Hel adds to the warning for a prompt the bridge failed with ACP's
/// `auth_required`. The wire message is a bare "Authentication required", too
/// generic for `credentials` to match on text alone, so the error code —
/// not the bridge's wording — decides whether the credential heuristic fires.
pub const PROMPT_AUTH_REQUIRED_MARKER: &str = "ACP auth_required";

/// Marker on a successful ACP response that carried no session updates. Some
/// bridges use this shape when their underlying turn failed, so completing it
/// silently would leave a user line with no answer or explanation.
pub const PROMPT_EMPTY_RESPONSE_MARKER: &str = "ACP prompt returned no session updates";

/// Identity of the one question Hel raises about a session's own stored
/// configuration.
///
/// It is constant because the projection dedupes pending elicitations by id:
/// a restart before the operator answers replaces the question instead of
/// stacking another copy of it.
pub const SESSION_CONFIG_RECOVERY_ID: &str = "session-config-recovery";

pub fn plan_review_carries_native_feedback(id: &str) -> bool {
    grok::is_plan_review_id(id)
}

/// Whether this elicitation id belongs to one of Hel's normalized plan
/// decisions.
#[must_use]
pub fn is_plan_review_id(id: &str) -> bool {
    id.starts_with(PLAN_REVIEW_ID_PREFIX)
}

/// The exact proposal text a normalized plan decision carries.
///
/// Returns `None` for any other elicitation, and for a plan decision whose
/// message was not built by [`normalized_plan_review`].
#[must_use]
pub fn plan_review_proposal(request: &ElicitationRequest) -> Option<&str> {
    if !is_plan_review_id(&request.id) {
        return None;
    }
    request.message.strip_prefix(PLAN_REVIEW_MESSAGE_PREFIX)
}

#[must_use]
pub fn plan_review_keep_planning() -> ElicitationResponse {
    ElicitationResponse::Accept {
        content: std::collections::BTreeMap::from([(
            PLAN_REVIEW_ACTION.to_owned(),
            ElicitationValue::String("keep_planning".to_owned()),
        )]),
    }
}

pub fn normalized_plan_review(id: String, value: &serde_json::Value) -> ElicitationRequest {
    let plan = if value.get("toolCall").is_some() {
        permission_plan_text(value)
    } else {
        // Grok's native plan RPC carries the proposal directly in its params.
        ["plan", "plan_content", "planContent"]
            .into_iter()
            .find_map(|key| value.get(key)?.as_str())
    }
    .unwrap_or("The agent did not provide plan text in its review request.");
    ElicitationRequest {
        id,
        title: Some("Plan review".into()),
        message: format!("{PLAN_REVIEW_MESSAGE_PREFIX}{plan}"),
        description: Some("Choose what Mjolnir should tell the planning harness.".into()),
        fields: vec![
            ElicitationField {
                id: PLAN_REVIEW_ACTION.into(),
                title: "Decision".into(),
                description: Some(
                    "Implement approves the plan; revise sends the feedback below.".into(),
                ),
                required: true,
                secret: false,
                custom_answer_for: None,
                custom_answer_option: None,
                kind: ElicitationFieldKind::SingleSelect {
                    options: vec![
                        ElicitationOption {
                            value: "implement".into(),
                            title: "Implement".into(),
                            description: Some("Approve and continue with implementation".into()),
                            preview: None,
                        },
                        ElicitationOption {
                            value: "revise".into(),
                            title: "Revise".into(),
                            description: Some("Keep planning and incorporate feedback".into()),
                            preview: None,
                        },
                        ElicitationOption {
                            value: "keep_planning".into(),
                            title: "Keep planning".into(),
                            description: Some("Decline this plan without leaving plan mode".into()),
                            preview: None,
                        },
                        ElicitationOption {
                            value: "exit".into(),
                            title: "Exit plan mode".into(),
                            description: Some(
                                "Abandon this review and return to normal mode".into(),
                            ),
                            preview: None,
                        },
                    ],
                    default: Some("keep_planning".into()),
                },
            },
            ElicitationField {
                id: PLAN_REVIEW_FEEDBACK.into(),
                title: "Revision feedback".into(),
                description: Some("Describe what the agent should change.".into()),
                required: false,
                secret: false,
                custom_answer_for: Some(PLAN_REVIEW_ACTION.into()),
                custom_answer_option: Some("revise".into()),
                kind: ElicitationFieldKind::Text {
                    default: None,
                    min_length: None,
                    max_length: Some(16 * 1024),
                    pattern: None,
                    format: None,
                },
            },
        ],
        tool_permission: None,
    }
}

pub fn permission_plan_text(request: &serde_json::Value) -> Option<&str> {
    request.pointer("/toolCall/rawInput/plan")?.as_str()
}

pub fn session_config_choices(
    options: &[SessionConfigOption],
    key: &str,
) -> Vec<SessionConfigChoice> {
    let Some(option) = find_session_config_option(options, key) else {
        return Vec::new();
    };
    let SessionConfigKind::Select(select) = &option.kind else {
        return Vec::new();
    };
    let choices = match &select.options {
        SessionConfigSelectOptions::Ungrouped(options) => options.iter().collect::<Vec<_>>(),
        SessionConfigSelectOptions::Grouped(groups) => {
            groups.iter().flat_map(|group| &group.options).collect()
        }
        _ => Vec::new(),
    };
    choices
        .into_iter()
        .map(|choice| SessionConfigChoice {
            value: choice.value.to_string(),
            name: choice.name.clone(),
            description: choice.description.clone(),
        })
        .collect()
}

/// What to report when the harness advertises no setting for `key` at all.
/// The worker, the terminal and the web viewer say the same words, so the
/// refusal a surface shows the moment it knows and the one the transcript
/// records agree. Names the harness when it is known: "DSH does not offer a
/// reasoning effort setting".
pub fn missing_config_selector_refusal(harness: Option<HarnessKind>, key: &str) -> String {
    let setting = match key {
        "effort" => "reasoning effort",
        other => other,
    };
    let article = if setting.starts_with(['a', 'e', 'i', 'o', 'u']) {
        "an"
    } else {
        "a"
    };
    let subject = harness.map_or("This agent", HarnessKind::display_name);
    format!("{subject} does not offer {article} {setting} setting")
}

/// Heads the context a failed bridge's stderr tail is attached as. The tail is
/// raw harness output, for diagnostics only: nothing a client receives
/// carries it.
pub const BRIDGE_STDERR_CONTEXT: &str = "ACP bridge stderr:";

/// Option ids harnesses use for the effort selector when they publish no
/// thought-level category. The canonical key is `effort`.
pub const EFFORT_OPTION_IDS: [&str; 2] = ["effort", "reasoning_effort"];

pub fn find_session_config_option<'a>(
    options: &'a [SessionConfigOption],
    key: &str,
) -> Option<&'a SessionConfigOption> {
    if let Some(option) = options.iter().find(|option| option.id.to_string() == key) {
        return Some(option);
    }
    match key {
        "model" => options.iter().find(|option| {
            option.category == Some(SessionConfigOptionCategory::Model)
                && !EFFORT_OPTION_IDS.contains(&option.id.to_string().as_str())
        }),
        "effort" => options
            .iter()
            .find(|option| option.category == Some(SessionConfigOptionCategory::ThoughtLevel))
            .or_else(|| {
                options
                    .iter()
                    .find(|option| EFFORT_OPTION_IDS.contains(&option.id.to_string().as_str()))
            }),
        "mode" => options
            .iter()
            .find(|option| option.category == Some(SessionConfigOptionCategory::Mode)),
        _ => None,
    }
}

/// The config option that offers `desired`: `selector` when the bridge lists
/// it there, otherwise the bridge's Mode selector.
pub fn execution_mode_option<'a>(
    config_options: &'a [SessionConfigOption],
    selector: Option<&str>,
    desired: &str,
) -> Option<&'a SessionConfigOption> {
    let offers = |option: &&SessionConfigOption| select_contains(&option.kind, desired);
    selector
        .and_then(|id| {
            config_options
                .iter()
                .filter(|option| option.id.to_string() == id)
                .find(offers)
        })
        .or_else(|| {
            config_options
                .iter()
                .filter(|option| option.category == Some(SessionConfigOptionCategory::Mode))
                .find(offers)
        })
}

pub fn select_contains(kind: &SessionConfigKind, desired: &str) -> bool {
    let SessionConfigKind::Select(select) = kind else {
        return false;
    };
    match &select.options {
        agent_client_protocol::v1::schema::SessionConfigSelectOptions::Ungrouped(options) => {
            options
                .iter()
                .any(|option| option.value.to_string() == desired)
        }
        agent_client_protocol::v1::schema::SessionConfigSelectOptions::Grouped(groups) => groups
            .iter()
            .flat_map(|group| &group.options)
            .any(|option| option.value.to_string() == desired),
        _ => false,
    }
}

/// Current session state, independent of replayed conversation history.
/// Unknown future variants are history until explicitly classified otherwise.
/// Usage is also history: replaying it could double-count an old turn.
pub fn session_update_is_session_state(update: &SessionUpdate) -> bool {
    matches!(
        update,
        SessionUpdate::AvailableCommandsUpdate(_)
            | SessionUpdate::ConfigOptionUpdate(_)
            | SessionUpdate::CurrentModeUpdate(_)
            | SessionUpdate::SessionInfoUpdate(_)
    )
}

/// The stop reason recorded for a turn the harness ended without answering.
///
/// A reason of its own, like `harness_inactive` for a stalled turn, so
/// `mj wait`, the session summary, the chat and the recorded events all name
/// what happened and automation can tell this apart from any other error. Any
/// stop reason that is not a known completion already classifies as an error
/// (`crate::state::classify_prompt_completion`), so nothing has to learn this
/// string to keep working.
pub const PROMPT_UNANSWERED_STOP_REASON: &str = "prompt_unanswered";

/// The classifier inferred a user handoff while the harness still held its prompt open.
pub const AWAITING_INPUT_STOP_REASON: &str = "awaiting_input";

/// The classifier inferred that a silent turn finished while the harness held it open.
pub const INFERRED_FINISHED_STOP_REASON: &str = "inferred_finished";

/// The progress text an ACP bridge streams while it compacts a session's
/// context, verbatim from the bridges Mjolnir pins.
///
/// `@agentclientprotocol/claude-agent-acp` emits these as ordinary assistant
/// text (`dist/acp-agent.js`, the `status` handler keyed on `compacting` and
/// `compact_result`), so they are indistinguishable from an answer unless they
/// are named. Compaction is not in the ACP schema this build compiles against,
/// which is why there is nothing better to match on. See issue #970.
const COMPACTION_BANNERS: &[&str] = &[
    "compacting...",
    "compacting completed.",
    "compacting failed",
];

/// Whether this update is a bridge's own compaction progress text rather than
/// anything the agent produced by working.
///
/// A turn carrying only these compacted the context; it did not act on the
/// prompt. Recognizing them is what lets Mjolnir see a prompt that was
/// swallowed during compaction, which is the loss reported in #970.
pub fn session_update_is_compaction_banner(update: &SessionUpdate) -> bool {
    let chunk = match update {
        SessionUpdate::AgentMessageChunk(chunk) | SessionUpdate::AgentThoughtChunk(chunk) => chunk,
        _ => return false,
    };
    let ContentBlock::Text(text) = &chunk.content else {
        return false;
    };
    let text = text.text.trim().to_lowercase();
    COMPACTION_BANNERS
        .iter()
        .any(|banner| text.starts_with(banner))
}

/// Whether this tool call is the adapter's record of a context compaction.
/// Claude's AIR bridge marks it with `_meta.jetbrains.air.contextCompaction`;
/// the Codex bridge and Muse put `contextCompaction` directly in `_meta`.
pub fn tool_call_is_context_compaction(call: &ToolCall) -> bool {
    call.meta.as_ref().is_some_and(|meta| {
        meta.contains_key("contextCompaction")
            || meta
                .get("jetbrains")
                .and_then(|jetbrains| jetbrains.get("air"))
                .and_then(|air| air.get("contextCompaction"))
                .is_some()
    })
}

/// Whether this prompt is Mjolnir forwarding a request to compact the context.
///
/// A turn that answers this prompt with nothing but compaction banners did
/// exactly what was asked, so it must not be reported as unanswered. Only
/// Mjolnir's own outgoing text is inspected, never the harness's.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum ContextCommand {
    Clear,
    Compact,
}

/// Interpret only the user's first block, before attaching background context.
pub fn context_command(prompt: &[ContentBlock]) -> Option<(ContextCommand, &str)> {
    let ContentBlock::Text(first) = prompt.first()? else {
        return None;
    };
    context_command_text(&first.text)
}

pub fn context_command_text(text: &str) -> Option<(ContextCommand, &str)> {
    let text = text.trim().strip_prefix('/')?;
    let (name, args) = text.split_once(char::is_whitespace).unwrap_or((text, ""));
    let command = if name.eq_ignore_ascii_case("clear") {
        ContextCommand::Clear
    } else if name.eq_ignore_ascii_case("compact") {
        ContextCommand::Compact
    } else {
        return None;
    };
    Some((command, args.trim()))
}

pub fn prompt_requests_compaction(prompt: &[ContentBlock]) -> bool {
    matches!(context_command(prompt), Some((ContextCommand::Compact, _)))
}

/// Whether the prompt is a harness slash command such as `/review` rather
/// than a message. The command name is one word of letters, digits, `_`, `-`
/// or `:`, so a prompt that opens with a path like `/home/me/file` is a
/// message.
pub fn prompt_is_slash_command(prompt: &[ContentBlock]) -> bool {
    let Some(ContentBlock::Text(first)) = prompt.first() else {
        return false;
    };
    let Some(rest) = first.text.trim_start().strip_prefix('/') else {
        return false;
    };
    let name = rest.split(char::is_whitespace).next().unwrap_or_default();
    !name.is_empty()
        && name
            .chars()
            .all(|c| c.is_ascii_alphanumeric() || matches!(c, '_' | '-' | ':'))
}

/// Return prompt text that can be represented faithfully as one plain text
/// context block at a harness tool boundary.
pub fn steering_text_context(prompt: &[ContentBlock]) -> Option<&str> {
    let [ContentBlock::Text(text)] = prompt else {
        return None;
    };
    if prompt_is_slash_command(prompt) || context_command(prompt).is_some() {
        return None;
    }
    Some(&text.text)
}

/// Whether this update is the agent doing the work a prompt asked for.
///
/// This is how Mjolnir tells "the harness answered" from "the harness ended
/// the turn without acting on the prompt" (#970). Answering is deliberately
/// defined widely: a turn that only ran tools, edited files or executed
/// commands and never wrote a word has answered. Only traffic that arrives
/// without the agent having done anything is excluded — command catalogues,
/// mode and configuration announcements, session metadata, and usage
/// accounting, all of which a harness emits on its own schedule.
///
/// An unrecognized future variant counts as output. `SessionUpdate` is
/// `#[non_exhaustive]`, and reporting an answered turn as unanswered because
/// this build is older than the harness would be worse than missing a swallow.
pub fn session_update_is_agent_output(update: &SessionUpdate) -> bool {
    !session_update_is_session_state(update)
        && !matches!(update, SessionUpdate::UsageUpdate(_))
        && !session_update_is_compaction_banner(update)
}

/// The stable part of Codex's refusal to resume a thread it never wrote to
/// disk. Codex defers a thread's rollout file until the first user message, so
/// a thread that was created and never prompted does not exist to resume.
/// codex-acp wraps the message, and it reaches Mjolnir looking like
/// `Internal error: {"details": "no rollout found for thread id 0199…"}`, so
/// the substring is what can be matched.
pub const CODEX_MISSING_THREAD_MESSAGE: &str = "no rollout found for thread id";

/// Newer codex-acp builds report the same never-written thread as
/// `thread not found: <thread id>`. It names the thread, so it only counts
/// for the thread being resumed.
pub const CODEX_THREAD_NOT_FOUND_MESSAGE: &str = "thread not found: ";

/// Whether a failed `session/resume` or `session/load` says the harness has no
/// such native session. Only harnesses that defer writing a session to disk
/// until its first user message can report a session Mjolnir believes it
/// created; every other harness answers `false`, so its reload failure keeps
/// failing loudly. If a harness changes its answer, this stops matching and
/// the resume fails loudly again; it can never degrade into silently replacing
/// a native session that still exists.
pub fn error_reports_missing_native_session(
    harness: HarnessKind,
    native_session_id: &str,
    error: &anyhow::Error,
) -> bool {
    match harness {
        HarnessKind::Codex => {
            let error = format!("{error:#}");
            error.contains(CODEX_MISSING_THREAD_MESSAGE)
                || error.contains(&format!(
                    "{CODEX_THREAD_NOT_FOUND_MESSAGE}{native_session_id}"
                ))
        }
        // Claude Code writes a session's transcript at the first prompt, so a
        // session that was opened and never prompted does not exist to resume.
        // `@agentclientprotocol/claude-agent-acp` answers the ACP "resource not
        // found" error naming the session in its data: `sessionId` from 0.99,
        // `uri` before. Requiring the session being resumed means an unrelated
        // missing resource can never be read as a missing session.
        HarnessKind::Claude => error
            .chain()
            .filter_map(|cause| cause.downcast_ref::<agent_client_protocol::Error>())
            .any(|error| {
                error.code == agent_client_protocol::ErrorCode::RESOURCE_NOT_FOUND
                    && error.data.as_ref().is_some_and(|data| {
                        ["sessionId", "uri"].iter().any(|key| {
                            data.get(key).and_then(serde_json::Value::as_str)
                                == Some(native_session_id)
                        })
                    })
            }),
        // dsh-acp writes a session's record at `session/new`, before its
        // first prompt, so a missing one is a real failure.
        HarnessKind::Kimi
        | HarnessKind::Grok
        | HarnessKind::Muse
        | HarnessKind::MuseNative
        | HarnessKind::OpenCode
        | HarnessKind::Dsh
        | HarnessKind::Antigravity
        | HarnessKind::Mcode => false,
    }
}

/// Only model and reasoning effort survive a bridge replacement. Restoring
/// plan/permission modes here could override the current execution policy.
#[derive(Debug, Clone, Default, PartialEq, Eq)]
pub struct AcceptedSessionConfig {
    pub model: Option<String>,
    pub effort: Option<String>,
}

/// Effective model and effort in a live operational snapshot.
#[derive(Debug, Clone, Default, PartialEq, Eq)]
pub struct EffectiveSessionConfig {
    pub model: Option<String>,
    pub effort: Option<String>,
}

/// Historical raw SDK task record, retained for old RuntimeEvent payloads.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct ClaudeBackgroundTask {
    pub task_id: String,
    pub description: String,
}

/// A change in the adapter-owned AIR background task inventory.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub enum AirTaskUpdate {
    TurnSpawned {
        task_id: String,
        #[serde(default)]
        replayed: bool,
    },
    Spawned {
        task_id: String,
        description: String,
        can_stop: bool,
    },
    Changed {
        task_id: String,
        description: Option<String>,
        can_stop: Option<bool>,
    },
    Finished {
        task_id: String,
        settled: bool,
        #[serde(default)]
        failed: bool,
    },
}

/// One-shot acknowledgement fired by the worker event dispatcher after
/// `RuntimeEvent::NativeGoalResumeSent` has been recorded on the relay in FIFO
/// order behind all preceding observations.
#[derive(Clone, Default)]
pub struct NativeGoalResumeAck(
    std::sync::Arc<std::sync::Mutex<Option<tokio::sync::oneshot::Sender<()>>>>,
);

impl NativeGoalResumeAck {
    pub fn new_pair() -> (Self, tokio::sync::oneshot::Receiver<()>) {
        let (tx, rx) = tokio::sync::oneshot::channel();
        (
            Self(std::sync::Arc::new(std::sync::Mutex::new(Some(tx)))),
            rx,
        )
    }

    pub fn acknowledge(&self) {
        if let Some(tx) = self
            .0
            .lock()
            .expect("native goal resume ack lock poisoned")
            .take()
        {
            let _ = tx.send(());
        }
    }
}

impl std::fmt::Debug for NativeGoalResumeAck {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.write_str("NativeGoalResumeAck(..)")
    }
}

pub type RuntimeEvent = RuntimeEventWithReload<()>;

#[derive(Debug, Clone, Serialize, Deserialize)]
#[serde(tag = "type", rename_all = "snake_case")]
pub enum RuntimeEventWithReload<Reload> {
    /// Worker-local lifetime message, never a persisted adapter event.
    #[serde(skip)]
    BridgeRetired {
        terminal_connection_id: String,
    },
    /// Ordered on the worker FIFO before `_session/goal` is sent, and
    /// acknowledged only after the relay has recorded the reservation.
    #[serde(skip)]
    NativeGoalResumeSent {
        resume_id: u64,
        goal: Option<crate::goal::GoalSnapshot>,
        applied: NativeGoalResumeAck,
    },
    NativeGoalResumeRejected {
        resume_id: u64,
    },
    NativeAgent {
        event: crate::native_agent::NativeAgentEvent,
    },
    Connected {
        agent_name: Option<String>,
        agent_version: Option<String>,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        protocol_version: Option<ProtocolVersion>,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        capabilities: Option<Box<AgentCapabilities>>,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        agent_info: Option<Implementation>,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        steering_supported: Option<bool>,
    },
    ContextClearing {
        request_id: String,
    },
    ContextCleared {
        request_id: String,
        native_session_id: String,
        memory: Option<String>,
    },
    SessionStarted {
        native_session_id: String,
        resumed: bool,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        execution_mode: Option<String>,
        /// This session opened fresh because the recorded native session
        /// could not be reloaded and the harness keeps no native state a
        /// checkpoint could restore. Older workers omit it.
        #[serde(default)]
        native_continuity_lost: bool,
        /// The recorded native session this one replaced because the harness
        /// had no record of it and this session never used it.
        #[serde(default, skip_serializing_if = "Option::is_none")]
        replaced_unused_native_session_id: Option<String>,
    },
    SessionConfigured {
        config_options: Vec<SessionConfigOption>,
    },
    /// The native thread now holds something only it can replay: the agent
    /// sent conversation content, or a prompt was transmitted to it. The
    /// worker persists this so a later restart never treats the thread as an
    /// empty one it may replace. Emitted once per bridge life, on the change.
    NativeSessionUsed,
    SessionModesConfigured {
        modes: Option<SessionModeState>,
    },
    SessionUpdate {
        update: serde_json::Value,
    },
    /// Historical runtime payload; retained only for transcript decoding.
    ClaudeBackgroundTasksChanged {
        tasks: Vec<ClaudeBackgroundTask>,
    },
    /// Historical runtime payload; retained only for transcript decoding.
    ClaudeAsyncTaskControlChanged {
        task_id: String,
        can_stop: bool,
        /// claude-agent-acp 0.97.0 publishes autonomous model cycles through the async
        /// task API; these are not background work or a pending task turn.
        #[serde(default)]
        autonomous_turn: bool,
        /// The edge arrived before live history was enabled.
        #[serde(default)]
        replayed: bool,
        /// An ordinary task completed or failed, so Claude Code will follow
        /// it with a task-notification turn. A stopped task gets no turn.
        settled: bool,
    },
    AirTaskChanged {
        session_id: String,
        update: AirTaskUpdate,
    },
    /// Claude Code reported the end of one model cycle. It travels on the
    /// same ordered stream as `SessionUpdate`, so everything the adapter sent
    /// before the result is recorded before it.
    ClaudeTurnResult(ClaudeTurnResult),
    ElicitationRequested {
        request: ElicitationRequest,
    },
    GuardianReviewed {
        review: crate::guardian::PriorGuardianReview,
    },
    ElicitationResolved {
        elicitation_id: String,
        action: String,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        reply: Option<String>,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        answers: Option<Vec<crate::guardian::TrustedUserAnswerField>>,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        permission_decision: Option<crate::guardian::ManualPermissionDecision>,
    },
    PromptFinished {
        #[serde(default, skip_serializing_if = "Option::is_none")]
        diagnostic: Option<crate::diagnostic::TurnDiagnostic>,

        #[serde(default, skip_serializing_if = "String::is_empty")]
        request_id: String,
        stop_reason: String,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        usage: Option<crate::usage::TokenUsage>,
    },
    Notice {
        message: String,
    },
    SessionFault {
        message: String,
    },
    Warning {
        message: String,
    },
    /// A terminal's ordered fallback card, queued before process spawn. The worker records an interim
    /// tool call so agents that omit the ACP association do not strand its
    /// eventual result as a standalone transcript item.
    TerminalStarted {
        terminal_id: String,
        command: String,
        started_at_ms: i64,
    },
    /// Spawn failed after its ordered start marker; release the inventory only
    /// when the owner applies this event, after writing the failed card.
    TerminalStartFailed {
        terminal_id: String,
    },
    /// A client-run terminal was reaped. Exactly one of these is emitted per
    /// terminal, by the supervisor that waits on the child, so kill and
    /// release flow through the same report.
    TerminalClosed {
        terminal_id: String,
        output: String,
        #[serde(default)]
        truncated: bool,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        exit_code: Option<u32>,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        signal: Option<String>,
    },
    UserShellOutput {
        request_id: String,
        command: String,
        stdout: String,
        stderr: String,
        stdout_truncated: bool,
        stderr_truncated: bool,
    },
    UserShellFinished {
        request_id: String,
        result: crate::relay::UserShellResult,
    },
    ConfigApplied {
        #[serde(default, skip_serializing_if = "String::is_empty")]
        request_id: String,
        key: String,
        value: String,
        /// The complete configuration returned by ACP for this change. Keep
        /// it in the same runtime event as command completion so the relay
        /// cannot publish a checkpoint between the two durable observations.
        #[serde(default)]
        config_options: Vec<SessionConfigOption>,
    },
    GoalControlApplied {
        request_id: String,
    },
    SessionModeApplied {
        #[serde(default, skip_serializing_if = "String::is_empty")]
        request_id: String,
        mode_id: String,
        #[serde(default)]
        config_options: Vec<SessionConfigOption>,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        modes: Option<SessionModeState>,
    },
    CommandRejected {
        #[serde(default)]
        reason: crate::event_outcome::OutcomeReason,
        request_id: String,
        message: String,
    },
    CommandInterrupted {
        #[serde(default)]
        reason: crate::event_outcome::OutcomeReason,
        request_id: String,
        message: String,
    },
    CancelApplied {
        request_id: String,
    },
    SteeringUnconfirmed {
        request_id: String,
        message: String,
    },
    SteerApplied {
        request_id: String,
        queued_command_id: String,
    },
    /// The bridge had no running turn for the steer and returned its prompt.
    SteerReturned {
        request_id: String,
        queued_command_id: String,
    },
    CloseApplied {
        request_id: String,
    },
    /// The ACP child died or the protocol broke after a session was open.
    /// The coordinator interrupts in-flight commands; the runtime reloads the
    /// native session on a new bridge instead of stopping the worker.
    HarnessRestarting {
        message: String,
        /// Worker-local transition, acknowledged before the replacement spawns.
        #[serde(skip)]
        reload: Option<Reload>,
    },
    Stopped,
}

/// One selectable value of a session configuration option, flattened out of
/// the harness's ACP select shape.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct SessionConfigChoice {
    pub value: String,
    pub name: String,
    pub description: Option<String>,
}

/// Every value the harness currently advertises for `key`, in advertised
/// order and with option groups flattened.
///
/// Empty when the harness advertises no such option or exposes it as
/// something other than a select, which callers read as "not configurable".
#[must_use]
/// What one live session's ACP surface offers, for callers outside the chat.
///
/// The phone server and the terminal must agree on which harness drives plan
/// mode through a session mode and which drives it through a configuration
/// key, on whether fast mode is available, and on which values a setting
/// accepts. Those are facts about the harness rather than about the client, so
/// they are answered here once instead of being decided again in each surface.
pub struct AcpSessionFacts(crate::acp::surface::AcpSessionSurface);

impl AcceptedSessionConfig {
    pub fn from_configuration(
        values: &BTreeMap<String, String>,
        options: &[SessionConfigOption],
    ) -> Self {
        let accepted = |key: &str| {
            let option = find_session_config_option(options, key);
            let recorded = values
                .get(key)
                .or_else(|| option.and_then(|option| values.get(&option.id.to_string())))?;
            Some(recorded.clone())
        };
        Self {
            model: accepted("model"),
            effort: accepted("effort"),
        }
    }

    /// The accepted pair as an archived session stored it, keyed by the
    /// canonical names. The archive keeps each value under the harness's own
    /// option id (Codex publishes effort as `reasoning_effort`) and no option
    /// catalogue, so the known effort ids are read here.
    pub fn from_archived_values(
        values: &BTreeMap<String, serde_json::Value>,
    ) -> BTreeMap<String, String> {
        let read = |ids: &[&str]| {
            ids.iter().find_map(|id| {
                let value = values.get(*id)?.as_str()?;
                (!value.trim().is_empty()).then(|| value.to_owned())
            })
        };
        [
            ("model", read(&["model"])),
            ("effort", read(&EFFORT_OPTION_IDS)),
        ]
        .into_iter()
        .filter_map(|(key, value)| Some((key.to_owned(), value?)))
        .collect()
    }

    pub fn remember(&mut self, key: &str, value: &str, options: &[SessionConfigOption]) -> bool {
        let is_selector = |canonical: &str| {
            key == canonical
                || find_session_config_option(options, canonical)
                    .is_some_and(|option| option.id.to_string() == key)
        };
        let current = |canonical| {
            let option = find_session_config_option(options, canonical)?;
            let SessionConfigKind::Select(select) = &option.kind else {
                return None;
            };
            Some(select.current_value.to_string())
        };
        if is_selector("model") {
            self.model = Some(value.to_owned());
            // A model change can reset effort or remove that selector.
            self.effort = current("effort");
        } else if is_selector("effort") {
            self.effort = Some(value.to_owned());
            // An effort response may describe the running model by its
            // transcript ID rather than the selectable alias we accepted.
            // Only a model selection owns replacing that accepted value.
            if self.model.is_none() {
                self.model = current("model");
            }
        } else {
            return false;
        }
        true
    }

    /// Fold a completed selector command into the durable configuration using
    /// the same accepted pair as the live bridge. Startup advertisements alone
    /// must never replace it with the provider's defaults.
    pub fn record_completed(
        values: &mut BTreeMap<String, String>,
        key: &str,
        value: &str,
        options: &[SessionConfigOption],
    ) {
        let mut accepted = Self::from_configuration(values, options);
        if !accepted.remember(key, value, options) {
            return;
        }
        for canonical in ["model", "effort"] {
            values.remove(canonical);
            if let Some(option) = find_session_config_option(options, canonical) {
                values.remove(&option.id.to_string());
            }
        }
        if let Some(model) = accepted.model {
            values.insert("model".into(), model);
        }
        if let Some(effort) = accepted.effort {
            values.insert("effort".into(), effort);
        }
    }
}

impl EffectiveSessionConfig {
    pub fn from_operational(
        values: &BTreeMap<String, String>,
        options: &[SessionConfigOption],
    ) -> Self {
        let accepted = AcceptedSessionConfig::from_configuration(values, options);
        let nonempty = |value: String| (!value.trim().is_empty()).then_some(value);
        let current = |option: &SessionConfigOption| match &option.kind {
            SessionConfigKind::Select(select) => nonempty(select.current_value.to_string()),
            _ => None,
        };
        let option = find_session_config_option(options, "model");
        let accepted_model = accepted.model.and_then(nonempty);
        let model = match option.and_then(|option| current(option).map(|value| (option, value))) {
            Some((option, value)) if select_contains(&option.kind, &value) => Some(value),
            Some((_, value)) => accepted_model.or(Some(value)),
            None => accepted_model,
        };
        let effort = find_session_config_option(options, "effort")
            .and_then(current)
            .or_else(|| accepted.effort.and_then(nonempty));
        Self { model, effort }
    }
}

impl AcpSessionFacts {
    /// Read the facts out of one relay operational snapshot.
    pub fn from_operational(
        harness_kind: HarnessKind,
        configuration: &std::collections::BTreeMap<String, String>,
        config_options: &[SessionConfigOption],
        modes: Option<&agent_client_protocol::v1::schema::SessionModeState>,
    ) -> Self {
        let values = configuration
            .iter()
            .map(|(key, value)| (key.clone(), serde_json::Value::String(value.clone())))
            .collect();
        let mut surface = crate::acp::surface::AcpSessionSurface::from_configuration(&values);
        surface.set_harness_kind(harness_kind);
        surface.set_config_options(config_options);
        let effective = EffectiveSessionConfig::from_operational(configuration, config_options);
        surface.set_effective_selectors(effective.model, effective.effort);
        surface.set_session_modes(modes.cloned());
        Self(surface)
    }

    pub fn supports_plan_mode(&self) -> bool {
        self.0.supports_plan_mode()
    }

    pub fn plan_mode_active(&self) -> bool {
        self.0.plan_mode_active()
    }

    pub fn supports_fast_mode(&self) -> bool {
        self.0.supports_fast_mode()
    }

    pub fn fast_mode_active(&self) -> bool {
        self.0.fast_mode_active()
    }

    pub fn current_model(&self) -> Option<&str> {
        self.0.current_model()
    }

    pub fn current_effort(&self) -> Option<&str> {
        self.0.current_effort()
    }

    /// The ACP call that turns plan mode on or off, or a sentence saying why
    /// this harness cannot.
    pub fn plan_control(&self, active: bool) -> Result<PlanControl, &'static str> {
        self.0.plan_control(active).map_err(|error| match error {
            crate::acp::surface::PlanControlError::CodexIncompatible => {
                "This Codex ACP version does not expose collaboration_mode with plan/default values."
            }
            crate::acp::surface::PlanControlError::GrokIncompatible => {
                "This Grok Build version does not expose compatible plan/default modes."
            }
            crate::acp::surface::PlanControlError::Incompatible => {
                "This ACP harness does not expose compatible plan/default modes."
            }
        })
    }
}
use crate::config::HarnessKind;
pub fn plan_review_answer(response: ElicitationResponse) -> (String, Option<String>) {
    let ElicitationResponse::Accept { content } = response else {
        return ("keep_planning".into(), None);
    };
    let action = match content.get(PLAN_REVIEW_ACTION) {
        Some(ElicitationValue::String(action)) => action.clone(),
        _ => "keep_planning".into(),
    };
    let feedback = match content.get(PLAN_REVIEW_FEEDBACK) {
        Some(ElicitationValue::String(feedback)) if !feedback.trim().is_empty() => {
            Some(feedback.clone())
        }
        _ => None,
    };
    (action, feedback)
}

#[cfg(test)]
mod effective_config_tests {
    use super::*;

    fn option(id: &str, current: &str, choices: &[&str]) -> SessionConfigOption {
        serde_json::from_value(serde_json::json!({
            "id": id, "name": id, "type": "select", "currentValue": current,
            "options": choices.iter().map(|value| serde_json::json!({"value": value, "name": value})).collect::<Vec<_>>()
        })).unwrap()
    }

    // Hard-won: live facts dropped defaults and exposed transcript IDs instead of picker aliases.
    #[test]
    fn effective_selectors_reconcile_live_catalogue_and_accepted_overrides() {
        let mode = BTreeMap::from([("mode".into(), "agent".into())]);
        let accepted = BTreeMap::from([
            ("model".into(), "opus".into()),
            ("reasoning_effort".into(), "high".into()),
        ]);
        let mut effort = option("reasoning_effort", "medium", &["medium", "high"]);
        effort.category = Some(SessionConfigOptionCategory::ThoughtLevel);
        let cases = [
            (
                mode,
                vec![option("model", "default", &["default"]), effort.clone()],
                Some("default"),
                Some("medium"),
            ),
            (
                accepted.clone(),
                vec![
                    option("model", "claude-opus-4-6", &["opus"]),
                    effort.clone(),
                ],
                Some("opus"),
                Some("medium"),
            ),
            (
                accepted.clone(),
                vec![option("model", "replacement", &["replacement"]), effort],
                Some("replacement"),
                Some("medium"),
            ),
            (
                accepted.clone(),
                vec![
                    option("model", " ", &["opus"]),
                    option("reasoning_effort", " ", &["high"]),
                ],
                Some("opus"),
                Some("high"),
            ),
            (
                BTreeMap::from([
                    ("model".into(), "opus".into()),
                    ("effort".into(), "high".into()),
                ]),
                vec![],
                Some("opus"),
                Some("high"),
            ),
            (
                BTreeMap::from([("model".into(), " ".into()), ("effort".into(), " ".into())]),
                vec![],
                None,
                None,
            ),
        ];
        for (values, options, model, effort) in cases {
            let effective = EffectiveSessionConfig::from_operational(&values, &options);
            assert_eq!(effective.model.as_deref(), model);
            assert_eq!(effective.effort.as_deref(), effort);
            let facts =
                AcpSessionFacts::from_operational(HarnessKind::Claude, &values, &options, None);
            assert_eq!(facts.current_model(), model);
            assert_eq!(facts.current_effort(), effort);
        }
    }
}

#[cfg(test)]
mod missing_thread_tests {
    use super::*;
    use anyhow::Context as _;

    /// A reload failure as the worker sees it: the adapter's JSON-RPC error
    /// under the worker's own context.
    fn reload_error(id: &str, code: i32, message: &str, data: serde_json::Value) -> anyhow::Error {
        Err::<(), _>(agent_client_protocol::Error::new(code, message).data(data))
            .with_context(|| format!("resume ACP session {id}"))
            .unwrap_err()
    }

    #[test]
    fn codex_reports_a_missing_thread_through_the_wrapped_adapter_message() {
        // What codex-acp actually sends back for a thread with no rollout.
        let missing = reload_error(
            "0199f0ba",
            -32603,
            "Internal error",
            serde_json::json!({"details": "no rollout found for thread id 0199f0ba"}),
        );
        assert!(error_reports_missing_native_session(
            HarnessKind::Codex,
            "0199f0ba",
            &missing
        ));
        // Anything else keeps failing the resume loudly.
        assert!(!error_reports_missing_native_session(
            HarnessKind::Codex,
            "0199f0ba",
            &anyhow::anyhow!(
                "resume ACP session 0199f0ba: Internal error: session store is locked"
            )
        ));
    }

    // Hard-won: 710ffb6: an unused Codex thread was misclassified as used and restart recovery failed.
    #[test]
    fn codex_reports_a_thread_it_never_wrote_as_thread_not_found() {
        // What codex-acp sent when a same-build worker reloaded a thread that
        // was created and never prompted (launch finding I2-7).
        let error = anyhow::anyhow!(
            r#"load ACP session 01a0cfd5-7c1e-4f00-9d7e-1a2b3c4d5e6f: Internal error: {{"details": "thread not found: 01a0cfd5-7c1e-4f00-9d7e-1a2b3c4d5e6f"}}"#
        );
        assert!(error_reports_missing_native_session(
            HarnessKind::Codex,
            "01a0cfd5-7c1e-4f00-9d7e-1a2b3c4d5e6f",
            &error
        ));
        // A missing thread other than the one being resumed is not ours.
        assert!(!error_reports_missing_native_session(
            HarnessKind::Codex,
            "0f0f0f0f-0000-4000-8000-000000000000",
            &error
        ));
    }

    #[test]
    fn claude_reports_a_missing_session_only_for_the_session_being_resumed() {
        let id = "7ee4c940-f82c-4c6a-847f-47e21675e585";
        // What claude-agent-acp sends back for a session with no transcript on
        // disk: ACP SDK `sessionNotFound` from 0.99, `resourceNotFound` before.
        let missing = [
            reload_error(
                id,
                -32002,
                "Resource not found",
                serde_json::json!({"sessionId": id}),
            ),
            reload_error(
                id,
                -32002,
                &format!("Resource not found: {id}"),
                serde_json::json!({"uri": id}),
            ),
        ];
        for missing in &missing {
            assert!(error_reports_missing_native_session(
                HarnessKind::Claude,
                id,
                missing
            ));
            // A resource error about anything else must never replace the session.
            assert!(!error_reports_missing_native_session(
                HarnessKind::Claude,
                "0f0f0f0f-0000-4000-8000-000000000000",
                missing
            ));
            // Each harness only recognizes its own answer.
            assert!(!error_reports_missing_native_session(
                HarnessKind::Codex,
                id,
                missing
            ));
        }
        // The same session named under another error code is a different failure.
        assert!(!error_reports_missing_native_session(
            HarnessKind::Claude,
            id,
            &reload_error(
                id,
                -32603,
                "Internal error",
                serde_json::json!({"sessionId": id})
            )
        ));
        assert!(!error_reports_missing_native_session(
            HarnessKind::Claude,
            id,
            &anyhow::anyhow!("resume ACP session {id}: connection closed")
        ));
    }

    #[test]
    fn harnesses_that_always_materialize_a_session_never_report_one_missing() {
        for harness in [
            HarnessKind::Kimi,
            HarnessKind::Grok,
            HarnessKind::Muse,
            HarnessKind::OpenCode,
        ] {
            assert!(!error_reports_missing_native_session(
                harness,
                "native",
                &reload_error(
                    "native",
                    -32002,
                    "Resource not found",
                    serde_json::json!({"sessionId": "native"})
                )
            ));
            assert!(!error_reports_missing_native_session(
                harness,
                "native",
                &anyhow::anyhow!("no rollout found for thread id native")
            ));
        }
    }
}

/// What counts as the harness answering a prompt (#970).
#[cfg(test)]
mod agent_output_tests {
    use super::*;

    fn update(value: serde_json::Value) -> SessionUpdate {
        serde_json::from_value(value).expect("session update fixture")
    }

    // Hard-won: f549b59: harness-owned ACP updates masked swallowed prompts and made the worker treat them as answered.
    #[test]
    fn traffic_the_harness_emits_on_its_own_is_not_an_answer() {
        for value in [
            serde_json::json!({"sessionUpdate": "available_commands_update", "availableCommands": []}),
            serde_json::json!({"sessionUpdate": "current_mode_update", "currentModeId": "default"}),
            serde_json::json!({"sessionUpdate": "config_option_update", "configOptions": []}),
            serde_json::json!({"sessionUpdate": "session_info_update"}),
            serde_json::json!({"sessionUpdate": "usage_update", "used": 12, "size": 100}),
        ] {
            assert!(
                !session_update_is_agent_output(&update(value.clone())),
                "{value} must not count as the agent answering"
            );
        }
    }

    /// A turn that only ran tools answered the prompt. Text is not the test:
    /// an agent that edits a file and says nothing has still done the work.
    #[test]
    fn tool_calls_and_text_both_count_as_an_answer() {
        for value in [
            serde_json::json!({
                "sessionUpdate": "tool_call",
                "toolCallId": "call-1",
                "title": "Edit README.md",
            }),
            serde_json::json!({
                "sessionUpdate": "tool_call_update",
                "toolCallId": "call-1",
                "status": "completed",
            }),
            serde_json::json!({
                "sessionUpdate": "agent_message_chunk",
                "content": {"type": "text", "text": "done"},
            }),
            serde_json::json!({
                "sessionUpdate": "agent_thought_chunk",
                "content": {"type": "text", "text": "thinking"},
            }),
        ] {
            assert!(
                session_update_is_agent_output(&update(value.clone())),
                "{value} must count as the agent answering"
            );
        }
    }

    /// The exact shape issue #970 reported: the bridge streams its compaction
    /// progress into the swallowed prompt's turn, so counting every message
    /// would hide the loss.
    // Hard-won: a1d7b48: Claude compaction progress banners masked swallowed prompts as completed answers.
    #[test]
    fn compaction_progress_text_is_not_an_answer() {
        for text in [
            "Compacting...",
            "\n\nCompacting completed.",
            "Compacting failed: out of memory.",
        ] {
            let banner = update(serde_json::json!({
                "sessionUpdate": "agent_message_chunk",
                "content": {"type": "text", "text": text},
            }));
            assert!(session_update_is_compaction_banner(&banner), "{text}");
            assert!(!session_update_is_agent_output(&banner), "{text}");
        }
        let answer = update(serde_json::json!({
            "sessionUpdate": "agent_message_chunk",
            "content": {"type": "text", "text": "Compacting the loop saves two allocations."},
        }));
        assert!(!session_update_is_compaction_banner(&answer));
        assert!(session_update_is_agent_output(&answer));
    }
}

#[cfg(test)]
mod context_command_tests {
    use super::*;
    #[test]
    fn maintenance_parser_matches_whole_command_names() {
        assert_eq!(
            context_command_text(" /CLEAR \n"),
            Some((ContextCommand::Clear, ""))
        );
        assert_eq!(
            context_command_text("/compact preserve decisions"),
            Some((ContextCommand::Compact, "preserve decisions"))
        );
        assert_eq!(context_command_text("/compactfoo"), None);
        assert_eq!(context_command_text("please /clear"), None);
    }
}
