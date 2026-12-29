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

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/server"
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

// closeTestDone is the work of a Suspend whose admission is under test.
func closeTestDone(context.Context, *RuntimeState, string, LifecycleControl, core.SessionAdmission) (daemonLifecycleResult, error) {
	return daemonLifecycleResultDone{}, nil
}

// closeTestEnteredWaiter is closeTestWaiter with a channel that closes once the
// operation owns its session. A cancel sent before that ends the wait for
// admission, and the work never runs.
func closeTestEnteredWaiter(release <-chan struct{}) (<-chan struct{}, func(context.Context, *RuntimeState, string, LifecycleControl, core.SessionAdmission) (daemonLifecycleResult, error)) {
	entered := make(chan struct{})
	work := closeTestWaiter(release)
	return entered, func(ctx context.Context, state *RuntimeState, id string, control LifecycleControl, admission core.SessionAdmission) (daemonLifecycleResult, error) {
		close(entered)
		return work(ctx, state, id, control, admission)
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

// Hard-won: #1310: the 2s bound raced the cold-store schema migrations a
// cancelled create's settlement pays on its result path; open the store first.
func TestCloseWaitsForCancelledOrCommittedProvisioningToReleaseOwnership(t *testing.T) {
	isolateTestStore(t)
	// failUnfinishedProvisioning settles a cancelled create through
	// ControllerLoad; on a cold store that open runs the schema migrations,
	// which take seconds on a loaded host and were charged to the close wait
	// below. A daemon opens its store at startup, so open it here before the
	// timed section.
	if _, err := controller.ControllerLoad(); err != nil {
		t.Fatal(err)
	}
	for _, committed := range []bool{false, true} {
		state := testRuntimeState(t)
		control := NewLifecycleControl()
		release := make(chan struct{})
		ctx, cancel := context.WithTimeout(t.Context(), closeTestTimeout)
		begun, work := closeTestEnteredWaiter(release)
		if _, err := state.startOrJoinLifecycleControlled(ctx, "close-race", lifecycleKindCreate, nil, nil, &control, work); err != nil {
			t.Fatal(err)
		}
		// Cancelled before it enters the session gate, the create owns
		// nothing and ends at once, and the close rightly does not wait.
		closeTestReceive(t, begun, "the create to own the session")
		withOwner(state, func(owner *runtimeStateOwner) struct{} {
			owner.lifecycle["close-race"].origin = core.LifecycleOriginAutomatic
			return struct{}{}
		})
		if committed && !control.GrantCommit() {
			t.Fatal("the commit was refused")
		}
		waiter := make(chan error, 1)
		go func() {
			_, err := state.runLifecycle(ctx, "close-race", lifecycleKindSuspend, closeTestDone)
			waiter <- err
		}()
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
		if got, found := state.SessionState("close-race"); found {
			t.Fatalf("session state = %v, want none", got)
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
	go func() {
		_, err := state.runLifecycle(ctx, "session-1", lifecycleKindSuspend, closeTestDone)
		closing <- err
	}()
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
	if _, err := state.runLifecycle(ctx, "session-1", lifecycleKindSuspend, closeTestDone); err != nil {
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

func TestRestartIntentChecksCancellationAndRecordsItsSealedCheckpoint(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	const sealed = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	session := runtimeTestSession("session-1", core.DefaultWorkspaceID, core.SessionStateRunning)
	if err := store.SaveSession(&session); err != nil {
		t.Fatal(err)
	}
	state := testRuntimeState(t)
	insertTestSession(state, session)
	ctx, cancel := context.WithTimeout(t.Context(), closeTestTimeout)
	defer cancel()

	alreadyCancelled := new(atomic.Bool)
	alreadyCancelled.Store(true)
	if _, err := store.BeginSessionRestart("session-1", "restart-cancelled", alreadyCancelled, true); err == nil {
		t.Fatal("a cancelled Restart was admitted")
	}
	assertRestartIntents(t, nil)

	control := NewLifecycleControl()
	release := make(chan struct{})
	entered, work := closeTestEnteredWaiter(release)
	operation, err := state.startOrJoinLifecycleControlled(ctx, "session-1", lifecycleKindRestart, nil, nil, &control, work)
	if err != nil {
		t.Fatal(err)
	}
	closeTestReceive(t, entered, "the Restart to own the session")
	cancelled := control.Cancelled
	intent, err := store.BeginSessionRestart("session-1", "restart-accepted", cancelled, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := state.bindRestartIntent("session-1", intent.OperationID); err != nil {
		t.Fatal(err)
	}
	if intent.CheckpointStarted {
		t.Fatal("a new intent has a checkpoint started")
	}
	if err := store.MarkSessionRestartCheckpointStarted("session-1", "restart-accepted"); err != nil {
		t.Fatal(err)
	}
	if err := store.RecordSessionRestartCheckpoint("session-1", "restart-accepted", sealed); err != nil {
		t.Fatal(err)
	}

	durable, err := store.LoadState()
	if err != nil {
		t.Fatal(err)
	}
	closing, found := durable.Sessions.Get("session-1")
	if !found {
		t.Fatal("the saved session is gone")
	}
	closing.State = core.SessionStateClosing
	closing.Checkpoint = &core.CheckpointMetadata{
		ArchivePath:   "/isolated/checkpoint.hel.zip",
		Sha256:        sealed,
		CreatedAt:     "now",
		EventFrontier: 1,
	}
	if err := store.SaveCheckpointedSession(&closing); err != nil {
		t.Fatal(err)
	}
	if err := store.AdvanceSessionRestart("session-1", "restart-accepted", store.SessionRestartPhaseRestoringInPlace); err != nil {
		t.Fatal(err)
	}
	saved, err := store.LoadSessionRestarts()
	if err != nil {
		t.Fatal(err)
	}
	if len(saved) != 1 || !saved[0].CheckpointStarted || saved[0].Phase != store.SessionRestartPhaseRestoringInPlace ||
		saved[0].CheckpointSHA256 == nil || *saved[0].CheckpointSHA256 != sealed {
		t.Fatalf("saved intents = %+v", saved)
	}
	if _, err := store.PublishGeneration("session-1", 1, 0, "cancel-test", store.MirrorManifestSHA256([]byte("{}")), true); err != nil {
		t.Fatal(err)
	}
	if err := store.RecordSuspendGeneration("session-1", 1, false); err != nil {
		t.Fatal(err)
	}
	if err := store.FinishSessionRestart("session-1", "superseded"); err != nil {
		t.Fatal(err)
	}
	if generation, err := store.LoadSuspendGeneration("session-1"); err != nil || generation == nil {
		t.Fatalf("a superseded finish dropped the suspend generation: %v, %v", generation, err)
	}
	if err := state.CancelLifecycleWithIntent(ctx, "session-1"); err != nil {
		t.Fatal(err)
	}
	if !cancelled.Load() {
		t.Fatal("the cancel did not reach the Restart")
	}
	phases, err := store.LoadSessionRestarts()
	if err != nil {
		t.Fatal(err)
	}
	if len(phases) == 0 || phases[0].Phase != store.SessionRestartPhaseCancelRequested {
		t.Fatalf("intents after the cancel = %+v", phases)
	}
	_, refused := store.SetSessionContainerSettings("session-1", store.ValidatedContainerSettings{}, "while cancelling")
	if refused == nil {
		t.Fatal("container settings were accepted while a Restart was cancelling")
	}
	if _, isRefusal := core.RefusalOf(refused); !isRefusal {
		t.Fatalf("the settings refusal is not a refusal: %v", refused)
	}
	close(release)
	if _, err := runtimeStateWaitLifecycleResult(ctx, operation); err != nil {
		t.Fatal(err)
	}
	assertRestartIntents(t, nil)
	if generation, err := store.LoadSuspendGeneration("session-1"); err != nil || generation != nil {
		t.Fatalf("the cancelled Restart kept its suspend generation: %v, %v", generation, err)
	}

	second := runtimeTestSession("session-2", core.DefaultWorkspaceID, core.SessionStateRunning)
	if err := store.SaveSession(&second); err != nil {
		t.Fatal(err)
	}
	insertTestSession(state, second)
	secondControl := NewLifecycleControl()
	secondRelease := make(chan struct{})
	secondEntered, secondWork := closeTestEnteredWaiter(secondRelease)
	if _, err := state.startOrJoinLifecycleControlled(ctx, "session-2", lifecycleKindRestart, nil, nil, &secondControl, secondWork); err != nil {
		t.Fatal(err)
	}
	closeTestReceive(t, secondEntered, "the second Restart to own the session")
	if _, err := store.BeginSessionRestart("session-2", "restart-preempted", secondControl.Cancelled, true); err != nil {
		t.Fatal(err)
	}
	withOwner(state, func(owner *runtimeStateOwner) struct{} {
		owner.lifecycle["session-2"].origin = core.LifecycleOriginAutomatic
		return struct{}{}
	})
	if err := state.bindRestartIntent("session-2", "restart-preempted"); err != nil {
		t.Fatal(err)
	}
	waiting := make(chan error, 1)
	go func() {
		_, err := state.runLifecycle(ctx, "session-2", lifecycleKindSuspend, closeTestDone)
		waiting <- err
	}()
	deadline := time.Now().Add(2 * time.Second)
	for !secondControl.Cancelled.Load() {
		if time.Now().After(deadline) {
			t.Fatal("Suspend requested cancellation before waiting for Restart")
		}
		time.Sleep(time.Millisecond)
	}
	restarts, err := store.LoadSessionRestarts()
	if err != nil {
		t.Fatal(err)
	}
	preempted := false
	for _, pending := range restarts {
		preempted = preempted || pending.SessionID == "session-2"
	}
	if !preempted {
		t.Fatal("the preempted Restart's intent was released before its owner stopped")
	}
	close(secondRelease)
	if err := closeTestReceive(t, waiting, "the close"); err != nil {
		t.Fatal(err)
	}
	assertRestartIntents(t, nil)

	recovering := runtimeTestSession("cancelled-recovery", core.DefaultWorkspaceID, core.SessionStateClosing)
	containerID, err := core.ResourceName(recovering.ID)
	if err != nil {
		t.Fatal(err)
	}
	recovering.Target = core.TargetLocatorLocalPodman{
		ContainerID:      containerID,
		WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{},
	}
	if err := store.SaveSession(&recovering); err != nil {
		t.Fatal(err)
	}
	recovered, err := store.BeginSessionRestart(recovering.ID, "cancel-survives-crash", new(atomic.Bool), true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.PublishGeneration(recovering.ID, 1, 0, "cancel-recovery", store.MirrorManifestSHA256([]byte("{}")), true); err != nil {
		t.Fatal(err)
	}
	if err := store.RecordSuspendGeneration(recovering.ID, 1, false); err != nil {
		t.Fatal(err)
	}
	if err := store.RequestSessionRestartCancel(recovering.ID, recovered.OperationID); err != nil {
		t.Fatal(err)
	}
	intents, err := store.LoadSessionRestarts()
	if err != nil {
		t.Fatal(err)
	}
	owned, err := state.recoverRestarts(ctx, intents)
	if err != nil {
		t.Fatal(err)
	}
	if len(owned) != 0 {
		t.Fatalf("recovery of a cancelled Restart took ownership of %v", owned)
	}
	assertRestartIntents(t, nil)
	if generation, err := store.LoadSuspendGeneration(recovering.ID); err != nil || generation != nil {
		t.Fatalf("recovery kept the suspend generation: %v, %v", generation, err)
	}
	final, err := store.LoadState()
	if err != nil {
		t.Fatal(err)
	}
	record := final.Sessions.GetShared(recovering.ID)
	if record == nil || record.State != core.SessionStateError {
		t.Fatalf("recovered session = %+v, want Error", record)
	}
	if !reflect.DeepEqual(record.Target, recovering.Target) {
		t.Fatalf("recovered target = %+v, want %+v", record.Target, recovering.Target)
	}
}

// Hard-won: #1765: suspend accepted while daemon mailbox work was pending.
func TestCloseRefusesPendingMailBeforePersistingIntent(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	const sessionID = "daemon-pending-mail-refusal"
	record := runtimeTestSession(sessionID, "default", core.SessionStateRunning)
	if err := store.SaveSession(&record); err != nil {
		t.Fatal(err)
	}
	event := core.MailboxEvent{
		Key:         "pending-event",
		Source:      "parent",
		Wake:        true,
		CreatedAtMs: 1,
		Body:        core.MailboxEventBodyParentMessage{Text: "hello"},
	}
	encoded, err := core.SerdeJSON(event)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.EnqueueMailboxEvent(event.Key, sessionID, string(encoded), true, false); err != nil {
		t.Fatal(err)
	}
	state := testRuntimeStateLoadingTheStore(t)
	ctx, cancel := context.WithTimeout(t.Context(), closeTestTimeout)
	defer cancel()
	if _, refused := state.persistSuspensionIntent(ctx, sessionID, nil, nil, true, nil, core.CloseKindSuspend, nil); refused == nil {
		t.Fatal("the intent of a session with undelivered mail is refused")
	}
	if stored, err := store.LoadState(); err != nil {
		t.Fatal(err)
	} else if stored.CloseKinds.ContainsKey(sessionID) {
		t.Fatal("the refused intent was persisted")
	}
	if _, held := state.sessionGate().CloseKind(sessionID); held {
		t.Fatal("the refused intent holds the gate")
	}
	if state.CloseIsRequested(sessionID) {
		t.Fatal("the refused intent is a close request")
	}
	err = state.SuspendSessionWithConsent(ctx, sessionID, core.SuspendConsent{})
	if err == nil || !strings.Contains(errorChainText(err), "session has undelivered mailbox events") {
		t.Fatalf("suspend = %v, want the undelivered-mail refusal", err)
	}
	current, err := store.ReadDurableSessionRecord(sessionID)
	if err != nil {
		t.Fatal(err)
	}
	if current == nil || current.State != core.SessionStateRunning {
		t.Fatalf("the refused suspend moved the session: %+v", current)
	}
	if current.LastError != nil {
		t.Fatalf("the refused suspend stamped last_error %q", *current.LastError)
	}
}

func TestPhoneRestartCancelClosedGate(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	testPhoneRestartCancel(t, true)
}

func TestPhoneRestartCancelDrainingGate(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	testPhoneRestartCancel(t, false)
}

func testPhoneRestartCancel(t *testing.T, closed bool) {
	ctx, cancel := context.WithTimeout(t.Context(), closeTestTimeout)
	defer cancel()
	const id = "session-1"
	session := runtimeTestSession(id, core.DefaultWorkspaceID, core.SessionStateRunning)
	parkedMust(t, store.SaveSession(&session))
	state := testRuntimeState(t)
	insertTestSession(state, session)
	control := NewLifecycleControl()
	release := make(chan struct{})
	entered, work := closeTestEnteredWaiter(release)
	operation, err := state.startOrJoinLifecycleControlled(ctx, id, lifecycleKindRestart, nil, nil, &control, work)
	parkedMust(t, err)
	defer operation.Close()
	defer func() {
		close(release)
		// The closed gate refuses finalization. Wait only for the owner to exit.
		parkedMust(t, operation.Changed(ctx))
	}()
	closeTestReceive(t, entered, "Restart ownership")
	intent, err := store.BeginSessionRestart(id, "restart-accepted", control.Cancelled, true)
	parkedMust(t, err)
	parkedMust(t, state.bindRestartIntent(id, intent.OperationID))
	executor := newDaemonStageReportingExecutor(core.ProcessExecutor{}, state, id)
	if !executor.HoldsUpgradeAdmission() {
		t.Fatal("missing Restart grant")
	}
	stale := executor
	changed := "different operation"
	stale.operationID = &changed
	if stale.HoldsUpgradeAdmission() {
		t.Fatal("stale operation saw Restart grant")
	}
	parkedMust(t, executor.BeginResumableWork())
	if executor.HoldsUpgradeAdmission() {
		t.Fatal("Restart still holds grant after yield")
	}
	gate := core.UpgradeGate()
	gate.BeginDraining()
	reply, answer := async.NewOneshot[server.ActionOutcome]()
	if closed {
		if !gate.TryClose() {
			t.Fatalf("Restart still holds admission: %+v", gate.Blockers())
		}
		state.cancelPhoneAction(ctx, id, reply, nil, nil)
		outcome, err := answer.Recv(ctx)
		parkedMust(t, err)
		if _, ok := outcome.(server.ActionOutcomeRefused); !ok {
			t.Errorf("expected refusal, got %+v", outcome)
		}
		if control.Cancelled.Load() {
			t.Error("refused phone cancellation cancelled the executing Restart")
		}
		assertRestartIntents(t, []store.SessionRestartIntent{intent})
		return
	}

	// Keep the durable cancellation pending until handoff has tried to close.
	db, err := sql.Open("sqlite", "file:"+store.DatabasePath()+"?mode=rw")
	parkedMust(t, err)
	defer db.Close()
	tx, err := db.BeginTx(ctx, nil)
	parkedMust(t, err)
	defer tx.Rollback()
	_, err = tx.ExecContext(ctx, "UPDATE session_restart_intents SET phase=phase WHERE session_id=?", id)
	parkedMust(t, err)
	state.cancelPhoneAction(ctx, id, reply, nil, nil)
	if gate.TryClose() {
		t.Error("handoff closed while the cancellation write was blocked")
	}
	parkedMust(t, tx.Rollback())
	outcome, err := answer.Recv(ctx)
	parkedMust(t, err)
	if !reflect.DeepEqual(outcome, server.AcceptedOutcome()) || !control.Cancelled.Load() {
		t.Fatalf("reply = %+v, cancelled = %v", outcome, control.Cancelled.Load())
	}
	pollDaemonTest(t, closeTestTimeout, "handoff after the cancellation reply", gate.TryClose)
	saved, err := store.LoadSessionRestarts()
	parkedMust(t, err)
	if len(saved) != 1 || saved[0].OperationID != intent.OperationID || saved[0].Phase != store.SessionRestartPhaseCancelRequested {
		t.Fatalf("intents at handoff = %+v", saved)
	}
}

// Suspend must leave the session Running until Move recovery settles its boot.
func TestSuspendLeavesPendingParkedMoveToRecovery(t *testing.T) {
	if !fencedIsolatedOnEachPlacement(t) {
		return
	}
	installFencedWriter(t)
	move := newPendingParkedMove(t)
	state := moveTestRuntime(t, move.loaded, move.manager)
	id := move.source.ID
	before := pendingBoot(t, id)
	err := state.SuspendSessionWithConsent(t.Context(), id, core.SuspendConsent{Interrupt: true, HistoryOnly: true})
	_, refused := core.RefusalOf(err)
	_, pending, checkErr := unsettledMove(id, move.operation.OperationID)
	fencedMustNoError(t, "check Move recovery", checkErr)
	after, checkErr := store.LoadWorkerRestart(id)
	fencedMustNoError(t, "read boot after Suspend", checkErr)
	if !refused || !pending || !reflect.DeepEqual(before, after) {
		t.Fatalf("Suspend returned %v, recovery pending = %v, boot before %+v, after %+v", err, pending, before, after)
	}
}

func pendingParkedMoveChild(t *testing.T, parentState core.SessionState) (*RuntimeState, *pendingParkedMove, core.SessionRecord, core.SessionRecord) {
	t.Helper()
	move := newPendingParkedMove(t)
	id := move.source.ID
	parent := runtimeTestSession("0123456789abcdef0123456789abcdef", move.source.WorkspaceID, core.SessionStateRunning)
	fencedMustNoError(t, "save parent", store.SaveSession(&parent))
	child := *move.loaded.State.Sessions.GetShared(id)
	if child.ProjectDirectory != nil {
		gitInitWithOrigin(t, *child.ProjectDirectory, "https://github.com/example/project.git")
		cmd := core.NewCommandSpec("git", []string{"-C", *child.ProjectDirectory, "-c", "user.name=Test", "-c", "user.email=test@example.org", "commit", "--allow-empty", "-m", "initial"})
		output, err := core.ProcessExecutor{}.Execute(&cmd)
		fencedMustNoError(t, "commit initial tree", err)
		if output.Status != 0 {
			t.Fatal(output.Stderr)
		}
	}
	relation := runtimeTestSubagent(id, parent.ID)
	fencedMustNoError(t, "save child", store.SaveSubagentSession(&child, &relation))
	if parentState == core.SessionStateClosing {
		parent.State = parentState
		fencedMustNoError(t, "accept parent suspension", store.SaveLifecycleSession(&parent))
	}
	var err error
	move.loaded.State, err = store.LoadState()
	fencedMustNoError(t, "load child", err)
	return moveTestRuntime(t, move.loaded, move.manager), move, parent, child
}

func TestChildCloseLeavesPendingParkedMoveToRecovery(t *testing.T) {
	if !fencedIsolatedOnEachPlacement(t) {
		return
	}
	installFencedWriter(t)
	state, move, parent, child := pendingParkedMoveChild(t, core.SessionStateRunning)
	id := child.ID
	before := pendingBoot(t, id)
	// A cascade must refuse before the parent enters Closing.
	err := state.SuspendSessionWithConsent(t.Context(), parent.ID, core.SuspendConsent{Interrupt: true, HistoryOnly: true})
	if refusal, ok := core.RefusalOf(err); !ok || !strings.Contains(refusal.Message(), id) {
		t.Fatalf("parent Suspend returned %v, want refusal naming the child's pending Move", err)
	}
	currentParent, checkErr := store.ReadDurableSessionRecord(parent.ID)
	fencedMustNoError(t, "read parent after Suspend", checkErr)
	if currentParent == nil || currentParent.State != parent.State {
		t.Fatalf("parent changed during refused Suspend: %+v", currentParent)
	}

	err = state.CloseSubagentRequest(t.Context(), id, parent.ID, "close-child")
	_, refused := core.RefusalOf(err)
	_, pending, checkErr := unsettledMove(id, move.operation.OperationID)
	fencedMustNoError(t, "check Move recovery", checkErr)
	after, checkErr := store.LoadWorkerRestart(id)
	fencedMustNoError(t, "read boot after child close", checkErr)
	loaded, checkErr := store.LoadState()
	fencedMustNoError(t, "read child after close", checkErr)
	if current := loaded.Sessions.GetShared(id); !refused || !pending || !reflect.DeepEqual(before, after) || current == nil || current.State != child.State {
		t.Fatalf("child close returned %v, recovery pending = %v, boot before %+v, after %+v, child %+v", err, pending, before, after, current)
	}
}

func TestParentSuspendRecoveryLeavesPendingParkedMoveToRecovery(t *testing.T) {
	if !fencedIsolatedOnEachPlacement(t) {
		return
	}
	installFencedWriter(t)
	state, move, parent, child := pendingParkedMoveChild(t, core.SessionStateClosing)
	before := pendingBoot(t, child.ID)
	_, err := state.recoverSuspension(t.Context(), parent.ID, nil)
	fencedMustNoError(t, "finish parent Suspend recovery", err)
	current, err := store.ReadDurableSessionRecord(parent.ID)
	fencedMustNoError(t, "read recovered parent", err)
	if current == nil || current.State != core.SessionStateStopped {
		t.Fatalf("expected stopped parent, got %+v", current)
	}
	operation, pending, err := unsettledMove(child.ID, move.operation.OperationID)
	fencedMustNoError(t, "check child Move", err)
	if after := pendingBoot(t, child.ID); !pending || operation.Phase != move.operation.Phase || !reflect.DeepEqual(before, after) {
		t.Fatalf("child Move pending = %v, phase = %v, boot before %+v, after %+v", pending, operation.Phase, before, after)
	}
}

func TestClaimedParkedMoveDestinationStarting(t *testing.T) {
	for _, action := range []string{"restart", "suspend", "close-child", "move"} {
		states := []string{"pending"}
		if action != "restart" {
			states = append(states, "retired")
		}
		for _, stage := range states {
			t.Run(action+"/"+stage, func(t *testing.T) {
				if !fencedIsolatedOnEachPlacement(t) {
					return
				}
				installFencedWriter(t)
				var state *RuntimeState
				var move *pendingParkedMove
				var parent core.SessionRecord
				if action == "close-child" {
					state, move, parent, _ = pendingParkedMoveChild(t, core.SessionStateRunning)
				} else {
					move = pendingParkedMoveWithTurn(t, action == "restart")
					state = moveTestRuntime(t, move.loaded, move.manager)
				}
				ctx, id := t.Context(), move.source.ID
				bootID := move.replaceWake(t, stage == "retired")
				before := fencedMustLoadMove(t)
				boot, err := store.LoadWorkerRestart(id)
				fencedMustNoError(t, "read boot", err)
				want := "destination worker is still starting"
				switch action {
				case "restart":
					want = "another worker restart is already in progress"
					handle, checkErr := move.manager.WaitForSession(ctx, id, closeTestTimeout)
					fencedMustNoError(t, "find running turn", checkErr)
					fencedMustNoError(t, "sync active prompt", handle.SyncNow(ctx))
					prompt := handle.CurrentView().Snapshot.Operational.Get().ActivePrompt
					if prompt == nil {
						t.Fatal("no running prompt")
					}
					err = state.RestartSession(ctx, id, true)
					intents, checkErr := store.LoadSessionRestarts()
					fencedMustNoError(t, "read Restart intents", checkErr)
					fencedMustNoError(t, "sync turn", handle.SyncNow(ctx))
					if len(intents) != 0 || !reflect.DeepEqual(prompt, handle.CurrentView().Snapshot.Operational.Get().ActivePrompt) {
						t.Errorf("Restart interrupted prompt or recorded intents %+v", intents)
					}
				case "suspend":
					err = state.SuspendSessionWithConsent(ctx, id, core.SuspendConsent{Interrupt: true, HistoryOnly: true})
				case "close-child":
					err = state.CloseSubagentRequest(ctx, id, parent.ID, "close-child")
				case "move":
					_, err = state.PrepareMoveSession(ctx, core.MoveSelection{SessionID: id, ProfileID: &move.source.LastProfile})
				}
				if refusal, ok := core.RefusalOf(err); !ok || !strings.Contains(refusal.Message(), want) || strings.Contains(refusal.Message(), "move --cancel") {
					t.Errorf("want refusal containing %q, got %v", want, err)
				}
				current, err := store.ReadDurableSessionRecord(id)
				fencedMustNoError(t, "read destination", err)
				closeRequested, err := store.MoveHasCloseRequest(id, before.OperationID)
				fencedMustNoError(t, "read close request", err)
				after, err := store.LoadWorkerRestart(id)
				fencedMustNoError(t, "read replacement", err)
				phase, err := store.WorkerRestartPhaseOf(id)
				fencedMustNoError(t, "read replacement phase", err)
				if stage == "pending" && (phase == nil || *phase != store.WorkerRestartPhaseAwaitingReadiness) {
					t.Fatal("replacement no longer awaiting readiness")
				}
				if current == nil || current.State != core.SessionStateRunning || closeRequested || !reflect.DeepEqual(before, fencedMustLoadMove(t)) || !reflect.DeepEqual(boot, after) {
					t.Fatalf("destination displaced: session %+v, close requested %t, boot %+v", current, closeRequested, after)
				}
				move.observeApplied(t, bootID)
			})
		}
	}
}
