// Port of mj-daemon/src/daemon/previous_daemon.rs.

package daemon

import (
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// Why the previous daemon of this instance is gone, judged from what it left
// behind. A daemon removes `daemon.json` on every exit path it controls (the
// epilogue and the shutdown watchdog), so a record that is still there once
// this daemon owns the store means the previous one did not shut down.
const hostRestarted = "the host restarted after the previous daemon was last seen"

const stoppedUncleanly = "the previous daemon stopped without a clean shutdown"

func conclusion(lastSeen *time.Time, boot *time.Time) string {
	if lastSeen != nil && boot != nil && boot.After(*lastSeen) {
		return hostRestarted
	}
	return stoppedUncleanly
}

// The host's boot time. Only Linux exposes it cheaply (`btime` in
// `/proc/stat`); elsewhere the field is left out.
func hostBootTime() (time.Time, bool) {
	if runtime.GOOS != "linux" {
		return time.Time{}, false
	}
	stat, err := os.ReadFile("/proc/stat")
	if err != nil || !utf8.Valid(stat) {
		return time.Time{}, false
	}
	for _, line := range strings.Split(string(stat), "\n") {
		rest, found := strings.CutPrefix(strings.TrimSuffix(line, "\r"), "btime ")
		if !found {
			continue
		}
		// `u64::from_str` accepts one leading plus sign.
		seconds, err := strconv.ParseUint(strings.TrimPrefix(strings.TrimFunc(rest, unicode.IsSpace), "+"), 10, 64)
		if err != nil || seconds > 1<<62 {
			return time.Time{}, false
		}
		return time.Unix(int64(seconds), 0), true
	}
	return time.Time{}, false
}

// The daemon-kind logs in the log directory, with their parsed names. The
// file name format is owned by `mj_core::logging`.
func daemonLogs(dataDir string) []struct {
	V0 string
	V1 core.DaemonLogName
} {
	var logs []struct {
		V0 string
		V1 core.DaemonLogName
	}
	logsDir := core.DataLayoutAt(dataDir).LogsDir()
	entries, err := os.ReadDir(logsDir)
	if err != nil {
		return logs
	}
	for _, entry := range entries {
		name := entry.Name()
		if !utf8.ValidString(name) {
			continue
		}
		parsed := core.ParseDaemonLogName(name)
		if parsed == nil {
			continue
		}
		logs = append(logs, struct {
			V0 string
			V1 core.DaemonLogName
		}{filepath.Join(logsDir, name), *parsed})
	}
	return logs
}

// logName is Rust's `Option<Option<&str>>` of a log selection: a nil
// *logName searches by process id, and a non-nil one names the log, or
// names none when its name is nil.
type logName struct {
	name *string
}

// When the daemon with `pid` last wrote its tracing log, which the daemon
// already keeps current: the cheapest record of when it was last alive.
func selectedLogs(dataDir string, pid uint32, name *logName, claimed map[string]struct{}, exitedAt *time.Time) []string {
	var anchor *core.DaemonLogName
	var upper string
	if name != nil {
		if name.name == nil || filepath.Base(*name.name) != *name.name || strings.ContainsAny(*name.name, `/\`) {
			return nil
		}
		anchor = core.ParseDaemonLogName(*name.name)
		if anchor == nil || anchor.Crashed || anchor.Pid == nil || *anchor.Pid != pid {
			return nil
		}
		// The next claimed launch with this PID bounds this launch, including
		// the daemon performing recovery when the OS has reused the PID.
		for claimedName := range claimed {
			other := core.ParseDaemonLogName(claimedName)
			if other != nil && !other.Crashed && other.Pid != nil && *other.Pid == pid && other.Started > anchor.Started && (upper == "" || other.Started < upper) {
				upper = other.Started
			}
		}
	}
	var selected []string
	for _, log := range daemonLogs(dataDir) {
		path, parsed := log.V0, log.V1
		if parsed.Pid == nil || *parsed.Pid != pid || parsed.Crashed {
			continue
		}
		// The recorded name identifies this launch even if the host clock
		// moved backwards before the waiter recorded the exit.
		named := name != nil && filepath.Base(path) == *name.name
		if exitedAt != nil && !named {
			if started, err := time.Parse(core.LogTimestampFormat, parsed.Started); err == nil && started.After(*exitedAt) {
				continue
			}
		}
		if anchor != nil {
			if parsed.Started < anchor.Started || (upper != "" && parsed.Started >= upper) {
				continue
			}
			if _, found := client.NamedDaemonLog(dataDir, filepath.Base(path)); !found {
				continue
			}
		}
		if _, taken := claimed[filepath.Base(path)]; taken && !named {
			continue
		}
		selected = append(selected, path)
	}
	return selected
}

func lastLoggedAt(paths []string) (time.Time, bool) {
	var latest time.Time
	found := false
	for _, path := range paths {
		info, err := os.Stat(path)
		if err != nil {
			continue
		}
		if !found || info.ModTime().After(latest) {
			latest, found = info.ModTime(), true
		}
	}
	return latest, found
}

// Rename the previous daemon's tracing log to its crashed name so log
// retention keeps it apart from ordinary logs. An identified launch's
// archived name carries its launch ID where a PID would otherwise let a later
// launch claim it by reusing that PID. Returns the new paths.
func keepCrashedLogs(paths []string, launchID *string) []string {
	kept := []string{}
	if len(paths) > 1 {
		paths = []string{slices.Max(paths)}
	}
	for _, path := range paths {
		file := filepath.Base(path)
		if !utf8.ValidString(file) {
			continue
		}
		crashed, ok := core.CrashedDaemonLogName(file, launchID)
		if !ok {
			continue
		}
		destination := filepath.Join(filepath.Dir(path), crashed)
		if err := os.Rename(path, destination); err != nil {
			slog.Warn("could not keep the crashed daemon's log under its crashed name", "log", path, "error", err)
			continue
		}
		kept = append(kept, destination)
	}
	return kept
}

func rfc3339(timeArg time.Time) string {
	return timeArg.UTC().Format("2006-01-02T15:04:05Z")
}

// Report abnormal exits and preserve their diagnostic logs. Call this only
// while holding the controller store guard, which excludes a live predecessor.
func reportUncleanPreviousDaemon(previousLaunch *core.DaemonLaunch, currentLog *string) {
	metadata, err := client.ReadMetadataAny()
	reportUncleanPreviousDaemonAt(
		core.CurrentDataLayout().Root(),
		async.Result[client.DaemonMetadata]{Value: metadata, Err: err},
		previousLaunch,
		hostBootTime,
		currentLog,
	)
}

func reportUncleanPreviousDaemonAt(dataDir string, previous async.Result[client.DaemonMetadata], previousLaunch *core.DaemonLaunch, hostBootTime func() (time.Time, bool), currentLog *string) {
	exits := readExitRecords(dataDir)
	claimed := map[string]struct{}{}
	if currentLog != nil {
		claimed[*currentLog] = struct{}{}
	}
	for _, exit := range exits {
		if exit.V1.LogFile != nil {
			claimed[*exit.V1.LogFile] = struct{}{}
		}
	}
	if previousLaunch != nil && previousLaunch.LogFile != nil {
		claimed[*previousLaunch.LogFile] = struct{}{}
	}
	switch {
	case previous.Err == nil && previous.Value.Pid > 0:
		metadata := previous.Value
		var boot *time.Time
		if at, ok := hostBootTime(); ok {
			boot = &at
		}
		var previousID *string
		if previousLaunch != nil && previousLaunch.Pid == metadata.Pid {
			previousID = &previousLaunch.LaunchID
		}
		index := slices.IndexFunc(exits, func(exit struct {
			V0 string
			V1 core.DaemonExitRecord
		}) bool {
			record := &exit.V1
			switch {
			case previousID != nil && record.LaunchID != nil:
				return *previousID == *record.LaunchID
			case previousID == nil && record.LaunchID == nil:
				return record.Pid == metadata.Pid
			default:
				return false
			}
		})
		if index >= 0 {
			exit := exits[index]
			exits = slices.Delete(exits, index, index+1)
			var matchedLaunch *core.DaemonLaunch
			if previousLaunch != nil && exit.V1.LaunchID != nil && previousLaunch.LaunchID == *exit.V1.LaunchID {
				matchedLaunch = previousLaunch
			}
			reportExitRecord(dataDir, &exit.V1, &struct {
				V0 *client.DaemonMetadata
				V1 *time.Time
			}{&metadata, boot}, matchedLaunch, claimed)
			removeExitRecord(exit.V0)
		} else {
			var name *logName
			if previousLaunch != nil && previousLaunch.Pid == metadata.Pid && previousLaunch.LogFile != nil {
				name = &logName{name: previousLaunch.LogFile}
			}
			paths := selectedLogs(dataDir, metadata.Pid, name, claimed, nil)
			var lastSeen *time.Time
			if at, ok := lastLoggedAt(paths); ok {
				lastSeen = &at
			}
			keptLogs := keepCrashedLogs(paths, previousID)
			attrs := []any{"previous_pid", metadata.Pid}
			if previousID != nil {
				attrs = append(attrs, "launch_id", *previousID)
			}
			attrs = append(attrs,
				"previous_started_at", metadata.StartedAt,
				"last_seen", timestamp(lastSeen),
				"host_boot", bootTimestamp(boot),
				"kept_logs", keptLogs,
			)
			slog.Warn("previous daemon did not shut down cleanly", append(attrs, "reason", conclusion(lastSeen, boot))...)
		}
	case previous.Err != nil:
		if _, stopped := client.DaemonNotRunningOf(previous.Err); !stopped {
			slog.Warn("the previous daemon left a daemon.json that could not be read; it did not shut down cleanly",
				"error", errorChainText(previous.Err))
		}
	}
	// A host-side container record has PID 0. It does not identify
	// a process in this namespace.

	for _, exit := range exits {
		var matchedLaunch *core.DaemonLaunch
		if previousLaunch != nil && exit.V1.LaunchID != nil && previousLaunch.LaunchID == *exit.V1.LaunchID {
			matchedLaunch = previousLaunch
		}
		reportExitRecord(dataDir, &exit.V1, nil, matchedLaunch, claimed)
		removeExitRecord(exit.V0)
	}
}

func timestamp(timeArg *time.Time) string {
	if timeArg == nil {
		return "unknown"
	}
	return rfc3339(*timeArg)
}

func bootTimestamp(timeArg *time.Time) string {
	if timeArg == nil {
		return "not available"
	}
	return rfc3339(*timeArg)
}

func readExitRecords(dataDir string) []struct {
	V0 string
	V1 core.DaemonExitRecord
} {
	directory := core.DaemonExitsDir(dataDir)
	entries, err := os.ReadDir(directory)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		slog.Warn("could not list daemon exit records", "directory", directory, "error", err)
		return nil
	}
	var paths []string
	for _, entry := range entries {
		path := filepath.Join(directory, entry.Name())
		if filepath.Ext(path) != ".json" || strings.HasPrefix(entry.Name(), ".") {
			continue
		}
		info, err := os.Lstat(path)
		switch {
		case err == nil && info.Mode().IsRegular():
			paths = append(paths, path)
		case err == nil:
		case errors.Is(err, fs.ErrNotExist):
		default:
			slog.Warn("could not inspect daemon exit record", "path", path, "error", err)
		}
	}
	slices.Sort(paths)
	var records []struct {
		V0 string
		V1 core.DaemonExitRecord
	}
	for _, path := range paths {
		record, err := core.ReadDaemonExitRecord(path)
		if err != nil {
			slog.Warn("could not read daemon exit record", "path", path, "error", errorChainText(err))
			removeExitRecord(path)
			continue
		}
		records = append(records, struct {
			V0 string
			V1 core.DaemonExitRecord
		}{path, record})
	}
	return records
}

func reportExitRecord(dataDir string, record *core.DaemonExitRecord, previous *struct {
	V0 *client.DaemonMetadata
	V1 *time.Time
}, matchedLaunch *core.DaemonLaunch, claimed map[string]struct{}) {
	previousPid := record.Pid
	if previous != nil {
		previousPid = previous.V0.Pid
	}
	var name *logName
	switch {
	case record.LogFile != nil:
		name = &logName{name: record.LogFile}
	case record.LaunchID != nil:
		name = &logName{}
		if matchedLaunch != nil {
			name.name = matchedLaunch.LogFile
		}
	}
	var exitedAt *time.Time
	if parsed, err := time.Parse(time.RFC3339Nano, record.ExitedAt); err == nil {
		// Waiter exit timestamps have second precision. Keep the whole second.
		if parsed.Format(time.RFC3339) == record.ExitedAt {
			parsed = parsed.Add(time.Second - time.Nanosecond)
		}
		exitedAt = &parsed
	}
	paths := selectedLogs(dataDir, previousPid, name, claimed, exitedAt)
	var lastSeen *time.Time
	if at, ok := lastLoggedAt(paths); ok {
		lastSeen = &at
	}
	keptLogs := keepCrashedLogs(paths, record.LaunchID)
	attrs := []any{"previous_pid", previousPid}
	if record.LaunchID != nil {
		attrs = append(attrs, "launch_id", *record.LaunchID)
	}
	if previous != nil {
		attrs = append(attrs, "previous_started_at", previous.V0.StartedAt)
	}
	attrs = append(attrs, "exited_at", record.ExitedAt)
	if record.ExitCode != nil {
		attrs = append(attrs, "exit_code", *record.ExitCode)
	}
	if record.Signal != nil {
		attrs = append(attrs, "signal", *record.Signal)
	}
	if record.SignalName != nil {
		attrs = append(attrs, "signal_name", *record.SignalName)
	}
	if record.CoreDumped != nil {
		attrs = append(attrs, "core_dumped", *record.CoreDumped)
	}
	attrs = append(attrs, "last_seen", timestamp(lastSeen))
	if previous != nil {
		attrs = append(attrs, "host_boot", bootTimestamp(previous.V1))
	}
	attrs = append(attrs, "kept_logs", keptLogs)
	slog.Warn("previous daemon exited unexpectedly", append(attrs, "reason", core.FormatExitReason(record))...)
}

func removeExitRecord(path string) {
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		slog.Warn("could not remove daemon exit record", "path", path, "error", err)
	}
}
