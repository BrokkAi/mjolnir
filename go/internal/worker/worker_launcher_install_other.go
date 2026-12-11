//go:build !windows

package worker

import "context"

func sessionLauncherInstaller(_ context.Context, _ string, _ string, _ *gitSetup) (launcherInstaller, error) {
	return installLaunchers, nil
}
