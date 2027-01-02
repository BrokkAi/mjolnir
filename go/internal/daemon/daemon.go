// Port of mj-daemon/src/daemon.rs.

// Persistent per-user controller daemon and its authenticated local protocol.

package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"weak"

	"github.com/BrokkAi/mjolnir/go/internal/accounts"
	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/history"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/mjimport"
	"github.com/BrokkAi/mjolnir/go/internal/reviewhost"
	"github.com/BrokkAi/mjolnir/go/internal/server"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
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
// commands fail as cancelled (#1218). Daemon shutdown ([`Self::interrupt`]),
// confirmed EC2 host loss ([`Self::interruptForDeadHost`]) and a destroy that
// takes over a durable cleanup ([`Self::interruptForDestroy`]) are the
// exceptions. After shutdown or such a destroy the work leaves its durable
// record to that next owner without saving an outcome; only
// [`Self::cancelledForShutdown`] decides that a replacement daemon builds a
// create again.
//
// Rust derives: Clone, Default
type LifecycleControl struct {
	state            *atomic.Uint32
	hostLost         *atomic.Bool
	Cancelled        *atomic.Bool
	cancelCauseField *async.Mutex[*string]
	// Cancelled once, and never reset, when daemon shutdown stops the
	// operation, whether or not a person already cancelled it. It is
	// independent of `state`, which keeps deciding commit versus cancel, so a
	// shutdown after a person's cancel interrupts the cancel's cleanup
	// without reopening the commit.
	shutdown context.Context
	// shutdownCancel is the cancel function of `shutdown`; Rust's
	// CancellationToken is both at once.
	shutdownCancel context.CancelFunc
	// Stops the operation's commands, its shutdown-only ones included. It
	// is a child of `shutdown`, and only [`Self::interruptForDestroy`] ends
	// it alone.
	commandStop  context.Context
	stopCommands context.CancelFunc
}

// NewLifecycleControl is `LifecycleControl::default()`: open, not cancelled,
// with its own shutdown token. A zero LifecycleControl is not usable; copies
// of one made here share its state, as Rust's Clone does.
func NewLifecycleControl() LifecycleControl {
	shutdown, cancel := context.WithCancel(context.Background())
	commandStop, stopCommands := context.WithCancel(shutdown)
	return LifecycleControl{
		state:            new(atomic.Uint32),
		hostLost:         new(atomic.Bool),
		Cancelled:        new(atomic.Bool),
		cancelCauseField: async.NewMutex[*string](nil),
		shutdown:         shutdown,
		shutdownCancel:   cancel,
		commandStop:      commandStop,
		stopCommands:     stopCommands,
	}
}

const lifecycleOpen uint8 = 0

const lifecycleCancelled uint8 = 1

const lifecycleCommitted uint8 = 2

// Cancelled because the daemon is stopping, not by a person or a close.
const lifecycleCancelledForShutdown uint8 = 3

const lifecycleCancelledForFailure uint8 = 4

// A confirmed host loss stops commands without changing commit admission
// or transferring cleanup to a replacement daemon.
func (l *LifecycleControl) interruptForDeadHost(cause string) bool {
	causeSlot := l.cancelCauseField.Lock()
	defer l.cancelCauseField.Unlock()
	if l.hostLost == nil || !l.hostLost.CompareAndSwap(false, true) {
		return false
	}
	if *causeSlot == nil {
		*causeSlot = &cause
	}
	l.Cancelled.Store(true)
	return true
}

func (l *LifecycleControl) interruptedForDeadHost() bool {
	return l.hostLost != nil && l.hostLost.Load()
}

func (l *LifecycleControl) RequestCancel(cause string) bool {
	return l.cancelAs(lifecycleCancelled, cause)
}

func (l *LifecycleControl) RequestCancelForFailure(cause string) bool {
	return l.cancelAs(lifecycleCancelledForFailure, cause)
}

func (l *LifecycleControl) cancelledForFailure() bool {
	_, forFailure, _ := l.cancelState()
	return forFailure
}

// cancelState answers from one read whether a cancel was accepted and
// whether a failure asked for it, so a reader never combines two states.
func (l *LifecycleControl) cancelState() (accepted bool, forFailure bool, shutdown bool) {
	switch uint8(l.state.Load()) {
	case lifecycleCancelled:
		return true, false, false
	case lifecycleCancelledForShutdown:
		return true, false, true
	case lifecycleCancelledForFailure:
		return true, true, false
	default:
		return false, false, false
	}
}

// cancelledForShutdown is whether daemon shutdown, rather than a person or a
// failure, is what cancelled the operation. Only then does the next daemon
// start the operation again. [`Self::StoppedForShutdown`] is also true when
// shutdown merely stopped the cleanup of an operation that had already ended.
func (l *LifecycleControl) cancelledForShutdown() bool {
	_, _, shutdown := l.cancelState()
	return shutdown
}

func (l *LifecycleControl) cancelForShutdown() bool {
	return l.cancelAs(lifecycleCancelledForShutdown, "server shutdown")
}

// The state is written before the flag the executor reads, so an
// operation that sees its cancel also sees which cancel it was.
func (l *LifecycleControl) cancelAs(cancelled uint8, cause string) bool {
	causeSlot := l.cancelCauseField.Lock()
	defer l.cancelCauseField.Unlock()
	accepted := l.state.CompareAndSwap(uint32(lifecycleOpen), uint32(cancelled))
	if accepted {
		recorded := cause
		*causeSlot = &recorded
		// Shutdown is published before the flag the executor reads, so an
		// operation that sees `cancelled` for a shutdown cancel also sees
		// `stopped_for_shutdown()` and never takes it for a person's cancel.
		if cancelled == lifecycleCancelledForShutdown {
			l.shutdownCancel()
		}
		l.Cancelled.Store(true)
	}
	return accepted
}

// Completes once shutdown has stopped the operation.
func (l *LifecycleControl) shutdownStopped(ctx context.Context) {
	select {
	case <-l.shutdown.Done():
	case <-ctx.Done():
	}
}

// The operation's executor. Its commands stop for a person's cancel, for
// shutdown, and for a destroy that takes over a durable cleanup; its
// shutdown-only view ignores a person's cancel.
func (l *LifecycleControl) executor() core.CancellableProcessExecutor {
	return core.NewCancellableProcessExecutor(l.Cancelled).WithShutdownCancellation(l.commandStop)
}

// Commit the operation, unless a cancel was accepted first. Only the
// first commit is granted.
func (l *LifecycleControl) GrantCommit() bool {
	return l.state.CompareAndSwap(uint32(lifecycleOpen), uint32(lifecycleCommitted))
}

func (l *LifecycleControl) isCancellable() bool {
	return l.state.Load() == uint32(lifecycleOpen)
}

func (l *LifecycleControl) isCommitted() bool {
	return l.state.Load() == uint32(lifecycleCommitted)
}

func (l *LifecycleControl) cancelAccepted() bool {
	accepted, _, _ := l.cancelState()
	return accepted
}

func (l *LifecycleControl) cancelCause() (string, bool) {
	cause := l.cancelCauseField.Lock()
	defer l.cancelCauseField.Unlock()
	if *cause == nil {
		return "", false
	}
	return **cause, true
}

// Stop the operation's commands because the daemon is exiting, whether
// or not it committed. This is not a cancel: the operation fails where it
// is, and the next daemon finishes it from its durable record.
func (l *LifecycleControl) interrupt() {
	// Shutdown first: see `cancel_as`.
	l.shutdownCancel()
	l.Cancelled.Store(true)
}

// Stop the cleanup of an operation a person already cancelled, because
// the daemon is exiting. The commit decision stays as the cancel left it;
// the person's cancel already set the flag the executor reads.
func (l *LifecycleControl) interruptCancelledCleanup() {
	l.shutdownCancel()
}

// Stop the operation's commands for a destroy that takes over its session.
// Like [`Self::interrupt`] it leaves the commit decision alone, but it is not
// shutdown: nothing hands the operation to a replacement daemon.
func (l *LifecycleControl) interruptForDestroy() {
	l.stopCommands()
	l.Cancelled.Store(true)
}

// Whether shutdown or a destroy stopped the operation's commands.
func (l *LifecycleControl) commandsInterrupted() bool {
	return l.commandStop.Err() != nil
}

// Whether daemon shutdown is what stopped the operation's commands, so a
// failure can say so instead of only that an operation was cancelled
// (#1321). A destroy's interruption is not shutdown.
func (l *LifecycleControl) StoppedForShutdown() bool {
	return l.shutdown.Err() != nil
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
	snapshot core.SharedSnapshot[wiretypes.QuotaSnapshot]
	// Active `(cache_identity, refreshed_at_epoch_seconds)` per profile for
	// the published reports so stale or relinked forecasts are never paired
	// with a different quota reading.
	reportStamps map[string]struct {
		V0 string
		V1 uint64
	}
	refresh *async.Unbounded[quotaRefreshIntent]
	// refreshReceipts holds each refresh of all quota the daemon took in
	// under a request ID, with what it answered, and probesTaken each
	// profile probe taken in under one. A client repeats a request under its
	// ID when it cannot tell whether the request arrived, and several
	// clients can interleave their requests, so every ID is kept for the
	// daemon's life: a repeat is ignored, also after its cycle has ended
	// (requestQuotaRefresh). Only a person's press carries an ID, so these
	// grow by one entry per press and start empty with each daemon.
	refreshReceipts map[string]client.QuotaRefreshReceipt
	probesTaken     map[quotaProbeKey]struct{}
}

// quotaProbeKey is one profile's probe under one request ID.
type quotaProbeKey struct {
	profileID string
	requestID string
}

//sumtype:decl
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
// schedule, even with a fresh report. Only names travel: the source scan
// builds every request the poller checks.
type quotaRefreshIntentProbeProfiles struct {
	profileIDs []string
	forced     bool
}

func (quotaRefreshIntentForce) isQuotaRefreshIntent()            {}
func (quotaRefreshIntentReconcileSources) isQuotaRefreshIntent() {}
func (quotaRefreshIntentProbeOnFault) isQuotaRefreshIntent()     {}
func (quotaRefreshIntentProbeProfiles) isQuotaRefreshIntent()    {}

type surfaceNotice struct {
	creation   bool
	notice     wiretypes.RuntimeNotice
	publicText *string
	// publicWords is publicText in pieces, when it was made in pieces.
	publicWords *l10n.Message
}

type RuntimeState struct {
	decisionArtifactsWake chan struct{}
	shutdown              context.Context
	activity              activityOwner
	// activityFlush and workComplete each admit one writer at a time: the
	// tracker, or a park that needs a session's facts stored (settlePublishedSession).
	activityFlush sync.Mutex
	workComplete  sync.Mutex
	// workCompleteCache is what the last work-complete pass saw, so the next
	// revisits only what changed. Guarded by workComplete.
	workCompleteCache workCompleteReconcile
	decisionLogMu     sync.Mutex
	decisionLog       *core.DecisionLog

	ec2Replacement             atomic.Pointer[ec2ReplacementService]
	forceDestroyPreemptTimeout time.Duration
	startupRetryBackoff        time.Duration
	mailboxWake                mailboxReconcileWake
	launchID                   *string
	attachmentsField           async.Mutex[map[string]attachment]
	phoneStatusField           async.Mutex[client.WebViewerStatus]
	WebViewer                  *ViewerControl
	apiCredential              async.OnceLock[string]
	everAttached               atomic.Bool
	revisions                  runtimeRevisions
	sessionManager             sessionruntime.SessionManagerControl
	// Shared with the role-assignment sync task, which invalidates the
	// owner's last persisted snapshot when a write fails.
	ownerField   *async.Mutex[runtimeStateOwner]
	roleSyncTask async.Mutex[*core.JoinHandle[struct{}]]
	// Rebuilt by the delegation service when the API server starts; weak so
	// the backend's ExportRuntime reference does not form an Arc cycle.
	reportBackend  async.Mutex[*ApiBackend]
	rejectedLogins *sessionruntime.DeliveryRegistry
	// loginMoves is how a failover prepares and starts its Move; the zero
	// value is the daemon's own.
	loginMoves loginRecoveryMoves
	// loginEvidence changes whenever a fact an expired-login failover reads
	// may have: the rejected logins or a quota publication.
	loginEvidence atomic.Uint64
	// loginBlockedFeed carries the failover owner's blocked sessions of each
	// profile to the quota policy, which writes them into the publications.
	loginBlockedFeed      *async.Unbounded[loginBlockedUpdate]
	credentialTargets     *async.WatchCell[[]core.CredentialSyncTarget]
	feed                  async.Mutex[runtimeHistory]
	browser               async.Mutex[browserState]
	availabilityField     async.Mutex[availability]
	availabilityRequested *async.Notify
	recentLaunch          *async.WatchSender[*core.RecentLaunch]
	recentLaunchUpdate    async.Mutex[struct{}]
	committed             *async.WatchCell[store.CommittedPublication]
	// Automatic recovery attempts for fenced in-place Moves, keyed by
	// session. See `maybe_recover_fenced_in_place_move`.
	fencedMoveRecovery async.Mutex[map[string]fencedMoveRecoveryState]
	moveRetries        async.Mutex[map[string]moveRetryState]
	loginTerminals     async.Mutex[map[string]loginInput]
	// noticeDeliveries holds the one notice delivery owner of each session
	// (daemon_notices.go).
	noticeDeliveries async.Mutex[map[string]*noticeDeliveryRun]
	// sessionTerminals is the input connections of the session terminals
	// viewers are attached to (daemon_session_terminal.go).
	sessionTerminals async.Mutex[map[string]*sessionTerminalLink]
	// The local speech engine installation dictation may be waiting on.
	speech speechInstaller
	// Resume ownership can precede its durable workspace assignment.
	workspaceResumeAdmission async.Mutex[map[string]*async.RwLock[struct{}]]
	// Work waiting for one session's harness to become ready: the prompts a
	// person typed while it started, and the hand-off a restored session
	// carries. One ordered queue per session, each drained by one task.
	startupPrompts async.Mutex[startupQueues]
	startupEnqueue async.Mutex[struct{}]
	// Orders worker admission against Move source sealing, independently per session.
	startupDeliveryGates async.Mutex[map[string]weak.Pointer[async.Mutex[struct{}]]]
	// Per-target cancel admission: deduplicates concurrent and stale-projection
	// interrupts targeting the same observed worker turn without letting
	// delayed snapshots overwrite newer turns.
	interruptAdmissions async.Mutex[map[string][]interruptAdmissionEntry]
	controllerLoader    func() (controller.Controller, error)
	configMutation      async.Mutex[inactivity]
	inactivityChanged   *async.Notify
	projectsField       *mjimport.Catalog
	profileCatalog      sharedProfileCatalog
	sessionGateField    *core.RecoveryGate
	// Per-workspace-owner gate serializing borrower sub-agent registration
	// against checkout-mutating blocker remediation. Weak references reclaim
	// entries automatically once no caller holds the gate.
	borrowerRegistrationGates async.Mutex[map[string]weak.Pointer[async.RwLock[struct{}]]]
	// Detached Windows create-recovery tasks started at daemon startup.
	startupCreateRecovery sync.WaitGroup
	workerUpgradeObserver *WorkerUpgradeObserver
	// Recent background notices, newest last, with the id of the next one.
	// Bounded: a surface that never attaches must not make this grow.
	notices      async.Mutex[[]surfaceNotice]
	nextNoticeID atomic.Uint64
	// Unlike notices this warning stays until the disk inventory clears it.
	stagingWarning atomic.Pointer[l10n.Message]
	// What startup found wrong before any client could attach
	// (warnAtStartup). A notice pushed then would be passed over by every
	// surface, which starts after the notices already published.
	startupDiagnostics async.Mutex[[]l10n.Message]
	// Dashboard requests made on the person's behalf (`mj ui`).
	uiRequests async.Mutex[uiRequestBoard]
	// What the quota poller last published, and how to wake it. The poller
	// is the only process that asks a provider for quota; everything else
	// reads this.
	quota async.Mutex[quotaBoard]
	// The one capacity poller and what it shares; set once the daemon
	// starts it.
	capacity async.OnceLock[capacityFeed]
	// Serializes a new container reservation with the durable creation of the
	// provisioning session that represents it.
	containerAdmission async.Mutex[struct{}]
	// Deferred edits can land during replacement planning (#3097), but
	// cannot race an engine update between validation and publication.
	containerSettingsSaves sync.Map // session ID -> struct{}
	// What `[review]` last said, republished by the target refresher.
	reviewConfig *async.Mutex[core.ReviewConfig]
	// Turn review runs here, in the process that owns every session, so a
	// review happens whether the terminal, the phone, or nobody is attached.
	reviewHost      reviewhost.TurnReviewHost
	reviewerRuntime sharedReviewerRuntime
	// Publishes checkpointed sessions into the user's SessionWiki index.
	wiki history.WikiIndexer
	// Power-ranking table. Loaded from disk or the compiled baseline without
	// waiting on the network; a background task refreshes it.
	powerRanking *accounts.PowerRankingStore
	// Trailing-60m quota velocity, durable placement reservations, and local
	// category burn observations.
	quotaTelemetry       *accounts.QuotaTelemetryStore
	preferredProfileLock async.Mutex[struct{}]
	// Wakes the quota telemetry task when role-assignment config changes, so
	// refresh-time protection is recomputed without waiting for the poll.
	quotaReserveRefresh *async.Notify
	// machineGained is the owner's signal that the configuration gained a
	// machine (runtimeStateOwner.machineGained).
	machineGained     *async.Notify
	ec2ImdsReconcile  *async.Notify
	keepS3CleanupWake *async.Notify
}

// One monotonic cursor shared by daemon snapshots and their wake-up feed.
//
// Allocations can come from independent UI and daemon tasks. Publishing an
// older allocation after a newer one must not move the watch channel
// backwards, so publication compares against the last visible cursor.
type runtimeRevisions struct {
	allocated *atomic.Uint64
	published *async.WatchSender[uint64]
}

// Rust: `RuntimeRevisions::new`.
func newRuntimeRevisions(initial uint64) runtimeRevisions {
	published, initialReceiver := async.NewWatch(initial)
	// Rust drops the first receiver; subscribers come from `subscribe`.
	initialReceiver.Close()
	allocated := new(atomic.Uint64)
	allocated.Store(initial)
	return runtimeRevisions{allocated: allocated, published: published}
}

func (r *runtimeRevisions) allocate() uint64 {
	return r.allocated.Add(1)
}

func (r *runtimeRevisions) publish() uint64 {
	revision := r.allocate()
	r.publishAllocated(revision)
	return revision
}

func (r *runtimeRevisions) publishAllocated(revision uint64) {
	r.published.SendIfModified(func(visible *uint64) bool {
		if revision > *visible {
			*visible = revision
			return true
		}
		return false
	})
}

func (r *runtimeRevisions) subscribe() *async.WatchReceiver[uint64] {
	return r.published.Subscribe()
}

func (r *runtimeRevisions) current() uint64 {
	return r.allocated.Load()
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
	// An idle session is having its worker stopped, keeping everything else: a
	// sub-agent whose turn ended and whose parent was told (#1161), or a
	// top-level session that nobody uses.
	lifecycleKindPark
	// The environment of an interrupted EC2 Spot host is being fenced off.
	// Only reserveFenceGroup makes one, already committed and without an
	// admission. Clients see the same wire kind and words as for a park.
	lifecycleKindFence
	// A parked session's worker is being started again, for a sub-agent's
	// parent or for any input to a top-level session.
	lifecycleKindUnpark
	lifecycleKindCleanup
	lifecycleKindStartupCleanup
)

// failureKind is the kind of failure this operation records on its session
// when it does not finish, or empty for an operation that records none.
func (l lifecycleKind) failureKind() core.SessionFailureKind {
	switch l {
	case lifecycleKindRestart:
		return core.SessionFailureRestart
	case lifecycleKindSuspend:
		return core.SessionFailureClose
	case lifecycleKindMove:
		return core.SessionFailureMove
	case lifecycleKindUpgradeContainer:
		return core.SessionFailureContainerUpgrade
	case lifecycleKindForceDestroy, lifecycleKindDestroyStopped:
		return core.SessionFailureDestruction
	default:
		return ""
	}
}

// failurePrefixWords names this operation at the start of the sentence
// published when it does not finish.
func (l lifecycleKind) failurePrefixWords() l10n.Message {
	if kind := l.failureKind(); kind != "" {
		return kind.PrefixWords()
	}
	return l10n.Msg("%s failed", l.label())
}

func (l lifecycleKind) failurePrefix() string { return l.failurePrefixWords().English() }

// Whether this operation is a destroy's teardown of the session, which a
// second destroy of the same session waits for instead of cancelling.
func (l lifecycleKind) isTeardown() bool {
	switch l {
	case lifecycleKindForceDestroy, lifecycleKindDestroyStopped, lifecycleKindArchiveStopped, lifecycleKindStopSubagent:
		return true
	default:
		return false
	}
}

// Whether only the operation that started this one may cancel it, never a
// person directly. A sub-agent's stop belongs to its parent's suspend,
// which is what a person cancels. A park and an unpark belong to the
// parent's sub-agent tools: a person ends either by closing the child,
// whose close cancels or waits for them.
func (l lifecycleKind) cancelledOnlyByItsOwner() bool {
	switch l {
	case lifecycleKindStopSubagent, lifecycleKindPark, lifecycleKindFence, lifecycleKindUnpark:
		return true
	default:
		return false
	}
}

// What a refusal calls this operation, so a person told that a session is
// busy learns which operation is holding it (#1010).
func (l lifecycleKind) labelText() l10n.Text {
	switch l {
	case lifecycleKindCreate:
		return "create"
	case lifecycleKindResume:
		return "resume"
	case lifecycleKindRestart:
		return "restart"
	case lifecycleKindUpgradeContainer:
		return "container upgrade"
	case lifecycleKindMove:
		return "move"
	case lifecycleKindDestroyStopped:
		return "destroy"
	case lifecycleKindArchiveStopped:
		return "archive"
	case lifecycleKindForceDestroy:
		return "force destroy"
	case lifecycleKindSuspend, lifecycleKindStopSubagent:
		return "stop"
	case lifecycleKindPark, lifecycleKindFence:
		return "park"
	case lifecycleKindUnpark:
		return "restart"
	case lifecycleKindCleanup:
		return "cleanup"
	case lifecycleKindStartupCleanup:
		return "failed startup cleanup"
	}
	panic("unreachable lifecycle kind")
}

func (l lifecycleKind) label() string { return string(l.labelText()) }

// logLabel names this operation in the log. A person reads a wake as a
// restart, but the log must not: a failed wake once sent the search for a panic
// into Restart's code (#2417).
func (l lifecycleKind) logLabel() string {
	if l == lifecycleKindSuspend {
		return "suspend"
	}
	if l == lifecycleKindUnpark {
		return "wake"
	}
	return l.label()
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
	switch kind {
	case lifecycleKindSuspend:
		return state != nil && *state == core.SessionStateDestroying
	case lifecycleKindPark, lifecycleKindFence:
		return false
	case lifecycleKindUnpark:
		return state != nil && *state == core.SessionStateParked
	case lifecycleKindMove, lifecycleKindRestart, lifecycleKindUpgradeContainer:
		if state == nil {
			return true
		}
		switch *state {
		case core.SessionStateRunning, core.SessionStateDisconnected, core.SessionStateCheckpointing, core.SessionStateClosing:
			return false
		default:
			return true
		}
	default:
		return true
	}
}

// Whether an operation admitted on a record in this durable state starts
// committed, so that nothing can cancel it ([`LifecycleControl`]). The rule is
// `move_machine::lifecycle_starts_committed`, which `admit` and the models use.
func lifecycleStartsCommitted(kind lifecycleKind, state *core.SessionState) bool {
	var commitKind core.CommitKind
	switch kind {
	case lifecycleKindPark:
		commitKind = core.CommitKindPark
	case lifecycleKindCleanup:
		commitKind = core.CommitKindCleanup
	case lifecycleKindStartupCleanup:
		commitKind = core.CommitKindStartupCleanup
	case lifecycleKindSuspend:
		commitKind = core.CommitKindSuspend
	case lifecycleKindRestart:
		commitKind = core.CommitKindRestart
	case lifecycleKindUpgradeContainer:
		commitKind = core.CommitKindUpgradeContainer
	default:
		commitKind = core.CommitKindOther
	}
	return core.LifecycleStartsCommitted(commitKind, state != nil && *state == core.SessionStateDestroying)
}

// The durable state of one record as the locked controller holds it.
func durableSessionState(controllerArg *controller.Controller, sessionID string) (core.SessionState, bool) {
	session, ok := controllerArg.State.Sessions.Get(sessionID)
	if !ok {
		return "", false
	}
	return session.State, true
}

// startupQueues is every running startup queue. Each one runs under stop, so
// firing it ends them all, and once it has fired no queue registers again:
// their rows stay in SQLite for the next daemon.
type startupQueues struct {
	running map[string]startupQueue
	stop    context.Context
	stopAll context.CancelFunc
}

// One supervised drain per session. Pending payloads stay in SQLite.
type startupQueue struct {
	identity *arcIdentity
	// cancel ends the drain; cancelCtx is the context the drain runs under.
	cancelCtx context.Context
	cancel    context.CancelFunc
	// task's result is the worker's answer that the drain had not saved
	// when it ended (runStartupQueue).
	task *core.JoinHandle[*store.StartupAnswer]
}

type lifecycleProgress struct {
	lastStageChange      time.Time
	nextStream           uint64
	streams              map[uint64]activeStream
	stallProgressChanged *async.Notify
}

type activeStream struct {
	purpose  string
	lastByte time.Time
}

// Rust: `LifecycleProgress::new`.
func newLifecycleProgress() lifecycleProgress {
	return lifecycleProgress{
		lastStageChange:      time.Now(),
		nextStream:           0,
		streams:              map[uint64]activeStream{},
		stallProgressChanged: nil,
	}
}

type activeLifecycle struct {
	idleAutoSuspend bool
	permanentClose  bool
	closeHold       *core.CloseKindGuard
	origin          core.LifecycleOrigin
	moveOperationID *string
	// Shared by Cancel acknowledgement and completion while this lifecycle
	// still owns the session. A later Suspend can reuse the same target.
	recordSuspendCancel func() error
	// Durable intent bound by Restart admission; cleanup names this exact owner.
	restartIntent *string
	// Published by the store writer before testing cancellation. The
	// writer cannot acquire the owner lock, which can span store writes.
	resumeIntent atomic.Pointer[string]
	// The bound intent is a legacy Restart fallback that a final refusal
	// ended. Completion retires it once the refusal is saved.
	retireRefusedRestart bool
	upgradeWork          *async.Mutex[*core.UpgradeWork]
	phase                lifecyclePhase
	operationID          string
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
	resumeDestination *[2]string
	notice            *l10n.Message
	requestKey        *string
	upgradeRetryKey   *string
	moveGuard         *sessionruntime.MoveMutationGuard
	result            lifecycleWatch
	acceptance        lifecycleAcceptance
	// wakeAccepted confirms an Unpark once its start is durable (acceptWake).
	wakeAccepted *async.WatchSender[*async.Result[struct{}]]
}

//sumtype:decl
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
	_, completed := a.phase.(lifecyclePhaseCompleted)
	return !completed
}

func (a *activeLifecycle) isJoinable() bool {
	return a.isRunning() && !a.control.cancelAccepted() && !a.idleAutoSuspend
}

func (a *activeLifecycle) checkRequest(sessionID string, kind lifecycleKind, key *string, workspace *string, childClose bool, permanentClose bool) error {
	sameRequest := optionalStringsEqual(a.requestKey, key) ||
		(a.upgradeRetryKey != nil && key != nil && *a.upgradeRetryKey == *key)
	sameWorkspace := workspace == nil || (a.resumeWorkspaceID != nil && *a.resumeWorkspaceID == *workspace)
	switch core.AdmitJoin(childClose, sameRequest, a.kind == kind, sameWorkspace, !permanentClose || a.permanentClose) {
	case core.JoinDecisionDifferentRequest:
		return fmt.Errorf("another lifecycle request with different selections is already running for session %s", sessionID)
	case core.JoinDecisionDifferentOperation:
		return fmt.Errorf("another lifecycle operation is already running for session %s", sessionID)
	case core.JoinDecisionDifferentWorkspace:
		return fmt.Errorf("session %s is already resuming into another workspace", sessionID)
	case core.JoinDecisionJoin:
	}
	return nil
}

// The stages this operation is in, oldest stage first.
func (a *activeLifecycle) stageLabels() []string {
	// A BTreeMap iterates by key, which is how Rust lists the stages.
	stages := make([]core.ProvisionStage, 0, len(a.activeStages))
	for stage := range a.activeStages {
		stages = append(stages, stage)
	}
	slices.SortFunc(stages, func(left, right core.ProvisionStage) int { return left.Compare(right) })
	labels := make([]string, 0, len(stages))
	for _, stage := range stages {
		labels = append(labels, stage.Label())
	}
	return labels
}

func (a *activeLifecycle) pendingUpgradeFailed() bool {
	if a.kind != lifecycleKindUpgradeContainer || a.restartIntent == nil || a.control.isCommitted() {
		return false
	}
	completed, ok := a.phase.(lifecyclePhaseCompleted)
	return ok && completed.value.Err != nil
}

func (a *activeLifecycle) isVisible() bool {
	if a.isRunning() || a.pendingUpgradeFailed() {
		return true
	}
	completed, ok := a.phase.(lifecyclePhaseCompleted)
	if !ok || completed.value.Err != nil {
		return false
	}
	_, deferred := completed.value.Value.(daemonLifecycleResultDeferredCleanup)
	return deferred
}

// Whether this operation starts again from its durable record: a handoff
// interrupts it instead of waiting, and a destroy may take it over.
func (l lifecycleKind) restartsFromDurableRecord() bool {
	return l == lifecycleKindCreate || l == lifecycleKindCleanup || l == lifecycleKindStartupCleanup
}

// Stop the commands of an operation a destroy has waited for, when all it
// still does is clean up from a durable record that the destroy's own
// teardown removes: failed-startup or deferred cleanup, or the rollback of a
// create whose cancel was accepted. Committed work is never interrupted.
func (a *activeLifecycle) interruptForDestroy(sessionID string) bool {
	if !a.isRunning() || !a.kind.restartsFromDurableRecord() ||
		(a.kind == lifecycleKindCreate && !a.control.cancelAccepted()) {
		return false
	}
	a.control.interruptForDestroy()
	slog.Info("lifecycle interrupted by destroy", "session_id", sessionID, "kind", a.kind.logLabel(), "reference", a.operationID)
	return true
}

func (a *activeLifecycle) interruptForDeadHost(sessionID, cause string) bool {
	if !a.isRunning() || !a.control.interruptForDeadHost(cause) {
		return false
	}
	slog.Info("lifecycle interrupted by dead host", "session_id", sessionID, "kind", a.kind.logLabel(), "reference", a.operationID, "cause", cause)
	return true
}

func (a *activeLifecycle) requestCancel(sessionID string, cause string) bool {
	return a.requestCancelWith(sessionID, cause, func(control *LifecycleControl) bool { return control.RequestCancel(cause) })
}

func (a *activeLifecycle) requestCancelWith(sessionID, cause string, cancel func(*LifecycleControl) bool) bool {
	accepted := a.cancelWith(cancel)
	if accepted {
		slog.Info("lifecycle cancellation accepted", "session_id", sessionID, "kind", a.kind.logLabel(), "reference", a.operationID, "cause", cause)
	}
	return accepted
}

func (a *activeLifecycle) cancelWith(cancel func(*LifecycleControl) bool) bool {
	_, executing := a.phase.(lifecyclePhaseExecuting)
	_, movingDestination := a.phase.(lifecyclePhaseMovingDestination)
	decision := core.AdmitCancellation(a.pendingUpgradeFailed(), executing, movingDestination)
	if decision == core.CancelDecisionRefuse {
		return false
	}
	accepted := cancel(&a.control)
	if accepted {
		switch decision {
		case core.CancelDecisionCancelDestination:
			a.phase = lifecyclePhaseCancellingMoveDestination{}
		default:
			a.phase = lifecyclePhaseCancelling{}
		}
	}
	return accepted
}

func (a *activeLifecycle) isCancellable() bool {
	_, executing := a.phase.(lifecyclePhaseExecuting)
	_, movingDestination := a.phase.(lifecyclePhaseMovingDestination)
	return (a.pendingUpgradeFailed() || executing || movingDestination) && a.control.isCancellable()
}

// Whether a person may cancel this operation now. The dashboard offers a
// cancel, and a person's cancel is accepted, only when this holds.
//
// Besides the operation's own control, a failed startup's cleanup keeps
// a person from cancelling the create that runs it: the create moves its
// record to `StartupCleanup` in code that does not hold the control, and that
// cleanup ignores a person's cancellation anyway.
func (a *activeLifecycle) cancellableByPerson(durable *core.SessionState) bool {
	return a.personMayCancelKind(durable) && a.isCancellable()
}

func (a *activeLifecycle) personMayCancelKind(durable *core.SessionState) bool {
	return !a.kind.cancelledOnlyByItsOwner() && (durable == nil || *durable != core.SessionStateStartupCleanup)
}

// Whether a person's cancel of this restart ends it by releasing its
// durable intent. A shutdown that interrupted the rollback leaves the
// intent, and the image pin it holds, to the next daemon.
func (a *activeLifecycle) cancelledRestartReleasesIntent() bool {
	_, cancellingRestart := a.phase.(lifecyclePhaseCancellingRestart)
	return cancellingRestart && !a.control.StoppedForShutdown()
}

// Stop this operation for daemon shutdown. An operation that can still be
// cancelled is cancelled. One a person already cancelled has its cleanup
// stopped. A committed one is interrupted, because the
// next daemon finishes it from its record, except a committed create,
// which is a moment from `Running` and finishes. An uncommitted create
// is stopped without rolling back (see [`LifecycleControl.cancelledForShutdown`]):
// its create intent makes the next daemon finish it.
func (a *activeLifecycle) interruptForShutdown() bool {
	if _, retiring := a.phase.(lifecyclePhaseRetiringContainer); a.kind == lifecycleKindUpgradeContainer && retiring {
		a.control.interrupt()
		return true
	}
	if a.cancelWith(func(control *LifecycleControl) bool { return control.cancelForShutdown() }) {
		return true
	}
	// A person's cancel already won, so the operation is rolling back,
	// whichever phase the canceller left it in (a phone action cancels
	// the control without changing the phase). Shutdown still stops that
	// cleanup's commands; the commit decision stays lost, so a cancelled
	// create is never built again: its record asks only for cleanup.
	if a.control.cancelAccepted() && a.isRunning() {
		a.control.interruptCancelledCleanup()
		return true
	}
	_, executing := a.phase.(lifecyclePhaseExecuting)
	_, movingDestination := a.phase.(lifecyclePhaseMovingDestination)
	interruptible := a.kind != lifecycleKindCreate && a.control.isCommitted() && (executing || movingDestination)
	if interruptible {
		a.control.interrupt()
	}
	return interruptible
}

//sumtype:decl
type daemonLifecycleResult interface{ isDaemonLifecycleResult() }

type daemonLifecycleResultDone struct {
	alreadyPermanentlyClosed bool
	idleSkipped              bool
	retryPreparation         bool
}

type daemonLifecycleResultDeferredCleanup struct{}

type daemonLifecycleResultMove struct {
	value core.MoveOutcome
	// Only a reported ERROR has a reference the viewer can look up.
	loggedReference string
	viewerRefusal   *core.Refusal
}

type daemonLifecycleResultPark struct {
	value core.ParkOutcome
	// refused is why a top-level session was left running.
	refused string
}

func (daemonLifecycleResultDone) isDaemonLifecycleResult()            {}
func (daemonLifecycleResultDeferredCleanup) isDaemonLifecycleResult() {}
func (daemonLifecycleResultMove) isDaemonLifecycleResult()            {}
func (daemonLifecycleResultPark) isDaemonLifecycleResult()            {}

// How one lifecycle operation ended when it failed.
//
// Waiters receive the public refusal and reason alongside the diagnostic.
// Keep the original error private to logging so telemetry can classify it.
type lifecycleFailure struct {
	raw                        error
	loggedReference            string
	viewerRefusal              *core.Refusal
	cancellationOnly           bool
	retryScheduled             bool
	replacementResumeHandedOff bool
	// wakeBootPending: a failed wake left its launched boot pending, for the
	// session actor to settle.
	wakeBootPending bool
	wakeRefused     bool
	// localStore: this daemon could not use its own store, which says nothing
	// about the session.
	localStore bool
	// noPendingSuspension: a suspend recovery found its close already
	// settled (errNoPendingSuspension under the refusal joined callers read).
	noPendingSuspension bool
	detail              string
	cause               string
	refusal             *core.Refusal
	reason              *sessiontypes.LifecycleFailureReason
}

// One lifecycle operation's outcome, and the channel every waiter reads it
// from. `None` means the operation is still running.
type lifecycleResult = async.Result[daemonLifecycleResult]

type lifecycleWatch = *async.WatchReceiver[*lifecycleResult]

type lifecycleAcceptance = *async.WatchReceiver[*async.Result[struct{}]]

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
	// Protocol errors can contain caller-provided IDs and other data. Only
	// the worker's fixed turn-control admission sentences are public.
	var relayRefusal *core.Refusal
	var rejected *sessionruntime.RelayRejected
	var submitRefusal sessionruntime.SubmitRefusalCode
	var message *string
	if errors.As(errorArg, &rejected) {
		text := rejected.Err.Message
		message = &text
	} else if errors.As(errorArg, &submitRefusal) {
		text := lifecycleRootCause(errorArg)
		message = &text
	}
	if message != nil && core.IsPublicRefusal(*message) {
		refusal := core.RefusalPrecondition(*message)
		relayRefusal = &refusal
	}
	_, wakeRefused := errors.AsType[controller.WakeRefusal](errorArg)
	failure := lifecycleFailure{
		raw:                        errorArg,
		wakeRefused:                wakeRefused,
		cause:                      core.FailureCause(errorArg),
		detail:                     strings.Join(core.ErrorChain(errorArg), ": "),
		cancellationOnly:           core.CancellationOnlyError(errorArg),
		retryScheduled:             errors.Is(errorArg, core.ErrRetryScheduled),
		replacementResumeHandedOff: errors.Is(errorArg, controller.ErrReplacementResumeHandedOff),
		wakeBootPending:            errors.Is(errorArg, controller.ErrWakeBootPending),
		localStore:                 store.IsLocalFailure(errorArg),
		noPendingSuspension:        errors.Is(errorArg, errNoPendingSuspension),
	}
	if refusal, ok := core.RefusalOf(errorArg); ok {
		failure.refusal = &refusal
	} else {
		failure.refusal = relayRefusal
	}
	var reason sessiontypes.LifecycleFailureReason
	if errors.As(errorArg, &reason) {
		failure.reason = &reason
	}
	return failure
}

// A failure with no reason written for a caller, such as a task that died
// before the operation could say anything about itself.
// Rust: `LifecycleFailure::internal`.
func lifecycleFailureInternal(detail string) lifecycleFailure {
	return lifecycleFailure{detail: detail}
}

// A lifecycle reported below ERROR can give the viewer guidance without
// changing the error other waiters see or replacing a more specific refusal.
func (l *lifecycleFailure) refuseViewer(refusal core.Refusal) {
	if l.refusal == nil {
		l.viewerRefusal = &refusal
	}
}

// Rebuild the error a waiter sees, with the refusal and reason still
// attached.
func (l *lifecycleFailure) intoError() error {
	if l.replacementResumeHandedOff {
		return controller.ErrReplacementResumeHandedOff
	}
	var rebuilt error = &rebuiltLifecycleFailure{
		detail: l.detail, cause: l.cause, refusal: l.refusal, reason: l.reason,
		noPendingSuspension: l.noPendingSuspension, raw: l.raw, loggedReference: l.loggedReference,
		viewerRefusal: l.viewerRefusal,
	}
	if l.localStore {
		rebuilt = &store.LocalFailure{Cause: rebuilt}
	}
	return rebuilt
}

// rebuiltLifecycleFailure reads as the detail alone. The detail already holds
// the text of every layer of the original error, the refusal and the reason
// included, so they are carried as values errors.As finds, not as causes whose
// text would be repeated after it (#3023).
type rebuiltLifecycleFailure struct {
	detail              string
	cause               string
	refusal             *core.Refusal
	reason              *sessiontypes.LifecycleFailureReason
	noPendingSuspension bool
	raw                 error
	loggedReference     string
	viewerRefusal       *core.Refusal
}

func (e *rebuiltLifecycleFailure) Error() string { return e.detail }

// Only the log attribute unwraps the original cause. Waiters already have
// the whole chain in detail.
type typedDetailError struct {
	detail string
	cause  error
}

func (e typedDetailError) Error() string { return e.detail }
func (e typedDetailError) Unwrap() error { return e.cause }

func (l *lifecycleFailure) logError() error {
	if l.raw == nil {
		return l
	}
	return typedDetailError{l.detail, l.raw}
}

func (e *rebuiltLifecycleFailure) logError() error {
	if e.raw == nil {
		return e
	}
	return typedDetailError{e.detail, e.raw}
}

func (e *rebuiltLifecycleFailure) FailureCause() string {
	if e.cause == "" {
		return e.detail
	}
	return e.cause
}

func (e *rebuiltLifecycleFailure) Is(target error) bool {
	if e.noPendingSuspension && target == errNoPendingSuspension {
		return true
	}
	return e.refusal != nil && errors.Is(*e.refusal, target)
}

func (e *rebuiltLifecycleFailure) As(target any) bool {
	if e.refusal != nil && errors.As(*e.refusal, target) {
		return true
	}
	if reason, ok := target.(*sessiontypes.LifecycleFailureReason); ok && e.reason != nil {
		*reason = *e.reason
		return true
	}
	return false
}

func (l *lifecycleFailure) publicMessage(prefix string, reference string) string {
	return server.LifecycleFailureMessage(prefix, l.refusal, l.reason, reference)
}

// publicWords is the published sentence in pieces; prefix names the
// operation.
func (l *lifecycleFailure) publicWords(prefix l10n.Message, reference string) l10n.Message {
	return server.LifecycleFailureWords(prefix, l.refusal, l.reason, reference)
}

// Error makes the failure the error a lifecycle result carries: `Err` of a
// [`lifecycleResult`] holds a `*lifecycleFailure`. The text is the detail,
// which is what Rust's Display shows.
func (l *lifecycleFailure) Error() string { return l.detail }

// lifecycleFailureOfResult is the failure a result's error carries.
func lifecycleFailureOfResult(result lifecycleResult) (*lifecycleFailure, bool) {
	var failure *lifecycleFailure
	if result.Err != nil && errors.As(result.Err, &failure) {
		return failure, true
	}
	return nil, false
}

// errorContext is anyhow's `error.context(value)`: the error reads as
// the context followed by the error it wraps (anyhow's `{:#}`), and the
// wrapped error stays on the chain. `value`, when set, is the context value
// itself, so errors.As finds it as `downcast_ref` does.
type errorContext struct {
	message string
	cause   error
	value   error
}

func (e *errorContext) Error() string { return e.message + ": " + e.cause.Error() }

func (e *errorContext) Unwrap() error { return e.cause }

func (e *errorContext) As(target any) bool {
	return e.value != nil && errors.As(e.value, target)
}

// lifecycleRootCause is anyhow's `root_cause().to_string()`: the innermost
// message of the chain.
func lifecycleRootCause(err error) string {
	chain := core.ErrorChain(err)
	return chain[len(chain)-1]
}

// Rust: `Display::fmt`.
func (l *lifecycleFailure) String() string {
	return l.detail
}

// Rust: `From::from` for `RuntimeLifecycleKind`.
func fromRuntimeLifecycleKindFrom(kind lifecycleKind) wiretypes.RuntimeLifecycleKind {
	switch kind {
	case lifecycleKindCreate:
		return wiretypes.RuntimeLifecycleKindCreate
	case lifecycleKindSuspend:
		return wiretypes.RuntimeLifecycleKindSuspend
	case lifecycleKindResume:
		return wiretypes.RuntimeLifecycleKindResume
	case lifecycleKindRestart, lifecycleKindUpgradeContainer:
		return wiretypes.RuntimeLifecycleKindResume
	case lifecycleKindMove:
		return wiretypes.RuntimeLifecycleKindMove
	case lifecycleKindDestroyStopped, lifecycleKindArchiveStopped:
		return wiretypes.RuntimeLifecycleKindDestroyStopped
	case lifecycleKindForceDestroy:
		return wiretypes.RuntimeLifecycleKindForceDestroy
	// A park is shown as the sub-agent stop it is, and an unpark as
	// the resume it is; neither needs a wire kind of its own. A fence stops
	// the workers of a lost host and is shown the same way.
	case lifecycleKindStopSubagent, lifecycleKindPark, lifecycleKindFence:
		return wiretypes.RuntimeLifecycleKindStopSubagent
	case lifecycleKindUnpark:
		return wiretypes.RuntimeLifecycleKindResume
	default:
		return wiretypes.RuntimeLifecycleKindCleanup
	}
}
