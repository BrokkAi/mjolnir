package workerbin

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
)

func TestFenceRejectedProcess(t *testing.T) {
	if root := os.Getenv("MJ_FENCE_TEST_ROOT"); root != "" {
		os.Exit(workerMain([]string{"hel", "worker", "run", "--root", root, "--config", filepath.Join(root, "wrong"), "--launch-id", "stale", "--launch-revision", "1"}))
	}
	root := t.TempDir()
	settings := []byte(`{"session_id":"test","harness":"codex","bridge_command":"codex-acp","bridge_args":[],"environment":{},"cwd":"/workspace","execution_policy":"configured_approvals"}`)
	digest := sha256.Sum256(settings)
	result, err := worker.PublishSettingsLaunch(root, 0, "", "worker-owner-current", core.WorkerBuildID(), settings, hex.EncodeToString(digest[:]))
	if err != nil || result != worker.LaunchPublished {
		t.Fatalf("publish: %s %v", result, err)
	}
	before, err := os.ReadFile(filepath.Join(root, worker.WorkerLaunchStateFile))
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestFenceRejectedProcess$")
	cmd.Env = append(os.Environ(), "MJ_FENCE_TEST_ROOT="+root)
	err = cmd.Run()
	if exit, ok := err.(*exec.ExitError); !ok || exit.ExitCode() != 75 {
		t.Fatalf("rejected process: %v", err)
	}
	after, err := os.ReadFile(filepath.Join(root, worker.WorkerLaunchStateFile))
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("launch record changed: %v", err)
	}
	for _, name := range []string{core.FencedWorkerStartupFile, core.FencedWorkerExitFile, core.WorkerStartupFile, core.WorkerExitFile, "worker.log"} {
		if _, err := os.Stat(filepath.Join(root, name)); !os.IsNotExist(err) {
			t.Fatalf("rejected worker touched %s: %v", name, err)
		}
	}
}
