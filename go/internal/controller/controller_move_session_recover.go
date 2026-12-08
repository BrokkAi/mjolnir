// Port of mj-controller/src/controller/move_session.rs: Move recovery and the interrupted source stop.

package controller

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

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

func (c *Controller) RecoverMoveManagedControlled(ctx context.Context, admission *core.SessionAdmission, operation core.MoveOperation, executor core.CommandExecutor, manager *sessionruntime.SessionManagerControl) (core.MoveOutcome, error) {
	panic("unported: mj-controller/src/controller/move_session.rs Controller::recover_move_managed_controlled")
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
			core.RustDebugString(strings.ToValidUTF8(string(output.Stdout), "�")))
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
