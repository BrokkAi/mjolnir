//! The interactive session dashboard.
//!
//! One loop owns the terminal. It waits on every background feed at once, then
//! batches whatever queued behind the message that woke it, so a burst of
//! updates costs one draw. Nothing in this loop blocks: filesystem, database,
//! process, and network work all run as the tasks in [`io`] and
//! [`crate::pollers`], and answer over channels.
//!
//! [`DashboardContext`] holds everything the loop owns, which is what lets the
//! wait, the drains, and the action handling in [`actions`] be separate
//! functions over the same state.

pub(crate) mod actions;
mod attachment;
mod auto_afk;
mod composer_drafts;
pub(crate) mod io;
mod login_terminal;
mod loop_stalls;
mod read_receipts;
mod shutdown;
mod startup_prompts;
mod summary_reads;
mod usage_report;
mod workspace_settings;

use std::collections::{BTreeMap, BTreeSet};
use std::sync::Arc;
use std::sync::atomic::{AtomicBool, Ordering};
use std::time::{Duration, Instant};

use anyhow::{Context, Result};
use crossterm::event::{
    self, Event, KeyCode, KeyEventKind, KeyModifiers, MouseButton, MouseEvent, MouseEventKind,
};
#[cfg(test)]
use mj_core::config::Config;
use mj_core::state::{MaterializedSession, SessionRecord};
use mj_core::subagent::SubagentMetadata;

use mj_chat::chat::ChatElicitationDraft;
use mj_chat::selection::{
    FrameSurfaces, SelectionAction, SelectionRange, SelectionState, SurfaceId,
};
use mj_controller::controller::Controller;
use mj_controller::controller::update::StartupUpdateNotice;
use mj_controller::session_manager::{
    SessionManagerControl, SessionManagerShutdown, SessionManagerUpdates, ViewError,
};
use mj_core::workspace::{ConversationLayout, PaneSizes};
use mj_tui::tile_layout::PaneId;
use mj_tui::{
    CommandId, DashboardAction, DashboardState, ImportProfileOption, KeyRoute,
    PreparedMaterializedSessionDetail, SessionOperationKind, resume_profile_placeholders,
};
use ratatui::layout::Direction;
use tokio::sync::mpsc::{Receiver, Sender, UnboundedReceiver, UnboundedSender};
use tokio::sync::watch;
use tokio_stream::StreamExt as _;

use crate::TerminalGuard;
use crate::dashboard::composer_drafts::ComposerDraftCache;
use crate::dashboard::io::{
    ActiveLifecycleOperation, DashboardIoUpdate, LifecycleReload, report,
    spawn_checkpoint_archive_size_refresh, spawn_clipboard_write, spawn_lifecycle_reload,
    spawn_materialized_session_projection, spawn_project_source_resolution,
    spawn_stopped_subagent_transcript, spawn_stored_session_summary,
};
use crate::import::{
    DashboardImportRequest, DashboardImportTaskResult, DashboardImportUpdate,
    PendingDashboardImport, spawn_dashboard_import,
};
use crate::pollers::{
    DashboardLifecycleUpdate, Feed, RuntimeStateUpdate, WorkerDiagnosisTracker,
    apply_worker_poll_update, complete_manual_quota_refresh, session_target_is_pollable,
    spawn_remote_dashboard_worker_poller, spawn_worker_diagnosis,
};
use crate::session_presentation::{apply_lifecycle_display, apply_worker_activity, lifecycle_kind};

/// Redraw cadence for displays that move with the wall clock: turn timers,
/// countdowns, and elapsed times.
const DASHBOARD_CLOCK_TICK: Duration = Duration::from_secs(1);

/// How long the surface waits for stored session summaries before it opens a
/// conversation anyway. The summaries decide which session has the newest
/// activity; a stalled read must not leave the screen without a conversation.
const STARTUP_SESSION_WAIT: Duration = Duration::from_secs(2);

/// Whether the surface still gets to choose which conversation it opens on.
///
/// It waits for the stored summaries, because those carry the activity times
/// the choice compares — but only for [`STARTUP_SESSION_WAIT`], and only until
/// the user makes the choice themselves.
#[derive(Debug)]
struct StartupSession {
    /// Live sessions whose stored summary has not come back yet.
    pending_summaries: BTreeSet<String>,
    /// False once the choice has been made, or taken away.
    open_pending: bool,
    deadline: std::time::Instant,
}

impl StartupSession {
    /// Nothing to choose: the workspace has no live session, or one is
    /// already open.
    fn idle() -> Self {
        let now = std::time::Instant::now();
        Self {
            pending_summaries: BTreeSet::new(),
            open_pending: false,
            deadline: now,
        }
    }

    fn begin(session_ids: impl IntoIterator<Item = String>, now: std::time::Instant) -> Self {
        let pending_summaries = session_ids.into_iter().collect::<BTreeSet<_>>();
        Self {
            open_pending: !pending_summaries.is_empty(),
            pending_summaries,
            deadline: now + STARTUP_SESSION_WAIT,
        }
    }

    /// One session has answered, whether its summary loaded or failed.
    fn summary_arrived(&mut self, session_id: &str) {
        self.pending_summaries.remove(session_id);
    }

    /// The user acted, so the choice is theirs now.
    fn cancel(&mut self) {
        self.open_pending = false;
    }

    /// Whether the pick is still to come. While it is, nothing else may open a
    /// conversation on the surface's behalf.
    fn pick_pending(&self) -> bool {
        self.open_pending
    }

    /// Whether the pick should run now. Answering `true` once retires the
    /// choice, so a later tick cannot open a second conversation.
    fn ready(&mut self, now: std::time::Instant) -> bool {
        if !self.open_pending {
            return false;
        }
        if !self.pending_summaries.is_empty() && now < self.deadline {
            return false;
        }
        self.open_pending = false;
        true
    }
}

/// The live session the surface should open on: the one with the newest
/// recorded activity.
///
/// Ties break by newest creation time and then by the larger session id, so
/// the choice is the same on every run. When no summary carried an activity
/// time — none is stored yet, or every read failed — every session ranks equal
/// on the first key and creation time decides, which is the intended fallback
/// rather than an accident.
fn startup_session_choice<'a>(
    workspace_id: Option<&str>,
    sessions: impl IntoIterator<Item = &'a SessionRecord>,
    activity_at_ms: impl Fn(&str) -> Option<u64>,
) -> Option<String> {
    sessions
        .into_iter()
        .filter(|session| {
            Some(session.workspace_id.as_str()) == workspace_id
                && session.state.is_active()
                // A failed target has no worker: opening it is a decision
                // for the person, not a place to start.
                && session.state != mj_core::state::SessionState::Error
        })
        .max_by(|left, right| {
            activity_at_ms(&left.id)
                .unwrap_or(0)
                .cmp(&activity_at_ms(&right.id).unwrap_or(0))
                // `compare_by_creation` orders oldest first, so the newer of
                // the two is the greater under `max_by`.
                .then_with(|| left.compare_by_creation(right))
                .then_with(|| left.id.cmp(&right.id))
        })
        .map(|session| session.id.clone())
}
/// Fastest activity animation; individual styles advance from monotonic time.
const ANIMATION_TICK: Duration =
    Duration::from_millis(mj_chat::spinner::SPINNER_REDRAW_INTERVAL_MS as u64);
/// Scroll cadence while a drag is held past a scrollable surface's edge.
const SELECTION_AUTOSCROLL_TICK: Duration = Duration::from_millis(80);
pub(crate) const QUOTA_REFRESH_NOTICE: &str = "Refreshing targets and quotas…";
pub(crate) const QUOTA_REFRESHED_NOTICE: &str = "Targets and quotas refreshed.";

#[derive(Debug)]
pub(crate) enum DashboardExit {
    Normal,
    Detached(DetachedSessions),
    Interrupted,
    Restart {
        target: crate::daemon::UpgradeTarget,
        resume: Box<UpgradeResume>,
    },
}

#[derive(Debug, Clone, Copy)]
pub(crate) enum DetachedSessions {
    Known(usize),
    DaemonNotRunning,
    Unknown,
}

pub(crate) use mj_client::operations::CriticalOperationTracker;

fn shutdown_wait_notice(blockers: &[String]) -> Option<String> {
    match blockers {
        [] => None,
        [blocker] => Some(format!("Waiting for {blocker} to complete before exiting")),
        blockers => Some(format!(
            "Waiting for {} operations to complete before exiting",
            blockers.len()
        )),
    }
}

/// When each step of the last dashboard exit began. The dashboard records its
/// steps; `main` adds the runtime shutdown and logs them all in one line just
/// before the process exits, so a slow quit names the step that waited.
#[derive(Debug, Clone, Copy)]
struct QuitTimings {
    /// `None` when the loop ended without a quit request.
    requested_at: Option<Instant>,
    loop_ended_at: Instant,
    auto_afk_started_at: Instant,
    auto_afk_finished_at: Instant,
    saves_started_at: Instant,
    saves_finished_at: Instant,
    session_manager_started_at: Instant,
    session_manager_finished_at: Instant,
    dashboard_drop_started_at: Instant,
    dashboard_drop_finished_at: Instant,
    returned_at: Instant,
    attachment_shutdown: Duration,
    detach_connect: Duration,
    detach_request: Duration,
}

static QUIT_TIMINGS: std::sync::Mutex<Option<QuitTimings>> = std::sync::Mutex::new(None);

/// Logs the last dashboard exit's steps. `runtime_shutdown_started` is when
/// `main` began shutting the runtime down, which ends the teardown step.
pub(crate) fn log_quit_timings(runtime_shutdown_started: Instant) {
    let Some(timings) = QUIT_TIMINGS
        .lock()
        .unwrap_or_else(|e| e.into_inner())
        .take()
    else {
        return;
    };
    let ms = |from: Instant, to: Instant| to.saturating_duration_since(from).as_millis();
    let exited_at = Instant::now();
    let started_at = timings.requested_at.unwrap_or(timings.loop_ended_at);
    tracing::info!(
        total_ms = ms(started_at, exited_at),
        pending_writes_ms = ms(started_at, timings.loop_ended_at),
        detach_count_ms = ms(timings.loop_ended_at, timings.auto_afk_started_at),
        auto_afk_ms = ms(timings.auto_afk_started_at, timings.auto_afk_finished_at),
        terminal_restore_ms = ms(timings.auto_afk_finished_at, timings.saves_started_at),
        final_saves_ms = ms(timings.saves_started_at, timings.saves_finished_at),
        session_manager_ms = ms(
            timings.session_manager_started_at,
            timings.session_manager_finished_at
        ),
        cleanup_ms = ms(
            timings
                .saves_started_at
                .min(timings.session_manager_started_at),
            timings
                .saves_finished_at
                .max(timings.session_manager_finished_at)
        ),
        dashboard_drop_ms = ms(
            timings.dashboard_drop_started_at,
            timings.dashboard_drop_finished_at
        ),
        attachment_shutdown_ms = timings.attachment_shutdown.as_millis(),
        detach_connect_ms = timings.detach_connect.as_millis(),
        detach_request_ms = timings.detach_request.as_millis(),
        teardown_ms = ms(timings.returned_at, runtime_shutdown_started),
        runtime_shutdown_ms = ms(runtime_shutdown_started, exited_at),
        quit_requested = timings.requested_at.is_some(),
        "the dashboard exited"
    );
}

/// Record main's sequential attachment teardown in the same exit record as
/// the dashboard-owned cleanup stages.
pub(crate) fn record_attachment_teardown(
    dashboard_drop_finished_at: Instant,
    attachment_shutdown: Duration,
    detach_connect: Duration,
    detach_request: Duration,
) {
    if let Some(timings) = QUIT_TIMINGS
        .lock()
        .unwrap_or_else(|e| e.into_inner())
        .as_mut()
    {
        timings.dashboard_drop_finished_at = dashboard_drop_finished_at;
        timings.attachment_shutdown = attachment_shutdown;
        timings.detach_connect = detach_connect;
        timings.detach_request = detach_request;
    }
}

/// Bound acknowledgements, not the daemon's accepted mutation. A timeout must
/// report uncertain durability and must not replay the mutation.
async fn finish_shutdown_save(
    label: &str,
    deadline: tokio::time::Instant,
    save: impl std::future::Future<Output = Result<()>>,
) -> Result<()> {
    tokio::time::timeout_at(deadline, save)
        .await
        .map_err(|_| {
            anyhow::anyhow!(
                "The daemon did not acknowledge {label} before exit; the save may still complete"
            )
        })?
        .with_context(|| format!("Could not save {label} before exit"))
}

pub(crate) struct ActiveDashboardImport {
    task_id: u64,
    pub(crate) cancelled: Arc<AtomicBool>,
}

/// A local form snapshot together with the relay frontier at which it was
/// captured. A projection older than that frontier must not invalidate a
/// freshly saved draft while an attachment is still settling.
#[derive(Debug, serde::Serialize, serde::Deserialize)]
struct CachedQuestionDraft {
    draft: ChatElicitationDraft,
    captured_event_ordinal: u64,
}

/// Everything one dashboard run owns.
pub(crate) struct DashboardContext {
    terminal: TerminalGuard,
    pub(crate) controller: Controller,
    pub(crate) workspace_id: String,
    pub(crate) client_id: String,
    pub(crate) dashboard: DashboardState,
    pane_size_persistence: workspace_settings::WorkspaceSettingPersistence<PaneSizes>,
    sidebar_size_persistence: workspace_settings::WorkspaceSettingPersistence<mj_tui::PaneSize>,
    layout_persistence: workspace_settings::WorkspaceSettingPersistence<ConversationLayout>,
    known_workspace_layouts: BTreeSet<String>,
    /// The conversation pane arrangement loaded for each workspace. M4 hands
    /// these to the terminal UI; until then they are only stored and saved.
    workspace_layouts: BTreeMap<String, ConversationLayout>,
    /// One notifications bar for the whole process: the dashboard and every
    /// chat view opened from it report through this shared handle.
    notices: mj_chat::chat::Notices,
    /// When the "daemon is running again" notice went up, so the clock tick
    /// can take it down again. Nothing else clears it on an idle dashboard.
    daemon_running_again_since: Option<std::time::Instant>,
    /// Terminal input remains owned by this event loop, including during Setup.
    events: Option<event::EventStream>,
    login: Option<login_terminal::ActiveLogin>,
    /// The startup splash, drawn in place of the dashboard until it has
    /// played out. Everything behind it is already running.
    splash: Option<crate::splash::SplashPlayback>,
    /// Every warm conversation, keyed by session id: one for each pane that
    /// shows a session. All of them are pumped on every loop iteration, so a
    /// conversation stays current whether or not it is the one with the
    /// keyboard, and moving between panes is a redraw rather than a rebuild.
    pub(crate) chats: BTreeMap<String, mj_chat::chat::ActiveChat>,
    /// Live session views published by the controller runtime feed.
    pub(crate) runtime_sessions:
        mj_core::snapshot_map::SnapshotMap<String, mj_client::daemon::RuntimeSessionView>,
    /// The last record of each session that left the runtime feed while a
    /// chat still showed it. The feed carries only live sessions, but the
    /// chat still detaches, and this says where its draft and read position
    /// belong. Kept only while the chat exists.
    pub(crate) departed_records: BTreeMap<String, SessionRecord>,
    /// In-memory form drafts for sessions that are not currently attached.
    /// Each value retains its complete request identity (and may contain one
    /// primary and one deferred reviewer form), so an id reused by a changed
    /// form cannot inherit old answers.
    question_drafts: BTreeMap<String, Vec<CachedQuestionDraft>>,
    transcript_positions: BTreeMap<String, mj_chat::chat::TranscriptPosition>,
    question_targets_seen: BTreeMap<String, BTreeSet<String>>,
    /// Composer text is owned by this terminal once a session is opened. The
    /// inherited shared value is retained only as a compare-and-clear baseline
    /// for the detach persistence task.
    composer_drafts: ComposerDraftCache,
    composer_daemon_requests: BTreeMap<String, mj_chat::chat::ChatDaemonSender>,
    /// Retain save failures so quitting cannot erase their notice before it is read.
    draft_save_failures: BTreeMap<String, String>,
    pending_draft_recoveries: BTreeMap<String, Vec<drafts::PendingDraftRecovery>>,
    /// Session-manager attachment is asynchronous: an actor may need to
    /// answer from a worker or relay before a chat can be built. Each pane
    /// runs its own attach, so opening one conversation never cancels
    /// another.
    pub(crate) opening_chat_sessions: BTreeMap<PaneId, String>,
    attachments: BTreeMap<String, attachment::SessionAttachment>,
    /// The sessions the last frame drew a conversation for. Read receipts
    /// follow what was on screen, which is one pane today and every drawn
    /// pane once the panes render themselves.
    drawn_chat_sessions: Vec<String>,
    /// Which conversation the surface opens on, and whether it is still the
    /// surface's choice to make.
    startup: StartupSession,
    go_context_refresh: Option<(String, std::time::Instant)>,
    go_context_in_flight: bool,
    /// Sessions whose checkout is being read right now, so a slow target is
    /// asked once rather than once per tick.
    git_probes_in_flight: BTreeSet<String>,
    go_selection_requested: Option<String>,
    go_selection_in_flight: bool,
    /// The notice generation the frame on screen was drawn from. Background
    /// work writes the shared notice slot without waking the loop, so the
    /// once-a-second clock compares against this to notice one.
    drawn_notice_generation: u64,
    /// The poll targets are recomputed only after the controller may have
    /// changed.
    pub(crate) controller_changed: bool,
    pub(crate) quit_detached: bool,
    /// When the person asked to quit; the quit timing log measures from here.
    shutdown_requested_at: Option<Instant>,
    pub(crate) critical_operations: CriticalOperationTracker,
    critical_operations_changed: watch::Receiver<u64>,
    /// Built here because it reads the scheduler statistics of the thread
    /// that opens the dashboard, which is the thread that runs its loop.
    loop_stalls: loop_stalls::Meter,
    /// What the two-second keep-alive last saw. It never starts a daemon, so
    /// a daemon that goes away stays away until the user asks for it back.
    daemon_presence: watch::Receiver<crate::daemon::DaemonPresence>,
    /// The build of the daemon the keep-alive last attached to, which the
    /// Workspaces pane stamps so a person can see which daemon is in use.
    daemon_build: watch::Receiver<Option<String>>,
    auto_afk: auto_afk::AutoAfkReporter,

    /// What the daemon says about quota. The daemon is the only prober; this
    /// process never asks a provider.
    quota: Feed<watch::Receiver<mj_client::quota::QuotaSnapshot>>,
    profile_capabilities:
        Feed<watch::Receiver<mj_core::profile_capabilities::ProfileCapabilitiesSnapshot>>,
    /// The daemon's finished-cycle count when the person last pressed
    /// Refresh, until a later cycle ends.
    pub(crate) manual_quota_refresh_cycles: Option<u64>,
    /// The daemon's finished-cycle count in the latest snapshot.
    pub(crate) quota_cycles: u64,
    pub(crate) target_test_cancel: Option<Arc<AtomicBool>>,
    pub(crate) path_input_job: Option<(String, Arc<AtomicBool>)>,
    /// The completion request in flight, with the draft it was asked for. A
    /// newer request or a changed draft cancels it.
    pub(crate) completion_job: Option<(String, Arc<AtomicBool>)>,
    /// The cancellable worker resolving an isolated session's network clone
    /// plan, keyed by the TUI generation that requested it.
    pub(crate) session_preflight_cancel: Option<(u64, Arc<AtomicBool>)>,

    worker: Feed<SessionManagerUpdates>,
    runtime_state: Feed<watch::Receiver<RuntimeStateUpdate>>,
    runtime_alerts: Feed<UnboundedReceiver<(u64, Vec<mj_client::runtime_feed::AlertEvent>)>>,
    runtime_subagent_parents: watch::Sender<BTreeSet<String>>,
    runtime_health: Feed<watch::Receiver<mj_daemon::pollers::RuntimeFeedHealth>>,
    /// Reviews the daemon is running. The chat renders one of these rather
    /// than driving a review of its own.
    runtime_reviews: Feed<watch::Receiver<Vec<mj_daemon::review_host::RuntimeReviewView>>>,
    /// Background events the daemon reported. Only ones newer than
    /// `reported_notice_id` reach the notice bar, so a surface that attaches
    /// late does not replay a backlog.
    runtime_notices: Feed<watch::Receiver<Vec<crate::daemon::RuntimeNotice>>>,
    reported_notice_id: Option<u64>,
    /// Dashboard requests made on the person's behalf (`mj ui`). Only ones
    /// newer than those present at attach are applied.
    runtime_ui_requests: Feed<watch::Receiver<Vec<mj_client::ui_request::UiRequest>>>,
    ui_request_cursor: mj_client::ui_request::UiRequestCursor,
    /// What the applied requests asked of the host, run after the frame's
    /// own action.
    ui_request_actions: Vec<DashboardAction>,
    /// Last complete review projection, retained even while the session list
    /// is on screen so a subsequently opened chat starts in the right state.
    runtime_review_views: BTreeMap<String, Vec<mj_daemon::review_host::RuntimeReviewView>>,
    runtime_config: Feed<watch::Receiver<mj_daemon::pollers::RuntimeLaunchConfig>>,
    pending_runtime_updates: Vec<io::PendingRuntimeUpdate>,
    remote_lifecycle_operations: BTreeMap<String, drains::RemoteLifecycleObservation>,
    /// A workspace the user just created, opened once the feed carries it.
    pending_workspace_selection: Option<String>,
    pub(crate) worker_commands_tx: SessionManagerControl,
    worker_shutdown: Option<SessionManagerShutdown>,
    worker_diagnoses: WorkerDiagnosisTracker,

    pub(crate) lifecycle_updates_tx: UnboundedSender<DashboardLifecycleUpdate>,
    lifecycle: Feed<UnboundedReceiver<DashboardLifecycleUpdate>>,
    pub(crate) lifecycle_operations: BTreeMap<String, ActiveLifecycleOperation>,

    import_updates_tx: Sender<(u64, ImportProfileOption)>,
    import_profiles: Feed<Receiver<(u64, ImportProfileOption)>>,
    pub(crate) import_task_tx: Sender<DashboardImportUpdate>,
    import_tasks: Feed<Receiver<DashboardImportUpdate>>,
    pub(crate) pending_import: Option<PendingDashboardImport>,
    pub(crate) import_discovery_id: u64,
    /// One scan cache for the process, so reopening the resume dialog
    /// reparses only the native session files that changed.
    pub(crate) native_scan_cache: mj_controller::import::NativeScanCache,
    pub(crate) next_import_task_id: u64,
    pub(crate) active_import: Option<ActiveDashboardImport>,
    /// At most one desktop clipboard IPC request is allowed at a time. The
    /// request itself runs on a blocking worker; this flag keeps repeated
    /// Ctrl-V key repeats from creating an unbounded queue of reads.
    pub(crate) clipboard_read_in_flight: bool,
    startup_prompts: startup_prompts::StartupPrompts,
    /// Pane-scoped text selection, driven by the mouse events this loop
    /// intercepts before the views see them.
    selection: SelectionState,
    /// Text under the selection, read out of the buffer the last draw
    /// produced. Copy redraws first, so it never reads a stale frame.
    selection_text: Option<String>,

    pub(crate) wiki_search_task: Option<(u64, tokio_util::sync::DropGuard)>,
    /// Own debounce and network reads for the current filter query.
    sessions_text_task: Option<tokio_util::sync::DropGuard>,
    wiki_sync_task: Option<(u64, tokio_util::sync::DropGuard)>,
    sessions_sync_task: Option<(u64, tokio_util::sync::DropGuard)>,
    usage_report: usage_report::UsageReportLoader,

    pub(crate) dashboard_io_tx: UnboundedSender<DashboardIoUpdate>,
    dashboard_io: Feed<UnboundedReceiver<DashboardIoUpdate>>,
    pub(crate) web_request_generation: u64,
    pub(crate) web_request_cancel: Option<tokio_util::sync::DropGuard>,
    summary_reads: summary_reads::SummaryReads,
    materialized_projection_permits: Arc<tokio::sync::Semaphore>,
    materialized_projections_in_flight: BTreeSet<String>,
    pending_materialized_projections: BTreeMap<String, (MaterializedProjection, u64)>,
    project_sources_in_flight: BTreeSet<String>,
    read_receipts: read_receipts::ReadReceipts,

    checkpoint_archive_targets_seen: BTreeMap<String, std::path::PathBuf>,
    checkpoint_archive_generation: u64,
    checkpoint_archive_pending: BTreeMap<String, u64>,
    checkpoint_archive_records: mj_core::snapshot_map::SnapshotMap<String, std::path::PathBuf>,
}

/// One worker publication, kept together while background projections coalesce.
pub(crate) struct MaterializedProjection {
    materialized: MaterializedSession,
    assessment: Option<std::sync::Arc<mj_core::assessment::TurnAssessment>>,
}

impl From<MaterializedSession> for MaterializedProjection {
    fn from(materialized: MaterializedSession) -> Self {
        Self {
            materialized,
            assessment: None,
        }
    }
}

impl From<mj_core::state::ManagedSessionSnapshot> for MaterializedProjection {
    fn from(snapshot: mj_core::state::ManagedSessionSnapshot) -> Self {
        Self {
            materialized: snapshot.materialized,
            assessment: snapshot.operational.assessment.clone(),
        }
    }
}

fn enqueue_materialized_projection(
    in_flight: &mut BTreeSet<String>,
    pending: &mut BTreeMap<String, (MaterializedProjection, u64)>,
    projection: MaterializedProjection,
    viewed_through_event_ordinal: u64,
) -> Option<(MaterializedProjection, u64)> {
    let session_id = projection.materialized.session_id.clone();
    if !in_flight.insert(session_id.clone()) {
        let replace = pending.get(&session_id).is_none_or(|(queued, _)| {
            projection.materialized.applied_event_ordinal
                >= queued.materialized.applied_event_ordinal
        });
        if replace {
            pending.insert(session_id, (projection, viewed_through_event_ordinal));
        }
        return None;
    }
    Some((projection, viewed_through_event_ordinal))
}

/// The top level of the Git worktree `mj` was started in, or `None` outside
/// one. The new-session wizard offers it as the local project.
fn launch_repository_top_level() -> Option<std::path::PathBuf> {
    if mj_core::config::DaemonConfig::load_placement(&mj_core::config::config_path())
        .ok()?
        .runtime
        == mj_core::config::DaemonRuntime::Ssh
    {
        return None;
    }

    let directory = std::env::current_dir().ok()?;
    let output = std::process::Command::new("git")
        .args(["rev-parse", "--show-toplevel"])
        .current_dir(&directory)
        .stdin(std::process::Stdio::null())
        .stderr(std::process::Stdio::null())
        .output()
        .ok()?;
    if !output.status.success() {
        return None;
    }
    let top_level = String::from_utf8(output.stdout).ok()?;
    let top_level = top_level.trim();
    (!top_level.is_empty()).then(|| std::path::PathBuf::from(top_level))
}

/// What the attachment keep-alive reports about the daemon, for the
/// dashboard to watch: whether one answers, and which build it is.
pub(crate) struct DaemonReports {
    pub(crate) presence: watch::Receiver<crate::daemon::DaemonPresence>,
    pub(crate) build: watch::Receiver<Option<String>>,
}

pub(crate) async fn run_dashboard_for_workspace(
    loaded: LoadedDashboard,
    screen: DashboardScreen,
    open_workspace_manager: bool,
    go: Option<(mj_tui::GoMode, bool)>,
    daemon: DaemonReports,
    resume: Option<UpgradeResume>,
    mut update_notice: Option<StartupUpdateNotice>,
) -> Result<DashboardExit> {
    let DashboardScreen {
        terminal,
        events,
        termination,
        splash,
    } = screen;
    let mut context = DashboardContext::open(loaded, terminal, events, daemon)?;
    context.splash = splash;
    let automatic_setup = resume.is_none() && go.is_none() && !open_workspace_manager;
    if let Some(resume) = resume {
        context.restore_upgrade(resume).await;
    }
    if automatic_setup {
        // First-run setup decides whether this is a new installation from
        // whether the configuration is empty, so nothing else may add to it
        // first.
        context.dashboard.hold_availability_check();
        io::spawn_first_run_setup(
            context.dashboard_io_tx.clone(),
            context.critical_operations.clone(),
        );
    }
    let mut restart_executable = None;
    if go.is_none() {
        let launch = mj_core::runtime::spawn_blocking(launch_repository_top_level)
            .await
            .context("find the repository mj was started in")?;
        context.dashboard.set_launch_project_directory(launch);
    }
    if let Some((mode, setup)) = go {
        let modes = mj_core::runtime::spawn_blocking(crate::go::saved_workspace_modes)
            .await
            .context("load project workspace settings task failed")??;
        context.dashboard.register_go_workspaces(modes);
        context.cancel_startup_session();
        // The daemon holds every record, stopped ones included, so it
        // chooses the session to start in.
        let startup = match context.dashboard.active_workspace_id().map(str::to_owned) {
            Some(workspace_id) => {
                let client = crate::daemon::connect_or_start().await?.http().await?;
                let startup = client
                    .go_startup_session(workspace_id, mode.last_session_id.clone())
                    .await?;
                if let Some(record) = startup
                    .as_ref()
                    .filter(|record| record.state == mj_core::state::SessionState::Stopped)
                {
                    let current = client
                        .session_record_with_verdict(record.id.clone())
                        .await?;
                    current.map(|current| {
                        let record = current.record.clone();
                        context.dashboard.remember_stopped_record(current);
                        record
                    })
                } else {
                    startup
                }
            }
            None => None,
        };
        let action = context.dashboard.begin_go(mode, setup, startup);
        actions::apply_dashboard_action(&mut context, action).await?;
    }
    if open_workspace_manager {
        let action = context.dashboard.begin_workspace_manager();
        actions::apply_dashboard_action(&mut context, action).await?;
    }
    // Two things a first launch may have to say, and inside tmux it has both:
    // that the multiplexer takes ctrl+b before the dashboard sees it, and that
    // the prefix leads to the key list and the command list. They queue rather
    // than write the notice bar here, because this launch may still be opening
    // a restored conversation and reporting on that; a hint written over those
    // reports would be recorded as shown without ever being drawn.
    let mut hints = crate::hints::PendingHints::new(crate::hints::SeenHints::load());
    let prefix = context.dashboard.keybinds().prefix_label();
    if let Some(multiplexer) = crate::hints::multiplexer_name()
        && prefix == mj_core::config::DEFAULT_PREFIX
    {
        hints.queue(
            crate::hints::Hint::PrefixCollision,
            format!(
                "{prefix} is {multiplexer}'s prefix too: press it twice, or set [keys] prefix."
            ),
        );
    }
    hints.queue(
        crate::hints::Hint::PrefixKeys,
        format!("Press {prefix} ? for every key and {prefix} : for every command."),
    );
    // `interval_at` so the first tick is a period away rather than immediate,
    // and `Delay` so a tick that was gated off does not fire a burst to catch
    // up when it comes back.
    let mut clock_tick = tokio::time::interval_at(
        tokio::time::Instant::now() + DASHBOARD_CLOCK_TICK,
        DASHBOARD_CLOCK_TICK,
    );
    clock_tick.set_missed_tick_behavior(tokio::time::MissedTickBehavior::Delay);
    let mut animation_tick =
        tokio::time::interval_at(tokio::time::Instant::now() + ANIMATION_TICK, ANIMATION_TICK);
    animation_tick.set_missed_tick_behavior(tokio::time::MissedTickBehavior::Delay);
    // Only armed while a held pointer sits at a scrollable surface's edge, so
    // an idle dashboard never ticks on it.
    let mut autoscroll_tick = tokio::time::interval(SELECTION_AUTOSCROLL_TICK);
    autoscroll_tick.set_missed_tick_behavior(tokio::time::MissedTickBehavior::Delay);
    let mut splash_tick = tokio::time::interval(crate::splash::FRAME);
    splash_tick.set_missed_tick_behavior(tokio::time::MissedTickBehavior::Skip);

    // A wakeup applies what it brought and marks the surface out of date; the
    // pacer decides when a frame shows it. `ratatui` writes only the cells
    // that differ, but building a frame costs the same whatever moved, so
    // background updates share one frame per interval while input is drawn
    // at once. The first frame is drawn before anything is awaited.
    let mut pacer = FramePacer::new(FRAME_INTERVAL);
    pacer.mark_urgent();
    // Startup awaited the daemon and restored state before this point; the
    // first pass starts here, so only the first frame's own work is counted.
    context.loop_stalls.forget_pass();
    loop {
        context.loop_stalls.phase(loop_stalls::Phase::Housekeeping);
        context.update_subagent_scope();
        context.reconcile_stored_session_summaries();
        if context.shutdown_requested_at.is_none() {
            context.refresh_controller_derived_state();
            context.start_sessions_text_search();
            context.reconcile_wiki_syncs();
        }
        // The startup update notice waits for the same settled surface as a
        // hint, so its display time starts once it can be drawn rather than
        // behind the splash, and it goes first so the hints wait for it.
        if context.ready_for_a_hint()
            && let Some(notice) = update_notice.take()
        {
            match notice {
                StartupUpdateNotice::Available(text) => context.dashboard.set_notice(text),
                StartupUpdateNotice::Failed(text) => context.dashboard.set_failure_notice(text),
            }
            pacer.mark_urgent();
        }
        // A hint that reaches the bar needs the frame that draws it, whatever
        // this wakeup was otherwise going to do: the next pass records it as
        // shown.
        if hints.pump(
            &context.notices,
            context.ready_for_a_hint(),
            std::time::Instant::now(),
        ) {
            pacer.mark_urgent();
        }
        context.loop_stalls.phase(loop_stalls::Phase::Draw);
        let started = tokio::time::Instant::now();
        if pacer.should_draw(started) {
            context.draw()?;
            pacer.drew(started, tokio::time::Instant::now());
        }
        context.loop_stalls.phase(loop_stalls::Phase::Notifications);
        // After the frame, so a bell never precedes the row it is about.
        if !pacer.pending() {
            context.emit_notifications()?;
        }
        context.loop_stalls.phase(loop_stalls::Phase::Housekeeping);
        let now = tokio::time::Instant::now();
        let feed_gate = pacer.feed_gate(now);
        let deferred_frame = pacer.deferred_frame(now);
        let mut input = false;
        let mut action = DashboardAction::None;
        let mut chat_outcome = mj_chat::chat::ChatEventOutcome::None;
        // The winning arm takes the message that woke the loop; the drains
        // below batch whatever is queued behind it. The order is the
        // priority: input first, so a key never waits behind a feed, then
        // the timers, which fire at most once per period and so cannot
        // starve the feeds after them. Feeds are held until a paced frame
        // could show what they bring.
        context.loop_stalls.select_started();
        tokio::select! {
            biased;
            _ = termination.cancelled(), if context.shutdown_requested_at.is_none() => {
                context.loop_stalls.woke("termination");
                context.begin_shutdown(false);
                pacer.mark_urgent();
            }
            event = next_terminal_event(&mut context.events) => {
                context.loop_stalls.woke("input");
                input = true;
                pacer.mark_urgent();
                let Some(event) = event else { break };
                let mut event = event?;
                if auto_afk::is_operator_input(&event) {
                    context.auto_afk.input();
                }
                if context.shutdown_requested_at.is_some() {
                    continue;
                }
                // Nothing behind the splash has been seen, so nothing there
                // should act on input yet.
                if context.splash.is_some() {
                    continue;
                }
                if context.login.is_some() {
                    context.login_event(event);
                    continue;
                }
                // The user acting is the strongest signal there is about which
                // conversation they want, so it takes the choice away from the
                // startup pick before that pick can override their input.
                if matches!(event, Event::Key(_) | Event::Mouse(_) | Event::Paste(_)) {
                    context.cancel_startup_session();
                }
                // Key repeats and pastes arrive as several ready events, and
                // they coalesce into one frame; the first event that asks for
                // work ends the batch so that dispatch still follows input
                // order. Within the batch, only an event that is resolved
                // against the frame needs that frame rebuilt first: a pointer
                // is hit-tested against the controls the last frame registered,
                // and a modal opened by the previous key registers its controls
                // on the frame after it opens. An event that changed nothing
                // leaves the frame current, so it needs no rebuild.
                let mut previous_consumed = false;
                loop {
                    if (previous_consumed
                        && (matches!(event, Event::Mouse(_)) || context.dashboard.modal_open()))
                        || context.dashboard.notification_input_needs_frame()
                    {
                        context.loop_stalls.phase(loop_stalls::Phase::Draw);
                        context.draw()?;
                        context.loop_stalls.phase(loop_stalls::Phase::Arm);
                    }
                    if opening_cancel_event(&event, context.focused_pane_is_opening(), context.dashboard.modal_open(), context.dashboard.notification_form_owns_keyboard()) {
                        context.cancel_chat_open();
                        context.dashboard.focus_sessions();
                        context.dashboard.set_notice("Session opening cancelled. Press Enter in Sessions to retry.");
                        break;
                    }
                    // The prefix router runs here and nowhere else: this loop
                    // forwards the literal doubled prefix into the panes and
                    // the composer, and a second pass down there would arm the
                    // prefix again on that very key.
                    let route = context.dashboard.route_bound_key_event(&event);
                    let route = match route {
                        KeyRoute::Command { id, .. }
                            if !context.dashboard.command_allowed_now(id) =>
                        {
                            KeyRoute::Consumed
                        }
                        route => route,
                    };
                    let (consumed, batched) = if let KeyRoute::Command { id, index } = route {
                        context.dashboard.cancel_all_component_pointers(&mut context.chats);
                        // Detaching from an open conversation has to save the
                        // draft and the read cursor, which is the chat's own
                        // bookkeeping rather than the dashboard's.
                        if id == CommandId::QuitDetach
                            && let Some(chat) = context.visible_chat()
                        {
                            chat_outcome = chat.detach();
                        } else if id == CommandId::SwitchWorkspace {
                            action = index
                                .map(|index| context.dashboard.select_workspace_index(index))
                                .unwrap_or(DashboardAction::None);
                        } else {
                            action = context.dashboard.dispatch_command(id);
                        }
                        (true, false)
                    } else if route == KeyRoute::Consumed {
                        (true, false)
                    } else {
                        // Selection sees mouse and Esc first: a drag inside a
                        // pane belongs to the engine, and everything else
                        // comes back out for the view.
                        match context.route_selection(event) {
                            SelectionRouting::Consumed => (true, true),
                            SelectionRouting::Copy { surface, range } => {
                                context.copy_selection(surface, range)?;
                                (true, true)
                            }
                            SelectionRouting::Forward(event) => dispatch_event(
                                &mut context,
                                event,
                                &mut action,
                                &mut chat_outcome,
                            ),
                        }
                    };
                    previous_consumed = consumed;
                    if !batched {
                        break;
                    }
                    // A zero timeout rather than a no-op waker: `EventStream`
                    // arms its reader thread with the waker it was last polled
                    // with, so a no-op waker here would swallow the next wakeup.
                    let Ok(Some(next)) = tokio::time::timeout(
                        Duration::ZERO,
                        next_terminal_event(&mut context.events),
                    )
                    .await
                    else {
                        break;
                    };
                    event = next?;
                    if auto_afk::is_operator_input(&event) {
                        context.auto_afk.input();
                    }
                }
            }
            // A drag held past a scrollable surface's edge keeps scrolling it
            // and keeps extending the selection, the way a held pointer does
            // in a terminal's own selection.
            _ = autoscroll_tick.tick(), if context.autoscroll_request().is_some() => {
                context.loop_stalls.woke("autoscroll");
                input = true;
                pacer.mark_urgent();
                context.apply_autoscroll()?;
            }
            () = tokio::time::sleep_until(deferred_frame.unwrap_or_else(frame_pacer::never)),
                if deferred_frame.is_some() => {
                context.loop_stalls.woke("deferred_frame");
            }
            _ = splash_tick.tick(), if context.splash.is_some() => {
                context.loop_stalls.woke("splash");
                pacer.mark();
            }
            // Poll displayed time values without forcing a frame when none
            // of the visible clocks or countdowns changed.
            _ = clock_tick.tick() => {
                context.loop_stalls.woke("clock");
                let mut redraw = context.clock_tick_redraws();
                let presence = context.daemon_presence.borrow().clone();
                redraw |= reconcile_daemon_failure(
                    &mut context.dashboard,
                    &presence,
                    &mut context.daemon_running_again_since,
                    std::time::Instant::now(),
                );
                redraw |= expire_daemon_running_again(
                    &context.notices,
                    &mut context.daemon_running_again_since,
                    std::time::Instant::now(),
                );
                // The startup pick fires at most once, and opening the
                // conversation it chooses has to reach the screen.
                redraw |= context.maybe_open_startup_session();
                if redraw {
                    pacer.mark();
                }
            }
            // Input redraws never advance animations. Only visible activity
            // arms this timer; settled conversations keep the slow clock.
            _ = animation_tick.tick(), if context.needs_animation() => {
                context.loop_stalls.woke("animation");
                if context.dashboard.animation_changed()
                    || context.visible_chat().is_some_and(|chat| chat.animation_changed())
                {
                    pacer.mark();
                }
            }
            // Which daemon is in use: the keep-alive reports the build of
            // the daemon it attached to, and the Workspaces pane shows it.
            changed = context.daemon_build.changed() => {
                context.loop_stalls.woke("daemon_build");
                if changed.is_ok() {
                    let build = context.daemon_build.borrow_and_update().clone();
                    if context.dashboard.set_daemon_build(build.as_deref()) {
                        pacer.mark();
                    }
                }
            }
            // The keep-alive no longer starts a daemon, so a daemon that is
            // gone has to be visible instead of silently replaced.
            changed = context.daemon_presence.changed() => {
                context.loop_stalls.woke("daemon_presence");
                if changed.is_ok() {
                    pacer.mark();
                    let presence = context.daemon_presence.borrow_and_update().clone();
                    match presence {
                        crate::daemon::DaemonPresence::Upgraded(executable) => {
                            if context.shutdown_requested_at.is_none() {
                                restart_executable = Some(executable);
                                context.request_shutdown();
                            }
                        }
                        crate::daemon::DaemonPresence::Attached => {
                            show_daemon_reattached(&mut context.dashboard);
                            context.daemon_running_again_since = context
                                .dashboard
                                .notice()
                                .is_some_and(|notice| notice == DAEMON_RUNNING_AGAIN_NOTICE)
                                .then(std::time::Instant::now);
                        }
                        // The reason is already in the log. The notice bar is
                        // one line, so it carries the action instead.
                        crate::daemon::DaemonPresence::Missing(reason) => {
                            tracing::warn!(%reason, "the Mjolnir daemon is not running");
                            context.dashboard.set_failure_notice(DAEMON_UNAVAILABLE_NOTICE);
                        }
                    }
                }
            }
            Some(error) = context.auto_afk.errors.recv() => {
                context.loop_stalls.woke("auto_afk");
                context.dashboard.set_failure_notice(error);
                pacer.mark();
            }
            _ = context.critical_operations_changed.changed(),
                if context.shutdown_requested_at.is_some() => {
                context.loop_stalls.woke("critical_operations");
                pacer.mark_urgent();
            }
            () = context.sidebar_size_persistence.wait(), if context.sidebar_size_persistence.is_running() => {
                context.loop_stalls.woke("sidebar_size_persistence");
                pacer.mark();
            }
            () = context.pane_size_persistence.wait(), if context.pane_size_persistence.is_running() => {
                context.loop_stalls.woke("pane_size_persistence");
                pacer.mark();
            }
            () = context.layout_persistence.wait(), if context.layout_persistence.is_running() => {
                context.loop_stalls.woke("layout_persistence");
                pacer.mark();
            }
            // The warm chat's own feeds: remote command results, its clipboard
            // and history I/O, dictation, and the session view. They run
            // whether or not the chat is on screen, which is what keeps an
            // off-screen chat current.
            update = paced(feed_gate, login_terminal::pump(&mut context.login, &mut context.chats)) => {
                context.loop_stalls.woke("conversation terminals");
                pacer.mark();
                if let Some(update) = update {
                    context.accept_login_update(update);
                } else {
                    // Only conversations visible in the frame advance receipts.
                    context.acknowledge_visible_chats();
                }
            }
            update = paced(feed_gate, context.quota.wait()), if context.quota.is_open() => {
                context.loop_stalls.woke("quota");
                context.quota.accept(update);
            }
            update = paced(feed_gate, context.profile_capabilities.wait()), if context.profile_capabilities.is_open() => {
                context.loop_stalls.woke("profile_capabilities");
                context.profile_capabilities.accept(update);
            }
            update = paced(feed_gate, context.worker.wait()), if context.worker.is_open() => {
                context.loop_stalls.woke("worker");
                context.worker.accept(update);
            }
            update = paced(feed_gate, context.runtime_reviews.wait()), if context.runtime_reviews.is_open() => {
                context.loop_stalls.woke("runtime_reviews");
                context.runtime_reviews.accept(update);
            }
            update = paced(feed_gate, context.runtime_notices.wait()), if context.runtime_notices.is_open() => {
                context.loop_stalls.woke("runtime_notices");
                context.runtime_notices.accept(update);
            }
            update = paced(feed_gate, context.runtime_alerts.wait()), if context.runtime_alerts.is_open() => {
                context.loop_stalls.woke("runtime_alerts");
                context.runtime_alerts.accept(update);
            }
            update = paced(feed_gate, context.runtime_ui_requests.wait()), if context.runtime_ui_requests.is_open() => {
                context.loop_stalls.woke("runtime_ui_requests");
                context.runtime_ui_requests.accept(update);
            }
            update = paced(feed_gate, context.runtime_config.wait()), if context.runtime_config.is_open() => {
                context.loop_stalls.woke("runtime_config");
                context.runtime_config.accept(update);
            }
            update = paced(feed_gate, context.runtime_health.wait()), if context.runtime_health.is_open() => {
                context.loop_stalls.woke("runtime_health");
                context.runtime_health.accept(update);
            }
            update = paced(feed_gate, context.runtime_state.wait()), if context.runtime_state.is_open() => {
                context.loop_stalls.woke("runtime_state");
                context.runtime_state.accept(update);
            }
            update = paced(feed_gate, context.import_profiles.wait()), if context.import_profiles.is_open() => {
                context.loop_stalls.woke("import_profiles");
                context.import_profiles.accept(update);
            }
            update = paced(feed_gate, context.import_tasks.wait()), if context.import_tasks.is_open() => {
                context.loop_stalls.woke("import_tasks");
                context.import_tasks.accept(update);
            }
            update = paced(feed_gate, context.lifecycle.wait()), if context.lifecycle.is_open() => {
                context.loop_stalls.woke("lifecycle");
                context.lifecycle.accept(update);
            }
            update = paced(feed_gate, context.dashboard_io.wait()), if context.dashboard_io.is_open() => {
                context.loop_stalls.woke("dashboard_io");
                context.dashboard_io.accept(update);
            }
        }
        context.loop_stalls.phase(loop_stalls::Phase::DrainFeeds);
        if input {
            // The frame that shows this input is drawn before any queued
            // feed message is applied; the next wakeup drains them. Only the
            // bookkeeping that input itself can invalidate runs now.
            context.cancel_stale_path_input();
        } else if context.drain_feeds() {
            // A background message can be queued behind a timer that won the
            // select, and the drain applies it here. Its result has to reach
            // the screen even when the timer itself had nothing to show.
            pacer.mark();
        }
        context.loop_stalls.phase(loop_stalls::Phase::Persistence);
        if let Some(workspace_id) = context.dashboard.active_workspace_id()
            && context.known_workspace_layouts.contains(workspace_id)
            && context
                .dashboard
                .workspace_pane_sizes_modified(workspace_id)
        {
            context
                .pane_size_persistence
                .update(workspace_id, context.dashboard.pane_sizes());
        }
        context.sidebar_size_persistence.update(
            "global",
            context.dashboard.pane_size(mj_tui::SupportPane::Sessions),
        );
        context.save_active_workspace_layout();
        context.loop_stalls.phase(loop_stalls::Phase::Actions);
        if context.shutdown_requested_at.is_none() {
            context.apply_chat_outcome(chat_outcome).await;
            actions::apply_dashboard_action(&mut context, action).await?;
            // A settled Git identity check lets the new session it held back
            // continue as though the user had just asked for it.
            if let Some(followup) = context.dashboard.take_git_identity_followup() {
                actions::apply_dashboard_action(&mut context, followup).await?;
            }
            // Requests an agent made for the person run as their keys would,
            // after the person's own input; one held behind a dialog runs
            // once the dialog has closed.
            for requested in std::mem::take(&mut context.ui_request_actions) {
                actions::apply_dashboard_action(&mut context, requested).await?;
            }
            while let Some(requested) = context.dashboard.take_ui_followup() {
                actions::apply_dashboard_action(&mut context, requested).await?;
            }
            // Input or a background result can open an isolated creation
            // review; either way its prerequisite check starts here.
            if let Some(discovery) = context.dashboard.take_project_discovery() {
                actions::apply_dashboard_action(&mut context, discovery).await?;
            }
            if let Some(check) = context.dashboard.take_prerequisite_check() {
                actions::apply_dashboard_action(&mut context, check).await?;
            }
            // A wizard that just opened reads the stored project and mount
            // history again: this run's sessions may have added to it.
            if let Some(refresh) = context.dashboard.take_mount_history_refresh() {
                actions::apply_dashboard_action(&mut context, refresh).await?;
            }
            // What is there is checked at startup and whenever a picker
            // opens, one check at a time.
            if let Some(check) = context.dashboard.take_availability_check() {
                actions::apply_dashboard_action(&mut context, check).await?;
            }
            // Settings shows whether each saved profile has a daemon login.
            // Request status off the loop; this is the one place that
            // starts it so every surface that opens Settings is covered.
            if let Some(generation) = context.dashboard.take_profile_login_refresh() {
                io::spawn_profile_login_statuses(generation, context.dashboard_io_tx.clone());
            }
            if let Some((generation, profile_id)) = context.dashboard.take_setup_login() {
                actions::apply_dashboard_action(
                    &mut context,
                    DashboardAction::SetupLogin {
                        generation,
                        profile_id,
                    },
                )
                .await?;
            }
            context.loop_stalls.phase(loop_stalls::Phase::Housekeeping);
            // The Sessions pane is a list of conversations, not a list of
            // things to go and open, so the transcript follows its selection.
            context.reconcile_conversation_attachments();
            context.refresh_go_context();
            context.refresh_git_status();
            context
                .usage_report
                .sync(&context.dashboard, &context.dashboard_io_tx);
        }
        if let Some(build) = context.dashboard.take_resume_rows_build() {
            let generation = DashboardState::resume_rows_build_generation(&build);
            io::spawn_io(
                "session search",
                context.dashboard_io_tx.clone(),
                move || Ok(build.build()),
                move |result| DashboardIoUpdate::ResumeRows { generation, result },
            );
        }
        if context
            .wiki_search_task
            .as_ref()
            .is_some_and(|(id, _)| context.dashboard.resume_search_request_id() != Some(*id))
        {
            context.wiki_search_task = None;
        }
        context.capture_composer_drafts();
        context.remember_go_selection();
        if context.shutdown_requested_at.is_some() && context.refresh_shutdown_notice() {
            break;
        }
    }
    let loop_ended_at = Instant::now();
    // Capture the feed-owned projection at the exit decision, before cleanup
    // can close feeds or change the dashboard's state.
    let detached_sessions = match &*context.daemon_presence.borrow() {
        crate::daemon::DaemonPresence::Missing(_) => DetachedSessions::DaemonNotRunning,
        crate::daemon::DaemonPresence::Attached
            if context.runtime_state.is_open()
                && !context.runtime_state.source_is_closed()
                && !context.runtime_health.source_is_closed()
                && context.runtime_health.latest().refresh_error.is_none() =>
        {
            let projection = context.runtime_state.latest();
            let roots =
                crate::session_roots_from_projection(&projection.records, &projection.subagents);
            DetachedSessions::Known(
                roots
                    .values()
                    .filter(|session| session.lifecycle.is_dashboard_visible())
                    .count(),
            )
        }
        _ => DetachedSessions::Unknown,
    };
    let auto_afk_started_at = Instant::now();
    context.auto_afk.shutdown().await;
    let auto_afk_finished_at = Instant::now();
    context.cancel_background_work();
    let quit_detached = context.quit_detached;
    // Hand the terminal back before saying anything on it; the warm chat and
    // the background feeds are torn down after, as the rest of the context
    // drops.
    let resume = restart_executable
        .as_ref()
        .map(|_| context.capture_upgrade());
    drop(context.terminal);
    for error in context.draft_save_failures.values() {
        eprintln!("{error}");
    }
    for (id, error) in &context.read_receipts.failures {
        eprintln!(
            "Could not save read status for {}: {error}",
            io::session_notice_name(&context.controller.state, id)
        );
    }
    // All final persistence shares one budget; independent saves run together.
    let deadline = tokio::time::Instant::now() + io::SAVE_ACK_TIMEOUT;
    let workspace_id = context.dashboard.active_workspace_id().map(str::to_owned);
    let last_workspace = async {
        if let Some(workspace_id) = workspace_id {
            crate::daemon::connect_existing()
                .await?
                .http()
                .await?
                .touch_workspace(workspace_id)
                .await?;
        }
        Ok(())
    };
    let saves = async {
        tokio::join!(
            finish_shutdown_save(
                "sidebar size",
                deadline,
                context.sidebar_size_persistence.finish()
            ),
            finish_shutdown_save(
                "workspace pane sizes",
                deadline,
                context.pane_size_persistence.finish()
            ),
            finish_shutdown_save(
                "workspace layout",
                deadline,
                context.layout_persistence.finish()
            ),
            finish_shutdown_save("last workspace", deadline, last_workspace),
        )
    };
    let manager = async {
        match context.worker_shutdown.take() {
            Some(shutdown) => shutdown
                .shutdown()
                .await
                .context("shut down dashboard session manager"),
            None => Ok(()),
        }
    };
    let (saves, manager) = shutdown::overlap_final_cleanup(saves, manager).await;
    let saves_started_at = saves.started_at;
    let saves_finished_at = saves.finished_at;
    let session_manager_started_at = manager.started_at;
    let session_manager_finished_at = manager.finished_at;
    let (sidebar, panes, layout, workspace) = saves.output;
    for result in [sidebar, panes, layout, workspace] {
        if let Err(error) = result {
            tracing::warn!(%error, "dashboard final persistence was not confirmed");
            eprintln!("{error:#}");
        }
    }
    let restart = restart_executable.zip(resume);
    let is_restart = restart.is_some();
    let exit = if let Some((target, resume)) = restart {
        DashboardExit::Restart {
            target,
            resume: Box::new(resume),
        }
    } else if quit_detached {
        DashboardExit::Detached(detached_sessions)
    } else if context.shutdown_requested_at.is_some() {
        DashboardExit::Interrupted
    } else {
        DashboardExit::Normal
    };
    let requested_at = context.shutdown_requested_at;
    let dashboard_drop_started_at = Instant::now();
    *QUIT_TIMINGS.lock().unwrap_or_else(|e| e.into_inner()) = Some(QuitTimings {
        requested_at,
        loop_ended_at,
        auto_afk_started_at,
        auto_afk_finished_at,
        saves_started_at,
        saves_finished_at,
        session_manager_started_at,
        session_manager_finished_at,
        dashboard_drop_started_at,
        dashboard_drop_finished_at: dashboard_drop_started_at,
        returned_at: dashboard_drop_started_at,
        attachment_shutdown: Duration::ZERO,
        detach_connect: Duration::ZERO,
        detach_request: Duration::ZERO,
    });
    if let Err(error) = manager.output {
        if !is_restart {
            return Err(error);
        }
        tracing::warn!(%error, "old terminal session manager failed during upgrade handoff");
    }
    Ok(exit)
}

mod chat_tasks;
mod upgrade;
pub(crate) use upgrade::UpgradeResume;
mod drafts;
mod drains;
pub(crate) use drains::refresh_subagent_counts;
mod frame_pacer;
use frame_pacer::{FRAME_INTERVAL, FramePacer, paced};
mod session_state;
mod surface;

impl DashboardContext {
    pub(crate) fn cancel_session_preflight(&mut self) {
        if let Some((_, cancelled)) = self.session_preflight_cancel.take() {
            cancelled.store(true, Ordering::Release);
        }
    }

    /// The conversation the focused pane holds, whether or not it is on
    /// screen. Per-pane bookkeeping uses this; the keyboard and the drawn
    /// conversation use [`Self::visible_chat`], which also answers for the
    /// standby composers that stand in front of a session.
    pub(crate) fn focused_chat(&self) -> Option<&mj_chat::chat::ActiveChat> {
        self.chats.get(self.dashboard.current_session_id()?)
    }

    pub(crate) fn focused_chat_mut(&mut self) -> Option<&mut mj_chat::chat::ActiveChat> {
        let Self {
            chats, dashboard, ..
        } = self;
        chats.get_mut(dashboard.current_session_id()?)
    }

    /// Whether the focused pane is still waiting for an attach, which is what
    /// Escape cancels.
    fn focused_pane_is_opening(&self) -> bool {
        self.opening_chat_sessions
            .contains_key(&self.dashboard.focused_pane())
    }

    /// Keeps the dashboard's single in-flight-attach report on the focused
    /// pane, which is the pane whose empty conversation is drawn.
    pub(crate) fn sync_opening_session(&mut self) {
        let opening = self
            .opening_chat_sessions
            .get(&self.dashboard.focused_pane())
            .cloned();
        self.dashboard.set_opening_session(opening.as_deref());
    }

    /// Stop the session's shared attachment, whichever surfaces requested it.
    fn cancel_chat_open_for(&mut self, session_id: &str) {
        if let Some(attachment) = self.attachments.get_mut(session_id) {
            attachment.defer();
        }
        self.opening_chat_sessions
            .retain(|_, session| session != session_id);
        self.sync_opening_session();
    }

    pub(crate) fn defer_all_chat_opens(&mut self) {
        for attachment in self.attachments.values_mut() {
            attachment.defer();
        }
        self.opening_chat_sessions.clear();
        self.dashboard.set_opening_session(None);
    }

    /// Whether the surface has settled enough to give the notice bar to a
    /// one-time hint: the startup pick has run, no pane is still attaching,
    /// and nothing is covering the footer. Until then the bar belongs to what
    /// the launch itself is doing.
    fn ready_for_a_hint(&self) -> bool {
        self.splash.is_none()
            && self.login.is_none()
            && !self.startup.pick_pending()
            && self.opening_chat_sessions.is_empty()
            && !self.dashboard.modal_open()
            && self.shutdown_requested_at.is_none()
    }

    /// Persists how far a warm chat has been read and the draft it holds.
    pub(crate) fn record_chat_detach(&mut self, session_id: &str) {
        if let Some(chat) = self.chats.get(session_id) {
            self.transcript_positions
                .insert(session_id.to_owned(), chat.transcript_position());
        }
        let Some(ordinal) = self
            .chats
            .get(session_id)
            .map(mj_chat::chat::ActiveChat::latest_event_ordinal)
        else {
            return;
        };
        self.record_detach(session_id, ordinal);
    }

    /// Keep pending input jobs alive when navigation drops a worker-facing view.
    pub(crate) fn park_chat_composer(&mut self, session_id: &str) {
        if !self.dashboard.has_standby_composer(session_id)
            && let Some(chat) = self.chats.get_mut(session_id)
            && let Some(composer) = chat.take_live_composer()
        {
            self.dashboard.adopt_standby_composer(session_id, composer);
        }
    }

    /// Save and retire chats when neither the layout nor a form card holds them.
    pub(crate) fn retire_chats_outside_the_layout(&mut self) {
        let shown = self.wanted_chat_sessions();
        for session_id in self
            .chats
            .keys()
            .filter(|session_id| !shown.contains(*session_id))
            .cloned()
            .collect::<Vec<_>>()
        {
            self.park_chat_composer(&session_id);
            self.save_question_draft(&session_id);
            self.record_chat_detach(&session_id);
            self.chats.remove(&session_id);
        }
    }

    pub(crate) fn open_session_in_split(&mut self, session_id: &str, direction: Direction) {
        if self.dashboard.pin_id(session_id).is_some() {
            self.open_chat_session(session_id);
            return;
        }
        if !self.controller.state.sessions.contains_key(session_id)
            && !self.dashboard.is_native_agent(session_id)
        {
            return;
        }
        let browse = self.dashboard.browse_pane();
        let Some(new_pane) = self.dashboard.split_conversation_pane(browse, direction) else {
            return;
        };
        self.pin_session_in(session_id, browse);
        self.dashboard.focus_pane(new_pane);
        self.dashboard.focus_sessions();
        self.sync_opening_session();
        self.save_active_workspace_layout();
    }

    pub(crate) fn split_empty_pane(&mut self, direction: Direction) {
        self.split_conversation_pane(self.dashboard.focused_pane(), direction);
    }

    pub(crate) fn split_conversation_pane(&mut self, target: PaneId, direction: Direction) {
        if self
            .dashboard
            .split_conversation_pane(target, direction)
            .is_none()
        {
            return;
        }
        self.selection.clear();
        self.sync_opening_session();
        self.save_active_workspace_layout();
    }

    pub(crate) fn pin_session_in(&mut self, session_id: &str, pane: PaneId) {
        if pane == self.dashboard.browse_pane() || !self.dashboard.has_conversation_pane(pane) {
            return;
        }
        if !self.controller.state.sessions.contains_key(session_id)
            && !self.dashboard.is_native_agent(session_id)
        {
            return;
        }
        if let Some(source) = self.dashboard.pane_for_session(session_id) {
            if source == pane {
                return;
            }
            self.cancel_chat_open_in(source);
        }
        self.open_chat_session_into(pane, session_id);
        self.sync_opening_session();
        self.save_active_workspace_layout();
    }

    pub(crate) fn unpin_session(&mut self, session_id: &str) {
        let Some(pane) = self.dashboard.pane_for_session(session_id) else {
            return;
        };
        if pane == self.dashboard.browse_pane() {
            return;
        }
        self.capture_composer_draft(session_id);
        self.save_question_draft(session_id);
        self.cancel_chat_open_in(pane);
        self.dashboard.set_pane_session(pane, None);
        self.retire_chats_outside_the_layout();
        self.save_active_workspace_layout();
    }

    /// Moves the keyboard into one conversation pane and its composer. The
    /// arrangement is saved, because which pane has the focus is part of it.
    pub(crate) fn focus_conversation_pane(&mut self, pane: PaneId) {
        if self.dashboard.focused_pane() != pane {
            self.dashboard.focus_pane(pane);
            self.selection.clear();
            self.sync_opening_session();
            self.save_active_workspace_layout();
        }
        self.dashboard.focus_prompt();
    }

    /// Removes a pinned or empty pane while preserving its conversation state.
    pub(crate) fn close_pane(&mut self, pane: PaneId) {
        if pane == self.dashboard.browse_pane() {
            self.dashboard
                .set_notice("Browse must remain; move it with Swap pane.");
            return;
        }
        if let Some(session_id) = self.dashboard.pane_session(pane).map(str::to_owned) {
            self.capture_composer_draft(&session_id);
            self.save_question_draft(&session_id);
        }
        self.opening_chat_sessions.remove(&pane);

        self.cancel_chat_open_in(pane);
        if self.dashboard.close_pane(pane).is_some() {
            self.retire_chats_outside_the_layout();
            self.selection.clear();
        }
        self.sync_opening_session();
        self.save_active_workspace_layout();
    }

    /// Queues the active workspace's arrangement for saving once this client
    /// has changed it.
    pub(crate) fn save_active_workspace_layout(&mut self) {
        let Some(workspace_id) = self.dashboard.active_workspace_id().map(str::to_owned) else {
            return;
        };
        if !self.known_workspace_layouts.contains(&workspace_id)
            || !self.dashboard.workspace_layout_modified(&workspace_id)
        {
            return;
        }
        let layout = self.dashboard.conversation_layout_for(&workspace_id);
        self.set_workspace_layout(&workspace_id, layout);
    }

    /// Record a workspace's conversation pane arrangement and queue its save.
    pub(crate) fn set_workspace_layout(&mut self, workspace_id: &str, layout: ConversationLayout) {
        if self.workspace_layouts.get(workspace_id) == Some(&layout) {
            return;
        }
        self.workspace_layouts
            .insert(workspace_id.to_owned(), layout.clone());
        self.layout_persistence.update(workspace_id, layout);
    }

    pub(crate) fn request_shutdown(&mut self) {
        self.begin_shutdown(true);
    }

    /// Lets go of the conversations of sub-agents that their parent's
    /// suspend stopped (R15-1). Their records are gone, so there is no draft
    /// or read position to save, and trying would only report an unknown
    /// session. The dashboard has already put the view back on the parent,
    /// whose conversation opens in their place.
    pub(crate) fn finish_sessions_stopped_by_suspend(&mut self) {
        let stopped = self.dashboard.take_stopped_by_suspend();
        for session_id in &stopped.sessions {
            self.cancel_chat_open_for(session_id);
            self.discard_composer(session_id);
            self.transcript_positions.remove(session_id);
            self.question_drafts.remove(session_id);
        }
        if let Some(parent_id) = stopped.reopen {
            self.open_chat_session(&parent_id);
        }
    }

    /// A removed workspace's composers must not be saved back on tab switch.
    pub(crate) fn discard_workspace_composers(&mut self, workspace_id: &str) {
        let sessions = self
            .controller
            .state
            .sessions
            .values()
            .filter(|session| session.workspace_id == workspace_id)
            .map(|session| session.id.clone())
            .collect::<Vec<_>>();
        for session_id in sessions {
            self.cancel_chat_open_for(&session_id);
            self.discard_composer(&session_id);
            self.question_drafts.remove(&session_id);
        }
    }

    fn discard_composer(&mut self, session_id: &str) {
        discard_session_composer(
            &mut self.dashboard,
            &mut self.chats,
            &mut self.composer_drafts,
            session_id,
        );
        if let Some(recoveries) = self.pending_draft_recoveries.remove(session_id) {
            for recovery in recoveries {
                recovery.finish(&mut self.dashboard, Err("the session was removed"));
            }
        }
    }

    pub(crate) fn select_workspace(&mut self, workspace_id: Option<String>) {
        if self.dashboard.active_workspace_id() == workspace_id.as_deref() {
            return;
        }
        if let Some(id) = self.dashboard.active_workspace_id()
            && self.known_workspace_layouts.contains(id)
            && self.dashboard.workspace_pane_sizes_modified(id)
        {
            self.pane_size_persistence
                .update(id, self.dashboard.pane_sizes());
        }
        if let Some(id) = self.dashboard.active_workspace_id().map(str::to_owned)
            && self.known_workspace_layouts.contains(&id)
            && self.dashboard.workspace_layout_modified(&id)
        {
            let layout = self.dashboard.conversation_layout_for(&id);
            self.set_workspace_layout(&id, layout);
        }
        self.acknowledge_visible_chats();
        for session_id in self.chats.keys().cloned().collect::<Vec<_>>() {
            self.capture_composer_draft(&session_id);
            self.save_question_draft(&session_id);
        }
        self.cancel_startup_session();
        self.defer_all_chat_opens();
        self.workspace_id = workspace_id.clone().unwrap_or_default();
        self.selection.clear();
        self.dashboard.set_active_workspace(workspace_id);
        self.go_selection_requested = None;
        // The tab switch swapped in the other workspace's arrangement, so
        // the conversations the previous one held are no longer in any pane.
        self.retire_chats_outside_the_layout();
        for (pane, session) in self.dashboard.pane_sessions() {
            self.open_chat_session_into(pane, &session);
        }
        if let Some(session) = self.dashboard.take_session_to_open() {
            self.open_chat_session(&session);
            self.dashboard.focus_prompt();
        }
        self.reconcile_conversation_attachments();
    }

    /// The record a chat's bookkeeping reads: the live one, or the last one
    /// of a session that has just left the feed.
    pub(crate) fn chat_session_record(&self, session_id: &str) -> Option<&SessionRecord> {
        self.controller
            .state
            .sessions
            .get(session_id)
            .or_else(|| self.departed_records.get(session_id))
    }

    pub(crate) fn session_in_active_workspace(&self, session_id: &str) -> bool {
        self.dashboard
            .session_record(session_id)
            .is_some_and(|session| {
                Some(session.workspace_id.as_str()) == self.dashboard.active_workspace_id()
            })
    }

    fn begin_shutdown(&mut self, detached: bool) {
        if self.shutdown_requested_at.is_some() {
            return;
        }
        // Closing this disposable stream never waits for the login process.
        drop(self.login.take());
        // Timed from here so saving the drafts below counts toward the quit.
        let requested_at = Instant::now();
        self.collect_prepared_startup_prompts();
        self.startup_prompts
            .cancel_unadmitted(&mut self.dashboard, &mut self.chats);
        self.startup_prompts
            .retain_unconfirmed(&mut self.dashboard, &mut self.chats);
        for session_id in self.dashboard.standby_session_ids() {
            if !self.chats.contains_key(&session_id) {
                let viewed = self
                    .controller
                    .state
                    .sessions
                    .get(&session_id)
                    .map_or(0, |session| session.viewed_through_event_ordinal);
                self.record_detach(&session_id, viewed);
            }
        }
        // A warm chat may be hidden while another session opens. Every
        // shutdown path must save every one of them, including global quit
        // and workspace switching, before the process-local composer cache
        // goes away.
        for session_id in self.chats.keys().cloned().collect::<Vec<_>>() {
            self.record_chat_detach(&session_id);
        }
        for session_id in self.composer_drafts.session_ids() {
            self.flush_composer_draft(&session_id, true);
        }
        self.shutdown_requested_at = Some(requested_at);
        // Shutdown progress belongs on screen, not behind the splash.
        self.splash = None;
        for (session_id, through) in self.read_receipts.retry_failed() {
            self.spawn_read_receipt(session_id, through);
        }
        self.web_request_cancel = None;
        self.web_request_generation = self.web_request_generation.wrapping_add(1);
        self.quit_detached = detached;
        self.cancel_background_work();
        self.refresh_shutdown_notice();
    }

    /// Returns true once every user-authored mutation has reached a durable
    /// boundary. Pure reads and projections are deliberately not blockers.
    fn refresh_shutdown_notice(&mut self) -> bool {
        if self.composer_drafts.is_saving() {
            self.dashboard.set_notice("Saving drafts…");
            return false;
        }
        if self.read_receipts.is_saving() {
            self.dashboard.set_notice("Saving read status…");
            return false;
        }
        let blockers = self.critical_operations.blockers();
        if let Some(notice) = shutdown_wait_notice(&blockers) {
            self.dashboard.set_notice(notice);
            false
        } else {
            true
        }
    }

    /// Advances the read receipt of every conversation that was on screen.
    /// The frame records which those were; before the first frame it is the
    /// one the focused pane would draw.
    pub(super) fn acknowledge_visible_chats(&mut self) {
        // Freeze the final receipt set so ongoing worker output cannot keep
        // extending shutdown while its existing saves drain.
        if self.shutdown_requested_at.is_some() || self.login.is_some() {
            return;
        }
        for session_id in self.conversations_on_screen() {
            self.acknowledge_chat(&session_id);
        }
    }

    /// The conversations the user is reading: those the last frame drew plus
    /// the one the focused pane would draw. Nothing while a modal covers them.
    /// Read receipts and the notification cards both follow this set.
    pub(super) fn conversations_on_screen(&mut self) -> Vec<String> {
        if self.login.is_some() {
            return Vec::new();
        }
        let mut sessions = self.drawn_chat_sessions.clone();
        if let Some(session_id) = self.visible_chat().map(|chat| chat.session_id().to_owned())
            && !sessions.contains(&session_id)
        {
            sessions.push(session_id);
        }
        sessions
    }

    fn acknowledge_chat(&mut self, session_id: &str) {
        let Some(through) = self
            .chats
            .get(session_id)
            .map(mj_chat::chat::ActiveChat::latest_event_ordinal)
        else {
            return;
        };
        let session_id = session_id.to_owned();
        let Some(session) = self.controller.state.sessions.get_mut(&session_id) else {
            return;
        };
        if through <= session.viewed_through_event_ordinal {
            return;
        }
        session.viewed_through_event_ordinal = through;
        self.dashboard.set_state(self.controller.state.clone());
        self.reconcile_question_drafts();
        if let Some(through) = self.read_receipts.acknowledge(&session_id, through) {
            self.spawn_read_receipt(session_id, through);
        }
    }

    fn acknowledge_dashboard_sessions(&mut self, receipts: Vec<(String, u64)>) {
        for (session_id, through) in receipts {
            let Some(session) = self.controller.state.sessions.get_mut(&session_id) else {
                continue;
            };
            session.viewed_through_event_ordinal =
                session.viewed_through_event_ordinal.max(through);
            if let Some(through) = self.read_receipts.acknowledge(&session_id, through) {
                self.spawn_read_receipt(session_id, through);
            }
        }
        self.dashboard.set_state(self.controller.state.clone());
        self.reconcile_question_drafts();
    }

    fn spawn_read_receipt(&mut self, session_id: String, through: u64) {
        let retry_delay = if self.read_receipts.failures.contains_key(&session_id) {
            Duration::from_millis(250)
        } else {
            Duration::ZERO
        };
        let session_name = self.session_notice_name(&session_id);
        io::spawn_read_receipt_persist(
            self.client_id.clone(),
            self.chat_session_record(&session_id)
                .map(|session| session.workspace_id.clone())
                .unwrap_or_else(|| self.workspace_id.clone()),
            io::NamedSession {
                id: session_id,
                name: session_name,
            },
            through,
            retry_delay,
            self.dashboard_io_tx.clone(),
            self.critical_operations.clone(),
        );
    }

    pub(super) fn finish_read_receipt(
        &mut self,
        session_id: String,
        result: std::result::Result<u64, String>,
    ) {
        let next = self.read_receipts.complete(&session_id, result);
        if let Some(error) = self.read_receipts.failures.get(&session_id) {
            self.dashboard.set_notice(format!(
                "Could not save read status for {}: {error}",
                self.session_notice_name(&session_id)
            ));
        }
        if let Some(through) = next {
            self.spawn_read_receipt(session_id, through);
        }
    }

    /// Takes the terminal and starts every background feed over the state
    /// loaded before it.
    fn open(
        loaded: LoadedDashboard,
        terminal: TerminalGuard,
        events: event::EventStream,
        daemon: DaemonReports,
    ) -> Result<Self> {
        let DaemonReports {
            presence: daemon_presence,
            build: daemon_build,
        } = daemon;
        let LoadedDashboard {
            workspace_id,
            client_id,
            controller,
            bootstrap,
            workspaces,
            layouts,
            conversation_layouts,
            queued_prompts,
            launch_recency,
        } = loaded;
        let workspace_names = workspaces
            .iter()
            .map(|workspace| (workspace.id.clone(), workspace.name.clone()))
            .collect();
        let mut dashboard = DashboardState::new(
            controller.config.clone(),
            controller.state.clone(),
            BTreeMap::new(),
        );
        dashboard.set_workspace_names(workspace_names);
        dashboard.set_launch_recency(launch_recency);
        dashboard.set_session_attention(bootstrap.projection.metadata.session_attention.clone());
        dashboard.set_form_holders(bootstrap.projection.metadata.form_holders.clone());
        dashboard.set_unread_frontiers(bootstrap.projection.metadata.unread_frontiers.clone());
        dashboard.set_notification_dismissals(
            bootstrap
                .projection
                .metadata
                .notification_dismissals
                .clone(),
        );
        // Sessions inherit this host's Git author identity; the first new
        // session of the run makes sure there is one.
        dashboard.require_git_identity_check();
        for (id, sizes) in &layouts {
            dashboard.cache_workspace_pane_sizes(id, *sizes);
        }
        for (id, layout) in &conversation_layouts {
            dashboard.cache_workspace_layout(id, layout.clone());
        }
        dashboard.set_active_workspace(Some(workspace_id.clone()));
        let notices = mj_chat::chat::Notices::default();
        dashboard.share_notices(notices.clone());
        crate::daemon::route_notices_to_dashboard(notices.clone());
        for (session_id, queued) in queued_prompts {
            dashboard.apply_queued_prompts(&session_id, queued);
        }

        let remote_worker = spawn_remote_dashboard_worker_poller(workspace_id.clone(), bootstrap)?;
        let worker_updates_rx = remote_worker.updates;
        let worker_commands_tx = remote_worker.control;
        let worker_shutdown = remote_worker.shutdown;
        let runtime_subagent_parents = remote_worker.subagent_parents;
        let mut runtime_state_rx = remote_worker.state;
        // Apply bootstrap lifecycle and resource views even when the first
        // delta contains no changes and therefore causes no watch wakeup.
        runtime_state_rx.mark_changed();
        dashboard.set_session_verdicts(runtime_state_rx.borrow().verdicts.clone());
        dashboard.set_move_snapshot(runtime_state_rx.borrow().moves.clone());
        dashboard.set_recent_launch(runtime_state_rx.borrow().recent_launch.clone());
        dashboard.set_container_capacities(runtime_state_rx.borrow().container_capacities.clone());
        let runtime_reviews_rx = remote_worker.reviews;
        let mut runtime_review_views: BTreeMap<
            String,
            Vec<mj_daemon::review_host::RuntimeReviewView>,
        > = BTreeMap::new();
        for review in runtime_reviews_rx.borrow().iter().cloned() {
            runtime_review_views
                .entry(review.session_id.clone())
                .or_default()
                .push(review);
        }
        dashboard.set_session_reviews(runtime_review_views.values().flatten().cloned());
        let runtime_notices_rx = remote_worker.notices;
        // Notices already queued when this surface attaches belong to whatever
        // was on screen before it, so start after them rather than replaying
        // them into the notice bar.
        let reported_notice_id = runtime_notices_rx
            .borrow()
            .iter()
            .map(|notice| notice.id)
            .max();
        let ui_requests_rx = remote_worker.ui_requests;
        // Like notices, requests already published when this surface
        // attaches were meant for whatever was on screen before it.
        let ui_request_cursor =
            mj_client::ui_request::UiRequestCursor::after(&ui_requests_rx.borrow());
        let quota_rx = remote_worker.quotas;
        let capabilities_rx = remote_worker.profile_capabilities;
        dashboard.set_profile_capabilities(capabilities_rx.borrow().clone());
        dashboard.set_quota_snapshot(quota_rx.borrow().clone());
        let runtime_config_rx = remote_worker.config;
        {
            let runtime_launch = runtime_config_rx.borrow();
            dashboard.set_runtime_config(
                runtime_launch.config.clone(),
                runtime_launch.availability.clone(),
            );
        }
        let (lifecycle_updates_tx, lifecycle_updates_rx) =
            tokio::sync::mpsc::unbounded_channel::<DashboardLifecycleUpdate>();
        let (critical_operations, critical_operations_changed) = CriticalOperationTracker::new();
        let lifecycle_operations = BTreeMap::<String, ActiveLifecycleOperation>::new();
        let (import_updates_tx, import_updates_rx) =
            tokio::sync::mpsc::channel::<(u64, ImportProfileOption)>(32);
        let (import_task_tx, import_task_rx) =
            tokio::sync::mpsc::channel::<DashboardImportUpdate>(8);
        let (dashboard_io_tx, dashboard_io_rx) =
            tokio::sync::mpsc::unbounded_channel::<DashboardIoUpdate>();
        let known_workspace_layouts = layouts.keys().cloned().collect();
        let sidebar_size_persistence =
            workspace_settings::WorkspaceSettingPersistence::start_sidebar_size(
                controller.config.sidebar_size,
                notices.clone(),
            );
        let pane_size_persistence =
            workspace_settings::WorkspaceSettingPersistence::start_pane_sizes(
                layouts,
                notices.clone(),
            );
        let layout_persistence = workspace_settings::WorkspaceSettingPersistence::start_layouts(
            conversation_layouts.clone(),
            notices.clone(),
        );
        let auto_afk_enabled = controller.config.advanced.auto_afk_minutes > 0;
        let auto_afk_away = controller.state.operator_presence.away;

        let mut context = Self {
            terminal,
            controller,
            workspace_id,
            client_id,
            dashboard,
            pane_size_persistence,
            sidebar_size_persistence,
            layout_persistence,
            known_workspace_layouts,
            workspace_layouts: conversation_layouts,
            notices,
            daemon_running_again_since: None,
            events: Some(events),
            login: None,
            splash: None,
            chats: BTreeMap::new(),
            runtime_sessions: Default::default(),
            departed_records: BTreeMap::new(),
            question_drafts: BTreeMap::new(),
            transcript_positions: BTreeMap::new(),
            question_targets_seen: BTreeMap::new(),
            composer_drafts: ComposerDraftCache::default(),
            composer_daemon_requests: BTreeMap::new(),
            draft_save_failures: BTreeMap::new(),
            pending_draft_recoveries: BTreeMap::new(),
            opening_chat_sessions: BTreeMap::new(),
            attachments: BTreeMap::new(),
            drawn_chat_sessions: Vec::new(),
            startup: StartupSession::idle(),
            go_context_refresh: None,
            go_context_in_flight: false,
            git_probes_in_flight: BTreeSet::new(),
            go_selection_requested: None,
            go_selection_in_flight: false,
            drawn_notice_generation: 0,
            controller_changed: true,
            quit_detached: false,
            shutdown_requested_at: None,
            critical_operations,
            critical_operations_changed,
            loop_stalls: loop_stalls::Meter::new(),
            daemon_presence,
            daemon_build,
            auto_afk: auto_afk::AutoAfkReporter::new(auto_afk_enabled, auto_afk_away),
            quota: Feed::new(quota_rx),
            manual_quota_refresh_cycles: None,
            quota_cycles: 0,
            target_test_cancel: None,
            path_input_job: None,
            completion_job: None,
            session_preflight_cancel: None,
            worker: Feed::new(worker_updates_rx),
            runtime_state: Feed::new(runtime_state_rx),
            runtime_alerts: Feed::new(remote_worker.alerts),
            runtime_subagent_parents,
            runtime_health: Feed::new(remote_worker.health),
            runtime_reviews: Feed::new(runtime_reviews_rx),
            runtime_notices: Feed::new(runtime_notices_rx),
            reported_notice_id,
            runtime_ui_requests: Feed::new(ui_requests_rx),
            ui_request_cursor,
            ui_request_actions: Vec::new(),
            runtime_review_views,
            runtime_config: Feed::new(runtime_config_rx),
            profile_capabilities: Feed::new(capabilities_rx),
            pending_runtime_updates: Vec::new(),
            remote_lifecycle_operations: BTreeMap::new(),
            pending_workspace_selection: None,
            worker_commands_tx,
            worker_shutdown: Some(worker_shutdown),
            worker_diagnoses: WorkerDiagnosisTracker::default(),
            lifecycle_updates_tx,
            lifecycle: Feed::new(lifecycle_updates_rx),
            lifecycle_operations,
            wiki_search_task: None,
            wiki_sync_task: None,
            sessions_sync_task: None,
            sessions_text_task: None,
            usage_report: usage_report::UsageReportLoader::default(),
            import_updates_tx,
            import_profiles: Feed::new(import_updates_rx),
            import_task_tx,
            import_tasks: Feed::new(import_task_rx),
            pending_import: None,
            import_discovery_id: 0,
            native_scan_cache: mj_controller::import::NativeScanCache::new(),
            next_import_task_id: 0,
            active_import: None,
            clipboard_read_in_flight: false,
            startup_prompts: startup_prompts::StartupPrompts::default(),
            selection: SelectionState::new(),
            selection_text: None,
            dashboard_io_tx,
            dashboard_io: Feed::new(dashboard_io_rx),
            web_request_generation: 0,
            web_request_cancel: None,
            summary_reads: summary_reads::SummaryReads::default(),
            materialized_projection_permits: Arc::new(tokio::sync::Semaphore::new(2)),
            materialized_projections_in_flight: BTreeSet::new(),
            pending_materialized_projections: BTreeMap::new(),
            project_sources_in_flight: BTreeSet::new(),
            read_receipts: read_receipts::ReadReceipts::default(),
            checkpoint_archive_targets_seen: BTreeMap::new(),
            checkpoint_archive_generation: 0,
            checkpoint_archive_pending: Default::default(),
            checkpoint_archive_records: Default::default(),
        };
        context.resolve_project_sources();
        context.hydrate_stored_session_summaries();
        Ok(context)
    }
}

/// Everything the dashboard reads from the store before it takes the
/// terminal. Loading touches the database, so it runs off the render loop.
pub(crate) struct LoadedDashboard {
    workspace_id: String,
    client_id: String,
    controller: Controller,
    bootstrap: mj_client::runtime_feed::RuntimeReplica,
    workspaces: Vec<mj_core::workspace::WorkspaceRecord>,
    layouts: BTreeMap<String, PaneSizes>,
    conversation_layouts: BTreeMap<String, ConversationLayout>,
    queued_prompts: BTreeMap<String, Vec<mj_core::relay::QueuedPrompt>>,
    /// Project ordering and legacy preselection, before stopped sessions are set aside.
    launch_recency: Vec<mj_client::runtime_feed::LaunchRecency>,
}

impl LoadedDashboard {
    /// Builds the dashboard's starting state from what the daemon read from
    /// the store and its atomic runtime publication.
    pub(crate) fn from_daemon(
        workspace_id: &str,
        client_id: &str,
        workspaces: Vec<mj_core::workspace::WorkspaceRecord>,
        startup: mj_client::daemon::DashboardStartup,
    ) -> Self {
        let mj_client::daemon::DashboardStartup {
            runtime,
            metadata,
            pane_sizes,
            conversation_layouts,
            queued_prompts,
        } = startup;
        let bootstrap = runtime.into_replica();
        let config = bootstrap.projection.metadata.installed_config();
        let mut state = mj_core::state::State {
            sessions: bootstrap.projection.records.clone(),
            subagents: bootstrap.projection.subagents.clone(),
            environment_owners: bootstrap.projection.environment_owners.clone(),
            operator_presence: bootstrap.projection.metadata.operator_presence,
            mount_history: metadata.mount_history,
            container_sizes: metadata.container_sizes,
            ..Default::default()
        };
        state.apply_launch_preferences(bootstrap.projection.metadata.launch_preferences.clone());
        let launch_recency = (*bootstrap.projection.metadata.launch_recency).clone();
        Self {
            workspace_id: workspace_id.to_owned(),
            client_id: client_id.to_owned(),
            controller: Controller { config, state },
            bootstrap,
            workspaces,
            layouts: pane_sizes,
            conversation_layouts,
            queued_prompts,
            launch_recency,
        }
    }

    /// The color the dashboard's first frame paints behind everything.
    pub(crate) fn background(&self) -> ratatui::style::Color {
        let theme = mj_chat::theme::effective_theme(self.controller.config.theme);
        mj_chat::theme::with_theme(theme, || mj_chat::theme::palette().background)
    }
}

/// The interactive terminal and what reads it: raw mode and the alternate
/// screen, its input, and the signals that ask it to close.
pub(crate) struct DashboardScreen {
    pub(crate) terminal: TerminalGuard,
    pub(crate) events: event::EventStream,
    pub(crate) termination: tokio_util::sync::CancellationToken,
    /// A startup splash still playing, which the dashboard finishes.
    pub(crate) splash: Option<crate::splash::SplashPlayback>,
}

impl DashboardScreen {
    pub(crate) fn enter() -> Result<Self> {
        Ok(Self {
            terminal: TerminalGuard::enter()?,
            events: event::EventStream::new(),
            termination: mj_controller::termination::Coordinator::install().token(),
            splash: None,
        })
    }
}

/// Background events in a warm, hidden chat have not been read.
fn detach_read_frontier(visible: bool, latest: u64, acknowledged: u64) -> u64 {
    if visible {
        latest.max(acknowledged)
    } else {
        acknowledged
    }
}

fn question_draft_projection_is_current(
    captured_event_ordinal: u64,
    projection_ordinal: u64,
) -> bool {
    projection_ordinal >= captured_event_ordinal
}

/// Whether a left press belongs to the visible question rather than to a
/// genuine dashboard modal. `ElicitationMessage` is the question's marker;
/// its presence lets the generic `ModalBody` surface cover the answer area
/// without making every dashboard dialog focus the composer.
fn question_click_focuses(
    dashboard_modal_open: bool,
    surfaces: &FrameSurfaces,
    mouse: &MouseEvent,
) -> bool {
    !dashboard_modal_open
        && surfaces.surface(SurfaceId::ElicitationMessage).is_some()
        && surfaces
            .surface_at(mouse.column, mouse.row)
            .is_some_and(|surface| {
                matches!(
                    surface.id,
                    SurfaceId::ElicitationMessage | SurfaceId::ModalBody
                )
            })
}

/// Prompt focus follows the press, while selection still owns the gesture.
fn pointer_press_focuses_prompt(
    dashboard_modal_open: bool,
    surfaces: &FrameSurfaces,
    mouse: &MouseEvent,
) -> bool {
    question_click_focuses(dashboard_modal_open, surfaces, mouse)
        || (!dashboard_modal_open
            && surfaces
                .surface_at(mouse.column, mouse.row)
                .is_some_and(|surface| surface.id == SurfaceId::PromptInput))
}

fn route_prompt_selection(
    selection: &mut SelectionState,
    dashboard: &mut DashboardState,
    event: Event,
) -> SelectionRouting {
    if let Event::Mouse(mouse) = &event
        && mouse.kind == MouseEventKind::Down(MouseButton::Left)
        && pointer_press_focuses_prompt(dashboard.modal_open(), dashboard.frame_surfaces(), mouse)
    {
        dashboard.focus_prompt();
    }
    route_selection_event(selection, dashboard.frame_surfaces(), event)
}

/// A lifecycle started by another attached surface reaches this UI through
/// the daemon feed rather than its local action path. Give the open chat the
/// same early retirement signal so its closing relay feed is not reported as
/// a lost connection while the session row already says Stopping.
fn mark_active_chat_retiring_for_remote_lifecycle(
    active_chat: Option<&mut mj_chat::chat::ActiveChat>,
    session_id: &str,
    kind: SessionOperationKind,
) {
    if matches!(
        kind,
        SessionOperationKind::Suspending
            | SessionOperationKind::Destroying
            | SessionOperationKind::Stopping
            | SessionOperationKind::Moving
    ) {
        actions::mark_active_chat_retiring(active_chat, session_id);
    }
}

/// The next terminal event. Cancel-safe, so losing the `select!` race cannot
/// drop one. A missing stream is never ready: it is absent only while the setup
/// dialog owns the terminal, which is not while this loop is waiting.
async fn next_terminal_event(
    events: &mut Option<event::EventStream>,
) -> Option<std::io::Result<Event>> {
    match events {
        Some(events) => events.next().await,
        None => std::future::pending().await,
    }
}

/// Lifecycle disposal must drop the editor itself before retiring its cached
/// value, or the next capture would adopt the abandoned standby text again.
fn discard_session_composer(
    dashboard: &mut DashboardState,
    chats: &mut BTreeMap<String, mj_chat::chat::ActiveChat>,
    drafts: &mut ComposerDraftCache,
    session_id: &str,
) {
    chats.remove(session_id);
    drop(dashboard.take_standby_composer(session_id));
    drafts.discard(session_id);
}

/// Queue a draft for a known session even after it leaves the current feed.
/// Receipt durability is owned separately by ReadReceipts.
fn opening_cancel_event(
    event: &Event,
    opening: bool,
    modal: bool,
    form_owns_keyboard: bool,
) -> bool {
    opening
        && !modal
        && !form_owns_keyboard
        && matches!(event, Event::Key(key) if key.code == KeyCode::Esc && key.kind != KeyEventKind::Release)
}

/// Whether the warm chat belongs on screen, given the session an attach is
/// running for.
///
/// Only an attach for a *different* session hides it. An attach for the chat
/// already loaded is a reattach of the same conversation, and blanking the
/// transcript for that would be a flicker rather than a correction.
/// Waits for the next background message of any warm conversation.
///
/// [`mj_chat::chat::ActiveChat::pump`] is cancel safe, so the futures that
/// lose this race are dropped without losing what they were waiting for. With
/// no warm chat there is nothing to wait for, and the arm never fires.
async fn pump_chats(chats: &mut BTreeMap<String, mj_chat::chat::ActiveChat>) {
    if chats.is_empty() {
        return std::future::pending().await;
    }
    let pumps = chats
        .values_mut()
        .map(|chat| Box::pin(mj_chat::chat::ActiveChat::pump(Some(chat))))
        .collect::<Vec<_>>();
    futures::future::select_all(pumps).await;
}

fn chat_is_visible(opening: Option<&str>, chat_session_id: &str) -> bool {
    !matches!(opening, Some(opening) if opening != chat_session_id)
}

/// Hands one event to the part of the surface it belongs to, and reports
/// whether the loop may keep batching, which it may while the event asked for
/// no work.
///
/// A mouse event goes where the pointer is, not where the keyboard is: the
/// wheel over a transcript scrolls that transcript, including an unfocused
/// pane's, and a click there hands the keyboard back to the composer. Keys go
/// to a dashboard modal if one is open, then to the composer if it has focus,
/// and otherwise to the panes. A conversation's own dialog never gates the
/// host: it lives inside its pane and takes keys only while that pane's
/// composer has focus.
///
/// Reports whether the event was consumed, and whether the input batch may
/// continue: an event that produced work for the loop to run ends the batch so
/// dispatch still follows input order.
fn dispatch_event(
    context: &mut DashboardContext,
    event: Event,
    action: &mut DashboardAction,
    chat_outcome: &mut mj_chat::chat::ChatEventOutcome,
) -> (bool, bool) {
    context
        .dashboard
        .prepare_component_event(&event, &mut context.chats);
    if matches!(&event, Event::Mouse(_))
        && !context.dashboard.modal_open()
        && !context.dashboard.component_pointer_captured()
        && let Some(session) = context
            .dashboard
            .conversation_pointer_session(&context.chats)
        && let Some(pane) = context.dashboard.pane_for_session(&session)
        && let Some(chat) = context.pane_chat_mut(pane)
    {
        let result = chat.handle_event_result(event);
        *chat_outcome = result
            .action
            .unwrap_or(mj_chat::chat::ChatEventOutcome::None);
        return (
            result.consumed,
            matches!(*chat_outcome, mj_chat::chat::ChatEventOutcome::None),
        );
    }
    if let Some(result) = context
        .dashboard
        .handle_notification_form_event(&mut context.chats, &event)
    {
        *chat_outcome = result
            .action
            .unwrap_or(mj_chat::chat::ChatEventOutcome::None);
        return (
            result.consumed,
            matches!(*chat_outcome, mj_chat::chat::ChatEventOutcome::None),
        );
    }
    let dashboard_pointer =
        matches!(&event, Event::Mouse(mouse) if context.dashboard.component_handles_mouse(*mouse));
    // The wheel belongs to the pane under the pointer. Only an unfocused pane
    // needs saying so: over the focused pane the conversation below is the one
    // `visible_chat` already returns.
    let wheel_pane = match &event {
        Event::Mouse(mouse)
            if !dashboard_pointer
                && !context.dashboard.modal_open()
                && matches!(
                    mouse.kind,
                    MouseEventKind::ScrollUp | MouseEventKind::ScrollDown
                ) =>
        {
            context
                .dashboard
                .chat_region_contains(mouse.column, mouse.row)
                .filter(|pane| *pane != context.dashboard.focused_pane())
        }
        _ => None,
    };
    let transcript_key = matches!(&event, Event::Key(_))
        && !dashboard_pointer
        && !context.dashboard.modal_open()
        && context.dashboard.transcript_has_focus();
    let mut to_chat = !dashboard_pointer
        && match &event {
            Event::Mouse(mouse) if !context.dashboard.modal_open() => {
                let over_pane = context
                    .dashboard
                    .chat_region_contains(mouse.column, mouse.row);
                if let Some(pane) = over_pane
                    && mouse.kind == MouseEventKind::Down(MouseButton::Left)
                {
                    // A click in a pane takes the keyboard there before
                    // the event reaches a conversation, so it reaches the
                    // conversation the user just pointed at.
                    context.focus_conversation_pane(pane);
                }
                over_pane.is_some()
                    || context
                        .visible_chat()
                        .is_some_and(|chat| chat.component_handles_mouse(*mouse))
                    || (matches!(
                        mouse.kind,
                        MouseEventKind::Drag(MouseButton::Left)
                            | MouseEventKind::Up(MouseButton::Left)
                    ) && context
                        .visible_chat()
                        .is_some_and(|chat| chat.transcript_scrollbar_dragging()))
            }
            _ => !context.dashboard.modal_open() && context.dashboard.prompt_has_focus(),
        };
    to_chat |= transcript_key;
    let chat = match wheel_pane {
        Some(pane) if to_chat => context.pane_chat_mut(pane),
        _ => context.visible_chat().filter(|_| to_chat),
    };
    let result = match chat {
        Some(chat) if transcript_key => chat.handle_transcript_event_result(event.clone()),
        Some(chat) => chat.handle_event_result(event.clone()),
        None => {
            let preflight_generation = context.dashboard.session_preflight_generation();
            let result = context.dashboard.handle_event_result(event);
            *action = result.action.unwrap_or(DashboardAction::None);
            if context.dashboard.session_preflight_generation() != preflight_generation {
                context.cancel_session_preflight();
            }
            context.controller_changed |= !matches!(*action, DashboardAction::None);
            return (result.consumed, matches!(*action, DashboardAction::None));
        }
    };
    if transcript_key && !result.consumed {
        // The transcript handles scrolling and focus only. Anything else is
        // still the dashboard's: help, the notice bar, and the pane keys.
        let preflight_generation = context.dashboard.session_preflight_generation();
        let result = context.dashboard.handle_event_result(event);
        *action = result.action.unwrap_or(DashboardAction::None);
        if context.dashboard.session_preflight_generation() != preflight_generation {
            context.cancel_session_preflight();
        }
        context.controller_changed |= !matches!(*action, DashboardAction::None);
        return (result.consumed, matches!(*action, DashboardAction::None));
    }
    *chat_outcome = result
        .action
        .unwrap_or(mj_chat::chat::ChatEventOutcome::None);
    (
        result.consumed,
        matches!(*chat_outcome, mj_chat::chat::ChatEventOutcome::None),
    )
}

/// Highlights the live selection on the frame the view just drew and returns
/// the text it covers.
///
/// Both halves read the same frame, so the copied text is exactly what the
/// highlight marks. Surfaces that scroll their own content extract from their
/// row cache instead: only the visible band of such a selection is on this
/// frame, and the highlight is all that band is good for.
fn draw_selection(
    frame: &mut ratatui::Frame,
    selection: &mut SelectionState,
    surfaces: &FrameSurfaces,
) -> Option<String> {
    selection.reconcile_surfaces(surfaces);
    let id = selection.active_surface()?;
    let range = selection.range()?;
    let surface = *surfaces.surface(id)?;
    mj_chat::selection::highlight(frame.buffer_mut(), &surface, &range);
    if matches!(
        id,
        SurfaceId::Transcript | SurfaceId::ElicitationMessage | SurfaceId::NotificationText(_)
    ) {
        return None;
    }
    Some(mj_chat::selection::extract_rows(
        frame.buffer_mut(),
        &surface,
        &range,
    ))
}

/// What the selection engine decided about one terminal event.
#[derive(Debug, PartialEq, Eq)]
enum SelectionRouting {
    /// The engine took the event; the frame only needs redrawing.
    Consumed,
    /// The engine wants nothing to do with this event; hand it to the view.
    /// A release that never dragged arrives here as the press the view's
    /// click handling expects.
    Forward(Event),
    /// A drag finished. The caller extracts the selected text and copies it.
    Copy {
        surface: SurfaceId,
        range: SelectionRange,
    },
}

/// Routes one terminal event between the selection engine and the view.
///
/// The engine only claims left-button gestures that start on a registered
/// surface: a press elsewhere, the wheel, and every other mouse kind stay the
/// view's. Esc drops a finished selection instead of reaching the view, so the
/// key that clears the highlight cannot also quit or cancel.
fn route_selection_event(
    selection: &mut SelectionState,
    surfaces: &FrameSurfaces,
    event: Event,
) -> SelectionRouting {
    selection.reconcile_surfaces(surfaces);
    match event {
        Event::Mouse(mouse) => match mouse.kind {
            MouseEventKind::Down(MouseButton::Left) => {
                selection.on_mouse_down(mouse.column, mouse.row, surfaces);
                if selection.active_surface().is_some() {
                    SelectionRouting::Consumed
                } else {
                    SelectionRouting::Forward(Event::Mouse(mouse))
                }
            }
            MouseEventKind::Drag(MouseButton::Left) if selection.active_surface().is_some() => {
                selection.on_mouse_drag(mouse.column, mouse.row, surfaces);
                SelectionRouting::Consumed
            }
            MouseEventKind::Up(MouseButton::Left) if selection.active_surface().is_some() => {
                match selection.on_mouse_up(mouse.column, mouse.row, surfaces) {
                    // The views key their click and double-click handling on
                    // presses, so a click that the engine held back is
                    // replayed as one when the button comes up.
                    SelectionAction::Click { column, row } => {
                        SelectionRouting::Forward(Event::Mouse(MouseEvent {
                            kind: MouseEventKind::Down(MouseButton::Left),
                            column,
                            row,
                            modifiers: KeyModifiers::NONE,
                        }))
                    }
                    SelectionAction::CopyRequested { surface, range } => {
                        SelectionRouting::Copy { surface, range }
                    }
                    SelectionAction::None => SelectionRouting::Consumed,
                }
            }
            _ => SelectionRouting::Forward(Event::Mouse(mouse)),
        },
        Event::Key(key)
            if matches!(key.kind, KeyEventKind::Press | KeyEventKind::Repeat)
                && key.code == KeyCode::Esc
                && key.modifiers == KeyModifiers::NONE
                && selection.range().is_some() =>
        {
            selection.clear();
            SelectionRouting::Consumed
        }
        event => SelectionRouting::Forward(event),
    }
}

const DAEMON_UNAVAILABLE_NOTICE: &str = "Mjolnir daemon is unavailable; waiting to reconnect.";
const DAEMON_RUNNING_AGAIN_NOTICE: &str = "Mjolnir daemon is running again.";

/// Report that the keep-alive reached a daemon again.
///
/// The unavailable notice is a failure notice, which a plain notice cannot
/// replace until it has been readable for a while. A daemon restart is often
/// shorter than that, so a plain `set_notice` was dropped and the stale
/// failure stayed up while the dashboard was live. The reconnect is exactly
/// the event that makes that failure false, so it replaces it directly, also
/// when it is shown inside a count of stacked failures.
fn show_daemon_reattached(dashboard: &mut DashboardState) {
    if !replace_stale_daemon_failure(dashboard) {
        dashboard.set_notice(DAEMON_RUNNING_AGAIN_NOTICE);
    }
}

/// Replace a "daemon unavailable" or "daemon not running" failure with the
/// reconnect notice. Answers whether one was showing.
fn replace_stale_daemon_failure(dashboard: &mut DashboardState) -> bool {
    let Some(current) = dashboard.notice() else {
        return false;
    };
    [
        DAEMON_UNAVAILABLE_NOTICE,
        // A request that hit the stopped daemon reports this error text.
        crate::daemon::DAEMON_NOT_RUNNING_MESSAGE,
    ]
    .iter()
    .any(|stale| current.ends_with(stale))
        && dashboard.replace_notice_if(&current, DAEMON_RUNNING_AGAIN_NOTICE)
}

/// Keep the bar true to the keep-alive's current state, not only to its
/// transitions. A restart can leave the keep-alive attached with the failure
/// still showing, when the transition was missed or the failure was posted
/// after it, so the connection state also clears it here on the clock tick.
/// Answers whether the bar changed.
fn reconcile_daemon_failure(
    dashboard: &mut DashboardState,
    presence: &crate::daemon::DaemonPresence,
    running_again_since: &mut Option<std::time::Instant>,
    now: std::time::Instant,
) -> bool {
    if matches!(presence, crate::daemon::DaemonPresence::Attached)
        && replace_stale_daemon_failure(dashboard)
    {
        *running_again_since = Some(now);
        return true;
    }
    false
}

const DAEMON_RUNNING_AGAIN_DISPLAY: Duration = Duration::from_secs(8);

/// Take the reconnect notice down once it has been readable for
/// [`DAEMON_RUNNING_AGAIN_DISPLAY`]. Only that notice expires here: if
/// something else has taken the bar since, it is left alone. Answers whether
/// the bar changed, so the caller can draw the frame that shows the key hints.
fn expire_daemon_running_again(
    notices: &mj_chat::chat::Notices,
    since: &mut Option<std::time::Instant>,
    now: std::time::Instant,
) -> bool {
    let Some(shown_at) = *since else {
        return false;
    };
    if notices.current().as_deref() != Some(DAEMON_RUNNING_AGAIN_NOTICE) {
        *since = None;
        return false;
    }
    if now.saturating_duration_since(shown_at) < DAEMON_RUNNING_AGAIN_DISPLAY {
        return false;
    }
    *since = None;
    notices.dismiss(now)
}

pub(crate) fn resume_progress_notice(
    session_name: &str,
    profile_id: &str,
    target_id: &str,
) -> String {
    format!(
        "Preparing {}: verifying checkpoint, provisioning {target_id}, and restoring {profile_id}…",
        session_name
    )
}

#[cfg(test)]
mod tests;
