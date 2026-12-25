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
	// At the admission wait, the repair cannot advance until handoff closes
	// or expires. A single close attempt must succeed at this point.
	gate := core.UpgradeGate()
	if err := gate.WaitForResumableWaiterForTest(ctx); err != nil {
		t.Errorf("repair never waited for handoff: %v", err)
		gate.ExpireDrainForTest()
	} else if !gate.TryClose() {
		t.Errorf("handoff blocked by %v", gate.ActiveLabels())
		cancel()
		gate.ExpireDrainForTest()
	}
	select {
	case err := <-result:
		if t.Failed() {
			return
		}
		reason, _ := core.RefusalOf(err)
		code, _ := reason.Code()
		if code != core.HandoffRefusalCode {
			t.Fatalf("expected handoff refusal, got %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("repair did not return after handoff")
	}
}
