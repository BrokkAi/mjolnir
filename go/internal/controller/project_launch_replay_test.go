package controller

import (
	"context"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func TestStandaloneOrchestratorReplayUsesAliasImage(t *testing.T) {
	if !subagentsInChild(t, "MJ_TEST_ORCHESTRATOR_ALIAS_REPLAY", nil) {
		return
	}
	installIsolatedWriter(t)
	dir := t.TempDir()
	config := registrationConfig()
	config.Profiles["codex"] = loggedInCodexProfile(t, dir)
	delete(config.Bundles, "project")
	sources := []string{"https://github.com/org/repo.git"}
	initial, err := PrepareLaunchProject(config, sources, true)
	requireNoError(t, err)
	const canonical = "original"
	const platform = "linux/amd64"
	const image = "example/alias"
	_, err = store.StoreCatalogProject(canonical, &initial.Project, true)
	requireNoError(t, err)
	original := initial.Config
	original.Images.Bundles = map[string]map[string]string{initial.BundleID: {platform: image}}
	requireNoError(t, original.SaveTo(core.ConfigPath()))
	launch, err := PrepareLaunchProject(original, sources, true)
	requireNoError(t, err)
	if launch.BundleID != canonical || launch.Config.Images.Bundles[canonical][platform] != image {
		t.Fatal("expected alias image at admission")
	}
	parent := store.CheckpointTestSession("parent")
	parent.BundleID = "parent-project"
	parent.State = core.SessionStateRunning
	parent.TargetTemplateID = "podman"
	parent.Target = core.TargetLocatorLocalPodman{ContainerID: "parent-container"}
	parent.Subagents = &core.SubagentPolicy{Mode: core.SubagentPolicyMjolnir, Orchestrators: true}
	parent.ProjectDirectory = &dir
	requireNoError(t, store.SaveSession(&parent))
	state, err := store.LoadState()
	requireNoError(t, err)
	c := &Controller{Config: launch.Config, State: state}
	request := sessiontypes.RegisterSubagentRequest{
		ParentSessionID: parent.ID, TaskName: "launch", ProfileID: "codex", WorkingDirectory: dir,
		InitialPrompt: "do work", RequestKey: "req-launch", Kind: core.SubagentKindWorker, Orchestrator: true, Category: "orchestrator",
	}
	first, err := c.RegisterOrchestratorWithManager(request, OrchestratorPlacement{TargetID: "podman", BundleID: canonical, Project: &launch.Project, LaunchProject: launch}, nil)
	requireNoError(t, err)
	pending, err := store.PendingProjectAliases()
	requireNoError(t, err)
	if len(pending) != 0 || first.ProjectNoticeWords != nil {
		t.Fatal("successful settings publication did not complete the alias")
	}
	// Restore the crash boundary after committing the child but before consolidating settings.
	requireNoError(t, original.SaveTo(core.ConfigPath()))
	_, err = store.StoreCatalogProject(initial.BundleID, &initial.Project, true)
	requireNoError(t, err)
	pending, err = store.PendingProjectAliases()
	requireNoError(t, err)
	if len(pending) != 1 || pending[0].BundleID != initial.BundleID || pending[0].CanonicalID != canonical {
		t.Fatal("expected a pending alias for the committed project")
	}
	fresh, err := core.ConfigLoad()
	requireNoError(t, err)
	state, err = store.LoadState()
	requireNoError(t, err)
	if fresh.Images.Bundles[initial.BundleID][platform] != image || fresh.Images.Bundles[canonical][platform] != "" {
		t.Fatal("expected only the alias to have an image after restart")
	}
	restarted := &Controller{Config: fresh, State: state}
	replay, err := restarted.RegisterOrchestratorWithManager(request, OrchestratorPlacement{}, nil)
	requireNoError(t, err)
	id := replay.Relation.ChildSessionID
	if !first.Created || replay.Created || id != first.Relation.ChildSessionID || !ownsEnvironmentKnown(&state, id) {
		t.Fatal("expected replay of the standalone child")
	}
	err = store.WorkerTestScopeAsync(t.Context(), id, func(ctx context.Context) error {
		return restarted.RunCreate(ctx, id, cancelledLaunch(), false, false, func() error { return nil }, func() bool { return true })
	})
	if err == nil {
		t.Fatal("cancelled launch succeeded")
	}
	if got := restarted.Config.Images.Bundles[canonical][platform]; got != image {
		t.Fatalf("replayed orchestrator image = %q, want %q (launch stopped: %v)", got, image, err)
	}
	if _, present := fresh.Bundles[canonical]; present || fresh.Images.Bundles[initial.BundleID][platform] != image {
		t.Fatal("replay mutated the shared settings snapshot")
	}
}
