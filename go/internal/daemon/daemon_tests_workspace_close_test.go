// Port of mj-daemon/src/daemon/tests.rs, lines 9113-9539 (dmn-t): closing a
// workspace (history, drafts and resume races), the workspace feed, the
// cancellation marks, concurrent member stops and a cancelled close.

package daemon

import (
	"context"
	"errors"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// workspaceCloseChild runs the calling test alone in a child with its own
// store, which `child` marks, and reports whether the caller is that child
// (the parent returns). It is `IsolatedTest::new(test_name(..)).env(CHILD,
// "1").isolated_store(dir).run()`.
func workspaceCloseChild(t *testing.T, child string) bool {
	t.Helper()
	if _, isChild := os.LookupEnv(child); isChild {
		return true
	}
	runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(daemonTestsModule, t.Name())).
		Env(child, "1").
		IsolatedStore(t.TempDir()))
	return false
}

// publishedWorkspaceIDs is the ids of the workspace list the daemon publishes.
func publishedWorkspaceIDs(state *RuntimeState) []string {
	var ids []string
	for _, workspace := range state.workspaces().Borrow() {
		ids = append(ids, workspace.ID)
	}
	return ids
}

func TestWorkspaceCloseRetainsHistoryDiscardsDraftsAndRefusesResumeRaces(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the Rust test is unix only")
	}
	if !workspaceCloseChild(t, "MJ_TEST_WORKSPACE_CLOSE_CHILD") {
		return
	}
	installIsolatedWriter(t)
	ctx, cancel := context.WithTimeout(t.Context(), daemonTestWait)
	defer cancel()
	workspace, err := store.CreateWorkspace("Close me")
	if err != nil {
		t.Fatal(err)
	}
	history := runtimeTestSession("history-close", workspace.ID, core.SessionStateStopped)
	history.DraftInput = "unsent"
	if err := store.SaveSession(&history); err != nil {
		t.Fatal(err)
	}
	owner := uint32(42)
	seedLegacyDetachedDraft(t, workspace.ID, &history.ID, "terminal", &owner, "saved draft")
	state := testRuntimeStateLoadingTheStore(t)
	if err := state.refreshWorkspaces(ctx); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(publishedWorkspaceIDs(state), workspace.ID) {
		t.Fatalf("the refreshed workspaces %q lack %s", publishedWorkspaceIDs(state), workspace.ID)
	}
	resume := state.workspaceResumeGate(workspace.ID)
	resume.RLock()
	err = state.CloseWorkspace(ctx, workspace.ID)
	if err == nil || !strings.Contains(errorChainText(err), "resume is in progress") {
		t.Fatalf("closing while a resume is in progress = %v", err)
	}
	drafts, err := store.ListDetachedDrafts(workspace.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(drafts) != 1 {
		t.Fatalf("drafts = %d, want 1", len(drafts))
	}
	closes := state.workspaceCloses.Lock()
	closing := len(*closes)
	state.workspaceCloses.Unlock()
	if closing != 0 {
		t.Fatal("failed close is retryable")
	}
	resume.RUnlock()
	// An unrelated workspace's resume must not prevent this close.
	other := state.workspaceResumeGate("other")
	other.RLock()
	defer other.RUnlock()
	if err := state.CloseWorkspace(ctx, workspace.ID); err != nil {
		t.Fatal(err)
	}
	stored, err := store.LoadState()
	if err != nil {
		t.Fatal(err)
	}
	retained := stored.Sessions.GetShared(history.ID)
	if retained == nil {
		t.Fatal("the history session was dropped")
	}
	if retained.State != core.SessionStateStopped {
		t.Fatalf("history state = %v, want stopped", retained.State)
	}
	if retained.DraftInput != "" {
		t.Fatalf("history draft = %q, want it discarded", retained.DraftInput)
	}
	drafts, err = store.ListDetachedDrafts(workspace.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(drafts) != 0 {
		t.Fatalf("drafts = %d, want none", len(drafts))
	}
	stored2, err := store.ListWorkspaces()
	if err != nil {
		t.Fatal(err)
	}
	for _, listed := range stored2 {
		if listed.ID == workspace.ID {
			t.Fatal("the closed workspace is still stored")
		}
	}
	if slices.Contains(publishedWorkspaceIDs(state), workspace.ID) {
		t.Fatal("the closed workspace is still published")
	}
	publication, err := state.runtimePublication()
	if err != nil {
		t.Fatal(err)
	}
	if _, named := publication.Metadata.WorkspaceNames[workspace.ID]; named {
		t.Fatal("the closed workspace is still named in the runtime publication")
	}
}

// waitForGoroutineBlockedOnMutex waits until a goroutine of this process is
// blocked on a mutex inside the function named function. Rust's
// `yield_now` lets a spawned task run until it waits on a lock; Go has no
// such point, and this is the observable the test needs: the task is queued
// behind the lock.
func waitForGoroutineBlockedOnMutex(t *testing.T, function string) {
	t.Helper()
	pollDaemonTest(t, 10*time.Second, "a goroutine blocked on a mutex in "+function, func() bool {
		buffer := make([]byte, 1<<20)
		for {
			written := runtime.Stack(buffer, true)
			if written < len(buffer) {
				buffer = buffer[:written]
				break
			}
			buffer = make([]byte, 2*len(buffer))
		}
		for _, goroutine := range strings.Split(string(buffer), "\n\n") {
			header, _, _ := strings.Cut(goroutine, "\n")
			if strings.Contains(header, "sync.Mutex.Lock") && strings.Contains(goroutine, function) {
				return true
			}
		}
		return false
	})
}

func TestWorkspaceFeedTracksNamesAndADelayedRefreshCannotRestoreADeletedTab(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the Rust test is unix only")
	}
	if !workspaceCloseChild(t, "MJ_TEST_WORKSPACE_FEED_CHILD") {
		return
	}
	installIsolatedWriter(t)
	ctx, cancel := context.WithTimeout(t.Context(), daemonTestWait)
	defer cancel()
	state := testRuntimeStateLoadingTheStore(t)
	api := startTestHTTPAPI(t, state)
	workspace, err := api.HTTP.CreateWorkspace(ctx, "Before")
	if err != nil {
		t.Fatal(err)
	}
	if published := state.workspaces().Borrow(); len(published) == 0 || published[0].ID != workspace.ID {
		t.Fatalf("the created workspace is not the first published: %+v", published)
	}

	if err := api.HTTP.RenameWorkspace(ctx, workspace.ID, "After"); err != nil {
		t.Fatal(err)
	}
	api.Stop(t)
	if published := state.workspaces().Borrow(); len(published) == 0 || published[0].Name != "After" {
		t.Fatalf("the renamed workspace is not published: %+v", published)
	}
	publication, err := state.runtimePublication()
	if err != nil {
		t.Fatal(err)
	}
	if name := publication.Metadata.WorkspaceNames[workspace.ID]; name != "After" {
		t.Fatalf("the runtime publication names the workspace %q, want After", name)
	}

	// A refresh queued before deletion must read after the writer commits,
	// rather than publish a workspace list captured before deletion.
	state.workspaceRefresh.Lock()
	delayed := core.Spawn(func() error { return state.refreshWorkspaces(ctx) })
	waitForGoroutineBlockedOnMutex(t, "refreshWorkspaces")
	if err := store.CloseWorkspace(workspace.ID); err != nil {
		t.Fatal(err)
	}
	state.workspaceRefresh.Unlock()
	refreshed, err := delayed.Join(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if refreshed != nil {
		t.Fatal(refreshed)
	}
	if slices.Contains(publishedWorkspaceIDs(state), workspace.ID) {
		t.Fatal("a delayed refresh restored a deleted workspace")
	}
}

func TestWorkspaceCloseCancellationMarksOnlyTheRequestedOperation(t *testing.T) {
	state := testRuntimeState(t)
	first := new(atomic.Bool)
	second := new(atomic.Bool)
	closes := state.workspaceCloses.Lock()
	(*closes)["first"] = first
	(*closes)["second"] = second
	state.workspaceCloses.Unlock()
	if err := state.cancelWorkspaceClose("first"); err != nil {
		t.Fatal(err)
	}
	if !first.Load() {
		t.Fatal("the requested close was not marked")
	}
	if second.Load() {
		t.Fatal("another close was marked")
	}
	if state.cancelWorkspaceClose("missing") == nil {
		t.Fatal("cancelling a close that is not running must fail")
	}
}

// testBarrier is tokio's `Barrier`, for one round: the wait of each of its
// parties ends once all of them have waited.
type testBarrier struct {
	mu        sync.Mutex
	remaining int
	released  chan struct{}
}

func newTestBarrier(parties int) *testBarrier {
	return &testBarrier{remaining: parties, released: make(chan struct{})}
}

func (b *testBarrier) wait(ctx context.Context) error {
	b.mu.Lock()
	b.remaining--
	if b.remaining == 0 {
		close(b.released)
	}
	b.mu.Unlock()
	select {
	case <-b.released:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func TestWorkspaceCloseStopsIndependentSessionsConcurrentlyAndRetriesAfterANewCreate(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the Rust test is unix only")
	}
	if !workspaceCloseChild(t, "MJ_TEST_WORKSPACE_CLOSE_CONCURRENCY_CHILD") {
		return
	}
	installIsolatedWriter(t)
	ctx, cancel := context.WithTimeout(t.Context(), daemonTestWait)
	defer cancel()
	workspace, err := store.CreateWorkspace("Concurrent close")
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"close-first", "close-second"} {
		session := runtimeTestSession(id, workspace.ID, core.SessionStateProvisioning)
		if err := store.SaveSession(&session); err != nil {
			t.Fatal(err)
		}
	}
	owner := uint32(42)
	seedLegacyDetachedDraft(t, workspace.ID, nil, "terminal", &owner, "do not discard on failure")
	state := testRuntimeStateLoadingTheStore(t)
	barrier := newTestBarrier(3)
	finish := make(chan struct{}, 2)
	for _, id := range []string{"close-first", "close-second"} {
		// A close supersedes automatic work; it waits for a person's own.
		result, err := state.startAutomaticLifecycle(ctx, id, lifecycleKindCreate,
			func(ctx context.Context, _ *RuntimeState, _ string, control LifecycleControl, _ core.SessionAdmission) (daemonLifecycleResult, error) {
				for !control.Cancelled.Load() {
					select {
					case <-time.After(5 * time.Millisecond):
					case <-ctx.Done():
						return nil, ctx.Err()
					}
				}
				if err := barrier.wait(ctx); err != nil {
					return nil, err
				}
				select {
				case <-finish:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
				return daemonLifecycleResultDone{}, nil
			})
		if err != nil {
			t.Fatal(err)
		}
		result.Close()
	}
	closing := core.Spawn(func() error { return state.CloseWorkspace(ctx, workspace.ID) })
	barrierCtx, cancelBarrier := context.WithTimeout(ctx, 5*time.Second)
	defer cancelBarrier()
	if err := barrier.wait(barrierCtx); err != nil {
		t.Fatalf("both independent closes must run concurrently: %v", err)
	}
	// The user starts another session while the originally confirmed sessions stop.
	late := runtimeTestSession("close-late", workspace.ID, core.SessionStateProvisioning)
	if err := store.SaveSession(&late); err != nil {
		t.Fatal(err)
	}
	finish <- struct{}{}
	finish <- struct{}{}
	joinCtx, cancelJoin := context.WithTimeout(ctx, 10*time.Second)
	defer cancelJoin()
	closeErr, err := closing.Join(joinCtx)
	if err != nil {
		t.Fatalf("the close did not end: %v", err)
	}
	if closeErr == nil || !strings.Contains(errorChainText(closeErr), "active sessions remain") {
		t.Fatalf("the close with a late session = %v", closeErr)
	}
	drafts, err := store.ListDetachedDrafts(workspace.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(drafts) != 1 {
		t.Fatalf("drafts = %d, want 1", len(drafts))
	}
	stored, err := store.LoadState()
	if err != nil {
		t.Fatal(err)
	}
	stateOf := func(id string) core.SessionState {
		t.Helper()
		record := stored.Sessions.GetShared(id)
		if record == nil {
			t.Fatalf("session %s is not stored", id)
		}
		return record.State
	}
	for _, id := range []string{"close-first", "close-second"} {
		if got := stateOf(id); got != core.SessionStateStopped {
			t.Fatalf("%s state = %v, want stopped", id, got)
		}
	}
	if got := stateOf("close-late"); got != core.SessionStateProvisioning {
		t.Fatalf("close-late state = %v, want provisioning", got)
	}
	if err := state.CloseWorkspace(ctx, workspace.ID); err != nil {
		t.Fatal(err)
	}
	stored, err = store.LoadState()
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"close-first", "close-second", "close-late"} {
		if got := stateOf(id); got != core.SessionStateStopped {
			t.Fatalf("%s state = %v, want stopped", id, got)
		}
	}
	drafts, err = store.ListDetachedDrafts(workspace.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(drafts) != 0 {
		t.Fatalf("drafts = %d, want none", len(drafts))
	}
}

// dropStartedLifecycle is Rust's `drop(started)`: it gives every handle of a
// started lifecycle back.
func dropStartedLifecycle(started startedLifecycle) {
	started.dropDestroyAdmission()
	started.acceptance.Close()
	started.result.Close()
}

// #1218's workspace close: the person cancels while one session's stop is
// past its commit and another's is not. The first finishes, the second
// stops, and neither is reported as a failure to retry; the answer is the
// cancellation, and the workspace and its drafts stay.
func TestACancelledWorkspaceCloseLetsCommittedStopsFinishAndReportsTheCancel(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the Rust test is unix only")
	}
	if !workspaceCloseChild(t, "MJ_TEST_CANCELLED_WORKSPACE_CLOSE_CHILD") {
		return
	}
	installIsolatedWriter(t)
	ctx, cancel := context.WithTimeout(t.Context(), daemonTestWait)
	defer cancel()
	workspace, err := store.CreateWorkspace("Cancelled close")
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"past-commit", "before-commit"} {
		session := runtimeTestSession(id, workspace.ID, core.SessionStateRunning)
		if err := store.SaveSession(&session); err != nil {
			t.Fatal(err)
		}
	}
	owner := uint32(7)
	seedLegacyDetachedDraft(t, workspace.ID, nil, "terminal", &owner, "keep me")
	state := testRuntimeStateLoadingTheStore(t)
	// Each stop stands in for a close the workspace close joins: one already
	// committed and still removing its target, one still checkpointing.
	committed := NewLifecycleControl()
	finishTeardown := controller.NewNotify()
	key, err := core.SerdeJSON(core.SuspendConsent{})
	if err != nil {
		t.Fatal(err)
	}
	committedAcceptance, committedWatch := sessionruntime.NewWatch(&sessionruntime.Result[struct{}]{})
	started, err := state.admitPreparedLifecycle(ctx, "past-commit", lifecycleKindSuspend,
		lifecycleStartRequest(string(key), nil, &committed), committedWatch,
		func(ctx context.Context, _ *RuntimeState, _ string, _ LifecycleControl, _ core.SessionAdmission) (daemonLifecycleResult, error) {
			if err := finishTeardown.Notified(ctx); err != nil {
				return nil, err
			}
			return daemonLifecycleResultDone{}, nil
		})
	if err != nil {
		t.Fatal(err)
	}
	dropStartedLifecycle(started)
	committedBaseline := committedAcceptance.ReceiverCount()
	if !committed.GrantCommit() {
		t.Fatal("the stop before the cancel was not granted its commit")
	}
	cancellableAcceptance, cancellableWatch := sessionruntime.NewWatch(&sessionruntime.Result[struct{}]{})
	started, err = state.admitPreparedLifecycle(ctx, "before-commit", lifecycleKindSuspend,
		lifecycleStartRequest(string(key), nil, nil), cancellableWatch,
		func(ctx context.Context, _ *RuntimeState, _ string, control LifecycleControl, _ core.SessionAdmission) (daemonLifecycleResult, error) {
			for !control.Cancelled.Load() {
				select {
				case <-time.After(5 * time.Millisecond):
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}
			return nil, errors.New("operation cancelled before the session began to stop")
		})
	if err != nil {
		t.Fatal(err)
	}
	dropStartedLifecycle(started)
	cancellableBaseline := cancellableAcceptance.ReceiverCount()
	api := startTestHTTPAPI(t, state)
	closing := core.Spawn(func() error { return api.HTTP.CloseWorkspace(ctx, workspace.ID) })
	// A fresh stop already sets its close marker. Only an additional acceptance
	// receiver proves that the workspace close has joined that existing stop.
	joinDeadline := time.Now().Add(5 * time.Second)
	for committedAcceptance.ReceiverCount() <= committedBaseline ||
		cancellableAcceptance.ReceiverCount() <= cancellableBaseline {
		select {
		case <-closing.Done():
			early, _ := closing.Join(ctx)
			t.Fatalf("workspace close completed before joining both stops: %v", early)
		default:
		}
		if time.Now().After(joinDeadline) {
			t.Fatal("the workspace close never joined both stops")
		}
		time.Sleep(5 * time.Millisecond)
	}
	for _, blocker := range core.UpgradeBlockers() {
		if blocker.Label == "workspace close" {
			t.Fatal("workspace close must release its handoff admission once member suspensions are dispatched")
		}
	}
	if err := api.HTTP.CancelWorkspaceClose(ctx, workspace.ID); err != nil {
		t.Fatal(err)
	}
	pollDaemonTest(t, 5*time.Second, "the stop before its commit to be cancelled", func() bool {
		return !withOwner(state, func(owner *runtimeStateOwner) bool {
			active, ok := owner.lifecycle["before-commit"]
			return ok && active.isRunning()
		})
	})
	if committed.Cancelled.Load() {
		t.Fatal("the committed stop must not be cancelled")
	}
	finishTeardown.NotifyOne()
	joinCtx, cancelJoin := context.WithTimeout(ctx, 10*time.Second)
	defer cancelJoin()
	closeErr, err := closing.Join(joinCtx)
	if err != nil {
		t.Fatalf("the close did not end: %v", err)
	}
	var failure *client.HttpApiError
	if !errors.As(closeErr, &failure) {
		t.Fatalf("the cancelled close answers with an HTTP API error, got %v", closeErr)
	}
	const want = "Workspace deletion cancelled; workspace and drafts retained. Completed suspensions were not undone."
	if failure.Message != want {
		t.Fatalf("message = %q, want %q", failure.Message, want)
	}
	workspaces, err := store.ListWorkspaces()
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(workspaces, func(retained core.WorkspaceRecord) bool { return retained.ID == workspace.ID }) {
		t.Fatal("the cancelled close deleted the workspace")
	}
	drafts, err := store.ListDetachedDrafts(workspace.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(drafts) != 1 {
		t.Fatalf("drafts = %d, want 1", len(drafts))
	}
	api.Stop(t)
}
