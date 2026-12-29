//go:build windows

package workerstaging

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestWindowsProfileRefreshPreservesNativeSkills(t *testing.T) {
	home := t.TempDir()
	for name, body := range map[string]string{"skills/.system/keep": "native", "skills/user/remove": "stale", "config.toml": "old"} {
		path := filepath.Join(home, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chmod(filepath.Join(home, "config.toml"), 0400); err != nil {
		t.Fatal(err)
	}
	locator := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: t.TempDir()}
	if err := ClearProfileConfiguration(core.ProcessExecutor{}, locator, "session", home, core.HarnessKindCodex); err != nil {
		t.Fatal(err)
	}
	if body, err := os.ReadFile(filepath.Join(home, "skills", ".system", "keep")); err != nil || string(body) != "native" {
		t.Fatalf("native skill = %q, %v", body, err)
	}
	for _, path := range []string{filepath.Join(home, "skills", "user"), filepath.Join(home, "config.toml")} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("stale path %s: %v", path, err)
		}
	}
}

func TestWindowsReloadCandidateWritesManifestLocally(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "worker")
	stage := filepath.Join(base, "stage")
	if err := os.MkdirAll(filepath.Join(stage, "profile"), 0700); err != nil {
		t.Fatal(err)
	}
	for name, value := range map[string]string{"launch.json": "launch", "ownership.json": "owner", core.WorkerPeerFile: "peer", "manifest.json": "candidate"} {
		if err := os.WriteFile(filepath.Join(stage, name), []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	locator := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: root}
	staged := StagedWorkerProfile{Launch: filepath.Join(stage, "launch.json"), Ownership: filepath.Join(stage, "ownership.json"), Profile: filepath.Join(stage, "profile")}
	if err := InstallReloadCandidate(core.ProcessExecutor{}, locator, "session", root, "candidate", filepath.Join(stage, "manifest.json"), staged); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, core.ReloadCandidatesDir, "candidate", "manifest.json")
	if body, err := os.ReadFile(path); err != nil || string(body) != "candidate" {
		t.Fatalf("manifest = %q, %v", body, err)
	}
	if err := RemoveReloadCandidate(&workerTestExecutor{}, locator, root, "candidate"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Dir(path)); !os.IsNotExist(err) {
		t.Fatalf("candidate after removal: %v", err)
	}
}
