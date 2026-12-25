// Port of mj-daemon/src/daemon/restart.rs.

package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// restartWorkspaceHold keeps the workspace open across all preparation passes.
// For Restart the task watching the lifecycle result owns the admitted hold.
type restartWorkspaceHold struct {
	gate *async.RwLock[struct{}]
	once sync.Once
}

func (h *restartWorkspaceHold) release() {
	h.once.Do(h.gate.RUnlock)
}

// Restart only the worker and harness inside the retained environment.
func (r *RuntimeState) RestartSession(ctx context.Context, sessionID string, acknowledgeContainerRecreation bool) error {
	return r.RestartSessionControlled(ctx, sessionID, acknowledgeContainerRecreation, nil)
}

func (r *RuntimeState) RestartSessionControlled(ctx context.Context, sessionID string, acknowledgeContainerRecreation bool, control *LifecycleControl) error {
	started, err := r.startRestartSession(ctx, sessionID, acknowledgeContainerRecreation, control)
	if err != nil {
		return err
	}
	defer started.result.Close()
	defer started.acceptance.Close()
	defer started.dropDestroyAdmission()
	_, err = runtimeStateWaitLifecycleResult(ctx, started.result)
	return err
}

func (r *RuntimeState) startRestartSession(ctx context.Context, sessionID string, acknowledgeContainerRecreation bool, control *LifecycleControl) (startedLifecycle, error) {
	workspaceID, err := blocking(ctx, func() (string, error) {
		loaded, err := controller.ControllerLoad()
		if err != nil {
			return "", err
		}
		session := loaded.State.Sessions.GetShared(sessionID)
		if session == nil {
			return "", fmt.Errorf("unknown session %s", sessionID)
		}
		return session.WorkspaceID, nil
	})
	if err != nil {
		return startedLifecycle{}, err
	}
	gate := r.workspaceResumeGate(workspaceID)
	gate.RLock()
	hold := &restartWorkspaceHold{gate: gate}

	encoded, err := core.SerdeJSON(acknowledgeContainerRecreation)
	if err != nil {
		hold.release()
		return startedLifecycle{}, err
	}
	key := string(encoded)
	accepted, acceptance := async.NewWatch[*async.Result[struct{}]](nil)
	start := lifecycleStartRequest(key, &workspaceID, control)
	start.wakesParked = true
	operation, err := r.admitLifecycleMode(ctx, sessionID, lifecycleKindRestart,
		start, acceptance, admissionModeFreshRequest, false,
		func(ctx context.Context, state *RuntimeState, sessionID string, control LifecycleControl, sessionAdmission core.SessionAdmission, prepared *controller.PreparedWorker) (daemonLifecycleResult, error) {
			loaded, err := blocking(ctx, controller.ControllerLoad)
			if err != nil {
				return nil, err
			}
			if err := refuseRestartDuringMove(sessionID); err != nil {
				return nil, err
			}
			executor := newDaemonStageReportingExecutor(control.executor(), state, sessionID)
			if err := loaded.RestartSessionWorker(ctx, &sessionAdmission, sessionID, &executor, &state.sessionManager, true, func() {
				accepted.SendReplace(&async.Result[struct{}]{})
			}, state.restartWorker(&loaded, sessionID, control, prepared)); err != nil {
				return nil, err
			}
			if err := state.ReloadController(ctx); err != nil {
				return nil, err
			}
			return daemonLifecycleResultDone{}, nil
		})
	if err != nil {
		hold.release()
		return startedLifecycle{}, err
	}
	// This task alone releases the hold and closes acceptance, including
	// when a joined Restart or a parked wake never runs this request's work.
	result := operation.result.Clone()
	goLogged("restart workspace admission", func() {
		defer result.Close()
		if _, err := runtimeStateWaitLifecycleResult(context.Background(), result); err != nil {
			slog.Debug("the Restart holding a workspace admission ended with a failure", "session_id", sessionID, "error", errorChainText(err))
		}
		hold.release()
		accepted.Close()
	})
	return operation, nil
}

// Every pass can ask again if a settings edit invalidates the prepared launch.
func (r *RuntimeState) restartWorker(loaded *controller.Controller, id string, control LifecycleControl, prepared *controller.PreparedWorker) controller.LifecycleWorker {
	prepare := func(ctx context.Context, cancelled *atomic.Bool) (*controller.PreparedWorker, error) {
		return prepareWindowsBeforeAdmission(ctx, control.shutdown, cancelled, 0, false, func(ctx context.Context, inner core.CancellableProcessExecutor) (*controller.PreparedWorker, error) {
			executor := newDaemonStageReportingExecutor(inner, r, id)
			return loaded.PrepareRestartWorker(ctx, id, &executor), nil
		})
	}
	return controller.LifecycleWorker{Prepared: prepared, Request: &lifecyclePreparation{prepare: prepare}}
}

// refuseRestartDuringMove refuses while an unfinished Move holds the session's
// source environment for a retry. Call it under the session's worker permit, or
// under the owner lock while no lifecycle runs.
func refuseRestartDuringMove(sessionID string) error {
	operation, err := store.LoadMoveOperation(sessionID)
	if err != nil {
		return err
	}
	if core.WorkerRestartMachineAdmission(operation != nil && operation.HoldsSourceEnvironment(), false) != core.WorkerRestartMachineEffectWriteIntent {
		return errors.New("a Move still owns this environment; retry Move on its recorded destination")
	}
	return nil
}

// Recover an accepted Restart after a daemon replacement. Its durable
// phase distinguishes a completed restore from a request that had only
// begun stopping the old worker.
func (r *RuntimeState) recoverRestarts(ctx context.Context, intents []store.SessionRestartIntent) (map[string]struct{}, error) {
	owned := map[string]struct{}{}
	for _, intent := range intents {
		sessionID := intent.SessionID
		cancelRequested := intent.Phase == store.SessionRestartPhaseCancelRequested
		if cancelRequested && intent.ContainerUpgrade == nil {
			if err := store.RecoverCancelledSessionRestart(sessionID, intent.OperationID); err != nil {
				return nil, err
			}
			slog.Info("retired a Restart cancelled before daemon replacement", "session_id", sessionID)
			continue
		}
		currentState := withOwner(r, func(owner *runtimeStateOwner) *core.SessionState {
			if record := owner.controller().State.Sessions.GetShared(sessionID); record != nil {
				state := record.State
				return &state
			}
			return nil
		})
		if intent.Automatic && intent.Phase == store.SessionRestartPhaseStopping &&
			currentState != nil && (*currentState == core.SessionStateRunning || *currentState == core.SessionStateDisconnected) {
			if err := store.FinishSessionRestart(sessionID, intent.OperationID); err != nil {
				return nil, err
			}
			slog.Info("cancelled an unstarted legacy automatic container recreation", "session_id", sessionID)
			continue
		}
		superseded := restartIntentWasSuperseded(currentState, intent.Phase)
		if superseded && intent.ContainerUpgrade == nil {
			if err := store.CancelSessionRestart(sessionID); err != nil {
				return nil, err
			}
			stateText := "None"
			if currentState != nil {
				stateText = "Some(" + sessionStateVariantName(*currentState) + ")"
			}
			slog.Info("discarded stale Restart intent superseded by a later lifecycle", "session_id", sessionID, "state", stateText)
			continue
		}
		key := "recovery:" + intent.OperationID
		kind := lifecycleKindRestart
		if intent.ContainerUpgrade != nil {
			kind = lifecycleKindUpgradeContainer
		}
		// A recovered intent keeps the rules it was started with, including an
		// automatic one's refusal to interrupt work.
		work := func(ctx context.Context, state *RuntimeState, sessionID string, control LifecycleControl, sessionAdmission core.SessionAdmission, prepared *controller.PreparedWorker) (daemonLifecycleResult, error) {
			return state.restartAdmittedInner(ctx, &sessionAdmission, sessionID, control, intent, prepared)
		}
		var phase lifecyclePhase = lifecyclePhaseExecuting{}
		switch {
		case superseded:
			phase, work = lifecyclePhaseCancellingRestart{}, retireSupersededUpgrade(intent.OperationID)
		case cancelRequested:
			phase, work = lifecyclePhaseCancellingRestart{}, retireCancelledUpgrade(intent.OperationID)
		case intent.IsCommittedContainerUpgrade():
			phase = lifecyclePhaseRetiringContainer{}
		}
		started, err := r.admitLifecycleMode(ctx, sessionID, kind, lifecycleStart{
			origin:              core.LifecycleOriginAutomatic,
			resumeWorkspaceID:   nil,
			requestKey:          &key,
			control:             nil,
			phase:               phase,
			moveOperationID:     nil,
			deferrableAdmission: nil,
			holdsThroughDrain:   false,
		}, nil, admissionModeReplay, false, work)
		if err != nil {
			return nil, err
		}
		started.destroyAdmission.Release()
		result := started.result
		owned[sessionID] = struct{}{}
		state := r
		channel := result.Clone()
		goLogged("restart recovery", func() {
			defer channel.Close()
			outcome, err := runtimeStateWaitLifecycleResult(context.Background(), result)
			result.Close()
			if err != nil {
				slog.Warn("interrupted Restart needs attention", "session_id", sessionID, "error", errorChainText(err))
				state.pushNoticef(sessionID, "Restart could not recover automatically: %s", errorChainText(err))
			} else {
				switch outcome.(type) {
				case daemonLifecycleResultDone, daemonLifecycleResultDeferredCleanup:
				case daemonLifecycleResultMove, daemonLifecycleResultPark:
					panic("restart recovery returned another lifecycle result")
				}
			}
			state.removeCompletedLifecycle(channel)
		})
	}
	return owned, nil
}

// retireCancelledUpgradeLocked starts the lifecycle that ends an upgrade whose
// own lifecycle has already failed.
func (r *RuntimeState) retireCancelledUpgradeLocked(owner *runtimeStateOwner, sessionID, intentID string) (startedLifecycle, error) {
	key := "retire:" + intentID
	start := lifecycleStartRequest(key, nil, nil).holdingThroughDrain()
	start.phase = lifecyclePhaseCancellingRestart{}
	return r.admitLifecycleLocked(owner, sessionID, lifecycleKindUpgradeContainer, start,
		lifecycleAdmissionOptions{mode: admissionModeFreshRequest}, retireCancelledUpgrade(intentID))
}

// retireCancelledUpgrade is the work of a lifecycle that starts in
// lifecyclePhaseCancellingRestart: like any cancelled Restart, it releases the
// intent it holds as it ends. The session stays held for that long, because a
// Nitro host refuses the next upgrade until the last one is released.
func retireCancelledUpgrade(intentID string) lifecycleWork {
	return func(_ context.Context, state *RuntimeState, sessionID string, _ LifecycleControl, _ core.SessionAdmission, _ *controller.PreparedWorker) (daemonLifecycleResult, error) {
		if err := state.bindRestartIntent(sessionID, intentID); err != nil {
			return nil, err
		}
		if err := store.RequestSessionRestartCancel(sessionID, intentID); err != nil {
			return nil, err
		}
		return daemonLifecycleResultDone{}, nil
	}
}

// retireSupersededUpgrade is the work that ends a recorded upgrade which a
// later operation left behind. It removes the tag and the row alone: what else
// is recorded, such as a suspend's saved generation, belongs to that later
// operation. It does not bind the intent, whose ordinary release takes both.
func retireSupersededUpgrade(intentID string) lifecycleWork {
	return func(ctx context.Context, state *RuntimeState, sessionID string, _ LifecycleControl, _ core.SessionAdmission, _ *controller.PreparedWorker) (daemonLifecycleResult, error) {
		if err := state.releaseRestartIntentWith(ctx, sessionID, intentID, func(sessionID, _ string) error {
			return store.CancelSessionRestart(sessionID)
		}); err != nil {
			return nil, err
		}
		slog.Info("retired a container upgrade superseded by a later lifecycle", "session_id", sessionID, "operation_id", intentID)
		loaded, err := controller.ControllerLoad()
		if err != nil {
			return nil, err
		}
		// Startup passed over this session's retained target while this ran.
		record := loaded.State.Sessions.GetShared(sessionID)
		if record != nil && record.State == core.SessionStateStopped && record.Target != nil && retainedCleanupIsDue(&loaded, sessionID) {
			return daemonLifecycleResultDeferredCleanup{}, nil
		}
		return daemonLifecycleResultDone{}, nil
	}
}

func (r *RuntimeState) restartAdmitted(ctx context.Context, sessionAdmission *core.SessionAdmission, sessionID string, control LifecycleControl, intent store.SessionRestartIntent) (daemonLifecycleResult, error) {
	return r.restartAdmittedInner(ctx, sessionAdmission, sessionID, control, intent, nil)
}

func (r *RuntimeState) restartAdmittedInner(ctx context.Context, sessionAdmission *core.SessionAdmission, sessionID string, control LifecycleControl, intent store.SessionRestartIntent, prepared *controller.PreparedWorker) (daemonLifecycleResult, error) {
	cancelled := control.Cancelled
	moveOperation, err := store.LoadMoveOperation(sessionID)
	if err != nil {
		return nil, err
	}
	if moveOperation != nil && moveOperation.HoldsSourceEnvironment() {
		return nil, errors.New("a Move still owns this environment; retry Move on its recorded destination")
	}
	if intent.SessionID != sessionID {
		return nil, errors.New("Restart intent belongs to another session")
	}
	if err := r.bindRestartIntent(sessionID, intent.OperationID); err != nil {
		return nil, err
	}
	// Admission and settings edits serialize in the database writer. Read
	// only after admission, so no accepted edit can be missed or race this plan.
	type reloaded struct {
		controller controller.Controller
		err        error
	}
	reload, err := core.SpawnBlocking(func() reloaded {
		loaded, err := controller.ControllerLoad()
		return reloaded{controller: loaded, err: err}
	}).Join(ctx)
	if err != nil {
		return nil, fmt.Errorf("reload controller after Restart admission: %w", err)
	}
	if reload.err != nil {
		return nil, reload.err
	}
	loaded := reload.controller
	if prepared == nil {
		slog.Info("starting daemon-owned Restart", "session_id", sessionID, "operation_id", intent.OperationID, "phase", intent.Phase)
	}

	if intent.ContainerUpgrade != nil {
		// A committed upgrade owns this session until it finishes, so an error
		// recorded over it is not the session's outcome. Older daemons recorded
		// one when the replacement's harness failed. Resume is refused from the
		// commit on, so the session must keep offering the retry. An error under
		// a pending upgrade is the source's own and stays.
		if current := loaded.State.Sessions.GetMut(sessionID); current != nil && current.State == core.SessionStateError && intent.IsCommittedContainerUpgrade() {
			current.State = core.SessionStateRunning
			current.LastError = nil
			current.UpdatedAt = core.FormatChronoRFC3339(time.Now())
			if err := store.SaveLifecycleSession(current); err != nil {
				return nil, err
			}
			if err := r.ReloadController(ctx); err != nil {
				return nil, err
			}
		}
		return r.upgradeContainerAdmitted(ctx, sessionAdmission, &loaded, control, intent, nil)
	}

	// A completed in-place restore or fallback resume can only be Running
	// after the durable phase advanced beyond Stopping. The latter remains
	// retryable if the daemon stopped before it sealed a checkpoint.
	if intent.Phase != store.SessionRestartPhaseStopping {
		if record := loaded.State.Sessions.GetShared(sessionID); record != nil && record.State == core.SessionStateRunning {
			if err := r.releaseRestartIntentWith(ctx, sessionID, intent.OperationID, store.CompleteSessionRestart); err != nil {
				return nil, err
			}
			slog.Info("completed recovered Restart intent for an already running session", "session_id", sessionID)
			return daemonLifecycleResultDone{}, nil
		}
	}

	executor := newDaemonStageReportingExecutor(control.executor(), r, sessionID)

	if intent.Phase == store.SessionRestartPhaseRecreatingContainer {
		if err := r.restartRecreateContainer(ctx, sessionID, &loaded, &intent, &executor, cancelled); err != nil {
			return nil, err
		}
		if err := r.releaseRestartIntent(ctx, sessionID, intent.OperationID); err != nil {
			return nil, err
		}
		return daemonLifecycleResultDone{}, nil
	}

	if intent.Phase == store.SessionRestartPhaseFallback {
		if err := ensureTargetUnavailableForFallback(&loaded, sessionID, &executor); err != nil {
			return nil, err
		}
		slog.Info("Restart selected suspend-and-resume fallback", "session_id", sessionID)
		if err := r.restartFallback(ctx, sessionAdmission, sessionID, intent.OperationID, &loaded, &executor, cancelled); err != nil {
			return nil, err
		}
		if err := r.releaseRestartIntent(ctx, sessionID, intent.OperationID); err != nil {
			return nil, err
		}
		return daemonLifecycleResultDone{}, nil
	}

	found := loaded.State.Sessions.GetShared(sessionID)
	if found == nil {
		return nil, fmt.Errorf("unknown session %s", sessionID)
	}
	record := *found

	// Older daemons recorded a handoff before closing the relay. Without
	// that record an interrupted Stopping intent still has a live worker.
	if intent.Phase == store.SessionRestartPhaseStopping && intent.Handoff == nil && intent.CheckpointSHA256 == nil {
		if record.State == core.SessionStateClosing {
			current := loaded.State.Sessions.GetMut(sessionID)
			if current == nil {
				return nil, errors.New("session disappeared")
			}
			current.State = core.SessionStateRunning
			current.UpdatedAt = core.FormatChronoRFC3339(time.Now())
			if err := store.SaveLifecycleSession(current); err != nil {
				return nil, err
			}
			if err := r.ReloadController(ctx); err != nil {
				return nil, err
			}
		}
		if err := loaded.RestartSessionWorker(ctx, sessionAdmission, sessionID, &executor, &r.sessionManager, !intent.Automatic, func() {}, r.restartWorker(&loaded, sessionID, control, prepared)); err != nil {
			return nil, err
		}
		if err := r.releaseRestartIntent(ctx, sessionID, intent.OperationID); err != nil {
			return nil, err
		}
		if err := r.ReloadController(ctx); err != nil {
			return nil, err
		}
		return daemonLifecycleResultDone{}, nil
	}

	if !restartCheckpointMatches(&record, &intent) {
		return nil, errors.New("Restart checkpoint identity is absent or no longer matches the sealed session checkpoint; retaining the target")
	}
	if intent.Phase == store.SessionRestartPhaseRestoringInPlace {
		reconnected, err := loaded.ReconnectLegacyRestart(ctx, sessionID, &executor)
		if err != nil {
			return nil, err
		}
		if reconnected {
			if err := r.releaseRestartIntent(ctx, sessionID, intent.OperationID); err != nil {
				return nil, err
			}
			return daemonLifecycleResultDone{}, nil
		}
	}
	if err := advanceRestartPhase(ctx, sessionID, intent.OperationID, store.SessionRestartPhaseRestoringInPlace); err != nil {
		return nil, err
	}
	_, restartErr, err := loaded.RestoreSessionInPlaceForRestart(ctx, sessionID, record.LastProfile, record.TargetTemplateID, &executor)
	if err != nil {
		return nil, fmt.Errorf("restore Restart in the retained target: %w", err)
	}
	switch failure := restartErr.(type) {
	case nil:
		slog.Info("Restart restored the worker in the retained target", "session_id", sessionID)
		if err := r.releaseRestartIntentWith(ctx, sessionID, intent.OperationID, store.CompleteSessionRestart); err != nil {
			return nil, err
		}
		return daemonLifecycleResultDone{}, nil
	case controller.InPlaceRestartErrorPreflight:
		return nil, fmt.Errorf("Restart preflight failed; retained target was not cleaned up: %w", failure.Value)
	case controller.InPlaceRestartErrorRestore:
		return nil, failure.Value
	case controller.InPlaceRestartErrorCancelled:
		return nil, failure.Value
	default:
		return nil, restartErr
	}
}

func (r *RuntimeState) releaseRestartIntent(ctx context.Context, sessionID string, intentID string) error {
	return r.releaseRestartIntentWith(ctx, sessionID, intentID, store.FinishSessionRestart)
}

// releaseUpgradeImagePin tries once, for a bounded time, to remove the
// temporary tag of an upgrade's image. A host that cannot be reached must not
// hold the session, so a failure is reported and the tag is left.
func (r *RuntimeState) releaseUpgradeImagePin(sessionID string, plan *targets.RetainedContainer) {
	if err := plan.ReleaseImagePin(core.CancellableProcessExecutorWithTimeout(15 * time.Second)); err != nil {
		slog.Warn("could not remove the container upgrade's temporary image reference", "session_id", sessionID, "error", errorChainText(err))
		r.pushNoticef(sessionID, "Container upgrade cleanup could not remove its temporary image reference: %s", errorChainText(err))
	}
}

// releaseRestartIntentWith ends a Restart or container upgrade. The intent is
// the only record of the upgrade's image tag, so the tag goes first: a daemon
// that stops in between leaves the intent, and the next one tries again. settle
// deletes the row.
func (r *RuntimeState) releaseRestartIntentWith(ctx context.Context, sessionID string, intentID string, settle func(sessionID, intentID string) error) error {
	intent, err := store.LoadSessionRestart(sessionID)
	if err != nil {
		return err
	}
	if intent != nil && intent.OperationID == intentID && intent.ContainerUpgrade != nil {
		r.releaseUpgradeImagePin(sessionID, intent.ContainerUpgrade)
	}
	if _, err := blocking(ctx, func() (struct{}, error) {
		return struct{}{}, settle(sessionID, intentID)
	}); err != nil {
		return err
	}
	withOwner(r, func(owner *runtimeStateOwner) struct{} {
		if active, ok := owner.lifecycle[sessionID]; ok && active.restartIntent != nil && *active.restartIntent == intentID {
			active.restartIntent = nil
		}
		return struct{}{}
	})
	return nil
}

func (r *RuntimeState) bindRestartIntent(sessionID string, intentID string) error {
	return withOwner(r, func(owner *runtimeStateOwner) error {
		active, ok := owner.lifecycle[sessionID]
		if !ok {
			return errors.New("Restart lifecycle is missing")
		}
		if (active.kind != lifecycleKindRestart && active.kind != lifecycleKindUpgradeContainer) || !active.isRunning() {
			return errors.New("Restart no longer owns admission")
		}
		if active.restartIntent != nil && *active.restartIntent != intentID {
			return errors.New("Restart intent ownership changed")
		}
		held := intentID
		active.restartIntent = &held
		return nil
	})
}

// Keep the accepted configuration even if config.toml changed during staging.
func reloadAcceptedController(loaded *controller.Controller) (controller.Controller, error) {
	saved, err := store.LoadState()
	return controller.Controller{Config: loaded.Config, State: saved}, err
}

// containerUpgradeGuidance tells the user how to proceed when the new image
// lacks a command. A failed upgrade keeps the image it checked, so a corrected
// image needs a new upgrade. That is possible only before the replacement is
// committed.
func containerUpgradeGuidance(err error, committed bool) error {
	var missing *targets.MissingImageCommands
	if !errors.As(err, &missing) {
		return err
	}
	commands := strings.Join(missing.Commands, ", ")
	if committed {
		return core.RefusalPreconditionf("In the new image %s, Mjolnir found no working copy of these commands: %s. This upgrade is already committed, so it cannot be cancelled, and a retry uses the same image. The session's storage was kept. To end the upgrade, copy the files you need and destroy the session", missing.Image, commands).Final().Wrap(err)
	}
	switch {
	case missing.SearchPath == nil:
		return core.RefusalPreconditionf("The new image %s must have a working copy of each of these commands on its PATH: %s. A command that exists only on one of the session's mounts is not enough. Cancel this upgrade, add the commands to the image, then upgrade again", missing.Image, commands).Wrap(err)
	case *missing.SearchPath == "":
		return core.RefusalPreconditionf("The replacement keeps the PATH of the session's current container, which is empty, so it cannot find these commands in the new image %s: %s. Cancel this upgrade to keep the current container, or create a new session to use the image", missing.Image, commands).Wrap(err)
	default:
		return core.RefusalPreconditionf("The new image %s must have a working copy of each of these commands: %s. The replacement keeps the PATH of the session's current container, so Mjolnir looks for them only in these directories of the image: %s. A command that exists only on one of the session's mounts is not enough. Cancel this upgrade, add the commands to the image in one of those directories, then upgrade again", missing.Image, commands, *missing.SearchPath).Wrap(err)
	}
}

func (r *RuntimeState) upgradeContainerAdmitted(ctx context.Context, sessionAdmission *core.SessionAdmission, loaded *controller.Controller, control LifecycleControl, intent store.SessionRestartIntent, prepared *controller.PreparedWorker) (daemonLifecycleResult, error) {
	plan := intent.ContainerUpgrade
	sessionID := intent.SessionID
	committed := intent.IsCommittedContainerUpgrade()
	executor := newDaemonStageReportingExecutor(control.executor(), r, sessionID)
	if err := executor.BeginResumableWork(); err != nil {
		return nil, err
	}
	if prepared == nil {
		if !plan.ImagePinReserved {
			plan.ImagePinReserved = true
			if err := store.PrepareContainerUpgrade(sessionID, intent.OperationID, *plan); err != nil {
				return nil, err
			}
		}
		if err := func() error {
			stage := core.NewProvisionStageGuard(&executor, core.ProvisionStage{Kind: core.ProvisionStagePullingImage})
			defer stage.End()
			if err := plan.Prepare(committed, &executor); err != nil {
				return err
			}
			return store.PrepareContainerUpgrade(sessionID, intent.OperationID, *plan)
		}(); err != nil {
			return nil, containerUpgradeGuidance(err, committed)
		}
	}
	operationID := intent.OperationID
	worker := controller.LifecycleWorker{Prepared: prepared, Request: &lifecyclePreparation{
		prepare: func(ctx context.Context, cancelled *atomic.Bool) (*controller.PreparedWorker, error) {
			return prepareWindowsBeforeAdmission(ctx, control.shutdown, cancelled, 0, false, func(ctx context.Context, inner core.CancellableProcessExecutor) (*controller.PreparedWorker, error) {
				executor := newDaemonStageReportingExecutor(inner, r, sessionID)
				return loaded.PrepareContainerWorker(ctx, sessionID, plan, &executor), nil
			})
		},
		settle: func(ctx context.Context, state *RuntimeState, id string, control LifecycleControl, admission core.SessionAdmission, prepared *controller.PreparedWorker) (daemonLifecycleResult, error) {
			saved, err := store.LoadSessionRestart(id)
			if err != nil {
				return nil, err
			}
			if saved == nil || saved.OperationID != operationID || saved.ContainerUpgrade == nil {
				return nil, errors.New("container upgrade changed during worker preparation")
			}
			current, err := reloadAcceptedController(loaded)
			if err != nil {
				return nil, err
			}
			return state.upgradeContainerAdmitted(ctx, &admission, &current, control, *saved, prepared)
		},
	}}
	if err := loaded.UpgradeContainerWorker(ctx, sessionAdmission, sessionID, plan,
		committed,
		&executor, &r.sessionManager,
		func() (bool, error) { return r.tryCommitContainerUpgrade(sessionID, operationID) }, worker); err != nil {
		return nil, containerUpgradeGuidance(err, committed)
	}
	if err := loaded.RecordContainerUpgrade(sessionID, plan); err != nil {
		return nil, err
	}
	if err := core.ReachTestHook("container_upgrade_worker_ready_before_retirement"); err != nil {
		return nil, err
	}
	if err := plan.Finish(sessionID, &executor); err != nil {
		return nil, err
	}
	if err := r.releaseRestartIntent(ctx, sessionID, operationID); err != nil {
		return nil, err
	}
	return daemonLifecycleResultDone{}, nil
}

// tryCommitContainerUpgrade decides, under the lifecycle owner, whether the
// replacement may begin. It holds the owner across the database decision on
// purpose: a cancel uses this same owner and child admission uses this same
// database writer, so neither can race the irreversible commit. A wake is
// registered under this owner before it looks for an upgrade, so either this
// commit waits for the wake or the wake finds the commit and leaves the stopped
// container alone.
func (r *RuntimeState) tryCommitContainerUpgrade(sessionID string, operationID string) (bool, error) {
	type decision struct {
		committed bool
		changed   bool
	}
	outcome, err := withOwner2(r, func(owner *runtimeStateOwner) (decision, error) {
		active, ok := owner.lifecycle[sessionID]
		if !ok {
			return decision{}, errors.New("container upgrade lifecycle disappeared")
		}
		_, executing := active.phase.(lifecyclePhaseExecuting)
		_, retiring := active.phase.(lifecyclePhaseRetiringContainer)
		if !(executing || retiring) || active.control.cancelAccepted() {
			return decision{}, core.OperationCancelled("container upgrade was cancelled before replacement")
		}
		waking := []string{}
		for id, other := range owner.lifecycle {
			if other.kind == lifecycleKindUnpark && other.isRunning() {
				waking = append(waking, id)
			}
		}
		commit, err := store.TryCommitContainerUpgrade(sessionID, operationID, waking)
		if err != nil {
			return decision{}, err
		}
		if waiting, isWaiting := commit.(store.ContainerUpgradeCommitWaiting); isWaiting {
			notice := "Container upgrade waiting for " + strings.Join(waiting.Value, ", ")
			changed := active.notice == nil || *active.notice != notice
			active.notice = &notice
			return decision{changed: changed}, nil
		}
		if !(active.control.GrantCommit() || active.control.isCommitted()) {
			return decision{}, errors.New("container upgrade cancellation won before commit")
		}
		active.phase = lifecyclePhaseRetiringContainer{}
		active.notice = nil
		return decision{committed: true, changed: true}, nil
	})
	if err != nil {
		return false, err
	}
	if outcome.changed {
		r.publishRevision()
	}
	return outcome.committed, nil
}

func (r *RuntimeState) beginRestartContainerTeardown(sessionID string, restartIntent string) error {
	err := withOwner(r, func(owner *runtimeStateOwner) error {
		active, ok := owner.lifecycle[sessionID]
		if !ok {
			return errors.New("Restart lifecycle is missing")
		}
		// A Restart admitted on a record already `Destroying` starts
		// committed; only an accepted cancel stops the teardown here.
		_, executing := active.phase.(lifecyclePhaseExecuting)
		_, retiring := active.phase.(lifecyclePhaseRetiringContainer)
		if !((active.kind == lifecycleKindRestart || active.kind == lifecycleKindUpgradeContainer) && (executing || retiring) && !active.control.cancelAccepted()) {
			return core.OperationCancelled("Restart cancelled before container teardown")
		}
		if active.restartIntent != nil && *active.restartIntent != restartIntent {
			return errors.New("Restart intent ownership changed before teardown")
		}
		held := restartIntent
		active.restartIntent = &held
		active.phase = lifecyclePhaseRetiringContainer{}
		return nil
	})
	if err != nil {
		return err
	}
	r.publishRevision()
	return nil
}

func (r *RuntimeState) finishRestartContainerTeardown(sessionID string) {
	withOwner(r, func(owner *runtimeStateOwner) struct{} {
		if active, ok := owner.lifecycle[sessionID]; ok {
			if _, retiring := active.phase.(lifecyclePhaseRetiringContainer); retiring {
				active.phase = lifecyclePhaseExecuting{}
			}
		}
		return struct{}{}
	})
	r.publishRevision()
}

func (r *RuntimeState) restartRecreateContainer(ctx context.Context, sessionID string, controllerArg *controller.Controller, intent *store.SessionRestartIntent, executor core.CommandExecutor, cancelled *atomic.Bool) error {
	if cancelled.Load() {
		return core.OperationCancelled("Restart cancelled before container recreation")
	}
	// A shipped daemon wrote RecreatingContainer before deleting the
	// source. That phase alone is never authority to delete it now.
	availability, err := restartTargetAvailability(controllerArg, sessionID, executor)
	if err != nil {
		return err
	}
	switch availability {
	case targets.TargetAvailabilityReachable:
		found := controllerArg.State.Sessions.GetShared(sessionID)
		if found == nil {
			return errors.New("session disappeared")
		}
		record := *found
		reconnected, err := controllerArg.ReconnectLegacyRestart(ctx, sessionID, executor)
		if err != nil {
			return err
		}
		if reconnected {
			return nil
		}
		if record.State == core.SessionStateRunning {
			return r.reconnectRestartReplacement(ctx, sessionID, controllerArg, executor)
		}
		if record.State == core.SessionStateDestroying {
			current := controllerArg.State.Sessions.GetMut(sessionID)
			current.State = core.SessionStateClosing
			if err := store.SaveSession(current); err != nil {
				return err
			}
		}
		_, restartErr, err := controllerArg.RestoreSessionInPlaceForRestart(ctx, sessionID, record.LastProfile, record.TargetTemplateID, executor)
		if err != nil {
			return err
		}
		return restartErr
	case targets.TargetAvailabilityMissing:
		// Historical teardown may already have removed storage.
		// Recovery is handled separately, retaining its checkpoint.
		var checkpoint *core.CheckpointMetadata
		if record := controllerArg.State.Sessions.GetShared(sessionID); record != nil {
			checkpoint = record.Checkpoint
		}
		if checkpoint == nil {
			return errors.New("legacy recreation lost its checkpoint")
		}
		if intent.CheckpointSHA256 == nil || *intent.CheckpointSHA256 != checkpoint.Sha256 {
			return errors.New("legacy recreation checkpoint changed; retaining recovery data")
		}
		return controllerArg.RecoverRemovedRestartContainer(ctx, sessionID, executor)
	default:
		return errors.New("legacy upgrade source is unreachable; checkpoint and retained storage kept for recovery")
	}
}

func (r *RuntimeState) reconnectRestartReplacement(ctx context.Context, sessionID string, controllerArg *controller.Controller, executor core.CommandExecutor) error {
	// This container was already created from the accepted selection. Its
	// worker may own work newer than the checkpoint; never recreate or replay it.
	handle, err := r.sessionManager.WaitForSession(ctx, sessionID, 5*time.Second)
	if err != nil {
		return fmt.Errorf("reconnect Restart replacement; container retained: %w", err)
	}
	deadline := time.Now().Add(30 * time.Second)
	for {
		if executor.CancellationRequested() {
			return core.OperationCancelled("Restart replacement reconnect cancelled; container retained")
		}
		view := handle.CurrentView()
		if view.Connected && view.Snapshot != nil {
			operational := view.Snapshot.Operational.Get()
			if operational.NativeSessionIsReady() {
				if err := controllerArg.MarkWorkerConnected(ctx, sessionID, operational.NativeSessionID); err != nil {
					return err
				}
				return nil
			}
		}
		if !time.Now().Before(deadline) {
			return errors.New("Restart replacement worker is not ready; container retained for recovery")
		}
		// Each pass is short, so that a cancellation is noticed.
		waitCtx, stopWaiting := context.WithTimeout(ctx, min(250*time.Millisecond, time.Until(deadline)))
		_, waitErr := handle.Changed(waitCtx)
		if errors.Is(waitErr, async.ErrChannelClosed) {
			// This actor was retired: go on with its replacement, once there
			// is one.
			var replacement *sessionruntime.ManagedSessionHandle
			replacement, waitErr = r.sessionManager.FindSession(waitCtx, sessionID)
			if replacement != nil && !replacement.IsStopped() {
				handle = replacement
			} else if waitErr == nil {
				sleepUnlessDone(waitCtx, 25*time.Millisecond)
			}
		}
		stopWaiting()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// The pause elapsing is no failure. What is left is that the session
		// manager itself stopped, and no replacement can come.
		if waitErr != nil && !errors.Is(waitErr, context.DeadlineExceeded) {
			return fmt.Errorf("reconnect Restart replacement; container retained: %w", waitErr)
		}
	}
}

func (r *RuntimeState) restartFallback(ctx context.Context, sessionAdmission *core.SessionAdmission, sessionID string, restartIntent string, controllerArg *controller.Controller, executor core.CommandExecutor, cancelled *atomic.Bool) error {
	if cancelled.Load() {
		return core.OperationCancelled("Restart cancelled before fallback cleanup")
	}
	record := controllerArg.State.Sessions.GetShared(sessionID)
	if record == nil {
		return errors.New("session missing")
	}
	targetTemplateID := record.TargetTemplateID
	containerTarget := withOwner(r, func(owner *runtimeStateOwner) bool {
		template, ok := owner.controller().Config.Targets[targetTemplateID]
		return ok && core.IsContainerTarget(template)
	})
	if containerTarget {
		return errors.New("Restart preserves the original container; use explicit Resume to recover a missing container from its checkpoint")
	}
	if err := ensureTargetUnavailableForFallback(controllerArg, sessionID, executor); err != nil {
		return err
	}
	// The fallback's stop removes the target, so it reserves the teardown
	// phase the way a container recreation does: a cancel is refused
	// until the stop ends, and accepted again for the resume.
	if err := r.beginRestartContainerTeardown(sessionID, restartIntent); err != nil {
		return err
	}
	stopped := func() error {
		result, err := r.suspendWithLoadedController(ctx, sessionAdmission, sessionID, controllerArg, executor, &core.SuspendConsent{}, nil, false)
		if err != nil {
			return err
		}
		switch result.(type) {
		case daemonLifecycleResultDone:
		case daemonLifecycleResultDeferredCleanup:
			if err := ensureTargetUnavailableForFallback(controllerArg, sessionID, executor); err != nil {
				return err
			}
			syncExclusion, err := r.sessionManager.HoldLiveSync(ctx, sessionID)
			if err != nil {
				return err
			}
			defer syncExclusion.Release()
			return controllerArg.CleanupStoppedTarget(ctx, sessionID, executor, syncExclusion)
		case daemonLifecycleResultMove, daemonLifecycleResultPark:
			panic("Restart fallback suspension returned another lifecycle result")
		}
		return nil
	}()
	r.finishRestartContainerTeardown(sessionID)
	if stopped != nil {
		return stopped
	}
	if cancelled.Load() {
		return core.OperationCancelled("Restart cancelled before fallback resume")
	}
	return r.restartResumeCheckpoint(ctx, sessionID, controllerArg, executor)
}

func (r *RuntimeState) restartResumeCheckpoint(ctx context.Context, sessionID string, controllerArg *controller.Controller, executor core.CommandExecutor) error {
	found := controllerArg.State.Sessions.GetShared(sessionID)
	if found == nil {
		return fmt.Errorf("unknown session %s", sessionID)
	}
	record := *found
	mounts := record.AdditionalMounts
	_, err := controllerArg.ResumeSessionControlledWithRepositoryPreflight(ctx, sessionID, record.LastProfile, record.TargetTemplateID,
		store.SessionResumeOptions{
			AdditionalMounts:   &mounts,
			ResourceAllocation: record.ResourceAllocation,
			DiscardQueue:       false,
		}, nil, executor)
	return err
}

func restartCheckpointMatches(record *core.SessionRecord, intent *store.SessionRestartIntent) bool {
	if record.Target == nil {
		return false
	}
	checkpoint := intent.Handoff
	if checkpoint == nil {
		checkpoint = record.Checkpoint
	}
	if checkpoint == nil || intent.CheckpointSHA256 == nil || *intent.CheckpointSHA256 != checkpoint.Sha256 {
		return false
	}
	switch record.State {
	case core.SessionStateClosing, core.SessionStateError, core.SessionStateStopped, core.SessionStateProvisioning:
		return true
	default:
		return false
	}
}

func restartIntentWasSuperseded(state *core.SessionState, phase store.SessionRestartPhase) bool {
	if state == nil || *state == core.SessionStateParked {
		return true
	}
	if *state == core.SessionStateDestroying && phase != store.SessionRestartPhaseRecreatingContainer {
		return true
	}
	return *state == core.SessionStateStopped &&
		phase != store.SessionRestartPhaseFallback && phase != store.SessionRestartPhaseRecreatingContainer
}

func restartTargetAvailability(controllerArg *controller.Controller, sessionID string, executor core.CommandExecutor) (targets.TargetAvailability, error) {
	return controller.TargetAvailability(controllerArg, sessionID, executor)
}

func ensureTargetUnavailableForFallback(controllerArg *controller.Controller, sessionID string, executor core.CommandExecutor) error {
	availability, err := restartTargetAvailability(controllerArg, sessionID, executor)
	if err != nil {
		return err
	}
	if !fallbackIsSafe(availability) {
		return errors.New("Restart target is reachable; refusing suspend-and-resume target cleanup")
	}
	return nil
}

func fallbackIsSafe(availability targets.TargetAvailability) bool {
	return availability == targets.TargetAvailabilityMissing || availability == targets.TargetAvailabilityUnreachable
}

func advanceRestartPhase(ctx context.Context, sessionID string, operationID string, phase store.SessionRestartPhase) error {
	_, err := blocking(ctx, func() (struct{}, error) {
		return struct{}{}, store.AdvanceSessionRestart(sessionID, operationID, phase)
	})
	return err
}
