// The `mj daemon-run` entry of mj-cli/src/main.rs: the persistent controller
// process the launcher starts. Rust re-exports mj_daemon::daemon's
// run_daemon_process through mj-cli's daemon module.

package cli

import (
	"context"

	"github.com/BrokkAi/mjolnir/go/internal/daemon"
)

// runDaemonRun is `mj daemon-run`: it runs the daemon until it is asked to
// stop. The launch ID names the launch that started this process, and
// logFile the controller log it writes to, so the daemon can report both in
// its launch sidecar.
func runDaemonRun(ctx context.Context, args daemonRunArgs, logFile *string) error {
	return daemon.RunDaemonProcess(ctx, args.launchID, logFile)
}
