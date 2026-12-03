use super::*;
use mj_transcript::transcript::{tool_display_title, tool_input_text};
use serde_json::Value;

/// `title_controls` is the number of columns the host reserves at the right
/// of the title row for its own chips; the title stops short of them.
/// `title_lead` is the number of columns the host draws its own label into
/// at the left of the title row; the title starts after them.
/// `pane_focused` draws the border in the focused style, which is how a host
/// with several panes shows which one has the keyboard.
pub(crate) fn render_transcript(
    frame: &mut Frame,
    area: Rect,
    chat: &mut ChatState,
    gesture_active: bool,
    title_controls: u16,
    title_lead: u16,
    pane_focused: bool,
) {
    let render_started = std::time::Instant::now();
    let viewport_height = usize::from(area.height.saturating_sub(2));
    chat.last_viewport_height = viewport_height;
    let block = theme::panel(pane_focused)
        .style(theme::base())
        .padding(Padding::horizontal(1));
    let inner = block.inner(area);
    let content_width = inner.width;
    let window = chat.viewport(content_width, viewport_height);
    // The window resolves and clamps the anchor: an anchor inside the last
    // screenful snaps back to following the tail.
    chat.anchor = window.anchor.clone();
    let at_tail = window.anchor == TranscriptAnchor::Bottom;
    let top = window.top;
    let mut title = transcript_title(chat, mj_core::clock::epoch_seconds());
    if title_lead > 0 {
        title
            .spans
            .insert(0, Span::raw(" ".repeat(usize::from(title_lead))));
    }
    let block = block.title(truncate_line_to_width(
        title,
        usize::from(area.width.saturating_sub(2).saturating_sub(title_controls)),
    ));
    frame.render_widget(block, area);
    let visible = window
        .rows
        .into_iter()
        .take(usize::from(inner.height))
        .collect::<Vec<_>>();
    let visible_rows = visible.len();
    frame.render_widget(
        Paragraph::new(visible).style(Style::default().fg(theme::palette().text)),
        inner,
    );
    for (command_id, started) in chat.submission_renders.drain(..) {
        tracing::debug!(target: "mj_chat::latency", %command_id,
            render_ms = render_started.elapsed().as_secs_f64() * 1000.0,
            elapsed_ms = started.elapsed().as_secs_f64() * 1000.0,
            "authoritative submission frame prepared");
    }
    if matches!(chat.anchor, TranscriptAnchor::Restoring(_)) {
        chat.transcript_click_targets.clear();
        chat.transcript_link_frame = None;
        chat.transcript_selection = None;
        chat.transcript_selection_invalid = true;
        chat.transcript_scrollbar.clear_geometry();
        return;
    }
    chat.rebuild_transcript_click_targets(inner, top, visible_rows);
    chat.record_transcript_link_frame(inner, top, visible_rows);
    chat.register_transcript_surface(inner, top, visible_rows, at_tail, gesture_active);
    let track = Rect::new(
        inner.right(),
        inner.y,
        u16::from(inner.width > 0),
        inner.height,
    );
    if let Some(geometry) = chat.update_transcript_scrollbar(
        track,
        content_width,
        viewport_height,
        top,
        chat.anchor.clone(),
    ) {
        render_marked_scrollbar(
            frame,
            geometry,
            chat.transcript_scrollbar
                .marks
                .iter()
                .map(|mark| mark.track_row),
            Style::default().fg(theme::palette().secondary),
        );
    }
    if chat.render_mode == TranscriptRenderMode::Raw {
        chat.queue_visible_raw_tool_details(top, visible_rows);
    }
}

pub(crate) fn transcript_title(chat: &ChatState, now_epoch_seconds: u64) -> Line<'static> {
    let separator = theme::glyphs().footer_separator;
    let review_activity = mj_client::review::combined_activity_label(chat.review_views());
    let summary = if chat.header_target.is_empty() || chat.header_profile.is_empty() {
        review_activity.map_or_else(
            || "Conversation".to_owned(),
            |activity| format!("Conversation{separator}{activity}"),
        )
    } else if let Some(activity) = review_activity {
        let mut columns = vec![chat.header_target.clone()];
        if !chat.queued_prompts.is_empty() {
            columns.push(format!("[Q {}]", chat.queued_prompts.len()));
        }
        columns.push(format!("[{activity}]"));
        columns.push(chat.header_profile.clone());
        columns.join("  ")
    } else {
        let mut columns = vec![chat.header_target.clone()];
        if !chat.queued_prompts.is_empty() {
            columns.push(format!("[Q {}]", chat.queued_prompts.len()));
        }
        columns.push(if !chat.activity_reachable {
            "Unreachable".to_owned()
        } else if chat.phase == crate::chat::WorkerPhase::Closed {
            "Agent ended".to_owned()
        } else if chat.phase == crate::chat::WorkerPhase::Closing {
            "Agent shutdown".to_owned()
        } else if !chat.pending_elicitations.is_empty() {
            "Question".to_owned()
        } else {
            chat.session_activity().display_clock(
                now_epoch_seconds,
                chat.turn_started_at_epoch_seconds,
                chat.current_step_started_at_ms,
                chat.detailed_activity_clocks,
            )
        });
        columns.push(chat.header_profile.clone());
        columns.join("  ")
    };
    let style = if chat.header_target.is_empty() || chat.header_profile.is_empty() {
        theme::title(false)
    } else {
        theme::hint_description()
    };
    let mut spans = vec![Span::styled(format!(" {summary}"), style)];
    if !chat.header_title.is_empty() {
        spans.push(Span::styled("  ", style));
        spans.push(Span::styled(chat.header_title.clone(), theme::title(false)));
    }
    let suffix = match (chat.anchor.clone(), chat.render_mode) {
        (TranscriptAnchor::Restoring(_), _) => format!("{separator}Loading… "),
        (TranscriptAnchor::Bottom, TranscriptRenderMode::Rich) => " ".to_owned(),
        (TranscriptAnchor::Bottom, TranscriptRenderMode::Raw) => {
            format!("{separator}raw source ")
        }
        (TranscriptAnchor::Row { entry, .. }, _) => format!(
            "{separator}message {} of {}{separator}End to follow ",
            entry.saturating_add(1),
            chat.entries.len()
        ),
    };
    spans.push(Span::styled(suffix, style));
    Line::from(spans)
}

/// The gutter before every transcript body row, in the symbol set in force.
pub(crate) fn role_gutter() -> &'static str {
    theme::glyphs().role_gutter
}
pub(crate) const ROLE_GUTTER_WIDTH: usize = 2;

/// Body rows of an agent message for a summary viewport: the conversation's
/// own rendering, minus the parts that only make sense inside it.
///
/// No header row, blank rows dropped, and no role gutter. The gutter marks
/// continuation rows underneath a role header; a summary row has no header and
/// carries its own prefix, so a gutter there is a second marker for nothing.
/// The wrap width is widened by the gutter it drops, so the caller gets the
/// `width` columns of text it asked for.
///
/// Only the first `limit` rows are produced: wrapping stops there, so a
/// summary of a long message costs what its first rows cost.
pub(crate) fn preview_rows(source: &str, width: usize, limit: usize) -> Vec<Line<'static>> {
    let entry = ChatEntry::plain(0, ChatRole::Agent, source);
    let mode = TranscriptRenderMode::Rich;
    // The same rows `entry_body_rows` gives for the widened width.
    let visual = entry_visual(&entry);
    let content_width = width.max(1);
    let mut rows = Vec::new();
    for logical in entry_logical_lines(&entry, mode, &visual, content_width, false) {
        if rows.len() >= limit {
            break;
        }
        wrap_styled_line_until(
            logical.line,
            content_width,
            logical.continuation_indent,
            |row| {
                let row = with_role_gutter(row, visual.rail_style);
                if !line_is_empty(&row) {
                    rows.push(without_role_gutter(row));
                }
                if rows.len() >= limit {
                    std::ops::ControlFlow::Break(())
                } else {
                    std::ops::ControlFlow::Continue(())
                }
            },
        );
    }
    rows
}

/// The last rows of an agent message for a small preview viewport, rendered
/// by the same pipeline as the conversation view.
pub fn render_agent_message_tail(
    source: &str,
    width: usize,
    maximum_lines: usize,
) -> Vec<Line<'static>> {
    if width == 0 || maximum_lines == 0 {
        return Vec::new();
    }
    let lines = preview_rows(source, width, usize::MAX);
    let start = lines.len().saturating_sub(maximum_lines);
    lines.into_iter().skip(start).collect()
}

/// First rows of an agent message for session-list summaries. Rich formatting
/// is retained, but the final visible row announces omitted content.
pub fn render_agent_message_head(
    source: &str,
    width: usize,
    maximum_lines: usize,
) -> Vec<Line<'static>> {
    if width == 0 || maximum_lines == 0 {
        return Vec::new();
    }
    // One row past the limit says whether anything was left out.
    let mut lines = preview_rows(source, width, maximum_lines.saturating_add(1));
    let truncated = lines.len() > maximum_lines;
    lines.truncate(maximum_lines);
    if truncated && let Some(last) = lines.last_mut() {
        append_trimmed_ellipsis(last, 0);
    }
    lines
}

/// Render every row of the transcript. Rendering surfaces are all incremental
/// now, so this exists only for tests that assert on the whole projection.
#[cfg(test)]
pub(crate) fn transcript_lines(chat: &mut ChatState, width: u16) -> Vec<Line<'static>> {
    chat.prepare_entry_rows_at_width(width);
    let mut lines = Vec::new();
    for index in 0..chat.entries.len() {
        lines.extend_from_slice(cached_entry_lines(
            &chat.entries,
            &mut chat.render_cache,
            index,
        ));
    }
    for entry in chat.trailing_entries() {
        lines.extend(chat.render_trailing_entry(&entry, usize::from(width)));
    }
    if lines.is_empty() {
        lines.push(empty_transcript_row(chat.transcript_loading));
    }
    lines
}

pub(crate) fn empty_transcript_row(loading: bool) -> Line<'static> {
    Line::from(Span::styled(
        if loading {
            "Loading…"
        } else {
            "No messages yet — send a prompt to begin."
        },
        Style::default()
            .fg(theme::palette().muted)
            .add_modifier(Modifier::ITALIC),
    ))
}

pub(crate) fn render_transcript_entry(
    entry: &ChatEntry,
    width: usize,
    mode: TranscriptRenderMode,
) -> Vec<Line<'static>> {
    render_transcript_entry_with_options(entry, width, mode, ToolView::Summary)
}

/// Render a completed tool after the user opens it from a compact Rich row.
/// The header keeps the active transcript mode, while the body uses the full
/// provider title and attached details just like Raw mode.
pub(crate) fn render_transcript_entry_expanded(
    entry: &ChatEntry,
    width: usize,
) -> Vec<Line<'static>> {
    render_transcript_entry_with_options(
        entry,
        width,
        TranscriptRenderMode::Rich,
        ToolView::Expanded,
    )
}

pub(crate) fn render_transcript_entry_with_options(
    entry: &ChatEntry,
    width: usize,
    mode: TranscriptRenderMode,
    tool: ToolView,
) -> Vec<Line<'static>> {
    render_entry_tracking(entry, width, mode, tool, None)
}

/// What rendering one entry with the given options records about its rows,
/// in the row coordinates of [`render_transcript_entry_with_options`].
pub(crate) fn track_transcript_entry(
    entry: &ChatEntry,
    width: usize,
    mode: TranscriptRenderMode,
    tool: ToolView,
) -> RowTrack {
    let mut track = RowTrack::default();
    render_entry_tracking(entry, width, mode, tool, Some(&mut track));
    track
}

/// What a tracking render records about the rows it draws.
#[derive(Debug, Clone, Default)]
pub(crate) struct RowTrack {
    pub links: Vec<RowLink>,
    /// One per rendered row.
    pub copies: Vec<RowCopy>,
    /// Rendered row range and durable identity for each independently clickable event.
    pub disclosures: Vec<(std::ops::Range<usize>, TranscriptDisclosureId)>,
}

/// Messages delivered in one batch share an ordinal, so use their durable ID.
#[derive(Debug, Clone, PartialEq, Eq, PartialOrd, Ord)]
pub(crate) enum TranscriptDisclosureId {
    Event(u64, usize),
    Message(String),
}

/// Cells `start..end` of rendered row `row` draw text of a link to `url`.
#[derive(Debug, Clone, PartialEq, Eq)]
pub(crate) struct RowLink {
    pub row: usize,
    pub start: usize,
    pub end: usize,
    pub url: String,
}

/// How a tool entry presents its call.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub(crate) enum ToolView {
    /// A status header over the call's short summary.
    Summary,
    /// Opened by a click: the provider title and every detail.
    Expanded,
    /// The status mark and the full call on one row, over at most
    /// `output_lines` rows of what it printed.
    Inline { output_lines: usize },
}

/// A tool call drawn inline: its status mark and full command or title, then
/// the head and tail of its output under an elbow. Every output row is cut to
/// the width, so a call never takes more than its header and `output_lines`
/// rows however long its output lines are.
fn inline_tool_rows(
    entry: &ChatEntry,
    width: usize,
    output_lines: usize,
    copies: Option<&mut Vec<RowCopy>>,
) -> Vec<Line<'static>> {
    let (glyph, label, status_style) = tool_row_presentation(entry);
    let presentation = entry.tool_presentation.as_ref();
    let source = presentation.map_or_else(
        || tool_display_title(&entry.text),
        |presentation| presentation.source.text(),
    );
    let source = sanitize_terminal_text(&source);
    let mut source_lines = source.lines().filter(|line| !line.trim().is_empty());
    let mut command = source_lines.next().unwrap_or("").trim().to_owned();
    if source_lines.next().is_some() {
        command.push(' ');
        command.push_str(theme::glyphs().ellipsis);
    }
    let mut header = vec![Span::styled(
        format!("{glyph} "),
        status_style.add_modifier(Modifier::BOLD),
    )];
    if label == TOOL_AWAITING_APPROVAL {
        header.push(Span::styled(format!("{label}: "), status_style));
    } else if presentation.is_some_and(|presentation| presentation.tool_kind == ToolKind::Execute) {
        let verb = match entry.tool_status.unwrap_or(ToolStatus::Pending) {
            ToolStatus::Pending | ToolStatus::Running => "Running ",
            ToolStatus::Completed | ToolStatus::Failed => "Ran ",
        };
        header.push(Span::styled(
            verb,
            Style::default().add_modifier(Modifier::BOLD),
        ));
    }
    header.push(Span::raw(command));
    let (mut rows, _, header_copies) =
        wrap_styled_line_for_copy(Line::from(header), width, ROLE_GUTTER_WIDTH);

    let elbow = theme::glyphs().tool_output;
    let indent = " ".repeat(ROLE_GUTTER_WIDTH);
    let follow = " ".repeat(display_width(elbow));
    let text_width = width
        .saturating_sub(ROLE_GUTTER_WIDTH + display_width(elbow))
        .max(1);
    let body_style = entry_visual(entry).body_style;
    for (index, text) in inline_output(entry, output_lines).into_iter().enumerate() {
        let lead = if index == 0 { elbow } else { follow.as_str() };
        let text = truncate_line_to_width(Line::from(Span::styled(text, body_style)), text_width);
        let mut spans = vec![
            Span::raw(indent.clone()),
            Span::styled(lead.to_owned(), theme::muted()),
        ];
        spans.extend(text.spans);
        rows.push(Line::from(spans));
    }
    if let Some(copies) = copies {
        // Output rows are cut to the width, never wrapped.
        let output_rows = rows.len() - header_copies.len();
        copies.extend(header_copies);
        copies.resize(copies.len() + output_rows, RowCopy::default());
    }
    rows
}

/// The rows an inline call shows: its diffstats and output, cut to the first
/// and last few lines around a count of what was left out. Reads and searches
/// show no output, as their header already says what they looked at, unless
/// they failed.
fn inline_output(entry: &ChatEntry, limit: usize) -> Vec<String> {
    let explored = entry
        .tool_presentation
        .as_ref()
        .is_some_and(|presentation| {
            matches!(presentation.tool_kind, ToolKind::Read | ToolKind::Search)
        });
    let failed = entry.tool_status == Some(ToolStatus::Failed);
    let mut lines = entry.tool_diffstats.clone();
    if failed || !explored {
        let output = tool_content_without_error(entry)
            .cloned()
            .collect::<Vec<_>>()
            .join("\n");
        lines.extend(output.trim_matches('\n').lines().map(str::to_owned));
    }
    if failed && let Some(error) = entry.tool_error.as_deref() {
        lines.extend(format!("Error: {error}").lines().map(str::to_owned));
    }
    if lines.len() <= limit {
        return lines;
    }
    if limit == 0 {
        return Vec::new();
    }
    let kept = limit - 1;
    let head = kept / 2;
    let tail = kept - head;
    let omitted = lines.len() - kept;
    let mut shown = lines[..head].to_vec();
    shown.push(format!("{} +{omitted} lines", theme::glyphs().ellipsis));
    shown.extend_from_slice(&lines[lines.len() - tail..]);
    shown
}

/// Renders one entry, and records its link cells and row copies when `track`
/// is given. Every caller shares this so what it records matches the drawn
/// rows.
fn render_entry_tracking(
    entry: &ChatEntry,
    width: usize,
    mode: TranscriptRenderMode,
    tool: ToolView,
    mut track: Option<&mut RowTrack>,
) -> Vec<Line<'static>> {
    if mode == TranscriptRenderMode::Rich
        && let Some((rows, disclosure_track)) =
            render_disclosure_entry(entry, width, &BTreeSet::new())
    {
        if let Some(track) = track {
            *track = disclosure_track;
        }
        return rows;
    }
    if let ToolView::Inline { output_lines } = tool
        && mode == TranscriptRenderMode::Rich
        && entry.role == ChatRole::Tool
    {
        let mut out = inline_tool_rows(
            entry,
            width,
            output_lines,
            track.as_mut().map(|track| &mut track.copies),
        );
        out.push(Line::from(""));
        if let Some(track) = track {
            track.copies.push(RowCopy::default());
        }
        return out;
    }
    let mut out = Vec::new();
    let visual = entry_visual(entry);
    let time = match entry.role {
        ChatRole::User | ChatRole::Agent | ChatRole::Message | ChatRole::System => {
            format_event_time(entry.recorded_at_ms)
        }
        ChatRole::Tool if tool == ToolView::Expanded => {
            format_event_range(entry.recorded_at_ms, entry.tool_ended_at_ms)
        }
        _ => None,
    };
    let mut header = vec![
        Span::styled(
            format!("{} ", visual.glyph),
            visual.header_style.add_modifier(Modifier::BOLD),
        ),
        Span::styled(
            visual.label.clone(),
            visual.header_style.add_modifier(Modifier::BOLD),
        ),
    ];
    if let Some(time) = time {
        header.push(Span::styled(
            format!("{}{time}", theme::glyphs().footer_separator),
            theme::muted(),
        ));
    }
    let (header_rows, _, header_copies) =
        wrap_styled_line_for_copy(Line::from(header), width, ROLE_GUTTER_WIDTH);
    out.extend(header_rows.into_iter().map(|line| {
        if entry.role == ChatRole::User {
            line.style(theme::raised())
        } else {
            line
        }
    }));
    if let Some(track) = track.as_mut() {
        track.copies.extend(header_copies);
    }
    let header_rows = out.len();
    out.extend(entry_body_rows_inner(
        entry,
        width,
        mode,
        tool == ToolView::Expanded,
        track.as_mut().map(|track| (&mut **track, header_rows)),
    ));
    out.push(Line::from(""));
    if let Some(track) = track {
        track.copies.push(RowCopy::default());
    }
    out
}

/// Rows an entry is likely to take at `width`, worked out from its text
/// without rendering it. The scrollbar places entries that have not been
/// drawn yet with this, and the real count replaces it once one is drawn.
///
/// It follows the layout [`render_entry_tracking`] draws: a header row, the
/// body wrapped beside the role gutter, and a blank row. Markdown and word
/// wrapping can make the real count differ by a few rows.
pub(super) fn estimated_entry_rows(
    entry: &ChatEntry,
    width: usize,
    mode: TranscriptRenderMode,
    tool: ToolView,
) -> usize {
    if mode == TranscriptRenderMode::Rich {
        if entry.role == ChatRole::Message {
            return 2;
        }
        let disclosures = transcript_disclosures(entry.role, entry.text.lines());
        if !disclosures.is_empty() {
            return disclosures
                .iter()
                .map(|item| item.summary.len())
                .sum::<usize>()
                + 1;
        }
        if let ToolView::Inline { output_lines } = tool
            && entry.role == ChatRole::Tool
        {
            // The call on one row, its clipped output, then the blank row.
            return inline_output(entry, output_lines).len() + 2;
        }
    }
    // The body is wrapped as plain text by the same wrapper that draws it, so
    // only Markdown formatting is left out of the count.
    let content_width = width.saturating_sub(ROLE_GUTTER_WIDTH).max(1);
    let wrapped = |logical: LogicalLine| {
        wrap_styled_line(logical.line, content_width, logical.continuation_indent).len()
    };
    let body: usize = if entry.role == ChatRole::Plan {
        entry
            .plan
            .iter()
            .map(|item| {
                wrapped(LogicalLine {
                    line: Line::raw(format!("{} {}", theme::glyphs().pending, item.text)),
                    continuation_indent: 2,
                    links: Vec::new(),
                })
            })
            .sum()
    } else {
        let source = entry_body_source(entry, mode, false);
        let source = match mode {
            // Markdown drops the newline that ends the last paragraph.
            TranscriptRenderMode::Rich => source.trim_end_matches('\n'),
            TranscriptRenderMode::Raw => &source,
        };
        raw_lines(source, Style::default())
            .into_iter()
            .map(wrapped)
            .sum()
    };
    body + 2
}

/// Render disclosure summaries and bodies together so clicks and selection
/// use the exact row positions that were drawn.
pub(super) fn render_disclosure_entry(
    entry: &ChatEntry,
    width: usize,
    expanded: &BTreeSet<TranscriptDisclosureId>,
) -> Option<(Vec<Line<'static>>, RowTrack)> {
    let message = entry.role == ChatRole::Message;
    let disclosures = if message {
        vec![TranscriptDisclosure {
            summary: vec![entry_visual(entry).label],
            body: Vec::new(),
        }]
    } else {
        transcript_disclosures(entry.role, entry.text.lines())
    };
    if disclosures.is_empty() {
        return None;
    }
    let mut rows = Vec::new();
    let mut track = RowTrack::default();
    for (index, disclosure) in disclosures.into_iter().enumerate() {
        let id = if message {
            TranscriptDisclosureId::Message(
                entry.message_id.clone().expect("message entry identity"),
            )
        } else {
            TranscriptDisclosureId::Event(entry.start_seq, index)
        };
        let open = expanded.contains(&id);
        let arrow = if open {
            theme::glyphs().dropdown
        } else {
            "▸"
        };
        let style = if message {
            entry_visual(entry)
                .header_style
                .add_modifier(Modifier::BOLD)
        } else {
            theme::muted()
        };
        let event_start = rows.len();
        for (line_index, summary) in disclosure.summary.iter().enumerate() {
            let marker = if line_index == 0 { arrow } else { " " };
            let mut header = Line::from(Span::styled(format!("{marker} {summary}"), style));
            let mut continuation = None;
            if line_index == 0
                && let Some(time) = format_event_time(entry.recorded_at_ms)
            {
                let suffix = Span::styled(
                    format!("{}{time}", theme::glyphs().footer_separator),
                    theme::muted(),
                );
                if !open && header.width() + suffix.width() > width {
                    continuation = Some(Line::from(Span::styled(
                        format!("  {time}"),
                        theme::muted(),
                    )));
                } else {
                    header.spans.push(suffix);
                }
            }
            if open {
                let (header_rows, _, copies) =
                    wrap_styled_line_for_copy(header, width, ROLE_GUTTER_WIDTH);
                rows.extend(header_rows);
                track.copies.extend(copies);
            } else {
                rows.push(truncate_line_to_width(header, width));
                track.copies.push(RowCopy::default());
                if let Some(continuation) = continuation {
                    let wrapped = wrap_styled_line(continuation, width, ROLE_GUTTER_WIDTH);
                    track
                        .copies
                        .resize_with(track.copies.len() + wrapped.len(), RowCopy::default);
                    rows.extend(wrapped);
                }
            }
        }
        if open {
            let first_row = rows.len();
            if message {
                rows.extend(entry_body_rows_inner(
                    entry,
                    width,
                    TranscriptRenderMode::Rich,
                    false,
                    Some((&mut track, first_row)),
                ));
            } else if !disclosure.body.is_empty() {
                let detail = ChatEntry::plain(
                    entry.start_seq,
                    ChatRole::System,
                    disclosure.body.join("\n"),
                );
                rows.extend(entry_body_rows_inner(
                    &detail,
                    width,
                    TranscriptRenderMode::Raw,
                    false,
                    Some((&mut track, first_row)),
                ));
            }
        }
        track.disclosures.push((event_start..rows.len(), id));
    }
    rows.push(Line::from(""));
    track.copies.push(RowCopy::default());
    Some((rows, track))
}

/// The gutter-prefixed body rows of one entry, shared between the full
/// conversation view and the dashboard preview tail.
pub(crate) fn entry_body_rows(
    entry: &ChatEntry,
    width: usize,
    mode: TranscriptRenderMode,
) -> Vec<Line<'static>> {
    entry_body_rows_with_options(entry, width, mode, false)
}

pub(crate) fn entry_body_rows_with_options(
    entry: &ChatEntry,
    width: usize,
    mode: TranscriptRenderMode,
    expanded_tool: bool,
) -> Vec<Line<'static>> {
    entry_body_rows_inner(entry, width, mode, expanded_tool, None)
}

/// Body rows, and with `track` what each row records, numbered from the given
/// first body row.
fn entry_body_rows_inner(
    entry: &ChatEntry,
    width: usize,
    mode: TranscriptRenderMode,
    expanded_tool: bool,
    mut track: Option<(&mut RowTrack, usize)>,
) -> Vec<Line<'static>> {
    let visual = entry_visual(entry);
    let content_width = width.saturating_sub(ROLE_GUTTER_WIDTH).max(1);
    let mut rows = Vec::new();
    for logical in entry_logical_lines(entry, mode, &visual, content_width, expanded_tool) {
        match track.as_mut() {
            Some((track, first_row)) => {
                let (wrapped, sources, copies) = wrap_styled_line_for_copy(
                    logical.line,
                    content_width,
                    logical.continuation_indent,
                );
                for (offset, cells) in sources.iter().enumerate() {
                    collect_row_links(
                        &mut track.links,
                        *first_row + rows.len() + offset,
                        cells,
                        &logical.links,
                    );
                }
                // Each body row is drawn after the role gutter.
                track.copies.extend(copies.into_iter().map(|copy| RowCopy {
                    lead: copy.lead + ROLE_GUTTER_WIDTH,
                    ..copy
                }));
                rows.extend(wrapped);
            }
            _ => rows.extend(wrap_styled_line(
                logical.line,
                content_width,
                logical.continuation_indent,
            )),
        }
    }
    rows.into_iter()
        .map(|row| with_role_gutter(row, visual.rail_style))
        .collect()
}

/// Turns one wrapped row's cell sources into runs of link cells, shifted past
/// the role gutter. Adjacent links stay separate runs.
fn collect_row_links(
    links: &mut Vec<RowLink>,
    row: usize,
    cells: &[Option<usize>],
    spans: &[LinkSpan],
) {
    let mut run: Option<RowLink> = None;
    for (cell, source) in cells.iter().enumerate() {
        let url = source.and_then(|source| {
            spans
                .iter()
                .find(|link| link.span == source)
                .map(|link| link.url.as_str())
        });
        let column = ROLE_GUTTER_WIDTH + cell;
        match (&mut run, url) {
            (Some(current), Some(url)) if current.url == url && current.end == column => {
                current.end = column + 1;
            }
            (_, url) => {
                links.extend(run.take());
                run = url.map(|url| RowLink {
                    row,
                    start: column,
                    end: column + 1,
                    url: url.to_owned(),
                });
            }
        }
    }
    links.extend(run);
}

/// Format a transcript timestamp in local time, including the date on other days.
pub fn format_event_time(recorded_at_ms: Option<i64>) -> Option<String> {
    let time = local_event_time(recorded_at_ms)?;
    Some(format_local_event_time(
        time,
        chrono::Local::now().date_naive(),
    ))
}

fn local_event_time(recorded_at_ms: Option<i64>) -> Option<chrono::DateTime<chrono::Local>> {
    Some(chrono::DateTime::from_timestamp_millis(recorded_at_ms?)?.with_timezone(&chrono::Local))
}

fn format_local_event_time(
    time: chrono::DateTime<chrono::Local>,
    same_day: chrono::NaiveDate,
) -> String {
    let format = if time.date_naive() == same_day {
        "%H:%M"
    } else {
        "%Y-%m-%d %H:%M"
    };
    time.format(format).to_string()
}

/// Format when a tool call ran in local time. A call that took less
/// than a minute, or has not ended, shows only when it started.
pub fn format_event_range(started_at_ms: Option<i64>, ended_at_ms: Option<i64>) -> Option<String> {
    let start = local_event_time(started_at_ms)?;
    let started = format_local_event_time(start, chrono::Local::now().date_naive());
    match ended_at_ms {
        Some(ended_at_ms) if ended_at_ms - started_at_ms? >= 60_000 => Some(format!(
            "{started}–{}",
            format_local_event_time(local_event_time(Some(ended_at_ms))?, start.date_naive())
        )),
        _ => Some(started),
    }
}

pub(super) fn entry_logical_lines(
    entry: &ChatEntry,
    mode: TranscriptRenderMode,
    visual: &EntryVisual,
    width: usize,
    expanded_tool: bool,
) -> Vec<LogicalLine> {
    if entry.role == ChatRole::Plan {
        return entry
            .plan
            .iter()
            .map(|item| {
                let (glyph, style) = match item.status {
                    PlanStatus::Pending => (
                        theme::glyphs().pending,
                        Style::default().fg(theme::palette().muted),
                    ),
                    PlanStatus::Running => (
                        theme::glyphs().running,
                        Style::default().fg(theme::palette().warning),
                    ),
                    PlanStatus::Completed => (
                        theme::glyphs().check,
                        Style::default().fg(theme::palette().success),
                    ),
                };
                LogicalLine {
                    line: Line::from(vec![
                        Span::styled(format!("{glyph} "), style),
                        Span::styled(item.text.clone(), visual.body_style),
                    ]),
                    continuation_indent: 2,
                    links: Vec::new(),
                }
            })
            .collect();
    }

    if expanded_tool
        && mode == TranscriptRenderMode::Rich
        && entry.role == ChatRole::Tool
        && (entry.tool_input.is_some() || entry.tool_error.is_some())
    {
        let title = tool_display_title(&entry.text);
        let repeated_command = entry
            .tool_input
            .as_ref()
            .and_then(Value::as_object)
            .and_then(|fields| {
                let key = ["command", "CommandLine"].into_iter().find(|key| {
                    fields
                        .get(*key)
                        .and_then(Value::as_str)
                        .is_some_and(|command| sanitize_terminal_text(command) == title.as_ref())
                })?;
                Some((fields, key))
            });
        let title = if entry.leading_omitted {
            format!("[… earlier content omitted …]\n{title}")
        } else {
            title.into_owned()
        };
        // With one copy of the command, preserve its literal shell syntax.
        let mut lines = if repeated_command.is_some() {
            raw_lines(&title, visual.body_style)
        } else {
            markdown_lines(&title, visual.body_style, visual.header_style, width)
        };
        let input = match repeated_command {
            Some((fields, _)) if fields.len() == 1 => None,
            Some((fields, key)) => {
                let remaining = fields
                    .iter()
                    .filter(|(name, _)| *name != key)
                    .map(|(name, value)| (name.clone(), value.clone()))
                    .collect();
                Some(tool_input_text(&Value::Object(remaining)))
            }
            None => entry.tool_input.as_ref().map(tool_input_text),
        };
        if let Some(input) = input {
            let input = format!("Input arguments\n{input}");
            lines.extend(raw_lines(&input, visual.body_style));
        }
        let details = tool_details(entry).join("\n");
        if !details.is_empty() {
            lines.extend(markdown_lines(
                &details,
                visual.body_style,
                visual.header_style,
                width,
            ));
        }
        if let Some(error) = entry.tool_error.as_deref() {
            let error = format!(
                "Error\n{}",
                mj_core::transcript::sanitize_terminal_text(error)
            );
            lines.extend(raw_lines(&error, visual.body_style));
        }
        lines.extend(tool_patch_lines(entry, visual.body_style));
        return lines;
    }
    let source = entry_body_source(entry, mode, expanded_tool);
    let mut lines = match mode {
        TranscriptRenderMode::Rich => {
            markdown_lines(&source, visual.body_style, visual.header_style, width)
        }
        TranscriptRenderMode::Raw => raw_lines(&source, visual.body_style),
    };
    if expanded_tool || mode == TranscriptRenderMode::Raw {
        lines.extend(tool_patch_lines(entry, visual.body_style));
    }
    lines
}

fn tool_patch_lines(entry: &ChatEntry, style: Style) -> Vec<LogicalLine> {
    if entry.tool_detail_trimmed || entry.tool_diffstats.is_empty() {
        return Vec::new();
    }
    let Some(TranscriptBody::Tool { call, .. }) = entry.source.0.as_deref().map(|item| &item.body)
    else {
        return Vec::new();
    };
    let Ok(call) = call.decode() else {
        return Vec::new();
    };
    call.content
        .iter()
        .filter_map(|part| match part {
            // Live projection already stored the patch. Legacy copies can
            // supply their counts through the existing background diff job.
            ToolCallContent::Diff(diff) => mj_core::diff::stored_patch(diff),
            _ => None,
        })
        .flat_map(|patch| raw_lines(&sanitize_terminal_text(&patch.text), style))
        .collect()
}

/// The tool output, diff stats, and locations an entry's details show.
fn tool_details(entry: &ChatEntry) -> Vec<String> {
    tool_content_without_error(entry)
        .chain(&entry.tool_diffstats)
        .chain(&entry.tool_locations)
        .cloned()
        .collect()
}

/// Ordinary content must not duplicate the separately rendered raw-output
/// diagnostic, whose literal rendering is authoritative for the error.
fn tool_content_without_error<'a>(entry: &'a ChatEntry) -> impl Iterator<Item = &'a String> + 'a {
    entry
        .tool_content
        .iter()
        .filter(|content| entry.tool_error.as_deref() != Some(content.as_str()))
}

/// The text an entry's body is drawn from. Plans and an opened tool call
/// with arguments draw their own bodies and do not use it.
fn entry_body_source(entry: &ChatEntry, mode: TranscriptRenderMode, expanded_tool: bool) -> String {
    let mut details = tool_details(entry);
    if mode == TranscriptRenderMode::Raw
        && let Some(input) = &entry.tool_input
    {
        let input = serde_json::to_string_pretty(input)
            .expect("tool arguments are serializable JSON values");
        let input = mj_core::transcript::sanitize_terminal_text(&input);
        details.insert(0, format!("Input arguments\n{input}"));
    }
    if mode == TranscriptRenderMode::Raw
        && let Some(error) = entry.tool_error.as_deref()
    {
        details.push(format!(
            "Error\n{}",
            mj_core::transcript::sanitize_terminal_text(error)
        ));
    }
    let text = if entry.role == ChatRole::Tool {
        tool_display_title(&entry.text)
    } else {
        std::borrow::Cow::Borrowed(entry.text.as_str())
    };
    let mut source = match mode {
        TranscriptRenderMode::Rich if expanded_tool && entry.role == ChatRole::Tool => {
            if details.is_empty() {
                text.into_owned()
            } else {
                format!("{text}\n{}", details.join("\n"))
            }
        }
        TranscriptRenderMode::Raw if !details.is_empty() => {
            format!("{text}\n{}", details.join("\n"))
        }
        TranscriptRenderMode::Rich if !entry.tool_diffstats.is_empty() => {
            format!(
                "{}\n{}",
                entry.tool_summary.as_deref().unwrap_or(&text),
                entry.tool_diffstats.join("\n")
            )
        }
        TranscriptRenderMode::Rich if entry.role == ChatRole::Tool => entry
            .tool_summary
            .clone()
            .unwrap_or_else(|| text.into_owned()),
        _ => text.into_owned(),
    };
    if entry.leading_omitted {
        source.insert_str(0, "[… earlier content omitted …]\n");
    }
    source
}

/// The mark a transcript header draws for one entry, in the symbol set in
/// force. `mj_client::transcript::entry_glyph` keeps the Unicode marks the
/// browser projection sends; a terminal has to be able to fall back to ASCII.
fn role_glyph(entry: &ChatEntry) -> &'static str {
    let glyphs = theme::glyphs();
    match entry.role {
        ChatRole::User => glyphs.role_user,
        ChatRole::Message => glyphs.role_message,
        ChatRole::Agent => glyphs.role_agent,
        ChatRole::Thought => glyphs.role_thought,
        ChatRole::Plan => glyphs.role_plan,
        ChatRole::PlanProposal => glyphs.role_plan_proposal,
        ChatRole::System => glyphs.rule,
        ChatRole::Tool => tool_row_presentation(entry).0,
    }
}

/// A tool row's status mark, label and header style. A call that ended after
/// its turn was interrupted says so instead of "done" (R10-1).
fn tool_row_presentation(entry: &ChatEntry) -> (&'static str, &'static str, Style) {
    if entry.ended_after_interrupt {
        return (
            theme::glyphs().stopped,
            TOOL_ENDED_AFTER_INTERRUPT,
            Style::default().fg(theme::palette().muted),
        );
    }
    if entry.awaiting_approval {
        return (
            theme::glyphs().waiting,
            TOOL_AWAITING_APPROVAL,
            Style::default()
                .fg(theme::palette().session_attention)
                .add_modifier(Modifier::BOLD),
        );
    }
    tool_presentation(entry.tool_status.unwrap_or(ToolStatus::Pending))
}

pub(super) fn entry_visual(entry: &ChatEntry) -> EntryVisual {
    match entry.role {
        ChatRole::User => {
            let style = Style::default().fg(theme::palette().secondary);
            EntryVisual {
                glyph: role_glyph(entry),
                label: user_label(entry).into(),
                header_style: style,
                body_style: Style::default(),
                rail_style: style,
            }
        }
        ChatRole::Agent => {
            let style = Style::default().fg(theme::palette().accent);
            EntryVisual {
                glyph: role_glyph(entry),
                label: "Agent".into(),
                header_style: style,
                body_style: Style::default(),
                rail_style: Style::default().fg(theme::palette().border),
            }
        }
        ChatRole::Message => {
            let style = Style::default().fg(theme::palette().secondary);
            EntryVisual {
                glyph: role_glyph(entry),
                label: entry
                    .incoming_message
                    .as_ref()
                    .expect("message entry metadata")
                    .message_label(),
                header_style: style,
                body_style: Style::default(),
                rail_style: style,
            }
        }
        ChatRole::Thought => {
            let style = Style::default()
                .fg(theme::palette().muted)
                .add_modifier(Modifier::ITALIC);
            EntryVisual {
                glyph: role_glyph(entry),
                label: "Thinking".into(),
                header_style: style,
                body_style: style,
                rail_style: Style::default().fg(theme::palette().border),
            }
        }
        ChatRole::Tool => {
            let status = entry.tool_status.unwrap_or(ToolStatus::Pending);
            let (_glyph, label, style) = tool_row_presentation(entry);
            let body_style = match status {
                ToolStatus::Completed => Style::default().fg(theme::palette().muted),
                ToolStatus::Pending | ToolStatus::Running | ToolStatus::Failed => Style::default(),
            };
            EntryVisual {
                glyph: role_glyph(entry),
                label: format!("Tool{}{label}", theme::glyphs().footer_separator),
                header_style: style,
                body_style,
                rail_style: Style::default().fg(theme::palette().border),
            }
        }
        ChatRole::Plan => {
            let style = Style::default().fg(theme::palette().secondary);
            EntryVisual {
                glyph: role_glyph(entry),
                label: "Plan".into(),
                header_style: style,
                body_style: Style::default(),
                rail_style: style,
            }
        }
        ChatRole::PlanProposal => {
            let style = Style::default().fg(theme::palette().secondary);
            EntryVisual {
                glyph: role_glyph(entry),
                label: "Proposed plan".into(),
                header_style: style,
                body_style: Style::default(),
                rail_style: style,
            }
        }
        ChatRole::System => {
            let style = Style::default().fg(theme::palette().muted);
            EntryVisual {
                glyph: role_glyph(entry),
                label: "Mjolnir".into(),
                header_style: style,
                body_style: style,
                rail_style: style,
            }
        }
    }
}

pub(crate) fn tool_presentation(status: ToolStatus) -> (&'static str, &'static str, Style) {
    match status {
        ToolStatus::Pending | ToolStatus::Running => (
            theme::glyphs().running,
            "running",
            Style::default().fg(theme::palette().warning),
        ),
        ToolStatus::Completed => (
            theme::glyphs().check,
            "done",
            Style::default().fg(theme::palette().muted),
        ),
        ToolStatus::Failed => (
            theme::glyphs().failed.trim(),
            "failed",
            Style::default().fg(theme::palette().error),
        ),
    }
}

pub(crate) fn with_role_gutter(line: Line<'static>, style: Style) -> Line<'static> {
    let mut spans = Vec::with_capacity(line.spans.len() + 1);
    spans.push(Span::styled(role_gutter(), style));
    spans.extend(line.spans);
    Line::from(spans)
}

/// Drops the leading role gutter from a rendered row, for viewports that do
/// not draw the rail it belongs to.
pub(crate) fn without_role_gutter(mut line: Line<'static>) -> Line<'static> {
    if line
        .spans
        .first()
        .is_some_and(|span| span.content == role_gutter())
    {
        line.spans.remove(0);
    }
    line
}

pub(crate) fn line_is_empty(line: &Line<'_>) -> bool {
    line.spans
        .iter()
        .all(|span| span.content.trim().is_empty() || span.content.as_ref() == role_gutter())
}
