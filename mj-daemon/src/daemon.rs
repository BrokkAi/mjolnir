//! Persistent per-user controller daemon and its authenticated local protocol.

mod auto_afk;
mod availability;
pub(crate) mod browser;
pub(crate) mod capacity;
mod container_upgrade;
mod feed;
mod jev_limit;
mod owner;
mod record_index;
mod restart;
mod session_lifecycle;
mod session_move;
pub(crate) use session_move::CancelLifecycleOutcome;
use session_move::FencedMoveRecoveryState;
pub(crate) mod verdicts;
pub use mj_client::daemon::*;
use mj_controller::controller::move_session::{
    MoveMutationGuard, MoveOutcome, MovePreparation, MoveSelection, MoveSessionRequest,
};
use owner::RuntimeStateOwner;

use std::collections::{BTreeMap, BTreeSet, VecDeque};
use std::fs::{self, OpenOptions};
use std::io::Write;
use std::net::{IpAddr, Ipv4Addr, SocketAddr};
use std::path::{Path, PathBuf};
use std::sync::atomic::{AtomicBool, AtomicU8, AtomicU64, Ordering};
use std::sync::{Arc, Mutex, PoisonError};
use std::time::{Duration, SystemTime, UNIX_EPOCH};

use agent_client_protocol::v1::schema::{ContentBlock, TextContent};
use anyhow::{Context, Result, anyhow, bail, ensure};
use mj_controller::database::StoreSchemaMismatch;
use mj_controller::recovery_gate::RecoveryGate;
use mj_controller::targets::{
    CancellableProcessExecutor, CommandExecutor, CommandOutput, CommandSpec, ProcessExecutor,
    ProvisionStage, ProvisionStageGuard,
};
use mj_core::config::Config;
use mj_core::refusal::Refusal;
use mj_core::relay::RelayCommand;
use mj_core::state::{SessionRecord, SessionState};

use crate::review_host::TurnReviewHost;
use crate::worker_upgrade::{WorkerUpgradeObservation, WorkerUpgradeObserver};
use mj_controller::controller::{
    BeforeClose, BranchDisposition, CheckoutDisposition, Controller, ControllerStoreGuard,
    SessionLaunchOptions, SessionResumeOptions,
};
use mj_controller::session_manager::{
    ManagedSessionView, SessionManagerControl, ViewError, new_command_id,
};
#[cfg(test)]
use mj_controller::session_manager::{
    RelaySessionTarget, RemoteSessionRequests, SessionManagerShutdown,
};
#[cfg(test)]
use mj_controller::session_manager::{RemoteSessionRequest, spawn_remote_session_manager};
use mj_core::workspace::WorkspaceRecord;
use tokio::net::{TcpListener, TcpStream};
use tokio_util::sync::CancellationToken;

use crate::pollers::{
    interrupted_destroy_session_ids, interrupted_suspend_session_ids, spawn_image_refresher,
    unowned_interrupted_lifecycles,
};

// Move preparation now reports whether source state must be recovered without its harness.

/// How long the epilogue is given before the process leaves anyway.
///
/// Every daemon exit -- stop, SIGTERM, idle, a store that moved underneath it
/// -- unwinds through the same epilogue, and every step of it is bounded in
/// practice. This makes "the daemon did not stop" impossible rather than
/// unlikely, and it must stay well inside [`STOP_TIMEOUT`] so a client waiting
/// on a stop sees the exit rather than its own deadline.
const SHUTDOWN_FORCE_EXIT_TIMEOUT: Duration = Duration::from_secs(10);

/// The existing ten-minute reviewer Create idle bound (#1438) also measures
/// time since the last byte of an active transfer (#1583, #1571).
///
/// The longest stage measured on 2026-11-06 under a load average of about 200
/// on morannon was a roughly 190 s mkdir. Ten minutes is about three times
/// that observed worst case.
const LIFECYCLE_STALL_BOUND: Duration = Duration::from_secs(10 * 60);

/// How long force destruction waits for a cancelled lifecycle to actually
/// stop before refusing to destroy under it. Cancellation kills the
/// operation's child process groups and unwinds its persistence, which is
/// fast in practice; an operation that outlives this bound is wedged in a
/// way destruction must not paper over.
const FORCE_DESTROY_PREEMPT_TIMEOUT: Duration = Duration::from_secs(8);

/// Whether a running lifecycle operation can still be cancelled: open, then
/// either cancelled or committed, and exactly one of those two wins. A cancel
/// records whether daemon shutdown made it.
///
/// An operation commits at the first step a cancel could no longer undo: a
/// create once its new session is published, a graceful close once its
/// verified checkpoint is installed and it starts stopping the session. This
/// is the one owner of whether the operation itself can still be cancelled,
/// and the operation's executor reads [`Self::cancelled`], which is set only
/// when a cancel is accepted, so a committed operation never sees its
/// commands fail as cancelled (#1218). Daemon shutdown is the one exception
/// ([`Self::interrupt`]).
#[derive(Clone, Default)]
pub struct LifecycleControl {
    state: Arc<AtomicU8>,
    pub cancelled: Arc<AtomicBool>,
    cancel_cause: Arc<Mutex<Option<&'static str>>>,
    /// Cancelled once, and never reset, when daemon shutdown stops the
    /// operation, whether or not a person already cancelled it. It is
    /// independent of `state`, which keeps deciding commit versus cancel, so a
    /// shutdown after a person's cancel interrupts the cancel's cleanup
    /// without reopening the commit.
    shutdown: CancellationToken,
}

const LIFECYCLE_OPEN: u8 = 0;
const LIFECYCLE_CANCELLED: u8 = 1;
const LIFECYCLE_COMMITTED: u8 = 2;
/// Cancelled because the daemon is stopping, not by a person or a close.
const LIFECYCLE_CANCELLED_FOR_SHUTDOWN: u8 = 3;

impl LifecycleControl {
    pub fn request_cancel(&self, cause: &'static str) -> bool {
        self.cancel_as(LIFECYCLE_CANCELLED, cause)
    }

    pub(crate) fn cancel_for_shutdown(&self) -> bool {
        self.cancel_as(LIFECYCLE_CANCELLED_FOR_SHUTDOWN, "server shutdown")
    }

    /// The state is written before the flag the executor reads, so an
    /// operation that sees its cancel also sees which cancel it was.
    fn cancel_as(&self, cancelled: u8, cause: &'static str) -> bool {
        let mut cancel_cause = self
            .cancel_cause
            .lock()
            .expect("lifecycle cancel cause poisoned");
        let accepted = self
            .state
            .compare_exchange(
                LIFECYCLE_OPEN,
                cancelled,
                Ordering::AcqRel,
                Ordering::Acquire,
            )
            .is_ok();
        if accepted {
            *cancel_cause = Some(cause);
            // Shutdown is published before the flag the executor reads, so an
            // operation that sees `cancelled` for a shutdown cancel also sees
            // `stopped_for_shutdown()` and never takes it for a person's cancel.
            if cancelled == LIFECYCLE_CANCELLED_FOR_SHUTDOWN {
                self.shutdown.cancel();
            }
            self.cancelled.store(true, Ordering::Release);
        }
        accepted
    }

    /// Completes once shutdown has stopped the operation.
    pub(crate) async fn shutdown_stopped(&self) {
        self.shutdown.cancelled().await;
    }

    /// The operation's executor. Its commands stop for a person's cancel or
    /// for shutdown; its shutdown-only view stops for shutdown alone.
    pub(crate) fn executor(&self) -> CancellableProcessExecutor {
        CancellableProcessExecutor::new(self.cancelled.clone())
            .with_shutdown_cancellation(self.shutdown.clone())
    }

    /// Commit the operation, unless a cancel was accepted first. Only the
    /// first commit is granted.
    pub fn grant_commit(&self) -> bool {
        self.state
            .compare_exchange(
                LIFECYCLE_OPEN,
                LIFECYCLE_COMMITTED,
                Ordering::AcqRel,
                Ordering::Acquire,
            )
            .is_ok()
    }

    fn is_cancellable(&self) -> bool {
        self.state.load(Ordering::Acquire) == LIFECYCLE_OPEN
    }

    fn is_committed(&self) -> bool {
        self.state.load(Ordering::Acquire) == LIFECYCLE_COMMITTED
    }

    fn cancel_accepted(&self) -> bool {
        matches!(
            self.state.load(Ordering::Acquire),
            LIFECYCLE_CANCELLED | LIFECYCLE_CANCELLED_FOR_SHUTDOWN
        )
    }

    pub(crate) fn cancel_cause(&self) -> Option<&'static str> {
        *self
            .cancel_cause
            .lock()
            .expect("lifecycle cancel cause poisoned")
    }

    /// Stop the operation's commands because the daemon is exiting, whether
    /// or not it committed. This is not a cancel: the operation fails where it
    /// is, and the next daemon finishes it from its durable record.
    fn interrupt(&self) {
        // Shutdown first: see `cancel_as`.
        self.shutdown.cancel();
        self.cancelled.store(true, Ordering::Release);
    }

    /// Stop the cleanup of an operation a person already cancelled, because
    /// the daemon is exiting. The commit decision stays as the cancel left it;
    /// the person's cancel already set the flag the executor reads.
    fn interrupt_cancelled_cleanup(&self) {
        self.shutdown.cancel();
    }

    /// Whether daemon shutdown is what stopped the operation's commands, so a
    /// failure can say so instead of only that an operation was cancelled
    /// (#1321). A committed operation's commands are stopped only by
    /// [`Self::interrupt`].
    pub fn stopped_for_shutdown(&self) -> bool {
        self.shutdown.is_cancelled()
    }
}

#[derive(Debug, Clone)]
/// A client's presence, renewed by its heartbeat. The daemon never inspects a
/// client's process: in a container it cannot see one.
struct Attachment {
    renewed: std::time::Instant,
}

/// Clients renew every two seconds, each try bounded by five. A lease this old
/// belongs to a client that has stopped.
const ATTACHMENT_LEASE: Duration = Duration::from_secs(15);

#[derive(Default)]
struct QuotaBoard {
    snapshot: mj_core::snapshot_map::SharedSnapshot<mj_client::quota::QuotaSnapshot>,
    /// Active `(cache_identity, refreshed_at_epoch_seconds)` per profile for
    /// the published reports so stale or relinked forecasts are never paired
    /// with a different quota reading.
    report_stamps: BTreeMap<String, (String, u64)>,
    refresh: Option<tokio::sync::mpsc::UnboundedSender<QuotaRefreshIntent>>,
}

#[derive(Debug, Clone, PartialEq)]
pub(crate) enum QuotaRefreshIntent {
    Force,
    ReconcileSources,
    ProbeOnFault {
        profile_id: String,
        failed_at_epoch_seconds: u64,
    },
    /// Probe these profiles once even though they sit outside the enabled
    /// batch (for `mj quota --with-disabled`); their reports stay served until
    /// their identities change. A forced probe answers now, off the profile's
    /// schedule, even with a fresh report.
    ProbeProfiles {
        requests: Vec<mj_controller::quota::QuotaRefreshRequest>,
        forced: bool,
    },
}

struct SurfaceNotice {
    notice: RuntimeNotice,
    public_text: Option<String>,
}

pub struct RuntimeState {
    launch_id: Option<String>,
    attachments: Mutex<BTreeMap<String, Attachment>>,
    phone_status: Mutex<WebViewerStatus>,
    pub web_viewer: crate::web_viewer::ViewerControl,
    pub(crate) api_credential: std::sync::OnceLock<String>,
    ever_attached: AtomicBool,
    revisions: RuntimeRevisions,
    workspaces_tx: tokio::sync::watch::Sender<Vec<WorkspaceRecord>>,
    workspace_refresh: tokio::sync::Mutex<()>,
    session_manager: SessionManagerControl,
    /// Shared with the role-assignment sync task, which invalidates the
    /// owner's last persisted snapshot when a write fails.
    owner: Arc<Mutex<RuntimeStateOwner>>,
    role_sync_task: Mutex<Option<mj_core::runtime::JoinHandle<()>>>,
    /// Rebuilt by the delegation service when the API server starts; weak so
    /// the backend's ExportRuntime reference does not form an Arc cycle.
    pub(crate) report_backend:
        Mutex<Option<std::sync::Weak<crate::server_runtime::api::ApiBackend>>>,
    pub(crate) rejected_logins: Arc<Mutex<mj_core::credentials::RejectedLogins>>,
    pub(crate) credential_targets:
        Arc<tokio::sync::watch::Sender<Vec<mj_core::credentials::CredentialSyncTarget>>>,
    feed: Mutex<feed::RuntimeHistory>,
    browser: Mutex<browser::BrowserState>,
    availability: Mutex<availability::Availability>,
    availability_requested: tokio::sync::Notify,
    recent_launch: tokio::sync::watch::Sender<Option<mj_core::go::RecentLaunch>>,
    recent_launch_update: Mutex<()>,
    committed: Option<
        tokio::sync::watch::Receiver<
            std::result::Result<Arc<mj_controller::database::CommittedState>, Arc<str>>,
        >,
    >,
    /// Automatic recovery attempts for fenced in-place Moves, keyed by
    /// session. See `maybe_recover_fenced_in_place_move`.
    fenced_move_recovery: Mutex<BTreeMap<String, FencedMoveRecoveryState>>,
    source_stop_recovery: Mutex<BTreeMap<String, session_move::SourceStopRecoveryState>>,
    /// Archive refusals for unchanged session records, reset on daemon restart.
    workspace_closes: Mutex<BTreeMap<String, Arc<AtomicBool>>>,
    login_terminals: Mutex<BTreeMap<String, terminal_streams::LoginInput>>,
    /// Resume ownership can precede its durable workspace assignment.
    workspace_resume_admission: Mutex<BTreeMap<String, Arc<tokio::sync::RwLock<()>>>>,
    /// Work waiting for one session's harness to become ready: the prompts a
    /// person typed while it started, and the hand-off a restored session
    /// carries. One ordered queue per session, each drained by one task.
    startup_prompts: Mutex<BTreeMap<String, StartupQueue>>,
    startup_enqueue: tokio::sync::Mutex<()>,
    /// Orders worker admission against Move source sealing, independently per session.
    startup_delivery_gates: Mutex<BTreeMap<String, std::sync::Weak<tokio::sync::Mutex<()>>>>,
    /// Per-target cancel admission: deduplicates concurrent and stale-projection
    /// interrupts targeting the same observed worker turn without letting
    /// delayed snapshots overwrite newer turns.
    interrupt_admissions: Mutex<BTreeMap<String, Vec<verdicts::InterruptAdmissionEntry>>>,
    controller_loader: fn() -> Result<Controller>,
    config_mutation: tokio::sync::Mutex<auto_afk::Inactivity>,
    inactivity_changed: tokio::sync::Notify,
    projects: Arc<mj_controller::project_catalog::Catalog>,
    profile_catalog: crate::review_host::SharedProfileCatalog,
    session_gate: Arc<RecoveryGate>,
    /// Per-workspace-owner gate serializing borrower sub-agent registration
    /// against checkout-mutating blocker remediation. Weak references reclaim
    /// entries automatically once no caller holds the gate.
    borrower_registration_gates: Mutex<BTreeMap<String, std::sync::Weak<tokio::sync::RwLock<()>>>>,
    worker_upgrade_observer: WorkerUpgradeObserver,
    /// Recent background notices, newest last, with the id of the next one.
    /// Bounded: a surface that never attaches must not make this grow.
    notices: Mutex<VecDeque<SurfaceNotice>>,
    next_notice_id: AtomicU64,
    /// Dashboard requests made on the person's behalf (`mj ui`).
    ui_requests: Mutex<ui_requests::UiRequestBoard>,
    /// What the quota poller last published, and how to wake it. The poller
    /// is the only process that asks a provider for quota; everything else
    /// reads this.
    quota: Mutex<QuotaBoard>,
    /// The one capacity poller and what it shares; set once the daemon
    /// starts it.
    capacity: std::sync::OnceLock<capacity::CapacityFeed>,
    /// Serializes a new container reservation with the durable creation of the
    /// provisioning session that represents it.
    container_admission: tokio::sync::Mutex<()>,
    /// Resume reservations that precede their durable `Provisioning` state.
    container_reservations: Mutex<BTreeMap<String, capacity::ContainerCapacityReservation>>,
    /// What `[review]` last said, republished by the target refresher.
    review_config: Arc<Mutex<mj_core::config::ReviewConfig>>,
    /// Turn review runs here, in the process that owns every session, so a
    /// review happens whether the terminal, the phone, or nobody is attached.
    review_host: TurnReviewHost,
    reviewer_runtime: crate::review_host::SharedReviewerRuntime,
    /// Publishes checkpointed sessions into the user's SessionWiki index.
    wiki: mj_controller::sessionwiki::WikiIndexer,
    /// Power-ranking table. Loaded from disk or the compiled baseline without
    /// waiting on the network; a background task refreshes it.
    pub(crate) power_ranking: mj_controller::power_ranking::PowerRankingStore,
    /// Trailing-60m quota velocity, durable placement reservations, and local
    /// category burn observations.
    pub(crate) quota_telemetry: mj_controller::quota_telemetry::QuotaTelemetryStore,
    preferred_profile_lock: Mutex<()>,
    /// Wakes the quota telemetry task when role-assignment config changes, so
    /// refresh-time protection is recomputed without waiting for the poll.
    pub(crate) quota_reserve_refresh: Arc<tokio::sync::Notify>,
}

/// One monotonic cursor shared by daemon snapshots and their wake-up feed.
///
/// Allocations can come from independent UI and daemon tasks. Publishing an
/// older allocation after a newer one must not move the watch channel
/// backwards, so publication compares against the last visible cursor.
#[derive(Clone)]
struct RuntimeRevisions {
    allocated: Arc<std::sync::atomic::AtomicU64>,
    published: tokio::sync::watch::Sender<u64>,
}

impl RuntimeRevisions {
    fn new(initial: u64) -> Self {
        let (published, _) = tokio::sync::watch::channel(initial);
        Self {
            allocated: Arc::new(std::sync::atomic::AtomicU64::new(initial)),
            published,
        }
    }

    fn allocate(&self) -> u64 {
        self.allocated.fetch_add(1, Ordering::AcqRel) + 1
    }

    fn publish(&self) -> u64 {
        let revision = self.allocate();
        self.publish_allocated(revision);
        revision
    }

    fn publish_allocated(&self, revision: u64) {
        self.published.send_if_modified(|visible| {
            if revision > *visible {
                *visible = revision;
                true
            } else {
                false
            }
        });
    }

    fn notifier(&self) -> Arc<dyn Fn() + Send + Sync> {
        let revisions = self.clone();
        Arc::new(move || {
            revisions.publish();
        })
    }

    fn subscribe(&self) -> tokio::sync::watch::Receiver<u64> {
        self.published.subscribe()
    }

    fn current(&self) -> u64 {
        self.allocated.load(Ordering::Acquire)
    }
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub(crate) enum LifecycleKind {
    Create,
    Suspend,
    Resume,
    Restart,
    UpgradeContainer,
    Move,
    DestroyStopped,
    /// The archive job's destruction: the same teardown as `DestroyStopped`,
    /// with the session's git branch kept unless another branch already
    /// contains every one of its commits. Surfaces see it as a destroy.
    ArchiveStopped,
    ForceDestroy,
    /// A sub-agent stopped because its parent is being suspended: the
    /// teardown of `ForceDestroy`, owned by the parent's suspend, so it is
    /// shown as a stop and cannot be cancelled on its own.
    StopSubagent,
    /// A sub-agent whose turn ended and whose parent was told is having its
    /// worker stopped, keeping everything else (#1161).
    Park,
    /// A parked sub-agent's worker is being started again for its parent's
    /// `send_message`.
    Unpark,
    Cleanup,
    StartupCleanup,
}

impl LifecycleKind {
    fn failure_prefix(self) -> std::borrow::Cow<'static, str> {
        match self {
            Self::Restart => mj_core::state::RESTART_FAILURE_PREFIX.into(),
            Self::Suspend => mj_core::state::CLOSE_FAILURE_PREFIX.into(),
            Self::Move => mj_core::state::MOVE_FAILURE_PREFIX.into(),
            Self::UpgradeContainer => mj_core::state::CONTAINER_UPGRADE_FAILURE_PREFIX.into(),
            Self::ForceDestroy | Self::DestroyStopped => {
                mj_core::state::DESTRUCTION_FAILURE_PREFIX.into()
            }
            _ => format!("{} failed", self.label()).into(),
        }
    }

    /// Whether this operation is a destroy's teardown of the session, which a
    /// second destroy of the same session waits for instead of cancelling.
    fn is_teardown(self) -> bool {
        matches!(
            self,
            LifecycleKind::ForceDestroy
                | LifecycleKind::DestroyStopped
                | LifecycleKind::ArchiveStopped
                | LifecycleKind::StopSubagent
        )
    }

    /// Whether only the operation that started this one may cancel it, never a
    /// person directly. A sub-agent's stop belongs to its parent's suspend,
    /// which is what a person cancels. A park and an unpark belong to the
    /// parent's sub-agent tools: a person ends either by closing the child,
    /// whose close cancels or waits for them.
    fn cancelled_only_by_its_owner(self) -> bool {
        matches!(
            self,
            LifecycleKind::StopSubagent | LifecycleKind::Park | LifecycleKind::Unpark
        )
    }

    /// What a refusal calls this operation, so a person told that a session is
    /// busy learns which operation is holding it (#1010).
    fn label(self) -> &'static str {
        match self {
            LifecycleKind::Create => "create",
            LifecycleKind::Suspend => "suspend",
            LifecycleKind::Resume => "resume",
            LifecycleKind::Restart => "restart",
            LifecycleKind::UpgradeContainer => "container upgrade",
            LifecycleKind::Move => "move",
            LifecycleKind::DestroyStopped => "destroy",
            LifecycleKind::ArchiveStopped => "archive",
            LifecycleKind::ForceDestroy => "force destroy",
            LifecycleKind::StopSubagent => "stop",
            LifecycleKind::Park => "park",
            LifecycleKind::Unpark => "restart",
            LifecycleKind::Cleanup => "cleanup",
            LifecycleKind::StartupCleanup => "failed startup cleanup",
        }
    }
}

/// Whether a lifecycle has exclusive ownership of the worker target, so the
/// session manager must stop polling it. A graceful close needs the manager's
/// relay lease through checkpointing and sealing; once the durable state says
/// `Destroying`, that lease has been released and target teardown is exclusive.
///
/// A park needs the session actor: it takes the actor's connection to admit
/// the park only while the worker is idle. Once the record says `Parked` the
/// manager drops the session on its own. Once unpark commits an active record
/// and boot intent, the actor can observe startup; the session owner defers
/// readiness settlement while the wake lifecycle is mutating its worker.
fn lifecycle_owns_worker_target(kind: LifecycleKind, state: Option<SessionState>) -> bool {
    match kind {
        LifecycleKind::Suspend => state == Some(SessionState::Destroying),
        LifecycleKind::Park => false,
        LifecycleKind::Unpark => state == Some(SessionState::Parked),
        LifecycleKind::Move | LifecycleKind::Restart | LifecycleKind::UpgradeContainer => {
            !matches!(
                state,
                Some(
                    SessionState::Running
                        | SessionState::Disconnected
                        | SessionState::Checkpointing
                        | SessionState::Closing
                )
            )
        }
        _ => true,
    }
}

/// Whether an operation admitted on a record in this durable state starts
/// committed, so that nothing can cancel it ([`LifecycleControl`]).
///
/// A park is short and never cancellable: it ends with the worker stopped and
/// the record written, so a close that wants the child waits for it. Marking it
/// committed makes `admit` and `LifecyclePreemption` wait instead of cancelling
/// a control whose executor ignores the cancel.
///
/// A failed startup's teardown must finish. A close or a Restart admitted on a
/// record that already says `Destroying` was past its point of no return
/// before this daemon started: its checkpoint is sealed, or a child's final
/// conversation is durable, and stopping cleanup now only strands the target.
fn lifecycle_starts_committed(kind: LifecycleKind, state: Option<SessionState>) -> bool {
    matches!(
        kind,
        LifecycleKind::Cleanup | LifecycleKind::StartupCleanup | LifecycleKind::Park
    ) || matches!(
        kind,
        LifecycleKind::Suspend | LifecycleKind::Restart | LifecycleKind::UpgradeContainer
    ) && state == Some(SessionState::Destroying)
}

/// How a stop request has to be carried out, given the durable record.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
enum CloseRoute {
    /// Stop only the borrowed worker, keeping its conversation in the store.
    Borrower,
    /// Run the graceful close from the start.
    Graceful,
    /// A previous close stopped partway; finish it from its checkpoint.
    RecoverInterrupted,
    /// Nothing to checkpoint: tear down whatever target is left and settle.
    SettleWithoutCheckpoint,
    /// Already stopped, but the target still has to be removed.
    DeferredCleanup,
    /// Already stopped with nothing left to do.
    Done,
}

/// An owning session mid-close with a live target cannot be closed again from the start:
/// its worker socket is gone, so a fresh checkpoint attempt only fails on
/// connect. Recovery finishes it from the checkpoint the first close verified.
fn close_route(session: &SessionRecord, owns_environment: bool) -> CloseRoute {
    if !owns_environment {
        CloseRoute::Borrower
    } else if crate::pollers::is_interrupted_close(session) {
        CloseRoute::RecoverInterrupted
    } else if session.state == SessionState::Stopped {
        if session.target.is_some() {
            CloseRoute::DeferredCleanup
        } else {
            CloseRoute::Done
        }
    } else if mj_controller::controller::has_nothing_to_checkpoint(session) {
        CloseRoute::SettleWithoutCheckpoint
    } else {
        CloseRoute::Graceful
    }
}

/// The durable state of one record as the locked controller holds it.
fn durable_session_state(controller: &Controller, session_id: &str) -> Option<SessionState> {
    controller
        .state
        .sessions
        .get(session_id)
        .map(|session| session.state)
}

pub(crate) use mj_controller::database::StartupStep;

/// One supervised drain per session. Pending payloads stay in SQLite.
struct StartupQueue {
    identity: Arc<()>,
    last_error: Option<String>,
    cancel: CancellationToken,
    task: Option<mj_core::runtime::JoinHandle<()>>,
}

struct LifecycleProgress {
    last_stage_change: tokio::time::Instant,
    next_stream: u64,
    streams: BTreeMap<u64, ActiveStream>,
    stall_progress_changed: Option<Arc<tokio::sync::Notify>>,
}

struct ActiveStream {
    purpose: String,
    last_byte: tokio::time::Instant,
}

impl LifecycleProgress {
    fn new() -> Self {
        Self {
            last_stage_change: tokio::time::Instant::now(),
            next_stream: 0,
            streams: BTreeMap::new(),
            stall_progress_changed: None,
        }
    }
}

struct ActiveLifecycle {
    permanent_close: bool,
    origin: lifecycle::LifecycleOrigin,
    move_operation_id: Option<String>,
    /// Durable intent bound by Restart admission; cleanup names this exact owner.
    restart_intent: Option<String>,
    upgrade_work: Arc<Mutex<Option<mj_controller::upgrade::Work>>>,
    phase: LifecyclePhase,
    operation_id: String,
    /// The one owner of whether this operation may still be cancelled.
    control: LifecycleControl,
    kind: LifecycleKind,
    started_at_epoch_seconds: u64,
    active_stages: BTreeMap<ProvisionStage, (usize, u64)>,
    progress: LifecycleProgress,
    /// The workspace a resume is claiming before its durable record changes.
    /// Workspace deletion consults this so it cannot race the claim.
    resume_workspace_id: Option<String>,
    resume_destination: Option<(String, String)>,
    notice: Option<String>,
    request_key: Option<String>,
    _move_guard: Option<MoveMutationGuard>,
    result: LifecycleWatch,
    acceptance: LifecycleAcceptance,
}

enum LifecyclePhase {
    Executing,
    RetiringContainer,
    CompletingRestart,
    CancellingRestart,
    MovingDestination,
    Cancelling,
    CancellingMoveDestination,
    Completed(LifecycleResult),
}

impl ActiveLifecycle {
    fn is_running(&self) -> bool {
        !matches!(self.phase, LifecyclePhase::Completed(_))
    }

    fn is_joinable(&self) -> bool {
        self.is_running() && !self.control.cancel_accepted()
    }

    fn check_request(
        &self,
        session_id: &str,
        kind: LifecycleKind,
        key: Option<&str>,
        workspace: Option<&str>,
        child_close: bool,
        permanent_close: bool,
    ) -> Result<()> {
        use mj_core::state::move_machine::{JoinDecision, admit_join};
        match admit_join(
            child_close,
            self.request_key.as_deref() == key,
            self.kind == kind,
            workspace.is_none() || self.resume_workspace_id.as_deref() == workspace,
            !permanent_close || self.permanent_close,
        ) {
            JoinDecision::DifferentRequest => anyhow::bail!(
                "another lifecycle request with different selections is already running for session {session_id}"
            ),
            JoinDecision::DifferentOperation => anyhow::bail!(
                "another lifecycle operation is already running for session {session_id}"
            ),
            JoinDecision::DifferentWorkspace => {
                anyhow::bail!("session {session_id} is already resuming into another workspace")
            }
            JoinDecision::Join => {}
        }
        Ok(())
    }

    /// The stages this operation is in, oldest stage first.
    fn stage_labels(&self) -> Vec<String> {
        self.active_stages
            .keys()
            .map(|stage| stage.label())
            .collect()
    }

    fn pending_upgrade_failed(&self) -> bool {
        self.kind == LifecycleKind::UpgradeContainer
            && self.restart_intent.is_some()
            && !self.control.is_committed()
            && matches!(self.phase, LifecyclePhase::Completed(Err(_)))
    }

    fn is_visible(&self) -> bool {
        self.is_running()
            || self.pending_upgrade_failed()
            || matches!(
                self.phase,
                LifecyclePhase::Completed(Ok(DaemonLifecycleResult::DeferredCleanup))
            )
    }

    fn request_cancel(&mut self, session_id: &str, cause: &'static str) -> bool {
        let accepted = self.cancel_with(|control| control.request_cancel(cause));
        if accepted {
            tracing::info!(session_id, kind = self.kind.label(), reference = %self.operation_id, cause, "lifecycle cancellation accepted");
        }
        accepted
    }

    fn cancel_with(&mut self, cancel: impl FnOnce(&LifecycleControl) -> bool) -> bool {
        use mj_core::state::move_machine::{CancelDecision, admit_cancellation};
        let decision = admit_cancellation(
            self.pending_upgrade_failed(),
            matches!(self.phase, LifecyclePhase::Executing),
            matches!(self.phase, LifecyclePhase::MovingDestination),
        );
        if decision == CancelDecision::Refuse {
            return false;
        }
        let accepted = cancel(&self.control);
        if accepted {
            self.phase = match decision {
                CancelDecision::CancelDestination => LifecyclePhase::CancellingMoveDestination,
                CancelDecision::Cancel => LifecyclePhase::Cancelling,
                CancelDecision::Refuse => unreachable!(),
            };
        }
        accepted
    }

    fn is_cancellable(&self) -> bool {
        (self.pending_upgrade_failed()
            || matches!(
                self.phase,
                LifecyclePhase::Executing | LifecyclePhase::MovingDestination
            ))
            && self.control.is_cancellable()
    }

    /// Whether a person may cancel this operation now. The dashboard offers a
    /// cancel, and a person's cancel is accepted, only when this holds.
    ///
    /// Besides the operation's own control, a failed startup's cleanup keeps
    /// a person from cancelling whatever operation runs it: create, resume and
    /// unpark move their record to `StartupCleanup` in code that does not hold
    /// the control, and that cleanup ignores cancellation anyway.
    fn cancellable_by_person(&self, durable: Option<SessionState>) -> bool {
        self.person_may_cancel_kind(durable) && self.is_cancellable()
    }

    fn person_may_cancel_kind(&self, durable: Option<SessionState>) -> bool {
        !self.kind.cancelled_only_by_its_owner() && durable != Some(SessionState::StartupCleanup)
    }

    /// Whether a person's cancel of this restart ends it by releasing its
    /// durable intent. A shutdown that interrupted the rollback leaves the
    /// intent, and the image pin it holds, to the next daemon.
    fn cancelled_restart_releases_intent(&self) -> bool {
        matches!(self.phase, LifecyclePhase::CancellingRestart)
            && !self.control.stopped_for_shutdown()
    }

    /// Stop this operation for daemon shutdown. An operation that can still be
    /// cancelled is cancelled. One a person already cancelled has its cleanup
    /// stopped. A committed one is interrupted, because the
    /// next daemon finishes it from its record, except a committed create,
    /// which is a moment from `Running` and finishes. An uncommitted create
    /// is stopped without rolling back (see `stopped_for_shutdown`): its
    /// create intent makes the next daemon finish it.
    fn interrupt_for_shutdown(&mut self) -> bool {
        if self.kind == LifecycleKind::UpgradeContainer
            && matches!(self.phase, LifecyclePhase::RetiringContainer)
        {
            self.control.interrupt();
            return true;
        }
        if self.cancel_with(LifecycleControl::cancel_for_shutdown) {
            return true;
        }
        // A person's cancel already won, so the operation is rolling back,
        // whichever phase the canceller left it in (a phone action cancels
        // the control without changing the phase). Shutdown still stops that
        // cleanup's commands; the commit decision stays lost. A create's
        // rollback runs to completion regardless.
        if self.kind != LifecycleKind::Create && self.control.cancel_accepted() && self.is_running()
        {
            self.control.interrupt_cancelled_cleanup();
            return true;
        }
        let interruptible = self.kind != LifecycleKind::Create
            && self.control.is_committed()
            && matches!(
                self.phase,
                LifecyclePhase::Executing | LifecyclePhase::MovingDestination
            );
        if interruptible {
            self.control.interrupt();
        }
        interruptible
    }
}

#[derive(Debug, Clone)]
enum DaemonLifecycleResult {
    Done,
    DeferredCleanup,
    Move(MoveOutcome),
    Park(mj_controller::controller::ParkOutcome),
}

/// How one lifecycle operation ended when it failed.
///
/// The result is broadcast to every waiter, which is why it cannot simply be
/// the `anyhow::Error`: that is not clonable. Keeping the refusal beside the
/// text is what lets a reason written for the caller survive the crossing; a
/// failure rebuilt from a string alone would arrive as an internal fault.
#[derive(Debug, Clone)]
pub(crate) struct LifecycleFailure {
    pub(crate) detail: String,
    pub(crate) refusal: Option<Refusal>,
    pub(crate) reason: Option<mj_controller::controller::LifecycleFailureReason>,
}

/// One lifecycle operation's outcome, and the channel every waiter reads it
/// from. `None` means the operation is still running.
type LifecycleResult = std::result::Result<DaemonLifecycleResult, LifecycleFailure>;
type LifecycleWatch = tokio::sync::watch::Receiver<Option<LifecycleResult>>;

type LifecycleAcceptance =
    tokio::sync::watch::Receiver<Option<std::result::Result<(), LifecycleFailure>>>;

pub(crate) struct StartedLifecycle {
    receipt: LifecycleReceipt,
    result: LifecycleWatch,
    acceptance: LifecycleAcceptance,
    /// Cloned destroy hold for synchronous callers that must keep handoff
    /// admission through writing their final acknowledgement.
    destroy_admission: Option<mj_controller::upgrade::Work>,
}

impl LifecycleFailure {
    fn of(error: &anyhow::Error) -> Self {
        // Protocol errors can contain caller-provided IDs and other data. Only
        // the worker's fixed turn-control admission sentences are public.
        let relay_refusal = error
            .downcast_ref::<mj_controller::worker_client::RelayRejected>()
            .map(|rejected| rejected.0.message.clone())
            .or_else(|| {
                error
                    .downcast_ref::<mj_controller::session_manager::SubmitRefusalCode>()
                    .map(|_| error.root_cause().to_string())
            })
            .filter(|message| mj_core::relay::public_refusal::is_public(message))
            .map(Refusal::precondition);
        Self {
            detail: format!("{error:#}"),
            refusal: Refusal::of(error).or(relay_refusal),
            reason: error
                .downcast_ref::<mj_controller::controller::LifecycleFailureReason>()
                .copied(),
        }
    }

    /// A failure with no reason written for a caller, such as a task that died
    /// before the operation could say anything about itself.
    fn internal(detail: impl Into<String>) -> Self {
        Self {
            detail: detail.into(),
            refusal: None,
            reason: None,
        }
    }

    /// Rebuild the error a waiter sees, with the refusal still attached.
    fn into_error(self) -> anyhow::Error {
        let error = match self.refusal {
            Some(refusal) => anyhow::Error::new(refusal).context(self.detail),
            None => anyhow::Error::msg(self.detail),
        };
        match self.reason {
            Some(reason) => error.context(reason),
            None => error,
        }
    }

    fn public_message(&self, prefix: &str, reference: &str) -> String {
        crate::server::lifecycle_failure_message(
            prefix,
            self.refusal.as_ref(),
            self.reason,
            reference,
        )
    }
}

impl std::fmt::Display for LifecycleFailure {
    fn fmt(&self, formatter: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        formatter.write_str(&self.detail)
    }
}

impl From<LifecycleKind> for RuntimeLifecycleKind {
    fn from(kind: LifecycleKind) -> Self {
        match kind {
            LifecycleKind::Create => Self::Create,
            LifecycleKind::Suspend => Self::Suspend,
            LifecycleKind::Resume => Self::Resume,
            LifecycleKind::Restart | LifecycleKind::UpgradeContainer => Self::Resume,
            LifecycleKind::Move => Self::Move,
            LifecycleKind::DestroyStopped | LifecycleKind::ArchiveStopped => Self::DestroyStopped,
            LifecycleKind::ForceDestroy => Self::ForceDestroy,
            // A park is shown as the sub-agent stop it is, and an unpark as
            // the resume it is; neither needs a wire kind of its own.
            LifecycleKind::StopSubagent | LifecycleKind::Park => Self::StopSubagent,
            LifecycleKind::Unpark => Self::Resume,
            LifecycleKind::Cleanup | LifecycleKind::StartupCleanup => Self::Cleanup,
        }
    }
}

mod close;
mod close_workspace;
pub(crate) mod create;
mod lifecycle;
pub(crate) mod mailbox_delivery;
pub(crate) mod notices;
mod purge;
pub(crate) mod push_delivery;
mod resume;
mod snapshot;
pub(crate) mod startup_followup;
mod state;
pub(crate) use state::ChildReview;
mod subagent_park;
pub(crate) use subagent_park::child_park_view;
mod support;
pub(crate) mod ui_requests;
mod views;
use support::*;
mod activity_cleanup;
pub(crate) mod delegation;
mod diagnostics;
mod previous_daemon;
mod prewarm;
mod process;
pub use process::*;
mod serve;
use serve::*;
mod actions;
mod machine;
use actions::*;
mod guards;
pub(crate) use guards::*;
mod dashboard_api;
mod dashboard_reads;
mod terminal_operations;
mod terminal_repositories;
mod terminal_setup;
mod terminal_streams;

#[cfg(test)]
pub(crate) mod tests;
#[cfg(test)]
mod turn_status_corpus_tests;

pub(crate) mod continuation;

mod attention;
