//go:build !windows

package worker

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// The control run proves these settings actually start the bridge in 3.4.0.
func TestResetRootRejectsPreviousWorkerWithValidSettings(t *testing.T) {
	previous := os.Getenv("MJ_FENCE_PREVIOUS_WORKER")
	if previous == "" {
		t.Skip("set MJ_FENCE_PREVIOUS_WORKER to run the previous release")
	}
	for _, mode := range []string{"control", "fresh", "retain", "replace"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			root := filepath.Join(dir, "root")
			if err := os.Mkdir(root, 0700); err != nil {
				t.Fatal(err)
			}
			sentinel := filepath.Join(dir, "agent-ran")
			bridge := filepath.Join(dir, "bridge")
			if err := os.WriteFile(bridge, []byte("#!/bin/sh\nprintf yes > \"$MJ_TEST_SENTINEL\"\n"), 0700); err != nil {
				t.Fatal(err)
			}
			settings, err := json.Marshal(map[string]any{
				"run_mode": "harness", "session_id": "018f9dd2-a3b4-7c8d-9000-123456789abc", "harness": "codex", "bridge_command": bridge,
				"bridge_args": []string{}, "environment": map[string]string{"CODEX_HOME": filepath.Join(dir, "home"), "MJ_TEST_SENTINEL": sentinel},
				"cwd": dir, "execution_policy": "configured_approvals",
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, "launch.json"), settings, 0600); err != nil {
				t.Fatal(err)
			}
			if mode != "control" {
				if _, err := ResetRoot(root, RootReset{Mode: mode, PreviousProfileRoot: filepath.Join(dir, "old-profile")}); err != nil {
					t.Fatal(err)
				}
			}
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			out, err := core.RunWithInput(exec.CommandContext(ctx, previous, "worker", "run", "--root", root, "--config", filepath.Join(root, "launch.json")), nil)
			if err != nil || ctx.Err() != nil || out.Status == nil || out.Status.Success() {
				t.Fatalf("previous worker: status=%v err=%v context=%v stderr=%s", out.Status, err, ctx.Err(), out.Stderr)
			}
			_, err = os.Stat(sentinel)
			if mode == "control" && err != nil {
				log, _ := os.ReadFile(filepath.Join(root, "worker.log"))
				t.Fatalf("control did not run bridge: %v log=%s", err, log)
			}
			if mode != "control" && !os.IsNotExist(err) {
				t.Fatalf("agent ran after reset: %v", err)
			}
		})
	}
}
