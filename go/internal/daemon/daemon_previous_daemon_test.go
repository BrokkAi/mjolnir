// Port of the inline test module of mj-daemon/src/daemon/previous_daemon.rs.

package daemon

import (
	"bytes"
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

func TestReusedPidCrashesKeepOnlyTheirLaunchLogsAndTimestamps(t *testing.T) {
	root := t.TempDir()
	logs := filepath.Join(root, "logs")
	if err := os.Mkdir(logs, 0o777); err != nil {
		t.Fatal(err)
	}
	first := "mj-daemon-20261106T163501.626Z-42.log"
	earlierRotation := "mj-daemon-20261106T163502.000Z-42.log"
	second := "mj-daemon-20261106T163503.626Z-42.log"
	for name, seconds := range map[string]int64{first: 1_000, earlierRotation: 1_500, second: 2_000} {
		path := filepath.Join(logs, name)
		if err := os.WriteFile(path, nil, 0o666); err != nil {
			t.Fatal(err)
		}
		previousDaemonSetModified(t, path, seconds)
	}
	type launch struct {
		id   string
		name *string
	}
	// The clock moved backwards before launch b exited; its recorded log
	// still identifies it even though its timestamp is later than ExitedAt.
	for _, entry := range []launch{{"a", &first}, {"b", &second}, {"0", nil}} {
		launchID := strings.Repeat(entry.id, 64)
		exitCode := int32(1)
		if _, err := core.WriteDaemonExitRecord(core.DaemonExitsDir(root), &core.DaemonExitRecord{
			Schema:   core.DaemonExitSchema,
			Pid:      42,
			LaunchID: &launchID,
			LogFile:  entry.name,
			ExitedAt: map[string]string{"a": "2026-11-06T16:35:01Z", "b": "2026-11-06T16:35:02Z"}[entry.id],
			ExitCode: &exitCode,
		}); err != nil {
			t.Fatal(err)
		}
	}
	// The legacy record must not take a log reserved by an identified launch.
	previousDaemonExitRecord(t, root, 42)
	warnings := previousDaemonReport(t, root, previousDaemonAbsent(root), nil)
	line := func(c string) string {
		for _, candidate := range strings.Split(warnings, "\n") {
			if strings.Contains(candidate, strings.Repeat(c, 64)) {
				return candidate
			}
		}
		t.Fatalf("no line names launch %s: %s", c, warnings)
		return ""
	}
	one := line("a")
	two := line("b")
	none := line("0")
	if !(strings.Contains(one, "1970-01-01T00:16:40Z") && strings.Contains(one, "163501.626Z")) {
		t.Fatalf("%s", warnings)
	}
	if strings.Contains(one, "163503.626Z") {
		t.Fatalf("%s", warnings)
	}
	if !(strings.Contains(two, "1970-01-01T00:33:20Z") && strings.Contains(two, "163503.626Z")) {
		t.Fatalf("%s", warnings)
	}
	if !(strings.Contains(none, "last_seen=unknown") && strings.Contains(none, "kept_logs=[]")) {
		t.Fatalf("%s", warnings)
	}
	archived := func(name string, id string) string {
		launchID := strings.Repeat(id, 64)
		return previousDaemonCrashedLogName(t, name, &launchID)
	}
	if !previousDaemonIsFile(filepath.Join(logs, archived(first, "a"))) {
		t.Fatal("the first launch's log was not archived under its launch")
	}
	if !previousDaemonIsFile(filepath.Join(logs, archived(second, "b"))) {
		t.Fatal("the second launch's log was not archived under its launch")
	}
	if previousDaemonExists(filepath.Join(logs, archived(earlierRotation, "a"))) {
		t.Fatal("later launch's earlier rotation was archived under the first launch")
	}
	if previousDaemonExists(filepath.Join(logs, first)) {
		t.Fatal("the first launch's log was left in place")
	}
	if previousDaemonExists(filepath.Join(logs, second)) {
		t.Fatal("the second launch's log was left in place")
	}
}

func TestPreviousSidecarKeepsNewestRotationBeforeReusedPID(t *testing.T) {
	root := t.TempDir()
	first := previousDaemonLog(t, root, 42)
	rotated := filepath.Join(root, "logs", "mj-daemon-20261107T000001.000Z-42.log")
	current := filepath.Join(root, "logs", "mj-daemon-20261108T000001.000Z-42.log")
	for _, path := range []string{rotated, current} {
		if err := os.WriteFile(path, []byte("log"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	logFile, currentName := filepath.Base(first), filepath.Base(current)
	launch := core.DaemonLaunch{Pid: 42, LaunchID: strings.Repeat("a", 64), LogFile: &logFile}
	previousDaemonWarnings(t, func() {
		reportUncleanPreviousDaemonAt(root, previousDaemonMetadataOf(42), &launch, func() (time.Time, bool) { return time.Time{}, false }, &currentName)
	})
	archived := previousDaemonCrashedLogName(t, filepath.Base(rotated), &launch.LaunchID)
	if !previousDaemonIsFile(filepath.Join(filepath.Dir(rotated), archived)) {
		t.Fatal("newest rotated log was not archived")
	}
	if !previousDaemonIsFile(first) || !previousDaemonIsFile(current) {
		t.Fatal("other launch log was touched")
	}
	if previousDaemonExists(rotated) {
		t.Fatal("rotated log was not renamed")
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

	kept := keepCrashedLogs(selectedLogs(dataDir, dead, nil, map[string]struct{}{}, nil), nil)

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
	if again := keepCrashedLogs(selectedLogs(dataDir, dead, nil, map[string]struct{}{}, nil), nil); len(again) != 0 {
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
	kept := keepCrashedLogs([]string{newer, older}, nil)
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
