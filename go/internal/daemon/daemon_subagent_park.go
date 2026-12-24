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
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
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
	work := func(ctx context.Context, state *RuntimeState, sessionID string, control LifecycleControl, sessionAdmission core.SessionAdmission) (_ daemonLifecycleResult, err error) {
		// A park is short and no person can cancel it: a close that asks
		// for the child waits for it instead, so it never finds a worker
		// stopped under a record that still says running. Only the
		// daemon's shutdown stops one, in its commands and its waits. The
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

// prepareUnparkWorker runs on the joinable lifecycle before foreground admission.
func (t *lifecycleTask) prepareUnparkWorker(ctx context.Context, timeout time.Duration) (*controller.PreparedWindowsWake, error) {
	type placement struct {
		windows bool
		err     error
	}
	target := withOwner(t.state, func(owner *runtimeStateOwner) placement {
		loaded := owner.controller()
		session := loaded.State.Sessions.GetShared(t.sessionID)
		if session == nil || session.Target == nil {
			return placement{}
		}
		backend, err := targets.BackendLocator(session.Target, session, &loaded.Config)
		if err != nil {
			return placement{err: err}
		}
		windows, ok := targets.WindowsTargetOf(&backend)
		return placement{windows: ok && !windows.Local()}
	})
	if target.err != nil {
		return nil, target.err
	}
	if !target.windows {
		return nil, nil
	}
	attempt, refusal := t.state.sessionGate().TryStart(t.sessionID, core.BackgroundWorkWorkerPreparation)
	if refusal != nil {
		if refusal.Cause == core.RefusalCauseDaemonDraining || core.UpgradeIsDraining() {
			return nil, core.UpgradeHandoffWaitingRefusal()
		}
		return nil, fmt.Errorf("cannot prepare parked worker while session is busy: %v", refusal.Holders)
	}
	defer attempt.Release()
	prepCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	cancelled, stopCancelled := watchCancelled(prepCtx, &t.operationControl)
	defer stopCancelled()
	go func() {
		select {
		case <-cancelled:
			cancel()
		case <-prepCtx.Done():
		}
	}()
	loaded, err := blocking(prepCtx, controller.ControllerLoad)
	if err != nil {
		return nil, err
	}
	// The deadline covers preparation commands, while transfers remain untimed (#1571), as in the wake callback.
	prepared, err := prepareWindowsBeforeAdmission(prepCtx, t.operationControl.shutdown, attempt.Cancellation(), timeout, false, func(ctx context.Context, executor core.CancellableProcessExecutor) (*controller.PreparedWindowsWake, error) {
		return loaded.PrepareWindowsWake(ctx, t.sessionID, executor)
	})
	if err != nil {
		prepared.Close()
		return nil, err
	}
	if attempt.Cancelled() || t.cancelled.Load() || prepCtx.Err() != nil {
		prepared.Close()
		return nil, core.OperationCancelled("parked worker preparation interrupted")
	}
	return prepared, nil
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
	// A park still finishing would otherwise refuse this as a second
	// lifecycle operation; waiting for it keeps input that raced the park from
	// failing.
	r.waitForPark(ctx, sessionID)
	r.CancelOrWaitIdleAutoSuspend(ctx, sessionID)
	if err := ctx.Err(); err != nil {
		return false, err
	}
	life, waking := withOwner2(r, func(owner *runtimeStateOwner) (core.ChildLife, bool) {
		_, life, waking := owner.unparkable(sessionID)
		return life, waking
	})
	if !waking {
		if life == core.ChildLifeAutoSuspended {
			return true, r.resumeAutoSuspendedChild(ctx, sessionID)
		}
		return false, nil
	}
	watch, err := r.startOrJoinLifecycleControlledWork(ctx, sessionID, lifecycleKindUnpark, nil, nil, nil, unparkWork)
	if err != nil {
		return false, err
	}
	defer watch.Close()
	_, err = runtimeStateWaitLifecycleResult(ctx, watch)
	r.removeCompletedLifecycle(watch)
	if err != nil {
		return false, err
	}
	r.publishRevision()
	return true, nil
}

// unparkWork accepts a durable wake and launches the worker. Its actor observes
// startup independently, including after daemon replacement. A close cancels
// preparation or readiness observation, then settles the session through its
// ordinary lifecycle.
func unparkWork(ctx context.Context, state *RuntimeState, sessionID string, control LifecycleControl, sessionAdmission core.SessionAdmission, prepared *controller.PreparedWindowsWake) (daemonLifecycleResult, error) {
	started := time.Now()
	executor := newDaemonStageReportingExecutor(control.executor().WithDeadline(unparkTimeout), state, sessionID)
	loaded, err := blocking(ctx, controller.ControllerLoad)
	if err != nil {
		return nil, err
	}
	if err := loaded.UnparkSession(ctx, &sessionAdmission, sessionID, nil, &executor, prepared); err != nil {
		return nil, err
	}
	slog.Info("parked session started", "session_id", sessionID, "elapsed_ms", time.Since(started).Milliseconds())
	return daemonLifecycleResultDone{}, nil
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

// wakeForPrompt is EnsureSessionAwakeForInput for a person's prompt. Nobody
// knows whether the agent of a parked session takes images, so a prompt that
// has some is checked once the agent has said so.
func (r *RuntimeState) wakeForPrompt(ctx context.Context, sessionID string, images bool) (release func(), err error) {
	release, started, err := r.ensureSessionAwake(ctx, sessionID)
	if err != nil || !started || !images {
		return release, err
	}
	sessions := r.sessionManager.Client()
	err = waitForStartedWorker(ctx, sessions, sessionID)
	if err == nil {
		var handle client.SessionHandle
		if handle, err = sessions.Session(ctx, sessionID); err == nil {
			if view := handle.View(); view.Snapshot != nil && !view.Snapshot.Operational.Get().AcceptsPromptImages() {
				err = core.RefusalPreconditionf("this session does not support image prompts")
			}
		}
	}
	if err != nil {
		release()
		return nil, err
	}
	return release, nil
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
	started := time.Now()
	result, err := r.runHousekeepingPark(ctx, sessionID, func(ctx context.Context, state *RuntimeState, sessionID string, control LifecycleControl, sessionAdmission core.SessionAdmission) (_ daemonLifecycleResult, err error) {
		// Only the daemon's shutdown stops this park, as in stopIdleSubagent.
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
		outcome, refused, err := loaded.ParkIdleSession(ctx, &sessionAdmission, sessionID, controller.IdlePark{Terms: terms, Settle: state.settlePublishedSession},
			executor.WithDeadline(parkTimeout), &state.sessionManager)
		if err != nil {
			return nil, err
		}
		if outcome == core.ParkOutcomeNotRunning {
			refused = idleParkNotRunning
		}
		return daemonLifecycleResultPark{value: outcome, refused: refused}, nil
	})
	if err != nil {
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
// running, if there is one.
func (r *RuntimeState) waitForPark(ctx context.Context, sessionID string) {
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
