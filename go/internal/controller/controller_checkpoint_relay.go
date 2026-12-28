// Port of mj-controller/src/controller/checkpoint/relay.rs.

package controller

import (
	"context"
	"errors"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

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
			var snapshot core.ManagedSessionSnapshot
			var held bool
			if sourceRelay.isHeld() {
				synced, ok, err := sourceRelay.sync(ctx, sessionID)
				if err != nil {
					return struct{}{}, err
				}
				snapshot, held = synced, ok
			} else {
				// A source worker that is still booting is not unavailable.
				if err := c.settlePendingCheckpointBoot(ctx, sessionID, executor, &backend, workerRoot, &reconnect); err != nil {
					return struct{}{}, err
				}
				lease, err := moveSourceRelayLease(ctx, admission, manager, sessionID)
				if err != nil {
					return struct{}{}, err
				}
				// A disconnected source may still own its admission and permit.
				sourceRelay.Drop()
				*sourceRelay = lease
				snapshot, held = sourceRelay.snapshot()
			}
			if held && snapshot.Operational.Get().CheckpointOnly {
				operation.SourceCheckpointOnly = true
				return struct{}{}, store.SaveMoveOperation(operation)
			}
			if held {
				switch snapshot.Operational.Get().Execution {
				case core.RelayExecutionStateClosing, core.RelayExecutionStateClosed:
					return struct{}{}, nil
				default:
				}
			}
			if !operation.SourceCheckpointOnly && held && snapshot.Operational.Get().NativeSessionIsReady() {
				return struct{}{}, nil
			}
			if executor.CancellationRequested() || operation.CancellationRequested {
				return struct{}{}, core.OperationCancelled("Move cancelled before source recovery")
			}
			// A running sync reads the worker over its own connection, which
			// the relay lease does not end. Join it before the replacement
			// stops the worker; the replacement happens once, because the
			// checkpoint-only source is recorded before it.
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
			operation.SourceCheckpointOnly = true
			if err := store.SaveMoveOperation(operation); err != nil {
				return struct{}{}, err
			}
			executor.NotifyNotice(l10n.Msg("Recovering source data without starting its old harness"))
			launch, err := c.currentWorkerLaunchConfig(sessionID, &backend)
			if err != nil {
				return struct{}{}, err
			}
			if capture != nil {
				launch.RunMode = core.WorkerRunModeCheckpointOnly
				launch.SuspendCapture = capture
			}
			connection, err := c.restartWorkerWithInstalledBinary(ctx, sessionID, executor, installedWorkerRestart{
				Backend:              &backend,
				WorkerRoot:           workerRoot,
				Reconnect:            &reconnect,
				Launch:               &launch,
				Prepared:             false,
				DiscardQueuedPrompts: nil,
				StagedAwsProfile:     nil,
				SwapAdmission:        nil,
				Messages:             &restartForCheckpoint,
			})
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
