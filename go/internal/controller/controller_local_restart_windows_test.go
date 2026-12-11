//go:build windows

package controller

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

func TestLocalWindowsRestartReadsUpdatedLaunch(t *testing.T) {
	if root := os.Getenv("MJ_LOCAL_RESTART_READER"); root != "" {
		launch, err := core.WorkerLaunchConfigRead(filepath.Join(root, "launch.json"))
		if err != nil {
			t.Fatal(err)
		}
		fmt.Println("store=" + launch.WindowsWorkerStore)
		return
	}
	const child = "MJ_LOCAL_RESTART_TEST"
	if os.Getenv(child) == "" {
		targets.NewIsolatedTest(targets.TestName("controller::tests", t.Name())).IsolatedStore(t.TempDir()).Env(child, "1").Run()
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	const id = "018f9dd2-a3b4-7c8d-9000-123456789abc"
	root := filepath.Join(t.TempDir(), "workers", id)
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "launch.json"), []byte(`{}`), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MJ_WORKER_BINARY", core.TestWorkerExecutable())
	record := store.CheckpointTestSession(id)
	record.Target = core.TargetLocatorLocalBare{WorkerRoot: root}
	if err := store.SaveSession(&record); err != nil {
		t.Fatal(err)
	}
	backend := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: root}
	launch := &core.WorkerLaunchConfig{
		SessionID: id, WindowsWorkerStore: filepath.Join(t.TempDir(), "selected-store"),
		CPUAccounting: core.CpuAccountingModeProcessTree,
		Subagents:     core.SubagentPolicy{Mode: core.SubagentPolicyNative}, ReviewTrigger: core.ReviewTriggerOff,
		RunMode: core.WorkerRunModeHarness, Harness: core.HarnessKindCodex, HarnessHome: root,
		HarnessRuntime: core.HarnessRuntimePolicyAmbient, ExecutionPolicy: core.ExecutionPolicyUnconstrained,
		ClaudePermissionMode: core.ClaudePermissionModeAuto,
	}
	observed := false
	executor := &checkpointTestsExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
		if command.Purpose != "start detached Mjolnir worker" {
			return core.CommandOutput{Status: 0}, nil
		}
		exe := filepath.Join(root, "hel.exe")
		cmd := exec.Command(exe, "-test.run=^TestLocalWindowsRestartReadsUpdatedLaunch$")
		cmd.Env = append(os.Environ(), "MJ_LOCAL_RESTART_READER="+root)
		out, err := core.Capture(context.Background(), cmd)
		if err != nil {
			return core.CommandOutput{}, err
		}
		if !out.Status.Success() || !strings.Contains(string(out.Stdout), "store="+launch.WindowsWorkerStore) {
			return core.CommandOutput{}, fmt.Errorf("replacement read %q: %s", out.Stdout, out.Stderr)
		}
		observed = true
		return core.CommandOutput{Status: 1, Stderr: []byte("test stops after replacement reads launch")}, nil
	}}
	c := bareRestartController()
	reconnect := core.NewCommandSpec("unused", nil)
	err := store.WorkerTestScopeAsync(context.Background(), id, func(ctx context.Context) error {
		_, err := c.restartWorkerWithInstalledBinary(ctx, id, executor, installedWorkerRestart{Backend: backend, WorkerRoot: root, Reconnect: &reconnect, Launch: launch, Messages: &restartForCheckpoint})
		return err
	})
	if !observed {
		t.Fatalf("replacement did not read launch: %v", err)
	}
}
