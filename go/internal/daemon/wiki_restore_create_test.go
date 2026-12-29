package daemon

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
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
	supplyLaunchWorker(t)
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
		request, err := wikiRestoreCreateRequest(client.WikiRestoreRequest{
			WorkspaceID:        workspaceID,
			ProfileID:          "codex",
			TargetTemplateID:   restore.target,
			AdditionalMounts:   restore.mounts,
			ResourceAllocation: restore.size,
		}, &history.ArchivedSession{Title: "Pomegranate work", ProjectDirectory: &project})
		if err != nil {
			t.Fatalf("%s: %v", restore.name, err)
		}
		registered, err := admitRestore(t, state, request)
		if err != nil {
			t.Fatalf("%s: %v", restore.name, err)
		}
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

func restoreConfigContents(t *testing.T) string {
	t.Helper()
	config, err := os.ReadFile(core.ConfigPath())
	if err != nil {
		t.Fatal(err)
	}
	return string(config)
}

func assertNoRestoreRegistration(t *testing.T, before string) {
	t.Helper()
	if restoreConfigContents(t) != before {
		t.Fatal("failed registration changed the config")
	}
	catalog, err := store.ReadProjectCatalog()
	if err != nil {
		t.Fatal(err)
	}
	committed, err := store.WriterCommittedState()
	if err != nil {
		t.Fatal(err)
	}
	if len(catalog.Projects) != 0 || len(catalog.Locations) != 0 || committed.State.Sessions.Len() != 0 {
		t.Fatalf("failed registration left %d projects, %d locations and %d sessions",
			len(catalog.Projects), len(catalog.Locations), committed.State.Sessions.Len())
	}
}

func admitRestore(t *testing.T, state *RuntimeState, request client.CreateSessionRequest) (client.RegisteredSession, error) {
	t.Helper()
	return admitPlaced(t, state, request, nil)
}

// admitPlaced hands admission a request as placement leaves it.
func admitPlaced(t *testing.T, state *RuntimeState, request client.CreateSessionRequest, placement *createPlacement) (client.RegisteredSession, error) {
	t.Helper()
	publisher, publication := async.NewOneshot[async.Result[struct{}]]()
	control := NewLifecycleControl()
	registered, _, _, err := state.startCreateSessionInner(t.Context(), request, control, publication, createDefaultsHarness, false, placement, core.ContainerSizeOverride{}, false)
	control.RequestCancel("the registration is recorded")
	publisher.Drop()
	if err == nil {
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		state.waitCreateOutcome(ctx, registered.Session.ID)
	}
	return registered, err
}

func TestTerminalDirectoryLaunchRefusedBeforeSSHOnTargetChange(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	project, workspaceID, state := restoreFixture(t, func(config *core.Config, _ string) {
		config.Targets["box"] = core.TargetTemplateSshBare{
			SSH:             core.SshConnection{Host: "box.invalid", Os: core.SshHostOsPosix},
			Permissions:     core.PermissionModeGuardian,
			WorkspacePrefix: ".local/share/hel/workspaces",
		}
	})
	before := restoreConfigContents(t)
	// The wizard chose a container folder. Admission now sees a bare SSH
	// target and must refuse even when no SSH executable is available.
	t.Setenv("PATH", t.TempDir())
	_, err := state.TerminalStartCreateSession(t.Context(), client.CreateSessionRequest{
		WorkspaceID: workspaceID, ProfileID: "codex", TargetTemplateID: "box",
		ProjectDirectory: &project, DirectoryLaunch: true, Title: "Pomegranate work",
	})
	if refusal, ok := core.RefusalOf(err); !ok || refusal.Kind() != core.RefusalKindPrecondition || !strings.Contains(err.Error(), "Target box configuration changed during launch admission") {
		t.Fatalf("expected target change refusal before SSH, got %v", err)
	}
	assertNoRestoreRegistration(t, before)
}

func TestRawLocalBareDirectoryLaunchRegisters(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	project, workspaceID, state := restoreFixture(t, func(config *core.Config, _ string) {
		config.Targets["bare"] = core.TargetTemplateLocalBare{}
	})
	raw := core.RawProjectContextID(project)
	registered, err := admitRestore(t, state, client.CreateSessionRequest{
		WorkspaceID: workspaceID, ProfileID: "codex", TargetTemplateID: "bare",
		BundleID: raw, ProjectDirectory: &project, Title: "Pomegranate work",
	})
	if err != nil {
		t.Fatal(err)
	}
	if session := registered.Session; session.BundleID == "" || session.ProjectDirectory == nil || *session.ProjectDirectory != project {
		t.Fatalf("registered bundle %q and directory %v, want a project in %q", session.BundleID, session.ProjectDirectory, project)
	}
}

func TestFailedDirectoryRegistrationLeavesNoProject(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	var source string
	project, workspaceID, state := restoreFixture(t, func(config *core.Config, remote string) {
		source = remote
		config.Targets["bare"] = core.TargetTemplateLocalBare{}
	})
	before := restoreConfigContents(t)

	// HTTP resolved a container directory launch before admission loaded
	// the new bare target configuration. local_project has no remote.
	for _, discovered := range []string{"", source} {
		action := server.ControllerActionNew{
			WorkspaceID: workspaceID, ProfileID: "codex", TargetID: "bare",
			ProjectDirectory: &project, DirectoryLaunch: true, DiscoveredSource: discovered,
		}
		control := phoneActionControlForAction(action)
		started := async.NewUnbounded[phoneActionStarted]()
		started.Close() // An unexpected registration must not wait for publication.
		err := applyPhoneAction(t.Context(), nil, phoneActionServices{daemonRuntime: state}, action, 1, started, &control)
		control.requestCancel("registration check complete")
		if refusal, ok := core.RefusalOf(err); !ok || refusal.Kind() != core.RefusalKindPrecondition || !strings.Contains(err.Error(), "Target bare configuration changed during launch admission") {
			t.Fatalf("directory launch with source %q: expected target change refusal, got %v", discovered, err)
		}
		assertNoRestoreRegistration(t, before)
	}

	// A discovered remote alone also identifies a directory launch.
	request := client.CreateSessionRequest{
		WorkspaceID: workspaceID, ProfileID: "codex", TargetTemplateID: "bare",
		ProjectDirectory: &project, DiscoveredSource: source,
		At: ptrTo(strings.Repeat("a", 40)), Title: "Pomegranate work",
	}
	_, err := admitRestore(t, state, request)
	if refusal, ok := core.RefusalOf(err); !ok || refusal.Kind() != core.RefusalKindPrecondition || !strings.Contains(err.Error(), "configuration changed during launch admission") {
		t.Fatalf("expected target change refusal before at validation, got %v", err)
	}
	assertNoRestoreRegistration(t, before)

	// A genuine bare launch with at reaches the controller, which refuses the unborn repository.
	request.DiscoveredSource = ""
	_, err = admitRestore(t, state, request)
	if refusal, ok := core.RefusalOf(err); !ok || refusal.Kind() != core.RefusalKindUnusable || !strings.Contains(err.Error(), "has no commit yet") {
		t.Fatalf("expected bare target to refuse an unborn repository, got %v", err)
	}
	assertNoRestoreRegistration(t, before)

	for _, tc := range []struct {
		workspace    string
		branch, base *string
		want         string
	}{
		{workspaceID, ptrTo(" "), nil, "`branch` must not be empty"},
		{workspaceID, nil, ptrTo(" "), "`base` must not be empty"},
		{"missing", nil, nil, "unknown workspace"},
	} {
		_, err := admitRestore(t, state, client.CreateSessionRequest{
			WorkspaceID: tc.workspace, ProfileID: "codex", TargetTemplateID: "podman",
			ProjectDirectory: &project, Branch: tc.branch, Base: tc.base, Title: "Pomegranate work",
		})
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("got %v, want %q", err, tc.want)
		}
		if tc.branch != nil || tc.base != nil {
			if refusal, ok := core.RefusalOf(err); !ok || refusal.Kind() != core.RefusalKindUnusable {
				t.Fatalf("expected unusable refusal, got %v", err)
			}
		}
		assertNoRestoreRegistration(t, before)
	}
}

func TestRestoreRefusedByAWaitingHandoffRegistersNothingAndItsReplayRegistersOne(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	project, workspaceID, state := restoreFixture(t, func(*core.Config, string) {})
	before := restoreConfigContents(t)
	request, err := wikiRestoreCreateRequest(client.WikiRestoreRequest{
		WorkspaceID: workspaceID, ProfileID: "codex", TargetTemplateID: "podman",
	}, &history.ArchivedSession{Title: "Pomegranate work", ProjectDirectory: &project})
	if err != nil {
		t.Fatal(err)
	}
	gate := core.UpgradeGate()
	gate.BeginDraining()
	t.Cleanup(gate.ExpireDrainForTest)
	_, err = admitRestore(t, state, request)
	refusal, ok := core.RefusalOf(err)
	if code, _ := refusal.Code(); !ok || code != core.HandoffRefusalCode {
		t.Fatalf("want handoff refusal, got %v (code %q)", err, code)
	}
	assertNoRestoreRegistration(t, before)

	gate.ExpireDrainForTest()
	publisher, publication := async.NewOneshot[async.Result[struct{}]]()
	control := NewLifecycleControl()
	registered, _, _, err := state.startCreateSessionInner(t.Context(), request, control, publication, createDefaultsHarness, false, nil, core.ContainerSizeOverride{}, false)
	if err != nil {
		publisher.Drop()
		t.Fatal(err)
	}
	committed, readErr := store.WriterCommittedState()
	control.RequestCancel("the registration is recorded")
	publisher.Drop()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	state.waitCreateOutcome(ctx, registered.Session.ID)
	if readErr != nil {
		t.Fatal(readErr)
	}
	stored := committed.State.Sessions
	session, ok := stored.Get(registered.Session.ID)
	if !ok || stored.Len() != 1 || session.BundleID == "" {
		t.Fatalf("got %d sessions, registered bundle %q", stored.Len(), session.BundleID)
	}
	catalog, err := store.ReadProjectCatalog()
	if err != nil || len(catalog.Projects) != 1 || catalog.Projects[0].BundleID != session.BundleID {
		t.Fatalf("catalog after replay: %+v, %v", catalog, err)
	}
}

// A restore whose project directory the caller can change is refused, so the
// route answers 400 in the reader's language and the dashboard offers Retry
// launch. A Git inspection failure is a 500. Invalid saved config is a
// precondition failure (409) shared with other launches.
func TestRestoreRefusesADirectoryTheCallerCanChange(t *testing.T) {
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
	admit := func(archived, requested *string) (*server.ApiFailure, error) {
		t.Helper()
		request, err := wikiRestoreCreateRequest(client.WikiRestoreRequest{
			WorkspaceID: workspaceID, ProfileID: "codex", TargetTemplateID: "podman", ProjectDirectory: requested,
		}, &history.ArchivedSession{Title: "Pomegranate work", ProjectDirectory: archived})
		if err == nil {
			_, err = admitRestore(t, state, request)
		}
		if err == nil {
			t.Fatal("restore was not refused")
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
		failure, err := admit(refused.archived, refused.requested)
		if failure.Status != http.StatusBadRequest || failure.Final || failure.Words.IsZero() {
			t.Errorf("%s: %v answered %d (final %t, worded %t), want a 400 in the reader's language that can be retried",
				refused.name, err, failure.Status, failure.Final, !failure.Words.IsZero())
		}
	}
	t.Setenv("GIT_TEST_ASSUME_DIFFERENT_OWNER", "0")
	path := os.Getenv("PATH")
	t.Setenv("PATH", t.TempDir())
	if failure, err := admit(&project, nil); failure.Status != http.StatusInternalServerError || !strings.Contains(failure.Message, "git") {
		t.Errorf("checkout without Git: %v answered %d, want a 500 naming its cause", err, failure.Status)
	}
	t.Setenv("PATH", path)
	if err := os.WriteFile(core.ConfigPath(), []byte("not toml ["), 0o600); err != nil {
		t.Fatal(err)
	}
	if failure, err := admit(&project, nil); failure.Status != http.StatusConflict || !strings.Contains(failure.Message, "TOML parse error") {
		t.Errorf("invalid config: %v answered %d, want 409 naming its cause", err, failure.Status)
	}
}

func TestPendingDirectoryRepairsTrackingBeforeRegistration(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	t.Setenv("GIT_ALLOW_PROTOCOL", "file")
	project, workspaceID, state := restoreFixture(t, func(*core.Config, string) {})
	before := restoreConfigContents(t)
	cacheRestoreOrigin(project)
	store.TestGit(project, []string{"switch", "-c", "topic"})
	store.TestGit(project, []string{"config", "branch.topic.remote", "missing"})

	repairs, err := state.NewSessionRemoteRepairs(t.Context(), client.NewSessionRemoteRepairsRequest{
		ProjectDirectory: &project, TargetID: "podman",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(repairs) != 1 || repairs[0].ReplacementRemote != "origin" {
		t.Fatalf("expected one repair to origin, got %+v", repairs)
	}
	config, err := core.ConfigLoad()
	if err != nil {
		t.Fatal(err)
	}
	preview, err := preflightNewRequest(config, client.NewSessionPreflightRequest{
		WorkspaceID: workspaceID, ProfileID: "codex", TargetID: "podman", ProjectDirectory: &project,
	}, core.NewCancellableProcessExecutor(new(atomic.Bool)))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.EqualFunc(preview.RemoteRepairs, repairs, core.LocalRemoteRepair.Equal) {
		t.Fatalf("wizard repairs %+v differ from %+v", preview.RemoteRepairs, repairs)
	}
	if got := store.TestGit(project, []string{"config", "branch.topic.remote"}); got != "missing" {
		t.Fatalf("tracking changed before confirmation to %q", got)
	}
	assertNoRestoreRegistration(t, before)

	if err := state.RepairRepositoryRemotes(t.Context(), client.RepairRepositoryRemotesRequest{
		ProjectDirectory: &project, Repairs: repairs,
	}); err != nil {
		t.Fatal(err)
	}
	if got := store.TestGit(project, []string{"config", "branch.topic.remote"}); got != "origin" {
		t.Fatalf("tracking after confirmation is %q, want origin", got)
	}
	assertNoRestoreRegistration(t, before)
}

func cacheRestoreOrigin(project string) {
	store.TestGit(project, []string{"symbolic-ref", "HEAD", "refs/heads/main"})
	store.TestGit(project, []string{"-c", "user.name=Fixture", "-c", "user.email=fixture@example.com", "commit", "--allow-empty", "-m", "initial"})
	// Cache origin's default branch so identity lookup stays local.
	store.TestGit(project, []string{"update-ref", "refs/remotes/origin/main", "HEAD"})
	store.TestGit(project, []string{"symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/main"})
}

type preflightRemoteExecutor struct{ core.ProcessExecutor }

func (e preflightRemoteExecutor) Execute(cmd *core.CommandSpec) (core.CommandOutput, error) {
	if slices.Contains(cmd.Args, "ls-remote") {
		return core.CommandOutput{Stdout: []byte("ref: refs/heads/main\tHEAD\n0123456789abcdef0123456789abcdef01234567\tHEAD\n")}, nil
	}
	return e.ProcessExecutor.Execute(cmd)
}

func TestDirectoryPreflightBundleSize(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	t.Setenv("GIT_ALLOW_PROTOCOL", "file")

	project, workspaceID, state := restoreFixture(t, func(config *core.Config, remote string) {
		config.Bundles["alias"] = core.ProjectBundle{
			PrimaryRepo: "app", CPUs: ptrTo("20"), Memory: ptrTo("64g"),
			Repositories: []core.ProjectRepository{{ID: "app", Github: ptrTo(remote), Destination: "p1"}},
		}
	})
	before := restoreConfigContents(t)
	cacheRestoreOrigin(project)

	config, err := core.ConfigLoad()
	if err != nil {
		t.Fatal(err)
	}
	initial, err := controller.PrepareLaunchProjectWithExecutor(config, []string{project}, false, preflightRemoteExecutor{})
	if err != nil {
		t.Fatal(err)
	}
	if initial.BundleID != "alias" {
		t.Fatalf("resolved %q before catalog seed", initial.BundleID)
	}
	const canonical = "canonical"
	if _, err := store.StoreCatalogProject(canonical, &initial.Project, true); err != nil {
		t.Fatal(err)
	}
	catalog, err := store.ReadProjectCatalog()
	if err != nil {
		t.Fatal(err)
	}

	preview := func() *core.HostContainerSize {
		t.Helper()
		result, err := preflightNewRequest(config, client.NewSessionPreflightRequest{
			WorkspaceID: workspaceID, ProfileID: "codex", TargetID: "podman", ProjectDirectory: &project,
		}, preflightRemoteExecutor{})
		if err != nil {
			t.Fatal(err)
		}
		data, err := json.Marshal(result)
		if err != nil {
			t.Fatal(err)
		}
		var decoded client.PreflightNew
		if err := json.Unmarshal(data, &decoded); err != nil {
			t.Fatal(err)
		}
		if decoded.ProjectDirectory != nil {
			t.Fatal("isolated preflight exposed checkout path")
		}
		return decoded.BundleSize
	}
	alias := config.Bundles["alias"]
	inherited := preview()
	if inherited == nil || *inherited != (core.HostContainerSize{Cpus: 20, MemoryBytes: 64 << 30}) {
		t.Fatalf("canonical absent, expected alias size, got %v", inherited)
	}
	if _, ok := config.Bundles[canonical]; ok || config.Bundles["alias"].CPUs == nil {
		t.Fatal("preflight consolidated input bundles")
	}
	unsized := alias
	unsized.CPUs, unsized.Memory = nil, nil
	config.Bundles[canonical] = unsized
	if got := preview(); !reflect.DeepEqual(got, inherited) {
		t.Fatalf("canonical unsized, got %v, want %v", got, inherited)
	}
	own := alias
	own.CPUs, own.Memory = ptrTo("8"), ptrTo("16g")
	config.Bundles[canonical] = own
	if got := preview(); !reflect.DeepEqual(got, own.DefaultHostContainerSize()) {
		t.Fatalf("canonical size should win, got %v", got)
	}
	config.Bundles[canonical], config.Bundles["alias"] = unsized, unsized
	if got := preview(); got != nil {
		t.Fatalf("unsized project returned %v", got)
	}
	after, err := store.ReadProjectCatalog()
	if err != nil {
		t.Fatal(err)
	}
	committed, err := store.WriterCommittedState()
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(catalog, after) || restoreConfigContents(t) != before || committed.State.Sessions.Len() != 0 {
		t.Fatal("preflight changed catalog, configuration or sessions")
	}

	request, err := wikiRestoreCreateRequest(client.WikiRestoreRequest{WorkspaceID: workspaceID, ProfileID: "codex", TargetTemplateID: "podman"}, &history.ArchivedSession{Title: "Alias", ProjectDirectory: &project})
	if err != nil {
		t.Fatal(err)
	}
	registered, err := admitRestore(t, state, request)
	if err != nil {
		t.Fatal(err)
	}
	if session := registered.Session; session.BundleID != canonical || session.ResourceAllocation != container(inherited.Cpus, inherited.MemoryBytes) {
		t.Fatalf("admitted %q with size %v, preview %v", session.BundleID, session.ResourceAllocation, inherited)
	}
}
