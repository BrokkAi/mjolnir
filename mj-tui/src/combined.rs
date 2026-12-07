//! The combined conversation surface.
//!
//! One screen holds all of Hel's terminal UI: a Sessions pane, the transcript
//! of the conversation on screen, and the Prompt composer. Notifications sit
//! above the conversation, with Targets and Quota summaries and a shared
//! one-row footer below it.

use std::collections::BTreeMap;

use mj_chat::chat::{ActiveChat, ChatFooter, ChatRegions, ChatState};
use mj_chat::selection::{FrameSurfaces, SurfaceFrame, SurfaceId};
use mj_chat::{spinner, theme};
use mj_core::state::SessionTransitionKind;
use ratatui::Frame;
use ratatui::layout::{Constraint, Direction, Layout, Rect};
use ratatui::style::Style;
use ratatui::text::{Line, Span};
use ratatui::widgets::{Block, Borders, Paragraph, Wrap};

use crate::render::{
    MINIMUM_TERMINAL_WIDTH, NARROW_TERMINAL_WIDTH, SESSION_ACTIONS_HEIGHT, SessionsLayout,
    TerminalSizeRequirement, capacity_table_lines, capacity_table_width,
    minimized_pane_size_controls, minimized_quota_line, minimized_targets_line,
    pane_size_control_areas, pane_title_content_width, quota_pane_width, render_capacity,
    render_footer, render_modal, render_quotas, render_sessions, render_terminal_too_small,
};
use crate::resume::resume_sessions_pane;
use crate::tile_layout::PaneId;
use crate::widgets::bordered_content;
use crate::workspaces::{render_workspace_tabs, workspace_pane_height};
use crate::{DashboardState, Focus, Mode, PaneSize, SupportPane};

/// Rows the footer always keeps.
const FOOTER_HEIGHT: u16 = 1;
/// The fewest rows the transcript is worth drawing in.
const TRANSCRIPT_MINIMUM: u16 = 3;
/// A bordered composer with one row of text.
const PROMPT_MINIMUM: u16 = 3;
/// A border plus the two lines of create-or-resume guidance.
const EMPTY_PROMPT_HEIGHT: u16 = 4;
/// A bordered pane with one row of content.
const PANE_MINIMUM: u16 = 3;
/// The one-row form Targets and Quota collapse to.
const SUMMARY_ROW: u16 = 1;
/// Upper bound for midsize support panes: nine content rows and two border rows.
const STANDARD_SUPPORT_PANE_HEIGHT: u16 = 11;

/// The stacked sidebar's floor: the workspace pane at its own minimum above
/// Sessions' minimum frame, the project heading and one session row.
const SIDEBAR_MINIMUM: u16 = PANE_MINIMUM + PANE_MINIMUM + 2;

/// The terminal height at or above which the minimized Sessions list gets its
/// taller five-row cap; below it the list is capped at two rows. Compact
/// summaries occupy two lines, so the returned value is a content height.
const TALL_TERMINAL_HEIGHT: u16 = 40;

/// Width of the Sessions sidebar for an explicit pane size. The final half
/// width bound keeps the conversation visible on narrow terminals even when a
/// clamped size would otherwise be wider than the available screen.
fn sessions_sidebar_width(width: u16, size: PaneSize) -> u16 {
    match size {
        PaneSize::Minimized => 20,
        PaneSize::Standard => (width / 3).clamp(40, 80),
        PaneSize::Maximized => (width / 2).clamp(40, 100),
    }
    .min(width / 2)
}

/// How many content lines the minimized Sessions list can show. Short and
/// tall terminals retain the existing two- and five-entry caps respectively;
/// each compact entry now occupies two lines.
pub(crate) fn minimized_session_rows(frame_height: u16, content_height: usize) -> u16 {
    let required = content_height.max(1).try_into().unwrap_or(u16::MAX);
    let cap = if frame_height >= TALL_TERMINAL_HEIGHT {
        10
    } else {
        4
    };
    required.min(cap)
}

/// The height the composer settles at: its desired height, but never below
/// [`PROMPT_MINIMUM`] and never above a third of the frame.
fn prompt_target(desired_prompt: u16, frame_height: u16) -> u16 {
    let ceiling = (frame_height / 3).max(PROMPT_MINIMUM);
    desired_prompt.clamp(PROMPT_MINIMUM, ceiling)
}

/// How tall one band wants to be and how short it may get.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
struct PaneBand {
    minimum: u16,
    full: u16,
    cap: u16,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
struct PaneDimensions {
    minimized: u16,
    full: u16,
    standard_cap: u16,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
struct CombinedHeights {
    sessions: u16,
    transcript: u16,
    prompt: u16,
    targets: u16,
    quota: u16,
    notifications: u16,
    footer: u16,
}

impl CombinedHeights {
    fn pane(self, pane: SupportPane) -> u16 {
        match pane {
            SupportPane::Sessions => self.sessions,
            SupportPane::Targets => self.targets,
            SupportPane::Quota => self.quota,
            SupportPane::Notifications => self.notifications,
        }
    }
}

/// What the conversation needs besides the transcript's own minimum.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
struct UpperNeeds {
    /// The composer's preferred height.
    desired_prompt: u16,
    /// Rows that transcript and composer together keep so the stacked
    /// Sessions sidebar (workspaces plus one session row) stays usable;
    /// zero when Sessions has its own band or sits beside the support panes.
    sidebar_floor: u16,
}

impl UpperNeeds {
    /// Rows the transcript and composer keep whatever the support panes ask.
    fn upper_minimum(self) -> u16 {
        (TRANSCRIPT_MINIMUM + PROMPT_MINIMUM).max(self.sidebar_floor)
    }
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
enum CombinedAllocation {
    Fits(CombinedHeights),
    TooSmall { required_frame_height: u16 },
}

/// Divides the frame between the seven bands.
///
/// Every band starts at its minimum, and the surplus is then spent in a fixed
/// order: the composer first, because it is where the user is typing; then
/// workspace growth in the stacked Sessions band; then the one maximized pane;
/// then Standard Sessions, Targets, Quota and Notifications. The transcript
/// takes whatever is left. Focus never participates.
fn allocate_combined_heights(
    frame_height: u16,
    sessions: PaneBand,
    targets: PaneBand,
    quota: PaneBand,
    notifications: PaneBand,
    upper: UpperNeeds,
    sizes: [(SupportPane, PaneSize); 4],
) -> CombinedAllocation {
    let other_minimum = sessions
        .minimum
        .saturating_add(TRANSCRIPT_MINIMUM)
        .saturating_add(PROMPT_MINIMUM)
        .saturating_add(targets.minimum)
        .saturating_add(quota.minimum)
        .saturating_add(FOOTER_HEIGHT);
    // A form's readable height is a preference above the notification
    // band's structural minimum. Spend only the space this frame has left;
    // a newly attached question must not turn a usable dashboard into a
    // resize screen. Minimized bands retain their existing one-row minimum.
    let notification_floor = notifications
        .minimum
        .min(if sizes[3].1 == PaneSize::Minimized {
            notifications.minimum
        } else {
            PANE_MINIMUM
        });
    // The sidebar floor is spent from the frame's spare rows, never from what
    // the frame needs to fit: a short frame keeps its Sessions rows before the
    // notification band reaches its fixed height, but never becomes "too small"
    // because of them.
    let spare = frame_height.saturating_sub(other_minimum.saturating_add(notification_floor));
    let sidebar_extra = upper
        .upper_minimum()
        .saturating_sub(TRANSCRIPT_MINIMUM + PROMPT_MINIMUM)
        .min(spare);
    let other_minimum = other_minimum.saturating_add(sidebar_extra);
    let notification_minimum = notifications.minimum.min(
        frame_height
            .saturating_sub(other_minimum)
            .max(notification_floor),
    );
    let required = other_minimum.saturating_add(notification_minimum);
    if frame_height < required {
        return CombinedAllocation::TooSmall {
            required_frame_height: required,
        };
    }
    let mut heights = CombinedHeights {
        sessions: sessions.minimum,
        transcript: TRANSCRIPT_MINIMUM,
        prompt: PROMPT_MINIMUM,
        targets: targets.minimum,
        quota: quota.minimum,
        notifications: notification_minimum,
        footer: FOOTER_HEIGHT,
    };
    let mut surplus = frame_height.saturating_sub(required);
    let grow = |current: &mut u16, want: u16, surplus: &mut u16| {
        let step = (*surplus).min(want.saturating_sub(*current));
        *current = current.saturating_add(step);
        *surplus = surplus.saturating_sub(step);
    };
    let prompt_goal = prompt_target(upper.desired_prompt, frame_height);
    // The sidebar's rows come out of the composer and transcript together, so
    // the composer's growth counts toward them: only what it leaves goes to
    // the transcript, and everything else competes for the rest of the surplus
    // as if no floor existed.
    let mut sidebar_rows = sidebar_extra;
    grow(&mut heights.prompt, prompt_goal, &mut sidebar_rows);
    heights.transcript = heights.transcript.saturating_add(sidebar_rows);
    grow(&mut heights.prompt, prompt_goal, &mut surplus);
    if sizes[0].1 == PaneSize::Minimized {
        // Compact session rows stay fixed; only the workspace viewport can
        // grow beyond the stacked band's minimum.
        grow(
            &mut heights.sessions,
            sessions.full.min(sessions.cap),
            &mut surplus,
        );
    }
    {
        let mut grow_pane = |pane: SupportPane, surplus: &mut u16| match pane {
            SupportPane::Sessions => grow(
                &mut heights.sessions,
                sessions.full.min(sessions.cap),
                surplus,
            ),
            SupportPane::Targets => {
                grow(&mut heights.targets, targets.full.min(targets.cap), surplus)
            }
            SupportPane::Quota => grow(&mut heights.quota, quota.full.min(quota.cap), surplus),
            SupportPane::Notifications => grow(
                &mut heights.notifications,
                notifications.full.min(notifications.cap),
                surplus,
            ),
        };
        if let Some((pane, _)) = sizes.iter().find(|(_, size)| *size == PaneSize::Maximized) {
            grow_pane(*pane, &mut surplus);
        }
        for (pane, size) in sizes {
            if size == PaneSize::Standard {
                grow_pane(pane, &mut surplus);
            }
        }
    }
    heights.transcript = heights.transcript.saturating_add(surplus);
    CombinedAllocation::Fits(heights)
}

/// Whether making each pane Maximized would give it more rows than Standard
/// at this frame size. Maximized is exclusive, so the hypothetical maximum
/// demotes any other maximum before running the same allocator used to draw
/// the frame.
/// The live layout and maximize probes use the same form-height reservation.
fn support_bands(
    dimensions: [(SupportPane, PaneDimensions); 4],
    sizes: [(SupportPane, PaneSize); 4],
    notification_minimum: Option<u16>,
    frame_height: u16,
    reserved_above: u16,
) -> [PaneBand; 4] {
    let mut bands: [PaneBand; 4] = std::array::from_fn(|index| {
        let (pane, dimensions) = dimensions[index];
        let mut band = sized_band(
            sizes[index].1,
            dimensions.minimized,
            dimensions.full,
            dimensions.standard_cap,
        );
        if pane == SupportPane::Notifications {
            match sizes[index].1 {
                // A Standard Notifications band is content-independent: cards
                // and forms appear and vanish without moving any other band.
                PaneSize::Standard => {}
                // Maximized still grows to the content, with the form's
                // readable minimum reserved.
                PaneSize::Maximized => {
                    if let Some(minimum) = notification_minimum {
                        band.minimum = minimum;
                    }
                }
                PaneSize::Minimized => {}
            }
        }
        band
    });
    // A Standard Notifications band is content-independent: cards and forms
    // appear and vanish without moving any other band. Its height is its cap
    // where the frame has room, and what the frame leaves after the other
    // bands' minimums and `reserved_above` (footer, Sessions, and the
    // transcript and composer's floor) where it does not. Either way it
    // depends on the frame and the pane sizes, never on the cards.
    if sizes[3].1 == PaneSize::Standard {
        let others = bands[1].minimum.saturating_add(bands[2].minimum);
        let room = frame_height
            .saturating_sub(reserved_above)
            .saturating_sub(others);
        let height = dimensions[3].1.standard_cap.min(room).max(PANE_MINIMUM);
        bands[3] = PaneBand {
            minimum: height,
            full: height,
            cap: height,
        };
    }
    bands
}

/// Rows the bands other than Targets, Quota and Notifications keep: the
/// footer, a stacked Sessions band, and the upper band's floor.
fn reserved_above_support(sessions: PaneBand, upper: UpperNeeds) -> u16 {
    FOOTER_HEIGHT
        .saturating_add(sessions.minimum)
        .saturating_add(upper.upper_minimum())
}

fn maximized_pane_is_effective(
    frame_height: u16,
    dimensions: [(SupportPane, PaneDimensions); 4],
    sessions: PaneBand,
    upper: UpperNeeds,
    sizes: [(SupportPane, PaneSize); 4],
    notification_minimum: Option<u16>,
) -> [(SupportPane, bool); 4] {
    let bands = dimensions;
    let reserved_above = reserved_above_support(sessions, upper);
    std::array::from_fn(|index| {
        let (pane, _) = bands[index];
        let standard_sizes = sizes_with_pane_size(sizes, pane, PaneSize::Standard);
        let maximum_sizes = sizes_with_pane_size(sizes, pane, PaneSize::Maximized);
        let standard_bands = support_bands(
            dimensions,
            standard_sizes,
            notification_minimum,
            frame_height,
            reserved_above,
        );
        let maximum_bands = support_bands(
            dimensions,
            maximum_sizes,
            notification_minimum,
            frame_height,
            reserved_above,
        );
        let effective = match (
            allocate_combined_heights(
                frame_height,
                sessions,
                standard_bands[1],
                standard_bands[2],
                standard_bands[3],
                upper,
                standard_sizes,
            ),
            allocate_combined_heights(
                frame_height,
                sessions,
                maximum_bands[1],
                maximum_bands[2],
                maximum_bands[3],
                upper,
                maximum_sizes,
            ),
        ) {
            (CombinedAllocation::Fits(standard), CombinedAllocation::Fits(maximum)) => {
                maximum.pane(pane) > standard.pane(pane)
            }
            // Both allocations use the same minimum requirements, so this is
            // only defensive if that invariant changes later.
            _ => false,
        };
        (pane, effective)
    })
}

fn sizes_with_pane_size(
    sizes: [(SupportPane, PaneSize); 4],
    pane: SupportPane,
    size: PaneSize,
) -> [(SupportPane, PaneSize); 4] {
    let mut adjusted = sizes;
    if size == PaneSize::Maximized {
        for (candidate, candidate_size) in &mut adjusted {
            if *candidate != pane && *candidate_size == PaneSize::Maximized {
                *candidate_size = PaneSize::Standard;
            }
        }
    }
    for (candidate, candidate_size) in &mut adjusted {
        if *candidate == pane {
            *candidate_size = size;
        }
    }
    adjusted
}

fn sized_band(size: PaneSize, minimized_height: u16, full: u16, standard_cap: u16) -> PaneBand {
    match size {
        PaneSize::Minimized => PaneBand {
            minimum: minimized_height,
            full: minimized_height,
            cap: minimized_height,
        },
        PaneSize::Standard => PaneBand {
            minimum: PANE_MINIMUM,
            full,
            cap: standard_cap.max(PANE_MINIMUM),
        },
        PaneSize::Maximized => PaneBand {
            minimum: PANE_MINIMUM,
            full,
            cap: full.max(PANE_MINIMUM),
        },
    }
}

fn support_panes_fit(content_width: u16, dashboard: &DashboardState) -> bool {
    capacity_table_width(dashboard).max(quota_pane_width(dashboard)) <= content_width
}

/// Draws the whole combined surface: Sessions, the conversation, Prompt,
/// Targets, Quota, the footer, and any modal over the top.
///
/// `chats` holds every warm conversation, keyed by session id; the panes of
/// the conversation layout pick the ones on screen out of it.
/// `opening_panes` says which pane is waiting for which session's attach, so
/// a pane draws nothing for a session it has not finished opening.
/// `transcript_selected` says the selection engine still owns a selection on
/// the transcript, so its row space has to stay frozen for this frame.
///
/// Reports the sessions whose conversations this frame actually drew, which
/// is what the read receipts follow.
pub fn render_combined(
    frame: &mut Frame,
    dashboard: &mut DashboardState,
    chats: &mut BTreeMap<String, ActiveChat>,
    opening_panes: &BTreeMap<PaneId, String>,
    transcript_selected: bool,
) -> Vec<String> {
    render_combined_with_chat_access(
        frame,
        dashboard,
        chats,
        opening_panes,
        transcript_selected,
        &|_, _| true,
    )
}

/// Draws conversations only when their attachment owner grants the pane access.
/// Warm chats can still serve Notifications while a conversation is cancelled.
pub fn render_combined_with_chat_access(
    frame: &mut Frame,
    dashboard: &mut DashboardState,
    chats: &mut BTreeMap<String, ActiveChat>,
    opening_panes: &BTreeMap<PaneId, String>,
    transcript_selected: bool,
    can_show: &dyn Fn(PaneId, &str) -> bool,
) -> Vec<String> {
    render_combined_with_theme_and_symbols(
        frame,
        dashboard,
        chats,
        ConversationAccess {
            opening: opening_panes,
            can_show,
        },
        transcript_selected,
        theme::effective_theme(dashboard.config.theme),
        theme::symbols_for(dashboard.config.advanced.symbols),
    )
}

#[derive(Clone, Copy)]
struct ConversationAccess<'a> {
    opening: &'a BTreeMap<PaneId, String>,
    can_show: &'a dyn Fn(PaneId, &str) -> bool,
}

#[cfg(test)]
pub(crate) fn render_combined_for_test(
    frame: &mut Frame,
    dashboard: &mut DashboardState,
    chats: &mut BTreeMap<String, ActiveChat>,
    opening_panes: &BTreeMap<PaneId, String>,
    transcript_selected: bool,
) -> Vec<String> {
    dashboard.quota_providers.settle();
    // Golden output defaults to Unicode; cases can request ASCII in config.
    let symbols = dashboard
        .config
        .advanced
        .symbols
        .unwrap_or(theme::SymbolSet::Unicode);
    render_combined_with_theme_and_symbols(
        frame,
        dashboard,
        chats,
        ConversationAccess {
            opening: opening_panes,
            can_show: &|_, _| true,
        },
        transcript_selected,
        // Golden output is independent of NO_COLOR and of the terminal.
        theme::resolve(dashboard.config.theme, false, None).theme,
        symbols,
    )
}

/// Draws the combined surface with a theme already selected by the caller.
///
/// This is useful for deterministic captures and tests. Interactive callers
/// should use [`render_combined`] so `NO_COLOR` can override configuration.
pub fn render_combined_with_theme(
    frame: &mut Frame,
    dashboard: &mut DashboardState,
    chats: &mut BTreeMap<String, ActiveChat>,
    opening_panes: &BTreeMap<PaneId, String>,
    transcript_selected: bool,
    selected_theme: theme::UiTheme,
) -> Vec<String> {
    let symbols = theme::symbols_for(dashboard.config.advanced.symbols);
    render_combined_with_theme_and_symbols(
        frame,
        dashboard,
        chats,
        ConversationAccess {
            opening: opening_panes,
            can_show: &|_, _| true,
        },
        transcript_selected,
        selected_theme,
        symbols,
    )
}

fn render_combined_with_theme_and_symbols(
    frame: &mut Frame,
    dashboard: &mut DashboardState,
    chats: &mut BTreeMap<String, ActiveChat>,
    access: ConversationAccess<'_>,
    transcript_selected: bool,
    selected_theme: theme::UiTheme,
    symbols: theme::SymbolSet,
) -> Vec<String> {
    if let Some(error) = dashboard.quota_providers.poll(&dashboard.config) {
        dashboard.notices.set(error);
    }
    dashboard.rendered_failure_dismissals.clear();
    theme::with_theme(selected_theme, || {
        theme::with_symbols(symbols, || {
            let drawn =
                render_combined_themed(frame, dashboard, chats, access, transcript_selected);
            // Dialog titles, hints and notices spell marks like `·` and `…`
            // as literal text; ASCII mode folds whatever the glyph table did
            // not already draw.
            if theme::ascii() {
                theme::fold_buffer_to_ascii(frame.buffer_mut());
            }
            drawn
        })
    })
}

fn render_combined_themed(
    frame: &mut Frame,
    dashboard: &mut DashboardState,
    chats: &mut BTreeMap<String, ActiveChat>,
    access: ConversationAccess<'_>,
    transcript_selected: bool,
) -> Vec<String> {
    dashboard.rebuild_palette_entries();
    dashboard.reset_component_geometry();
    dashboard.begin_surface_frame();
    let notification = dashboard.notification_form_session();
    let notification_changed = dashboard.notification_presentation_changed();
    for chat in chats.values_mut() {
        if notification_changed || notification.as_deref() != Some(chat.session_id()) {
            chat.cancel_elicitation_pointer_in(mj_chat::chat::ElicitationSurface::Notification);
        }
        if !dashboard.chat_input_available(chat.session_id()) {
            chat.cancel_component_pointer();
        }
        chat.reset_component_geometry();
    }
    // Before any layout reads the pane sizes, so a card arriving or resolving
    // changes this frame's layout rather than the next one's.
    let notification_entries = dashboard.notification_entries();
    dashboard.sync_notification_visibility(notification_entries.len());
    dashboard.pane_areas = None;
    dashboard.notifications_area = None;
    dashboard.clear_workspace_tab_areas();
    dashboard.workspace_pane_area = None;
    dashboard.session_row_areas.clear();
    dashboard.project_heading_areas.clear();
    dashboard.pane_size_control_areas.clear();
    dashboard.frame_surfaces.clear();
    dashboard.conversation_pane_areas.clear();
    dashboard.conversation_area = None;
    let mut area = frame.area();
    frame.render_widget(Block::default().style(theme::base()), area);
    if dashboard.go.is_some() {
        let lines = dashboard
            .go_context()
            .into_iter()
            .map(Line::raw)
            .collect::<Vec<_>>();
        let paragraph = Paragraph::new(lines)
            .style(theme::muted())
            .wrap(Wrap { trim: false });
        let height = (paragraph.line_count(area.width.max(1)) as u16).min(area.height);
        frame.render_widget(paragraph, Rect::new(area.x, area.y, area.width, height));
        area.y += height;
        area.height = area.height.saturating_sub(height);
    }
    if area.width < NARROW_TERMINAL_WIDTH {
        dashboard.workspace_scrollbar.clear();
        render_terminal_too_small(
            frame,
            area,
            TerminalSizeRequirement::Width(NARROW_TERMINAL_WIDTH),
        );
        dashboard.end_surface_frame();
        if dashboard.away_dialog().is_some() {
            render_modal(frame, area, dashboard);
        }
        return Vec::new();
    }
    // Below the sidebar width the compact Sessions list stacks above
    // Notifications and the conversation.
    let narrow = area.width < MINIMUM_TERMINAL_WIDTH;
    dashboard.narrow_layout.set(narrow);
    dashboard.resume_sessions_area = match &dashboard.mode {
        Mode::ResumeDialog(dialog) => Some(resume_sessions_pane(
            area,
            dialog.has_preview(dashboard.resume_rows()),
        )),
        _ => None,
    };

    let sidebar_width = if narrow {
        area.width
    } else {
        sessions_sidebar_width(area.width, dashboard.pane_size(SupportPane::Sessions))
    };
    let sidebar_right =
        !narrow && dashboard.config.sessions_side == mj_core::config::SessionsSide::Right;
    // Stacked, the sidebar's band height is only known once the bands are
    // allocated; the content area's top is moved down then.
    let content_area = if narrow {
        area
    } else {
        Rect::new(
            area.x + if sidebar_right { 0 } else { sidebar_width },
            area.y,
            area.width.saturating_sub(sidebar_width),
            area.height,
        )
    };
    let sidebar_area = Rect::new(
        if sidebar_right {
            content_area.right()
        } else {
            area.x
        },
        area.y,
        sidebar_width,
        area.height.saturating_sub(FOOTER_HEIGHT),
    );
    let workspace_target = workspace_pane_height(dashboard, sidebar_area.width);
    let selected_transition = dashboard
        .current_session_id()
        .and_then(|id| dashboard.state.sessions.get(id))
        .and_then(|session| {
            dashboard
                .transition_kind(&session.id)
                .map(|kind| (session.id.clone(), kind, false))
                .or_else(|| {
                    dashboard
                        .transition_failure_kind(&session.id)
                        .map(|kind| (session.id.clone(), kind, true))
                })
        });
    // With no conversation the prompt band holds the two-line guidance that
    // stands in for a composer, so it asks for the rows to show both. A
    // retiring transition uses only the compact status panel. A
    // Starting/Resuming/Moving transition or an in-flight attach parks the real
    // composer in the band (the standby prompt), whose height grows with the
    // wrapped draft exactly like an attached chat's.
    let selected_session_id = dashboard.current_session_id().map(str::to_owned);
    // Pane widths do not depend on the band's height, so they can be measured
    // before the bands are allocated — which is what the composer heights the
    // allocation needs are measured against.
    let focused_pane = dashboard.focused_pane();
    let pane_widths = dashboard
        .conversation_panes(Rect::new(
            content_area.x,
            content_area.y,
            content_area.width,
            area.height,
        ))
        .into_iter()
        .map(|pane| (pane.id, pane.rect.width))
        .collect::<BTreeMap<_, _>>();
    let focused_width = pane_widths
        .get(&focused_pane)
        .copied()
        .unwrap_or(content_area.width);
    let focused_chat_session = focused_chat_on_screen(dashboard, chats, access);
    let standby_drawn = match &selected_transition {
        Some((_, kind, failed)) => !failed && DashboardState::transition_accepts_prompts(*kind),
        None => {
            focused_chat_session.is_none()
                && selected_session_id
                    .as_deref()
                    .is_some_and(|session_id| dashboard.opening_session() == Some(session_id))
        }
    };
    let focused_desired_prompt =
        if standby_drawn && let Some(session_id) = selected_session_id.as_deref() {
            dashboard
                .standby_prompt_mut(session_id)
                .desired_prompt_height(focused_width)
        } else if selected_transition.is_some() {
            PROMPT_MINIMUM
        } else {
            focused_chat_session
                .as_deref()
                .and_then(|session_id| chats.get(session_id))
                .map_or(EMPTY_PROMPT_HEIGHT, |chat| {
                    chat.desired_prompt_height(focused_width)
                })
        };
    // The band has to hold the tallest composer the panes want, because every
    // pane's prompt is carved out of the one band.
    let other_panes = dashboard
        .navigation
        .sessions()
        .iter()
        .filter(|(pane, _)| **pane != focused_pane)
        .map(|(pane, id)| (*pane, id.clone()))
        .collect::<Vec<_>>();
    let mut desired_prompt = focused_desired_prompt;
    let mut desired_by_pane = BTreeMap::from([(focused_pane, focused_desired_prompt)]);
    for (pane, session_id) in other_panes {
        let Some(width) = pane_widths.get(&pane) else {
            continue;
        };
        let parked = dashboard
            .transition_kind(&session_id)
            .is_some_and(DashboardState::transition_accepts_prompts)
            || access.opening.get(&pane) == Some(&session_id);
        let height = if !(access.can_show)(pane, &session_id) {
            EMPTY_PROMPT_HEIGHT
        } else if parked {
            dashboard
                .standby_prompt_mut(&session_id)
                .desired_prompt_height(*width)
        } else {
            chats.get(&session_id).map_or(EMPTY_PROMPT_HEIGHT, |chat| {
                chat.desired_prompt_height(*width)
            })
        };
        desired_prompt = desired_prompt.max(height);
        desired_by_pane.insert(pane, height);
    }
    let sizes = [
        (
            SupportPane::Sessions,
            if narrow {
                PaneSize::Minimized
            } else {
                dashboard.pane_size(SupportPane::Sessions)
            },
        ),
        (
            SupportPane::Targets,
            dashboard.pane_size(SupportPane::Targets),
        ),
        (SupportPane::Quota, dashboard.pane_size(SupportPane::Quota)),
        (
            SupportPane::Notifications,
            dashboard.pane_size(SupportPane::Notifications),
        ),
    ];
    // The Sessions pane is as wide as the sidebar; its rows are laid out
    // once, for both the sizes asked here and the draw below.
    let sessions_layout = SessionsLayout::new(dashboard, sidebar_area.width.saturating_sub(2));
    // Targets, Profiles and Notifications use the full terminal width when
    // the conversation column is too narrow for the support panes.
    let supports_adjacent = !narrow && support_panes_fit(content_area.width, dashboard);
    let notification_width = if supports_adjacent {
        content_area.width
    } else {
        area.width
    };
    dashboard.sync_notification_selection(notification_entries.first());
    let notification_text = notification_entries
        .first()
        .map_or_else(String::new, |entry| {
            dashboard.selected_notification_text(entry)
        });
    let notification_minimum = dashboard
        .notification_form_content_session()
        .and_then(|session| chats.get(&session))
        .and_then(|chat| chat.elicitation_minimum_height(notification_width.saturating_sub(4)))
        .map(|height| height.saturating_add(4)); // Card borders, header, buttons.
    let notification_full = notification_entries.first().map_or(PANE_MINIMUM, |entry| {
        if let Some(chat) = dashboard
            .notification_form_content_session()
            .and_then(|session| chats.get(&session))
            && let Some(height) = chat.elicitation_height(notification_width.saturating_sub(4))
        {
            return height.saturating_add(4);
        }
        let lines = Paragraph::new(notification_text.as_str())
            .wrap(Wrap { trim: false })
            .line_count(notification_width.saturating_sub(4).max(1));
        u16::try_from(lines)
            .unwrap_or(u16::MAX)
            .saturating_add(8 + u16::from(entry.target.is_none()))
    });
    let proportional_support_height = area.height / 4;
    let dimensions = [
        (
            SupportPane::Sessions,
            PaneDimensions {
                minimized: minimized_session_rows(
                    area.height,
                    sessions_layout.minimized_content_height().into(),
                )
                .saturating_add(
                    SESSION_ACTIONS_HEIGHT + u16::from(dashboard.sessions_sync_label().is_some()),
                )
                .saturating_add(2),
                full: sessions_layout
                    .content_height()
                    .saturating_add(2 + u16::from(dashboard.sessions_sync_label().is_some())),
                standard_cap: area.height / 3,
            },
        ),
        (
            SupportPane::Targets,
            PaneDimensions {
                minimized: SUMMARY_ROW,
                full: table_height(capacity_table_lines(dashboard)),
                standard_cap: proportional_support_height.min(STANDARD_SUPPORT_PANE_HEIGHT),
            },
        ),
        (
            SupportPane::Quota,
            PaneDimensions {
                minimized: SUMMARY_ROW,
                full: (crate::render::quota_content_height(dashboard) + 2).min(u16::MAX as usize)
                    as u16,
                standard_cap: proportional_support_height.min(STANDARD_SUPPORT_PANE_HEIGHT),
            },
        ),
        (
            SupportPane::Notifications,
            PaneDimensions {
                minimized: SUMMARY_ROW,
                full: notification_full,
                // Nine rows fit one line of notification text and the reply
                // controls. Standard is fixed at this cap (its minimum, full
                // and cap in `support_bands`), so a card or form appearing
                // never resizes the band or moves the transcript.
                standard_cap: proportional_support_height.clamp(9, STANDARD_SUPPORT_PANE_HEIGHT),
            },
        ),
    ];
    // Stacked, reserve one workspace content row, then grow its viewport
    // only after the other bands' minimums and the composer have room.
    let sessions = if narrow {
        let compact = dimensions[0].1.minimized;
        let full = compact.saturating_add(workspace_target);
        PaneBand {
            minimum: compact.saturating_add(PANE_MINIMUM),
            full,
            cap: full,
        }
    } else {
        PaneBand {
            minimum: 0,
            full: 0,
            cap: 0,
        }
    };
    let upper = UpperNeeds {
        desired_prompt,
        // With full-width support panes, the sidebar is as tall as the
        // conversation and keeps the workspace pane and one Sessions row.
        sidebar_floor: if narrow || supports_adjacent {
            0
        } else {
            SIDEBAR_MINIMUM
        },
    };
    let bands = support_bands(
        dimensions,
        sizes,
        notification_minimum,
        area.height,
        reserved_above_support(sessions, upper),
    );
    let targets = bands[1];
    let quota = bands[2];
    let mut maximize_enabled = maximized_pane_is_effective(
        area.height,
        dimensions,
        sessions,
        upper,
        sizes,
        notification_minimum,
    );
    maximize_enabled[0].1 = !narrow
        && sessions_sidebar_width(area.width, PaneSize::Maximized)
            > sessions_sidebar_width(area.width, PaneSize::Standard);
    dashboard.set_pane_maximize_enabled(maximize_enabled);
    let allocation = allocate_combined_heights(
        area.height,
        sessions,
        targets,
        quota,
        bands[3],
        upper,
        sizes,
    );
    let heights = match allocation {
        CombinedAllocation::Fits(heights) => heights,
        CombinedAllocation::TooSmall {
            required_frame_height,
        } => {
            dashboard.workspace_scrollbar.clear();
            render_terminal_too_small(
                frame,
                area,
                TerminalSizeRequirement::Height(required_frame_height),
            );
            dashboard.end_surface_frame();
            // A support-pane minimum must not prevent the user from using
            // an already open dialog that fits this terminal.
            render_modal(frame, area, dashboard);
            return Vec::new();
        }
    };

    let stacked_sessions_height = if narrow { heights.sessions } else { 0 };
    let notifications_area = Rect::new(
        if supports_adjacent {
            content_area.x
        } else {
            area.x
        },
        content_area.y.saturating_add(stacked_sessions_height),
        notification_width,
        heights.notifications,
    );
    // The whole conversation band, before it is divided into a transcript
    // and a prompt. The tiled panes are laid out in this rectangle, so it is
    // what a split or a directional pane move is measured against.
    let conversation_area = Rect::new(
        content_area.x,
        notifications_area.bottom(),
        content_area.width,
        heights.transcript.saturating_add(heights.prompt),
    );
    let (sidebar_top, sidebar_height) = if narrow {
        (sidebar_area.y, stacked_sessions_height)
    } else if supports_adjacent {
        (sidebar_area.y, sidebar_area.height)
    } else {
        (conversation_area.y, conversation_area.height)
    };
    let workspace_height = if narrow {
        sidebar_height.saturating_sub(dimensions[0].1.minimized)
    } else {
        // Sessions keeps its minimum frame plus one row for a session below
        // the Create/Open/Filter controls. The workspace pane gives up rows
        // for that row, but never shrinks below its own minimum, and
        // Sessions' minimum frame always wins.
        let sessions_floor = PANE_MINIMUM + 1;
        workspace_target
            .min(
                sidebar_height
                    .saturating_sub(sessions_floor)
                    .max(PANE_MINIMUM),
            )
            .min(sidebar_height.saturating_sub(PANE_MINIMUM))
    };
    let workspace_area = Rect::new(
        sidebar_area.x,
        sidebar_top,
        sidebar_area.width,
        workspace_height,
    );
    let sessions_area = Rect::new(
        sidebar_area.x,
        workspace_area.bottom(),
        sidebar_area.width,
        sidebar_height.saturating_sub(workspace_height),
    );
    dashboard.conversation_area = Some(conversation_area);
    let panes = dashboard.conversation_panes(conversation_area);
    // One pane keeps the band heights the allocator computed for the whole
    // frame. Several panes each carve their own leaf, because a pane's
    // composer is as tall as that pane's draft needs and no taller.
    let pane_bands = panes
        .iter()
        .map(|pane| {
            if panes.len() == 1 {
                let bands = Layout::default()
                    .direction(Direction::Vertical)
                    .constraints([
                        Constraint::Length(heights.transcript),
                        Constraint::Length(heights.prompt),
                    ])
                    .split(pane.rect);
                return (pane.id, pane.rect, pane.is_focused, bands[0], bands[1]);
            }
            let desired = desired_by_pane
                .get(&pane.id)
                .copied()
                .unwrap_or(EMPTY_PROMPT_HEIGHT);
            let (transcript, prompt) = leaf_bands(pane.rect, desired);
            (pane.id, pane.rect, pane.is_focused, transcript, prompt)
        })
        .collect::<Vec<_>>();
    dashboard.conversation_pane_areas = pane_bands
        .iter()
        .map(|(id, _, _, transcript, prompt)| (*id, *transcript, *prompt))
        .collect();
    let support_area = Rect::new(
        notifications_area.x,
        conversation_area.bottom(),
        notifications_area.width,
        heights.targets.saturating_add(heights.quota),
    );
    let support_bands = Layout::default()
        .direction(Direction::Vertical)
        .constraints([
            Constraint::Length(heights.targets),
            Constraint::Length(heights.quota),
        ])
        .split(support_area);
    let (targets_area, quota_area) = (support_bands[0], support_bands[1]);
    render_workspace_tabs(frame, workspace_area, dashboard);
    let footer_area = Rect::new(area.x, area.bottom().saturating_sub(1), area.width, 1);
    dashboard.notifications_area = Some(notifications_area);
    let notification_chat = dashboard
        .notification_form_session()
        .and_then(|session| chats.get_mut(&session));
    crate::notifications_pane::render(
        frame,
        notifications_area,
        dashboard,
        &notification_entries,
        notification_text,
        notification_chat,
    );
    dashboard.pane_areas = Some([sessions_area, targets_area, quota_area]);
    for (pane, pane_area) in [
        (SupportPane::Sessions, sessions_area),
        (SupportPane::Targets, targets_area),
        (SupportPane::Quota, quota_area),
    ] {
        let maximize_enabled = dashboard.pane_maximize_enabled(pane);
        dashboard
            .pane_size_control_areas
            .extend(pane_size_control_areas(pane_area, pane, maximize_enabled));
    }

    let rendered = render_sessions(frame, sessions_area, dashboard, &sessions_layout);
    dashboard.session_row_areas = rendered.session_row_areas;
    dashboard.project_heading_areas = rendered.project_heading_areas;
    crate::surface_controls::render_session_row_actions(frame, dashboard);
    let sessions_content = bordered_content(sessions_area);
    dashboard.frame_surfaces.push(SurfaceFrame::fixed(
        SurfaceId::DashboardPane(0),
        sessions_content,
    ));

    // Draw support panes before chat: chat modals can cover the whole screen.
    // Targets and Quota choose their representations independently.
    if sizes[1].1 == PaneSize::Minimized {
        let focused = dashboard.focus() == Focus::Targets;
        let pressed = crate::surface_controls::register_minimized_title_menu(
            dashboard,
            SupportPane::Targets,
            targets_area,
        );
        frame.render_widget(
            theme::panel(focused)
                .borders(Borders::TOP)
                .title(minimized_targets_line(
                    dashboard,
                    pane_title_content_width(
                        targets_area.width,
                        dashboard.pane_maximize_enabled(SupportPane::Targets),
                    ),
                    pressed,
                ))
                .title(minimized_pane_size_controls(
                    focused,
                    dashboard.pane_maximize_enabled(SupportPane::Targets),
                )),
            targets_area,
        );
    } else {
        render_capacity(frame, targets_area, dashboard, Some(sizes[1].1));
    }
    if sizes[2].1 == PaneSize::Minimized {
        let focused = dashboard.focus() == Focus::Quota;
        let pressed = crate::surface_controls::register_minimized_title_menu(
            dashboard,
            SupportPane::Quota,
            quota_area,
        );
        frame.render_widget(
            theme::panel(focused)
                .borders(Borders::TOP)
                .title(minimized_quota_line(
                    dashboard,
                    pane_title_content_width(
                        quota_area.width,
                        dashboard.pane_maximize_enabled(SupportPane::Quota),
                    ),
                    pressed,
                    crate::render_changes::epoch_seconds(),
                ))
                .title(minimized_pane_size_controls(
                    focused,
                    dashboard.pane_maximize_enabled(SupportPane::Quota),
                )),
            quota_area,
        );
    } else {
        render_quotas(frame, quota_area, dashboard, Some(sizes[2].1));
    }
    let targets_content = if sizes[1].1 == PaneSize::Minimized {
        targets_area
    } else {
        bordered_content(targets_area)
    };
    let quota_content = if sizes[2].1 == PaneSize::Minimized {
        quota_area
    } else {
        bordered_content(quota_area)
    };
    dashboard.frame_surfaces.push(SurfaceFrame::fixed(
        SurfaceId::DashboardPane(1),
        targets_content,
    ));
    dashboard.frame_surfaces.push(SurfaceFrame::fixed(
        SurfaceId::DashboardPane(2),
        quota_content,
    ));

    let prompt_focused = dashboard.prompt_has_focus();
    let transcript_focused = dashboard.transcript_has_focus();
    let chat_focused = prompt_focused || transcript_focused;
    // A focused border only says anything when there is another pane to tell
    // it apart from, so the single-pane surface draws as it always has.
    let focus_borders = pane_bands.len() > 1;
    let mut drawn_sessions = Vec::new();
    let mut chat_drew_footer = false;
    // The focused pane draws last so its focus border wins where two panes
    // meet. Its conversation's dialogs stay inside its own rectangle.
    for (pane_id, pane_rect, pane_focused, transcript_area, prompt_area) in pane_bands
        .iter()
        .filter(|(_, _, focused, _, _)| !focused)
        .chain(pane_bands.iter().filter(|(_, _, focused, _, _)| *focused))
        .copied()
        .collect::<Vec<_>>()
    {
        let native_id = dashboard
            .pane_session(pane_id)
            .filter(|id| dashboard.is_native_agent(id))
            .map(str::to_owned);
        if let Some(id) = native_id {
            dashboard.render_native_agent(frame, pane_id, &id, transcript_area, prompt_area);
            continue;
        }
        let stopped_id = dashboard
            .pane_session(pane_id)
            .filter(|id| dashboard.is_stopped_subagent(id))
            .map(str::to_owned);
        if let Some(id) = stopped_id {
            dashboard.render_stopped_subagent(frame, pane_id, &id, transcript_area, prompt_area);
            continue;
        }
        if !pane_focused {
            // Every pane but the last carries a close chip, and an unfocused
            // pane only exists while there are several.
            let close_chip = true;
            // An unfocused pane answers only for the session it holds: the
            // Sessions selection and the launch standby belong to the pane
            // with the keyboard.
            let pane_session = dashboard.pane_session(pane_id).map(str::to_owned);
            let pane_transition = pane_session.as_deref().and_then(|session_id| {
                dashboard
                    .transition_kind(session_id)
                    .map(|kind| (session_id.to_owned(), kind, false))
                    .or_else(|| {
                        dashboard
                            .transition_failure_kind(session_id)
                            .map(|kind| (session_id.to_owned(), kind, true))
                    })
            });
            let opening = access.opening.get(&pane_id).map(String::as_str);
            let chat = pane_session
                .as_deref()
                .filter(|session_id| {
                    pane_transition.is_none()
                        && (access.can_show)(pane_id, session_id)
                        && chat_shows_in_pane(opening, session_id)
                })
                .and_then(|session_id| chats.get_mut(session_id))
                .filter(|chat| chat.has_live_composer());
            let pane_failed = pane_session
                .as_deref()
                .filter(|session_id| opening.is_none() && dashboard.session_failed(session_id))
                .map(str::to_owned);
            match (chat, pane_transition) {
                (_, None) if pane_failed.is_some() => {
                    let session_id = pane_failed.unwrap_or_default();
                    if transcript_area.height > 3 {
                        dashboard.failure_drawn(&session_id);
                    }
                    let failure_body = render_empty_transcript(
                        frame,
                        transcript_area,
                        EmptyConversation::Failed,
                        dashboard.config.spinner,
                        Some(dashboard.session_failure_text(&session_id)),
                        crate::pane_controls::pane_title_reserve(
                            dashboard,
                            transcript_area.width,
                            title_controls(close_chip),
                        ),
                        false,
                        false,
                    );
                    push_failure_surface(dashboard, pane_id, failure_body);
                    render_empty_prompt_advice(
                        frame,
                        prompt_area,
                        false,
                        EmptyConversation::Failed,
                        dashboard,
                    );
                }
                (_, Some((session_id, transition, failed))) => render_transition_surface(
                    frame,
                    transcript_area,
                    prompt_area,
                    dashboard,
                    &session_id,
                    TransitionSurface {
                        transition,
                        failed,
                        pane_id,
                        highlight_border: false,
                        title_lead: crate::pane_controls::pane_chrome_width(
                            dashboard,
                            pane_id,
                            transcript_area.width,
                        ),
                    },
                ),
                (Some(chat), None) => {
                    drawn_sessions.push(chat.session_id().to_owned());
                    chat.draw_in(
                        frame,
                        ChatRegions {
                            transcript: transcript_area,
                            prompt: prompt_area,
                            footer: None,
                            overlay: pane_rect,
                            title_controls: crate::pane_controls::pane_title_reserve(
                                dashboard,
                                transcript_area.width,
                                crate::pane_controls::pane_title_reserve(
                                    dashboard,
                                    transcript_area.width,
                                    title_controls(close_chip),
                                ),
                            ),
                            title_lead: crate::pane_controls::pane_chrome_width(
                                dashboard,
                                pane_id,
                                transcript_area.width,
                            ),
                            pane_focused: false,
                        },
                        false,
                        false,
                        false,
                    );
                }
                (None, None) => {
                    let reason = if opening.is_some() {
                        EmptyConversation::Opening
                    } else {
                        EmptyConversation::NoConversationOpen
                    };
                    render_empty_transcript(
                        frame,
                        transcript_area,
                        reason,
                        dashboard.config.spinner,
                        None,
                        crate::pane_controls::pane_title_reserve(
                            dashboard,
                            transcript_area.width,
                            title_controls(close_chip),
                        ),
                        false,
                        dashboard.pane_shows_pin_hint(pane_id),
                    );
                    render_empty_prompt_advice(frame, prompt_area, false, reason, dashboard);
                }
            }
            if close_chip {
                crate::surface_controls::render_pane_close_control(
                    frame,
                    dashboard,
                    transcript_area,
                    pane_id,
                );
            }
            continue;
        }
        // The lone pane offers a close only while it holds a conversation:
        // closing it empties it, which is nothing to ask for when it is
        // already empty.
        let zoom_chip = dashboard.conversation_zoomed();
        let close_chip = pane_bands.len() > 1 || dashboard.pane_session(pane_id).is_some();
        chat_drew_footer =
            if let Some((session_id, transition, failed)) = selected_transition.clone() {
                render_transition_surface(
                    frame,
                    transcript_area,
                    prompt_area,
                    dashboard,
                    &session_id,
                    TransitionSurface {
                        transition,
                        failed,
                        pane_id,
                        highlight_border: focus_borders || transcript_focused,
                        title_lead: crate::pane_controls::pane_chrome_width(
                            dashboard,
                            pane_id,
                            transcript_area.width,
                        ),
                    },
                );
                transcript_focused
            } else {
                match focused_chat_session
                    .as_deref()
                    .and_then(|session_id| chats.get_mut(session_id))
                {
                    Some(chat) => {
                        drawn_sessions.push(chat.session_id().to_owned());
                        let chords = crate::render::footer_commands(
                            dashboard,
                            crate::actions::FooterGroup::Chord,
                        );
                        let functions = crate::render::direct_palette_commands(dashboard);
                        let chord_prefix = crate::render::chord_prefix(dashboard);
                        let commands = chords.iter().chain(&functions).cloned().collect::<Vec<_>>();
                        let chords = chords
                            .iter()
                            .map(|(_, text)| text.as_str())
                            .collect::<Vec<_>>();
                        let functions = functions
                            .iter()
                            .map(|(_, text)| text.as_str())
                            .collect::<Vec<_>>();
                        let banner = dashboard
                            .prefix_pending()
                            .then(|| crate::render::prefix_banner_line(dashboard))
                            .or_else(|| {
                                dashboard
                                    .resize_mode_active()
                                    .then(crate::render::resize_banner_line)
                            });
                        chat.draw_in(
                            frame,
                            ChatRegions {
                                transcript: transcript_area,
                                prompt: prompt_area,
                                footer: chat_focused.then_some(ChatFooter {
                                    area: footer_area,
                                    chords: &chords,
                                    chord_prefix: &chord_prefix,
                                    functions: &functions,
                                    banner: banner.as_ref(),
                                }),
                                overlay: pane_rect,
                                title_controls: crate::pane_controls::pane_title_reserve(
                                    dashboard,
                                    transcript_area.width,
                                    title_controls(close_chip) + zoom_title_controls(zoom_chip),
                                ),
                                title_lead: crate::pane_controls::pane_chrome_width(
                                    dashboard,
                                    pane_id,
                                    transcript_area.width,
                                ),
                                pane_focused: focus_borders,
                            },
                            prompt_focused,
                            transcript_focused,
                            transcript_selected,
                        );
                        if chat_focused {
                            // Draw the text the chat fitted into each area, not
                            // the host's hint: the first chord carries the prefix.
                            for (index, command_area, text) in chat.footer_command_areas() {
                                if let Some((id, _)) = commands.get(index) {
                                    crate::surface_controls::render_footer_command(
                                        frame,
                                        command_area,
                                        dashboard,
                                        *id,
                                        &text,
                                    );
                                }
                            }
                        }
                        // A chat's dialogs live inside its own pane, so its
                        // surfaces join the frame's rather than replacing them:
                        // the navigator and the other panes stay selectable.
                        dashboard.frame_surfaces.append(chat.frame_surfaces());
                        prompt_focused || transcript_focused
                    }
                    None => {
                        let opening = dashboard.opening_session().is_some();
                        // A selected session whose target failed has no worker to
                        // attach to; say so and how to get out of it.
                        let failed = (!opening)
                            .then(|| selected_session_id.clone())
                            .flatten()
                            .filter(|session_id| {
                                dashboard.session_failed(session_id)
                                    || dashboard.stopped_notification_row(session_id)
                            });
                        let reason = if opening {
                            EmptyConversation::Opening
                        } else if failed.is_some() {
                            EmptyConversation::Failed
                        } else if dashboard.ordered_sessions().is_empty() {
                            EmptyConversation::NoLiveSession
                        } else {
                            EmptyConversation::NoConversationOpen
                        };
                        if let Some(session_id) = failed.as_deref()
                            && transcript_area.height > 3
                            && !dashboard.stopped_notification_row(session_id)
                        {
                            dashboard.failure_drawn(session_id);
                        }
                        let failure_body = render_empty_transcript(
                            frame,
                            transcript_area,
                            reason,
                            dashboard.config.spinner,
                            failed
                                .as_deref()
                                .map(|session_id| dashboard.session_failure_text(session_id)),
                            crate::pane_controls::pane_title_reserve(
                                dashboard,
                                transcript_area.width,
                                title_controls(close_chip) + zoom_title_controls(zoom_chip),
                            ),
                            focus_borders || transcript_focused,
                            dashboard.pane_shows_pin_hint(pane_id),
                        );
                        push_failure_surface(dashboard, pane_id, failure_body);
                        if opening {
                            // The real composer parks in the prompt band while the
                            // attach runs, so anything typed lands in the chat that
                            // opens.
                            if let Some(session_id) = selected_session_id.as_deref() {
                                draw_standby_prompt(
                                    frame,
                                    prompt_area,
                                    dashboard,
                                    session_id,
                                    pane_id,
                                    None,
                                );
                            }
                        } else {
                            render_empty_prompt_advice(
                                frame,
                                prompt_area,
                                prompt_focused,
                                reason,
                                dashboard,
                            );
                        }
                        false
                    }
                }
            };
        if close_chip {
            crate::surface_controls::render_pane_close_control(
                frame,
                dashboard,
                transcript_area,
                pane_id,
            );
        }
        if zoom_chip {
            crate::surface_controls::render_pane_zoom_control(frame, dashboard, transcript_area);
        }
    }

    if !chat_drew_footer {
        render_footer(frame, footer_area, dashboard);
    }
    crate::pane_controls::render_pane_chrome(frame, dashboard);
    dashboard.end_surface_frame();
    render_modal(frame, area, dashboard);
    crate::pane_controls::render_pane_menu(frame, area, dashboard);
    drawn_sessions
}

/// The columns a pane's title has to leave clear for the close chip.
fn title_controls(close_chip: bool) -> u16 {
    if close_chip {
        crate::surface_controls::PANE_CLOSE_CONTROL_RESERVE
    } else {
        0
    }
}

/// The further columns the zoom chip takes, left of the close chip.
fn zoom_title_controls(zoom_chip: bool) -> u16 {
    if zoom_chip {
        crate::surface_controls::PANE_ZOOM_CONTROL_RESERVE
    } else {
        0
    }
}

/// How one pane's leaf divides into a transcript and a composer. The composer
/// takes what its draft asks for, within the same bounds the single band uses:
/// never under [`PROMPT_MINIMUM`] and never over a third of the pane.
fn leaf_bands(rect: Rect, desired_prompt: u16) -> (Rect, Rect) {
    let prompt = prompt_target(desired_prompt, rect.height).min(rect.height);
    let transcript_height = rect.height.saturating_sub(prompt);
    (
        Rect::new(rect.x, rect.y, rect.width, transcript_height),
        Rect::new(
            rect.x,
            rect.y.saturating_add(transcript_height),
            rect.width,
            prompt,
        ),
    )
}

/// Whether a pane shows the conversation it holds, or hides it because the
/// pane is still attaching to a different session.
fn chat_shows_in_pane(opening: Option<&str>, session_id: &str) -> bool {
    !matches!(opening, Some(opening) if opening != session_id)
}

/// The session the focused pane's conversation is drawn for, if it has one on
/// screen. A conversation stays off screen while its pane is attaching to
/// another session, while the session it belongs to is in a transition, and
/// while the Sessions selection names a different row: the transcript must
/// never belong to a row other than the highlighted one.
fn focused_chat_on_screen(
    dashboard: &DashboardState,
    chats: &BTreeMap<String, ActiveChat>,
    access: ConversationAccess<'_>,
) -> Option<String> {
    let pane = dashboard.focused_pane();
    let session_id = dashboard.pane_session(pane)?;
    let opening = access.opening.get(&pane).map(String::as_str);
    (chats
        .get(session_id)
        .is_some_and(|chat| chat.has_live_composer())
        && (access.can_show)(pane, session_id)
        && chat_shows_in_pane(opening, session_id)
        && dashboard.chat_input_available(session_id))
    .then(|| session_id.to_owned())
}

/// Why the conversation band is empty, which is what decides the advice it
/// gives.
#[derive(Clone, Copy)]
enum EmptyConversation {
    /// The workspace has no live session at all.
    NoLiveSession,
    /// The workspace has live sessions and none of them is open.
    NoConversationOpen,
    /// An attach is in flight, so a conversation is on its way.
    Opening,
    /// The selected session's target failed: nothing to attach to until it
    /// is recovered or its transcript is opened on purpose.
    Failed,
}

/// The bordered chrome that stands in for a conversation when none is on
/// screen. The three reasons for an empty band need different advice: a
/// workspace with no live session needs one created or resumed, a workspace
/// that has live sessions just needs one opened, and an attach that is still
/// running needs nothing but a moment. Telling the second user there is no
/// live session would be a plain lie — the pane above is listing them.
///
/// Returns the failure text's area when it draws the failed state: a failed
/// session has no chat to register a transcript surface, so the caller
/// registers this one to keep the error selectable for a bug report.
#[allow(clippy::too_many_arguments)]
fn render_empty_transcript(
    frame: &mut Frame,
    transcript_area: Rect,
    reason: EmptyConversation,
    spinner_style: spinner::SpinnerStyle,
    failure: Option<String>,
    title_controls: u16,
    pane_focused: bool,
    pin_hint: bool,
) -> Option<Rect> {
    if matches!(reason, EmptyConversation::Failed) {
        let panel = theme::panel(pane_focused)
            .title(" Session failed ")
            .title_style(
                Style::default()
                    .fg(theme::palette().error)
                    .add_modifier(ratatui::style::Modifier::BOLD),
            );
        let inner = panel.inner(transcript_area);
        frame.render_widget(panel, transcript_area);
        let body = Rect::new(
            inner.x.saturating_add(1),
            inner.y.saturating_add(1),
            inner.width.saturating_sub(2),
            inner.height.saturating_sub(1),
        );
        let mut lines = vec![
            Line::styled(
                "The session's target failed, so there is no conversation to open.",
                Style::default().fg(theme::palette().error),
            ),
            Line::default(),
        ];
        lines.extend(
            mj_core::transcript::sanitize_terminal_text(&failure.unwrap_or_default())
                .lines()
                .map(|line| {
                    Line::styled(
                        mj_core::transcript::sanitize_terminal_line(line),
                        theme::muted(),
                    )
                }),
        );
        frame.render_widget(Paragraph::new(lines).wrap(Wrap { trim: false }), body);
        return Some(body);
    }
    let mut panel = theme::panel(pane_focused).title(" Conversation ");
    if matches!(reason, EmptyConversation::Opening) {
        panel = panel.title(
            Line::from(vec![
                Span::raw(" "),
                spinner::compact_span(spinner_style, spinner::elapsed_ms()),
                Span::raw(" "),
                // Clear of whatever the host draws at the right of the row.
                Span::raw(" ".repeat(usize::from(title_controls))),
            ])
            .right_aligned(),
        );
    }
    frame.render_widget(panel, transcript_area);
    // The pane chrome puts "Pin selected here" on the first inside row of
    // an empty pane; the splash starts below it, and is left out when the
    // pane is too short for both.
    let first_row = if pin_hint { 2 } else { 1 };
    let top = (transcript_area.height.saturating_sub(5) / 2).max(first_row);
    if transcript_area.height >= 7 && top + 3 < transcript_area.height {
        let hero = Rect::new(
            transcript_area.x.saturating_add(1),
            transcript_area.y + top,
            transcript_area.width.saturating_sub(2),
            (transcript_area.height - 1 - top).min(4),
        );
        let invitation = match reason {
            EmptyConversation::NoLiveSession => "Create a session to start building.".to_owned(),
            EmptyConversation::NoConversationOpen => {
                "Select a session to open its conversation.".to_owned()
            }
            EmptyConversation::Opening => format!(
                "Bringing your conversation into focus{}",
                theme::glyphs().ellipsis
            ),
            EmptyConversation::Failed => String::new(),
        };
        frame.render_widget(
            Paragraph::new(vec![
                Line::styled(
                    format!("{}  M J O L N I R", theme::glyphs().spark),
                    theme::title(true),
                ),
                Line::default(),
                Line::styled(invitation, theme::muted()),
            ])
            .alignment(ratatui::layout::Alignment::Center),
            hero,
        );
    }
    None
}

/// Registers a failed session's error text so a drag copies it like any other
/// pane's text.
fn push_failure_surface(dashboard: &mut DashboardState, pane_id: PaneId, body: Option<Rect>) {
    if let Some(body) = body {
        dashboard.frame_surfaces.push(SurfaceFrame::fixed(
            SurfaceId::FailurePane(pane_id.raw()),
            body,
        ));
    }
}

/// The prompt-band advice that accompanies [`render_empty_transcript`] for
/// the two reasons where there is nothing to type toward yet. While an attach
/// runs the standby composer fills the band instead, so `Opening` never
/// reaches here.
fn render_empty_prompt_advice(
    frame: &mut Frame,
    prompt_area: Rect,
    prompt_focused: bool,
    reason: EmptyConversation,
    dashboard: &DashboardState,
) {
    let (title, lines) = match reason {
        EmptyConversation::NoLiveSession => (
            " No live session ",
            [
                "No live session in this workspace.".to_owned(),
                match (
                    dashboard.first_key_label(crate::CommandId::NewSessionWizard),
                    dashboard.first_key_label(crate::CommandId::ResumeDialog),
                ) {
                    // `prefix+g` opens the session list, which shows running
                    // sessions first and stopped ones a tab away, so telling
                    // someone it resumes a session misses most of what it does.
                    (Some(create), Some(sessions)) => {
                        format!("Press {create} to create a session or {sessions} to find one.")
                    }
                    _ => "Create a session, or find an existing one, from the buttons above."
                        .to_owned(),
                },
            ],
        ),
        EmptyConversation::NoConversationOpen => (
            " No conversation open ",
            [
                "No conversation open.".to_owned(),
                "Press Tab for Sessions, then Enter on the one to open.".to_owned(),
            ],
        ),
        EmptyConversation::Opening => (
            " Opening session ",
            [format!("Opening session{}", theme::glyphs().ellipsis), {
                let separator = theme::glyphs().footer_separator;
                match dashboard.first_key_label(crate::CommandId::QuitDetach) {
                    Some(detach) => format!(
                        "Esc cancels{separator}select another session to switch{separator}{detach} quits"
                    ),
                    None => format!("Esc cancels{separator}select another session to switch"),
                }
            }],
        ),
        EmptyConversation::Failed
            if let Some(id) = dashboard
                .selected_session_id()
                .filter(|id| dashboard.stopped_notification_row(id)) =>
        {
            (
                " Session stopped ",
                [dashboard.stopped_failure_guidance(id), String::new()],
            )
        }
        EmptyConversation::Failed => (
            " Session failed ",
            [
                "Enter in Sessions opens its transcript or recovers it on a fresh target."
                    .to_owned(),
                match dashboard.first_key_label(crate::CommandId::Palette) {
                    Some(palette) => {
                        format!("{palette} then Delete session removes it for good.")
                    }
                    None => "Delete session in the command palette removes it for good.".to_owned(),
                },
            ],
        ),
    };
    frame.render_widget(
        Paragraph::new(lines.into_iter().map(Line::raw).collect::<Vec<_>>())
            .style(theme::muted())
            .wrap(Wrap { trim: true })
            .block(theme::panel(prompt_focused).title(title)),
        prompt_area,
    );
}

/// Draws the session's standby composer — the real chat prompt — into the
/// prompt band, and merges its surfaces into the dashboard's so clicks and
/// selections inside the band behave like an attached chat's. `note` adds a
/// left-aligned line to the band's bottom border.
fn draw_standby_prompt(
    frame: &mut Frame,
    prompt_area: Rect,
    dashboard: &mut DashboardState,
    session_id: &str,
    pane_id: PaneId,
    note: Option<Line<'static>>,
) {
    let focused = pane_id == dashboard.focused_pane() && dashboard.prompt_has_focus();
    let surfaces = {
        let standby = dashboard.standby_prompt_mut(session_id);
        draw_standby_band(frame, prompt_area, standby, focused, note)
    };
    dashboard.frame_surfaces.append(&surfaces);
}

/// Draws one standby composer into the prompt band and reports its surfaces,
/// shared by the per-session standby and the launch standby.
fn draw_standby_band(
    frame: &mut Frame,
    prompt_area: Rect,
    standby: &mut ChatState,
    focused: bool,
    note: Option<Line<'static>>,
) -> FrameSurfaces {
    standby.draw_prompt_band(frame, prompt_area, focused, note);
    standby.frame_surfaces().clone()
}

/// Draws the conversation replacement shown while a lifecycle owns the
/// selected session. The warm chat remains alive off-screen so its draft,
/// read cursor, and history survive the operation, but the transcript cannot
/// be mistaken for a session that is being retired.
///
/// Starting, Resuming, and Moving keep the real composer on screen: the standby prompt
/// below the transition panel is the chat's own composer, so the first
/// message can be drafted with the usual readline keys before the session is
/// live (Enter queues it for the destination), and the draft carries into the
/// conversation when the chat opens. Retiring and failed transitions have no
/// conversation to type toward, so they keep the plain status panel.
/// What one pane's transition panel reports: the operation under way, whether
/// it failed, which pane holds it, and whether to highlight its border.
#[derive(Clone, Copy)]
struct TransitionSurface {
    transition: SessionTransitionKind,
    failed: bool,
    pane_id: PaneId,
    highlight_border: bool,
    /// Columns the pane chrome draws its label into at the left of the
    /// title row; the title starts after them.
    title_lead: u16,
}

/// A transition panel title that starts after the pane chrome label, the
/// same way the conversation title does, so the label does not cover the
/// state word (launch findings B-2 and D-1: "Conversation g" for
/// Suspending).
fn transition_title(transition: SessionTransitionKind, lead: u16) -> String {
    format!(
        "{} Transition · {} ",
        " ".repeat(usize::from(lead)),
        transition.label()
    )
}

fn render_transition_surface(
    frame: &mut Frame,
    transcript_area: Rect,
    prompt_area: Rect,
    dashboard: &mut DashboardState,
    session_id: &str,
    surface: TransitionSurface,
) {
    let TransitionSurface {
        transition,
        failed,
        pane_id,
        highlight_border,
        title_lead,
    } = surface;
    if failed && transcript_area.height > 3 {
        dashboard.failure_drawn(session_id);
    }
    let Some(session) = dashboard.state.sessions.get(session_id) else {
        return;
    };
    let operation = dashboard.session_operations.get(session_id);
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
    let started_at = operation
        .map(|operation| operation.started_at_epoch_seconds)
        .unwrap_or_else(|| {
            chrono::DateTime::parse_from_rfc3339(&session.updated_at)
                .ok()
                .and_then(|time| u64::try_from(time.timestamp()).ok())
                .unwrap_or_default()
        });
    let now = std::time::SystemTime::now()
        .duration_since(std::time::UNIX_EPOCH)
        .unwrap_or_default()
        .as_secs();
    let target_id = operation
        .and_then(|operation| operation.resume_destination.as_ref())
        .map(|(_, target)| target.as_str())
        .unwrap_or(&session.target_template_id);
    let target = dashboard
        .state
        .project_identity_session(session)
        .project_target(&dashboard.config, target_id);
    let profile = operation
        .and_then(|operation| operation.resume_destination.as_ref())
        .map(|(profile, _)| profile.as_str())
        .unwrap_or(&session.last_profile);
    let mut panel = theme::panel(highlight_border).title(transition_title(transition, title_lead));
    if !failed {
        panel = panel.title(
            Line::from(vec![
                Span::raw(" "),
                spinner::compact_span(dashboard.config.spinner, spinner::elapsed_ms()),
                Span::raw(" "),
            ])
            .right_aligned(),
        );
    }
    let type_ahead = !failed && DashboardState::transition_accepts_prompts(transition);
    let mut details = vec![
        Line::styled(
            format!("{} · {}", target, session.listed_title()),
            Style::default().add_modifier(ratatui::style::Modifier::BOLD),
        ),
        Line::raw(format!("Operation: {}", transition.label())),
        Line::raw(format!("Current stage: {stages}")),
        Line::raw(format!(
            "Elapsed: {} · Profile: {profile}",
            mj_client::usage_format::format_clock(now.saturating_sub(started_at))
        )),
    ];
    if type_ahead {
        details.push(Line::default());
        details.push(Line::styled(
            "Select another session to keep working.",
            theme::muted(),
        ));
    }
    frame.render_widget(
        Paragraph::new(details)
            .wrap(Wrap { trim: true })
            .block(panel),
        transcript_area,
    );
    if type_ahead {
        let note = operation
            .is_some_and(|operation| operation.cancellable)
            .then(|| {
                Line::styled(
                    format!(
                        " {} to cancel {} ",
                        dashboard
                            .first_key_label(crate::CommandId::CancelOperation)
                            .unwrap_or_else(|| "the cancel key".to_owned()),
                        transition.label().to_lowercase()
                    ),
                    theme::muted(),
                )
                .left_aligned()
            });
        draw_standby_prompt(frame, prompt_area, dashboard, session_id, pane_id, note);
        return;
    }
    let cancel_line = if !failed && operation.is_some_and(|operation| operation.cancellable) {
        format!(
            "{} to cancel {}",
            dashboard
                .first_key_label(crate::CommandId::CancelOperation)
                .unwrap_or_else(|| "The cancel key".to_owned()),
            transition.label().to_lowercase()
        )
    } else if failed {
        format!(
            "Operation failed: {}",
            mj_core::transcript::sanitize_terminal_line(
                session.last_error.as_deref().unwrap_or("recovery required")
            )
        )
    } else if operation.is_some() {
        "This operation is at its commit boundary.".to_owned()
    } else {
        "This transition is owned by the daemon; select another session.".to_owned()
    };
    let status = theme::panel(false).title(" Status ");
    push_failure_surface(
        dashboard,
        pane_id,
        failed.then(|| status.inner(prompt_area)),
    );
    frame.render_widget(
        Paragraph::new(vec![
            Line::styled(
                cancel_line,
                Style::default().add_modifier(ratatui::style::Modifier::BOLD),
            ),
            Line::raw(if failed {
                "Press Enter for recovery, or select another session."
            } else {
                "Select another session to keep working."
            }),
        ])
        .style(theme::muted())
        .wrap(Wrap { trim: true })
        .block(status),
        prompt_area,
    );
}

/// A bordered table with a header row and `rows` data rows.
fn table_height(rows: usize) -> u16 {
    u16::try_from(rows)
        .unwrap_or(u16::MAX)
        .saturating_add(PANE_MINIMUM)
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::test_support::{
        buffer_lines, dashboard_with_session, key, running_session, serve_attention,
        test_capacity_target,
    };
    use crate::{DashboardAction, SessionOperationKind};
    use crossterm::event::KeyCode;
    use ratatui::Terminal;
    use ratatui::backend::TestBackend;

    /// Launch finding E-8 (right edge): a conversation title too long for its
    /// row stopped at the pane chips with no ellipsis ("End to follo ◇").
    /// The title must end in an ellipsis before the chips.
    // Hard-won: 41bf4a6f83: the launch re-verification capture showed long titles overlapping the pin and menu chips.
    #[tokio::test]
    async fn a_long_conversation_title_ends_in_an_ellipsis_before_the_pane_chips() {
        let session = running_session();
        let session_id = session.id.clone();
        for width in [140_u16, 100, 80] {
            let mut dashboard = dashboard_with_session(session.clone());
            let fixture = mj_client::session::replacement_session_test_fixture(&session_id, 1);
            let chat = ActiveChat::open(
                fixture.stopped,
                "hel",
                None,
                fixture.control,
                mj_chat::chat::SessionHeaderIdentity {
                    title: "a very long session title ".repeat(8),
                    ..Default::default()
                },
                String::new(),
                mj_chat::chat::Notices::default(),
            );
            let mut chats = BTreeMap::from([(session_id.clone(), chat)]);
            let mut terminal = Terminal::new(TestBackend::new(width, 40)).unwrap();
            terminal
                .draw(|frame| {
                    render_combined_for_test(
                        frame,
                        &mut dashboard,
                        &mut chats,
                        &BTreeMap::new(),
                        false,
                    );
                })
                .unwrap();
            let lines = buffer_lines(terminal.backend().buffer());
            let transcript = dashboard.focused_transcript_area().unwrap();
            let row = &lines[usize::from(transcript.y)];
            let title = row
                .split_once("| Conversation")
                .map(|(_, title)| title)
                .unwrap_or_else(|| panic!("{width}: no pane title in {row}"));
            let before_chips = title.split(theme::glyphs().pin).next().unwrap();
            assert!(
                before_chips.trim_end_matches([' ', '─']).ends_with('…'),
                "{width}: {row}"
            );
        }
    }

    /// Launch finding A-12 / R1-2: the composer footer drew the host's
    /// unlabeled first chord over the "ctrl+b then " label, so the row read
    /// "g sessionsn g sessions". The label and the chord after it must read
    /// as one intact hint at every width the campaign captured.
    // Hard-won: 125232cbba: the first chord overwrote the composer footer label.
    #[tokio::test]
    async fn composer_footer_keeps_the_chord_label_and_first_chord_apart() {
        let session = running_session();
        let session_id = session.id.clone();
        for width in [140_u16, 100, 80] {
            let mut dashboard = dashboard_with_session(session.clone());
            dashboard.focus = Focus::Prompt;
            let fixture = mj_client::session::replacement_session_test_fixture(&session_id, 1);
            let chat = ActiveChat::open(
                fixture.stopped,
                "hel",
                None,
                fixture.control,
                mj_chat::chat::SessionHeaderIdentity::default(),
                String::new(),
                mj_chat::chat::Notices::default(),
            );
            let mut chats = BTreeMap::from([(session_id.clone(), chat)]);
            let mut terminal = Terminal::new(TestBackend::new(width, 40)).unwrap();
            terminal
                .draw(|frame| {
                    render_combined_for_test(
                        frame,
                        &mut dashboard,
                        &mut chats,
                        &BTreeMap::new(),
                        false,
                    );
                })
                .unwrap();
            let lines = buffer_lines(terminal.backend().buffer());
            let footer = lines.last().unwrap();
            let chord_group = footer
                .split(theme::footer_group_separator())
                .nth(1)
                .unwrap_or_else(|| panic!("{width}: no chord group in {footer:?}"));
            let label = chord_group
                .trim_start()
                .strip_prefix("ctrl+b then ")
                .unwrap_or_else(|| panic!("{width}: label overdrawn in {footer:?}"));
            let first = label.split(theme::footer_separator()).next().unwrap();
            let chords =
                crate::render::footer_commands(&dashboard, crate::actions::FooterGroup::Chord);
            assert!(
                chords
                    .iter()
                    .any(|(_, text)| text.as_str() == first.trim_end()),
                "{width}: {first:?} is not a whole chord in {footer:?}"
            );
        }

        let mut dashboard = dashboard_with_session(session.clone());
        dashboard.focus = Focus::Prompt;
        let mut config = dashboard.config.clone();
        config.keys.prefix = "ctrl+a".into();
        config.keys.help = ["prefix+?", "ctrl+alt+p"].into();
        dashboard.set_config(config);
        let fixture = mj_client::session::replacement_session_test_fixture(&session_id, 1);
        let chat = ActiveChat::open(
            fixture.stopped,
            "hel",
            None,
            fixture.control,
            mj_chat::chat::SessionHeaderIdentity::default(),
            String::new(),
            mj_chat::chat::Notices::default(),
        );
        let mut chats = BTreeMap::from([(session_id.clone(), chat)]);
        let mut terminal = Terminal::new(TestBackend::new(140, 40)).unwrap();
        terminal
            .draw(|frame| {
                render_combined_for_test(
                    frame,
                    &mut dashboard,
                    &mut chats,
                    &BTreeMap::new(),
                    false,
                );
            })
            .unwrap();
        let footer = buffer_lines(terminal.backend().buffer())
            .last()
            .expect("footer row")
            .clone();
        assert!(footer.contains("ctrl+a then"), "{footer}");
        assert!(footer.contains(": / ? palette"), "{footer}");
        assert!(footer.contains("ctrl+alt+p palette"), "{footer}");

        let chords = crate::render::footer_commands(&dashboard, crate::actions::FooterGroup::Chord);
        let direct = crate::render::direct_palette_commands(&dashboard);
        let direct_command_index = chords.len();
        assert_eq!(direct[0].0, crate::CommandId::Palette);
        let direct_area = chats[&session_id]
            .footer_command_areas()
            .into_iter()
            .find(|(index, _, text)| *index == direct_command_index && text == "ctrl+alt+p palette")
            .expect("direct palette footer is connected to the host command list");
        assert_eq!(direct_area.0, direct_command_index);
    }

    #[test]
    fn failed_transcript_sanitizes_multiline_error_cells() {
        let mut terminal = Terminal::new(TestBackend::new(100, 16)).unwrap();
        terminal
            .draw(|frame| {
                render_empty_transcript(
                    frame,
                    frame.area(),
                    EmptyConversation::Failed,
                    spinner::SpinnerStyle::default(),
                    Some("target\n\x1b[31mfailed\x1b[0m\twith\rreason".into()),
                    0,
                    false,
                    false,
                );
            })
            .unwrap();
        let text: String = terminal
            .backend()
            .buffer()
            .content
            .iter()
            .map(|cell| cell.symbol())
            .collect();
        assert!(text.contains("failed with"), "{text}");
        assert!(text.contains("reason"), "{text}");
        assert!(!text.chars().any(char::is_control));
    }

    /// Launch campaign finding A-13: in an empty pane the "Pin selected
    /// here" hint on the first inside row was drawn over the splash at 79
    /// and 60 columns. The splash keeps clear of that row, and is dropped
    /// when the pane is too short for both.
    // Hard-won: 0f6de648aa: the pin hint overlaid the empty-pane splash.
    #[test]
    fn the_splash_keeps_clear_of_the_pin_hint_row() {
        for height in 3..=16 {
            let mut terminal = Terminal::new(TestBackend::new(34, height)).unwrap();
            terminal
                .draw(|frame| {
                    render_empty_transcript(
                        frame,
                        frame.area(),
                        EmptyConversation::NoConversationOpen,
                        spinner::SpinnerStyle::default(),
                        None,
                        0,
                        false,
                        true,
                    );
                })
                .unwrap();
            let lines = buffer_lines(terminal.backend().buffer());
            assert!(
                !lines[1].contains("M J O") && !lines[1].contains("Your next"),
                "height {height}: {lines:#?}"
            );
            if height >= 8 {
                assert!(
                    lines.iter().any(|line| line.contains("M J O L N I R")),
                    "height {height}: {lines:#?}"
                );
            }
        }
    }

    /// Launch campaign finding A-15: the "Opening session" advice kept a
    /// hard-coded "·" in ASCII symbol mode.
    // Hard-won: 987af2e4b4: an open transcript kept stale Unicode glyphs after symbol mode changed.
    #[test]
    fn the_opening_advice_uses_the_symbol_set_in_force() {
        let dashboard = dashboard_with_session(running_session());
        let lines = theme::with_symbols(theme::SymbolSet::Ascii, || {
            let mut terminal = Terminal::new(TestBackend::new(100, 6)).unwrap();
            terminal
                .draw(|frame| {
                    render_empty_prompt_advice(
                        frame,
                        frame.area(),
                        false,
                        EmptyConversation::Opening,
                        &dashboard,
                    );
                })
                .unwrap();
            buffer_lines(terminal.backend().buffer())
        });
        let text = lines.join("\n");
        assert!(text.contains("Esc cancels"), "{text}");
        assert!(text.is_ascii(), "{text}");
    }

    #[test]
    fn minimized_sessions_cap_content_lines_at_four_short_and_ten_tall() {
        assert_eq!(minimized_session_rows(40, 0), 1);
        assert_eq!(minimized_session_rows(40, 1), 1);
        assert_eq!(minimized_session_rows(40, 3), 3);
        assert_eq!(minimized_session_rows(40, 4), 4);
        assert_eq!(minimized_session_rows(39, 6), 4);
        assert_eq!(minimized_session_rows(39, 100), 4);
        assert_eq!(minimized_session_rows(40, 15), 10);
        assert_eq!(minimized_session_rows(100, 100), 10);
    }

    // Hard-won: 7e71f7eccce4: focusing a mode-two pane changed the prompt split size.
    #[test]
    fn prompt_target_clamps_between_the_minimum_and_a_third() {
        // Below the minimum is raised to it; within range is kept; above a
        // third of the frame is capped there.
        assert_eq!(prompt_target(2, 60), PROMPT_MINIMUM);
        assert_eq!(prompt_target(5, 60), 5);
        assert_eq!(prompt_target(50, 60), 20);
    }

    /// A Starting transition turns the prompt band into the standby composer —
    /// the real chat prompt: the draft is on screen, the cancel chord moved
    /// onto the pane's bottom border, and the old status panel is gone.
    #[test]
    fn a_starting_transition_draws_the_standby_composer_with_the_cancel_chord_at_its_bottom() {
        let mut dashboard = dashboard_with_session(running_session());
        dashboard.begin_session_operation(
            "session-1".into(),
            SessionOperationKind::Launching,
            None,
        );
        dashboard.focus_prompt();
        for character in "first message ahead".chars() {
            dashboard.handle_key(key(KeyCode::Char(character)));
        }
        let mut terminal = Terminal::new(TestBackend::new(100, 40)).unwrap();
        terminal
            .draw(|frame| {
                crate::render::render(frame, &mut dashboard);
            })
            .unwrap();

        let prompt = dashboard
            .focused_prompt_area()
            .expect("prompt pane rendered");
        let lines = buffer_lines(terminal.backend().buffer());
        // The draft is editable text inside the pane...
        let content = &lines[prompt.y as usize + 1..prompt.bottom() as usize - 1];
        assert!(
            content
                .iter()
                .any(|line| line.contains("first message ahead")),
            "draft missing from {content:?}"
        );
        // ...and the cancel chord sits on the pane's bottom border row.
        let border = &lines[prompt.bottom() as usize - 1];
        assert!(
            border.contains("ctrl+b shift+c to cancel starting"),
            "cancel chord missing from {border:?}"
        );
        assert!(
            lines.iter().all(|line| !line.contains(" Status ")),
            "the status panel should not replace the composer: {:?}",
            lines
        );
        assert_eq!(
            dashboard.take_standby_prompt_draft("session-1").as_deref(),
            Some("first message ahead")
        );
        // The keystrokes were input, not actions.
        assert_eq!(
            dashboard.handle_key(key(KeyCode::Enter)),
            DashboardAction::None
        );
    }

    // Hard-won: c90e988448: single-pane transitions confused border highlighting with caret focus.
    #[test]
    fn transition_caret_follows_keyboard_focus_without_a_highlighted_pane_border() {
        use ratatui::backend::Backend as _;

        for kind in [
            SessionOperationKind::Launching,
            SessionOperationKind::Resuming,
            SessionOperationKind::Moving,
        ] {
            let mut dashboard = dashboard_with_session(running_session());
            dashboard.begin_session_operation("session-1".into(), kind, None);
            let mut terminal = Terminal::new(TestBackend::new(100, 40)).unwrap();
            for (draft, column) in [("", 0), ("a界b", 3)] {
                for character in draft.chars() {
                    dashboard.handle_key(key(KeyCode::Char(character)));
                }
                if !draft.is_empty() {
                    dashboard.handle_key(key(KeyCode::Left));
                }
                for focused in [true, false] {
                    if focused {
                        dashboard.focus_prompt();
                    } else {
                        dashboard.focus_sessions();
                    }
                    terminal
                        .draw(|frame| crate::render::render(frame, &mut dashboard))
                        .unwrap();
                    // TestBackend has no visibility accessor; changing a clone
                    // must leave it equal only when visibility already agrees.
                    let mut expected = terminal.backend().clone();
                    if focused {
                        expected.show_cursor().unwrap();
                        let prompt = dashboard.focused_prompt_area().unwrap();
                        terminal
                            .backend_mut()
                            .assert_cursor_position((prompt.x + 3 + column, prompt.y + 1));
                    } else {
                        expected.hide_cursor().unwrap();
                    }
                    assert_eq!(terminal.backend(), &expected, "{kind:?}, focus={focused}");
                }
                dashboard.focus_prompt();
            }
        }
    }

    /// Launch findings B-2 / D-1 for Suspending: the transition panel's title
    /// started under the pane chrome label, so the row read
    /// "Conversation g". It starts after the label, as the chat title does.
    // Hard-won: 8bdf82815c: transition titles were covered by pane chrome.
    #[test]
    fn the_pane_chrome_does_not_cover_the_transition_title() {
        for (kind, word) in [
            (SessionOperationKind::Suspending, "Suspending"),
            (SessionOperationKind::Launching, "Starting"),
        ] {
            let mut dashboard = dashboard_with_session(running_session());
            dashboard.begin_session_operation("session-1".into(), kind, None);
            for width in [140_u16, 100] {
                let mut terminal = Terminal::new(TestBackend::new(width, 40)).unwrap();
                terminal
                    .draw(|frame| crate::render::render(frame, &mut dashboard))
                    .unwrap();
                let lines = buffer_lines(terminal.backend().buffer());
                assert!(
                    lines
                        .iter()
                        .any(|line| line.contains(&format!("Transition · {word}"))),
                    "{width}: {word} title covered: {lines:?}"
                );
            }
        }
    }

    #[test]
    fn sized_bands_encode_each_states_minimum_and_cap() {
        assert_eq!(
            sized_band(PaneSize::Minimized, 7, 40, 20),
            PaneBand {
                minimum: 7,
                full: 7,
                cap: 7,
            }
        );
        assert_eq!(
            sized_band(PaneSize::Standard, 1, 40, 20),
            PaneBand {
                minimum: 3,
                full: 40,
                cap: 20,
            }
        );
        assert_eq!(
            sized_band(PaneSize::Maximized, 1, 40, 20),
            PaneBand {
                minimum: 3,
                full: 40,
                cap: 40,
            }
        );
    }

    /// The Standard Notifications band is content-independent: no card, a
    /// one-line card, a long card and a form card all leave the band — and
    /// therefore the transcript and every other band — at the same height.
    #[tokio::test]
    async fn standard_notifications_height_does_not_depend_on_cards() {
        let plain_chat = || {
            let fixture = mj_client::session::replacement_session_test_fixture("session-1", 1);
            ActiveChat::open(
                fixture.stopped,
                "hel",
                None,
                fixture.control,
                mj_chat::chat::SessionHeaderIdentity::default(),
                String::new(),
                mj_chat::chat::Notices::default(),
            )
        };
        let geometry = |dashboard: &mut DashboardState, chat: ActiveChat| -> (u16, u16) {
            let mut chats = BTreeMap::from([("session-1".to_owned(), chat)]);
            let mut terminal = Terminal::new(TestBackend::new(120, 44)).unwrap();
            terminal
                .draw(|frame| {
                    render_combined_for_test(frame, dashboard, &mut chats, &BTreeMap::new(), false);
                })
                .unwrap();
            (
                dashboard
                    .notifications_area
                    .expect("rendered notifications pane")
                    .height,
                dashboard
                    .focused_transcript_area()
                    .expect("rendered transcript")
                    .height,
            )
        };
        // An empty pane hides itself on its first frame; choosing Standard
        // afterwards is what the comparison needs.
        let mut no_cards = dashboard_with_session(running_session());
        geometry(&mut no_cards, plain_chat());
        no_cards.set_pane_size(SupportPane::Notifications, PaneSize::Standard);
        let empty = geometry(&mut no_cards, plain_chat());

        let mut one_line = dashboard_with_session(running_session());
        serve_attention(
            &mut one_line,
            &["session-1"],
            mj_core::attention::SessionAttention::NeedsInput,
        );
        one_line
            .session_details
            .entry("session-1".into())
            .or_default()
            .last_agent_message = Some("Ship it?".into());
        assert_eq!(geometry(&mut one_line, plain_chat()), empty);

        let mut long = dashboard_with_session(running_session());
        serve_attention(
            &mut long,
            &["session-1"],
            mj_core::attention::SessionAttention::NeedsInput,
        );
        long.session_details
            .entry("session-1".into())
            .or_default()
            .last_agent_message = Some(
            (1..=30)
                .map(|index| format!("Question line {index}"))
                .collect::<Vec<_>>()
                .join("\n")
                .into(),
        );
        assert_eq!(geometry(&mut long, plain_chat()), empty);

        let mut form = dashboard_with_session(running_session());
        serve_attention(
            &mut form,
            &["session-1"],
            mj_core::attention::SessionAttention::NeedsInput,
        );
        let request = crate::test_support::question("session-1");
        form.session_details
            .get_mut("session-1")
            .unwrap()
            .pending_elicitations = vec![request.clone()];
        crate::test_support::serve_form_card(&mut form, "session-1", None, &request);
        let (chat, _answers) = crate::notifications_pane::tests::form_chat("session-1", request);
        assert_eq!(geometry(&mut form, chat), empty);

        // The fixed band is the clamped proportional cap.
        assert_eq!(empty.0, 44 / 4);
    }

    #[test]
    fn allocation_reports_the_dynamic_state_minimum() {
        let fixed = |height| PaneBand {
            minimum: height,
            full: height,
            cap: height,
        };
        let result = allocate_combined_heights(
            12,
            fixed(4),
            fixed(1),
            fixed(1),
            fixed(1),
            UpperNeeds {
                desired_prompt: 3,
                sidebar_floor: 0,
            },
            [
                (SupportPane::Sessions, PaneSize::Minimized),
                (SupportPane::Targets, PaneSize::Minimized),
                (SupportPane::Quota, PaneSize::Minimized),
                (SupportPane::Notifications, PaneSize::Minimized),
            ],
        );
        assert_eq!(
            result,
            CombinedAllocation::TooSmall {
                required_frame_height: 14,
            }
        );
    }

    #[test]
    fn resizing_sidebar_relayouts_support_panes_without_resizing_terminal() {
        use mj_core::config::SessionsSide;
        use ratatui::{Terminal, backend::TestBackend};

        for side in [SessionsSide::Left, SessionsSide::Right] {
            let mut dashboard = dashboard_with_session(running_session());
            dashboard.config.sessions_side = side;
            let required = capacity_table_width(&dashboard).max(quota_pane_width(&dashboard));
            let width = (MINIMUM_TERMINAL_WIDTH..=480)
                .find(|&width| {
                    width - sessions_sidebar_width(width, PaneSize::Minimized) >= required
                        && width - sessions_sidebar_width(width, PaneSize::Maximized) < required
                })
                .expect("sidebar sizes straddle the support layout threshold");
            let mut terminal = Terminal::new(TestBackend::new(width, 40)).unwrap();
            for size in [
                PaneSize::Maximized,
                PaneSize::Minimized,
                PaneSize::Maximized,
            ] {
                dashboard.set_pane_size(SupportPane::Sessions, size);
                terminal
                    .draw(|frame| {
                        crate::render::render(frame, &mut dashboard);
                    })
                    .unwrap();
                let [sessions, targets, quota] = dashboard.pane_areas.unwrap();
                assert_eq!(targets.x, quota.x);
                assert_eq!(targets.width, quota.width);
                assert_eq!(targets.bottom(), quota.y);
                if size == PaneSize::Minimized {
                    assert_eq!(targets.width, width - sessions.width);
                    assert_eq!(sessions.bottom(), 39);
                    assert_eq!(
                        targets.x,
                        if side == SessionsSide::Left {
                            sessions.right()
                        } else {
                            0
                        }
                    );
                } else {
                    assert_eq!(targets.width, width);
                    assert_eq!(targets.y, sessions.bottom());
                }
            }
        }
    }

    fn render_combined_golden(
        dashboard: &mut DashboardState,
        width: u16,
        height: u16,
    ) -> Vec<String> {
        let mut terminal = Terminal::new(TestBackend::new(width, height)).unwrap();
        terminal
            .draw(|frame| crate::render::render(frame, dashboard))
            .unwrap();
        let mut lines = buffer_lines(terminal.backend().buffer());
        crate::test_support::pin_spinner_glyphs(&mut lines);
        lines
    }

    fn append_combined_golden(
        output: &mut String,
        label: &str,
        width: u16,
        height: u16,
        lines: &[String],
    ) {
        use std::fmt::Write as _;
        if !output.is_empty() {
            output.push('\n');
        }
        writeln!(output, "=== {label} ({width}x{height}) ===").unwrap();
        output.push_str(&lines.join("\n"));
        output.push('\n');
    }

    fn append_pane_geometry(output: &mut String, dashboard: &DashboardState) {
        use std::fmt::Write as _;
        let [sessions, targets, quota] = dashboard.pane_areas.expect("rendered support panes");
        let transcript = dashboard
            .focused_transcript_area()
            .expect("rendered transcript");
        let prompt = dashboard.focused_prompt_area().expect("rendered prompt");
        writeln!(
            output,
            "layout: sessions={sessions:?}; transcript={transcript:?}; prompt={prompt:?}; targets={targets:?}; quota={quota:?}; notifications={:?}",
            dashboard.notifications_area.expect("rendered notifications pane")
        )
        .unwrap();
    }

    fn pin_combined_golden_operation_clock(dashboard: &mut DashboardState) {
        dashboard
            .session_operations
            .get_mut("session-1")
            .expect("golden session operation")
            .started_at_epoch_seconds = u64::MAX;
    }

    #[tokio::test]
    async fn golden_combined_dashboard_render() {
        use std::fmt::Write as _;

        let mut output = String::new();
        let mut midsize_support = dashboard_with_session(running_session());
        midsize_support.set_deployment_capacity_targets(
            (1..=12)
                .map(|index| {
                    let host = format!("host-{index:02}");
                    mj_core::targets::DeploymentCapacityTarget {
                        stable_identity: None,
                        id: host.clone(),
                        host,
                        local: false,
                        ..test_capacity_target()
                    }
                })
                .collect(),
        );
        let mut config = midsize_support.config.clone();
        for index in 1..=12 {
            let profile = format!("claude-{index:02}");
            config.profiles.insert(
                profile.clone(),
                mj_core::config::HarnessProfile::new(
                    mj_core::config::HarnessKind::Claude,
                    std::path::Path::new("/profiles").join(profile),
                ),
            );
        }
        midsize_support.set_config(config);
        serve_attention(
            &mut midsize_support,
            &["session-1"],
            mj_core::attention::SessionAttention::NeedsInput,
        );
        let question = (1..=12)
            .map(|index| format!("Question line {index}"))
            .collect::<Vec<_>>()
            .join("\n");
        midsize_support
            .session_details
            .entry("session-1".into())
            .or_default()
            .last_agent_message = Some(question.into());
        for pane in [
            SupportPane::Targets,
            SupportPane::Quota,
            SupportPane::Notifications,
        ] {
            midsize_support.set_pane_size(pane, PaneSize::Standard);
        }
        for (label, height) in [
            ("midsize support panes show nine content rows", 100),
            ("short frame keeps notification text and reply controls", 31),
        ] {
            let lines = render_combined_golden(&mut midsize_support, 160, height);
            append_combined_golden(&mut output, label, 160, height, &lines);
            append_pane_geometry(&mut output, &midsize_support);
        }

        let mut standby = dashboard_with_session(running_session());
        standby.begin_session_operation("session-1".into(), SessionOperationKind::Resuming, None);
        pin_combined_golden_operation_clock(&mut standby);
        standby.focus_prompt();
        let lines = render_combined_golden(&mut standby, 100, 40);
        append_combined_golden(&mut output, "empty standby composer", 100, 40, &lines);
        append_pane_geometry(&mut output, &standby);

        let mut split = dashboard_with_session(running_session());
        let mut second = running_session();
        second.id = "session-2".into();
        let mut split_state = (*split.state).clone();
        split_state.sessions.insert(second.id.clone(), second);
        split.set_state(split_state);
        render_combined_golden(&mut split, 160, 55);
        let inactive = split.focused_pane();
        let focused = split
            .split_focused_pane(Direction::Horizontal, Some("session-2"))
            .unwrap();
        split.begin_session_operation("session-1".into(), SessionOperationKind::Moving, None);
        split.begin_session_operation("session-2".into(), SessionOperationKind::Resuming, None);
        for operation in split.session_operations.values_mut() {
            operation.started_at_epoch_seconds = u64::MAX;
        }
        split.seed_standby_prompt("session-1", "queued before move".into());
        split
            .standby_prompt_mut("session-1")
            .handle_key(key(KeyCode::Enter));
        split.seed_standby_prompt(
            "session-1",
            "one\ntwo\nthree\nfour\nfive\nsix\nseven".into(),
        );
        split.seed_standby_prompt("session-2", "focused draft".into());
        split.focus_prompt();
        let mut terminal = Terminal::new(TestBackend::new(160, 55)).unwrap();
        terminal
            .draw(|frame| crate::render::render(frame, &mut split))
            .unwrap();
        let (inactive_transcript, inactive_prompt) = split.pane_bands(inactive).unwrap();
        let focused_prompt = split.pane_bands(focused).unwrap().1;
        let wanted = split
            .standby_prompt_mut("session-1")
            .desired_prompt_height(inactive_prompt.width);
        assert!(
            inactive_prompt.height
                == prompt_target(wanted, inactive_prompt.height + inactive_transcript.height),
            "inactive Moving composer must determine the shared band's height"
        );
        let cursor = terminal.get_cursor_position().unwrap();
        assert!(focused_prompt.contains(cursor));
        let edge = &terminal.backend().buffer()[(inactive_prompt.x, inactive_prompt.y + 1)];
        assert_eq!(
            Some(edge.fg),
            theme::border(false).fg,
            "inactive composer must not draw a focused border or cursor"
        );
        let lines = render_combined_golden(&mut split, 160, 55);
        append_combined_golden(
            &mut output,
            "split panes retain the inactive Moving draft and only focus the active composer",
            160,
            55,
            &lines,
        );
        writeln!(
            output,
            "inactive prompt height: {}; desired: {wanted}; focused cursor: {cursor:?}",
            inactive_prompt.height
        )
        .unwrap();

        let mut suspending = dashboard_with_session(running_session());
        suspending.begin_session_operation(
            "session-1".into(),
            SessionOperationKind::Suspending,
            None,
        );
        pin_combined_golden_operation_clock(&mut suspending);
        let lines = render_combined_golden(&mut suspending, 100, 40);
        append_combined_golden(&mut output, "suspending status panel", 100, 40, &lines);
        append_pane_geometry(&mut output, &suspending);

        let mut draft = dashboard_with_session(running_session());
        draft.begin_session_operation("session-1".into(), SessionOperationKind::Launching, None);
        pin_combined_golden_operation_clock(&mut draft);
        draft.seed_standby_prompt("session-1", "a\nb\nc\nd\ne\nf\ng".into());
        draft.focus_prompt();
        let desired = draft
            .standby_prompts
            .get("session-1")
            .expect("launch draft")
            .desired_prompt_height(100);
        let lines = render_combined_golden(&mut draft, 100, 40);
        append_combined_golden(&mut output, "wrapped standby draft", 100, 40, &lines);
        append_pane_geometry(&mut output, &draft);
        writeln!(output, "desired prompt height: {desired}").unwrap();
        draft.finish_session_operation("session-1");
        draft.begin_session_operation("session-1".into(), SessionOperationKind::Suspending, None);
        pin_combined_golden_operation_clock(&mut draft);
        writeln!(
            output,
            "standby prompt during suspension: {}",
            draft.standby_prompt_session().is_some()
        )
        .unwrap();

        let mut priority = dashboard_with_session(running_session());
        priority.set_pane_size(SupportPane::Sessions, PaneSize::Standard);
        priority.set_pane_size(SupportPane::Targets, PaneSize::Maximized);
        priority.set_pane_size(SupportPane::Quota, PaneSize::Standard);
        priority.begin_session_operation("session-1".into(), SessionOperationKind::Launching, None);
        pin_combined_golden_operation_clock(&mut priority);
        priority.seed_standby_prompt("session-1", "first\nsecond\nthird".into());
        priority.focus_prompt();
        let lines = render_combined_golden(&mut priority, 100, 40);
        append_combined_golden(
            &mut output,
            "prompt then maximized then standard pane allocation",
            100,
            40,
            &lines,
        );
        append_pane_geometry(&mut output, &priority);
        let band = |full, cap| PaneBand {
            minimum: 3,
            full,
            cap,
        };
        let sizes = [
            (SupportPane::Sessions, PaneSize::Standard),
            (SupportPane::Targets, PaneSize::Maximized),
            (SupportPane::Quota, PaneSize::Standard),
            (SupportPane::Notifications, PaneSize::Standard),
        ];
        let CombinedAllocation::Fits(heights) = allocate_combined_heights(
            40,
            band(12, 10),
            band(15, 15),
            band(8, 8),
            band(3, 3),
            UpperNeeds {
                desired_prompt: 6,
                sidebar_floor: 0,
            },
            sizes,
        ) else {
            panic!("40 rows should fit");
        };
        writeln!(
            output,
            "layout allocation: prompt={}; targets={}; sessions={}; quota={}; transcript={}",
            heights.prompt, heights.targets, heights.sessions, heights.quota, heights.transcript,
        )
        .unwrap();

        use mj_core::config::SessionsSide;
        for side in [SessionsSide::Left, SessionsSide::Right] {
            for size in [PaneSize::Minimized, PaneSize::Standard, PaneSize::Maximized] {
                let mut dashboard = dashboard_with_session(running_session());
                dashboard.config.sessions_side = side;
                dashboard.set_pane_size(SupportPane::Sessions, size);
                let required = capacity_table_width(&dashboard).max(quota_pane_width(&dashboard));
                let threshold = (MINIMUM_TERMINAL_WIDTH..=480)
                    .find(|&width| width - sessions_sidebar_width(width, size) >= required)
                    .expect("support panes fit in a wide terminal");
                for width in [
                    threshold.saturating_sub(1).max(MINIMUM_TERMINAL_WIDTH),
                    threshold,
                    80,
                    480,
                ] {
                    let lines = render_combined_golden(&mut dashboard, width, 40);
                    let label = format!(
                        "support panes side={side:?} sessions={size:?} threshold={threshold}"
                    );
                    append_combined_golden(&mut output, &label, width, 40, &lines);
                    append_pane_geometry(&mut output, &dashboard);
                }
            }
        }

        for (width, height) in [(70, 25), (80, 16), (160, 16)] {
            let mut dashboard = dashboard_with_session(running_session());
            dashboard.set_workspace_names(
                (0..48)
                    .map(|index| (format!("workspace-{index}"), format!("Project {index:02}")))
                    .collect(),
            );
            dashboard.set_active_workspace(Some("workspace-0".into()));
            let lines = render_combined_golden(&mut dashboard, width, height);
            let workspace = dashboard.workspace_pane_area.expect("workspaces fit");
            let [sessions, targets, _] = dashboard.pane_areas.expect("support panes fit");
            assert!(workspace.height >= PANE_MINIMUM);
            assert!(sessions.height >= PANE_MINIMUM);
            assert_eq!(workspace.bottom(), sessions.y);
            if width == MINIMUM_TERMINAL_WIDTH {
                assert_eq!(
                    targets.width, width,
                    "exercise support panes below the sidebar"
                );
            }
            if width >= MINIMUM_TERMINAL_WIDTH && targets.width == width {
                assert_eq!(sessions.bottom(), targets.y);
            }
            assert!(dashboard.workspace_scrollbar.geometry().is_some());
            // Hard-won: 1b13e4a69: workspace rows overflowed the allocated sidebar band on short terminals.
            append_combined_golden(
                &mut output,
                "short terminal scrolls workspaces within its sidebar band",
                width,
                height,
                &lines,
            );
            append_pane_geometry(&mut output, &dashboard);
        }

        let mut session = running_session();
        session.acp_session_title = None;
        session.project_directory = Some("/actual/checkout".into());
        let session_id = session.id.clone();
        let mut go = dashboard_with_session(session);
        let mode = crate::go::GoMode {
            workspace_id: Some(mj_core::workspace::DEFAULT_WORKSPACE_ID.into()),
            last_session_id: None,
            directory: "/projects/current".into(),
            save_as_default: false,
            simple: false,
            recipe: Some(mj_core::go::GoRecipe {
                profile_id: "codex-1".into(),
                target_id: "podman".into(),
                bundle_id: Some("hel".into()),
                project_directory: None,
                create_managed_worktree: Some(false),
                subagents: Some(mj_core::subagent::SubagentPolicy::Mjolnir {
                    orchestrators: false,
                    straightforward: None,
                    subtle: None,
                }),
                additional_mounts: Vec::new(),
                resource_allocation: None,
            }),
        };
        let startup = go.state.sessions.values().next().cloned();
        go.begin_go(mode, false, startup);
        go.set_go_context(
            session_id,
            Ok(("/actual/checkout".into(), "feature-x".into())),
        );
        let mut terminal = Terminal::new(TestBackend::new(140, 45)).unwrap();
        terminal
            .draw(|frame| {
                crate::render::render(frame, &mut go);
            })
            .unwrap();
        let lines = buffer_lines(terminal.backend().buffer());
        append_combined_golden(&mut output, "selected checkout and branch", 140, 45, &lines);
        let (row, line) = lines
            .iter()
            .enumerate()
            .find(|(_, line)| line.contains(" New "))
            .expect("New action in workspace banner");
        let column = crate::test_support::cell_column(line, " New ") + 1;
        let mouse = |kind| crossterm::event::MouseEvent {
            kind,
            column,
            row: row as u16,
            modifiers: crossterm::event::KeyModifiers::NONE,
        };
        go.handle_mouse(mouse(crossterm::event::MouseEventKind::Down(
            crossterm::event::MouseButton::Left,
        )));
        let action = go.handle_mouse(mouse(crossterm::event::MouseEventKind::Up(
            crossterm::event::MouseButton::Left,
        )));
        writeln!(output, "action: {action:?}").unwrap();

        let mut failed_session = running_session();
        failed_session.state = mj_core::state::SessionState::Destroying;
        failed_session.last_error = Some("Podman exited before the workspace was removed".into());
        let failed_session_id = failed_session.id.clone();
        let mut failed = dashboard_with_session(failed_session);
        failed.set_session_attention(mj_core::snapshot_map::SnapshotMap::from([(
            failed_session_id.clone(),
            mj_core::attention::SessionAttention::Failed,
        )]));
        // The shared fixture resets updated_at, so pin the clock after building the dashboard.
        failed
            .state
            .sessions
            .get_mut(&failed_session_id)
            .expect("failed destroy session remains in the dashboard")
            .updated_at = "2099-01-01T00:00:00Z".into();
        let lines = render_combined_golden(&mut failed, 100, 40);
        append_combined_golden(
            &mut output,
            "failed destroy transition and recovery guidance",
            100,
            40,
            &lines,
        );

        let mut inline = dashboard_with_session(running_session());
        serve_attention(
            &mut inline,
            &["session-1"],
            mj_core::attention::SessionAttention::NeedsInput,
        );
        let mut request = crate::test_support::question("session-1");
        request.fields[0].title = "Which deployment path should be used?".into();
        request.fields[0].description =
            Some("Keep the question visible on short terminals.".into());
        inline
            .session_details
            .get_mut("session-1")
            .unwrap()
            .pending_elicitations = vec![request.clone()];
        crate::test_support::serve_form_card(&mut inline, "session-1", None, &request);
        inline
            .session_details
            .get_mut("session-1")
            .unwrap()
            .last_activity_at_ms = Some(0);
        inline.notifications.size = PaneSize::Maximized;
        inline.focus = Focus::Notifications;
        for (label, error) in [
            ("notification form attaches in the background", None),
            (
                "notification form attachment fails visibly",
                Some("Worker unavailable".to_owned()),
            ),
        ] {
            inline.set_notification_form_error("session-1", error.clone());
            let lines = render_combined_golden(&mut inline, 120, 44);
            append_combined_golden(&mut output, label, 120, 44, &lines);
            // Hard-won: b817d9202: compact loading/error cards reserved a hidden reply row and lost their status.
            let entries = inline.notification_entries();
            let text = inline.selected_notification_text(&entries[0]);
            let mut terminal = Terminal::new(TestBackend::new(120, 8)).unwrap();
            terminal
                .draw(|frame| {
                    crate::notifications_pane::render(
                        frame,
                        frame.area(),
                        &mut inline,
                        &entries,
                        text,
                        None,
                    );
                })
                .unwrap();
            let lines = buffer_lines(terminal.backend().buffer());
            assert!(lines.iter().any(|line| line.contains(if error.is_some() {
                "Could not load form"
            } else {
                "Loading form"
            })));
            append_combined_golden(
                &mut output,
                "compact form attachment status",
                120,
                8,
                &lines,
            );
        }
        inline.set_notification_form_error("session-1", None);
        let (chat, _answers) =
            crate::notifications_pane::tests::form_chat("session-1", request.clone());
        let mut chats = BTreeMap::from([("session-1".to_owned(), chat)]);
        let mut terminal = Terminal::new(TestBackend::new(120, 44)).unwrap();
        crate::with_no_color_override_for_test(true, || {
            terminal
                .draw(|frame| {
                    render_combined_for_test(
                        frame,
                        &mut inline,
                        &mut chats,
                        &BTreeMap::new(),
                        false,
                    );
                })
                .unwrap();
        });
        let mut lines = buffer_lines(terminal.backend().buffer());
        crate::test_support::pin_spinner_glyphs(&mut lines);
        append_combined_golden(
            &mut output,
            "notification and conversation share an inline form",
            120,
            44,
            &lines,
        );

        // Hard-won: 1f62bc101: a dismissal failure was hidden when the form replaced the card text.
        use mj_client::runtime_feed::{CardForm, NotificationCard};
        use mj_core::attention::{
            EntryMessage, NotificationDismissal, NotificationKind, NotificationStackEntry,
        };
        inline.set_notification_cards(Some(
            [(
                "session-1".into(),
                NotificationCard {
                    since_ms: 1,
                    badge: NotificationKind::NeedsInput,
                    entries: vec![NotificationStackEntry {
                        completed_at_ms: 1,
                        completed_ordinal: 1,
                        kind: NotificationKind::Important,
                        message: EntryMessage::None,
                    }],
                    dismissal: Some(NotificationDismissal::Stack { revision: 1 }),
                    holder: None,
                    form: Some(CardForm {
                        source: mj_client::runtime_feed::CardFormSource::Elicitation,
                        raised_at_ms: 2,
                        request_id: "mixed-question".into(),
                        message: "Choose a path".into(),
                    }),
                },
            )]
            .into_iter()
            .collect(),
        ));
        assert!(matches!(
            inline.handle_key(crossterm::event::KeyEvent::new(
                KeyCode::Char('n'),
                crossterm::event::KeyModifiers::ALT
            )),
            crate::DashboardAction::DismissNotification { .. }
        ));
        inline.notifications_dismissed(vec![(
            "session-1".into(),
            NotificationDismissal::Stack { revision: 1 },
            Err("permission denied".into()),
        )]);
        terminal
            .draw(|frame| {
                render_combined_for_test(frame, &mut inline, &mut chats, &BTreeMap::new(), false);
            })
            .unwrap();
        let mut lines = buffer_lines(terminal.backend().buffer());
        crate::test_support::pin_spinner_glyphs(&mut lines);
        assert!(
            lines
                .iter()
                .any(|line| line.contains("Could not clear: permission denied"))
        );
        assert!(
            lines
                .iter()
                .any(|line| line.contains("Which deployment path should be used?"))
        );
        append_combined_golden(
            &mut output,
            "inline form keeps dismissal failure visible",
            120,
            44,
            &lines,
        );
        crate::test_support::serve_form_card(&mut inline, "session-1", None, &request);
        inline.notifications.errors.clear();
        inline.clear_notice();

        inline.notifications.size = PaneSize::Standard;
        for height in [21, 25, 31, 39] {
            let mut terminal = Terminal::new(TestBackend::new(120, height)).unwrap();
            crate::with_no_color_override_for_test(true, || {
                terminal
                    .draw(|frame| {
                        render_combined_for_test(
                            frame,
                            &mut inline,
                            &mut chats,
                            &BTreeMap::new(),
                            false,
                        );
                    })
                    .unwrap();
            });
            let mut lines = buffer_lines(terminal.backend().buffer());
            crate::test_support::pin_spinner_glyphs(&mut lines);
            let card = inline.notifications_area.unwrap();
            assert!(
                lines[usize::from(card.y)..usize::from(card.bottom())]
                    .iter()
                    .any(|line| line.contains("Which deployment path should be used?"))
            );
            // Hard-won: dc29e81c6: maximize controls ignored the live form reservation and offered a size that added no rows.
            if height == 21 {
                assert!(!inline.pane_maximize_enabled(SupportPane::Quota));
                assert!(!inline.pane_maximize_enabled(SupportPane::Notifications));
            }
            // Hard-won: 4c23909e0: attaching a form replaced an otherwise usable short dashboard with the resize screen.
            assert!(lines.iter().any(|line| line.contains("Workspaces")));
            append_combined_golden(
                &mut output,
                if height >= 31 {
                    "standard notification form keeps its question readable"
                } else {
                    "short notification form keeps the dashboard usable"
                },
                120,
                height,
                &lines,
            );
        }

        // Hard-won: 1f62bc101: minimized maximize probes measured only the short published message.
        let mut choice = crate::test_support::question("session-1");
        choice.fields[0].title = "Choose a deployment target".into();
        choice.fields[0].kind = mj_core::elicitation::ElicitationFieldKind::SingleSelect {
            options: (0..20)
                .map(|index| mj_core::elicitation::ElicitationOption {
                    value: index.to_string(),
                    title: format!("Deployment target {index}"),
                    description: Some("Review this target before deploying".into()),
                    preview: None,
                })
                .collect(),
            default: None,
        };
        let (chat, _) = crate::notifications_pane::tests::form_chat("session-1", choice.clone());
        chats.insert("session-1".into(), chat);
        inline
            .session_details
            .get_mut("session-1")
            .unwrap()
            .pending_elicitations = vec![choice.clone()];
        crate::test_support::serve_form_card(&mut inline, "session-1", None, &choice);
        inline.notifications.size = PaneSize::Minimized;
        terminal
            .draw(|frame| {
                render_combined_for_test(frame, &mut inline, &mut chats, &BTreeMap::new(), false);
            })
            .unwrap();
        assert_eq!(inline.notifications_area.unwrap().height, 1);
        assert!(inline.pane_maximize_enabled(SupportPane::Notifications));
        let mut lines = buffer_lines(terminal.backend().buffer());
        crate::test_support::pin_spinner_glyphs(&mut lines);
        append_combined_golden(
            &mut output,
            "minimized notification measures its warm expanded form",
            120,
            44,
            &lines,
        );
        inline.set_pane_size(SupportPane::Notifications, PaneSize::Standard);
        assert!(inline.notification_input_needs_frame());
        terminal
            .draw(|frame| {
                render_combined_for_test(frame, &mut inline, &mut chats, &BTreeMap::new(), false);
            })
            .unwrap();
        assert!(!inline.notification_input_needs_frame());
        let standard_height = inline.notifications_area.unwrap().height;
        inline.set_pane_size(SupportPane::Notifications, PaneSize::Maximized);
        terminal
            .draw(|frame| {
                render_combined_for_test(frame, &mut inline, &mut chats, &BTreeMap::new(), false);
            })
            .unwrap();
        assert!(inline.notifications_area.unwrap().height > standard_height);

        mj_core::golden::assert_golden(
            env!("CARGO_MANIFEST_DIR"),
            "combined-dashboard-render",
            &output,
        );
    }
}
