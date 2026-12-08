// Port of mj-controller/src/controller/move_session.rs: Move execution.

package controller

import (
	"context"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
)

func (c *Controller) ExecuteMove(ctx context.Context, admission *core.SessionAdmission, operation *core.MoveOperation, preparation *core.MovePreparation, executor core.CommandExecutor, manager *sessionruntime.SessionManagerControl, sourceRelay MoveSourceRelay) error {
	panic("unported: mj-controller/src/controller/move_session.rs Controller::execute_move")
}
