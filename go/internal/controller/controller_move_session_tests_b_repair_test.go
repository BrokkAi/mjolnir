// Port of the second part of the first half of `mod staged_in_place_tests` in
// mj-controller/src/controller/move_session/tests.rs: the staged-reload cases
// that run `run_case`, and the repair tests from
// `repair_settles_a_failed_after_commit_fenced_hold` through
// `repair_releases_an_orphaned_hold_without_a_move_row`, with
// `committed_destination_repair_case`.

package controller

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/profilecatalog"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/transcript"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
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
	_, err = fixture.Controller.settleCommittedInPlaceReload(core.LatchRelaySession, stagedMoveExecutor())
	requireNoError(t, err)
	_, err = fixture.Controller.repairExistingEnvironment(owner.Scope(ctx), core.LatchRelaySession, retainedWorkerLive{}, resumeRepair{}, stagedMoveExecutor(), LifecycleWorker{}, nil)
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
	_, err = fixture.Controller.settleCommittedInPlaceReload(core.LatchRelaySession, fencedExecutor)
	requireNoError(t, err)
	_, err = fixture.Controller.repairExistingEnvironment(owner.Scope(ctx), core.LatchRelaySession, retainedWorkerMissing{}, resumeRepair{}, fencedExecutor, LifecycleWorker{}, nil)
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
	_, err = fixture.Controller.repairExistingEnvironment(owner.Scope(ctx), core.LatchRelaySession, retainedWorkerLive{}, resumeRepair{}, stagedMoveExecutor(), LifecycleWorker{}, nil)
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

// Resume recovering a parent-data-missing environment of a committed in-place Move
// checks the account of the destination it launches, not the source's: a held
// source does not stop it, and it stages the worker from the destination.
func TestRecoveryOfParentDataMissingCommittedMoveIgnoresAHeldSourceAccount(t *testing.T) {
	skipLocalBareOnWindows(t)
	if stagedIsolated(t) {
		stagedCommittedDestinationRepairIn(t, core.HarnessKindClaude, resumeEnvironmentParentDataMissing{}, true, InPlaceSourceProfile)
	}
}

// A held destination is refused before a worker starts on it, when Resume
// recovers a parent-data-missing environment of a committed in-place Move.
func TestRecoveryOfParentDataMissingCommittedMoveRefusesAHeldDestinationAccount(t *testing.T) {
	skipLocalBareOnWindows(t)
	if stagedIsolated(t) {
		stagedCommittedDestinationRepairIn(t, core.HarnessKindClaude, resumeEnvironmentParentDataMissing{}, true, InPlaceDestinationProfile)
	}
}

// Resume recovering a missing-checkout environment of a committed in-place Move
// checks the account of the destination it launches, not the source's: a held
// source does not stop it, and it stages the worker from the destination.
func TestRecoveryOfCheckoutMissingCommittedMoveIgnoresAHeldSourceAccount(t *testing.T) {
	skipLocalBareOnWindows(t)
	if stagedIsolated(t) {
		stagedCommittedDestinationRepairIn(t, core.HarnessKindClaude, resumeEnvironmentCheckoutMissing{}, true, InPlaceSourceProfile)
	}
}

// A held destination is refused before a worker starts on it, when Resume
// recovers a missing-checkout environment of a committed in-place Move.
func TestRecoveryOfCheckoutMissingCommittedMoveRefusesAHeldDestinationAccount(t *testing.T) {
	skipLocalBareOnWindows(t)
	if stagedIsolated(t) {
		stagedCommittedDestinationRepairIn(t, core.HarnessKindClaude, resumeEnvironmentCheckoutMissing{}, true, InPlaceDestinationProfile)
	}
}

// Rust: `staged_in_place_tests::committed_destination_repair_case`. The
// account of held, when it is not empty, is held.
func stagedCommittedDestinationRepairCase(t *testing.T, startedHold bool, held string, interrupted ...bool) {
	t.Helper()
	stagedCommittedDestinationRepairIn(t, core.HarnessKindClaude, resumeEnvironmentWorkerMissing{}, startedHold, held, interrupted...)
}

func TestRecoveryOfCrossHarnessParent(t *testing.T) {
	skipLocalBareOnWindows(t)
	if stagedIsolated(t) {
		stagedCommittedDestinationRepairIn(t, core.HarnessKindCodex, resumeEnvironmentParentDataMissing{}, true, "")
	}
}

// A Resume of a committed in-place Move whose worker died repairs the
// environment as retained is classified. Each of the three conditions below
// must settle the Move onto the destination, so the destination's account is
// the one checked, not the source's:
//   - worker missing: the retained environment only lacks its worker;
//   - parent data missing: a parent recovery receipt of an interrupted
//     recovery is in the worker root (the probe's "partial");
//   - checkout missing: the checkout directory is gone, so the recovery copy
//     restores it.
//
// retained is the condition Resume must classify, and it fails the test when
// the fixture classifies as anything else.
func stagedCommittedDestinationRepairIn(t *testing.T, destination core.HarnessKind, retained resumeEnvironment, startedHold bool, held string, interrupted ...bool) {
	t.Helper()
	installIsolatedWriter(t)
	fixture := TestFixturesInPlaceFixture(destination, core.HarnessKindClaude)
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
	recorder := stagedMoveExecutor()
	fencedExecutor := newFenceFixtureExecutor(t, recorder)
	if _, workerMissing := retained.(resumeEnvironmentWorkerMissing); !workerMissing {
		// The recovery steps of the worker run through the stand-in worker's
		// script. Parent recovery reports its outcome; checkout recovery
		// reports nothing, as the stand-in publishes no checkout.
		script := filepath.Join(fixture.WorkerRoot, "hel.script")
		recovered := "restore-checkpoint) case \"$*\" in *--missing-parent*) printf '%s\\n' '{\"native_restored\":true,\"relay_restored\":true}' ;; esac ;;\n*) exit 0 ;;"
		body := strings.Replace(string(tbReadFile(t, script)), "*) exit 0 ;;", recovered, 1)
		requireNoError(t, os.WriteFile(script, []byte(body), 0o755))
	}
	switch retained.(type) {
	case resumeEnvironmentWorkerMissing:
		// The fixture already has a missing worker.
	case resumeEnvironmentAbsent, resumeEnvironmentLiveWorker, resumeEnvironmentRetainedContainerMissing, resumeEnvironmentUnknown:
		t.Fatalf("unsupported repair fixture %T", retained)
	case resumeEnvironmentParentDataMissing:
		requireNoError(t, os.WriteFile(filepath.Join(fixture.WorkerRoot, "resume-parent-recovery.json"), []byte("{}"), 0o600))
	case resumeEnvironmentCheckoutMissing:
		// A managed worktree is the checkout a recovery can rebuild; its
		// directory is gone and its branch is in the source repository.
		branch := "mj/" + core.LatchRelaySession
		store.TestGit(fixture.Checkout, []string{"branch", branch})
		worktree := &core.ManagedWorktree{
			SourceProjectDirectory: fixture.Checkout,
			SourceRepository:       fixture.Checkout,
			WorktreeRoot:           filepath.Join(fixture.Checkout, ".mj", "worktrees", core.LatchRelaySession),
			Branch:                 branch,
			Target:                 core.ManagedWorktreeTargetLocal{},
		}
		projectDirectory, ok := worktree.CheckoutDirectory()
		if !ok {
			t.Fatal("the managed worktree has no checkout directory")
		}
		session := fixture.Controller.State.Sessions.GetMut(core.LatchRelaySession)
		session.ManagedWorktree = worktree
		session.ProjectDirectory = &projectDirectory
		requireNoError(t, store.SaveSession(session))
	}
	// Resume dispatches on this classification, so this is the path the case
	// takes: recoverMissingParentData or recoverMissingCheckout for the
	// recovery conditions, repairExistingEnvironment for a missing worker.
	if classified := classifyResumeEnvironment(owner.Scope(ctx), &fixture.Controller, core.LatchRelaySession, fencedExecutor); reflect.TypeOf(classified) != reflect.TypeOf(retained) {
		t.Fatalf("retained environment = %T (%+v), want %T", classified, classified, retained)
	}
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
	var launch core.WorkerLaunchConfig
	requireNoError(t, json.Unmarshal(fencedExecutor.settings, &launch))
	if destination == core.HarnessKindCodex {
		// The stand-in relay reports "native-session" on connection. Check
		// what repair actually asked the worker to load before that event.
		if launch.NativeSessionID != nil || !strings.Contains(strings.Join(recorder.Purposes(), "\n"), "rebuild missing parent relay from durable state") || !strings.Contains(strings.Join(recorder.Notices(), "\n"), "rebuilt from durable state") {
			t.Fatalf("launch native id %q, notices %v", stringOrEmpty(launch.NativeSessionID), recorder.Notices())
		}
		history := filepath.Join(launch.HarnessHome, core.HarnessKindClaude.NativeSessionDirs()[0], "native-session.jsonl")
		if _, err := os.Stat(history); !os.IsNotExist(err) {
			t.Fatalf("source history in destination home: %v", err)
		}
		return
	}
	// The restarted worker was staged from the destination, not the source.
	var staged map[string]any
	requireNoError(t, json.Unmarshal(tbReadFile(t, filepath.Join(fixture.WorkerRoot, "profile/settings.json")), &staged))
	if staged["profile"] != "destination" {
		t.Fatalf("settings.json profile = %v", staged["profile"])
	}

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
	if storedByEarlierRelease {
		requireNoError(t, fixture.Controller.applyInPlaceDestination(&operation))
		session := fixture.Controller.State.Sessions.GetMut(core.LatchRelaySession)
		session.State = core.SessionStateError
		message := "startup failed"
		session.LastError = &message
		requireNoError(t, store.SaveResumedSession(session, nil))
		operation.InPlaceState.AbortFence()
		operation.Phase = core.MovePhaseFailed
		operation.Error = &message
		requireNoError(t, store.SaveMoveOperation(&operation))
		requireNoError(t, releaseInPlaceMoveSources(&fixture.Controller.State, []core.MoveOperation{operation}))
		operation = *tbLoadMove(t)
	} else {
		requireNoError(t, store.SaveMoveOperation(&operation))
		requireNoError(t, fixture.Controller.settleInPlaceReloadFailure(&operation, committedReloadFailure{message: "startup failed"}))
	}
	requireInterruptedSwitchNotice(t, operation, "The reload failed, but the session kept the new profile.")
	requireNoError(t, store.DeleteSessionNotice(operation.NoticeCommandID()))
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
	_, err = fixture.Controller.repairExistingEnvironment(owner.Scope(ctx), core.LatchRelaySession, retainedWorkerLive{}, resumeRepair{}, stagedMoveExecutor(), LifecycleWorker{}, nil)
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

// Without a pending reload, a hold must refuse Resume
// before acceptance and preserve the session's original failure.
func TestResumeAwaitingReloadHeldMissingContainer(t *testing.T) {
	if !taInChild(t, "MJ_MOVE_REFUSAL_CHILD", core.TestWorkerExecutable()) {
		return
	}

	held := AccountHolds(func(profile string) (l10n.Message, bool) { return l10n.Msg("held"), profile == InPlaceSourceProfile })
	if err := testAwaitingReloadRefusal(t, resumeEnvironmentRetainedContainerMissing{}, nil, held, false); !isAccountHold(err) {
		t.Fatalf("expected account hold, got %v", err)
	}
}

func TestResumeAwaitingReloadDefersMissingContainerHold(t *testing.T) {
	if !taInChild(t, "MJ_MOVE_REFUSAL_CHILD", core.TestWorkerExecutable()) {
		return
	}
	held := AccountHolds(func(profile string) (l10n.Message, bool) {
		return l10n.Msg("held"), true
	})
	err := testAwaitingReloadRefusal(t, resumeEnvironmentRetainedContainerMissing{}, nil, held, true)
	if err == nil || !strings.Contains(err.Error(), "container inspection failed") {
		t.Fatalf("expected container inspection, got %v", err)
	}
}

// A stale checkpoint receipt must refuse even the worker preparation pass.
func TestResumeAwaitingReloadStaleReceipt(t *testing.T) {
	if !taInChild(t, "MJ_MOVE_REFUSAL_CHILD", core.TestWorkerExecutable()) {
		return
	}

	receipt := &core.ResumeRepositorySourceReceipt{CheckpointSha256: "stale"}
	if err := testAwaitingReloadRefusal(t, resumeEnvironmentWorkerMissing{}, receipt, nil, true); err == nil || err.Error() != "the session's checkpoint changed; run Resume again" {
		t.Fatalf("expected checkpoint refusal, got %v", err)
	}
}

func testAwaitingReloadRefusal(t *testing.T, want resumeEnvironment, receipt *core.ResumeRepositorySourceReceipt, holds AccountHolds, awaiting bool) error {
	t.Helper()
	installIsolatedWriter(t)
	fixture := TestFixturesInPlaceFixtureInContainer(core.HarnessKindClaude, core.HarnessKindClaude, t.TempDir())
	defer fixture.Drop()
	c := &fixture.Controller
	const id = core.LatchRelaySession
	session := c.State.Sessions.GetMut(id)
	session.ProjectDirectory = nil
	session.AdditionalMounts = []core.AdditionalMount{{Source: fixture.Checkout, Destination: core.ContainerWorkspaceRoot(nil), Access: core.MountAccessRw}}
	tbSeedSessionError(t, &fixture, ctlStr("worker disappeared"))
	_, missing := want.(resumeEnvironmentRetainedContainerMissing)
	if awaiting {
		operation := InPlaceOperation(c, InPlaceDestinationProfile)
		operation.Phase = core.MovePhaseFailed
		operation.InPlaceState.FenceDispatch("relay-store")
		requireNoError(t, store.SaveMoveOperation(&operation))
	}
	before := tbLoadSession(t)
	executor := &ctlTestExecutor{execute: func(cmd *core.CommandSpec) (core.CommandOutput, error) {
		if cmd.Purpose == "check for Mjolnir Docker session container" {
			if missing {
				return core.CommandOutput{}, nil
			}
			return dockerListing(t, id), nil
		}
		answer := "present"
		switch cmd.Purpose {
		case "inspect retained session container":
			return core.CommandOutput{}, errors.New("container inspection failed")
		case "inspect Mjolnir Docker session container":
			return recoveryInspect(t, id, id, "running"), nil
		case "probe Mjolnir worker daemon liveness":
			answer = "dead"
		case "probe Mjolnir worker root":
			answer = "recoverable"
		}
		return core.CommandOutput{Stdout: []byte(answer)}, nil
	}}
	ctx := context.Background()
	if got := classifyResumeEnvironment(ctx, c, id, executor); reflect.TypeOf(got) != reflect.TypeOf(want) {
		if u, ok := got.(resumeEnvironmentUnknown); ok {
			t.Fatal(u.value)
		}
		t.Fatalf("environment = %T (%+v), want %T", got, got, want)
	}
	accepted := false
	_, err := store.WorkerTestScopeAsync(ctx, id, func(ctx context.Context) preflightResumeOutcome {
		result, err := c.ResumeSessionWithConfirmedLoss(ctx, id, before.LastProfile, before.TargetTemplateID, store.SessionResumeOptions{}, receipt, nil, executor, func() { accepted = true }, nil, LifecycleWorker{Request: errors.New("prepare worker")}, holds)
		return preflightResumeOutcome{materialized: result, err: err}
	}).unpack()
	if awaiting && missing {
		if !accepted {
			t.Errorf("refused before recreation: %v", err)
		}
		return err
	}
	if accepted {
		t.Errorf("accepted before refusal: %v", err)
	}
	if after := tbLoadSession(t); after.State != before.State || !reflect.DeepEqual(after.LastError, before.LastError) {
		t.Errorf("session changed to %v: %q", after.State, stringOrEmpty(after.LastError))
	}
	return err
}

func TestRecoveryOfCrossHarnessMissingJournal(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !stagedIsolated(t) {
		return
	}
	installIsolatedWriter(t)
	fixture := TestFixturesInPlaceFixture(core.HarnessKindCodex, core.HarnessKindClaude)
	defer fixture.Drop()
	const id = core.LatchRelaySession
	op := InPlaceOperation(&fixture.Controller, InPlaceDestinationProfile)
	op.Phase = core.MovePhaseFailed
	op.InPlaceState.FenceDispatch("lost-store")
	stagedWriteCommittedLaunch(t, fixture.WorkerRoot, op.OperationID)
	requireNoError(t, os.WriteFile(filepath.Join(fixture.WorkerRoot, core.FencedWorkerSettingsFile), tbReadFile(t, filepath.Join(fixture.WorkerRoot, "launch.json")), 0600))
	requireNoError(t, store.SaveMoveOperation(&op))
	tbSeedSessionError(t, &fixture, ctlStr("worker disappeared"))
	for _, name := range core.RelayRootDurableArtifacts {
		requireNoError(t, os.RemoveAll(filepath.Join(fixture.WorkerRoot, name)))
	}
	projection := core.MaterializedSessionEmpty(id)
	projection.Configuration.Values = map[string]any{"model": "source-model"}
	projection.QueuedPrompts = []core.MaterializedQueuedPrompt{{CommandID: "queued", QueuedAtMs: 1, Content: []any{map[string]any{"type": "text", "text": "keep this"}}}}
	requireNoError(t, store.SaveMaterializedSession(&projection))
	generation, err := store.ReadProjectionGeneration(id)
	requireNoError(t, err)
	steering := core.SteeringOperation{CommandID: "steer", ActivePromptID: "active", QueuedPromptID: "queued", Status: core.SteeringStatusPending}
	_, err = store.ApplyProjectionPage(id, generation, func(page *store.ProjectionPage) (core.ProjectionApplyOutcome, error) {
		return page.Apply(1, projection.AppliedEventDigest, strings.Repeat("1", 64), &core.MaterializedSessionMutation{Steering: core.SteeringEventQueued{Operation: steering}})
	})
	requireNoError(t, err)
	seed, _ := recoverCrossHarnessParent(t, &fixture)
	if tbLoadSession(t).LastProfile != InPlaceDestinationProfile || !tbLoadMove(t).InPlaceState.DestinationCommitted() {
		t.Fatal("did not settle onto the destination")
	}
	if len(seed.AcceptedConfig) != 0 || len(seed.QueuedPrompts) != 1 || seed.QueuedPrompts[0].CommandID != "queued" || len(seed.QueuedPrompts[0].Content) != 1 || seed.UncertainSteering == nil || seed.UncertainSteering.CommandID != "steer" {
		t.Fatalf("restored relay seed = %+v", seed)
	}
}

func TestClassifyCrossHarnessMissingHomeWithJournal(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !stagedIsolated(t) {
		return
	}
	fixture := failedCrossHarnessParent(t)
	requireNoError(t, os.Remove(filepath.Join(fixture.WorkerRoot, "resume-parent-recovery.json")))
	requireNoError(t, os.RemoveAll(filepath.Join(fixture.WorkerRoot, "profile")))
	if got := classifyResumeEnvironment(context.Background(), &fixture.Controller, core.LatchRelaySession, stagedMoveExecutor()); reflect.TypeOf(got) != reflect.TypeOf(resumeEnvironmentWorkerMissing{}) {
		t.Fatalf("environment = %T", got)
	}
}

func TestRecoveryOfFailedCrossHarnessMirror(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !stagedIsolated(t) {
		return
	}
	fixture := failedCrossHarnessParent(t)
	fields := core.SyncWorkerFields{NativeUseEvidence: &core.NativeSessionUseEvidence{Version: 1, NativeSessionID: "claude-history", Usage: core.NativeSessionUseUnknown}}
	publishVerifiedMirror(t, fixture, fields, "projects/claude-history.jsonl")
	// Only the interrupted user row references the image. The restart
	// command carries a note, but the worker still needs the archive.
	original := projectedImagePrompt()
	image, err := json.Marshal(original.Content[0])
	requireNoError(t, err)
	prior := resumeOriginClaudePriorSnapshot()
	prior.Transcript[0].StableID = "user:" + original.CommandID
	prior.Transcript[0].Body = core.CanonicalTranscriptBodyUser{Content: []json.RawMessage{image}}
	id := core.RestartContinuationID(original.CommandID)
	note, err := restartNoteBlock()
	requireNoError(t, err)
	prior.QueuedPrompts = []core.CanonicalQueuedPrompt{{CommandID: id, Content: []json.RawMessage{note}}}
	projection, err := transcript.MaterializedSessionFromCanonical(core.LatchRelaySession, &prior)
	requireNoError(t, err)
	requireNoError(t, store.SaveMaterializedSession(&projection))
	seed, notices := recoverCrossHarnessParent(t, fixture)
	if len(seed.QueuedPrompts) != 1 || seed.QueuedPrompts[0].CommandID != id || strings.Contains(strings.Join(notices, "\n"), "missing its interrupted task") {
		t.Fatalf("missing interrupted image: queue = %+v, notices = %v", seed.QueuedPrompts, notices)
	}
	groups, err := parentAttachments(&seed)
	requireNoError(t, err)
	if len(groups) != 1 || groups[0].promptID != id || len(groups[0].images) != 1 {
		t.Fatalf("expected one interrupted image, got %v", groups)
	}
	spec := parentAttachmentRestoreSpec(t, fixture)
	if spec.RestoreAttachments {
		t.Fatalf("mirror alone supplied an attachment archive: %+v", spec)
	}
}

func TestRecoveryOfFailedCrossHarnessMirrorCheckpointImage(t *testing.T) {
	recoverCheckpointImage(t, true)
}

func TestRecoveryOfFailedCrossHarnessLegacyCheckpointImage(t *testing.T) {
	recoverCheckpointImage(t, false)
}

func recoverCheckpointImage(t *testing.T, mirror bool) {
	t.Helper()
	skipLocalBareOnWindows(t)
	if !stagedIsolated(t) {
		return
	}
	fixture := failedCrossHarnessParent(t)
	const id = core.LatchRelaySession
	ref, image := parentMirrorImage(t)
	source := core.AttachmentStoreWorker(t.TempDir())
	requireNoError(t, source.Install(&ref, image))
	// Only the image is referenced by the retained prompt.
	data := []byte("unrelated attachment")
	file, err := core.NewFileAttachmentRef(data, "other.txt", "text/plain")
	requireNoError(t, err)
	requireNoError(t, source.InstallFile(&file, data))
	artifacts := parentAttachmentArtifacts(t, &source)
	artifacts = append(artifacts, core.NativeArtifact{RelativePath: "projects/claude-history.jsonl", Data: core.NativeArtifactDataBytes("{}\n"), Mode: 0600})
	repo := NetworkCheckpointRepository(id)
	repo.StagedPatch = []byte("unrelated staged changes")
	input := CheckpointArchiveInput(id, 10, []checkpoint.RepositorySnapshot{repo}, artifacts)
	input.CanonicalSession.Transcript = resumeOriginClaudePriorSnapshot().Transcript
	input.Session.HarnessKind = core.HarnessKindClaude
	input.Session.ProfileID = InPlaceSourceProfile
	archive := WriteCheckpointArchiveInput(t.TempDir(), id, input)
	if mirror {
		archive.CreatedAt = "2000-01-01T00:00:00Z"
		fields := core.SyncWorkerFields{NativeUseEvidence: &core.NativeSessionUseEvidence{Version: 1, NativeSessionID: "claude-history", Usage: core.NativeSessionUseUnknown}}
		publishVerifiedMirror(t, fixture, fields, "projects/claude-history.jsonl")
		setMirrorCheckpoint(t, fixture, &archive)
	} else {
		record := fixture.Controller.State.Sessions.GetMut(id)
		record.Checkpoint = &archive
		requireNoError(t, store.SaveSession(record))
	}
	projection := core.MaterializedSessionEmpty(id)
	projection.QueuedPrompts = []core.MaterializedQueuedPrompt{{CommandID: "inspect-image", QueuedAtMs: 2, Content: []any{ref.ContentBlock()}}}
	requireNoError(t, store.SaveMaterializedSession(&projection))
	seed, notices := recoverCrossHarnessParent(t, fixture)
	if strings.Contains(strings.Join(notices, "\n"), "could not recover its image attachments") {
		t.Fatalf("unexpected missing image notice: %v", notices)
	}
	requireParentImageDispatch(t, fixture, seed, "inspect-image")
}

func TestRecoveryOfFailedCrossHarnessQuotaMirror(t *testing.T) {
	recoverParentQuotaImage(t, true)
}

func TestRecoveryOfFailedCrossHarnessQuotaArchive(t *testing.T) {
	recoverParentQuotaImage(t, false)
}

func recoverParentQuotaImage(t *testing.T, mirror bool) {
	t.Helper()
	skipLocalBareOnWindows(t)
	if !stagedIsolated(t) {
		return
	}
	fixture := failedCrossHarnessParent(t)
	const id = core.LatchRelaySession
	ref, image := parentMirrorImage(t)
	block, err := json.Marshal(ref.ContentBlock())
	requireNoError(t, err)
	restart := core.RestartContinuationID("inspect-image")
	input := CheckpointArchiveInput(id, 7, nil, nil)
	capture := &input.CanonicalSession
	capture.QueuedPrompts = []core.CanonicalQueuedPrompt{{CommandID: restart, QueuedAtMs: 2, Content: []json.RawMessage{json.RawMessage(`{"type":"text","text":"inspect this"}`)}}}
	projection, err := transcript.MaterializedSessionFromCanonical(id, capture)
	requireNoError(t, err)
	requireNoError(t, store.SaveMaterializedSession(&projection))
	// The projection has the task text. Only the worker's claim names the image.
	capture.Mailbox = &core.CanonicalMailbox{QuotaInput: core.CanonicalQuotaInput{Claimed: map[string][]json.RawMessage{restart: {block}}}}
	record := fixture.Controller.State.Sessions.GetMut(id)
	if mirror {
		active := "another-active-command"
		capture.Mailbox.QuotaInput.Claimed[active] = []json.RawMessage{json.RawMessage(`{"type":"text","text":"unrelated active input"}`)}
		fields := core.SyncWorkerFields{
			Ordinal: capture.EventFrontier, QueuedPrompts: &capture.QueuedPrompts, ActivePromptID: &active,
			Mailbox:           core.CheckpointMailboxRead{Mailbox: *capture.Mailbox},
			NativeUseEvidence: &core.NativeSessionUseEvidence{Version: 1, NativeSessionID: "claude-history", Usage: core.NativeSessionUseUnknown},
		}
		publishVerifiedMirror(t, fixture, fields, "projects/claude-history.jsonl", image)
	} else {
		source := core.AttachmentStoreWorker(t.TempDir())
		requireNoError(t, source.Install(&ref, image))
		input.NativeArtifacts = parentAttachmentArtifacts(t, &source)
		input.Session.HarnessKind = core.HarnessKindClaude
		input.Session.ProfileID = InPlaceSourceProfile
		archive := WriteCheckpointArchiveInput(t.TempDir(), id, input)
		record.Checkpoint = &archive
		requireNoError(t, store.SaveSession(record))
	}
	seed, notices := recoverCrossHarnessParent(t, fixture)
	if seed.Mailbox == nil {
		t.Fatalf("lost quota mailbox for %s, notices = %v", restart, notices)
	}
	quota := seed.Mailbox.QuotaInput
	if len(quota.Pending) != 0 || len(quota.Claimed) != 1 || len(quota.Claimed[restart]) != 1 {
		t.Fatalf("want only restart image claim for %s, got %+v", restart, quota)
	}
	requireParentImageDispatch(t, fixture, seed, restart)
}

func requireParentImageDispatch(t *testing.T, fixture *InPlaceFixture, seed core.RestoredRelaySeed, commandID string) {
	t.Helper()
	const id = core.LatchRelaySession
	spec := parentAttachmentRestoreSpec(t, fixture)
	if !spec.RestoreAttachments {
		t.Fatal("missing image archive")
	}
	if _, err := os.Stat(spec.ArchivePath); !os.IsNotExist(err) {
		t.Errorf("expected a cleaned-up transient archive, got %q: %v", spec.ArchivePath, err)
	}
	spec.ArchivePath = filepath.Join(fixture.WorkerRoot, "captured.hel.zip")
	verified, err := checkpoint.VerifyArchiveStreaming(spec.ArchivePath)
	requireNoError(t, err)
	if len(verified.CanonicalSession.Transcript) != 0 || len(verified.CanonicalSession.QueuedPrompts) != 0 || verified.CanonicalSession.Mailbox != nil {
		t.Fatal("foreign conversation or queue was staged with attachments")
	}
	ref, _ := parentMirrorImage(t)
	var native []string
	for _, payload := range verified.Manifest.Payloads {
		if payload.Role.Kind == core.PayloadRoleNativeArtifact {
			native = append(native, filepath.ToSlash(payload.Role.RelativePath))
		}
	}
	if len(verified.Manifest.Repositories) != 0 || len(native) != 1 || native[0] != core.ArchiveAttachmentDir+"/"+ref.Sha256 {
		t.Fatalf("expected only requested image, got repositories=%d native=%v", len(verified.Manifest.Repositories), native)
	}
	// Replay the recorded worker request into a fresh relay.
	spec.WorkspaceRoot, spec.RelayRoot = t.TempDir(), t.TempDir()
	_, err = checkpoint.RestoreMissingParentCheckpoint(&spec, nil, &seed)
	requireNoError(t, err)
	relay, err := worker.DurableRelayOpenForHarness(spec.RelayRoot, id, "1.0.0", core.HarnessKindCodex, nil)
	requireNoError(t, err)
	defer relay.Shutdown()
	_, err = relay.RecordObservation(core.RelayObservationSessionConfigured{})
	requireNoError(t, err)
	claimed, err := relay.ClaimPendingCommands(true)
	requireNoError(t, err)
	if len(claimed) != 1 || claimed[0].CommandID != commandID {
		t.Fatalf("claimed %+v", claimed)
	}
	prompt, err := worker.StandInDispatchedPrompt(relay.Root(), claimed[0])
	requireNoError(t, err)
	for _, block := range prompt {
		if block.Image != nil && block.Image.Data == parentMirrorPNG && block.Image.URI == nil {
			return
		}
	}
	t.Fatalf("dispatched prompt lacks checkpoint image: %+v", prompt)
}

const parentMirrorPNG = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP4z8DwHwAFgAI/yZmaPdoAAAAASUVORK5CYII="

func parentMirrorImage(t *testing.T) (core.AttachmentRef, []byte) {
	t.Helper()
	image, err := base64.StdEncoding.DecodeString(parentMirrorPNG)
	requireNoError(t, err)
	ref, err := core.NewAttachmentRef(image, "image/png", 1, 1)
	requireNoError(t, err)
	return ref, image
}

func parentAttachmentArtifacts(t *testing.T, source *core.AttachmentStore) []core.NativeArtifact {
	t.Helper()
	var artifacts []core.NativeArtifact
	requireNoError(t, source.VisitArchiveArtifacts(func(a core.NativeArtifact) error {
		artifacts = append(artifacts, a)
		return nil
	}))
	return artifacts
}

func olderParentCheckpoint(t *testing.T, source *core.AttachmentStore) core.CheckpointMetadata {
	t.Helper()
	const id = core.LatchRelaySession
	artifacts := parentAttachmentArtifacts(t, source)
	input := CheckpointArchiveInput(id, 0, nil, artifacts)
	input.Session.HarnessKind = core.HarnessKindClaude
	input.Session.ProfileID = InPlaceSourceProfile
	archive := WriteCheckpointArchiveInput(t.TempDir(), id, input)
	archive.CreatedAt = "2000-01-01T00:00:00Z"
	return archive
}

func TestRecoveryOfFailedCrossHarnessMirrorAttachments(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !stagedIsolated(t) {
		return
	}
	fixture := failedCrossHarnessParent(t)
	ref, image := parentMirrorImage(t)
	fields := core.SyncWorkerFields{NativeUseEvidence: &core.NativeSessionUseEvidence{Version: 1, NativeSessionID: "claude-history", Usage: core.NativeSessionUseUnknown}}
	selection := publishVerifiedMirror(t, fixture, fields, "projects/claude-history.jsonl", image)
	group := parentAttachmentGroup{promptID: "inspect-image", images: []core.AttachmentRef{ref}}
	want := map[string]string{core.ArchiveAttachmentDir + "/" + ref.Sha256: ref.Sha256}
	check := func(selection restoreSelection) {
		t.Helper()
		record := fixture.Controller.State.Sessions.GetMut(core.LatchRelaySession)
		transient, archive, err := fixture.Controller.stageParentAttachments(record, &selection, []parentAttachmentGroup{group})
		requireNoError(t, err)
		if transient == nil {
			t.Fatal("expected transient archive for mirror image")
		}
		defer func() { requireNoError(t, transient.Close()) }()
		verified, err := checkpoint.VerifyArchiveStreaming(archive.ArchivePath)
		requireNoError(t, err)
		got := map[string]string{}
		for _, payload := range verified.Manifest.Payloads {
			if payload.Role.Kind == core.PayloadRoleNativeArtifact {
				got[filepath.ToSlash(payload.Role.RelativePath)] = payload.Sha256
			}
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("native payloads = %v, want only requested attachments %v", got, want)
		}
	}
	check(selection)

	// Only the older checkpoint has the file named alongside the mirror image.
	data := []byte("check this file")
	file, err := core.NewFileAttachmentRef(data, "task.txt", "text/plain")
	requireNoError(t, err)
	source := core.AttachmentStoreWorker(t.TempDir())
	requireNoError(t, source.InstallFile(&file, data))
	archive := olderParentCheckpoint(t, &source)
	group.files = []core.FileAttachmentRef{file}
	want[core.ArchiveAttachmentDir+"/"+file.Sha256] = file.Sha256
	check(setMirrorCheckpoint(t, fixture, &archive))

	// A rejected checkpoint must not take the mirror's own image with it.
	archive.Sha256 = strings.Repeat("0", 64)
	delete(want, core.ArchiveAttachmentDir+"/"+file.Sha256)
	check(setMirrorCheckpoint(t, fixture, &archive))
}

// publishVerifiedMirror publishes native history and optional image blobs.
func publishVerifiedMirror(t *testing.T, fixture *InPlaceFixture, fields core.SyncWorkerFields, nativeFile string, images ...[]byte) restoreSelection {
	t.Helper()
	const id = core.LatchRelaySession
	files := MirrorGitParts(id, []string{HostCheckoutRepository})
	root := core.CurrentDataLayout().SessionMirrorBuildDir(id, "")
	data, err := core.SerdeJSON(fields)
	requireNoError(t, err)
	requireNoError(t, os.WriteFile(filepath.Join(root, "fixture-fields"), data, 0600))
	files[len(files)-1] = wholeFileManifestEntry("fields.json", "fixture-fields", data)
	history := []byte("{}\n")
	requireNoError(t, os.WriteFile(filepath.Join(root, "history"), history, 0600))
	files = append(files, wholeFileManifestEntry("native/"+nativeFile, "history", history))
	for _, image := range images {
		ref, err := core.NewAttachmentRef(image, "image/png", 1, 1)
		requireNoError(t, err)
		requireNoError(t, os.WriteFile(filepath.Join(root, ref.Sha256), image, 0600))
		files = append(files, wholeFileManifestEntry("native/"+core.ArchiveAttachmentDir+"/"+ref.Sha256, ref.Sha256, image))
	}
	manifest := checkpoint.Manifest{WorkerFieldsOrdinal: fields.Ordinal, Files: files, RepositoriesCovered: []string{HostCheckoutRepository}, Trigger: "test", Git: core.GitCaptureBorrowed{}}
	_, err = store.PublishTestGeneration(id, 1, int64(fields.Ordinal), "one", mustMarshalManifest(t, &manifest), false)
	requireNoError(t, err)
	return setMirrorCheckpoint(t, fixture, nil)
}

func setMirrorCheckpoint(t *testing.T, fixture *InPlaceFixture, archive *core.CheckpointMetadata) restoreSelection {
	t.Helper()
	const id = core.LatchRelaySession
	record := fixture.Controller.State.Sessions.GetMut(id)
	record.Checkpoint = archive
	requireNoError(t, store.SaveSession(record))
	selection, err := selectRestoreSource(record, &fixture.Controller.Config, restoreScopeFullRestore, nil)
	requireNoError(t, err)
	requireMirrorSource(t, selection)
	return selection
}

func TestRecoveryOfFailedCrossHarnessWithoutCopy(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !stagedIsolated(t) {
		return
	}
	fixture := failedCrossHarnessParent(t)
	const id = core.LatchRelaySession
	record := fixture.Controller.State.Sessions.GetMut(id)
	record.Checkpoint = nil
	requireNoError(t, store.SaveSession(record))
	requireNoError(t, os.RemoveAll(filepath.Join(fixture.WorkerRoot, "profile")))
	// A relay seed that continues the source conversation pins its model.
	projection := core.MaterializedSessionEmpty(id)
	projection.Configuration.Values = map[string]any{"model": "source-model"}
	requireNoError(t, store.SaveMaterializedSession(&projection))
	seed, _ := recoverCrossHarnessParent(t, fixture)
	if len(seed.AcceptedConfig) != 0 {
		t.Fatalf("restored source configuration: %v", seed.AcceptedConfig)
	}
}

// A session that names no native conversation needs nothing native from a
// recovery copy, so one that does not verify must not stop its recovery: the
// relay is rebuilt from durable state, as for a session without a copy.
func TestRecoveryOfFailedCrossHarnessWithUnverifiableCopy(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !stagedIsolated(t) {
		return
	}
	fixture := failedCrossHarnessParent(t)
	breakRecoveryCopy(t, fixture)
	_, notices := recoverCrossHarnessParent(t, fixture)
	requireUnverifiedCopyNotice(t, notices)
}

func TestRecoveryWithoutNativeSessionAndUnverifiableCopy(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !stagedIsolated(t) {
		return
	}
	installIsolatedWriter(t)
	fixture := TestFixturesInPlaceFixture(core.HarnessKindCodex, core.HarnessKindCodex)
	t.Cleanup(fixture.Drop)
	record := fixture.Controller.State.Sessions.GetMut(core.LatchRelaySession)
	record.NativeSessionID = nil
	requireNoError(t, store.SaveSession(record))
	tbSeedSessionError(t, &fixture, ctlStr("worker disappeared"))
	// An earlier parent recovery stopped before its worker was ready.
	requireNoError(t, os.WriteFile(filepath.Join(fixture.WorkerRoot, "resume-parent-recovery.json"), []byte("{}"), 0600))
	breakRecoveryCopy(t, &fixture)
	_, notices := recoverCrossHarnessParent(t, &fixture)
	requireUnverifiedCopyNotice(t, notices)
}

// breakRecoveryCopy makes the session's only recovery copy, its legacy
// archive, fail verification.
func breakRecoveryCopy(t *testing.T, fixture *InPlaceFixture) {
	t.Helper()
	record := fixture.Controller.State.Sessions.GetMut(core.LatchRelaySession)
	broken := *record.Checkpoint
	broken.Sha256 = strings.Repeat("0", 64)
	record.Checkpoint = &broken
	requireNoError(t, store.SaveSession(record))
	selection, err := selectRestoreSource(record, &fixture.Controller.Config, restoreScopeFullRestore, nil)
	requireNoError(t, err)
	if _, none := selection.Source.(restoreSourceNone); !none || len(selection.Failures) == 0 {
		t.Fatalf("recovery copy still verifies: %T", selection.Source)
	}
}

func requireUnverifiedCopyNotice(t *testing.T, notices []string) {
	t.Helper()
	joined := strings.Join(notices, "\n")
	// Once for the repair, not for the pass that only asked for preparation.
	if strings.Count(joined, "No recovery copy verified") != 1 || strings.Contains(joined, "archive ") {
		t.Fatalf("notices = %q", notices)
	}
}

func TestRecoveryOfFailedCrossHarnessWake(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !stagedIsolated(t) {
		return
	}
	fixture := failedCrossHarnessParent(t)
	const id = core.LatchRelaySession
	wake := core.GeneratedPromptMailboxWake.CommandID("01234567")
	prompt := core.CanonicalQueuedPrompt{CommandID: wake, QueuedAtMs: 1, Content: []json.RawMessage{json.RawMessage(`{"text":"saved wake","type":"text"}`)}}
	input := CheckpointArchiveInput(id, 0, nil, nil)
	input.Session.HarnessKind = core.HarnessKindClaude
	input.Session.ProfileID = InPlaceSourceProfile
	input.CanonicalSession.QueuedPrompts = []core.CanonicalQueuedPrompt{prompt}
	archive := WriteCheckpointArchiveInput(t.TempDir(), id, input)
	record := fixture.Controller.State.Sessions.GetMut(id)
	record.Checkpoint = &archive
	requireNoError(t, store.SaveSession(record))
	projection := core.MaterializedSessionEmpty(id)
	projection.QueuedPrompts = []core.MaterializedQueuedPrompt{{CommandID: wake, QueuedAtMs: 1}, projectedImagePrompt()}
	requireNoError(t, store.SaveMaterializedSession(&projection))
	seed, _ := recoverCrossHarnessParent(t, fixture)
	if spec := parentAttachmentRestoreSpec(t, fixture); spec.RestoreAttachments {
		t.Fatal("requested attachment restore without a matching blob")
	}
	if _, err := os.Stat(filepath.Join(fixture.WorkerRoot, "resume-parent-recovery.hel.zip")); !os.IsNotExist(err) {
		t.Fatalf("unexpected worker archive: %v", err)
	}
	if len(seed.QueuedPrompts) != 2 || !reflect.DeepEqual(seed.QueuedPrompts[0], prompt) || seed.QueuedPrompts[1].CommandID != "inspect-image" {
		t.Fatalf("restored queue = %+v", seed.QueuedPrompts)
	}
}

func projectedImagePrompt() core.MaterializedQueuedPrompt {
	ref := core.AttachmentRef{Sha256: strings.Repeat("a", 64), MimeType: "image/png", Size: 4, Width: 1, Height: 1}
	return core.MaterializedQueuedPrompt{CommandID: "inspect-image", QueuedAtMs: 2, Content: []any{ref.ContentBlock()}}
}

func parentAttachmentRestoreSpec(t *testing.T, fixture *InPlaceFixture) checkpoint.CheckpointRestoreSpec {
	t.Helper()
	var spec checkpoint.CheckpointRestoreSpec
	requireNoError(t, json.Unmarshal(tbReadFile(t, filepath.Join(fixture.WorkerRoot, "resume-parent-recovery.json")), &spec))
	if spec.RestoreNative {
		t.Fatal("attempted native restore after failed cross-harness reload")
	}
	return spec
}

// A wake whose prompt only the verified mirror holds: the mirror's worker
// fields give it back, and a wake no copy holds is still reported lost.
// A new conversation also needs the tasks behind both restart notes.
func TestRecoveryOfFailedCrossHarnessMirrorWake(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !stagedIsolated(t) {
		return
	}
	fixture := failedCrossHarnessParent(t)
	const id = core.LatchRelaySession
	held := core.GeneratedPromptMailboxWake.CommandID("01234567")
	missing := core.GeneratedPromptMailboxWake.CommandID("89abcdef")
	restarted := core.RestartContinuationID(core.GeneratedPromptMailboxWake.CommandID("fedcba98"))
	content := []json.RawMessage{json.RawMessage(`{"text":"mirror wake","type":"text"}`)}
	fields := core.SyncWorkerFields{
		Mailbox:           core.CheckpointMailboxRead{WakePrompts: map[string][]json.RawMessage{held: content, restarted: content}},
		NativeUseEvidence: &core.NativeSessionUseEvidence{Version: 1, NativeSessionID: "claude-history", Usage: core.NativeSessionUseUnknown},
	}
	publishVerifiedMirror(t, fixture, fields, "projects/claude-history.jsonl")
	projection := core.MaterializedSessionEmpty(id)
	user := core.RestartContinuationID("user-task")
	projection.QueuedPrompts = []core.MaterializedQueuedPrompt{
		{CommandID: held, QueuedAtMs: 1},
		{CommandID: missing, QueuedAtMs: 2},
		{CommandID: restarted, QueuedAtMs: 3},
		{CommandID: user, QueuedAtMs: 4, Content: []any{map[string]any{"type": "text", "text": "finish the test"}}},
	}
	requireNoError(t, store.SaveMaterializedSession(&projection))
	seed, notices := recoverCrossHarnessParent(t, fixture)
	if len(seed.QueuedPrompts) != 3 || seed.QueuedPrompts[0].CommandID != held || !reflect.DeepEqual(seed.QueuedPrompts[0].Content, content) || seed.QueuedPrompts[1].CommandID != restarted || seed.QueuedPrompts[2].CommandID != user {
		t.Fatalf("restarted wake missing from recovered queue: %+v", seed.QueuedPrompts)
	}
	if !strings.Contains(parentRestartTask(t, seed.QueuedPrompts[1]), "mirror wake") || !strings.Contains(parentRestartTask(t, seed.QueuedPrompts[2]), "finish the test") {
		t.Errorf("interrupted tasks = %+v", seed.QueuedPrompts)
	}
	requireLostWakeNotices(t, notices, 1)
}

// The full mirror restore, which keeps the session's native conversation,
// takes the same wake prompt from the mirror as the relay-only recovery does,
// and also a restarted wake the mirror held as a restart: the restored
// conversation holds that wake's turn.
func TestMirrorParentRecoveryRestoresAWakeOnlyTheMirrorHolds(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !stagedIsolated(t) {
		return
	}
	seed, notices, nativeSessionID := recoverParentFromMirror(t, true)
	if !reflect.DeepEqual(seed.QueuedPrompts, mirrorParentRecoveryWant(true)) {
		t.Fatalf("restored queue = %+v, want %+v", seed.QueuedPrompts, mirrorParentRecoveryWant(true))
	}
	requireLostWakeNotices(t, notices, 0)
	if nativeSessionID == nil {
		t.Fatal("the recovered session names no native conversation")
	}
}

// A mirror that names a native conversation but holds none of its files
// gives the recovery no conversation to continue. A restarted wake would
// send only the recovery note to a fresh conversation, so it is reported
// lost, and the session still names no native conversation.
func TestMirrorParentRecoveryWithoutAConversationReportsARestartedWakeLost(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !stagedIsolated(t) {
		return
	}
	seed, notices, nativeSessionID := recoverParentFromMirror(t, false)
	if !reflect.DeepEqual(seed.QueuedPrompts, mirrorParentRecoveryWant(false)) {
		t.Fatalf("restored queue = %+v, want %+v", seed.QueuedPrompts, mirrorParentRecoveryWant(false))
	}
	requireLostWakeNotices(t, notices, 1)
	if nativeSessionID != nil {
		t.Fatalf("the session names native conversation %q the mirror does not hold", *nativeSessionID)
	}
}

var (
	mirrorParentRecoveryHeld      = core.GeneratedPromptMailboxWake.CommandID("01234567")
	mirrorParentRecoveryRestarted = core.RestartContinuationID(core.GeneratedPromptMailboxWake.CommandID("fedcba98"))
	mirrorParentRecoveryContent   = []json.RawMessage{json.RawMessage(`{"text":"mirror wake","type":"text"}`)}
)

// mirrorParentRecoveryWant is the queue the recovery restores: the held
// wake, and the restarted one only when the recovery continues the mirror's
// conversation.
func mirrorParentRecoveryWant(continues bool) []core.CanonicalQueuedPrompt {
	want := []core.CanonicalQueuedPrompt{{CommandID: mirrorParentRecoveryHeld, QueuedAtMs: 1, Content: mirrorParentRecoveryContent}}
	if continues {
		want = append(want, core.CanonicalQueuedPrompt{CommandID: mirrorParentRecoveryRestarted, QueuedAtMs: 2, Content: mirrorParentRecoveryContent})
	}
	return want
}

// recoverParentFromMirror recovers a same-harness parent whose runtime is
// gone through the full mirror restore, from a mirror holding the prompts of
// a queued wake and of a restarted one. With holdsConversation, the mirror
// holds the session's native conversation; without, the session names none
// and the mirror names one but holds only an unrelated native file. It
// returns the relay seed, the notices and the session's native session ID
// after the recovery.
func recoverParentFromMirror(t *testing.T, holdsConversation bool) (core.RestoredRelaySeed, []string, *string) {
	t.Helper()
	installIsolatedWriter(t)
	fixture := TestFixturesInPlaceFixture(core.HarnessKindClaude, core.HarnessKindClaude)
	t.Cleanup(fixture.Drop)
	const id = core.LatchRelaySession
	tbSeedSessionError(t, &fixture, ctlStr("worker disappeared"))
	// An earlier parent recovery stopped before its worker was ready.
	requireNoError(t, os.WriteFile(filepath.Join(fixture.WorkerRoot, "resume-parent-recovery.json"), []byte("{}"), 0600))
	script := filepath.Join(fixture.WorkerRoot, "hel.script")
	restored := "restore-checkpoint)\n    printf '%s\\n' '{\"native_restored\":true,\"relay_restored\":true}'\n"
	body := strings.Replace(string(tbReadFile(t, script)), "restore-checkpoint)\n", restored, 1)
	if !strings.Contains(body, "relay_restored") {
		t.Fatal("the stand-in worker has no restore-checkpoint step")
	}
	requireNoError(t, os.WriteFile(script, []byte(body), 0o755))
	fields := core.SyncWorkerFields{Mailbox: core.CheckpointMailboxRead{WakePrompts: map[string][]json.RawMessage{
		mirrorParentRecoveryHeld:      mirrorParentRecoveryContent,
		mirrorParentRecoveryRestarted: mirrorParentRecoveryContent,
	}}}
	record := fixture.Controller.State.Sessions.GetMut(id)
	if record.NativeSessionID == nil || *record.NativeSessionID == "" {
		t.Fatal("the fixture names no native conversation")
	}
	nativeFile := "projects/" + *record.NativeSessionID + ".jsonl"
	if !holdsConversation {
		fields.NativeUseEvidence = &core.NativeSessionUseEvidence{Version: 1, NativeSessionID: *record.NativeSessionID, Usage: core.NativeSessionUseUnknown}
		nativeFile = "settings.json"
		record.NativeSessionID = nil
		requireNoError(t, store.SaveSession(record))
	}
	publishVerifiedMirror(t, &fixture, fields, nativeFile)
	projection := core.MaterializedSessionEmpty(id)
	projection.QueuedPrompts = []core.MaterializedQueuedPrompt{{CommandID: mirrorParentRecoveryHeld, QueuedAtMs: 1}, {CommandID: mirrorParentRecoveryRestarted, QueuedAtMs: 2}}
	requireNoError(t, store.SaveMaterializedSession(&projection))
	recorder, _ := driveParentRecovery(t, &fixture)
	var spec checkpoint.CheckpointRestoreSpec
	requireNoError(t, json.Unmarshal(tbReadFile(t, filepath.Join(fixture.WorkerRoot, "resume-parent-recovery.json")), &spec))
	if !spec.RestoreNative {
		t.Fatal("the recovery did not restore native files from the mirror")
	}
	var seed core.RestoredRelaySeed
	requireNoError(t, json.Unmarshal(tbReadFile(t, filepath.Join(fixture.WorkerRoot, "resume-parent-current-seed.json")), &seed))
	return seed, recorder.Notices(), tbLoadSession(t).NativeSessionID
}

// requireLostWakeNotices requires the notices to report count lost wakes.
func requireLostWakeNotices(t *testing.T, notices []string, count int) {
	t.Helper()
	var reported []string
	for _, notice := range notices {
		if strings.Contains(notice, "queued message") {
			reported = append(reported, notice)
		}
	}
	wantNotices := 0
	if count != 0 {
		wantNotices = 1
	}
	if len(reported) != wantNotices || (count != 0 && reported[0] != lostWakesNotice(count).English()) {
		t.Fatalf("lost wake notices = %q, want %d lost", reported, count)
	}
}

func failedCrossHarnessParent(t *testing.T) *InPlaceFixture {
	t.Helper()
	installIsolatedWriter(t)
	fixture := TestFixturesInPlaceFixture(core.HarnessKindCodex, core.HarnessKindClaude)
	t.Cleanup(fixture.Drop)
	op := InPlaceOperation(&fixture.Controller, InPlaceDestinationProfile)
	op.InPlaceState.FenceDispatch("relay-store")
	requireNoError(t, store.SaveMoveOperation(&op))
	requireNoError(t, fixture.Controller.settleInPlaceReloadFailure(&op, committedReloadFailure{message: "startup failed"}))
	if tbLoadMove(t).InPlaceState.DestinationCommitted() || tbLoadSession(t).LastProfile != InPlaceDestinationProfile {
		t.Fatal("expected failed reload on destination with fence released")
	}
	requireNoError(t, os.WriteFile(filepath.Join(fixture.WorkerRoot, "resume-parent-recovery.json"), []byte("{}"), 0600))
	return &fixture
}

func recoverCrossHarnessParent(t *testing.T, fixture *InPlaceFixture) (core.RestoredRelaySeed, []string) {
	t.Helper()
	recorder, executor := driveParentRecovery(t, fixture)
	parentAttachmentRestoreSpec(t, fixture)
	var launch core.WorkerLaunchConfig
	requireNoError(t, json.Unmarshal(executor.settings, &launch))
	data := tbReadFile(t, filepath.Join(fixture.WorkerRoot, "resume-parent-current-seed.json"))
	if launch.NativeSessionID != nil || tbLoadSession(t).NativeSessionID != nil || strings.Contains(string(data), "claude-history") {
		t.Fatal("source native history survived in launch, session or seed")
	}
	if _, err := os.Stat(filepath.Join(launch.HarnessHome, "projects", "claude-history.jsonl")); !os.IsNotExist(err) {
		t.Fatalf("source history in destination: %v", err)
	}
	var seed core.RestoredRelaySeed
	requireNoError(t, json.Unmarshal(data, &seed))
	return seed, recorder.Notices()
}

// Save the exact ZIP the stand-in worker sees before repair removes it.
type parentArchiveRecorder struct {
	core.CommandExecutor
	t       *testing.T
	fixture *InPlaceFixture
}

func (r parentArchiveRecorder) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	if command.Purpose == "rebuild missing parent relay from durable state" {
		spec := parentAttachmentRestoreSpec(r.t, r.fixture)
		if spec.RestoreAttachments {
			if err := copyFileWithPermissions(spec.ArchivePath, filepath.Join(r.fixture.WorkerRoot, "captured.hel.zip")); err != nil {
				return core.CommandOutput{}, err
			}
		}
	}
	return r.CommandExecutor.Execute(command)
}

// driveParentRecovery resumes the fixture's session through both passes of a
// parent data recovery and stops at the start of the worker it repairs.
func driveParentRecovery(t *testing.T, fixture *InPlaceFixture) (*RecordingProcessExecutor, *fenceFixtureExecutor) {
	t.Helper()
	const id = core.LatchRelaySession
	c := &fixture.Controller

	recorder := stagedMoveExecutor()
	// Stop before the stand-in relay reports a new native session.
	recorder.FailPurpose = ctlStr("start detached Mjolnir worker")
	executor := newFenceFixtureExecutor(t, parentArchiveRecorder{recorder, t, fixture})
	admission := store.SessionAdmission(id)
	defer admission.Release()
	owner, err := store.WorkerPermitAcquire(context.Background(), id, &admission)
	requireNoError(t, err)
	defer owner.Release()
	ctx := owner.Scope(context.Background())
	backend, _, err := c.workerPlacement(ctx, id)
	requireNoError(t, err)
	if got := classifyResumeEnvironment(ctx, c, id, executor); reflect.TypeOf(got) != reflect.TypeOf(resumeEnvironmentParentDataMissing{}) {
		t.Fatalf("environment = %T", got)
	}
	record := tbLoadSession(t)
	resume := func(prep LifecycleWorker) error {
		_, err := c.ResumeSessionWithConfirmedLoss(ctx, id, record.LastProfile, record.TargetTemplateID, store.SessionResumeOptions{}, nil, nil, executor, func() {}, nil, prep, nil)
		return err
	}
	// Resume first asks for worker preparation, then repairs with it.
	request := errors.New("prepare worker")
	if err := resume(LifecycleWorker{Request: request}); !errors.Is(err, request) {
		t.Fatalf("first repair pass: %v", err)
	}
	err = resume(LifecycleWorker{Prepared: &PreparedWorker{Backend: backend}})
	if err == nil || !strings.Contains(err.Error(), *recorder.FailPurpose) {
		t.Fatalf("expected worker start, got %v", err)
	}
	return recorder, executor
}

// The SSH container disappeared after
// Move woke a parked session and before the worker reported readiness.
func TestResumeMissingSSHContainerDuringParkedMove(t *testing.T) {
	for _, scenario := range []string{"source", "replacement", "retired", "source-absent", "source-fresh", "source-mirror", "source-unknown", "source-foreign", "source-retry", "source-resume"} {
		t.Run(scenario, func(t *testing.T) { testParkedMoveRepair(t, scenario) })
	}
}

func testParkedMoveRepair(t *testing.T, scenario string) {
	if !taInChild(t, "MJ_MOVE_REFUSAL_CHILD", core.TestWorkerExecutable()) {
		return
	}
	installIsolatedWriter(t)
	fixture := parkedMoveFixture(t)
	c := &fixture.Controller
	const id = core.LatchRelaySession
	session := c.State.Sessions.GetMut(id)
	if scenario == "source-fresh" || scenario == "source-resume" {
		session.NativeSessionID = nil
	}
	if scenario == "source-mirror" {
		publishVerifiedMirror(t, fixture, core.SyncWorkerFields{}, "projects/source-thread.jsonl")
	}
	requireNoError(t, store.SaveSession(session))
	op := InPlaceOperation(c, InPlaceDestinationProfile)
	op.Phase = core.MovePhaseDestinationStarting
	requireNoError(t, store.SaveMoveOperation(&op))
	ctx := t.Context()
	owner, err := store.WorkerTestPermit(ctx, id, "wake parked Move")
	requireNoError(t, err)
	destination := *session
	destination.LastProfile = InPlaceDestinationProfile
	err = owner.BeginUnpark(owner.ScopeBlocking(ctx), session.Target, &destination, nil, &core.ParkedMoveCut{Cursor: core.RelayCursor{Digest: core.RelayEventGenesisDigest}})
	requireNoError(t, err)
	owner.Release()
	checkParkedMoveRepair(t, scenario, c, nil)
}

func checkParkedMoveRepair(t *testing.T, scenario string, c *Controller, target core.CommandExecutor) {
	t.Helper()
	const id = core.LatchRelaySession
	ctx := t.Context()
	session := tbLoadSession(t)
	scenario, mode, _ := strings.Cut(scenario, "-")
	if scenario != "source" {
		owner, err := store.WorkerTestPermit(ctx, id, "restart destination")
		requireNoError(t, err)
		scoped := owner.ScopeBlocking(ctx)
		requireNoError(t, owner.SettleDeadRestart(scoped, session.Target))
		requireNoError(t, owner.BeginRestart(scoped, session.Target, core.WorkerBuildID()))
		for _, phase := range []store.WorkerRestartPhase{store.WorkerRestartPhaseSwapping, store.WorkerRestartPhaseAwaitingReadiness} {
			requireNoError(t, store.AdvanceWorkerRestart(scoped, id, owner.BootID(), phase))
		}
		if scenario == "retired" {
			requireNoError(t, owner.SettleDeadRestart(scoped, session.Target))
		}
		owner.Release()
	}
	before := tbLoadSession(t)
	boot, err := store.LoadWorkerRestart(id)
	requireNoError(t, err)
	if before.State != core.SessionStateRunning || (boot == nil) != (scenario == "retired") || (boot != nil && boot.HasParkedSource != (scenario == "source")) {
		t.Fatalf("unexpected wake state %s, boot %+v", before.State, boot)
	}
	saved, err := store.LoadMoveOperation(id)
	requireNoError(t, err)
	c.State.Sessions.Insert(id, *before)
	if target != nil {
		backend, root, errPlacement := c.workerPlacement(ctx, id)
		requireNoError(t, errPlacement)
		repair, errPermit := store.WorkerTestPermit(ctx, id, "repair dead worker")
		requireNoError(t, errPermit)
		err = workerstaging.SettleDeadWorkerForRepair(repair.ScopeBlocking(ctx), repair, before.Target, target, &backend, root)
		repair.Release()
	} else {
		checkFailure := func() {
			t.Helper()
			current := tbLoadSession(t)
			remaining, err := store.LoadWorkerRestart(id)
			requireNoError(t, err)
			failed := tbLoadMove(t)
			requireSwitchedInPlaceNotice(t, saved.OperationID, saved.SwitchedInPlaceNotice(core.InPlaceMoveFailedAfterSwitch).English())
			if remaining != nil || failed.Phase != core.MovePhaseFailed || failed.OperationID != saved.OperationID ||
				current.State != core.SessionStateError || current.LastProfile != InPlaceDestinationProfile ||
				!reflect.DeepEqual(before.Target, current.Target) || !reflect.DeepEqual(before.AdditionalMounts, current.AdditionalMounts) {
				t.Errorf("expected failed Move on retained destination, got boot=%v phase=%v state=%v profile=%v", remaining != nil, failed.Phase, current.State, current.LastProfile)
			}
		}
		executor := newParkedMoveRepairTarget(t, mode, checkFailure)
		if mode == "retry" || mode == "resume" {
			admission := store.SessionAdmission(id)
			returned, err := c.settlePendingParkedMoveBoot(ctx, &admission, id, saved.OperationID, executor)
			admission.Release()
			if returned || err == nil || !strings.Contains(err.Error(), "Resume") {
				t.Errorf("retry returned=%v err=%v", returned, err)
			}
			checkFailure()
			if mode == "retry" {
				return
			}
			// The daemon was replaced after recording the failure, before Resume.
			state, err := store.LoadState()
			requireNoError(t, err)
			c = &Controller{Config: c.Config, State: state}
		}
		accepted := false
		err = store.WorkerTestScopeAsync(ctx, id, func(ctx context.Context) error {
			_, err := c.ResumeSessionWithConfirmedLoss(ctx, id, before.LastProfile, before.TargetTemplateID, store.SessionResumeOptions{}, nil, TargetLossClassificationMissing{}, executor, func() { accepted = true }, nil, LifecycleWorker{}, nil)
			return err
		})
		switch mode {
		case "unknown", "foreign":
			if err == nil || accepted {
				t.Errorf("accepted=%v err=%v", accepted, err)
			}
		case "absent":
			if err == nil || tbLoadSession(t).State != core.SessionStateLost || tbLoadMove(t).Phase != core.MovePhaseCancelled {
				t.Errorf("expected lost, got %v phase=%v err=%v", tbLoadSession(t).State, tbLoadMove(t).Phase, err)
			}
			return
		case "fresh", "mirror", "resume":
			if !accepted || !executor.recreated || executor.starts != 1 || executor.restored != (mode == "mirror") || err != nil || tbLoadSession(t).State != core.SessionStateRunning {
				t.Errorf("accepted=%v recreated=%v starts=%d restored=%v state=%v err=%v", accepted, executor.recreated, executor.starts, executor.restored, tbLoadSession(t).State, err)
			}
			return
		default:
			checkFailure()
			if !accepted || executor.recreated || err == nil || !strings.Contains(err.Error(), "no recovery copy holds the missing parent history") {
				t.Errorf("accepted=%v recreated=%v err=%v", accepted, executor.recreated, err)
			}
			return
		}
	}
	if scenario != "source" {
		if _, ok := core.RefusalOf(err); !ok || !strings.Contains(err.Error(), "destination worker is still starting") || strings.Contains(err.Error(), "--cancel") {
			t.Errorf("expected destination startup refusal without cancellation, got %v", err)
		}
	}
	remaining, err := store.LoadWorkerRestart(id)
	requireNoError(t, err)
	after, err := store.LoadMoveOperation(id)
	requireNoError(t, err)
	closing, err := store.MoveHasCloseRequest(id, saved.OperationID)
	requireNoError(t, err)
	if !reflect.DeepEqual(remaining, boot) || !reflect.DeepEqual(after, saved) || closing || tbLoadSession(t).State != core.SessionStateRunning {
		t.Errorf("repair changed running Move: boot=%+v move=%+v closing=%v", remaining, after, closing)
	}
	if scenario == "source" {
		owned, err := store.ParkedMoveOwnsBoot(id)
		requireNoError(t, err)
		if !owned {
			t.Error("Move lost its parked source")
		}
		return
	}
	observer, err := store.WorkerTestPermit(ctx, id, "observe destination")
	requireNoError(t, err)
	defer observer.Release()
	receipt := &store.ParkedMoveReceipt{MoveID: saved.OperationID, State: store.ParkedMoveApplied}
	if boot != nil {
		receipt.BootID = boot.OperationID
	}
	_, err = store.ObserveWorkerRestartOutcome(observer, before.Target, &core.ManagedSessionSnapshot{
		WorkerBuild: ctlStr(core.WorkerBuildID()),
		Operational: core.NewSharedSnapshot(core.RelayOperationalState{NativeSessionID: ctlStr("destination-thread"), LatestDigest: core.RelayEventGenesisDigest}),
	}, receipt)
	requireNoError(t, err)
	done, err := store.LoadMoveOperation(id)
	requireNoError(t, err)
	if done == nil || done.Phase != core.MovePhaseCompleted {
		t.Fatalf("receipt did not complete Move: %+v", done)
	}
}

type parkedMoveRepairTarget struct {
	*checkpointTestsExecutor
	recreated, restored bool
	starts              int
}

func newParkedMoveRepairTarget(t *testing.T, mode string, checkFailure func()) *parkedMoveRepairTarget {
	t.Helper()
	const id = core.LatchRelaySession
	repair := &parkedMoveRepairTarget{}
	bin := t.TempDir()
	core.InstallFakeCommand(bin, "ssh", LatchRelayProxyCommand(t.TempDir())+"\n")
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv(core.LatchRelayMaxProtocol, strconv.Itoa(int(core.RelayProtocolVersion)))
	launch := &launchFixtureExecutor{ctlTestExecutor: &ctlTestExecutor{execute: func(cmd *core.CommandSpec) (core.CommandOutput, error) {
		return core.CommandOutput{}, errors.New("unexpected launch command: " + cmd.Purpose)
	}}}
	// SSH quotes the worker subcommand and its flags together. The launch fixture expects individual arguments.
	remote := func(cmd *core.CommandSpec) *core.CommandSpec {
		copy := *cmd
		copy.Args = strings.Fields(strings.ReplaceAll(strings.Join(cmd.Args, " "), "'", ""))
		return &copy
	}
	repair.checkpointTestsExecutor = &checkpointTestsExecutor{executeWithStdin: func(cmd *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
		if strings.Contains(strings.Join(cmd.Args, " "), "publish-launch") {
			return launch.ExecuteWithStdin(remote(cmd), input)
		}
		_, err := io.Copy(io.Discard, input)
		return core.CommandOutput{}, err
	}, execute: func(cmd *core.CommandSpec) (core.CommandOutput, error) {
		args := strings.Join(cmd.Args, " ")
		if strings.Contains(args, "build-id") {
			return core.CommandOutput{Stdout: []byte(core.WorkerBuildID())}, nil
		}
		if strings.Contains(args, "finish-cutover") || strings.Contains(args, "read-launch") {
			return launch.Execute(remote(cmd))
		}
		switch cmd.Purpose {
		case "check negotiated profile receiver support":
			return core.CommandOutput{Status: 127}, nil
		case "detect target platform":
			return core.CommandOutput{Stdout: []byte("Linux x86_64")}, nil
		case "start detached Mjolnir worker":
			repair.starts++
		case "recover missing parent checkpoint state":
			repair.restored = true
			return core.CommandOutput{Stdout: []byte(`{"native_restored":true,"relay_restored":true}`)}, nil
		case "inspect session container storage":
			return core.CommandOutput{Stdout: []byte(`[{"Destination":"/workspace","RW":true}]`)}, nil
		case "read the container image's worker build":
			return core.CommandOutput{Stdout: []byte(core.WorkerBuildID())}, nil
		case "inspect worker launch state":
			return core.CommandOutput{Status: 1, Stdout: []byte("absent")}, nil
		case "check for Mjolnir Docker session container":
			if mode == "unknown" {
				return core.CommandOutput{}, errors.New("SSH unavailable")
			}
			if mode == "foreign" || repair.recreated {
				return dockerListing(t, id), nil
			}
			return core.CommandOutput{}, nil
		case "inspect Mjolnir Docker session container":
			if mode == "foreign" {
				return recoveryInspect(t, id, "foreign", "running"), nil
			}
			return recoveryInspect(t, id, id, "running"), nil
		case "probe retained environment directory":
			if mode == "absent" {
				checkFailure()
				return core.CommandOutput{Stdout: []byte("absent")}, nil
			}
			return core.CommandOutput{Stdout: []byte("present")}, nil
		case "inspect retained session container":
			checkFailure()
			return core.CommandOutput{Status: 1, Stderr: []byte("no such container")}, nil
		case "verify surviving legacy workspace attachment":
			return core.CommandOutput{}, nil
		case "inspect retained legacy volume":
			name, err := core.ResourceName(id)
			requireNoError(t, err)
			return core.CommandOutput{Stdout: []byte(`[{"Name":"` + targets.ContainerTemporaryVolumeName(name) + `","Labels":{"dev.mj.managed":"true","dev.mj.session":"` + id + `"}}]`)}, nil
		case "upgrade container while retaining storage":
			checkFailure()
			repair.recreated = true
			return core.CommandOutput{}, nil
		case "probe Mjolnir worker daemon liveness":
			return core.CommandOutput{Stdout: []byte("dead")}, nil
		case "probe Mjolnir worker root":
			return core.CommandOutput{Stdout: []byte("absent")}, nil
		case "read Claude Code authentication from the macOS Keychain":
			return core.CommandOutput{Status: 44}, nil
		}
		if repair.recreated {
			return core.CommandOutput{}, nil
		}
		return core.CommandOutput{}, errors.New("unexpected command: " + cmd.Purpose)
	}}
	return repair
}

func parkedMoveFixture(t *testing.T) *InPlaceFixture {
	t.Helper()
	fixture := TestFixturesInPlaceFixtureInContainer(core.HarnessKindClaude, core.HarnessKindClaude, t.TempDir())
	t.Cleanup(fixture.Drop)
	c := &fixture.Controller
	const id = core.LatchRelaySession
	session := c.State.Sessions.GetMut(id)

	name, err := core.ResourceName(id)
	requireNoError(t, err)
	c.Config.Targets[session.TargetTemplateID] = core.TargetTemplateSshDocker{SSH: core.SshConnection{Host: "builder"}, ContainerTemplate: containerTarget("image", core.ImagePullPolicyAuto)}
	session.Target = core.TargetLocatorSshDocker{Host: "builder", ContainerID: name}
	session.ProjectDirectory = nil
	c.Config.Bundles[session.BundleID] = store.LocalBundle(fixture.Checkout)
	for id, profile := range c.Config.Profiles {
		c.Config.Profiles[id] = withoutHostKeychain(profile)
	}
	requireNoError(t, c.Config.Save())
	session.AdditionalMounts = []core.AdditionalMount{{Source: fixture.Checkout, Destination: core.ContainerWorkspaceRoot(nil), Access: core.MountAccessRw}}
	session.State = core.SessionStateParked
	session.Checkpoint = nil
	session.NativeSessionID = ctlStr("source-thread")

	return &fixture
}

func TestParkedInPlaceMovePreparationChecksWake(t *testing.T) {
	if !taInChild(t, "MJ_MOVE_WAKE_CHILD", core.TestWorkerExecutable()) {
		return
	}
	installIsolatedWriter(t)
	fixture := parkedMoveFixture(t)
	c := &fixture.Controller
	const id = core.LatchRelaySession
	requireNoError(t, store.SaveSession(c.State.Sessions.GetShared(id)))
	profile := InPlaceDestinationProfile
	selection := core.MoveSelection{SessionID: id, ProfileID: &profile}
	stopped := true
	executor := &ctlTestExecutor{execute: func(cmd *core.CommandSpec) (core.CommandOutput, error) {
		switch cmd.Purpose {
		case "check for Mjolnir Docker session container":
			if stopped {
				return dockerListing(t, id), nil
			}
			return core.CommandOutput{}, nil
		case "inspect Mjolnir Docker session container":
			return recoveryInspect(t, id, id, "exited"), nil
		default:
			t.Errorf("unexpected command %s", cmd.Purpose)
			return core.CommandOutput{}, errors.New(cmd.Purpose)
		}
	}}
	prepare := func() error {
		_, err := c.PrepareMoveSessionControlled(t.Context(), nil, selection, executor, nil, nil)
		return err
	}
	requireNoError(t, prepare())
	stopped = false
	checkMissing := func(wording string) {
		t.Helper()
		err := prepare()
		wake := c.PrepareWake(t.Context(), id, executor).Err
		if r, ok := core.RefusalOf(err); !ok || r.Kind() != core.RefusalKindPrecondition || !errors.Is(wake, errParkedContainerMissing) || !strings.Contains(wake.Error(), wording) || err.Error() != wake.Error() {
			t.Errorf("missing container: Move preparation = %v, wake = %v", err, wake)
		}
	}

	checkMissing("this session")
	parent := store.CheckpointTestSession("1123456789abcdef0123456789abcdef")
	parent.State = core.SessionStateRunning
	requireNoError(t, store.SaveSession(&parent))
	relation := core.SubagentRecord{Kind: core.SubagentKindWorker, ChildSessionID: id, ParentSessionID: parent.ID, TaskName: "child", ProfileID: profile, RequestKey: "child", InitialPrompt: "work"}
	requireNoError(t, store.SaveSubagentSession(c.State.Sessions.GetShared(id), &relation))
	c.State.Sessions.Insert(parent.ID, parent)
	c.State.Subagents.Insert(id, core.SubagentMetadataFrom(&relation))
	checkMissing("this sub-agent")
}

func TestMoveRetryUsesSealedSSHConversionWithPinnedMirror(t *testing.T) {
	if !preflightIsolatedRestoreSource(t) {
		return
	}
	build := core.PackageVersion + "+" + strings.Repeat("0", 40)
	core.Install(core.BuildIdentity{BuildID: build, WorkerBuildID: build, ReleaseImageCarriesWorker: true})
	c, id, checkout, _, commit := mirroredRawHost(t)
	home := t.TempDir()
	requireNoError(t, os.WriteFile(filepath.Join(home, "auth.json"), []byte("{}"), 0600))
	c.Config.Profiles["codex"] = core.NewHarnessProfile(core.HarnessKindCodex, home)
	c.Config.Targets["podman"] = core.TargetTemplateSshPodman{
		SSH:               core.SshConnection{Host: "destination.test"},
		ContainerTemplate: containerTarget(core.ReleaseContainerImage, core.ImagePullPolicyAuto),
	}
	requireNoError(t, c.Config.Save())
	session := c.State.Sessions.GetMut(id)
	session.State = core.SessionStateClosing
	requireNoError(t, store.SaveLifecycleSession(session))
	requireNoError(t, store.RecordSuspendGeneration(id, 1, false))
	session.State = core.SessionStateStopped
	requireNoError(t, store.SaveLifecycleSession(session))
	pinned, err := store.LoadSessionRecord(id)
	requireNoError(t, err)
	// An old archive must not send validation through ordinary Resume,
	// which probes the source and requires confirmed host loss.
	pinned.Checkpoint = &core.CheckpointMetadata{ArchivePath: filepath.Join(checkout, "old.hel.zip")}
	requireNoError(t, os.RemoveAll(checkout))

	op := SourceRecoveryOperation(pinned)
	op.Phase = core.MovePhaseFailed
	recovery := *pinned
	op.RecoverySession = &recovery
	// The stopped record has lost its live locator. The sealed Move
	// retains the source and the session still knows its SSH placement.
	pinned.Target = nil
	pinned.TargetRuntime = new(core.TargetRuntimeSettingsFromTemplate(c.Config.Targets[pinned.TargetTemplateID]))
	c.State.Sessions.Insert(id, *pinned)
	if !client.MoveOwnsSSHCheckout(pinned) {
		t.Error("stopped Move lost its pinned checkout with the live locator")
	}
	op.Selection.ProfileID = &pinned.LastProfile
	op.Selection.TargetTemplateID = fixtureStr("podman")
	op.Selection.ResourceAllocation = core.SessionResourceAllocationContainer{Cpus: 4, MemoryBytes: 8 << 30}
	op.ConfigurationFingerprint, err = c.moveConfigurationFingerprint(&op.Selection)
	requireNoError(t, err)
	workspace, err := core.NewContainerWorkspace(id)
	requireNoError(t, err)
	want := core.RawConversionPreview{
		Checkout: *pinned.ProjectDirectory, Destination: core.Join(workspace, "destination"), Branch: fixtureStr("captured"),
		FetchURL: FixtureFetchURL, PushURLs: []string{}, DefaultBranch: "master", UnpushedCommits: 1,
		HostCheckoutRetained: true, UnstagedFiles: 1,
	}
	op.AcceptedPreparation = &core.MovePreparation{
		OperationID: op.OperationID, Selection: op.Selection, Conversion: &want,
		SourceProfileID: pinned.LastProfile, SourceTargetTemplateID: pinned.TargetTemplateID,
		DestinationChecks: core.DestinationChecksChecked,
	}
	requireNoError(t, store.SaveMoveOperation(&op))
	executor := &ctlTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
		if command.Purpose == "verify SSH connectivity" && strings.Contains(strings.Join(command.Args, " "), "destination.test") {
			return core.CommandOutput{}, nil
		}
		t.Errorf("unexpected probe during retained Move retry: %s %v", command.Purpose, command.Args)
		return core.CommandOutput{}, errors.New("source unavailable")
	}}
	catalog := profilecatalog.NewProfileCatalog(t.Context())
	retry, err := c.PrepareMoveSessionControlled(t.Context(), catalog, op.Selection, executor, nil, nil)
	requireNoError(t, err)
	preview := retry.Conversion
	if retry.OperationID != op.OperationID || !reflect.DeepEqual(preview, &want) {
		t.Fatalf("retry %q conversion = %+v, want %q with %+v", retry.OperationID, preview, op.OperationID, want)
	}
	manager := sessionruntime.SessionManagerControl{SessionGate: store.WorkerTestGate()}
	requireNoError(t, store.WorkerTestScopeAsync(t.Context(), id, func(ctx context.Context) error {
		return c.validateMoveGeneration(ctx, &op, &retry, &manager, executor)
	}))

	intent, err := store.LoadSuspendGeneration(id)
	requireNoError(t, err)
	if intent == nil || intent.Generation != 1 {
		t.Fatalf("retry lost its pinned generation: %+v", intent)
	}
	selected, err := selectRestoreSource(pinned, &c.Config, restoreScopeFullRestore, &intent.Generation)
	requireNoError(t, err)
	if len(selected.mirrorGit) != 1 || selected.mirrorGit[0].id != HostCheckoutRepository {
		t.Fatalf("generation %d repositories = %+v", intent.Generation, selected.mirrorGit)
	}
	snapshot := selected.mirrorGit[0].metadata
	if snapshot.Head.Commit != commit || !reflect.DeepEqual(snapshot.Head.BranchName(), preview.Branch) ||
		snapshot.WorkingState == nil || snapshot.OriginURL == nil || *snapshot.OriginURL != preview.FetchURL {
		t.Fatalf("captured checkout does not match retry: %+v", snapshot)
	}
	metadata := core.RepositoryMetadata{ID: HostCheckoutRepository, Origin: *snapshot.OriginURL, OriginDelta: snapshot}
	plan, err := planRawToWorkspaceFromMetadata(pinned, &metadata, &c.Config, executor)
	requireNoError(t, err)
	if plan.repositoryID != "accepted" || plan.checkout != preview.Checkout || core.Join(workspace, plan.destination) != preview.Destination ||
		plan.source.Network.FetchURL != preview.FetchURL || !slices.Equal(plan.source.Network.PushURLs, preview.PushURLs) {
		t.Fatalf("captured conversion = %+v, preview = %+v", plan, preview)
	}
}
