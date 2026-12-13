package controller

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

// Exercise the restore reset with a real current worker, including a root
// whose installed worker is absent. The worker path is supplied by the test
// runner because ordinary test executables are not runnable workers.
func TestRestoreResetCutsOverLegacyAndMissingWorker(t *testing.T) {
	binary := os.Getenv("MJ_FENCE_CURRENT_WORKER")
	if binary == "" {
		t.Skip("set MJ_FENCE_CURRENT_WORKER to a current stamped worker")
	}
	t.Setenv("MJ_WORKER_BINARY", binary)
	const session = "018f9dd2-a3b4-7c8d-9000-123456789abc"
	for _, fenced := range []bool{false, true} {
		t.Run(map[bool]string{false: "legacy", true: "fenced-missing-worker"}[fenced], func(t *testing.T) {
			dir := t.TempDir()
			root := filepath.Join(dir, session)
			if err := os.MkdirAll(root, 0700); err != nil {
				t.Fatal(err)
			}
			review := filepath.Join(root, core.ReviewUntrackedFile)
			if err := os.WriteFile(review, []byte("original review record"), 0600); err != nil {
				t.Fatal(err)
			}
			locator := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: root}
			if fenced {
				if err := os.WriteFile(filepath.Join(root, core.WorkerLaunchStateFile), []byte(`{"revision":1,"state":"cutover"}`), 0600); err != nil {
					t.Fatal(err)
				}
			} else {
				marker, _ := json.Marshal(core.PendingInPlaceReload{CandidateID: "candidate", OperationID: "reload"})
				candidate := filepath.Join(root, core.ReloadCandidatesDir, "candidate")
				if err := os.MkdirAll(candidate, 0700); err != nil {
					t.Fatal(err)
				}
				for p, b := range map[string][]byte{filepath.Join(root, "launch.json"): []byte(`{}`), filepath.Join(root, core.PendingReloadFile): marker, filepath.Join(candidate, "launch.json"): []byte(`{}`)} {
					if err := os.WriteFile(p, b, 0600); err != nil {
						t.Fatal(err)
					}
				}
			}
			install, err := workerstaging.WorkerInstallForTarget(locator, core.ProcessExecutor{})
			if err != nil {
				t.Fatal(err)
			}
			if err := workerstaging.InstallWorkerBinary(core.ProcessExecutor{}, locator, session, install, "hel"); err != nil {
				t.Fatal(err)
			}
			if err := resetWorkerRoot(locator, session, root, workerRootResetFreshTarget{}, core.ProcessExecutor{}); err != nil {
				t.Fatal(err)
			}
			if body, err := os.ReadFile(review); err != nil || string(body) != "original review record" {
				t.Fatalf("review record: %q %v", body, err)
			}
			if !fenced {
				for _, p := range []string{filepath.Join(root, "launch.json"), filepath.Join(root, core.PendingReloadFile), filepath.Join(root, core.ReloadCandidatesDir, "candidate")} {
					if _, err := os.Stat(p); !os.IsNotExist(err) {
						t.Fatalf("legacy input remains %s: %v", p, err)
					}
				}
				for _, p := range []string{filepath.Join(root, core.FencedPendingReloadFile), filepath.Join(root, core.FencedReloadCandidatesDir, "candidate", core.FencedWorkerSettingsFile)} {
					if _, err := os.Stat(p); err != nil {
						t.Fatalf("missing converted input %s: %v", p, err)
					}
				}
			}
			profile := filepath.Join(dir, "previous-profile")
			if err := os.MkdirAll(profile, 0700); err != nil {
				t.Fatal(err)
			}
			if err := resetWorkerRoot(locator, session, root, workerRootResetInPlace{previousProfileRoot: profile}, core.ProcessExecutor{}); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(profile); !os.IsNotExist(err) {
				t.Fatalf("previous profile survives: %v", err)
			}
			if body, err := os.ReadFile(review); err != nil || string(body) != "original review record" {
				t.Fatalf("review record after replacement: %q %v", body, err)
			}
			record, err := worker.ReadLaunchRecord(root)
			if err != nil || record.State != worker.LaunchCutover {
				t.Fatalf("record: %+v %v", record, err)
			}

		})
	}
}
