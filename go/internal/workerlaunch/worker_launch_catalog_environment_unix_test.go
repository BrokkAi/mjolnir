//go:build unix

package workerlaunch

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

// #2751. A launch's catalog is remembered for the container it ran in, under
// the environment the admission bound the worker to. A borrowing child's
// environment is its owner's, so retiring that environment forgets what the
// child's launch stored.
func TestACodexCatalogStoredByABorrowedChildLaunchIsEvictedWithTheOwnersEnvironment(t *testing.T) {
	const marker = "MJ_TEST_CODEX_CATALOG_ENVIRONMENT_EVICTION"
	if os.Getenv(marker) == "" {
		targets.NewIsolatedTest(targets.TestName("mj_worker_launch::worker_launch::tests", t.Name())).
			Env(marker, "1").IsolatedStore(t.TempDir()).Run(t)
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	for _, name := range core.GithubAuthenticationEnvironment {
		t.Setenv(name, "")
	}
	parentID, childID := "11111111111111111111111111111111", "22222222222222222222222222222222"
	const providerKey, baseURL = "synthetic-provider-key", "https://provider.invalid/v1"
	config := core.DefaultConfig().WithLocalTargets()
	profile := core.NewHarnessProfile(core.HarnessKindCodex, t.TempDir())
	workerLaunchWriteFile(t, filepath.Join(profile.Home, "config.toml"), fmt.Sprintf(`model = "target-only-model"
model_provider = "proxy"
[model_providers.proxy]
name = "Proxy"
base_url = "%s"
env_key = "PROXY_API_KEY"
wire_api = "responses"
`, baseURL))
	profile.Environment = core.EnvironmentFromMap(map[string]string{"PROXY_API_KEY": providerKey})
	config.Profiles["codex"] = profile

	containerID := strings.Repeat("c", 64)
	project := t.TempDir()
	parent := store.CheckpointTestSession(parentID)
	parent.LastProfile, parent.HarnessKind = "codex", core.HarnessKindCodex
	parent.NativeSessionID, parent.NoProjectMemory, parent.ProjectDirectory = nil, true, &project
	parentWorkspace := workerLaunchValue[string](t)(core.NewContainerWorkspace(parentID))
	parent.ContainerWorkspace, parent.TargetTemplateID = &parentWorkspace, "docker"
	parent.Target = core.TargetLocatorLocalDocker{ContainerID: containerID}
	workerLaunchMust(t, store.SaveSession(&parent))
	child := store.CheckpointTestSession(childID)
	child.LastProfile, child.HarnessKind = "codex", core.HarnessKindCodex
	child.NativeSessionID, child.NoProjectMemory = nil, true
	child.TargetTemplateID = "docker"
	childTarget := core.TargetLocatorLocalDocker{ContainerID: containerID, BorrowedFrom: &parentID}
	child.Target = childTarget
	relation := core.SubagentRecord{ChildSessionID: childID, ParentSessionID: parentID, TaskName: "test", ProfileID: "codex", RequestKey: "catalog", CreatedAt: child.CreatedAt, Kind: core.SubagentKindWorker, InitialPrompt: "test"}
	workerLaunchMust(t, store.RegisterSubagentWithStartup(&child, &relation, nil, nil, nil, false))

	parentEnvironment, err := store.SessionEnvironment(parentID)
	workerLaunchMust(t, err)
	admitted, err := store.AdmitEnvironmentWorkerID(childID, childTarget)
	workerLaunchMust(t, err)
	if parentEnvironment == nil || admitted != parentEnvironment.ID {
		t.Fatalf("the borrower was admitted to environment %q, want its owner's %+v", admitted, parentEnvironment)
	}

	state := workerLaunchValue[core.StateState](t)(store.LoadState())
	backend := workerLaunchValue[core.TargetsTargetLocator](t)(targets.BackendLocator(childTarget, state.Sessions.GetShared(childID), &config))
	root := workerLaunchValue[string](t)(core.WorkerRoot(&backend, childID))
	cache := workerstaging.CatalogCacheFor(&backend)
	key := workerstaging.CatalogCacheKey(baseURL, providerKey, nil)
	if _, ok := cache.Load("codex", key); ok {
		t.Fatal("the catalog was cached before the launch")
	}
	host := &windowsLaunchHost{reply: func(cmd *core.CommandSpec) (core.CommandOutput, bool) {
		line := strings.Join(cmd.Args, " ")
		if cmd.Purpose == "inspect session container storage" {
			return core.CommandOutput{Stdout: []byte("[]")}, true
		}
		if cmd.Purpose == "inspect worker launch state" {
			return core.CommandOutput{Status: 1, Stdout: []byte("absent\n")}, true
		}
		if !strings.Contains(line, "fetch-codex-catalog") {
			return core.CommandOutput{}, false
		}
		return core.CommandOutput{Stdout: []byte(`{"models":[{"slug":"target-only-model"}]}`)}, true
	}}
	err = store.WorkerTestScope(t.Context(), childID, func(ctx context.Context) error {
		_, _, err := StageWorkerFilesFor(ctx, &config, &state, childID, &backend, root, host, workerstaging.WorkerFilePreparation{Kind: workerstaging.WorkerFilePreparationRefreshProfile, BinaryInstalled: true, CacheInstalled: true}, workerstaging.LaunchHistoryStored{}, nil)
		return err
	})
	workerLaunchMust(t, err)
	if _, ok := cache.Load("codex", key); !ok {
		t.Fatal("the launch did not remember the catalog it fetched")
	}
	workerstaging.ForgetCatalogCacheForEnvironment(admitted)
	if _, ok := cache.Load("codex", key); ok {
		t.Fatal("retiring the owner's environment kept the catalog its borrower's launch stored")
	}
}
