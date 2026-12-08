// Port of mj-worker/src/worker_runtime/project_tools_windows.rs.

// Windows workers run no project tools: the launch's recipe roots are
// removed from the environment and nothing installs.

//go:build windows

package worker

import (
	"context"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// projectToolsInstall is the install a Unix worker runs after clone; it
// carries nothing here.
type projectToolsInstall struct{}

// projectToolsBackgroundInstall is the background install task; there is
// nothing to run or stop here.
type projectToolsBackgroundInstall struct{}

// projectToolsTakeRoots removes the project tools roots from environment and
// reports none.
func projectToolsTakeRoots(environment map[string]string) ([]string, bool) {
	delete(environment, core.SessionProjectToolsRoots)
	return nil, false
}

// projectToolsApplyEnvironment changes nothing.
func projectToolsApplyEnvironment(map[string]string, []string, *string) error { return nil }

// spawnProjectToolsBackgroundInstall starts nothing.
func spawnProjectToolsBackgroundInstall(projectToolsInstall, string, *RelayCell) projectToolsBackgroundInstall {
	return projectToolsBackgroundInstall{}
}

// stop has nothing to stop.
func (projectToolsBackgroundInstall) stop(context.Context) {}
