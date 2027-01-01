// Port of the lifecycle registry tests of mj-daemon/src/daemon/tests.rs
// (3025-3340 and 3989-4300, 4499-4565): equivalent requests joining one
// operation, a Move joining only matching selections, a panicking task, the
// balanced stage report, a completed stop staying visible, the session
// projection, the identity of an operation, a close after its caller
// disconnects, committed creation, a close removing the target, and force
// destruction preempting a running lifecycle.
//
// Rust polls a request future once to see it pend and awaits it later; the Go
// request runs on its own goroutine (lifecycleCall), and the test waits for
// the observable point at which Rust's single poll would have ended before it
// asserts that the request is still pending.

package daemon

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// lifecycleRegistryTestTimeout bounds every wait of these tests, so a
// lifecycle that never answers fails the test instead of hanging it.
const lifecycleRegistryTestTimeout = 30 * time.Second

// lifecycleTestWork is the work a lifecycle runs.
type lifecycleTestWork = func(context.Context, *RuntimeState, string, LifecycleControl, core.SessionAdmission) (daemonLifecycleResult, error)

// lifecycleDoneWork is `|_, _, _, _| async { Ok(DaemonLifecycleResult::Done) }`.
func lifecycleDoneWork(context.Context, *RuntimeState, string, LifecycleControl, core.SessionAdmission) (daemonLifecycleResult, error) {
	return daemonLifecycleResultDone{}, nil
}

// lifecycleNeverRunsWork is Rust's `panic!(what)` in a lifecycle's work: it
// fails the test if the registry runs it.
func lifecycleNeverRunsWork(t *testing.T, what string) lifecycleTestWork {
	return func(context.Context, *RuntimeState, string, LifecycleControl, core.SessionAdmission) (daemonLifecycleResult, error) {
		t.Error(what)
		return nil, errors.New(what)
	}
}

// lifecycleReleaseOrCancelledWork is the work of the automatic Move: it ends
// when released or when its cancel flag is set (Rust: a `select!` of
// `release.notified()` and `wait_until_cancelled(&cancelled)`).
func lifecycleReleaseOrCancelledWork(release <-chan struct{}) lifecycleTestWork {
	return func(ctx context.Context, _ *RuntimeState, _ string, control LifecycleControl, _ core.SessionAdmission) (daemonLifecycleResult, error) {
		watchCtx, stop := context.WithCancel(ctx)
		cancelled := make(chan struct{})
		var watcher sync.WaitGroup
		watcher.Add(1)
		go func() {
			defer watcher.Done()
			if core.WaitUntilCancelled(watchCtx, control.Cancelled) == nil {
				close(cancelled)
			}
		}()
		defer func() {
			stop()
			watcher.Wait()
		}()
		select {
		case <-release:
		case <-cancelled:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return daemonLifecycleResultDone{}, nil
	}
}

// lifecycleRegistryWait polls cond until it holds, or fails the test after the
// bound.
func lifecycleRegistryWait(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(lifecycleRegistryTestTimeout)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

// lifecycleRegistryIntents is `state.owner().lifecycle_intents[id].len()`.
func lifecycleRegistryIntents(state *RuntimeState, sessionID string) int {
	return withOwner(state, func(owner *runtimeStateOwner) int { return len(owner.lifecycleIntents[sessionID]) })
}

// lifecycleRegistryNoIntents is `state.owner().lifecycle_intents.is_empty()`:
// no session has a request queued.
func lifecycleRegistryNoIntents(state *RuntimeState) bool {
	return withOwner(state, func(owner *runtimeStateOwner) bool { return len(owner.lifecycleIntents) == 0 })
}

// lifecycleRegistryControl is `state.owner().lifecycle[id].control.clone()`.
func lifecycleRegistryControl(t *testing.T, state *RuntimeState, sessionID string) LifecycleControl {
	t.Helper()
	control, found := withOwner2(state, func(owner *runtimeStateOwner) (LifecycleControl, bool) {
		active, ok := owner.lifecycle[sessionID]
		if !ok {
			return LifecycleControl{}, false
		}
		return active.control, true
	})
	if !found {
		t.Fatalf("no lifecycle entry for %s", sessionID)
	}
	return control
}

// lifecycleRegistryNoticeCount is the number of notices the daemon holds. A
// request that waits for a running operation pushes one as it starts to wait.
func lifecycleRegistryNoticeCount(state *RuntimeState) int {
	return len(noticeTexts(state))
}

// lifecycleCall is a lifecycle request running on its own goroutine: the Go
// form of a Rust future the test polls once and awaits later.
type lifecycleCall struct {
	done  chan struct{}
	watch lifecycleWatch
	err   error
}

// startLifecycleCall runs request on its own goroutine. The goroutine is
// joined when the test ends, after the test's context has been cancelled.
func startLifecycleCall(t *testing.T, request func() (lifecycleWatch, error)) *lifecycleCall {
	t.Helper()
	call := &lifecycleCall{done: make(chan struct{})}
	go func() {
		defer close(call.done)
		call.watch, call.err = request()
	}()
	t.Cleanup(func() { <-call.done })
	return call
}

// pending is `assert!(futures::poll!(&mut request).is_pending())`.
func (c *lifecycleCall) pending(t *testing.T, what string) {
	t.Helper()
	select {
	case <-c.done:
		t.Fatalf("%s ended instead of waiting: %v", what, c.err)
	default:
	}
}

// await is `request.await`: the request's result, or its error.
func (c *lifecycleCall) await(t *testing.T, what string) (lifecycleWatch, error) {
	t.Helper()
	select {
	case <-c.done:
		return c.watch, c.err
	case <-time.After(lifecycleRegistryTestTimeout):
		t.Fatalf("timed out waiting for %s", what)
		panic("unreachable")
	}
}

// awaitStarted is `request.await.unwrap()`.
func (c *lifecycleCall) awaitStarted(t *testing.T, what string) lifecycleWatch {
	t.Helper()
	watch, err := c.await(t, what)
	if err != nil {
		t.Fatalf("%s: %v", what, err)
	}
	return watch
}

// waitLifecycleOutcome is `RuntimeState::wait_lifecycle_result(result).await`:
// it consumes the watch, as Rust's by-value argument does.
func waitLifecycleOutcome(ctx context.Context, result lifecycleWatch) (daemonLifecycleResult, error) {
	defer result.Close()
	return runtimeStateWaitLifecycleResult(ctx, result)
}

// waitLifecycleDone is `RuntimeState::wait_lifecycle_result(result).await
// .unwrap()` for an operation that ends in `Done`.
func waitLifecycleDone(t *testing.T, ctx context.Context, result lifecycleWatch) {
	t.Helper()
	outcome, err := waitLifecycleOutcome(ctx, result)
	if err != nil {
		t.Fatalf("the lifecycle failed: %v", err)
	}
	if _, done := outcome.(daemonLifecycleResultDone); !done {
		t.Fatalf("the lifecycle ended with %#v, want Done", outcome)
	}
}

// workerPollExclusionSessionIDs is `RuntimeState::worker_poll_exclusion_session_ids`,
// a `cfg(test)` item of state.rs: the sessions whose worker a lifecycle owns,
// in order.
func (r *RuntimeState) workerPollExclusionSessionIDs() []string {
	return withOwner(r, func(owner *runtimeStateOwner) []string {
		var ids []string
		for id := range owner.lifecycle {
			if owner.workerIsOwned(id) {
				ids = append(ids, id)
			}
		}
		slices.Sort(ids)
		return ids
	})
}

func TestEquivalentLifecycleRequestsJoinOneDaemonOperation(t *testing.T) {
	isolateTestStore(t)
	state := testRuntimeState(t)
	ctx, cancel := context.WithTimeout(t.Context(), lifecycleRegistryTestTimeout)
	defer cancel()
	var starts atomic.Int32
	release := make(chan struct{})
	started := make(chan struct{}, 1)
	first, err := state.startOrJoinLifecycle(ctx, "session-1", lifecycleKindSuspend,
		func(ctx context.Context, _ *RuntimeState, _ string, _ LifecycleControl, _ core.SessionAdmission) (daemonLifecycleResult, error) {
			starts.Add(1)
			started <- struct{}{}
			select {
			case <-release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			return daemonLifecycleResultDone{}, nil
		})
	if err != nil {
		t.Fatal(err)
	}
	closeTestReceive(t, started, "the first operation to start")
	second, err := state.startOrJoinLifecycle(ctx, "session-1", lifecycleKindSuspend,
		lifecycleNeverRunsWork(t, "joined lifecycle request started duplicate work"))
	if err != nil {
		t.Fatal(err)
	}
	if got := starts.Load(); got != 1 {
		t.Fatalf("starts = %d, want 1", got)
	}
	if automatic, err := state.startAutomaticLifecycle(ctx, "session-1", lifecycleKindResume, lifecycleDoneWork); err == nil {
		automatic.Close()
		t.Fatal("an automatic Resume was admitted beside the running Suspend")
	}

	noticesBefore := lifecycleRegistryNoticeCount(state)
	waiting := startLifecycleCall(t, func() (lifecycleWatch, error) {
		return state.startOrJoinLifecycle(ctx, "session-1", lifecycleKindResume, lifecycleDoneWork)
	})
	lifecycleRegistryWait(t, "the Resume to wait for the running Suspend", func() bool {
		return lifecycleRegistryNoticeCount(state) > noticesBefore
	})
	waiting.pending(t, "the Resume")
	suspendControl := lifecycleRegistryControl(t, state, "session-1")
	if cause, set := suspendControl.cancelCause(); set {
		t.Fatalf("a waiting Resume cancelled the Suspend: %q", cause)
	}
	waitingSecond := startLifecycleCall(t, func() (lifecycleWatch, error) {
		return state.startOrJoinLifecycle(ctx, "session-1", lifecycleKindRestart, lifecycleDoneWork)
	})
	lifecycleRegistryWait(t, "the Restart to queue", func() bool { return lifecycleRegistryIntents(state, "session-1") == 2 })
	waitingSecond.pending(t, "the Restart")
	cancelControl := NewLifecycleControl()
	withoutCheckpoint, err := core.SerdeJSON(core.SuspendConsent{WithoutCheckpoint: true})
	if err != nil {
		t.Fatal(err)
	}
	withoutCheckpointKey := string(withoutCheckpoint)
	cancelledWait := startLifecycleCall(t, func() (lifecycleWatch, error) {
		return state.startOrJoinLifecycleControlled(ctx, "session-1", lifecycleKindSuspend, nil, &withoutCheckpointKey, &cancelControl,
			lifecycleNeverRunsWork(t, "cancelled queued work ran"))
	})
	lifecycleRegistryWait(t, "the cancellable Suspend to queue", func() bool { return lifecycleRegistryIntents(state, "session-1") == 3 })
	cancelledWait.pending(t, "the cancellable Suspend")
	if !cancelControl.RequestCancel("test cancels queued request") {
		t.Fatal("the queued request refused its cancel")
	}
	if watch, err := cancelledWait.await(t, "the cancelled request to end"); err == nil {
		watch.Close()
		t.Fatal("a cancelled queued request was admitted")
	}
	if queued := lifecycleRegistryIntents(state, "session-1"); queued != 2 {
		t.Fatalf("queued intents = %d, want 2", queued)
	}
	// The daemon task is independent of either client waiter.
	first.Close()
	close(release)
	waitLifecycleDone(t, ctx, second)
	waitLifecycleDone(t, ctx, waiting.awaitStarted(t, "the Resume"))
	waitLifecycleDone(t, ctx, waitingSecond.awaitStarted(t, "the Restart"))

	// A person preempts an automatic Move only before its commit. The same
	// registry waits for a committed Move without setting its cancel flag.
	for _, committed := range []bool{false, true} {
		release := make(chan struct{})
		automatic, err := state.startAutomaticLifecycle(ctx, "automatic-move", lifecycleKindMove, lifecycleReleaseOrCancelledWork(release))
		if err != nil {
			t.Fatal(err)
		}
		control := lifecycleRegistryControl(t, state, "automatic-move")
		if committed && !control.GrantCommit() {
			t.Fatal("the commit of the automatic Move was refused")
		}
		noticesBefore := lifecycleRegistryNoticeCount(state)
		manual := startLifecycleCall(t, func() (lifecycleWatch, error) {
			return state.startOrJoinLifecycle(ctx, "automatic-move", lifecycleKindResume,
				func(context.Context, *RuntimeState, string, LifecycleControl, core.SessionAdmission) (daemonLifecycleResult, error) {
					// The Resume owns the session only once the Move has
					// ended. Rust's single poll shows the Resume pending
					// before the Move's task can run; here the cancelled
					// Move's task ends at once, so the Resume's own work
					// checks the ordering instead.
					if automatic.Borrow() == nil {
						t.Error("the Resume ran while the automatic Move still owned the session")
					}
					return daemonLifecycleResultDone{}, nil
				})
		})
		lifecycleRegistryWait(t, "the Resume to wait for the automatic Move", func() bool {
			return lifecycleRegistryNoticeCount(state) > noticesBefore
		})
		if committed {
			manual.pending(t, "the Resume")
		}
		if got := control.Cancelled.Load(); got != !committed {
			t.Fatalf("committed=%v: the automatic Move's cancel flag = %v, want %v", committed, got, !committed)
		}
		if committed {
			close(release)
		}
		waitLifecycleDone(t, ctx, manual.awaitStarted(t, "the Resume"))
		outcome, err := waitLifecycleOutcome(ctx, automatic)
		if committed {
			if err != nil {
				t.Fatalf("the committed Move failed: %v", err)
			}
			if _, done := outcome.(daemonLifecycleResultDone); !done {
				t.Fatalf("the committed Move ended with %#v, want Done", outcome)
			}
		}
	}
	if got := starts.Load(); got != 1 {
		t.Fatalf("starts = %d, want 1", got)
	}
}

// Hard-won: 80934557: excluding graceful Close dropped the manager lease so a fast Stop failed as not managed.
func TestCloseKeepsWorkerTargetAvailableForCheckpointLease(t *testing.T) {
	isolateTestStore(t)
	state := testRuntimeState(t)
	ctx, cancel := context.WithTimeout(t.Context(), lifecycleRegistryTestTimeout)
	defer cancel()
	release := make(chan struct{})
	result, err := state.startOrJoinLifecycle(ctx, "session-1", lifecycleKindSuspend, closeTestWaiter(release))
	if err != nil {
		t.Fatal(err)
	}

	if excluded := state.workerPollExclusionSessionIDs(); len(excluded) != 0 {
		t.Fatalf("a graceful close excludes workers from polling: %v", excluded)
	}

	close(release)
	waitLifecycleDone(t, ctx, result)
}

func TestMoveJoinsOnlyMatchingSelectionsAndRunsOtherSessionsConcurrently(t *testing.T) {
	isolateTestStore(t)
	state := testRuntimeState(t)
	ctx, cancel := context.WithTimeout(t.Context(), lifecycleRegistryTestTimeout)
	defer cancel()
	release := make(chan struct{})
	first, err := state.startOrJoinLifecycleWithKey(ctx, "move-join-one", lifecycleKindMove, nil,
		ptrTo("profile-a/target-a/discard"), closeTestWaiter(release))
	if err != nil {
		t.Fatal(err)
	}
	if !sessionruntime.MoveOwnsSession("move-join-one") {
		t.Fatal("a running Move does not own its session")
	}
	duplicate, err := state.startOrJoinLifecycleWithKey(ctx, "move-join-one", lifecycleKindMove, nil,
		ptrTo("profile-a/target-a/discard"), lifecycleNeverRunsWork(t, "duplicate move launched a second writer"))
	if err != nil {
		t.Fatal(err)
	}
	noticesBefore := lifecycleRegistryNoticeCount(state)
	differing := startLifecycleCall(t, func() (lifecycleWatch, error) {
		return state.startOrJoinLifecycleWithKey(ctx, "move-join-one", lifecycleKindMove, nil,
			ptrTo("profile-b/target-a/discard"), lifecycleDoneWork)
	})
	lifecycleRegistryWait(t, "the differing Move to wait for the running Move", func() bool {
		return lifecycleRegistryNoticeCount(state) > noticesBefore
	})
	differing.pending(t, "the differing Move")
	unrelated, err := state.startOrJoinLifecycleWithKey(ctx, "move-join-two", lifecycleKindMove, nil,
		ptrTo("profile-b/target-b/start"), lifecycleDoneWork)
	if err != nil {
		t.Fatal(err)
	}
	unrelatedChannel := unrelated.Clone()
	waitLifecycleDone(t, ctx, unrelated)
	state.removeCompletedLifecycle(unrelatedChannel)
	unrelatedChannel.Close()
	if sessionruntime.MoveOwnsSession("move-join-two") {
		t.Fatal("a finished Move still owns its session")
	}
	first.Close() // An initiating client can disappear without cancelling.
	close(release)
	channel := duplicate.Clone()
	waitLifecycleDone(t, ctx, duplicate)
	state.removeCompletedLifecycle(channel)
	channel.Close()
	differingWatch := differing.awaitStarted(t, "the differing Move")
	channel = differingWatch.Clone()
	waitLifecycleDone(t, ctx, differingWatch)
	state.removeCompletedLifecycle(channel)
	channel.Close()
	if sessionruntime.MoveOwnsSession("move-join-one") {
		t.Fatal("a finished Move still owns its session")
	}
}

func TestMoveTaskPanicReportsFailureAndReleasesMutationHold(t *testing.T) {
	isolateTestStore(t)
	state := testRuntimeState(t)
	logs, events := captureFailureEvents(t)
	ctx, cancel := context.WithTimeout(t.Context(), lifecycleRegistryTestTimeout)
	defer cancel()
	result, err := state.startOrJoinLifecycleWithKey(ctx, "move-panics", lifecycleKindMove, nil, ptrTo("destination"),
		func(context.Context, *RuntimeState, string, LifecycleControl, core.SessionAdmission) (daemonLifecycleResult, error) {
			panic("injected move task panic")
		})
	if err != nil {
		t.Fatal(err)
	}
	channel := result.Clone()
	defer channel.Close()
	_, outcomeErr := waitLifecycleOutcome(ctx, result)
	if outcomeErr == nil || !strings.Contains(outcomeErr.Error(), "daemon lifecycle task failed") {
		t.Fatalf("the panicking Move's result = %v, want a task failure", outcomeErr)
	}
	rebuilt, ok := errors.AsType[*rebuiltLifecycleFailure](outcomeErr)
	if !ok || !async.IsReportedTaskPanic(rebuilt.logError()) || errors.Unwrap(rebuilt) != nil {
		t.Fatalf("want a reported panic visible only to the logger, got %#v", outcomeErr)
	}
	log := logs.String()
	checkViewerPanicLog(t, log, events(), t.Name(), rebuilt.loggedReference)
	if !strings.HasPrefix(rebuilt.loggedReference, "lifecycle-") ||
		!strings.Contains(log, `msg="lifecycle operation failed"`) || !strings.Contains(log, outcomeErr.Error()) {
		t.Fatalf("missing lifecycle failure with reference %q in %s", rebuilt.loggedReference, log)
	}
	state.removeCompletedLifecycle(channel)
	if sessionruntime.MoveOwnsSession("move-panics") {
		t.Fatal("a panicked Move still owns its session")
	}
}

func TestDaemonLifecycleReportsBalancedConcurrentStages(t *testing.T) {
	isolateTestStore(t)
	state := testRuntimeState(t)
	ctx, cancel := context.WithTimeout(t.Context(), lifecycleRegistryTestTimeout)
	defer cancel()
	release := make(chan struct{})
	result, err := state.startOrJoinLifecycle(ctx, "session-1", lifecycleKindCreate, closeTestWaiter(release))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := state.workerPollExclusionSessionIDs(), []string{"session-1"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("worker poll exclusions = %v, want %v", got, want)
	}
	executor := newDaemonStageReportingExecutor(&controller.RefusingExecutor{Value: "a stage notification"}, state, "session-1")
	cloning := core.ProvisionStage{Kind: core.ProvisionStageCloning}
	syncing := core.ProvisionStage{Kind: core.ProvisionStageSyncing}
	executor.StageStarted(cloning)
	executor.StageStarted(cloning)
	executor.StageStarted(syncing)
	executor.StageFinished(cloning)
	withOwner(state, func(owner *runtimeStateOwner) struct{} {
		active, ok := owner.lifecycle["session-1"]
		if !ok {
			t.Error("no lifecycle entry for session-1")
			return struct{}{}
		}
		if got := active.activeStages[cloning].V0; got != 1 {
			t.Errorf("Cloning count = %d, want 1", got)
		}
		if got := active.activeStages[syncing].V0; got != 1 {
			t.Errorf("Syncing count = %d, want 1", got)
		}
		return struct{}{}
	})
	executor.StageFinished(cloning)
	executor.StageFinished(syncing)
	empty := withOwner(state, func(owner *runtimeStateOwner) bool {
		active, ok := owner.lifecycle["session-1"]
		return ok && len(active.activeStages) == 0
	})
	if !empty {
		t.Fatal("the lifecycle still reports stages once every one finished")
	}
	close(release)
	waitLifecycleDone(t, ctx, result)
}

func TestCompletedStopStaysVisibleUntilCleanupTakesOwnership(t *testing.T) {
	isolateTestStore(t)
	state := testRuntimeState(t)
	ctx, cancel := context.WithTimeout(t.Context(), lifecycleRegistryTestTimeout)
	defer cancel()
	complete, result := async.NewWatch[*lifecycleResult](nil)
	_, acceptance := async.NewWatch(&async.Result[struct{}]{})
	withOwner(state, func(owner *runtimeStateOwner) struct{} {
		owner.lifecycle["cleanup-gap"] = &activeLifecycle{
			origin:                core.LifecycleOriginPerson,
			acceptance:            acceptance,
			moveOperationID:       nil,
			restartIntent:         nil,
			upgradeWork:           async.NewMutex[*core.UpgradeWork](nil),
			phase:                 lifecyclePhaseExecuting{},
			operationID:           "closing-operation",
			control:               NewLifecycleControl(),
			kind:                  lifecycleKindSuspend,
			startedAtEpochSeconds: 1,
			activeStages: map[core.ProvisionStage]struct {
				V0 int
				V1 uint64
			}{},
			progress:          newLifecycleProgress(),
			resumeWorkspaceID: nil,
			resumeDestination: nil,
			notice:            nil,
			requestKey:        nil,
			moveGuard:         nil,
			result:            result.Clone(),
		}
		return struct{}{}
	})
	withOwner(state, func(owner *runtimeStateOwner) struct{} {
		outcome := lifecycleResult{Value: daemonLifecycleResultDeferredCleanup{}}
		owner.completeLifecycle("cleanup-gap", "closing-operation", outcome)
		complete.SendReplace(&outcome)
		return struct{}{}
	})
	state.removeCompletedLifecycle(result)
	view := state.ActiveLifecycles()
	if len(view) != 1 {
		t.Fatalf("active lifecycles = %+v, want the completed stop", view)
	}
	if view[0].OperationID != "closing-operation" {
		t.Fatalf("operation id = %q, want closing-operation", view[0].OperationID)
	}
	if view[0].Cancellable {
		t.Fatal("a completed stop is cancellable")
	}
	release := make(chan struct{})
	cleanup, err := state.startOrJoinLifecycle(ctx, "cleanup-gap", lifecycleKindCleanup, closeTestWaiter(release))
	if err != nil {
		t.Fatal(err)
	}
	state.removeCompletedLifecycle(result)
	view = state.ActiveLifecycles()
	if len(view) != 1 {
		t.Fatalf("active lifecycles = %+v, want the cleanup", view)
	}
	if view[0].Kind != wiretypes.RuntimeLifecycleKindCleanup {
		t.Fatalf("kind = %v, want Cleanup", view[0].Kind)
	}
	if view[0].OperationID == "closing-operation" {
		t.Fatal("the cleanup kept the stop's operation id")
	}
	receipt := client.LifecycleReceipt{SessionID: "cleanup-gap", OperationID: "closing-operation"}
	completion, err := state.waitSessionLifecycle(ctx, receipt)
	if _, done := completion.(client.LifecycleCompletionDone); err != nil || !done {
		t.Fatalf("stop receipt during cleanup = %#v, %v, want Done", completion, err)
	}
	close(release)
	waitLifecycleDone(t, ctx, cleanup)
	if remaining := state.ActiveLifecycles(); len(remaining) != 0 {
		t.Fatalf("active lifecycles = %+v, want none", remaining)
	}
}

// `session_projection` holds the controller lock while it reads the
// lifecycle view, and that view also needs the controller. A re-lock on
// the same thread hangs the daemon, so the read must finish promptly.
//
// Hard-won: 2980a9b9: web feed projection self-deadlocked on lifecycle state and hung the daemon.
func TestSessionProjectionReadsLifecyclesWithoutRelockingTheController(t *testing.T) {
	isolateTestStore(t)
	state := testRuntimeState(t)
	ctx, cancel := context.WithTimeout(t.Context(), lifecycleRegistryTestTimeout)
	defer cancel()
	release := make(chan struct{})
	running, err := state.startOrJoinLifecycle(ctx, "session-1", lifecycleKindSuspend, closeTestWaiter(release))
	if err != nil {
		t.Fatal(err)
	}
	visible := make(chan int, 1)
	go func() {
		_, lifecycles := state.SessionProjection()
		visible <- len(lifecycles)
	}()
	if got := closeTestReceive(t, visible, "the session projection (it must not deadlock on the controller lock)"); got != 1 {
		t.Fatalf("visible lifecycles = %d, want 1", got)
	}
	close(release)
	waitLifecycleDone(t, ctx, running)
}

func TestLifecycleIdentitySurvivesJoinButChangesForNextOperation(t *testing.T) {
	isolateTestStore(t)
	state := testRuntimeState(t)
	ctx, cancel := context.WithTimeout(t.Context(), lifecycleRegistryTestTimeout)
	defer cancel()
	release := make(chan struct{})
	first, err := state.startOrJoinLifecycle(ctx, "identity", lifecycleKindResume, closeTestWaiter(release))
	if err != nil {
		t.Fatal(err)
	}
	operationID := func() string {
		t.Helper()
		views := state.ActiveLifecycles()
		if len(views) == 0 {
			t.Fatal("no active lifecycle")
		}
		return views[0].OperationID
	}
	firstID := operationID()
	joined, err := state.startOrJoinLifecycle(ctx, "identity", lifecycleKindResume,
		lifecycleNeverRunsWork(t, "joined operation must not run twice"))
	if err != nil {
		t.Fatal(err)
	}
	if got := operationID(); got != firstID {
		t.Fatalf("the join changed the operation id: %q, want %q", got, firstID)
	}
	close(release)
	waitLifecycleDone(t, ctx, first.Clone())
	waitLifecycleDone(t, ctx, joined)
	state.removeCompletedLifecycle(first)
	receipt := client.LifecycleReceipt{SessionID: "identity", OperationID: firstID}
	completion, err := state.waitSessionLifecycle(ctx, receipt)
	if _, done := completion.(client.LifecycleCompletionDone); err != nil || !done {
		t.Fatalf("receipt after the joined waiter finished = %#v, %v, want Done", completion, err)
	}
	releaseSecond := make(chan struct{})
	second, err := state.startOrJoinLifecycle(ctx, "identity", lifecycleKindResume, closeTestWaiter(releaseSecond))
	if err != nil {
		t.Fatal(err)
	}
	secondID := operationID()
	if secondID == firstID {
		t.Fatalf("the next operation reused the operation id %q", firstID)
	}
	state.removeCompletedLifecycle(first)
	if got := operationID(); got != secondID {
		t.Fatalf("removing the first operation's result changed the second's id: %q, want %q", got, secondID)
	}
	first.Close()
	close(releaseSecond)
	waitLifecycleDone(t, ctx, second)
}

// Hard-won: #1384: an abandoned failed close blocked a fresh request with a different key.
func TestCompletedCloseAllowsAFreshRequestAfterItsCallerDisconnects(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	state := testRuntimeState(t)
	ctx, cancel := context.WithTimeout(t.Context(), lifecycleRegistryTestTimeout)
	defer cancel()
	release := make(chan struct{})
	first, err := state.startOrJoinLifecycleWithKey(ctx, "child-close", lifecycleKindSuspend, nil, ptrTo("first-request"),
		func(ctx context.Context, _ *RuntimeState, _ string, _ LifecycleControl, _ core.SessionAdmission) (daemonLifecycleResult, error) {
			select {
			case <-release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			return nil, errors.New("injected close failure")
		})
	if err != nil {
		t.Fatal(err)
	}
	firstResult := first.Clone()
	defer firstResult.Close()
	first.Close()
	freshRequest := func(ctx context.Context) (lifecycleWatch, error) {
		return state.startOrJoinLifecycleWithKey(ctx, "child-close", lifecycleKindSuspend, nil, ptrTo("fresh-request"), lifecycleDoneWork)
	}
	// The waiting request is dropped: cancelling its context is what drops a
	// Rust future.
	waitingCtx, dropWaiting := context.WithCancel(ctx)
	waiting := startLifecycleCall(t, func() (lifecycleWatch, error) { return freshRequest(waitingCtx) })
	lifecycleRegistryWait(t, "the fresh request to queue", func() bool { return lifecycleRegistryIntents(state, "child-close") == 1 })
	waiting.pending(t, "the fresh request")
	dropWaiting()
	if watch, err := waiting.await(t, "the dropped request to end"); !errors.Is(err, context.Canceled) {
		if watch != nil {
			watch.Close()
		}
		t.Fatalf("the dropped request ended with %v, want its context's cancellation", err)
	}
	if !lifecycleRegistryNoIntents(state) {
		t.Fatal("the dropped request left its intent queued")
	}
	close(release)
	_, err = waitLifecycleOutcome(ctx, firstResult.Clone())
	if err == nil || !strings.Contains(errorChainText(err), "injected close failure") {
		t.Fatalf("the failed close's result = %v", err)
	}
	// Replay after completion, while the result is retained independently
	// of the original caller, must still return that same result.
	replay, err := state.startOrJoinLifecycleWithKey(ctx, "child-close", lifecycleKindSuspend, nil, ptrTo("first-request"),
		lifecycleNeverRunsWork(t, "replaying a request must not run it twice"))
	if err != nil {
		t.Fatal(err)
	}
	_, err = waitLifecycleOutcome(ctx, replay)
	if err == nil || !strings.Contains(errorChainText(err), "injected close failure") {
		t.Fatalf("the replayed close's result = %v", err)
	}
	// No caller removes the first operation's retained result.
	second, err := freshRequest(ctx)
	if err != nil {
		t.Fatalf("a completed close must not reserve the child: %v", err)
	}
	state.removeCompletedLifecycle(firstResult)
	waitLifecycleDone(t, ctx, second)
}

func TestCommittedCreationCannotBeCancelledByAnotherSurface(t *testing.T) {
	isolateTestStore(t)
	state := testRuntimeState(t)
	ctx, cancel := context.WithTimeout(t.Context(), lifecycleRegistryTestTimeout)
	defer cancel()
	control := NewLifecycleControl()
	release := make(chan struct{})
	result, err := state.startOrJoinLifecycleControlled(ctx, "committed", lifecycleKindCreate, nil, nil, &control, closeTestWaiter(release))
	if err != nil {
		t.Fatal(err)
	}
	cancellable := func() bool {
		t.Helper()
		views := state.ActiveLifecycles()
		if len(views) == 0 {
			t.Fatal("no active lifecycle")
		}
		return views[0].Cancellable
	}
	if !cancellable() {
		t.Fatal("an uncommitted create is not cancellable")
	}
	if !control.GrantCommit() {
		t.Fatal("the commit was refused")
	}
	if cancellable() {
		t.Fatal("a committed create is cancellable")
	}
	if err := state.CancelLifecycleWithIntent(ctx, "committed"); err == nil {
		t.Fatal("another surface cancelled a committed create")
	}
	if cancelled, err := state.CancelLifecycleIfActive(ctx, "committed"); err == nil {
		t.Fatalf("another surface cancelled a committed create (cancelled=%v)", cancelled)
	}
	if control.Cancelled.Load() {
		t.Fatal("a refused cancel reached the committed create")
	}
	close(release)
	waitLifecycleDone(t, ctx, result)
}

// Hard-won: 7b694803: Alt-X stayed available and could cancel teardown after the checkpoint gate.
func TestACloseRemovingTheTargetStopsOfferingCancellation(t *testing.T) {
	isolateTestStore(t)
	state := testRuntimeState(t)
	ctx, cancel := context.WithTimeout(t.Context(), lifecycleRegistryTestTimeout)
	defer cancel()
	session := runtimeTestSession("destroying", "workspace", core.SessionStateClosing)
	session.Target = core.TargetLocatorLocalPodman{
		ContainerID:      strings.Repeat("a", 64),
		WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{},
	}
	insertTestSession(state, session)
	release := make(chan struct{})
	control := NewLifecycleControl()
	result, err := state.startOrJoinLifecycleControlled(ctx, "destroying", lifecycleKindSuspend, nil, nil, &control, closeTestWaiter(release))
	if err != nil {
		t.Fatal(err)
	}
	cancellable := func() bool {
		t.Helper()
		views := state.ActiveLifecycles()
		if len(views) == 0 {
			t.Fatal("no active lifecycle")
		}
		return views[0].Cancellable
	}

	// A stale Move cancellation must identify the stop it left running.
	move := lifecycleKindMove
	if _, err := state.requestLifecycleCancel(session.ID, &move, nil); err == nil || !strings.Contains(err.Error(), "its stop was left running") {
		t.Errorf("Move cancellation during close = %v", err)
	}

	// Before the checkpoint gate the stop is still cancellable.
	if !cancellable() {
		t.Fatal("the stop is not cancellable before the checkpoint gate")
	}

	// The close commits at its point of no return, before its record says
	// `Destroying`; from then on the control refuses a cancel.
	if !control.GrantCommit() {
		t.Fatal("the commit was refused")
	}

	if cancellable() {
		t.Fatal("the committed close is still offered for cancellation")
	}
	err = state.CancelLifecycleWithIntent(ctx, "destroying")
	if err == nil || !strings.Contains(err.Error(), "has begun closing and cannot be cancelled") {
		t.Fatalf("unexpected error: %v", err)
	}
	if lifecycleRegistryControl(t, state, "destroying").Cancelled.Load() {
		t.Fatal("a refused cancel must not reach the running teardown")
	}

	close(release)
	waitLifecycleDone(t, ctx, result)
}

// Hard-won: 6c9e3f638: a queued personal lifecycle could take ownership between destroy preemption and admission.
func TestForceDestructionPreemptsARunningLifecycleAndWaitsForIt(t *testing.T) {
	isolateTestStore(t)
	state := testRuntimeState(t)
	ctx, cancel := context.WithTimeout(t.Context(), lifecycleRegistryTestTimeout)
	defer cancel()
	release := make(chan struct{})
	started := make(chan struct{}, 1)
	first, err := state.startOrJoinLifecycle(ctx, "session-1", lifecycleKindCreate,
		func(ctx context.Context, _ *RuntimeState, _ string, _ LifecycleControl, _ core.SessionAdmission) (daemonLifecycleResult, error) {
			started <- struct{}{}
			select {
			case <-release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			return daemonLifecycleResultDone{}, nil
		})
	if err != nil {
		t.Fatal(err)
	}
	closeTestReceive(t, started, "the Create to start")
	var resumed atomic.Bool
	noticesBefore := lifecycleRegistryNoticeCount(state)
	queuedResume := startLifecycleCall(t, func() (lifecycleWatch, error) {
		return state.startOrJoinLifecycle(ctx, "session-1", lifecycleKindResume,
			func(context.Context, *RuntimeState, string, LifecycleControl, core.SessionAdmission) (daemonLifecycleResult, error) {
				resumed.Store(true)
				return daemonLifecycleResultDone{}, nil
			})
	})
	lifecycleRegistryWait(t, "the Resume to wait for the Create", func() bool {
		return lifecycleRegistryNoticeCount(state) > noticesBefore
	})
	queuedResume.pending(t, "the Resume")
	destroyRelease := make(chan struct{})
	destroy := startLifecycleCall(t, func() (lifecycleWatch, error) {
		return state.startOrJoinLifecycle(ctx, "session-1", lifecycleKindForceDestroy, closeTestWaiter(destroyRelease))
	})
	// The destroy cancels the running Create and waits for it to stop.
	lifecycleRegistryWait(t, "the destroy to cancel the Create", func() bool {
		return lifecycleRegistryControl(t, state, "session-1").Cancelled.Load()
	})
	destroy.pending(t, "the destroy")
	close(release)
	waitLifecycleDone(t, ctx, first)
	// Even when the older waiter is woken first after completion, destroy
	// owns the next admission. It cannot slip behind a new personal operation.
	destroyed := destroy.awaitStarted(t, "the destroy")
	kind := withOwner(state, func(owner *runtimeStateOwner) lifecycleKind { return owner.lifecycle["session-1"].kind })
	if kind != lifecycleKindForceDestroy {
		t.Fatalf("the lifecycle that owns the session = %v, want ForceDestroy", kind)
	}
	if resumed.Load() {
		t.Fatal("the Resume ran before the destroy finished")
	}
	queuedResume.pending(t, "the Resume")
	close(destroyRelease)
	waitLifecycleDone(t, ctx, destroyed)
	waitLifecycleDone(t, ctx, queuedResume.awaitStarted(t, "the Resume"))
	if !resumed.Load() {
		t.Fatal("the queued Resume never ran")
	}
	if !lifecycleRegistryNoIntents(state) {
		t.Fatal("a queued intent is left after every request finished")
	}
}
