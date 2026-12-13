package worker

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestPublicationSweepsOnlyEarlierLaunchLogs(t *testing.T) {
	root := t.TempDir()
	old := core.WorkerLaunchLogName("worker-owner-old")
	current := core.WorkerLaunchLogName("worker-owner-new")
	for _, name := range []string{old, current, "worker-launch-state.json", "worker-launch-unrelated.txt", "worker-launch-bad.log"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte("keep"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	// Start from an actual revoked record, so publication replaces a prior launch.
	if err := os.Remove(filepath.Join(root, "worker-launch-state.json")); err != nil {
		t.Fatal(err)
	}
	result, err := publishFixture(root, 0, "", "worker-owner-old", "build", launchTestSettings("old"))
	if err != nil || result != LaunchPublished {
		t.Fatalf("publish old: %s %v", result, err)
	}
	result, err = RevokeLaunch(root, 2, LaunchPending, "worker-owner-old")
	if err != nil || result != LaunchDidRevoke {
		t.Fatalf("revoke: %s %v", result, err)
	}
	// The first publication swept the future ID; simulate its delayed dispatch.
	if err := os.WriteFile(filepath.Join(root, current), []byte("current"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, old), []byte("old"), 0600); err != nil {
		t.Fatal(err)
	}
	result, err = publishFixture(root, 3, LaunchRevoked, "worker-owner-new", "build", launchTestSettings("new"))
	if err != nil || result != LaunchPublished {
		t.Fatalf("publish new: %s %v", result, err)
	}
	if _, err := os.Stat(filepath.Join(root, old)); !os.IsNotExist(err) {
		t.Fatalf("old log remains: %v", err)
	}
	for _, name := range []string{current, "worker-launch-state.json", "worker-launch-unrelated.txt", "worker-launch-bad.log"} {
		if _, err := os.Stat(filepath.Join(root, name)); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
}
