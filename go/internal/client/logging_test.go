// Port of the tests in mj-client/src/logging.rs.

package client

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// check is Rust's unwrap of a unit result.
func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestRecordedDaemonLogRejectsPathsAndCrashMarkers(t *testing.T) {
	directory := t.TempDir()
	logs := filepath.Join(directory, "logs")
	check(t, os.Mkdir(logs, 0o755))
	name := "mj-daemon-20261106T163501.626Z-42.log"
	check(t, os.WriteFile(filepath.Join(logs, name), []byte("log"), 0o644))
	if path, ok := NamedDaemonLog(directory, name); !ok || path != filepath.Join(logs, name) {
		t.Fatalf("%q %t", path, ok)
	}
	for _, rejected := range []string{
		"../" + name,
		"dir\\" + name,
		"mj-daemon-20261106T163501.626Z-42.crashed.log",
	} {
		if path, ok := NamedDaemonLog(directory, rejected); ok {
			t.Fatalf("%q resolved to %q", rejected, path)
		}
	}
	launchKeyed := fmt.Sprintf("mj-daemon-20261106T163501.626Z-%s.log", strings.Repeat("a", 64))
	check(t, os.WriteFile(filepath.Join(logs, launchKeyed), []byte("log"), 0o644))
	if path, ok := NamedDaemonLog(directory, launchKeyed); ok {
		t.Fatalf("%q resolved to %q", launchKeyed, path)
	}
	for _, suffix := range []string{"2", "10"} {
		segment := strings.TrimSuffix(name, ".log") + "." + suffix + ".log"
		check(t, os.WriteFile(filepath.Join(logs, segment), nil, 0o600))
	}
	check(t, os.Remove(filepath.Join(logs, name)))
	want := filepath.Join(logs, strings.TrimSuffix(name, ".log")+".10.log")
	if path, ok := NamedDaemonLog(directory, name); !ok || path != want {
		t.Fatalf("latest segment = %q, %t; want %q", path, ok, want)
	}

}

func TestLaunchLogSelectionExcludesPreviousNamesAndOrdersTimestampFormats(t *testing.T) {
	dir := t.TempDir()
	logs := filepath.Join(dir, "logs")
	check(t, os.Mkdir(logs, 0o755))
	started, err := time.Parse(time.RFC3339Nano, "2026-09-30T00:00:00.123456Z")
	check(t, err)
	old := "mj-daemon-20260930T000000.122Z-42.log"
	same := "mj-daemon-20260930T000000.123Z-42.log"
	future := "mj-daemon-20260930T000005.000Z-42.log"
	for _, name := range []string{old, same, future} {
		check(t, os.WriteFile(filepath.Join(logs, name), []byte("old"), 0o644))
	}
	excluded := ExistingDaemonLogNames(dir)
	if path, found, err := DaemonLogPathSince(dir, 42, &started, excluded); err != nil || found {
		t.Fatalf("%q %t %v", path, found, err)
	}
	delete(excluded, same)
	if path, found, err := DaemonLogPathSince(dir, 42, &started, excluded); err != nil || !found || path != filepath.Join(logs, same) {
		t.Fatalf("%q %t %v", path, found, err)
	}
	check(t, os.Remove(filepath.Join(logs, same)))
	if path, found, err := DaemonLogPathSince(dir, 42, &started, excluded); err != nil || found {
		t.Fatalf("%q %t %v", path, found, err)
	}
	whole := "mj-daemon-20260930T000001Z-42.log"
	fraction := "mj-daemon-20260930T000001.500Z-42.log"
	for _, name := range []string{whole, fraction} {
		check(t, os.WriteFile(filepath.Join(logs, name), []byte("new"), 0o644))
	}
	if path, found, err := DaemonLogPathSince(dir, 42, &started, excluded); err != nil || !found || path != filepath.Join(logs, fraction) {
		t.Fatalf("%q %t %v", path, found, err)
	}
	for _, suffix := range []string{"2", "10"} {
		name := strings.TrimSuffix(fraction, ".log") + "." + suffix + ".log"
		check(t, os.WriteFile(filepath.Join(logs, name), []byte("segment"), 0o600))
	}
	want := strings.TrimSuffix(fraction, ".log") + ".10.log"
	if path, found, err := DaemonLogPathSince(dir, 42, &started, excluded); err != nil || !found || path != filepath.Join(logs, want) {
		t.Fatalf("%q %t %v", path, found, err)
	}
}

func TestReliableWriterQueuesEveryLineWithoutDroppingABurst(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "burst.log")
	file, err := os.Create(path)
	check(t, err)
	defer file.Close()
	writer, guard, err := reliableNonBlocking(core.NewResilientWriter(file))
	check(t, err)
	for line := 0; line < 10_000; line++ {
		_, err := writer.Write([]byte(fmt.Sprintf("error %d\n", line)))
		check(t, err)
	}
	guard.Close()

	contents, err := os.ReadFile(path)
	check(t, err)
	if lines := strings.Count(string(contents), "\n"); lines != 10_000 {
		t.Fatalf("lines = %d", lines)
	}
	if !strings.HasSuffix(string(contents), "error 9999\n") {
		t.Fatalf("contents end with %q", contents[max(len(contents)-20, 0):])
	}
}

func TestReliableWriterRemainsValidAfterGuardFlushes(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "late.log")
	file, err := os.Create(path)
	check(t, err)
	defer file.Close()
	writer, guard, err := reliableNonBlocking(core.NewResilientWriter(file))
	check(t, err)
	_, err = writer.Write([]byte("before guard drop\n"))
	check(t, err)

	guard.Close()
	_, err = writer.Write([]byte("after guard drop\n"))
	check(t, err)
	check(t, writer.Flush())

	contents, err := os.ReadFile(path)
	check(t, err)
	if string(contents) != "before guard drop\nafter guard drop\n" {
		t.Fatalf("contents = %q", contents)
	}
}

// Hard-won: d7ca109e4: a real disk write error must not disconnect the daemon log channel.
// /dev/full exists only on Linux; macOS has no equivalent full device, so
// the fake-writer test below covers this on the other Unix hosts.
func TestDevFullKeepsTheDaemonLogThreadConnected(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("/dev/full exists only on Linux, as the Rust test is cfg(target_os = \"linux\")")
	}
	full, err := os.OpenFile("/dev/full", os.O_WRONLY, 0)
	check(t, err)
	defer full.Close()
	sink := core.NewResilientWriter(&deferredLogFile{path: "/dev/full", file: full})
	writer, guard, err := reliableNonBlocking(sink)
	check(t, err)
	for range 1000 {
		_, err := writer.Write([]byte("daemon diagnostic\n"))
		check(t, err)
	}
	check(t, writer.flushChecked())
	dropped := sink.DroppedLines()
	if dropped == nil || dropped.Count != 1000 {
		t.Fatalf("dropped = %+v", dropped)
	}
	if !strings.Contains(dropped.Error, "No space left on device") {
		t.Fatalf("dropped error = %q", dropped.Error)
	}
	guard.Close()
	_, err = writer.Write([]byte("still connected\n"))
	check(t, err)
	check(t, writer.flushChecked())
	if dropped := sink.DroppedLines(); dropped == nil || dropped.Count != 1001 {
		t.Fatalf("dropped = %+v", dropped)
	}
}

// fullDisk is a writer that fails with ENOSPC while full.
type fullDisk struct {
	full   *atomic.Bool
	mu     *sync.Mutex
	output *bytes.Buffer
}

func (d *fullDisk) Write(written []byte) (int, error) {
	if d.full.Load() {
		return 0, syscall.ENOSPC
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.output.Write(written)
}

func (d *fullDisk) Flush() error {
	if d.full.Load() {
		return syscall.ENOSPC
	}
	return nil
}

// Hard-won: d7ca109e4: daemon logging stopped permanently after the first ENOSPC.
func TestLogThreadSurvivesFullDiskAndFlushThenReportsRecovery(t *testing.T) {
	var full atomic.Bool
	full.Store(true)
	var mu sync.Mutex
	var output bytes.Buffer
	sink := core.NewResilientWriter(&fullDisk{full: &full, mu: &mu, output: &output})
	writer, guard, err := reliableNonBlocking(sink)
	check(t, err)
	for range 1000 {
		_, err := writer.Write([]byte("lost line\n"))
		check(t, err)
	}
	check(t, writer.flushChecked())
	if dropped := sink.DroppedLines(); dropped == nil || dropped.Count != 1000 {
		t.Fatalf("dropped = %+v", dropped)
	}
	full.Store(false)
	_, err = writer.Write([]byte("recovered line\n"))
	check(t, err)
	check(t, writer.flushChecked())
	guard.Close()
	mu.Lock()
	text := output.String()
	mu.Unlock()
	if count := strings.Count(text, "dropped 1000 log lines between"); count != 1 {
		t.Fatalf("summaries = %d in %q", count, text)
	}
	if !strings.HasSuffix(text, "recovered line\n") {
		t.Fatalf("text = %q", text)
	}
}

// otherPID is an arbitrary PID used for logs that are never the protected
// daemon PID in a given test.
const otherPID uint32 = 999_999_999

func ageLogs(t *testing.T, directory string) {
	t.Helper()
	entries, err := os.ReadDir(directory)
	check(t, err)
	for i, entry := range entries {
		at := time.Unix(1000+int64(i), 0)
		check(t, os.Chtimes(filepath.Join(directory, entry.Name()), at, at))
	}
}

// Hard-won: 1d6a27cb6a: A short-lived CLI could prune the older log still being written by the live daemon; the test protects the daemon PID log beyond the normal retention count.
func TestPruneLogsNeverRemovesTheCurrentDaemonsLog(t *testing.T) {
	dataDir := t.TempDir()
	const daemonPID uint32 = 4_242_424
	metadata, err := json.Marshal(map[string]any{
		"protocol_version": 1,
		"pid":              daemonPID,
		"address":          "127.0.0.1:0",
		"token":            "t",
		"started_at":       "2026-01-01T00:00:00Z",
		"build_version":    "0.0.0",
	})
	check(t, err)
	check(t, os.WriteFile(filepath.Join(dataDir, "daemon.json"), metadata, 0o644))
	logsDir := filepath.Join(dataDir, "logs")
	check(t, os.MkdirAll(logsDir, 0o755))

	// The current daemon's own log is the oldest by filename, so a naive
	// newest-N prune would delete it first.
	protectedName := fmt.Sprintf("mj-daemon-20260101T000000.000Z-%d.log", daemonPID)
	check(t, os.WriteFile(filepath.Join(logsDir, protectedName), []byte("daemon"), 0o644))
	var otherNames []string
	for index := range 12 {
		otherNames = append(otherNames, fmt.Sprintf("mj-daemon-202602%02dT000000.000Z-%d.log", index, otherPID))
	}
	for _, name := range otherNames {
		check(t, os.WriteFile(filepath.Join(logsDir, name), []byte("daemon"), 0o644))
	}

	resolvedPID, found := currentDaemonPID(dataDir)
	if !found || resolvedPID != daemonPID {
		t.Fatalf("current daemon PID = %d, %t", resolvedPID, found)
	}
	ageLogs(t, logsDir)
	check(t, pruneLogs(logsDir, RetainedLogs-1, &resolvedPID))

	if _, err := os.Stat(filepath.Join(logsDir, protectedName)); err != nil {
		t.Fatalf("the current daemon's own log must survive pruning even when it is the oldest: %v", err)
	}
	remainingOthers := 0
	for _, name := range otherNames {
		if _, err := os.Stat(filepath.Join(logsDir, name)); err == nil {
			remainingOthers++
		}
	}
	if remainingOthers != RetainedLogs-1 {
		t.Fatalf("other daemon-kind logs beyond the retained window are still pruned: %d remain", remainingOthers)
	}
}

// Under a script that runs a command every second, the newest ten logs cover
// ten seconds. A command still running, or one that ran within the hour,
// keeps its log.
// Hard-won: 4ce833574f: A live replacement report disappeared from logs within seconds; this checks recent files and active-process logs survive pruning.
// An archived log belongs to a process that already exited. Reusing its old
// PID as the current daemon's PID must not protect it from pruning.
func TestPruneLogsDoesNotProtectAnArchivedLogThroughAReusedPid(t *testing.T) {
	directory := t.TempDir()
	const reusedPID uint32 = 4_242_424
	legacy := fmt.Sprintf("mj-daemon-20250101T000000.000Z-%d.crashed.log", reusedPID)
	launchKeyed := fmt.Sprintf("mj-daemon-20250101T000000.000Z-%s.crashed.log", strings.Repeat("a", 64))
	for _, name := range []string{legacy, launchKeyed} {
		check(t, os.WriteFile(filepath.Join(directory, name), []byte("crashed"), 0o644))
	}

	reused := reusedPID
	ageLogs(t, directory)
	check(t, pruneLogsSince(directory, 0, &reused, time.Unix(2000, 0)))

	for _, name := range []string{legacy, launchKeyed} {
		if _, err := os.Stat(filepath.Join(directory, name)); err == nil {
			t.Fatalf("%s survived pruning", name)
		}
	}
}

func TestPruneLogsKeepsRecentLogsAndLogsOfRunningProcesses(t *testing.T) {
	directory := t.TempDir()
	running := fmt.Sprintf("mj-cli-20260101T000000.000Z-%d.log", os.Getpid())
	check(t, os.WriteFile(filepath.Join(directory, running), []byte("running"), 0o644))
	for index := range 30 {
		name := fmt.Sprintf("mj-cli-20260105T0000%02d.000Z-%d.log", index, otherPID)
		check(t, os.WriteFile(filepath.Join(directory, name), []byte("recent"), 0o644))
	}
	old := fmt.Sprintf("mj-cli-20260102T000000.000Z-%d.log", otherPID)
	check(t, os.WriteFile(filepath.Join(directory, old), []byte("old"), 0o644))

	check(t, os.Chtimes(filepath.Join(directory, old), time.Unix(1000, 0), time.Unix(1000, 0)))
	check(t, pruneLogsSince(directory, 2, nil, time.Unix(2000, 0)))

	if _, err := os.Stat(filepath.Join(directory, running)); err != nil {
		t.Fatalf("the running process's log was pruned: %v", err)
	}
	if _, err := os.Stat(filepath.Join(directory, old)); err == nil {
		t.Fatal("the old log survived")
	}
	entries, err := os.ReadDir(directory)
	check(t, err)
	recent := 0
	for _, entry := range entries {
		if strings.Contains(entry.Name(), "20260105") {
			recent++
		}
	}
	if recent != 30 {
		t.Fatalf("every log started in the window is kept: %d remain", recent)
	}
}

// countNames is how many entries of directory match.
func countNames(t *testing.T, directory string, matches func(name string) bool) int {
	t.Helper()
	entries, err := os.ReadDir(directory)
	check(t, err)
	count := 0
	for _, entry := range entries {
		if matches(entry.Name()) {
			count++
		}
	}
	return count
}

// Hard-won: 1d6a27cb: A burst of short-lived CLI logs could prune the older live daemon log.
func TestPruneLogsRetainsPerKind(t *testing.T) {
	directory := t.TempDir()
	for index := range 12 {
		name := fmt.Sprintf("mj-cli-202601%02dT000000.000Z-%d.log", index, otherPID)
		check(t, os.WriteFile(filepath.Join(directory, name), []byte("cli"), 0o644))
	}
	daemonName := fmt.Sprintf("mj-daemon-20260101T000000.000Z-%d.log", otherPID)
	check(t, os.WriteFile(filepath.Join(directory, daemonName), []byte("daemon"), 0o644))

	ageLogs(t, directory)
	check(t, pruneLogs(directory, RetainedLogs-1, nil))

	if _, err := os.Stat(filepath.Join(directory, daemonName)); err != nil {
		t.Fatalf("the single daemon log must survive even though 12 cli logs are newer by name: %v", err)
	}
	if remaining := countNames(t, directory, func(name string) bool { return strings.HasPrefix(name, "mj-cli-") }); remaining != RetainedLogs-1 {
		t.Fatalf("remaining cli logs = %d", remaining)
	}

	// A crashed daemon's log is a kind of its own: a stream of newer
	// ordinary daemon logs prunes only the ordinary ones.
	var crashedNames []string
	for index := range 2 {
		crashedNames = append(crashedNames, fmt.Sprintf("mj-daemon-2025010%dT000000.000Z-%d.crashed.log", index, otherPID))
	}
	for _, name := range crashedNames {
		check(t, os.WriteFile(filepath.Join(directory, name), []byte("crashed"), 0o644))
	}
	for index := range 12 {
		name := fmt.Sprintf("mj-daemon-202602%02dT000000.000Z-%d.log", index, otherPID)
		check(t, os.WriteFile(filepath.Join(directory, name), []byte("daemon"), 0o644))
	}
	ageLogs(t, directory)
	check(t, pruneLogs(directory, RetainedLogs-1, nil))
	for _, name := range crashedNames {
		if _, err := os.Stat(filepath.Join(directory, name)); err != nil {
			t.Fatalf("%s was pruned", name)
		}
	}
	if remaining := countNames(t, directory, func(name string) bool {
		return strings.HasPrefix(name, "mj-daemon-") && !strings.HasSuffix(name, ".crashed.log")
	}); remaining != RetainedLogs-1 {
		t.Fatalf("remaining daemon logs = %d", remaining)
	}
}

// Hard-won: 1d6a27cb: Legacy CLI log names could still crowd out the live daemon log after filename versioning.
func TestPruneLogsTreatsLegacyFilenamesAsCli(t *testing.T) {
	directory := t.TempDir()
	var legacyNames []string
	for index := range 12 {
		legacyNames = append(legacyNames, fmt.Sprintf("mj-202601%02dT000000.000Z-%d.log", index, otherPID))
	}
	for _, name := range legacyNames {
		check(t, os.WriteFile(filepath.Join(directory, name), []byte("legacy"), 0o644))
	}
	daemonName := fmt.Sprintf("mj-daemon-20260101T000000.000Z-%d.log", otherPID)
	check(t, os.WriteFile(filepath.Join(directory, daemonName), []byte("daemon"), 0o644))

	ageLogs(t, directory)
	check(t, pruneLogs(directory, RetainedLogs-1, nil))

	if _, err := os.Stat(filepath.Join(directory, daemonName)); err != nil {
		t.Fatalf("legacy cli-shaped logs must not crowd out the daemon's retained window: %v", err)
	}
	remainingLegacy := 0
	for _, name := range legacyNames {
		if _, err := os.Stat(filepath.Join(directory, name)); err == nil {
			remainingLegacy++
		}
	}
	if remainingLegacy != RetainedLogs-1 {
		t.Fatalf("legacy filenames are pruned in the same group as mj-cli-* files: %d remain", remainingLegacy)
	}
}

func TestRemoveExpiredLogIgnoresACandidateRemovedByAnotherProcess(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "mj-cli-20260824T000000.000Z-1.log")
	check(t, os.WriteFile(path, []byte("expired"), 0o644))

	// This is the state observed when another process wins the race between
	// pruneLogs' directory scan and its remove call.
	check(t, os.Remove(path))

	check(t, removeExpiredLog(path))
}

func TestRemoveExpiredLogReportsNonMissingErrors(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "mj-20260824T000000.000Z-1.log")
	check(t, os.Mkdir(path, 0o755))

	err := removeExpiredLog(path)

	if err == nil || !strings.Contains(err.Error(), "remove expired Mjolnir log") {
		t.Fatalf("unexpected error: %v", err)
	}
}

// closeLogFileWhenDone releases the descriptor of file's current segment when
// the test ends. The log worker keeps it until the process exits, and Windows
// does not remove a test's directory while a file in it is open. The worker is
// idle by then: every test flushes through its guard first.
func closeLogFileWhenDone(t *testing.T, file *rotatingLogFile) {
	t.Helper()
	t.Cleanup(func() {
		if open := file.file.file; open != nil {
			check(t, open.Close())
		}
	})
}

func TestPrivateLogReopensForAppendWithOneHeader(t *testing.T) {
	path := filepath.Join(t.TempDir(), "daemon.log")
	for _, line := range []string{"first", "second"} {
		writer := deferredLogFile{path: path}
		_, err := writer.Write([]byte(line))
		check(t, err)
		check(t, writer.file.Close())
		check(t, core.CheckOwnerOnlyPath(path, 0o600))
	}
	body, err := os.ReadFile(path)
	check(t, err)
	if string(body) != core.DiagnosticLogHeader+"firstsecond" {
		t.Fatalf("log contents = %q", body)
	}
}

func TestLogHeaderResumesPartialWrite(t *testing.T) {
	path := filepath.Join(t.TempDir(), "partial.log")
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	check(t, err)
	defer func() { check(t, file.Close()) }()
	const prefixLength = 4
	_, err = file.Write([]byte(core.DiagnosticLogHeader[:prefixLength]))
	check(t, err)
	writer := deferredLogFile{path: path, file: file, remainingHeader: core.DiagnosticLogHeader[prefixLength:]}
	n, err := writer.Write([]byte("record\n"))
	check(t, err)
	if n != len("record\n") {
		t.Fatalf("payload count = %d", n)
	}
	contents, err := os.ReadFile(path)
	check(t, err)
	if string(contents) != core.DiagnosticLogHeader+"record\n" {
		t.Fatalf("contents = %q", contents)
	}
}

func TestRotationAcrossUTCMidnight(t *testing.T) {
	dir := t.TempDir()
	start := time.Date(2026, 1, 1, 23, 59, 59, 0, time.UTC)
	var clock atomic.Int64
	clock.Store(start.UnixNano())
	path := filepath.Join(dir, logFilenameAt(ProcessKindDaemon, start))
	file := &rotatingLogFile{directory: dir, kind: ProcessKindDaemon, now: func() time.Time { return time.Unix(0, clock.Load()) }, opened: start, path: path, file: &deferredLogFile{path: path}}
	closeLogFileWhenDone(t, file)
	// Old logs must be pruned when the second day's first record is written.
	for i := range 12 {
		name := fmt.Sprintf("mj-cli-20200101T0000%02d.000Z-%d.log", i, otherPID)
		check(t, os.WriteFile(filepath.Join(dir, name), nil, 0o600))
	}
	ageLogs(t, dir)
	writer, guard, err := reliableNonBlocking(core.NewResilientWriter(file))
	check(t, err)
	var mu sync.Mutex
	var expected strings.Builder
	writeBatch := func() {
		var wg sync.WaitGroup
		for i := range 8 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for j := range 100 {
					mu.Lock()
					line := fmt.Sprintf("%d/%d/%d\n", clock.Load(), i, j)
					expected.WriteString(line)
					_, err := writer.Write([]byte(line))
					if err != nil {
						t.Error(err)
					}
					mu.Unlock()
				}
			}()
		}
		wg.Wait()
		check(t, writer.flushChecked())
	}
	writeBatch()
	next := start.Add(2 * time.Second)
	clock.Store(next.UnixNano())
	writeBatch()
	clock.Store(start.Add(-24 * time.Hour).UnixNano())
	writeBatch()
	guard.Close()
	newPath := strings.TrimSuffix(path, ".log") + ".1.log"
	lastPath := strings.TrimSuffix(path, ".log") + ".2.log"
	first, err := os.ReadFile(path)
	check(t, err)
	second, err := os.ReadFile(newPath)
	check(t, err)
	third, err := os.ReadFile(lastPath)
	check(t, err)
	for _, segment := range [][]byte{first, second, third} {
		if !bytes.HasPrefix(segment, []byte(core.DiagnosticLogHeader)) {
			t.Fatalf("segment missing header: %q", segment)
		}
	}
	if got := strings.TrimPrefix(string(first), core.DiagnosticLogHeader) + strings.TrimPrefix(string(second), core.DiagnosticLogHeader) + strings.TrimPrefix(string(third), core.DiagnosticLogHeader); got != expected.String() {
		t.Fatal("records lost, repeated, or reordered")
	}
	if file.currentPath() != lastPath {
		t.Fatalf("current path = %s", file.currentPath())
	}
	entries, err := os.ReadDir(dir)
	check(t, err)
	if len(entries) != 3+RetainedLogs-1 {
		t.Fatalf("after pruning: %d files", len(entries))
	}
}

type blockedLogWriter struct {
	entered chan struct{}
	resume  chan struct{}
	file    *rotatingLogFile
}

func (b *blockedLogWriter) Write(p []byte) (int, error) {
	close(b.entered)
	<-b.resume
	return b.file.Write(p)
}

func TestPanicLogBypassesBlockedWorkerAndPreservesBothWrites(t *testing.T) {
	dir := t.TempDir()
	now := time.Now().UTC()
	path := filepath.Join(dir, logFilenameAt(ProcessKindDaemon, now))
	file := &rotatingLogFile{directory: dir, kind: ProcessKindDaemon, now: func() time.Time { return now }, opened: now, path: path, file: &deferredLogFile{path: path}}
	closeLogFileWhenDone(t, file)
	old := panicLogWriter.Swap(file)
	defer panicLogWriter.Store(old)
	blocked := &blockedLogWriter{entered: make(chan struct{}), resume: make(chan struct{}), file: file}
	writer, guard, err := reliableNonBlocking(core.NewResilientWriter(blocked))
	check(t, err)
	_, err = writer.Write([]byte("queued diagnostic\n"))
	check(t, err)
	<-blocked.entered
	PanicLog("panic diagnostic")
	contents, err := os.ReadFile(path)
	check(t, err)
	if !strings.Contains(string(contents), "panic diagnostic\n") {
		t.Fatal("panic missing while worker blocked")
	}
	close(blocked.resume)
	guard.Close()
	contents, err = os.ReadFile(path)
	check(t, err)
	if !strings.HasPrefix(string(contents), core.DiagnosticLogHeader) || strings.Count(string(contents), core.DiagnosticLogHeader) != 1 {
		t.Fatalf("panic-first log header: %q", contents)
	}
	if strings.Count(string(contents), "panic diagnostic\n") != 1 || strings.Count(string(contents), "queued diagnostic\n") != 1 {
		t.Fatalf("contents = %q", contents)
	}
}

func TestPanicLogRacesFirstWrite(t *testing.T) {
	dir := t.TempDir()
	old := panicLogWriter.Load()
	defer panicLogWriter.Store(old)
	for i := range 20 {
		path := filepath.Join(dir, fmt.Sprintf("%d.log", i))
		segment := &deferredLogFile{path: path}
		now := time.Now().UTC()
		file := &rotatingLogFile{directory: dir, file: segment, path: path, now: func() time.Time { return now }, opened: now}
		panicLogWriter.Store(file)
		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			if _, err := file.Write([]byte("normal\n")); err != nil {
				t.Error(err)
			}
		}()
		go func() {
			defer wg.Done()
			<-start
			PanicLog("panic diagnostic")
		}()
		close(start)
		wg.Wait()
		check(t, segment.file.Close())
		contents, err := os.ReadFile(path)
		check(t, err)
		if !bytes.HasPrefix(contents, []byte(core.DiagnosticLogHeader)) || strings.Count(string(contents), core.DiagnosticLogHeader) != 1 || !strings.Contains(string(contents), "normal\n") || !strings.Contains(string(contents), "panic diagnostic\n") {
			t.Fatalf("contents = %q", contents)
		}
	}
}

func TestPruneLogsOrdersInterleavedLaunchesByModificationTime(t *testing.T) {
	dir := t.TempDir()
	live := fmt.Sprintf("mj-daemon-20200101T000000.000Z-%d", os.Getpid())
	cases := []struct {
		name string
		at   int64
		keep bool
	}{
		{live + ".log", 1000, false},
		{"mj-daemon-20250101T000000.000Z-999999999.log", 2000, false},
		{live + ".2.log", 3000, true},
		{"mj-daemon-20250101T000000.000Z-999999999.1.log", 4000, true},
		{live + ".3.log", 500, true},
	}
	for _, tc := range cases {
		path := filepath.Join(dir, tc.name)
		check(t, os.WriteFile(path, nil, 0o600))
		at := time.Unix(tc.at, 0)
		check(t, os.Chtimes(path, at, at))
	}
	check(t, pruneLogsSince(dir, 2, nil, time.Unix(5000, 0)))
	for _, tc := range cases {
		_, err := os.Stat(filepath.Join(dir, tc.name))
		if (err == nil) != tc.keep {
			t.Fatalf("%s: keep = %t, stat error = %v", tc.name, tc.keep, err)
		}
	}
	t.Run("live launch keeps only its newest segment", func(t *testing.T) {
		dir := t.TempDir()
		base := fmt.Sprintf("mj-daemon-20200101T000000.000Z-%d", os.Getpid())
		for _, suffix := range []string{".log", ".2.log", ".10.log"} {
			check(t, os.WriteFile(filepath.Join(dir, base+suffix), nil, 0o600))
		}
		check(t, pruneLogsSince(dir, 0, nil, time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)))
		for _, suffix := range []string{".log", ".2.log", ".10.log"} {
			_, err := os.Stat(filepath.Join(dir, base+suffix))
			if (err == nil) != (suffix == ".10.log") {
				t.Fatalf("%s: %v", suffix, err)
			}
		}
	})
}

func TestPruneLogsPreservesNewestSidecarSegment(t *testing.T) {
	for _, tc := range []struct {
		name     string
		pid      uint32
		otherPID uint32
	}{
		{"crashed", 999999998, 999999998},
		{"live", uint32(os.Getpid()), 999999999},
	} {
		for _, rotation := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s rotation=%t", tc.name, rotation), func(t *testing.T) {
				data := t.TempDir()
				dir := core.DataLayoutAt(data).LogsDir()
				check(t, os.Mkdir(dir, 0o700))
				base := fmt.Sprintf("mj-daemon-20000101T000000.000Z-%d", tc.pid)
				other := fmt.Sprintf("mj-daemon-20010101T000000.000Z-%d.log", tc.otherPID)
				names := []string{base + ".log", base + ".1.log", base + ".2.log", other}
				for i, name := range names {
					path := filepath.Join(dir, name)
					check(t, os.WriteFile(path, nil, 0o600))
					modified := time.Unix(1000, 0)
					if i == 2 {
						modified = time.Unix(500, 0)
					}
					check(t, os.Chtimes(path, modified, modified))
				}
				named := names[0]
				body, err := json.Marshal(core.DaemonLaunch{Pid: tc.pid, LaunchID: strings.Repeat("a", 64), LogFile: &named})
				check(t, err)
				check(t, os.WriteFile(core.DataLayoutAt(data).DaemonLaunchSidecar(), body, 0o600))
				if rotation {
					check(t, pruneLogsForRotation(dir, 0, ""))
				} else {
					check(t, pruneLogs(dir, 0, nil))
				}
				for i, name := range names {
					_, err := os.Stat(filepath.Join(dir, name))
					if (err == nil) != (i == 2) {
						t.Fatalf("%s: %v", name, err)
					}
				}
			})
		}
	}
	for _, tc := range []struct {
		name, body, want string
		directory        bool
	}{
		{"read", "", "read daemon launch identity", true},
		{"decode", "{", "decode daemon launch identity", false},
		{"invalid pid", `{"pid":999999998,"launch_id":"a","log_file":"mj-daemon-20000101T000000.000Z-nope.log"}`, "invalid daemon launch log name", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := t.TempDir()
			dir := core.DataLayoutAt(data).LogsDir()
			check(t, os.Mkdir(dir, 0o700))
			path := core.DataLayoutAt(data).DaemonLaunchSidecar()
			if tc.directory {
				check(t, os.Mkdir(path, 0o700))
			} else {
				check(t, os.WriteFile(path, []byte(tc.body), 0o600))
			}
			files := []string{"mj-cli-20000101T000000.000Z-999999999.log", "mj-tui-20000101T000000.000Z-999999999.log", "mj-daemon-20000101T000000.000Z-999999998.log"}
			for _, name := range files {
				file := filepath.Join(dir, name)
				check(t, os.WriteFile(file, nil, 0o600))
				check(t, os.Chtimes(file, time.Unix(1000, 0), time.Unix(1000, 0)))
			}
			pid := uint32(999999998)
			check(t, pruneLogsSince(dir, 0, &pid, time.Unix(2000, 0)))
			for i, name := range files {
				_, err := os.Stat(filepath.Join(dir, name))
				if (err == nil) != (i == 2) {
					t.Fatalf("%s: %v", name, err)
				}
			}
			tail := strings.Join(core.StderrWriter().RecentLog(), "")
			if !strings.Contains(tail, tc.want) || !strings.Contains(tail, path) {
				t.Fatalf("diagnostic missing: %q", tail)
			}
		})
	}

}
