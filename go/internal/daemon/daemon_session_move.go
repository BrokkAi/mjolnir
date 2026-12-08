// Port of mj-daemon/src/daemon/session_move.rs.

// Daemon-owned move admission, supervision, and restart reconciliation.

package daemon

import (
	"context"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
)

type sourceStopRecoveryState struct {
	operationID string
	generation  uint64
	failures    uint32
	inFlight    bool
}

// If the caller disappears while admission is pending, leave a timer owning
// the durable intent rather than leaving an in-flight marker behind.
type sourceStopAdmissionGuard struct {
	state       *RuntimeState
	sessionID   string
	operationID string
	armed       bool
}

// Rust: `Drop::drop`.
func (s *sourceStopAdmissionGuard) Drop() {
	panic("unported: mj-daemon/src/daemon/session_move.rs SourceStopAdmissionGuard::drop")
}

func unsettledSourceStop(id string, operationID string) (core.MoveOperation, bool, error) {
	panic("unported: mj-daemon/src/daemon/session_move.rs unsettled_source_stop")
}

func currentUnsettledSourceStop(id string) (core.MoveOperation, bool, error) {
	panic("unported: mj-daemon/src/daemon/session_move.rs current_unsettled_source_stop")
}

// What a daemon-side lifecycle cancel did.
type cancelLifecycleOutcome int

const (
	// A running lifecycle was asked to cancel.
	cancelLifecycleOutcomeCancelledActive cancelLifecycleOutcome = iota
	// No lifecycle ran; a dormant fenced in-place Move now recovers.
	cancelLifecycleOutcomeStartedDormantCancel
	// A dormant `DispatchReleased` Move is completing rather than cancelling.
	cancelLifecycleOutcomeCompletingDispatchReleased
	// There was nothing this daemon could cancel or recover.
	cancelLifecycleOutcomeNotRunning
)

// One fenced in-place Move's automatic recovery attempts in this daemon.
type fencedMoveRecoveryState struct {
	operationID           string
	phase                 core.MovePhase
	cancellationRequested bool
	// The fresh connection that last consumed an automatic attempt.
	lastAdmittedGeneration *uint64
	// The connection whose automatic attempt is running right now.
	inFlightGeneration *uint64
	// The newest fresh connection that arrived during the backoff.
	pendingGeneration *uint64
	// Whether a timer is waiting to retry `pending_generation` at the
	// deadline. Only one timer is armed per entry.
	wakeupArmed         bool
	consecutiveFailures uint32
	nextAllowedAt       *time.Time
}

// Rust: `FencedMoveRecoveryState::new`.
func newFencedMoveRecoveryState(operation *core.MoveOperation) fencedMoveRecoveryState {
	panic("unported: mj-daemon/src/daemon/session_move.rs FencedMoveRecoveryState::new")
}

// Clears the in-flight marker on every exit path, including a refused
// admission, so a refusal never burns the connection's automatic attempt.
type fencedMoveRecoveryInFlight struct {
	state       *RuntimeState
	sessionID   string
	operationID string
	generation  uint64
}

// Rust: `Drop::drop`.
func (f *fencedMoveRecoveryInFlight) Drop() {
	panic("unported: mj-daemon/src/daemon/session_move.rs FencedMoveRecoveryInFlight::drop")
}

type moveRecoveryOwners struct {
	moves  map[string]struct{}
	closes map[string]struct{}
}

func publicQuotaFailure(errorArg error, reference string) string {
	panic("unported: mj-daemon/src/daemon/session_move.rs public_quota_failure")
}

func validatePreparedMoveEnvironment(prepared bool, durable bool) error {
	panic("unported: mj-daemon/src/daemon/session_move.rs validate_prepared_move_environment")
}

func (r *RuntimeState) reserveContainerCapacityForMove(ctx context.Context, request *core.MoveSessionRequest) (containerCapacityLease, bool, error) {
	panic("unported: mj-daemon/src/daemon/session_move.rs RuntimeState::reserve_container_capacity_for_move")
}

func (r *RuntimeState) PrepareMoveSession(ctx context.Context, selection core.MoveSelection) (core.MovePreparation, error) {
	panic("unported: mj-daemon/src/daemon/session_move.rs RuntimeState::prepare_move_session")
}

func (r *RuntimeState) prepareMoveSessionFor(ctx context.Context, selection core.MoveSelection, quota *core.QuotaRecovery) (core.MovePreparation, error) {
	panic("unported: mj-daemon/src/daemon/session_move.rs RuntimeState::prepare_move_session_for")
}

func (r *RuntimeState) prepareQuotaMove(ctx context.Context, sessionID string, profileID string, quota *core.QuotaRecovery) (core.MoveSessionRequest, error) {
	panic("unported: mj-daemon/src/daemon/session_move.rs RuntimeState::prepare_quota_move")
}

func (r *RuntimeState) startQuotaMove(ctx context.Context, request core.MoveSessionRequest, reason string, continuation core.QuotaMoveContinuation, admission *core.UpgradeWork) (core.MoveOutcome, error) {
	panic("unported: mj-daemon/src/daemon/session_move.rs RuntimeState::start_quota_move")
}

// Reserve lifecycle ownership before a web request is acknowledged.
func (r *RuntimeState) startMoveSession(ctx context.Context, request core.MoveSessionRequest, control LifecycleControl) (startedLifecycle, error) {
	panic("unported: mj-daemon/src/daemon/session_move.rs RuntimeState::start_move_session")
}

func (r *RuntimeState) admitMoveSession(ctx context.Context, request core.MoveSessionRequest, control *LifecycleControl, quotaMove *struct {
	V0 string
	V1 core.QuotaMoveContinuation
}) (startedLifecycle, error) {
	panic("unported: mj-daemon/src/daemon/session_move.rs RuntimeState::admit_move_session")
}

func (r *RuntimeState) MoveSession(ctx context.Context, request core.MoveSessionRequest) (core.MoveOutcome, error) {
	panic("unported: mj-daemon/src/daemon/session_move.rs RuntimeState::move_session")
}

func (r *RuntimeState) recoverMoves(ctx context.Context, operations []core.MoveOperation, closeOperations map[string]struct{}, retiredSessions map[string]struct{}) (moveRecoveryOwners, error) {
	panic("unported: mj-daemon/src/daemon/session_move.rs RuntimeState::recover_moves")
}

// A settled or replaced row needs no stale recovery work.
// Rust: `RuntimeState::unchanged_move_outcome`.
func runtimeStateUnchangedMoveOutcome(sessionID string, operationID string) core.MoveOutcome {
	panic("unported: mj-daemon/src/daemon/session_move.rs RuntimeState::unchanged_move_outcome")
}

// Whether a row still names a worker-side in-place hold that only the
// Move controller can settle.
// Rust: `RuntimeState::fenced_in_place_move_needs_recovery`.
func runtimeStateFencedInPlaceMoveNeedsRecovery(operation *core.MoveOperation) bool {
	panic("unported: mj-daemon/src/daemon/session_move.rs RuntimeState::fenced_in_place_move_needs_recovery")
}

func (r *RuntimeState) armSourceStopRecovery(sessionID string, operationID string, replace bool) {
	panic("unported: mj-daemon/src/daemon/session_move.rs RuntimeState::arm_source_stop_recovery")
}

func (r *RuntimeState) recoverSourceStop(ctx context.Context, sessionID string, operationID string, force bool) (bool, error) {
	panic("unported: mj-daemon/src/daemon/session_move.rs RuntimeState::recover_source_stop")
}

func (r *RuntimeState) clearFencedMoveRecovery(sessionID string) {
	panic("unported: mj-daemon/src/daemon/session_move.rs RuntimeState::clear_fenced_move_recovery")
}

// Clear recovery state only while it still belongs to `operation_id`, so
// a stale caller never discards a newer Move's attempt or backoff.
func (r *RuntimeState) clearFencedMoveRecoveryFor(sessionID string, operationID *string) {
	panic("unported: mj-daemon/src/daemon/session_move.rs RuntimeState::clear_fenced_move_recovery_for")
}

// Record a finished automatic recovery attempt for `operation_id`.
//
// A completion can arrive after a newer Move replaced the session's row
// and installed its own attempt state. Only the Move the attempt started
// for owns that state, so a stale completion leaves the newer Move's
// entry, attempt count, and backoff untouched.
func (r *RuntimeState) finishFencedMoveRecovery(sessionID string, operationID string, completed bool, stillFenced bool) {
	panic("unported: mj-daemon/src/daemon/session_move.rs RuntimeState::finish_fenced_move_recovery")
}

// Whether a fresh connection still needs this daemon to spawn recovery.
//
// The update feed calls this synchronously before spawning work, so a
// connection that already consumed its attempt, has an attempt in flight,
// or is waiting out the backoff never schedules a task or touches SQLite.
// It records nothing; only an admitted lifecycle does.
func (r *RuntimeState) hasFencedInPlaceMove(sessionID string, connectionGeneration uint64) bool {
	panic("unported: mj-daemon/src/daemon/session_move.rs RuntimeState::has_fenced_in_place_move")
}

// Drive controller reconciliation for a fenced in-place Move no lifecycle
// owns.
//
// An automatic attempt is admitted at most once per fresh worker
// connection, and consecutive failures back off like an actor reconnect.
// The attempt is recorded only after `admit_lifecycle` accepts it, so a
// refused admission never burns the connection's attempt. `force` is a
// person's explicit dormant cancel: it skips both limits.
// Returns whether a recovery lifecycle was admitted. A `force` refusal is
// an error so the caller can report that nothing ran.
func (r *RuntimeState) maybeRecoverFencedInPlaceMove(ctx context.Context, sessionID string, connectionGeneration *uint64, force bool, expectedOperationID *string) (bool, error) {
	panic("unported: mj-daemon/src/daemon/session_move.rs RuntimeState::maybe_recover_fenced_in_place_move")
}

// Retry an automatic attempt at the end of the backoff. The timer keeps
// the newest fresh connection; if several arrive, only one timer runs and
// it uses the latest one.
func (r *RuntimeState) armFencedMoveWakeup(sessionID string, operationID string, deadline time.Time) {
	panic("unported: mj-daemon/src/daemon/session_move.rs RuntimeState::arm_fenced_move_wakeup")
}

// Retry a recovery attempt that a draining handoff refused, once the
// gate reopens admission.
//
// The refusal consumes nothing, but a quiet relay publishes no further
// view update, so the remembered connection must be retried here. The
// gate owns the only event this retry waits for.
func (r *RuntimeState) armFencedMoveAdmissionWakeup(sessionID string, operationID string, generation uint64) {
	panic("unported: mj-daemon/src/daemon/session_move.rs RuntimeState::arm_fenced_move_admission_wakeup")
}

// Cancel the running lifecycle, or, when none runs, recover a dormant
// fenced in-place Move so its controller can settle the fence.
func (r *RuntimeState) cancelLifecycleOrDormantMove(ctx context.Context, sessionID string) (cancelLifecycleOutcome, error) {
	panic("unported: mj-daemon/src/daemon/session_move.rs RuntimeState::cancel_lifecycle_or_dormant_move")
}

// Cancel only the Move that `expected_operation_id` names, leaving every
// unrelated lifecycle running.
//
// `mj move --cancel` and the dashboard's dormant-Move button use this, so
// a stale dialog or a session whose Move already ended can never cancel a
// Resume, Restart, or Suspend that took its place.
func (r *RuntimeState) cancelMoveLifecycle(ctx context.Context, sessionID string, expectedOperationID *string) (cancelLifecycleOutcome, error) {
	panic("unported: mj-daemon/src/daemon/session_move.rs RuntimeState::cancel_move_lifecycle")
}

func (r *RuntimeState) resumeMoveDestinationCleanups(ctx context.Context, immediately bool) {
	panic("unported: mj-daemon/src/daemon/session_move.rs RuntimeState::resume_move_destination_cleanups")
}

// The controller half of every Move lifecycle, started or recovered.
//
// It takes no upgrade admission of its own; the lifecycle's hold is the
// only one. That is what lets the slow path work as intended: it
// releases the lifecycle's hold around each resumable workspace copy
// (`begin_resumable_work`), so a handoff does not wait for a copy,
// the closing daemon cancels it, and the next daemon resumes the Move
// from its durable phase. An in-place Move also releases the hold while
// draining durable delegation requests before sealing the source.
//
// Controller work includes synchronous target operations, so it is built
// and awaited on a blocking-pool thread instead of an async worker.
//
// Go: the executor and the manager are passed by pointer, because the
// controller takes them as interfaces and pointers to shared state.
func (r *RuntimeState) runMoveControllerWork(ctx context.Context, sessionID string, control LifecycleControl, work func(ctx context.Context, loaded controller.Controller, executor *daemonStageReportingExecutor[core.CancellableProcessExecutor], manager *sessionruntime.SessionManagerControl) (core.MoveOutcome, error)) (core.MoveOutcome, error) {
	panic("unported: mj-daemon/src/daemon/session_move.rs RuntimeState::run_move_controller_work")
}
