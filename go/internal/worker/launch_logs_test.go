package worker

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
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
	t.Run("failed record write preserves predecessor", func(t *testing.T) {
		if runtime.GOOS == "windows" || os.Geteuid() == 0 {
			t.Skip("directory permissions do not deny writes on this host")
		}
		_, err := withLaunchLock(root, func(owner *WorkerRootOwner) (LaunchResult, error) {
			record, err := ReadLaunchRecord(root)
			if err != nil {
				return "", err
			}
			previous := record.OperationID
			record.OperationID = "worker-owner-new"
			if err := os.Chmod(root, 0500); err != nil {
				return "", err
			}
			defer func() { _ = os.Chmod(root, 0700) }()
			err = owner.writePublishedLaunch(record, previous)
			if err == nil || !strings.Contains(err.Error(), ".worker-launch-state.json.") {
				t.Errorf("expected record write failure, got %v", err)
			}
			return "", nil
		})
		if err != nil {
			t.Fatal(err)
		}
		record, err := ReadLaunchRecord(root)
		if err != nil || record.OperationID != "worker-owner-old" {
			t.Fatalf("record = %+v, %v", record, err)
		}
		if _, err := os.Stat(filepath.Join(root, old)); err != nil {
			t.Fatalf("record's log lost: %v", err)
		}
	})
	result, err = publishFixture(root, 3, LaunchRevoked, "worker-owner-new", "build", launchTestSettings("new"))
	if err != nil || result != LaunchPublished {
		t.Fatalf("publish new: %s %v", result, err)
	}
	for _, name := range []string{old, current, "worker-launch-state.json", "worker-launch-unrelated.txt", "worker-launch-bad.log"} {
		if _, err := os.Stat(filepath.Join(root, name)); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
	result, err = RevokeLaunch(root, 4, LaunchPending, "worker-owner-new")
	if err != nil || result != LaunchDidRevoke {
		t.Fatalf("revoke new: %s %v", result, err)
	}
	result, err = publishFixture(root, 5, LaunchRevoked, "worker-owner-next", "build", launchTestSettings("next"))
	if err != nil || result != LaunchPublished {
		t.Fatalf("publish next: %s %v", result, err)
	}
	if _, err := os.Stat(filepath.Join(root, old)); !os.IsNotExist(err) {
		t.Fatalf("earlier log remains: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, current)); err != nil {
		t.Fatalf("predecessor log lost: %v", err)
	}
}
