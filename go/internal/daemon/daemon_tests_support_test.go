// Helpers of mj-daemon/src/daemon/tests.rs that the inline test modules of
// attention.rs, feed.rs and verdicts.rs and the turn-status corpus test use
// (ported by dmn-u04 for the later daemon test units to reuse). Rust's
// `runtime_test_session` and `runtime_test_subagent` are in
// daemon_close_workspace_test.go.

package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// daemonTestsModule is `module_path!()` of daemon/tests.rs.
const daemonTestsModule = "mj_daemon::daemon::tests"

// isolatedTestStore is `isolated_test_store`: it runs the calling test alone
// in an exact child with its own store, and reports whether the caller is
// that child, holding the child's database writer (the caller returns when it
// is not). The writer goes when the test ends.
func isolatedTestStore(t *testing.T, module string) bool {
	t.Helper()
	const key = "MJ_TEST_DURABLE_STARTUP"
	if os.Getenv(key) == "" {
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(module, t.Name())).
			Env(key, "1").
			IsolatedStore(t.TempDir()))
		return false
	}
	writer := store.InstallIsolatedTestWriter()
	t.Cleanup(func() {
		if err := writer.Shutdown(); err != nil {
			t.Errorf("shut the isolated writer down: %v", err)
		}
	})
	return true
}

// startupPromptTestStore is `startup_prompt_test_store`.
func startupPromptTestStore(t *testing.T) bool {
	t.Helper()
	return isolatedTestStore(t, daemonTestsModule)
}

// unstartedLocalBareRoot is the worker root of a local bare session that a
// test records but never starts: nothing is read or written under it, but it
// must be absolute on this machine, as every local bare worker root is.
func unstartedLocalBareRoot(sessionID string) string {
	return core.LocalPathFixture("/workers/" + sessionID)
}

// skipWhenUnported skips the test when body reaches a stub of a unit that has
// not landed yet (its panic starts with "unported: "). A stub reached on a
// goroutine other than the caller's cannot be caught here. The skip ends by
// itself once that unit fills the body in.
func skipWhenUnported(t *testing.T, body func()) {
	t.Helper()
	defer func() {
		recovered := recover()
		if recovered == nil {
			return
		}
		if message, ok := recovered.(string); ok && strings.HasPrefix(message, "unported: ") {
			t.Skipf("needs %s (not yet ported)", strings.TrimPrefix(message, "unported: "))
			return
		}
		panic(recovered)
	}()
	body()
}

// runtimeTestConfig is `runtime_test_config`: the configuration matching the
// records `runtimeTestSession` produces.
func runtimeTestConfig() core.Config {
	config := core.DefaultConfig()
	config.Profiles["codex"] = core.NewHarnessProfile(core.HarnessKindCodex, "/home/dev/.codex")
	config.Targets["local"] = core.TargetTemplateLocalBare{}
	local := "/workspace/project"
	config.Bundles["project"] = core.ProjectBundle{
		PrimaryRepo: "main",
		Repositories: []core.ProjectRepository{{
			ID:          "main",
			Local:       &local,
			Destination: ".",
		}},
	}
	return config
}

// isolateTestStore gives the test its own data and configuration directories,
// so a RuntimeState built in it (whose review host and lifecycle tasks open
// the store) never touches the instance this shell exports. A child started
// by isolateRuntimeFeedTest already has its own store. The directory is not
// t.TempDir: a daemon task may still be writing into it as the test ends.
func isolateTestStore(t *testing.T) {
	t.Helper()
	if os.Getenv("MJ_TEST_RUNTIME_FEED_ISOLATED") != "" {
		return
	}
	root, err := os.MkdirTemp("", "daemon-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	t.Setenv("MJ_DATA_DIR", filepath.Join(root, "data"))
	t.Setenv("MJ_CONFIG_DIR", filepath.Join(root, "config"))
}

// testControllerLoader is `empty_test_controller`.
func testControllerLoader() (controller.Controller, error) {
	return controller.Controller{Config: core.DefaultConfig(), State: core.NewStateState()}, nil
}

// testRuntimeState is `test_runtime_state`. It skips the test while the
// worker upgrade coordinator it needs is a stub.
func testRuntimeState(t *testing.T) *RuntimeState {
	t.Helper()
	return testRuntimeStateWith(t, controller.Controller{Config: core.DefaultConfig(), State: core.NewStateState()})
}

// testRuntimeStateWith is `test_runtime_state_with`.
func testRuntimeStateWith(t *testing.T, controllerArg controller.Controller) *RuntimeState {
	t.Helper()
	var state *RuntimeState
	skipWhenUnported(t, func() {
		remote, err := sessionruntime.SpawnRemoteSessionManager(t.Context())
		if err != nil {
			t.Fatalf("remote manager: %v", err)
		}
		t.Cleanup(remote.Shutdown.Close)
		recovery := remote.Control.SessionGate
		upgrades := WorkerUpgradeCoordinatorSpawn(remote.Control, recovery)
		state = runtimeStateNewWithControllerLoader(
			remote.Control, controllerArg, recovery, upgrades.Observer(), nil, testControllerLoader,
		)
	})
	return state
}

// testRuntimeStateHolding is `test_runtime_state_holding`.
func testRuntimeStateHolding(t *testing.T, state core.StateState) *RuntimeState {
	t.Helper()
	return testRuntimeStateWith(t, controller.Controller{Config: core.DefaultConfig(), State: state})
}

// testRemoteManager is `TestRemoteManager`: a remote session manager whose
// requests the test answers itself.
type testRemoteManager struct {
	t         *testing.T
	control   sessionruntime.SessionManagerControl
	requests  *sessionruntime.RemoteSessionRequests
	publisher sessionruntime.RemoteSessionPublisher
	// stoppedTasks are the background tasks the daemon asked a worker to
	// stop, in order.
	stoppedTasks []string
	shutdown     *sessionruntime.SessionManagerShutdown
	targets      *async.WatchSender[[]sessiontypes.RelaySessionTarget]
}

// newTestRemoteManager is `TestRemoteManager::for_sessions`: the first
// session is the one the tests wait on.
func newTestRemoteManager(t *testing.T, sessionIDs ...string) *testRemoteManager {
	t.Helper()
	channels, err := sessionruntime.SpawnRemoteSessionManager(t.Context())
	if err != nil {
		t.Fatalf("remote manager: %v", err)
	}
	t.Cleanup(channels.Shutdown.Close)
	relayTargets := make([]sessiontypes.RelaySessionTarget, 0, len(sessionIDs))
	for _, id := range sessionIDs {
		relayTargets = append(relayTargets, sessiontypes.RelaySessionTarget{
			SessionID: id,
			Spec:      core.NewCommandSpec("true", nil),
		})
	}
	channels.Targets.SendReplace(relayTargets)
	manager := &testRemoteManager{
		t:         t,
		control:   channels.Control,
		requests:  channels.Requests,
		publisher: channels.Publisher,
		shutdown:  channels.Shutdown,
		targets:   channels.Targets,
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	for _, id := range sessionIDs {
		if err := manager.publisher.Publish(ctx, id, client.ManagedSessionView{}); err != nil {
			t.Fatalf("publish test session view: %v", err)
		}
		if _, err := manager.control.WaitForSession(ctx, id, 5*time.Second); err != nil {
			t.Fatalf("remote manager creates test session %s: %v", id, err)
		}
	}
	// Rust's manager keeps no `updates` receiver, so a session update
	// published later finds the feed closed and holds no daemon handoff
	// admission.
	for {
		if _, ok := channels.Updates.TryRecv(); !ok {
			break
		}
	}
	channels.Updates.Wake.Close()
	return manager
}

// testRuntimeStateWithManager is `test_runtime_state_with_manager`.
func testRuntimeStateWithManager(t *testing.T, manager *testRemoteManager) *RuntimeState {
	t.Helper()
	var state *RuntimeState
	skipWhenUnported(t, func() {
		recovery := manager.control.SessionGate
		upgrades := WorkerUpgradeCoordinatorSpawn(manager.control, recovery)
		state = runtimeStateNewWithControllerLoader(
			manager.control,
			controller.Controller{Config: core.DefaultConfig(), State: core.NewStateState()},
			recovery, upgrades.Observer(), nil, testControllerLoader,
		)
		// Rust's `test_runtime_state_with_live_upgrade` follows the committed
		// state of the child's own store in a durable-startup test.
		if os.Getenv("MJ_TEST_DURABLE_STARTUP") != "" {
			committed, err := store.SubscribeCommittedState()
			if err != nil {
				t.Fatalf("subscribe to the committed state: %v", err)
			}
			state.committed = committed
		}
	})
	return state
}

// acceptedSubmission is one command `answerSubmissions` accepted: the session
// it went to, its command id and the command.
type acceptedSubmission struct {
	sessionID string
	commandID string
	command   core.RelayCommand
}

// answerSubmissions is `TestRemoteManager::answer_submissions`: the first
// submissions fail with failures, in order, before the worker accepts
// anything. It returns every submission once none arrives for 300 ms; run it
// beside the call under test, which waits for each acceptance.
func (m *testRemoteManager) answerSubmissions(failures []client.SubmitFailure) []acceptedSubmission {
	m.t.Helper()
	return m.answerSubmissionsUntil(failures, nil)
}

// answerSubmissionsUntil is answerSubmissions, but it keeps waiting while done
// is open: a call that needs more than the 300 ms quiet period before it
// submits (a slow database write on Windows, for example) must still have its
// submission answered instead of being left blocked on a reply that will
// never come. Once done is closed, it returns after the quiet period.
func (m *testRemoteManager) answerSubmissionsUntil(failures []client.SubmitFailure, done <-chan struct{}) []acceptedSubmission {
	m.t.Helper()
	var accepted []acceptedSubmission
	for {
		ctx, cancel := context.WithTimeout(m.t.Context(), 300*time.Millisecond)
		request, ok := m.requests.Recv(ctx)
		cancel()
		if !ok {
			if done == nil {
				return accepted
			}
			select {
			case <-done:
				return accepted
			default:
				continue
			}
		}
		switch request := request.(type) {
		case sessionruntime.RemoteSessionRequestSubmit:
			reply := sessionruntime.ClientSubmitReply{Ordinal: 99}
			if len(failures) > 0 {
				failure := failures[0]
				failures = failures[1:]
				reply = sessionruntime.ClientSubmitReply{Failure: &failure}
			}
			request.Reply.Send(reply)
			accepted = append(accepted, acceptedSubmission{request.SessionID, request.CommandID, request.Command})
		case sessionruntime.RemoteSessionRequestStopBackgroundTask:
			m.stoppedTasks = append(m.stoppedTasks, request.BackgroundTaskID)
			request.Reply.Send(nil)
		default:
		}
	}
}

// retainedStartupTestMove is `retained_startup_test_move`.
func retainedStartupTestMove(session *core.SessionRecord) core.MoveOperation {
	profile := session.LastProfile
	template := session.TargetTemplateID
	recovery := *session
	return core.MoveOperation{
		InPlaceState: core.InPlaceMoveState{Kind: core.InPlaceMoveStateUnfenced},
		OperationID:  "startup-durable-move",
		Selection: core.MoveSelection{
			SessionID:        session.ID,
			ProfileID:        &profile,
			TargetTemplateID: &template,
		},
		SourceProfileID:          session.LastProfile,
		SourceTargetTemplateID:   session.TargetTemplateID,
		ConfigurationFingerprint: "test",
		RecoverySession:          &recovery,
		Queue:                    core.ResumeQueueDispositionStart,
		Phase:                    core.MovePhaseDestinationOwns,
		QueueAdmissionStarted:    true,
		CreatedAt:                session.CreatedAt,
		UpdatedAt:                session.UpdatedAt,
	}
}

// runIsolatedChild runs test in its child process and fails t with the
// child's output when the child fails (Rust: `IsolatedTest::run`). A child
// that skips exits with status 0, so the parent reads its report: a skipped
// child skips its parent, with the child's reason.
func runIsolatedChild(t *testing.T, test *targets.IsolatedTest) {
	t.Helper()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	test.Env("MJ_TEST_FENCE_READ_WORKER", executable)
	var output core.ProcessOutput
	func() {
		defer func() {
			if recovered := recover(); recovered != nil {
				t.Fatalf("%v", recovered)
			}
		}()
		output = test.Run()
	}()
	report := string(output.Stdout)
	if index := strings.Index(report, "--- SKIP: "+t.Name()+" "); index >= 0 {
		lines := strings.Split(strings.TrimSpace(report[:index]), "\n")
		reason := strings.TrimSpace(lines[len(lines)-1])
		if _, after, found := strings.Cut(reason, ".go:"); found {
			if _, text, found := strings.Cut(after, ": "); found {
				reason = text
			}
		}
		t.Skip(reason)
	}
}

// isolateRuntimeFeedTest is `isolate_runtime_feed_test`: it runs the calling
// test alone in an exact child with its own store, and reports whether it did
// (so the caller returns). In the child it reports false.
func isolateRuntimeFeedTest(t *testing.T, module string) bool {
	t.Helper()
	const key = "MJ_TEST_RUNTIME_FEED_ISOLATED"
	if os.Getenv(key) == t.Name() {
		return false
	}
	runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(module, t.Name())).
		Env(key, t.Name()).
		IsolatedStore(t.TempDir()))
	return true
}

// runtimeTestOperational is `RelaySnapshot::new(id).operational_state()`.
func runtimeTestOperational(id string) core.RelayOperationalState {
	snapshot := core.NewRelaySnapshot(id)
	return snapshot.OperationalState()
}

// editOperational edits a session view's operational state the way
// `view.operational.as_mut().unwrap()` does in Rust (`Arc::make_mut`): the
// view and its state are copied first, so the projection a test cloned
// earlier keeps its own.
func editOperational(t *testing.T, capture *wiretypes.RuntimeProjection, id string, edit func(live *core.RelayOperationalState)) {
	t.Helper()
	view := capture.Sessions.GetMut(id)
	if view == nil || view.Operational == nil {
		t.Fatalf("session %s has no operational state to edit", id)
	}
	snapshot := *view.Operational
	edit(snapshot.Mut())
	view.Operational = &snapshot
}

// operationalView is `RuntimeSessionView::from_managed(id, Default::default())`
// holding live as its operational state.
func operationalView(id string, live core.RelayOperationalState) wiretypes.RuntimeSessionView {
	view := client.RuntimeSessionViewFromManaged(id, client.ManagedSessionView{})
	snapshot := core.NewSharedSnapshot(live)
	view.Operational = &snapshot
	return view
}

// skipLocalBareOnWindows skips a test whose fixture records a local bare
// session, a worker on the controller's own machine, in its POSIX form.
// #1291: the test runs on Windows once Milestone 5 of
// .agents/plans/windows-local-sessions.md gives it a Windows fixture.
func skipLocalBareOnWindows(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("#1291: records a local bare session in its POSIX form; its Windows fixture is Milestone 5 of .agents/plans/windows-local-sessions.md")
	}
}

// A container template and placement run Linux on every host. A local bare
// session is a Windows session on a Windows host, which refuses move, suspend
// and resume, so a test about one of those uses these.
func posixContainerTarget() core.TargetTemplate {
	return core.TargetTemplateLocalPodman{ContainerTemplate: core.ContainerTemplate{
		Image:            core.DefaultSessionImage,
		PullPolicy:       core.ImagePullPolicyAuto,
		WorkspaceStorage: core.PodmanWorkspaceStoragePodmanVolume{},
	}}
}

func posixContainerPlacement(sessionID string) core.TargetLocator {
	return core.TargetLocatorLocalPodman{ContainerID: "mj-" + sessionID, WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{}}
}

// runningContainerPlacements gives each session a container of its own, and
// puts a stand-in `podman` on PATH that reports them all running with every
// directory present.
func runningContainerPlacements(t *testing.T, sessionIDs ...string) map[string]core.TargetLocator {
	t.Helper()
	placements := map[string]core.TargetLocator{}
	owners := map[string]string{}
	for _, id := range sessionIDs {
		name, err := core.ResourceName(id)
		if err != nil {
			t.Fatal(err)
		}
		owners[name] = id
		placements[id] = core.TargetLocatorLocalPodman{ContainerID: name, WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{}}
	}
	encoded, err := json.Marshal(owners)
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	sessionruntime.StandInProgram(bin, "podman", fmt.Sprintf(`import json
owners = json.loads(%q)
args = sys.argv[1:]
if args[:2] == ["container", "inspect"]:
    print(json.dumps([{"Config": {"Labels": {%q: "true", %q: owners[args[2]]}}, "State": {"Status": "running"}}]))
elif args[:2] == ["container", "ls"]:
    for name in owners:
        print("id", name)
elif args[0] == "exec":
    print("present")
`, encoded, core.ManagedLabel, core.SessionLabel))
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return placements
}
