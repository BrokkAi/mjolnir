// Port of mj-daemon/src/daemon/subagent_park.rs.

// The daemon's side of parking sessions (#1161): each park and unpark is a
// lifecycle operation of the session, so the per-session lifecycle map
// serializes it with the session's close, suspend, destroy and every other
// park or unpark. The work itself is in `mj_controller::controller::subagent_park`.

package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/server"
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
func (r *RuntimeState) failSubagentStart(ctx context.Context, childSessionID string, groupID string, refusal startupRefusal) (bool, error) {
	cause := refusal.reason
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
		r.reportReviewerStartupRejection(childSessionID, refusal.words)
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
	work := func(ctx context.Context, state *RuntimeState, sessionID string, control LifecycleControl, sessionAdmission core.SessionAdmission) (_ daemonLifecycleResult, err error) {
		// A park is short and no person can cancel it: a close that asks
		// for the child waits for it instead, so it never finds a worker
		// stopped under a record that still says running. Host loss or
		// daemon shutdown can stop its commands and waits. The
		// record then still says running, so the next daemon reconnects
		// the child, restarting its worker if the stop got that far, and
		// parks it again.
		executor := control.executor()
		ctx, finish := core.CommandExecutorCancellationContext(ctx, executor, "sub-agent park")
		defer func() { finish(&err) }()
		// The parent may have answered the child while its turn was
		// ending; the message is in the outbox before the worker has
		// it, so the park decision, serialized here, sees it. A
		// failed start has no task to lose.
		undelivered := false
		if failure == nil {
			// Input still being routed after the wake it needed is not in
			// the outbox or the worker yet.
			undelivered = state.sessionInputRouting(sessionID)
			if !undelivered {
				undelivered, err = blocking(ctx, func() (bool, error) { return store.SessionHasUndeliveredWakingMail(sessionID) })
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
		bounded := executor.WithDeadline(parkTimeout)
		var outcome core.ParkOutcome
		if failure == nil {
			outcome, err = loaded.ParkSubagentWorker(ctx, &sessionAdmission, sessionID, bounded, &state.sessionManager, nil, judgedOrdinal)
		} else {
			outcome, err = loaded.FailSubagentStartWorker(ctx, &sessionAdmission, sessionID, *failure, bounded, &state.sessionManager)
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
		terminated, errCheck := blocking(ctx, func() (bool, error) {
			session, err := store.ReadDurableSessionRecord(childSessionID)
			if err != nil {
				return false, err
			}
			return sessionConfirmedTerminatedEc2(session)
		})
		if errCheck != nil {
			return core.ParkOutcomeNotRunning, errCheck
		}
		if !terminated {
			result, err = r.runHousekeepingPark(ctx, childSessionID, work)
		}
		var dead *parkDeadEc2Host
		if terminated || errors.As(err, &dead) {
			slog.Debug("skipping housekeeping park on terminated EC2 host", "session_id", childSessionID)
			return core.ParkOutcomeNotRunning, nil
		}
	} else {
		result, err = r.runFailedStartPark(ctx, childSessionID, work)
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

func (r *RuntimeState) runFailedStartPark(ctx context.Context, childSessionID string, work func(context.Context, *RuntimeState, string, LifecycleControl, core.SessionAdmission) (daemonLifecycleResult, error)) (daemonLifecycleResult, error) {
	if err := r.prepareParkLoginRead(ctx, childSessionID); err != nil {
		return nil, err
	}
	// The startup queue owns this retry and reports it, so the lifecycle
	// does not report each attempt as a failure of its own.
	return r.runLifecycle(ctx, childSessionID, lifecycleKindPark, func(ctx context.Context, state *RuntimeState, sessionID string, control LifecycleControl, admission core.SessionAdmission) (daemonLifecycleResult, error) {
		// The stage-reporting executor is the one that gives up and
		// retakes this lifecycle's handoff admission.
		executor := newDaemonStageReportingExecutor(control.executor(), state, sessionID)
		syncExclusion, err := takeFreeSyncSlot(ctx, &executor, state.sessionGate().ProjectMemorySyncSlot(sessionID))
		if err != nil {
			return nil, core.RetryScheduled(err)
		}
		defer syncExclusion.Release()
		stopped, err := work(ctx, state, sessionID, control, admission)
		return stopped, core.RetryScheduled(err)
	})
}

// takeFreeSyncSlot takes the session's sync slot for a failed start, which
// stops the child's worker: the sync that started when the child attached may
// still be running, and the stop must not break it. The stop waits for that
// sync to end rather than cancel it. The wait has no bound of its own, so it
// runs without daemon handoff admission.
func takeFreeSyncSlot(ctx context.Context, executor core.CommandExecutor, slot *core.ProjectMemorySyncSlot) (*core.ProjectMemorySyncGuard, error) {
	for {
		if guard, free := slot.TryExclusive(); free {
			return guard, nil
		}
		if err := executor.BeginResumableWork(); err != nil {
			return nil, err
		}
		// The wait is for a slot, so it does not count against a deadline.
		slotWait := executor.PauseDeadline()
		wait, finish := core.CommandExecutorCancellationContext(ctx, executor, "wait for live sync before stopping the failed sub-agent")
		err := slot.WaitAvailable(wait)
		finish(&err)
		slotWait.End()
		if readmit := executor.EndResumableWork("stop the failed sub-agent after live sync"); readmit != nil {
			return nil, readmit
		}
		if err != nil {
			return nil, err
		}
	}
}

// prepareUnparkWorker stages the worker a wake needs, on the joinable
// lifecycle and before that lifecycle holds the session (#1991). nil means the
// session needs no start. It waits while another operation holds the session,
// and stages again after one preempts it.
func (t *lifecycleTask) prepareUnparkWorker(ctx context.Context, timeout time.Duration) (*controller.PreparedWorker, error) {
	return t.prepareWorker(ctx, func(prepCtx context.Context, cancelled *atomic.Bool) (*controller.PreparedWorker, error) {
		// The operation this waited for may have changed the session.
		loaded, err := blocking(prepCtx, controller.ControllerLoad)
		if err != nil {
			return nil, err
		}
		session := loaded.State.Sessions.GetShared(t.sessionID)
		if session == nil || session.State != core.SessionStateParked {
			return nil, nil
		}
		// Registration now excludes a competing Move. Check the current
		// profile before even starting a parked container.
		holds := t.state.accountHolds()
		if t.parkedResume != nil {
			move, err := store.LoadMoveOperation(t.sessionID)
			if err != nil {
				return nil, err
			}
			if err := validateParkedResumeRequest(*t.parkedResume, session, move, holds); err != nil {
				return nil, controller.WakeRefusal{Err: err}
			}
		} else if err := holds.Refusal(session.LastProfile); err != nil {
			return nil, controller.WakeRefusal{Err: err}
		}
		// Start the command deadline after the wait. Transfers remain untimed (#1571).
		return prepareBeforeAdmission(prepCtx, t.operationControl.shutdown, cancelled, timeout, func(ctx context.Context, inner core.CancellableProcessExecutor) (*controller.PreparedWorker, error) {
			executor := newDaemonStageReportingExecutor(inner, t.state, t.sessionID)
			return loaded.PrepareWake(ctx, t.sessionID, &executor), nil
		})
	})
}

type workerPreparation func(context.Context, *atomic.Bool) (*controller.PreparedWorker, error)

func (t *lifecycleTask) prepareWorker(ctx context.Context, prepare workerPreparation) (*controller.PreparedWorker, error) {
	prepCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	if shutdown := t.operationControl.shutdown; shutdown != nil {
		defer context.AfterFunc(shutdown, cancel)()
	}
	draining, stopDrain := cancelOnDrain(prepCtx, cancel)
	defer stopDrain()
	cancelled, stopCancelled := watchCancelled(prepCtx, &t.operationControl)
	defer stopCancelled()
	go func() {
		select {
		case <-cancelled:
			cancel()
		case <-prepCtx.Done():
		}
	}()
	gate := t.state.sessionGate()
	changed := gate.Subscribe()
	const kind = core.BackgroundWorkWakePreparation
	for prepCtx.Err() == nil && !t.cancelled.Load() && gate.WaitForBackgroundRelease(prepCtx, t.sessionID, kind, changed) {
		attempt, refusal := gate.TryStart(t.sessionID, kind)
		if refusal != nil {
			if refusal.Cause == core.RefusalCauseDaemonDraining {
				return nil, core.UpgradeHandoffWaitingRefusal()
			}
			continue
		}
		prepared, err := func() (*controller.PreparedWorker, error) {
			defer attempt.Release()
			return prepare(prepCtx, attempt.Cancellation())
		}()
		// Whatever stopped the work decides how it ends, not the error of the
		// step it interrupted.
		interrupted := attempt.Cancelled() || prepCtx.Err() != nil || t.cancelled.Load()
		if err == nil && !interrupted {
			return prepared, nil
		}
		prepared.Close()
		if !interrupted {
			return nil, err
		}
	}
	select {
	case <-draining:
		return nil, core.UpgradeHandoffWaitingRefusal()
	default:
		if t.kind == lifecycleKindUnpark {
			// Daemon exit closes the session gate before it interrupts the
			// lifecycles. Record that exit on the control now, as that
			// interruption would, so the wake's outcome reads who stopped it
			// from the control alone (#3014).
			if gate.IsClosed() {
				t.state.interruptOperation(t.sessionID, t.operationReference)
			}
			return nil, core.OperationCancelled("parked worker preparation interrupted")
		}
		return nil, core.OperationCancelled("worker preparation interrupted")
	}
}

// UnparkSession starts a parked session of any role again, or resumes a child
// that housekeeping suspended. A session that needs neither is left alone.
// Callers that arrive while it is being started wait for that same start, also
// after its record says Running: only the end of the operation says whether it
// succeeded.
func (r *RuntimeState) UnparkSession(ctx context.Context, sessionID string) error {
	_, err := r.unparkSession(ctx, sessionID)
	return err
}

// unparkSession also reports whether the session had to be started.
func (r *RuntimeState) unparkSession(ctx context.Context, sessionID string) (started bool, err error) {
	life, waking, err := r.settleBeforeWake(ctx, sessionID)
	switch {
	case err != nil:
		return false, err
	case waking:
		return r.wakeParkedSession(ctx, sessionID, false)
	case life == core.ChildLifeAutoSuspended:
		return true, r.resumeAutoSuspendedChild(ctx, sessionID)
	}
	return false, nil
}

// settleBeforeWake waits for a park, a fence or an automatic suspension that is
// still running, then says what is left: waking reports a parked session, or
// one being started from there.
func (r *RuntimeState) settleBeforeWake(ctx context.Context, sessionID string) (life core.ChildLife, waking bool, err error) {
	// A park still finishing would otherwise refuse this as a second
	// lifecycle operation; waiting for it keeps input that raced the park from
	// failing.
	r.waitForPark(ctx, sessionID, nil)
	r.CancelOrWaitIdleAutoSuspend(ctx, sessionID)
	if err := ctx.Err(); err != nil {
		return life, false, err
	}
	life, waking = withOwner2(r, func(owner *runtimeStateOwner) (core.ChildLife, bool) {
		_, life, waking := owner.unparkable(sessionID)
		return life, waking
	})
	return life, waking, nil
}

// wakeParkedSession starts a parked session or joins its start. It never
// resumes a suspended one. A wake releases the hold of a finished Move on its
// source; with keepsMoveHold its admission refuses instead, as a Restart's does.
func (r *RuntimeState) wakeParkedSession(ctx context.Context, sessionID string, keepsMoveHold bool) (started bool, err error) {
	admitted, err := r.admitLifecycleMode(ctx, sessionID, lifecycleKindUnpark, lifecycleStart{
		origin:      core.LifecycleOriginAutomatic,
		phase:       lifecyclePhaseExecuting{},
		wakesParked: keepsMoveHold,
	}, nil, admissionModeReplay, false, unparkWork)
	if err != nil {
		return false, err
	}
	admitted.destroyAdmission.Release()
	watch := admitted.result
	defer watch.Close()
	if _, err := waitWakeUnlessDraining(ctx, watch); err != nil {
		return false, err
	}
	r.publishRevision()
	return true, nil
}

// waitWakeUnlessDraining waits for a wake's result until a handoff drains,
// then ends with the handoff refusal. Whoever waits for a wake may hold
// handoff admission (a web action, a dashboard command), and the wake waits
// for the drain to end before it launches (EndResumableWork), so a wait that
// outlasted the drain would hold the gate open for the wake that waits for it
// (#2560). The waiter answers and lets the gate close; the wake goes on by
// itself and is refused at launch if the gate closes first.
func waitWakeUnlessDraining(ctx context.Context, watch lifecycleWatch) (daemonLifecycleResult, error) {
	waitCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	draining, stop := cancelOnDrain(waitCtx, cancel)
	defer stop()
	result, err := runtimeStateWaitLifecycleResult(waitCtx, watch)
	if err == nil || ctx.Err() != nil {
		return result, err
	}
	select {
	case <-draining:
		// A wake that ended as the drain began reports its own outcome.
		if published := watch.BorrowAndUpdate(); published != nil {
			if published.Err != nil {
				return nil, lifecycleResultError(published.Err)
			}
			return published.Value, nil
		}
		return nil, core.UpgradeHandoffWaitingRefusal()
	default:
		return result, err
	}
}

// unparkWork accepts a durable wake and launches the worker. Its actor observes
// startup independently, including after daemon replacement. A close cancels
// preparation or readiness observation, then settles the session through its
// ordinary lifecycle.
func unparkWork(ctx context.Context, state *RuntimeState, sessionID string, control LifecycleControl, sessionAdmission core.SessionAdmission, prepared *controller.PreparedWorker) (daemonLifecycleResult, error) {
	started := time.Now()
	executor := newDaemonStageReportingExecutor(control.executor().WithDeadline(unparkTimeout), state, sessionID)
	loaded, err := blocking(ctx, controller.ControllerLoad)
	if err != nil {
		return nil, err
	}
	accept := func() { state.acceptWake(sessionID) }
	if err := loaded.UnparkSession(ctx, &sessionAdmission, sessionID, nil, accept, &executor, prepared, state.accountHolds()); err != nil {
		return nil, err
	}
	// A session that something else has started needs no launch.
	accept()
	slog.Info("parked session started", "session_id", sessionID, "elapsed_ms", time.Since(started).Milliseconds())
	return daemonLifecycleResultDone{}, nil
}

// acceptWake confirms the session's running wake to whoever waits for its
// receipt. Before this, a handoff refuses the request instead, and the client
// sends it to the next daemon.
func (r *RuntimeState) acceptWake(sessionID string) {
	withOwner(r, func(owner *runtimeStateOwner) struct{} {
		if active := owner.lifecycle[sessionID]; active != nil && active.kind == lifecycleKindUnpark && active.acceptance.Borrow() == nil {
			active.wakeAccepted.SendReplace(&async.Result[struct{}]{})
		}
		return struct{}{}
	})
}

// EnsureSessionAwakeForInput is what every path calls that hands input to a
// session's worker, before it looks for that worker: it starts a parked
// session and waits until its new actor can take the input, and until release
// is called no housekeeping park of it begins. The caller releases once the worker or a durable queue has the input. Input that
// starts in a durable queue needs no hold, because a park refuses while such a
// queue holds something for the session. A sub-agent is left as it is: a
// person's input does not start a parked one, and messages from agents take the
// delivery path of their own.
func (r *RuntimeState) EnsureSessionAwakeForInput(ctx context.Context, sessionID string) (release func(), err error) {
	release, _, err = r.ensureSessionAwake(ctx, sessionID)
	return release, err
}

// ensureSessionAwake also reports whether the session had to be started.
func (r *RuntimeState) ensureSessionAwake(ctx context.Context, sessionID string) (release func(), started bool, err error) {
	if withOwner(r, func(owner *runtimeStateOwner) bool {
		return owner.controller().State.Subagents.ContainsKey(sessionID)
	}) {
		return func() {}, false, nil
	}
	release = r.HoldSessionInput(sessionID)
	started, err = r.unparkSession(ctx, sessionID)
	if err == nil && started {
		// The start has ended before the target feed installs the actor.
		_, err = r.sessionManager.WaitForSession(ctx, sessionID, 5*time.Second)
	}
	if err != nil {
		release()
		return nil, false, err
	}
	return release, started, nil
}

const (
	idleParkOtherOperation = "another operation of the session is running"
	idleParkNotRunning     = "the session is not running"
)

// idleParkRefusal is why the daemon's memory forbids parking a top-level
// session, or asking its agent about a park, or "". The stored facts are
// controller.IdleParkRefusal's.
func (r *RuntimeState) idleParkRefusal(sessionID string) string {
	switch {
	case r.CloseIsRequested(sessionID):
		return "the session is closing"
	case r.sessionInputRouting(sessionID):
		return "input for it is on its way"
	}
	return ""
}

// ParkIdleSession stops the worker of a top-level session that nobody uses.
// refused says why it was left running; "" means it is parked. The worker
// decides whether it is idle (controller.ParkIdleSession); what only the
// daemon's memory knows is checked here, inside the operation that every wake
// waits for.
func (r *RuntimeState) ParkIdleSession(ctx context.Context, sessionID string, terms core.IdleParkTerms) (refused string, err error) {
	return r.parkIdleSession(ctx, sessionID, controller.IdlePark{Terms: terms}, nil)
}

func (r *RuntimeState) parkIdleSession(ctx context.Context, sessionID string, park controller.IdlePark, target core.TargetLocator) (string, error) {
	started := time.Now()
	result, err := r.runHousekeepingPark(ctx, sessionID, func(ctx context.Context, state *RuntimeState, sessionID string, control LifecycleControl, sessionAdmission core.SessionAdmission) (_ daemonLifecycleResult, err error) {
		// Host loss or daemon shutdown can stop this park, as in stopIdleSubagent.
		executor := control.executor()
		ctx, finish := core.CommandExecutorCancellationContext(ctx, executor, "idle session park")
		defer func() { finish(&err) }()
		if refused := state.idleParkRefusal(sessionID); refused != "" {
			return daemonLifecycleResultPark{value: core.ParkOutcomeBusy, refused: refused}, nil
		}
		loaded, err := blocking(ctx, controller.ControllerLoad)
		if err != nil {
			return nil, err
		}
		// The settle step waits for the daemon's own writers only, inside the
		// time a whole park may take.
		ctx, cancel := context.WithTimeout(ctx, parkTimeout)
		defer cancel()
		bounded := executor.WithDeadline(parkTimeout)
		park.Settle = state.settlePublishedSession
		park.TookIn = state.activity.tookIn
		park.Recheck = func() (string, error) {
			return state.replacementParkRefusal(ctx, &loaded, sessionID, target, bounded)
		}
		outcome, refused, err := loaded.ParkIdleSession(ctx, &sessionAdmission, sessionID, park, bounded, &state.sessionManager)
		if err != nil {
			return nil, err
		}
		if outcome == core.ParkOutcomeNotRunning {
			refused = idleParkNotRunning
		}
		return daemonLifecycleResultPark{value: outcome, refused: refused}, nil
	})
	if err != nil {
		var dead *parkDeadEc2Host
		if errors.As(err, &dead) {
			return idleParkNotRunning, nil
		}
		var deferred *parkDeferred
		if errors.As(err, &deferred) {
			return idleParkOtherOperation, nil
		}
		return "", err
	}
	parked, ok := result.(daemonLifecycleResultPark)
	if !ok {
		panic("a park returns its worker's reservation outcome")
	}
	if parked.value != core.ParkOutcomeParked {
		return parked.refused, nil
	}
	r.publishRevision()
	slog.Info("idle session parked", "session_id", sessionID, "elapsed_ms", time.Since(started).Milliseconds())
	return "", nil
}

// settlePublishedSession returns once the daemon has stored what the session's
// published view up to ordinal shows: whether its work is complete, and its
// notices in the Activity feed. After a park no worker can publish them again.
func (r *RuntimeState) settlePublishedSession(ctx context.Context, sessionID string, ordinal uint64) error {
	revisions := r.Revisions()
	defer revisions.Close()
	for {
		revisions.BorrowAndUpdate()
		if withOwner(r, func(owner *runtimeStateOwner) bool {
			view := owner.sessions.GetShared(sessionID)
			return view != nil && view.ProjectionOrdinal >= ordinal
		}) {
			break
		}
		if err := revisions.Changed(ctx); err != nil {
			return fmt.Errorf("wait for the session's last view: %w", err)
		}
	}
	// Completed work is itself an Activity notice, so it goes first.
	if transient, err := r.reconcileWorkComplete(); err != nil || transient != nil {
		return errors.Join(err, transient)
	}
	for {
		if _, err := r.captureRuntime(); err != nil {
			return err
		}
		stored, err := r.flushActivity()
		if err != nil || stored {
			return err
		}
		// Someone read the feed between the two steps; look at it again.
		if err := ctx.Err(); err != nil {
			return err
		}
	}
}

// ChildParkSnapshot is the child's record, its `ChildLife`, and whether
// a close is requested, read together under the runtime owner lock: the
// registered close intent can precede the durable close, and it is the
// same fact CloseIsRequested reads (inProgressCloseKind presence), so a
// caller never pairs a record with a registry read from a different
// moment.
func (r *RuntimeState) ChildParkSnapshot(child string) (core.SessionRecord, core.ChildLife, bool, bool) {
	type snapshot struct {
		record core.SessionRecord
		life   core.ChildLife
		found  bool
	}
	read := withOwner(r, func(owner *runtimeStateOwner) snapshot {
		record, life, found := owner.parkSnapshot(child)
		return snapshot{record: record, life: life, found: found}
	})
	return read.record, read.life, read.found && read.life == core.ChildLifeClosing, read.found
}

// parkSnapshot is ChildParkSnapshot under the owner lock, for a session of any
// role.
func (r *runtimeStateOwner) parkSnapshot(sessionID string) (core.SessionRecord, core.ChildLife, bool) {
	var life core.ChildLife
	record, ok := r.controller().State.Sessions.Get(sessionID)
	if !ok {
		return record, life, false
	}
	inFlight, closing := r.inProgressCloseKind(sessionID)
	durable, hasDurable := r.controller().State.CloseKinds.Get(sessionID)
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
	meta, hasMeta := r.controller().State.Subagents.Get(sessionID)
	return record, core.ChildLifeOfWithAutoSuspend(record.State, r.parkRunning(sessionID), closing, hasMeta && meta.AutoSuspended, effective), true
}

// unparkable also reports whether the session is parked or being started from
// there, so that an unpark starts it or joins the start.
func (r *runtimeStateOwner) unparkable(sessionID string) (core.SessionRecord, core.ChildLife, bool) {
	active, ok := r.lifecycle[sessionID]
	record, life, found := r.parkSnapshot(sessionID)
	return record, life, found && (life == core.ChildLifeParked || ok && active.kind == lifecycleKindUnpark && active.isRunning())
}

// Wait for a park of this session, or a fence of its host, that is still
// running, if there is one. Cancelling the waiter leaves the holder alone.
func (r *RuntimeState) waitForPark(ctx context.Context, sessionID string, control *LifecycleControl) {
	pending := withOwner(r, func(owner *runtimeStateOwner) lifecycleWatch {
		if active, ok := owner.lifecycle[sessionID]; ok && (active.kind == lifecycleKindPark || active.kind == lifecycleKindFence) {
			return active.result.Clone()
		}
		return nil
	})
	if pending == nil {
		return
	}
	defer pending.Close()
	cancelled, stopCancelled := watchCancelled(ctx, control)
	defer stopCancelled()
	waitStarted := time.Now()
	select {
	case <-cancelled:
		server.RecordRequestWait(ctx, time.Since(waitStarted))
		return
	case <-ctx.Done():
		server.RecordRequestWait(ctx, time.Since(waitStarted))
		return
	case <-lifecycleResultReady(pending):
	}
	server.RecordRequestWait(ctx, time.Since(waitStarted))
	if _, err := runtimeStateWaitLifecycleResult(ctx, pending); err != nil {
		if ctx.Err() != nil {
			return
		}
		slog.Debug("the park a restart waited for failed", "session_id", sessionID, "error", errorChainText(err))
	}
	r.removeCompletedLifecycle(pending)
}

// HoldSessionInput records that input for the session is being routed, from
// before any wake it needs until the input is in the session's outbox or with
// its worker; the returned release ends the hold. The park decision refuses
// while a hold is registered, so a session woken for input is never parked
// before that input can be seen in the outbox or the worker. The holder
// takes it before the wake and the park reads it inside its serialized
// lifecycle, so a park either finishes before the wake (which then starts the
// session again) or sees the hold.
func (r *RuntimeState) HoldSessionInput(sessionID string) func() {
	withOwner(r, func(owner *runtimeStateOwner) struct{} {
		if owner.inputRouting == nil {
			owner.inputRouting = map[string]int{}
		}
		owner.inputRouting[sessionID]++
		return struct{}{}
	})
	var once sync.Once
	return func() {
		once.Do(func() {
			withOwner(r, func(owner *runtimeStateOwner) struct{} {
				if owner.inputRouting[sessionID] <= 1 {
					delete(owner.inputRouting, sessionID)
				} else {
					owner.inputRouting[sessionID]--
				}
				return struct{}{}
			})
		})
	}
}

// sessionInputRouting is whether a HoldSessionInput for the session is held.
func (r *RuntimeState) sessionInputRouting(sessionID string) bool {
	return withOwner(r, func(owner *runtimeStateOwner) bool { return owner.inputRouting[sessionID] > 0 })
}

// parkRunning is whether the session's worker is being taken away, by a park or
// by the fencing of its host. Input waits for the end of either.
func (r *runtimeStateOwner) parkRunning(sessionID string) bool {
	active, ok := r.lifecycle[sessionID]
	return ok && (active.kind == lifecycleKindPark || active.kind == lifecycleKindFence) && active.isRunning()
}
