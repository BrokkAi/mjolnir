// The `mj daemon-run` entry of mj-cli/src/main.rs: the persistent controller
// process the launcher starts. Rust re-exports mj_daemon::daemon's
// run_daemon_process through mj-cli's daemon module.

package cli

import (
	"context"
	"log/slog"
	"os"
	"runtime"
	"runtime/debug"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// The 128-CPU live profile used 3.40 cores, with 35.8% GC CPU:
// lfstack.pop 10.7%, span scanning deferral 6.8%, kernel spinlocks 4.0%,
// and actual marking 3.8%. Eight threads limit this contention.
const daemonRuntimeThreads = 8

// limitDaemonRuntimeThreads caps Go's default worker count only when it starts
// above daemonRuntimeThreads, matching workerbin's startup cap while leaving
// Go's automatic CPU-limit updates enabled when already at or below the cap.
func limitDaemonRuntimeThreads() {
	if value, explicit := os.LookupEnv("GOMAXPROCS"); !explicit || strings.TrimSpace(value) == "" {
		if runtime.GOMAXPROCS(0) > daemonRuntimeThreads {
			runtime.GOMAXPROCS(daemonRuntimeThreads)
		}
	}
}

// At GOGC=100, the live daemon held 754.4 MiB in Go heap mappings for a
// 307.42 MiB live heap (zero browser SSE viewers, GOMAXPROCS=8, 1.072 avg
// cores). GOGC=30 cut peak startup VmHWM from 1,833.2 to 1,124.1 MiB but pushed
// startup CPU to 4.130 avg cores over the first 247 s, so default to 50 to trim
// heap headroom proportionally while keeping GC churn moderate and honoring any
// explicit GOGC setting.
const daemonGCPercent = 50

func limitDaemonGCPercent() {
	if value, explicit := os.LookupEnv("GOGC"); !explicit || strings.TrimSpace(value) == "" {
		debug.SetGCPercent(daemonGCPercent)
	}
}

// runDaemonRun is `mj daemon-run`: it runs the daemon until it is asked to
// stop. The launch ID names the launch that started this process, and
// logFile the controller log it writes to, so the daemon can report both in
// its launch sidecar.
func runDaemonRun(ctx context.Context, args daemonRunArgs, logFile *string, hooks DaemonHooks) error {
	limitDaemonRuntimeThreads()
	limitDaemonGCPercent()
	err := hooks.RunDaemonProcess(ctx, args.launchID, logFile)
	// A daemon has a few seconds to end, so it does not wait for a private
	// database server. The command that stops the daemon does.
	if err := store.CloseAll(false); err != nil {
		slog.Warn("could not close the store", "error", err)
	}
	return err
}
