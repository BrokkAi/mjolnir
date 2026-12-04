//! Profiles' cancellable, read-only API cost comparison.
use crate::resume::DisplayZone;
use crate::{
    DashboardAction, DashboardState, Mode,
    widgets::{Truncate, centered_modal, dismissible_modal_title, truncate_to_cells},
};
use crossterm::event::{Event, KeyCode, KeyModifiers, MouseButton, MouseEventKind};
use mj_chat::components::PopupSide;
use mj_chat::{
    components::{Checkbox, ChoiceList, ComboBox, ComboBoxState, ControlKind, Dialog, Interaction},
    selection::FrameSurfaces,
    theme,
};
use mj_core::usage::{
    CostUsdTicks, HOUR_MS, HourlyUsage, SessionUsageQuery, SessionUsageReport, UsageAgentRole,
    hour_start_ms,
};
use ratatui::{
    Frame,
    layout::{Margin, Rect},
    text::{Line, Span},
    widgets::Paragraph,
};
use std::cell::{Cell, RefCell};
use std::collections::{BTreeMap, BTreeSet};

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub(crate) enum UsageControl {
    Provider,
    Profile,
    Suspended,
    /// The hourly bar graph; its columns are the selectable hours.
    Hours,
    Changes,
    Providers,
    Rows,
    Refresh,
    Close,
}

#[derive(Debug, Clone, PartialEq, Eq)]
enum UsageRow {
    Session(String),
    Model(String, Option<String>),
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub(crate) struct SessionUsageDialog {
    pub(crate) generation: u64,
    pub(crate) query: SessionUsageQuery,
    pub(crate) report: Option<Result<SessionUsageReport, String>>,
    pub(crate) profiles: Vec<String>,
    profile_providers: BTreeMap<String, String>,
    /// The latest bars, kept while a new read is in flight so the graph the
    /// user clicked stays on screen.
    hours: Vec<HourlyUsage>,
    /// How many of the oldest `hours` the last frame had no room to draw.
    hidden_hours: Cell<usize>,
    hour_anchor: Option<i64>,
    hour_cursor: Option<i64>,
    /// The range a left-button drag covers right now, drawn but never queried
    /// until the button release commits it.
    hour_drag_preview: Option<BTreeSet<i64>>,
    hour_geometry: Cell<(Rect, u16)>,
    hour_press: Option<(usize, KeyModifiers, bool)>,
    expanded_providers: BTreeSet<String>,
    provider_keys: RefCell<Vec<Option<String>>>,
    pace_expanded: bool,
    expanded_sessions: BTreeSet<String>,
    selected_key: RefCell<Option<UsageRow>>,
    row_keys: RefCell<Vec<UsageRow>>,
    selected_row: Cell<usize>,
    combo: ComboBoxState<UsageControl>,
    popup_options: Vec<String>,
    pub(crate) form: RefCell<Dialog<UsageControl>>,
}

impl SessionUsageDialog {
    fn filter_options(&self, control: UsageControl) -> Vec<&str> {
        let choices = match control {
            UsageControl::Provider => self
                .profile_providers
                .values()
                .map(String::as_str)
                .collect::<BTreeSet<_>>()
                .into_iter()
                .collect::<Vec<_>>(),
            UsageControl::Profile => self
                .profiles
                .iter()
                .filter(|id| {
                    self.query
                        .provider
                        .as_ref()
                        .is_none_or(|name| self.profile_providers.get(*id) == Some(name))
                })
                .map(String::as_str)
                .collect(),
            _ => unreachable!("usage filter control"),
        };
        std::iter::once("All").chain(choices).collect()
    }

    fn filter_value(&self, control: UsageControl) -> Option<&str> {
        match control {
            UsageControl::Provider => self.query.provider.as_deref(),
            UsageControl::Profile => self.query.profile.as_deref(),
            _ => unreachable!("usage filter control"),
        }
    }
}

fn filter_index(options: &[&str], value: Option<&str>) -> usize {
    options
        .iter()
        .enumerate()
        .skip(1)
        .find_map(|(index, &option)| (Some(option) == value).then_some(index))
        .unwrap_or(0)
}

impl DashboardState {
    pub(crate) fn begin_session_usage_report(&mut self, profile: Option<String>) {
        self.usage_request_generation = self.usage_request_generation.wrapping_add(1);
        let mut form = Dialog::default();
        form.focus(UsageControl::Provider);
        self.mode = Mode::SessionUsageReport(SessionUsageDialog {
            generation: self.usage_request_generation,
            query: SessionUsageQuery {
                profile,
                ..SessionUsageQuery::default()
            },
            report: None,
            profiles: self.config.profiles.keys().cloned().collect(),
            profile_providers: BTreeMap::new(),
            hours: Vec::new(),
            hidden_hours: Cell::new(0),
            hour_anchor: None,
            hour_cursor: None,
            hour_drag_preview: None,
            hour_geometry: Cell::new((Rect::default(), 1)),
            hour_press: None,
            expanded_providers: BTreeSet::new(),
            pace_expanded: true,
            expanded_sessions: BTreeSet::new(),
            provider_keys: RefCell::new(Vec::new()),
            selected_key: RefCell::new(None),
            row_keys: RefCell::new(Vec::new()),
            selected_row: Cell::new(0),
            combo: ComboBoxState::default(),
            popup_options: Vec::new(),
            form: RefCell::new(form),
        });
    }

    /// The terminal task owner uses this identity to cancel obsolete reads.
    pub fn session_usage_request(&self) -> Option<(u64, SessionUsageQuery)> {
        match &self.mode {
            Mode::SessionUsageReport(dialog) => Some((dialog.generation, dialog.query.clone())),
            _ => None,
        }
    }

    pub fn apply_session_usage_result(
        &mut self,
        generation: u64,
        result: Result<SessionUsageReport, String>,
    ) {
        if self.session_usage_request().map(|r| r.0) != Some(generation) {
            return;
        }
        if let Err(error) = &result {
            self.set_failure_notice(format!("Usage Dashboard: {error}"));
        }
        if let Mode::SessionUsageReport(dialog) = &mut self.mode {
            if let Ok(report) = &result {
                dialog.hours = report.hours.clone();
                let graph_hours: BTreeSet<_> =
                    report.hours.iter().map(|hour| hour.start_ms).collect();
                if dialog
                    .hour_anchor
                    .is_some_and(|hour| !graph_hours.contains(&hour))
                {
                    dialog.hour_anchor = None;
                }
                if dialog
                    .hour_cursor
                    .is_some_and(|hour| !graph_hours.contains(&hour))
                {
                    dialog.hour_cursor = None;
                }
                let visible_hours =
                    &dialog.hours[dialog.hidden_hours.get().min(dialog.hours.len())..];
                let cursor = visible_hours
                    .iter()
                    .position(|hour| Some(hour.start_ms) == dialog.hour_cursor)
                    .unwrap_or(visible_hours.len().saturating_sub(1));
                dialog
                    .form
                    .get_mut()
                    .set_selected(UsageControl::Hours, cursor);
                dialog.profiles = dialog
                    .profiles
                    .iter()
                    .chain(&report.profiles)
                    .chain(report.profile_providers.keys())
                    .cloned()
                    .collect::<std::collections::BTreeSet<_>>()
                    .into_iter()
                    .collect();
                dialog
                    .profile_providers
                    .clone_from(&report.profile_providers);
                let provider_removed = dialog.query.provider.as_ref().is_some_and(|selected| {
                    !dialog
                        .profile_providers
                        .values()
                        .any(|name| name == selected)
                });
                if provider_removed {
                    dialog.query.provider = None;
                }
                let profile_moved = dialog.query.profile.is_some()
                    && !dialog.query.includes_profile(
                        dialog.query.profile.as_deref(),
                        &dialog.profile_providers,
                    );
                if profile_moved {
                    dialog.query.profile = None;
                }
                let mut reload = provider_removed || profile_moved;
                if let Some(selected) = &mut dialog.query.hour_starts_ms {
                    let before = selected.len();
                    selected.retain(|hour| graph_hours.contains(hour));
                    if selected.is_empty() {
                        dialog.query.hour_starts_ms = None;
                        dialog.hour_anchor = None;
                        dialog.hour_cursor = None;
                    }
                    reload |= dialog.query.hour_starts_ms.as_ref().map_or(0, |s| s.len()) != before
                        || dialog.query.hour_starts_ms.is_none();
                }
                if reload {
                    self.usage_request_generation = self.usage_request_generation.wrapping_add(1);
                    dialog.generation = self.usage_request_generation;
                    dialog.report = None;
                    return;
                }
            }
            dialog.report = Some(result);
        }
    }

    pub(crate) fn handle_session_usage_report_event(
        &mut self,
        event: Event,
        mut dialog: SessionUsageDialog,
    ) -> DashboardAction {
        let mut modifiers = match event {
            Event::Mouse(mouse) => Some(mouse.modifiers),
            Event::Key(key) => Some(key.modifiers),
            _ => None,
        };
        let mut dragged = false;
        if let Event::Mouse(mouse) = event {
            let (rect, pitch) = dialog.hour_geometry.get();
            let index = rect
                .contains((mouse.column, mouse.row).into())
                .then(|| usize::from((mouse.column - rect.x) / pitch));
            match mouse.kind {
                MouseEventKind::Down(MouseButton::Left) if index.is_some() => {
                    dialog.hour_press = Some((index.unwrap_or(0), mouse.modifiers, false));
                }
                MouseEventKind::Drag(MouseButton::Left) => {
                    if let (Some((start, _, moved)), Some(end)) = (&mut dialog.hour_press, index) {
                        *moved |= *start != end;
                        if *moved {
                            let hidden = dialog.hidden_hours.get();
                            let a = *start + hidden;
                            let b = end + hidden;
                            // A drag previews its range without touching the
                            // query: the report stays put until the release
                            // commits, and a release outside the chart commits
                            // nothing.
                            dialog.hour_drag_preview = Some(
                                dialog
                                    .hours
                                    .iter()
                                    .enumerate()
                                    .filter_map(|(i, h)| {
                                        (a.min(b)..=a.max(b)).contains(&i).then_some(h.start_ms)
                                    })
                                    .collect(),
                            );
                        }
                    }
                }
                MouseEventKind::Up(MouseButton::Left) => {
                    dialog.hour_drag_preview = None;
                    if let Some((start, down_modifiers, moved)) = dialog.hour_press.take() {
                        modifiers = Some(mouse.modifiers | down_modifiers);
                        if moved && let Some(end) = index {
                            let hidden = dialog.hidden_hours.get();
                            let a = start + hidden;
                            let b = end + hidden;
                            dialog.query.hour_starts_ms = Some(
                                dialog
                                    .hours
                                    .iter()
                                    .enumerate()
                                    .filter_map(|(i, h)| {
                                        (a.min(b)..=a.max(b)).contains(&i).then_some(h.start_ms)
                                    })
                                    .collect(),
                            );
                            dialog.hour_anchor = dialog.hours.get(a).map(|h| h.start_ms);
                            dialog.hour_cursor = dialog.hours.get(b).map(|h| h.start_ms);
                            dialog.query.hour_start_ms = None;
                            dragged = true;
                        }
                    }
                }
                _ => {}
            }
        }
        let hours_focused = dialog.form.get_mut().is_focused(UsageControl::Hours);
        let rows_focused = dialog.form.get_mut().is_focused(UsageControl::Rows);
        let providers_focused = dialog.form.get_mut().is_focused(UsageControl::Providers);
        let result = dialog.form.get_mut().handle(&event);
        self.last_event_consumed.set(result.consumed);
        let mut action = dialog.combo.route(result.action);
        if let Event::Key(key) = event
            && key.modifiers == KeyModifiers::SHIFT
            && matches!(key.code, KeyCode::Left | KeyCode::Right)
            && hours_focused
        {
            let count = dialog.hours.len().saturating_sub(dialog.hidden_hours.get());
            let current = dialog.hours[dialog.hidden_hours.get().min(dialog.hours.len())..]
                .iter()
                .position(|hour| Some(hour.start_ms) == dialog.hour_cursor)
                .unwrap_or(count.saturating_sub(1));
            if dialog.hour_anchor.is_none() {
                dialog.hour_anchor = dialog
                    .hours
                    .get(dialog.hidden_hours.get() + current)
                    .map(|hour| hour.start_ms);
            }
            let next = if key.code == KeyCode::Left {
                current.saturating_sub(1)
            } else {
                (current + 1).min(count.saturating_sub(1))
            };
            dialog
                .form
                .get_mut()
                .set_selected(UsageControl::Hours, next);
            action = Some(Interaction::Select(UsageControl::Hours, next));
        }
        if let Event::Key(key) = event
            && key.modifiers.is_empty()
            && matches!(
                key.code,
                KeyCode::Left | KeyCode::Right | KeyCode::Char(' ')
            )
            && providers_focused
        {
            dialog.form.get_mut().focus(UsageControl::Providers);
            action = Some(Interaction::Activate(UsageControl::Providers));
        }
        let selected_usage_row = dialog.selected_key.borrow().clone();
        if let Event::Key(key) = event
            && key.modifiers.is_empty()
            && rows_focused
            && matches!(
                key.code,
                KeyCode::Left | KeyCode::Right | KeyCode::Enter | KeyCode::Char(' ')
            )
            && let Some(row) = selected_usage_row
        {
            let id = match &row {
                UsageRow::Session(id) | UsageRow::Model(id, _) => id.clone(),
            };
            let has_models = dialog
                .report
                .as_ref()
                .and_then(|r| r.as_ref().ok())
                .is_some_and(|r| {
                    r.sessions
                        .iter()
                        .any(|s| s.session_id == id && !s.models.is_empty())
                });
            if has_models {
                match key.code {
                    KeyCode::Left => {
                        dialog.expanded_sessions.remove(&id);
                        *dialog.selected_key.borrow_mut() = Some(UsageRow::Session(id));
                    }
                    KeyCode::Right => {
                        dialog.expanded_sessions.insert(id);
                    }
                    _ if matches!(row, UsageRow::Session(_))
                        && !dialog.expanded_sessions.remove(&id) =>
                    {
                        dialog.expanded_sessions.insert(id);
                    }
                    _ => {}
                }
            }
            action = None;
        }
        if dragged {
            action = None;
        }
        let mut reload = dragged;
        match action {
            Some(Interaction::Cancel | Interaction::Activate(UsageControl::Close)) => {
                self.cancel_modal();
                return DashboardAction::None;
            }
            Some(Interaction::Activate(
                control @ (UsageControl::Provider | UsageControl::Profile),
            )) => {
                let options = dialog.filter_options(control);
                let index = filter_index(&options, dialog.filter_value(control));
                // Reports can refresh while this popup is open. Keep its row
                // indices tied to the choices the user opened it with.
                dialog.popup_options = options.into_iter().map(str::to_owned).collect();
                dialog.combo.open(control, index);
            }
            Some(Interaction::ComboBoxCommit(
                control @ (UsageControl::Provider | UsageControl::Profile),
                index,
            )) => {
                if let Some(value) = dialog.popup_options.get(index)
                    && (index == 0 || dialog.filter_options(control)[1..].contains(&value.as_str()))
                {
                    let value = (index != 0).then(|| value.clone());
                    match control {
                        UsageControl::Provider => {
                            dialog.query.provider = value;
                            if !dialog.query.includes_profile(
                                dialog.query.profile.as_deref(),
                                &dialog.profile_providers,
                            ) {
                                dialog.query.profile = None;
                            }
                        }
                        UsageControl::Profile => dialog.query.profile = value,
                        _ => unreachable!("usage filter control"),
                    }
                    reload = true;
                }
            }
            Some(Interaction::Select(UsageControl::Hours, index)) => {
                if let Some(bar) = dialog.hours.get(dialog.hidden_hours.get() + index) {
                    let hour = bar.start_ms;
                    let modifiers = modifiers.unwrap_or(KeyModifiers::NONE);
                    let shift = modifiers.contains(KeyModifiers::SHIFT);
                    let ctrl = modifiers.contains(KeyModifiers::CONTROL);
                    let single_click = !shift
                        && !ctrl
                        && matches!(event, Event::Mouse(m) if matches!(m.kind, MouseEventKind::Up(MouseButton::Left)))
                        && dialog
                            .query
                            .hour_starts_ms
                            .as_ref()
                            .is_some_and(|s| s.len() == 1 && s.contains(&hour));
                    let selected = if single_click {
                        BTreeSet::new()
                    } else if shift {
                        let anchor = *dialog.hour_anchor.get_or_insert(hour);
                        let range = dialog.hours.iter().filter_map(|bar| {
                            (anchor.min(hour)..=anchor.max(hour))
                                .contains(&bar.start_ms)
                                .then_some(bar.start_ms)
                        });
                        let mut selected = if ctrl {
                            dialog.query.hour_starts_ms.clone().unwrap_or_else(|| {
                                dialog.hours.iter().map(|bar| bar.start_ms).collect()
                            })
                        } else {
                            BTreeSet::new()
                        };
                        selected.extend(range);
                        selected
                    } else if ctrl {
                        dialog.hour_anchor = Some(hour);
                        let mut selected =
                            dialog.query.hour_starts_ms.clone().unwrap_or_else(|| {
                                dialog.hours.iter().map(|bar| bar.start_ms).collect()
                            });
                        if !selected.remove(&hour) {
                            selected.insert(hour);
                        }
                        selected
                    } else {
                        dialog.hour_anchor = Some(hour);
                        BTreeSet::from([hour])
                    };
                    dialog.hour_cursor = Some(hour);
                    dialog.query.hour_start_ms = None;
                    if selected.is_empty() {
                        dialog.query.hour_starts_ms = None;
                        dialog.hour_anchor = None;
                        dialog.hour_cursor = None;
                    } else {
                        dialog.query.hour_starts_ms = Some(selected);
                    }
                    reload = true;
                }
            }
            Some(Interaction::Activate(UsageControl::Hours)) => {
                let had_selection = dialog.query.hour_starts_ms.take().is_some();
                let had_legacy_hour = dialog.query.hour_start_ms.take().is_some();
                reload = had_selection || had_legacy_hour;
                dialog.hour_anchor = None;
                dialog.hour_cursor = None;
                dialog.form.get_mut().set_selected(
                    UsageControl::Hours,
                    dialog
                        .hours
                        .len()
                        .saturating_sub(dialog.hidden_hours.get() + 1),
                );
            }
            Some(
                Interaction::Select(UsageControl::Changes, _)
                | Interaction::Activate(UsageControl::Changes),
            ) => {
                let index = dialog
                    .form
                    .get_mut()
                    .selected(UsageControl::Changes)
                    .unwrap_or(0);
                if let Some(change) = dialog
                    .report
                    .as_ref()
                    .and_then(|r| r.as_ref().ok())
                    .and_then(|r| r.role_changes.get(index))
                {
                    let start = hour_start_ms(change.changed_at_ms);
                    dialog.query.hour_start_ms = None;
                    let selected: BTreeSet<_> = dialog
                        .hours
                        .iter()
                        .filter(|hour| hour.start_ms >= start)
                        .map(|hour| hour.start_ms)
                        .collect();
                    dialog.query.hour_starts_ms = (!selected.is_empty()).then_some(selected);
                    dialog.hour_anchor = dialog.query.hour_starts_ms.as_ref().map(|_| start);
                    dialog.hour_cursor = dialog
                        .query
                        .hour_starts_ms
                        .as_ref()
                        .and_then(|_| dialog.hours.last().map(|hour| hour.start_ms));
                    reload = true;
                }
            }
            Some(Interaction::Toggle(UsageControl::Suspended)) => {
                dialog.query.include_suspended = !dialog.query.include_suspended;
                reload = true;
            }
            Some(Interaction::Activate(UsageControl::Refresh)) => reload = true,
            Some(Interaction::Select(UsageControl::Rows, index)) => {
                *dialog.selected_key.borrow_mut() = dialog.row_keys.borrow().get(index).cloned();
                dialog.selected_row.set(index);
                if matches!(event, Event::Mouse(m) if matches!(m.kind, MouseEventKind::Up(MouseButton::Left)))
                    && let Some(UsageRow::Session(id)) =
                        dialog.row_keys.borrow().get(index).cloned()
                    && dialog
                        .report
                        .as_ref()
                        .and_then(|r| r.as_ref().ok())
                        .is_some_and(|r| {
                            r.sessions
                                .iter()
                                .any(|s| s.session_id == id && !s.models.is_empty())
                        })
                    && !dialog.expanded_sessions.remove(&id)
                {
                    dialog.expanded_sessions.insert(id);
                }
            }
            Some(Interaction::Select(UsageControl::Providers, index)) if matches!(event, Event::Mouse(m) if matches!(m.kind, MouseEventKind::Up(MouseButton::Left))) => {
                if let Some(key) = dialog.provider_keys.borrow().get(index).cloned() {
                    if let Some(key) = key {
                        if !dialog.expanded_providers.remove(&key) {
                            dialog.expanded_providers.insert(key);
                        }
                    } else {
                        dialog.pace_expanded = !dialog.pace_expanded;
                    }
                }
            }
            Some(Interaction::Activate(UsageControl::Providers)) => {
                if let Some(index) = dialog.form.get_mut().selected(UsageControl::Providers)
                    && let Some(key) = dialog.provider_keys.borrow().get(index).cloned()
                {
                    if let Some(key) = key {
                        if !dialog.expanded_providers.remove(&key) {
                            dialog.expanded_providers.insert(key);
                        }
                    } else {
                        dialog.pace_expanded = match event {
                            Event::Key(k) if k.code == KeyCode::Left => false,
                            Event::Key(k) if k.code == KeyCode::Right => true,
                            _ => !dialog.pace_expanded,
                        };
                    }
                }
            }
            _ => {}
        }
        if dialog.combo.open_id().is_none() {
            dialog.popup_options.clear();
        }
        if reload {
            self.usage_request_generation = self.usage_request_generation.wrapping_add(1);
            dialog.generation = self.usage_request_generation;
            dialog.report = None;
        }
        self.mode = Mode::SessionUsageReport(dialog);
        DashboardAction::None
    }
}

/// A cost, or `?` when it cannot be known. `+` marks a known cost that
/// running or unreported turns may add to.
fn dollars(cost: CostUsdTicks, partial: bool) -> String {
    let Ok(ticks) = cost else {
        return "?".into();
    };
    let plus = if partial { "+" } else { "" };
    if ticks > 0 && ticks < 10_000_000 {
        return format!("<$0.001{plus}");
    }
    format!("${:.3}{plus}", ticks as f64 / 10_000_000_000.0)
}

/// A token count with thousands separators, e.g. `1,100,000`.
fn format_tokens(tokens: u64) -> String {
    let digits = tokens.to_string();
    let mut out = String::with_capacity(digits.len() + digits.len() / 3);
    for (index, character) in digits.chars().enumerate() {
        if index > 0 && (digits.len() - index).is_multiple_of(3) {
            out.push(',');
        }
        out.push(character);
    }
    out
}

/// The shared column layout of the pinned sessions-table header, the session
/// rows, and their model sub-rows, so all three align cell for cell.
#[derive(Clone, Copy)]
struct SessionTable {
    session: usize,
    profile: Option<usize>,
    est: usize,
    tokens: Option<usize>,
    coverage: Option<usize>,
}

impl SessionTable {
    const MIN_EST: usize = 9;
    const MIN_SESSION: usize = 16;
    const GAP: usize = 2;

    fn for_sessions(width: u16, sessions: &[mj_core::usage::SessionUsageEstimate]) -> Self {
        let width = usize::from(width);
        let mut est = Self::MIN_EST;
        let mut max_tokens = 11usize;
        for session in sessions {
            est = est.max(dollars(session.cost_usd_ticks, session.is_partial()).len());
            max_tokens = max_tokens.max(session_tokens(session).len());
            for model in &session.models {
                est = est.max(dollars(model.cost_usd_ticks, model.unreported_turns > 0).len());
                if let Some(counter) = model.totals.get("total_tokens") {
                    max_tokens = max_tokens.max(format_tokens(counter.tokens).len());
                }
            }
        }
        let fits = |profile: Option<usize>, tokens: Option<usize>, coverage: Option<usize>| {
            let extra = [profile, tokens, coverage].into_iter().flatten().count();
            let fixed = est
                + [profile, tokens, coverage]
                    .into_iter()
                    .flatten()
                    .sum::<usize>()
                + Self::GAP * (extra + 1);
            width.saturating_sub(fixed) >= Self::MIN_SESSION
        };
        let (profile, tokens, coverage) =
            if width >= 84 && fits(Some(12), Some(max_tokens.max(12)), Some(18)) {
                (Some(12), Some(max_tokens.max(12)), Some(18))
            } else if width >= 72 && fits(Some(9), Some(max_tokens), Some(14)) {
                // Standard 80-column terminals keep every column including Coverage.
                (Some(9), Some(max_tokens), Some(14))
            } else if width >= 58 && fits(Some(9), Some(max_tokens), None) {
                (Some(9), Some(max_tokens), None)
            } else {
                (None, None, None)
            };
        let extra = [profile, tokens, coverage].into_iter().flatten().count();
        let fixed = est
            + [profile, tokens, coverage]
                .into_iter()
                .flatten()
                .sum::<usize>()
            + Self::GAP * (extra + 1);
        Self {
            session: width.saturating_sub(fixed),
            profile,
            est,
            tokens,
            coverage,
        }
    }
}

enum CellAlign {
    Left,
    Right,
}

/// One cell of the sessions table, truncated to its column and padded with
/// cells (not bytes) so wide titles never shift the columns after it.
fn table_cell(text: &str, width: usize, align: CellAlign, options: Truncate) -> String {
    let text = truncate_to_cells(text, width, options);
    let fill = width.saturating_sub(Line::raw(text.as_str()).width());
    match align {
        CellAlign::Left => format!("{text}{:fill$}", ""),
        CellAlign::Right => format!("{:fill$}{text}", ""),
    }
}

/// One row of the unified sessions table, as text and styles per column.
struct TableRow<'a> {
    name: &'a str,
    name_style: ratatui::style::Style,
    rest_style: ratatui::style::Style,
    profile: &'a str,
    est: &'a str,
    tokens: &'a str,
    coverage: &'a str,
}

/// One row of the unified sessions table: header, session, or model sub-row.
/// The name cell is plain-truncated so a model row's tree indent survives.
fn table_line(table: &SessionTable, row: TableRow<'_>) -> Line<'static> {
    let gap = || Span::raw(" ".repeat(SessionTable::GAP));
    let mut spans = vec![Span::styled(
        table_cell(row.name, table.session, CellAlign::Left, Truncate::PLAIN),
        row.name_style,
    )];
    if let Some(width) = table.profile {
        spans.push(gap());
        spans.push(Span::styled(
            table_cell(row.profile, width, CellAlign::Left, Truncate::PLAIN),
            row.rest_style,
        ));
    }
    spans.push(gap());
    spans.push(Span::styled(
        table_cell(row.est, table.est, CellAlign::Right, Truncate::PLAIN),
        row.rest_style,
    ));
    if let Some(width) = table.tokens {
        spans.push(gap());
        spans.push(Span::styled(
            table_cell(row.tokens, width, CellAlign::Right, Truncate::PLAIN),
            row.rest_style,
        ));
    }
    if let Some(width) = table.coverage {
        spans.push(gap());
        spans.push(Span::styled(
            table_cell(row.coverage, width, CellAlign::Left, Truncate::PLAIN),
            row.rest_style,
        ));
    }
    Line::from(spans)
}

/// The sessions table's pinned header row.
fn table_header(table: &SessionTable) -> Line<'static> {
    table_line(
        table,
        TableRow {
            name: "Session / Model",
            name_style: theme::muted(),
            rest_style: theme::muted(),
            profile: "Profile",
            est: "Est $",
            tokens: "Tokens",
            coverage: "Coverage",
        },
    )
}

/// The Tokens cell of a session row: the sum of the models' `total_tokens`,
/// `+` when any model reported none or has unreported turns, `—` when no
/// model reported tokens at all.
fn session_tokens(session: &mj_core::usage::SessionUsageEstimate) -> String {
    let mut total = 0u64;
    let mut reported = false;
    let mut partial = session.is_partial();
    for model in &session.models {
        match model.totals.get("total_tokens") {
            Some(counter) => {
                reported = true;
                total = total.saturating_add(counter.tokens);
                partial |= model.unreported_turns > 0;
            }
            None => partial = true,
        }
    }
    if !reported {
        return "—".into();
    }
    format!("{}{}", format_tokens(total), if partial { "+" } else { "" })
}

#[derive(Default)]
struct Provider {
    profiles: BTreeSet<String>,
    quota: Vec<mj_core::usage::ProfileQuotaUsage>,
    cost: u64,
    unknown_cost: bool,
    partial: bool,
    roles: BTreeMap<UsageAgentRole, Role>,
}
#[derive(Default)]
struct Role {
    cost: u64,
    unknown_cost: bool,
    tokens: u64,
    sub_cost: u64,
    sub_tokens: u64,
    models: BTreeMap<String, u64>,
    unreported: u64,
}

fn allocations(values: &[u64], total: u64) -> Vec<u64> {
    let sum: u128 = values.iter().map(|v| u128::from(*v)).sum();
    if sum == 0 {
        return vec![0; values.len()];
    }
    let mut out: Vec<u64> = values
        .iter()
        .map(|v| (u128::from(*v) * u128::from(total) / sum) as u64)
        .collect();
    let mut order: Vec<_> = (0..values.len()).collect();
    order.sort_by_key(|&i| {
        (
            std::cmp::Reverse(u128::from(values[i]) * u128::from(total) % sum),
            i,
        )
    });
    for &i in order
        .iter()
        .take(total.saturating_sub(out.iter().sum()) as usize)
    {
        out[i] += 1;
    }
    out
}

fn pace(quota: &[mj_core::usage::ProfileQuotaUsage], duration: u64) -> (Option<u64>, bool) {
    let equal = quota.iter().any(|q| q.monthly_price_usd.unwrap_or(0) == 0);
    let mut weight = 0.0;
    let mut sum = 0.0;
    let mut partial = false;
    for q in quota {
        let elapsed = q.covered_seconds.unwrap_or(duration);
        let Some(used) = q.consumed_basis_points.filter(|_| elapsed >= 60) else {
            partial = true;
            continue;
        };
        let w = if equal {
            1.0
        } else {
            f64::from(q.monthly_price_usd.unwrap_or(0))
        };
        weight += w;
        sum += w * used as f64 / 10_000.0 * 604_800.0 / elapsed as f64;
        partial |= q.partial || elapsed < duration;
    }
    (
        (weight > 0.0).then(|| (100.0 * sum / weight).round() as u64),
        partial,
    )
}

fn forecast(pace: u64, projections: &[(f64, Option<i64>, f64)], now: i64) -> String {
    if pace == 0 {
        return "idle".into();
    }
    if !projections.is_empty() {
        let total_weight: f64 = projections.iter().map(|p| p.2).sum();
        if total_weight > 0.0 {
            let tank: f64 = projections
                .iter()
                .map(|&(left, _, weight)| left * weight)
                .sum::<f64>()
                / total_weight;
            let mut actual_unused = 0.0;
            let mut accounts: Vec<_> = projections
                .iter()
                .map(|&(left, reset, weight)| {
                    (
                        left * weight / total_weight,
                        reset,
                        weight / total_weight,
                        false,
                    )
                })
                .collect();
            let rate = pace as f64 / 168.0;
            let end = now + 604_800;
            let mut t = now as f64;
            while t < end as f64 {
                for account in &mut accounts {
                    while account.1.is_some_and(|reset| reset as f64 <= t) {
                        if !account.3 {
                            actual_unused += account.0;
                            account.3 = true;
                        }
                        account.0 = 100.0 * account.2;
                        account.1 = account.1.map(|reset| reset + 604_800);
                    }
                }
                let next = accounts
                    .iter()
                    .filter_map(|a| a.1)
                    .min()
                    .unwrap_or(end)
                    .min(end) as f64;
                let mut hours = (next - t) / 3600.0;
                while hours > 0.0 {
                    let active_weight: f64 =
                        accounts.iter().filter(|a| a.0 > 1e-9).map(|a| a.2).sum();
                    if active_weight == 0.0 {
                        let minutes = ((t - now as f64) / 60.0).ceil() as u64;
                        return if minutes == 0 {
                            "dry now".into()
                        } else if minutes >= 1440 {
                            format!("dry in {}d {}h", minutes / 1440, minutes % 1440 / 60)
                        } else {
                            format!("dry in {}h {}m", minutes / 60, minutes % 60)
                        };
                    }
                    let depletion = accounts
                        .iter()
                        .filter(|a| a.0 > 1e-9)
                        .map(|a| a.0 * active_weight / (rate * a.2))
                        .fold(f64::INFINITY, f64::min);
                    let step = hours.min(depletion);
                    for account in &mut accounts {
                        if account.0 > 1e-9 {
                            account.0 =
                                (account.0 - rate * account.2 / active_weight * step).max(0.0);
                        }
                    }
                    t += step * 3600.0;
                    hours -= step;
                }
                t = next;
            }
            for account in &accounts {
                if !account.3 {
                    actual_unused += account.0;
                }
            }
            let unused = (actual_unused.round() as u64).min(tank.round() as u64);
            return if pace > 105 {
                "tight · safe 7d".into()
            } else if unused >= 20 || (pace < 80 && unused > 0) {
                format!("slack · ~{unused}% unused")
            } else {
                "on pace · safe".into()
            };
        }
    }
    if pace < 80 {
        format!("slack · ~{}% unused", 100 - pace)
    } else if pace <= 105 {
        "on pace · safe".into()
    } else if projections.is_empty() {
        "over pace".into()
    } else {
        "tight · safe 7d".into()
    }
}

fn meridian(pct: Option<u64>, width: usize, thin: bool) -> String {
    if width == 0 {
        return String::new();
    }
    let Some(pct) = pct else {
        return "┄".repeat(width);
    };
    let mid = width / 2;
    let filled = ((pct.min(200) as f64 / 100.0 * mid as f64).round() as usize).min(width - 1);
    (0..width)
        .map(|i| {
            if i == mid {
                if thin {
                    '┆'
                } else if pct > 100 {
                    '┼'
                } else {
                    '│'
                }
            } else if i < filled + usize::from(filled >= mid) {
                if thin { '─' } else { '━' }
            } else {
                '·'
            }
        })
        .collect()
}

fn is_weekly_projection(p: &mj_core::usage::ProfileQuotaProjection) -> bool {
    p.is_weekly_window.unwrap_or_else(|| {
        if p.is_short_window {
            return false;
        }
        let label = p.window_label.to_ascii_lowercase();
        matches!(label.trim(), "week" | "weekly" | "7d")
    })
}

fn provider_rows(
    dialog: &SessionUsageDialog,
    report: &SessionUsageReport,
    width: u16,
) -> (Vec<Line<'static>>, Vec<Option<usize>>, Vec<Option<String>>) {
    let label = |id: &str| {
        report
            .profile_providers
            .get(id)
            .cloned()
            .unwrap_or_else(|| format!("{id} (unconfigured)"))
    };
    let mut providers: BTreeMap<String, Provider> = BTreeMap::new();
    for q in &report.quota_usage {
        let p = providers.entry(label(&q.profile)).or_default();
        p.profiles.insert(q.profile.clone());
        p.quota.push(q.clone());
    }
    for p in report
        .quota_projections
        .iter()
        .filter(|p| is_weekly_projection(p))
    {
        providers
            .entry(label(&p.profile_id))
            .or_default()
            .profiles
            .insert(p.profile_id.clone());
    }
    for u in &report.profile_usage {
        let key = u
            .profile
            .as_deref()
            .map_or_else(|| "Unattributed profile".to_owned(), label);
        let provider = providers.entry(key).or_default();
        provider.cost = provider.cost.saturating_add(u.cost_usd_ticks.unwrap_or(0));
        provider.unknown_cost |= u.cost_usd_ticks.is_err();
        provider.partial |= u.coverage.is_partial();
    }
    for u in &report.profile_role_usage {
        let key = u
            .profile
            .as_deref()
            .map_or_else(|| "Unattributed profile".to_owned(), label);
        let provider = providers.entry(key).or_default();
        let is_subscription = u
            .profile
            .as_ref()
            .is_some_and(|id| provider.profiles.contains(id));
        let role = provider.roles.entry(u.role).or_default();
        for model in &u.models {
            role.cost = role.cost.saturating_add(model.cost_usd_ticks.unwrap_or(0));
            role.unknown_cost |= model.cost_usd_ticks.is_err();
            if is_subscription {
                role.sub_cost = role
                    .sub_cost
                    .saturating_add(model.cost_usd_ticks.unwrap_or(0));
                role.sub_tokens = role
                    .sub_tokens
                    .saturating_add(model.totals.get("total_tokens").map_or(0, |t| t.tokens));
            }
            role.tokens = role
                .tokens
                .saturating_add(model.totals.get("total_tokens").map_or(0, |t| t.tokens));
            let name = model
                .model
                .clone()
                .unwrap_or_else(|| "Unknown model".into());
            let amount = model.cost_usd_ticks.unwrap_or(0);
            let total = role.models.entry(name).or_default();
            *total = total.saturating_add(amount);
            role.unreported += model.unreported_turns;
        }
    }
    let duration: u64 = dialog
        .query
        .selected_intervals(report.until_ms)
        .into_iter()
        .map(|(start, end)| (end - start).saturating_add(1).max(0) as u64 / 1000)
        .sum();
    let gauge_width = if width >= 95 {
        25
    } else if width >= 75 {
        17
    } else {
        0
    };
    let scale = match gauge_width {
        25 => "0%        100%      200%+",
        17 => "0%    100%  200%+",
        _ => "",
    };
    let mut lines = vec![Line::styled(
        format!(
            "{:<26}{scale}   Pace      Tank    Est $   Forecast / Models",
            "▾ Weekly Pace"
        ),
        theme::muted(),
    )];
    let mut map = vec![Some(0)];
    let mut keys = vec![None];
    let mut forecasts = Vec::new();
    for (name, provider) in providers {
        let index = keys.len();
        keys.push(Some(name.clone()));
        let mut quota = provider.quota.clone();
        for profile in &provider.profiles {
            if !quota.iter().any(|q| &q.profile == profile) {
                quota.push(mj_core::usage::ProfileQuotaUsage {
                    profile: profile.clone(),
                    ..Default::default()
                });
            }
        }
        let (pct, partial) = pace(&quota, duration);
        let equal = provider.profiles.iter().any(|profile| {
            provider
                .quota
                .iter()
                .find(|q| &q.profile == profile)
                .and_then(|q| q.monthly_price_usd)
                .unwrap_or(0)
                == 0
        });
        let mut weekly = Vec::new();
        for profile in &provider.profiles {
            let projection = report
                .quota_projections
                .iter()
                .filter(|p| p.profile_id == *profile && is_weekly_projection(p))
                .min_by_key(|p| p.window_label.len());
            if let Some(p) = projection {
                let weight = if equal {
                    1.0
                } else {
                    provider
                        .quota
                        .iter()
                        .find(|q| q.profile == *profile)
                        .and_then(|q| q.monthly_price_usd)
                        .filter(|p| *p > 0)
                        .map_or(1.0, f64::from)
                };
                weekly.push((p, weight));
            }
        }
        let weight: f64 = weekly.iter().map(|(_, w)| w).sum();
        let tank = if weight > 0.0 {
            format!(
                "{:.0}% left",
                weekly
                    .iter()
                    .map(|(p, w)| f64::from(p.remaining_percent) * w)
                    .sum::<f64>()
                    / weight
            )
        } else if provider.quota.is_empty() {
            "∞".into()
        } else {
            "?".into()
        };
        let now = mj_core::clock::epoch_seconds() as i64;
        let live: Vec<_> = weekly
            .iter()
            .map(|(p, w)| {
                (
                    f64::from(p.remaining_percent),
                    p.resets_at_epoch_seconds.filter(|r| *r > now),
                    *w,
                )
            })
            .collect();
        let note = pct.map_or_else(
            || {
                if provider.quota.is_empty() && weekly.is_empty() {
                    "usage-billed".into()
                } else {
                    "unmeasured".into()
                }
            },
            |p| forecast(p, &live, now),
        );
        let gauge = meridian(pct, gauge_width, false);
        let arrow = if dialog.expanded_providers.contains(&name) {
            '▾'
        } else {
            '▸'
        };
        let amount = dollars(
            if provider.unknown_cost {
                Err(mj_core::usage::UnknownCost)
            } else {
                Ok(provider.cost)
            },
            provider.partial,
        );
        let pace_text = pct.map_or_else(
            || {
                if provider.quota.is_empty() && weekly.is_empty() {
                    "payg".into()
                } else {
                    "?".into()
                }
            },
            |p| format!("{}{p}%", if partial { "~" } else { "" }),
        );
        let color = match pct {
            None => theme::palette().secondary,
            Some(p) if p < 80 => theme::pin_color(0),
            Some(p) if p <= 105 => theme::palette().success,
            Some(p) if p <= 130 => theme::palette().warning,
            Some(_) => theme::palette().error,
        };
        // A dry forecast overrides the pace band's "safe" reading: exhaustion
        // is a warning below the error band and an error inside it.
        let note_style = if note.starts_with("dry") {
            ratatui::style::Style::default().fg(match pct {
                Some(p) if p > 130 => theme::palette().error,
                _ => theme::palette().warning,
            })
        } else {
            theme::actionable()
        };
        forecasts.push((name.clone(), note.clone(), note_style));
        lines.push(Line::from(vec![
            Span::styled(
                format!(
                    "{arrow} {:<23} ",
                    truncate_to_cells(&name, 23, Truncate::PLAIN)
                ),
                theme::actionable(),
            ),
            Span::styled(gauge, ratatui::style::Style::default().fg(color)),
            Span::styled(
                format!(" {pace_text:>6} {tank:>9} {amount:>8}  "),
                theme::actionable(),
            ),
            Span::styled(note, note_style),
        ]));
        map.push(Some(index));
        if dialog.expanded_providers.contains(&name) {
            let mut roles: Vec<_> = provider.roles.into_iter().collect();
            let cost_sum: u64 = roles.iter().map(|(_, r)| r.cost).sum();
            let values: Vec<_> = roles
                .iter()
                .map(|(_, r)| if cost_sum > 0 { r.cost } else { r.tokens })
                .collect();
            let sub_cost_sum: u64 = roles.iter().map(|(_, r)| r.sub_cost).sum();
            let sub_values: Vec<_> = roles
                .iter()
                .map(|(_, r)| {
                    if sub_cost_sum > 0 {
                        r.sub_cost
                    } else {
                        r.sub_tokens
                    }
                })
                .collect();
            if sub_values.iter().all(|v| *v == 0) && pct.unwrap_or(0) > 0 {
                lines.push(Line::styled(
                    format!(
                        "  └─ {:<20} {} {:>5}% 100% share",
                        "External / untracked",
                        meridian(pct, gauge_width, true),
                        pct.unwrap_or(0)
                    ),
                    theme::muted(),
                ));
                map.push(None);
            } else {
                let shares = allocations(&values, 100);
                let paces = pct.map(|total| allocations(&sub_values, total));
                let unknown_pace = if provider.quota.is_empty() && weekly.is_empty() {
                    "payg"
                } else {
                    "?"
                };
                let count = roles.len();
                for (i, (role, data)) in roles.drain(..).enumerate() {
                    let mut models: Vec<_> = data.models.into_iter().collect();
                    models.sort_by(|a, b| b.1.cmp(&a.1).then_with(|| a.0.cmp(&b.0)));
                    let model = models
                        .into_iter()
                        .take(2)
                        .map(|(name, _)| name)
                        .collect::<Vec<_>>()
                        .join(", ");
                    let extra = if data.unreported > 0 {
                        format!(" · {} unreported", data.unreported)
                    } else {
                        String::new()
                    };
                    let role_pace = paces.as_ref().map(|p| p[i]);
                    let pace_cell = role_pace.map_or_else(
                        || format!("{unknown_pace:>6}"),
                        |value| format!("{value:>5}%"),
                    );
                    lines.push(Line::styled(
                        format!(
                            "  {} {:<20} {} {pace_cell} {:>3}% share {:>8}  {model}{extra}",
                            if i + 1 == count { "└─" } else { "├─" },
                            truncate_to_cells(role.label(), 20, Truncate::PLAIN),
                            meridian(role_pace, gauge_width, true),
                            shares[i],
                            dollars(
                                if data.unknown_cost {
                                    Err(mj_core::usage::UnknownCost)
                                } else {
                                    Ok(data.cost)
                                },
                                data.unreported > 0
                            )
                        ),
                        theme::muted(),
                    ));
                    map.push(None);
                }
            }
        }
    }
    if !dialog.pace_expanded {
        forecasts.sort_by(|a, b| {
            let rank = |note: &str| {
                if note.starts_with("dry") {
                    0u8
                } else if note == "over pace" || note.starts_with("tight") {
                    1
                } else {
                    2
                }
            };
            rank(&a.1).cmp(&rank(&b.1)).then_with(|| a.0.cmp(&b.0))
        });
        let mut spans = vec![Span::styled("▸ Weekly Pace · ", theme::actionable())];
        if forecasts.is_empty() {
            spans.push(Span::styled("Forecast: none", theme::muted()));
        } else {
            spans.push(Span::styled("Forecast: ", theme::muted()));
            for (i, (name, note, style)) in forecasts.iter().enumerate() {
                if i > 0 {
                    spans.push(Span::styled(", ", theme::muted()));
                }
                spans.push(Span::styled(format!("{name} {note}"), *style));
            }
        }
        let mut remaining = usize::from(width);
        for span in &mut spans {
            let text = truncate_to_cells(&span.content, remaining, Truncate::PLAIN);
            remaining = remaining.saturating_sub(Span::raw(text.clone()).width());
            span.content = text.into();
        }
        return (vec![Line::from(spans)], vec![Some(0)], vec![None]);
    }
    (lines, map, keys)
}

pub(crate) fn render(
    frame: &mut Frame,
    area: Rect,
    dialog: &SessionUsageDialog,
    surfaces: &mut FrameSurfaces,
) {
    let popup = centered_modal(frame, surfaces, 110, 34, area);
    let inner = popup.inner(Margin {
        horizontal: 1,
        vertical: 1,
    });
    let mut form = dialog.form.borrow_mut();
    form.begin_frame();
    let title = dismissible_modal_title(
        &mut form,
        popup,
        "Usage Dashboard",
        theme::title(true),
        true,
    );
    frame.render_widget(theme::modal().title(title), popup);
    if inner.height < 9 {
        form.end_frame(UsageControl::Close);
        return;
    }
    // A short terminal drops the blank lines between the controls.
    let compact = inner.height < 14;
    let stacked = inner.width < 32;
    let provider_width = if stacked {
        inner.width
    } else {
        (inner.width / 2).min(31)
    };
    let profile_offset = if stacked { 0 } else { provider_width };
    let mut filters = [
        (
            UsageControl::Provider,
            "Provider",
            inner.x,
            inner.y,
            provider_width,
        ),
        (
            UsageControl::Profile,
            "Profile",
            inner.x + profile_offset,
            inner.y + u16::from(stacked),
            inner.width - profile_offset,
        ),
    ]
    .map(|(control, label, x, y, width)| {
        let expanded = dialog.combo.is_open(control);
        let options = if expanded {
            dialog.popup_options.iter().map(String::as_str).collect()
        } else {
            dialog.filter_options(control)
        };
        let value = dialog.filter_value(control);
        let selected = dialog
            .combo
            .selection(control, filter_index(&options, value));
        form.declare(
            control,
            ControlKind::ComboBox {
                len: options.len(),
                selected,
                expanded,
            },
        );
        let label_width = (label.len() as u16 + 1).min(width);
        frame.render_widget(Paragraph::new(label), Rect::new(x, y, label_width, 1));
        let field = Rect::new(
            x + label_width,
            y,
            (width - label_width)
                .saturating_sub(u16::from(!stacked))
                .min(40),
            1,
        );
        (
            control,
            label,
            field,
            options,
            value.unwrap_or("All"),
            selected,
            expanded,
        )
    });
    Checkbox::render(
        frame,
        Rect::new(
            inner.x,
            inner.y + if compact && !stacked { 1 } else { 2 },
            inner.width,
            1,
        ),
        "Include suspended sessions",
        dialog.query.include_suspended,
        true,
        &mut form,
        UsageControl::Suspended,
    );
    let window = match dialog.query.hour_starts_ms.as_ref() {
        None => "last 24 clock hours".to_owned(),
        Some(hours) if hours.is_empty() => "last 24 clock hours".to_owned(),
        Some(hours) if hours.len() > 1 => format!("{} hours selected", hours.len()),
        Some(hours) => {
            let ms = *hours.first().expect("one selected hour");
            let zone = |ms| {
                chrono::DateTime::from_timestamp_millis(ms)
                    .unwrap_or_default()
                    .with_timezone(&DisplayZone::now().timezone())
            };
            format!(
                "{}–{}",
                zone(ms).format("%a %b %-d %H:%M"),
                zone(ms + HOUR_MS).format("%H:%M")
            )
        }
    };
    // A short terminal keeps the rows and drops the graph.
    let bar_rows = if inner.height >= 24 {
        5
    } else if compact {
        1
    } else {
        2
    };
    let header_height = if compact { 3 + u16::from(stacked) } else { 5 };
    // The chart label row occupies one of these rows; normal mode adds a gap.
    let changes = dialog
        .report
        .as_ref()
        .and_then(|r| r.as_ref().ok())
        .map(|r| r.role_changes.as_slice())
        .unwrap_or_default();
    let changes_height = if compact || changes.is_empty() {
        0
    } else {
        (changes.len() as u16 + 1).min(4)
    };
    let row_gap = if compact { 2 } else { 3 };
    let hints = [
        "Click/←→ hour · Ctrl toggle · Shift range · Ctrl+Shift add · Enter all",
        "Sub-agents included · profile filters turns · + partial · ░ unpriced · base rates",
    ];
    let visible_hints = &hints[usize::from(compact)..];
    let footer_height = visible_hints.len() as u16 + 1;
    let (provider_lines, provider_map, provider_keys) = match &dialog.report {
        Some(Ok(report)) => provider_rows(dialog, report, inner.width),
        _ => (Vec::new(), Vec::new(), Vec::new()),
    };
    let base_summary_budget = inner
        .height
        .saturating_sub(header_height + bar_rows + row_gap + changes_height + footer_height + 1);
    let min_pace_rows = provider_lines.len().min(2) as u16;
    let section_gap = u16::from(!compact && base_summary_budget >= min_pace_rows + 2);
    let summary_budget = base_summary_budget.saturating_sub(2 * section_gap);
    let provider_height = (provider_lines.len() as u16).min(summary_budget);
    let chart_y = inner.y + header_height - 1;
    let changes_y = chart_y + bar_rows + row_gap;
    let total_y = changes_y + changes_height;
    let provider_y = total_y + 1 + section_gap;
    let provider_count = provider_keys.len();
    *dialog.provider_keys.borrow_mut() = provider_keys;
    render_hour_chart(
        frame,
        Rect::new(inner.x, chart_y, inner.width, bar_rows + 2),
        dialog,
        bar_rows,
        &mut form,
    );
    if changes_height > 0 {
        frame.render_widget(
            Paragraph::new("Role changes on timeline").style(theme::title(false)),
            Rect::new(inner.x, changes_y, inner.width, 1),
        );
        let lines: Vec<_> = changes
            .iter()
            .enumerate()
            .map(|(index, change)| {
                let local = chrono::DateTime::from_timestamp_millis(change.changed_at_ms)
                    .unwrap_or_default()
                    .with_timezone(&DisplayZone::now().timezone());
                Line::raw(format!(
                    "{} {}  {}",
                    change_badge(index),
                    local.format("%H:%M"),
                    change.summary
                ))
            })
            .collect();
        let selected = form
            .selected(UsageControl::Changes)
            .unwrap_or(0)
            .min(lines.len().saturating_sub(1));
        let row_map: Vec<_> = (0..lines.len()).map(Some).collect();
        ChoiceList::render_with_rows(
            frame,
            Rect::new(inner.x, changes_y + 1, inner.width, changes_height - 1),
            &lines,
            selected,
            &row_map,
            &[],
            &mut form,
            UsageControl::Changes,
        );
    }
    if provider_height > 0 {
        let selected = form
            .selected(UsageControl::Providers)
            .unwrap_or(0)
            .min(provider_count.saturating_sub(1));
        ChoiceList::render_with_rows(
            frame,
            Rect::new(inner.x, provider_y, inner.width, provider_height),
            &provider_lines,
            selected,
            &provider_map,
            &[],
            &mut form,
            UsageControl::Providers,
        );
    }
    let rows_y = if provider_height > 0 {
        provider_y + provider_height + section_gap
    } else {
        total_y + 1
    };
    let rows_area = Rect::new(
        inner.x,
        rows_y,
        inner.width,
        inner.bottom().saturating_sub(rows_y + footer_height),
    );
    match &dialog.report {
        None => frame.render_widget(
            Paragraph::new("Loading usage…").style(theme::muted()),
            rows_area,
        ),
        Some(Err(error)) => frame.render_widget(
            Paragraph::new(format!("Usage load failed: {error}\nUse Refresh to retry."))
                .wrap(ratatui::widgets::Wrap { trim: false })
                .style(theme::muted()),
            rows_area,
        ),
        Some(Ok(report)) => {
            let partial = report.sessions.iter().any(|s| s.is_partial());
            frame.render_widget(
                Paragraph::new(format!(
                    "Total {} · {window} · estimated API USD",
                    dollars(report.cost_usd_ticks, partial),
                )),
                Rect::new(inner.x, total_y, inner.width, 1),
            );
            if report.sessions.is_empty() {
                frame.render_widget(
                    Paragraph::new("No sessions match these filters.").style(theme::muted()),
                    rows_area,
                );
            } else {
                let table = SessionTable::for_sessions(inner.width, &report.sessions);
                // The column header is pinned above the list; only the
                // session and model rows scroll under it. A one-row area
                // keeps the row and drops the header.
                let list_area = if rows_area.height >= 2 {
                    frame.render_widget(
                        Paragraph::new(table_header(&table)),
                        Rect::new(rows_area.x, rows_area.y, rows_area.width, 1),
                    );
                    Rect::new(
                        rows_area.x,
                        rows_area.y + 1,
                        rows_area.width,
                        rows_area.height - 1,
                    )
                } else {
                    rows_area
                };
                let mut lines = Vec::new();
                let mut row_map = Vec::new();
                let mut row_keys = dialog.row_keys.borrow_mut();
                row_keys.clear();
                for session in &report.sessions {
                    let mut coverage = format!(
                        "{} sub · {}/{}",
                        session.subagent_count,
                        session.coverage.full_turn_reports,
                        session.coverage.recorded_turns,
                    );
                    if session.coverage.unfinished_turns > 0 {
                        coverage.push_str(&format!(" +{}", session.coverage.unfinished_turns));
                    }
                    let mut title = format!(
                        "{} {}",
                        if session.models.is_empty() {
                            " "
                        } else if dialog.expanded_sessions.contains(&session.session_id) {
                            "▾"
                        } else {
                            "▸"
                        },
                        session.title
                    );
                    if table.profile.is_none() {
                        title.push_str(&format!(" [{}]", session.profile));
                    }
                    if session.suspended {
                        title.push_str(" [suspended]");
                    }
                    if table.coverage.is_none() {
                        title.push_str(&format!(" · {coverage}"));
                    }
                    let title = table_cell(&title, table.session, CellAlign::Left, Truncate::PLAIN);
                    // The title carries the suspended marker; when truncation
                    // cut it off, the coverage column keeps it visible.
                    if session.suspended
                        && table.coverage.is_some()
                        && !title.trim_end().ends_with("[suspended]")
                    {
                        coverage.push_str(" · susp");
                    }
                    lines.push(table_line(
                        &table,
                        TableRow {
                            name: &title,
                            name_style: theme::title(false),
                            rest_style: ratatui::style::Style::default(),
                            profile: &session.profile,
                            est: &dollars(session.cost_usd_ticks, session.is_partial()),
                            tokens: &session_tokens(session),
                            coverage: &coverage,
                        },
                    ));
                    row_map.push(Some(row_keys.len()));
                    row_keys.push(UsageRow::Session(session.session_id.clone()));
                    let count = session.models.len();
                    for (model_index, model) in session
                        .models
                        .iter()
                        .enumerate()
                        .filter(|_| dialog.expanded_sessions.contains(&session.session_id))
                    {
                        let branch = if model_index + 1 == count {
                            "  └─ "
                        } else {
                            "  ├─ "
                        };
                        let tokens = model
                            .totals
                            .get("total_tokens")
                            .map_or_else(|| "—".to_owned(), |t| format_tokens(t.tokens));
                        let unreported = if model.unreported_turns > 0 {
                            format!("{} unreported", model.unreported_turns)
                        } else {
                            String::new()
                        };
                        let mut name = format!(
                            "{branch}{}",
                            model.model.as_deref().unwrap_or("Unknown model")
                        );
                        if table.tokens.is_none() && tokens != "—" {
                            name.push_str(&format!(" · {tokens} tok"));
                        }
                        if table.coverage.is_none() && !unreported.is_empty() {
                            name.push_str(&format!(" · {unreported}"));
                        }
                        lines.push(table_line(
                            &table,
                            TableRow {
                                name: &name,
                                name_style: theme::muted(),
                                rest_style: ratatui::style::Style::default(),
                                profile: "",
                                est: &dollars(model.cost_usd_ticks, model.unreported_turns > 0),
                                tokens: &tokens,
                                coverage: &unreported,
                            },
                        ));
                        row_map.push(Some(row_keys.len()));
                        row_keys.push(UsageRow::Model(
                            session.session_id.clone(),
                            model.model.clone(),
                        ));
                    }
                }
                let selected = dialog
                    .selected_key
                    .borrow()
                    .as_ref()
                    .and_then(|key| row_keys.iter().position(|row| row == key))
                    .unwrap_or_else(|| {
                        dialog
                            .selected_row
                            .get()
                            .min(row_keys.len().saturating_sub(1))
                    });
                dialog.selected_row.set(selected);
                *dialog.selected_key.borrow_mut() = row_keys.get(selected).cloned();
                ChoiceList::render_with_rows(
                    frame,
                    list_area,
                    &lines,
                    selected,
                    &row_map,
                    &[],
                    &mut form,
                    UsageControl::Rows,
                );
            }
        }
    }
    for (row, hint) in visible_hints.iter().rev().enumerate() {
        frame.render_widget(
            Paragraph::new(*hint).style(theme::muted()),
            Rect::new(inner.x, inner.bottom() - 2 - row as u16, inner.width, 1),
        );
    }
    Dialog::render_actions(
        frame,
        Rect::new(inner.x, inner.bottom() - 1, inner.width, 1),
        &[
            (UsageControl::Refresh, "Refresh", true),
            (UsageControl::Close, "Close", true),
        ],
        &mut form,
    );
    // Draw the open menu last, including over the other field when stacked.
    filters.sort_by_key(|(_, _, _, _, _, _, expanded)| *expanded);
    for (control, label, field, options, value, selected, expanded) in filters {
        let options: Vec<_> = options.into_iter().map(Line::raw).collect();
        ComboBox::render(
            frame,
            area,
            field,
            value,
            &options,
            selected,
            expanded,
            true,
            label,
            PopupSide::Below,
            ComboBox::DEFAULT_MAX_VISIBLE_ROWS,
            &mut form,
            control,
        );
    }
    form.end_frame(UsageControl::Close);
}

/// The graph's top value: the next 1, 2, or 5 times a power of ten above the
/// tallest bar, in dollars, so the axis labels read cleanly.
fn axis_top_dollars(max_ticks: u64) -> f64 {
    let dollars = max_ticks as f64 / 10_000_000_000.0;
    if dollars <= 0.0 {
        return 1.0;
    }
    let magnitude = 10f64.powf(dollars.log10().floor());
    [1.0, 2.0, 5.0, 10.0]
        .into_iter()
        .map(|step| step * magnitude)
        .find(|top| *top >= dollars * 0.999_999)
        .unwrap_or(10.0 * magnitude)
}

fn axis_label(dollars: f64) -> String {
    if dollars <= 0.0 {
        return "$0".to_owned();
    }
    // Keep two significant digits below a cent so tiny costs do not read $0.
    let places = ((-dollars.log10()).ceil().max(0.0) as usize + 1).clamp(3, 12);
    let text = format!("{dollars:.places$}");
    format!("${}", text.trim_end_matches('0').trim_end_matches('.'))
}

fn change_badge(index: usize) -> char {
    ['①', '②', '③', '④', '⑤', '⑥', '⑦', '⑧', '⑨']
        .get(index)
        .copied()
        .unwrap_or('*')
}

/// One bar per hour in the report, tallest at the axis top. Each is a column
/// of the `Hours` control, so a click or arrow selects that hour.
fn render_hour_chart(
    frame: &mut Frame,
    area: Rect,
    dialog: &SessionUsageDialog,
    bar_rows: u16,
    form: &mut Dialog<UsageControl>,
) {
    const BLOCKS: [char; 8] = ['▁', '▂', '▃', '▄', '▅', '▆', '▇', '█'];
    let max_ticks = dialog
        .hours
        .iter()
        .map(|hour| hour.known_cost_usd_ticks)
        .max()
        .unwrap_or(0);
    let top = axis_top_dollars(max_ticks);
    let labels = [axis_label(top), axis_label(top / 2.0), "$0".to_owned()];
    let gutter = labels.iter().map(String::len).max().unwrap_or(0) as u16 + 1;
    let available = area.width.saturating_sub(gutter);
    // Draw the newest hours that fit. Bars have a one-cell gap when there is
    // room; at 24 columns they touch, and only below that are hours dropped.
    let pitch = (available / dialog.hours.len().max(1) as u16).max(1);
    let shown = dialog.hours.len().min(usize::from(available / pitch));
    let hidden = dialog.hours.len() - shown;
    dialog.hidden_hours.set(hidden);
    let hours = &dialog.hours[hidden..];
    let highlighted = dialog
        .hour_drag_preview
        .as_ref()
        .or(dialog.query.hour_starts_ms.as_ref());
    let selected =
        |hour: &HourlyUsage| highlighted.is_some_and(|selected| selected.contains(&hour.start_ms));
    let cursor = hours
        .iter()
        .position(|hour| Some(hour.start_ms) == dialog.hour_cursor)
        .unwrap_or(hours.len().saturating_sub(1));
    let focused = form.is_focused(UsageControl::Hours);
    let eighths = |hour: &HourlyUsage| {
        if hour.known_cost_usd_ticks == 0 {
            // Usage with no known price still marks the hour.
            return u16::from(hour.has_unknown_cost);
        }
        let full = f64::from(bar_rows) * 8.0;
        let scaled = hour.known_cost_usd_ticks as f64 / 10_000_000_000.0 / top * full;
        (scaled.round() as u16).clamp(1, bar_rows * 8)
    };
    let bar_width = usize::from(pitch.saturating_sub(1).max(1));
    let mut lines = Vec::new();
    for row in 0..bar_rows {
        let axis = match row {
            0 => 0,
            r if r == bar_rows - 1 => 2,
            r if r == bar_rows / 2 => 1,
            _ => usize::MAX,
        };
        let mut spans = vec![Span::styled(
            format!(
                "{:>width$} ",
                labels.get(axis).map_or("", String::as_str),
                width = usize::from(gutter) - 1
            ),
            theme::muted(),
        )];
        let level_below = (bar_rows - 1 - row) * 8;
        for hour in hours {
            let level = eighths(hour).saturating_sub(level_below).min(8);
            let glyph = match (level, hour.has_unknown_cost) {
                (0, _) => ' ',
                (_, true) => '░',
                (level, false) => BLOCKS[usize::from(level) - 1],
            };
            let style = if selected(hour) {
                theme::active_control()
            } else {
                theme::actionable()
            };
            spans.push(Span::styled(glyph.to_string().repeat(bar_width), style));
            if pitch > 1 {
                spans.push(Span::raw(" "));
            }
        }
        lines.push(Line::from(spans));
    }
    let changes = dialog
        .report
        .as_ref()
        .and_then(|r| r.as_ref().ok())
        .map(|r| r.role_changes.as_slice())
        .unwrap_or_default();
    let mut axis = vec![Span::raw(" ".repeat(usize::from(gutter)))];
    for hour in hours {
        let marker = changes
            .iter()
            .enumerate()
            .filter(|(_, change)| hour_start_ms(change.changed_at_ms) == hour.start_ms)
            .map(|(index, _)| format!("▲{}", change_badge(index)))
            .collect::<String>();
        let marker = truncate_to_cells(&marker, usize::from(pitch), Truncate::PLAIN);
        let remaining = usize::from(pitch).saturating_sub(Line::raw(marker.as_str()).width());
        axis.push(Span::styled(
            marker,
            ratatui::style::Style::default().fg(theme::pin_color(5)),
        ));
        axis.push(Span::styled(
            if selected(hour) { "━" } else { "─" }.repeat(remaining),
            if selected(hour) {
                theme::active_control()
            } else {
                theme::muted()
            },
        ));
    }
    lines.push(Line::from(axis));
    // A two-digit hour needs two cells; with one-cell bars, label every other bar.
    let stride = if bar_width >= 2 {
        1
    } else {
        3usize.div_ceil(usize::from(pitch))
    };
    let label_width = usize::from(pitch) * stride;
    let mut label_row = vec![Span::raw(" ".repeat(usize::from(gutter)))];
    for index in (0..hours.len()).step_by(stride) {
        let local = chrono::DateTime::from_timestamp_millis(hours[index].start_ms)
            .unwrap_or_default()
            .with_timezone(&DisplayZone::now().timezone());
        let covers =
            |bar: Option<usize>| bar.is_some_and(|bar| (index..index + stride).contains(&bar));
        let mut style = if hours[index..(index + stride).min(hours.len())]
            .iter()
            .any(selected)
        {
            theme::active_control()
        } else {
            theme::muted()
        };
        if focused && covers(Some(cursor)) {
            style = style.add_modifier(ratatui::style::Modifier::UNDERLINED);
        }
        label_row.push(Span::styled(
            format!("{:<label_width$}", local.format("%H")),
            style,
        ));
    }
    lines.push(Line::from(label_row));
    frame.render_widget(Paragraph::new(lines), area);
    let columns = (0..shown)
        .map(|index| {
            let start = area.x + gutter + index as u16 * pitch;
            (start, start + pitch)
        })
        .collect::<Vec<_>>();
    dialog.hour_geometry.set((
        Rect::new(area.x + gutter, area.y, shown as u16 * pitch, bar_rows),
        pitch,
    ));
    form.register_columns(
        UsageControl::Hours,
        Rect::new(area.x + gutter, area.y, shown as u16 * pitch, area.height),
        cursor,
        &columns,
        shown > 0,
    );
}

#[cfg(test)]
mod tests {
    use super::*;
    use mj_core::usage::ProfileQuotaUsage;

    #[test]
    fn usage_weighted_weekly_pace_and_partial_coverage() {
        let a = ProfileQuotaUsage {
            profile: "a".into(),
            consumed_basis_points: Some(10_000),
            covered_seconds: Some(604_800),
            partial: false,
            monthly_price_usd: Some(100),
        };
        let mut b = ProfileQuotaUsage {
            profile: "b".into(),
            consumed_basis_points: Some(10_000),
            covered_seconds: Some(302_400),
            partial: false,
            monthly_price_usd: Some(300),
        };
        assert_eq!(pace(&[a.clone(), b.clone()], 604_800), (Some(175), true));
        b.monthly_price_usd = None;
        assert_eq!(pace(&[a.clone(), b.clone()], 604_800), (Some(150), true));
        b.covered_seconds = Some(59);
        assert_eq!(pace(&[a, b], 604_800), (Some(100), true));
    }

    // Hard-won: review-group-3e97d4ef: daily balances were treated as weekly.
    #[test]
    fn usage_weekly_projection_rejects_daily_and_scoped_legacy_windows() {
        let mut projection = mj_core::usage::ProfileQuotaProjection {
            profile_id: "p".into(),
            window_label: "Daily".into(),
            is_short_window: false,
            is_weekly_window: Some(false),
            remaining_percent: 20,
            resets_at_epoch_seconds: None,
            observed_pct_per_hour: None,
            sustainable_pct_per_hour: None,
            pace_ratio: None,
            projected_exhaustion_epoch_seconds: None,
            reserved_percent: None,
        };
        assert!(!is_weekly_projection(&projection));
        projection.is_weekly_window = None;
        assert!(!is_weekly_projection(&projection));
        projection.window_label = "Week (model)".into();
        assert!(!is_weekly_projection(&projection));
        projection.window_label = "Week".into();
        assert!(is_weekly_projection(&projection));
    }

    #[test]
    fn usage_forecast_counts_unused_initial_balances() {
        let staggered: Vec<_> = (1..=6)
            .map(|day| {
                (
                    11.0,
                    Some(if day == 1 { 112_320 } else { day * 86_400 }),
                    1.0,
                )
            })
            .collect();
        assert_eq!(forecast(54, &staggered, 0), "on pace · safe");
        assert_eq!(
            forecast(54, &[(11.0, Some(86_400), 1.0)], 0),
            "slack · ~3% unused"
        );
        assert_eq!(
            forecast(90, &[(90.0, Some(86_400), 1.0)], 0),
            "slack · ~77% unused"
        );
        assert_eq!(
            forecast(60, &[(100.0, Some(604_800), 1.0)], 0),
            "slack · ~40% unused"
        );
    }

    #[test]
    fn usage_staggered_resets_change_pooled_forecast() {
        assert_eq!(
            forecast(
                200,
                &[(30.0, Some(200_000), 1.0), (30.0, Some(200_000), 1.0)],
                0
            ),
            "dry in 1d 1h"
        );
        assert_eq!(
            forecast(
                110,
                &[(90.0, Some(86_400), 1.0), (90.0, Some(345_600), 1.0)],
                0
            ),
            "tight · safe 7d"
        );
        assert_eq!(forecast(120, &[], 0), "over pace");
    }

    /// A weekly pace inside the "safe" band still exhausts a nearly-empty tank
    /// long before its reset; the forecast must say so.
    // Hard-won: review-group-e0d8539b: pace ≤ 105% short-circuited to "on pace · safe" without simulating exhaustion.
    #[test]
    fn usage_forecast_reports_exhaustion_at_a_safe_pace() {
        let now = 1_700_000_000;
        let note = forecast(100, &[(10.0, Some(now + 3 * 86_400), 1.0)], now);
        assert!(
            note.starts_with("dry in"),
            "pace 100% with 10% left and a reset 3d away runs dry: {note}"
        );
        let note = forecast(100, &[(0.0, Some(now + 3 * 86_400), 1.0)], now);
        assert_eq!(note, "dry now");
        assert_ne!(
            forecast(
                100,
                &[(0.0, Some(now + 86_400), 1.0), (100.0, None, 1.0)],
                now
            ),
            "dry now"
        );
    }

    #[test]
    fn usage_largest_remainder_keeps_role_totals_and_meridian_scale() {
        assert_eq!(allocations(&[1, 1, 1], 100), vec![34, 33, 33]);
        assert_eq!(allocations(&[1, 2, 3], 145).iter().sum::<u64>(), 145);
        assert_eq!(meridian(Some(100), 25, false).chars().nth(12), Some('│'));
        assert_eq!(meridian(Some(100), 25, true).chars().nth(12), Some('┆'));
        assert_eq!(meridian(Some(10), 0, false), "");
    }
}
