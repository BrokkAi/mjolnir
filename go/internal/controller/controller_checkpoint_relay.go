// Port of mj-controller/src/controller/checkpoint/relay.rs.

package controller

import (
	"context"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
)

// `source_relay` is the connection a Move holds on its source. When it
// holds none yet, this leases one and keeps it for the caller.
func (c *Controller) prepareMoveSourceCheckpoint(ctx context.Context, admission *core.SessionAdmission, sessionID string, executor core.CommandExecutor, manager *sessionruntime.SessionManagerControl, operation *core.MoveOperation, sourceRelay *MoveSourceRelay) error {
	panic("unported: mj-controller/src/controller/checkpoint/relay.rs Controller::prepare_move_source_checkpoint")
}

// Start the worker again without its harness, so a checkpoint can be
// taken from the relay journal and the files on the target when the
// harness does not come back (R4-3). The same mode a Move uses to
// recover a source whose harness cannot start.
func (c *Controller) restartWorkerForCheckpointOnly(ctx context.Context, sessionID string, executor core.CommandExecutor, backend *core.TargetsTargetLocator, workerRoot string, reconnect *core.CommandSpec) (sessionruntime.StandaloneSession, error) {
	panic("unported: mj-controller/src/controller/checkpoint/relay.rs Controller::restart_worker_for_checkpoint_only")
}

func (c *Controller) restartWorkerForCheckpointOnlyWithLaunch(ctx context.Context, sessionID string, executor core.CommandExecutor, backend *core.TargetsTargetLocator, workerRoot string, reconnect *core.CommandSpec, baseLaunch *core.WorkerLaunchConfig) (sessionruntime.StandaloneSession, error) {
	panic("unported: mj-controller/src/controller/checkpoint/relay.rs Controller::restart_worker_for_checkpoint_only_with_launch")
}
