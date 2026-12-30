// Port of the tests of mj-daemon/src/daemon/tests.rs that exercise resume.rs
// (it has no inline test module; its only `cfg(test)` item is
// `preempt_active_lifecycle`): the destroy preemption of a running lifecycle,
// resume, archive, lost-session cleanup and the destroy tree.

package daemon

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/history"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/server"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
	"github.com/BrokkAi/mjolnir/go/internal/workerbin"
)

func TestMain(m *testing.M) {
	// Fixtures install this test binary as a session's worker, so it runs
	// worker commands as the worker does and never runs its suite for one.
	if len(os.Args) >= 2 && os.Args[1] == "worker" {
		os.Exit(workerbin.Main())
	}
	// On Linux the running test binary passes for the worker beside it. Other
	// systems never take the controller's own file for a worker, so name one.
	if _, named := os.LookupEnv("MJ_WORKER_BINARY"); !named && runtime.GOOS != "linux" {
		if err := os.Setenv("MJ_WORKER_BINARY", core.TestWorkerExecutable()); err != nil {
			panic(err)
		}
	}
	os.Exit(sessionruntime.RunWithAWSHelperFixture(m.Run))
}

// preemptActiveLifecycle is `RuntimeState::preempt_active_lifecycle`, a
// `cfg(test)` item of resume.rs: cancel any in-flight lifecycle for the
// session and wait for it to finish, as a force destroy does.
//
// Force destruction is the escape hatch for a wedged operation, so it takes
// over rather than queueing behind one, but only after the running task has
// stopped. A lifecycle that ignores cancellation for longer than
// `forceDestroyPreemptTimeout` is reported instead of destroyed under. A
// teardown, and an operation that has committed, is waited for rather than
// cancelled; one that has committed is never cancelled.
func (r *RuntimeState) preemptActiveLifecycle(ctx context.Context, sessionID string) error {
	preemption := withOwner(r, func(owner *runtimeStateOwner) *lifecyclePreemption {
		active, ok := owner.lifecycle[sessionID]
		if !ok || !active.isRunning() {
			return nil
		}
		begun := lifecyclePreemptionBegin(active, sessionID)
		return &begun
	})
	if preemption != nil {
		return preemption.wait(ctx, r, sessionID)
	}
	return nil
}

// resumeTestTimeout bounds every wait of these tests, so a lifecycle that
// never answers fails the test instead of hanging it. The preemption wait
// itself lasts `forceDestroyPreemptTimeout`, which is real time here.
const resumeTestTimeout = 60 * time.Second

// waitResumeTest waits for a signal of a test's lifecycle work, or fails the
// test after the bound. Rust's `yield_now` lets a spawned lifecycle run to
// its first await; Go has no such point, so the work says when it began.
func waitResumeTest(t *testing.T, signal <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-signal:
	case <-time.After(resumeTestTimeout):
		t.Fatalf("timed out waiting for %s", what)
	}
}

// A second destroy of a session that is already being destroyed (a person's
// `mj destroy` of a sub-agent while its parent's destroy is destroying it)
// waits for that teardown instead of cancelling it half way (I2-9).
//
// Hard-won: 4119688f: a second destroy cancelled the first midway and broke child cleanup.
func TestForceDestructionWaitsForATeardownAlreadyRunningInsteadOfCancellingIt(t *testing.T) {
	isolateTestStore(t)
	state := testRuntimeState(t)
	release := make(chan struct{})
	started := make(chan struct{})
	ctx, cancel := context.WithTimeout(t.Context(), resumeTestTimeout)
	defer cancel()
	if _, err := state.startOrJoinLifecycle(ctx, "session-1", lifecycleKindForceDestroy,
		func(ctx context.Context, _ *RuntimeState, _ string, control LifecycleControl, _ core.SessionAdmission) (daemonLifecycleResult, error) {
			cancelled := control.Cancelled
			close(started)
			select {
			case <-release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			if cancelled.Load() {
				t.Error("a second destroy must not cancel a teardown in progress")
			}
			return daemonLifecycleResultDone{}, nil
		}); err != nil {
		t.Fatal(err)
	}
	waitResumeTest(t, started, "the teardown to start")

	waited := make(chan error, 1)
	go func() { waited <- state.preemptActiveLifecycle(ctx, "session-1") }()
	time.Sleep(50 * time.Millisecond)
	select {
	case err := <-waited:
		t.Fatalf("the second destroy waits, but it ended with %v", err)
	default:
	}
	withOwner(state, func(owner *runtimeStateOwner) struct{} {
		active, ok := owner.lifecycle["session-1"]
		if !ok {
			t.Error("lifecycle entry")
			return struct{}{}
		}
		if active.control.Cancelled.Load() {
			t.Error("the waiting destroy cancelled the teardown")
		}
		return struct{}{}
	})

	close(release)
	select {
	case err := <-waited:
		if err != nil {
			t.Fatalf("teardown finished: %v", err)
		}
	case <-time.After(resumeTestTimeout):
		t.Fatal("the second destroy did not finish once the teardown did")
	}
}

// A teardown that never finishes is still cancelled, after the wait: force
// destruction remains the escape hatch for a wedged operation.
func TestForceDestructionCancelsATeardownThatOutlivesTheWait(t *testing.T) {
	isolateTestStore(t)
	state := testRuntimeState(t)
	state.forceDestroyPreemptTimeout = 200 * time.Millisecond
	started := make(chan struct{})
	ctx, cancel := context.WithTimeout(t.Context(), resumeTestTimeout)
	defer cancel()
	if _, err := state.startOrJoinLifecycle(ctx, "session-1", lifecycleKindForceDestroy,
		func(ctx context.Context, _ *RuntimeState, _ string, control LifecycleControl, _ core.SessionAdmission) (daemonLifecycleResult, error) {
			cancelled := control.Cancelled
			close(started)
			for !cancelled.Load() {
				select {
				case <-time.After(5 * time.Millisecond):
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}
			return daemonLifecycleResultDone{}, nil
		}); err != nil {
		t.Fatal(err)
	}
	waitResumeTest(t, started, "the teardown to start")

	if err := state.preemptActiveLifecycle(ctx, "session-1"); err != nil {
		t.Fatalf("the wedged teardown is cancelled and stops: %v", err)
	}
}

// A destroy that meets an operation past its commit, such as a close (#1218),
// treats it as the teardown it is: it waits, and when the operation outlives
// the wait it reports that instead of cancelling or interrupting work that
// can no longer be undone.
func TestForceDestructionWaitsForACommittedCloseAndNeverCancelsIt(t *testing.T) {
	for _, kind := range []lifecycleKind{lifecycleKindCreate, lifecycleKindSuspend, lifecycleKindMove, lifecycleKindResume, lifecycleKindRestart} {
		t.Run(kind.logLabel(), func(t *testing.T) {
			isolateTestStore(t)
			state := testRuntimeState(t)
			state.forceDestroyPreemptTimeout = 200 * time.Millisecond
			control := NewLifecycleControl()
			ctx, cancel := context.WithTimeout(t.Context(), resumeTestTimeout)
			defer cancel()
			// Rust's work is `std::future::pending()`: it ends only when the test's
			// runtime does.
			done := make(chan struct{})
			started := make(chan struct{})
			t.Cleanup(func() { close(done) })
			if _, err := state.startOrJoinLifecycleControlled(ctx, "session-1", kind, nil, nil, &control,
				func(context.Context, *RuntimeState, string, LifecycleControl, core.SessionAdmission) (daemonLifecycleResult, error) {
					close(started)
					<-done
					return daemonLifecycleResultDone{}, nil
				}); err != nil {
				t.Fatal(err)
			}
			if !control.GrantCommit() {
				t.Fatal("the commit was refused")
			}
			waitResumeTest(t, started, "the operation to start")

			err := state.preemptActiveLifecycle(ctx, "session-1")
			if err == nil || !strings.Contains(err.Error(), "can no longer be cancelled") {
				t.Fatalf("preemption error = %v, want one saying the operation can no longer be cancelled", err)
			}
			if control.Cancelled.Load() || control.commandsInterrupted() {
				t.Fatal("a committed operation was cancelled or interrupted")
			}
		})
	}
}

// Hard-won: 6c9e3f638: registry admission must preserve the bounded destroy escape hatch.
func TestForceDestructionPreemptionTimesOutWithoutDestroying(t *testing.T) {
	isolateTestStore(t)
	state := testRuntimeState(t)
	state.forceDestroyPreemptTimeout = 200 * time.Millisecond
	ctx, cancel := context.WithTimeout(t.Context(), resumeTestTimeout)
	defer cancel()
	// A lifecycle that ignores cancellation forever.
	done := make(chan struct{})
	started := make(chan struct{})
	t.Cleanup(func() { close(done) })
	if _, err := state.startOrJoinLifecycle(ctx, "session-1", lifecycleKindCreate,
		func(context.Context, *RuntimeState, string, LifecycleControl, core.SessionAdmission) (daemonLifecycleResult, error) {
			close(started)
			<-done
			return daemonLifecycleResultDone{}, nil
		}); err != nil {
		t.Fatal(err)
	}
	waitResumeTest(t, started, "the lifecycle to start")

	var ran atomic.Bool
	_, err := state.startOrJoinLifecycle(ctx, "session-1", lifecycleKindForceDestroy,
		func(context.Context, *RuntimeState, string, LifecycleControl, core.SessionAdmission) (daemonLifecycleResult, error) {
			ran.Store(true)
			return daemonLifecycleResultDone{}, nil
		})
	if err == nil || !strings.Contains(errorChainText(err), "did not stop after cancellation") {
		t.Fatalf("destroy error = %v, want one saying the operation did not stop after cancellation", err)
	}
	if ran.Load() {
		t.Fatal("destroy must not run beneath a lifecycle that ignores cancellation")
	}
	withOwner(state, func(owner *runtimeStateOwner) struct{} {
		if len(owner.lifecycleIntents) != 0 {
			t.Errorf("lifecycle intents left behind: %d", len(owner.lifecycleIntents))
		}
		return struct{}{}
	})
}

// resumeInIsolatedParkedTest is `in_isolated_parked_test`: it runs the calling
// test alone in a child with its own store, session index and home, and
// reports whether the caller is that child (the caller returns when it is
// not).
func resumeInIsolatedParkedTest(t *testing.T) bool {
	t.Helper()
	const child = "MJ_TEST_PARKED_SUBAGENT_DAEMON_CHILD"
	if _, isChild := os.LookupEnv(child); isChild {
		return true
	}
	directory := t.TempDir()
	home := filepath.Join(directory, "home")
	if err := os.MkdirAll(home, 0o755); err != nil {
		t.Fatal(err)
	}
	runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(daemonTestsModule, t.Name())).
		Env(child, "1").
		IsolatedStore(directory).
		Env(core.SessionIndexEnv, filepath.Join(directory, "sessionwiki")).
		Env("HOME", home).
		Env("XDG_DATA_HOME", filepath.Join(home, ".local/share")).
		Env("XDG_CONFIG_HOME", filepath.Join(home, ".config")))
	return false
}

// resumeStoreRuntimeWithManager is `store_runtime_with_manager`: a runtime
// whose controller comes from the real store, over a remote session manager
// that serves the given sessions.
func resumeStoreRuntimeWithManager(t *testing.T, ids ...string) (*RuntimeState, *testRemoteManager) {
	t.Helper()
	manager := newTestRemoteManager(t, ids...)
	gate := manager.control.SessionGate
	upgrades := WorkerUpgradeCoordinatorSpawn(manager.control, gate)
	loaded, err := controller.ControllerLoad()
	if err != nil {
		t.Fatal(err)
	}
	return runtimeStateNewWithControllerLoader(manager.control, loaded, gate, upgrades.Observer(), controller.ControllerLoad), manager
}

// resumeMust fails the test on an error Rust's `unwrap()` turns into a panic.
func resumeMust(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// resumeSaveSession is `mj_controller::database::save_session(&session).unwrap()`.
func resumeSaveSession(t *testing.T, session *core.SessionRecord) {
	t.Helper()
	resumeMust(t, store.SaveSession(session))
}

// resumeSaveLifecycleSession is `save_lifecycle_session(&session).unwrap()`.
func resumeSaveLifecycleSession(t *testing.T, session *core.SessionRecord) {
	t.Helper()
	resumeMust(t, store.SaveLifecycleSession(session))
}

// resumeRegisterSubagent is `register_subagent_with_startup(&session,
// &relation, vec![], None, None, own_environment).unwrap()`.
func resumeRegisterSubagent(t *testing.T, session *core.SessionRecord, relation core.SubagentRecord, ownEnvironment bool) {
	t.Helper()
	resumeMust(t, store.RegisterSubagentWithStartup(session, &relation, nil, nil, nil, ownEnvironment))
}

// resumeDurableState is `load_session_state(id).unwrap()`.
func resumeDurableState(t *testing.T, sessionID string) (core.SessionState, bool) {
	t.Helper()
	state, found, err := store.LoadSessionState(sessionID)
	resumeMust(t, err)
	return state, found
}

// resumeDurableRecord is `read_durable_session_record(id).unwrap()`.
func resumeDurableRecord(t *testing.T, sessionID string) *core.SessionRecord {
	t.Helper()
	record, err := store.ReadDurableSessionRecord(sessionID)
	resumeMust(t, err)
	return record
}

// resumeRequest is the `ResumeSessionRequest` of a session with nothing
// changed from its record.
func resumeRequest(sessionID string, workspaceID string, profileID string, targetTemplateID string) client.ResumeSessionRequest {
	return client.ResumeSessionRequest{
		SessionID:        sessionID,
		WorkspaceID:      workspaceID,
		ProfileID:        profileID,
		TargetTemplateID: targetTemplateID,
	}
}

// resumeWaitConnected is the wait `tokio::time::timeout(5 s, ...)` makes for
// the session manager to hold a connected view of the session.
func resumeWaitConnected(t *testing.T, manager *testRemoteManager, sessionID string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	for {
		handle, err := manager.control.FindSession(ctx, sessionID)
		resumeMust(t, err)
		if handle != nil && handle.CurrentView().Connected {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("session %s did not become connected in the session manager", sessionID)
		case <-time.After(time.Millisecond):
		}
	}
}

func TestAttachedRunningSessionSkipsTargetLossClassification(t *testing.T) {
	isolateTestStore(t)
	manager := newTestRemoteManager(t, "session-1")
	if err := manager.publisher.Publish(t.Context(), "session-1", client.ManagedSessionView{Connected: true}); err != nil {
		t.Fatal(err)
	}
	resumeWaitConnected(t, manager, "session-1")
	state := testRuntimeStateWithManager(t, manager)
	// This target is deliberately absent. Querying it would fail, so None
	// proves attachment short-circuited before target classification.
	session := runtimeTestSession("session-1", "workspace", core.SessionStateRunning)
	_, found, err := state.inspectDisconnectedTarget(t.Context(), &session, nil)
	if err != nil {
		t.Fatal(err)
	}
	if found {
		t.Fatal("an attached session was classified as having lost its target")
	}
}

func TestAttachedChildPreventsOwnerTargetLoss(t *testing.T) {
	if !resumeInIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	workspace, err := store.CreateWorkspace("Shared host")
	resumeMust(t, err)
	owner := runtimeTestSession("11111111111111111111111111111111", workspace.ID, core.SessionStateRunning)
	machine, err := core.NewMachineID("gone")
	resumeMust(t, err)
	owner.MachineID = &machine
	owner.Target = core.TargetLocatorSshBare{Host: "gone.test", Workspace: "/workspace/" + owner.ID}
	resumeSaveSession(t, &owner)
	child := owner
	child.ID = "22222222222222222222222222222222"
	child.Target = core.TargetLocatorSshBare{Host: "gone.test", Workspace: "/workspace/" + child.ID}
	resumeRegisterSubagent(t, &child, runtimeTestSubagent(child.ID, owner.ID), false)
	state, manager := resumeStoreRuntimeWithManager(t, child.ID)
	if err := manager.publisher.Publish(t.Context(), child.ID, client.ManagedSessionView{Connected: true}); err != nil {
		t.Fatal(err)
	}
	resumeWaitConnected(t, manager, child.ID)
	attached, err := state.lossAffectedWorkerIsAttached(t.Context(), owner.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !attached {
		t.Fatal("a connected child of the owner is not an attached worker of its placement")
	}
	_, found, err := state.inspectDisconnectedTarget(t.Context(), &owner, nil)
	if err != nil {
		t.Fatal(err)
	}
	if found {
		t.Fatal("an owner with an attached child was classified as having lost its target")
	}
}

func TestResumeInspectsUnattachedLocalParkedMove(t *testing.T) {
	session := runtimeTestSession("11111111111111111111111111111111", "workspace", core.SessionStateRunning)
	session.Target = core.TargetLocatorLocalDocker{ContainerID: session.ID}
	move := &core.MoveOperation{InPlace: true, Phase: core.MovePhaseDestinationStarting}
	var state RuntimeState
	var checked controller.Controller
	for _, tc := range []struct {
		move      *core.MoveOperation
		connected bool
		want      resumeRoute
	}{
		{move, false, resumeInspectLoss},
		{move, true, resumeAlreadyRunning},
		{nil, false, resumeAlreadyRunning},
	} {
		route, err := state.decideOrdinaryResume(&checked, &session, tc.move, session.LastProfile, session.TargetTemplateID, tc.connected)
		if err != nil || route != tc.want {
			t.Fatalf("pending=%v connected=%v: route=%v err=%v, want %v", tc.move != nil, tc.connected, route, err, tc.want)
		}
	}
}

func TestRunningLocalResumeSucceedsWhileWorkerReconnects(t *testing.T) {
	if !resumeInIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	workspace, err := store.CreateWorkspace("Reconnecting local")
	resumeMust(t, err)
	session := runtimeTestSession("11111111111111111111111111111111", workspace.ID, core.SessionStateRunning)
	resumeSaveSession(t, &session)
	state, _ := resumeStoreRuntimeWithManager(t, "other-session")
	if err := state.ResumeSession(t.Context(), resumeRequest(session.ID, workspace.ID, "missing-profile", "missing-target")); err != nil {
		t.Fatal(err)
	}
}

// A remote session that is not connected is refused a Resume when its host can
// be reached. During an outage of the daemon's store, or before the daemon's
// first attach to the worker ends, that is not because of the worker, and there
// is no worker connection to restore.
func TestRemoteResumeBlamesTheWorkerOnlyWhenItIsUnreachable(t *testing.T) {
	if !resumeInIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	bin := t.TempDir()
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	var container core.ContainerTemplate
	resumeMust(t, json.Unmarshal([]byte("{}"), &container))
	_, _, err := core.ConfigUpdate(func(config *core.Config) (struct{}, error) {
		config.Targets["remote"] = core.TargetTemplateSshPodman{SSH: core.SshConnection{Host: "builder.test", ExtraArgs: []string{}}, ContainerTemplate: container}
		return struct{}{}, nil
	})
	resumeMust(t, err)
	session := runtimeTestSession("11111111111111111111111111111111", core.DefaultWorkspaceID, core.SessionStateRunning)
	session.TargetTemplateID = "remote"
	containerID, err := core.ResourceName(session.ID)
	resumeMust(t, err)
	core.InstallFakeCommand(bin, "ssh", "echo '"+string(podmanTestListing(containerID, session.ID, "running"))+"'\n")
	session.Target = core.TargetLocatorSshPodman{Host: "builder.test", ContainerID: containerID, WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{}}
	resumeSaveSession(t, &session)
	state, manager := resumeStoreRuntimeWithManager(t, session.ID)
	for _, test := range []struct {
		view    *wiretypes.ViewError
		refusal string
	}{
		{&wiretypes.ViewError{Kind: wiretypes.ViewErrorKindUnreachable, Message: "disk I/O error"}, "The host is reachable but its worker is disconnected. Restore the worker connection, then run the command again"},
		{&wiretypes.ViewError{Kind: wiretypes.ViewErrorKindStoreFailed, Message: "disk I/O error"}, "Mjolnir cannot use its database: disk I/O error; run the command again once the database works"},
		{nil, "Mjolnir is still connecting to the session's worker; run the command again once it has connected"},
	} {
		startupTestPublish(t, manager, session.ID, client.ManagedSessionView{Error: test.view})
		err := state.ResumeSession(t.Context(), resumeRequest(session.ID, core.DefaultWorkspaceID, "codex", "remote"))
		if err == nil || !strings.HasSuffix(err.Error(), test.refusal) {
			t.Errorf("%v: Resume = %v, want %q", test.view, err, test.refusal)
		}
	}
}

// Hard-won: #3184: Resume exposed an internal cleanup failure without saying where to recover the checkout.
func TestResumeOfAKeptCheckoutOnAnUnreachableHostKeepsItWithoutACleanupFailure(t *testing.T) {
	if !resumeInIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	var container core.ContainerTemplate
	resumeMust(t, json.Unmarshal([]byte("{}"), &container))
	target := core.TargetTemplateSshPodman{SSH: core.SshConnection{Host: "builder.test", ExtraArgs: []string{}}, ContainerTemplate: container}
	_, _, err := core.ConfigUpdate(func(config *core.Config) (struct{}, error) {
		config.Targets["remote"] = target
		return struct{}{}, nil
	})
	resumeMust(t, err)
	session := runtimeTestSession(strings.Repeat("1", 32), core.DefaultWorkspaceID, core.SessionStateStopped)
	session.TargetTemplateID = "remote"
	settings := core.TargetRuntimeSettingsFromTemplate(target)
	session.TargetRuntime = &settings
	containerID, err := core.ResourceName(session.ID)
	resumeMust(t, err)
	session.Target = core.TargetLocatorSshPodman{Host: "builder.test", ContainerID: containerID, WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{}}
	resumeSaveSession(t, &session)
	state := testRuntimeStateLoadingTheStore(t)
	err = state.ResumeSession(t.Context(), resumeRequest(session.ID, session.WorkspaceID, session.LastProfile, session.TargetTemplateID))
	// Resume restarts a kept target in place, so the target's host must be
	// reachable. When it is not, Resume says so and keeps everything; it does
	// not report the cleanup it ran first as a failure.
	if err == nil || !strings.Contains(err.Error(), "Everything was kept. Retry Resume when the target is reachable.") {
		t.Fatalf("Resume = %v, want the retry guidance for an unreachable target", err)
	}
	if strings.Contains(err.Error(), "deferred target cleanup failed") {
		t.Fatalf("Resume exposed an internal cleanup failure: %v", err)
	}
	stored := resumeDurableRecord(t, session.ID)
	if stored.State != core.SessionStateStopped || !reflect.DeepEqual(stored.Target, session.Target) {
		t.Fatalf("Resume left %s with target %#v, want the stopped container retained", stored.State, stored.Target)
	}
	if stored.LastError != nil {
		t.Fatalf("Resume recorded the failure %q on a session it left as it was", *stored.LastError)
	}
}

func TestDisconnectedLocalResumeDoesNotReturnEarly(t *testing.T) {
	if !resumeInIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	workspace, err := store.CreateWorkspace("Disconnected local")
	resumeMust(t, err)
	session := runtimeTestSession("11111111111111111111111111111111", workspace.ID, core.SessionStateDisconnected)
	resumeSaveSession(t, &session)
	state := testRuntimeStateLoadingTheStore(t)
	err = state.ResumeSession(t.Context(), resumeRequest(session.ID, workspace.ID, "missing-profile", "missing-target"))
	if err == nil {
		t.Fatal("resume should reach preflight, not return success for a disconnected local session")
	}
}

// A controller refusal after the daemon's own checks must leave the session
// and its detached draft in the original workspace, not the requested one.
func TestRefusedResumeKeepsSessionAndDraftInOriginalWorkspace(t *testing.T) {
	if !resumeInIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	ctx, cancel := context.WithTimeout(t.Context(), resumeTestTimeout)
	defer cancel()
	source, err := store.CreateWorkspace("Resume source")
	resumeMust(t, err)
	destination, err := store.CreateWorkspace("Resume destination")
	resumeMust(t, err)
	_, _, err = core.ConfigUpdate(func(config *core.Config) (struct{}, error) {
		config.Targets["resume-local"] = core.TargetTemplateLocalBare{}
		return struct{}{}, nil
	})
	resumeMust(t, err)
	session := runtimeTestSession("11111111111111111111111111111111", source.ID, core.SessionStateStopped)
	session.TargetTemplateID = "resume-local"
	resumeRuntime := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateLocalBare{})
	session.TargetRuntime = &resumeRuntime
	missingArchive := core.CheckpointMetadata{
		ArchivePath:   filepath.Join(t.TempDir(), "missing.hel.zip"),
		Sha256:        strings.Repeat("a", 64),
		CreatedAt:     "2026-09-03T00:00:00Z",
		EventFrontier: 1,
	}
	session.Checkpoint = &missingArchive
	resumeSaveSession(t, &session)
	resumeMust(t, store.SaveTerminalDraft(session.ID, "terminal-a", 42, 1, core.DetachedSessionDraft{Text: "unfinished draft"}))
	state := testRuntimeStateLoadingTheStore(t)
	logs := captureLifecycleLogs(t)
	err = state.ResumeSession(ctx, resumeRequest(session.ID, destination.ID, session.LastProfile, session.TargetTemplateID))
	if !strings.Contains(logs.String(), filepath.Base(missingArchive.ArchivePath)) {
		t.Errorf("archive path missing from daemon diagnostics: %s", logs.String())
	}
	refusal, ok := core.RefusalOf(err)
	if !ok || refusal.Kind() != core.RefusalKindPrecondition || refusal.Words().IsZero() {
		t.Fatalf("resume with an unverifiable recovery copy: %v", err)
	}
	if public := refusal.Words().In(l10n.For("fr")); public == refusal.Message() || strings.Contains(public, missingArchive.ArchivePath) || strings.Contains(errorChainText(err), missingArchive.ArchivePath) {
		t.Fatalf("expected translated refusal without archive details, got %q (%v)", public, err)
	}
	stored := resumeDurableRecord(t, session.ID)
	if stored == nil {
		t.Fatal("refused resume removed the session")
	}
	if stored.WorkspaceID != source.ID {
		t.Fatalf("refused resume moved session to workspace %q", stored.WorkspaceID)
	}
	if stored.State != core.SessionStateStopped {
		t.Fatalf("state after refused resume = %v", stored.State)
	}
	original, err := store.ListDetachedDrafts(source.ID)
	resumeMust(t, err)
	moved, err := store.ListDetachedDrafts(destination.ID)
	resumeMust(t, err)
	if len(original) != 1 || original[0].Text != "unfinished draft" || len(moved) != 0 {
		t.Fatalf("drafts after refused resume: original=%+v destination=%+v", original, moved)
	}
}

// Hard-won: 41e5b2ddd: a phone Resume could outlive cancellation while queued for workspace admission.
func TestCancellingResumeRetiresItsWorkspaceWaitWithoutAdmission(t *testing.T) {
	isolateTestStore(t)
	// The first read of a new store creates its schema, which takes seconds on
	// a busy host. Do it before the Resume, whose own first step is a read.
	_, err := store.LoadState()
	resumeMust(t, err)
	state := testRuntimeState(t)
	workspaceID := "resume-cancellation"
	closing := state.workspaceResumeGate(workspaceID)
	closing.Lock()
	defer closing.Unlock()
	control := NewLifecycleControl()
	resumed := make(chan error, 1)
	go func() {
		_, err := state.startResumeSession(t.Context(), client.ResumeSessionRequest{
			SessionID:        "waiting-resume",
			WorkspaceID:      workspaceID,
			ProfileID:        "profile",
			TargetTemplateID: "target",
		}, control)
		resumed <- err
	}()
	// Cancel only once the resume waits for the workspace admission the close
	// holds: an earlier cancel is refused before the wait and proves nothing.
	pollDaemonTest(t, daemonTestWait, "the resume to wait for workspace admission", func() bool {
		return len(resumed) != 0 || goroutineBlockedOnMutex("acquireWorkspaceResumeGate")
	})
	select {
	case err := <-resumed:
		t.Fatalf("a resume ended while the workspace admission was held: %v", err)
	default:
	}
	if !control.RequestCancel("phone cancellation") {
		t.Fatal("the cancel was refused")
	}
	select {
	case err := <-resumed:
		if err == nil {
			t.Fatal("cancelled Resume admitted a lifecycle")
		}
		if !strings.Contains(errorChainText(err), "cancelled before workspace admission") {
			t.Fatalf("resume error = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the cancelled Resume did not end")
	}
	withOwner(state, func(owner *runtimeStateOwner) struct{} {
		if len(owner.lifecycle) != 0 {
			t.Errorf("lifecycles left behind: %d", len(owner.lifecycle))
		}
		return struct{}{}
	})
}

func resumeArchiveCandidate(t *testing.T, id string) archiveCandidate {
	t.Helper()
	state, err := store.LoadState()
	resumeMust(t, err)
	owner, ok := state.EnvironmentOwnerID(id)
	if !ok {
		t.Fatal("session has no environment owner")
	}
	return archiveCandidate{session: state.Sessions.GetShared(id), ownerID: owner}
}

func TestArchiveParentWaitsForStoppedChild(t *testing.T) {
	if !resumeInIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	root := t.TempDir()
	workspace, err := store.CreateWorkspace("Archive children")
	resumeMust(t, err)
	parentID := "11111111111111111111111111111111"
	childID := "22222222222222222222222222222222"
	parent := runtimeTestSession(parentID, workspace.ID, core.SessionStateRunning)
	parent.ProjectDirectory = &root
	current := controller.WriteCheckpointGateArchive(root, parentID, 1)
	parent.Checkpoint = &current
	resumeSaveSession(t, &parent)
	child := runtimeTestSession(childID, workspace.ID, core.SessionStateRunning)
	resumeRegisterSubagent(t, &child, runtimeTestSubagent(childID, parentID), false)
	parent.State = core.SessionStateStopped
	child.State = core.SessionStateStopped
	resumeSaveLifecycleSession(t, &parent)
	resumeSaveLifecycleSession(t, &child)
	state := testRuntimeStateLoadingTheStore(t)
	resumeMust(t, state.archiveStoppedSession(t.Context(), resumeArchiveCandidate(t, parentID)))
	if verified, err := checkpoint.VerifyArchiveStreaming(current.ArchivePath); err != nil || verified.ArchiveSha256 != current.Sha256 {
		t.Fatalf("the parent's archive digest = %q, %v", verified.ArchiveSha256, err)
	}
	if resumeDurableRecord(t, parentID) == nil {
		t.Fatal("the parent was archived before its child")
	}
	resumeMust(t, state.archiveStoppedSession(t.Context(), resumeArchiveCandidate(t, childID)))
	resumeMust(t, state.archiveStoppedSession(t.Context(), resumeArchiveCandidate(t, parentID)))
	if resumeDurableRecord(t, parentID) != nil {
		t.Fatal("the parent was not archived after its child")
	}
	if _, err := os.Stat(current.ArchivePath); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the archived parent's checkpoint still exists: %v", err)
	}
}

func TestArchiveRefusesParentWithLiveOrResumeEligibleOwnedChild(t *testing.T) {
	if !resumeInIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	workspace, err := store.CreateWorkspace("Archive protection")
	resumeMust(t, err)
	parentID := "11111111111111111111111111111111"
	childID := "22222222222222222222222222222222"
	parent := runtimeTestSession(parentID, workspace.ID, core.SessionStateRunning)
	resumeSaveSession(t, &parent)
	child := runtimeTestSession(childID, workspace.ID, core.SessionStateRunning)
	resumeRegisterSubagent(t, &child, runtimeTestSubagent(childID, parentID), true)
	parent.State = core.SessionStateStopped
	resumeSaveLifecycleSession(t, &parent)
	state := testRuntimeStateLoadingTheStore(t)
	resumeMust(t, state.archiveStoppedSession(t.Context(), resumeArchiveCandidate(t, parentID)))
	child.State = core.SessionStateStopped
	resumeSaveLifecycleSession(t, &child)
	resumeMust(t, store.SetSubagentResumeWithParent(childID, true))
	resumeMust(t, state.archiveStoppedSession(t.Context(), resumeArchiveCandidate(t, parentID)))
	if err := state.archiveStoppedSession(t.Context(), resumeArchiveCandidate(t, childID)); err == nil {
		t.Fatal("a child its parent resumes with was archived")
	}
	for _, id := range []string{parentID, childID} {
		if got, found := resumeDurableState(t, id); !found || got != core.SessionStateStopped {
			t.Fatalf("session %s state = %v (found %v), want Stopped", id, got, found)
		}
	}
	// Even after the owning child is manually stopped (resume_with_parent = false),
	// its foreign-key subagent_sessions row still references the parent, so archive
	// must keep the parent intact until the child is removed first.
	resumeMust(t, store.SetSubagentResumeWithParent(childID, false))
	resumeMust(t, state.archiveStoppedSession(t.Context(), resumeArchiveCandidate(t, parentID)))
	if got, found := resumeDurableState(t, parentID); !found || got != core.SessionStateStopped {
		t.Fatalf("parent state = %v (found %v), want Stopped", got, found)
	}
}

// Hard-won: #1739: archive could remove the only recovery copy after the source disappeared.
func TestArchiveMissingRepositoryPreservesRecoveryArchive(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !resumeInIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	root := t.TempDir()
	workspace, err := store.CreateWorkspace("Archive recovery")
	resumeMust(t, err)
	id := "11111111111111111111111111111111"
	session := runtimeTestSession(id, workspace.ID, core.SessionStateStopped)
	source := filepath.Join(root, "missing-source")
	session.ManagedWorktree = &core.ManagedWorktree{
		Kind:                   core.ManagedCheckoutKindWorktree,
		SourceProjectDirectory: source,
		SourceRepository:       source,
		WorktreeRoot:           filepath.Join(source, ".mj/worktrees", id),
		Branch:                 "mj/" + id,
		Target:                 core.ManagedWorktreeTargetLocal{},
	}
	archive := filepath.Join(root, "checkpoint.hel.zip")
	resumeMust(t, os.WriteFile(archive, []byte("recovery data"), 0o666))
	session.Checkpoint = &core.CheckpointMetadata{
		ArchivePath: archive,
		Sha256:      strings.Repeat("a", 64),
		CreatedAt:   "2026-01-01T00:00:00Z",
	}
	resumeSaveSession(t, &session)
	state := testRuntimeStateLoadingTheStore(t)
	ctx := t.Context()
	archiveRecovery := func() string {
		t.Helper()
		data, err := os.ReadFile(archive)
		resumeMust(t, err)
		return string(data)
	}
	refusalCode := func(err error) string {
		t.Helper()
		refusal, refused := core.RefusalOf(err)
		if !refused {
			t.Fatalf("archive error %v is not a refusal", err)
		}
		code, _ := refusal.Code()
		return code
	}
	loadSessions := func() controller.Controller {
		t.Helper()
		loaded, err := controller.ControllerLoad()
		resumeMust(t, err)
		return loaded
	}
	err = state.archiveStoppedSession(ctx, resumeArchiveCandidate(t, id))
	if err == nil || refusalCode(err) != controller.ArchiveRecoveryRefusal {
		t.Fatalf("archive of a session whose repository is missing = %v", err)
	}
	if got := archiveRecovery(); got != "recovery data" {
		t.Fatalf("recovery archive = %q", got)
	}
	saved := loadSessions()
	if lastError := saved.State.Sessions.GetShared(id).LastError; lastError == nil || !strings.Contains(*lastError, "Restore the repository") {
		t.Fatalf("last error = %v", lastError)
	}
	if kind := saved.State.Sessions.GetShared(id).FailureKind(); kind != core.SessionFailureArchiveRecovery {
		t.Fatalf("the stored refusal has kind %q", kind)
	}
	resumeMust(t, os.MkdirAll(filepath.Join(source, ".mj/worktrees", id), 0o777))
	err = state.archiveStoppedSession(ctx, resumeArchiveCandidate(t, id))
	if err == nil || refusalCode(err) != controller.ArchiveRecoveryRefusal {
		t.Fatalf("archive of a session whose checkout is empty = %v", err)
	}
	if got := archiveRecovery(); got != "recovery data" {
		t.Fatalf("recovery archive = %q", got)
	}
	resumeMust(t, os.RemoveAll(source))
	resumeMust(t, os.Mkdir(source, 0o777))
	if err := state.archiveStoppedSession(ctx, resumeArchiveCandidate(t, id)); err == nil {
		t.Fatal("archive of a session whose repository is an empty directory succeeded")
	}
	if got := archiveRecovery(); got != "recovery data" {
		t.Fatalf("recovery archive = %q", got)
	}
	resumeMust(t, os.Remove(source))
	unrelated := controller.CommittedRepository(t)
	resumeMust(t, os.Rename(unrelated, source))
	if err := state.archiveStoppedSession(ctx, resumeArchiveCandidate(t, id)); err == nil {
		t.Fatal("archive of a session whose repository lacks its branch succeeded")
	}
	if got := archiveRecovery(); got != "recovery data" {
		t.Fatalf("recovery archive = %q", got)
	}
	saved = loadSessions()
	lastError := saved.State.Sessions.GetShared(id).LastError
	if lastError == nil || !strings.Contains(*lastError, "mj/"+id) || !strings.Contains(*lastError, "explicitly destroy") {
		t.Fatalf("last error = %v", lastError)
	}
	// A borrower keeps its own ZIP regardless of the owner's branch.
	// A stale selection must skip it before probing the shared checkout.
	childID := "22222222222222222222222222222222"
	session.State = core.SessionStateRunning
	resumeSaveLifecycleSession(t, &session)
	child := runtimeTestSession(childID, workspace.ID, core.SessionStateRunning)
	childArchive := filepath.Join(root, "child-checkpoint.hel.zip")
	resumeMust(t, os.WriteFile(childArchive, []byte("child recovery"), 0o666))
	child.Checkpoint = &core.CheckpointMetadata{
		ArchivePath: childArchive,
		Sha256:      strings.Repeat("b", 64),
		CreatedAt:   "2026-01-01T00:00:00Z",
	}
	resumeRegisterSubagent(t, &child, runtimeTestSubagent(childID, id), false)
	session.State = core.SessionStateStopped
	child.State = core.SessionStateStopped
	resumeSaveLifecycleSession(t, &session)
	resumeSaveLifecycleSession(t, &child)
	resumeMust(t, state.archiveStoppedSession(ctx, resumeArchiveCandidate(t, childID)))
	if recovered, err := os.ReadFile(childArchive); err != nil || string(recovered) != "child recovery" {
		t.Fatalf("the borrower's recovery archive = %q, %v", recovered, err)
	}
	saved = loadSessions()
	kept := saved.State.Sessions.GetShared(childID)
	if kept == nil {
		t.Fatal("the borrower was archived")
	}
	if kept.LastError != nil {
		t.Fatalf("a protected borrower inherited the owner's recovery error: %v", *kept.LastError)
	}
	store.TestGit(source, []string{"branch", "mj/" + id})
	resumeMust(t, state.archiveStoppedSession(ctx, resumeArchiveCandidate(t, childID)))
	if recovered, err := os.ReadFile(childArchive); err != nil || string(recovered) != "child recovery" || resumeDurableRecord(t, childID) == nil {
		t.Fatalf("restoring the owner's branch must not release a borrower ZIP: %q, %v", recovered, err)
	}
	loaded := loadSessions()
	resumeMust(t, loaded.GuardStoppedArchiveRecovery(id, core.ProcessExecutor{}))
	if lastError := loadSessions().State.Sessions.GetShared(id).LastError; lastError != nil {
		t.Fatalf("last error = %q after the branch returned", *lastError)
	}
	// Words alone are not the refusal: a passing check keeps another failure
	// that begins with them.
	lookalike := "Archive kept this session and its recovery data because of an unrelated failure"
	other := *loadSessions().State.Sessions.GetShared(id)
	other.SetLastFailure("", lookalike)
	resumeSaveLifecycleSession(t, &other)
	loaded = loadSessions()
	resumeMust(t, loaded.GuardStoppedArchiveRecovery(id, core.ProcessExecutor{}))
	if lastError := loadSessions().State.Sessions.GetShared(id).LastError; lastError == nil || *lastError != lookalike {
		t.Fatalf("last error = %v after a passing check, want the unrelated failure kept", lastError)
	}
}

// resumeInIsolatedLiveParentTest is `in_isolated_live_parent_test`: it runs
// the calling test alone in a child with its own store and SessionWiki index,
// and with the stand-in relay advancing its own Close, so a sealed parent
// needs no harness behind it. It reports whether the caller is that child
// (the caller returns when it is not).
func resumeInIsolatedLiveParentTest(t *testing.T) bool {
	t.Helper()
	const child = "MJ_TEST_LIVE_PARENT_CHILD"
	if _, isChild := os.LookupEnv(child); isChild {
		return true
	}
	directory := t.TempDir()
	home := filepath.Join(directory, "home")
	resumeMust(t, os.MkdirAll(home, 0o755))
	isolated := targets.NewIsolatedTest(targets.TestName(daemonTestsModule, t.Name())).
		Env(child, "1").
		IsolatedStore(directory).
		Env(core.SessionIndexEnv, filepath.Join(directory, "sessionwiki")).
		Env("HOME", home).
		Env("XDG_DATA_HOME", filepath.Join(home, ".local/share")).
		Env("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	if t.Name() != "TestCloseRefusesWorkerPromptWithoutHoldingBarrier" {
		isolated = isolated.Env(core.LatchCheckpointOnly, "1")
	}
	switch t.Name() {
	case "TestLegacyArchiveRestorePreservesAClonesUnpushedWork",
		"TestLegacyArchiveRestorePreservesAPublishedClonesDurableReviewRefs",
		"TestAFailedFinalSyncReportsTheStoppedBorrowedSubAgent",
		"TestAFailedSuspendTellsALiveParentAtOnceWhichSubAgentsWereStopped",
		"TestAcceptedStopObservationFailureStaysClosingUntilRecovery",
		"TestAcceptedSuspendFailureIsPublishedWithoutAnObserver",
		"TestDiscardingChangesSinceACheckpointStopsTheSubAgents",
		"TestRepeatedErrorClosePreservesErrorAndResumeRepairs",
		"TestMissingAttachedDirectoryResumesWhenRestored",
		"TestAcceptedRetainedResumeSurvivesHandoffDuringPreparation",
		"TestAcceptedRetainedResumeAfterLaunch",
		"TestAcceptedRetainedResumeCancelledBeforeAcceptance",
		"TestAcceptedRetainedResumeCancelledDuringPreparation",
		"TestAcceptedRetainedResumePreemptedByDestroy",
		"TestAcceptedRetainedResumeWithDormantMove",
		"TestAcceptedRetainedResumeOfReopenedChild",
		"TestCloseRefusesWorkerPromptWithoutHoldingBarrier":
		isolated = isolated.Env(core.LatchRelayMaxProtocol, strconv.FormatUint(uint64(core.RelayProtocolVersion), 10))
	}
	runIsolatedChild(t, isolated)
	return false
}

// resumeNoticeTexts is `notice_texts(state)`: the text of every notice the
// daemon has recorded, in order.
func resumeNoticeTexts(state *RuntimeState) []string {
	var texts []string
	state.notices.With(func(notices *[]surfaceNotice) {
		for _, entry := range *notices {
			texts = append(texts, entry.notice.Text)
		}
	})
	return texts
}

// resumePublicNotices is `RuntimeState::public_notices` (a `cfg(all(test,
// unix))` item of views.rs): the notices that carry public text, with that
// text.
func resumePublicNotices(state *RuntimeState) []wiretypes.RuntimeNotice {
	var public []wiretypes.RuntimeNotice
	state.notices.With(func(notices *[]surfaceNotice) {
		for _, entry := range *notices {
			if entry.publicText == nil {
				continue
			}
			visible := entry.notice
			visible.Text = *entry.publicText
			public = append(public, visible)
		}
	})
	return public
}

// A session whose managed target is gone has no checkpoint to resume and no
// action but Destroy, so the daemon removes its record rather than leaving a
// tombstone for the person to find in the resume dialog. Nothing on that
// automatic path may discard work: a checkout with uncommitted changes stays,
// with its branch, and only the log says where it is.
func TestDiscardingALostSessionRemovesItsRecordButKeepsADirtyCheckout(t *testing.T) {
	skipLocalBareOnWindows(t)
	const child = "MJ_TEST_DISCARD_LOST_CHILD"
	if _, isChild := os.LookupEnv(child); !isChild {
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(daemonTestsModule, t.Name())).
			Env(child, "1").
			IsolatedStore(t.TempDir()))
		return
	}
	installIsolatedWriter(t)
	repository := controller.CommittedRepository(t)
	cleanID := "0123456789abcdef0123456789abcdef"
	dirtyID := "fedcba9876543210fedcba9876543210"
	var lost []core.SessionRecord
	for _, sessionID := range []string{cleanID, dirtyID} {
		session := controller.ManagedWorktreeSession(repository, sessionID)
		session.State = core.SessionStateLost
		session.Checkpoint = nil
		lastError := "working directory is gone"
		session.LastError = &lastError
		resumeSaveSession(t, &session)
		lost = append(lost, session)
	}
	dirtyCheckout := filepath.Join(repository, ".mj/worktrees", dirtyID)
	resumeMust(t, os.WriteFile(filepath.Join(dirtyCheckout, "unsaved.txt"), []byte("work in progress\n"), 0o666))
	clone := controller.ManagedCloneSession(repository, "abc123abc123abc123abc123abc123ff")
	clone.State = core.SessionStateLost
	clone.Checkpoint = nil
	resumeSaveSession(t, &clone)
	lost = append(lost, clone)

	state, _ := resumeStoreRuntimeWithManager(t, cleanID, dirtyID, clone.ID)
	logs := core.NewCapturedLog()
	previous := slog.Default()
	slog.SetDefault(slog.New(logs))
	t.Cleanup(func() { slog.SetDefault(previous) })
	for _, session := range lost {
		state.discardLostSession(t.Context(), session.ID)
	}

	stored, err := store.LoadState()
	resumeMust(t, err)
	if stored.Sessions.ContainsKey(cleanID) || stored.Sessions.ContainsKey(dirtyID) {
		t.Fatalf("a lost session must not leave a record behind: %v", slices.Collect(stored.Sessions.Keys()))
	}
	if _, err := os.Stat(filepath.Join(repository, ".mj/worktrees", cleanID)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("a clean checkout holds nothing, so it goes with the session: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dirtyCheckout, "unsaved.txt")); err != nil {
		t.Fatalf("uncommitted work must survive a discard nobody confirmed: %v", err)
	}
	for _, sessionID := range []string{cleanID, dirtyID} {
		listed := strings.TrimLeft(store.TestGit(repository, []string{"branch", "--list", "mj/" + sessionID}), "*+ ")
		if listed != "mj/"+sessionID {
			t.Fatalf("a discard keeps every session branch: %q", listed)
		}
	}
	notices := resumeNoticeTexts(state)
	for _, sessionID := range []string{cleanID, dirtyID} {
		expected := "Session " + core.ShortID(sessionID) + " was lost because its target or working directory no longer exists. Its record was removed."
		count := 0
		for _, notice := range notices {
			if strings.HasPrefix(notice, expected) {
				count++
			}
		}
		if count != 1 {
			t.Fatalf("each discard reports itself exactly once (%d): %v", count, notices)
		}
	}
	if !stored.Sessions.ContainsKey(clone.ID) {
		t.Error("the owned clone must keep its record for inspection")
	}
	warnings := strings.Join(logs.AtOrAbove(slog.LevelWarn), "\n")
	for id, path := range map[string]string{dirtyID: dirtyCheckout, clone.ID: clone.ManagedWorktree.WorktreeRoot} {
		if strings.Contains(strings.Join(notices, "\n"), path) || !strings.Contains(warnings, fmt.Sprintf("path=%q", path)) {
			t.Errorf("retained path %q belongs only in warnings: notices %v, warnings %s", path, notices, warnings)
		}
		if !slices.ContainsFunc(notices, func(notice string) bool {
			return strings.Contains(notice, core.ShortID(id)) && strings.Contains(notice, "kept") && strings.Contains(notice, "daemon log")
		}) {
			t.Errorf("no guidance to locate retained files for %s: %v", id, notices)
		}
	}
}

// A handoff drain refuses the destroy that discards a lost session. That
// refusal is expected: the record stays, nothing above DEBUG is logged and
// no notice goes out, and a drain that lapses without a handoff leaves the
// discard queued for the next background tick. A real failure is still
// logged as a WARN and reported.
func TestDiscardingALostSessionYieldsToAHandoffDrain(t *testing.T) {
	skipLocalBareOnWindows(t)
	const child = "MJ_TEST_DISCARD_LOST_DRAIN_CHILD"
	if _, isChild := os.LookupEnv(child); !isChild {
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(daemonTestsModule, t.Name())).
			Env(child, "1").
			IsolatedStore(t.TempDir()))
		return
	}
	installIsolatedWriter(t)
	repository := controller.CommittedRepository(t)
	drainedID := "0123456789abcdef0123456789abcdef"
	brokenID := "fedcba9876543210fedcba9876543210"
	for _, sessionID := range []string{drainedID, brokenID} {
		session := controller.ManagedWorktreeSession(repository, sessionID)
		session.State = core.SessionStateLost
		session.Checkpoint = nil
		resumeSaveSession(t, &session)
	}
	state, _ := resumeStoreRuntimeWithManager(t, drainedID, brokenID)
	logs := captureLifecycleLogs(t)
	failed := func(sessionID string) (bool, bool) {
		warned := slices.ContainsFunc(strings.Split(logs.String(), "\n"), func(line string) bool {
			return strings.Contains(line, "level=WARN") && strings.Contains(line, sessionID)
		})
		noticed := slices.ContainsFunc(resumeNoticeTexts(state), func(notice string) bool {
			return strings.HasPrefix(notice, "Session "+core.ShortID(sessionID)+" was lost, but its record could not be removed")
		})
		return warned, noticed
	}

	gate := core.UpgradeGate()
	gate.BeginDraining()
	state.discardLostSession(t.Context(), drainedID)
	if warned, noticed := failed(drainedID); warned || noticed {
		t.Fatalf("a handoff drain is not a failure: WARN %t, notice %t\nlogs:\n%s\nnotices: %v", warned, noticed, logs.String(), resumeNoticeTexts(state))
	}
	if record := resumeDurableRecord(t, drainedID); record == nil || record.State != core.SessionStateLost {
		t.Fatalf("the drain must leave the lost record for later: %+v", record)
	}
	discard := func() {
		t.Helper()
		tasks := async.NewJoinSet[struct{}]()
		state.refreshBackgroundPolicies(t.Context(), tasks)
		for result, ok := tasks.JoinNext(t.Context()); ok; result, ok = tasks.JoinNext(t.Context()) {
			resumeMust(t, result.Err)
		}
	}
	yields := func() int { return strings.Count(logs.String(), "lost-session discard yielded") }
	yielded := yields()
	discard()
	if resumeDurableRecord(t, drainedID) == nil || yields() != yielded {
		t.Fatalf("a background tick during the drain must not retry the discard:\n%s", logs.String())
	}
	gate.ExpireDrainForTest()
	discard()
	if resumeDurableRecord(t, drainedID) != nil {
		t.Fatalf("the first tick after a lapsed drain must discard the lost record:\n%s", logs.String())
	}
	if warned, noticed := failed(drainedID); warned || noticed {
		t.Fatalf("the retried discard succeeded: WARN %t, notice %t\nlogs:\n%s", warned, noticed, logs.String())
	}

	// A checkout git cannot read makes the teardown fail for real.
	resumeMust(t, os.WriteFile(filepath.Join(repository, ".mj/worktrees", brokenID, ".git"), []byte("gitdir: /nonexistent\n"), 0o666))
	state.discardLostSession(t.Context(), brokenID)
	if warned, noticed := failed(brokenID); !warned || !noticed {
		t.Fatalf("a real failure is still reported: WARN %t, notice %t\nlogs:\n%s\nnotices: %v", warned, noticed, logs.String(), resumeNoticeTexts(state))
	}
}

func stoppedArchiveClone(id, workspaceID, source string) core.SessionRecord {
	session := runtimeTestSession(id, workspaceID, core.SessionStateStopped)
	session.UpdatedAt = "2000-01-01T00:00:00Z"
	session.ManagedWorktree = &core.ManagedWorktree{
		Kind:                   core.ManagedCheckoutKindClone,
		SourceProjectDirectory: source,
		SourceRepository:       source,
		WorktreeRoot:           filepath.Join(source, ".mj/clones", id),
		Branch:                 "master",
		Target:                 core.ManagedWorktreeTargetLocal{},
	}
	return session
}

// Hard-won: d3f6b0579b: checkpointless clones monopolized archive rechecks.
func TestArchiveRechecksMakeProgressPastCheckpointlessClones(t *testing.T) {
	if !resumeInIsolatedLiveParentTest(t) {
		return
	}
	installIsolatedWriter(t)
	workspace, err := store.CreateWorkspace("Archive rechecks")
	resumeMust(t, err)
	source := controller.CommittedRepository(t)
	archives := core.CurrentDataLayout().SessionsDir()
	resumeMust(t, os.MkdirAll(archives, 0o777))
	id := func(i int) string { return fmt.Sprintf("%032x", i+1) }
	checked := func(i int) string { return fmt.Sprintf("2000-01-%02dT00:00:00Z", i+1) }
	for i := range 10 {
		session := stoppedArchiveClone(id(i), workspace.ID, source)
		if i >= 5 {
			input := controller.CheckpointArchiveInput(session.ID, 1, nil, nil)
			cp := controller.WriteCheckpointArchiveInput(archives, session.ID, input)
			session.Checkpoint = &cp
			session.Publication = &core.PublicationAssessment{
				RecoverySHA256: cp.Sha256, CheckedAt: checked(i), State: core.PublicationStateUnknown,
			}
		}
		resumeSaveSession(t, &session)
	}
	state := testRuntimeStateLoadingTheStore(t)
	previous := map[string]string{}
	for pass := range 2 {
		_, err := state.archiveAgedSessions(t.Context(), 1)
		resumeMust(t, err)
		stored, err := store.LoadState()
		resumeMust(t, err)
		for i := range 10 {
			session := stored.Sessions.GetShared(id(i))
			if session == nil {
				t.Fatalf("pass %d archived clone %d without proof", pass+1, i)
			}
			p := session.Publication
			if i < 5 {
				if p != nil {
					t.Fatalf("clone %d had no recovery data to assess", i)
				}
				continue
			}
			if p == nil || p.State != core.PublicationStateUnknown || p.CheckedAt <= checked(i) {
				t.Fatalf("pass %d clone %d did not advance on the first pass: %+v", pass+1, i, p)
			}
			if pass == 1 && previous[session.ID] != p.CheckedAt {
				t.Fatalf("clone %d already checked at %s was checked again at %s", i, previous[session.ID], p.CheckedAt)
			}
			previous[session.ID] = p.CheckedAt
		}
	}
}

func TestArchiveRechecksRefillAvailableSlotsAndYieldToHandoff(t *testing.T) {
	if !resumeInIsolatedLiveParentTest(t) {
		return
	}
	ctx, cancel := context.WithTimeout(t.Context(), resumeTestTimeout)
	defer cancel()
	started := make(chan int, 6)
	releaseSecond := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		_, err := runPublicationChecks(ctx, 6, func(ctx context.Context, i int) (bool, error) {
			started <- i
			if i == 1 {
				select {
				case <-releaseSecond:
				case <-ctx.Done():
				}
			} else {
				<-ctx.Done()
			}
			return true, nil
		})
		done <- err
	}()
	// Leave the first check blocked. Completing the second must start the
	// fifth without waiting for the other three to finish.
	var order []int
	for len(order) < 5 {
		select {
		case i := <-started:
			order = append(order, i)
			if len(order) == 4 {
				slices.Sort(order)
				if !slices.Equal(order, []int{0, 1, 2, 3}) {
					t.Fatalf("first checks = %v", order)
				}
				close(releaseSecond)
			}
		case err := <-done:
			t.Fatalf("stopped after %v: %v", order, err)
		case <-ctx.Done():
			t.Fatalf("stuck after %v: %v", order, ctx.Err())
		}
	}
	if order[4] != 4 {
		t.Fatalf("checks = %v, expected the fifth to take the free slot", order)
	}
	core.UpgradeGate().BeginDraining()
	defer core.UpgradeGate().ExpireDrainForTest()
	select {
	case err := <-done:
		resumeMust(t, err)
	case <-ctx.Done():
		t.Fatal("handoff waited for a blocked check")
	}
	if len(started) != 0 {
		t.Fatal("the sixth check started while all four slots were occupied")
	}
}

func changeDuringArchiveWait(t *testing.T, state *RuntimeState, id string, change func()) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), resumeTestTimeout)
	defer cancel()
	guard, turn, started := state.sessionManager.SessionGate.ProjectMemorySyncSlot(id).StartTurn()
	if !started {
		t.Fatal("the live sync slot was busy")
	}
	defer guard.Release()
	done := make(chan error, 1)
	go func() {
		_, err := state.archiveAgedSessions(ctx, 1)
		done <- err
	}()
	select {
	case <-turn.Done():
	case err := <-done:
		t.Fatalf("archive ended before waiting for live sync: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	change()
	guard.Release()
	resumeMust(t, <-done)
}

func TestArchiveRechecksPublicationAfterWaitingForLiveSync(t *testing.T) {
	if !resumeInIsolatedLiveParentTest(t) {
		return
	}
	installIsolatedWriter(t)
	const id = "11111111111111111111111111111111"
	session := stoppedArchiveClone(id, core.DefaultWorkspaceID, controller.CommittedRepository(t))
	archives := core.CurrentDataLayout().SessionsDir()
	resumeMust(t, os.MkdirAll(archives, 0o777))
	input := controller.CheckpointArchiveInput(id, 1, nil, nil)
	input.CanonicalSession.Transcript = append(input.CanonicalSession.Transcript, core.CanonicalTranscriptItem{
		StableID: "prompt", Position: 1, CreatedAtMs: 1_700_000_000_000, LastChangedAtMs: 1_700_000_000_000,
		Body: core.CanonicalTranscriptBodyUser{Content: []json.RawMessage{
			json.RawMessage(`{"type":"text","text":"archive after sync"}`),
		}},
	})
	cp := controller.WriteCheckpointArchiveInput(archives, id, input)
	session.Checkpoint = &cp
	session.Publication = &core.PublicationAssessment{RecoverySHA256: cp.Sha256, State: core.PublicationStatePublished}
	resumeSaveSession(t, &session)
	state := testRuntimeStateLoadingTheStore(t)

	// Let the age scan select this clone, then publish a mirror while teardown
	// is waiting for the previous writer to relinquish the sync slot.
	changeDuringArchiveWait(t, state, id, func() {
		_, err := store.PublishGeneration(id, 1, 1, "build-new", store.MirrorManifestSHA256([]byte("{}")), false)
		resumeMust(t, err)
	})
	current := resumeDurableRecord(t, id)
	if current == nil || current.PublishedMirrorAtMs == nil || current.CurrentPublication() != nil {
		t.Fatal("archive failed to retain the replacement recovery copy without proof")
	}
	if _, err := os.Stat(cp.ArchivePath); err != nil {
		t.Fatalf("archive removed the old checkpoint before revalidation: %v", err)
	}
	days := uint32(1)
	preview, err := state.ArchiveSpacePreview(t.Context(), client.ArchiveSpacePreviewRequest{OlderThanDays: &days})
	resumeMust(t, err)
	if preview.ReclaimableSessions != 0 {
		t.Fatalf("preview still offers the newly mirrored clone: %+v", preview)
	}
}

func TestArchiveWaitKeepsWorkspaceAfterSourceRepair(t *testing.T) {
	if !resumeInIsolatedLiveParentTest(t) {
		return
	}
	installIsolatedWriter(t)
	const id = "11111111111111111111111111111111"
	const origin = "https://example.test/user/project.git"
	session := runtimeTestSession(id, core.DefaultWorkspaceID, core.SessionStateStopped)
	session.UpdatedAt = "2000-01-01T00:00:00Z"
	session.Project = &core.ProjectBundleSnapshot{
		Bundle:         store.LocalBundle(t.TempDir()),
		Identities:     map[string]core.RepositoryIdentity{"project": core.RepositoryIdentityFromRemote(origin)},
		NetworkSources: map[string]core.NetworkGitSource{"project": {FetchURL: origin}},
	}
	indexArchiveSession(t, &session)
	cp := controller.WriteCheckpointGateArchive(t.TempDir(), id, 1)
	session.Checkpoint = &cp
	session.Publication = &core.PublicationAssessment{RecoverySHA256: session.PublicationSHA256(), State: core.PublicationStatePublished}
	resumeSaveSession(t, &session)
	state := testRuntimeStateLoadingTheStore(t)
	changeDuringArchiveWait(t, state, id, func() {
		edited := resumeDurableRecord(t, id)
		edited.Project.NetworkSources["project"] = core.NetworkGitSource{FetchURL: "https://example.test/moved/project.git"}
		resumeSaveSession(t, edited)
	})
	current := resumeDurableRecord(t, id)
	if current == nil || current.CurrentPublication() != nil {
		t.Fatal("a repaired workspace must survive with no current proof")
	}
	if _, err := os.Stat(cp.ArchivePath); err != nil {
		t.Fatal(err)
	}
}

// Hard-won: 1cf34a6773: permanently closed children of managed workspaces waited forever for publication.
func TestArchiveClosedBorrowerOfRunningWorkspace(t *testing.T) {
	if !resumeInIsolatedLiveParentTest(t) {
		return
	}
	installIsolatedWriter(t)
	const parentID = "11111111111111111111111111111111"
	const childID = "22222222222222222222222222222222"
	const siblingID = "33333333333333333333333333333333"
	parent := runtimeTestSession(parentID, core.DefaultWorkspaceID, core.SessionStateRunning)
	resumeSaveSession(t, &parent)
	child := runtimeTestSession(childID, parent.WorkspaceID, core.SessionStateRunning)
	child.UpdatedAt = "2000-01-01T00:00:00Z"
	resumeRegisterSubagent(t, &child, runtimeTestSubagent(childID, parentID), false)
	sibling := runtimeTestSession(siblingID, parent.WorkspaceID, core.SessionStateRunning)
	sibling.UpdatedAt = child.UpdatedAt
	resumeRegisterSubagent(t, &sibling, runtimeTestSubagent(siblingID, parentID), false)
	for _, id := range []string{parentID, childID, siblingID} {
		event := core.MailboxEvent{Key: id, Source: "parent", CreatedAtMs: 1, Body: core.MailboxEventBodyParentMessage{Text: "hello"}}
		_, err := store.EnqueueMailboxEvent(id, id, string(mustJSON(t, event)), false, false)
		resumeMust(t, err)
	}
	// Only the owner can retire a shared target. Exercise a leftover POSIX
	// worker placement too, on platforms where that fixture is valid.
	if runtime.GOOS != "windows" {
		child.Target = core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(t.TempDir(), childID)}
	}
	child.State = core.SessionStateStopped
	// Older versions checked the owner's worktree when archiving a borrower.
	oldRefusal := "Archive kept this session and its recovery data because its managed worktree is unavailable"
	child.LastError = &oldRefusal
	resumeMust(t, store.SaveLifecycleSessionWithCloseKind(&child, core.CloseKindClose))
	sibling.State = core.SessionStateStopped
	resumeMust(t, store.SaveLifecycleSessionWithCloseKind(&sibling, core.CloseKindSuspend))
	exists, err := store.MailboxEventExists(childID)
	resumeMust(t, err)
	if !exists {
		t.Fatal("missing outbox entry before archive")
	}
	state := testRuntimeStateLoadingTheStore(t)
	days := uint32(1)
	preview, err := state.ArchiveSpacePreview(t.Context(), client.ArchiveSpacePreviewRequest{OlderThanDays: &days})
	resumeMust(t, err)
	archived, err := state.archiveAgedSessions(t.Context(), 1)
	resumeMust(t, err)
	if archived != 1 || preview.ReclaimableSessions != 1 {
		t.Fatalf("archived %d sessions, preview predicted %d, want only the closed borrower", archived, preview.ReclaimableSessions)
	}
	if got, ok := resumeDurableState(t, parentID); !ok || got != core.SessionStateRunning {
		t.Fatal("archive disturbed the running workspace owner")
	}
	for _, id := range []string{parentID, childID, siblingID} {
		exists, err := store.MailboxEventExists(id)
		resumeMust(t, err)
		record := resumeDurableRecord(t, id)
		want := id != childID
		if exists != want || (record != nil) != want {
			t.Fatalf("after archive %s session present = %t, outbox present = %t", id, record != nil, exists)
		}
	}
}

func TestArchivingOldChildrenNeedsNoIndexCopyAndPreservesTheParent(t *testing.T) {
	if !resumeInIsolatedLiveParentTest(t) {
		return
	}
	installIsolatedWriter(t)
	workspace, err := store.CreateWorkspace("Top-level archive")
	resumeMust(t, err)
	repository := controller.CommittedRepository(t)
	parentID := "0123456789abcdef0123456789abcdef"
	childID := "33333333333333333333333333333333"
	parent := runtimeTestSession(parentID, workspace.ID, core.SessionStateRunning)
	parent.ProjectDirectory = &repository
	parent.UpdatedAt = "2000-01-01T00:00:00Z"
	archives := core.CurrentDataLayout().SessionsDir()
	resumeMust(t, os.MkdirAll(archives, 0o777))
	input := controller.CheckpointArchiveInput(parentID, 1, nil, nil)
	input.CanonicalSession.Transcript = append(input.CanonicalSession.Transcript, core.CanonicalTranscriptItem{
		StableID:        "prompt",
		Position:        1,
		CreatedAtMs:     1_700_000_000_000,
		LastChangedAtMs: 1_700_000_000_000,
		Body: core.CanonicalTranscriptBodyUser{Content: []json.RawMessage{
			json.RawMessage(`{"type":"text","text":"parent quokka conversation"}`),
		}},
	})
	checkpointMetadata := controller.WriteCheckpointArchiveInput(archives, parentID, input)
	parent.Checkpoint = &checkpointMetadata
	resumeSaveSession(t, &parent)
	child := parent
	child.State = core.SessionStateStopped
	child.ID = childID
	child.Checkpoint = nil
	relation := runtimeTestSubagent(childID, parentID)
	resumeMust(t, store.SaveSubagentSession(&child, &relation))
	parent.State = core.SessionStateStopped
	resumeSaveSession(t, &parent)
	state := testRuntimeStateLoadingTheStore(t)
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	// Changing only a relationship leaves both the recovery identity and
	// timestamp unchanged. Teardown must reload it after the sync wait.
	changeDuringArchiveWait(t, state, childID, func() {
		resumeMust(t, store.SetSubagentResumeWithParent(childID, true))
	})
	if resumeDurableRecord(t, childID) == nil || resumeDurableRecord(t, parentID) == nil {
		t.Fatal("archive removed a family whose child became resumable")
	}
	resumeMust(t, store.SetSubagentResumeWithParent(childID, false))
	archived, err := state.archiveAgedSessions(ctx, 1)
	resumeMust(t, err)
	if archived != 2 {
		t.Fatalf("archived = %d, want 2: the child must not be held back for having no index row", archived)
	}
	archived, err = state.archiveAgedSessions(ctx, 1)
	resumeMust(t, err)
	if archived != 0 {
		t.Fatalf("repeat archive removed %d more sessions", archived)
	}
	stored, err := store.LoadState()
	resumeMust(t, err)
	if stored.Sessions.ContainsKey(parentID) || stored.Sessions.ContainsKey(childID) {
		t.Fatalf("an archived session kept its record: %v", slices.Collect(stored.Sessions.Keys()))
	}
	rows, err := history.QueryRows(ctx, "quokka", 10, func(string) bool { return false }, nil, nil, true, false, false, "", history.NativeScope{})
	resumeMust(t, err)
	var ids []string
	for _, row := range rows {
		ids = append(ids, row.ID)
	}
	if !slices.Equal(ids, []string{parentID}) {
		t.Fatalf("history rows = %v, want [%s]", ids, parentID)
	}
	if _, err := os.Stat(filepath.Join(repository, ".git")); err != nil {
		t.Fatalf("archiving removed the parent's repository: %v", err)
	}
}

// R2-11: a session that was created and destroyed between two SessionWiki
// passes was never findable, because destroy deleted its record and stored
// conversation and no pass had indexed them. `mj sessions --session <id>`
// then said the id "names neither a Mjolnir session nor an indexed one".
// Destroy now indexes the session first.
//
// Hard-won: ab7d7f49: SessionWiki missed a prompted session created and destroyed between syncs.
func TestADestroyedSessionIsStillFoundByItsID(t *testing.T) {
	skipLocalBareOnWindows(t)
	const child = "MJ_TEST_DESTROY_INDEX_CHILD"
	if _, isChild := os.LookupEnv(child); !isChild {
		directory := t.TempDir()
		// The sync walks every harness store under the home directory, so the
		// child gets an empty one of its own, and an index of its own.
		home := filepath.Join(directory, "home")
		resumeMust(t, os.MkdirAll(home, 0o755))
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(daemonTestsModule, t.Name())).
			Env(child, "1").
			IsolatedStore(directory).
			Env(core.SessionIndexEnv, filepath.Join(directory, "sessionwiki")).
			Env("HOME", home).
			Env("XDG_DATA_HOME", filepath.Join(home, ".local/share")).
			Env("XDG_CONFIG_HOME", filepath.Join(home, ".config")))
		return
	}
	installIsolatedWriter(t)
	ctx := t.Context()
	sessionID := "0123456789abcdef0123456789abcdef"
	// Create: a running session.
	session := runtimeTestSession(sessionID, core.DefaultWorkspaceID, core.SessionStateRunning)
	session.Title = "destroyed before any sync"
	resumeSaveSession(t, &session)
	// Prompt: its stored conversation holds a prompt and a reply.
	conversation := core.MaterializedSessionEmpty(sessionID)
	conversation.AppliedEventOrdinal = 2
	conversation.AppliedEventDigest = fmt.Sprintf("%064x", 2)
	lastActivity := int64(1_700_000_000_002)
	conversation.LastActivityAtMs = &lastActivity
	for position, body := range []core.TranscriptBody{
		core.TranscriptBodyUser{Content: []json.RawMessage{json.RawMessage(`{"type":"text","text":"find me after destroy"}`)}},
		core.TranscriptBodyAgent{Chunks: []json.RawMessage{json.RawMessage(`{"content":{"type":"text","text":"noted"}}`)}, Streaming: false},
	} {
		ordinal := uint64(position) + 1
		_, streamed := body.(core.TranscriptBodyAgent)
		var latest *uint64
		if streamed {
			latest = &ordinal
		}
		conversation.Transcript = append(conversation.Transcript, &core.TranscriptItem{
			StableID:                  fmt.Sprintf("item-%d", ordinal),
			Position:                  ordinal,
			LatestContentEventOrdinal: latest,
			CreatedAtMs:               1_700_000_000_000 + int64(ordinal),
			LastChangedAtMs:           1_700_000_000_000 + int64(ordinal),
			Body:                      body,
		})
	}
	resumeMust(t, store.SaveMaterializedSession(&conversation))

	state := testRuntimeStateLoadingTheStore(t)
	resumeMust(t, state.ForceDestroySession(ctx, sessionID, controller.BranchDispositionKeep))

	loaded, err := store.LoadState()
	resumeMust(t, err)
	if loaded.Sessions.ContainsKey(sessionID) {
		t.Fatal("destroy removes the record")
	}
	found, ok, err := state.WikiSession(ctx, sessionID)
	resumeMust(t, err)
	if !ok {
		t.Fatal("the destroyed session is found by its id")
	}
	if found.Status != client.WikiSessionStatusArchived {
		t.Fatalf("status = %v, want archived", found.Status)
	}
	if found.MjolnirSessionID == nil || *found.MjolnirSessionID != sessionID {
		t.Fatalf("mjolnir session id = %v, want %s", found.MjolnirSessionID, sessionID)
	}
	if found.NothingToRestore {
		t.Fatal("the indexed conversation keeps the prompt a restore starts from")
	}

	// A second session has no surviving machine configuration. Destruction
	// must still remove its record and publish a safe warning independently.
	session.ID = "abcdef0123456789abcdef0123456789"
	session.TargetTemplateID = "removed-machine"
	session.Target = core.TargetLocatorSshPodman{
		Host:             "removed.invalid",
		ContainerID:      "gone-container",
		WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{},
	}
	resumeSaveSession(t, &session)
	state.pushNotice(session.ID, "private diagnostic /secret/path")
	// Hard-won: 27c51a34c: unavailable target configuration blocked Destroy too.
	started, err := state.startDestroyStoppedSession(ctx, session.ID, controller.BranchDispositionKeep)
	resumeMust(t, err)
	if _, err := waitStartedLifecycle(ctx, started); err != nil {
		t.Fatal(err)
	}
	loaded, err = store.LoadState()
	resumeMust(t, err)
	if loaded.Sessions.ContainsKey(session.ID) {
		t.Fatal("destroying a session on a removed machine kept its record")
	}
	notices := resumePublicNotices(state)
	if len(notices) != 1 {
		t.Fatalf("public notices = %v", notices)
	}
	if notices[0].SessionID != session.ID {
		t.Fatalf("notice session = %s, want %s", notices[0].SessionID, session.ID)
	}
	if !strings.Contains(notices[0].Text, "Resources may remain") {
		t.Fatalf("notice = %q", notices[0].Text)
	}
	wire, err := core.SerdeJSON(server.ViewerSnapshot{Notices: notices})
	resumeMust(t, err)
	if !strings.Contains(string(wire), "Resources may remain") {
		t.Fatalf("the public notice is missing from the wire: %s", wire)
	}
	if strings.Contains(string(wire), "private diagnostic") {
		t.Fatalf("a private diagnostic crossed the wire: %s", wire)
	}
	if strings.Contains(string(wire), "removed.invalid") {
		t.Fatalf("the removed host crossed the wire: %s", wire)
	}

	repository := controller.CommittedRepository(t)
	parentID := "22222222222222222222222222222222"
	childID := "33333333333333333333333333333333"
	parent := controller.ManagedCloneSession(repository, parentID)
	checkout := parent.ManagedWorktree.WorktreeRoot
	workerRoot := filepath.Join(repository, parentID)
	resumeMust(t, os.MkdirAll(workerRoot, 0o777))
	resumeMust(t, os.WriteFile(filepath.Join(workerRoot, "keep"), []byte("parent worker evidence"), 0o666))
	parent.State = core.SessionStateRunning
	parent.Target = core.TargetLocatorLocalBare{WorkerRoot: workerRoot}
	resumeSaveSession(t, &parent)
	session.ID = childID
	relation := runtimeTestSubagent(childID, parentID)
	resumeMust(t, store.SaveSubagentSession(&session, &relation))
	environment, err := store.SessionEnvironment(parentID)
	resumeMust(t, err)
	if environment == nil {
		t.Fatal("the parent has no environment")
	}
	hasWorker := func(sessionID string) bool {
		t.Helper()
		workers, err := store.EnvironmentWorkers(environment.ID)
		resumeMust(t, err)
		return slices.ContainsFunc(workers, func(worker store.EnvironmentWorker) bool { return worker.SessionID == sessionID })
	}
	// Hard-won: ae628e069: a direct child Destroy lost its writer before a later parent Destroy.
	resumeMust(t, state.ForceDestroySession(ctx, childID, controller.BranchDispositionKeep))
	loaded, err = store.LoadState()
	resumeMust(t, err)
	if loaded.Sessions.ContainsKey(childID) {
		t.Fatal("destroying the child kept its record")
	}
	if !hasWorker(childID) {
		t.Fatal("the child's worker lease was forgotten with its record")
	}
	// Rebuild daemon-owned state from durable records, with no cascade memory.
	state = testRuntimeStateLoadingTheStore(t)
	raw, err := openTestStoreDB("rw")
	resumeMust(t, err)
	defer raw.Close()
	_, err = raw.Exec("CREATE TRIGGER reject_test_destroy BEFORE DELETE ON sessions WHEN OLD.session_id = '22222222222222222222222222222222' BEGIN SELECT RAISE(ABORT, 'test root deletion unavailable'); END;")
	resumeMust(t, err)
	// Hard-won: 5b9868d0d: forgetting an unconfirmed child lost the evidence needed to protect its parent's shared checkout.
	if err := state.ForceDestroySession(ctx, parentID, controller.BranchDispositionKeep); err == nil {
		t.Fatal("destroying the parent succeeded although its record cannot be deleted")
	}
	retained, err := store.LoadState()
	resumeMust(t, err)
	if !retained.Sessions.ContainsKey(parentID) {
		t.Fatal("the parent's record was removed")
	}
	if retained.Sessions.ContainsKey(childID) {
		t.Fatal("the child's record came back")
	}
	if !hasWorker(childID) {
		t.Fatal("the child's worker lease was forgotten")
	}
	if _, err := os.Stat(checkout); err != nil {
		t.Fatalf("the shared checkout went with a failed destroy: %v", err)
	}
	if _, err := os.Stat(filepath.Join(workerRoot, "keep")); err != nil {
		t.Fatalf("the parent's worker evidence went with a failed destroy: %v", err)
	}
	_, err = raw.Exec("DROP TRIGGER reject_test_destroy;")
	resumeMust(t, err)
	resumeMust(t, state.ForceDestroySession(ctx, parentID, controller.BranchDispositionKeep))
	removed, err := store.LoadState()
	resumeMust(t, err)
	if removed.Sessions.ContainsKey(parentID) || removed.Sessions.ContainsKey(childID) {
		t.Fatalf("a destroyed tree kept records: %v", slices.Collect(removed.Sessions.Keys()))
	}
	if _, err := os.Stat(checkout); err != nil {
		t.Fatalf("a surviving child may still write the shared checkout: %v", err)
	}
	if _, err := os.Stat(filepath.Join(workerRoot, "keep")); err != nil {
		t.Fatalf("parent cleanup cannot remove resources still used by its child: %v", err)
	}
	var rootNotices []wiretypes.RuntimeNotice
	for _, notice := range resumePublicNotices(state) {
		if notice.SessionID == parentID {
			rootNotices = append(rootNotices, notice)
		}
	}
	if !slices.ContainsFunc(rootNotices, func(notice wiretypes.RuntimeNotice) bool {
		return strings.Contains(notice.Text, "Resources may remain")
	}) {
		t.Fatalf("the advertised parent notice path reports retained physical resources: %v", rootNotices)
	}
	// Hard-won: 770a4e74c: descendant warnings were invisible under the requested parent ID.
	requested := "77777777777777777777777777777777"
	descendant := "88888888888888888888888888888888"
	root := runtimeTestSession(requested, core.DefaultWorkspaceID, core.SessionStateRunning)
	root.Target = core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(repository, requested)}
	resumeSaveSession(t, &root)
	session.ID = descendant
	relation = runtimeTestSubagent(descendant, requested)
	resumeMust(t, store.SaveSubagentSession(&session, &relation))
	resumeMust(t, state.ForceDestroySession(ctx, requested, controller.BranchDispositionKeep))
	if !slices.ContainsFunc(resumePublicNotices(state), func(notice wiretypes.RuntimeNotice) bool {
		return notice.SessionID == requested && strings.Contains(notice.Text, descendant)
	}) {
		t.Fatalf("the advertised root notice query must include descendant cleanup failures: %v", resumePublicNotices(state))
	}
}

func TestLiveSyncDestroyCancelsWriterBeforeRemovingMirrors(t *testing.T) {
	const child = "MJ_TEST_LIVE_SYNC_DESTROY"
	if _, isChild := os.LookupEnv(child); !isChild {
		directory := t.TempDir()
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(daemonTestsModule, t.Name())).
			Env(child, "1").
			Env("MJ_INSTANCE", "live-sync-destroy").
			IsolatedStore(directory).
			Env("HOME", directory).
			Env(core.SessionIndexEnv, filepath.Join(directory, "sessionwiki")))
		return
	}
	installIsolatedWriter(t)
	for _, scenario := range []struct {
		id      string
		state   core.SessionState
		stopped bool
	}{
		{"0123456789abcdef0123456789abcdef", core.SessionStateRunning, false},
		{"abcdef0123456789abcdef0123456789", core.SessionStateStopped, true},
	} {
		session := runtimeTestSession(scenario.id, core.DefaultWorkspaceID, scenario.state)
		project := t.TempDir()
		session.ProjectDirectory = &project
		resumeSaveSession(t, &session)
		state := testRuntimeStateLoadingTheStore(t)
		directory := core.CurrentDataLayout().SessionMirrorBuildDir(scenario.id, "build-test")
		resumeMust(t, os.MkdirAll(directory, 0o777))
		resumeMust(t, os.WriteFile(filepath.Join(directory, "incomplete"), []byte("partial"), 0o666))
		slot := state.sessionManager.SessionGate.ProjectMemorySyncSlot(scenario.id)
		guard, turn, started := slot.StartTurn()
		if !started {
			t.Fatal("the project memory sync slot is busy")
		}
		writer := make(chan struct{})
		go func() {
			<-turn.Done()
			guard.Release()
			close(writer)
		}()
		if scenario.stopped {
			resumeMust(t, state.archiveStoppedSession(t.Context(), resumeArchiveCandidate(t, scenario.id)))
		} else {
			resumeMust(t, state.ForceDestroySession(t.Context(), scenario.id, controller.BranchDispositionKeep))
		}
		select {
		case <-writer:
		case <-time.After(resumeTestTimeout):
			t.Fatal("the live sync writer was not cancelled")
		}
		if _, err := os.Stat(filepath.Dir(directory)); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("the mirror build directory survived the destroy: %v", err)
		}
	}
}

func TestRetiredHarnessRequiresExplicitDestroy(t *testing.T) {
	const child = "MJ_TEST_RETIRED_HARNESS_DESTROY"
	if _, isChild := os.LookupEnv(child); !isChild {
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(daemonTestsModule, t.Name())).
			Env(child, "1").
			Env("MJ_INSTANCE", "retired-harness-destroy").
			IsolatedStore(t.TempDir()))
		return
	}
	installIsolatedWriter(t)
	ctx := t.Context()
	session := store.CheckpointTestSession("retired-destroy")
	session.State = core.SessionStateDestroying
	resumeSaveSession(t, &session)
	checkRemoved := commitUpgradeForDestroy(t, session.ID)
	resumeMust(t, store.RetireTestHarness(session.ID))
	state := testRuntimeStateLoadingTheStore(t)
	committed, err := store.SubscribeCommittedState()
	resumeMust(t, err)
	state.committed = committed

	// The browser projection reaches `installCapturedRecords` (server_runtime
	// run.rs), a stub until its unit lands.
	var snapshots *async.WatchReceiver[server.ViewerSnapshot]
	skipWhenUnported(t, func() {
		subscribed, err := state.subscribeBrowserViews()
		resumeMust(t, err)
		snapshots = subscribed
	})
	snapshot := snapshots.Borrow()
	if _, listed := snapshot.Sessions.Get(session.ID); listed {
		t.Fatal("a retired session is listed with the supported ones")
	}
	if _, retired := (*snapshot.RetiredSessionIDs.Get())[session.ID]; !retired {
		t.Fatal("a retired session is not in the retired set")
	}

	skipped, err := state.recoverDestruction(ctx, session.ID, nil)
	resumeMust(t, err)
	if !skipped {
		t.Fatal("recovery did not skip the retired session")
	}
	retained, err := store.LoadRetiredHarnessSession(session.ID)
	resumeMust(t, err)
	if retained == nil || retained.OwnedEnvironment == nil {
		t.Fatalf("destruction recovery forgot the retired session or its environment: %+v", retained)
	}
	if retained.OwnedEnvironment.Phase != store.EnvironmentPhaseActive {
		t.Fatalf("environment phase = %v, want active", retained.OwnedEnvironment.Phase)
	}

	started, err := state.admitSessionLifecycle(ctx, client.SessionLifecycleRequestDestroyStopped{SessionID: session.ID})
	resumeMust(t, err)
	if _, err := waitStartedLifecycle(ctx, started); err != nil {
		t.Fatal(err)
	}
	checkRemoved()
	retained, err = store.LoadRetiredHarnessSession(session.ID)
	resumeMust(t, err)
	if retained != nil {
		t.Fatal("an explicit destroy left the retired session")
	}
	_, err = state.browserViews(nil)
	resumeMust(t, err)
	if _, retired := (*snapshots.Borrow().RetiredSessionIDs.Get())[session.ID]; retired {
		t.Fatal("a destroyed retired session is still in the retired set")
	}
}

func TestRetiredHarnessChildIsDestroyedDuringParentDestructionRecovery(t *testing.T) {
	const child = "MJ_TEST_RETIRED_HARNESS_CHILD_DESTROY"
	if _, isChild := os.LookupEnv(child); !isChild {
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(daemonTestsModule, t.Name())).
			Env(child, "1").
			Env("MJ_INSTANCE", "retired-harness-child-destroy").
			IsolatedStore(t.TempDir()))
		return
	}
	installIsolatedWriter(t)
	for _, tc := range []struct {
		name   string
		marked bool
	}{{"legacy", false}, {"interrupted", true}} {
		t.Run(tc.name, func(t *testing.T) {
			parent := store.CheckpointTestSession("supported-parent-" + tc.name)
			parent.Target = core.TargetLocatorLocalBare{WorkerRoot: unstartedLocalBareRoot(parent.ID)}
			retiredChild := store.CheckpointTestSession("retired-child-" + tc.name)
			resumeSaveSession(t, &parent)
			relation := runtimeTestSubagent(retiredChild.ID, parent.ID)
			resumeMust(t, store.SaveSubagentSession(&retiredChild, &relation))
			resumeMust(t, store.RetireTestHarness(retiredChild.ID))
			if tc.marked {
				destroying, err := store.BeginSessionDestroy(parent.ID)
				resumeMust(t, err)
				if !slices.Equal(destroying, []string{retiredChild.ID}) {
					t.Fatalf("destroy began with children %v, want [%s]", destroying, retiredChild.ID)
				}
			} else {
				parent.State = core.SessionStateError
				parent.SetLastFailure(core.SessionFailureDestruction, "destroy failed")
				resumeMust(t, store.SaveLifecycleSession(&parent))
			}

			state := testRuntimeStateLoadingTheStore(t)
			skipped, err := state.recoverDestruction(t.Context(), parent.ID, nil)
			resumeMust(t, err)
			if skipped != tc.marked {
				t.Fatalf("recovery skipped = %v, want %v", skipped, tc.marked)
			}
			if skipped {
				resumeMust(t, state.ForceDestroySession(t.Context(), parent.ID, controller.BranchDispositionKeep))
			}
			if resumeDurableRecord(t, parent.ID) != nil {
				t.Fatal("destroy left the parent")
			}
			retained, err := store.LoadRetiredHarnessSession(retiredChild.ID)
			resumeMust(t, err)
			if retained != nil {
				t.Fatal("destroy left the retired child")
			}
		})
	}
}

func TestRetiredHarnessChildIsStoppedBeforeItsParentSuspends(t *testing.T) {
	const child = "MJ_TEST_RETIRED_HARNESS_CHILD_SUSPEND"
	if _, isChild := os.LookupEnv(child); !isChild {
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(daemonTestsModule, t.Name())).
			Env(child, "1").
			Env("MJ_INSTANCE", "retired-harness-child-suspend").
			IsolatedStore(t.TempDir()))
		return
	}
	installIsolatedWriter(t)
	parent := store.CheckpointTestSession("supported-parent")
	retiredChild := store.CheckpointTestSession("retired-child")
	resumeSaveSession(t, &parent)
	relation := runtimeTestSubagent(retiredChild.ID, parent.ID)
	resumeMust(t, store.SaveSubagentSession(&retiredChild, &relation))
	resumeMust(t, store.RetireTestHarness(retiredChild.ID))

	state := testRuntimeStateLoadingTheStore(t)
	withOwner(state, func(owner *runtimeStateOwner) struct{} {
		if owner.controller().State.Subagents.GetShared(retiredChild.ID) != nil {
			t.Error("a retired child has a typed relation")
		}
		return struct{}{}
	})
	resumeMust(t, state.stopSubagentsBeforeClose(parent.ID, nil, false)(t.Context()))

	retained, err := store.LoadRetiredHarnessSession(retiredChild.ID)
	resumeMust(t, err)
	if retained != nil {
		t.Fatal("suspending the parent left the retired child")
	}
	environment, err := store.SessionEnvironment(parent.ID)
	resumeMust(t, err)
	if environment == nil || environment.Phase != store.EnvironmentPhaseActive {
		t.Fatalf("the parent's environment = %+v, want active", environment)
	}
}

func TestRetiredHarnessStopKeepsIndependentDescendants(t *testing.T) {
	skipLocalBareOnWindows(t)
	const child = "MJ_TEST_RETIRED_HARNESS_INDEPENDENT_DESCENDANTS"
	if _, isChild := os.LookupEnv(child); !isChild {
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(daemonTestsModule, t.Name())).
			Env(child, "1").
			Env("MJ_INSTANCE", "retired-harness-independent-descendants").
			IsolatedStore(t.TempDir()))
		return
	}
	installIsolatedWriter(t)
	root := t.TempDir()
	ctx := t.Context()

	for _, variant := range []string{"supported", "retired", "close-borrower"} {
		session := func(role string) core.SessionRecord {
			id := variant + "-" + role
			record := runtimeTestSession(id, core.DefaultWorkspaceID, core.SessionStateRunning)
			record.Target = core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(root, id)}
			return record
		}
		parent := session("parent")
		borrowerSession := session("borrower")
		sibling := session("sibling")
		bound := session("bound-grandchild")
		independent := session("independent-grandchild")
		workerRoot := func(id string) string { return filepath.Join(root, id) }
		stoppedMarker := func(id string) string { return filepath.Join(root, id+".stopped") }
		installWorker := func(id string) {
			directory := workerRoot(id)
			resumeMust(t, os.MkdirAll(directory, 0o777))
			core.InstallScriptOnlyFake(directory, "hel", "#!/bin/sh\n[ \"$3\" != --help ] || exit 0\ntouch \"$4.stopped\"\n")
		}
		installWorker(borrowerSession.ID)
		installWorker(independent.ID)
		data := filepath.Join(workerRoot(independent.ID), "work")
		resumeMust(t, os.WriteFile(data, []byte("independent work"), 0o666))

		resumeSaveSession(t, &parent)
		borrower := runtimeTestSubagent(borrowerSession.ID, parent.ID)
		borrower.Orchestrator = true
		resumeMust(t, store.SaveSubagentSession(&borrowerSession, &borrower))
		siblingRelation := runtimeTestSubagent(sibling.ID, parent.ID)
		resumeMust(t, store.SaveSubagentSession(&sibling, &siblingRelation))
		boundRelation := runtimeTestSubagent(bound.ID, borrowerSession.ID)
		resumeMust(t, store.SaveSubagentSession(&bound, &boundRelation))
		resumeRegisterSubagent(t, &independent, runtimeTestSubagent(independent.ID, borrowerSession.ID), true)
		shared, err := store.SessionEnvironment(parent.ID)
		resumeMust(t, err)
		before, err := store.SessionEnvironment(independent.ID)
		resumeMust(t, err)
		if shared == nil || before == nil {
			t.Fatalf("%s: missing environments: shared %v, independent %v", variant, shared, before)
		}
		if before.ID == shared.ID {
			t.Fatalf("%s: the independent grandchild shares its ancestors' environment", variant)
		}
		if variant == "close-borrower" {
			stopped := session("stopped-grandchild")
			stopped.State = core.SessionStateStopped
			relation := runtimeTestSubagent(stopped.ID, borrowerSession.ID)
			resumeMust(t, store.SaveSubagentSession(&stopped, &relation))
			installWorker(bound.ID)
			installWorker(stopped.ID)
			installWorker(sibling.ID)

			state := testRuntimeStateLoadingTheStore(t)
			resumeMust(t, state.stopSubagentsBeforeClose(borrowerSession.ID, nil, false)(ctx))
			if _, err := os.Stat(stoppedMarker(bound.ID)); err != nil || resumeDurableRecord(t, bound.ID) != nil {
				t.Errorf("borrower's active child was not stopped and removed (stop marker: %v)", err)
			}
			notice, err := store.LoadStoppedSubagents(borrowerSession.ID)
			resumeMust(t, err)
			if len(notice) != 1 || notice[0].ChildSessionID != bound.ID {
				t.Errorf("borrower's notice = %+v, want only %s", notice, bound.ID)
			}
			for _, kept := range []core.SessionRecord{stopped, sibling, independent, borrowerSession} {
				if record := resumeDurableRecord(t, kept.ID); record == nil || record.State != kept.State {
					t.Errorf("%s did not remain %v", kept.ID, kept.State)
				}
				if _, err := os.Stat(stoppedMarker(kept.ID)); !errors.Is(err, fs.ErrNotExist) {
					t.Errorf("unexpected stop of %s: %v", kept.ID, err)
				}
				if _, err := os.Stat(workerRoot(kept.ID)); err != nil {
					t.Error(err)
				}
			}
			continue
		}
		resumeMust(t, store.RetireTestHarness(borrowerSession.ID))
		if variant == "retired" {
			resumeMust(t, store.RetireTestHarness(bound.ID))
			resumeMust(t, store.RetireTestHarness(independent.ID))
		}

		state := testRuntimeStateLoadingTheStore(t)
		resumeMust(t, state.stopSubagentsBeforeClose(sibling.ID, nil, false)(ctx))
		if _, err := os.Stat(stoppedMarker(borrowerSession.ID)); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("%s: a sibling's close stopped the retired borrower: %v", variant, err)
		}
		if _, err := os.Stat(workerRoot(borrowerSession.ID)); err != nil {
			t.Fatalf("%s: a sibling's close removed the retired borrower's worker: %v", variant, err)
		}
		borrowerEnvironment, err := store.SessionEnvironment(borrowerSession.ID)
		resumeMust(t, err)
		if borrowerEnvironment == nil || borrowerEnvironment.ID != shared.ID {
			t.Fatalf("%s: borrower environment = %+v, want %s", variant, borrowerEnvironment, shared.ID)
		}
		retiredBorrower, err := store.LoadRetiredHarnessSession(borrowerSession.ID)
		resumeMust(t, err)
		if retiredBorrower == nil || retiredBorrower.State != core.SessionStateRunning {
			t.Fatalf("%s: retired borrower = %+v, want running", variant, retiredBorrower)
		}

		resumeMust(t, state.stopSubagentsBeforeClose(parent.ID, nil, false)(ctx))

		notice, err := store.LoadStoppedSubagents(parent.ID)
		resumeMust(t, err)
		if len(notice) != 1 || notice[0].ChildSessionID != sibling.ID {
			t.Errorf("%s: notice = %+v, want only the supported sibling", variant, notice)
		}

		if _, err := os.Stat(stoppedMarker(borrowerSession.ID)); err != nil {
			t.Fatalf("%s: the parent's close did not stop the retired borrower: %v", variant, err)
		}
		if _, err := os.Stat(workerRoot(borrowerSession.ID)); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("%s: the stopped borrower's worker remains: %v", variant, err)
		}
		if environment, err := store.SessionEnvironment(borrowerSession.ID); err != nil || environment != nil {
			t.Fatalf("%s: the stopped borrower still has an environment: %+v, %v", variant, environment, err)
		}
		if retired, err := store.LoadRetiredHarnessSession(borrowerSession.ID); err != nil || retired == nil {
			t.Fatalf("%s: the stopped borrower's retired record = %+v, %v", variant, retired, err)
		}
		workers, err := store.EnvironmentWorkers(shared.ID)
		resumeMust(t, err)
		if !slices.ContainsFunc(workers, func(lease store.EnvironmentWorker) bool { return lease.SessionID == borrowerSession.ID }) {
			t.Fatalf("%s: the shared environment forgot the stopped borrower's lease", variant)
		}
		if retired, err := store.LoadRetiredHarnessSession(bound.ID); err != nil || retired != nil {
			t.Fatalf("%s: the bound grandchild's retired record = %+v, %v", variant, retired, err)
		}
		if record := resumeDurableRecord(t, bound.ID); record != nil {
			t.Fatalf("%s: the bound grandchild's record remains", variant)
		}

		after, err := store.SessionEnvironment(independent.ID)
		resumeMust(t, err)
		if after == nil || after.ID != before.ID {
			t.Fatalf("%s: independent environment = %+v, want %s", variant, after, before.ID)
		}
		if after.Phase != store.EnvironmentPhaseActive {
			t.Fatalf("%s: independent environment phase = %v, want active", variant, after.Phase)
		}
		relation, err := store.LoadSubagent(independent.ID)
		resumeMust(t, err)
		if relation == nil || relation.ParentSessionID != borrowerSession.ID {
			t.Fatalf("%s: independent grandchild relation = %+v", variant, relation)
		}
		var independentState core.SessionState
		if variant == "retired" {
			retired, err := store.LoadRetiredHarnessSession(independent.ID)
			resumeMust(t, err)
			if retired == nil {
				t.Fatalf("%s: the independent grandchild's retired record is gone", variant)
			}
			independentState = retired.State
		} else {
			record := resumeDurableRecord(t, independent.ID)
			if record == nil {
				t.Fatalf("%s: the independent grandchild's record is gone", variant)
			}
			independentState = record.State
		}
		if independentState != core.SessionStateRunning {
			t.Fatalf("%s: independent grandchild state = %v, want running", variant, independentState)
		}
		if _, err := os.Stat(stoppedMarker(independent.ID)); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("%s: the independent grandchild was stopped: %v", variant, err)
		}
		if work, err := os.ReadFile(data); err != nil || string(work) != "independent work" {
			t.Fatalf("%s: the independent grandchild's work = %q, %v", variant, work, err)
		}
	}
}

// resumeTestMetadata is `test_metadata(address)`.
func resumeTestMetadata(address netip.AddrPort) client.DaemonMetadata {
	return client.DaemonMetadata{
		ProtocolVersion: client.ProtocolVersion,
		Pid:             1,
		Address:         address,
		Token:           "right-token",
		StartedAt:       "now",
		BuildVersion:    "test",
		InstanceID:      "",
		Placement:       client.DaemonPlacement{Kind: client.DaemonPlacementKindHost},
	}
}

func TestRemovedHostObservationPreservesCheckpointAsError(t *testing.T) {
	const child = "MJ_TEST_REMOVED_HOST_OBSERVATION"
	if _, isChild := os.LookupEnv(child); !isChild {
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(daemonTestsModule, t.Name())).
			Env(child, "1").
			IsolatedStore(t.TempDir()))
		return
	}
	installIsolatedWriter(t)
	ctx := t.Context()
	workspace, err := store.CreateWorkspace("Removed host")
	resumeMust(t, err)
	session := runtimeTestSession("removed-host", workspace.ID, core.SessionStateRunning)
	session.TargetTemplateID = "removed"
	machine, err := core.NewMachineID("removed")
	resumeMust(t, err)
	session.MachineID = &machine
	session.Target = core.TargetLocatorSshBare{Host: "removed.example.test", Workspace: "/workspace/" + session.ID}
	session.Checkpoint = &core.CheckpointMetadata{
		ArchivePath:   "/isolated/recovery.zip",
		Sha256:        strings.Repeat("a", 64),
		CreatedAt:     "2026-09-03T00:00:00Z",
		EventFrontier: 1,
	}
	resumeSaveSession(t, &session)
	withoutPayload := session
	withoutPayload.ID = "removed-without-payload"
	withoutPayload.Checkpoint = nil
	withoutPayload.Target = core.TargetLocatorSshBare{Host: "removed.example.test", Workspace: "/workspace/" + withoutPayload.ID}
	resumeSaveSession(t, &withoutPayload)
	marked, changed, err := store.MarkRemovedHostSessionMissingIfCurrent(
		withoutPayload.ID,
		"Session target was removed from configuration",
		"2026-12-03T00:00:00Z",
		withoutPayload.UpdatedAt,
	)
	resumeMust(t, err)
	if !changed || marked != core.SessionStateLost {
		t.Fatalf("marking a session without a payload missing = %v (changed %v), want Lost", marked, changed)
	}
	state, _ := resumeStoreRuntimeWithManager(t, session.ID)
	// `enqueue_removed_hosts` (process.rs) is a stub until its unit lands.
	skipWhenUnported(t, func() {
		tasks := async.NewJoinSet[string]()
		inflight := removedHostRefreshes{}
		configPath := core.ConfigPath()
		resumeMust(t, os.MkdirAll(filepath.Dir(configPath), 0o777))
		resumeMust(t, os.WriteFile(configPath, []byte("invalid = ["), 0o666))
		durableState := func() core.SessionState {
			t.Helper()
			record := resumeDurableRecord(t, session.ID)
			if record == nil {
				t.Fatalf("session %s has no durable record", session.ID)
			}
			return record.State
		}
		joinNext := func() bool {
			t.Helper()
			result, more := tasks.JoinNext(ctx)
			if more {
				resumeMust(t, result.Err)
			}
			return more
		}
		enqueueRemovedHosts(state, tasks, inflight)
		if tasks.Len() != 1 {
			t.Fatalf("tasks = %d, want 1", tasks.Len())
		}
		if !joinNext() {
			t.Fatal("the removed-host task ended without a result")
		}
		if got := durableState(); got != core.SessionStateRunning {
			t.Fatalf("state = %v, want Running", got)
		}
		clear(inflight)
		resumeMust(t, os.WriteFile(configPath, []byte("version = 1\n[machines.removed]\nkind = \"ssh\"\nhost = \"removed.example.test\"\n[targets.removed]\nkind = \"bare\"\nmachine = \"removed\"\n"), 0o666))
		enqueueRemovedHosts(state, tasks, inflight)
		if !joinNext() {
			t.Fatal("the removed-host task ended without a result")
		}
		if got := durableState(); got != core.SessionStateRunning {
			t.Fatalf("state = %v, want Running", got)
		}
		clear(inflight)
		resumeMust(t, os.WriteFile(configPath, []byte("version = 1\n[machines.renamed]\nkind = \"ssh\"\nhost = \"removed.example.test\"\n"), 0o666))
		resumeMust(t, state.ReloadController(ctx))
		enqueueRemovedHosts(state, tasks, inflight)
		if !tasks.IsEmpty() {
			t.Fatalf("a renamed machine queued %d removals", tasks.Len())
		}
		resumeMust(t, os.WriteFile(configPath, nil, 0o666))
		resumeMust(t, state.ReloadController(ctx))
		admission, refusal := state.sessionGate().TryEnterForeground(session.ID, "concurrent resume", core.LifecycleOriginPerson)
		if refusal != nil {
			t.Fatalf("the session is busy: %v", refusal.Holders)
		}
		enqueueRemovedHosts(state, tasks, inflight)
		if tasks.Len() != 1 {
			t.Fatalf("tasks = %d, want 1", tasks.Len())
		}
		if !joinNext() {
			t.Fatal("the removed-host task ended without a result")
		}
		if got := durableState(); got != core.SessionStateRunning {
			t.Fatalf("state = %v, want Running", got)
		}
		admission.Release()
		clear(inflight)
		enqueueRemovedHosts(state, tasks, inflight)
		if !joinNext() {
			t.Fatal("the removed-host task ended without a result")
		}
		got := withOwner(state, func(owner *runtimeStateOwner) core.SessionState {
			return owner.controller().State.Sessions.Index(session.ID).State
		})
		if got != core.SessionStateError {
			t.Fatalf("state = %v, want Error", got)
		}
		disposable := session
		disposable.ID = "removed-disposable"
		disposable.Checkpoint = nil
		disposable.Target = core.TargetLocatorSshBare{Host: "removed.example.test", Workspace: "/workspace/" + disposable.ID}
		resumeSaveSession(t, &disposable)
		parked := session
		parked.ID = "removed-parked"
		parked.State = core.SessionStateParked
		parked.Target = core.TargetLocatorSshBare{Host: "removed.example.test", Workspace: "/workspace/" + parked.ID}
		resumeSaveSession(t, &parked)
		resumeMust(t, state.ReloadController(ctx))
		clear(inflight)
		noticesBefore := len(resumeNoticeTexts(state))
		enqueueRemovedHosts(state, tasks, inflight)
		for joinNext() {
		}
		record := resumeDurableRecord(t, disposable.ID)
		if record == nil || record.State != core.SessionStateLost {
			t.Fatalf("disposable record = %+v, want Lost", record)
		}
		// A parked top-level session is reported like the running one.
		if got := resumeDurableRecord(t, parked.ID); got == nil || got.State != core.SessionStateError {
			t.Fatalf("parked record = %+v, want Error", got)
		}
		if notices := resumeNoticeTexts(state)[noticesBefore:]; len(notices) != 2 {
			t.Fatalf("removed-host notices = %v, want one for each session", notices)
		}
		state.discardLostSession(ctx, disposable.ID)
		if resumeDurableRecord(t, disposable.ID) == nil {
			t.Fatal("a lost session on a removed host was discarded")
		}
		resumeMust(t, state.ForceDestroySession(ctx, disposable.ID, controller.BranchDispositionKeep))
		if resumeDurableRecord(t, disposable.ID) != nil {
			t.Fatal("a force destroy kept the record")
		}
	})
}

// Hard-won: 352a87453: queued Resume reused the Running state from before Suspend.
// Hard-won: f9e68d823: queued Resume skipped the deferred Podman cleanup produced by Suspend.
// The reservation decides a sizeless session's size once, at admission,
// and returns that exact allocation for the controller's resume to
// provision with — provisioning never re-resolves against a fresher
// capacity reading than the lease holds.
func TestReserveResumeContainerCapacityResolvesTheSizelessDefaultOnce(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	ctx, cancel := context.WithTimeout(t.Context(), resumeTestTimeout)
	defer cancel()

	config := core.DefaultConfig()
	podman, err := core.UnmarshalTargetTemplateJSON([]byte(`{"kind":"local-podman"}`))
	resumeMust(t, err)
	config.Targets["podman"] = podman
	bundleCPUs, bundleMemory := "20", "40g"
	github := "https://github.com/example/p1.git"
	config.Bundles["sized"] = core.ProjectBundle{
		PrimaryRepo:  "app",
		Repositories: []core.ProjectRepository{{ID: "app", Github: &github, Destination: "app"}},
		CPUs:         &bundleCPUs,
		Memory:       &bundleMemory,
	}
	resumeMust(t, config.Save())
	workspace, err := store.CreateWorkspace("Sizeless resume")
	resumeMust(t, err)
	session := runtimeTestSession("sizeless-resume", workspace.ID, core.SessionStateStopped)
	session.BundleID = "sized"
	session.TargetTemplateID = "podman"
	resumeSaveSession(t, &session)
	state := testRuntimeStateLoadingTheStore(t)

	container := func(cpus, memoryGiB uint64) core.SessionResourceAllocation {
		return core.SessionResourceAllocationContainer{Cpus: cpus, MemoryBytes: memoryGiB << 30}
	}
	capacity, err := state.reserveResumeContainerCapacity(ctx, &client.ResumeSessionRequest{
		SessionID:        session.ID,
		WorkspaceID:      workspace.ID,
		ProfileID:        session.LastProfile,
		TargetTemplateID: "podman",
	}, false)
	resumeMust(t, err)
	capacity.Drop()
	if !reflect.DeepEqual(capacity.allocation, container(20, 40)) {
		t.Fatalf("reserved allocation = %#v, want the bundle default %#v", capacity.allocation, container(20, 40))
	}

	capacity, err = state.reserveResumeContainerCapacity(ctx, &client.ResumeSessionRequest{
		SessionID:          session.ID,
		WorkspaceID:        workspace.ID,
		ProfileID:          session.LastProfile,
		TargetTemplateID:   "podman",
		ResourceAllocation: container(3, 9),
	}, false)
	resumeMust(t, err)
	capacity.Drop()
	if !reflect.DeepEqual(capacity.allocation, container(3, 9)) {
		t.Fatalf("requested allocation = %#v, want %#v", capacity.allocation, container(3, 9))
	}
}

// A stopped session that still holds its target after
// CleanupStoppedTargetForResume restarts that container, so admission leases
// the size it is charged at (its applied size), not the request's or the
// record's. When the applied size is unknown, and for a failed session, a
// stopped one without a target and every other resume, the lease takes the
// request's size first.
func TestReserveResumeContainerCapacityLeasesTheSizeOfAContainerResumeKeeps(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	ctx, cancel := context.WithTimeout(t.Context(), resumeTestTimeout)
	defer cancel()

	config := core.DefaultConfig()
	podman, err := core.UnmarshalTargetTemplateJSON([]byte(`{"kind":"local-podman"}`))
	resumeMust(t, err)
	config.Targets["podman"] = podman
	bundleCPUs, bundleMemory := "20", "64g"
	github := "https://github.com/example/p1.git"
	config.Bundles["sized"] = core.ProjectBundle{
		PrimaryRepo:  "app",
		Repositories: []core.ProjectRepository{{ID: "app", Github: &github, Destination: "app"}},
		CPUs:         &bundleCPUs,
		Memory:       &bundleMemory,
	}
	resumeMust(t, config.Save())
	workspace, err := store.CreateWorkspace("Resume in place capacity")
	resumeMust(t, err)
	container := func(cpus, memoryGiB uint64) core.SessionResourceAllocation {
		return core.SessionResourceAllocationContainer{Cpus: cpus, MemoryBytes: memoryGiB << 30}
	}
	recorded, applied, requested := container(5, 10), container(7, 14), container(3, 9)
	for _, tc := range []struct {
		name     string
		state    core.SessionState
		hasPlace bool
		// settings is the applied snapshot of the container, nil for none.
		settings *core.ContainerSettings
		// request is the size the request asks for, nil for none.
		request core.SessionResourceAllocation
		want    core.SessionResourceAllocation
	}{
		{"stopped with its target", core.SessionStateStopped, true, &core.ContainerSettings{ResourceAllocation: applied}, requested, applied},
		{"stopped with its target and no request", core.SessionStateStopped, true, &core.ContainerSettings{ResourceAllocation: applied}, nil, applied},
		{"stopped with its target and an unknown applied size", core.SessionStateStopped, true, &core.ContainerSettings{}, requested, requested},
		{"stopped with its target and no snapshot", core.SessionStateStopped, true, nil, requested, recorded},
		{"failed with its target", core.SessionStateError, true, &core.ContainerSettings{ResourceAllocation: applied}, requested, requested},
		{"failed with its target and no request", core.SessionStateError, true, &core.ContainerSettings{ResourceAllocation: applied}, nil, recorded},
		{"stopped without a target", core.SessionStateStopped, false, nil, requested, requested},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := strings.NewReplacer(" ", "-", ",", "").Replace(tc.name)
			session := runtimeTestSession(id, workspace.ID, tc.state)
			session.BundleID = "sized"
			session.TargetTemplateID = "podman"
			session.ResourceAllocation = recorded
			if tc.hasPlace {
				containerID, err := core.ResourceName(id)
				resumeMust(t, err)
				session.Target = core.TargetLocatorLocalPodman{ContainerID: containerID, WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{}}
				runtime := core.TargetRuntimeSettingsFromTemplate(podman)
				runtime.ContainerSettings = tc.settings
				session.TargetRuntime = &runtime
			}
			resumeSaveSession(t, &session)
			state := testRuntimeStateLoadingTheStore(t)

			capacity, err := state.reserveResumeContainerCapacity(ctx, &client.ResumeSessionRequest{
				SessionID:          session.ID,
				WorkspaceID:        workspace.ID,
				ProfileID:          session.LastProfile,
				TargetTemplateID:   "podman",
				ResourceAllocation: tc.request,
			}, false)
			resumeMust(t, err)
			capacity.Drop()
			if !reflect.DeepEqual(capacity.allocation, tc.want) {
				t.Fatalf("reserved allocation = %#v, want %#v", capacity.allocation, tc.want)
			}
		})
	}
}

// A reopened kept target is an Error session whose container record already
// charges the pool before its container starts. Resume retried after that
// (the start failed, or the daemon handed off) replaces its own charge, so a
// hard-limit pool that holds the container once admits it again; a larger
// request, which Resume in place cannot give the same container, still faces
// the pool without the old charge on a fresh request. A replay keeps the
// allocation that was admitted before reopening.
func TestReserveResumeContainerCapacityDoesNotChargeAReopenedContainerTwice(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	ctx, cancel := context.WithTimeout(t.Context(), resumeTestTimeout)
	defer cancel()

	config := core.DefaultConfig()
	enforced := true
	config.Targets["strict"] = core.TargetTemplateLocalPodman{ContainerTemplate: core.ContainerTemplate{Image: "unused-test-image", MemoryHardLimit: &enforced}}
	resumeMust(t, config.Save())
	workspace, err := store.CreateWorkspace("Hard pool retry")
	resumeMust(t, err)
	container := func(cpus, memoryGiB uint64) core.SessionResourceAllocation {
		return core.SessionResourceAllocationContainer{Cpus: cpus, MemoryBytes: memoryGiB << 30}
	}
	session := runtimeTestSession("hard-pool-retry", workspace.ID, core.SessionStateError)
	session.TargetTemplateID = "strict"
	session.ResourceAllocation = container(2, 10)
	containerID, err := core.ResourceName(session.ID)
	resumeMust(t, err)
	session.Target = core.TargetLocatorLocalPodman{ContainerID: containerID, WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{}}
	resumeSaveSession(t, &session)
	state := testRuntimeStateFollowingStore(t)

	targetsTx, _ := async.NewWatch(capacityProbeSet{targets: []core.DeploymentCapacityTarget{{
		ID: "local", Host: "local", TargetIDs: []string{"strict"}, Kind: core.DeploymentCapacityKindHost, Local: true,
	}}})
	reading := defaultCapacityReading()
	reading.latest.Usage = &core.DeploymentCapacityUsage{
		CPUPercent: ptrTo(uint8(0)), MemoryTotalBytes: 16 << 30, LogicalCores: 4, Storage: []core.HostStorageSample{},
	}
	_, states := async.NewWatch(capacityReadings{"local": reading})
	refresh, _ := async.NewWatch(uint64(0))
	if !state.capacity.Set(capacityFeed{targets: targetsTx.Subscribe(), states: states, refresh: refresh}) {
		t.Fatal("the capacity feed was already set")
	}

	// The host keeps a reserve back, so 16 GiB of RAM leaves 12.8 GiB: room
	// for the 10 GiB container once, not twice.
	for _, tc := range []struct {
		name                  string
		request               core.SessionResourceAllocation
		refused, reopenedKept bool
	}{
		{"the container's own size", nil, false, false},
		{"the same size requested", container(2, 10), false, false},
		{"a larger restore", container(2, 14), true, false},
		{"ReopenedKept replay", container(2, 14), false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			capacity, err := state.reserveResumeContainerCapacity(ctx, &client.ResumeSessionRequest{
				SessionID:          session.ID,
				WorkspaceID:        workspace.ID,
				ProfileID:          session.LastProfile,
				TargetTemplateID:   "strict",
				ResourceAllocation: tc.request,
			}, tc.reopenedKept)
			if tc.refused {
				if refusal, ok := core.RefusalOf(err); !ok || refusal.Message() == "" {
					t.Fatalf("a request the pool cannot hold was admitted: %v", err)
				}
				return
			}
			resumeMust(t, err)
			capacity.Drop()
			if tc.reopenedKept && !reflect.DeepEqual(capacity.allocation, session.ResourceAllocation) {
				t.Fatalf("replay reserved %#v, want kept allocation %#v", capacity.allocation, session.ResourceAllocation)
			}
		})
	}
}

// With nothing published yet, the sizeless default is resolved inside
// admission from the sample admission itself takes, so the reserved (and
// returned) allocation is clamped to those totals — not left unclamped
// for the sampled admission to refuse.
func TestReserveResumeContainerCapacityClampsToTheAdmissionSample(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	ctx, cancel := context.WithTimeout(t.Context(), resumeTestTimeout)
	defer cancel()

	config := core.DefaultConfig()
	podman, err := core.UnmarshalTargetTemplateJSON([]byte(`{"kind":"local-podman"}`))
	resumeMust(t, err)
	config.Targets["podman"] = podman
	bundleCPUs, bundleMemory := "20", "64g"
	github := "https://github.com/example/p1.git"
	config.Bundles["sized"] = core.ProjectBundle{
		PrimaryRepo:  "app",
		Repositories: []core.ProjectRepository{{ID: "app", Github: &github, Destination: "app"}},
		CPUs:         &bundleCPUs,
		Memory:       &bundleMemory,
	}
	resumeMust(t, config.Save())
	workspace, err := store.CreateWorkspace("Sampled sizeless resume")
	resumeMust(t, err)
	session := runtimeTestSession("sampled-sizeless-resume", workspace.ID, core.SessionStateStopped)
	session.BundleID = "sized"
	session.TargetTemplateID = "podman"
	resumeSaveSession(t, &session)
	state := testRuntimeStateFollowingStore(t)

	if machine, _ := state.containerHost(&config, "podman", nil); machine.reading.latest.Usage != nil {
		t.Fatalf("published usage = %+v, want none before the feed is set", machine.reading.latest.Usage)
	}
	target := core.DeploymentCapacityTarget{
		ID:        "local",
		Host:      "local",
		TargetIDs: []string{"podman"},
		Kind:      core.DeploymentCapacityKindHost,
		Local:     true,
	}
	usage := core.DeploymentCapacityUsage{
		CPUPercent:       ptrTo(uint8(0)),
		MemoryTotalBytes: 40 << 30,
		LogicalCores:     4,
		Storage:          []core.HostStorageSample{},
	}
	targetsTx, _ := async.NewWatch(capacityProbeSet{targets: []core.DeploymentCapacityTarget{target}})
	reading := defaultCapacityReading()
	reading.latest.Usage = &usage
	_, states := async.NewWatch(capacityReadings{"local": reading})
	refresh, _ := async.NewWatch(uint64(0))
	if !state.capacity.Set(capacityFeed{targets: targetsTx.Subscribe(), states: states, refresh: refresh}) {
		t.Fatal("the capacity feed was already set")
	}

	capacity, err := state.reserveResumeContainerCapacity(ctx, &client.ResumeSessionRequest{
		SessionID:        session.ID,
		WorkspaceID:      workspace.ID,
		ProfileID:        session.LastProfile,
		TargetTemplateID: "podman",
	}, false)
	resumeMust(t, err)
	defer capacity.Drop()
	want := core.SessionResourceAllocation(core.SessionResourceAllocationContainer{Cpus: 4, MemoryBytes: 40 << 30})
	if !reflect.DeepEqual(capacity.allocation, want) {
		t.Fatalf("reserved allocation = %#v, want %#v (bundle default clamped to the admission sample)", capacity.allocation, want)
	}
	if capacity.lease == nil {
		t.Fatal("the reservation was not held")
	}
}

// When the admission sample itself is below the launch minimum, the
// sizeless default clamped to it is refused there — the same minimum a
// fresh launch faces — instead of provisioning a size no launch may use.
func TestReserveResumeContainerCapacityRefusesBelowMinimumSample(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	ctx, cancel := context.WithTimeout(t.Context(), resumeTestTimeout)
	defer cancel()

	config := core.DefaultConfig()
	podman, err := core.UnmarshalTargetTemplateJSON([]byte(`{"kind":"local-podman"}`))
	resumeMust(t, err)
	config.Targets["podman"] = podman
	bundleCPUs, bundleMemory := "20", "64g"
	github := "https://github.com/example/p1.git"
	config.Bundles["sized"] = core.ProjectBundle{
		PrimaryRepo:  "app",
		Repositories: []core.ProjectRepository{{ID: "app", Github: &github, Destination: "app"}},
		CPUs:         &bundleCPUs,
		Memory:       &bundleMemory,
	}
	resumeMust(t, config.Save())
	workspace, err := store.CreateWorkspace("Tiny host sizeless resume")
	resumeMust(t, err)
	session := runtimeTestSession("tiny-host-sizeless-resume", workspace.ID, core.SessionStateStopped)
	session.BundleID = "sized"
	session.TargetTemplateID = "podman"
	resumeSaveSession(t, &session)
	state := testRuntimeStateLoadingTheStore(t)

	target := core.DeploymentCapacityTarget{
		ID:        "local",
		Host:      "local",
		TargetIDs: []string{"podman"},
		Kind:      core.DeploymentCapacityKindHost,
		Local:     true,
	}
	usage := core.DeploymentCapacityUsage{
		CPUPercent:       ptrTo(uint8(0)),
		MemoryTotalBytes: 2 << 30,
		LogicalCores:     1,
		Storage:          []core.HostStorageSample{},
	}
	targetsTx, _ := async.NewWatch(capacityProbeSet{targets: []core.DeploymentCapacityTarget{target}})
	reading := defaultCapacityReading()
	reading.latest.Usage = &usage
	_, states := async.NewWatch(capacityReadings{"local": reading})
	refresh, _ := async.NewWatch(uint64(0))
	if !state.capacity.Set(capacityFeed{targets: targetsTx.Subscribe(), states: states, refresh: refresh}) {
		t.Fatal("the capacity feed was already set")
	}

	capacity, err := state.reserveResumeContainerCapacity(ctx, &client.ResumeSessionRequest{
		SessionID:        session.ID,
		WorkspaceID:      workspace.ID,
		ProfileID:        session.LastProfile,
		TargetTemplateID: "podman",
	}, false)
	if err == nil {
		t.Fatalf("reserved allocation = %#v, want the below-minimum refusal", capacity.allocation)
	}
	if !strings.Contains(errorChainText(err), "at least 2 CPUs") {
		t.Fatalf("refusal = %v, want the launch-minimum refusal", err)
	}
	if capacity.lease != nil || capacity.allocation != nil {
		t.Fatalf("held=%v allocation=%#v, want no reservation", capacity.lease != nil, capacity.allocation)
	}
}

func TestQueuedResumeRechecksStateAfterSuspendBeforeReservingCapacity(t *testing.T) {
	skipLocalBareOnWindows(t)
	const child = "MJ_TEST_QUEUED_RESUME_CLEANUP"
	if _, isChild := os.LookupEnv(child); !isChild {
		directory := t.TempDir()
		bin := filepath.Join(directory, "bin")
		resumeMust(t, os.MkdirAll(bin, 0o777))
		container, err := core.ResourceName("queued-resume")
		resumeMust(t, err)
		core.InstallFakeCommand(bin, "podman", strings.NewReplacer("CONTAINER_NAME", container, "CONTAINER_LISTING", string(podmanTestListing(container, "queued-resume", "exited"))).Replace(`
printf '%s\n' "$*" >> "$MJ_TEST_QUEUED_RESUME_PODMAN_LOG"
case "$*" in
    *".State.Running"*) printf 'false\n' ;;
    "container ls "*"--format json") if [ -f "$MJ_TEST_QUEUED_RESUME_REMOVED" ]; then echo "[]"; else echo 'CONTAINER_LISTING'; fi ;;
    "container ls "*) [ -f "$MJ_TEST_QUEUED_RESUME_REMOVED" ] || printf 'fakeid CONTAINER_NAME|exited\n' ;;
    "volume ls "*) ;;
    "container inspect --format "*|"volume inspect --format "*) printf 'true|queued-resume\n' ;;
    "container inspect "*|"container exists "*) [ ! -f "$MJ_TEST_QUEUED_RESUME_REMOVED" ] ;;
    "rm "*) : > "$MJ_TEST_QUEUED_RESUME_REMOVED" ;;
    "stop "*|"volume rm "*|"info"|"exec "*) exit 0 ;;
    *) printf 'unexpected podman arguments: %s\n' "$*" >&2; exit 92 ;;
esac
`))
		path := bin + string(os.PathListSeparator) + os.Getenv("PATH")
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(daemonTestsModule, t.Name())).
			IsolatedStore(directory).
			Env(child, "1").
			Env("PATH", path).
			Env("MJ_TEST_QUEUED_RESUME_PODMAN_LOG", filepath.Join(directory, "podman-calls")).
			Env("MJ_TEST_QUEUED_RESUME_REMOVED", filepath.Join(directory, "removed")))
		return
	}
	installIsolatedWriter(t)
	ctx, cancel := context.WithTimeout(t.Context(), resumeTestTimeout)
	defer cancel()
	config := core.DefaultConfig()
	var template core.ContainerTemplate
	resumeMust(t, json.Unmarshal([]byte(`{"image":"unused-test-image"}`), &template))
	config.Targets["podman"] = core.TargetTemplateLocalPodman{ContainerTemplate: template}
	config.Bundles["project"] = store.LocalBundle("/project")
	resumeMust(t, config.Save())
	session := runtimeTestSession("queued-resume", core.DefaultWorkspaceID, core.SessionStateRunning)
	session.TargetTemplateID = "podman"
	container, err := core.ResourceName(session.ID)
	resumeMust(t, err)
	session.Target = core.TargetLocatorLocalPodman{
		ContainerID:      container,
		WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{},
	}
	archiveDirectory := t.TempDir()
	checkpointMetadata := controller.WriteNetworkCheckpointArchive(archiveDirectory, session.ID, 7)
	session.Checkpoint = &checkpointMetadata
	resumeSaveSession(t, &session)
	state := testRuntimeStateLoadingTheStore(t)
	release := make(chan struct{})
	closing, err := state.startOrJoinLifecycle(ctx, session.ID, lifecycleKindSuspend,
		func(ctx context.Context, _ *RuntimeState, id string, _ LifecycleControl, _ core.SessionAdmission) (daemonLifecycleResult, error) {
			select {
			case <-release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			if _, err := blocking(ctx, func() (struct{}, error) {
				stopping, err := store.ReadDurableSessionRecord(id)
				if err != nil {
					return struct{}{}, err
				}
				if stopping == nil {
					return struct{}{}, errors.New("the suspended session has no record")
				}
				stopping.State = core.SessionStateStopped
				return struct{}{}, store.SaveLifecycleSession(stopping)
			}); err != nil {
				return nil, err
			}
			return daemonLifecycleResultDeferredCleanup{}, nil
		})
	resumeMust(t, err)
	revisions := state.revisions.subscribe()
	defer revisions.Close()
	type resumeStart struct {
		started startedLifecycle
		err     error
	}
	pending := make(chan resumeStart, 1)
	go func() {
		started, err := state.startResumeSession(ctx, client.ResumeSessionRequest{
			SessionID:        session.ID,
			WorkspaceID:      core.DefaultWorkspaceID,
			ProfileID:        "unconfigured-profile",
			TargetTemplateID: "unconfigured-target",
		}, NewLifecycleControl())
		pending <- resumeStart{started: started, err: err}
	}()
	queuedCtx, stopWaiting := context.WithTimeout(ctx, 5*time.Second)
	defer stopWaiting()
	for {
		queued := withOwner(state, func(owner *runtimeStateOwner) bool {
			_, queued := owner.lifecycleIntents[session.ID]
			return queued
		})
		if queued {
			break
		}
		if err := revisions.Changed(queuedCtx); err != nil {
			t.Fatalf("Resume queues before Suspend changes the running record: %v", err)
		}
	}
	if running := resumeDurableRecord(t, session.ID); running == nil || running.State != core.SessionStateRunning {
		t.Fatalf("the record changed before the Suspend was released: %+v", running)
	}
	close(release)
	if _, err := runtimeStateWaitLifecycleResult(ctx, closing); err != nil {
		t.Fatal(err)
	}
	closing.Close()
	var resumed resumeStart
	select {
	case resumed = <-pending:
	case <-ctx.Done():
		t.Fatal("the queued Resume was not admitted")
	}
	resumeMust(t, resumed.err)
	_, err = waitStartedLifecycle(ctx, resumed.started)
	if err == nil || !strings.Contains(errorChainText(err), "unknown target") {
		t.Fatalf("queued Resume must attempt fresh capacity admission rather than report an already-running success: %v", err)
	}
	stored := resumeDurableRecord(t, session.ID)
	if stored == nil || stored.State != core.SessionStateStopped {
		t.Fatalf("stored session = %+v, want Stopped", stored)
	}
	if stored.Target != nil {
		t.Fatalf("Resume must finish Suspend's deferred cleanup before its capacity/provisioning decision: %+v", stored.Target)
	}
	calls, err := os.ReadFile(os.Getenv("MJ_TEST_QUEUED_RESUME_PODMAN_LOG"))
	resumeMust(t, err)
	if !slices.Contains(strings.Split(string(calls), "\n"), "rm --force --ignore "+container) {
		t.Fatalf("podman calls:\n%s", calls)
	}
}

// #1191: `mj destroy` is answered "accepted" before the destroy finishes,
// and a parent's destroy (its sub-agents first, then its own worker) can
// still be running when `mj daemon restart` or `mj daemon stop` asks the
// daemon to stop. Nothing about the destroy is durable, so the graceful stop
// waits for it: the daemon stops only once the destroy has finished, and the
// upgrade handoff names it as work it waits for.
//
// Hard-won: bcbba06e: daemon restart during a non-durable destroy resurrected its parent session.
func TestAGracefulStopWaitsForADestroyInFlight(t *testing.T) {
	skipLocalBareOnWindows(t)
	const child = "MJ_TEST_STOP_DRAINS_DESTROY_CHILD"
	if _, isChild := os.LookupEnv(child); !isChild {
		directory := t.TempDir()
		home := filepath.Join(directory, "home")
		resumeMust(t, os.MkdirAll(home, 0o755))
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(daemonTestsModule, t.Name())).
			Env(child, "1").
			IsolatedStore(directory).
			Env(core.SessionIndexEnv, filepath.Join(directory, "sessionwiki")).
			Env("HOME", home).
			Env("XDG_DATA_HOME", filepath.Join(home, ".local/share")).
			Env("XDG_CONFIG_HOME", filepath.Join(home, ".config")))
		return
	}
	installIsolatedWriter(t)
	ctx := t.Context()
	workspace, err := store.CreateWorkspace("Destroy drain")
	resumeMust(t, err)
	root := t.TempDir()
	parentID := "0123456789abcdef0123456789abcdef"
	childID := "11111111111111111111111111111111"
	parent := runtimeTestSession(parentID, workspace.ID, core.SessionStateRunning)
	project := filepath.Join(root, "project")
	parent.ProjectDirectory = &project
	reports := filepath.Join(root, "project/.mj/agents")
	resumeMust(t, os.MkdirAll(filepath.Join(reports, childID), 0o777))
	resumeMust(t, os.WriteFile(filepath.Join(reports, childID, "report.log"), []byte("destroy evidence"), 0o666))
	parent.Target = core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(root, parentID)}
	resumeSaveSession(t, &parent)
	childSession := runtimeTestSession(childID, workspace.ID, core.SessionStateRunning)
	relation := runtimeTestSubagent(childID, parentID)
	resumeMust(t, store.SaveSubagentSession(&childSession, &relation))

	resumeMust(t, store.RecordSubagentReportDir(childID, filepath.Join(reports, childID)))
	state := testRuntimeStateLoadingTheStore(t)
	metadata := resumeTestMetadata(netip.AddrPortFrom(netip.AddrFrom4([4]byte{127, 0, 0, 1}), 1))
	shutdown := newCancellationToken(context.Background())
	// An operation on the parent that does not stop when cancelled holds the
	// destroy after its sub-agent is gone and before the parent's worker is
	// stopped, the stretch a Codex parent's destroy was in when the restart
	// came.
	release := make(chan struct{})
	started := make(chan struct{})
	holding, err := state.startOrJoinLifecycle(ctx, parentID, lifecycleKindResume,
		func(context.Context, *RuntimeState, string, LifecycleControl, core.SessionAdmission) (daemonLifecycleResult, error) {
			close(started)
			<-release
			return daemonLifecycleResultDone{}, nil
		})
	resumeMust(t, err)
	defer holding.Close()
	// Rust's current-thread test runtime runs the resume's task, which takes
	// the session's admission, before the destroy task it spawns next. Goroutines
	// run in parallel, so the test waits for the same fact: the destroy then
	// finds the operation holding the parent instead of preempting one still
	// waiting for admission.
	select {
	case <-started:
	case <-time.After(20 * time.Second):
		t.Fatal("the earlier operation never started holding the parent")
	}
	destroy := make(chan error, 1)
	go func() { destroy <- state.ForceDestroySession(ctx, parentID, controller.BranchDispositionKeep) }()
	deadline := time.Now().Add(20 * time.Second)
	for {
		if slices.ContainsFunc(core.UpgradeGate().ActiveLabels(), func(label string) bool { return strings.HasPrefix(label, "session destroy") }) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("Destroy must hold handoff admission while preempting earlier work")
		}
		time.Sleep(time.Millisecond)
	}
	loaded, err := store.LoadState()
	resumeMust(t, err)
	if !loaded.Sessions.ContainsKey(childID) {
		t.Fatal("preemption completes before the atomic child snapshot")
	}

	reply, err := handleAction(ctx, client.DaemonActionUpgradeBlockers{}, &metadata, state, shutdown)
	resumeMust(t, err)
	blockers, ok := reply.(client.DaemonReplyUpgradeBlockers)
	if !ok {
		t.Fatalf("expected named blockers, got %#v", reply)
	}
	if !slices.ContainsFunc(blockers.Blockers, func(label string) bool { return strings.HasPrefix(label, "session destroy") }) {
		t.Fatalf("the upgrade handoff waits for the destroy: %v", blockers.Blockers)
	}
	reply, err = handleAction(ctx, client.DaemonActionStop{}, &metadata, state, shutdown)
	resumeMust(t, err)
	if _, done := reply.(client.DaemonReplyDone); !done {
		t.Fatalf("stop reply = %#v, want Done", reply)
	}
	time.Sleep(300 * time.Millisecond)
	if shutdown.Err() != nil {
		t.Fatal("the daemon does not stop under a destroy it accepted")
	}
	select {
	case err := <-destroy:
		t.Fatalf("the destroy finished while an earlier operation held the parent: %v", err)
	default:
	}

	close(release)
	select {
	case <-shutdown.Done():
	case <-time.After(30 * time.Second):
		t.Fatal("the daemon stops once the destroy is done")
	}
	select {
	case err := <-destroy:
		resumeMust(t, err)
	default:
		t.Fatal("the destroy finished before the stop")
	}
	loaded, err = store.LoadState()
	resumeMust(t, err)
	if loaded.Sessions.ContainsKey(parentID) {
		t.Fatal("the destroyed parent kept its record")
	}
	if _, err := os.Stat(filepath.Join(reports, childID)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("parent destroy removes its children's reports: %v", err)
	}
	if _, err := os.Stat(reports); err != nil {
		t.Fatalf("parent destroy keeps the shared report root: %v", err)
	}
}

func TestParentSuspendRecordsOnlyChildrenItStopsAndResumeKeepsFailedChildrenEligible(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !resumeInIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	ctx, cancel := context.WithTimeout(t.Context(), 2*resumeTestTimeout)
	defer cancel()
	workspace, err := store.CreateWorkspace("Owned children")
	resumeMust(t, err)
	parentID := "11111111111111111111111111111111"
	liveID := "22222222222222222222222222222222"
	manualID := "33333333333333333333333333333333"
	parent := runtimeTestSession(parentID, workspace.ID, core.SessionStateProvisioning)
	resumeSaveSession(t, &parent)
	for _, entry := range []struct {
		id     string
		status core.SessionState
	}{
		{liveID, core.SessionStateProvisioning},
		{manualID, core.SessionStateStopped},
	} {
		session := runtimeTestSession(entry.id, workspace.ID, entry.status)
		resumeRegisterSubagent(t, &session, runtimeTestSubagent(entry.id, parentID), true)
	}
	failedID := "44444444444444444444444444444444"
	failed := runtimeTestSession(failedID, workspace.ID, core.SessionStateParked)
	unbootableRoot := filepath.Join(core.CurrentDataLayout().Root(), failedID)
	resumeMust(t, os.Mkdir(unbootableRoot, 0o777))
	failed.Target = core.TargetLocatorLocalBare{WorkerRoot: unbootableRoot}
	resumeRegisterSubagent(t, &failed, runtimeTestSubagent(failedID, parentID), true)
	state, manager := resumeStoreRuntimeWithManager(t, parentID)
	resumeMust(t, state.SuspendSession(ctx, parentID))
	loadFlag := func(id string) bool {
		t.Helper()
		relation, err := store.LoadSubagent(id)
		resumeMust(t, err)
		if relation == nil {
			t.Fatalf("session %s has no sub-agent relation", id)
		}
		return relation.ResumeWithParent
	}
	if !loadFlag(liveID) {
		t.Fatal("the stopped live child is not eligible to resume with its parent")
	}
	if loadFlag(manualID) {
		t.Fatal("a manually stopped child is eligible to resume with its parent")
	}
	if loadFlag(failedID) {
		t.Fatal("a child the parent's suspend could not stop is eligible to resume with its parent")
	}
	if got, found := resumeDurableState(t, failedID); !found || got == core.SessionStateStopped {
		t.Fatalf("failed child state = %v (found %v), want not Stopped", got, found)
	}
	if got, found := resumeDurableState(t, parentID); !found || got != core.SessionStateStopped {
		t.Fatalf("parent state = %v (found %v), want Stopped", got, found)
	}
	if got, found := resumeDurableState(t, liveID); !found || got != core.SessionStateStopped {
		t.Fatalf("live child state = %v (found %v), want Stopped", got, found)
	}

	// An already-running parent must retry a child's Resume. With no recovery
	// archive, the failure leaves its eligibility available on the next retry.
	resumeMust(t, manager.publisher.Publish(ctx, parentID, client.ManagedSessionView{Connected: true}))
	resumeWaitConnected(t, manager, parentID)
	parent.State = core.SessionStateRunning
	resumeSaveLifecycleSession(t, &parent)
	request := resumeRequest(parentID, workspace.ID, "codex", "local")
	for range 2 {
		resumeMust(t, state.ResumeSession(ctx, request))
		if !loadFlag(liveID) {
			t.Fatal("a failed child Resume cleared the child's eligibility")
		}
		if loadFlag(manualID) {
			t.Fatal("a parent Resume made a manually stopped child eligible")
		}
	}
	resumeMust(t, state.SuspendSession(ctx, liveID))
	if loadFlag(liveID) {
		t.Fatal("explicit suspend cleared eligibility on a stopped child")
	}
}

// resumeDeferredCleanupSession is `DEFERRED_CLEANUP_TEST_SESSION`.
const resumeDeferredCleanupSession = "0123456789abcdef0123456789abcdef"

// resumeDeferredCleanupScript is the fake `podman` of `deferred_cleanup_test`.
// Absence comes from successful listings: no container, and the volumes whose
// state files exist.
const resumeDeferredCleanupScript = `#!/bin/sh
set -eu
case "$1 ${2-}" in
    'container inspect'|'container exists') exit 1 ;;
    'rm --force'|'info ') exit 0 ;;
    # Absence comes from successful listings: no container, and the volumes
    # whose state files exist.
    'container ls') if [ "$6" = json ]; then echo '[]'; fi ;;
    'volume ls')
        [ ! -f "$MJ_DEFERRED_CLEANUP_TEST_ROOT/volume" ] || echo '{container}-workspace'
        [ ! -f "$MJ_DEFERRED_CLEANUP_TEST_ROOT/replacement-volume" ] || echo '{container}-replacement'
        ;;
    'volume inspect')
        case "$5" in
            '{container}-workspace') file=volume ;;
            '{container}-replacement') file=replacement-volume ;;
            *) exit 1 ;;
        esac
        [ -f "$MJ_DEFERRED_CLEANUP_TEST_ROOT/$file" ] || exit 1
        printf '%s\n' 'true|{session}'
        ;;
    'volume rm')
        echo "$4" >> "$MJ_DEFERRED_CLEANUP_TEST_ROOT/removals"
        case "$4" in
            '{container}-workspace') ;;
            '{container}-replacement') rm "$MJ_DEFERRED_CLEANUP_TEST_ROOT/replacement-volume"; exit ;;
            *) exit 125 ;;
        esac
        if test "$MJ_DEFERRED_CLEANUP_TEST_PHASE" != recovery && ! test -f "$MJ_DEFERRED_CLEANUP_TEST_ROOT/removal-started"; then
            head -c 131072 /dev/zero >&2
            printf '%s %s\n' "$PPID" "$$" > "$MJ_DEFERRED_CLEANUP_TEST_ROOT/removal-started.pending"
            mv "$MJ_DEFERRED_CLEANUP_TEST_ROOT/removal-started.pending" "$MJ_DEFERRED_CLEANUP_TEST_ROOT/removal-started"
            exec /bin/sleep 60
        fi
        rm "$MJ_DEFERRED_CLEANUP_TEST_ROOT/volume"
        ;;
    *) exit 125 ;;
esac
`

// resumeDeferredCleanupTest is `deferred_cleanup_test`: it runs the calling
// test alone in a child for each of the phases, with a fake `podman`, and
// reports the root and phase of the child it is in (false in the parent,
// which returns once every phase has passed).
func resumeDeferredCleanupTest(t *testing.T, phases ...string) (root string, phase string, isChild bool) {
	t.Helper()
	const rootKey = "MJ_DEFERRED_CLEANUP_TEST_ROOT"
	const phaseKey = "MJ_DEFERRED_CLEANUP_TEST_PHASE"
	if root, isChild := os.LookupEnv(rootKey); isChild {
		return root, os.Getenv(phaseKey), true
	}
	root = t.TempDir()
	bin := filepath.Join(root, "bin")
	resumeMust(t, os.Mkdir(bin, 0o777))
	container, err := core.ResourceName(resumeDeferredCleanupSession)
	resumeMust(t, err)
	core.InstallFakeCommand(bin, "podman", strings.NewReplacer("{container}", container, "{session}", resumeDeferredCleanupSession).Replace(resumeDeferredCleanupScript))
	path := bin + string(os.PathListSeparator) + os.Getenv("PATH")
	home := filepath.Join(root, "home")
	resumeMust(t, os.Mkdir(home, 0o777))
	for _, phase := range phases {
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(daemonTestsModule, t.Name())).
			Env(rootKey, root).
			Env(phaseKey, phase).
			Env("PATH", path).
			Env("HOME", home).
			Env("XDG_DATA_HOME", filepath.Join(home, ".local/share")).
			Env("XDG_CONFIG_HOME", filepath.Join(home, ".config")).
			Env(core.SessionIndexEnv, filepath.Join(root, "sessionwiki")).
			IsolatedStore(root))
	}
	return "", "", false
}

// resumeStartDeferredCleanupTest is `start_deferred_cleanup_test`: a daemon
// runtime over a stopped Podman session whose retained storage a fake
// `podman` removes.
func resumeStartDeferredCleanupTest(t *testing.T, root string) (*RuntimeState, *WorkerUpgradeCoordinator) {
	t.Helper()
	loaded := controller.StoppedPodmanCleanupController(resumeDeferredCleanupSession)
	checkpointMetadata := controller.WriteNetworkCheckpointArchive(root, resumeDeferredCleanupSession, 7)
	loaded.State.Sessions.GetMut(resumeDeferredCleanupSession).Checkpoint = &checkpointMetadata
	resumeMust(t, loaded.Config.Save())
	controller.PersistControllerFixture(&loaded)
	resumeMust(t, os.WriteFile(filepath.Join(root, "volume"), nil, 0o666))
	resumeMust(t, os.WriteFile(filepath.Join(root, "replacement-volume"), nil, 0o666))
	remote, err := sessionruntime.SpawnRemoteSessionManager(t.Context())
	resumeMust(t, err)
	t.Cleanup(remote.Shutdown.Close)
	recovery := remote.Control.SessionGate
	upgrades := WorkerUpgradeCoordinatorSpawn(remote.Control, recovery)
	current, err := controller.ControllerLoad()
	resumeMust(t, err)
	return runtimeStateNewWithControllerLoader(remote.Control, current, recovery, upgrades.Observer(), controller.ControllerLoad), upgrades
}

// resumeWaitForCleanupRemoval is `wait_for_cleanup_removal`: the process ids
// of the held removal command, once it started and before the cleanup settled.
func resumeWaitForCleanupRemoval(t *testing.T, root string, result lifecycleWatch) []uint32 {
	t.Helper()
	defer result.Close()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if pids, err := os.ReadFile(filepath.Join(root, "removal-started")); err == nil {
			var parsed []uint32
			for _, field := range strings.Fields(string(pids)) {
				pid, err := strconv.ParseUint(field, 10, 32)
				resumeMust(t, err)
				parsed = append(parsed, uint32(pid))
			}
			return parsed
		}
		if outcome := result.BorrowAndUpdate(); outcome != nil {
			t.Fatalf("deferred cleanup settled before its held removal command: %+v", outcome)
		}
		if time.Now().After(deadline) {
			t.Fatal("deferred cleanup reached its exact removal command")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// resumeWaitForCleanupProcessesGone waits for the processes the fake removal
// command recorded to vanish. The cancelled command's group gets SIGKILL and
// its leader is reaped, but a descendant can still be observed for a moment
// while the pending signal is delivered, so one immediate sample cannot
// distinguish that from a process the shutdown left behind.
func resumeWaitForCleanupProcessesGone(t *testing.T, pids []uint32) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for _, pid := range pids {
		for client.ProcessIsAlive(pid) {
			if time.Now().After(deadline) {
				t.Fatalf("process %d of the removal command survived the shutdown", pid)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
}

// resumeArchivableStoppedSession gives the stopped deferred-cleanup session a
// conversation and a checkpoint archive, an old update time and a project
// directory, so the archive job selects it.
func resumeArchivableStoppedSession(t *testing.T) {
	t.Helper()
	id := resumeDeferredCleanupSession
	stopped := resumeDurableRecord(t, id)
	if stopped == nil {
		t.Fatalf("session %s has no durable record", id)
	}
	input := controller.CheckpointArchiveInput(id, 1, []checkpoint.RepositorySnapshot{controller.NetworkCheckpointRepository(id)}, nil)
	input.CanonicalSession.Transcript = append(input.CanonicalSession.Transcript, core.CanonicalTranscriptItem{
		StableID:        "prompt",
		Position:        1,
		CreatedAtMs:     1_700_000_000_000,
		LastChangedAtMs: 1_700_000_000_000,
		Body: core.CanonicalTranscriptBodyUser{Content: []json.RawMessage{
			json.RawMessage(`{"type":"text","text":"archive this session"}`),
		}},
	})
	archives := core.CurrentDataLayout().SessionsDir()
	resumeMust(t, os.MkdirAll(archives, 0o777))
	archived := controller.WriteCheckpointArchiveInput(archives, id, input)
	stopped.Checkpoint = &archived
	repository := controller.CommittedRepository(t)
	stopped.ProjectDirectory = &repository
	stopped.UpdatedAt = "2000-01-01T00:00:00Z"
	resumeSaveSession(t, stopped)
}

// Hard-won: #1628: pre-admission teardown could make handoff wait on automatic cleanup.
func TestDeferredCleanupSerializesQueuedDestroyAndArchiveWithoutHoldingHandoff(t *testing.T) {
	skipLocalBareOnWindows(t)
	root, _, isChild := resumeDeferredCleanupTest(t, "queue")
	if !isChild {
		return
	}
	installIsolatedWriter(t)
	id := resumeDeferredCleanupSession
	ctx, cancel := context.WithTimeout(t.Context(), 2*resumeTestTimeout)
	defer cancel()
	state, upgrades := resumeStartDeferredCleanupTest(t, root)
	resumeArchivableStoppedSession(t)
	foreground, refusal := state.sessionGate().TryEnterForeground(id, "replacement", core.LifecycleOriginPerson)
	if refusal != nil {
		t.Fatalf("the session is busy: %v", refusal.Holders)
	}
	cleanup, err := state.startDeferredCleanup(ctx, id)
	resumeMust(t, err)
	if labels := core.UpgradeActiveLabels(); len(labels) != 0 {
		t.Fatalf("a cleanup waiting for its session holds the handoff: %v", labels)
	}
	if _, err := os.Stat(filepath.Join(root, "removal-started")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the removal started while the session was busy: %v", err)
	}
	foreground.Release()
	resumeWaitForCleanupRemoval(t, root, cleanup.Clone())
	if replacement, refusal := state.sessionGate().TryEnterForeground(id, "replacement", core.LifecycleOriginPerson); refusal == nil {
		replacement.Release()
		t.Fatal("the cleanup does not hold its session")
	}

	metadata := resumeTestMetadata(netip.AddrPortFrom(netip.AddrFrom4([4]byte{127, 0, 0, 1}), 0))
	shutdown := newCancellationToken(context.Background())
	destroyed := make(chan error, 1)
	go func() { destroyed <- state.TerminalDestroyStoppedSession(ctx, id) }()
	archived := make(chan struct {
		count int
		err   error
	}, 1)
	go func() {
		count, err := state.archiveAgedSessions(ctx, 1)
		archived <- struct {
			count int
			err   error
		}{count, err}
	}()
	queuedBy := time.Now().Add(5 * time.Second)
	for {
		select {
		case err := <-destroyed:
			t.Fatalf("the destroy ended before it queued: %v", err)
		case outcome := <-archived:
			t.Fatalf("the archive ended before it queued: %+v", outcome)
		default:
		}
		queued := withOwner(state, func(owner *runtimeStateOwner) bool { return len(owner.lifecycleIntents[id]) == 2 })
		if queued {
			break
		}
		if time.Now().After(queuedBy) {
			t.Fatal("both teardown requests enter the same lifecycle queue")
		}
		time.Sleep(time.Millisecond)
	}
	owned := withOwner(state, func(owner *runtimeStateOwner) bool { return owner.lifecycle[id].result.SameChannel(cleanup) })
	if !owned {
		t.Fatal("the deferred cleanup no longer owns the session")
	}
	reply, err := handleAction(ctx, client.DaemonActionPrepareUpgrade{}, &metadata, state, shutdown)
	resumeMust(t, err)
	if _, done := reply.(client.DaemonReplyDone); !done {
		t.Fatalf("prepare upgrade reply = %#v, want Done", reply)
	}
	if err := <-destroyed; err == nil || !isUpgradeHandoffRefusal(err) {
		t.Fatalf("the queued destroy = %v, want the handoff refusal", err)
	}
	outcome := <-archived
	resumeMust(t, outcome.err)
	if outcome.count != 0 {
		t.Fatalf("archived = %d, want 0", outcome.count)
	}
	resumeMust(t, upgrades.Shutdown(ctx))
	resumeMust(t, state.cancelAndWaitLifecycles(ctx))
	removals, err := os.ReadFile(filepath.Join(root, "removals"))
	resumeMust(t, err)
	if lines := strings.Count(string(removals), "\n"); lines != 1 {
		t.Fatalf("removals = %q, want one line", removals)
	}
	if _, err := os.Stat(filepath.Join(root, "replacement-volume")); err != nil {
		t.Fatalf("the replacement volume is gone: %v", err)
	}
}

// Hard-won: #1628: archive running retained storage cleanup before automatic cleanup held handoff admission.
func TestDeferredCleanupInsideArchiveYieldsHandoffWithoutDestroyingSession(t *testing.T) {
	skipLocalBareOnWindows(t)
	root, _, isChild := resumeDeferredCleanupTest(t, "archive")
	if !isChild {
		return
	}
	log := core.NewCapturedLog()
	slog.SetDefault(slog.New(log))
	installIsolatedWriter(t)
	id := resumeDeferredCleanupSession
	ctx, cancel := context.WithTimeout(t.Context(), 2*resumeTestTimeout)
	defer cancel()
	state, upgrades := resumeStartDeferredCleanupTest(t, root)
	resumeArchivableStoppedSession(t)

	archived := make(chan struct {
		count int
		err   error
	}, 1)
	go func() {
		count, err := state.archiveAgedSessions(ctx, 1)
		archived <- struct {
			count int
			err   error
		}{count, err}
	}()
	var pids []uint32
	startedBy := time.Now().Add(5 * time.Second)
	for pids == nil {
		select {
		case outcome := <-archived:
			t.Fatalf("the archive ended before it reached the removal command: %+v", outcome)
		default:
		}
		if text, err := os.ReadFile(filepath.Join(root, "removal-started")); err == nil {
			pids = []uint32{}
			for _, field := range strings.Fields(string(text)) {
				pid, err := strconv.ParseUint(field, 10, 32)
				resumeMust(t, err)
				pids = append(pids, uint32(pid))
			}
			break
		}
		if time.Now().After(startedBy) {
			t.Fatal("archive reached the stopped session's retained removal command")
		}
		time.Sleep(5 * time.Millisecond)
	}

	metadata := resumeTestMetadata(netip.AddrPortFrom(netip.AddrFrom4([4]byte{127, 0, 0, 1}), 0))
	shutdown := newCancellationToken(context.Background())
	reply, err := handleAction(ctx, client.DaemonActionPrepareUpgrade{}, &metadata, state, shutdown)
	resumeMust(t, err)
	if _, done := reply.(client.DaemonReplyDone); !done {
		t.Fatalf("prepare upgrade reply = %#v, want Done", reply)
	}
	if shutdown.Err() == nil {
		t.Fatal("the handoff did not stop the daemon")
	}
	resumeMust(t, upgrades.Shutdown(ctx))
	cancelled, stopCancelling := context.WithTimeout(ctx, 3*time.Second)
	defer stopCancelling()
	if err := state.cancelAndWaitLifecycles(cancelled); err != nil {
		t.Fatalf("shutdown must interrupt archive's retained storage cleanup: %v", err)
	}
	outcome := <-archived
	resumeMust(t, outcome.err)
	if outcome.count != 0 {
		t.Fatalf("archived = %d, want 0", outcome.count)
	}
	for _, line := range log.AtOrAbove(slog.LevelWarn) {
		if strings.Contains(line, "could not archive a stopped session") || strings.Contains(line, "could not record failed session action") {
			t.Fatalf("unexpected warning: %v", log.AtOrAbove(slog.LevelWarn))
		}
	}
	if notices := resumeNoticeTexts(state); len(notices) != 0 {
		t.Fatalf("notices = %v, want none", notices)
	}
	resumeWaitForCleanupProcessesGone(t, pids)
	retained := resumeDurableRecord(t, id)
	if retained == nil || retained.State != core.SessionStateStopped {
		t.Fatalf("retained session = %+v, want Stopped", retained)
	}
	if retained.Target == nil {
		t.Fatal("the stopped session lost its retained target")
	}
	for _, name := range []string{"volume", "replacement-volume"} {
		if _, err := os.Stat(filepath.Join(root, name)); err != nil {
			t.Fatalf("%s is gone: %v", name, err)
		}
	}
}

func restartableQuiescedClone(t *testing.T) *liveClone {
	t.Helper()
	clone := quiescedCloneWithAnUnpushedCommit(t)
	_, _, err := core.ConfigUpdate(func(config *core.Config) (struct{}, error) {
		config.Targets["removed-local"] = core.TargetTemplateLocalBare{}
		config.Bundles["remote-project-abcdef"] = store.LocalBundle(clone.checkout)
		return struct{}{}, nil
	})
	resumeMust(t, err)
	resumeMust(t, clone.channels.Shutdown.Shutdown(t.Context()))
	root := filepath.Join(clone.directory, core.LatchRelaySession)
	enableFencedWorkerFixture(t)
	// The current worker prepares the harness before replacing the live
	// checkpoint worker. Keep its script beside the resolved binary.
	source := filepath.Join(t.TempDir(), "hel")
	resumeMust(t, os.Link(core.FakeWorkerDispatcher(), source))
	t.Setenv("MJ_WORKER_BINARY", source)
	resumeMust(t, os.Link(filepath.Join(root, "hel.script"), source+".script"))
	resumeMust(t, os.WriteFile(filepath.Join(root, "hel.script"), []byte(
		"[ \"$2\" = prepare-harness ] && exit 0\n"+
			"[ \"$2\" = liveness ] && { echo alive; exit 0; }\n"+
			"[ \"$2\" = stop ] && exit 0\n"+
			"[ \"$2\" = run ] && exit 0\n"+
			restartableLatchProxy(clone.relayRoot)+
			"echo unexpected command \"$@\" >&2; exit 1\n"), 0600))
	return clone
}

func (clone *liveClone) requireHarnessLaunch(t *testing.T) {
	t.Helper()
	root := filepath.Join(clone.directory, core.LatchRelaySession)
	launch, err := core.WorkerLaunchConfigRead(filepath.Join(root, core.FencedWorkerSettingsFile))
	resumeMust(t, err)
	if launch.RunMode != core.WorkerRunModeHarness {
		t.Fatalf("resumed worker mode = %v, want harness", launch.RunMode)
	}
}

// Hard-won: #1709: repeated close of an Error session cycled through Closing.
func TestRepeatedErrorClosePreservesErrorAndResumeRepairs(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !inIsolatedLiveParentTest(t, "repeated_error_close_preserves_error_and_resume_repairs") {
		return
	}
	installIsolatedWriter(t)
	clone := restartableQuiescedClone(t)
	channels, state := serveLiveSession(t, clone.relayRoot, false)
	loaded, err := store.LoadSessionRecord(core.LatchRelaySession)
	resumeMust(t, err)
	if loaded == nil {
		t.Fatal("the session has no record")
	}
	session := *loaded
	session.State = core.SessionStateError
	// The stand-in can checkpoint an attached checkout.
	session.ManagedWorktree = nil
	session.Checkout = nil
	checkout := clone.checkout
	session.ProjectDirectory = &checkout
	resumeSaveSession(t, &session)
	operation := retainedStartupTestMove(&session)
	operation.Phase = core.MovePhaseCancelled
	operation.CancellationRequested = true
	operation.QueueAdmissionStarted = false
	operation.RecoverySession = nil
	resumeMust(t, store.SaveMoveOperation(&operation))
	parentID := "17090000000000000000000000000001"
	parent := runtimeTestSession(parentID, session.WorkspaceID, core.SessionStateRunning)
	resumeSaveSession(t, &parent)
	relation := runtimeTestSubagent(core.LatchRelaySession, parentID)
	resumeMust(t, store.SaveSubagentSession(&session, &relation))
	// rusqlite's `Connection::open` waits five seconds for a lock.
	raw, err := sql.Open("sqlite", "file:"+store.DatabasePath()+"?mode=rw&_pragma=busy_timeout(5000)")
	resumeMust(t, err)
	defer func() {
		if err := raw.Close(); err != nil {
			t.Errorf("close the store database: %v", err)
		}
	}()
	_, err = raw.Exec("UPDATE session_moves SET close_requested_operation_id=operation_id WHERE session_id=?1", core.LatchRelaySession)
	resumeMust(t, err)
	_, err = raw.Exec("CREATE TRIGGER forbid_error_to_closing BEFORE UPDATE OF state ON sessions WHEN OLD.state='error' AND NEW.state='closing' BEGIN SELECT RAISE(ABORT, 'error state changed to closing'); END;")
	resumeMust(t, err)
	for _, inPlace := range []bool{false, true} {
		operation.InPlace = inPlace
		if inPlace {
			operation.InPlaceState = core.InPlaceMoveState{Kind: core.InPlaceMoveStateSettledOnDestination}
		} else {
			operation.InPlaceState = core.InPlaceMoveState{Kind: core.InPlaceMoveStateUnfenced}
		}
		resumeMust(t, store.SaveMoveOperation(&operation))
		for range 2 {
			ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
			err := state.SuspendSession(ctx, core.LatchRelaySession)
			cancel()
			if err == nil {
				t.Fatal("the suspend of an Error session with a sealed Move checkpoint succeeded")
			}
			if !strings.Contains(errorChainText(err), "sealed Move checkpoint") {
				t.Fatalf("error = %s", errorChainText(err))
			}
			got, present, err := store.LoadSessionState(core.LatchRelaySession)
			resumeMust(t, err)
			if !present || got != core.SessionStateError {
				t.Fatalf("session state = %v (present %v), want Error", got, present)
			}
			active, err := orchestratorActiveChildrenSync(parentID)
			resumeMust(t, err)
			if len(active) != 0 {
				t.Fatalf("active children = %+v, want none", active)
			}
			var marker sql.NullString
			resumeMust(t, raw.QueryRow("SELECT close_requested_operation_id FROM session_moves WHERE session_id=?1", core.LatchRelaySession).Scan(&marker))
			if !marker.Valid || marker.String != operation.OperationID {
				t.Fatalf("close marker = %+v, want %q", marker, operation.OperationID)
			}
		}
	}
	operation.InPlace = false
	operation.InPlaceState = core.InPlaceMoveState{Kind: core.InPlaceMoveStateUnfenced}
	resumeMust(t, store.SaveMoveOperation(&operation))
	_, err = raw.Exec("DROP TRIGGER forbid_error_to_closing")
	resumeMust(t, err)
	request := client.ResumeSessionRequest{
		SessionID:           core.LatchRelaySession,
		WorkspaceID:         session.WorkspaceID,
		ProfileID:           session.LastProfile,
		TargetTemplateID:    session.TargetTemplateID,
		AdditionalMounts:    nil,
		ResourceAllocation:  nil,
		DiscardQueue:        false,
		RepositoryPreflight: nil,
	}
	resumeContext, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	if err := state.ResumeSession(resumeContext, request); err != nil {
		t.Fatalf("Resume: %v", err)
	}
	clone.requireHarnessLaunch(t)
	resolved, err := store.LoadMoveOperation(core.LatchRelaySession)
	resumeMust(t, err)
	if resolved == nil || !resolved.IsResolved() {
		t.Fatalf("move operation = %+v, want resolved", resolved)
	}
	got, present, err := store.LoadSessionState(core.LatchRelaySession)
	resumeMust(t, err)
	if !present || got != core.SessionStateRunning {
		t.Fatalf("session state = %v (present %v), want Running", got, present)
	}
	resumeMust(t, channels.Shutdown.Shutdown(t.Context()))
}

func TestRemovedHostObservationRetiresParkedEnvironment(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	parent := runtimeTestSession("parent", core.DefaultWorkspaceID, core.SessionStateRunning)
	resumeSaveSession(t, &parent)
	machine, err := core.NewMachineID("removed")
	resumeMust(t, err)
	owner := runtimeTestSession("owner", parent.WorkspaceID, core.SessionStateRunning)
	owner.TargetTemplateID = "removed"
	owner.MachineID = &machine
	target := core.TargetLocatorSshPodman{Host: "removed.example.test", ContainerID: "container", WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{}}
	owner.Target = target
	relation := runtimeTestSubagent(owner.ID, parent.ID)
	relation.Orchestrator = true
	resumeRegisterSubagent(t, &owner, relation, true)
	borrower := owner
	borrower.ID = "borrower"
	target.BorrowedFrom = &owner.ID
	borrower.Target = target
	resumeRegisterSubagent(t, &borrower, runtimeTestSubagent(borrower.ID, owner.ID), false)
	for _, child := range []*core.SessionRecord{&borrower, &owner} {
		child.State = core.SessionStateParked
		resumeMust(t, store.SaveParkedSubagentSession(child, child.UpdatedAt))
	}
	_, err = store.PublishGeneration(owner.ID, 1, 1, "build", store.MirrorManifestSHA256([]byte("{}")), false)
	resumeMust(t, err)
	configure := func(machines string) {
		t.Helper()
		resumeMust(t, os.MkdirAll(filepath.Dir(core.ConfigPath()), 0o755))
		resumeMust(t, os.WriteFile(core.ConfigPath(), []byte("version = 1\n"+machines), 0o600))
	}
	configure("[machines.renamed]\nkind = \"ssh\"\nhost = \"removed.example.test\"\n")
	state, _ := resumeStoreRuntimeWithManager(t)
	followActiveTestStore(t, state)
	if got := state.removedHostObservations(); len(got) != 0 {
		t.Fatalf("renamed host queued for retirement: %v", got)
	}
	// Even before removal the loss of the parent alone must never admit
	// cascading teardown of the children.
	marked, changed, err := store.MarkSessionTargetMissing(parent.ID, "gone", "2026-12-15T00:00:00Z")
	resumeMust(t, err)
	if !changed || marked != core.SessionStateLost {
		t.Fatalf("parent = %s, changed %t", marked, changed)
	}
	state.discardLostSession(t.Context(), parent.ID)
	configure("")
	resumeMust(t, state.ReloadController(t.Context()))
	state.discardLostSession(t.Context(), parent.ID)
	move := retainedStartupTestMove(&owner)
	resumeMust(t, store.SaveMoveOperation(&move))
	if got := state.removedHostObservations(); len(got) != 1 || got[0].id != borrower.ID {
		t.Fatalf("expected only borrower while owner Move is pending, got %v", got)
	}
	// No change to the session revision is needed to resume observation.
	resumeMust(t, store.DeleteMoveOperation(owner.ID))
	tasks := async.NewJoinSet[string]()
	enqueueRemovedHosts(state, tasks, removedHostRefreshes{})
	for result, ok := tasks.JoinNext(t.Context()); ok; result, ok = tasks.JoinNext(t.Context()) {
		resumeMust(t, result.Err)
	}
	publication, err := state.runtimePublication()
	resumeMust(t, err)
	configure("[machines.removed]\nkind = \"ssh\"\nhost = \"new.example.test\"\n")
	state.discardLostSession(t.Context(), parent.ID)
	if record := resumeDurableRecord(t, parent.ID); record == nil || record.State != core.SessionStateLost {
		t.Fatalf("lost ancestor after host name reuse = %+v", record)
	}
	for _, id := range []string{owner.ID, borrower.ID} {
		saved := resumeDurableRecord(t, id)
		if saved.State != core.SessionStateLost || saved.Target == nil || saved.LastError == nil || *saved.LastError != "Session target was removed from configuration" {
			t.Fatalf("retired %s = %+v", id, saved)
		}
		if got, found := publication.Metadata.SessionAttention.Get(id); !found || got != core.SessionAttentionInactive {
			t.Fatalf("attention for %s = %q, found %t", id, got, found)
		}
		state.discardLostSession(t.Context(), id)
		if record := resumeDurableRecord(t, id); record == nil || record.State != core.SessionStateLost {
			t.Fatalf("after host name reuse %s = %+v", id, record)
		}
	}
	mirror, err := store.LoadPublishedGeneration(owner.ID)
	resumeMust(t, err)
	if notices := resumeNoticeTexts(state); mirror == nil || len(notices) != 0 {
		t.Fatalf("mirror = %+v, notices = %v", mirror, notices)
	}
}

func TestLastChildDeletionRevisitsLostParent(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	parent := runtimeTestSession("parent", core.DefaultWorkspaceID, core.SessionStateRunning)
	resumeSaveSession(t, &parent)
	child := runtimeTestSession("child", parent.WorkspaceID, core.SessionStateRunning)
	resumeRegisterSubagent(t, &child, runtimeTestSubagent(child.ID, parent.ID), true)
	state, _ := resumeStoreRuntimeWithManager(t)
	followActiveTestStore(t, state)
	// Unreadable recent-launch preferences prevent a configuration refresh.
	// Physical loss and last-child cleanup must still run independently.
	path := core.GoPreferencesPath()
	resumeMust(t, os.MkdirAll(filepath.Dir(path), 0o755))
	resumeMust(t, os.WriteFile(path, []byte("{"), 0o600))
	state.persistMissingTarget(t, parent.ID, "gone", parent.UpdatedAt)
	if got := resumeDurableRecord(t, parent.ID).FailureKind(); got != core.SessionFailureTargetMissing {
		t.Fatalf("loss evidence = %q", got)
	}
	tasks := async.NewJoinSet[struct{}]()
	state.refreshBackgroundPolicies(t.Context(), tasks)
	if !tasks.IsEmpty() {
		t.Fatal("scheduled discard before last child deletion")
	}
	if resumeDurableRecord(t, parent.ID) == nil {
		t.Fatal("discard cascaded to a surviving child")
	}
	state.persistMissingTarget(t, child.ID, "gone", child.UpdatedAt)
	for _, id := range []string{child.ID, parent.ID} {
		state.refreshBackgroundPolicies(t.Context(), tasks)
		for result, ok := tasks.JoinNext(t.Context()); ok; result, ok = tasks.JoinNext(t.Context()) {
			resumeMust(t, result.Err)
		}
		if saved := resumeDurableRecord(t, id); saved != nil {
			t.Fatalf("lost %s after cleanup = %+v, notices = %v", id, saved, resumeNoticeTexts(state))
		}
	}
}

func TestLastChildDeletionKeepsParentLostThroughHostRemoval(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	parent := runtimeTestSession("parent", core.DefaultWorkspaceID, core.SessionStateRunning)
	machine, err := core.NewMachineID("removed")
	resumeMust(t, err)
	parent.MachineID = &machine
	parent.TargetTemplateID = "removed"
	parent.Target = core.TargetLocatorSshBare{Host: "removed.example.test", Workspace: "/workspace/parent"}
	resumeSaveSession(t, &parent)
	child := runtimeTestSession("child", parent.WorkspaceID, core.SessionStateStopped)
	resumeRegisterSubagent(t, &child, runtimeTestSubagent(child.ID, parent.ID), true)
	state, _ := resumeStoreRuntimeWithManager(t)
	followActiveTestStore(t, state)
	state.persistRemovedHost(t.Context(), parent.ID, "gone", parent.UpdatedAt)
	if got := resumeDurableRecord(t, parent.ID); got.State != core.SessionStateLost || got.FailureKind() != core.SessionFailureHostRemoved {
		t.Fatalf("removed parent = %+v", got)
	}
	resumeMust(t, os.MkdirAll(filepath.Dir(core.ConfigPath()), 0o755))
	resumeMust(t, os.WriteFile(core.ConfigPath(), []byte("version = 1\n[machines.removed]\nkind = \"ssh\"\nhost = \"new.example.test\"\n"), 0o600))
	resumeMust(t, state.ReloadController(t.Context()))
	resumeMust(t, store.DeleteSession(child.ID))
	tasks := async.NewJoinSet[struct{}]()
	state.refreshBackgroundPolicies(t.Context(), tasks)
	if !tasks.IsEmpty() {
		t.Fatal("host name reuse scheduled parent discard")
	}
	loaded, err := controller.ControllerLoad()
	resumeMust(t, err)
	if ids := tombstoneSessionIDs(&loaded); len(ids) != 0 || !loaded.State.Sessions.ContainsKey(parent.ID) {
		t.Fatalf("unexpected startup cleanup after host name reuse: %v", ids)
	}
}

func TestDiscardLostSessionRetainsTargetlessParkedChildWithMirror(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	parent := runtimeTestSession("parent", core.DefaultWorkspaceID, core.SessionStateRunning)
	resumeSaveSession(t, &parent)
	for _, id := range []string{"mirrored", "disposable"} {
		child := runtimeTestSession(id, parent.WorkspaceID, core.SessionStateLost)
		relation := runtimeTestSubagent(id, parent.ID)
		relation.Orchestrator = true
		resumeRegisterSubagent(t, &child, relation, true)
	}
	_, err := store.PublishGeneration("mirrored", 1, 1, "build", store.MirrorManifestSHA256([]byte("{}")), false)
	resumeMust(t, err)
	// Recreate the marker written by older Spot fencing even for a mirrored child.
	db, err := store.OpenConnectionReadWrite(store.DatabasePath())
	resumeMust(t, err)
	_, err = db.Exec("UPDATE subagent_sessions SET parked_host_loss_suppressed=1")
	resumeMust(t, db.Close())
	resumeMust(t, err)
	loaded, err := controller.ControllerLoad()
	resumeMust(t, err)
	if ids := tombstoneSessionIDs(&loaded); !slices.Equal(ids, []string{"disposable"}) {
		t.Fatalf("tombstones = %v", ids)
	}
	state, _ := resumeStoreRuntimeWithManager(t)
	state.discardLostSession(t.Context(), "mirrored")
	state.discardLostSession(t.Context(), "disposable")
	if saved := resumeDurableRecord(t, "mirrored"); saved == nil || saved.Target != nil || saved.State != core.SessionStateLost || saved.PublishedMirrorAtMs == nil {
		t.Fatalf("lost child or mirror removed: %+v", saved)
	}
	if saved := resumeDurableRecord(t, "disposable"); saved != nil {
		t.Fatalf("unrecoverable child retained: %+v, notices = %v", saved, resumeNoticeTexts(state))
	}
}

func TestEc2TerminatedResumeDespiteConnectedWorkers(t *testing.T) {
	if !resumeInIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	identity := filepath.Join(core.Ec2RecordsDir(), "old", "id_ed25519")
	owner := ec2PodmanTestSession(identity, "11111111111111111111111111111111", "box", core.SessionStateRunning, nil)
	resumeSaveSession(t, &owner)
	child := ec2PodmanTestSession(identity, "22222222222222222222222222222222", "box", core.SessionStateRunning, &owner.ID)
	resumeRegisterSubagent(t, &child, runtimeTestSubagent(child.ID, owner.ID), false)
	state, manager := resumeStoreRuntimeWithManager(t, owner.ID, child.ID)
	connect := func(id string) {
		resumeMust(t, manager.publisher.Publish(t.Context(), id, client.ManagedSessionView{Connected: true}))
		resumeWaitConnected(t, manager, id)
	}
	connect(child.ID)
	attached, err := state.lossAffectedWorkerIsAttached(t.Context(), owner.ID)
	resumeMust(t, err)
	if !attached {
		t.Fatal("child must share owner placement")
	}
	resumeMust(t, store.RecordEc2Termination(store.Ec2TerminatedOperationRecord{Operation: "old"}))
	for _, self := range []bool{false, true} {
		if self {
			connect(owner.ID)
		}
		_, found, err := state.inspectDisconnectedTarget(t.Context(), &owner, nil)
		if err != nil || !found {
			t.Fatalf("self connected %v: loss %v, %v", self, found, err)
		}
	}
	err = state.ResumeSession(t.Context(), resumeRequest(owner.ID, core.DefaultWorkspaceID, "missing-profile", "missing-target"))
	if err == nil || !strings.Contains(err.Error(), "no recovery copy") || resumeDurableRecord(t, owner.ID).State != core.SessionStateLost {
		t.Fatalf("expected conversion to Lost before resume: %v", err)
	}

	// A legacy borrower with TargetRuntime == nil must inherit the terminated
	// EC2 operation across both attachment bypass and loss classification/commit.
	legacyOwner := ec2PodmanTestSession(identity, "33333333333333333333333333333333", "box", core.SessionStateRunning, nil)
	resumeSaveSession(t, &legacyOwner)
	legacyChild := ec2PodmanTestSession(identity, "44444444444444444444444444444444", "box", core.SessionStateRunning, &legacyOwner.ID)
	legacyChild.TargetRuntime = nil
	borrowed := legacyChild.Target.(core.TargetLocatorSshPodman)
	borrowed.BorrowedFrom = &legacyOwner.ID
	legacyChild.Target = borrowed
	resumeRegisterSubagent(t, &legacyChild, runtimeTestSubagent(legacyChild.ID, legacyOwner.ID), false)
	legacyState, legacyManager := resumeStoreRuntimeWithManager(t, legacyChild.ID)
	resumeMust(t, legacyManager.publisher.Publish(t.Context(), legacyChild.ID, client.ManagedSessionView{Connected: true}))
	resumeWaitConnected(t, legacyManager, legacyChild.ID)
	loss, found, err := legacyState.inspectDisconnectedTarget(t.Context(), &legacyChild, nil)
	if err != nil || !found {
		t.Fatalf("legacy nil-runtime borrower loss = (%v, %v), want confirmed loss", found, err)
	}
	if _, err := controller.CommitConfirmedTargetLoss(&legacyChild, &loss); err != nil {
		t.Fatalf("CommitConfirmedTargetLoss for legacy borrower: %v", err)
	}
	if got := resumeDurableRecord(t, legacyChild.ID); got == nil || got.State != core.SessionStateLost {
		t.Fatalf("legacy borrower after commit: %+v", got)
	}
}

func requirePrivateCacheWarning(t *testing.T, state *RuntimeState, sessionID, diagnostic string) {
	t.Helper()
	state.notices.With(func(entries *[]surfaceNotice) {
		if len(*entries) != 1 {
			t.Errorf("want one private cache warning, got %+v", *entries)
			return
		}
		entry := (*entries)[0]
		if entry.notice.SessionID != sessionID || !strings.Contains(entry.notice.Text, diagnostic) || entry.publicText != nil {
			t.Errorf("want a private warning for %s containing %q, got %+v", sessionID, diagnostic, entry)
		}
	})
}

func TestDiscardLostSessionPreservesInterruptedDestroy(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	const marked, ordinary = "interrupted", "ordinary"
	identity := filepath.Join(core.Ec2RecordsDir(), "old", "id_ed25519")
	resumeMust(t, store.RecordEc2Termination(store.Ec2TerminatedOperationRecord{Operation: "old", ReplacementFenced: true}))
	for _, id := range []string{marked, ordinary} {
		session := ec2PodmanTestSession(identity, id, id, core.SessionStateError, nil)
		resumeSaveSession(t, &session)
		if id == marked {
			_, err := store.BeginSessionDestroy(id)
			resumeMust(t, err)
			// A failed destroy returns to Error with destroy_started still set.
			resumeSaveSession(t, &session)
		}
		env, err := store.SessionEnvironment(id)
		resumeMust(t, err)
		workers, err := store.EnvironmentWorkers(env.ID)
		resumeMust(t, err)
		outcome, err := store.RetireGroupOnTerminatedEc2Host(store.Ec2HostFenceGroupCommit{
			EnvironmentID: env.ID, Workers: workers,
			IdentityPath: identity, Members: []core.SessionRecord{session}, FailureWords: l10n.Msg("Host terminated"),
		})
		resumeMust(t, err)
		if outcome.Skipped || resumeDurableRecord(t, id).State != core.SessionStateLost {
			t.Fatalf("expected fencing to leave %s lost", id)
		}
		blocked, err := store.LostSessionBlocksDiscard(id)
		resumeMust(t, err)
		if blocked != (id == marked) {
			t.Errorf("LostSessionBlocksDiscard(%s) = %v", id, blocked)
		}
	}
	loaded, err := controller.ControllerLoad()
	resumeMust(t, err)
	if ids := tombstoneSessionIDs(&loaded); !slices.Equal(ids, []string{ordinary}) {
		t.Errorf("tombstones = %v, want only %s", ids, ordinary)
	}
	state, _ := resumeStoreRuntimeWithManager(t)
	state.discardLostSession(t.Context(), marked)
	state.discardLostSession(t.Context(), ordinary)
	if resumeDurableRecord(t, ordinary) != nil {
		t.Error("ordinary lost session retained")
	}
	if resumeDurableRecord(t, marked) == nil {
		t.Error("interrupted destroy discarded")
		return
	}
	resumeMust(t, state.TerminalDestroyStoppedSession(t.Context(), marked))
	if resumeDurableRecord(t, marked) != nil {
		t.Error("explicit destroy retained session")
	}
}
