package controller

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

func TestWindowsDestroyRetainsSessionWhenCleanupHelperFails(t *testing.T) {
	if !isolatedEnvironmentChild(t, "MJ_TEST_WINDOWS_CLEANUP_STATUS") {
		return
	}
	installIsolatedWriter(t)
	source := filepath.Join(t.TempDir(), "hel.exe")
	if err := os.WriteFile(source, []byte(core.WorkerBuildStamp()), 0600); err != nil {
		t.Fatal(err)
	}
	workerstaging.PinnedWorkerBinarySources.Set(&workerstaging.WorkerBinarySourceSnapshot{Entries: map[workerstaging.WorkerBinarySourceKey]workerstaging.WorkerBinarySourceResult{
		{Arch: "x86_64", Requirement: workerstaging.WorkerBinaryRequirementWindows}: {Availability: workerstaging.WorkerBinaryAvailabilityLocal{Path: source}},
	}})
	for i, scenario := range []string{"windows-cleanup", "remove-raw-launch-record", "stopped-raw"} {
		failure := scenario
		if scenario == "stopped-raw" {
			failure = "remove-raw-launch-record"
		}
		id := fmt.Sprintf("%032x", 100+i)
		template := core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "win.test", Os: core.SshHostOsWindows}, Permissions: core.PermissionModeGuardian, WorkspacePrefix: ".local/share/hel/workspaces"}
		session := store.CheckpointTestSession(id)
		session.State, session.Checkpoint = core.SessionStateRunning, nil
		if scenario == "stopped-raw" {
			session.State = core.SessionStateStopped
		}
		session.TargetTemplateID = "winbox"
		session.Target = core.TargetLocatorSshBare{Host: "win.test", Workspace: ".local/share/hel/workspaces/" + id}
		runtime := core.TargetRuntimeSettingsFromTemplate(template)
		session.TargetRuntime = &runtime
		if failure == "remove-raw-launch-record" {
			directory := `C:\checkout`
			session.ProjectDirectory = &directory
		}
		config := core.DefaultConfig()
		config.Targets["winbox"] = template
		state := core.NewStateState()
		state.Sessions.Insert(id, session)
		controller := Controller{Config: config, State: state}
		PersistControllerFixture(&controller)
		executor := &ctlTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
			if command.Purpose == "detect target platform" {
				return core.CommandOutput{Stdout: []byte("AMD64\n")}, nil
			}
			args := strings.Join(command.Args, " ")
			if strings.Contains(args, "--hel-run") {
				if strings.Contains(args, failure) {
					return core.CommandOutput{Status: 1, Stderr: []byte("hel-run-start\nlocked\nhel-run-exit: 1\n")}, nil
				}
				return core.CommandOutput{Stderr: []byte("hel-run-start\n\nhel-run-exit: 0\n")}, nil
			}
			return core.CommandOutput{}, nil
		}}
		err := store.WorkerTestScope(context.Background(), id, func(ctx context.Context) error {
			if scenario == "stopped-raw" {
				_, _, err := controller.DestroySessionControlledWithCheckoutAndLoss(ctx, id, executor, BranchDispositionKeep, CheckoutDispositionRemove, nil)
				return err
			}
			_, err := controller.ForceDestroySession(ctx, id, executor, BranchDispositionKeep)
			return err
		})
		refusal, ok := core.RefusalOf(err)
		if err == nil || !ok || !strings.Contains(refusal.Message(), "Retry Destroy") || !strings.Contains(refusal.Message(), "Settings > Machines") {
			t.Fatalf("%s: refusal=%v err=%v", failure, refusal, err)
		}
		if got := controller.State.Sessions.GetShared(id); got == nil || (scenario != "stopped-raw" && got.State != core.SessionStateError) {
			t.Fatalf("%s: lost session: %+v", failure, got)
		}
	}
}

func TestBorrowerLossContinuesThroughOtherEnvironments(t *testing.T) {
	if !isolatedEnvironmentChild(t, "MJ_TEST_BORROWER_MULTIPLE_LOSS") {
		return
	}
	installIsolatedWriter(t)
	for index, failOther := range []bool{false, true} {
		parentID := fmt.Sprintf("%032x", 100+index*3)
		childID := fmt.Sprintf("%032x", 101+index*3)
		otherID := fmt.Sprintf("%032x", 102+index*3)
		machine, err := core.NewMachineID("lost-machine")
		requireNoError(t, err)
		parent := store.CheckpointTestSession(parentID)
		parent.State, parent.Checkpoint = core.SessionStateRunning, nil
		parent.TargetTemplateID, parent.MachineID = "lost-win", &machine
		parent.Target = core.TargetLocatorSshBare{Host: "lost.test", Workspace: ".local/share/hel/workspaces/" + parentID}
		win := core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "lost.test", Os: core.SshHostOsWindows}, Permissions: core.PermissionModeGuardian, WorkspacePrefix: ".local/share/hel/workspaces"}
		runtime := core.TargetRuntimeSettingsFromTemplate(win)
		parent.TargetRuntime = &runtime
		requireNoError(t, store.SaveSession(&parent))
		child := parent
		child.ID = childID
		child.Target = core.TargetLocatorSshBare{Host: "lost.test", Workspace: ".local/share/hel/workspaces/" + parentID, WorkerID: &childID}
		relation := failedSubagentRelation(childID)
		relation.ParentSessionID, relation.RequestKey = parentID, "multi-"+childID
		requireNoError(t, store.SaveSubagentSession(&child, &relation))
		other := store.CheckpointTestSession(otherID)
		other.State, other.Checkpoint = core.SessionStateRunning, nil
		other.TargetTemplateID = "other-posix"
		other.Target = core.TargetLocatorSshBare{Host: "other.test", Workspace: ".local/share/hel/workspaces/" + otherID}
		posix := core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "other.test", Os: core.SshHostOsPosix}, Permissions: core.PermissionModeGuardian, WorkspacePrefix: ".local/share/hel/workspaces"}
		otherRuntime := core.TargetRuntimeSettingsFromTemplate(posix)
		other.TargetRuntime = &otherRuntime
		requireNoError(t, store.SaveSession(&other))
		execDatabase(t, fmt.Sprintf(`INSERT INTO environment_workers (lease_id,environment_id,worker_session_id,kind,host,resource_id,address,workspace,worker_id,workspace_storage,borrowed_from,target_template_id,runtime_json,machine_id,data_root)
			SELECT 'other-%s',environment_id,'%s',kind,host,resource_id,address,workspace,'%s',workspace_storage,borrowed_from,target_template_id,runtime_json,machine_id,data_root FROM environment_workers WHERE worker_session_id='%s'`, childID, childID, childID, otherID))
		state, err := store.LoadState()
		requireNoError(t, err)
		config := core.DefaultConfig()
		config.Targets["other-posix"] = posix
		controller := Controller{Config: config, State: state}
		loss := &ConfirmedTargetLoss{target: parent.Target, machineID: parent.MachineID, targetTemplateID: parent.TargetTemplateID}
		stopped, cleaned := false, false
		executor := &ctlTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
			args := strings.Join(command.Args, " ")
			if strings.Contains(args, "other.test") {
				if strings.Contains(command.Purpose, "stop Mjolnir") {
					stopped = true
				}
				if strings.Contains(command.Purpose, "remove a stopped borrowed") {
					cleaned = true
					if failOther {
						return core.CommandOutput{}, errors.New("other host cleanup failed")
					}
				}
				return core.CommandOutput{}, nil
			}
			if command.Purpose == "detect target platform" {
				return core.CommandOutput{Stdout: []byte("AMD64\n")}, nil
			}
			return core.CommandOutput{Status: 1}, nil
		}}
		var outcome DestroyOutcome
		err = store.WorkerTestScope(context.Background(), childID, func(ctx context.Context) error {
			var err error
			outcome, err = controller.ForceDestroySessionWithLoss(ctx, childID, executor, BranchDispositionKeep, loss)
			return err
		})
		if !stopped || !cleaned {
			t.Fatalf("other host skipped: stop=%v cleanup=%v err=%v", stopped, cleaned, err)
		}
		if failOther {
			if err == nil || !strings.Contains(err.Error(), "other host cleanup failed") || !controller.State.Sessions.ContainsKey(childID) {
				t.Fatalf("other failure: %v", err)
			}
		} else if err != nil || len(outcome.Warnings) == 0 || controller.State.Sessions.ContainsKey(childID) {
			t.Fatalf("lost warning: outcome=%+v err=%v", outcome, err)
		}
	}
}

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
