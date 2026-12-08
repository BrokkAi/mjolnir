// Port of mj-controller/src/controller/move_session.rs: Move recovery and the interrupted source stop.

package controller

import (
	"context"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
)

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
	panic("unported: mj-controller/src/controller/move_session.rs Controller::retry_interrupted_in_place_move")
}

func (c *Controller) recoverMoveSourceStop(ctx context.Context, admission *core.SessionAdmission, operation *core.MoveOperation, executor core.CommandExecutor, manager *sessionruntime.SessionManagerControl) error {
	panic("unported: mj-controller/src/controller/move_session.rs Controller::recover_move_source_stop")
}

// `source_relay` is the source connection the Move confirmed against,
// held until the checkpoint that seals the source takes it over.
func (c *Controller) prepareInPlaceHandoff(ctx context.Context, id string, previousSession *core.SessionRecord, sourceBackend *core.TargetsTargetLocator, destProfile *core.HarnessProfile, includeNativePrior bool, executor core.CommandExecutor) (string, error) {
	panic("unported: mj-controller/src/controller/move_session.rs Controller::prepare_in_place_handoff")
}

func (c *Controller) finishParkedInPlaceMove(ctx context.Context, admission *core.SessionAdmission, operation *core.MoveOperation, executor core.CommandExecutor) error {
	panic("unported: mj-controller/src/controller/move_session.rs Controller::finish_parked_in_place_move")
}
