//! Keyed runtime publications. A cursor belongs to one daemon incarnation.

use std::collections::{BTreeMap, BTreeSet};
use std::sync::Arc;

use anyhow::{Result, ensure};
use mj_core::config::Config;
use mj_core::native_agent::NativeAgentSummary;
use mj_core::snapshot_map::{SharedSnapshot, SnapshotMap};
use mj_core::state::{MaterializedSession, MoveOperation, ProjectionWindow, SessionRecord};
use mj_core::subagent::SubagentMetadata;
use mj_core::transcript::TranscriptItem;
use serde::{Deserialize, Serialize};

use crate::daemon::{RuntimeLifecycleView, RuntimeNotice, RuntimeSessionView};
use crate::review::RuntimeReviewView;

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct RuntimeCursor {
    /// Durable alert frontier acknowledged by this client.
    #[serde(default)]
    pub alert_sequence: u64,
    pub incarnation: String,
    pub sequence: u64,
    /// Families whose historical session rows belong to this cursor's view.
    #[serde(default, skip_serializing_if = "BTreeSet::is_empty")]
    pub subagent_parents: BTreeSet<String>,
}

/// One atomic runtime snapshot used to start a replica without another download.
#[derive(Debug, Clone, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct RuntimeBootstrap {
    pub cursor: RuntimeCursor,
    pub projection: RuntimeProjection,
}

impl RuntimeBootstrap {
    pub fn into_replica(self) -> RuntimeReplica {
        RuntimeReplica {
            cursor: Some(self.cursor),
            projection: self.projection,
        }
    }
}

/// Session facts and action offers from the daemon's capture.
#[derive(Debug, Clone, Copy, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(default)]
pub struct SessionVerdict {
    pub transition: Option<mj_core::state::SessionTransitionKind>,
    pub transition_failure: Option<mj_core::state::SessionTransitionKind>,
    pub live_dashboard: bool,
    pub needs_person: bool,
    pub move_queue_held: bool,
    #[serde(default)]
    pub move_retry: bool,
    pub idle: bool,
    pub working: bool,
    #[serde(default, skip_serializing_if = "std::ops::Not::not")]
    pub review_working: bool,
    pub active_work: bool,
    pub unfinished: bool,
    pub interrupt: bool,
    #[serde(skip_serializing_if = "std::ops::Not::not")]
    pub interrupt_shell: bool,
    pub interrupt_member: bool,
    pub interrupt_all: bool,
    pub interrupt_count: usize,
    pub stop: SessionOffer,
    pub restart: SessionOffer,
    pub move_session: SessionOffer,
    pub change_workspace: SessionOffer,
    pub container_settings: SessionOffer,
    pub resume: SessionOffer,
    #[serde(skip_serializing_if = "std::ops::Not::not")]
    pub recovery_available: bool,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub published_mirror_at_ms: Option<i64>,
    pub working_children: usize,
    #[serde(default)]
    pub working_descendants: usize,
    pub unfinished_children: usize,
}

#[derive(Debug, Clone, Copy, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum SessionOffer {
    #[default]
    Hidden,
    Ready,
    MoveQueueHeld,
    Transitioning,
    TransitionFailed,
    OperationInProgress,
    NoRecoveryCopy,
    NoOtherWorkspace,
    Active,
    MoveEnvironmentRetained,
}

impl SessionOffer {
    pub const fn offered(self) -> bool {
        matches!(self, Self::Ready)
    }
}

#[derive(Debug, Clone, Default, PartialEq, Serialize, Deserialize)]
pub struct RuntimeProjection {
    #[serde(default)]
    pub subagent_parents: BTreeSet<String>,
    /// Legacy ordering shared with one-shot management responses.
    pub revision: u64,
    pub records: SnapshotMap<String, SessionRecord>,
    #[serde(default, skip_serializing_if = "SnapshotMap::is_empty")]
    pub environment_owners: SnapshotMap<String, String>,
    pub subagents: SnapshotMap<String, SubagentMetadata>,
    pub sessions: SnapshotMap<String, RuntimeSessionView>,
    #[serde(default)]
    pub verdicts: SnapshotMap<String, SessionVerdict>,
    pub moves: SnapshotMap<String, MoveOperation>,
    pub native_agents: SnapshotMap<String, NativeAgentSummary>,
    #[serde(default)]
    pub session_cpu: SnapshotMap<String, SessionCpuView>,
    pub metadata: RuntimeMetadata,
    /// Each live session's transcript tail. Never part of a snapshot frame:
    /// sixty tails can be hundreds of megabytes. A client fetches the tails it
    /// needs at its cursor, then follows them through deltas.
    #[serde(skip)]
    pub transcripts: SnapshotMap<String, SessionTail>,
}

impl RuntimeProjection {
    /// Publish row detail for live work and the families the client has opened.
    /// Compact relationship metadata remains available for counts/navigation.
    pub fn for_subagent_parents(&self, parents: &BTreeSet<String>) -> Self {
        ScopedProjection::new(self, parents.clone()).projection
    }
}

/// A projection scoped to opened families, with the inputs its selection read.
/// [`Self::advance`] scopes a later publication from what changed between the
/// two, so a terminal's poll costs its changes rather than the whole history.
#[derive(Debug, Clone)]
pub struct ScopedProjection {
    pub projection: RuntimeProjection,
    selection: ScopeSelection,
}

/// What decides membership besides each session's own record and relation.
#[derive(Debug, Clone)]
struct ScopeSelection {
    /// Sessions with an active lifecycle or move operation.
    operations: BTreeSet<String>,
    /// The opened parents and all of their ancestors.
    ancestors: BTreeSet<String>,
}

impl ScopeSelection {
    fn of(full: &RuntimeProjection, parents: &BTreeSet<String>) -> Self {
        let operations = full
            .metadata
            .lifecycles
            .iter()
            .map(|operation| operation.session_id.clone())
            .chain(
                full.moves
                    .iter()
                    .filter(|(_, operation)| operation.is_active())
                    .map(|(id, _)| id.clone()),
            )
            .collect();
        let mut ancestors = parents.clone();
        for parent in parents {
            let mut id = parent.as_str();
            let mut seen = BTreeSet::new();
            while seen.insert(id.to_owned()) {
                let Some(relation) = full.subagents.get(id) else {
                    break;
                };
                ancestors.insert(relation.parent_session_id.clone());
                id = &relation.parent_session_id;
            }
        }
        Self {
            operations,
            ancestors,
        }
    }

    fn keeps(&self, full: &RuntimeProjection, parents: &BTreeSet<String>, id: &str) -> bool {
        let Some(record) = full.records.get(id) else {
            return false;
        };
        let relation = full.subagents.get(id);
        let in_family =
            relation.is_some_and(|relation| parents.contains(&relation.parent_session_id));
        let live = match relation {
            None => record.state != mj_core::state::SessionState::Stopped,
            Some(_) => !matches!(
                record.state,
                mj_core::state::SessionState::Stopped | mj_core::state::SessionState::Parked
            ),
        };
        // Notification membership is the daemon's served answer, including
        // stopped sessions that have no live Sessions-pane row.
        let notification = relation.is_none()
            && full
                .metadata
                .session_attention
                .get(id)
                .is_some_and(|attention| {
                    matches!(
                        attention,
                        mj_core::attention::SessionAttention::NeedsInput
                            | mj_core::attention::SessionAttention::Important
                            | mj_core::attention::SessionAttention::Failed
                            | mj_core::attention::SessionAttention::Unreachable
                    )
                });
        notification
            || self.operations.contains(id)
            || (!record.archived && (live || in_family || self.ancestors.contains(id)))
    }
}

/// Relationships stay for counts and navigation unless their session is
/// archived. A lifecycle can retain an archived row; its relationship stays
/// too, so clients still recognize it as a child throughout cleanup.
fn keeps_relation(full: &RuntimeProjection, id: &str, row_kept: bool) -> bool {
    row_kept || full.records.get(id).is_some_and(|record| !record.archived)
}

impl ScopedProjection {
    pub fn new(full: &RuntimeProjection, parents: BTreeSet<String>) -> Self {
        let selection = ScopeSelection::of(full, &parents);
        let mut result = full.clone();
        result.records = full
            .records
            .filtered(|id, _| selection.keeps(full, &parents, id));
        result.subagent_parents = parents;
        let kept = &result.records;
        result.environment_owners = full
            .environment_owners
            .filtered(|id, _| kept.contains_key(id));
        result
            .subagents
            .retain(|id, _| keeps_relation(full, id, kept.contains_key(id)));
        result.sessions = full
            .sessions
            .filtered(|id, view| result.records.contains_key(id) && !view.materialized_only);
        result.verdicts = full.verdicts.filtered(|id, _| {
            kept.contains_key(id)
                || full
                    .native_agents
                    .get(id)
                    .is_some_and(|v| kept.contains_key(&v.agent.owner_session_id))
        });
        result.moves = full.moves.filtered(|id, _| result.records.contains_key(id));
        result.session_cpu = full
            .session_cpu
            .filtered(|id, _| result.records.contains_key(id));
        result.transcripts = full
            .transcripts
            .filtered(|id, _| result.records.contains_key(id));
        result.native_agents = full
            .native_agents
            .filtered(|_, agent| result.records.contains_key(&agent.agent.owner_session_id));
        Self {
            projection: result,
            selection,
        }
    }

    /// Scope `after` given that `self` scopes `before`. Only sessions whose
    /// rows or selection inputs changed are visited, and unchanged rows keep
    /// their shared tree nodes, so a delta from `self` costs what changed.
    pub fn advance(&self, before: &RuntimeProjection, after: &RuntimeProjection) -> Self {
        let parents = &self.projection.subagent_parents;
        let selection = ScopeSelection::of(after, parents);
        let mut result = self.projection.clone();
        result.revision = after.revision;
        result.metadata = after.metadata.clone();

        let mut candidates = BTreeSet::new();
        candidates.extend(before.records.changes(&after.records).map(|(id, _)| id));
        candidates.extend(before.subagents.changes(&after.subagents).map(|(id, _)| id));
        candidates.extend(
            before
                .metadata
                .session_attention
                .changes(&after.metadata.session_attention)
                .map(|(id, _)| id),
        );
        candidates.extend(
            self.selection
                .operations
                .symmetric_difference(&selection.operations),
        );
        candidates.extend(
            self.selection
                .ancestors
                .symmetric_difference(&selection.ancestors),
        );
        let mut moved = BTreeSet::new();
        for id in candidates {
            let keep = selection.keeps(after, parents, id);
            if result.records.contains_key(id) != keep {
                moved.insert(id.clone());
            }
            result.records.copy_entry(&after.records, id, keep);
            result
                .subagents
                .copy_entry(&after.subagents, id, keeps_relation(after, id, keep));
        }

        let records = &result.records;
        follow_records(
            &mut result.environment_owners,
            &before.environment_owners,
            &after.environment_owners,
            records,
            &moved,
        );
        for id in before
            .sessions
            .changes(&after.sessions)
            .map(|(id, _)| id)
            .chain(&moved)
        {
            let keep = records.contains_key(id)
                && after
                    .sessions
                    .get(id)
                    .is_some_and(|view| !view.materialized_only);
            result.sessions.copy_entry(&after.sessions, id, keep);
        }
        follow_records(
            &mut result.moves,
            &before.moves,
            &after.moves,
            records,
            &moved,
        );
        follow_records(
            &mut result.session_cpu,
            &before.session_cpu,
            &after.session_cpu,
            records,
            &moved,
        );
        follow_records(
            &mut result.transcripts,
            &before.transcripts,
            &after.transcripts,
            records,
            &moved,
        );
        let owned = moved
            .iter()
            .map(|owner| mj_core::native_agent::owner_view_id_prefix(owner))
            .collect::<Vec<_>>();
        let agents = before
            .native_agents
            .changes(&after.native_agents)
            .map(|(id, _)| id)
            .chain(
                owned
                    .iter()
                    .flat_map(|prefix| after.native_agents.keys_with_prefix(prefix)),
            )
            .collect::<BTreeSet<_>>();
        for id in agents {
            let keep = after
                .native_agents
                .get(id)
                .is_some_and(|agent| records.contains_key(&agent.agent.owner_session_id));
            result
                .native_agents
                .copy_entry(&after.native_agents, id, keep);
        }
        for id in before
            .verdicts
            .changes(&after.verdicts)
            .map(|(id, _)| id)
            .chain(&moved)
            .chain(
                owned
                    .iter()
                    .flat_map(|prefix| after.verdicts.keys_with_prefix(prefix)),
            )
            .chain(
                owned
                    .iter()
                    .flat_map(|prefix| before.verdicts.keys_with_prefix(prefix)),
            )
        {
            let keep = records.contains_key(id)
                || after
                    .native_agents
                    .get(id)
                    .is_some_and(|v| records.contains_key(&v.agent.owner_session_id));
            result.verdicts.copy_entry(&after.verdicts, id, keep);
        }
        Self {
            projection: result,
            selection,
        }
    }
}

/// Bring a per-session map to `after` for sessions whose entry changed or
/// whose record entered or left the scope.
fn follow_records<T: Clone + PartialEq>(
    scoped: &mut SnapshotMap<String, T>,
    before: &SnapshotMap<String, T>,
    after: &SnapshotMap<String, T>,
    records: &SnapshotMap<String, SessionRecord>,
    moved: &BTreeSet<String>,
) {
    let changed = before
        .changes(after)
        .map(|(id, _)| id)
        .chain(moved)
        .collect::<BTreeSet<_>>();
    for id in changed {
        scoped.copy_entry(after, id, records.contains_key(id));
    }
}

/// The daemon's hard container budget for one probed deployment host.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct RuntimeContainerCapacity {
    pub target_ids: Vec<String>,
    pub capacity: mj_core::state::HostContainerCapacity,
}

/// One host or fleet and whether the daemon owes it a manual refresh.
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct RuntimeHostCapacity {
    pub reading: mj_core::targets::HostCapacityRow,
    pub refreshing: bool,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub disk_total_bytes: Option<u64>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub last_1h: Option<mj_core::targets::CapacityWindowSummary>,
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct NotificationCard {
    /// Time of the oldest visible item.
    #[serde(default)]
    pub since_ms: i64,
    pub badge: mj_core::attention::NotificationKind,
    /// Visible entries, oldest first.
    pub entries: Vec<mj_core::attention::NotificationStackEntry>,
    pub dismissal: Option<mj_core::attention::NotificationDismissal>,
    pub holder: Option<String>,
    pub form: Option<CardForm>,
}

impl NotificationCard {
    /// Time of the oldest entry or form on the card; 0 when it has none.
    pub fn oldest_item_ms(&self) -> i64 {
        self.entries
            .iter()
            .map(|entry| entry.completed_at_ms)
            .chain(self.form.iter().map(|form| form.raised_at_ms))
            .min()
            .unwrap_or(0)
    }

    /// The card as seen by a reader whose receipt is `viewed_through`: entries
    /// that reader no longer owes are dropped. `None` when that leaves no entry
    /// and no form. A card that loses nothing is returned borrowed.
    pub fn unread_through(&self, viewed_through: u64) -> Option<std::borrow::Cow<'_, Self>> {
        if self
            .entries
            .iter()
            .all(|entry| entry.is_unread(viewed_through))
        {
            return Some(std::borrow::Cow::Borrowed(self));
        }
        let mut card = self.clone();
        card.entries.retain(|entry| entry.is_unread(viewed_through));
        if card.entries.is_empty() && card.form.is_none() {
            return None;
        }
        card.since_ms = card.oldest_item_ms();
        Some(std::borrow::Cow::Owned(card))
    }

    /// Stack messages belong to the card session; only the live form uses its holder.
    /// `item` is the oldest-first entry index, with the form after the entries.
    pub fn item_destination<'a>(&'a self, session: &'a str, item: usize) -> &'a str {
        if self.form.is_some() && item >= self.entries.len() {
            self.holder.as_deref().unwrap_or(session)
        } else {
            session
        }
    }

    /// The durable notify-once key shared by the ledger and delayed alerts.
    pub fn item_identity(&self, session: &str, item: usize) -> Option<String> {
        use mj_core::attention::EntryMessage;
        let identity = if let Some(entry) = self.entries.get(item) {
            match &entry.message {
                EntryMessage::Locating => return None,
                EntryMessage::Found(id) => serde_json::json!(["message", session, id]),
                EntryMessage::None => {
                    serde_json::json!(["completion", session, entry.completed_ordinal])
                }
            }
        } else if item == self.entries.len() {
            let form = self.form.as_ref()?;
            // An unknown raise time is not an identity: keying it with 0 would
            // make a just-answered form look like a new one and alert again.
            if form.raised_at_ms == 0 {
                return None;
            }
            serde_json::json!([
                "form",
                self.item_destination(session, item),
                form.request_id,
                form.raised_at_ms
            ])
        } else {
            return None;
        };
        Some(identity.to_string())
    }

    /// The newest shown stack question, even when a live form shares the card.
    pub fn shown_question(&self) -> Option<&mj_core::attention::NotificationStackEntry> {
        if !matches!(
            self.dismissal,
            Some(mj_core::attention::NotificationDismissal::Stack { .. })
        ) {
            return None;
        }
        self.entries
            .iter()
            .rev()
            .find(|entry| entry.kind == mj_core::attention::NotificationKind::NeedsInput)
    }
}

/// Form provenance is explicit because harness request IDs are opaque.
#[derive(Debug, Clone, Copy, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum CardFormSource {
    /// Older publishers did not distinguish requests from notification projections.
    #[default]
    Unknown,
    Elicitation,
    Native,
    ReviewFindings,
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct CardForm {
    #[serde(default)]
    pub source: CardFormSource,
    #[serde(default)]
    pub raised_at_ms: i64,
    pub request_id: String,
    pub message: String,
}

impl CardForm {
    pub fn elicitation(
        request: &mj_core::elicitation::ElicitationRequest,
        raised_at_ms: i64,
    ) -> Self {
        Self {
            source: CardFormSource::Elicitation,
            raised_at_ms,
            request_id: request.id.clone(),
            message: request.message.clone(),
        }
    }

    /// Native input is a notification projection served through its owner's
    /// quick reply, rather than an elicitation on the owner chat.
    pub fn native(
        source: &str,
        generation: u64,
        request: &str,
        raised_at_ms: i64,
        message: String,
    ) -> Self {
        Self {
            source: CardFormSource::Native,
            raised_at_ms,
            request_id: format!("native.{}:{source}.{generation}.{request}", source.len()),
            message,
        }
    }

    pub fn review_findings(reviewer: &str, raised_at_ms: i64, message: String) -> Self {
        Self {
            source: CardFormSource::ReviewFindings,
            raised_at_ms,
            request_id: format!("review-verdict.{reviewer}.findings"),
            message,
        }
    }

    /// Native input and completed findings are notification projections,
    /// rather than an elicitation that the content session's chat can answer.
    #[must_use]
    pub fn requires_elicitation(&self) -> bool {
        self.source == CardFormSource::Elicitation
    }

    #[must_use]
    pub fn is_native(&self) -> bool {
        self.source == CardFormSource::Native
    }
}

/// A notify-once decision persisted alongside the Web Push item identity.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct AlertEvent {
    pub sequence: u64,
    /// Durable item key, used to verify it is still published after a delay.
    #[serde(default)]
    pub identity: String,
    pub destination: String,
    pub session_title: String,
    pub text: String,
    pub kind: mj_core::attention::NotificationKind,
}

/// Configuration and bounded active-operation views are separate from history.
#[derive(Debug, Clone, Default, PartialEq, Serialize, Deserialize)]
pub struct RuntimeMetadata {
    /// Events after the requesting client cursor; empty on initial attach.
    #[serde(default)]
    pub alert_events: Vec<AlertEvent>,
    #[serde(default)]
    pub alert_high_sequence: u64,
    /// Absent on daemons that do not publish cards.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub notification_cards: Option<SnapshotMap<String, NotificationCard>>,
    #[serde(default)]
    pub unread_frontiers: SnapshotMap<String, u64>,
    #[serde(default)]
    pub notification_dismissals: SnapshotMap<String, mj_core::attention::NotificationDismissal>,
    /// Whose form the person answers for each row: the session itself takes
    /// precedence over a descendant holding a person-owned form.
    #[serde(default)]
    pub form_holders: SnapshotMap<String, String>,
    pub session_attention: SnapshotMap<String, mj_core::attention::SessionAttention>,
    #[serde(default)]
    pub operator_presence: mj_core::state::OperatorPresence,
    #[serde(default)]
    pub profile_capabilities:
        SharedSnapshot<mj_core::profile_capabilities::ProfileCapabilitiesSnapshot>,
    pub config: SharedSnapshot<Config>,
    #[serde(default)]
    pub availability: SharedSnapshot<crate::availability::RuntimeAvailability>,
    /// The ids in `config.targets` that the daemon supplied as default
    /// candidates rather than the user's file naming them. `Config` never
    /// serializes this set (it is not file content), so the feed carries it
    /// beside the config. The daemon owns the origin; a client installs it
    /// with [`RuntimeMetadata::installed_config`] and never recomputes it.
    /// A daemon that predates the field sends none, which leaves every
    /// target looking user-written.
    #[serde(default)]
    pub default_targets: std::collections::BTreeSet<String>,
    /// The remembered new-session choices; flattened so the wire keeps its
    /// per-preference keys.
    #[serde(flatten)]
    pub launch_preferences: mj_core::state::LaunchPreferences,
    pub workspace_names: BTreeMap<String, String>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub workspaces: Vec<mj_core::workspace::WorkspaceRecord>,
    #[serde(default, skip_serializing_if = "SnapshotMap::is_empty")]
    pub container_sizes: SnapshotMap<String, mj_core::state::HostContainerSize>,
    /// The browser reads this directly from the capture. Native paths may
    /// contain bytes JSON cannot represent.
    #[serde(skip)]
    pub mount_history: SnapshotMap<String, Vec<std::path::PathBuf>>,
    pub lifecycles: Vec<RuntimeLifecycleView>,
    pub reviews: Vec<RuntimeReviewView>,
    pub notices: Vec<RuntimeNotice>,
    /// Requests to change the dashboard made on the person's behalf, newest
    /// last. Bounded like `notices`; see [`crate::ui_request`].
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub ui_requests: Vec<crate::ui_request::UiRequest>,
    /// The daemon's quota reports. The daemon is the only prober.
    #[serde(default)]
    pub quotas: SharedSnapshot<crate::quota::QuotaSnapshot>,
    /// Free space on each target host, and whether it is full. The daemon's
    /// storage board is the only judge; a daemon that predates the field
    /// sends none.
    #[serde(default)]
    pub storage: SharedSnapshot<Vec<mj_core::targets::storage::TargetStorageView>>,
    /// CPU, memory and filesystem readings from the daemon capacity service.
    #[serde(default)]
    pub host_capacities: SharedSnapshot<Vec<RuntimeHostCapacity>>,
    /// Hard container headroom for each probed deployment host. The daemon
    /// includes in-memory resume and move reservations; terminal surfaces
    /// must not recompute this from records they happen to have loaded.
    #[serde(default)]
    pub container_capacities: SharedSnapshot<BTreeMap<String, RuntimeContainerCapacity>>,
    /// What new-session defaults are chosen from. The feed carries only live
    /// sessions, but the defaults follow every session, stopped ones too.
    #[serde(default)]
    pub launch_recency: SharedSnapshot<Vec<LaunchRecency>>,
    /// Latest interactive launch on the daemon host, independent of session history.
    #[serde(default)]
    pub recent_launch: Option<mj_core::go::RecentLaunch>,
    /// The daemon's Restart verdict; surfaces warn before replacing these containers.
    #[serde(default)]
    pub container_upgrade_sessions: std::collections::BTreeSet<String>,
    /// Sessions whose stored launch request can be retried through Resume.
    #[serde(default, skip_serializing_if = "std::collections::BTreeSet::is_empty")]
    pub failed_launch_retries: std::collections::BTreeSet<String>,
}

impl RuntimeMetadata {
    /// The configuration a client installs: the published config with the
    /// daemon's default-candidate set.
    pub fn installed_config(&self) -> Config {
        let mut config = (*self.config).clone();
        config.default_targets = self.default_targets.clone();
        config
    }
}

/// The newest creation time among the sessions launched with one project,
/// profile and target.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct LaunchRecency {
    pub bundle_id: String,
    pub last_profile: String,
    pub target_template_id: String,
    pub newest_created_at: String,
}

/// One [`LaunchRecency`] per project, profile and target that any session
/// used. A creation time that does not parse ranks below every other.
pub fn launch_recency(records: &SnapshotMap<String, SessionRecord>) -> Vec<LaunchRecency> {
    let created = |record: &SessionRecord| {
        chrono::DateTime::parse_from_rfc3339(&record.created_at)
            .ok()
            .map(|timestamp| timestamp.timestamp_millis())
    };
    let mut newest = BTreeMap::<(&str, &str, &str), &SessionRecord>::new();
    for record in records.values() {
        let key = (
            record.bundle_id.as_str(),
            record.last_profile.as_str(),
            record.target_template_id.as_str(),
        );
        newest
            .entry(key)
            .and_modify(|held| {
                if created(record) > created(held) {
                    *held = record;
                }
            })
            .or_insert(record);
    }
    newest
        .into_iter()
        .map(
            |((bundle_id, last_profile, target_template_id), record)| LaunchRecency {
                bundle_id: bundle_id.to_owned(),
                last_profile: last_profile.to_owned(),
                target_template_id: target_template_id.to_owned(),
                newest_created_at: record.created_at.clone(),
            },
        )
        .collect()
}

/// Where an item sits in a transcript: its creating ordinal, then its stable
/// id. The store reads transcripts in this order.
pub type TailKey = (u64, String);

/// The newest part of one session's transcript, as the daemon publishes it.
///
/// Items are shared with the daemon's live projection: an item that did not
/// change keeps its `Arc` from one version to the next, so comparing two
/// versions, applying a change, and dropping an old version all cost what
/// changed rather than the whole tail.
#[derive(Debug, Clone, PartialEq)]
pub struct SessionTail {
    /// Latest person-authored transcript position, retained before trimming items
    /// or clearing the header. Clients consume served attention, not this watermark.
    pub latest_user_position: Option<u64>,
    /// The session's projection without its transcript.
    pub header: MaterializedSession,
    pub window: ProjectionWindow,
    pub items: SnapshotMap<TailKey, Arc<TranscriptItem>>,
}

impl SessionTail {
    /// The newest `limit` items of a published projection. `window` describes
    /// what `materialized.transcript` already leaves out.
    pub fn of(materialized: &MaterializedSession, window: &ProjectionWindow, limit: usize) -> Self {
        let mut tail = Self {
            latest_user_position: materialized.latest_person_position(),
            header: transcript_header(materialized),
            window: window.clone(),
            items: SnapshotMap::new(),
        };
        tail.publish(materialized, window, limit);
        tail
    }

    /// Bring this tail to a newly published projection. Items whose `Arc` is
    /// unchanged are not touched; an item with a new `Arc` but equal content
    /// keeps the old one, so a projection reloaded from the store reports
    /// only the items whose content differs.
    pub fn publish(
        &mut self,
        materialized: &MaterializedSession,
        window: &ProjectionWindow,
        limit: usize,
    ) {
        self.latest_user_position = materialized.latest_person_position();
        let start = materialized.transcript.len().saturating_sub(limit);
        // The daemon calls this for every view it publishes, so it walks the
        // held items and the published ones side by side in key order, and
        // allocates only for what changed. The published transcript is
        // already in this order but for ties, which the sort settles.
        let mut kept = materialized.transcript[start..].iter().collect::<Vec<_>>();
        kept.sort_by(|left, right| tail_key(left).cmp(&tail_key(right)));
        let mut gone = Vec::new();
        let mut changed = Vec::new();
        let mut held = self.items.iter().peekable();
        for item in kept {
            let key = tail_key(item);
            while let Some((held_key, _)) =
                held.next_if(|(held_key, _)| (held_key.0, held_key.1.as_str()) < key)
            {
                gone.push(held_key.clone());
            }
            match held.next_if(|(held_key, _)| (held_key.0, held_key.1.as_str()) == key) {
                // `Arc` equality compares pointers first, then contents.
                Some((_, held_item)) if held_item == item => {}
                _ => changed.push(item),
            }
        }
        gone.extend(held.map(|(key, _)| key.clone()));
        for key in gone {
            self.items.remove(&key);
        }
        for item in changed {
            self.items
                .insert((item.position, item.stable_id.clone()), Arc::clone(item));
        }
        let header_changed = !same_header(&self.header, materialized);
        if header_changed {
            self.header = transcript_header(materialized);
        }
        let window = ProjectionWindow {
            omitted_items: window.omitted_items + start,
            ..window.clone()
        };
        if self.window != window {
            self.window = window;
        }
    }

    /// The projection this tail stands for, transcript included.
    pub fn materialized(&self) -> MaterializedSession {
        let mut materialized = self.header.clone();
        materialized.transcript = self.items.values().cloned().collect();
        materialized
    }

    /// What turns `before` into this tail. `None` before means the receiver
    /// holds nothing yet, which a delta never assumes: see
    /// [`TranscriptChange::Refetch`].
    pub fn change_from(&self, before: &Self) -> TranscriptChange {
        let mut upserts = Vec::new();
        let mut removes = Vec::new();
        for (key, entry) in before.items.changes(&self.items) {
            match entry {
                Some(item) => upserts.push(Arc::clone(item)),
                None => removes.push(key.clone()),
            }
        }
        TranscriptChange::Items(TranscriptItems {
            header: (before.header != self.header).then(|| Box::new(self.header.clone())),
            window: (before.window != self.window).then(|| self.window.clone()),
            upserts,
            removes,
        })
    }

    fn apply(&mut self, change: TranscriptItems) {
        let TranscriptItems {
            header,
            window,
            upserts,
            removes,
        } = change;
        if let Some(header) = header {
            self.header = *header;
        }
        for key in removes {
            self.items.remove(&key);
        }
        for item in upserts {
            self.items
                .insert((item.position, item.stable_id.clone()), item);
        }
        if let Some(window) = window {
            self.window = window;
        }
    }
}

fn tail_key(item: &TranscriptItem) -> (u64, &str) {
    (item.position, item.stable_id.as_str())
}

/// The parts of a projection a tail keeps besides its items.
fn transcript_header(materialized: &MaterializedSession) -> MaterializedSession {
    let MaterializedSession {
        session_id,
        applied_event_ordinal,
        applied_event_digest,
        last_activity_at_ms,
        execution,
        session_title,
        configuration,
        transcript: _,
        queued_prompts,
        pending_elicitations,
        active_turn,
        last_turn_outcome,
        last_command_result,
    } = materialized;
    MaterializedSession {
        session_id: session_id.clone(),
        applied_event_ordinal: *applied_event_ordinal,
        applied_event_digest: applied_event_digest.clone(),
        last_activity_at_ms: *last_activity_at_ms,
        execution: *execution,
        session_title: session_title.clone(),
        configuration: configuration.clone(),
        transcript: Vec::new(),
        queued_prompts: queued_prompts.clone(),
        pending_elicitations: pending_elicitations.clone(),
        active_turn: active_turn.clone(),
        last_turn_outcome: last_turn_outcome.clone(),
        last_command_result: last_command_result.clone(),
    }
}

fn same_header(header: &MaterializedSession, materialized: &MaterializedSession) -> bool {
    header.session_id == materialized.session_id
        && header.applied_event_ordinal == materialized.applied_event_ordinal
        && header.applied_event_digest == materialized.applied_event_digest
        && header.last_activity_at_ms == materialized.last_activity_at_ms
        && header.execution == materialized.execution
        && header.session_title == materialized.session_title
        && header.configuration == materialized.configuration
        && header.queued_prompts == materialized.queued_prompts
        && header.pending_elicitations == materialized.pending_elicitations
        && header.active_turn == materialized.active_turn
        && header.last_turn_outcome == materialized.last_turn_outcome
        && header.last_command_result == materialized.last_command_result
}

/// A session's whole tail at one feed cursor, answered on request.
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
#[serde(tag = "kind", rename_all = "snake_case")]
pub enum SessionTailReply {
    Tail {
        #[serde(serialize_with = "serialize_client_projection")]
        header: Box<MaterializedSession>,
        window: ProjectionWindow,
        /// Oldest first.
        items: Vec<Arc<TranscriptItem>>,
    },
    /// The session has no projection at that cursor.
    NoTail,
    /// The daemon no longer holds that cursor; take a new snapshot first.
    ResetRequired,
}

impl SessionTailReply {
    pub fn of(tail: &SessionTail) -> Self {
        Self::Tail {
            header: Box::new(tail.header.clone()),
            window: tail.window.clone(),
            items: tail.items.values().cloned().collect(),
        }
    }
}

impl SessionTail {
    /// A tail received whole, keeping each item's `Arc`.
    pub fn from_parts(
        header: MaterializedSession,
        window: ProjectionWindow,
        items: Vec<Arc<TranscriptItem>>,
    ) -> Self {
        let mut map = SnapshotMap::new();
        for item in items {
            map.insert((item.position, item.stable_id.clone()), item);
        }
        Self {
            header,
            window,
            items: map,
            latest_user_position: None,
        }
    }
}

/// Item changes to one session's tail between two feed versions.
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct TranscriptItems {
    #[serde(default, skip_serializing_if = "Option::is_none")]
    #[serde(serialize_with = "serialize_client_projection")]
    pub header: Option<Box<MaterializedSession>>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub window: Option<ProjectionWindow>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub upserts: Vec<Arc<TranscriptItem>>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub removes: Vec<TailKey>,
}

/// What a delta says about one session's transcript tail.
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
#[serde(tag = "kind", rename_all = "snake_case")]
pub enum TranscriptChange {
    /// Apply these changes to the tail held at the delta's starting cursor.
    Items(TranscriptItems),
    /// The change was too large to send: drop the held tail and fetch it again.
    Refetch,
    /// The session no longer publishes a tail.
    Removed,
}

impl TranscriptChange {
    pub fn is_empty(&self) -> bool {
        matches!(self, Self::Items(items)
            if items.header.is_none() && items.window.is_none()
                && items.upserts.is_empty() && items.removes.is_empty())
    }
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(tag = "state", rename_all = "snake_case")]
pub enum SessionCpuView {
    Measured {
        usage: mj_core::cpu_usage::SessionCpuUsage,
    },
    Unavailable {
        reason: String,
    },
}

pub type KeyChanges<T> = Vec<(String, Option<T>)>;

#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct RuntimeDelta {
    pub revision: Option<u64>,
    pub records: KeyChanges<SessionRecord>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub environment_owners: KeyChanges<String>,
    pub subagents: KeyChanges<SubagentMetadata>,
    pub sessions: KeyChanges<RuntimeSessionView>,
    #[serde(default)]
    pub verdicts: KeyChanges<SessionVerdict>,
    pub moves: KeyChanges<MoveOperation>,
    pub native_agents: KeyChanges<NativeAgentSummary>,
    #[serde(default)]
    pub session_cpu: KeyChanges<SessionCpuView>,
    pub metadata: Option<RuntimeMetadata>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub transcripts: Vec<(String, TranscriptChange)>,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub enum RuntimeFrame {
    Snapshot {
        cursor: RuntimeCursor,
        projection: Box<RuntimeProjection>,
    },
    Delta {
        from: RuntimeCursor,
        cursor: RuntimeCursor,
        changes: Box<RuntimeDelta>,
    },
    ResetRequired,
}

impl RuntimeDelta {
    pub fn between(before: &RuntimeProjection, after: &RuntimeProjection) -> Self {
        Self {
            revision: (before.revision != after.revision).then_some(after.revision),
            records: changes(&before.records, &after.records),
            environment_owners: changes(&before.environment_owners, &after.environment_owners),
            subagents: changes(&before.subagents, &after.subagents),
            sessions: changes(&before.sessions, &after.sessions),
            verdicts: changes(&before.verdicts, &after.verdicts),
            moves: changes(&before.moves, &after.moves),
            native_agents: changes(&before.native_agents, &after.native_agents),
            session_cpu: changes(&before.session_cpu, &after.session_cpu),
            metadata: (before.metadata != after.metadata).then(|| after.metadata.clone()),
            transcripts: before
                .transcripts
                .changes(&after.transcripts)
                .map(|(id, tail)| {
                    let change = match (tail, before.transcripts.get(id)) {
                        (Some(tail), Some(held)) => tail.change_from(held),
                        // A tail the receiver cannot hold yet is fetched, not
                        // sent whole inside a delta.
                        (Some(_), None) => TranscriptChange::Refetch,
                        (None, _) => TranscriptChange::Removed,
                    };
                    (id.clone(), change)
                })
                .collect(),
        }
    }

    pub fn is_empty(&self) -> bool {
        self.revision.is_none()
            && self.records.is_empty()
            && self.environment_owners.is_empty()
            && self.subagents.is_empty()
            && self.sessions.is_empty()
            && self.verdicts.is_empty()
            && self.moves.is_empty()
            && self.native_agents.is_empty()
            && self.session_cpu.is_empty()
            && self.metadata.is_none()
            && self.transcripts.is_empty()
    }

    fn apply(self, projection: &mut RuntimeProjection) {
        if let Some(revision) = self.revision {
            projection.revision = revision;
        }
        apply_keys(&mut projection.records, self.records);
        apply_keys(&mut projection.environment_owners, self.environment_owners);
        apply_keys(&mut projection.subagents, self.subagents);
        apply_keys(&mut projection.sessions, self.sessions);
        apply_keys(&mut projection.verdicts, self.verdicts);
        apply_keys(&mut projection.moves, self.moves);
        apply_keys(&mut projection.native_agents, self.native_agents);
        apply_keys(&mut projection.session_cpu, self.session_cpu);
        if let Some(metadata) = self.metadata {
            projection.metadata = metadata;
        }
        // Only the tails this receiver holds are followed; the others are
        // fetched when needed, at a cursor of their own.
        for (id, change) in self.transcripts {
            match change {
                TranscriptChange::Items(items) => {
                    if let Some(tail) = projection.transcripts.get_mut(&id) {
                        tail.apply(items);
                    }
                }
                TranscriptChange::Refetch | TranscriptChange::Removed => {
                    projection.transcripts.remove(&id);
                }
            }
        }
    }
}

fn changes<T: Clone + PartialEq>(
    before: &SnapshotMap<String, T>,
    after: &SnapshotMap<String, T>,
) -> KeyChanges<T> {
    before
        .changes(after)
        .map(|(id, value)| (id.clone(), value.cloned()))
        .collect()
}

fn apply_keys<T: Clone>(map: &mut SnapshotMap<String, T>, changes: KeyChanges<T>) {
    for (id, value) in changes {
        match value {
            Some(value) => {
                map.insert(id, value);
            }
            None => {
                map.remove(&id);
            }
        }
    }
}

#[derive(Default)]
pub struct RuntimeReplica {
    pub cursor: Option<RuntimeCursor>,
    pub projection: RuntimeProjection,
}

impl RuntimeReplica {
    /// Validate the entire cursor before applying any part of a publication.
    pub fn apply(&mut self, frame: RuntimeFrame) -> Result<bool> {
        match frame {
            RuntimeFrame::Snapshot { cursor, projection } => {
                let acknowledged = self
                    .cursor
                    .as_ref()
                    .map_or(self.projection.metadata.alert_high_sequence, |cursor| {
                        cursor.alert_sequence
                    });
                self.projection = *projection;
                self.projection.metadata.alert_events.retain(|event| {
                    event.sequence > acknowledged && event.sequence <= cursor.alert_sequence
                });
                self.cursor = Some(cursor);
                Ok(true)
            }
            RuntimeFrame::Delta {
                from,
                cursor,
                changes,
            } => {
                if self.cursor.as_ref() == Some(&cursor) {
                    self.projection.metadata.alert_events.clear();
                    return Ok(false);
                }
                ensure!(self.cursor.as_ref() == Some(&from), "runtime cursor gap");
                ensure!(
                    from.incarnation == cursor.incarnation
                        && (from.sequence < cursor.sequence
                            || (from.sequence == cursor.sequence
                                && from.alert_sequence < cursor.alert_sequence)),
                    "invalid runtime cursor transition"
                );
                self.projection.metadata.alert_events.clear();
                changes.apply(&mut self.projection);
                self.projection.metadata.alert_events.retain(|event| {
                    event.sequence > from.alert_sequence && event.sequence <= cursor.alert_sequence
                });
                self.cursor = Some(cursor);
                Ok(true)
            }
            RuntimeFrame::ResetRequired => {
                self.projection.metadata.alert_events.clear();
                self.cursor = None;
                Ok(false)
            }
        }
    }
}

/// Older clients strictly decode the shared internal outcome inside projections.
pub(crate) fn serialize_client_projection<T: Serialize, S: serde::Serializer>(
    projection: &T,
    serializer: S,
) -> Result<S::Ok, S::Error> {
    let mut value = serde_json::to_value(projection).map_err(serde::ser::Error::custom)?;
    if let Some(outcome) = value
        .get_mut("last_turn_outcome")
        .and_then(serde_json::Value::as_object_mut)
    {
        outcome.remove("answered_through");
    }
    value.serialize(serializer)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn shown_question_survives_a_live_form_on_the_same_card() {
        let question = mj_core::attention::NotificationStackEntry {
            completed_at_ms: 1,
            completed_ordinal: 7,
            kind: mj_core::attention::NotificationKind::NeedsInput,
            message: mj_core::attention::EntryMessage::None,
        };
        let card = NotificationCard {
            since_ms: 1,
            badge: mj_core::attention::NotificationKind::NeedsInput,
            entries: vec![question.clone()],
            dismissal: Some(mj_core::attention::NotificationDismissal::Stack { revision: 1 }),
            holder: Some("child".into()),
            form: Some(CardForm {
                source: CardFormSource::Elicitation,
                raised_at_ms: 2,
                request_id: "request".into(),
                message: "child form".into(),
            }),
        };
        assert_eq!(card.shown_question(), Some(&question));
        let wire: NotificationCard =
            serde_json::from_slice(&serde_json::to_vec(&card).unwrap()).unwrap();
        assert_eq!(wire.item_destination("parent", 0), "parent");
        assert_eq!(wire.item_destination("parent", 1), "child");
        assert!(wire.item_identity("parent", 1).is_some());
        let mut unknown = wire.clone();
        unknown.form.as_mut().unwrap().raised_at_ms = 0;
        assert_eq!(
            unknown.item_identity("parent", 1),
            None,
            "a form with an unknown raise time has no notify identity"
        );
        assert!(unknown.item_identity("parent", 0).is_some());
    }

    fn cursor(incarnation: &str, sequence: u64) -> RuntimeCursor {
        RuntimeCursor {
            alert_sequence: 0,
            incarnation: incarnation.into(),
            sequence,
            subagent_parents: Default::default(),
        }
    }

    fn session(id: &str) -> RuntimeSessionView {
        RuntimeSessionView {
            materialized: None,
            materialized_only: false,
            attention: Default::default(),
            policy_config_keys: Vec::new(),
            session_id: id.into(),
            projection_ordinal: 0,
            projection_digest: String::new(),
            operational: None,
            latest_credential_sync_signal: None,
            connected: false,
            error: None,
        }
    }

    #[test]
    fn ownership_only_delta_reaches_scoped_replica_and_ignores_hidden_rows() {
        let mut before = RuntimeProjection::default();
        let record = |id: &str, state: &str| {
            serde_json::from_value::<SessionRecord>(serde_json::json!({
                "id": id, "title": id, "state": state, "harness_kind": "codex",
                "last_profile": "profile", "bundle_id": "project", "target_template_id": "local",
                "created_at": "2026-01-01T00:00:00Z", "updated_at": "2026-01-01T00:00:00Z"
            }))
            .unwrap()
        };
        before
            .records
            .insert("running".into(), record("running", "running"));
        before
            .records
            .insert("stopped".into(), record("stopped", "stopped"));
        let legacy_snapshot: RuntimeProjection =
            serde_json::from_value(serde_json::to_value(&before).unwrap()).unwrap();
        assert!(legacy_snapshot.environment_owners.is_empty());

        let mut after = before.clone();
        after
            .environment_owners
            .insert("running".into(), "owner".into());
        after
            .environment_owners
            .insert("stopped".into(), "stopped".into());
        let initial = ScopedProjection::new(&before, BTreeSet::new());
        let next = initial.advance(&before, &after);
        let delta = RuntimeDelta::between(&initial.projection, &next.projection);
        assert!(delta.records.is_empty());
        assert_eq!(
            delta.environment_owners,
            vec![("running".into(), Some("owner".into()))]
        );
        assert!(!delta.is_empty());
        let delta: RuntimeDelta =
            serde_json::from_value(serde_json::to_value(delta).unwrap()).unwrap();
        let mut replica = initial.projection;
        delta.apply(&mut replica);
        assert_eq!(
            replica.environment_owners,
            next.projection.environment_owners
        );

        let mut deleted = after.clone();
        deleted.environment_owners.remove("running");
        let next = next.advance(&after, &deleted);
        RuntimeDelta::between(&replica, &next.projection).apply(&mut replica);
        assert!(replica.environment_owners.is_empty());
    }

    #[cfg(unix)]
    #[test]
    fn native_browser_project_paths_do_not_break_control_frames() {
        use std::ffi::OsString;
        use std::os::unix::ffi::OsStringExt;
        use std::path::PathBuf;

        let before = RuntimeProjection::default();
        let mut after = before.clone();
        let directory = PathBuf::from(OsString::from_vec(b"/project-\xff".to_vec()));
        after
            .metadata
            .mount_history
            .insert("local".into(), vec![directory.clone()]);
        let delta = RuntimeDelta::between(&before, &after);
        assert_eq!(
            delta.metadata.as_ref().unwrap().mount_history["local"],
            [directory]
        );
        let encoded = serde_json::to_vec(&delta).unwrap();
        let decoded: RuntimeDelta = serde_json::from_slice(&encoded).unwrap();
        assert!(decoded.metadata.unwrap().mount_history.is_empty());
    }

    #[test]
    fn browser_prompt_bodies_cannot_exhaust_the_control_frame() {
        let mut first = RuntimeProjection::default();
        let mut view = session("queued");
        view.materialized = Some(
            crate::daemon::RuntimeMaterializedSession {
                queued_prompts: vec![mj_core::relay::QueuedPrompt {
                    id: "large".into(),
                    kind: Default::default(),
                    text: "x".repeat(crate::daemon::MAX_FRAME_BYTES + 1),
                    attachments: Vec::new(),
                    created_at_ms: 8,
                }],
                ..Default::default()
            }
            .into(),
        );
        first.sessions.insert("queued".into(), view);
        let mut second = first.clone();
        second.sessions.get_mut("queued").unwrap().connected = true;
        let replacement = RuntimeDelta::between(&first, &second);
        let encoded = serde_json::to_vec(&replacement).unwrap();
        assert!(encoded.len() < crate::daemon::MAX_FRAME_BYTES);
        let delivered: RuntimeDelta = serde_json::from_slice(&encoded).unwrap();
        let view = delivered.sessions[0].1.as_ref().unwrap();
        assert!(view.materialized.is_none());
        assert!(view.connected);
    }

    // Hard-won: AFK review #3: a coalesced feed hid transitions with equal availability.
    #[test]
    fn replica_applies_add_update_delete_atomically_and_ignores_duplicates() {
        let mut first = RuntimeProjection::default();
        first.metadata.operator_presence = mj_core::state::OperatorPresence {
            away: true,
            revision: 1,
        };
        first.sessions.insert("old".into(), session("old"));
        let mut next = first.clone();
        // The intermediate here revision2 was coalesced away by the watch feed.
        next.metadata.operator_presence.revision = 3;
        next.sessions.remove("old");
        next.sessions.insert("new".into(), session("new"));
        let initial = RuntimeFrame::Snapshot {
            cursor: cursor("a", 1),
            projection: Box::new(first.clone()),
        };
        let delta = RuntimeFrame::Delta {
            from: cursor("a", 1),
            cursor: cursor("a", 2),
            changes: Box::new(RuntimeDelta::between(&first, &next)),
        };
        let delta: RuntimeFrame =
            serde_json::from_value(serde_json::to_value(delta).unwrap()).unwrap();
        let mut replica = RuntimeReplica::default();
        replica.apply(initial).unwrap();
        let retained = replica.projection.clone();
        assert!(replica.apply(delta.clone()).unwrap());
        assert_eq!(replica.projection, next);
        assert!(!replica.apply(delta).unwrap());
        assert!(retained.sessions.contains_key("old"));
        assert!(!retained.sessions.contains_key("new"));
        next.sessions.get_mut("new").unwrap().connected = true;
        let change = RuntimeFrame::Delta {
            from: cursor("a", 2),
            cursor: cursor("a", 3),
            changes: Box::new(RuntimeDelta::between(&replica.projection, &next)),
        };
        replica.apply(change).unwrap();
        assert!(replica.projection.sessions["new"].connected);
    }

    /// A daemon newer than this client serves configuration keys the client
    /// has no field for, at any depth. The client still reads the feed. Only
    /// the file loader refuses an unread key, because a person wrote it.
    // Hard-won: #1557: an older TUI stopped refreshing sessions once a profile set a newer field
    #[test]
    fn a_client_reads_configuration_keys_added_after_it_was_built() {
        let profile = serde_json::json!({"kind": "codex", "home": "/home/agent/codex"});
        let mut config = Config::default().with_local_targets();
        config.profiles.insert(
            "codex".into(),
            serde_json::from_value(profile.clone()).unwrap(),
        );
        let metadata = RuntimeMetadata {
            config: config.clone().into(),
            ..Default::default()
        };
        let mut value = serde_json::to_value(&metadata).unwrap();
        let newer = &mut value["config"];
        newer["a_later_section"] = serde_json::json!({"setting": 1});
        newer["profiles"]["codex"]["a_later_profile_field"] = true.into();
        newer["review"]["a_later_review_field"] = "on".into();
        newer["targets"]["docker"]["a_later_runtime_setting"] = 1.into();
        newer["targets"]["docker"]["build_cache"] = serde_json::json!({"a_later_cache_field": 1});
        let received: RuntimeMetadata = serde_json::from_value(value).unwrap();
        assert_eq!(received.config.profiles, config.profiles);
        assert_eq!(received.config.review, config.review);

        let directory = tempfile::tempdir().unwrap();
        let path = directory.path().join("config.toml");
        std::fs::write(
            &path,
            format!(
                "version = {}\n[profiles.codex]\nkind = \"codex\"\nhome = \"/home/agent/codex\"\n\
                 a_later_profile_field = true\n",
                mj_core::config::CONFIG_VERSION
            ),
        )
        .unwrap();
        let refusal = format!("{:#}", Config::load_from(&path).unwrap_err());
        assert!(
            refusal.contains("`profiles.codex.a_later_profile_field`"),
            "{refusal}"
        );
    }

    #[test]
    fn default_target_origin_survives_the_wire_and_an_older_daemon_sends_none() {
        let mut metadata = RuntimeMetadata {
            config: Config::default().with_local_targets().into(),
            ..Default::default()
        };
        metadata
            .form_holders
            .insert("parent".into(), "child".into());
        metadata.default_targets = metadata.config.default_targets.clone();
        assert!(metadata.default_targets.contains("docker"));
        let mut value = serde_json::to_value(&metadata).unwrap();
        let received: RuntimeMetadata = serde_json::from_value(value.clone()).unwrap();
        assert_eq!(received.form_holders["parent"], "child");
        // The config alone loses the origin; the field restores it.
        assert!(!received.config.is_default_target("docker"));
        assert!(received.installed_config().is_default_target("docker"));
        value.as_object_mut().unwrap().remove("default_targets");
        value.as_object_mut().unwrap().remove("form_holders");
        let older: RuntimeMetadata = serde_json::from_value(value).unwrap();
        assert!(older.form_holders.is_empty());
        assert!(!older.installed_config().is_default_target("docker"));
        let held = metadata.clone();
        metadata.config.advanced.auto_afk_minutes = 3;
        assert_eq!(held.config.advanced.auto_afk_minutes, 0);
        assert_eq!(metadata.config.advanced.auto_afk_minutes, 3);
    }

    #[test]
    fn remembered_subagent_policies_accept_old_scalar_and_new_profile_map() {
        let mut old_value = serde_json::to_value(RuntimeMetadata::default()).unwrap();
        old_value
            .as_object_mut()
            .unwrap()
            .remove("last_subagent_policies");
        old_value["last_subagent_policy"] = serde_json::json!({"mode": "mjolnir"});
        let old: RuntimeMetadata = serde_json::from_value(old_value).unwrap();
        assert!(old.launch_preferences.last_subagent_policies[""].uses_mjolnir());

        let mut new_value = serde_json::to_value(RuntimeMetadata::default()).unwrap();
        new_value["last_subagent_policies"] = serde_json::json!({"mode": {"mode": "none"}});
        let new: RuntimeMetadata = serde_json::from_value(new_value).unwrap();
        assert_eq!(
            new.launch_preferences.last_subagent_policies["mode"],
            mj_core::subagent::SubagentPolicy::None
        );
    }

    #[test]
    fn a_gap_or_wrong_incarnation_never_partially_applies_a_batch() {
        let mut replica = RuntimeReplica {
            cursor: Some(cursor("a", 4)),
            ..Default::default()
        };
        let before = replica.projection.clone();
        for from in [cursor("a", 3), cursor("b", 4)] {
            assert!(
                replica
                    .apply(RuntimeFrame::Delta {
                        from,
                        cursor: cursor("a", 5),
                        changes: Box::new(RuntimeDelta {
                            sessions: vec![("unexpected".into(), Some(session("unexpected")))],
                            ..Default::default()
                        }),
                    })
                    .is_err()
            );
            assert_eq!(replica.projection, before);
        }
        replica.apply(RuntimeFrame::ResetRequired).unwrap();
        assert!(replica.cursor.is_none());
        replica
            .apply(RuntimeFrame::Snapshot {
                cursor: cursor("b", 1),
                projection: Box::new(RuntimeProjection::default()),
            })
            .unwrap();
        assert_eq!(replica.cursor, Some(cursor("b", 1)));
    }

    fn agent_item(position: u64, text: &str) -> Arc<TranscriptItem> {
        Arc::new(TranscriptItem {
            stable_id: format!("agent:{position}"),
            position,
            latest_content_event_ordinal: Some(position),
            created_at_ms: position as i64,
            last_changed_at_ms: position as i64,
            body: mj_core::transcript::TranscriptBody::Agent {
                chunks: vec![serde_json::json!({
                    "content": {"type": "text", "text": text},
                })],
                streaming: false,
            },
        })
    }

    fn materialized(items: Vec<Arc<TranscriptItem>>) -> MaterializedSession {
        let mut session = MaterializedSession::empty("s");
        session.applied_event_ordinal = items.last().map_or(0, |item| item.position);
        session.transcript = items;
        session
    }

    /// Sends a value through the wire encoding, as the daemon connection does.
    fn wire<T: Serialize + serde::de::DeserializeOwned>(value: &T) -> T {
        serde_json::from_slice(&serde_json::to_vec(value).unwrap()).unwrap()
    }

    fn projection_with(tail: &SessionTail) -> RuntimeProjection {
        RuntimeProjection {
            transcripts: [("s".to_owned(), tail.clone())].into(),
            ..Default::default()
        }
    }

    /// A client that fetched a tail at one cursor and then applies the
    /// deltas after it holds exactly the daemon's tail, through appends,
    /// in-place edits, removals, the tail bound, and a projection reloaded
    /// with new pointers. Unchanged items keep their pointers on the client.
    #[test]
    fn a_fetched_tail_follows_its_deltas_to_the_daemons_tail() {
        let limit = 40;
        // 4 KiB per item: well past 64 KiB in the tail and in each step.
        let text = |n: u64| format!("{n:04} {}", "lorem ipsum ".repeat(340));
        let mut items = (1..=48)
            .map(|position| agent_item(position, &text(position)))
            .collect::<Vec<_>>();
        let window = ProjectionWindow::default();
        let mut daemon = SessionTail::of(&materialized(items.clone()), &window, limit);
        assert_eq!(daemon.items.len(), limit);
        assert_eq!(daemon.window.omitted_items, 8);
        let mut replica = RuntimeReplica {
            cursor: Some(cursor("a", 1)),
            projection: RuntimeProjection::default(),
        };
        let SessionTailReply::Tail {
            header,
            window: fetched_window,
            items: fetched,
        } = wire(&SessionTailReply::of(&daemon))
        else {
            panic!("a tail was published");
        };
        replica.projection.transcripts.insert(
            "s".into(),
            SessionTail::from_parts(*header, fetched_window, fetched),
        );
        // Daemon-local watermarks are deliberately absent from the transport.
        assert_eq!(
            wire(&SessionTailReply::of(&replica.projection.transcripts["s"])),
            wire(&SessionTailReply::of(&daemon))
        );
        let mut with_answer = daemon.clone();
        with_answer.header.last_turn_outcome = Some(mj_core::state::MaterializedTurnOutcome {
            work_facts: None,
            answered_through: Some(50),
            diagnostic: None,
            usage: None,
            command_id: "task".into(),
            accepted_ordinal: Some(1),
            turn_start_position: Some(2),
            completed_ordinal: 50,
            completed_at_ms: 100,
            outcome: mj_core::state::TurnOutcomeKind::Completed {
                stop_reason: "end_turn".into(),
            },
        });
        let reply = serde_json::to_value(SessionTailReply::of(&with_answer)).unwrap();
        assert!(
            reply["header"]["last_turn_outcome"]
                .get("answered_through")
                .is_none()
        );
        assert_eq!(
            with_answer
                .header
                .last_turn_outcome
                .as_ref()
                .unwrap()
                .answered_through,
            Some(50)
        );
        let delta = TranscriptItems {
            header: Some(Box::new(with_answer.header.clone())),
            window: None,
            upserts: vec![],
            removes: vec![],
        };
        let encoded = serde_json::to_value(delta).unwrap();
        assert!(
            encoded["header"]["last_turn_outcome"]
                .get("answered_through")
                .is_none()
        );

        type Step = Box<dyn Fn(&mut Vec<Arc<TranscriptItem>>)>;
        let steps: Vec<Step> = vec![
            // A streamed message gains text: a new pointer for one item.
            Box::new(|items| {
                let last = items.len() - 1;
                items[last] = agent_item(48, "grown");
            }),
            // New messages arrive and push the oldest out of the bound.
            Box::new(|items| items.extend((49..=55).map(|n| agent_item(n, "new")))),
            // A message inside the tail is removed.
            Box::new(|items| items.retain(|item| item.position != 30)),
            // The projection is reloaded from the store: every pointer is
            // new, and one item's content changed (retention compaction).
            Box::new(|items| {
                for item in items.iter_mut() {
                    *item = if item.position == 20 {
                        agent_item(20, "compacted")
                    } else {
                        Arc::new((**item).clone())
                    };
                }
            }),
        ];
        let mut sequence = 1;
        for step in steps {
            let before_daemon = daemon.clone();
            let held_before = replica.projection.transcripts["s"].clone();
            step(&mut items);
            daemon.publish(&materialized(items.clone()), &window, limit);
            let delta =
                RuntimeDelta::between(&projection_with(&before_daemon), &projection_with(&daemon));
            sequence += 1;
            replica
                .apply(RuntimeFrame::Delta {
                    from: cursor("a", sequence - 1),
                    cursor: cursor("a", sequence),
                    changes: Box::new(wire(&delta)),
                })
                .unwrap();
            let held = &replica.projection.transcripts["s"];
            assert_eq!(
                wire(&SessionTailReply::of(held)),
                wire(&SessionTailReply::of(&daemon)),
                "after step {}",
                sequence - 1
            );
            assert_eq!(held.materialized(), daemon.materialized());
            for (key, now) in held.items.iter() {
                if let Some(before) = held_before.items.get(key)
                    && **before == **now
                {
                    assert!(
                        Arc::ptr_eq(before, now),
                        "unchanged item {key:?} kept its pointer"
                    );
                }
            }
        }
        let reloaded = &replica.projection.transcripts["s"];
        let compacted = reloaded
            .items
            .values()
            .find(|item| item.position == 20)
            .expect("position 20 is inside the bound");
        assert_eq!(**compacted, *agent_item(20, "compacted"));
        assert!(reloaded.items.values().all(|item| item.position != 30));
        assert_eq!(reloaded.items.len(), limit);
    }

    /// A client follows only the tails it holds. A tail it does not hold is
    /// fetched at a cursor of its own, a refetch marker drops the held one,
    /// and a new snapshot drops them all.
    #[test]
    fn only_held_tails_are_followed_and_a_snapshot_drops_them() {
        let tail = SessionTail::of(
            &materialized(vec![agent_item(1, "one")]),
            &ProjectionWindow::default(),
            8,
        );
        let mut grown = tail.clone();
        grown.publish(
            &materialized(vec![agent_item(1, "one"), agent_item(2, "two")]),
            &ProjectionWindow::default(),
            8,
        );
        let mut replica = RuntimeReplica {
            cursor: Some(cursor("a", 1)),
            projection: RuntimeProjection::default(),
        };
        replica
            .apply(RuntimeFrame::Delta {
                from: cursor("a", 1),
                cursor: cursor("a", 2),
                changes: Box::new(RuntimeDelta::between(
                    &projection_with(&tail),
                    &projection_with(&grown),
                )),
            })
            .unwrap();
        assert!(
            replica.projection.transcripts.is_empty(),
            "a change to a tail the client never fetched is not applied"
        );
        replica
            .projection
            .transcripts
            .insert("s".into(), grown.clone());
        replica
            .apply(RuntimeFrame::Delta {
                from: cursor("a", 2),
                cursor: cursor("a", 3),
                changes: Box::new(RuntimeDelta {
                    transcripts: vec![("s".into(), TranscriptChange::Refetch)],
                    ..Default::default()
                }),
            })
            .unwrap();
        assert!(replica.projection.transcripts.is_empty());
        replica.projection.transcripts.insert("s".into(), grown);
        let snapshot = wire(&RuntimeFrame::Snapshot {
            cursor: cursor("b", 1),
            projection: Box::new(projection_with(&tail)),
        });
        replica.apply(snapshot).unwrap();
        assert!(
            replica.projection.transcripts.is_empty(),
            "a snapshot carries no tails, so a new daemon's are fetched again"
        );
    }
}
