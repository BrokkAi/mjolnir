// Test of mj-session-runtime/src/session_manager/tests.rs that exercises
// recovery.rs against the durable worker restart intent, in an isolated
// store.

//go:build unix

package sessionruntime

import (
	"context"
	"reflect"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func TestDurableWorkerRestartNeverKillsALiveReplacementAndFencesOldCompletion(t *testing.T) {
	skipRecoveryOnWindows(t)
	if !isolatedProjectionChild(t, "MJ_DURABLE_RESTART_TEST_CHILD") {
		return
	}
	ctx := context.Background()
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	RegisterLeasedRelaySession()
	state, err := store.LoadState()
	if err != nil {
		t.Fatal(err)
	}
	stored := state.Sessions.GetShared(core.LeasedRelaySession)
	if stored == nil {
		t.Fatal("the leased relay session is not registered")
	}
	record := *stored
	record.Target = smRecoverySourceTarget()
	record.State = core.SessionStateRunning
	prior := "prior-native"
	record.NativeSessionID = &prior
	if err := store.SaveSession(&record); err != nil {
		t.Fatal(err)
	}
	plan := probeAndRestartPlan()
	id := record.ID
	intent := store.WorkerRestartIntent{
		OperationID:  "replacement",
		Target:       smRecoverySourceTarget(),
		DesiredBuild: "new-build",
	}
	runBlocking := func(work func(ctx context.Context) error) error {
		_, err := store.WorkerTestRunBlocking(ctx, id, "test intent", core.ProcessExecutor{}, func(ctx context.Context) (struct{}, error) {
			return struct{}{}, work(ctx)
		})
		return err
	}
	mustRun := func(work func(ctx context.Context) error) {
		t.Helper()
		if err := runBlocking(work); err != nil {
			t.Fatal(err)
		}
	}
	mustRun(func(ctx context.Context) error { return store.BeginWorkerRestart(ctx, id, &intent) })
	swapping, awaiting := store.WorkerRestartPhaseSwapping, store.WorkerRestartPhaseAwaitingReadiness
	for _, phase := range []*store.WorkerRestartPhase{nil, &swapping, &awaiting} {
		if phase != nil {
			mustRun(func(ctx context.Context) error {
				return store.AdvanceWorkerRestart(ctx, id, intent.OperationID, *phase)
			})
		}
		executor := newRecordingProbeExecutor(true)
		outcome, err := RecoverWorkerControlled(ctx, plan, true, &id, executor)
		if err != nil {
			t.Fatal(err)
		}
		if outcome.Kind != WorkerRecoveryOutcomeKindStarting {
			t.Fatalf("outcome = %+v", outcome)
		}
		if got, want := executor.commands(), []string{"probe"}; !reflect.DeepEqual(got, want) {
			t.Fatalf("commands = %v, want %v", got, want)
		}
	}
	// An old attempt cannot erase a newer replacement's ownership.
	mustRun(func(ctx context.Context) error { return store.FinishWorkerRestart(ctx, id, "previous-attempt") })
	if got, err := store.LoadWorkerRestart(id); err != nil || !reflect.DeepEqual(got, &intent) {
		t.Fatalf("restart intent = %+v, %v; want %+v", got, err, intent)
	}
	executor := newRecordingProbeExecutor(false)
	outcome, err := RecoverWorkerControlled(ctx, plan, true, &id, executor)
	if err != nil {
		t.Fatal(err)
	}
	if outcome.Kind != WorkerRecoveryOutcomeKindRestartedDead {
		t.Fatalf("outcome = %+v", outcome)
	}
	if got, want := executor.commands(), []string{"probe", "restart"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("commands = %v, want %v", got, want)
	}
	stale := intent
	stale.Target = core.TargetLocatorLocalBare{WorkerRoot: "/another-worker"}
	if err := runBlocking(func(ctx context.Context) error { return store.BeginWorkerRestart(ctx, id, &stale) }); err == nil {
		t.Fatal("a restart on another target replaced the intent")
	}
	mustRun(func(ctx context.Context) error { return store.FinishWorkerRestart(ctx, id, intent.OperationID) })
	replacement, err := store.LoadWorkerRestart(id)
	if err != nil || replacement == nil {
		t.Fatalf("no replacement intent: %v, %v", replacement, err)
	}
	if replacement.OperationID == intent.OperationID {
		t.Fatalf("the replacement kept operation %s", replacement.OperationID)
	}
	if phase, err := store.WorkerRestartPhaseOf(id); err != nil || phase == nil || *phase != store.WorkerRestartPhaseAwaitingReadiness {
		t.Fatalf("phase = %v, %v", phase, err)
	}
	// Conditional claim cannot overwrite this boot, even on the same target.
	if err := runBlocking(func(ctx context.Context) error { return store.BeginWorkerRestart(ctx, id, &intent) }); err == nil {
		t.Fatal("a conditional claim overwrote the replacement's boot")
	}
	if got, err := store.LoadWorkerRestart(id); err != nil || !reflect.DeepEqual(got, replacement) {
		t.Fatalf("restart intent = %+v, %v; want %+v", got, err, replacement)
	}
	// A first hello without native readiness cannot complete the handoff.
	snapshot := *smViewAtOrdinal(0).Snapshot
	observer, err := store.WorkerTestObservation(ctx, id)
	if err != nil || observer == nil {
		t.Fatalf("no observer: %v, %v", observer, err)
	}
	if err := store.ObserveWorkerRestartOutcome(observer, record.Target, &snapshot); err != nil {
		t.Fatal(err)
	}
	if intent, err := store.LoadWorkerRestart(id); err != nil || intent == nil {
		t.Fatalf("the handoff completed on a first hello: %v, %v", intent, err)
	}
	observer.Release()
	operational := snapshot.Operational.IntoInner()
	operational.CheckpointOnly = true
	snapshot.Operational = core.NewSharedSnapshot(operational)
	checkpointOwner, err := store.WorkerTestPermit(ctx, id, "checkpoint")
	if err != nil || checkpointOwner == nil {
		t.Fatalf("no checkpoint owner: %v, %v", checkpointOwner, err)
	}
	// Even a nested observation cannot acquire an active owner's swap.
	nested, err := store.WorkerTestObservation(checkpointOwner.ScopeBlocking(ctx), id)
	if err != nil {
		t.Fatal(err)
	}
	if nested != nil {
		t.Fatal("a nested observation acquired an active owner's swap")
	}
	if intent, err := store.LoadWorkerRestart(id); err != nil || intent == nil {
		t.Fatalf("the intent is gone: %v, %v", intent, err)
	}
	checkpointOwner.Release()
	observer, err = store.WorkerTestObservation(ctx, id)
	if err != nil || observer == nil {
		t.Fatalf("no observer: %v, %v", observer, err)
	}
	operational = snapshot.Operational.IntoInner()
	replacementNative, unrelated := "replacement-native", "unrelated-native"
	operational.NativeSessionID = &replacementNative
	operational.ReplacedUnusedNativeSessionID = &unrelated
	snapshot.Operational = core.NewSharedSnapshot(operational)
	if err := store.ObserveWorkerRestartOutcome(observer, record.Target, &snapshot); err != nil {
		t.Fatal(err)
	}
	observer.Release()
	if intent, err := store.LoadWorkerRestart(id); err != nil || intent != nil {
		t.Fatalf("the intent survived the completed handoff: %v, %v", intent, err)
	}
	final, err := store.LoadSessionRecord(id)
	if err != nil || final == nil {
		t.Fatalf("no session record: %v, %v", final, err)
	}
	if final.NativeSessionID == nil || *final.NativeSessionID != "replacement-native" {
		t.Fatalf("native session = %v", final.NativeSessionID)
	}
}
