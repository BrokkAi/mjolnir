// Port of mj-session-runtime/src/session_manager/actor.rs.

package sessionruntime

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/BrokkAi/acp-go/schema"
	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

const deferredSubmitCapacity = 32

// pendingFinalSync is a final live sync the actor accepted and has not run.
type pendingFinalSync struct {
	wait         *finalWait
	ctx          context.Context
	trigger      string
	repositories *[]core.SyncRepository
	prior        *PriorGit
	validation   *publishValidation
	historyOnly  bool
	reply        *async.OneshotSender[async.Result[FinalSyncReceipt]]
}

// syncTask is the task and cancellation of one background sync (Rust's
// `Option<JoinHandle>` and `Option<CancellationToken>` the actor holds side
// by side). The actor owns it; nil task means none runs.
type syncTask struct {
	task   *core.JoinHandle[struct{}]
	cancel context.CancelFunc
	// memoryPreempted: the project-memory sync ended because something else
	// took the slot, so it is still owed.
	memoryPreempted atomic.Bool
}

// Only the actor replies, after it has released the task's slot.
type rootWriteTask struct {
	task   *core.JoinHandle[error]
	cancel context.CancelFunc
	reply  *async.OneshotSender[error]
}

// lastSyncError tracks the actor's most recent live-sync failure.
type lastSyncError struct {
	mu    sync.Mutex
	value *string
}

func (s *lastSyncError) report(sessionID string, err error, coversLive bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err == nil {
		if coversLive {
			s.value = nil
		}
		return
	}
	if isSyncCancelled(err) {
		slog.Debug("live sync preempted", "session_id", sessionID)
		return
	}
	detail := err.Error()
	if s.value == nil || *s.value != detail {
		slog.Warn("live sync failed", "session_id", sessionID, "error", err)
		s.value = &detail
	}
}

func scheduleMemorySync(target *sessiontypes.RelaySessionTarget, connection *StandaloneSession, slot *core.ProjectMemorySyncSlot, task *syncTask, pending *bool) {
	if !*pending || task.task != nil {
		return
	}
	if connection == nil {
		return
	}
	if connection.ProtocolVersion() < core.RelayProjectMemoryTurnSyncProtocol {
		*pending = false
		return
	}
	memory := target.ProjectMemory
	if memory == nil {
		*pending = false
		return
	}
	guard, turn, ok := slot.StartTurn()
	if !ok {
		return
	}
	*pending = false
	ctx, cancel := context.WithCancel(turn)
	task.cancel = cancel
	if connection.memoryMetaCache == nil {
		connection.memoryMetaCache = &core.CanonicalMemoryMetaCache{}
	}
	metaCache := connection.memoryMetaCache
	sessionID := target.SessionID
	memory = &sessiontypes.ProjectMemorySyncTarget{CanonicalRoot: memory.CanonicalRoot, Relay: memory.Relay}
	task.task = core.Spawn(func() struct{} {
		defer guard.Release()
		err := func() error {
			loading := core.SpawnBlocking(func() async.Result[core.Config] {
				config, err := core.ConfigLoad()
				return async.Result[core.Config]{Value: config, Err: err}
			})
			loaded, err := loading.Join(ctx)
			if err != nil {
				if ctx.Err() != nil {
					return nil
				}
				return fmt.Errorf("config load task failed: %w", err)
			}
			if loaded.Err != nil {
				return loaded.Err
			}
			relay, err := ConnectRelayClient(ctx, &memory.Relay, sessionID)
			if err != nil {
				if ctx.Err() != nil {
					return nil
				}
				return fmt.Errorf("open project-memory relay: %w", err)
			}
			defer relay.Close()
			if relay.ProtocolVersion() >= core.RelayProjectMemoryTurnSyncProtocol {
				if _, err := syncTurnProjectMemory(ctx, relay, memory, sessionID, &loaded.Value, metaCache); err != nil {
					return err
				}
			}
			if ctx.Err() != nil {
				return nil
			}
			return relay.Detach(ctx)
		}()
		if ctx.Err() != nil {
			task.memoryPreempted.Store(true)
			slog.Debug("project-memory turn sync preempted", "session_id", sessionID)
		} else if err != nil {
			slog.Warn("project-memory turn sync failed", "session_id", sessionID, "project", memory.CanonicalRoot, "error", err.Error())
		}
		return struct{}{}
	})
}

// liveSyncWorker is the worker a live sync runs for: its target and its
// negotiated relay protocol, when known.
type liveSyncWorker struct {
	target   *sessiontypes.RelaySessionTarget
	protocol *uint32
	caller   context.Context
}

// liveSyncRun is the work scheduleLiveSync starts once it holds the sync
// exclusion. It owns guard: it releases it unless it hands it on.
type liveSyncRun func(ctx context.Context, target sessiontypes.RelaySessionTarget, guard *core.ProjectMemorySyncGuard, trigger string) error

func scheduleLiveSync(worker liveSyncWorker, slot *core.ProjectMemorySyncSlot, task *syncTask, pending **string, run liveSyncRun) {
	if *pending == nil || task.task != nil {
		return
	}
	if worker.protocol == nil {
		return
	}
	if *worker.protocol < core.RelayLiveSyncProtocol {
		*pending = nil
		return
	}
	guard, turn, ok := slot.StartTurn()
	if !ok {
		return
	}
	if core.LiveSyncProgress(worker.caller) != nil {
		guard.Release()
		return
	}
	trigger := **pending
	*pending = nil
	ctx, cancel := context.WithCancel(turn)
	stopCaller := func() bool { return false }
	if worker.caller != nil {
		stopCaller = context.AfterFunc(worker.caller, cancel)
		ctx = core.WithLiveSyncProgress(ctx, func() { _ = core.LiveSyncProgress(worker.caller) })
	}
	task.cancel = cancel
	target := *worker.target
	task.task = core.Spawn(func() struct{} {
		sessionID := target.SessionID
		work := core.Spawn(func() struct{} {
			defer stopCaller()
			_ = run(ctx, target, guard, trigger)
			return struct{}{}
		})
		if _, err := work.Join(context.Background()); err != nil {
			slog.Warn("live synchronization task failed", "session_id", sessionID, "error", err)
		}
		return struct{}{}
	})
}

// TerminalForReconnect is whether a session's durable state means its relay
// actor should stop.
//
// `Closing` and `Destroying` are still in flight and their owners need the
// actor. The rest have ended: nothing will ever answer on this session's
// control socket again.
func TerminalForReconnect(state core.SessionState) bool {
	switch state {
	case core.SessionStateError, core.SessionStateStartupCleanup, core.SessionStateLost,
		core.SessionStateStopped, core.SessionStateParked, core.SessionStateDestroyedWithDataLoss:
		return true
	default:
		return false
	}
}

// SessionHasEnded is whether a session's durable state means it has really
// ended, as opposed to passing through a state on the way to running again.
//
// This is TerminalForReconnect without `StartupCleanup`: the daemon is still
// removing a failed start then, and a person can launch the session again from
// that state. The relay actor may stop on `StartupCleanup` (nothing answers on
// the socket meanwhile), but whoever waits on the session's outcome must not
// treat it as ended.
func SessionHasEnded(state core.SessionState) bool {
	return state != core.SessionStateStartupCleanup && TerminalForReconnect(state)
}

// durableOutcome is a session's durable state and stored cause.
type durableOutcome struct {
	State core.SessionState
	Cause *string
}

// durableSessionOutcome reads this session's durable state and stored cause,
// off the actor's task.
//
// Read only when the relay has already failed repeatedly, so the database
// work is rare, and on the blocking pool, because the actor's own task also
// serves this session's view.
//
// A record that is gone answers `Lost`: the controller discards the record of
// a session whose managed target no longer exists, and an actor that read
// that as "no answer yet" would reconnect forever. Only a store that could
// not be read leaves the question open.
func durableSessionOutcome(ctx context.Context, sessionID string) (durableOutcome, bool) {
	reading := core.SpawnBlocking(func() *durableOutcome {
		record, err := store.LoadSessionRecord(sessionID)
		if err != nil {
			return nil
		}
		if record == nil {
			return &durableOutcome{State: core.SessionStateLost}
		}
		return &durableOutcome{State: record.State, Cause: record.LastError}
	})
	outcome, err := reading.Join(ctx)
	if err != nil || outcome == nil {
		return durableOutcome{}, false
	}
	return *outcome, true
}

// reachabilityWarnable classifies whether an unreachable session warrants a
// warning. Classification is observational: it must not reserve the session
// while the record is read, or prevent a foreground operation from starting.
func reachabilityWarnable(ctx context.Context, gate *core.RecoveryGate, sessionID string, integrity bool, outcome func(ctx context.Context) (durableOutcome, bool)) bool {
	if integrity {
		return true
	}
	read, known := outcome(ctx)
	refusal := gate.BackgroundRefusal(sessionID, core.BackgroundWorkWorkerObservation)
	unowned := refusal == nil || (refusal.Cause == core.RefusalCauseSessionHeld && !refusal.WorkerOwned)
	if !unowned || !known || TerminalForReconnect(read.State) {
		return false
	}
	switch read.State {
	case core.SessionStateRunning, core.SessionStateDisconnected, core.SessionStateError:
		return true
	default:
		return false
	}
}

// storageWaitDetail is what an unreachable session on a full disk says: the
// disk, because that is what the user can fix, and that recovery waits for
// it. The transport failure behind it is raw SSH or dial output that can name
// hosts, users and paths, so only the daemon log's full-disk WARN carries it.
func storageWaitDetail(problem string) string {
	return problem + "; the relay worker will not be restarted until space is freed"
}

// captureHarnessFailure binds a reported failure to the durable lifecycle
// revision before applying it inside the actor loop. A later lifecycle write
// rejects the transition.
//
// reported is whether the worker itself reported the failure, rather than the
// actor's clock for old workers. A Disconnected record needs the report: it is
// final for the worker, so an adoption still attaching cannot succeed, while
// that adoption keeps its own deadline for a worker that only stays silent.
func captureHarnessFailure(ctx context.Context, target *sessiontypes.RelaySessionTarget, cause string, reported bool) (*HarnessStartupFailure, error) {
	id := target.SessionID
	var expectedTarget core.TargetLocator
	if target.WorkerRecovery != nil {
		expectedTarget = target.WorkerRecovery.SourceTarget
	}
	capturing := core.SpawnBlocking(func() async.Result[*HarnessStartupFailure] {
		record, err := store.LoadSessionRecord(id)
		if err != nil {
			return async.Result[*HarnessStartupFailure]{Err: err}
		}
		if record == nil {
			return async.Result[*HarnessStartupFailure]{}
		}
		settles := record.State == core.SessionStateRunning ||
			(reported && record.State == core.SessionStateDisconnected)
		if !settles ||
			(expectedTarget != nil && !core.ValueEqual(record.Target, expectedTarget)) {
			return async.Result[*HarnessStartupFailure]{}
		}
		return async.Result[*HarnessStartupFailure]{Value: &HarnessStartupFailure{Cause: cause, ObservedState: record.State, ObservedUpdatedAt: record.UpdatedAt}}
	})
	captured, err := capturing.Join(ctx)
	if err != nil {
		return nil, fmt.Errorf("capture harness failure lifecycle revision: %w", err)
	}
	return captured.Value, captured.Err
}

// workerRecoveryPlanEqual is Rust's `Option<WorkerRecoveryPlan>` equality.
func workerRecoveryPlanEqual(left, right *sessiontypes.WorkerRecoveryPlan) bool {
	if left == right {
		return true
	}
	if left == nil || right == nil {
		return left == right
	}
	return core.ValueEqual(*left, *right)
}

// reviewerKey identifies a reviewing role; the default role has no name.
type reviewerKey struct {
	named bool
	role  string
}

func reviewerKeyOf(role *string) reviewerKey {
	if role == nil {
		return reviewerKey{}
	}
	return reviewerKey{named: true, role: *role}
}

// RunSessionActor runs one session's actor until it retires or ctx ends. The
// actor goroutine is the sole owner of the session's relay connection, its
// view, its sync schedule and its lease state: everything else reaches it
// through commands. The view closes when the actor ends, however it ends.
func RunSessionActor(ctx context.Context, target sessiontypes.RelaySessionTarget, commands *async.MpscReceiver[ActorCommand], releases *async.Unbounded[ReturnedConnection], retirement *async.WatchReceiver[bool], viewTx *async.WatchCell[client.ManagedSessionView], updates CoalescedUpdateSender, workerRecovery *async.WatchReceiver[*sessiontypes.WorkerRecoveryPlan]) {
	// Last of all, after the command queue: whoever wakes on the closed view
	// already finds the handle stopped, and a lookup no longer returns it.
	defer viewTx.Close()
	queue := NewActorCommandQueue(commands, target.SessionID)
	runSessionActorInner(ctx, target, queue, releases, retirement, viewTx, updates, workerRecovery)
}

// actorEvent is one thing the actor's loop woke for: a sealed set of the
// ev* types.
//
//sumtype:decl
type actorEvent interface{ isActorEvent() }

type (
	evReturned      struct{ returned *ReturnedConnection }
	evReviewer      struct{ result async.JoinResult[struct{}] }
	evMemory        struct{ err error }
	evRootWriteDone struct{}
	// evMemoryReady wakes the loop to schedule a sync the slot now allows.
	evMemoryReady struct{}
	evProjection  struct{ request ProjectionRequest }
	evTick        struct{}
	evActivity    struct {
		activity   ConnectionActivity
		connection *StandaloneSession
	}
	evPolicy       struct{}
	evOwnerChanged struct {
		ready bool
		wait  *recoveryWait
	}
	evRepairGate    struct{ ready bool }
	evCommand       struct{ command ActorCommand }
	evCommandClosed struct{}
	evRetirement    struct{ closed bool }
	evStorage       struct{}
	evRecovery      struct{ closed bool }
	// evAborted: the manager aborted the actor's context.
	evAborted struct{}
)

func (evReturned) isActorEvent()      {}
func (evReviewer) isActorEvent()      {}
func (evRootWriteDone) isActorEvent() {}
func (evMemory) isActorEvent()        {}
func (evMemoryReady) isActorEvent()   {}
func (evProjection) isActorEvent()    {}
func (evTick) isActorEvent()          {}
func (evActivity) isActorEvent()      {}
func (evPolicy) isActorEvent()        {}
func (evOwnerChanged) isActorEvent()  {}
func (evRepairGate) isActorEvent()    {}
func (evCommand) isActorEvent()       {}
func (evCommandClosed) isActorEvent() {}
func (evRetirement) isActorEvent()    {}
func (evStorage) isActorEvent()       {}
func (evRecovery) isActorEvent()      {}
func (evAborted) isActorEvent()       {}

// sessionActor is the state one session's actor owns. Only its goroutine
// reads or writes any of it.
type sessionActor struct {
	reconnectInterval time.Duration
	ctx               context.Context
	target            sessiontypes.RelaySessionTarget
	commands          *ActorCommandQueue
	releases          *async.Unbounded[ReturnedConnection]
	retirement        *async.WatchReceiver[bool]
	viewTx            *async.WatchCell[client.ManagedSessionView]
	updates           CoalescedUpdateSender
	workerRecovery    *async.WatchReceiver[*sessiontypes.WorkerRecoveryPlan]
	policies          *async.WatchReceiver[map[string]SessionModelPolicy]

	connection *StandaloneSession
	// credentialsOwed: the session is owed a credential sync: a job was
	// refused while the connection was leased or reconnecting. A new actor
	// owes one too: the coordinator may have asked for its session before
	// the actor existed.
	credentialsOwed         bool
	profileConnectionUsable bool
	failures                uint32
	unreachable             bool
	unreachableWarned       bool
	integrityWarned         bool
	// storeFailures is above zero during an outage of this daemon's own store:
	// from the first sync that the store ended until a complete one. It counts
	// the ticks that failed, for their backoff. They say nothing about the
	// worker, so failures does not count them. syncFailed, syncCompleted and
	// tickFailed are its only writers.
	//
	// Only a sync that the store ends starts an outage, so every sync of the
	// connection reports to syncFailed. Any other read of the store, such as a
	// submission's own check, leaves the view as current as it was: it answers
	// its caller, and changes nothing here.
	storeFailures    uint32
	harnessReadiness HarnessStartupWatch
	nextCPURead      time.Time
	// A failed probe backs off the probe itself. After a start command,
	// probes still read exit evidence while the next launch waits.
	lastRecoveryProbe time.Time
	probeErrorStreak  uint32
	launch            launchBackoff
	// reachableSince is when the first sync on the connection with
	// generation reachableGeneration succeeded. Only tickSucceeded writes
	// them: a connection with another generation is another contact, however
	// the last one was lost, so it starts the clock again.
	reachableGeneration uint64
	reachableSince      time.Time
	// The last probe's client-safe exit cause or recovery failure and wait.
	// Keep it visible between probes while the actor retries the connection.
	recoveryDetail l10n.Message
	// lastBackoffWarnExit is the cause the last "backing off" WARN named. At
	// the ceiling a restart for the same cause changes nothing worth a WARN.
	lastBackoffWarnExit     string
	recoverAfterParkRefusal bool
	lifecycle               ActorLifecycle
	deferredSubmits         []DeferredSubmit
	nextLeaseID             uint64
	workerReports           *workerReportOwner
	reviewerTasks           *async.JoinSet[struct{}]
	// reviewerConnections and reviewerTails are keyed by role.
	reviewerConnections map[reviewerKey]*cachedRelayClient
	reviewerTails       map[reviewerKey]*async.OneshotReceiver[struct{}]
	reviewerContext     context.Context
	reviewerCancel      context.CancelFunc
	schedule            syncSchedule
	handledCommand      bool
	// storageWait is the host whose full disk holds this session's recovery
	// back. Recovery resumes when the storage owner changes its mind, not on
	// a backoff.
	storageWait *string
	// storageChanged is closed by the next change of the storage board after
	// the last one this actor saw; stopStorage withdraws it.
	storageChanged    <-chan struct{}
	stopStorage       func()
	recoveryWatchOpen bool
	ownerChanges      *core.RecoveryBusyReceiver
	recoveryWaiting   *recoveryWait
	// repairWaiting is set while a repair of the worker's Move-owned
	// sub-agent admission is owed, and holds the cause that last deferred it:
	// a lifecycle or the upgrade gate owned the session. Only a complete sync
	// runs the repair, and it clears this when the repair is done; the wake
	// below only brings that sync forward.
	repairWaiting      *core.RefusalCause
	repairOwnerChanges *core.RecoveryBusyReceiver
	memorySlot         *core.ProjectMemorySyncSlot
	// rootWrite owns an unreachable worker's root until the target command
	// exits. The actor remains available to answer commands and retire.
	rootWrite rootWriteTask
	// memory is the project-memory or live sync task; its cancellation ends
	// it when the actor does, and the task keeps the slot until all
	// already-started blocking filesystem work has completed.
	memory                  syncTask
	memoryPending           bool
	livePending             *string
	lastKeepS3Error         string
	lastHarnessFailureError string // Error last warned for the harness failure write.
	liveFailures            uint32
	liveRetryAt             time.Time
	finalPending            []pendingFinalSync
	finalSlotChanged        <-chan struct{}
	finalActive             *async.OneshotSender[async.Result[FinalSyncReceipt]]
	finalCoversLive         bool
	finalCoveredPending     *string
	liveResult              *async.OneshotReceiver[async.Result[*FinalSyncReceipt]]
	projection              *async.Unbounded[ProjectionRequest]
	liveLastError           *lastSyncError
	// late holds events a blocking wait consumed from its source while the
	// loop chose another event: they still have to be handled.
	late []actorEvent
}

func runSessionActorInner(ctx context.Context, target sessiontypes.RelaySessionTarget, commands *ActorCommandQueue, releases *async.Unbounded[ReturnedConnection], retirement *async.WatchReceiver[bool], viewTx *async.WatchCell[client.ManagedSessionView], updates CoalescedUpdateSender, workerRecovery *async.WatchReceiver[*sessiontypes.WorkerRecoveryPlan]) {
	actor := newSessionActor(ctx, target, commands, releases, retirement, viewTx, updates, workerRecovery)
	defer commands.Close()
	defer updates.Release()
	// Even an actor panic must finish its crash task before replacement.
	defer actor.workerReports.stop()
	actor.run()
}

func (a *sessionActor) reconnectDelayBase() time.Duration {
	if a.reconnectInterval != 0 {
		return a.reconnectInterval
	}
	return reconnectInterval
}

// newSessionActor is the state of an actor that has not run yet.
func newSessionActor(ctx context.Context, target sessiontypes.RelaySessionTarget, commands *ActorCommandQueue, releases *async.Unbounded[ReturnedConnection], retirement *async.WatchReceiver[bool], viewTx *async.WatchCell[client.ManagedSessionView], updates CoalescedUpdateSender, workerRecovery *async.WatchReceiver[*sessiontypes.WorkerRecoveryPlan]) *sessionActor {
	workerReports := newWorkerReportOwner(ctx, target.SessionID)
	ctx = context.WithValue(ctx, workerReportOwnerKey{}, workerReports)
	reviewerContext, reviewerCancel := context.WithCancel(ctx)
	storageChanged, stopStorage := targetsStorageSubscribe()
	return &sessionActor{
		ctx:                 ctx,
		target:              target,
		commands:            commands,
		releases:            releases,
		retirement:          retirement,
		viewTx:              viewTx,
		updates:             updates,
		workerRecovery:      workerRecovery,
		policies:            updates.ModelPolicies.Subscribe(),
		credentialsOwed:     true,
		nextCPURead:         time.Now(),
		nextLeaseID:         1,
		workerReports:       workerReports,
		reviewerTasks:       async.NewJoinSet[struct{}](),
		reviewerConnections: map[reviewerKey]*cachedRelayClient{},
		reviewerTails:       map[reviewerKey]*async.OneshotReceiver[struct{}]{},
		reviewerContext:     reviewerContext,
		reviewerCancel:      reviewerCancel,
		schedule:            syncScheduleImmediately(),
		storageChanged:      storageChanged,
		stopStorage:         stopStorage,
		recoveryWatchOpen:   true,
		ownerChanges:        updates.SessionGate.Subscribe(),
		repairOwnerChanges:  updates.SessionGate.Subscribe(),
		memorySlot:          updates.SessionGate.ProjectMemorySyncSlot(target.SessionID),
		projection:          async.NewUnbounded[ProjectionRequest](),
		liveLastError:       &lastSyncError{},
	}
}

func (a *sessionActor) run() {
	defer a.stopStorage()
	for {
		if a.beginPass() {
			break
		}
		if a.handle(a.nextEvent()) {
			break
		}
	}
	a.shutdown()
}

// dropConnection is Rust assigning `connection = None`: the connection is
// dropped, and with it its relay proxy and observers.
func (a *sessionActor) dropConnection() {
	dropStandalone(&a.connection)
}

// dropConnectionAfter drops the connection that a failed sync leaves in doubt.
// A failure of the daemon's own store leaves it as good as it was.
func dropConnectionAfter(err error, connection **StandaloneSession) {
	if !storeEndedSync(err) {
		dropStandalone(connection)
	}
}

// storeEndedSync is whether this daemon's own store ended a sync. Events that
// failed verification are the worker's own answer, whatever the store said to
// the repair that followed.
func storeEndedSync(err error) bool {
	_, unverified := RelayEventVerificationFailure(err)
	return store.IsLocalFailure(err) && !unverified
}

// StoreOutage is the store failure that keeps a session's view from becoming
// current, or nil. Such a view is not connected and keeps the snapshot from
// before the failure, but nothing is wrong with the worker that anyone knows
// of. So a reader asks this before it says that the worker is not connected, or
// that resuming the session helps, and before it decides on the snapshot.
// Its text is the store's own failure, as a direct failure of the store reads;
// the reader that reports it says that Mjolnir cannot use its database.
func StoreOutage(viewError *wiretypes.ViewError) error {
	if viewError == nil || viewError.Kind != wiretypes.ViewErrorKindStoreFailed {
		return nil
	}
	return &store.LocalFailure{Cause: errors.New(viewError.Detail())}
}

// dropStandalone drops a connection a caller holds by reference.
func dropStandalone(connection **StandaloneSession) {
	if *connection != nil {
		closeStandalone(*connection)
		*connection = nil
	}
}

// closeStandalone is Rust dropping a StandaloneSession: its relay proxy, its
// sub-agent queue observer and its history and guardian jobs end with it.
func closeStandalone(connection *StandaloneSession) {
	if connection != nil {
		connection.Close()
	}
}

// targetsStorageSubscribe is a channel closed by the next change of the
// target storage board, and the function that withdraws it.
func targetsStorageSubscribe() (<-chan struct{}, func()) {
	return targets.Subscribe().Subscribe()
}

func (a *sessionActor) connectionGeneration() uint64 {
	if a.connection == nil {
		return 0
	}
	return a.connection.ConnectionGeneration()
}

func (a *sessionActor) applyRecoveryUpdate() bool {
	next := a.workerRecovery.BorrowAndUpdate()
	if workerRecoveryPlanEqual(a.target.WorkerRecovery, next) {
		return false
	}
	a.target.WorkerRecovery = next
	hadProbe := !a.lastRecoveryProbe.IsZero() || a.recoveryWaiting != nil
	a.recoveryWaiting = nil
	a.lastRecoveryProbe = time.Time{}
	a.probeErrorStreak = 0
	a.recoveryDetail = l10n.Message{}
	a.launch.changePlan()

	current := a.viewTx.Borrow()
	targetMissing := current.Error != nil && current.Error.Kind == wiretypes.ViewErrorKindTargetMissing
	if a.storageWait != nil || targetMissing || hadProbe {
		a.storageWait = nil
		if targetMissing {
			PublishView(a.target.SessionID, client.ManagedSessionView{Snapshot: current.Snapshot}, a.viewTx, a.updates)
		}
		a.schedule.noLaterThan(0)
	}
	return true
}

// publishConnected publishes snapshot as a live view of the connection. During
// an outage of the store nothing but a complete sync shows that the view is
// current, and syncCompleted then publishes it.
func (a *sessionActor) publishConnected(snapshot core.ManagedSessionSnapshot) {
	if a.storeFailures > 0 {
		return
	}
	PublishView(a.target.SessionID, client.ManagedSessionView{
		Snapshot:             &snapshot,
		Connected:            true,
		ConnectionGeneration: a.connectionGeneration(),
	}, a.viewTx, a.updates)
}

// publishUnverifiedFailure publishes the unverified-events view. The
// snapshot is the failure's carried snapshot when it has one (the
// connect's durable projection with its hello build and Status), else a
// clone of the last published one, else none — never a zero-valued
// snapshot a dashboard could accept as a real empty transcript. The
// carried build and Status let the daemon observe the worker for
// upgrade without a synced connection.
func (a *sessionActor) publishUnverifiedFailure(failure *RelayEventVerificationError, err error) {
	var published *core.ManagedSessionSnapshot
	if failure.Snapshot != nil {
		clone := *failure.Snapshot
		published = &clone
	} else if snapshot := a.viewTx.Borrow().Snapshot; snapshot != nil {
		clone := *snapshot
		published = &clone
	}
	detail := "worker events failed verification"
	if err != nil {
		detail += ": " + err.Error()
	}
	PublishView(a.target.SessionID, client.ManagedSessionView{
		Snapshot: published,
		Error:    &wiretypes.ViewError{Kind: wiretypes.ViewErrorKindUnverifiedEvents, Message: detail},
	}, a.viewTx, a.updates)
}

// publishFailure publishes the last snapshot with an error and no
// connection.
func (a *sessionActor) publishFailure(err *wiretypes.ViewError) {
	snapshot := a.viewTx.Borrow().Snapshot
	PublishView(a.target.SessionID, client.ManagedSessionView{Snapshot: snapshot, Error: err}, a.viewTx, a.updates)
}

func viewUnreachable(detail string) *wiretypes.ViewError {
	return &wiretypes.ViewError{Kind: wiretypes.ViewErrorKindUnreachable, Message: detail}
}

func (a *sessionActor) publishUnreachable(words l10n.Message) {
	failure := viewUnreachable(words.English())
	failure.Words = &words
	a.publishFailure(failure)
}

func (a *sessionActor) publishRecoveryWait(refusal *core.RecoveryRefusal) {
	a.publishUnreachable(l10n.Msg("The relay worker is unreachable. Waiting for %s to finish before recovery.", refusal.HolderWords()))
}

func (a *sessionActor) targetMissing() bool {
	current := a.viewTx.Borrow()
	return current.Error != nil && current.Error.Kind == wiretypes.ViewErrorKindTargetMissing
}

// liveSyncReady lets a final request bypass background retry delays.
func (a *sessionActor) liveSyncReady(now time.Time) bool {
	return len(a.finalPending) > 0 || !now.Before(a.liveRetryAt)
}

// beginPass is the top of one pass through the loop: it reconciles what the
// events of the last pass changed. It reports whether the actor must stop.
func (a *sessionActor) beginPass() bool {
	a.applyRecoveryUpdate()
	for len(a.finalPending) > 0 && a.finalPending[0].ctx != nil && a.finalPending[0].ctx.Err() != nil {
		pending := a.finalPending[0]
		a.finalPending = a.finalPending[1:]
		pending.reply.Send(async.Result[FinalSyncReceipt]{Err: context.Cause(pending.ctx)})
	}
	if a.connection != nil {
		if a.connection.memorySyncTrigger {
			a.memoryPending = true
			a.connection.memorySyncTrigger = false
		}
		if len(a.finalPending) == 0 && a.connection.liveSyncTrigger != nil {
			a.livePending = a.connection.liveSyncTrigger
			a.connection.liveSyncTrigger = nil
		}
	}
	// The recovery gate closes before the daemon joins its services. Discard
	// automatic triggers so neither the retry timer nor the slot waiter can
	// keep waking us. Explicit final syncs still own their replies.
	if a.updates.SessionGate.IsClosed() {
		a.memoryPending = false
		a.livePending = nil
	} else if len(a.finalPending) == 0 {
		scheduleMemorySync(&a.target, a.connection, a.memorySlot, &a.memory, &a.memoryPending)
	}
	wasIdle := a.memory.task == nil
	repositoryProvider, hasProvider := a.updates.SyncRepositories.Get()
	var keepS3Provider KeepS3SyncProvider
	if a.updates.KeepS3Sync != nil {
		keepS3Provider, _ = a.updates.KeepS3Sync.Get()
	}
	var protocol *uint32
	if a.connection != nil {
		version := a.connection.ProtocolVersion()
		protocol = &version
	}
	if protocol != nil && *protocol < core.RelayLiveSyncProtocol && len(a.finalPending) > 0 {
		for _, pending := range a.finalPending {
			pending.reply.Send(async.Result[FinalSyncReceipt]{Err: errors.New("worker does not support live sync (protocol too old)")})
		}
		a.finalPending = nil
		a.livePending = nil
	}
	pendingTrigger := &a.livePending
	var finalTrigger *string
	if len(a.finalPending) > 0 {
		trigger := a.finalPending[0].trigger
		finalTrigger = &trigger
		pendingTrigger = &finalTrigger
	}
	resultTx, resultRx := async.NewOneshot[async.Result[*FinalSyncReceipt]]()
	isFinal := len(a.finalPending) > 0
	projection := a.projection
	var selectedRepositories *[]core.SyncRepository
	var prior *PriorGit
	var validation *publishValidation
	historyOnly := false
	finalCoversLive := false
	var caller context.Context
	var wait *finalWait
	if isFinal {
		caller = a.finalPending[0].ctx
		wait = a.finalPending[0].wait
		selectedRepositories = a.finalPending[0].repositories
		prior = a.finalPending[0].prior
		validation = a.finalPending[0].validation
		historyOnly = a.finalPending[0].historyOnly
		finalCoversLive = !historyOnly && selectedRepositories == nil
	}
	coversLive := !isFinal || finalCoversLive
	a.finalSlotChanged = nil
	if isFinal && wasIdle {
		phase := finalWaitQueued
		if protocol == nil {
			var available bool
			available, a.finalSlotChanged = a.memorySlot.ObserveAvailability()
			if available {
				phase = finalWaitMissingWorker
			}
		}
		wait.transition(phase)
	}
	if a.liveSyncReady(time.Now()) {
		scheduleLiveSync(liveSyncWorker{target: &a.target, protocol: protocol, caller: caller}, a.memorySlot, &a.memory, pendingTrigger,
			func(ctx context.Context, target sessiontypes.RelaySessionTarget, guard *core.ProjectMemorySyncGuard, trigger string) error {
				receipt, err := func() (*FinalSyncReceipt, error) {
					if !hasProvider {
						return nil, errors.New("live sync repository provider is unavailable")
					}
					id := target.SessionID
					providerCtx, cancel := context.WithTimeout(ctx, reviewCaptureTimeout)
					provided, err := core.FileReadOffRuntime(providerCtx, "live sync repositories", func() (SyncInputs, error) {
						if err := providerCtx.Err(); err != nil {
							return SyncInputs{}, err
						}
						return repositoryProvider(id, selectedRepositories)
					})
					cancel()
					if err != nil {
						return nil, classifySyncCancel(ctx, err)
					}
					if isFinal {
						if wait != nil {
							target.Spec = target.Spec.Observe(wait.observeSSHQueue)
						}
						provided.prior = prior
						provided.validation = validation
						provided.wait = wait
						publication, err := runFinalLiveSync(ctx, &target, guard, trigger, provided, historyOnly, projection)
						if err != nil {
							return nil, err
						}
						return &FinalSyncReceipt{
							Generation:          publication.Generation,
							WorkerFieldsOrdinal: publication.WorkerFieldsOrdinal,
							PublishedAtMs:       publication.PublishedAtMs,
							SyncExclusion:       guard,
						}, nil
					}
					_, err = runOrdinaryLiveSync(ctx, &target, guard, trigger, provided, projection, keepS3Provider)
					return nil, err
				}()
				// The receipt carries the exclusion on; every other end releases
				// it here, as dropping the guard does.
				// Record the outcome while this sync still owns the exclusion.
				a.reportLiveSyncOutcome(target.SessionID, err, coversLive)
				// The actor delivers the result when it handles evMemory.
				wait.transition(finalWaitRunningActor)
				sent := resultTx.Send(async.Result[*FinalSyncReceipt]{Value: receipt, Err: err})
				if receipt == nil || !sent {
					guard.Release()
				}
				return err
			})
	}
	if wasIdle && a.memory.task != nil {
		a.liveResult = resultRx
		a.finalActive = nil
		a.finalCoversLive = false
		a.finalCoveredPending = nil
		if len(a.finalPending) > 0 {
			a.finalActive = a.finalPending[0].reply
			a.finalCoversLive = finalCoversLive
			if finalCoversLive {
				a.finalCoveredPending = a.livePending
			}
			a.finalPending = a.finalPending[1:]
		}
	}
	usable := a.connection != nil && !a.lifecycle.IsLeased()
	if usable != a.profileConnectionUsable {
		a.updates.CredentialWakes.InvalidateProfile(a.target.SessionID)
		a.profileConnectionUsable = usable
	}
	if a.credentialsOwed && a.connection != nil && !a.lifecycle.IsLeased() {
		a.credentialsOwed = false
		a.updates.CredentialWakes.Wake(a.target.SessionID)
	}
	// The connection's owner invalidates the wait on every loss or lease,
	// including failures in commands whose display error is deferred.
	if a.connection == nil || a.lifecycle.IsLeased() {
		a.harnessReadiness.LostContact()
	}
	// A command can start work on a quiet session (a prompt) or drop the
	// connection. Bring the next sync forward to what the connection's
	// state now calls for, but never past a reconnect backoff.
	handled := a.handledCommand
	a.handledCommand = false
	if handled && (a.connection != nil || a.failures == 0) {
		a.schedule.noLaterThan(a.syncDelay())
	}
	a.lifecycle.SetRetirementRequested(a.retirement.BorrowAndUpdate())
	return a.lifecycle.ShouldStop()
}

// nextEvent waits for the loop's next event.
func (a *sessionActor) nextEvent() actorEvent {
	// An aborted actor takes no further event. Rust drops the aborted task at
	// its next await, so nothing it has queued runs afterwards; a select
	// below would pick at random between the abort and a ready command.
	if a.ctx.Err() != nil {
		return evAborted{}
	}
	for len(a.late) > 0 {
		event := a.late[0]
		a.late = a.late[1:]
		if a.stillWanted(event) {
			return event
		}
	}
	// Release and command use separate channels. Apply a queued return
	// before admitting the next lease, even when both are ready.
	select {
	case <-a.releases.Ready():
		return a.returnedEvent()
	default:
	}

	waits := newBlockingWaits(a.ctx)
	var activityDone <-chan ConnectionActivity
	var ownerDone, repairDone <-chan bool
	var memoryDone, finalCanceled <-chan struct{}
	if len(a.finalPending) > 0 && a.finalPending[0].ctx != nil {
		finalCanceled = a.finalPending[0].ctx.Done()
	}
	now := time.Now()
	liveReady := a.liveSyncReady(now)
	if (a.memoryPending || len(a.finalPending) > 0 || (a.livePending != nil && liveReady)) && a.memory.task == nil && a.connection != nil {
		memoryDone = startBlockingWait(waits, func(ctx context.Context) (struct{}, bool) {
			return struct{}{}, a.memorySlot.WaitAvailable(ctx) == nil
		})
	}
	activitySource := a.connection
	if activitySource != nil {
		activityDone = startBlockingWait(waits, func(ctx context.Context) (ConnectionActivity, bool) {
			observed := activitySource.waitForActivity(ctx)
			return observed, observed != nil
		})
	}
	if a.recoveryWaiting != nil {
		wait := a.recoveryWaiting
		ownerDone = startBlockingWait(waits, func(ctx context.Context) (bool, bool) {
			ready, ok := a.waitForGate(ctx, wait.refusal.Cause, wait.kind, a.ownerChanges)
			return ready, ok
		})
	}
	if a.repairWakeArmed() {
		cause := *a.repairWaiting
		repairDone = startBlockingWait(waits, func(ctx context.Context) (bool, bool) {
			ready, ok := a.waitForGate(ctx, cause, core.BackgroundWorkWorkerObservation, a.repairOwnerChanges)
			return ready, ok
		})
	}

	var retryTimer <-chan time.Time
	if a.connection != nil && a.memory.task == nil && a.livePending != nil && !liveReady {
		timer := time.NewTimer(a.liveRetryAt.Sub(now))
		defer timer.Stop()
		retryTimer = timer.C
	}
	var tickTimer <-chan time.Time
	// A sync that the store ended can already have read that the worker closed.
	if a.rootWrite.task == nil && a.tickWanted() && !a.targetMissing() && (a.connection == nil || a.storeFailures > 0 || a.connection.OperationalState().Execution != core.RelayExecutionStateClosed) {
		// A deadline already past still takes a turn of the timer (tokio's
		// wheel ticks in milliseconds), so a command that is ready now is
		// chosen over the tick that is due now.
		timer := time.NewTimer(max(time.Until(a.schedule.deadline), time.Millisecond))
		defer timer.Stop()
		tickTimer = timer.C
	}
	var reviewerReady, memoryTaskDone, rootWriteDone <-chan struct{}
	if a.rootWrite.task != nil {
		rootWriteDone = a.rootWrite.task.Done()
	}
	if !a.reviewerTasks.IsEmpty() {
		reviewerReady = a.reviewerTasks.Ready()
	}
	if a.memory.task != nil {
		memoryTaskDone = a.memory.task.Done()
	}
	var storageReady <-chan struct{}
	if a.storageWait != nil {
		storageReady = a.storageChanged
	}
	var recoveryReady <-chan struct{}
	if a.recoveryWatchOpen && (a.recoveryWaiting != nil || a.storageWait != nil || !a.lastRecoveryProbe.IsZero() || a.targetMissing()) {
		recoveryReady = a.workerRecovery.ChangedReady()
	}

	var event actorEvent
	select {
	case <-a.releases.Ready():
		event = a.returnedEvent()
	case <-reviewerReady:
		joined, ok := a.reviewerTasks.TryJoinNext()
		if !ok {
			event = evMemoryReady{}
		} else {
			event = evReviewer{result: joined}
		}
	case <-rootWriteDone:
		event = evRootWriteDone{}
	case <-memoryTaskDone:
		_, err := a.memory.task.Join(a.ctx)
		event = evMemory{err: err}
	case <-a.projection.Ready():
		request, ok, _ := a.projection.TryRecv()
		if !ok {
			event = evMemoryReady{}
		} else {
			event = evProjection{request: request}
		}
	case <-a.finalSlotChanged:
		event = evMemoryReady{}
	case <-finalCanceled:
		event = evMemoryReady{}
	case <-memoryDone:
		event = evMemoryReady{}
	case <-retryTimer:
		event = evMemoryReady{}
	case <-tickTimer:
		event = evTick{}
	case observed := <-activityDone:
		event = evActivity{activity: observed, connection: activitySource}
	case <-a.policies.ChangedReady():
		_ = a.policies.Changed(a.ctx)
		event = evPolicy{}
	case ready := <-ownerDone:
		event = evOwnerChanged{ready: ready, wait: a.recoveryWaiting}
	case ready := <-repairDone:
		event = evRepairGate{ready: ready}
	case <-a.commands.Receiver().Ready():
		command, ok, closed := a.commands.Receiver().TryRecv()
		switch {
		case ok:
			event = evCommand{command: command}
		case closed:
			event = evCommandClosed{}
		default:
			event = evMemoryReady{}
		}
	case <-a.retirement.ChangedReady():
		event = evRetirement{closed: a.retirement.Changed(a.ctx) != nil}
	case <-storageReady:
		event = evStorage{}
	case <-recoveryReady:
		event = evRecovery{closed: a.workerRecovery.Changed(a.ctx) != nil}
	case <-a.ctx.Done():
		event = evAborted{}
	}
	waits.finish()
	// A wait that finished while the loop chose another event consumed its
	// value from its source; the loop handles it on a later pass.
	if value, ok := takeLate(memoryDone); ok {
		_ = value
		a.late = append(a.late, evMemoryReady{})
	}
	if observed, ok := takeLate(activityDone); ok {
		a.late = append(a.late, evActivity{activity: observed, connection: activitySource})
	}
	if ready, ok := takeLate(ownerDone); ok {
		a.late = append(a.late, evOwnerChanged{ready: ready, wait: a.recoveryWaiting})
	}
	if ready, ok := takeLate(repairDone); ok {
		a.late = append(a.late, evRepairGate{ready: ready})
	}
	return event
}

// repairWakeArmed is whether the loop waits for the gate to let an owed repair
// run. During an outage of the store the tick owns every retry, on its own
// backoff, so no wake brings the sync forward.
func (a *sessionActor) repairWakeArmed() bool {
	return a.repairWaiting != nil && a.connection != nil && a.storeFailures == 0
}

// stillWanted is whether an event a wait consumed earlier still applies to
// the state the loop is in: a wait the loop no longer wants was dropped in
// Rust before it could finish.
func (a *sessionActor) stillWanted(event actorEvent) bool {
	switch event := event.(type) {
	case evActivity:
		return a.connection != nil && a.connection == event.connection
	case evOwnerChanged:
		return a.recoveryWaiting == event.wait
	case evRepairGate:
		return a.repairWakeArmed()
	default:
		return true
	}
}

// returnedEvent takes the next returned connection; a closed queue is a
// returned nothing.
func (a *sessionActor) returnedEvent() actorEvent {
	returned, ok, _ := a.releases.TryRecv()
	if !ok {
		return evReturned{}
	}
	return evReturned{returned: &returned}
}

// waitForGate waits for the session gate to let a background owner of kind
// start: the way the cause says. ok is false when ctx ended first.
func (a *sessionActor) waitForGate(ctx context.Context, cause core.RefusalCause, kind core.BackgroundWork, changes *core.RecoveryBusyReceiver) (ready bool, ok bool) {
	switch cause {
	case core.RefusalCauseClosed:
		return false, ctx.Err() == nil
	case core.RefusalCauseDaemonDraining:
		ready = core.UpgradeGate().WaitAfterDraining(ctx)
	default:
		ready = a.updates.SessionGate.WaitForBackgroundRelease(ctx, a.target.SessionID, kind, changes)
	}
	return ready, ctx.Err() == nil
}

// runUntilRetired runs work with a context that ends when the actor's target
// is retired (a retirement already requested counts). It reports whether it
// ended that way, in which case work's result is not to be trusted.
func (a *sessionActor) runUntilRetired(work func(ctx context.Context)) (retired bool) {
	if a.retirement.Borrow() {
		return true
	}
	ctx, cancel := context.WithCancel(a.ctx)
	watch := a.retirement.Clone()
	var fired atomic.Bool
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		if _, err := watch.WaitFor(ctx, func(retired bool) bool { return retired }); err == nil {
			fired.Store(true)
			cancel()
		}
	}()
	work(ctx)
	cancel()
	<-finished
	watch.Close()
	return fired.Load()
}

// handle handles one event; it reports whether the actor must stop.
func (a *sessionActor) handle(event actorEvent) (stop bool) {
	switch event := event.(type) {
	case evAborted, evCommandClosed:
		return true
	case evProjection:
		event.request.Reply.Send(a.catchUpForLiveSync(event.request))
	case evActivity:
		return a.handleActivity(event.activity)
	case evOwnerChanged:
		if !event.ready {
			return true
		}
		a.recoveryWaiting = nil
		a.lastRecoveryProbe = time.Time{}
		a.schedule.noLaterThan(0)
	case evRepairGate:
		a.handleRepairGate(event.ready)
	case evPolicy:
		if a.connection != nil {
			a.publishConnected(a.connection.Snapshot())
		}
	case evRecovery:
		if event.closed {
			a.recoveryWatchOpen = false
		}
	case evStorage:
		a.handleStorage()
	case evReturned:
		if event.returned != nil {
			a.handleReturned(*event.returned)
		}
	case evReviewer:
		if event.result.Err != nil && !errors.Is(event.result.Err, async.ErrAborted) {
			slog.Error("reviewer operation task failed", "session_id", a.target.SessionID, "error", event.result.Err)
		}
	case evRootWriteDone:
		a.joinRootWrite()
	case evMemory:
		a.handleMemoryDone(event.err)
	case evMemoryReady:
	case evTick:
		return a.handleTick()
	case evCommand:
		return a.handleCommand(event.command)
	case evRetirement:
		return event.closed
	}
	return false
}

// catchUpForLiveSync catches the projection up to ordinal before a live sync
// publishes, so every published mirror satisfies capture_ordinal <= frontier.
func (a *sessionActor) catchUpForLiveSync(request ProjectionRequest) error {
	if request.ctx != nil && request.ctx.Err() != nil {
		return errSyncCancelled
	}
	ctx := a.ctx
	if !request.Final {
		if a.updates.SessionGate.IsClosed() {
			return errSyncCancelled
		}
		ctx = context.WithValue(ctx, pollingGateKey{}, a.updates.SessionGate)
	}
	ordinal := request.Ordinal
	if a.lifecycle.IsLeased() {
		if !request.Final {
			// A lifecycle operation took the connection. The sync gives way and
			// runs again once the connection is back.
			return errSyncCancelled
		}
		return errors.New("session connection is leased during live sync")
	}
	if a.connection == nil {
		return errors.New("session connection is unavailable during live sync")
	}
	if a.connection.Materialized.AppliedEventOrdinal >= ordinal {
		return nil
	}
	if request.ctx != nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithCancel(ctx)
		defer cancel()
		stop := context.AfterFunc(request.ctx, cancel)
		defer stop()
		ctx = core.WithLiveSyncProgress(ctx, func() { _ = core.LiveSyncProgress(request.ctx) })
	}
	// The tick publishes what this catch-up applies; an idle session's next one
	// can be seconds away.
	a.schedule.noLaterThan(0)
	if _, err := a.connection.SyncInPlace(a.controlContext(ctx)); err != nil {
		if errors.Is(err, errPollingStopped) {
			return errSyncCancelled
		}
		if ctx.Err() != nil {
			a.dropConnection()
			return errSyncCancelled
		}
		a.syncFailed(err)
		return fmt.Errorf("catch up projection for live sync: %w", err)
	}
	if applied := a.connection.Materialized.AppliedEventOrdinal; applied < ordinal {
		return fmt.Errorf("projection reached ordinal %d but live sync requires %d", applied, ordinal)
	}
	return nil
}

func (a *sessionActor) handleActivity(activity ConnectionActivity) (stop bool) {
	switch activity := activity.(type) {
	case ConnectionActivityRelayChanged:
		if activity.Refs && len(a.finalPending) == 0 {
			trigger := "refs_changed"
			a.livePending = &trigger
		}
		if activity.Guardian || (a.connection != nil && !a.connection.FollowsClosely()) {
			a.schedule.noLaterThan(0)
		}
	case ConnectionActivityGuardianCompleted:
		var delivered error
		connection := a.connection
		if a.runUntilRetired(func(ctx context.Context) {
			delivered = connection.deliverGuardianReview(a.controlContext(ctx), activity.Result)
		}) {
			return true
		}
		if delivered != nil {
			slog.Debug("guardian response delivery lost its relay", "session_id", a.target.SessionID, "error", delivered)
			a.dropConnection()
			a.schedule.noLaterThan(0)
		}
	}
	return false
}

func (a *sessionActor) handleRepairGate(ready bool) {
	if !ready {
		// The gate is closed: no repair can run again in this actor's
		// lifetime. Keep serving the connection rather than ending the
		// session's actor over admission.
		a.repairWaiting = nil
		return
	}
	if a.connection == nil {
		// The next connection repairs while it connects.
		return
	}
	// The repair is owed until a complete sync discharges it.
	a.syncAfterEvent("gate_reopened")
}

// syncAfterEvent runs one complete sync for an event that is not a tick, and
// publishes what it found. A failure of the daemon's own store is an outage
// and keeps the connection. Any other failure drops the connection, which the
// next tick connects again. Retirement ends the sync and the connection.
func (a *sessionActor) syncAfterEvent(operation string) {
	var err error
	if a.runUntilRetired(func(ctx context.Context) { err = a.syncAndPublish(ctx) }) {
		a.dropConnection()
		return
	}
	if err == nil {
		return
	}
	slog.Log(a.ctx, answeredFailureLevel(err), "relay synchronization after an event failed", "session_id", a.target.SessionID, "operation", operation, "error", err)
	if !storeEndedSync(err) {
		a.schedule.after(a.reconnectDelayBase())
	}
}

// syncAndPublish syncs completely and publishes what the sync found. A failure
// that the daemon's own store did not cause leaves the connection in doubt, so
// it is dropped.
func (a *sessionActor) syncAndPublish(ctx context.Context) error {
	snapshot, err := a.syncConnection(ctx)
	if err != nil {
		dropConnectionAfter(err, &a.connection)
		return err
	}
	if snapshot != nil {
		a.publishConnected(*snapshot)
	}
	return nil
}

func (a *sessionActor) handleStorage() {
	a.applyRecoveryUpdate()
	// Subscribe again before reading the board, so a change in between wakes
	// the next wait (`borrow_and_update`).
	a.stopStorage()
	a.storageChanged, a.stopStorage = targetsStorageSubscribe()
	if a.storageWait == nil {
		return
	}
	host := *a.storageWait
	stillFull := false
	if a.target.WorkerRecovery != nil {
		_, _, stillFull = restartStorageProblem(a.target.WorkerRecovery)
	}
	// The board lives as long as the process; a closed channel only means
	// nothing will wake this wait again, which Go's watch never does.
	if !stillFull {
		slog.Info("target disk has room again; resuming relay worker recovery", "session_id", a.target.SessionID, "host", host)
		a.storageWait = nil
		a.lastRecoveryProbe = time.Time{}
		// The storage owner says the cause of the restarts that failed is
		// gone, so they say nothing about the next one: restart at once.
		a.clearRestartStreak()
		a.schedule.noLaterThan(0)
	}
}

func (a *sessionActor) handleReturned(returned ReturnedConnection) {
	if !a.lifecycle.ReturnLease(returned.LeaseID) {
		// A connection nobody holds a lease for is not ours to keep.
		closeStandalone(returned.Connection)
		return
	}
	a.harnessReadiness.LostContact()
	// A dropped lease returns no connection; `SubmitActorCommand` reconnects
	// on demand, so the drain needs no special case.
	a.connection = returned.Connection
	a.failures = 0
	if a.storeFailures == 0 {
		// During an outage the backoff of the store owns the next sync.
		a.schedule.after(sessionSyncInterval)
	}
	switch {
	case a.connection == nil:
		// The next connection repairs while it connects, if a repair is owed.
		a.repairWaiting = nil
	case a.connection.OperationalState().Execution == core.RelayExecutionStateClosed:
		// A lifecycle returns a sealed relay before it tears the worker down,
		// and no tick follows it: publish what it knows.
		a.publishConnected(a.connection.Snapshot())
	case a.retirement.Borrow():
		// The actor ends before another sync could.
	default:
		// The lessee synced the connection it borrowed, possibly while the
		// store failed, so a sync that finds nothing new proves nothing about
		// the view. Nothing is published as current until a complete sync
		// succeeds; that sync also retries a repair that a lifecycle deferred.
		a.connection.unpublished = true
		a.syncAfterEvent("lease_returned")
		if a.storeFailures == 0 && a.connection != nil {
			a.schedule.after(a.syncDelay())
		}
	}
	retiring := a.retirement.Borrow()
	for len(a.deferredSubmits) > 0 {
		deferred := a.deferredSubmits[0]
		a.deferredSubmits = a.deferredSubmits[1:]
		if retiring {
			if !deferred.Reply.Send(SubmitReply{Failure: failureOf("session target is changing")}) {
				slog.Debug("deferred submit rejection receiver was already closed", "session_id", a.target.SessionID, "operation", "submit")
			}
			continue
		}
		a.deliver(deferred)
	}
}

func (a *sessionActor) deliver(submission DeferredSubmit) {
	if _, prompt := submission.Command.(core.RelayCommandPrompt); prompt && !a.updates.SessionGate.IsClosed() {
		a.memoryPending = true
		scheduleMemorySync(&a.target, a.connection, a.memorySlot, &a.memory, &a.memoryPending)
	}
	snapshot, err := DeliverSubmit(a.controlContext(a.ctx), &a.target, &a.connection, submission, a.updates, a.syncConnection)
	switch {
	case err != nil:
		a.syncFailed(err)
	case snapshot != nil:
		a.publishConnected(*snapshot)
	}
}

func (a *sessionActor) reportLiveSyncOutcome(sessionID string, err error, coversLive bool) {
	var keepErr *keepS3SyncError
	if errors.As(err, &keepErr) {
		err = nil
	}
	a.liveLastError.report(sessionID, err, coversLive)
}

func (a *sessionActor) handleMemoryDone(taskErr error) {
	a.memory.task = nil
	if a.memory.memoryPreempted.Swap(false) {
		a.memoryPending = true
	}
	if result := a.liveResult; result != nil {
		a.liveResult = nil
		answer := async.Result[*FinalSyncReceipt]{Err: errors.New("live sync task ended without a result")}
		if value, pending, err := result.TryRecv(); !pending && err == nil {
			answer = value
		}
		reply := a.finalActive
		coversLive := a.finalCoversLive
		coveredPending := a.finalCoveredPending
		a.finalActive = nil
		a.finalCoversLive = false
		a.finalCoveredPending = nil
		if answer.Err == nil {
			a.lastKeepS3Error = ""
			if reply == nil || coversLive {
				a.liveFailures = 0
				a.liveRetryAt = time.Time{}
			}
			if reply != nil && coveredPending != nil && a.livePending == coveredPending {
				a.livePending = nil
			}
		} else if keepErr := (*keepS3SyncError)(nil); errors.As(answer.Err, &keepErr) {
			if msg := keepErr.Error(); msg != a.lastKeepS3Error {
				slog.Warn("EC2 keep S3 sync failed; retrying with backoff while the published live mirror remains intact", "session_id", a.target.SessionID, "error", msg)
				a.lastKeepS3Error = msg
			}
			if reply == nil && !isSyncCancelled(answer.Err) {
				if a.liveFailures < ^uint32(0) {
					a.liveFailures++
				}
				if a.livePending == nil {
					trigger := "keep_s3_retry"
					a.livePending = &trigger
					a.liveRetryAt = time.Now().Add(reconnectDelay(a.reconnectDelayBase(), a.liveFailures))
				}
			}
		} else if reply == nil && !isSyncCancelled(answer.Err) {
			if a.liveFailures < ^uint32(0) {
				a.liveFailures++
			}
			a.liveRetryAt = time.Now().Add(reconnectDelay(a.reconnectDelayBase(), a.liveFailures))
		} else if reply == nil && a.livePending == nil {
			// The preempted sync is still owed. It waits for the slot and the
			// connection, and beginPass discards it once the gate has closed.
			trigger := "preempted"
			a.livePending = &trigger
		}
		if reply == nil {
			// Nobody waits for the receipt: its exclusion ends here.
			if answer.Value != nil {
				answer.Value.SyncExclusion.Release()
			}
		} else {
			switch {
			case answer.Err != nil:
				reply.Send(async.Result[FinalSyncReceipt]{Err: answer.Err})
			case answer.Value == nil:
				reply.Send(async.Result[FinalSyncReceipt]{Err: errors.New("final sync produced no receipt")})
			default:
				if !reply.Send(async.Result[FinalSyncReceipt]{Value: *answer.Value}) {
					answer.Value.SyncExclusion.Release()
				}
			}
		}
	}
	if a.memory.cancel != nil {
		a.memory.cancel()
		a.memory.cancel = nil
	}
	var keepErr *keepS3SyncError
	if taskErr != nil && !errors.As(taskErr, &keepErr) {
		slog.Warn("project-memory synchronization task failed", "session_id", a.target.SessionID, "error", taskErr)
	}
}

// A final sync may need to reconnect even after automatic polling stops.
func (a *sessionActor) tickWanted() bool {
	return (a.connection == nil && len(a.finalPending) > 0) || !a.updates.SessionGate.IsClosed()
}

// handleTick syncs the connection, or reconnects it, on the schedule. It
// reports whether the actor must stop.
func (a *sessionActor) handleTick() (stop bool) {
	// Every outcome below either replaces this deadline or keeps it, so no
	// path leaves one that has already passed.
	a.schedule.after(sessionSyncInterval)
	a.lifecycle.SetRetirementRequested(a.retirement.Borrow())
	if a.lifecycle.ShouldStop() {
		return true
	}
	// The gate may have closed while the timer was armed.
	if a.lifecycle.IsLeased() || !a.tickWanted() || a.rootWriteRunning() {
		return false
	}
	var tick tickSync
	// A connect or catch-up over SSH can take far longer than the shutdown
	// grace. Retirement ends it here, as the abort after the grace would, but
	// the actor then still answers its queued submissions instead of dropping
	// their replies.
	if a.runUntilRetired(func(ctx context.Context) { tick = a.syncForTick(ctx) }) {
		a.dropConnection()
		return true
	}
	if errors.Is(tick.err, errPollingStopped) {
		return false
	}
	if tick.err == nil {
		a.tickSucceeded(tick)
		return false
	}
	return a.tickFailed(tick.err)
}

// Keep the observer off the target. Background dials reuse its spec but
// run under their own lifetime and must not pause final sync.
func (a *sessionActor) controlContext(ctx context.Context) context.Context {
	if a.updates.controlWait == nil {
		return ctx
	}
	return context.WithValue(ctx, actorControlWaitKey{}, a.updates.controlWait)
}

// tickSync is what one tick's sync produced.
type tickSync struct {
	snapshot   *core.ManagedSessionSnapshot
	observedAt time.Time
	err        error
}

func (a *sessionActor) syncForTick(ctx context.Context) (tick tickSync) {
	if len(a.finalPending) == 0 {
		ctx = context.WithValue(ctx, pollingGateKey{}, a.updates.SessionGate)
	}
	now := time.Now()
	cpuDue := !now.Before(a.nextCPURead)
	var cpuReply *async.Result[*core.SessionCpuUsage]
	reads := GuardianReadActor{
		Classifier: a.updates.GuardianStage1,
		Recorder:   a.updates.GuardianStats,
		History:    a.updates.History,
	}
	snapshot, err := syncActorConnectionReads(a.controlContext(ctx), a.updates.SessionGate, &a.target, &a.connection, &reads, cpuDue, &cpuReply, &a.repairWaiting)
	if err != nil {
		tick.err = err
		return tick
	}
	tick.observedAt = actorNow()
	if cpuDue {
		a.nextCPURead = now.Add(10 * time.Second)
		var result async.Result[*core.SessionCpuUsage]
		if cpuReply != nil {
			result = *cpuReply
		}
		var value *wiretypes.SessionCpuView
		switch {
		case result.Err == nil && result.Value != nil:
			value = &wiretypes.SessionCpuView{State: wiretypes.SessionCpuViewMeasured, Usage: *result.Value}
		case result.Err == nil:
		case IsFinalRejection(result.Err):
			var rejected *RelayRejected
			errors.As(result.Err, &rejected)
			value = &wiretypes.SessionCpuView{State: wiretypes.SessionCpuViewUnavailable, Reason: rejected.Err.Message}
		default:
			tick.err = result.Err
			return tick
		}
		a.updates.PublishCPU(a.target.SessionID, value)
	}
	tick.snapshot = snapshot
	return tick
}

func (a *sessionActor) tickSucceeded(tick tickSync) {
	id := a.target.SessionID
	a.syncCompleted()
	if a.unreachable {
		a.unreachable = false
		if a.unreachableWarned {
			a.unreachableWarned = false
			slog.Info("session worker is reachable again", "session_id", id)
		} else {
			slog.Debug("session worker is reachable again", "session_id", id)
		}
	}
	a.integrityWarned = false
	a.recoverAfterParkRefusal = false
	a.failures = 0
	a.recoveryWaiting = nil
	// The worker has answered on one connection for the whole wait its last
	// restart earned, so it stays up. The first sync on a connection, or one
	// inside that wait, proves nothing: a worker that connects and then dies
	// again must keep backing off.
	now := time.Now()
	switch generation := a.connectionGeneration(); {
	case generation == 0:
	case generation != a.reachableGeneration:
		a.reachableGeneration, a.reachableSince = generation, now
	case a.launch.attempted.count > 0 && now.Sub(a.reachableSince) >= a.restartCooldown():
		a.clearRestartStreak()
	}
	var cause string
	var failed bool
	if _, installed := a.updates.HarnessFailure.Get(); installed {
		cause, failed = a.harnessReadiness.ObserveWorker(tick.observedAt, a.connection.ProtocolVersion(), a.connection.OperationalState())
	} else {
		slog.Warn("harness failure handler is missing; waiting for a later successful sync", "session_id", id)
		a.harnessReadiness.LostContact()
	}
	a.storageWait = nil
	a.schedule.after(a.syncDelay())
	if tick.snapshot != nil {
		PublishView(id, client.ManagedSessionView{
			Snapshot:             tick.snapshot,
			Connected:            true,
			ConnectionGeneration: a.connectionGeneration(),
		}, a.viewTx, a.updates)
		a.connection.unpublished = false
	}
	if failed {
		a.recordHarnessFailure(cause)
	}
}

// recordHarnessFailure reports the worker's terminal harness failure to the
// handler, bound to the record's lifecycle revision.
func (a *sessionActor) recordHarnessFailure(cause string) {
	id := a.target.SessionID
	applied, err := func() (bool, error) {
		failure, err := captureHarnessFailure(a.ctx, &a.target, cause, a.connection.OperationalState().HarnessPreparationFailed())
		if err != nil {
			return false, err
		}
		if failure == nil {
			return false, nil
		}
		// Installed once before actors start. Await the guarded write here.
		// Current workers have already stopped accepting readiness; only old
		// workers rely on the legacy clock.
		handler, ok := a.updates.HarnessFailure.Get()
		if !ok {
			return false, errors.New("harness failure handler is missing")
		}
		return handler(a.ctx, id, *failure)
	}()
	switch {
	case err == nil:
		a.lastHarnessFailureError = ""
		if applied {
			a.harnessReadiness.Applied()
		} else {
			// Another owner has the record, or it moved on: that is expected.
			slog.Debug("harness failure rejected by lifecycle or record revision; retrying after a later successful sync", "session_id", id)
		}
	case harnessFailureWriteStopped(err):
		// Shutdown or a daemon handoff stopped the write; a later sync or the
		// next daemon retries it. A real error afterwards still warns.
		a.lastHarnessFailureError = ""
		slog.Debug("harness failure write stopped by shutdown or handoff; retrying after a later successful sync", "session_id", id, "error", err.Error())
	case err.Error() != a.lastHarnessFailureError:
		// One WARN per error until the write succeeds or the error changes.
		a.lastHarnessFailureError = err.Error()
		slog.Warn("could not record harness failure; retrying after a later successful sync", "session_id", id, "error", err.Error())
	default:
		slog.Debug("harness failure write still fails; retrying after a later successful sync", "session_id", id, "error", err.Error())
	}
}

// harnessFailureWriteStopped is whether the harness failure write failed
// because this daemon is shutting down or handing off, which is expected.
func harnessFailureWriteStopped(err error) bool {
	if errors.Is(err, context.Canceled) || core.IsRuntimeShuttingDown(err) {
		return true
	}
	refusal, ok := core.RefusalOf(err)
	if !ok {
		return false
	}
	code, ok := refusal.Code()
	return ok && code == core.HandoffRefusalCode
}

// syncConnection connects the actor's session or syncs it completely, for a
// command. An outage of the store has begun or ended when it returns.
func (a *sessionActor) syncConnection(ctx context.Context) (*core.ManagedSessionSnapshot, error) {
	if a.rootWriteRunning() {
		return nil, &RelayJobDeferred{Reason: RelayJobReconnecting}
	}
	snapshot, err := syncActorConnectionWithRepair(a.controlContext(ctx), a.updates.SessionGate, &a.target, &a.connection, &a.repairWaiting)
	if err != nil {
		a.syncFailed(err)
		return nil, err
	}
	a.syncCompleted()
	return snapshot, nil
}

// syncFailed starts an outage of the store when that is what ended a sync, and
// reports whether it did. The worker was not found missing: its connection
// stays and nothing recovers it. But the view is no longer current, so it says
// what failed instead of being connected. Any other failure is for the caller,
// and shows nothing about the store. During an outage only the tick retries, on
// its own backoff, so no command can put that off.
func (a *sessionActor) syncFailed(err error) bool {
	if !storeEndedSync(err) {
		return false
	}
	id := a.target.SessionID
	if a.storeFailures == 0 {
		slog.Warn("the daemon's store fails; retrying the session sync until it works", "session_id", id, "worker_connected", a.connection != nil, "error", err)
		a.storeFailures = 1
		a.schedule.backOffForOutage(reconnectDelay(a.reconnectDelayBase(), a.storeFailures))
	}
	a.harnessReadiness.LostContact()
	a.updates.PublishCPU(id, nil)
	a.publishFailure(&wiretypes.ViewError{Kind: wiretypes.ViewErrorKindStoreFailed, Message: err.Error()})
	return true
}

// syncCompleted ends an outage of the store. Only a complete sync shows that
// the store works again: a submission's catch-up skips the read of the worker's
// restart. The view is current again even when the worker had nothing new.
func (a *sessionActor) syncCompleted() {
	// A complete sync, including one requested by a command, proves the
	// worker answers. Only tickSucceeded measures sustained uptime.
	a.launch.confirm()
	a.recoveryDetail = l10n.Message{}
	if a.probeErrorStreak > 0 {
		a.probeErrorStreak = 0
		a.lastRecoveryProbe = time.Time{}
	}
	if a.storeFailures == 0 {
		return
	}
	a.storeFailures = 0
	a.schedule.endOutage()
	slog.Info("the daemon's store works again", "session_id", a.target.SessionID)
	a.publishConnected(a.connection.Snapshot())
}

// tickFailed handles a failed tick: the connection is lost, and the actor
// decides whether to wait, to recover the worker or to retire. It reports
// whether the actor must stop.
func (a *sessionActor) tickFailed(err error) (stop bool) {
	id := a.target.SessionID
	outage := a.storeFailures
	if a.syncFailed(err) {
		if outage > 0 {
			a.storeFailures = saturatingAddU32(outage, 1)
			a.schedule.backOffForOutage(reconnectDelay(a.reconnectDelayBase(), a.storeFailures))
		}
		slog.Debug("session sync could not use the daemon's store", "session_id", id, "consecutive_failures", a.storeFailures, "error", err)
		return false
	}
	verification, unverified := RelayEventVerificationFailure(err)
	var superseded *store.ProjectionSupersededError
	switch {
	case errors.As(err, &superseded):
		a.harnessReadiness.LostContact()
		a.dropConnection()
		a.updates.PublishCPU(id, nil)
		slog.Debug("projection connection superseded", "session_id", id, "error", err)
		a.schedule.after(a.reconnectDelayBase())
		return false
	case RelayJobDeferredMarks(err):
		a.harnessReadiness.LostContact()
		a.dropConnection()
		slog.Debug("waiting for the lifecycle owner to finish worker startup", "session_id", id, "error", err.Error())
		a.schedule.after(a.reconnectDelayBase())
		return false
	}
	a.applyRecoveryUpdate()
	a.harnessReadiness.LostContact()
	// A verification failure on an established connection carries no
	// snapshot (the connect that opened it is long past), but the
	// connection's own snapshot — durable projection, hello build, last
	// synced Status — is still here for free. The next tick reconnects
	// through connectStandaloneInner, which carries a fresh one.
	if unverified && a.connection != nil && verification.Snapshot == nil {
		snapshot := a.connection.Snapshot()
		verification.Snapshot = &snapshot
	}
	a.dropConnection()
	a.updates.PublishCPU(id, nil)
	a.failures = saturatingAddU32(a.failures, 1)
	// A projection integrity failure repeats on every retry, so report it at
	// once rather than waiting for the unreachable threshold. A verification
	// failure is deterministic the same way, but it is not an integrity
	// failure: the worker is alive, and transport recovery must not run.
	integrity := ProjectionIntegrityFailure(err) && !unverified
	deterministic := integrity || unverified
	if deterministic {
		// The worker answered this sync, so a cause recorded for a stopped
		// launch is no longer true.
		a.recoveryDetail = l10n.Message{}
	}
	if !a.unreachable {
		a.unreachable = true
		slog.Debug("session worker connection lost", "session_id", id, "error", err.Error())
	} else {
		slog.Debug("session relay sync retry failed", "session_id", id, "consecutive_failures", a.failures, "error", err.Error())
	}
	// This is a snapshot for logging, not an admission to act.
	if (!a.unreachableWarned || (deterministic && !a.integrityWarned)) &&
		(deterministic || !a.retirement.Borrow()) &&
		reachabilityWarnable(a.ctx, a.updates.SessionGate, id, deterministic, func(ctx context.Context) (durableOutcome, bool) {
			return durableSessionOutcome(ctx, id)
		}) &&
		(deterministic || !a.retirement.Borrow()) {
		if unverified {
			slog.Warn("session worker events failed verification", "session_id", id, "ordinal", verification.Ordinal, "error", err.Error())
		} else {
			slog.Warn("session worker is unreachable", "session_id", id, "projection_integrity", integrity, "error", err.Error())
		}
		a.unreachableWarned = true
		a.integrityWarned = a.integrityWarned || deterministic
	}
	recoveryEligible := !deterministic &&
		a.failures >= unreachableFailureThreshold &&
		WorkerConnectNeedsRestart(err)
	recoveryDue := func() bool {
		return recoveryEligible && a.recoveryWaiting == nil && a.target.WorkerRecovery != nil && a.recoveryProbeCooledDown()
	}
	// A restart writes to the worker root, workspace and profile home. While
	// the storage owner says one of those filesystems is full, recovery waits
	// for that to change instead of retrying into the same failure.
	_, problem, storageFull := a.storageProblem(deterministic)
	if unverified {
		// Deterministic on the first failure: no unreachable threshold, and
		// the snapshot carries this connection's build and Status so the
		// daemon can replace the worker once it is idle.
		a.publishUnverifiedFailure(verification, err)
	} else if integrity {
		a.publishFailure(&wiretypes.ViewError{Kind: wiretypes.ViewErrorKindProjectionIntegrity, Message: err.Error()})
	} else if a.failures >= unreachableFailureThreshold {
		// Holders can change without admission opening. Observe them only for
		// display; the gate wake still decides when recovery can try again.
		var waiting *core.RecoveryRefusal
		if a.recoveryWaiting != nil && a.target.WorkerRecovery != nil && !storageFull {
			waiting = a.updates.SessionGate.BackgroundRefusal(id, a.recoveryWaiting.kind)
		}
		switch {
		case storageFull:
			a.publishFailure(viewUnreachable(storageWaitDetail(problem)))
		case waiting != nil:
			a.publishRecoveryWait(waiting)
		case recoveryEligible && a.target.WorkerRecovery != nil && !a.recoveryDetail.IsZero():
			a.publishUnreachable(a.recoveryDetail)
		case recoveryDue():
			a.publishUnreachable(l10n.Msg("The relay worker is unreachable. Checking whether it is still running."))
		default:
			a.publishUnreachable(l10n.Msg("The relay worker is unreachable. Retrying the connection."))
		}
		if a.updates.SessionUnreachable != nil {
			if notify, ok := a.updates.SessionUnreachable.Get(); ok && notify != nil {
				go notify(id)
			}
		}
	}
	// A session whose record has reached a terminal state is never coming
	// back on this actor. Without this the actor reconnects to a socket that
	// will never exist for as long as the daemon runs, logging a failure
	// every backoff period (#1078).
	if a.failures >= unreachableFailureThreshold {
		if outcome, known := durableSessionOutcome(a.ctx, id); known && TerminalForReconnect(outcome.State) {
			slog.Info("session reached a terminal state; retiring its relay actor", "session_id", id, "state", outcome.State)
			// A parked session's worker was stopped on purpose; it is
			// not unreachable.
			if outcome.State == core.SessionStateParked {
				return true
			}
			if outcome.Cause != nil {
				slog.Debug("session ended during relay recovery", "session_id", id, "error", *outcome.Cause)
			}
			a.publishUnreachable(l10n.Msg("The session ended as %s.", outcome.State.EndWords()))
			return true
		}
	}
	// The durable outcome lookup above can yield while the manager publishes
	// a newer recovery plan.
	a.applyRecoveryUpdate()
	host, problem, storageFull := a.storageProblem(deterministic)
	switch {
	case storageFull:
		// One WARN per wait: the wait ends when the disk has room, a sync
		// succeeds or the recovery plan changes, and any of those clears it.
		if a.storageWait == nil || *a.storageWait != host {
			slog.Warn("relay worker is unreachable on a full disk; waiting for space before recovery", "session_id", id, "host", host, "error", err.Error())
		} else {
			slog.Debug("relay worker is still unreachable on a full disk", "session_id", id, "host", host)
		}
		a.storageWait = &host
		a.schedule.after(reconnectDelay(a.reconnectDelayBase(), a.failures))
	case recoveryDue():
		a.recoverWorker(err)
	default:
		a.schedule.after(reconnectDelay(a.reconnectDelayBase(), a.failures))
	}
	_ = problem
	return false
}

// recoveryProbeCooledDown is whether the last worker liveness probe is old
// enough to run another, or a restart the last probe deferred is now due.
func (a *sessionActor) recoveryProbeCooledDown() bool {
	// The same curve starts at the ordinary probe interval for streak zero.
	if a.lastRecoveryProbe.IsZero() || time.Since(a.lastRecoveryProbe) >= restartCooldownFor(a.probeErrorStreak) {
		return true
	}
	return a.probeErrorStreak == 0 && a.launch.attempted.count > 0 && a.lastRecoveryProbe.Before(a.restartDueAt()) && a.restartDue()
}

// restartCooldown doubles for each automatic launch attempt.
func (a *sessionActor) restartCooldown() time.Duration {
	return restartCooldownFor(uint32(a.launch.attempted.count))
}

// restartCooldownFor is the wait after the streak-th attempt in a row.
func restartCooldownFor(streak uint32) time.Duration {
	return backoff(workerRestartCooldown, max(streak, 1)-1, workerRestartBackoffCeiling)
}

func (a *sessionActor) restartDueAt() time.Time {
	return a.launch.attempted.at.Add(a.restartCooldown())
}

// restartDue is whether recovery may launch a replacement now.
func (a *sessionActor) restartDue() bool {
	return a.launch.attempted.count == 0 || !time.Now().Before(a.restartDueAt())
}

// A plan change discards unconfirmed starts. The confirmed count and
// the time it was earned must move together to preserve its deadline.
type backoffStreak struct {
	count int
	at    time.Time
}

func (s *backoffStreak) advance(at time.Time) {
	s.count++
	s.at = at
}

type launchBackoff struct {
	attempted, confirmed backoffStreak
	launchPendingConfirm bool
}

func (l *launchBackoff) record(acknowledged bool) {
	l.attempted.advance(time.Now())
	l.launchPendingConfirm = true
	if acknowledged {
		l.confirm()
	}
}

// A sync after a lost acknowledgement confirms only the latest attempt.
// Its cooldown runs from dispatch, however late the worker answered.
func (l *launchBackoff) confirm() {
	if l.launchPendingConfirm {
		l.confirmed.advance(l.attempted.at)
		l.launchPendingConfirm = false
	}
}

func (l *launchBackoff) changePlan() {
	l.attempted = l.confirmed
	l.launchPendingConfirm = false
}

func (a *sessionActor) clearRestartStreak() {
	a.launch = launchBackoff{}
	a.probeErrorStreak = 0
	a.lastBackoffWarnExit = ""
	a.recoveryDetail = l10n.Message{}
}

// restartHistory describes a launch a probe found stopped. An unsuccessful
// attempt alone is no evidence the worker ever ran.
func (a *sessionActor) restartHistory(exit l10n.Message) l10n.Message {
	wait := restartWaitText(a.restartCooldown())
	if a.launch.confirmed.count != a.launch.attempted.count {
		return l10n.Msg("Automatic recovery will retry %s after the last attempt (%s).", wait, restartCause(exit))
	}
	times := l10n.Msg("an automatic restart")
	if a.launch.attempted.count > 1 {
		times = l10n.Msg("%d automatic restarts in a row", a.launch.attempted.count)
	}
	return l10n.Msg("The relay worker is unreachable after %s (%s). The next automatic restart is due %s after the last one.",
		times, restartCause(exit), wait)
}

// Only the client-facing exit record belongs here, never the transport error.
func restartCause(exit l10n.Message) l10n.Message {
	if exit.IsZero() {
		return l10n.Msg("it left no exit record")
	}
	return l10n.Msg("last cause: %s", exit)
}

// Restart waits are whole minutes from the 60 second base.
func restartWaitText(wait time.Duration) l10n.Message {
	if wait%time.Minute != 0 {
		return l10n.Msg("%s", wait.String())
	}
	minutes := int(wait / time.Minute)
	return l10n.CountMsg(minutes, "%d minute", "%d minutes", minutes)
}

// storageProblem is the host and sentence of the full disk holding this
// session's recovery back, when it has one.
func (a *sessionActor) storageProblem(integrity bool) (host string, problem string, full bool) {
	if integrity || a.failures < unreachableFailureThreshold || a.target.WorkerRecovery == nil {
		return "", "", false
	}
	return restartStorageProblem(a.target.WorkerRecovery)
}

// saturatingAddU32 is u32::saturating_add.
func saturatingAddU32(value, add uint32) uint32 {
	if value > ^uint32(0)-add {
		return ^uint32(0)
	}
	return value + add
}

// A failed start command can still leave a confirmed launch. Retain
// the confirmation for a plan change and the retry time for the view.
func (a *sessionActor) recordRecoveryFailure(err error) time.Duration {
	var wait time.Duration
	step := l10n.Msg("automatic relay worker recovery failed")
	if startErr := workerStartFailure(err); startErr != nil {
		a.probeErrorStreak = 0
		a.launch.record(startErr.Accepted)
		wait = a.restartCooldown()
		step = l10n.Msg("the relay worker start command failed")
	} else {
		a.probeErrorStreak = saturatingAddU32(a.probeErrorStreak, 1)
		a.lastRecoveryProbe = time.Now()
		wait = restartCooldownFor(a.probeErrorStreak)
		var guidance l10n.Message
		if refusal, ok := workerstaging.WindowsWorkerPinRefusal(err); ok {
			guidance = refusal.Sentence()
		} else if errors.Is(err, workerstaging.ErrWindowsWorkerLivenessUnknown) {
			guidance = l10n.Msg("%s", workerstaging.ErrWindowsWorkerLivenessUnknown)
		}
		if !guidance.IsZero() {
			a.recoveryDetail = l10n.Msg("%s Mjolnir will try again %s after the last attempt.", guidance, restartWaitText(wait))
			return wait
		}
	}
	a.recoveryDetail = l10n.Msg("The relay worker is unreachable (%s). Mjolnir will try again %s after the last attempt.", step, restartWaitText(wait))
	return wait
}

// recoverWorker probes the unreachable worker and restarts it when it is
// proved dead (or, when the failure allows, unresponsive), and publishes what
// it found.
func (a *sessionActor) recoverWorker(cause error) {
	id := a.target.SessionID
	a.lastRecoveryProbe = time.Now()
	plan := *a.target.WorkerRecovery
	restartUnresponsive := WorkerConnectAllowsLiveRestart(cause)
	slog.Debug("relay worker is unreachable; probing it before recovery", "session_id", id, "error", cause.Error())
	// Subscribe before deciding, so a release between refusal and the next
	// event-loop iteration cannot be lost.
	_, _ = a.ownerChanges.WaitFor(a.ctx, func([]string) bool { return true })
	var offer DeadWorkerPark
	if !a.recoverAfterParkRefusal && a.updates.DeadWorkerPark != nil {
		offer, _ = a.updates.DeadWorkerPark.Get()
	}
	outcome, err := RecoverWorkerForSession(a.ctx, a.updates.SessionGate, plan, restartUnresponsive, a.restartDue(), &id, offer)
	// This result supersedes any cause the previous probe found.
	a.recoveryDetail = l10n.Message{}
	if err != nil {
		wait := a.recordRecoveryFailure(err)
		slog.Debug("automatic relay worker recovery failed", "session_id", id, "error", err, "retry_after", wait)
		a.publishUnreachable(a.recoveryDetail)
		a.schedule.after(reconnectDelay(a.reconnectDelayBase(), a.failures))
		return
	}
	switch outcome.Kind {
	case WorkerRecoveryOutcomeKindOfferPark:
		// No recovery admission or worker permit remains. A refusal gives the
		// next recovery its normal restart path even if the stored facts persist.
		a.recoverAfterParkRefusal = outcome.park(a.ctx)
		a.lastRecoveryProbe = time.Time{}
		a.schedule.after(a.reconnectDelayBase())
	case WorkerRecoveryOutcomeKindRestartedDead, WorkerRecoveryOutcomeKindRestartedUnresponsive, WorkerRecoveryOutcomeKindRedispatchedPending:
		a.recoverAfterParkRefusal = false
		a.failures = 0
		a.launch.record(true)
		recovery := l10n.Msg("Mjolnir confirmed the relay worker had stopped and restarted it.")
		if outcome.Kind == WorkerRecoveryOutcomeKindRestartedUnresponsive {
			recovery = l10n.Msg("The relay worker was running but unresponsive, so Mjolnir restarted it.")
		} else if outcome.Kind == WorkerRecoveryOutcomeKindRedispatchedPending {
			recovery = l10n.Msg("The worker had not accepted its launch, so Mjolnir started it again.")
		}
		if a.launch.attempted.count > 1 {
			cooldown := a.restartCooldown()
			attempt := l10n.Msg("automatic recovery attempt %d", a.launch.attempted.count)
			if a.launch.confirmed.count == a.launch.attempted.count {
				attempt = l10n.Msg("automatic restart %d in a row", a.launch.attempted.count)
			}
			recovery = l10n.Msg("%s This was %s (%s). If it stops again, the next automatic restart comes %s after this one.",
				recovery, attempt, restartCause(outcome.ExitCause), restartWaitText(cooldown))
			exit := outcome.ExitCause.English()
			if cooldown > restartCooldownFor(uint32(a.launch.attempted.count-1)) || exit != a.lastBackoffWarnExit {
				a.lastBackoffWarnExit = exit
				slog.Warn("automatic relay worker recovery needed repeated attempts; backing off", "session_id", id, "attempts", a.launch.attempted.count, "restarts", a.launch.confirmed.count, "next_restart_after", cooldown, "exit", exit)
			} else {
				slog.Debug("automatic relay worker recovery staying at backoff ceiling", "session_id", id, "attempts", a.launch.attempted.count, "restarts", a.launch.confirmed.count, "next_restart_after", cooldown, "exit", exit)
			}
		}
		a.publishUnreachable(recovery)
		a.schedule.after(a.reconnectDelayBase())
	case WorkerRecoveryOutcomeKindRestartDeferred:
		exit := outcome.ExitCause
		a.recoveryDetail = a.restartHistory(exit)
		slog.Debug("relay worker needs a restart; waiting for the restart backoff", "session_id", id, "restarts", a.launch.confirmed.count, "exit", exit)
		a.publishUnreachable(a.recoveryDetail)
		a.schedule.after(reconnectDelay(a.reconnectDelayBase(), a.failures))
	case WorkerRecoveryOutcomeKindHarnessStartupFailed:
		// Committed Error removes this actor from the desired targets.
		a.schedule.after(reconnectDelay(a.reconnectDelayBase(), a.failures))
	case WorkerRecoveryOutcomeKindStorageFull:
		slog.Warn("relay worker stopped on a full disk; waiting for space before restarting it", "session_id", id, "host", outcome.Host, "error", cause.Error())
		a.publishFailure(viewUnreachable(storageWaitDetail(outcome.Problem)))
		host := outcome.Host
		a.storageWait = &host
		a.schedule.after(reconnectDelay(a.reconnectDelayBase(), a.failures))
	case WorkerRecoveryOutcomeKindAlive:
		slog.Debug("relay transport failed but the worker is alive; leaving it running", "session_id", id)
		a.publishUnreachable(l10n.Msg("The relay worker is still alive. Retrying the connection without restarting it."))
		a.schedule.after(reconnectDelay(a.reconnectDelayBase(), a.failures))
	case WorkerRecoveryOutcomeKindStarting:
		slog.Debug("relay worker is still starting; leaving it running", "session_id", id)
		a.publishUnreachable(l10n.Msg("The relay worker is still restoring its state. Waiting for it to finish."))
		a.schedule.after(reconnectDelay(a.reconnectDelayBase(), a.failures))
	case WorkerRecoveryOutcomeKindMoveOwnsBoot:
		slog.Debug("Move recovery owns the pending worker start; leaving it", "session_id", id)
		a.publishUnreachable(l10n.Msg("Move is starting the worker. Waiting for it to finish."))
		a.schedule.after(reconnectDelay(a.reconnectDelayBase(), a.failures))
	case WorkerRecoveryOutcomeKindAdmissionRefused:
		a.recoveryWaiting = outcome.AdmissionRefused
		refusal := a.recoveryWaiting.refusal
		slog.Debug("worker recovery waiting for admission", "session_id", id, "holders", refusal.Holders)
		a.publishRecoveryWait(refusal)
		a.lastRecoveryProbe = time.Time{}
		a.schedule.after(reconnectDelay(a.reconnectDelayBase(), a.failures))
	case WorkerRecoveryOutcomeKindSuppressed:
		slog.Info("automatic worker recovery suppressed by durable lifecycle or target change", "session_id", id)
		// Suppression performed no probe. Retry recovery on the next
		// backed-off reconnect when ownership permits.
		a.lastRecoveryProbe = time.Time{}
		// Only the desired-target owner retires this actor. Exiting here
		// makes reconciliation respawn it with a fresh failure count,
		// bypassing reconnect backoff.
		a.schedule.after(reconnectDelay(a.reconnectDelayBase(), a.failures))
	case WorkerRecoveryOutcomeKindTargetMissing, WorkerRecoveryOutcomeKindWorkspaceMissing:
		detail := outcome.TargetMissing
		if outcome.Kind == WorkerRecoveryOutcomeKindWorkspaceMissing {
			// Every viewer reads the detail, so it names no path; this line
			// keeps the path in the daemon log, which the trace it points to
			// shows.
			slog.Warn("worker working directory is missing", "session_id", id, "path", outcome.WorkspaceMissing)
			detail = WorkspaceMissingDetail(id)
		}
		for _, pending := range a.finalPending {
			pending.reply.Send(async.Result[FinalSyncReceipt]{Err: fmt.Errorf("the session's target is missing; %s", detail)})
		}
		a.finalPending = nil
		a.livePending = nil
		failure := &wiretypes.ViewError{Kind: wiretypes.ViewErrorKindTargetMissing, Message: detail}
		if outcome.Kind == WorkerRecoveryOutcomeKindWorkspaceMissing {
			snapshot := a.viewTx.Borrow().Snapshot
			PublishView(id, client.ManagedSessionView{Snapshot: snapshot, Error: failure, WorkspaceMissing: true}, a.viewTx, a.updates)
		} else {
			a.publishFailure(failure)
		}
	}
	// Refusal, suppression and a park offer clear the probe timestamp.
	// Only a completed probe ends a run of probe errors.
	if !a.lastRecoveryProbe.IsZero() {
		a.probeErrorStreak = 0
	}
}

// WorkspaceMissingDetail is what the actor reports when its worker's working
// directory is missing. Whether Resume can rebuild the directory depends on a
// recovery copy, which the daemon learns only when it records the loss, so
// this names no remedy; RecordedWorkspaceMissingDetail does. Every viewer
// reads it, so it names no path; the trace shows the daemon log's warning,
// which does.
func WorkspaceMissingDetail(sessionID string) string {
	return fmt.Sprintf("the worker working directory is missing; run `%s` on the computer that runs Mjolnir to see which directory is missing", core.MjCommand("trace --session "+sessionID))
}

// RecordedWorkspaceMissingDetail words the remedy the store chose when it
// recorded the failure. Only the trace may reveal the missing path.
func RecordedWorkspaceMissingDetail(sessionID string, recovery store.WorkspaceRecovery) string {
	var detail string
	switch recovery {
	case store.WorkspaceAttached:
		detail = "the attached directory is missing; restore it at its original path, then resume the session"
	case store.WorkspaceBorrowed:
		detail = "the worker working directory is missing; this sub-agent works in its parent's checkout, so Resume cannot rebuild the directory for it; restore the parent's checkout before you resume this sub-agent, or ask the parent session to start a new sub-agent to continue its work"
	case store.WorkspaceFromCopy:
		detail = "the worker working directory is missing; the session has a recovery copy, so Resume can try to rebuild the directory from it"
	case store.WorkspaceUnrecoverable:
		detail = "the worker working directory is missing, and the session has no recovery copy to rebuild it from"
	}
	return fmt.Sprintf("%s; run `%s` on the computer that runs Mjolnir to see which directory is missing", detail, core.MjCommand("trace --session "+sessionID))
}

// isClearContext is whether command asks to clear the conversation, as a
// command or as a prompt that is the /clear context command.
func isClearContext(command core.RelayCommand) bool {
	switch command := command.(type) {
	case core.RelayCommandClearContext:
		return true
	case core.RelayCommandPrompt:
		kind, _, ok := core.ContextCommandOf(command.Prompt)
		return ok && kind == core.ContextCommandClear
	default:
		return false
	}
}

func isContinuation(command core.RelayCommand) bool {
	switch command.(type) {
	case core.RelayCommandContinueAuthorizedWork, core.RelayCommandResumeAfterQuota:
		return true
	default:
		return false
	}
}

const reservedForLifecycle = "session is reserved for a lifecycle operation"

// handleCommand handles one command to the actor. It reports whether the
// actor must stop.
func (a *sessionActor) handleCommand(command ActorCommand) (stop bool) {
	id := a.target.SessionID
	a.applyRecoveryUpdate()
	a.handledCommand = true
	a.lifecycle.SetRetirementRequested(a.retirement.Borrow())
	if !a.lifecycle.AcceptsNewWork() {
		slog.Debug("rejecting relay operation while session target changes", "session_id", id, "operation", ActorCommandOperationName(command))
		if job, ok := command.(ActorCommandRelayJob); ok {
			a.credentialsOwed = a.credentialsOwed || job.Job.WakeWhenUsable()
			job.Job.Refuse(&RelayJobDeferred{Reason: RelayJobTargetChanging})
		} else {
			ActorCommandReject(command, id, "session target is changing")
		}
		return false
	}
	if current := a.viewTx.Borrow(); current.Error != nil && current.Error.Kind == wiretypes.ViewErrorKindTargetMissing {
		// A lifecycle lease may attach to a worker it explicitly restored;
		// its returned connection clears this view.
		allowed := false
		if lease, ok := command.(ActorCommandLease); ok {
			switch lease.Mode.(type) {
			case LeaseModeNormal, LeaseModeIdleSuspend:
				allowed = true
			default:
			}
		}
		if !allowed {
			ActorCommandReject(command, id, current.Error.Message)
			return false
		}
	}
	switch command := command.(type) {
	case ActorCommandTriggerLiveSync:
		if len(a.finalPending) == 0 {
			trigger := command.Trigger
			a.livePending = &trigger
			a.liveRetryAt = time.Time{}
		}
	case ActorCommandFinalLiveSync:
		command.wait.transition(finalWaitQueued)
		a.finalPending = append(a.finalPending, pendingFinalSync{
			wait:         command.wait,
			ctx:          command.Context,
			trigger:      command.Trigger,
			repositories: command.Repositories,
			prior:        command.Prior,
			validation:   command.validation,
			historyOnly:  command.HistoryOnly,
			reply:        command.Reply,
		})
		// Only this actor starts ordinary publication. Until this queue is
		// empty it schedules the first final request, even across reconnects.
		command.selection.Release()
	case ActorCommandSubmit:
		a.handleSubmit(command)
	case ActorCommandSync:
		a.handleSyncCommand(command)
	case ActorCommandReviewer:
		a.handleReviewer(command)
	case ActorCommandRespondElicitation:
		a.handleRespondElicitation(command)
	case ActorCommandInstallPromptContext:
		a.handleInstallPromptContext(command)
	case ActorCommandRelayJob:
		// The actor alone decides when its connection is free; a job never
		// opens or reopens one.
		if a.lifecycle.ActiveLease != nil {
			a.credentialsOwed = a.credentialsOwed || command.Job.WakeWhenUsable()
			command.Job.Refuse(&RelayJobDeferred{Reason: RelayJobLeased})
			return false
		}
		if a.connection == nil {
			if job, ok := command.Job.(*syncGithubTokenJob); ok && job.writeRoot != nil && !a.rootWriteRunning() {
				if failure := a.viewTx.Borrow().Error; failure != nil && failure.Kind == wiretypes.ViewErrorKindUnreachable {
					a.startRootWrite(job)
					return false
				}
			}
			a.credentialsOwed = a.credentialsOwed || command.Job.WakeWhenUsable()
			command.Job.Refuse(&RelayJobDeferred{Reason: RelayJobReconnecting})
			return false
		}
		// A job whose exchange broke the connection leaves it to the next
		// sync, which reconnects like any other failure.
		command.Job.Run(a.controlContext(a.ctx), a.connection.Client)
	case ActorCommandStopBackgroundTask:
		a.handleStopBackgroundTask(command)
	case ActorCommandLease:
		a.handleLease(command)
	}
	return false
}

// A lifecycle operation may still own the worker between relay leases.
// Decide on the actor without waiting, then keep admission through cleanup.
func (a *sessionActor) startRootWrite(job *syncGithubTokenJob) {
	if job.started != nil && !job.started.Send(struct{}{}) {
		return
	}
	const label = "session GitHub token refresh"
	admission, refusal := a.updates.SessionGate.TryEnterForeground(job.sessionID, label, core.LifecycleOriginPerson)
	if refusal != nil {
		job.reply.Send(fmt.Errorf("%s deferred: %v", label, refusal.Holders))
		return
	}
	// The session reservation excludes recovery. Only the daemon gate can
	// keep a handoff from interrupting a write the next daemon cannot replay.
	upgradeHold, err := core.UpgradeActivityUnlessDraining(label)
	if err != nil {
		admission.Release()
		job.reply.Send(err)
		return
	}
	ctx, cancel := context.WithCancel(a.ctx)
	a.rootWrite.cancel = cancel
	a.rootWrite.reply = job.reply
	a.rootWrite.task = core.Spawn(func() error {
		defer upgradeHold.Release()
		defer cancel()
		defer admission.Release()
		return job.writeRoot(ctx, admission)
	})
}

// A command can win selection over a completed task. Reap it before
// deciding whether the connection may be used again.
func (a *sessionActor) rootWriteRunning() bool {
	if a.rootWrite.task == nil {
		return false
	}
	select {
	case <-a.rootWrite.task.Done():
		a.joinRootWrite()
		return false
	default:
		return true
	}
}

func (a *sessionActor) joinRootWrite() {
	err, joinErr := a.rootWrite.task.Join(context.WithoutCancel(a.ctx))
	reply := a.rootWrite.reply
	a.rootWrite = rootWriteTask{}
	reply.Send(errors.Join(err, joinErr))
	a.schedule.noLaterThan(0)
}

func (a *sessionActor) handleSubmit(command ActorCommandSubmit) {
	id := a.target.SessionID
	reject := func(message string) {
		command.Reply.Send(SubmitReply{Failure: failureOf(message)})
	}
	if MoveRefusesCommand(id, command.Command) {
		reject("session is moving; keep the draft and retry after Move finishes")
		return
	}
	if a.lifecycle.IsLeased() && isClearContext(command.Command) {
		reject("/clear requires an idle session; a lifecycle operation is running")
		return
	}
	if a.lifecycle.IsLeased() && isContinuation(command.Command) {
		reject("automatic continuation cancelled by lifecycle operation")
		return
	}
	submission := DeferredSubmit{QueuedAt: command.QueuedAt, CommandID: command.CommandID, Command: command.Command, Reply: command.Reply}
	if a.lifecycle.IsLeased() {
		// A checkpoint or other lifecycle operation owns the connection. Hold
		// the prompt instead of rejecting it and deliver it when the lease
		// comes back.
		if len(a.deferredSubmits) >= deferredSubmitCapacity {
			reject("session lifecycle queue is full; request was not accepted")
			return
		}
		a.deferredSubmits = append(a.deferredSubmits, submission)
		return
	}
	a.deliver(submission)
}

// answeredFailureLevel is the level at which the actor logs a failure that it
// also returns to its caller. While the daemon's own store fails, every retry
// fails the same way, so only the caller that owns the retries reports it. The
// tick owns the retries of a sync that nobody waits for.
func answeredFailureLevel(err error) slog.Level {
	if store.IsLocalFailure(err) {
		return slog.LevelDebug
	}
	return slog.LevelWarn
}

func (a *sessionActor) handleSyncCommand(command ActorCommandSync) {
	id := a.target.SessionID
	if a.lifecycle.IsLeased() {
		slog.Debug("rejecting sync while session is leased", "session_id", id, "operation", "sync")
		if !command.Reply.Send(&RelayJobDeferred{Reason: reservedForLifecycle}) {
			slog.Debug("sync rejection receiver was already closed", "session_id", id, "operation", "sync")
		}
		return
	}
	err := a.syncAndPublish(a.ctx)
	if err != nil {
		slog.Log(a.ctx, answeredFailureLevel(err), "explicit relay synchronization failed", "session_id", id, "operation", "sync", "error", err)
	}
	if !command.Reply.Send(err) {
		slog.Debug("sync result receiver was already closed", "session_id", id, "operation", "sync")
	}
}

func (a *sessionActor) handleReviewer(command ActorCommandReviewer) {
	id := a.target.SessionID
	slog.Debug("review actor queue completed", "session_id", id, "elapsed_ms", time.Since(command.QueuedAt).Milliseconds())
	if a.lifecycle.IsLeased() || MoveOwnsSession(id) {
		// A lifecycle operation owns the connection, and a reviewer action
		// is not worth deferring: the user is waiting on its answer now.
		slog.Debug("rejecting a reviewer action while the session is leased", "session_id", id, "operation", command.Action.OperationName())
		if !command.Reply.Send(async.Result[client.ReviewerOutcome]{Err: errors.New(reservedForLifecycle)}) {
			slog.Debug("reviewer rejection receiver was already closed", "session_id", id, "operation", "reviewer")
		}
		return
	}
	// Git capture must not occupy the primary's relay. Reuse its connection
	// across captures and baseline updates.
	key := reviewerKeyOf(command.Role)
	cached, ok := a.reviewerConnections[key]
	if !ok {
		cached = &cachedRelayClient{}
		a.reviewerConnections[key] = cached
	}
	finished, tail := async.NewOneshot[struct{}]()
	previous := a.reviewerTails[key]
	a.reviewerTails[key] = tail
	target := a.target
	cancelled := a.reviewerContext
	queuedAt := time.Now()
	a.reviewerTasks.Spawn(a.ctx, func(ctx context.Context) struct{} {
		// The operation ends with the lifecycle change that cancels the
		// reviewers, or with this task.
		operation, cancel := context.WithCancel(cancelled)
		defer cancel()
		stop := context.AfterFunc(ctx, cancel)
		defer stop()
		defer finished.Drop()
		if previous != nil {
			// The previous operation of this role ends by dropping its sender.
			_, _ = previous.Recv(operation)
		}
		slog.Debug("review role queue completed", "session_id", target.SessionID, "elapsed_ms", time.Since(queuedAt).Milliseconds())
		RunReviewerOperation(operation, target, command.Role, command.Action, command.Reply, cached)
		return struct{}{}
	})
}

func (a *sessionActor) handleRespondElicitation(command ActorCommandRespondElicitation) {
	a.relayOperation("respond_elicitation", "relay elicitation response failed", "elicitation result receiver was already closed", command.Reply,
		func(ctx context.Context) error {
			return a.connection.RespondElicitation(ctx, command.ElicitationID, command.Response)
		})
}

func (a *sessionActor) handleStopBackgroundTask(command ActorCommandStopBackgroundTask) {
	if a.lifecycle.IsLeased() {
		command.Reply.Send(errors.New(reservedForLifecycle))
		return
	}
	if strings.HasPrefix(command.BackgroundTaskID, "native-agent:") && MoveOwnsSession(a.target.SessionID) {
		command.Reply.Send(errors.New("session is moving; retry after Move finishes"))
		return
	}
	a.relayOperation("stop_background_task", "relay background task stop failed", "background task stop result receiver was already closed", command.Reply,
		func(ctx context.Context) error {
			return a.connection.StopBackgroundTask(ctx, command.BackgroundTaskID)
		})
}

// relayOperation runs one request on the connection after a sync, publishes
// the snapshot it leaves, drops a connection a failure left in doubt and
// answers reply with the failure.
func (a *sessionActor) relayOperation(operation string, failed string, receiverClosed string, reply *async.OneshotSender[error], request func(ctx context.Context) error) {
	id := a.target.SessionID
	if a.lifecycle.IsLeased() {
		slog.Debug("rejecting a relay operation while session is leased", "session_id", id, "operation", operation)
		if !reply.Send(errors.New(reservedForLifecycle)) {
			slog.Debug("relay operation rejection receiver was already closed", "session_id", id, "operation", operation)
		}
		return
	}
	err := func() error {
		if _, err := a.syncConnection(a.ctx); err != nil {
			return err
		}
		if a.connection == nil {
			return errors.New("relay is disconnected")
		}
		err := request(a.controlContext(a.ctx))
		a.syncFailed(err)
		return err
	}()
	switch {
	case err == nil:
		a.publishConnected(a.connection.Snapshot())
	case !IsFinalRejection(err):
		dropConnectionAfter(err, &a.connection)
	}
	if client.IsElicitationNotPending(err) {
		// Expected: another client's answer reached the worker first.
		slog.Debug("elicitation had already ended", "session_id", id, "operation", operation)
	} else if err != nil {
		slog.Log(a.ctx, answeredFailureLevel(err), "relay operation failed", "detail", failed, "session_id", id, "operation", operation, "error", err)
	}
	if !reply.Send(err) {
		slog.Debug("relay operation result receiver was already closed", "detail", receiverClosed, "session_id", id, "operation", operation)
	}
}

func (a *sessionActor) handleInstallPromptContext(command ActorCommandInstallPromptContext) {
	id := a.target.SessionID
	if a.lifecycle.IsLeased() {
		command.Reply.Send(errors.New(reservedForLifecycle))
		return
	}
	var snapshot core.ManagedSessionSnapshot
	err := func() error {
		commandID, err := core.NewCommandID("prompt-context")
		if err != nil {
			return err
		}
		ctx := a.controlContext(a.ctx)
		if _, err := SubmitActorCommand(ctx, a.updates.SessionGate, &a.target, &a.connection, commandID, core.RelayCommandInstallPromptContext{Text: command.Text}, a.syncConnection); err != nil {
			return err
		}
		if a.connection == nil {
			return errors.New("relay is disconnected")
		}
		synced, err := a.connection.Sync(ctx)
		a.syncFailed(err)
		snapshot = synced
		return err
	}()
	if err == nil {
		a.publishConnected(snapshot)
	} else {
		if submissionDropsConnection(err) {
			a.dropConnection()
		}
		if IsSubmissionFenced(err) {
			slog.Debug("prompt context submission fenced", "session_id", id, "error", err)
		} else {
			slog.Log(a.ctx, answeredFailureLevel(err), "installing relay prompt context failed", "session_id", id, "operation", "install_prompt_context", "error", err)
		}
		err = errors.New(err.Error())
	}
	if !command.Reply.Send(err) {
		slog.Debug("prompt context result receiver was already closed", "session_id", id, "operation", "install_prompt_context")
	}
}

// idleSuspendBarrierTimeout matches IDLE_WORKER_RESERVATION_TIMEOUT.
const idleSuspendBarrierTimeout = 30 * time.Second

func (a *sessionActor) handleLease(command ActorCommandLease) {
	// A return can arrive after nextEvent's priority check but before its
	// select chooses this command. Apply it at the ownership decision too.
	for {
		returned, ok, _ := a.releases.TryRecv()
		if !ok {
			break
		}
		a.handleReturned(returned)
	}
	id := a.target.SessionID
	admission, reply, mode := command.Admission, command.Reply, command.Mode
	activated := false
	// The admission ends with the command unless the actor keeps it for the
	// lease it grants.
	defer func() {
		if !activated {
			admission.Release()
		}
	}()
	// Cancelled callers must not create relay work behind the request that is
	// currently holding the actor.
	if reply.IsClosed() {
		return
	}
	if a.rootWriteRunning() {
		reply.Send(async.Result[*ManagedSessionLease]{Err: &RelayJobDeferred{Reason: RelayJobReconnecting}})
		return
	}
	_, normal := mode.(LeaseModeNormal)
	suspend, idleSuspend := mode.(LeaseModeIdleSuspend)
	if !normal && !a.lifecycle.IsLeased() && !a.reviewerTasks.IsEmpty() {
		var refusal error = SessionNotIdle{}
		if idleSuspend {
			refusal = core.InterruptSuspendRefusalf("cannot suspend: session has a review in progress; retry later or pass --interrupt")
		}
		if !reply.Send(async.Result[*ManagedSessionLease]{Err: refusal}) {
			slog.Debug("idle lease requester disconnected", "session_id", id)
		}
		return
	}
	if a.lifecycle.IsLeased() {
		slog.Error("owner granted conflicting session relay leases", "session_id", id,
			"requested", admission.Label, "active", a.lifecycle.ActiveLease.Admission.Label)
		if !reply.Send(async.Result[*ManagedSessionLease]{Err: errors.New("session already has a lifecycle operation")}) {
			slog.Debug("lease rejection receiver was already closed", "session_id", id, "operation", "lease")
		}
		return
	}
	if unverifiedMode, ok := mode.(LeaseModeIdleReplacementUnverified); ok {
		activated = a.leaseUnverified(command, unverifiedMode)
		return
	}
	if _, err := a.syncConnection(a.ctx); err != nil {
		dropConnectionAfter(err, &a.connection)
		slog.Log(a.ctx, answeredFailureLevel(err), "could not sync before leasing the session", "session_id", id, "error", err)
		if !reply.Send(async.Result[*ManagedSessionLease]{Err: err}) {
			slog.Debug("lease requester disconnected", "session_id", id)
		}
		return
	}
	// The caller may have gone away during synchronization. Keep the
	// connection here without reserving a lease.
	if reply.IsClosed() {
		return
	}
	// Decide before taking the control channel or cancelling reviewers. A
	// stale idle observation must not hold steering.
	if replacement, ok := mode.(LeaseModeIdleReplacement); ok &&
		func() bool {
			idleContext := core.NewIdleContext(replacement.Harness, replacement.Replacement)
			return !a.connection.OperationalState().IdleFor(&idleContext).IsIdle()
		}() {
		if !reply.Send(async.Result[*ManagedSessionLease]{Err: SessionNotIdle{}}) {
			slog.Debug("idle lease requester disconnected", "session_id", id)
		}
		return
	}
	if idleSuspend {
		if a.connection.ProtocolVersion() < core.RelayAtomicSuspendProtocol {
			reply.Send(async.Result[*ManagedSessionLease]{Err: core.InterruptSuspendRefusalf("cannot suspend atomically: worker predates atomic suspend refusal; restart or upgrade the worker, or pass --interrupt")})
			return
		}
		_, busy, err := a.connection.ReserveSuspendIdle(a.controlContext(a.ctx), suspend.CommandID)
		switch {
		case err != nil:
			a.dropConnection()
			reply.Send(async.Result[*ManagedSessionLease]{Err: err})
			return
		case busy != nil:
			reply.Send(async.Result[*ManagedSessionLease]{Err: core.InterruptSuspendRefusalf("cannot suspend: %s; retry later or pass --interrupt", busy)})
			return
		}
		held, failure := a.holdIdleSuspend(reply, suspend.CommandID)
		if !held {
			a.dropConnection()
			if failure != nil {
				reply.Send(async.Result[*ManagedSessionLease]{Err: failure})
			}
			return
		}
		if reply.IsClosed() {
			a.dropConnection()
			return
		}
	}
	a.cancelReviewers()
	a.connection.StopObserving(a.ctx)
	connection := a.connection
	a.connection = nil
	// The reply owns the return guard too: cancellation after send but
	// before receive cannot strand the actor.
	// suspend.CommandID is empty for every other lease mode.
	if a.grantLease(command, connection, false, suspend.CommandID, core.RelayCursor{}) {
		activated = true
		return
	}
	// The caller is gone: the connection comes back, unreserved.
	if idleSuspend {
		closeStandalone(connection)
	} else {
		a.connection = connection
	}
}

// grantLease hands connection to a lease requester under a fresh lease id
// and activates the lease. It reports whether the lease activated; when the
// requester is gone the caller decides what becomes of its connection.
// See ManagedSessionLease for the barrier fields.
func (a *sessionActor) grantLease(command ActorCommandLease, connection *StandaloneSession, unverified bool, barrierCommandID string, barrierReadyCursor core.RelayCursor) bool {
	id := a.target.SessionID
	leaseID := a.nextLeaseID
	if a.nextLeaseID++; a.nextLeaseID == 0 {
		a.nextLeaseID = 1
	}
	lease := &ManagedSessionLease{SessionID: id, LeaseID: &leaseID, Connection: connection, Releases: command.Returns, Unverified: unverified, BarrierCommandID: barrierCommandID, BarrierReadyCursor: barrierReadyCursor, target: a.target}
	if !unverified {
		view, updates, generation := a.viewTx, a.updates, connection.ConnectionGeneration()
		lease.publish = func(snapshot core.ManagedSessionSnapshot) {
			PublishView(id, client.ManagedSessionView{Snapshot: &snapshot, Connected: true, ConnectionGeneration: generation}, view, updates)
		}
	}
	if command.Reply.Send(async.Result[*ManagedSessionLease]{Value: lease}) {
		a.lifecycle.ActivateLease(leaseID, command.Admission)
		return true
	}
	slog.Debug("lease requester disconnected", "session_id", id)
	lease.LeaseID = nil
	return false
}

// leaseUnverified grants an idle-replacement lease for a worker whose
// events failed verification, without syncing them. When the actor's own
// connection syncs again the lease is an ordinary one; otherwise the actor
// drops it and opens a bare client (hello and Status only, no attach),
// checks the build and idleness, and takes the worker's atomic ReserveIdle
// hold on that client. The lease then owns the only connection: while it is
// out the actor's ticks stand down (IsLeased), so no reconnect races the
// hold, and the client stays open until the lease is replaced or dropped.
// Busy, refused, unsupported, or already-current all defer: nothing on this
// path ever stops a worker on a Status snapshot alone.
func (a *sessionActor) leaseUnverified(command ActorCommandLease, mode LeaseModeIdleReplacementUnverified) (activated bool) {
	id := a.target.SessionID
	reply := command.Reply
	notIdle := func() bool {
		if !reply.Send(async.Result[*ManagedSessionLease]{Err: SessionNotIdle{}}) {
			slog.Debug("idle lease requester disconnected", "session_id", id)
		}
		return false
	}
	fail := func(err error) bool {
		if !reply.Send(async.Result[*ManagedSessionLease]{Err: err}) {
			slog.Debug("lease requester disconnected", "session_id", id)
		}
		return false
	}
	// One requester-scoped context for the whole exchange: the requester
	// leaving (its context ending drops the reply receiver in
	// leaseConnectionFor) cancels every blocking call below — connect,
	// Status, seed, ReserveIdle, barrier wait — instead of leaving the
	// actor occupied across their deadlines or reserving a worker nobody
	// is waiting for any more.
	reqCtx, cancelReq := context.WithCancel(a.ctx)
	watcherDone := make(chan struct{})
	go func() {
		defer close(watcherDone)
		select {
		case <-reply.Closed():
			cancelReq()
		case <-reqCtx.Done():
		}
	}()
	defer func() {
		cancelReq()
		<-watcherDone
	}()
	if a.connection != nil {
		// A requester that leaves mid-sync cancels it; the failure branch
		// then drops the interrupted connection and returns unanswered.
		if _, err := a.syncConnection(reqCtx); err == nil {
			idleContext := core.NewIdleContext(mode.Harness, mode.Replacement)
			if !a.connection.OperationalState().IdleFor(&idleContext).IsIdle() {
				return notIdle()
			}
			a.cancelReviewers()
			a.connection.StopObserving(a.ctx)
			connection := a.connection
			a.connection = nil
			if a.grantLease(command, connection, false, "", core.RelayCursor{}) {
				return true
			}
			a.connection = connection
			return false
		} else {
			if storeEndedSync(err) {
				// The worker was not found missing: its connection stays, and
				// a bare one would only hide that the store fails.
				return fail(err)
			}
			slog.Debug("sync before unverified lease failed; opening a bare connection", "session_id", id, "error", err)
			a.dropConnection()
		}
	}
	if reply.IsClosed() {
		return false
	}
	controlCtx := a.controlContext(reqCtx)
	client, err := ConnectRelayClient(controlCtx, &a.target.Spec, id)
	if err != nil {
		if reply.IsClosed() {
			return false
		}
		return fail(err)
	}
	status, err := client.Status(controlCtx)
	if err != nil {
		client.Close()
		if reply.IsClosed() {
			return false
		}
		return fail(err)
	}
	if workerBuildIsCurrent(client.WorkerBuild()) {
		// Replacing this build with itself changes nothing; the next sync
		// steps past unreadable history instead.
		client.Close()
		return notIdle()
	}
	idleContext := core.NewIdleContext(mode.Harness, mode.Replacement)
	if !status.IdleFor(&idleContext).IsIdle() {
		client.Close()
		return notIdle()
	}
	// ReserveIdle exists since protocol 21 (the same gate the workspace
	// lease's reserve uses). Older workers defer forever on this path and
	// are replaced by ordinary means.
	if client.ProtocolVersion() < 21 {
		client.Close()
		return notIdle()
	}
	// Seed the barrier wait before reserving: the digest must name the
	// state the worker served before this reservation existed, so the
	// barrier's publication is itself the change that wakes the wait.
	seedDigest, seedOrdinal := "", status.LatestOrdinal
	if core.RelayRequestSupportedAt(core.RelayRequestWaitForChange{AfterOrdinal: 0}, client.ProtocolVersion()) {
		digest, ordinal, seedErr := seedUnverifiedWait(controlCtx, client)
		if seedErr != nil {
			client.Close()
			if reply.IsClosed() {
				return false
			}
			return fail(seedErr)
		}
		seedDigest, seedOrdinal = digest, ordinal
	}
	commandID, err := core.NewCommandID("worker-upgrade-unverified")
	if err != nil {
		client.Close()
		return fail(err)
	}
	// The worker refuses a replacement nobody asked for while a session
	// terminal's shell is live; the mode says which kind this is.
	reserved, err := client.ReserveIdle(controlCtx, commandID, mode.Replacement.Unrequested())
	if err != nil || !reserved {
		slog.Debug("unverified worker idle reservation refused; upgrade deferred", "session_id", id, "error", err)
		client.Close()
		if reply.IsClosed() {
			return false
		}
		return notIdle()
	}
	// An accepted ReserveIdle is not yet the reservation: the worker holds
	// the barrier only once it publishes CheckpointReady for this command.
	// Wait for that publication without attaching events, then recheck
	// idleness behind the holding barrier — the same gate the synced
	// reservation path applies. The caller's reservation timeout bounds
	// the wait by dropping its reply, which the loop observes.
	readyCursor, err := a.waitUnverifiedBarrierReady(controlCtx, client, &status, commandID, idleContext, reply, seedDigest, seedOrdinal)
	if err != nil {
		// Dropping the connection releases the barrier.
		client.Close()
		if errors.Is(err, errLeaseRequesterGone) {
			return false
		}
		slog.Debug("unverified worker barrier did not become idle-holding; upgrade deferred", "session_id", id, "error", err)
		return notIdle()
	}
	if reply.IsClosed() {
		client.Close()
		return false
	}
	a.cancelReviewers()
	lifetime, cancelLifetime := context.WithCancel(context.Background())
	connection := &StandaloneSession{
		connectionGeneration: nextConnectionGeneration(),
		Client:               client,
		Operational:          core.NewSharedSnapshot(status),
		historyJobs:          async.NewJoinSet[core.HistoryResult](),
		historyActive:        map[string]async.AbortHandle{},
		historyFailed:        map[string]struct{}{},
		guardianJobs:         async.NewJoinSet[core.GuardianReviewResult](),
		guardianActive:       map[string]struct{}{},
		lifetime:             lifetime,
		cancelLifetime:       cancelLifetime,
	}
	if a.grantLease(command, connection, true, commandID, readyCursor) {
		return true
	}
	closeStandalone(connection)
	return false
}

// errLeaseRequesterGone marks a lease wait the requester abandoned (its
// reply dropped, or this actor ending): the caller closes the connection
// without answering.
var errLeaseRequesterGone = errors.New("lease requester disconnected")

// errUnverifiedNotHolding marks a ready barrier behind which the worker
// still has work in flight.
var errUnverifiedNotHolding = errors.New("worker is not idle behind its barrier")

// waitUnverifiedBarrierReady waits until status publishes a ready
// checkpoint barrier for commandID, then rechecks idleness with the
// holding-barrier context, mirroring the synced reservation path. It
// observes state with Status calls only — WaitForChange wakes it where
// the protocol supports it, and a short poll covers older workers — and
// never attaches events. On success *status holds the ready state and
// the returned cursor is its published ready cursor.
// seedUnverifiedWait returns the position the first barrier wait carries,
// seeded the same way native-session readiness seeds its waits
// (ReadinessObservation): the digest over the state exactly as the worker
// served it. A digest recomputed over a Status() result would include the
// negotiated protocol version the daemon stamps onto it, which the
// worker's own hash excludes, so every wait would wake at once.
func seedUnverifiedWait(ctx context.Context, client *RelayClient) (string, uint64, error) {
	_, position, err := client.ReadinessObservation(ctx)
	if err != nil {
		return "", 0, err
	}
	if position == nil {
		return "", 0, errors.New("worker supports wait_for_change but served no readiness position")
	}
	return position.Digest, position.Ordinal, nil
}

func (a *sessionActor) waitUnverifiedBarrierReady(waitCtx context.Context, client *RelayClient, status *core.RelayOperationalState, commandID string, idleContext core.IdleContext, reply *async.OneshotSender[async.Result[*ManagedSessionLease]], seedDigest string, seedOrdinal uint64) (core.RelayCursor, error) {
	waitForChange := core.RelayRequestSupportedAt(core.RelayRequestWaitForChange{AfterOrdinal: 0}, client.ProtocolVersion())
	observedOrdinal := seedOrdinal
	digest := seedDigest
	for {
		if CheckpointBarrierReadyOn(status, commandID) {
			holding := idleContext.HoldingBarrier()
			if status.IdleFor(&holding).IsIdle() {
				return *status.CheckpointReady, nil
			}
			return core.RelayCursor{}, errUnverifiedNotHolding
		}
		if reply.IsClosed() || waitCtx.Err() != nil {
			return core.RelayCursor{}, errLeaseRequesterGone
		}
		if waitForChange {
			change, err := client.WaitForChange(waitCtx, observedOrdinal, &digest)
			if err != nil {
				if waitCtx.Err() != nil || reply.IsClosed() {
					return core.RelayCursor{}, errLeaseRequesterGone
				}
				return core.RelayCursor{}, err
			}
			// The worker's own digest carries the wait from here; never
			// recompute it over a stamped Status result. A wake that
			// changes nothing (a queue-only wake) would repeat at once,
			// so pace it like the poll fallback.
			queueOnlyWake := change.StateDigest == digest && change.LatestOrdinal == observedOrdinal &&
				(change.SubagentQueueChanged || change.GuardianQueueChanged)
			digest = change.StateDigest
			if queueOnlyWake {
				select {
				case <-waitCtx.Done():
					return core.RelayCursor{}, errLeaseRequesterGone
				case <-time.After(25 * time.Millisecond):
				}
			}
		} else {
			select {
			case <-waitCtx.Done():
				return core.RelayCursor{}, errLeaseRequesterGone
			case <-time.After(25 * time.Millisecond):
			}
		}
		next, err := client.Status(waitCtx)
		if err != nil {
			if waitCtx.Err() != nil || reply.IsClosed() {
				return core.RelayCursor{}, errLeaseRequesterGone
			}
			return core.RelayCursor{}, err
		}
		*status = next
		observedOrdinal = next.LatestOrdinal
	}
}

// workerBuildIsCurrent is whether a hello build is the build this process
// would install.
func workerBuildIsCurrent(build *string) bool {
	return build != nil && *build == core.WorkerBuildID()
}

// holdIdleSuspend waits for the worker to reach its checkpoint barrier with
// the suspend reservation held. held is false when it must not lease: failure
// is then what to tell the requester, or nil when the requester is gone.
func (a *sessionActor) holdIdleSuspend(reply *async.OneshotSender[async.Result[*ManagedSessionLease]], commandID string) (held bool, failure error) {
	ctx := a.controlContext(a.ctx)
	deadline := time.Now().Add(idleSuspendBarrierTimeout)
	for {
		if reply.IsClosed() {
			return false, nil
		}
		snapshot, err := a.connection.Sync(ctx)
		if err != nil {
			a.syncFailed(err)
			return false, err
		}
		operational := snapshot.Operational.Get()
		ready := operational.Execution == core.RelayExecutionStateClosed ||
			(operational.CheckpointBarrier != nil && *operational.CheckpointBarrier == commandID && operational.CheckpointReady != nil)
		_, busy, err := a.connection.ReserveSuspendIdle(ctx, commandID)
		switch {
		case err != nil:
			return false, err
		case busy != nil:
			return false, core.InterruptSuspendRefusalf("cannot suspend: %s; retry later or pass --interrupt", busy)
		case ready:
			return true, nil
		}
		if !time.Now().Before(deadline) {
			return false, errors.New("idle suspend reservation timed out waiting for worker checkpoint barrier; worker was left running")
		}
		select {
		case <-reply.Closed():
			return false, nil
		case <-time.After(25 * time.Millisecond):
		case <-a.ctx.Done():
			return false, a.ctx.Err()
		}
	}
}

// cancelReviewers cancels the reviewer operations and forgets their
// connections, which the lease's owner may be about to replace.
func (a *sessionActor) cancelReviewers() {
	a.reviewerCancel()
	a.reviewerContext, a.reviewerCancel = context.WithCancel(a.ctx)
	a.clearReviewerConnections()
}

// clearReviewerConnections closes the cached reviewer connections once the
// operation using each has ended.
func (a *sessionActor) clearReviewerConnections() {
	for key, cached := range a.reviewerConnections {
		go cached.closeWhenIdle()
		delete(a.reviewerConnections, key)
	}
	clear(a.reviewerTails)
}

// closeWhenIdle closes the cached connection after the operation holding it
// ends (Rust drops the last reference).
func (c *cachedRelayClient) closeWhenIdle() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.client != nil {
		c.client.Close()
		c.client = nil
	}
}

// shutdown ends the actor: its sync tasks, reviewers and connection, and
// every request it will never answer.
func (a *sessionActor) shutdown() {
	if a.rootWrite.task != nil {
		a.rootWrite.cancel()
		a.joinRootWrite()
	}
	id := a.target.SessionID
	a.workerReports.stop()
	a.updates.CredentialWakes.InvalidateProfile(id)
	// Retirement cancels the sync; the task keeps the slot until all
	// already-started blocking filesystem work has completed.
	if a.memory.cancel != nil {
		a.memory.cancel()
	}
	a.projection.Close()
	if task := a.memory.task; task != nil {
		live := a.liveResult
		go func() {
			if _, err := task.Join(context.Background()); err != nil {
				slog.Warn("retired synchronization task failed", "error", err)
			}
			if live != nil {
				if value, pending, err := live.TryRecv(); !pending && err == nil && value.Value != nil {
					value.Value.SyncExclusion.Release()
				}
			}
		}()
	}
	// The retired task can still deliver a receipt to the cleanup above.
	if a.finalActive != nil {
		a.finalActive.Send(async.Result[FinalSyncReceipt]{Err: errors.New("session manager stopped")})
		a.finalActive = nil
	}
	for _, pending := range a.finalPending {
		pending.reply.Send(async.Result[FinalSyncReceipt]{Err: errors.New("session manager stopped")})
	}
	a.finalPending = nil
	if a.connection != nil {
		a.connection.cancelGuardianJobs()
	}
	a.reviewerCancel()
	a.clearReviewerConnections()
	// The tasks end with the cancelled context, even when the actor's own
	// context is what ended.
	waiting := context.WithoutCancel(a.ctx)
	for {
		joined, ok := a.reviewerTasks.JoinNext(waiting)
		if !ok {
			break
		}
		if joined.Err != nil && !errors.Is(joined.Err, async.ErrAborted) {
			slog.Error("reviewer operation task failed during shutdown", "session_id", id, "error", joined.Err)
		}
	}
	if connection := a.connection; connection != nil {
		a.connection = nil
		if a.ctx.Err() != nil {
			connection.Close()
		} else if err := connection.Detach(a.controlContext(a.ctx)); err != nil {
			slog.Warn("could not detach relay connection during session actor shutdown", "session_id", id, "error", err)
		}
	}
	// No caller may wait forever on a submission this actor will never
	// deliver.
	for _, deferred := range a.deferredSubmits {
		if !deferred.Reply.Send(SubmitReply{Failure: failureOf("session manager stopped")}) {
			slog.Debug("deferred submit shutdown receiver was already closed", "session_id", id, "operation", "submit")
		}
	}
	a.deferredSubmits = nil
	// The actor's lease admission ends with the actor. A connection a lease
	// holder returns later finds the channel closed.
	if lease := a.lifecycle.ActiveLease; lease != nil {
		a.lifecycle.ActiveLease = nil
		lease.Admission.Release()
	}
	a.releases.Close()
	for {
		returned, ok, _ := a.releases.TryRecv()
		if !ok {
			break
		}
		closeStandalone(returned.Connection)
	}
	// Close and drain only after relay cleanup finishes so `ReconcileActors`
	// does not see a closed queue and spawn a replacement before detach ends.
	// A submission or relay job still queued never reached the relay; Close on
	// the queue also runs this if the actor panics mid-cleanup.
	a.commands.CloseAndDrain()
}

// DeliverSubmit submits one relay command and catches the projection up to it.
// It returns the snapshot that leaves, or the failure of the catch-up; both
// are nil without one. Live and deferred submissions share this path so both
// report identical results. See SubmitActorCommand for sync.
func DeliverSubmit(ctx context.Context, target *sessiontypes.RelaySessionTarget, connection **StandaloneSession, submission DeferredSubmit, updates CoalescedUpdateSender, sync actorSync) (*core.ManagedSessionSnapshot, error) {
	id := target.SessionID
	reply := submission.Reply
	if policy, ok := updates.ModelPolicies.Borrow()[id]; ok {
		var state *core.RelayOperationalState
		if *connection != nil {
			state = (*connection).OperationalState()
		}
		if refusal, refused := policy.Refusal(submission.Command, state); refused {
			reply.Send(SubmitReply{Failure: failureOf(refusal)})
			return nil, nil
		}
	}
	if MoveRefusesCommand(id, submission.Command) {
		reply.Send(SubmitReply{Failure: failureOf("session is moving; keep the draft and retry after Move finishes")})
		return nil, nil
	}
	if isContinuation(submission.Command) && reply.IsClosed() {
		return nil, nil
	}
	started := time.Now()
	slog.Debug("submission dispatched", "target", "mj_controller::latency", "session_id", id,
		"command_id", submission.CommandID, "queue_ms", float64(time.Since(submission.QueuedAt).Microseconds())/1000)
	ordinal, err := SubmitActorCommand(ctx, updates.SessionGate, target, connection, submission.CommandID, submission.Command, sync)
	slog.Debug("submission answered", "target", "mj_controller::latency", "session_id", id,
		"command_id", submission.CommandID, "elapsed_ms", float64(time.Since(started).Microseconds())/1000, "accepted", err == nil)
	var admission mailboxAdmissionDeferred
	deferred := errors.As(err, &admission)
	if err != nil && IsSubmissionFenced(err) {
		slog.Debug("relay command fenced before submission", "session_id", id,
			"command_id", submission.CommandID, "error", err.Error())
	}
	if err != nil && !deferred && !IsSubmissionFenced(err) {
		slog.Log(ctx, answeredFailureLevel(err), "relay command submission failed", "session_id", id, "operation", "submit",
			"command_id", submission.CommandID, "retryable", !IsFinalRejection(err), "error", err.Error())
	}
	if err != nil && submissionDropsConnection(err) {
		dropStandalone(connection)
	}
	// Answer the caller the moment the relay has the command. Catching the
	// local projection up to it is the expensive half and nobody waiting to
	// hear "accepted" needs it first: the caller has an ordinal, and the view
	// it would read is published below anyway.
	var answer SubmitReply
	if err == nil {
		answer = SubmitReply{Ordinal: ordinal}
	} else {
		failure := SubmitFailureOf(err)
		// A stopping actor ends its submissions, whatever its last read said.
		failure.localStore = failure.localStore && ctx.Err() == nil
		answer = SubmitReply{Failure: &failure}
	}
	if !reply.Send(answer) {
		slog.Debug("submit result receiver was already closed", "session_id", id,
			"operation", "submit", "command_id", submission.CommandID)
	}
	if err != nil {
		return nil, nil
	}
	slog.Log(ctx, slog.LevelDebug-4, "relay command accepted", "ordinal", ordinal, "command_id", submission.CommandID)
	session := *connection
	if session == nil || updates.SessionGate.IsClosed() {
		return nil, nil
	}
	// The command landed either way, so a failed catch-up is a connection
	// problem to retire rather than a failed submission: the caller has
	// already been told the relay took it.
	snapshot, err := session.Sync(context.WithValue(ctx, pollingGateKey{}, updates.SessionGate))
	if errors.Is(err, errPollingStopped) {
		return nil, nil
	}
	if err != nil {
		slog.Log(ctx, answeredFailureLevel(err), "projection could not catch up to an accepted command", "session_id", id, "operation", "submit",
			"command_id", submission.CommandID, "error", err.Error())
		dropConnectionAfter(err, connection)
		return nil, err
	}
	return &snapshot, nil
}

// NotSent: the submission failed before it was handed to the worker.
type NotSent struct{}

func (NotSent) Error() string {
	return "the command was not sent to the worker"
}

// mailboxAdmissionDeferred: mailbox admission declined before sending. The
// text is the reason the outbox logs while the event waits.
type mailboxAdmissionDeferred struct {
	reason string
}

func (e mailboxAdmissionDeferred) Error() string {
	return e.reason
}

// SubmitFailureOf is what the submitter is told. A final rejection is the
// relay's own reason, such as "/clear requires an idle session…"; the relay
// version, operation, and error code stay in the log written above (I1-12).
//
// A relay refusal is a completed round trip, so the connection is healthy.
// Dropping it would discard whatever that connection owns on the worker,
// including a checkpoint barrier a controller is still holding.
func SubmitFailureOf(err error) SubmitFailure {
	failure := SubmitFailure{Failure: clientSubmitFailure(err), submissionFenced: IsSubmissionFenced(err), localStore: store.IsLocalFailure(err)}
	var rejected *RelayRejected
	if errors.As(err, &rejected) {
		code := rejected.Err.Code
		failure.Code = &code
	}
	return failure
}

func clientSubmitFailure(err error) client.SubmitFailure {
	var notSent NotSent
	var deferred mailboxAdmissionDeferred
	if errors.As(err, &notSent) || errors.As(err, &deferred) {
		return client.SubmitFailure{Unconfirmed: false, Refused: false, Message: err.Error()}
	}
	var rejected *RelayRejected
	if errors.As(err, &rejected) && !rejected.IsRetryable() {
		return client.SubmitFailure{Unconfirmed: false, Refused: true, Message: rejected.Err.Message}
	}
	return client.SubmitFailure{Unconfirmed: true, Refused: false, Message: err.Error()}
}

// isNotNowRejection: the worker read the command and refused it because of
// its present state, saying the same command may succeed later.
func isNotNowRejection(err error) bool {
	var rejected *RelayRejected
	return errors.As(err, &rejected) && rejected.IsRetryable() && rejected.Err.Code == core.RelayErrorCodeInvalidState
}

// IsFinalRejection is whether the relay refused this request outright.
func IsFinalRejection(err error) bool {
	var rejected *RelayRejected
	return errors.As(err, &rejected) && !rejected.IsRetryable()
}

// SubmissionFenced marks a submission refused by the session's lifecycle
// before anything was sent.
type SubmissionFenced struct{}

func (SubmissionFenced) Error() string { return "submission fenced" }

// SubmissionCheckFailed marks a failure to read the durable state a
// submission decision needs. The connection was not used, so it is kept.
type SubmissionCheckFailed struct{}

func (SubmissionCheckFailed) Error() string { return "actor submission check failed" }

// submissionDropsConnection is whether a failed submission leaves the
// connection unusable.
func submissionDropsConnection(err error) bool {
	var deferred mailboxAdmissionDeferred
	var fenced SubmissionFenced
	var checkFailed SubmissionCheckFailed
	return !IsFinalRejection(err) &&
		!storeEndedSync(err) &&
		!errors.As(err, &deferred) &&
		!errors.As(err, &fenced) &&
		!errors.As(err, &checkFailed)
}

// IsSubmissionFenced is whether the lifecycle fenced this submission.
func IsSubmissionFenced(err error) bool {
	var fenced SubmissionFenced
	return errors.As(err, &fenced)
}

// submissionFenceReasonName is the Debug name of a SubmissionFenceReason.
func submissionFenceReasonName(reason core.SubmissionFenceReason) string {
	switch reason {
	case core.SubmissionFenceReasonClosingForGood:
		return "ClosingForGood"
	case core.SubmissionFenceReasonSuspending:
		return "Suspending"
	case core.SubmissionFenceReasonRestarting:
		return "Restarting"
	case core.SubmissionFenceReasonNotLive:
		return "NotLive"
	}
	panic(fmt.Sprintf("unclassified submission fence reason %d", reason))
}

func submissionFenceForSnapshot(gate *core.RecoveryGate, sessionID string, snapshot store.ActorSubmissionSnapshot, command core.RelayCommand) core.SubmissionFenceDecision {
	var activeClose *core.CloseKind
	if kind, ok := gate.CloseKind(sessionID); ok {
		activeClose = &kind
	}
	disposition := core.RecipientDispositionOf(
		snapshot.State,
		snapshot.CloseKind,
		activeClose,
		snapshot.Archived,
		snapshot.IsSubagent,
		snapshot.ResumeWithParent,
	)
	return core.SubmissionFence(disposition, activeClose, command)
}

// actorSync connects a session or syncs its connection completely. The actor's
// own one, syncConnection, also tells the owner of a store outage the result.
type actorSync func(ctx context.Context) (*core.ManagedSessionSnapshot, error)

// SubmitActorCommand hands one command to the worker. It runs sync when there
// is no connection yet, and before it delivers a mailbox event. sync works on
// the same connection.
func SubmitActorCommand(ctx context.Context, gate *core.RecoveryGate, target *sessiontypes.RelaySessionTarget, connection **StandaloneSession, commandID string, command core.RelayCommand, sync actorSync) (uint64, error) {
	var firstError *string
	for attempt := 1; attempt <= 2; attempt++ {
		var mailboxKey *string
		if mail, ok := command.(core.RelayCommandDeliverMailboxEvent); ok {
			key := mail.Event.Key
			mailboxKey = &key
		}
		fencedError := func(mailboxReason, detail string) error {
			if attempt == 1 {
				if mailboxKey != nil {
					return fmt.Errorf("%w: %w", SubmissionFenced{}, mailboxAdmissionDeferred{reason: mailboxReason})
				}
				return fmt.Errorf("%w: %w", NotSent{}, fmt.Errorf("%w: %s", SubmissionFenced{}, detail))
			}
			prior := "relay submission failed"
			if firstError != nil {
				prior = *firstError
			}
			return fmt.Errorf("%w: relay command %s fenced on reconnect (%s) after: %s", SubmissionFenced{}, commandID, detail, prior)
		}
		var activeClose *core.CloseKind
		if kind, ok := gate.CloseKind(target.SessionID); ok {
			activeClose = &kind
		}
		if decision := core.SubmissionFence(core.RecipientDispositionLive, activeClose, command); decision.Refuse {
			return 0, fencedError("session lifecycle or mailbox state prevents submission", submissionFenceReasonName(decision.Reason))
		}
		for _, beforeConnect := range []bool{true, false} {
			if beforeConnect && *connection != nil {
				continue
			}
			if !beforeConnect && (*connection == nil || mailboxKey != nil) {
				if _, err := sync(ctx); err != nil {
					// Before any send was attempted, a failure to reach the
					// worker proves the command was not delivered. Callers
					// may then retry under the same id instead of reporting a
					// possible delivery, which is what a park that stopped
					// the worker leaves behind.
					if attempt == 1 {
						return 0, fmt.Errorf("%w: %w", NotSent{}, err)
					}
					return 0, err
				}
			}
			sessionID := target.SessionID
			var key *string
			var checkCommandID string
			var checkCommand core.RelayCommand
			if !beforeConnect {
				key = mailboxKey
				checkCommandID, checkCommand = commandID, command
			}
			reading := core.SpawnBlocking(func() async.Result[store.ActorSubmissionSnapshot] {
				snapshot, err := store.ActorSubmissionCheckForCommand(sessionID, key, checkCommandID, checkCommand)
				return async.Result[store.ActorSubmissionSnapshot]{Value: snapshot, Err: err}
			})
			read, err := reading.Join(ctx)
			if err == nil {
				err = read.Err
			} else {
				err = fmt.Errorf("actor submission reader failed: %w", err)
			}
			if err != nil {
				err = fmt.Errorf("%w: %w", SubmissionCheckFailed{}, err)
				if attempt == 1 {
					return 0, fmt.Errorf("%w: %w", NotSent{}, err)
				}
				return 0, err
			}
			snapshot := read.Value
			if snapshot.Mailbox != nil {
				switch status := snapshot.Mailbox.(type) {
				case store.MailboxSubmissionStateAccepted:
					return status.Value, nil
				case store.MailboxSubmissionStatePending:
				case store.MailboxSubmissionStateDiscarded, store.MailboxSubmissionStateFailed, store.MailboxSubmissionStateUncertain:
					if attempt == 1 {
						return 0, mailboxAdmissionDeferred{reason: "session lifecycle or mailbox state prevents submission"}
					}
					prior := "relay submission failed"
					if firstError != nil {
						prior = *firstError
					}
					return 0, fmt.Errorf("relay command %s prevented by mailbox state (%s) after: %s", commandID, mailboxSubmissionStateDebug(status), prior)
				}
			}
			if snapshot.Command != nil {
				switch status := snapshot.Command.(type) {
				case store.CommandSubmissionStateAccepted:
					return status.Value, nil
				case store.CommandSubmissionStateUnverifiable:
					return 0, &RelayRejected{Err: core.RelayProtocolError{Code: core.RelayErrorCodeInvalidState, Retryable: false, Message: store.UnverifiableLegacyCommandMessage}}
				case store.CommandSubmissionStateConflict:
					return 0, &RelayRejected{Err: core.RelayProtocolError{Code: core.RelayErrorCodeInvalidRequest, Retryable: false, Message: store.CommandIDConflictMessage}}
				case store.CommandSubmissionStatePending:
				case store.CommandSubmissionStateDeliveredWithoutOrdinal:
					return 0, &RelayRejected{Err: core.RelayProtocolError{Code: core.RelayErrorCodeInvalidState, Retryable: false, Message: store.DeliveredWithoutOrdinalMessage}}
				}
			}
			if !beforeConnect && mailboxKey != nil {
				if *connection == nil {
					panic("synchronized relay connection")
				}
				if (*connection).OperationalState().ClearContextStartedAtMs != nil {
					return 0, fencedError("the worker reports a /clear in progress", "/clear in progress")
				}
			}
			if decision := submissionFenceForSnapshot(gate, target.SessionID, snapshot, command); decision.Refuse {
				return 0, fencedError("session lifecycle or mailbox state prevents submission", submissionFenceReasonName(decision.Reason))
			}
		}
		if *connection == nil {
			return 0, errors.New("relay is disconnected")
		}
		ordinal, err := (*connection).SubmitAccepted(ctx, commandID, command)
		switch {
		case err == nil:
			return ordinal, nil
		// A final rejection is a completed round trip: the relay read the
		// command and refused it, so retrying would only be refused again.
		// Reconnecting would also cancel any checkpoint barrier this
		// connection owns, which is how a controller probing for a command
		// an older worker does not understand would lose it.
		case IsFinalRejection(err):
			return 0, err
		// "Not now" is also a completed round trip: the worker read the
		// command and said its state does not allow it yet (a checkpoint
		// barrier held, a close pending). Reconnecting changes nothing
		// about that, and would drop a barrier this connection owns. The
		// caller retries the same command id.
		case isNotNowRejection(err):
			return 0, err
		}
		slog.Warn("retryable relay command failure; reconnecting", "session_id", target.SessionID, "operation", "submit",
			"command_id", commandID, "attempt", attempt, "retryable", true, "error", err.Error())
		if firstError == nil {
			detail := err.Error()
			firstError = &detail
		}
		dropStandalone(connection)
	}
	detail := "relay submission failed"
	if firstError != nil {
		detail = *firstError
	}
	return 0, fmt.Errorf("relay command %s failed after an idempotent reconnect: %s", commandID, detail)
}

// mailboxSubmissionStateDebug is the Debug form of a MailboxSubmissionState.
func mailboxSubmissionStateDebug(state store.MailboxSubmissionState) string {
	switch state := state.(type) {
	case store.MailboxSubmissionStatePending:
		return "Pending"
	case store.MailboxSubmissionStateAccepted:
		return fmt.Sprintf("Accepted(%d)", state.Value)
	case store.MailboxSubmissionStateDiscarded:
		return "Discarded"
	case store.MailboxSubmissionStateFailed:
		return fmt.Sprintf("Failed(%q)", state.Value)
	case store.MailboxSubmissionStateUncertain:
		return fmt.Sprintf("Uncertain(%q)", state.Value)
	}
	panic(fmt.Sprintf("unclassified mailbox submission state %T", state))
}

// RunReviewerOperation performs one repository capture operation on an
// independent relay connection. cached holds the connection across calls;
// ctx ending cancels the operation.
func RunReviewerOperation(ctx context.Context, target sessiontypes.RelaySessionTarget, role *string, action client.ReviewerAction, reply *async.OneshotSender[async.Result[client.ReviewerOutcome]], cached *cachedRelayClient) {
	operation := action.OperationName()
	runContext, cancelRun := context.WithCancel(ctx)
	defer cancelRun()
	// A caller that is gone no longer wants the answer.
	var replyGone atomic.Bool
	watching := make(chan struct{})
	go func() {
		defer close(watching)
		select {
		case <-reply.Closed():
			replyGone.Store(true)
			cancelRun()
		case <-runContext.Done():
		}
	}()
	result := func() async.Result[client.ReviewerOutcome] {
		if ctx.Err() != nil {
			return async.Result[client.ReviewerOutcome]{Err: errors.New("reviewer operation cancelled for session lifecycle change")}
		}
		started := time.Now()
		cached.mu.Lock()
		defer cached.mu.Unlock()
		slog.Debug("review connection lock acquired", "session_id", target.SessionID, "elapsed_ms", time.Since(started).Milliseconds())
		started = time.Now()
		// Take ownership while a request is in flight: dropping the
		// connection closes it instead of leaving a late reply available for
		// the next request to misinterpret.
		relay := cached.client
		cached.client = nil
		if relay == nil {
			connected, err := ConnectRelayClient(runContext, &target.Spec, target.SessionID)
			if err != nil {
				return async.Result[client.ReviewerOutcome]{Err: err}
			}
			relay = connected
		}
		slog.Debug("review connection ready", "session_id", target.SessionID, "elapsed_ms", time.Since(started).Milliseconds())
		started = time.Now()
		outcome, err := DriveReviewer(runContext, relay, role, action)
		slog.Debug("review worker request completed", "session_id", target.SessionID, "operation", operation,
			"elapsed_ms", time.Since(started).Milliseconds(), "success", err == nil)
		if err == nil || IsFinalRejection(err) {
			cached.client = relay
		} else {
			relay.Close()
		}
		return async.Result[client.ReviewerOutcome]{Value: outcome, Err: err}
	}()
	cancelRun()
	<-watching
	if ctx.Err() != nil && result.Err != nil {
		result.Err = errors.New("reviewer operation cancelled for session lifecycle change")
	}
	if replyGone.Load() && ctx.Err() == nil {
		return
	}
	if result.Err != nil {
		slog.Warn("reviewer action failed", "session_id", target.SessionID, "operation", operation, "error", result.Err.Error())
	}
	if !reply.Send(result) {
		slog.Debug("reviewer result receiver was already closed", "session_id", target.SessionID, "operation", operation)
	}
}

// cachedRelayClient is Rust's `Arc<tokio::sync::Mutex<Option<RelayClient>>>`:
// the reviewer's connection, locked for the length of one operation.
type cachedRelayClient struct {
	mu     sync.Mutex
	client *RelayClient
}

func DriveReviewer(ctx context.Context, relay *RelayClient, role *string, action client.ReviewerAction) (client.ReviewerOutcome, error) {
	trees := func(pairs map[string][2]string) map[string]ReviewedTree {
		converted := make(map[string]ReviewedTree, len(pairs))
		for path, pair := range pairs {
			converted[path] = ReviewedTree{Tree: pair[0], Commit: pair[1]}
		}
		return converted
	}
	switch action := action.(type) {
	case client.ReviewerActionCaptureDelta:
		capture, err := relay.CaptureReviewDelta(ctx, role, action)
		if err != nil {
			return nil, err
		}
		return client.ReviewerOutcomeDelta{Repositories: capture.Repositories, LandedRoots: capture.LandedRoots}, nil
	case client.ReviewerActionRecordReviewed:
		if err := relay.RecordReviewed(ctx, role, trees(action.Trees), action.Stacked); err != nil {
			return nil, err
		}
		return client.ReviewerOutcomeBaselineAdvanced{}, nil
	case client.ReviewerActionRecordOverridden:
		if err := relay.RecordOverridden(ctx, role, trees(action.Trees), action.Stacked); err != nil {
			return nil, err
		}
		return client.ReviewerOutcomeBaselineAdvanced{}, nil
	case client.ReviewerActionSetReviewBase:
		base, err := relay.SetReviewBase(ctx, role, action.Path, action.Commit)
		if err != nil {
			return nil, err
		}
		return client.ReviewerOutcomeReviewBaseSet{Root: base.Path, Commit: base.Commit, Tree: base.Tree, Changed: base.Changed}, nil
	case client.ReviewerActionResolveRepositories:
		roots, err := relay.ResolveRepositories(ctx, role, action.Paths)
		if err != nil {
			return nil, err
		}
		return client.ReviewerOutcomeRepositories{Roots: roots}, nil
	}
	return nil, fmt.Errorf("unknown reviewer action %T", action)
}

// syncSchedule is when the actor next syncs its relay connection.
//
// The tick sets the deadline from the outcome of its sync (and a returned
// lease restarts it); every other event may only bring it forward through
// noLaterThan. A fixed interval cannot express "slow while quiet", which is
// why this replaced one. The actor owns it.
//
// A deadline that the backoff of a store outage set stays where it is: a sync
// before it would only find the store failing again. The next deadline set by
// anything else, such as a worker's failure once the store answers, ends that.
type syncSchedule struct {
	deadline time.Time
	outage   bool
}

func syncScheduleImmediately() syncSchedule {
	return syncSchedule{deadline: time.Now()}
}

func (s *syncSchedule) after(delay time.Duration) {
	s.deadline = time.Now().Add(delay)
	s.outage = false
}

// backOffForOutage is after for the backoff of a store outage.
func (s *syncSchedule) backOffForOutage(delay time.Duration) {
	s.deadline = time.Now().Add(delay)
	s.outage = true
}

// endOutage lets events bring the deadline forward again, where it is.
func (s *syncSchedule) endOutage() {
	s.outage = false
}

func (s *syncSchedule) noLaterThan(delay time.Duration) {
	if next := time.Now().Add(delay); !s.outage && next.Before(s.deadline) {
		s.deadline = next
	}
}

// syncDelay is how long until the next sync of this connection.
//
// While the worker has work under way, its events stream in and the actor
// follows them closely; daemon-side work such as history queries is also
// delivered on these syncs. A quiet worker changes only on the daemon's own
// commands, which bring the sync forward, or on events of its own (a harness
// exit). A worker that answers change waits (protocol 58) reports those as
// they happen, so its quiet sessions sync only as often as the worker's CPU is
// read; an older worker is swept on the quiet cadence. Without the distinction
// an idle daemon made four relay round trips per session every 150 ms, over
// SSH for remote sessions (T-5). A missing connection reconnects at the fast
// cadence; the tick's failure handling owns any backoff.
func (a *sessionActor) syncDelay() time.Duration {
	switch {
	case a.connection == nil:
		return sessionSyncInterval
	case a.connection.FollowsClosely():
		return sessionSyncInterval
	case a.connection.WaitsForChanges():
		return changeWaitSyncInterval
	}
	return quietSessionSyncInterval
}

func SyncActorConnection(ctx context.Context, gate *core.RecoveryGate, target *sessiontypes.RelaySessionTarget, connection **StandaloneSession) (*core.ManagedSessionSnapshot, error) {
	var deferredRepair *core.RefusalCause
	snapshot, err := syncActorConnectionWithRepair(ctx, gate, target, connection, &deferredRepair)
	if deferredRepair != nil {
		// Standalone callers have no actor to wake on gate release. Do not
		// retain a connection whose deferred repair nobody owns.
		dropStandalone(connection)
		return nil, &RelayJobDeferred{Reason: "session gate deferred relay admission repair"}
	}
	return snapshot, err
}

func syncActorConnectionWithRepair(ctx context.Context, gate *core.RecoveryGate, target *sessiontypes.RelaySessionTarget, connection **StandaloneSession, repairWaiting **core.RefusalCause) (*core.ManagedSessionSnapshot, error) {
	var discarded *async.Result[*core.SessionCpuUsage]
	return syncActorConnectionReads(ctx, gate, target, connection, nil, false, &discarded, repairWaiting)
}

func syncActorConnectionReads(ctx context.Context, gate *core.RecoveryGate, target *sessiontypes.RelaySessionTarget, connection **StandaloneSession, actor *GuardianReadActor, cpu bool, cpuReply **async.Result[*core.SessionCpuUsage], deferredRepair **core.RefusalCause) (*core.ManagedSessionSnapshot, error) {
	var observation *store.WorkerPermit
	startupOwned := false
	if target.WorkerRecovery != nil {
		id := target.SessionID
		type admitted struct {
			permit       *store.WorkerPermit
			startupOwned bool
		}
		admitting := core.SpawnBlocking(func() async.Result[admitted] {
			// Skip ownership when this snapshot has nothing to settle.
			pending, err := store.WorkerReadinessPending(id)
			if err != nil {
				return async.Result[admitted]{Err: err}
			}
			if !pending {
				return async.Result[admitted]{}
			}
			attempt, refusal := gate.TryStart(id, core.BackgroundWorkWorkerObservation)
			if refusal != nil {
				slog.Debug("worker readiness settlement deferred", "session_id", id, "holders", refusal.Holders)
				// Only a holder that starts or replaces the worker owns this
				// durable boot and reports its launch failure; a copy or
				// credential sync does not.
				return async.Result[admitted]{Value: admitted{startupOwned: refusal.WorkerOwned}}
			}
			defer attempt.Release()
			permit, err := store.WorkerPermitAcquire(ctx, id, attempt)
			return async.Result[admitted]{Value: admitted{permit: permit}, Err: err}
		})
		joined, err := admitting.Join(ctx)
		if err != nil {
			return nil, fmt.Errorf("admit worker readiness observation: %w", err)
		}
		// Rust's `.await.context(..)??` names only the failed task above.
		if joined.Err != nil {
			return nil, joined.Err
		}
		observation, startupOwned = joined.Value.permit, joined.Value.startupOwned
	}
	defer observation.Release()
	snapshot, err := syncConnectionOnce(ctx, gate, target, connection, actor, cpu, cpuReply, deferredRepair, observation)
	if startupOwned && err != nil {
		// The lifecycle owner is already observing this durable boot and
		// reports launch failure. Keep successful readiness observations,
		// but do not mistake its not-yet-serving worker for an unexpected
		// loss.
		return nil, fmt.Errorf("%w: %w", &RelayJobDeferred{Reason: "worker startup is owned by its lifecycle operation"}, err)
	}
	return snapshot, err
}

// syncConnectionOnce connects the actor's session when it has no connection
// and syncs it otherwise.
func syncConnectionOnce(ctx context.Context, gate *core.RecoveryGate, target *sessiontypes.RelaySessionTarget, connection **StandaloneSession, actor *GuardianReadActor, cpu bool, cpuReply **async.Result[*core.SessionCpuUsage], deferredRepair **core.RefusalCause, observation *store.WorkerPermit) (*core.ManagedSessionSnapshot, error) {
	if *connection == nil {
		fresh, err := ConnectStandaloneSession(ctx, target)
		if err != nil {
			return nil, err
		}
		installed := false
		defer func() {
			if !installed {
				fresh.Close()
			}
		}()
		outcome, err := reopenSubagentAdmissionAfterMove(ctx, gate, target, fresh, observation)
		if err != nil {
			slog.Debug("could not repair sub-agent admission on relay reconnect; the next connection will retry",
				"session_id", target.SessionID, "error", err)
			return nil, fmt.Errorf("repair sub-agent admission on relay reconnect: %w", err)
		}
		// A repair that is done clears what an earlier one left owed. A busy
		// gate keeps the connection; the actor retries when the owning
		// lifecycle releases it.
		*deferredRepair = outcome.GateBusy
		if outcome.WorkerMutated {
			// Re-read the admission the repair just changed.
			if _, err := fresh.syncReads(ctx, nil, false); err != nil {
				return nil, err
			}
		}
		if actor != nil {
			fresh.SetHistoryExecutor(actor.History)
			reads, err := fresh.syncReads(ctx, actor, cpu)
			if err != nil {
				return nil, err
			}
			*cpuReply = reads.CPUReply
		}
		fresh.StartObserving(ctx, target)
		snapshot := fresh.Snapshot()
		if err := observeWorkerReadiness(ctx, target, fresh, &snapshot, observation); err != nil {
			return nil, err
		}
		if owner, ok := ctx.Value(workerReportOwnerKey{}).(*workerReportOwner); ok && fresh.Client.ProtocolVersion() >= core.RelayCrashReportsProtocol {
			page, err := fresh.Client.CrashReports(ctx, []string{}, "")
			if err != nil {
				if fresh.Client.abandoned != nil || RelayTransportDeadMarks(err) || ctx.Err() != nil {
					return nil, err
				}
				slog.Warn("could not read session worker crashes; reports remain for the next attachment", "session_id", target.SessionID, "error", err)
			}
			// Worker logs are read only on the reporting task's own
			// connection, so a slow read never holds up this attachment.
			logs := fresh.Client.ProtocolVersion() >= core.RelayWorkerLogReportsProtocol
			if len(page.Reports) != 0 || logs {
				owner.start(*target, page, logs)
			}
		}
		*connection = fresh
		installed = true
		return &snapshot, nil
	}
	current := *connection
	if *deferredRepair != nil {
		// A repair is owed on this connection: the gate was held when it was
		// connected or returned. Done clears it, and syncReads below reads
		// whatever it changed.
		outcome, err := reopenSubagentAdmissionAfterMove(ctx, gate, target, current, observation)
		if err != nil {
			return nil, fmt.Errorf("repair sub-agent admission: %w", err)
		}
		*deferredRepair = outcome.GateBusy
	}
	if actor != nil {
		current.SetHistoryExecutor(actor.History)
	}
	reads, err := current.syncReads(ctx, actor, cpu)
	if err != nil {
		return nil, err
	}
	*cpuReply = reads.CPUReply
	current.StartObserving(ctx, target)
	if current.unpublished || observation != nil {
		// Readiness can already have been published while the swap owner was
		// active. Its abandoned intent still needs completion on a quiet tick.
		snapshot := current.Snapshot()
		if err := observeWorkerReadiness(ctx, target, current, &snapshot, observation); err != nil {
			return nil, err
		}
		if current.unpublished {
			return &snapshot, nil
		}
	}
	return nil, nil
}

// admissionRepairOutcome is what one attempt to repair a worker's Move-owned
// sub-agent admission did: Done, or GateBusy.
type admissionRepairOutcome struct {
	// GateBusy is set when a lifecycle or the upgrade gate owns the worker
	// now. The actor waits for that owner to finish and retries instead of
	// dropping the connection.
	GateBusy *core.RefusalCause
	// WorkerMutated is set by Done.
	WorkerMutated bool
}

func reopenSubagentAdmissionAfterMove(ctx context.Context, gate *core.RecoveryGate, target *sessiontypes.RelaySessionTarget, connection *StandaloneSession, readinessOwner *store.WorkerPermit) (admissionRepairOutcome, error) {
	id := target.SessionID
	var owner *store.WorkerPermit
	switch core.HoldRepairAdmissionOf(connection.OperationalState().HarnessPreparationFailed(), readinessOwner != nil) {
	case core.HoldRepairAdmissionSkipFailedWorker:
		// A failed harness has no delegation service to reopen.
		return admissionRepairOutcome{}, nil
	case core.HoldRepairAdmissionExistingOwner:
		owner = readinessOwner.Clone()
	default:
		attempt, refusal := gate.TryStart(id, core.BackgroundWorkWorkerObservation)
		if refusal != nil {
			// The lifecycle owns this worker until it releases the gate.
			cause := refusal.Cause
			return admissionRepairOutcome{GateBusy: &cause}, nil
		}
		acquired, err := store.WorkerPermitAcquire(ctx, id, attempt)
		attempt.Release()
		if err != nil {
			return admissionRepairOutcome{}, err
		}
		owner = acquired
	}
	defer owner.Release()

	operational := connection.OperationalState()
	var activeHold *core.InPlaceMoveHold
	if operational.InPlaceMoveHold != nil {
		held := *operational.InPlaceMoveHold
		activeHold = &held
	}
	liveStoreID := operational.StoreID
	type inspected struct {
		queueEnabled   bool
		moveActive     bool
		releaseOrphan  *core.OrphanedInPlaceMoveHoldAction
		inspectionFail error
	}
	query := owner.Clone()
	inspecting := core.SpawnBlocking(func() inspected {
		defer query.Release()
		var found inspected
		currentMove, err := store.LoadMoveOperation(id)
		if err != nil {
			found.inspectionFail = err
			return found
		}
		if activeHold != nil {
			action := core.ClassifyOrphanedInPlaceMoveHold(activeHold, currentMove)
			found.releaseOrphan = &action
		}
		session, err := store.LoadSessionRecord(id)
		if err != nil {
			found.inspectionFail = err
			return found
		}
		if session == nil {
			return found
		}
		subagent, err := store.LoadSubagent(id)
		if err != nil {
			found.inspectionFail = err
			return found
		}
		var handback *bool
		if subagent != nil {
			value := subagent.HandbackTool
			handback = &value
		}
		var policy core.SubagentPolicy
		if session.Subagents != nil {
			policy = *session.Subagents
		}
		found.queueEnabled = WorkerSubagentQueueEnabled(&policy, session.HarnessKind, handback, true)
		// Fenced rows are the Move controller's to settle, so this sweep must
		// never release their hold.
		found.moveActive = currentMove != nil && currentMove.InPlace && (currentMove.IsActive() || currentMove.AwaitsWorkerReload())
		return found
	})
	found, err := inspecting.Join(ctx)
	if err != nil {
		return admissionRepairOutcome{}, fmt.Errorf("inspect sub-agent admission ownership: %w", err)
	}
	if found.inspectionFail != nil {
		return admissionRepairOutcome{}, found.inspectionFail
	}
	workerMutated := false
	if found.releaseOrphan != nil && liveStoreID != nil && activeHold != nil &&
		connection.ProtocolVersion() >= core.RelayInPlaceMoveProtocol {
		action := *found.releaseOrphan
		switch action.Kind {
		case core.OrphanedInPlaceMoveHoldOwnedByActiveMove:
		case core.OrphanedInPlaceMoveHoldKeepUnsettled:
			slog.Warn("keeping an in-place Move dispatch hold whose reload took effect; no active Move can settle it",
				"session_id", id, "operation_id", action.OperationID, "harness_restarted", activeHold.HarnessRestarted)
		case core.OrphanedInPlaceMoveHoldRelease:
			slog.Info("releasing orphaned in-place Move dispatch hold with no active intent",
				"session_id", id, "operation_id", action.OperationID)
			err := connection.Client.ReleaseInPlaceMoveDispatchChecked(ctx, action.OperationID, *liveStoreID, action.ExpectedHarnessRestarted)
			var rejected *RelayRejected
			switch {
			case err == nil:
				workerMutated = true
			case errors.As(err, &rejected):
				// A typed refusal is the worker's final answer.
				slog.Warn("could not release orphaned in-place Move dispatch hold on reconnect",
					"session_id", id, "operation_id", action.OperationID, "error", err)
			default:
				// A transport or timeout failure leaves this connection
				// unusable; the actor reconnects instead of keeping it.
				return admissionRepairOutcome{}, fmt.Errorf("release orphaned in-place Move dispatch hold on relay reconnect: %w", err)
			}
		}
	}
	if !found.queueEnabled || found.moveActive {
		return admissionRepairOutcome{WorkerMutated: workerMutated}, nil
	}
	if !core.RelayRequestSupportedAt(core.RelayRequestSetSubagentAdmission{Open: true}, connection.ProtocolVersion()) {
		return admissionRepairOutcome{WorkerMutated: workerMutated}, nil
	}
	err = connection.SetSubagentAdmission(ctx, true)
	var rejected *RelayRejected
	switch {
	// An older worker started without the queue has no gate to reopen.
	case errors.As(err, &rejected) && rejected.Err.Code == core.RelayErrorCodeInvalidRequest:
		return admissionRepairOutcome{WorkerMutated: workerMutated}, nil
	case err == nil:
		return admissionRepairOutcome{WorkerMutated: true}, nil
	}
	return admissionRepairOutcome{}, err
}

// observeWorkerReadiness settles the boot this snapshot completes, with the
// parked Move receipt read on the same live connection under the permit.
func observeWorkerReadiness(ctx context.Context, target *sessiontypes.RelaySessionTarget, connection *StandaloneSession, snapshot *core.ManagedSessionSnapshot, observation *store.WorkerPermit) error {
	if observation == nil || target.WorkerRecovery == nil {
		return nil
	}
	receipt, err := connection.ParkedMoveReceipt(ctx, target.SessionID)
	if err != nil {
		return fmt.Errorf("read the parked Move receipt: %w", err)
	}
	sourceTarget := target.WorkerRecovery.SourceTarget
	owner := observation.Clone()
	observed := *snapshot
	settling := core.SpawnBlocking(func() error {
		defer owner.Release()
		_, err := store.ObserveWorkerRestartOutcome(owner, sourceTarget, &observed, receipt)
		return err
	})
	err, joinErr := settling.Join(ctx)
	if joinErr != nil {
		return fmt.Errorf("settle worker restart observation: %w", joinErr)
	}
	return err
}

// ViewIsUnchanged is cheap equivalence for published views.
//
// Relay actors use the event frontier. The terminal feed also tracks changes
// to published rows independent of that frontier, such as recipient renames.
// Neither path needs to walk the transcript on each sync tick.
func ViewIsUnchanged(current *client.ManagedSessionView, next *client.ManagedSessionView) bool {
	if current.TailRevision != next.TailRevision || current.Connected != next.Connected || !core.ValueEqual(current.Error, next.Error) {
		return false
	}
	switch {
	case current.Snapshot == nil && next.Snapshot == nil:
		return true
	case current.Snapshot == nil || next.Snapshot == nil:
		return false
	}
	currentSnapshot, nextSnapshot := current.Snapshot, next.Snapshot
	currentSession, nextSession := &currentSnapshot.Materialized, &nextSnapshot.Materialized
	sameOperational := currentSnapshot.Operational.Equal(nextSnapshot.Operational, func(a, b *core.RelayOperationalState) bool {
		return core.ValueEqual(*a, *b)
	})
	return core.ValueEqual(currentSnapshot.LatestCredentialSyncSignal, nextSnapshot.LatestCredentialSyncSignal) &&
		sameOperational &&
		// Sub-agent requests/results are non-transcript projection state:
		// they come from the separate `subagents.json` poll in
		// `SyncInPlace`, not the relay event chain, so they can change while
		// every transcript scalar below stays identical. They must be
		// compared here, or a request that lands without a coincident view
		// change (e.g. one that survives a daemon restart, where the
		// tool-call ordinal is already applied) is never republished to the
		// drain and its `serve_one` waits to the socket ceiling.
		core.ValueEqual(*currentSnapshot.SubagentRequests.Get(), *nextSnapshot.SubagentRequests.Get()) &&
		core.ValueEqual(*currentSnapshot.SubagentCompletions.Get(), *nextSnapshot.SubagentCompletions.Get()) &&
		core.ValueEqual(*currentSnapshot.SubagentPeerAcceptedRequests.Get(), *nextSnapshot.SubagentPeerAcceptedRequests.Get()) &&
		core.ValueEqual(currentSnapshot.SubagentQueueError, nextSnapshot.SubagentQueueError) &&
		currentSession.SessionID == nextSession.SessionID &&
		currentSession.AppliedEventOrdinal == nextSession.AppliedEventOrdinal &&
		currentSession.AppliedEventDigest == nextSession.AppliedEventDigest &&
		core.ValueEqual(currentSession.LastActivityAtMs, nextSession.LastActivityAtMs) &&
		viewValueEqual(currentSession.Execution, nextSession.Execution) &&
		core.ValueEqual(currentSession.SessionTitle, nextSession.SessionTitle) &&
		core.ValueEqual(currentSession.QueuedPrompts, nextSession.QueuedPrompts)
}

func PublishView(sessionID string, view client.ManagedSessionView, watch *async.WatchCell[client.ManagedSessionView], updates CoalescedUpdateSender) {
	// Compare and replace under one lock acquisition; a separate Borrow check
	// would reacquire the lock and invite the read-then-write deadlock this
	// function's callers must avoid.
	var ordinal *uint64
	if view.Snapshot != nil {
		applied := view.Snapshot.Materialized.AppliedEventOrdinal
		ordinal = &applied
	}
	slog.Debug("session view publication", "target", "mj_controller::latency", "session_id", sessionID, "ordinal", ordinal)
	// Capture cache input before projecting the single view shared by every
	// reader. StandaloneSession retains the untouched relay state for future
	// policy edits. Disconnected/error views retain the already projected
	// watch snapshot; republishing them must never turn that snapshot into
	// harness input.
	var rawObservation *core.SharedSnapshot[core.RelayOperationalState]
	if view.Snapshot != nil && view.Connected && view.Error == nil {
		state := view.Snapshot.Operational
		if state.Get().NativeSessionIsReady() {
			updates.LastRawOptions.mu.Lock()
			options := state.Get().ConfigOptions
			previous := updates.LastRawOptions.value
			if previous == nil || !sameConfigOptions(*previous, options) {
				updates.LastRawOptions.value = &options
				observed := state
				rawObservation = &observed
			}
			updates.LastRawOptions.mu.Unlock()
		}
	}
	if view.Snapshot != nil {
		if policy, ok := updates.ModelPolicies.Borrow()[sessionID]; ok {
			// The snapshot is shared with its connection, so the filtered
			// state goes into a copy of it.
			filtered := *view.Snapshot
			policy.Filter(filtered.Operational.Mut())
			view.Snapshot = &filtered
		}
	}
	changed := watch.SendIfModified(func(current *client.ManagedSessionView) bool {
		if ViewIsUnchanged(current, &view) {
			return false
		}
		*current = view
		return true
	})
	if changed || rawObservation != nil {
		updates.Send(SessionManagerUpdate{RawObservation: rawObservation, SessionID: sessionID, View: view})
	}
}

// viewValueEqual is core.ValueEqual that also takes nil interface values.
func viewValueEqual(left, right any) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return core.ValueEqual(left, right)
}

// sameConfigOptions is the equality of two `Arc<Vec<SessionConfigOption>>`:
// the same list, or equal contents.
func sameConfigOptions(left, right []schema.SessionConfigOption) bool {
	if len(left) == len(right) && (len(left) == 0 || &left[0] == &right[0]) {
		return true
	}
	return reflect.DeepEqual(left, right)
}

// LoadProjection reads a stored projection without blocking the runtime. The
// SQLite read and the transcript deserialization behind it are synchronous
// and grow with the conversation, so a long session must not stall a worker
// goroutine that other actors share.
func LoadProjection(ctx context.Context, sessionID string) (core.MaterializedSession, core.ProjectionWindow, uint64, error) {
	type loaded struct {
		session    core.MaterializedSession
		window     core.ProjectionWindow
		generation uint64
	}
	loading := core.SpawnBlocking(func() async.Result[loaded] {
		session, window, generation, err := store.LoadMaterializedActorProjectionWithGeneration(sessionID)
		if err != nil {
			return async.Result[loaded]{Err: err}
		}
		if session == nil || window == nil {
			empty := core.MaterializedSessionEmpty(sessionID)
			return async.Result[loaded]{Value: loaded{session: empty, window: core.ProjectionWindowOf(&empty)}}
		}
		return async.Result[loaded]{Value: loaded{session: *session, window: *window, generation: generation}}
	})
	joined, err := loading.Join(ctx)
	if err != nil {
		return core.MaterializedSession{}, core.ProjectionWindow{}, 0, fmt.Errorf("controller projection load task failed: %w", err)
	}
	return joined.Value.session, joined.Value.window, joined.Value.generation, joined.Err
}
