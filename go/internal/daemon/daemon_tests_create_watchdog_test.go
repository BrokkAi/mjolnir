// Port of the create-stall watchdog tests of mj-daemon/src/daemon/tests.rs
// (lines 4782-4980 and 5383-5495, with their helpers `check_progress`,
// `assert_create_progress`, `create_watchdog_test_runtime` and
// `start_idle_create`; dmn-t). Rust runs them with `start_paused = true`;
// each body runs in a `testing/synctest` bubble, whose clock `time.Sleep`
// advances and which the stall decision (`cancelStalledLifecycle`) reads
// through `time.Now`.

package daemon

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/history"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// watchdogTestBound bounds the waits of these tests that Rust leaves to the
// paused runtime; every wait on the paused clock is unbounded in real time,
// so they only guard a lifecycle that never answers.
const watchdogTestBound = 60 * time.Second

// bubbleRuntimeState is `test_runtime_state_with` for a test that runs in a
// `testing/synctest` bubble, which waits for every goroutine in it. Rust's
// paused runtime drops its tasks with the test, so the state of a bubble ends
// everything it started: the review host, the worker upgrade coordinator and
// the remote manager. The process's runtime shutdown state and the SessionWiki
// indexer are replaced by ones a bubble can hold (see
// core.UseShutdownStateForTest and spawnWikiIndexer); a replaced indexer
// never runs a sync, which no test of these needs. The cleanups run last
// first, so a lifecycle the test started ends before any of this does.
func bubbleRuntimeState(t *testing.T, loaded controller.Controller) *RuntimeState {
	t.Helper()
	state, _, _ := bubbleRuntimeStateLoading(t, loaded, testControllerLoader)
	return state
}

// holdBubbleStoreOpen creates the store before the bubble's tasks start and
// keeps one connection to it until they have ended. Creating a store, and
// closing its last connection, lock the file. SQLite then retries after a
// sleep that is Go's time.Sleep on macOS, so in a bubble it waits for the fake
// clock, which stands still while another task waits for the store's mutex.
func holdBubbleStoreOpen(t *testing.T) {
	t.Helper()
	if _, err := store.LoadState(); err != nil {
		t.Fatal(err)
	}
	connection, err := store.OpenConnectionReadOnly(store.DatabasePath())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = connection.Close() })
	// SQLite joins the database at the first read, not at the open.
	var tables int
	if err := connection.QueryRow("SELECT count(*) FROM sqlite_schema").Scan(&tables); err != nil {
		t.Fatal(err)
	}
}

// bubbleRuntimeStateLoading is bubbleRuntimeState over a controller loader,
// returning the recovery gate and the worker upgrade coordinator the state
// was built with. A test may shut the coordinator down itself; the cleanup
// does so too, as shutting it down twice is harmless.
func bubbleRuntimeStateLoading(t *testing.T, loaded controller.Controller, loader func() (controller.Controller, error)) (*RuntimeState, *core.RecoveryGate, *WorkerUpgradeCoordinator) {
	t.Helper()
	holdBubbleStoreOpen(t)
	t.Cleanup(core.UseShutdownStateForTest(core.NewShutdownState()))
	spawned := spawnWikiIndexer
	spawnWikiIndexer = history.InertWikiIndexer
	t.Cleanup(func() { spawnWikiIndexer = spawned })
	remote, err := sessionruntime.SpawnRemoteSessionManager(t.Context())
	if err != nil {
		t.Fatalf("remote manager: %v", err)
	}
	t.Cleanup(remote.Shutdown.Close)
	recovery := remote.Control.SessionGate
	upgrades := WorkerUpgradeCoordinatorSpawn(remote.Control, recovery)
	state := runtimeStateNewWithControllerLoader(remote.Control, loaded, recovery, upgrades.Observer(), loader)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), watchdogTestBound)
		defer cancel()
		if err := state.ReviewHost().Shutdown(ctx); err != nil {
			t.Errorf("shut the review host down: %v", err)
		}
		if err := upgrades.Shutdown(ctx); err != nil {
			t.Errorf("shut the worker upgrade coordinator down: %v", err)
		}
	})
	// A failed lifecycle starts a pending-notice delivery on a context nothing
	// cancels; it ends after its bounded rounds, each waiting at most
	// maxBackoff. Rust's runtime drops it with the test; a bubble waits, on
	// the clock the rounds sleep on.
	t.Cleanup(func() { time.Sleep(time.Duration(deliveryAttempts) * maxBackoff) })
	return state, recovery, upgrades
}

// bubbleEmptyRuntimeState is `test_runtime_state` for a bubble.
func bubbleEmptyRuntimeState(t *testing.T) *RuntimeState {
	t.Helper()
	return bubbleRuntimeState(t, controller.Controller{Config: core.DefaultConfig(), State: core.NewStateState()})
}

// checkProgress is `check_progress`.
func checkProgress(state *RuntimeState, bound time.Duration) lifecycleStallProgress {
	return state.cancelStalledLifecycle("session-1", lifecycleKindCreate, bound)
}

// assertCreateProgress is `assert_create_progress`.
func assertCreateProgress(t *testing.T, state *RuntimeState, bound time.Duration) {
	t.Helper()
	if progress := checkProgress(state, bound); !isStallProgressRunning(progress) {
		t.Fatalf("the create is not running: %+v", progress)
	}
}

func isStallProgressRunning(progress lifecycleStallProgress) bool {
	_, running := progress.(lifecycleStallProgressRunning)
	return running
}

// createWatchdogTestRuntime is `create_watchdog_test_runtime`: a runtime
// whose controller holds `session-1` as a provisioning session, a sub-agent
// of the given kind when one is given.
func createWatchdogTestRuntime(t *testing.T, kind *core.SubagentKind) *RuntimeState {
	t.Helper()
	loaded := controller.Controller{Config: core.DefaultConfig(), State: core.NewStateState()}
	session := runtimeTestSession("session-1", "workspace", core.SessionStateProvisioning)
	if kind != nil {
		relation := runtimeTestSubagent(session.ID, "parent")
		relation.Kind = *kind
		loaded.State.Subagents.Insert(session.ID, core.SubagentMetadataFrom(&relation))
	}
	loaded.State.Sessions.Insert(session.ID, session)
	return bubbleRuntimeState(t, loaded)
}

// pendingLifecycleWork is Rust's `std::future::pending()` lifecycle work: it
// returns Done once release is closed (the test's end, where Rust drops the
// runtime) or the lifecycle's context ends.
func pendingLifecycleWork(release <-chan struct{}) func(context.Context, *RuntimeState, string, LifecycleControl, core.SessionAdmission) (daemonLifecycleResult, error) {
	return func(ctx context.Context, _ *RuntimeState, _ string, _ LifecycleControl, _ core.SessionAdmission) (daemonLifecycleResult, error) {
		select {
		case <-release:
			return daemonLifecycleResultDone{}, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// startIdleCreate is `start_idle_create`: a running Create with no work of
// its own, for the stall tests. It ends at the test's end, which waits for it.
func startIdleCreate(t *testing.T, state *RuntimeState) {
	t.Helper()
	release := make(chan struct{})
	result, err := state.startOrJoinLifecycle(t.Context(), "session-1", lifecycleKindCreate, pendingLifecycleWork(release))
	if err != nil {
		t.Fatal(err)
	}
	endOnCleanup(t, release, result)
}

// endOnCleanup ends a lifecycle whose work waits on release when the test
// ends, and waits for it, so no goroutine of the lifecycle outlives the
// bubble the test runs in.
func endOnCleanup(t *testing.T, release chan struct{}, result lifecycleWatch) {
	t.Helper()
	t.Cleanup(func() {
		close(release)
		ctx, cancel := context.WithTimeout(context.Background(), watchdogTestBound)
		defer cancel()
		if _, err := runtimeStateWaitLifecycleResult(ctx, result); err != nil {
			t.Errorf("the lifecycle did not end with the test: %v", err)
		}
		result.Close()
	})
}

// A running Create whose stages keep starting and finishing is progressing,
// however long it takes in total.
func TestACreateThatKeepsFinishingStagesIsNotFailedAsStalled(t *testing.T) {
	isolateTestStore(t)
	synctest.Test(t, func(t *testing.T) {
		reviewer := core.SubagentKindReviewer
		state := createWatchdogTestRuntime(t, &reviewer)
		startIdleCreate(t, state)
		synctest.Wait()
		executor := newDaemonStageReportingExecutor(&controller.RefusingExecutor{Value: "a stage notification"}, state, "session-1")
		syncing := core.ProvisionStage{Kind: core.ProvisionStageSyncing}
		// Four hours in total, each stage well under the bound.
		for range 24 {
			executor.StageStarted(syncing)
			time.Sleep(5 * time.Minute)
			assertCreateProgress(t, state, lifecycleStallBound)
			executor.StageFinished(syncing)
			time.Sleep(5 * time.Minute)
			assertCreateProgress(t, state, lifecycleStallBound)
		}
	})
}

// Queueing for a turn (a container start slot, the worker binary store, an
// SSH connection to open) is waiting, not a stalled stage: it may last longer
// than the stall bound, and admission restarts the clock.
func TestACreateQueuedForATurnLongerThanTheBoundIsNotStalled(t *testing.T) {
	isolateTestStore(t)
	synctest.Test(t, func(t *testing.T) {
		state := bubbleEmptyRuntimeState(t)
		startIdleCreate(t, state)
		synctest.Wait()
		executor := newDaemonStageReportingExecutor(&controller.RefusingExecutor{Value: "a stage notification"}, state, "session-1")
		bound := lifecycleStallBound / 2
		for _, kind := range []core.ProvisionStageKind{
			core.ProvisionStageWaitingForImagePull,
			core.ProvisionStageWaitingForStartSlot,
			core.ProvisionStageWaitingForWorkerStore,
			core.ProvisionStageWaitingForSshConnection,
		} {
			queue := core.ProvisionStage{Kind: kind}
			executor.StageStarted(queue)
			time.Sleep(bound * 3)
			assertCreateProgress(t, state, bound)
			executor.StageFinished(queue)
		}
		// Admitted: the clock starts again from admission, and the next stage can
		// stall like any other.
		executor.StageStarted(core.ProvisionStage{Kind: core.ProvisionStageStarting})
		time.Sleep(bound - time.Second)
		assertCreateProgress(t, state, bound)
		time.Sleep(2 * time.Second)
		if progress := checkProgress(state, bound); !isStalled(progress) {
			t.Fatalf("the admitted stage did not stall: %+v", progress)
		}
	})
}

func isStalled(progress lifecycleStallProgress) bool {
	_, stalled := progress.(lifecycleStallProgressStalled)
	return stalled
}

// Hard-won: #1583: a reviewer Create cancelled a profile stream that was still moving bytes.
func TestACreateWatchesEachStreamForByteProgress(t *testing.T) {
	isolateTestStore(t)
	synctest.Test(t, func(t *testing.T) {
		state := bubbleEmptyRuntimeState(t)
		startIdleCreate(t, state)
		synctest.Wait()
		operationID := withOwner(state, func(owner *runtimeStateOwner) string {
			return owner.lifecycle["session-1"].operationID
		})
		profile, ok := state.allocateLifecycleStreamID("session-1", operationID)
		if !ok {
			t.Fatal("the profile stream was not allocated")
		}
		worker, ok := state.allocateLifecycleStreamID("session-1", operationID)
		if !ok {
			t.Fatal("the worker stream was not allocated")
		}
		report := func(id uint64, purpose string, activity core.CommandActivity) {
			state.recordLifecycleCommandActivity("session-1", operationID, id, purpose, activity)
		}
		const sendProfile = "send profile content"
		const uploadWorker = "stage replacement Mjolnir worker"
		bound := lifecycleStallBound / 2
		half := bound / 2
		sshQueue := core.ProvisionStage{Kind: core.ProvisionStageWaitingForSshConnection}

		// The stream has to queue for SSH first. Its idle clock begins only after
		// admission, even when queueing takes more than ten minutes.
		report(profile, sendProfile, core.CommandActivity{Kind: core.CommandActivityStageStarted, Stage: sshQueue})
		time.Sleep(bound * 2)
		assertCreateProgress(t, state, bound)
		report(profile, sendProfile, core.CommandActivity{Kind: core.CommandActivityStageFinished, Stage: sshQueue})
		report(profile, sendProfile, core.CommandActivity{Kind: core.CommandActivityStdinStarted})
		for range 4 {
			time.Sleep(half)
			report(profile, sendProfile, core.CommandActivity{Kind: core.CommandActivityStdinBytes, Bytes: 32 * 1024})
			assertCreateProgress(t, state, bound)
		}

		// A second stream stops moving bytes. Profile bytes and a queue on
		// another lane must not hide the stalled worker upload.
		report(worker, uploadWorker, core.CommandActivity{Kind: core.CommandActivityStdinStarted})
		time.Sleep(half)
		report(worker, uploadWorker, core.CommandActivity{Kind: core.CommandActivityStdinBytes, Bytes: 16 * 1024})
		report(profile, sendProfile, core.CommandActivity{Kind: core.CommandActivityStdinBytes, Bytes: 32 * 1024})
		time.Sleep(half)
		report(profile, sendProfile, core.CommandActivity{Kind: core.CommandActivityStdinBytes, Bytes: 32 * 1024})
		assertCreateProgress(t, state, bound)
		report(profile, sendProfile, core.CommandActivity{
			Kind:  core.CommandActivityStageStarted,
			Stage: core.ProvisionStage{Kind: core.ProvisionStageWaitingForWorkerStore},
		})
		time.Sleep(half)
		stalled, ok := checkProgress(state, bound).(lifecycleStallProgressStalled)
		if !ok {
			t.Fatal("the stalled worker upload was not reported")
		}
		if stalled.stream == nil || *stalled.stream != uploadWorker {
			t.Fatalf("the stalled stream = %v, want %q", stalled.stream, uploadWorker)
		}
		if stalled.phase != stalledLifecycleCancelled {
			t.Fatalf("the stall phase = %v, want Cancelled", stalled.phase)
		}
	})
}

// Harness preparation reports its own progress and failure, and one step (a
// download) can be slow: it stays off the stall clock, as it is off the
// native startup deadline.
//
// Hard-won: pre-push review of 2ac022d85: a reviewer whose harness preparation spent over ten minutes in one step was cancelled as stalled
func TestACreatePreparingAHarnessLongerThanTheBoundIsNotStalled(t *testing.T) {
	isolateTestStore(t)
	synctest.Test(t, func(t *testing.T) {
		state := bubbleEmptyRuntimeState(t)
		startIdleCreate(t, state)
		synctest.Wait()
		executor := newDaemonStageReportingExecutor(&controller.RefusingExecutor{Value: "a stage notification"}, state, "session-1")
		bound := lifecycleStallBound / 2
		preparing := core.ProvisionStage{
			Kind:    core.ProvisionStagePreparingHarness,
			Harness: core.HarnessKindCodex,
			Step:    "Downloading",
			SinceMs: 0,
		}
		executor.StageStarted(preparing)
		time.Sleep(bound * 3)
		assertCreateProgress(t, state, bound)
		executor.StageFinished(preparing)
		// The clock starts again when preparation ends.
		time.Sleep(bound - time.Second)
		assertCreateProgress(t, state, bound)
		time.Sleep(2 * time.Second)
		if progress := checkProgress(state, bound); !isStalled(progress) {
			t.Fatalf("the create did not stall once preparation ended: %+v", progress)
		}
	})
}

// Hard-won: 9c928ddc2: a stalled Create only failed the reviewer start and kept running with its lifecycle admission held, which blocks daemon handoff.
func TestAStalledCreateIsCancelledAndReleasesItsAdmission(t *testing.T) {
	isolateTestStore(t)
	previous := slog.Default()
	logs := &lifecycleLogBuffer{}
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	synctest.Test(t, func(t *testing.T) {
		reviewer := core.SubagentKindReviewer
		state := createWatchdogTestRuntime(t, &reviewer)
		var cancelSeen atomic.Bool
		admitted := make(chan struct{})
		result, err := state.startOrJoinLifecycle(t.Context(), "session-1", lifecycleKindCreate,
			func(ctx context.Context, _ *RuntimeState, _ string, control LifecycleControl, _ core.SessionAdmission) (daemonLifecycleResult, error) {
				cancelled := control.Cancelled
				close(admitted)
				for !cancelled.Load() {
					select {
					case <-time.After(25 * time.Millisecond):
					case <-ctx.Done():
						return nil, ctx.Err()
					}
				}
				cancelSeen.Store(true)
				return nil, errors.New("create cancelled")
			})
		if err != nil {
			t.Fatal(err)
		}
		defer result.Close()
		<-admitted
		if watched := withOwner(state, func(owner *runtimeStateOwner) bool {
			return owner.lifecycle["session-1"].progress.stallProgressChanged != nil
		}); !watched {
			t.Fatal("a reviewer Create has no stall watch")
		}
		executor := newDaemonStageReportingExecutor(&controller.RefusingExecutor{Value: "a stage notification"}, state, "session-1")
		executor.StageStarted(core.ProvisionStage{Kind: core.ProvisionStageSyncing})
		bound := lifecycleStallBound
		time.Sleep(bound - time.Second)
		assertCreateProgress(t, state, bound)
		if cancelSeen.Load() {
			t.Fatal("the create was cancelled before the bound")
		}
		time.Sleep(2 * time.Second)
		// The cancel reached the Create's own flag, and the Create ended, which
		// is what drops its admission.
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		_, outcome := runtimeStateWaitLifecycleResult(ctx, result)
		if ctx.Err() != nil {
			t.Fatalf("the cancelled Create did not end: %v", outcome)
		}
		if outcome == nil {
			t.Fatal("the cancelled create reported success")
		}
		if message := outcome.Error(); !strings.Contains(message, "stalled in: Sync") {
			t.Fatalf("%s", message)
		}
		if !cancelSeen.Load() {
			t.Fatal("the stall did not reach the create's own cancel flag")
		}
		if !strings.Contains(logs.String(), "level=ERROR msg=\"lifecycle operation failed\"") {
			t.Fatalf("stall did not log at ERROR: %s", logs.String())
		}
	})
}

func TestAPrimaryOrWorkerCreateCanRunAStagePastTheStallBound(t *testing.T) {
	isolateTestStore(t)
	worker := core.SubagentKindWorker
	for _, kind := range []*core.SubagentKind{nil, &worker} {
		synctest.Test(t, func(t *testing.T) {
			state := createWatchdogTestRuntime(t, kind)
			admitted := make(chan struct{})
			finish := make(chan struct{})
			var cancelledAtEnd atomic.Bool
			result, err := state.startOrJoinLifecycle(t.Context(), "session-1", lifecycleKindCreate,
				func(ctx context.Context, _ *RuntimeState, _ string, control LifecycleControl, _ core.SessionAdmission) (daemonLifecycleResult, error) {
					cancelled := control.Cancelled
					close(admitted)
					select {
					case <-finish:
					case <-ctx.Done():
						return nil, ctx.Err()
					}
					cancelledAtEnd.Store(cancelled.Load())
					return daemonLifecycleResultDone{}, nil
				})
			if err != nil {
				t.Fatal(err)
			}
			defer result.Close()
			<-admitted
			if watched := withOwner(state, func(owner *runtimeStateOwner) bool {
				return owner.lifecycle["session-1"].progress.stallProgressChanged != nil
			}); watched {
				t.Fatal("a primary or worker Create has a stall watch")
			}
			executor := newDaemonStageReportingExecutor(&controller.RefusingExecutor{Value: "a stage notification"}, state, "session-1")
			syncing := core.ProvisionStage{Kind: core.ProvisionStageSyncing}
			executor.StageStarted(syncing)
			time.Sleep(lifecycleStallBound * 2)
			executor.StageFinished(syncing)
			close(finish)
			ctx, cancel := context.WithTimeout(t.Context(), watchdogTestBound)
			defer cancel()
			if _, err := runtimeStateWaitLifecycleResult(ctx, result); err != nil {
				t.Fatalf("the create did not finish: %v", err)
			}
			if cancelledAtEnd.Load() {
				t.Fatal("the create was cancelled past the stall bound")
			}
		})
	}
}

func TestPersonCancellationWinsBeforeCreateWatchdog(t *testing.T) {
	isolateTestStore(t)
	synctest.Test(t, func(t *testing.T) {
		state := bubbleEmptyRuntimeState(t)
		startIdleCreate(t, state)
		synctest.Wait()
		accepted := withOwner(state, func(owner *runtimeStateOwner) bool {
			return owner.lifecycle["session-1"].requestCancel("session-1", "person")
		})
		if !accepted {
			t.Fatal("person cancel refused")
		}
		time.Sleep(lifecycleStallBound + time.Second)
		progress, ok := checkProgress(state, lifecycleStallBound).(lifecycleStallProgressStalled)
		if !ok || progress.phase != stalledLifecycleAlreadyCancelling {
			t.Fatalf("watchdog progress = %#v", progress)
		}
		failureCancel := withOwner(state, func(owner *runtimeStateOwner) bool { return owner.lifecycle["session-1"].control.cancelledForFailure() })
		if failureCancel {
			t.Fatal("watchdog replaced the person's cancellation")
		}
	})
}
