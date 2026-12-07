// Port of mj-daemon/src/daemon/previous_daemon.rs.

package daemon

import (
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
)

// Why the previous daemon of this instance is gone, judged from what it left
// behind. A daemon removes `daemon.json` on every exit path it controls (the
// epilogue and the shutdown watchdog), so a record that is still there once
// this daemon owns the store means the previous one did not shut down.
const hostRestarted = "the host restarted after the previous daemon was last seen"

const stoppedUncleanly = "the previous daemon stopped without a clean shutdown"

func conclusion(lastSeen *time.Time, boot *time.Time) string {
	panic("unported: mj-daemon/src/daemon/previous_daemon.rs conclusion")
}

// The host's boot time. Only Linux exposes it cheaply (`btime` in
// `/proc/stat`); elsewhere the field is left out.
func hostBootTime() (time.Time, bool) {
	panic("unported: mj-daemon/src/daemon/previous_daemon.rs host_boot_time")
}

// The daemon-kind logs in the log directory, with their parsed names. The
// file name format is owned by `mj_core::logging`.
func daemonLogs(dataDir string) []struct {
	V0 string
	V1 core.DaemonLogName
} {
	panic("unported: mj-daemon/src/daemon/previous_daemon.rs daemon_logs")
}

// When the daemon with `pid` last wrote its tracing log, which the daemon
// already keeps current: the cheapest record of when it was last alive.
func selectedLogs(dataDir string, pid uint32, name *string, claimed map[string]struct{}) []string {
	panic("unported: mj-daemon/src/daemon/previous_daemon.rs selected_logs")
}

func lastLoggedAt(paths []string) (time.Time, bool) {
	panic("unported: mj-daemon/src/daemon/previous_daemon.rs last_logged_at")
}

// Rename the previous daemon's tracing log to its crashed name so log
// retention keeps it apart from ordinary logs. An identified launch's
// archived name carries its launch ID where a PID would otherwise let a later
// launch claim it by reusing that PID. Returns the new paths.
func keepCrashedLogs(paths []string, launchID *string) []string {
	panic("unported: mj-daemon/src/daemon/previous_daemon.rs keep_crashed_logs")
}

func rfc3339(timeArg time.Time) string {
	panic("unported: mj-daemon/src/daemon/previous_daemon.rs rfc3339")
}

// Report abnormal exits and preserve their diagnostic logs. Call this only
// while holding the controller store guard, which excludes a live predecessor.
func reportUncleanPreviousDaemon(previousLaunch *core.DaemonLaunch) {
	panic("unported: mj-daemon/src/daemon/previous_daemon.rs report_unclean_previous_daemon")
}

func reportUncleanPreviousDaemonAt(dataDir string, previous sessionruntime.Result[client.DaemonMetadata], previousLaunch *core.DaemonLaunch, hostBootTime func() (time.Time, bool)) {
	panic("unported: mj-daemon/src/daemon/previous_daemon.rs report_unclean_previous_daemon_at")
}

func timestamp(timeArg *time.Time) string {
	panic("unported: mj-daemon/src/daemon/previous_daemon.rs timestamp")
}

func bootTimestamp(timeArg *time.Time) string {
	panic("unported: mj-daemon/src/daemon/previous_daemon.rs boot_timestamp")
}

func readExitRecords(dataDir string) []struct {
	V0 string
	V1 core.DaemonExitRecord
} {
	panic("unported: mj-daemon/src/daemon/previous_daemon.rs read_exit_records")
}

func reportExitRecord(dataDir string, record *core.DaemonExitRecord, previous *struct {
	V0 *client.DaemonMetadata
	V1 *time.Time
}, matchedLaunch *core.DaemonLaunch, claimed map[string]struct{}) {
	panic("unported: mj-daemon/src/daemon/previous_daemon.rs report_exit_record")
}

func removeExitRecord(path string) {
	panic("unported: mj-daemon/src/daemon/previous_daemon.rs remove_exit_record")
}
