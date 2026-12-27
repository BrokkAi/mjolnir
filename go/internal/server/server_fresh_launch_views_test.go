package server

import (
	"bytes"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// The launch options, the new-session preflight, the New action's
// validation and the session list answer from the daemon's current view
// (BrowserSource.Views), not from the cached snapshot watch that a writer
// must have refreshed (#3333): a list right after a create shows the new
// session (#3367).
// When that view cannot be read, they answer 503 with a fixed text and log
// the cause.
func TestLaunchRoutesReadTheCurrentViewNotTheCachedSnapshot(t *testing.T) {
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
			headers: map[string]string{"Cookie": testViewerCookie(), "Content-Type": "application/json"},
			body:    `{"profile_id":"codex-1","bundle_id":"` + bundle + `","target_id":"podman"}`,
		},
		{
			name:    "phone new action",
			method:  http.MethodPost,
			target:  "/api/v1/actions",
			headers: map[string]string{"Cookie": testViewerCookie(), "Content-Type": "application/json"},
			body:    `{"action":"new","profile_id":"codex-1","bundle_id":"` + bundle + `","target_id":"podman"}`,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			// The cached snapshot lacks the bundle and the session; the
			// current view has them, or cannot be read.
			stale := sampleSnapshot()
			fresh := sampleSnapshot()
			added := fresh.Bundles[0]
			added.ID = bundle
			fresh.Bundles = append(slices.Clone(fresh.Bundles), added)
			created := *firstSession(&fresh)
			created.ID = session
			fresh.Sessions.Push(created)
			var viewErr error
			app := newPlainViewerApp(t)
			options := app.server.options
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
			if response.Code != http.StatusOK && response.Code != http.StatusAccepted {
				t.Fatalf("with the bundle in the current view: status = %d %s, want success", response.Code, response.Body)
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
}
