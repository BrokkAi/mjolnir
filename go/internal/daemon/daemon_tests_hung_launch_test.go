// Port of mj-daemon/src/daemon/tests.rs, lines 8758-9071 (dmn-t): launches
// whose target commands hang, with `process_is_running` and
// `held_command_pids`. Linux only, as in Rust.

package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/profilecatalog"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// processIsRunning is `process_is_running`: whether pid names a live process.
// A zombie has already died; only its parent has not collected it yet.
func processIsRunning(pid uint32) bool {
	stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return false
	}
	// The state follows the parenthesised command name, which may itself
	// contain spaces or parentheses.
	text := string(stat)
	end := strings.LastIndex(text, ")")
	if end < 0 {
		return false
	}
	fields := strings.Fields(text[end+1:])
	return len(fields) > 0 && fields[0] != "Z" && fields[0] != "X"
}

// heldCommandPIDs is `held_command_pids`: every process id the held stand-in
// has recorded in directory.
func heldCommandPIDs(t *testing.T, directory string) []uint32 {
	t.Helper()
	entries, err := os.ReadDir(directory)
	if err != nil {
		t.Fatal(err)
	}
	var pids []uint32
	for _, entry := range entries {
		if pid, err := strconv.ParseUint(entry.Name(), 10, 32); err == nil {
			pids = append(pids, uint32(pid))
		}
	}
	return pids
}

// Session launches whose target commands hang must leave the daemon serving
// other requests, and stopping them must end those commands.
//
// The runtime has two async worker threads and four launches hang in their
// harness preflight, a real child process that waits for a file. A daemon
// that waits for target commands on its async workers stops answering once
// two of them hang. A watchdog thread releases the commands if the daemon
// stalls, so that implementation fails the timing assertions instead of
// hanging the suite.
//
// Hard-won: 34e86406: hung lifecycle subprocesses exhausted async workers and blocked cancellation.
func TestHungLaunchCommandsLeaveTheDaemonServingAndEndWhenCancelled(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the Rust test is Linux only")
	}
	const child = "MJ_TEST_HUNG_LAUNCH_COMMANDS"
	const bound = 5 * time.Second
	if _, isChild := os.LookupEnv(child); !isChild {
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(daemonTestsModule, t.Name())).
			Env(child, "1").
			Env("MJ_INSTANCE", "hung-launch-commands").
			Env("MJ_WORKER_BINARY", core.FakeWorkerDispatcher()).
			IsolatedStore(t.TempDir()))
		return
	}
	previousLogger := slog.Default()
	logs := &lifecycleLogBuffer{}
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previousLogger) })
	// The Rust runtime has two async worker threads.
	previousProcs := runtime.GOMAXPROCS(2)
	t.Cleanup(func() { runtime.GOMAXPROCS(previousProcs) })
	installIsolatedWriter(t)
	root := t.TempDir()
	tools := filepath.Join(root, "tools")
	held := filepath.Join(root, "held")
	release := filepath.Join(root, "release")
	project := filepath.Join(root, "project")
	home := filepath.Join(root, "codex-home")
	for _, directory := range []string{tools, held, project, home} {
		if err := os.MkdirAll(directory, 0o777); err != nil {
			t.Fatal(err)
		}
	}
	core.InstallFakeCommand(tools, "node", "#!/bin/sh\nexit 0\n")
	// Every launch's preflight runs npm, which records its process id and
	// waits for the release file.
	core.InstallFakeCommand(tools, "npm", fmt.Sprintf(
		"#!/bin/sh\necho > '%s/'$$\nwhile [ ! -e '%s' ]; do /bin/sleep 0.05; done\nexit 0\n", held, release))
	// Rust's `Release` guard writes the release file when the test ends, so
	// no hung command outlives it.
	t.Cleanup(func() { _ = os.WriteFile(release, nil, 0o666) })
	finished := make(chan struct{})
	watchdogEnded := make(chan struct{})
	go func() {
		defer close(watchdogEnded)
		select {
		case <-finished:
		case <-time.After(30 * time.Second):
			_ = os.WriteFile(release, nil, 0o666)
		}
	}()
	var finishOnce bool
	endWatchdog := func() {
		if !finishOnce {
			finishOnce = true
			close(finished)
		}
		<-watchdogEnded
	}
	t.Cleanup(endWatchdog)

	config := core.DefaultConfig()
	profile := core.NewHarnessProfile(core.HarnessKindCodex, home)
	profile.Environment = core.EnvironmentFromMap(map[string]string{"PATH": tools})
	config.Profiles["codex"] = profile
	config.Targets["localhost"] = core.TargetTemplateLocalBare{}
	if err := config.Save(); err != nil {
		t.Fatal(err)
	}
	workspace, err := store.CreateWorkspace("Hung launches")
	if err != nil {
		t.Fatal(err)
	}
	project, err = core.EvalSymlinks(project)
	if err != nil {
		t.Fatal(err)
	}
	state := testRuntimeStateLoadingTheStore(t)
	// Hard-won: 5e70f76a1: admission fixtures omitted the serving profile catalog.
	state.profileCatalog.Set(profilecatalog.NewProfileCatalog(t.Context()))
	metadata := testMetadata(netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), 0))
	shutdown, cancelShutdown := context.WithCancel(t.Context())
	defer cancelShutdown()
	create := func(title string) client.CreateSessionRequest {
		worktree := false
		return client.CreateSessionRequest{

			OracleChoice:          nil,
			RememberLaunchChoices: true,
			RememberContainerSize: true,
			Review:                nil,
			NoProjectMemory:       false,
			NoGithubEvents:        false,
			NoGithubCredentials:   false,
			NotificationsIgnored:  false,
			CreateManagedWorktree: &worktree,
			At:                    nil,
			Branch:                nil,
			Base:                  nil,
			NoLaterHistory:        false,
			Subagents:             nil,
			InitialPrompt:         nil,
			WorkspaceID:           workspace.ID,
			ProfileID:             "codex",
			Provider:              nil,
			BundleID:              "project",
			ProjectDirectory:      &project,
			TargetTemplateID:      "localhost",
			AdditionalMounts:      []core.AdditionalMount{},
			ResourceAllocation:    nil,
			Title:                 title,
			SessionTitleOverride:  nil,
		}
	}
	registered := func(request client.CreateSessionRequest) string {
		t.Helper()
		reply, err := state.startCreateSession(t.Context(), request)
		if err != nil {
			t.Fatal(err)
		}
		return reply.Session.ID
	}
	waitForHeld := func(count int) {
		t.Helper()
		deadline := time.Now().Add(bound)
		for len(heldCommandPIDs(t, held)) < count {
			if time.Now().After(deadline) {
				t.Fatalf("only %d of %d launches reached their preflight", len(heldCommandPIDs(t, held)), count)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	runningHeld := func() int {
		count := 0
		for _, pid := range heldCommandPIDs(t, held) {
			if processIsRunning(pid) {
				count++
			}
		}
		return count
	}

	started := time.Now()
	var sessions []string
	for _, title := range []string{"first", "second", "third"} {
		sessions = append(sessions, registered(create(title)))
	}
	waitForHeld(3)
	// Three commands hang on a runtime with two async workers. An unrelated
	// request and another launch are still answered.
	reply, err := handleAction(t.Context(), client.DaemonActionPing{}, &metadata, state, shutdown)
	if err != nil {
		t.Fatal(err)
	}
	if _, pong := reply.(client.DaemonReplyPong); !pong {
		t.Fatalf("ping answered %#v", reply)
	}
	sessions = append(sessions, registered(create("fourth")))
	waitForHeld(4)
	if elapsed := time.Since(started); elapsed >= bound {
		t.Fatalf("the daemon stalled behind hung launch commands for %v", elapsed)
	}
	if _, err := os.Stat(release); err == nil {
		t.Fatal("the watchdog had to release the hung commands")
	}

	// Cancelling one launch kills its command, and that launch reports the
	// cancellation while the others keep waiting.
	if before := runningHeld(); before != 4 {
		t.Fatalf("running held commands = %d, want 4", before)
	}
	cancelled := time.Now()
	api := startTestDashboardHTTPAPI(t, state)
	core.UpgradeGate().BeginDraining()
	if err := api.HTTP.CancelLifecycle(t.Context(), sessions[0]); err != nil {
		t.Fatal(err)
	}
	waitCtx, cancelWait := context.WithTimeout(t.Context(), bound)
	waitErr := api.HTTP.WaitCreateSession(waitCtx, sessions[0])
	waited := waitCtx.Err()
	cancelWait()
	if waited != nil {
		t.Fatalf("a cancelled launch finishes promptly: %v", waitErr)
	}
	if waitErr == nil {
		t.Fatal("a cancelled launch must not succeed")
	}
	var refusal client.DaemonRefusal
	if !errors.As(waitErr, &refusal) {
		t.Fatalf("a cancelled launch answers with a refusal, got %T: %v", waitErr, waitErr)
	}
	foundCancellation := false
	for _, line := range strings.Split(logs.String(), "\n") {
		if strings.Contains(line, "session_id="+sessions[0]) && strings.Contains(line, "level=DEBUG msg=\"lifecycle operation cancelled\"") {
			foundCancellation = true
		}
		if strings.Contains(line, "session_id="+sessions[0]) && (strings.Contains(line, "level=WARN") || strings.Contains(line, "level=ERROR")) {
			t.Errorf("unexpected warning or error: %s", line)
		}
	}
	if !foundCancellation {
		t.Fatalf("missing cancelled launch log:\n%s", logs.String())
	}
	core.UpgradeGate().ExpireDrainForTest()
	api.Stop(t)
	for runningHeld() > 3 {
		if time.Since(cancelled) >= bound {
			t.Fatal("the cancelled launch left its command running")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if running := runningHeld(); running != 3 {
		t.Fatalf("cancelling one launch ends exactly its command: %d running, want 3", running)
	}

	// Stopping the daemon cancels the rest the same way.
	stopping := time.Now()
	stopCtx, cancelStop := context.WithTimeout(t.Context(), shutdownForceExitTimeout)
	defer cancelStop()
	if err := state.cancelAndWaitLifecycles(stopCtx); err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(stopping); elapsed >= bound {
		t.Fatalf("stopping waited %v for hung commands", elapsed)
	}
	deadline := time.Now().Add(bound)
	for {
		var survivors []uint32
		for _, pid := range heldCommandPIDs(t, held) {
			if processIsRunning(pid) {
				survivors = append(survivors, pid)
			}
		}
		if len(survivors) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("stopping left hung commands running: %v", survivors)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := os.Stat(release); err == nil {
		t.Fatal("cancellation, not the release, ended them")
	}
	endWatchdog()
}
