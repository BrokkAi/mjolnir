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
// two of them hang.
//
// Nothing here measures speed. The commands hang until they are cancelled, so
// an answer that arrives while they still run did not wait for them. Only if
// hangGuard passes, which means the daemon stalled, are they released, and
// then the test fails instead of hanging the suite.
//
// Hard-won: 34e86406: hung lifecycle subprocesses exhausted async workers and blocked cancellation.
func TestHungLaunchCommandsLeaveTheDaemonServingAndEndWhenCancelled(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the Rust test is Linux only")
	}
	const child = "MJ_TEST_HUNG_LAUNCH_COMMANDS"
	const hangGuard = 2 * time.Minute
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
	// hangs. The daemon starts it in a process group of its own, which
	// killing this process does not end, so it also ends by itself once this
	// process or its directory is gone.
	core.InstallFakeCommand(tools, "npm", fmt.Sprintf(
		"#!/bin/sh\necho > '%[1]s/'$$\nwhile [ ! -e '%[2]s' ] && [ -d '%[1]s' ] && kill -0 %[3]d 2>/dev/null; do /bin/sleep 0.05; done\nexit 0\n",
		held, release, os.Getpid()))
	guard, endGuard := context.WithTimeout(t.Context(), hangGuard)
	defer endGuard()
	context.AfterFunc(guard, func() {
		if errors.Is(guard.Err(), context.DeadlineExceeded) {
			_ = os.WriteFile(release, nil, 0o666)
		}
	})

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
	// However the test ends, its launches end before the store and the
	// directories they use go. Joining them also means none starts a command
	// later. The release frees a launch that ignores its cancellation, so a
	// failed test does not wait for it. t.Context() is already cancelled here.
	t.Cleanup(func() {
		_ = os.WriteFile(release, nil, 0o666)
		ctx, cancel := context.WithTimeout(context.Background(), hangGuard)
		defer cancel()
		if err := state.cancelAndWaitLifecycles(ctx); err != nil {
			t.Errorf("stop the hung launches: %v", err)
		}
	})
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
		reply, err := state.startCreateSession(guard, request)
		if err != nil {
			t.Fatal(err)
		}
		return reply.Session.ID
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
	// waitForRunning waits until exactly count of the hung commands run.
	waitForRunning := func(count int, what string) {
		t.Helper()
		for runningHeld() != count {
			if guard.Err() != nil {
				t.Fatalf("%s: %d hung commands run, want %d", what, runningHeld(), count)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	// requireHeld fails unless count commands still hang. A command that has
	// ended never runs again, so one that runs now hung through every step
	// before this one.
	requireHeld := func(count int, what string) {
		t.Helper()
		if _, err := os.Stat(release); err == nil {
			t.Fatalf("%s only after the hung commands were released", what)
		}
		if running := runningHeld(); running != count {
			t.Fatalf("%s: %d hung commands run, want %d", what, running, count)
		}
	}

	var sessions []string
	for _, title := range []string{"first", "second", "third"} {
		sessions = append(sessions, registered(create(title)))
	}
	waitForRunning(3, "three launches reach their preflight")
	// Three commands hang on a runtime with two async workers. An unrelated
	// request and another launch are still answered.
	reply, err := handleAction(guard, client.DaemonActionPing{}, &metadata, state, shutdown)
	if err != nil {
		t.Fatal(err)
	}
	if _, pong := reply.(client.DaemonReplyPong); !pong {
		t.Fatalf("ping answered %#v", reply)
	}
	requireHeld(3, "the ping was answered")
	sessions = append(sessions, registered(create("fourth")))
	waitForRunning(4, "the fourth launch reaches its preflight")
	requireHeld(4, "the fourth launch reached its preflight")

	// Cancelling one launch kills its command, and that launch reports the
	// cancellation while the others keep waiting.
	api := startTestDashboardHTTPAPI(t, state)
	core.UpgradeGate().BeginDraining()
	result := withOwner(state, func(owner *runtimeStateOwner) lifecycleWatch { return owner.lifecycle[sessions[0]].result.Clone() })
	defer result.Close()
	if err := api.HTTP.CancelLifecycle(guard, sessions[0]); err != nil {
		t.Fatal(err)
	}
	waitErr := api.HTTP.WaitCreateSession(guard, sessions[0])
	if guard.Err() != nil {
		t.Fatalf("a cancelled launch must finish: %v", waitErr)
	}
	if waitErr == nil {
		t.Fatal("a cancelled launch must not succeed")
	}
	var refusal client.DaemonRefusal
	if !errors.As(waitErr, &refusal) {
		t.Fatalf("a cancelled launch answers with a refusal, got %T: %v", waitErr, waitErr)
	}
	// The stored create outcome can precede the lifecycle outcome log.
	if _, err := runtimeStateWaitLifecycleResult(guard, result); err == nil || guard.Err() != nil {
		t.Fatalf("lifecycle result error = %v, guard error = %v", err, guard.Err())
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
	waitForRunning(3, "cancelling one launch ends exactly its command")
	requireHeld(3, "the cancelled launch finished")

	// Stopping the daemon cancels the rest the same way.
	// The join must finish before the shutdown watchdog forces the exit.
	stopCtx, cancelStop := context.WithTimeout(guard, shutdownForceExitTimeout)
	defer cancelStop()
	if err := state.cancelAndWaitLifecycles(stopCtx); err != nil {
		t.Fatal(err)
	}
	waitForRunning(0, "stopping ends every hung command")
	requireHeld(0, "stopping ended the hung commands")
}
