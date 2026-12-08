//! Data exchanged with the controller store, independent of its SQLite implementation.
use crate::elicitation::ElicitationRequest;
use crate::state::*;
use crate::usage::ProviderCost;
use serde::{Deserialize, Serialize};
use std::collections::BTreeMap;
use std::sync::Arc;
/// A deterministic projection integrity violation. Retrying cannot fix it, so
/// callers must report it separately from transport failures.
#[derive(Debug)]
pub struct ProjectionIntegrityError(pub String);

impl std::fmt::Display for ProjectionIntegrityError {
    fn fmt(&self, formatter: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        formatter.write_str(&self.0)
    }
}

impl std::error::Error for ProjectionIntegrityError {}

/// A store this build cannot safely read and write.
///
/// Carried as a typed cause rather than a message so the daemon can tell a
/// store that moved underneath it from a transport failure. It survives every
/// `anyhow` hop to the caller, which finds it with `error.chain()`.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct StoreSchemaMismatch {
    pub found: i64,
    pub supported: i64,
    pub reason: StoreSchemaMismatchReason,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum StoreSchemaMismatchReason {
    NeedsMigration,
    Incompatible { minimum_compatible: i64 },
    InvalidCompatibilityMetadata,
    Rollback { previous: i64 },
}

impl std::fmt::Display for StoreSchemaMismatch {
    fn fmt(&self, formatter: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        let Self {
            found,
            supported,
            reason,
        } = self;
        match reason {
            StoreSchemaMismatchReason::Incompatible { minimum_compatible } => write!(
                formatter,
                "Mjolnir database schema {found} requires at least build schema {minimum_compatible} for reads and writes; this build supports {supported}; upgrade Mjolnir, run this build with an isolated data directory (--instance NAME or MJ_DATA_DIR), or restore a backup made by the older build"
            ),
            StoreSchemaMismatchReason::NeedsMigration => write!(
                formatter,
                "Mjolnir database schema {found} is not the supported schema {supported}; start the Mjolnir daemon to migrate it"
            ),
            StoreSchemaMismatchReason::InvalidCompatibilityMetadata => write!(
                formatter,
                "Mjolnir database schema {found} has missing or invalid compatibility metadata; refusing access from build schema {supported}"
            ),
            StoreSchemaMismatchReason::Rollback { previous } => write!(
                formatter,
                "Mjolnir database schema rolled back from {previous} to {found} underneath this writer; refusing writes from build schema {supported}"
            ),
        }
    }
}

impl std::error::Error for StoreSchemaMismatch {}

/// A store that `mj daemon fence` marked, so no daemon may write it. The fence
/// row travels with a copied database, so a copy refuses too until someone
/// unfences it there. `is_copy` only chooses the wording: the refusal is the
/// same either way, so a host-name collision cannot weaken it.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct StoreFenced {
    pub destination: String,
    pub fenced_at: String,
    pub fenced_host: String,
    pub fenced_data_dir: std::path::PathBuf,
    pub note: Option<String>,
    pub is_copy: bool,
}

impl StoreFenced {
    /// Compare where the fence was written with where the store is now.
    pub fn new(
        destination: String,
        fenced_at: String,
        fenced_host: String,
        fenced_data_dir: std::path::PathBuf,
        note: Option<String>,
        current_host: &str,
        current_data_dir: &std::path::Path,
    ) -> Self {
        let is_copy = fenced_host != current_host || fenced_data_dir != current_data_dir;
        Self {
            destination,
            fenced_at,
            fenced_host,
            fenced_data_dir,
            note,
            is_copy,
        }
    }
}

impl std::fmt::Display for StoreFenced {
    fn fmt(&self, formatter: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        if self.is_copy {
            write!(
                formatter,
                "This Mjolnir store is a copy fenced on {} at {}. Finish editing it, then run `mj daemon unfence` to activate it here.",
                self.fenced_host,
                self.fenced_data_dir.display()
            )?;
        } else {
            write!(
                formatter,
                "This Mjolnir store was moved to {} on {}. No daemon will start here.",
                self.destination, self.fenced_at
            )?;
        }
        if let Some(note) = &self.note {
            write!(formatter, " Note: {note}")?;
        }
        write!(
            formatter,
            " If you are an agent running inside a Mjolnir session, `mj` commands on this host no longer reach a daemon. Do not run `mj daemon unfence`; tell the user."
        )
    }
}

impl std::error::Error for StoreFenced {}

/// This machine's host name, for recording where a fence was written.
/// `unknown` when the system does not report one.
pub fn local_host_name() -> String {
    #[cfg(unix)]
    {
        let mut buffer = [0_u8; 256];
        // SAFETY: `buffer` is writable for its full length, and `gethostname`
        // writes at most that many bytes.
        let status = unsafe { libc::gethostname(buffer.as_mut_ptr().cast(), buffer.len()) };
        if status == 0 {
            let end = buffer
                .iter()
                .position(|byte| *byte == 0)
                .unwrap_or(buffer.len());
            if let Ok(name) = std::str::from_utf8(&buffer[..end])
                && !name.is_empty()
            {
                return name.to_owned();
            }
        }
    }
    #[cfg(not(unix))]
    if let Some(name) = std::env::var_os("COMPUTERNAME")
        && let Some(name) = name.to_str()
        && !name.is_empty()
    {
        return name.to_owned();
    }
    "unknown".to_owned()
}

/// How far a prompt search reaches. Wider scopes list the asking session's
/// matches first, then the rest of the project's, then other projects', each
/// newest first.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum HistoryScope {
    /// This session's prompts and nothing else.
    Session,
    /// This session's prompts, then other sessions in the project.
    Project,
    /// This session, then the project, then every other project.
    All,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct PromptHistoryEntry {
    pub id: i64,
    pub session_id: String,
    pub text: String,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum ProjectionApplyOutcome {
    Applied,
    AlreadyApplied,
}

#[derive(Debug, Clone, PartialEq)]
pub enum TranscriptMutation {
    Upsert(TranscriptItem),
    Remove { stable_id: String },
}

/// Mailbox delivery facts derived from the relay journal.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum ProjectedMailboxPath {
    Wake,
    Prompt,
    ToolHook,
    Steering,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq, serde::Serialize, serde::Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum ProjectedMailboxStatus {
    Queued,
    Accepted,
    Sent,
    Acknowledged,
    Unanswered,
    Failed,
    Unknown,
}

/// Final successful delivery states across mailbox projections and tool replies.
pub fn is_final_success_delivery_status(status: &str) -> bool {
    matches!(status, "delivered" | "acknowledged")
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub enum MaterializedMailboxDeliveryEvent {
    Accepted {
        event_key: String,
        sender_session_id: Option<String>,
        from_parent: bool,
        ordinal: u64,
    },
    ClaimedByCommand {
        event_keys: Vec<String>,
        carrier_command_id: String,
        path: ProjectedMailboxPath,
        ordinal: u64,
    },
    ExplicitlyAcknowledged {
        event_keys: Vec<String>,
        path: ProjectedMailboxPath,
        ordinal: u64,
    },
}

/// Changes derived from one relay event. `None` leaves a scalar untouched;
/// the nested option on `session_title` permits explicitly clearing it.
#[derive(Debug, Clone, PartialEq, Default)]
pub struct MaterializedSessionMutation {
    pub native_agent: Option<crate::relay::RelayEvent>,
    pub mailbox_deliveries: Vec<MaterializedMailboxDeliveryEvent>,
    /// Relay receipt time for this event. Persistence and the actor cache both
    /// take a monotonic maximum so removing detail rows cannot move activity
    /// backwards.
    pub last_activity_at_ms: Option<i64>,
    pub execution: Option<MaterializedExecutionState>,
    pub session_title: Option<Option<String>>,
    pub configuration: Option<SessionConfiguration>,
    pub transcript: Vec<TranscriptMutation>,
    pub queued_prompts: Option<Vec<MaterializedQueuedPrompt>>,
    pub pending_elicitations: Option<Vec<crate::elicitation::ElicitationRequest>>,
    /// The nested option distinguishes "unchanged" from "cleared", which is
    /// how a completed turn removes the running turn.
    pub active_turn: Option<Option<MaterializedTurn>>,
    /// Explicit context resets retire the last turn without deleting its history.
    pub clear_turn_outcome: bool,
    /// Discard pending mailbox delivery when a new conversation is adopted.
    pub clear_mailbox: bool,
    pub last_turn_outcome: Option<MaterializedTurnOutcome>,
    pub last_command_result: Option<crate::event_outcome::CommandResult>,
    pub config_results: Vec<(String, Option<String>)>,
    pub provider_cost: Option<crate::usage::ProviderCost>,
    pub api_events: Vec<ApiEventData>,
}

/// One viewer's stored state for one session.
#[derive(Debug, Clone, Default, PartialEq, Eq)]
pub struct ClientSessionState {
    pub draft: String,
    pub through_event_ordinal: u64,
}

/// A terminal's current composer and the shared value it originally inherited.
/// The inherited value is retired on detach, never replaced by client-local text.
#[derive(Debug, Clone, Default, serde::Serialize, serde::Deserialize)]
pub struct DetachedSessionDraft {
    pub text: String,
    pub inherited_input: Option<String>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub retired_drafts: Vec<RetiredDetachedDraft>,
}

/// The source snapshot read before a terminal saves its recovered copy.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct RetiredDetachedDraft {
    pub draft_id: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub revision: Option<i64>,
}

/// What one turn produced, without loading the transcript around it.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct TurnSummary {
    /// One-based count of turn starts up to and including this one, which is
    /// what a caller means by "turn 3 of this session".
    pub turn_number: u64,
    pub turn_started_at_ms: i64,
    /// Newest change at or after the turn start, so the caller can measure how
    /// long the turn took.
    pub last_changed_at_ms: i64,
    /// The last nonempty agent message the turn produced, flattened to text.
    pub final_message: Option<String>,
    /// How many tool calls the turn made.
    pub tool_calls: u64,
}

/// One page of a session's transcript, ordered by the sequence a reader pages
/// by rather than by creation order.
#[derive(Debug, Clone)]
pub struct TranscriptPage {
    pub items: Vec<Arc<TranscriptItem>>,
    /// The newest sequence in the whole transcript, so a caller can tell
    /// whether this page reached the end without asking for another one.
    pub latest_seq: u64,
    pub next_after_seq: u64,
    pub execution: MaterializedExecutionState,
}

/// Exclusive chronological cursor; update sequences are not creation order.
#[derive(Debug, Clone, PartialEq, Eq, serde::Serialize, serde::Deserialize)]
pub struct TranscriptCursor {
    pub position: u64,
    pub stable_id: String,
}

impl TranscriptCursor {
    pub fn of(item: &TranscriptItem) -> Self {
        Self {
            position: item.position,
            stable_id: item.stable_id.clone(),
        }
    }
}

/// A bounded historical read, independent of the live projection window.
#[derive(Debug, Clone, serde::Serialize, serde::Deserialize)]
pub struct TranscriptHistoryPage {
    pub items: Vec<Arc<TranscriptItem>>,
    pub before: Option<TranscriptCursor>,
    pub frontier: u64,
}

/// What one retention pass reclaimed.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Default)]
pub struct TranscriptRetention {
    pub items: usize,
    pub bytes: usize,
    /// Rows this pass left for the next one, because of
    /// `RETENTION_BATCH_ITEMS`.
    pub remaining: bool,
}

/// A declined finding and the repositories whose review range it covers. An
/// entry stored before repositories were recorded has none and covers every
/// repository until any review base moves.
#[derive(Debug, Clone, PartialEq, serde::Serialize, serde::Deserialize)]
pub struct DeclinedFinding {
    #[serde(flatten)]
    pub entry: crate::subagent::ReviewOverride,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub repositories: Vec<std::path::PathBuf>,
}

impl DeclinedFinding {
    /// Whether a review of `root` must be told not to repeat this finding.
    pub fn covers(&self, root: &std::path::Path) -> bool {
        self.repositories.is_empty() || self.repositories.iter().any(|covered| covered == root)
    }
}

impl std::ops::Deref for DeclinedFinding {
    type Target = crate::subagent::ReviewOverride;
    fn deref(&self) -> &Self::Target {
        &self.entry
    }
}

impl PartialEq<crate::subagent::ReviewOverride> for DeclinedFinding {
    fn eq(&self, other: &crate::subagent::ReviewOverride) -> bool {
        self.entry == *other
    }
}

/// How a review ended, recorded beside its per-reviewer output so the output
/// remains readable after the reviewer sessions are destroyed.
#[derive(Debug, Clone, Copy, PartialEq, Eq, serde::Serialize, serde::Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum FinishedReviewResolution {
    /// Every reviewer settled and the verdict was delivered.
    Completed,
    /// The review could not reach a usable verdict.
    Failed,
    /// The user stopped the review before it resolved.
    Cancelled,
}

/// Completed findings rounds between supervisor check-ins.
pub const REVIEW_CHECKIN_INTERVAL: u32 = 3;

#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(default)]
pub struct ReviewChainState {
    pub round: u32,
    pub checked_in_round: u32,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub last_counted_review_id: Option<String>,
    #[serde(default, skip_serializing_if = "std::ops::Not::not")]
    pub last_counted_armed: bool,
}

impl ReviewChainState {
    #[must_use]
    pub const fn is_armed(&self) -> bool {
        self.round.saturating_sub(self.checked_in_round) >= REVIEW_CHECKIN_INTERVAL
    }
}

/// Durable review work, findings and declined findings for this session.
///
/// One row per session. The review host's actor is its only writer: it keeps
/// the session part (`declined_findings`, `push_findings`) in memory, adds the
/// reviews it has open, and saves the whole row in the order it decides.
#[derive(Debug, Clone, Default, PartialEq, serde::Serialize, serde::Deserialize)]
pub struct TurnReviewState {
    #[serde(default, skip_serializing_if = "BTreeMap::is_empty")]
    pub review_chains: BTreeMap<std::path::PathBuf, ReviewChainState>,
    /// Findings the author declined to fix with `override_review`, newest last.
    /// Every before-push review of this session tells its reviewers not to
    /// report them again in those repositories. A baseline move removes that
    /// repository from their coverage. Bounded to `DECLINED_FINDINGS_BYTES`.
    #[serde(default)]
    pub declined_findings: Vec<DeclinedFinding>,
    /// The exact trees covered by each outstanding before-push findings
    /// verdict. No two records share a repository root.
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub push_findings: Vec<PushFindingsRecord>,
    /// The reviews that are open, or were when the daemon stopped. No two
    /// share a repository root.
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub open_reviews: Vec<OpenReview>,
}

/// One open review as it is stored.
#[derive(Debug, Clone, Default, PartialEq, serde::Serialize, serde::Deserialize)]
pub struct OpenReview {
    /// A review that was running when the daemon stopped. On recovery one
    /// without a group is cleared without advancing the baseline.
    #[serde(default)]
    pub active: Option<String>,
    /// A reviewer group survives daemon handoff with its exact commands and children.
    #[serde(default, rename = "group")]
    pub active_group: Option<ActiveReviewGroup>,
}

impl OpenReview {
    /// Which review this is: the group's review ID, or the marker of one that
    /// never got a group.
    pub fn review_id(&self) -> Option<&str> {
        self.active_group
            .as_ref()
            .map(|group| group.driver.review_id.as_str())
            .or(self.active.as_deref())
    }

    /// The repository roots the review covers: those its capture returned.
    /// A review that has no group yet covers none.
    pub fn roots(&self) -> Vec<std::path::PathBuf> {
        self.active_group
            .as_ref()
            .map(|group| {
                group
                    .driver
                    .deltas
                    .iter()
                    .map(|delta| delta.root.clone())
                    .collect()
            })
            .unwrap_or_default()
    }

    /// Whether the stored row still has anything to say about this review.
    pub fn is_stored(&self) -> bool {
        self.active.is_some() || self.active_group.is_some()
    }
}

/// How many bytes of declined findings and reasons a session keeps. The
/// oldest entries go first.
pub const DECLINED_FINDINGS_BYTES: usize = 24 * 1024;

impl TurnReviewState {
    pub fn record_findings_round(&mut self, roots: &[std::path::PathBuf], review_id: &str) {
        for root in roots {
            let chain = self.review_chains.entry(root.clone()).or_default();
            if chain.last_counted_review_id.as_deref() != Some(review_id) {
                chain.round = chain.round.saturating_add(1);
                chain.last_counted_review_id = Some(review_id.to_owned());
                chain.last_counted_armed = chain.is_armed();
            }
        }
    }

    pub fn armed_roots<'a>(
        &self,
        roots: impl IntoIterator<Item = &'a std::path::PathBuf>,
    ) -> Vec<(std::path::PathBuf, u32)> {
        roots
            .into_iter()
            .filter_map(|root| {
                self.review_chains
                    .get(root)
                    .filter(|chain| chain.is_armed())
                    .map(|chain| (root.clone(), chain.round))
            })
            .collect()
    }

    pub fn record_supervisor_checkin(&mut self) -> bool {
        let mut changed = false;
        for chain in self.review_chains.values_mut() {
            if chain.is_armed() {
                chain.checked_in_round = chain.round;
                changed = true;
            }
        }
        changed
    }

    /// Stores `record` as the outstanding verdict for its roots, replacing every
    /// record that shares a root with it: the latest verdict for a root is the
    /// one the author must answer.
    pub fn replace_findings(&mut self, record: PushFindingsRecord) {
        self.retire_findings(record.trees.keys());
        self.push_findings.push(record);
    }

    /// Stops covering `roots` with outstanding findings. A record that also
    /// covers other roots keeps them, so the author can still answer it for
    /// those; a record left with none is dropped.
    pub fn retire_findings<'a>(&mut self, roots: impl IntoIterator<Item = &'a std::path::PathBuf>) {
        let roots: Vec<_> = roots.into_iter().collect();
        self.push_findings.retain_mut(|record| {
            record.trees.retain(|root, _| !roots.contains(&root));
            !record.trees.is_empty()
        });
    }

    /// Stop covering the repositories whose review base moved, dropping entries
    /// left with none. An entry without recorded repositories is dropped.
    pub fn advance_review_bases(&mut self, moved: &[std::path::PathBuf]) {
        if moved.is_empty() {
            return;
        }
        self.review_chains.retain(|root, _| !moved.contains(root));
        self.declined_findings.retain_mut(|entry| {
            entry.repositories.retain(|root| !moved.contains(root));
            !entry.repositories.is_empty()
        });
    }

    /// Adds findings the author declined, then drops the oldest entries until
    /// the list fits `DECLINED_FINDINGS_BYTES`.
    pub fn decline_findings(
        &mut self,
        entries: impl IntoIterator<Item = crate::subagent::ReviewOverride>,
        repositories: Vec<std::path::PathBuf>,
    ) {
        for entry in entries {
            let entry = DeclinedFinding {
                entry,
                repositories: repositories.clone(),
            };
            if !self.declined_findings.contains(&entry) {
                self.declined_findings.push(entry);
            }
        }
        let size = |entry: &DeclinedFinding| {
            entry.entry.finding.len()
                + entry.entry.reason.len()
                + entry
                    .repositories
                    .iter()
                    .map(|root| root.as_os_str().len())
                    .sum::<usize>()
        };
        let mut total: usize = self.declined_findings.iter().map(size).sum();
        let mut drop = 0;
        while total > DECLINED_FINDINGS_BYTES && drop < self.declined_findings.len() {
            total -= size(&self.declined_findings[drop]);
            drop += 1;
        }
        self.declined_findings.drain(..drop);
    }
}

#[derive(Debug, Clone, PartialEq, serde::Deserialize)]
#[serde(from = "ActiveReviewGroupInput")]
pub struct ActiveReviewGroup {
    pub driver: crate::review::driver::ReviewDriverSnapshot,
    pub reviewers: Vec<crate::review::settings::ResolvedReviewSettings>,
    pub registrations: Vec<ReviewerRegistration>,
    /// The resolved brief writer, when this review has one. Its registration
    /// is in `registrations` under `BRIEF_WRITER_ROLE`.
    pub brief_writer: Option<crate::review::settings::ResolvedReviewSettings>,
}

#[derive(serde::Deserialize)]
struct ActiveReviewGroupInput {
    driver: crate::review::driver::ReviewDriverSnapshot,
    #[serde(default)]
    reviewers: Vec<crate::review::settings::ResolvedReviewSettings>,
    #[serde(default)]
    reviewer: Option<crate::review::settings::ResolvedReviewSettings>,
    registrations: Vec<ReviewerRegistration>,
    #[serde(default)]
    brief_writer: Option<crate::review::settings::ResolvedReviewSettings>,
}
impl From<ActiveReviewGroupInput> for ActiveReviewGroup {
    fn from(input: ActiveReviewGroupInput) -> Self {
        let reviewers = if input.reviewers.is_empty() {
            input
                .reviewer
                .map(|reviewer| vec![reviewer; input.driver.roles.len()])
                .unwrap_or_default()
        } else {
            input.reviewers
        };
        Self {
            driver: input.driver,
            reviewers,
            registrations: input.registrations,
            brief_writer: input.brief_writer,
        }
    }
}

#[derive(Debug, Clone, PartialEq, Eq, serde::Serialize, serde::Deserialize)]
pub struct ReviewerRegistration {
    pub role: String,
    pub request_key: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub child_session_id: Option<String>,
}

#[derive(Debug, Clone, PartialEq, serde::Serialize, serde::Deserialize)]
pub struct PushFindingsRecord {
    #[serde(default, skip_serializing_if = "std::collections::BTreeMap::is_empty")]
    pub base_commits: std::collections::BTreeMap<std::path::PathBuf, String>,
    #[serde(default, skip_serializing_if = "std::collections::BTreeMap::is_empty")]
    pub stacked: std::collections::BTreeMap<std::path::PathBuf, String>,
    pub review_id: String,
    pub trees: std::collections::BTreeMap<std::path::PathBuf, (String, String)>,
    pub synthesis: String,
}

impl PushFindingsRecord {
    /// Whether the verdict covers the worktree whose repository root is `root`.
    pub fn covers(&self, root: &std::path::Path) -> bool {
        self.trees.contains_key(root)
    }
}

/// Prompt-history queries shorter than this many characters match nothing:
/// the trigram index behind the search cannot answer them.
pub const MIN_HISTORY_QUERY_CHARS: usize = 3;

/// Where a prompt search resumes: the tier it reached, counted from the
/// asking session outward; the newest-row position below which it continues;
/// and the newest history row when the search began, past which it reads
/// nothing.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct HistoryCursor {
    pub tier: u8,
    pub before: i64,
    pub through: i64,
}

/// One page of a prompt search. `next` is `None` once nothing more matches.
///
/// Without `next` a caller cannot tell eight matches from the first eight of
/// many, and would present a partial answer as a whole one.
#[derive(Debug, Clone, Default, PartialEq, Eq)]
pub struct PromptHistoryPage {
    pub entries: Vec<PromptHistoryEntry>,
    pub next: Option<HistoryCursor>,
}

#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
pub struct UsageCoverage {
    pub recorded_turns: u64,
    pub full_turn_reports: u64,
    pub last_request_reports: u64,
    pub unspecified_reports: u64,
    pub missing_reports: u64,
    /// Started turns for which no completion report has been recorded.
    #[serde(default)]
    pub unfinished_turns: u64,
    #[serde(default)]
    pub provider_cost_turns: u64,
    #[serde(default)]
    pub estimated_cost_turns: u64,
    #[serde(default)]
    pub missing_cost_turns: u64,
}

impl UsageCoverage {
    /// Whole-turn totals omit turns with incomplete or missing reports.
    pub fn is_partial(&self) -> bool {
        self.full_turn_reports < self.recorded_turns || self.unfinished_turns > 0
    }
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct UsageCounterTotal {
    pub tokens: u64,
    /// Number of full-turn reports supplying this particular counter.
    pub reported_turns: u64,
}

#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct UsagePage {
    pub session_id: String,
    pub turns: Vec<MaterializedTurnOutcome>,
    pub next_after_seq: u64,
    pub latest_seq: u64,
    /// Totals include only reports whose scope is known to be a whole turn.
    pub totals: BTreeMap<String, UsageCounterTotal>,
    pub coverage: UsageCoverage,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub provider_session_cost: Option<ProviderCost>,
    /// Sum of priced whole turns, in 10^-10 USD. Partial when cost coverage is missing.
    #[serde(default)]
    pub turn_cost_usd_ticks: u64,
    #[serde(default)]
    pub turn_selections: BTreeMap<String, UsageSelection>,
    #[serde(default)]
    pub by_model: Vec<UsageModelTotal>,
}

/// Configuration observed when a turn started. None means unknown, not zero.
#[derive(Debug, Clone, Default, PartialEq, Eq, PartialOrd, Ord, Serialize, Deserialize)]
pub struct UsageSelection {
    pub model: Option<String>,
    pub effort: Option<String>,
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct UsageModelTotal {
    #[serde(flatten)]
    pub selection: UsageSelection,
    pub totals: BTreeMap<String, UsageCounterTotal>,
}

#[derive(Debug, Clone, Default, PartialEq, Serialize, Deserialize)]
pub struct UsageSummary {
    pub totals: BTreeMap<String, UsageCounterTotal>,
    pub coverage: UsageCoverage,
    pub by_model: Vec<UsageModelTotal>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub provider_session_cost: Option<ProviderCost>,
    /// Sum of priced whole turns, in 10^-10 USD. Partial when cost coverage is missing.
    #[serde(default)]
    pub turn_cost_usd_ticks: u64,
}

#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct UsageTreeSession {
    pub session_id: String,
    pub parent_session_id: Option<String>,
    pub task_name: Option<String>,
    pub operational_session_present: bool,
    #[serde(flatten)]
    pub summary: UsageSummary,
}

#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct UsageTree {
    pub parent_session_id: String,
    pub sessions: Vec<UsageTreeSession>,
    #[serde(flatten)]
    pub summary: UsageSummary,
}

#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct ApiEvent {
    pub seq: u64,
    pub session_id: String,
    pub recorded_at_ms: i64,
    #[serde(flatten)]
    pub event: ApiEventData,
}

#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
#[serde(tag = "type", content = "data", rename_all = "snake_case")]
pub enum ApiEventData {
    RuntimeResolved {
        receipt: crate::harness_runtime::RuntimeReceipt,
    },
    TurnStarted {
        turn: MaterializedTurn,
    },
    TurnEnded {
        turn: crate::event_outcome::ApiTurnOutcome,
    },
    CommandEnded {
        #[serde(flatten)]
        result: crate::event_outcome::CommandResult,
    },
    SessionFault {
        reason: crate::event_outcome::OutcomeReason,
        message: String,
        command_id: Option<String>,
    },
    LegacyNotice {
        original_type: String,
        message: String,
        command_id: Option<String>,
    },
    InputRequired {
        /// Absent when a completed turn asks for unstructured user input.
        #[serde(default, skip_serializing_if = "Option::is_none")]
        request: Option<ElicitationRequest>,
        turn_id: Option<u64>,
    },
    InputResolved {
        elicitation_id: String,
        turn_id: Option<u64>,
        action: String,
    },
    ActivityChanged {
        activity: ApiActivityState,
    },
}

impl ApiEventData {
    pub fn kind(&self) -> &'static str {
        match self {
            Self::RuntimeResolved { .. } => "runtime_resolved",
            Self::TurnStarted { .. } => "turn_started",
            Self::TurnEnded { .. } => "turn_ended",
            Self::CommandEnded { .. } => "command_ended",
            Self::SessionFault { .. } => "session_fault",
            Self::LegacyNotice { .. } => "legacy_notice",
            Self::InputRequired { .. } => "input_required",
            Self::InputResolved { .. } => "input_resolved",
            Self::ActivityChanged { .. } => "activity_changed",
        }
    }
}

/// These are the same structured facts rendered by the web and terminal UIs.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct ApiActivityState {
    pub state: String,
    pub details: Option<ApiActivityDetails>,
    pub is_idle: bool,
    pub waiting_for_input: bool,
    pub capacity_retry: bool,
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct ApiActivityDetails {
    pub kind: ApiActivityKind,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub turn_started_at_ms: Option<i64>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub step_started_at_ms: Option<i64>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub background_started_at_ms: Option<i64>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub idle_since_ms: Option<i64>,
    /// When anything last arrived from the harness, while a turn or a tool is
    /// in flight. A surface subtracts it from the current time to show how
    /// long a running session has been quiet. Mjolnir never ends a turn for
    /// this on its own; see `mj_core::activity::silence_note`.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub last_activity_at_ms: Option<i64>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub label: Option<String>,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "lowercase")]
pub enum ApiActivityKind {
    Turn,
    Step,
    Background,
    Idle,
    Lifecycle,
}

#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
pub struct ApiEventFilter {
    pub session_id: Option<String>,
    pub workspace_id: Option<String>,
}

#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct ApiEventPage {
    pub events: Vec<ApiEvent>,
    pub next_after_seq: u64,
    pub latest_seq: u64,
}

// Scope is a persisted compatibility field, never an orchestration decision.
impl serde::Serialize for ActiveReviewGroup {
    fn serialize<S: serde::Serializer>(&self, serializer: S) -> Result<S::Ok, S::Error> {
        use serde::ser::SerializeStruct;
        let mut value = serializer.serialize_struct(
            "ActiveReviewGroup",
            4 + usize::from(self.brief_writer.is_some()),
        )?;
        value.serialize_field("driver", &self.driver)?;
        value.serialize_field("reviewers", &self.reviewers)?;
        value.serialize_field("registrations", &self.registrations)?;
        value.serialize_field("scope", "pushable_commits")?;
        if let Some(writer) = &self.brief_writer {
            value.serialize_field("brief_writer", writer)?;
        }
        value.end()
    }
}

#[cfg(test)]
mod declined_findings_tests {
    use super::*;
    use crate::subagent::ReviewOverride;

    #[test]
    fn review_chain_deduplicates_retries_and_rearms_after_checkin() {
        let mut state = TurnReviewState::default();
        let a = std::path::PathBuf::from("/a");
        let b = std::path::PathBuf::from("/b");
        for id in ["1", "1", "2", "3"] {
            state.record_findings_round(std::slice::from_ref(&a), id);
        }
        state.record_findings_round(std::slice::from_ref(&b), "1");
        assert_eq!(state.armed_roots([&a, &b]), vec![(a.clone(), 3)]);
        assert!(state.record_supervisor_checkin());
        assert!(!state.record_supervisor_checkin());
        for id in ["4", "5", "6"] {
            state.record_findings_round(std::slice::from_ref(&a), id);
        }
        assert_eq!(state.armed_roots([&a, &b]), vec![(a.clone(), 6)]);
        state.advance_review_bases(std::slice::from_ref(&a));
        assert!(state.armed_roots([&a, &b]).is_empty());
        assert_eq!(state.review_chains[&b].round, 1);
    }

    fn entry(finding: &str, reason: &str) -> ReviewOverride {
        ReviewOverride {
            finding: finding.into(),
            reason: reason.into(),
        }
    }

    // Hard-won: 9ebd246b2: clearing one repository erased other ranges.
    #[test]
    fn a_base_move_stops_covering_only_its_own_repository() {
        let mut state: TurnReviewState = serde_json::from_value(serde_json::json!({
            "active": null, "declined_findings": [{"finding": "legacy", "reason": "all repositories"}]
        })).unwrap();
        assert!(state.declined_findings[0].covers(std::path::Path::new("/b")));
        state.decline_findings([entry("scoped", "both")], vec!["/a".into(), "/b".into()]);
        state.decline_findings([entry("scoped", "both")], vec!["/a".into(), "/b".into()]);
        assert_eq!(
            state.declined_findings.len(),
            2,
            "a retried override is not duplicated"
        );
        state.advance_review_bases(&["/a".into()]);
        assert_eq!(
            state.declined_findings.len(),
            1,
            "an unscoped entry ends at any move"
        );
        assert_eq!(
            state.declined_findings[0].repositories,
            vec![std::path::PathBuf::from("/b")]
        );
        let restored: TurnReviewState =
            serde_json::from_str(&serde_json::to_string(&state).unwrap()).unwrap();
        assert_eq!(restored, state);
        state.advance_review_bases(&["/b".into()]);
        assert!(state.declined_findings.is_empty());
    }

    #[test]
    fn the_declined_list_keeps_the_newest_entries_within_its_byte_budget() {
        let mut state = TurnReviewState::default();
        state.decline_findings([entry("first", "kept order")], vec![]);
        state.decline_findings([entry("second", "kept order")], vec![]);
        assert_eq!(
            state.declined_findings.len(),
            2,
            "within budget nothing goes"
        );

        let half = DECLINED_FINDINGS_BYTES / 2 - 2;
        state.decline_findings(
            [entry(&"a".repeat(half), "x"), entry(&"b".repeat(half), "y")],
            vec![],
        );
        let kept: Vec<_> = state
            .declined_findings
            .iter()
            .map(|entry| entry.finding.chars().next().unwrap())
            .collect();
        assert_eq!(kept, vec!['a', 'b'], "the oldest entries are dropped first");
        let size: usize = state
            .declined_findings
            .iter()
            .map(|entry| entry.finding.len() + entry.reason.len())
            .sum();
        assert!(size <= DECLINED_FINDINGS_BYTES);
    }
}
