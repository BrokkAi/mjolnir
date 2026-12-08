// Port of the two child-close tests of mj-daemon/src/daemon/tests.rs (dmn-t,
// slice D8) that run a real built worker:
// `dead_child_close_recovers_journal_without_recreating_its_cwd` (13679) and
// `fenced_dead_worker_in_place_move_close` (13864). Rust marks both
// `#[ignore = "requires a matching built mj-worker via MJ_WORKER_BINARY"]`;
// the Go tests skip the same way, as TestStuckCancelledInPlaceMove does.

package daemon

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
)

// childCloseWorkerBinary is the matching built worker the test needs, taken
// from MJ_WORKER_BINARY. The test is skipped without one, as the Rust test is
// `#[ignore]`d.
func childCloseWorkerBinary(t *testing.T) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the Rust test is unix only")
	}
	workerBinary := os.Getenv("MJ_WORKER_BINARY")
	if workerBinary == "" {
		t.Skip("requires a matching built mj-worker via MJ_WORKER_BINARY")
	}
	parkedMust(t, core.VerifyWorkerBuild(workerBinary))
	return workerBinary
}

// childCloseReconnectTarget is the relay target `reconnect_plan` gives for the
// bare worker root of a session.
func childCloseReconnectTarget(t *testing.T, childRoot string) sessiontypes.RelaySessionTarget {
	t.Helper()
	backend := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: childRoot}
	plan, err := targets.ReconnectPlan(&backend, core.LatchRelaySession)
	parkedMust(t, err)
	if len(plan.Commands) == 0 {
		t.Fatal("the reconnect plan has no command")
	}
	return sessiontypes.RelaySessionTarget{
		SessionID:      core.LatchRelaySession,
		Spec:           plan.Commands[0],
		WorkerRecovery: nil,
		ProjectMemory:  nil,
	}
}

// Hard-won: #1444: a dead child's deleted cwd blocked close while its final journal remained recoverable.
//
// Rust marks this test `#[ignore = "requires a matching built mj-worker via
// MJ_WORKER_BINARY"]`.
func TestDeadChildCloseRecoversJournalWithoutRecreatingItsCwd(t *testing.T) {
	workerBinary := childCloseWorkerBinary(t)
	const child = "MJ_TEST_DEAD_CHILD_CLOSE"
	if _, isChild := os.LookupEnv(child); !isChild {
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(daemonTestsModule, t.Name())).
			Env(child, "1").
			Env("MJ_WORKER_BINARY", workerBinary).
			IsolatedStore(t.TempDir()))
		return
	}

	ctx := t.Context()
	installIsolatedWriter(t)
	root := t.TempDir()
	childRoot := filepath.Join(root, core.LatchRelaySession)
	seedLiveSession(t, root, childRoot)
	binary, err := os.ReadFile(workerBinary)
	parkedMust(t, err)
	parkedMust(t, os.WriteFile(filepath.Join(childRoot, "hel"), binary, 0o755))
	_, _, err = core.ConfigUpdate(func(config *core.Config) (struct{}, error) {
		config.Targets["local"] = core.TargetTemplateLocalBare{}
		return struct{}{}, nil
	})
	parkedMust(t, err)
	finalEvent := strings.Repeat("journal-only child output ", 4096)
	journal, err := worker.DurableRelayOpen(childRoot, core.LatchRelaySession, "1.0.0")
	parkedMust(t, err)
	_, err = journal.RecordObservation(core.RelayObservationWarning{Message: finalEvent})
	parkedMust(t, err)
	journal.Shutdown()

	workspace, err := store.CreateWorkspace("Recover dead child close")
	parkedMust(t, err)
	parentID := "0123456789abcdef0123456789abcdef"
	parentDir := filepath.Join(root, "parent-workspace")
	parkedMust(t, os.Mkdir(parentDir, 0o777))
	parkedMust(t, os.WriteFile(filepath.Join(parentDir, "parent-work"), []byte("keep"), 0o666))
	parentRoot := filepath.Join(root, parentID)
	parkedMust(t, os.Mkdir(parentRoot, 0o777))
	parkedMust(t, os.WriteFile(filepath.Join(parentRoot, "private"), []byte("parent worker"), 0o666))
	parent := runtimeTestSession(parentID, workspace.ID, core.SessionStateRunning)
	parent.ProjectDirectory = &parentDir
	parent.Target = core.TargetLocatorLocalBare{WorkerRoot: parentRoot}
	parkedMust(t, store.SaveSession(&parent))
	childRecord := runtimeTestSession(core.LatchRelaySession, workspace.ID, core.SessionStateClosing)
	childRecord.ProjectDirectory = &parentDir
	childRecord.Target = core.TargetLocatorLocalBare{WorkerRoot: childRoot}
	relation := runtimeTestSubagent(core.LatchRelaySession, parentID)
	relation.WorkingDirectory = "deleted-child-cwd"
	parkedMust(t, store.SaveSubagentSession(&childRecord, &relation))
	missingCwd := filepath.Join(parentDir, relation.WorkingDirectory)
	if parkedFileExists(missingCwd) {
		t.Fatalf("%s exists", missingCwd)
	}

	loaded, err := controller.ControllerLoad()
	parkedMust(t, err)
	reconnect := childCloseReconnectTarget(t, childRoot)
	channels, err := sessionruntime.SpawnSessionManager(ctx)
	parkedMust(t, err)
	t.Cleanup(channels.Shutdown.Close)
	parkedMust(t, channels.Targets.Send([]sessiontypes.RelaySessionTarget{reconnect}))
	_, err = channels.Control.WaitForSession(ctx, core.LatchRelaySession, 10*time.Second)
	parkedMust(t, err)
	recovery := channels.Control.SessionGate
	upgrades := WorkerUpgradeCoordinatorSpawn(channels.Control, recovery)
	state := runtimeStateNewWithControllerLoader(channels.Control, loaded, recovery, upgrades.Observer(), nil, controller.ControllerLoad)
	closeCtx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	if err := state.CloseSubagentRequest(closeCtx, core.LatchRelaySession, parentID, "recover-dead-child"); err != nil {
		t.Fatalf("child close: %s", errorChainText(err))
	}

	stored := parkedLoadState(t)
	closed := parkedStored(t, &stored, core.LatchRelaySession)
	if closed.State != core.SessionStateStopped {
		t.Fatalf("child state = %v, want Stopped", closed.State)
	}
	if closed.Target != nil {
		t.Fatalf("child target = %+v, want none", closed.Target)
	}
	if parkedFileExists(childRoot) {
		t.Fatal("private root removed only after final sync")
	}
	if parkedFileExists(missingCwd) {
		t.Fatal("child cwd was not recreated")
	}
	if !reflect.DeepEqual(*parkedStored(t, &stored, parentID), parent) {
		t.Fatalf("parent = %+v, want %+v", *parkedStored(t, &stored, parentID), parent)
	}
	private, err := os.ReadFile(filepath.Join(parentRoot, "private"))
	parkedMust(t, err)
	if string(private) != "parent worker" {
		t.Fatalf("parent worker file = %q", private)
	}
	work, err := os.ReadFile(filepath.Join(parentDir, "parent-work"))
	parkedMust(t, err)
	if string(work) != "keep" {
		t.Fatalf("parent work file = %q", work)
	}
	history, err := store.LoadMaterializedSession(core.LatchRelaySession)
	parkedMust(t, err)
	if history == nil {
		t.Fatal("the child has no materialized session")
	}
	if _, closedExecution := history.Execution.(core.MaterializedExecutionStateClosed); !closedExecution {
		t.Fatalf("execution = %+v, want Closed", history.Execution)
	}
	encoded, err := core.SerdeJSON(history)
	parkedMust(t, err)
	if !strings.Contains(string(encoded), finalEvent) {
		t.Fatal("the closed child's history lost its final event")
	}
	parkedMust(t, channels.Shutdown.Shutdown(ctx))
}

// A cancelled fenced Move must reopen the dead child relay only when Close runs.
//
// Rust marks this test `#[ignore = "requires a matching built mj-worker via
// MJ_WORKER_BINARY"]`.
func TestFencedDeadWorkerInPlaceMoveClose(t *testing.T) {
	workerBinary := childCloseWorkerBinary(t)
	const child = "MJ_TEST_FENCED_DEAD_CHILD_CLOSE"
	scenario, isChild := os.LookupEnv(child)
	if !isChild {
		for _, scenario := range []string{"plain", "prior-move", "dest-aws", "no-aws"} {
			runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(daemonTestsModule, t.Name())).
				Env(child, scenario).
				Env("MJ_WORKER_BINARY", workerBinary).
				IsolatedStore(t.TempDir()))
		}
		return
	}

	ctx := t.Context()
	installIsolatedWriter(t)
	root := t.TempDir()
	childRoot := filepath.Join(root, core.LatchRelaySession)
	cancelledMoveWorkerCleanup(t, childRoot, core.LatchRelaySession)
	seedLiveSession(t, root, childRoot)
	binary, err := os.ReadFile(workerBinary)
	parkedMust(t, err)
	parkedMust(t, os.WriteFile(filepath.Join(childRoot, "hel"), binary, 0o755))
	_, _, err = core.ConfigUpdate(func(config *core.Config) (struct{}, error) {
		config.Targets["local"] = core.TargetTemplateLocalBare{}
		destination, ok := config.Profiles["codex"]
		if !ok {
			return struct{}{}, errors.New("the codex profile is missing")
		}
		config.Profiles["destination"] = destination
		return struct{}{}, nil
	})
	parkedMust(t, err)
	finalEvent := strings.Repeat("journal-only child output ", 4096)
	journal, err := worker.DurableRelayOpen(childRoot, core.LatchRelaySession, "1.0.0")
	parkedMust(t, err)
	_, err = journal.RecordObservation(core.RelayObservationWarning{Message: finalEvent})
	parkedMust(t, err)
	journal.Shutdown()

	workspace, err := store.CreateWorkspace("Recover dead child close")
	parkedMust(t, err)
	parentID := "0123456789abcdef0123456789abcdef"
	parentDir := filepath.Join(root, "parent-workspace")
	parkedMust(t, os.Mkdir(parentDir, 0o777))
	parkedMust(t, os.WriteFile(filepath.Join(parentDir, "parent-work"), []byte("keep"), 0o666))
	parentRoot := filepath.Join(root, parentID)
	parkedMust(t, os.Mkdir(parentRoot, 0o777))
	parkedMust(t, os.WriteFile(filepath.Join(parentRoot, "private"), []byte("parent worker"), 0o666))
	parent := runtimeTestSession(parentID, workspace.ID, core.SessionStateRunning)
	parent.ProjectDirectory = &parentDir
	parent.Target = core.TargetLocatorLocalBare{WorkerRoot: parentRoot}
	parkedMust(t, store.SaveSession(&parent))
	childRecord := runtimeTestSession(core.LatchRelaySession, workspace.ID, core.SessionStateClosing)
	childRecord.ProjectDirectory = &parentDir
	startedDestination := scenario == "dest-aws" || scenario == "no-aws"
	if startedDestination {
		sourceAws := "source-aws"
		childRecord.StagedAwsProfile = &sourceAws
	} else if scenario == "prior-move" {
		priorAws := "prior-aws"
		childRecord.StagedAwsProfile = &priorAws
	}
	childRecord.Target = core.TargetLocatorLocalBare{WorkerRoot: childRoot}
	relation := runtimeTestSubagent(core.LatchRelaySession, parentID)
	relation.WorkingDirectory = "deleted-child-cwd"
	parkedMust(t, store.SaveSubagentSession(&childRecord, &relation))
	operation := retainedStartupTestMove(&childRecord)
	operation.InPlace = true
	operation.RecoverySession = nil
	operation.Phase = core.MovePhaseCancelled
	operation.CancellationRequested = true
	operation.QueueAdmissionStarted = false
	if startedDestination || scenario == "prior-move" {
		destinationProfile := "destination"
		operation.Selection.ProfileID = &destinationProfile
	}
	loaded, err := controller.ControllerLoad()
	parkedMust(t, err)
	admission := store.SessionAdmission(core.LatchRelaySession)
	executor := core.ProcessExecutor{}
	parkedMust(t, controller.SeedDeadWorkerMoveHold(ctx, &loaded, &admission, &operation, executor))
	launchPath := filepath.Join(childRoot, "launch.json")
	if startedDestination {
		worker.SeedInPlaceHold(childRoot, operation.OperationID, true)
		launch, err := core.WorkerLaunchConfigRead(launchPath)
		parkedMust(t, err)
		accepted := operation.OperationID
		launch.AcceptedReloadOperationID = &accepted
		if launch.Environment == nil {
			launch.Environment = map[string]string{}
		}
		if scenario == "dest-aws" {
			launch.Environment["AWS_PROFILE"] = "dest-aws"
		} else {
			delete(launch.Environment, "AWS_PROFILE")
		}
		parkedMust(t, launch.Write(launchPath))
	} else if scenario == "prior-move" {
		launch, err := core.WorkerLaunchConfigRead(launchPath)
		parkedMust(t, err)
		accepted := "prior-completed-move"
		launch.AcceptedReloadOperationID = &accepted
		if launch.Environment == nil {
			launch.Environment = map[string]string{}
		}
		launch.Environment["AWS_PROFILE"] = "prior-aws"
		parkedMust(t, launch.Write(launchPath))
	}
	admission.Release()
	pidBeforeRecovery, pidErr := os.ReadFile(filepath.Join(childRoot, core.WorkerPIDFile))
	if pidErr != nil {
		pidBeforeRecovery = nil
	}
	missingCwd := filepath.Join(parentDir, relation.WorkingDirectory)
	if parkedFileExists(missingCwd) {
		t.Fatalf("%s exists", missingCwd)
	}

	reconnect := childCloseReconnectTarget(t, childRoot)
	channels, err := sessionruntime.SpawnSessionManager(ctx)
	parkedMust(t, err)
	t.Cleanup(channels.Shutdown.Close)
	parkedMust(t, channels.Targets.Send([]sessiontypes.RelaySessionTarget{reconnect}))
	_, err = channels.Control.WaitForSession(ctx, core.LatchRelaySession, 10*time.Second)
	parkedMust(t, err)
	admission = store.SessionAdmission(core.LatchRelaySession)
	_, err = loaded.RecoverMoveManagedControlled(ctx, &admission, operation, executor, &channels.Control)
	parkedMust(t, err)
	pending := movesLoadMove(t, core.LatchRelaySession)
	if pending.IsResolved() {
		t.Fatal("the Move is resolved by startup recovery")
	}
	if !pending.InPlaceState.IsFenced() {
		t.Fatal("the Move is not fenced")
	}
	saved := movesLoadSession(t, core.LatchRelaySession)
	if saved.State != core.SessionStateError {
		t.Fatalf("state = %v, want Error", saved.State)
	}
	if saved.Target == nil {
		t.Fatal("startup recovery dropped the target")
	}
	restart, err := store.LoadWorkerRestart(core.LatchRelaySession)
	parkedMust(t, err)
	if restart != nil {
		t.Fatalf("worker restart = %+v, want none", restart)
	}
	pidAfterRecovery, pidErr := os.ReadFile(filepath.Join(childRoot, core.WorkerPIDFile))
	if pidErr != nil {
		pidAfterRecovery = nil
	}
	if !bytes.Equal(pidAfterRecovery, pidBeforeRecovery) || (pidAfterRecovery == nil) != (pidBeforeRecovery == nil) {
		t.Fatalf("startup recovery must not start a worker: pid %q, was %q", pidAfterRecovery, pidBeforeRecovery)
	}
	admission.Release()
	if startedDestination || scenario == "prior-move" {
		admission := store.SessionAdmission(core.LatchRelaySession)
		pending := movesLoadMove(t, core.LatchRelaySession)
		result, err := loaded.ReconcileCancelledInPlaceMove(ctx, &admission, &pending, executor, &channels.Control, true)
		parkedMust(t, err)
		if _, resolved := result.(controller.InPlaceMoveReconciliationResolved); !resolved {
			t.Fatalf("reconciliation = %+v, want Resolved", result)
		}
		saved := movesLoadSession(t, core.LatchRelaySession)
		if saved.State != core.SessionStateError {
			t.Fatalf("state = %v, want Error", saved.State)
		}
		installed, err := core.WorkerLaunchConfigRead(launchPath)
		parkedMust(t, err)
		installedAws := func() *string {
			value, ok := installed.Environment["AWS_PROFILE"]
			if !ok {
				return nil
			}
			return &value
		}
		if startedDestination {
			if saved.LastProfile != "destination" {
				t.Fatalf("last profile = %q, want destination", saved.LastProfile)
			}
			var expectedAws *string
			if scenario == "dest-aws" {
				destAws := "dest-aws"
				expectedAws = &destAws
			}
			if !reflect.DeepEqual(saved.StagedAwsProfile, expectedAws) {
				t.Fatalf("staged AWS profile = %v, want %v", saved.StagedAwsProfile, expectedAws)
			}
			if !reflect.DeepEqual(installed.AcceptedReloadOperationID, &pending.OperationID) {
				t.Fatalf("accepted reload operation = %v, want %q", installed.AcceptedReloadOperationID, pending.OperationID)
			}
			if !reflect.DeepEqual(installedAws(), expectedAws) {
				t.Fatalf("installed AWS profile = %v, want %v", installedAws(), expectedAws)
			}
		} else {
			if saved.LastProfile != "codex" {
				t.Fatalf("last profile = %q, want codex", saved.LastProfile)
			}
			priorAws := "prior-aws"
			if !reflect.DeepEqual(saved.StagedAwsProfile, &priorAws) {
				t.Fatalf("staged AWS profile = %v, want %q", saved.StagedAwsProfile, priorAws)
			}
			priorMove := "prior-completed-move"
			if !reflect.DeepEqual(installed.AcceptedReloadOperationID, &priorMove) {
				t.Fatalf("accepted reload operation = %v, want %q", installed.AcceptedReloadOperationID, priorMove)
			}
			if !reflect.DeepEqual(installedAws(), &priorAws) {
				t.Fatalf("installed AWS profile = %v, want %q", installedAws(), priorAws)
			}
		}
	}
	recovery := channels.Control.SessionGate
	upgrades := WorkerUpgradeCoordinatorSpawn(channels.Control, recovery)
	state := runtimeStateNewWithControllerLoader(channels.Control, loaded, recovery, upgrades.Observer(), nil, controller.ControllerLoad)
	closeCtx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	if err := state.CloseSubagentRequest(closeCtx, core.LatchRelaySession, parentID, "recover-dead-child"); err != nil {
		t.Fatalf("child close: %s", errorChainText(err))
	}

	if resolved := movesLoadMove(t, core.LatchRelaySession); !resolved.IsResolved() {
		t.Fatal("the Move is unresolved after the close")
	}
	stored := parkedLoadState(t)
	closed := parkedStored(t, &stored, core.LatchRelaySession)
	if closed.State != core.SessionStateStopped {
		t.Fatalf("child state = %v, want Stopped", closed.State)
	}
	if closed.Target != nil {
		t.Fatalf("child target = %+v, want none", closed.Target)
	}
	if !stored.IsStoppedSubagent(core.LatchRelaySession) {
		t.Fatal("the child is not a stopped sub-agent")
	}
	active, err := orchestratorActiveChildrenSync(parentID)
	parkedMust(t, err)
	if len(active) != 0 {
		t.Fatalf("active children = %+v, want none", active)
	}
	if parkedFileExists(childRoot) {
		t.Fatal("private root removed only after final sync")
	}
	if parkedFileExists(missingCwd) {
		t.Fatal("child cwd was not recreated")
	}
	if !reflect.DeepEqual(*parkedStored(t, &stored, parentID), parent) {
		t.Fatalf("parent = %+v, want %+v", *parkedStored(t, &stored, parentID), parent)
	}
	private, err := os.ReadFile(filepath.Join(parentRoot, "private"))
	parkedMust(t, err)
	if string(private) != "parent worker" {
		t.Fatalf("parent worker file = %q", private)
	}
	work, err := os.ReadFile(filepath.Join(parentDir, "parent-work"))
	parkedMust(t, err)
	if string(work) != "keep" {
		t.Fatalf("parent work file = %q", work)
	}
	history, err := store.LoadMaterializedSession(core.LatchRelaySession)
	parkedMust(t, err)
	if history == nil {
		t.Fatal("the child has no materialized session")
	}
	if _, closedExecution := history.Execution.(core.MaterializedExecutionStateClosed); !closedExecution {
		t.Fatalf("execution = %+v, want Closed", history.Execution)
	}
	encoded, err := core.SerdeJSON(history)
	parkedMust(t, err)
	if !strings.Contains(string(encoded), finalEvent) {
		t.Fatal("the closed child's history lost its final event")
	}
	parkedMust(t, channels.Shutdown.Shutdown(ctx))
}
