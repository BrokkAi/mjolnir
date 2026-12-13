package worker

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestResetRootKeepsLockAndFencesDelayedPublication(t *testing.T) {
	root := t.TempDir()
	owner, err := WorkerRootOwnerAcquire(root)
	if err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(filepath.Join(root, "worker.lock"))
	if err != nil {
		t.Fatal(err)
	}
	owner.Release()
	if err := os.WriteFile(filepath.Join(root, core.RelayStateFile), []byte("stale"), 0600); err != nil {
		t.Fatal(err)
	}
	result, err := ResetRoot(root, RootReset{Mode: "fresh"})
	if err != nil || result != LaunchDidRevoke {
		t.Fatalf("reset = %s, %v", result, err)
	}
	after, err := os.Stat(filepath.Join(root, "worker.lock"))
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(before, after) {
		t.Fatal("reset replaced worker.lock")
	}
	if _, err := os.Stat(filepath.Join(root, core.RelayStateFile)); !os.IsNotExist(err) {
		t.Fatalf("relay state remains: %v", err)
	}
	result, err = publishFixture(root, 0, "", "delayed-first", "build", launchTestSettings("first"))
	if err != nil || result != LaunchUnexpectedRevision {
		t.Fatalf("delayed publication = %s, %v", result, err)
	}
}

func TestPublicationFinishesInterruptedReset(t *testing.T) {
	root := t.TempDir()
	owner, err := WorkerRootOwnerAcquire(root)
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(RootReset{Mode: "fresh"})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, resetRecordFile), data, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, core.RelayStateFile), []byte("stale"), 0600); err != nil {
		t.Fatal(err)
	}
	owner.Release()
	result, err := publishFixture(root, 0, "", "delayed-first", "build", launchTestSettings("first"))
	if err != nil || result != LaunchUnexpectedRevision {
		t.Fatalf("publication = %s, %v", result, err)
	}
	if _, err := os.Stat(filepath.Join(root, core.RelayStateFile)); !os.IsNotExist(err) {
		t.Fatalf("relay state remains: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, resetRecordFile)); !os.IsNotExist(err) {
		t.Fatalf("reset record remains: %v", err)
	}
}

func TestReplaceResetKeepsInstalledWorkerForInterruptedRecovery(t *testing.T) {
	root := t.TempDir()
	profile := filepath.Join(t.TempDir(), "profile")
	if err := os.MkdirAll(profile, 0700); err != nil {
		t.Fatal(err)
	}
	installed := filepath.Join(root, "hel")
	if err := os.WriteFile(installed, []byte("installed"), 0700); err != nil {
		t.Fatal(err)
	}
	result, err := ResetRoot(root, RootReset{Mode: "replace", PreviousProfileRoot: profile})
	if err != nil || result != LaunchDidRevoke {
		t.Fatalf("reset = %s, %v", result, err)
	}
	if _, err := os.Stat(installed); err != nil {
		t.Fatalf("installed worker lost: %v", err)
	}
	if _, err := os.Stat(profile); !os.IsNotExist(err) {
		t.Fatalf("profile remains: %v", err)
	}
}
