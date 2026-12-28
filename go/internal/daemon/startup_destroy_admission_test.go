package daemon

import (
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func TestStartupDestroyRecoveryRefusesDrainAtRegistration(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	workspace, err := store.CreateWorkspace("Destroy recovery")
	resumeMust(t, err)
	const id = "0123456789abcdef0123456789abcdef"
	session := runtimeTestSession(id, workspace.ID, core.SessionStateError)
	session.SetLastFailure(core.SessionFailureDestruction, "destroy failed")
	session.Target = core.TargetLocatorLocalBare{WorkerRoot: unstartedLocalBareRoot(id)}
	resumeSaveSession(t, &session)
	state := testRuntimeStateLoadingTheStore(t)

	// Preparation finished before the drain, and its watcher hasn't yet
	// canceled the context. Registration must check admission itself.
	gate := core.UpgradeGate()
	defer gate.ExpireDrainForTest()
	gate.BeginDraining()
	started, err := state.startDestroyIndexedTree(t.Context(), id, controller.BranchDispositionKeep,
		lifecycleKindForceDestroy, id, destroyRequestRecovery, nil, nil)
	if err == nil {
		_, result := waitStartedLifecycle(t.Context(), started)
		t.Fatalf("destroy recovery registered during drain and finished with %v", result)
	}
	if !isUpgradeHandoffRefusal(err) {
		t.Fatalf("want handoff refusal, got %v", err)
	}
	if labels := gate.ActiveLabels(); len(labels) != 0 {
		t.Fatalf("refused recovery still holds admission: %v", labels)
	}
	if record := resumeDurableRecord(t, id); record == nil || !isInterruptedDestroy(record) {
		t.Fatalf("refused recovery changed the interrupted destroy: %+v", record)
	}

	gate.ExpireDrainForTest()
	// A drain can also begin after the first hold but before the lifecycle
	// registers. Exercise that decision with preparation already finished.
	lifecycleAdmissionPassStarted = func(string) { gate.BeginDraining() }
	started, err = state.startDestroyIndexedTree(t.Context(), id, controller.BranchDispositionKeep,
		lifecycleKindForceDestroy, id, destroyRequestRecovery, nil, nil)
	lifecycleAdmissionPassStarted = nil
	if err == nil {
		_, result := waitStartedLifecycle(t.Context(), started)
		t.Fatalf("recovery registered after a drain between holds and finished with %v", result)
	}
	if !isUpgradeHandoffRefusal(err) || len(gate.ActiveLabels()) != 0 {
		t.Fatalf("between holds: error %v, blockers %v", err, gate.ActiveLabels())
	}
	gate.ExpireDrainForTest()
	skipped, err := state.recoverDestruction(t.Context(), id, nil)
	resumeMust(t, err)
	if skipped {
		t.Fatal("recovery skipped the pending destroy after the lapse")
	}
	if record := resumeDurableRecord(t, id); record != nil {
		t.Fatalf("retry left the session: %+v", record)
	}
}
