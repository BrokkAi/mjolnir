//! Controller state ingestion: projections, quotas, capacity, and notices.

use std::collections::{BTreeMap, BTreeSet};
use std::sync::Arc;
use std::time::{SystemTime, UNIX_EPOCH};

use mj_core::config::Config;
use mj_core::elicitation::ElicitationRequest;
use mj_core::state::{
    MaterializedExecutionState, MaterializedSession, MaterializedSessionSummary, MoveOperation,
    SessionRecord, State, TranscriptBody, TranscriptItem,
};

use mj_chat::chat::{Notices, TranscriptSnapshot};
use mj_client::quota::ProfileQuota;
use mj_client::runtime_feed::RuntimeHostCapacity;
use mj_core::targets::ProvisionStage;
use mj_transcript::transcript::{materialized_content_text, materialized_tool_diffstats};

use crate::{DashboardState, SessionOperationKind};

#[derive(Debug, Clone)]
pub(crate) struct SessionOperationDisplay {
    pub(crate) kind: SessionOperationKind,
    /// Daemon-owned identity used to reject a stale lifecycle result after a
    /// later operation for the same session has started.
    pub(crate) operation_id: Option<String>,
    /// Whether the daemon still accepts cancellation. Create becomes
    /// uncancellable at its atomic commit boundary.
    pub(crate) cancellable: bool,
    pub(crate) started_at_epoch_seconds: u64,
    /// The operation owns its preview until completion, even when a state
    /// publication temporarily omits a newly registered session.
    pub(crate) placeholder: Option<SessionRecord>,
    /// Launch stages currently in flight and when each began. More than one
    /// entry means independent setup lanes are overlapping.
    pub(crate) active_stages: BTreeMap<ProvisionStage, u64>,
    /// The (profile, target) a resume is moving the session TO. The
    /// controller updates the session record's own profile/target as soon as
    /// a resume starts, but that update lands in a separate, disk-persisted
    /// `Controller` inside the background task; the dashboard's local
    /// session snapshot is not refreshed until the operation finishes. This
    /// field lets the in-flight row show the destination instead of the
    /// stale snapshot's pre-resume profile/target.
    pub(crate) resume_destination: Option<(String, String)>,
}

#[derive(Debug, Default)]
pub(crate) struct SessionDetail {
    pub(crate) materialized_applied_event_ordinal: Option<u64>,
    pub(crate) current_turn_started_at: Option<u64>,
    pub(crate) question_message: Option<String>,
    pub(crate) supports_open_request: bool,
    /// The latest-turn rule, used only for workers before relay protocol 64,
    /// whose questions may have no daemon dismissal target.
    pub(crate) legacy_awaiting_input: bool,
    pub(crate) notification_dismissal: Option<NotificationDismissalState>,
    pub(crate) last_activity_at_ms: Option<u64>,
    pub(crate) last_agent_message: Option<Arc<str>>,
    pub(crate) last_user_message: Option<Arc<str>>,
    pub(crate) last_agent_message_follows_last_user: bool,
    pub(crate) latest_agent_activity_after_last_user: Option<Arc<str>>,
    /// When the step the agent is on began, so a row can age it.
    pub(crate) current_step_started_at_ms: Option<u64>,
    /// What the session is doing beyond its turn clock: the turn the harness
    /// started on its own, and the commands the agent left running.
    pub(crate) activity: mj_client::usage_format::SessionActivity,
    /// Latest agent-content ordinals retained so a state-only read-cursor
    /// update can recompute unread agent messages exactly.
    pub(crate) agent_message_latest_content_ordinals: Vec<u64>,
    pub(crate) unread_agent_messages: usize,
    pub(crate) interruption_event_ordinals: Vec<u64>,
    pub(crate) unread_interruptions: usize,
    pub(crate) transcript: Option<TranscriptSnapshot>,
    pub(crate) transcript_hydration: TranscriptHydration,
    pub(crate) queued_prompts: Vec<mj_core::relay::QueuedPrompt>,
    /// Form requests the agent is currently waiting for. This comes from the
    /// complete materialized projection and drives the dashboard's attention
    /// indicator without opening a live chat connection.
    pub(crate) pending_elicitations: Vec<ElicitationRequest>,
    /// Ordinal paired with `pending_elicitations`. Summary reads can advance
    /// the general materialized ordinal without carrying a pending-request
    /// list, so keep this freshness boundary separate.
    pub(crate) pending_elicitations_applied_event_ordinal: Option<u64>,
    /// What the last projection derived, so the next one only rescans the
    /// transcript items that changed.
    pub(crate) projection: MaterializedProjectionCache,
    /// The Sessions row's rendering of the message it shows.
    pub(crate) output_preview: crate::render::OutputPreviewCache,
    /// The session's current model and effort as its worker reports them.
    pub(crate) current_model: Option<Arc<str>>,
    pub(crate) current_effort: Option<Arc<str>>,
}

#[derive(Debug)]
pub(crate) enum NotificationDismissalState {
    Submitting(mj_core::attention::NotificationDismissal),
    Accepted {
        target: mj_core::attention::NotificationDismissal,
        ordinal: u64,
    },
}

impl SessionDetail {
    fn update_unread(&mut self, through: u64) {
        self.unread_agent_messages = self
            .agent_message_latest_content_ordinals
            .iter()
            .filter(|ordinal| **ordinal > through)
            .count();
        self.unread_interruptions = self
            .interruption_event_ordinals
            .iter()
            .filter(|ordinal| **ordinal > through)
            .count();
    }

    pub(crate) fn clear_unread(&mut self) {
        self.unread_agent_messages = 0;
        self.unread_interruptions = 0;
    }
}

/// Per-item results the previous session projection derived, kept so the next
/// projection can reuse them.
///
/// Transcript items are shared by pointer and copied on write, so the items
/// two consecutive projections agree on are the ones that are pointer-equal.
/// Everything before the first difference keeps its cached result, and the
/// per-item JSON work is spent only on the changed tail.
#[derive(Debug, Default, Clone)]
pub struct MaterializedProjectionCache {
    /// The transcript these results were derived from.
    pub(crate) transcript: Vec<Arc<TranscriptItem>>,
    /// Transcript index and latest content ordinal of every agent message that
    /// has content, in transcript order.
    agent_messages: Vec<(usize, u64)>,
    /// Transcript index and event ordinal of every work-interruption marker.
    interruption_events: Vec<(usize, u64)>,
    /// Transcript index and text of the last agent message with text.
    pub(crate) last_agent_message: Option<(usize, Arc<str>)>,
    /// Transcript index and text of the latest thought or tool activity.
    latest_agent_activity: Option<(usize, Arc<str>)>,
    /// Exact stats for terminal tool items, keyed by logical identity and
    /// revision so unrelated transcript updates never repeat their diff.
    tool_diffstats: BTreeMap<(String, i64), Vec<String>>,
    converted_entries: Arc<Vec<mj_core::transcript::ChatEntry>>,
    converted_diffstats: BTreeMap<String, Vec<String>>,
}

impl MaterializedProjectionCache {
    pub(crate) fn agent_message_text(&self, stable_id: &str) -> Option<&str> {
        self.converted_entries.iter().find_map(|entry| {
            (entry.role == mj_core::transcript::ChatRole::Agent
                && entry
                    .source
                    .0
                    .as_ref()
                    .is_some_and(|item| item.stable_id == stable_id))
            .then_some(entry.text.as_str())
        })
    }

    /// How many leading items this cache and `transcript` share by pointer.
    fn unchanged_prefix(&self, transcript: &[Arc<TranscriptItem>]) -> usize {
        self.transcript
            .iter()
            .zip(transcript)
            .take_while(|(cached, current)| Arc::ptr_eq(cached, current))
            .count()
    }
}

/// The last agent message with text in `transcript[range]`, searched from the
/// end so it stops at the first one it finds.
fn last_agent_message_in(
    transcript: &[Arc<TranscriptItem>],
    range: std::ops::Range<usize>,
) -> Option<(usize, Arc<str>)> {
    let start = range.start;
    transcript[range]
        .iter()
        .enumerate()
        .rev()
        .find_map(|(offset, item)| {
            let TranscriptBody::Agent { chunks, .. } = &item.body else {
                return None;
            };
            let text = mj_core::transcript::materialized_chunks_text(chunks);
            (!text.trim().is_empty()).then(|| (start + offset, Arc::from(text)))
        })
}

/// The last agent message with text, scanning the changed tail first and
/// reusing the previous answer when it still holds.
///
/// The previous answer holds when it came from an item inside the unchanged
/// prefix: nothing after that item had a message, or the previous scan would
/// have stopped later. "No message at all" holds outright, because the
/// previous scan covered every item the prefix is made of. Only an answer
/// that came from an item that changed forces a rescan of the prefix, and
/// that rescan still stops at the first message it finds.
pub(crate) fn last_agent_message(
    transcript: &[Arc<TranscriptItem>],
    unchanged_prefix: usize,
    previous: &MaterializedProjectionCache,
) -> Option<(usize, Arc<str>)> {
    if let Some(found) = last_agent_message_in(transcript, unchanged_prefix..transcript.len()) {
        return Some(found);
    }
    match &previous.last_agent_message {
        Some((index, text)) if *index < unchanged_prefix => Some((*index, text.clone())),
        Some(_) => last_agent_message_in(transcript, 0..unchanged_prefix),
        None => None,
    }
}

fn agent_activity_text(item: &TranscriptItem) -> Option<Arc<str>> {
    let text = match &item.body {
        TranscriptBody::Thought { chunks, .. } => {
            mj_core::transcript::materialized_chunks_text(chunks)
        }
        TranscriptBody::Tool { call, .. } => call
            .value()
            .get("title")
            .and_then(serde_json::Value::as_str)
            .unwrap_or("[invalid tool call]")
            .to_owned(),
        _ => return None,
    };
    (!text.trim().is_empty()).then(|| Arc::from(text))
}

fn latest_agent_activity_in(
    transcript: &[Arc<TranscriptItem>],
    range: std::ops::Range<usize>,
) -> Option<(usize, Arc<str>)> {
    let start = range.start;
    transcript[range]
        .iter()
        .enumerate()
        .rev()
        .find_map(|(offset, item)| agent_activity_text(item).map(|text| (start + offset, text)))
}

pub(crate) fn latest_agent_activity(
    transcript: &[Arc<TranscriptItem>],
    unchanged_prefix: usize,
    previous: &MaterializedProjectionCache,
) -> Option<(usize, Arc<str>)> {
    if let Some(found) = latest_agent_activity_in(transcript, unchanged_prefix..transcript.len()) {
        return Some(found);
    }
    match &previous.latest_agent_activity {
        Some((index, text)) if *index < unchanged_prefix => Some((*index, text.clone())),
        Some(_) => latest_agent_activity_in(transcript, 0..unchanged_prefix),
        None => None,
    }
}

pub struct PreparedMaterializedSessionDetail {
    pub(crate) session_id: String,
    pub(crate) applied_event_ordinal: u64,
    pub(crate) current_turn_started_at: Option<u64>,
    pub(crate) legacy_awaiting_input: bool,
    pub(crate) last_activity_at_ms: Option<u64>,
    pub(crate) last_agent_message: Option<Arc<str>>,
    pub(crate) last_user_message: Option<Arc<str>>,
    pub(crate) last_agent_message_follows_last_user: bool,
    pub(crate) latest_agent_activity_after_last_user: Option<Arc<str>>,
    agent_message_latest_content_ordinals: Vec<u64>,
    pub(crate) unread_agent_messages: usize,
    interruption_event_ordinals: Vec<u64>,
    pub(crate) unread_interruptions: usize,
    pub(crate) transcript: TranscriptSnapshot,
    pub(crate) queued_prompts: Vec<mj_core::relay::QueuedPrompt>,
    pub(crate) pending_elicitations: Vec<ElicitationRequest>,
    pub(crate) projection: MaterializedProjectionCache,
}

/// Lightweight persisted fields used to restore dashboard rows at startup
/// without constructing a full transcript snapshot.
pub struct PreparedMaterializedSessionSummary {
    session_id: String,
    applied_event_ordinal: u64,
    current_turn_started_at: Option<u64>,
    last_activity_at_ms: Option<u64>,
    last_agent_message: Option<Arc<str>>,
    last_user_message: Option<Arc<str>>,
    last_agent_message_follows_last_user: bool,
    agent_message_latest_content_ordinals: Vec<u64>,
    unread_agent_messages: usize,
    interruption_event_ordinals: Vec<u64>,
    unread_interruptions: usize,
}

impl PreparedMaterializedSessionSummary {
    pub fn from_materialized(
        summary: MaterializedSessionSummary,
        viewed_through_event_ordinal: u64,
    ) -> Self {
        let current_turn_started_at = match summary.execution {
            MaterializedExecutionState::Running { started_at_ms } => {
                u64::try_from(started_at_ms).ok().map(|value| value / 1_000)
            }
            MaterializedExecutionState::Idle
            | MaterializedExecutionState::Closing
            | MaterializedExecutionState::Closed => None,
        };
        let unread_agent_messages = summary
            .agent_message_latest_content_ordinals
            .iter()
            .filter(|ordinal| **ordinal > viewed_through_event_ordinal)
            .count();
        let unread_interruptions = summary
            .interruption_event_ordinals
            .iter()
            .filter(|ordinal| **ordinal > viewed_through_event_ordinal)
            .count();
        Self {
            session_id: summary.session_id,
            applied_event_ordinal: summary.applied_event_ordinal,
            current_turn_started_at,
            last_activity_at_ms: summary
                .last_activity_at_ms
                .and_then(|value| u64::try_from(value).ok())
                .filter(|value| *value > 0),
            last_agent_message: summary.last_agent_message.map(Arc::from),
            last_user_message: summary.last_user_message.and_then(|message| {
                let visible = mj_core::relay::strip_hidden_prompt_context(&message);
                (!visible.trim().is_empty()).then(|| Arc::from(visible.to_owned()))
            }),
            last_agent_message_follows_last_user: summary.last_agent_message_follows_last_user,
            agent_message_latest_content_ordinals: summary.agent_message_latest_content_ordinals,
            unread_agent_messages,
            interruption_event_ordinals: summary.interruption_event_ordinals,
            unread_interruptions,
        }
    }
}

impl PreparedMaterializedSessionDetail {
    /// Projects one session for the dashboard, reusing what `previous`
    /// derived for the transcript items that did not change.
    pub fn from_materialized(
        session: MaterializedSession,
        viewed_through_event_ordinal: u64,
        previous: MaterializedProjectionCache,
    ) -> Self {
        Self::from_assessed_materialized(session, None, viewed_through_event_ordinal, previous)
    }

    /// Build transcript detail; semantic attention is served separately by the
    /// daemon, except the latest-turn rule kept for pre-64 workers.
    pub fn from_assessed_materialized(
        session: MaterializedSession,
        assessment: Option<&mj_core::assessment::TurnAssessment>,
        viewed_through_event_ordinal: u64,
        previous: MaterializedProjectionCache,
    ) -> Self {
        let current_turn_started_at = match session.execution {
            MaterializedExecutionState::Running { started_at_ms } => {
                u64::try_from(started_at_ms).ok().map(|value| value / 1_000)
            }
            MaterializedExecutionState::Idle
            | MaterializedExecutionState::Closing
            | MaterializedExecutionState::Closed => None,
        };
        let unchanged_prefix = previous.unchanged_prefix(&session.transcript);
        let last_agent_message =
            last_agent_message(&session.transcript, unchanged_prefix, &previous);
        let latest_agent_activity =
            latest_agent_activity(&session.transcript, unchanged_prefix, &previous);
        // `/clear` starts a new conversation; the preview fields describe
        // only that conversation, never the one before the boundary. The
        // cutoff is by position, as in the stored summary, so an item tied
        // with the boundary (a restored archive allows ties) is excluded by
        // both.
        let conversation_start = session
            .transcript
            .iter()
            .rfind(|item| mj_core::archive::is_context_boundary(&item.stable_id))
            .map(|item| item.position);
        let in_conversation = |index: &usize| {
            conversation_start.is_none_or(|start| session.transcript[*index].position > start)
        };
        let last_user_message = session
            .transcript
            .iter()
            .enumerate()
            .rev()
            .find_map(|(index, item)| {
                let TranscriptBody::User { content } = &item.body else {
                    return None;
                };
                let text = materialized_content_text(content);
                (!text.trim().is_empty()).then(|| (index, Arc::from(text)))
            })
            .filter(|(index, _)| in_conversation(index));
        let conversation_agent_message = last_agent_message
            .as_ref()
            .filter(|(index, _)| in_conversation(index));
        let last_agent_message_follows_last_user =
            conversation_agent_message.is_some_and(|(agent_index, _)| {
                last_user_message
                    .as_ref()
                    .is_none_or(|(user_index, _)| agent_index > user_index)
            });
        let latest_agent_activity_after_last_user = latest_agent_activity
            .as_ref()
            .filter(|(activity_index, _)| {
                in_conversation(activity_index)
                    && last_user_message
                        .as_ref()
                        .is_none_or(|(user_index, _)| activity_index > user_index)
            })
            .map(|(_, text)| Arc::clone(text));
        let mut cached_tool_diffstats = previous.tool_diffstats;
        let mut tool_diffstats = BTreeMap::new();
        let mut current_tool_diffstats = BTreeMap::new();
        for item in &session.transcript {
            let key = (item.stable_id.clone(), item.last_changed_at_ms);
            let stats = cached_tool_diffstats
                .remove(&key)
                .or_else(|| materialized_tool_diffstats(item));
            if let Some(stats) = stats {
                current_tool_diffstats.insert(item.stable_id.clone(), stats.clone());
                tool_diffstats.insert(key, stats);
            }
        }
        // Unread counting needs every agent message, so the list is carried
        // forward and only its changed tail is rebuilt.
        let mut agent_messages = previous.agent_messages;
        agent_messages
            .truncate(agent_messages.partition_point(|(index, _)| *index < unchanged_prefix));
        for (index, item) in session.transcript.iter().enumerate().skip(unchanged_prefix) {
            if item.is_nonempty_agent_message()
                && let Some(ordinal) = item.latest_content_event_ordinal
            {
                agent_messages.push((index, ordinal));
            }
        }
        let agent_message_latest_content_ordinals = agent_messages
            .iter()
            .map(|(_, ordinal)| *ordinal)
            .collect::<Vec<_>>();
        let unread_agent_messages = agent_message_latest_content_ordinals
            .iter()
            .filter(|ordinal| **ordinal > viewed_through_event_ordinal)
            .count();
        let mut interruption_events = previous.interruption_events;
        interruption_events
            .truncate(interruption_events.partition_point(|(index, _)| *index < unchanged_prefix));
        for (index, item) in session.transcript.iter().enumerate().skip(unchanged_prefix) {
            if item.is_work_interruption() {
                interruption_events.push((index, item.position));
            }
        }
        let mut interruption_event_ordinals = interruption_events
            .iter()
            .map(|(_, ordinal)| *ordinal)
            .collect::<Vec<_>>();
        if let Some(ordinal) = session
            .last_turn_outcome
            .as_ref()
            .and_then(mj_core::state::MaterializedTurnOutcome::interruption_ordinal)
        {
            interruption_event_ordinals.push(ordinal);
        }
        interruption_event_ordinals.sort_unstable();
        interruption_event_ordinals.dedup();
        let unread_interruptions = interruption_event_ordinals
            .iter()
            .filter(|ordinal| **ordinal > viewed_through_event_ordinal)
            .count();
        let queued_prompts = session
            .queued_prompts
            .iter()
            .map(|prompt| mj_core::relay::QueuedPrompt {
                id: prompt.command_id.clone(),
                kind: prompt.kind.clone(),
                text: materialized_content_text(&prompt.content),
                attachments: Vec::new(),
                created_at_ms: prompt.queued_at_ms,
            })
            .collect();
        let legacy_awaiting_input = session.unanswered_input_outcome(assessment, None).is_some();
        let pending_elicitations = session.pending_elicitations.clone();
        let session_id = session.session_id.clone();
        let applied_event_ordinal = session.applied_event_ordinal;
        let last_activity_at_ms = session
            .last_activity_at_ms()
            .and_then(|value| u64::try_from(value).ok())
            .filter(|value| *value > 0);
        let transcript = TranscriptSnapshot::from_materialized_reusing(
            &session,
            &current_tool_diffstats,
            &previous.converted_entries,
            &previous.converted_diffstats,
        );
        let converted_entries = transcript.converted_entries();
        Self {
            session_id,
            applied_event_ordinal,
            current_turn_started_at,
            legacy_awaiting_input,
            last_activity_at_ms,
            last_agent_message: conversation_agent_message.map(|(_, text)| Arc::clone(text)),
            last_user_message: last_user_message.map(|(_, message)| message),
            last_agent_message_follows_last_user,
            latest_agent_activity_after_last_user,
            agent_message_latest_content_ordinals,
            unread_agent_messages,
            interruption_event_ordinals,
            unread_interruptions,
            transcript,
            queued_prompts,
            pending_elicitations,
            projection: MaterializedProjectionCache {
                transcript: session.transcript,
                agent_messages,
                interruption_events,
                last_agent_message,
                latest_agent_activity,
                tool_diffstats,
                converted_entries,
                converted_diffstats: current_tool_diffstats,
            },
        }
    }
}

#[derive(Debug, Default, Clone, Copy, PartialEq, Eq)]
pub(crate) enum TranscriptHydration {
    Loading,
    /// Summary content has arrived, but carries no stable message identity.
    Summary,
    Ready,
    #[default]
    Unavailable,
}

impl DashboardState {
    pub fn set_notification_cards(
        &mut self,
        cards: Option<
            mj_core::snapshot_map::SnapshotMap<String, mj_client::runtime_feed::NotificationCard>,
        >,
    ) {
        if self.published_cards == cards {
            return;
        }
        self.published_cards = cards;
        self.refresh_notification_cards();
    }

    /// Records the conversations the last frame drew; reports whether that
    /// changed the cards readers see.
    pub fn set_conversations_on_screen(
        &mut self,
        sessions: impl IntoIterator<Item = String>,
    ) -> bool {
        let sessions: BTreeSet<String> = sessions.into_iter().collect();
        if self.conversations_on_screen == sessions {
            return false;
        }
        self.conversations_on_screen = sessions;
        self.refresh_notification_cards()
    }

    /// Derives the cards every reader sees from the published ones and this
    /// client's read frontier. The daemon drops an Important entry once the
    /// session's receipt passes it; this client's receipt is usually ahead of
    /// the daemon's, so it applies the same rule (`NotificationStackEntry::
    /// is_unread`) to its own frontier instead of showing a card for a
    /// conversation it has already read. Call after anything that changes
    /// either input.
    pub(crate) fn refresh_notification_cards(&mut self) -> bool {
        let cards = self.published_cards.as_ref().map(|published| {
            let mut cards = published.clone();
            for (id, card) in published.iter() {
                // A conversation being read is read through everything, even
                // before the chat has received and acknowledged the event.
                let viewed_through = if self.conversations_on_screen.contains(id) {
                    u64::MAX
                } else {
                    self.state
                        .sessions
                        .get(id)
                        .map_or(0, |session| session.viewed_through_event_ordinal)
                };
                match card.unread_through(viewed_through) {
                    Some(std::borrow::Cow::Borrowed(_)) => {}
                    Some(std::borrow::Cow::Owned(card)) => {
                        cards.insert(id.clone(), card);
                    }
                    None => {
                        cards.remove(id);
                    }
                }
            }
            cards
        });
        // A skip follows the daemon's card, not this client's filtered view:
        // a card hidden only while its conversation is on screen keeps its
        // place behind the others.
        let published = &self.published_cards;
        self.notifications.prune_published_skips(|id| {
            published
                .as_ref()
                .is_some_and(|cards| cards.contains_key(id))
        });
        if self.notification_cards == cards {
            return false;
        }
        if let Some(cards) = &cards {
            for (id, detail) in self.session_details.iter_mut() {
                if let Some(NotificationDismissalState::Accepted {
                    target:
                        target @ (mj_core::attention::NotificationDismissal::Stack { .. }
                        | mj_core::attention::NotificationDismissal::Question(_)),
                    ..
                }) = &detail.notification_dismissal
                    && cards.get(id).and_then(|card| card.dismissal.as_ref()) != Some(target)
                {
                    detail.notification_dismissal = None;
                }
            }
            let previous = self.notification_cards.as_ref();
            self.notifications
                .errors
                .retain(|id, _| previous.and_then(|cards| cards.get(id)) == cards.get(id));
        }
        self.notification_cards = cards;
        true
    }

    pub fn set_session_attention_for(
        &mut self,
        session_id: &str,
        attention: mj_core::attention::SessionAttention,
    ) {
        if self.served_attention.get(session_id) != Some(&attention) {
            self.served_attention
                .insert(session_id.to_owned(), attention);
            self.rebuild_resume_rows();
        }
    }
    pub fn set_form_holders(
        &mut self,
        holders: mj_core::snapshot_map::SnapshotMap<String, String>,
    ) {
        self.form_holders = holders;
    }

    pub fn set_unread_frontiers(
        &mut self,
        frontiers: mj_core::snapshot_map::SnapshotMap<String, u64>,
    ) {
        self.unread_frontiers = frontiers;
    }

    pub fn set_notification_dismissals(
        &mut self,
        targets: mj_core::snapshot_map::SnapshotMap<
            String,
            mj_core::attention::NotificationDismissal,
        >,
    ) {
        for (id, detail) in self.session_details.iter_mut() {
            if let Some(NotificationDismissalState::Accepted { target, .. }) =
                &detail.notification_dismissal
                && matches!(
                    target,
                    mj_core::attention::NotificationDismissal::Failure(_)
                )
                && targets.get(id) != Some(target)
            {
                detail.notification_dismissal = None;
            }
        }
        if self.notification_cards.is_none() {
            self.notifications
                .errors
                .retain(|id, _| self.notification_dismissals.get(id) == targets.get(id));
        }
        self.notification_dismissals = targets.into();
    }
    pub fn set_session_attention(
        &mut self,
        attention: mj_core::snapshot_map::SnapshotMap<String, mj_core::attention::SessionAttention>,
    ) {
        if self.served_attention != attention {
            *self.served_attention = attention;
            self.rebuild_resume_rows();
        }
    }
    pub fn set_workspace_names(&mut self, names: BTreeMap<String, String>) {
        if self.workspace_names != names {
            self.workspace_names = names;
            self.rebuild_resume_rows();
        }
        let workspace_name = self
            .active_workspace_id
            .as_deref()
            .map(|id| self.workspace_display_name(id).to_owned())
            .unwrap_or_default();
        if self.workspace_name != workspace_name {
            self.workspace_name = workspace_name;
        }
        // Tabs are alphabetical, ignoring case like workspace name
        // uniqueness does; the id breaks ties so the order is stable.
        let mut order = self.workspace_names.iter().collect::<Vec<_>>();
        order.sort_by_cached_key(|(id, name)| (name.to_lowercase(), *id));
        self.workspace_order = order.into_iter().map(|(id, _)| id.clone()).collect();
    }

    pub fn set_workspace_name(&mut self, workspace_name: String) {
        if self.workspace_name != workspace_name {
            self.workspace_name = workspace_name;
        }
    }

    /// The `[notify]` section in force, for the host that emits notifications.
    pub fn notify_config(&self) -> &mj_core::config::NotifyConfig {
        &self.config.notify
    }

    pub fn set_config(&mut self, config: Config) {
        // Background saves return a fresh snapshot even when configuration
        // did not change. They must not close a dialog opened after submission.
        if *self.config == config {
            return;
        }
        self.quotas
            .retain(|id, _| config.enabled_profile(id).is_some());
        self.quota_refreshing
            .retain(|id| config.enabled_profile(id).is_some());
        // A `[keys]` edit takes effect with the reload that carried it, so the
        // bindings are rebuilt before the configuration they came from lands.
        self.keybinds = if self.simple_mode {
            mj_core::config::simple_keybinds()
        } else {
            config.keybinds()
        };
        let profiles_changed = self.config.profiles != config.profiles;
        *self.config = config;
        self.rebuild_resume_rows();
        if profiles_changed {
            self.invalidate_profile_login_statuses();
        } else {
            self.refresh_saved_archive_policy();
        }
        // A background refresh must not dismiss a newer interaction. Forms
        // retain their drafts; command availability reads the current config.
        self.clamp_selections();
        self.reconcile_new_wizard();
    }

    pub fn set_state(&mut self, mut state: State) {
        for (id, verdict) in self.session_verdicts.iter() {
            if let Some(record) = state.sessions.get(id)
                && record.published_mirror_at_ms != verdict.published_mirror_at_ms
            {
                let mut record = record.clone();
                record.published_mirror_at_ms = verdict.published_mirror_at_ms;
                state.sessions.insert(id.clone(), record);
            }
        }
        let stopped_by_suspend = self.subagents_stopped_by_suspend(&state);
        let mut changed_ids = self
            .durable_records
            .changes(&state.sessions)
            .map(|(id, _)| id.clone())
            .collect::<BTreeSet<_>>();
        // Local launch rows and optimistic presentation edits must also yield
        // to the authoritative snapshot, even when that snapshot is unchanged.
        changed_ids.extend(
            self.presented_records
                .changes(&self.state.sessions)
                .filter(|(id, _)| !self.native_agents.contains_key(*id))
                .map(|(id, _)| id.clone()),
        );
        #[cfg(test)]
        self.reconciliation_visits
            .set(self.reconciliation_visits.get() + changed_ids.len());
        let changed = changed_ids
            .into_iter()
            .map(|id| {
                let record = state.sessions.get(&id).cloned();
                (id, record)
            })
            .collect::<Vec<_>>();
        // A suspended session leaves the feed, which carries only live
        // sessions. A pinned pane that showed it says why it emptied, named
        // while the record is still here to name it.
        let unpinned_by_suspend = changed
            .iter()
            .filter(|(id, record)| {
                record.is_none()
                    && self.session_operation_kind(id) == Some(SessionOperationKind::Suspending)
                    && self
                        .pane_for_session(id)
                        .is_some_and(|pane| pane != self.browse_pane())
            })
            .map(|(id, _)| self.session_notice_name(id))
            .collect::<Vec<_>>();
        self.durable_records = state.sessions.clone();
        for (id, _) in self
            .state
            .environment_owners
            .changes(&state.environment_owners)
        {
            self.project_sources.remove(id);
        }
        let mut rows = self.state.sessions.clone();
        for (id, record) in &changed {
            if let Some(record) = record {
                rows.insert(id.clone(), record.clone());
            } else {
                rows.remove(id);
                if let Some(children) = self.native_by_owner.get(id) {
                    for child in children {
                        rows.remove(child);
                        self.session_details.remove(child);
                        self.project_sources.remove(child);
                    }
                }
                self.session_details.remove(id);
                self.project_sources.remove(id);
            }
        }
        state.sessions = rows;
        *self.state = state;
        self.apply_operation_projection();
        if self.navigation.retain_sessions(|id| {
            crate::dashboard_conversation::session_belongs_in_layout(
                &self.state,
                &self.native_agents,
                self.active_workspace_id.as_deref(),
                id,
            )
        }) {
            self.reconcile_pins();
            self.mark_layout_modified();
        }
        for name in unpinned_by_suspend {
            self.say_suspended_session_was_unpinned(&name);
        }
        for (id, record) in changed {
            if record
                .as_ref()
                .is_none_or(|record| !record.state.has_live_worker())
            {
                self.clear_session_unreachable(&id);
            }
            self.release_finished_conversation(&id);
            if let Some(record) = record {
                self.session_details
                    .entry(id)
                    .or_default()
                    .update_unread(record.viewed_through_event_ordinal);
            }
        }
        // After the projection, so the rows see the records the dashboard does.
        self.rebuild_resume_rows();
        self.clamp_selections();
        self.leave_subagents_stopped_by_suspend(stopped_by_suspend);
        self.presented_records = self.state.sessions.clone();
        self.refresh_notification_cards();
    }

    /// Replace the daemon's complete durable Move projection. Active intents
    /// are projected into the Sessions pane immediately, even when the latest
    /// session record is still stopped or provisioning; this keeps a moving
    /// row visible while the normal lifecycle feed catches up. Retained failed
    /// and cancelled intents stay attached to resume rows for explicit recovery.
    pub fn set_move_operations(&mut self, operations: impl IntoIterator<Item = MoveOperation>) {
        self.set_move_snapshot(
            operations
                .into_iter()
                .map(|operation| (operation.selection.session_id.clone(), operation))
                .collect(),
        );
    }

    pub fn set_move_snapshot(
        &mut self,
        operations: mj_core::snapshot_map::SnapshotMap<String, MoveOperation>,
    ) {
        let changes = self
            .move_operations
            .changes(&operations)
            .map(|(id, next)| (self.move_operations.get(id).cloned(), next.cloned()))
            .collect::<Vec<_>>();
        if changes.is_empty() {
            return;
        }
        let previous_active = changes
            .iter()
            .filter_map(|(previous, _)| previous.as_ref())
            .filter(|operation| operation.is_active())
            .map(|operation| {
                (
                    operation.selection.session_id.clone(),
                    operation.operation_id.clone(),
                )
            })
            .collect::<BTreeMap<_, _>>();
        self.move_operations = operations;
        let active = changes
            .iter()
            .filter_map(|(_, next)| next.as_ref())
            .filter(|operation| operation.is_active())
            .map(|operation| {
                (
                    operation.selection.session_id.clone(),
                    operation.operation_id.clone(),
                    operation.selection.profile_id.clone(),
                    operation.selection.target_template_id.clone(),
                    operation.created_at.clone(),
                )
            })
            .collect::<Vec<_>>();
        for (session_id, operation_id) in previous_active {
            let still_active = self
                .move_operations
                .get(&session_id)
                .is_some_and(|operation| operation.is_active());
            if !still_active
                && self
                    .session_operations
                    .get(&session_id)
                    .and_then(|operation| operation.operation_id.as_ref())
                    == Some(&operation_id)
            {
                self.finish_session_operation(&session_id);
            }
        }
        for (session_id, operation_id, profile_id, target_template_id, created_at) in active {
            if self.session_operation_kind(&session_id).is_none() {
                let started_at = chrono::DateTime::parse_from_rfc3339(&created_at)
                    .ok()
                    .map(|time| time.timestamp().max(0) as u64)
                    .unwrap_or_default();
                self.begin_session_operation_at(
                    session_id.clone(),
                    SessionOperationKind::Moving,
                    None,
                    started_at,
                );
            }
            if let (Some(profile_id), Some(target_template_id)) = (profile_id, target_template_id) {
                self.set_resume_destination(&session_id, profile_id, target_template_id);
            }
            self.set_session_operation_identity(&session_id, Some(operation_id), true);
        }
        self.rebuild_resume_rows();
        self.clamp_selections();
    }

    pub fn begin_session_operation(
        &mut self,
        session_id: String,
        kind: SessionOperationKind,
        placeholder: Option<SessionRecord>,
    ) {
        let started_at_epoch_seconds = SystemTime::now()
            .duration_since(UNIX_EPOCH)
            .unwrap_or_default()
            .as_secs();
        self.begin_session_operation_at(session_id, kind, placeholder, started_at_epoch_seconds);
    }

    pub fn begin_session_operation_at(
        &mut self,
        session_id: String,
        kind: SessionOperationKind,
        placeholder: Option<SessionRecord>,
        started_at_epoch_seconds: u64,
    ) {
        self.begin_session_operation_at_with_id(
            session_id,
            kind,
            placeholder,
            started_at_epoch_seconds,
            None,
            true,
        );
    }

    pub fn begin_session_operation_at_with_id(
        &mut self,
        session_id: String,
        kind: SessionOperationKind,
        placeholder: Option<SessionRecord>,
        started_at_epoch_seconds: u64,
        operation_id: Option<String>,
        cancellable: bool,
    ) {
        let placeholder = placeholder.or_else(|| self.session_record(&session_id).cloned());
        self.session_operations.insert(
            session_id,
            SessionOperationDisplay {
                kind,
                operation_id,
                cancellable,
                started_at_epoch_seconds,
                placeholder,
                active_stages: BTreeMap::new(),
                resume_destination: None,
            },
        );
        self.apply_operation_projection();
        self.rebuild_resume_rows();
        self.clamp_selections();
    }

    pub fn replace_session_operation_stages(
        &mut self,
        session_id: &str,
        stages: impl IntoIterator<Item = (ProvisionStage, u64)>,
    ) {
        if let Some(operation) = self.session_operations.get_mut(session_id) {
            operation.active_stages = stages.into_iter().collect();
        }
    }

    pub fn set_session_operation_identity(
        &mut self,
        session_id: &str,
        operation_id: Option<String>,
        cancellable: bool,
    ) {
        if let Some(operation) = self.session_operations.get_mut(session_id) {
            operation.operation_id = operation_id;
            operation.cancellable = cancellable;
        }
    }

    /// Record the profile/target a resume is moving `session_id` to, so its
    /// in-flight "Resuming" row shows the destination rather than the
    /// session's pre-resume profile/target. A finished or unknown operation
    /// is left alone.
    pub fn set_resume_destination(
        &mut self,
        session_id: &str,
        profile_id: String,
        target_template_id: String,
    ) {
        if let Some(operation) = self.session_operations.get_mut(session_id) {
            operation.resume_destination = Some((profile_id, target_template_id));
        }
    }

    pub fn finish_session_operation(&mut self, session_id: &str) {
        let preview_finished = self
            .session_operations
            .remove(session_id)
            .is_some_and(|operation| operation.placeholder.is_some());
        if (preview_finished && !self.durable_records.contains_key(session_id))
            || self
                .state
                .sessions
                .get(session_id)
                .is_some_and(|session| session.id.starts_with("pending-"))
        {
            self.state.sessions.remove(session_id);
        }
        self.release_finished_conversation(session_id);
        self.rebuild_resume_rows();
        self.clamp_selections();
    }

    /// A lifecycle ending releases its pane and therefore its selection in
    /// the same transition. A manually selected historical row may still be
    /// inspected without trying to attach to a stopped worker.
    fn release_finished_conversation(&mut self, session_id: &str) {
        if (self.pane_session_is_suspended(session_id)
            || !self.state.sessions.contains_key(session_id))
            && let Some(pane) = self.pane_for_session(session_id)
        {
            if pane != self.browse_pane() && self.state.sessions.contains_key(session_id) {
                self.release_suspended_pane(pane, session_id);
            } else {
                self.set_pane_session(pane, None);
            }
        }
    }

    pub fn session_operation_kind(&self, session_id: &str) -> Option<SessionOperationKind> {
        self.session_operations
            .get(session_id)
            .map(|operation| operation.kind)
    }

    /// Whether the daemon still owns an active Move intent for this session.
    /// Surfaces use this to keep the transition row while intermediate durable
    /// records (Stopped/Provisioning/Running) catch up.
    pub fn move_prompt_origins(&self) -> Vec<(String, String, Option<bool>)> {
        self.move_operations
            .values()
            .map(|operation| {
                let terminal = match operation.phase {
                    mj_core::state::MovePhase::Completed => Some(true),
                    mj_core::state::MovePhase::Failed | mj_core::state::MovePhase::Cancelled => {
                        Some(false)
                    }
                    _ => None,
                };
                (
                    operation.selection.session_id.clone(),
                    operation.operation_id.clone(),
                    terminal,
                )
            })
            .collect()
    }
    pub fn move_operation_active(&self, session_id: &str) -> bool {
        self.move_operations
            .get(session_id)
            .is_some_and(|operation| operation.is_active())
    }

    fn apply_operation_projection(&mut self) {
        for (session_id, operation) in self.session_operations.iter() {
            if let Some(placeholder) = &operation.placeholder {
                self.state
                    .sessions
                    .entry(session_id.clone())
                    .or_insert_with(|| placeholder.clone());
            }
        }
    }

    /// The profiles of `config` billed per use: their quota report says so, or
    /// their harness implies it (OpenCode reports no allowance). A profile whose
    /// billing neither decides counts as a subscription.
    pub(crate) fn usage_priced_profiles(
        &self,
        config: &mj_core::config::Config,
    ) -> std::collections::BTreeSet<String> {
        use mj_client::quota::QuotaBilling;
        config
            .enabled_profiles()
            .filter(|(id, profile)| {
                ProfileQuota::billing_for(profile.kind, self.quotas.get(*id)) == QuotaBilling::Usage
            })
            .map(|(id, _)| id.to_owned())
            .collect()
    }

    pub fn set_quotas(&mut self, quotas: BTreeMap<String, ProfileQuota>) {
        self.quota_refreshing.retain(|id| !quotas.contains_key(id));
        self.quotas = quotas;
        self.clamp_selections();
        self.refresh_review_choices();
    }

    /// Show what the daemon says about quota. The daemon is the only process
    /// that probes, so this replaces what was held rather than merging into
    /// it: the reports, and which profiles it is asking a provider about now.
    pub fn set_quota_snapshot(&mut self, snapshot: mj_client::quota::QuotaSnapshot) {
        self.quotas = snapshot.reports;
        self.quota_refreshing = snapshot.probing;
        self.quota_preferred = snapshot.preferred_profiles;
        self.clamp_selections();
        self.refresh_review_choices();
    }

    pub fn apply_quota(&mut self, quota: ProfileQuota) {
        self.quota_refreshing.remove(&quota.profile_id);
        self.quotas.insert(quota.profile_id.clone(), quota);
        self.clamp_selections();
        self.refresh_review_choices();
    }

    /// Install the daemon's storage verdicts, replacing what was held.
    pub fn set_target_storage(&mut self, views: Vec<mj_core::targets::storage::TargetStorageView>) {
        self.target_storage = views;
    }

    /// The filesystems a session writes to, with the daemon's verdict on
    /// each: its worker root, workspace, staged profile home and `/tmp`.
    pub(crate) fn session_filesystems(
        &self,
        session_id: &str,
    ) -> Vec<(
        &mj_core::targets::storage::TargetStorageView,
        &mj_core::targets::storage::FilesystemView,
    )> {
        let Some(record) = self.state.sessions.get(session_id) else {
            return Vec::new();
        };
        let Some(locator) = record.target.as_ref() else {
            return Vec::new();
        };
        let paths = mj_core::targets::storage::session_storage_paths(
            locator,
            session_id,
            self.state
                .checkout(session_id)
                .ok()
                .and_then(|checkout| checkout.project_directory().map(|path| path.to_path_buf()))
                .as_deref(),
        );
        let Some(view) = self
            .target_storage
            .iter()
            .find(|view| view.host == paths.host)
        else {
            return Vec::new();
        };
        let mut filesystems: Vec<(_, &mj_core::targets::storage::FilesystemView)> = Vec::new();
        for path in paths.all().filter(|path| !path.is_empty()) {
            if let Some(filesystem) = view.filesystem_for(path)
                && !filesystems
                    .iter()
                    .any(|(_, known)| known.space.mount == filesystem.space.mount)
            {
                filesystems.push((view, filesystem));
            }
        }
        filesystems
    }

    /// "disk full: …" while one of the session's own filesystems is full.
    pub(crate) fn session_storage_problem(&self, session_id: &str) -> Option<String> {
        let record = self.state.sessions.get(session_id)?;
        let paths = mj_core::targets::storage::session_storage_paths(
            record.target.as_ref()?,
            session_id,
            self.state
                .checkout(session_id)
                .ok()?
                .project_directory()
                .map(|path| path.to_path_buf())
                .as_deref(),
        );
        self.target_storage
            .iter()
            .find(|view| view.host == paths.host)?
            .problem_for(paths.all())
    }

    pub fn set_host_capacities(&mut self, capacities: Vec<RuntimeHostCapacity>) {
        if self.capacity_details.values().eq(&capacities) {
            return;
        }
        let affected = self
            .capacity_details
            .values()
            .chain(&capacities)
            .flat_map(|detail| detail.reading.target_ids.iter().cloned())
            .collect::<Vec<_>>();
        self.capacity_details = capacities
            .into_iter()
            .map(|detail| (detail.reading.id.clone(), detail))
            .collect();
        self.capacity_index = self
            .capacity_index
            .min(self.capacity_details.len().saturating_sub(1));
        self.refresh_wizard_resource_limits(&affected);
    }

    /// Replace dashboard detail with the controller's durable logical-session
    /// projection. Unread is a count of logical agent messages with content
    /// added after the last detach cursor, never a count of stream chunks.
    pub fn apply_materialized_session(&mut self, session: &MaterializedSession) {
        let viewed_through_event_ordinal = self
            .state
            .sessions
            .get(&session.session_id)
            .map_or(0, |record| record.viewed_through_event_ordinal);
        let previous = self.take_projection_cache(&session.session_id);
        self.apply_prepared_materialized_session(
            PreparedMaterializedSessionDetail::from_materialized(
                session.clone(),
                viewed_through_event_ordinal,
                previous,
            ),
        );
    }

    /// Hands the last projection's per-item results to the next projection,
    /// which runs off the UI task. A projection that never comes back, or one
    /// that arrives too late to apply, only costs the next one a full rescan.
    pub fn take_projection_cache(&mut self, session_id: &str) -> MaterializedProjectionCache {
        self.session_details
            .get_mut(session_id)
            .map(|detail| {
                detail.transcript_hydration = TranscriptHydration::Loading;
                std::mem::take(&mut detail.projection)
            })
            .unwrap_or_default()
    }

    pub fn apply_prepared_materialized_session(
        &mut self,
        prepared: PreparedMaterializedSessionDetail,
    ) -> bool {
        let session_id = prepared.session_id.clone();
        let through = self
            .state
            .sessions
            .get(&session_id)
            .map_or(0, |session| session.viewed_through_event_ordinal);
        let detail = self.session_details.entry(session_id.clone()).or_default();
        if detail
            .materialized_applied_event_ordinal
            .is_some_and(|current| prepared.applied_event_ordinal < current)
        {
            return false;
        }
        detail.materialized_applied_event_ordinal = Some(prepared.applied_event_ordinal);
        detail.current_turn_started_at = prepared.current_turn_started_at;
        detail.legacy_awaiting_input = prepared.legacy_awaiting_input;
        if matches!(&detail.notification_dismissal,
            Some(NotificationDismissalState::Accepted { target: mj_core::attention::NotificationDismissal::Question(_), ordinal }) if prepared.applied_event_ordinal >= *ordinal)
        {
            detail.notification_dismissal = None;
        }
        detail.last_activity_at_ms = prepared.last_activity_at_ms;
        detail.last_agent_message = prepared.last_agent_message;
        detail.last_user_message = prepared.last_user_message;
        detail.last_agent_message_follows_last_user = prepared.last_agent_message_follows_last_user;
        detail.latest_agent_activity_after_last_user =
            prepared.latest_agent_activity_after_last_user;
        detail.agent_message_latest_content_ordinals =
            prepared.agent_message_latest_content_ordinals;
        detail.unread_agent_messages = prepared.unread_agent_messages;
        detail.interruption_event_ordinals = prepared.interruption_event_ordinals;
        detail.unread_interruptions = prepared.unread_interruptions;
        // The replaced transcript owns every converted entry and rendered
        // line of the previous projection, so it is freed off the loop.
        crate::retire::retire((
            detail.transcript.replace(prepared.transcript),
            std::mem::replace(&mut detail.projection, prepared.projection),
        ));
        detail.transcript_hydration = TranscriptHydration::Ready;
        detail.queued_prompts = prepared.queued_prompts;
        detail.pending_elicitations = prepared.pending_elicitations;
        detail.pending_elicitations_applied_event_ordinal = Some(prepared.applied_event_ordinal);
        detail.update_unread(through);
        self.rebuild_resume_rows();
        true
    }

    /// Apply the small startup projection while leaving transcript hydration
    /// pending for the live session's complete snapshot.
    pub fn apply_prepared_materialized_session_summary(
        &mut self,
        prepared: PreparedMaterializedSessionSummary,
    ) -> bool {
        let session_id = prepared.session_id.clone();
        let through = self
            .state
            .sessions
            .get(&session_id)
            .map_or(0, |session| session.viewed_through_event_ordinal);
        let detail = self.session_details.entry(session_id.clone()).or_default();
        if detail
            .materialized_applied_event_ordinal
            .is_some_and(|current| {
                prepared.applied_event_ordinal < current
                    || (prepared.applied_event_ordinal == current && detail.transcript.is_some())
            })
        {
            return false;
        }
        // Summary text has no stable identity; an older cached projection
        // cannot name this newer message until full hydration catches up.
        detail.transcript_hydration = TranscriptHydration::Summary;
        detail.materialized_applied_event_ordinal = Some(prepared.applied_event_ordinal);
        detail.current_turn_started_at = prepared.current_turn_started_at;
        detail.last_activity_at_ms = prepared.last_activity_at_ms;
        detail.last_agent_message = prepared.last_agent_message;
        detail.last_user_message = prepared.last_user_message;
        detail.last_agent_message_follows_last_user = prepared.last_agent_message_follows_last_user;
        detail.latest_agent_activity_after_last_user = None;
        detail.agent_message_latest_content_ordinals =
            prepared.agent_message_latest_content_ordinals;
        detail.unread_agent_messages = prepared.unread_agent_messages;
        detail.interruption_event_ordinals = prepared.interruption_event_ordinals;
        detail.unread_interruptions = prepared.unread_interruptions;
        detail.update_unread(through);
        self.rebuild_resume_rows();
        true
    }

    pub(crate) fn notification_dismissal_pending(&self, session_id: &str) -> bool {
        self.session_details
            .get(session_id)
            .is_some_and(|detail| detail.notification_dismissal.is_some())
    }

    pub(crate) fn notification_dismissal_target(
        &self,
        session_id: &str,
    ) -> Option<mj_core::attention::NotificationDismissal> {
        self.notification_dismissals.get(session_id).cloned()
    }

    pub(crate) fn begin_dismiss_notification(&mut self) -> crate::DashboardAction {
        // While the resume dialog is open, `d` acts on its selected row only;
        // a native or archive row must not fall through to the dashboard
        // selection behind the dialog.
        let target = if matches!(self.mode, crate::Mode::ResumeDialog(_)) {
            self.resume_command_session_id()
        } else {
            self.command_session_id()
        };
        let Some(session_id) = target.map(str::to_owned) else {
            return crate::DashboardAction::None;
        };
        self.begin_dismiss_notification_for(&session_id)
            .unwrap_or(crate::DashboardAction::None)
    }

    /// Starts the dismissal of one session's current notification, unless one
    /// is already being submitted for it.
    pub(crate) fn begin_dismiss_notification_for(
        &mut self,
        session_id: &str,
    ) -> Option<crate::DashboardAction> {
        if self.notification_dismissal_pending(session_id) {
            return None;
        }
        let target = self.submit_notification_dismissal(session_id)?;
        Some(crate::DashboardAction::DismissNotification {
            session_id: session_id.to_owned(),
            target,
        })
    }

    /// Marks the session's current notification as being dismissed and
    /// returns its target, or `None` when it has nothing to dismiss. Every
    /// dismissal starts here, so its result is matched against this mark.
    pub(crate) fn submit_notification_dismissal(
        &mut self,
        session_id: &str,
    ) -> Option<mj_core::attention::NotificationDismissal> {
        let target = self.notification_dismissal_target(session_id)?;
        self.submit_notification_target(session_id, target.clone());
        Some(target)
    }

    pub(crate) fn submit_notification_target(
        &mut self,
        session_id: &str,
        target: mj_core::attention::NotificationDismissal,
    ) {
        let detail = self
            .session_details
            .entry(session_id.to_owned())
            .or_default();
        detail.notification_dismissal = Some(NotificationDismissalState::Submitting(target));
        self.notifications.errors.remove(session_id);
    }

    pub fn notification_dismissal_finished(
        &mut self,
        session_id: &str,
        target: mj_core::attention::NotificationDismissal,
        result: Result<u64, String>,
    ) {
        let applied = self.apply_notification_dismissal(session_id, target, result);
        // A read dismissal advanced the local receipt.
        self.refresh_notification_cards();
        match applied {
            Some(Ok(())) => self.set_notice("Notification dismissed."),
            Some(Err(error)) => {
                self.set_notice(format!("Could not dismiss notification: {error}"));
            }
            None => {}
        }
    }

    /// The results of one "Clear notifications": each applied as a single
    /// dismissal is, then one notice, so a later success cannot hide an
    /// earlier failure.
    pub fn notifications_dismissed(
        &mut self,
        results: Vec<(
            String,
            mj_core::attention::NotificationDismissal,
            Result<u64, String>,
        )>,
    ) {
        let mut cleared = 0usize;
        let mut failures = Vec::new();
        for (session_id, target, result) in results {
            match self.apply_notification_dismissal(&session_id, target, result) {
                Some(Ok(())) => cleared += 1,
                Some(Err(error)) => failures.push(error),
                None => {}
            }
        }
        // A read dismissal advanced local receipts.
        self.refresh_notification_cards();
        let count = |n| crate::widgets::counted(n, "notification", "notifications");
        match failures.as_slice() {
            [] if cleared == 0 => {}
            [] => self.set_notice(format!("Cleared {}.", count(cleared))),
            [first, ..] if cleared == 0 => self.set_notice(format!(
                "Could not dismiss {}: {first}",
                count(failures.len())
            )),
            [first, ..] => self.set_notice(format!(
                "Cleared {}; could not dismiss {}: {first}",
                count(cleared),
                failures.len()
            )),
        }
    }

    /// Applies one dismissal result to the session it was submitted for.
    /// `None` when the notification has since changed and the result no
    /// longer applies.
    fn apply_notification_dismissal(
        &mut self,
        session_id: &str,
        target: mj_core::attention::NotificationDismissal,
        result: Result<u64, String>,
    ) -> Option<Result<(), String>> {
        let detail = self.session_details.get_mut(session_id)?;
        let current = match &detail.notification_dismissal {
            Some(NotificationDismissalState::Submitting(current))
            | Some(NotificationDismissalState::Accepted {
                target: current, ..
            }) => current == &target,
            None => false,
        };
        if !current {
            return None;
        }
        match result {
            Ok(ordinal) => {
                if matches!(
                    target,
                    mj_core::attention::NotificationDismissal::Failure(_)
                ) {
                    detail.notification_dismissal = (self.notification_dismissals.get(session_id)
                        == Some(&target))
                    .then_some(NotificationDismissalState::Accepted { target, ordinal });
                } else if matches!(
                    target,
                    mj_core::attention::NotificationDismissal::ReadThrough(_)
                ) {
                    detail.update_unread(ordinal);
                    if let Some(record) = self.state.sessions.get_mut(session_id) {
                        record.viewed_through_event_ordinal =
                            record.viewed_through_event_ordinal.max(ordinal);
                    }
                    // The daemon persisted the receipt before replying, so a
                    // read dismissal is complete now. Waiting for a worker
                    // projection would block a parked session forever.
                    detail.notification_dismissal = None;
                } else if let Some(cards) = &self.notification_cards {
                    // The replacement card can arrive either before or after
                    // the acknowledgement, without its transcript being loaded.
                    detail.notification_dismissal = (cards
                        .get(session_id)
                        .and_then(|card| card.dismissal.as_ref())
                        == Some(&target))
                    .then_some(NotificationDismissalState::Accepted { target, ordinal });
                } else {
                    // A question dismissal completes only once the worker's
                    // command reaches the projection.
                    detail.notification_dismissal = detail
                        .materialized_applied_event_ordinal
                        .is_none_or(|applied| applied < ordinal)
                        .then_some(NotificationDismissalState::Accepted { target, ordinal });
                }
                Some(Ok(()))
            }
            Err(error) => {
                detail.notification_dismissal = None;
                self.notifications
                    .errors
                    .insert(session_id.to_owned(), error.clone());
                Some(Err(error))
            }
        }
    }

    pub fn set_current_step_start(&mut self, session_id: &str, timestamp_ms: Option<i64>) {
        let timestamp_ms = timestamp_ms.and_then(|value| u64::try_from(value).ok());
        let changed = self
            .session_details
            .entry(session_id.to_owned())
            .or_default()
            .current_step_started_at_ms
            != timestamp_ms;
        if changed {
            self.session_details
                .get_mut(session_id)
                .expect("session detail was just inserted")
                .current_step_started_at_ms = timestamp_ms;
        }
    }

    /// The session's harness kind, for harness-specific readings of its state.
    pub fn session_harness_kind(&self, session_id: &str) -> Option<mj_core::config::HarnessKind> {
        self.state
            .sessions
            .get(session_id)
            .map(|record| record.harness_kind)
    }

    /// Record what a session is doing beyond its turn clock, so a row can say
    /// that an idle agent still has a command of its own running.
    pub fn set_session_activity(
        &mut self,
        session_id: &str,
        activity: mj_client::usage_format::SessionActivity,
    ) {
        let changed = self
            .session_details
            .entry(session_id.to_owned())
            .or_default()
            .activity
            != activity;
        if changed {
            self.session_details
                .get_mut(session_id)
                .expect("session detail was just inserted")
                .activity = activity;
        }
    }

    /// The session's current model and effort as its worker reports them, for
    /// the session menu's top line.
    pub fn set_session_current_config(
        &mut self,
        session_id: &str,
        model: Option<String>,
        effort: Option<String>,
    ) {
        let detail = self
            .session_details
            .entry(session_id.to_owned())
            .or_default();
        let model = model.map(Arc::from);
        let effort = effort.map(Arc::from);
        if detail.current_model != model || detail.current_effort != effort {
            detail.current_model = model;
            detail.current_effort = effort;
        }
    }

    /// The current open question target, if the worker located one.
    pub fn set_question_message(
        &mut self,
        session_id: &str,
        target: Option<String>,
        supports_open_request: bool,
    ) {
        let detail = self
            .session_details
            .entry(session_id.to_owned())
            .or_default();
        detail.question_message = target;
        detail.supports_open_request = supports_open_request;
    }

    pub fn question_message(&self, session_id: &str) -> Option<&str> {
        if let Some(entry) = self
            .notification_cards
            .as_ref()
            .and_then(|cards| cards.get(session_id))
            .and_then(mj_client::runtime_feed::NotificationCard::shown_question)
        {
            return match &entry.message {
                mj_core::attention::EntryMessage::Found(id) => Some(id.as_str()),
                mj_core::attention::EntryMessage::Locating
                | mj_core::attention::EntryMessage::None => None,
            };
        }

        self.session_details
            .get(session_id)
            .and_then(|detail| detail.question_message.as_deref())
    }

    /// Record whether the controller can currently reach a session's relay
    /// worker. An unreachable session renders its summary band red.
    pub fn set_session_connectivity(&mut self, session_id: &str, connected: bool) {
        if connected {
            self.unreachable_sessions.remove(session_id);
        } else {
            self.unreachable_sessions.insert(session_id.to_owned());
        }
    }

    /// Replace the review projection published by the controller. The full
    /// replacement is intentional: a missing session means its review closed
    /// and must disappear from every row immediately.
    pub fn set_session_reviews(
        &mut self,
        reviews: impl IntoIterator<Item = mj_client::review::RuntimeReviewView>,
    ) {
        let mut next: BTreeMap<String, Vec<mj_client::review::RuntimeReviewView>> = BTreeMap::new();
        for review in reviews {
            next.entry(review.session_id.clone())
                .or_default()
                .push(review);
        }
        *self.session_reviews = next;
    }

    /// The authoritative reviews currently open for a session, in the order
    /// the daemon published them.
    pub(crate) fn session_reviews(
        &self,
        session_id: &str,
    ) -> &[mj_client::review::RuntimeReviewView] {
        self.session_reviews
            .get(session_id)
            .map_or(&[], Vec::as_slice)
    }

    /// Project the existing summary/projection task owners into hydration
    /// status. Missing content alone never means a request is running.
    pub fn sync_transcript_hydration(&mut self, pending: &std::collections::BTreeSet<String>) {
        let mut changes = Vec::new();
        for id in pending {
            if !self.session_details.contains_key(id) {
                changes.push((id.clone(), TranscriptHydration::Loading));
            }
        }
        for (id, detail) in self.session_details.iter() {
            let next = match (detail.transcript_hydration, pending.contains(id)) {
                (TranscriptHydration::Unavailable, true) => Some(TranscriptHydration::Loading),
                (TranscriptHydration::Loading, false) => Some(TranscriptHydration::Unavailable),
                _ => None,
            };
            if let Some(next) = next {
                changes.push((id.clone(), next));
            }
        }
        for (id, next) in changes {
            self.session_details
                .entry(id)
                .or_default()
                .transcript_hydration = next;
        }
    }

    pub fn mark_transcript_unavailable(&mut self, session_id: &str) {
        let detail = self
            .session_details
            .entry(session_id.to_string())
            .or_default();
        if detail.transcript_hydration != TranscriptHydration::Unavailable {
            detail.transcript_hydration = TranscriptHydration::Unavailable;
        }
    }

    pub fn apply_queued_prompts(
        &mut self,
        session_id: &str,
        queued_prompts: Vec<mj_core::relay::QueuedPrompt>,
    ) {
        let changed = self
            .session_details
            .entry(session_id.to_owned())
            .or_default()
            .queued_prompts
            .len()
            != queued_prompts.len();
        if changed {
            self.session_details
                .get_mut(session_id)
                .expect("session detail was just inserted")
                .queued_prompts = queued_prompts;
        } else if let Some(detail) = self.session_details.get_mut(session_id) {
            detail.queued_prompts = queued_prompts;
        }
    }

    pub fn patch_checkpoint_archive_sizes(&mut self, sizes: BTreeMap<String, Option<u64>>) {
        if sizes.is_empty() {
            return;
        }
        for (id, size) in sizes {
            if size.is_some() {
                self.checkpoint_archive_sizes.insert(id, size);
            } else {
                self.checkpoint_archive_sizes.remove(&id);
            }
        }
        self.rebuild_resume_rows();
    }

    pub fn apply_checkpoint_archive_sizes(&mut self, sizes: BTreeMap<String, Option<u64>>) {
        if *self.checkpoint_archive_sizes != sizes {
            self.checkpoint_archive_sizes = sizes.into();
            self.rebuild_resume_rows();
        }
    }

    /// Installs the process-wide notifications bar, so every view reports
    /// through one shared slot.
    pub fn share_notices(&mut self, notices: Notices) {
        self.notices = notices;
    }

    pub fn set_notice(&mut self, notice: impl Into<String>) {
        self.notices.set(notice);
    }

    pub fn set_failure_notice(&mut self, notice: impl Into<String>) {
        self.notices.set_failure(notice);
    }

    pub fn replace_notice_if(&mut self, expected: &str, replacement: impl Into<String>) -> bool {
        self.notices.replace_if(expected, replacement)
    }

    pub fn clear_notice(&mut self) {
        self.notices.clear();
    }

    /// The current shared notice, if any.
    pub fn notice(&self) -> Option<String> {
        self.notices.current()
    }

    /// Says which daemon this dashboard is using: `published` is the
    /// `build_version` of the daemon that answered the keep-alive's last
    /// refresh, or `None` when none answered. The Workspaces pane stamps it
    /// on its bottom border, under the client's own build on the top one, so
    /// a screenshot shows both. Answers whether the stamp changed.
    pub fn set_daemon_build(&mut self, published: Option<&str>) -> bool {
        let stamps = match published {
            None => Vec::new(),
            Some(published) => mj_client::build_identity::BuildIdentity::parse(published)
                .map_or_else(
                    // A build this client cannot read is still named.
                    |_| vec![format!("daemon {published}")],
                    |build| build.daemon_stamps(),
                ),
        };
        let changed = self.daemon_stamps != stamps;
        self.daemon_stamps = stamps;
        changed
    }
}

#[cfg(test)]
mod tests;

impl DashboardState {
    pub fn set_session_cpu(
        &mut self,
        cpu: mj_core::snapshot_map::SnapshotMap<String, mj_client::runtime_feed::SessionCpuView>,
    ) {
        self.session_cpu = cpu.into();
    }
}
