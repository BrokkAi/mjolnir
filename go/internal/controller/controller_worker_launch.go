// Port of mj-controller/src/controller/worker_launch.rs.

// `Controller`'s methods for launching a worker, which read its configuration
// and records through `crate::worker_launch`.

package controller

import (
	"context"
	"fmt"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/workerlaunch"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

// Where this session's worker lives. This is decided from the session
// record and configuration alone, so a caller can name the worker root
// before anything is installed into it.
func (c *Controller) workerPlacement(ctx context.Context, sessionID string) (core.TargetsTargetLocator, string, error) {
	return workerlaunch.WorkerPlacement(ctx, &c.Config, &c.State, sessionID)
}

func (c *Controller) prepareWorkerFiles(ctx context.Context, sessionID string, backend *core.TargetsTargetLocator, workerRoot string, executor core.CommandExecutor, history workerstaging.LaunchHistory) (string, bool, error) {
	awsProfile, err := workerlaunch.PrepareWorkerFiles(ctx, &c.Config, &c.State, sessionID, backend, workerRoot, executor, history)
	if err != nil || awsProfile == nil {
		return "", false, err
	}
	return *awsProfile, true, nil
}

func (c *Controller) prepareWorkerFilesFor(ctx context.Context, sessionID string, backend *core.TargetsTargetLocator, workerRoot string, executor core.CommandExecutor, preparation workerstaging.WorkerFilePreparation, history workerstaging.LaunchHistory) (workerlaunch.StagedWorkerProfile, error) {
	return workerlaunch.PrepareWorkerFilesFor(ctx, &c.Config, &c.State, sessionID, backend, workerRoot, executor, preparation, history)
}

// Return the pending harness preflight so a new checkout can finish first,
// and the staged credential identities.
//
// `created_container` is what this launch's own creation command reported
// about the container, if it reported anything.
func (c *Controller) stageWorkerFilesFor(ctx context.Context, sessionID string, backend *core.TargetsTargetLocator, workerRoot string, executor core.CommandExecutor, preparation workerstaging.WorkerFilePreparation, history workerstaging.LaunchHistory, createdContainer *targets.CreationObservation) (*core.WorkerLaunchConfig, workerlaunch.StagedWorkerProfile, error) {
	return workerlaunch.StageWorkerFilesFor(ctx, &c.Config, &c.State, sessionID, backend, workerRoot, executor, preparation, history, createdContainer)
}

func (c *Controller) prepareBuildCacheLinks(session *core.SessionRecord, backend *core.TargetsTargetLocator, launch *core.WorkerLaunchConfig, executor core.CommandExecutor) error {
	return workerlaunch.PrepareBuildCacheLinks(session, backend, launch, executor)
}

// Replace the installed launch configuration of a session whose worker is
// not running. A session with a build cache first gets the private mbx and
// policy snapshot that configuration names, so no restart can boot with a
// `MJ_MBX_CONFIG_DIR` whose files are not there.
func (c *Controller) installLaunchConfig(ctx context.Context, sessionID string, backend *core.TargetsTargetLocator, launch *core.WorkerLaunchConfig, executor core.CommandExecutor) error {
	if session := c.State.Sessions.GetShared(sessionID); session != nil {
		if err := c.prepareBuildCacheLinks(session, backend, launch, executor); err != nil {
			return fmt.Errorf("stage the session's mbx before installing its launch configuration: %w", err)
		}
	}
	if err := workerstaging.ReplaceInstalledWorkerLaunchConfig(ctx, executor, backend, sessionID, launch); err != nil {
		return fmt.Errorf("install the current Mjolnir worker launch configuration: %w", err)
	}
	return nil
}

// Probe the installed binary and the worker's recorded state after a
// session becomes unreachable. Returns `None` only when the session has
// no target to probe; a probe that fails says why.
func (c *Controller) DiagnoseWorker(sessionID string) (string, bool) {
	return workerlaunch.DiagnoseWorker(&c.Config, &c.State, sessionID)
}

func (c *Controller) DiagnoseWorkerControlled(sessionID string, executor core.CommandExecutor) (string, bool) {
	return workerlaunch.DiagnoseWorkerControlled(&c.Config, &c.State, sessionID, executor)
}

// A non-destructive liveness probe plus commands that replace a confirmed
// dead session worker without touching its durable relay files. The
// session manager runs both off its async actor.
func (c *Controller) WorkerRecoveryPlan(ctx context.Context, sessionID string, operation *core.MoveOperation) (sessiontypes.WorkerRecoveryPlan, error) {
	return c.WorkerRecoveryPlanWithResolver(ctx, sessionID, operation, nil)
}

func (c *Controller) WorkerRecoveryPlanWithResolver(ctx context.Context, sessionID string, operation *core.MoveOperation, resolver *core.CodexProviderResolver) (sessiontypes.WorkerRecoveryPlan, error) {
	return workerlaunch.WorkerRecoveryPlanWithResolver(ctx, &c.Config, &c.State, sessionID, operation, resolver)
}

func (c *Controller) currentWorkerLaunchConfig(sessionID string, backend *core.TargetsTargetLocator) (core.WorkerLaunchConfig, error) {
	return workerlaunch.CurrentWorkerLaunchConfig(&c.Config, &c.State, sessionID, backend)
}

// Where the session's project memory is synchronized, or `None` for a
// session that has none.
func (c *Controller) ProjectMemorySyncTarget(sessionID string) (sessiontypes.ProjectMemorySyncTarget, bool, error) {
	target, err := workerlaunch.ProjectMemorySyncTarget(&c.Config, &c.State, sessionID)
	if err != nil || target == nil {
		return sessiontypes.ProjectMemorySyncTarget{}, false, err
	}
	return *target, true, nil
}
