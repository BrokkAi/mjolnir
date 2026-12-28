package daemon

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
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
			relation, err := f.state.startOrchestratorSession(t.Context(), f.session.ID, request, &prepared)
			if !tc.parent && !tc.spawn && !tc.disabled {
				if err == nil || !strings.Contains(errorChainText(err), "GitHub App installation") {
					t.Fatalf("expected installation failure, got %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			child, ok := f.state.SessionRecord(relation.ChildSessionID)
			if !ok || !child.NoGithubCredentials {
				t.Fatal("expected registered child with GitHub credentials withheld")
			}
		})
	}
}
