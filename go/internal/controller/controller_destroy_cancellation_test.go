package controller

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func TestDestroyCancellationAfterRemoteCleanupPreservesLocalData(t *testing.T) {
	if !isolatedEnvironmentChild(t, "MJ_TEST_DESTROY_CANCEL_LOCAL_DATA") {
		return
	}
	installIsolatedWriter(t)
	for index, stopped := range []bool{false, true} {
		id := "11111111111111111111111111111111"
		if index != 0 {
			id = "22222222222222222222222222222222"
		}
		session := store.CheckpointTestSession(id)
		session.State, session.Checkpoint = core.SessionStateRunning, nil
		if stopped {
			session.State = core.SessionStateStopped
		}
		session.TargetTemplateID = "ssh"
		session.Target = core.TargetLocatorSshBare{Host: "example.test", Workspace: ".local/share/hel/workspaces/" + id}
		template := core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "example.test", Os: core.SshHostOsPosix}, Permissions: core.PermissionModeGuardian, WorkspacePrefix: ".local/share/hel/workspaces"}
		runtime := core.TargetRuntimeSettingsFromTemplate(template)
		session.TargetRuntime = &runtime
		project := "/checkout"
		session.ProjectDirectory = &project
		config := core.DefaultConfig()
		config.Targets["ssh"] = template
		state := core.NewStateState()
		state.Sessions.Insert(id, session)
		controller := Controller{Config: config, State: state}
		PersistControllerFixture(&controller)
		mirror := core.CurrentDataLayout().SessionMirrorBuildDir(id, "")
		if err := os.MkdirAll(mirror, 0700); err != nil {
			t.Fatal(err)
		}
		marker := filepath.Join(mirror, "keep")
		if err := os.WriteFile(marker, []byte("mirror"), 0600); err != nil {
			t.Fatal(err)
		}
		var cancelled atomic.Bool
		executor := &ctlTestExecutor{
			cancelled: cancelled.Load,
			execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
				if strings.Contains(strings.Join(command.Args, " "), "mj-remove-launch") {
					cancelled.Store(true)
				}
				return core.CommandOutput{}, nil
			},
		}
		err := store.WorkerTestScope(context.Background(), id, func(ctx context.Context) error {
			if stopped {
				_, _, err := controller.DestroySessionControlledWithCheckoutAndLoss(ctx, id, executor, BranchDispositionKeep, CheckoutDispositionRemove, nil)
				return err
			}
			_, err := controller.ForceDestroySession(ctx, id, executor, BranchDispositionKeep)
			return err
		})
		if !cancelled.Load() || err == nil || !strings.Contains(err.Error(), "cancel") {
			t.Fatalf("stopped=%v cancelled=%v err=%v", stopped, cancelled.Load(), err)
		}
		if _, err := os.Stat(marker); err != nil {
			t.Fatalf("stopped=%v mirror removed: %v", stopped, err)
		}
		record, err := store.ReadDurableSessionRecord(id)
		if err != nil || record == nil {
			t.Fatalf("stopped=%v record=%+v err=%v", stopped, record, err)
		}
	}
}
