//go:build unix

package daemon

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/profilecatalog"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// Hard-won: #3380: a failed controller reload hid a registered session from its creator.
func TestCreateSucceedsWhenTheReloadAfterRegistrationFails(t *testing.T) {
	if !isolatedTestStore(t, "mj_daemon::daemon::create::reload_after_registration") {
		return
	}
	project := t.TempDir()
	config := core.DefaultConfig()
	config.Profiles["codex"] = core.NewHarnessProfile(core.HarnessKindCodex, filepath.Join(core.CurrentDataLayout().Root(), "unused-profile-home"))
	config.Targets["localhost"] = core.TargetTemplateLocalBare{}
	if err := config.Save(); err != nil {
		t.Fatal(err)
	}
	workspace, err := store.CreateWorkspace("reload after registration")
	if err != nil {
		t.Fatal(err)
	}
	state := testRuntimeStateLoadingTheStore(t)
	if !state.profileCatalog.Set(profilecatalog.NewProfileCatalog(t.Context())) {
		t.Fatal("catalog already set")
	}
	// Registration and the create lifecycle load the controller directly, so
	// only the runtime's reload reaches this loader.
	state.controllerLoader = failingControllerLoader

	// Hold publication until the loader is healthy again so the lifecycle
	// can run its own reload during cleanup.
	publisher, publication := async.NewOneshot[async.Result[struct{}]]()
	control := NewLifecycleControl()
	defer func() {
		failControllerReload.Store(false)
		control.RequestCancel("the registration is recorded")
		publisher.Drop()
		ctx, cancel := context.WithTimeout(t.Context(), daemonTestWait)
		defer cancel()
		if err := state.cancelAndWaitLifecycles(ctx); err != nil {
			t.Error(err)
		}
	}()
	failControllerReload.Store(true)
	managed := false
	registered, _, _, err := state.StartCreateSessionControlled(t.Context(), client.CreateSessionRequest{
		WorkspaceID: workspace.ID, ProfileID: "codex", BundleID: core.RawProjectContextID(project), ProjectDirectory: &project,
		TargetTemplateID: "localhost", CreateManagedWorktree: &managed, Title: "reload after registration",
		Subagents: &core.SubagentPolicy{Mode: core.SubagentPolicyNone},
	}, control, publication, nil, false, core.ContainerSizeOverride{}, false)
	if err != nil {
		t.Fatalf("create after a failed reload = %v, want the registered session", err)
	}
	if stored, err := store.LoadSessionRecord(registered.Session.ID); err != nil || stored == nil {
		t.Fatalf("the registered session %q is not stored: %v", registered.Session.ID, err)
	}
}
