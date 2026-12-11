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
	"github.com/BrokkAi/mjolnir/go/internal/mjimport"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/transcript"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

// Move source stop recovery, which a daemon handoff interrupts.
var errMoveSourceStopHandedOff = errors.New("Move source stop recovery was handed off")

// Rust: `tokio::select! { biased; () = until_shutdown(executor) => bail!, result = work => result }`.
//
// Shutdown is polled first, as `biased` does. When it interrupts the work, the
// work's context ends, the value the work produced is released through drop,
// and the result is errMoveSourceStopHandedOff, which no work returns itself.
func moveSourceStopUntilShutdown[T any](ctx context.Context, executor core.CommandExecutor, work func(ctx context.Context) (T, error), drop func(T)) (T, error) {
	var zero T
	if executor.ShutdownInterrupted() {
		return zero, errMoveSourceStopHandedOff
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
		if err == nil && drop != nil {
			drop(value)
		}
		return zero, errMoveSourceStopHandedOff
	default:
	}
	return value, err
}

// What the probe of an unsealed source stop decided.
type moveSourceStopProbe struct {
	attempt        originDeltaSuspend
	decision       core.SourceStopRecovery
	checkpointOnly bool
}

func (c *Controller) RecoverMoveManagedControlled(ctx context.Context, admission *core.SessionAdmission, operation core.MoveOperation, executor core.CommandExecutor, manager *sessionruntime.SessionManagerControl) (MoveResult, error) {
	id := operation.Selection.SessionID
	return store.RunAdmitted(ctx, admission, id, func(ctx context.Context) (MoveResult, error) {
		err := c.recoverMoveManagedBody(ctx, admission, &operation, executor, manager)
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
func (c *Controller) recoverMoveManagedBody(ctx context.Context, admission *core.SessionAdmission, operation *core.MoveOperation, executor core.CommandExecutor, manager *sessionruntime.SessionManagerControl) error {
	id := operation.Selection.SessionID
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
			return c.ExecuteMove(ctx, admission, operation, nil, executor, manager, MoveSourceRelay{})
		}
		if operation.Phase == core.MovePhaseDestinationStarting &&
			inPlaceSession.State == core.SessionStateRunning &&
			!operation.InPlaceState.IsFenced() {
			return c.finishParkedInPlaceMove(ctx, admission, operation, executor)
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
		return c.ExecuteMove(ctx, admission, operation, nil, executor, manager, held)
	}
	if recovery.Entry != nil && *recovery.Entry == core.RecoveryEntryDestinationOwned {
		if !core.DestinationQueueMayContinue(operation) {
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
				if _, err := c.restartRetainedMoveSource(ctx, admission, id, &previous, executor); err != nil {
					return err
				}
				return core.OperationCancelled("Move was cancelled; source retained")
			}
			return c.ExecuteMove(ctx, admission, operation, nil, executor, manager, MoveSourceRelay{})
		}
	}
	if session.State == core.SessionStateClosing || session.State == core.SessionStateDestroying {
		// A person's cancel must not cut the source's cleanup short,
		// but daemon shutdown and the bound still do.
		cleanup := core.NewCleanupTimeout(core.NewShutdownOnly(executor), moveSourceCleanupTimeout)
		// An in-place Move writes `recovery_session` only after its
		// relay reported Closed, so the seal is a durable fact of the
		// Move. Asking the sealed relay again cannot change it and
		// fails when its actor is gone, which left the record
		// `Closing` (suspending) with nothing to finish it.
		sealed := operation.InPlace && operation.RecoverySession != nil && session.State == core.SessionStateClosing
		if !sealed {
			if err := c.recoverMoveSourceStop(ctx, admission, operation, cleanup, manager); err != nil {
				return err
			}
		}
		// A Move that keeps the environment restores only from the
		// handoff its seal recorded. Taking the source's older full
		// checkpoint here would make a lost handoff look retained.
		if !operation.RetainsSourceEnvironment() {
			operation.Checkpoint = core.DeepClone(c.State.Sessions.Index(id).Checkpoint)
		}
		if operation.RetainsSourceEnvironment() && c.State.Sessions.Index(id).State == core.SessionStateClosing {
			previous := *c.State.Sessions.Index(id)
			if operation.InPlace {
				recoverySession := core.DeepClone(previous)
				operation.RecoverySession = &recoverySession
				if operation.IsActive() && !operation.CancellationRequested {
					return c.retryInterruptedInPlaceMove(ctx, admission, operation, &previous, executor, manager)
				}
				cause := errors.New("Move source sealed; environment retained for explicit retry")
				return c.retainedInPlaceMoveFailure(ctx, id, &previous, cause)
			}
			restarted, err := c.restartRetainedMoveSource(ctx, admission, id, &previous, cleanup)
			if err != nil {
				return fmt.Errorf("could not restart retained Move source after stop settled: %w", err)
			}
			if restarted {
				operation.RecoverySession = nil
				operation.SourceSnapshot = nil
				operation.SourceCheckpointOnly = false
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
			if !operation.InPlace && state == core.SessionStateStopped &&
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
				return errors.New(interruptedSourceStopMessage(
					"Move source stop recovered; no destination work was started. Retry Move or Resume with previous settings",
					operation.InPlace,
				))
			}
			// The stop was interrupted before the seal (or finished sealing
			// a cross-target Move): resume the Move in the arm below.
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
		var relay MoveSourceRelay
		if operation.InPlace {
			leased, err := moveSourceRelayLease(ctx, admission, manager, id)
			if err != nil {
				return err
			}
			relay = leased
		}
		return c.ExecuteMove(ctx, admission, operation, nil, executor, manager, relay)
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
		c.CleanupMoveGrantedKeys(operation, executor)
		if !core.DestinationQueueMayContinue(operation) {
			return core.OperationCancelled("Move was cancelled; ready destination retained")
		}
		if err := c.retireMoveSourceIfNeeded(ctx, operation, executor); err != nil {
			return err
		}
		RestoreMoveQueueHold(operation)
		return c.admitMoveQueue(ctx, operation, executor)
	case core.RecoveryContinuationAdoptReadyDestination, core.RecoveryContinuationReadyDestinationMismatch:
		c.CleanupMoveGrantedKeys(operation, executor)
		if *continuation != core.RecoveryContinuationAdoptReadyDestination {
			return errors.New("ready destination does not match the move intent")
		}
		core.MoveMachineStep(operation, core.MoveMachineEventDestinationIdentified(&session))
		core.MoveMachineStep(operation, core.MoveMachineEvent{Kind: core.MoveMachineEventKindDestinationReady})
		if err := store.CommitMoveDestinationOwns(operation, &session); err != nil {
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
		c.CleanupMoveGrantedKeys(operation, executor)
		if operation.RecoverySession == nil {
			return errors.New("move lacks its stopped recovery identity; retain resources for inspection")
		}
		previous := core.DeepClone(*operation.RecoverySession)
		if operation.InPlace && !operation.CancellationRequested {
			return c.retryInterruptedInPlaceMove(ctx, admission, operation, &previous, executor, manager)
		}
		cause := errors.New("destination restoration was interrupted before DestinationOwns; source retained for retry")
		if operation.InPlace {
			return c.retainedInPlaceMoveFailure(ctx, id, &previous, cause)
		}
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
		rollbackErr, err := c.RollbackFailedResume(ctx, id, &previous, sourceEnvironment, false, cause, executor)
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
						lastError := *previous.LastError
						record.LastError = &lastError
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
				return c.ExecuteMove(ctx, admission, operation, nil, executor, manager, MoveSourceRelay{})
			}
		}
		if destinationTeardownConfirmed {
			restarted, err := c.restartRetainedMoveSource(ctx, admission, id, &previous, executor)
			if err != nil {
				slog.Warn("could not restart retained Move source after destination rollback",
					"session_id", id,
					"operation_id", operation.OperationID,
					"error", err.Error(),
				)
				rollbackErr = &core.CleanupError{Message: rollbackErr.Error(), Wrapped: rollbackErr, Primary: rollbackErr, Cleanup: err}
			} else if restarted {
				operation.RecoverySession = nil
				operation.SourceSnapshot = nil
			}
		} else {
			slog.Warn("skipping source restart because destination teardown was not confirmed",
				"session_id", id,
				"operation_id", operation.OperationID,
			)
		}
		if cleanupResult != nil {
			cause := cleanupResult
			if operation.PreparedDestination != nil {
				if _, pending := operation.PreparedDestination.State.(core.PreparedDestinationStateCleanupPending); pending {
					cause = core.RetryScheduled(cause)
				}
			}
			rollbackErr = &core.CleanupError{Message: rollbackErr.Error(), Wrapped: rollbackErr, Primary: rollbackErr, Cleanup: cause}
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
		if !operation.InPlace &&
			core.AfterReconciledSourceStop(
				operation.IsActive() && operation.Phase == core.MovePhaseCapturing,
				operation.CancellationRequested,
				operation.Error != nil,
			) == core.ReconciledSourceStopActionContinueMove {
			retained, err := moveCheckpointRetained(operation)
			if err != nil {
				return err
			}
			if retained {
				return c.ExecuteMove(ctx, admission, operation, nil, executor, manager, MoveSourceRelay{})
			}
		}
		if operation.Error != nil {
			return errors.New(*operation.Error)
		}
		return errors.New(interruptedSourceStopMessage(
			"source stop was recovered; verified checkpoint retained. Retry move or Resume with previous settings",
			operation.InPlace,
		))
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

// Finish an in-place Move whose daemon stopped after the source was
// sealed: right after the seal, before the swap, or during it. First give
// the record the shape a failed attempt leaves (`Error`, source identity,
// worker stopped, environment retained), then run the same restore the
// manual retry runs from that shape. A failure of this attempt ends the
// Move as `Failed`, where Destroy and a manual retry still work, and a
// `Failed` Move is not recovered again, so each interruption gets one
// automatic attempt.
func (c *Controller) retryInterruptedInPlaceMove(ctx context.Context, admission *core.SessionAdmission, operation *core.MoveOperation, previous *core.SessionRecord, executor core.CommandExecutor, manager *sessionruntime.SessionManagerControl) error {
	id := operation.Selection.SessionID
	// Record the destination phase before the record leaves `Closing`, so
	// a daemon that stops during this retry leaves a state that startup
	// retries again: `ClosingSource` with an `Error` record does not.
	core.MoveMachineStep(operation, core.MoveMachineEvent{Kind: core.MoveMachineEventKindRestoreStarted})
	recoverySession := *previous
	operation.RecoverySession = &recoverySession
	operation.UpdatedAt = now()
	if err := store.SaveMoveOperation(operation); err != nil {
		return err
	}
	if _, err := c.retainFailedInPlaceMove(
		ctx,
		id,
		previous,
		errors.New("the daemon stopped during this in-place Move; retrying it"),
	); err != nil {
		return err
	}
	slog.Info("retrying an in-place Move the daemon stopped after sealing its source",
		"session_id", id,
		"reference", operation.OperationID,
		"phase", operation.Phase,
	)
	return c.ExecuteMove(ctx, admission, operation, nil, executor, manager, MoveSourceRelay{})
}

func (c *Controller) recoverMoveSourceStop(ctx context.Context, admission *core.SessionAdmission, operation *core.MoveOperation, executor core.CommandExecutor, manager *sessionruntime.SessionManagerControl) error {
	id := operation.Selection.SessionID
	var sourceRelay MoveSourceRelay
	// Rust drops the relay at each `drop(source_relay)` and at every return;
	// Drop leaves nothing held, so the deferred call is harmless after them.
	defer func() { sourceRelay.Drop() }()
	if c.State.Sessions.Index(id).State == core.SessionStateClosing {
		if !operation.InPlace {
			if err := executor.BeginResumableWork(); err != nil {
				return err
			}
			probed, probeErr := c.probeUnsealedSourceStop(ctx, admission, id, executor, manager)
			readmitted := executor.EndResumableWork("record Move source stop recovery")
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
			if probed != nil {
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
							nil,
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
		if held && snapshot.Operational.Get().CheckpointOnly && !operation.SourceCheckpointOnly {
			operation.SourceCheckpointOnly = true
			if err := store.SaveMoveOperation(operation); err != nil {
				return err
			}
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
			switch snapshot.Operational.Get().Execution {
			case core.RelayExecutionStateClosing, core.RelayExecutionStateClosed:
				if operation.RetainsSourceEnvironment() {
					if sourceRelay.v0 == nil {
						return errors.New("source relay missing")
					}
					if err := waitForRelayClosed(ctx, controllerRelayLeaseConnectionMut(&sourceRelay.v0)); err != nil {
						return err
					}
					sourceRelay.Drop()
					return nil
				}
				sourceRelay.Drop()
			case core.RelayExecutionStateIdle, core.RelayExecutionStateRunning:
				sourceRelay.Drop()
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
						nil,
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
	attempt, err := originDeltaSuspendLoad(c, id, executor)
	if err != nil {
		return nil, err
	}
	if attempt.accepted() && attempt.requestRecorded() {
		return &moveSourceStopProbe{attempt: attempt, decision: core.SourceStopRecoverySettleAcceptedStop}, nil
	}

	// The original worker owns an in-flight stop. Never replace it
	// just because its relay disconnected before stop readback.
	type leasedRelay struct {
		lease    *sessionruntime.ManagedSessionLease
		snapshot core.ManagedSessionSnapshot
	}
	relay, relayErr := moveSourceStopUntilShutdown(ctx, executor, func(ctx context.Context) (leasedRelay, error) {
		handle, err := manager.WaitForSession(ctx, id, 5*time.Second)
		if err != nil {
			return leasedRelay{}, err
		}
		lease, err := handle.LeaseConnection(ctx, admission)
		if err != nil {
			return leasedRelay{}, err
		}
		snapshot, err := lease.ConnectionMut().Sync(ctx)
		if err != nil {
			lease.Close()
			return leasedRelay{}, err
		}
		return leasedRelay{lease: lease, snapshot: snapshot}, nil
	}, func(relay leasedRelay) { relay.lease.Close() })
	if errors.Is(relayErr, errMoveSourceStopHandedOff) {
		return nil, relayErr
	}
	var checkpointOnly, barrierClosed, relayClosed bool
	var releaseError error
	if relayErr != nil {
		releaseError = relayErr
	} else {
		// An unreleased lease is dropped (Close), which drops its proxy
		// connection; Rust drops it where each arm below leaves it unreleased.
		operational := relay.snapshot.Operational.Get()
		switch operational.Execution {
		case core.RelayExecutionStateClosing, core.RelayExecutionStateClosed:
			if _, err := moveSourceStopUntilShutdown(ctx, executor, func(ctx context.Context) (struct{}, error) {
				return struct{}{}, waitForRelayClosed(ctx, relay.lease.ConnectionMut())
			}, nil); err != nil {
				relay.lease.Close()
				return nil, err
			}
			relay.lease.Release()
			checkpointOnly, barrierClosed, releaseError, relayClosed = operational.CheckpointOnly, false, nil, true
		case core.RelayExecutionStateIdle, core.RelayExecutionStateRunning:
			type closedBarrier struct {
				current core.ManagedSessionSnapshot
				closed  bool
			}
			closed, err := moveSourceStopUntilShutdown(ctx, executor, func(ctx context.Context) (closedBarrier, error) {
				current, closed, err := closeCheckpointBarrier(ctx, relay.lease.ConnectionMut(), nil)
				return closedBarrier{current: current, closed: closed}, err
			}, nil)
			if errors.Is(err, errMoveSourceStopHandedOff) {
				relay.lease.Close()
				return nil, err
			}
			if err != nil {
				relay.lease.Close()
				checkpointOnly, barrierClosed, releaseError, relayClosed = operational.CheckpointOnly, false, err, false
			} else {
				relay.lease.Release()
				checkpointOnly, barrierClosed, releaseError, relayClosed = closed.current.Operational.Get().CheckpointOnly, closed.closed, nil, false
			}
		}
	}
	if executor.ShutdownInterrupted() {
		return nil, errMoveSourceStopHandedOff
	}
	attempt, err = originDeltaSuspendLoad(c, id, executor)
	if err != nil {
		return nil, err
	}
	stopRecorded := attempt.accepted() && attempt.requestRecorded()
	if relayClosed {
		return &moveSourceStopProbe{attempt: attempt, decision: core.SourceStopRecoverySettleAcceptedStop}, nil
	}
	workerDead := false
	if !stopRecorded && !checkpointOnly && !barrierClosed {
		mode, present, err := attempt.liveWorkerMode(executor)
		if err != nil {
			return nil, err
		}
		reread := false
		switch {
		case !present:
			workerDead = true
			reread = true
		case mode == core.WorkerRunModeCheckpointOnly:
			checkpointOnly = true
		default:
			reread = true
		}
		if reread {
			// A stop may have been published immediately before
			// the worker disconnected or exited.
			attempt, err = originDeltaSuspendLoad(c, id, executor)
			if err != nil {
				return nil, err
			}
			stopRecorded = attempt.accepted() && attempt.requestRecorded()
		}
	}
	decision, ok := core.RecoverUnsealedSourceStop(barrierClosed, stopRecorded, checkpointOnly, workerDead)
	if !ok {
		if releaseError != nil {
			return nil, releaseError
		}
		return nil, errors.New("could not confirm cut barrier closed before restoring Move source")
	}
	return &moveSourceStopProbe{attempt: attempt, decision: decision, checkpointOnly: checkpointOnly}, nil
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

func (c *Controller) finishParkedInPlaceMove(ctx context.Context, admission *core.SessionAdmission, operation *core.MoveOperation, executor core.CommandExecutor) error {
	id := operation.Selection.SessionID
	if err := c.settlePendingParkedMoveBoot(ctx, admission, id, executor); err != nil {
		return err
	}
	core.MoveMachineStep(operation, core.MoveMachineEvent{Kind: core.MoveMachineEventKindHandoffInstalled})
	core.MoveMachineStep(operation, core.MoveMachineEvent{Kind: core.MoveMachineEventKindParkedMoveCompleted})
	operation.UpdatedAt = now()
	return store.SaveMoveOperation(operation)
}
