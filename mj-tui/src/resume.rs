//! The resume dialog: the one surface that lists sessions which are not live.
//!
//! Its Hel tab lists Hel's own stopped, lost, and destroyed records. Its Import
//! tab lists native sessions scanned out of each harness home. A Hel record and
//! the native session it was imported from are the same conversation, so the
//! native copy is omitted: the Hel record carries the checkpoint and durable
//! queue.
//!
//! Nothing here reads the filesystem. Native scans arrive from background tasks
//! as [`ImportProfileOption`] updates, and the merge below is a pure function
//! over what has already been received.

use std::cell::RefCell;
use std::collections::{BTreeMap, BTreeSet, HashMap};
use std::sync::Arc;
use std::time::Instant;

use crossterm::event::{
    Event, KeyCode, KeyEventKind, KeyModifiers, MouseButton, MouseEvent, MouseEventKind,
};
use mj_chat::components::{ChoiceList, ControlKind, Dialog, Interaction, TabStrip, TextField};
use mj_chat::components::{DialogShell, wrap_lines};
use mj_chat::theme;
use ratatui::Frame;
use ratatui::layout::{Alignment, Constraint, Direction, Layout, Position, Rect};
use ratatui::style::{Color, Modifier, Style};
use ratatui::text::{Line, Span};
use ratatui::widgets::Paragraph;

use mj_client::daemon::ResumeCandidate;
use mj_client::daemon::{
    SessionTextMatch, WikiHitBlock, WikiHitTranscript, WikiIndexState, WikiRow, WikiSearchPage,
    WikiStatus,
};
use mj_core::config::{Config, HarnessKind};
use mj_core::snapshot_map::SnapshotMap;
use mj_core::state::{MoveOperation, PublicationState, SessionRecord, SessionState, State};

use mj_chat::selection::{FrameSurfaces, SurfaceFrame, SurfaceId};
use mj_chat::text_input::TextInput;

use crate::dialogs::{ConfirmDialog, Confirmation, ImportProfileOption, ImportScan};
use crate::render::render_session_scrollbar;
use crate::render::sessions::session_scrollbar_geometry;
use crate::widgets::{
    Truncate, centered_modal, centered_rect, dismissible_modal_title, format_resource_bytes,
    truncate_to_cells,
};
use crate::{DashboardAction, DashboardState, Mode, SessionStateFilter};
use mj_chat::components::{ScrollbarDrag, ScrollbarPointer};

/// Origin shown for a native session that has never run under Hel.
pub(crate) const LOCAL_ORIGIN: &str = "local";

/// How many rows one wheel notch moves the preview pane, matching the chat
/// transcript's step.
const PREVIEW_SCROLL_ROWS: usize = 3;

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub(crate) enum ResumeFocus {
    Tabs,
    Search,
    Sessions,
    PreviousHit,
    NextHit,
    Cancel,
    Destroy,
    CopyId,
    Open,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub(crate) enum ResumeTab {
    /// Sessions running right now, in every workspace. Enter goes to one
    /// instead of recovering it, so this is the only tab listing sessions the
    /// dashboard already holds.
    Live,
    Hel,
    Import,
    /// Sessions the history index kept after the tool that ran them deleted its own
    /// copy. They have no checkpoint; Enter restores one into a new session.
    Archive,
}

impl ResumeTab {
    /// How many tabs the strip has: the arrow keys wrap around it and the
    /// per-tab hit counts are one entry each, so both follow the tab list.
    pub(crate) const COUNT: usize = 4;

    fn index(self) -> usize {
        match self {
            Self::Live => 0,
            Self::Hel => 1,
            Self::Import => 2,
            Self::Archive => 3,
        }
    }

    fn from_index(index: usize) -> Self {
        match index {
            0 => Self::Live,
            1 => Self::Hel,
            2 => Self::Import,
            _ => Self::Archive,
        }
    }

    fn includes(self, row: &ResumeRow) -> bool {
        matches!(
            (self, &row.key),
            (Self::Live, ResumeRowKey::Live(_))
                | (Self::Hel, ResumeRowKey::Hel(_))
                | (Self::Import, ResumeRowKey::Native(..))
                | (Self::Archive, ResumeRowKey::Archive(_))
        )
    }
}

/// Identity of one row, stable across rescans so the selection survives an
/// incremental scan update.
#[derive(Debug, Clone, PartialEq, Eq, PartialOrd, Ord)]
pub(crate) enum ResumeRowKey {
    /// A session running right now, keyed by its Hel session id.
    Live(String),
    /// A Hel session record, keyed by its Hel session id.
    Hel(String),
    /// A native session with no Hel record, keyed by harness and native id.
    Native(HarnessKind, String),
    /// An archived session that lives only in the history index, keyed by
    /// its history index id.
    Archive(String),
}

/// What selecting the row does, and whether it may be selected at all.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub(crate) enum ResumeRowStatus {
    /// A session the dashboard is already running: Enter goes to it.
    Running,
    /// A checkpointed Hel record: Enter opens the resume wizard.
    Resumable,
    /// A native session Hel has never adopted: Enter imports it.
    Importable,
    /// Only the history index's copy is left: Enter restores it into a new session
    /// carrying a summary of the old transcript.
    Restorable,
    /// The target vanished without a verified checkpoint. The controller
    /// discards such a record as soon as it writes it, so this row is seen
    /// only when that automatic discard failed and left the record behind.
    Lost,
    /// Force-destroyed by an older build. There is nothing left to restore,
    /// and, as with [`Self::Lost`], the row is seen only when the automatic
    /// discard of the leftover record failed.
    DataLoss,
}

impl ResumeRowStatus {
    pub(crate) fn is_recoverable(self) -> bool {
        matches!(
            self,
            Self::Running | Self::Resumable | Self::Importable | Self::Restorable
        )
    }

    /// Short marker shown in the origin column, sized to fit beside it.
    pub(crate) fn warning(self) -> Option<String> {
        let what = match self {
            Self::Lost => "lost",
            Self::DataLoss => "data lost",
            Self::Running | Self::Resumable | Self::Importable | Self::Restorable => return None,
        };
        Some(format!("{} {what}", theme::glyphs().warning))
    }

    /// Why the row cannot be resumed, in full, for the details line and the
    /// notice a rejected Enter leaves behind.
    pub(crate) fn explanation(self) -> Option<&'static str> {
        match self {
            Self::Lost => Some("lost without a verified checkpoint"),
            Self::DataLoss => Some("force-destroyed; nothing is left to restore"),
            Self::Running | Self::Resumable | Self::Importable | Self::Restorable => None,
        }
    }
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub(crate) struct ResumeRow {
    pub(crate) key: ResumeRowKey,
    pub(crate) profile_id: String,
    pub(crate) title: String,
    /// Where the session ran and the project it opened directly, matching the
    /// live one-line summary. Native sessions use `local/<project>` because Hel
    /// has not chosen their import destination yet. A stored target missing
    /// from config is shown verbatim because its kind is no longer known. A Live
    /// row carries its workspace's name instead: the question about a running
    /// session is where to find it.
    pub(crate) origin: String,
    pub(crate) details: String,
    pub(crate) last_activity_ms: i64,
    pub(crate) status: ResumeRowStatus,
    pub(crate) publication: Option<PublicationState>,
    /// Reported by the native harness. This metadata is informational only;
    /// it does not affect visibility or dispatch a provider write.
    pub(crate) natively_archived: bool,
    pub(crate) unavailable_reason: Option<String>,
    /// A retained failed/cancelled Move for this record, when recovery is
    /// possible. The dialog turns Enter into an explicit recovery choice.
    pub(crate) move_recovery: Option<MoveOperation>,
    /// The history index session a search matched to this live row, so the
    /// preview can show the same transcript the hit came from.
    pub(crate) wiki_match: Option<String>,
    /// Where the matching hit sat in the index's answer. A query lists only
    /// rows that have one, in this order, so the index's ranking is what the
    /// dialog shows.
    pub(crate) wiki_rank: Option<usize>,
    /// The harness profile the index says an archived session ran under, when
    /// it carries one. Restore opens the wizard on it.
    pub(crate) wiki_profile: Option<String>,
    /// The target template the index says an archived session ran on, when it
    /// carries one. Restore opens the wizard on it.
    pub(crate) wiki_target: Option<String>,
}

impl ResumeRow {
    pub(crate) fn session_id(&self) -> Option<&str> {
        match &self.key {
            ResumeRowKey::Live(session_id) | ResumeRowKey::Hel(session_id) => Some(session_id),
            ResumeRowKey::Native(..) | ResumeRowKey::Archive(_) => None,
        }
    }

    /// The history index session this row previews, which an archived row always
    /// has and a live row has when a search matched it.
    pub(crate) fn wiki_id(&self) -> Option<&str> {
        match &self.key {
            ResumeRowKey::Archive(wiki_id) => Some(wiki_id),
            _ => self.wiki_match.as_deref(),
        }
    }
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub(crate) struct ResumeDialog {
    pub(crate) discovery_id: u64,
    pub(crate) sync: crate::wiki_sync::SyncEpisode,
    /// Native scan results, one entry per configured profile. Entries appear
    /// immediately as placeholders and fill in as background scans report.
    ///
    /// A harness home holds thousands of sessions, and the dialog is copied
    /// whenever a confirmation interrupts it, so the scan results are shared
    /// rather than duplicated.
    pub(crate) profiles: Arc<Vec<ImportProfileOption>>,
    pub(crate) tab: ResumeTab,
    /// The state the Live tab is narrowed to, or `None` for all. Ignored on
    /// the other tabs, which list sessions that have no current state.
    pub(crate) live_state: Option<SessionStateFilter>,
    pub(crate) selected: Option<ResumeRowKey>,
    pub(crate) row_index: usize,
    pub(crate) search: TextInput,
    pub(crate) form: RefCell<Dialog<ResumeFocus>>,
    pub(crate) opened_at: Instant,
    rows_query: Option<ResumeRowsInputs>,
    focus_list_on_arrival: bool,
    /// The newest search results, or the most recent sessions before anything
    /// has been typed. Shared rather than copied: a confirmation clones the
    /// whole dialog.
    pub(crate) wiki: Arc<Vec<WikiRow>>,
    /// The search this dialog last asked for. A result that names an older
    /// request is stale and dropped.
    pub(crate) wiki_request_id: u64,
    pub(crate) wiki_search: WikiSearchState,
    /// The live conversation answer for the same query generation. It is
    /// independent of the limited history page and its failures.
    pub(crate) live_search: LiveSearchState,
    /// Briefings already fetched, by history index id, for the dialog's life.
    pub(crate) previews: Arc<BTreeMap<String, String>>,
    /// The briefing being fetched now, so one selection asks only once.
    pub(crate) preview_pending: Option<String>,
    /// Matching passages already fetched, by history index id and query. A
    /// different query over the same session is a different answer.
    pub(crate) hits: Arc<BTreeMap<PreviewKey, WikiHitTranscript>>,
    /// The passages being fetched now, so one selection asks only once.
    pub(crate) hits_pending: Option<PreviewKey>,
    /// First wrapped row the preview pane shows.
    pub(crate) preview_scroll: usize,
    /// Pointer gesture state for the preview's shared vertical scrollbar.
    pub(crate) preview_scrollbar: RefCell<ScrollbarDrag>,
    /// Which hit of the shown transcript the pane is sitting on, so `n` and
    /// `N` move from where the reader is.
    pub(crate) preview_hit: usize,
    /// The history index session and query the scroll offset belongs to. Either
    /// one changing starts the pane at the top, or at the new query's first
    /// hit.
    pub(crate) preview_key: Option<PreviewKey>,
    /// What the daemon said about stopped sessions when the dialog opened.
    /// The runtime feed carries only live sessions, so the Mjolnir tab and
    /// the import de-duplication wait for this answer.
    pub(crate) history: HistoryLoad,
    /// The Mjolnir row whose record is being fetched to open the wizard.
    pub(crate) opening: Option<String>,
}

/// The dialog's request for stopped sessions.
#[derive(Debug, Clone, PartialEq, Eq)]
pub(crate) enum HistoryLoad {
    Loading,
    Loaded(Arc<ResumeHistory>),
    Failed(String),
}

/// The daemon's answer about stopped sessions, as the dialog keeps it.
#[derive(Debug, Clone, Default, PartialEq, Eq)]
pub(crate) struct ResumeHistory {
    /// One row for each inactive top-level session, by id.
    candidates: BTreeMap<String, ResumeCandidate>,
    /// Native sessions that a record held when the dialog opened, live or not.
    adopted: BTreeSet<(HarnessKind, String)>,
    /// Local checkouts Mjolnir created for its sessions.
    local_checkout_roots: Vec<std::path::PathBuf>,
    /// Durable moves of the listed sessions, for "move needs recovery" marks.
    moves: BTreeMap<String, MoveOperation>,
}

impl From<mj_client::daemon::ResumeCandidates> for ResumeHistory {
    fn from(answer: mj_client::daemon::ResumeCandidates) -> Self {
        Self {
            candidates: answer
                .candidates
                .into_iter()
                .map(|candidate| (candidate.session_id.clone(), candidate))
                .collect(),
            adopted: answer.adopted_native_sessions.into_iter().collect(),
            local_checkout_roots: answer.local_checkout_roots,
            moves: answer
                .moves
                .into_iter()
                .map(|operation| (operation.selection.session_id.clone(), operation))
                .collect(),
        }
    }
}

/// Keep prior rows while visibly refreshing the same query after a sync.
#[derive(Debug, Clone, PartialEq, Eq)]
pub(crate) enum WikiSearchState {
    Pending,
    Answered(WikiStatus),
    Refreshing(WikiStatus),
    Failed(String),
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub(crate) enum LiveSearchState {
    Pending,
    Answered(Arc<BTreeSet<String>>),
    Refreshing(Arc<BTreeSet<String>>),
    Failed(String),
}

impl LiveSearchState {
    fn matches(&self, session_id: &str) -> bool {
        matches!(self, Self::Answered(matches) | Self::Refreshing(matches) if matches.contains(session_id))
    }
}

impl WikiSearchState {
    fn status(&self) -> Option<WikiStatus> {
        match self {
            Self::Answered(status) | Self::Refreshing(status) => Some(*status),
            Self::Pending | Self::Failed(_) => None,
        }
    }
}

pub(crate) fn resume_dialog(mode: &Mode) -> Option<&ResumeDialog> {
    match mode {
        Mode::ResumeDialog(dialog) => Some(dialog),
        Mode::Confirm(ConfirmDialog {
            confirmation: Confirmation::DestroyStopped { reopen, .. },
            ..
        }) => reopen.as_deref(),
        _ => None,
    }
}

pub(crate) fn resume_dialog_mut(mode: &mut Mode) -> Option<&mut ResumeDialog> {
    match mode {
        Mode::ResumeDialog(dialog) => Some(dialog),
        Mode::Confirm(ConfirmDialog {
            confirmation: Confirmation::DestroyStopped { reopen, .. },
            ..
        }) => reopen.as_deref_mut(),
        _ => None,
    }
}

/// What the preview pane is showing: a history index session, and the query
/// whose passages are shown in it. The query is empty when the pane is
/// showing the briefing instead.
pub(crate) type PreviewKey = (String, String);

impl ResumeDialog {
    pub(crate) fn focused(&self) -> ResumeFocus {
        self.form
            .borrow()
            .focused()
            .unwrap_or(ResumeFocus::Sessions)
    }

    fn counts_current(&self) -> bool {
        self.rows_query.as_ref().is_some_and(|query| {
            query.opened_at == self.opened_at
                && query.search == self.search.to_string()
                && query.live_state == self.live_state
        })
    }

    fn prepare(&self, rows: &[ResumeRow], identity: &Arc<str>) {
        use ResumeFocus::*;
        let mut form = self.form.borrow_mut();
        form.begin_update();
        form.declare_with_enabled(
            Tabs,
            ControlKind::Tabs {
                len: ResumeTab::COUNT,
                selected: self.tab.index(),
            },
            true,
        );
        form.declare_with_enabled(Search, ControlKind::TextField, self.search_enabled());
        form.declare_with_enabled(
            Sessions,
            ControlKind::ChoiceList {
                len: rows.len(),
                selected: self.row_index,
            },
            !rows.is_empty(),
        );
        let hit_count = self.preview_body(rows).map_or(0, |(_, hits)| hits.len());
        form.declare_with_enabled(
            PreviousHit,
            ControlKind::Button,
            self.preview_hit > 0 && hit_count > 0,
        );
        form.declare_with_enabled(
            NextHit,
            ControlKind::Button,
            self.preview_hit + 1 < hit_count,
        );
        form.declare_with_enabled(Cancel, ControlKind::Button, true);
        if self.tab == ResumeTab::Hel {
            form.declare_with_enabled(Destroy, ControlKind::Button, self.can_destroy(rows));
        }
        form.declare_with_enabled(Open, ControlKind::Button, self.can_open(rows));
        form.set_shared_list_identity(ResumeFocus::Sessions, identity.clone());
        form.end_frame(Sessions);
    }

    /// Whether an arrow key pressed in the search box has no caret movement
    /// left to make, so it belongs to the tab strip instead. An empty box sits
    /// at both ends at once.
    fn search_caret_at_edge(&self, code: KeyCode) -> bool {
        match code {
            KeyCode::Left => self.search.cursor() == 0,
            KeyCode::Right => self.search.cursor() == self.search.value().len(),
            _ => false,
        }
    }

    /// Searches can use already indexed sessions while a build is running.
    /// Only an incompatible index prevents searching the history tabs.
    pub(crate) fn search_enabled(&self) -> bool {
        self.tab == ResumeTab::Live
            || self
                .wiki_search
                .status()
                .is_none_or(|status| status.state != WikiIndexState::VersionMismatch)
    }

    /// What stands in the search box while it cannot be typed into.
    pub(crate) fn search_placeholder(&self) -> Option<&'static str> {
        if self.tab == ResumeTab::Live {
            return None;
        }
        self.wiki_search.status().and_then(|status| {
            (status.state == WikiIndexState::VersionMismatch)
                .then_some("History index is from a newer version")
        })
    }

    fn can_open(&self, rows: &[ResumeRow]) -> bool {
        rows.get(self.row_index).is_some_and(|row| {
            self.tab.includes(row)
                && row.status.explanation().is_none()
                && row.unavailable_reason.is_none()
        })
    }

    /// Only rows with a Mjolnir session record can be destroyed.
    fn can_destroy(&self, rows: &[ResumeRow]) -> bool {
        self.tab == ResumeTab::Hel
            && rows
                .get(self.row_index)
                .is_some_and(|row| self.tab.includes(row) && row.session_id().is_some())
    }

    pub(crate) fn is_scanning(&self) -> bool {
        self.profiles.iter().any(|profile| {
            matches!(
                profile.scan,
                ImportScan::Pending | ImportScan::Running { .. }
            )
        })
    }

    /// Scanned and total counts across running and completed profiles.
    pub(crate) fn scan_progress(&self) -> (usize, usize) {
        self.profiles
            .iter()
            .filter_map(|profile| match profile.scan {
                ImportScan::Running { scanned, total } => Some((scanned, total)),
                ImportScan::Done { total } => Some((total, total)),
                ImportScan::Pending | ImportScan::Failed(_) => None,
            })
            .fold(
                (0, 0),
                |(scanned, total), (profile_scanned, profile_total)| {
                    (scanned + profile_scanned, total + profile_total)
                },
            )
    }

    /// The history index session the preview pane is showing, which is the one
    /// behind the selected row. `None` when the row has none, and the pane is
    /// then not drawn at all.
    pub(crate) fn preview_wiki_id<'rows>(&self, rows: &'rows [ResumeRow]) -> Option<&'rows str> {
        let index = selected_index(self, rows.len())?;
        rows.get(index)?.wiki_id()
    }

    /// Whether the dialog has a preview pane this frame.
    pub(crate) fn has_preview(&self, rows: &[ResumeRow]) -> bool {
        self.preview_wiki_id(rows).is_some()
    }

    /// The query the pane is previewing passages for, or `None` when there is
    /// nothing typed and the pane shows the briefing instead.
    pub(crate) fn active_query(&self) -> Option<String> {
        let query = self.search.to_string();
        (!query.trim().is_empty()).then_some(query)
    }

    /// The preview body as logical lines of spans, before wrapping, together
    /// with the logical line each hit starts on so the pane can be opened on a
    /// hit before the lines are wrapped.
    ///
    /// The body is the query's matching passages while a query is active, and
    /// the cached briefing otherwise, or one line saying it is on its way.
    /// Spans rather than a string because a hit preview highlights the matched
    /// words inside a line.
    pub(crate) fn preview_body(
        &self,
        rows: &[ResumeRow],
    ) -> Option<(Vec<Line<'static>>, Vec<usize>)> {
        let wiki_id = self.preview_wiki_id(rows)?;
        let muted = Style::default().fg(theme::palette().muted);
        let Some(query) = self.active_query() else {
            let Some(brief) = self.previews.get(wiki_id) else {
                return Some((
                    vec![Line::styled("Loading the archived transcript…", muted)],
                    Vec::new(),
                ));
            };
            // The briefing's first line is the SessionWiki crate's own
            // `# Previous session: <title>` heading, which repeats the title
            // of the row the pane sits under.
            return Some((
                brief
                    .lines()
                    .skip(1)
                    .map(|line| Line::raw(localize_brief_date(line, &display_now().timezone())))
                    .collect(),
                Vec::new(),
            ));
        };
        let Some(transcript) = self.hits.get(&(wiki_id.to_owned(), query)) else {
            return Some((
                vec![Line::styled("Loading the matching passages…", muted)],
                Vec::new(),
            ));
        };
        Some(hit_transcript_lines(transcript))
    }

    pub(crate) fn errors(&self) -> Vec<String> {
        self.profiles
            .iter()
            .filter_map(|profile| match &profile.scan {
                ImportScan::Failed(error) => Some(format!("{}: {error}", profile.profile_id)),
                _ => None,
            })
            .collect()
    }
}

/// The briefing's metadata line with its date moved to `zone`. The history index
/// writes `- Tool: … | Date: YYYY-MM-DD HH:MM` in UTC, while every other time
/// on screen is local. Any other line comes back unchanged.
fn localize_brief_date<Tz: chrono::TimeZone>(line: &str, zone: &Tz) -> String
where
    Tz::Offset: std::fmt::Display,
{
    const MARKER: &str = " | Date: ";
    const FORMAT: &str = "%Y-%m-%d %H:%M";
    if !line.starts_with("- Tool: ") {
        return line.to_owned();
    }
    let Some(start) = line.rfind(MARKER).map(|at| at + MARKER.len()) else {
        return line.to_owned();
    };
    let Some(stamp) = line.get(start..start + 16) else {
        return line.to_owned();
    };
    let Ok(utc) = chrono::NaiveDateTime::parse_from_str(stamp, FORMAT) else {
        return line.to_owned();
    };
    let local = utc.and_utc().with_timezone(zone).format(FORMAT);
    format!("{}{local}{}", &line[..start], &line[start + 16..])
}

/// The row the dialog points at, clamped to the list it actually has. A state
/// reload can shrink the list under a selection that was valid a moment ago.
fn selected_index(dialog: &ResumeDialog, len: usize) -> Option<usize> {
    (len > 0).then(|| dialog.row_index.min(len - 1))
}

/// How far along the tab strip one arrow key moves, counted forward so the
/// caller's `%` wraps `Left` around the left end of the strip.
fn tab_step(code: KeyCode) -> Option<usize> {
    match code {
        KeyCode::Left => Some(ResumeTab::COUNT - 1),
        KeyCode::Right => Some(1),
        _ => None,
    }
}

/// Epoch milliseconds for an RFC 3339 timestamp, or `None` when it cannot be
/// parsed. An unparseable timestamp must not silently sort as "now".
fn timestamp_ms(timestamp: &str) -> Option<i64> {
    chrono::DateTime::parse_from_rfc3339(timestamp)
        .ok()
        .map(|parsed| parsed.timestamp_millis())
}

/// The Mjolnir tab's row for one session.
fn hel_row(candidate: ResumeCandidate) -> ResumeRow {
    let status = hel_row_status(candidate.state);
    let mut details = match (candidate.has_checkpoint, status.explanation()) {
        (_, Some(reason)) => format!("{reason} · {}", candidate.project),
        (false, None) => format!("no checkpoint · {}", candidate.project),
        (true, None) => candidate.project,
    };
    match candidate.publication {
        Some(PublicationState::Unpublished) => {
            details.push_str(" · Unpublished work in recovery copy")
        }
        Some(PublicationState::Unknown) => details.push_str(" · Publication status unknown"),
        _ => {}
    }
    ResumeRow {
        key: ResumeRowKey::Hel(candidate.session_id),
        profile_id: candidate.last_profile,
        title: candidate.title,
        origin: candidate.origin,
        details,
        last_activity_ms: candidate.last_activity_ms.unwrap_or(0),
        status,
        publication: candidate.publication,
        natively_archived: false,
        unavailable_reason: None,
        move_recovery: None,
        wiki_match: None,
        wiki_rank: None,
        wiki_profile: None,
        wiki_target: None,
    }
}

fn hel_row_status(state: SessionState) -> ResumeRowStatus {
    match state {
        SessionState::Lost => ResumeRowStatus::Lost,
        SessionState::DestroyedWithDataLoss => ResumeRowStatus::DataLoss,
        _ => ResumeRowStatus::Resumable,
    }
}

/// Why a stopped record cannot be resumed at all, for the Sessions row that
/// lists a stopped failure as well as for the dialog.
pub(crate) fn unresumable_reason(state: SessionState) -> Option<&'static str> {
    hel_row_status(state).explanation()
}

pub(crate) fn unresumable_notice(reason: &str) -> String {
    format!("This session was {reason}. Use Destroy to remove its record.")
}

/// The zone resume times display in: local time, except UTC under test so
/// goldens do not follow the machine's time zone.
#[cfg(not(test))]
pub(crate) type DisplayZone = chrono::Local;
#[cfg(test)]
pub(crate) type DisplayZone = chrono::Utc;

pub(crate) fn display_now() -> chrono::DateTime<DisplayZone> {
    DisplayZone::now()
}

const SEVEN_DAYS_MS: i64 = 7 * 24 * 60 * 60 * 1_000;

pub(crate) fn format_last_active<Tz>(now: &chrono::DateTime<Tz>, then_ms: i64) -> String
where
    Tz: chrono::TimeZone,
    Tz::Offset: std::fmt::Display,
{
    if then_ms <= 0 {
        return "unknown".to_owned();
    }
    let Some(then) = chrono::DateTime::<chrono::Utc>::from_timestamp_millis(then_ms) else {
        return "unknown".to_owned();
    };
    let elapsed_ms = now.timestamp_millis().saturating_sub(then_ms).max(0);
    if elapsed_ms > SEVEN_DAYS_MS {
        return then
            .with_timezone(&now.timezone())
            .format("%b %-d, %Y")
            .to_string();
    }

    let seconds = elapsed_ms / 1_000;
    if seconds < 60 {
        "just now".to_owned()
    } else if seconds < 3_600 {
        relative_time(seconds / 60, "minute")
    } else if seconds < 86_400 {
        relative_time(seconds / 3_600, "hour")
    } else {
        relative_time(seconds / 86_400, "day")
    }
}

fn relative_time(value: i64, unit: &str) -> String {
    format!(
        "{} ago",
        crate::widgets::counted(value, unit, &format!("{unit}s"))
    )
}

/// Merge Hel's non-live records with the scanned native sessions into one list,
/// newest first. Rows are returned unfiltered; the dialog applies the tab and
/// search on top.
///
/// Dedupe rule: a Hel record whose `native_session_id` matches a scanned native
/// session of the same harness replaces that native row entirely.
/// The harness an indexed row ran, from the SessionWiki tool name or, for a
/// Mjolnir row, from the harness kind the index carries.
///
/// A Mjolnir row's tool name is `mjolnir`, which names no harness of its own;
/// the kind comes from the `mj-harness:` tag the sync writes instead.
fn harness_of_hit(hit: &WikiRow) -> Option<HarnessKind> {
    harness_of_tool(&hit.tool).or_else(|| hit.harness.as_deref()?.parse().ok())
}

/// The Mjolnir harness a SessionWiki tool name stands for, when one does.
/// Tools Mjolnir cannot run have no harness and are never deduplicated against
/// an import row.
fn harness_of_tool(tool: &str) -> Option<HarnessKind> {
    match tool {
        "claude-code" => Some(HarnessKind::Claude),
        "codex" => Some(HarnessKind::Codex),
        _ => None,
    }
}

pub(crate) fn merged_resume_rows(
    config: &Config,
    state: &State,
    history: &HistoryLoad,
    profiles: &[ImportProfileOption],
    wiki: &[WikiRow],
    live_native_ids: &BTreeMap<String, String>,
) -> Vec<ResumeRow> {
    // Until the daemon answers, nothing says which stopped sessions exist or
    // which native sessions Mjolnir already holds, so the Mjolnir and Import
    // rows wait for it. Archived search hits do not.
    let history = match history {
        HistoryLoad::Loaded(history) => Some(history.as_ref()),
        HistoryLoad::Loading | HistoryLoad::Failed(_) => None,
    };
    let mut adopted = history
        .map(|history| history.adopted.clone())
        .unwrap_or_default();
    let mut own_checkouts = history
        .iter()
        .flat_map(|history| history.local_checkout_roots.iter())
        .map(std::path::PathBuf::as_path)
        .collect::<Vec<_>>();
    // Live records joined after the dialog opened can adopt more.
    for session in state.sessions.values() {
        // Every record adopts its native session, live ones included: the
        // native file of a session Hel is running now must not be offered as
        // a second import.
        if let Some(native_session_id) = &session.native_session_id {
            adopted.insert((session.harness_kind, native_session_id.clone()));
        }
        // The record names the conversation as of the last lifecycle handoff.
        // While its worker runs, the journal owns the current one, which a
        // `/clear` started without the daemon; that conversation is the
        // session's too, so it is not offered as a second import.
        if let Some(native_session_id) = live_native_ids.get(&session.id) {
            adopted.insert((session.harness_kind, native_session_id.clone()));
        }
        // The record names one native thread, but a `/clear` starts another
        // and the store records it only at the next checkpoint. Every thread
        // that ran in the session's own checkout is the session's (R10-3).
        if let Ok(mj_core::state::Checkout::ManagedWorktree { worktree, .. }) =
            state.checkout(&session.id)
            && worktree.target == mj_core::state::ManagedWorktreeTarget::Local
        {
            own_checkouts.push(worktree.worktree_root.as_path());
        }
    }
    let mut rows = Vec::new();
    let profiles = if history.is_some() { profiles } else { &[] };
    // The daemon's rows, plus inactive records the feed itself carries (a
    // session that failed after the dialog opened). The feed's record is
    // newer when there is one: a session resumed since the dialog opened is
    // active now, and the Live tab lists it. A sub-agent is resumed through
    // its parent.
    let from_feed = {
        state
            .sessions
            .values()
            .filter(|session| !session.state.is_active() && !state.is_subagent_session(&session.id))
            .map(|session| ResumeCandidate::of(session, config))
    };
    let listed = history
        .into_iter()
        .flat_map(|history| history.candidates.values())
        .filter(|candidate| !state.sessions.contains_key(&candidate.session_id))
        .cloned()
        .chain(from_feed);
    for candidate in listed {
        rows.push(hel_row(candidate));
    }
    for profile in profiles {
        for native in &profile.sessions {
            let key = (profile.harness_kind, native.native_session_id.clone());
            if adopted.contains(&key)
                || own_checkouts
                    .iter()
                    .any(|checkout| native.cwd.starts_with(checkout))
            {
                continue;
            }
            rows.push(ResumeRow {
                key: ResumeRowKey::Native(profile.harness_kind, native.native_session_id.clone()),
                profile_id: profile.profile_id.clone(),
                title: native.title.clone(),
                origin: native_project_target(&native.project_directory),
                details: native.details.clone(),
                last_activity_ms: native.last_activity_ms,
                status: ResumeRowStatus::Importable,
                publication: None,
                natively_archived: native.natively_archived,
                unavailable_reason: native.unavailable_reason.clone(),
                move_recovery: None,
                wiki_match: None,
                wiki_rank: None,
                wiki_profile: None,
                wiki_target: None,
            });
        }
    }
    // History index rows either annotate a row already here or become archived
    // rows of their own. A row is archived only when nothing on this machine
    // still holds the session: no Mjolnir record, and no native file an import
    // could adopt.
    let mut hel_indices = HashMap::new();
    let mut native_indices: BTreeMap<_, HashMap<_, _>> = BTreeMap::new();
    if !wiki.is_empty() {
        for (index, row) in rows.iter().enumerate() {
            match &row.key {
                ResumeRowKey::Hel(id) => {
                    hel_indices.entry(id.clone()).or_insert(index);
                }
                ResumeRowKey::Native(harness, id) => {
                    native_indices
                        .entry(*harness)
                        .or_default()
                        .entry(id.clone())
                        .or_insert(index);
                }
                _ => {}
            }
        }
    }
    for (rank, hit) in wiki.iter().enumerate() {
        let native = hit
            .native_id
            .as_deref()
            .zip(harness_of_hit(hit))
            .and_then(|(native_id, harness)| native_indices.get(&harness)?.get(native_id).copied());
        let existing = hit
            .hel_session_id
            .as_deref()
            .and_then(|session_id| hel_indices.get(session_id).copied())
            .or(native);
        if let Some(index) = existing {
            let row = &mut rows[index];
            row.wiki_match = Some(hit.id.clone());
            row.wiki_rank = Some(rank);
            if let Some(snippet) = snippet_text(hit) {
                row.details = format!("{} · {snippet}", row.details);
            }
            continue;
        }
        if !hit.archived {
            continue;
        }
        rows.push(ResumeRow {
            key: ResumeRowKey::Archive(hit.id.clone()),
            // The index carries the profile for a Mjolnir row. Every other
            // row has only the tool that wrote it.
            profile_id: hit.profile.clone().unwrap_or_else(|| hit.tool.clone()),
            title: if hit.title.trim().is_empty() {
                hit.id.clone()
            } else {
                hit.title.clone()
            },
            origin: archive_origin_of(config, hit),
            details: archive_details(hit),
            last_activity_ms: hit
                .started
                .as_deref()
                .and_then(timestamp_ms)
                .unwrap_or_default(),
            status: ResumeRowStatus::Restorable,
            publication: None,
            natively_archived: false,
            unavailable_reason: None,
            move_recovery: None,
            wiki_match: Some(hit.id.clone()),
            wiki_rank: Some(rank),
            wiki_profile: hit.profile.clone(),
            wiki_target: hit.target.clone(),
        });
    }
    // Newest first across the whole merged list; the key breaks ties so the
    // order is stable between incremental scan updates.
    rows.sort_by(|left, right| {
        right
            .last_activity_ms
            .cmp(&left.last_activity_ms)
            .then_with(|| left.key.cmp(&right.key))
    });
    rows
}

/// The matching text a search returned, on one line and without the markers
/// the history index wraps a hit in.
fn snippet_text(hit: &WikiRow) -> Option<String> {
    let snippet = hit.snippet.as_deref()?;
    let text = snippet
        .replace(['\n', '\r'], " ")
        .replace(['\u{2}', '\u{3}'], "");
    let text = text.split_whitespace().collect::<Vec<_>>().join(" ");
    (!text.is_empty()).then_some(text)
}

/// Where an archived session ran, in the same shape the other tabs use.
///
/// The index carries the real target for a Mjolnir session, so the row can name
/// it the way the live session summary does. Without one there is nothing to go
/// on but the project path, which is shown as a local origin.
fn archive_origin_of(config: &Config, hit: &WikiRow) -> String {
    let project = source_project_path(std::path::Path::new(&hit.project));
    let Some(target_id) = hit.target.as_deref() else {
        return archive_origin(&project);
    };
    mj_core::state::target_label(
        config,
        target_id,
        (!hit.project.trim().is_empty()).then_some(project.as_path()),
    )
}

/// The project a recorded directory stands for. A managed worktree lives at
/// `<repository>/.mj/worktrees/<session id>/<relative>`; the project it works
/// on is `<repository>/<relative>`, which is what the other tabs name.
fn source_project_path(path: &std::path::Path) -> std::path::PathBuf {
    let parts: Vec<_> = path.components().collect();
    let marker = parts
        .windows(3)
        .position(|window| window[0].as_os_str() == ".mj" && window[1].as_os_str() == "worktrees");
    let Some(index) = marker else {
        return path.to_path_buf();
    };
    parts[..index].iter().chain(&parts[index + 3..]).collect()
}

fn archive_origin(project: &std::path::Path) -> String {
    project.file_name().map_or_else(
        || LOCAL_ORIGIN.to_owned(),
        |project| format!("{LOCAL_ORIGIN}/{}", project.to_string_lossy()),
    )
}

fn archive_details(hit: &WikiRow) -> String {
    let mut details = format!("archived · {} messages", hit.msgs);
    if let Some(snippet) = snippet_text(hit) {
        details.push_str(" · ");
        details.push_str(&snippet);
    } else if let Some(preview) = hit
        .preview
        .as_deref()
        .filter(|text| !text.trim().is_empty())
    {
        details.push_str(" · ");
        details.push_str(preview.trim());
    }
    details
}

/// The rows the three history tabs show: the merged sources split by
/// ownership, with checkpoint sizes appended.
///
/// The dialog has two search paths, and this is the index's. With an empty
/// query a tab lists everything it owns, newest first. With a query it lists
/// only the rows the index returned, in the order the index ranked them, so
/// what the dialog shows and what the history index found are the same thing. The
/// Live tab uses the same build's session snapshot, so metadata matches and
/// conversation matches are not restricted to the history page.
fn build_resume_rows(
    config: &Config,
    state: &State,
    dialog: &ResumeRowsQuery,
    checkpoint_archive_sizes: &BTreeMap<String, Option<u64>>,
    live_native_ids: &BTreeMap<String, String>,
) -> (Vec<ResumeRow>, [usize; ResumeTab::COUNT]) {
    let searching = !dialog.search.is_empty();
    let merged = merged_resume_rows(
        config,
        state,
        &dialog.history,
        &dialog.profiles,
        &dialog.wiki,
        live_native_ids,
    );
    // Counted before the tab filter: the other tabs' hits are already ranked
    // here, and throwing them away is what hid where a query matched.
    let mut hits = [0usize; ResumeTab::COUNT];
    if searching {
        for row in merged.iter().filter(|row| row.wiki_rank.is_some()) {
            for tab in [ResumeTab::Hel, ResumeTab::Import, ResumeTab::Archive] {
                if tab.includes(row) {
                    hits[tab.index()] += 1;
                }
            }
        }
    }
    let mut rows = merged
        .into_iter()
        .filter(|row| dialog.tab.includes(row))
        .filter(|row| !searching || row.wiki_rank.is_some())
        .map(|mut row| {
            // The checkpoint's size is loaded in the background, so it is
            // appended here rather than folded into the pure merge. Only a
            // settled record is described by its checkpoint; on a running
            // session the size belongs to whatever it was resumed from.
            let size = match &row.key {
                ResumeRowKey::Hel(session_id) => {
                    checkpoint_archive_sizes.get(session_id).copied().flatten()
                }
                _ => None,
            };
            if let Some(size) = size {
                row.details
                    .push_str(&format!(" · {}", format_resource_bytes(size)));
            }
            if let Some(record) = row.session_id().and_then(|id| state.sessions.get(id))
                && let Some(error) = record.last_error.as_deref()
            {
                row.details
                    .push_str(&format!(" · {error} · d: dismiss notification"));
            }
            row
        })
        .collect::<Vec<_>>();
    if searching {
        // The index ranked these; the newest-first order the merge applied is
        // not the answer's order and would hide the best hit below the rest.
        rows.sort_by_key(|row| row.wiki_rank.unwrap_or(usize::MAX));
    }
    (rows, hits)
}

#[derive(Debug, Clone, PartialEq, Eq)]
struct ResumeRowsInputs {
    opened_at: Instant,
    search: String,
    tab: ResumeTab,
    live_state: Option<SessionStateFilter>,
}

impl From<&ResumeDialog> for ResumeRowsInputs {
    fn from(dialog: &ResumeDialog) -> Self {
        Self {
            opened_at: dialog.opened_at,
            search: dialog.search.to_string(),
            tab: dialog.tab,
            live_state: dialog.live_state,
        }
    }
}

#[derive(Clone)]
struct ResumeRowsQuery {
    inputs: ResumeRowsInputs,
    search: String,
    tab: ResumeTab,
    live_state: Option<crate::SessionStateFilter>,
    live_search: LiveSearchState,
    history: HistoryLoad,
    profiles: Arc<Vec<ImportProfileOption>>,
    wiki: Arc<Vec<WikiRow>>,
}

impl From<&ResumeDialog> for ResumeRowsQuery {
    fn from(dialog: &ResumeDialog) -> Self {
        Self {
            inputs: dialog.into(),
            search: dialog.search.to_string(),
            tab: dialog.tab,
            live_state: dialog.live_state,
            live_search: dialog.live_search.clone(),
            history: dialog.history.clone(),
            profiles: dialog.profiles.clone(),
            wiki: dialog.wiki.clone(),
        }
    }
}

/// Immutable inputs held by one background build.
pub struct ResumeRowsBuild {
    generation: u64,
    config: Config,
    state: State,
    dialog: ResumeRowsQuery,
    sizes: mj_core::snapshot_map::SharedSnapshot<BTreeMap<String, Option<u64>>>,
    operations: mj_core::snapshot_map::SharedSnapshot<
        BTreeMap<String, crate::ingest::SessionOperationDisplay>,
    >,
    moves: SnapshotMap<String, MoveOperation>,
    verdicts: SnapshotMap<String, mj_client::runtime_feed::SessionVerdict>,
    stopped: SnapshotMap<String, mj_client::daemon::SessionRecordWithVerdict>,
    sources: SnapshotMap<String, mj_core::state::ProjectSourceIdentity>,
    attention: Arc<HashMap<String, crate::AttentionLevel>>,
    activity: Arc<HashMap<String, u64>>,
    workspaces: BTreeMap<String, String>,
    /// The native conversation each connected worker's relay journal owns now,
    /// by session id, as the runtime feed published it.
    live_native_ids: BTreeMap<String, String>,
}

#[cfg_attr(test, derive(Clone))]
pub struct ResumeRowsAnswer {
    inputs: ResumeRowsInputs,
    rows: Vec<ResumeRow>,
    identity: Arc<str>,
    hits: [usize; ResumeTab::COUNT],
}

impl ResumeRowsBuild {
    fn transition(&self, id: &str) -> Option<mj_core::state::SessionTransitionKind> {
        crate::dashboard_standby::session_transition(self.verdict(id), self.operations.get(id))
    }

    fn verdict(&self, id: &str) -> mj_client::runtime_feed::SessionVerdict {
        crate::dashboard_standby::session_verdict(id, &self.verdicts, &self.stopped)
    }

    fn live_rows(&self) -> Vec<ResumeRow> {
        let dialog = &self.dialog;
        let query = dialog.search.trim().to_lowercase();
        let mut rows = self
            .state
            .sessions
            .values()
            .filter(|session| {
                let attention = || {
                    self.attention
                        .get(&session.id)
                        .copied()
                        .unwrap_or(crate::AttentionLevel::Inactive)
                };
                crate::dashboard_sessions::openable_workspace_session(
                    session,
                    self.state.is_subagent_session(&session.id),
                    self.verdict(&session.id),
                    self.transition(&session.id),
                    attention,
                ) && dialog
                    .live_state
                    .is_none_or(|filter| filter.admits(attention()))
                    && (query.is_empty() || {
                        let source = crate::dashboard_sessions::session_project_source(
                            session,
                            &self.state,
                            &self.config,
                            &self.sources,
                        );
                        let branch =
                            crate::dashboard_sessions::session_search_branch(session, &self.state);
                        crate::dashboard_sessions::matches_session_metadata(
                            session, &source, branch, &query,
                        ) || self
                            .workspaces
                            .get(&session.workspace_id)
                            .map(String::as_str)
                            .unwrap_or(&session.workspace_id)
                            .to_lowercase()
                            .contains(&query)
                            || dialog.live_search.matches(&session.id)
                    })
            })
            .map(|session| ResumeRow {
                key: ResumeRowKey::Live(session.id.clone()),
                profile_id: session.last_profile.clone(),
                title: session.listed_title().to_owned(),
                origin: self
                    .workspaces
                    .get(&session.workspace_id)
                    .cloned()
                    .unwrap_or_else(|| session.workspace_id.clone()),
                details: format!(
                    "{}{}",
                    session.project_name(&self.config),
                    if session.publication_state().is_some() {
                        " · Publication status unknown"
                    } else {
                        ""
                    }
                ),
                last_activity_ms: self
                    .activity
                    .get(&session.id)
                    .and_then(|at| i64::try_from(*at).ok())
                    .or_else(|| timestamp_ms(&session.updated_at))
                    .unwrap_or_default(),
                status: ResumeRowStatus::Running,
                publication: session.publication_state(),
                natively_archived: false,
                unavailable_reason: None,
                move_recovery: None,
                wiki_match: dialog
                    .live_search
                    .matches(&session.id)
                    .then(|| session.id.clone()),
                wiki_rank: None,
                wiki_profile: None,
                wiki_target: None,
            })
            .collect::<Vec<_>>();
        rows.sort_by(|left, right| {
            right
                .last_activity_ms
                .cmp(&left.last_activity_ms)
                .then_with(|| left.key.cmp(&right.key))
        });
        rows
    }

    /// Compute one answer entirely from the captured inputs.
    pub fn build(self) -> ResumeRowsAnswer {
        let dialog = &self.dialog;
        let (history_rows, mut hits) = if dialog.tab == ResumeTab::Live && dialog.search.is_empty()
        {
            (Vec::new(), [0; ResumeTab::COUNT])
        } else {
            build_resume_rows(
                &self.config,
                &self.state,
                dialog,
                &self.sizes,
                &self.live_native_ids,
            )
        };
        let live = if dialog.tab == ResumeTab::Live || !dialog.search.is_empty() {
            self.live_rows()
        } else {
            Vec::new()
        };
        if !dialog.search.is_empty() {
            hits[ResumeTab::Live.index()] = live.len();
        }
        let mut rows = if dialog.tab == ResumeTab::Live {
            live
        } else {
            history_rows
        };
        rows.retain(|row| {
            row.session_id()
                .is_none_or(|id| self.transition(id).is_none())
        });
        for row in &mut rows {
            row.move_recovery = match (&row.key, &dialog.history) {
                (ResumeRowKey::Hel(id), HistoryLoad::Loaded(history)) => {
                    history.moves.get(id).or_else(|| self.moves.get(id))
                }
                (ResumeRowKey::Live(id), _)
                    if self
                        .state
                        .sessions
                        .get(id)
                        .is_some_and(|session| !session.state.is_active()) =>
                {
                    self.moves.get(id)
                }
                _ => None,
            }
            .filter(|_| {
                row.session_id()
                    .is_some_and(|id| self.verdict(id).move_retry)
            })
            .cloned();
        }
        let identity = format!("{:?}", rows.iter().map(|row| &row.key).collect::<Vec<_>>()).into();
        ResumeRowsAnswer {
            identity,
            inputs: self.dialog.inputs.clone(),
            rows,
            hits,
        }
    }
}

impl DashboardState {
    /// Mark the current derived answer obsolete. A single pending build absorbs bursts.
    pub fn rebuild_resume_rows(&mut self) {
        self.resume_build_generation = self.resume_build_generation.wrapping_add(1);
        self.resume_build_dirty = resume_dialog(&self.mode).is_some();
        if !self.resume_build_dirty && !self.resume_rows.is_empty() {
            crate::retire::retire(std::mem::take(&mut self.resume_rows));
        }
        if !self.resume_build_dirty {
            self.resume_hit_counts = [0; ResumeTab::COUNT];
        }
        #[cfg(test)]
        if self.resume_build_auto {
            self.finish_resume_rows_for_test();
        }
    }

    /// Capture the newest inputs only when no other build is outstanding.
    /// `live_native_ids` is what the runtime feed says each connected worker's
    /// journal owns now, which no record carries until the next handoff.
    pub fn take_resume_rows_build(
        &mut self,
        live_native_ids: BTreeMap<String, String>,
    ) -> Option<ResumeRowsBuild> {
        if resume_dialog(&self.mode).is_some()
            && self
                .resume_facts_inputs
                .is_some_and(|inputs| inputs != self.session_facts_inputs())
            && !self.resume_build_dirty
        {
            self.rebuild_resume_rows();
        }
        if !self.resume_build_dirty || self.resume_build_in_flight.is_some() {
            return None;
        }
        let dialog = ResumeRowsQuery::from(resume_dialog(&self.mode)?);
        let (attention, activity) = self.session_facts().resume_facts();
        self.resume_facts_inputs = Some(self.session_facts_inputs());
        let build = ResumeRowsBuild {
            generation: self.resume_build_generation,
            config: (*self.config).clone(),
            state: (*self.state).clone(),
            dialog,
            sizes: self.checkpoint_archive_sizes.clone(),
            operations: (*self.session_operations).clone(),
            moves: self.move_operations.clone(),
            verdicts: (*self.session_verdicts).clone(),
            stopped: self.stopped_records.clone(),
            sources: (*self.project_sources).clone(),
            attention,
            activity,
            workspaces: self.workspace_names.clone(),
            live_native_ids,
        };
        self.resume_build_dirty = false;
        self.resume_build_in_flight = Some(build.generation);
        Some(build)
    }

    /// Accept an answer for the current query, even if feed data changed meanwhile.
    pub fn apply_resume_rows_build(
        &mut self,
        generation: u64,
        result: Result<ResumeRowsAnswer, String>,
    ) {
        if self.resume_build_in_flight != Some(generation) {
            if let Ok(answer) = result {
                crate::retire::retire(answer);
            }
            return;
        }
        self.resume_build_in_flight = None;
        match result {
            Err(error) => {
                self.set_failure_notice(format!("Could not build session search: {error}"))
            }
            Ok(answer)
                if resume_dialog(&self.mode)
                    .is_some_and(|dialog| answer.inputs == ResumeRowsInputs::from(dialog)) =>
            {
                let was_empty = self.resume_rows.is_empty();
                let list_had_focus = resume_dialog(&self.mode)
                    .is_some_and(|dialog| dialog.form.borrow().is_focused(ResumeFocus::Sessions));
                crate::retire::retire(std::mem::replace(&mut self.resume_rows, answer.rows));
                self.resume_rows_identity = answer.identity;
                self.resume_hit_counts = answer.hits;
                if let Some(dialog) = resume_dialog_mut(&mut self.mode) {
                    // The first answer to a new query or tab opens on its best
                    // row, as the synchronous rebuild did; a selection made on
                    // the previous query's rows does not carry over.
                    if dialog.rows_query.as_ref() != Some(&answer.inputs) {
                        dialog.selected = None;
                        dialog.row_index = 0;
                    }
                    dialog.rows_query = Some(answer.inputs);
                }
                self.resync_resume_selection();
                if let Some(dialog) = resume_dialog_mut(&mut self.mode) {
                    if self.resume_rows.is_empty() && list_had_focus {
                        dialog.form.borrow_mut().focus(ResumeFocus::Tabs);
                    } else if was_empty
                        && !self.resume_rows.is_empty()
                        && dialog.focus_list_on_arrival
                    {
                        let mut form = dialog.form.borrow_mut();
                        if form
                            .focused()
                            .is_none_or(|focus| focus == ResumeFocus::Tabs)
                        {
                            form.focus(ResumeFocus::Sessions);
                        }
                    }
                    if !self.resume_rows.is_empty() {
                        dialog.focus_list_on_arrival = false;
                    }
                }
            }
            Ok(answer) => crate::retire::retire(answer),
        }
    }

    pub fn resume_rows_build_generation(build: &ResumeRowsBuild) -> u64 {
        build.generation
    }

    #[cfg(test)]
    fn finish_resume_rows_for_test(&mut self) {
        if let Some(build) = self.take_resume_rows_build(BTreeMap::new()) {
            let generation = build.generation;
            self.apply_resume_rows_build(generation, Ok(build.build()));
        }
    }

    /// The rows the open dialog shows; empty when no dialog is open.
    pub(crate) fn resume_rows(&self) -> &[ResumeRow] {
        &self.resume_rows
    }

    /// Whether anything on screen animates on its own and so needs a redraw
    /// faster than the one-second clock: loading dialogs, session activity,
    /// or an in-flight lifecycle transition.
    pub fn needs_fast_tick(&self) -> bool {
        let dialog_animates = match &self.mode {
            Mode::Importing(_) => true,
            Mode::TargetActions(dialog) => dialog.testing.is_some(),
            // The Import tab label carries a scan spinner whichever tab is
            // on screen.
            Mode::ResumeDialog(dialog) => {
                dialog.is_scanning()
                    || dialog.sync.scanning()
                    || matches!(
                        dialog.wiki_search,
                        WikiSearchState::Pending | WikiSearchState::Refreshing(_)
                    )
                    || (dialog.tab == ResumeTab::Live
                        && matches!(
                            dialog.live_search,
                            LiveSearchState::Pending | LiveSearchState::Refreshing(_)
                        ))
                    || dialog.history == HistoryLoad::Loading
            }
            _ => false,
        };
        dialog_animates
            || self
                .sessions_text
                .sync
                .as_ref()
                .is_some_and(crate::wiki_sync::SyncEpisode::scanning)
            || self.opening_session.is_some()
            || self.ordered_sessions().iter().any(|session| {
                self.session_operations.contains_key(&session.id)
                    || (session.last_error.is_none()
                        && matches!(
                            session.state,
                            SessionState::Provisioning
                                | SessionState::Checkpointing
                                | SessionState::Closing
                                | SessionState::Destroying
                        ))
                    || self.session_is_working(&session.id)
            })
    }

    pub(crate) fn resume_command_session_id(&self) -> Option<&str> {
        let dialog = resume_dialog(&self.mode)?;
        if dialog.rows_query.as_ref() != Some(&ResumeRowsInputs::from(dialog)) {
            return None;
        }
        self.resume_rows()
            .get(selected_index(dialog, self.resume_rows().len())?)?
            .session_id()
    }

    pub fn show_resume_dialog(&mut self, discovery_id: u64, profiles: Vec<ImportProfileOption>) {
        self.wiki_search_generation = self.wiki_search_generation.wrapping_add(1);
        self.mode = Mode::ResumeDialog(ResumeDialog {
            discovery_id,
            sync: crate::wiki_sync::SyncEpisode {
                id: discovery_id,
                status: None,
            },
            profiles: Arc::new(profiles),
            // The sessions a person is most likely looking for are the ones
            // running now, so that is the tab the dialog opens on.
            tab: ResumeTab::Live,
            live_state: None,
            selected: None,
            row_index: 0,
            search: TextInput::new(),
            form: RefCell::new(Dialog::default()),
            opened_at: Instant::now(),
            rows_query: None,
            focus_list_on_arrival: true,
            wiki: Arc::new(Vec::new()),
            wiki_request_id: self.wiki_search_generation,
            wiki_search: WikiSearchState::Pending,
            live_search: LiveSearchState::Answered(Arc::new(BTreeSet::new())),
            previews: Arc::new(BTreeMap::new()),
            preview_pending: None,
            hits: Arc::new(BTreeMap::new()),
            hits_pending: None,
            preview_scroll: 0,
            preview_scrollbar: RefCell::new(ScrollbarDrag::default()),
            preview_hit: 0,
            preview_key: None,
            history: HistoryLoad::Loading,
            opening: None,
        });
        self.rebuild_resume_rows();
        // Record which row the initial selection lands on, so the first
        // incremental scan result cannot slide the selection out from under it.
        self.resync_resume_selection();
        // The dialog opens on Live with nothing focused yet, so the list gets
        // the default focus `end_frame` hands out; `/` or a click moves it to
        // the search box from there.
    }

    /// Seed Open with the workspace filter before its first background search.
    pub fn set_resume_filter(&mut self, query: String, state: Option<crate::SessionStateFilter>) {
        if let Some(dialog) = resume_dialog_mut(&mut self.mode) {
            dialog.search = TextInput::from_value(query);
            dialog.live_state = state;
        }
        self.rebuild_resume_rows();
        self.resync_resume_selection();
    }

    /// One session's record: the live one from the runtime feed, or else a
    /// stopped one loaded on demand for the resume dialog, `mj go`, or an
    /// import. The feed carries only live sessions.
    pub fn session_record(&self, session_id: &str) -> Option<&SessionRecord> {
        self.state.sessions.get(session_id).or_else(|| {
            self.stopped_records
                .get(session_id)
                .map(|cached| &cached.record)
        })
    }

    /// Replace what new-session defaults are chosen from.
    pub fn set_failed_launch_retries(&mut self, sessions: std::collections::BTreeSet<String>) {
        self.failed_launch_retries = sessions;
    }

    pub fn set_container_upgrade_sessions(&mut self, sessions: std::collections::BTreeSet<String>) {
        self.container_upgrade_sessions = sessions;
    }

    pub fn set_recent_launch(&mut self, recent: Option<mj_core::go::RecentLaunch>) {
        self.recent_launch = recent;
    }

    pub fn set_launch_recency(&mut self, recency: Vec<mj_client::runtime_feed::LaunchRecency>) {
        self.launch_recency = recency;
    }

    /// The checkpoint archives of the open dialog's Mjolnir rows, whose sizes
    /// the rows show.
    pub fn resume_checkpoint_archives(&self) -> SnapshotMap<String, std::path::PathBuf> {
        let Mode::ResumeDialog(ResumeDialog {
            history: HistoryLoad::Loaded(history),
            ..
        }) = &self.mode
        else {
            return SnapshotMap::new();
        };
        history
            .candidates
            .values()
            .filter_map(|candidate| {
                Some((
                    candidate.session_id.clone(),
                    candidate.checkpoint_archive.clone()?,
                ))
            })
            .collect()
    }

    /// Keep one stopped record that something loaded on demand: the session
    /// `mj go` starts in, or a session just imported.
    pub fn remember_stopped_record(
        &mut self,
        mut session: mj_client::daemon::SessionRecordWithVerdict,
    ) {
        session.record.published_mirror_at_ms = session.verdict.published_mirror_at_ms;
        self.stopped_records
            .insert(session.record.id.clone(), session);
    }

    /// Open the resume wizard on a record fetched for the row picked in the
    /// open dialog. An answer for a dialog that has since closed, or for a
    /// row no longer being opened, is dropped.
    pub fn apply_resume_record(
        &mut self,
        session_id: &str,
        record: Result<Option<mj_client::daemon::SessionRecordWithVerdict>, String>,
    ) -> DashboardAction {
        let Mode::ResumeDialog(dialog) = &mut self.mode else {
            return DashboardAction::None;
        };
        if dialog.opening.as_deref() != Some(session_id) {
            return DashboardAction::None;
        }
        dialog.opening = None;
        match record {
            Ok(Some(record)) => {
                self.remember_stopped_record(record);
                self.cancel_modal();
                self.begin_resume_for(session_id)
            }
            Ok(None) => {
                self.notices.set("That session no longer exists.");
                DashboardAction::None
            }
            Err(error) => {
                self.notices
                    .set(format!("Could not load the session to resume: {error}"));
                DashboardAction::None
            }
        }
    }

    /// Install the daemon's answer about stopped sessions in the open dialog.
    /// Returns whether it was installed; an answer for a dialog that has since
    /// closed or reopened is dropped.
    pub fn apply_resume_candidates(
        &mut self,
        discovery_id: u64,
        candidates: Result<mj_client::daemon::ResumeCandidates, String>,
    ) -> bool {
        let Mode::ResumeDialog(dialog) = &mut self.mode else {
            return false;
        };
        if dialog.discovery_id != discovery_id {
            return false;
        }
        dialog.history = match candidates {
            Ok(candidates) => HistoryLoad::Loaded(Arc::new(candidates.into())),
            Err(error) => HistoryLoad::Failed(error),
        };
        self.rebuild_resume_rows();
        self.resync_resume_selection();
        true
    }

    /// Fold one profile's scan result into the open dialog, keeping the
    /// selection on the same row.
    pub fn apply_resume_profile(&mut self, discovery_id: u64, profile: ImportProfileOption) {
        self.apply_resume_profiles(discovery_id, std::iter::once(profile));
    }

    /// Install a batch from one discovery before rebuilding the derived list.
    pub fn apply_resume_profiles(
        &mut self,
        discovery_id: u64,
        updates: impl IntoIterator<Item = ImportProfileOption>,
    ) {
        let Mode::ResumeDialog(dialog) = &mut self.mode else {
            return;
        };
        if dialog.discovery_id != discovery_id {
            return;
        }
        let profiles = Arc::make_mut(&mut dialog.profiles);
        let mut changed = false;
        for profile in updates {
            match profiles
                .iter()
                .position(|candidate| candidate.profile_id == profile.profile_id)
            {
                Some(index) if profiles[index] == profile => {}
                Some(index) => {
                    profiles[index] = profile;
                    changed = true;
                }
                None => {
                    profiles.push(profile);
                    changed = true;
                }
            }
        }
        if !changed {
            return;
        }
        self.rebuild_resume_rows();
        self.resync_resume_selection();
    }

    /// The query remains active while a temporary overlay covers its dialog.
    pub fn resume_search_request_id(&self) -> Option<u64> {
        resume_dialog(&self.mode).map(|dialog| dialog.wiki_request_id)
    }

    pub fn apply_wiki_search(&mut self, request_id: u64, page: WikiSearchPage) {
        self.apply_wiki_search_result(request_id, Ok(page));
    }

    /// Both searches belong to the dialog's one query generation; a delayed
    /// answer can never put an older query's rows or previews into the list.
    pub fn apply_resume_text_search_result(
        &mut self,
        request_id: u64,
        result: Result<Vec<SessionTextMatch>, String>,
    ) -> bool {
        let Some(dialog) = resume_dialog_mut(&mut self.mode) else {
            return false;
        };
        if dialog.wiki_request_id != request_id {
            return false;
        }
        if let Err(error) = &result
            && matches!(dialog.live_search, LiveSearchState::Refreshing(_))
        {
            dialog.sync.status = Some(Err(error.clone()));
        }
        dialog.live_search = match result {
            Ok(matches) => LiveSearchState::Answered(Arc::new(
                matches.into_iter().map(|hit| hit.session_id).collect(),
            )),
            Err(error) => LiveSearchState::Failed(error),
        };
        self.rebuild_resume_rows();
        true
    }

    /// Successes and failures share one admission point, including refreshes.
    pub fn apply_wiki_search_result(
        &mut self,
        request_id: u64,
        result: Result<WikiSearchPage, String>,
    ) -> bool {
        let Some(dialog) = resume_dialog_mut(&mut self.mode) else {
            return false;
        };
        if dialog.wiki_request_id != request_id {
            return false;
        }
        if let Err(error) = &result
            && matches!(dialog.wiki_search, WikiSearchState::Refreshing(_))
        {
            dialog.sync.status = Some(Err(error.clone()));
        }
        match result {
            Ok(page) => {
                dialog.wiki_search = WikiSearchState::Answered(page.status);
                if *dialog.wiki != page.rows {
                    dialog.wiki = Arc::new(page.rows);
                }
            }
            Err(error) => dialog.wiki_search = WikiSearchState::Failed(error),
        }
        self.rebuild_resume_rows();
        true
    }

    /// The preview the open dialog still needs for the row under its
    /// selection: the query's matching passages while a query is active, and
    /// the briefing otherwise. [`DashboardAction::None`] when it has it
    /// already, or has asked for it.
    ///
    /// Moving the selection asks for one. A search answer can also put a
    /// different row under an unmoved selection, and that row's transcript is
    /// what the preview pane is already promising, so it is asked for here.
    pub fn next_wiki_preview(&mut self) -> DashboardAction {
        let wiki_id = self
            .selected_resume_row()
            .and_then(|row| row.wiki_id().map(ToOwned::to_owned));
        let Some(dialog) = resume_dialog_mut(&mut self.mode) else {
            return DashboardAction::None;
        };
        let Some(wiki_id) = wiki_id else {
            return DashboardAction::None;
        };
        let Some(query) = dialog.active_query() else {
            if dialog.previews.contains_key(&wiki_id)
                || dialog.preview_pending.as_deref() == Some(wiki_id.as_str())
            {
                return DashboardAction::None;
            }
            dialog.preview_pending = Some(wiki_id.clone());
            return DashboardAction::LoadArchivedBrief { wiki_id };
        };
        let key = (wiki_id.clone(), query.clone());
        if dialog.hits.contains_key(&key) || dialog.hits_pending.as_ref() == Some(&key) {
            return DashboardAction::None;
        }
        dialog.hits_pending = Some(key);
        DashboardAction::LoadArchivedHits { wiki_id, query }
    }

    /// Fold one fetched briefing into the open dialog's preview cache.
    pub fn apply_wiki_brief(&mut self, wiki_id: String, markdown: String) {
        let Some(dialog) = resume_dialog_mut(&mut self.mode) else {
            return;
        };
        if dialog.preview_pending.as_deref() == Some(wiki_id.as_str()) {
            dialog.preview_pending = None;
        }
        Arc::make_mut(&mut dialog.previews).insert(wiki_id, markdown);
    }

    /// Fold one query's matching passages into the open dialog's cache. `None`
    /// means the index no longer holds that session, which the pane shows the
    /// same way as a session with no match.
    pub fn apply_wiki_hits(
        &mut self,
        wiki_id: String,
        query: String,
        transcript: Option<WikiHitTranscript>,
    ) {
        let Some(dialog) = resume_dialog_mut(&mut self.mode) else {
            return;
        };
        let key = (wiki_id, query);
        if dialog.hits_pending.as_ref() == Some(&key) {
            dialog.hits_pending = None;
        }
        let showing = dialog.preview_key.as_ref() == Some(&key);
        Arc::make_mut(&mut dialog.hits).insert(key, transcript.unwrap_or_default());
        if showing {
            // The passages are what the pane is already showing, so open it on
            // the first match rather than at the top of the excerpt.
            self.focus_preview_hit(0);
        }
    }

    /// Move the preview pane onto hit `index`, reporting whether there was
    /// such a hit. The lines are wrapped here with the width the pane was last
    /// drawn at, so the stored offset is the row the reader will see.
    fn focus_preview_hit(&mut self, index: usize) -> bool {
        let surface = self
            .frame_surfaces
            .surface(SurfaceId::ResumePreview)
            .copied();
        let Some(dialog) = resume_dialog(&self.mode) else {
            return false;
        };
        let Some((lines, hit_lines)) = dialog.preview_body(&self.resume_rows) else {
            return false;
        };
        let Some(&logical) = hit_lines.get(index) else {
            return false;
        };
        let scroll = match surface {
            Some(surface) => {
                let width = usize::from(surface.rect.width);
                let viewport = usize::from(surface.rect.height);
                let total = wrap_preview_lines(&lines, width).len();
                wrap_preview_lines(&lines[..logical], width)
                    .len()
                    .min(total.saturating_sub(viewport))
            }
            // The pane has not been drawn yet, so its width is unknown; the
            // next frame shows the excerpt from its top.
            None => 0,
        };
        let Some(dialog) = resume_dialog_mut(&mut self.mode) else {
            return false;
        };
        dialog.preview_hit = index;
        dialog.preview_scroll = scroll;
        true
    }

    /// Move `step` hits from the one the pane is on, stopping at either end,
    /// and report whether the keystroke belonged to the pane.
    fn step_preview_hit(&mut self, step: isize) -> bool {
        let Mode::ResumeDialog(dialog) = &self.mode else {
            return false;
        };
        let Some((_, hit_lines)) = dialog.preview_body(&self.resume_rows) else {
            return false;
        };
        if hit_lines.is_empty() {
            return false;
        }
        let next = dialog
            .preview_hit
            .saturating_add_signed(step)
            .min(hit_lines.len() - 1);
        self.focus_preview_hit(next)
    }

    /// Ask for a new search after the query changed. The debounce and the
    /// dropping of stale answers live with the request id, not with a timer
    /// here.
    fn wiki_search_action(&mut self) -> DashboardAction {
        match self.next_wiki_search() {
            Some((request_id, query)) => {
                DashboardAction::SearchArchivedSessions { request_id, query }
            }
            None => DashboardAction::None,
        }
    }

    /// Claim the next search request id for the open dialog, with the query it
    /// should run. `None` when no dialog is open.
    pub fn next_wiki_search(&mut self) -> Option<(u64, String)> {
        let dialog = resume_dialog_mut(&mut self.mode)?;
        self.wiki_search_generation = self.wiki_search_generation.wrapping_add(1);
        dialog.wiki_request_id = self.wiki_search_generation;
        dialog.wiki_search = WikiSearchState::Pending;
        dialog.live_search = if dialog.search.value().trim().is_empty() {
            LiveSearchState::Answered(Arc::new(BTreeSet::new()))
        } else {
            LiveSearchState::Pending
        };
        dialog.wiki = Arc::new(Vec::new());
        let request = (dialog.wiki_request_id, dialog.search.to_string());
        self.rebuild_resume_rows();
        Some(request)
    }

    /// Refresh the same query without removing the results under the selection.
    pub fn refresh_wiki_search(&mut self) -> Option<(u64, String)> {
        let dialog = resume_dialog_mut(&mut self.mode)?;
        self.wiki_search_generation = self.wiki_search_generation.wrapping_add(1);
        dialog.wiki_request_id = self.wiki_search_generation;
        dialog.wiki_search =
            WikiSearchState::Refreshing(dialog.wiki_search.status().unwrap_or_default());
        if let LiveSearchState::Answered(matches) | LiveSearchState::Refreshing(matches) =
            &dialog.live_search
        {
            dialog.live_search = LiveSearchState::Refreshing(matches.clone());
        } else {
            dialog.live_search = LiveSearchState::Refreshing(Arc::new(BTreeSet::new()));
        }
        Some((dialog.wiki_request_id, dialog.search.to_string()))
    }

    /// Keeps `row_index` pointed at the selected row after the list changed.
    fn resync_resume_selection(&mut self) {
        let Some(dialog) = resume_dialog(&self.mode) else {
            return;
        };
        let rows = self.resume_rows();
        let index = dialog
            .selected
            .as_ref()
            .and_then(|key| rows.iter().position(|row| &row.key == key))
            .unwrap_or_else(|| dialog.row_index.min(rows.len().saturating_sub(1)));
        let key = rows.get(index).map(|row| row.key.clone());
        let Some(dialog) = resume_dialog_mut(&mut self.mode) else {
            return;
        };
        dialog.row_index = index;
        dialog.selected = key;
        dialog.prepare(&self.resume_rows, &self.resume_rows_identity);
        self.sync_resume_preview_key();
    }

    /// Keeps the preview's scroll offset with the excerpt it was made for. A
    /// different transcript, or the same one under a new query, opens at its
    /// top and then on its first hit.
    fn sync_resume_preview_key(&mut self) {
        let key = {
            let Some(dialog) = resume_dialog(&self.mode) else {
                return;
            };
            dialog.preview_wiki_id(&self.resume_rows).map(|wiki_id| {
                (
                    wiki_id.to_owned(),
                    dialog.active_query().unwrap_or_default(),
                )
            })
        };
        let Some(dialog) = resume_dialog_mut(&mut self.mode) else {
            return;
        };
        if dialog.preview_key == key {
            return;
        }
        dialog.preview_key = key;
        dialog.preview_scroll = 0;
        dialog.preview_hit = 0;
        self.focus_preview_hit(0);
    }

    /// Moves the dialog to one tab, and answers with what the new tab needs
    /// fetched: the arrow keys and a click on the strip both come through here.
    ///
    /// The old rows remain visible until the new tab's build completes.
    fn switch_resume_tab(&mut self, tab: ResumeTab) -> DashboardAction {
        let Mode::ResumeDialog(dialog) = &mut self.mode else {
            return DashboardAction::None;
        };
        if dialog.tab != tab {
            dialog.focus_list_on_arrival =
                self.resume_rows.is_empty() && dialog.focused() != ResumeFocus::Search;
            dialog.tab = tab;
            dialog.selected = None;
            dialog.row_index = 0;
            self.rebuild_resume_rows();
            self.resync_resume_selection();
            self.settle_resume_focus();
        }
        self.next_wiki_preview()
    }

    /// Puts the keyboard where the new tab's keys work: on the list, or on the
    /// tab strip when the list has no row to hold the focus.
    ///
    /// Without this a tab reached by arrow leaves the focus on the strip, where
    /// Enter is spent moving to the list rather than opening the selected row,
    /// and an empty list hands the focus to whichever button comes next. A
    /// person typing in the search box keeps it.
    fn settle_resume_focus(&mut self) {
        let target = self.resume_focus_outside_search();
        let Mode::ResumeDialog(dialog) = &self.mode else {
            return;
        };
        let mut form = dialog.form.borrow_mut();
        if form.is_focused(ResumeFocus::Search) {
            return;
        }
        form.focus(target);
    }

    /// Where the keyboard belongs once it leaves the search box: the list, or
    /// the tab strip when the list has no row that could take the focus. Asking
    /// a disabled list for it would leave the box holding the keyboard instead.
    fn resume_focus_outside_search(&self) -> ResumeFocus {
        if self.resume_rows().is_empty() {
            ResumeFocus::Tabs
        } else {
            ResumeFocus::Sessions
        }
    }

    /// Moves the dialog `step` tabs along the strip, wrapping around it.
    fn step_resume_tab(&mut self, step: usize) -> DashboardAction {
        let Mode::ResumeDialog(dialog) = &self.mode else {
            return DashboardAction::None;
        };
        let next = ResumeTab::from_index((dialog.tab.index() + step) % ResumeTab::COUNT);
        self.switch_resume_tab(next)
    }

    /// Empties the search box and puts the unfiltered list back, the same
    /// rebuild deleting the last character would do.
    fn clear_resume_search(&mut self) -> DashboardAction {
        let Mode::ResumeDialog(dialog) = &mut self.mode else {
            return DashboardAction::None;
        };
        dialog.search.clear();
        let action = self.wiki_search_action();
        self.select_resume_row(0);
        action
    }

    pub(crate) fn select_resume_row(&mut self, index: usize) {
        let key = self.resume_rows().get(index).map(|row| row.key.clone());
        let Mode::ResumeDialog(dialog) = &mut self.mode else {
            return;
        };
        dialog.row_index = index;
        dialog.selected = key;
        dialog.prepare(&self.resume_rows, &self.resume_rows_identity);
        self.sync_resume_preview_key();
    }

    /// The row the open dialog points at.
    pub(crate) fn selected_resume_row(&self) -> Option<ResumeRow> {
        let dialog = resume_dialog(&self.mode)?;
        if dialog.rows_query.as_ref() != Some(&ResumeRowsInputs::from(dialog)) {
            return None;
        }
        let rows = self.resume_rows();
        let index = selected_index(dialog, rows.len())?;
        rows.get(index)
            .filter(|row| dialog.tab.includes(row))
            .cloned()
    }

    /// Moves the preview pane when a wheel notch lands on it or a page key is
    /// pressed with the list focused, and reports whether it took the event.
    ///
    /// The pane registers a scrollable surface every frame, so the last frame's
    /// registration carries both the hitbox and the wrapped line count the
    /// offset clamps against.
    fn scroll_resume_preview(&mut self, event: &Event, focused: ResumeFocus) -> bool {
        let showing = match &self.mode {
            // The registration is last frame's, so a selection that has just
            // moved to a row without a transcript must not keep the pane's
            // keys and hitbox until the next frame.
            Mode::ResumeDialog(dialog) => dialog.has_preview(&self.resume_rows),
            _ => false,
        };
        if !showing {
            return false;
        }
        let Some(surface) = self
            .frame_surfaces
            .surface(SurfaceId::ResumePreview)
            .copied()
        else {
            return false;
        };
        let viewport = usize::from(surface.rect.height);
        let step = match event {
            Event::Mouse(mouse)
                if surface
                    .rect
                    .contains(Position::new(mouse.column, mouse.row)) =>
            {
                match mouse.kind {
                    MouseEventKind::ScrollUp => -(PREVIEW_SCROLL_ROWS as isize),
                    MouseEventKind::ScrollDown => PREVIEW_SCROLL_ROWS as isize,
                    _ => return false,
                }
            }
            Event::Key(key)
                if key.kind == KeyEventKind::Press
                    && key.modifiers.is_empty()
                    && focused == ResumeFocus::Sessions =>
            {
                match key.code {
                    KeyCode::PageUp => -(viewport.max(1) as isize),
                    KeyCode::PageDown => viewport.max(1) as isize,
                    _ => return false,
                }
            }
            _ => return false,
        };
        let Mode::ResumeDialog(dialog) = &mut self.mode else {
            return false;
        };
        let maximum = surface.total_rows.saturating_sub(viewport);
        let next = dialog
            .preview_scroll
            .saturating_add_signed(step)
            .min(maximum);
        let moved = next != dialog.preview_scroll;
        dialog.preview_scroll = next;
        // The gesture belongs to the pane whether or not it had room to move,
        // so a wheel at the end of the text does not fall through to the list.
        self.last_event_consumed.set(moved);
        true
    }

    pub(crate) fn resume_scrollbar_handles_mouse(&self, mouse: MouseEvent) -> bool {
        let Mode::ResumeDialog(dialog) = &self.mode else {
            return false;
        };
        let pointer = *dialog.preview_scrollbar.borrow();
        if pointer.is_dragging() {
            return true;
        }
        mouse.kind == MouseEventKind::Down(MouseButton::Left)
            && pointer.geometry().is_some_and(|geometry| {
                geometry.max_scroll > 0
                    && mouse.column == geometry.track.x
                    && mouse.row >= geometry.track.y
                    && mouse.row < geometry.track.bottom()
            })
    }

    fn handle_resume_scrollbar_mouse(&mut self, event: &Event) -> bool {
        let Event::Mouse(mouse) = event else {
            return false;
        };
        let Mode::ResumeDialog(dialog) = &mut self.mode else {
            return false;
        };
        let outcome = dialog.preview_scrollbar.borrow_mut().handle_mouse(*mouse);
        match outcome {
            ScrollbarPointer::Ignored => false,
            ScrollbarPointer::Consumed => true,
            ScrollbarPointer::ScrollTo(offset) => {
                dialog.preview_scroll = offset;
                true
            }
        }
    }

    pub(crate) fn handle_resume_dialog_event(&mut self, event: Event) -> DashboardAction {
        use ResumeFocus::*;
        let Mode::ResumeDialog(dialog) = &self.mode else {
            return DashboardAction::None;
        };
        let focused = dialog.focused();
        if let Mode::ResumeDialog(dialog) = &mut self.mode {
            dialog.focus_list_on_arrival = false;
        }
        if matches!(&event, Event::Key(key) if key.kind == KeyEventKind::Press && key.code == KeyCode::Char('d') && key.modifiers.is_empty())
            && focused != ResumeFocus::Search
        {
            return self.begin_dismiss_notification();
        }
        if self.handle_resume_scrollbar_mouse(&event) {
            return DashboardAction::None;
        }
        if self.scroll_resume_preview(&event, focused) {
            return DashboardAction::None;
        }
        // Moving between the query's matches, with the list focused. `N` comes
        // with Shift, so these cannot sit under the modifier-free block below.
        if let Event::Key(key) = &event
            && key.kind == KeyEventKind::Press
            && focused == ResumeFocus::Sessions
            && (key.modifiers.is_empty() || key.modifiers == KeyModifiers::SHIFT)
        {
            let step = match key.code {
                KeyCode::Char('n') | KeyCode::Char(']') => Some(1),
                KeyCode::Char('N') | KeyCode::Char('[') => Some(-1),
                _ => None,
            };
            if let Some(step) = step
                && self.step_preview_hit(step)
            {
                self.last_event_consumed.set(true);
                return DashboardAction::None;
            }
        }
        let Mode::ResumeDialog(dialog) = &mut self.mode else {
            return DashboardAction::None;
        };
        if let Event::Key(key) = &event
            && key.kind == KeyEventKind::Press
            && key.modifiers.is_empty()
        {
            // Escape peels one layer at a time: the query first, then the box's
            // hold on the keyboard, and only then the dialog. This is the order
            // the Sessions pane's own filter already uses.
            if key.code == KeyCode::Esc {
                if !dialog.search.is_empty() {
                    return self.clear_resume_search();
                }
                if focused == Search {
                    let target = self.resume_focus_outside_search();
                    let Mode::ResumeDialog(dialog) = &mut self.mode else {
                        return DashboardAction::None;
                    };
                    dialog.form.get_mut().focus(target);
                    return DashboardAction::None;
                }
            }
            if focused == Search {
                if key.code == KeyCode::Down {
                    dialog.form.get_mut().focus(Sessions);
                    return DashboardAction::None;
                }
                // Readline first: the arrows walk the caret through the query,
                // and reach the tab strip only when pressed against the end the
                // caret is already sitting on.
                if let Some(step) = tab_step(key.code)
                    && dialog.search_caret_at_edge(key.code)
                {
                    return self.step_resume_tab(step);
                }
            } else {
                // Outside the box the strip is the dialog's left-to-right axis,
                // so the arrows reach it from the list, the strip and the
                // buttons alike, including from a list too empty to hold focus.
                if let Some(step) = tab_step(key.code) {
                    return self.step_resume_tab(step);
                }
                match key.code {
                    KeyCode::Char('/') => {
                        // A disabled box cannot take the focus, and asking for
                        // it would leave the focus pending until it can.
                        if dialog.search_enabled() {
                            dialog.form.get_mut().focus(Search);
                        }
                        return DashboardAction::None;
                    }
                    KeyCode::Delete if focused == Sessions => {
                        return self.destroy_selected_resume_row();
                    }
                    // The state letters narrow what is running, so they belong
                    // to the Live tab alone: the other tabs list sessions that
                    // have no current state, where every letter but `a` would
                    // match nothing.
                    KeyCode::Char(letter) if dialog.tab == ResumeTab::Live => {
                        if let Some(state) = SessionStateFilter::from_letter(letter) {
                            dialog.live_state = state;
                            self.rebuild_resume_rows();
                            self.select_resume_row(0);
                            return DashboardAction::None;
                        }
                    }
                    _ => {}
                }
            }
        }
        let result = dialog.form.get_mut().handle(&event);
        self.last_event_consumed.set(result.consumed);
        let interaction = result.action;
        match interaction {
            Some(Interaction::Cancel | Interaction::Activate(Cancel)) => self.cancel_modal(),
            Some(Interaction::Edit(Search, edit)) => {
                TextField::apply(&mut dialog.search, edit);
                let action = self.wiki_search_action();
                self.select_resume_row(0);
                return action;
            }
            Some(Interaction::Select(Tabs, index)) => {
                return self.switch_resume_tab(ResumeTab::from_index(index));
            }
            Some(Interaction::Activate(PreviousHit)) => {
                self.step_preview_hit(-1);
                if let Mode::ResumeDialog(dialog) = &mut self.mode {
                    dialog.form.get_mut().focus(ResumeFocus::Sessions);
                }
                return DashboardAction::None;
            }
            Some(Interaction::Activate(NextHit)) => {
                self.step_preview_hit(1);
                if let Mode::ResumeDialog(dialog) = &mut self.mode {
                    dialog.form.get_mut().focus(ResumeFocus::Sessions);
                }
                return DashboardAction::None;
            }
            Some(Interaction::Select(Sessions, index)) => {
                self.select_resume_row(index);
                return self.next_wiki_preview();
            }
            // Enter on a query acts on its selected match, the same as Enter on
            // the list. With nothing matched it only hands the list the focus.
            Some(Interaction::Activate(Search)) => {
                if dialog.rows_query.as_ref() != Some(&ResumeRowsInputs::from(&*dialog)) {
                    return DashboardAction::None;
                }
                if let Some(row) = self.selected_resume_row() {
                    return self.activate_selected_resume_row(Some(row));
                }
                let Mode::ResumeDialog(dialog) = &mut self.mode else {
                    return DashboardAction::None;
                };
                dialog.form.get_mut().focus(Sessions);
            }
            Some(Interaction::Activate(Tabs)) => {
                dialog.form.get_mut().focus(Sessions);
            }
            Some(Interaction::Activate(Sessions | Open)) => {
                let row = self.selected_resume_row();
                return self.activate_selected_resume_row(row);
            }
            Some(Interaction::Activate(Destroy)) => return self.destroy_selected_resume_row(),
            Some(Interaction::Activate(CopyId)) => {
                if let Some(row) = self.selected_resume_row()
                    && row.unavailable_reason.is_some()
                    && let ResumeRowKey::Native(_, native_session_id) = row.key
                {
                    return DashboardAction::CopyNativeSessionId { native_session_id };
                }
            }
            _ => {}
        }
        DashboardAction::None
    }

    /// Asks for confirmation before destroying the selected row's session record.
    fn destroy_selected_resume_row(&mut self) -> DashboardAction {
        let Some(row) = self.selected_resume_row() else {
            return DashboardAction::None;
        };
        // Destroy here removes a settled record. Ending a session that is still
        // running has its own confirmations, and they belong to the pane that
        // owns the session.
        if matches!(row.key, ResumeRowKey::Live(_)) {
            self.notices
                .set("Stop or delete a running session from the Sessions pane.");
            return DashboardAction::None;
        }
        let Some(session_id) = row.session_id().map(ToOwned::to_owned) else {
            self.notices
                .set("Mjolnir never destroys a harness's own session.");
            return DashboardAction::None;
        };
        self.cancel_component_pointer();
        let Mode::ResumeDialog(dialog) = std::mem::replace(&mut self.mode, Mode::Dashboard) else {
            return DashboardAction::None;
        };
        // The row is named as listed; the dashboard may not hold the record.
        self.mode = Mode::Confirm(
            ConfirmDialog::new(Confirmation::DestroyStopped {
                session_id,
                reopen: Some(Box::new(dialog)),
            })
            .naming_session(&row.title),
        );
        self.rebuild_resume_rows();
        DashboardAction::None
    }

    fn activate_selected_resume_row(&mut self, row: Option<ResumeRow>) -> DashboardAction {
        let Some(row) = row else {
            return DashboardAction::None;
        };
        if let Some(reason) = row.status.explanation() {
            self.notices.set(unresumable_notice(reason));
            return DashboardAction::None;
        }
        if let Some(reason) = &row.unavailable_reason {
            let action = if matches!(row.key, ResumeRowKey::Native(..)) {
                "import"
            } else {
                "resume"
            };
            self.notices.set(format!("Cannot {action}: {reason}"));
            return DashboardAction::None;
        }
        if let Some(operation) = row.move_recovery {
            self.mode = Mode::Confirm(ConfirmDialog::new(Confirmation::RecoverMove {
                operation: Box::new(operation),
            }));
            return DashboardAction::None;
        }
        match row.key {
            ResumeRowKey::Live(session_id) => {
                let Some((workspace_id, active)) = self
                    .state
                    .sessions
                    .get(&session_id)
                    .map(|session| (session.workspace_id.clone(), session.state.is_active()))
                else {
                    self.notices.set("That session is no longer running.");
                    return DashboardAction::None;
                };
                self.cancel_modal();
                if !active {
                    return self.begin_resume_in_workspace(&session_id, workspace_id);
                }
                self.focus_session_anywhere(&workspace_id, &session_id)
            }
            ResumeRowKey::Hel(session_id) => {
                if self.session_record(&session_id).is_none() {
                    // The dialog lists rows, not records. Fetch the one picked
                    // and open the wizard when it arrives.
                    if let Mode::ResumeDialog(dialog) = &mut self.mode {
                        dialog.opening = Some(session_id.clone());
                    }
                    return DashboardAction::LoadResumeRecord { session_id };
                }
                self.cancel_modal();
                self.begin_resume_for(&session_id)
            }
            ResumeRowKey::Archive(wiki_id) => {
                self.cancel_modal();
                self.begin_archive_restore(
                    wiki_id,
                    row.title,
                    row.wiki_profile.as_deref(),
                    row.wiki_target.as_deref(),
                )
            }
            ResumeRowKey::Native(_, native_session_id) => {
                let profile_id = row.profile_id;
                let display_title = row.title;
                self.cancel_modal();
                DashboardAction::ImportSession {
                    profile_id,
                    native_session_id,
                    display_title,
                }
            }
        }
    }
}

/// Column widths for the row text, derived from the pane width.
struct RowLayout {
    title: usize,
    profile: usize,
    origin: usize,
    activity: usize,
}

/// Room for a short title and the longest status mark, `  [unavailable]`.
const MIN_TITLE_CELLS: usize = 20;

fn row_layout(width: u16, tab: ResumeTab) -> RowLayout {
    let width = usize::from(width);
    // The Live tab has no profile column, so the title also gets back the
    // two-space gap that would have separated it from the origin cell.
    let mut profile = if tab == ResumeTab::Live {
        0
    } else {
        14.min(width / 5).max(6)
    };
    let mut origin = 24.min(width / 3).max(8);
    let mut activity = 14.min(width / 4).max(8);
    let gaps = if profile == 0 { 6 } else { 8 };
    // The title keeps room for a status mark such as "[unavailable]". On a
    // narrow list the other columns give up cells for it, down to their
    // minimums, instead of pushing the mark past the list's edge.
    let mut short = (profile + origin + activity + gaps + MIN_TITLE_CELLS).saturating_sub(width);
    for (column, minimum) in [(&mut origin, 8), (&mut profile, 6), (&mut activity, 8)] {
        if *column == 0 {
            continue;
        }
        let give = short.min(column.saturating_sub(minimum));
        *column -= give;
        short -= give;
    }
    let reserved = profile + origin + activity + gaps;
    RowLayout {
        title: width.saturating_sub(reserved).max(10),
        profile,
        origin,
        activity,
    }
}

fn native_project_target(project_directory: &str) -> String {
    std::path::Path::new(project_directory)
        .file_name()
        .map_or_else(
            || LOCAL_ORIGIN.to_owned(),
            |project| format!("{LOCAL_ORIGIN}/{}", project.to_string_lossy()),
        )
}

/// The least room the preview pane is worth drawing in: a border plus three
/// rows of text, enough to show text past the briefing's blank second line.
/// Below this the preview is hidden rather than drawn empty.
const PREVIEW_MINIMUM_HEIGHT: u16 = 5;

/// Rows left for the preview once the fixed bands and the list's five
/// session rows have their share.
fn preview_room(inner: Rect) -> u16 {
    inner
        .height
        .saturating_sub(RESUME_FIXED_ROWS + LIST_MINIMUM_ROWS + LIST_CHROME_ROWS)
}

/// Whether the dialog has room for a preview beside a list of five session
/// rows. The list outranks the transcript: a terminal too short for both
/// shows only the list, never an empty bordered box.
fn preview_fits(inner: Rect) -> bool {
    preview_room(inner) >= PREVIEW_MINIMUM_HEIGHT
}

/// How tall the preview pane under the list is when it fits: two fifths of
/// the body, capped so the list keeps [`LIST_MINIMUM_ROWS`] session rows.
fn preview_height(inner: Rect) -> u16 {
    (inner.height * 2 / 5)
        .min(preview_room(inner))
        .max(PREVIEW_MINIMUM_HEIGHT)
}

/// The least the list panel keeps on a very short terminal: its border, its
/// header and two sessions. The fixed bands around it stay on screen.
const LIST_PANEL_FLOOR: u16 = 5;
/// Rows the list panel spends on its border and column header.
const LIST_CHROME_ROWS: u16 = 3;
/// Session rows the list keeps whenever the terminal is tall enough.
const LIST_MINIMUM_ROWS: u16 = 5;
/// Rows every band but the list and the preview takes: tabs, search, footer
/// and the four gaps between them and the preview.
const RESUME_FIXED_ROWS: u16 = 10;
/// The dialog's requested height: the full list, the preview's minimum and
/// the fixed bands, plus the dialog border and padding.
const RESUME_DIALOG_HEIGHT: u16 = 28;

/// The dialog body split into its bands: tabs, search, list, preview, footer.
/// The preview band is present only when the dialog has something to show in
/// it, so the list keeps the whole height when it does not.
fn resume_bands(inner: Rect, preview: bool) -> Vec<Rect> {
    let preview = preview && preview_fits(inner);
    let mut constraints = vec![
        Constraint::Length(1),
        Constraint::Length(1), // tabs, gap
        Constraint::Length(1),
        Constraint::Length(1), // search, gap
        Constraint::Min(LIST_PANEL_FLOOR),
        Constraint::Length(1), // list, gap
    ];
    if preview {
        constraints.push(Constraint::Length(preview_height(inner)));
        constraints.push(Constraint::Length(1));
    }
    constraints.push(Constraint::Length(4));
    let bands = Layout::default()
        .direction(Direction::Vertical)
        .constraints(constraints)
        .split(inner);
    bands.iter().step_by(2).copied().collect()
}

pub(crate) fn resume_sessions_pane(area: Rect, preview: bool) -> Rect {
    let popup = centered_rect(84, RESUME_DIALOG_HEIGHT, area);
    resume_bands(DialogShell::padded_inner(popup), preview)[2]
}

pub(crate) fn render_resume_dialog(
    frame: &mut Frame,
    area: Rect,
    dashboard: &DashboardState,
    dialog: &ResumeDialog,
    surfaces: &mut FrameSurfaces,
) {
    let popup = centered_modal(frame, surfaces, 84, RESUME_DIALOG_HEIGHT, area);
    let inner = DialogShell::padded_inner(popup);
    let preview = dialog
        .preview_body(dashboard.resume_rows())
        .filter(|_| preview_fits(inner));
    let bands = resume_bands(inner, preview.is_some());
    let rows = &bands;
    // The footer is the last band whether or not a preview sits above it.
    let footer_band = rows[rows.len() - 1];

    let mut form = dialog.form.borrow_mut();
    form.begin_frame();
    let title_line =
        dismissible_modal_title(&mut form, popup, "Sessions", theme::title(true), true);
    frame.render_widget(theme::modal().title(title_line), popup);
    let tab_labels = resume_tab_labels(dashboard, dialog);
    TabStrip::render(
        frame,
        rows[0],
        &tab_labels.iter().map(String::as_str).collect::<Vec<_>>(),
        dialog.tab.index(),
        &mut form,
        ResumeFocus::Tabs,
    );
    let search_focused = form.is_focused(ResumeFocus::Search);
    let search_area = Rect::new(rows[1].x, rows[1].y, rows[1].width, rows[1].height.min(1));
    let label_width = 8.min(search_area.width);
    frame.render_widget(
        Line::raw("Search: "),
        Rect::new(
            search_area.x,
            search_area.y,
            label_width,
            search_area.height,
        ),
    );
    let field_area = Rect::new(
        search_area.x + label_width,
        search_area.y,
        search_area.width - label_width,
        search_area.height,
    );
    // An incompatible index cannot answer history searches.
    if let Some(placeholder) = dialog.search_placeholder() {
        form.register(
            ResumeFocus::Search,
            ControlKind::TextField,
            field_area,
            false,
        );
        frame.render_widget(
            Paragraph::new(Line::styled(
                truncate_to_cells(
                    placeholder,
                    usize::from(field_area.width),
                    Truncate::SUMMARY,
                ),
                Style::default().fg(theme::palette().muted),
            )),
            field_area,
        );
    } else {
        TextField::render(
            frame,
            field_area,
            &dialog.search,
            &mut form,
            ResumeFocus::Search,
        );
    }
    let list_rows = dashboard.resume_rows();
    let sessions_focused = form.is_focused(ResumeFocus::Sessions);
    let block = theme::panel(sessions_focused || search_focused).title(resume_list_title(
        dashboard,
        dialog,
        list_rows.len(),
        rows[2].width,
    ));
    let list_area = block.inner(rows[2]);
    // Registered after the dialog body so a drag over the rows selects the
    // list rather than the popup around it.
    surfaces.push(SurfaceFrame::fixed(SurfaceId::ResumeList, list_area));
    frame.render_widget(block, rows[2]);
    let table_rows = Layout::default()
        .direction(Direction::Vertical)
        .constraints([Constraint::Length(1), Constraint::Min(1)])
        .split(list_area);
    let header_area = Rect::new(
        table_rows[0].x.saturating_add(2),
        table_rows[0].y,
        table_rows[0].width.saturating_sub(2),
        table_rows[0].height,
    );
    let list_area = table_rows[1];
    let layout = row_layout(list_area.width.saturating_sub(2), dialog.tab);
    frame.render_widget(
        Paragraph::new(resume_header_line(&layout, dialog.tab)),
        header_area,
    );
    let now = display_now();
    if list_rows.is_empty() {
        let message = match (dialog.tab, dialog.is_scanning(), dialog.search.is_empty()) {
            (ResumeTab::Import, true, _) => "Scanning native sessions…".to_owned(),
            // Under a state filter the filter emptied the list, so say which.
            (ResumeTab::Live, _, true) => match dialog.live_state {
                Some(state) => format!("No {} sessions", state.label()),
                None => "No live sessions".to_owned(),
            },
            (ResumeTab::Hel, _, true) => "No suspended sessions".to_owned(),
            (ResumeTab::Import, _, true) => "No importable sessions".to_owned(),
            (ResumeTab::Archive, _, true) => "No archived sessions".to_owned(),
            _ => empty_search_message(dashboard, dialog),
        };
        frame.render_widget(Line::raw(message), list_area);
        form.register(
            ResumeFocus::Sessions,
            ControlKind::ChoiceList {
                len: 0,
                selected: 0,
            },
            list_area,
            false,
        );
    } else {
        ChoiceList::render_windowed(
            frame,
            list_area,
            list_rows.len(),
            dialog.row_index,
            |index| resume_row_line(&list_rows[index], &layout, &now),
            &mut form,
            ResumeFocus::Sessions,
        );
    }
    render_session_scrollbar(
        frame,
        rows[2],
        list_rows.len(),
        form.list_offset(ResumeFocus::Sessions),
        usize::from(list_area.height).max(1),
    );

    if let Some((preview, hit_lines)) = preview {
        let preview_band = rows[3];
        let title = match (dialog.active_query(), hit_lines.len()) {
            (None, _) => " Archived transcript ".to_owned(),
            (Some(_), 0) => " Transcript · no hits ".to_owned(),
            (Some(_), hits) => format!(
                " Transcript · hit {}/{hits} ",
                dialog.preview_hit.min(hits - 1) + 1
            ),
        };
        let block = theme::panel(false).title(title);
        let body = block.inner(preview_band);
        frame.render_widget(block, preview_band);
        if !hit_lines.is_empty() && preview_band.width >= 30 {
            for (id, label, from_right, enabled) in [
                (ResumeFocus::PreviousHit, "↑", 8, dialog.preview_hit > 0),
                (
                    ResumeFocus::NextHit,
                    "↓",
                    4,
                    dialog.preview_hit + 1 < hit_lines.len(),
                ),
            ] {
                let area = Rect::new(preview_band.right() - from_right, preview_band.y, 3, 1);
                form.register(id, ControlKind::Button, area, enabled);
                let style = if !enabled {
                    theme::muted()
                } else if form.is_focused(id) || form.is_armed(id) {
                    theme::focus_control()
                } else {
                    theme::actionable()
                };
                frame.render_widget(Paragraph::new(format!("[{label}]")).style(style), area);
            }
        }
        // Wrapped here rather than by the paragraph, so the scroll offset, the
        // clamp and the scrollbar all count the same rows.
        let wrapped = wrap_preview_lines(&preview, usize::from(body.width));
        let viewport = usize::from(body.height);
        let length = wrapped.len();
        let offset = dialog.preview_scroll.min(length.saturating_sub(viewport));
        surfaces.push(SurfaceFrame::scrollable(
            SurfaceId::ResumePreview,
            body,
            offset,
            length.max(viewport),
        ));
        frame.render_widget(
            Paragraph::new(wrapped).scroll((u16::try_from(offset).unwrap_or(u16::MAX), 0)),
            body,
        );
        render_session_scrollbar(frame, preview_band, length, offset, viewport.max(1));
        dialog
            .preview_scrollbar
            .borrow_mut()
            .set_geometry(session_scrollbar_geometry(
                preview_band,
                length,
                offset,
                viewport.max(1),
            ));
    } else {
        dialog.preview_scrollbar.borrow_mut().clear();
    }
    let selected = selected_index(dialog, list_rows.len()).and_then(|index| list_rows.get(index));
    let mut footer = Vec::new();
    if let Some(detail) = selected {
        footer.push(Line::styled(
            truncate_to_cells(
                &if detail
                    .session_id()
                    .is_some_and(|id| dashboard.notification_dismissal_target(id).is_some())
                {
                    format!("d: dismiss notification · {}", detail.details)
                } else {
                    detail.details.clone()
                },
                usize::from(footer_band.width),
                Truncate::SUMMARY,
            ),
            Style::default().fg(theme::palette().muted),
        ));
    }
    let errors = dialog.errors();
    if dialog.tab == ResumeTab::Import
        && let Some(error) = errors.first()
    {
        footer.push(Line::styled(
            truncate_to_cells(
                &format!("Scan failed for {error}"),
                usize::from(footer_band.width),
                Truncate::SUMMARY,
            ),
            Style::default().fg(theme::palette().warning),
        ));
    }
    let mut buttons = vec![(ResumeFocus::Cancel, "Cancel", true)];
    let unavailable_import = selected
        .filter(|row| matches!(row.key, ResumeRowKey::Native(..)))
        .and_then(|row| row.unavailable_reason.as_deref());
    if unavailable_import.is_some() {
        buttons.push((ResumeFocus::CopyId, "Copy session ID", true));
    }
    let import_label = match unavailable_import {
        Some("missing Git repo") => "Cannot import: missing Git repo",
        Some(_) => "Cannot import",
        None => "Import",
    };
    if dialog.tab == ResumeTab::Hel {
        buttons.push((
            ResumeFocus::Destroy,
            "Destroy",
            dialog.can_destroy(list_rows),
        ));
    }
    buttons.push((
        ResumeFocus::Open,
        match dialog.tab {
            ResumeTab::Live => "Open",
            ResumeTab::Hel => "Resume",
            ResumeTab::Import => import_label,
            ResumeTab::Archive => "Restore",
        },
        dialog.can_open(list_rows),
    ));
    // Keep the unavailable explanation visible when the action row would overflow.
    let split_actions = unavailable_import.is_some() && footer_band.width < 68;
    let action_height = if split_actions { 2 } else { 1 };
    let footer = wrap_lines(footer, footer_band.width);
    let note_height =
        (footer.len() as u16).min(footer_band.height.saturating_sub(action_height + 1));
    let note_area = Rect::new(
        footer_band.x,
        footer_band
            .bottom()
            .saturating_sub(action_height + 1 + note_height),
        footer_band.width,
        note_height,
    );
    frame.render_widget(
        Paragraph::new(footer).alignment(Alignment::Center),
        note_area,
    );
    let button_area = Rect::new(
        footer_band.x,
        footer_band.bottom().saturating_sub(action_height),
        footer_band.width,
        u16::from(footer_band.height > 0),
    );
    if split_actions {
        Dialog::render_actions(frame, button_area, &buttons[..2], &mut form);
        let explanation_area = Rect::new(
            button_area.x,
            button_area.y + 1,
            button_area.width,
            button_area.height,
        );
        Dialog::render_actions(frame, explanation_area, &buttons[2..], &mut form);
    } else {
        Dialog::render_actions(frame, button_area, &buttons, &mut form);
    }
    form.end_frame(ResumeFocus::Sessions);
}

/// Tab labels show an Import spinner and, during a query, match counts.
fn resume_tab_labels(dashboard: &DashboardState, dialog: &ResumeDialog) -> Vec<String> {
    let hits = dashboard.resume_hit_counts;
    let searching = !dialog.search.is_empty();
    [
        (ResumeTab::Live, "Live"),
        (ResumeTab::Hel, "Suspended"),
        (ResumeTab::Import, "Import"),
        (ResumeTab::Archive, "Archived"),
    ]
    .into_iter()
    .map(|(tab, name)| {
        let mut label = format!(" {name}");
        if tab == ResumeTab::Live
            && let Some(state) = dialog.live_state
        {
            label.push_str(&format!(" · {}", state.label()));
        }
        // History counts belong to the limited index page; Live includes
        // metadata and conversation matches from the current session feed.
        if searching {
            if dialog.counts_current() {
                label.push_str(&format!(" · {}", hits[tab.index()]));
            } else {
                label.push_str(" · …");
            }
        }
        if tab == ResumeTab::Import && dialog.is_scanning() {
            label.push(' ');
            label.push_str(
                &mj_chat::spinner::compact_span(
                    dashboard.config.spinner,
                    dialog.opened_at.elapsed().as_millis(),
                )
                .content,
            );
        }
        label.push(' ');
        label
    })
    .collect()
}

/// The list panel's title: what the tab lists, how the current search is
/// going, and, on Import, whether the native scan is still running.
fn resume_list_title(
    dashboard: &DashboardState,
    dialog: &ResumeDialog,
    rows: usize,
    width: u16,
) -> Line<'static> {
    let mut spans = vec![Span::raw(" ")];
    let refreshing = (matches!(dialog.wiki_search, WikiSearchState::Refreshing(_))
        || matches!(dialog.live_search, LiveSearchState::Refreshing(_)))
        && !matches!(dialog.wiki_search, WikiSearchState::Failed(_))
        && !matches!(dialog.live_search, LiveSearchState::Failed(_))
        && dialog.sync.label().is_none();
    let history_notice = if matches!(dialog.tab, ResumeTab::Hel | ResumeTab::Import) {
        match &dialog.history {
            HistoryLoad::Loading => Some(Line::from(vec![
                mj_chat::spinner::compact_span(
                    dashboard.config.spinner,
                    dialog.opened_at.elapsed().as_millis(),
                ),
                Span::raw(" Loading suspended sessions…"),
            ])),
            HistoryLoad::Failed(error) => Some(Line::from(format!(
                "Could not list suspended sessions: {error}"
            ))),
            HistoryLoad::Loaded(_) => None,
        }
    } else {
        None
    };
    if let Some(notice) = history_notice {
        spans.extend(notice.spans);
    } else if refreshing {
        // The final read's status is appended below, just like sync progress.
    } else if dialog.search.is_empty() {
        // A state filter replaces "every workspace": the list is still every
        // workspace's, and what it is narrowed to is the news.
        spans.push(match (dialog.tab, dialog.live_state) {
            (ResumeTab::Live, Some(state)) => {
                Span::raw(format!("Live sessions · {} · newest first", state.label()))
            }
            (ResumeTab::Live, None) => Span::raw("Live sessions · every workspace · newest first"),
            (ResumeTab::Hel, _) => Span::raw("Suspended sessions · newest first"),
            (ResumeTab::Import, _) => Span::raw("Importable sessions · newest first"),
            (ResumeTab::Archive, _) => Span::raw("Archived sessions · newest first"),
        });
    } else if dialog.tab == ResumeTab::Live {
        spans.push(Span::raw(
            if dialog.rows_query.as_ref() == Some(&ResumeRowsInputs::from(dialog)) {
                match_count(rows)
            } else {
                "Updating…".to_owned()
            },
        ));
        match &dialog.live_search {
            LiveSearchState::Pending | LiveSearchState::Refreshing(_) => {
                spans.push(mj_chat::spinner::compact_span(
                    dashboard.config.spinner,
                    dialog.opened_at.elapsed().as_millis(),
                ));
                spans.push(Span::raw(" Searching conversations…"));
            }
            LiveSearchState::Failed(error) => {
                spans.push(Span::raw(format!(" · Conversation search failed: {error}")));
            }
            LiveSearchState::Answered(_) => {}
        }
    } else {
        match &dialog.wiki_search {
            WikiSearchState::Pending | WikiSearchState::Refreshing(_) => {
                spans.push(mj_chat::spinner::compact_span(
                    dashboard.config.spinner,
                    dialog.opened_at.elapsed().as_millis(),
                ));
                spans.push(Span::raw(" Searching…"));
            }
            WikiSearchState::Failed(error) => {
                spans.push(Span::raw(format!("Search failed: {error}")));
            }
            WikiSearchState::Answered(_) => {
                spans.push(Span::raw(
                    if dialog.rows_query.as_ref() == Some(&ResumeRowsInputs::from(dialog)) {
                        match_count(rows)
                    } else {
                        "Updating…".to_owned()
                    },
                ));
            }
        }
    }
    match &dialog.wiki_search {
        WikiSearchState::Failed(error) if dialog.search.is_empty() => {
            spans.push(Span::raw(format!(" · Search failed: {error}")));
        }
        WikiSearchState::Answered(status) if status.state == WikiIndexState::VersionMismatch => {
            spans.push(Span::raw(" · history index from a newer version"));
        }
        _ => {}
    }
    let progress = if refreshing {
        Some(Line::from("Searching…"))
    } else {
        dialog.sync.line(dashboard.config.spinner)
    };
    if let Some(progress) = progress {
        if Line::from(spans.clone()).width() + progress.width() + 4
            > usize::from(width.saturating_sub(2))
        {
            let mut prefix = String::from(" ");
            if matches!(dialog.tab, ResumeTab::Hel | ResumeTab::Import)
                && matches!(&dialog.history, HistoryLoad::Failed(_))
            {
                prefix.push_str("History failed · Sync: ");
            } else if matches!(dialog.tab, ResumeTab::Hel | ResumeTab::Import)
                && matches!(&dialog.history, HistoryLoad::Loading)
            {
                prefix.push_str("Loading history · ");
            }
            if matches!(&dialog.wiki_search, WikiSearchState::Answered(status) if status.state == WikiIndexState::VersionMismatch)
            {
                prefix.push_str("Index mismatch · ");
            }
            let room = width.saturating_sub(Span::raw(prefix.as_str()).width() as u16 + 3);
            let fitted = if refreshing {
                Some(progress.clone())
            } else {
                dialog.sync.line_fitting(dashboard.config.spinner, room)
            };
            if let Some(mut fitted) = fitted {
                fitted.spans.insert(0, Span::raw(prefix));
                fitted.spans.push(Span::raw(" "));
                return fitted;
            }
        }
        if spans.len() > 1 {
            spans.push(Span::raw(" · "));
        }
        spans.extend(progress.spans);
    }
    if dialog.tab == ResumeTab::Import && dialog.is_scanning() {
        let (scanned, total) = dialog.scan_progress();
        spans.push(Span::raw(" · "));
        spans.push(mj_chat::spinner::compact_span(
            dashboard.config.spinner,
            dialog.opened_at.elapsed().as_millis(),
        ));
        // Counts only while they show work left. Before a profile or its next
        // native home reports a total, n/n would look finished.
        spans.push(Span::raw(if scanned < total {
            format!(" scanning {scanned}/{total}")
        } else {
            " scanning…".to_owned()
        }));
    }
    if dashboard.resume_build_in_flight.is_some() || dashboard.resume_build_dirty {
        spans.push(Span::raw(" · Updating…"));
    }
    spans.push(Span::raw(" "));
    Line::from(spans)
}

/// How many rows the query matched, counted in the reader's own grammar.
fn match_count(rows: usize) -> String {
    crate::widgets::counted(rows, "match", "matches")
}

/// What an empty list says while a query is running: where the query's hits
/// are, when they are on another tab. The dialog never switches tabs by
/// itself, so the message has to say where to look.
fn empty_search_message(dashboard: &DashboardState, dialog: &ResumeDialog) -> String {
    let hits = dashboard.resume_hit_counts;
    let elsewhere = [
        (ResumeTab::Hel, "Suspended"),
        (ResumeTab::Import, "Import"),
        (ResumeTab::Archive, "Archived"),
    ]
    .into_iter()
    .filter(|(tab, _)| *tab != dialog.tab && hits[tab.index()] > 0)
    .map(|(tab, name)| format!("{} on {name}", hits[tab.index()]))
    .collect::<Vec<_>>();
    if elsewhere.is_empty() {
        return match dialog.tab {
            ResumeTab::Live => "No matching live sessions".to_owned(),
            _ => "No matching sessions".to_owned(),
        };
    }
    format!("No matches here · {}", elsewhere.join(", "))
}

/// The label and colour a matching message carries, in the same two colours
/// the conversation view gives those roles. The roles are the briefing's own:
/// anything else, such as the one-line message an error is shown as, carries
/// no label. Tool messages never reach here, because a run of them is
/// collapsed into a single line before any text is laid out.
fn hit_role_label(role: &str) -> Option<(&'static str, Color)> {
    match role {
        "user" => Some(("User: ", theme::palette().accent)),
        "assistant" => Some(("Assistant: ", theme::palette().secondary)),
        _ => None,
    }
}

fn omitted_marker(messages: usize) -> String {
    format!(
        "*[… {} omitted …]*",
        crate::widgets::counted(messages, "message", "messages")
    )
}

/// One matching message as lines of spans, with the matched ranges styled and
/// the logical line each match starts on collected for hit navigation.
///
/// `hits` are byte ranges into the whole message, so a match that straddles a
/// newline is split across the lines it covers and only its first line counts
/// as the hit's position.
fn hit_block_lines(
    block: &WikiHitBlock,
    lines: &mut Vec<Line<'static>>,
    hit_lines: &mut Vec<usize>,
) {
    let hit_style = Style::default()
        .fg(theme::palette().accent)
        .add_modifier(Modifier::BOLD);
    let mut prefix = hit_role_label(&block.role)
        .map(|(label, color)| Span::styled(label, Style::default().fg(color)));
    let mut start = 0usize;
    for text in block.text.split('\n') {
        let end = start + text.len();
        let mut spans = Vec::new();
        if let Some(prefix) = prefix.take() {
            spans.push(prefix);
        }
        let mut cursor = start;
        for &(hit_start, hit_end) in &block.hits {
            let from = hit_start.max(cursor);
            let to = hit_end.min(end);
            if from >= to {
                continue;
            }
            if from > cursor {
                spans.push(Span::raw(block.text[cursor..from].to_owned()));
            }
            if hit_start >= start {
                hit_lines.push(lines.len());
            }
            spans.push(Span::styled(block.text[from..to].to_owned(), hit_style));
            cursor = to;
        }
        if cursor < end {
            spans.push(Span::raw(block.text[cursor..end].to_owned()));
        }
        lines.push(Line::from(spans));
        // Past the newline that ended this line.
        start = end + 1;
    }
    if block.truncated {
        lines.push(Line::styled(
            "[… truncated …]",
            Style::default().fg(theme::palette().muted),
        ));
    }
}

/// The briefing's name for a tool message.
const TOOL_ROLE: &str = "tool";

/// What a run of consecutive tool messages is shown as. The preview is there to
/// remind the reader what the session was about, and tool output is the part
/// they did not write and would scroll past.
const TOOL_RUN_LABEL: &str = "[tool calls]";

/// The matching passages as logical lines of spans, with the logical line each
/// hit starts on.
fn hit_transcript_lines(transcript: &WikiHitTranscript) -> (Vec<Line<'static>>, Vec<usize>) {
    let muted = Style::default().fg(theme::palette().muted);
    if transcript.blocks.is_empty() {
        return (
            vec![Line::styled("No matching passages", muted)],
            Vec::new(),
        );
    }
    let mut lines = Vec::new();
    let mut hit_lines = Vec::new();
    let mut collapsing_tools = false;
    for block in &transcript.blocks {
        let is_tool = block.role == TOOL_ROLE;
        // A second tool message in the same run adds nothing to the one line
        // already standing in for the run. A run does end at a group boundary,
        // which the omitted marker announces.
        if is_tool && collapsing_tools && block.omitted_before == 0 {
            continue;
        }
        if !lines.is_empty() {
            lines.push(Line::raw(String::new()));
        }
        if block.omitted_before > 0 {
            lines.push(Line::styled(omitted_marker(block.omitted_before), muted));
        }
        if is_tool {
            lines.push(Line::styled(TOOL_RUN_LABEL, muted));
        } else {
            hit_block_lines(block, &mut lines, &mut hit_lines);
        }
        collapsing_tools = is_tool;
    }
    if transcript.omitted_after > 0 {
        lines.push(Line::styled(
            omitted_marker(transcript.omitted_after),
            muted,
        ));
    }
    (lines, hit_lines)
}

/// Wrap preview lines to `width` cells, keeping each span's style.
///
/// The pane wraps its own text so the wrapped row count is exact: the scroll
/// offset, the clamp and the scrollbar all count the rows the renderer draws.
/// Continuation rows are not indented, so a wrapped passage stays flush with
/// the pane's left edge.
fn wrap_preview_lines(lines: &[Line<'static>], width: usize) -> Vec<Line<'static>> {
    let width = width.max(1);
    wrap_lines(
        lines.iter().cloned(),
        u16::try_from(width).unwrap_or(u16::MAX),
    )
}

fn resume_header_line(layout: &RowLayout, tab: ResumeTab) -> Line<'static> {
    let style = Style::default()
        .fg(theme::palette().muted)
        .add_modifier(Modifier::BOLD);
    let origin_label = if tab == ResumeTab::Live {
        "WORKSPACE"
    } else {
        "TARGET"
    };
    let mut spans = Vec::new();
    // A zero-width profile column means the tab has none; drop its cell and
    // separator together so no stray gap opens at the left of every row.
    if layout.profile > 0 {
        spans.push(Span::styled(padded_cell("PROFILE", layout.profile), style));
        spans.push(Span::raw("  "));
    }
    spans.push(Span::styled(
        padded_cell(origin_label, layout.origin),
        style,
    ));
    spans.push(Span::raw("  "));
    spans.push(Span::styled(
        padded_cell("LAST ACTIVE", layout.activity),
        style,
    ));
    spans.push(Span::raw("  "));
    spans.push(Span::styled(
        truncate_to_cells("SESSION", layout.title, Truncate::SUMMARY),
        style,
    ));
    Line::from(spans)
}

fn padded_cell(text: &str, width: usize) -> String {
    format!(
        "{:<width$}",
        truncate_to_cells(text, width, Truncate::SUMMARY),
        width = width
    )
}

fn resume_row_line<Tz>(
    row: &ResumeRow,
    layout: &RowLayout,
    now: &chrono::DateTime<Tz>,
) -> Line<'static>
where
    Tz: chrono::TimeZone,
    Tz::Offset: std::fmt::Display,
{
    let title_style = if row.status.is_recoverable() {
        Style::default().add_modifier(Modifier::BOLD)
    } else {
        Style::default().fg(theme::palette().warning)
    };
    let origin = match row.status.warning() {
        Some(warning) => Span::styled(
            format!("{:<width$}", warning, width = layout.origin),
            Style::default().fg(theme::palette().warning),
        ),
        None => Span::styled(
            format!(
                "{:<width$}",
                truncate_to_cells(&row.origin, layout.origin, Truncate::SUMMARY),
                width = layout.origin
            ),
            Style::default().fg(theme::palette().accent),
        ),
    };
    let mut marks = String::new();
    if row.unavailable_reason.is_some() {
        marks.push_str("  [unavailable]");
    }
    if let Some(operation) = &row.move_recovery {
        if operation.queue_admission_started && !operation.queue_admission_finished {
            marks.push_str("  [move queue needs retry]");
        } else {
            marks.push_str("  [move needs recovery]");
        }
    }
    let mut spans = Vec::new();
    // Matches the zero-width rule in `resume_header_line`, so header and rows
    // agree on the same layout.
    if layout.profile > 0 {
        spans.push(Span::styled(
            padded_cell(&row.profile_id, layout.profile),
            Style::default().fg(theme::palette().secondary),
        ));
        spans.push(Span::raw("  "));
    }
    spans.push(origin);
    spans.push(Span::raw("  "));
    spans.push(Span::styled(
        padded_cell(
            &format_last_active(now, row.last_activity_ms),
            layout.activity,
        ),
        Style::default().fg(theme::palette().muted),
    ));
    spans.push(Span::raw("  "));
    let marker = match row.publication {
        Some(PublicationState::Unpublished) => "↑ ",
        Some(PublicationState::Unknown) => "? ",
        _ => "",
    };
    if !marker.is_empty() {
        spans.push(Span::styled(
            marker.to_owned(),
            Style::default().fg(theme::palette().warning),
        ));
    }
    spans.push(Span::styled(
        // The marks are ASCII. The title gives up their cells so they always
        // show in full.
        truncate_to_cells(
            &row.title,
            layout
                .title
                .saturating_sub(marks.len() + marker.chars().count()),
            Truncate::SUMMARY,
        ),
        title_style,
    ));
    spans.push(Span::styled(
        marks,
        Style::default().fg(theme::palette().muted),
    ));
    Line::from(spans)
}

/// Placeholder entries so every configured profile shows before its scan
/// reports anything.
pub fn resume_profile_placeholders(
    profiles: impl IntoIterator<Item = (String, HarnessKind)>,
) -> Vec<ImportProfileOption> {
    profiles
        .into_iter()
        .map(|(profile_id, harness_kind)| ImportProfileOption {
            profile_id,
            harness_kind,
            sessions: Vec::new(),
            scan: ImportScan::Pending,
        })
        .collect()
}

#[cfg(test)]
mod tests;
