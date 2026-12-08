// Port of mj-controller/src/controller/move_session.rs: Move results, unfenced and fenced in-place reconciliation.

package controller

import (
	"context"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
)

func (c *Controller) moveKeepSelection(source *core.SessionRecord, selection *core.MoveSelection, executor core.CommandExecutor) (core.MoveKeep, error) {
	panic("unported: mj-controller/src/controller/move_session.rs Controller::move_keep_selection")
}

func (c *Controller) FinishMoveResult(operation *core.MoveOperation, result sessionruntime.Result[struct{}], executor core.CommandExecutor) (core.MoveOutcome, error) {
	panic("unported: mj-controller/src/controller/move_session.rs Controller::finish_move_result")
}

// Whether the session's worker exposes the durable sub-agent request
// queue, which every top-level session does.
func (c *Controller) SourceHasRequestQueue(id string) bool {
	panic("unported: mj-controller/src/controller/move_session.rs Controller::source_has_request_queue")
}

func (c *Controller) finishMoveResultWithSubagentRecovery(ctx context.Context, admission *core.SessionAdmission, operation *core.MoveOperation, result sessionruntime.Result[struct{}], executor core.CommandExecutor, manager *sessionruntime.SessionManagerControl) (core.MoveOutcome, error) {
	panic("unported: mj-controller/src/controller/move_session.rs Controller::finish_move_result_with_subagent_recovery")
}

// Revoke any ephemeral direct-transfer SSH credentials (`authorized_keys`
// entries and staged private-key/`known_hosts` files) still recorded on
// `operation.granted_keys`, and persist the updated key list when entries
// are cleared.
func (c *Controller) CleanupMoveGrantedKeys(operation *core.MoveOperation, executor core.CommandExecutor) {
	panic("unported: mj-controller/src/controller/move_session.rs Controller::cleanup_move_granted_keys")
}

func (c *Controller) reopenUnfencedMoveAdmission(ctx context.Context, admission *core.SessionAdmission, id string, state core.SessionState, executor core.CommandExecutor, manager *sessionruntime.SessionManagerControl) error {
	panic("unported: mj-controller/src/controller/move_session.rs Controller::reopen_unfenced_move_admission")
}

func (c *Controller) saveInPlaceMoveOutcome(operation *core.MoveOperation) error {
	panic("unported: mj-controller/src/controller/move_session.rs Controller::save_in_place_move_outcome")
}

// Release a committed in-place dispatch hold and finish the Move.
//
// At `DispatchReleased` the worker already applied the destination. A
// retry or recovery may find either side of the crash boundary: the
// release may or may not have happened. The release is idempotent against
// the store that recorded the fence. A recreated relay store proves the
// old hold is gone but may still carry this operation's hold; then it is
// released against the live store. Otherwise there is nothing to release.
func (c *Controller) finishInPlaceDispatchReleasedOnRelay(ctx context.Context, operation *core.MoveOperation, conn *sessionruntime.StandaloneSession) error {
	panic("unported: mj-controller/src/controller/move_session.rs Controller::finish_in_place_dispatch_released_on_relay")
}

func (c *Controller) ReconcileCancelledInPlaceMove(ctx context.Context, admission *core.SessionAdmission, operation *core.MoveOperation, executor core.CommandExecutor, manager *sessionruntime.SessionManagerControl, allowCheckpointOnlyReopen bool) (InPlaceMoveReconciliation, error) {
	panic("unported: mj-controller/src/controller/move_session.rs Controller::reconcile_cancelled_in_place_move")
}

// Settle one fenced in-place Move against its connected relay.
//
// The live store is authoritative. A recorded fence that names another
// store proves the hold was discarded with that store; the committed
// launch on disk then decides whether the destination was applied. A
// `FailedAfterCommit` reload settles the session on the destination and
// releases the hold unchecked. `terminal_phase` is the phase the settled
// row records (`Cancelled` for a person's cancel, `Failed` when recovery
// only needs to clear the fence).
func (c *Controller) reconcileInPlaceMoveOnRelay(ctx context.Context, operation *core.MoveOperation, conn *sessionruntime.StandaloneSession, executor core.CommandExecutor, terminalPhase core.MovePhase) (InPlaceMoveReconciliation, error) {
	panic("unported: mj-controller/src/controller/move_session.rs Controller::reconcile_in_place_move_on_relay")
}
