package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/profilecatalog"
	"github.com/BrokkAi/mjolnir/go/internal/server"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// A launch from a local checkout reads the checkout's real Git remotes and
// removes any credentials from its fetch and push URLs. The create notices
// say so exactly once, in the reader's words, whether registration, the
// start route's directory discovery, or both removed them; an SSH login is
// not a credential and gets no notice. The stored sources hold no secret.
func TestLocalBundleLaunchReportsRemovedCredentialsOnce(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	installIsolatedWriter(t)
	project, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	git := func(args ...string) {
		t.Helper()
		command := exec.Command("git", args...)
		command.Dir = project
		if output, err := core.RunWithInput(command, nil); err != nil || !output.Status.Success() {
			t.Fatalf("git %q: %v %s", args, err, output.Stderr)
		}
	}
	const clean = "https://github.com/example/p1.git"
	git("init", "--quiet")
	git("remote", "add", "origin", clean)
	config := core.DefaultConfig()
	config.Profiles["codex"] = core.NewHarnessProfile(core.HarnessKindCodex, core.CurrentDataLayout().Root()+"/unused-profile")
	config.Targets["podman"] = core.TargetTemplateLocalPodman{ContainerTemplate: core.ContainerTemplate{Image: "unused-test-image"}}
	config.Bundles["local"] = core.ProjectBundle{PrimaryRepo: "app", Repositories: []core.ProjectRepository{{ID: "app", Local: &project, Destination: "p1"}}}
	if err := config.Save(); err != nil {
		t.Fatal(err)
	}
	workspace, err := store.CreateWorkspace("credentials")
	if err != nil {
		t.Fatal(err)
	}
	state := testRuntimeStateFollowingStore(t)
	state.profileCatalog.Set(profilecatalog.NewProfileCatalog(t.Context()))

	const secret = "https://user:secret@github.com/example/p1.git"
	const ssh = "ssh://git@github.com/example/p1.git"
	fr := l10n.For("fr")
	want := core.GitURLCredentialsRemoved().In(fr)
	if want == core.GitURLCredentialsRemoved().English() {
		t.Fatal("the notice has no French translation")
	}
	for _, tc := range []struct {
		name, fetch, push string
		discovered        bool
		count             int
	}{
		{"fetch", secret, clean, false, 1},
		{"push", clean, secret, false, 1},
		{"SSH login", ssh, ssh, false, 0},
		{"discovery and launch", secret, clean, true, 1},
		{"discovery only", clean, clean, true, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			git("remote", "set-url", "origin", tc.fetch)
			git("remote", "set-url", "--push", "origin", tc.push)
			// The held publication keeps the launch from provisioning.
			publisher, publication := async.NewOneshot[async.Result[struct{}]]()
			control := NewLifecycleControl()
			registered, _, notices, err := state.StartCreateSessionControlled(t.Context(), client.CreateSessionRequest{
				WorkspaceID: workspace.ID, ProfileID: "codex", BundleID: "local", TargetTemplateID: "podman", Title: tc.name,
				Subagents: &core.SubagentPolicy{Mode: core.SubagentPolicyNone},
			}, control, publication, nil, false, core.ContainerSizeOverride{}, tc.discovered)
			control.RequestCancel("the registration is recorded")
			publisher.Drop()
			if err != nil {
				t.Fatal(err)
			}
			state.waitCreateOutcome(t.Context(), registered.Session.ID)
			source := registered.Session.Project.NetworkSources["app"]
			if source.FetchURL == "" || len(source.PushURLs) == 0 || strings.Contains(source.FetchURL+strings.Join(source.PushURLs, ""), "secret") {
				t.Fatalf("stored network source %+v", source)
			}
			count := 0
			for _, notice := range notices {
				if notice.In(fr) == want {
					count++
				}
			}
			if count != tc.count {
				t.Errorf("got %d removal notices, want %d: %v", count, tc.count, notices)
			}
		})
	}
}

func TestDirectoryLaunchPublishesProjectAndPreparationNotice(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	project, workspace, state := restoreFixture(t, func(*core.Config, string) {})
	publisher, publication := async.NewOneshot[async.Result[struct{}]]()
	control := NewLifecycleControl()
	registered, _, notices, err := state.StartCreateSessionControlled(t.Context(), client.CreateSessionRequest{
		WorkspaceID: workspace, ProfileID: "codex", TargetTemplateID: "podman", Title: "discovered",
		ProjectDirectory: &project, DiscoveredSource: "https://user:secret@github.com/example/p1.git",
		Subagents: &core.SubagentPolicy{Mode: core.SubagentPolicyNone},
	}, control, publication, nil, false, core.ContainerSizeOverride{}, false)
	if err != nil {
		publisher.Drop()
		t.Fatal(err)
	}
	// Check the daemon view while provisioning is still waiting for publication.
	visible := WithConfigOf(state, func(config *core.Config) bool {
		_, found := config.Bundles[registered.Session.BundleID]
		return found
	})
	control.RequestCancel("the registration is recorded")
	publisher.Drop()
	state.waitCreateOutcome(t.Context(), registered.Session.ID)
	if !visible {
		t.Fatal("registered project missing from the daemon configuration")
	}
	if len(notices) != 1 || notices[0].English() != core.GitURLCredentialsRemoved().English() {
		t.Fatalf("want one project preparation notice, got %v", notices)
	}
}

// The App cannot sign an installation lookup without its key. This refuses
// a real discovered source without contacting GitHub.
func TestDirectoryLaunchGithubFailureDoesNotSaveProject(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	project, workspace, state := restoreFixture(t, func(config *core.Config, _ string) {
		config.Github.App = &core.GithubAppConfig{AppID: 1, PrivateKeyPath: filepath.Join(t.TempDir(), "missing.pem")}
	})
	before := restoreConfigContents(t)
	_, err := admitRestore(t, state, client.CreateSessionRequest{
		WorkspaceID: workspace, ProfileID: "codex", TargetTemplateID: "podman",
		Title: "discovered", ProjectDirectory: &project, DiscoveredSource: "https://github.com/example/p1.git",
	})
	if err == nil {
		t.Fatal("accepted directory without checking the GitHub installation")
	}
	failure := phoneActionFailureOf(err)
	if unavailable, ok := failure.outcome("test").(server.ActionOutcomeUnavailable); !ok || !strings.Contains(unavailable.Words.English(), "GitHub App installation") {
		t.Fatalf("expected an unavailable installation response, got %v", err)
	}
	assertNoRestoreRegistration(t, before)
}

// A missing signing key makes any installation lookup fail offline. With
// credentials withheld, the orchestrator must register without that lookup.
func TestSpawnOrchestratorGithubCredentials(t *testing.T) {
	for _, tc := range []struct {
		name                    string
		parent, spawn, disabled bool
	}{
		{"enabled", false, false, false},
		{"parent", true, false, false},
		{"spawn", false, true, false},
		{"config", false, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if !inIsolatedParkedTest(t) {
				return
			}
			f := configuredCapacityCommitFixture(t, core.SessionStateRunning, func(config *core.Config, parent *core.SessionRecord) {
				config.Profiles["codex"] = loggedInCodexProfile(t, t.TempDir())
				config.Github.App = &core.GithubAppConfig{AppID: 1, PrivateKeyPath: filepath.Join(t.TempDir(), "missing.pem")}
				config.Github.SessionCredentials = !tc.disabled
				parent.NoGithubCredentials = tc.parent
			})
			request := core.SubagentToolRequest{RequestID: "spawn", Action: core.SubagentToolActionSpawnOrchestrator{
				TaskName: "orchestrate", Instructions: "coordinate", Target: ptrTo("podman"),
				Repos: &[]string{"https://github.com/example/p1.git"}, NoGithubCredentials: tc.spawn,
			}}
			prepared := store.PreparedDelegation{Spawn: &store.PreparedSpawn{ProfileID: "codex", Model: "test", Prompt: "work"}}
			registered, err := f.state.startOrchestratorSession(t.Context(), f.session.ID, request, &prepared)
			if !tc.parent && !tc.spawn && !tc.disabled {
				if err == nil || !strings.Contains(errorChainText(err), "GitHub App installation") {
					t.Fatalf("expected installation failure, got %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !registered.Created || registered.ProjectNoticeWords != nil {
				t.Fatal("expected a new orchestrator with a confirmed settings save")
			}
			child, ok := f.state.SessionRecord(registered.Relation.ChildSessionID)
			if !ok || !child.NoGithubCredentials {
				t.Fatal("expected registered child with GitHub credentials withheld")
			}
		})
	}
}

type orchestratorNoticeExports struct {
	ExportRuntime
	notice *l10n.Message
}

func (e orchestratorNoticeExports) SpawnOrchestrator(context.Context, string, core.SubagentToolRequest, *store.PreparedDelegation) (controller.OrchestratorRegistration, error) {
	return controller.OrchestratorRegistration{Relation: runtimeTestSubagent("child", "parent"), Created: true, ProjectNoticeWords: e.notice}, nil
}

func TestProjectSettingsWarningReachesLaunchReplies(t *testing.T) {
	warning := l10n.Msg("Session created. Mjolnir couldn't confirm that project %s was saved to settings. Check your saved projects before the next launch.", "p1")
	fr := l10n.For("fr")
	if warning.In(fr) == warning.English() {
		t.Fatal("missing French translation")
	}
	removed := core.GitURLCredentialsRemoved()
	project := controller.LaunchProject{Notices: []l10n.Message{removed}}
	registration := createRegistration{registered: client.RegisteredSession{ProjectNoticeWords: &warning}}
	accepted := server.ActionOutcomeAccepted{Notices: registration.notices(&project, true, nil, nil)}
	if notice := accepted.NoticeIn(fr); notice == nil || *notice != removed.In(fr)+"\n"+warning.In(fr) {
		t.Fatalf("expected credential and settings notices once each, got %v", accepted.Notices)
	}
	for _, notice := range []*l10n.Message{nil, &warning} {
		backend := ApiBackend{exports: orchestratorNoticeExports{notice: notice}}
		request := core.SubagentToolRequest{RequestID: "spawn", Action: core.SubagentToolActionSpawnOrchestrator{}}
		reply, err := backend.executeSubagentToolInner(t.Context(), "parent", &request, nil, nil, core.PeerEvidenceFromMailbox(false), nil)
		resumeMust(t, err)
		body, err := core.SerdeJSON(reply)
		resumeMust(t, err)
		var result map[string]any
		resumeMust(t, json.Unmarshal(body, &result))
		text, present := result["notice"]
		if result["child_session_id"] != "child" || present != (notice != nil) || present && text != warning.English() {
			t.Fatalf("unexpected orchestrator response: %s", body)
		}
	}
}

func TestOrchestratorReplayCannotFailConcurrentWinner(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	f := newCapacityCommitFixture(t, core.SessionStateRunning)
	child := runtimeTestSession("22222222222222222222222222222222", f.session.WorkspaceID, core.SessionStateProvisioning)
	winner := runtimeTestSubagent(child.ID, f.session.ID)
	request := core.SubagentToolRequest{RequestID: winner.RequestKey, Action: core.SubagentToolActionSpawnOrchestrator{
		TaskName: winner.TaskName, Instructions: winner.InitialPrompt, Target: ptrTo("podman"),
		Repos: &[]string{"https://github.com/example/p1.git"},
	}}
	prepared := store.PreparedDelegation{Spawn: &store.PreparedSpawn{ProfileID: "codex", Model: "test", Prompt: "work"}}
	// Insert the winner between the first lookup and registration. Force
	// the replay's scheduling attempt to fail at its first reload.
	reloadFailure := errors.New("replay could not reload the controller")
	f.state.controllerLoader = func() (controller.Controller, error) {
		if err := store.RegisterSubagentWithStartup(&child, &winner, nil, nil, nil, true); err != nil {
			return controller.Controller{}, err
		}
		// After capacity admission, use the fixture's controller loader for reloads.
		f.state.committed = nil
		f.state.controllerLoader = func() (controller.Controller, error) { return controller.Controller{}, reloadFailure }
		return controller.ControllerLoad()
	}
	_, err := f.state.startOrchestratorSession(t.Context(), f.session.ID, request, &prepared)
	if !errors.Is(err, reloadFailure) {
		t.Fatalf("expected failed replay scheduling, got %v", err)
	}
	saved, err := store.ReadDurableSessionRecord(child.ID)
	resumeMust(t, err)
	if saved == nil || saved.State != core.SessionStateProvisioning {
		t.Fatalf("replay changed the winner: %+v", saved)
	}
}

func TestSavedBundleKeepsGithubCredentialsWithheldAfterCapacity(t *testing.T) {
	savedBundleWithheld(t, false)
}

func TestFreshCreateKeepsGithubCredentialsWithheldAcrossTargetRestart(t *testing.T) {
	savedBundleWithheld(t, true)
}

func savedBundleWithheld(t *testing.T, repoint bool) {
	if !inIsolatedParkedTest(t) {
		return
	}
	f := configuredCapacityCommitFixture(t, core.SessionStateStopped, func(config *core.Config, _ *core.SessionRecord) {
		config.Github.SessionCredentials = false
		config.Github.App = &core.GithubAppConfig{AppID: 1, PrivateKeyPath: filepath.Join(t.TempDir(), "missing.pem"),
			Installations: map[string]uint64{"acme": 11, "widgets": 22}}
		config.Bundles["multi"] = core.ProjectBundle{PrimaryRepo: "app", Repositories: []core.ProjectRepository{
			{ID: "app", Github: ptrTo("acme/app"), Destination: "app"},
			{ID: "shared", Github: ptrTo("widgets/shared"), Destination: "shared"},
		}}
	})
	request := client.CreateSessionRequest{WorkspaceID: f.session.WorkspaceID, ProfileID: "codex", TargetTemplateID: "podman", BundleID: "multi", Title: "multi"}
	complete := pauseFreshCreateAfterCapacity(t, f.state, request, nil)
	f.config.Github.SessionCredentials = true
	if repoint {
		target := f.config.Targets["podman"].(core.TargetTemplateLocalPodman)
		target.ContainerTemplate.Image = "replacement"
		f.config.Targets["podman"] = target
	}
	resumeMust(t, f.config.Save())
	registered, err := complete()
	resumeMust(t, err)
	if !registered.Session.NoGithubCredentials {
		t.Error("registered session gained GitHub credentials after skipping installation validation")
	}
	if _, err := admitRestore(t, f.state, request); err == nil || !strings.Contains(errorChainText(err), "one installation per session") {
		t.Fatalf("expected multiple-installation refusal on next launch, got %v", err)
	}
}

// Placement reads the configuration before any controller load, so a
// file that cannot be read must still be the settings refusal an
// explicit launch gets.
func TestPlacedCreateRefusesUnreadableConfiguration(t *testing.T) {
	for _, kind := range []string{"primary", "provider"} {
		t.Run(kind, func(t *testing.T) {
			if !inIsolatedParkedTest(t) {
				return
			}
			f := configuredCapacityCommitFixture(t, core.SessionStateStopped, func(*core.Config, *core.SessionRecord) {})
			request := client.CreateSessionRequest{WorkspaceID: f.session.WorkspaceID, TargetTemplateID: "podman", BundleID: "app", Title: "app"}
			if kind == "provider" {
				request.Provider = core.QuotaProviderOpenAI{}
			}
			resumeMust(t, os.WriteFile(core.ConfigPath(), []byte("["), 0600))
			_, err := f.state.startCreateSession(t.Context(), request)
			if refusal, ok := core.RefusalOf(err); !ok || refusal.Kind() != core.RefusalKindPrecondition {
				t.Fatalf("expected configuration precondition, got %v", err)
			}
		})
	}
}

func TestFreshCreateProfileChangedDuringCapacity(t *testing.T) {
	for _, kind := range []string{"saved", "invalid", "directory", "provider", "pinned", "disabled", "subagents", "unrelated"} {
		t.Run(kind, func(t *testing.T) {
			if !inIsolatedParkedTest(t) {
				return
			}
			f := configuredCapacityCommitFixture(t, core.SessionStateStopped, func(config *core.Config, _ *core.SessionRecord) {
				config.Targets["bare"] = core.TargetTemplateLocalBare{}
				config.Bundles["app"] = core.ProjectBundle{PrimaryRepo: "app", Repositories: []core.ProjectRepository{{ID: "app", Github: ptrTo("acme/app"), Destination: "app"}}}
			})
			request := client.CreateSessionRequest{WorkspaceID: f.session.WorkspaceID, ProfileID: "codex", TargetTemplateID: "podman", Title: "app"}
			// Exercise the request as handed to admission after a draw, or
			// after a pinned provider placement that considered only codex.
			var placement *createPlacement
			if kind == "provider" || kind == "pinned" {
				request.Provider = core.QuotaProviderOpenAI{}
				placement = &createPlacement{alternatives: kind == "provider"}
			}
			if kind != "directory" && kind != "invalid" {
				request.BundleID = "app"
			} else {
				project := t.TempDir()
				request.ProjectDirectory = &project
				request.TargetTemplateID = "bare"
			}
			complete := pauseFreshCreateAfterCapacity(t, f.state, request, placement)
			switch kind {
			case "invalid":
				resumeMust(t, os.WriteFile(core.ConfigPath(), []byte("["), 0600))
			case "disabled":
				f.config.DisabledTargets["podman"] = struct{}{}
			case "subagents":
				f.config.Subagents.MaxConcurrent++
			case "provider", "pinned", "unrelated":
				f.config.Profiles["other"] = core.NewHarnessProfile(core.HarnessKindCodex, t.TempDir())
			default:
				profile := f.config.Profiles["codex"]
				profile.Home = filepath.Join(t.TempDir(), "replacement")
				f.config.Profiles["codex"] = profile
			}
			if kind != "invalid" {
				resumeMust(t, f.config.Save())
			}
			registered, err := complete()
			if kind == "unrelated" || kind == "pinned" {
				resumeMust(t, err)
				return
			}
			if refusal, ok := core.RefusalOf(err); !ok || refusal.Kind() != core.RefusalKindPrecondition {
				t.Errorf("expected configuration change precondition, got %v (registered %q)", err, registered.Session.ID)
			}
			after, err := store.LoadState()
			resumeMust(t, err)
			if reservations := f.state.containerCapacityReservations(); len(reservations) != 0 {
				t.Errorf("left reservations: %+v", reservations)
			}
			if after.Sessions.Len() != 1 || after.Sessions.GetShared(f.session.ID) == nil {
				t.Errorf("expected only fixture session, got %d sessions", after.Sessions.Len())
			}
		})
	}
}

func pauseFreshCreateAfterCapacity(t *testing.T, state *RuntimeState, request client.CreateSessionRequest, placement *createPlacement) func() (client.RegisteredSession, error) {
	t.Helper()
	const hook = "fresh_create_after_capacity"
	root := t.TempDir()
	core.EnableTestHooks()
	t.Setenv("MJ_CHAOS_ISOLATED", "1")
	t.Setenv("MJ_TEST_HOOK", hook)
	t.Setenv("MJ_TEST_HOOK_DIR", root)
	var registered client.RegisteredSession
	done := make(chan error, 1)
	go func() {
		var err error
		registered, err = admitPlaced(t, state, request, placement)
		done <- err
	}()
	pollDaemonTest(t, daemonTestWait, "capacity admission", func() bool {
		select {
		case err := <-done:
			t.Fatalf("launch ended before capacity hook: %v", err)
		default:
		}
		_, err := os.Stat(filepath.Join(root, hook+".reached"))
		return err == nil
	})
	return func() (client.RegisteredSession, error) {
		t.Helper()
		resumeMust(t, os.WriteFile(filepath.Join(root, hook+".continue"), nil, 0600))
		err := <-done
		return registered, err
	}
}

func TestFreshCreateShutdownAfterCapacity(t *testing.T) {
	for _, kind := range []string{"handoff", "explicit"} {
		t.Run(kind, func(t *testing.T) {
			if !inIsolatedParkedTest(t) {
				return
			}
			f := configuredCapacityCommitFixture(t, core.SessionStateStopped, func(config *core.Config, _ *core.SessionRecord) {
				config.Bundles["app"] = core.ProjectBundle{PrimaryRepo: "app", Repositories: []core.ProjectRepository{{ID: "app", Github: ptrTo("acme/app"), Destination: "app"}}}
			})
			shutdown, cancel := context.WithCancel(t.Context())
			defer cancel()
			f.state.shutdown = shutdown
			request := client.CreateSessionRequest{WorkspaceID: f.session.WorkspaceID, ProfileID: "codex", TargetTemplateID: "podman", BundleID: "app", Title: "app"}
			complete := pauseFreshCreateAfterCapacity(t, f.state, request, nil)
			if _, free := f.state.containerAdmission.TryLock(); free {
				f.state.containerAdmission.Unlock()
				t.Error("hard memory limit did not hold capacity through registration")
			}
			if kind == "handoff" && !core.UpgradeGate().TryClose() {
				t.Error("fresh create held upgrade admission before registration")
			}
			cancel()
			registered, err := complete()
			if kind == "handoff" {
				if !isUpgradeHandoffRefusal(err) {
					t.Errorf("expected typed handoff refusal, got %v", err)
				}
			} else if isUpgradeHandoffRefusal(err) || !errors.Is(err, core.ErrOperationCancelled) {
				t.Errorf("expected explicit shutdown cancellation, got %v", err)
			}
			if _, free := f.state.containerAdmission.TryLock(); !free {
				t.Error("shutdown left capacity admission locked")
			} else {
				f.state.containerAdmission.Unlock()
			}
			after, err := store.LoadState()
			resumeMust(t, err)
			if registered.Session.ID != "" || after.Sessions.Len() != 1 || after.Sessions.GetShared(f.session.ID) == nil {
				t.Errorf("registered %q, expected only fixture session, got %d sessions", registered.Session.ID, after.Sessions.Len())
			}
			intents, err := store.LoadSessionCreateIntents()
			resumeMust(t, err)
			if len(intents) != 0 {
				t.Errorf("left %d create intents", len(intents))
			}
		})
	}
}
