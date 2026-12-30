// Port of the first half of `mod staged_in_place_tests` in
// mj-controller/src/controller/move_session/tests.rs (the tests from
// `cancelled_unfenced_move_recovery_resolves_without_a_worker` through
// `repair_releases_settled_failed_hold_but_keeps_unsettled_started_hold`);
// the helpers they share are in
// controller_move_session_tests_staged_helpers_test.go.
//
// The Rust module is `#[cfg(unix)]`: each test skips on Windows.

package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"runtime/debug"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
)

// tbLoadMove is `load_move_operation(LATCH_RELAY_SESSION).unwrap().unwrap()`.
func tbLoadMove(t *testing.T) *core.MoveOperation {
	t.Helper()
	operation, err := store.LoadMoveOperation(core.LatchRelaySession)
	requireNoError(t, err)
	if operation == nil {
		t.Fatal("the session has no Move row")
	}
	return operation
}

// tbLoadSession is `load_session_record(LATCH_RELAY_SESSION).unwrap().unwrap()`.
func tbLoadSession(t *testing.T) *core.SessionRecord {
	t.Helper()
	session, err := store.LoadSessionRecord(core.LatchRelaySession)
	requireNoError(t, err)
	if session == nil {
		t.Fatal("the session record is gone")
	}
	return session
}

// tbReadFile is `fs::read(path).unwrap()`.
func tbReadFile(t *testing.T, path string) []byte {
	t.Helper()
	contents, err := os.ReadFile(path)
	requireNoError(t, err)
	return contents
}

// tbRelayHold is the in-place Move hold of the relay under relayRoot:
// `read_relay_snapshot(&relay_root).unwrap().operational_state().in_place_move_hold`.
func tbRelayHold(t *testing.T, relayRoot string) *core.InPlaceMoveHold {
	t.Helper()
	snapshot, err := worker.ReadRelaySnapshot(relayRoot)
	requireNoError(t, err)
	return snapshot.OperationalState().InPlaceMoveHold
}

// tbRelayStoreID is the store id of the relay under relayRoot:
// `DurableRelay::open(&relay_root, LATCH_RELAY_SESSION, "1.0.0").unwrap()
// .operational_state().store_id`. Rust drops the opened relay at once, which
// closes its database.
func tbRelayStoreID(t *testing.T, relayRoot string) *string {
	t.Helper()
	relay, err := worker.DurableRelayOpen(relayRoot, core.LatchRelaySession, "1.0.0")
	requireNoError(t, err)
	defer relay.Shutdown()
	storeID := relay.OperationalState().StoreID
	if storeID == nil {
		return nil
	}
	copied := *storeID
	return &copied
}

// tbIsResolvedReconciliation reports whether outcome is `Resolved { .. }`.
func tbIsResolvedReconciliation(outcome InPlaceMoveReconciliation) bool {
	_, resolved := outcome.(InPlaceMoveReconciliationResolved)
	return resolved
}

// Hard-won: #1709: Cancelled unfenced in-place Move stayed unresolved forever and blocked sub-agent close and parent handback
func TestCancelledUnfencedMoveRecoveryResolvesWithoutAWorker(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !stagedIsolated(t) {
		return
	}
	installIsolatedWriter(t)
	fixture := TestFixturesInPlaceFixture(core.HarnessKindClaude, core.HarnessKindClaude)
	defer fixture.Drop()
	session := fixture.Controller.State.Sessions.GetMut(core.LatchRelaySession)
	session.State = core.SessionStateClosing
	requireNoError(t, store.SaveLifecycleSession(session))
	operation := InPlaceOperation(&fixture.Controller, InPlaceDestinationProfile)
	operation.Phase = core.MovePhaseCancelled
	operation.CancellationRequested = true
	requireNoError(t, store.SaveMoveOperation(&operation))

	ctx := context.Background()
	channels, err := sessionruntime.SpawnSessionManager(ctx)
	requireNoError(t, err)
	admission := store.SessionAdmission(core.LatchRelaySession)
	defer admission.Release()
	executor := stagedMoveExecutor()
	executor.TestLiveness = ctlStr("dead")
	originalLaunch := tbReadFile(t, filepath.Join(fixture.WorkerRoot, "launch.json"))
	outcome, err := fixture.Controller.RecoverMoveManagedControlled(ctx, &admission, operation, executor, &channels.Control, LifecycleWorker{})
	requireNoError(t, err)
	if outcome.Outcome != "cancelled" {
		t.Fatalf("outcome = %q", outcome.Outcome)
	}
	saved := tbLoadMove(t)
	if !saved.IsResolved() {
		t.Fatal("the cancelled Move stayed unresolved")
	}
	recorded := tbLoadSession(t)
	if recorded.State != core.SessionStateError {
		t.Fatalf("state = %v", recorded.State)
	}
	if recorded.Target == nil {
		t.Fatal("the session lost its target")
	}
	if saved.Error == nil || !strings.Contains(*saved.Error, "before holding dispatch") {
		t.Fatalf("error = %v", saved.Error)
	}
	for _, purpose := range executor.Purposes() {
		if !strings.Contains(purpose, "liveness") && purpose != "read worker launch state" {
			t.Fatalf("a command other than the liveness probe ran: %q", purpose)
		}
	}
	if !bytes.Equal(tbReadFile(t, filepath.Join(fixture.WorkerRoot, "launch.json")), originalLaunch) {
		t.Fatal("launch.json changed")
	}
	shutdownLatchSessionManager(ctx, t, channels)
}

// Hard-won: #1709: a crash after Move resolution could close an unconsented source.
func TestUnfencedCancelReconciliationAtomicallyFailsUnconsentedClosing(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !stagedIsolated(t) {
		return
	}
	installIsolatedWriter(t)
	fixture := TestFixturesInPlaceFixture(core.HarnessKindClaude, core.HarnessKindClaude)
	defer fixture.Drop()
	session := fixture.Controller.State.Sessions.GetMut(core.LatchRelaySession)
	session.State = core.SessionStateClosing
	requireNoError(t, store.SaveLifecycleSession(session))
	operation := InPlaceOperation(&fixture.Controller, InPlaceDestinationProfile)
	operation.Phase = core.MovePhaseCancelled
	operation.CancellationRequested = true
	requireNoError(t, store.SaveMoveOperation(&operation))

	ctx := context.Background()
	channels, err := sessionruntime.SpawnSessionManager(ctx)
	requireNoError(t, err)
	admission := store.SessionAdmission(core.LatchRelaySession)
	defer admission.Release()
	executor := stagedMoveExecutor()
	executor.TestLiveness = ctlStr("dead")
	outcome, err := fixture.Controller.ReconcileCancelledInPlaceMove(ctx, &admission, &operation, executor, &channels.Control, false)
	requireNoError(t, err)
	if !tbIsResolvedReconciliation(outcome) {
		t.Fatalf("outcome = %#v", outcome)
	}
	if !tbLoadMove(t).IsResolved() {
		t.Fatal("the Move stayed unresolved")
	}
	saved := tbLoadSession(t)
	if saved.State != core.SessionStateError {
		t.Fatalf("saved state = %v", saved.State)
	}
	if saved.Target == nil {
		t.Fatal("the session lost its target")
	}
	if state := fixture.Controller.State.Sessions.Index(core.LatchRelaySession).State; state != core.SessionStateError {
		t.Fatalf("controller state = %v", state)
	}
	shutdownLatchSessionManager(ctx, t, channels)
}

// Hard-won: #1709: a pending reload could start a harness during checkpoint-only recovery.
func TestFencedDeadWorkerWithPendingReloadRefusesCheckpointOnlyReopen(t *testing.T) {
	testDeadWorkerPendingReloadRefusesReopen(t, true)
}

func TestLegacyDeadWorkerWithPendingReloadRefusesCheckpointOnlyReopen(t *testing.T) {
	testDeadWorkerPendingReloadRefusesReopen(t, false)
}

func testDeadWorkerPendingReloadRefusesReopen(t *testing.T, fenced bool) {
	skipLocalBareOnWindows(t)
	if !stagedIsolated(t) {
		return
	}
	installIsolatedWriter(t)
	fixture := TestFixturesInPlaceFixture(core.HarnessKindClaude, core.HarnessKindClaude)
	defer fixture.Drop()
	operation := InPlaceOperation(&fixture.Controller, InPlaceDestinationProfile)
	operation.Phase = core.MovePhaseCancelled
	operation.CancellationRequested = true
	operation.InPlaceState.FenceDispatch("store")
	requireNoError(t, store.SaveMoveOperation(&operation))
	originalLaunch := tbReadFile(t, filepath.Join(fixture.WorkerRoot, "launch.json"))
	pending := core.PendingInPlaceReload{
		OperationID:     "other-move",
		ExpectedStoreID: "store",
		CandidateID:     "candidate",
		GitSetupName:    nil,
	}
	marker := core.PendingReloadFile
	if fenced {
		marker = core.FencedPendingReloadFile
		requireNoError(t, os.WriteFile(filepath.Join(fixture.WorkerRoot, worker.WorkerLaunchStateFile), []byte(`{"revision":1,"state":"accepted"}`), 0o600))
	}
	pendingPath := filepath.Join(fixture.WorkerRoot, marker)

	ctx := context.Background()
	channels, err := sessionruntime.SpawnSessionManager(ctx)
	requireNoError(t, err)
	admission := store.SessionAdmission(core.LatchRelaySession)
	defer admission.Release()
	executor := stagedMoveExecutor()
	executor.TestLiveness = ctlStr("dead")
	encoded, err := core.SerdeJSON(pending)
	requireNoError(t, err)
	for _, content := range [][]byte{encoded, []byte("invalid json")} {
		requireNoError(t, os.WriteFile(pendingPath, content, 0o666))
		outcome, err := fixture.Controller.ReconcileCancelledInPlaceMove(ctx, &admission, &operation, executor, &channels.Control, true)
		requireNoError(t, err)
		repair, needsRepair := outcome.(InPlaceMoveReconciliationNeedsRepair)
		if !needsRepair || repair.Value != sessiontypes.LifecycleFailureReasonUnsealedMoveSource {
			t.Fatalf("outcome = %#v", outcome)
		}
		if tbLoadMove(t).IsResolved() {
			t.Fatal("the Move was resolved")
		}
		if !bytes.Equal(tbReadFile(t, filepath.Join(fixture.WorkerRoot, "launch.json")), originalLaunch) {
			t.Fatal("launch.json changed")
		}
	}
	for _, purpose := range executor.Purposes() {
		if !strings.Contains(purpose, "liveness") && purpose != "read worker launch state" {
			t.Fatalf("a command other than the liveness probe ran: %q", purpose)
		}
	}
	shutdownLatchSessionManager(ctx, t, channels)
}

// Hard-won: #1724: a prior completed Move's receipt in launch.json blocked closing a dead worker during a later Move.
func TestFencedDeadWorkerPreservesPriorMoveReceiptOnCheckpointOnlyReopen(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !stagedIsolated(t) {
		return
	}
	installIsolatedWriter(t)
	fixture := TestFixturesInPlaceFixture(core.HarnessKindClaude, core.HarnessKindClaude)
	defer fixture.Drop()
	operation := InPlaceOperation(&fixture.Controller, InPlaceDestinationProfile)
	operation.Phase = core.MovePhaseCancelled
	operation.CancellationRequested = true
	operation.InPlaceState.FenceDispatch("store")
	requireNoError(t, store.SaveMoveOperation(&operation))
	enableFencedWorkerFixture(t)
	path := filepath.Join(fixture.WorkerRoot, core.FencedWorkerSettingsFile)
	requireNoError(t, os.WriteFile(filepath.Join(fixture.WorkerRoot, core.WorkerLaunchStateFile), []byte(`{"revision":1,"state":"pending","operation_id":"previous","build_id":"fixture","boot_inputs":"boot.json","included_reload_id":"prior-move"}`), 0600))
	candidate := filepath.Join(fixture.WorkerRoot, core.FencedReloadCandidatesDir, "candidate")
	requireNoError(t, os.MkdirAll(candidate, 0700))
	marker, err := core.SerdeJSON(core.PendingInPlaceReload{OperationID: "prior-move", CandidateID: "candidate"})
	requireNoError(t, err)
	requireNoError(t, os.WriteFile(filepath.Join(fixture.WorkerRoot, core.FencedPendingReloadFile), marker, 0600))
	result, err := worker.FinishCutover(fixture.WorkerRoot)
	requireNoError(t, err)
	if result != worker.LaunchPublished {
		t.Fatalf("settle = %s", result)
	}
	owner, err := worker.WorkerRootOwnerAcquire(fixture.WorkerRoot)
	requireNoError(t, err)
	result, err = owner.AcceptLaunch(1, "previous", "fixture", "boot.json")
	requireNoError(t, err)
	owner.Release()
	if result != worker.LaunchDidAccept {
		t.Fatalf("accept = %s", result)
	}
	legacy := filepath.Join(fixture.WorkerRoot, "launch.json")
	requireNoError(t, os.WriteFile(path, tbReadFile(t, legacy), 0o666))
	launch, err := core.WorkerLaunchConfigRead(path)
	requireNoError(t, err)
	launch.AcceptedReloadOperationID = ctlStr("prior-move")
	if launch.Environment == nil {
		launch.Environment = map[string]string{}
	}
	launch.Environment["AWS_PROFILE"] = "prior-aws"
	requireNoError(t, launch.Write(path))

	ctx := context.Background()
	channels, err := sessionruntime.SpawnSessionManager(ctx)
	requireNoError(t, err)
	executor := stagedMoveExecutor()
	prepared := fixture.Controller.PrepareCheckpointWorker(core.LatchRelaySession, &operation.OperationID, nil, executor)
	if prepared == nil {
		t.Fatal("missing checkpoint worker for cancelled fenced Move")
	}
	defer prepared.Close()
	requireNoError(t, prepared.Err)
	ctx = WithCheckpointWorker(ctx, core.LatchRelaySession, prepared)
	admission := store.SessionAdmission(core.LatchRelaySession)
	defer admission.Release()
	executor.TestLiveness = ctlStr("dead")
	executor.FailPurpose = ctlStr("start detached Mjolnir worker")
	_, err = fixture.Controller.ReconcileCancelledInPlaceMove(ctx, &admission, &operation, executor, &channels.Control, true)
	requireNoError(t, err)
	reopened, err := core.WorkerLaunchConfigRead(path)
	requireNoError(t, err)
	if reopened.RunMode != core.WorkerRunModeCheckpointOnly {
		t.Fatalf("run mode = %v", reopened.RunMode)
	}
	if reopened.AcceptedReloadOperationID == nil || *reopened.AcceptedReloadOperationID != "prior-move" {
		t.Fatalf("accepted reload operation = %v", reopened.AcceptedReloadOperationID)
	}
	if profile, found := reopened.Environment["AWS_PROFILE"]; !found || profile != "prior-aws" {
		t.Fatalf("AWS_PROFILE = %q (found %v)", profile, found)
	}
	shutdownLatchSessionManager(ctx, t, channels)
}

// Hard-won: #1709: an interrupted unfenced Move left live subagent admission closed.
func TestCancelledUnfencedMoveReopensLiveSubagentAdmission(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !stagedIsolated(t) {
		return
	}
	installIsolatedWriter(t)
	fixture := TestFixturesInPlaceFixture(core.HarnessKindClaude, core.HarnessKindClaude)
	defer fixture.Drop()
	if !fixture.Controller.SourceHasRequestQueue(core.LatchRelaySession) {
		t.Fatal("the source has no request queue")
	}
	relayRoot := worker.SeedSourceRelay(fixture.WorkerRoot)
	queue := filepath.Join(fixture.WorkerRoot, "subagents.json")
	requireNoError(t, os.WriteFile(queue, []byte(`{"requests":{},"results":{},"mutating_admission_open":false}`), 0o666))
	operation := InPlaceOperation(&fixture.Controller, InPlaceDestinationProfile)
	operation.Phase = core.MovePhaseCancelled
	operation.CancellationRequested = true
	requireNoError(t, store.SaveMoveOperation(&operation))

	ctx := context.Background()
	channels := StartSourceRelayManager(ctx, relayRoot)
	admission := store.SessionAdmission(core.LatchRelaySession)
	defer admission.Release()
	outcome, err := fixture.Controller.ReconcileCancelledInPlaceMove(ctx, &admission, &operation, stagedMoveExecutor(), &channels.Control, false)
	requireNoError(t, err)
	if !tbIsResolvedReconciliation(outcome) {
		t.Fatalf("outcome = %#v", outcome)
	}
	var recorded map[string]any
	requireNoError(t, json.Unmarshal(tbReadFile(t, queue), &recorded))
	if recorded["mutating_admission_open"] != true {
		t.Fatalf("mutating_admission_open = %v", recorded["mutating_admission_open"])
	}
	if !tbLoadMove(t).IsResolved() {
		t.Fatal("the Move stayed unresolved")
	}
	shutdownLatchSessionManager(ctx, t, channels)
}

// Hard-won: #1709: resolving without reconnecting an alive worker stranded its admission.
func TestCancelledUnfencedMoveAliveUnreachableKeepsMoveUnresolved(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !stagedIsolated(t) {
		return
	}
	installIsolatedWriter(t)
	fixture := TestFixturesInPlaceFixture(core.HarnessKindClaude, core.HarnessKindClaude)
	defer fixture.Drop()
	fixture.Controller.State.Sessions.GetMut(core.LatchRelaySession).State = core.SessionStateError
	operation := InPlaceOperation(&fixture.Controller, InPlaceDestinationProfile)
	operation.Phase = core.MovePhaseCancelled
	operation.CancellationRequested = true
	requireNoError(t, store.SaveMoveOperation(&operation))

	ctx := context.Background()
	channels, err := sessionruntime.SpawnSessionManager(ctx)
	requireNoError(t, err)
	admission := store.SessionAdmission(core.LatchRelaySession)
	defer admission.Release()
	executor := stagedMoveExecutor()
	executor.TestLiveness = ctlStr("alive")
	result, err := fixture.Controller.ReconcileCancelledInPlaceMove(ctx, &admission, &operation, executor, &channels.Control, true)
	requireNoError(t, err)
	if _, needsRepair := result.(InPlaceMoveReconciliationNeedsRepair); !needsRepair {
		t.Fatalf("result = %#v", result)
	}
	if tbLoadMove(t).IsResolved() {
		t.Fatal("the Move was resolved")
	}
	shutdownLatchSessionManager(ctx, t, channels)
}

func TestCancelledUnfencedMoveUnreachableTargetKeepsPlacementAndFailsClosing(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !stagedIsolated(t) {
		return
	}
	installIsolatedWriter(t)
	fixture := TestFixturesInPlaceFixture(core.HarnessKindClaude, core.HarnessKindClaude)
	defer fixture.Drop()
	session := fixture.Controller.State.Sessions.GetMut(core.LatchRelaySession)
	session.State = core.SessionStateClosing
	session.Target = core.TargetLocatorSshHostBare{Host: "unreachable.example", DataRoot: "/missing"}
	target := session.Target
	requireNoError(t, store.SaveLifecycleSession(session))
	operation := InPlaceOperation(&fixture.Controller, InPlaceDestinationProfile)
	operation.Phase = core.MovePhaseCancelled
	operation.CancellationRequested = true
	requireNoError(t, store.SaveMoveOperation(&operation))

	ctx := context.Background()
	channels, err := sessionruntime.SpawnSessionManager(ctx)
	requireNoError(t, err)
	admission := store.SessionAdmission(core.LatchRelaySession)
	defer admission.Release()
	executor := stagedMoveExecutor()
	executor.FailPurpose = ctlStr("read suspend record")
	_, err = fixture.Controller.RecoverMoveManagedControlled(ctx, &admission, operation, executor, &channels.Control, LifecycleWorker{})
	requireNoError(t, err)
	if tbLoadMove(t).IsResolved() {
		t.Fatal("the Move was resolved")
	}
	recorded := tbLoadSession(t)
	if recorded.State != core.SessionStateError {
		t.Fatalf("state = %v", recorded.State)
	}
	if !reflect.DeepEqual(recorded.Target, target) {
		t.Fatalf("target = %#v, want %#v", recorded.Target, target)
	}
	if state := fixture.Controller.State.Sessions.Index(core.LatchRelaySession).State; state != core.SessionStateError {
		t.Fatalf("controller state = %v", state)
	}
	shutdownLatchSessionManager(ctx, t, channels)
}

// Hard-won: in-place Move: repair returned with a settled failed reload's dispatch still held.
func TestRepairReleasesSettledFailedHoldButKeepsUnsettledStartedHold(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !stagedIsolated(t) {
		return
	}
	// A collected connection ends its proxy too, which would hide a leak.
	defer debug.SetGCPercent(debug.SetGCPercent(-1))
	installIsolatedWriter(t)
	for _, scenario := range []struct{ settled, legacyRestart bool }{
		{true, false}, {false, false}, {true, true}, {false, true},
	} {
		func() {
			fixture := TestFixturesInPlaceFixture(core.HarnessKindClaude, core.HarnessKindClaude)
			defer fixture.Drop()
			relayRoot := worker.SeedSourceRelay(fixture.WorkerRoot)
			operation := InPlaceOperation(&fixture.Controller, InPlaceDestinationProfile)
			if scenario.settled {
				worker.SeedFailedAfterCommitHold(relayRoot, operation.OperationID)
				operation.Phase = core.MovePhaseFailed
				operation.InPlaceState.AbortFence()
				requireNoError(t, store.SaveMoveOperation(&operation))
			} else {
				worker.SeedInPlaceHold(relayRoot, operation.OperationID, true)
				// A different, absent owner record cannot settle this hold.
				operation.OperationID = "unrelated-move"
				operation.Phase = core.MovePhaseFailed
				requireNoError(t, store.SaveMoveOperation(&operation))
			}
			session := fixture.Controller.State.Sessions.GetMut(core.LatchRelaySession)
			session.State = core.SessionStateError
			requireNoError(t, store.SaveSession(session))
			stagedInstallLatchRelayProxy(t, fixture.WorkerRoot, relayRoot)
			admission := store.SessionAdmission(core.LatchRelaySession)
			defer admission.Release()
			ctx := context.Background()
			owner, err := store.WorkerPermitAcquire(ctx, core.LatchRelaySession, &admission)
			requireNoError(t, err)
			defer owner.Release()
			ctx = owner.Scope(ctx)
			if scenario.legacyRestart {
				restarted, err := fixture.Controller.ReconnectLegacyRestart(ctx, core.LatchRelaySession, stagedMoveExecutor())
				requireNoError(t, err)
				if !restarted {
					t.Fatal("the legacy restart did not reconnect")
				}
			} else {
				_, err := fixture.Controller.repairExistingEnvironment(ctx, core.LatchRelaySession, retainedWorkerLive{}, resumeRepair{}, stagedMoveExecutor(), LifecycleWorker{}, nil)
				requireNoError(t, err)
			}
			requireRelayProxiesEnded(t)
			hold := tbRelayHold(t, relayRoot)
			if (hold == nil) != scenario.settled {
				t.Fatalf("settled=%v legacy_restart=%v: hold = %+v", scenario.settled, scenario.legacyRestart, hold)
			}
		}()
	}
}

// Cancelling a fenced Move whose replacement harness already failed after
// commit must preserve `MovePhase::Failed` and the destination `Error`,
// never overwriting them as a settled cancellation.
func TestRecoverCancelledFencedMovePreservesFailedAfterCommit(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !stagedIsolated(t) {
		return
	}
	installIsolatedWriter(t)
	fixture := TestFixturesInPlaceFixture(core.HarnessKindClaude, core.HarnessKindClaude)
	defer fixture.Drop()
	relayRoot := worker.SeedSourceRelay(fixture.WorkerRoot)
	operation := InPlaceOperation(&fixture.Controller, InPlaceDestinationProfile)
	worker.SeedFailedAfterCommitHold(relayRoot, operation.OperationID)
	storeID := tbRelayStoreID(t, relayRoot)
	if storeID == nil {
		t.Fatal("the relay has no store id")
	}
	operation.Phase = core.MovePhaseDestinationStarting
	operation.CancellationRequested = true
	operation.InPlaceState.FenceDispatch(*storeID)
	requireNoError(t, store.SaveMoveOperation(&operation))

	ctx := context.Background()
	channels, err := sessionruntime.SpawnSessionManager(ctx)
	requireNoError(t, err)
	target := LatchRelayTarget(relayRoot, nil, ReleaseSupportSupported, false)
	requireNoError(t, channels.Targets.Send([]sessiontypes.RelaySessionTarget{target}))
	_, err = channels.Control.WaitForSession(ctx, core.LatchRelaySession, 10*time.Second)
	requireNoError(t, err)
	admission := store.SessionAdmission(core.LatchRelaySession)
	defer admission.Release()
	outcome, err := fixture.Controller.RecoverMoveManagedControlled(ctx, &admission, operation, stagedMoveExecutor(), &channels.Control, LifecycleWorker{})
	requireNoError(t, err)
	shutdownLatchSessionManager(ctx, t, channels)

	if outcome.Outcome != "failed" {
		t.Fatalf("outcome = %+v", outcome)
	}
	settled := tbLoadMove(t)
	if settled.Phase != core.MovePhaseFailed {
		t.Fatalf("phase = %v", settled.Phase)
	}
	if settled.InPlaceState.IsFenced() {
		t.Fatal("the Move is still fenced")
	}
	session := tbLoadSession(t)
	if session.State != core.SessionStateError {
		t.Fatalf("state = %v", session.State)
	}
	if session.LastProfile != InPlaceDestinationProfile {
		t.Fatalf("last profile = %q", session.LastProfile)
	}
	if session.LastError == nil || !strings.Contains(*session.LastError, "startup failed") {
		t.Fatalf("last error = %v", session.LastError)
	}
}

func TestMoveCommittedPendingReloadUsesRootLayout(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !stagedIsolated(t) {
		return
	}
	installIsolatedWriter(t)
	fixture := TestFixturesInPlaceFixture(core.HarnessKindClaude, core.HarnessKindClaude)
	defer fixture.Drop()
	operation := InPlaceOperation(&fixture.Controller, InPlaceDestinationProfile)
	executor := stagedMoveExecutor()
	legacySettings := tbReadFile(t, filepath.Join(fixture.WorkerRoot, "launch.json"))
	for _, fenced := range []bool{false, true} {
		marker, candidates, settings := core.PendingReloadFile, core.ReloadCandidatesDir, "launch.json"
		if fenced {
			marker, candidates, settings = core.FencedPendingReloadFile, core.FencedReloadCandidatesDir, core.FencedWorkerSettingsFile
			requireNoError(t, os.WriteFile(filepath.Join(fixture.WorkerRoot, worker.WorkerLaunchStateFile), []byte(`{"revision":1,"state":"cutover"}`), 0o600))
		}
		candidate := filepath.Join(fixture.WorkerRoot, candidates, "candidate")
		requireNoError(t, os.MkdirAll(candidate, 0o700))
		requireNoError(t, os.WriteFile(filepath.Join(candidate, settings), legacySettings, 0o600))
		pending, err := core.SerdeJSON(core.PendingInPlaceReload{OperationID: operation.OperationID, CandidateID: "candidate"})
		requireNoError(t, err)
		requireNoError(t, os.WriteFile(filepath.Join(fixture.WorkerRoot, marker), pending, 0o600))
		launch, found, err := fixture.Controller.committedInPlaceLaunch(&operation, executor)
		requireNoError(t, err)
		if !found {
			t.Fatalf("fenced=%v: committed reload not found", fenced)
		}
		var expected core.WorkerLaunchConfig
		requireNoError(t, json.Unmarshal(legacySettings, &expected))
		if !reflect.DeepEqual(launch, expected) {
			t.Fatalf("fenced=%v: candidate settings differ", fenced)
		}
		expected.AcceptedReloadOperationID = &operation.OperationID
		current, err := json.Marshal(expected)
		requireNoError(t, err)
		requireNoError(t, os.WriteFile(filepath.Join(fixture.WorkerRoot, settings), current, 0o600))
		requireNoError(t, os.RemoveAll(candidate))
		launch, found, err = committedInPlaceLaunchWithLayout(&operation, &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare}, fixture.WorkerRoot, core.WorkerRootLayouts(fenced), executor)
		requireNoError(t, err)
		if !found || !reflect.DeepEqual(launch, expected) {
			t.Fatalf("fenced=%v: missing candidate did not use committed settings: %+v", fenced, launch)
		}
		requireNoError(t, os.Remove(filepath.Join(fixture.WorkerRoot, marker)))
	}
}
