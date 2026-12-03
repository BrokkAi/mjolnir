//! The projected conversation: entries built from the controller's logical
//! session, the render cache and collapse rules behind them, the scrollable
//! viewport, and the rows every surface draws.

mod render;
pub use render::*;

/// The rows a viewport shows, with both the anchor to persist and the concrete
/// position the rows start at.
struct TranscriptViewport {
    rows: Vec<Line<'static>>,
    /// The anchor to store: `Bottom` whenever these rows reach the newest row.
    anchor: TranscriptAnchor,
    /// The entry and row the first visible row came from.
    top: AnchorRow,
}

struct EntryVisual {
    glyph: &'static str,
    label: String,
    header_style: Style,
    body_style: Style,
    rail_style: Style,
}

use std::collections::VecDeque;
use std::collections::{BTreeMap, BTreeSet};
use std::sync::Arc;

use crate::components::{
    ScrollbarDrag, ScrollbarGeometry, ScrollbarPointer, render_marked_scrollbar,
    scrollbar_geometry, scrollbar_mark_row,
};
use crate::theme;
use agent_client_protocol::v1::schema::{ToolCallContent, ToolKind};
pub use mj_client::transcript::TAIL_SEED_ITEMS;
pub(super) use mj_client::transcript::*;
use ratatui::Frame;
use ratatui::buffer::Buffer;
use ratatui::layout::{Position, Rect};
use ratatui::style::{Modifier, Style};
use ratatui::text::{Line, Span};
use ratatui::widgets::{Padding, Paragraph, Widget};

use crate::selection::{ContentPos, SelectionRange, SurfaceFrame, SurfaceId};
use mj_core::state::{MaterializedSession, TranscriptBody, TranscriptItem};

use mj_client::web::BrowserTranscript;
use mj_core::transcript::{ChatEntry, ChatRole, PlanStatus, ToolStatus, TranscriptSource};
#[cfg(test)]
use mj_transcript::transcript::tool_call_presentation;
// The transcript text helpers live in `transcript`, which sits below every
// module that reads a transcript. The chat view keeps naming them here.
pub(super) use mj_transcript::transcript::{materialized_tool_diffstats, tool_status};

use super::ChatState;
use super::rendering::{
    LinkSpan, LogicalLine, RowCopy, TranscriptRenderMode, append_trimmed_ellipsis, display_width,
    markdown_lines, raw_lines, sanitize_terminal_text, truncate_line_to_width, wrap_styled_line,
    wrap_styled_line_for_copy, wrap_styled_line_until,
};

#[derive(Debug, Clone)]
struct CachedEntry {
    fingerprint: u64,
    lines: Vec<Line<'static>>,
    disclosure: Option<RowTrack>,
}

/// The primary transcript scrollbar. Its geometry is rebuilt after every draw.
/// During a drag, frozen row estimates keep newly rendered history from
/// shifting the thumb under the pointer.

#[derive(Debug)]
pub(super) struct TranscriptScrollbarState {
    pointer: ScrollbarDrag,
    metric_width: u16,
    metric_mode: TranscriptRenderMode,
    metric_generation: u64,
    estimates: Vec<usize>,
    /// Text-based row estimates for entries not yet drawn, with the entry
    /// render fingerprint each was made from. Cleared when the width, mode, or tool
    /// layout changes, or when entries move.
    text_estimates: Vec<Option<(u64, usize)>>,
    text_estimate_tools: Option<ToolDisplay>,
    /// The messages the user wrote, in content order. They are rebuilt and
    /// frozen with `estimates`.
    user_messages: Vec<UserMessageRow>,
    /// The user-message marks drawn on the latest geometry.
    marks: Vec<UserMessageMark>,
}

/// A message the user wrote and its estimated first content row.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
struct UserMessageRow {
    entry: usize,
    row: usize,
}

/// A user-message mark on the scrollbar track. A click on it opens `entry`.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
struct UserMessageMark {
    track_row: u16,
    entry: usize,
}

/// Lays out user-message marks on a scrollbar.
///
/// There are no marks when all the content fits, and none under the thumb,
/// because those messages are already on screen. Marks on adjacent or equal
/// track rows merge into one mark for the oldest message of the run, so
/// closely spaced messages cannot fill the track. The thumb ends a run.
fn user_message_marks(
    geometry: ScrollbarGeometry,
    content_length: usize,
    messages: &[UserMessageRow],
) -> Vec<UserMessageMark> {
    let mut marks: Vec<UserMessageMark> = Vec::new();
    if geometry.max_scroll == 0 {
        return marks;
    }
    let thumb = geometry.thumb.y..geometry.thumb.bottom();
    let mut run_end: Option<u16> = None;
    for message in messages {
        let track_row = scrollbar_mark_row(geometry, content_length, message.row);
        if thumb.contains(&track_row) {
            continue;
        }
        let joins_run = run_end.is_some_and(|end| track_row <= end.saturating_add(1));
        run_end = Some(track_row);
        if !joins_run {
            marks.push(UserMessageMark {
                track_row,
                entry: message.entry,
            });
        }
    }
    marks
}

impl Default for TranscriptScrollbarState {
    fn default() -> Self {
        Self {
            pointer: ScrollbarDrag::default(),
            metric_width: 0,
            metric_mode: TranscriptRenderMode::Rich,
            metric_generation: 0,
            estimates: Vec::new(),
            text_estimates: Vec::new(),
            text_estimate_tools: None,
            user_messages: Vec::new(),
            marks: Vec::new(),
        }
    }
}

impl TranscriptScrollbarState {
    fn clear_geometry(&mut self) {
        self.pointer.clear();
        self.marks.clear();
    }

    pub(super) fn clear(&mut self) {
        self.clear_geometry();
        self.metric_width = 0;
        self.metric_generation = 0;
        self.estimates.clear();
        self.text_estimates.clear();
        self.text_estimate_tools = None;
        self.user_messages.clear();
    }
}

/// How the Rich transcript draws tool calls, from Settings › Advanced.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct ToolDisplay {
    pub layout: mj_core::config::ToolOutput,
    /// Output rows each inline call shows.
    pub output_lines: usize,
}

impl ToolDisplay {
    pub fn from_config(advanced: &mj_core::config::AdvancedConfig) -> Self {
        Self {
            layout: advanced.tool_output,
            output_lines: advanced.tool_output_lines,
        }
    }

    /// How an entry this layout leaves on its own draws its call.
    fn view(self) -> ToolView {
        match self.layout {
            mj_core::config::ToolOutput::Grouped => ToolView::Summary,
            mj_core::config::ToolOutput::Inline => ToolView::Inline {
                output_lines: self.output_lines,
            },
        }
    }
}

impl Default for ToolDisplay {
    fn default() -> Self {
        Self::from_config(&mj_core::config::AdvancedConfig::default())
    }
}

#[derive(Debug)]
enum HydratedToolDetail {
    Loading,
    Full(Box<ChatEntry>),
    Unavailable(String),
}

pub(super) type ToolDetailRevision = (i64, Option<u64>);

pub(super) fn entry_tool_detail_revision(entry: &ChatEntry) -> Option<ToolDetailRevision> {
    entry
        .source
        .0
        .as_ref()
        .map(|item| (item.last_changed_at_ms, item.latest_content_event_ordinal))
}

#[derive(Debug)]
pub(super) struct TranscriptRenderCache {
    theme: theme::UiTheme,
    local_day: chrono::NaiveDate,
    /// Whether the rows were drawn with the ASCII symbol set; a change of
    /// set redraws them, like a change of palette.
    ascii: bool,
    width: u16,
    mode: TranscriptRenderMode,
    tools: ToolDisplay,
    entries: Vec<Option<CachedEntry>>,
    collapse: Vec<EntryCollapse>,
    collapse_input_fingerprint: u64,
    expanded_disclosures: BTreeSet<TranscriptDisclosureId>,
    // The active conversation owns these bodies and drops them on a session switch.
    hydrated_tool_details: BTreeMap<String, (ToolDetailRevision, HydratedToolDetail)>,
}

/// A frame-local target for toggling a tool or transcript disclosure. The
/// target is rebuilt with the rows so a click can never address a call that
/// moved after scrolling or wrapping.
#[derive(Debug, Clone, PartialEq, Eq)]
pub(super) struct TranscriptClickTarget {
    pub rect: Rect,
    pub start_seq: u64,
    pub disclosure: Option<TranscriptDisclosureId>,
}

/// Where one transcript frame drew its rows. A link click is resolved against
/// this frame's rows, the same way tool click targets are.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub(super) struct TranscriptLinkFrame {
    inner: Rect,
    top: AnchorRow,
    visible_rows: usize,
}

/// A read-only copy of the projected conversation that can be rendered by
/// surfaces other than the interactive chat view.
#[derive(Debug)]
pub struct TranscriptSnapshot {
    entries: Arc<Vec<ChatEntry>>,
    latest_seq: u64,
    last_compaction_seq: u64,
    render_cache: TranscriptRenderCache,
}

impl TranscriptSnapshot {
    pub fn from_entries(entries: Vec<ChatEntry>) -> Self {
        let latest_seq = entries.last().map_or(0, |entry| entry.seq);
        Self::from_entries_at(entries, latest_seq)
    }

    pub fn from_entries_at(entries: Vec<ChatEntry>, latest_seq: u64) -> Self {
        Self {
            entries: Arc::new(entries),
            latest_seq,
            last_compaction_seq: 0,
            render_cache: TranscriptRenderCache::default(),
        }
    }

    /// Render the controller's durable logical-session projection. Relay
    /// ordinals remain the public cursor: an item's first ordinal is its
    /// stable browser identity, and its update cursor is the latest ordinal
    /// the projection records for it (see `item_update_ordinal`), so a delta
    /// carries the entries that changed rather than the whole window.
    pub fn from_materialized(session: &MaterializedSession) -> Self {
        Self::from_materialized_with_diffstats(session, &BTreeMap::new())
    }

    /// Render a materialized session with exact diffstats computed by the
    /// caller's background projection. Missing entries deliberately fall back
    /// to path-only labels; rendering never performs the expensive diff.
    pub fn from_materialized_with_diffstats(
        session: &MaterializedSession,
        diffstats: &BTreeMap<String, Vec<String>>,
    ) -> Self {
        let entries = materialized_chat_entries_with_diffstats(session, diffstats);
        Self::from_entries_at(entries, session.applied_event_ordinal)
    }

    pub fn has_assistant_messages(&self) -> bool {
        self.entries
            .iter()
            .any(|entry| entry.role == ChatRole::Agent && !entry.text.trim().is_empty())
    }

    /// Reuse conversion of unchanged stored items during background preparation.
    pub fn from_materialized_reusing(
        session: &MaterializedSession,
        diffstats: &BTreeMap<String, Vec<String>>,
        previous: &[ChatEntry],
        previous_diffstats: &BTreeMap<String, Vec<String>>,
    ) -> Self {
        let mut entries = session
            .transcript
            .iter()
            .enumerate()
            .map(|(index, item)| {
                let exact = diffstats.get(&item.stable_id);
                if let Some(entry) = previous.get(index)
                    && (entry.source.is(item) || entry.source.0.as_deref() == Some(item.as_ref()))
                    && exact == previous_diffstats.get(&item.stable_id)
                {
                    let mut entry = entry.clone();
                    entry.seq = item_update_ordinal(item, session.applied_event_ordinal);
                    entry.source = TranscriptSource(Some(item.clone()));
                    entry
                } else {
                    materialized_chat_entry_with_diffstats(
                        item,
                        session.applied_event_ordinal,
                        exact,
                    )
                }
            })
            .collect::<Vec<_>>();
        apply_entry_list_rules(&mut entries, &session.pending_elicitations);
        Self::from_entries_at(entries, session.applied_event_ordinal)
    }

    pub fn converted_entries(&self) -> Arc<Vec<ChatEntry>> {
        Arc::clone(&self.entries)
    }

    #[cfg(test)]
    fn rich_tail(&mut self, width: u16, maximum_lines: usize) -> Vec<Line<'static>> {
        self.rich_tail_scrolled(width, maximum_lines, 0, ToolDisplay::default())
            .0
    }

    /// The last `maximum_lines` non-empty rows, skipping `scroll` rows above the
    /// live tail. Renders only the entries the window touches. Returns the rows
    /// and the scroll actually applied, clamped to the history available.
    pub fn rich_tail_scrolled(
        &mut self,
        width: u16,
        maximum_lines: usize,
        scroll: usize,
        tools: ToolDisplay,
    ) -> (Vec<Line<'static>>, usize) {
        prepare_render_cache(
            &self.entries,
            &mut self.render_cache,
            width,
            TranscriptRenderMode::Rich,
            tools,
            &BTreeSet::new(),
            &BTreeSet::new(),
        );
        let wanted = maximum_lines.saturating_add(scroll);
        let mut collected: VecDeque<Line<'static>> = VecDeque::new();
        'entries: for index in (0..self.entries.len()).rev() {
            let lines = cached_entry_lines(&self.entries, &mut self.render_cache, index);
            for line in lines.iter().rev().filter(|line| !line_is_empty(line)) {
                if collected.len() >= wanted {
                    break 'entries;
                }
                collected.push_front(line.clone());
            }
        }
        let applied = scroll.min(collected.len().saturating_sub(maximum_lines));
        let end = collected.len() - applied;
        let start = end.saturating_sub(maximum_lines);
        (collected.drain(start..end).collect(), applied)
    }

    pub fn browser_transcript(&self, after_seq: Option<u64>) -> BrowserTranscript {
        mj_client::transcript::browser_transcript(
            &self.entries,
            self.latest_seq,
            self.last_compaction_seq,
            after_seq,
        )
    }

    pub fn browser_tail(&self, maximum_lines: usize) -> Vec<String> {
        let mut lines = self
            .browser_transcript(None)
            .entries
            .into_iter()
            .flat_map(|entry| {
                let entry = std::sync::Arc::unwrap_or_clone(entry);
                entry
                    .lines
                    .into_iter()
                    .enumerate()
                    .filter_map(move |(index, line)| {
                        let line = line.trim().to_owned();
                        (!line.is_empty()).then(|| {
                            if index == 0 {
                                format!("{}: {line}", entry.label)
                            } else {
                                line
                            }
                        })
                    })
            })
            .collect::<Vec<_>>();
        let start = lines.len().saturating_sub(maximum_lines);
        lines.drain(..start);
        lines
    }
}

/// Where the transcript viewport is pinned. Anchoring to an entry rather than an
/// absolute row keeps the view stable while the agent appends new rows below,
/// and lets the renderer touch only the entries the viewport covers.
#[derive(Debug, Clone, PartialEq, Eq)]
pub(super) enum TranscriptAnchor {
    /// Follow the newest rows.
    Bottom,
    /// The top visible row is `row` rows into `entry`.
    Row { entry: usize, row: usize },
    /// Keep the saved position until its entry is available, including across
    /// draws or another detach while the history is still loading.
    Restoring(TranscriptPosition),
}

/// A session-local transcript position, retained when its view is replaced.
#[derive(Debug, Clone, PartialEq, Eq, serde::Serialize, serde::Deserialize)]
pub struct TranscriptPosition(SavedTranscriptAnchor);

impl TranscriptPosition {
    /// Start an opening view at a materialized transcript item. Resolution can
    /// wait for the older prefix to finish loading.
    pub fn at_stable_id(stable_id: String) -> Self {
        Self(SavedTranscriptAnchor::Entry {
            start_seq: 0,
            stable_id: Some(stable_id),
            row: 0,
            revealed_through: None,
        })
    }
}

#[derive(Debug, Clone, PartialEq, Eq, serde::Serialize, serde::Deserialize)]
enum SavedTranscriptAnchor {
    Bottom,
    /// Previous builds wrote entry indexes into terminal upgrade handoffs.
    Row {
        entry: usize,
        row: usize,
    },
    /// Durable entry identity, independent of how much history is loaded.
    Entry {
        start_seq: u64,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        stable_id: Option<String>,
        row: usize,
        /// An opening reveal follows new content, but keeps its visible row
        /// when the conversation has not changed since the last draw.
        #[serde(default, skip_serializing_if = "Option::is_none")]
        revealed_through: Option<u64>,
    },
}

/// A concrete transcript position: `row` rendered rows into `entry`.
#[derive(Debug, Clone, Copy, PartialEq, Eq, PartialOrd, Ord)]
pub(super) struct AnchorRow {
    entry: usize,
    row: usize,
}

impl AnchorRow {
    const fn anchor(self) -> TranscriptAnchor {
        TranscriptAnchor::Row {
            entry: self.entry,
            row: self.row,
        }
    }
}

/// Content row the frozen base anchor of a transcript selection sits at.
///
/// Absolute transcript rows would need the rendered row count of every entry
/// above the viewport, and those rows only exist once something renders them.
/// A selection therefore lives in a drag-local row space whose origin is this
/// constant, with enough headroom either side to scroll a long way in both
/// directions without the space going negative.
const SELECTION_BASE_ROW: i64 = 1 << 32;

/// How far past the last visible row a scrolled-back transcript claims to
/// reach. The engine only needs more rows than the viewport is tall to keep a
/// drag's edge auto-scroll armed; the visible band is what clamps the cursor.
const SELECTION_SCROLL_MARGIN_ROWS: usize = 4_096;

/// Rows, or entries, one selection walk may cross before the row space is
/// declared untrustworthy. A drag moves a few rows per frame; anything at this
/// scale is a jump across history the selection cannot describe, and dropping
/// it is cheaper and more honest than rendering the deep past to measure it.
const SELECTION_WALK_BUDGET: usize = 20_000;

/// The row space a transcript selection is measured in.
///
/// While no gesture is running the base is re-pinned to the viewport top every
/// frame. A gesture freezes it, and each later frame reports its own top as
/// the running sum of per-frame deltas — a handful of rows each, all warm in
/// the render cache.
#[derive(Debug, Clone, Copy)]
pub(super) struct TranscriptSelectionSpace {
    /// Viewport top when the base was pinned; content row [`SELECTION_BASE_ROW`].
    base: AnchorRow,
    /// Rows the current viewport top sits below `base`.
    offset_rows: i64,
    /// Viewport top the previous frame registered, to walk the delta from.
    prev_top: AnchorRow,
    /// Row layout the space was pinned against.
    layout: TranscriptRowLayout,
}

/// What the transcript's rendered rows depend on wholesale. Any change moves
/// rows under a frozen selection, so the space is re-pinned and the caller
/// drops the selection instead of copying the wrong text.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
struct TranscriptRowLayout {
    width: u16,
    mode: TranscriptRenderMode,
    generation: u64,
}

/// The content row `offset` rows from the base of a selection's row space.
fn selection_row(offset: i64) -> usize {
    usize::try_from(SELECTION_BASE_ROW.saturating_add(offset)).unwrap_or(0)
}

/// Drop rows invalidated by rendering settings or the local day changing, and
/// size the cache to the current entry count.
fn prepare_render_cache(
    entries: &[ChatEntry],
    cache: &mut TranscriptRenderCache,
    width: u16,
    mode: TranscriptRenderMode,
    tools: ToolDisplay,
    expanded_tool_calls: &BTreeSet<u64>,
    expanded_disclosures: &BTreeSet<TranscriptDisclosureId>,
) {
    let local_day = chrono::Local::now().date_naive();
    let mode_changed = cache.mode != mode || cache.tools != tools;
    let collapse_input_fingerprint = collapse_revision_fingerprint(entries);
    if cache.width != width
        || mode_changed
        || cache.local_day != local_day
        || cache.theme != theme::current()
        || cache.ascii != theme::ascii()
        || cache.expanded_disclosures != *expanded_disclosures
    {
        cache.theme = theme::current();
        cache.local_day = local_day;
        cache.ascii = theme::ascii();
        cache.width = width;
        cache.mode = mode;
        cache.tools = tools;
        cache.entries.clear();
        cache.expanded_disclosures = expanded_disclosures.clone();
    }
    cache.entries.resize(entries.len(), None);
    if !mode_changed
        && cache.collapse.len() == entries.len()
        && cache.collapse_input_fingerprint == collapse_input_fingerprint
    {
        return;
    }
    let collapse = entry_collapse_states(entries, mode, tools.layout, expanded_tool_calls);
    for (index, state) in collapse.iter().enumerate() {
        if cache.collapse.get(index) != Some(state) {
            cache.entries[index] = None;
        }
    }
    cache.collapse = collapse;
    cache.collapse_input_fingerprint = collapse_input_fingerprint;
}

/// Render one collapsed streak in the requested fixed order: newest thought,
/// then one synthetic tool summary.
fn collapsed_streak_lines(
    members: &[ChatEntry],
    width: usize,
    mode: TranscriptRenderMode,
) -> Vec<Line<'static>> {
    collapsed_streak_entries(members)
        .iter()
        .flat_map(|entry| render_transcript_entry(entry, width, mode))
        .collect()
}

/// Rendered rows for one entry, rendering and caching it on first use.
/// `prepare_render_cache` must have run for the current width and mode.
fn cached_entry_lines<'cache>(
    entries: &[ChatEntry],
    cache: &'cache mut TranscriptRenderCache,
    index: usize,
) -> &'cache [Line<'static>] {
    let entry = &entries[index];
    let collapse = cache.collapse[index];
    let stale_summary_fingerprint = match collapse {
        EntryCollapse::Summary { end, fingerprint } => {
            collapse_revision_fingerprint(&entries[index..end]) != fingerprint
        }
        _ => false,
    };
    let fingerprint = entry_render_fingerprint(entry);
    let stale = stale_summary_fingerprint
        || cache.entries[index]
            .as_ref()
            .is_none_or(|cached| cached.fingerprint != fingerprint);
    if stale {
        let width = usize::from(cache.width);
        let disclosure = (cache.mode == TranscriptRenderMode::Rich)
            .then(|| render_disclosure_entry(entry, width, &cache.expanded_disclosures))
            .flatten();
        let (lines, disclosure) = if let Some((lines, track)) = disclosure {
            (lines, Some(track))
        } else {
            (
                {
                    let detail_entry = cache.detail_entry(entry, collapse);
                    let mut rows = match collapse {
                        EntryCollapse::None => render_transcript_entry_with_options(
                            detail_entry,
                            width,
                            cache.mode,
                            cache.tools.view(),
                        ),
                        EntryCollapse::Hidden | EntryCollapse::Omitted => Vec::new(),
                        EntryCollapse::Expanded => {
                            render_transcript_entry_expanded(detail_entry, width)
                        }
                        EntryCollapse::Summary { end, .. } => {
                            collapsed_streak_lines(&entries[index..end], width, cache.mode)
                        }
                    };
                    if !rows.is_empty()
                        && (cache.mode == TranscriptRenderMode::Raw
                            || collapse == EntryCollapse::Expanded)
                    {
                        let notice = match cache.tool_detail(entry) {
                            Some(HydratedToolDetail::Loading) => {
                                Some("Loading tool details…".to_owned())
                            }
                            Some(HydratedToolDetail::Unavailable(reason)) => {
                                Some(format!("Tool details unavailable: {reason}"))
                            }
                            _ => None,
                        };
                        if let Some(notice) = notice {
                            let blank = rows.len() - 1;
                            rows.splice(
                                blank..blank,
                                wrap_styled_line(
                                    Line::styled(
                                        format!(
                                            "  {}",
                                            mj_core::transcript::sanitize_terminal_line(&notice)
                                        ),
                                        theme::muted(),
                                    ),
                                    width,
                                    2,
                                ),
                            );
                        }
                    }
                    rows
                },
                None,
            )
        };
        if let EntryCollapse::Summary { end, .. } = collapse {
            cache.collapse[index] = EntryCollapse::Summary {
                end,
                fingerprint: collapse_revision_fingerprint(&entries[index..end]),
            };
        }
        cache.entries[index] = Some(CachedEntry {
            fingerprint,
            lines,
            disclosure,
        });
    }
    &cache.entries[index]
        .as_ref()
        .expect("the entry was just rendered")
        .lines
}

impl Default for TranscriptRenderCache {
    fn default() -> Self {
        Self {
            theme: theme::current(),
            local_day: chrono::Local::now().date_naive(),
            ascii: theme::ascii(),
            width: 0,
            mode: TranscriptRenderMode::Rich,
            tools: ToolDisplay::default(),
            entries: Vec::new(),
            collapse: Vec::new(),
            collapse_input_fingerprint: 0,
            expanded_disclosures: BTreeSet::new(),
            hydrated_tool_details: BTreeMap::new(),
        }
    }
}

impl TranscriptRenderCache {
    fn tool_detail(&self, entry: &ChatEntry) -> Option<&HydratedToolDetail> {
        if !entry.tool_detail_trimmed {
            return None;
        }
        let revision = entry_tool_detail_revision(entry)?;
        let (cached_revision, state) = self
            .hydrated_tool_details
            .get(entry.stable_id.as_deref()?)?;
        (*cached_revision == revision).then_some(state)
    }

    fn detail_entry<'a>(&'a self, entry: &'a ChatEntry, collapse: EntryCollapse) -> &'a ChatEntry {
        if (self.mode == TranscriptRenderMode::Raw || collapse == EntryCollapse::Expanded)
            && let Some(HydratedToolDetail::Full(full)) = self.tool_detail(entry)
        {
            return full;
        }
        entry
    }

    /// Drops every cached row. The cache is indexed by entry position, so any
    /// change that moves entries between positions has to clear it: a cached
    /// row whose revision happens to match the entry that moved into its slot
    /// would otherwise be served for the wrong entry. Rows are re-rendered
    /// lazily, so only the visible window pays for the refill.
    fn clear(&mut self) {
        self.entries.clear();
        self.collapse.clear();
        self.collapse_input_fingerprint = 0;
    }
}

impl ChatState {
    pub(super) fn reset_tool_details(&mut self) {
        self.tool_detail_generation = self.tool_detail_generation.wrapping_add(1);
        self.pending_tool_detail_requests.clear();
        self.render_cache.hydrated_tool_details.clear();
        self.expanded_tool_calls.clear();
        self.invalidate_render_cache();
    }

    fn queue_tool_detail(&mut self, index: usize, retry: bool) {
        let entry = &self.entries[index];
        if !entry.tool_detail_trimmed {
            return;
        }
        let (Some(stable_id), Some(revision)) =
            (&entry.stable_id, entry_tool_detail_revision(entry))
        else {
            return;
        };
        if self
            .render_cache
            .tool_detail(entry)
            .is_some_and(|state| !retry || !matches!(state, HydratedToolDetail::Unavailable(_)))
        {
            return;
        }
        self.render_cache
            .hydrated_tool_details
            .insert(stable_id.clone(), (revision, HydratedToolDetail::Loading));
        self.pending_tool_detail_requests.push(entry.clone());
        self.invalidate_tool_detail_rows(index);
    }

    pub(super) fn refresh_expanded_tool_details(&mut self) {
        if self.expanded_tool_calls.is_empty() {
            return;
        }
        for index in 0..self.entries.len() {
            if self
                .expanded_tool_calls
                .contains(&self.entries[index].start_seq)
            {
                self.queue_tool_detail(index, false);
            }
        }
    }

    pub(super) fn apply_tool_detail(
        &mut self,
        generation: u64,
        stable_id: String,
        revision: ToolDetailRevision,
        result: Result<Box<ChatEntry>, String>,
    ) {
        if generation != self.tool_detail_generation {
            return;
        }
        let Some(index) = self.entries.iter().position(|entry| {
            entry.stable_id.as_deref() == Some(&stable_id)
                && entry_tool_detail_revision(entry) == Some(revision)
        }) else {
            return;
        };
        if !matches!(
            self.render_cache.tool_detail(&self.entries[index]),
            Some(HydratedToolDetail::Loading)
        ) {
            return;
        }
        let state = match result {
            Ok(full) => HydratedToolDetail::Full(full),
            Err(reason) => HydratedToolDetail::Unavailable(reason),
        };
        self.invalidate_tool_detail_rows(index);
        self.render_cache
            .hydrated_tool_details
            .insert(stable_id, (revision, state));
    }

    fn invalidate_tool_detail_rows(&mut self, index: usize) {
        if let Some(cached) = self.render_cache.entries.get_mut(index) {
            *cached = None;
        }
        self.render_cache_generation = self.render_cache_generation.wrapping_add(1);
    }

    fn queue_visible_raw_tool_details(&mut self, top: AnchorRow, visible_rows: usize) {
        let mut remaining = visible_rows;
        let mut skip = top.row;
        let mut requests = Vec::new();
        for index in top.entry..self.entries.len() {
            if remaining == 0 {
                break;
            }
            let rows = cached_entry_lines(&self.entries, &mut self.render_cache, index);
            let visible = rows.len().saturating_sub(skip);
            if visible > 0 && self.entries[index].tool_detail_trimmed {
                requests.push(index);
            }
            remaining = remaining.saturating_sub(visible);
            skip = 0;
        }
        for index in requests {
            self.queue_tool_detail(index, false);
        }
    }

    /// Where the reader is, independent of the tail-first loading window.
    pub fn transcript_position(&self) -> TranscriptPosition {
        match self.anchor.clone() {
            TranscriptAnchor::Restoring(position) => position,
            TranscriptAnchor::Row { entry, row } => {
                let Some(entry) = self.entries.get(entry) else {
                    return TranscriptPosition(SavedTranscriptAnchor::Bottom);
                };
                TranscriptPosition(SavedTranscriptAnchor::Entry {
                    start_seq: entry.start_seq,
                    stable_id: (entry.role == ChatRole::Message)
                        .then(|| entry.message_id.clone().expect("message identity")),
                    row,
                    revealed_through: self
                        .revealed_anchor
                        .filter(|_| self.rests_on_opening_reveal())
                        .map(|(_, last)| last),
                })
            }
            TranscriptAnchor::Bottom => TranscriptPosition(SavedTranscriptAnchor::Bottom),
        }
    }

    fn transcript_message_entry(&self, stable_id: &str) -> Option<usize> {
        self.entries
            .iter()
            .position(|entry| entry.message_id.as_deref() == Some(stable_id))
    }

    pub fn restore_transcript_position(&mut self, position: TranscriptPosition) {
        // Restoration owns the viewport; a fresh opening reveal would move
        // an explicitly followed tail back to the start of the latest reply.
        self.reveal_latest_agent_on_draw = false;
        self.revealed_anchor = None;
        self.anchor = TranscriptAnchor::Restoring(position);
        self.resolve_transcript_position();
    }

    fn resolve_transcript_position(&mut self) {
        let TranscriptAnchor::Restoring(TranscriptPosition(position)) = self.anchor.clone() else {
            return;
        };
        let anchor = match &position {
            SavedTranscriptAnchor::Bottom => Some(TranscriptAnchor::Bottom),
            SavedTranscriptAnchor::Row { entry, row } => entry
                .checked_sub(self.unconverted_prefix)
                .filter(|entry| *entry < self.entries.len())
                .map(|entry| TranscriptAnchor::Row { entry, row: *row }),
            SavedTranscriptAnchor::Entry {
                start_seq,
                stable_id,
                row,
                ..
            } => match stable_id {
                Some(id) => self.transcript_message_entry(id),
                None => self
                    .entries
                    .iter()
                    .position(|entry| entry.start_seq == *start_seq),
            }
            .map(|entry| TranscriptAnchor::Row { entry, row: *row }),
        };
        if let Some(anchor) = anchor {
            self.anchor = anchor;
            if let SavedTranscriptAnchor::Entry {
                start_seq,
                revealed_through: Some(last),
                ..
            } = position
            {
                self.revealed_anchor = Some((start_seq, last));
            }
        } else if self.unconverted_prefix == 0 && !self.transcript_loading {
            // The complete projection no longer contains the saved entry.
            self.anchor = TranscriptAnchor::Bottom;
        }
    }

    pub(super) fn cancel_transcript_position_restore(&mut self) {
        if matches!(self.anchor, TranscriptAnchor::Restoring(_)) {
            self.anchor = TranscriptAnchor::Bottom;
        }
    }

    pub(super) fn cancel_transcript_scrollbar_pointer(&mut self) {
        self.transcript_scrollbar.pointer.cancel_pointer();
    }

    /// Whether the host must keep routing left-button motion to this chat.
    /// The pointer may leave the pane while a thumb is held.
    pub fn transcript_scrollbar_dragging(&self) -> bool {
        self.transcript_scrollbar.pointer.is_dragging() && !self.transcript_scrollbar_covered()
    }

    fn transcript_scrollbar_covered(&self) -> bool {
        self.elicitation.is_none() && self.config_picker_active()
    }

    /// Handles the primary transcript's one-cell scrollbar. A drag is kept
    /// alive outside the transcript rectangle; the dashboard uses
    /// [`Self::transcript_scrollbar_dragging`] to route those events here.
    pub(super) fn handle_transcript_scrollbar_mouse(
        &mut self,
        mouse: crossterm::event::MouseEvent,
    ) -> bool {
        if self.transcript_scrollbar_covered() {
            let was_dragging = self.transcript_scrollbar.pointer.is_dragging();
            self.transcript_scrollbar.clear_geometry();
            return was_dragging;
        }
        if let Some(entry) = self.transcript_scrollbar_mark_at(mouse) {
            self.set_anchor(TranscriptAnchor::Row { entry, row: 0 });
            return true;
        }
        match self.transcript_scrollbar.pointer.handle_mouse(mouse) {
            ScrollbarPointer::Ignored => false,
            ScrollbarPointer::Consumed => true,
            ScrollbarPointer::ScrollTo(target) => {
                self.set_transcript_scrollbar_target(target);
                true
            }
        }
    }

    /// The message a left click on a user-message mark opens. A click starts
    /// no drag, so a held mark does not seek the track.
    fn transcript_scrollbar_mark_at(&self, mouse: crossterm::event::MouseEvent) -> Option<usize> {
        let state = &self.transcript_scrollbar;
        if state.pointer.is_dragging()
            || mouse.kind
                != crossterm::event::MouseEventKind::Down(crossterm::event::MouseButton::Left)
        {
            return None;
        }
        let geometry = state.pointer.geometry()?;
        if mouse.column != geometry.track.x {
            return None;
        }
        state
            .marks
            .iter()
            .find(|mark| mark.track_row == mouse.row)
            .map(|mark| mark.entry)
    }

    fn set_transcript_scrollbar_target(&mut self, target_scroll: usize) {
        let Some(geometry) = self.transcript_scrollbar.pointer.geometry() else {
            return;
        };
        if target_scroll >= geometry.max_scroll {
            self.set_anchor(TranscriptAnchor::Bottom);
            return;
        }
        if self.entries.is_empty() {
            self.set_anchor(TranscriptAnchor::Bottom);
            return;
        }
        let mut remaining = target_scroll;
        for entry in 0..self.transcript_scrollbar.estimates.len() {
            let estimated = self.transcript_scrollbar.estimates[entry];
            if remaining < estimated {
                let actual = self.entry_rows(entry);
                self.set_anchor(TranscriptAnchor::Row {
                    entry,
                    row: remaining.saturating_mul(actual) / estimated,
                });
                return;
            }
            remaining = remaining.saturating_sub(estimated);
        }
        self.set_anchor(TranscriptAnchor::Bottom);
    }

    fn prepare_transcript_scrollbar_metrics(&mut self, width: u16) {
        let state = &mut self.transcript_scrollbar;
        let key_changed = state.metric_width != width
            || state.metric_mode != self.render_mode
            || state.metric_generation != self.render_cache_generation;
        if key_changed {
            state.clear_geometry();
        }
        if state.pointer.is_dragging() {
            // Newly rendered entries must not move the thumb under a held pointer.
            return;
        }
        if key_changed || state.text_estimate_tools != Some(self.tool_display) {
            state.text_estimates.clear();
            state.text_estimate_tools = Some(self.tool_display);
        }
        state.metric_width = width;
        state.metric_mode = self.render_mode;
        state.metric_generation = self.render_cache_generation;
        state.text_estimates.resize(self.entries.len(), None);
        state.estimates.clear();
        let tool_view = self.tool_display.view();
        for (index, entry) in self.entries.iter().enumerate() {
            let rows = if matches!(
                self.render_cache.collapse[index],
                EntryCollapse::Hidden | EntryCollapse::Omitted
            ) {
                0
            } else if let Some(cached) = self
                .render_cache
                .entries
                .get(index)
                .and_then(Option::as_ref)
                .filter(|cached| cached.fingerprint == entry_render_fingerprint(entry))
            {
                cached.lines.len()
            } else {
                match state.text_estimates[index] {
                    Some((fingerprint, rows)) if fingerprint == entry_render_fingerprint(entry) => {
                        rows
                    }
                    _ => {
                        let rows = estimated_entry_rows(
                            entry,
                            usize::from(width),
                            self.render_mode,
                            tool_view,
                        );
                        state.text_estimates[index] = Some((entry_render_fingerprint(entry), rows));
                        rows
                    }
                }
            };
            state.estimates.push(rows);
        }
        let mut row = 0usize;
        state.user_messages.clear();
        for (entry, (chat_entry, estimate)) in self.entries.iter().zip(&state.estimates).enumerate()
        {
            if *estimate > 0 && chat_entry.is_user_authored() {
                state.user_messages.push(UserMessageRow { entry, row });
            }
            row = row.saturating_add(*estimate);
        }
    }

    fn transcript_scrollbar_offset(&self, top: AnchorRow, anchor: TranscriptAnchor) -> usize {
        if anchor == TranscriptAnchor::Bottom {
            return usize::MAX;
        }
        let estimated = self
            .transcript_scrollbar
            .estimates
            .get(top.entry)
            .copied()
            .unwrap_or(0);
        let actual = self
            .render_cache
            .entries
            .get(top.entry)
            .and_then(Option::as_ref)
            .map_or(estimated, |cached| cached.lines.len());
        self.transcript_scrollbar
            .estimates
            .iter()
            .take(top.entry)
            .sum::<usize>()
            .saturating_add(top.row.saturating_mul(estimated) / actual.max(1))
    }

    fn update_transcript_scrollbar(
        &mut self,
        track: Rect,
        width: u16,
        viewport_rows: usize,
        top: AnchorRow,
        anchor: TranscriptAnchor,
    ) -> Option<ScrollbarGeometry> {
        if track.width == 0 || track.height == 0 || self.transcript_scrollbar_covered() {
            self.transcript_scrollbar.clear_geometry();
            return None;
        }
        if self
            .transcript_scrollbar
            .pointer
            .geometry()
            .map(|geometry| geometry.track)
            != Some(track)
        {
            self.transcript_scrollbar.pointer.set_geometry(None);
        }
        self.prepare_transcript_scrollbar_metrics(width);
        let viewport_rows = viewport_rows.max(1);
        let total_rows = self
            .transcript_scrollbar
            .estimates
            .iter()
            .sum::<usize>()
            .max(viewport_rows);
        let max_scroll = total_rows.saturating_sub(viewport_rows);
        let raw_scroll = self.transcript_scrollbar_offset(top, anchor);
        let scroll = if raw_scroll == usize::MAX {
            max_scroll
        } else {
            raw_scroll.min(max_scroll)
        };
        let geometry = scrollbar_geometry(track, total_rows, scroll, viewport_rows)?;
        let state = &mut self.transcript_scrollbar;
        state.pointer.set_geometry(Some(geometry));
        state.marks = user_message_marks(geometry, total_rows, &state.user_messages);
        Some(geometry)
    }

    pub fn transcript_snapshot(&self) -> TranscriptSnapshot {
        TranscriptSnapshot {
            entries: Arc::new(self.entries.clone()),
            latest_seq: self.latest_seq,
            last_compaction_seq: self.last_compaction_seq,
            render_cache: TranscriptRenderCache::default(),
        }
    }

    /// Drops the cached rows, for a change that moved entries between
    /// positions rather than editing one in place.
    pub(super) fn invalidate_render_cache(&mut self) {
        self.render_cache.clear();
        self.render_cache_generation = self.render_cache_generation.wrapping_add(1);
    }

    /// How many leading transcript items this view has not converted yet. Zero
    /// once the conversation is complete, which is the normal case.
    pub(super) fn unconverted_prefix(&self) -> usize {
        self.unconverted_prefix
    }

    /// Puts the history built off the event loop in front of the tail this view
    /// opened with. Reports whether the prefix still fits: the transcript can
    /// be rewritten by compaction while the conversion runs, and a prefix that
    /// no longer meets the tail is refused rather than spliced into the wrong
    /// place.
    ///
    /// Fitting is an identity question, not a counting one. A rewrite that
    /// leaves the transcript at or above the pending prefix's length keeps
    /// every count valid, so the seam decides: the prefix's last entry has to
    /// be the projection item that still sits immediately in front of the
    /// tail. Anything else is history the projection has replaced.
    pub(super) fn splice_transcript_prefix(&mut self, mut prefix: Vec<ChatEntry>) -> bool {
        if self.unconverted_prefix == 0 || prefix.len() != self.unconverted_prefix {
            return false;
        }
        let meets_the_tail = match (prefix.last(), self.prefix_seam.as_ref()) {
            // Pointer identity settles the common case; the field comparison
            // covers items a restore from the canonical log rebuilt with equal
            // content.
            (Some(last), Some(seam)) => {
                last.source.is(seam) || entry_matches_transcript_item(last, seam)
            }
            _ => false,
        };
        if !meets_the_tail {
            return false;
        }
        // The prefix was converted against the frontier the view opened at, so
        // its update cursors are restamped against the current one.
        for entry in &mut prefix {
            entry.seq = match &entry.source.0 {
                Some(item) => item_update_ordinal(item, self.latest_seq),
                None => self.latest_seq.max(entry.start_seq),
            };
        }
        let shift = prefix.len();
        let tail = std::mem::replace(&mut self.entries, prefix);
        self.entries.extend(tail);
        apply_entry_list_rules(&mut self.entries, &self.pending_elicitations);
        self.unconverted_prefix = 0;
        self.prefix_seam = None;
        if let TranscriptAnchor::Row { entry, row } = self.anchor {
            self.anchor = TranscriptAnchor::Row {
                entry: entry.saturating_add(shift),
                row,
            };
        }
        if self.has_inline_submissions() {
            self.sync_inline_submissions();
        }
        self.invalidate_render_cache();
        true
    }

    /// Whether the view still rests where the opening reveal put it, which
    /// the reader did not choose: no scroll has moved it since.
    pub(super) fn rests_on_opening_reveal(&self) -> bool {
        self.revealed_anchor.is_some_and(|(revealed, _)| {
            matches!(
                self.anchor,
                TranscriptAnchor::Row { entry, row: 0 }
                    if self.entries.get(entry).map(|entry| entry.start_seq) == Some(revealed)
            )
        })
    }

    fn viewport(&mut self, width: u16, height: usize) -> TranscriptViewport {
        self.resolve_transcript_position();
        if matches!(self.anchor, TranscriptAnchor::Restoring(_)) {
            return TranscriptViewport {
                rows: vec![empty_transcript_row(true)],
                anchor: self.anchor.clone(),
                top: AnchorRow { entry: 0, row: 0 },
            };
        }
        let trailing = self.trailing_entries();
        self.prepare_entry_rows_at_width(width);
        let top = AnchorRow { entry: 0, row: 0 };
        if self.entries.is_empty() && trailing.is_empty() {
            return TranscriptViewport {
                rows: vec![empty_transcript_row(self.transcript_loading)],
                anchor: TranscriptAnchor::Bottom,
                top,
            };
        }
        // The opening reveal parks the view on the latest reply, but the
        // reader did not scroll there. Once something newer arrives, follow
        // the tail again. Explicit reader navigation clears this intent
        // immediately, even when it selects the same row.
        if let Some((_, last)) = self.revealed_anchor {
            if !self.rests_on_opening_reveal() {
                self.revealed_anchor = None;
            } else if self.entries.last().map(|entry| entry.start_seq) != Some(last) {
                self.anchor = TranscriptAnchor::Bottom;
                self.revealed_anchor = None;
            }
        }
        if self.reveal_latest_agent_on_draw
            && self.unconverted_prefix == 0
            && self.anchor == TranscriptAnchor::Bottom
        {
            self.reveal_latest_agent_on_draw = false;
            let tail = self.tail_viewport(height);
            let latest_agent = self
                .entries
                .iter()
                .rposition(|entry| entry.role == ChatRole::Agent && !entry.text.trim().is_empty());
            let agent_is_above_tail = latest_agent.is_some_and(|agent| {
                agent < tail.top.entry || agent == tail.top.entry && tail.top.row > 0
            });
            if let Some(entry) = latest_agent.filter(|_| agent_is_above_tail) {
                self.anchor = TranscriptAnchor::Row { entry, row: 0 };
                self.revealed_anchor = self
                    .entries
                    .last()
                    .map(|last| (self.entries[entry].start_seq, last.start_seq));
            } else {
                return tail;
            }
        }
        if let TranscriptAnchor::Row { entry, row } = self.anchor
            && entry < self.entries.len()
        {
            let mut rows = Vec::with_capacity(height);
            let mut skip = row;
            for index in entry..self.entries.len() {
                let lines = cached_entry_lines(&self.entries, &mut self.render_cache, index);
                for line in lines.iter().skip(skip) {
                    if rows.len() == height {
                        break;
                    }
                    rows.push(line.clone());
                }
                skip = 0;
                if rows.len() == height {
                    break;
                }
            }
            for entry in &trailing {
                for line in self.render_trailing_entry(entry, usize::from(width)) {
                    if rows.len() == height {
                        break;
                    }
                    rows.push(line);
                }
            }
            // Anchors inside the final screenful cannot fill the viewport; those
            // views already reach the newest row, so follow the tail instead of
            // painting a short page.
            if rows.len() == height {
                let top = AnchorRow { entry, row };
                return TranscriptViewport {
                    rows,
                    anchor: top.anchor(),
                    top,
                };
            }
        }
        self.tail_viewport(height)
    }

    /// The last `height` rows, walking backwards from the newest entry. These
    /// rows always reach the newest row, so the anchor to store is `Bottom`.
    fn tail_viewport(&mut self, height: usize) -> TranscriptViewport {
        let mut rows: VecDeque<Line<'static>> = VecDeque::with_capacity(height);
        let mut top = AnchorRow { entry: 0, row: 0 };
        if height == 0 {
            return TranscriptViewport {
                rows: rows.into(),
                anchor: TranscriptAnchor::Bottom,
                top,
            };
        }
        let trailing = self
            .trailing_entries()
            .iter()
            .flat_map(|entry| {
                self.render_trailing_entry(entry, usize::from(self.render_cache.width))
            })
            .collect::<Vec<_>>();
        let start = trailing.len().saturating_sub(height);
        for line in trailing[start..].iter().rev() {
            rows.push_front(line.clone());
        }
        for index in (0..self.entries.len()).rev() {
            if rows.len() >= height {
                break;
            }
            let lines = cached_entry_lines(&self.entries, &mut self.render_cache, index);
            let take = height.saturating_sub(rows.len());
            let start = lines.len().saturating_sub(take);
            for line in lines[start..].iter().rev() {
                rows.push_front(line.clone());
            }
            top = AnchorRow {
                entry: index,
                row: start,
            };
            if rows.len() >= height {
                break;
            }
        }
        TranscriptViewport {
            rows: rows.into(),
            anchor: TranscriptAnchor::Bottom,
            top,
        }
    }

    fn render_trailing_entry(&self, entry: &ChatEntry, width: usize) -> Vec<Line<'static>> {
        let mut rows = render_transcript_entry(entry, width, self.render_mode);
        if let Some(status) = self.submission_status(entry) {
            rows.extend(wrap_styled_line(
                Line::from(Span::styled(
                    format!("  {}", mj_core::transcript::sanitize_terminal_line(status)),
                    theme::muted(),
                )),
                width,
                2,
            ));
        }
        rows
    }

    /// Local activity, submissions, and unpublished notices survive rebuilds
    /// of the authoritative projection and yield when their durable rows arrive.
    fn trailing_entries(&self) -> Vec<ChatEntry> {
        let mut rows = Vec::from_iter(self.active_terminal_fallback());
        rows.extend(self.submission_entries());
        rows.extend(self.notice_entries());
        rows
    }

    /// A live, non-durable tool card for ACP terminals whose agent omitted the
    /// matching tool-call update. It disappears on exit and yields immediately
    /// when a real transcript tool claims an active terminal.
    pub(super) fn active_terminal_fallback(&self) -> Option<ChatEntry> {
        let mut unclaimed = self
            .active_agent_terminals
            .iter()
            .filter(|terminal| {
                self.claimed_agent_terminals
                    .get(&terminal.terminal_id)
                    .is_none_or(|claimed_at_ms| *claimed_at_ms < terminal.started_at_ms)
            })
            .collect::<Vec<_>>();
        unclaimed.sort_by_key(|terminal| terminal.started_at_ms);
        let oldest = unclaimed.first()?;
        let elapsed = mj_client::usage_format::format_turn_clock(
            mj_core::clock::epoch_seconds(),
            u64::try_from(oldest.started_at_ms / 1_000).ok(),
        );
        let command = compact_terminal_command(&oldest.command);
        let text = if unclaimed.len() == 1 {
            format!("{command}\nRunning · {elapsed}")
        } else {
            format!(
                "{} shell commands active\nOldest: {command}\nRunning · {elapsed}",
                unclaimed.len()
            )
        };
        Some(ChatEntry::tool(
            self.latest_seq,
            text,
            None,
            ToolStatus::Running,
        ))
    }

    /// Bring the row cache in line with the current entries before a scroll
    /// traversal. A collapsed run can cross hundreds of entries, so doing the
    /// whole collapse pass again for every zero-row member would be quadratic.
    fn prepare_entry_rows(&mut self) {
        self.prepare_entry_rows_at_width(self.render_cache.width);
    }

    pub(super) fn transcript_day_changed(&self) -> bool {
        self.render_cache.width != 0
            && self.render_cache.local_day != chrono::Local::now().date_naive()
    }

    fn prepare_entry_rows_at_width(&mut self, width: u16) {
        let previous_day = self.render_cache.local_day;
        prepare_render_cache(
            &self.entries,
            &mut self.render_cache,
            width,
            self.render_mode,
            self.tool_display,
            &self.expanded_tool_calls,
            &self.expanded_disclosures,
        );
        if self.render_cache.local_day != previous_day {
            self.render_cache_generation = self.render_cache_generation.wrapping_add(1);
        }
    }

    /// Rendered row count for one entry after [`Self::prepare_entry_rows`].
    fn entry_rows(&mut self, index: usize) -> usize {
        cached_entry_lines(&self.entries, &mut self.render_cache, index).len()
    }

    /// The anchor the current view is showing, resolving `Bottom` into the
    /// concrete entry and row at the top of the viewport. `None` before the
    /// first draw, when no width is known to wrap against.
    fn resolved_anchor(&mut self) -> Option<TranscriptAnchor> {
        // An empty transcript has no rows to anchor to, and its render cache
        // has no entry to read.
        if self.render_cache.width == 0 || self.entries.is_empty() {
            return None;
        }
        Some(match self.anchor {
            TranscriptAnchor::Restoring(_) => return None,
            TranscriptAnchor::Row { entry, row } if entry < self.entries.len() => {
                TranscriptAnchor::Row { entry, row }
            }
            _ => self
                .tail_viewport(self.last_viewport_height.max(1))
                .top
                .anchor(),
        })
    }

    /// Moves the view to the previous or next message the user wrote, so that
    /// message starts at the top. Prompts Hel generated and entries the Rich
    /// mode hides are skipped. Past the newest message the view follows the
    /// tail again; before the oldest it stays where it is.
    pub(super) fn jump_to_user_message(&mut self, forward: bool) -> bool {
        let before = self.anchor.clone();
        let Some(TranscriptAnchor::Row { entry, row }) = self.resolved_anchor() else {
            return false;
        };
        self.prepare_entry_rows();
        let is_stop = |index: usize| {
            self.entries[index].is_user_authored()
                && !matches!(
                    self.render_cache.collapse.get(index),
                    Some(EntryCollapse::Hidden | EntryCollapse::Omitted)
                )
        };
        let target = if forward {
            (entry + 1..self.entries.len()).find(|index| is_stop(*index))
        } else {
            // A message scrolled partly off the top is the first stop back.
            let limit = if row > 0 { entry + 1 } else { entry };
            (0..limit).rev().find(|index| is_stop(*index))
        };
        let anchor = match target {
            Some(entry) => TranscriptAnchor::Row { entry, row: 0 },
            None if forward => TranscriptAnchor::Bottom,
            None => before.clone(),
        };
        self.set_anchor(anchor);
        self.anchor != before
    }

    pub(super) fn scroll_history_up(&mut self, rows: usize) -> bool {
        let before = self.anchor.clone();
        let Some(TranscriptAnchor::Row { mut entry, mut row }) = self.resolved_anchor() else {
            // Either no draw has happened yet, or the transcript is shorter than
            // the viewport and has nothing above it.
            return false;
        };
        self.prepare_entry_rows();
        let mut remaining = rows;
        while remaining > 0 {
            if row > 0 {
                let step = remaining.min(row);
                row -= step;
                remaining -= step;
            } else if entry > 0 {
                entry -= 1;
                row = self.entry_rows(entry);
            } else {
                break;
            }
        }
        self.set_anchor(TranscriptAnchor::Row { entry, row });
        self.anchor != before
    }

    pub(super) fn scroll_history_down(&mut self, rows: usize) -> bool {
        let before = self.anchor.clone();
        let Some(TranscriptAnchor::Row { mut entry, mut row }) = self.resolved_anchor() else {
            return false;
        };
        self.prepare_entry_rows();
        let mut remaining = rows;
        while remaining > 0 {
            let entry_rows = self.entry_rows(entry);
            if entry_rows == 0 || row >= entry_rows {
                // Rich rendering collapses a tool run into one summary entry
                // and gives its other entries zero rows. They are not scroll
                // distance: upward traversal already skips them, and charging
                // for them here can strand the viewport in a long tool run.
                if entry + 1 >= self.entries.len() {
                    self.set_anchor(TranscriptAnchor::Bottom);
                    let changed = self.anchor != before;
                    return changed;
                }
                entry += 1;
                row = 0;
                continue;
            }
            let below = entry_rows - row - 1;
            if below >= remaining {
                row += remaining;
                break;
            }
            if entry + 1 >= self.entries.len() {
                self.set_anchor(TranscriptAnchor::Bottom);
                let changed = self.anchor != before;
                return changed;
            }
            remaining -= below + 1;
            entry += 1;
            row = 0;
        }
        let anchor = AnchorRow { entry, row };
        // A scroll step can land exactly on the first row of the final
        // screenful. That page fills the viewport, but it is still the live
        // tail and must resume following new output. Resolve this on input so
        // ordinary render frames do not have to scan the tail twice.
        let anchor = if self.tail_viewport(self.last_viewport_height.max(1)).top == anchor {
            TranscriptAnchor::Bottom
        } else {
            anchor.anchor()
        };
        self.set_anchor(anchor);
        self.anchor != before
    }

    /// What the current rendered rows depend on wholesale.
    fn transcript_row_layout(&self) -> TranscriptRowLayout {
        TranscriptRowLayout {
            width: self.render_cache.width,
            mode: self.render_mode,
            generation: self.render_cache_generation,
        }
    }

    /// Registers the transcript's selectable surface for this frame.
    ///
    /// `gesture_active` says whether the engine still owns a transcript
    /// selection. While it does the base anchor stays frozen and this frame's
    /// top is reported as an offset walked from the previous frame's; when it
    /// does not, the base is re-pinned here so the next gesture starts from a
    /// space that matches the screen.
    fn register_transcript_surface(
        &mut self,
        inner: Rect,
        top: AnchorRow,
        visible_rows: usize,
        at_tail: bool,
        gesture_active: bool,
    ) {
        let layout = self.transcript_row_layout();
        let frozen = self.transcript_selection.filter(|space| {
            gesture_active && space.layout == layout && space.base.entry < self.entries.len()
        });
        if gesture_active && frozen.is_none() && self.transcript_selection.is_some() {
            self.transcript_selection_invalid = true;
        }
        let top_row = match frozen {
            Some(mut space) => match self.rows_between(space.prev_top, top) {
                Some(delta) => {
                    space.offset_rows = space.offset_rows.saturating_add(delta);
                    space.prev_top = top;
                    self.transcript_selection = Some(space);
                    selection_row(space.offset_rows)
                }
                None => {
                    self.transcript_selection_invalid = true;
                    self.pin_transcript_selection(top, layout)
                }
            },
            None => self.pin_transcript_selection(top, layout),
        };
        // A viewport that reaches the newest row reports its exact end, so a
        // drag held below it stops extending; anything above the tail claims
        // room beyond the screen, which is what keeps auto-scroll armed.
        let total_rows = if at_tail {
            top_row.saturating_add(visible_rows)
        } else {
            top_row
                .saturating_add(visible_rows)
                .saturating_add(SELECTION_SCROLL_MARGIN_ROWS)
        };
        self.frame_surfaces.push(SurfaceFrame::scrollable(
            SurfaceId::Transcript,
            inner,
            top_row,
            total_rows,
        ));
    }

    /// Rebuild frame-local expansion targets from the same cached rows that
    /// were just painted. Keeping these targets transient avoids stale
    /// coordinates after wrapping, scrolling, or a collapse change.
    pub(super) fn rebuild_transcript_click_targets(
        &mut self,
        inner: Rect,
        top: AnchorRow,
        visible_rows: usize,
    ) {
        self.transcript_click_targets.clear();
        if visible_rows == 0 || inner.width == 0 || top.entry >= self.entries.len() {
            return;
        }
        if self.render_mode == TranscriptRenderMode::Raw {
            return;
        }

        let width = usize::from(inner.width);
        let mut screen_offset = 0usize;
        let mut skip = top.row;
        let entries = &self.entries;
        let cache = &mut self.render_cache;
        let targets = &mut self.transcript_click_targets;
        for index in top.entry..entries.len() {
            if screen_offset >= visible_rows {
                break;
            }
            let collapse = cache.collapse[index];
            cached_entry_lines(entries, cache, index);
            let cached = cache.entries[index].as_ref().expect("entry was rendered");
            let lines = &cached.lines;
            let entry_start = screen_offset;
            let visible_line_count = lines
                .len()
                .saturating_sub(skip)
                .min(visible_rows.saturating_sub(screen_offset));
            if visible_line_count == 0 {
                skip = 0;
                continue;
            }
            if let Some(disclosure) = &cached.disclosure {
                for (rows, event) in &disclosure.disclosures {
                    let start = rows.start.max(skip);
                    let end = rows.end.min(skip + visible_line_count);
                    if start >= end {
                        continue;
                    }
                    targets.push(TranscriptClickTarget {
                        rect: Rect::new(
                            inner.x,
                            inner.y + (entry_start + start - skip) as u16,
                            inner.width,
                            (end - start) as u16,
                        ),
                        start_seq: entries[index].start_seq,
                        disclosure: Some(event.clone()),
                    });
                }
            } else {
                match collapse {
                    EntryCollapse::Expanded => {
                        add_whole_tool_rows(
                            targets,
                            inner,
                            entry_start,
                            skip,
                            lines,
                            entries[index].start_seq,
                        );
                    }
                    EntryCollapse::None
                        if entries[index].role == ChatRole::Tool
                            || entries[index].tool_detail_trimmed =>
                    {
                        add_whole_tool_rows(
                            targets,
                            inner,
                            entry_start,
                            skip,
                            lines,
                            entries[index].start_seq,
                        );
                    }
                    EntryCollapse::Summary { end, .. } => {
                        add_summary_tool_rows(
                            targets,
                            inner,
                            entry_start,
                            skip,
                            width,
                            &entries[index..end],
                            lines,
                        );
                    }
                    _ => {}
                }
            }
            screen_offset = screen_offset.saturating_add(visible_line_count);
            skip = 0;
        }
    }

    /// Remembers where this frame drew the transcript, for [`Self::transcript_link_at`].
    pub(super) fn record_transcript_link_frame(
        &mut self,
        inner: Rect,
        top: AnchorRow,
        visible_rows: usize,
    ) {
        self.transcript_link_frame = Some(TranscriptLinkFrame {
            inner,
            top,
            visible_rows,
        });
    }

    /// The destination of the link drawn at a screen cell of the last
    /// transcript frame. Only the clicked entry is rendered again, with link
    /// tracking, so ordinary frames pay nothing for links.
    pub(super) fn transcript_link_at(&mut self, column: u16, row: u16) -> Option<String> {
        let frame = self.transcript_link_frame?;
        if !frame.inner.contains(Position::new(column, row)) {
            return None;
        }
        let target = usize::from(row - frame.inner.y);
        if target >= frame.visible_rows {
            return None;
        }
        let column = usize::from(column - frame.inner.x);
        let mut screen_offset = 0usize;
        let mut skip = frame.top.row;
        for index in frame.top.entry..self.entries.len() {
            let collapse = *self.render_cache.collapse.get(index)?;
            let rows = cached_entry_lines(&self.entries, &mut self.render_cache, index).len();
            let visible = rows.saturating_sub(skip);
            if target < screen_offset + visible {
                let entry_row = skip + (target - screen_offset);
                if let Some(disclosure) = self.render_cache.entries[index]
                    .as_ref()
                    .and_then(|cached| cached.disclosure.as_ref())
                {
                    return disclosure
                        .links
                        .iter()
                        .find(|link| {
                            link.row == entry_row && (link.start..link.end).contains(&column)
                        })
                        .map(|link| link.url.clone());
                }
                // The view `cached_entry_lines` drew the entry with.
                let (mode, tool) = match collapse {
                    EntryCollapse::None => (self.render_cache.mode, self.render_cache.tools.view()),
                    EntryCollapse::Expanded => (TranscriptRenderMode::Rich, ToolView::Expanded),
                    // A collapsed streak draws a summary, not entry text.
                    _ => return None,
                };
                return track_transcript_entry(
                    self.render_cache
                        .detail_entry(&self.entries[index], collapse),
                    usize::from(self.render_cache.width),
                    mode,
                    tool,
                )
                .links
                .into_iter()
                .find(|link| link.row == entry_row && (link.start..link.end).contains(&column))
                .map(|link| link.url);
            }
            screen_offset += visible;
            skip = 0;
        }
        None
    }

    /// Toggle a tool or transcript disclosure at a frame-local screen coordinate.
    /// The selection router calls this only for a synthetic click, so ordinary
    /// mouse-down events remain owned by drag selection.
    pub(super) fn toggle_transcript_at(&mut self, column: u16, row: u16) -> bool {
        let Some(target) = self
            .transcript_click_targets
            .iter()
            .find(|target| target.rect.contains(Position::new(column, row)))
            .cloned()
        else {
            return false;
        };
        if let Some(key) = &target.disclosure {
            if !self.expanded_disclosures.insert(key.clone()) {
                self.expanded_disclosures.remove(key);
                // A body click can collapse the event containing the viewport
                // top. Keep its header visible instead of skipping later text.
                if let TranscriptAnchor::Row { entry, row } = self.anchor
                    && let Some((rows, _)) = self
                        .render_cache
                        .entries
                        .get(entry)
                        .and_then(Option::as_ref)
                        .and_then(|cached| cached.disclosure.as_ref())
                        .and_then(|disclosure| {
                            disclosure.disclosures.iter().find(|(_, id)| id == key)
                        })
                    && rows.contains(&row)
                {
                    self.anchor = TranscriptAnchor::Row {
                        entry,
                        row: rows.start,
                    };
                }
            }
        } else if !self.expanded_tool_calls.insert(target.start_seq) {
            self.expanded_tool_calls.remove(&target.start_seq);
        } else if let Some(index) = self.entries.iter().position(|entry| {
            entry.start_seq == target.start_seq
                && (entry.role == ChatRole::Tool || entry.tool_detail_trimmed)
        }) {
            self.queue_tool_detail(index, true);
        }

        // A tool toggle can replace its whole layout; reset an anchor inside
        // that tool to its header.
        if target.disclosure.is_none()
            && let TranscriptAnchor::Row { entry, .. } = self.anchor
            && self
                .entries
                .get(entry)
                .is_some_and(|entry| entry.start_seq == target.start_seq)
            && let Some(entry) = self
                .entries
                .iter()
                .position(|entry| entry.start_seq == target.start_seq)
        {
            self.anchor = TranscriptAnchor::Row { entry, row: 0 };
        }
        self.invalidate_render_cache();
        self.transcript_selection = None;
        self.transcript_selection_invalid = true;
        self.transcript_click_targets.clear();
        true
    }

    /// Restarts the row space at the viewport top, and reports the content row
    /// that top now sits at.
    fn pin_transcript_selection(&mut self, top: AnchorRow, layout: TranscriptRowLayout) -> usize {
        self.transcript_selection = Some(TranscriptSelectionSpace {
            base: top,
            offset_rows: 0,
            prev_top: top,
            layout,
        });
        selection_row(0)
    }

    /// Whether the transcript's selection row space stopped describing the
    /// rows on screen since the last call, so the caller drops the selection.
    pub fn transcript_selection_invalidated(&mut self) -> bool {
        std::mem::take(&mut self.transcript_selection_invalid)
    }

    /// Rendered rows from `from` to `to`, negative when `to` sits above it.
    ///
    /// `None` when the walk would cross more rows or entries than
    /// [`SELECTION_WALK_BUDGET`] allows: only a drag's own movement belongs in
    /// this row space, and a jump across the deep past is not worth rendering
    /// every entry in between to measure.
    fn rows_between(&mut self, from: AnchorRow, to: AnchorRow) -> Option<i64> {
        if from == to {
            return Some(0);
        }
        let (start, end, sign) = if from < to {
            (from, to, 1)
        } else {
            (to, from, -1)
        };
        if end.entry >= self.entries.len() || end.entry - start.entry > SELECTION_WALK_BUDGET {
            return None;
        }
        self.prepare_entry_rows();
        let rows = if start.entry == end.entry {
            end.row.saturating_sub(start.row)
        } else {
            let mut rows = self.entry_rows(start.entry).saturating_sub(start.row);
            for index in start.entry + 1..end.entry {
                rows = rows.saturating_add(self.entry_rows(index));
                if rows > SELECTION_WALK_BUDGET {
                    return None;
                }
            }
            rows.saturating_add(end.row)
        };
        if rows > SELECTION_WALK_BUDGET {
            return None;
        }
        i64::try_from(rows).ok().map(|rows| sign * rows)
    }

    /// The position `offset` rendered rows from `from`, clamped to the ends of
    /// the transcript. `None` when the walk exceeds the budget.
    fn anchor_offset_by(&mut self, from: AnchorRow, offset: i64) -> Option<AnchorRow> {
        if from.entry >= self.entries.len() {
            return None;
        }
        let mut remaining = usize::try_from(offset.unsigned_abs()).ok()?;
        if remaining > SELECTION_WALK_BUDGET {
            return None;
        }
        self.prepare_entry_rows();
        let mut entry = from.entry;
        let mut row = from.row;
        let mut steps = 0usize;
        while remaining > 0 {
            steps += 1;
            if steps > SELECTION_WALK_BUDGET {
                return None;
            }
            if offset > 0 {
                let rows = self.entry_rows(entry);
                let available = rows.saturating_sub(row);
                if available > remaining {
                    row += remaining;
                    remaining = 0;
                } else {
                    remaining -= available;
                    if entry + 1 >= self.entries.len() {
                        row = rows;
                        break;
                    }
                    entry += 1;
                    row = 0;
                }
            } else if row > 0 {
                let step = remaining.min(row);
                row -= step;
                remaining -= step;
            } else if entry > 0 {
                entry -= 1;
                row = self.entry_rows(entry);
            } else {
                break;
            }
        }
        Some(AnchorRow { entry, row })
    }

    /// `count` rendered rows starting at `start`, from the render cache, with
    /// how copying each gives back its text.
    ///
    /// Copies come from rendering each entry again with tracking, as
    /// [`Self::transcript_link_at`] does.
    fn transcript_rows_from(
        &mut self,
        start: AnchorRow,
        count: usize,
    ) -> Option<Vec<(Line<'static>, RowCopy)>> {
        if start.entry >= self.entries.len() || count > SELECTION_WALK_BUDGET {
            return None;
        }
        self.prepare_entry_rows();
        let width = usize::from(self.render_cache.width);
        let mut rows = Vec::with_capacity(count);
        let mut skip = start.row;
        for index in start.entry..self.entries.len() {
            if index - start.entry > SELECTION_WALK_BUDGET {
                return None;
            }
            let lines = cached_entry_lines(&self.entries, &mut self.render_cache, index);
            let wanted = lines.len().saturating_sub(skip).min(count - rows.len());
            if wanted == 0 {
                skip = 0;
                continue;
            }
            let lines = lines[skip..skip + wanted].to_vec();
            // The view `cached_entry_lines` drew the entry with. A collapsed
            // streak draws a summary, not entry text, so its rows copy as drawn.
            let view = match self.render_cache.collapse[index] {
                EntryCollapse::None => {
                    Some((self.render_cache.mode, self.render_cache.tools.view()))
                }
                EntryCollapse::Expanded => Some((TranscriptRenderMode::Rich, ToolView::Expanded)),
                _ => None,
            };
            let copies = self.render_cache.entries[index]
                .as_ref()
                .and_then(|cached| cached.disclosure.as_ref())
                .map(|track| track.copies.clone())
                .unwrap_or_else(|| {
                    view.map(|(mode, tool)| {
                        let entry = self
                            .render_cache
                            .detail_entry(&self.entries[index], self.render_cache.collapse[index]);
                        track_transcript_entry(entry, width, mode, tool).copies
                    })
                    .unwrap_or_default()
                });
            for (offset, line) in lines.into_iter().enumerate() {
                let copy = copies.get(skip + offset).copied().unwrap_or_default();
                rows.push((line, copy));
            }
            skip = 0;
            if rows.len() == count {
                break;
            }
        }
        Some(rows)
    }

    /// The transcript text a finished selection covers.
    ///
    /// Rows come from the render cache, so rows scrolled out of the viewport
    /// are copied without the frame buffer holding them. Only endpoints that
    /// cut a row mid-column go back through a one-row render, which is what
    /// gives the engine the cells it needs to slice wide characters.
    pub fn transcript_selection_text(&mut self, range: &SelectionRange) -> Option<String> {
        let space = self.transcript_selection?;
        let width = self.render_cache.width;
        if width == 0 {
            return None;
        }
        let offset = i64::try_from(range.start.row).ok()? - SELECTION_BASE_ROW;
        let start = self.anchor_offset_by(space.base, offset)?;
        let count = range.end.row.checked_sub(range.start.row)?.checked_add(1)?;
        let rows = self.transcript_rows_from(start, count)?;
        Some(copied_rows_text(
            rows.iter().enumerate().map(|(index, (line, copy))| {
                let row = range.start.row.saturating_add(index);
                (line, *copy, range.columns_on(row, width))
            }),
            width,
        ))
    }
}

/// The text of selected rows: each row without its decoration cells, and a
/// row that wrapping split from the one above joined back onto it rather
/// than starting a new line. Each row comes with its selected cells, or
/// `None` for the whole row.
pub(crate) fn copied_rows_text<'row>(
    rows: impl IntoIterator<Item = (&'row Line<'static>, RowCopy, Option<(u16, u16)>)>,
    width: u16,
) -> String {
    let mut text = String::new();
    for (index, (line, copy, columns)) in rows.into_iter().enumerate() {
        if index > 0 {
            text.push_str(copy.joins.unwrap_or("\n"));
        }
        let (first, last) = columns.unwrap_or((0, width.saturating_sub(1)));
        let first = first.max(u16::try_from(copy.lead).unwrap_or(u16::MAX));
        if first > last {
            continue;
        }
        if first > 0 || last + 1 < width {
            text.push_str(&sliced_row_text(line, width, first, last));
        } else {
            text.push_str(&row_text(line));
        }
    }
    text
}

/// One cached transcript row as plain text.
pub(super) fn row_text(line: &Line<'_>) -> String {
    line.spans
        .iter()
        .map(|span| span.content.as_ref())
        .collect::<String>()
        .trim_end()
        .to_owned()
}

fn add_whole_tool_rows(
    targets: &mut Vec<TranscriptClickTarget>,
    inner: Rect,
    screen_start: usize,
    skip: usize,
    lines: &[Line<'static>],
    start_seq: u64,
) {
    for line_index in skip..lines.len() {
        let row = inner
            .y
            .saturating_add(u16::try_from(screen_start + line_index - skip).unwrap_or(u16::MAX));
        if row >= inner.bottom() {
            break;
        }
        targets.push(TranscriptClickTarget {
            rect: Rect::new(inner.x, row, inner.width, 1),
            start_seq,
            disclosure: None,
        });
    }
}

fn add_summary_tool_rows(
    targets: &mut Vec<TranscriptClickTarget>,
    inner: Rect,
    screen_start: usize,
    skip: usize,
    width: usize,
    members: &[ChatEntry],
    lines: &[Line<'static>],
) {
    let tools = members
        .iter()
        .filter(|entry| is_completed_tool(entry))
        .collect::<Vec<_>>();
    if tools.is_empty() {
        return;
    }
    let newest_thought = members
        .iter()
        .rev()
        .find(|entry| entry.role == ChatRole::Thought);
    let thought_lines = newest_thought.map_or(0, |thought| {
        render_transcript_entry(thought, width, TranscriptRenderMode::Rich).len()
    });
    if tools.len() == 1 {
        let tool_lines = render_transcript_entry(tools[0], width, TranscriptRenderMode::Rich);
        let tool_start = thought_lines;
        for line_index in tool_start..tool_start.saturating_add(tool_lines.len()) {
            if line_index < skip || line_index >= lines.len() {
                continue;
            }
            let Some(row) = inner
                .y
                .checked_add(u16::try_from(screen_start + line_index - skip).unwrap_or(u16::MAX))
            else {
                continue;
            };
            if row >= inner.bottom() {
                continue;
            }
            targets.push(TranscriptClickTarget {
                rect: Rect::new(inner.x, row, inner.width, 1),
                start_seq: tools[0].start_seq,
                disclosure: None,
            });
        }
        return;
    }

    let synthetic = collapsed_tool_entry(members);
    let body = entry_body_rows(&synthetic, width, TranscriptRenderMode::Rich);
    let synthetic_lines = render_transcript_entry(&synthetic, width, TranscriptRenderMode::Rich);
    let synthetic_body_start = synthetic_lines
        .len()
        .saturating_sub(body.len().saturating_add(1))
        .saturating_add(thought_lines);
    let source = tools
        .iter()
        .map(|tool| tool.tool_summary.as_deref().unwrap_or(&tool.text))
        .collect::<Vec<_>>()
        .join(", ");
    let mut member_ranges = Vec::with_capacity(tools.len());
    let mut source_offset = 0usize;
    for (index, tool) in tools.iter().enumerate() {
        let end =
            source_offset.saturating_add(tool.tool_summary.as_deref().unwrap_or(&tool.text).len());
        member_ranges.push((source_offset, end, tool.start_seq));
        source_offset = end.saturating_add(if index + 1 < tools.len() { 2 } else { 0 });
    }

    let mut search_from = 0usize;
    for (body_index, line) in body.iter().enumerate() {
        let line_index = synthetic_body_start.saturating_add(body_index);
        let line_text = row_text(line);
        let content = line_text
            .strip_prefix(role_gutter())
            .unwrap_or(&line_text)
            .trim_end();
        let content = content.trim_start();
        if content.is_empty() {
            continue;
        }
        let Some(match_start) = source[search_from..]
            .find(content)
            .map(|offset| search_from + offset)
        else {
            continue;
        };
        let match_end = match_start.saturating_add(content.len());
        search_from = match_end;
        // Offscreen rows still consume source text so repeated summaries
        // remain associated with the call that actually occupies each row.
        if line_index < skip || line_index >= lines.len() {
            continue;
        }
        let row = inner
            .y
            .saturating_add(u16::try_from(screen_start + line_index - skip).unwrap_or(u16::MAX));
        if row >= inner.bottom() {
            continue;
        }
        for (member_start, member_end, start_seq) in &member_ranges {
            let overlap_start = (*member_start).max(match_start);
            let overlap_end = (*member_end).min(match_end);
            if overlap_start >= overlap_end {
                continue;
            }
            let left = display_width(&content[..overlap_start - match_start]);
            let right = display_width(&content[..overlap_end - match_start]);
            let left = u16::try_from(left).unwrap_or(u16::MAX);
            let width = u16::try_from(right.saturating_sub(usize::from(left)))
                .unwrap_or(u16::MAX)
                .max(1);
            let x = inner
                .x
                .saturating_add(u16::try_from(ROLE_GUTTER_WIDTH).unwrap_or(0))
                .saturating_add(left);
            targets.push(TranscriptClickTarget {
                rect: Rect::new(x, row, width, 1),
                start_seq: *start_seq,
                disclosure: None,
            });
        }
    }
}

/// One cached transcript row cut to `first..=last`.
///
/// The row is drawn the way the transcript draws it, so the engine slices the
/// same cells that are on screen rather than a second column model.
fn sliced_row_text(line: &Line<'static>, width: u16, first: u16, last: u16) -> String {
    let area = Rect::new(0, 0, width, 1);
    let mut buffer = Buffer::empty(area);
    Paragraph::new(line.clone()).render(area, &mut buffer);
    crate::selection::extract_rows(
        &buffer,
        &SurfaceFrame::fixed(SurfaceId::Transcript, area),
        &SelectionRange {
            start: ContentPos::new(0, first),
            end: ContentPos::new(0, last),
        },
    )
}

const TERMINAL_COMMAND_PREVIEW_CHARACTERS: usize = 160;

pub(super) fn compact_terminal_command(command: &str) -> String {
    let command = sanitize_terminal_text(command)
        .split_whitespace()
        .collect::<Vec<_>>()
        .join(" ");
    if command.chars().count() <= TERMINAL_COMMAND_PREVIEW_CHARACTERS {
        return command;
    }
    let mut preview = command
        .chars()
        .take(TERMINAL_COMMAND_PREVIEW_CHARACTERS - 1)
        .collect::<String>();
    preview.push('…');
    preview
}

#[derive(Debug, Clone)]
pub(super) struct ToolDiffstatRequest {
    pub(super) tool_call_id: String,
    pub(super) revision: u64,
    item: Arc<TranscriptItem>,
}

impl ToolDiffstatRequest {
    pub(super) fn from_item(item: &Arc<TranscriptItem>) -> Option<Self> {
        let TranscriptBody::Tool { call, .. } = &item.body else {
            return None;
        };
        let call = match call.decode() {
            Ok(call) => call,
            Err(error) => {
                tracing::warn!(
                    stable_id = %item.stable_id,
                    %error,
                    "could not decode a stored tool call while scheduling diff summary"
                );
                return None;
            }
        };
        let terminal = matches!(
            tool_status(&call.status),
            ToolStatus::Completed | ToolStatus::Failed
        );
        let has_diff = call
            .content
            .iter()
            .any(|item| matches!(item, ToolCallContent::Diff(_)));
        (terminal && has_diff).then(|| Self {
            tool_call_id: item.stable_id.clone(),
            revision: u64::try_from(item.last_changed_at_ms).unwrap_or_default(),
            item: Arc::clone(item),
        })
    }

    pub(super) fn compute(self) -> Result<Vec<String>, String> {
        materialized_tool_diffstats(&self.item)
            .ok_or_else(|| format!("tool {} no longer has a final diff", self.tool_call_id))
    }
}

#[cfg(test)]
mod tests;
