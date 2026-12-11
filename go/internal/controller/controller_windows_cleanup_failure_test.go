package controller

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

func TestDestroyMissingPinOnlyIgnoresConfirmedLostPlacement(t *testing.T) {
	if !isolatedEnvironmentChild(t, "MJ_TEST_WINDOWS_LOST_CLEANUP") {
		return
	}
	installIsolatedWriter(t)
	for _, configured := range []bool{false, true} {
		id := "11111111111111111111111111111111"
		if configured {
			id = "22222222222222222222222222222222"
		}
		template := core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "lost.test", Os: core.SshHostOsWindows}, Permissions: core.PermissionModeGuardian, WorkspacePrefix: `.local\share\hel\workspaces`}
		session := store.CheckpointTestSession(id)
		session.State = core.SessionStateRunning
		session.Checkpoint = nil
		session.TargetTemplateID = "winbox"
		machine, err := core.NewMachineID("removed-windows-host")
		if err != nil {
			t.Fatal(err)
		}
		session.MachineID = &machine
		session.Target = core.TargetLocatorSshBare{Host: "lost.test", Workspace: `.local\share\hel\workspaces\` + id}
		runtime := core.TargetRuntimeSettingsFromTemplate(template)
		session.TargetRuntime = &runtime
		project := `C:\work\checkout`
		session.ProjectDirectory = &project
		config := core.DefaultConfig()
		if configured {
			config.Targets["winbox"] = template
			config.Machines[machine] = core.MachineSsh{SSH: template.SSH, WorkspacePrefix: template.WorkspacePrefix}
		}
		state := core.NewStateState()
		state.Sessions.Insert(id, session)
		controller := Controller{Config: config, State: state}
		PersistControllerFixture(&controller)
		loss := &ConfirmedTargetLoss{target: session.Target, machineID: session.MachineID, targetTemplateID: session.TargetTemplateID}
		if !configured && !loss.StillMatches(&session, &config) {
			t.Fatal("fixture loss did not match")
		}
		executor := &ctlTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
			if command.Purpose == "detect target platform" {
				return core.CommandOutput{Stdout: []byte("AMD64\n")}, nil
			}
			return core.CommandOutput{Status: 1}, nil
		}}
		var outcome DestroyOutcome
		err = store.WorkerTestScope(context.Background(), id, func(ctx context.Context) error {
			var err error
			outcome, err = controller.ForceDestroySessionWithLoss(ctx, id, executor, BranchDispositionKeep, loss)
			return err
		})
		if configured {
			if err == nil || !errors.Is(err, workerstaging.ErrWindowsWorkerNeedsPreparation) {
				t.Fatalf("configured placement error=%v", err)
			}
			if got := controller.State.Sessions.GetShared(id); got == nil || got.State != core.SessionStateError {
				t.Fatalf("configured session=%+v", got)
			}
		} else {
			if err != nil {
				env, _ := store.SessionEnvironment(id)
				t.Fatalf("lost placement: %v; environment=%+v", err, env)
			}
			if len(outcome.Warnings) == 0 || !strings.Contains(outcome.Warnings[0], "Resources may remain") {
				t.Fatalf("lost placement warnings=%v", outcome.Warnings)
			}
			if controller.State.Sessions.ContainsKey(id) {
				t.Fatal("lost session remains")
			}
		}
	}
}

func TestBorrowedChildDestroyOnlyIgnoresLostPlacementRemoteFailure(t *testing.T) {
	if !isolatedEnvironmentChild(t, "MJ_TEST_BORROWED_WINDOWS_LOSS") {
		return
	}
	installIsolatedWriter(t)
	for _, scenario := range []string{"lost", "other", "database"} {
		t.Run(scenario, func(t *testing.T) {
			parent := store.CheckpointTestSession(strings.Repeat(string(scenario[0]), 32))
			parent.State = core.SessionStateRunning
			parent.Checkpoint = nil
			parent.TargetTemplateID = "lost-win"
			machine, err := core.NewMachineID("lost-machine")
			requireNoError(t, err)
			parent.MachineID = &machine
			parent.Target = core.TargetLocatorSshBare{Host: "lost.test", Workspace: `.local\share\hel\workspaces\` + parent.ID}
			old := core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "lost.test", Os: core.SshHostOsWindows}, Permissions: core.PermissionModeGuardian, WorkspacePrefix: ".local/share/hel/workspaces"}
			runtime := core.TargetRuntimeSettingsFromTemplate(old)
			parent.TargetRuntime = &runtime
			requireNoError(t, store.SaveSession(&parent))
			child := parent
			child.ID = strings.Repeat(string(scenario[0]+1), 32)
			workerID := child.ID
			child.Target = core.TargetLocatorSshBare{Host: "lost.test", Workspace: `.local\share\hel\workspaces\` + parent.ID, WorkerID: &workerID}
			if scenario == "other" {
				child.Target = core.TargetLocatorSshBare{Host: "other.test", Workspace: `.local\share\hel\workspaces\other`, WorkerID: &workerID}
				child.MachineID = nil
				child.TargetTemplateID = "other-win"
				other := old
				other.SSH.Host = "other.test"
				otherRuntime := core.TargetRuntimeSettingsFromTemplate(other)
				child.TargetRuntime = &otherRuntime
			}
			relation := failedSubagentRelation(child.ID)
			relation.ParentSessionID = parent.ID
			relation.RequestKey = "loss-" + scenario
			requireNoError(t, store.SaveSubagentSession(&child, &relation))
			state, err := store.LoadState()
			requireNoError(t, err)
			config := core.DefaultConfig()
			if scenario == "other" {
				other := old
				other.SSH.Host = "other.test"
				config.Targets["other-win"] = other
			}
			controller := Controller{Config: config, State: state}
			loss := &ConfirmedTargetLoss{target: parent.Target, machineID: parent.MachineID, targetTemplateID: parent.TargetTemplateID}
			if !loss.StillMatches(&parent, &config) {
				t.Fatal("parent loss did not match")
			}
			if scenario == "database" {
				execDatabase(t, "DROP TABLE environment_workers")
			}
			hitOther := false
			executor := &ctlTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
				if strings.Contains(strings.Join(command.Args, " "), "other.test") {
					hitOther = true
				}
				if command.Purpose == "detect target platform" {
					return core.CommandOutput{Stdout: []byte("AMD64\n")}, nil
				}
				return core.CommandOutput{Status: 1}, nil
			}}
			var outcome DestroyOutcome
			err = store.WorkerTestScope(context.Background(), child.ID, func(ctx context.Context) error {
				var err error
				outcome, err = controller.ForceDestroySessionWithLoss(ctx, child.ID, executor, BranchDispositionKeep, loss)
				return err
			})
			if scenario == "lost" {
				if err != nil || len(outcome.Warnings) == 0 || controller.State.Sessions.ContainsKey(child.ID) {
					t.Fatalf("lost child: outcome=%+v err=%v", outcome, err)
				}
			} else if err == nil || !controller.State.Sessions.ContainsKey(child.ID) {
				t.Fatalf("%s failure forgot child: outcome=%+v err=%v", scenario, outcome, err)
			}
			if scenario == "other" && (!hitOther || !errors.Is(err, workerstaging.ErrWindowsWorkerNeedsPreparation)) {
				t.Fatalf("other-host remote failure not reached: contacted=%v err=%v", hitOther, err)
			}
			if scenario == "database" && !strings.Contains(err.Error(), "environment_workers") {
				t.Fatalf("database failure not propagated: %v", err)
			}
		})
	}
}

func TestRetirementStopFailureKeepsMissingWindowsWorkerCause(t *testing.T) {
	joined := retirementFailures{causes: []error{errors.New("other worker"), workerstaging.ErrWindowsWorkerNeedsPreparation}}
	err := workerstaging.WindowsCleanupPreparationFailure(joined)
	if !errors.Is(err, workerstaging.ErrWindowsWorkerNeedsPreparation) {
		t.Fatalf("missing worker cause lost: %v", err)
	}
	refusal, ok := core.RefusalOf(err)
	if !ok {
		t.Fatalf("missing worker guidance lost: %v", err)
	}
	if refusal.Message() != "This Windows host needs the current worker build. Destroy the session from the desktop app or the command line, which prepare the host first." {
		t.Fatalf("message=%q", refusal.Message())
	}
}
