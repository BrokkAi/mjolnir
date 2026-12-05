//! Modal dialogs: session import, confirmations, and the rename editor.

pub(crate) mod render;
pub(crate) use render::*;

mod container;
pub(crate) use container::{ContainerEditFocus, ContainerEditor, render_container_editor};
mod git_identity;
pub(crate) use git_identity::{
    GitIdentityControl, GitIdentityDialog, GitIdentityGate, render_git_identity_dialog,
};

use std::cell::RefCell;
use std::time::{Duration, Instant};

use crossterm::event::{Event, KeyCode, KeyEventKind};
use mj_chat::theme;
use qrcode::QrCode;
use qrcode::types::{Color as QrColor, EcLevel};
use ratatui::Frame;
use ratatui::layout::Rect;
use ratatui::style::{Modifier, Style};
use ratatui::text::{Line, Span};
use ratatui::widgets::{Paragraph, Wrap};

use std::path::PathBuf;

use mj_core::config::{HarnessKind, mount_history_host};
use mj_core::state::{MoveOperation, MovePhase, ResumeQueueDisposition};

use mj_chat::components::{
    Button, Checkbox, ControlKind, Dialog, EditOutcome, Interaction, TextField,
};
use mj_chat::selection::FrameSurfaces;
use mj_chat::text_input::TextInput;
use mj_chat::{components::PathField, path_input::PathInput};
use mj_core::targets::{
    AdditionalMount, MountAccess, default_mount_destination, validate_additional_mounts,
};

use crate::widgets::{
    Truncate, centered_modal, centered_modal_fixed, dismissible_modal_title, modal_area,
    popup_height, truncate_to_cells,
};
use crate::wizards::{access_marker, render_access_combo};
use crate::{
    DashboardAction, DashboardState, Mode, WebListenerProcess, WebViewerAccess, WebViewerRecovery,
};

const IMPORT_STALL_WARNING_AFTER: Duration = Duration::from_secs(10);

/// Stable control identities used by the standard dashboard dialogs.
///
/// Each dialog owns its own [`Dialog`], so the shared identities can be reused
/// across modes while retaining focus and pointer state during redraws.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub(crate) enum DialogControl {
    Field,
    Cancel,
    Save,
    Primary,
    TargetList,
    TargetRename,
    TargetTest,
    TargetSettings,
    ConfirmButton(usize),
    ImportManagedWorktree,
    ImportCancel,
    ImportContinue,
    WebRetry,
    WebAnotherPort,
    WebInspect,
    WebNextProcess,
    WebStop,
    WebConfirmStop,
    WebCancelStop,
    ChangedFilesRefresh,
    ChangedFilesClose,
    NoticeLogClose,
    SessionCpuReportTabs,
    SessionCpuReportRows,
    SessionCpuReportHourly,
    SessionCpuReportRecent,
    SessionCpuReportClose,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct ImportSessionOption {
    pub native_session_id: String,
    pub title: String,
    /// The working directory the harness recorded, as `cwd` shows it on
    /// this machine. `project_directory` is its display form.
    pub cwd: std::path::PathBuf,
    pub project_directory: String,
    pub details: String,
    pub unavailable_reason: Option<String>,
    /// When the harness last wrote this session's file, in epoch milliseconds.
    /// The resume dialog sorts hel records and native sessions against each
    /// other and renders their activity in one column, so the raw instant
    /// travels alongside the details.
    pub last_activity_ms: i64,
    /// Archived inside the harness itself; only Codex reports this. Hel
    /// mirrors it one way and never writes the harness home back.
    pub natively_archived: bool,
}

/// Where one profile's native session scan stands. Completion is its own
/// state, so a result that carries no counts cannot read as "not started".
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum ImportScan {
    Pending,
    Running { scanned: usize, total: usize },
    Done { total: usize },
    Failed(String),
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct ImportProfileOption {
    pub profile_id: String,
    pub harness_kind: HarnessKind,
    pub sessions: Vec<ImportSessionOption>,
    pub scan: ImportScan,
}

/// The notice log: the last notices the footer showed, newest first, so a
/// burst of background failures that overwrote each other can still be read.
#[derive(Debug, Clone, PartialEq, Eq)]
pub(crate) struct NoticeLogDialog {
    /// First wrapped line drawn.
    pub(crate) scroll: usize,
    /// The largest useful `scroll`, measured by the renderer at its width.
    pub(crate) max_scroll: std::cell::Cell<usize>,
    pub(crate) form: RefCell<Dialog<DialogControl>>,
}

#[derive(Debug, Clone, Default, PartialEq, Eq)]
pub(crate) struct SessionCpuReportDialog {
    /// Machine identity survives CPU re-sorting and tab list changes.
    pub(crate) machine_key: RefCell<Option<String>>,
    /// Session identity survives live CPU re-sorting.
    pub(crate) selected_session_id: RefCell<Option<String>>,
    /// Used to choose the nearest row if the selected session leaves the report.
    pub(crate) selected_row: std::cell::Cell<usize>,
    /// The figure the report shows, sorts by and totals.
    pub(crate) metric: std::cell::Cell<crate::session_cpu_report::CpuMetric>,
    pub(crate) form: RefCell<Dialog<DialogControl>>,
}

impl SessionCpuReportDialog {
    pub(crate) fn new() -> Self {
        let mut dialog = Self::default();
        dialog
            .form
            .get_mut()
            .focus(DialogControl::SessionCpuReportRows);
        dialog
    }
}

/// The changed-files overlay for one session. The data lives on the
/// dashboard (`git_status`), so a probe that answers while the overlay is
/// open, or after it closed, lands in the same place.
#[derive(Debug, Clone, PartialEq, Eq)]
pub(crate) struct ChangedFilesDialog {
    pub(crate) session_id: String,
    /// First listed file drawn, for a list longer than the overlay.
    pub(crate) scroll: usize,
    pub(crate) form: RefCell<Dialog<DialogControl>>,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub(crate) struct RenameEditor {
    pub(crate) session_id: String,
    /// The name the Sessions list shows, which the dialog names it by.
    pub(crate) session_name: String,
    pub(crate) title: TextInput,
    pub(crate) form: RefCell<Dialog<DialogControl>>,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub(crate) enum ConfigEntryKind {
    Profile,
    Target,
}

impl ConfigEntryKind {
    fn label(self) -> &'static str {
        match self {
            Self::Profile => "profile",
            Self::Target => "target",
        }
    }
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub(crate) struct ConfigIdEditor {
    pub(crate) return_to: Option<Box<TargetActionsDialog>>,
    pub(crate) kind: ConfigEntryKind,
    pub(crate) old_id: String,
    pub(crate) value: TextInput,
    pub(crate) form: RefCell<Dialog<DialogControl>>,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub(crate) struct TargetActionsDialog {
    pub(crate) target_ids: Vec<String>,
    pub(crate) target_index: usize,
    pub(crate) form: RefCell<Dialog<DialogControl>>,
    pub(crate) testing: Option<String>,
    pub(crate) result: Option<(String, Result<(), String>)>,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub(crate) struct WebDialog {
    pub(crate) loading: bool,
    pub(crate) viewer_url: Option<String>,
    pub(crate) viewer_code: Option<String>,
    pub(crate) fallback_reason: Option<String>,
    pub(crate) message: Option<String>,
    pub(crate) qr: Option<String>,
    pub(crate) failed_address: Option<std::net::SocketAddr>,
    pub(crate) port_conflict: bool,
    pub(crate) inspecting: bool,
    pub(crate) listeners: Vec<WebListenerProcess>,
    pub(crate) listener_index: usize,
    pub(crate) inspection_message: Option<String>,
    pub(crate) confirm_stop: Option<WebListenerProcess>,
    pub(crate) form: RefCell<Dialog<DialogControl>>,
}

impl WebDialog {
    pub(crate) fn loading() -> Self {
        Self {
            loading: true,
            viewer_url: None,
            viewer_code: None,
            fallback_reason: None,
            message: None,
            qr: None,
            failed_address: None,
            port_conflict: false,
            inspecting: false,
            listeners: Vec::new(),
            listener_index: 0,
            inspection_message: None,
            confirm_stop: None,
            form: dialog_form(&[DialogControl::WebRetry], DialogControl::WebRetry),
        }
    }
}

impl WebDialog {
    fn button_rows(&self) -> Vec<Vec<(DialogControl, &'static str, bool)>> {
        use DialogControl::*;
        if self.confirm_stop.is_some() {
            return vec![vec![
                (WebCancelStop, "Cancel", true),
                (WebConfirmStop, "Stop and retry", true),
            ]];
        }
        if self.loading || self.failed_address.is_none() {
            return vec![Vec::new()];
        }
        let mut rows = vec![vec![
            (WebAnotherPort, "Use another port", !self.inspecting),
            (WebRetry, "Retry", !self.inspecting),
        ]];
        if let Some(process) = self.listeners.get(self.listener_index) {
            let mut buttons = vec![(
                WebStop,
                "Stop server…",
                process.stop_disabled_reason.is_none(),
            )];
            if self.listeners.len() > 1 {
                buttons.push((WebNextProcess, "Next process", true));
            }
            rows.push(buttons);
        }
        let mut footer = Vec::new();
        if self.port_conflict {
            footer.push((WebInspect, "Inspect port", !self.inspecting));
        }
        rows.push(footer);
        rows
    }

    fn default_control(&self) -> DialogControl {
        if self.confirm_stop.is_some() {
            DialogControl::WebCancelStop
        } else if self.failed_address.is_some() && !self.loading && !self.inspecting {
            DialogControl::WebAnotherPort
        } else {
            DialogControl::WebRetry
        }
    }

    fn reset_form(&mut self) {
        let controls = self
            .button_rows()
            .into_iter()
            .flatten()
            .map(|(id, _, _)| id)
            .collect::<Vec<_>>();
        self.form = dialog_form(&controls, self.default_control());
    }
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub(crate) struct RepositoryOriginDialog {
    pub(crate) session_id: String,
    pub(crate) repository_id: String,
    pub(crate) missing_commit: String,
    pub(crate) archived_origin: String,
    pub(crate) configured_origin: String,
    pub(crate) replacement: PathInput,
    pub(crate) error: Option<String>,
    pub(crate) form: RefCell<Dialog<DialogControl>>,
    pub(crate) launch: Box<DashboardAction>,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub(crate) enum Confirmation {
    RepairRepositoryRemotes {
        action: Box<DashboardAction>,
        repairs: Vec<mj_core::local_git::LocalRemoteRepair>,
        previous: Box<Mode>,
    },
    ConfigurationRepair {
        session_id: String,
        error: String,
        previous: Box<Mode>,
    },
    LaunchFailed {
        error: String,
        retry: Option<Box<DashboardAction>>,
        previous: Box<Mode>,
    },
    /// A session import that stopped with an error. The person was waiting
    /// on the import dialog, so the reason stays on screen until dismissed
    /// rather than going only to the footer.
    ImportFailed {
        error: String,
        previous: Box<Mode>,
    },
    /// A standard modal dismissal that may need to protect an in-memory draft
    /// or a running operation. The boxed mode is restored by the safe answer.
    Dismiss {
        mode: Box<Mode>,
        intent: DismissalIntent,
    },
    InstallMbx {
        generation: u64,
        key: serde_json::Value,
        machine_id: String,
        machine: Box<mj_core::config::Machine>,
        host: String,
        upgrading: bool,
        profile_file: String,
        profile_warning: Option<String>,
        manual_path_line: Option<String>,
        previous: Box<Mode>,
    },
    CloseFailed {
        session_id: String,
        error: String,
    },
    SuspendInterrupt {
        session_id: String,
        error: String,
        consent: mj_core::suspend_consent::SuspendConsent,
    },
    SuspendSession {
        session_id: String,
        request_id: u64,
        /// Listed titles (or IDs) for the unfinished children in the preflight.
        child_warning_titles: Vec<String>,
        preflight: Option<mj_core::suspend_consent::SuspendPreflight>,
        viewing_all_untracked: bool,
        can_prompt: bool,
        resolving_blockers: bool,
        confirming_history_only: bool,
        confirming_discard_all_untracked: bool,
    },
    /// Stop or restart asked for while the agent is mid-turn. An idle session
    /// stops without asking; this exists for the one case a mis-click costs
    /// work in progress.
    InterruptWork {
        session_id: String,
        restart: bool,
    },
    RestartAgent {
        session_id: String,
        interrupting: bool,
    },
    RestartContainer {
        session_id: String,
        preview: mj_core::state::ContainerUpgradePreview,
        upgrade_only: bool,
    },
    /// Interrupt all, with what was running when it opened. The targets are
    /// found again on confirm, since turns end while the dialog is open.
    InterruptAll {
        session_id: String,
        parent_running: bool,
        subagents_running: usize,
    },
    ForceDestroy {
        session_id: String,
    },
    DestroyStopped {
        session_id: String,
        /// The resume dialog to restore afterwards, so confirming or
        /// cancelling destruction leaves the user where they were.
        reopen: Option<Box<crate::resume::ResumeDialog>>,
    },
    /// Enter on a failed session. Opening its conversation and recovering it
    /// are both reasonable answers, and recovery replaces the target, so the
    /// surface asks rather than guessing.
    RecoverFailed {
        session_id: String,
        error: Option<String>,
        /// Whether an environment can be repaired or a verified archive restored.
        recoverable: bool,
        retry_launch: bool,
    },
    /// A resume that moves a local checkout into an isolated workspace. The
    /// preflight already produced the receipt and the preview; this asks the
    /// person to agree to what travels before anything is stopped.
    ConvertRawCheckout {
        launch: Box<DashboardAction>,
        receipt: Box<mj_core::state::ResumeRepositorySourceReceipt>,
        preview: Box<mj_core::state::RawConversionPreview>,
        previous: Box<Mode>,
    },
    /// A Move left a verified checkpoint or a ready destination that needs an
    /// explicit same-destination retry. Resume with the source settings is
    /// deliberately hidden while queue admission may already have run.
    RecoverMove {
        operation: Box<MoveOperation>,
    },
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub(crate) enum DismissalIntent {
    DiscardSetup,
    CancelImport,
}

/// A confirmation dialog and its persistent standard-control state.
#[derive(Debug, Clone, PartialEq, Eq)]
pub(crate) struct ConfirmDialog {
    scroll: u16,
    max_scroll: std::cell::Cell<u16>,
    pub(crate) confirmation: Confirmation,
    /// The name the Sessions list shows for the session the confirmation is
    /// about. The body names the session by it, and falls back to the id
    /// when it is not set.
    pub(crate) session_name: Option<String>,
    pub(crate) form: RefCell<Dialog<DialogControl>>,
}

impl ConfirmDialog {
    pub(crate) fn new(confirmation: Confirmation) -> Self {
        Self {
            scroll: 0,
            max_scroll: std::cell::Cell::new(0),
            form: confirmation_form(&confirmation),
            confirmation,
            session_name: None,
        }
    }

    /// Names the session in the body by `name` rather than by its id.
    pub(crate) fn naming_session(mut self, name: &str) -> Self {
        self.session_name = Some(name.to_owned());
        self
    }

    /// Rebuilds the dialog's button focus state after `confirmation` changes
    /// its buttons (for example when suspend preflight arrives).
    pub(crate) fn refresh_form(&mut self) {
        self.form = confirmation_form(&self.confirmation);
    }
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub(crate) struct ImportProgress {
    pub(crate) cancellable: bool,
    pub(crate) session_title: String,
    pub(crate) step: usize,
    total: Option<usize>,
    pub(crate) message: String,
    last_updated: Instant,
    pub(crate) form: RefCell<Dialog<DialogControl>>,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub(crate) struct ImportBundleConfirmation {
    project_root: TextInput,
    managed_worktree: mj_core::state::ManagedWorktreeOptions,
    create_managed_worktree: bool,
    dirty_git_roots: Vec<String>,
    omitted_non_git_dirs: Vec<String>,
    scratch_git_roots: Vec<String>,
    pub(crate) form: RefCell<Dialog<DialogControl>>,
}

fn dialog_form(
    controls: &[DialogControl],
    initial: DialogControl,
) -> RefCell<Dialog<DialogControl>> {
    let mut form = Dialog::new();
    for id in controls {
        let kind = match id {
            DialogControl::Field => ControlKind::TextField,
            DialogControl::TargetList => ControlKind::ChoiceList {
                len: 0,
                selected: 0,
            },
            DialogControl::ImportManagedWorktree => ControlKind::Checkbox,
            _ => ControlKind::Button,
        };
        form.declare(*id, kind);
    }
    form.end_frame(initial);
    RefCell::new(form)
}

fn confirmation_form(confirmation: &Confirmation) -> RefCell<Dialog<DialogControl>> {
    let buttons = confirmation_buttons(confirmation);
    let mut form = Dialog::new();
    for index in 0..buttons.len() {
        form.declare(DialogControl::ConfirmButton(index), ControlKind::Button);
    }
    let initial = initial_confirmation_button(confirmation, &buttons);
    form.end_frame(DialogControl::ConfirmButton(initial));
    RefCell::new(form)
}

fn target_actions_form(
    target_count: usize,
    selected: usize,
    initial: DialogControl,
) -> RefCell<Dialog<DialogControl>> {
    let mut form = Dialog::new();
    form.declare(
        DialogControl::TargetList,
        ControlKind::ChoiceList {
            len: target_count,
            selected: selected.min(target_count.saturating_sub(1)),
        },
    );
    form.declare(DialogControl::TargetRename, ControlKind::Button);
    form.declare(DialogControl::TargetTest, ControlKind::Button);
    form.declare(DialogControl::TargetSettings, ControlKind::Button);
    form.end_frame(initial);
    RefCell::new(form)
}

fn sync_target_actions_form(dialog: &mut TargetActionsDialog) {
    let form = dialog.form.get_mut();
    form.declare(
        DialogControl::TargetList,
        ControlKind::ChoiceList {
            len: dialog.target_ids.len(),
            selected: dialog.target_index,
        },
    );
    form.declare(DialogControl::TargetRename, ControlKind::Button);
    form.declare_with_enabled(
        DialogControl::TargetTest,
        ControlKind::Button,
        dialog.testing.is_none(),
    );
    form.declare(DialogControl::TargetSettings, ControlKind::Button);
    form.end_frame(DialogControl::TargetList);
}

/// What one event did to a text-prompt dialog: a modal holding a single text
/// field with Cancel and Save.
pub(crate) enum TextPromptOutcome {
    /// Esc or Cancel. The dialog's owner decides where the cancel goes.
    Cancel,
    /// The dialog stays open, whether or not the event changed the value.
    Edited,
    /// Save was pressed on an empty value. The notice is already set; the
    /// dialog stays open.
    Rejected,
    /// Save was pressed on a value the dialog can act on. The owner builds
    /// its own action from it.
    Submit,
}

fn clear_dialog_form_geometry(form: &mut Dialog<DialogControl>) {
    // Keep declarations available for keyboard input while the modal is
    // clipped, but discard hitboxes and any in-flight mouse gesture.
    form.cancel_pointer();
    form.reset_geometry();
}

fn nested_repository_checkpoint_failure(error: &str) -> bool {
    error.contains(mj_core::archive::NESTED_REPOSITORY_CHECKPOINT_ERROR)
}

impl Confirmation {
    /// The session this confirmation is about, when it is about one.
    fn session_id(&self) -> Option<&str> {
        match self {
            Self::ConfigurationRepair { session_id, .. }
            | Self::CloseFailed { session_id, .. }
            | Self::SuspendInterrupt { session_id, .. }
            | Self::SuspendSession { session_id, .. }
            | Self::InterruptWork { session_id, .. }
            | Self::RestartContainer { session_id, .. }
            | Self::RestartAgent { session_id, .. }
            | Self::InterruptAll { session_id, .. }
            | Self::ForceDestroy { session_id, .. }
            | Self::DestroyStopped { session_id, .. }
            | Self::RecoverFailed { session_id, .. } => Some(session_id),
            Self::RepairRepositoryRemotes { .. }
            | Self::LaunchFailed { .. }
            | Self::ImportFailed { .. }
            | Self::Dismiss { .. }
            | Self::ConvertRawCheckout { .. }
            | Self::RecoverMove { .. }
            | Self::InstallMbx { .. } => None,
        }
    }
}

impl DashboardState {
    /// A confirmation dialog that names its session by the title the user
    /// sees in the session list, with the id only when the record is gone.
    pub(crate) fn confirm_dialog(&self, confirmation: Confirmation) -> ConfirmDialog {
        let name = confirmation
            .session_id()
            .and_then(|session_id| self.session_record(session_id))
            .map(|session| crate::render::session_name(session).to_owned());
        let dialog = ConfirmDialog::new(confirmation);
        match name {
            Some(name) => dialog.naming_session(&name),
            None => dialog,
        }
    }

    pub fn apply_web_access(&mut self, access: WebViewerAccess) {
        let Mode::Web(current) = &mut self.mode else {
            return;
        };
        if matches!(access, WebViewerAccess::Starting) {
            current.loading = true;
            current.reset_form();
            return;
        }
        let mut dialog = WebDialog::loading();
        dialog.loading = false;
        match access {
            WebViewerAccess::Starting => unreachable!(),
            WebViewerAccess::Ready {
                viewer_url,
                viewer_code,
                qr_login_url,
                fallback_reason,
                ..
            } => {
                dialog.viewer_url = Some(viewer_url);
                dialog.viewer_code = Some(viewer_code);
                dialog.fallback_reason = fallback_reason;
                if let Some(url) = qr_login_url {
                    match render_qr(&url) {
                        Ok(qr) => dialog.qr = Some(qr),
                        Err(error) => dialog.fallback_reason = Some(error),
                    }
                }
            }
            WebViewerAccess::Failed {
                address,
                message,
                port_conflict,
            } => {
                dialog.failed_address = Some(address);
                dialog.port_conflict = port_conflict;
                dialog.message = Some(message);
            }
            WebViewerAccess::Unavailable(message) => dialog.message = Some(message),
        }
        dialog.reset_form();
        self.mode = Mode::Web(dialog);
    }

    pub fn apply_web_listeners(&mut self, result: Result<Vec<WebListenerProcess>, String>) {
        let Mode::Web(dialog) = &mut self.mode else {
            return;
        };
        dialog.inspecting = false;
        match result {
            Ok(processes) => {
                dialog.inspection_message = processes.is_empty().then(|| "No visible listener was found. It may have exited, or your account may not have permission to inspect it. Retry or use another port.".into());
                dialog.listeners = processes;
                dialog.listener_index = 0;
            }
            Err(error) => dialog.inspection_message = Some(error),
        }
        dialog.reset_form();
    }

    pub fn apply_web_error(&mut self, error: String) {
        let Mode::Web(dialog) = &mut self.mode else {
            return;
        };
        dialog.loading = false;
        dialog.confirm_stop = None;
        dialog.inspection_message = Some(error.clone());
        if dialog.failed_address.is_none() {
            dialog.message = Some(error);
        }
        dialog.reset_form();
    }

    pub(crate) fn handle_web_event(
        &mut self,
        event: Event,
        mut dialog: WebDialog,
    ) -> DashboardAction {
        let result = dialog.form.get_mut().handle(&event);
        self.last_event_consumed.set(result.consumed);
        let interaction = result.action;
        let mut action = DashboardAction::None;
        match interaction {
            Some(Interaction::Cancel) if dialog.confirm_stop.is_some() => {
                dialog.confirm_stop = None;
                dialog.reset_form();
            }
            Some(Interaction::Cancel) => {
                self.cancel_modal();
                return DashboardAction::CancelWebAccess;
            }
            Some(Interaction::Activate(DialogControl::WebRetry)) if !dialog.loading => {
                action = DashboardAction::RecoverWebViewer(WebViewerRecovery::Retry);
            }
            Some(Interaction::Activate(DialogControl::WebAnotherPort)) if !dialog.loading => {
                action = DashboardAction::RecoverWebViewer(WebViewerRecovery::AnotherPort);
            }
            Some(Interaction::Activate(DialogControl::WebInspect)) if !dialog.inspecting => {
                dialog.inspecting = true;
                dialog.inspection_message = None;
                dialog.listeners.clear();
                dialog.reset_form();
                action = DashboardAction::InspectWebListener;
            }
            Some(Interaction::Activate(DialogControl::WebNextProcess))
                if !dialog.listeners.is_empty() =>
            {
                dialog.listener_index = (dialog.listener_index + 1) % dialog.listeners.len();
            }
            Some(Interaction::Activate(DialogControl::WebStop)) => {
                if let Some(process) = dialog.listeners.get(dialog.listener_index)
                    && process.stop_disabled_reason.is_none()
                {
                    dialog.confirm_stop = Some(process.clone());
                    dialog.reset_form();
                }
            }
            Some(Interaction::Activate(DialogControl::WebCancelStop)) => {
                dialog.confirm_stop = None;
                dialog.reset_form();
            }
            Some(Interaction::Activate(DialogControl::WebConfirmStop)) => {
                if let Some(process) = dialog.confirm_stop.take() {
                    action =
                        DashboardAction::RecoverWebViewer(WebViewerRecovery::StopAndRetry(process));
                }
            }
            _ => {}
        }
        if matches!(action, DashboardAction::RecoverWebViewer(_)) {
            dialog.loading = true;
            dialog.inspection_message = None;
            dialog.reset_form();
        }
        self.mode = Mode::Web(dialog);
        action
    }

    pub(crate) fn begin_profile_rename(&mut self) {
        use crate::render::quota_pools::QuotaRow;
        let Some(old_id) = self.selected_quota_row().and_then(|row| match row {
            QuotaRow::Lane(_, id) | QuotaRow::Profile(id) => Some(id),
            QuotaRow::Pool(key) => self
                .quota_pools()
                .into_iter()
                .flat_map(|provider| provider.pools)
                .find(|pool| pool.key == key && pool.members.len() == 1)
                .map(|pool| pool.members[0].id.clone()),
            QuotaRow::ProviderText(kind) => self
                .quota_pools()
                .into_iter()
                .find(|provider| provider.provider == kind && provider.text.len() == 1)
                .and_then(|provider| provider.text.into_iter().next())
                .map(|(id, _)| id),
        }) else {
            self.begin_settings_section("profiles", None);
            return;
        };
        self.mode = Mode::ConfigId(ConfigIdEditor {
            kind: ConfigEntryKind::Profile,
            return_to: None,
            value: TextInput::from_value(old_id.clone()).with_max_chars(64),
            old_id,
            form: dialog_form(
                &[
                    DialogControl::Field,
                    DialogControl::Cancel,
                    DialogControl::Save,
                ],
                DialogControl::Field,
            ),
        });
    }

    pub(crate) fn begin_target_actions(&mut self) {
        let preferred = self
            .capacity_details
            .values()
            .nth(self.capacity_index)
            .and_then(|detail| detail.reading.target_ids.first())
            .cloned();
        let target_ids = self.config.targets.keys().cloned().collect::<Vec<_>>();
        let target_index = preferred
            .as_ref()
            .and_then(|id| target_ids.iter().position(|candidate| candidate == id))
            .unwrap_or(0);
        let target_count = target_ids.len();
        self.mode = Mode::TargetActions(TargetActionsDialog {
            target_ids,
            target_index,
            form: target_actions_form(target_count, target_index, DialogControl::TargetList),
            testing: None,
            result: None,
        });
    }

    /// Whether the target-actions dialog is running a test right now.
    ///
    /// The cancel command answers over this dialog, which is the one modal it
    /// is allowed through, so both the availability gate and the dispatch arm
    /// ask this question.
    pub(crate) fn target_test_running(&self) -> bool {
        matches!(&self.mode, Mode::TargetActions(dialog) if dialog.testing.is_some())
    }

    /// Cancels the target test the dialog is running, if there is one.
    pub(crate) fn cancel_target_test(&mut self) -> Option<DashboardAction> {
        let Mode::TargetActions(dialog) = &mut self.mode else {
            return None;
        };
        dialog.testing.as_ref()?;
        dialog.testing = None;
        dialog.result = Some(("Target test".into(), Err("cancelled".into())));
        sync_target_actions_form(dialog);
        Some(DashboardAction::CancelTargetTest)
    }

    pub(crate) fn handle_target_actions_event(
        &mut self,
        event: Event,
        mut dialog: TargetActionsDialog,
    ) -> DashboardAction {
        // Preserve the convenient Up/Down target selection from the old
        // surface while letting the form own the selection metadata.
        if let Event::Key(key) = &event
            && matches!(key.kind, KeyEventKind::Press)
            && matches!(
                key.code,
                KeyCode::Up | KeyCode::Down | KeyCode::Char('j' | 'k')
            )
        {
            let form = dialog.form.get_mut();
            if !form.is_focused(DialogControl::TargetList) {
                form.focus(DialogControl::TargetList);
            }
        }
        // The field's kind carries its popup state, so it is re-declared on
        // every event before the form reads keys against it.
        let result = dialog.form.get_mut().handle(&event);
        self.last_event_consumed.set(result.consumed);
        let interaction = result.action;
        match interaction {
            Some(Interaction::Cancel) => {
                let cancel_test = dialog.testing.is_some();
                self.cancel_modal();
                if cancel_test {
                    return DashboardAction::CancelTargetTest;
                }
            }
            Some(Interaction::Select(DialogControl::TargetList, index)) => {
                dialog.target_index = index.min(dialog.target_ids.len().saturating_sub(1));
                self.mode = Mode::TargetActions(dialog);
            }
            Some(Interaction::Activate(control)) => {
                let Some(target_id) = dialog.target_ids.get(dialog.target_index).cloned() else {
                    self.cancel_modal();
                    return DashboardAction::None;
                };
                match control {
                    DialogControl::TargetSettings if dialog.testing.is_none() => {
                        self.begin_settings_section("targets", Some(&target_id));
                        return DashboardAction::None;
                    }
                    DialogControl::TargetRename => {
                        self.mode = Mode::ConfigId(ConfigIdEditor {
                            kind: ConfigEntryKind::Target,
                            return_to: Some(Box::new(dialog)),
                            value: TextInput::from_value(target_id.clone()).with_max_chars(64),
                            old_id: target_id,
                            form: dialog_form(
                                &[
                                    DialogControl::Field,
                                    DialogControl::Cancel,
                                    DialogControl::Save,
                                ],
                                DialogControl::Field,
                            ),
                        });
                        return DashboardAction::None;
                    }
                    DialogControl::TargetTest if dialog.testing.is_none() => {
                        dialog.testing = Some(target_id.clone());
                        dialog.result = None;
                        sync_target_actions_form(&mut dialog);
                        self.mode = Mode::TargetActions(dialog);
                        return DashboardAction::TestTarget { target_id };
                    }
                    _ => {}
                }
                self.mode = Mode::TargetActions(dialog);
            }
            _ => self.mode = Mode::TargetActions(dialog),
        }
        DashboardAction::None
    }

    /// Routes one event through a text-prompt dialog: the single text field,
    /// Cancel, and Save with the empty-value check both dialogs make. The
    /// caller keeps what only it knows: where a cancel goes and what a
    /// submitted value means.
    fn handle_text_prompt_event(
        &self,
        form: &mut Dialog<DialogControl>,
        value: &mut TextInput,
        event: &Event,
        empty_message: &str,
    ) -> TextPromptOutcome {
        let result = form.handle(event);
        self.last_event_consumed.set(result.consumed);
        match result.action {
            Some(Interaction::Cancel | Interaction::Activate(DialogControl::Cancel)) => {
                TextPromptOutcome::Cancel
            }
            Some(Interaction::Edit(DialogControl::Field, edit)) => {
                TextField::apply(value, edit);
                TextPromptOutcome::Edited
            }
            Some(Interaction::Activate(DialogControl::Field | DialogControl::Save)) => {
                if value.trim().is_empty() {
                    self.notices.set(empty_message);
                    TextPromptOutcome::Rejected
                } else {
                    TextPromptOutcome::Submit
                }
            }
            _ => TextPromptOutcome::Edited,
        }
    }

    pub(crate) fn handle_config_id_event(
        &mut self,
        event: Event,
        mut editor: ConfigIdEditor,
    ) -> DashboardAction {
        let outcome = self.handle_text_prompt_event(
            editor.form.get_mut(),
            &mut editor.value,
            &event,
            "Configuration ID cannot be empty.",
        );
        match outcome {
            TextPromptOutcome::Cancel => {
                // This editor can be reached from the target actions dialog,
                // which expects to come back when the rename is abandoned.
                if let Some(parent) = editor.return_to.take() {
                    self.mode = Mode::TargetActions(*parent);
                } else {
                    self.cancel_modal();
                }
            }
            TextPromptOutcome::Edited | TextPromptOutcome::Rejected => {
                self.mode = Mode::ConfigId(editor);
            }
            TextPromptOutcome::Submit => {
                self.cancel_modal();
                return match editor.kind {
                    ConfigEntryKind::Profile => DashboardAction::RenameProfile {
                        old_id: editor.old_id,
                        new_id: editor.value.into_value(),
                    },
                    ConfigEntryKind::Target => DashboardAction::RenameTarget {
                        old_id: editor.old_id,
                        new_id: editor.value.into_value(),
                    },
                };
            }
        }
        DashboardAction::None
    }

    pub fn apply_target_test(&mut self, target_id: String, result: Result<(), String>) {
        if let Mode::TargetActions(dialog) = &mut self.mode
            && dialog.testing.as_deref() == Some(&target_id)
        {
            dialog.testing = None;
            dialog.result = Some((target_id, result));
            sync_target_actions_form(dialog);
        }
    }

    pub fn show_repository_origin_dialog(
        &mut self,
        session_id: String,
        repository_id: String,
        missing_commit: String,
        archived_origin: String,
        configured_origin: String,
        launch: DashboardAction,
    ) {
        // This dialog is a result of the resume check. Moving the generation
        // on ends the check, so any other result sent under it is dropped
        // instead of replacing this dialog or launching behind it.
        self.invalidate_session_preflight();
        self.mode = Mode::RepositoryOrigin(RepositoryOriginDialog {
            session_id,
            repository_id,
            missing_commit,
            archived_origin,
            replacement: PathInput::new(),
            configured_origin,
            error: None,
            form: dialog_form(
                &[
                    DialogControl::Field,
                    DialogControl::Cancel,
                    DialogControl::Primary,
                ],
                DialogControl::Field,
            ),
            launch: Box::new(launch),
        });
    }

    pub fn apply_repository_origin_failure(&mut self, repository_id: &str, error: String) {
        if let Mode::RepositoryOrigin(dialog) = &mut self.mode
            && dialog.repository_id == repository_id
        {
            dialog.error = Some(error);
            dialog.form.get_mut().focus(DialogControl::Field);
        }
    }

    pub fn finish_resume_repository_preflight(&mut self) {
        self.cancel_modal();
    }

    pub(crate) fn handle_repository_origin_event(
        &mut self,
        event: Event,
        mut dialog: RepositoryOriginDialog,
    ) -> DashboardAction {
        // The field's kind carries its popup state, so it is re-declared on
        // every event before the form reads keys against it.
        let kind = dialog.replacement.control_kind();
        dialog.form.get_mut().declare(DialogControl::Field, kind);
        let result = dialog.form.get_mut().handle(&event);
        self.last_event_consumed.set(result.consumed);
        let interaction =
            match crate::wizards::route_path_completion(self, &mut dialog, result.action) {
                Ok(action) => {
                    self.mode = Mode::RepositoryOrigin(dialog);
                    return action;
                }
                Err(interaction) => interaction,
            };
        match interaction {
            Some(Interaction::Cancel) | Some(Interaction::Activate(DialogControl::Cancel)) => {
                self.cancel_modal();
            }
            Some(Interaction::Edit(DialogControl::Field, edit)) => {
                if PathField::apply(&mut dialog.replacement, edit) == EditOutcome::Changed {
                    dialog.error = None;
                }
                self.mode = Mode::RepositoryOrigin(dialog);
            }
            Some(Interaction::Activate(DialogControl::Field | DialogControl::Primary)) => {
                if dialog.replacement.trim().is_empty() {
                    dialog.error = Some("Enter the repository's new origin.".into());
                    dialog.form.get_mut().focus(DialogControl::Field);
                    self.mode = Mode::RepositoryOrigin(dialog);
                } else {
                    let action = DashboardAction::ReplaceResumeRepositoryOrigin {
                        session_id: dialog.session_id.clone(),
                        repository_id: dialog.repository_id.clone(),
                        replacement: dialog.replacement.to_string(),
                        launch: dialog.launch.clone(),
                    };
                    self.mode = Mode::RepositoryOrigin(dialog);
                    return action;
                }
            }
            _ => self.mode = Mode::RepositoryOrigin(dialog),
        }
        DashboardAction::None
    }

    /// Keep launch errors independent of the transient shared status line.
    ///
    /// The status line still said "Launching … via …" after a failure, since
    /// only a successful launch replaced it (launch finding R13-8). The
    /// failure replaces it now, with the dialog's own first sentence, while
    /// the details stay in the dialog.
    pub fn show_launch_failure(
        &mut self,
        error: impl Into<String>,
        retry: Option<DashboardAction>,
    ) {
        self.set_failure_notice("The session could not start.");
        let previous = Box::new(self.mode.clone());
        self.mode = Mode::Confirm(ConfirmDialog::new(Confirmation::LaunchFailed {
            error: error.into(),
            retry: retry.map(Box::new),
            previous,
        }));
    }

    /// Reports a failed import in a dialog that stays until dismissed. The
    /// footer gets only a short failure line; the details stay in the dialog.
    pub fn show_import_failure(&mut self, error: impl Into<String>) {
        self.set_failure_notice("The session import failed.");
        let previous = Box::new(self.mode.clone());
        self.mode = Mode::Confirm(ConfirmDialog::new(Confirmation::ImportFailed {
            error: error.into(),
            previous,
        }));
    }

    pub fn show_remote_repair_confirmation(
        &mut self,
        bundle_id: String,
        repairs: Vec<mj_core::local_git::LocalRemoteRepair>,
        retry: DashboardAction,
    ) {
        let previous = Box::new(self.mode.clone());
        let action = Box::new(DashboardAction::RepairRepositoryRemotes {
            bundle_id,
            repairs: repairs.clone(),
            retry: Box::new(retry),
        });
        self.mode = Mode::Confirm(ConfirmDialog::new(Confirmation::RepairRepositoryRemotes {
            action,
            repairs,
            previous,
        }));
    }

    /// Show the recovery choices after a checkpointed close could not finish.
    pub fn show_close_failure(&mut self, session_id: String, error: impl Into<String>) {
        self.mode = Mode::Confirm(self.confirm_dialog(Confirmation::CloseFailed {
            session_id,
            error: error.into(),
        }));
    }

    pub fn show_suspend_interrupt_confirmation(
        &mut self,
        session_id: String,
        error: impl Into<String>,
        consent: mj_core::suspend_consent::SuspendConsent,
    ) {
        self.mode = Mode::Confirm(self.confirm_dialog(Confirmation::SuspendInterrupt {
            session_id,
            error: error.into(),
            consent,
        }));
    }

    pub fn show_import_progress(&mut self, session_title: String) {
        self.mode = Mode::Importing(ImportProgress {
            cancellable: true,
            session_title,
            step: 1,
            total: None,
            message: "Locating native session…".into(),
            last_updated: Instant::now(),
            form: dialog_form(&[DialogControl::Cancel], DialogControl::Cancel),
        });
    }

    pub fn show_import_upload(&mut self) {
        if let Some(progress) = import_progress_mut(&mut self.mode) {
            progress.cancellable = true;
            progress.message = "Uploading archive…".into();
            progress.last_updated = Instant::now();
            self.mode = Mode::Importing(progress.clone());
        }
    }

    pub fn show_import_registration(&mut self) {
        if let Some(progress) = import_progress_mut(&mut self.mode) {
            progress.cancellable = false;
            progress.message = "Registering on the daemon — cannot be cancelled.".into();
            progress.last_updated = Instant::now();
            // An upload-cancel confirmation cannot outlive that upload phase.
            self.mode = Mode::Importing(progress.clone());
        }
    }

    pub fn update_import_progress(&mut self, step: usize, total: Option<usize>, message: String) {
        let Some(progress) = import_progress_mut(&mut self.mode) else {
            return;
        };
        progress.step = step;
        progress.total = total;
        progress.message = message;
        progress.last_updated = Instant::now();
    }

    pub fn show_import_bundle_confirmation(
        &mut self,
        dirty_git_roots: Vec<String>,
        omitted_non_git_dirs: Vec<String>,
        scratch_git_roots: Vec<String>,
        managed_worktree: mj_core::state::ManagedWorktreeOptions,
        recorded_root: std::path::PathBuf,
    ) {
        let mut form = dialog_form(
            &[
                DialogControl::Field,
                DialogControl::ImportCancel,
                DialogControl::ImportContinue,
            ],
            DialogControl::ImportContinue,
        );
        if managed_worktree.available {
            form.get_mut().declare_with_enabled(
                DialogControl::ImportManagedWorktree,
                ControlKind::Checkbox,
                true,
            );
        }
        self.mode = Mode::ConfirmImportBundle(ImportBundleConfirmation {
            project_root: TextInput::from_value(recorded_root.to_string_lossy().into_owned()),
            managed_worktree,
            create_managed_worktree: managed_worktree.default_create,
            dirty_git_roots,
            omitted_non_git_dirs,
            scratch_git_roots,
            form,
        });
    }

    /// Ask before a resume moves a local checkout into an isolated workspace.
    /// Cancelling returns to the wizard the preflight was started from.
    pub fn show_raw_conversion_confirmation(
        &mut self,
        launch: DashboardAction,
        receipt: mj_core::state::ResumeRepositorySourceReceipt,
        preview: mj_core::state::RawConversionPreview,
    ) {
        // This confirmation is a result of the resume check. Moving the
        // generation on ends the check, so any other result sent under it is
        // dropped instead of opening a second confirmation over this one.
        self.invalidate_session_preflight();
        let previous = Box::new(self.mode.clone());
        self.mode = Mode::Confirm(ConfirmDialog::new(Confirmation::ConvertRawCheckout {
            launch: Box::new(launch),
            receipt: Box::new(receipt),
            preview: Box::new(preview),
            previous,
        }));
    }

    pub fn finish_import(&mut self) {
        self.cancel_modal();
    }

    pub(crate) fn handle_import_progress_event(
        &mut self,
        event: Event,
        mut progress: ImportProgress,
    ) -> DashboardAction {
        if !progress.cancellable {
            self.mode = Mode::Importing(progress);
            return DashboardAction::None;
        }
        let result = progress.form.get_mut().handle(&event);
        self.last_event_consumed.set(result.consumed);
        let interaction = result.action;
        match interaction {
            Some(Interaction::Cancel) | Some(Interaction::Activate(DialogControl::Cancel)) => {
                self.mode = Mode::Confirm(ConfirmDialog::new(Confirmation::Dismiss {
                    mode: Box::new(Mode::Importing(progress)),
                    intent: DismissalIntent::CancelImport,
                }));
                DashboardAction::None
            }
            _ => {
                self.mode = Mode::Importing(progress);
                DashboardAction::None
            }
        }
    }

    pub(crate) fn begin_rename(&mut self) {
        let Some(session) = self.selected_session() else {
            return;
        };
        self.mode = Mode::Rename(RenameEditor {
            session_id: session.id.clone(),
            session_name: crate::render::session_name(session).to_owned(),
            title: TextInput::from_value(session.given_name().unwrap_or_default().to_owned())
                .with_max_chars(64),
            form: dialog_form(
                &[
                    DialogControl::Field,
                    DialogControl::Cancel,
                    DialogControl::Save,
                ],
                DialogControl::Field,
            ),
        });
    }

    pub(crate) fn begin_notice_log(&mut self) {
        self.mode = Mode::NoticeLog(NoticeLogDialog {
            scroll: 0,
            max_scroll: std::cell::Cell::new(0),
            form: RefCell::new(Dialog::default()),
        });
    }

    pub(crate) fn handle_notice_log_event(
        &mut self,
        event: Event,
        mut dialog: NoticeLogDialog,
    ) -> DashboardAction {
        let last = dialog.max_scroll.get();
        if let Event::Key(key) = &event
            && key.kind != KeyEventKind::Release
        {
            let scrolled = match key.code {
                KeyCode::Down | KeyCode::Char('j') => Some(dialog.scroll.saturating_add(1)),
                KeyCode::Up | KeyCode::Char('k') => Some(dialog.scroll.saturating_sub(1)),
                KeyCode::PageDown => Some(dialog.scroll.saturating_add(10)),
                KeyCode::PageUp => Some(dialog.scroll.saturating_sub(10)),
                KeyCode::Home => Some(0),
                KeyCode::End => Some(last),
                _ => None,
            };
            if let Some(scroll) = scrolled {
                dialog.scroll = scroll.min(last);
                self.record_event_handled();
                self.mode = Mode::NoticeLog(dialog);
                return DashboardAction::None;
            }
        }
        let result = dialog.form.get_mut().handle(&event);
        self.last_event_consumed.set(result.consumed);
        match result.action {
            Some(Interaction::Cancel)
            | Some(Interaction::Activate(DialogControl::NoticeLogClose)) => {
                self.cancel_modal();
            }
            _ => self.mode = Mode::NoticeLog(dialog),
        }
        DashboardAction::None
    }

    pub(crate) fn handle_session_cpu_report_event(
        &mut self,
        event: Event,
        mut dialog: SessionCpuReportDialog,
    ) -> DashboardAction {
        let groups = crate::session_cpu_report::report_groups(self, dialog.metric.get());
        let group_index = reconcile_session_cpu_report(self, &dialog, &groups);
        if let Event::Key(key) = &event
            && matches!(key.kind, KeyEventKind::Press | KeyEventKind::Repeat)
        {
            let tab_step = match key.code {
                KeyCode::Left => Some(-1isize),
                KeyCode::Right => Some(1),
                _ => None,
            };
            if let Some(step) = tab_step
                && groups.len() > 1
            {
                let current = group_index.unwrap_or(0) as isize;
                let next = (current + step).rem_euclid(groups.len() as isize) as usize;
                switch_session_cpu_report_tab(&dialog, &groups, next);
                self.record_event_handled();
                self.mode = Mode::SessionCpuReport(dialog);
                return DashboardAction::None;
            }
            let row_delta = match key.code {
                KeyCode::Down | KeyCode::Char('j') => Some(1isize),
                KeyCode::Up | KeyCode::Char('k') => Some(-1),
                KeyCode::PageDown => Some(10),
                KeyCode::PageUp => Some(-10),
                KeyCode::Home => Some(isize::MIN),
                KeyCode::End => Some(isize::MAX),
                _ => None,
            };
            if let (Some(delta), Some(group_index)) = (row_delta, group_index) {
                move_session_cpu_report_selection(&dialog, &groups[group_index], delta);
                self.record_event_handled();
                self.mode = Mode::SessionCpuReport(dialog);
                return DashboardAction::None;
            }
            if key.code == KeyCode::Enter {
                let focused = dialog.form.borrow().focused();
                match focused {
                    Some(DialogControl::SessionCpuReportTabs) => {
                        dialog
                            .form
                            .get_mut()
                            .focus(DialogControl::SessionCpuReportRows);
                        self.record_event_handled();
                        self.mode = Mode::SessionCpuReport(dialog);
                        return DashboardAction::None;
                    }
                    Some(
                        DialogControl::SessionCpuReportClose
                        | DialogControl::SessionCpuReportHourly
                        | DialogControl::SessionCpuReportRecent,
                    ) => {}
                    Some(DialogControl::SessionCpuReportRows) | None => {
                        if let Some(session_id) = dialog.selected_session_id.borrow().clone() {
                            self.record_event_handled();
                            return self.focus_session_from_cpu_report(&session_id);
                        }
                    }
                    _ => {}
                }
            }
        }
        let result = dialog.form.get_mut().handle(&event);
        self.last_event_consumed.set(result.consumed);
        match result.action {
            Some(Interaction::Cancel)
            | Some(Interaction::Activate(DialogControl::SessionCpuReportClose)) => {
                self.cancel_modal();
            }
            Some(Interaction::Select(DialogControl::SessionCpuReportTabs, index)) => {
                switch_session_cpu_report_tab(&dialog, &groups, index);
                self.mode = Mode::SessionCpuReport(dialog);
            }
            Some(Interaction::Activate(DialogControl::SessionCpuReportHourly)) => {
                dialog
                    .metric
                    .set(crate::session_cpu_report::CpuMetric::Hourly);
                self.mode = Mode::SessionCpuReport(dialog);
            }
            Some(Interaction::Activate(DialogControl::SessionCpuReportRecent)) => {
                dialog
                    .metric
                    .set(crate::session_cpu_report::CpuMetric::Recent);
                self.mode = Mode::SessionCpuReport(dialog);
            }
            Some(Interaction::Activate(DialogControl::SessionCpuReportTabs)) => {
                dialog
                    .form
                    .get_mut()
                    .focus(DialogControl::SessionCpuReportRows);
                self.mode = Mode::SessionCpuReport(dialog);
            }
            Some(Interaction::Select(DialogControl::SessionCpuReportRows, index)) => {
                if let Some(group_index) = group_index {
                    select_session_cpu_report_row(&dialog, &groups[group_index], index);
                }
                self.mode = Mode::SessionCpuReport(dialog);
            }
            Some(Interaction::Activate(DialogControl::SessionCpuReportRows)) => {
                let selection = dialog
                    .form
                    .borrow()
                    .selected(DialogControl::SessionCpuReportRows)
                    .unwrap_or_else(|| dialog.selected_row.get());
                if let Some(group_index) = group_index {
                    select_session_cpu_report_row(&dialog, &groups[group_index], selection);
                }
                if let Some(session_id) = dialog.selected_session_id.borrow().clone() {
                    return self.focus_session_from_cpu_report(&session_id);
                }
                self.mode = Mode::SessionCpuReport(dialog);
            }
            _ => self.mode = Mode::SessionCpuReport(dialog),
        }
        DashboardAction::None
    }

    /// Opens the changed-files overlay for the selected session and asks the
    /// host to read its checkout, so the list is fresh even when a row was
    /// probed a while ago.
    pub(crate) fn begin_changed_files(&mut self) -> DashboardAction {
        let Some(session_id) = self.selected_session().map(|session| session.id.clone()) else {
            return DashboardAction::None;
        };
        self.mode = Mode::ChangedFiles(ChangedFilesDialog {
            session_id: session_id.clone(),
            scroll: 0,
            form: RefCell::new(Dialog::default()),
        });
        self.request_git_probe(&session_id)
    }

    pub(crate) fn handle_changed_files_event(
        &mut self,
        event: Event,
        mut dialog: ChangedFilesDialog,
    ) -> DashboardAction {
        let files = self
            .git_status
            .get(&dialog.session_id)
            .and_then(|status| status.as_ref().ok())
            .map_or(0, |status| status.changed.len());
        if let Event::Key(key) = &event
            && key.kind != KeyEventKind::Release
        {
            let last = files.saturating_sub(1);
            let scrolled = match key.code {
                KeyCode::Down | KeyCode::Char('j') => Some(dialog.scroll.saturating_add(1)),
                KeyCode::Up | KeyCode::Char('k') => Some(dialog.scroll.saturating_sub(1)),
                KeyCode::PageDown => Some(dialog.scroll.saturating_add(10)),
                KeyCode::PageUp => Some(dialog.scroll.saturating_sub(10)),
                KeyCode::Home => Some(0),
                KeyCode::End => Some(last),
                KeyCode::Char('r') => {
                    let session_id = dialog.session_id.clone();
                    self.mode = Mode::ChangedFiles(dialog);
                    return self.request_git_probe(&session_id);
                }
                _ => None,
            };
            if let Some(scroll) = scrolled {
                dialog.scroll = scroll.min(last);
                self.record_event_handled();
                self.mode = Mode::ChangedFiles(dialog);
                return DashboardAction::None;
            }
        }
        let result = dialog.form.get_mut().handle(&event);
        self.last_event_consumed.set(result.consumed);
        match result.action {
            Some(Interaction::Cancel)
            | Some(Interaction::Activate(DialogControl::ChangedFilesClose)) => {
                self.cancel_modal();
            }
            Some(Interaction::Activate(DialogControl::ChangedFilesRefresh)) => {
                let session_id = dialog.session_id.clone();
                self.mode = Mode::ChangedFiles(dialog);
                return self.request_git_probe(&session_id);
            }
            _ => self.mode = Mode::ChangedFiles(dialog),
        }
        DashboardAction::None
    }

    pub(crate) fn handle_rename_event(
        &mut self,
        event: Event,
        mut editor: RenameEditor,
    ) -> DashboardAction {
        let outcome = self.handle_text_prompt_event(
            editor.form.get_mut(),
            &mut editor.title,
            &event,
            "Session name cannot be empty.",
        );
        match outcome {
            TextPromptOutcome::Cancel => self.cancel_modal(),
            TextPromptOutcome::Edited => self.mode = Mode::Rename(editor),
            TextPromptOutcome::Rejected => {
                // Put the caret back where the missing name has to be typed.
                editor.form.get_mut().focus(DialogControl::Field);
                self.mode = Mode::Rename(editor);
            }
            TextPromptOutcome::Submit => {
                self.cancel_modal();
                return DashboardAction::RenameSession {
                    session_id: editor.session_id,
                    title: editor.title.into_value(),
                };
            }
        }
        DashboardAction::None
    }

    pub(crate) fn handle_import_bundle_event(
        &mut self,
        event: Event,
        mut confirmation: ImportBundleConfirmation,
    ) -> DashboardAction {
        let result = confirmation.form.get_mut().handle(&event);
        self.last_event_consumed.set(result.consumed);
        let interaction = result.action;
        match interaction {
            Some(Interaction::Cancel)
            | Some(Interaction::Activate(DialogControl::ImportCancel)) => {
                return DashboardAction::ConfirmImportBundle {
                    project_root: confirmation.project_root.value().into(),
                    create_managed_worktree: None,
                    accepted: false,
                };
            }
            Some(Interaction::Toggle(DialogControl::ImportManagedWorktree)) => {
                if confirmation.managed_worktree.available {
                    confirmation.create_managed_worktree = !confirmation.create_managed_worktree;
                }
                self.mode = Mode::ConfirmImportBundle(confirmation);
            }
            Some(Interaction::Activate(DialogControl::ImportContinue)) => {
                return DashboardAction::ConfirmImportBundle {
                    create_managed_worktree: Some(
                        confirmation.managed_worktree.available
                            && confirmation.create_managed_worktree,
                    ),
                    project_root: confirmation.project_root.value().into(),
                    accepted: true,
                };
            }
            Some(Interaction::Edit(DialogControl::Field, edit)) => {
                TextField::apply(&mut confirmation.project_root, edit);
                self.mode = Mode::ConfirmImportBundle(confirmation);
            }
            _ => self.mode = Mode::ConfirmImportBundle(confirmation),
        }
        DashboardAction::None
    }

    pub(crate) fn handle_confirmation_event(
        &mut self,
        event: Event,
        mut dialog: ConfirmDialog,
    ) -> DashboardAction {
        // Every button has a letter, derived from its label by
        // `confirmation_accelerators`, so a confirmation never needs Tab.
        if let Event::Key(key) = &event
            && key.kind != crossterm::event::KeyEventKind::Release
            && !key.modifiers.intersects(
                crossterm::event::KeyModifiers::CONTROL | crossterm::event::KeyModifiers::ALT,
            )
            && let crossterm::event::KeyCode::Char(letter) = key.code
        {
            if letter.eq_ignore_ascii_case(&'v')
                && let Confirmation::SuspendSession {
                    viewing_all_untracked,
                    ..
                } = &mut dialog.confirmation
            {
                *viewing_all_untracked = !*viewing_all_untracked;
                self.mode = Mode::Confirm(dialog);
                return DashboardAction::None;
            }
            let buttons = crate::dialogs::render::confirmation_buttons(&dialog.confirmation);
            let accelerators = crate::dialogs::render::confirmation_accelerators(&buttons);
            if let Some(index) = accelerators
                .iter()
                .position(|accelerator| *accelerator == letter.to_ascii_lowercase())
            {
                return self.activate_confirmation_button(dialog.confirmation, index);
            }
        }
        if matches!(
            dialog.confirmation,
            Confirmation::ConfigurationRepair { .. }
                | Confirmation::LaunchFailed { .. }
                | Confirmation::ImportFailed { .. }
                | Confirmation::RepairRepositoryRemotes { .. }
                | Confirmation::ConvertRawCheckout { .. }
                | Confirmation::SuspendSession { .. }
        ) && let Event::Key(key) = &event
            && key.kind != crossterm::event::KeyEventKind::Release
        {
            match key.code {
                crossterm::event::KeyCode::PageDown => {
                    dialog.scroll = dialog.scroll.saturating_add(5).min(dialog.max_scroll.get())
                }
                crossterm::event::KeyCode::PageUp => {
                    dialog.scroll = dialog.scroll.saturating_sub(5)
                }
                crossterm::event::KeyCode::Home => dialog.scroll = 0,
                _ => return self.handle_confirmation_controls(dialog, event),
            }
            self.mode = Mode::Confirm(dialog);
            return DashboardAction::None;
        }
        self.handle_confirmation_controls(dialog, event)
    }

    fn handle_confirmation_controls(
        &mut self,
        mut dialog: ConfirmDialog,
        event: Event,
    ) -> DashboardAction {
        // The field's kind carries its popup state, so it is re-declared on
        // every event before the form reads keys against it.
        let result = dialog.form.get_mut().handle(&event);
        self.last_event_consumed.set(result.consumed);
        let interaction = result.action;
        match interaction {
            Some(Interaction::Cancel) => match dialog.confirmation {
                Confirmation::Dismiss { mode, .. }
                | Confirmation::RepairRepositoryRemotes { previous: mode, .. }
                | Confirmation::ConfigurationRepair { previous: mode, .. }
                | Confirmation::LaunchFailed { previous: mode, .. }
                | Confirmation::ImportFailed { previous: mode, .. }
                | Confirmation::InstallMbx { previous: mode, .. }
                | Confirmation::ConvertRawCheckout { previous: mode, .. } => {
                    self.restore_dismissed_mode(mode);
                }
                Confirmation::DestroyStopped { reopen, .. } => {
                    self.restore_after_confirmation(reopen);
                }
                _ => self.cancel_modal(),
            },
            Some(Interaction::Activate(DialogControl::ConfirmButton(index))) => {
                return self.activate_confirmation_button(dialog.confirmation, index);
            }
            _ => self.mode = Mode::Confirm(dialog),
        }
        DashboardAction::None
    }

    /// Runs the button at `index` of `confirmation_buttons`, where index 0 is always Cancel.
    fn activate_confirmation_button(
        &mut self,
        confirmation: Confirmation,
        index: usize,
    ) -> DashboardAction {
        match (confirmation, index) {
            (
                Confirmation::ConfigurationRepair {
                    session_id,
                    previous,
                    ..
                },
                index,
            ) => {
                self.restore_dismissed_mode(previous);
                match index {
                    1 => DashboardAction::Open { session_id },
                    2 => {
                        self.begin_setup();
                        DashboardAction::None
                    }
                    _ => DashboardAction::None,
                }
            }

            (
                Confirmation::RepairRepositoryRemotes {
                    action, previous, ..
                },
                index,
            ) => {
                self.restore_dismissed_mode(previous);
                if index == 1 {
                    *action
                } else {
                    DashboardAction::None
                }
            }
            (Confirmation::ImportFailed { previous, .. }, _) => {
                self.restore_dismissed_mode(previous);
                DashboardAction::None
            }
            (
                Confirmation::LaunchFailed {
                    retry, previous, ..
                },
                index,
            ) => {
                self.restore_dismissed_mode(previous);
                if (retry.is_some() && index == 2) || (retry.is_none() && index == 1) {
                    self.begin_setup();
                    DashboardAction::None
                } else if index == 1 {
                    let retry = retry.map(|action| *action).unwrap_or(DashboardAction::None);
                    // A retried restore holds its archive as the wizard's
                    // Resume does, so reopening the archive cannot start a
                    // second restore beside it.
                    if let DashboardAction::RestoreArchivedSession { wiki_id, .. } = &retry
                        && !self.claim_archive_restore(wiki_id)
                    {
                        return DashboardAction::None;
                    }
                    retry
                } else {
                    DashboardAction::None
                }
            }
            (
                Confirmation::InstallMbx {
                    generation,
                    key,
                    machine_id,
                    machine,
                    previous,
                    ..
                },
                index,
            ) => {
                self.restore_dismissed_mode(previous);
                if index == 1 {
                    DashboardAction::InstallMbx {
                        generation,
                        key,
                        machine_id,
                        machine,
                    }
                } else {
                    DashboardAction::None
                }
            }
            (Confirmation::Dismiss { mode, intent: _ }, 0) => self.restore_dismissed_mode(mode),
            (Confirmation::Dismiss { intent, .. }, 1) => {
                self.cancel_modal();
                match intent {
                    DismissalIntent::DiscardSetup => DashboardAction::None,
                    DismissalIntent::CancelImport => DashboardAction::CancelImport,
                }
            }
            (
                Confirmation::ConvertRawCheckout {
                    launch,
                    receipt,
                    previous,
                    ..
                },
                index,
            ) => {
                if index == 1 {
                    self.cancel_modal();
                    DashboardAction::ConfirmRawConversion { launch, receipt }
                } else {
                    self.restore_dismissed_mode(previous)
                }
            }
            (Confirmation::ForceDestroy { session_id }, 1) => {
                self.cancel_modal();
                DashboardAction::ForceDestroy { session_id }
            }
            (Confirmation::DestroyStopped { session_id, reopen }, 1) => {
                self.restore_after_confirmation(reopen);
                DashboardAction::DestroyStopped { session_id }
            }
            (
                Confirmation::SuspendInterrupt {
                    session_id,
                    mut consent,
                    ..
                },
                index,
            ) => {
                self.cancel_modal();
                if index == 0 {
                    DashboardAction::None
                } else {
                    if index == 2 {
                        consent.interrupt = true;
                    }
                    DashboardAction::Suspend {
                        session_id,
                        consent,
                    }
                }
            }
            (Confirmation::CloseFailed { session_id, .. }, 1) => {
                self.cancel_modal();
                DashboardAction::Suspend {
                    session_id,
                    consent: mj_core::suspend_consent::SuspendConsent::default(),
                }
            }
            (Confirmation::CloseFailed { session_id, .. }, 2) => {
                self.cancel_modal();
                DashboardAction::Suspend {
                    session_id,
                    consent: mj_core::suspend_consent::SuspendConsent {
                        without_checkpoint: true,
                        confirm_no_checkpoint: true,
                        history_only: false,
                        ..Default::default()
                    },
                }
            }
            (
                Confirmation::SuspendSession {
                    confirming_history_only: true,
                    confirming_discard_all_untracked: false,
                    session_id,
                    preflight,
                    ..
                },
                1,
            ) => {
                self.cancel_modal();
                DashboardAction::Suspend {
                    session_id,
                    consent: mj_core::suspend_consent::SuspendConsent {
                        history_only: true,
                        interrupt: preflight.as_ref().is_some_and(|p| p.interrupting),
                        ..Default::default()
                    },
                }
            }
            (
                mut confirmation @ Confirmation::SuspendSession {
                    confirming_history_only: true,
                    confirming_discard_all_untracked: false,
                    ..
                },
                0,
            ) => {
                if let Confirmation::SuspendSession {
                    confirming_history_only,
                    ..
                } = &mut confirmation
                {
                    *confirming_history_only = false;
                }
                self.mode = Mode::Confirm(ConfirmDialog::new(confirmation));
                DashboardAction::None
            }
            (
                Confirmation::SuspendSession {
                    session_id,
                    request_id,
                    preflight: Some(preflight),
                    can_prompt,
                    child_warning_titles,
                    ..
                },
                index,
            ) if preflight.has_blockers() && index != 0 => {
                let fixing = preflight.has_auto_fixable_blockers() && index == 1;
                if fixing {
                    self.mode = Mode::Confirm(ConfirmDialog::new(Confirmation::SuspendSession {
                        session_id: session_id.clone(),
                        request_id,
                        child_warning_titles,
                        preflight: None,
                        viewing_all_untracked: false,
                        can_prompt,
                        resolving_blockers: true,
                        confirming_history_only: false,
                        confirming_discard_all_untracked: false,
                    }));
                    DashboardAction::ResolveSuspendBlockers {
                        session_id,
                        request_id,
                    }
                } else if can_prompt
                    && index
                        == if preflight.has_auto_fixable_blockers() {
                            2
                        } else {
                            1
                        }
                {
                    self.cancel_modal();
                    DashboardAction::PromptSession {
                        session_id,
                        text: mj_core::suspend_consent::format_blocker_cleanup_prompt(
                            &preflight.blockers,
                        ),
                    }
                } else {
                    self.mode = Mode::Confirm(ConfirmDialog::new(Confirmation::SuspendSession {
                        session_id,
                        request_id,
                        preflight: Some(preflight),
                        can_prompt,
                        child_warning_titles,
                        viewing_all_untracked: false,
                        resolving_blockers: false,
                        confirming_history_only: true,
                        confirming_discard_all_untracked: false,
                    }));
                    DashboardAction::None
                }
            }
            (
                Confirmation::SuspendSession {
                    confirming_discard_all_untracked: true,
                    session_id,
                    preflight: Some(preflight),
                    ..
                },
                1,
            ) => {
                self.cancel_modal();
                let mut consent = preflight.shown_consent();
                consent.discard_untracked = mj_core::suspend_consent::UntrackedConsent::Any;
                DashboardAction::Suspend {
                    session_id,
                    consent,
                }
            }
            (
                mut confirmation @ Confirmation::SuspendSession {
                    confirming_discard_all_untracked: true,
                    ..
                },
                0,
            ) => {
                if let Confirmation::SuspendSession {
                    confirming_discard_all_untracked,
                    ..
                } = &mut confirmation
                {
                    *confirming_discard_all_untracked = false;
                }
                self.mode = Mode::Confirm(ConfirmDialog::new(confirmation));
                DashboardAction::None
            }
            (
                mut confirmation @ Confirmation::SuspendSession {
                    preflight: Some(_),
                    confirming_discard_all_untracked: false,
                    ..
                },
                1,
            ) if matches!(&confirmation, Confirmation::SuspendSession { preflight: Some(p), .. } if !p.has_blockers() && p.has_unreadable_untracked()) =>
            {
                if let Confirmation::SuspendSession {
                    confirming_discard_all_untracked,
                    ..
                } = &mut confirmation
                {
                    *confirming_discard_all_untracked = true;
                }
                self.mode = Mode::Confirm(ConfirmDialog::new(confirmation));
                DashboardAction::None
            }
            (
                Confirmation::SuspendSession {
                    session_id,
                    preflight: Some(preflight),
                    ..
                },
                1,
            ) if !preflight.has_blockers() => {
                self.cancel_modal();
                let consent = preflight.shown_consent();
                DashboardAction::Suspend {
                    session_id,
                    consent,
                }
            }
            (Confirmation::RestartAgent { session_id, .. }, 1) => {
                self.cancel_modal();
                DashboardAction::RestartSession {
                    session_id,
                    acknowledge_container_recreation: false,
                }
            }
            (
                Confirmation::RestartContainer {
                    session_id,
                    upgrade_only: false,
                    ..
                },
                1,
            ) => {
                self.cancel_modal();
                DashboardAction::RestartSession {
                    session_id,
                    acknowledge_container_recreation: false,
                }
            }
            (
                Confirmation::RestartContainer {
                    preview,
                    upgrade_only,
                    ..
                },
                index,
            ) if index == if upgrade_only { 1 } else { 2 } => {
                self.cancel_modal();
                DashboardAction::UpgradeContainer(mj_core::state::ContainerUpgradeRequest {
                    selection: preview,
                    acknowledge_writable_layer_loss: true,
                })
            }
            (
                Confirmation::InterruptWork {
                    session_id,
                    restart,
                },
                1,
            ) => {
                self.cancel_modal();
                if restart {
                    DashboardAction::RestartSession {
                        session_id,
                        acknowledge_container_recreation: false,
                    }
                } else {
                    DashboardAction::Suspend {
                        session_id,
                        consent: mj_core::suspend_consent::SuspendConsent {
                            interrupt: true,
                            ..Default::default()
                        },
                    }
                }
            }
            (Confirmation::InterruptAll { session_id, .. }, 1) => {
                self.cancel_modal();
                DashboardAction::InterruptAll { session_id }
            }
            (Confirmation::RecoverFailed { session_id, .. }, 1) => {
                self.cancel_modal();
                self.focus = crate::Focus::Prompt;
                DashboardAction::Open { session_id }
            }
            (Confirmation::RecoverFailed { session_id, .. }, 2) => {
                self.cancel_modal();
                self.begin_resume_for(&session_id)
            }
            (Confirmation::RecoverMove { operation }, 2) => {
                self.cancel_modal();
                DashboardAction::RetryMove { operation }
            }
            (Confirmation::RecoverMove { operation }, 3) => {
                self.cancel_modal();
                DashboardAction::ResumeMove { operation }
            }
            (Confirmation::RecoverMove { operation }, 4)
                if operation.awaits_worker_reload() && !operation.queue_admission_started =>
            {
                self.cancel_modal();
                DashboardAction::CancelMove {
                    session_id: operation.selection.session_id.clone(),
                    operation_id: operation.operation_id.clone(),
                }
            }
            (Confirmation::DestroyStopped { reopen, .. }, _) => {
                self.restore_after_confirmation(reopen);
                DashboardAction::None
            }
            _ => {
                self.cancel_modal();
                DashboardAction::None
            }
        }
    }

    fn restore_dismissed_mode(&mut self, mode: Box<Mode>) -> DashboardAction {
        self.mode = *mode;
        DashboardAction::None
    }

    /// Returns to the resume dialog a confirmation interrupted, or to the
    /// dashboard when the confirmation did not come from one.
    fn restore_after_confirmation(&mut self, reopen: Option<Box<crate::resume::ResumeDialog>>) {
        match reopen {
            Some(dialog) => {
                self.mode = Mode::ResumeDialog(*dialog);
                self.rebuild_resume_rows();
            }
            None => self.cancel_modal(),
        }
    }
}

impl crate::wizards::CompletesPaths for RepositoryOriginDialog {
    /// The replacement origin may be a URL, so it completes only while it
    /// reads as a path on the controller.
    fn focused_path_input(
        &mut self,
        _dashboard: &DashboardState,
    ) -> Option<(
        &mut PathInput,
        mj_core::path_completion::CompletionHost,
        mj_core::path_completion::CompletionKind,
    )> {
        if !self.form.borrow().is_focused(DialogControl::Field)
            || !mj_core::path_completion::looks_like_path(self.replacement.value())
        {
            return None;
        }
        Some((
            &mut self.replacement,
            mj_core::path_completion::CompletionHost::Local,
            mj_core::path_completion::CompletionKind::Directories,
        ))
    }

    fn dismiss_unfocused_completions(&mut self) {
        if !self.form.borrow().is_focused(DialogControl::Field) {
            self.replacement.dismiss_completion();
        }
    }
}

fn reconcile_session_cpu_report(
    dashboard: &DashboardState,
    dialog: &SessionCpuReportDialog,
    groups: &[crate::session_cpu_report::MachineReport],
) -> Option<usize> {
    if groups.is_empty() {
        *dialog.machine_key.borrow_mut() = None;
        *dialog.selected_session_id.borrow_mut() = None;
        dialog.selected_row.set(0);
        return None;
    }

    let remembered_key = dialog.machine_key.borrow().clone();
    let dashboard_selection = dashboard.selected_session_id().map(str::to_owned);
    let group_index = remembered_key
        .as_deref()
        .and_then(|key| groups.iter().position(|group| group.key == key))
        .or_else(|| {
            remembered_key
                .is_none()
                .then(|| {
                    dashboard_selection.as_deref().and_then(|selected| {
                        groups.iter().position(|group| {
                            group.session_ids.iter().any(|session| session == selected)
                        })
                    })
                })
                .flatten()
        })
        .unwrap_or(0);
    let group = &groups[group_index];
    *dialog.machine_key.borrow_mut() = Some(group.key.clone());

    let previous_row = dialog.selected_row.get();
    let stored_selection = dialog.selected_session_id.borrow().clone();
    let row_index = stored_selection
        .as_deref()
        .and_then(|selected| group.session_ids.iter().position(|id| id == selected))
        .or_else(|| {
            (stored_selection.is_none())
                .then(|| {
                    dashboard_selection
                        .as_deref()
                        .and_then(|selected| group.session_ids.iter().position(|id| id == selected))
                })
                .flatten()
        })
        .unwrap_or_else(|| previous_row.min(group.session_ids.len().saturating_sub(1)));
    *dialog.selected_session_id.borrow_mut() = group.session_ids.get(row_index).cloned();
    dialog.selected_row.set(row_index);
    dialog
        .form
        .borrow_mut()
        .set_selected(DialogControl::SessionCpuReportRows, row_index);
    Some(group_index)
}

fn switch_session_cpu_report_tab(
    dialog: &SessionCpuReportDialog,
    groups: &[crate::session_cpu_report::MachineReport],
    index: usize,
) {
    let Some(group) = groups.get(index) else {
        return;
    };
    *dialog.machine_key.borrow_mut() = Some(group.key.clone());
    dialog.selected_row.set(0);
    *dialog.selected_session_id.borrow_mut() = group.session_ids.first().cloned();
    let mut form = dialog.form.borrow_mut();
    form.set_selected(DialogControl::SessionCpuReportRows, 0);
    form.focus(DialogControl::SessionCpuReportRows);
}

fn move_session_cpu_report_selection(
    dialog: &SessionCpuReportDialog,
    group: &crate::session_cpu_report::MachineReport,
    delta: isize,
) {
    let last = group.session_ids.len().saturating_sub(1);
    let selected = match delta {
        isize::MIN => 0,
        isize::MAX => last,
        delta if delta < 0 => dialog
            .selected_row
            .get()
            .saturating_sub(delta.unsigned_abs()),
        delta => dialog
            .selected_row
            .get()
            .saturating_add(delta.unsigned_abs())
            .min(last),
    };
    select_session_cpu_report_row(dialog, group, selected);
}

fn select_session_cpu_report_row(
    dialog: &SessionCpuReportDialog,
    group: &crate::session_cpu_report::MachineReport,
    index: usize,
) {
    let Some(session_id) = group.session_ids.get(index).cloned() else {
        return;
    };
    dialog.selected_row.set(index);
    *dialog.selected_session_id.borrow_mut() = Some(session_id);
    let mut form = dialog.form.borrow_mut();
    form.set_selected(DialogControl::SessionCpuReportRows, index);
    form.focus(DialogControl::SessionCpuReportRows);
}

impl DashboardState {
    pub fn show_container_upgrade_preview(
        &mut self,
        preview: mj_core::state::ContainerUpgradePreview,
        upgrade_only: bool,
    ) {
        if !preview.available {
            if upgrade_only {
                self.set_notice("The container already uses the selected image.");
            } else {
                self.show_normal_restart(preview.session_id);
            }
            return;
        }
        self.mode = crate::Mode::Confirm(ConfirmDialog::new(Confirmation::RestartContainer {
            session_id: preview.session_id.clone(),
            preview,
            upgrade_only,
        }));
    }
}

impl DashboardState {
    pub fn show_normal_restart(&mut self, session_id: String) {
        let interrupting = self.has_active_work(&session_id);
        self.mode = crate::Mode::Confirm(ConfirmDialog::new(Confirmation::RestartAgent {
            session_id,
            interrupting,
        }));
    }
}

#[cfg(test)]
mod tests;
