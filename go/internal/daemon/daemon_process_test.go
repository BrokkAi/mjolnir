// Port of the tests of mj-daemon/src/daemon/process.rs (the top-level
// `session_mirror_sweep_*` tests and the inline `tests` module) and of the
// tests of mj-daemon/src/daemon/tests.rs that exercise functions of
// process.rs.

package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// Hard-won: eab52bc12e: the watchdog exited before the queued diagnostic reached the daemon log.
func TestShutdownWatchdogNamesBlockedWriterBeforeExit(t *testing.T) {
	const child = "MJ_TEST_SHUTDOWN_WATCHDOG"
	if os.Getenv(child) == "" {
		root := t.TempDir()
		output, err := targets.NewIsolatedTest(t.Name()).IsolatedStore(root).Env(child, "1").Output()
		if err != nil {
			t.Fatal(err)
		}
		const want = "shut down database writer"
		if output.Status.ExitCode() != 1 || !strings.Contains(string(output.Stderr), want) {
			t.Fatalf("watchdog exit: %v\n%s\n%s", output.Status, output.Stdout, output.Stderr)
		}
		logs, err := filepath.Glob(filepath.Join(root, "data", "logs", "mj-daemon-*.log"))
		if err != nil || len(logs) != 1 {
			t.Fatalf("daemon logs: %v, %v", logs, err)
		}
		data, err := os.ReadFile(logs[0])
		if err != nil || !strings.Contains(string(data), want) {
			t.Fatalf("missing shutdown step in daemon log: %v\n%s", err, data)
		}
		return
	}
	synctest.Test(t, func(t *testing.T) {
		if _, err := client.StartControllerLog("daemon-run", client.ProcessKindDaemon); err != nil {
			t.Fatal(err)
		}
		writer := store.InstallIsolatedTestWriter()
		held := make(chan struct{})
		go func() {
			_, _ = store.DatabaseWriterExecute(writer.Writer(), "hold until exit", func(*store.Connection) (struct{}, error) {
				close(held)
				select {}
			})
		}()
		<-held
		var epilogue epilogueClock
		epilogue.start(nil)
		epilogue.stopWriter(writer, &async.Result[struct{}]{})
		t.Fatal("shutdown returned before finishing an accepted write")
	})
}

func TestSessionMirrorSweepKeepsReferencedBuilds(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"keep", "old", core.SessionMirrorLiveDir} {
		if err := os.MkdirAll(filepath.Join(dir, "session", name), 0o777); err != nil {
			t.Fatal(err)
		}
	}
	started := time.Now().Add(time.Second)
	if err := os.MkdirAll(filepath.Join(dir, "orphan/live"), 0o777); err != nil {
		t.Fatal(err)
	}
	sessions := map[string]struct{}{"session": {}}
	referenced := map[mirrorBuild]struct{}{{"session", "keep"}: {}}
	if _, err := sweepSessionMirrors(dir, started, sessions, referenced, newCancellationToken(context.Background())); err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "orphan")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the orphan session survived: %v", err)
	}
	for path, wantKept := range map[string]bool{"session/keep": true, "session/old": false, "session/live": true} {
		_, err := os.Stat(filepath.Join(dir, path))
		if wantKept && err != nil {
			t.Fatalf("%s was removed: %v", path, err)
		}
		if !wantKept && !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s survived: %v", path, err)
		}
	}
}

func TestSessionMirrorSweepStopsAndResumesLargeOrphanRemoval(t *testing.T) {
	dir := t.TempDir()
	orphan := filepath.Join(dir, "orphan")
	if err := os.Mkdir(orphan, 0o777); err != nil {
		t.Fatal(err)
	}
	for index := 0; index < 20_000; index++ {
		if err := os.WriteFile(filepath.Join(orphan, leftPad(index, 5)), []byte("mirror data"), 0o666); err != nil {
			t.Fatal(err)
		}
	}
	started := time.Now().Add(time.Second)
	sessions := map[string]struct{}{}
	referenced := map[mirrorBuild]struct{}{}
	cancellation := newCancellationToken(context.Background())
	type swept struct {
		done bool
		err  error
	}
	sweep := core.SpawnBlocking(func() swept {
		done, err := sweepSessionMirrors(dir, started, sessions, referenced, cancellation)
		return swept{done, err}
	})
	remainingEntries := func() int {
		directory, err := os.Open(orphan)
		if err != nil {
			t.Fatal(err)
		}
		defer directory.Close()
		names, err := directory.Readdirnames(-1)
		if err != nil {
			t.Fatal(err)
		}
		return len(names)
	}

	deadline := time.Now().Add(5 * time.Second)
	for {
		if remainingEntries() < 20_000 {
			cancelToken(cancellation)
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("sweep should begin removing the orphan promptly")
		}
		runtime.Gosched()
	}
	result, joinErr := sweep.Join(context.Background())
	if joinErr != nil {
		t.Fatalf("sweep task: %v", joinErr)
	}
	if result.err != nil {
		t.Fatalf("sweep: %v", result.err)
	}
	if result.done {
		t.Fatal("a cancelled sweep reported that it finished")
	}
	if _, err := os.Stat(orphan); err != nil {
		t.Fatalf("the orphan is gone: %v", err)
	}
	if remainingEntries() == 0 {
		t.Fatal("cancellation should leave part of the tree")
	}

	// The next daemon resumes it, with its own start time. The partial removal
	// changed the orphan's modification time, so on a slow machine the first
	// start time would call it new.
	started = time.Now().Add(time.Second)
	finished, err := sweepSessionMirrors(dir, started, map[string]struct{}{}, map[mirrorBuild]struct{}{}, newCancellationToken(context.Background()))
	if err != nil {
		t.Fatalf("resumed sweep: %v", err)
	}
	if !finished {
		t.Fatal("the resumed sweep did not finish")
	}
	if _, err := os.Stat(orphan); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the orphan survived the resumed sweep: %v", err)
	}
}

// leftPad is `format!("{index:05}")`.
func leftPad(index int, width int) string {
	text := strconv.Itoa(index)
	if len(text) < width {
		text = strings.Repeat("0", width-len(text)) + text
	}
	return text
}

func TestUnusableLaunchSidecarDoesNotBlockStartupOrShutdown(t *testing.T) {
	sidecar := filepath.Join(t.TempDir(), "daemon-launch")
	if err := os.Mkdir(sidecar, 0o777); err != nil {
		t.Fatal(err)
	}
	id := strings.Repeat("a", 64)
	for _, launchID := range []*string{nil, &id} {
		if err := updateDaemonLaunchSidecar(sidecar, launchID, nil); err == nil {
			t.Fatalf("updating an unusable sidecar succeeded (launch id %v)", launchID)
		}
		maintainDaemonLaunchSidecar(sidecar, launchID, nil)
		if info, err := os.Stat(sidecar); err != nil || !info.IsDir() {
			t.Fatalf("the unusable sidecar changed: %v %v", info, err)
		}
	}
}

func TestUntrackedDaemonRetiresPredecessorLaunchSidecar(t *testing.T) {
	sidecar := filepath.Join(t.TempDir(), "daemon-launch")
	predecessor := core.DaemonLaunch{Pid: 42, LaunchID: strings.Repeat("a", 64), LogFile: nil}
	body, err := core.SerdeJSON(predecessor)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sidecar, body, 0o666); err != nil {
		t.Fatal(err)
	}
	if err := updateDaemonLaunchSidecar(sidecar, nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(sidecar); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the predecessor's sidecar survived: %v", err)
	}
	if err := updateDaemonLaunchSidecar(sidecar, nil, nil); err != nil {
		t.Fatal(err)
	}
	nextID := strings.Repeat("b", 64)
	logFile := "mj-daemon-20261106T163501.626Z-42.log"
	if err := updateDaemonLaunchSidecar(sidecar, &nextID, &logFile); err != nil {
		t.Fatal(err)
	}
	var next core.DaemonLaunch
	written, err := os.ReadFile(sidecar)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(written, &next); err != nil {
		t.Fatal(err)
	}
	if next.Pid != uint32(os.Getpid()) {
		t.Fatalf("pid = %d, want %d", next.Pid, os.Getpid())
	}
	if next.LaunchID != nextID {
		t.Fatalf("launch id = %q, want %q", next.LaunchID, nextID)
	}
	if next.LogFile == nil || *next.LogFile != logFile {
		t.Fatalf("log file = %v, want %q", next.LogFile, logFile)
	}
	maintainDaemonLaunchSidecar(sidecar, nil, nil)
	if _, err := os.Stat(sidecar); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the retired sidecar survived: %v", err)
	}
}

// Hard-won: #1383: a service finishing on cancellation made clean daemon shutdown fail.
func TestServiceCompletionSelectedBeforeShutdownIsNotUnexpected(t *testing.T) {
	cancellation := newCancellationToken(context.Background())
	task := core.Spawn(func() async.Result[struct{}] {
		<-cancellation.Done()
		return async.Result[struct{}]{}
	})
	cancelToken(cancellation)
	// Both select branches must be ready. Force the service branch to win,
	// reproducing the daemon's losing order without scheduler timing.
	<-task.Done()
	outcome := async.Result[struct{}]{Err: errors.New("outcome was never recorded")}
	if err := superviseService(t.Context(), task, &outcome, cancellation, "GitHub watch service"); err != nil {
		t.Fatalf("a service that completed on cancellation was unexpected: %v", err)
	}
	if outcome.Err != nil {
		t.Fatalf("outcome = %v, want success", outcome.Err)
	}
}

func TestServiceCompletionWhileServingIsUnexpected(t *testing.T) {
	cancellation := newCancellationToken(context.Background())
	task := core.Spawn(func() async.Result[struct{}] { return async.Result[struct{}]{} })
	outcome := async.Result[struct{}]{Err: errors.New("outcome was never recorded")}
	err := superviseService(t.Context(), task, &outcome, cancellation, "GitHub watch service")
	if err == nil {
		t.Fatal("a service that stopped while serving was accepted")
	}
	if err.Error() != "GitHub watch service stopped unexpectedly" {
		t.Fatalf("error = %q", err)
	}
	if outcome.Err != nil {
		t.Fatalf("outcome = %v, want success", outcome.Err)
	}
}

func TestServiceFailureDuringShutdownIsPreservedForCleanup(t *testing.T) {
	cancellation := newCancellationToken(context.Background())
	task := core.Spawn(func() async.Result[struct{}] {
		<-cancellation.Done()
		return async.Result[struct{}]{Err: errors.New("service cleanup failed")}
	})
	cancelToken(cancellation)
	outcome := async.Result[struct{}]{}
	if err := superviseService(t.Context(), task, &outcome, cancellation, "GitHub watch service"); err != nil {
		t.Fatalf("supervise: %v", err)
	}
	daemonOutcome := async.Result[struct{}]{}
	recordDaemonCleanup(&daemonOutcome, "join GitHub watch service", outcome)
	if daemonOutcome.Err == nil {
		t.Fatal("the service's failure was dropped")
	}
	if !strings.Contains(daemonOutcome.Err.Error(), "service cleanup failed") {
		t.Fatalf("error = %q does not carry the service's failure", daemonOutcome.Err)
	}
}

func TestAPIListenAddressRejectsNonLoopbackOutsideContainer(t *testing.T) {
	host := client.DaemonPlacement{Kind: client.DaemonPlacementKindHost}
	canonical := func(address string) string { return netip.MustParseAddrPort(address).String() }
	for _, test := range []struct {
		override *string
		want     string
	}{
		{nil, canonical("127.0.0.1:0")},
		{ptr("127.0.0.1:4123"), canonical("127.0.0.1:4123")},
		{ptr("[::1]:4123"), canonical("[::1]:4123")},
	} {
		got, err := parseAPIListenAddress(test.override, &host)
		if err != nil {
			t.Fatalf("parse %v: %v", test.override, err)
		}
		if got != test.want {
			t.Fatalf("parse %v = %q, want %q", test.override, got, test.want)
		}
	}
	_, err := parseAPIListenAddress(ptr("0.0.0.0:4123"), &host)
	if err == nil || !strings.Contains(err.Error(), "loopback address") {
		t.Fatalf("a non-loopback address outside a container: %v", err)
	}

	container := client.DaemonPlacement{Kind: client.DaemonPlacementKindContainer, Name: "mjolnir-daemon", Runtime: nil}
	got, err := parseAPIListenAddress(ptr("0.0.0.0:4123"), &container)
	if err != nil {
		t.Fatal(err)
	}
	if got != canonical("0.0.0.0:4123") {
		t.Fatalf("container address = %q", got)
	}
}

func ptr[T any](value T) *T { return &value }

func TestStartupSelectsEveryRecordThatIsOnlyATombstone(t *testing.T) {
	state := core.NewStateState()
	for _, session := range []core.SessionRecord{
		runtimeTestSession("lost", "workspace", core.SessionStateLost),
		runtimeTestSession("data-loss", "workspace", core.SessionStateDestroyedWithDataLoss),
		runtimeTestSession("stopped", "workspace", core.SessionStateStopped),
		runtimeTestSession("running", "workspace", core.SessionStateRunning),
		runtimeTestSession("failed", "workspace", core.SessionStateError),
	} {
		state.Sessions.Insert(session.ID, session)
	}
	remote := runtimeTestSession("legacy", "workspace", core.SessionStateLost)
	remote.Target = core.TargetLocatorSshBare{Host: "removed.example.test", Workspace: "/workspace"}
	state.Sessions.Insert(remote.ID, remote)
	remote.ID = "confirmed"
	remote.PlacementLoss = core.SessionFailureTargetMissing
	state.Sessions.Insert(remote.ID, remote)
	state.Subagents.Insert("running", core.SubagentMetadata{ChildSessionID: "running", ParentSessionID: "lost"})
	loaded := controller.Controller{Config: core.DefaultConfig(), State: state}

	got := tombstoneSessionIDs(&loaded)
	slices.Sort(got)
	want := []string{"confirmed", "data-loss"}
	if !slices.Equal(got, want) {
		t.Fatalf("tombstones = %v, want %v", got, want)
	}
}

// A discard that fails records its own failure over the one that confirmed
// the target missing. The store's record of that loss, not the current
// failure text, still says the remote record is only a tombstone. A loss
// decided from configuration and a record with a recovery copy stay.
func TestConfirmedMissingTargetStaysATombstoneAfterALaterFailure(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	for _, id := range []string{"confirmed", "recoverable", "removed-host"} {
		session := runtimeTestSession(id, core.DefaultWorkspaceID, core.SessionStateRunning)
		session.Target = core.TargetLocatorSshBare{Host: "gone.example.test", Workspace: "/workspace/" + id}
		if id == "removed-host" {
			session.State = core.SessionStateLost
			session.SetLastFailure(core.SessionFailureHostRemoved, "Session target was removed from configuration")
		}
		resumeSaveSession(t, &session)
	}
	for _, id := range []string{"confirmed", "recoverable"} {
		state, changed, err := store.MarkSessionTargetMissing(id, "managed target is missing", "2026-12-27T00:00:01Z")
		resumeMust(t, err)
		if !changed || state != core.SessionStateLost {
			t.Fatalf("marking %s missing = %v (changed %v), want Lost", id, state, changed)
		}
	}
	_, err := store.PublishGeneration("recoverable", 1, 1, "build", store.MirrorManifestSHA256([]byte("{}")), false)
	resumeMust(t, err)
	loaded, err := controller.ControllerLoad()
	resumeMust(t, err)
	for _, id := range []string{"confirmed", "recoverable", "removed-host"} {
		if _, err := loaded.RecordFailedClose(id, core.SessionFailureDestruction, core.SessionFailureDestruction.PrefixWords(), nil); err != nil {
			t.Fatal(err)
		}
	}
	loaded, err = controller.ControllerLoad()
	resumeMust(t, err)
	if confirmed := loaded.State.Sessions.GetShared("confirmed"); confirmed.State != core.SessionStateLost || confirmed.FailureKind() != core.SessionFailureDestruction {
		t.Fatalf("after the failed discard: state %s, failure %q", confirmed.State, confirmed.FailureKind())
	}
	got := tombstoneSessionIDs(&loaded)
	slices.Sort(got)
	if want := []string{"confirmed"}; !slices.Equal(got, want) {
		t.Fatalf("tombstones = %v, want %v", got, want)
	}
}
