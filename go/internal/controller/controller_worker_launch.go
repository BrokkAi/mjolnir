// Port of mj-controller/src/controller/worker_launch.rs.

// `Controller`'s methods for launching a worker, which read its configuration
// and records through `crate::worker_launch`.

package controller

import (
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/workerlaunch"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

// Where this session's worker lives. This is decided from the session
// record and configuration alone, so a caller can name the worker root
// before anything is installed into it.
func (c *Controller) workerPlacement(sessionID string) (core.TargetsTargetLocator, string, error) {
	panic("unported: mj-controller/src/controller/worker_launch.rs Controller::worker_placement")
}

func (c *Controller) prepareWorkerFiles(sessionID string, backend *core.TargetsTargetLocator, workerRoot string, executor core.CommandExecutor, history workerstaging.LaunchHistory) (string, bool, error) {
	panic("unported: mj-controller/src/controller/worker_launch.rs Controller::prepare_worker_files")
}

func (c *Controller) prepareWorkerFilesFor(sessionID string, backend *core.TargetsTargetLocator, workerRoot string, executor core.CommandExecutor, preparation workerstaging.WorkerFilePreparation, history workerstaging.LaunchHistory) (workerlaunch.StagedWorkerProfile, error) {
	panic("unported: mj-controller/src/controller/worker_launch.rs Controller::prepare_worker_files_for")
}

// Return the pending harness preflight so a new checkout can finish first,
// and the staged credential identities.
//
// `created_container` is what this launch's own creation command reported
// about the container, if it reported anything.
func (c *Controller) stageWorkerFilesFor(sessionID string, backend *core.TargetsTargetLocator, workerRoot string, executor core.CommandExecutor, preparation workerstaging.WorkerFilePreparation, history workerstaging.LaunchHistory, createdContainer *targets.CreationObservation) (*core.WorkerLaunchConfig, workerlaunch.StagedWorkerProfile, error) {
	panic("unported: mj-controller/src/controller/worker_launch.rs Controller::stage_worker_files_for")
}

func (c *Controller) prepareBuildCacheLinks(session *core.SessionRecord, backend *core.TargetsTargetLocator, launch *core.WorkerLaunchConfig, executor core.CommandExecutor) error {
	panic("unported: mj-controller/src/controller/worker_launch.rs Controller::prepare_build_cache_links")
}

// Replace the installed launch configuration of a session whose worker is
// not running. A session with a build cache first gets the private mbx and
// policy snapshot that configuration names, so no restart can boot with a
// `MJ_MBX_CONFIG_DIR` whose files are not there.
func (c *Controller) installLaunchConfig(sessionID string, backend *core.TargetsTargetLocator, launch *core.WorkerLaunchConfig, executor core.CommandExecutor) error {
	panic("unported: mj-controller/src/controller/worker_launch.rs Controller::install_launch_config")
}

// Probe the installed binary and the worker's recorded state after a
// session becomes unreachable. Returns `None` only when the session has
// no target to probe; a probe that fails says why.
func (c *Controller) DiagnoseWorker(sessionID string) (string, bool) {
	panic("unported: mj-controller/src/controller/worker_launch.rs Controller::diagnose_worker")
}

func (c *Controller) DiagnoseWorkerControlled(sessionID string, executor core.CommandExecutor) (string, bool) {
	panic("unported: mj-controller/src/controller/worker_launch.rs Controller::diagnose_worker_controlled")
}

// A non-destructive liveness probe plus commands that replace a confirmed
// dead session worker without touching its durable relay files. The
// session manager runs both off its async actor.
func (c *Controller) WorkerRecoveryPlan(sessionID string, operation *core.MoveOperation) (sessiontypes.WorkerRecoveryPlan, error) {
	panic("unported: mj-controller/src/controller/worker_launch.rs Controller::worker_recovery_plan")
}

func (c *Controller) currentWorkerLaunchConfig(sessionID string, backend *core.TargetsTargetLocator) (core.WorkerLaunchConfig, error) {
	panic("unported: mj-controller/src/controller/worker_launch.rs Controller::current_worker_launch_config")
}

// Where the session's project memory is synchronized, or `None` for a
// session that has none.
func (c *Controller) ProjectMemorySyncTarget(sessionID string) (sessiontypes.ProjectMemorySyncTarget, bool, error) {
	panic("unported: mj-controller/src/controller/worker_launch.rs Controller::project_memory_sync_target")
}
