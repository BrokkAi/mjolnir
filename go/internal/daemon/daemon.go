// Port of mj-daemon/src/daemon.rs.

// Persistent per-user controller daemon and its authenticated local protocol.

package daemon

import (
	"context"
	"sync/atomic"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/accounts"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/mjimport"
	"github.com/BrokkAi/mjolnir/go/internal/reviewhost"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/sessionwiki"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// How long the epilogue is given before the process leaves anyway.
//
// Every daemon exit -- stop, SIGTERM, idle, a store that moved underneath it
// -- unwinds through the same epilogue, and every step of it is bounded in
// practice. This makes "the daemon did not stop" impossible rather than
// unlikely, and it must stay well inside [`STOP_TIMEOUT`] so a client waiting
// on a stop sees the exit rather than its own deadline.
const shutdownForceExitTimeout time.Duration = 10 * time.Second

// The existing ten-minute reviewer Create idle bound (#1438) also measures
// time since the last byte of an active transfer (#1583, #1571).
//
// The longest stage measured on 2026-11-06 under a load average of about 200
// on morannon was a roughly 190 s mkdir. Ten minutes is about three times
// that observed worst case.
const lifecycleStallBound time.Duration = 10 * 60 * time.Second

// How long force destruction waits for a cancelled lifecycle to actually
// stop before refusing to destroy under it. Cancellation kills the
// operation's child process groups and unwinds its persistence, which is
// fast in practice; an operation that outlives this bound is wedged in a
// way destruction must not paper over.
const forceDestroyPreemptTimeout time.Duration = 8 * time.Second

// Whether a running lifecycle operation can still be cancelled: open, then
// either cancelled or committed, and exactly one of those two wins. A cancel
// records whether daemon shutdown made it.
//
// An operation commits at the first step a cancel could no longer undo: a
// create once its new session is published, a graceful close once its
// verified checkpoint is installed and it starts stopping the session. This
// is the one owner of whether the operation itself can still be cancelled,
// and the operation's executor reads [`Self::cancelled`], which is set only
// when a cancel is accepted, so a committed operation never sees its
// commands fail as cancelled (#1218). Daemon shutdown is the one exception
// ([`Self::interrupt`]).
//
// Rust derives: Clone, Default
type LifecycleControl struct {
	state            *atomic.Uint32
	Cancelled        *atomic.Bool
	cancelCauseField *controller.Mutex[*string]
	// Cancelled once, and never reset, when daemon shutdown stops the
	// operation, whether or not a person already cancelled it. It is
	// independent of `state`, which keeps deciding commit versus cancel, so a
	// shutdown after a person's cancel interrupts the cancel's cleanup
	// without reopening the commit.
	shutdown context.Context
}

const lifecycleOpen uint8 = 0

const lifecycleCancelled uint8 = 1

const lifecycleCommitted uint8 = 2

// Cancelled because the daemon is stopping, not by a person or a close.
const lifecycleCancelledForShutdown uint8 = 3

func (l *LifecycleControl) RequestCancel(cause string) bool {
	panic("unported: mj-daemon/src/daemon.rs LifecycleControl::request_cancel")
}

func (l *LifecycleControl) cancelForShutdown() bool {
	panic("unported: mj-daemon/src/daemon.rs LifecycleControl::cancel_for_shutdown")
}

// The state is written before the flag the executor reads, so an
// operation that sees its cancel also sees which cancel it was.
func (l *LifecycleControl) cancelAs(cancelled uint8, cause string) bool {
	panic("unported: mj-daemon/src/daemon.rs LifecycleControl::cancel_as")
}

// Completes once shutdown has stopped the operation.
func (l *LifecycleControl) shutdownStopped(ctx context.Context) {
	panic("unported: mj-daemon/src/daemon.rs LifecycleControl::shutdown_stopped")
}

// The operation's executor. Its commands stop for a person's cancel or
// for shutdown; its shutdown-only view stops for shutdown alone.
func (l *LifecycleControl) executor() core.CancellableProcessExecutor {
	panic("unported: mj-daemon/src/daemon.rs LifecycleControl::executor")
}

// Commit the operation, unless a cancel was accepted first. Only the
// first commit is granted.
func (l *LifecycleControl) GrantCommit() bool {
	panic("unported: mj-daemon/src/daemon.rs LifecycleControl::grant_commit")
}

func (l *LifecycleControl) isCancellable() bool {
	panic("unported: mj-daemon/src/daemon.rs LifecycleControl::is_cancellable")
}

func (l *LifecycleControl) isCommitted() bool {
	panic("unported: mj-daemon/src/daemon.rs LifecycleControl::is_committed")
}

func (l *LifecycleControl) cancelAccepted() bool {
	panic("unported: mj-daemon/src/daemon.rs LifecycleControl::cancel_accepted")
}

func (l *LifecycleControl) cancelCause() (string, bool) {
	panic("unported: mj-daemon/src/daemon.rs LifecycleControl::cancel_cause")
}

// Stop the operation's commands because the daemon is exiting, whether
// or not it committed. This is not a cancel: the operation fails where it
// is, and the next daemon finishes it from its durable record.
func (l *LifecycleControl) interrupt() {
	panic("unported: mj-daemon/src/daemon.rs LifecycleControl::interrupt")
}

// Stop the cleanup of an operation a person already cancelled, because
// the daemon is exiting. The commit decision stays as the cancel left it;
// the person's cancel already set the flag the executor reads.
func (l *LifecycleControl) interruptCancelledCleanup() {
	panic("unported: mj-daemon/src/daemon.rs LifecycleControl::interrupt_cancelled_cleanup")
}

// Whether daemon shutdown is what stopped the operation's commands, so a
// failure can say so instead of only that an operation was cancelled
// (#1321). A committed operation's commands are stopped only by
// [`Self::interrupt`].
func (l *LifecycleControl) StoppedForShutdown() bool {
	panic("unported: mj-daemon/src/daemon.rs LifecycleControl::stopped_for_shutdown")
}

// A client's presence, renewed by its heartbeat. The daemon never inspects a
// client's process: in a container it cannot see one.
type attachment struct {
	renewed time.Time
}

// Clients renew every two seconds, each try bounded by five. A lease this old
// belongs to a client that has stopped.
const attachmentLease time.Duration = 15 * time.Second

// Rust derives: Default
type quotaBoard struct {
	snapshot core.SharedSnapshot[client.QuotaSnapshot]
	// Active `(cache_identity, refreshed_at_epoch_seconds)` per profile for
	// the published reports so stale or relinked forecasts are never paired
	// with a different quota reading.
	reportStamps map[string]struct {
		V0 string
		V1 uint64
	}
	refresh *core.Unbounded[quotaRefreshIntent]
}

type quotaRefreshIntent interface{ isQuotaRefreshIntent() }

type quotaRefreshIntentForce struct{}

type quotaRefreshIntentReconcileSources struct{}

type quotaRefreshIntentProbeOnFault struct {
	profileID            string
	failedAtEpochSeconds uint64
}

// Probe these profiles once even though they sit outside the enabled
// batch (for `mj quota --with-disabled`); their reports stay served until
// their identities change. A forced probe answers now, off the profile's
// schedule, even with a fresh report.
type quotaRefreshIntentProbeProfiles struct {
	requests []accounts.QuotaRefreshRequest
	forced   bool
}

func (quotaRefreshIntentForce) isQuotaRefreshIntent()            {}
func (quotaRefreshIntentReconcileSources) isQuotaRefreshIntent() {}
func (quotaRefreshIntentProbeOnFault) isQuotaRefreshIntent()     {}
func (quotaRefreshIntentProbeProfiles) isQuotaRefreshIntent()    {}

type surfaceNotice struct {
	notice     client.RuntimeNotice
	publicText *string
}

type RuntimeState struct {
	launchID         *string
	attachmentsField controller.Mutex[map[string]attachment]
	phoneStatusField controller.Mutex[client.WebViewerStatus]
	WebViewer        *ViewerControl
	apiCredential    sessionruntime.OnceLock[string]
	everAttached     atomic.Bool
	revisions        runtimeRevisions
	workspacesTx     *sessionruntime.WatchSender[[]core.WorkspaceRecord]
	workspaceRefresh controller.Mutex[struct{}]
	sessionManager   sessionruntime.SessionManagerControl
	// Shared with the role-assignment sync task, which invalidates the
	// owner's last persisted snapshot when a write fails.
	ownerField   *controller.Mutex[runtimeStateOwner]
	roleSyncTask controller.Mutex[*core.JoinHandle[struct{}]]
	// Rebuilt by the delegation service when the API server starts; weak so
	// the backend's ExportRuntime reference does not form an Arc cycle.
	reportBackend         controller.Mutex[*ApiBackend]
	rejectedLogins        *controller.Mutex[core.RejectedLogins]
	credentialTargets     *sessionruntime.WatchSender[[]core.CredentialSyncTarget]
	feed                  controller.Mutex[runtimeHistory]
	browser               controller.Mutex[browserState]
	availabilityField     controller.Mutex[availability]
	availabilityRequested *controller.Notify
	recentLaunch          *sessionruntime.WatchSender[*core.RecentLaunch]
	recentLaunchUpdate    controller.Mutex[struct{}]
	committed             *sessionruntime.WatchReceiver[sessionruntime.Result[*store.CommittedState]]
	// Automatic recovery attempts for fenced in-place Moves, keyed by
	// session. See `maybe_recover_fenced_in_place_move`.
	fencedMoveRecovery controller.Mutex[map[string]fencedMoveRecoveryState]
	sourceStopRecovery controller.Mutex[map[string]sourceStopRecoveryState]
	// Archive refusals for unchanged session records, reset on daemon restart.
	workspaceCloses controller.Mutex[map[string]*atomic.Bool]
	loginTerminals  controller.Mutex[map[string]loginInput]
	// Resume ownership can precede its durable workspace assignment.
	workspaceResumeAdmission controller.Mutex[map[string]*controller.RwLock[struct{}]]
	// Work waiting for one session's harness to become ready: the prompts a
	// person typed while it started, and the hand-off a restored session
	// carries. One ordered queue per session, each drained by one task.
	startupPrompts controller.Mutex[map[string]startupQueue]
	startupEnqueue controller.Mutex[struct{}]
	// Orders worker admission against Move source sealing, independently per session.
	startupDeliveryGates controller.Mutex[map[string]*controller.Mutex[struct{}]]
	// Per-target cancel admission: deduplicates concurrent and stale-projection
	// interrupts targeting the same observed worker turn without letting
	// delayed snapshots overwrite newer turns.
	interruptAdmissions controller.Mutex[map[string][]interruptAdmissionEntry]
	controllerLoader    func() (controller.Controller, error)
	configMutation      controller.Mutex[inactivity]
	inactivityChanged   *controller.Notify
	projectsField       *mjimport.Catalog
	profileCatalog      sharedProfileCatalog
	sessionGateField    *core.RecoveryGate
	// Per-workspace-owner gate serializing borrower sub-agent registration
	// against checkout-mutating blocker remediation. Weak references reclaim
	// entries automatically once no caller holds the gate.
	borrowerRegistrationGates controller.Mutex[map[string]*controller.RwLock[struct{}]]
	workerUpgradeObserver     *WorkerUpgradeObserver
	// Recent background notices, newest last, with the id of the next one.
	// Bounded: a surface that never attaches must not make this grow.
	notices      controller.Mutex[[]surfaceNotice]
	nextNoticeID atomic.Uint64
	// Dashboard requests made on the person's behalf (`mj ui`).
	uiRequests controller.Mutex[uiRequestBoard]
	// What the quota poller last published, and how to wake it. The poller
	// is the only process that asks a provider for quota; everything else
	// reads this.
	quota controller.Mutex[quotaBoard]
	// The one capacity poller and what it shares; set once the daemon
	// starts it.
	capacity sessionruntime.OnceLock[capacityFeed]
	// Serializes a new container reservation with the durable creation of the
	// provisioning session that represents it.
	containerAdmission controller.Mutex[struct{}]
	// Resume reservations that precede their durable `Provisioning` state.
	containerReservations controller.Mutex[map[string]containerCapacityReservation]
	// What `[review]` last said, republished by the target refresher.
	reviewConfig *controller.Mutex[core.ReviewConfig]
	// Turn review runs here, in the process that owns every session, so a
	// review happens whether the terminal, the phone, or nobody is attached.
	reviewHost      reviewhost.TurnReviewHost
	reviewerRuntime sharedReviewerRuntime
	// Publishes checkpointed sessions into the user's SessionWiki index.
	wiki sessionwiki.WikiIndexer
	// Power-ranking table. Loaded from disk or the compiled baseline without
	// waiting on the network; a background task refreshes it.
	powerRanking accounts.PowerRankingStore
	// Trailing-60m quota velocity, durable placement reservations, and local
	// category burn observations.
	quotaTelemetry       accounts.QuotaTelemetryStore
	preferredProfileLock controller.Mutex[struct{}]
	// Wakes the quota telemetry task when role-assignment config changes, so
	// refresh-time protection is recomputed without waiting for the poll.
	quotaReserveRefresh *controller.Notify
}

// One monotonic cursor shared by daemon snapshots and their wake-up feed.
//
// Allocations can come from independent UI and daemon tasks. Publishing an
// older allocation after a newer one must not move the watch channel
// backwards, so publication compares against the last visible cursor.
type runtimeRevisions struct {
	allocated *atomic.Uint64
	published *sessionruntime.WatchSender[uint64]
}

// Rust: `RuntimeRevisions::new`.
func newRuntimeRevisions(initial uint64) runtimeRevisions {
	panic("unported: mj-daemon/src/daemon.rs RuntimeRevisions::new")
}

func (r *runtimeRevisions) allocate() uint64 {
	panic("unported: mj-daemon/src/daemon.rs RuntimeRevisions::allocate")
}

func (r *runtimeRevisions) publish() uint64 {
	panic("unported: mj-daemon/src/daemon.rs RuntimeRevisions::publish")
}

func (r *runtimeRevisions) publishAllocated(revision uint64) {
	panic("unported: mj-daemon/src/daemon.rs RuntimeRevisions::publish_allocated")
}

func (r *runtimeRevisions) notifier() func() {
	panic("unported: mj-daemon/src/daemon.rs RuntimeRevisions::notifier")
}

func (r *runtimeRevisions) subscribe() *sessionruntime.WatchReceiver[uint64] {
	panic("unported: mj-daemon/src/daemon.rs RuntimeRevisions::subscribe")
}

func (r *runtimeRevisions) current() uint64 {
	panic("unported: mj-daemon/src/daemon.rs RuntimeRevisions::current")
}

type lifecycleKind int

const (
	lifecycleKindCreate lifecycleKind = iota
	lifecycleKindSuspend
	lifecycleKindResume
	lifecycleKindRestart
	lifecycleKindUpgradeContainer
	lifecycleKindMove
	lifecycleKindDestroyStopped
	// The archive job's destruction: the same teardown as `DestroyStopped`,
	// with the session's git branch kept unless another branch already
	// contains every one of its commits. Surfaces see it as a destroy.
	lifecycleKindArchiveStopped
	lifecycleKindForceDestroy
	// A sub-agent stopped because its parent is being suspended: the
	// teardown of `ForceDestroy`, owned by the parent's suspend, so it is
	// shown as a stop and cannot be cancelled on its own.
	lifecycleKindStopSubagent
	// A sub-agent whose turn ended and whose parent was told is having its
	// worker stopped, keeping everything else (#1161).
	lifecycleKindPark
	// A parked sub-agent's worker is being started again for its parent's
	// `send_message`.
	lifecycleKindUnpark
	lifecycleKindCleanup
	lifecycleKindStartupCleanup
)

func (l lifecycleKind) failurePrefix() string {
	panic("unported: mj-daemon/src/daemon.rs LifecycleKind::failure_prefix")
}

// Whether this operation is a destroy's teardown of the session, which a
// second destroy of the same session waits for instead of cancelling.
func (l lifecycleKind) isTeardown() bool {
	panic("unported: mj-daemon/src/daemon.rs LifecycleKind::is_teardown")
}

// Whether only the operation that started this one may cancel it, never a
// person directly. A sub-agent's stop belongs to its parent's suspend,
// which is what a person cancels. A park and an unpark belong to the
// parent's sub-agent tools: a person ends either by closing the child,
// whose close cancels or waits for them.
func (l lifecycleKind) cancelledOnlyByItsOwner() bool {
	panic("unported: mj-daemon/src/daemon.rs LifecycleKind::cancelled_only_by_its_owner")
}

// What a refusal calls this operation, so a person told that a session is
// busy learns which operation is holding it (#1010).
func (l lifecycleKind) label() string {
	panic("unported: mj-daemon/src/daemon.rs LifecycleKind::label")
}

// Whether a lifecycle has exclusive ownership of the worker target, so the
// session manager must stop polling it. A graceful close needs the manager's
// relay lease through checkpointing and sealing; once the durable state says
// `Destroying`, that lease has been released and target teardown is exclusive.
//
// A park needs the session actor: it takes the actor's connection to admit
// the park only while the worker is idle. Once the record says `Parked` the
// manager drops the session on its own. Once unpark commits an active record
// and boot intent, the actor can observe startup; the session owner defers
// readiness settlement while the wake lifecycle is mutating its worker.
func lifecycleOwnsWorkerTarget(kind lifecycleKind, state *core.SessionState) bool {
	panic("unported: mj-daemon/src/daemon.rs lifecycle_owns_worker_target")
}

// Whether an operation admitted on a record in this durable state starts
// committed, so that nothing can cancel it ([`LifecycleControl`]).
//
// A failed startup's teardown must finish. A close or a Restart admitted on a
// record that already says `Destroying` was past its point of no return
// before this daemon started: its checkpoint is sealed, or a child's final
// conversation is durable, and stopping cleanup now only strands the target.
func lifecycleStartsCommitted(kind lifecycleKind, state *core.SessionState) bool {
	panic("unported: mj-daemon/src/daemon.rs lifecycle_starts_committed")
}

// How a stop request has to be carried out, given the durable record.
type closeRoute int

const (
	// Stop only the borrowed worker, keeping its conversation in the store.
	closeRouteBorrower closeRoute = iota
	// Run the graceful close from the start.
	closeRouteGraceful
	// A previous close stopped partway; finish it from its checkpoint.
	closeRouteRecoverInterrupted
	// Nothing to checkpoint: tear down whatever target is left and settle.
	closeRouteSettleWithoutCheckpoint
	// Already stopped, but the target still has to be removed.
	closeRouteDeferredCleanup
	// Already stopped with nothing left to do.
	closeRouteDone
)

// An owning session mid-close with a live target cannot be closed again from the start:
// its worker socket is gone, so a fresh checkpoint attempt only fails on
// connect. Recovery finishes it from the checkpoint the first close verified.
func daemonCloseRoute(session *core.SessionRecord, ownsEnvironment bool) closeRoute {
	panic("unported: mj-daemon/src/daemon.rs close_route")
}

// The durable state of one record as the locked controller holds it.
func durableSessionState(controllerArg *controller.Controller, sessionID string) (core.SessionState, bool) {
	panic("unported: mj-daemon/src/daemon.rs durable_session_state")
}

// One supervised drain per session. Pending payloads stay in SQLite.
type startupQueue struct {
	identity  struct{}
	lastError *string
	cancel    context.Context
	task      *core.JoinHandle[struct{}]
}

type lifecycleProgress struct {
	lastStageChange      time.Time
	nextStream           uint64
	streams              map[uint64]activeStream
	stallProgressChanged *controller.Notify
}

type activeStream struct {
	purpose  string
	lastByte time.Time
}

// Rust: `LifecycleProgress::new`.
func newLifecycleProgress() lifecycleProgress {
	panic("unported: mj-daemon/src/daemon.rs LifecycleProgress::new")
}

type activeLifecycle struct {
	origin          core.LifecycleOrigin
	moveOperationID *string
	// Durable intent bound by Restart admission; cleanup names this exact owner.
	restartIntent *string
	upgradeWork   *controller.Mutex[*core.UpgradeWork]
	phase         lifecyclePhase
	operationID   string
	// The one owner of whether this operation may still be cancelled.
	control               LifecycleControl
	kind                  lifecycleKind
	startedAtEpochSeconds uint64
	activeStages          map[core.ProvisionStage]struct {
		V0 int
		V1 uint64
	}
	progress lifecycleProgress
	// The workspace a resume is claiming before its durable record changes.
	// Workspace deletion consults this so it cannot race the claim.
	resumeWorkspaceID *string
	resumeDestination *struct {
		V0 string
		V1 string
	}
	notice     *string
	requestKey *string
	moveGuard  *sessionruntime.MoveMutationGuard
	result     lifecycleWatch
	acceptance lifecycleAcceptance
}

type lifecyclePhase interface{ isLifecyclePhase() }

type lifecyclePhaseExecuting struct{}

type lifecyclePhaseRetiringContainer struct{}

type lifecyclePhaseCompletingRestart struct{}

type lifecyclePhaseCancellingRestart struct{}

type lifecyclePhaseMovingDestination struct{}

type lifecyclePhaseCancelling struct{}

type lifecyclePhaseCancellingMoveDestination struct{}

type lifecyclePhaseCompleted struct {
	value lifecycleResult
}

func (lifecyclePhaseExecuting) isLifecyclePhase()                 {}
func (lifecyclePhaseRetiringContainer) isLifecyclePhase()         {}
func (lifecyclePhaseCompletingRestart) isLifecyclePhase()         {}
func (lifecyclePhaseCancellingRestart) isLifecyclePhase()         {}
func (lifecyclePhaseMovingDestination) isLifecyclePhase()         {}
func (lifecyclePhaseCancelling) isLifecyclePhase()                {}
func (lifecyclePhaseCancellingMoveDestination) isLifecyclePhase() {}
func (lifecyclePhaseCompleted) isLifecyclePhase()                 {}

func (a *activeLifecycle) isRunning() bool {
	panic("unported: mj-daemon/src/daemon.rs ActiveLifecycle::is_running")
}

func (a *activeLifecycle) isJoinable() bool {
	panic("unported: mj-daemon/src/daemon.rs ActiveLifecycle::is_joinable")
}

func (a *activeLifecycle) checkRequest(sessionID string, kind lifecycleKind, key *string, workspace *string, childClose bool) error {
	panic("unported: mj-daemon/src/daemon.rs ActiveLifecycle::check_request")
}

// The stages this operation is in, oldest stage first.
func (a *activeLifecycle) stageLabels() []string {
	panic("unported: mj-daemon/src/daemon.rs ActiveLifecycle::stage_labels")
}

func (a *activeLifecycle) pendingUpgradeFailed() bool {
	panic("unported: mj-daemon/src/daemon.rs ActiveLifecycle::pending_upgrade_failed")
}

func (a *activeLifecycle) isVisible() bool {
	panic("unported: mj-daemon/src/daemon.rs ActiveLifecycle::is_visible")
}

func (a *activeLifecycle) requestCancel(sessionID string, cause string) bool {
	panic("unported: mj-daemon/src/daemon.rs ActiveLifecycle::request_cancel")
}

func (a *activeLifecycle) cancelWith(cancel func(*LifecycleControl) bool) bool {
	panic("unported: mj-daemon/src/daemon.rs ActiveLifecycle::cancel_with")
}

func (a *activeLifecycle) isCancellable() bool {
	panic("unported: mj-daemon/src/daemon.rs ActiveLifecycle::is_cancellable")
}

// Whether a person may cancel this operation now. The dashboard offers a
// cancel, and a person's cancel is accepted, only when this holds.
//
// Besides the operation's own control, a failed startup's cleanup keeps
// a person from cancelling whatever operation runs it: create, resume and
// unpark move their record to `StartupCleanup` in code that does not hold
// the control, and that cleanup ignores cancellation anyway.
func (a *activeLifecycle) cancellableByPerson(durable *core.SessionState) bool {
	panic("unported: mj-daemon/src/daemon.rs ActiveLifecycle::cancellable_by_person")
}

func (a *activeLifecycle) personMayCancelKind(durable *core.SessionState) bool {
	panic("unported: mj-daemon/src/daemon.rs ActiveLifecycle::person_may_cancel_kind")
}

// Whether a person's cancel of this restart ends it by releasing its
// durable intent. A shutdown that interrupted the rollback leaves the
// intent, and the image pin it holds, to the next daemon.
func (a *activeLifecycle) cancelledRestartReleasesIntent() bool {
	panic("unported: mj-daemon/src/daemon.rs ActiveLifecycle::cancelled_restart_releases_intent")
}

// Stop this operation for daemon shutdown. An operation that can still be
// cancelled is cancelled. One a person already cancelled has its cleanup
// stopped. A committed one is interrupted, because the
// next daemon finishes it from its record, except a committed create,
// which is a moment from `Running` and finishes. An uncommitted create
// is stopped without rolling back (see `stopped_for_shutdown`): its
// create intent makes the next daemon finish it.
func (a *activeLifecycle) interruptForShutdown() bool {
	panic("unported: mj-daemon/src/daemon.rs ActiveLifecycle::interrupt_for_shutdown")
}

type daemonLifecycleResult interface{ isDaemonLifecycleResult() }

type daemonLifecycleResultDone struct{}

type daemonLifecycleResultDeferredCleanup struct{}

type daemonLifecycleResultMove struct {
	value core.MoveOutcome
}

type daemonLifecycleResultPark struct {
	value controller.ParkOutcome
}

func (daemonLifecycleResultDone) isDaemonLifecycleResult()            {}
func (daemonLifecycleResultDeferredCleanup) isDaemonLifecycleResult() {}
func (daemonLifecycleResultMove) isDaemonLifecycleResult()            {}
func (daemonLifecycleResultPark) isDaemonLifecycleResult()            {}

// How one lifecycle operation ended when it failed.
//
// The result is broadcast to every waiter, which is why it cannot simply be
// the `anyhow::Error`: that is not clonable. Keeping the refusal beside the
// text is what lets a reason written for the caller survive the crossing; a
// failure rebuilt from a string alone would arrive as an internal fault.
type lifecycleFailure struct {
	detail  string
	refusal *core.Refusal
	reason  *sessiontypes.LifecycleFailureReason
}

// One lifecycle operation's outcome, and the channel every waiter reads it
// from. `None` means the operation is still running.
type lifecycleResult = sessionruntime.Result[daemonLifecycleResult]

type lifecycleWatch = *sessionruntime.WatchReceiver[*lifecycleResult]

type lifecycleAcceptance = *sessionruntime.WatchReceiver[*sessionruntime.Result[struct{}]]

type startedLifecycle struct {
	receipt    client.LifecycleReceipt
	result     lifecycleWatch
	acceptance lifecycleAcceptance
	// Cloned destroy hold for synchronous callers that must keep handoff
	// admission through writing their final acknowledgement.
	destroyAdmission *core.UpgradeWork
}

// Rust: `LifecycleFailure::of`.
func lifecycleFailureOf(errorArg error) lifecycleFailure {
	panic("unported: mj-daemon/src/daemon.rs LifecycleFailure::of")
}

// A failure with no reason written for a caller, such as a task that died
// before the operation could say anything about itself.
// Rust: `LifecycleFailure::internal`.
func lifecycleFailureInternal(detail string) lifecycleFailure {
	panic("unported: mj-daemon/src/daemon.rs LifecycleFailure::internal")
}

// Rebuild the error a waiter sees, with the refusal still attached.
func (l *lifecycleFailure) intoError() error {
	panic("unported: mj-daemon/src/daemon.rs LifecycleFailure::into_error")
}

func (l *lifecycleFailure) publicMessage(prefix string, reference string) string {
	panic("unported: mj-daemon/src/daemon.rs LifecycleFailure::public_message")
}

// Rust: `Display::fmt`.
func (l *lifecycleFailure) String() string {
	panic("unported: mj-daemon/src/daemon.rs LifecycleFailure::fmt")
}

// Rust: `From::from` for `RuntimeLifecycleKind`.
func fromRuntimeLifecycleKindFrom(kind lifecycleKind) client.RuntimeLifecycleKind {
	panic("unported: mj-daemon/src/daemon.rs RuntimeLifecycleKind::from")
}
