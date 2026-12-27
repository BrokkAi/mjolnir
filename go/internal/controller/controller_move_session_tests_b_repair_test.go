// Port of the second part of the first half of `mod staged_in_place_tests` in
// mj-controller/src/controller/move_session/tests.rs: the staged-reload cases
// that run `run_case`, and the repair tests from
// `repair_settles_a_failed_after_commit_fenced_hold` through
// `repair_releases_an_orphaned_hold_without_a_move_row`, with
// `committed_destination_repair_case`.

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
)

func TestInPlaceMovePrecommitRefusalKeepsLiveFilesAndClearsFence(t *testing.T) {
	skipLocalBareOnWindows(t)
	if stagedIsolated(t) {
		stagedRunCase(t, "refused")
	}
}

func TestInPlaceMoveStagedSuccessPromotesDestinationAndRemovesCandidate(t *testing.T) {
	skipLocalBareOnWindows(t)
	if stagedIsolated(t) {
		stagedRunCase(t, "success")
	}
}

// tbSeedSessionError is `session.state = SessionState::Error;
// save_session(session)`, with the last error when there is one.
func tbSeedSessionError(t *testing.T, fixture *InPlaceFixture, lastError *string) {
	t.Helper()
	session := fixture.Controller.State.Sessions.GetMut(core.LatchRelaySession)
	session.State = core.SessionStateError
	if lastError != nil {
		session.LastError = lastError
	}
	requireNoError(t, store.SaveSession(session))
}

// Resume of an `Error` session whose worker holds a reload that failed
// after commit settles the destination, releases the hold, reopens
// sub-agent admission, and publishes the repaired session as Running on
// the destination with no error.
func TestRepairSettlesAFailedAfterCommitFencedHold(t *testing.T) {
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
	operation.Phase = core.MovePhaseFailed
	storeID := tbRelayStoreID(t, relayRoot)
	if storeID == nil {
		t.Fatal("the relay has no store id")
	}
	operation.InPlaceState.FenceDispatch(*storeID)
	requireNoError(t, store.SaveMoveOperation(&operation))
	tbSeedSessionError(t, &fixture, ctlStr("replacement harness failed after commit"))
	stagedInstallLatchRelayProxy(t, fixture.WorkerRoot, relayRoot)
	admission := store.SessionAdmission(core.LatchRelaySession)
	defer admission.Release()
	ctx := context.Background()
	owner, err := store.WorkerPermitAcquire(ctx, core.LatchRelaySession, &admission)
	requireNoError(t, err)
	defer owner.Release()
	_, err = fixture.Controller.repairExistingEnvironment(owner.Scope(ctx), core.LatchRelaySession, retainedWorkerLive{}, false, stagedMoveExecutor(), nil, LifecycleWorker{}, nil)
	// A failed replacement harness is a settled destination failure, not a
	// ready session: repair must report it and never publish Running.
	if err == nil {
		t.Fatal("repair of a failed reload succeeded")
	}
	if !strings.Contains(alternateErrorText(err), "startup failed") {
		t.Fatalf("error = %s", alternateErrorText(err))
	}
	repaired := tbLoadSession(t)
	if repaired.State != core.SessionStateError {
		t.Fatalf("state = %v", repaired.State)
	}
	if repaired.LastProfile != InPlaceDestinationProfile {
		t.Fatalf("last profile = %q", repaired.LastProfile)
	}
	if repaired.LastError == nil || !strings.Contains(*repaired.LastError, "startup failed") {
		t.Fatalf("last error = %v", repaired.LastError)
	}
	if repaired.LastError != nil && strings.Contains(*repaired.LastError, "Retry Resume when the target is reachable") {
		t.Fatalf("a settled reload failure must keep its own message: %q", *repaired.LastError)
	}
	settled := tbLoadMove(t)
	if settled.Phase != core.MovePhaseFailed {
		t.Fatalf("phase = %v", settled.Phase)
	}
	if settled.InPlaceState.IsFenced() {
		t.Fatal("the Move is still fenced")
	}
	if hold := tbRelayHold(t, relayRoot); hold != nil {
		t.Fatalf("hold = %+v", hold)
	}
	if !stagedSubagentAdmissionOpen(t, relayRoot) {
		t.Fatal("repair settles the hold and reopens sub-agent admission")
	}
}

// A dead worker whose disk launch already names the destination must be
// repaired as the destination, never restaged from the source profile.
func TestRepairAppliesACommittedDestinationBeforeRestaging(t *testing.T) {
	skipLocalBareOnWindows(t)
	if stagedIsolated(t) {
		stagedCommittedDestinationRepairCase(t, true, "")
	}
}

// The same committed destination must survive a relay journal that was
// recreated (no hold to consult).
func TestRepairAppliesACommittedDestinationWithARecreatedStore(t *testing.T) {
	skipLocalBareOnWindows(t)
	if stagedIsolated(t) {
		stagedCommittedDestinationRepairCase(t, false, "")
	}
}

// A cross-harness destination commit must survive worker replacement and
// a daemon crash before the transcript handoff is installed: the durable
// Move row, not the replaced launch file, is the owner of that fact.
func TestCrossHarnessCommitSurvivesWorkerReplacementAndADaemonRestart(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !stagedIsolated(t) {
		return
	}
	installIsolatedWriter(t)
	fixture := TestFixturesInPlaceFixture(core.HarnessKindCodex, core.HarnessKindClaude)
	defer fixture.Drop()
	operation := InPlaceOperation(&fixture.Controller, InPlaceDestinationProfile)
	operation.Phase = core.MovePhaseFailed
	operation.InPlaceState.FenceDispatch("store-that-was-replaced")
	operation.CancellationRequested = false
	// The destination harness committed on disk before the worker died.
	stagedWriteCommittedLaunch(t, fixture.WorkerRoot, operation.OperationID)
	requireNoError(t, os.WriteFile(filepath.Join(fixture.WorkerRoot, core.FencedWorkerSettingsFile), tbReadFile(t, filepath.Join(fixture.WorkerRoot, "launch.json")), 0o666))
	requireNoError(t, store.SaveMoveOperation(&operation))
	requireNoError(t, store.RecordPendingRetiredLogin(core.LatchRelaySession, &core.PendingRetiredLogin{
		OperationID:     operation.OperationID,
		SourceProfileID: InPlaceSourceProfile,
		HarnessKind:     core.HarnessKindClaude,
		StoreID:         "store-that-was-replaced",
	}))
	tbSeedSessionError(t, &fixture, ctlStr("worker died after the reload committed"))
	// The relaunched worker finds a recreated relay with no hold.
	relayRoot := filepath.Join(filepath.Dir(fixture.WorkerRoot), "recreated-relay")
	requireNoError(t, os.MkdirAll(relayRoot, 0o777))
	stagedInstallSeededRelayScript(t, fixture.WorkerRoot, relayRoot)

	// First daemon: repair persists the commit, stages the destination,
	// publishes new settings, then dies before connecting to the relay.
	ctx := context.Background()
	admission := store.SessionAdmission(core.LatchRelaySession)
	defer admission.Release()
	owner, err := store.WorkerPermitAcquire(ctx, core.LatchRelaySession, &admission)
	requireNoError(t, err)
	defer owner.Release()
	failedExecutor := stagedMoveExecutor()
	failedExecutor.FailPurpose = ctlStr("start detached Mjolnir worker")
	fencedExecutor := newFenceFixtureExecutor(t, failedExecutor)
	_, err = fixture.Controller.repairExistingEnvironment(owner.Scope(ctx), core.LatchRelaySession, retainedWorkerMissing{}, false, fencedExecutor, nil, LifecycleWorker{}, nil)
	if err == nil {
		t.Fatal("repair with a failing worker start succeeded")
	}
	if !strings.Contains(alternateErrorText(err), "start detached Mjolnir worker") {
		t.Fatalf("error = %s", alternateErrorText(err))
	}
	interrupted := tbLoadMove(t)
	if !interrupted.InPlaceState.DestinationCommitted() {
		t.Fatal("the destination commit was not persisted")
	}
	if interrupted.InPlaceState.HandoffComplete() {
		t.Fatal("the handoff completed")
	}
	if interrupted.Phase != core.MovePhaseFailed {
		t.Fatalf("phase = %v", interrupted.Phase)
	}
	if expected, found := interrupted.InPlaceState.ExpectedStoreIDOf(); !found || expected != "store-that-was-replaced" {
		t.Fatalf("expected store id = %q (found %v)", expected, found)
	}
	// The new boot snapshot no longer carries the committed reload receipt.
	var replaced core.WorkerLaunchConfig
	requireNoError(t, json.Unmarshal(fencedExecutor.settings, &replaced))
	if replaced.AcceptedReloadOperationID != nil {
		t.Fatalf("accepted reload operation = %q", *replaced.AcceptedReloadOperationID)
	}
	// Codex stages `auth.json`; its destination copy proves the restaged
	// worker uses the destination credentials, not the source login.
	var staged map[string]any
	requireNoError(t, json.Unmarshal(tbReadFile(t, filepath.Join(fixture.WorkerRoot, "profile/auth.json")), &staged))
	if staged["profile"] != "destination" {
		t.Fatalf("auth.json profile = %v", staged["profile"])
	}
	pending, err := store.PendingRetiredLogins(core.LatchRelaySession)
	requireNoError(t, err)
	if len(pending) == 0 {
		t.Fatal("the retired login was dropped")
	}

	// Second daemon: load from SQLite and reconcile the recreated store.
	fresh, err := ControllerLoad()
	requireNoError(t, err)
	backend, _, err := fresh.workerPlacement(ctx, core.LatchRelaySession)
	requireNoError(t, err)
	plan, err := targets.ReconnectPlan(&backend, core.LatchRelaySession)
	requireNoError(t, err)
	if len(plan.Commands) == 0 {
		t.Fatal("the reconnect plan is empty")
	}
	reconnect := plan.Commands[0]
	// A replacement worker that cannot prove the retired login is absent
	// keeps the pending row for a later credential sync.
	reconnect.Env[core.LatchRelayMaxProtocol] = "92"
	relay, err := sessionruntime.ConnectCommand(ctx, &reconnect, core.LatchRelaySession)
	requireNoError(t, err)
	_, err = fresh.reconcileInPlaceMoveForRepair(ctx, core.LatchRelaySession, relay, stagedMoveExecutor())
	relay.Close()
	requireNoError(t, err)
	settled := tbLoadMove(t)
	if settled.Phase != core.MovePhaseCancelled {
		t.Fatalf("phase = %v", settled.Phase)
	}
	if !settled.InPlaceState.DestinationCommitted() {
		t.Fatal("the destination commit was lost")
	}
	if !settled.InPlaceState.HandoffComplete() {
		t.Fatal("the handoff did not complete")
	}
	if settled.InPlaceState.IsFenced() {
		t.Fatal("the Move is still fenced")
	}
	if settled.Error != nil {
		t.Fatalf("error = %q", *settled.Error)
	}
	// The cross-harness handoff ran, so the retired login stays pending
	// rather than being cleared as an unstarted Move.
	pending, err = store.PendingRetiredLogins(core.LatchRelaySession)
	requireNoError(t, err)
	if len(pending) == 0 {
		t.Fatal("the retired login was cleared")
	}
	requests, err := os.ReadFile(filepath.Join(relayRoot, "in-place-move-requests.log"))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if !strings.Contains(string(requests), "install_prompt_context") {
		t.Fatalf("the recreated store still needs the transcript handoff: %s", requests)
	}
	repaired := tbLoadSession(t)
	if repaired.LastProfile != InPlaceDestinationProfile {
		t.Fatalf("last profile = %q", repaired.LastProfile)
	}
	if repaired.HarnessKind != core.HarnessKindCodex {
		t.Fatalf("harness kind = %v", repaired.HarnessKind)
	}
}

// A retained relay can hold a dispatch hold whose Move row is gone. Repair
// must still release it before publishing the session as running.
func TestRepairReleasesAnOrphanedHoldWithoutAMoveRow(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !stagedIsolated(t) {
		return
	}
	installIsolatedWriter(t)
	fixture := TestFixturesInPlaceFixture(core.HarnessKindClaude, core.HarnessKindClaude)
	defer fixture.Drop()
	relayRoot := worker.SeedSourceRelay(fixture.WorkerRoot)
	worker.SeedInPlaceHold(relayRoot, "orphaned-move", false)
	tbSeedSessionError(t, &fixture, nil)
	stagedInstallLatchRelayProxy(t, fixture.WorkerRoot, relayRoot)
	admission := store.SessionAdmission(core.LatchRelaySession)
	defer admission.Release()
	ctx := context.Background()
	owner, err := store.WorkerPermitAcquire(ctx, core.LatchRelaySession, &admission)
	requireNoError(t, err)
	defer owner.Release()
	_, err = fixture.Controller.repairExistingEnvironment(owner.Scope(ctx), core.LatchRelaySession, retainedWorkerLive{}, false, stagedMoveExecutor(), nil, LifecycleWorker{}, nil)
	requireNoError(t, err)
	operation, err := store.LoadMoveOperation(core.LatchRelaySession)
	requireNoError(t, err)
	if operation != nil {
		t.Fatalf("no Move row was created by the cleanup: %+v", operation)
	}
	if hold := tbRelayHold(t, relayRoot); hold != nil {
		t.Fatalf("an orphaned hold is released even without a Move row: %+v", hold)
	}
	if !stagedSubagentAdmissionOpen(t, relayRoot) {
		t.Fatal("the orphaned-hold cleanup reopens sub-agent admission")
	}
	repaired := tbLoadSession(t)
	if repaired.State != core.SessionStateRunning {
		t.Fatalf("state = %v", repaired.State)
	}
}

// A Resume repairing a committed in-place Move checks the account of the
// profile it launches, the destination, once it has settled the Move. A held
// source does not stop it.
func TestRepairOfACommittedMoveIgnoresAHeldSourceAccount(t *testing.T) {
	skipLocalBareOnWindows(t)
	if stagedIsolated(t) {
		stagedCommittedDestinationRepairCase(t, true, InPlaceSourceProfile)
	}
}

// A held destination is refused before a worker starts on it.
func TestRepairOfACommittedMoveRefusesAHeldDestinationAccount(t *testing.T) {
	skipLocalBareOnWindows(t)
	if stagedIsolated(t) {
		stagedCommittedDestinationRepairCase(t, true, InPlaceDestinationProfile)
	}
}

// Rust: `staged_in_place_tests::committed_destination_repair_case`. The
// account of held, when it is not empty, is held.
func stagedCommittedDestinationRepairCase(t *testing.T, startedHold bool, held string, interrupted ...bool) {
	t.Helper()
	installIsolatedWriter(t)
	fixture := TestFixturesInPlaceFixture(core.HarnessKindClaude, core.HarnessKindClaude)
	defer fixture.Drop()
	operation := InPlaceOperation(&fixture.Controller, InPlaceDestinationProfile)
	// The retained relay is either the seeded source with its Started hold
	// or a recreated, empty store.
	var relayRoot string
	if startedHold {
		relayRoot = worker.SeedSourceRelay(fixture.WorkerRoot)
		worker.SeedInPlaceHold(relayRoot, operation.OperationID, true)
	} else {
		relayRoot = filepath.Join(filepath.Dir(fixture.WorkerRoot), "recreated-relay")
		requireNoError(t, os.MkdirAll(relayRoot, 0o777))
	}
	operation.Phase = core.MovePhaseFailed
	openedStoreID := tbRelayStoreID(t, relayRoot)
	var storeID string
	if startedHold {
		if openedStoreID == nil {
			t.Fatal("the seeded relay has no store id")
		}
		storeID = *openedStoreID
	} else {
		storeID = "store-that-was-replaced"
	}
	operation.InPlaceState.FenceDispatch(storeID)
	// The destination harness committed on disk before the worker died.
	legacyPath := filepath.Join(fixture.WorkerRoot, "launch.json")
	source := tbReadFile(t, legacyPath)
	stagedWriteCommittedLaunch(t, fixture.WorkerRoot, operation.OperationID)
	if len(interrupted) != 0 && interrupted[0] {
		candidate := filepath.Join(fixture.WorkerRoot, core.ReloadCandidatesDir, "candidate")
		requireNoError(t, os.MkdirAll(candidate, 0700))
		requireNoError(t, os.WriteFile(filepath.Join(candidate, "launch.json"), tbReadFile(t, legacyPath), 0600))
		requireNoError(t, os.WriteFile(legacyPath, source, 0600))
		marker, err := json.Marshal(core.PendingInPlaceReload{OperationID: operation.OperationID, CandidateID: "candidate"})
		requireNoError(t, err)
		requireNoError(t, os.WriteFile(filepath.Join(fixture.WorkerRoot, core.PendingReloadFile), marker, 0600))
		requireNoError(t, os.WriteFile(filepath.Join(fixture.WorkerRoot, core.WorkerLaunchStateFile), []byte(`{"revision":1,"state":"cutover"}`), 0600))
	} else {
		requireNoError(t, os.WriteFile(filepath.Join(fixture.WorkerRoot, core.FencedWorkerSettingsFile), tbReadFile(t, legacyPath), 0o666))
	}
	requireNoError(t, store.SaveMoveOperation(&operation))
	tbSeedSessionError(t, &fixture, ctlStr("worker died after the reload committed"))
	stagedInstallSeededRelayScript(t, fixture.WorkerRoot, relayRoot)
	admission := store.SessionAdmission(core.LatchRelaySession)
	defer admission.Release()
	ctx := context.Background()
	owner, err := store.WorkerPermitAcquire(ctx, core.LatchRelaySession, &admission)
	requireNoError(t, err)
	defer owner.Release()
	fencedExecutor := newFenceFixtureExecutor(t, stagedMoveExecutor())
	record := tbLoadSession(t)
	holds := AccountHolds(func(profileID string) (l10n.Message, bool) {
		return l10n.Msg("run `mj quota --profile %s`", profileID), profileID == held
	})
	resume := func(prep LifecycleWorker) error {
		_, err := fixture.Controller.ResumeSessionWithConfirmedLoss(owner.Scope(ctx), core.LatchRelaySession, record.LastProfile, record.TargetTemplateID, store.SessionResumeOptions{}, nil, nil, fencedExecutor, func() {}, nil, prep, holds)
		return err
	}
	request := errors.New("prepare worker")
	if err := resume(LifecycleWorker{Request: request}); !errors.Is(err, request) {
		t.Fatalf("first repair pass: %v", err)
	}
	if tbLoadSession(t).LastProfile != InPlaceSourceProfile || tbLoadMove(t).InPlaceState.DestinationCommitted() {
		t.Fatal("settled Move before worker preparation")
	}
	backend, _, err := fixture.Controller.workerPlacement(owner.Scope(ctx), core.LatchRelaySession)
	requireNoError(t, err)
	err = resume(LifecycleWorker{Prepared: &PreparedWorker{Backend: backend}})
	if held == InPlaceDestinationProfile {
		if !isAccountHold(err) || !strings.Contains(alternateErrorText(err), "mj quota --profile "+held) {
			t.Fatalf("repair onto a held destination: %v", err)
		}
		if fencedExecutor.settings != nil {
			t.Fatal("a worker started on the held destination")
		}
		if repaired := tbLoadSession(t); repaired.LastError == nil || strings.Contains(*repaired.LastError, "Retry Resume when the target is reachable") {
			t.Fatalf("last error = %v", repaired.LastError)
		}
		return
	}
	if err != nil {
		t.Fatalf("repair: %v; persisted profile: %s", err, tbLoadSession(t).LastProfile)
	}
	repaired := tbLoadSession(t)
	if repaired.State != core.SessionStateRunning {
		t.Fatalf("state = %v, last error %v", repaired.State, repaired.LastError)
	}
	if repaired.LastProfile != InPlaceDestinationProfile {
		t.Fatalf("last profile = %q", repaired.LastProfile)
	}
	// The restarted worker was staged from the destination, not the source.
	var staged map[string]any
	requireNoError(t, json.Unmarshal(tbReadFile(t, filepath.Join(fixture.WorkerRoot, "profile/settings.json")), &staged))
	if staged["profile"] != "destination" {
		t.Fatalf("settings.json profile = %v", staged["profile"])
	}
	var launch core.WorkerLaunchConfig
	requireNoError(t, json.Unmarshal(fencedExecutor.settings, &launch))
	// The restarted launch uses the staged profile that the destination
	// staging just filled; the settings check above proves its owner.
	if launch.HarnessHome != filepath.Join(fixture.WorkerRoot, "profile") {
		t.Fatalf("harness home = %q", launch.HarnessHome)
	}
	if launch.SessionID != core.LatchRelaySession {
		t.Fatalf("session id = %q", launch.SessionID)
	}
	settled := tbLoadMove(t)
	if settled.InPlaceState.IsFenced() {
		t.Fatal("the Move is still fenced")
	}
	if !settled.InPlaceState.HandoffComplete() {
		t.Fatal("the handoff did not complete")
	}
	if !settled.IsResolved() {
		t.Fatal("the Move stayed unresolved")
	}
	if hold := tbRelayHold(t, relayRoot); hold != nil {
		t.Fatalf("hold = %+v", hold)
	}
	if !stagedSubagentAdmissionOpen(t, relayRoot) {
		t.Fatal("sub-agent admission is closed")
	}
}

func TestRepairFindsCommittedLegacyMoveDuringCutover(t *testing.T) {
	skipLocalBareOnWindows(t)
	if stagedIsolated(t) {
		stagedCommittedDestinationRepairCase(t, false, "", true)
	}
}

// Hard-won: #2179: a reload that failed after the queue was released left the Move holding the queue, so Resume was refused.
func TestResumeRepairsAReloadThatFailedAfterTheQueueWasReleased(t *testing.T) {
	skipLocalBareOnWindows(t)
	if stagedIsolated(t) {
		stagedReleasedReloadFailureCase(t, false)
	}
}

// Rows stored by earlier releases in the same state recover at startup.
func TestStartupSettlesAStoredReloadFailureThatHeldTheQueue(t *testing.T) {
	skipLocalBareOnWindows(t)
	if stagedIsolated(t) {
		stagedReleasedReloadFailureCase(t, true)
	}
}

func stagedReleasedReloadFailureCase(t *testing.T, storedByEarlierRelease bool) {
	t.Helper()
	installIsolatedWriter(t)
	fixture := TestFixturesInPlaceFixture(core.HarnessKindClaude, core.HarnessKindClaude)
	defer fixture.Drop()
	relayRoot := worker.SeedSourceRelay(fixture.WorkerRoot)
	operation := InPlaceOperation(&fixture.Controller, InPlaceDestinationProfile)
	// The release reached the daemon's record but not the worker, whose hold
	// still says that the destination harness started.
	worker.SeedInPlaceHold(relayRoot, operation.OperationID, true)
	operation.InPlaceState.FenceDispatch(*tbRelayStoreID(t, relayRoot))
	operation.InPlaceState.MarkHandoffComplete()
	core.MoveMachineStep(&operation, core.MoveMachineEvent{Kind: core.MoveMachineEventKindDispatchReleaseStarted})
	requireNoError(t, store.SaveMoveOperation(&operation))
	requireNoError(t, fixture.Controller.settleInPlaceReloadFailure(&operation, committedReloadFailure{message: "startup failed"}))
	requireNoSwitchedInPlaceNotice(t)
	if storedByEarlierRelease {
		operation.QueueAdmissionFinished = false
		requireNoError(t, store.SaveMoveOperation(&operation))
		requireNoError(t, releaseInPlaceMoveSources(&fixture.Controller.State, []core.MoveOperation{operation}))
		operation = *tbLoadMove(t)
	}
	RestoreMoveQueueHold(&operation)
	if sessionruntime.MoveHasPendingQueue(core.LatchRelaySession) || operation.CanRetry(false) {
		t.Fatalf("the Move still owns the queue: %+v", operation)
	}

	stagedInstallLatchRelayProxy(t, fixture.WorkerRoot, relayRoot)
	admission := store.SessionAdmission(core.LatchRelaySession)
	defer admission.Release()
	ctx := context.Background()
	owner, err := store.WorkerPermitAcquire(ctx, core.LatchRelaySession, &admission)
	requireNoError(t, err)
	defer owner.Release()
	_, err = fixture.Controller.repairExistingEnvironment(owner.Scope(ctx), core.LatchRelaySession, retainedWorkerLive{}, false, stagedMoveExecutor(), nil, LifecycleWorker{}, nil)
	requireNoError(t, err)
	if hold := tbRelayHold(t, relayRoot); hold != nil {
		t.Fatalf("the worker still holds its queue: %+v", hold)
	}
	if !stagedSubagentAdmissionOpen(t, relayRoot) {
		t.Fatal("sub-agent admission is closed")
	}
	repaired := tbLoadSession(t)
	if repaired.State != core.SessionStateRunning || repaired.LastProfile != InPlaceDestinationProfile {
		t.Fatalf("state = %v, last profile = %q", repaired.State, repaired.LastProfile)
	}
	settled := tbLoadMove(t)
	if !core.MayRetireAfterExplicitResume(settled) {
		t.Fatalf("Resume cannot retire the Move: %+v", settled)
	}
	core.MoveMachineStep(settled, core.MoveMachineEvent{Kind: core.MoveMachineEventKindExplicitResumeRetired})
	if !settled.IsResolved() {
		t.Fatalf("the retired Move is unresolved: %+v", settled)
	}
	requireNoError(t, store.SaveMoveOperation(settled))
	requireNoSwitchedInPlaceNotice(t)
}
