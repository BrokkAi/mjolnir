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
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/brokksessionwiki"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/server"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/sessionwiki"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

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
	started := make(chan struct{})
	ctx, cancel := context.WithTimeout(t.Context(), resumeTestTimeout)
	defer cancel()
	if _, err := state.startOrJoinLifecycle(ctx, "session-1", lifecycleKindForceDestroy,
		func(ctx context.Context, _ *RuntimeState, _ string, control LifecycleControl, _ core.SessionAdmission) (daemonLifecycleResult, error) {
			cancelled := control.Cancelled
			close(started)
			for !cancelled.Load() {
				select {
				case <-time.After(100 * time.Millisecond):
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

// A destroy that meets a close past its commit (#1218) treats it as the
// teardown it is: it waits, and when the close outlives the wait it reports
// that instead of cancelling a stop that can no longer be undone.
func TestForceDestructionWaitsForACommittedCloseAndNeverCancelsIt(t *testing.T) {
	isolateTestStore(t)
	state := testRuntimeState(t)
	control := NewLifecycleControl()
	ctx, cancel := context.WithTimeout(t.Context(), resumeTestTimeout)
	defer cancel()
	// Rust's work is `std::future::pending()`: it ends only when the test's
	// runtime does.
	done := make(chan struct{})
	started := make(chan struct{})
	t.Cleanup(func() { close(done) })
	if _, err := state.startOrJoinLifecycleControlled(ctx, "session-1", lifecycleKindSuspend, nil, nil, &control,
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
	waitResumeTest(t, started, "the close to start")

	err := state.preemptActiveLifecycle(ctx, "session-1")
	if err == nil || !strings.Contains(err.Error(), "can no longer be cancelled") {
		t.Fatalf("preemption error = %v, want one saying the close can no longer be cancelled", err)
	}
	if control.Cancelled.Load() {
		t.Fatal("a committed close was cancelled")
	}
}

// Hard-won: 6c9e3f638: registry admission must preserve the bounded destroy escape hatch.
func TestForceDestructionPreemptionTimesOutWithoutDestroying(t *testing.T) {
	isolateTestStore(t)
	state := testRuntimeState(t)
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
	return runtimeStateNewWithControllerLoader(manager.control, loaded, gate, upgrades.Observer(), nil, controller.ControllerLoad), manager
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
	if runtime.GOOS == "windows" {
		t.Skip("the Rust test is unix only")
	}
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

func TestRunningLocalResumeSucceedsWhileWorkerReconnects(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the Rust test is unix only")
	}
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

func TestDisconnectedLocalResumeDoesNotReturnEarly(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the Rust test is unix only")
	}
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

// Hard-won: 41e5b2ddd: a phone Resume could outlive cancellation while queued for workspace admission.
func TestCancellingResumeRetiresItsWorkspaceWaitWithoutAdmission(t *testing.T) {
	isolateTestStore(t)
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
	// The resume waits for the workspace admission the close holds.
	time.Sleep(100 * time.Millisecond)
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

// Resuming a stopped borrower attaches it to its owner's checkout, so it
// takes the registration gate's read side: refused while a repair holds the
// gate, and not refused otherwise (here it goes on and stops at the test
// store's missing target).
func TestResumingAStoppedBorrowerWaitsOutARepairOfItsWorkspace(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the Rust test is unix only")
	}
	const child = "MJ_TEST_RESUME_BORROWER_DURING_REPAIR"
	if _, isChild := os.LookupEnv(child); !isChild {
		directory := t.TempDir()
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(daemonTestsModule, t.Name())).
			Env(child, "1").
			IsolatedStore(directory))
		return
	}
	installIsolatedWriter(t)
	parent := "resume-owner"
	borrower := "resume-borrower"
	parentRecord := runtimeTestSession(parent, "default", core.SessionStateRunning)
	resumeSaveSession(t, &parentRecord)
	session := runtimeTestSession(borrower, "default", core.SessionStateStopped)
	session.Target = nil
	resumeRegisterSubagent(t, &session, runtimeTestSubagent(borrower, parent), false)
	state := testRuntimeStateLoadingTheStore(t)
	request := func() client.ResumeSessionRequest {
		return resumeRequest(borrower, session.WorkspaceID, session.LastProfile, session.TargetTemplateID)
	}
	gate := state.borrowerRegistrationGate(borrower)
	if gate == nil {
		t.Fatal("a borrower has a registration gate")
	}
	if _, acquired := gate.TryLock(); !acquired {
		t.Fatal("the repair could not take the registration gate")
	}
	err := state.ResumeSession(t.Context(), request())
	if err == nil || !strings.Contains(errorChainText(err), "suspend blockers are being repaired") {
		t.Fatalf("resume during a repair = %v", err)
	}
	gate.Unlock()
	err = state.ResumeSession(t.Context(), request())
	if err == nil {
		t.Fatal("resume of a borrower without a target should fail at the test store's missing target")
	}
	if strings.Contains(errorChainText(err), "suspend blockers are being repaired") {
		t.Fatalf("resume after the repair = %v", err)
	}
}

func TestArchiveParentWaitsForStoppedChild(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the Rust test is unix only")
	}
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
	archive := filepath.Join(root, "checkpoint.zip")
	resumeMust(t, os.WriteFile(archive, []byte("recovery"), 0o666))
	parent.Checkpoint = &core.CheckpointMetadata{
		ArchivePath: archive,
		Sha256:      strings.Repeat("a", 64),
		CreatedAt:   "2026-01-01T00:00:00Z",
	}
	resumeSaveSession(t, &parent)
	child := runtimeTestSession(childID, workspace.ID, core.SessionStateRunning)
	resumeRegisterSubagent(t, &child, runtimeTestSubagent(childID, parentID), false)
	parent.State = core.SessionStateStopped
	child.State = core.SessionStateStopped
	resumeSaveLifecycleSession(t, &parent)
	resumeSaveLifecycleSession(t, &child)
	state := testRuntimeStateLoadingTheStore(t)
	resumeMust(t, state.archiveStoppedSession(t.Context(), parentID))
	if recovered, err := os.ReadFile(archive); err != nil || string(recovered) != "recovery" {
		t.Fatalf("the parent's archive = %q, %v", recovered, err)
	}
	if resumeDurableRecord(t, parentID) == nil {
		t.Fatal("the parent was archived before its child")
	}
	resumeMust(t, state.archiveStoppedSession(t.Context(), childID))
	resumeMust(t, state.archiveStoppedSession(t.Context(), parentID))
	if resumeDurableRecord(t, parentID) != nil {
		t.Fatal("the parent was not archived after its child")
	}
	if _, err := os.Stat(archive); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the archived parent's checkpoint still exists: %v", err)
	}
}

func TestArchiveRefusesParentWithLiveOrResumeEligibleOwnedChild(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the Rust test is unix only")
	}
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
	resumeMust(t, state.archiveStoppedSession(t.Context(), parentID))
	child.State = core.SessionStateStopped
	resumeSaveLifecycleSession(t, &child)
	resumeMust(t, store.SetSubagentResumeWithParent(childID, true))
	resumeMust(t, state.archiveStoppedSession(t.Context(), parentID))
	if err := state.archiveStoppedSession(t.Context(), childID); err == nil {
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
	resumeMust(t, state.archiveStoppedSession(t.Context(), parentID))
	if got, found := resumeDurableState(t, parentID); !found || got != core.SessionStateStopped {
		t.Fatalf("parent state = %v (found %v), want Stopped", got, found)
	}
}

// Hard-won: #1739: archive could remove the only recovery copy after the source disappeared.
func TestArchiveMissingRepositoryPreservesRecoveryArchive(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the Rust test is unix only")
	}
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
	err = state.archiveStoppedSession(ctx, id)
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
	resumeMust(t, os.MkdirAll(filepath.Join(source, ".mj/worktrees", id), 0o777))
	err = state.archiveStoppedSession(ctx, id)
	if err == nil || refusalCode(err) != controller.ArchiveRecoveryRefusal {
		t.Fatalf("archive of a session whose checkout is empty = %v", err)
	}
	if got := archiveRecovery(); got != "recovery data" {
		t.Fatalf("recovery archive = %q", got)
	}
	resumeMust(t, os.RemoveAll(source))
	resumeMust(t, os.Mkdir(source, 0o777))
	if err := state.archiveStoppedSession(ctx, id); err == nil {
		t.Fatal("archive of a session whose repository is an empty directory succeeded")
	}
	if got := archiveRecovery(); got != "recovery data" {
		t.Fatalf("recovery archive = %q", got)
	}
	resumeMust(t, os.Remove(source))
	unrelated := controller.CommittedRepository(t)
	resumeMust(t, os.Rename(unrelated, source))
	if err := state.archiveStoppedSession(ctx, id); err == nil {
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
	// A borrower has no indexed conversation and must retain its own recovery
	// data until the shared checkout or branch is available.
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
	if err := state.archiveStoppedSession(ctx, childID); err == nil {
		t.Fatal("archive of a borrower whose shared checkout is missing succeeded")
	}
	if recovered, err := os.ReadFile(childArchive); err != nil || string(recovered) != "child recovery" {
		t.Fatalf("the borrower's recovery archive = %q, %v", recovered, err)
	}
	saved = loadSessions()
	kept := saved.State.Sessions.GetShared(childID)
	if kept == nil {
		t.Fatal("the borrower was archived")
	}
	if kept.LastError == nil || !controller.IsArchiveRecoveryRefusal(*kept.LastError) {
		t.Fatalf("the borrower's last error = %v", kept.LastError)
	}
	store.TestGit(source, []string{"branch", "mj/" + id})
	loaded := loadSessions()
	resumeMust(t, loaded.GuardStoppedArchiveRecovery(id, core.ProcessExecutor{}))
	if lastError := loadSessions().State.Sessions.GetShared(id).LastError; lastError != nil {
		t.Fatalf("last error = %q after the branch returned", *lastError)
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
func resumePublicNotices(state *RuntimeState) []client.RuntimeNotice {
	var public []client.RuntimeNotice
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
// with its branch, and the notice says where it is.
func TestDiscardingALostSessionRemovesItsRecordButKeepsADirtyCheckout(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the Rust test is unix only")
	}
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

	state, _ := resumeStoreRuntimeWithManager(t, cleanID, dirtyID)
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
		expected := "Session " + core.ShortID(sessionID) + " was lost because its managed target no longer exists; its record was removed."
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
	if !slices.ContainsFunc(notices, func(notice string) bool { return strings.Contains(notice, dirtyCheckout) }) {
		t.Fatalf("the retained checkout must be named where the person will see it: %v", notices)
	}
}

func TestArchivingOldChildrenNeedsNoIndexCopyAndPreservesTheParent(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the Rust test is unix only")
	}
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
	archived, err := state.archiveAgedSessions(ctx, 1)
	resumeMust(t, err)
	if archived != 2 {
		t.Fatalf("archived = %d, want 2: the child must not be held back for having no index row", archived)
	}
	stored, err := store.LoadState()
	resumeMust(t, err)
	if stored.Sessions.ContainsKey(parentID) || stored.Sessions.ContainsKey(childID) {
		t.Fatalf("an archived session kept its record: %v", slices.Collect(stored.Sessions.Keys()))
	}
	rows, err := sessionwiki.QueryRows("quokka", 10, map[string]struct{}{}, true)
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
	if runtime.GOOS == "windows" {
		t.Skip("the Rust test is unix only")
	}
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
	// The index exists but has not seen this session: the state between two
	// sync passes.
	index, err := brokksessionwiki.Open()
	resumeMust(t, err)
	resumeMust(t, index.Close())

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
	raw, err := sql.Open("sqlite", "file:"+store.DatabasePath()+"?mode=rw")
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
	var rootNotices []client.RuntimeNotice
	for _, notice := range resumePublicNotices(state) {
		if notice.SessionID == parentID {
			rootNotices = append(rootNotices, notice)
		}
	}
	if !slices.ContainsFunc(rootNotices, func(notice client.RuntimeNotice) bool { return strings.Contains(notice.Text, "Resources may remain") }) {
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
	if !slices.ContainsFunc(resumePublicNotices(state), func(notice client.RuntimeNotice) bool {
		return notice.SessionID == requested && strings.Contains(notice.Text, descendant)
	}) {
		t.Fatalf("the advertised root notice query must include descendant cleanup failures: %v", resumePublicNotices(state))
	}
}

func TestLiveSyncDestroyCancelsWriterBeforeRemovingMirrors(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the Rust test is unix only")
	}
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
			resumeMust(t, state.archiveStoppedSession(t.Context(), scenario.id))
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
	resumeMust(t, store.RetireTestHarness(session.ID))
	state := testRuntimeStateLoadingTheStore(t)
	committed, err := store.SubscribeCommittedState()
	resumeMust(t, err)
	state.committed = committed

	// The browser projection reaches `installCapturedRecords` (server_runtime
	// run.rs), a stub until its unit lands.
	var snapshots *sessionruntime.WatchReceiver[server.ViewerSnapshot]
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

	resumeMust(t, state.recoverDestruction(ctx, session.ID))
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
	parent := store.CheckpointTestSession("supported-parent")
	retiredChild := store.CheckpointTestSession("retired-child")
	resumeSaveSession(t, &parent)
	relation := runtimeTestSubagent(retiredChild.ID, parent.ID)
	resumeMust(t, store.SaveSubagentSession(&retiredChild, &relation))
	resumeMust(t, store.RetireTestHarness(retiredChild.ID))
	destroying, err := store.BeginSessionDestroy(parent.ID)
	resumeMust(t, err)
	if !slices.Equal(destroying, []string{retiredChild.ID}) {
		t.Fatalf("destroy began with children %v, want [%s]", destroying, retiredChild.ID)
	}

	state := testRuntimeStateLoadingTheStore(t)
	resumeMust(t, state.recoverDestruction(t.Context(), parent.ID))

	if resumeDurableRecord(t, parent.ID) != nil {
		t.Fatal("recovery left the parent")
	}
	retained, err := store.LoadRetiredHarnessSession(retiredChild.ID)
	resumeMust(t, err)
	if retained != nil {
		t.Fatal("recovery left the retired child")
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
	if runtime.GOOS == "windows" {
		t.Skip("the Rust test is unix only")
	}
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

	for _, variant := range []string{"supported", "retired"} {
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
		for _, id := range []string{borrowerSession.ID, independent.ID} {
			directory := workerRoot(id)
			resumeMust(t, os.MkdirAll(directory, 0o777))
			core.InstallScriptOnlyFake(directory, "hel", "#!/bin/sh\n[ \"$3\" != --help ] || exit 0\ntouch \"$4.stopped\"\n")
		}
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
