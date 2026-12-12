// Port of the `#[cfg(all(test, unix))]` module of mj-controller/src/controller/checkpoint/leftovers.rs.

package controller

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

const (
	leftoverID      = "0123456789abcdef0123456789abcdef"
	leftoverOtherID = "fedcba9876543210fedcba9876543210"
)

// Rust: `clear_host_sweep_backoff_for_test`.
func clearHostSweepBackoffForTest() {
	ledger := leftoversHostSweepBackoff()
	entries := ledger.Lock()
	defer ledger.Unlock()
	clear(*entries)
}

func leftoverWrite(t *testing.T, path string, size int) {
	t.Helper()
	requireNoError(t, os.MkdirAll(filepath.Dir(path), 0o777))
	requireNoError(t, os.WriteFile(path, bytes.Repeat([]byte{1}, size), 0o666))
}

func leftoverSetModified(t *testing.T, path string, modified time.Time) {
	t.Helper()
	// A zero access time leaves it as it is.
	requireNoError(t, os.Chtimes(path, time.Time{}, modified))
}

// Only the files a checkpoint names by its operation ID, and the
// directory the worker seals a stage from, are removed, and only when no
// running checkpoint can own them: older than this daemon's start, and
// in a worker root with no checkpoint command running. Everything else a
// worker root holds stays.
// Hard-won: 8de4dde8d: startup garbage collection deleted an archive retained for a Move retry.
func TestTheSweepRemovesOnlyCheckpointFilesNothingCanStillOwn(t *testing.T) {
	directory := t.TempDir()
	workers := filepath.Join(directory, "workers")
	started := time.Now()
	before := started.Add(-3600 * time.Second)
	after := started.Add(60 * time.Second)

	root := filepath.Join(workers, "session-a")
	stage := filepath.Join(root, fmt.Sprintf("checkpoint-%s-stage", leftoverID))
	leftoverWrite(t, filepath.Join(stage, "native/00000000"), 1000)
	leftoverWrite(t, filepath.Join(stage, "stage.json"), 2)
	capture := filepath.Join(root, ".checkpoint-capture-Ab12Cd")
	leftoverWrite(t, filepath.Join(capture, "native/00000000"), 500)
	archive := filepath.Join(root, fmt.Sprintf("checkpoint-%s.hel.zip", leftoverID))
	leftoverWrite(t, archive, 300)
	moveSnapshot := filepath.Join(root, fmt.Sprintf("checkpoint-%s.hel.zip", leftoverOtherID))
	leftoverWrite(t, moveSnapshot, 400)
	// Started by this daemon, after the sweep's cut.
	current := filepath.Join(root, fmt.Sprintf("checkpoint-%s-stage", leftoverOtherID))
	leftoverWrite(t, filepath.Join(current, "stage.json"), 2)
	// Everything else in a worker root.
	kept := []string{
		filepath.Join(root, "launch.json"),
		filepath.Join(root, "restore.hel.zip"),
		filepath.Join(root, "profile/auth.json"),
		filepath.Join(root, "checkpoint-notes-stage/file"),
		filepath.Join(root, fmt.Sprintf("checkpoint-%s-stage.json", leftoverID)),
	}
	for _, path := range kept {
		leftoverWrite(t, path, 10)
	}
	// A link with a stage's name: the sweep never follows one.
	outside := filepath.Join(directory, "outside")
	leftoverWrite(t, filepath.Join(outside, "keep"), 10)
	link := filepath.Join(root, fmt.Sprintf("checkpoint-%s-stage", strings.Repeat("a", 32)))
	requireNoError(t, core.InstallDirectoryLink(outside, link))

	// A worker root whose checkpoint command still runs, as a daemon
	// that stopped without stopping its children leaves it.
	busy := filepath.Join(workers, "session-b")
	busyStage := filepath.Join(busy, fmt.Sprintf("checkpoint-%s-stage", leftoverID))
	leftoverWrite(t, filepath.Join(busyStage, "stage.json"), 2)
	running := []string{
		fmt.Sprintf("%s/hel worker run --root %s", root, root),
		fmt.Sprintf("%s/hel worker capture-checkpoint", busy),
	}
	// Pinned worker binaries live beside the worker roots.
	pinned := filepath.Join(workers, "pinned/hel")
	leftoverWrite(t, pinned, 10)

	for _, path := range []string{stage, capture, archive, busyStage, moveSnapshot} {
		leftoverSetModified(t, path, before)
	}
	for _, path := range kept {
		leftoverSetModified(t, path, before)
	}
	leftoverSetModified(t, current, after)

	swept := sweepCheckpointLeftoversIn(workers, started, running, map[string]struct{}{moveSnapshot: {}}, func() bool { return false })

	if swept != (CheckpointLeftovers{Count: 3, Bytes: 1802}) {
		t.Fatalf("swept = %+v", swept)
	}
	for _, removed := range []string{stage, capture, archive} {
		if _, err := os.Stat(removed); err == nil {
			t.Fatalf("%s was kept", removed)
		}
	}
	expectedKept := slices.Concat(kept, []string{current, busyStage, pinned, filepath.Join(outside, "keep"), moveSnapshot})
	for _, path := range expectedKept {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("%s was removed", path)
		}
	}
	if _, err := os.Lstat(link); err != nil {
		t.Fatalf("the link was removed: %v", err)
	}
}

func TestExpiredHostSnapshotCacheSweepDeletesOverdueAndKeepsFresh(t *testing.T) {
	if !hostCacheInIsolatedStore(t, "MJ_HOST_CACHE_SWEEP_CHILD") {
		return
	}
	installIsolatedWriter(t)
	dir := LocalSnapshotCacheDir()
	requireNoError(t, os.MkdirAll(dir, 0o777))
	overduePath := filepath.Join(dir, "overdue.hel.zip")
	freshPath := filepath.Join(dir, "fresh.hel.zip")
	requireNoError(t, os.WriteFile(overduePath, []byte("old archive"), 0o666))
	requireNoError(t, os.WriteFile(freshPath, []byte("new archive"), 0o666))

	now := time.Now()
	overdueAt := core.FormatChronoRFC3339(now.Add(-49 * time.Hour))
	freshAt := core.FormatChronoRFC3339(now.Add(-1 * time.Hour))

	_, err := store.RecordHostSnapshotCacheEntry("sess-old", "local", "sha-old", overduePath, overdueAt)
	requireNoError(t, err)
	_, err = store.RecordHostSnapshotCacheEntry("sess-new", "local", "sha-new", freshPath, freshAt)
	requireNoError(t, err)

	swept := SweepExpiredHostSnapshotCache(core.ProcessExecutor{}, now, func() bool { return false })
	if swept.Count != 1 {
		t.Fatalf("count = %d", swept.Count)
	}
	if swept.Bytes != uint64(len("old archive")) {
		t.Fatalf("bytes = %d", swept.Bytes)
	}
	if _, err := os.Stat(overduePath); err == nil {
		t.Fatal("overdue file must be deleted")
	}
	if _, err := os.Stat(freshPath); err != nil {
		t.Fatal("fresh file must be kept")
	}
	if rows := hostCacheRows(t, "sess-old"); len(rows) != 0 {
		t.Fatalf("overdue DB row must be deleted: %+v", rows)
	}
	if rows := hostCacheRows(t, "sess-new"); len(rows) != 1 {
		t.Fatalf("fresh DB row must be kept: %+v", rows)
	}
}

func leftoverSSHLocator(destination string) *core.TargetsTargetLocator {
	return hostCacheSSHBare(core.SshTarget{Destination: destination, SSHArgs: []string{}}, "/work", nil)
}

// Hosts that answer the sweep's removal command, or fail it, or wait.
type sweepHosts struct {
	hostCacheExecutorBase
	t       *testing.T
	mu      sync.Mutex
	calls   []string
	failing map[string]struct{}
	// A host that answers only once `healthyDone` is set.
	slow        string
	healthyDone atomic.Bool
	healthy     string
}

func newSweepHosts(t *testing.T) *sweepHosts {
	return &sweepHosts{t: t, failing: map[string]struct{}{}}
}

func (s *sweepHosts) callsTo(destination string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	count := 0
	for _, call := range s.calls {
		if call == destination {
			count++
		}
	}
	return count
}

func (s *sweepHosts) setFailing(destination string, failing bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if failing {
		s.failing[destination] = struct{}{}
	} else {
		delete(s.failing, destination)
	}
}

func (s *sweepHosts) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	index := slices.IndexFunc(command.Args, func(argument string) bool { return strings.HasSuffix(argument, ".example") })
	if index < 0 {
		panic("an SSH destination")
	}
	destination := command.Args[index]
	s.mu.Lock()
	s.calls = append(s.calls, destination)
	s.mu.Unlock()
	if s.slow == destination {
		started := time.Now()
		for !s.healthyDone.Load() {
			if time.Since(started) >= 20*time.Second {
				s.t.Errorf("the slow host was swept before the healthy one finished")
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	s.mu.Lock()
	_, failing := s.failing[destination]
	s.mu.Unlock()
	status := 0
	if failing {
		status = 1
	}
	if s.healthy == destination {
		s.healthyDone.Store(true)
	}
	output := core.CommandOutput{Status: status, Stdout: []byte{}, Stderr: []byte{}}
	if status != 0 {
		output.Stderr = []byte("ssh: connect to host: timed out")
	}
	return output, nil
}

func (s *sweepHosts) ExecuteWithoutDeadline(command *core.CommandSpec) (core.CommandOutput, error) {
	return s.Execute(command)
}

func (s *sweepHosts) ExecuteWithStdinWithoutDeadline(command *core.CommandSpec, _ io.Reader) (core.CommandOutput, error) {
	return s.Execute(command)
}

func leftoverRecordOverdue(t *testing.T, session string, destination string, at time.Time) {
	t.Helper()
	_, err := store.RecordHostSnapshotCacheEntry(
		session,
		HostCacheKey(leftoverSSHLocator(destination)),
		"sha-"+session,
		".cache/mjolnir/snapshot-cache/"+session+"/archive.hel.zip",
		core.FormatChronoRFC3339(at.Add(-49*time.Hour)),
	)
	requireNoError(t, err)
}

func leftoverRows(t *testing.T, session string) int {
	t.Helper()
	return len(hostCacheRows(t, session))
}

// Each host is swept on its own thread: a host that has not answered yet
// never holds back one that has.
func TestASlowHostDoesNotDelayTheSweepOfAHealthyOne(t *testing.T) {
	if !hostCacheInIsolatedStore(t, "MJ_HOST_SWEEP_CONCURRENT_CHILD") {
		return
	}
	installIsolatedWriter(t)
	clearHostSweepBackoffForTest()
	now := time.Now()
	// The slow host sorts first, so a sequential sweep would wait on it.
	leftoverRecordOverdue(t, "sess-a1", "a.example", now)
	leftoverRecordOverdue(t, "sess-a2", "a.example", now)
	leftoverRecordOverdue(t, "sess-b", "b.example", now)
	hosts := newSweepHosts(t)
	hosts.slow = "a.example"
	hosts.healthy = "b.example"
	swept := SweepExpiredHostSnapshotCache(hosts, now, func() bool { return false })
	if swept.Count != 3 {
		t.Fatalf("count = %d", swept.Count)
	}
	if rows := [3]int{leftoverRows(t, "sess-a1"), leftoverRows(t, "sess-a2"), leftoverRows(t, "sess-b")}; rows != [3]int{0, 0, 0} {
		t.Fatalf("rows = %v", rows)
	}
}

// An SSH host that fails is asked once per sweep, not once per row, and is
// left alone until its backoff expires; backoff grows with each failure
// and a success forgets it. Time is the sweep's `now`.
func TestAnUnreachableHostIsSkippedUntilItsBackoffExpires(t *testing.T) {
	if !hostCacheInIsolatedStore(t, "MJ_HOST_SWEEP_BACKOFF_CHILD") {
		return
	}
	installIsolatedWriter(t)
	clearHostSweepBackoffForTest()
	start := time.Now()
	after := func(seconds int64) time.Time { return start.Add(time.Duration(seconds) * time.Second) }
	leftoverRecordOverdue(t, "sess-a1", "a.example", start)
	leftoverRecordOverdue(t, "sess-a2", "a.example", start)
	leftoverRecordOverdue(t, "sess-b", "b.example", start)
	hosts := newSweepHosts(t)
	hosts.setFailing("a.example", true)
	sweep := func(now time.Time) CheckpointLeftovers {
		return SweepExpiredHostSnapshotCache(hosts, now, func() bool { return false })
	}
	expectCount := func(got CheckpointLeftovers, want int) {
		t.Helper()
		if got.Count != want {
			t.Fatalf("count = %d, want %d", got.Count, want)
		}
	}
	expectCalls := func(want int) {
		t.Helper()
		if got := hosts.callsTo("a.example"); got != want {
			t.Fatalf("calls to a.example = %d, want %d", got, want)
		}
	}

	// First sweep: the healthy host is swept; the failing one is asked
	// once, and its second row waits.
	expectCount(sweep(start), 1)
	expectCalls(1)
	if rows := [3]int{leftoverRows(t, "sess-a1"), leftoverRows(t, "sess-a2"), leftoverRows(t, "sess-b")}; rows != [3]int{1, 1, 0} {
		t.Fatalf("rows = %v", rows)
	}

	// Inside the first backoff (60 s) nothing is asked.
	expectCount(sweep(after(59)), 0)
	expectCalls(1)

	// At its expiry the host is tried again, and the next wait doubles.
	expectCount(sweep(after(60)), 0)
	expectCalls(2)
	expectCount(sweep(after(60+119)), 0)
	expectCalls(2)
	expectCount(sweep(after(60+120)), 0)
	expectCalls(3)

	// Back up: both rows go, and the failures are forgotten, so a later
	// failure starts again at 60 s.
	hosts.setFailing("a.example", false)
	recovered := after(60 + 120 + 240)
	expectCount(sweep(recovered), 2)
	if rows := [2]int{leftoverRows(t, "sess-a1"), leftoverRows(t, "sess-a2")}; rows != [2]int{0, 0} {
		t.Fatalf("rows = %v", rows)
	}
	leftoverRecordOverdue(t, "sess-a3", "a.example", recovered)
	hosts.setFailing("a.example", true)
	calls := hosts.callsTo("a.example")
	expectCount(sweep(recovered), 0)
	expectCalls(calls + 1)
	expectCount(sweep(recovered.Add(59*time.Second)), 0)
	expectCalls(calls + 1)
	expectCount(sweep(recovered.Add(60*time.Second)), 0)
	expectCalls(calls + 2)
}

// Runs the remote command line an SSH command carries in a local `sh`, as
// the host's SSH daemon would.
type localRemoteShell struct{ hostCacheExecutorBase }

func (localRemoteShell) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	shell := core.NewCommandSpec("sh", []string{"-c", command.Args[len(command.Args)-1]})
	return core.ProcessExecutor{}.Execute(&shell)
}

func (l localRemoteShell) ExecuteWithoutDeadline(command *core.CommandSpec) (core.CommandOutput, error) {
	return l.Execute(command)
}

func (l localRemoteShell) ExecuteWithStdinWithoutDeadline(command *core.CommandSpec, _ io.Reader) (core.CommandOutput, error) {
	return l.Execute(command)
}

// A reachable host whose removal fails for one path (here a non-empty
// directory where an archive should be) says nothing about the host's
// other copies: they are still removed in the same sweep, and the host is
// not backed off.
func TestAPathSpecificRemovalFailureOnAReachableHostDoesNotStarveItsOtherRows(t *testing.T) {
	if !hostCacheInIsolatedStore(t, "MJ_HOST_SWEEP_PATH_FAILURE_CHILD") {
		return
	}
	installIsolatedWriter(t)
	clearHostSweepBackoffForTest()
	directory := t.TempDir()
	stuck := filepath.Join(directory, "stuck.hel.zip")
	requireNoError(t, os.MkdirAll(filepath.Join(stuck, "contents"), 0o777))
	host := HostCacheKey(leftoverSSHLocator("a.example"))
	now := time.Now()
	record := func(session string, path string, ageHours int64) {
		t.Helper()
		_, err := store.RecordHostSnapshotCacheEntry(session, host, "sha", path,
			core.FormatChronoRFC3339(now.Add(-time.Duration(ageHours)*time.Hour)))
		requireNoError(t, err)
	}
	archive := func(name string) string {
		t.Helper()
		path := filepath.Join(directory, name)
		requireNoError(t, os.WriteFile(path, []byte("archive"), 0o666))
		return path
	}
	second := archive("second.hel.zip")
	record("sess-stuck", stuck, 60)
	record("sess-second", second, 50)

	swept := SweepExpiredHostSnapshotCache(localRemoteShell{}, now, func() bool { return false })
	if swept.Count != 1 {
		t.Fatalf("count = %d", swept.Count)
	}
	if rows := leftoverRows(t, "sess-stuck"); rows != 1 {
		t.Fatalf("the failed row is kept for retry: %d", rows)
	}
	if rows := leftoverRows(t, "sess-second"); rows != 0 {
		t.Fatalf("the next row is not starved: %d", rows)
	}
	if _, err := os.Stat(second); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the second archive remains: %v", err)
	}

	// The host answered, so a copy that becomes overdue is swept at once.
	third := archive("third.hel.zip")
	record("sess-third", third, 49)
	swept = SweepExpiredHostSnapshotCache(localRemoteShell{}, now, func() bool { return false })
	if swept.Count != 1 {
		t.Fatalf("count = %d", swept.Count)
	}
	if got := [2]int{leftoverRows(t, "sess-stuck"), leftoverRows(t, "sess-third")}; got != [2]int{1, 0} {
		t.Fatalf("rows = %v", got)
	}
}

func TestHostSweepFailureTransitionsAndIdentityGate(t *testing.T) {
	clearHostSweepBackoffForTest()
	t.Cleanup(clearHostSweepBackoffForTest)
	now := time.Now()
	key := "test-host-transition"
	identity := filepath.Join(t.TempDir(), "identity")
	if !recordHostSweepFailure(key, now, "unreachable", identity) || recordHostSweepFailure(key, now, "unreachable", identity) {
		t.Fatal("failure must be reported once")
	}
	if !hostSweepIdentityBlocked(key) {
		t.Fatal("missing identity did not block retry")
	}
	if err := os.WriteFile(identity, []byte("key"), 0600); err != nil {
		t.Fatal(err)
	}
	if hostSweepIdentityBlocked(key) || hostIsBackedOff(key, now) {
		t.Fatal("restored identity did not clear gate and backoff")
	}
	if !recordHostSweepFailure(key, now, "unreachable", "") || !recordHostSweepFailure(key, now, "different", "") {
		t.Fatal("recovery or different error must be reported")
	}
	clearHostSweepBackoff(key)
	if !recordHostSweepFailure(key, now, "different", "") {
		t.Fatal("success must reset reporting")
	}
}

func TestHostSweepWaitsForMissingIdentity(t *testing.T) {
	if !hostCacheInIsolatedStore(t, "MJ_HOST_SWEEP_IDENTITY_CHILD") {
		return
	}
	installIsolatedWriter(t)
	clearHostSweepBackoffForTest()
	now := time.Now()
	identity := filepath.Join(t.TempDir(), "identity")
	locator := hostCacheSSHBare(core.SshTarget{Destination: "identity.example", SSHArgs: []string{"-i", identity}}, "/work", nil)
	_, err := store.RecordHostSnapshotCacheEntry("identity-session", HostCacheKey(locator), "sha", "/cache/archive", core.FormatChronoRFC3339(now.Add(-49*time.Hour)))
	requireNoError(t, err)
	hosts := newSweepHosts(t)
	hosts.setFailing("identity.example", true)
	sweep := func(at time.Time) { SweepExpiredHostSnapshotCache(hosts, at, func() bool { return false }) }
	sweep(now)
	sweep(now.Add(2 * time.Hour))
	if got := hosts.callsTo("identity.example"); got != 1 {
		t.Fatalf("calls while key absent = %d", got)
	}
	if leftoverRows(t, "identity-session") != 1 {
		t.Fatal("failed cleanup discarded row")
	}
	requireNoError(t, os.WriteFile(identity, []byte("key"), 0600))
	hosts.setFailing("identity.example", false)
	sweep(now.Add(2 * time.Hour))
	if hosts.callsTo("identity.example") != 2 || leftoverRows(t, "identity-session") != 0 {
		t.Fatal("restored key did not retry and remove row")
	}
}
