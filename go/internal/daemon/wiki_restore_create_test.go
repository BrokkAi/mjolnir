package daemon

import (
	"context"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/history"
	"github.com/BrokkAi/mjolnir/go/internal/profilecatalog"
	"github.com/BrokkAi/mjolnir/go/internal/server"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// restoreFixture is an isolated store and runtime with a workspace, a codex
// profile, a podman target and a Git project with a network remote, for a
// restore of an archive from that project. configure adds to the config
// before it is saved.
func restoreFixture(t *testing.T, configure func(config *core.Config, remote string)) (string, string, *RuntimeState) {
	t.Helper()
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
	configure(&config, remote)
	if err := config.Save(); err != nil {
		t.Fatal(err)
	}
	workspace, err := store.CreateWorkspace("restores")
	if err != nil {
		t.Fatal(err)
	}
	state := testRuntimeStateFollowingStore(t)
	state.profileCatalog.Set(profilecatalog.NewProfileCatalog(t.Context()))
	return project, workspace.ID, state
}

// The session a restore asks for is one admission registers: on a container it
// has the size and directories chosen for it, or the project's own size when
// none was chosen, and on a bare target it works in the archive's directory.
func TestRestoredArchiveIsRegisteredOnContainerAndBareTargets(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	project, workspaceID, state := restoreFixture(t, func(config *core.Config, remote string) {
		config.Targets["bare"] = core.TargetTemplateLocalBare{}
		config.Bundles["sized"] = core.ProjectBundle{
			PrimaryRepo:  "app",
			Repositories: []core.ProjectRepository{{ID: "app", Github: ptrTo(remote), Destination: "p1"}},
			CPUs:         ptrTo("20"),
			Memory:       ptrTo("64g"),
		}
	})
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
		request, err := state.wikiRestoreCreateRequest(t.Context(), client.WikiRestoreRequest{
			WorkspaceID:        workspaceID,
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
		registered, _, _, err := state.startCreateSessionInner(t.Context(), request, control, publication, createDefaultsHarness, false, nil, core.ContainerSizeOverride{}, false)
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

// A waiting handoff refuses a restore before registration. The client's replay
// finds the same bundle and registers just one session.
func TestRestoreRefusedByAWaitingHandoffRegistersNothingAndItsReplayRegistersOne(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	project, workspaceID, state := restoreFixture(t, func(*core.Config, string) {})

	prepare := func() (client.CreateSessionRequest, int) {
		t.Helper()
		request, err := state.wikiRestoreCreateRequest(t.Context(), client.WikiRestoreRequest{
			WorkspaceID: workspaceID, ProfileID: "codex", TargetTemplateID: "podman",
		}, &history.ArchivedSession{Title: "Pomegranate work", ProjectDirectory: &project})
		if err != nil {
			t.Fatal(err)
		}
		saved, err := core.ConfigLoad()
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := saved.Bundles[request.BundleID]; !ok {
			t.Fatalf("missing saved bundle %q", request.BundleID)
		}
		return request, len(saved.Bundles)
	}
	sessions := func() core.SnapshotMap[string, core.SessionRecord] {
		t.Helper()
		committed, err := store.WriterCommittedState()
		if err != nil {
			t.Fatal(err)
		}
		return committed.State.Sessions
	}

	first, count := prepare()
	gate := core.UpgradeGate()
	gate.BeginDraining()
	t.Cleanup(gate.ExpireDrainForTest)
	publisher, publication := async.NewOneshot[async.Result[struct{}]]()
	_, _, _, err := state.startCreateSessionInner(t.Context(), first, NewLifecycleControl(), publication, createDefaultsHarness, false, nil, core.ContainerSizeOverride{}, false)
	publisher.Drop()
	refusal, ok := core.RefusalOf(err)
	if code, _ := refusal.Code(); !ok || code != core.HandoffRefusalCode {
		t.Fatalf("want handoff refusal, got %v (code %q)", err, code)
	}
	if got := sessions().Len(); got != 0 {
		t.Fatalf("refused restore registered %d sessions", got)
	}

	gate.ExpireDrainForTest()
	replay, after := prepare()
	if replay.BundleID != first.BundleID || after != count {
		t.Fatalf("replay chose %q among %d bundles, want %q among %d", replay.BundleID, after, first.BundleID, count)
	}
	publisher, publication = async.NewOneshot[async.Result[struct{}]]()
	control := NewLifecycleControl()
	registered, _, _, err := state.startCreateSessionInner(t.Context(), replay, control, publication, createDefaultsHarness, false, nil, core.ContainerSizeOverride{}, false)
	if err != nil {
		publisher.Drop()
		t.Fatal(err)
	}
	stored := sessions()
	control.RequestCancel("the registration is recorded")
	publisher.Drop()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	state.waitCreateOutcome(ctx, registered.Session.ID)
	if session, ok := stored.Get(registered.Session.ID); !ok || stored.Len() != 1 || session.BundleID != first.BundleID {
		t.Fatalf("got %d sessions, registered bundle %q, want one session in %q", stored.Len(), session.BundleID, first.BundleID)
	}
}

// A restore whose project directory the caller can change is refused, so the
// route answers 400 in the reader's language and the dashboard offers Retry
// launch. A directory that cannot be inspected, or a bundle that cannot be
// saved, is a 500 that keeps its cause.
func TestRestorePreparationRefusesADirectoryTheCallerCanChange(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	project, workspaceID, state := restoreFixture(t, func(*core.Config, string) {})
	missing := filepath.Join(project, "missing")
	plain := t.TempDir()
	bare := filepath.Join(t.TempDir(), "bare.git")
	if output, err := core.RunWithInput(exec.Command("git", "init", "--quiet", "--bare", bare), nil); err != nil || !output.Status.Success() {
		t.Fatalf("git init --bare: %v %s", err, output.Stderr)
	}
	prepare := func(archived, requested *string) (*server.ApiFailure, error) {
		t.Helper()
		_, err := state.wikiRestoreCreateRequest(t.Context(), client.WikiRestoreRequest{
			WorkspaceID: workspaceID, ProfileID: "codex", TargetTemplateID: "podman", ProjectDirectory: requested,
		}, &history.ArchivedSession{Title: "Pomegranate work", ProjectDirectory: archived})
		if err == nil {
			t.Fatal("restore preparation was not refused")
		}
		return server.ApiFailureFromError(t.Context(), err), err
	}
	for _, refused := range []struct {
		name                string
		archived, requested *string
		otherOwner          bool
	}{
		{"no project directory", nil, nil, false},
		{"missing project directory", &project, &missing, false},
		{"plain directory", &project, &plain, false},
		{"bare repository", &project, &bare, false},
		{"checkout another user owns", &project, nil, true},
	} {
		if refused.otherOwner {
			// Git's own switch for dubious ownership, without the system or
			// user configuration that could list the checkout in safe.directory.
			t.Setenv("GIT_TEST_ASSUME_DIFFERENT_OWNER", "1")
			t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
			t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
			t.Setenv("GIT_CONFIG_PARAMETERS", "")
			t.Setenv("GIT_CONFIG_COUNT", "0")
		}
		failure, err := prepare(refused.archived, refused.requested)
		if failure.Status != http.StatusBadRequest || failure.Final || failure.Words.IsZero() {
			t.Errorf("%s: %v answered %d (final %t, worded %t), want a 400 in the reader's language that can be retried",
				refused.name, err, failure.Status, failure.Final, !failure.Words.IsZero())
		}
	}
	t.Setenv("GIT_TEST_ASSUME_DIFFERENT_OWNER", "0")
	t.Setenv("PATH", t.TempDir())
	if failure, err := prepare(&project, nil); failure.Status != http.StatusInternalServerError || !strings.Contains(failure.Message, "git") {
		t.Errorf("checkout without Git: %v answered %d, want a 500 naming its cause", err, failure.Status)
	}
	if err := os.WriteFile(core.ConfigPath(), []byte("not toml ["), 0o600); err != nil {
		t.Fatal(err)
	}
	if failure, err := prepare(&project, nil); failure.Status != http.StatusInternalServerError {
		t.Errorf("unsaved bundle: %v answered %d, want 500", err, failure.Status)
	}
}
