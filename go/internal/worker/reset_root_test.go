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
	data, err := json.Marshal(RootReset{Mode: "fresh", ResetRevision: 1})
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

func TestResetRootComparesObservedLaunch(t *testing.T) {
	root := t.TempDir()
	profile := filepath.Join(t.TempDir(), "profile")
	if err := os.MkdirAll(profile, 0700); err != nil {
		t.Fatal(err)
	}
	result, err := publishFixture(root, 0, "", "new-launch", "build", launchTestSettings("new"))
	if err != nil || result != LaunchPublished {
		t.Fatalf("publish: %s %v", result, err)
	}
	before, err := ReadLaunchRecord(root)
	if err != nil {
		t.Fatal(err)
	}
	relay := filepath.Join(root, core.RelayStateFile)
	if err := os.WriteFile(relay, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	reset := RootReset{Mode: "replace", PreviousProfileRoot: profile}
	result, err = ResetRoot(root, reset)
	if err != nil || result != LaunchUnexpectedRevision {
		t.Fatalf("stale reset: %s %v", result, err)
	}
	after, err := ReadLaunchRecord(root)
	if err != nil || after != before || after.State != LaunchPending {
		t.Fatalf("changed launch: %+v %v", after, err)
	}
	if b, err := os.ReadFile(relay); err != nil || string(b) != "keep" {
		t.Fatalf("changed relay: %q %v", b, err)
	}
	if _, err := os.Stat(profile); err != nil {
		t.Fatalf("changed profile: %v", err)
	}
	reset.ExpectedRevision, reset.ExpectedState = before.Revision, LaunchAccepted
	result, err = ResetRoot(root, reset)
	if err != nil || result != LaunchUnexpectedRevision {
		t.Fatalf("stale state reset: %s %v", result, err)
	}
	if b, err := os.ReadFile(relay); err != nil || string(b) != "keep" {
		t.Fatalf("stale state changed relay: %q %v", b, err)
	}
	reset.ExpectedState = before.State
	result, err = ResetRoot(root, reset)
	if err != nil || result != LaunchDidRevoke {
		t.Fatalf("fresh reset: %s %v", result, err)
	}
	after, err = ReadLaunchRecord(root)
	if err != nil || after.Revision != before.Revision+1 || after.State != LaunchRevoked {
		t.Fatalf("reset launch: %+v %v", after, err)
	}
	if _, err := os.Stat(profile); !os.IsNotExist(err) {
		t.Fatalf("profile remains: %v", err)
	}
	if _, err := os.Stat(relay); !os.IsNotExist(err) {
		t.Fatalf("relay remains: %v", err)
	}
}

func TestInterruptedResetAdvancesRevisionOnce(t *testing.T) {
	for _, written := range []bool{false, true} {
		t.Run(fmt.Sprint(written), func(t *testing.T) {
			root := t.TempDir()
			result, err := publishFixture(root, 0, "", "new-launch", "build", launchTestSettings("new"))
			if err != nil || result != LaunchPublished {
				t.Fatalf("publish: %s %v", result, err)
			}
			before, err := ReadLaunchRecord(root)
			if err != nil {
				t.Fatal(err)
			}
			owner, err := WorkerRootOwnerAcquire(root)
			if err != nil {
				t.Fatal(err)
			}
			reset := RootReset{Mode: "fresh", ExpectedRevision: before.Revision, ExpectedState: before.State, ResetRevision: before.Revision + 1}
			data, err := json.Marshal(reset)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, resetRecordFile), data, 0600); err != nil {
				t.Fatal(err)
			}
			if written {
				before.State = LaunchRevoked
				if err := owner.writeLaunchRecord(before); err != nil {
					t.Fatal(err)
				}
			}
			owner.Release()
			result, err = ResetRoot(root, reset)
			if err != nil || result != LaunchUnexpectedRevision {
				t.Fatalf("finish: %s %v", result, err)
			}
			after, err := ReadLaunchRecord(root)
			if err != nil || after.Revision != reset.ResetRevision || after.State != LaunchRevoked {
				t.Fatalf("record: %+v %v", after, err)
			}
			if _, err := os.Stat(filepath.Join(root, resetRecordFile)); !os.IsNotExist(err) {
				t.Fatalf("reset marker remains: %v", err)
			}
		})
	}
}

func TestControlOperationsSettleInterruptedReset(t *testing.T) {
	for _, written := range []bool{false, true} {
		for _, op := range []string{"revoke", "publish", "finish", "reset"} {
			t.Run(fmt.Sprintf("%t/%s", written, op), func(t *testing.T) {
				root := t.TempDir()
				if r, err := publishFixture(root, 0, "", "worker-owner-first", "build", launchTestSettings("first")); err != nil || r != LaunchPublished {
					t.Fatalf("publish: %s %v", r, err)
				}
				before, err := ReadLaunchRecord(root)
				if err != nil {
					t.Fatal(err)
				}
				owner, err := WorkerRootOwnerAcquire(root)
				if err != nil {
					t.Fatal(err)
				}
				marker, err := json.Marshal(RootReset{Mode: "fresh", ExpectedRevision: before.Revision, ExpectedState: before.State, ResetRevision: before.Revision + 1})
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(root, resetRecordFile), marker, 0600); err != nil {
					t.Fatal(err)
				}
				if written {
					before.State = LaunchRevoked
					if err := owner.writeLaunchRecord(before); err != nil {
						t.Fatal(err)
					}
					before.State = LaunchPending
				}
				owner.Release()
				var r LaunchResult
				switch op {
				case "revoke":
					r, err = RevokeLaunch(root, before.Revision, before.State, before.OperationID)
				case "publish":
					r, err = publishFixture(root, before.Revision, before.State, "worker-owner-second", "build", launchTestSettings("second"))
				case "finish":
					r, err = FinishCutover(root)
				case "reset":
					r, err = ResetRoot(root, RootReset{Mode: "fresh", ExpectedRevision: before.Revision, ExpectedState: before.State})
				}
				want := LaunchUnexpectedRevision
				if op == "finish" {
					want = LaunchPublished
				}
				if err != nil || r != want {
					t.Fatalf("%s: %s %v", op, r, err)
				}
				after, err := ReadLaunchRecord(root)
				if err != nil || after.Revision != before.Revision+1 || after.State != LaunchRevoked {
					t.Fatalf("settled: %+v %v", after, err)
				}
				if _, err := os.Stat(filepath.Join(root, resetRecordFile)); !os.IsNotExist(err) {
					t.Fatalf("marker: %v", err)
				}
				r, err = ResetRoot(root, RootReset{Mode: "fresh", ExpectedRevision: after.Revision, ExpectedState: after.State})
				if err != nil || r != LaunchDidRevoke {
					t.Fatalf("restore: %s %v", r, err)
				}
				after, err = ReadLaunchRecord(root)
				if err != nil {
					t.Fatal(err)
				}
				r, err = publishFixture(root, after.Revision, after.State, "worker-owner-second", "build", launchTestSettings("second"))
				if err != nil || r != LaunchPublished {
					t.Fatalf("later launch: %s %v", r, err)
				}
			})
		}
	}
}

func TestAcceptanceRefusesResetWithoutChanges(t *testing.T) {
	root := t.TempDir()
	if r, err := publishFixture(root, 0, "", "worker-owner-first", "build", launchTestSettings("first")); err != nil || r != LaunchPublished {
		t.Fatalf("publish: %s %v", r, err)
	}
	before, err := ReadLaunchRecord(root)
	if err != nil {
		t.Fatal(err)
	}
	marker := []byte("interrupted reset")
	if err := os.WriteFile(filepath.Join(root, resetRecordFile), marker, 0600); err != nil {
		t.Fatal(err)
	}
	owner, err := WorkerRootOwnerAcquire(root)
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Release()
	r, err := owner.AcceptLaunch(before.Revision, before.OperationID, before.BuildID, before.BootInputs)
	if err != nil || r != LaunchUnexpectedRevision {
		t.Fatalf("accept: %s %v", r, err)
	}
	after, err := ReadLaunchRecord(root)
	if err != nil || after != before {
		t.Fatalf("record changed: %+v %v", after, err)
	}
	got, err := os.ReadFile(filepath.Join(root, resetRecordFile))
	if err != nil || !bytes.Equal(got, marker) {
		t.Fatalf("marker changed: %q %v", got, err)
	}
}

func TestControlOperationsSettleInterruptedCutover(t *testing.T) {
	for _, op := range []string{"revoke", "publish", "finish", "reset"} {
		t.Run(op, func(t *testing.T) {
			root := t.TempDir()
			legacy := filepath.Join(root, "launch.json")
			if err := os.WriteFile(legacy, launchTestSettings("legacy"), 0600); err != nil {
				t.Fatal(err)
			}
			owner, err := WorkerRootOwnerAcquire(root)
			if err != nil {
				t.Fatal(err)
			}
			if err := owner.writeLaunchRecord(LaunchRecord{State: LaunchCutover}); err != nil {
				t.Fatal(err)
			}
			owner.Release()
			before, err := ReadLaunchRecord(root)
			if err != nil {
				t.Fatal(err)
			}
			var r LaunchResult
			switch op {
			case "revoke":
				r, err = RevokeLaunch(root, before.Revision, before.State, before.OperationID)
			case "publish":
				r, err = publishFixture(root, before.Revision, before.State, "worker-owner-first", "build", launchTestSettings("new"))
			case "finish":
				r, err = FinishCutover(root)
			case "reset":
				r, err = ResetRoot(root, RootReset{Mode: "fresh", ExpectedRevision: before.Revision, ExpectedState: before.State})
			}
			want := LaunchDidRevoke
			if op == "publish" || op == "finish" {
				want = LaunchPublished
			}
			if err != nil || r != want {
				t.Fatalf("%s: %s %v", op, r, err)
			}
			if _, err := os.Stat(legacy); !os.IsNotExist(err) {
				t.Fatalf("legacy remains: %v", err)
			}
			if _, err := os.Stat(filepath.Join(root, core.FencedWorkerSettingsFile)); err != nil {
				t.Fatalf("settings: %v", err)
			}
		})
	}
}
