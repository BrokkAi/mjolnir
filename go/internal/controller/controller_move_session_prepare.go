// Port of mj-controller/src/controller/move_session.rs: Move preparation and acceptance.

package controller

import (
	"context"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/profilecatalog"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
)

func (c *Controller) PrepareMoveSessionControlled(ctx context.Context, catalog *profilecatalog.ProfileCatalog, selection core.MoveSelection, executor core.CommandExecutor) (core.MovePreparation, error) {
	panic("unported: mj-controller/src/controller/move_session.rs Controller::prepare_move_session_controlled")
}

// Publish acceptance only after the existing Move intent is committed.
func (c *Controller) MoveSessionManagedControlledWithAdmission(ctx context.Context, admission *core.SessionAdmission, catalog *profilecatalog.ProfileCatalog, request core.MoveSessionRequest, quotaMove *struct {
	V0 string
	V1 core.QuotaMoveContinuation
}, executor core.CommandExecutor, manager *sessionruntime.SessionManagerControl, onAccepted func()) (core.MoveOutcome, error) {
	panic("unported: mj-controller/src/controller/move_session.rs Controller::move_session_managed_controlled_with_admission")
}
