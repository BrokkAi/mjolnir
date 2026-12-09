//! Workspace tabs and the non-blocking workspace manager.

use std::cell::RefCell;

use crossterm::event::{Event, KeyCode, KeyEvent, KeyModifiers};
use mj_chat::components::{
    ChoiceList, ColumnAlign, ColumnSplit, ControlKind, Dialog, Interaction, TextField,
    render_scrollbar, scrollbar_geometry,
};
use mj_chat::selection::FrameSurfaces;
use mj_chat::text_input::TextInput;
use mj_chat::theme;
use mj_core::workspace::WorkspaceRecord;
use ratatui::Frame;
use ratatui::layout::{Constraint, Direction, Layout, Margin, Rect};
use ratatui::style::{Modifier, Style};
use ratatui::text::{Line, Span};
use ratatui::widgets::{Paragraph, Wrap};

use crate::widgets::{Truncate, centered_modal, dismissible_modal_title, truncate_to_cells};
use crate::{DashboardAction, DashboardState, Mode};

/// A detached composer draft shown by the workspace manager.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct WorkspaceDraftEntry {
    pub id: String,
    pub session_id: Option<String>,
    pub session_title: Option<String>,
    pub preview: String,
    pub source: String,
    pub saved_at: String,
    pub owner_pid: Option<u32>,
}

impl WorkspaceDraftEntry {
    fn session_label(&self) -> &str {
        self.session_title
            .as_deref()
            .or(self.session_id.as_deref())
            .unwrap_or("unattached")
    }

    fn compact_time(&self) -> String {
        chrono::DateTime::parse_from_rfc3339(&self.saved_at)
            .map(|time| {
                time.with_timezone(&chrono::Local)
                    .format("%b %-d %H:%M")
                    .to_string()
            })
            .unwrap_or_else(|_| self.saved_at.clone())
    }
}

/// The workspace and its detached drafts returned by the controller's
/// background management query.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct WorkspaceManagementEntry {
    pub workspace: WorkspaceRecord,
    pub drafts: Vec<WorkspaceDraftEntry>,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub(crate) enum WorkspaceControlFocus {
    Tabs,
    Menu,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub(crate) enum WorkspaceManagerView {
    List,
    Create,
    Rename {
        workspace_id: String,
    },
    Close {
        workspace_id: String,
        workspace_name: String,
        session_count: u64,
        draft_count: usize,
    },
    Drafts {
        workspace_id: String,
    },
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub(crate) enum WorkspaceControl {
    List,
    DraftList,
    New,
    Open,
    Rename,
    Save,
    Delete,
    ConfirmClose,
    CancelClose,
    ContinueWorking,
    Drafts,
    Name,
    Create,
    Recover,
    Discard,
    DiscardAll,
    Cancel,
    Back,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub(crate) enum WorkspaceMutation {
    Close,
    Load,
    Create,
    Rename,
    Recover,
    Discard,
    DiscardAll,
}

/// State for the workspace manager. It only stores a snapshot and drafts; all
/// filesystem/database work is requested through [`DashboardAction`].
#[derive(Debug, Clone, PartialEq, Eq)]
pub(crate) struct WorkspaceManager {
    pub(crate) generation: u64,
    pub(crate) active_workspace_id: Option<String>,
    pub(crate) entries: Vec<WorkspaceManagementEntry>,
    pub(crate) selected: usize,
    pub(crate) selected_draft: usize,
    pub(crate) view: WorkspaceManagerView,
    pending_command: Option<(String, bool)>,
    /// The Rename or Close view was opened by its shortcut from the
    /// dashboard, not from the list, so leaving it returns to the dashboard.
    opened_by_shortcut: bool,
    closing_workspaces: std::collections::BTreeSet<String>,
    pub(crate) name: TextInput,
    pub(crate) form: RefCell<Dialog<WorkspaceControl>>,
    pub(crate) loading: bool,
    pub(crate) busy: Option<WorkspaceMutation>,
    pub(crate) error: Option<String>,
    pub(crate) success: Option<String>,
}

fn manager_form() -> RefCell<Dialog<WorkspaceControl>> {
    RefCell::new(Dialog::new())
}

impl WorkspaceManager {
    pub(crate) fn prepare_dialog_state(&mut self) {
        self.sync_form();
        use WorkspaceControl::*;
        let form = self.form.get_mut();
        form.set_dismissal_enabled(self.busy.is_none_or(|operation| {
            matches!(
                operation,
                WorkspaceMutation::Load | WorkspaceMutation::Close | WorkspaceMutation::Recover
            )
        }));
        form.set_action_role(Cancel, mj_chat::components::ActionRole::Cancel);
        form.set_action_role(Back, mj_chat::components::ActionRole::Back);
        match self.view {
            WorkspaceManagerView::Create | WorkspaceManagerView::Rename { .. } => {
                form.track_draft(vec![self.name.to_string()]);
                form.set_dismiss_actions(&[Cancel, Back]);
                let primary = if matches!(self.view, WorkspaceManagerView::Create) {
                    Create
                } else {
                    Save
                };
                form.set_default_action(primary);
                form.set_submit(Name, primary);
            }
            _ => {
                form.reset_draft();
                form.set_dismiss_actions(&[Cancel]);
            }
        }
    }

    pub(crate) fn loading(generation: u64, active_workspace_id: Option<String>) -> Self {
        Self {
            generation,
            active_workspace_id,
            entries: Vec::new(),
            selected: 0,
            selected_draft: 0,
            view: WorkspaceManagerView::List,
            pending_command: None,
            opened_by_shortcut: false,
            closing_workspaces: Default::default(),
            name: TextInput::default(),
            form: manager_form(),
            loading: true,
            busy: Some(WorkspaceMutation::Load),
            error: None,
            success: None,
        }
    }

    pub(crate) fn selected_entry(&self) -> Option<&WorkspaceManagementEntry> {
        self.entries.get(self.selected)
    }

    fn select(&mut self, index: usize) {
        self.selected = index.min(self.entries.len().saturating_sub(1));
        self.selected_draft = 0;
        if matches!(self.view, WorkspaceManagerView::List)
            && let Some(entry) = self.selected_entry()
        {
            self.name = TextInput::from_value(entry.workspace.name.clone()).with_max_chars(64);
        }
    }

    fn view_workspace_id(&self) -> Option<&str> {
        match &self.view {
            WorkspaceManagerView::List | WorkspaceManagerView::Create => None,
            WorkspaceManagerView::Rename { workspace_id }
            | WorkspaceManagerView::Close { workspace_id, .. }
            | WorkspaceManagerView::Drafts { workspace_id } => Some(workspace_id),
        }
    }

    fn viewed_entry(&self) -> Option<&WorkspaceManagementEntry> {
        let workspace_id = self.view_workspace_id()?;
        self.entries
            .iter()
            .find(|entry| entry.workspace.id == workspace_id)
    }

    fn open_selected_command(&mut self, close: bool) {
        if self.selected_entry().is_none() {
            return;
        }
        self.opened_by_shortcut = false;
        let entry = self.selected_entry().expect("selection was just checked");
        self.name = TextInput::from_value(entry.workspace.name.clone()).with_max_chars(64);
        let entry = self.selected_entry().expect("selection is unchanged");
        self.view = if close {
            WorkspaceManagerView::Close {
                workspace_id: entry.workspace.id.clone(),
                workspace_name: entry.workspace.name.clone(),
                session_count: entry.workspace.session_count,
                draft_count: entry.drafts.len(),
            }
        } else {
            WorkspaceManagerView::Rename {
                workspace_id: entry.workspace.id.clone(),
            }
        };
        if close
            && self
                .view_workspace_id()
                .is_some_and(|id| self.closing_workspaces.contains(id))
        {
            self.busy = Some(WorkspaceMutation::Close);
        }
        self.error = None;
        self.success = None;
        self.form.get_mut().focus(if close {
            WorkspaceControl::Cancel
        } else {
            WorkspaceControl::Name
        });
    }

    fn set_error(&mut self, error: String) {
        self.loading = false;
        self.busy = None;
        self.error = Some(error);
        self.success = None;
    }

    fn can_mutate(&self) -> bool {
        !self.loading && self.busy.is_none()
    }

    /// Whether leaving the current view should close the manager: the view
    /// was opened by its shortcut, so the list is not where the user was.
    fn leaves_to_dashboard(&self) -> bool {
        self.opened_by_shortcut
            && matches!(
                self.view,
                WorkspaceManagerView::Rename { .. } | WorkspaceManagerView::Close { .. }
            )
    }

    fn reset_to_list(&mut self) {
        self.opened_by_shortcut = false;
        self.view = WorkspaceManagerView::List;
        self.selected_draft = 0;
        self.error = None;
        self.success = None;
        if let Some(entry) = self.selected_entry() {
            self.name = TextInput::from_value(entry.workspace.name.clone()).with_max_chars(64);
        }
        self.form.get_mut().focus(WorkspaceControl::List);
    }

    fn actions(&self) -> Vec<(WorkspaceControl, &'static str, bool)> {
        use WorkspaceControl::*;
        let ready = self.can_mutate();
        let dismiss = self.busy.is_none();
        match &self.view {
            WorkspaceManagerView::List => {
                let selected = self.selected_entry();
                let mut actions = vec![
                    (New, "New workspace", ready),
                    (Rename, "Rename", ready && selected.is_some()),
                    (Delete, "Delete…", ready && selected.is_some()),
                ];
                if selected.is_some_and(|entry| !entry.drafts.is_empty()) {
                    actions.push((Drafts, "Drafts", ready));
                }
                // Opening a workspace needs no details: it stays available
                // while the details load runs or failed, but not while a
                // mutation is in flight.
                let openable = selected.is_some()
                    && self
                        .busy
                        .is_none_or(|mutation| mutation == WorkspaceMutation::Load);
                actions.push((Open, "Open", openable));
                actions
            }
            WorkspaceManagerView::Create => vec![
                (Cancel, "Cancel", dismiss),
                (Back, "Back", dismiss),
                (Create, "Create", ready),
            ],
            WorkspaceManagerView::Rename { .. } => vec![
                (Cancel, "Cancel", dismiss),
                (Back, "Back", dismiss),
                (Save, "Save", ready),
            ],
            WorkspaceManagerView::Close { .. } if self.busy == Some(WorkspaceMutation::Close) => {
                vec![
                    (ContinueWorking, "Continue working", true),
                    (CancelClose, "Cancel deletion", true),
                ]
            }
            WorkspaceManagerView::Close { .. } => vec![
                (Cancel, "Cancel", dismiss),
                (ConfirmClose, "Delete workspace", ready),
            ],
            WorkspaceManagerView::Drafts { .. } => {
                let drafts = self
                    .viewed_entry()
                    .map_or(&[][..], |entry| entry.drafts.as_slice());
                let mut actions = vec![
                    (
                        Back,
                        "Back",
                        dismiss || self.busy == Some(WorkspaceMutation::Recover),
                    ),
                    (
                        Recover,
                        "Recover",
                        ready
                            && drafts
                                .get(self.selected_draft)
                                .is_some_and(|draft| draft.session_id.is_some()),
                    ),
                    (Discard, "Discard", ready && !drafts.is_empty()),
                ];
                if drafts.len() > 1 {
                    actions.push((DiscardAll, "Discard all", ready));
                }
                actions
            }
        }
    }

    fn sync_form(&mut self) {
        use WorkspaceControl::*;
        use mj_chat::components::{ActionRole, DialogAction};
        let actions = self.actions();
        let draft_len = self.viewed_entry().map_or(0, |entry| entry.drafts.len());
        let form = self.form.get_mut();
        form.begin_update();
        let initial = match self.view {
            WorkspaceManagerView::List => {
                form.declare_with_enabled(
                    List,
                    ControlKind::ChoiceList {
                        len: self.entries.len(),
                        selected: self.selected,
                    },
                    !self.entries.is_empty(),
                );
                if self.entries.is_empty() { New } else { List }
            }
            WorkspaceManagerView::Create | WorkspaceManagerView::Rename { .. } => {
                form.declare(Name, ControlKind::TextField);
                Name
            }
            WorkspaceManagerView::Close { .. } => Cancel,
            WorkspaceManagerView::Drafts { .. } => {
                form.declare_with_enabled(
                    DraftList,
                    ControlKind::ChoiceList {
                        len: draft_len,
                        selected: self.selected_draft,
                    },
                    draft_len > 0,
                );
                form.set_list_identity(DraftList, format!("{:?}", self.view));
                DraftList
            }
        };
        let actions = actions
            .iter()
            .map(|(id, label, enabled)| DialogAction {
                id: *id,
                label,
                enabled: *enabled,
                role: match id {
                    Cancel => ActionRole::Cancel,
                    Back => ActionRole::Back,
                    Open | Create | Save | ConfirmClose | Recover => ActionRole::Primary,
                    _ => ActionRole::Secondary,
                },
            })
            .collect::<Vec<_>>();
        form.declare_actions(&actions);
        form.end_frame(initial);
    }
}

fn workspace_manager_generation(mode: &Mode) -> Option<u64> {
    match mode {
        Mode::WorkspaceManager(manager) => Some(manager.generation),
        _ => None,
    }
}

fn workspace_manager_ref(mode: &Mode) -> Option<&WorkspaceManager> {
    match mode {
        Mode::WorkspaceManager(manager) => Some(manager),
        _ => None,
    }
}

fn workspace_manager_in_mode(mode: &mut Mode) -> Option<&mut WorkspaceManager> {
    match mode {
        Mode::WorkspaceManager(manager) => Some(manager),
        _ => None,
    }
}

/// The manager lists workspaces by name, whatever order the daemon keeps.
fn sort_workspace_entries(entries: &mut [WorkspaceManagementEntry]) {
    entries.sort_by(|a, b| {
        a.workspace
            .name
            .to_lowercase()
            .cmp(&b.workspace.name.to_lowercase())
            .then_with(|| a.workspace.name.cmp(&b.workspace.name))
            .then_with(|| a.workspace.id.cmp(&b.workspace.id))
    });
}

impl DashboardState {
    /// Handles the two keyboard stops inside the workspace pane. Tabs own
    /// left/right selection (with up/down as vertical mirrors of the same
    /// moves); the pinned menu is a second local stop before the ordinary
    /// dashboard Tab ring continues to Sessions.
    pub(crate) fn handle_workspace_pane_key(&mut self, key: KeyEvent) -> Option<DashboardAction> {
        if self.focus != crate::Focus::Workspaces
            || key
                .modifiers
                .intersects(KeyModifiers::CONTROL | KeyModifiers::ALT | KeyModifiers::SUPER)
        {
            return None;
        }
        if self.subagent_parent_id().is_some()
            && matches!(key.code, KeyCode::Enter | KeyCode::Char(' ') | KeyCode::Esc)
        {
            self.record_event_handled();
            return Some(DashboardAction::ExitSubagentWorkspace);
        }
        if self.workspace_dropdown_area.is_some()
            && self.workspace_control_focus == WorkspaceControlFocus::Tabs
            && matches!(key.code, KeyCode::Enter | KeyCode::Char(' '))
        {
            self.begin_workspace_dropdown();
            self.record_event_handled();
            return Some(DashboardAction::None);
        }
        // The tab row is horizontal, so Up/Down carry the same meaning as
        // Left/Right everywhere in this pane.
        let key = match key.code {
            KeyCode::Up => KeyEvent {
                code: KeyCode::Left,
                ..key
            },
            KeyCode::Down => KeyEvent {
                code: KeyCode::Right,
                ..key
            },
            _ => key,
        };
        let back_tab = key.code == KeyCode::BackTab
            || (key.code == KeyCode::Tab && key.modifiers.contains(KeyModifiers::SHIFT));
        match (self.workspace_control_focus, key.code, back_tab) {
            (WorkspaceControlFocus::Tabs, KeyCode::Tab, false) => {
                self.workspace_control_focus = WorkspaceControlFocus::Menu;
                self.surface_form
                    .borrow_mut()
                    .focus(crate::surface_controls::SurfaceControl::WorkspaceMenu);
                self.record_event_handled();
                Some(DashboardAction::None)
            }
            (WorkspaceControlFocus::Menu, KeyCode::Tab, false) => {
                self.cycle_focus(false);
                self.record_event_handled();
                Some(DashboardAction::None)
            }
            (WorkspaceControlFocus::Menu, _, true) => {
                self.workspace_control_focus = WorkspaceControlFocus::Tabs;
                self.record_event_handled();
                Some(DashboardAction::None)
            }
            (WorkspaceControlFocus::Tabs, _, true) => {
                self.cycle_focus(true);
                self.record_event_handled();
                Some(DashboardAction::None)
            }
            (WorkspaceControlFocus::Menu, KeyCode::Left, false) => {
                self.workspace_control_focus = WorkspaceControlFocus::Tabs;
                self.record_event_handled();
                Some(DashboardAction::None)
            }
            (WorkspaceControlFocus::Menu, KeyCode::Enter | KeyCode::Char(' '), false) => {
                self.record_event_handled();
                Some(self.dispatch_command(crate::CommandId::Workspaces))
            }
            (WorkspaceControlFocus::Tabs, KeyCode::Right, false) => {
                let ids = self.workspace_ids();
                let at_end = self
                    .active_workspace_id()
                    .and_then(|active| ids.iter().position(|id| id == active))
                    .is_some_and(|index| index + 1 >= ids.len());
                if at_end {
                    self.workspace_control_focus = WorkspaceControlFocus::Menu;
                    self.surface_form
                        .borrow_mut()
                        .focus(crate::surface_controls::SurfaceControl::WorkspaceMenu);
                    self.record_event_handled();
                    Some(DashboardAction::None)
                } else {
                    self.record_event_handled();
                    Some(self.select_adjacent_workspace(1))
                }
            }
            (WorkspaceControlFocus::Tabs, KeyCode::Left, false) => {
                self.record_event_handled();
                Some(self.select_adjacent_workspace(-1))
            }
            _ => None,
        }
    }

    pub(crate) fn scroll_workspaces(&mut self, delta: isize) {
        if let Some((rows, visible)) = self.workspace_scroll_geometry {
            self.workspace_scroll.set(
                self.workspace_scroll
                    .get()
                    .saturating_add_signed(delta)
                    .min(rows.saturating_sub(visible)),
            );
        }
    }

    pub(crate) fn select_adjacent_workspace(&self, delta: isize) -> DashboardAction {
        let ids = self.workspace_ids();
        let Some(active) = self.active_workspace_id() else {
            return DashboardAction::None;
        };
        let Some(index) = ids.iter().position(|id| id == active) else {
            return DashboardAction::None;
        };
        let next = if delta < 0 {
            index.checked_sub(delta.unsigned_abs())
        } else {
            Some(index.saturating_add(delta as usize))
        };
        let Some(next) = next.filter(|next| *next < ids.len()) else {
            return DashboardAction::None;
        };
        DashboardAction::SelectWorkspace {
            workspace_id: ids[next].clone(),
        }
    }

    /// Selects the workspace in slot `index`, counting from zero, or does
    /// nothing when there is no tab there. This is the numbered-key sibling of
    /// [`DashboardState::select_adjacent_workspace`].
    pub fn select_workspace_index(&self, index: usize) -> DashboardAction {
        let ids = self.workspace_ids();
        match ids.get(index) {
            Some(workspace_id) => DashboardAction::SelectWorkspace {
                workspace_id: workspace_id.clone(),
            },
            None => DashboardAction::None,
        }
    }

    /// Opens the manager and requests its first snapshot off the UI loop.
    pub(crate) fn begin_workspace_command(&mut self, close: bool) -> DashboardAction {
        let Some(workspace_id) = self.active_workspace_id.clone() else {
            self.set_notice("No active workspace");
            return DashboardAction::None;
        };
        let action = self.begin_workspace_manager();
        if let Mode::WorkspaceManager(manager) = &mut self.mode {
            manager.pending_command = Some((workspace_id, close));
        }
        action
    }

    pub fn begin_workspace_manager(&mut self) -> DashboardAction {
        self.workspace_management_generation = self.workspace_management_generation.wrapping_add(1);
        let generation = self.workspace_management_generation;
        self.mode = Mode::WorkspaceManager(WorkspaceManager::loading(
            generation,
            self.active_workspace_id.clone(),
        ));
        if let Mode::WorkspaceManager(manager) = &mut self.mode {
            manager.closing_workspaces = self.closing_workspaces.clone();
        }
        DashboardAction::LoadWorkspaceManagement { generation }
    }

    /// The visible manager's entries once the daemon has confirmed deleting
    /// `workspace_id`, so the dialog does not wait for a second query to learn
    /// what the confirmation already says. Empty when no manager is open.
    pub fn workspace_entries_without(&self, workspace_id: &str) -> Vec<WorkspaceManagementEntry> {
        workspace_manager_ref(&self.mode)
            .map(|manager| {
                manager
                    .entries
                    .iter()
                    .filter(|entry| entry.workspace.id != workspace_id)
                    .cloned()
                    .collect()
            })
            .unwrap_or_default()
    }

    /// Clear operation state even when its original dialog has been dismissed.
    pub fn workspace_close_finished(&mut self, workspace_id: &str) -> Option<u64> {
        self.closing_workspaces.remove(workspace_id);
        if let Some(manager) = workspace_manager_in_mode(&mut self.mode) {
            manager.closing_workspaces.remove(workspace_id);
            if manager.busy == Some(WorkspaceMutation::Close)
                && manager.view_workspace_id() == Some(workspace_id)
            {
                // A reopened progress dialog owns this operation's result too.
                return Some(manager.generation);
            }
        }
        None
    }

    /// Whether a background workspace query or mutation may still update the
    /// visible manager. This has the same mode and generation guard as
    /// [`Self::finish_workspace_management`].
    pub fn workspace_management_is_current(&self, generation: u64) -> bool {
        generation == self.workspace_management_generation
            && workspace_manager_generation(&self.mode) == Some(generation)
    }

    /// Installs a manager snapshot, ignoring replies from an older modal or
    /// mutation. An error remains visible in the responsive modal. A
    /// `details_pending` answer carries the workspace list ahead of the
    /// details query: the list shows at once, while `loading` stays on so
    /// mutations (and the shortcut's pending command) wait for the complete
    /// answer — closing from a list that has not seen its drafts could
    /// otherwise skip the confirmation that names them.
    pub fn finish_workspace_management(
        &mut self,
        generation: u64,
        result: Result<Vec<WorkspaceManagementEntry>, String>,
        details_pending: bool,
    ) -> WorkspaceManagementOutcome {
        if !self.workspace_management_is_current(generation) {
            return WorkspaceManagementOutcome::ignored();
        }
        let active_workspace_id = self.active_workspace_id.clone();
        let foreground = matches!(self.mode, Mode::WorkspaceManager(_));
        let Some(manager) = workspace_manager_in_mode(&mut self.mode) else {
            return WorkspaceManagementOutcome::ignored();
        };
        let mut close_without_confirmation = false;
        match result {
            Ok(mut entries) => {
                sort_workspace_entries(&mut entries);
                if details_pending {
                    let previous_selected_id = manager
                        .selected_entry()
                        .map(|entry| entry.workspace.id.clone());
                    manager.entries = entries;
                    manager.selected = previous_selected_id
                        .as_deref()
                        // The first answer has no previous selection: offer
                        // the active workspace, as the complete answer does.
                        .or(active_workspace_id.as_deref())
                        .and_then(|id| {
                            manager
                                .entries
                                .iter()
                                .position(|entry| entry.workspace.id == id)
                        })
                        .unwrap_or_else(|| {
                            manager
                                .selected
                                .min(manager.entries.len().saturating_sub(1))
                        });
                    manager.sync_form();
                    return WorkspaceManagementOutcome {
                        foreground,
                        action: DashboardAction::None,
                    };
                }
                let previous_busy = manager.busy;
                // A rename or close started from its shortcut ends where the
                // shortcut was pressed, as leaving it with Esc does (B-11).
                // Read before the new entries can reset the view.
                let return_to_dashboard = manager.leaves_to_dashboard()
                    && matches!(
                        previous_busy,
                        Some(WorkspaceMutation::Rename | WorkspaceMutation::Close)
                    );
                let previous_view_id = manager.view_workspace_id().map(str::to_owned);
                let previous_selected_id = manager
                    .selected_entry()
                    .map(|entry| entry.workspace.id.clone());
                let previous_entries = std::mem::replace(&mut manager.entries, entries);
                let workspace_id = previous_view_id
                    .or(previous_selected_id)
                    .or(active_workspace_id);
                let selected = workspace_id
                    .as_deref()
                    .and_then(|id| {
                        manager
                            .entries
                            .iter()
                            .position(|entry| entry.workspace.id == id)
                    })
                    .unwrap_or_else(|| {
                        manager
                            .selected
                            .min(manager.entries.len().saturating_sub(1))
                    });
                let previous_draft_id = previous_entries
                    .get(manager.selected)
                    .and_then(|entry| entry.drafts.get(manager.selected_draft))
                    .map(|draft| draft.id.clone());
                manager.selected = selected;
                manager.selected_draft = previous_draft_id
                    .as_deref()
                    .and_then(|id| {
                        manager
                            .selected_entry()
                            .and_then(|entry| entry.drafts.iter().position(|draft| draft.id == id))
                    })
                    .unwrap_or_else(|| {
                        let count = manager
                            .selected_entry()
                            .map_or(0, |entry| entry.drafts.len());
                        manager.selected_draft.min(count.saturating_sub(1))
                    });
                if manager
                    .view_workspace_id()
                    .is_some_and(|id| !manager.entries.iter().any(|entry| entry.workspace.id == id))
                {
                    manager.view = WorkspaceManagerView::List;
                }
                if matches!(
                    previous_busy,
                    Some(
                        WorkspaceMutation::Create
                            | WorkspaceMutation::Rename
                            | WorkspaceMutation::Close
                    )
                ) {
                    manager.view = WorkspaceManagerView::List;
                }
                manager.loading = false;
                manager.busy = None;
                manager.error = None;
                if matches!(manager.view, WorkspaceManagerView::List) {
                    manager.name = manager
                        .selected_entry()
                        .map(|entry| {
                            TextInput::from_value(entry.workspace.name.clone()).with_max_chars(64)
                        })
                        .unwrap_or_else(|| TextInput::default().with_max_chars(64));
                }
                if let Some((workspace_id, close)) = manager.pending_command.take() {
                    if let Some(index) = manager
                        .entries
                        .iter()
                        .position(|entry| entry.workspace.id == workspace_id)
                    {
                        manager.select(index);
                        close_without_confirmation =
                            close && !close_needs_confirmation(&manager.entries[index]);
                        manager.open_selected_command(close);
                        manager.opened_by_shortcut = true;
                    } else {
                        manager.error = Some("The workspace no longer exists.".into());
                    }
                }
                manager.sync_form();
                let action = if close_without_confirmation {
                    self.workspace_manager_mutation(WorkspaceMutation::Close)
                } else {
                    DashboardAction::None
                };
                if return_to_dashboard && let Mode::WorkspaceManager(_) = &mut self.mode {
                    self.cancel_modal();
                }
                return WorkspaceManagementOutcome { foreground, action };
            }
            Err(error) => {
                // A details answer that failed after the list arrived keeps
                // the list read-only: its drafts are unknown, so no mutation
                // may run on it. Reopening the manager retries the load.
                let details_unknown =
                    manager.busy == Some(WorkspaceMutation::Load) && !manager.entries.is_empty();
                manager.set_error(error);
                if details_unknown {
                    manager.busy = Some(WorkspaceMutation::Load);
                }
            }
        }
        WorkspaceManagementOutcome {
            foreground: true,
            action: DashboardAction::None,
        }
    }

    pub fn workspace_draft_notice(&mut self, generation: u64, message: String) {
        if let Mode::WorkspaceManager(manager) = &mut self.mode
            && manager.generation == generation
        {
            manager.success = Some(message);
        } else {
            self.set_notice(message);
        }
    }

    pub(crate) fn handle_workspace_manager_event(&mut self, event: Event) -> DashboardAction {
        let Mode::WorkspaceManager(manager) = &mut self.mode else {
            return DashboardAction::None;
        };
        let result = manager.form.get_mut().handle(&event);
        self.last_event_consumed.set(result.consumed);
        match result.action {
            Some(Interaction::Cancel) if manager.busy == Some(WorkspaceMutation::Close) => {
                self.cancel_modal();
                self.set_notice(
                    "Deleting workspace in the background; reopen Delete workspace to cancel.",
                );
            }
            Some(Interaction::Cancel) if manager.busy == Some(WorkspaceMutation::Recover) => {
                self.cancel_modal();
            }
            Some(Interaction::Cancel) => {
                let locked = manager
                    .busy
                    .is_some_and(|mutation| mutation != WorkspaceMutation::Load);
                if !locked {
                    if matches!(manager.view, WorkspaceManagerView::List)
                        || manager.leaves_to_dashboard()
                    {
                        self.cancel_modal();
                    } else {
                        manager.reset_to_list();
                    }
                }
            }
            Some(Interaction::Edit(WorkspaceControl::Name, edit)) => {
                if TextField::apply(&mut manager.name, edit)
                    == mj_chat::components::EditOutcome::Changed
                {
                    manager.error = None;
                    manager.success = None;
                }
            }
            Some(Interaction::Select(WorkspaceControl::List, index)) => {
                let previous = manager.selected;
                manager.select(index);
                if manager.selected != previous {
                    // An error from the details load belongs to the list, not
                    // the selection; it stays until a reload retries it.
                    if manager.busy != Some(WorkspaceMutation::Load) {
                        manager.error = None;
                    }
                    manager.success = None;
                }
            }
            Some(Interaction::Select(WorkspaceControl::DraftList, index)) => {
                if manager.selected_draft != index {
                    manager.selected_draft = index;
                }
            }
            Some(Interaction::Activate(control)) => match control {
                WorkspaceControl::List | WorkspaceControl::Open => {
                    // Opening needs no details: it is allowed while the
                    // details load runs or failed, not during a mutation.
                    if manager
                        .busy
                        .is_none_or(|mutation| mutation == WorkspaceMutation::Load)
                        && let Some(workspace_id) = manager
                            .selected_entry()
                            .map(|entry| entry.workspace.id.clone())
                    {
                        self.cancel_modal();
                        return DashboardAction::SelectWorkspace { workspace_id };
                    }
                }
                WorkspaceControl::New if manager.can_mutate() => {
                    manager.view = WorkspaceManagerView::Create;
                    manager.name = TextInput::default().with_max_chars(64);
                    manager.error = None;
                    manager.success = None;
                    manager.form.get_mut().focus(WorkspaceControl::Name);
                }
                WorkspaceControl::Rename if manager.can_mutate() => {
                    manager.open_selected_command(false)
                }
                WorkspaceControl::ContinueWorking => {
                    self.cancel_modal();
                    self.set_notice(
                        "Deleting workspace in the background; reopen Delete workspace to cancel.",
                    );
                }
                WorkspaceControl::CancelClose => {
                    if let WorkspaceManagerView::Close { workspace_id, .. } = &manager.view {
                        return DashboardAction::CancelWorkspaceClose {
                            workspace_id: workspace_id.clone(),
                        };
                    }
                }
                WorkspaceControl::ConfirmClose => {
                    return self.workspace_manager_mutation(WorkspaceMutation::Close);
                }
                WorkspaceControl::Delete if manager.can_mutate() => {
                    let immediate = manager
                        .selected_entry()
                        .is_some_and(|entry| !close_needs_confirmation(entry));
                    manager.open_selected_command(true);
                    if immediate {
                        return self.workspace_manager_mutation(WorkspaceMutation::Close);
                    }
                }
                WorkspaceControl::Drafts if manager.can_mutate() => {
                    if let Some(entry) = manager.selected_entry() {
                        manager.view = WorkspaceManagerView::Drafts {
                            workspace_id: entry.workspace.id.clone(),
                        };
                        manager.selected_draft = 0;
                        manager.error = None;
                        manager.success = None;
                        manager.form.get_mut().focus(WorkspaceControl::DraftList);
                    }
                }
                WorkspaceControl::Back => {
                    if matches!(manager.view, WorkspaceManagerView::List)
                        || manager.leaves_to_dashboard()
                    {
                        self.cancel_modal();
                    } else {
                        manager.reset_to_list();
                    }
                }
                WorkspaceControl::Name => {
                    let next = match manager.view {
                        WorkspaceManagerView::Create => WorkspaceControl::Create,
                        WorkspaceManagerView::Rename { .. } => WorkspaceControl::Save,
                        _ => WorkspaceControl::Cancel,
                    };
                    manager.form.get_mut().focus(next);
                }
                WorkspaceControl::Create => {
                    return self.workspace_manager_mutation(WorkspaceMutation::Create);
                }
                WorkspaceControl::Save => {
                    return self.workspace_manager_mutation(WorkspaceMutation::Rename);
                }
                WorkspaceControl::DraftList | WorkspaceControl::Recover => {
                    return self.workspace_manager_mutation(WorkspaceMutation::Recover);
                }
                WorkspaceControl::Discard => {
                    return self.workspace_manager_mutation(WorkspaceMutation::Discard);
                }
                WorkspaceControl::DiscardAll => {
                    return self.workspace_manager_mutation(WorkspaceMutation::DiscardAll);
                }
                WorkspaceControl::Cancel => {
                    if !manager.leaves_to_dashboard()
                        && matches!(manager.view, WorkspaceManagerView::Close { .. })
                    {
                        manager.reset_to_list();
                    } else {
                        self.cancel_modal();
                    }
                }
                _ => {}
            },
            _ => {}
        }
        DashboardAction::None
    }

    fn workspace_manager_mutation(&mut self, mutation: WorkspaceMutation) -> DashboardAction {
        let Mode::WorkspaceManager(manager) = &mut self.mode else {
            return DashboardAction::None;
        };
        if !manager.can_mutate() {
            return DashboardAction::None;
        }
        let generation = manager.generation;
        let action = match mutation {
            WorkspaceMutation::Create => {
                let name = manager.name.trim().to_owned();
                if name.is_empty() {
                    manager.error = Some("Workspace name cannot be empty.".into());
                    return DashboardAction::None;
                }
                DashboardAction::CreateWorkspace { generation, name }
            }
            WorkspaceMutation::Rename => {
                let WorkspaceManagerView::Rename { workspace_id } = &manager.view else {
                    return DashboardAction::None;
                };
                let name = manager.name.trim().to_owned();
                if name.is_empty() {
                    manager.error = Some("Workspace name cannot be empty.".into());
                    return DashboardAction::None;
                }
                DashboardAction::RenameWorkspace {
                    generation,
                    workspace_id: workspace_id.clone(),
                    name,
                }
            }
            WorkspaceMutation::Close => {
                let WorkspaceManagerView::Close { workspace_id, .. } = &manager.view else {
                    return DashboardAction::None;
                };
                self.closing_workspaces.insert(workspace_id.clone());
                manager.closing_workspaces.insert(workspace_id.clone());
                DashboardAction::CloseWorkspace {
                    generation,
                    workspace_id: workspace_id.clone(),
                }
            }
            WorkspaceMutation::Recover => {
                let Some(draft) = manager
                    .viewed_entry()
                    .and_then(|entry| entry.drafts.get(manager.selected_draft))
                else {
                    manager.error = Some("This workspace has no detached drafts.".into());
                    return DashboardAction::None;
                };
                if draft.session_id.is_none() {
                    manager.error = Some("This draft has no associated session.".into());
                    return DashboardAction::None;
                }
                DashboardAction::RecoverWorkspaceDraft {
                    generation,
                    draft_id: draft.id.clone(),
                    session_id: draft.session_id.clone(),
                }
            }
            WorkspaceMutation::Discard | WorkspaceMutation::DiscardAll => {
                let Some(entry) = manager.viewed_entry() else {
                    return DashboardAction::None;
                };
                let draft_id = if mutation == WorkspaceMutation::Discard {
                    let Some(draft) = entry.drafts.get(manager.selected_draft) else {
                        return DashboardAction::None;
                    };
                    Some(draft.id.clone())
                } else {
                    None
                };
                DashboardAction::DiscardWorkspaceDrafts {
                    generation,
                    workspace_id: entry.workspace.id.clone(),
                    draft_id,
                }
            }
            WorkspaceMutation::Load => return DashboardAction::None,
        };
        manager.busy = Some(mutation);
        manager.error = None;
        manager.success = None;
        action
    }
}

/// Whether deleting this workspace discards something the user cannot get
/// back. `session_count` is the daemon's own count of the active sessions it
/// refuses to delete under; detached drafts are discarded by a delete.
fn close_needs_confirmation(entry: &WorkspaceManagementEntry) -> bool {
    entry.workspace.session_count > 0 || !entry.drafts.is_empty()
}

/// What a workspace-management result asks of the caller.
#[derive(Debug, PartialEq)]
pub struct WorkspaceManagementOutcome {
    /// Whether the result belongs to the visible manager.
    pub foreground: bool,
    /// Follow-up work the result started, such as deleting an empty workspace
    /// the user asked to delete before the manager had loaded.
    pub action: DashboardAction,
}

impl WorkspaceManagementOutcome {
    fn ignored() -> Self {
        Self {
            foreground: false,
            action: DashboardAction::None,
        }
    }
}

/// Handles clicks on the workspace pane before row and pane hitboxes.
pub(crate) fn workspace_tab_click(
    dashboard: &mut DashboardState,
    column: u16,
    row: u16,
) -> Option<DashboardAction> {
    if dashboard
        .workspace_dropdown_area
        .is_some_and(|area| area.contains((column, row).into()))
    {
        dashboard.begin_workspace_dropdown();
        dashboard.record_event_handled();
        return Some(DashboardAction::None);
    }
    if dashboard
        .subagent_workspace_close_area
        .is_some_and(|area| area.contains(ratatui::layout::Position::new(column, row)))
    {
        return Some(DashboardAction::ExitSubagentWorkspace);
    }
    let workspace_id = dashboard
        .workspace_tab_areas
        .iter()
        .find(|(_, area)| {
            column >= area.x && column < area.right() && row >= area.y && row < area.bottom()
        })
        .map(|(workspace_id, _)| workspace_id.clone());
    if let Some(area) = dashboard.workspace_pane_area
        && column >= area.x
        && column < area.right()
        && row >= area.y
        && row < area.bottom()
        && dashboard.focus != crate::Focus::Workspaces
    {
        dashboard.focus = crate::Focus::Workspaces;
        dashboard.set_session_action_focus(None);
    }
    let workspace_id = workspace_id?;
    if dashboard.focus != crate::Focus::Workspaces {
        dashboard.focus = crate::Focus::Workspaces;
    }
    if dashboard.workspace_control_focus != WorkspaceControlFocus::Tabs {
        dashboard.workspace_control_focus = WorkspaceControlFocus::Tabs;
    }
    (dashboard.active_workspace_id() != Some(workspace_id.as_str()))
        .then_some(DashboardAction::SelectWorkspace { workspace_id })
}

const WORKSPACES_TITLE: &str = " Workspaces ";
/// The two rounded corners a bordered title row cannot draw into.
const BORDER_CORNER_CELLS: usize = 2;

const WORKSPACE_MAX_ROWS: usize = 7;
const WORKSPACE_MENU_WIDTH: u16 = 3;

struct WorkspaceTabs {
    ids: Vec<String>,
    labels: Vec<String>,
    badges: Vec<Option<Span<'static>>>,
    /// (workspace index, content row, column, cell width).
    cells: Vec<(usize, usize, u16, u16)>,
    rows: usize,
}

impl WorkspaceTabs {
    fn new(dashboard: &DashboardState, width: u16) -> Self {
        let ids = dashboard.workspace_ids();
        let labels = ids
            .iter()
            .map(|id| dashboard.workspace_display_name(id).to_owned())
            .collect::<Vec<_>>();
        let badges = ids
            .iter()
            .map(|id| {
                crate::render::sessions::attention_badge(dashboard.workspace_attention_summary(id))
            })
            .collect::<Vec<_>>();
        let mut cells = Vec::new();
        let mut row = 0;
        let mut x = 0;
        if width > 0 {
            for (index, (label, badge)) in labels.iter().zip(&badges).enumerate() {
                let desired = Line::raw(format!(" {label} ")).width()
                    + badge.as_ref().map_or(0, |badge| badge.width());
                let cell_width = u16::try_from(desired).unwrap_or(u16::MAX).min(width);
                if x > 0 && cell_width > width.saturating_sub(x) {
                    row += 1;
                    x = 0;
                }
                cells.push((index, row, x, cell_width));
                x += cell_width;
            }
        }
        let rows = if cells.is_empty() { 1 } else { row + 1 };
        Self {
            ids,
            labels,
            badges,
            cells,
            rows,
        }
    }

    fn fitting(dashboard: &DashboardState, width: u16, visible: usize) -> Self {
        let tabs = Self::new(dashboard, width);
        if tabs.rows > visible {
            Self::new(dashboard, width.saturating_sub(1))
        } else {
            tabs
        }
    }
}

pub(crate) fn workspace_pane_height(dashboard: &DashboardState, width: u16) -> u16 {
    if dashboard.pane_size(crate::SupportPane::Sessions) == crate::PaneSize::Minimized
        || dashboard.subagent_parent_id().is_some()
    {
        return 3;
    }
    let tabs = WorkspaceTabs::fitting(
        dashboard,
        width.saturating_sub(2 + WORKSPACE_MENU_WIDTH),
        WORKSPACE_MAX_ROWS,
    );
    tabs.rows.min(WORKSPACE_MAX_ROWS) as u16 + 2
}

/// Draw the workspace rows using the same cell layout used to measure them.
pub(crate) fn render_workspace_tabs(frame: &mut Frame, area: Rect, dashboard: &mut DashboardState) {
    dashboard.clear_workspace_tab_areas();
    dashboard.workspace_pane_area = (area.height > 0 && area.width > 0).then_some(area);
    if area.height == 0 || area.width == 0 {
        dashboard.workspace_scrollbar.clear();
        return;
    }
    let focused = dashboard.focus() == crate::Focus::Workspaces;
    let title = Line::from(Span::styled(WORKSPACES_TITLE, theme::title(focused)));
    // The product mark and name sit beside the build number on the right; the
    // version keeps its muted, non-bold stamp style.
    let stamp = Line::from(vec![
        Span::styled(
            format!(" {} MJOLNIR", theme::glyphs().spark),
            theme::title(true),
        ),
        Span::styled(
            format!(" {} ", dashboard.version_label),
            theme::muted().remove_modifier(Modifier::BOLD),
        ),
    ])
    .right_aligned();
    let stamp_width = stamp.width();
    let title_width = title.width();
    let mut block = theme::panel(focused).title(title);
    // The pane sits at the top of every dashboard, so its border is where the
    // product name and build number cost nothing and are always in view. A
    // sidebar too narrow to hold both drops them as a whole rather than
    // overlap the pane's own title.
    if usize::from(area.width) >= title_width + stamp_width + BORDER_CORNER_CELLS {
        block = block.title(stamp);
    }
    // The top border names this client's build; the bottom one names the
    // daemon it is using, which can be the other build or another release.
    // The longest form that fits is drawn, so a narrow sidebar still says
    // whether the daemon is the Rust or the Go build.
    if let Some(daemon) = dashboard
        .daemon_stamps
        .iter()
        .map(|stamp| {
            Line::from(Span::styled(
                format!(" {stamp} "),
                theme::muted().remove_modifier(Modifier::BOLD),
            ))
        })
        .find(|stamp| usize::from(area.width) >= stamp.width() + BORDER_CORNER_CELLS)
    {
        block = block.title_bottom(daemon.right_aligned());
    }
    let inner = block.inner(area);
    frame.render_widget(block, area);
    if inner.width == 0 || inner.height == 0 {
        dashboard.workspace_scrollbar.clear();
        return;
    }
    if dashboard.subagent_parent_id().is_some() {
        dashboard.workspace_scrollbar.clear();
        let chain = dashboard.subagent_workspace_chain();
        let segments = chain
            .iter()
            .map(|workspace| {
                let title = dashboard
                    .state
                    .sessions
                    .get(&workspace.parent_id)
                    .map_or(workspace.parent_id.as_str(), |session| {
                        session.listed_title()
                    });
                let title = title.split_whitespace().collect::<Vec<_>>().join(" ");
                if workspace.kind == mj_core::subagent::SubagentKind::Reviewer {
                    format!("Reviewers · {title}")
                } else {
                    title
                }
            })
            .collect::<Vec<_>>();
        let close_width = 3u16.min(inner.width);
        let close_area = Rect::new(
            inner.right().saturating_sub(close_width),
            inner.y,
            close_width,
            1,
        );
        dashboard.subagent_workspace_close_area = Some(close_area);
        let label_area = Rect::new(inner.x, inner.y, inner.width.saturating_sub(close_width), 1);
        frame.render_widget(
            Paragraph::new(workspace_breadcrumb(
                &segments,
                label_area.width,
                dashboard.reviewers_workspace_open(),
            ))
            .style(theme::selection(true)),
            label_area,
        );
        frame.render_widget(
            Paragraph::new(if close_width == 3 { "[X]" } else { "X" })
                .style(theme::actionable_chip()),
            close_area,
        );
        return;
    }
    let menu_width = 3u16.min(inner.width);
    let menu_area = Rect::new(
        inner.right().saturating_sub(menu_width),
        inner.y,
        menu_width,
        1,
    );
    if menu_width == 3 {
        dashboard.workspace_hamburger_area = Some(menu_area);
        crate::surface_controls::render_workspace_menu(frame, menu_area, dashboard);
    }
    let tabs_width = inner.width.saturating_sub(menu_width);
    if dashboard.pane_size(crate::SupportPane::Sessions) == crate::PaneSize::Minimized {
        let ids = dashboard.workspace_ids();
        if let Some(id) = ids
            .iter()
            .find(|id| Some(id.as_str()) == dashboard.active_workspace_id())
            .or_else(|| ids.first())
        {
            let tabs_area = Rect::new(inner.x, inner.y, tabs_width, 1);
            dashboard.workspace_dropdown_area = Some(tabs_area);
            let label_width = tabs_width.saturating_sub(2);
            let mut line = workspace_tab_line(
                dashboard.workspace_display_name(id),
                crate::render::sessions::attention_badge(dashboard.workspace_attention_summary(id)),
                label_width,
                theme::active_control(),
            );
            line.spans.push(Span::styled(
                format!("{} ", theme::glyphs().dropdown),
                theme::actionable(),
            ));
            frame.render_widget(Paragraph::new(line), tabs_area);
        }
        dashboard.workspace_scrollbar.clear();
        return;
    }
    let visible = usize::from(inner.height);
    let tabs = WorkspaceTabs::fitting(dashboard, tabs_width, visible);
    let selected = tabs
        .ids
        .iter()
        .position(|id| Some(id.as_str()) == dashboard.active_workspace_id())
        .unwrap_or(0);
    let selected_row = tabs
        .cells
        .iter()
        .find(|(index, _, _, _)| *index == selected)
        .map_or(0, |(_, row, _, _)| *row);
    let selection_layout = tabs
        .ids
        .get(selected)
        .map(|id| (id.clone(), selected_row, tabs_width, inner.height));
    let mut first = dashboard
        .workspace_scroll
        .get()
        .min(tabs.rows.saturating_sub(visible));
    // Scrolling may intentionally hide the active workspace. Reveal it only
    // when selection or layout changes, not on every redraw after the wheel.
    if dashboard.workspace_scroll_selected != selection_layout {
        if selected_row < first {
            first = selected_row;
        }
        if selected_row >= first + visible {
            first = selected_row + 1 - visible;
        }
    }
    dashboard.workspace_scroll_selected = selection_layout;
    dashboard.workspace_scroll.set(first);
    dashboard.workspace_scroll_geometry = Some((tabs.rows, visible));
    for (index, row, x, width) in &tabs.cells {
        if *row < first || *row >= first + visible {
            continue;
        }
        let tab_area = Rect::new(inner.x + x, inner.y + (row - first) as u16, *width, 1);
        dashboard.register_workspace_tab_area(tabs.ids[*index].clone(), tab_area);
        let style = if *index == selected {
            theme::active_control()
        } else {
            theme::actionable()
        };
        let line = workspace_tab_line(
            &tabs.labels[*index],
            tabs.badges[*index].clone(),
            *width,
            style,
        );
        frame.render_widget(Paragraph::new(line), tab_area);
    }
    let geometry = (tabs.rows > visible)
        .then(|| {
            scrollbar_geometry(
                Rect::new(
                    inner.x + tabs_width.saturating_sub(1),
                    inner.y,
                    1,
                    inner.height,
                ),
                tabs.rows,
                first,
                visible,
            )
        })
        .flatten();
    dashboard.workspace_scrollbar.set_geometry(geometry);
    if let Some(geometry) = geometry {
        render_scrollbar(frame, geometry);
    }
}

/// One tab: the name, then the attention badge when there is one and the
/// tab has room for the name (or at least three cells of a longer name).
/// The badge keeps its own colour on an unselected tab; a selected tab is
/// already the highlight colour, and the counts stay legible in it.
fn workspace_tab_line(
    name: &str,
    badge: Option<Span<'static>>,
    width: u16,
    style: Style,
) -> Line<'static> {
    let minimum_name_width = Line::raw(name).width().min(3) + 2;
    let Some(badge) =
        badge.filter(|badge| usize::from(width) >= badge.width() + minimum_name_width)
    else {
        return Line::styled(workspace_label(name, width), style);
    };
    let name_width = usize::from(width).saturating_sub(badge.width());
    let content = truncate_to_cells(name, name_width.saturating_sub(2), Truncate::PLAIN);
    let pad = " ".repeat(name_width.saturating_sub(Line::raw(&content).width() + 2));
    Line::from(vec![
        Span::styled(format!(" {content}"), style),
        Span::styled(badge.content, badge.style.bg(style.bg.unwrap_or_default())),
        Span::styled(format!("{pad} "), style),
    ])
}

fn workspace_breadcrumb(segments: &[String], width: u16, reviewers: bool) -> String {
    const SEPARATOR: &str = " › ";
    const ELIDED: &str = "… › ";
    let Some(deepest) = segments.last() else {
        return String::new();
    };
    let padding = if width >= 3 { " " } else { "" };
    let available = usize::from(width) - 2 * padding.len();
    let deepest_title = if reviewers {
        deepest.strip_prefix("Reviewers · ").unwrap_or(deepest)
    } else {
        deepest
    };
    for index in 0..segments.len() {
        let prefix = if index == 0 { "" } else { ELIDED };
        let path = format!("{prefix}{}", segments[index..].join(SEPARATOR));
        if Line::raw(&path).width() <= available {
            return format!("{padding}{path}{padding}");
        }
    }
    let title = if Line::raw(deepest).width() <= available {
        deepest
    } else {
        deepest_title
    };
    let title = truncate_to_cells(title, available, Truncate::PLAIN);
    format!("{padding}{title}{padding}")
}

fn workspace_label(name: &str, width: u16) -> String {
    if width <= 2 {
        return " ".repeat(usize::from(width));
    }
    let content = truncate_to_cells(name, usize::from(width - 2), Truncate::PLAIN);
    format!(" {content} ")
}

/// The standard Dialog modal renderer used by the parent combined renderer.
pub(crate) fn render_workspace_manager(
    frame: &mut Frame,
    area: Rect,
    dialog: &WorkspaceManager,
    surfaces: &mut FrameSurfaces,
) {
    let popup = centered_modal(frame, surfaces, 72, area.height.min(24), area);
    let title = match &dialog.view {
        WorkspaceManagerView::List => " Workspaces ",
        WorkspaceManagerView::Create => " Workspaces · New ",
        WorkspaceManagerView::Rename { .. } => " Workspaces · Rename ",
        WorkspaceManagerView::Close { .. } => " Workspaces · Delete ",
        WorkspaceManagerView::Drafts { .. } => " Workspaces · Drafts ",
    };
    let inner = popup.inner(Margin {
        horizontal: 1,
        vertical: 1,
    });
    if inner.height < 5 {
        dialog.form.borrow_mut().reset_geometry();
        return;
    }
    let rows = Layout::default()
        .direction(Direction::Vertical)
        .constraints([
            Constraint::Length(1),
            Constraint::Min(3),
            Constraint::Length(1),
        ])
        .split(inner);
    let message = if dialog.loading {
        if dialog.entries.is_empty() {
            format!("Loading workspaces{}", theme::glyphs().ellipsis)
        } else {
            format!("Loading details{}", theme::glyphs().ellipsis)
        }
    } else if let Some(error) = &dialog.error {
        error.clone()
    } else if let Some(success) = &dialog.success {
        success.clone()
    } else {
        match &dialog.view {
            WorkspaceManagerView::List => {
                "Enter opens the selected workspace · Tab moves between controls".into()
            }
            // Esc from a page leaves it for the list, unless the page was
            // opened by its shortcut, which never showed the list (B-11).
            WorkspaceManagerView::Create => {
                "Enter creates the workspace · Esc returns to the list".into()
            }
            WorkspaceManagerView::Rename { .. } if dialog.leaves_to_dashboard() => {
                "Enter saves the new name · Esc cancels".into()
            }
            WorkspaceManagerView::Rename { .. } => {
                "Enter saves the new name · Esc returns to the list".into()
            }
            WorkspaceManagerView::Close { .. } if dialog.busy == Some(WorkspaceMutation::Close) => {
                "Suspending sessions · Esc returns to the dashboard".into()
            }
            WorkspaceManagerView::Close { .. } => {
                "Confirm deleting the workspace · Esc cancels".into()
            }
            WorkspaceManagerView::Drafts { .. }
                if dialog.busy == Some(WorkspaceMutation::Recover) =>
            {
                "Recovering draft · Esc closes this dialog".into()
            }
            WorkspaceManagerView::Drafts { .. } => {
                "Select a draft to recover or discard · Esc returns to the list".into()
            }
        }
    };
    frame.render_widget(
        Paragraph::new(message).style(Style::default().fg(if dialog.error.is_some() {
            theme::palette().error
        } else if dialog.success.is_some() {
            theme::palette().success
        } else {
            theme::palette().muted
        })),
        rows[0],
    );
    let mut form = dialog.form.borrow_mut();
    form.begin_frame();
    // The actions form a column beside the page body rather than a footer row,
    // so the body gives up exactly the width that column needs.
    let columns = form.split_actions(rows[1], &dialog.actions());
    let dismiss_enabled = dialog.busy.is_none_or(|mutation| {
        matches!(
            mutation,
            WorkspaceMutation::Load | WorkspaceMutation::Close | WorkspaceMutation::Recover
        )
    });
    let title_line = dismissible_modal_title(
        &mut form,
        popup,
        title.trim(),
        theme::title(true),
        dismiss_enabled,
    );
    frame.render_widget(theme::modal().title(title_line), popup);
    match &dialog.view {
        WorkspaceManagerView::List => render_manager_list(frame, columns, dialog, &mut form),
        WorkspaceManagerView::Create => render_manager_name_view(
            frame,
            columns,
            dialog,
            &mut form,
            "New workspace name:",
            WorkspaceControl::Create,
            "Create",
        ),
        WorkspaceManagerView::Rename { .. } => render_manager_name_view(
            frame,
            columns,
            dialog,
            &mut form,
            "Workspace name:",
            WorkspaceControl::Save,
            "Save",
        ),
        WorkspaceManagerView::Close {
            workspace_name,
            session_count,
            draft_count,
            ..
        } => {
            let sessions = crate::widgets::counted(*session_count, "session", "sessions");
            let drafts = crate::widgets::counted(*draft_count, "saved draft", "saved drafts");
            let text = format!(
                "Delete {workspace_name:?}?\n\nSuspend {sessions} and stop their sub-agents.\nResumable histories are preserved.\nDiscard {drafts} and any unsent composer text.\nRemove this workspace after all sessions are suspended."
            );
            frame.render_widget(
                Paragraph::new(text).wrap(ratatui::widgets::Wrap { trim: false }),
                columns.body,
            );
            Dialog::render_actions_stacked(
                frame,
                columns.actions,
                &dialog.actions(),
                &mut form,
                ColumnAlign::Right,
            );
        }
        WorkspaceManagerView::Drafts { .. } => {
            render_manager_drafts(frame, columns, dialog, &mut form)
        }
    }
    let busy = dialog.busy.map(|mutation| match mutation {
        WorkspaceMutation::Close => "Working: deleting workspace".to_owned(),
        _ => format!("Working: {mutation:?}"),
    });
    frame.render_widget(
        Paragraph::new(busy.unwrap_or_default()).style(Style::default().fg(theme::palette().muted)),
        rows[2],
    );
    let initial = match &dialog.view {
        WorkspaceManagerView::List if dialog.entries.is_empty() => WorkspaceControl::New,
        WorkspaceManagerView::List => WorkspaceControl::List,
        WorkspaceManagerView::Create | WorkspaceManagerView::Rename { .. } => {
            WorkspaceControl::Name
        }
        WorkspaceManagerView::Close { .. } => WorkspaceControl::Cancel,
        WorkspaceManagerView::Drafts { .. } => WorkspaceControl::DraftList,
    };
    form.end_frame(initial);
}

fn render_manager_list(
    frame: &mut Frame,
    columns: ColumnSplit,
    dialog: &WorkspaceManager,
    form: &mut Dialog<WorkspaceControl>,
) {
    let ColumnSplit { body, actions } = columns;
    let list_items = dialog
        .entries
        .iter()
        .map(|entry| {
            let current =
                if dialog.active_workspace_id.as_deref() == Some(entry.workspace.id.as_str()) {
                    "  Current"
                } else {
                    ""
                };
            let sessions =
                crate::widgets::counted(entry.workspace.session_count, "session", "sessions");
            let drafts = if entry.drafts.is_empty() {
                String::new()
            } else {
                format!(
                    "  {}",
                    crate::widgets::counted(entry.drafts.len(), "draft", "drafts")
                )
            };
            Line::from(format!(
                "{}{}  {}{}",
                entry.workspace.name, current, sessions, drafts
            ))
        })
        .collect::<Vec<_>>();
    if list_items.is_empty() {
        frame.render_widget(Paragraph::new("No workspaces."), body);
        form.register(
            WorkspaceControl::List,
            ControlKind::ChoiceList {
                len: 0,
                selected: 0,
            },
            body,
            false,
        );
    } else {
        ChoiceList::render(
            frame,
            body,
            &list_items,
            dialog.selected,
            form,
            WorkspaceControl::List,
        );
    }
    Dialog::render_actions_stacked(frame, actions, &dialog.actions(), form, ColumnAlign::Right);
}

fn render_manager_name_view(
    frame: &mut Frame,
    columns: ColumnSplit,
    dialog: &WorkspaceManager,
    form: &mut Dialog<WorkspaceControl>,
    label: &str,
    _submit: WorkspaceControl,
    _submit_label: &str,
) {
    let ColumnSplit { body, actions } = columns;
    let field = Rect::new(body.x, body.y, body.width, 1);
    let label_width = Line::raw(label).width() as u16 + 1;
    frame.render_widget(
        Paragraph::new(Line::from(vec![Span::styled(
            label,
            Style::default().add_modifier(Modifier::BOLD),
        )])),
        Rect::new(field.x, field.y, label_width.min(field.width), 1),
    );
    TextField::render(
        frame,
        Rect::new(
            field.x.saturating_add(label_width),
            field.y,
            field.width.saturating_sub(label_width),
            1,
        ),
        &dialog.name,
        form,
        WorkspaceControl::Name,
    );
    Dialog::render_actions_stacked(frame, actions, &dialog.actions(), form, ColumnAlign::Right);
}

fn render_manager_drafts(
    frame: &mut Frame,
    columns: ColumnSplit,
    dialog: &WorkspaceManager,
    form: &mut Dialog<WorkspaceControl>,
) {
    let ColumnSplit { body, actions } = columns;
    let entries = dialog
        .viewed_entry()
        .map_or(&[][..], |entry| entry.drafts.as_slice());
    let preview = if body.height >= 7 { 4 } else { 0 };
    let list = Rect {
        height: body.height - preview,
        ..body
    };
    let drafts = entries
        .iter()
        .map(|draft| {
            let row = format!(
                "{} · {} · {}",
                draft.session_label(),
                draft.compact_time(),
                draft.preview
            );
            Line::from(truncate_to_cells(
                &row,
                usize::from(list.width.saturating_sub(2)),
                Truncate::PLAIN,
            ))
        })
        .collect::<Vec<_>>();
    if drafts.is_empty() {
        frame.render_widget(Paragraph::new("No detached drafts."), body);
        form.register(
            WorkspaceControl::DraftList,
            ControlKind::ChoiceList {
                len: 0,
                selected: 0,
            },
            body,
            false,
        );
    } else {
        ChoiceList::render(
            frame,
            list,
            &drafts,
            dialog.selected_draft,
            form,
            WorkspaceControl::DraftList,
        );
    }
    if preview > 0
        && let Some(draft) = entries.get(dialog.selected_draft)
    {
        let area = Rect {
            y: body.y + list.height,
            height: preview,
            ..body
        };
        let source = match draft.owner_pid {
            Some(pid) => format!("{} (PID {pid})", draft.source),
            None => draft.source.clone(),
        };
        frame.render_widget(
            Paragraph::new(vec![
                Line::from(format!("{} · {source}", draft.session_label())),
                Line::from(draft.preview.as_str()),
            ])
            .wrap(Wrap { trim: true }),
            area,
        );
    }
    Dialog::render_actions_stacked(frame, actions, &dialog.actions(), form, ColumnAlign::Right);
}

#[cfg(test)]
mod tests;
