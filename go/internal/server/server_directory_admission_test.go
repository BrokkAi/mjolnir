package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func TestDirectoryStartDoesNotSaveBeforeAdmission(t *testing.T) {
	testDirectoryAdmission(t, false)
}

// Change the target either immediately after taking the launch snapshot or
// once the HTTP request has completed read-only discovery and forwarded it.
func testDirectoryAdmission(t *testing.T, early bool) {
	if !inIsolatedStore(t, t.Name()) {
		return
	}
	repo := t.TempDir()
	store.TestGit(repo, []string{"init", "-q"})
	store.TestGit(repo, []string{"remote", "add", "origin", "https://gitlab.example/team/new-project.git"})
	bin := t.TempDir()
	core.InstallFakeCommand(bin, "ssh", `case "$*" in
  *builder*/checkout*--show-toplevel*) echo /checkout ;;
  *builder*/checkout*--git-common-dir*) echo /checkout/.git ;;
  *builder*/checkout*remote*) ;;
  *) exit 1 ;;
esac
`)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	core.SetSSHConnectionSharingForTest(&core.SshSharingForTest{Kind: core.SshSharingForTestDisabled})
	defer core.SetSSHConnectionSharingForTest(nil)
	container := core.TargetTemplateLocalPodman{ContainerTemplate: core.ContainerTemplate{Image: "example.invalid/test:latest", PullPolicy: core.ImagePullPolicyAuto, Environment: core.NewEnvironment(), WorkspaceStorage: core.PodmanWorkspaceStoragePodmanVolume{}}}
	bare := core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "builder", Os: core.SshHostOsPosix}, WorkspacePrefix: ".local/share/hel/workspaces", Permissions: core.PermissionModeGuardian}
	for _, tc := range []struct {
		name             string
		initial, changed core.TargetTemplate
		want             string
	}{
		{"removed", container, nil, "unknown runtime"},
		{"isolated to SSH bare", container, bare, "configuration changed"},
		{"SSH bare to isolated", bare, container, "configuration changed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config := core.DefaultConfig()
			config.Profiles["codex-1"] = core.NewHarnessProfile(core.HarnessKindCodex, t.TempDir())
			config.Targets["destination"] = tc.initial
			if err := config.Save(); err != nil {
				t.Fatal(err)
			}
			change := func() error {
				delete(config.Targets, "destination")
				if tc.changed != nil {
					config.Targets["destination"] = tc.changed
				}
				return config.Save()
			}
			_, server := apiApp(t, &FakeBackend{}, nil)
			server.options.SetLaunchSource(func(context.Context) (SessionLaunch, error) {
				saved, err := store.LoadConfig()
				if err != nil {
					return SessionLaunch{}, err
				}
				state := core.NewStateState()
				view := ViewerSnapshotFromConfigState(&saved, &state, 0)
				if early {
					err = change()
				}
				return SessionLaunch{Config: &saved, View: &view, Backend: &FakeBackend{}}, err
			})
			trace := filepath.Join(t.TempDir(), "git.trace")
			t.Setenv("GIT_TRACE", trace)
			directory := repo
			isBare := core.IsBareProjectTarget(tc.initial)
			if isBare {
				directory = "/checkout"
			} // Only the SSH host has this directory.
			body, err := core.SerdeJSON(map[string]string{"profile_id": "codex-1", "target_id": "destination", "project_directory": directory})
			if err != nil {
				t.Fatal(err)
			}
			response, request := startSessionAwaitingAction(t, serve(server.options), server, string(body))
			action := requireNewAction(t, request)
			if !early {
				if err := change(); err != nil {
					t.Fatal(err)
				}
			}
			if _, ok, _ := server.bundles.TryRecv(); ok {
				t.Fatal("saved bundle before admission")
			}

			_, traceErr := os.Stat(trace)
			if action.DirectoryLaunch == isBare || action.ProjectDirectory == nil || *action.ProjectDirectory != directory || (isBare && !os.IsNotExist(traceErr)) || (!isBare && traceErr != nil) {
				t.Fatalf("wrong path interpretation: directory launch %v, path %v, Git trace %v", action.DirectoryLaunch, action.ProjectDirectory, traceErr)
			}
			c := controller.Controller{Config: *action.LaunchConfig, State: core.NewStateState()}
			options := controller.SessionLaunchOptions{WorkspaceID: core.DefaultWorkspaceID, ProjectDirectory: action.ProjectDirectory}
			bundleID := action.BundleID
			if !isBare {
				project, err := controller.PrepareLaunchProject(c.Config, []string{action.DiscoveredSource}, true)
				if err != nil {
					t.Fatal(err)
				}
				options.LaunchProject = project
				options.ProjectDirectory = nil
				c.Config = project.Config
				bundleID = project.BundleID
			}
			_, err = c.RegisterSessionReportingReview(action.ProfileID, bundleID, action.TargetID, "refused", options)
			refusal, ok := core.RefusalOf(err)
			if !ok {
				t.Fatalf("expected target refusal, got %v", err)
			}
			request.Reply.Send(ActionOutcomeRefused{Refusal: refusal})
			if got := response.Await(t); got.Code != http.StatusConflict || !strings.Contains(got.Body.String(), tc.want) {
				t.Fatalf("want 409 %q, got %d %s", tc.want, got.Code, got.Body)
			}
			fresh, err := core.ConfigLoad()
			if err != nil {
				t.Fatal(err)
			}
			durable, err := store.LoadState()
			if err != nil {
				t.Fatal(err)
			}
			catalog, err := store.ReadProjectCatalog()
			if err != nil {
				t.Fatal(err)
			}
			if len(fresh.Bundles) != 0 || len(catalog.Projects) != 0 || len(catalog.Locations) != 0 || durable.Sessions.Len() != 0 || c.State.Sessions.Len() != 0 {
				t.Fatal("refusal saved a project or session")
			}
		})
	}
}

func TestLocalProjectStartForwardsTheExactDirectoryWithoutDiscovery(t *testing.T) {
	app, server := apiApp(t, &FakeBackend{}, nil)
	for _, body := range []string{
		`{"local_project":true}`,
		`{"local_project":true,"bundle_id":"hel","project_directory":"/repo"}`,
	} {
		if got := startRequest(app, body); got.Code != http.StatusBadRequest || !strings.Contains(got.Body.String(), "local_project") {
			t.Fatalf("invalid local project: %d %s", got.Code, got.Body)
		}
	}

	dir := t.TempDir() // No Git remote to discover.
	body, err := core.SerdeJSON(map[string]any{"profile_id": "codex-1", "target_id": "podman", "project_directory": dir, "local_project": true})
	if err != nil {
		t.Fatal(err)
	}
	response, request := startSessionAwaitingAction(t, app, server, string(body))
	action := requireNewAction(t, request)
	if !action.DirectoryLaunch || action.DiscoveredSource != "" || action.BundleID != "" || action.ProjectDirectory == nil || *action.ProjectDirectory != dir {
		t.Error("expected an unbound local directory without a discovered remote")
	}
	request.Reply.Send(acceptedSession("s1"))
	if got := response.Await(t); got.Code != http.StatusCreated {
		t.Fatalf("start: %d %s", got.Code, got.Body)
	}
}

func TestLocalProjectStartRejectsUnknownWorkspaceBeforeDispatch(t *testing.T) {
	app, server := apiApp(t, &FakeBackend{}, nil)
	id, err := core.NewWorkspaceID()
	if err != nil {
		t.Fatal(err)
	}
	body, err := core.SerdeJSON(map[string]any{
		"profile_id": "codex-1", "target_id": "podman", "workspace_id": id,
		"project_directory": t.TempDir(), "local_project": true,
	})
	if err != nil {
		t.Fatal(err)
	}
	response := spawnRequest(func() *httptest.ResponseRecorder { return startRequest(app, string(body)) })
	deadline := time.Now().Add(within)
	for !response.Finished() {
		if bundle, ok, _ := server.bundles.TryRecv(); ok {
			t.Error("dispatched project creation for unknown workspace")
			bundle.Reply.Send(InnerOk[CreateBundleResponse, BundleFailure](CreateBundleResponse{BundleID: "hel"}))
		}
		if action, ok, _ := server.actions.TryRecv(); ok {
			t.Error("dispatched action for unknown workspace")
			action.Reply.Send(acceptedSession("s1"))
		}
		if time.Now().After(deadline) {
			t.Fatal("start did not answer")
		}
		time.Sleep(time.Millisecond)
	}
	if got := response.value; got.Code != http.StatusBadRequest || !strings.Contains(got.Body.String(), "unknown workspace") {
		t.Fatalf("want 400 unknown workspace, got %d %s", got.Code, got.Body)
	}
}
