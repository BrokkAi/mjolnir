//go:build !windows

package controller

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime/debug"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
)

const checkoutSwapLabel = "resume checkout worker swap"

type checkoutHandoffExecutor struct {
	*RecordingProcessExecutor
	drain sync.Once
}

func (e *checkoutHandoffExecutor) drainDuringSwap() {
	if slices.Contains(core.UpgradeActiveLabels(), checkoutSwapLabel) {
		e.drain.Do(core.UpgradeGate().BeginDraining)
	}
}

func (e *checkoutHandoffExecutor) BeginResumableWork() error {
	e.drainDuringSwap()
	return nil
}

func (e *checkoutHandoffExecutor) EndResumableWork(label string) error {
	e.drainDuringSwap()
	work, err := core.UpgradeGate().EnterAfterDraining(label)
	work.Release()
	return err
}

func TestCheckoutRestartYieldsToHandoff(t *testing.T) {
	testCheckoutHandoff(t, true)
}

func TestReservedRepairYieldsToHandoff(t *testing.T) {
	testCheckoutHandoff(t, false)
}

// A handoff that drains while the checkout repair holds its worker swap must
// be able to close: the repair gives the swap up before it waits for
// admission. The in-place fixture's local bare worker does not run on
// Windows, hence the build tag.
func testCheckoutHandoff(t *testing.T, restart bool) {
	// Closing the process gate is permanent. Run with a private gate and store.
	if !stagedIsolated(t) {
		return
	}
	installIsolatedWriter(t)
	fixture := TestFixturesInPlaceFixture(core.HarnessKindClaude, core.HarnessKindClaude)
	defer fixture.Drop()
	c := &fixture.Controller
	const id = core.LatchRelaySession
	c.State.Sessions.GetMut(id).NativeSessionID = ctlStr("missing")
	requireNoError(t, os.RemoveAll(filepath.Join(fixture.WorkerRoot, "profile")))
	if restart {
		stagedInstallLatchRelayProxy(t, fixture.WorkerRoot, worker.SeedSourceRelay(fixture.WorkerRoot))
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	executor := &checkoutHandoffExecutor{RecordingProcessExecutor: stagedMoveExecutor()}
	result := make(chan error, 1)
	go func() {
		if restart {
			_, err := c.restartWorkerAfterCheckoutRecovery(ctx, id, resumeRepair{}, nil, executor)
			result <- err
			return
		}
		swap, err := core.UpgradeActivityUnlessDraining(checkoutSwapLabel)
		if err == nil {
			_, err = c.repairExistingEnvironment(ctx, id, retainedWorkerReserved{v0: swap}, resumeRepair{}, executor, LifecycleWorker{}, nil)
		}
		result <- err
	}()
	requireHandoff(t, ctx, cancel, result)
}

func requireHandoff(t *testing.T, ctx context.Context, cancel context.CancelFunc, result <-chan error) {
	t.Helper()
	// At the admission wait, the repair cannot advance until handoff closes
	// or expires. A single close attempt must succeed at this point.
	gate := core.UpgradeGate()
	if err := gate.WaitForResumableWaiterForTest(ctx); err != nil {
		t.Errorf("operation never waited for handoff: %v", err)
		gate.ExpireDrainForTest()
	} else if !gate.TryClose() {
		t.Errorf("handoff blocked by %v", gate.ActiveLabels())
		cancel()
		gate.ExpireDrainForTest()
	}
	select {
	case err := <-result:
		if t.Failed() {
			t.Logf("operation returned %v", err)
			return
		}
		reason, _ := core.RefusalOf(err)
		code, _ := reason.Code()
		if code != core.HandoffRefusalCode {
			t.Fatalf("expected handoff refusal, got %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("operation did not return after handoff")
	}
}

// Model the admission slot of a sub-agent suspend. Staging a control
// worker yields admission only when the lifecycle still owns the slot.
type suspendHandoffExecutor struct {
	core.CommandExecutor
	label       string
	slot        *core.UpgradeWork
	interrupted bool
	attempted   bool
}

func (e *suspendHandoffExecutor) BeginResumableWork() error {
	e.slot.Release()
	e.slot = nil
	return nil
}

func (e *suspendHandoffExecutor) YieldAdmissionIfResumable() bool {
	if e.slot == nil {
		return false
	}
	return e.BeginResumableWork() == nil
}

func (e *suspendHandoffExecutor) EndResumableWork(label string) error {
	work, err := core.UpgradeGate().EnterAfterDraining(label)
	if err != nil {
		e.interrupted = true
		return err
	}
	e.slot.Release()
	e.slot = work
	return nil
}

func (e *suspendHandoffExecutor) ShutdownInterrupted() bool { return e.interrupted }

func (e *suspendHandoffExecutor) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	if command.Purpose == "stop Mjolnir worker daemon" && slices.Contains(core.UpgradeActiveLabels(), e.label) {
		if !e.attempted {
			e.attempted = true
			core.UpgradeGate().BeginDraining()
			return core.CommandOutput{Status: targets.WorkerControlUnstagedStatus}, nil
		}
		// Fail the retry so the test needs no replacement process.
		return core.CommandOutput{Status: 1}, nil
	}
	return e.CommandExecutor.Execute(command)
}

func TestSuspendWorkerControlInstallYieldsToHandoff(t *testing.T) {
	if !stagedIsolated(t) {
		return
	}
	installIsolatedWriter(t)
	fixture := TestFixturesInPlaceFixture(core.HarnessKindClaude, core.HarnessKindClaude)
	defer fixture.Drop()
	const id = core.LatchRelaySession
	o := originDeltaSuspend{sessionID: id, backend: core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: fixture.WorkerRoot}, root: fixture.WorkerRoot}
	executor := &suspendHandoffExecutor{CommandExecutor: stagedMoveExecutor(), label: startWorkerLabel}
	executor.testHandoff(t, t.Context(), func(ctx context.Context, admission *core.SessionAdmission) error {
		_, err := o.startWorker(ctx, &fixture.Controller, admission, id, executor, nil, core.WorkerRunModeCheckpointOnly, false, true)(ctx)
		return err
	})
}

func TestSuspendUpgradeControlInstallYieldsToHandoff(t *testing.T) {
	if !checkpointTestsInCloseCutChild(t, core.LateHarnessNotification) {
		return
	}
	controller, channels := suspendUpgradeFixture(t)
	const id = core.LatchRelaySession
	executor := &suspendHandoffExecutor{CommandExecutor: newRestartCheckpointExecutor(), label: workerSwapPurposeSuspendUpgrade.swapAdmissionLabel()}
	ctx := WithCheckpointWorker(t.Context(), id, preparedRestart(t, t.Context(), controller, executor).Prepared)
	executor.testHandoff(t, ctx, func(ctx context.Context, admission *core.SessionAdmission) error {
		return controller.upgradeSessionWorkerForSuspend(ctx, admission, id, executor, &channels.Control, nil, false, func() {})(ctx)
	})
}

func suspendUpgradeFixture(t *testing.T) (*Controller, *sessionruntime.SessionManagerChannels) {
	t.Helper()
	installIsolatedWriter(t)
	const id = core.LatchRelaySession
	ctx := t.Context()
	controller, channels, handle := CloseCutControllerWith(t, ctx, core.SessionStateRunning, false)
	WaitUntilTheActorServesAgain(ctx, handle)
	t.Cleanup(func() { shutdownLatchSessionManager(context.Background(), t, channels) })
	// This fixture has no daemon consuming session updates. Release their
	// admissions so only the suspend can block handoff.
	channels.Updates.Wake.Close()
	for {
		if _, ok := channels.Updates.PopPending(); !ok {
			break
		}
	}
	projectDirectory := filepath.Join(os.Getenv("MJ_DATA_DIR"), "project")
	requireNoError(t, os.MkdirAll(projectDirectory, 0o777))
	session := controller.State.Sessions.GetMut(id)
	session.ProjectDirectory = &projectDirectory
	requireNoError(t, store.SaveSession(session))
	return &controller, channels
}

type readinessHandoffExecutor struct {
	*suspendHandoffExecutor
	swapLabel   string
	operationID string
	closed      bool
}

// ConnectStartedWorker checks for cancellation after the durable launch.
// Close admission there and let the replacement finish reporting readiness.
func (e *readinessHandoffExecutor) CancellationRequested() bool {
	if e.operationID != "" && e.slot == nil && !e.attempted && !slices.Contains(core.UpgradeActiveLabels(), e.swapLabel) {
		e.attempted = true
		gate := core.UpgradeGate()
		gate.BeginDraining()
		e.closed = gate.TryClose()
		if !e.closed {
			gate.ExpireDrainForTest()
		}
	}
	return false
}

func TestSuspendUpgradeDoesNotPublishAfterHandoffCloses(t *testing.T) {
	testReadinessHandoff(t, true, true, func(f readinessFixture) error {
		f.executor.swapLabel = workerSwapPurposeSuspendUpgrade.swapAdmissionLabel()
		return f.controller.upgradeSessionWorkerForSuspend(f.ctx, f.admission, f.id, f.executor, &f.channels.Control, nil, false, func() {
			f.executor.operationID = f.owner.BootID()
		})(f.ctx)
	})
}

// The managed clone suspend's worker start takes the worker swap as its only
// admission and waits for readiness after releasing it.
func TestSuspendWorkerStartDoesNotRetireRestartAfterHandoffCloses(t *testing.T) {
	testSuspendWorkerStartReadiness(t, true)
}

// Control: with the gate open, the same start retires its restart intent
// once it has lifecycle admission again.
func TestSuspendWorkerStartRetiresRestartWhenAdmitted(t *testing.T) {
	testSuspendWorkerStartReadiness(t, false)
}

func testSuspendWorkerStartReadiness(t *testing.T, closeGate bool) {
	testReadinessHandoff(t, closeGate, false, func(f readinessFixture) error {
		backend, root, err := f.controller.workerPlacement(f.ctx, f.id)
		requireNoError(t, err)
		o := originDeltaSuspend{sessionID: f.id, backend: backend, root: root}
		f.executor.swapLabel = startWorkerLabel
		if closeGate {
			f.executor.operationID = f.owner.BootID()
		}
		lease, err := o.startWorker(f.ctx, f.controller, f.admission, f.id, f.executor, &f.channels.Control, core.WorkerRunModeHarness, false, true)(f.ctx)
		if lease != nil {
			controllerRelayLeaseRelease(lease)
		}
		return err
	})
}

func TestSuspendReattachDoesNotRetireRestartAfterHandoffCloses(t *testing.T) {
	testReadinessHandoff(t, true, false, func(f readinessFixture) error {
		backend, root, err := f.controller.workerPlacement(f.ctx, f.id)
		requireNoError(t, err)
		f.retainWorker(t, root)
		launch, err := f.controller.currentWorkerLaunchConfig(f.id, &backend)
		requireNoError(t, err)
		requireNoError(t, launch.Write(filepath.Join(root, core.CurrentWorkerSettingsName(false))))
		o := originDeltaSuspend{sessionID: f.id, backend: backend, root: root}
		_, err = o.startWorker(f.ctx, f.controller, f.admission, f.id, f.executor, nil, core.WorkerRunModeHarness, true, false)(f.ctx)
		return err
	})
}

// Resume repair yields admission before observing a live retained worker and
// readmits only to publish it.
func TestResumeRepairDoesNotRetireRestartAfterHandoffCloses(t *testing.T) {
	testReadinessHandoff(t, true, false, func(f readinessFixture) error {
		_, root, err := f.controller.workerPlacement(f.ctx, f.id)
		requireNoError(t, err)
		f.retainWorker(t, root)
		original := "worker exited unexpectedly"
		f.before.State = core.SessionStateError
		f.before.LastError = &original
		requireNoError(t, store.SaveLifecycleSession(f.before))
		_, err = f.controller.repairExistingEnvironment(f.ctx, f.id, retainedWorkerLive{}, resumeRepair{}, f.executor, LifecycleWorker{}, nil)
		after, loadErr := store.LoadSessionRecord(f.id)
		requireNoError(t, loadErr)
		if !optionalStringsEqual(after.LastError, f.before.LastError) || after.State != f.before.State || after.UpdatedAt != f.before.UpdatedAt {
			t.Errorf("handoff changed repair record to state=%v updated=%s error=%q", after.State, after.UpdatedAt, optionalString(after.LastError))
		}
		return err
	})
}

type readinessFixture struct {
	ctx        context.Context
	id         string
	controller *Controller
	channels   *sessionruntime.SessionManagerChannels
	admission  *core.SessionAdmission
	owner      *store.WorkerPermit
	executor   *readinessHandoffExecutor
	before     *core.SessionRecord
	script     string
}

func (f readinessFixture) retainWorker(t *testing.T, root string) {
	t.Helper()
	// A live worker that a launch left awaiting readiness.
	requireNoError(t, os.MkdirAll(root, 0o700))
	requireNoError(t, os.WriteFile(filepath.Join(root, "hel"), []byte(f.script), 0o700))
	requireNoError(t, f.owner.BeginRestart(f.ctx, f.before.Target, ""))
	f.executor.operationID = f.owner.BootID()
	requireNoError(t, store.AdvanceWorkerRestart(f.ctx, f.id, f.executor.operationID, store.WorkerRestartPhaseSwapping))
	requireNoError(t, store.AdvanceWorkerRestart(f.ctx, f.id, f.executor.operationID, store.WorkerRestartPhaseAwaitingReadiness))
}

// testReadinessHandoff runs a worker start whose readiness wait holds no
// admission. With closeGate, the executor closes the gate during that wait,
// and the start must end interrupted for shutdown with its restart intent
// pending and its native session unchanged. Without it, the start must
// succeed and retire the intent.
func testReadinessHandoff(t *testing.T, closeGate, prepareUpgrade bool, run func(readinessFixture) error) {
	if !checkpointTestsInCloseCutChild(t, core.LateHarnessNotification) {
		return
	}
	// shutdownLatchSessionManager waits for every relay proxy to exit. GC
	// could close a leaked connection before that check.
	previous := debug.SetGCPercent(-1)
	t.Cleanup(func() { debug.SetGCPercent(previous) })
	controller, channels := suspendUpgradeFixture(t)
	const id = core.LatchRelaySession
	script := installLatchRestartWorker(t)
	ctx := t.Context()
	fence := newFenceFixtureExecutor(t, newRestartCheckpointExecutor())
	fence.publishFiles = true
	executor := &readinessHandoffExecutor{suspendHandoffExecutor: &suspendHandoffExecutor{CommandExecutor: fence}}
	if prepareUpgrade {
		ctx = WithCheckpointWorker(ctx, id, preparedRestart(t, ctx, controller, executor).Prepared)
	}
	admission := store.SessionAdmission(id)
	owner, err := store.WorkerPermitAcquire(ctx, id, &admission)
	requireNoError(t, err)
	defer owner.Release()
	requireNoError(t, executor.EndResumableWork("suspend"))
	requireNoError(t, store.AdoptNativeSessionID(id, "previous"))
	before, err := store.LoadSessionRecord(id)
	requireNoError(t, err)
	err = run(readinessFixture{
		ctx: owner.Scope(ctx), id: id, controller: controller, channels: channels, admission: &admission,
		owner: owner, executor: executor, before: before, script: script,
	})
	pending, loadErr := store.LoadWorkerRestart(id)
	requireNoError(t, loadErr)
	if !closeGate {
		if err != nil || executor.closed {
			t.Fatalf("closed=%v err=%v", executor.closed, err)
		}
		if pending != nil {
			t.Errorf("restart intent %s still pending after an admitted start", pending.OperationID)
		}
		return
	}
	reason, _ := core.RefusalOf(err)
	code, _ := reason.Code()
	if !executor.closed || code != core.HandoffRefusalCode || !executor.ShutdownInterrupted() {
		t.Fatalf("closed=%v interrupted=%v err=%v", executor.closed, executor.ShutdownInterrupted(), err)
	}
	if pending == nil || pending.OperationID != executor.operationID {
		t.Errorf("expected pending restart %s, got %+v", executor.operationID, pending)
	}
	after, err := store.LoadSessionRecord(id)
	requireNoError(t, err)
	if !optionalStringsEqual(before.NativeSessionID, after.NativeSessionID) {
		t.Errorf("adopted native session %v after handoff", optionalString(after.NativeSessionID))
	}
}

func (e *suspendHandoffExecutor) testHandoff(t *testing.T, ctx context.Context, run func(context.Context, *core.SessionAdmission) error) {
	t.Helper()
	const id = core.LatchRelaySession
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	admission := store.SessionAdmission(id)
	owner, err := store.WorkerPermitAcquire(ctx, id, &admission)
	requireNoError(t, err)
	defer owner.Release()
	requireNoError(t, e.EndResumableWork("suspend"))
	result := make(chan error, 1)
	go func() { result <- run(owner.Scope(ctx), &admission) }()
	requireHandoff(t, ctx, cancel, result)
	if !t.Failed() && !e.ShutdownInterrupted() {
		t.Fatal("suspend was not interrupted for shutdown")
	}
}

func installLatchRestartWorker(t *testing.T) string {
	t.Helper()
	data := os.Getenv("MJ_DATA_DIR")
	t.Setenv(core.LatchRelayMaxProtocol, fmt.Sprint(core.RelayProtocolVersion))
	source := filepath.Join(data, "worker-source")
	// The latch relay models an old worker and omits worker_build. Give its
	// hello the installed identity while keeping the original journal.
	script := fmt.Sprintf(`#!/bin/sh
# %s
case "$1 $2" in
"worker proxy")
    %s | {
        IFS= read -r hello || exit 1
        printf '%%s\n' "$hello" | sed 's/"relay_version":/"worker_build":"%s","relay_version":/'
        cat
    };;
"worker liveness") echo alive;;
esac
`, core.WorkerBuildStamp(), LatchRelayProxyCommand(filepath.Join(data, "relay")), core.WorkerBuildID())
	requireNoError(t, os.WriteFile(source, []byte(script), 0o700))
	t.Setenv("MJ_WORKER_BINARY", source)
	return script
}
