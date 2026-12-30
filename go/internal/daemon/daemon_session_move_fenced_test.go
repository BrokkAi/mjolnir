// Port of `RuntimeState::move_test_runtime` and the inline test module
// `fenced_recovery_tests` of mj-daemon/src/daemon/session_move.rs.
//
// Almost every test here saves a fenced in-place Move of the session
// fencedRecordedSource records, through the controller's `in_place_operation`
// and `source_recovery_operation` (mj-controller's
// move_session/test_fixtures.rs). A test that reaches a stub of a unit not
// ported yet skips, naming the stub, until it is. A stub reached
// inside a lifecycle goroutine cannot be caught by `skipWhenUnported`; the
// two tests that run the controller's own recovery watch the daemon's log for
// that panic instead (`captureUnportedPanics`).

package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/profilecatalog"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
	"github.com/BrokkAi/mjolnir/go/internal/workerlaunch"
)

// moveTestRuntime is `RuntimeState::move_test_runtime`: a runtime over the
// given controller and session manager that loads the controller from the
// store, with a profile catalog installed.
func moveTestRuntime(t *testing.T, controllerArg controller.Controller, manager sessionruntime.SessionManagerControl) *RuntimeState {
	t.Helper()
	state := newMoveTestRuntime(controllerArg, manager)
	if _, installed := state.profileCatalog.Get(); !installed {
		state.profileCatalog.Set(profilecatalog.NewProfileCatalog(t.Context()))
	}
	return state
}

// HTTP tests let the API install its own profile catalog.
func newMoveTestRuntime(controllerArg controller.Controller, manager sessionruntime.SessionManagerControl) *RuntimeState {
	recovery := manager.SessionGate
	upgrades := WorkerUpgradeCoordinatorSpawn(manager, recovery)
	return runtimeStateNewWithControllerLoader(
		manager, controllerArg, recovery, upgrades.Observer(), controller.ControllerLoad,
	)
}

const (
	fencedRecoveryModule = "mj_daemon::daemon::session_move::fenced_recovery_tests"
	fencedRecoveryChild  = "MJ_FENCED_RECOVERY_CHILD"
)

// fencedIsolated is `isolated`: it runs the calling test alone in a child with
// its own store, and reports whether the caller is that child (the caller
// returns when it is not).
func fencedIsolated(t *testing.T) bool {
	t.Helper()
	if _, isChild := os.LookupEnv(fencedRecoveryChild); isChild {
		return true
	}
	runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(fencedRecoveryModule, t.Name())).
		Env(fencedRecoveryChild, "1").
		Env("MJ_INSTANCE", "fenced-recovery-test").
		IsolatedStore(t.TempDir()))
	return false
}

// fencedIsolatedOnEachPlacement is fencedIsolated, once on each placement
// this host runs.
func fencedIsolatedOnEachPlacement(t *testing.T) bool {
	t.Helper()
	if _, isChild := os.LookupEnv(fencedRecoveryChild); isChild {
		return true
	}
	for _, placement := range fencedPlacements() {
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(fencedRecoveryModule, t.Name())).
			Env(fencedRecoveryChild, "1").
			Env(fencedPlacementKey, string(placement)).
			Env("MJ_INSTANCE", "fenced-recovery-test").
			IsolatedStore(t.TempDir()))
	}
	return false
}

// installFencedWriter is `install_isolated_test_writer`: the writer goes when
// the test ends.
func installFencedWriter(t *testing.T) {
	t.Helper()
	writer := store.InstallIsolatedTestWriter()
	t.Cleanup(func() {
		if err := writer.Shutdown(); err != nil {
			t.Errorf("shut the isolated writer down: %v", err)
		}
	})
}

// fencedFailingRuntime is `failing_runtime`: a runtime whose recovery
// lifecycles fail immediately, so a test can observe admission and backoff
// without a worker.
func fencedFailingRuntime(t *testing.T) (*RuntimeState, *WorkerUpgradeCoordinator, *sessionruntime.SessionManagerChannels) {
	t.Helper()
	channels, err := sessionruntime.SpawnSessionManager(context.Background())
	if err != nil {
		t.Fatalf("spawn the session manager: %v", err)
	}
	// Rust drops the channels, which aborts the manager.
	t.Cleanup(channels.Shutdown.Close)
	recovery := channels.Control.SessionGate
	upgrades := WorkerUpgradeCoordinatorSpawn(channels.Control, recovery)
	state := runtimeStateNewWithControllerLoader(
		channels.Control,
		controller.Controller{Config: core.DefaultConfig(), State: core.NewStateState()},
		recovery, upgrades.Observer(),
		func() (controller.Controller, error) {
			return controller.Controller{}, errors.New("injected controller load failure")
		},
	)
	committed, err := store.SubscribeCommittedState()
	if err != nil {
		t.Fatalf("subscribe to the committed state: %v", err)
	}
	state.committed = committed
	return state, upgrades, channels
}

// fencedRecordedSource records the session an in-place Move moves, as
// `in_place_fixture` does, for a test that reaches only the store and the
// daemon's recovery bookkeeping: running on the Move's source profile, with
// both of the Move's profiles configured. Rust uses `in_place_fixture` itself,
// which also stages a local bare worker these tests never start. The session
// is in a Docker container instead, a target a Windows controller runs too
// (#1291); nothing here reaches it.
func fencedRecordedSource(t *testing.T) controller.Controller {
	t.Helper()
	container, err := core.ResourceName(core.LatchRelaySession)
	fencedMustNoError(t, "name the session's container", err)
	session := store.CheckpointTestSession(core.LatchRelaySession)
	session.HarnessKind = core.HarnessKindClaude
	session.LastProfile = controller.InPlaceSourceProfile
	session.TargetTemplateID = "docker"
	session.Target = core.TargetLocatorLocalDocker{ContainerID: container}
	session.State = core.SessionStateRunning
	fencedSaveSession(t, &session)
	config := core.DefaultConfig()
	home := t.TempDir()
	config.Profiles[controller.InPlaceSourceProfile] = core.NewHarnessProfile(core.HarnessKindClaude, filepath.Join(home, "source"))
	config.Profiles[controller.InPlaceDestinationProfile] = core.NewHarnessProfile(core.HarnessKindClaude, filepath.Join(home, "destination"))
	config.Targets["docker"] = core.TargetTemplateLocalDocker{ContainerTemplate: core.ContainerTemplate{
		Image:            core.DefaultSessionImage,
		PullPolicy:       core.ImagePullPolicyAuto,
		WorkspaceStorage: core.PodmanWorkspaceStoragePodmanVolume{},
	}}
	state := core.NewStateState()
	state.Sessions.Insert(core.LatchRelaySession, session)
	return controller.Controller{Config: config, State: state}
}

// fencedSaveFencedMove is `save_fenced_move`.
func fencedSaveFencedMove(t *testing.T, phase core.MovePhase, queueAdmissionStarted bool) core.MoveOperation {
	t.Helper()
	source := fencedRecordedSource(t)
	operation := controller.InPlaceOperation(&source, controller.InPlaceDestinationProfile)
	operation.Phase = phase
	operation.QueueAdmissionStarted = queueAdmissionStarted
	operation.InPlaceState.FenceDispatch("store-1")
	if err := store.SaveMoveOperation(&operation); err != nil {
		t.Fatalf("save the Move: %v", err)
	}
	return operation
}

// fencedMustLoadMove loads the session's Move row, which must exist.
func fencedMustLoadMove(t *testing.T) *core.MoveOperation {
	t.Helper()
	operation, err := store.LoadMoveOperation(core.LatchRelaySession)
	if err != nil {
		t.Fatalf("load the Move: %v", err)
	}
	if operation == nil {
		t.Fatal("the session has no Move row")
	}
	return operation
}

func fencedSaveMove(t *testing.T, operation *core.MoveOperation) {
	t.Helper()
	if err := store.SaveMoveOperation(operation); err != nil {
		t.Fatalf("save the Move: %v", err)
	}
}

func fencedSaveSession(t *testing.T, session *core.SessionRecord) {
	t.Helper()
	if err := store.SaveSession(session); err != nil {
		t.Fatalf("save the session: %v", err)
	}
}

// fencedMustNoError is `.unwrap()`.
func fencedMustNoError(t *testing.T, what string, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("%s: %v", what, err)
	}
}

func fencedGeneration(generation uint64) *uint64 { return &generation }

func fencedString(text string) *string { return &text }

// fencedEntry is what `entry` reads of a session's recovery state: the
// connection that last consumed an attempt, the consecutive failures, and the
// end of the backoff.
type fencedEntry struct {
	lastAdmittedGeneration *uint64
	consecutiveFailures    uint32
	nextAllowedAt          *time.Time
}

// fencedEntryOf is `entry`.
func fencedEntryOf(state *RuntimeState, sessionID string) (fencedEntry, bool) {
	entries := state.fencedMoveRecovery.Lock()
	defer state.fencedMoveRecovery.Unlock()
	found, ok := (*entries)[sessionID]
	if !ok {
		return fencedEntry{}, false
	}
	return fencedEntry{found.lastAdmittedGeneration, found.consecutiveFailures, found.nextAllowedAt}, true
}

// fencedRecoveryStateOf is `recovery_state`.
func fencedRecoveryStateOf(state *RuntimeState, sessionID string) (fencedMoveRecoveryState, bool) {
	entries := state.fencedMoveRecovery.Lock()
	defer state.fencedMoveRecovery.Unlock()
	found, ok := (*entries)[sessionID]
	return found, ok
}

// fencedWaitForFailures is `wait_for_failures`.
func fencedWaitForFailures(t *testing.T, state *RuntimeState, sessionID string, count uint32) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		found, _ := fencedEntryOf(state, sessionID)
		if found.consecutiveFailures >= count {
			return
		}
		if !time.Now().Before(deadline) {
			t.Fatalf("recovery never recorded %d failed attempts", count)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// fencedSetBackoff moves the end of the recovery's backoff, so a test does not
// have to act within the backoff that a failure set.
func fencedSetBackoff(state *RuntimeState, sessionID string, end time.Time) {
	entries := state.fencedMoveRecovery.Lock()
	defer state.fencedMoveRecovery.Unlock()
	entry := (*entries)[sessionID]
	entry.nextAllowedAt = &end
	(*entries)[sessionID] = entry
}

// fencedLifecycleRunning is `owner().lifecycle.get(id).is_some_and(is_running)`.
func fencedLifecycleRunning(state *RuntimeState, sessionID string) bool {
	return withOwner(state, func(owner *runtimeStateOwner) bool {
		active, ok := owner.lifecycle[sessionID]
		return ok && active.isRunning()
	})
}

// fencedActiveState reports the registered lifecycle's state: whether
// it is running and whether a cancel was accepted. It fails the test when the
// lifecycle is not registered.
func fencedActiveState(t *testing.T, state *RuntimeState, sessionID string, registered string) (running bool, cancelAccepted bool) {
	t.Helper()
	found := false
	withOwner(state, func(owner *runtimeStateOwner) struct{} {
		active, ok := owner.lifecycle[sessionID]
		if ok {
			found = true
			running = active.isRunning()
			cancelAccepted = active.control.cancelAccepted()
		}
		return struct{}{}
	})
	if !found {
		t.Fatal(registered)
	}
	return running, cancelAccepted
}

// fencedHeldLifecycle is a lifecycle admitted for the session whose work holds
// until it is released, and answers Done.
type fencedHeldLifecycle struct {
	state   *RuntimeState
	watch   lifecycleWatch
	release func()
}

func fencedHold(t *testing.T, state *RuntimeState, kind lifecycleKind, requestKey string, moveOperationID *string) *fencedHeldLifecycle {
	t.Helper()
	released := make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(released) }) }
	// A test that fails before it releases must not leave the work holding.
	t.Cleanup(release)
	watch, err := state.admitLifecycle(t.Context(), core.LatchRelaySession, kind, lifecycleStart{
		origin:            core.LifecycleOriginAutomatic,
		resumeWorkspaceID: nil,
		requestKey:        &requestKey,
		control:           nil,
		phase:             lifecyclePhaseExecuting{},
		moveOperationID:   moveOperationID,
	}, func(ctx context.Context, _ *RuntimeState, _ string, _ LifecycleControl, _ core.SessionAdmission) (daemonLifecycleResult, error) {
		select {
		case <-released:
			return daemonLifecycleResultDone{}, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	})
	fencedMustNoError(t, "admit the held lifecycle", err)
	return &fencedHeldLifecycle{state: state, watch: watch, release: release}
}

// finish releases the work, waits for its result and removes the completed
// lifecycle: `release.notify_one(); wait_lifecycle_result(watch);
// remove_completed_lifecycle(&channel)`.
func (h *fencedHeldLifecycle) finish(t *testing.T) {
	t.Helper()
	h.release()
	channel := h.watch.Clone()
	defer channel.Close()
	defer h.watch.Close()
	// Rust: `let _ = ...`; the held work always answers Done.
	_, _ = runtimeStateWaitLifecycleResult(t.Context(), h.watch)
	h.state.removeCompletedLifecycle(channel)
}

// panicLogCapture reports the stubs a background task panicked in: goLogged
// recovers a panic of a lifecycle's work and logs it, which is all the test
// sees of a stub reached on a goroutine it does not own.
type panicLogCapture struct {
	slog.Handler
	// root is the capture a derived handler (`With`, `WithGroup`) reports to;
	// nil in the root itself.
	root  *panicLogCapture
	mu    sync.Mutex
	stubs []string
}

func (c *panicLogCapture) Handle(ctx context.Context, record slog.Record) error {
	owner := c
	if c.root != nil {
		owner = c.root
	}
	record.Attrs(func(attr slog.Attr) bool {
		if attr.Key != "panic" {
			return true
		}
		if text := fmt.Sprint(attr.Value.Any()); strings.HasPrefix(text, "unported: ") {
			owner.mu.Lock()
			owner.stubs = append(owner.stubs, strings.TrimPrefix(text, "unported: "))
			owner.mu.Unlock()
		}
		return true
	})
	return c.Handler.Handle(ctx, record)
}

func (c *panicLogCapture) WithAttrs(attrs []slog.Attr) slog.Handler {
	owner := c
	if c.root != nil {
		owner = c.root
	}
	return &panicLogCapture{Handler: c.Handler.WithAttrs(attrs), root: owner, mu: sync.Mutex{}, stubs: nil}
}

func (c *panicLogCapture) WithGroup(name string) slog.Handler {
	owner := c
	if c.root != nil {
		owner = c.root
	}
	return &panicLogCapture{Handler: c.Handler.WithGroup(name), root: owner, mu: sync.Mutex{}, stubs: nil}
}

// skipIfStubPanicked skips the test, naming the stub, when a background task
// has panicked in one.
func (c *panicLogCapture) skipIfStubPanicked(t *testing.T) {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.stubs) > 0 {
		t.Skipf("needs %s (not yet ported)", c.stubs[0])
	}
}

// captureUnportedPanics installs a log handler that records a background
// task's panic in a stub, for the rest of the test. Call it in the child only:
// the default logger is process-wide.
//
// The capture writes through a handler of its own. Wrapping the default
// handler would deadlock: installing a handler other than the default one
// routes the `log` package's output into it, and the default handler writes
// through that same `log` output, under its lock.
func captureUnportedPanics(t *testing.T) *panicLogCapture {
	t.Helper()
	previous := slog.Default()
	capture := &panicLogCapture{Handler: slog.NewTextHandler(os.Stderr, nil), root: nil, mu: sync.Mutex{}, stubs: nil}
	slog.SetDefault(slog.New(capture))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return capture
}

func TestSourceStopRecoveryIgnoresHistoricalMovesAndRetainedSnapshots(t *testing.T) {
	if !fencedIsolated(t) {
		return
	}
	installFencedWriter(t)
	skipWhenUnported(t, func() {
		source := fencedRecordedSource(t)
		session := *source.State.Sessions.GetShared(core.LatchRelaySession)
		session.State = core.SessionStateClosing
		fencedSaveSession(t, &session)
		operation := controller.SourceRecoveryOperation(&session)
		for _, phase := range []core.MovePhase{core.MovePhaseFailed, core.MovePhaseCancelled} {
			operation.Phase = phase
			operation.QueueAdmissionFinished = phase == core.MovePhaseCancelled
			fencedSaveMove(t, &operation)
			if _, found, err := currentUnsettledMove(core.LatchRelaySession); err != nil || found {
				t.Fatalf("a %v Move is unsettled: found=%v err=%v", phase, found, err)
			}
		}
		operation.Phase = core.MovePhaseCapturing
		operation.QueueAdmissionFinished = false
		fencedSaveMove(t, &operation)
		if _, found, err := currentUnsettledMove(core.LatchRelaySession); err != nil || !found {
			t.Fatalf("a Capturing Move is settled: found=%v err=%v", found, err)
		}
		operation.SourceSnapshot = &core.MoveSourceSnapshot{
			ArchivePath:       "legacy-snapshot",
			Sha256:            strings.Repeat("a", 64),
			Manifest:          nil,
			QueuedPrompts:     nil,
			Mailbox:           nil,
			UncertainSteering: nil,
		}
		fencedSaveMove(t, &operation)
		if _, found, err := currentUnsettledMove(core.LatchRelaySession); err != nil || found {
			t.Fatalf("a retained snapshot is unsettled: found=%v err=%v", found, err)
		}
	})
}

func TestSourceStopRecoveryDroppedAdmissionRearms(t *testing.T) {
	if !fencedIsolated(t) {
		return
	}
	installFencedWriter(t)
	skipWhenUnported(t, func() {
		state, _, channels := fencedFailingRuntime(t)
		entries := state.moveRetries.Lock()
		(*entries)[core.LatchRelaySession] = moveRetryState{
			operationID: "move",
			generation:  1,
			failures:    0,
			inFlight:    true,
		}
		state.moveRetries.Unlock()
		guard := &moveRetryAdmissionGuard{
			state:       state,
			sessionID:   core.LatchRelaySession,
			operationID: "move",
			armed:       true,
		}
		guard.Drop()
		entries = state.moveRetries.Lock()
		entry, found := (*entries)[core.LatchRelaySession]
		state.moveRetries.Unlock()
		if !found {
			t.Fatal("the dropped admission lost the recovery entry")
		}
		if entry.inFlight {
			t.Fatal("the dropped admission left its in-flight marker")
		}
		if entry.failures != 1 {
			t.Fatalf("failures = %d, want 1", entry.failures)
		}
		if entry.generation != 2 {
			t.Fatalf("generation = %d, want 2", entry.generation)
		}
		entries = state.moveRetries.Lock()
		delete(*entries, core.LatchRelaySession)
		state.moveRetries.Unlock()
		fencedMustNoError(t, "shut the session manager down", channels.Shutdown.Shutdown(t.Context()))
	})
}

func TestSourceStopRecoveryStaleTimerPreservesNewMove(t *testing.T) {
	if !fencedIsolated(t) {
		return
	}
	installFencedWriter(t)
	skipWhenUnported(t, func() {
		source := fencedRecordedSource(t)
		session := *source.State.Sessions.GetShared(core.LatchRelaySession)
		session.State = core.SessionStateClosing
		fencedSaveSession(t, &session)
		operation := controller.InPlaceOperation(&source, controller.InPlaceDestinationProfile)
		operation.OperationID = "move-new"
		operation.InPlace = false
		operation.Phase = core.MovePhaseCapturing
		operation.RecoverySession = nil
		operation.Checkpoint = nil
		operation.QueueAdmissionStarted = false
		fencedSaveMove(t, &operation)
		state, _, channels := fencedFailingRuntime(t)
		entries := state.moveRetries.Lock()
		(*entries)[core.LatchRelaySession] = moveRetryState{operationID: "move-old", generation: 1}
		state.moveRetries.Unlock()
		admitted, err := state.retryUnsettledMove(t.Context(), core.LatchRelaySession, "move-old", false)
		fencedMustNoError(t, "recover the source stop", err)
		if admitted {
			t.Fatal("a stale timer admitted a recovery")
		}
		entries = state.moveRetries.Lock()
		entry, found := (*entries)[core.LatchRelaySession]
		state.moveRetries.Unlock()
		if !found || entry.operationID != "move-new" {
			t.Fatalf("recovery entry = %+v (found %v), want the new Move's", entry, found)
		}
		entries = state.moveRetries.Lock()
		delete(*entries, core.LatchRelaySession)
		state.moveRetries.Unlock()
		fencedMustNoError(t, "shut the session manager down", channels.Shutdown.Shutdown(t.Context()))
	})
}

func TestSourceStopRecoveryRetriesAndDormantCancelWakesIt(t *testing.T) {
	if !fencedIsolated(t) {
		return
	}
	installFencedWriter(t)
	skipWhenUnported(t, func() {
		source := fencedRecordedSource(t)
		session := *source.State.Sessions.GetShared(core.LatchRelaySession)
		session.State = core.SessionStateClosing
		fencedSaveSession(t, &session)
		operation := controller.InPlaceOperation(&source, controller.InPlaceDestinationProfile)
		operation.InPlace = false
		operation.Phase = core.MovePhaseCapturing
		operation.Error = fencedString("unreachable source")
		operation.RecoverySession = nil
		operation.Checkpoint = nil
		operation.QueueAdmissionStarted = false
		fencedSaveMove(t, &operation)
		state, _, channels := fencedFailingRuntime(t)
		core.UpgradeGate().BeginDraining()
		state.armMoveRetry(core.LatchRelaySession, operation.OperationID, true)
		time.Sleep(sessionruntime.ReconnectDelay(0) + 50*time.Millisecond)
		entries := state.moveRetries.Lock()
		entry, found := (*entries)[core.LatchRelaySession]
		state.moveRetries.Unlock()
		if !found || entry.failures != 0 || entry.inFlight {
			t.Fatalf("a draining handoff consumed an attempt: entry = %+v (found %v)", entry, found)
		}
		core.UpgradeGate().ExpireDrainForTest()
		deadline := time.Now().Add(15 * time.Second)
		for {
			entries = state.moveRetries.Lock()
			entry, found = (*entries)[core.LatchRelaySession]
			failed := found && entry.failures > 0 && !entry.inFlight
			if failed {
				// Retire the timer of this failure and give any later one the
				// longest backoff, so the cancel finds the Move waiting.
				entry.generation++
				entry.failures = math.MaxUint32
				(*entries)[core.LatchRelaySession] = entry
			}
			state.moveRetries.Unlock()
			if failed {
				break
			}
			if !time.Now().Before(deadline) {
				t.Fatalf("the recovery never failed after the drain expired: entry = %+v (found %v)", entry, found)
			}
			time.Sleep(10 * time.Millisecond)
		}
		outcome, err := state.cancelMoveLifecycle(t.Context(), core.LatchRelaySession, &operation.OperationID)
		fencedMustNoError(t, "cancel the Move", err)
		if outcome != cancelLifecycleOutcomeStartedDormantCancel {
			t.Fatalf("outcome = %v, want StartedDormantCancel", outcome)
		}
		if !fencedMustLoadMove(t).CancellationRequested {
			t.Fatal("the dormant cancel recorded no cancellation request")
		}
		fencedMustNoError(t, "shut the session manager down", channels.Shutdown.Shutdown(t.Context()))
	})
}

func TestSourceStopRecoveryRestoresRunningWithoutDaemonRestart(t *testing.T) {
	const modeKey = "MJ_SOURCE_STOP_RECOVERY_MODE"
	mode, isChild := os.LookupEnv(modeKey)
	if !isChild {
		for _, placement := range fencedPlacements() {
			for _, mode := range []string{"automatic", "cancel"} {
				runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(fencedRecoveryModule, t.Name())).
					Env(modeKey, mode).
					Env(fencedPlacementKey, string(placement)).
					Env("MJ_INSTANCE", "source-stop-recovery-test").
					Env("MJ_TEST_LATCH_RELAY_MAX_PROTOCOL", fmt.Sprint(core.RelayProtocolVersion)).
					IsolatedStore(t.TempDir()))
			}
		}
		return
	}
	installFencedWriter(t)
	capture := captureUnportedPanics(t)
	skipWhenUnported(t, func() {
		// The close-cut stand-in is a local bare session; the container
		// placement records it in the stand-in container instead, before
		// it is first saved, as a Windows controller records no local bare
		// session.
		var root string
		var place func(*core.SessionRecord, *core.Config)
		if currentFencedPlacement(t) == fencedInContainer {
			place = func(session *core.SessionRecord, config *core.Config) {
				root = placeInStandInContainer(t, config, session)
			}
		}
		loaded, channels, _ := controller.CloseCutControllerPlaced(t, t.Context(), core.SessionStateClosing, false, place)
		id := core.LatchRelaySession
		session := loaded.State.Sessions.GetMut(id)
		if session == nil {
			t.Fatalf("the fixture has no session %s", id)
		}
		switch currentFencedPlacement(t) {
		case fencedOnLocalBare:
			root = filepath.Join(core.CurrentDataLayout().Root(), "workers", id)
			checkout := filepath.Join(root, "origin", ".mj/clones", id)
			fencedMustNoError(t, "create the checkout", os.MkdirAll(checkout, 0o777))
			session.ProjectDirectory = &checkout
			session.ManagedWorktree = &core.ManagedWorktree{
				SourceRepository:       filepath.Join(root, "origin"),
				SourceProjectDirectory: filepath.Join(root, "origin"),
				WorktreeRoot:           checkout,
				Branch:                 "main",
				BaseCommit:             nil,
				Kind:                   core.ManagedCheckoutKindClone,
				Target:                 core.ManagedWorktreeTargetLocal{},
			}
		case fencedInContainer:
			// The session keeps the fixture's bundle, a managed workspace
			// in the container. The accepted suspend answers the probe
			// before any checkout is read, so none is created.
			fencedMustNoError(t, "create the worker root", os.MkdirAll(root, 0o777))
		}
		fencedMustNoError(t, "save the lifecycle session", store.SaveLifecycleSession(session))
		operation := controller.SourceRecoveryOperation(session)
		operation.Error = fencedString("source temporarily unreachable")
		fencedSaveMove(t, &operation)
		fencedMustNoError(t, "write the accepted suspend",
			core.WorkerSuspendWrite(root, core.WorkerSuspendAccepted, "suspend-operation"))
		fencedMustNoError(t, "save the configuration", loaded.Config.Save())
		state := moveTestRuntime(t, loaded, channels.Control)
		if mode == "automatic" {
			state.armMoveRetry(id, operation.OperationID, true)
		} else {
			// No timer is armed: it could start the retry before the cancel.
			outcome, err := state.cancelLifecycleOrDormantMove(t.Context(), id)
			fencedMustNoError(t, "cancel the dormant Move", err)
			if outcome != cancelLifecycleOutcomeStartedDormantCancel {
				t.Fatalf("outcome = %v, want StartedDormantCancel", outcome)
			}
		}
		deadline := time.Now().Add(20 * time.Second)
		for {
			capture.skipIfStubPanicked(t)
			current := fencedMustLoadMove(t)
			durable, err := store.ReadDurableSessionRecord(id)
			fencedMustNoError(t, "read the durable session", err)
			if durable == nil {
				t.Fatal("the session has no durable record")
			}
			if durable.State == core.SessionStateRunning && !current.IsActive() {
				want := core.MovePhaseFailed
				if mode == "cancel" {
					want = core.MovePhaseCancelled
				}
				if current.Phase != want {
					t.Fatalf("phase = %v, want %v", current.Phase, want)
				}
				if mode == "cancel" && !current.IsResolved() {
					t.Fatal("a cancelled Move is not resolved")
				}
				if _, err := os.Stat(filepath.Join(root, core.WorkerSuspendAccepted)); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("the accepted suspend remains: %v", err)
				}
				break
			}
			if !time.Now().Before(deadline) {
				t.Fatal("live daemon must reconcile source stop")
			}
			time.Sleep(20 * time.Millisecond)
		}
	})
}

// pendingParkedMove is what an earlier daemon leaves when it stops after it
// committed the wake of a parked session's Move: no worker runs, and the store
// still holds the source.
type pendingParkedMove struct {
	loaded    controller.Controller
	manager   sessionruntime.SessionManagerControl
	source    core.SessionRecord
	operation core.MoveOperation
	root      string
	// unreadable is a file that makes the worker's journal unreadable while
	// it exists.
	unreadable string
}

// newPendingParkedMove records the Move. The journal, once it can be read, does
// not show it.
func newPendingParkedMove(t *testing.T) *pendingParkedMove {
	return pendingParkedMoveWithTurn(t, false)
}

func pendingParkedMoveWithTurn(t *testing.T, running bool) *pendingParkedMove {
	t.Helper()
	id := core.LatchRelaySession
	move := &pendingParkedMove{}
	loaded, channels, _ := controller.CloseCutControllerPlaced(t, t.Context(), core.SessionStateParked, running,
		func(session *core.SessionRecord, config *core.Config) {
			if currentFencedPlacement(t) == fencedInContainer {
				move.root = placeInStandInContainer(t, config, session)
				return
			}
			project := t.TempDir()
			session.ProjectDirectory = &project
		})
	if currentFencedPlacement(t) == fencedOnLocalBare {
		move.root = filepath.Join(core.CurrentDataLayout().Root(), "workers", id)
		loaded.Config.Targets["removed-local"] = core.TargetTemplateLocalBare{}
	}
	loaded.Config.Profiles["destination"] = loaded.Config.Profiles["codex"]
	fencedMustNoError(t, "save the configuration", loaded.Config.Save())
	move.source = *loaded.State.Sessions.GetShared(id)
	move.operation = controller.InPlaceOperation(&loaded, "destination")
	move.operation.Phase = core.MovePhaseDestinationStarting
	fencedSaveMove(t, &move.operation)

	backend, err := targets.BackendLocator(move.source.Target, &move.source, &loaded.Config)
	fencedMustNoError(t, "locate the session", err)
	launch, err := workerlaunch.CurrentWorkerLaunchConfig(&loaded.Config, &loaded.State, id, &backend)
	fencedMustNoError(t, "make the launch configuration", err)
	fencedMustNoError(t, "write the launch configuration", launch.Write(filepath.Join(move.root, "launch.json")))
	move.unreadable = filepath.Join(move.root, "journal-unreadable")
	fencedMustNoError(t, "make the journal unreadable", os.WriteFile(move.unreadable, nil, 0o600))
	receipts, err := json.Marshal(map[string]any{"handled_commands": map[string]bool{
		"parked-move:" + move.operation.OperationID:         false,
		"parked-move-started:" + move.operation.OperationID: false,
	}})
	fencedMustNoError(t, "encode the receipts", err)
	// The worker answers for the root, and never starts.
	core.InstallScriptOnlyFake(move.root, "hel", fmt.Sprintf(`#!/bin/sh
case " $* " in
*" build-id "*) echo '%s' ;;
*" liveness "*) echo dead ;;
*" inspect-root "*" --mode summary "*) echo '{"operational":null,"worker_time_ms":0,"unfinished_tool_requests":0}' ;;
*" inspect-root "*) [ ! -e "${0%%/*}/journal-unreadable" ] || exit 1; echo '%s' ;;
*) exit 1 ;;
esac
`, core.WorkerBuildID(), receipts))

	owner, err := store.WorkerTestPermit(t.Context(), id, "the replaced daemon's parked Move")
	fencedMustNoError(t, "own the worker", err)
	destination := move.source
	destination.LastProfile = "destination"
	destination.State = core.SessionStateRunning
	fencedMustNoError(t, "wake the session", store.BeginSessionUnpark(owner.ScopeBlocking(t.Context()), id,
		&store.WorkerRestartIntent{OperationID: owner.OperationID(), Target: move.source.Target, ParkedAt: &core.ParkedMoveCut{Cursor: core.RelayCursor{Digest: core.RelayEventGenesisDigest}}}, &destination, nil))
	owner.Release()
	loaded.State, err = store.LoadState()
	fencedMustNoError(t, "load the state", err)
	move.loaded, move.manager = loaded, channels.Control
	return move
}

func (m *pendingParkedMove) makeJournalReadable(t *testing.T) {
	t.Helper()
	fencedMustNoError(t, "make the journal readable", os.Remove(m.unreadable))
}

// recover runs what a daemon's startup runs for the Move.
func (m *pendingParkedMove) recover(t *testing.T, state *RuntimeState) {
	t.Helper()
	_, err := state.recoverMoves(t.Context(), []core.MoveOperation{m.operation}, map[string]struct{}{}, map[string]struct{}{})
	fencedMustNoError(t, "recover the Move", err)
}

// await waits until the stored session and Move satisfy done.
func (m *pendingParkedMove) await(t *testing.T, failure string, done func(*core.SessionRecord, *core.MoveOperation) bool) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		current := fencedMustLoadMove(t)
		record, err := store.ReadDurableSessionRecord(core.LatchRelaySession)
		fencedMustNoError(t, "read the durable session", err)
		if done(record, current) {
			return
		}
		if !time.Now().Before(deadline) {
			detail := ""
			if current.Error != nil {
				detail = *current.Error
			}
			t.Fatalf("%s: session %s on %s, Move %s: %s", failure, record.State, record.LastProfile, current.Phase, detail)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// awaitPending waits until an attempt left the Move active on its destination.
func (m *pendingParkedMove) awaitPending(t *testing.T) {
	t.Helper()
	m.await(t, "the first recovery did not leave the start pending", func(record *core.SessionRecord, current *core.MoveOperation) bool {
		return current.Error != nil && current.IsActive() && record.State == core.SessionStateRunning
	})
}

// parkedMoveRetryIsolated runs the calling test in a child for each placement
// and mode, and returns the mode of this child, or false in the parent.
func parkedMoveRetryIsolated(t *testing.T, modes ...string) (string, bool) {
	t.Helper()
	const modeKey = "MJ_PARKED_MOVE_RETRY_MODE"
	if mode, isChild := os.LookupEnv(modeKey); isChild {
		return mode, true
	}
	for _, placement := range fencedPlacements() {
		for _, mode := range modes {
			runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(fencedRecoveryModule, t.Name())).
				Env(modeKey, mode).
				Env(fencedPlacementKey, string(placement)).
				Env("MJ_INSTANCE", "parked-move-retry-test").
				IsolatedStore(t.TempDir()))
		}
	}
	return "", false
}

// The first attempt of a daemon to settle the start of a parked session's Move
// does not settle it, and a later one can. The Move owns that start, so the
// same daemon has to settle it. The first attempt meets a target that does not
// answer, ends in an error at startup or in the Move itself before it looks at
// the target, or is cancelled before it begins.
//
// Hard-won: #2280: nothing retried the start of a parked Move whose target did not answer, until the next daemon.
func TestUnsettledParkedMoveReturnsToItsSourceWithoutDaemonRestart(t *testing.T) {
	mode, isChild := parkedMoveRetryIsolated(t, "unanswered", "unanswered-then-cancelled", "recovery-error", "move-error", "cancelled-before-start")
	if !isChild {
		return
	}
	installFencedWriter(t)
	id := core.LatchRelaySession
	move := newPendingParkedMove(t)
	state := moveTestRuntime(t, move.loaded, move.manager)
	cancel := func() cancelLifecycleOutcome {
		t.Helper()
		outcome, err := state.cancelMoveLifecycle(t.Context(), id, &move.operation.OperationID)
		fencedMustNoError(t, "cancel the Move", err)
		return outcome
	}
	failOnce := func() {
		var failed atomic.Bool
		load := state.controllerLoader
		state.controllerLoader = func() (controller.Controller, error) {
			if failed.CompareAndSwap(false, true) {
				return controller.Controller{}, errors.New("injected controller load failure")
			}
			return load()
		}
	}
	// An uncancelled Move would run once more, which needs a real worker.
	cancelEarlier := func() {
		t.Helper()
		fencedMustNoError(t, "cancel the Move under the earlier daemon", store.RequestMoveCancellation(id))
	}
	switch mode {
	case "unanswered":
		cancelEarlier()
		move.recover(t, state)
		move.awaitPending(t)
		move.makeJournalReadable(t)
	case "unanswered-then-cancelled":
		// Restart should explain how to cancel the pending Move.
		bootID := pendingBoot(t, id).OperationID
		err := state.RestartSession(t.Context(), id, false)
		refusal, ok := core.RefusalOf(err)
		if !ok || !strings.Contains(refusal.Message(), core.MjCommand("move --cancel --session "+id)) || !strings.Contains(refusal.Message(), "automatically") {
			t.Errorf("Restart returned %v, want Move recovery and cancellation guidance", err)
		}
		if boot := pendingBoot(t, id); boot.OperationID != bootID || !boot.HasParkedSource {
			t.Fatalf("Restart changed the Move's boot: %+v", boot)
		}
		move.recover(t, state)
		move.awaitPending(t)
		move.makeJournalReadable(t)
		if outcome := cancel(); outcome != cancelLifecycleOutcomeStartedDormantCancel && outcome != cancelLifecycleOutcomeCancelledActive {
			t.Fatalf("outcome = %v, want the cancel to act", outcome)
		}
	case "recovery-error":
		cancelEarlier()
		move.makeJournalReadable(t)
		failOnce()
		move.recover(t, state)
	case "move-error":
		cancelEarlier()
		move.makeJournalReadable(t)
		failOnce()
		request := core.MoveSessionRequest{Preparation: core.MovePreparation{
			OperationID: move.operation.OperationID, Selection: move.operation.Selection, InPlace: true,
		}}
		started, err := state.admitMoveSession(t.Context(), request, nil, nil)
		fencedMustNoError(t, "start the Move", err)
		if _, err := runtimeStateWaitLifecycleResult(t.Context(), started.result); err == nil {
			t.Fatal("the Move did not fail")
		}
	case "cancelled-before-start":
		move.makeJournalReadable(t)
		// A startup delivery is still under way. A recovery waits for it
		// before it begins.
		gate := state.startupDeliveryGate(id)
		gate.Lock()
		move.recover(t, state)
		if outcome := cancel(); outcome != cancelLifecycleOutcomeCancelledActive {
			t.Fatalf("outcome = %v, want the waiting recovery cancelled", outcome)
		}
		deadline := time.Now().Add(10 * time.Second)
		for withOwner(state, func(owner *runtimeStateOwner) bool { _, found := owner.lifecycle[id]; return found }) {
			if !time.Now().Before(deadline) {
				t.Fatal("the cancelled recovery did not end")
			}
			time.Sleep(5 * time.Millisecond)
		}
		gate.Unlock()
	default:
		t.Fatalf("unknown mode %q", mode)
	}
	move.await(t, "the live daemon did not settle the start", func(record *core.SessionRecord, current *core.MoveOperation) bool {
		return record.State == core.SessionStateParked && record.LastProfile == move.source.LastProfile && current.Phase == core.MovePhaseCancelled
	})
}

// One automatic attempt per fresh connection. The same generation does not
// retry (a returned lease republishes the same connection), a new generation
// does, and consecutive failures back off.
func TestFencedMoveRecoveryDedupsPerConnectionAndBacksOff(t *testing.T) {
	if !fencedIsolated(t) {
		return
	}
	installFencedWriter(t)
	skipWhenUnported(t, func() {
		fencedSaveFencedMove(t, core.MovePhaseFailed, false)
		state, _, _ := fencedFailingRuntime(t)
		id := core.LatchRelaySession
		attempt := func(generation uint64) bool {
			admitted, err := state.maybeRecoverFencedInPlaceMove(t.Context(), id, fencedGeneration(generation), false, nil)
			fencedMustNoError(t, "recover the fenced Move", err)
			return admitted
		}
		if !attempt(7) {
			t.Fatal("the first connection's attempt was not admitted")
		}
		if found, _ := fencedEntryOf(state, id); found.lastAdmittedGeneration == nil || *found.lastAdmittedGeneration != 7 {
			t.Fatalf("an admitted attempt records the fresh connection: got %v", found.lastAdmittedGeneration)
		}
		fencedWaitForFailures(t, state, id, 1)
		if found, _ := fencedEntryOf(state, id); found.nextAllowedAt == nil {
			t.Fatal("a failed attempt backs off")
		}
		fencedSetBackoff(state, id, time.Now().Add(time.Hour))

		// The returned-lease view republishes the same connection.
		if attempt(7) {
			t.Fatal("the same connection was admitted twice")
		}
		time.Sleep(50 * time.Millisecond)
		if found, _ := fencedEntryOf(state, id); found.consecutiveFailures != 1 {
			t.Fatalf("one connection consumes one attempt: failures = %d", found.consecutiveFailures)
		}

		// A reconnect during the backoff does not bypass it.
		if attempt(8) {
			t.Fatal("a reconnect bypassed the backoff")
		}
		time.Sleep(50 * time.Millisecond)
		if found, _ := fencedEntryOf(state, id); found.consecutiveFailures != 1 {
			t.Fatalf("backoff spans reconnects: failures = %d", found.consecutiveFailures)
		}

		// After the backoff a fresh connection retries once.
		fencedSetBackoff(state, id, time.Now())
		if !attempt(8) {
			t.Fatal("a fresh connection was not admitted after the backoff")
		}
		fencedWaitForFailures(t, state, id, 2)
		if found, _ := fencedEntryOf(state, id); found.lastAdmittedGeneration == nil || *found.lastAdmittedGeneration != 8 {
			t.Fatalf("the retry records the connection that consumed it: got %v", found.lastAdmittedGeneration)
		}
	})
}

// A refused admission (another lifecycle owns the session) must not consume
// the connection's one automatic attempt.
func TestRefusedRecoveryAdmissionDoesNotBurnTheConnection(t *testing.T) {
	if !fencedIsolated(t) {
		return
	}
	installFencedWriter(t)
	skipWhenUnported(t, func() {
		fencedSaveFencedMove(t, core.MovePhaseFailed, false)
		state, _, _ := fencedFailingRuntime(t)
		id := core.LatchRelaySession
		held := fencedHold(t, state, lifecycleKindMove, "held-test-lifecycle", fencedString("another-operation"))
		admitted, err := state.maybeRecoverFencedInPlaceMove(t.Context(), id, fencedGeneration(9), false, nil)
		fencedMustNoError(t, "recover the fenced Move", err)
		if admitted {
			t.Fatal("a recovery was admitted beside another Move")
		}
		if found, ok := fencedEntryOf(state, id); ok && found.lastAdmittedGeneration != nil {
			t.Fatalf("a refused admission records no connection: got %d", *found.lastAdmittedGeneration)
		}
		held.finish(t)

		admitted, err = state.maybeRecoverFencedInPlaceMove(t.Context(), id, fencedGeneration(9), false, nil)
		fencedMustNoError(t, "recover the fenced Move", err)
		if !admitted {
			t.Fatal("the same connection is not eligible after the refusal")
		}
		if found, ok := fencedEntryOf(state, id); !ok || found.lastAdmittedGeneration == nil || *found.lastAdmittedGeneration != 9 {
			t.Fatalf("the same connection is still eligible after the refusal: got %+v (found %v)", found, ok)
		}
		fencedWaitForFailures(t, state, id, 1)
	})
}

// A handoff that refuses a recovery attempt must not strand the fence. The
// refused connection is remembered and retried when admission reopens,
// without waiting for another relay view update.
func TestDrainingRefusalRetriesRecoveryWhenTheGateReopens(t *testing.T) {
	if !fencedIsolated(t) {
		return
	}
	installFencedWriter(t)
	skipWhenUnported(t, func() {
		fencedSaveFencedMove(t, core.MovePhaseFailed, false)
		state, _, _ := fencedFailingRuntime(t)
		id := core.LatchRelaySession
		core.UpgradeGate().BeginDraining()
		admitted, err := state.maybeRecoverFencedInPlaceMove(t.Context(), id, fencedGeneration(11), false, nil)
		fencedMustNoError(t, "recover the fenced Move", err)
		if admitted {
			t.Fatal("a draining gate refuses the automatic attempt")
		}
		found, ok := fencedRecoveryStateOf(state, id)
		if !ok {
			t.Fatal("the refused attempt left no recovery state")
		}
		if found.lastAdmittedGeneration != nil {
			t.Fatalf("a refused attempt is never recorded as consumed: got %d", *found.lastAdmittedGeneration)
		}
		if found.pendingGeneration == nil || *found.pendingGeneration != 11 {
			t.Fatalf("the refused connection is remembered: got %v", found.pendingGeneration)
		}
		if !found.wakeupArmed {
			t.Fatal("the reopened gate must wake it")
		}
		core.UpgradeGate().ExpireDrainForTest()
		// No further view update arrives; only the armed wakeup retries.
		fencedWaitForFailures(t, state, id, 1)
		if after, _ := fencedEntryOf(state, id); after.lastAdmittedGeneration == nil || *after.lastAdmittedGeneration != 11 {
			t.Fatalf("the wakeup retries the same eligible connection: got %v", after.lastAdmittedGeneration)
		}
	})
}

// A person's dormant cancel must report a refused forced recovery instead of
// claiming that the Move is being cancelled.
func TestDormantCancelReportsARefusedForcedRecovery(t *testing.T) {
	if !fencedIsolated(t) {
		return
	}
	installFencedWriter(t)
	skipWhenUnported(t, func() {
		fencedSaveFencedMove(t, core.MovePhaseRestoring, false)
		state, _, _ := fencedFailingRuntime(t)
		// A draining handoff refuses deferrable admission immediately.
		core.UpgradeGate().BeginDraining()
		_, err := state.cancelLifecycleOrDormantMove(t.Context(), core.LatchRelaySession)
		if err == nil {
			t.Fatal("a refused forced recovery was not reported")
		}
		if !strings.Contains(errorChainText(err), "handoff") {
			t.Fatalf("a refused forced recovery must be reported: %s", errorChainText(err))
		}
		if fencedLifecycleRunning(state, core.LatchRelaySession) {
			t.Fatal("nothing ran after the refused admission")
		}
	})
}

// Daemon startup admits an inactive fenced row so its controller can settle
// the fence. It used to skip every `Failed`/`Cancelled` row.
func TestStartupRecoveryAdmitsAnInactiveFencedMove(t *testing.T) {
	if !fencedIsolated(t) {
		return
	}
	installFencedWriter(t)
	skipWhenUnported(t, func() {
		operation := fencedSaveFencedMove(t, core.MovePhaseFailed, false)
		state, _, _ := fencedFailingRuntime(t)
		owners, err := state.recoverMoves(t.Context(), []core.MoveOperation{operation}, map[string]struct{}{}, map[string]struct{}{})
		fencedMustNoError(t, "recover the Moves", err)
		if _, owned := owners.moves[core.LatchRelaySession]; !owned {
			t.Fatal("an inactive fenced Move is still the controller's to settle")
		}
	})
}

// An explicit dormant cancel starts controller recovery. A `DispatchReleased`
// row finishes rather than cancelling, and says so.
func TestDormantCancelStartsRecoveryAndReportsDispatchCompletion(t *testing.T) {
	if !fencedIsolated(t) {
		return
	}
	installFencedWriter(t)
	skipWhenUnported(t, func() {
		fencedSaveFencedMove(t, core.MovePhaseRestoring, false)
		state, _, _ := fencedFailingRuntime(t)
		id := core.LatchRelaySession
		// The wake's receipt still answers after its waiter releases the
		// session slot. Cancellation must find the dormant Move.
		wake, err := state.admitPreparedLifecycle(t.Context(), id, lifecycleKindUnpark,
			lifecycleStart{origin: core.LifecycleOriginAutomatic, phase: lifecyclePhaseExecuting{}}, nil, lifecycleDoneWork)
		fencedMustNoError(t, "start the wake", err)
		defer wake.acceptance.Close()
		defer wake.result.Close()
		_, err = runtimeStateWaitLifecycleResult(t.Context(), wake.result)
		fencedMustNoError(t, "finish the wake", err)
		state.removeCompletedLifecycle(wake.result)
		completion, err := state.waitSessionLifecycle(t.Context(), wake.receipt)
		fencedMustNoError(t, "observe the finished wake", err)
		if _, done := completion.(client.LifecycleCompletionDone); !done {
			t.Fatalf("wake completion = %#v, want Done", completion)
		}
		outcome, err := state.cancelLifecycleOrDormantMove(t.Context(), id)
		fencedMustNoError(t, "cancel the dormant Move", err)
		if outcome != cancelLifecycleOutcomeStartedDormantCancel {
			t.Fatalf("outcome = %v, want StartedDormantCancel", outcome)
		}
		saved := fencedMustLoadMove(t)
		for range 100 {
			if saved.CancellationRequested {
				break
			}
			time.Sleep(10 * time.Millisecond)
			saved = fencedMustLoadMove(t)
		}
		if !saved.CancellationRequested {
			t.Fatal("the dormant cancel records its durable intent first")
		}
		fencedWaitForFailures(t, state, id, 1)

		// A completed dispatch release means the Move is finishing.
		released := *saved
		released.Phase = core.MovePhaseDispatchReleased
		released.QueueAdmissionStarted = true
		fencedSaveMove(t, &released)
		state.clearFencedMoveRecovery(id)
		outcome, err = state.cancelLifecycleOrDormantMove(t.Context(), id)
		fencedMustNoError(t, "cancel the released Move", err)
		if outcome != cancelLifecycleOutcomeCompletingDispatchReleased {
			t.Fatalf("outcome = %v, want CompletingDispatchReleased", outcome)
		}
		noticeSlot := state.notices.Lock()
		var notices []string
		for _, notice := range *noticeSlot {
			notices = append(notices, notice.notice.Text)
		}
		state.notices.Unlock()
		completing := false
		for _, text := range notices {
			completing = completing || strings.Contains(text, "completing rather than cancelling")
		}
		if !completing {
			t.Fatalf("no notice says the Move is completing rather than cancelling: %v", notices)
		}
		fencedWaitForFailures(t, state, id, 1)

		// Nothing owns a session with no Move row.
		fencedMustNoError(t, "delete the Move", store.DeleteMoveOperation(id))
		outcome, err = state.cancelLifecycleOrDormantMove(t.Context(), id)
		fencedMustNoError(t, "cancel without a Move", err)
		if outcome != cancelLifecycleOutcomeNotRunning {
			t.Fatalf("outcome = %v, want NotRunning", outcome)
		}
	})
}

// A recovery completion that arrives after a newer Move replaced the session
// must not clear the newer Move's attempt state.
func TestStaleRecoveryCompletionLeavesANewerMovesStateAlone(t *testing.T) {
	if !fencedIsolated(t) {
		return
	}
	installFencedWriter(t)
	skipWhenUnported(t, func() {
		operation := fencedSaveFencedMove(t, core.MovePhaseFailed, false)
		state, _, _ := fencedFailingRuntime(t)
		id := core.LatchRelaySession
		// A newer Move installed its own attempt and backoff after the row
		// this completion belongs to was replaced.
		newer := operation
		newer.OperationID = "move-newer"
		newer.Phase = core.MovePhaseCompleted
		{
			entries := state.fencedMoveRecovery.Lock()
			entry := newFencedMoveRecoveryState(&newer)
			entry.consecutiveFailures = 2
			backoff := time.Now().Add(30 * time.Second)
			entry.nextAllowedAt = &backoff
			(*entries)[id] = entry
			state.fencedMoveRecovery.Unlock()
		}
		state.finishFencedMoveRecovery(id, operation.OperationID, false, false)
		{
			entries := state.fencedMoveRecovery.Lock()
			entry, found := (*entries)[id]
			state.fencedMoveRecovery.Unlock()
			if !found {
				t.Fatal("a stale completion leaves the newer Move's state")
			}
			if entry.operationID != "move-newer" {
				t.Fatalf("operation = %q, want move-newer", entry.operationID)
			}
			if entry.consecutiveFailures != 2 {
				t.Fatalf("a stale completion does not bump the newer Move's failures: got %d", entry.consecutiveFailures)
			}
			if entry.nextAllowedAt == nil {
				t.Fatal("a stale completion does not clear the newer Move's backoff")
			}
		}
		// The owning Move's completion still clears its own state.
		state.finishFencedMoveRecovery(id, "move-newer", true, false)
		if _, found := fencedRecoveryStateOf(state, id); found {
			t.Fatal("the owning Move's completion did not clear its state")
		}
	})
}

// A generic cancel of a running Resume must not mark a dormant fenced Move for
// cancellation; that side effect would make the next recovery cancel a Move
// nobody asked to cancel.
func TestCancellingAResumeLeavesADormantMoveUncancelled(t *testing.T) {
	if !fencedIsolated(t) {
		return
	}
	installFencedWriter(t)
	skipWhenUnported(t, func() {
		fencedSaveFencedMove(t, core.MovePhaseFailed, false)
		state, _, _ := fencedFailingRuntime(t)
		id := core.LatchRelaySession
		held := fencedHold(t, state, lifecycleKindResume, "held-resume-cancel", nil)
		outcome, err := state.cancelLifecycleOrDormantMove(t.Context(), id)
		fencedMustNoError(t, "cancel the Resume", err)
		if outcome != cancelLifecycleOutcomeCancelledActive {
			t.Fatalf("outcome = %v, want CancelledActive", outcome)
		}
		if fencedMustLoadMove(t).CancellationRequested {
			t.Fatal("the dormant Move is not this cancel's target")
		}
		held.finish(t)
	})
}

// `mj move --cancel` must not cancel a Resume that owns the session just
// because the caller asked for a Move.
func TestMoveCancelLeavesAnUnrelatedLifecycleRunning(t *testing.T) {
	if !fencedIsolated(t) {
		return
	}
	installFencedWriter(t)
	skipWhenUnported(t, func() {
		state, _, _ := fencedFailingRuntime(t)
		id := core.LatchRelaySession
		held := fencedHold(t, state, lifecycleKindResume, "held-resume", nil)
		_, err := state.cancelMoveLifecycle(t.Context(), id, nil)
		if err == nil || !strings.Contains(errorChainText(err), "another lifecycle operation") {
			t.Fatalf("cancel = %v, want a refusal naming the other lifecycle", err)
		}
		running, cancelAccepted := fencedActiveState(t, state, id, "the Resume stays registered")
		if !running {
			t.Fatal("the Resume stopped running")
		}
		if cancelAccepted {
			t.Fatal("the Resume was cancelled")
		}
		if operation, err := store.LoadMoveOperation(id); err != nil || operation != nil {
			t.Fatalf("an unrelated lifecycle leaves no Move row behind: row=%v err=%v", operation, err)
		}
		held.finish(t)
	})
}

// A stale operation id must not cancel the newer running Move.
func TestMoveCancelRefusesAStaleRunningMove(t *testing.T) {
	if !fencedIsolated(t) {
		return
	}
	installFencedWriter(t)
	skipWhenUnported(t, func() {
		operation := fencedSaveFencedMove(t, core.MovePhaseFailed, false)
		operation.OperationID = "move-new"
		fencedSaveMove(t, &operation)
		state, _, _ := fencedFailingRuntime(t)
		id := core.LatchRelaySession
		held := fencedHold(t, state, lifecycleKindMove, "held-new-move", fencedString("move-new"))
		_, err := state.cancelMoveLifecycle(t.Context(), id, fencedString("move-old"))
		if err == nil || !strings.Contains(errorChainText(err), "no longer the running Move") {
			t.Fatalf("cancel = %v, want a refusal of the stale Move", err)
		}
		running, cancelAccepted := fencedActiveState(t, state, id, "the newer Move stays registered")
		if !running {
			t.Fatal("the newer Move stopped running")
		}
		if cancelAccepted {
			t.Fatal("the newer Move was cancelled")
		}
		saved := fencedMustLoadMove(t)
		if saved.OperationID != "move-new" {
			t.Fatalf("saved operation = %q, want move-new", saved.OperationID)
		}
		if saved.CancellationRequested {
			t.Fatal("a stale cancel marked the newer Move")
		}
		held.finish(t)
	})
}

// A stale operation id must not touch the newer dormant Move either.
func TestMoveCancelRefusesAStaleDormantMove(t *testing.T) {
	if !fencedIsolated(t) {
		return
	}
	installFencedWriter(t)
	skipWhenUnported(t, func() {
		operation := fencedSaveFencedMove(t, core.MovePhaseFailed, false)
		operation.OperationID = "move-new"
		fencedSaveMove(t, &operation)
		state, _, _ := fencedFailingRuntime(t)
		id := core.LatchRelaySession
		_, err := state.cancelMoveLifecycle(t.Context(), id, fencedString("move-old"))
		if err == nil || !strings.Contains(errorChainText(err), "no longer current") {
			t.Fatalf("cancel = %v, want a refusal of the stale Move", err)
		}
		saved := fencedMustLoadMove(t)
		if saved.OperationID != "move-new" {
			t.Fatalf("saved operation = %q, want move-new", saved.OperationID)
		}
		if saved.CancellationRequested {
			t.Fatal("a stale cancel marked the newer Move")
		}
		if fencedLifecycleRunning(state, id) {
			t.Fatal("a stale cancel starts no recovery lifecycle")
		}
		if _, found := fencedRecoveryStateOf(state, id); found {
			t.Fatal("a stale cancel records no recovery attempt")
		}

		// The current operation is the one that may be cancelled.
		outcome, err := state.cancelMoveLifecycle(t.Context(), id, fencedString("move-new"))
		fencedMustNoError(t, "cancel the current Move", err)
		if outcome != cancelLifecycleOutcomeStartedDormantCancel {
			t.Fatalf("outcome = %v, want StartedDormantCancel", outcome)
		}
		fencedWaitForFailures(t, state, id, 1)
	})
}

// A fresh connection that arrives during the backoff must not be lost: a timer
// wakes recovery at the deadline even if the relay stays quiet.
func TestFencedRecoveryWakesAtTheBackoffDeadline(t *testing.T) {
	if !fencedIsolated(t) {
		return
	}
	installFencedWriter(t)
	skipWhenUnported(t, func() {
		fencedSaveFencedMove(t, core.MovePhaseFailed, false)
		state, _, _ := fencedFailingRuntime(t)
		id := core.LatchRelaySession
		attempt := func(generation uint64) bool {
			admitted, err := state.maybeRecoverFencedInPlaceMove(t.Context(), id, fencedGeneration(generation), false, nil)
			fencedMustNoError(t, "recover the fenced Move", err)
			return admitted
		}
		if !attempt(1) {
			t.Fatal("the first connection's attempt was not admitted")
		}
		fencedWaitForFailures(t, state, id, 1)
		if found, _ := fencedEntryOf(state, id); found.nextAllowedAt == nil {
			t.Fatal("the failed attempt backed off")
		}
		// The timer below is real, so leave time for the checks before it.
		fencedSetBackoff(state, id, time.Now().Add(4*time.Second))

		// A fresh connection arrives inside the backoff. It is remembered, one
		// timer is armed, and the feed's synchronous check coalesces further
		// updates for the same connection.
		if attempt(2) {
			t.Fatal("a connection inside the backoff was admitted")
		}
		recovery, ok := fencedRecoveryStateOf(state, id)
		if !ok {
			t.Fatal("the deferred connection left no recovery state")
		}
		if recovery.pendingGeneration == nil || *recovery.pendingGeneration != 2 {
			t.Fatalf("pending generation = %v, want 2", recovery.pendingGeneration)
		}
		if !recovery.wakeupArmed {
			t.Fatal("no timer is armed for the deferred connection")
		}
		if state.hasFencedInPlaceMove(id, 2) {
			t.Fatal("a deferred connection schedules no further task")
		}
		if attempt(2) {
			t.Fatal("a duplicate update was admitted")
		}
		if again, _ := fencedRecoveryStateOf(state, id); !again.wakeupArmed {
			t.Fatal("a duplicate update does not arm a second timer")
		}

		// No further daemon update: the armed timer retries at the deadline and
		// the Move recovery lifecycle runs.
		fencedWaitForFailures(t, state, id, 2)
		if found, _ := fencedEntryOf(state, id); found.lastAdmittedGeneration == nil || *found.lastAdmittedGeneration != 2 {
			t.Fatalf("the pending connection consumed the automatic retry: got %v", found.lastAdmittedGeneration)
		}
	})
}

// A forced recovery pinned to an old Move must not touch or admit a newer
// fenced Move that took its place.
func TestForcedRecoveryRefusesAStaleMoveOperation(t *testing.T) {
	if !fencedIsolated(t) {
		return
	}
	installFencedWriter(t)
	skipWhenUnported(t, func() {
		operation := fencedSaveFencedMove(t, core.MovePhaseFailed, false)
		operation.OperationID = "move-new"
		fencedSaveMove(t, &operation)
		state, _, _ := fencedFailingRuntime(t)
		id := core.LatchRelaySession
		{
			entries := state.fencedMoveRecovery.Lock()
			entry := newFencedMoveRecoveryState(&operation)
			entry.lastAdmittedGeneration = fencedGeneration(9)
			(*entries)[id] = entry
			state.fencedMoveRecovery.Unlock()
		}
		_, err := state.maybeRecoverFencedInPlaceMove(t.Context(), id, nil, true, fencedString("move-old"))
		if err == nil || !strings.Contains(errorChainText(err), "no longer current") {
			t.Fatalf("recovery = %v, want a refusal of the stale Move", err)
		}
		preserved, found := fencedRecoveryStateOf(state, id)
		if !found {
			t.Fatal("the newer Move keeps its recovery state")
		}
		if preserved.operationID != "move-new" {
			t.Fatalf("operation = %q, want move-new", preserved.operationID)
		}
		if preserved.lastAdmittedGeneration == nil || *preserved.lastAdmittedGeneration != 9 {
			t.Fatalf("last admitted generation = %v, want 9", preserved.lastAdmittedGeneration)
		}
		if fencedLifecycleRunning(state, id) {
			t.Fatal("a stale forced recovery admits nothing")
		}
		saved := fencedMustLoadMove(t)
		if saved.OperationID != "move-new" {
			t.Fatalf("saved operation = %q, want move-new", saved.OperationID)
		}
		if saved.CancellationRequested {
			t.Fatal("a stale forced recovery marked the newer Move")
		}
	})
}

// An omitted-ID cancel is bound to the Move it decided on. A running Move that
// replaced the stored row must not be the one it cancels.
func TestCancelMoveWithoutAnIdBindsToTheMoveItSaw(t *testing.T) {
	if !fencedIsolated(t) {
		return
	}
	installFencedWriter(t)
	skipWhenUnported(t, func() {
		stored := fencedSaveFencedMove(t, core.MovePhaseFailed, false)
		stored.OperationID = "move-old"
		fencedSaveMove(t, &stored)
		state, _, _ := fencedFailingRuntime(t)
		id := core.LatchRelaySession
		{
			held := fencedHold(t, state, lifecycleKindMove, "held-move-b", fencedString("move-new"))
			// An omitted ID binds to the running Move, not the older stored row.
			outcome, err := state.cancelMoveLifecycle(t.Context(), id, nil)
			fencedMustNoError(t, "cancel the running Move", err)
			if outcome != cancelLifecycleOutcomeCancelledActive {
				t.Fatalf("outcome = %v, want CancelledActive", outcome)
			}
			running, cancelAccepted := fencedActiveState(t, state, id, "the newer Move stays registered")
			if !running {
				t.Fatal("the newer Move stopped running")
			}
			if !cancelAccepted {
				t.Fatal("the omitted-ID cancel did not reach the running Move")
			}
			if fencedMustLoadMove(t).CancellationRequested {
				t.Fatal("the omitted-ID cancel must not touch the older stored Move")
			}
			held.finish(t)
		}

		// A pinned dormant cancel refuses a replacement stored row.
		replacement := fencedSaveFencedMove(t, core.MovePhaseFailed, false)
		replacement.OperationID = "move-new"
		fencedSaveMove(t, &replacement)
		{
			_, err := state.cancelMoveLifecycle(t.Context(), id, fencedString("move-old"))
			if err == nil || !strings.Contains(errorChainText(err), "no longer current") {
				t.Fatalf("cancel = %v, want a refusal of the replaced Move", err)
			}
			if fencedMustLoadMove(t).CancellationRequested {
				t.Fatal("a pinned cancel must not mark the replacement")
			}
		}

		// A pinned running cancel refuses a Move that took the session over.
		stored = fencedSaveFencedMove(t, core.MovePhaseFailed, false)
		stored.OperationID = "move-old"
		fencedSaveMove(t, &stored)
		{
			held := fencedHold(t, state, lifecycleKindMove, "held-move-c", fencedString("move-new"))
			_, err := state.cancelMoveLifecycle(t.Context(), id, fencedString("move-old"))
			if err == nil || !strings.Contains(errorChainText(err), "no longer the running Move") {
				t.Fatalf("cancel = %v, want a refusal of the stale running Move", err)
			}
			running, cancelAccepted := fencedActiveState(t, state, id, "the replacement Move stays registered")
			if !running {
				t.Fatal("the replacement Move stopped running")
			}
			if cancelAccepted {
				t.Fatal("the replacement Move was cancelled")
			}
			held.finish(t)
		}

		fencedMustNoError(t, "delete the Move", store.DeleteMoveOperation(id))
		outcome, err := state.cancelMoveLifecycle(t.Context(), id, nil)
		fencedMustNoError(t, "cancel without a Move", err)
		if outcome != cancelLifecycleOutcomeNotRunning {
			t.Fatalf("nothing was running or stored, so nothing may be cancelled: outcome = %v", outcome)
		}
	})
}

// A dormant fenced `Failed` in-place Move still owns the worker's hold:
// cancelling it must record the request, run recovery, and settle the row as
// `Cancelled` without a Move failure error.
func TestDormantFencedFailedMoveCancelSettlesCancelled(t *testing.T) {
	if !fencedIsolatedOnEachPlacement(t) {
		return
	}
	installFencedWriter(t)
	capture := captureUnportedPanics(t)
	skipWhenUnported(t, func() {
		// The controller's `in_place_fixture`, which Rust compiles for Unix
		// only: a local bare session whose worker is a shell script, or the
		// same session in the stand-in container.
		var fixture controller.InPlaceFixture
		switch currentFencedPlacement(t) {
		case fencedOnLocalBare:
			fixture = controller.TestFixturesInPlaceFixture(core.HarnessKindClaude, core.HarnessKindClaude)
		case fencedInContainer:
			fixture = controller.TestFixturesInPlaceFixtureInContainer(
				core.HarnessKindClaude, core.HarnessKindClaude, installStandInContainer(t))
		}
		relayRoot := worker.SeedSourceRelay(fixture.WorkerRoot)
		relay, err := worker.DurableRelayOpen(relayRoot, core.LatchRelaySession, "1.0.0")
		fencedMustNoError(t, "open the source relay", err)
		storeID := relay.OperationalState().StoreID
		// Rust reads the id from a temporary relay, which is dropped at the end
		// of the statement; the stand-in relay below opens the same journal.
		relay.Shutdown()
		if storeID == nil {
			t.Fatal("the source relay has no store id")
		}
		operation := controller.InPlaceOperation(&fixture.Controller, controller.InPlaceDestinationProfile)
		operation.Phase = core.MovePhaseFailed
		operation.InPlaceState.FenceDispatch(*storeID)
		operation.QueueAdmissionStarted = false
		fencedSaveMove(t, &operation)

		channels, err := sessionruntime.SpawnSessionManager(context.Background())
		fencedMustNoError(t, "spawn the session manager", err)
		t.Cleanup(channels.Shutdown.Close)
		target := controller.LatchRelayTarget(relayRoot, nil, controller.ReleaseSupportSupported, false)
		target.Spec.Env[core.LatchRelayMaxProtocol] = fmt.Sprint(core.RelayProtocolVersion)
		channels.Targets.SendReplace([]sessiontypes.RelaySessionTarget{target})
		_, err = channels.Control.WaitForSession(t.Context(), core.LatchRelaySession, 10*time.Second)
		fencedMustNoError(t, "wait for the relay session", err)
		recovery := channels.Control.SessionGate
		upgrades := WorkerUpgradeCoordinatorSpawn(channels.Control, recovery)
		loaded, err := controller.ControllerLoad()
		fencedMustNoError(t, "load the controller", err)
		state := runtimeStateNewWithControllerLoader(
			channels.Control, loaded, recovery, upgrades.Observer(), controller.ControllerLoad,
		)
		committed, err := store.SubscribeCommittedState()
		fencedMustNoError(t, "subscribe to the committed state", err)
		state.committed = committed

		outcome, err := state.cancelMoveLifecycle(t.Context(), core.LatchRelaySession, nil)
		fencedMustNoError(t, "cancel the dormant Move", err)
		if outcome != cancelLifecycleOutcomeStartedDormantCancel {
			t.Fatalf("outcome = %v, want StartedDormantCancel", outcome)
		}
		deadline := time.Now().Add(10 * time.Second)
		for {
			capture.skipIfStubPanicked(t)
			saved := fencedMustLoadMove(t)
			if saved.IsResolved() {
				break
			}
			if !time.Now().Before(deadline) {
				t.Fatalf("dormant cancel did not settle: %+v", saved)
			}
			time.Sleep(25 * time.Millisecond)
		}
		settled := fencedMustLoadMove(t)
		if settled.Phase != core.MovePhaseCancelled {
			t.Fatalf("phase = %v, want Cancelled", settled.Phase)
		}
		if !settled.CancellationRequested {
			t.Fatal("the settled Move lost its cancellation request")
		}
		// A successful cancellation may record its cancellation notice, but
		// never the Move's failure.
		if settled.Error != nil && strings.HasPrefix(*settled.Error, core.MoveFailurePrefix) {
			t.Fatalf("the settled Move carries a failure: %q", *settled.Error)
		}
		if settled.InPlaceState.IsFenced() {
			t.Fatal("the settled Move is still fenced")
		}
		session, err := store.LoadSessionRecord(core.LatchRelaySession)
		fencedMustNoError(t, "load the session", err)
		if session == nil {
			t.Fatal("the session has no record")
		}
		// A successful cancellation may publish a cancellation notice, but it
		// must not leave the Move's failure on the session.
		if session.FailureKind() == core.SessionFailureMove {
			t.Fatalf("the session carries the Move's failure: %q", *session.LastError)
		}
		fencedMustNoError(t, "shut the session manager down", channels.Shutdown.Shutdown(t.Context()))
	})
}

func TestShutdownInterruptedMoveLeavesFailureUnreported(t *testing.T) {
	if !fencedIsolated(t) {
		return
	}
	installFencedWriter(t)
	operation := fencedSaveFencedMove(t, core.MovePhaseFailed, false)
	state, _, _ := fencedFailingRuntime(t)
	id := core.LatchRelaySession
	stopped := errors.New("interrupted by shutdown")
	result, err := state.admitLifecycle(t.Context(), id, lifecycleKindMove, lifecycleStart{
		origin: core.LifecycleOriginAutomatic, phase: lifecyclePhaseExecuting{}, moveOperationID: &operation.OperationID,
	}, func(_ context.Context, _ *RuntimeState, _ string, control LifecycleControl, _ core.SessionAdmission) (daemonLifecycleResult, error) {
		control.cancelForShutdown()
		return nil, stopped
	})
	fencedMustNoError(t, "admit Move", err)
	defer result.Close()
	if _, err := runtimeStateWaitLifecycleResult(t.Context(), result); err == nil || err.Error() != stopped.Error() {
		t.Fatalf("Move returned %v, want interruption", err)
	}
	notices, err := store.LoadSessionNotices(id)
	fencedMustNoError(t, "load Move notices", err)
	if len(notices) != 0 {
		t.Fatalf("next daemon resumes the Move, got notices %+v", notices)
	}
}

func TestMoveRecoveryReportsControllerErrorOnce(t *testing.T) {
	if !fencedIsolated(t) {
		return
	}
	installFencedWriter(t)
	operation := fencedSaveFencedMove(t, core.MovePhaseDestinationStarting, false)
	state, _, _ := fencedFailingRuntime(t)
	_, err := state.recoverMoves(t.Context(), []core.MoveOperation{operation}, nil, nil)
	fencedMustNoError(t, "recover Move", err)
	checkMoveRecoveryFailure(t, state)
}

func TestMoveRecoveryReportsFencedFailureOnce(t *testing.T) {
	if !fencedIsolated(t) {
		return
	}
	installFencedWriter(t)
	source := fencedRecordedSource(t)
	session := source.State.Sessions.GetMut(core.LatchRelaySession)
	session.State, session.Target = core.SessionStateStopped, nil
	fencedSaveSession(t, session)
	operation := controller.InPlaceOperation(&source, controller.InPlaceDestinationProfile)
	operation.Phase = core.MovePhaseFailed
	operation.InPlaceState.FenceDispatch("store-1")
	fencedSaveMove(t, &operation)
	state, _, _ := fencedFailingRuntime(t)
	// The controller loads, but the fenced Move has no live relay to reconcile.
	state.controllerLoader = func() (controller.Controller, error) { return source, nil }
	admitted, err := state.maybeRecoverFencedInPlaceMove(t.Context(), core.LatchRelaySession, fencedGeneration(1), false, nil)
	fencedMustNoError(t, "recover fenced Move", err)
	if !admitted {
		t.Fatal("recovery was not admitted")
	}
	checkMoveRecoveryFailure(t, state)
}

func checkMoveRecoveryFailure(t *testing.T, state *RuntimeState) {
	t.Helper()
	id := core.LatchRelaySession
	// The waiter removes the lifecycle after posting any passing notice.
	deadline := time.Now().Add(30 * time.Second)
	for withOwner(state, func(owner *runtimeStateOwner) bool { _, found := owner.lifecycle[id]; return found }) {
		if !time.Now().Before(deadline) {
			t.Fatal("Move recovery waiter did not finish")
		}
		time.Sleep(5 * time.Millisecond)
	}
	notices, err := store.LoadSessionNotices(id)
	fencedMustNoError(t, "load Move notices", err)
	if len(notices) != 1 || !strings.HasPrefix(notices[0].Text, core.MoveFailurePrefix) {
		t.Fatalf("want one durable Move failure, got %+v", notices)
	}
	// Nothing was queued, so no notice says queued input went back to drafts.
	if texts := noticeTexts(state); len(texts) != 0 {
		t.Errorf("unexpected passing Move notices %q", texts)
	}
}

func TestMoveRecoveryReportsLegacyControllerErrorOnce(t *testing.T) {
	if !fencedIsolated(t) {
		return
	}
	installFencedWriter(t)
	fencedRecordedSource(t)
	legacy := core.LegacyMoveOperation{OperationID: "legacy", Phase: core.LegacyMovePhasePreparing, Queue: core.ResumeQueueDispositionStart}
	raw, err := json.Marshal(legacy)
	fencedMustNoError(t, "encode legacy Move", err)
	db, err := store.OpenConnection(store.DatabasePath())
	fencedMustNoError(t, "open store", err)
	_, err = db.Exec("INSERT INTO session_moves(session_id, operation_id, operation_json) VALUES (?, ?, ?)", core.LatchRelaySession, legacy.OperationID, string(raw))
	fencedMustNoError(t, "close store", db.Close())
	fencedMustNoError(t, "record legacy Move", err)
	state, _, _ := fencedFailingRuntime(t)
	_, err = state.recoverMoves(t.Context(), nil, nil, nil)
	fencedMustNoError(t, "recover legacy Move", err)
	checkMoveRecoveryFailure(t, state)
}

func TestDestroyStopsMoveRetry(t *testing.T) {
	if !fencedIsolated(t) {
		return
	}
	installFencedWriter(t)
	id := core.LatchRelaySession
	source := fencedRecordedSource(t)
	session := *source.State.Sessions.GetShared(id)
	session.State = core.SessionStateClosing
	fencedSaveSession(t, &session)
	operation := controller.SourceRecoveryOperation(&session)
	fencedSaveMove(t, &operation)
	if _, found, err := currentUnsettledMove(id); err != nil || !found {
		t.Fatalf("before Destroy: unsettled=%v err=%v", found, err)
	}
	state, _, channels := fencedFailingRuntime(t)
	entries := state.moveRetries.Lock()
	(*entries)[id] = moveRetryState{operationID: operation.OperationID, generation: 1}
	state.moveRetries.Unlock()
	_, err := store.BeginSessionDestroy(id)
	requireNoError(t, err)
	// An older lifecycle saves Closing again. Destroy still owns teardown.
	requireNoError(t, store.SaveLifecycleSession(&session))
	admitted, err := state.retryUnsettledMove(t.Context(), id, operation.OperationID, false)
	requireNoError(t, err)
	entries = state.moveRetries.Lock()
	entry, found := (*entries)[id]
	delete(*entries, id)
	state.moveRetries.Unlock()
	if admitted || found {
		t.Errorf("after Destroy: admitted=%v retry=%+v present=%v", admitted, entry, found)
	}
	if fencedMustLoadMove(t).OperationID != operation.OperationID {
		t.Error("Destroy lost the original Move")
	}
	requireNoError(t, channels.Shutdown.Shutdown(t.Context()))
}

func TestDestroyStopsFencedMoveRecovery(t *testing.T) {
	if !fencedIsolated(t) {
		return
	}
	installFencedWriter(t)
	id := core.LatchRelaySession
	fencedSaveFencedMove(t, core.MovePhaseFailed, false)
	state, _, channels := fencedFailingRuntime(t)
	if !state.hasFencedInPlaceMove(id, 1) {
		t.Fatal("expected fenced recovery before Destroy")
	}
	_, err := store.BeginSessionDestroy(id)
	requireNoError(t, err)
	if state.hasFencedInPlaceMove(id, 1) {
		t.Error("fenced recovery eligible during Destroy")
	}
	session, err := store.ReadDurableSessionRecord(id)
	requireNoError(t, err)
	session.State = core.SessionStateError
	session.SetLastFailure(core.SessionFailureDestruction, "retry failed")
	requireNoError(t, store.SaveLifecycleSession(session))
	if state.hasFencedInPlaceMove(id, 1) {
		t.Error("fenced recovery eligible after failed Destroy")
	}
	requireNoError(t, channels.Shutdown.Shutdown(t.Context()))
}

// Hard-won: #2324: after the destination took over, the actor could retire
// its boot intent and leave the parked Move in destination_starting forever.
func TestParkedMoveAfterActorRecovery(t *testing.T) {
	for _, scenario := range []string{"relaunch", "completion-save", "startup-failure", "restart", "target-missing", "original-target-missing", "checkpoint-only",
		"orphan-actor-no-final-marker", "activation-no-final-marker", "original-source-started-only", "original-source-no-receipt", "stale-move-id", "stale-boot-id"} {
		t.Run(scenario, func(t *testing.T) {
			if !fencedIsolated(t) {
				return
			}
			installFencedWriter(t)
			const id = core.LatchRelaySession
			loaded := fencedRecordedSource(t)
			record := loaded.State.Sessions.GetMut(id)
			record.State = core.SessionStateParked
			if scenario == "original-source-no-receipt" {
				record.NativeSessionID = new("source-thread")
			}
			fencedSaveSession(t, record)
			operation := controller.InPlaceOperation(&loaded, controller.InPlaceDestinationProfile)
			operation.Phase = core.MovePhaseDestinationStarting
			fencedSaveMove(t, &operation)
			owner, err := store.WorkerTestPermit(t.Context(), id, "wake parked Move")
			fencedMustNoError(t, "own worker", err)
			defer owner.Release()
			ctx := owner.ScopeBlocking(t.Context())
			destination := *record
			destination.LastProfile = controller.InPlaceDestinationProfile
			fencedMustNoError(t, "wake destination", owner.BeginUnpark(ctx, record.Target, &destination, nil, &core.ParkedMoveCut{Cursor: core.RelayCursor{Digest: core.RelayEventGenesisDigest}}))
			startReplacement := func() {
				t.Helper()
				fencedMustNoError(t, "start replacement", owner.BeginRestart(ctx, record.Target, core.WorkerBuildID()))
				for _, phase := range []store.WorkerRestartPhase{store.WorkerRestartPhaseSwapping, store.WorkerRestartPhaseAwaitingReadiness} {
					fencedMustNoError(t, "advance boot", store.AdvanceWorkerRestart(ctx, id, owner.BootID(), phase))
				}
			}
			// The worker's journal receipt for this Move, as the daemon read it
			// from the destination worker that booted as bootID.
			applied := func(bootID string) *store.ParkedMoveReceipt {
				return &store.ParkedMoveReceipt{MoveID: operation.OperationID, BootID: bootID, State: store.ParkedMoveApplied}
			}
			startedOnly := func(bootID string) *store.ParkedMoveReceipt {
				return &store.ParkedMoveReceipt{MoveID: operation.OperationID, BootID: bootID, State: store.ParkedMoveStarted}
			}
			missing := func(bootID string) *store.ParkedMoveReceipt {
				return &store.ParkedMoveReceipt{MoveID: operation.OperationID, BootID: bootID, State: store.ParkedMoveMissing}
			}
			ownsSource := scenario == "original-target-missing" || scenario == "original-source-started-only" || scenario == "original-source-no-receipt"
			if ownsSource {
				owned, err := store.ParkedMoveOwnsBoot(id)
				fencedMustNoError(t, "check source ownership", err)
				if !owned {
					t.Fatal("the original wake must still hold its source")
				}
			} else {
				// After the started receipt, Move recovery retires the original
				// boot before attempting to launch the destination again.
				fencedMustNoError(t, "retire wake", owner.SettleDeadRestart(ctx, record.Target))
				startReplacement()
			}
			current, err := store.ReadDurableSessionRecord(id)
			fencedMustNoError(t, "read destination", err)
			wantState, wantPhase := core.SessionStateRunning, core.MovePhaseCompleted
			ready := &core.RelayOperationalState{NativeSessionID: new("destination-thread"), LatestDigest: core.RelayEventGenesisDigest}
			readySnapshot := func() *core.ManagedSessionSnapshot {
				return &core.ManagedSessionSnapshot{WorkerBuild: fencedString(core.WorkerBuildID()), Operational: core.NewSharedSnapshot(*ready)}
			}
			// Every case with a genuine ready native session but no final
			// receipt either fails the Move at once or refuses to settle it.
			handoffMissing := false
			var refused *store.WorkerRestartIntent
			var refusalMove *core.MoveOperation
			switch scenario {
			case "target-missing", "original-target-missing":
				state, changed, err := store.MarkSessionTargetMissingIfCurrent(id, "gone", core.FormatChronoRFC3339(time.Now()), current.UpdatedAt)
				fencedMustNoError(t, "record lost target", err)
				if !changed || (state != core.SessionStateLost && state != core.SessionStateError) {
					t.Fatalf("missing target left state %s", state)
				}
				wantState, wantPhase = state, core.MovePhaseFailed
			case "checkpoint-only":
				_, err := store.ObserveWorkerRestartOutcome(owner, record.Target, &core.ManagedSessionSnapshot{
					WorkerBuild: fencedString(core.WorkerBuildID()),
					Operational: core.NewSharedSnapshot(core.RelayOperationalState{CheckpointOnly: true}),
				}, nil)
				fencedMustNoError(t, "observe checkpoint worker", err)
				if pending, err := store.WorkerReadinessPending(id); err != nil || !pending {
					t.Fatalf("checkpoint worker falsely settled the Move: %v", err)
				}
				fallthrough
			case "startup-failure":
				fencedMustNoError(t, "retire failed boot", owner.SettleDeadRestart(ctx, record.Target))
				_, err := store.FailUnreadySession(id, "harness failed to start", current.State, current.UpdatedAt)
				fencedMustNoError(t, "fail destination", err)
				wantState, wantPhase = core.SessionStateError, core.MovePhaseFailed
			case "restart":
				// Restart can intervene before the actor records Error.
				fencedMustNoError(t, "retire failed boot", owner.SettleDeadRestart(ctx, record.Target))
				fencedMustNoError(t, "admit Restart alongside Move", refuseRestartDuringMove(id))
				current, err = store.ReadDurableSessionRecord(id)
				fencedMustNoError(t, "read session before Restart", err)
				fencedMustNoError(t, "admit Restart on destination", controller.RefuseRestartOfState(current))
				startReplacement()
				_, err = store.ActivateWorkerRestart(ctx, id, owner.BootID(), ready, applied(owner.BootID()))
				fencedMustNoError(t, "activate Restart", err)
			case "orphan-actor-no-final-marker":
				// The actor retires the replacement boot before the daemon sees
				// the worker's ready snapshot, so no intent is left to activate.
				fencedMustNoError(t, "retire replacement first", owner.SettleDeadRestart(ctx, record.Target))
				_, err := store.ObserveWorkerRestartOutcome(owner, record.Target, readySnapshot(), missing(""))
				fencedMustNoError(t, "observe ready worker without final marker", err)
				wantPhase, handoffMissing = core.MovePhaseFailed, true
			case "activation-no-final-marker":
				_, err := store.ActivateWorkerRestart(ctx, id, owner.BootID(), ready, missing(owner.BootID()))
				fencedMustNoError(t, "activate replacement without final marker", err)
				wantPhase, handoffMissing = core.MovePhaseFailed, true
			case "original-source-started-only":
				// The worker claimed the Move but never applied it. Rollback is
				// no longer possible, and the live destination keeps running.
				_, err := store.ActivateWorkerRestart(ctx, id, owner.BootID(), ready, startedOnly(owner.BootID()))
				fencedMustNoError(t, "activate original boot with started receipt only", err)
				wantPhase, handoffMissing = core.MovePhaseFailed, true
			case "original-source-no-receipt":
				// The journal still names the source and neither receipt exists.
				ready.NativeSessionID = record.NativeSessionID
				refused, refusalMove = pendingBoot(t, id), fencedMustLoadMove(t)
				_, err := store.ActivateWorkerRestart(ctx, id, owner.BootID(), ready, missing(owner.BootID()))
				if !errors.Is(err, store.ErrParkedMoveUnclaimed) {
					t.Fatalf("expected an unclaimed wake, got %v", err)
				}
			case "stale-move-id":
				refused, refusalMove = pendingBoot(t, id), fencedMustLoadMove(t)
				stale := applied(owner.BootID())
				stale.MoveID = "stale-" + operation.OperationID
				_, err := store.ActivateWorkerRestart(ctx, id, owner.BootID(), ready, stale)
				if err == nil {
					t.Fatal("a receipt for another Move settled this one")
				}
			case "stale-boot-id":
				refused, refusalMove = pendingBoot(t, id), fencedMustLoadMove(t)
				_, err := store.ObserveWorkerRestartOutcome(owner, record.Target, readySnapshot(), applied("stale-"+owner.BootID()))
				if err == nil {
					t.Fatal("a receipt from another boot settled this one")
				}
			case "relaunch", "completion-save":
				if scenario == "completion-save" {
					db, err := store.OpenConnection(store.DatabasePath())
					fencedMustNoError(t, "open store", err)
					_, err = db.Exec(`CREATE TRIGGER reject_move_completion BEFORE UPDATE ON session_moves
						BEGIN SELECT RAISE(ABORT, 'injected'); END;`)
					fencedMustNoError(t, "inject Move save failure", err)
					_, activationErr := store.ActivateWorkerRestart(ctx, id, owner.BootID(), ready, applied(owner.BootID()))
					_, err = db.Exec("DROP TRIGGER reject_move_completion")
					fencedMustNoError(t, "close store", db.Close())
					fencedMustNoError(t, "remove Move save failure", err)
					if activationErr == nil || !strings.Contains(activationErr.Error(), "injected") {
						t.Fatalf("activation error = %v, want injected Move save failure", activationErr)
					}
					pending, err := store.LoadWorkerRestart(id)
					fencedMustNoError(t, "read boot after rollback", err)
					if pending == nil || pending.OperationID != owner.BootID() {
						t.Fatalf("boot after rollback = %+v, want %s", pending, owner.BootID())
					}
				}
				_, err = store.ObserveWorkerRestartOutcome(owner, record.Target, readySnapshot(), applied(owner.BootID()))
				fencedMustNoError(t, "observe ready worker", err)
			}
			if refused != nil {
				// Even a recorded missing handoff yields to a later receipt.
				// The same boot stays eligible and the Move stays pending.
				after, err := store.LoadWorkerRestart(id)
				fencedMustNoError(t, "read boot after refusal", err)
				if after == nil || after.OperationID != refused.OperationID || after.HasParkedSource != refused.HasParkedSource {
					t.Fatalf("refusal changed the boot: before %+v, after %+v", refused, after)
				}
				if got := fencedMustLoadMove(t); got.OperationID != refusalMove.OperationID || got.Phase != core.MovePhaseDestinationStarting || got.Error != nil {
					t.Fatalf("refusal changed the Move: %s in %s (error %v)", got.OperationID, got.Phase, got.Error)
				}
				notices, err := store.LoadSessionNotices(id)
				fencedMustNoError(t, "load Move notices", err)
				if len(notices) != 0 {
					t.Fatalf("refusal posted notices %+v", notices)
				}
				_, err = store.ActivateWorkerRestart(ctx, id, owner.BootID(), ready, applied(owner.BootID()))
				fencedMustNoError(t, "activate on a fresh observation", err)
			}
			intent, err := store.LoadWorkerRestart(id)
			fencedMustNoError(t, "read boot", err)
			if intent != nil {
				t.Fatalf("boot still pending: %+v", intent)
			}
			_, retry, err := currentUnsettledMove(id)
			fencedMustNoError(t, "check for retry", err)
			if retry {
				t.Error("daemon would retry a Move after the destination took over")
			}
			stored := fencedMustLoadMove(t)
			current, err = store.ReadDurableSessionRecord(id)
			fencedMustNoError(t, "read settled session", err)
			if stored.OperationID != operation.OperationID || stored.Phase != wantPhase || (wantPhase == core.MovePhaseCompleted && !stored.QueueAdmissionFinished) || current.State != wantState || current.LastProfile != destination.LastProfile {
				t.Fatalf("Move %s in %s (queue finished %t), session %s on %s, want %s and %s on %s", stored.OperationID, stored.Phase, stored.QueueAdmissionFinished, current.State, current.LastProfile, wantPhase, wantState, destination.LastProfile)
			}
			if !handoffMissing {
				return
			}
			// The live destination stays Running and is not replayed. The Move
			// says why it failed, once, in the words of its one notice.
			want := stored.SwitchedInPlaceNotice(core.InPlaceMoveHandoffMissing).English()
			if stored.Error == nil || *stored.Error != want {
				t.Errorf("failed Move error = %v, want %q", stored.Error, want)
			}
			if current.FailureKind() == core.SessionFailureMove || current.LastError != nil {
				t.Errorf("failed Move marks the live session failed: %v", current.LastError)
			}
			// A later reconnect observation must not settle the Move again.
			_, err = store.ObserveWorkerRestartOutcome(owner, record.Target, readySnapshot(), nil)
			fencedMustNoError(t, "observe the same worker again", err)
			notices, err := store.LoadSessionNotices(id)
			fencedMustNoError(t, "load Move notices", err)
			if len(notices) != 1 || notices[0].Text != want {
				t.Errorf("want one notice %q, got %+v", want, notices)
			}
			if again := fencedMustLoadMove(t); again.OperationID != operation.OperationID || again.Phase != core.MovePhaseFailed {
				t.Errorf("the next observation changed the Move: %s in %s", again.OperationID, again.Phase)
			}
		})
	}
}

// pendingBoot returns the session's pending boot, which must exist.
func pendingBoot(t *testing.T, id string) *store.WorkerRestartIntent {
	t.Helper()
	intent, err := store.LoadWorkerRestart(id)
	fencedMustNoError(t, "read pending boot", err)
	if intent == nil {
		t.Fatal("no boot is pending")
	}
	return intent
}

// A second Move must preserve a parked Move until its worker start settles.
func TestPendingParkedMoveRefusesSecondMove(t *testing.T) {
	for _, mode := range []string{"new ID", "same ID"} {
		t.Run(mode, func(t *testing.T) { testSecondMove(t, mode == "same ID") })
	}
}

func testSecondMove(t *testing.T, sameID bool) {
	if !fencedIsolatedOnEachPlacement(t) {
		return
	}
	installFencedWriter(t)
	move := newPendingParkedMove(t)
	const id = core.LatchRelaySession
	bootID := pendingBoot(t, id).OperationID
	// Prepare against the same destination settings before publishing the
	// competing Move. Its arrival must invalidate even a matching fingerprint.
	fencedMustNoError(t, "withhold the Move", store.DeleteMoveOperation(id))
	login := filepath.Join(move.loaded.Config.Profiles[move.source.LastProfile].Home, "auth.json")
	fencedMustNoError(t, "profile login", os.WriteFile(login, []byte("{}"), 0o600))
	state := moveTestRuntime(t, move.loaded, move.manager)
	selection := core.MoveSelection{SessionID: id, ProfileID: &move.source.LastProfile}
	prepared, err := state.PrepareMoveSession(t.Context(), selection)
	fencedMustNoError(t, "prepare the second Move", err)
	fencedSaveMove(t, &move.operation)

	wantRefusal := func(step string, err error) {
		t.Helper()
		if _, refused := core.RefusalOf(err); !refused || !strings.Contains(err.Error(), "move --cancel") {
			t.Errorf("%s returned %v, want a refusal explaining how to cancel the pending Move", step, err)
		}
	}
	_, err = state.PrepareMoveSession(t.Context(), selection)
	wantRefusal("prepare", err)
	if sameID {
		prepared.OperationID = move.operation.OperationID
	}
	_, err = state.MoveSession(t.Context(), core.MoveSessionRequest{Preparation: prepared, AcknowledgeInterruption: true})
	wantRefusal("confirm "+prepared.OperationID, err)
	current := fencedMustLoadMove(t)
	boot := pendingBoot(t, id)
	if current.OperationID != move.operation.OperationID || !current.IsParkedMoveStart() || boot.OperationID != bootID || !boot.HasParkedSource {
		t.Fatalf("second Move changed pending Move %s or boot %s", move.operation.OperationID, bootID)
	}
}

func (m *pendingParkedMove) replaceWake(t *testing.T, retire bool) string {
	t.Helper()
	id, target := m.source.ID, m.source.Target
	owner, err := store.WorkerTestPermit(t.Context(), id, "replace claimed wake")
	fencedMustNoError(t, "own worker", err)
	defer owner.Release()
	ctx := owner.ScopeBlocking(t.Context())
	fencedMustNoError(t, "retire wake", owner.SettleDeadRestart(ctx, target))
	fencedMustNoError(t, "start replacement", owner.BeginRestart(ctx, target, core.WorkerBuildID()))
	for _, phase := range []store.WorkerRestartPhase{store.WorkerRestartPhaseSwapping, store.WorkerRestartPhaseAwaitingReadiness} {
		fencedMustNoError(t, "advance boot", store.AdvanceWorkerRestart(ctx, id, owner.BootID(), phase))
	}
	if boot := pendingBoot(t, id); boot.HasParkedSource || boot.OperationID != owner.BootID() {
		t.Fatalf("unexpected replacement boot %+v", boot)
	}
	if retire {
		fencedMustNoError(t, "retire replacement", owner.SettleDeadRestart(ctx, target))
		return ""
	}
	return owner.BootID()
}

func (m *pendingParkedMove) observeApplied(t *testing.T, bootID string) {
	t.Helper()
	id := m.source.ID
	owner, err := store.WorkerTestPermit(t.Context(), id, "observe destination")
	fencedMustNoError(t, "own worker", err)
	defer owner.Release()
	_, err = store.ObserveWorkerRestartOutcome(owner, m.source.Target, &core.ManagedSessionSnapshot{
		WorkerBuild: fencedString(core.WorkerBuildID()),
		Operational: core.NewSharedSnapshot(core.RelayOperationalState{NativeSessionID: new("destination-thread"), LatestDigest: core.RelayEventGenesisDigest}),
	}, &store.ParkedMoveReceipt{MoveID: m.operation.OperationID, BootID: bootID, State: store.ParkedMoveApplied})
	fencedMustNoError(t, "observe ready destination", err)
	boot, err := store.LoadWorkerRestart(id)
	fencedMustNoError(t, "read settled boot", err)
	if op := fencedMustLoadMove(t); boot != nil || op.Phase != core.MovePhaseCompleted || !op.QueueAdmissionFinished {
		t.Fatalf("destination did not settle: Move %+v, boot %+v", op, boot)
	}
}
