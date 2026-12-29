// Port of the park and unpark tests of mj-daemon/src/daemon/tests.rs
// (lines 4981-5382; dmn-t): `park_declines_active_startup_and_worker_replacement_without_cancelling_them`,
// `failed_housekeeping_park_releases_memory_before_notice_delivery` and
// `a_stalled_unpark_stream_releases_admission_and_can_retry`. The last one runs
// with a paused clock in Rust, so it runs in a `testing/synctest` bubble here.

package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/review"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// parkTestTimeout bounds every wait of these tests, so a lifecycle that never
// answers fails the test instead of hanging it.
const parkTestTimeout = 60 * time.Second

const (
	parkTestParent = "0123456789abcdef0123456789abcdef"
	parkTestChild  = "55555555555555555555555555555555"
)

// parkTestWait receives from signal, or fails the test after the bound.
func parkTestWait(t *testing.T, signal <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-signal:
	case <-time.After(parkTestTimeout):
		t.Fatalf("timed out waiting for %s", what)
	}
}

// parkOutcomeOf is `state.park_subagent(child.into()).await.unwrap()`.
func parkOutcomeOf(t *testing.T, ctx context.Context, state *RuntimeState) controller.ParkOutcome {
	t.Helper()
	outcome, err := state.ParkSubagent(ctx, parkTestChild, 0)
	if err != nil {
		t.Fatalf("park the child: %v", err)
	}
	return outcome
}

// activeLifecycleKind is `state.owner().lifecycle.get(child).map(|active| active.kind)`.
func activeLifecycleKind(state *RuntimeState, sessionID string) (lifecycleKind, bool) {
	type entry struct {
		kind lifecycleKind
		ok   bool
	}
	found := withOwner(state, func(owner *runtimeStateOwner) entry {
		active, ok := owner.lifecycle[sessionID]
		if !ok {
			return entry{}
		}
		return entry{kind: active.kind, ok: true}
	})
	return found.kind, found.ok
}

// Hard-won: #1738: parking interrupted a replacement and failed against its absent socket.
func TestParkDeclinesActiveStartupAndWorkerReplacementWithoutCancellingThem(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !inIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*parkTestTimeout)
	defer cancel()
	workspace, err := store.CreateWorkspace("Park admission")
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	parent := runtimeTestSession(parkTestParent, workspace.ID, core.SessionStateRunning)
	if err := store.SaveSession(&parent); err != nil {
		t.Fatal(err)
	}
	parkedChild(t, root, parkTestChild, parkTestParent, workspace.ID)
	state, recovery, upgrades := testRuntimeStateLoadingTheStoreWithLiveRecovery(t)
	child := parkTestChild

	started := make(chan struct{})
	finish := make(chan struct{})
	startup, err := state.startOrJoinLifecycle(ctx, child, lifecycleKindUnpark,
		func(ctx context.Context, _ *RuntimeState, _ string, _ LifecycleControl, _ core.SessionAdmission) (daemonLifecycleResult, error) {
			close(started)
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
	parkTestWait(t, started, "the startup to begin")
	if outcome := parkOutcomeOf(t, ctx, state); outcome != controller.ParkOutcomeBusy {
		t.Fatalf("park during startup = %v, want Busy", outcome)
	}
	if kind, ok := activeLifecycleKind(state, child); !ok || kind != lifecycleKindUnpark {
		t.Fatalf("the startup was cancelled or replaced by a park: %v, %v", kind, ok)
	}
	close(finish)
	if _, err := runtimeStateWaitLifecycleResult(ctx, startup); err != nil {
		t.Fatalf("the startup did not finish: %v", err)
	}
	replacement, refusal := state.sessionGate().TryStart(child, core.BackgroundWorkWorkerReplacement)
	if refusal != nil {
		t.Fatalf("a worker replacement was refused: %+v", refusal)
	}
	if outcome := parkOutcomeOf(t, ctx, state); outcome != controller.ParkOutcomeBusy {
		t.Fatalf("park during a replacement = %v, want Busy", outcome)
	}
	if replacement.Cancellation().Load() {
		t.Fatal("the park cancelled the worker replacement")
	}
	if kind, ok := activeLifecycleKind(state, child); ok && kind == lifecycleKindPark {
		t.Fatal("a park was admitted beside a worker replacement")
	}
	replacement.Release()
	slot := state.sessionGate().ProjectMemorySyncSlot(child)
	turnSync, turnContext, ok := slot.StartTurn()
	if !ok {
		t.Fatal("the memory sync slot was not free")
	}
	if outcome := parkOutcomeOf(t, ctx, state); outcome != controller.ParkOutcomeBusy {
		t.Fatalf("park during a memory sync = %v, want Busy", outcome)
	}
	if turnContext.Err() != nil {
		t.Fatal("the park cancelled the memory sync")
	}
	turnSync.Release()

	parkStarted := make(chan struct{})
	releasePark := make(chan struct{})
	parked := make(chan error, 1)
	go func() {
		_, err := state.runHousekeepingPark(ctx, child,
			func(ctx context.Context, _ *RuntimeState, _ string, _ LifecycleControl, _ core.SessionAdmission) (daemonLifecycleResult, error) {
				close(parkStarted)
				select {
				case <-releasePark:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
				return daemonLifecycleResultPark{value: controller.ParkOutcomeBusy}, nil
			})
		parked <- err
	}()
	parkTestWait(t, parkStarted, "the housekeeping park to begin")
	if _, _, free := slot.StartTurn(); free {
		t.Fatal("a running park does not hold the memory sync slot")
	}
	if attempt, refusal := state.sessionGate().TryStart(child, core.BackgroundWorkWorkerReplacement); refusal == nil {
		attempt.Release()
		t.Fatal("a worker replacement was admitted beside a running park")
	}
	close(releasePark)
	select {
	case err := <-parked:
		if err != nil {
			t.Fatalf("the housekeeping park failed: %v", err)
		}
	case <-time.After(parkTestTimeout):
		t.Fatal("the housekeeping park did not end")
	}
	syncAfterPark, _, ok := slot.StartTurn()
	if !ok {
		t.Fatal("park releases memory at completion")
	}
	syncAfterPark.Release()

	// A startup-failure stop uses ordinary Park admission and retains the
	// pre-existing preemption behavior.
	replacement, refusal = state.sessionGate().TryStart(child, core.BackgroundWorkWorkerReplacement)
	if refusal != nil {
		t.Fatalf("a worker replacement was refused: %+v", refusal)
	}
	cancelled := replacement.Cancellation()
	failureStop := make(chan error, 1)
	go func() {
		_, err := state.runLifecycle(ctx, child, lifecycleKindPark,
			func(context.Context, *RuntimeState, string, LifecycleControl, core.SessionAdmission) (daemonLifecycleResult, error) {
				return daemonLifecycleResultPark{value: controller.ParkOutcomeBusy}, nil
			})
		failureStop <- err
	}()
	waitCtx, stopWaiting := context.WithTimeout(ctx, 5*time.Second)
	if err := core.WaitUntilCancelled(waitCtx, cancelled); err != nil {
		stopWaiting()
		t.Fatalf("ordinary Park admission must preempt the replacement: %v", err)
	}
	stopWaiting()
	replacement.Release()
	select {
	case err := <-failureStop:
		if err != nil {
			t.Fatalf("the failure stop failed: %v", err)
		}
	case <-time.After(parkTestTimeout):
		t.Fatal("the failure stop did not end")
	}

	// A failed Restart's retained owner must survive every declined park.
	intent, err := store.BeginSessionRestart(child, "restart-retained", new(atomic.Bool), true)
	if err != nil {
		t.Fatal(err)
	}
	restartStarted := make(chan struct{})
	failRestart := make(chan struct{})
	failed, err := state.startOrJoinLifecycle(ctx, child, lifecycleKindRestart,
		func(ctx context.Context, _ *RuntimeState, _ string, _ LifecycleControl, _ core.SessionAdmission) (daemonLifecycleResult, error) {
			close(restartStarted)
			select {
			case <-failRestart:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			return nil, errors.New("retained restart failed")
		})
	if err != nil {
		t.Fatal(err)
	}
	parkTestWait(t, restartStarted, "the restart to begin")
	if err := state.bindRestartIntent(child, intent.OperationID); err != nil {
		t.Fatal(err)
	}
	close(failRestart)
	if _, err := runtimeStateWaitLifecycleResult(ctx, failed.Clone()); err == nil {
		t.Fatal("the restart succeeded")
	}
	state.removeCompletedLifecycle(failed)
	assertRestartRetained := func() {
		t.Helper()
		type retained struct {
			kind   lifecycleKind
			intent *string
			ok     bool
		}
		entry := withOwner(state, func(owner *runtimeStateOwner) retained {
			active, ok := owner.lifecycle[child]
			if !ok {
				return retained{}
			}
			return retained{kind: active.kind, intent: active.restartIntent, ok: true}
		})
		if !entry.ok {
			t.Fatal("failed Restart remains registered")
		}
		if entry.kind != lifecycleKindRestart {
			t.Fatalf("the retained lifecycle is %v, want Restart", entry.kind)
		}
		if entry.intent == nil || *entry.intent != intent.OperationID {
			t.Fatalf("the retained restart intent = %v, want %q", entry.intent, intent.OperationID)
		}
		restarts, err := store.LoadSessionRestarts()
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(restarts, []store.SessionRestartIntent{intent}) {
			t.Fatalf("restart intents = %+v, want %+v", restarts, []store.SessionRestartIntent{intent})
		}
	}
	sync, _, ok := slot.StartTurn()
	if !ok {
		t.Fatal("the memory sync slot was not free")
	}
	if outcome := parkOutcomeOf(t, ctx, state); outcome != controller.ParkOutcomeBusy {
		t.Fatalf("park during a memory sync = %v, want Busy", outcome)
	}
	assertRestartRetained()
	sync.Release()
	replacement, refusal = state.sessionGate().TryStart(child, core.BackgroundWorkWorkerReplacement)
	if refusal != nil {
		t.Fatalf("a worker replacement was refused: %+v", refusal)
	}
	if outcome := parkOutcomeOf(t, ctx, state); outcome != controller.ParkOutcomeBusy {
		t.Fatalf("park during a replacement = %v, want Busy", outcome)
	}
	assertRestartRetained()
	replacement.Release()
	core.UpgradeGate().BeginDraining()
	if outcome := parkOutcomeOf(t, ctx, state); outcome != controller.ParkOutcomeBusy {
		t.Fatalf("park during a drain = %v, want Busy", outcome)
	}
	withOwner(state, func(owner *runtimeStateOwner) struct{} {
		if active, ok := owner.lifecycle[child]; ok && active.kind == lifecycleKindPark && active.isRunning() {
			t.Error("a declined park is running")
		}
		return struct{}{}
	})
	syncDuringDrain, _, ok := slot.StartTurn()
	if !ok {
		t.Fatal("a declined park leaves memory available")
	}
	syncDuringDrain.Release()
	assertRestartRetained()
	core.UpgradeGate().ExpireDrainForTest()
	if _, err := state.runLifecycle(ctx, child, lifecycleKindSuspend, closeTestDone); err != nil {
		t.Fatalf("the Suspend after the declined parks failed: %v", err)
	}
	restarts, err := store.LoadSessionRestarts()
	if err != nil {
		t.Fatal(err)
	}
	if len(restarts) != 0 {
		t.Fatalf("restart intents left behind: %+v", restarts)
	}
	recovery.Close()
	if err := upgrades.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestFailedHousekeepingParkReleasesMemoryBeforeNoticeDelivery(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*parkTestTimeout)
	defer cancel()
	session := runtimeTestSession("session-1", core.DefaultWorkspaceID, core.SessionStateRunning)
	if err := store.SaveSession(&session); err != nil {
		t.Fatal(err)
	}
	state, manager, upgrades := storeRuntimeWithManager(t, "session-1")
	recovery := manager.control.SessionGate
	slot := state.sessionGate().ProjectMemorySyncSlot("session-1")
	_, err := state.runHousekeepingPark(ctx, "session-1",
		func(context.Context, *RuntimeState, string, LifecycleControl, core.SessionAdmission) (daemonLifecycleResult, error) {
			return nil, errors.New("park failed")
		})
	if err == nil {
		t.Fatal("a failed park reported success")
	}
	submission := manager.nextSubmit()
	if submission.sessionID != "session-1" {
		t.Fatalf("the notice went to %q, want session-1", submission.sessionID)
	}
	held, _, ok := slot.StartTurn()
	if !ok {
		t.Fatal("a pending failure notice must not hold memory")
	}
	held.Release()
	submission.reply.Send(sessionruntime.ClientSubmitReply{Ordinal: 1})
	recovery.Close()
	if err := upgrades.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
}

// bubbleStoreRuntime is `test_runtime_state_loading_the_store_with_live_recovery`
// for a test that runs in a `testing/synctest` bubble (see bubbleRuntimeState):
// the runtime over the real store, with the recovery gate and the worker
// upgrade coordinator it was built with.
func bubbleStoreRuntime(t *testing.T) (*RuntimeState, *core.RecoveryGate, *WorkerUpgradeCoordinator) {
	t.Helper()
	loaded, err := controller.ControllerLoad()
	if err != nil {
		t.Fatalf("load the controller: %v", err)
	}
	return bubbleRuntimeStateLoading(t, loaded, controller.ControllerLoad)
}

// Hard-won: #1571: removing the transfer deadline left an unattended wake unable to end when its stream stopped.
func TestAStalledUnparkStreamReleasesAdmissionAndCanRetry(t *testing.T) {
	skipLocalBareOnWindows(t)
	stalledUnparkReleasesAdmission(t, false)
}

// Local EOF is not the end of a streaming command: the target can hang while
// it still extracts or publishes what was sent.
// Hard-won: #1840: an Unpark whose command hung after its input ended held the session's admission with no bound.
func TestAnUnparkThatHangsAfterItsInputEndsReleasesAdmissionAndCanRetry(t *testing.T) {
	skipLocalBareOnWindows(t)
	stalledUnparkReleasesAdmission(t, true)
}

// parkedChildStallRuntime is a runtime with one parked child, for a stall test
// in a bubble.
func parkedChildStallRuntime(t *testing.T) (*RuntimeState, *core.RecoveryGate, *WorkerUpgradeCoordinator) {
	t.Helper()
	// Refresh this isolated process's drain notification inside the bubble.
	// Otherwise the preparation watcher waits on a real-time channel and
	// the clock cannot advance while the digest command drains its pipes.
	core.UpgradeGate().ExpireDrainForTest()
	installIsolatedWriter(t)
	workspace, err := store.CreateWorkspace("Parked child stall")
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	parent := runtimeTestSession(parkTestParent, workspace.ID, core.SessionStateRunning)
	if err := store.SaveSession(&parent); err != nil {
		t.Fatal(err)
	}
	parkedChild(t, root, parkTestChild, parkTestParent, workspace.ID)
	return bubbleStoreRuntime(t)
}

// Preparing the worker runs before the Unpark holds the session, and its
// upload can hang like any other stream.
func TestAnUnparkThatStallsWhilePreparingEnds(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !inIsolatedParkedTest(t) {
		return
	}
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		state, recovery, upgrades := parkedChildStallRuntime(t)
		// Another operation keeps the Unpark in its preparation.
		held, err := state.sessionGate().EnterForeground(ctx, parkTestChild, "test", core.LifecycleOriginPerson, new(atomic.Bool), core.ProcessExecutor{})
		if err != nil {
			t.Fatal(err)
		}
		defer held.Release()
		result, err := state.startOrJoinLifecycle(ctx, parkTestChild, lifecycleKindUnpark,
			func(context.Context, *RuntimeState, string, LifecycleControl, core.SessionAdmission) (daemonLifecycleResult, error) {
				return nil, errors.New("the stalled Unpark was admitted")
			})
		if err != nil {
			t.Fatal(err)
		}
		operationID := withOwner(state, func(owner *runtimeStateOwner) string { return owner.lifecycle[parkTestChild].operationID })
		stream, ok := state.allocateLifecycleStreamID(parkTestChild, operationID)
		if !ok {
			t.Fatal("the stream was not allocated")
		}
		state.recordLifecycleCommandActivity(parkTestChild, operationID, stream, "upload worker", core.CommandActivity{Kind: core.CommandActivityStdinStarted})
		_, err = runtimeStateWaitLifecycleResult(ctx, result)
		if err == nil || !strings.Contains(errorChainText(err), "upload worker made no progress for 10 minutes") {
			t.Fatalf("the stalled preparation ended with %v", err)
		}
		recovery.Close()
		if err := upgrades.Shutdown(ctx); err != nil {
			t.Fatal(err)
		}
	})
}

// stalledUnparkReleasesAdmission stalls an Unpark's stream, after its input
// ended when inputEnds, and checks the stall cancels it, releases its
// admission and lets the child take a new Unpark.
func stalledUnparkReleasesAdmission(t *testing.T, inputEnds bool) {
	t.Helper()
	if !inIsolatedParkedTest(t) {
		return
	}
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		state, recovery, upgrades := parkedChildStallRuntime(t)
		child := parkTestChild

		admitted := make(chan struct{})
		cancelSeen := make(chan struct{})
		finish := make(chan struct{})
		caller, err := state.startOrJoinLifecycle(ctx, child, lifecycleKindUnpark,
			func(ctx context.Context, _ *RuntimeState, _ string, control LifecycleControl, _ core.SessionAdmission) (daemonLifecycleResult, error) {
				close(admitted)
				if err := core.WaitUntilCancelled(ctx, control.Cancelled); err != nil {
					return nil, err
				}
				close(cancelSeen)
				<-finish
				return nil, errors.New("stream cancelled")
			})
		if err != nil {
			t.Fatal(err)
		}
		<-admitted
		caller.Close()
		type running struct {
			operationID string
			result      lifecycleWatch
		}
		held := withOwner(state, func(owner *runtimeStateOwner) running {
			active := owner.lifecycle[child]
			return running{operationID: active.operationID, result: active.result.Clone()}
		})
		operationID, result := held.operationID, held.result
		stream, ok := state.allocateLifecycleStreamID(child, operationID)
		if !ok {
			t.Fatal("the stream was not allocated")
		}
		report := func(activity core.CommandActivity) {
			state.recordLifecycleCommandActivity(child, operationID, stream, "send profile content", activity)
		}
		notCancelled := func(when string) {
			t.Helper()
			select {
			case <-cancelSeen:
				t.Fatalf("the stream was cancelled %s", when)
			default:
			}
		}

		bound := lifecycleStallBound
		sshQueue := core.ProvisionStage{Kind: core.ProvisionStageWaitingForSshConnection}
		report(core.CommandActivity{Kind: core.CommandActivityStageStarted, Stage: sshQueue})
		time.Sleep(bound * 2)
		notCancelled("while it queued for SSH")
		report(core.CommandActivity{Kind: core.CommandActivityStageFinished, Stage: sshQueue})
		report(core.CommandActivity{Kind: core.CommandActivityStdinStarted})
		for range 4 {
			time.Sleep(bound / 2)
			report(core.CommandActivity{Kind: core.CommandActivityStdinBytes, Bytes: 64 * 1024})
		}
		if inputEnds {
			report(core.CommandActivity{Kind: core.CommandActivityStdinFinished})
		}
		time.Sleep(bound - time.Second)
		notCancelled("before the bound")
		select {
		case <-cancelSeen:
		case <-time.After(2 * time.Second):
			t.Fatal("the daemon cancels the stream without a waiter")
		}

		// A cancelled command still owns admission until process cleanup ends.
		gate := state.sessionGate()
		attempt, refusal := gate.TryStart(child, core.BackgroundWorkWorkerReplacement)
		if refusal == nil {
			attempt.Release()
			t.Fatal("the cancelling Unpark still holds admission")
		}
		if !refusal.WorkerOwned {
			t.Fatalf("the refusal is not worker-owned: %+v", refusal)
		}
		report(core.CommandActivity{Kind: core.CommandActivityStdinFinished})
		close(finish)
		_, err = runtimeStateWaitLifecycleResult(ctx, result)
		if err == nil {
			t.Fatal("the stalled Unpark succeeded")
		}
		if !strings.Contains(errorChainText(err), "send profile content made no progress for 10 minutes") {
			t.Fatalf("%s", errorChainText(err))
		}
		if sessionState, found := state.SessionState(child); !found || sessionState != core.SessionStateParked {
			t.Fatalf("the child's state = %v, %v, want Parked", sessionState, found)
		}
		restart, err := store.LoadWorkerRestart(child)
		if err != nil {
			t.Fatal(err)
		}
		if restart != nil {
			t.Fatalf("a worker restart intent is left: %+v", restart)
		}
		attempt, refusal = gate.TryStart(child, core.BackgroundWorkWorkerReplacement)
		if refusal != nil {
			t.Fatalf("the stalled Unpark still holds admission: %+v", refusal)
		}
		attempt.Release()

		// With the original caller gone, its retained outcome cannot consume the
		// next wake. The same child can take a new Unpark immediately.
		retry, err := state.startOrJoinLifecycle(ctx, child, lifecycleKindUnpark,
			func(context.Context, *RuntimeState, string, LifecycleControl, core.SessionAdmission) (daemonLifecycleResult, error) {
				return daemonLifecycleResultDone{}, nil
			})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := runtimeStateWaitLifecycleResult(ctx, retry); err != nil {
			t.Fatalf("the retried Unpark failed: %v", err)
		}
		recovery.Close()
		if err := upgrades.Shutdown(ctx); err != nil {
			t.Fatal(err)
		}
	})
}

func TestConcurrentPOSIXWakesJoinOneLifecycle(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !inIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	workspace, err := store.CreateWorkspace("joined parked wake")
	if err != nil {
		t.Fatal(err)
	}
	parent := runtimeTestSession(parkTestParent, workspace.ID, core.SessionStateRunning)
	if err := store.SaveSession(&parent); err != nil {
		t.Fatal(err)
	}
	parkedChild(t, t.TempDir(), parkTestChild, parkTestParent, workspace.ID)
	state := testRuntimeStateLoadingTheStore(t)
	started, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	t.Cleanup(func() { once.Do(func() { close(release) }) })
	var launches atomic.Int32
	watch, err := state.startOrJoinLifecycle(t.Context(), parkTestChild, lifecycleKindUnpark, func(ctx context.Context, _ *RuntimeState, _ string, _ LifecycleControl, _ core.SessionAdmission) (daemonLifecycleResult, error) {
		launches.Add(1)
		close(started)
		select {
		case <-release:
			return daemonLifecycleResultDone{}, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	defer watch.Close()
	cleanupWatch := watch.Clone()
	t.Cleanup(func() {
		defer cleanupWatch.Close()
		once.Do(func() { close(release) })
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if _, err := runtimeStateWaitLifecycleResult(cleanupCtx, cleanupWatch); errors.Is(err, context.DeadlineExceeded) {
			t.Error("blocked wake did not finish")
		}
	})
	parkTestWait(t, started, "the blocked wake")
	firstCtx, cancelFirst := context.WithCancel(t.Context())
	defer cancelFirst()
	first, second := make(chan error, 1), make(chan error, 1)
	go func() { first <- state.UnparkSession(firstCtx, parkTestChild) }()
	go func() { second <- state.UnparkSession(t.Context(), parkTestChild) }()
	select {
	case err := <-second:
		t.Fatalf("second wake returned before release: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	cancelFirst()
	select {
	case err := <-first:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled waiter: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("cancelled waiter did not return")
	}
	once.Do(func() { close(release) })
	select {
	case err := <-second:
		if err != nil {
			t.Fatalf("joined wake: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("joined wake did not finish")
	}
	if _, err := runtimeStateWaitLifecycleResult(t.Context(), watch); err != nil {
		t.Fatal(err)
	}
	if got := launches.Load(); got != 1 {
		t.Fatalf("unpark lifecycle ran %d times", got)
	}
}

func TestWakeAdmissionWaitDoesNotSpendCallbackDeadline(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !inIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	workspace, err := store.CreateWorkspace("wake admission deadline")
	if err != nil {
		t.Fatal(err)
	}
	parent := runtimeTestSession(parkTestParent, workspace.ID, core.SessionStateRunning)
	if err := store.SaveSession(&parent); err != nil {
		t.Fatal(err)
	}
	parkedChild(t, t.TempDir(), parkTestChild, parkTestParent, workspace.ID)
	state := testRuntimeStateLoadingTheStore(t)
	foreground, refusal := state.sessionGate().TryEnterForeground(parkTestChild, "held for test", core.LifecycleOriginPerson)
	if refusal != nil {
		t.Fatalf("foreground = %v", refusal)
	}
	var released sync.Once
	t.Cleanup(func() { released.Do(foreground.Release) })
	watch, err := state.startOrJoinLifecycle(t.Context(), parkTestChild, lifecycleKindUnpark, func(_ context.Context, _ *RuntimeState, _ string, control LifecycleControl, _ core.SessionAdmission) (daemonLifecycleResult, error) {
		executor := control.executor().WithDeadline(500 * time.Millisecond)
		command := core.NewCommandSpec("sh", []string{"-c", "sleep 0.1"}).WithPurpose("wake deadline test")
		_, err := executor.Execute(&command)
		if err != nil {
			return nil, err
		}
		return daemonLifecycleResultDone{}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	defer watch.Close()
	time.Sleep(700 * time.Millisecond)
	released.Do(foreground.Release)
	if _, err := runtimeStateWaitLifecycleResult(t.Context(), watch); err != nil {
		t.Fatalf("wake after admission wait: %v", err)
	}
}

func TestUnparkHandoffAtLaunchAdmissionHasNoFailureNotice(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !inIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	workspace, err := store.CreateWorkspace("unpark handoff")
	if err != nil {
		t.Fatal(err)
	}
	parent := runtimeTestSession(parkTestParent, workspace.ID, core.SessionStateRunning)
	if err := store.SaveSession(&parent); err != nil {
		t.Fatal(err)
	}
	parkedChild(t, t.TempDir(), parkTestChild, parkTestParent, workspace.ID)
	state := testRuntimeStateLoadingTheStore(t)
	logs := &lifecycleLogBuffer{}
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	t.Cleanup(func() { once.Do(func() { close(release) }) })
	work := func(_ context.Context, state *RuntimeState, id string, _ LifecycleControl, _ core.SessionAdmission) (daemonLifecycleResult, error) {
		executor := newDaemonStageReportingExecutor(core.ProcessExecutor{}, state, id)
		if err := executor.BeginResumableWork(); err != nil {
			return nil, err
		}
		close(entered)
		<-release
		if err := executor.EndResumableWork("subagent unpark launch"); err != nil {
			return nil, err
		}
		return daemonLifecycleResultDone{}, nil
	}
	first, err := state.startOrJoinLifecycle(t.Context(), parkTestChild, lifecycleKindUnpark, work)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	parkTestWait(t, entered, "unpark resumable work")
	second, err := state.startOrJoinLifecycle(t.Context(), parkTestChild, lifecycleKindUnpark, work)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	core.UpgradeGate().BeginDraining()
	t.Cleanup(core.UpgradeGate().ExpireDrainForTest)
	once.Do(func() { close(release) })
	waitCtx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if err := core.UpgradeGate().WaitForResumableWaiterForTest(waitCtx); err != nil {
		t.Fatal(err)
	}
	if !core.UpgradeGate().TryClose() {
		t.Fatalf("gate still held: %v", core.UpgradeGate().ActiveLabels())
	}
	for i, watch := range []lifecycleWatch{first, second} {
		_, err := runtimeStateWaitLifecycleResult(waitCtx, watch)
		if !isUpgradeHandoffRefusal(err) {
			t.Fatalf("waiter %d = %v", i, err)
		}
	}
	if state, found, err := store.LoadSessionState(parkTestChild); err != nil || !found || state != core.SessionStateParked {
		t.Fatalf("child state = %v, %v, %v", state, found, err)
	}
	if restart, err := store.LoadWorkerRestart(parkTestChild); err != nil || restart != nil {
		t.Fatalf("worker boot intent = %v, %v", restart, err)
	}
	if notices, err := store.LoadSessionNotices(parkTestChild); err != nil || len(notices) != 0 {
		t.Fatalf("notices = %v, %v", notices, err)
	}
	if text := logs.String(); strings.Contains(text, "level=WARN") || strings.Contains(text, "level=ERROR") {
		t.Fatalf("handoff produced failure log: %s", text)
	}
}

func TestUnparkHandoffWithOpenGateHasNoNoticeButFailureDoes(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !inIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	workspace, err := store.CreateWorkspace("unpark notice")
	if err != nil {
		t.Fatal(err)
	}
	parent := runtimeTestSession(parkTestParent, workspace.ID, core.SessionStateRunning)
	if err := store.SaveSession(&parent); err != nil {
		t.Fatal(err)
	}
	parkedChild(t, t.TempDir(), parkTestChild, parkTestParent, workspace.ID)
	state := testRuntimeStateLoadingTheStore(t)
	logs := &lifecycleLogBuffer{}
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	for _, spec := range []struct {
		name    string
		result  error
		notices int
	}{
		{"handoff", core.UpgradeHandoffWaitingRefusal(), 0},
		{"failure", errors.New("ordinary wake failure"), 1},
	} {
		t.Run(spec.name, func(t *testing.T) {
			watch, err := state.startOrJoinLifecycle(t.Context(), parkTestChild, lifecycleKindUnpark, func(context.Context, *RuntimeState, string, LifecycleControl, core.SessionAdmission) (daemonLifecycleResult, error) {
				return nil, spec.result
			})
			if err != nil {
				t.Fatal(err)
			}
			defer watch.Close()
			_, err = runtimeStateWaitLifecycleResult(t.Context(), watch)
			if err == nil {
				t.Fatal("wake unexpectedly succeeded")
			}
			if spec.name == "handoff" && !isUpgradeHandoffRefusal(err) {
				t.Fatalf("handoff = %v", err)
			}
			state.removeCompletedLifecycle(watch)
			notices, err := store.LoadSessionNotices(parkTestChild)
			if err != nil || len(notices) != spec.notices {
				t.Fatalf("notices = %v, %v", notices, err)
			}
			// The log tells a wake from a Restart, which people read as one (#2417).
			if spec.name == "failure" && !strings.Contains(logs.String(), `level=ERROR msg="lifecycle operation failed" session_id=`+parkTestChild+" kind=wake") {
				t.Fatalf("the failed wake was not logged as one:\n%s", logs.String())
			}
		})
	}
}

// Shutdown can stop a wake before its launch, which leaves nothing to settle
// and its requester to ask again, or after it, while the wake waits for the
// worker without upgrade admission. The controller then leaves the boot
// pending, the worker may be running, and the next daemon's actor settles it.
// Either way the conversation must not hear that the wake failed: not after a
// graceful stop, which leaves the gate open and the notice's row writable, nor
// after a handoff, which closes the gate and would send the notice straight to
// the attached worker. Any other failure is reported even when shutdown
// follows it, and so is a pending wake whose owner cancelled it before
// shutdown came.
func TestUnparkStoppedByShutdownReportsNoFailedWake(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	workspace, err := store.CreateWorkspace("unpark shutdown")
	if err != nil {
		t.Fatal(err)
	}
	parent := runtimeTestSession(parkTestParent, workspace.ID, core.SessionStateRunning)
	if err := store.SaveSession(&parent); err != nil {
		t.Fatal(err)
	}
	const (
		unrecordedChild = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		stoppedChild    = "66666666666666666666666666666666"
		failedChild     = "88888888888888888888888888888888"
		cancelledChild  = "99999999999999999999999999999999"
		handedOffChild  = "77777777777777777777777777777777"
		preparingChild  = "44444444444444444444444444444444"
		gateChild       = "33333333333333333333333333333333"
	)
	// The work below never runs the worker, so the children need no target.
	children := []string{unrecordedChild, stoppedChild, failedChild, cancelledChild, handedOffChild, preparingChild, gateChild}
	for _, id := range children {
		child := runtimeTestSession(id, workspace.ID, core.SessionStateParked)
		subagent := runtimeTestSubagent(id, parkTestParent)
		if err := store.SaveSubagentSession(&child, &subagent); err != nil {
			t.Fatal(err)
		}
	}
	// Each child already has an actor, as one does once its worker attaches.
	state, manager, _ := storeRuntimeWithManager(t, children...)
	// Daemon exit closes the session gate for good, so the case that closes
	// it has a runtime of its own.
	gateState, gateManager, _ := storeRuntimeWithManager(t, gateChild)
	previous := slog.Default()
	t.Cleanup(func() { slog.SetDefault(previous) })
	pending := fmt.Errorf("check whether the failed unpark worker exited: interrupted: %w", controller.ErrWakeBootPending)
	unrecorded := fmt.Errorf("%w (could not record failed wake: disk I/O error)", errors.New("the worker exited: startup failed"))
	// The handoff closes the gate, so it runs last.
	for _, spec := range []struct {
		name         string
		id           string
		result       error
		ownerCancel  bool
		handoff      bool
		beforeLaunch bool
		closeGate    bool
		notices      int
	}{
		{"daemon stop", stoppedChild, pending, false, false, false, false, 0},
		{"daemon stop before launch", preparingChild, nil, false, false, true, false, 0},
		{"session gate closed before launch", gateChild, nil, false, false, true, true, 0},
		{"daemon stop after known unrecorded failure", unrecordedChild, unrecorded, false, false, false, false, 1},
		{"failure", failedChild, errors.New("worker exited before it was ready"), false, false, false, false, 1},
		{"owner cancel", cancelledChild, pending, true, false, false, false, 1},
		{"handoff", handedOffChild, pending, false, true, false, false, 0},
	} {
		t.Run(spec.name, func(t *testing.T) {
			state, manager := state, manager
			if spec.closeGate {
				state, manager = gateState, gateManager
			}
			logs := &lifecycleLogBuffer{}
			slog.SetDefault(slog.New(slog.NewTextHandler(logs, nil)))
			ctx, cancel := context.WithTimeout(t.Context(), parkTestTimeout)
			defer cancel()
			launched := make(chan struct{})
			if spec.beforeLaunch {
				// Another operation holds the session, so the wake's
				// preparation waits for it and never reaches a launch.
				hold, refusal := state.sessionGate().TryEnterForeground(spec.id, "test hold", core.LifecycleOriginPerson)
				if refusal != nil {
					t.Fatalf("hold the session: %v", refusal)
				}
				defer hold.Release()
				close(launched)
			}
			watch, err := state.startOrJoinLifecycle(ctx, spec.id, lifecycleKindUnpark, func(ctx context.Context, state *RuntimeState, id string, control LifecycleControl, _ core.SessionAdmission) (daemonLifecycleResult, error) {
				if spec.beforeLaunch {
					t.Error("the wake ran while another operation held the session")
					return nil, errors.New("unexpected wake")
				}
				executor := newDaemonStageReportingExecutor(core.ProcessExecutor{}, state, id)
				if err := executor.EndResumableWork("session unpark launch"); err != nil {
					return nil, err
				}
				// The worker is launched and its boot intent is durable. Like
				// UnparkSession, the readiness wait yields admission.
				if err := executor.BeginResumableWork(); err != nil {
					return nil, err
				}
				if spec.ownerCancel {
					control.RequestCancel("child closed")
				}
				close(launched)
				// The work ends once shutdown stops its commands, with
				// whatever error the wake decided.
				control.shutdownStopped(ctx)
				return nil, spec.result
			})
			if err != nil {
				t.Fatal(err)
			}
			defer watch.Close()
			parkTestWait(t, launched, "wake launch or preparation")
			if spec.closeGate {
				// Daemon exit closes the session gate before it interrupts
				// the lifecycles, and the closed gate alone ends the wake's
				// preparation.
				state.sessionGate().Close()
				if _, err := runtimeStateWaitLifecycleResult(ctx, watch); err == nil {
					t.Fatal("interrupted wake reported success")
				}
			}
			if spec.handoff {
				core.UpgradeGate().BeginDraining()
				if !core.UpgradeGate().TryClose() {
					t.Fatalf("gate still held: %v", core.UpgradeGate().ActiveLabels())
				}
			}
			if err := state.cancelAndWaitLifecycles(ctx); err != nil {
				t.Fatal(err)
			}
			if _, err := runtimeStateWaitLifecycleResult(ctx, watch); err == nil {
				t.Fatal("interrupted wake reported success")
			}
			// The notice's row is written, or refused, before the result is
			// published, and nothing removes it before a worker accepts it.
			if notices, err := store.LoadSessionNotices(spec.id); err != nil || len(notices) != spec.notices {
				t.Errorf("notices = %v, %v; want %d", notices, err, spec.notices)
			}
			for _, submission := range manager.answerSubmissions(nil) {
				if _, isNotice := submission.command.(core.RelayCommandRecordNotice); isNotice && submission.sessionID == spec.id && spec.notices == 0 {
					t.Errorf("the attached worker was told: %+v", submission.command)
				}
			}
			text := logs.String()
			yielded := strings.Contains(text, "lifecycle operation yielded to the replacement daemon")
			if spec.notices == 0 && (!yielded || strings.Contains(text, "level=WARN") || strings.Contains(text, "level=ERROR")) {
				t.Errorf("the handed-off wake was not logged as yielded alone:\n%s", text)
			}
			if spec.notices != 0 && yielded {
				t.Errorf("a reported wake was logged as yielded:\n%s", text)
			}
		})
	}
}

// Hard-won: #2173: shutdown could not stop a park or a startup cleanup, so a restart exited 1 and kept a crash log.
func TestShutdownInterruptsAStopThatHangsAndLeavesItToTheNextDaemon(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !inIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*parkTestTimeout)
	defer cancel()
	workspace, err := store.CreateWorkspace("Interrupted stops")
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	parent := runtimeTestSession(parkTestParent, workspace.ID, core.SessionStateRunning)
	if err := store.SaveSession(&parent); err != nil {
		t.Fatal(err)
	}
	const (
		failedStart = "55555555555555555555555555555555"
		cleanup     = "66666666666666666666666666666666"
		idle        = "77777777777777777777777777777777"
		topLevel    = "88888888888888888888888888888888"
	)
	// The failed start and the cleanup hang in the worker's stop command. The
	// idle parks, of a sub-agent and of a top-level session, hang before it, in
	// the wait for the worker's idle lease.
	saved := map[string]core.SessionRecord{}
	for _, child := range []struct {
		id    string
		state core.SessionState
	}{{failedStart, core.SessionStateError}, {cleanup, core.SessionStateStartupCleanup}, {idle, core.SessionStateRunning}, {topLevel, core.SessionStateRunning}} {
		workerRoot := filepath.Join(root, child.id)
		if err := os.MkdirAll(workerRoot, 0o777); err != nil {
			t.Fatal(err)
		}
		core.InstallScriptOnlyFake(workerRoot, "hel", "#!/bin/sh\nif [ \"$2\" = stop ]; then touch "+core.PosixQuote(filepath.Join(root, "stopping-"+child.id))+"; sleep 600; fi\n[ \"$2\" = liveness ] && echo running\nexit 0\n")
		record := runtimeTestSession(child.id, workspace.ID, child.state)
		record.Target = core.TargetLocatorLocalBare{WorkerRoot: workerRoot}
		relation := runtimeTestSubagent(child.id, parkTestParent)
		save := func() error { return store.SaveSubagentSession(&record, &relation) }
		if child.id == topLevel {
			save = func() error { return store.SaveSession(&record) }
		}
		if err := save(); err != nil {
			t.Fatal(err)
		}
		stored, err := store.LoadSessionRecord(child.id)
		if err != nil {
			t.Fatal(err)
		}
		saved[child.id] = *stored
	}
	channels, err := sessionruntime.SpawnSessionManager(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(channels.Shutdown.Close)
	hung := core.NewCommandSpec("sleep", []string{"600"})
	if err := channels.Targets.Send([]sessiontypes.RelaySessionTarget{{SessionID: idle, Spec: hung}, {SessionID: topLevel, Spec: hung}}); err != nil {
		t.Fatal(err)
	}
	loaded, err := controller.ControllerLoad()
	if err != nil {
		t.Fatal(err)
	}
	recovery := channels.Control.SessionGate
	upgrades := WorkerUpgradeCoordinatorSpawn(channels.Control, recovery)
	state := runtimeStateNewWithControllerLoader(channels.Control, loaded, recovery, upgrades.Observer(), controller.ControllerLoad)

	// The idle park must reach the worker, past the review startup gate.
	reviewHostReady(t, state)
	parks := make(chan error, 3)
	go func() {
		cause := "startup rejected"
		_, err := state.stopIdleSubagent(ctx, failedStart, &cause, nil)
		parks <- err
	}()
	go func() {
		_, err := state.ParkSubagent(ctx, idle, 0)
		parks <- err
	}()
	go func() {
		_, err := state.ParkIdleSession(ctx, topLevel, core.IdleParkTerms{})
		parks <- err
	}()
	if err := state.startStartupCleanup(ctx, cleanup, &cleanupRetry{}); err != nil {
		t.Fatal(err)
	}
	waitUntilHung := time.Now().Add(parkTestTimeout)
	for {
		_, failedStartErr := os.Stat(filepath.Join(root, "stopping-"+failedStart))
		_, cleanupErr := os.Stat(filepath.Join(root, "stopping-"+cleanup))
		_, idleParking := activeLifecycleKind(state, idle)
		_, topLevelParking := activeLifecycleKind(state, topLevel)
		if failedStartErr == nil && cleanupErr == nil && idleParking && topLevelParking {
			break
		}
		select {
		case err := <-parks:
			t.Fatalf("a park ended before shutdown: %v", err)
		case <-time.After(10 * time.Millisecond):
		}
		if time.Now().After(waitUntilHung) {
			t.Fatalf("not every stop began: failed start %v, cleanup %v, idle park %v, top-level park %v", failedStartErr, cleanupErr, idleParking, topLevelParking)
		}
	}

	joinCtx, cancelJoin := context.WithTimeout(ctx, shutdownForceExitTimeout)
	defer cancelJoin()
	if err := state.cancelAndWaitLifecycles(joinCtx); err != nil {
		t.Fatalf("shutdown did not end the hung stops: %s", errorChainText(err))
	}
	for range 3 {
		if err := <-parks; err == nil {
			t.Fatal("an interrupted park reported success")
		}
	}
	// The records say what they said before, so the next daemon does the work.
	for id, before := range saved {
		after, err := store.LoadSessionRecord(id)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(*after, before) {
			t.Fatalf("shutdown changed session %s:\n got %+v\nwant %+v", id, *after, before)
		}
		notices, err := store.LoadSessionNotices(id)
		if err != nil {
			t.Fatal(err)
		}
		if len(notices) != 0 {
			t.Fatalf("shutdown reported a failure for session %s: %+v", id, notices)
		}
	}
}

// A failed start's cleanup has no deadline, so a handoff must not wait for it.
// Each command it runs leaves a log line, so a slow one can be found.
func TestAHandoffDoesNotWaitForAHungStartupCleanup(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !inIsolatedParkedTest(t) {
		return
	}
	previous := slog.Default()
	logs := &lifecycleLogBuffer{}
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	installIsolatedWriter(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*parkTestTimeout)
	defer cancel()
	config := core.DefaultConfig()
	config.Targets["local"] = core.TargetTemplateLocalBare{}
	if err := config.Save(); err != nil {
		t.Fatal(err)
	}
	workspace, err := store.CreateWorkspace("Hung cleanup")
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	const id = "66666666666666666666666666666666"
	workerRoot, stopping := filepath.Join(root, id), filepath.Join(root, "stopping")
	if err := os.MkdirAll(workerRoot, 0o777); err != nil {
		t.Fatal(err)
	}
	core.InstallScriptOnlyFake(workerRoot, "hel", "#!/bin/sh\nif [ \"$2\" = stop ]; then touch "+core.PosixQuote(stopping)+"; sleep 600; fi\nexit 0\n")
	record := runtimeTestSession(id, workspace.ID, core.SessionStateStartupCleanup)
	record.Target = core.TargetLocatorLocalBare{WorkerRoot: workerRoot}
	if err := store.SaveSession(&record); err != nil {
		t.Fatal(err)
	}
	state := testRuntimeStateLoadingTheStore(t)
	if err := state.startStartupCleanup(ctx, id, &cleanupRetry{}); err != nil {
		t.Fatal(err)
	}
	pollDaemonTest(t, parkTestTimeout, "the cleanup to hang in the worker's stop", func() bool {
		_, err := os.Stat(stopping)
		return err == nil
	})
	if !core.UpgradeGate().TryClose() {
		t.Fatalf("the handoff waits for %v", core.UpgradeActiveLabels())
	}
	joinCtx, cancelJoin := context.WithTimeout(ctx, shutdownForceExitTimeout)
	defer cancelJoin()
	if err := state.cancelAndWaitLifecycles(joinCtx); err != nil {
		t.Fatalf("shutdown did not end the hung cleanup: %s", errorChainText(err))
	}
	after, err := store.LoadSessionRecord(id)
	if err != nil {
		t.Fatal(err)
	}
	if after.State != core.SessionStateStartupCleanup || after.Target == nil {
		t.Fatalf("state = %q, target = %v; want the cleanup left to the next daemon", after.State, after.Target)
	}
	logged := false
	for _, line := range strings.Split(logs.String(), "\n") {
		logged = logged || strings.Contains(line, "command stage finished") && strings.Contains(line, "session_id="+id) && strings.Contains(line, "succeeded=false")
	}
	if !logged {
		t.Fatalf("the stopped command left no log line:\n%s", logs.String())
	}
}

// Hard-won: #2236: shutdown could not stop the rollback of a failed create, so a slow one ran into the forced exit.
func TestShutdownInterruptsTheRollbackOfACreateAndTheNextDaemonFinishesIt(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !inIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*parkTestTimeout)
	defer cancel()
	// The create fails because its profile is missing. Its target is still
	// configured, so the rollback stops the worker before removing its root.
	config := core.DefaultConfig()
	config.Targets["local"] = core.TargetTemplateLocalBare{}
	if err := config.Save(); err != nil {
		t.Fatal(err)
	}
	workspace, err := store.CreateWorkspace("Interrupted rollbacks")
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	const (
		failed    = "88888888888888888888888888888888"
		cancelled = "99999999999999999999999999999999"
	)
	installWorker := func(id, stop string) {
		core.InstallScriptOnlyFake(filepath.Join(root, id), "hel", "#!/bin/sh\nif [ \"$2\" = stop ]; then "+stop+"; fi\nexit 0\n")
	}
	stopping := func(id string) string { return filepath.Join(root, "stopping-"+id) }
	for _, id := range []string{failed, cancelled} {
		workerRoot := filepath.Join(root, id)
		if err := os.MkdirAll(workerRoot, 0o777); err != nil {
			t.Fatal(err)
		}
		installWorker(id, "touch "+core.PosixQuote(stopping(id))+"; sleep 600")
		record := runtimeTestSession(id, workspace.ID, core.SessionStateProvisioning)
		record.Target = core.TargetLocatorLocalBare{WorkerRoot: workerRoot}
		if err := store.SaveSession(&record); err != nil {
			t.Fatal(err)
		}
	}
	channels, err := sessionruntime.SpawnSessionManager(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(channels.Shutdown.Close)
	newDaemon := func() *RuntimeState {
		loaded, err := controller.ControllerLoad()
		if err != nil {
			t.Fatal(err)
		}
		recovery := channels.Control.SessionGate
		upgrades := WorkerUpgradeCoordinatorSpawn(channels.Control, recovery)
		return runtimeStateNewWithControllerLoader(channels.Control, loaded, recovery, upgrades.Observer(), controller.ControllerLoad)
	}
	state := newDaemon()
	for _, id := range []string{failed, cancelled} {
		result, err := state.startOrJoinLifecycle(ctx, id, lifecycleKindCreate,
			func(ctx context.Context, state *RuntimeState, sessionID string, control LifecycleControl, _ core.SessionAdmission) (daemonLifecycleResult, error) {
				if sessionID == cancelled && !control.RequestCancel("person cancelled the create") {
					return nil, errors.New("the cancel was refused")
				}
				return state.runAdmittedCreate(ctx, sessionID, control.Cancelled, control, createInputs{}, false, time.Now())
			})
		if err != nil {
			t.Fatal(err)
		}
		defer result.Close()
	}
	pollDaemonTest(t, parkTestTimeout, "both rollbacks to hang in the worker's stop", func() bool {
		_, failedErr := os.Stat(stopping(failed))
		_, cancelledErr := os.Stat(stopping(cancelled))
		return failedErr == nil && cancelledErr == nil
	})

	joinCtx, cancelJoin := context.WithTimeout(ctx, shutdownForceExitTimeout)
	defer cancelJoin()
	if err := state.cancelAndWaitLifecycles(joinCtx); err != nil {
		t.Fatalf("shutdown did not end the hung rollbacks: %s", errorChainText(err))
	}
	intents, err := store.LoadSessionCreateIntents()
	if err != nil {
		t.Fatal(err)
	}
	if len(intents) != 0 {
		t.Fatalf("the next daemon would build a session whose create had ended: %+v", intents)
	}
	causes := map[string]string{}
	for _, id := range []string{failed, cancelled} {
		record, err := store.LoadSessionRecord(id)
		if err != nil {
			t.Fatal(err)
		}
		if record.State != core.SessionStateStartupCleanup || record.Target == nil {
			t.Fatalf("session %s: state = %q, target = %v; want cleanup left to the next daemon", id, record.State, record.Target)
		}
		if record.LastError == nil || strings.Contains(*record.LastError, "startup cleanup failed") {
			t.Fatalf("session %s: last error = %v, want only why the create ended", id, record.LastError)
		}
		causes[id] = *record.LastError
		installWorker(id, "exit 0")
	}

	newDaemon().resumeStartupCleanups(ctx, ctx, true)
	for id, cause := range causes {
		pollDaemonTest(t, parkTestTimeout, "the next daemon to finish the rollback", func() bool {
			record, err := store.LoadSessionRecord(id)
			if err != nil {
				t.Fatal(err)
			}
			return record.State == core.SessionStateError
		})
		record, err := store.LoadSessionRecord(id)
		if err != nil {
			t.Fatal(err)
		}
		if record.Target != nil || record.LastError == nil || *record.LastError != cause {
			t.Fatalf("session %s: target = %v, last error = %v; want no target and %q", id, record.Target, record.LastError, cause)
		}
		if _, err := os.Stat(filepath.Join(root, id)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("session %s: the worker root is still there: %v", id, err)
		}
	}
}

func TestHousekeepingParkWaitsForOpenReview(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	parent := runtimeTestSession(parkTestParent, core.DefaultWorkspaceID, core.SessionStateRunning)
	parkedMust(t, store.SaveSession(&parent))
	child := runtimeTestSession(parkTestChild, parent.WorkspaceID, core.SessionStateRunning)
	subagent := runtimeTestSubagent(child.ID, parent.ID)
	parkedMust(t, store.SaveSubagentSession(&child, &subagent))
	reviewer := runtimeTestSession("reviewer", parent.WorkspaceID, core.SessionStateDisconnected)
	relation := runtimeTestSubagent(reviewer.ID, parkTestChild)
	relation.Kind = core.SubagentKindReviewer
	parkedMust(t, store.RegisterSubagentWithStartup(&reviewer, &relation, nil, nil, nil, true))
	id := "park-review"
	driver, _ := review.TurnReviewDriverStart(core.TurnReviewSeed{Task: "review", UserMessages: []core.UserMessage{}, Declined: []core.ReviewOverride{}}, id, 1)
	driver.DeltaCaptured([]core.RepoDelta{{Root: t.TempDir(), CurrentTree: "new", Patch: "+change", ChangedLines: 1}})
	group := core.ActiveReviewGroup{Driver: driver.Snapshot(), Reviewers: []core.ResolvedReviewSettings{{}}, Registrations: []core.ReviewerRegistration{{Role: "reviewer-1", RequestKey: relation.RequestKey, ChildSessionID: &reviewer.ID}}}
	parkedMust(t, store.SaveTurnReviewState(parkTestChild, &core.TurnReviewState{OpenReviews: []core.OpenReview{{Active: &id, ActiveGroup: &group}}}))
	state, _, _ := testRuntimeStateLoadingTheStoreWithLiveRecovery(t)
	pollDaemonTest(t, 10*time.Second, "review restoration", func() bool { _, ok := state.ReviewHost().View(parkTestChild); return ok })
	if got := parkOutcomeOf(t, t.Context(), state); got != controller.ParkOutcomeBusy {
		t.Fatal(got)
	}
}
