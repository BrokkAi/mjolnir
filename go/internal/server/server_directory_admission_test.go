package server

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

func TestDirectoryStartDoesNotSaveBeforeAdmission(t *testing.T) {
	repo := t.TempDir()
	for _, args := range [][]string{{"init", "--quiet"}, {"remote", "add", "origin", "https://gitlab.example/team/new-project.git"}} {
		cmd := core.NewCommandSpec("git", args)
		cmd.Cwd = &repo
		if result, err := (core.ProcessExecutor{}).Execute(&cmd); err != nil || result.Status != 0 {
			t.Fatalf("git %v: %v: %s", args, err, result.Stderr)
		}
	}
	body, err := core.SerdeJSON(map[string]string{"profile_id": "codex-1", "target_id": "podman", "project_directory": repo})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		status int
		reason string
	}{
		{"removed", http.StatusBadRequest, "unknown target"},
		{"bare", http.StatusCreated, ""},
		{"controller refusal", http.StatusUnprocessableEntity, "unavailable model"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, server := apiApp(t, &FakeBackend{}, nil)
			initial := server.options.SnapshotRx.Borrow()
			changed := sampleSnapshot()
			switch tc.name {
			case "removed":
				changed.Targets = slices.DeleteFunc(slices.Clone(changed.Targets), func(target ViewerTarget) bool { return target.ID == "podman" })
			case "bare":
				changed.Targets = slices.Clone(changed.Targets)
				for i := range changed.Targets {
					if changed.Targets[i].ID == "podman" {
						changed.Targets[i].RequiresProjectDirectory = true
					}
				}
			}
			// Git creates its trace at the first command during discovery. Publish
			// the settings change from then on, independent of view read counts.
			trace := filepath.Join(t.TempDir(), "git.trace")
			t.Setenv("GIT_TRACE", trace)
			server.options.browser.Views = func(*wiretypes.RuntimeCursor) (BrowserViews, error) {
				if _, err := os.Stat(trace); os.IsNotExist(err) {
					return BrowserViews{Current: &initial}, nil
				} else if err != nil {
					return BrowserViews{}, err
				}
				return BrowserViews{Current: &changed}, nil
			}
			app := serve(server.options)
			response := spawnRequest(func() *httptest.ResponseRecorder { return startRequest(app, string(body)) })
			deadline := time.Now().Add(within)
			for !response.Finished() {
				if bundle, ok, _ := server.bundles.TryRecv(); ok {
					t.Errorf("saved %q before admission", bundle.Source)
					bundle.Reply.Send(InnerOk[CreateBundleResponse, BundleFailure](CreateBundleResponse{BundleID: "hel"}))
				}
				if forwarded, ok, _ := server.actions.TryRecv(); ok {
					action := requireNewAction(t, forwarded)
					if tc.name == "bare" {
						if action.ProjectDirectory == nil || *action.ProjectDirectory != repo || action.BundleID != "" {
							t.Error("bare launch must keep the original directory without a bundle")
						}
						forwarded.Reply.Send(ActionOutcomeAccepted{ID: ptr("s1")})
					} else {
						forwarded.Reply.Send(ActionOutcomeRefused{Refusal: core.RefusalUnusable(tc.reason).WithCode(core.ChoiceUnavailableCode)})
					}
				}
				if time.Now().After(deadline) {
					t.Fatal("start did not answer")
				}
				time.Sleep(time.Millisecond)
			}
			if _, err := os.Stat(trace); err != nil {
				t.Fatalf("Git discovery: %v", err)
			}
			if got := response.value; got.Code != tc.status || !strings.Contains(got.Body.String(), tc.reason) {
				t.Fatalf("want %d %q, got %d %s", tc.status, tc.reason, got.Code, got.Body)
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
