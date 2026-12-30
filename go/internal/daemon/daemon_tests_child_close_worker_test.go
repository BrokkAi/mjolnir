//go:build unix

// Child-close tests that run the test binary as a real worker (see TestMain).
// Their sessions are POSIX local bare sessions (#1291).

package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
	"github.com/BrokkAi/mjolnir/go/internal/workerlaunch"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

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
func TestDeadChildCloseRecoversJournalWithoutRecreatingItsCwd(t *testing.T) {
	workerBinary := core.TestWorkerExecutable()
	const child = "MJ_TEST_DEAD_CHILD_CLOSE"
	scenario, isChild := os.LookupEnv(child)
	if !isChild {
		testName := targets.TestName(daemonTestsModule, t.Name())
		for _, scenario := range []string{"close", "sealed", "dead", "checkpoint", "absent"} {
			t.Run(scenario, func(t *testing.T) {
				runIsolatedChild(t, targets.NewIsolatedTest(testName).
					Env(child, scenario).
					Env("MJ_WORKER_BINARY", workerBinary).
					IsolatedStore(t.TempDir()))
			})
		}
		return
	}

	ctx := t.Context()
	installIsolatedWriter(t)
	root := t.TempDir()
	childRoot := filepath.Join(root, core.LatchRelaySession)
	cancelledMoveWorkerCleanup(t, childRoot, core.LatchRelaySession)
	seedLiveSession(t, root, childRoot)
	_, _, err := core.ConfigUpdate(func(config *core.Config) (struct{}, error) {
		config.Targets["local"] = core.TargetTemplateLocalBare{}
		return struct{}{}, nil
	})
	parkedMust(t, err)
	finalEvent := strings.Repeat("journal-only child output ", 4096)
	journal, err := worker.DurableRelayOpen(childRoot, core.LatchRelaySession, "1.0.0")
	parkedMust(t, err)
	_, err = journal.RecordObservation(core.RelayObservationWarning{Message: finalEvent})
	parkedMust(t, err)
	if scenario == "sealed" {
		_, err = journal.RecordObservation(core.RelayObservationClosed{})
		parkedMust(t, err)
	}
	journal.Shutdown()
	if scenario == "absent" {
		parkedMust(t, os.Rename(childRoot, filepath.Join(root, "unused")))
		parkedMust(t, os.Mkdir(childRoot, 0o700))
	}
	parkedMust(t, copyExecutable(workerBinary, filepath.Join(childRoot, "hel")))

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
	if scenario != "close" {
		_, err = store.SaveSuspensionIntentWithOriginsWithCommit(&childRecord, nil, &core.SuspendConsent{}, nil, false, nil, core.CloseKindSuspend, func() error { return nil })
		parkedMust(t, err)
		parkedMust(t, store.RecordClosingCancelRequested(&childRecord))
	}
	missingCwd := filepath.Join(parentDir, relation.WorkingDirectory)
	if parkedFileExists(missingCwd) {
		t.Fatalf("%s exists", missingCwd)
	}

	loaded, err := controller.ControllerLoad()
	parkedMust(t, err)
	if scenario == "checkpoint" {
		backend, err := targets.BackendLocator(childRecord.Target, &childRecord, &loaded.Config)
		parkedMust(t, err)
		launch, err := workerlaunch.CurrentWorkerLaunchConfig(&loaded.Config, &loaded.State, childRecord.ID, &backend)
		parkedMust(t, err)
		launch.RunMode = core.WorkerRunModeCheckpointOnly
		launch.Cwd = parentDir
		encoded, err := core.SerdeJSON(launch)
		parkedMust(t, err)
		parkedMust(t, os.WriteFile(filepath.Join(childRoot, "launch.json"), encoded, 0o600))
		startChildCheckpointWorker(t, workerBinary, childRoot)
	}
	reconnect := childCloseReconnectTarget(t, childRoot)
	channels, err := sessionruntime.SpawnSessionManager(ctx)
	parkedMust(t, err)
	t.Cleanup(channels.Shutdown.Close)
	parkedMust(t, channels.Targets.Send([]sessiontypes.RelaySessionTarget{reconnect}))
	_, err = channels.Control.WaitForSession(ctx, core.LatchRelaySession, 10*time.Second)
	parkedMust(t, err)
	recovery := channels.Control.SessionGate
	upgrades := WorkerUpgradeCoordinatorSpawn(channels.Control, recovery)
	state := runtimeStateNewWithControllerLoader(channels.Control, loaded, recovery, upgrades.Observer(), controller.ControllerLoad)
	closeCtx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	if scenario != "close" {
		before := liveDurableSession(t, childRecord.ID)
		_, recoverErr := state.recoverSuspension(closeCtx, childRecord.ID, nil)
		got := liveDurableSession(t, childRecord.ID)
		if scenario == "sealed" {
			parkedMust(t, recoverErr)
		} else {
			if recoverErr == nil || recoverErr.Error() != controller.ErrCloseCancelledBeforeCommit.Error() {
				t.Fatalf("%s recovery: expected cancellation before commit, got %v", scenario, recoverErr)
			}
			if got.State != core.SessionStateError || !reflect.DeepEqual(got.Target, before.Target) || !parkedFileExists(childRoot) {
				t.Fatalf("%s recovery state=%v target=%v err=%v", scenario, got.State, got.Target, recoverErr)
			}
			status, err := worker.WorkerStopLiveness(childRoot)
			parkedMust(t, err)
			if status != worker.LivenessDead {
				t.Fatalf("%s recovery left worker %v", scenario, status)
			}
		}
	}
	if scenario != "sealed" {
		if err := state.CloseSubagentRequest(closeCtx, core.LatchRelaySession, parentID, "recover-dead-child"); err != nil {
			t.Fatalf("child close: %s", errorChainText(err))
		}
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
	if scenario != "absent" {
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
	}
	parkedMust(t, channels.Shutdown.Shutdown(ctx))
}

// A Closing session that owns its environment, with a durable cancellation and
// no Move, asks for no checkpoint worker. Its dead worker's own launch recorded
// that the harness failed to open, so recovery reopens the relay with a worker
// it installs itself, and the unsealed relay settles the cancellation.
func TestCancelledWithoutCheckpointCloseReopensARelayWhoseHarnessFailedToOpen(t *testing.T) {
	workerBinary := core.TestWorkerExecutable()
	const child = "MJ_TEST_HARNESS_FAILED_CLOSE"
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
	workerRoot := filepath.Join(root, core.LatchRelaySession)
	cancelledMoveWorkerCleanup(t, workerRoot, core.LatchRelaySession)
	seedLiveSession(t, root, workerRoot)
	_, _, err := core.ConfigUpdate(func(config *core.Config) (struct{}, error) {
		config.Targets["local"] = core.TargetTemplateLocalBare{}
		return struct{}{}, nil
	})
	parkedMust(t, err)
	installed := filepath.Join(workerRoot, "hel")
	parkedMust(t, copyExecutable(workerBinary, installed))
	original, err := os.Stat(installed)
	parkedMust(t, err)
	// The dead worker's exit record names the launch it belongs to.
	const failedLaunch = "failed-launch"
	launch, err := json.Marshal(worker.LaunchRecord{Revision: 1, OperationID: failedLaunch, State: worker.LaunchAccepted, BuildID: "old-build", BootInputs: "old-inputs"})
	parkedMust(t, err)
	parkedMust(t, os.WriteFile(filepath.Join(workerRoot, core.WorkerLaunchStateFile), launch, 0o600))
	exit, err := json.Marshal(map[string]any{
		"launch_id":               failedLaunch,
		"reason":                  "startup failed",
		"harness_startup_failure": map[string]string{"message": "the harness failed to open"},
	})
	parkedMust(t, err)
	parkedMust(t, os.WriteFile(filepath.Join(workerRoot, core.FencedWorkerExitFile), exit, 0o600))

	workspace, err := store.CreateWorkspace("Close without a checkpoint")
	parkedMust(t, err)
	projectDirectory := filepath.Join(root, "workspace")
	parkedMust(t, os.Mkdir(projectDirectory, 0o777))
	record := runtimeTestSession(core.LatchRelaySession, workspace.ID, core.SessionStateClosing)
	record.ProjectDirectory = &projectDirectory
	record.Target = core.TargetLocatorLocalBare{WorkerRoot: workerRoot}
	parkedMust(t, store.SaveSession(&record))
	consent := core.SuspendConsent{WithoutCheckpoint: true, ConfirmNoCheckpoint: true}
	_, err = store.SaveSuspensionIntentWithOriginsWithCommit(&record, nil, &consent, nil, false, nil, core.CloseKindSuspend, func() error { return nil })
	parkedMust(t, err)
	parkedMust(t, store.RecordClosingCancelRequested(&record))

	loaded, err := controller.ControllerLoad()
	parkedMust(t, err)
	channels, err := sessionruntime.SpawnSessionManager(ctx)
	parkedMust(t, err)
	t.Cleanup(channels.Shutdown.Close)
	parkedMust(t, channels.Targets.Send([]sessiontypes.RelaySessionTarget{childCloseReconnectTarget(t, workerRoot)}))
	_, err = channels.Control.WaitForSession(ctx, core.LatchRelaySession, 10*time.Second)
	parkedMust(t, err)
	recovery := channels.Control.SessionGate
	upgrades := WorkerUpgradeCoordinatorSpawn(channels.Control, recovery)
	state := runtimeStateNewWithControllerLoader(channels.Control, loaded, recovery, upgrades.Observer(), controller.ControllerLoad)
	recoverCtx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()

	before := liveDurableSession(t, record.ID)
	_, recoverErr := state.recoverSuspension(recoverCtx, record.ID, nil)
	after := liveDurableSession(t, record.ID)
	if recoverErr == nil || recoverErr.Error() != controller.ErrCloseCancelledBeforeCommit.Error() {
		t.Fatalf("recovery: expected cancellation before commit, got %s", errorChainText(recoverErr))
	}
	if after.State != core.SessionStateError || !reflect.DeepEqual(after.Target, before.Target) {
		t.Fatalf("state = %v, target = %v", after.State, after.Target)
	}
	replacement, err := os.Stat(installed)
	parkedMust(t, err)
	if os.SameFile(original, replacement) {
		t.Fatal("recovery did not replace the dead worker's executable")
	}
	reopened, err := worker.ReadLaunchRecord(workerRoot)
	parkedMust(t, err)
	if reopened.OperationID == "" || reopened.OperationID == failedLaunch {
		t.Fatalf("recovery did not start a worker: launch %+v", reopened)
	}
	status, err := worker.WorkerStopLiveness(workerRoot)
	parkedMust(t, err)
	if status != worker.LivenessDead {
		t.Fatalf("recovery left worker %v", status)
	}
	parkedMust(t, channels.Shutdown.Shutdown(ctx))
}

// A cancelled fenced Move must reopen the dead child relay only when Close runs.
func TestFencedDeadWorkerInPlaceMoveClose(t *testing.T) {
	workerBinary := core.TestWorkerExecutable()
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
	parkedMust(t, copyExecutable(workerBinary, filepath.Join(childRoot, "hel")))
	_, _, err := core.ConfigUpdate(func(config *core.Config) (struct{}, error) {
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
	launchPath, err := core.CurrentLocalWorkerSettingsPath(childRoot)
	parkedMust(t, err)
	if startedDestination || scenario == "prior-move" {
		if startedDestination {
			worker.SeedInPlaceHold(childRoot, operation.OperationID, true)
		}
		launch, err := core.WorkerLaunchConfigRead(launchPath)
		parkedMust(t, err)
		if startedDestination {
			accepted := operation.OperationID
			launch.AcceptedReloadOperationID = &accepted
		} else {
			accepted := "prior-completed-move"
			launch.AcceptedReloadOperationID = &accepted
		}
		if launch.HarnessHome == "" {
			launch.HarnessHome = filepath.Join(childRoot, "profile")
		}
		if launch.Environment == nil {
			launch.Environment = map[string]string{}
		}
		switch scenario {
		case "dest-aws":
			workerstaging.ApplyAwsLaunchEnvironment(launch.Environment, launch.HarnessHome, &core.AwsCredentialSource{Environment: map[string]string{"AWS_PROFILE": "dest-aws"}}, core.ThisMachineOS())
		case "prior-move":
			workerstaging.ApplyAwsLaunchEnvironment(launch.Environment, launch.HarnessHome, &core.AwsCredentialSource{Environment: map[string]string{"AWS_PROFILE": "prior-aws"}}, core.ThisMachineOS())
		case "no-aws":
			delete(launch.Environment, "AWS_PROFILE")
		}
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
	_, err = loaded.RecoverMoveManagedControlled(ctx, &admission, operation, executor, &channels.Control, controller.LifecycleWorker{})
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
	state := runtimeStateNewWithControllerLoader(channels.Control, loaded, recovery, upgrades.Observer(), controller.ControllerLoad)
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

// A parent's close must send an owner through Suspend acceptance. This
// records the absence of an origin before the worker captures the clone.
func TestParentCloseOfAnOwningChildCapturesACloneWithoutARemote(t *testing.T) {
	captureOwningChild(t, nil, false)
}

func TestRetryHistoryOnlyWithFullSuspend(t *testing.T) {
	captureOwningChild(t, func(ctx context.Context, state *RuntimeState, id string) error {
		return state.SuspendSessionWithConsent(ctx, id, core.SuspendConsent{Interrupt: true, DiscardUntracked: true})
	}, false)
}

func TestRetryHistoryOnlyWithOrchestratorClose(t *testing.T) {
	captureOwningChild(t, func(ctx context.Context, state *RuntimeState, id string) error {
		_, err := state.closeOrchestrator(ctx, id)
		return err
	}, false)
}

// A retry refused for a blocker settles the accepted stop like any refused
// capture, instead of leaving the session Closing with a stopped worker.
func TestRetryHistoryOnlyRefusedForABlockerSettlesTheStop(t *testing.T) {
	captureOwningChild(t, func(ctx context.Context, state *RuntimeState, id string) error {
		return state.SuspendSessionWithConsent(ctx, id, core.SuspendConsent{Interrupt: true})
	}, true)
}

func captureOwningChild(t *testing.T, retryHistoryOnly func(context.Context, *RuntimeState, string) error, untracked bool) {
	t.Helper()
	withOwningChild(t, retryHistoryOnly, untracked, nil)
}

func withOwningChild(t *testing.T, retryHistoryOnly func(context.Context, *RuntimeState, string) error, untracked bool, exercise func(*RuntimeState, string)) {
	t.Helper()
	workerBinary := core.TestWorkerExecutable()
	const child = "MJ_TEST_NO_REMOTE_OWNER"
	if _, isChild := os.LookupEnv(child); !isChild {
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(daemonTestsModule, t.Name())).
			Env(child, "1").
			Env("MJ_WORKER_BINARY", workerBinary).
			IsolatedStore(t.TempDir()))
		return
	}

	ctx := t.Context()
	installIsolatedWriter(t)
	root := core.ShortTempDir(t)
	workerRoot := filepath.Join(root, core.LatchRelaySession)
	seedLiveSession(t, root, workerRoot)
	liveMust(t, copyExecutable(workerBinary, filepath.Join(workerRoot, "hel")))
	workspace, err := store.CreateWorkspace("owner")
	liveMust(t, err)
	const parentID = "0123456789abcdef0123456789abcdef"
	parent := runtimeTestSession(parentID, workspace.ID, core.SessionStateRunning)
	resumeSaveSession(t, &parent)
	session := controller.ManagedCloneSession(controller.CommittedRepository(t), core.LatchRelaySession)
	session.WorkspaceID = workspace.ID
	_, _, err = core.ConfigUpdate(func(cfg *core.Config) (struct{}, error) {
		cfg.Targets[session.TargetTemplateID] = core.TargetTemplateLocalBare{}
		return struct{}{}, nil
	})
	liveMust(t, err)
	session.State = core.SessionStateRunning
	session.NoProjectMemory = true
	session.Target = core.TargetLocatorLocalBare{WorkerRoot: workerRoot}
	localCheckout := *session.ProjectDirectory
	file := filepath.Join(localCheckout, "tracked")
	liveMust(t, os.WriteFile(file, []byte("committed\n"), 0o644))
	store.TestGit(localCheckout, []string{"add", "tracked"})
	store.TestGit(localCheckout, []string{"-c", "user.name=Test", "-c", "user.email=test@example.org", "commit", "-m", "unpushed"})
	head := store.TestGit(localCheckout, []string{"rev-parse", "HEAD"})
	liveMust(t, os.WriteFile(file, []byte("edited\n"), 0o644))
	if untracked {
		liveMust(t, os.WriteFile(filepath.Join(localCheckout, "scratch"), []byte("untracked\n"), 0o644))
	}
	relation := runtimeTestSubagent(session.ID, parentID)
	relation.Orchestrator = true
	resumeRegisterSubagent(t, &session, relation, true)
	if retryHistoryOnly != nil {
		// The original stop was interrupted after acceptance and before capture.
		_, err = store.SaveSuspensionIntentWithOriginsWithCommit(&session, nil, &core.SuspendConsent{HistoryOnly: true}, nil, false, nil, core.CloseKindSuspend, func() error { return nil })
		liveMust(t, err)
		stored, err := store.ReadDurableSessionRecord(session.ID)
		liveMust(t, err)
		if stored.State != core.SessionStateClosing {
			t.Fatalf("accepted state = %v", stored.State)
		}
	}
	loaded, err := controller.ControllerLoad()
	liveMust(t, err)
	backend, err := targets.BackendLocator(session.Target, &session, &loaded.Config)
	liveMust(t, err)
	launch, err := workerlaunch.CurrentWorkerLaunchConfig(&loaded.Config, &loaded.State, session.ID, &backend)
	liveMust(t, err)
	launch.Cwd = localCheckout
	launch.HarnessHome = filepath.Join(workerRoot, "profile")
	launch.BridgeCommand = "/usr/bin/false"
	launch.RunMode = core.WorkerRunModeCheckpointOnly
	launch.Subagents.Mode = core.SubagentPolicyMjolnir
	if retryHistoryOnly != nil {
		// Reattach the checkpoint worker for this stop instead of launching a harness.
		op, err := core.NewCommandID("origin-delta-suspend")
		liveMust(t, err)
		scope := core.SuspendCapture{Operation: op, Checkout: localCheckout}
		liveMust(t, core.WorkerSuspendWrite(workerRoot, core.WorkerSuspendAccepted, scope))
		launch.SuspendCapture = &scope
	}
	encodedLaunch, err := core.SerdeJSON(launch)
	liveMust(t, err)
	liveMust(t, os.WriteFile(filepath.Join(workerRoot, "launch.json"), encodedLaunch, 0o666))
	empty := core.MaterializedSessionEmpty(session.ID)
	liveMust(t, store.SaveMaterializedSession(&empty))
	nativeDir := filepath.Join(workerRoot, "profile", "sessions", "2026", "08", "14")
	liveMust(t, os.MkdirAll(nativeDir, 0o777))
	liveMust(t, os.WriteFile(filepath.Join(nativeDir, "rollout-native-session.jsonl"), []byte("{\"type\":\"session_meta\",\"payload\":{\"id\":\"native-session\"}}\n"), 0o666))

	startChildCheckpointWorker(t, workerBinary, workerRoot)
	reconnect := childCloseReconnectTarget(t, workerRoot)
	channels, err := sessionruntime.SpawnSessionManager(ctx)
	liveMust(t, err)
	t.Cleanup(channels.Shutdown.Close)
	channels.Control.InstallSyncRepositoryProvider(func(id string, repos *[]core.SyncRepository) (sessionruntime.SyncInputs, error) {
		if retryHistoryOnly != nil && repos != nil {
			consent, err := store.LoadClosingConsent(id)
			if err != nil {
				return sessionruntime.SyncInputs{}, err
			}
			origins, err := store.LoadClosingAcceptedOrigins(id)
			if err != nil {
				return sessionruntime.SyncInputs{}, err
			}
			if consent == nil || consent.HistoryOnly || consent.WithoutCheckpoint || len(origins) == 0 {
				return sessionruntime.SyncInputs{}, fmt.Errorf("expected Git capture with accepted origins, got consent=%+v origins=%v", consent, origins)
			}
		}
		return loaded.LiveSyncInputs(id, core.ProcessExecutor{}, repos)
	})
	liveMust(t, channels.Targets.Send([]sessiontypes.RelaySessionTarget{reconnect}))
	_, err = channels.Control.WaitForSession(ctx, core.LatchRelaySession, 10*time.Second)
	liveMust(t, err)
	recovery := channels.Control.SessionGate
	upgrades := WorkerUpgradeCoordinatorSpawn(channels.Control, recovery)
	state := runtimeStateNewWithControllerLoader(channels.Control, loaded, recovery, upgrades.Observer(), controller.ControllerLoad)
	if exercise != nil {
		exercise(state, session.ID)
		return
	}
	closeCtx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	if retryHistoryOnly != nil {
		err = retryHistoryOnly(closeCtx, state, session.ID)
	} else {
		api := NewApiBackend(channels.Control.Client(), state.SessionState, delegationExports{state})
		request := core.SubagentToolRequest{
			RequestID:   "close",
			CreatedAtMs: core.EpochMillis(),
			Action:      core.SubagentToolActionCloseAgent{ChildSessionID: session.ID},
		}
		_, err = api.executeSubagentToolDurableWithPeer(closeCtx, parentID, request, core.PeerEvidenceFromMailbox(false), nil)
	}
	if untracked {
		if err == nil || !strings.Contains(errorChainText(err), "scratch") {
			t.Fatalf("retry error = %v, want the untracked-file refusal", err)
		}
		stored, readErr := store.ReadDurableSessionRecord(session.ID)
		liveMust(t, readErr)
		if stored.State == core.SessionStateClosing {
			t.Fatalf("the refused retry left the session Closing: %s", errorChainText(err))
		}
		t.Logf("state after the refused retry: %v (%s)", stored.State, errorChainText(err))
		return
	}
	if err != nil {
		t.Fatal(errorChainText(err))
	}
	checkOwningChildSnapshot(t, &session, head)
}

func checkOwningChildSnapshot(t *testing.T, session *core.SessionRecord, head string) {
	t.Helper()
	m, err := store.LoadPublishedGeneration(session.ID)
	liveMust(t, err)
	if m == nil || !m.IsSealed {
		t.Fatal("missing sealed generation")
	}
	data, _, err := m.ReadManifest()
	liveMust(t, err)
	var manifest checkpoint.Manifest
	liveMust(t, json.Unmarshal(data, &manifest))
	dir := core.CurrentDataLayout().SessionMirrorBuildDir(session.ID, "")
	_, err = checkpoint.VerifyPublishedMirror(t.Context(), dir, manifest)
	liveMust(t, err)
	var snapshot checkpoint.WorkspaceSnapshot
	for _, part := range manifest.Files {
		path := filepath.Join(dir, part.Storage)
		switch filepath.Base(part.Path) {
		case "metadata.json":
			if strings.HasPrefix(part.Path, "git/") {
				meta, err := os.ReadFile(path)
				liveMust(t, err)
				liveMust(t, json.Unmarshal(meta, &snapshot.Metadata))
			}
		case "pack":
			snapshot.Pack = &path
		}
	}
	dest := t.TempDir()
	store.TestGit(dest, []string{"clone", session.ManagedWorktree.SourceRepository, "."})
	_, err = checkpoint.RestoreWorkspaceSnapshot(checkpoint.SystemGit{}, snapshot, dest)
	liveMust(t, err)
	if got := store.TestGit(dest, []string{"rev-parse", "HEAD"}); got != head {
		t.Fatalf("head %s want %s", got, head)
	}
	edit, err := os.ReadFile(filepath.Join(dest, "tracked"))
	liveMust(t, err)
	if string(edit) != "edited\n" {
		t.Fatalf("dirty edit %q", edit)
	}
}

func TestOwningChildCheckpointWorker(t *testing.T) {
	root := os.Getenv("MJ_TEST_OWNING_CHILD_ROOT")
	if root == "" {
		return
	}
	launch, err := core.WorkerLaunchConfigRead(filepath.Join(root, "launch.json"))
	liveMust(t, err)
	liveMust(t, worker.RunDaemon(t.Context(), root, launch))
}

func startChildCheckpointWorker(t *testing.T, workerBinary, workerRoot string) {
	t.Helper()
	workerContext, stopWorker := context.WithCancel(context.Background())
	workerDone := make(chan error, 1)
	workerRunning := true
	go func() {
		cmd := exec.CommandContext(workerContext, workerBinary, "-test.run=^TestOwningChildCheckpointWorker$", "-test.v")
		cmd.Env = append(os.Environ(), "MJ_TEST_OWNING_CHILD_ROOT="+workerRoot)
		out, e := core.RunWithInput(cmd, nil)
		if e != nil || !out.Status.Success() {
			workerDone <- fmt.Errorf("%v %s", e, append(out.Stdout, out.Stderr...))
			return
		}
		workerDone <- nil
	}()
	t.Cleanup(func() {
		stopWorker()
		if workerRunning {
			select {
			case err := <-workerDone:
				if err != nil {
					t.Logf("real worker: %v", err)
				}
			case <-time.After(10 * time.Second):
				t.Error("real worker did not stop")
			}
		}
	})
	for accepting := time.Now().Add(10 * time.Second); ; {
		if _, err := os.Stat(filepath.Join(workerRoot, "control.sock")); err == nil {
			break
		}
		select {
		case err := <-workerDone:
			workerRunning = false
			t.Fatalf("real worker exited before accepting: %v", err)
		default:
		}
		if time.Now().After(accepting) {
			t.Fatal("real worker never accepted")
		}
		time.Sleep(10 * time.Millisecond)
	}
}
