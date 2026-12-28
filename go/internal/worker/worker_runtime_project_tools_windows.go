// Port of mj-worker/src/worker_runtime/project_tools_windows.rs and the
// `cfg(windows)` prepare_project_tools of
// mj-worker/src/worker_runtime/unix.rs.

// Windows workers run no project tools: the launch's recipe roots are
// removed from the environment and nothing installs.

//go:build windows

package worker

import (
	"context"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// projectToolsInstall is the install a Unix worker runs after clone; it
// carries nothing here.
type projectToolsInstall struct{}

// backgroundInstall is the background install task; there is nothing to run
// or stop here.
type backgroundInstall struct{}

// projectToolsTakeRoots removes the project tools roots from environment and
// reports none.
func projectToolsTakeRoots(environment map[string]string) (*[]string, error) {
	removeEnvKey(environment, core.SessionProjectToolsRoots)
	return nil, nil
}

// projectToolsApplyEnvironment changes nothing.
func projectToolsApplyEnvironment(map[string]string, []string, *string) error { return nil }

// backgroundInstallSpawn starts nothing.
func backgroundInstallSpawn(*projectToolsInstall, string, *RelayCell) *backgroundInstall {
	return &backgroundInstall{}
}

func (*backgroundInstall) progress() core.SuspendProgress { return core.SuspendProgress{} }

// stop has nothing to stop.
func (*backgroundInstall) stop(context.Context) {}

// Release has nothing to cancel.
func (*backgroundInstall) Release() {}

// prepareProjectTools reports that no project tools environment was applied.
func prepareProjectTools(context.Context, string, []string, *core.WorkerLaunchConfig, map[string]string, *async.WatchCell[preparationSnapshot], *RelayCell, harnessPreparationReads) (bool, *projectToolsInstall, error) {
	return false, nil, nil
}
