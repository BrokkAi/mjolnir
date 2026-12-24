package daemon

import (
	"context"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/history"
	"github.com/BrokkAi/mjolnir/go/internal/profilecatalog"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// The session a restore asks for is one admission registers: on a container it
// has the size and directories chosen for it, or the project's own size when
// none was chosen, and on a bare target it works in the archive's directory.
func TestRestoredArchiveIsRegisteredOnContainerAndBareTargets(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	project, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const remote = "https://github.com/example/p1.git"
	for _, arguments := range [][]string{{"init", "--quiet"}, {"remote", "add", "origin", remote}} {
		command := exec.Command("git", arguments...)
		command.Dir = project
		if output, err := core.RunWithInput(command, nil); err != nil || !output.Status.Success() {
			t.Fatalf("git %q: %v %s", arguments, err, output.Stderr)
		}
	}
	config := core.DefaultConfig()
	config.Profiles["codex"] = core.NewHarnessProfile(core.HarnessKindCodex, core.CurrentDataLayout().Root()+"/unused-restore-profile")
	config.Targets["podman"] = core.TargetTemplateLocalPodman{ContainerTemplate: core.ContainerTemplate{Image: "unused-test-image"}}
	config.Targets["bare"] = core.TargetTemplateLocalBare{}
	config.Bundles["sized"] = core.ProjectBundle{
		PrimaryRepo:  "app",
		Repositories: []core.ProjectRepository{{ID: "app", Github: ptrTo(remote), Destination: "p1"}},
		CPUs:         ptrTo("20"),
		Memory:       ptrTo("64g"),
	}
	if err := config.Save(); err != nil {
		t.Fatal(err)
	}
	workspace, err := store.CreateWorkspace("restores")
	if err != nil {
		t.Fatal(err)
	}
	state := testRuntimeStateFollowingStore(t)
	state.profileCatalog.Set(profilecatalog.NewProfileCatalog(t.Context()))
	cache := []core.AdditionalMount{{Source: t.TempDir(), Destination: "/mnt/cache", Access: core.MountAccessRo}}

	for _, restore := range []struct {
		name, target string
		size         core.SessionResourceAllocation
		mounts       []core.AdditionalMount
		wantSize     core.SessionResourceAllocation
		directory    *string
	}{
		{name: "typed size and a directory", target: "podman", size: container(4, 8<<30), mounts: cache, wantSize: container(4, 8<<30)},
		{name: "untouched size", target: "podman", wantSize: container(20, 64<<30)},
		{name: "bare", target: "bare", directory: &project},
	} {
		request, err := wikiRestoreCreateRequest(t.Context(), client.WikiRestoreRequest{
			WorkspaceID:        workspace.ID,
			ProfileID:          "codex",
			TargetTemplateID:   restore.target,
			AdditionalMounts:   restore.mounts,
			ResourceAllocation: restore.size,
		}, &history.ArchivedSession{Title: "Pomegranate work", ProjectDirectory: &project})
		if err != nil {
			t.Fatalf("%s: %v", restore.name, err)
		}
		// The held publication keeps the launch from provisioning.
		publisher, publication := async.NewOneshot[async.Result[struct{}]]()
		control := NewLifecycleControl()
		registered, _, _, err := state.startCreateSessionInner(t.Context(), request, control, publication, createDefaultsHarness, false, nil, core.ContainerSizeOverride{})
		if err != nil {
			publisher.Drop()
			t.Fatalf("%s: %v", restore.name, err)
		}
		control.RequestCancel("the registration is recorded")
		publisher.Drop()
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		state.waitCreateOutcome(ctx, registered.Session.ID)
		cancel()
		session := registered.Session
		if restore.target == "podman" && session.BundleID != "sized" || session.ResourceAllocation != restore.wantSize ||
			!slices.Equal(session.AdditionalMounts, restore.mounts) {
			t.Fatalf("%s: registered %q with size %#v and directories %+v", restore.name, session.BundleID, session.ResourceAllocation, session.AdditionalMounts)
		}
		if got := session.ProjectDirectory; (got == nil) != (restore.directory == nil) || got != nil && *got != *restore.directory {
			t.Fatalf("%s: registered directory %v, want %v", restore.name, got, restore.directory)
		}
	}
}
