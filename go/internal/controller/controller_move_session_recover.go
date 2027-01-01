// Port of mj-controller/src/controller/move_session.rs: Move recovery and the interrupted source stop.

package controller

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/mjimport"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/transcript"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

// Move source stop recovery, which a daemon handoff interrupts.
var errMoveSourceStopHandedOff = errors.New("Move source stop recovery was handed off")

// Handoff wins even if the relay answered as shutdown began. Each
// inspection releases its own connection before returning.
func moveSourceStopUntilShutdown(ctx context.Context, executor core.CommandExecutor, work func(context.Context) (sourceStopRelay, error)) (sourceStopRelay, error) {
	if executor.ShutdownInterrupted() {
		return sourceStopRelay{}, errMoveSourceStopHandedOff
	}
	workCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	shutdown := make(chan struct{})
	go func() {
		untilShutdown(workCtx, executor)
		if workCtx.Err() == nil {
			close(shutdown)
			cancel()
		}
	}()
	value, err := work(workCtx)
	select {
	case <-shutdown:
		return sourceStopRelay{}, errMoveSourceStopHandedOff
	default:
	}
	return value, err
}

// What the probe of an unsealed source stop decided.
type moveSourceStopProbe struct {
	snapshot       *core.ManagedSessionSnapshot
	attempt        originDeltaSuspend
	decision       core.SourceStopRecovery
	checkpointOnly bool
}

func (c *Controller) RecoverMoveManagedControlled(ctx context.Context, admission *core.SessionAdmission, operation core.MoveOperation, executor core.CommandExecutor, manager *sessionruntime.SessionManagerControl, worker LifecycleWorker) (core.MoveOutcome, error) {
	id := operation.Selection.SessionID
	return store.RunAdmitted(ctx, admission, id, func(ctx context.Context) (core.MoveOutcome, error) {
		err := c.recoverMoveManagedBody(ctx, admission, &operation, executor, manager, worker)
		if worker.Request != nil && errors.Is(err, worker.Request) {
			return core.MoveOutcome{}, worker.Request
		}
		return c.finishMoveResultWithSubagentRecovery(
			ctx,
			admission,
			&operation,
			async.Result[struct{}]{Err: err},
			executor,
			manager,
		)
	})
}

// Reconciliation can continue a live source, a parked cross-target source,
// or a stopped cross-target source with its capture still retained.
func canResumeReconciledCapture(operation *core.MoveOperation, state core.SessionState, retained bool) bool {
	if core.AfterReconciledSourceStop(operation.IsActive() && operation.Phase == core.MovePhaseCapturing,
		operation.CancellationRequested, operation.Error != nil) != core.ReconciledSourceStopActionContinueMove {
		return false
	}
	return core.RecoveryContinuationOf(operation, state) == core.RecoveryContinuationResumeCapture ||
		(!operation.InPlace && state == core.SessionStateStopped && retained)
}

// The inner `async` block of `recover_move_managed_controlled`, whose result
// the caller hands to `finish_move_result_with_subagent_recovery`.
func (c *Controller) recoverMoveManagedBody(ctx context.Context, admission *core.SessionAdmission, operation *core.MoveOperation, executor core.CommandExecutor, manager *sessionruntime.SessionManagerControl, worker LifecycleWorker) error {
	id := operation.Selection.SessionID
	if !operation.InPlace {
		// Direct recovery and ExecuteMove must share one worker. Rebinding
		// the original preparation would undo installed() after a source stop.
		ctx = withMoveCheckpointWorker(ctx, id, worker)
		worker = LifecycleWorker{}
	}
	shared := c.State.Sessions.GetShared(id)
	if shared == nil {
		return errors.New("move session is missing")
	}
	session := *shared
	// Check in-place moves FIRST so `MovePhase::DispatchReleased`
	// (which also sets `queue_admission_started`) routes to the
	// idempotent release handler rather than cross-target
	// `admit_move_queue`.
	recovery := core.MoveMachineRecover(core.RecoveryImage{
		Operation: operation,
		Session:   &core.RecoverySession{Record: &session},
	})
	if recovery.Entry != nil && *recovery.Entry == core.RecoveryEntryInPlace {
		inPlaceSession := c.State.Sessions.Index(id)
		if inPlaceSession.State == core.SessionStateParked {
			if operation.CancellationRequested {
				return core.OperationCancelled("Move cancelled")
			}
			return c.ExecuteMove(ctx, admission, operation, nil, executor, manager, MoveSourceRelay{}, worker)
		}
		if operation.StartsParkedSession(inPlaceSession.State) {
			return c.finishParkedInPlaceMove(ctx, admission, operation, executor, worker)
		}
		if !(!operation.InPlaceState.IsFenced() &&
			(operation.CancellationRequested || operation.Phase == core.MovePhaseCancelled)) {
			failure, found, err := c.committedInPlaceFailure(operation, executor)
			if err != nil {
				slog.Warn("could not probe committed in-place reload failure",
					"session_id", id, "error", err.Error())
			} else if found {
				message := failure.message
				if err := c.settleInPlaceReloadFailure(operation, failure); err != nil {
					return err
				}
				return errors.New(message)
			}
		}

		if recovery.InPlace == nil {
			panic("in-place recovery decision")
		}
		inPlaceRecovery := *recovery.InPlace
		if inPlaceRecovery == core.InPlaceRecoveryReleaseDispatch {
			relay, err := moveSourceRelayLease(ctx, admission, manager, id)
			if err != nil {
				return err
			}
			defer relay.Drop()
			if relay.v0 == nil {
				return errors.New("in-place Move dispatch hold release requires a live worker connection")
			}
			conn := controllerRelayLeaseConnectionMut(&relay.v0)
			return c.finishInPlaceDispatchReleasedOnRelay(ctx, operation, conn)
		}
		if inPlaceRecovery == core.InPlaceRecoveryReconcileCancellation {
			core.MoveMachineStep(operation, core.MoveMachineEvent{Kind: core.MoveMachineEventKindCancellationRequested})
			fenced := operation.InPlaceState.IsFenced()
			reconciliation, err := c.ReconcileCancelledInPlaceMove(ctx, admission, operation, executor, manager, false)
			if err != nil {
				return err
			}
			// A fenced cancel settled by reconciliation is a
			// finished outcome, not a Move failure to publish.
			if resolved, ok := reconciliation.(InPlaceMoveReconciliationResolved); ok && fenced {
				return &settledMoveCancellation{message: resolved.Message}
			}
			return inPlaceReconciliationFailure(reconciliation)
		}
		// A failed Move that still carries its store fence owns the
		// worker's hold. Settle it through the same reconciliation
		// instead of re-executing the Move, whose closed admission
		// would refuse it.
		if inPlaceRecovery == core.InPlaceRecoveryReconcileFailedReload {
			relay, err := moveSourceRelayLease(ctx, admission, manager, id)
			if err != nil {
				return err
			}
			defer relay.Drop()
			if relay.v0 == nil {
				return errors.New("in-place Move recovery requires a live worker connection")
			}
			conn := controllerRelayLeaseConnectionMut(&relay.v0)
			reconciliation, err := c.reconcileInPlaceMoveOnRelay(ctx, operation, conn, executor, core.MovePhaseFailed)
			if err != nil {
				return err
			}
			return inPlaceReconciliationFailure(reconciliation)
		}
		relay, err := moveSourceRelayLease(ctx, admission, manager, id)
		if err != nil {
			return err
		}
		defer func() { relay.Drop() }()
		// A recreated relay store proves the recorded hold is gone.
		// Settle the fence as failed instead of entering `execute_move`,
		// which can only refuse the changed store.
		if expectedStoreID, fenced := operation.InPlaceState.ExpectedStoreIDOf(); fenced {
			if relay.v0 == nil {
				return errors.New("in-place Move recovery requires a live worker connection")
			}
			conn := controllerRelayLeaseConnectionMut(&relay.v0)
			status, err := conn.Client.Status(ctx)
			if err != nil {
				return err
			}
			if status.StoreID == nil || *status.StoreID != expectedStoreID {
				reconciliation, err := c.reconcileInPlaceMoveOnRelay(ctx, operation, conn, executor, core.MovePhaseFailed)
				if err != nil {
					return err
				}
				return inPlaceReconciliationFailure(reconciliation)
			}
		}
		// `execute_move` owns the relay from here.
		held := relay
		relay = MoveSourceRelay{}
		return c.ExecuteMove(ctx, admission, operation, nil, executor, manager, held, worker)
	}
	if recovery.Entry != nil && *recovery.Entry == core.RecoveryEntryDestinationOwned {
		if !core.DestinationQueueMayContinue(operation) {
			c.cleanupSettledMoveKeepS3(ctx, id, executor)
			return core.OperationCancelled("Move was cancelled; destination retained without further queue admission")
		}
		if err := c.retireMoveSourceIfNeeded(ctx, operation, executor); err != nil {
			return err
		}
		return c.admitMoveQueue(ctx, operation, executor)
	}
	if recovery.NeedsFinalCaptureProbe {
		generation, err := store.LoadSuspendGeneration(id)
		if err != nil {
			return err
		}
		if generation != nil {
			if err := c.recoverMoveFinalCapture(ctx, admission, id, operation, executor, manager); err != nil {
				return err
			}
			if operation.CancellationRequested {
				if operation.RecoverySession == nil {
					return errors.New("Move source session is missing")
				}
				previous := core.DeepClone(*operation.RecoverySession)
				if _, err := c.restartRetainedMoveSource(ctx, admission, operation, &previous, executor); err != nil {
					return err
				}
				return core.OperationCancelled("Move was cancelled; source retained")
			}
			return c.ExecuteMove(ctx, admission, operation, nil, executor, manager, MoveSourceRelay{}, worker)
		}
	}
	if session.State == core.SessionStateClosing || session.State == core.SessionStateDestroying {
		// A person's cancel must not cut the source's cleanup short,
		// but daemon shutdown and the bound still do.
		cleanup := core.NewCleanupTimeout(core.NewShutdownOnly(executor), moveSourceCleanupTimeout)
		if err := c.recoverMoveSourceStop(ctx, admission, operation, cleanup, manager); err != nil {
			return err
		}
		// A Move that keeps the environment restores only from the
		// handoff its seal recorded. Taking the source's older full
		// checkpoint here would make a lost handoff look retained.
		if !operation.RetainsSourceEnvironment() {
			operation.Checkpoint = core.DeepClone(c.State.Sessions.Index(id).Checkpoint)
		}
		if operation.RetainsSourceEnvironment() && c.State.Sessions.Index(id).State == core.SessionStateClosing {
			previous := *c.State.Sessions.Index(id)
			restarted, err := c.restartRetainedMoveSource(ctx, admission, operation, &previous, cleanup)
			if err != nil {
				return fmt.Errorf("could not restart retained Move source after stop settled: %w", err)
			}
			if restarted {
				switch core.AfterReconciledSourceStop(
					operation.IsActive() && operation.Phase == core.MovePhaseCapturing,
					operation.CancellationRequested,
					operation.Error != nil,
				) {
				case core.ReconciledSourceStopActionContinueMove:
					session = *c.State.Sessions.Index(id)
				case core.ReconciledSourceStopActionPublishFailure:
					if operation.Error != nil {
						return errors.New(*operation.Error)
					}
					return errors.New("Move source capture was interrupted; source agent restarted in place. Retry Move when ready")
				}
			} else {
				recoverySession := core.DeepClone(previous)
				operation.RecoverySession = &recoverySession
				message := "Move source sealed; environment retained for explicit retry"
				if operation.CancellationRequested {
					message = "Move was cancelled; source environment retained for explicit retry"
				}
				return c.retainedInPlaceMoveFailure(ctx, id, &previous, errors.New(message))
			}
		} else {
			current := c.State.Sessions.Index(id)
			if !operation.RetainsSourceEnvironment() &&
				current.State == core.SessionStateStopped &&
				current.Target != nil {
				if err := c.cleanupStoppedTargetUnderSyncExclusion(ctx, admission, id, cleanup); err != nil {
					return err
				}
			}
			state := c.State.Sessions.Index(id).State
			retained := false
			if state == core.SessionStateStopped &&
				core.AfterReconciledSourceStop(operation.IsActive() && operation.Phase == core.MovePhaseCapturing, operation.CancellationRequested, operation.Error != nil) == core.ReconciledSourceStopActionContinueMove {
				var err error
				retained, err = moveCheckpointRetained(operation)
				if err != nil {
					return err
				}
			}
			canContinueCapturing := canResumeReconciledCapture(operation, state, retained)
			if !canContinueCapturing {
				if operation.Error != nil {
					return errors.New(*operation.Error)
				}
				return errors.New("Move source stop recovered; no destination work was started. Retry Move or Resume with previous settings")
			}
			// The stop was interrupted before the seal, or finished sealing:
			// resume the Move in the arm below.
			session = *c.State.Sessions.Index(id)
		}
	}
	continuation := core.MoveMachineRecover(core.RecoveryImage{
		Operation: operation,
		Session:   &core.RecoverySession{Record: &session},
	}).Continuation
	if continuation == nil {
		panic("recovery continuation")
	}
	switch *continuation {
	case core.RecoveryContinuationResumeCapture:
		if core.AfterReconciledSourceStop(
			operation.IsActive() && operation.Phase == core.MovePhaseCapturing,
			operation.CancellationRequested,
			operation.Error != nil,
		) != core.ReconciledSourceStopActionContinueMove {
			if operation.Error != nil {
				return errors.New(*operation.Error)
			}
			return errors.New("Move source stop recovered; no destination work was started")
		}
		return c.ExecuteMove(ctx, admission, operation, nil, executor, manager, MoveSourceRelay{}, worker)
	case core.RecoveryContinuationCancelBeforeInterruption:
		if !c.State.Sessions.ContainsKey(id) {
			return errors.New("move source is missing")
		}
		if c.SourceHasRequestQueue(id) {
			if _, err := moveSourceRelaySetSubagentAdmissionViaManager(ctx, admission, manager, id, true); err != nil {
				return err
			}
		}
		return core.OperationCancelled("Move was cancelled before source interruption; source retained and sub-agent requests reopened")
	case core.RecoveryContinuationResumeDestination:
		c.CleanupMoveGrantedKeys(operation, executor, nil)
		if !core.DestinationQueueMayContinue(operation) {
			return core.OperationCancelled("Move was cancelled; ready destination retained")
		}
		if err := c.retireMoveSourceIfNeeded(ctx, operation, executor); err != nil {
			return err
		}
		RestoreMoveQueueHold(operation)
		return c.admitMoveQueue(ctx, operation, executor)
	case core.RecoveryContinuationAdoptReadyDestination, core.RecoveryContinuationReadyDestinationMismatch:
		c.CleanupMoveGrantedKeys(operation, executor, nil)
		if *continuation != core.RecoveryContinuationAdoptReadyDestination {
			return errors.New("ready destination does not match the move intent")
		}
		core.MoveMachineStep(operation, core.MoveMachineEventDestinationIdentified(&session))
		core.MoveMachineStep(operation, core.MoveMachineEvent{Kind: core.MoveMachineEventKindDestinationReady})
		if err := c.commitMoveDestinationOwns(operation, &session, nil); err != nil {
			return err
		}
		if err := c.retireMoveSourceIfNeeded(ctx, operation, executor); err != nil {
			return err
		}
		RestoreMoveQueueHold(operation)
		if !core.DestinationQueueMayContinue(operation) {
			return core.OperationCancelled("Move was cancelled; ready destination retained")
		}
		return c.admitMoveQueue(ctx, operation, executor)
	case core.RecoveryContinuationRollBackDestination:
		c.CleanupMoveGrantedKeys(operation, executor, nil)
		if operation.RecoverySession == nil {
			return errors.New("the Move was interrupted after its source went back into service; start the Move again")
		}
		previous := core.DeepClone(*operation.RecoverySession)
		cause := errors.New("destination restoration was interrupted before DestinationOwns; source retained for retry")
		// Before DestinationOwns, source owns the session:
		// tear down any destination environment FIRST, and ONLY
		// restart the source agent in place once destination
		// teardown is confirmed so two workers can never run
		// concurrently.
		if err := executor.BeginResumableWork(); err != nil {
			return err
		}
		cleanupResult := c.CleanupPreparedMoveDestination(ctx, operation, executor)
		if err := executor.EndResumableWork("record Move recovery rollback"); err != nil {
			return err
		}
		preparedCleaned := cleanupResult == nil
		if cleanupResult != nil {
			slog.Warn("prepared destination cleanup failed during Move recovery; keeping source stopped",
				"session_id", id,
				"operation_id", operation.OperationID,
				"error", cleanupResult.Error(),
			)
		}
		sourceEnvironment, err := store.MoveSourceEnvironment(operation.OperationID)
		if err != nil {
			return err
		}
		rollbackErr, err := c.RollbackFailedResume(ctx, id, &previous, sourceEnvironment, false, cause, false, func(notice l10n.Message) { core.NotifySessionNotice(executor, notice) })
		if err != nil {
			return err
		}
		destinationTeardownConfirmed := core.DestinationTeardownConfirmed(preparedCleaned, c.State.Sessions.GetShared(id), &previous)
		if destinationTeardownConfirmed && !operation.CancellationRequested && operation.IsActive() {
			retained, err := moveCheckpointRetained(operation)
			if err != nil {
				return err
			}
			if retained {
				if record := c.State.Sessions.GetMut(id); record != nil {
					if previous.LastError != nil {
						record.CopyLastFailure(&previous)
					} else {
						record.LastError = nil
					}
					record.UpdatedAt = now()
					_ = c.persistSessionState(id)
				}
				slog.Info("continuing interrupted cross-target Move after daemon restart",
					"session_id", id,
					"reference", operation.OperationID,
					"phase", operation.Phase,
				)
				return c.ExecuteMove(ctx, admission, operation, nil, executor, manager, MoveSourceRelay{}, worker)
			}
		}
		if destinationTeardownConfirmed {
			_, err := c.restartRetainedMoveSource(ctx, admission, operation, &previous, executor)
			if err != nil {
				slog.Warn("could not restart retained Move source after destination rollback",
					"session_id", id,
					"operation_id", operation.OperationID,
					"error", err.Error(),
				)
			}
		} else {
			slog.Warn("skipping source restart because destination teardown was not confirmed",
				"session_id", id,
				"operation_id", operation.OperationID,
			)
		}
		return rollbackErr
	case core.RecoveryContinuationRecoverCapture:
		if session.State == core.SessionStateClosing || session.State == core.SessionStateDestroying {
			if err := c.recoverMoveSourceStop(ctx, admission, operation, executor, manager); err != nil {
				return err
			}
		}
		if !operation.RetainsSourceEnvironment() {
			operation.Checkpoint = core.DeepClone(c.State.Sessions.Index(id).Checkpoint)
		}
		if !operation.RetainsSourceEnvironment() &&
			c.State.Sessions.Index(id).State == core.SessionStateStopped &&
			c.State.Sessions.Index(id).Target != nil {
			if err := c.cleanupStoppedTargetUnderSyncExclusion(ctx, admission, id, executor); err != nil {
				return err
			}
		}
		if core.AfterReconciledSourceStop(
			operation.IsActive() && operation.Phase == core.MovePhaseCapturing,
			operation.CancellationRequested,
			operation.Error != nil,
		) == core.ReconciledSourceStopActionContinueMove {
			retained, err := moveCheckpointRetained(operation)
			if err != nil {
				return err
			}
			if retained {
				return c.ExecuteMove(ctx, admission, operation, nil, executor, manager, MoveSourceRelay{}, worker)
			}
		}
		if operation.Error != nil {
			return errors.New(*operation.Error)
		}
		return errors.New("source stop was recovered; verified checkpoint retained. Retry move or Resume with previous settings")
	case core.RecoveryContinuationExplicitRetry:
		return errors.New("Move requires an explicit retry after the daemon restarted")
	}
	panic("unknown recovery continuation")
}

// Rust: the exhaustive `match` over a reconciliation that ends in an error.
func inPlaceReconciliationFailure(reconciliation InPlaceMoveReconciliation) error {
	switch reconciled := reconciliation.(type) {
	case InPlaceMoveReconciliationResolved:
		return errors.New(reconciled.Message)
	case InPlaceMoveReconciliationFailedAfterCommit:
		return errors.New(reconciled.Message)
	case InPlaceMoveReconciliationNeedsRepair:
		return reconciled.Value
	}
	panic("unknown in-place Move reconciliation")
}

// Rust: `Err(self.retain_failed_in_place_move(..)?)`: the retained failure
// is the Move's own error, unless retaining it fails.
func (c *Controller) retainedInPlaceMoveFailure(ctx context.Context, sessionID string, previous *core.SessionRecord, cause error) error {
	retained, err := c.retainFailedInPlaceMove(ctx, sessionID, previous, cause)
	if err != nil {
		return err
	}
	return retained
}

// Rust: `gate.project_memory_sync_slot(&id).checkpoint().await` held across
// `cleanup_stopped_target`.
func (c *Controller) cleanupStoppedTargetUnderSyncExclusion(ctx context.Context, admission *core.SessionAdmission, sessionID string, executor core.CommandExecutor) error {
	gate, _ := admission.GateAndSession()
	syncExclusion, err := gate.ProjectMemorySyncSlot(sessionID).Checkpoint(ctx)
	if err != nil {
		return err
	}
	defer syncExclusion.Release()
	return c.CleanupStoppedTarget(ctx, sessionID, executor, syncExclusion)
}

func (c *Controller) recoverMoveSourceStop(ctx context.Context, admission *core.SessionAdmission, operation *core.MoveOperation, executor core.CommandExecutor, manager *sessionruntime.SessionManagerControl) error {
	id := operation.Selection.SessionID
	var sourceRelay MoveSourceRelay
	// Rust drops the relay at each `drop(source_relay)` and at every return;
	// Drop leaves nothing held, so the deferred call is harmless after them.
	defer func() { sourceRelay.Drop() }()
	if c.State.Sessions.Index(id).State == core.SessionStateClosing {
		if !operation.InPlace {
			probed, err := store.RunAdmitted(ctx, admission, id, func(ctx context.Context) (*moveSourceStopProbe, error) {
				if err := executor.BeginResumableWork(); err != nil {
					return nil, err
				}
				probed, err := c.probeUnsealedSourceStop(ctx, admission, id, executor, manager)
				if readmit := executor.EndResumableWork("record Move source stop recovery"); readmit != nil {
					return nil, readmit
				}
				if executor.ShutdownInterrupted() {
					return nil, errMoveSourceStopHandedOff
				}
				if err == nil && probed != nil && probed.snapshot != nil {
					err = c.observePendingWorker(ctx, id, *probed.snapshot)
				}
				return probed, err
			})
			if err != nil {
				return err
			}
			if probed != nil {
				if core.MoveAwaitsSourceStopReconciliation(operation.InPlace, operation.Phase, operation.QueueAdmissionStarted, c.State.Sessions.Index(id).State, operation.RecoverySession != nil, operation.CheckpointRetained(), false, operation.Error != nil) {
					probed.attempt.move = operation
					if operation.Error != nil {
						probed.attempt.restart = operation.Error
					}
					if err := probed.attempt.promoteRestart(); err != nil {
						return err
					}
				}
				switch probed.decision {
				case core.SourceStopRecoverySettleAcceptedStop:
					if probed.attempt.accepted() && probed.attempt.requestRecorded() && !probed.checkpointOnly {
						if err := probed.attempt.waitForStop(ctx, executor); err != nil {
							return err
						}
					}
					return nil
				case core.SourceStopRecoveryRestoreRunning:
					if operation.CancellationRequested || operation.RetainsSourceEnvironment() {
						if probed.attempt.accepted() {
							if err := probed.attempt.clearAfterRestart(executor); err != nil {
								slog.Warn("could not clear refused suspend records after Move recovery",
									"session_id", id, "error", err.Error())
							}
						}
						record := c.State.Sessions.IndexMut(id)
						record.State = core.SessionStateRunning
						record.UpdatedAt = now()
						lastError := "Move was interrupted before the source was sealed; source retained"
						record.LastError = &lastError
						if err := store.SaveLifecycleSession(record); err != nil {
							return err
						}
					} else {
						if _, err := c.suspendSessionForMove(
							ctx,
							admission,
							id,
							executor,
							manager,
							operation,
							SourceTargetDispositionDestroy,
							MoveSourceRelay{},
						); err != nil {
							return err
						}
					}
					return nil
				}
			}
		}
		lease, err := moveSourceRelayLease(ctx, admission, manager, id)
		if err != nil {
			return err
		}
		sourceRelay = lease
		snapshot, held, err := sourceRelay.sync(ctx, id)
		if err != nil {
			return err
		}
		if !held {
			cancelled := operation.CancellationRequested || executor.CancellationRequested()
			if !operation.InPlace && operation.RetainsSourceEnvironment() && cancelled {
				sourceRelay.Drop()
				return c.settleRetainedSourceWorkerLiveness(ctx, id, executor)
			}
			if err := c.prepareMoveSourceCheckpoint(
				ctx,
				admission,
				id,
				executor,
				manager,
				operation,
				&sourceRelay,
				nil,
				nil,
			); err != nil {
				return err
			}
			if !sourceRelay.isHeld() {
				sourceRelay.Drop()
				lease, err := moveSourceRelayLease(ctx, admission, manager, id)
				if err != nil {
					return err
				}
				sourceRelay = lease
			}
			snapshot, held, err = sourceRelay.sync(ctx, id)
			if err != nil {
				return err
			}
		}
		if held {
			execution := snapshot.Operational.Get().Execution
			if operation.RetainsSourceEnvironment() && (execution == core.RelayExecutionStateClosing || execution == core.RelayExecutionStateClosed) {
				conn := controllerRelayLeaseConnectionMut(&sourceRelay.v0)
				if err := waitForRelayClosed(ctx, conn); err != nil {
					return err
				}
				snapshot = conn.Snapshot()
			}
			if err := c.observePendingWorker(sourceRelay.v1.Scope(ctx), id, snapshot); err != nil {
				return err
			}
			if snapshot.Operational.Get().CheckpointOnly && !operation.SourceCheckpointOnly {
				operation.SourceCheckpointOnly = true
				if err := store.SaveMoveOperation(operation); err != nil {
					return err
				}
			}
			sourceRelay.Drop()
			switch execution {
			case core.RelayExecutionStateClosing, core.RelayExecutionStateClosed:
				if operation.RetainsSourceEnvironment() {
					return nil
				}
			case core.RelayExecutionStateIdle, core.RelayExecutionStateRunning:
				if operation.CancellationRequested || operation.RetainsSourceEnvironment() {
					record := c.State.Sessions.IndexMut(id)
					record.State = core.SessionStateRunning
					record.UpdatedAt = now()
					lastError := "Move was interrupted before the source was sealed; source retained"
					record.LastError = &lastError
					if err := store.SaveLifecycleSession(record); err != nil {
						return err
					}
				} else {
					if _, err := c.suspendSessionForMove(
						ctx,
						admission,
						id,
						executor,
						manager,
						operation,
						SourceTargetDispositionDestroy,
						MoveSourceRelay{},
					); err != nil {
						return err
					}
				}
				return nil
			}
		}
	}
	if operation.RetainsSourceEnvironment() {
		return errors.New("retained Move source cannot be proven; refusing target teardown")
	}
	// A move's source stop was admitted by the move itself.
	_, err := c.RecoverInterruptedCloseManaged(
		ctx,
		admission,
		id,
		executor,
		manager,
		&core.SuspendConsent{},
		nil,
		SuspendSettlementTemporaryStop,
	)
	return err
}

// The probe `recover_move_source_stop` makes of a cross-target Move's unsealed
// source: whether its stop was recorded, its relay closed or its worker died.
// It returns nil when origin-delta suspension does not apply to the session.
func (c *Controller) probeUnsealedSourceStop(ctx context.Context, admission *core.SessionAdmission, id string, executor core.CommandExecutor, manager *sessionruntime.SessionManagerControl) (*moveSourceStopProbe, error) {
	if executor.ShutdownInterrupted() {
		return nil, errMoveSourceStopHandedOff
	}
	applies, err := originDeltaSuspendApplies(c, id, executor)
	if err != nil {
		return nil, err
	}
	if !applies {
		return nil, nil
	}
	attempt, err := loadMoveSuspend(c, id, executor)
	if err != nil {
		return nil, err
	}
	if attempt.restart != nil || (attempt.accepted() && attempt.requestRecorded()) {
		return &moveSourceStopProbe{attempt: attempt, decision: core.SourceStopRecoverySettleAcceptedStop}, nil
	}

	// The original worker owns an in-flight stop. Never replace it
	// just because its relay disconnected before stop readback.
	relay, err := moveSourceStopUntilShutdown(ctx, executor, func(ctx context.Context) (sourceStopRelay, error) {
		if manager == nil {
			return sourceStopRelay{err: errors.New("Move source session manager unavailable")}, nil
		}
		handle, err := manager.WaitForSession(ctx, id, 5*time.Second)
		if err != nil {
			// WaitForSession also times out if the manager itself stopped.
			// Only a confirmed absent actor permits the startup wait.
			var findErr error
			handle, findErr = manager.FindSession(ctx, id)
			if findErr != nil {
				return sourceStopRelay{err: findErr}, nil
			}
			if handle == nil {
				return sourceStopRelay{err: err, unavailable: true}, nil
			}
		}
		return inspectManagedSourceStop(ctx, handle, admission)
	})
	if err != nil {
		return nil, err
	}
	probed, err := c.readSourceStop(id, executor, relay)
	if err != nil || probed != nil {
		return probed, err
	}

	// Only an unanswered live agent can reach this point. A recorded stop,
	// dead worker or checkpoint-only launch never waits for the socket.
	pending, err := c.pendingSourceBoot(id)
	if err != nil {
		return nil, err
	}
	if !pending {
		return nil, relay.err
	}
	retry, err := moveSourceStopUntilShutdown(ctx, executor, func(ctx context.Context) (sourceStopRelay, error) {
		plan, err := targets.ReconnectPlan(&attempt.backend, id)
		if err != nil {
			return sourceStopRelay{}, err
		}
		if len(plan.Commands) == 0 {
			return sourceStopRelay{}, errors.New("reconnect plan is empty")
		}
		conn, err := c.connectPendingWorker(ctx, id, executor, &attempt.backend, attempt.root, &plan.Commands[0])
		if err != nil {
			return sourceStopRelay{err: err}, nil
		}
		if conn == nil {
			return sourceStopRelay{err: relay.err}, nil
		}
		defer conn.Close()
		// Take the same reservation as LeaseConnection before deciding
		// whether the startup connection is ours to use directly.
		reservation, err := admission.Lease(ctx, id)
		if err != nil {
			return sourceStopRelay{err: err}, nil
		}
		defer reservation.Release()
		handle, err := manager.FindSession(ctx, id)
		if err != nil {
			return sourceStopRelay{err: err}, nil
		}
		if handle != nil {
			reservation.Release()
			return inspectManagedSourceStop(ctx, handle, admission)
		}
		return inspectSourceStop(ctx, conn)
	})
	if err != nil {
		return nil, err
	}
	probed, err = c.readSourceStop(id, executor, retry)
	if err == nil && probed == nil {
		return nil, retry.err
	}
	return probed, err
}

type sourceStopRelay struct {
	snapshot                                   *core.ManagedSessionSnapshot
	checkpointOnly, barrierClosed, relayClosed bool
	err                                        error
	unavailable                                bool
}

func inspectManagedSourceStop(ctx context.Context, handle *sessionruntime.ManagedSessionHandle, admission *core.SessionAdmission) (sourceStopRelay, error) {
	lease, err := handle.LeaseConnection(ctx, admission)
	if err != nil {
		return sourceStopRelay{err: err, unavailable: sessionruntime.RelayTransportDeadMarks(err)}, nil
	}
	defer lease.Close()
	result, err := inspectSourceStop(ctx, lease.ConnectionMut())
	if err == nil && result.err == nil {
		lease.Release()
	}
	return result, err
}

func inspectSourceStop(ctx context.Context, conn *sessionruntime.StandaloneSession) (sourceStopRelay, error) {
	current, err := conn.Sync(ctx)
	if err != nil {
		return sourceStopRelay{err: err}, nil
	}
	operational := current.Operational.Get()
	var result sourceStopRelay
	switch operational.Execution {
	case core.RelayExecutionStateClosing, core.RelayExecutionStateClosed:
		if err := waitForRelayClosed(ctx, conn); err != nil {
			return sourceStopRelay{}, err
		}
		result.relayClosed = true
		current = conn.Snapshot()
	case core.RelayExecutionStateIdle, core.RelayExecutionStateRunning:
		current, result.barrierClosed, err = closeCheckpointBarrier(ctx, conn, nil)
		if err != nil {
			return sourceStopRelay{checkpointOnly: operational.CheckpointOnly, err: err}, nil
		}
	}
	result.snapshot = &current
	result.checkpointOnly = current.Operational.Get().CheckpointOnly
	return result, nil
}

// A nil result without an error means only lease acquisition failed and
// none of the durable or liveness answers could settle the stop.
func (c *Controller) readSourceStop(id string, executor core.CommandExecutor, relay sourceStopRelay) (*moveSourceStopProbe, error) {
	if executor.ShutdownInterrupted() {
		return nil, errMoveSourceStopHandedOff
	}
	attempt, err := loadMoveSuspend(c, id, executor)
	if err != nil {
		return nil, errors.Join(relay.err, err)
	}
	checkpointOnly := relay.checkpointOnly
	workerDead := false
	recorded := func() bool { return attempt.restart != nil || (attempt.accepted() && attempt.requestRecorded()) }
	if !relay.relayClosed && !recorded() && !checkpointOnly && !relay.barrierClosed {
		mode, present, err := attempt.liveWorkerMode(executor)
		if err != nil {
			return nil, errors.Join(relay.err, err)
		}
		workerDead = !present
		checkpointOnly = present && mode == core.WorkerRunModeCheckpointOnly
		if !checkpointOnly {
			// A stop may have been published immediately before disconnect or exit.
			attempt, err = loadMoveSuspend(c, id, executor)
			if err != nil {
				return nil, errors.Join(relay.err, err)
			}
		}
	}
	decision, ok := core.RecoverUnsealedSourceStop(relay.barrierClosed, relay.relayClosed || recorded(), checkpointOnly, workerDead)
	if !ok {
		if relay.unavailable {
			return nil, nil
		}
		if relay.err != nil {
			return nil, relay.err
		}
		return nil, errors.New("could not confirm cut barrier closed before restoring Move source")
	}
	return &moveSourceStopProbe{attempt: attempt, snapshot: relay.snapshot, decision: decision, checkpointOnly: checkpointOnly}, nil
}

// The legacy liveness probe of a cancelled Move's retained source worker while
// its relay is disconnected: a dead worker settles the stop; a live one keeps
// the Move from tearing the target down.
func (c *Controller) settleRetainedSourceWorkerLiveness(ctx context.Context, id string, executor core.CommandExecutor) error {
	if err := executor.BeginResumableWork(); err != nil {
		return err
	}
	workerDead, probeErr := func() (bool, error) {
		if executor.ShutdownInterrupted() {
			return false, errMoveSourceStopHandedOff
		}
		backend, root, err := c.workerPlacement(ctx, id)
		if err != nil {
			return false, err
		}
		var output core.CommandOutput
		if executor.CancellationRequested() && !executor.ShutdownInterrupted() {
			output, err = workerstaging.ProbeWorkerLiveness(core.NewShutdownOnly(executor), &backend, id, root)
		} else {
			output, err = workerstaging.ProbeWorkerLiveness(executor, &backend, id, root)
		}
		if err != nil {
			return false, err
		}
		if output.Status != 0 {
			return false, errors.New("legacy Move source worker liveness probe failed")
		}
		switch string(output.Stdout) {
		case "dead\n":
			return true, nil
		case "alive\n", "starting\n":
			return false, nil
		}
		return false, fmt.Errorf("unexpected legacy Move source worker liveness: %s",
			core.RustDebugString(core.LossyUTF8(output.Stdout)))
	}()
	readmitted := executor.EndResumableWork("probe legacy Move source worker liveness")
	if executor.ShutdownInterrupted() {
		if readmitted != nil {
			return readmitted
		}
		return errMoveSourceStopHandedOff
	}
	if probeErr != nil {
		return probeErr
	}
	if readmitted != nil {
		return readmitted
	}
	decision, ok := core.RecoverUnsealedSourceStop(false, false, false, workerDead)
	if !ok {
		return errors.New("retained Move source worker is still running while relay is disconnected")
	}
	if decision == core.SourceStopRecoveryRestoreRunning {
		panic("no closed barrier")
	}
	return nil
}

// `source_relay` is the source connection the Move confirmed against,
// held until the checkpoint that seals the source takes it over.
func (c *Controller) prepareInPlaceHandoff(ctx context.Context, id string, previousSession *core.SessionRecord, sourceBackend *core.TargetsTargetLocator, destProfile *core.HarnessProfile, includeNativePrior bool, executor core.CommandExecutor) (string, error) {
	materialized, err := store.LoadMaterializedSession(id)
	if err != nil {
		return "", err
	}
	if materialized == nil {
		return "", errors.New("cross-harness in-place Move session projection is missing")
	}
	canonical, err := transcript.CanonicalSessionFromMaterializedOwned(*materialized)
	if err != nil {
		return "", err
	}
	var nativePrior *mjimport.PriorCompaction
	if includeNativePrior {
		prior, found, err := nativePriorFromTargetWhileCancellable(
			ctx,
			id,
			sourceBackend,
			previousSession.HarnessKind,
			previousSession.NativeSessionID,
			&canonical,
			executor,
		)
		if err != nil {
			return "", err
		}
		if found {
			nativePrior = &prior
		}
	}
	contextBytes := mjimport.ProfileHandoffBytes(destProfile)
	handoff, err := utilityHandoffWhileCancellable(
		ctx,
		id,
		&c.Config,
		&canonical,
		nativePrior,
		contextBytes,
		executor,
		context.Background(),
	)
	if err != nil {
		return "", fmt.Errorf("prepare cross-harness in-place handoff: %w", err)
	}
	return handoff, nil
}

func (c *Controller) finishParkedInPlaceMove(ctx context.Context, admission *core.SessionAdmission, operation *core.MoveOperation, executor core.CommandExecutor, worker LifecycleWorker) error {
	id := operation.Selection.SessionID
	returned, err := c.settlePendingParkedMoveBoot(ctx, admission, id, operation.OperationID, executor)
	if returned {
		// The Move is still accepted work on a parked session, which a daemon
		// that finds it later would run as well.
		slog.Warn("the worker of a parked Move did not start under an earlier daemon; running the Move again",
			"session_id", id, "operation_id", operation.OperationID, "error", err.Error())
		return c.executeParkedInPlaceMove(ctx, admission, operation, executor, worker)
	}
	// The finalizer reads the boot outcome in the transaction that records
	// an interrupted attempt. Retirement of an intent alone proves nothing.
	return err
}
