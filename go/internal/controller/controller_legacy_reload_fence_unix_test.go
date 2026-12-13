//go:build !windows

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

func TestLegacyFreshResetFirstPublicationCutsOverPendingReload(t *testing.T) {
	const session = "018f9dd2-a3b4-7c8d-9000-123456789abc"
	dir := t.TempDir()
	root := filepath.Join(dir, session)
	candidate := filepath.Join(root, core.ReloadCandidatesDir, "candidate")
	if err := os.MkdirAll(filepath.Join(candidate, "profile"), 0700); err != nil {
		t.Fatal(err)
	}
	settings, err := json.Marshal(map[string]any{"session_id": session, "harness": "codex", "bridge_command": "codex-acp", "bridge_args": []string{}, "environment": map[string]string{}, "cwd": dir, "execution_policy": "configured_approvals"})
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := json.Marshal(core.ReloadCandidateManifest{OperationID: "move", ExpectedStoreID: "store", CandidateID: "candidate", Harness: core.HarnessKindCodex, TargetProfileHome: filepath.Join(dir, "home")})
	if err != nil {
		t.Fatal(err)
	}
	pending, err := json.Marshal(core.PendingInPlaceReload{OperationID: "move", ExpectedStoreID: "store", CandidateID: "candidate"})
	if err != nil {
		t.Fatal(err)
	}
	for path, body := range map[string][]byte{filepath.Join(root, "launch.json"): settings, filepath.Join(root, core.PendingReloadFile): pending, filepath.Join(candidate, "launch.json"): settings, filepath.Join(candidate, "ownership.json"): []byte("ownership"), filepath.Join(candidate, core.ReloadCandidateManifestFile): manifest} {
		if err := os.WriteFile(path, body, 0600); err != nil {
			t.Fatal(err)
		}
	}
	locator := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: root}
	if err := resetLegacyWorkerRoot(locator, session, root, workerRootResetFreshTarget{}, core.ProcessExecutor{}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, worker.WorkerLaunchStateFile)); !os.IsNotExist(err) {
		t.Fatalf("legacy reset wrote launch state: %v", err)
	}
	hash := sha256.Sum256(settings)
	result, err := worker.PublishSettingsLaunch(root, 0, "", "worker-owner-test", "build", settings, hex.EncodeToString(hash[:]))
	if err != nil || result != worker.LaunchPublished {
		t.Fatalf("publication: %s %v", result, err)
	}
	record, err := worker.ReadLaunchRecord(root)
	if err != nil || record.IncludedReloadID != "move" {
		t.Fatalf("reload not included: %+v %v", record, err)
	}
	for _, path := range []string{filepath.Join(root, "launch.json"), filepath.Join(root, core.PendingReloadFile), candidate} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("legacy input remains: %s: %v", path, err)
		}
	}
}
