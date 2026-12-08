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

func startupWorkerIsTerminal(state *core.SessionState) bool {
	if state == nil {
		return true
	}
	switch *state {
	case core.SessionStateError, core.SessionStateLost, core.SessionStateStopped, core.SessionStateDestroyedWithDataLoss:
		return true
	default:
		return false
	}
}

func startupWorkerStopped(ctx context.Context, sessionID string) (bool, error) {
	record, err := blocking(ctx, func() (*core.SessionRecord, error) {
		return store.ReadDurableSessionRecord(sessionID)
	})
	if err != nil {
		return false, err
	}
	if record == nil {
		return true, nil
	}
	// A readiness failure can record Error while the worker still holds its target.
	state := record.State
	return startupWorkerIsTerminal(&state) && (state != core.SessionStateError || record.Target == nil), nil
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
// turn runs or a prompt is queued. One failed stop never skips the rest,
// and a task that already ended is not a failure. The whole step is bound
// by [`PARK_TIMEOUT`], the park's own bound; a step that runs out leaves
// the idle reservation to refuse the park, which is retried.
func (r *RuntimeState) stopIdleBackgroundTasks(ctx context.Context, sessionID string) {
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

// Park a sub-agent whose turn ended and whose parent was told. A child
// that has work in flight or queued, or that is no longer running, is
// left as it is. Any failure leaves the child running; the caller logs it.
func (r *RuntimeState) ParkSubagent(ctx context.Context, childSessionID string) (controller.ParkOutcome, error) {
	return r.stopIdleSubagent(ctx, childSessionID, nil)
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
		outcome, err := r.stopIdleSubagent(ctx, childSessionID, &cause)
		if err != nil {
			return false, err
		}
		switch outcome {
		case controller.ParkOutcomeParked:
		case controller.ParkOutcomeBusy:
			slog.Info("child worker took work before startup rejection settled", "session_id", childSessionID)
			return false, nil
		case controller.ParkOutcomeNotRunning:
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
func parkOutcomeName(outcome controller.ParkOutcome) string {
	switch outcome {
	case controller.ParkOutcomeParked:
		return "Parked"
	case controller.ParkOutcomeBusy:
		return "Busy"
	case controller.ParkOutcomeNotRunning:
		return "NotRunning"
	}
	return fmt.Sprintf("ParkOutcome(%d)", int(outcome))
}

// The park lifecycle: stop an idle child's worker and record it
// `Parked`, or `Error` with `failure`.
func (r *RuntimeState) stopIdleSubagent(ctx context.Context, childSessionID string, failure *string) (controller.ParkOutcome, error) {
	housekeeping := failure == nil
	work := func(ctx context.Context, state *RuntimeState, sessionID string, _ LifecycleControl, sessionAdmission core.SessionAdmission) (daemonLifecycleResult, error) {
		// A park is short and not cancellable: a close that asks for
		// the child waits for it instead, so it never finds a worker
		// stopped under a record that still says running.
		if state.CloseIsRequested(sessionID) {
			return daemonLifecycleResultPark{value: controller.ParkOutcomeNotRunning}, nil
		}
		// The parent may have answered the child while its turn was
		// ending; the message is in the outbox before the worker has
		// it, so the park decision, serialized here, sees it. A
		// failed start has no task to lose.
		if failure == nil {
			undelivered, err := blocking(ctx, func() (bool, error) { return store.ChildHasUndeliveredMail(sessionID) })
			if err != nil {
				return nil, err
			}
			if undelivered {
				return daemonLifecycleResultPark{value: controller.ParkOutcomeBusy}, nil
			}
			// The park refuses while the harness tracks background
			// commands. The gate is open (the parent was told and its
			// grace turn is over, or nothing is alive) and no message of
			// the parent is waiting, so the child's own worker is asked
			// to stop them. Doing it here, in the serialized decision,
			// means a later message waits for this park instead of
			// finding its tasks gone.
			state.stopIdleBackgroundTasks(ctx, sessionID)
		}
		loaded, err := blocking(ctx, controller.ControllerLoad)
		if err != nil {
			return nil, err
		}
		executor := core.CancellableProcessExecutorWithTimeout(parkTimeout)
		var outcome controller.ParkOutcome
		if failure == nil {
			outcome, err = loaded.ParkSubagentWorker(ctx, &sessionAdmission, sessionID, executor, &state.sessionManager, nil)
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
			return controller.ParkOutcomeBusy, nil
		}
		return controller.ParkOutcomeNotRunning, err
	}
	r.publishRevision()
	parked, ok := result.(daemonLifecycleResultPark)
	if !ok {
		panic("a park returns its worker's reservation outcome")
	}
	return parked.value, nil
}

// Accept a durable wake and launch the worker. Its actor observes startup
// independently, including after daemon replacement.
func (r *RuntimeState) UnparkSubagent(ctx context.Context, childSessionID string) error {
	// A park still finishing would otherwise refuse this as a second
	// lifecycle operation; waiting for it keeps a `send_message` that raced
	// the park from failing.
	r.waitForSubagentPark(ctx, childSessionID)
	if state, found := r.SessionState(childSessionID); found && state == core.SessionStateParked {
		if _, err := r.runLifecycle(ctx, childSessionID, lifecycleKindUnpark,
			// A close cancels preparation or readiness observation, then
			// settles the child through its ordinary lifecycle.
			func(ctx context.Context, state *RuntimeState, sessionID string, control LifecycleControl, sessionAdmission core.SessionAdmission) (daemonLifecycleResult, error) {
				executor := newDaemonStageReportingExecutor(control.executor().WithDeadline(unparkTimeout), state, sessionID)
				loaded, err := blocking(ctx, controller.ControllerLoad)
				if err != nil {
					return nil, err
				}
				if err := loaded.UnparkSubagentWorker(ctx, &sessionAdmission, sessionID, nil, &executor); err != nil {
					return nil, err
				}
				return daemonLifecycleResultDone{}, nil
			}); err != nil {
			return err
		}
		r.publishRevision()
	}
	return nil
}

func (r *RuntimeState) childParkSnapshot(child string) (*core.SessionRecord, bool) {
	type snapshot struct {
		record  *core.SessionRecord
		running bool
	}
	found := withOwner(r, func(owner *runtimeStateOwner) snapshot {
		var record *core.SessionRecord
		if session, ok := owner.controller().State.Sessions.Get(child); ok {
			record = &session
		}
		return snapshot{record: record, running: owner.subagentParkRunning(child)}
	})
	return found.record, found.running
}

// Whether a park of this child has started and not finished.
func (r *RuntimeState) SubagentParkRunning(child string) bool {
	return withOwner(r, func(owner *runtimeStateOwner) bool { return owner.subagentParkRunning(child) })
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

func (r *runtimeStateOwner) subagentParkRunning(child string) bool {
	active, ok := r.lifecycle[child]
	return ok && active.kind == lifecycleKindPark && active.isRunning()
}
