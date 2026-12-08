//! Durable controller-side state for Hel-managed sessions.

/// The delegation queue has not yet been read; its contents are unknown.
pub const DELEGATION_QUEUE_CONNECTING: &str = "delegation queue is connecting";

use std::borrow::Cow;
use std::collections::BTreeMap;
use std::collections::BTreeSet;
use std::path::{Component, Path, PathBuf};
use std::sync::Arc;

use anyhow::{Context, Result, bail, ensure};
use serde::{Deserialize, Serialize};

use crate::config::{Config, HarnessKind, ProjectRepository, TargetTemplate, validate_id};
use crate::credentials::CredentialSyncSignal;
use crate::relay::{
    RELAY_EVENT_GENESIS_DIGEST, RelayOperationalState, SequencedEvent, WorkerEvent,
};
use crate::snapshot_map::SnapshotMap;
use crate::subagent::SubagentMetadata;
use crate::targets::{AdditionalMount, validate_additional_mounts};

pub const STATE_VERSION: u32 = 1;

pub mod borrow_machine;
pub mod child_park_machine;
pub mod handback_machine;
pub mod source_cut_machine;
pub mod worker_restart_machine;

mod target_runtime;
pub use target_runtime::{
    ContainerSettings, TargetConnection, TargetRuntimeSettings, ToolCachePlacement,
    machine_hosts_placement,
};

mod session_configuration;
pub use session_configuration::SessionConfiguration;

pub mod move_machine;
mod session_move;
pub use session_move::*;
mod container_upgrade;
pub use container_upgrade::*;

#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash, Serialize, Deserialize)]
#[serde(rename_all = "kebab-case")]
pub enum SessionState {
    Provisioning,
    /// Startup failed; teardown owns the target until termination is confirmed.
    StartupCleanup,
    Running,
    Disconnected,
    Checkpointing,
    Closing,
    Destroying,
    /// Checkpointed and torn down. Persisted as `"archived"` before the verb
    /// was renamed, so the alias keeps those records loading.
    #[serde(alias = "archived")]
    Stopped,
    /// A Mjolnir sub-agent whose turn ended and whose parent was told: its
    /// worker process tree is stopped so it holds no processes in the
    /// parent's container, while its record, relation, target locator and
    /// worker root (relay journal, native session id) stay. Only a parent's
    /// `send_message` starts it again. Nothing that connects to, reconnects,
    /// recovers or upgrades live sessions acts on it.
    Parked,
    Lost,
    Error,
    DestroyedWithDataLoss,
}

/// A lifecycle transition temporarily replaces the conversation in control surfaces.
/// Operation ownership takes precedence over intermediate durable session states.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "kebab-case")]
pub enum SessionTransitionKind {
    Starting,
    Resuming,
    Moving,
    Suspending,
    Destroying,
    /// A sub-agent stopped because its parent is being suspended.
    Stopping,
}

impl SessionTransitionKind {
    pub const fn label(self) -> &'static str {
        match self {
            Self::Starting => "Starting",
            Self::Resuming => "Resuming",
            Self::Moving => "Moving",
            Self::Suspending => "Suspending",
            Self::Destroying => "Destroying",
            Self::Stopping => "Stopping",
        }
    }

    pub fn for_session(state: SessionState, operation: Option<Self>) -> Option<Self> {
        operation.or_else(|| state.transition_kind())
    }
}

#[cfg(test)]
mod transition_tests {
    use super::{SessionState, SessionTransitionKind};

    #[test]
    fn operation_ownership_hides_intermediate_move_states_but_not_ordinary_live_work() {
        for state in [
            SessionState::Stopped,
            SessionState::Running,
            SessionState::Disconnected,
        ] {
            assert_eq!(
                SessionTransitionKind::for_session(state, Some(SessionTransitionKind::Moving)),
                Some(SessionTransitionKind::Moving)
            );
            assert_eq!(SessionTransitionKind::for_session(state, None), None);
        }
        assert_eq!(SessionState::Checkpointing.transition_kind(), None);
        assert_eq!(
            SessionState::Closing.transition_kind(),
            Some(SessionTransitionKind::Suspending)
        );
    }
}

/// Controller-owned execution state derived from the relay event stream.
#[derive(Debug, Clone, Copy, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(tag = "state", rename_all = "snake_case")]
pub enum MaterializedExecutionState {
    #[default]
    Idle,
    Running {
        started_at_ms: i64,
    },
    Closing,
    Closed,
}

pub use crate::transcript::{TerminalOutputRecord, TranscriptBody, TranscriptItem};

/// What a durable queue entry does when its turn comes.
///
/// Serialized without a tag for prompts so entries written before configuration
/// changes could be queued keep loading unchanged.
#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum QueuedCommandKind {
    #[default]
    Prompt,
    SetConfig {
        key: String,
        value: String,
    },
}

impl QueuedCommandKind {
    pub fn is_prompt(&self) -> bool {
        matches!(self, Self::Prompt)
    }
}

/// The composer form of a configuration change, used both as the queue entry's
/// display text and as the text peeled back into the composer for editing.
pub fn config_command_text(key: &str, value: &str) -> String {
    if key == "fast-mode" {
        "/fast".to_owned()
    } else {
        format!("/{key} {value}")
    }
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct MaterializedQueuedPrompt {
    pub command_id: String,
    #[serde(default, skip_serializing_if = "QueuedCommandKind::is_prompt")]
    pub kind: QueuedCommandKind,
    pub content: Vec<serde_json::Value>,
    pub queued_at_ms: i64,
    /// Relay acceptance ordinal of the `CommandQueued` event that created this
    /// entry. It is the turn identity the API hands back to callers, so wait
    /// can tell one queued prompt's outcome from another's.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub accepted_ordinal: Option<u64>,
}

/// The prompt currently executing, recorded when its `CommandStarted` event is
/// projected and cleared when the command completes.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct MaterializedTurn {
    pub command_id: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub accepted_ordinal: Option<u64>,
    /// Ordinal of the `CommandStarted` event, which is also the transcript
    /// position of the turn's first item.
    pub turn_start_position: u64,
    pub started_at_ms: i64,
    /// The relay prompt still executing this turn after a steer moved the
    /// turn to a queued prompt. That prompt's completion ends this turn.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub steered_into: Option<String>,
}

impl MaterializedTurn {
    /// Whether the ending of relay prompt `command_id` ends this turn.
    pub fn belongs_to(&self, command_id: &str) -> bool {
        self.command_id == command_id || self.steered_into.as_deref() == Some(command_id)
    }
}

/// How a prompt ended.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(tag = "kind", rename_all = "snake_case")]
pub enum TurnOutcomeKind {
    /// The harness finished the turn and reported this stop reason.
    Completed { stop_reason: String },
    /// The relay refused the command before it ran.
    Rejected {
        message: String,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        reason: Option<crate::event_outcome::OutcomeReason>,
    },
    /// The command was interrupted after being accepted.
    Interrupted {
        message: String,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        reason: Option<crate::event_outcome::OutcomeReason>,
    },
}

/// How a turn ended, in words a person reads: "completed, end of turn",
/// "interrupted", or "failed: <reason>".
impl std::fmt::Display for TurnOutcomeKind {
    fn fmt(&self, formatter: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        use crate::event_outcome::{OutcomeReason, TurnResultKind};
        let result = self.result();
        match result.kind {
            TurnResultKind::Completed => formatter.write_str("completed, end of turn"),
            TurnResultKind::InputRequired => formatter.write_str("completed, waiting for input"),
            TurnResultKind::Cancelled | TurnResultKind::Interrupted => {
                formatter.write_str("interrupted")
            }
            TurnResultKind::Failed if result.reason == Some(OutcomeReason::QuotaLimit) => {
                formatter.write_str("failed: quota limit reached")
            }
            TurnResultKind::Failed | TurnResultKind::Rejected => {
                let message = result.message.as_deref().unwrap_or("unknown failure");
                if result.stop_reason.is_some() {
                    write!(formatter, "failed: {}", stop_reason_words(message))
                } else {
                    write!(
                        formatter,
                        "failed: {}",
                        message.lines().next().unwrap_or_default().trim()
                    )
                }
            }
        }
    }
}

/// A stop reason as the harness spells it (`MaxTokens`, `max_turn_requests`)
/// as lower-case words.
fn stop_reason_words(stop_reason: &str) -> String {
    let mut words = String::new();
    let mut previous_lower = false;
    for character in stop_reason.trim().chars() {
        if character == '_' || character == '-' || character.is_whitespace() {
            if !words.ends_with(' ') && !words.is_empty() {
                words.push(' ');
            }
            previous_lower = false;
            continue;
        }
        if character.is_uppercase() && previous_lower {
            words.push(' ');
        }
        previous_lower = character.is_lowercase() || character.is_ascii_digit();
        words.extend(character.to_lowercase());
    }
    match words.trim_end() {
        "" => "no reason given".to_owned(),
        words => words.to_owned(),
    }
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum PromptCompletion {
    InputRequired,
    Finished,
    Cancelled,
    QuotaLimit,
    /// The harness reported ACP `Refusal`, for example a provider content
    /// filter. The turn failed, but not for an unknown reason.
    Refused,
    Error,
}

/// Shared interpretation for wait responses and durable completion events.
pub fn classify_prompt_completion(stop_reason: &str) -> PromptCompletion {
    let normalized = stop_reason
        .chars()
        .filter(|character| *character != '_' && *character != '-')
        .flat_map(char::to_lowercase)
        .collect::<String>();
    match normalized.as_str() {
        "endturn" => PromptCompletion::Finished,
        "awaitinginput" => PromptCompletion::InputRequired,
        // The classifier ended a turn the harness left open after a closing
        // reply; the agent is done, not asking.
        "inferredfinished" => PromptCompletion::Finished,
        "cancelled" | "canceled" => PromptCompletion::Cancelled,
        "quotalimit" => PromptCompletion::QuotaLimit,
        "refusal" => PromptCompletion::Refused,
        _ => PromptCompletion::Error,
    }
}

/// The most recent finished prompt on a session.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct MaterializedTurnOutcome {
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub answered_through: Option<u64>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub diagnostic: Option<crate::diagnostic::TurnDiagnostic>,

    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub usage: Option<crate::usage::TokenUsage>,
    pub command_id: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub accepted_ordinal: Option<u64>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub turn_start_position: Option<u64>,
    pub completed_ordinal: u64,
    pub completed_at_ms: i64,
    pub outcome: TurnOutcomeKind,
    /// What the child's worker observed when this turn ended (see
    /// `RelayCommandOutcome::Prompt`).
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub work_facts: Option<crate::work_facts::WorkFacts>,
}

impl MaterializedTurnOutcome {
    /// Whether this command carries out the request again, including provider
    /// retries and any generation of worker restart continuation.
    pub fn is_resubmitted_by(&self, command_id: &str, subagent: bool) -> bool {
        let carried = crate::continuation::carried_command(command_id);
        crate::relay::retried_turn(carried) == Some(self.completed_ordinal)
            || (subagent
                && crate::continuation::GeneratedPrompt::QuotaRetry.retry_ordinal(carried)
                    == Some(self.completed_ordinal))
            || (carried != command_id
                && carried == crate::continuation::carried_command(&self.command_id))
    }

    /// The highest acceptance answered by the projection, or a legacy row.
    pub fn answered_ordinal(&self) -> Option<u64> {
        self.answered_through.or_else(|| {
            crate::subagent::reminded_turn_ordinal(&self.command_id)
                .or_else(|| {
                    crate::subagent::hold_follow_up_of(&self.command_id).map(|(_, ordinal)| ordinal)
                })
                .or(self.accepted_ordinal)
        })
    }

    pub fn answers(&self, ordinal: u64) -> bool {
        self.accepted_ordinal == Some(ordinal)
            || self
                .answered_ordinal()
                .is_some_and(|through| through >= ordinal)
    }

    /// Only work that actually started can have been interrupted.
    pub fn interruption_ordinal(&self) -> Option<u64> {
        (self.turn_start_position.is_some()
            && matches!(self.outcome, TurnOutcomeKind::Interrupted { .. }))
        .then_some(self.completed_ordinal)
    }
}

/// Canonical controller projection for one logical ACP session.
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct MaterializedSession {
    pub session_id: String,
    pub applied_event_ordinal: u64,
    pub applied_event_digest: String,
    /// Monotonic controller projection watermark derived from relay event
    /// receipt times. It is deliberately independent of retained rows.
    pub last_activity_at_ms: Option<i64>,
    pub execution: MaterializedExecutionState,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub session_title: Option<String>,
    #[serde(default, skip_serializing_if = "SessionConfiguration::is_empty")]
    pub configuration: SessionConfiguration,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    /// Transcript items are shared by pointer so cloning a snapshot copies
    /// handles rather than the whole conversation.
    pub transcript: Vec<Arc<TranscriptItem>>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub queued_prompts: Vec<MaterializedQueuedPrompt>,
    /// In-flight form requests are projected durably, but their answers are
    /// connection-only and never enter this state.
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub pending_elicitations: Vec<crate::elicitation::ElicitationRequest>,
    /// The prompt running right now, if any.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub active_turn: Option<MaterializedTurn>,
    /// The most recently finished prompt, kept after the session stops so a
    /// caller can still read how the last turn ended.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub last_turn_outcome: Option<MaterializedTurnOutcome>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub last_command_result: Option<crate::event_outcome::CommandResult>,
}

/// The small portion of a durable projection needed to populate dashboard
/// rows before the live session delivers its full transcript snapshot.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct MaterializedSessionSummary {
    pub session_id: String,
    pub applied_event_ordinal: u64,
    pub last_activity_at_ms: Option<i64>,
    pub execution: MaterializedExecutionState,
    pub session_title: Option<String>,
    pub last_agent_message: Option<String>,
    pub last_user_message: Option<String>,
    /// Whether the last nonempty agent message appears after the last
    /// nonempty user message in transcript order.
    pub last_agent_message_follows_last_user: bool,
    pub agent_message_latest_content_ordinals: Vec<u64>,
    pub interruption_event_ordinals: Vec<u64>,
}

impl MaterializedSession {
    /// Latest user item, including empty responses, in this projection.
    pub fn latest_user_position(&self) -> Option<u64> {
        self.transcript
            .iter()
            .filter_map(|item| {
                matches!(item.body, TranscriptBody::User { .. }).then_some(item.position)
            })
            .max()
    }

    /// Latest prompt written by the person, excluding generated wake messages.
    pub fn latest_person_position(&self) -> Option<u64> {
        self.transcript
            .iter()
            .filter(|item| match &item.body {
                TranscriptBody::User { content } => crate::continuation::is_user_authored_message(
                    Some(&item.stable_id),
                    &crate::transcript::materialized_content_text(content),
                ),
                _ => false,
            })
            .map(|item| item.position)
            .max()
    }

    /// The latest input-requiring outcome, unless work or a later user item
    /// has already answered it. A transcript-free header supplies the user
    /// position retained from its original publication; full sessions use None.
    pub fn unanswered_input_outcome(
        &self,
        assessment: Option<&crate::assessment::TurnAssessment>,
        published_latest_user_position: Option<u64>,
    ) -> Option<&MaterializedTurnOutcome> {
        if self.active_turn.is_some() || !self.queued_prompts.is_empty() {
            return None;
        }
        let outcome = self.last_turn_outcome.as_ref()?;
        let latest_user = self
            .latest_user_position()
            .max(published_latest_user_position);
        (outcome.requires_input(assessment)
            && latest_user.is_none_or(|position| position <= outcome.completed_ordinal))
        .then_some(outcome)
    }

    pub fn empty(session_id: impl Into<String>) -> Self {
        Self {
            session_id: session_id.into(),
            applied_event_ordinal: 0,
            applied_event_digest: RELAY_EVENT_GENESIS_DIGEST.into(),
            last_activity_at_ms: None,
            execution: MaterializedExecutionState::Idle,
            session_title: None,
            configuration: SessionConfiguration::default(),
            transcript: Vec::new(),
            queued_prompts: Vec::new(),
            pending_elicitations: Vec::new(),
            active_turn: None,
            last_turn_outcome: None,
            last_command_result: None,
        }
    }

    pub fn last_activity_at_ms(&self) -> Option<i64> {
        self.last_activity_at_ms
    }

    /// Resolve the title exposed by a live materialized session.
    ///
    /// Sessions created before provisional titles were projected can still
    /// have an untitled transcript. Derive the same bounded fallback from
    /// their first visible user prompt when reading them.
    pub fn resolved_title(&self) -> Option<String> {
        self.session_title
            .as_deref()
            .and_then(normalize_session_title)
            .or_else(|| {
                self.transcript.iter().find_map(|item| {
                    if !item.is_user_prompt() {
                        return None;
                    }
                    let TranscriptBody::User { content } = &item.body else {
                        return None;
                    };
                    provisional_session_title(&crate::transcript::materialized_content_text(
                        content,
                    ))
                })
            })
            .or_else(|| {
                self.queued_prompts
                    .iter()
                    .filter(|prompt| prompt.kind.is_prompt())
                    .find_map(|prompt| {
                        provisional_session_title(&crate::transcript::materialized_content_text(
                            &prompt.content,
                        ))
                    })
            })
    }

    pub fn unread_agent_messages_after(&self, viewed_through_event_ordinal: u64) -> u64 {
        self.transcript
            .iter()
            .filter(|item| {
                item.latest_content_event_ordinal
                    .is_some_and(|ordinal| ordinal > viewed_through_event_ordinal)
                    && item.is_nonempty_agent_message()
            })
            .count() as u64
    }

    pub fn unread_interruptions_after(&self, viewed_through_event_ordinal: u64) -> u64 {
        self.interruption_event_ordinals()
            .into_iter()
            .filter(|ordinal| *ordinal > viewed_through_event_ordinal)
            .count() as u64
    }

    pub fn interruption_event_ordinals(&self) -> Vec<u64> {
        let mut ordinals = self
            .transcript
            .iter()
            .filter(|item| item.is_work_interruption())
            .map(|item| item.position)
            .collect::<Vec<_>>();
        if let Some(ordinal) = self
            .last_turn_outcome
            .as_ref()
            .and_then(MaterializedTurnOutcome::interruption_ordinal)
        {
            ordinals.push(ordinal);
        }
        ordinals.sort_unstable();
        ordinals.dedup();
        ordinals
    }

    pub fn validate(&self) -> Result<()> {
        validate_id("session", &self.session_id)?;
        validate_relay_event_frontier(
            self.applied_event_ordinal,
            &self.applied_event_digest,
            "materialized session event frontier",
        )?;
        if self
            .session_title
            .as_ref()
            .is_some_and(|title| title.trim().is_empty())
        {
            bail!("materialized session has an empty title");
        }
        let mut item_ids = BTreeSet::new();
        for item in &self.transcript {
            item.validate(self.applied_event_ordinal)?;
            if !item_ids.insert(item.stable_id.as_str()) {
                bail!(
                    "materialized transcript contains duplicate item {:?}",
                    item.stable_id
                );
            }
        }
        let mut command_ids = BTreeSet::new();
        for prompt in &self.queued_prompts {
            if prompt.command_id.trim().is_empty() {
                bail!("materialized prompt queue has an empty command id");
            }
            if !command_ids.insert(prompt.command_id.as_str()) {
                bail!(
                    "materialized prompt queue contains duplicate command {:?}",
                    prompt.command_id
                );
            }
            if let QueuedCommandKind::SetConfig { key, value } = &prompt.kind
                && (key.trim().is_empty() || value.trim().is_empty())
            {
                bail!(
                    "materialized queued configuration change {:?} is incomplete",
                    prompt.command_id
                );
            }
        }
        Ok(())
    }
}

/// A materialized session paired with the live worker's relay state. The
/// session manager hands this to every reader that needs both the durable
/// projection and the connection's operational status.
#[derive(Debug, Clone, PartialEq)]
pub struct ManagedSessionSnapshot {
    pub materialized: MaterializedSession,
    /// What `materialized.transcript` leaves out, and the facts that live
    /// there. See [`ProjectionWindow`].
    pub window: ProjectionWindow,
    pub operational: crate::snapshot_map::SharedSnapshot<RelayOperationalState>,
    /// Newest relay event observed by this live actor that asks for immediate
    /// credential reconciliation. This is intentionally ephemeral: it avoids
    /// retaining raw replay pages or rescanning projected history.
    pub latest_credential_sync_signal: Option<CredentialSyncSignal>,
    /// Worker-input compatibility identity reported in hello. `None` when the
    /// connection did not come from a live worker or the worker predates the
    /// field; either way the worker is not known to match this controller.
    pub worker_build: Option<String>,
    /// Pending parent-tool work fetched from the target worker.
    pub subagent_requests:
        crate::snapshot_map::SharedSnapshot<Vec<crate::subagent::SubagentToolRequest>>,
    /// Compact completion receipts; full tool replies remain worker-private.
    pub subagent_completions:
        crate::snapshot_map::SharedSnapshot<Vec<crate::subagent::SubagentCompletion>>,
    /// Requests a colocated target worker already accepted while they remain
    /// queued. The daemon must keep their mailbox route even before the
    /// target's relay protocol is published, instead of falling back to a turn.
    pub subagent_peer_accepted_requests:
        crate::snapshot_map::SharedSnapshot<std::collections::BTreeSet<String>>,
    /// Delegation transport failures do not make the worker's controls unreachable.
    pub subagent_queue_error: Option<String>,
}

/// What a projection's transcript window leaves out.
///
/// A polled projection carries only the end of the transcript, because that is
/// all any viewer shows and loading the rest is work proportional to history.
/// Two facts a reader needs live outside that window: the provisional title
/// comes from the *first* user message, and the newest turn start is outside
/// it whenever a single turn is longer than the window. Both are read
/// separately, with one indexed query each, rather than found by scanning.
///
/// The unread event watermark is also retained here and restored from the
/// stored summary ordinals when an actor reloads. A complete projection finds
/// these facts in the items it already holds, via [`ProjectionWindow::of`].
#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
pub struct ProjectionWindow {
    /// Retained across actor trimming and restored from stored projection rows.
    /// Clients consume served attention rather than this daemon-local fact.
    #[serde(skip)]
    pub latest_unread_event_ordinal: Option<u64>,
    /// Transcript items before the window. Zero when the projection is whole.
    pub omitted_items: usize,
    /// The title derived from the first user message.
    pub provisional_title: Option<String>,
    /// Position of the newest turn start — a user message or the marker for a
    /// turn the harness began on its own — whether or not it is in the
    /// window. `None` when the session has none.
    pub latest_turn_start_position: Option<u64>,
}

impl ProjectionWindow {
    /// Keep the tail and complete turns containing unsettled content.
    pub fn trim(&mut self, session: &mut MaterializedSession, target: usize) {
        let observed = Self::of(session);
        self.latest_unread_event_ordinal = self
            .latest_unread_event_ordinal
            .max(observed.latest_unread_event_ordinal);
        if self.provisional_title.is_none() {
            self.provisional_title = observed.provisional_title;
        }
        self.latest_turn_start_position = observed
            .latest_turn_start_position
            .or(self.latest_turn_start_position);
        let mut boundary = session.transcript.len().saturating_sub(target.max(1));
        if let Some(index) = session
            .transcript
            .iter()
            .position(|item| Some(item.position) == self.latest_turn_start_position)
        {
            boundary = boundary.min(index);
        }
        let cut = session
            .transcript
            .iter()
            .take(boundary + 1)
            .rposition(|item| item.is_turn_start())
            .unwrap_or(0);
        let mut keep = vec![false; cut];
        let mut start = 0;
        while start < cut {
            let end = (start + 1..cut)
                .find(|&i| session.transcript[i].is_turn_start())
                .unwrap_or(cut);
            let unsettled = session.transcript[start..end]
                .iter()
                .any(|item| match &item.body {
                    TranscriptBody::Agent {
                        streaming: true, ..
                    }
                    | TranscriptBody::Thought {
                        streaming: true, ..
                    } => true,
                    TranscriptBody::Tool { call, .. } => {
                        matches!(call.raw_status(), Some("pending" | "in_progress"))
                    }
                    _ => false,
                });
            keep[start..end].fill(unsettled);
            start = end;
        }
        let mut index = 0;
        session.transcript.retain(|_| {
            let retain = index >= cut || keep[index];
            index += 1;
            if !retain {
                self.omitted_items += 1;
            }
            retain
        });
    }

    /// The window of a projection that omits nothing.
    #[must_use]
    pub fn of(session: &MaterializedSession) -> Self {
        Self {
            latest_unread_event_ordinal: session
                .transcript
                .iter()
                .filter(|item| item.is_nonempty_agent_message())
                .filter_map(|item| item.latest_content_event_ordinal)
                .chain(session.interruption_event_ordinals())
                .max(),
            omitted_items: 0,
            provisional_title: session.transcript.iter().find_map(|item| {
                if !item.is_user_prompt() {
                    return None;
                }
                let TranscriptBody::User { content } = &item.body else {
                    return None;
                };
                provisional_session_title(&crate::transcript::materialized_content_text(content))
            }),
            latest_turn_start_position: session
                .transcript
                .iter()
                .rev()
                .find(|item| item.is_turn_start())
                .map(|item| item.position),
        }
    }
}

impl ProjectionWindow {
    /// The resolved session title when earlier messages are outside the tail.
    #[must_use]
    pub fn resolved_title(&self, materialized: &MaterializedSession) -> Option<String> {
        materialized
            .session_title
            .as_deref()
            .and_then(normalize_session_title)
            .or_else(|| self.provisional_title.clone())
            .or_else(|| {
                materialized
                    .queued_prompts
                    .iter()
                    .filter(|prompt| prompt.kind.is_prompt())
                    .find_map(|prompt| {
                        provisional_session_title(&crate::transcript::materialized_content_text(
                            &prompt.content,
                        ))
                    })
            })
    }
}

impl ManagedSessionSnapshot {
    #[must_use]
    pub fn resolved_title(&self) -> Option<String> {
        self.window.resolved_title(&self.materialized)
    }

    /// The position of the turn this session most recently finished, or `None`
    /// while it is still working. Same answer as
    /// [`latest_completed_turn_ordinal`], from a position the window carries
    /// rather than a scan back through the transcript.
    #[must_use]
    pub fn latest_completed_turn_ordinal(&self) -> Option<u64> {
        if self.materialized.execution != MaterializedExecutionState::Idle {
            return None;
        }
        self.window.latest_turn_start_position
    }
}

/// The position where the session's most recent finished turn began, or
/// `None` while it is still working. A turn starts at a user message or at the
/// marker for a turn the harness began on its own, so autonomous work is
/// covered once it settles.
pub fn latest_completed_turn_ordinal(session: &MaterializedSession) -> Option<u64> {
    if session.execution != MaterializedExecutionState::Idle {
        return None;
    }
    session
        .transcript
        .iter()
        .rev()
        .find(|item| item.is_turn_start())
        .map(|item| item.position)
}

pub fn validate_relay_event_digest(digest: &str, name: &str) -> Result<()> {
    if digest.len() != 64
        || !digest
            .bytes()
            .all(|byte| byte.is_ascii_digit() || (b'a'..=b'f').contains(&byte))
    {
        bail!("{name} must be a lowercase SHA-256 digest");
    }
    Ok(())
}

pub fn validate_relay_event_frontier(ordinal: u64, digest: &str, name: &str) -> Result<()> {
    validate_relay_event_digest(digest, name)?;
    if (ordinal == 0) != (digest == RELAY_EVENT_GENESIS_DIGEST) {
        bail!("{name} has inconsistent ordinal {ordinal} and digest {digest}");
    }
    Ok(())
}

fn is_false(value: &bool) -> bool {
    !*value
}

impl SessionState {
    /// The persisted and wire spelling, matching the serde encoding.
    pub const fn as_str(self) -> &'static str {
        match self {
            Self::Provisioning => "provisioning",
            Self::StartupCleanup => "startup-cleanup",
            Self::Running => "running",
            Self::Disconnected => "disconnected",
            Self::Checkpointing => "checkpointing",
            Self::Closing => "closing",
            Self::Destroying => "destroying",
            Self::Stopped => "stopped",
            Self::Parked => "parked",
            Self::Lost => "lost",
            Self::Error => "error",
            Self::DestroyedWithDataLoss => "destroyed-with-data-loss",
        }
    }

    /// Read a stored spelling. Rows written before the verb was renamed still
    /// say `"archived"`.
    pub fn from_stored(value: &str) -> Option<Self> {
        Some(match value {
            "provisioning" => Self::Provisioning,
            "startup-cleanup" => Self::StartupCleanup,
            "running" => Self::Running,
            "disconnected" => Self::Disconnected,
            "checkpointing" => Self::Checkpointing,
            "closing" => Self::Closing,
            "destroying" => Self::Destroying,
            "stopped" | "archived" => Self::Stopped,
            "parked" => Self::Parked,
            "lost" => Self::Lost,
            "error" => Self::Error,
            "destroyed-with-data-loss" => Self::DestroyedWithDataLoss,
            _ => return None,
        })
    }

    /// Recovery without a live operation still hides an unfinished target transition.
    /// Ordinary checkpoints and reconnects deliberately keep their conversation visible.
    pub const fn transition_kind(self) -> Option<SessionTransitionKind> {
        match self {
            Self::Provisioning => Some(SessionTransitionKind::Starting),
            Self::StartupCleanup => Some(SessionTransitionKind::Stopping),
            Self::Closing => Some(SessionTransitionKind::Suspending),
            Self::Destroying => Some(SessionTransitionKind::Destroying),
            _ => None,
        }
    }

    /// True while the session still belongs on the dashboard. `Closing` and
    /// `Checkpointing` stay active on purpose: a stop that has not produced a
    /// verified checkpoint must not make its row disappear. A `Parked`
    /// sub-agent is active too: it is still its parent's child, still listed,
    /// and its parent's suspend, destroy or workspace close must still end
    /// it. Code that needs a live worker must ask [`Self::has_live_worker`].
    pub const fn is_active(self) -> bool {
        matches!(
            self,
            Self::Provisioning
                | Self::StartupCleanup
                | Self::Running
                | Self::Disconnected
                | Self::Checkpointing
                | Self::Closing
                | Self::Destroying
                | Self::Parked
                | Self::Error
        )
    }

    /// Whether a managed child in this state can still be given work: not
    /// failed, lost, stopped or on its way out. A parked child wakes for it.
    pub const fn can_receive_child_work(self) -> bool {
        matches!(
            self,
            Self::Provisioning
                | Self::Running
                | Self::Disconnected
                | Self::Checkpointing
                | Self::Parked
        )
    }

    /// True while the session may have a worker process tree on its target,
    /// including one still being started or torn down: the states in which a
    /// sub-agent counts against its parent's cap.
    pub const fn has_live_worker(self) -> bool {
        matches!(
            self,
            Self::Provisioning
                | Self::StartupCleanup
                | Self::Running
                | Self::Disconnected
                | Self::Checkpointing
                | Self::Closing
                | Self::Destroying
        )
    }
}

#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(tag = "kind", rename_all = "kebab-case")]
pub enum PodmanWorkspaceLocator {
    #[default]
    ContainerLayer,
    Volume {
        name: String,
    },
    HostPath {
        path: PathBuf,
        helper: Vec<String>,
        resource: String,
    },
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(tag = "kind", rename_all = "kebab-case")]
pub enum TargetLocator {
    LocalBare {
        worker_root: PathBuf,
    },
    LocalPodman {
        container_id: String,
        #[serde(default)]
        workspace_storage: PodmanWorkspaceLocator,
        /// The session that owns the container when this locator is a
        /// sub-agent child borrowing its parent's container; `None` when the
        /// session owns the container itself.
        #[serde(default, skip_serializing_if = "Option::is_none")]
        borrowed_from: Option<String>,
    },
    LocalDocker {
        container_id: String,
        /// The session that owns the container when this locator is a
        /// sub-agent child borrowing its parent's container; `None` when the
        /// session owns the container itself.
        #[serde(default, skip_serializing_if = "Option::is_none")]
        borrowed_from: Option<String>,
    },
    AppleContainer {
        container_id: String,
        /// The session that owns the container when this locator is a
        /// sub-agent child borrowing its parent's container; `None` when the
        /// session owns the container itself.
        #[serde(default, skip_serializing_if = "Option::is_none")]
        borrowed_from: Option<String>,
    },
    AwsEc2 {
        instance_id: String,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        address: Option<String>,
    },
    SshHostBare {
        host: String,
        data_root: PathBuf,
    },
    SshBare {
        host: String,
        workspace: PathBuf,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        worker_id: Option<String>,
    },
    SshPodman {
        host: String,
        container_id: String,
        #[serde(default)]
        workspace_storage: PodmanWorkspaceLocator,
        /// The session that owns the container when this locator is a
        /// sub-agent child borrowing its parent's container; `None` when the
        /// session owns the container itself.
        #[serde(default, skip_serializing_if = "Option::is_none")]
        borrowed_from: Option<String>,
    },
    SshDocker {
        host: String,
        container_id: String,
        /// The session that owns the container when this locator is a
        /// sub-agent child borrowing its parent's container; `None` when the
        /// session owns the container itself.
        #[serde(default, skip_serializing_if = "Option::is_none")]
        borrowed_from: Option<String>,
    },
    SshAppleContainer {
        host: String,
        container_id: String,
        /// The session that owns the container when this locator is a
        /// sub-agent child borrowing its parent's container; `None` when the
        /// session owns the container itself.
        #[serde(default, skip_serializing_if = "Option::is_none")]
        borrowed_from: Option<String>,
    },
    /// A Nitro Sandbox (a Firecracker microVM) on an EC2 host reached over
    /// SSH. The workspace is always a named volume the host engine owns, so
    /// unlike Podman there is no workspace storage to record.
    SshNitro {
        host: String,
        container_id: String,
        /// The session that owns the sandbox when this locator is a
        /// sub-agent child borrowing its parent's sandbox; `None` when the
        /// session owns the sandbox itself.
        #[serde(default, skip_serializing_if = "Option::is_none")]
        borrowed_from: Option<String>,
    },
}

impl ManagedWorktreeTarget {
    /// Whether `other` reaches the same checkout: the same kind and, over
    /// SSH, the same destination, port, and login user.
    ///
    /// The other `ssh` options (keys, `ControlPath`, keepalives, host-key
    /// policy) say how to connect, not where the worktree lives, so they
    /// follow the machine's current configuration and never make a
    /// suspended session unable to resume.
    pub fn same_location(&self, other: &Self) -> bool {
        match (self, other) {
            (Self::Local, Self::Local) => true,
            (
                Self::Ssh {
                    destination,
                    ssh_args,
                },
                Self::Ssh {
                    destination: other_destination,
                    ssh_args: other_args,
                },
            ) => {
                destination == other_destination
                    && ssh_location_option(ssh_args, 'p', "port")
                        == ssh_location_option(other_args, 'p', "port")
                    && ssh_location_option(ssh_args, 'l', "user")
                        == ssh_location_option(other_args, 'l', "user")
            }
            _ => false,
        }
    }
}

/// The value `ssh` would use for an option that has both a short flag
/// (`-p 22`, `-p22`) and an `-o` spelling (`-o Port=22`, `-oPort 22`). OpenSSH
/// keeps the first value it sees.
fn ssh_location_option(args: &[String], flag: char, option: &str) -> Option<String> {
    let mut args = args.iter();
    while let Some(argument) = args.next() {
        let Some(rest) = argument.strip_prefix('-') else {
            continue;
        };
        let mut chars = rest.chars();
        let Some(name) = chars.next() else { continue };
        if name != flag && name != 'o' {
            continue;
        }
        let inline = chars.as_str();
        let value = if inline.is_empty() {
            args.next().cloned()
        } else {
            Some(inline.to_owned())
        };
        if name == flag {
            return value;
        }
        if let Some(setting) = value {
            let (key, found) = setting
                .split_once(['=', ' ', '\t'])
                .unwrap_or((setting.as_str(), ""));
            if key.trim().eq_ignore_ascii_case(option) {
                return Some(found.trim().to_owned());
            }
        }
    }
    None
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(tag = "kind", rename_all = "kebab-case")]
pub enum ManagedWorktreeTarget {
    Local,
    Ssh {
        destination: String,
        #[serde(default, skip_serializing_if = "Vec::is_empty")]
        ssh_args: Vec<String>,
    },
}

/// Whether a selected project can create a session-owned Git checkout.
#[derive(Debug, Default, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct ManagedWorktreeOptions {
    pub available: bool,
    pub default_create: bool,
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct ManagedWorktree {
    /// Old records are linked worktrees. New isolated raw sessions own a clone.
    #[serde(default, skip_serializing_if = "ManagedCheckoutKind::is_worktree")]
    pub kind: ManagedCheckoutKind,
    pub source_project_directory: PathBuf,
    pub source_repository: PathBuf,
    pub worktree_root: PathBuf,
    pub branch: String,
    pub target: ManagedWorktreeTarget,
    /// The commit the session branch was created at. Recorded so an export can
    /// diff against it in one read; sessions created before this field existed
    /// fall back to the branch reflog, which expires.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub base_commit: Option<String>,
}

#[derive(Debug, Default, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum ManagedCheckoutKind {
    #[default]
    Worktree,
    Clone,
}

impl ManagedCheckoutKind {
    fn is_worktree(&self) -> bool {
        matches!(self, Self::Worktree)
    }
}

impl ManagedWorktree {
    #[must_use]
    pub fn uses_origin_delta_suspend(&self) -> bool {
        matches!(
            self.kind,
            ManagedCheckoutKind::Clone | ManagedCheckoutKind::Worktree
        ) && match self.target {
            ManagedWorktreeTarget::Local => cfg!(any(target_os = "linux", target_os = "macos")),
            ManagedWorktreeTarget::Ssh { .. } => true,
        }
    }

    /// Where the session's project lives: the worktree root joined with the
    /// project's path inside its source repository. The record stores no copy,
    /// so this is the one place that path is computed. `None` only when the
    /// source project is outside its repository, which validation rejects.
    #[must_use]
    pub fn checkout_directory(&self) -> Option<PathBuf> {
        let relative = self
            .source_project_directory
            .strip_prefix(&self.source_repository)
            .ok()?;
        Some(crate::target_path::join(&self.worktree_root, relative))
    }

    fn validate(&self, session_id: &str, stored_project_directory: Option<&Path>) -> Result<()> {
        for (label, path) in [
            ("source project directory", &self.source_project_directory),
            ("source repository", &self.source_repository),
            ("worktree root", &self.worktree_root),
        ] {
            if !crate::target_path::is_absolute(path)
                || path.components().any(|part| part == Component::ParentDir)
            {
                bail!("managed worktree {label} must be an absolute safe path");
            }
        }
        if !self
            .source_project_directory
            .starts_with(&self.source_repository)
        {
            bail!("managed worktree source directory is outside its repository");
        }
        let expected_root = self
            .source_repository
            .join(".mj")
            .join(match self.kind {
                ManagedCheckoutKind::Worktree => "worktrees",
                ManagedCheckoutKind::Clone => "clones",
            })
            .join(session_id);
        if self.worktree_root != expected_root {
            bail!("managed worktree root does not match the session-owned path");
        }
        if self.kind == ManagedCheckoutKind::Worktree && self.branch != format!("mj/{session_id}") {
            bail!("managed worktree branch does not match the session id");
        }
        if self.kind == ManagedCheckoutKind::Clone && self.branch.trim().is_empty() {
            bail!("managed clone has no starting branch");
        }
        // Records written before the path became derivable also store it.
        if let Some(stored) = stored_project_directory
            && self.checkout_directory().as_deref() != Some(stored)
        {
            bail!("session project directory does not match its managed worktree");
        }
        match &self.target {
            ManagedWorktreeTarget::Local => {}
            ManagedWorktreeTarget::Ssh { destination, .. } if destination.trim().is_empty() => {
                bail!("managed SSH worktree has an empty destination")
            }
            ManagedWorktreeTarget::Ssh { .. } => {}
        }
        Ok(())
    }
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(tag = "kind", rename_all = "kebab-case")]
pub enum SessionResourceAllocation {
    Container {
        cpus: u64,
        memory_bytes: u64,
    },
    AwsEc2 {
        instance_type: String,
        vcpus: u64,
        memory_bytes: u64,
    },
}

/// Resource sizing supported by a target template.
#[derive(Debug, Clone, Copy, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "kebab-case")]
pub enum ResourceAllocationKind {
    #[default]
    Fixed,
    Container,
    AwsEc2,
}

impl SessionResourceAllocation {
    pub fn validate(&self) -> Result<()> {
        match self {
            Self::Container { cpus, memory_bytes } if *cpus == 0 || *memory_bytes == 0 => {
                bail!("container resource allocation must have non-zero CPU and memory")
            }
            Self::AwsEc2 {
                instance_type,
                vcpus,
                memory_bytes,
            } if instance_type.trim().is_empty() || *vcpus == 0 || *memory_bytes == 0 => {
                bail!("EC2 resource allocation must have an instance type, CPU, and memory")
            }
            _ => Ok(()),
        }
    }

    /// Refuse a new container allocation that is too small to be useful.
    ///
    /// This is deliberately separate from [`Self::validate`], which also runs
    /// while loading durable records. A store written by an older Mjolnir may
    /// contain a smaller live allocation, and loading it must remain
    /// compatible. Only a new admission applies this floor.
    pub fn validate_minimum_useful_container(&self) -> Result<()> {
        let Self::Container { cpus, memory_bytes } = self else {
            return Ok(());
        };
        if *cpus < MINIMUM_CONTAINER_CPUS {
            bail!("container sessions need at least {MINIMUM_CONTAINER_CPUS} CPUs");
        }
        if *memory_bytes < MINIMUM_CONTAINER_MEMORY_BYTES {
            bail!(
                "container sessions need at least {} GiB of RAM",
                MINIMUM_CONTAINER_MEMORY_BYTES / (1024 * 1024 * 1024)
            );
        }
        Ok(())
    }
}

/// The CPU count an allocation grants, regardless of target kind.
pub fn allocation_cpus(allocation: &SessionResourceAllocation) -> u64 {
    match allocation {
        SessionResourceAllocation::Container { cpus, .. } => *cpus,
        SessionResourceAllocation::AwsEc2 { vcpus, .. } => *vcpus,
    }
}

/// The memory, in bytes, an allocation grants, regardless of target kind.
pub fn allocation_memory(allocation: &SessionResourceAllocation) -> u64 {
    match allocation {
        SessionResourceAllocation::Container { memory_bytes, .. }
        | SessionResourceAllocation::AwsEc2 { memory_bytes, .. } => *memory_bytes,
    }
}

impl TargetLocator {
    /// Physical accounting identity: engine, SSH destination (None for local), container.
    pub fn cpu_container_scope(&self) -> Option<(&str, Option<&str>, &str)> {
        match self {
            Self::LocalPodman { container_id, .. } => Some(("podman", None, container_id)),
            Self::LocalDocker { container_id, .. } => Some(("docker", None, container_id)),
            Self::AppleContainer { container_id, .. } => Some(("apple", None, container_id)),
            Self::SshPodman {
                host, container_id, ..
            } => Some(("podman", Some(host), container_id)),
            Self::SshDocker {
                host, container_id, ..
            } => Some(("docker", Some(host), container_id)),
            Self::SshAppleContainer {
                host, container_id, ..
            } => Some(("apple", Some(host), container_id)),
            Self::SshNitro {
                host, container_id, ..
            } => Some(("nitro", Some(host), container_id)),
            _ => None,
        }
    }

    /// Same physical accounting scope, including after an owner moves targets.
    pub fn shares_cpu_container(&self, other: &Self) -> bool {
        self.cpu_container_scope()
            .is_some_and(|scope| Some(scope) == other.cpu_container_scope())
    }
    /// Container placement includes borrowed workers: each can survive its owner moving.
    pub fn cpu_accounting(&self) -> crate::cpu_usage::CpuAccountingMode {
        if self.cpu_container_scope().is_some() {
            crate::cpu_usage::CpuAccountingMode::Container
        } else {
            crate::cpu_usage::CpuAccountingMode::ProcessTree
        }
    }

    /// Whether this locator owns a container rather than borrowing one.
    pub const fn owns_container(&self) -> bool {
        match self {
            Self::LocalPodman { borrowed_from, .. }
            | Self::LocalDocker { borrowed_from, .. }
            | Self::AppleContainer { borrowed_from, .. }
            | Self::SshPodman { borrowed_from, .. }
            | Self::SshDocker { borrowed_from, .. }
            | Self::SshAppleContainer { borrowed_from, .. }
            | Self::SshNitro { borrowed_from, .. } => borrowed_from.is_none(),
            Self::LocalBare { .. }
            | Self::SshBare { .. }
            | Self::SshHostBare { .. }
            | Self::AwsEc2 { .. } => false,
        }
    }

    /// Only localhost sessions can use the daemon host's CLI and config.
    pub const fn skills_scope(&self) -> crate::skills::SkillsScope {
        match self {
            Self::LocalBare { .. } => crate::skills::SkillsScope::Localhost,
            _ => crate::skills::SkillsScope::Isolated,
        }
    }

    /// `host_os` is the operating system of the SSH host the session's runtime
    /// reached: it says whether `\` separates a bare SSH workspace.
    fn validate(&self, session_id: &str, host_os: crate::config::SshHostOs) -> Result<()> {
        match self {
            Self::LocalBare { worker_root } => {
                if !crate::target_path::is_absolute(worker_root)
                    || worker_root
                        .components()
                        .any(|part| part == Component::ParentDir)
                    || !worker_root.ends_with(session_id)
                {
                    bail!(
                        "local bare worker root must be an absolute safe path ending in the session id"
                    );
                }
            }
            Self::LocalPodman { container_id, .. }
            | Self::LocalDocker { container_id, .. }
            | Self::AppleContainer { container_id, .. }
            | Self::SshPodman { container_id, .. }
            | Self::SshDocker { container_id, .. }
            | Self::SshAppleContainer { container_id, .. }
            | Self::SshNitro { container_id, .. }
                if container_id.trim().is_empty() =>
            {
                bail!("target locator has an empty container id")
            }
            Self::AwsEc2 { instance_id, .. } if instance_id.trim().is_empty() => {
                bail!("target locator has an empty AWS instance id")
            }
            Self::SshHostBare { host, data_root } => {
                if host.trim().is_empty() || host.starts_with('-') {
                    bail!("host-bare SSH target locator has an invalid host");
                }
                crate::target_path::validate_host_bare(data_root, session_id)?;
            }
            Self::SshBare {
                host,
                workspace,
                worker_id,
            } => {
                if host.trim().is_empty() {
                    bail!("bare SSH target locator has an empty host");
                }
                // A Windows host spells its workspace with `\`; on a POSIX
                // host `\` is an ordinary file name character.
                let unsafe_path = workspace.as_os_str().is_empty()
                    || crate::target_path::has_parent_dir_for_ssh(host_os, workspace);
                match worker_id {
                    // A sub-agent child works in its parent's workspace under
                    // its own worker identity, as cleanup also requires.
                    Some(worker_id) => {
                        if worker_id != session_id {
                            bail!(
                                "bare SSH target locator's worker identity does not match the session id"
                            );
                        }
                        if unsafe_path {
                            bail!("bare SSH target locator must have a safe workspace path");
                        }
                    }
                    None => {
                        let text = workspace.to_string_lossy();
                        let last = if host_os.is_windows() {
                            text.rsplit(['/', '\\']).find(|part| !part.is_empty())
                        } else {
                            text.rsplit('/').find(|part| !part.is_empty())
                        };
                        if unsafe_path || last != Some(session_id) {
                            bail!(
                                "bare SSH target locator must be a safe path ending in the session id"
                            );
                        }
                    }
                }
            }
            Self::SshPodman { host, .. } if host.trim().is_empty() => {
                bail!("SSH Podman target locator has an empty host")
            }
            Self::SshDocker { host, .. } if host.trim().is_empty() => {
                bail!("SSH Docker target locator has an empty host")
            }
            Self::SshAppleContainer { host, .. } if host.trim().is_empty() => {
                bail!("SSH Apple container target locator has an empty host")
            }
            Self::SshNitro { host, .. } if host.trim().is_empty() => {
                bail!("SSH Nitro target locator has an empty host")
            }
            _ => {}
        }
        Ok(())
    }
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct CheckpointMetadata {
    pub archive_path: PathBuf,
    /// Lowercase SHA-256 digest of the verified archive.
    pub sha256: String,
    pub created_at: String,
    pub event_frontier: u64,
}

/// Whether every saved Git change has a verified durable copy outside mj.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum PublicationState {
    Published,
    Unpublished,
    Unknown,
}

/// Evidence for one exact checkpoint. A newer checkpoint invalidates it.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct PublicationAssessment {
    pub checkpoint_sha256: String,
    pub state: PublicationState,
    pub dirty: bool,
    pub stashed: bool,
    pub saved_commits: Vec<String>,
    pub destinations: Vec<String>,
    pub checked_at: String,
    pub reason: Option<String>,
}

impl CheckpointMetadata {
    fn validate(&self) -> Result<()> {
        if self.archive_path.as_os_str().is_empty() {
            bail!("checkpoint archive path is empty");
        }
        if self.sha256.len() != 64
            || !self
                .sha256
                .bytes()
                .all(|byte| byte.is_ascii_hexdigit() && !byte.is_ascii_uppercase())
        {
            bail!("checkpoint SHA-256 must be 64 lowercase hexadecimal characters");
        }
        if self.created_at.trim().is_empty() {
            bail!("checkpoint timestamp is empty");
        }
        Ok(())
    }
}

/// The mbx build cache a container session was provisioned with. A shared
/// cache mounts the host directory read-write at the same path inside the
/// container. Nitro keeps its cache directory on the guest root disk.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct SessionBuildCache {
    /// The cache owner, a container host or a Nitro session.
    pub host: String,
    pub directory: PathBuf,
    /// Read compatibility for old records only. Shared caches use machine
    /// policy and Nitro guests use mbx's automatic budget.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub max_size: Option<String>,
    /// The effective `[target] root` the session's mbx was provisioned with,
    /// recorded for every new shared cache: the host's configured root, or
    /// `<directory>/targets`. A root outside the cache directory is mounted
    /// read-write at the same path as well (see
    /// [`SessionBuildCache::mounted_target_root`]). Records from before this
    /// was recorded hold only an outside root, or `None`.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub target_root: Option<PathBuf>,
}

impl SessionBuildCache {
    /// The recorded target root when it needs a mount of its own, because it
    /// lies outside the cache directory. The one owner of that decision, for
    /// provisioning, container recovery, and any other code that attaches the
    /// cache's mounts.
    pub fn mounted_target_root(&self) -> Option<&std::path::Path> {
        let root = self.target_root.as_deref()?;
        (!crate::target_path::is_within(root, &self.directory)).then_some(root)
    }
}

/// How much disk Mjolnir's own copies of sessions use, and how much an
/// `archive_after_days` value would free. Settings shows this on the
/// SessionWiki page so the effect of a value is visible before it is saved.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct ArchiveSpacePreview {
    /// Every session record Mjolnir holds, archived or not.
    pub sessions: usize,
    /// What those sessions' checkpoints and attachments occupy.
    pub bytes: u64,
    /// The sessions an `archive_after_days` value would catch, and their
    /// share of `bytes`. Both are zero when no value is set.
    pub reclaimable_sessions: usize,
    pub reclaimable_bytes: u64,
}

/// What a container target's host resolves for its blank build cache
/// settings right now. Settings shows this beside each "automatic" field so
/// the values a session would actually run with are visible before one starts.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct BuildCachePreview {
    /// The host's own mbx version, or `None` when it has none on `PATH`.
    pub native_mbx: Option<String>,
    /// The login profile the host would update when mbx is installed.
    pub mbx_profile_file: Option<String>,
    /// Why an unrecognized login shell may not read the selected profile.
    pub mbx_profile_warning: Option<String>,
    /// A literal POSIX PATH line for users whose shell does not read the selected profile.
    pub mbx_manual_path_line: Option<String>,
    /// The cache directory sessions would mount, once known.
    pub directory: Option<PathBuf>,
    /// The budget sessions would run with, once known.
    pub max_total_size: Option<BuildCacheLimit>,
    /// True when a general-purpose host installation owns the configuration.
    pub user_managed: bool,
    pub application: BuildCacheApplication,
    /// Explanation of the shared storage budget.
    pub budget_note: Option<String>,
    /// What the cache on that host has done so far, when it has a tally.
    pub stats: Option<BuildCacheStats>,
    /// Why sessions on this target run without a cache, or `None` when they
    /// share one.
    pub off_reason: Option<BuildCacheOff>,
}

/// mbx's own running totals for one host's cache, read from the tally beside
/// the store.
///
/// These are machine-wide and cumulative: every session on that host and any
/// native builds the user ran themselves are counted together, since they
/// share one cache. They answer whether the cache is being used at all, not
/// what one session got out of it.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct BuildCacheStats {
    /// Builds that went through mbx. Zero means nothing has used the shim.
    pub builds: u64,
    /// Compilations answered from the cache instead of run.
    pub cached_compilations: u64,
    /// Compiler time those answers avoided, as mbx estimates it.
    pub avoided_compiler_ns: u64,
    /// Restored output bytes that were cloned rather than copied.
    pub reflinked_bytes: u64,
}

/// Why a target's sessions run without the build cache.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub enum BuildCacheOff {
    /// This machine's own `enabled = false`.
    TurnedOff,
    /// Nothing on the machine's settings page can turn it on: the global
    /// switch, the host's mbx, or its filesystem. The text says which.
    Unavailable(String),
    /// The host's platform keeps its containers from sharing its mbx, so
    /// Mjolnir neither configures nor installs one there. On macOS the
    /// preview's `native_mbx` is the one bare sessions on the Mac use. The
    /// text says what the host's own mbx still serves.
    UnsupportedPlatform(String),
}

impl std::fmt::Display for BuildCacheOff {
    fn fmt(&self, formatter: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        match self {
            Self::TurnedOff => formatter.write_str("turned off for this machine"),
            Self::Unavailable(reason) | Self::UnsupportedPlatform(reason) => {
                formatter.write_str(reason)
            }
        }
    }
}

/// Where a machine build cache budget comes from.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub enum BuildCacheLimit {
    /// An explicit mj machine setting written to shared mbx configuration.
    Size(String),
    /// The host's own `~/.config/mbx/config.toml` carries the budget. The
    /// total it sets, when it sets one.
    HostConfiguration(Option<String>),
    /// An automatic total initialized by mj, independent of later disk growth.
    MjDefault(String),
    /// The host's native mbx default, or no combined limit.
    MbxDefault(Option<String>),
}

#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
pub enum BuildCacheApplication {
    #[default]
    Pending,
    Applied,
    Failed(String),
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct SessionRecord {
    pub id: String,
    /// Owning workspace while active, or the most recent workspace while inactive.
    ///
    /// Inactive histories are globally resumable, so this id may refer to a
    /// workspace that has since been deleted.
    #[serde(default = "default_session_workspace_id")]
    pub workspace_id: String,
    pub title: String,
    pub harness_kind: HarnessKind,
    pub last_profile: String,
    /// AWS profile selected when this worker's AWS configuration was staged.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub staged_aws_profile: Option<String>,
    pub bundle_id: String,
    /// Accepted bundle for every target, including a raw directory's bundle of one.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub project: Option<Arc<crate::repository::ProjectBundleSnapshot>>,
    /// Existing project directory used directly by a local or SSH bare target.
    /// Set only for an attached checkout (and, transiently, while a managed
    /// checkout is planned). A managed checkout's path derives from
    /// `managed_worktree`, and a sub-agent's from its environment owner; both
    /// are read through [`State::checkout`]. Records written before that
    /// carry a copy, which is still honored.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub project_directory: Option<PathBuf>,
    /// Git worktree created and owned by Hel for this raw-project session.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub managed_worktree: Option<Box<ManagedWorktree>>,
    /// None preserves automatic selection; false uses the selected directory.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub create_managed_worktree: Option<bool>,
    /// Diff baseline as supplied by the caller (the API's `base`). A raw
    /// managed worktree also starts here; a bundle checkout keeps its selected
    /// remote branch tip. With `checkout`, it applies to the checked-out
    /// repository only, and when absent that repository's base is the
    /// checkout commit. The resolved baseline lands in
    /// `managed_worktree.base_commit` or the clone's `mj.baseCommit`.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub launch_base: Option<String>,
    /// Existing branch to check out in a new isolated workspace (the API's
    /// `branch` without `at`). Never set together with `checkout`, which
    /// carries its own branch.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub launch_branch: Option<String>,
    /// Immutable exact starting selection for one bundle repository, built
    /// from the API's `at` and `branch`. Resume preserves checkpointed work
    /// rather than applying this selection again.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub checkout: Option<Box<crate::remote_git::ExactCheckout>>,
    /// Last verified publication verdict, tied to its checkpoint digest.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub publication: Option<Box<PublicationAssessment>>,
    /// Stored delegation policy. Historical records without a choice use native delegation.
    #[serde(
        default,
        alias = "mjolnir_subagents",
        deserialize_with = "crate::subagent::deserialize_optional_policy"
    )]
    pub subagents: Option<crate::subagent::SubagentPolicy>,
    /// Whether this session may consult an oracle when one is configured.
    /// Records written before the choice existed allow it.
    #[serde(default = "default_oracle_enabled")]
    pub oracle: bool,
    /// This session's own oracle model (`--subagent-oracle`), overriding
    /// `[subagents.oracle]`.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub oracle_choice: Option<Box<crate::config::SubagentChoice>>,
    /// Turn review chosen for this session when it was created. `None`
    /// follows the global `[review]` section.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub review: Option<Box<crate::config::SessionReview>>,
    /// Chosen when the session is created (`mj new --no-project-memory`): the
    /// session starts with no project memory. The worker gets no memory
    /// directory, no memory index in its context and no history tools, the
    /// controller does not stage or synchronize a memory replica, and
    /// sub-agent children inherit the choice. Kept on resume and Move.
    #[serde(default, skip_serializing_if = "is_false")]
    pub no_project_memory: bool,
    /// Exclude this session from GitHub watcher delivery targets.
    /// Sub-agent children inherit this choice; kept on resume and Move.
    // Read legacy saved session JSON; creation requests have no old-name alias.
    #[serde(default, alias = "no_mailbox", skip_serializing_if = "is_false")]
    pub no_github_events: bool,
    /// Withhold GitHub credentials; inherited by children.
    #[serde(default, skip_serializing_if = "std::ops::Not::not")]
    pub no_github_credentials: bool,
    pub target_template_id: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub resource_allocation: Option<SessionResourceAllocation>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub additional_mounts: Vec<AdditionalMount>,
    /// In-container workspace root this session's repositories live under.
    /// `None` is a session whose container predates per-session workspaces and
    /// therefore keeps the shared legacy `/workspace`; every session created
    /// since records `/workspace/<session id>`, so two checkouts of one project
    /// on a host never share an absolute path.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub container_workspace: Option<PathBuf>,
    /// The mbx build cache this session's container runs with, decided once at
    /// provisioning. `None` means the session runs without a build cache;
    /// resume, move, and sub-agent children reuse the recorded value.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub build_cache: Option<SessionBuildCache>,
    pub state: SessionState,
    /// Legacy visibility preference, retained for record compatibility.
    /// Current surfaces do not hide sessions based on this flag.
    #[serde(default, skip_serializing_if = "is_false")]
    pub archived: bool,
    /// The session raises no notifications: no bell, desktop, or push episode.
    /// Its attention and unread state still render normally.
    #[serde(default, skip_serializing_if = "is_false")]
    pub notifications_ignored: bool,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub target: Option<Box<TargetLocator>>,
    /// Connection and worker settings captured when this target was selected.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub target_runtime: Option<Arc<TargetRuntimeSettings>>,
    /// The configured machine this placement runs on, stored beside the
    /// placement (`session_targets.machine_id`) and nowhere else. `None`
    /// means unknown: a row written before machines were recorded whose
    /// template is gone.
    ///
    /// Not serialized: `SessionRecord` is sent to clients, and clients one
    /// release older reject unknown fields, so a new field would break an
    /// attached terminal across a daemon upgrade. A record restored from a
    /// JSON snapshot (a Move's `recovery_session`) therefore saves `None`
    /// until the next daemon load fills the column again where the placement
    /// proves its machine.
    #[serde(skip)]
    pub machine_id: Option<crate::config::MachineId>,
    /// The native conversation this session was in as of its last lifecycle
    /// handoff (adoption, park, repair, Move), not a live copy: while a worker
    /// runs, its relay journal owns the current native session ID, which a
    /// `/clear` or an unused-thread replacement changes without the daemon. A
    /// running session's current post-clear conversation is therefore
    /// recognized only from its next lifecycle handoff, when the row is written
    /// and the store logs the identity it replaced. Readers that must
    /// recognize every conversation a session has been in take the union of
    /// this and the store's conversation log
    /// (`session_native_conversations`).
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub native_session_id: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub acp_session_title: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub session_title_override: Option<String>,
    pub created_at: String,
    pub updated_at: String,
    #[serde(default, alias = "detached_after_event_ordinal")]
    pub viewed_through_event_ordinal: u64,
    /// Unsent chat input carried across a detach, so returning to a session
    /// restores what the user was typing. Empty means no draft.
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub draft_input: String,
    /// Why the last operation on this session failed.
    ///
    /// This is usually a raw controller error chain, which names profile
    /// homes, project paths and SSH hosts, so a public projection publishes it
    /// only for a session that is stopped or failed. The one exception is a
    /// sentence the controller composed for the person; see
    /// [`CLOSE_FAILURE_PREFIX`].
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub last_error: Option<String>,
    /// Database-owned failure occurrence; omitted from portable session formats.
    #[serde(skip)]
    pub failure_generation: u64,
    /// Database-owned dismissal receipt.
    #[serde(skip)]
    pub dismissed_failure: Option<crate::attention::FailureIdentity>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub last_checkpoint_error: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub checkpoint: Option<Box<CheckpointMetadata>>,
    /// Committed mirror publication, loaded from the store and never persisted in session JSON.
    #[serde(skip)]
    pub published_mirror_at_ms: Option<i64>,
    /// Lifecycle generation ownership, loaded from the store for daemon decisions.
    #[serde(skip)]
    pub lifecycle_generation_pinned: bool,
}

impl SessionRecord {
    pub fn has_recovery_copy(&self) -> bool {
        self.checkpoint.is_some() || self.published_mirror_at_ms.is_some()
    }

    /// Time of the newest recovery copy, the published mirror generation or
    /// the legacy archive, whichever is later; Resume selects the same one.
    pub fn latest_recovery_copy_at_ms(&self) -> Option<i64> {
        let archive = self.checkpoint.as_ref().and_then(|checkpoint| {
            chrono::DateTime::parse_from_rfc3339(&checkpoint.created_at)
                .ok()
                .map(|created| created.timestamp_millis())
        });
        self.published_mirror_at_ms.max(archive)
    }
}

#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct HostContainerSize {
    pub cpus: u64,
    pub memory_bytes: u64,
}

/// The capacity committed to containers on one physical host.
///
/// `committed` sums owning container limits, never borrowed sub-agent
/// containers. `remaining` is the admission budget left after the host reserve
/// and those commitments. `complete` is false when an active owner container
/// has no recorded allocation; admission must not mistake that unknown usage
/// for zero.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct HostContainerCapacity {
    pub total: HostContainerSize,
    pub reserved: HostContainerSize,
    pub committed: HostContainerSize,
    pub remaining: HostContainerSize,
    pub complete: bool,
}

pub const BASELINE_CONTAINER_CPUS: u64 = 4;
pub const BASELINE_CONTAINER_MEMORY_BYTES: u64 = 8 * 1024 * 1024 * 1024;
pub const MINIMUM_CONTAINER_CPUS: u64 = 2;
pub const MINIMUM_CONTAINER_MEMORY_BYTES: u64 = 4 * 1024 * 1024 * 1024;
const MINIMUM_HOST_MEMORY_RESERVE_BYTES: u64 = 2 * 1024 * 1024 * 1024;
const GIB_BYTES: u128 = 1024 * 1024 * 1024;

/// Format bytes as GiB rounded down to one decimal place.
///
/// Capacity messages use the same string as their hard limit so a value shown
/// as available is always accepted when entered back.
pub fn floor_gib_tenths(bytes: u64) -> String {
    let tenths = u128::from(bytes) * 10 / GIB_BYTES;
    let fraction = tenths % 10;
    if fraction == 0 {
        (tenths / 10).to_string()
    } else {
        format!("{}.{}", tenths / 10, fraction)
    }
}

/// Reserve one fifth of RAM for the host operating system and other processes.
/// CPU stay fully schedulable; this change sums CPU commitments against the
/// logical core count rather than reserving idle cores.
pub fn reserved_container_capacity(total: HostContainerSize) -> HostContainerSize {
    HostContainerSize {
        cpus: 0,
        memory_bytes: (total.memory_bytes / 5).max(MINIMUM_HOST_MEMORY_RESERVE_BYTES),
    }
}

/// Whether an active session owns a container whose CPU and RAM are charged
/// to its deployment host. A borrowed child runs inside its parent's limit.
pub fn session_owns_container(session: &SessionRecord) -> bool {
    if !session.state.is_active() {
        return false;
    }
    match &session.target {
        Some(target) => target.owns_container(),
        None => matches!(
            session.state,
            SessionState::Provisioning | SessionState::StartupCleanup
        ),
    }
}

/// The creation settings from the applied snapshot, or the legacy request
/// when no snapshot was recorded.
/// A present snapshot is authoritative even when its size is unknown.
pub struct AppliedContainerSettings<'a> {
    pub resource_allocation: Option<&'a SessionResourceAllocation>,
    pub additional_mounts: &'a [AdditionalMount],
}

pub fn applied_container_settings(session: &SessionRecord) -> AppliedContainerSettings<'_> {
    match session
        .target_runtime
        .as_ref()
        .and_then(|runtime| runtime.container_settings.as_ref())
    {
        Some(applied) => AppliedContainerSettings {
            resource_allocation: applied.resource_allocation.as_ref(),
            additional_mounts: &applied.additional_mounts,
        },
        None => AppliedContainerSettings {
            resource_allocation: session.resource_allocation.as_ref(),
            additional_mounts: &session.additional_mounts,
        },
    }
}

/// The size a session's container is charged at, including unknown sizes.
pub fn counted_container_allocation(session: &SessionRecord) -> Option<&SessionResourceAllocation> {
    if session.target.is_none() {
        // Provisioning reserves the next creation, even if a prior snapshot remains.
        session.resource_allocation.as_ref()
    } else {
        applied_container_settings(session).resource_allocation
    }
}

/// Sum the owning container allocations for one physical host.
///
/// A new or resuming owner has no target locator while provisioning, so those
/// states reserve their requested size. Once a target exists, a container
/// child whose locator names a parent is skipped because it already consumes
/// the parent's allocation. Retained allocations account for physical
/// owners that have no typed session record.
pub fn host_container_capacity<'a>(
    total: HostContainerSize,
    memory_is_pool: bool,
    target_ids: &[String],
    sessions: impl IntoIterator<Item = &'a SessionRecord>,
    retained: impl IntoIterator<Item = (&'a str, Option<&'a SessionResourceAllocation>)>,
) -> HostContainerCapacity {
    // A pool set aside at boot is already net of the host's own needs.
    let reserved = if memory_is_pool {
        HostContainerSize {
            cpus: 0,
            memory_bytes: 0,
        }
    } else {
        reserved_container_capacity(total)
    };
    let usable = HostContainerSize {
        cpus: total.cpus.saturating_sub(reserved.cpus),
        memory_bytes: total.memory_bytes.saturating_sub(reserved.memory_bytes),
    };
    let mut committed = HostContainerSize {
        cpus: 0,
        memory_bytes: 0,
    };
    let mut complete = true;
    let active = sessions
        .into_iter()
        .filter(|session| session_owns_container(session))
        .map(|session| {
            (
                session.target_template_id.as_str(),
                counted_container_allocation(session),
            )
        });
    for (target_id, allocation) in active.chain(retained) {
        if !target_ids.iter().any(|id| id == target_id) {
            continue;
        }
        let Some(SessionResourceAllocation::Container { cpus, memory_bytes }) = allocation else {
            complete = false;
            continue;
        };
        committed.cpus = committed.cpus.saturating_add(*cpus);
        committed.memory_bytes = committed.memory_bytes.saturating_add(*memory_bytes);
    }
    if !complete {
        committed = usable;
    }
    HostContainerCapacity {
        total,
        reserved,
        committed,
        remaining: HostContainerSize {
            cpus: usable.cpus.saturating_sub(committed.cpus),
            memory_bytes: usable.memory_bytes.saturating_sub(committed.memory_bytes),
        },
        complete,
    }
}

impl HostContainerCapacity {
    /// Whether admission must refuse this allocation. CPU is always allowed
    /// to overcommit. RAM refuses only where `memory_is_hard_limit` (see
    /// [`crate::config::container_memory_is_hard_limit`]); there an
    /// incomplete budget also refuses, because unknown usage must not count
    /// as zero.
    pub fn refuses(
        &self,
        allocation: &SessionResourceAllocation,
        memory_is_hard_limit: bool,
    ) -> bool {
        let SessionResourceAllocation::Container { memory_bytes, .. } = allocation else {
            return true;
        };
        memory_is_hard_limit && (!self.complete || self.remaining.memory_bytes < *memory_bytes)
    }

    /// Why [`Self::refuses`] refused, for the person.
    pub fn refusal_message(&self, allocation: &SessionResourceAllocation, reason: &str) -> String {
        if !self.complete {
            return "a live container on this host has no recorded RAM size, so Mjolnir cannot work out the RAM left safely".into();
        }
        let requested = match allocation {
            SessionResourceAllocation::Container { memory_bytes, .. } => *memory_bytes,
            _ => 0,
        };
        format!(
            "this session asks for {} GiB of RAM, but this host has {} GiB left after its reserve and live containers. Mjolnir enforces this host's RAM budget because {reason}. Suspend or stop a session on this host, or choose less RAM. Mjolnir does not stop sessions automatically",
            floor_gib_tenths(requested),
            floor_gib_tenths(self.remaining.memory_bytes),
        )
    }

    /// The one-sentence warning a launch surface shows when this allocation
    /// asks for more RAM than is left, or `None` when it fits. CPU never
    /// warns: it is shared by design and always overcommits. An incomplete
    /// budget has nothing left, so it warns that the RAM left is unknown;
    /// a surface that already says so itself skips it.
    pub fn overcommit_warning(&self, allocation: &SessionResourceAllocation) -> Option<String> {
        let SessionResourceAllocation::Container { memory_bytes, .. } = allocation else {
            return None;
        };
        if self.remaining.memory_bytes >= *memory_bytes {
            return None;
        }
        Some(if self.complete {
            format!(
                "Asks for more RAM than the {} GiB left on this host; it will still start.",
                floor_gib_tenths(self.remaining.memory_bytes)
            )
        } else {
            "A live container on this host has no recorded size, so the RAM left is unknown; it will still start."
                .into()
        })
    }
}

/// Clamp a container size to a host reading, preserving the TUI's minimum of
/// one CPU and one byte when a host reports zero totals.
pub fn clamp_container_size(
    size: HostContainerSize,
    limits: Option<HostContainerSize>,
) -> HostContainerSize {
    let Some(limits) = limits else {
        return HostContainerSize {
            cpus: size.cpus.max(1),
            memory_bytes: size.memory_bytes.max(1),
        };
    };
    HostContainerSize {
        cpus: size.cpus.min(limits.cpus.max(1)),
        memory_bytes: size.memory_bytes.min(limits.memory_bytes.max(1)),
    }
}

/// Select the remembered host size, the target's configured size, or the
/// baseline of 4 CPUs / 8 GiB. Clamp to the latest host totals when available.
pub fn resolve_default_container_size(
    template_default: Option<HostContainerSize>,
    remembered: Option<HostContainerSize>,
    limits: Option<HostContainerSize>,
) -> HostContainerSize {
    clamp_container_size(
        remembered
            .or(template_default)
            .unwrap_or(HostContainerSize {
                cpus: BASELINE_CONTAINER_CPUS,
                memory_bytes: BASELINE_CONTAINER_MEMORY_BYTES,
            }),
        limits,
    )
}

fn default_session_workspace_id() -> String {
    crate::workspace::DEFAULT_WORKSPACE_ID.to_owned()
}

fn default_oracle_enabled() -> bool {
    true
}

/// What a session's creator is told when an explicit request for the oracle
/// could not be honored.
pub const ORACLE_UNAVAILABLE_NOTICE: &str = "Oracle is off for this session: no oracle model is configured; set [subagents.oracle] or pass --subagent-oracle.";

/// How a failed close's reason begins in [`SessionRecord::last_error`].
///
/// A close that fails is non-destructive: the session goes back to the state
/// it was running in. Its reason therefore has to be published for a live
/// session, which the raw error chains in the same field never are. The
/// controller composes a sentence for the person and tags it with this prefix,
/// and the projection reads the tag to tell the two apart. Written in one
/// place and read in one place, so the tag cannot drift.
pub const DESTRUCTION_FAILURE_PREFIX: &str = "the destruction did not finish";

pub const CLOSE_FAILURE_PREFIX: &str = "the suspension did not finish";

pub const RESTART_FAILURE_PREFIX: &str = "Restart failed";

pub const MOVE_FAILURE_PREFIX: &str = "the move did not finish";

pub const CONTAINER_UPGRADE_FAILURE_PREFIX: &str =
    "the container upgrade did not finish; its environment and recovery intent were retained";

/// Recognize safe lifecycle outcomes, including records saved before the rename.
pub fn is_public_lifecycle_error(error: &str) -> bool {
    error.starts_with(CLOSE_FAILURE_PREFIX)
        || error.starts_with(RESTART_FAILURE_PREFIX)
        || error.starts_with(MOVE_FAILURE_PREFIX)
        || error.starts_with(CONTAINER_UPGRADE_FAILURE_PREFIX)
        || error.starts_with(DESTRUCTION_FAILURE_PREFIX)
        || error.starts_with("the close did not finish")
}

/// How a target is named beside a session, wherever a surface shows one.
///
/// A bare target (`local-bare`, `ssh-bare`) opens a project directory directly,
/// so the target alone does not say what the session was working on and the
/// project's own folder name is appended. Every other kind names a provisioned
/// environment that already identifies itself, so the target id stands alone.
/// A target id the configuration no longer holds is shown verbatim, because its
/// kind is no longer known.
///
/// Shared so the live session summary and the Resume dialog's archived rows
/// cannot drift apart: [`SessionRecord::project_target`] calls this, and so
/// does the archived row built from the SessionWiki index.
#[must_use]
pub fn target_label(config: &Config, target_id: &str, project: Option<&Path>) -> String {
    if !matches!(
        config.targets.get(target_id),
        Some(TargetTemplate::LocalBare | TargetTemplate::SshBare { .. })
    ) {
        return target_id.to_owned();
    }
    project.and_then(Path::file_name).map_or_else(
        || target_id.to_owned(),
        |directory| format!("{target_id}/{}", directory.to_string_lossy()),
    )
}

/// A session's starting selection in the terms the API and CLI use.
#[derive(Debug, Clone, Default, PartialEq, Eq)]
pub struct StartSelection {
    /// Commit the workspace started checked out at.
    pub at: Option<String>,
    /// Branch created at `at`, or the existing branch checked out without it.
    pub branch: Option<String>,
    /// Diff base; `at` unless the caller named another.
    pub base: Option<String>,
    /// The workspace started with `at`, `base` and their ancestors only.
    pub no_later_history: bool,
}

impl SessionRecord {
    /// Whether this session's harness runs without approvals on its recorded
    /// target (a container, or `permissions = "yolo"`).
    pub fn is_yolo_target(&self, config: &Config) -> bool {
        self.target_runtime_settings(config)
            .is_ok_and(|settings| settings.is_yolo())
    }

    /// The oracle choices this session may consult: empty when its Oracle
    /// choice is off, else its own override or the global oracle choices.
    pub fn effective_oracle<'a>(
        &'a self,
        subagents: &'a crate::config::SubagentConfig,
    ) -> &'a [crate::config::SubagentChoice] {
        if !self.oracle {
            return &[];
        }
        if let Some(choice) = self
            .oracle_choice
            .as_deref()
            .filter(|choice| !choice.model.trim().is_empty())
        {
            std::slice::from_ref(choice)
        } else {
            subagents.choices(crate::subagent::SubagentTaskType::Oracle)
        }
    }
    /// A completed close has no failure left to report. A stopped record
    /// retaining an error is a failed resume and still needs reconciliation.
    pub fn is_cleanly_stopped(&self) -> bool {
        self.state == SessionState::Stopped && self.last_error.is_none()
    }

    /// Why review cannot run for this session, when it cannot: its folder
    /// has no Git commits for review to find changes in.
    #[must_use]
    pub fn review_unavailable(&self) -> Option<&'static str> {
        self.project
            .as_ref()
            .is_some_and(|project| project.primary_is_plain_directory())
            .then_some(crate::review::settings::PLAIN_DIRECTORY_REVIEW_OFF)
    }

    /// Checkout shape recorded by this session, before State applies any
    /// sub-agent borrowing relationship. Call [`State::checkout`] whenever
    /// State is available so a child resolves to its parent's owner.
    #[must_use]
    pub fn checkout(&self) -> Checkout<'_> {
        derive_record_checkout(self)
    }

    /// The starting selection this record stores, as `at`, `branch` and
    /// `base`. The record keeps the older field layout, so this is the one
    /// place that maps it to the public names.
    pub fn start_selection(&self) -> StartSelection {
        let at = self
            .checkout
            .as_ref()
            .map(|checkout| checkout.commit.clone());
        StartSelection {
            branch: self
                .checkout
                .as_ref()
                .and_then(|checkout| checkout.branch.clone())
                .or_else(|| self.launch_branch.clone()),
            base: self.launch_base.clone().or_else(|| at.clone()),
            at,
            no_later_history: self
                .checkout
                .as_ref()
                .is_some_and(|checkout| checkout.no_later_history),
        }
    }

    /// Cached verdict for an independent clone. Active checkouts are unknown
    /// until a new checkpoint binds an assessment to their exact contents.
    pub fn publication_state(&self) -> Option<PublicationState> {
        self.publication_state_in(&self.checkout())
    }

    /// [`Self::publication_state`] for the checkout `State` resolved for this
    /// session, which is a borrowed one for a sub-agent: it owns no checkout
    /// to publish.
    pub fn publication_state_in(&self, checkout: &Checkout<'_>) -> Option<PublicationState> {
        let independent_clone = match checkout {
            Checkout::ManagedWorktree { worktree, .. } => {
                worktree.kind == ManagedCheckoutKind::Clone
            }
            Checkout::ManagedWorkspace => true,
            Checkout::Attached { .. } | Checkout::Borrowed { .. } => false,
        };
        if !independent_clone {
            return None;
        }
        if self.state.is_active() {
            return Some(PublicationState::Unknown);
        }
        Some(
            self.checkpoint
                .as_ref()
                .zip(self.publication.as_ref())
                .filter(|(checkpoint, assessment)| {
                    assessment.checkpoint_sha256 == checkpoint.sha256
                })
                .map_or(PublicationState::Unknown, |(_, assessment)| {
                    if assessment.dirty || assessment.stashed {
                        PublicationState::Unpublished
                    } else {
                        assessment.state
                    }
                }),
        )
    }

    /// How this session's harness realizes its target's execution policy:
    /// the policy recorded when its target was selected, so a later change
    /// to the target template does not move it, and the profile's approval
    /// choices (Muse auto-review, Claude permission mode). `None` when the
    /// policy cannot be resolved or the harness keeps its own configuration.
    pub fn execution_enforcement(
        &self,
        config: &Config,
    ) -> Option<crate::config::ExecutionEnforcement> {
        let policy = self.target_runtime_settings(config).ok()?.execution_policy;
        let choices = config
            .profiles
            .get(&self.last_profile)
            .map(|profile| config.profile_approval_choices(profile))
            .unwrap_or_else(|| crate::config::ApprovalChoices {
                mjolnir_guardian: config.guardian.enabled,
                ..Default::default()
            });
        self.harness_kind
            .resolve_execution_enforcement(policy, choices)
    }

    /// The target access settings this session's commands use: the ones
    /// recorded when its target was selected, with the machine's current ssh
    /// options while they still reach the same host, user, and port, or the
    /// configured target's when nothing was recorded.
    pub fn target_runtime_settings<'a>(
        &'a self,
        config: &Config,
    ) -> Result<Cow<'a, TargetRuntimeSettings>> {
        target_runtime_settings_for(
            &self.id,
            &self.target_template_id,
            self.machine_id.as_ref(),
            self.target.as_deref(),
            self.target_runtime.as_deref(),
            config,
        )
    }

    /// The recorded failure that is safe to publish whatever state this
    /// session is in, because the controller wrote it for the person rather
    /// than copying an error chain into it.
    #[must_use]
    pub fn public_error(&self) -> Option<&str> {
        self.last_error
            .as_deref()
            .filter(|error| is_public_lifecycle_error(error))
    }

    /// Configuration drift belongs to this session, not the entire controller.
    /// The diagnostic contains only public identifiers, so both UIs can show it.
    pub fn configuration_issue(&self, config: &Config) -> Option<String> {
        self.configuration_issue_in(&self.checkout(), config)
    }

    /// [`Self::configuration_issue`] for the checkout `State` resolved for
    /// this session. A sub-agent borrows its owner's checkout, which the
    /// record alone cannot name.
    pub fn configuration_issue_in(
        &self,
        checkout: &Checkout<'_>,
        config: &Config,
    ) -> Option<String> {
        if !self.state.is_active() {
            return None;
        }
        let mut issues = Vec::new();
        match config.profiles.get(&self.last_profile) {
            None => issues.push(format!("missing profile {:?}", self.last_profile)),
            Some(profile) if profile.kind != self.harness_kind => issues.push(format!(
                "expects {:?}, but profile {:?} is {:?}",
                self.harness_kind, self.last_profile, profile.kind
            )),
            Some(_) => {}
        }
        if checkout.project_directory().is_none() && self.project_bundle(config).is_none() {
            issues.push(format!("missing bundle {:?}", self.bundle_id));
        }
        if self.target_runtime.is_none() && !config.targets.contains_key(&self.target_template_id) {
            issues.push(format!(
                "missing target template {:?}",
                self.target_template_id
            ));
        }
        (!issues.is_empty()).then(|| format!(
            "Session {:?} needs configuration repair: {}. Restore these entries in config.toml, then retry. Use Detect profiles and Detect runtimes in Settings to rediscover installed agents and runtimes.",
            self.id, issues.join("; ")
        ))
    }

    pub fn validate_configuration(&self, config: &Config) -> Result<()> {
        self.validate_configuration_in(&self.checkout(), config)
    }

    pub fn validate_configuration_in(
        &self,
        checkout: &Checkout<'_>,
        config: &Config,
    ) -> Result<()> {
        if let Some(issue) = self.configuration_issue_in(checkout, config) {
            return Err(crate::refusal::Refusal::precondition(issue).into());
        }
        Ok(())
    }

    /// The name a listing shows: a name a person or the harness gave, else the
    /// title the session was created with, else its id. A session nobody
    /// named would otherwise be named by its id, which every listing already
    /// prints beside it; the title it was created with says more (launch
    /// findings F-12 and R2-8). A name a person typed beats one the harness
    /// generated. Every place that names a session uses this, or
    /// [`listed_session_title`] where only the stored columns are at hand.
    pub fn listed_title(&self) -> &str {
        listed_session_title(
            &self.id,
            &self.title,
            self.session_title_override.as_deref(),
            self.acp_session_title.as_deref(),
        )
    }

    /// The manual name, harness title, or first-prompt provisional title, as
    /// opposed to the creation title. A manual name comes first. A rename
    /// prompt starts from this; everything that only needs the name uses
    /// [`Self::listed_title`].
    pub fn given_name(&self) -> Option<&str> {
        self.session_title_override
            .as_deref()
            .or(self.acp_session_title.as_deref())
    }

    /// Whether this session has a manual name, harness title, or first-prompt
    /// provisional title. Modes that number unnamed sessions use this.
    pub fn has_given_name(&self) -> bool {
        self.given_name().is_some()
    }

    /// Whether the session has no name but its id: the list would print the
    /// id twice, so callers fall back to a description or the short id.
    pub fn is_named_by_id(&self) -> bool {
        self.listed_title() == self.id
    }

    /// The listed title as one bounded line, for text that goes to an agent or
    /// into a message header: whitespace folds onto one line and a long title
    /// is cut with an ellipsis. See [`bounded_one_line`].
    pub fn message_name(&self) -> String {
        bounded_one_line(self.listed_title(), MESSAGE_NAME_CHARS)
    }

    /// Project this session works in, as the session list and the chat header
    /// both name it: the source repository of a managed worktree, else the
    /// project directory, else the bundle's primary repository, else the
    /// bundle id.
    pub fn project_name(&self, config: &Config) -> String {
        if let Some(project) = &self.project {
            return project.name();
        }
        match self.checkout().effective() {
            Checkout::ManagedWorktree { worktree, .. } => path_leaf(&worktree.source_repository),
            Checkout::Attached { path } => path_leaf(path),
            Checkout::ManagedWorkspace => self.bundle_source_name(config),
            Checkout::Borrowed { .. } => unreachable!("effective checkout resolves borrowing"),
        }
    }

    /// Target label used by the live session summary. Bare targets identify
    /// the project directory they open directly; workspace targets already
    /// identify the provisioned environment on their own.
    pub fn project_target(&self, config: &Config, target_id: &str) -> String {
        let checkout = self.checkout();
        let project = match checkout.effective() {
            Checkout::ManagedWorktree { worktree, .. } => {
                Some(worktree.source_project_directory.as_path())
            }
            Checkout::Attached { path } => Some(path),
            Checkout::ManagedWorkspace => None,
            Checkout::Borrowed { .. } => unreachable!("effective checkout resolves borrowing"),
        };
        target_label(config, target_id, project)
    }

    /// Stable source identity used to group sessions. Managed worktrees point
    /// back at their source repository, raw sessions use their project
    /// directory until their Git origin is resolved, and bundle sessions use
    /// their complete canonical repository set when configured.
    pub fn project_source(&self, config: &Config) -> ProjectSourceIdentity {
        if let Some(project) = &self.project {
            return ProjectSourceIdentity {
                key: project
                    .source_key()
                    .expect("accepted project has complete identities"),
                short: project.name(),
                full: project
                    .identities
                    .values()
                    .map(crate::repository::RepositoryIdentity::key)
                    .collect::<Vec<_>>()
                    .join(" + "),
            };
        }
        match self.checkout().effective() {
            Checkout::ManagedWorktree { worktree, .. } => {
                ProjectSourceIdentity::path(&worktree.source_repository, None)
            }
            Checkout::Attached { path } => {
                let remote = match self.target.as_deref() {
                    Some(
                        TargetLocator::SshBare { host, .. }
                        | TargetLocator::SshHostBare { host, .. },
                    ) => Some(host.as_str()),
                    _ => None,
                };
                ProjectSourceIdentity::path(path, remote)
            }
            Checkout::ManagedWorkspace => {
                self.bundle_source_identity(config)
                    .unwrap_or_else(|| ProjectSourceIdentity {
                        key: format!("bundle:{}", self.bundle_id),
                        short: path_leaf(Path::new(&self.bundle_id)),
                        full: self.bundle_id.clone(),
                    })
            }
            Checkout::Borrowed { .. } => unreachable!("effective checkout resolves borrowing"),
        }
    }

    /// Resolve the display name shared by session headings, chat headers, and
    /// resume details for a bundle-backed session.
    fn bundle_source_name(&self, config: &Config) -> String {
        self.bundle_source_identity(config)
            .map(|source| source.short)
            .unwrap_or_else(|| path_leaf(Path::new(&self.bundle_id)))
    }

    /// Resolve the canonical identity of every repository in a bundle for
    /// grouping and display naming.
    fn bundle_source_identity(&self, config: &Config) -> Option<ProjectSourceIdentity> {
        let bundle = self.project_bundle(config)?;
        let sources = bundle
            .repositories
            .iter()
            .map(repository_source_identity)
            .collect::<Option<Vec<_>>>()?;
        ProjectSourceIdentity::bundle(sources)
    }

    /// The accepted definition survives saved-project merges and config edits.
    pub fn project_bundle<'a>(
        &'a self,
        config: &'a Config,
    ) -> Option<&'a crate::config::ProjectBundle> {
        self.project
            .as_ref()
            .map(|project| &project.bundle)
            .or_else(|| config.bundles.get(&self.bundle_id))
    }

    /// Orders two sessions the way the session list's sequence view does:
    /// oldest first by creation time, with the id as a stable tiebreak. A
    /// session whose timestamp does not parse sorts last.
    pub fn compare_by_creation(&self, other: &Self) -> std::cmp::Ordering {
        self.creation_order_key().cmp(&other.creation_order_key())
    }

    /// Parse once per session when used with `sort_by_cached_key`.
    pub fn creation_order_key(&self) -> (bool, Option<i64>, &str) {
        let timestamp = created_at_seconds(&self.created_at);
        (timestamp.is_none(), timestamp, &self.id)
    }

    fn validate(&self, map_id: &str) -> Result<()> {
        validate_id("session", &self.id)?;
        if self.id != map_id {
            bail!(
                "session map key {map_id:?} does not match record id {:?}",
                self.id
            );
        }
        if let Some(project) = &self.project {
            project.key()?;
        }
        validate_id("workspace", &self.workspace_id)?;
        validate_id("profile", &self.last_profile)?;
        validate_id("bundle", &self.bundle_id)?;
        let host_os = self
            .target_runtime
            .as_deref()
            .map(TargetRuntimeSettings::host_os)
            .unwrap_or_default();
        if let Some(project_directory) = &self.project_directory
            && (!(if host_os.is_windows() {
                crate::target_path::is_windows_absolute(project_directory)
            } else {
                crate::target_path::is_absolute_on_host_or_target(project_directory)
            }) || crate::target_path::has_parent_dir_for_ssh(host_os, project_directory)
                || project_directory
                    .components()
                    .any(|part| part == Component::ParentDir))
        {
            bail!("session {:?} has an unsafe project directory", self.id);
        }
        if let Some(managed_worktree) = &self.managed_worktree {
            managed_worktree.validate(&self.id, self.project_directory.as_deref())?;
        }
        validate_id("target template", &self.target_template_id)?;
        if let Some(allocation) = &self.resource_allocation {
            allocation.validate()?;
        }
        validate_additional_mounts(&self.additional_mounts)?;
        if self.title.trim().is_empty() {
            bail!("session {:?} has an empty title", self.id);
        }
        if self
            .acp_session_title
            .as_ref()
            .is_some_and(|title| title.trim().is_empty())
            || self
                .session_title_override
                .as_ref()
                .is_some_and(|title| title.trim().is_empty())
        {
            bail!("session {:?} has an empty display title", self.id);
        }
        if self.created_at.trim().is_empty() || self.updated_at.trim().is_empty() {
            bail!("session {:?} has an empty timestamp", self.id);
        }
        if let Some(target) = &self.target {
            target.validate(&self.id, host_os)?;
        }
        if let Some(checkpoint) = &self.checkpoint {
            checkpoint.validate()?;
        }
        Ok(())
    }
}

fn repository_source_identity(repository: &ProjectRepository) -> Option<ProjectSourceIdentity> {
    repository
        .github
        .as_deref()
        .and_then(|source| {
            ProjectSourceIdentity::git_remote(source, crate::remote_git::Shorthand::Allowed)
        })
        .or_else(|| {
            repository
                .local
                .as_deref()
                .map(|path| ProjectSourceIdentity::path(path, None))
        })
}

#[derive(Debug, Clone, PartialEq, Eq, PartialOrd, Ord, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct ProjectSourceIdentity {
    pub key: String,
    pub short: String,
    pub full: String,
}

impl ProjectSourceIdentity {
    /// Combine repository identities into one stable bundle identity.
    pub fn bundle(mut sources: Vec<Self>) -> Option<Self> {
        if sources.is_empty() {
            return None;
        }
        sources.sort_by(|left, right| {
            left.key
                .cmp(&right.key)
                .then_with(|| left.full.cmp(&right.full))
                .then_with(|| left.short.cmp(&right.short))
        });
        sources.dedup_by(|left, right| left.key == right.key);
        if sources.len() == 1 {
            return sources.pop();
        }
        let keys = sources
            .iter()
            .map(|source| source.key.clone())
            .collect::<Vec<_>>();
        let key = serde_json::to_string(&keys).ok()?;
        Some(Self {
            key: format!("bundle:{key}"),
            short: sources
                .iter()
                .map(|source| source.short.as_str())
                .collect::<Vec<_>>()
                .join(" + "),
            full: sources
                .iter()
                .map(|source| source.full.as_str())
                .collect::<Vec<_>>()
                .join(" + "),
        })
    }

    /// Canonicalizes a Git remote so raw checkouts group as the same project
    /// even when their worktree paths differ. `shorthand` says whether a bare
    /// `owner/repository` is GitHub; text read from `git config` must not
    /// allow it, because there it is a relative path.
    pub fn git_remote(source: &str, shorthand: crate::remote_git::Shorthand) -> Option<Self> {
        let identity = crate::repository::RepositoryIdentity::from_remote_with(source, shorthand)?;
        let full = crate::repository::RepositoryIdentity::remote_label_with(source, shorthand)?;
        Some(Self {
            key: identity.key(),
            short: full.rsplit(['/', ':']).next()?.to_owned(),
            full,
        })
    }

    /// Build a local-root identity, qualified by host for remote directories.
    /// The directory is the session target's, so its text is POSIX.
    pub fn path(path: &Path, remote: Option<&str>) -> Self {
        let normalized = path.components().collect::<PathBuf>();
        let path_text = crate::target_path::text(&normalized);
        let full = remote.map_or_else(|| path_text.clone(), |host| format!("{host}:{path_text}"));
        let key = remote.map_or_else(
            || format!("path:{path_text}"),
            |host| format!("path:{}:{path_text}", host.to_lowercase()),
        );
        Self {
            key,
            short: path_leaf(path),
            full,
        }
    }
}

/// Last component of a path, falling back to the whole path when it has none.
fn path_leaf(path: &Path) -> String {
    path.file_name()
        .unwrap_or(path.as_os_str())
        .to_string_lossy()
        .into_owned()
}

fn created_at_seconds(timestamp: &str) -> Option<i64> {
    chrono::DateTime::parse_from_rfc3339(timestamp)
        .ok()
        .map(|timestamp| timestamp.timestamp())
}

/// Durable operator availability. Revisions order control writes across connections.
#[derive(Debug, Clone, Copy, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct OperatorPresence {
    pub away: bool,
    pub revision: u64,
}

/// The remembered choices a new session starts from. The runtime feed flattens
/// this into its metadata and [`State`] holds the same fields; every copy
/// between them goes through [`State::launch_preferences`] and
/// [`State::apply_launch_preferences`], whose exhaustive destructuring makes a
/// new preference a compile error until each side carries it.
#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
pub struct LaunchPreferences {
    #[serde(
        default,
        alias = "last_subagent_policy",
        deserialize_with = "crate::subagent::deserialize_policy_map"
    )]
    pub last_subagent_policies: BTreeMap<String, crate::subagent::SubagentPolicy>,
    /// Oracle choices keyed by provider, with legacy profile keys.
    #[serde(default, skip_serializing_if = "BTreeMap::is_empty")]
    pub last_oracle_choices: BTreeMap<String, bool>,
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct State {
    #[serde(default)]
    pub operator_presence: OperatorPresence,
    #[serde(
        default,
        alias = "last_subagent_policy",
        deserialize_with = "crate::subagent::deserialize_policy_map"
    )]
    pub last_subagent_policies: BTreeMap<String, crate::subagent::SubagentPolicy>,
    /// Oracle choices keyed by provider, with legacy profile keys.
    #[serde(default, skip_serializing_if = "BTreeMap::is_empty")]
    pub last_oracle_choices: BTreeMap<String, bool>,
    pub version: u32,
    #[serde(default, skip_serializing_if = "SnapshotMap::is_empty")]
    pub sessions: SnapshotMap<String, SessionRecord>,
    #[serde(default, skip_serializing_if = "SnapshotMap::is_empty")]
    pub close_kinds: SnapshotMap<String, move_machine::CloseKind>,
    /// Physical workspace owners, projected from the environment ledger.
    #[serde(default, skip_serializing_if = "SnapshotMap::is_empty")]
    pub environment_owners: SnapshotMap<String, String>,
    /// Child sessions keyed by their session id. The relationship lives in
    /// controller state so every control surface sees the same session family.
    #[serde(default, skip_serializing_if = "SnapshotMap::is_empty")]
    pub subagents: SnapshotMap<String, SubagentMetadata>,
    /// Recently used source directories, keyed by `local` or SSH host name.
    #[serde(default, skip_serializing_if = "SnapshotMap::is_empty")]
    pub mount_history: SnapshotMap<String, Vec<PathBuf>>,
    /// Most recently launched container size on each physical target host.
    #[serde(default, skip_serializing_if = "SnapshotMap::is_empty")]
    pub container_sizes: SnapshotMap<String, HostContainerSize>,
}

impl Default for State {
    fn default() -> Self {
        Self {
            version: STATE_VERSION,
            operator_presence: OperatorPresence::default(),
            last_subagent_policies: Default::default(),
            last_oracle_choices: Default::default(),
            sessions: SnapshotMap::new(),
            close_kinds: SnapshotMap::new(),
            environment_owners: SnapshotMap::new(),
            subagents: SnapshotMap::new(),
            mount_history: SnapshotMap::new(),
            container_sizes: SnapshotMap::new(),
        }
    }
}

impl State {
    /// The remembered choice for a profile, falling back to the legacy global
    /// choice and then the default when that profile has no saved choice.
    pub fn last_subagent_policy_for(&self, profile_id: &str) -> crate::subagent::SubagentPolicy {
        self.remembered_subagent_policy_for(profile_id, None)
            .unwrap_or_default()
    }

    /// A saved provider choice, then a legacy profile or global choice.
    pub fn remembered_subagent_policy_for(
        &self,
        profile_id: &str,
        provider_key: Option<&str>,
    ) -> Option<crate::subagent::SubagentPolicy> {
        provider_key
            .and_then(|key| self.last_subagent_policies.get(key))
            .or_else(|| self.last_subagent_policies.get(profile_id))
            .or_else(|| self.last_subagent_policies.get(""))
            .cloned()
    }
    /// The remembered launch choices, as the runtime feed carries them.
    pub fn launch_preferences(&self) -> LaunchPreferences {
        let Self {
            last_subagent_policies,
            last_oracle_choices,
            ..
        } = self;
        LaunchPreferences {
            last_subagent_policies: last_subagent_policies.clone(),
            last_oracle_choices: last_oracle_choices.clone(),
        }
    }

    /// Replaces the remembered launch choices with the feed's. Returns whether
    /// anything changed.
    pub fn apply_launch_preferences(&mut self, preferences: LaunchPreferences) -> bool {
        let LaunchPreferences {
            last_subagent_policies,
            last_oracle_choices,
        } = preferences;
        let changed = self.last_subagent_policies != last_subagent_policies
            || self.last_oracle_choices != last_oracle_choices;
        if changed {
            self.last_subagent_policies = last_subagent_policies;
            self.last_oracle_choices = last_oracle_choices;
        }
        changed
    }

    /// A saved provider Oracle choice, then a legacy profile choice.
    pub fn remembered_oracle_choice_for(
        &self,
        profile_id: &str,
        provider_key: Option<&str>,
    ) -> Option<bool> {
        provider_key
            .and_then(|key| self.last_oracle_choices.get(key))
            .or_else(|| self.last_oracle_choices.get(profile_id))
            .copied()
    }
    /// Ordinary workers share the review choice of their environment owner.
    /// Oracles and reviewers retain the choice on their own record.
    fn review_owner(
        &self,
        session_id: &str,
    ) -> std::result::Result<Option<&SessionRecord>, String> {
        let Some(session) = self.sessions.get(session_id) else {
            return Ok(None);
        };
        if self
            .subagents
            .get(session_id)
            .is_some_and(|relation| relation.kind != crate::subagent::SubagentKind::Worker)
        {
            return Ok(Some(session));
        }
        let owner_id = self
            .environment_owner_id(session_id)
            .ok_or_else(|| session_id.to_owned())?;
        self.sessions
            .get(owner_id)
            .map(Some)
            .ok_or_else(|| owner_id.to_owned())
    }

    /// The stored review choice that governs `session_id`, through
    /// `review_owner`. Reviewer selection asks this for a Legacy override;
    /// everything that needs the resulting configuration asks
    /// `effective_review_config`.
    pub fn effective_review(
        &self,
        session_id: &str,
    ) -> std::result::Result<Option<&crate::config::SessionReview>, String> {
        Ok(self
            .review_owner(session_id)?
            .and_then(|s| s.review.as_ref())
            .map(|v| &**v))
    }

    /// The review configuration that governs `session_id`: the given global
    /// `[review]` under the stored choice, then Mjolnir's automatic rules
    /// (see `review::settings::automatic_review_off`), which are evaluated
    /// here on every call and never stored. Missing environment ownership reviews as Off. Launch (which offers the review tools), the
    /// review host, child review requests, delegation completion and the
    /// viewer all read the effective review through this one rule.
    pub fn effective_review_config(
        &self,
        review: &crate::config::ReviewConfig,
        session_id: &str,
    ) -> crate::config::ReviewConfig {
        let Ok(owner) = self.review_owner(session_id) else {
            return review.for_session(Some(&crate::config::SessionReview::Off));
        };
        let plain = owner
            .and_then(|s| s.project.as_deref())
            .is_some_and(|project| project.primary_is_plain_directory());
        crate::review::settings::effective_review_config(
            review,
            owner.and_then(|s| s.review.as_deref()),
            plain,
        )
    }
}

/// The effective code checkout for one session, including who owns it.
///
/// These variants are derived from the durable session record and the
/// environment ledger. They are not serialized. In particular,
/// the creation-time `create_managed_worktree` choice is not evidence of
/// current checkout ownership.
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum Checkout<'a> {
    /// A user-selected raw directory. Mjolnir never creates or removes it.
    Attached { path: &'a Path },
    /// A raw project worktree or clone created and retired by Mjolnir.
    ///
    /// `project_directory` is derived from the descriptor
    /// ([`ManagedWorktree::checkout_directory`]); a record's own copy, which
    /// older versions stored, is borrowed when present. It can be below
    /// `worktree_root` when the project is a subdirectory of its repository,
    /// and is absent only for a descriptor that fails validation.
    ManagedWorktree {
        worktree: &'a ManagedWorktree,
        project_directory: Option<Cow<'a, Path>>,
    },
    /// A bundle workspace cloned on the target and retired with its target.
    /// Its target path is platform-specific and is derived by provisioning.
    ManagedWorkspace,
    /// A child session uses the parent's checkout and never owns its lifetime.
    Borrowed {
        owner: &'a SessionRecord,
        checkout: Box<Checkout<'a>>,
    },
}

/// The only conversion from persisted checkout fields to an ownership kind.
fn derive_record_checkout(session: &SessionRecord) -> Checkout<'_> {
    if let Some(worktree) = &session.managed_worktree {
        return Checkout::ManagedWorktree {
            worktree,
            project_directory: match session.project_directory.as_deref() {
                Some(stored) => Some(Cow::Borrowed(stored)),
                None => worktree.checkout_directory().map(Cow::Owned),
            },
        };
    }
    if let Some(path) = session.project_directory.as_deref() {
        return Checkout::Attached { path };
    }
    Checkout::ManagedWorkspace
}

impl<'a> Checkout<'a> {
    /// The managed worktree owned by this session, if any. A borrowed child
    /// intentionally gets `None` even when its owner uses a managed checkout.
    #[must_use]
    pub fn managed_worktree(&self) -> Option<&'a ManagedWorktree> {
        match self {
            Self::ManagedWorktree { worktree, .. } => Some(*worktree),
            Self::Attached { .. } | Self::ManagedWorkspace | Self::Borrowed { .. } => None,
        }
    }

    /// Resolve a borrowed checkout to the value that describes its location.
    /// The outer [`Checkout::Borrowed`] variant still controls cleanup: a
    /// child must never retire the managed checkout it borrows.
    #[must_use]
    pub fn effective(&self) -> Checkout<'a> {
        match self {
            Self::Borrowed { checkout, .. } => checkout.effective(),
            checkout => checkout.clone(),
        }
    }

    /// The record that owns a borrowed checkout. `None` for a checkout the
    /// session owns itself.
    #[must_use]
    pub fn owner(&self) -> Option<&'a SessionRecord> {
        match self {
            Self::Borrowed { owner, .. } => Some(*owner),
            Self::Attached { .. } | Self::ManagedWorktree { .. } | Self::ManagedWorkspace => None,
        }
    }

    /// The concrete repository directory when the record stores one.
    /// Bundle workspace paths are target-specific and are not in the record.
    #[must_use]
    pub fn project_directory(&self) -> Option<Cow<'a, Path>> {
        match self {
            Self::Attached { path } => Some(Cow::Borrowed(*path)),
            Self::ManagedWorktree {
                project_directory, ..
            } => project_directory.clone(),
            Self::ManagedWorkspace => None,
            Self::Borrowed { checkout, .. } => checkout.project_directory(),
        }
    }
}

/// Whether a terminal dashboard follows `record` live through the runtime
/// feed. Stopped is the one settled state that accumulates, so a stopped
/// session is left to the resume dialog unless something still holds it:
/// a lifecycle operation or move in flight (`in_operation`), or a live
/// parent whose Sub-agents view shows it (`parent_live`). Lost and
/// data-loss sessions stay live: they are unsettled failures that need
/// attention.
pub fn session_is_live(record: &SessionRecord, in_operation: bool, parent_live: bool) -> bool {
    record.state != SessionState::Stopped || in_operation || parent_live
}

/// Every session [`session_is_live`] keeps, given the ids that have an
/// operation in flight. A stopped sub-agent follows its parent, so
/// membership settles parent before child.
pub fn live_session_ids(
    sessions: &SnapshotMap<String, SessionRecord>,
    subagents: &SnapshotMap<String, SubagentMetadata>,
    operations: &BTreeSet<String>,
) -> BTreeSet<String> {
    let mut live = sessions
        .iter()
        .filter(|(id, record)| session_is_live(record, operations.contains(*id), false))
        .map(|(id, _)| id.clone())
        .collect::<BTreeSet<_>>();
    loop {
        let joined = subagents
            .iter()
            .filter(|(child, relation)| {
                !live.contains(*child)
                    && sessions.contains_key(*child)
                    && live.contains(&relation.parent_session_id)
            })
            .map(|(child, _)| child.clone())
            .collect::<Vec<_>>();
        if joined.is_empty() {
            return live;
        }
        live.extend(joined);
    }
}

impl State {
    /// The ledger owner ID may outlive the owner's session record.
    pub fn environment_owner_id(&self, session_id: &str) -> Option<&str> {
        if crate::native_agent::is_view_id(session_id) || !self.sessions.contains_key(session_id) {
            return None;
        }
        self.environment_owners.get(session_id).map(String::as_str)
    }

    /// Missing ownership is unknown, including on older client projections.
    pub fn owns_environment(&self, session_id: &str) -> Option<bool> {
        self.environment_owner_id(session_id)
            .map(|owner| owner == session_id)
    }

    pub fn borrowed_members(&self, owner_id: &str) -> Vec<String> {
        self.environment_owners
            .iter()
            .filter(|(id, owner)| {
                owner.as_str() == owner_id
                    && id.as_str() != owner_id
                    && self.environment_owner_id(id).is_some()
            })
            .map(|(id, _)| id.clone())
            .collect()
    }

    pub fn active_borrowers(&self, owner_id: &str) -> Vec<String> {
        self.borrowed_members(owner_id)
            .into_iter()
            .filter(|id| self.sessions[id].state.is_active())
            .collect()
    }

    fn direct_subagents<'a>(&'a self, parent_id: &'a str) -> impl Iterator<Item = &'a String> {
        self.subagents.iter().filter_map(move |(id, relation)| {
            (relation.parent_session_id == parent_id).then_some(id)
        })
    }

    pub fn direct_owned_child_ids(&self, parent_id: &str) -> Vec<String> {
        let mut owned: Vec<_> = self
            .direct_subagents(parent_id)
            .filter(|id| self.owns_environment(id) == Some(true))
            .cloned()
            .collect();
        owned.sort_unstable();
        owned
    }

    pub fn can_suspend_owned_child(&self, id: &str) -> bool {
        self.owns_environment(id) == Some(true)
            && self.subagents.contains_key(id)
            && self.sessions.get(id).is_some_and(|record| {
                record.state == SessionState::Parked || record.state.has_live_worker()
            })
    }

    pub fn suspendable_owned_child_ids(&self, parent_id: &str) -> Vec<String> {
        self.direct_owned_child_ids(parent_id)
            .into_iter()
            .filter(|id| self.can_suspend_owned_child(id))
            .collect()
    }

    /// All sub-agent descendants of `root_id` in BFS order, guarded against cycles.
    #[must_use]
    pub fn descendant_subagent_ids(&self, root_id: &str) -> Vec<String> {
        let mut visited = std::collections::BTreeSet::new();
        visited.insert(root_id.to_owned());
        let mut queue = std::collections::VecDeque::new();
        queue.push_back(root_id.to_owned());
        let mut descendants = Vec::new();
        while let Some(parent_id) = queue.pop_front() {
            let mut direct: Vec<&str> = self
                .direct_subagents(&parent_id)
                .map(String::as_str)
                .collect();
            direct.sort_unstable();
            for child_id in direct {
                if visited.insert(child_id.to_owned()) {
                    descendants.push(child_id.to_owned());
                    queue.push_back(child_id.to_owned());
                }
            }
        }
        descendants
    }

    /// Managed descendants that a parent suspend or Move stop hook must end,
    /// including parked children, depth-2 workers, and oracles.
    #[must_use]
    pub fn active_child_session_ids(&self, parent_session_id: &str) -> Vec<String> {
        self.descendant_subagent_ids(parent_session_id)
            .into_iter()
            .filter(|child_id| {
                self.sessions
                    .get(child_id)
                    .is_some_and(|session| session.state.is_active())
            })
            .collect()
    }

    /// Whether any borrower still has a target, including a parked worker.
    #[must_use]
    pub fn subagents_occupy_container(&self, owner_id: &str) -> bool {
        self.borrowed_members(owner_id)
            .into_iter()
            .any(|id| self.sessions[&id].target.is_some())
    }

    /// Derive checkout location and ownership from the session and its ledger binding.
    pub fn checkout(&self, session_id: &str) -> Result<Checkout<'_>> {
        let session = self
            .sessions
            .get(session_id)
            .with_context(|| format!("unknown session {session_id}"))?;
        self.checkout_for_record(session_id, session)
    }

    /// For an owner, use the projected record (which may describe a proposed
    /// placement). A borrower always takes its checkout from the bound owner.
    pub fn checkout_for_record<'a>(
        &'a self,
        session_id: &str,
        session: &'a SessionRecord,
    ) -> Result<Checkout<'a>> {
        let owner = self.workspace_owner(session_id)?;
        if owner.id == session_id {
            Ok(session.checkout())
        } else {
            Ok(Checkout::Borrowed {
                owner,
                checkout: Box::new(owner.checkout()),
            })
        }
    }

    /// [`SessionRecord::configuration_issue`] judged against the checkout this
    /// session actually uses, which for a sub-agent is its owner's. A session
    /// whose owner is unknown to this projection is judged by its own record.
    pub fn configuration_issue(&self, session: &SessionRecord, config: &Config) -> Option<String> {
        match self.checkout_for_record(&session.id, session) {
            Ok(checkout) => session.configuration_issue_in(&checkout, config),
            Err(_) => session.configuration_issue(config),
        }
    }

    /// [`Self::configuration_issue`] as a refusal.
    pub fn validate_session_configuration(
        &self,
        session: &SessionRecord,
        config: &Config,
    ) -> Result<()> {
        match self.configuration_issue(session, config) {
            Some(issue) => Err(crate::refusal::Refusal::precondition(issue).into()),
            None => Ok(()),
        }
    }

    /// The record holding the physical checkout and workspace history.
    pub fn workspace_owner(&self, session_id: &str) -> Result<&SessionRecord> {
        let owner_id = self
            .environment_owner_id(session_id)
            .with_context(|| format!("session {session_id} has no environment owner binding"))?;
        self.sessions.get(owner_id).with_context(|| {
            format!("environment owner {owner_id} for session {session_id} is unavailable")
        })
    }

    /// How a notice names a session: the title the session list shows
    /// (`listed_title`, which includes the title it was created with), or its
    /// short id when it has no title or its record is gone (launch findings
    /// B-3, R5-5 and R8-3).
    #[must_use]
    pub fn session_notice_name(&self, session_id: &str) -> String {
        match self.sessions.get(session_id) {
            Some(session) if !session.is_named_by_id() => session.listed_title().to_owned(),
            _ => short_id(session_id).to_owned(),
        }
    }

    /// Use the physical owner's project for display, falling back to the row
    /// when the owner is outside this projection.
    #[must_use]
    pub fn project_identity_session<'a>(&'a self, session: &'a SessionRecord) -> &'a SessionRecord {
        self.environment_owner_id(&session.id)
            .filter(|owner_id| *owner_id != session.id)
            .and_then(|owner_id| self.sessions.get(owner_id))
            .unwrap_or(session)
    }

    /// Whether `id` names a sub-agent rather than a session the user started:
    /// a Mjolnir-managed child, or the record a client builds to show a
    /// harness-owned child (see [`crate::native_agent::view_id`]).
    ///
    /// Every list of top-level sessions filters with this, so the lists
    /// cannot disagree about what a sub-agent is.
    #[must_use]
    pub fn is_subagent_session(&self, id: &str) -> bool {
        self.subagents.contains_key(id) || crate::native_agent::is_view_id(id)
    }

    /// Whether `id` is a Mjolnir sub-agent whose session has no live worker,
    /// so its stored conversation can be read but not attached to.
    ///
    /// The terminal and the phone viewer both ask this, so they cannot
    /// disagree about which children are readable. Callers that also know of
    /// a transition bringing the session back add that check themselves.
    #[must_use]
    pub fn is_stopped_subagent(&self, id: &str) -> bool {
        self.subagents.contains_key(id)
            && self
                .sessions
                .get(id)
                .is_some_and(|session| !session.state.has_live_worker())
    }

    pub fn validate(&self) -> Result<()> {
        if self.version != STATE_VERSION {
            bail!(
                "unsupported Mjolnir state version {}; expected {STATE_VERSION}",
                self.version
            );
        }
        for (id, session) in &self.sessions {
            session.validate(id)?;
        }
        for child_id in self.subagents.keys() {
            self.validate_subagent(child_id)?;
        }
        for (host, sources) in &self.mount_history {
            if host.trim().is_empty() {
                bail!("mount history contains an empty host key");
            }
            if sources
                .iter()
                .any(|source| !crate::target_path::is_absolute_on_host_or_target(source))
            {
                bail!("mount history for {host:?} contains a non-absolute source path");
            }
        }
        for (host, size) in &self.container_sizes {
            if host.trim().is_empty() {
                bail!("container size history contains an empty host key");
            }
            if size.cpus == 0 || size.memory_bytes == 0 {
                bail!("container size history for {host:?} contains a zero value");
            }
            if size.cpus > i64::MAX as u64 || size.memory_bytes > i64::MAX as u64 {
                bail!("container size history for {host:?} exceeds SQLite integer range");
            }
        }
        Ok(())
    }

    /// Validate one relationship after an incremental committed update.
    pub fn validate_subagent(&self, child_id: &str) -> Result<()> {
        let Some(subagent) = self.subagents.get(child_id) else {
            return Ok(());
        };
        if child_id != subagent.child_session_id {
            bail!("sub-agent key {child_id:?} does not match its child session id");
        }
        if child_id == subagent.parent_session_id {
            bail!("sub-agent {child_id:?} cannot be its own parent");
        }
        if !self.sessions.contains_key(child_id) {
            bail!("sub-agent {child_id:?} has no child session");
        }
        if !self.sessions.contains_key(&subagent.parent_session_id) {
            bail!(
                "sub-agent {child_id:?} has unknown parent {:?}",
                subagent.parent_session_id
            );
        }
        let parent_subagent = self
            .subagents
            .get(&subagent.parent_session_id)
            .map(|parent| crate::subagent::SubagentRecord {
                task_type: None,
                spawn_worktree: None,
                resume_with_parent: false,
                kind: parent.kind,
                reviewer_launch: None,
                child_session_id: parent.child_session_id.clone(),
                parent_session_id: parent.parent_session_id.clone(),
                task_name: parent.task_name.clone(),
                profile_id: parent.profile_id.clone(),
                model: parent.model.clone(),
                effort: parent.effort.clone(),
                working_directory: parent.working_directory.clone(),
                initial_prompt: String::new(),
                request_key: parent.request_key.clone(),
                created_at: parent.created_at.clone(),
                noticed_turn: parent.noticed_turn,
                reported_finish: parent.reported_finish.clone(),
                handback_tool: parent.handback_tool,
                orchestrator: parent.orchestrator,
            });
        crate::subagent::validate_subagent_parent(
            parent_subagent.as_ref(),
            self.owns_environment(&subagent.parent_session_id) == Some(true),
            subagent.kind,
            subagent.orchestrator,
        )?;
        // Reviewer relations may nest. Validate the logical graph separately
        // from the environment ledger, whose owners can outlive their rows.
        let mut ancestor = subagent.parent_session_id.as_str();
        let mut visited = BTreeSet::from([child_id]);
        while let Some(parent) = self.subagents.get(ancestor) {
            ensure!(
                visited.insert(ancestor),
                "sub-agent relationship contains a cycle at {ancestor}"
            );
            ancestor = &parent.parent_session_id;
        }
        if subagent.task_name.trim().is_empty()
            || subagent.profile_id.trim().is_empty()
            || subagent.request_key.trim().is_empty()
        {
            bail!("sub-agent {child_id:?} has incomplete relationship metadata");
        }
        Ok(())
    }

    pub fn remember_mount_sources(&mut self, host: &str, mounts: &[AdditionalMount]) {
        if mounts.is_empty() {
            return;
        }
        let sources = self
            .mount_history
            .entry(host.to_owned())
            .or_insert_with(Vec::new);
        for mount in mounts.iter().rev() {
            sources.retain(|source| source != &mount.source);
            sources.insert(0, mount.source.clone());
        }
        sources.truncate(20);
    }

    pub fn remember_container_size(&mut self, host: &str, size: HostContainerSize) {
        self.container_sizes.insert(host.to_owned(), size);
    }

    pub fn project_directories(&self, host: &str) -> &[PathBuf] {
        self.mount_history
            .get(&project_history_key(host))
            .map(Vec::as_slice)
            .unwrap_or_default()
    }

    pub fn remember_project_directory(&mut self, host: &str, directory: &Path) {
        let key = project_history_key(host);
        let directories = self.mount_history.entry(key).or_insert_with(Vec::new);
        directories.retain(|existing| existing != directory);
        directories.insert(0, directory.to_path_buf());
        directories.truncate(20);
    }

    pub fn destroy_stopped_session(&mut self, session_id: &str) -> Result<SessionRecord> {
        let session = self
            .sessions
            .get(session_id)
            .with_context(|| format!("unknown session {session_id}"))?;
        if session.state.is_active() {
            bail!("refusing to destroy active session {session_id}");
        }
        Ok(self
            .sessions
            .remove(session_id)
            .expect("session checked above"))
    }

    /// Remove a session record from state regardless of its lifecycle state.
    ///
    /// Force destruction is the one caller: by the time it runs, every
    /// external artifact has been torn down or its loss accepted, so no state
    /// is refused here.
    pub fn destroy_session_force(&mut self, session_id: &str) -> Result<SessionRecord> {
        self.sessions
            .get(session_id)
            .with_context(|| format!("unknown session {session_id}"))?;
        Ok(self
            .sessions
            .remove(session_id)
            .expect("session checked above"))
    }

    /// Sessions that still read `bundle_id` from the config. A suspended
    /// session counts: resume looks its project up again. Only a session
    /// opened on a plain directory, or one whose data is already gone, does
    /// not need it.
    pub fn bundle_users(&self, bundle_id: &str) -> Vec<&SessionRecord> {
        self.sessions
            .values()
            .filter(|session| {
                session.bundle_id == bundle_id
                    && self
                        .checkout(&session.id)
                        .is_ok_and(|checkout| checkout.project_directory().is_none())
                    && session.state != SessionState::DestroyedWithDataLoss
            })
            .collect()
    }

    /// Why `bundle_id` cannot be removed from the config, or `None` when no
    /// session uses it.
    pub fn bundle_removal_refusal(&self, bundle_id: &str) -> Option<String> {
        let users = self.bundle_users(bundle_id);
        if users.is_empty() {
            return None;
        }
        let mut names = users
            .iter()
            .take(3)
            .map(|session| format!("{:?}", session.listed_title()))
            .collect::<Vec<_>>();
        if users.len() > 3 {
            names.push(format!("{} more", users.len() - 3));
        }
        Some(format!(
            "Project {bundle_id:?} is used by {}: {}. Destroy those sessions before removing it.",
            if users.len() == 1 {
                "a session"
            } else {
                "sessions"
            },
            names.join(", ")
        ))
    }

    /// Setup may add replacements under new names, but must not rewrite
    /// dependencies still owned by active sessions.
    pub fn validate_setup_update(&self, before: &Config, after: &Config) -> Result<()> {
        for session in self
            .sessions
            .values()
            .filter(|session| session.state.is_active())
        {
            let protected = if let Some(profile) = before.profiles.get(&session.last_profile) {
                let mut comparable = profile.clone();
                if let Some(updated) = after.profiles.get(&session.last_profile) {
                    comparable.enabled = updated.enabled;
                    comparable.legacy_subagents = updated.legacy_subagents.clone();
                    // Which models are offered does not change a running session.
                    comparable.models = updated.models.clone();
                }
                // A mismatched harness is already broken; allow repairing it.
                profile.kind == session.harness_kind
                    && after.profiles.get(&session.last_profile) != Some(&comparable)
            } else {
                false
            };
            let bundle_changed = self
                .checkout(&session.id)
                .is_ok_and(|checkout| checkout.project_directory().is_none())
                && before
                    .bundles
                    .get(&session.bundle_id)
                    .is_some_and(|bundle| after.bundles.get(&session.bundle_id) != Some(bundle));
            // Build cache settings are resolved at provisioning time and kept
            // on the session record, so editing them does not disturb a
            // running session.
            let target_changed =
                before
                    .targets
                    .get(&session.target_template_id)
                    .is_some_and(|target| {
                        after
                            .targets
                            .get(&session.target_template_id)
                            .map(TargetTemplate::without_launch_only_settings)
                            != Some(target.without_launch_only_settings())
                    });
            if protected || bundle_changed || target_changed {
                // Named as the screen names them: the session by its title,
                // the project by its name rather than the internal bundle
                // id, and only the parts this change touches.
                let mut used = Vec::new();
                if protected {
                    used.push(format!("agent profile {:?}", session.last_profile));
                }
                if bundle_changed {
                    used.push(format!("project {:?}", session.project_name(before)));
                }
                if target_changed {
                    used.push(format!("runtime {:?}", session.target_template_id));
                }
                let used = match used.as_slice() {
                    [only] => only.clone(),
                    [rest @ .., last] => format!("{} and {last}", rest.join(", ")),
                    [] => unreachable!("something changed"),
                };
                let named = if session.is_named_by_id() {
                    format!(
                        "a running session in project {:?}",
                        session.project_name(before)
                    )
                } else {
                    format!("the running session {:?}", session.listed_title())
                };
                bail!(
                    "Setup would change the {used} that {named} uses. Save the new settings under a new name, or stop the session first."
                );
            }
        }
        Ok(())
    }

    /// Strict validation for callers that need all active references intact.
    pub fn validate_against_config(&self, config: &Config) -> Result<()> {
        self.validate()?;
        config.validate()?;
        for session in self.sessions.values() {
            self.validate_session_configuration(session, config)?;
        }
        Ok(())
    }
}

fn project_history_key(host: &str) -> String {
    format!("project:{host}")
}

/// Generate an opaque, filesystem-safe stable id for a new logical session.
pub fn new_session_id() -> Result<String> {
    let mut random = [0u8; 16];
    getrandom::fill(&mut random)
        .map_err(|error| anyhow::anyhow!("generate Mjolnir session id: {error}"))?;
    Ok(crate::hex::lower_hex(random))
}

/// Return the newest clean ACP session title from canonical worker events.
pub fn harness_session_title(events: &[SequencedEvent]) -> Option<String> {
    events.iter().rev().find_map(|event| {
        let WorkerEvent::Adapter { payload, .. } = &event.event else {
            return None;
        };
        let crate::acp::RuntimeEvent::SessionUpdate { update } =
            serde_json::from_value(payload.clone()).ok()?
        else {
            return None;
        };
        let kind = update
            .get("sessionUpdate")
            .and_then(serde_json::Value::as_str)?;
        let title = match kind {
            "session_info_update" | "session_title" => {
                update.get("title").and_then(serde_json::Value::as_str)
            }
            _ => None,
        }?;
        normalize_session_title(title)
    })
}

/// The title a new session gets when whoever starts it gives none: the name
/// of its project directory (or its bundle id) and the profile, such as
/// "project via fake". The dashboard, the HTTP API, and `mj new` all use it,
/// so a session reads the same way whichever surface started it.
pub fn default_session_title(
    project_directory: Option<&Path>,
    bundle_id: &str,
    profile_id: &str,
) -> String {
    let project = project_directory.and_then(Path::file_name).map_or_else(
        || bundle_id.to_owned(),
        |name| name.to_string_lossy().into_owned(),
    );
    format!("{project} via {profile_id}")
}

pub const MAX_SESSION_TITLE_CHARS: usize = 256;

/// Clean a title and bound it at a word boundary, including the ellipsis.
///
/// Titles come from agents, so terminal controls are removed with the rest of
/// the cleanup: an escape sequence in a stored title would otherwise run in
/// every terminal that prints it (an OSC 52 clipboard write, for example).
pub fn normalize_session_title(title: &str) -> Option<String> {
    let visible =
        crate::transcript::sanitize_terminal_text(crate::relay::strip_hidden_prompt_context(title));
    let normalized = visible.split_whitespace().collect::<Vec<_>>().join(" ");
    (!normalized.is_empty()).then(|| truncate_session_title(normalized, MAX_SESSION_TITLE_CHARS))
}

fn truncate_session_title(title: String, maximum_chars: usize) -> String {
    if title.chars().count() <= maximum_chars {
        return title;
    }

    let mut truncated = title.chars().take(maximum_chars - 1).collect::<String>();
    if let Some(boundary) = truncated.rfind(char::is_whitespace) {
        truncated.truncate(boundary);
    }
    truncated.push('…');
    truncated
}

/// [`SessionRecord::listed_title`] from the stored columns, for code that
/// reads a session's title fields without loading the record. The one place
/// that decides which of the three titles names a session.
#[must_use]
pub fn listed_session_title<'a>(
    id: &'a str,
    title: &'a str,
    title_override: Option<&'a str>,
    acp_title: Option<&'a str>,
) -> &'a str {
    if let Some(name) = title_override.or(acp_title) {
        return name;
    }
    if title.trim().is_empty() { id } else { title }
}

/// How many characters a session's name takes in text addressed to an agent.
pub const MESSAGE_NAME_CHARS: usize = 80;

/// A name as one line of at most `maximum_chars` characters: terminal
/// controls are removed as [`normalize_session_title`] removes them (the
/// creation title is stored as typed), whitespace, including line breaks,
/// folds to single spaces, and a longer name is cut at a word boundary and
/// ends with an ellipsis. The one bounding rule for names that reach agents;
/// the terminal fits names by display cells instead.
#[must_use]
pub fn bounded_one_line(name: &str, maximum_chars: usize) -> String {
    let visible = crate::transcript::sanitize_terminal_text(name);
    truncate_session_title(
        visible.split_whitespace().collect::<Vec<_>>().join(" "),
        maximum_chars,
    )
}

/// Build the short-lived title shown before the harness supplies its own.
///
/// The first visible user prompt is immediately useful for identifying a
/// session, but it can be arbitrarily large. Keep this fallback bounded; a
/// later ACP session-info update remains authoritative and replaces it.
pub fn provisional_session_title(prompt: &str) -> Option<String> {
    const MAX_TITLE_CHARS: usize = 64;

    let normalized = normalize_session_title(prompt)?;
    Some(truncate_session_title(normalized, MAX_TITLE_CHARS))
}

/// How many leading characters of a session id Mjolnir shows, and so the
/// shortest prefix a person can be expected to paste back.
pub const SHORT_ID_LEN: usize = 8;

pub fn short_id(id: &str) -> &str {
    id.get(..SHORT_ID_LEN).unwrap_or(id)
}

#[derive(Debug, Clone, serde::Serialize, serde::Deserialize)]
pub struct RecoveryCandidate {
    pub session_id: String,
    pub target_template_id: String,
    pub locator: TargetLocator,
    pub ownership: Option<crate::worker_launch::WorkerOwnership>,
    /// Instance that created the worker, from its label or tag, else from
    /// the ownership marker. `None` means an older build left no stamp.
    #[serde(default)]
    pub instance_id: Option<String>,
    /// State of the session this resource is labelled for, when the
    /// controller still tracks that session. A leftover resource the session
    /// record no longer names can only be destroyed, never adopted, because
    /// the session id is already taken.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub tracked_session: Option<SessionState>,
}

#[derive(Debug, Clone, Default, serde::Serialize, serde::Deserialize)]
pub struct RecoveryScan {
    pub candidates: Vec<RecoveryCandidate>,
    pub warnings: Vec<String>,
    /// Identity of the instance that ran the scan.
    #[serde(default)]
    pub instance_id: String,
    /// Candidates left out because another or an unknown instance created
    /// them and the scan was not widened to all instances.
    #[serde(default)]
    pub hidden_other_instances: usize,
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "snake_case", deny_unknown_fields)]
pub struct ResumeRepositorySourceMismatch {
    pub session_id: String,
    pub bundle_id: String,
    pub repository_id: String,
    pub missing_commit: String,
    pub archived_origin: String,
    pub configured_origin: String,
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "snake_case", deny_unknown_fields)]
pub enum ResumeRepositorySourcePreflight {
    Ready(ResumeRepositorySourceReceipt),
    RepositoryMoved(ResumeRepositorySourceMismatch),
    /// The resume converts a local checkout into an isolated workspace. The
    /// receipt is already valid; the preview is what a person has to confirm
    /// before the checkout is snapshotted and the session moves off this
    /// machine.
    ConvertingRawCheckout {
        receipt: ResumeRepositorySourceReceipt,
        preview: Box<RawConversionPreview>,
    },
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct ResumeRepositorySourceReceipt {
    pub session_id: String,
    pub bundle_id: String,
    pub checkpoint_sha256: String,
    pub repositories: Vec<crate::config::ProjectRepository>,
}

/// Access settings for a recorded physical placement, independent of its session.
///
/// `machine_id` is the machine the placement records, when it records one.
pub fn target_runtime_settings_for<'a>(
    session_id: &str,
    target_template_id: &str,
    machine_id: Option<&crate::config::MachineId>,
    target: Option<&TargetLocator>,
    runtime: Option<&'a TargetRuntimeSettings>,
    config: &Config,
) -> Result<Cow<'a, TargetRuntimeSettings>> {
    if let Some(runtime) = runtime {
        // How to reach the target follows the machine's current ssh
        // options; where it is stays as recorded (launch finding R3-7). A
        // recorded machine that reaches this placement answers for it, changed
        // or not, so a placement whose template was removed or repointed still
        // follows `[machines.<id>]`. Only a placement with no machine, or one
        // the machine does not reach, asks its template.
        if let Some(refreshed) = machine_id
            .and_then(|id| config.machines.get(id))
            .and_then(|machine| runtime.following_machine(machine))
        {
            return Ok(if refreshed == *runtime {
                std::borrow::Cow::Borrowed(runtime)
            } else {
                std::borrow::Cow::Owned(refreshed)
            });
        }
        if let Some(refreshed) = config.targets.get(target_template_id).and_then(|template| {
            runtime.with_current_ssh_options(&TargetRuntimeSettings::from(template))
        }) {
            return Ok(std::borrow::Cow::Owned(refreshed));
        }
        return Ok(std::borrow::Cow::Borrowed(runtime));
    }
    let template = config.targets.get(target_template_id).ok_or_else(|| {
            crate::refusal::Refusal::precondition(format!(
                "Session {:?} has no recorded target access settings. Restore target {:?} in config.toml once, then retry.",
                session_id, target_template_id))
        })?;
    let runtime = TargetRuntimeSettings::from_template_with_guardian(template, &config.guardian);
    if let Some(locator) = target {
        crate::targets::TargetLocator::try_from(crate::targets::RecordedTarget {
                locator, runtime: Some(&runtime), session_id,
            }).map_err(|error| crate::refusal::Refusal::precondition(format!(
                "Session {:?} cannot recover target {:?}: {error}. Restore its original target settings, then retry.", session_id, target_template_id)))?;
    }
    Ok(std::borrow::Cow::Owned(runtime))
}

impl TargetLocator {
    /// Physical identity ignores borrowing, SSH discovery and storage metadata.
    pub fn same_resource(&self, other: &Self) -> bool {
        let (left, right) = (self, other);
        match (left, right) {
            (
                TargetLocator::LocalBare { worker_root: left },
                TargetLocator::LocalBare { worker_root: right },
            ) => left == right,
            (
                TargetLocator::LocalPodman {
                    container_id: left, ..
                },
                TargetLocator::LocalPodman {
                    container_id: right,
                    ..
                },
            )
            | (
                TargetLocator::LocalDocker {
                    container_id: left, ..
                },
                TargetLocator::LocalDocker {
                    container_id: right,
                    ..
                },
            )
            | (
                TargetLocator::AppleContainer {
                    container_id: left, ..
                },
                TargetLocator::AppleContainer {
                    container_id: right,
                    ..
                },
            ) => left == right,
            (
                TargetLocator::SshAppleContainer {
                    host: left_host,
                    container_id: left_container,
                    ..
                },
                TargetLocator::SshAppleContainer {
                    host: right_host,
                    container_id: right_container,
                    ..
                },
            ) => left_host == right_host && left_container == right_container,
            (
                TargetLocator::AwsEc2 {
                    instance_id: left, ..
                },
                TargetLocator::AwsEc2 {
                    instance_id: right, ..
                },
            ) => left == right,
            (
                TargetLocator::SshHostBare {
                    host: left_host,
                    data_root: left_root,
                    ..
                },
                TargetLocator::SshHostBare {
                    host: right_host,
                    data_root: right_root,
                    ..
                },
            ) => left_host == right_host && left_root == right_root,
            (
                TargetLocator::SshBare {
                    host: left_host,
                    workspace: left_workspace,
                    ..
                },
                TargetLocator::SshBare {
                    host: right_host,
                    workspace: right_workspace,
                    ..
                },
            ) => left_host == right_host && left_workspace == right_workspace,
            (
                TargetLocator::SshPodman {
                    host: left_host,
                    container_id: left_container,
                    ..
                },
                TargetLocator::SshPodman {
                    host: right_host,
                    container_id: right_container,
                    ..
                },
            )
            | (
                TargetLocator::SshDocker {
                    host: left_host,
                    container_id: left_container,
                    ..
                },
                TargetLocator::SshDocker {
                    host: right_host,
                    container_id: right_container,
                    ..
                },
            )
            | (
                TargetLocator::SshNitro {
                    host: left_host,
                    container_id: left_container,
                    ..
                },
                TargetLocator::SshNitro {
                    host: right_host,
                    container_id: right_container,
                    ..
                },
            ) => left_host == right_host && left_container == right_container,
            _ => false,
        }
    }
}

#[cfg(test)]
mod tests;
