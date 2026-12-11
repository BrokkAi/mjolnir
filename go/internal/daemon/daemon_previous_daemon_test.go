// Port of the inline test module of mj-daemon/src/daemon/previous_daemon.rs.

package daemon

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// previousDaemonMetadata is the tests' `previous`: the published endpoint of
// a previous daemon.
func previousDaemonMetadata(pid uint32) client.DaemonMetadata {
	return client.DaemonMetadata{
		Pid:             pid,
		ProtocolVersion: client.ProtocolVersion,
		Address:         netip.MustParseAddrPort("127.0.0.1:1"),
		Token:           "fixture",
		StartedAt:       "2026-11-06T16:35:01Z",
		BuildVersion:    "fixture",
		InstanceID:      "",
		Placement:       client.DaemonPlacement{Kind: client.DaemonPlacementKindHost},
	}
}

func previousDaemonMetadataOf(pid uint32) async.Result[client.DaemonMetadata] {
	return async.Result[client.DaemonMetadata]{Value: previousDaemonMetadata(pid)}
}

func previousDaemonAbsent(dataDir string) async.Result[client.DaemonMetadata] {
	return async.Result[client.DaemonMetadata]{
		Err: client.DaemonNotRunning{MetadataPath: filepath.Join(dataDir, "daemon.json")},
	}
}

// lockedBuffer is a log destination the logger and the test share.
type lockedBuffer struct {
	mu   sync.Mutex
	text bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.text.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.text.String()
}

// previousDaemonWarnings runs report with the default logger writing to a
// buffer, without timestamps, and returns what it logged. slog's text
// handler spells a field `name=value` and quotes only values that need it,
// where tracing's formatter also quotes the strings it records as Debug.
func previousDaemonWarnings(t *testing.T, report func()) string {
	t.Helper()
	var trace lockedBuffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&trace, &slog.HandlerOptions{
		Level: slog.LevelInfo,
		ReplaceAttr: func(groups []string, attr slog.Attr) slog.Attr {
			if len(groups) == 0 && attr.Key == slog.TimeKey {
				return slog.Attr{}
			}
			return attr
		},
	})))
	defer slog.SetDefault(previous)
	report()
	return trace.String()
}

func previousDaemonReport(t *testing.T, dataDir string, metadata async.Result[client.DaemonMetadata], boot *time.Time) string {
	t.Helper()
	return previousDaemonWarnings(t, func() {
		reportUncleanPreviousDaemonAt(dataDir, metadata, nil, func() (time.Time, bool) {
			if boot == nil {
				return time.Time{}, false
			}
			return *boot, true
		}, nil)
	})
}

func previousDaemonLog(t *testing.T, dataDir string, pid uint32) string {
	t.Helper()
	logs := filepath.Join(dataDir, "logs")
	if err := os.MkdirAll(logs, 0o777); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(logs, fmt.Sprintf("mj-daemon-20261106T163501.626Z-%d.log", pid))
	if err := os.WriteFile(path, []byte("log"), 0o666); err != nil {
		t.Fatal(err)
	}
	return path
}

func previousDaemonExitRecord(t *testing.T, dataDir string, pid uint32) string {
	t.Helper()
	waiter := pid - 1
	signal := int32(9)
	signalName := "SIGKILL"
	coreDumped := false
	path, err := core.WriteDaemonExitRecord(core.DaemonExitsDir(dataDir), &core.DaemonExitRecord{
		Schema:     core.DaemonExitSchema,
		Pid:        pid,
		WaiterPid:  &waiter,
		LaunchID:   nil,
		LogFile:    nil,
		ExitedAt:   "2026-11-06T16:35:02Z",
		ExitCode:   nil,
		Signal:     &signal,
		SignalName: &signalName,
		CoreDumped: &coreDumped,
	})
	if err != nil {
		t.Fatal(err)
	}
	return path
}

func previousDaemonSetModified(t *testing.T, path string, seconds int64) {
	t.Helper()
	modified := time.Unix(seconds, 0)
	if err := os.Chtimes(path, modified, modified); err != nil {
		t.Fatal(err)
	}
}

func previousDaemonIsFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}

func previousDaemonExists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// withExtension is Rust's `Path::with_extension` for a `.log` file.
func previousDaemonWithExtension(path, extension string) string {
	return strings.TrimSuffix(path, filepath.Ext(path)) + "." + extension
}

func previousDaemonCrashedLogName(t *testing.T, name string, launchID *string) string {
	t.Helper()
	crashed, ok := core.CrashedDaemonLogName(name, launchID)
	if !ok {
		t.Fatalf("%s has no crashed name", name)
	}
	return crashed
}

func TestLegacyExitWithNamedLogPreservesOnlyItsOwnLog(t *testing.T) {
	root := t.TempDir()
	logs := filepath.Join(root, "logs")
	if err := os.Mkdir(logs, 0o777); err != nil {
		t.Fatal(err)
	}
	actual := filepath.Join(logs, "mj-daemon-20261106T163501.626Z-42.log")
	other := filepath.Join(logs, "mj-daemon-20261106T163502.626Z-43.log")
	for path, seconds := range map[string]int64{actual: 1_000, other: 2_000} {
		if err := os.WriteFile(path, nil, 0o666); err != nil {
			t.Fatal(err)
		}
		previousDaemonSetModified(t, path, seconds)
	}
	waiter := uint32(41)
	exitCode := int32(1)
	logFile := filepath.Base(actual)
	record := core.DaemonExitRecord{
		Schema:    core.DaemonExitSchema,
		Pid:       42,
		WaiterPid: &waiter,
		LogFile:   &logFile,
		ExitedAt:  "",
		ExitCode:  &exitCode,
	}
	if _, err := core.WriteDaemonExitRecord(core.DaemonExitsDir(root), &record); err != nil {
		t.Fatal(err)
	}
	warnings := previousDaemonReport(t, root, previousDaemonAbsent(root), nil)
	if !strings.Contains(warnings, "1970-01-01T00:16:40Z") {
		t.Fatalf("%s", warnings)
	}
	if !strings.Contains(warnings, "163501.626Z") {
		t.Fatalf("%s", warnings)
	}
	if strings.Contains(warnings, "163502.626Z") {
		t.Fatalf("%s", warnings)
	}
	if !previousDaemonIsFile(previousDaemonWithExtension(actual, "crashed.log")) {
		t.Fatal("the named log was not kept under its crashed name")
	}
	if !previousDaemonIsFile(other) {
		t.Fatal("the other log was touched")
	}
}

func TestCrashRecoverySelectsLaunchSegments(t *testing.T) {
	if isolateRuntimeFeedTest(t, daemonTestsModule) {
		return
	}
	const launch = "mj-daemon-20010102T163501.626Z-999999998"
	cases := []struct {
		name   string
		files  map[string]int64
		anchor string
		want   string
		latest int64
	}{
		{"clock moves backwards", map[string]int64{launch + ".log": 3000, launch + ".1.log": 4000, launch + ".2.log": 1000}, launch + ".log", launch + ".2.log", 1000},
		{"pid reused", map[string]int64{launch + ".log": 1000, launch + ".2.log": 2000, "mj-daemon-20010103T000000.000Z-999999998.log": 3000}, launch + ".log", launch + ".2.log", 2000},
		{"numeric segments", map[string]int64{launch + ".log": 1000, launch + ".2.log": 2000, launch + ".10.log": 3000}, launch + ".log", launch + ".10.log", 3000},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			logs := filepath.Join(root, "logs")
			if err := os.Mkdir(logs, 0o700); err != nil {
				t.Fatal(err)
			}
			for name, modified := range tc.files {
				path := filepath.Join(logs, name)
				if err := os.WriteFile(path, []byte("log"), 0o600); err != nil {
					t.Fatal(err)
				}
				previousDaemonSetModified(t, path, modified)
			}
			if tc.name == "clock moves backwards" {
				for i := 1; i <= 12; i++ {
					path := filepath.Join(logs, fmt.Sprintf("mj-daemon-200001%02dT000000.000Z-999999999.log", i))
					if err := os.WriteFile(path, nil, 0o600); err != nil {
						t.Fatal(err)
					}
					previousDaemonSetModified(t, path, 2000)
				}
				t.Setenv("MJ_DATA_DIR", root)
				body, err := json.Marshal(core.DaemonLaunch{Pid: 999999998, LaunchID: strings.Repeat("a", 64), LogFile: &tc.anchor})
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(core.DataLayoutAt(root).DaemonLaunchSidecar(), body, 0o600); err != nil {
					t.Fatal(err)
				}
				previous := slog.Default()
				guard, err := client.StartControllerLog("test", client.ProcessKindDaemon)
				if err != nil {
					t.Fatal(err)
				}
				guard.Close()
				slog.SetDefault(previous)
				// The log worker keeps the file open until the process exits,
				// and Windows will not remove the directory around it.
				if err := guard.CloseFileForTest(); err != nil {
					t.Fatal(err)
				}
			}
			paths := selectedLogs(root, 999999998, &logName{name: &tc.anchor}, nil)
			if last, ok := lastLoggedAt(client.LatestDaemonLog(paths)); !ok || !last.Equal(time.Unix(tc.latest, 0)) {
				t.Fatalf("last seen = %v, %t", last, ok)
			}
			id := strings.Repeat("a", 64)
			kept := keepCrashedLogs(client.LatestDaemonLog(paths), &id)
			want := filepath.Join(logs, previousDaemonCrashedLogName(t, tc.want, &id))
			if len(kept) != 1 || kept[0] != want {
				t.Fatalf("kept = %v, want %s", kept, want)
			}
			for name := range tc.files {
				if name != tc.want && !previousDaemonIsFile(filepath.Join(logs, name)) {
					t.Fatalf("unexpectedly removed %s", name)
				}
			}
		})
	}
	for _, hasExit := range []bool{false, true} {
		t.Run(fmt.Sprintf("selected segment last seen exit=%t", hasExit), func(t *testing.T) {
			root := t.TempDir()
			logs := filepath.Join(root, "logs")
			if err := os.Mkdir(logs, 0o700); err != nil {
				t.Fatal(err)
			}
			base := "mj-daemon-20010102T163501.626Z-42"
			for name, modified := range map[string]int64{base + ".log": 4000, base + ".2.log": 1000} {
				path := filepath.Join(logs, name)
				if err := os.WriteFile(path, nil, 0o600); err != nil {
					t.Fatal(err)
				}
				previousDaemonSetModified(t, path, modified)
			}
			id, name := strings.Repeat("c", 64), base+".log"
			launch := core.DaemonLaunch{Pid: 42, LaunchID: id, LogFile: &name}
			warnings := previousDaemonWarnings(t, func() {
				if hasExit {
					record := core.DaemonExitRecord{Pid: 42, LaunchID: &id, LogFile: &name}
					reportExitRecord(root, &record, nil, nil, nil)
				} else {
					reportUncleanPreviousDaemonAt(root, previousDaemonMetadataOf(42), &launch, func() (time.Time, bool) { return time.Time{}, false }, nil)
				}
			})
			if !strings.Contains(warnings, "last_seen=1970-01-01T00:16:40Z") {
				t.Fatalf("warnings = %s", warnings)
			}
			if _, ok := lastLoggedAt(filepath.Join(logs, base+".2.log")); ok {
				t.Fatal("missing selected segment has a last-seen time")
			}
			if _, ok := lastLoggedAt(""); ok {
				t.Fatal("empty selection has a last-seen time")
			}
		})
	}

	for _, hasExit := range []bool{false, true} {
		t.Run(fmt.Sprintf("legacy clock rollback exit=%t", hasExit), func(t *testing.T) {
			root := t.TempDir()
			logs := filepath.Join(root, "logs")
			if err := os.Mkdir(logs, 0o700); err != nil {
				t.Fatal(err)
			}
			// The earlier launch has the lexically later name after clock rollback.
			old := "mj-daemon-20261201T000000.000Z-42.log"
			newer := "mj-daemon-20251101T000000.000Z-42.log"
			for name, modified := range map[string]int64{old: 1000, newer: 4000} {
				path := filepath.Join(logs, name)
				if err := os.WriteFile(path, nil, 0o600); err != nil {
					t.Fatal(err)
				}
				previousDaemonSetModified(t, path, modified)
			}
			warnings := previousDaemonWarnings(t, func() {
				if hasExit {
					reportExitRecord(root, &core.DaemonExitRecord{Pid: 42}, nil, nil, nil)
				} else {
					reportUncleanPreviousDaemonAt(root, previousDaemonMetadataOf(42), nil, func() (time.Time, bool) { return time.Time{}, false }, nil)
				}
			})
			if !strings.Contains(warnings, "last_seen=1970-01-01T01:06:40Z") {
				t.Fatalf("warnings = %s", warnings)
			}
			for _, name := range []string{old, newer} {
				archived := previousDaemonCrashedLogName(t, name, nil)
				if !previousDaemonIsFile(filepath.Join(logs, archived)) {
					t.Fatalf("missing %s", archived)
				}
			}
		})
	}

	for _, legacyFirst := range []bool{true, false} {
		t.Run(fmt.Sprintf("legacy first=%t", legacyFirst), func(t *testing.T) {
			root := t.TempDir()
			logs := filepath.Join(root, "logs")
			if err := os.Mkdir(logs, 0o700); err != nil {
				t.Fatal(err)
			}
			old := "mj-daemon-20250101T000000.000Z-42.log"
			newer := "mj-daemon-20260101T000000.000Z-42.log"
			segment := "mj-daemon-20260101T000000.000Z-42.1.log"
			for _, name := range []string{old, newer, segment} {
				if err := os.WriteFile(filepath.Join(logs, name), nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			id := strings.Repeat("b", 64)
			identified := core.DaemonExitRecord{Pid: 42, LaunchID: &id, LogFile: &newer}
			legacy := core.DaemonExitRecord{Pid: 42}
			claimed := map[logLaunchKey]struct{}{}
			claimLogLaunch(claimed, &newer)
			previousDaemonWarnings(t, func() {
				if legacyFirst {
					reportExitRecord(root, &legacy, nil, nil, claimed)
					reportExitRecord(root, &identified, nil, nil, claimed)
				} else {
					reportExitRecord(root, &identified, nil, nil, claimed)
					reportExitRecord(root, &legacy, nil, nil, claimed)
				}
			})
			if !previousDaemonIsFile(filepath.Join(logs, previousDaemonCrashedLogName(t, segment, &id))) {
				t.Fatal("identified segment was not archived")
			}
			if !previousDaemonIsFile(filepath.Join(logs, previousDaemonCrashedLogName(t, old, nil))) {
				t.Fatal("legacy launch was not archived")
			}
			if !previousDaemonIsFile(filepath.Join(logs, newer)) {
				t.Fatal("legacy record took the identified launch's sibling")
			}
		})
	}
}

func TestPreviousDaemonExitRecordAndMetadataAreReportedTogether(t *testing.T) {
	dataDir := t.TempDir()
	pid := uint32(42)
	log := previousDaemonLog(t, dataDir, pid)
	exit := previousDaemonExitRecord(t, dataDir, pid)
	boot := time.Unix(1_300, 0)

	warnings := previousDaemonReport(t, dataDir, previousDaemonMetadataOf(pid), &boot)
	if count := len(strings.Split(strings.TrimSuffix(warnings, "\n"), "\n")); count != 1 {
		t.Fatalf("%d lines: %s", count, warnings)
	}
	for _, field := range []string{
		"WARN",
		"terminated by signal SIGKILL (9)",
		"previous_pid=42",
		"previous_started_at=2026-11-06T16:35:01Z",
		"exited_at=2026-11-06T16:35:02Z",
		"signal=9",
		"signal_name=SIGKILL",
		"core_dumped=false",
		"last_seen=",
		"host_boot=1970-01-01T00:21:40Z",
		"kept_logs=",
	} {
		if !strings.Contains(warnings, field) {
			t.Fatalf("missing %s: %s", field, warnings)
		}
	}
	if previousDaemonExists(log) {
		t.Fatal("the log was left in place")
	}
	if !previousDaemonExists(previousDaemonWithExtension(log, "crashed.log")) {
		t.Fatal("the log was not kept under its crashed name")
	}
	if previousDaemonExists(exit) {
		t.Fatal("the exit record was left in place")
	}
	// This daemon publishes and later removes its own metadata.
	if again := previousDaemonReport(t, dataDir, previousDaemonAbsent(dataDir), &boot); again != "" {
		t.Fatalf("a second report was not empty: %s", again)
	}
}

func TestPreviousDaemonMatchesItsLaunchAndReportsOtherLaunchesSeparately(t *testing.T) {
	dataDir := t.TempDir()
	own := strings.Repeat("a", 64)
	other := strings.Repeat("b", 64)
	previousLaunch := core.DaemonLaunch{Pid: 42, LaunchID: own, LogFile: nil}
	// A legacy record may reuse this daemon's PID.
	previousDaemonExitRecord(t, dataDir, 42)
	// The waiter may have reaped a scope launcher with a different PID.
	for _, entry := range []struct {
		pid uint32
		id  string
	}{{41, own}, {42, other}} {
		launchID := entry.id
		exitCode := int32(1)
		if _, err := core.WriteDaemonExitRecord(core.DaemonExitsDir(dataDir), &core.DaemonExitRecord{
			Schema:   core.DaemonExitSchema,
			Pid:      entry.pid,
			LaunchID: &launchID,
			ExitedAt: "2026-11-06T16:35:02Z",
			ExitCode: &exitCode,
		}); err != nil {
			t.Fatal(err)
		}
	}
	warnings := previousDaemonWarnings(t, func() {
		reportUncleanPreviousDaemonAt(dataDir, previousDaemonMetadataOf(42), &previousLaunch, func() (time.Time, bool) { return time.Time{}, false }, nil)
	})
	lines := strings.Split(strings.TrimSuffix(warnings, "\n"), "\n")
	find := func(contains string) string {
		for _, line := range lines {
			if strings.Contains(line, contains) {
				return line
			}
		}
		t.Fatalf("no line contains %s: %s", contains, warnings)
		return ""
	}
	ownLine := find(own)
	otherLine := find(other)
	if !strings.Contains(ownLine, "previous_started_at=2026-11-06T16:35:01Z") {
		t.Fatalf("%s", warnings)
	}
	if strings.Contains(otherLine, "previous_started_at") {
		t.Fatalf("%s", warnings)
	}
	if len(lines) != 3 {
		t.Fatalf("%d lines: %s", len(lines), warnings)
	}
	legacyLine := find("signal=9")
	if strings.Contains(legacyLine, "previous_started_at") {
		t.Fatalf("%s", warnings)
	}
}

func TestPreviousDaemonExitRecordsSurviveAbsentContainerOrUnreadableMetadata(t *testing.T) {
	dataDir := t.TempDir()
	for _, entry := range []struct {
		pid      uint32
		metadata async.Result[client.DaemonMetadata]
	}{
		{42, previousDaemonAbsent(dataDir)},
		{43, previousDaemonMetadataOf(0)},
		{44, async.Result[client.DaemonMetadata]{Err: errors.New("invalid metadata fixture")}},
	} {
		pid := entry.pid
		log := previousDaemonLog(t, dataDir, pid)
		exit := previousDaemonExitRecord(t, dataDir, pid)
		warnings := previousDaemonReport(t, dataDir, entry.metadata, nil)
		if !strings.Contains(warnings, "WARN") {
			t.Fatalf("%s", warnings)
		}
		if !strings.Contains(warnings, fmt.Sprintf("previous_pid=%d", pid)) {
			t.Fatalf("%s", warnings)
		}
		if !strings.Contains(warnings, "terminated by signal SIGKILL (9)") {
			t.Fatalf("%s", warnings)
		}
		if !strings.Contains(warnings, "signal=9") {
			t.Fatalf("%s", warnings)
		}
		if strings.Contains(warnings, "previous_started_at") {
			t.Fatalf("%s", warnings)
		}
		if previousDaemonExists(log) {
			t.Fatal("the log was left in place")
		}
		if !previousDaemonExists(previousDaemonWithExtension(log, "crashed.log")) {
			t.Fatal("the log was not kept under its crashed name")
		}
		if previousDaemonExists(exit) {
			t.Fatal("the exit record was left in place")
		}
	}
	if again := previousDaemonReport(t, dataDir, previousDaemonAbsent(dataDir), nil); again != "" {
		t.Fatalf("a second report was not empty: %s", again)
	}
}

func TestPreviousDaemonWithoutExitRecordStillInfersAHostRestart(t *testing.T) {
	dataDir := t.TempDir()
	pid := uint32(42)
	log := previousDaemonLog(t, dataDir, pid)
	info, err := os.Stat(log)
	if err != nil {
		t.Fatal(err)
	}
	boot := info.ModTime().Add(60 * time.Second)

	warnings := previousDaemonReport(t, dataDir, previousDaemonMetadataOf(pid), &boot)
	if !strings.Contains(warnings, hostRestarted) {
		t.Fatalf("%s", warnings)
	}
	if !previousDaemonExists(previousDaemonWithExtension(log, "crashed.log")) {
		t.Fatal("the log was not kept under its crashed name")
	}
}

func TestPreviousDaemonDiscardsCorruptExitRecordsButIgnoresTemporaryFiles(t *testing.T) {
	dataDir := t.TempDir()
	exitDir := core.DaemonExitsDir(dataDir)
	if err := os.Mkdir(exitDir, 0o777); err != nil {
		t.Fatal(err)
	}
	corrupt := filepath.Join(exitDir, "42.json")
	temporary := filepath.Join(exitDir, ".tmp.json")
	subdirectory := filepath.Join(exitDir, "43.json")
	if err := os.WriteFile(corrupt, []byte("incomplete"), 0o666); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(temporary, []byte("incomplete"), 0o666); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(subdirectory, 0o777); err != nil {
		t.Fatal(err)
	}

	warnings := previousDaemonReport(t, dataDir, previousDaemonAbsent(dataDir), nil)
	if count := len(strings.Split(strings.TrimSuffix(warnings, "\n"), "\n")); count != 1 {
		t.Fatalf("%d lines: %s", count, warnings)
	}
	if !strings.Contains(warnings, "could not read daemon exit record") {
		t.Fatalf("%s", warnings)
	}
	if !strings.Contains(warnings, "42.json") {
		t.Fatalf("%s", warnings)
	}
	if previousDaemonExists(corrupt) {
		t.Fatal("the corrupt record was left in place")
	}
	if !previousDaemonIsFile(temporary) {
		t.Fatal("the temporary file was removed")
	}
	if info, err := os.Stat(subdirectory); err != nil || !info.IsDir() {
		t.Fatal("the directory was removed")
	}
	if again := previousDaemonReport(t, dataDir, previousDaemonAbsent(dataDir), nil); again != "" {
		t.Fatalf("a second report was not empty: %s", again)
	}
}

func TestThePreviousDaemonKeepsItsLogUnderACrashedName(t *testing.T) {
	dataDir := t.TempDir()
	logs := filepath.Join(dataDir, "logs")
	if err := os.MkdirAll(logs, 0o777); err != nil {
		t.Fatal(err)
	}
	// A dead pid: the previous daemon, another daemon started a few ms
	// later, an unrelated older daemon, and a live process's log started
	// in the same second.
	dead := uint32(math.MaxUint32 - 1)
	live := uint32(os.Getpid())
	names := []string{
		fmt.Sprintf("mj-daemon-20261106T163501.626Z-%d.log", dead),
		fmt.Sprintf("mj-daemon-20261106T163501.629Z-%d.log", dead-1),
		fmt.Sprintf("mj-daemon-20261106T120000.000Z-%d.log", dead-2),
		fmt.Sprintf("mj-daemon-20261106T163501.630Z-%d.log", live),
		fmt.Sprintf("mj-tui-20261106T163501.198Z-%d.log", dead),
	}
	for _, name := range names {
		if err := os.WriteFile(filepath.Join(logs, name), []byte("log"), 0o666); err != nil {
			t.Fatal(err)
		}
	}

	kept := keepCrashedLogs(client.LatestDaemonLog(selectedLogs(dataDir, dead, nil, map[logLaunchKey]struct{}{})), nil)

	if len(kept) != 1 {
		t.Fatalf("kept %v", kept)
	}
	entries, err := os.ReadDir(logs)
	if err != nil {
		t.Fatal(err)
	}
	var present []string
	for _, entry := range entries {
		present = append(present, entry.Name())
	}
	expected := []string{
		fmt.Sprintf("mj-daemon-20261106T163501.626Z-%d.crashed.log", dead),
		names[1],
		names[2],
		names[3],
		names[4],
	}
	slices.Sort(present)
	slices.Sort(expected)
	if !slices.Equal(present, expected) {
		t.Fatalf("present %v, expected %v", present, expected)
	}
	// A second report finds nothing left to rename.
	if again := keepCrashedLogs(client.LatestDaemonLog(selectedLogs(dataDir, dead, nil, map[logLaunchKey]struct{}{})), nil); len(again) != 0 {
		t.Fatalf("a second report renamed %v", again)
	}
}

func TestAHostBootAfterTheLastSightingIsReportedAsAHostRestart(t *testing.T) {
	lastSeen := time.Unix(1_000, 0)
	after := time.Unix(1_300, 0)
	before := time.Unix(500, 0)
	if got := conclusion(&lastSeen, &after); got != hostRestarted {
		t.Fatalf("%s", got)
	}
	if got := conclusion(&lastSeen, &before); got != stoppedUncleanly {
		t.Fatalf("%s", got)
	}
	// Without both times nothing supports a claim about the host.
	if got := conclusion(nil, &after); got != stoppedUncleanly {
		t.Fatalf("%s", got)
	}
	if got := conclusion(&lastSeen, nil); got != stoppedUncleanly {
		t.Fatalf("%s", got)
	}
}

func TestKeepCrashedLogsKeepsOnlyNewestRotation(t *testing.T) {
	dir := t.TempDir()
	older := filepath.Join(dir, "mj-daemon-20260101T235959.000Z-42.log")
	newer := filepath.Join(dir, "mj-daemon-20260102T000001.000Z-42.log")
	for _, path := range []string{older, newer} {
		if err := os.WriteFile(path, []byte("log"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	kept := keepCrashedLogs(client.LatestDaemonLog([]string{newer, older}), nil)
	if len(kept) != 1 || kept[0] != previousDaemonWithExtension(newer, "crashed.log") {
		t.Fatalf("kept = %v", kept)
	}
	if _, err := os.Stat(older); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(kept[0]); err != nil {
		t.Fatal(err)
	}
}
