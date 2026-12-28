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
			var cancel atomic.Bool
			done := make(chan error, 1)
			go func() {
				_, err := preflightNewRequest(config, client.NewSessionPreflightRequest{TargetID: "podman", ProjectDirectory: &project}, core.NewCancellableProcessExecutor(&cancel))
				done <- err
				close(done)
			}()
			defer func() {
				if err := os.WriteFile(filepath.Join(root, "release"), nil, 0600); err != nil {
					t.Error(err)
				}
				if err := <-done; err != nil {
					t.Logf("preflight returned during cleanup: %v", err)
				}
			}()
			timeout := time.After(15 * time.Second)
			for {
				if _, err := os.Stat(filepath.Join(root, "entered")); err == nil {
					break
				}
				select {
				case err := <-done:
					t.Fatalf("preflight ended before blocked Git: %v", err)
				case <-timeout:
					t.Fatal("Git never entered")
				case <-time.After(10 * time.Millisecond):
				}
			}
			cancel.Store(true)
			select {
			case err := <-done:
				if !errors.Is(err, core.ErrOperationCancelled) {
					t.Fatalf("expected cancellation, got %v", err)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("preflight still blocked in Git after cancellation")
			}
		})
	}
}
