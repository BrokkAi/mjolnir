// Port of mj-controller/src/controller/checkpoint/barrier.rs.

package controller

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

type SuspendActorUnavailable struct{}

// Rust: `Display::fmt`.
func (s *SuspendActorUnavailable) Error() string {
	return "session actor is unavailable"
}

// suspendActorUnavailableContext is `Error::new(SuspendActorUnavailable)
// .context(error)`: it reads as the failure that explains why the actor is
// unavailable, and errors.As finds the marker behind it. As in anyhow, only
// the text of that failure is kept.
type suspendActorUnavailableContext struct {
	cause error
}

func (e *suspendActorUnavailableContext) Error() string { return e.cause.Error() }
func (e *suspendActorUnavailableContext) Unwrap() error { return &SuspendActorUnavailable{} }

// An exclusive worker connection holding the suspend barrier. Dropping it
// disconnects the lease and cancels any abandoned worker barrier.
type SuspendRelayReservation struct {
	lease            controllerRelayLease
	barrierCommandID string
}

func reservationCommandID(s *SuspendRelayReservation) string {
	if s == nil || s.lease == nil {
		return ""
	}
	return s.barrierCommandID
}

func (s *SuspendRelayReservation) CutChecked() bool {
	return s != nil && s.lease != nil && controllerRelayLeaseConnectionMut(&s.lease).ProtocolVersion() >= core.RelayCutCheckedQuiesceProtocol
}

func reserveSuspendIdleOnLease(ctx context.Context, lease *controllerRelayLease, commandID string) error {
	_, busy, err := controllerRelayLeaseConnectionMut(lease).ReserveSuspendIdle(ctx, commandID)
	if err != nil {
		return err
	}
	if busy != nil {
		deferred := CheckpointDeferredHarnessBusy()
		return core.RefusalPrecondition(fmt.Sprintf("cannot suspend: %s; retry later or pass --interrupt", busy)).Wrap(&deferred)
	}
	return nil
}

func (s *SuspendRelayReservation) ConfirmIdle(ctx context.Context) error {
	_, busy, err := controllerRelayLeaseConnectionMut(&s.lease).ReserveSuspendIdle(ctx, s.barrierCommandID)
	if err != nil {
		return err
	}
	if busy != nil {
		return core.RefusalPrecondition(fmt.Sprintf("cannot suspend: %s; retry later or pass --interrupt", busy))
	}
	return nil
}

func (s *SuspendRelayReservation) Cancel(ctx context.Context, admission *core.SessionAdmission) error {
	return controllerRelayLeaseCancelAbandonedBarrier(ctx, &s.lease, admission)
}

// Close is what Rust's `Drop` does to a reservation nobody consumed: its lease
// disconnects, which cancels the worker's barrier. Idempotent.
func (s *SuspendRelayReservation) Close() {
	if s.lease != nil {
		dropSubagentCloseRelay(s.lease)
	}
}

func ReserveSuspendIdle(ctx context.Context, admission *core.SessionAdmission, manager *sessionruntime.SessionManagerControl, sessionID string, disconnected bool) (SuspendRelayReservation, error) {
	var handle *sessionruntime.ManagedSessionHandle
	var err error
	if disconnected {
		handle, err = manager.Session(ctx, sessionID)
	} else {
		handle, err = manager.WaitForSession(ctx, sessionID, 5*time.Second)
	}
	if err != nil {
		return SuspendRelayReservation{}, &suspendActorUnavailableContext{cause: err}
	}
	commandID, err := core.NewCommandID("suspend-barrier")
	if err != nil {
		return SuspendRelayReservation{}, err
	}
	lease, err := handle.LeaseConnectionForIdleSuspend(ctx, admission, commandID)
	if err != nil {
		return SuspendRelayReservation{}, err
	}
	return SuspendRelayReservation{
		lease:            controllerRelayLeaseManaged{handle: *handle, lease: lease},
		barrierCommandID: commandID,
	}, nil
}

func connectCheckpointRelay(ctx context.Context, admission *core.SessionAdmission, sessionID string, manager *sessionruntime.SessionManagerControl, reconnect *core.CommandSpec, projectMemory *sessiontypes.ProjectMemorySyncTarget) (controllerRelayLease, error) {
	if manager != nil {
		handle, err := manager.WaitForSession(ctx, sessionID, 5*time.Second)
		if err != nil {
			return nil, &suspendActorUnavailableContext{cause: err}
		}
		lease, err := handle.LeaseConnection(ctx, admission)
		if err != nil {
			return nil, err
		}
		lease.ConnectionMut().SetProjectMemoryTarget(projectMemory)
		return controllerRelayLeaseManaged{handle: *handle, lease: lease}, nil
	}
	target := sessiontypes.RelaySessionTarget{
		SessionID:      sessionID,
		Spec:           reconnect.Clone(),
		WorkerRecovery: nil,
		ProjectMemory:  projectMemory,
	}
	connection, err := sessionruntime.ConnectStandaloneSession(ctx, &target)
	if err != nil {
		return nil, err
	}
	return controllerRelayLeaseStandalone{value: connection}, nil
}

// The restarted connection is owned by this call: every failure drops it, as
// Rust's by-value parameter is dropped.
func adoptRestartedCheckpointRelay(ctx context.Context, admission *core.SessionAdmission, sessionID string, manager *sessionruntime.SessionManagerControl, connection sessionruntime.StandaloneSession) (controllerRelayLease, error) {
	if manager == nil {
		return controllerRelayLeaseStandalone{value: &connection}, nil
	}
	handle, err := manager.WaitForSession(ctx, sessionID, 5*time.Second)
	if err != nil {
		connection.Close()
		return nil, err
	}
	lease, err := handle.LeaseConnection(ctx, admission)
	if err != nil {
		slog.Warn("session actor could not lease after worker restart; using the restarted proxy: "+alternateErrorText(err),
			"session_id", sessionID)
		return controllerRelayLeaseStandalone{value: &connection}, nil
	}
	lease.ReplaceConnection(&connection)
	return controllerRelayLeaseManaged{handle: *handle, lease: lease}, nil
}

// What waiting for a barrier does while the session is working.
type barrierBusyPolicy int

const (
	barrierBusyPolicyDeferQuotaMove barrierBusyPolicy = iota
	// Request non-steering cancellation and wait for the turn to settle.
	// Close may interrupt work, but only an unresponsive or incompatible
	// worker needs restart recovery.
	barrierBusyPolicyInterruptWhileRunning
	// A non-interrupt suspend's reserved cut: work means the cut is spoiled,
	// so defer instead of cancelling it.
	barrierBusyPolicyDeferWhileWorking
)

// Rust: `BarrierBusyPolicy::of`.
func barrierBusyPolicyOf(exclusivity latchExclusivity) barrierBusyPolicy {
	switch exclusivity {
	case latchExclusivityQuota:
		return barrierBusyPolicyDeferQuotaMove
	default:
		return barrierBusyPolicyInterruptWhileRunning
	}
}

// Open the close barrier and check the same idle predicate on both sides.
// `relay` is `&mut ControllerRelayLease` in Rust: ending the latch or
// cancelling the barrier changes the caller's lease.
func beginCloseBarrier(ctx context.Context, admission *core.SessionAdmission, relay *controllerRelayLease, sessionID string, harness core.HarnessKind, exclusivity latchExclusivity, timeout time.Duration, operationID *string) (core.ManagedSessionSnapshot, string, error) {
	var quotaRecovery *core.QuotaRecovery
	if purpose, ok := exclusivity.closePurpose(); ok {
		snapshot, err := controllerRelayLeaseConnectionMut(relay).Sync(ctx)
		if err != nil {
			return core.ManagedSessionSnapshot{}, "", err
		}
		if !snapshot.Operational.Get().SafeToMove(harness, purpose) {
			controllerRelayLeaseEndLatch(relay)
			deferred := CheckpointDeferredHarnessBusy()
			return core.ManagedSessionSnapshot{}, "", &deferred
		}
		if exclusivity == latchExclusivityQuota {
			recovery, err := quotaMoveRecovery(snapshot.Operational.Get())
			if err != nil {
				return core.ManagedSessionSnapshot{}, "", err
			}
			copied := *recovery
			quotaRecovery = &copied
		}
	}
	commandID, err := core.NewCommandID("checkpoint")
	if err != nil {
		return core.ManagedSessionSnapshot{}, "", err
	}
	if operationID != nil {
		if err := store.CorrelateCheckpointBarrier(sessionID, *operationID, commandID); err != nil {
			return core.ManagedSessionSnapshot{}, "", err
		}
	}
	connection := controllerRelayLeaseConnectionMut(relay)
	preservesUncertainSteering := connection.ProtocolVersion() >= core.RelayCheckpointUncertainSteeringProtocol
	reason := "controller checkpoint"
	if _, err := connection.Submit(ctx, commandID, core.RelayCommandBeginCheckpoint{
		Reason:                     &reason,
		PreservesUncertainSteering: preservesUncertainSteering,
	}); err != nil {
		return core.ManagedSessionSnapshot{}, "", err
	}
	snapshot, err := waitForCheckpointBarrier(ctx, connection, sessionID, commandID, timeout, barrierBusyPolicyOf(exclusivity), harness)
	if err != nil {
		return core.ManagedSessionSnapshot{}, "", err
	}
	if purpose, ok := exclusivity.closePurpose(); ok {
		operational := snapshot.Operational.IntoInner()
		operational.CheckpointBarrier = nil
		if !operational.SafeToMove(harness, purpose) {
			deferred := CheckpointDeferredHarnessBusy()
			return core.ManagedSessionSnapshot{}, "", &deferred
		}
	}
	if quotaRecovery != nil {
		if err := validateQuotaMoveRecovery(quotaRecovery, snapshot.Operational.Get()); err != nil {
			if cancelErr := controllerRelayLeaseCancelAbandonedBarrier(ctx, relay, admission); cancelErr != nil {
				return core.ManagedSessionSnapshot{}, "", cancelErr
			}
			return core.ManagedSessionSnapshot{}, "", err
		}
	}
	return snapshot, commandID, nil
}

func validateQuotaMoveRecovery(expected *core.QuotaRecovery, operational *core.RelayOperationalState) error {
	current, err := quotaMoveRecovery(operational)
	if err != nil || !reflect.DeepEqual(current, expected) {
		return errors.New("quota Move recovery changed before source close")
	}
	return nil
}

func quotaMoveRecovery(operational *core.RelayOperationalState) (*core.QuotaRecovery, error) {
	recovery := core.SourceCutMachineQuotaRecovery(operational)
	if recovery == nil {
		return nil, errors.New("quota Move recovery was superseded")
	}
	return recovery, nil
}

func waitForCheckpointBarrier(ctx context.Context, relay *sessionruntime.StandaloneSession, sessionID string, commandID string, timeout time.Duration, busy barrierBusyPolicy, harness core.HarnessKind) (core.ManagedSessionSnapshot, error) {
	deadline := time.Now().Add(timeout)
	cancelSubmitted := false
	var cancelDeadline *time.Time
	var cancelStartedAt *time.Time
	for {
		snapshot, err := relay.Sync(ctx)
		if err != nil {
			return core.ManagedSessionSnapshot{}, err
		}
		if busy == barrierBusyPolicyDeferQuotaMove {
			operational := snapshot.Operational.IntoInner()
			operational.CheckpointBarrier = nil
			if !operational.SafeToMove(harness, core.MovePurposeQuotaRetry) {
				deferred := CheckpointDeferredHarnessBusy()
				return core.ManagedSessionSnapshot{}, &deferred
			}
		}
		if checkpointBarrierIsReady(&snapshot, commandID) {
			if cancelStartedAt != nil {
				slog.Info("active turn cancellation settled before checkpoint barrier",
					"session_id", sessionID,
					"barrier_command_id", commandID,
					"cancellation_ms", uint64(time.Since(*cancelStartedAt).Milliseconds()))
			}
			return snapshot, nil
		}
		// A turn the execution flag has not caught up with still has to be
		// cancelled, so this asks the shared state rather than the flag.
		activity := snapshot.Operational.Get().ActivityState()
		if busy == barrierBusyPolicyInterruptWhileRunning && activity.IsWorking() && !cancelSubmitted {
			cancelCommandID, err := core.NewCommandID("checkpoint-cancel-turn")
			if err != nil {
				return core.ManagedSessionSnapshot{}, err
			}
			_, err = relay.Submit(ctx, cancelCommandID, core.RelayCommandCancelTurn{})
			switch {
			case err == nil:
				cancelSubmitted = true
				started := time.Now()
				cancelStartedAt = &started
				limit := started.Add(checkpointCancelTimeout)
				cancelDeadline = &limit
				slog.Info("requested active turn cancellation before checkpoint barrier",
					"session_id", sessionID,
					"barrier_command_id", commandID)
			case checkpointCancelTurnNeedsWorkerRestart(err):
				unavailable := checkpointBarrierUnreachableCancelTurnUnavailable(commandID, relay.ProtocolVersion())
				return core.ManagedSessionSnapshot{}, fmt.Errorf("%w: %w", &unavailable, err)
			case sessionruntime.WorkerConnectNeedsRestart(err):
				unreachable := checkpointBarrierUnreachableCancelTurnUnreachable(commandID)
				return core.ManagedSessionSnapshot{}, fmt.Errorf("%w: %w", &unreachable, err)
			default:
				// The turn can finish between the status sync and this
				// submit. If the barrier won that race, continue from its
				// durable ready state; otherwise preserve the rejection.
				if settled, syncErr := relay.Sync(ctx); syncErr == nil && checkpointBarrierIsReady(&settled, commandID) {
					slog.Info("active turn settled while submitting checkpoint cancellation",
						"session_id", sessionID,
						"barrier_command_id", commandID)
					return settled, nil
				}
				return core.ManagedSessionSnapshot{}, fmt.Errorf("cancel active ACP turn before checkpoint barrier: %w", err)
			}
			continue
		}
		limit := deadline
		if cancelDeadline != nil {
			limit = *cancelDeadline
		}
		outOfTime := !time.Now().Before(limit)
		if ended := checkpointBarrierWaitEnded(&snapshot, commandID, busy, harness, outOfTime, cancelSubmitted); ended != nil {
			return core.ManagedSessionSnapshot{}, ended
		}
		if err := sleepWithContext(ctx, 100*time.Millisecond); err != nil {
			return core.ManagedSessionSnapshot{}, err
		}
	}
}

// Why one sync of a barrier that is not ready yet ends the wait, or `None` to
// keep waiting.
//
// The deadline means "wedged": it restarts the worker only after a close has
// already requested cancellation and the turn still has not settled. A
// checkpoint that can try again later defers as soon as it sees work. "Work"
// is the shared predicate, not the bare execution flag: a stale projection
// can report `Idle` while a harness turn or a foreground tool is still live,
// and treating that as wedged would restart the worker under it.
func checkpointBarrierWaitEnded(snapshot *core.ManagedSessionSnapshot, commandID string, busy barrierBusyPolicy, harness core.HarnessKind, outOfTime bool, cancelSubmitted bool) error {
	published := snapshot.Operational.Get()
	if published.Execution == core.RelayExecutionStateClosed {
		stopped := checkpointBarrierUnreachableRuntimeStopped()
		return &stopped
	}
	if busy == barrierBusyPolicyDeferQuotaMove {
		operational := *published
		operational.CheckpointBarrier = nil
		if !operational.SafeToMove(harness, core.MovePurposeQuotaRetry) {
			deferred := CheckpointDeferredHarnessBusy()
			return &deferred
		}
		if outOfTime {
			notAdmitted := checkpointBarrierUnreachableNotAdmitted(commandID)
			return &notAdmitted
		}
		return nil
	}
	activity := published.ActivityState()
	if busy == barrierBusyPolicyDeferWhileWorking && activity.IsWorking() {
		deferred := CheckpointDeferredHarnessBusy()
		return &deferred
	}
	// Close already asked to interrupt the active turn, so only a turn that
	// never settles after cancellation reaches the restart path.
	if activity.IsWorking() {
		if outOfTime && cancelSubmitted {
			timedOut := checkpointBarrierUnreachableCancelTimedOut(commandID)
			return &timedOut
		}
		return nil
	}
	if outOfTime {
		notAdmitted := checkpointBarrierUnreachableNotAdmitted(commandID)
		return &notAdmitted
	}
	return nil
}

// The ACP runtime never admitted a checkpoint barrier: it stopped first, or it
// never reached the barrier before the deadline.
//
// [`wait_for_checkpoint_barrier`] is the only producer, and the retry decision
// downcasts for this marker rather than reading the message, so rewording a
// diagnostic cannot silently disable the restart-and-retry path.
type checkpointBarrierUnreachable struct {
	value string
}

// Rust: `CheckpointBarrierUnreachable::runtime_stopped`.
func checkpointBarrierUnreachableRuntimeStopped() checkpointBarrierUnreachable {
	return checkpointBarrierUnreachable{value: "ACP runtime stopped before reaching the checkpoint barrier"}
}

// Rust: `CheckpointBarrierUnreachable::not_admitted`.
func checkpointBarrierUnreachableNotAdmitted(commandID string) checkpointBarrierUnreachable {
	return checkpointBarrierUnreachable{value: fmt.Sprintf("ACP relay did not reach checkpoint barrier %s", commandID)}
}

// Rust: `CheckpointBarrierUnreachable::cancel_timed_out`.
func checkpointBarrierUnreachableCancelTimedOut(commandID string) checkpointBarrierUnreachable {
	return checkpointBarrierUnreachable{value: fmt.Sprintf("active ACP turn did not settle after cancellation before checkpoint barrier %s", commandID)}
}

// Rust: `CheckpointBarrierUnreachable::cancel_turn_unavailable`.
func checkpointBarrierUnreachableCancelTurnUnavailable(commandID string, protocolVersion uint32) checkpointBarrierUnreachable {
	return checkpointBarrierUnreachable{value: fmt.Sprintf(
		"worker protocol %d cannot cancel the active ACP turn before checkpoint barrier %s (requires protocol %d)",
		protocolVersion, commandID, core.RelayCommandMinimumProtocol(core.RelayCommandCancelTurn{}))}
}

// Rust: `CheckpointBarrierUnreachable::cancel_turn_unreachable`.
func checkpointBarrierUnreachableCancelTurnUnreachable(commandID string) checkpointBarrierUnreachable {
	return checkpointBarrierUnreachable{value: fmt.Sprintf(
		"worker transport became unavailable while cancelling the active ACP turn before checkpoint barrier %s", commandID)}
}

// Rust: `Display::fmt`.
func (c *checkpointBarrierUnreachable) Error() string {
	return c.value
}

func checkpointBarrierNeedsWorkerRestart(errorArg error) bool {
	var unreachable *checkpointBarrierUnreachable
	return errors.As(errorArg, &unreachable)
}

// A worker that cannot decode `CancelTurn` needs to be replaced before the
// close can retry the checkpoint with cancellation available. The relay client
// refuses the command for an older worker with the same code the worker uses.
func checkpointCancelTurnNeedsWorkerRestart(errorArg error) bool {
	return errorChainAny(errorArg, func(cause error) bool {
		rejected, ok := cause.(*sessionruntime.RelayRejected)
		return ok && rejected.Err.Code == core.RelayErrorCodeIncompatibleProtocol
	})
}

// errorChainAny is anyhow's `error.chain().any(..)`: visit reports whether a
// cause matches, and every error reachable through Unwrap is a cause.
func errorChainAny(err error, visit func(error) bool) bool {
	for err != nil {
		if visit(err) {
			return true
		}
		switch wrapped := err.(type) {
		case interface{ Unwrap() error }:
			err = wrapped.Unwrap()
		case interface{ Unwrap() []error }:
			for _, inner := range wrapped.Unwrap() {
				if errorChainAny(inner, visit) {
					return true
				}
			}
			return false
		default:
			return false
		}
	}
	return false
}

// The session was working, so this checkpoint did not run. Nothing is wrong
// with the session, the target, or the last archive.
//
// A busy session is the normal state of a session someone is using, including
// one working through a turn the harness started on its own after a
// background command. Treating that as a checkpoint failure would restart the
// worker, record a failure against the session, and back the next attempt off
// for hours. Callers that can try again later defer instead; the same work is
// copied at the next idle observation.
type CheckpointDeferred struct {
	value string
}

// Rust: `CheckpointDeferred::harness_busy`.
func CheckpointDeferredHarnessBusy() CheckpointDeferred {
	return CheckpointDeferred{value: "the agent is working; try again when it is idle"}
}

// An automatic close keeps sub-agents, and the container it would
// recreate still holds one.
// Rust: `CheckpointDeferred::sub_agents_in_container`.
func CheckpointDeferredSubAgentsInContainer() CheckpointDeferred {
	return CheckpointDeferred{value: "a sub-agent still has its worker in this container; try again once it has stopped"}
}

// Rust: `CheckpointDeferred::harness_turn_during_capture`.
func checkpointDeferredHarnessTurnDuringCapture() CheckpointDeferred {
	return CheckpointDeferred{value: "the agent started a turn of its own while target state was captured, so this checkpoint was deferred"}
}

// Rust: `From::from` for `CheckpointDeferred`.
func CheckpointDeferredFromCheckpointWait(wait core.CheckpointWait) CheckpointDeferred {
	switch wait := wait.(type) {
	case core.CheckpointWaitSteeringSettling:
		return CheckpointDeferred{value: "steering delivery is still settling"}
	case core.CheckpointWaitProviderWork:
		return CheckpointDeferred{value: wait.Reason}
	case core.CheckpointWaitWorkInFlight:
		return CheckpointDeferredHarnessBusy()
	}
	panic(fmt.Sprintf("unknown checkpoint wait %T", wait))
}

// Rust: `Display::fmt`.
func (c *CheckpointDeferred) Error() string {
	return c.value
}

// Whether a failed checkpoint only means the session was busy.
//
// The marker is carried by the error, not by its text. It may be the root
// error or attached with `context`, and callers wrap checkpoint errors in
// further context. `anyhow`'s own downcast walks every context layer;
// `chain()` does not expose a context value, so it must not be used here.
func CheckpointWasDeferred(errorArg error) bool {
	var deferred *CheckpointDeferred
	return errors.As(errorArg, &deferred)
}
