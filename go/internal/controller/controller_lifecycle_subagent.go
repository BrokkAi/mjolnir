// Port of mj-controller/src/controller/lifecycle/subagent.rs.

// A child owns its conversation and worker, while its parent owns the workspace.

package controller

import (
	"context"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
)

// Persist the child's final relay events before removing its private
// worker state. No repository or native-session archive is needed: a
// closed child is not resumed independently of its parent.
func (c *Controller) SuspendSubagentControlled(ctx context.Context, admission *core.SessionAdmission, sessionID string, executor core.CommandExecutor, manager *sessionruntime.SessionManagerControl, beforeClose BeforeClose) (bool, error) {
	panic("unported: mj-controller/src/controller/lifecycle/subagent.rs Controller::suspend_subagent_controlled")
}

func (c *Controller) SuspendSubagentControlledReserved(ctx context.Context, admission *core.SessionAdmission, sessionID string, executor core.CommandExecutor, manager *sessionruntime.SessionManagerControl, beforeClose BeforeClose, heldReservation *SuspendRelayReservation) (bool, error) {
	panic("unported: mj-controller/src/controller/lifecycle/subagent.rs Controller::suspend_subagent_controlled_reserved")
}

func (c *Controller) restoreChildAfterUncommittedClose(ctx context.Context, admission *core.SessionAdmission, sessionID string, previous *core.SessionRecord, relay controllerRelayLease) error {
	panic("unported: mj-controller/src/controller/lifecycle/subagent.rs Controller::restore_child_after_uncommitted_close")
}
