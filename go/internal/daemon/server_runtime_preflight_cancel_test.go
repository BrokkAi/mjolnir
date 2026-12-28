package daemon

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// Run as git so the test can stall one checkout on every platform.
func init() {
	root := os.Getenv("MJ_TEST_PREFLIGHT_GATE")
	if root == "" {
		return
	}
	if len(os.Args) > 2 && os.Args[1] == "-C" && os.Args[2] == root {
		if err := os.WriteFile(filepath.Join(root, "entered"), nil, 0600); err != nil {
			panic(err)
		}
		for deadline := time.Now().Add(time.Minute); time.Now().Before(deadline); {
			if _, err := os.Stat(filepath.Join(root, "release")); err == nil {
				os.Exit(1)
			}
			time.Sleep(10 * time.Millisecond)
		}
		os.Exit(1)
	}
	cmd := exec.Command(os.Getenv("MJ_TEST_PREFLIGHT_GIT"), os.Args[1:]...)
	status, err := core.RunInherited(cmd)
	if err != nil {
		panic(err)
	}
	os.Exit(status.ExitCode())
}

func TestCancelNewPreflightGit(t *testing.T) {
	for _, phase := range []string{"requested", "configured"} {
		t.Run(phase, func(t *testing.T) {
			config := core.DefaultConfig()
			config.Profiles["codex"] = core.NewHarnessProfile(core.HarnessKindCodex, t.TempDir())
			config.Targets["podman"] = core.TargetTemplateLocalPodman{}
			root, err := core.Canonicalize(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			project := root
			if phase == "configured" {
				project = t.TempDir()
				store.TestGit(project, []string{"init", "--quiet"})
				config.ReplaceBundle("saved", core.ProjectBundle{PrimaryRepo: "saved", Repositories: []core.ProjectRepository{{ID: "saved", Local: &root}}})
			}
			var cancel atomic.Bool
			err = interruptBlockedGit(t, root, func() error {
				_, err := preflightNewRequest(config, client.NewSessionPreflightRequest{TargetID: "podman", ProjectDirectory: &project}, core.NewCancellableProcessExecutor(&cancel))
				return err
			}, func() { cancel.Store(true) })
			if !errors.Is(err, core.ErrOperationCancelled) {
				t.Fatalf("expected cancellation, got %v", err)
			}
		})
	}
}

func interruptBlockedGit(t *testing.T, root string, run func() error, interrupt func()) error {
	t.Helper()
	originalPath := os.Getenv("PATH")
	defer t.Setenv("PATH", originalPath)
	defer t.Setenv("MJ_TEST_PREFLIGHT_GATE", "")
	bin := t.TempDir()
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if err := copyExecutable(exe, filepath.Join(bin, filepath.Base(git))); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("MJ_TEST_PREFLIGHT_GATE", root)
	t.Setenv("MJ_TEST_PREFLIGHT_GIT", git)
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	done := make(chan error, 1)
	go func() { done <- run(); close(done) }()
	defer func() {
		if !t.Failed() {
			return
		}
		if err := os.WriteFile(filepath.Join(root, "release"), nil, 0600); err != nil {
			t.Error(err)
		}
		if err := <-done; err != nil {
			t.Logf("operation returned during cleanup: %v", err)
		}
	}()
	timeout := time.After(15 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(root, "entered")); err == nil {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("operation ended before blocked Git: %v", err)
		case <-timeout:
			t.Fatal("Git never entered")
		case <-time.After(10 * time.Millisecond):
		}
	}
	interrupt()
	select {
	case err := <-done:
		return err
	case <-time.After(3 * time.Second):
		t.Fatal("operation still blocked in Git after cancellation")
		return nil
	}
}

func drainDuringGit(t *testing.T, root string, run func() error) error {
	t.Helper()
	gate := core.UpgradeGate()
	defer gate.ExpireDrainForTest()
	return interruptBlockedGit(t, root, run, func() {
		if labels := gate.ActiveLabels(); len(labels) != 0 {
			t.Errorf("Git discovery holds upgrade admission: %v", labels)
		}
		gate.BeginDraining()
	})
}

func TestDirectoryLaunchHandoffInterruptsGit(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	project, workspace, state := restoreFixture(t, func(*core.Config, string) {})
	before := restoreConfigContents(t)
	err := drainDuringGit(t, project, func() error {
		_, err := admitRestore(t, state, client.CreateSessionRequest{
			WorkspaceID: workspace, ProfileID: "codex", TargetTemplateID: "podman",
			Title: "directory", ProjectDirectory: &project, DirectoryLaunch: true,
		})
		return err
	})
	if !isUpgradeHandoffRefusal(err) {
		t.Fatalf("expected handoff refusal, got %v", err)
	}
	assertNoRestoreRegistration(t, before)
}
