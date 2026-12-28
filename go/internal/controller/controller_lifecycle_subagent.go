// Port of mj-controller/src/controller/lifecycle/subagent.rs.

// A child owns its conversation and worker, while its parent owns the workspace.

package controller

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

// Persist the child's final relay events before removing its private
// worker state. No repository or native-session archive is needed: a
// closed child is not resumed independently of its parent.
func (c *Controller) SuspendSubagentControlled(ctx context.Context, admission *core.SessionAdmission, sessionID string, executor core.CommandExecutor, manager *sessionruntime.SessionManagerControl, beforeClose BeforeClose) (bool, error) {
	return c.SuspendSubagentControlledReserved(ctx, admission, sessionID, executor, manager, beforeClose, nil, core.CloseKindSuspend)
}

func (c *Controller) SuspendSubagentControlledReserved(ctx context.Context, admission *core.SessionAdmission, sessionID string, executor core.CommandExecutor, manager *sessionruntime.SessionManagerControl, beforeClose BeforeClose, heldReservation *SuspendRelayReservation, closeKind core.CloseKind) (bool, error) {
	// The close runs on its own goroutine, so a daemon handoff can end the
	// wait for it. Rust drops the close future at its next await point; the
	// context ends the same wait here, and the close is awaited, so nothing
	// keeps changing `c` after this returns.
	closeCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	type closeResult struct {
		closed bool
		err    error
	}
	done := make(chan closeResult, 1)
	go func() {
		closed, err := store.RunAdmitted(closeCtx, admission, sessionID, func(ctx context.Context) (bool, error) {
			return c.closeSubagentAdmitted(ctx, admission, sessionID, executor, manager, beforeClose, heldReservation, closeKind)
		})
		done <- closeResult{closed, err}
	}()
	ticker := time.NewTicker(sessionruntime.CancellationPollInterval)
	defer ticker.Stop()
	for {
		select {
		case result := <-done:
			return result.closed, result.err
		case <-ticker.C:
			if executor.ShutdownInterrupted() {
				cancel()
				<-done
				return false, errors.New("sub-agent close interrupted for daemon handoff; its journal and close intent are retained")
			}
		}
	}
}

// The close itself, under the child's worker permit. Nested in
// `suspend_subagent_controlled_reserved` in Rust (the `run_admitted` block).
func (c *Controller) closeSubagentAdmitted(ctx context.Context, admission *core.SessionAdmission, sessionID string, executor core.CommandExecutor, manager *sessionruntime.SessionManagerControl, beforeClose BeforeClose, heldReservation *SuspendRelayReservation, closeKind core.CloseKind) (deferred bool, resultErr error) {
	owner, err := store.Require(ctx, sessionID)
	if err != nil {
		return false, err
	}
	if err := owner.VerifyCachedTarget(&c.State); err != nil {
		return false, err
	}
	if !c.State.Subagents.ContainsKey(sessionID) {
		return false, fmt.Errorf("session %s is not a sub-agent", sessionID)
	}
	current := c.State.Sessions.GetShared(sessionID)
	if current == nil {
		return false, fmt.Errorf("unknown session %s", sessionID)
	}
	previous := *current
	live := previous.Target != nil && slices.Contains([]core.SessionState{
		core.SessionStateRunning,
		core.SessionStateDisconnected,
		core.SessionStateCheckpointing,
		core.SessionStateClosing,
		core.SessionStateError,
	}, previous.State)
	var heldRelay controllerRelayLease
	var preHeldBarrierID *string
	if heldReservation != nil {
		heldRelay = heldReservation.lease
		barrierID := heldReservation.barrierCommandID
		preHeldBarrierID = &barrierID
	}
	// Every exit that has not released the relay drops it, as Rust's
	// destructors do.
	var relay controllerRelayLease
	var operational *core.RelayOperationalState
	var barrier *childCloseBarrier
	var sealed bool
	defer func() {
		if relay != nil {
			dropSubagentCloseRelay(relay)
		} else if heldRelay != nil {
			// A reservation of a child that is not live is never used.
			dropSubagentCloseRelay(heldRelay)
		}
	}()
	if live {
		record := c.State.Sessions.GetMut(sessionID)
		applyCloseCheckpointStarted(record, now())
		if err := store.SaveLifecycleSession(record); err != nil {
			return false, c.restorePriorSessionAfterPersistenceFailure(sessionID, &previous,
				fmt.Errorf("persist child close intent before synchronizing its conversation: %w", err))
		}
		cancelled, err := store.LoadClosingCancelRequested(sessionID)
		if err != nil {
			return false, withLifecycleFailureReason(err, sessiontypes.LifecycleFailureReasonSuspendPending)
		}
		// Until rollback is durable, a failed probe or cleanup must leave
		// Closing and the journal for recovery, never assume a live harness.
		defer func() {
			if resultErr != nil && (cancelled || executor.CancellationRequested()) && c.State.Sessions.Index(sessionID).State == core.SessionStateClosing {
				resultErr = withLifecycleFailureReason(resultErr, sessiontypes.LifecycleFailureReasonSuspendPending)
			}
		}()
		// Closing retains the target and journal, and startup resumes
		// it. None of the worker waits below should hold up replacing
		// the daemon, even when the relay never answers.
		if err := executor.BeginResumableWork(); err != nil {
			return false, err
		}
		// The sync uses its own connection. Join it before either a
		// checkpoint-only restart or the ordinary close stops the child.
		if manager != nil {
			guard, err := holdLiveSyncForWorkerStop(ctx, executor, manager, sessionID)
			if err != nil {
				return false, err
			}
			defer guard.Release()
		}
		backend, err := targets.BackendLocator(previous.Target, &previous, &c.Config)
		if err != nil {
			return false, err
		}
		plan, err := targets.ReconnectPlan(&backend, sessionID)
		if err != nil {
			return false, err
		}
		if len(plan.Commands) == 0 {
			return false, errors.New("reconnect plan is empty")
		}
		reconnect := plan.Commands[0]
		// A reachable relay always has its conversation synchronized,
		// whatever its root looks like. Only a worker proven dead is
		// judged by its root.
		var connected controllerRelayLease
		var connectErr error
		if heldRelay != nil {
			connected = heldRelay
			heldRelay = nil
		} else {
			connected, connectErr = connectCheckpointRelay(ctx, admission, sessionID, manager, &reconnect, nil)
		}
		switch {
		case connectErr == nil:
			relay = connected
		case sessionruntime.WorkerConnectNeedsRestart(connectErr) || isSuspendActorUnavailable(connectErr):
			recovered, err := c.recoverDeadChildRelay(ctx, admission, sessionID, &previous, executor, manager, &reconnect, connectErr)
			if err != nil {
				return false, err
			}
			relay = recovered
		default:
			return false, connectErr
		}
		if relay != nil {
			snapshot, err := controllerRelayLeaseConnectionMut(&relay).Sync(ctx)
			if err != nil {
				return false, err
			}
			operational = snapshot.Operational.Get()
			sealed = operational.Execution == core.RelayExecutionStateClosing || operational.Execution == core.RelayExecutionStateClosed
		}
		// A dead child may have no journal. Otherwise the relay, including
		// a recovered checkpoint worker, decides whether Close was sealed.
		if !sealed {
			if cancelled || (executor.CancellationRequested() && !executor.ShutdownInterrupted()) {
				return false, c.rejectChildClose(ctx, admission, sessionID, &previous, &relay, operational, executor, ErrCloseCancelledBeforeCommit)
			}
			if relay != nil {
				barrier, err = c.openChildCloseBarrier(ctx, admission, sessionID, &previous, executor, &relay, &preHeldBarrierID, &beforeClose)
				if err != nil {
					return false, err
				}
			}
		}
	}
	if beforeClose != nil {
		if err := beforeClose(ctx); err != nil {
			if live && !sealed {
				return false, c.rejectChildClose(ctx, admission, sessionID, &previous, &relay, operational, executor, err)
			}
			return false, err
		}
	}
	if relay != nil {
		connection := controllerRelayLeaseConnectionMut(&relay)
		if barrier != nil {
			closeID, err := core.NewCommandID("child-close")
			if err != nil {
				return false, err
			}
			if _, err := connection.Submit(ctx, closeID, core.RelayCommandClose{
				BarrierCommandID: barrier.commandID,
				Expected:         barrier.cursor,
			}); err != nil {
				return false, err
			}
		}
		// A retry can find an accepted Close whose barrier was not
		// released before the previous controller disappeared.
		snapshot, err := connection.Sync(ctx)
		if err != nil {
			return false, err
		}
		if pending := snapshot.Operational.Get().CheckpointBarrier; pending != nil {
			completeID, err := core.NewCommandID("child-close-complete")
			if err != nil {
				return false, err
			}
			if _, err := connection.Submit(ctx, completeID, core.RelayCommandCompleteCheckpoint{BarrierCommandID: *pending}); err != nil {
				return false, err
			}
		}
		if err := waitForRelayClosed(ctx, connection); err != nil {
			return false, err
		}
	}
	// Destroying means the final conversation is durable. Recovery
	// can finish cleanup even if the worker or its files are gone.
	beforeTeardown := *c.State.Sessions.Index(sessionID)
	record := c.State.Sessions.GetMut(sessionID)
	record.State = core.SessionStateDestroying
	record.UpdatedAt = now()
	if err := store.SaveLifecycleSessionWithCloseKind(record, closeKind); err != nil {
		return false, c.restorePriorSessionAfterPersistenceFailure(sessionID, &beforeTeardown,
			fmt.Errorf("persist child teardown after synchronizing its final conversation: %w", err))
	}
	session := *c.State.Sessions.Index(sessionID)
	outcome, outcomeErr := c.stopTargetAndSettle(ctx, sessionID, &session, executor, cloneRetirementPrerequisiteNone, store.SaveSuspendedSession)
	if relay != nil {
		controllerRelayLeaseRelease(relay)
		relay = nil
	}
	return outcome, outcomeErr
}

// The cut a child's close seals: the barrier's command and its ready cursor.
type childCloseBarrier struct {
	commandID string
	cursor    core.RelayCursor
}

// The relay of a child whose worker could not be reached, once its worker is
// proved dead: nil when it left no relay state to synchronize, otherwise the
// relay of a checkpoint-only worker. Nested in
// `suspend_subagent_controlled_reserved` in Rust (the `Err(error) if
// worker_connect_needs_restart(..)` arm).
func (c *Controller) recoverDeadChildRelay(ctx context.Context, admission *core.SessionAdmission, sessionID string, previous *core.SessionRecord, executor core.CommandExecutor, manager *sessionruntime.SessionManagerControl, reconnect *core.CommandSpec, connectErr error) (controllerRelayLease, error) {
	backend, workerRoot, err := c.workerPlacement(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	liveness, err := workerstaging.ProbeWorkerLiveness(executor, &backend, sessionID, workerRoot)
	if err != nil {
		return nil, err
	}
	if liveness.Status != 0 || strings.TrimSpace(core.LossyUTF8(liveness.Stdout)) != "dead" {
		return nil, fmt.Errorf("child relay is unreachable, but its worker is not confirmed dead; preserving its private journal: %w", connectErr)
	}
	// A Create cancelled before its worker reached its
	// durable relay leaves no worker root, or a root without
	// relay state. There is no journal to synchronize, and a
	// checkpoint-only worker would refuse the root, so go
	// straight to cleanup. When the probe cannot tell, keep
	// the recovery path.
	if workerstaging.WorkerRecoveryOf(executor, &backend, sessionID, workerRoot) == workerstaging.WorkerRecoveryNothingToRecover {
		slog.Info("closing a sub-agent whose dead worker left no relay state, without checkpoint recovery",
			"session_id", sessionID, "target_id", previous.TargetTemplateID, "worker_root", workerRoot)
		return nil, nil
	}
	connection, err := c.restartWorkerForCheckpointOnly(ctx, sessionID, executor, &backend, workerRoot, reconnect)
	if err != nil {
		return nil, fmt.Errorf("recover dead child worker without starting its harness: %w", err)
	}
	return adoptRestartedCheckpointRelay(ctx, admission, sessionID, manager, connection)
}

// Open, or find, the close barrier of a child's relay and wait until it is
// ready, recovering an unresponsive worker once. Nested in
// `suspend_subagent_controlled_reserved` in Rust (the `loop` that builds
// `(command_id, ready)`).
func (c *Controller) openChildCloseBarrier(ctx context.Context, admission *core.SessionAdmission, sessionID string, previous *core.SessionRecord, executor core.CommandExecutor, relay *controllerRelayLease, preHeldBarrierID **string, beforeClose *BeforeClose) (*childCloseBarrier, error) {
	restartedWorker := false
	for {
		connection := controllerRelayLeaseConnectionMut(relay)
		snapshot, err := connection.Sync(ctx)
		if err != nil {
			return nil, err
		}
		var commandID string
		if existing := snapshot.Operational.Get().CheckpointBarrier; existing != nil {
			commandID = *existing
		} else if taken := *preHeldBarrierID; taken != nil {
			*preHeldBarrierID = nil
			commandID = *taken
		} else {
			commandID, err = core.NewCommandID("child-close-barrier")
			if err != nil {
				return nil, err
			}
			reason := "close sub-agent without archiving its parent's workspace"
			if _, err := connection.Submit(ctx, commandID, core.RelayCommandBeginCheckpoint{
				Reason:                     &reason,
				PreservesUncertainSteering: false,
			}); err != nil {
				return nil, err
			}
		}
		timeout := checkpointBarrierTimeout
		if restartedWorker {
			timeout = checkpointBarrierTimeoutAfterRestart
		}
		ready, waitErr := waitForCheckpointBarrier(ctx, controllerRelayLeaseConnectionMut(relay), sessionID, commandID,
			timeout, interruptWhileRunning, previous.HarnessKind)
		if waitErr == nil {
			cursor := ready.Operational.Get().CheckpointReady
			if cursor == nil {
				return nil, errors.New("sub-agent close barrier has no ready cursor")
			}
			return &childCloseBarrier{commandID: commandID, cursor: *cursor}, nil
		}
		if restartedWorker {
			return nil, waitErr
		}
		backend, workerRoot, err := c.workerPlacement(ctx, sessionID)
		if err != nil {
			return nil, err
		}
		plan, err := targets.ReconnectPlan(&backend, sessionID)
		if err != nil {
			return nil, err
		}
		if len(plan.Commands) == 0 {
			return nil, errors.New("reconnect plan is empty")
		}
		reconnect := plan.Commands[0]
		taken := *beforeClose
		*beforeClose = nil
		recovery, err := c.recoverCheckpointBarrier(ctx, sessionID, executor, relay, &backend, workerRoot, &reconnect, taken, waitErr)
		if err != nil {
			return nil, err
		}
		if rejected, ok := recovery.(barrierRecoveryOutcomeCloseRejected); ok {
			return nil, c.rejectChildClose(ctx, admission, sessionID, previous, relay, snapshot.Operational.Get(), executor, rejected.value)
		}
		restartedWorker = true
	}
}

// Whether a relay failure says the suspend's session actor is gone.
func isSuspendActorUnavailable(err error) bool {
	var unavailable *SuspendActorUnavailable
	return errors.As(err, &unavailable)
}

// Rust drops a relay lease that was not released: a managed lease closes,
// which disconnects its proxy and cancels an abandoned worker barrier, and a
// standalone connection is closed.
func dropSubagentCloseRelay(relay controllerRelayLease) {
	switch lease := relay.(type) {
	case controllerRelayLeaseManaged:
		if lease.lease != nil {
			lease.lease.Close()
		}
	case controllerRelayLeaseStandalone:
		standalone := lease.value
		standalone.Close()
	}
}

// ErrCloseCancelledBeforeCommit records a cancellation that won before
// shutdown. Interrupting its cleanup cannot turn it into a resumable close.
var ErrCloseCancelledBeforeCommit = core.OperationCancelled("operation cancelled before the session began to stop")

func (c *Controller) rejectChildClose(ctx context.Context, admission *core.SessionAdmission, sessionID string, previous *core.SessionRecord, relay *controllerRelayLease, operational *core.RelayOperationalState, executor core.CommandExecutor, rejection error) error {
	// Leave Closing and its consent for startup. The deferred lease drop
	// disconnects the relay and releases the abandoned barrier.
	reason, _ := core.RefusalOf(rejection)
	code, _ := reason.Code()
	if code == core.HandoffRefusalCode || (executor.ShutdownInterrupted() && !errors.Is(rejection, ErrCloseCancelledBeforeCommit)) {
		return rejection
	}
	if operational != nil {
		if err := controllerRelayLeaseCancelAbandonedBarrier(ctx, relay, admission); err != nil {
			return fmt.Errorf("release the barrier of a sub-agent whose close did not commit: %w", err)
		}
		dropSubagentCloseRelay(*relay)
		*relay = nil
		if operational.CheckpointOnly {
			if err := c.stopQuiescentWorker(ctx, sessionID, executor, core.NewShutdownOnly(executor)); err != nil {
				return fmt.Errorf("stop the child's checkpoint worker after cancellation: %w", err)
			}
		}
	}
	closing := *c.State.Sessions.Index(sessionID)
	record := c.State.Sessions.GetMut(sessionID)
	if operational == nil || operational.CheckpointOnly {
		// Keep the private root for repair or another close. There is
		// no harness that could accept a turn.
		record.State = core.SessionStateError
	} else {
		record.State = stateAfterUnsealedClose(previous)
	}
	record.UpdatedAt = now()
	if err := c.persistSessionTransitionOrRestore(sessionID, &closing, "restore a sub-agent whose close did not commit"); err != nil {
		return err
	}
	return rejection
}
