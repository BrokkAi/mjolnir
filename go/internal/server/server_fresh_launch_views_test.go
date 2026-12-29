package server

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

type launchBackend struct{ *FakeBackend }

func (launchBackend) PrepareMove(_ context.Context, selection core.MoveSelection, _ bool) (InnerResult[core.MovePreparation, *core.Refusal], error) {
	return InnerOk[core.MovePreparation, *core.Refusal](core.MovePreparation{Selection: selection}), nil
}

// The cache can lag a saved bundle (#3333), a session registration (#3367)
// or a settings change adding a profile and target (#3379).
// When that view cannot be read, they answer 503 with a fixed text and log
// the cause.
func TestLaunchRoutesReadTheCurrentViewNotTheCachedSnapshot(t *testing.T) {
	if !inIsolatedStore(t, t.Name()) {
		return
	}
	writeConfig(t, core.ConfigPath(), fmt.Sprintf("version = %d\n[profiles.fresh-profile]\nkind = \"codex\"\nhome = %q\n", core.ConfigVersion, t.TempDir()))
	phone := map[string]string{"Cookie": testViewerCookie(), "Content-Type": "application/json"}
	bearer := map[string]string{"Authorization": apiBearer["Authorization"], "Content-Type": "application/json"}
	const bundle = "fresh-bundle"
	const session = "fresh-session"
	const failure = "viewer-state-secret-failure"
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })

	for _, test := range []struct {
		name     string
		method   string
		target   string
		headers  map[string]string
		body     string
		listsNew func(t *testing.T, body string) bool
	}{
		{
			name:    "options",
			method:  http.MethodGet,
			target:  "/api/v1/options",
			headers: apiBearer,
			listsNew: func(t *testing.T, body string) bool {
				t.Helper()
				return strings.Contains(body, `"`+bundle+`"`)
			},
		},
		{
			name:    "session list",
			method:  http.MethodGet,
			target:  "/api/v1/sessions",
			headers: apiBearer,
			listsNew: func(t *testing.T, body string) bool {
				t.Helper()
				return strings.Contains(body, `"id":"`+session+`"`)
			},
		},
		{
			name:    "phone preflight",
			method:  http.MethodPost,
			target:  "/api/v1/preflight/new",
			headers: phone,
			body:    `{"profile_id":"codex-1","bundle_id":"` + bundle + `","target_id":"podman"}`,
		},
		{
			name:    "phone new action",
			method:  http.MethodPost,
			target:  "/api/v1/actions",
			headers: phone,
			body:    `{"action":"new","profile_id":"codex-1","bundle_id":"` + bundle + `","target_id":"podman"}`,
		},
		{name: "profile", method: http.MethodGet, target: "/api/v1/profiles/fresh-profile/config", headers: bearer},
		{name: "subagent", method: http.MethodGet, target: "/api/v1/profiles/fresh-profile/subagent-options", headers: bearer},
		{name: "start", method: http.MethodPost, target: "/api/v1/sessions", headers: bearer, body: `{"profile_id":"fresh-profile","target_id":"fresh-target","bundle_id":"fresh-bundle"}`},
		{name: "restore", method: http.MethodPost, target: "/api/v1/wiki/sessions/archive%2Fsession/restore", headers: phone, body: `{"profile_id":"fresh-profile","target_id":"fresh-target"}`},
		{name: "complete", method: http.MethodPost, target: "/api/v1/paths/complete", headers: phone, body: `{"target_id":"fresh-target","prefix":"/srv/"}`},
		{name: "preflight resume", method: http.MethodPost, target: "/api/v1/preflight/resume", headers: phone, body: `{"session_id":"session-1","target_id":"fresh-target"}`},
		{name: "prepare", method: http.MethodPost, target: "/api/v1/moves/prepare", headers: phone, body: `{"session_id":"session-1","target_template_id":"fresh-target","clear_resource_allocation":true}`},
		{name: "resume action", method: http.MethodPost, target: "/api/v1/actions", headers: phone, body: `{"action":"resume","queue":"start","session_id":"session-1","workspace_id":"id-of-existing","profile_id":"fresh-profile","target_id":"fresh-target"}`},
		{name: "move action", method: http.MethodPost, target: "/api/v1/actions", headers: phone, body: `{"action":"move","request":{"preparation":{"selection":{"session_id":"session-1","profile_id":"codex-1","target_template_id":"fresh-target","clear_resource_allocation":false,"additional_mounts":null,"resource_allocation":null},"source_profile_id":"codex-1","source_target_template_id":"podman","cross_harness":false,"active":false,"queued_commands":[],"fingerprint":"fingerprint","operation_id":"move-1"},"queue":null,"acknowledge_interruption":false}}`},
		{name: "quota", method: http.MethodPost, target: "/api/v1/actions", headers: phone, body: `{"action":"refresh-quota","profile_id":"fresh-profile"}`},
		{name: "resume", method: http.MethodPost, target: "/api/v1/sessions/session-1/resume", headers: bearer, body: `{"workspace_id":"id-of-existing","target_id":"fresh-target"}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			app := newPlainViewerApp(t)
			options := app.server.options
			stale := options.SnapshotRx.Borrow()
			fresh := sampleSnapshot()
			firstSession(&fresh).Capabilities.MoveSession = true
			profile := fresh.Profiles[0]
			profile.ID = "fresh-profile"
			fresh.Profiles = append(slices.Clone(fresh.Profiles), profile)
			target, err := requireLaunchableTarget(&fresh, "podman")
			if err != nil {
				t.Fatal(err)
			}
			newTarget := *target
			newTarget.ID = "fresh-target"
			fresh.Targets = append(slices.Clone(fresh.Targets), newTarget)
			added := fresh.Bundles[0]
			added.ID = bundle
			fresh.Bundles = append(slices.Clone(fresh.Bundles), added)
			created := *firstSession(&fresh)
			created.ID = session
			fresh.Sessions.Push(created)
			var viewErr error
			if test.target != "/api/v1/paths/complete" && !strings.Contains(test.target, "/preflight/") {
				options.SetSubagentBackend(launchBackend{&FakeBackend{}})
			}
			options.browser.Views = func(cursor *wiretypes.RuntimeCursor) (BrowserViews, error) {
				if viewErr != nil {
					return BrowserViews{}, viewErr
				}
				return BrowserViews{Cursor: wiretypes.RuntimeCursor{Incarnation: "test", Sequence: fresh.Revision}, Current: &fresh}, nil
			}
			handler := serve(options)
			if slices.ContainsFunc(stale.Bundles, func(b ViewerBundle) bool { return b.ID == bundle }) {
				t.Fatal("the cached snapshot already has the bundle")
			}

			// Answer whatever reaches the controller, so a request that passes
			// validation completes.
			go func() {
				for {
					call, ok := app.preflights.Recv(t.Context())
					if !ok {
						return
					}
					if call.resume != nil {
						call.resume.reply.Send(InnerOk[PreflightResume, PreflightFailure](PreflightResumeUnavailable{Detail: "controller reply"}))
					}
					if call.completePath != nil {
						call.completePath.reply.Send(InnerOk[core.PathCompletion, string](core.PathCompletion{}))
					}
					if call.newSession != nil {
						call.newSession.reply.Send(InnerOk[client.PreflightNew, PreflightFailure](client.PreflightNew{}))
					}
				}
			}()
			go func() {
				for {
					action, ok := app.actions.Recv(t.Context())
					if !ok {
						return
					}
					created := "created"
					action.Reply.Send(ActionOutcomeAccepted{ID: &created})
				}
			}()

			response := request(handler, test.method, test.target, test.headers, test.body)
			if response.Code != http.StatusOK && response.Code != http.StatusCreated && response.Code != http.StatusAccepted {
				t.Fatalf("with the current view: status = %d %s, want success", response.Code, response.Body)
			}
			if test.target == "/api/v1/preflight/resume" && !strings.Contains(response.Body.String(), "controller reply") {
				t.Fatalf("preflight refused: %s", response.Body)
			}
			if test.listsNew != nil && !test.listsNew(t, response.Body.String()) {
				t.Errorf("the answer does not list the bundle of the current view: %s", response.Body)
			}

			viewErr = errors.New(failure)
			logs.Reset()
			response = request(handler, test.method, test.target, test.headers, test.body)
			if response.Code != http.StatusServiceUnavailable {
				t.Fatalf("with an unreadable view: status = %d %s, want 503", response.Code, response.Body)
			}
			if strings.Contains(response.Body.String(), failure) {
				t.Errorf("the answer leaks the raw error: %s", response.Body)
			}
			if want := `{"error":"could not read viewer state"}`; strings.TrimSpace(response.Body.String()) != want {
				t.Errorf("body = %s, want %s", response.Body, want)
			}
			if text := logs.String(); !strings.Contains(text, "level=ERROR") || !strings.Contains(text, "could not read browser view") || !strings.Contains(text, failure) {
				t.Errorf("the failure was not logged at ERROR with its cause:\n%s", text)
			}
		})
	}
	// Both launch routes must keep file paths and parser diagnostics private.
	writeConfig(t, core.ConfigPath(), "invalid = [")
	options := newPlainViewerApp(t).server.options
	options.SetLaunchSource(func(context.Context) (SessionLaunch, error) {
		_, err := store.LoadConfig()
		return SessionLaunch{}, err
	})
	handler := serve(options)
	for _, route := range []struct {
		path    string
		headers map[string]string
		body    string
	}{
		{"/api/v1/sessions", bearer, `{"profile_id":"codex-1","target_id":"podman","bundle_id":"hel"}`},
		{"/api/v1/actions", phone, `{"action":"new","profile_id":"codex-1","target_id":"podman","bundle_id":"hel"}`},
	} {
		response := request(handler, http.MethodPost, route.path, route.headers, route.body)
		if response.Code != http.StatusConflict || strings.TrimSpace(response.Body.String()) != `{"error":"Could not read the saved configuration."}` {
			t.Errorf("%s with invalid configuration: %d %s", route.path, response.Code, response.Body)
		}
	}
}

// A settings change during profile discovery must never redirect a path
// between the controller and an SSH host.
func TestDirectoryStartRechecksTheTargetBeforeSavingAProject(t *testing.T) {
	testDirectoryAdmission(t, true)
}
