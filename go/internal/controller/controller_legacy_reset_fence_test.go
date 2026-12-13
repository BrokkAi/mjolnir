package controller

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
)

func TestLegacyResetLeavesCutoverToFirstPublication(t *testing.T) {
	const session = "018f9dd2-a3b4-7c8d-9000-123456789abc"
	for _, mode := range []string{"fresh", "retain", "replace"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			root := filepath.Join(dir, session)
			if err := os.Mkdir(root, 0700); err != nil {
				t.Fatal(err)
			}
			settings, err := json.Marshal(map[string]any{"session_id": session, "harness": "codex", "bridge_command": "codex-acp", "bridge_args": []string{}, "environment": map[string]string{}, "cwd": dir, "execution_policy": "configured_approvals"})
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, "launch.json"), settings, 0600); err != nil {
				t.Fatal(err)
			}
			locator := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: root}
			var reset workerRootReset = workerRootResetFreshTarget{}
			if mode == "retain" {
				reset = workerRootResetInPlace{retainNative: true}
			}
			if mode == "replace" {
				reset = workerRootResetInPlace{previousProfileRoot: filepath.Join(dir, "profile")}
			}
			if err := resetLegacyWorkerRoot(locator, session, root, reset, core.ProcessExecutor{}); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(filepath.Join(root, worker.WorkerLaunchStateFile)); !os.IsNotExist(err) {
				t.Fatalf("legacy reset wrote launch state: %v", err)
			}
			hash := sha256.Sum256(settings)
			result, err := worker.PublishSettingsLaunch(root, 0, "", "worker-owner-test", "build", settings, hex.EncodeToString(hash[:]))
			if err != nil || result != worker.LaunchPublished {
				t.Fatalf("first publication: %s %v", result, err)
			}
			if _, err := os.Stat(filepath.Join(root, "launch.json")); !os.IsNotExist(err) {
				t.Fatalf("legacy settings remain: %v", err)
			}
			record, err := worker.ReadLaunchRecord(root)
			if err != nil || record.State != worker.LaunchPending {
				t.Fatalf("launch record: %+v %v", record, err)
			}
			body, err := os.ReadFile(record.BootInputs)
			if err != nil || string(body) != string(settings) {
				t.Fatalf("boot settings: %s %v", body, err)
			}
		})
	}
}
