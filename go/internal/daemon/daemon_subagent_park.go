// Port of mj-daemon/src/daemon/subagent_park.rs.

// The daemon's side of parking sub-agents (#1161): each park and unpark is a
// lifecycle operation of the child, so the per-session lifecycle map
// serializes it with the child's close, suspend, destroy and every other
// park or unpark. The work itself is in `mj_controller::controller::subagent_park`.

package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// How long a whole park may run: an idle reservation, one stop, one write.
const parkTimeout time.Duration = 120 * time.Second

// Preparation may download a harness; it holds no daemon handoff admission.
const unparkTimeout time.Duration = 600 * time.Second

// childParkView classifies a child's record with the registry's park fact read
// alongside it. This is the only production call of `core.ChildLifeOf`.
func childParkView(record core.SessionRecord, parkRunning bool, closeRequested bool) (core.SessionRecord, core.ChildLife) {
	return record, core.ChildLifeOf(record.State, parkRunning, closeRequested)
}

func startupWorkerStopped(ctx context.Context, sessionID string) (bool, error) {
	record, err := blocking(ctx, func() (*core.SessionRecord, error) {
		return store.ReadDurableSessionRecord(sessionID)
	})
	if err != nil {
		return false, err
	}
	var facts *core.RecordWithTarget
	if record != nil {
		facts = &core.RecordWithTarget{State: record.State, HasTarget: record.Target != nil}
	}
	return core.StartupRejectionOf(&core.StartupRejectionInput{Record: facts}) == core.StartupRejectionAlreadyStopped, nil
}

func (r *RuntimeState) installReportBackend(backend *ApiBackend) {
	held := r.reportBackend.Lock()
	defer r.reportBackend.Unlock()
	*held = backend
}

func (r *RuntimeState) quotaReportBackend() *ApiBackend {
	held := r.reportBackend.Lock()
	defer r.reportBackend.Unlock()
	return *held
}

func (r *RuntimeState) reconcileParentReports(ctx context.Context, parentID string) error {
	if backend := r.quotaReportBackend(); backend != nil {
		return backend.reconcileParentReports(ctx, parentID)
	}
	return nil
}

// What a session's live worker says about the processes its last
// finished turn left running. A session that may be running but has no
// connected worker view is `Unknown`, not empty.
func (r *RuntimeState) workLiveness(ctx context.Context, sessionID string) core.Liveness {
	if record, found := r.SessionRecord(sessionID); !found || !recordMayBeRunning(record.State) {
		return core.Liveness{Known: true}
	}
	var view *client.ManagedSessionView
	if handle, err := r.sessionManager.Client().Session(ctx, sessionID); err == nil {
		current := handle.View()
		view = &current
	}
	return livenessOf(view)
}

// Ask an idle child's worker to stop the background tasks its harness
// tracks, the capability behind `mj stop-task`. Nothing is stopped while a
// turn runs or a prompt is queued, or once the child has completed a turn
// other than `judgedOrdinal`, the one the park was decided on: the tasks are
// read from a view idle at that turn, so a task a newer turn started is never
// among them, and the view is read again before each stop. One failed stop
// never skips the rest, and a task that already ended is not a failure. The
// whole step is bound by [`PARK_TIMEOUT`], the park's own bound; a step that
// runs out leaves the idle reservation to refuse the park, which is retried.
func (r *RuntimeState) stopIdleBackgroundTasks(ctx context.Context, sessionID string, judgedOrdinal uint64) {
	handle, err := r.sessionManager.Client().Session(ctx, sessionID)
	if err != nil {
		return
	}
	// The stoppable tasks of an idle, connected view, and whether there is
	// such a view.
	tasks := func(handle client.SessionHandle) ([]string, bool) {
		view := handle.View()
		if view.Snapshot == nil || !view.Connected {
			return nil, false
		}
		snapshot := view.Snapshot
		_, executionIdle := snapshot.Materialized.Execution.(core.MaterializedExecutionStateIdle)
		if !executionIdle || snapshot.Materialized.ActiveTurn != nil || len(snapshot.Materialized.QueuedPrompts) != 0 {
			return nil, false
		}
		if last := snapshot.Materialized.LastTurnOutcome; last == nil || last.CompletedOrdinal != judgedOrdinal {
			return nil, false
		}
		stoppable := []string{}
		for _, command := range snapshot.Operational.Get().BackgroundCommands {
			if command.CanStop {
				stoppable = append(stoppable, command.ID)
			}
		}
		return stoppable, true
	}
	wanted, idle := tasks(handle)
	if !idle {
		return
	}
	stopCtx, cancel := context.WithTimeout(ctx, parkTimeout)
	defer cancel()
	stopped := 0
	for _, task := range wanted {
		// A turn that started since leaves the rest to its own judgement.
		if _, stillIdle := tasks(handle); !stillIdle {
			break
		}
		err := handle.StopBackgroundTask(stopCtx, task)
		if stopCtx.Err() != nil {
			break
		}
		if err == nil {
			stopped++
			continue
		}
		// Ended on its own since the view was read: nothing to stop.
		if now, known := tasks(handle); !known || !slices.Contains(now, task) {
			continue
		}
		slog.Warn("could not stop a sub-agent's background task before its park", "session_id", sessionID, "task", task, "error", errorChainText(err))
	}
	switch {
	case ctx.Err() != nil:
		// The requester left: nothing more to report.
	case stopCtx.Err() != nil:
		slog.Warn("stopping a sub-agent's background tasks outlasted the park bound", "session_id", sessionID)
	case stopped > 0:
		slog.Info("stopped a told sub-agent's background tasks before its park", "session_id", sessionID, "stopped", stopped)
	}
}

// Park a sub-agent whose turn `completedOrdinal` ended and whose parent was
// told. A child that has work in flight or queued, that has completed
// another turn since, or that is no longer running, is left as it is. Any
// failure leaves the child running; the caller logs it.
func (r *RuntimeState) ParkSubagent(ctx context.Context, childSessionID string, completedOrdinal uint64) (core.ParkOutcome, error) {
	return r.stopIdleSubagent(ctx, childSessionID, nil, &completedOrdinal)
}

// Publish startup failure only after the child's worker has stopped.
// A busy worker keeps ownership of its original input.
func (r *RuntimeState) failSubagentStart(ctx context.Context, childSessionID string, groupID string, cause string) (bool, error) {
	var parentSessionID *string
	isReviewer := false
	withOwner(r, func(owner *runtimeStateOwner) struct{} {
		if relation := owner.controller().State.Subagents.GetShared(childSessionID); relation != nil {
			parent := relation.ParentSessionID
			parentSessionID = &parent
			isReviewer = relation.Kind == core.SubagentKindReviewer
		}
		return struct{}{}
	})
	stopped, err := startupWorkerStopped(ctx, childSessionID)
	if err != nil {
		return false, err
	}
	if !stopped {
		outcome, err := r.stopIdleSubagent(ctx, childSessionID, &cause, nil)
		if err != nil {
			return false, err
		}
		switch core.StartupSettlementOf(outcome) {
		case core.StartupSettlementPublishFailure:
		case core.StartupSettlementLeaveRunning:
			slog.Info("child worker took work before startup rejection settled", "session_id", childSessionID)
			return false, nil
		case core.StartupSettlementConfirmStopped:
			confirmed, err := startupWorkerStopped(ctx, childSessionID)
			if err != nil {
				return false, err
			}
			if !confirmed {
				return false, errors.New("child worker termination is still unconfirmed")
			}
		}
	}
	if _, err := blocking(ctx, func() (struct{}, error) {
		return struct{}{}, store.FailStartupGroup(childSessionID, groupID, cause)
	}); err != nil {
		return false, err
	}
	if isReviewer {
		r.reportReviewerStartupRejection(childSessionID, cause)
	} else if parentSessionID != nil {
		if err := r.reconcileParentReports(ctx, *parentSessionID); err != nil {
			slog.Warn("could not enqueue the parent's finished child reports after startup failure", "child_session_id", childSessionID, "parent_session_id", *parentSessionID, "error", errorChainText(err))
		}
	}
	return true, nil
}

// parkOutcomeName is Rust's `{:?}` of a park outcome.
func parkOutcomeName(outcome core.ParkOutcome) string {
	switch outcome {
	case core.ParkOutcomeParked:
		return "Parked"
	case core.ParkOutcomeBusy:
		return "Busy"
	case core.ParkOutcomeNotRunning:
		return "NotRunning"
	}
	return fmt.Sprintf("ParkOutcome(%d)", int(outcome))
}

// The park lifecycle: stop an idle child's worker and record it
// `Parked`, or `Error` with `failure`.
func (r *RuntimeState) stopIdleSubagent(ctx context.Context, childSessionID string, failure *string, judgedOrdinal *uint64) (core.ParkOutcome, error) {
	housekeeping := failure == nil
	work := func(ctx context.Context, state *RuntimeState, sessionID string, _ LifecycleControl, sessionAdmission core.SessionAdmission) (daemonLifecycleResult, error) {
		// A park is short and not cancellable: a close that asks for
		// the child waits for it instead, so it never finds a worker
		// stopped under a record that still says running.
		// The parent may have answered the child while its turn was
		// ending; the message is in the outbox before the worker has
		// it, so the park decision, serialized here, sees it. A
		// failed start has no task to lose.
		undelivered := false
		if failure == nil {
			// Input still being routed after the wake it needed is not in
			// the outbox or the worker yet.
			undelivered = state.childInputRouting(sessionID)
			if !undelivered {
				var err error
				undelivered, err = blocking(ctx, func() (bool, error) { return store.ChildHasUndeliveredMail(sessionID) })
				if err != nil {
					return nil, err
				}
			}
		}
		if decision := core.ParkPrecheck(state.CloseIsRequested(sessionID), failure != nil, undelivered); decision != nil {
			outcome, isOutcome := core.ParkDecisionOutcome(decision)
			if !isOutcome {
				panic("a precheck decision is an outcome")
			}
			return daemonLifecycleResultPark{value: outcome}, nil
		}
		if failure == nil {
			// The park refuses while the harness tracks background
			// commands. The gate is open (the parent was told and its
			// grace turn is over, or nothing is alive) and no message of
			// the parent is waiting, so the child's own worker is asked
			// to stop them. Doing it here, in the serialized decision,
			// means a later message waits for this park instead of
			// finding its tasks gone.
			// A housekeeping park always carries the turn it was judged on.
			state.stopIdleBackgroundTasks(ctx, sessionID, *judgedOrdinal)
		}
		loaded, err := blocking(ctx, controller.ControllerLoad)
		if err != nil {
			return nil, err
		}
		executor := core.CancellableProcessExecutorWithTimeout(parkTimeout)
		var outcome core.ParkOutcome
		if failure == nil {
			outcome, err = loaded.ParkSubagentWorker(ctx, &sessionAdmission, sessionID, executor, &state.sessionManager, nil, judgedOrdinal)
		} else {
			outcome, err = loaded.FailSubagentStartWorker(ctx, &sessionAdmission, sessionID, *failure, executor, &state.sessionManager)
		}
		if err != nil {
			return nil, err
		}
		slog.Info("sub-agent park finished", "session_id", sessionID, "outcome", parkOutcomeName(outcome))
		return daemonLifecycleResultPark{value: outcome}, nil
	}
	var result daemonLifecycleResult
	var err error
	if housekeeping {
		result, err = r.runHousekeepingPark(ctx, childSessionID, work)
	} else {
		result, err = r.runLifecycle(ctx, childSessionID, lifecycleKindPark, work)
	}
	if err != nil {
		var deferred *parkDeferred
		if housekeeping && errors.As(err, &deferred) {
			slog.Debug("parking deferred while worker lifecycle is busy", "session_id", childSessionID)
			return core.ParkOutcomeBusy, nil
		}
		return core.ParkOutcomeNotRunning, err
	}
	r.publishRevision()
	parked, ok := result.(daemonLifecycleResultPark)
	if !ok {
		panic("a park returns its worker's reservation outcome")
	}
	return parked.value, nil
}

// wakePreparationOwner transfers the staged worker to exactly one lifecycle.
type wakePreparationOwner struct {
	mu       sync.Mutex
	prepared *controller.PreparedWindowsWake
}

func (o *wakePreparationOwner) take() *controller.PreparedWindowsWake {
	o.mu.Lock()
	defer o.mu.Unlock()
	prepared := o.prepared
	o.prepared = nil
	return prepared
}

func (o *wakePreparationOwner) close() { o.take().Close() }

func wakePreparationHandoffRefusal() error {
	return core.RefusalPrecondition("daemon upgrade is in progress; retry the wake after the upgrade").WithCode(core.HandoffRefusalCode)
}

func wakeHandoffStarted(draining <-chan struct{}) bool {
	if core.UpgradeIsDraining() {
		return true
	}
	select {
	case <-draining:
		return true
	default:
		return false
	}
}

// ownWakePreparation keeps the candidate on every path until a lifecycle takes it.
func ownWakePreparation(ctx context.Context, attempt *core.RecoveryAttempt, prepared *controller.PreparedWindowsWake, preparationErr error, draining <-chan struct{}) (*wakePreparationOwner, error) {
	owner := &wakePreparationOwner{prepared: prepared}
	var err error
	switch {
	case wakeHandoffStarted(draining):
		err = wakePreparationHandoffRefusal()
	case ctx.Err() != nil:
		err = ctx.Err()
	case attempt.Cancelled():
		err = errors.New("parked worker preparation was interrupted by another session operation; retry the wake")
	default:
		err = preparationErr
	}
	if err != nil {
		owner.close()
		return nil, err
	}
	return owner, nil
}

// Accept a durable wake and launch the worker. Its actor observes startup
// independently, including after daemon replacement.
func (r *RuntimeState) UnparkSubagent(ctx context.Context, childSessionID string) error {
	// A park still finishing would otherwise refuse this as a second
	// lifecycle operation; waiting for it keeps a `send_message` that raced
	// the park from failing.
	r.waitForSubagentPark(ctx, childSessionID)
	r.CancelOrWaitIdleAutoSuspend(ctx, childSessionID)
	if err := ctx.Err(); err != nil {
		return err
	}
	if _, life, _, found := r.ChildParkSnapshot(childSessionID); found && life == core.ChildLifeParked {
		attempt, refusal := r.sessionGate().TryStart(childSessionID, core.BackgroundWorkWorkerPreparation)
		if refusal != nil {
			if refusal.Cause == core.RefusalCauseDaemonDraining || core.UpgradeIsDraining() {
				return wakePreparationHandoffRefusal()
			}
			return fmt.Errorf("cannot prepare parked worker while session is busy: %v", refusal.Holders)
		}
		defer attempt.Release()
		prepCtx, cancelPreparation := context.WithCancel(ctx)
		defer cancelPreparation()
		draining, stopWatching := watchDraining(prepCtx, true)
		defer stopWatching()
		go func() {
			select {
			case <-draining:
				cancelPreparation()
			case <-prepCtx.Done():
			}
		}()
		loaded, err := blocking(prepCtx, controller.ControllerLoad)
		if err != nil {
			if wakeHandoffStarted(draining) {
				return wakePreparationHandoffRefusal()
			}
			return err
		}
		executor := core.NewCancellableProcessExecutor(attempt.Cancellation()).WithCancellation(prepCtx)
		prepared, err := loaded.PrepareWindowsWake(prepCtx, childSessionID, executor)
		owner, err := ownWakePreparation(ctx, attempt, prepared, err, draining)
		if err != nil {
			return err
		}
		transferred := false
		defer func() {
			if !transferred {
				owner.close()
			}
		}()
		attempt.Release()
		watch, err := r.startOrJoinLifecycle(ctx, childSessionID, lifecycleKindUnpark,
			// A close cancels preparation or readiness observation, then
			// settles the child through its ordinary lifecycle.
			func(ctx context.Context, state *RuntimeState, sessionID string, control LifecycleControl, sessionAdmission core.SessionAdmission) (daemonLifecycleResult, error) {
				executor := newDaemonStageReportingExecutor(control.executor().WithDeadline(unparkTimeout), state, sessionID)
				loaded, err := blocking(ctx, controller.ControllerLoad)
				if err != nil {
					return nil, err
				}
				prepared := owner.take()
				defer prepared.Close()
				if err := loaded.UnparkSubagentWorker(ctx, &sessionAdmission, sessionID, nil, &executor, prepared); err != nil {
					return nil, err
				}
				return daemonLifecycleResultDone{}, nil
			})
		if err != nil {
			return err
		}
		cleanup := watch.Clone()
		transferred = true
		go func() {
			defer cleanup.Close()
			defer owner.close()
			_, _ = runtimeStateWaitLifecycleResult(context.Background(), cleanup)
		}()
		defer watch.Close()
		_, err = runtimeStateWaitLifecycleResult(ctx, watch)
		r.removeCompletedLifecycle(watch)
		if err != nil {
			return err
		}
		r.publishRevision()
	} else if found && life == core.ChildLifeAutoSuspended {
		return r.resumeAutoSuspendedChild(ctx, childSessionID)
	}
	return nil
}

// ChildParkSnapshot is the child's record, its `ChildLife`, and whether
// a close is requested, read together under the runtime owner lock: the
// registered close intent can precede the durable close, and it is the
// same fact CloseIsRequested reads (inProgressCloseKind presence), so a
// caller never pairs a record with a registry read from a different
// moment.
func (r *RuntimeState) ChildParkSnapshot(child string) (core.SessionRecord, core.ChildLife, bool, bool) {
	type snapshot struct {
		record         core.SessionRecord
		life           core.ChildLife
		closeRequested bool
		found          bool
	}
	found := withOwner(r, func(owner *runtimeStateOwner) snapshot {
		record, ok := owner.controller().State.Sessions.Get(child)
		if !ok {
			return snapshot{}
		}
		inFlight, closing := owner.inProgressCloseKind(child)
		durable, hasDurable := owner.controller().State.CloseKinds.Get(child)
		var kinds []core.CloseKind
		if closing {
			kinds = append(kinds, inFlight)
		}
		if hasDurable {
			kinds = append(kinds, durable)
		}
		var effective *core.CloseKind
		if kind, ok := core.ActiveCloseKind(kinds...); ok {
			effective = &kind
		}
		meta, hasMeta := owner.controller().State.Subagents.Get(child)
		life := core.ChildLifeOfWithAutoSuspend(record.State, owner.subagentParkRunning(child), closing, hasMeta && meta.AutoSuspended, effective)
		return snapshot{record: record, life: life, closeRequested: life == core.ChildLifeClosing, found: true}
	})
	return found.record, found.life, found.closeRequested, found.found
}

// Wait for a park of this child that is still running, if there is one.
func (r *RuntimeState) waitForSubagentPark(ctx context.Context, childSessionID string) {
	pending := withOwner(r, func(owner *runtimeStateOwner) lifecycleWatch {
		if active, ok := owner.lifecycle[childSessionID]; ok && active.kind == lifecycleKindPark {
			return active.result.Clone()
		}
		return nil
	})
	if pending == nil {
		return
	}
	defer pending.Close()
	if _, err := runtimeStateWaitLifecycleResult(ctx, pending); err != nil {
		if ctx.Err() != nil {
			return
		}
		slog.Debug("the sub-agent park a restart waited for failed", "session_id", childSessionID, "error", errorChainText(err))
	}
	r.removeCompletedLifecycle(pending)
}

// HoldChildInput records that input for the child is being routed, from
// before any wake it needs until the input is in the child's outbox or with
// its worker; the returned release ends the hold. The park decision refuses
// while a hold is registered, so a child woken for input is never parked
// before that input can be seen in the outbox or the worker. The holder
// takes it before the wake and the park reads it inside its serialized
// lifecycle, so a park either finishes before the wake (which then starts the
// child again) or sees the hold.
func (r *RuntimeState) HoldChildInput(child string) func() {
	withOwner(r, func(owner *runtimeStateOwner) struct{} {
		if owner.inputRouting == nil {
			owner.inputRouting = map[string]int{}
		}
		owner.inputRouting[child]++
		return struct{}{}
	})
	var once sync.Once
	return func() {
		once.Do(func() {
			withOwner(r, func(owner *runtimeStateOwner) struct{} {
				if owner.inputRouting[child] <= 1 {
					delete(owner.inputRouting, child)
				} else {
					owner.inputRouting[child]--
				}
				return struct{}{}
			})
		})
	}
}

// childInputRouting is whether a HoldChildInput for the child is held.
func (r *RuntimeState) childInputRouting(child string) bool {
	return withOwner(r, func(owner *runtimeStateOwner) bool { return owner.inputRouting[child] > 0 })
}

func (r *runtimeStateOwner) subagentParkRunning(child string) bool {
	active, ok := r.lifecycle[child]
	return ok && active.kind == lifecycleKindPark && active.isRunning()
}
