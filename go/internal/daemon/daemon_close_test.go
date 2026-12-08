// Port of the tests of mj-daemon/src/daemon/tests.rs that exercise only
// close.rs and restart.rs (close.rs has no inline test module): the close's
// commit, the wait a close makes for the operation it finds, the Restart
// container-teardown phase, and the durable Restart intents.

package daemon

import (
	"context"
	"database/sql"
	"errors"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// closeTestTimeout bounds every wait of these tests, so a lifecycle that never
// answers fails the test instead of hanging it.
const closeTestTimeout = 30 * time.Second

// insertTestSession is `state.owner().edit_sessions(|sessions| sessions.insert(..))`.
func insertTestSession(state *RuntimeState, record core.SessionRecord) {
	withOwner(state, func(owner *runtimeStateOwner) struct{} {
		owner.editSessions(func(sessions *core.SnapshotMap[string, core.SessionRecord]) any {
			sessions.Insert(record.ID, record)
			return nil
		})
		return struct{}{}
	})
}

// closeTestWaiter is a lifecycle's work that holds until release is closed,
// and answers Done.
func closeTestWaiter(release <-chan struct{}) func(context.Context, *RuntimeState, string, LifecycleControl, core.SessionAdmission) (daemonLifecycleResult, error) {
	return func(ctx context.Context, _ *RuntimeState, _ string, _ LifecycleControl, _ core.SessionAdmission) (daemonLifecycleResult, error) {
		select {
		case <-release:
			return daemonLifecycleResultDone{}, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// closeTestReceive reads one value from ch, or fails the test after the bound.
func closeTestReceive[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case value := <-ch:
		return value
	case <-time.After(closeTestTimeout):
		t.Fatalf("timed out waiting for %s", what)
		panic("unreachable")
	}
}

// The final generation is verified before close commits; once the commit wins,
// neither the phone control nor a daemon cancellation may interrupt teardown.
//
// Hard-won: #1218: a cancel accepted after the suspend's checkpoint commit failed its teardown
// Hard-won: #1507: phone cancellation must share the admitted close commit control.
func TestACancelAfterTheCloseCommitsIsRefusedAndTheTeardownFinishes(t *testing.T) {
	isolateTestStore(t)
	state := testRuntimeState(t)
	insertTestSession(state, runtimeTestSession("session-1", "workspace", core.SessionStateRunning))
	reached := make(chan LifecycleControl, 1)
	release := make(chan struct{})
	ctx, cancel := context.WithTimeout(t.Context(), closeTestTimeout)
	defer cancel()
	closing, err := state.startOrJoinLifecycle(ctx, "session-1", lifecycleKindSuspend,
		func(ctx context.Context, _ *RuntimeState, _ string, control LifecycleControl, _ core.SessionAdmission) (daemonLifecycleResult, error) {
			if err := runtimeStateCommitClose(&control); err != nil {
				return nil, err
			}
			reached <- control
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
	control := closeTestReceive(t, reached, "the close to commit")
	if control.RequestCancel("phone cancellation after commit") {
		t.Fatal("a cancel was accepted after the close committed")
	}
	refusal := state.CancelLifecycleWithIntent(ctx, "session-1")
	if refusal == nil || !strings.Contains(errorChainText(refusal), "has begun closing and cannot be cancelled") {
		t.Fatalf("cancel refusal = %v", refusal)
	}
	close(release)
	if _, err := runtimeStateWaitLifecycleResult(ctx, closing); err != nil {
		t.Fatalf("the committed close did not finish: %v", err)
	}
}

// A cancellation that wins while final capture is underway prevents the
// close commit and leaves the lifecycle owner free to roll back its source.
//
// Hard-won: #1507: a pre-admission phone cancel was ignored by the new Suspend owner.
func TestACancelBeforeTheCloseCommitsLeavesTheSessionRunning(t *testing.T) {
	isolateTestStore(t)
	state := testRuntimeState(t)
	var teardown atomic.Bool
	insertTestSession(state, runtimeTestSession("session-1", "workspace", core.SessionStateRunning))
	reached := make(chan LifecycleControl, 1)
	release := make(chan struct{})
	ctx, cancel := context.WithTimeout(t.Context(), closeTestTimeout)
	defer cancel()
	closing, err := state.startOrJoinLifecycle(ctx, "session-1", lifecycleKindSuspend,
		func(ctx context.Context, _ *RuntimeState, _ string, control LifecycleControl, _ core.SessionAdmission) (daemonLifecycleResult, error) {
			reached <- control
			select {
			case <-release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			if err := runtimeStateCommitClose(&control); err != nil {
				return nil, err
			}
			teardown.Store(true)
			return daemonLifecycleResultDone{}, nil
		})
	if err != nil {
		t.Fatal(err)
	}
	control := closeTestReceive(t, reached, "the close to start")
	if !control.RequestCancel("phone cancellation before commit") {
		t.Fatal("a cancel before the commit was refused")
	}
	close(release)
	_, err = runtimeStateWaitLifecycleResult(ctx, closing)
	if err == nil || !strings.Contains(errorChainText(err), "cancelled") {
		t.Fatalf("close result = %v, want a cancellation", err)
	}
	if teardown.Load() {
		t.Fatal("the teardown ran after the cancel won")
	}
}

func TestPhoneCancelUsesTheRestartLifecycleCancellabilityGuard(t *testing.T) {
	isolateTestStore(t)
	state := testRuntimeState(t)
	record := runtimeTestSession("restart-guard", "workspace", core.SessionStateClosing)
	record.Target = nil
	insertTestSession(state, record)
	release := make(chan struct{})
	ctx, cancel := context.WithTimeout(t.Context(), closeTestTimeout)
	defer cancel()
	operation, err := state.startOrJoinLifecycle(ctx, "restart-guard", lifecycleKindRestart, closeTestWaiter(release))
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
		t.Fatal("a Restart is cancellable before its teardown")
	}
	if err := state.beginRestartContainerTeardown("restart-guard", "restart-owned"); err != nil {
		t.Fatal(err)
	}
	if cancellable() {
		t.Fatal("a Restart removing its container is no longer cancellable")
	}
	if cancelled, err := state.CancelLifecycleIfActive(ctx, "restart-guard"); err == nil {
		t.Fatalf("a cancel during the teardown was accepted (cancelled=%v)", cancelled)
	}
	withOwner(state, func(owner *runtimeStateOwner) struct{} {
		if owner.lifecycle["restart-guard"].control.Cancelled.Load() {
			t.Error("a refused cancel reached the teardown")
		}
		return struct{}{}
	})
	state.finishRestartContainerTeardown("restart-guard")
	if !cancellable() {
		t.Fatal("a Restart is cancellable again once the teardown ends")
	}
	close(release)
	if _, err := runtimeStateWaitLifecycleResult(ctx, operation); err != nil {
		t.Fatal(err)
	}
}

func TestCloseWaitsForCancelledOrCommittedProvisioningToReleaseOwnership(t *testing.T) {
	isolateTestStore(t)
	for _, committed := range []bool{false, true} {
		state := testRuntimeState(t)
		control := NewLifecycleControl()
		release := make(chan struct{})
		ctx, cancel := context.WithTimeout(t.Context(), closeTestTimeout)
		if _, err := state.startOrJoinLifecycleControlled(ctx, "close-race", lifecycleKindCreate, nil, nil, &control, closeTestWaiter(release)); err != nil {
			t.Fatal(err)
		}
		withOwner(state, func(owner *runtimeStateOwner) struct{} {
			owner.lifecycle["close-race"].origin = core.LifecycleOriginAutomatic
			return struct{}{}
		})
		if committed && !control.GrantCommit() {
			t.Fatal("the commit was refused")
		}
		state.RequestClose("close-race")
		waiter := make(chan error, 1)
		go func() { waiter <- state.waitBeforeClose(ctx, "close-race") }()
		if !committed {
			// The close asks the automatic operation to stop; wait for it.
			deadline := time.Now().Add(closeTestTimeout)
			for !control.Cancelled.Load() && time.Now().Before(deadline) {
				time.Sleep(time.Millisecond)
			}
		} else {
			time.Sleep(100 * time.Millisecond)
		}
		select {
		case err := <-waiter:
			t.Fatalf("cleanup must wait for the owning operation, but it ended with %v", err)
		default:
		}
		if got := control.Cancelled.Load(); got != !committed {
			t.Fatalf("committed=%v: cancelled = %v, want %v", committed, got, !committed)
		}
		if got, found := state.SessionState("close-race"); !found || got != core.SessionStateClosing {
			t.Fatalf("session state = %v (found %v), want Closing", got, found)
		}
		close(release)
		select {
		case err := <-waiter:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("the close did not finish once the operation released its ownership")
		}
		withOwner(state, func(owner *runtimeStateOwner) struct{} {
			if _, held := owner.lifecycle["close-race"]; held {
				t.Error("the finished operation still holds the session")
			}
			return struct{}{}
		})
		cancel()
	}
}

// Hard-won: b0bc92951: a failed Restart kept its settings lock through a later Suspend.
func TestAWaitingClosePreservesTheIntentOfReservedRestartTeardown(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	session := runtimeTestSession("session-1", core.DefaultWorkspaceID, core.SessionStateClosing)
	if err := store.SaveSession(&session); err != nil {
		t.Fatal(err)
	}
	intent, err := store.BeginSessionRestart("session-1", "restart-owned", new(atomic.Bool), true)
	if err != nil {
		t.Fatal(err)
	}
	state := testRuntimeState(t)
	insertTestSession(state, session)
	release := make(chan struct{})
	ctx, cancel := context.WithTimeout(t.Context(), closeTestTimeout)
	defer cancel()
	operation, err := state.startOrJoinLifecycle(ctx, "session-1", lifecycleKindRestart, closeTestWaiter(release))
	if err != nil {
		t.Fatal(err)
	}
	if err := state.beginRestartContainerTeardown("session-1", intent.OperationID); err != nil {
		t.Fatal(err)
	}
	closing := make(chan error, 1)
	go func() { closing <- state.waitBeforeClose(ctx, "session-1") }()
	// Drive the waiting close while teardown is deliberately held. It must
	// neither cancel that owner nor delete the durable recovery permission.
	select {
	case err := <-closing:
		t.Fatalf("the close ended while the teardown was held: %v", err)
	case <-time.After(250 * time.Millisecond):
	}
	assertRestartIntents(t, []store.SessionRestartIntent{intent})
	withOwner(state, func(owner *runtimeStateOwner) struct{} {
		if owner.lifecycle["session-1"].control.Cancelled.Load() {
			t.Error("the waiting close cancelled the Restart")
		}
		return struct{}{}
	})
	close(release)
	if _, err := runtimeStateWaitLifecycleResult(ctx, operation); err != nil {
		t.Fatal(err)
	}
	if err := closeTestReceive(t, closing, "the close"); err != nil {
		t.Fatal(err)
	}
	assertRestartIntents(t, nil)

	// A failed Restart retains its recovery intent. A later Suspend must
	// release that exact intent even though the old task is already complete.
	failedRestart := func(operationID string) store.SessionRestartIntent {
		t.Helper()
		intent, err := store.BeginSessionRestart("session-1", operationID, new(atomic.Bool), true)
		if err != nil {
			t.Fatal(err)
		}
		// The work fails only once the test has bound the intent: Rust's task
		// is slower than its test thread, and Go does not promise that.
		bound := make(chan struct{})
		failed, err := state.startOrJoinLifecycle(ctx, "session-1", lifecycleKindRestart,
			func(ctx context.Context, _ *RuntimeState, _ string, _ LifecycleControl, _ core.SessionAdmission) (daemonLifecycleResult, error) {
				select {
				case <-bound:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
				return nil, errors.New("retained restart failed")
			})
		if err != nil {
			t.Fatal(err)
		}
		if err := state.bindRestartIntent("session-1", intent.OperationID); err != nil {
			t.Fatal(err)
		}
		close(bound)
		waiter := failed.Clone()
		defer waiter.Close()
		if _, err := runtimeStateWaitLifecycleResult(ctx, waiter); err == nil {
			t.Fatal("the failing Restart succeeded")
		}
		state.removeCompletedLifecycle(failed)
		return intent
	}
	intent = failedRestart("restart-failed")
	withOwner(state, func(owner *runtimeStateOwner) struct{} {
		if _, held := owner.lifecycle["session-1"]; !held {
			t.Error("a failed Restart that retains its intent must keep its owner")
		}
		return struct{}{}
	})
	assertRestartIntents(t, []store.SessionRestartIntent{intent})
	if err := state.waitBeforeClose(ctx, "session-1"); err != nil {
		t.Fatal(err)
	}
	assertRestartIntents(t, nil)

	failedRestart("restart-superseded")
	var leftover []store.SessionRestartIntent
	resumed, err := state.startOrJoinLifecycle(ctx, "session-1", lifecycleKindResume,
		func(context.Context, *RuntimeState, string, LifecycleControl, core.SessionAdmission) (daemonLifecycleResult, error) {
			loaded, err := store.LoadSessionRestarts()
			leftover = loaded
			return daemonLifecycleResultDone{}, err
		})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := runtimeStateWaitLifecycleResult(ctx, resumed); err != nil {
		t.Fatal(err)
	}
	if len(leftover) != 0 {
		t.Fatalf("a later Resume found the superseded intent: %v", leftover)
	}
}

// assertRestartIntents checks the durable Restart intents against want.
func assertRestartIntents(t *testing.T, want []store.SessionRestartIntent) {
	t.Helper()
	got, err := store.LoadSessionRestarts()
	if err != nil {
		t.Fatal(err)
	}
	if len(got) == 0 && len(want) == 0 {
		return
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("durable Restart intents = %+v, want %+v", got, want)
	}
}

// Hard-won: #1326: a persisted automatic intent recreated a session after a daemon handoff.
func TestAnUnstartedAutomaticRecreationIsCancelledOnDaemonRecovery(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	session := runtimeTestSession("session-1", core.DefaultWorkspaceID, core.SessionStateRunning)
	if err := store.SaveSession(&session); err != nil {
		t.Fatal(err)
	}
	if _, err := store.BeginSessionRestart("session-1", "legacy-automatic", new(atomic.Bool), true); err != nil {
		t.Fatal(err)
	}
	database, err := sql.Open("sqlite", "file:"+store.DatabasePath()+"?mode=rw")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := database.Exec("UPDATE session_restart_intents SET automatic=1 WHERE session_id='session-1'"); err != nil {
		t.Fatal(err)
	}
	if err := database.Close(); err != nil {
		t.Fatal(err)
	}
	state := testRuntimeState(t)
	intents, err := store.LoadSessionRestarts()
	if err != nil {
		t.Fatal(err)
	}
	owned, err := state.recoverRestarts(t.Context(), intents)
	if err != nil {
		t.Fatal(err)
	}
	if len(owned) != 0 {
		t.Fatalf("recovery took ownership of %v", owned)
	}
	assertRestartIntents(t, nil)
	saved, err := store.LoadSessionRecord("session-1")
	if err != nil {
		t.Fatal(err)
	}
	if saved == nil || !reflect.DeepEqual(*saved, session) {
		t.Fatalf("saved session = %+v, want %+v", saved, session)
	}
}
