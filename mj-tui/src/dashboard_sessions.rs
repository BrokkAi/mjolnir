use super::*;

use mj_chat::text_input::EditOutcome;
use ratatui::style::Style;

use mj_client::daemon::SessionTextMatchKind;

use crate::render::{headroom_color, quota_remaining_percent, weekly_quota_exhausted};

/// How much a session needs a person right now, from least to most.
///
/// The order is the order a person wants to be interrupted in: a failure
/// first, then a session nothing can be learned about because its worker is
/// unreachable, then a question the agent cannot proceed without, then an
/// important update, then an unread answer, then work in progress, idle, and
/// anything stopped or still starting. Rows and priority sorting retain the
/// session's status; notification dismissal belongs to the daemon.
#[derive(Debug, Clone, Copy, PartialEq, Eq, PartialOrd, Ord, Hash)]
pub enum AttentionLevel {
    Inactive,
    Idle,
    Working,
    Unread,
    Important,
    Waiting,
    Unreachable,
    Failed,
}

impl AttentionLevel {
    /// Whether the attention queue lists a session at this level.
    pub fn needs_person(self) -> bool {
        self >= Self::Unread
    }
}

/// Admission facts shared by the Sessions pane and resume search.
pub(crate) fn listed_top_level_session(
    session: &SessionRecord,
    workspace_id: &str,
    is_subagent: bool,
    verdict: mj_client::runtime_feed::SessionVerdict,
    transition: Option<SessionTransitionKind>,
    attention: impl FnOnce() -> AttentionLevel,
) -> bool {
    session.workspace_id == workspace_id
        && !is_subagent
        && (verdict.live_dashboard
            || transition.is_some()
            || (verdict.needs_person && attention().needs_person()))
}

pub(crate) fn openable_workspace_session(
    session: &SessionRecord,
    is_subagent: bool,
    verdict: mj_client::runtime_feed::SessionVerdict,
    transition: Option<SessionTransitionKind>,
    attention: impl FnOnce() -> AttentionLevel,
) -> bool {
    transition.is_none()
        && listed_top_level_session(
            session,
            &session.workspace_id,
            is_subagent,
            verdict,
            transition,
            attention,
        )
}

pub(crate) fn matches_session_metadata(
    session: &SessionRecord,
    source: &ProjectSourceIdentity,
    branch: &str,
    query: &str,
) -> bool {
    [
        session.listed_title().to_lowercase(),
        branch.to_lowercase(),
        session.id.to_lowercase(),
        source.short.to_lowercase(),
        source.full.to_lowercase(),
        session.last_profile.to_lowercase(),
        session.target_template_id.to_lowercase(),
    ]
    .iter()
    .any(|field| field.contains(query))
}

pub(crate) fn session_project_source(
    session: &SessionRecord,
    state: &State,
    config: &Config,
    sources: &SnapshotMap<String, ProjectSourceIdentity>,
) -> ProjectSourceIdentity {
    let session = state.project_identity_session(session);
    sources
        .get(&session.id)
        .cloned()
        .unwrap_or_else(|| session.project_source(config))
}

pub(crate) fn session_search_branch<'a>(session: &'a SessionRecord, state: &'a State) -> &'a str {
    match state.checkout(&session.id) {
        Ok(mj_core::state::Checkout::ManagedWorktree { worktree, .. }) => {
            Some(worktree.branch.as_str())
        }
        _ => None,
    }
    .or(session.launch_branch.as_deref())
    .unwrap_or_default()
}

/// One session the attention queue would take a person to.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct AttentionEntry {
    pub workspace_id: String,
    pub session_id: String,
    pub level: AttentionLevel,
}

/// A session the dashboard is moving to across a workspace switch. `open`
/// says whether arriving opens its conversation or only selects its row; the
/// workspace switch and the host both follow it.
#[derive(Debug, Clone, PartialEq, Eq)]
pub(crate) struct PendingNavigation {
    pub(crate) session_id: String,
    pub(crate) open: bool,
}

/// Keep workspace preference stable while attention navigation changes tabs.
pub(crate) struct AttentionNavigation {
    pub(super) session_id: String,
    workspace_id: Option<String>,
    queue_session_id: String,
}

/// The daemon's severity with local unread receipts applied. Only
/// [`crate::session_view::SessionFacts`] calls this; everything else reads
/// the level it keeps.
pub(crate) fn presentation_attention(
    dashboard: &DashboardState,
    session_id: &str,
) -> AttentionLevel {
    use mj_core::attention::SessionAttention;
    let served = dashboard
        .served_attention
        .get(session_id)
        .copied()
        .unwrap_or_default();
    // The session row, workspace badges, host notifications and notification
    // cards all read this projection. Locally accepted dismissals take effect
    // here before the daemon's next served-attention publication arrives.
    if matches!(
        served,
        SessionAttention::NeedsInput | SessionAttention::Important
    ) && dashboard.notification_dismissal_pending(session_id)
    {
        return AttentionLevel::Idle;
    }
    if served == SessionAttention::Important
        && matches!(dashboard.notification_dismissals.get(session_id), Some(mj_core::attention::NotificationDismissal::ReadThrough(through))
            if dashboard.state.sessions.get(session_id).is_some_and(|session| session.viewed_through_event_ordinal >= *through))
    {
        return AttentionLevel::Idle;
    }
    match served {
        SessionAttention::NeedsInput => AttentionLevel::Waiting,
        SessionAttention::Important => AttentionLevel::Important,
        SessionAttention::Unread => AttentionLevel::Unread,
        SessionAttention::Failed => AttentionLevel::Failed,
        SessionAttention::Unreachable => AttentionLevel::Unreachable,
        SessionAttention::Working => AttentionLevel::Working,
        SessionAttention::Idle => AttentionLevel::Idle,
        SessionAttention::Inactive | SessionAttention::Unknown => AttentionLevel::Inactive,
    }
}

/// The daemon's answer to the Sessions filter's text: which sessions have it
/// in a user or agent message. The text itself stays in [`SessionsFilter`];
/// this holds only what a background search found for it.
#[derive(Debug, Default)]
pub(crate) struct SessionsTextSearch {
    /// Bumped for every search asked for, and for a filter that no longer has
    /// text, so an answer to an older search is recognised and dropped.
    pub(crate) request_id: u64,
    pub(crate) sync: Option<crate::wiki_sync::SyncEpisode>,
    /// The text last asked about. `matches` answers it, or an earlier prefix
    /// of it while the newer search is out.
    pub(crate) asked: String,
    /// A search is out and has not answered.
    pub(crate) pending: Option<SessionsTextQuery>,
    /// The query that produced `matches`, independent of an in-flight refresh.
    answered_query: String,
    matches: BTreeMap<String, SessionTextMatchKind>,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub(crate) enum SessionsTextQuery {
    Typed,
    SyncRefresh,
}

impl SessionsTextSearch {
    /// Whether a conversation search is out and has not answered.
    pub(crate) fn is_pending(&self) -> bool {
        self.pending.is_some()
    }
}

impl DashboardState {
    pub(crate) fn command_session_id(&self) -> Option<&str> {
        self.command_session_override
            .as_deref()
            .or(self.selected_session_id())
    }

    pub(crate) fn command_session(&self) -> Option<&SessionRecord> {
        self.state.sessions.get(self.command_session_id()?)
    }

    pub(crate) fn selected_session(&self) -> Option<&SessionRecord> {
        self.state.sessions.get(
            self.command_session_override
                .as_deref()
                .or(self.selected_session_id())?,
        )
    }

    /// The live sessions the Sessions pane is showing, as indices into
    /// [`Self::ordered_sessions`].
    pub(crate) fn visible_session_indices(&self) -> Vec<usize> {
        self.session_order()
            .rows()
            .iter()
            .filter_map(|row| match row {
                SessionsRow::Session { index, .. } => Some(*index),
                _ => None,
            })
            .collect()
    }

    /// The rows the Sessions pane draws at every explicit size: a heading per
    /// project and one row per live session.
    ///
    /// Standard and Maximized use four-line session rows; Minimized keeps only
    /// each session's top summary line. Focus never changes the representation.
    #[cfg(test)]
    pub(crate) fn sessions_rows(&self) -> Vec<SessionsRow> {
        self.session_order().rows().to_vec()
    }

    /// The rows for `sessions`, in order, for [`Self::session_order`] to
    /// keep. `numbered` says whether more than one project is listed.
    pub(crate) fn derive_sessions_rows(
        &self,
        sessions: &[&SessionRecord],
        numbered: bool,
    ) -> Vec<SessionsRow> {
        // Two projects can share a short name, in which case both need their
        // full names to stay distinguishable.
        let mut short_names = BTreeMap::<String, BTreeSet<String>>::new();
        for session in sessions {
            let source = self.project_source(session);
            short_names
                .entry(source.short)
                .or_default()
                .insert(source.key);
        }
        let grouped = self.config.advanced.session_order == SessionOrder::Project
            && !self.sessions_ranked_by_match();
        let mut rows = Vec::new();
        let mut previous = None;
        let mut number = 0;
        for (index, session) in sessions.iter().enumerate() {
            let source = self.project_source(session);
            if grouped && previous.as_ref() != Some(&source.key) {
                number += 1;
                let label = if short_names
                    .get(&source.short)
                    .is_some_and(|projects| projects.len() > 1)
                {
                    source.full.clone()
                } else {
                    source.short.clone()
                };
                rows.push(SessionsRow::ProjectHeading {
                    key: source.key.clone(),
                    label,
                    number: (numbered && number <= 9).then_some(number),
                });
                previous = Some(source.key.clone());
            }
            rows.push(SessionsRow::Session {
                index,
                expanded: !self.collapsed_project_keys.contains(&source.key),
            });
        }
        rows
    }

    /// Where the selection sits among the rows on screen, for the table's
    /// highlight. `None` when nothing is selected or the selection is not on
    /// screen.
    pub(crate) fn selected_visible_index(&self) -> Option<usize> {
        let selected = self.selected_session_id()?;
        let order = self.session_order();
        let index = order.position(selected)?;
        order
            .rows()
            .iter()
            .filter_map(|row| match row {
                SessionsRow::Session { index, .. } => Some(*index),
                _ => None,
            })
            .position(|visible| visible == index)
    }

    /// Sessions visible in the selected workspace, grouped by project and
    /// ordered by creation. Stopped sessions appear only among a parent's
    /// sub-agents, after the rest; in-flight transitions remain visible
    /// regardless. The controller may feed all workspaces into one
    /// state snapshot; the tab is the local view filter.
    pub(crate) fn ordered_sessions(&self) -> Vec<&SessionRecord> {
        self.session_order()
            .ids()
            .iter()
            .filter_map(|id| self.state.sessions.get(id))
            .collect()
    }

    /// Where a session is in [`Self::ordered_sessions`], if it is listed.
    pub(crate) fn ordered_session_position(&self, session_id: &str) -> Option<usize> {
        self.session_order().position(session_id)
    }

    /// [`Self::ordered_sessions`] worked out from the inputs, and how many
    /// sessions the filter holds back, for [`Self::session_order`] to keep.
    pub(crate) fn derive_ordered_sessions(&self) -> (Vec<&SessionRecord>, usize) {
        let mut sessions = self.ordered_sessions_unfiltered();
        let selected = self.selected_session_id();
        if let Some(active) = selected.and_then(|id| self.state.sessions.get(id))
            && !sessions.iter().any(|session| session.id == active.id)
        {
            sessions.insert(0, active);
        }
        let Some(filter) = self.sessions_filter.as_ref() else {
            return (sessions, 0);
        };
        let listed = sessions.len();
        let mut kept = sessions
            .into_iter()
            .filter(|session| {
                Some(session.id.as_str()) == selected
                    || self.session_matches_filter(session, filter)
            })
            .collect::<Vec<_>>();
        let hidden = listed - kept.len();
        let query = filter.query.value().trim().to_lowercase();
        if !query.is_empty() {
            // A stable sort keeps the list's own order inside each group.
            kept.sort_by_key(|session| self.sessions_filter_rank(session, &query));
        }
        (kept, hidden)
    }

    pub(crate) fn session_outside_filter(&self, session: &SessionRecord) -> bool {
        Some(session.id.as_str()) == self.selected_session_id()
            && self
                .sessions_filter
                .as_ref()
                .is_some_and(|filter| !self.session_matches_filter(session, filter))
    }

    /// Whether one session survives the Sessions pane filter: its state is
    /// admitted and the query is found in its name, project, profile, or
    /// target, ignoring case.
    fn session_matches_filter(&self, session: &SessionRecord, filter: &SessionsFilter) -> bool {
        if let Some(state) = filter.state
            && !state.admits(self.attention_level(&session.id))
        {
            return false;
        }
        let query = filter.query.value().trim().to_lowercase();
        if query.is_empty() {
            return true;
        }
        self.session_matches_metadata(session, &query)
            || self.sessions_text.matches.contains_key(&session.id)
    }

    /// The workspace rows Open can focus, shared with the cross-workspace count.
    pub(crate) fn is_openable_workspace_session(&self, session: &SessionRecord) -> bool {
        openable_workspace_session(
            session,
            self.state.is_subagent_session(&session.id),
            self.verdict(&session.id),
            self.transition_kind(&session.id),
            || self.attention_level(&session.id),
        )
    }

    /// Matching workspace sessions not already shown by the Sessions pane.
    pub(crate) fn sessions_other_workspace_matches(&self) -> usize {
        self.session_order().other_workspace_matches()
    }

    pub(crate) fn derive_other_workspace_matches(&self) -> usize {
        let Some(filter) = self.sessions_filter.as_ref() else {
            return 0;
        };
        if self.child_workspace.is_some()
            || (filter.query.value().trim().is_empty() && filter.state.is_none())
        {
            return 0;
        }
        let query = filter.query.value().trim().to_lowercase();
        let current_answer = self.sessions_text.answered_query.to_lowercase() == query;
        self.state
            .sessions
            .values()
            .filter(|session| {
                Some(session.workspace_id.as_str()) != self.active_workspace_id()
                    && Some(session.id.as_str()) != self.selected_session_id()
                    && self.is_openable_workspace_session(session)
                    && filter
                        .state
                        .is_none_or(|state| state.admits(self.attention_level(&session.id)))
                    && (query.is_empty()
                        || self.session_matches_metadata(session, &query)
                        || (current_answer && self.sessions_text.matches.contains_key(&session.id)))
            })
            .count()
    }

    /// Whether the lower-cased `query` is in the session's name, id, project,
    /// profile, target, or branch.
    pub(crate) fn session_matches_metadata(&self, session: &SessionRecord, query: &str) -> bool {
        let source = self.project_source(session);
        let branch = session_search_branch(session, &self.state);
        matches_session_metadata(session, &source, branch, query)
    }

    /// Where a filtered session sorts: name and branch matches, then user
    /// message matches, then agent message matches. A session held in the list
    /// only because it is selected stays first.
    fn sessions_filter_rank(&self, session: &SessionRecord, query: &str) -> u8 {
        if self.session_matches_metadata(session, query) || self.session_outside_filter(session) {
            return 0;
        }
        match self.sessions_text.matches.get(&session.id) {
            Some(SessionTextMatchKind::User) => 1,
            _ => 2,
        }
    }

    /// Whether the filter's text puts the list in match order, which drops the
    /// project headings: a match list is not grouped by project.
    pub(crate) fn sessions_ranked_by_match(&self) -> bool {
        self.sessions_filter
            .as_ref()
            .is_some_and(|filter| !filter.query.value().trim().is_empty())
    }

    /// The search the daemon should run for the filter's text, with its
    /// request id, or `None` when the newest text was already asked about. The
    /// caller runs it in the background and hands the answer to
    /// [`Self::apply_sessions_text`]; the render loop never waits for it.
    pub fn next_sessions_text_search(&mut self) -> Option<(u64, String)> {
        let query = self
            .sessions_filter
            .as_ref()
            .map(|filter| filter.query.value().trim().to_owned())
            .unwrap_or_default();
        let search = &mut self.sessions_text;
        if query == search.asked {
            return None;
        }
        search.request_id = search.request_id.wrapping_add(1);
        if query.is_empty() {
            **search = SessionsTextSearch {
                request_id: search.request_id,
                ..SessionsTextSearch::default()
            };
            self.clamp_selections();
            return None;
        }
        if search.sync.is_none() {
            search.sync = Some(crate::wiki_sync::SyncEpisode {
                id: search.request_id,
                status: None,
            });
        }
        // Matches for what was typed so far still hold for a longer text
        // among the rows they name; for any other text they do not.
        if !query
            .to_lowercase()
            .starts_with(&search.asked.to_lowercase())
        {
            search.matches.clear();
        }
        search.asked.clone_from(&query);
        search.pending = Some(SessionsTextQuery::Typed);
        Some((search.request_id, query))
    }

    /// Takes the daemon's answer to the search
    /// [`Self::next_sessions_text_search`] handed out. An answer to an older
    /// search is dropped.
    pub fn apply_sessions_text(
        &mut self,
        request_id: u64,
        result: Result<Vec<mj_client::daemon::SessionTextMatch>, String>,
    ) {
        if request_id != self.sessions_text.request_id {
            return;
        }
        if let Err(error) = &result
            && self.sessions_text.pending == Some(SessionsTextQuery::SyncRefresh)
            && let Some(sync) = &mut self.sessions_text.sync
        {
            sync.status = Some(Err(error.clone()));
        }
        self.sessions_text.pending = None;
        match result {
            Ok(matches) => {
                self.sessions_text.answered_query = self.sessions_text.asked.clone();
                self.sessions_text.matches = matches
                    .into_iter()
                    .map(|found| (found.session_id, found.kind))
                    .collect();
                self.settle_sessions_filter();
            }
            Err(error) => {
                self.sessions_text.matches.clear();
                self.set_notice(format!("Conversation search failed: {error}"));
            }
        }
    }

    /// Opens the Sessions filter for typing, keeping any state filter that
    /// is already in force.
    pub(crate) fn begin_sessions_filter(&mut self) {
        let filter = self
            .sessions_filter
            .get_or_insert_with(SessionsFilter::default);
        filter.editing = true;
        self.focus_sessions();
    }

    /// The text the pane title shows for the filter in force, or empty.
    pub(crate) fn sessions_filter_label(&self) -> String {
        let Some(filter) = self.sessions_filter.as_ref() else {
            return String::new();
        };
        let mut parts = Vec::new();
        if filter.editing || !filter.query.is_empty() {
            parts.push(format!("/{}", filter.query.value()));
        }
        if let Some(state) = filter.state {
            parts.push(state.label().to_owned());
        }
        if self.sessions_text.is_pending() {
            parts.push("searching…".to_owned());
        }
        parts.join(" · ")
    }

    /// How many rows the Sessions filter is holding back, or zero when no
    /// filter is in force. A shortened list that does not say it is shortened
    /// reads as the whole truth.
    pub(crate) fn sessions_hidden_count(&self) -> usize {
        self.session_order().hidden()
    }

    /// Whether `Esc` on the Sessions pane (outside filter text editing) clears
    /// the active filter instead of falling through to child-workspace exit.
    ///
    /// Top-level workspaces have no default filter, so any filter clears on
    /// `Esc`. Worker child scopes default to `NotIdle`: while rows are visible
    /// under that default filter alone, `Esc` returns to the parent workspace
    /// instead of unmasking idle children; when the filter differs from the
    /// scope default or hides every row (matching the empty pane's "Esc clears
    /// the filter" prompt), `Esc` clears the filter first.
    pub(crate) fn esc_clears_sessions_filter(&self) -> bool {
        let Some(filter) = self.sessions_filter.as_ref() else {
            return false;
        };
        let is_scope_default = filter.query.is_empty()
            && Self::default_sessions_state_filter_for(self.child_workspace.as_ref())
                .is_some_and(|default| filter.state == Some(default));
        !is_scope_default || self.session_order().ids().is_empty()
    }

    /// Answers a key for the Sessions filter, or `None` when the filter does
    /// not claim it. While editing, printable keys are text and the arrows
    /// still move the selection; `Enter` keeps the filter and returns the
    /// letters to the pane; `Esc` clears the text and leaves the input. When
    /// not editing, the state letters narrow the list and `Esc` drops the whole
    /// filter whenever [`Self::esc_clears_sessions_filter`] holds.
    pub(crate) fn handle_sessions_filter_key(&mut self, key: KeyEvent, plain: bool) -> Option<()> {
        let editing = self
            .sessions_filter
            .as_ref()
            .is_some_and(|filter| filter.editing);
        if editing {
            self.set_session_action_focus(None);
            let filter = self.sessions_filter.as_mut()?;
            match key.code {
                KeyCode::Enter => {
                    filter.editing = false;
                    if filter.query.is_empty() && filter.state.is_none() {
                        *self.sessions_filter = None;
                    }
                }
                KeyCode::Esc => {
                    // Esc clears the text and leaves the input. A state
                    // filter stays until Esc on the pane drops it.
                    filter.query.clear();
                    filter.editing = false;
                    if filter.state.is_none() {
                        *self.sessions_filter = None;
                    }
                }
                // Everything else is line editing: the shared single-line
                // editor takes the readline keys, and leaves the arrows Up and
                // Down (and anything it does not know) to the pane.
                _ => {
                    if matches!(filter.query.handle_key(key), EditOutcome::Unhandled) {
                        return None;
                    }
                }
            }
            self.clamp_selections();
            return Some(());
        }
        if !plain {
            return None;
        }
        match key.code {
            KeyCode::Esc if self.esc_clears_sessions_filter() => {
                self.clear_sessions_filter();
                return Some(());
            }
            KeyCode::Char(letter) if SessionStateFilter::from_letter(letter).is_some() => {
                let state = SessionStateFilter::from_letter(letter)?;
                match (state, self.sessions_filter.as_mut()) {
                    (None, None) => return None,
                    (None, Some(filter)) => {
                        filter.state = None;
                        if filter.query.is_empty() {
                            *self.sessions_filter = None;
                        }
                    }
                    (Some(state), Some(filter)) => filter.state = Some(state),
                    (Some(state), None) => {
                        *self.sessions_filter = Some(SessionsFilter {
                            query: mj_chat::text_input::TextInput::new(),
                            state: Some(state),
                            editing: false,
                        });
                    }
                }
            }
            _ => return None,
        }
        self.settle_sessions_filter();
        Some(())
    }

    /// Drops the whole Sessions filter, the search text and the state
    /// together. `Esc` on the pane and the `×` at the end of the filter's
    /// title label both come here.
    pub(crate) fn clear_sessions_filter(&mut self) {
        *self.sessions_filter = None;
        self.settle_sessions_filter();
    }

    /// Settles the selection after the Sessions filter changed.
    fn settle_sessions_filter(&mut self) {
        self.clamp_selections();
        // A filter that hides every row leaves the focus on the action row,
        // because there is nothing to select. Once a row is back, it takes the
        // focus again, so the person lands on a session rather than on Create.
        if !self.visible_session_indices().is_empty() {
            self.set_session_action_focus(None);
        }
    }

    /// Lists live and transitioning top-level sessions, plus stopped sessions
    /// while the daemon says they need a person.
    pub(crate) fn is_listed_top_level_session(
        &self,
        session: &SessionRecord,
        workspace_id: &str,
    ) -> bool {
        listed_top_level_session(
            session,
            workspace_id,
            self.state.is_subagent_session(&session.id),
            self.verdict(&session.id),
            self.transition_kind(&session.id),
            || self.attention_level(&session.id),
        )
    }

    fn ordered_sessions_unfiltered(&self) -> Vec<&SessionRecord> {
        if let Some(workspace) = self.child_workspace.as_ref() {
            let parent_id = &workspace.parent_id;
            let mut children = self
                .managed_child_ids_of_kind(parent_id, workspace.kind)
                .into_iter()
                .filter_map(|id| self.state.sessions.get(&id))
                .collect::<Vec<_>>();
            if workspace.kind == mj_core::subagent::SubagentKind::Worker {
                children.extend(
                    self.native_by_parent
                        .get(parent_id)
                        .into_iter()
                        .flatten()
                        .filter_map(|id| self.state.sessions.get(id)),
                );
            }
            children.sort_by_cached_key(|session| {
                let group = if let Some(pane) = self.native_agents.get(&session.id) {
                    if pane.agent.state == mj_core::native_agent::NativeAgentState::Running {
                        0
                    } else if pane.agent.availability
                        == mj_core::native_agent::NativeAgentAvailability::Available
                    {
                        1
                    } else {
                        2
                    }
                } else if self.session_is_working(&session.id) {
                    0
                } else if session.state == SessionState::Running {
                    1
                } else {
                    2
                };
                (
                    session.state == SessionState::Stopped,
                    group,
                    session.creation_order_key(),
                )
            });
            return children;
        }
        let Some(active_workspace_id) = self.active_workspace_id.as_deref() else {
            return Vec::new();
        };
        let active = self
            .listed_session_candidates()
            .into_iter()
            .filter(|session| self.is_listed_top_level_session(session, active_workspace_id))
            .collect::<Vec<_>>();
        let mut active = active;
        if self.config.advanced.session_order == SessionOrder::Priority {
            let facts = self.session_facts();
            active.sort_by_cached_key(|session| {
                (
                    session.state == SessionState::Stopped,
                    std::cmp::Reverse(facts.attention_level(&session.id)),
                    std::cmp::Reverse(self.last_activity_ms(&session.id)),
                    session.creation_order_key(),
                )
            });
            return active;
        }
        // Grouping keeps this order, so stopped sessions end each project.
        active.sort_by_cached_key(|session| {
            (
                session.state == SessionState::Stopped,
                session.creation_order_key(),
            )
        });
        let mut groups = BTreeMap::<String, Vec<&SessionRecord>>::new();
        for session in active {
            groups
                .entry(self.project_source(session).key)
                .or_default()
                .push(session);
        }
        let mut groups = groups.into_values().collect::<Vec<_>>();
        // Display spelling must not split sessions with the same canonical key.
        groups.sort_by_cached_key(|sessions| {
            let source = self.project_source(sessions[0]);
            (source.short.to_lowercase(), source.full, source.key)
        });
        groups.into_iter().flatten().collect()
    }

    pub fn project_source(&self, session: &SessionRecord) -> ProjectSourceIdentity {
        session_project_source(session, &self.state, &self.config, &self.project_sources)
    }

    pub fn has_resolved_project_source(&self, session_id: &str) -> bool {
        self.project_sources.contains_key(session_id)
    }

    pub fn set_project_source(&mut self, session_id: &str, source: ProjectSourceIdentity) {
        if self.state.owns_environment(session_id) == Some(true) {
            if self.project_sources.get(session_id) != Some(&source) {
                self.project_sources.insert(session_id.to_owned(), source);
                self.rebuild_resume_rows();
            }
            self.clamp_selections();
        }
    }

    pub(crate) fn project_keys(&self) -> Vec<String> {
        self.session_order().project_keys().to_vec()
    }

    /// Whether this session's project draws its full four-row form. Projects
    /// default to expanded; only an explicit collapse takes that away.
    pub fn project_is_expanded(&self, session: &SessionRecord) -> bool {
        !self
            .collapsed_project_keys
            .contains(&self.project_source(session).key)
    }

    /// Collapses an expanded project or expands a collapsed one, leaving
    /// every other project alone.
    pub(crate) fn toggle_project(&mut self, project_key: &str) {
        if !self.collapsed_project_keys.remove(project_key) {
            self.collapsed_project_keys.insert(project_key.to_owned());
        }
    }

    pub(crate) fn toggle_selected_project(&mut self) {
        let key = self
            .selected_session()
            .map(|session| self.project_source(session).key);
        if let Some(key) = key {
            self.toggle_project(&key);
        }
    }

    pub(crate) fn toggle_project_number(&mut self, number: usize) {
        if number == 0 {
            return;
        }
        if self.config.advanced.session_order == SessionOrder::Priority {
            self.set_notice("Projects are not grouped in priority order; see Settings → Advanced.");
            return;
        }
        if let Some(key) = self.project_keys().get(number - 1).cloned() {
            self.toggle_project(&key);
        }
    }

    /// The attention level of one session, wherever it lives.
    ///
    /// A parent whose Mjolnir sub-agent is waiting on a question reads as
    /// waiting too. The child has no row outside the Sub-agents view, so
    /// without this nothing a person normally looks at would show that the
    /// child needs them (R11-1).
    pub fn attention_level(&self, session_id: &str) -> AttentionLevel {
        self.session_facts().attention_level(session_id)
    }

    pub fn interrupt_all_finished(&mut self, requested: usize, failures: Vec<(String, String)>) {
        let Some((id, error)) = failures.first() else {
            self.set_notice(if requested == 0 {
                "Nothing is running any more.".to_owned()
            } else {
                format!(
                    "Sent an interrupt to {}.",
                    crate::widgets::counted(requested, "turn", "turns")
                )
            });
            return;
        };
        let name = self
            .state
            .sessions
            .get(id)
            .map_or(id.as_str(), |session| session.listed_title());
        self.set_notice(format!(
            "Could not interrupt {} of {}; {name}: {error}",
            failures.len(),
            crate::widgets::counted(requested, "turn", "turns"),
        ));
    }

    /// The child whose open form makes `parent_id` read as waiting when the
    /// parent itself is not, so a person is taken to that form.
    pub(crate) fn waiting_child_of(&self, parent_id: &str) -> Option<String> {
        self.form_holders
            .get(parent_id)
            .filter(|holder| holder.as_str() != parent_id)
            .cloned()
    }

    /// What kind of child [`Self::waiting_child_of`] names, for its label.
    pub(crate) fn waiting_child_kind(
        &self,
        parent_id: &str,
    ) -> Option<mj_core::subagent::SubagentKind> {
        let child = self.waiting_child_of(parent_id)?;
        self.state
            .subagents
            .get(&child)
            .map(|relation| relation.kind)
    }

    /// Whether Stop or Restart would interrupt this session's own work.
    pub(crate) fn has_active_work(&self, session_id: &str) -> bool {
        self.verdict(session_id).active_work
    }

    /// Whether a live, reachable session is computing right now: the fact the
    /// Sessions row's spinner, a parent's sub-agent count and the Sub-agents
    /// view's ordering all read, so they cannot disagree.
    pub(crate) fn session_is_working(&self, session_id: &str) -> bool {
        self.verdict(session_id).working
    }

    /// The most recent activity the dashboard knows for a session, for
    /// ordering sessions that share an attention level.
    fn last_activity_ms(&self, session_id: &str) -> u64 {
        self.session_details
            .get(session_id)
            .and_then(|detail| detail.last_activity_at_ms)
            .unwrap_or(0)
    }

    /// Every unmuted session in every workspace that needs a person, most
    /// urgent first, then the current workspace, then newest activity.
    pub fn attention_queue(&self) -> Vec<AttentionEntry> {
        self.attention_queue_for_workspace(self.active_workspace_id())
    }

    fn attention_queue_for_workspace(&self, workspace_id: Option<&str>) -> Vec<AttentionEntry> {
        let mut entries = self
            .state
            .sessions
            .values()
            .filter(|session| !session.notifications_ignored)
            .filter_map(|session| {
                let level = self.attention_notice_level(&session.id);
                level.needs_person().then(|| {
                    (
                        std::cmp::Reverse(level),
                        Some(session.workspace_id.as_str()) != workspace_id,
                        std::cmp::Reverse(self.last_activity_ms(&session.id)),
                        session.id.clone(),
                        session.workspace_id.clone(),
                    )
                })
            })
            .collect::<Vec<_>>();
        entries.sort();
        entries
            .into_iter()
            .map(|(level, _, _, session_id, workspace_id)| AttentionEntry {
                workspace_id,
                session_id,
                level: level.0,
            })
            .collect()
    }

    /// The most urgent unseen level and the number of sessions at that level.
    fn attention_summary<'a>(
        &self,
        sessions: impl IntoIterator<Item = &'a SessionRecord>,
    ) -> Option<(AttentionLevel, usize)> {
        sessions
            .into_iter()
            .filter(|session| !session.notifications_ignored)
            .filter_map(|session| {
                let level = self.attention_notice_level(&session.id);
                level.needs_person().then_some(level)
            })
            .fold(None, |summary, level| match summary {
                Some((top, count)) if level == top => Some((top, count + 1)),
                Some((top, count)) if level < top => Some((top, count)),
                Some(_) => Some((level, 1)),
                None => Some((level, 1)),
            })
    }

    /// The badge for the sessions of one workspace, for its tab.
    pub(crate) fn workspace_attention_summary(
        &self,
        workspace_id: &str,
    ) -> Option<(AttentionLevel, usize)> {
        self.attention_summary(
            self.state
                .sessions
                .values()
                .filter(|session| session.workspace_id == workspace_id),
        )
    }

    /// The badge for the visible sessions of one project, for a folded
    /// heading.
    pub(crate) fn project_attention_summary(
        &self,
        project_key: &str,
    ) -> Option<(AttentionLevel, usize)> {
        let order = self.session_order();
        self.attention_summary(
            order
                .ids()
                .iter()
                .enumerate()
                .filter(|(index, _)| order.project(*index) == Some(project_key))
                .filter_map(|(_, id)| self.state.sessions.get(id)),
        )
    }

    /// The badge for every session the Sessions pane is showing, for its
    /// title while the pane is minimized.
    pub(crate) fn sessions_attention_summary(&self) -> Option<(AttentionLevel, usize)> {
        self.attention_summary(self.ordered_sessions())
    }

    /// The badge for every session that needs a person, anywhere.
    pub(crate) fn attention_badge_summary(&self) -> Option<(AttentionLevel, usize)> {
        let queue = self.attention_queue();
        let top = queue.iter().map(|entry| entry.level).max()?;
        Some((top, queue.iter().filter(|entry| entry.level == top).count()))
    }

    /// Moves to the next (`1`) or previous (`-1`) session in the attention
    /// queue, counting from the selected session when it is in the queue and
    /// from the top otherwise. Consecutive steps retain their starting
    /// workspace preference so switching tabs cannot strand notifications.
    pub(crate) fn step_attention(&mut self, delta: isize) -> DashboardAction {
        let navigation = self.attention_navigation.as_ref().filter(|navigation| {
            self.selected_session_id() == Some(navigation.session_id.as_str())
        });
        let mut workspace_id = navigation
            .map(|navigation| navigation.workspace_id.clone())
            .unwrap_or_else(|| self.active_workspace_id().map(str::to_owned));
        let mut queue = self.attention_queue_for_workspace(workspace_id.as_deref());
        if queue.is_empty() {
            self.attention_navigation = None;
            self.set_notice("Nothing is waiting for you.");
            return DashboardAction::None;
        }
        let position = navigation
            .map(|navigation| navigation.queue_session_id.as_str())
            .or_else(|| self.selected_session_id())
            .and_then(|selected| queue.iter().position(|entry| entry.session_id == selected));
        // Resolving the selected notification ends this traversal.
        if position.is_none() && workspace_id.as_deref() != self.active_workspace_id() {
            workspace_id = self.active_workspace_id().map(str::to_owned);
            queue = self.attention_queue();
        }
        let target = match position {
            Some(position) => {
                let len = queue.len() as isize;
                queue[(position as isize + delta).rem_euclid(len) as usize].clone()
            }
            None if delta < 0 => queue[queue.len() - 1].clone(),
            None => queue[0].clone(),
        };
        // A parent waiting only on a child leads to the child's form, in the
        // Sub-agents or Reviewers workspace where that child is listed.
        let child = (target.level == AttentionLevel::Waiting)
            .then(|| match &self.notification_cards {
                Some(cards) => cards.get(&target.session_id).and_then(|card| {
                    card.holder
                        .as_ref()
                        .filter(|holder| *holder != &target.session_id)
                        .cloned()
                }),
                None => self.waiting_child_of(&target.session_id),
            })
            .flatten();
        let queue_session_id = target.session_id.clone();
        let (session_id, action) = if let Some(child) = child {
            let action = self.focus_session_from_cpu_report(&child);
            (child, action)
        } else if !self.state.is_subagent_session(&target.session_id)
            && self
                .state
                .sessions
                .get(&target.session_id)
                .is_some_and(|session| !session.state.is_active())
        {
            // The row's conversation area says what to do with it; the
            // notice names the session and what failed.
            let notice = self.notice_naming_workspace(
                &target.session_id,
                format!(
                    "{} stopped: {}",
                    self.session_notice_name(&target.session_id),
                    self.session_failure_text(&target.session_id),
                ),
            );
            self.set_notice(notice);
            let action = self.move_to_session(&target.workspace_id, &target.session_id, false);
            (target.session_id, action)
        } else {
            let action = self.focus_session_from_cpu_report(&target.session_id);
            (target.session_id, action)
        };
        self.attention_navigation = Some(AttentionNavigation {
            session_id,
            workspace_id,
            queue_session_id,
        });
        action
    }

    /// Moves the dashboard to one session, wherever it lives.
    ///
    /// A session in another workspace is reached by recording it as that
    /// workspace's selection and asking the host to switch: the host restores
    /// the selection when the tab changes and opens its conversation, exactly
    /// as it does for a tab the person clicks.
    pub(crate) fn focus_session_anywhere(
        &mut self,
        workspace_id: &str,
        session_id: &str,
    ) -> DashboardAction {
        self.move_to_session(workspace_id, session_id, true)
    }

    fn move_to_session(
        &mut self,
        workspace_id: &str,
        session_id: &str,
        open: bool,
    ) -> DashboardAction {
        if self.child_workspace.is_some() {
            self.switch_child_scope(None);
            self.sessions_scroll.set(0);
        }
        if self.active_workspace_id.as_deref() != Some(workspace_id) {
            let view = self
                .workspace_views
                .entry(workspace_id.to_owned())
                .or_insert_with(|| WorkspaceViewState {
                    sessions_scroll: 0,
                    sessions_wheel_scrolled_from: None,
                    targets_scroll: 0,
                    quota_scroll: 0,
                    capacity_index: 0,
                    quota_selection: None,
                    pane_sizes: PaneSizes::default(),
                    conversation_layout: mj_core::workspace::ConversationLayout::default(),
                    collapsed_project_keys: BTreeSet::new(),
                    focus: Focus::Prompt,
                });
            view.focus = if open { Focus::Prompt } else { Focus::Sessions };
            self.pending_navigation = Some(PendingNavigation {
                session_id: session_id.to_owned(),
                open,
            });
            return DashboardAction::SelectWorkspace {
                workspace_id: workspace_id.to_owned(),
            };
        }
        if let Some(session) = self.state.sessions.get(session_id) {
            let key = self.project_source(session).key;
            self.collapsed_project_keys.remove(&key);
        }
        self.select_active_session(session_id);
        self.clear_filter_hiding_selection();
        if open {
            self.open_selected_session()
        } else {
            self.focus = Focus::Sessions;
            DashboardAction::None
        }
    }

    /// Opens a session selected from the CPU report. Managed sub-agents live
    /// in their direct parent's virtual workspace, so crossing workspaces
    /// carries both the child selection and the parent view to restore.
    pub(crate) fn focus_session_from_cpu_report(&mut self, session_id: &str) -> DashboardAction {
        let Some(session) = self.state.sessions.get(session_id) else {
            return DashboardAction::None;
        };
        let session_workspace = session.workspace_id.clone();
        let parent_id = self
            .state
            .subagents
            .get(session_id)
            .map(|relation| relation.parent_session_id.clone());
        self.cancel_modal();

        if let Some(parent_id) = parent_id {
            let Some(parent) = self.state.sessions.get(&parent_id) else {
                return DashboardAction::None;
            };
            let parent_workspace = parent.workspace_id.clone();
            if self.active_workspace_id() == Some(parent_workspace.as_str()) {
                let kind = self.state.subagents[session_id].kind;
                if kind == mj_core::subagent::SubagentKind::Reviewer {
                    self.open_reviewer_workspace(parent_id);
                } else {
                    self.open_subagent_workspace(parent_id);
                }
                self.select_active_session(session_id);
                self.clear_filter_hiding_selection();
                return self.open_selected_session();
            }

            let action = self.focus_session_anywhere(&parent_workspace, session_id);
            if matches!(action, DashboardAction::SelectWorkspace { .. }) {
                self.navigation_subagent_parent = Some(parent_id);
            }
            return action;
        }

        self.focus_session_anywhere(&session_workspace, session_id)
    }

    /// Drops a Sessions filter that hides the session the person just went
    /// to. The list keeps a selected row even when the filter does not match
    /// it, so this asks the filter, not the list.
    pub(crate) fn clear_filter_hiding_selection(&mut self) {
        if self
            .selected_session_id()
            .and_then(|id| self.state.sessions.get(id))
            .is_some_and(|session| self.session_outside_filter(session))
        {
            *self.sessions_filter = None;
        }
    }

    /// Records a fresh reading of a session's checkout, or why there is none.
    pub fn set_git_status(
        &mut self,
        session_id: String,
        result: Result<mj_core::local_git::SessionGitStatus, String>,
    ) {
        if self.state.sessions.contains_key(&session_id) {
            self.git_status.insert(session_id, result);
        }
    }

    /// Asks the host to read one session's checkout now, and remembers the
    /// request so the periodic probe does not repeat it straight away.
    pub(crate) fn request_git_probe(&mut self, session_id: &str) -> DashboardAction {
        self.git_probe_at
            .insert(session_id.to_owned(), Instant::now());
        DashboardAction::ProbeGitStatus {
            session_id: session_id.to_owned(),
        }
    }

    /// The visible live sessions whose checkout has not been read in the last
    /// minute, oldest reading first, at most `limit` of them: the host reads
    /// every one returned, and each is recorded as read.
    pub fn git_probe_candidates(&mut self, now: Instant, limit: usize) -> Vec<String> {
        const REFRESH: Duration = Duration::from_secs(60);
        let mut due = self
            .ordered_sessions()
            .into_iter()
            .filter(|session| session.state.is_active() && session.target.is_some())
            .filter(|session| !self.session_operations.contains_key(&session.id))
            .filter(|session| self.transition_kind(&session.id).is_none())
            .map(|session| {
                (
                    self.git_probe_at.get(&session.id).copied(),
                    session.id.clone(),
                )
            })
            .filter(|(probed, _)| probed.is_none_or(|probed| now.duration_since(probed) >= REFRESH))
            .collect::<Vec<_>>();
        due.sort();
        // Only what the host will read this pass counts as read. The rest
        // stay due, so the next pass reaches them.
        due.truncate(limit);
        for (_, id) in &due {
            self.git_probe_at.insert(id.clone(), now);
        }
        due.into_iter().map(|(_, id)| id).collect()
    }

    /// The branch text a session row carries, when its checkout has been
    /// read and is a repository.
    pub(crate) fn git_row_text(&self, session_id: &str) -> Option<String> {
        self.git_status
            .get(session_id)
            .and_then(|status| status.as_ref().ok())
            .map(|status| status.row_text_with(mj_chat::theme::ascii()))
            .filter(|text| !text.is_empty())
    }

    /// Clears the unread marker on the sessions the active workspace lists,
    /// which is exactly the set its tab badge counts. A session with no row
    /// contributes to no badge, so leaving it unread hides nothing.
    pub(crate) fn mark_all_read(&mut self) -> DashboardAction {
        use mj_core::attention::{NotificationDismissal, NotificationKind};

        let listed = self
            .ordered_sessions_unfiltered()
            .into_iter()
            .map(|session| session.id.clone())
            .collect::<Vec<_>>();
        let mut receipts = Vec::new();
        for session_id in listed {
            let legacy_through = match self.notification_dismissals.get(&session_id) {
                Some(NotificationDismissal::ReadThrough(through)) => Some(*through),
                _ => None,
            };
            let important_through = self
                .notification_cards
                .as_ref()
                .and_then(|cards| cards.get(&session_id))
                .and_then(|card| {
                    card.entries
                        .iter()
                        .filter(|entry| entry.kind == NotificationKind::Important)
                        .map(|entry| entry.completed_ordinal)
                        .max()
                });
            let through = self
                .unread_frontiers
                .get(&session_id)
                .copied()
                .max(legacy_through)
                .max(important_through);
            let Some(through) = through else {
                continue;
            };
            let Some(session) = self.state.sessions.get_mut(&session_id) else {
                continue;
            };
            if through > session.viewed_through_event_ordinal {
                session.viewed_through_event_ordinal = through;
                if let Some(detail) = self.session_details.get_mut(&session_id) {
                    detail.clear_unread();
                }
                receipts.push((session_id, through));
            }
        }
        if !receipts.is_empty() {
            self.refresh_notification_cards();
        }
        if receipts.is_empty() {
            self.set_notice("No unread sessions in this workspace.");
            DashboardAction::None
        } else {
            self.set_notice("Marked this workspace read; questions and failures stay flagged.");
            DashboardAction::MarkAllRead { receipts }
        }
    }

    pub(crate) fn compatible_profiles(&self, session_id: &str) -> Vec<(&String, HarnessKind)> {
        if self.session_record(session_id).is_none() {
            return Vec::new();
        }
        self.config
            .profiles
            .iter()
            .filter(|(id, _)| self.profile_offered(id))
            .map(|(id, profile)| (id, profile.kind))
            .collect()
    }

    /// One row of the profile picker tables: a blank indent, the profile id,
    /// the harness, and the two quota percentages remaining. The picker pads
    /// the cells into aligned columns.
    pub(crate) fn profile_choice(&self, id: &str, harness: HarnessKind) -> PickerChoice {
        let (weekly, five_hour) = self.profile_quota_cells(id);
        PickerChoice::table(vec![
            PickerCell::blank(),
            PickerCell::text(id),
            PickerCell::text(harness.display_name()),
            weekly,
            five_hour,
        ])
    }

    /// One expanded profile row in the new-session picker: blank PROVIDER
    /// column, individual profile name in the PROFILE column, and quota cells.
    pub(crate) fn new_wizard_profile_choice(&self, id: &str) -> PickerChoice {
        let (weekly, five_hour) = self.profile_quota_cells(id);
        PickerChoice::table(vec![
            PickerCell::blank(),
            PickerCell::blank(),
            PickerCell::text(id),
            weekly,
            five_hour,
        ])
    }

    /// Best-effort preview of which offered profile in `candidates` would be
    /// selected by quota load balancing, using the same quota and
    /// remaining-headroom signals already cached on the dashboard.
    pub(crate) fn predicted_profile_for_candidates(&self, candidates: &[&str]) -> Option<String> {
        candidates
            .iter()
            .copied()
            .filter_map(|id| self.profile_prediction_key(id).map(|key| (key, id)))
            .min_by_key(|(key, _)| *key)
            .map(|(_, id)| id.to_owned())
    }

    /// Preview of which profile in `provider` would be used when launching with
    /// that provider row selected.
    pub(crate) fn predicted_provider_profile(
        &self,
        provider: &mj_core::config::QuotaProvider,
    ) -> Option<String> {
        let candidates: Vec<&str> = self
            .offered_profiles()
            .filter(|(id, profile)| {
                &crate::render::quota_pools::profile_provider(id, profile, &self.quota_providers)
                    == provider
            })
            .map(|(id, _)| id)
            .collect();
        self.predicted_profile_for_candidates(&candidates)
    }

    /// Preview of which profile `Auto (Primary)` would select among offered
    /// profiles whose discovered capabilities offer a configured primary model.
    pub(crate) fn predicted_auto_primary_profile(&self) -> Option<String> {
        let choices = self.config.subagents.primary_choices();
        if choices.is_empty() {
            return None;
        }
        let resolved_choices: Vec<(&mj_core::config::SubagentChoice, String)> = choices
            .iter()
            .map(|choice| {
                (
                    choice,
                    self.profile_capabilities
                        .model_id(&self.config, &choice.model),
                )
            })
            .collect();
        let mut candidates = Vec::new();
        for (id, profile) in self.offered_profiles() {
            let Some(entry) = self
                .profile_capabilities
                .profiles
                .get(&profile.capabilities_key(id))
            else {
                continue;
            };
            let mj_core::profile_capabilities::CapabilityState::Ready(profile_choices) =
                &entry.choices
            else {
                continue;
            };
            let matches_primary = resolved_choices.iter().any(|(choice, identity)| {
                let Some(offer) =
                    mj_core::model_catalog::offer(&profile_choices.models, identity, &choice.model)
                else {
                    return false;
                };
                match choice.effort.as_deref() {
                    None => true,
                    Some(requested) => matches!(
                        entry.efforts.get(&offer.value),
                        Some(mj_core::profile_capabilities::CapabilityState::Ready(efforts))
                            if efforts.iter().any(|effort| effort.value == requested)
                    ),
                }
            });
            if matches_primary {
                candidates.push(id);
            }
        }
        self.predicted_profile_for_candidates(&candidates)
    }

    fn profile_prediction_key<'a>(&self, id: &'a str) -> Option<(u8, bool, u8, u8, &'a str)> {
        let unpreferred = !self.quota_preferred.contains(id);
        if self.quota_refreshing.contains(id) {
            return Some((1, unpreferred, u8::MAX, u8::MAX, id));
        }
        let Some(quota) = self.quotas.get(id) else {
            return Some((1, unpreferred, u8::MAX, u8::MAX, id));
        };
        if quota.error.is_some() {
            return Some((4, unpreferred, u8::MAX, u8::MAX, id));
        }
        if quota.is_usage_priced() {
            return Some((2, unpreferred, u8::MAX, u8::MAX, id));
        }
        let primary = quota.summary_window().and_then(quota_remaining_percent);
        let five_hour = quota.five_hour_window().and_then(quota_remaining_percent);
        if weekly_quota_exhausted(quota) || primary == Some(0) || five_hour == Some(0) {
            return None;
        }
        Some(match primary {
            // Subscriptions at the 1% reserve floor rank behind unknown quota
            // and usage-priced fallback, matching `profile_scheduler`'s tiering.
            Some(primary) if primary <= 1 || five_hour.is_some_and(|v| v <= 1) => (
                3,
                unpreferred,
                100u8.saturating_sub(primary),
                100u8.saturating_sub(five_hour.unwrap_or(100)),
                id,
            ),
            Some(primary) => (
                0,
                unpreferred,
                100u8.saturating_sub(primary),
                100u8.saturating_sub(five_hour.unwrap_or(100)),
                id,
            ),
            None => (1, unpreferred, u8::MAX, u8::MAX, id),
        })
    }

    /// The WEEKLY and 5H cells of a profile picker row, as percentages
    /// remaining coloured by how much headroom they leave. The five-hour cell
    /// stays blank whenever there is no five-hour figure worth reading: a
    /// profile that is refreshing, failing, usage-priced, or out of weekly
    /// quota altogether.
    pub(crate) fn profile_quota_cells(&self, id: &str) -> (PickerCell, PickerCell) {
        let plain = |text: &str| (PickerCell::text(text), PickerCell::blank());
        if self.quota_refreshing.contains(id) {
            return plain("refreshing");
        }
        let Some(quota) = self.quotas.get(id) else {
            return plain("refreshing");
        };
        if quota.error.is_some() {
            return plain(
                &quota
                    .error_label()
                    .unwrap_or_else(|| "unavailable".to_string()),
            );
        }
        if let Some(label) = quota.windowless_label() {
            return plain(label);
        }
        if quota.harness == HarnessKind::Antigravity {
            let pool_cell = |weekly: bool| {
                PickerCell::text(
                    self.config
                        .enabled_profile(id)
                        .map(|profile| profile.antigravity_pools())
                        .unwrap_or_default()
                        .into_iter()
                        // A pool without this allowance has nothing to show:
                        // Argon reports no five-hour limit, and only plans
                        // that keep Argon apart report its pool at all.
                        .filter_map(|pool| {
                            let report = quota.for_antigravity_pool(pool);
                            let window = if weekly {
                                report.weekly_window()
                            } else {
                                report.five_hour_window()
                            }?;
                            let value = quota_remaining_percent(window)
                                .map_or_else(|| "?".into(), |value| format!("{value}%"));
                            Some(format!("{} {value}", pool.label()))
                        })
                        .collect::<Vec<_>>()
                        .join(" / "),
                )
            };
            return (pool_cell(true), pool_cell(false));
        }
        let Some(primary) = quota.summary_window().and_then(quota_remaining_percent) else {
            return plain("unavailable");
        };
        let five_hour = if quota.weekly_window().is_none() || weekly_quota_exhausted(quota) {
            None
        } else {
            quota.five_hour_window().and_then(quota_remaining_percent)
        };
        let percent = |value: u8| {
            PickerCell::styled(
                format!("{value}%"),
                Style::default().fg(headroom_color(value)),
            )
        };
        (
            percent(primary),
            five_hour.map_or_else(PickerCell::blank, percent),
        )
    }

    /// The selected session, if its target template creates a container.
    pub(crate) fn selected_container_session(&self) -> Option<&SessionRecord> {
        self.command_session()
            .filter(|session| self.verdict(&session.id).container_settings.offered())
    }

    pub(crate) fn config_is_empty(&self) -> bool {
        self.config.enabled_profiles().next().is_none() || self.config.targets.is_empty()
    }

    /// Identity for supervised launch checks; cancellation invalidates late replies.
    pub fn session_preflight_generation(&self) -> u64 {
        self.session_preflight_generation
    }

    /// Invalidates an in-flight session preflight while keeping its modal open.
    /// Selection changes use this so a late result cannot describe a different
    /// target or repository bundle.
    pub(crate) fn invalidate_session_preflight(&mut self) {
        self.session_preflight_generation = self.session_preflight_generation.wrapping_add(1);
    }

    pub fn apply_suspend_preflight(
        &mut self,
        request_id: u64,
        preflight: mj_core::suspend_consent::SuspendPreflight,
    ) -> DashboardAction {
        let Mode::Confirm(dialog) = &mut self.mode else {
            return DashboardAction::None;
        };
        let Confirmation::SuspendSession {
            session_id,
            request_id: current_request_id,
            child_warning_titles,
            preflight: slot @ None,
            resolving_blockers,
            ..
        } = &mut dialog.confirmation
        else {
            return DashboardAction::None;
        };
        if *session_id != preflight.session_id || *current_request_id != request_id {
            return DashboardAction::None;
        }
        if !*resolving_blockers && !preflight.requires_confirmation() {
            self.cancel_modal();
            return DashboardAction::Suspend {
                session_id: preflight.session_id,
                consent: mj_core::suspend_consent::SuspendConsent::default(),
            };
        }

        *child_warning_titles = preflight
            .children_not_handed_back
            .iter()
            .map(|id| {
                self.state
                    .sessions
                    .get(id)
                    .map(|session| session.listed_title())
                    .or_else(|| {
                        self.native_agents
                            .get(id)
                            .map(|pane| pane.agent.name.as_str())
                            .filter(|name| !name.is_empty())
                    })
                    .unwrap_or(id.as_str())
                    .to_owned()
            })
            .collect();
        *resolving_blockers = false;
        *slot = Some(preflight);
        dialog.refresh_form();
        DashboardAction::None
    }

    /// Closes the suspend confirmation dialog if it is still waiting on this request.
    pub fn dismiss_suspend_preflight(&mut self, session_id: &str, request_id: u64) -> bool {
        let matches = matches!(
            &self.mode,
            Mode::Confirm(dialog)
                if matches!(
                    &dialog.confirmation,
                    Confirmation::SuspendSession {
                        session_id: current_session_id,
                        request_id: current_request_id,
                        preflight: None,
                        ..
                    } if current_session_id == session_id && *current_request_id == request_id
                )
        );
        if matches {
            self.cancel_modal();
        }
        matches
    }

    pub fn cancel_modal(&mut self) {
        self.session_preflight_generation = self.session_preflight_generation.wrapping_add(1);
        if matches!(self.mode, Mode::WorkspaceManager(_)) {
            self.workspace_management_generation =
                self.workspace_management_generation.wrapping_add(1);
        }
        self.mode = Mode::Dashboard;
        self.rebuild_resume_rows();
    }

    pub(crate) fn quota_pools(&self) -> Vec<crate::render::quota_pools::ProviderQuota> {
        crate::render::quota_pools::provider_pools(
            &self.config,
            &self.quotas,
            &self.quota_providers,
            crate::render_changes::epoch_seconds(),
        )
    }

    pub(crate) fn quota_rows(&self) -> Vec<crate::render::quota_pools::QuotaRow> {
        crate::render::quota_pools::selectable_rows(&self.quota_pools(), &self.quota_expanded)
    }

    pub(crate) fn selected_quota_row(&self) -> Option<crate::render::quota_pools::QuotaRow> {
        use crate::render::quota_pools::QuotaRow;
        let providers = self.quota_pools();
        let rows = crate::render::quota_pools::selectable_rows(&providers, &self.quota_expanded);
        let Some(selected) = &self.quota_selection else {
            return rows.first().cloned();
        };
        if rows.contains(selected) {
            return Some(selected.clone());
        }
        let provider = match selected {
            QuotaRow::Profile(id) | QuotaRow::Lane(_, id) => {
                if let Some(row) = rows.iter().find(|row| {
                    matches!(row, QuotaRow::Profile(other) | QuotaRow::Lane(_, other) if other == id)
                }) {
                    return Some(row.clone());
                }
                if let Some(pool) = providers
                    .iter()
                    .flat_map(|provider| &provider.pools)
                    .find(|pool| pool.members.iter().any(|member| member.id == *id))
                {
                    return Some(QuotaRow::Pool(pool.key.clone()));
                }
                if let Some(key) = selected.pool() {
                    let row = QuotaRow::Pool(key.clone());
                    if rows.contains(&row) {
                        return Some(row);
                    }
                }
                providers.iter().find(|provider| provider.has_profile(id))
            }
            QuotaRow::Pool(key) => providers
                .iter()
                .find(|provider| provider.provider == key.provider),
            QuotaRow::ProviderText(kind) => {
                providers.iter().find(|provider| provider.provider == *kind)
            }
        };
        provider
            .and_then(|provider| provider.first_row())
            .or_else(|| rows.first().cloned())
    }

    pub(crate) fn toggle_quota_pool(&mut self) {
        use crate::render::quota_pools::{QuotaGroup, QuotaRow};
        let Some(row) = self.selected_quota_row() else {
            return;
        };
        let toggle = |expanded: &mut std::collections::BTreeSet<_>, group| {
            if !expanded.remove(&group) {
                expanded.insert(group);
            }
        };
        self.quota_selection = match row {
            QuotaRow::Pool(key) => {
                toggle(&mut self.quota_expanded, QuotaGroup::Pool(key.clone()));
                Some(QuotaRow::Pool(key))
            }
            QuotaRow::Lane(key, _) => {
                self.quota_expanded.remove(&QuotaGroup::Pool(key.clone()));
                Some(QuotaRow::Pool(key))
            }
            QuotaRow::ProviderText(provider) => {
                toggle(
                    &mut self.quota_expanded,
                    QuotaGroup::Provider(provider.clone()),
                );
                Some(QuotaRow::ProviderText(provider))
            }
            QuotaRow::Profile(id) => {
                let Some(provider) = self
                    .quota_pools()
                    .into_iter()
                    .find(|provider| provider.has_profile(&id))
                else {
                    return;
                };
                if provider.pools.is_empty() {
                    self.quota_expanded
                        .remove(&QuotaGroup::Provider(provider.provider.clone()));
                } else {
                    for pool in &provider.pools {
                        self.quota_expanded
                            .remove(&QuotaGroup::Pool(pool.key.clone()));
                    }
                }
                provider.first_row()
            }
        };
        self.recenter_on_selection.set(Some(Focus::Quota));
    }

    pub(crate) fn focus_len_for(&self, focus: Focus) -> usize {
        match focus {
            Focus::Sessions => self.visible_session_indices().len(),
            Focus::Targets => self.capacity_details.len(),
            Focus::Quota => self.quota_rows().len(),
            Focus::Notifications | Focus::Workspaces | Focus::Transcript | Focus::Prompt => 0,
        }
    }

    /// Moves the focused list's selection to `index`, counted among the rows
    /// currently on screen.
    pub(crate) fn set_selection_for(&mut self, focus: Focus, index: usize) -> bool {
        self.recenter_on_selection.set(None);
        if focus == Focus::Sessions {
            self.set_session_action_focus(None);
            // Choosing a row, even the current one, shows it again.
            self.sessions_wheel_scrolled_from.take();
        }
        match focus {
            Focus::Sessions => {
                let sessions = self.ordered_sessions();
                let next = self
                    .visible_session_indices()
                    .get(index)
                    .and_then(|session| sessions.get(*session))
                    .map(|session| session.id.clone());
                if let Some(next) = next
                    && self.selected_session_id() != Some(next.as_str())
                {
                    self.select_active_session(&next);
                    true
                } else {
                    false
                }
            }
            Focus::Targets => {
                if self.capacity_index != index {
                    self.capacity_index = index;
                    true
                } else {
                    false
                }
            }
            Focus::Quota => {
                let next = self.quota_rows().get(index).cloned();
                let changed = self.quota_selection != next;
                self.quota_selection = next;
                self.recenter_on_selection.set(Some(Focus::Quota));
                changed
            }
            Focus::Notifications | Focus::Workspaces | Focus::Transcript | Focus::Prompt => false,
        }
    }

    pub(crate) fn selection_for(&self, focus: Focus) -> usize {
        match focus {
            Focus::Sessions => self.selected_visible_index().unwrap_or(0),
            Focus::Targets => self.capacity_index,
            Focus::Quota => {
                let selected = self.selected_quota_row();
                self.quota_rows()
                    .iter()
                    .position(|row| Some(row) == selected.as_ref())
                    .unwrap_or(0)
            }
            Focus::Notifications | Focus::Workspaces | Focus::Transcript | Focus::Prompt => 0,
        }
    }

    pub(crate) fn move_selection(&mut self, delta: isize) {
        if self.focus == Focus::Quota && self.scroll_tall_quota_row(delta) {
            return;
        }
        self.scroll_selection_for(self.focus, delta);
    }

    /// A selected quota row taller than the viewport (a wrapped note) shows
    /// its remaining lines before a single-step move leaves it.
    fn scroll_tall_quota_row(&mut self, delta: isize) -> bool {
        let viewport = self.quota_viewport.get();
        let Some((_, first, last)) = self.quota_rendered_selection.borrow().clone() else {
            return false;
        };
        let offset = self.quota_scroll.get();
        let next = if delta > 0 && last + 1 > offset + viewport && last + 1 - first > viewport {
            offset + 1
        } else if delta < 0 && offset > first && last + 1 - first > viewport {
            offset - 1
        } else {
            return false;
        };
        self.quota_scroll.set(next);
        if self.recenter_on_selection.get() == Some(Focus::Quota) {
            self.recenter_on_selection.set(None);
        }
        true
    }

    /// Scrolls the Sessions list by `delta` rows without moving the selection.
    /// The renderer clamps the offset to the list and leaves it alone until
    /// the selection changes.
    pub(crate) fn scroll_sessions_view(&mut self, delta: isize) {
        self.recenter_on_selection.set(None);
        *self.sessions_wheel_scrolled_from.borrow_mut() =
            self.selected_session_id().map(str::to_owned);
        self.sessions_scroll
            .set(self.sessions_scroll.get().saturating_add_signed(delta));
    }

    pub(crate) fn scroll_selection_for(&mut self, focus: Focus, delta: isize) {
        let len = self.focus_len_for(focus);
        if len == 0 {
            self.set_selection_for(focus, 0);
            return;
        }
        if focus == Focus::Sessions && self.selected_visible_index().is_none() {
            self.set_selection_for(focus, if delta < 0 { len - 1 } else { 0 });
            return;
        }
        let mut index = self.selection_for(focus).min(len.saturating_sub(1));
        let previous = index;
        move_index(&mut index, len, delta);
        self.set_selection_for(focus, index);
        if index != previous {
            self.recenter_on_selection.set(Some(focus));
        }
    }

    /// Clamp auxiliary list positions. Session selection belongs to navigation
    /// and is never reassigned by row filtering or refresh.
    pub(crate) fn clamp_selections(&mut self) {
        let project_keys = self.project_keys();
        self.collapsed_project_keys
            .retain(|key| project_keys.contains(key));
        let quota_selection = self.selected_quota_row();
        if self.quota_selection != quota_selection && self.focus == Focus::Quota {
            self.recenter_on_selection.set(Some(Focus::Quota));
        }
        self.quota_selection = quota_selection;
        self.capacity_index = self
            .capacity_index
            .min(self.capacity_details.len().saturating_sub(1));
    }
}

#[cfg(test)]
mod verdict_tests {
    use super::*;

    // Hard-won: e569a20c5: unread output hid working sessions.
    #[test]
    fn unread_never_masks_served_person_facing_attention() {
        use mj_core::attention::SessionAttention;
        let mut dashboard = DashboardState::new(
            Config::default(),
            State {
                version: mj_core::state::STATE_VERSION,
                ..Default::default()
            },
            BTreeMap::new(),
        );
        dashboard.session_details.insert(
            "session".to_owned(),
            SessionDetail {
                unread_agent_messages: 1,
                ..Default::default()
            },
        );
        for (served, expected) in [
            (SessionAttention::NeedsInput, AttentionLevel::Waiting),
            (SessionAttention::Important, AttentionLevel::Important),
            (SessionAttention::Working, AttentionLevel::Working),
            (SessionAttention::Inactive, AttentionLevel::Inactive),
            (SessionAttention::Unread, AttentionLevel::Unread),
            (SessionAttention::Idle, AttentionLevel::Idle),
        ] {
            dashboard.set_session_attention(mj_core::snapshot_map::SnapshotMap::from([(
                "session".to_owned(),
                served,
            )]));
            assert_eq!(presentation_attention(&dashboard, "session"), expected);
        }
    }

    #[test]
    fn dashboard_prediction_ranks_usage_priced_ahead_of_reserve_floor_subscription() {
        use mj_client::quota::{API_LABEL, ProfileQuota, QuotaWindow};
        use mj_core::config::HarnessKind;
        let mut dashboard = DashboardState::new(
            Config::default(),
            State {
                version: mj_core::state::STATE_VERSION,
                ..Default::default()
            },
            BTreeMap::new(),
        );
        let sub_report = |profile_id: &str, remaining: u8| ProfileQuota {
            account_identity_hash: None,

            monthly_price_usd: None,
            paid_credits: None,
            banked_resets: None,
            profile_id: profile_id.to_owned(),
            harness: HarnessKind::Codex,
            windows: vec![QuotaWindow {
                label: "Week".into(),
                remaining_percent: Some(remaining),
                used: None,
                limit: None,
                resets: None,
                resets_at_epoch_seconds: None,
                duration_seconds: Some(7 * 86_400),
                model_scope: None,
            }],
            extra: None,
            error: None,
            refreshed_at_epoch_seconds: 100,
            rate_limited_until_epoch_seconds: None,
            next_check_at_epoch_seconds: None,
        };
        dashboard
            .quotas
            .insert("sub-floor".to_owned(), sub_report("sub-floor", 1));
        dashboard.quotas.insert(
            "dsf".to_owned(),
            ProfileQuota {
                account_identity_hash: None,

                monthly_price_usd: None,
                paid_credits: None,
                banked_resets: None,
                profile_id: "dsf".to_owned(),
                harness: HarnessKind::Dsh,
                windows: Vec::new(),
                extra: Some(API_LABEL.to_owned()),
                error: None,
                refreshed_at_epoch_seconds: 100,
                rate_limited_until_epoch_seconds: None,
                next_check_at_epoch_seconds: None,
            },
        );
        assert_eq!(
            dashboard.predicted_profile_for_candidates(&["sub-floor", "dsf"]),
            Some("dsf".to_owned())
        );
        dashboard
            .quotas
            .insert("sub-safe".to_owned(), sub_report("sub-safe", 50));
        assert_eq!(
            dashboard.predicted_profile_for_candidates(&["sub-floor", "dsf", "sub-safe"]),
            Some("sub-safe".to_owned())
        );
        dashboard
            .quotas
            .insert("sub-more".to_owned(), sub_report("sub-more", 90));
        let candidates = ["sub-safe", "sub-more"];
        assert_eq!(
            dashboard.predicted_profile_for_candidates(&candidates),
            Some("sub-more".into())
        );
        dashboard.quota_preferred.insert("sub-safe".into());
        assert_eq!(
            dashboard.predicted_profile_for_candidates(&candidates),
            Some("sub-safe".into())
        );
        // A preference never promotes an exhausted tier over usable headroom.
        dashboard.quota_preferred = ["sub-floor".into()].into();
        assert_eq!(
            dashboard.predicted_profile_for_candidates(&["sub-floor", "sub-more"]),
            Some("sub-more".into())
        );
    }
}
