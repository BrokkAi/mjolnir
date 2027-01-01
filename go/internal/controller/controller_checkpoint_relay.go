// Port of mj-controller/src/controller/checkpoint/relay.rs.

package controller

import (
	"context"
	"errors"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

// A Move can still own its source while the session record describes
// a provisional destination. Never prepare that destination for rollback.
func (c *Controller) checkpointSource(id string, moveID *string) (*core.SessionRecord, error) {
	session := c.State.Sessions.GetShared(id)
	if session == nil {
		return nil, nil
	}
	if moveID == nil {
		owns, known := c.State.OwnsEnvironment(id)
		if !known {
			return nil, errors.New("session has no environment binding")
		}
		switch CloseRouteFor(session, owns) {
		case CloseRouteDone, CloseRouteDeferredCleanup, CloseRouteSettleWithoutCheckpoint:
			return nil, nil
		default:
			return session, nil
		}
	}
	move, err := store.LoadMoveOperation(id)
	if err != nil {
		return nil, err
	}
	if move == nil || move.OperationID != *moveID {
		// A new Move has not published its operation yet.
		if core.CrossTargetMoveCapturesSource(session.State) {
			return session, nil
		}
		return nil, nil
	}
	if !move.RetainsSourceEnvironment() || move.IsResolved() {
		return nil, nil
	}
	if !move.HoldsSourceEnvironment() || move.RecoverySession == nil || executeTargetsEqual(session.Target, move.RecoverySession.Target) {
		return session, nil
	}
	env, err := store.MoveSourceEnvironment(*moveID)
	if err != nil {
		return nil, err
	}
	source := move.RecoverySession
	if env == nil || env.OwnerSessionID != id || env.Phase != store.EnvironmentPhaseActive || !executeTargetsEqual(env.Placement.Target, source.Target) {
		return nil, errors.New("Move no longer owns its checkpoint source")
	}
	return source, nil
}

// PrepareCheckpointWorker pins only the executable. A broken harness is
// precisely when the session may need a checkpoint-only replacement.
// A sealed relay or a child with no journal may never need this result.
func (c *Controller) PrepareCheckpointWorker(id string, moveID *string, executor core.CommandExecutor) *PreparedWorker {
	session, err := c.checkpointSource(id, moveID)
	if err != nil {
		return &PreparedWorker{Err: err}
	}
	if session == nil || session.Target == nil {
		return nil
	}
	terminated, err := SessionConfirmedTerminatedEc2(session)
	if err != nil {
		return &PreparedWorker{Err: err}
	}
	if terminated {
		return nil
	}
	backend, err := targets.BackendLocator(session.Target, session, &c.Config)
	if err != nil {
		return &PreparedWorker{Err: err}
	}
	root, err := core.WorkerRoot(&backend, id)
	if err != nil {
		return &PreparedWorker{Err: err}
	}
	if _, windows := targets.WindowsTargetOf(&backend); windows {
		return prepareWorkerRefresh(&backend, id, executor, false)
	}
	container, err := targets.ParkedContainerOf(&backend, id)
	if err != nil {
		return &PreparedWorker{Err: err}
	}
	if container != nil {
		// A pending parent upgrade waits for running borrowers to close.
		// Only a committed replacement bars them from the running target.
		if err := store.EnsureContainerParentAvailable(id); err != nil {
			return &PreparedWorker{Err: err}
		}
		upgrading, err := store.ContainerUpgradeRecorded(id)
		if err != nil {
			return &PreparedWorker{Err: err}
		}
		mayStart := !core.IsBorrowed(&backend) && !upgrading
		state, err := container.PrepareForWorkerStaging(executor, mayStart)
		if err != nil {
			return &PreparedWorker{Backend: backend, Err: err}
		}
		switch state {
		case targets.ContainerStateMissing:
			return nil
		case targets.ContainerStateStopped:
			if upgrading {
				return &PreparedWorker{Err: core.BorrowRefusalContainerUpgrading{}}
			}
			return nil
		case targets.ContainerStateStopping:
			return &PreparedWorker{Err: targets.ErrContainerStopping}
		case targets.ContainerStateRemovalInterrupted:
			return &PreparedWorker{Err: removalInterruptedRefusal(session.HasRecoveryCopy())}
		case targets.ContainerStateRunning:
		}
	}
	// A private pin must not create a missing worker root.
	probe := workerstaging.WorkerRecoveryCommand(&backend, root)
	output, err := targets.ExecuteChecked(executor, probe)
	if err != nil {
		return &PreparedWorker{Err: err}
	}
	if strings.TrimSpace(string(output.Stdout)) == "absent" {
		return nil
	}
	worker, err := workerstaging.WorkerInstallForTarget(&backend, executor)
	if err != nil {
		return &PreparedWorker{Err: err}
	}
	candidate, err := workerstaging.StageWorkerBinaryForUpgrade(executor, &backend, id, worker)
	return &PreparedWorker{Backend: backend, Candidate: candidate, Err: err}
}

// The original preparation belongs to the lifecycle. A rollback or second
// capture in this pass reuses the installation made by the first start.
type checkpointWorkerKey string

func WithCheckpointWorker(ctx context.Context, id string, prepared *PreparedWorker) context.Context {
	return WithCheckpointLifecycleWorker(ctx, id, LifecycleWorker{Prepared: prepared})
}

// A lifecycle can yield admission to prepare a live replacement if the
// admitted checkpoint finds an older worker.
func WithCheckpointLifecycleWorker(ctx context.Context, id string, worker LifecycleWorker) context.Context {
	return context.WithValue(ctx, checkpointWorkerKey(id), &worker)
}

func CheckpointWorker(ctx context.Context, id string) *LifecycleWorker {
	worker, _ := ctx.Value(checkpointWorkerKey(id)).(*LifecycleWorker)
	return worker
}

// A missing lease says nothing about the worker. Require positive evidence
// for host replacement on every attempt, even after a prior observation
// retired the restart intent. Only a failed preparation is terminal in place.
func requireUnleasedSourceRepair(ctx context.Context, executor core.CommandExecutor, backend *core.TargetsTargetLocator, id, root string, reconnect *core.CommandSpec, observed *core.ManagedSessionSnapshot) error {
	refused := core.RefusalPreconditionf("Mjolnir lost its connection to the source worker. Reconnect and retry Move.")
	check := func(state *core.RelayOperationalState) error {
		if state != nil && (state.CheckpointOnly || state.HarnessPreparationFailed()) {
			return nil
		}
		return refused
	}
	if observed != nil {
		return check(observed.Operational.Get())
	}
	return suspendResumableWork(executor, "verify the unleased Move source", func() error {
		output, err := workerstaging.ProbeWorkerLiveness(executor, backend, id, root)
		if err != nil {
			return refused.Wrap(err)
		}
		if workerLivenessIsDead(output) {
			return nil
		}
		if output.Status != 0 || moveFinishLivenessAnswer(output) != "alive" {
			return refused
		}
		snapshot, err := probeMoveWorkerStatus(ctx, reconnect, id)
		if err != nil {
			return refused.Wrap(err)
		}
		return check(snapshot.Operational.Get())
	})
}

// `source_relay` is the connection a Move holds on its source. When it
// holds none yet, this leases one and keeps it for the caller.
func (c *Controller) prepareMoveSourceCheckpoint(ctx context.Context, admission *core.SessionAdmission, sessionID string, executor core.CommandExecutor, manager *sessionruntime.SessionManagerControl, operation *core.MoveOperation, sourceRelay *MoveSourceRelay, capture *core.SuspendCapture, heldSync *core.ProjectMemorySyncGuard) error {
	retained := sourceRelay.owner()
	_, err := store.RunWithOwner(ctx, admission, sessionID, "prepare move source checkpoint", executor, retained,
		func(ctx context.Context) (struct{}, error) {
			backend, workerRoot, err := c.workerPlacement(ctx, sessionID)
			if err != nil {
				return struct{}{}, err
			}
			plan, err := targets.ReconnectPlan(&backend, sessionID)
			if err != nil {
				return struct{}{}, err
			}
			if len(plan.Commands) == 0 {
				return struct{}{}, errors.New("reconnect plan is empty")
			}
			reconnect := plan.Commands[0]
			snapshot, held, err := sourceRelay.sync(ctx, sessionID)
			if err != nil {
				return struct{}{}, err
			}
			if !held {
				// A source worker that is still replaying its journal is not unavailable.
				observed, err := c.settlePendingCheckpointBoot(ctx, admission, sessionID, executor, manager, &backend, workerRoot, &reconnect)
				if err != nil {
					return struct{}{}, err
				}
				lease, err := moveSourceRelayLease(ctx, admission, manager, sessionID)
				if err != nil {
					return struct{}{}, err
				}
				sourceRelay.Drop()
				*sourceRelay = lease
				snapshot, held = sourceRelay.snapshot()
				if !held {
					if err := requireUnleasedSourceRepair(ctx, executor, &backend, sessionID, workerRoot, &reconnect, observed); err != nil {
						return struct{}{}, err
					}
				}
			}
			if held {
				if err := c.observePendingWorker(ctx, sessionID, snapshot); err != nil {
					return struct{}{}, err
				}
				state := snapshot.Operational.Get()
				switch {
				case state.CheckpointOnly:
					operation.SourceCheckpointOnly = true
					return struct{}{}, store.SaveMoveOperation(operation)
				case state.Execution == core.RelayExecutionStateClosing || state.Execution == core.RelayExecutionStateClosed:
					return struct{}{}, nil
				case !operation.SourceCheckpointOnly && state.NativeSessionIsReady():
					return struct{}{}, nil
				}
			}
			if executor.CancellationRequested() || operation.CancellationRequested {
				return struct{}{}, core.OperationCancelled("Move cancelled before source recovery")
			}
			// A running sync reads the worker over its own connection, which
			// the relay lease does not end. Join it before the replacement
			// stops the worker.
			if manager != nil && heldSync == nil {
				var guard *core.ProjectMemorySyncGuard
				err := suspendResumableWork(executor, syncHeldAdmissionLabel, func() error {
					var err error
					guard, err = holdLiveSyncForWorkerStop(ctx, executor, manager, sessionID)
					return err
				})
				defer guard.Release()
				if err != nil {
					return struct{}{}, err
				}
				if executor.CancellationRequested() || operation.CancellationRequested {
					return struct{}{}, core.OperationCancelled("Move cancelled before source recovery")
				}
			}
			launch, err := c.currentWorkerLaunchConfig(sessionID, &backend)
			if err != nil {
				return struct{}{}, err
			}
			launch.RunMode = core.WorkerRunModeCheckpointOnly
			launch.SuspendCapture = capture
			connection, err := c.connectSuspendWorker(ctx, sessionID, executor, installedWorkerRestart{
				Backend: &backend, WorkerRoot: workerRoot, Reconnect: &reconnect,
				Launch: &launch, Messages: &restartForCheckpoint, CheckpointSource: operation,
			}, false)
			if err != nil {
				return struct{}{}, err
			}
			if sourceRelay.isHeld() {
				sourceRelay.replaceConnection(connection)
				return struct{}{}, nil
			}
			adopted, err := adoptRestartedCheckpointRelay(ctx, admission, sessionID, manager, connection)
			if err != nil {
				return struct{}{}, err
			}
			controllerRelayLeaseRelease(adopted)
			return struct{}{}, nil
		})
	return err
}

// Start the worker again without its harness, so a checkpoint can be
// taken from the relay journal and the files on the target when the
// harness does not come back (R4-3). The same mode a Move uses to
// recover a source whose harness cannot start.
func (c *Controller) restartWorkerForCheckpointOnly(ctx context.Context, sessionID string, executor core.CommandExecutor, backend *core.TargetsTargetLocator, workerRoot string, reconnect *core.CommandSpec) (sessionruntime.StandaloneSession, error) {
	return c.restartWorkerForCheckpointOnlyWithLaunch(ctx, sessionID, executor, backend, workerRoot, reconnect, nil)
}

func (c *Controller) restartWorkerForCheckpointOnlyWithLaunch(ctx context.Context, sessionID string, executor core.CommandExecutor, backend *core.TargetsTargetLocator, workerRoot string, reconnect *core.CommandSpec, baseLaunch *core.WorkerLaunchConfig) (sessionruntime.StandaloneSession, error) {
	var launch core.WorkerLaunchConfig
	if baseLaunch != nil {
		launch = *baseLaunch
	} else {
		current, err := c.currentWorkerLaunchConfig(sessionID, backend)
		if err != nil {
			return sessionruntime.StandaloneSession{}, err
		}
		launch = current
	}
	launch.RunMode = core.WorkerRunModeCheckpointOnly
	return c.restartWorkerWithInstalledBinary(ctx, sessionID, executor, installedWorkerRestart{
		Backend:              backend,
		WorkerRoot:           workerRoot,
		Reconnect:            reconnect,
		Launch:               &launch,
		Prepared:             false,
		DiscardQueuedPrompts: nil,
		StagedAwsProfile:     nil,
		SwapAdmission:        nil,
		Messages:             &restartForCheckpoint,
	})
}
