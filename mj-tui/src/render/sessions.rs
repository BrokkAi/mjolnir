use super::*;

/// Session-row rendering results that the caller folds back into the
/// combined surface's mouse hitboxes once the borrow of the session list has
/// ended.
pub(crate) struct SessionRowsRendered {
    pub(crate) session_row_areas: Vec<(usize, Rect)>,
    pub(crate) project_heading_areas: Vec<(String, Rect)>,
}

pub(crate) const PANE_SIZE_CONTROLS_WIDTH: u16 = 11;
pub(crate) const PANE_SIZE_CONTROLS_WIDTH_WITHOUT_MAXIMUM: u16 = 7;
pub(crate) const PANE_SIZE_CONTROL_WIDTH: u16 = 3;

pub(crate) fn pane_size_controls_width(maximize_enabled: bool) -> u16 {
    if maximize_enabled {
        PANE_SIZE_CONTROLS_WIDTH
    } else {
        PANE_SIZE_CONTROLS_WIDTH_WITHOUT_MAXIMUM
    }
}

/// The width left for a pane's left title after preserving the border, a gap,
/// and the currently visible right-aligned size controls.
pub(crate) fn pane_title_content_width(width: u16, maximize_enabled: bool) -> u16 {
    width.saturating_sub(2 + 1 + pane_size_controls_width(maximize_enabled))
}

pub(crate) fn displayed_pane_size(active: PaneSize, maximize_enabled: bool) -> PaneSize {
    if active == PaneSize::Maximized && !maximize_enabled {
        PaneSize::Standard
    } else {
        active
    }
}

/// The title-bar controls. Their padded backgrounds are the buttons; the
/// unstyled cells between them keep inactive controls visually distinct.
pub(crate) fn pane_size_controls(active: PaneSize, maximize_enabled: bool) -> Line<'static> {
    let active = displayed_pane_size(active, maximize_enabled);
    let mut spans = Vec::new();
    let glyphs = theme::glyphs();
    for (index, (size, glyph)) in [
        (PaneSize::Minimized, glyphs.size_minimized),
        (PaneSize::Standard, glyphs.size_standard),
        (PaneSize::Maximized, glyphs.size_maximized),
    ]
    .into_iter()
    .filter(|(size, _)| *size != PaneSize::Maximized || maximize_enabled)
    .enumerate()
    {
        if index > 0 {
            spans.push(Span::raw(" "));
        }
        let style = if size == active {
            theme::active_control()
        } else {
            theme::actionable().bg(theme::palette().surface)
        };
        spans.push(Span::styled(format!(" {glyph} "), style));
    }
    Line::from(spans).right_aligned()
}

/// Minimized panes have no right border, but keep its column as horizontal
/// rule so their controls line up with those in a fully bordered pane.
pub(crate) fn minimized_pane_size_controls(
    _focused: bool,
    maximize_enabled: bool,
) -> Line<'static> {
    let mut controls = pane_size_controls(PaneSize::Minimized, maximize_enabled);
    controls.spans.push(Span::raw(theme::glyphs().rule));
    controls
}

/// Screen rectangles occupied by the padded control chips in a bordered
/// pane's right-aligned title.
pub(crate) fn pane_size_control_areas(
    area: Rect,
    pane: SupportPane,
    maximize_enabled: bool,
) -> Vec<(SupportPane, PaneSize, Rect)> {
    let start = area
        .right()
        .saturating_sub(1)
        .saturating_sub(pane_size_controls_width(maximize_enabled));
    [PaneSize::Minimized, PaneSize::Standard, PaneSize::Maximized]
        .into_iter()
        .filter(|size| *size != PaneSize::Maximized || maximize_enabled)
        .enumerate()
        .map(|(index, size)| {
            (
                pane,
                size,
                Rect::new(
                    start.saturating_add(index as u16 * 4),
                    area.y,
                    PANE_SIZE_CONTROL_WIDTH,
                    1,
                ),
            )
        })
        .collect()
}

/// One table row of the Sessions pane, already laid out.
pub(crate) struct DrawnSessionRow {
    /// Index into `ordered_sessions()` for the session this row draws.
    session: Option<usize>,
    /// Project key of the heading this row carries, if it opens a group.
    heading: Option<String>,
    pub(super) lines: Vec<Line<'static>>,
    height: u16,
    /// Blank rows drawn under this one, to separate groups.
    spacing: u16,
}

#[derive(Debug, Clone, Copy)]
pub(crate) struct SessionRowsRenderOptions {
    summary_only: bool,
    show_project_numbers: bool,
    show_selection: bool,
}

impl SessionRowsRenderOptions {
    pub(crate) const DASHBOARD: Self = Self {
        summary_only: false,
        show_project_numbers: true,
        show_selection: true,
    };

    pub(crate) const MINIMIZED: Self = Self {
        summary_only: true,
        show_project_numbers: true,
        show_selection: true,
    };
}

impl DrawnSessionRow {
    pub(crate) fn content_height(&self) -> u16 {
        self.height
    }
}

/// Lays the pane out without drawing it, so the layout can ask how tall it
/// wants to be before it has any rows to give it.
#[cfg(test)]
pub(crate) fn drawn_session_rows(dashboard: &DashboardState, width: u16) -> Vec<DrawnSessionRow> {
    drawn_session_rows_with_options(dashboard, width, SessionRowsRenderOptions::DASHBOARD)
}

#[cfg(test)]
pub(crate) fn drawn_session_rows_with_options(
    dashboard: &DashboardState,
    width: u16,
    options: SessionRowsRenderOptions,
) -> Vec<DrawnSessionRow> {
    let layout = SessionsLayout::new(dashboard, width);
    drawn_session_rows_in_range(dashboard, &layout, options, 0..usize::MAX)
}

fn drawn_session_rows_in_range(
    dashboard: &DashboardState,
    layout: &SessionsLayout,
    options: SessionRowsRenderOptions,
    range: std::ops::Range<usize>,
) -> Vec<DrawnSessionRow> {
    let width = layout.width;
    let now_epoch_seconds = SystemTime::now()
        .duration_since(UNIX_EPOCH)
        .unwrap_or_default()
        .as_secs();
    let animation_ms = mj_chat::spinner::elapsed_ms();
    let sessions = dashboard.ordered_sessions();
    let order = dashboard.session_order();
    let targets = order.targets();
    let mut rows: Vec<DrawnSessionRow> = Vec::new();
    let mut pending_heading: Option<(String, Line<'static>)> = None;
    let mut position = 0;
    for row in order.rows() {
        match row {
            SessionsRow::ProjectHeading { key, label, number } => {
                if !range.contains(&position) {
                    continue;
                }
                let number = if options.show_project_numbers {
                    *number
                } else {
                    None
                };
                let key = key.clone();
                let label = label.clone();
                let hotkey = number.map_or_else(String::new, |number| format!("[{number}] "));
                // A heading is drawn inside the row beneath it, so the table's
                // selection index keeps counting sessions and nothing else.
                let mut spans = vec![
                    Span::styled(hotkey, theme::key_hint()),
                    Span::styled(label, theme::actionable().add_modifier(Modifier::BOLD)),
                ];
                // A folded project hides its rows, so the heading says what
                // is waiting inside it. An unfolded one shows every symbol.
                if dashboard.collapsed_project_keys.contains(&key) {
                    spans.extend(attention_badge(dashboard.project_attention_summary(&key)));
                }
                let remaining =
                    usize::from(width).saturating_sub(spans.iter().map(Span::width).sum::<usize>());
                if remaining > 2 {
                    spans.push(Span::styled(
                        format!(" {}", theme::glyphs().rule.repeat(remaining - 1)),
                        theme::border(false),
                    ));
                }
                pending_heading = Some((key, Line::from(spans)));
            }
            SessionsRow::Session { index, .. } => {
                let index = *index;
                let presentation = layout.presentation(position, options.summary_only);
                let visible = range.contains(&position);
                position += 1;
                if !visible {
                    pending_heading = None;
                    continue;
                }
                let Some(session) = sessions.get(index) else {
                    continue;
                };
                let display_name = dashboard
                    .go
                    .as_ref()
                    .map(|_| dashboard.go_conversation_title(&session.id));
                let display_name = display_name
                    .as_deref()
                    .unwrap_or_else(|| session_name(session));
                let detail = dashboard.session_details.get(&session.id);
                let reviews = dashboard.session_reviews(&session.id);
                let unreachable = dashboard.unreachable_sessions.contains(&session.id);
                // An unreachable session on a full disk says why.
                let disk_full =
                    unreachable && dashboard.session_storage_problem(&session.id).is_some();
                let attention = dashboard.attention_level(&session.id);
                let facts = SessionRowFacts {
                    detail,
                    unreachable,
                    state: session.state,
                    now_epoch_seconds,
                    attention,
                };
                let busy = dashboard.session_is_working(&session.id);
                let working_descendants = dashboard.verdict(&session.id).working_descendants;
                let spinner = busy.then(|| {
                    mj_chat::spinner::compact_frame(dashboard.config.spinner, animation_ms)
                });
                let operation = dashboard.session_operations.get(&session.id);
                let target = targets.get(index).map(String::as_str).unwrap_or_default();
                let git = dashboard.git_row_text(&session.id);
                let permission = session_permission_badge(session, operation, &dashboard.config);
                // The selection drives which conversation is on screen, so
                // the caret marks it in both forms.
                let selected = options.show_selection
                    && dashboard.selected_session_id() == Some(session.id.as_str());
                let glyphs = theme::glyphs();
                let symbol = match presentation.form {
                    SessionRowForm::Transition {
                        kind: transition,
                        failed: false,
                    } => match transition {
                        SessionTransitionKind::Starting => glyphs.starting,
                        SessionTransitionKind::Resuming => glyphs.resuming,
                        SessionTransitionKind::Moving => glyphs.moving,
                        SessionTransitionKind::Suspending | SessionTransitionKind::Stopping => {
                            glyphs.stopping
                        }
                        SessionTransitionKind::Destroying => glyphs.destroying,
                    },
                    _ => facts.status_symbol(),
                };
                let prefix = format!("{}{symbol} ", if selected { glyphs.selected } else { "  " });
                let (heading_key, heading_line) =
                    match pending_heading.take().filter(|_| presentation.heading) {
                        Some((key, line)) => (Some(key), Some(line)),
                        None => (None, None),
                    };
                let mut lines = Vec::new();
                lines.extend(heading_line);
                // The minimized pane keeps one terse row per session, so it omits CPU.
                let cpu = (!options.summary_only)
                    .then(|| dashboard.cpu_share(&session.id))
                    .flatten();
                let title_width = crate::surface_controls::session_title_width(
                    width,
                    dashboard.pin_id(&session.id),
                );
                match presentation.form {
                    SessionRowForm::Repair { hint } => {
                        lines.push(Line::styled(
                            format!("{prefix}{display_name}"),
                            Style::default().fg(theme::palette().session_error),
                        ));
                        lines.push(Line::styled(
                            "  Needs config repair",
                            Style::default().fg(theme::palette().session_error),
                        ));
                        if hint {
                            lines.push(Line::from(
                                match dashboard.first_key_label(crate::CommandId::OpenConfig) {
                                    Some(key) => {
                                        format!("  Enter for repair details · {key} settings")
                                    }
                                    None => "  Enter for repair details".to_owned(),
                                },
                            ));
                        }
                    }
                    SessionRowForm::Transition {
                        kind: transition,
                        failed: false,
                    } => {
                        lines.push(session_transition_line(
                            &prefix,
                            session,
                            display_name,
                            transition,
                            operation,
                            now_epoch_seconds,
                            target,
                            width,
                            None,
                        ));
                    }
                    SessionRowForm::Transition {
                        kind: transition,
                        failed: true,
                    } => {
                        lines.push(session_transition_line(
                            &prefix,
                            session,
                            display_name,
                            transition,
                            None,
                            now_epoch_seconds,
                            target,
                            width,
                            session.last_error.as_deref(),
                        ));
                    }
                    SessionRowForm::Expanded => {
                        expanded_session_lines(
                            &mut lines,
                            session,
                            display_name,
                            detail,
                            reviews,
                            unreachable,
                            disk_full,
                            attention,
                            dashboard.waiting_child_kind(&session.id),
                            working_descendants,
                            operation,
                            now_epoch_seconds,
                            target,
                            cpu,
                            permission,
                            width,
                            title_width,
                            &prefix,
                            spinner,
                            dashboard.config.advanced.detailed_activity_clocks,
                            git.as_deref(),
                        );
                    }
                    SessionRowForm::Compact => {
                        compact_session_lines(
                            &mut lines,
                            &prefix,
                            session,
                            display_name,
                            detail,
                            reviews,
                            unreachable,
                            disk_full,
                            attention,
                            dashboard.waiting_child_kind(&session.id),
                            working_descendants,
                            operation,
                            now_epoch_seconds,
                            target,
                            cpu,
                            permission,
                            spinner,
                            width,
                            title_width,
                        );
                    }
                }
                if presentation.outside_filter {
                    lines.push(Line::styled("  Outside filter", theme::muted()));
                }
                if selected {
                    for line in lines.iter_mut().skip(usize::from(heading_key.is_some())) {
                        line.style = theme::selection(false).patch(line.style);
                    }
                }
                let height = presentation.height();
                rows.push(DrawnSessionRow {
                    session: Some(index),
                    heading: heading_key,
                    lines,
                    height,
                    spacing: presentation.spacing,
                });
            }
        }
    }
    rows
}

/// The most of the git row text — `⎇ main ↑1 ↓2 ±4` — that fits `free` cells,
/// or `None` when not even a marker and a readable name fit.
///
/// Every session created with a managed worktree gets an `mj/<32 hex>` branch,
/// which is wider than the sidebar on its own. Giving up the whole marker there
/// also gave up the counts, which are the part that says the checkout moved, so
/// the name gives up its middle first: `⎇ mj/d45dc…0580 ±2`. The middle of a
/// generated name is what nobody reads; its start and its last few characters
/// are what tells two branches apart.
fn fit_git_row_text(git: &str, free: usize) -> Option<String> {
    /// Below this many cells an elided name says nothing worth the room.
    const NAME_FLOOR: usize = 9;
    /// Characters of the name's tail that survive the elision.
    const TAIL: usize = 4;

    if Line::raw(git).width() <= free {
        return Some(git.to_owned());
    }
    // The marker and the branch name are the first two words; a branch name
    // never contains a space. Whatever follows is the counts, kept with the
    // space that separates them.
    let (marker, rest) = git.split_once(' ')?;
    let (name, counts) = match rest.find(' ') {
        Some(at) => (&rest[..at], Some(&rest[at..])),
        None => (rest, None),
    };
    let marker_room = Line::raw(marker).width() + 1;
    let elided = |room: usize| -> Option<String> {
        if room < NAME_FLOOR {
            return None;
        }
        if Line::raw(name).width() <= room {
            return Some(name.to_owned());
        }
        // The last characters are what tell two generated names apart, so they
        // are kept and the truncated head carries the ellipsis.
        let tail = name
            .chars()
            .skip(name.chars().count().saturating_sub(TAIL))
            .collect::<String>();
        let head = truncate_to_cells(
            name,
            room.saturating_sub(Line::raw(tail.as_str()).width()),
            Truncate::PLAIN,
        );
        Some(format!("{head}{tail}"))
    };
    // The counts are worth more than the middle of the name, so they are what
    // the elision makes room for.
    if let Some(counts) = counts
        && let Some(name) = elided(free.saturating_sub(marker_room + Line::raw(counts).width()))
    {
        return Some(format!("{marker} {name}{counts}"));
    }
    elided(free.saturating_sub(marker_room)).map(|name| format!("{marker} {name}"))
}

/// The output rows an expanded session row shows for its message, kept with
/// the session's detail until that message, or what its rendering depends
/// on, changes.
///
/// Rendering a reply's markdown is the costly part of a Sessions frame, and a
/// session's message changes far less often than the pane is drawn. Each
/// frame compares the message with the one these rows were made from and
/// reuses them when nothing changed.
#[derive(Debug, Default)]
pub(crate) struct OutputPreviewCache {
    cached: std::cell::RefCell<Option<OutputPreview>>,
    /// How many times the rows were rendered, for tests to count.
    #[cfg(test)]
    pub(crate) renders: std::cell::Cell<usize>,
}

#[derive(Debug)]
struct OutputPreview {
    label: &'static str,
    message: String,
    width: usize,
    theme: mj_core::config::UiTheme,
    ascii: bool,
    rows: Vec<Line<'static>>,
}

impl OutputPreviewCache {
    /// At most two rows of `message`, after `label`, at `width` cells.
    pub(crate) fn rows(
        &self,
        label: &'static str,
        message: &str,
        width: usize,
    ) -> Vec<Line<'static>> {
        let theme = theme::current();
        let ascii = theme::ascii();
        let mut cached = self.cached.borrow_mut();
        if let Some(preview) = cached.as_ref()
            && preview.label == label
            && preview.width == width
            && preview.theme == theme
            && preview.ascii == ascii
            && preview.message == message
        {
            return preview.rows.clone();
        }
        #[cfg(test)]
        self.renders.set(self.renders.get() + 1);
        // An agent's message is summarized as one paragraph; the user's
        // prompt keeps its lines after the label.
        let text = if label.is_empty() {
            message.replace('\n', " ")
        } else {
            format!("{label}{message}")
        };
        let rows = render_agent_message_head(&text, width, 2);
        *cached = Some(OutputPreview {
            label,
            message: message.to_owned(),
            width,
            theme,
            ascii,
            rows: rows.clone(),
        });
        rows
    }
}

/// The four rows an expanded session draws: name, status and identity, and
/// two wrapped rows of the current output. The output block is always two
/// rows, even with nothing to say, so every expanded session is the same
/// height and the layout can be computed from a count.
#[allow(clippy::too_many_arguments)]
pub(crate) fn expanded_session_lines(
    lines: &mut Vec<Line<'static>>,
    session: &SessionRecord,
    display_name: &str,
    detail: Option<&SessionDetail>,
    reviews: &[RuntimeReviewView],
    unreachable: bool,
    disk_full: bool,
    attention: AttentionLevel,
    waiting_child: Option<mj_core::subagent::SubagentKind>,
    working_descendants: usize,
    operation: Option<&SessionOperationDisplay>,
    now_epoch_seconds: u64,
    target: &str,
    cpu: Option<crate::session_view::CpuShare>,
    permission: Option<Span<'static>>,
    width: u16,
    title_width: u16,
    prefix: &str,
    spinner: Option<&'static str>,
    detailed_activity_clocks: bool,
    git: Option<&str>,
) {
    let style = Style::default()
        .fg(session_band_color(attention, detail, session.state))
        .add_modifier(Modifier::BOLD);
    let name = recovery_warning_name(session, display_name.to_owned(), now_epoch_seconds);
    // The pin and ellipsis actions occupy the right of the first line only.
    // Keep the activity and output lines at the full content width so a
    // running clock and queued count remain readable in a compact pane.
    lines.push(Line::from(session_title_spans(
        prefix,
        &name,
        style,
        git,
        cpu,
        usize::from(title_width),
    )));
    lines.push(session_activity_line(
        "  ",
        session,
        detail,
        reviews,
        unreachable,
        disk_full,
        attention,
        waiting_child,
        working_descendants,
        operation,
        now_epoch_seconds,
        target,
        permission,
        spinner,
        width,
        detailed_activity_clocks,
    ));

    let (label, message, muted) = match detail.and_then(current_agent_excerpt) {
        Some(message) => ("", Some(message), false),
        None => match detail.and_then(|detail| detail.last_user_message.as_deref()) {
            Some(message) => ("You: ", Some(message), true),
            None => ("", None, false),
        },
    };
    let output_prefix = format!("  {}", theme::glyphs().role_gutter);
    let output_width = usize::from(width).saturating_sub(Line::raw(&output_prefix).width());
    let mut output = detail
        .zip(message)
        .map(|(detail, message)| detail.output_preview.rows(label, message, output_width))
        .unwrap_or_default();
    if output.is_empty() {
        output.push(Line::raw("No messages yet"));
    }
    output.resize(2, Line::default());
    for mut line in output.into_iter().take(2) {
        let mut spans = vec![Span::styled(output_prefix.clone(), theme::border(false))];
        spans.append(&mut line.spans);
        let mut line = Line::from(spans);
        line.style = if muted {
            theme::muted()
        } else {
            Style::default().fg(theme::palette().text)
        };
        lines.push(line);
    }
}

/// The fewest name cells worth showing next to a CPU figure. A name that is
/// shorter than this needs only its own width.
const MIN_NAME_CELLS_WITH_CPU: usize = 8;

/// The CPU text a row shows, or `None` below the display threshold (1.0%).
fn cpu_row_label(cpu: Option<crate::session_view::CpuShare>) -> Option<String> {
    cpu.filter(|share| share.included || share.permille >= 10)
        .map(|share| share.label())
}

/// The first row of a session: the name, the branch when there is room, and
/// the CPU figure right-justified to `title_width`, the edge the row's
/// controls leave clear. A narrow row truncates the name before it gives up
/// the CPU; the CPU goes only when the name would get fewer than
/// [`MIN_NAME_CELLS_WITH_CPU`] cells (or its own width, if shorter).
fn session_title_spans(
    prefix: &str,
    name: &str,
    style: Style,
    branch: Option<&str>,
    cpu: Option<crate::session_view::CpuShare>,
    title_width: usize,
) -> Vec<Span<'static>> {
    let prefix_width = Line::raw(prefix).width();
    let name_room = title_width.saturating_sub(prefix_width);
    let cpu = cpu_row_label(cpu).filter(|text| {
        let cpu_width = Line::raw(text.as_str()).width() + 1;
        let name_width = Line::raw(name).width();
        name_room.saturating_sub(cpu_width) >= name_width.min(MIN_NAME_CELLS_WITH_CPU)
    });
    let cpu_width = cpu
        .as_ref()
        .map_or(0, |text| Line::raw(text.as_str()).width() + 1);
    let title = truncate_to_cells(name, name_room.saturating_sub(cpu_width), Truncate::PLAIN);
    let title_cells = Line::raw(title.as_str()).width();
    let mut spans = vec![Span::styled(format!("{prefix}{title}"), style)];
    let mut used = prefix_width + title_cells;
    // The branch follows the name when the line has room before the CPU.
    if let Some(branch) = branch
        && let Some(text) = fit_git_row_text(
            branch,
            title_width
                .saturating_sub(used + cpu_width)
                .saturating_sub(2),
        )
    {
        let text = format!("  {text}");
        used += Line::raw(text.as_str()).width();
        spans.push(Span::styled(text, theme::muted()));
    }
    if let Some(cpu) = cpu {
        let pad = title_width.saturating_sub(used + Line::raw(cpu.as_str()).width());
        spans.push(Span::raw(" ".repeat(pad)));
        spans.push(Span::styled(cpu, theme::muted()));
    }
    spans
}

/// The second row of a session. Actionable state and queued work come first so
/// a narrow pane cannot hide them behind the target or profile identity.
#[allow(clippy::too_many_arguments)]
pub(crate) fn session_activity_line(
    prefix: &str,
    session: &SessionRecord,
    detail: Option<&SessionDetail>,
    reviews: &[RuntimeReviewView],
    unreachable: bool,
    disk_full: bool,
    attention: AttentionLevel,
    waiting_child: Option<mj_core::subagent::SubagentKind>,
    working_descendants: usize,
    operation: Option<&SessionOperationDisplay>,
    now_epoch_seconds: u64,
    target: &str,
    permission: Option<Span<'static>>,
    spinner: Option<&'static str>,
    width: u16,
    detailed_activity_clocks: bool,
) -> Line<'static> {
    let facts = SessionRowFacts {
        detail,
        unreachable,
        state: session.state,
        now_epoch_seconds,
        attention,
    };
    let mut status = if let Some(operation) = operation {
        let (label, started_at) = operation_status(operation);
        format!(
            "{label} {}",
            mj_client::usage_format::format_clock(now_epoch_seconds.saturating_sub(started_at))
        )
    } else if facts.state == SessionState::Error {
        "Error".to_owned()
    } else if facts.state == SessionState::Parked {
        // A sub-agent whose turn ended: idle, with its processes stopped
        // until its parent sends it more input.
        "Parked".to_owned()
    } else if session.state == SessionState::Provisioning {
        let started_at = session_updated_at_epoch_seconds(session).unwrap_or(now_epoch_seconds);
        format!(
            "Launch {}",
            mj_client::usage_format::format_clock(now_epoch_seconds.saturating_sub(started_at))
        )
    } else if facts.unreachable && disk_full {
        "Disk full".to_owned()
    } else if facts.unreachable {
        "Unreachable".to_owned()
    } else if detail.is_some_and(|d| {
        matches!(
            d.activity.state().last_known(),
            mj_core::activity::ActivityState::CheckingQuota
        )
    }) {
        "Checking quota".to_owned()
    } else if facts.needs_input() && waiting_child.is_none() {
        "Question".to_owned()
    } else if let Some(label) = review_status_label(reviews) {
        label.to_owned()
    } else if attention == AttentionLevel::Waiting {
        // Waiting with no question or review of its own: one of its Mjolnir
        // children holds an open form (see `DashboardState::attention_level`).
        // Reviewers live in their own workspace, so the row says which.
        match waiting_child {
            Some(mj_core::subagent::SubagentKind::Reviewer) => "Reviewer question",
            _ => "Sub-agent question",
        }
        .to_owned()
    } else if detail.is_some_and(|detail| {
        matches!(
            detail.activity.state().last_known(),
            mj_core::activity::ActivityState::Expecting { .. }
        )
    }) {
        "expecting the agent to continue".to_owned()
    } else if facts.state.is_active() {
        if working_descendants > 0
            && detail.is_none_or(|detail| detail.activity.is_idle(detail.current_turn_started_at))
        {
            crate::widgets::counted(working_descendants, "subagent", "subagents")
        } else {
            facts.clock(detailed_activity_clocks)
        }
    } else {
        format!("{:?}", facts.state)
    };
    let queue = detail
        .map(|detail| detail.queued_prompts.len())
        .filter(|count| *count > 0)
        .map(|count| {
            if width <= 24 {
                format!("Q{count}")
            } else {
                format!("[Q {count}]")
            }
        });
    // At the minimum sidebar width, retain both the attention marker and the
    // queue count while using a compact status word.
    if width <= 24 && status == "Unreachable" {
        status = "Offline".to_owned();
    }
    let available = usize::from(width);
    // A minimized cell's second line is reserved for activity and its queue.
    // Keep it two cells in from the pane edge so the summary reads as a
    // continuation of the title line while retaining enough room for status.
    let compact = width <= 24;
    let prefix = if compact { "  " } else { prefix };
    let queue_width = queue
        .as_ref()
        .map_or(0, |queue| Line::raw(queue.as_str()).width() + 1);
    let spinner = spinner.filter(|spinner| {
        Line::raw(prefix).width()
            + Line::raw(*spinner).width()
            + 1
            + Line::raw(status.as_str()).width()
            + queue_width
            <= available
    });
    let spinner_width = spinner.map_or(0, |spinner| Line::raw(spinner).width() + 1);
    let status = truncate_to_cells(
        &status,
        available.saturating_sub(Line::raw(prefix).width() + spinner_width + queue_width),
        Truncate::PLAIN,
    );
    let status_width = Line::raw(status.as_str()).width() + queue_width + 2;
    let identity_width = if compact {
        0
    } else {
        available.saturating_sub(Line::raw(prefix).width() + spinner_width + status_width)
    };
    let badge_text = permission
        .as_ref()
        .map_or_else(String::new, |permission| format!(" {}", permission.content));
    let badge_width = Line::raw(badge_text.as_str()).width();
    let show_permission = badge_width > 0 && identity_width >= badge_width.saturating_add(1);
    let identity_width =
        identity_width.saturating_sub(if show_permission { badge_width } else { 0 });
    let profile = operation
        .and_then(|operation| operation.resume_destination.as_ref())
        .map(|(profile, _)| profile.as_str())
        .unwrap_or(&session.last_profile);
    let (target_width, profile_width) =
        if Line::raw(target).width() + 2 + Line::raw(profile).width() <= identity_width {
            (Line::raw(target).width(), Line::raw(profile).width())
        } else {
            let half = identity_width.saturating_sub(2) / 2;
            (half, identity_width.saturating_sub(2).saturating_sub(half))
        };
    let target = truncate_to_cells(target, target_width, Truncate::PLAIN);
    let profile = truncate_to_cells(profile, profile_width, Truncate::PLAIN);
    let identity = match (target.is_empty(), profile.is_empty()) {
        (true, true) => String::new(),
        (true, false) => profile,
        (false, true) => target,
        (false, false) => format!("{target}  {profile}"),
    };
    let mut spans = vec![Span::raw(prefix.to_owned())];
    if let Some(spinner) = spinner {
        spans.push(Span::styled(format!("{spinner} "), facts.style()));
    }
    spans.push(Span::styled(
        status,
        facts.style().add_modifier(if facts.needs_input() {
            Modifier::BOLD
        } else {
            Modifier::empty()
        }),
    ));
    if let Some(queue) = queue {
        spans.push(Span::styled(
            format!(" {queue}"),
            facts.style().add_modifier(Modifier::BOLD),
        ));
    }
    if !identity.is_empty() || show_permission {
        spans.push(Span::styled(format!("  {identity}"), theme::muted()));
    }
    if show_permission && let Some(permission) = permission {
        spans.push(Span::raw(" "));
        spans.push(permission);
    }
    Line::from(spans)
}

/// Folded and minimized sessions retain a fixed two-line summary: identity on
/// the first line, then status, clock, and queued work on the second.
#[allow(clippy::too_many_arguments)]
pub(crate) fn compact_session_lines(
    lines: &mut Vec<Line<'static>>,
    prefix: &str,
    session: &SessionRecord,
    display_name: &str,
    detail: Option<&SessionDetail>,
    reviews: &[RuntimeReviewView],
    unreachable: bool,
    disk_full: bool,
    attention: AttentionLevel,
    waiting_child: Option<mj_core::subagent::SubagentKind>,
    working_descendants: usize,
    operation: Option<&SessionOperationDisplay>,
    now_epoch_seconds: u64,
    target: &str,
    cpu: Option<crate::session_view::CpuShare>,
    permission: Option<Span<'static>>,
    spinner: Option<&'static str>,
    width: u16,
    title_width: u16,
) {
    let facts = SessionRowFacts {
        detail,
        unreachable,
        state: session.state,
        now_epoch_seconds,
        attention,
    };
    let style = facts.style().add_modifier(Modifier::BOLD);
    let name = recovery_warning_name(session, display_name.to_owned(), now_epoch_seconds);
    // The pin and ellipsis actions occupy the right of the first line only;
    // retain the full width for the status line below it.
    lines.push(Line::from(session_title_spans(
        prefix,
        &name,
        style,
        None,
        cpu,
        usize::from(title_width),
    )));
    lines.push(session_activity_line(
        "  ",
        session,
        detail,
        reviews,
        unreachable,
        disk_full,
        attention,
        waiting_child,
        working_descendants,
        operation,
        now_epoch_seconds,
        target,
        permission,
        spinner,
        width,
        false,
    ));
}

/// Shared state used to derive a session's status, activity clock, and colour.
#[derive(Clone, Copy)]
pub(crate) struct SessionRowFacts<'a> {
    detail: Option<&'a SessionDetail>,
    unreachable: bool,
    state: SessionState,
    now_epoch_seconds: u64,
    /// How much this session needs a person, from the one shared ladder. The
    /// symbol and the band colour both read it, so a row cannot say one thing
    /// with its glyph and another with its colour.
    attention: AttentionLevel,
}

impl SessionRowFacts<'_> {
    /// One status symbol is used in expanded, compact, and minimized rows so
    /// lifecycle and attention state remains visible at every width.
    pub(crate) fn status_symbol(&self) -> &'static str {
        let glyphs = theme::glyphs();
        // The same scale the attention queue and the badges read, so a row
        // can never show a symbol the queue disagrees with.
        match self.attention {
            AttentionLevel::Failed => return glyphs.failed,
            AttentionLevel::Unreachable => return glyphs.unreachable,
            AttentionLevel::Waiting => return glyphs.waiting,
            AttentionLevel::Important => return glyphs.important,
            AttentionLevel::Unread => return glyphs.unread,
            AttentionLevel::Working => return glyphs.working,
            AttentionLevel::Idle | AttentionLevel::Inactive => {}
        }
        // What is left is a session that wants nothing: name the lifecycle
        // state it is in, or say how idle it is.
        match self.state {
            SessionState::Stopped => glyphs.stopped,
            SessionState::Provisioning => glyphs.starting,
            SessionState::Checkpointing => glyphs.checkpointing,
            SessionState::Closing | SessionState::StartupCleanup => glyphs.stopping,
            SessionState::Destroying => glyphs.destroying,
            SessionState::Parked => glyphs.idle,
            SessionState::Lost
            | SessionState::Error
            | SessionState::DestroyedWithDataLoss
            | SessionState::Disconnected
            | SessionState::Running => match self.detail {
                Some(detail)
                    if detail.materialized_applied_event_ordinal.is_some()
                        || detail.activity.execution.is_some()
                        || detail.activity.idle_since_ms.is_some() =>
                {
                    glyphs.idle
                }
                _ => glyphs.unknown,
            },
        }
    }

    pub(crate) fn style(&self) -> Style {
        Style::default().fg(session_band_color(self.attention, self.detail, self.state))
    }

    pub(crate) fn clock(&self, detailed: bool) -> String {
        let activity = self.detail.map(|detail| &detail.activity);
        activity.unwrap_or(&*EMPTY_ACTIVITY).display_clock(
            self.now_epoch_seconds,
            self.detail
                .and_then(|detail| detail.current_turn_started_at),
            self.detail
                .and_then(|detail| detail.current_step_started_at_ms),
            detailed,
        )
    }

    pub(crate) fn needs_input(&self) -> bool {
        self.attention == AttentionLevel::Waiting
    }
}

/// Return the moving value currently used in a session's activity line.
/// Keeping this decision beside the renderer prevents invalidation from
/// inventing a second precedence order for operation, lifecycle, and activity
/// clocks.
pub(crate) fn session_display_clock(
    dashboard: &DashboardState,
    session: &SessionRecord,
    detail: Option<&SessionDetail>,
    reviews: &[RuntimeReviewView],
    unreachable: bool,
    operation: Option<&SessionOperationDisplay>,
    now_epoch_seconds: u64,
) -> Option<String> {
    let started_at = if let Some(operation) = operation {
        Some(operation_status(operation).1)
    } else if dashboard.transition_kind(&session.id).is_some()
        || dashboard.transition_failure_kind(&session.id).is_some()
        || session.state == SessionState::Provisioning
    {
        session_updated_at_epoch_seconds(session)
    } else {
        None
    };
    if let Some(started_at) = started_at {
        return Some(mj_client::usage_format::format_clock(
            now_epoch_seconds.saturating_sub(started_at),
        ));
    }

    if session.last_error.is_some()
        || unreachable
        || dashboard.attention_level(&session.id).needs_person()
        || mj_client::review::combined_activity_label(reviews).is_some()
        || !session.state.is_active()
    {
        return None;
    }
    let detail = detail?;
    if detail.activity.is_idle(detail.current_turn_started_at)
        || matches!(
            detail.activity.execution,
            Some(mj_core::relay::RelayExecutionState::Closing)
                | Some(mj_core::relay::RelayExecutionState::Closed)
        )
    {
        return None;
    }
    let detailed = dashboard.pane_size(SupportPane::Sessions) != PaneSize::Minimized
        && dashboard.project_is_expanded(session)
        && dashboard.config.advanced.detailed_activity_clocks;
    Some(
        SessionRowFacts {
            detail: Some(detail),
            unreachable,
            state: session.state,
            now_epoch_seconds,
            attention: dashboard.attention_level(&session.id),
        }
        .clock(detailed),
    )
}

/// Select only content authored by the agent for the expanded output rows.
/// The user prompt is a fallback for the compact summary, never an agent
/// excerpt with a misleading prefix.
pub(crate) fn current_agent_excerpt(detail: &SessionDetail) -> Option<&str> {
    // A question waiting for an answer is what the session is doing now; the
    // tool call that raised it only carries the harness's internal tool name.
    if let Some(question) = detail.pending_elicitations.first() {
        return Some(&question.message);
    }
    if detail.last_agent_message_follows_last_user {
        detail
            .last_agent_message
            .as_deref()
            .or(detail.latest_agent_activity_after_last_user.as_deref())
    } else {
        detail.latest_agent_activity_after_last_user.as_deref()
    }
}

/// The target label shown for each of `sessions`, given each one's project
/// key in `projects`.
///
/// A target repeated inside one project is ambiguous on its own, so repeats
/// are numbered `[1]`, `[2]`, … in the order they appear. The Sessions order
/// keeps these labels for `ordered_sessions()`, and every Sessions
/// representation reads them from there so labels remain consistent.
pub(crate) fn session_display_targets(
    dashboard: &DashboardState,
    sessions: &[&SessionRecord],
    projects: &[String],
) -> Vec<String> {
    let keys = sessions
        .iter()
        .zip(projects)
        .map(|(session, project)| {
            (
                project.clone(),
                session_target_label(
                    &dashboard.state,
                    session,
                    dashboard.session_operations.get(&session.id),
                    &dashboard.config,
                ),
            )
        })
        .collect::<Vec<_>>();
    let mut counts = BTreeMap::<&(String, String), usize>::new();
    for key in &keys {
        *counts.entry(key).or_default() += 1;
    }
    let mut occurrences = BTreeMap::<&(String, String), usize>::new();
    keys.iter()
        .map(|key| {
            let occurrence = occurrences.entry(key).or_default();
            *occurrence += 1;
            if counts.get(key).copied().unwrap_or_default() > 1 {
                format!("{} [{}]", key.1, *occurrence)
            } else {
                key.1.clone()
            }
        })
        .collect()
}

/// One decision about which lines a session row contains.
#[derive(Clone, Copy)]
enum SessionRowForm {
    Repair {
        hint: bool,
    },
    Transition {
        kind: SessionTransitionKind,
        failed: bool,
    },
    Expanded,
    Compact,
}

#[derive(Clone, Copy)]
struct RowPresentation {
    form: SessionRowForm,
    heading: bool,
    outside_filter: bool,
    spacing: u16,
}

impl RowPresentation {
    fn height(self) -> u16 {
        let body = match self.form {
            SessionRowForm::Repair { hint } => 2 + u16::from(hint),
            SessionRowForm::Transition { .. } => 1,
            SessionRowForm::Expanded => 4,
            SessionRowForm::Compact => 2,
        };
        body + u16::from(self.heading) + u16::from(self.outside_filter)
    }
}

fn row_presentation(
    dashboard: &DashboardState,
    session: &SessionRecord,
    expanded: bool,
    minimized: bool,
    heading: bool,
) -> RowPresentation {
    let form = if dashboard
        .state
        .configuration_issue(session, &dashboard.config)
        .is_some()
    {
        SessionRowForm::Repair {
            hint: expanded && !minimized,
        }
    } else if let Some(kind) = dashboard.transition_kind(&session.id) {
        SessionRowForm::Transition {
            kind,
            failed: false,
        }
    } else if let Some(kind) = dashboard.transition_failure_kind(&session.id) {
        SessionRowForm::Transition { kind, failed: true }
    } else if expanded && !minimized {
        SessionRowForm::Expanded
    } else {
        SessionRowForm::Compact
    };
    RowPresentation {
        form,
        heading,
        outside_filter: dashboard.session_outside_filter(session),
        spacing: u16::from(expanded && !minimized),
    }
}

struct RowShape {
    full: RowPresentation,
    minimized: RowPresentation,
}

/// The Sessions pane's row decisions for both forms in one frame.
/// Only the form actually drawn builds text, and only for visible rows.
pub(crate) struct SessionsLayout {
    width: u16,
    shapes: Vec<RowShape>,
    minimized_heights: Vec<usize>,
    full_heights: Vec<usize>,
}

impl SessionsLayout {
    /// Decide each row's form, height, and spacing before the pane size is known.
    pub(crate) fn new(dashboard: &DashboardState, width: u16) -> Self {
        let sessions = dashboard.ordered_sessions();
        let mut shapes: Vec<RowShape> = Vec::new();
        let mut heading = false;
        for row in dashboard.session_order().rows() {
            match row {
                SessionsRow::ProjectHeading { .. } => {
                    if let Some(last) = shapes.last_mut() {
                        last.full.spacing = 1;
                        last.minimized.spacing = 1;
                    }
                    heading = true;
                }
                SessionsRow::Session { index, expanded } => {
                    let session = sessions[*index];
                    shapes.push(RowShape {
                        full: row_presentation(dashboard, session, *expanded, false, heading),
                        minimized: row_presentation(dashboard, session, *expanded, true, heading),
                    });
                    heading = false;
                }
            }
        }
        if let Some(last) = shapes.last_mut() {
            last.full.spacing = 0;
            last.minimized.spacing = 0;
        }
        let minimized_heights = shapes
            .iter()
            .map(|shape| usize::from(shape.minimized.height() + shape.minimized.spacing))
            .collect();
        let full_heights = shapes
            .iter()
            .map(|shape| usize::from(shape.full.height() + shape.full.spacing))
            .collect();
        Self {
            width,
            shapes,
            minimized_heights,
            full_heights,
        }
    }

    /// Content rows the minimized form wants, excluding its border.
    pub(crate) fn minimized_content_height(&self) -> u16 {
        self.minimized_heights
            .iter()
            .fold(0u16, |sum, height| sum.saturating_add(*height as u16))
    }

    /// Content rows the full form wants, including actions and excluding its border.
    pub(crate) fn content_height(&self) -> u16 {
        self.full_heights
            .iter()
            .fold(SESSION_ACTIONS_HEIGHT, |sum, height| {
                sum.saturating_add(*height as u16)
            })
    }

    fn heights(&self, minimized: bool) -> &[usize] {
        if minimized {
            &self.minimized_heights
        } else {
            &self.full_heights
        }
    }

    fn presentation(&self, position: usize, minimized: bool) -> RowPresentation {
        let shape = &self.shapes[position];
        if minimized {
            shape.minimized
        } else {
            shape.full
        }
    }
}

/// The first row to draw so that the selected row, at or below `offset`, is
/// on screen. `heights` include each row's trailing spacing; `content` is the
/// selected row's height without it.
///
/// This is ratatui's `Table` rule, which the pane used while it handed the
/// table every row: a selected row whose content fits below the rows above it
/// stays put, and otherwise the pane scrolls only until the rows through it,
/// spacing included, fit. One difference: when the selected row and its
/// spacing are taller than the pane, ratatui scrolls past it and hides it,
/// and here it stays at the top.
fn offset_showing_selected(
    mut offset: usize,
    selected: usize,
    content: usize,
    heights: &[usize],
    viewport: usize,
) -> usize {
    let above = heights[offset..selected].iter().sum::<usize>();
    if above + content <= viewport {
        return offset;
    }
    let mut occupied = above + heights[selected];
    while offset < selected && occupied > viewport {
        occupied -= heights[offset];
        offset += 1;
    }
    offset
}

/// The end of the longest contiguous set of complete session rows that fits
/// in the viewport. Heights include each table row's bottom margin.
fn visible_session_rows_end(
    layout: &SessionsLayout,
    minimized: bool,
    offset: usize,
    viewport: usize,
) -> usize {
    let heights = layout.heights(minimized);
    let mut end = offset;
    let mut used = 0usize;
    while end < heights.len() {
        let remaining = viewport.saturating_sub(used);
        let content_height = usize::from(layout.presentation(end, minimized).height());
        let row_fits = content_height <= remaining;
        if !row_fits {
            break;
        }
        // The next row must also account for the separator beneath this one.
        used += heights[end];
        end += 1;
    }
    end
}

/// The pane name the title carries when there is room for it beside a label.
const FULL_TITLE_PREFIX: &str = " Sessions · ";

/// What ends a Sessions title after its label: a closing space, or, while a
/// filter is in force, the chip that clears it (` × `, or ` x ` with ASCII
/// symbols), whose own padding takes the place of that space.
fn title_end(clear: bool) -> &'static str {
    if clear { theme::glyphs().close } else { " " }
}

/// Whether a label is short enough for the pane to keep its full name rather
/// than falling back to `S · `. Callers that want to add to the label ask this
/// first, so the pane name never loses its place to something optional.
/// `clear` says whether the title ends with the filter's clear chip.
pub(crate) fn label_keeps_full_prefix(
    label: &str,
    width: u16,
    maximize_enabled: bool,
    clear: bool,
) -> bool {
    let budget = usize::from(pane_title_content_width(width, maximize_enabled));
    FULL_TITLE_PREFIX.chars().count() + label.chars().count() + title_end(clear).chars().count()
        <= budget
}

/// A Sessions pane title, and where its filter clear chip starts, counted in
/// cells from the title's first cell, when the title shows one.
pub(crate) struct SessionsTitle {
    pub(crate) line: Line<'static>,
    pub(crate) clear_chip: Option<u16>,
}

/// The Sessions title keeps the workspace ahead of the long pane label when
/// the screen is narrow, while visible size controls retain their cells.
/// With `clear`, the label ends with the chip that clears the filter, and
/// the label gives up its cells to it first.
pub(crate) fn sessions_title(
    workspace_name: &str,
    width: u16,
    maximize_enabled: bool,
    clear: bool,
) -> SessionsTitle {
    let budget = usize::from(pane_title_content_width(width, maximize_enabled));
    if workspace_name.is_empty() {
        return SessionsTitle {
            // Padded like every other pane title when it fits; a narrow
            // minimized pane spends its few cells on letters instead.
            line: Line::raw(if " Sessions ".len() <= budget {
                " Sessions ".to_owned()
            } else {
                truncate_to_cells("Sessions", budget, Truncate::SUMMARY)
            }),
            clear_chip: None,
        };
    }
    let prefix = if label_keeps_full_prefix(workspace_name, width, maximize_enabled, clear) {
        FULL_TITLE_PREFIX
    } else {
        " S · "
    };
    let end = title_end(clear);
    let workspace_room = budget.saturating_sub(prefix.chars().count() + end.chars().count());
    let label = Span::styled(
        truncate_to_cells(workspace_name, workspace_room, Truncate::SUMMARY),
        Style::default().fg(theme::palette().muted),
    );
    let chip_start = Span::raw(prefix).width() + label.width();
    let clear_chip = (clear && chip_start + Span::raw(end).width() <= budget)
        .then(|| u16::try_from(chip_start).ok())
        .flatten();
    let end = if clear {
        Span::styled(end, theme::muted())
    } else {
        Span::raw(end)
    };
    SessionsTitle {
        line: Line::from(vec![Span::raw(prefix), label, end]),
        clear_chip,
    }
}

/// Reserve a title suffix for the sessions that want a person. At narrow
/// widths a compact form keeps that count visible while preserving the
/// Sessions label; the narrowest form is the most urgent level's own glyph.
/// The compact forms give up the filter label before they give up its clear chip.
pub(crate) fn sessions_title_with_attention(
    workspace_name: &str,
    width: u16,
    badge: Option<(AttentionLevel, usize)>,
    maximize_enabled: bool,
    clear: bool,
) -> SessionsTitle {
    let base = sessions_title(workspace_name, width, maximize_enabled, clear);
    let Some((level, count)) = badge else {
        return base;
    };
    let budget = usize::from(pane_title_content_width(width, maximize_enabled));
    let style = Style::default()
        .fg(attention_color(level))
        .add_modifier(Modifier::BOLD);
    let glyph = attention_glyph(level);
    let suffix = Span::styled(format!(" · Attention: {count}"), style);
    if base.line.width().saturating_add(suffix.width()) <= budget {
        let mut spans = base.line.spans;
        spans.push(suffix);
        return SessionsTitle {
            line: Line::from(spans),
            clear_chip: base.clear_chip,
        };
    }
    // The compact forms lead with the count. A filter still says it is on: the
    // label follows in whatever room is left, and the clear chip always ends
    // the title, so the label is what gives way first.
    let compact_forms = [
        format!(" Sessions [{glyph}{count}]"),
        format!(" {glyph}{count}"),
    ];
    for form in compact_forms {
        let lead = Span::styled(form, style);
        if !clear {
            if lead.width() <= budget {
                return SessionsTitle {
                    line: Line::from(lead),
                    clear_chip: None,
                };
            }
            continue;
        }
        let end = title_end(true);
        let end_width = Span::raw(end).width();
        if lead.width() + end_width > budget {
            continue;
        }
        let room = budget - lead.width() - end_width;
        // A separating space, then at least one cell of label.
        let label = (room >= 2 && !workspace_name.is_empty()).then(|| {
            Span::styled(
                format!(
                    " {}",
                    truncate_to_cells(workspace_name, room - 1, Truncate::SUMMARY)
                ),
                Style::default().fg(theme::palette().muted),
            )
        });
        let chip_start = lead.width() + label.as_ref().map_or(0, Span::width);
        let mut spans = vec![lead];
        spans.extend(label);
        spans.push(Span::styled(end, theme::muted()));
        return SessionsTitle {
            line: Line::from(spans),
            clear_chip: u16::try_from(chip_start).ok(),
        };
    }
    base
}

/// The Sessions pane's frame, and where its title's filter clear chip
/// starts, as [`SessionsTitle::clear_chip`] counts it.
pub(crate) fn sessions_block(
    focused: bool,
    workspace_name: &str,
    width: u16,
    size: PaneSize,
    badge: Option<(AttentionLevel, usize)>,
    maximize_enabled: bool,
    clear: bool,
) -> (Block<'static>, Option<u16>) {
    let title = sessions_title_with_attention(
        workspace_name,
        width,
        badge.filter(|_| size == PaneSize::Minimized),
        maximize_enabled,
        clear,
    );
    (
        theme::panel(focused)
            .title(title.line)
            .title(pane_size_controls(size, maximize_enabled)),
        title.clear_chip,
    )
}

/// The glyph that stands for an attention level wherever it is named: a row
/// symbol, a badge, or a pane title.
pub(crate) fn attention_glyph(level: AttentionLevel) -> &'static str {
    let glyphs = theme::glyphs();
    match level {
        AttentionLevel::Failed => glyphs.failed,
        AttentionLevel::Unreachable => glyphs.unreachable,
        AttentionLevel::Waiting => glyphs.waiting,
        AttentionLevel::Important => glyphs.important,
        AttentionLevel::Unread => glyphs.unread,
        AttentionLevel::Working => glyphs.working,
        AttentionLevel::Idle | AttentionLevel::Inactive => glyphs.idle,
    }
}

/// The colour an attention level carries: red for something broken, the
/// attention colour for something that is only waiting on a person.
pub(crate) fn attention_color(level: AttentionLevel) -> Color {
    match level {
        AttentionLevel::Failed | AttentionLevel::Unreachable => theme::palette().session_error,
        AttentionLevel::Waiting | AttentionLevel::Important | AttentionLevel::Unread => {
            theme::palette().session_attention
        }
        AttentionLevel::Working | AttentionLevel::Inactive => theme::palette().session_activity,
        AttentionLevel::Idle => theme::palette().session_idle,
    }
}

/// The ` ×1` or ` ✓3` a folded heading, a workspace tab, or the footer
/// carries: the most urgent unseen level's glyph and its session count.
pub(crate) fn attention_badge(summary: Option<(AttentionLevel, usize)>) -> Option<Span<'static>> {
    let (level, count) = summary?;
    Some(Span::styled(
        format!(" {}{count}", attention_glyph(level)),
        Style::default()
            .fg(attention_color(level))
            .add_modifier(Modifier::BOLD),
    ))
}

/// Draws the Sessions pane from the frame's layout of it, and reports the
/// per-row mouse hitboxes. The layout must be for this area's content width.
pub(crate) fn render_sessions(
    frame: &mut Frame,
    area: Rect,
    dashboard: &DashboardState,
    layout: &SessionsLayout,
) -> SessionRowsRendered {
    let content = area.inner(Margin {
        horizontal: 1,
        vertical: 1,
    });
    // Keep three cells at the right edge clear for the session ellipsis
    // control on each session's title line. The activity and output lines
    // use the full content width; a narrow sidebar must not hide their clock
    // or queued count behind the action button.
    let actions_area = Rect::new(
        content.x,
        content.y,
        content.width,
        content.height.min(SESSION_ACTIONS_HEIGHT),
    );
    let sync_line = dashboard.sessions_sync_line(content.width);
    let header_height = SESSION_ACTIONS_HEIGHT + u16::from(sync_line.is_some());
    let rows_area = Rect::new(
        content.x,
        content.y.saturating_add(header_height),
        content.width,
        content.height.saturating_sub(header_height),
    );
    debug_assert_eq!(
        layout.width, content.width,
        "the Sessions layout was made for another width"
    );
    let minimized = dashboard.sessions_minimized();
    let row_heights = layout.heights(minimized);
    let focused = dashboard.focus() == Focus::Sessions;
    let maximize_enabled = dashboard.pane_maximize_enabled(SupportPane::Sessions);
    let filter_label = dashboard.sessions_filter_label();
    // While a filter is in force, the title ends with a chip that clears it.
    let clear = dashboard.sessions_filter.is_some();
    // The count is the first thing to give up its place. Below the width that
    // keeps both, the pane name is worth more than the number.
    let filter_label = match dashboard.sessions_hidden_count() {
        0 => filter_label,
        hidden => {
            // The count leads, so the label's tail is what a narrow title cuts.
            let counted = if filter_label.is_empty() {
                format!("{hidden} hidden")
            } else {
                format!("{hidden} hidden · {filter_label}")
            };
            if label_keeps_full_prefix(&counted, area.width, maximize_enabled, clear) {
                counted
            } else {
                filter_label
            }
        }
    };
    let (block, clear_chip) = sessions_block(
        focused,
        &filter_label,
        area.width,
        dashboard.pane_size(SupportPane::Sessions),
        dashboard.sessions_attention_summary(),
        maximize_enabled,
        clear,
    );
    frame.render_widget(block, area);
    if let Some(offset) = clear_chip {
        // The title starts one cell in, after the border's corner.
        let chip_width = u16::try_from(Line::raw(theme::glyphs().close).width()).unwrap_or(0);
        crate::surface_controls::render_sessions_filter_clear(
            frame,
            Rect::new(
                area.x.saturating_add(1).saturating_add(offset),
                area.y,
                chip_width,
                area.height.min(1),
            ),
            dashboard,
        );
    }
    crate::surface_controls::render_session_buttons(frame, actions_area, dashboard);
    if let Some(line) = sync_line {
        frame.render_widget(
            Paragraph::new(line),
            Rect::new(
                content.x,
                content.y + SESSION_ACTIONS_HEIGHT,
                content.width,
                content.height.saturating_sub(SESSION_ACTIONS_HEIGHT).min(1),
            ),
        );
    }
    let selected = dashboard
        .selected_visible_index()
        .filter(|index| *index < row_heights.len());
    let viewport = usize::from(rows_area.height);
    // When the last row is taller than the pane, no page fits it and the
    // clamp allows an offset past it. The list always keeps its last row.
    let mut offset = mj_chat::components::clamp_offset_to_last_page(
        dashboard.sessions_scroll.get(),
        row_heights,
        viewport,
    )
    .min(row_heights.len().saturating_sub(1));
    // A moved selection, or none at all, ends the wheel's hold on the offset.
    let wheel_scrolled = {
        let mut held = dashboard.sessions_wheel_scrolled_from.borrow_mut();
        if selected.is_none() || held.as_deref() != dashboard.selected_session_id() {
            *held = None;
        }
        held.is_some()
    };
    let mut reveal_selected = true;
    if let Some(selected) = selected {
        let content = usize::from(layout.presentation(selected, minimized).height());
        if take_selection_recenter(dashboard, Focus::Sessions) {
            offset = mj_chat::components::centered_offset(selected, row_heights, viewport);
        } else if wheel_scrolled {
            // The wheel moved the list, not the selection, so the selected row
            // may be off screen. The table below must not scroll to it either:
            // that would put its rows out of step with the hit areas, so it
            // only marks a selection that already fits, whole, where it is.
            reveal_selected = selected >= offset
                && row_heights[offset..selected].iter().sum::<usize>() + content <= viewport;
        } else if selected < offset {
            offset = selected;
        } else {
            offset = offset_showing_selected(offset, selected, content, row_heights, viewport);
        }
    }
    let end = visible_session_rows_end(layout, minimized, offset, viewport);
    let options = if minimized {
        SessionRowsRenderOptions::MINIMIZED
    } else {
        SessionRowsRenderOptions::DASHBOARD
    };
    let drawn = drawn_session_rows_in_range(dashboard, layout, options, offset..end);
    let table = Table::new(
        drawn.iter().map(|row| {
            Row::new([Cell::from(Text::from(row.lines.clone()))])
                .height(row.content_height())
                .bottom_margin(row.spacing)
        }),
        [Constraint::Min(1)],
    );
    let mut state = TableState::default().with_selected(
        selected
            .filter(|selected| reveal_selected && *selected < end)
            .and_then(|selected| selected.checked_sub(offset)),
    );
    frame.render_stateful_widget(table, rows_area, &mut state);
    if drawn.is_empty() && row_heights.is_empty() && rows_area.height > 0 {
        let lines = if dashboard.sessions_text.is_pending() {
            vec![Line::raw("Searching conversations…")]
        } else if dashboard.sessions_filter.is_some() {
            vec![Line::raw("No sessions match · Esc clears the filter")]
        } else {
            vec![
                Line::styled("No sessions yet", theme::title(false)),
                Line::raw("Create new work or open a session."),
            ]
        };
        frame.render_widget(
            Paragraph::new(lines)
                .style(theme::muted())
                .wrap(ratatui::widgets::Wrap { trim: true }),
            rows_area,
        );
    }
    // The table scrolled only as far as it had to; remember where it settled
    // so the next frame does not scroll back to the top.
    dashboard.sessions_scroll.set(offset);

    let mut row_y = rows_area.y;
    let mut session_row_areas = Vec::new();
    let mut project_heading_areas = Vec::new();
    for row in &drawn {
        let heading_rows = u16::from(row.heading.is_some());
        if let Some(key) = row.heading.clone() {
            project_heading_areas.push((key, Rect::new(rows_area.x, row_y, rows_area.width, 1)));
        }
        if let Some(index) = row.session {
            let session_y = row_y.saturating_add(heading_rows);
            let height = row.content_height().saturating_sub(heading_rows);
            session_row_areas.push((
                index,
                Rect::new(rows_area.x, session_y, rows_area.width, height),
            ));
        }
        row_y = row_y.saturating_add(row.content_height().saturating_add(row.spacing));
    }
    render_session_scrollbar(frame, area, row_heights.len(), offset, drawn.len());

    SessionRowsRendered {
        session_row_areas,
        project_heading_areas,
    }
}

/// The single row used while a lifecycle owns a session. It deliberately
/// contains no transcript excerpt: the identity, operation, active stages,
/// and elapsed time remain stable across expanded, collapsed, and minimized
/// layouts while another session can still be selected and used.
#[allow(clippy::too_many_arguments)]
pub(crate) fn session_transition_line(
    prefix: &str,
    session: &SessionRecord,
    display_name: &str,
    transition: SessionTransitionKind,
    operation: Option<&SessionOperationDisplay>,
    now_epoch_seconds: u64,
    target: &str,
    width: u16,
    failure: Option<&str>,
) -> Line<'static> {
    let started_at = operation
        .map(|operation| {
            operation
                .active_stages
                .values()
                .copied()
                .min()
                .unwrap_or(operation.started_at_epoch_seconds)
        })
        .or_else(|| session_updated_at_epoch_seconds(session))
        .unwrap_or(now_epoch_seconds);
    let stages = operation
        .map(|operation| {
            operation
                .active_stages
                .keys()
                .map(|stage| stage.label())
                .collect::<Vec<_>>()
                .join(", ")
        })
        .filter(|stages| !stages.is_empty())
        .unwrap_or_else(|| "waiting".to_owned());
    let elapsed =
        mj_client::usage_format::format_clock(now_epoch_seconds.saturating_sub(started_at));
    let (profile, _) = operation
        .and_then(|operation| operation.resume_destination.clone())
        .unwrap_or_else(|| {
            (
                session.last_profile.clone(),
                session.target_template_id.clone(),
            )
        });
    // Lead with the name, as every other session row does. A transition row
    // is a single line, so anything after it is what truncation drops first;
    // sessions starting together on one target differ only by their names.
    // Keep the name to half the row so the stage and clock always survive.
    let content_width = usize::from(width.saturating_sub(3)).saturating_sub(prefix.chars().count());
    let name = truncate_to_cells(display_name, (content_width / 2).max(12), Truncate::PLAIN);
    let line = format!(
        "{prefix}{name}  {} · {stages} · {elapsed}  {target} · {profile}{}",
        transition.label(),
        failure.map_or_else(String::new, |error| format!(" · failed: {error}"))
    );
    Line::styled(
        truncate_to_cells(
            &line,
            usize::from(width.saturating_sub(3)),
            Truncate::SUMMARY,
        ),
        Style::default()
            .fg(if failure.is_some() {
                theme::palette().session_error
            } else {
                theme::palette().session_activity
            })
            .add_modifier(Modifier::BOLD),
    )
}

/// A session the dashboard has heard nothing operational about yet.
pub(crate) static EMPTY_ACTIVITY: std::sync::LazyLock<mj_client::usage_format::SessionActivity> =
    std::sync::LazyLock::new(mj_client::usage_format::SessionActivity::default);

/// The target a session row names, as `<target>/<project>` where the target
/// runs the project directly.
///
/// The target id is the session's own, but the project comes from whichever
/// session owns the project identity: a sub-agent child works in its parent's
/// checkout, so naming it from its own record would label every child with
/// the parent's session id.
pub(crate) fn session_target_label(
    state: &State,
    session: &SessionRecord,
    operation: Option<&SessionOperationDisplay>,
    config: &Config,
) -> String {
    let target_id = operation
        .and_then(|operation| operation.resume_destination.as_ref())
        .map(|(_, target_id)| target_id)
        .unwrap_or(&session.target_template_id);
    state
        .project_identity_session(session)
        .project_target(config, target_id)
}

pub(crate) fn session_permission_badge(
    session: &SessionRecord,
    operation: Option<&SessionOperationDisplay>,
    config: &Config,
) -> Option<Span<'static>> {
    let target_id = operation
        .and_then(|operation| operation.resume_destination.as_ref())
        .map(|(_, target_id)| target_id)
        .unwrap_or(&session.target_template_id);
    config
        .targets
        .get(target_id)
        .and_then(|target| permission_badge(target.permission_mode()))
}

pub(crate) fn permission_badge(mode: Option<PermissionMode>) -> Option<Span<'static>> {
    mode.map(|mode| match mode {
        PermissionMode::Guardian => Span::styled(
            "[G]",
            Style::default()
                .fg(theme::palette().success)
                .add_modifier(Modifier::BOLD),
        ),
        PermissionMode::Yolo => Span::styled(
            "[Y]",
            Style::default()
                .fg(theme::palette().error)
                .add_modifier(Modifier::BOLD),
        ),
    })
}

/// The targets a Targets row lists. A standard runtime whose engine was never
/// installed is not listed: the user never configured it. Any other missing
/// runtime stays, marked unavailable.
pub(crate) fn listed_capacity_targets<'a>(
    target_ids: &'a [String],
    dashboard: &'a DashboardState,
) -> impl Iterator<Item = &'a String> + 'a {
    target_ids
        .iter()
        .filter(|id| !dashboard.default_engine_missing(id))
}

pub(crate) fn capacity_target_labels(
    target_ids: &[String],
    dashboard: &DashboardState,
) -> Line<'static> {
    let config = &dashboard.config;
    let mut spans = Vec::new();
    for (index, target_id) in listed_capacity_targets(target_ids, dashboard).enumerate() {
        if index > 0 {
            spans.push(Span::raw(", "));
        }
        if dashboard.target_missing_line(target_id).is_some() {
            spans.push(Span::styled(
                format!("{target_id} (unavailable)"),
                Style::default().fg(theme::palette().muted),
            ));
            continue;
        }
        spans.push(Span::raw(target_id.clone()));
        if let Some(badge) = config
            .targets
            .get(target_id)
            .and_then(|target| permission_badge(target.permission_mode()))
        {
            spans.push(Span::raw(" "));
            spans.push(badge);
        }
    }
    Line::from(spans)
}

pub(crate) fn render_session_scrollbar(
    frame: &mut Frame,
    area: Rect,
    content_length: usize,
    position: usize,
    viewport_content_length: usize,
) {
    if let Some(geometry) =
        session_scrollbar_geometry(area, content_length, position, viewport_content_length)
    {
        render_scrollbar(frame, geometry);
    }
}

pub(crate) fn session_scrollbar_geometry(
    area: Rect,
    content_length: usize,
    position: usize,
    viewport_content_length: usize,
) -> Option<mj_chat::components::ScrollbarGeometry> {
    if area.width == 0 || content_length <= viewport_content_length {
        return None;
    }
    let track = Rect::new(
        area.right().saturating_sub(1),
        area.y.saturating_add(1),
        1,
        area.height.saturating_sub(2),
    );
    scrollbar_geometry(track, content_length, position, viewport_content_length)
}

pub(crate) fn operation_status(operation: &SessionOperationDisplay) -> (String, u64) {
    if matches!(
        operation.kind,
        SessionOperationKind::Launching
            | SessionOperationKind::Resuming
            | SessionOperationKind::Moving
    ) && !operation.active_stages.is_empty()
    {
        let label = operation
            .active_stages
            .keys()
            .map(|stage| stage.label())
            .collect::<Vec<_>>()
            .join(", ");
        let started_at = operation
            .active_stages
            .values()
            .copied()
            .min()
            .unwrap_or(operation.started_at_epoch_seconds);
        (label, started_at)
    } else {
        (
            operation.kind.label().to_owned(),
            operation.started_at_epoch_seconds,
        )
    }
}

pub(crate) fn session_updated_at_epoch_seconds(session: &SessionRecord) -> Option<u64> {
    chrono::DateTime::parse_from_rfc3339(&session.updated_at)
        .ok()?
        .timestamp()
        .try_into()
        .ok()
}

pub(crate) fn session_name(session: &SessionRecord) -> &str {
    session.listed_title()
}

/// How many cells a notice gives a session's name.
pub const NOTICE_NAME_CELLS: usize = 40;

/// A session's name as one line of at most `room` cells, cut with the
/// theme's ellipsis. A session named by its initial prompt can have a title
/// of many paragraphs; the Sessions row shows the start of it, and so does
/// every dialog and notice that names the session.
#[must_use]
pub fn fit_session_name(name: &str, room: usize) -> String {
    truncate_to_cells(name, room, Truncate::SUMMARY)
}

/// Maps the controller's review projection to the short overlay that fits in
/// every session row. The controller owns the detailed wording and verdict;
/// the TUI only compresses that authoritative view for the list.
pub(crate) fn review_status_label(reviews: &[RuntimeReviewView]) -> Option<&'static str> {
    mj_client::review::combined_activity_label(reviews)
}

/// The colour a session's summary rows carry.
///
/// A session that wants a person takes that level's colour, so the band and
/// the row symbol always agree: red for a failure or an unreachable worker,
/// the attention colour for a question or unread output. What is left is a
/// live session: blue when it is genuinely idle, amber while it or its
/// lifecycle is busy.
pub(crate) fn session_band_color(
    level: AttentionLevel,
    detail: Option<&SessionDetail>,
    state: SessionState,
) -> Color {
    if level == AttentionLevel::Idle {
        // Without a detail projection there is nothing to call idle yet.
        return if state == SessionState::Running
            && detail.is_some_and(|detail| detail.activity.is_idle(detail.current_turn_started_at))
        {
            theme::palette().session_idle
        } else {
            theme::palette().session_activity
        };
    }
    attention_color(level)
}

pub(crate) fn checkpoint_age(now_epoch_seconds: u64, checkpointed_at: &str) -> String {
    let Ok(checkpointed_at) = chrono::DateTime::parse_from_rfc3339(checkpointed_at) else {
        return "unknown".into();
    };
    let checkpointed_at = checkpointed_at.timestamp().max(0) as u64;
    let age = now_epoch_seconds.saturating_sub(checkpointed_at);
    if age < 60 {
        format!("{age}s")
    } else if age < 3_600 {
        format!("{}m", age / 60)
    } else if age < 86_400 {
        format!("{}h", age / 3_600)
    } else {
        format!("{}d", age / 86_400)
    }
}

pub(crate) fn recovery_warning_name(
    session: &SessionRecord,
    name: String,
    now_epoch_seconds: u64,
) -> String {
    if session.last_checkpoint_error.is_none() {
        return name;
    }
    match &session.checkpoint {
        Some(checkpoint) => format!(
            "{name}  {} Recovery copy {} old",
            theme::glyphs().warning,
            checkpoint_age(now_epoch_seconds, &checkpoint.created_at)
        ),
        None => format!("{name}  {} Recovery unavailable", theme::glyphs().warning),
    }
}

#[cfg(test)]
mod row_height_tests {
    use super::*;
    use crate::test_support::{dashboard_with_session, running_session};

    #[test]
    fn each_session_form_draws_its_decided_height() {
        let dashboard = dashboard_with_session(running_session());
        let forms = [
            SessionRowForm::Repair { hint: false },
            SessionRowForm::Repair { hint: true },
            SessionRowForm::Transition {
                kind: SessionTransitionKind::Moving,
                failed: false,
            },
            SessionRowForm::Transition {
                kind: SessionTransitionKind::Moving,
                failed: true,
            },
            SessionRowForm::Expanded,
            SessionRowForm::Compact,
        ];
        for minimized in [false, true] {
            for outside_filter in [false, true] {
                for form in forms {
                    let mut layout = SessionsLayout::new(&dashboard, 60);
                    let presentation = if minimized {
                        &mut layout.shapes[0].minimized
                    } else {
                        &mut layout.shapes[0].full
                    };
                    presentation.form = form;
                    presentation.outside_filter = outside_filter;
                    let expected = presentation.height();
                    let options = if minimized {
                        SessionRowsRenderOptions::MINIMIZED
                    } else {
                        SessionRowsRenderOptions::DASHBOARD
                    };
                    let rows = drawn_session_rows_in_range(&dashboard, &layout, options, 0..1);
                    assert_eq!(
                        rows[0].lines.len(),
                        usize::from(expected),
                        "minimized={minimized}, outside_filter={outside_filter}"
                    );
                }
            }
        }
    }

    /// The pane now chooses its own offset, so it must still scroll exactly
    /// as ratatui's `Table` did when it was given every row, exact fits and
    /// trailing spacing included.
    #[test]
    fn selection_scrolls_the_way_the_table_did() {
        use ratatui::Terminal;
        use ratatui::backend::TestBackend;
        // Every row of up to three lines, with or without spacing beneath.
        let shapes = [(1, 0), (1, 1), (2, 0), (2, 1), (3, 0), (3, 1)];
        let mut cases = vec![vec![]];
        for _ in 0..4 {
            cases = cases
                .into_iter()
                .flat_map(|case: Vec<(u16, u16)>| {
                    shapes.iter().map(move |shape| {
                        let mut case = case.clone();
                        case.push(*shape);
                        case
                    })
                })
                .collect();
            for case in cases.clone() {
                // The last row's spacing is not content, as in the pane.
                let mut rows = case.clone();
                rows.last_mut().unwrap().1 = 0;
                let heights = rows
                    .iter()
                    .map(|(content, spacing)| usize::from(content + spacing))
                    .collect::<Vec<_>>();
                for viewport in 3..=8u16 {
                    for start in 0..rows.len() {
                        for selected in start..rows.len() {
                            // Taller than the pane, the table would hide
                            // the selection; the pane keeps it at the top.
                            if heights[selected] > usize::from(viewport) {
                                continue;
                            }
                            let table = Table::new(
                                rows.iter().map(|(content, spacing)| {
                                    Row::new([Cell::from("x")])
                                        .height(*content)
                                        .bottom_margin(*spacing)
                                }),
                                [Constraint::Min(1)],
                            );
                            let mut state = TableState::default()
                                .with_offset(start)
                                .with_selected(Some(selected));
                            let mut terminal =
                                Terminal::new(TestBackend::new(4, viewport)).unwrap();
                            terminal
                                .draw(|frame| {
                                    frame.render_stateful_widget(table, frame.area(), &mut state);
                                })
                                .unwrap();
                            assert_eq!(
                                offset_showing_selected(
                                    start,
                                    selected,
                                    usize::from(rows[selected].0),
                                    &heights,
                                    usize::from(viewport),
                                ),
                                state.offset(),
                                "rows={rows:?} viewport={viewport} start={start} selected={selected}"
                            );
                        }
                    }
                }
            }
        }
    }
}
