//go:build !windows

package controller

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

func TestRestoreResetRejectsPreviousWorker(t *testing.T) {
	previous, current := os.Getenv("MJ_FENCE_PREVIOUS_WORKER"), os.Getenv("MJ_FENCE_CURRENT_WORKER")
	if previous == "" || current == "" {
		t.Skip("set MJ_FENCE_PREVIOUS_WORKER and MJ_FENCE_CURRENT_WORKER")
	}
	t.Setenv("MJ_WORKER_BINARY", current)
	const session = "018f9dd2-a3b4-7c8d-9000-123456789abc"
	dir := t.TempDir()
	root := filepath.Join(dir, session)
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	sentinel, bridge := filepath.Join(dir, "agent-ran"), filepath.Join(dir, "bridge")
	if err := os.WriteFile(bridge, []byte("#!/bin/sh\nprintf yes > \"$MJ_TEST_SENTINEL\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	settings, err := json.Marshal(map[string]any{"run_mode": "harness", "session_id": session, "harness": "codex", "bridge_command": bridge, "bridge_args": []string{}, "environment": map[string]string{"CODEX_HOME": filepath.Join(dir, "home"), "MJ_TEST_SENTINEL": sentinel}, "cwd": dir, "execution_policy": "configured_approvals"})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "launch.json"), settings, 0600); err != nil {
		t.Fatal(err)
	}
	locator := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: root}
	install, err := workerstaging.WorkerInstallForTarget(locator, core.ProcessExecutor{})
	if err != nil {
		t.Fatal(err)
	}
	if err := workerstaging.InstallWorkerBinary(core.ProcessExecutor{}, locator, session, install, "hel"); err != nil {
		t.Fatal(err)
	}
	if err := resetWorkerRoot(locator, session, root, workerRootResetFreshTarget{}, core.ProcessExecutor{}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	out, err := core.RunWithInput(exec.CommandContext(ctx, previous, "worker", "run", "--root", root, "--config", filepath.Join(root, "launch.json")), nil)
	if err != nil || ctx.Err() != nil || out.Status == nil || out.Status.Success() {
		t.Fatalf("previous worker: status=%v err=%v context=%v stderr=%s", out.Status, err, ctx.Err(), out.Stderr)
	}
	if _, err := os.Stat(sentinel); !os.IsNotExist(err) {
		t.Fatalf("agent ran after reset: %v", err)
	}
}
