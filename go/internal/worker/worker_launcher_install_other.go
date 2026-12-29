//go:build !windows

package worker

import (
	"context"
	"os"
)

func removeLauncherLink(path string) error { return os.Remove(path) }

func sessionLauncherInstaller(_ context.Context, _ string, _ string, _ *gitSetup) (launcherInstaller, error) {
	return installLaunchers, nil
}
