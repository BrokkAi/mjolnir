//go:build !windows

package controller

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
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
			_, err := c.restartWorkerAfterCheckoutRecovery(ctx, id, false, nil, executor, nil)
			result <- err
			return
		}
		swap, err := core.UpgradeActivityUnlessDraining(checkoutSwapLabel)
		if err == nil {
			_, err = c.repairExistingEnvironment(ctx, id, retainedWorkerReserved{v0: swap}, false, executor, nil, LifecycleWorker{})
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
	executor.testHandoff(t, func(ctx context.Context, admission *core.SessionAdmission) error {
		_, err := o.startWorker(ctx, &fixture.Controller, admission, id, executor, nil, core.WorkerRunModeCheckpointOnly, false, true)(ctx)
		return err
	})
}

func TestSuspendUpgradeControlInstallYieldsToHandoff(t *testing.T) {
	if !checkpointTestsInCloseCutChild(t, core.LateHarnessNotification) {
		return
	}
	installIsolatedWriter(t)
	const id = core.LatchRelaySession
	ctx := t.Context()
	controller, channels, handle := CloseCutControllerWith(t, ctx, core.SessionStateRunning, false)
	WaitUntilTheActorServesAgain(ctx, handle)
	defer shutdownLatchSessionManager(ctx, t, channels)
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
	executor := &suspendHandoffExecutor{CommandExecutor: newRestartCheckpointExecutor(t, true, ""), label: workerSwapPurposeSuspendUpgrade.swapAdmissionLabel()}
	executor.testHandoff(t, func(ctx context.Context, admission *core.SessionAdmission) error {
		return controller.upgradeSessionWorkerForSuspend(ctx, admission, id, executor, &channels.Control, false, func() {})(ctx)
	})
}

func (e *suspendHandoffExecutor) testHandoff(t *testing.T, run func(context.Context, *core.SessionAdmission) error) {
	t.Helper()
	const id = core.LatchRelaySession
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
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
