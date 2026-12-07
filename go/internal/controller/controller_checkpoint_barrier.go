// Port of mj-controller/src/controller/checkpoint/barrier.rs.

package controller

import (
	"context"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
)

type SuspendActorUnavailable struct{}

// Rust: `Display::fmt`.
func (s *SuspendActorUnavailable) Error() string {
	panic("unported: mj-controller/src/controller/checkpoint/barrier.rs SuspendActorUnavailable::fmt")
}

// An exclusive worker connection holding the suspend barrier. Dropping it
// disconnects the lease and cancels any abandoned worker barrier.
type SuspendRelayReservation struct {
	lease            controllerRelayLease
	barrierCommandID string
}

func (s *SuspendRelayReservation) ConfirmIdle(ctx context.Context) error {
	panic("unported: mj-controller/src/controller/checkpoint/barrier.rs SuspendRelayReservation::confirm_idle")
}

func (s *SuspendRelayReservation) Cancel(ctx context.Context, admission *core.SessionAdmission) error {
	panic("unported: mj-controller/src/controller/checkpoint/barrier.rs SuspendRelayReservation::cancel")
}

func ReserveSuspendIdle(ctx context.Context, admission *core.SessionAdmission, manager *sessionruntime.SessionManagerControl, sessionID string, disconnected bool) (SuspendRelayReservation, error) {
	panic("unported: mj-controller/src/controller/checkpoint/barrier.rs reserve_suspend_idle")
}

func connectCheckpointRelay(ctx context.Context, admission *core.SessionAdmission, sessionID string, manager *sessionruntime.SessionManagerControl, reconnect *core.CommandSpec, projectMemory *sessiontypes.ProjectMemorySyncTarget) (controllerRelayLease, error) {
	panic("unported: mj-controller/src/controller/checkpoint/barrier.rs connect_checkpoint_relay")
}

func adoptRestartedCheckpointRelay(ctx context.Context, admission *core.SessionAdmission, sessionID string, manager *sessionruntime.SessionManagerControl, connection sessionruntime.StandaloneSession) (controllerRelayLease, error) {
	panic("unported: mj-controller/src/controller/checkpoint/barrier.rs adopt_restarted_checkpoint_relay")
}

// What waiting for a barrier does while the session is working.
type barrierBusyPolicy int

const (
	barrierBusyPolicyDeferQuotaMove barrierBusyPolicy = iota
	// Request non-steering cancellation and wait for the turn to settle.
	// Close may interrupt work, but only an unresponsive or incompatible
	// worker needs restart recovery.
	barrierBusyPolicyInterruptWhileRunning
)

// Rust: `BarrierBusyPolicy::of`.
func barrierBusyPolicyOf(exclusivity latchExclusivity) barrierBusyPolicy {
	panic("unported: mj-controller/src/controller/checkpoint/barrier.rs BarrierBusyPolicy::of")
}

// Open the close barrier and check the same idle predicate on both sides.
func beginCloseBarrier(ctx context.Context, admission *core.SessionAdmission, relay controllerRelayLease, sessionID string, harness core.HarnessKind, exclusivity latchExclusivity, timeout time.Duration, operationID *string) (core.ManagedSessionSnapshot, string, error) {
	panic("unported: mj-controller/src/controller/checkpoint/barrier.rs begin_close_barrier")
}

func validateQuotaMoveRecovery(expected *core.QuotaRecovery, operational *core.RelayOperationalState) error {
	panic("unported: mj-controller/src/controller/checkpoint/barrier.rs validate_quota_move_recovery")
}

func quotaMoveRecovery(operational *core.RelayOperationalState) (*core.QuotaRecovery, error) {
	panic("unported: mj-controller/src/controller/checkpoint/barrier.rs quota_move_recovery")
}

func waitForCheckpointBarrier(ctx context.Context, relay *sessionruntime.StandaloneSession, sessionID string, commandID string, timeout time.Duration, busy barrierBusyPolicy, harness core.HarnessKind) (core.ManagedSessionSnapshot, error) {
	panic("unported: mj-controller/src/controller/checkpoint/barrier.rs wait_for_checkpoint_barrier")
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
	panic("unported: mj-controller/src/controller/checkpoint/barrier.rs checkpoint_barrier_wait_ended")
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
	panic("unported: mj-controller/src/controller/checkpoint/barrier.rs CheckpointBarrierUnreachable::runtime_stopped")
}

// Rust: `CheckpointBarrierUnreachable::not_admitted`.
func checkpointBarrierUnreachableNotAdmitted(commandID string) checkpointBarrierUnreachable {
	panic("unported: mj-controller/src/controller/checkpoint/barrier.rs CheckpointBarrierUnreachable::not_admitted")
}

// Rust: `CheckpointBarrierUnreachable::cancel_timed_out`.
func checkpointBarrierUnreachableCancelTimedOut(commandID string) checkpointBarrierUnreachable {
	panic("unported: mj-controller/src/controller/checkpoint/barrier.rs CheckpointBarrierUnreachable::cancel_timed_out")
}

// Rust: `CheckpointBarrierUnreachable::cancel_turn_unavailable`.
func checkpointBarrierUnreachableCancelTurnUnavailable(commandID string, protocolVersion uint32) checkpointBarrierUnreachable {
	panic("unported: mj-controller/src/controller/checkpoint/barrier.rs CheckpointBarrierUnreachable::cancel_turn_unavailable")
}

// Rust: `CheckpointBarrierUnreachable::cancel_turn_unreachable`.
func checkpointBarrierUnreachableCancelTurnUnreachable(commandID string) checkpointBarrierUnreachable {
	panic("unported: mj-controller/src/controller/checkpoint/barrier.rs CheckpointBarrierUnreachable::cancel_turn_unreachable")
}

// Rust: `Display::fmt`.
func (c *checkpointBarrierUnreachable) Error() string {
	panic("unported: mj-controller/src/controller/checkpoint/barrier.rs CheckpointBarrierUnreachable::fmt")
}

func checkpointBarrierNeedsWorkerRestart(errorArg error) bool {
	panic("unported: mj-controller/src/controller/checkpoint/barrier.rs checkpoint_barrier_needs_worker_restart")
}

// A worker that cannot decode `CancelTurn` needs to be replaced before the
// close can retry the checkpoint with cancellation available. The relay client
// refuses the command for an older worker with the same code the worker uses.
func checkpointCancelTurnNeedsWorkerRestart(errorArg error) bool {
	panic("unported: mj-controller/src/controller/checkpoint/barrier.rs checkpoint_cancel_turn_needs_worker_restart")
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
	panic("unported: mj-controller/src/controller/checkpoint/barrier.rs CheckpointDeferred::harness_busy")
}

// An automatic close keeps sub-agents, and the container it would
// recreate still holds one.
// Rust: `CheckpointDeferred::sub_agents_in_container`.
func CheckpointDeferredSubAgentsInContainer() CheckpointDeferred {
	panic("unported: mj-controller/src/controller/checkpoint/barrier.rs CheckpointDeferred::sub_agents_in_container")
}

// Rust: `CheckpointDeferred::harness_turn_during_capture`.
func checkpointDeferredHarnessTurnDuringCapture() CheckpointDeferred {
	panic("unported: mj-controller/src/controller/checkpoint/barrier.rs CheckpointDeferred::harness_turn_during_capture")
}

// Rust: `From::from` for `CheckpointDeferred`.
func CheckpointDeferredFromCheckpointWait(wait core.CheckpointWait) CheckpointDeferred {
	panic("unported: mj-controller/src/controller/checkpoint/barrier.rs CheckpointDeferred::from")
}

// Rust: `Display::fmt`.
func (c *CheckpointDeferred) Error() string {
	panic("unported: mj-controller/src/controller/checkpoint/barrier.rs CheckpointDeferred::fmt")
}

// Whether a failed checkpoint only means the session was busy.
//
// The marker is carried by the error, not by its text. It may be the root
// error or attached with `context`, and callers wrap checkpoint errors in
// further context. `anyhow`'s own downcast walks every context layer;
// `chain()` does not expose a context value, so it must not be used here.
func CheckpointWasDeferred(errorArg error) bool {
	panic("unported: mj-controller/src/controller/checkpoint/barrier.rs checkpoint_was_deferred")
}
