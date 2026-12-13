package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestResetRootRetiresLegacyInputs(t *testing.T) {
	for _, mode := range []string{"fresh", "retain", "replace"} {
		for _, cut := range []int{0, 1, 2, 3, 4} {
			t.Run(fmt.Sprintf("%s/cut-%d", mode, cut), func(t *testing.T) {
				root := t.TempDir()
				legacy := []byte("legacy settings")
				candidate := []byte("candidate settings")
				marker, err := json.Marshal(core.PendingInPlaceReload{CandidateID: "candidate", OperationID: "reload"})
				if err != nil {
					t.Fatal(err)
				}
				oldDir := filepath.Join(root, core.ReloadCandidatesDir, "candidate")
				newDir := filepath.Join(root, core.FencedReloadCandidatesDir, "candidate")
				if err := os.MkdirAll(oldDir, 0700); err != nil {
					t.Fatal(err)
				}
				for path, data := range map[string][]byte{filepath.Join(root, "launch.json"): legacy, filepath.Join(root, core.PendingReloadFile): marker, filepath.Join(oldDir, "launch.json"): candidate} {
					if err := os.WriteFile(path, data, 0600); err != nil {
						t.Fatal(err)
					}
				}
				if cut >= 1 {
					if err := os.MkdirAll(filepath.Dir(newDir), 0700); err != nil {
						t.Fatal(err)
					}
					if err := os.Rename(oldDir, newDir); err != nil {
						t.Fatal(err)
					}
				}
				if cut >= 2 {
					if err := os.Rename(filepath.Join(newDir, "launch.json"), filepath.Join(newDir, core.FencedWorkerSettingsFile)); err != nil {
						t.Fatal(err)
					}
				}
				if cut >= 3 {
					if err := os.WriteFile(filepath.Join(root, core.FencedPendingReloadFile), marker, 0600); err != nil {
						t.Fatal(err)
					}
				}
				if cut >= 4 {
					if err := os.WriteFile(filepath.Join(root, core.FencedWorkerSettingsFile), legacy, 0600); err != nil {
						t.Fatal(err)
					}
					if err := os.Remove(filepath.Join(root, "launch.json")); err != nil {
						t.Fatal(err)
					}
				}
				reset := RootReset{Mode: mode, PreviousProfileRoot: filepath.Join(t.TempDir(), "profile")}
				if _, err := ResetRoot(root, reset); err != nil {
					t.Fatal(err)
				}
				if previous := os.Getenv("MJ_FENCE_PREVIOUS_WORKER"); previous != "" {
					ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
					defer cancel()
					out, err := core.RunWithInput(exec.CommandContext(ctx, previous, "worker", "run", "--root", root, "--config", filepath.Join(root, "launch.json")), nil)
					if err != nil || ctx.Err() != nil || out.Status == nil || out.Status.Success() {
						t.Fatalf("previous worker: status=%v err=%v context=%v stderr=%s", out.Status, err, ctx.Err(), out.Stderr)
					}
				} else {
					operation, err := RollForwardPendingReloadIfAny(root)
					if err != nil || operation != nil {
						t.Fatalf("legacy reload: %v, %v", operation, err)
					}
				}
				want := map[string][]byte{filepath.Join(root, core.FencedWorkerSettingsFile): legacy}
				if mode == "replace" {
					// The replacement supersedes the unapplied reload.
					for _, path := range []string{filepath.Join(root, core.FencedPendingReloadFile), newDir} {
						if _, err := os.Stat(path); !os.IsNotExist(err) {
							t.Fatalf("superseded reload %s remains: %v", path, err)
						}
					}
				} else {
					want[filepath.Join(root, core.FencedPendingReloadFile)] = marker
					want[filepath.Join(newDir, core.FencedWorkerSettingsFile)] = candidate
				}
				for path, data := range want {
					got, err := os.ReadFile(path)
					if err != nil || !bytes.Equal(got, data) {
						t.Fatalf("%s = %q, %v", path, got, err)
					}
				}
				for _, path := range []string{filepath.Join(root, "launch.json"), filepath.Join(root, core.PendingReloadFile), oldDir} {
					if _, err := os.Stat(path); !os.IsNotExist(err) {
						t.Fatalf("legacy input %s remains: %v", path, err)
					}
				}
			})
		}
	}
}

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
