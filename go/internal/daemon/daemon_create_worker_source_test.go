package daemon

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/mjimport"
	"github.com/BrokkAi/mjolnir/go/internal/store"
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

func TestPendingAliasLaunchWorkerSource(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	build := fmt.Sprintf("%s+%040x", core.PackageVersion, 0)
	core.Install(core.BuildIdentity{BuildID: build, WorkerBuildID: build, ReleaseImageCarriesWorker: true})
	t.Setenv("MJ_WORKER_BINARY", filepath.Join(t.TempDir(), "missing-worker"))
	t.Setenv("GIT_ALLOW_PROTOCOL", "file")
	const platform = "linux/amd64"
	project, _, _ := restoreFixture(t, func(config *core.Config, remote string) {
		config.Targets["podman"] = core.TargetTemplateLocalPodman{ContainerTemplate: core.ContainerTemplate{Image: core.ReleaseContainerImage, Platform: ptrTo(platform)}}
		for _, id := range []string{"a-selected", "b-pending", "canonical"} {
			config.Bundles[id] = core.ProjectBundle{PrimaryRepo: "app", Repositories: []core.ProjectRepository{{ID: "app", Github: ptrTo(remote), Destination: "p1"}}}
		}
		config.Images.Bundles = map[string]map[string]string{"canonical": {"linux/arm64": "example/arm"}, "b-pending": {platform: "example/custom"}}
	})
	cacheRestoreOrigin(project)
	load := func() core.Config {
		config, err := core.ConfigLoad()
		if err != nil {
			t.Fatal(err)
		}
		return config
	}
	config := load()
	sources := []string{project}
	initial, err := controller.PrepareLaunchProject(config, sources, false)
	if err != nil {
		t.Fatal(err)
	}
	if initial.BundleID != "a-selected" {
		t.Fatalf("selected %q", initial.BundleID)
	}
	for _, id := range []string{"canonical", "b-pending"} {
		configured := config.Bundles[id]
		snapshot, err := mjimport.Snapshot(&configured, core.ProcessExecutor{}, false)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.StoreCatalogProject(id, &snapshot, true); err != nil {
			t.Fatal(err)
		}
	}
	executor := core.NewCancellableProcessExecutor(new(atomic.Bool))
	target, err := controller.SessionTarget(&config, "b-pending", "podman", executor)
	if err != nil {
		t.Fatal(err)
	}
	problem, found := workerstaging.WorkerSourceProblem(target, executor)
	if !found {
		t.Fatal("expected custom image to require a worker")
	}
	if _, err := prepareLaunchProject(config, "podman", sources, false, executor); err == nil || !strings.Contains(err.Error(), problem) {
		t.Errorf("directory launch: want %q, got %v", problem, err)
	}
	if got, err := configuredWorkerSource("podman", "canonical", true); err != nil || got == nil || *got != problem {
		t.Errorf("saved bundle: want %q, got %v (%v)", problem, got, err)
	}
	if got, err := configuredWorkerSource("podman", "canonical", false); err != nil || got != nil {
		t.Errorf("move or resume should still use its configured release image: %v (%v)", got, err)
	}
	t.Setenv("MJ_WORKER_BINARY", core.TestWorkerExecutable())
	p, err := prepareLaunchProject(config, "podman", sources, false, executor)
	if err != nil {
		t.Fatal(err)
	}
	want := load()
	if !reflect.DeepEqual(config.Images.Bundles, want.Images.Bundles) {
		t.Errorf("worker check changed original images: %v", config.Images.Bundles)
	}
	delete(want.Bundles, "a-selected")
	want.Bundles["canonical"].Repositories[0] = initial.Project.Bundle.Repositories[0]
	check := func(got core.Config) {
		t.Helper()
		if !reflect.DeepEqual(got.Bundles, want.Bundles) || !reflect.DeepEqual(got.Images.Bundles, want.Images.Bundles) {
			t.Errorf("unexpected consolidation: bundles %v images %v", got.Bundles, got.Images.Bundles)
		}
	}
	check(p.Config)
	if changed, err := p.Apply(&config); err != nil || !changed {
		t.Fatalf("apply: changed=%v err=%v", changed, err)
	}
	check(config)
}
