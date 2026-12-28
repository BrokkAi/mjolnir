package daemon

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

// Isolated tests on Windows don't have the Unix worker dispatcher.
func supplyLaunchWorker(t *testing.T) {
	t.Helper()
	if os.Getenv("MJ_WORKER_BINARY") == "" {
		t.Setenv("MJ_WORKER_BINARY", core.TestWorkerExecutable())
	}
}

func TestDirectoryLaunchWorkerSource(t *testing.T) {
	const custom = "example/custom:latest"
	for _, tc := range []struct {
		name, targetImage, projectImage string
		wantProblem                     bool
	}{
		{"custom-project", core.ReleaseContainerImage, custom, true},
		{"release-project", custom, core.ReleaseContainerImage, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if !inIsolatedParkedTest(t) {
				return
			}
			build := fmt.Sprintf("%s+%040x", core.PackageVersion, 0)
			core.Install(core.BuildIdentity{BuildID: build, WorkerBuildID: build, ReleaseImageCarriesWorker: true})
			t.Setenv("MJ_WORKER_BINARY", filepath.Join(t.TempDir(), "missing-worker"))
			t.Setenv("GIT_ALLOW_PROTOCOL", "file")
			const platform = "linux/amd64"
			project, workspace, state := restoreFixture(t, func(config *core.Config, remote string) {
				config.Targets["podman"] = core.TargetTemplateLocalPodman{ContainerTemplate: core.ContainerTemplate{Image: tc.targetImage, Platform: ptrTo(platform)}}
				config.Bundles["app"] = core.ProjectBundle{PrimaryRepo: "app", Repositories: []core.ProjectRepository{{ID: "app", Github: ptrTo(remote), Destination: "p1"}}}
				config.Images.Bundles = map[string]map[string]string{"app": {platform: tc.projectImage}}
			})
			cacheRestoreOrigin(project)
			before := restoreConfigContents(t)
			config, err := core.ConfigLoad()
			if err != nil {
				t.Fatal(err)
			}
			target, err := controller.SessionTarget(&config, "app", "podman", core.ProcessExecutor{})
			if err != nil {
				t.Fatal(err)
			}
			problem, found := workerstaging.WorkerSourceProblem(target, core.ProcessExecutor{})
			if found != tc.wantProblem {
				t.Fatalf("unexpected worker availability for %s: %q", tc.projectImage, problem)
			}
			registered, err := admitRestore(t, state, client.CreateSessionRequest{
				WorkspaceID: workspace, ProfileID: "codex", TargetTemplateID: "podman", Title: "directory",
				ProjectDirectory: &project, DirectoryLaunch: true,
			})
			if tc.wantProblem {
				if err == nil || !strings.Contains(err.Error(), problem) {
					t.Errorf("want worker refusal containing %q, got %v", problem, err)
				}
				assertNoRestoreRegistration(t, before)
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if registered.Session.BundleID != "app" {
				t.Fatalf("registered bundle %q, want app", registered.Session.BundleID)
			}
		})
	}
}
