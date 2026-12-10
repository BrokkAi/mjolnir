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
	"strings"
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
	return r.stopIdleSubagent(ctx, childSessionID, nil, nil, &completedOrdinal)
}

// Publish startup failure only after the child's worker has stopped.
// A busy worker keeps ownership of its original input. This failed-start
// stop is the daemon's: a seeded child whose worker writes its own typed
// startup failure settles through settleSeededStartup instead.
func (r *RuntimeState) failSubagentStart(ctx context.Context, childSessionID string, groupID string, cause string) (bool, error) {
	stopped, err := startupWorkerStopped(ctx, childSessionID)
	if err != nil {
		return false, err
	}
	if !stopped {
		// A seeded start settles through settleSeededStartup instead.
		outcome, err := r.stopIdleSubagent(ctx, childSessionID, &cause, nil, nil)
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
	if err := r.publishSubagentStartFailure(ctx, childSessionID, groupID, cause); err != nil {
		return false, err
	}
	return true, nil
}

// Fail the child's startup group and tell whoever waits on it: a reviewer's
// review host, or the parent through its finished-child reports.
func (r *RuntimeState) publishSubagentStartFailure(ctx context.Context, childSessionID string, groupID string, cause string) error {
	if _, err := blocking(ctx, func() (struct{}, error) {
		return struct{}{}, store.FailStartupGroup(childSessionID, groupID, cause)
	}); err != nil {
		return err
	}
	if r.isReviewerChild(childSessionID) {
		r.reportReviewerStartupRejection(childSessionID, cause)
		return nil
	}
	r.reconcileChildParentReports(ctx, childSessionID, "startup failure")
	return nil
}

// reconcileChildParentReports enqueues the finished-child reports of the
// child's parent, if it has one. A failure is logged: the reports reconcile
// again on the parent's next turn.
func (r *RuntimeState) reconcileChildParentReports(ctx context.Context, childSessionID string, after string) {
	parentSessionID := withOwner(r, func(owner *runtimeStateOwner) *string {
		if relation := owner.controller().State.Subagents.GetShared(childSessionID); relation != nil {
			parent := relation.ParentSessionID
			return &parent
		}
		return nil
	})
	if parentSessionID == nil {
		return
	}
	if err := r.reconcileParentReports(ctx, *parentSessionID); err != nil {
		slog.Warn("could not enqueue the parent's finished child reports after "+after, "child_session_id", childSessionID, "parent_session_id", *parentSessionID, "error", errorChainText(err))
	}
}

// Whether the child's worker settles its own start: a worker at
// RelayStartupFailureExitProtocol exits with a typed startup failure instead
// of waiting for the daemon to stop it. A session no worker has attached to
// yet runs a worker this build launched, which is current.
func workerExitsOnStartupFailure(ctx context.Context, sessionID string) (bool, error) {
	type negotiated struct {
		protocol uint32
		known    bool
	}
	found, err := blocking(ctx, func() (negotiated, error) {
		protocol, known, err := store.LoadNegotiatedWorkerProtocol(sessionID)
		return negotiated{protocol: protocol, known: known}, err
	})
	if err != nil {
		return false, err
	}
	return !found.known || found.protocol >= core.RelayStartupFailureExitProtocol, nil
}

// seededStartup is what one settlement round reads.
type seededStartup struct {
	input core.SeededStartupInput
	// brief is the command ID of the seeded brief.
	brief string
	// refused is the first required setting the worker refused, if any.
	refused *refusedSetting
	// lastError is the durable record's recorded failure, if any.
	lastError *string
}

// refusedSetting is a required seeded setting and the worker's refusal.
type refusedSetting struct {
	key, value, refusal string
}

// failureCause is the most specific cause the worker's records give: the
// refused setting with its refusal, then the record's failure, then the
// rejection the caller observed.
func (r *RuntimeState) failureCause(sessionID string, read *seededStartup, observed string) string {
	switch {
	case read.refused != nil:
		return fmt.Sprintf("%s: %s", r.startupConfigurationContext(sessionID, read.refused.key, read.refused.value), read.refused.refusal)
	case read.lastError != nil && !strings.Contains(observed, *read.lastError):
		return *read.lastError
	default:
		return observed
	}
}

// The worker's own durable records of a seeded child's start: the brief's
// acceptance receipt, a refused required setting, and the session record.
func seededStartupFacts(ctx context.Context, sessionID string, groupID string) (seededStartup, error) {
	return blocking(ctx, func() (seededStartup, error) {
		var read seededStartup
		input := &read.input
		// The record first, then the receipts: a receipt recorded before the
		// record turned terminal is always seen with it. Read the other way
		// round, a brief accepted between the two reads would be lost behind
		// a terminal record.
		record, err := store.ReadDurableSessionRecord(sessionID)
		if err != nil {
			return read, err
		}
		if record != nil {
			state := record.State
			input.Record = &state
			read.lastError = record.LastError
		}
		steps, err := store.LoadStartupGroup(sessionID, groupID)
		if err != nil {
			return read, err
		}
		// The brief's command ID is the one the worker was seeded with,
		// whatever the group's rows still hold.
		read.brief = store.StartupStepID(groupID, "prompt")
		_, accepted, err := store.LoadPromptPromotion(sessionID, read.brief)
		if err != nil {
			return read, err
		}
		input.BriefAccepted = accepted
		for _, step := range steps {
			decoded, err := store.UnmarshalStartupStep([]byte(step.StepJSON))
			if err != nil {
				return read, fmt.Errorf("invalid durable startup step: %w", err)
			}
			if configure, ok := decoded.(store.StartupStepConfigure); ok && !configure.Optional {
				rejection, done, err := store.LoadConfigResult(sessionID, step.CommandID)
				if err != nil {
					return read, err
				}
				if done && rejection != nil && read.refused == nil {
					read.refused = &refusedSetting{key: configure.Key, value: configure.Value, refusal: *rejection}
				}
				input.RequiredSettingRefused = read.refused != nil
			}
		}
		return read, nil
	})
}

// Settle a seeded child's rejected start from what its worker recorded
// (#1816). The worker owns the outcome: it either accepts the brief or exits
// with its typed startup failure, so the daemon never stops it. A close or
// destroy that ends the child first settles the group without a failure
// report. SeededStartupOutcomeOf is the only decision, for every worker. A
// worker older than RelayStartupFailureExitProtocol never exits on its own,
// so while its start is undecided the daemon's failed-start stop does what a
// current worker does itself, stop and record Error; it decides nothing, and
// every result but a completed stop is read again from the records.
// An Error record from a legacy worker may be a readiness-watchdog failure,
// so its worker must be stopped before the failure is published.
//
// It reports true once the group is settled, and false when the worker
// accepted the brief, so the caller observes the brief instead. Waits end
// with wait; database work runs under ctx.
func (r *RuntimeState) settleSeededStartup(ctx context.Context, wait context.Context, sessionID string, groupID string, reason string, refusalKnown bool) (bool, error) {
	r.waitForRunningCreate(ctx, sessionID)
	backoff := 100 * time.Millisecond
	for {
		facts, err := seededStartupFacts(ctx, sessionID, groupID)
		if err != nil {
			return false, err
		}
		outcome := core.SeededStartupOutcomeOf(&facts.input)
		if outcome == core.SeededStartupPending || (outcome == core.SeededStartupFailed && facts.input.Record != nil && *facts.input.Record == core.SessionStateError) {
			// Read each round: a legacy worker can attach after the first
			// look.
			exits, err := workerExitsOnStartupFailure(ctx, sessionID)
			if err != nil {
				return false, err
			}
			if exits && outcome == core.SeededStartupFailed {
				// The readiness watchdog can record Error before a modern
				// worker exits. A target-bearing Error is not proof of death.
				stopped, err := startupWorkerStopped(ctx, sessionID)
				if err != nil {
					return false, err
				}
				if !stopped {
					stopped, err = blocking(ctx, func() (bool, error) {
						loaded, err := controller.ControllerLoad()
						if err != nil {
							return false, err
						}
						executor := core.CancellableProcessExecutorWithTimeout(parkTimeout)
						return loaded.SuspendWorkerConfirmedDead(sessionID, executor)
					})
					if err != nil {
						return false, err
					}
				}
				if !stopped {
					outcome = core.SeededStartupPending
				} else {
					// Read again after the probe: the worker may have promoted
					// its brief while the liveness command was in flight.
					facts, err = seededStartupFacts(ctx, sessionID, groupID)
					if err != nil {
						return false, err
					}
					outcome = core.SeededStartupOutcomeOf(&facts.input)
				}
			}
			// Exhausted retries do not themselves prove a refusal. An
			// undecided legacy worker keeps running until its records decide.
			if !exits && (refusalKnown || facts.input.RequiredSettingRefused ||
				(facts.input.Record != nil && *facts.input.Record == core.SessionStateError)) {
				// Do not publish an Error until the legacy worker has stopped.
				outcome = core.SeededStartupPending
				// The stop reserves the worker and checks its protocol and
				// the brief's receipt itself, so a current replacement or a
				// worker that took its brief is never stopped here.
				resolvedReason := r.failureCause(sessionID, &facts, reason)
				parked, err := r.stopIdleSubagent(ctx, sessionID, &resolvedReason, &facts.brief, nil)
				if err != nil {
					return false, err
				}
				if parked == core.ParkOutcomeParked {
					// The worker is stopped and its record says Error.
					outcome = core.SeededStartupFailed
				}
				// Otherwise (Busy: it took work, or it is current;
				// NotRunning: a close holds it) its records decide.
			}
		}
		switch outcome {
		case core.SeededStartupStarted:
			slog.Info("child worker accepted its brief; startup rejection not published", "session_id", sessionID)
			return false, nil
		case core.SeededStartupFailed:
			cause := r.failureCause(sessionID, &facts, reason)
			if err := r.publishSubagentStartFailure(ctx, sessionID, groupID, cause); err != nil {
				return false, err
			}
			r.noticeStartupFailed(sessionID, cause)
			return true, nil
		case core.SeededStartupEnded:
			if _, err := blocking(ctx, func() (struct{}, error) {
				return struct{}{}, store.DismissEndedStartupGroup(sessionID, groupID)
			}); err != nil {
				return false, err
			}
			slog.Info("child ended before its startup settled; startup group dismissed", "session_id", sessionID)
			r.reconcileChildParentReports(ctx, sessionID, "its startup ended")
			r.publishRevision()
			return true, nil
		case core.SeededStartupPending:
		}
		if !sleepUnlessDone(wait, backoff) {
			return false, wait.Err()
		}
		backoff = min(backoff*2, time.Second)
	}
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
// `Parked`, or `Error` with `failure`. A housekeeping park and a seeded
// start's legacy stop are automatic: each defers, as Busy, to whatever owns
// the session (a person's queued request, a running lifecycle such as a
// close, a worker restart), and its caller looks again later.
func (r *RuntimeState) stopIdleSubagent(ctx context.Context, childSessionID string, failure *string, seededBrief *string, judgedOrdinal *uint64) (core.ParkOutcome, error) {
	housekeeping := failure == nil
	yields := housekeeping || seededBrief != nil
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
			outcome, err = loaded.FailSubagentStartWorker(ctx, &sessionAdmission, sessionID, *failure, seededBrief, executor, &state.sessionManager)
		}
		if err != nil {
			return nil, err
		}
		slog.Info("sub-agent park finished", "session_id", sessionID, "outcome", parkOutcomeName(outcome))
		return daemonLifecycleResultPark{value: outcome}, nil
	}
	var result daemonLifecycleResult
	var err error
	if yields {
		result, err = r.runHousekeepingPark(ctx, childSessionID, work)
	} else {
		result, err = r.runLifecycle(ctx, childSessionID, lifecycleKindPark, work)
	}
	if err != nil {
		var deferred *parkDeferred
		if yields && errors.As(err, &deferred) {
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

// Accept a durable wake and launch the worker. Its actor observes startup
// independently, including after daemon replacement.
func (r *RuntimeState) UnparkSubagent(ctx context.Context, childSessionID string) error {
	// A park still finishing would otherwise refuse this as a second
	// lifecycle operation; waiting for it keeps a `send_message` that raced
	// the park from failing.
	r.waitForSubagentPark(ctx, childSessionID)
	if _, life, _, found := r.ChildParkSnapshot(childSessionID); found && life == core.ChildLifeParked {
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
		_, closing := owner.inProgressCloseKind(child)
		record, life := childParkView(record, owner.subagentParkRunning(child), closing)
		return snapshot{record: record, life: life, closeRequested: closing, found: true}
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
