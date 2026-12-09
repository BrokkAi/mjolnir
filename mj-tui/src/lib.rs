//! State and input handling for Hel's combined terminal surface.
//!
//! One screen holds the Sessions pane, the conversation, the Prompt composer,
//! and the Targets and Quota summaries; [`crate::combined::render_combined`]
//! draws it. This module owns what that surface knows and what a key press
//! means to it.
//!
//! It deliberately has no provisioning or persistence side effects. Input is
//! reduced to [`DashboardAction`] values for the controller to run.

#[cfg(test)]
mj_core::enable_test_fixtures_on_startup!();

use std::cell::{Cell, RefCell};
use std::collections::{BTreeMap, BTreeSet};
use std::time::{Duration, Instant};

use crossterm::event::{
    Event, KeyCode, KeyEvent, KeyEventKind, KeyModifiers, MouseButton, MouseEvent, MouseEventKind,
};
use ratatui::layout::Rect;

use mj_core::config::{Config, HarnessKind, SessionOrder};
use mj_core::snapshot_map::SnapshotMap;
use mj_core::state::{
    MoveOperation, ProjectSourceIdentity, ResumeQueueDisposition, SessionRecord,
    SessionResourceAllocation, SessionState, SessionTransitionKind, State,
};

use mj_chat::chat::{ChatAction, ChatState, Notices, SessionHeaderIdentity};
use mj_chat::components::EventResult;
use mj_chat::selection::FrameSurfaces;
use mj_client::quota::ProfileQuota;
use mj_client::review::RuntimeReviewView;
use mj_core::targets::AdditionalMount;

use crate::dialogs::{
    ChangedFilesDialog, ConfigIdEditor, ConfirmDialog, Confirmation, ContainerEditor,
    ImportBundleConfirmation, ImportProgress, NoticeLogDialog, RenameEditor,
    RepositoryOriginDialog, TargetActionsDialog, WebDialog,
};
use crate::ingest::{SessionDetail, SessionOperationDisplay};
use crate::palette::CommandPalette;
use crate::resume::ResumeDialog;
use crate::wizards::{NewWizard, PickerCell, PickerChoice, ResumeWizard};
use crate::workspaces::{WorkspaceControlFocus, WorkspaceManager};
use mj_client::runtime_feed::RuntimeHostCapacity;

mod actions;
mod combined;
mod conversation_navigation;
mod operator_away;
pub use conversation_navigation::PaneAssignment;
mod availability;
mod component_events;
mod dialogs;
mod go;
mod ingest;
mod keybinds;
pub mod login_terminal;
mod modal_surface;
mod notifications_pane;
mod notify;
mod row_index;
mod session_view;
pub use notifications_pane::{NotificationReadRequest, NotificationReadSource};
pub use notify::Notification;
use session_view::Tracked;
mod palette;
mod render;
mod render_changes;
mod resume;
mod retire;
mod review_settings;
mod setup;
pub mod splash;
mod surface_controls;
pub mod tile_layout;
mod welcome;
mod widgets;
mod wiki_sync;
mod wizards;

#[cfg(test)]
thread_local! {
    static NO_COLOR_OVERRIDE_FOR_TESTS: Cell<Option<bool>> = const { Cell::new(None) };
}

/// Use the host value in production and a scoped fixed value in golden renders.
pub(crate) fn no_color_requested() -> bool {
    #[cfg(test)]
    if let Some(no_color) = NO_COLOR_OVERRIDE_FOR_TESTS.with(Cell::get) {
        return no_color;
    }

    mj_chat::theme::no_color_requested()
}

#[cfg(test)]
pub(crate) fn with_no_color_override_for_test<R>(no_color: bool, run: impl FnOnce() -> R) -> R {
    struct Restore(Option<bool>);

    impl Drop for Restore {
        fn drop(&mut self) {
            NO_COLOR_OVERRIDE_FOR_TESTS.with(|value| value.set(self.0));
        }
    }

    let previous = NO_COLOR_OVERRIDE_FOR_TESTS.with(|value| value.replace(Some(no_color)));
    let _restore = Restore(previous);
    run()
}

#[cfg(test)]
pub(crate) fn pin_no_color_override_for_test(no_color: bool) {
    NO_COLOR_OVERRIDE_FOR_TESTS.with(|value| value.set(Some(no_color)));
}

pub(crate) mod workspaces;

#[cfg(test)]
mod docs_screenshots;
#[cfg(test)]
mod test_support;

pub use crate::actions::CommandId;
pub use crate::availability::{MachineFinding, MachineRuntimeProbe};
pub use crate::combined::{
    render_combined, render_combined_with_chat_access, render_combined_with_theme,
};
pub use crate::dashboard_conversation::SPLIT_REFUSED_NOTICE;
pub use crate::dialogs::{ImportProfileOption, ImportScan, ImportSessionOption};
pub use crate::go::GoMode;
pub use crate::ingest::{
    MaterializedProjectionCache, PreparedMaterializedSessionDetail,
    PreparedMaterializedSessionSummary,
};
pub use crate::keybinds::KeyRoute;
pub use crate::render::sessions::{NOTICE_NAME_CELLS, fit_session_name};
pub use crate::resume::resume_profile_placeholders;
pub use crate::resume::{ResumeRowsAnswer, ResumeRowsBuild};
pub use crate::setup::{DetectScope, RejectedRuntime, SetupDetection, SetupLoginOutcome};
pub use crate::workspaces::{
    WorkspaceDraftEntry, WorkspaceManagementEntry, WorkspaceManagementOutcome,
};
pub use mj_core::workspace::{PaneSize, PaneSizes};

/// One drawn row of the Sessions pane.
#[derive(Debug, Clone, PartialEq, Eq)]
pub(crate) enum SessionsRow {
    /// A project name with its 1-9 toggle number. Focused mode only.
    ProjectHeading {
        key: String,
        label: String,
        number: Option<usize>,
    },
    /// A live session, by index into `ordered_sessions()`. `expanded` picks
    /// the four-row form over the one-line form.
    Session { index: usize, expanded: bool },
}

/// The Sessions pane's filter: free text and an optional attention state.
///
/// `editing` means typed characters go into `query`; otherwise the pane's
/// plain keys keep their meaning and the filter merely stays in force.
#[derive(Debug, Clone, Default, PartialEq, Eq)]
pub struct SessionsFilter {
    pub query: mj_chat::text_input::TextInput,
    pub state: Option<SessionStateFilter>,
    pub editing: bool,
}

/// The attention states the Sessions pane can be narrowed to, with the
/// letters that pick them (the same letters as herdr's navigator).
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum SessionStateFilter {
    /// `b`: waiting for input or failed.
    Blocked,
    /// `w`: a turn or background work in progress.
    Working,
    /// `i`: idle with nothing unread.
    Idle,
    /// `d`: finished with an unread answer.
    Done,
    /// `I`: anything other than idle with nothing unread.
    NotIdle,
}

impl SessionStateFilter {
    pub(crate) fn from_letter(letter: char) -> Option<Option<Self>> {
        Some(match letter {
            'a' => None,
            'b' => Some(Self::Blocked),
            'w' => Some(Self::Working),
            'i' => Some(Self::Idle),
            'd' => Some(Self::Done),
            'I' => Some(Self::NotIdle),
            _ => return None,
        })
    }

    pub(crate) fn label(self) -> &'static str {
        match self {
            Self::Blocked => "blocked",
            Self::Working => "working",
            Self::Idle => "idle",
            Self::Done => "done",
            Self::NotIdle => "not idle",
        }
    }

    pub(crate) fn admits(self, level: AttentionLevel) -> bool {
        match self {
            Self::Blocked => matches!(
                level,
                AttentionLevel::Waiting | AttentionLevel::Unreachable | AttentionLevel::Failed
            ),
            Self::Working => level == AttentionLevel::Working,
            Self::Idle => matches!(level, AttentionLevel::Idle | AttentionLevel::Inactive),
            Self::Done => level == AttentionLevel::Unread,
            Self::NotIdle => !Self::Idle.admits(level),
        }
    }
}

/// The full-height session sidebar, targets, and quotas.
pub(crate) const DASHBOARD_PANE_COUNT: usize = 3;

/// Maximum gap between two left clicks on the same session row for the pair
/// to count as a double click.
const DOUBLE_CLICK_INTERVAL: Duration = Duration::from_millis(500);
/// Stands in for the build on the workspace pane in tests and the committed
/// documentation screenshots, so goldens and captures do not change with
/// every release and nobody reads them as a claim about the running version.
const TEST_VERSION_LABEL: &str = "vX.Y.Z";

/// Settings a launch copies from an existing session because the wizard has
/// no step for them: "New session with these settings" sets them, and every
/// wizard launch leaves them at their defaults.
#[derive(Debug, Clone, Default, PartialEq, Eq)]
pub struct CarriedLaunchSettings {
    pub no_project_memory: bool,
    pub no_github_events: bool,
    pub no_github_credentials: bool,
    /// What the copy changed because a setting could not apply now, in a
    /// sentence the launch notices show.
    pub note: Option<String>,
}

impl CarriedLaunchSettings {
    /// `notice` followed by the note, when the copy changed something.
    pub fn annotate(&self, notice: String) -> String {
        match &self.note {
            Some(note) => format!("{notice} {note}"),
            None => notice,
        }
    }
}

impl DashboardAction {
    /// `notice` for a launch, followed by what a copied launch changed. Any
    /// other action leaves it as it is.
    pub fn annotate_launch_notice(&self, notice: String) -> String {
        match self {
            Self::CreateSession { carried, .. } => carried.annotate(notice),
            _ => notice,
        }
    }
}

/// The daemon-published identity of the card on which an action began.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct NotificationCard {
    pub session_id: String,
    pub target: Option<mj_core::attention::NotificationDismissal>,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub enum DashboardAction {
    SetOperatorAway {
        away: bool,
    },
    None,
    /// Read the host's global Git author identity before the first new
    /// session; the result goes to [`DashboardState::apply_git_identity_check`].
    CheckGitIdentity,
    /// Write the host's global Git author identity; the result goes to
    /// [`DashboardState::apply_git_identity_save`].
    SaveGitIdentity {
        name: String,
        email: String,
    },
    GoLaunch {
        recipe: mj_core::go::GoRecipe,
    },
    GoPrepareProject {
        target_id: String,
    },
    Open {
        session_id: String,
    },
    NotificationReply {
        card: NotificationCard,
        session_id: String,
        prompt: mj_chat::chat::StartupPrompt,
    },
    NotificationSkip {
        card: NotificationCard,
    },
    /// Open a session in a new conversation pane beside or under the focused
    /// one. `Horizontal` puts the new pane to the right, `Vertical` below.
    PinSession {
        session_id: String,
        pane: tile_layout::PaneId,
    },
    UnpinSession {
        session_id: String,
    },
    SplitConversation {
        pane: tile_layout::PaneId,
        direction: ratatui::layout::Direction,
    },
    OpenSessionInSplit {
        session_id: String,
        direction: ratatui::layout::Direction,
    },
    /// Split the focused conversation pane and leave the new pane empty.
    /// The keyboard split falls back to this when no session is selected.
    SplitPane {
        direction: ratatui::layout::Direction,
    },
    /// Remove one conversation pane, saving what it held.
    ClosePane {
        pane: tile_layout::PaneId,
    },
    /// The conversation panes were focused or resized. The controller saves
    /// the arrangement, and a focus move also re-reads which conversation the
    /// keyboard is now in.
    ConversationPanesChanged {
        focus_moved: bool,
    },
    PreviewContainerUpgrade {
        session_id: String,
        upgrade_only: bool,
    },
    UpgradeContainer(mj_core::state::ContainerUpgradeRequest),
    RestartSession {
        session_id: String,
        acknowledge_container_recreation: bool,
    },
    /// Start shared background hydration for unsaved profile definitions.
    WarmProfileCapabilities {
        key: String,
        config: String,
    },
    SelectProviderProfile {
        request: mj_client::http::ProviderProfileSelectionRequest,
        generation: u64,
    },
    /// Read the session checkout's branch and changed files on its target.
    /// The host runs it off the loop and answers with `set_git_status`.
    ProbeGitStatus {
        session_id: String,
    },
    /// A prompt typed into a standby composer while its session was still
    /// starting. The host asks the daemon to deliver it once the session is
    /// live; the dashboard only shows it as a queued preview.
    QueueStartupPrompt {
        session_id: String,
        prompt: mj_chat::chat::StartupPrompt,
    },
    /// The person recalled a queued startup prompt into the standby composer
    /// to edit it. The host asks the daemon to withdraw it, so the composer
    /// is the prompt's only owner.
    WithdrawStartupPrompt {
        session_id: String,
        prompt: mj_chat::chat::StartupPrompt,
    },
    CreateSession {
        remember_container_size: bool,
        create_managed_worktree: Option<bool>,
        subagents: Option<mj_core::subagent::SubagentPolicy>,
        oracle: Option<bool>,
        oracle_choice: Option<mj_core::config::SubagentChoice>,
        /// The session's automatic turn-review choice. `None` follows the
        /// global `[review]` settings.
        review: Option<mj_core::config::SessionReview>,
        /// Workspace selected when the creation request was submitted. The
        /// dashboard may switch tabs while validation or dirty-repository
        /// confirmation is still in flight, so the request keeps its origin.
        workspace_id: String,
        profile_id: String,
        /// Provider placement; a nonempty `profile_id` pins its selected profile.
        provider: Option<mj_core::config::QuotaProvider>,
        bundle_id: String,
        project_directory: Option<std::path::PathBuf>,
        target_template_id: String,
        additional_mounts: Vec<AdditionalMount>,
        resource_allocation: Option<SessionResourceAllocation>,
        /// Choices the wizard does not offer, copied from another session.
        carried: CarriedLaunchSettings,
    },
    /// Resolve all network sources for an isolated session and leave the
    /// creation wizard open until the person reviews that plan.
    PreflightCreateSession {
        launch: Box<DashboardAction>,
    },
    RepairRepositoryRemotes {
        bundle_id: String,
        repairs: Vec<mj_core::local_git::LocalRemoteRepair>,
        retry: Box<DashboardAction>,
    },
    /// Ask the host that owns a path field for its completion candidates.
    DiscoverProjects {
        context: String,
        request: mj_core::project_picker::ProjectDiscoveryRequest,
    },
    CompletePath {
        host: mj_core::path_completion::CompletionHost,
        kind: mj_core::path_completion::CompletionKind,
        prefix: String,
    },
    ValidateMountSource {
        target_template_id: String,
        source: String,
    },
    ValidateSessionMounts {
        target_template_id: String,
        mounts: Vec<AdditionalMount>,
        launch: Box<DashboardAction>,
    },
    ResolveContainerPath {
        session_id: String,
        source: String,
    },
    ResolveSetupPath {
        generation: u64,
        draft: serde_json::Value,
        path: Vec<String>,
        value: String,
        /// The machine the path belongs to, which is what owns a home
        /// directory to expand `~` against.
        machine: Box<mj_core::config::Machine>,
    },
    /// Resolve the automatic build cache values for a machine so the settings
    /// page can show them. `key` identifies the settings resolved.
    PreviewBuildCache {
        generation: u64,
        key: serde_json::Value,
        machine: Box<mj_core::config::Machine>,
    },
    /// Install the controller-pinned mbx release on a machine's container host.
    InstallMbx {
        generation: u64,
        key: serde_json::Value,
        machine_id: String,
        machine: Box<mj_core::config::Machine>,
    },
    /// Measure how much disk Mjolnir's session copies use, and how much an
    /// `archive_after_days` value would free, for the history index settings
    /// page. `older_than_days` is the value being shown or typed.
    PreviewArchiveSpace {
        generation: u64,
        older_than_days: Option<u32>,
    },
    ValidateProjectDirectory {
        target_template_id: String,
        directory: String,
    },
    ResumeSession {
        /// Workspace selected when resume was submitted. Nested mount and
        /// repository preflight actions carry this launch unchanged.
        workspace_id: String,
        session_id: String,
        profile_id: String,
        target_template_id: String,
        additional_mounts: Vec<AdditionalMount>,
        resource_allocation: Option<SessionResourceAllocation>,
        discard_queue: bool,
    },
    /// Move a live session through one daemon-owned stop/resume operation.
    /// The workspace is intentionally absent: it is fixed by the session
    /// record and never offered as a move selector.
    MoveSession {
        /// Delegation policy for the destination; `None` keeps the session's.
        subagents: Option<mj_core::subagent::SubagentPolicy>,
        oracle: Option<bool>,
        oracle_choice: Option<mj_core::config::SubagentChoice>,
        consent: mj_core::suspend_consent::SuspendConsent,
        skip_keep_paths: Vec<std::path::PathBuf>,
        session_id: String,
        profile_id: String,
        target_template_id: String,
        additional_mounts: Vec<AdditionalMount>,
        resource_allocation: Option<SessionResourceAllocation>,
        clear_resource_allocation: bool,
        /// `Some` requests asynchronous preparation; `None` executes the
        /// preparation retained by the wizard.
        preparation_request_id: Option<u64>,
        queue: Option<ResumeQueueDisposition>,
    },
    /// Retry a retained Move checkpoint, using the exact failed destination
    /// and queue disposition recorded by the daemon.
    RetryMove {
        operation: Box<MoveOperation>,
    },
    /// Resume a retained Move checkpoint with the source settings recorded
    /// before interruption.
    ResumeMove {
        operation: Box<MoveOperation>,
    },
    /// Cancel a dormant in-place Move whose lifecycle is no longer running.
    CancelMove {
        session_id: String,
        operation_id: String,
    },
    PreflightResumeRepositories {
        launch: Box<DashboardAction>,
    },
    /// A person confirmed moving a local checkout into an isolated workspace.
    /// The receipt travels with the confirmation so the launch does not have
    /// to run the preflight again.
    ConfirmRawConversion {
        launch: Box<DashboardAction>,
        receipt: Box<mj_core::state::ResumeRepositorySourceReceipt>,
    },
    ReplaceResumeRepositoryOrigin {
        session_id: String,
        repository_id: String,
        replacement: String,
        launch: Box<DashboardAction>,
    },
    CancelOperation {
        session_id: String,
        kind: SessionOperationKind,
    },

    CreateBundle {
        sources: Vec<String>,
    },
    RemoveBundle {
        bundle_id: String,
    },
    ResolveSuspendBlockers {
        session_id: String,
        request_id: u64,
    },
    PromptSession {
        session_id: String,
        text: String,
    },
    SuspendPreflight {
        session_id: String,
        request_id: u64,
    },
    Suspend {
        session_id: String,
        consent: mj_core::suspend_consent::SuspendConsent,
    },
    DestroyStopped {
        session_id: String,
    },
    ForceDestroy {
        session_id: String,
    },
    RenameSession {
        session_id: String,
        title: String,
    },
    /// Move a session, and its sub-agents, to another workspace.
    ChangeWorkspace {
        session_id: String,
        workspace_id: String,
        workspace_name: String,
    },
    /// Re-probe every target's capacity and ask every profile for its quota
    /// again. One key does both, so there is one action rather than two.
    RefreshAll,
    RenameProfile {
        old_id: String,
        new_id: String,
    },
    RenameTarget {
        old_id: String,
        new_id: String,
    },
    TestTarget {
        target_id: String,
    },
    CancelTargetTest,
    /// Ask the daemon to check launch availability and publish it on the feed.
    CheckAvailability,
    /// Find out, off the render loop, which of these configured project
    /// directories exist; answers return through
    /// `DashboardState::apply_project_directory_check`.
    CheckProjectDirectories {
        paths: Vec<std::path::PathBuf>,
    },
    /// Read the stored mount and project-directory history on a worker and
    /// hand it back through `DashboardState::apply_mount_history`.
    LoadMountHistory,
    RefreshProjects {
        retry: bool,
    },
    LoadWebAccess,
    /// Stop the running daemon and start one from the build this surface is
    /// running, then report which build came up. The keep-alive never starts
    /// a daemon, so this is how a surface gets one back.
    RestartDaemon,
    RecoverWebViewer(WebViewerRecovery),
    InspectWebListener,
    CancelWebAccess,
    /// Read the system clipboard on a worker before applying its contents.
    /// Clipboard providers may perform IPC and must never run on the TUI loop.
    PasteFromClipboard,
    CopyNativeSessionId {
        native_session_id: String,
    },
    /// Copy a Mjolnir session's full ID to the clipboard, from the session
    /// action menu or the palette.
    CopySessionId {
        session_id: String,
    },
    MarkAllRead {
        receipts: Vec<(String, u64)>,
    },
    DismissNotification {
        session_id: String,
        target: mj_core::attention::NotificationDismissal,
    },
    DismissNotifications {
        dismissals: Vec<(String, mj_core::attention::NotificationDismissal)>,
    },
    /// Toggle whether the session raises bell, desktop, and push
    /// notifications.
    SetSessionNotificationsIgnored {
        session_id: String,
        ignored: bool,
    },
    /// Probe one profile's quota now, even a disabled profile's.
    ProbeQuotaProfile {
        profile_id: String,
    },
    /// Pin or unpin a profile as preferred for load balancing until weekly quota hits the floor.
    SetQuotaPreferredProfile {
        profile_id: String,
        preferred: bool,
    },
    OpenResumeDialog,
    OpenFilteredResumeDialog {
        query: String,
        state: Option<SessionStateFilter>,
    },
    ImportSession {
        profile_id: String,
        native_session_id: String,
        display_title: String,
    },
    /// Search the history index for the resume dialog. Answers can arrive
    /// out of order, so the request id decides which one the dialog keeps.
    SearchArchivedSessions {
        request_id: u64,
        query: String,
    },
    /// Fetch the whole record of the Mjolnir row picked in the resume dialog,
    /// which lists rows rather than records, to open the resume wizard on it.
    LoadResumeRecord {
        session_id: String,
    },
    /// Fetch the briefing shown under the resume dialog's list.
    LoadArchivedBrief {
        wiki_id: String,
    },
    /// Fetch the passages of one archived transcript that match the resume
    /// dialog's query, which the preview pane shows in place of the briefing.
    LoadArchivedHits {
        wiki_id: String,
        query: String,
    },
    /// Start a new session carrying a summary of an archived transcript.
    RestoreArchivedSession {
        workspace_id: String,
        wiki_id: String,
        profile_id: String,
        target_template_id: String,
    },
    CancelImport,
    ConfirmImportBundle {
        project_root: std::path::PathBuf,
        create_managed_worktree: Option<bool>,
        accepted: bool,
    },
    OpenConfig,
    DiscoverSetup {
        generation: u64,
        scope: DetectScope,
        /// The SSH and EC2 machines in the Settings draft, whose runtimes a
        /// runtime detection probes as well as this machine's.
        machines: Vec<(mj_core::config::MachineId, mj_core::config::Machine)>,
    },
    SaveSetup {
        generation: u64,
        original: String,
        updated: String,
    },
    /// Save a managed profile and then open its sign-in modal.
    SaveSetupAndLogin {
        generation: u64,
        original: String,
        updated: String,
        profile_id: String,
    },
    /// Open the guided chooser for a harness Mjolnir installs itself.
    OpenManagedSetup,
    /// Open the selected profile's sign-in flow in a dashboard modal. The
    /// generation anchors the result to the open dialog.
    SetupLogin {
        generation: u64,
        profile_id: String,
    },
    /// Persist the client-side activity animation without replacing other settings.
    SaveSpinnerStyle {
        style: mj_core::config::SpinnerStyle,
    },
    /// Per-session container provisioning inputs, taking effect the next time
    /// the container is created.
    SaveContainerSettings {
        session_id: String,
        resource_allocation: Option<SessionResourceAllocation>,
        additional_mounts: Vec<AdditionalMount>,
        mount_history: Vec<std::path::PathBuf>,
    },
    /// Select a workspace in the dashboard's local tab strip. The controller
    /// captures any chat/composer draft before applying the selection.
    SelectWorkspace {
        workspace_id: String,
    },
    ExitSubagentWorkspace,
    /// Interrupt the running turn of this session's open conversation, as
    /// Esc in its composer does.
    InterruptTurn {
        session_id: String,
    },
    /// End every turn Interrupt all found under one session: each Mjolnir
    /// session's turn through the daemon, and each harness-native
    /// sub-agent through its owner.
    InterruptAll {
        session_id: String,
    },
    /// Show a session's sub-agents in their own workspace. The controller
    /// saves the composer draft first, as the prompt border's click does.
    OpenSubagents {
        parent_id: String,
    },
    LoadNativeAgentHistory {
        owner: String,
        child: String,
        before: Option<(u64, String)>,
    },
    StopNativeAgent {
        owner: String,
        child: String,
    },
    /// Load the workspace list and detached drafts for the workspace manager.
    LoadWorkspaceManagement {
        generation: u64,
    },
    CreateWorkspace {
        generation: u64,
        name: String,
    },
    RenameWorkspace {
        generation: u64,
        workspace_id: String,
        name: String,
    },
    CancelWorkspaceClose {
        workspace_id: String,
    },
    CloseWorkspace {
        generation: u64,
        workspace_id: String,
    },
    RecoverWorkspaceDraft {
        generation: u64,
        draft_id: String,
        session_id: Option<String>,
    },
    DiscardWorkspaceDrafts {
        generation: u64,
        workspace_id: String,
        draft_id: Option<String>,
    },
    /// Switch the visible conversation between rendered Markdown and raw text.
    ToggleTranscriptRendering,
    /// Start or stop dictating into the visible conversation's composer.
    ToggleDictation,
    QuitDetach,
}

/// The network plan shown before an isolated session is created. URLs have
/// already been sanitized at the resolver boundary, so this type is safe to
/// render in either the terminal or the phone viewer.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct RemoteRepositoryPreview {
    pub repository_id: String,
    pub fetch_url: String,
    pub default_branch: String,
    pub push_urls: Vec<String>,
}

pub use mj_client::web::{WebListenerProcess, WebViewerAccess, WebViewerRecovery};

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum SessionOperationKind {
    Launching,
    Resuming,
    Moving,
    Suspending,
    Destroying,
    /// A sub-agent stopped because its parent is being suspended.
    Stopping,
    Connecting,
    Importing,
}

impl SessionOperationKind {
    pub const fn label(self) -> &'static str {
        match self {
            Self::Launching => "Launch",
            Self::Resuming => "Resuming",
            Self::Moving => "Moving",
            Self::Suspending => "Suspending",
            Self::Destroying => "Destroying",
            Self::Stopping => "Stopping",
            Self::Connecting => "Connecting",
            Self::Importing => "Importing",
        }
    }

    /// The transition an operation temporarily owns in the user interface.
    /// Connecting and importing an already-stopped record are background
    /// activities, not conversation-replacing lifecycle transitions.
    pub const fn transition_kind(self) -> Option<SessionTransitionKind> {
        match self {
            Self::Launching => Some(SessionTransitionKind::Starting),
            Self::Resuming => Some(SessionTransitionKind::Resuming),
            Self::Moving => Some(SessionTransitionKind::Moving),
            Self::Suspending => Some(SessionTransitionKind::Suspending),
            Self::Destroying => Some(SessionTransitionKind::Destroying),
            Self::Stopping => Some(SessionTransitionKind::Stopping),
            Self::Connecting | Self::Importing => None,
        }
    }
}

/// Which part of the combined surface owns the keyboard.
///
/// Workspaces, the four support panes, the transcript, and the composer share
/// a Tab ring. The transcript is a stop so it can be read and scrolled without
/// the pointer, and while it has focus the composer keeps its draft untouched.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum Focus {
    Workspaces,
    Sessions,
    Quota,
    Targets,
    Notifications,
    Transcript,
    Prompt,
}

/// A dashboard pane whose height the user can control.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum SupportPane {
    Sessions,
    Targets,
    Quota,
    Notifications,
}

impl SupportPane {
    #[must_use]
    pub const fn focus(self) -> Focus {
        match self {
            Self::Sessions => Focus::Sessions,
            Self::Targets => Focus::Targets,
            Self::Quota => Focus::Quota,
            Self::Notifications => Focus::Notifications,
        }
    }
}

impl Focus {
    #[must_use]
    pub const fn support_pane(self) -> Option<SupportPane> {
        match self {
            Self::Sessions => Some(SupportPane::Sessions),
            Self::Targets => Some(SupportPane::Targets),
            Self::Quota => Some(SupportPane::Quota),
            Self::Notifications => Some(SupportPane::Notifications),
            Self::Workspaces | Self::Transcript | Self::Prompt => None,
        }
    }
}

/// Tab visits Workspaces, Sessions, the transcript, Notifications, the
/// composer, Targets and Profiles. Shift-Tab reverses it.
pub(crate) const FOCUS_ORDER: [Focus; 7] = [
    Focus::Workspaces,
    Focus::Sessions,
    Focus::Transcript,
    Focus::Notifications,
    Focus::Prompt,
    Focus::Targets,
    Focus::Quota,
];

#[derive(Debug, Clone, PartialEq, Eq)]
pub(crate) enum Mode {
    Dashboard,
    New(NewWizard),
    Resume(ResumeWizard),
    /// The unified picker for every session that is not live.
    ResumeDialog(ResumeDialog),
    RepositoryOrigin(RepositoryOriginDialog),
    ConfigId(ConfigIdEditor),
    TargetActions(TargetActionsDialog),
    Web(WebDialog),
    WorkspaceManager(WorkspaceManager),
    Rename(RenameEditor),
    /// The selected session's changed files, branch, and upstream distance.
    ChangedFiles(ChangedFilesDialog),
    /// The last notices the footer showed, newest first.
    NoticeLog(NoticeLogDialog),
    SessionCpuReport(dialogs::SessionCpuReportDialog),
    SessionUsageReport(session_usage_report::SessionUsageDialog),
    EditContainer(ContainerEditor),
    /// Asks for the host's missing Git author identity before a new session.
    GitIdentity(dialogs::GitIdentityDialog),
    Importing(ImportProgress),
    ConfirmImportBundle(ImportBundleConfirmation),
    Confirm(ConfirmDialog),
    /// The searchable command palette: every command that applies right now.
    Palette(CommandPalette),
    Setup(setup::SetupDialog),
    Welcome(welcome::WelcomeDialog),
}

pub(crate) fn cycle_control<T: Copy + PartialEq>(current: T, order: &[T], reverse: bool) -> T {
    let index = order
        .iter()
        .position(|candidate| *candidate == current)
        .unwrap_or(0);
    let next = if reverse {
        index.checked_sub(1).unwrap_or(order.len() - 1)
    } else {
        (index + 1) % order.len()
    };
    order[next]
}

/// Stateful, renderable projection of controller configuration and state.
///
/// The fields wrapped in [`Tracked`] are the inputs the session facts and
/// the Sessions pane's order are derived from (see [`session_view`]).
/// Identity of the dashboard input which requested a background text paste.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct DashboardPasteTarget {
    revision: u64,
    mode: std::mem::Discriminant<Mode>,
    session: Option<String>,
    pane: crate::tile_layout::PaneId,
    focus: Focus,
}

pub struct DashboardState {
    /// Conversations the user is reading, as the last frame drew them. A card
    /// entry for one of these is read even before its receipt catches up.
    conversations_on_screen: BTreeSet<String>,
    /// The daemon's cards as published. Readers use `notification_cards`.
    published_cards: Option<
        mj_core::snapshot_map::SnapshotMap<String, mj_client::runtime_feed::NotificationCard>,
    >,
    /// `published_cards` read through this client's own read frontier (see
    /// `refresh_notification_cards`). Every reader of cards uses this map.
    pub(crate) notification_cards: Option<
        mj_core::snapshot_map::SnapshotMap<String, mj_client::runtime_feed::NotificationCard>,
    >,
    pub(crate) form_holders: mj_core::snapshot_map::SnapshotMap<String, String>,
    pub(crate) unread_frontiers: mj_core::snapshot_map::SnapshotMap<String, u64>,
    pub(crate) notification_dismissals: Tracked<
        mj_core::snapshot_map::SnapshotMap<String, mj_core::attention::NotificationDismissal>,
    >,
    pub(crate) session_verdicts:
        Tracked<SnapshotMap<String, mj_client::runtime_feed::SessionVerdict>>,
    pub(crate) served_attention:
        Tracked<mj_core::snapshot_map::SnapshotMap<String, mj_core::attention::SessionAttention>>,
    paste_revision: u64,
    /// A press on a question's answer control is both the form's pending click
    /// and a selection candidate; see route_question_press.
    question_press: Option<(u16, u16)>,
    pending_welcome: Option<welcome::WelcomeDialog>,
    operator_presence: operator_away::OperatorPresence,
    #[cfg(test)]
    pub(crate) reconciliation_visits: Cell<usize>,
    pub(crate) row_index: RefCell<row_index::RowIndex>,
    pub(crate) presented_records: mj_core::snapshot_map::SnapshotMap<String, SessionRecord>,
    pub(crate) durable_records: mj_core::snapshot_map::SnapshotMap<String, SessionRecord>,
    pub(crate) native_running_by_parent: BTreeMap<String, BTreeSet<String>>,
    pub(crate) native_by_parent: Tracked<BTreeMap<String, BTreeSet<String>>>,
    pub(crate) native_by_owner: BTreeMap<String, BTreeSet<String>>,
    session_facts: RefCell<session_view::SessionFacts>,
    cpu_rollups: RefCell<session_view::CpuRollups>,
    session_order: RefCell<session_view::SessionOrder>,
    pub(crate) config: Tracked<Config>,
    pub(crate) profile_capabilities: mj_core::profile_capabilities::ProfileCapabilitiesSnapshot,
    /// Sign-in status of saved profiles, read off the loop when Settings opens
    /// and after a login. Missing entries are drafts or not yet read.
    pub(crate) profile_login_statuses: BTreeMap<String, mj_core::credentials::LoginStatus>,
    /// A surface that shows sign-in status opened, or a login finished. The
    /// dashboard loop reads the statuses off the loop when it takes this.
    profile_login_refresh: bool,
    /// Orders status reads so a slow earlier read cannot replace a newer one.
    profile_login_generation: u64,
    /// A managed profile saved from setup whose login starts after the save
    /// result and updated configuration have been applied.
    pending_setup_login: Option<(u64, String)>,
    pub(crate) profile_hydration_requests: BTreeMap<String, BTreeSet<String>>,
    pub(crate) profile_hydration_errors: BTreeMap<String, String>,
    /// The capability demand last sent for a Settings draft, so each draft
    /// selection is warmed once rather than after every background reply.
    pub(crate) profile_hydration_sent: Option<String>,
    /// The resolved `[keys]` bindings, refreshed whenever configuration is
    /// replaced so a `config.toml` edit takes effect without a restart.
    pub(crate) keybinds: mj_core::config::Keybinds,
    /// Whether the prefix key has been pressed and the next key completes a
    /// chord. Cleared by that key, by Esc, and by any mouse press.
    pub(crate) prefix_pending: bool,
    pub(crate) resize_mode: bool,
    pub(crate) state: Tracked<State>,
    pub(crate) quotas: BTreeMap<String, ProfileQuota>,
    pub(crate) quota_refreshing: BTreeSet<String>,
    pub quota_preferred: BTreeSet<String>,
    pub(crate) session_details: Tracked<BTreeMap<String, SessionDetail>>,
    /// Sessions whose relay worker the controller currently cannot reach. Their
    /// summary band renders red so an unreachable target is obvious at a glance.
    pub(crate) unreachable_sessions: Tracked<BTreeSet<String>>,
    /// The controller's complete review projection, keyed by session. Review
    /// state is an overlay on the primary session lifecycle and is replaced
    /// as a whole whenever a runtime snapshot arrives, so removals clear
    /// stale row badges as well as closing the review pane.
    pub(crate) session_reviews: Tracked<BTreeMap<String, Vec<RuntimeReviewView>>>,
    pub(crate) project_sources: Tracked<SnapshotMap<String, ProjectSourceIdentity>>,
    pub(crate) checkpoint_archive_sizes:
        mj_core::snapshot_map::SharedSnapshot<BTreeMap<String, Option<u64>>>,
    /// Stopped records loaded one at a time: the row picked in the resume
    /// dialog, the session `mj go` starts in, and a session just imported.
    /// The runtime feed carries only live sessions; read both through
    /// [`DashboardState::session_record`].
    pub(crate) stopped_records: SnapshotMap<String, mj_client::daemon::SessionRecordWithVerdict>,
    /// What new-session defaults are chosen from. The feed carries only live
    /// sessions, so this summary of every session arrives beside them.
    pub(crate) launch_recency: Vec<mj_client::runtime_feed::LaunchRecency>,
    pub(crate) recent_launch: Option<mj_core::go::RecentLaunch>,
    /// The daemon's verdict, delivered with its records in the same runtime frame.
    pub(crate) container_upgrade_sessions: BTreeSet<String>,
    pub(crate) failed_launch_retries: BTreeSet<String>,
    pub(crate) session_operations:
        Tracked<mj_core::snapshot_map::SharedSnapshot<BTreeMap<String, SessionOperationDisplay>>>,
    /// The real composers parked in front of sessions that are not attached
    /// yet: a Starting/Resuming transition or an in-flight attach. Keyed per
    /// session so each draft stays with its row; the controller hands the
    /// draft to the real composer when the chat opens.
    pub(crate) standby_prompts: BTreeMap<String, ChatState>,
    /// Durable move intents retained by the daemon, including failed and
    /// cancelled operations that still have an explicit recovery action.
    pub(crate) move_operations: mj_core::snapshot_map::SnapshotMap<String, MoveOperation>,
    pub(crate) capacity_details: BTreeMap<String, RuntimeHostCapacity>,
    /// The daemon's hard container budget, including in-flight resume and
    /// move reservations. Raw host utilization remains in `capacity_details`.
    pub(crate) container_capacities:
        BTreeMap<String, mj_client::runtime_feed::RuntimeContainerCapacity>,
    /// The daemon storage owner's verdict per target host. The daemon is the
    /// only judge of a full disk; this surface shows what it says.
    pub(crate) target_storage: Vec<mj_core::targets::storage::TargetStorageView>,
    /// The build stamped on the workspace pane, as `v2.11.0 rust`. Tests render
    /// [`TEST_VERSION_LABEL`] instead.
    pub(crate) version_label: String,
    /// How the Workspaces pane names the daemon this dashboard is using,
    /// longest first; the pane draws the longest that fits. Empty while no
    /// daemon answers. See [`DashboardState::set_daemon_build`].
    pub(crate) daemon_stamps: Vec<String>,
    /// The one answer to which profiles and runtimes are there.
    pub(crate) availability: availability::Availability,
    /// Whether the local directories of configured projects exist, so the
    /// project picker can mark the ones that are gone without touching the
    /// filesystem while it draws.
    pub(crate) project_directory_checks:
        BTreeMap<std::path::PathBuf, wizards::ProjectDirectoryCheck>,
    /// The New wizard opened and the stored mount and project history should
    /// be read again, since sessions created after startup add to it.
    pub(crate) mount_history_refresh_pending: bool,
    pub(crate) git_identity_gate: dialogs::GitIdentityGate,
    /// The new-session action a settled Git identity check let through.
    pub(crate) git_identity_followup: Option<DashboardAction>,
    /// Dashboard requests (`mj ui`) waiting for the open dialog to close.
    pub(crate) held_ui_requests: std::collections::VecDeque<mj_client::ui_request::UiRequest>,
    pub(crate) command_session_override: Option<String>,
    /// Persisted scroll offsets for the three list panes, so each scrolls only
    /// far enough to keep its selection visible instead of jumping back to the
    /// top every frame. Written by the renderer after it lets the table settle.
    pub(crate) sessions_scroll: Cell<usize>,
    pub(crate) targets_scroll: Cell<usize>,
    pub(crate) quota_scroll: Cell<usize>,
    /// Height of the quota viewport at the previous render, in lines.
    pub(crate) quota_viewport: Cell<usize>,
    /// Selection and line range from the previous quota render, before refresh reordering.
    pub(crate) quota_rendered_selection:
        RefCell<Option<(render::quota_pools::QuotaRow, usize, usize)>>,
    /// The next render keeps one row beyond the selection visible in the
    /// direction of the latest keyboard or wheel navigation, when it fits.
    /// This is consumed by that pane's renderer after the movement.
    pub(crate) recenter_on_selection: Cell<Option<Focus>>,
    /// The selected session the user scrolled the Sessions list away from with
    /// the wheel. While that session stays selected, the renderer keeps the
    /// wheel's offset instead of scrolling the selection back into view.
    pub(crate) sessions_wheel_scrolled_from: RefCell<Option<String>>,
    pub(crate) capacity_index: usize,
    /// Last rendered Disks button bounds, indexed like `capacity_details`.
    /// Keyboard commands use this geometry to anchor the details dropdown.
    pub(crate) capacity_disks_areas: RefCell<Vec<Option<Rect>>>,
    pub(crate) quota_selection: Option<render::quota_pools::QuotaRow>,
    pub(crate) quota_expanded: BTreeSet<render::quota_pools::QuotaGroup>,
    /// Provider groups retained across openings of the new-session picker.
    pub(crate) new_wizard_expanded_providers: BTreeSet<mj_core::config::QuotaProvider>,
    pub(crate) quota_providers: render::quota_pools::ProviderDiscovery,
    /// Last rendered Quota row bounds, by profile id, for the row's
    /// right-click menu.
    pub(crate) quota_row_areas: RefCell<Vec<(String, Rect)>>,
    pub(crate) quota_pool_areas: RefCell<Vec<(crate::render::quota_pools::QuotaRow, Rect)>>,
    pub(crate) focus: Focus,
    /// The independently selected sizes of Sessions, Targets, and Quota.
    pane_sizes: PaneSizes,
    notifications: notifications_pane::NotificationsPane,
    /// The active pane and its assignment are the sole session selection.
    navigation: conversation_navigation::ConversationNavigation,
    pub(crate) browse_pane: Option<tile_layout::PaneId>,
    pub(crate) pin_ids: BTreeMap<String, u32>,
    pub(crate) pending_navigation: Option<dashboard_sessions::PendingNavigation>,
    /// When a workspace switch was requested for a child, open its parent's
    /// Sub-agents view before restoring `pending_navigation`.
    pub(crate) navigation_subagent_parent: Option<String>,
    pub(crate) pane_menu: Option<pane_controls::PaneMenu>,
    /// Whether the focused pane fills the conversation band on its own. The
    /// arrangement underneath is untouched, so unzooming puts every pane back
    /// where it was. It is a view state, not part of the stored layout: a
    /// restart comes back unzoomed.
    pub(crate) conversation_zoomed: bool,
    /// The session an attach is running for, while it is still in flight.
    /// The conversation band draws as empty for as long as this is set to a
    /// session other than the one on screen, so the transcript never belongs
    /// to a different row than the highlight.
    opening_session: Option<String>,
    pub(crate) pane_areas: Option<[Rect; DASHBOARD_PANE_COUNT]>,
    pub(crate) notifications_area: Option<Rect>,
    /// Whether the last frame was too narrow for a sidebar, so the Sessions
    /// list was stacked above the conversation in its compact form. Read by
    /// the renderer's size checks; set once per frame.
    pub(crate) narrow_layout: Cell<bool>,
    /// Where each conversation pane's transcript and composer sat on the last
    /// frame, so the controller can route a mouse event by what the pointer
    /// is over rather than by what has focus, and to the pane it is over.
    pub(crate) conversation_pane_areas: Vec<(tile_layout::PaneId, Rect, Rect)>,
    /// The whole conversation band from the last frame: the rectangle the
    /// tiled panes are laid out in. Splits and directional pane focus are
    /// computed against it.
    pub(crate) conversation_area: Option<Rect>,
    pub(crate) resume_sessions_area: Option<Rect>,
    /// Selectable surfaces, rebuilt by every frame in render order so the
    /// selection engine can hit-test the screen the user is looking at.
    pub(crate) frame_surfaces: FrameSurfaces,
    pub(crate) surface_form: RefCell<mj_chat::components::Form<surface_controls::SurfaceControl>>,
    /// The optional action row selection inside Sessions. A focused action
    /// temporarily owns Up/Down/Left/Right/Enter while the pane itself keeps
    /// the selected session anchored to the conversation.
    pub(crate) session_action_focus: Option<CommandId>,
    pub(crate) session_menu_ids: Vec<String>,
    /// The Sessions pane's search and state filter, when one is open.
    pub(crate) sessions_filter: Tracked<Option<SessionsFilter>>,
    /// Filters retained independently for the top-level list and each nested
    /// sub-agent workspace. The active filter remains the single authority.
    pub(crate) sessions_filters_by_scope: BTreeMap<Option<ChildWorkspace>, Option<SessionsFilter>>,
    /// What the daemon said about the Sessions filter's text in conversations.
    pub(crate) sessions_text: Tracked<dashboard_sessions::SessionsTextSearch>,
    /// The commands run lately, newest first, for the palette's Recent group.
    pub(crate) recent_commands: std::collections::VecDeque<CommandId>,
    /// The rows the open resume dialog shows, derived from the records, the
    /// scans, and the dialog's own search. Rebuilt in the background where
    /// those change; empty when no dialog is open.
    pub(crate) resume_rows: Vec<crate::resume::ResumeRow>,
    pub(crate) resume_rows_identity: std::sync::Arc<str>,
    /// The session-facts revisions the last build read, so derived attention
    /// and activity changes without their own invalidation still rebuild.
    pub(crate) resume_facts_inputs: Option<[u64; 7]>,
    /// One build in flight; invalidations coalesce into one newer request.
    pub(crate) resume_build_generation: u64,
    pub(crate) resume_build_in_flight: Option<u64>,
    pub(crate) resume_build_dirty: bool,
    #[cfg(test)]
    pub(crate) resume_build_auto: bool,
    /// How many rows the current query matched on each tab, indexed by
    /// `ResumeTab::index`. All zero when nothing is typed. The Live count is
    /// the Live list's own length, metadata and conversation matches. Rebuilt beside
    /// `resume_rows`, from the same merge, so the tabs a person is not looking
    /// at can still say where their hits are.
    pub(crate) resume_hit_counts: [usize; crate::resume::ResumeTab::COUNT],
    /// Row hitboxes for the Active pane, keyed by the row's index into the
    /// active session list. Each rect spans the summary line and every
    /// visible preview line beneath it, so a click anywhere on the row
    /// selects it.
    pub(crate) session_row_areas: Vec<(usize, Rect)>,
    pub(crate) project_heading_areas: Vec<(String, Rect)>,
    /// Click targets for the visible size controls in each support-pane title.
    pub(crate) pane_size_control_areas: Vec<(SupportPane, PaneSize, Rect)>,
    /// Whether the current frame gives each pane a larger allocation when its
    /// size changes from Standard to the exclusive Maximized state.
    pane_maximize_enabled: [bool; DASHBOARD_PANE_COUNT],
    /// Projects the user has collapsed in the focused Sessions pane. Absent
    /// means expanded, so a project that appears later starts expanded without
    /// any extra bookkeeping.
    pub(crate) collapsed_project_keys: Tracked<BTreeSet<String>>,
    pub(crate) alert_sequence: Option<u64>,
    pub(crate) pending_alerts: Vec<crate::notify::PendingAlert>,
    pub(crate) attention_navigation: Option<dashboard_sessions::AttentionNavigation>,
    pub(crate) rendered_failure_dismissals: BTreeSet<String>,
    /// The pane, row index, and time of the most recent left click on a
    /// session row, so the next click can be recognized as a double click.
    last_row_click: Option<(Focus, usize, Instant)>,
    pub(crate) mode: Mode,
    pub(crate) usage_request_generation: u64,
    pub(crate) go: Option<go::GoMode>,
    simple_mode: bool,
    /// The Git repository `mj` was started in, found before the dashboard
    /// opened. The new-session wizard offers it as the local project.
    pub(crate) launch_project_directory: Option<std::path::PathBuf>,
    pub(crate) go_workspaces: BTreeMap<String, go::GoMode>,
    pub(crate) go_contexts: BTreeMap<String, Result<(std::path::PathBuf, String), String>>,
    /// What each session's checkout looked like when last read, for the
    /// branch on its row and the changed-files overlay.
    pub(crate) git_status: BTreeMap<String, Result<mj_core::local_git::SessionGitStatus, String>>,
    /// When each session's checkout was last asked about, so the host reads
    /// a visible session's status about once a minute and no more.
    pub(crate) git_probe_at: BTreeMap<String, Instant>,
    /// The unreachable-worker notice last shown for each session, so the
    /// notice can be withdrawn once the worker answers again.
    pub(crate) unreachable_notices: BTreeMap<String, String>,
    modal_click_transition: Option<(u16, u16, Instant)>,
    suppress_modal_release: bool,
    pub(crate) spinner_save_pending: bool,
    session_preflight_generation: u64,
    next_suspend_preflight_request_id: u64,
    pub(crate) wiki_search_generation: u64,
    /// Monotonic identity for move preparation requests. This lives outside
    /// the wizard so a late reply cannot match a newly opened wizard.
    pub(crate) next_move_preparation_request_id: u64,
    /// Archived transcripts, by wiki id, whose restore has been sent and has
    /// not reported back yet. The restore wizard closes as soon as it sends
    /// the restore, so this, not the wizard, is what keeps a second press or
    /// a reopened wizard from restoring the same transcript twice.
    pub(crate) archive_restores_in_flight: BTreeSet<String>,
    /// The `session_preflight_generation` a live resume's check was sent
    /// under. The check is in flight while that generation is current: every
    /// result of the check, and closing the wizard, moves the generation on.
    /// A restore's hold is the set above instead, because the restore wizard
    /// closes, and moves the generation on, as soon as it sends the restore.
    pub(crate) resume_preflight_generation: Option<u64>,
    pub(crate) notices: Notices,
    /// The attached workspace name, used by the first-run screen.
    pub(crate) workspace_name: String,
    pub(crate) workspace_names: BTreeMap<String, String>,
    /// Stable tab order. Runtime snapshots may arrive in a different map
    /// order, so existing ids retain their position and new ids append.
    pub(crate) workspace_order: Vec<String>,
    /// The local filter applied to the one global live session feed.
    active_workspace_id: Tracked<Option<String>>,
    /// Parent whose direct children temporarily replace the ordinary workspace tabs.
    child_workspace: Tracked<Option<ChildWorkspace>>,
    pub(crate) native_agents: Tracked<BTreeMap<String, native_agents::NativeAgentPane>>,
    pub(crate) session_cpu: Tracked<
        mj_core::snapshot_map::SnapshotMap<String, mj_client::runtime_feed::SessionCpuView>,
    >,
    pub(crate) native_sources:
        mj_core::snapshot_map::SnapshotMap<String, mj_core::native_agent::NativeAgentView>,
    /// Stored conversations of Mjolnir sub-agents that have stopped, drawn
    /// read-only because there is no worker to attach to.
    pub(crate) stopped_subagents: BTreeMap<String, stopped_subagents::StoppedSubagentPane>,
    /// Sub-agents whose records left because their parent's suspend stopped
    /// them, for the host to let their conversations go.
    stopped_by_suspend: StoppedBySuspend,
    /// Dashboard-only state retained while the user switches tabs.
    workspace_views: BTreeMap<String, WorkspaceViewState>,
    /// A pane-size update from the controller may not overwrite a local edit
    /// made in this client, even when it arrives after the edit.
    workspace_pane_sizes_modified: BTreeSet<String>,
    /// The same rule for the conversation pane layout: a controller update
    /// may not overwrite an arrangement this client has already changed.
    workspace_layouts_modified: BTreeSet<String>,
    workspace_tab_areas: Vec<(String, Rect)>,
    pub(crate) subagent_workspace_close_area: Option<Rect>,
    pub(crate) workspace_pane_area: Option<Rect>,
    workspace_scroll: Cell<usize>,
    workspace_scroll_selected: Option<(String, usize, u16, u16)>,
    workspace_scroll_geometry: Option<(usize, usize)>,
    workspace_scrollbar: mj_chat::components::ScrollbarDrag,
    workspace_dropdown_area: Option<Rect>,
    /// The hamburger's exact three-cell rectangle from the last frame.
    /// Rebuilt with the tabs so stale geometry cannot activate an invisible
    /// manager control after the pane disappears.
    pub(crate) workspace_hamburger_area: Option<Rect>,
    /// Transient focus inside the workspace pane. The pane remains the
    /// persisted top-level focus; this only distinguishes its tabs from the
    /// pinned manager button.
    pub(crate) workspace_control_focus: WorkspaceControlFocus,
    workspace_management_generation: u64,
    closing_workspaces: BTreeSet<String>,
    pub(crate) render_change_snapshot: render_changes::RenderChangeSnapshot,
    /// Whether a handler took responsibility for the event being dispatched.
    last_event_consumed: Cell<bool>,
}

#[derive(Debug, Clone)]
struct WorkspaceViewState {
    sessions_scroll: usize,
    sessions_wheel_scrolled_from: Option<String>,
    targets_scroll: usize,
    quota_scroll: usize,
    capacity_index: usize,
    quota_selection: Option<render::quota_pools::QuotaRow>,
    pane_sizes: PaneSizes,
    conversation_layout: mj_core::workspace::ConversationLayout,
    collapsed_project_keys: BTreeSet<String>,
    focus: Focus,
}

impl WorkspaceViewState {
    fn from_dashboard(dashboard: &DashboardState) -> Self {
        Self {
            sessions_scroll: dashboard.sessions_scroll.get(),
            sessions_wheel_scrolled_from: dashboard.sessions_wheel_scrolled_from.borrow().clone(),
            targets_scroll: dashboard.targets_scroll.get(),
            quota_scroll: dashboard.quota_scroll.get(),
            capacity_index: dashboard.capacity_index,
            quota_selection: dashboard.quota_selection.clone(),
            pane_sizes: dashboard.pane_sizes,
            conversation_layout: dashboard.export_conversation_layout(),
            collapsed_project_keys: dashboard.collapsed_project_keys.clone(),
            focus: dashboard.focus,
        }
    }
}

mod dashboard_conversation;
mod dashboard_input;
mod dashboard_panes;
mod dashboard_sessions;
mod pane_controls;
pub use dashboard_sessions::{AttentionEntry, AttentionLevel};
mod dashboard_standby;
mod dashboard_workspaces;
use dashboard_workspaces::ChildWorkspace;
pub use dashboard_workspaces::StoppedBySuspend;
mod native_agents;
mod session_cpu_report;
mod session_usage_report;
mod stopped_subagents;
mod ui_requests;

impl DashboardState {
    pub fn finish_spinner_style_save(&mut self) {
        self.spinner_save_pending = false;
    }

    pub fn new(config: Config, state: State, quotas: BTreeMap<String, ProfileQuota>) -> Self {
        let operator_presence = state.operator_presence;
        let launch_recency = mj_client::runtime_feed::launch_recency(&state.sessions);
        let sidebar_size = config.sidebar_size;
        let mut dashboard = Self {
            #[cfg(test)]
            reconciliation_visits: Cell::new(0),
            row_index: Default::default(),
            presented_records: state.sessions.clone(),
            durable_records: state.sessions.clone(),
            native_running_by_parent: Default::default(),
            native_by_parent: Default::default(),
            native_by_owner: Default::default(),
            keybinds: config.keybinds(),
            prefix_pending: false,
            resize_mode: false,
            profile_capabilities: Default::default(),
            profile_login_statuses: Default::default(),
            profile_login_refresh: false,
            paste_revision: 0,
            question_press: None,
            profile_login_generation: 0,
            pending_setup_login: None,
            profile_hydration_requests: Default::default(),
            profile_hydration_errors: Default::default(),
            profile_hydration_sent: None,
            quota_providers: render::quota_pools::ProviderDiscovery::start(&config),
            config: config.into(),
            state: state.into(),
            quotas,
            quota_refreshing: BTreeSet::new(),
            quota_preferred: BTreeSet::new(),
            session_details: Default::default(),
            unreachable_sessions: Default::default(),
            session_reviews: Default::default(),
            project_sources: Default::default(),
            session_facts: RefCell::default(),
            cpu_rollups: RefCell::default(),
            session_order: RefCell::default(),
            checkpoint_archive_sizes: Default::default(),
            stopped_records: Default::default(),
            unread_frontiers: Default::default(),
            notification_dismissals: Default::default(),
            conversations_on_screen: BTreeSet::new(),
            published_cards: None,
            notification_cards: None,
            form_holders: Default::default(),
            session_verdicts: Default::default(),
            served_attention: Tracked::new(Default::default()),
            launch_recency,
            recent_launch: None,
            container_upgrade_sessions: BTreeSet::new(),
            failed_launch_retries: BTreeSet::new(),
            go: None,
            simple_mode: false,
            launch_project_directory: None,
            go_workspaces: BTreeMap::new(),
            go_contexts: BTreeMap::new(),
            git_status: BTreeMap::new(),
            git_probe_at: BTreeMap::new(),
            unreachable_notices: BTreeMap::new(),
            session_operations: Default::default(),
            standby_prompts: BTreeMap::new(),
            move_operations: Default::default(),
            capacity_details: BTreeMap::new(),
            container_capacities: BTreeMap::new(),
            target_storage: Vec::new(),
            capacity_disks_areas: RefCell::new(Vec::new()),
            quota_row_areas: RefCell::new(Vec::new()),
            quota_pool_areas: RefCell::new(Vec::new()),
            version_label: if cfg!(test) {
                TEST_VERSION_LABEL.to_owned()
            } else {
                // The dashboard is a client: the stamp names its own build,
                // `v3.1.0 rust`. `mj daemon status` names the daemon's.
                format!(
                    "v{} {}",
                    env!("CARGO_PKG_VERSION"),
                    mj_core::config::Implementation::RUNNING.id()
                )
            },
            daemon_stamps: Vec::new(),
            availability: Default::default(),
            project_directory_checks: BTreeMap::new(),
            mount_history_refresh_pending: false,
            git_identity_gate: Default::default(),
            git_identity_followup: None,
            held_ui_requests: std::collections::VecDeque::new(),

            command_session_override: None,
            sessions_scroll: Cell::new(0),
            targets_scroll: Cell::new(0),
            quota_scroll: Cell::new(0),
            quota_viewport: Cell::new(0),
            quota_rendered_selection: RefCell::new(None),
            recenter_on_selection: Cell::new(None),
            sessions_wheel_scrolled_from: RefCell::new(None),
            capacity_index: 0,
            quota_selection: None,
            quota_expanded: Default::default(),
            new_wizard_expanded_providers: Default::default(),
            focus: Focus::Sessions,
            pane_sizes: PaneSizes {
                sessions: sidebar_size,
                ..PaneSizes::default()
            },
            notifications: Default::default(),
            navigation: conversation_navigation::ConversationNavigation::default(),
            browse_pane: None,
            pin_ids: BTreeMap::new(),

            pending_navigation: None,
            navigation_subagent_parent: None,
            pane_menu: None,
            conversation_zoomed: false,
            opening_session: None,
            pane_areas: None,
            notifications_area: None,
            narrow_layout: Cell::new(false),
            conversation_pane_areas: Vec::new(),
            conversation_area: None,
            resume_sessions_area: None,
            frame_surfaces: FrameSurfaces::new(),
            surface_form: RefCell::new(mj_chat::components::Form::default()),
            session_action_focus: None,
            session_menu_ids: Vec::new(),
            sessions_filter: Default::default(),
            sessions_filters_by_scope: Default::default(),
            sessions_text: Default::default(),
            recent_commands: std::collections::VecDeque::new(),
            resume_rows: Vec::new(),
            resume_rows_identity: std::sync::Arc::from("[]"),
            resume_facts_inputs: None,
            resume_build_generation: 0,
            resume_build_in_flight: None,
            resume_build_dirty: false,
            #[cfg(test)]
            resume_build_auto: true,
            resume_hit_counts: [0; crate::resume::ResumeTab::COUNT],
            session_row_areas: Vec::new(),
            project_heading_areas: Vec::new(),
            pane_size_control_areas: Vec::new(),
            pane_maximize_enabled: [true; DASHBOARD_PANE_COUNT],
            collapsed_project_keys: Default::default(),
            alert_sequence: None,
            pending_alerts: Vec::new(),
            attention_navigation: None,
            rendered_failure_dismissals: BTreeSet::new(),
            last_row_click: None,
            mode: Mode::Dashboard,
            pending_welcome: None,
            operator_presence: Default::default(),
            usage_request_generation: 0,
            modal_click_transition: None,
            suppress_modal_release: false,
            spinner_save_pending: false,
            session_preflight_generation: 0,
            next_suspend_preflight_request_id: 0,
            wiki_search_generation: 0,
            next_move_preparation_request_id: 0,
            archive_restores_in_flight: BTreeSet::new(),
            resume_preflight_generation: None,
            notices: Notices::default(),
            workspace_name: String::new(),
            workspace_names: BTreeMap::new(),
            workspace_order: vec![mj_core::workspace::DEFAULT_WORKSPACE_ID.to_owned()],
            active_workspace_id: Some(mj_core::workspace::DEFAULT_WORKSPACE_ID.to_owned()).into(),
            child_workspace: Default::default(),
            native_agents: Default::default(),
            session_cpu: Default::default(),
            native_sources: Default::default(),
            stopped_subagents: BTreeMap::new(),
            stopped_by_suspend: StoppedBySuspend::default(),
            workspace_views: BTreeMap::new(),
            workspace_pane_sizes_modified: BTreeSet::new(),
            workspace_layouts_modified: BTreeSet::new(),
            workspace_tab_areas: Vec::new(),
            subagent_workspace_close_area: None,
            workspace_pane_area: None,
            workspace_scroll: Cell::new(0),
            workspace_scroll_selected: None,
            workspace_scroll_geometry: None,
            workspace_scrollbar: Default::default(),
            workspace_dropdown_area: None,
            workspace_hamburger_area: None,
            workspace_control_focus: WorkspaceControlFocus::Tabs,
            workspace_management_generation: 0,
            closing_workspaces: BTreeSet::new(),
            render_change_snapshot: render_changes::RenderChangeSnapshot::default(),
            last_event_consumed: Cell::new(false),
        };
        *dashboard.session_details = dashboard
            .state
            .sessions
            .keys()
            .map(|id| (id.clone(), SessionDetail::default()))
            .collect();
        dashboard.clamp_selections();
        dashboard.set_operator_presence(operator_presence);
        dashboard
    }
}

fn rect_contains(area: Rect, column: u16, row: u16) -> bool {
    column >= area.x && column < area.right() && row >= area.y && row < area.bottom()
}

pub(crate) fn move_index(index: &mut usize, len: usize, delta: isize) {
    if len == 0 {
        *index = 0;
        return;
    }
    if delta.is_negative() {
        *index = index.saturating_sub(delta.unsigned_abs());
    } else {
        *index = index
            .saturating_add(delta as usize)
            .min(len.saturating_sub(1));
    }
}

pub(crate) fn nth_key<T>(map: &BTreeMap<String, T>, index: usize) -> String {
    map.keys()
        .nth(index)
        .cloned()
        .expect("wizard is only opened for non-empty configuration")
}

fn is_paste_shortcut(key: KeyEvent) -> bool {
    key.code == KeyCode::Char('v')
        && key
            .modifiers
            .intersects(KeyModifiers::CONTROL | KeyModifiers::SUPER)
}

#[cfg(target_os = "macos")]
fn standby_prompt_key(mut key: KeyEvent) -> KeyEvent {
    if key.modifiers.contains(KeyModifiers::SUPER) && !key.modifiers.contains(KeyModifiers::ALT) {
        key.modifiers.remove(KeyModifiers::SUPER);
        key.modifiers.insert(KeyModifiers::CONTROL);
    }
    key
}

#[cfg(not(target_os = "macos"))]
fn standby_prompt_key(key: KeyEvent) -> KeyEvent {
    key
}

#[cfg(target_os = "macos")]
fn dashboard_accelerator(modifiers: KeyModifiers) -> bool {
    modifiers.contains(KeyModifiers::SUPER)
}

#[cfg(not(target_os = "macos"))]
fn dashboard_accelerator(modifiers: KeyModifiers) -> bool {
    modifiers.contains(KeyModifiers::CONTROL)
}

#[cfg(test)]
mod tests;
