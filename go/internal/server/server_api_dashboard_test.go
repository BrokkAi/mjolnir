// Port of the tests of mj-server/src/server/api/tests.rs that exercise the
// workspace, dashboard and terminal operation routes (api/workspaces.rs,
// api/dashboard.rs, api/terminal_operations.rs and its modules).

package server

import (
	"encoding/json"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func TestRenameWorkspaceRefusesAStaleWorkspaceAsPrecondition(t *testing.T) {
	if !inIsolatedStore(t, "TestRenameWorkspaceRefusesAStaleWorkspaceAsPrecondition") {
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer func() {
		if err := writer.Shutdown(); err != nil {
			t.Error(err)
		}
	}()
	workspace, err := store.CreateWorkspace("Before")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.CloseWorkspace(workspace.ID); err != nil {
		t.Fatal(err)
	}
	app, _ := apiApp(t, &FakeBackend{}, nil)
	response := request(app, http.MethodPatch, "/api/v1/workspaces/"+workspace.ID, jsonAPIHeaders, `{"name":"After"}`)
	if response.Code != http.StatusConflict || !strings.Contains(response.Body.String(), "This workspace no longer exists.") {
		t.Fatalf("renaming a deleted workspace: status = %d: %s", response.Code, response.Body.String())
	}
}

func TestViewerCookieReachesProfileQueryBackend(t *testing.T) {
	app, _ := apiApp(t, &FakeBackend{profileBackend: true}, nil)
	cookie := loginCookie(t, app)
	for _, route := range []struct {
		method, target, body string
		expected             string
	}{
		{http.MethodGet, "/api/v1/profiles/providers", "", `{"providers":{"codex-1":"OpenAI"}}`},
		{http.MethodPost, "/api/v1/profiles/select", `{"provider":"OpenAI","profile_id":null,"target_template_id":null}`, `"codex-1"`},
	} {
		headers := map[string]string{"Cookie": cookie}
		if route.body != "" {
			headers["Content-Type"] = "application/json"
		}
		response := request(app, route.method, route.target, headers, route.body)
		if response.Code != http.StatusOK {
			t.Fatalf("%s: status = %d: %s", route.target, response.Code, response.Body.String())
		}
		var body map[string]json.RawMessage
		if json.Unmarshal(response.Body.Bytes(), &body) == nil {
			if raw, ok := body["providers"]; ok {
				var providers map[string]json.RawMessage
				if err := json.Unmarshal(raw, &providers); err != nil {
					t.Fatal(err)
				}
				provider, err := core.UnmarshalQuotaProviderJSON(providers["codex-1"])
				if err != nil {
					t.Fatal(err)
				}
				if _, isOpenAI := provider.(core.QuotaProviderOpenAI); !isOpenAI {
					t.Fatalf("codex-1 = %#v", provider)
				}
			}
		}
		requireJSONEqual(t, response.Body.String(), route.expected)
	}
}

func TestViewerProviderSelectionForMoveChecksSession(t *testing.T) {
	app, _ := apiApp(t, &FakeBackend{profileBackend: true}, func(snapshot *ViewerSnapshot) {
		snapshot.Sessions.Rows.GetMut("session-1").Capabilities.MoveSession = true
		// A retained checkpoint alone does not permit a Move; the capability does.
		busy := core.DeepClone(*snapshot.Sessions.Rows.GetShared("session-1"))
		busy.ID = "busy"
		busy.Capabilities.MoveSession = false
		busy.MoveRecovery = &sessiontypes.ViewerMoveRecovery{CheckpointRetained: true}
		snapshot.Sessions.Rows.Insert("busy", busy)
	})
	cookie := loginCookie(t, app)
	for _, tc := range []struct {
		id     string
		status int
	}{
		{"session-1", http.StatusOK},
		{"busy", http.StatusConflict},
		{"missing", http.StatusNotFound},
		{"../bad", http.StatusBadRequest},
	} {
		body := `{"provider":"OpenAI","profile_id":null,"target_template_id":null,"move_session_id":` + strconv.Quote(tc.id) + `}`
		response := request(app, http.MethodPost, "/api/v1/profiles/select", map[string]string{"Cookie": cookie, "Content-Type": "application/json"}, body)
		if response.Code != tc.status {
			t.Fatalf("session %q: status = %d, want %d: %s", tc.id, response.Code, tc.status, response.Body.String())
		}
	}
}

func TestTerminalDraftAndReceiptRoutesRejectBrowserAndExternalBearerAuth(t *testing.T) {
	server := apiOptionsWithClientState(t, &FakeBackend{}, nil, absentPreferencesPath(t), nil)
	server.options.SetLoopbackToken("terminal-token")
	app := serve(server.options)
	cookie := loginCookie(t, app)
	for _, route := range []struct{ method, path, body string }{
		{"GET", "/api/v1/workspaces/drafts", ""},
		{"GET", "/api/v1/drafts/missing", ""},
		{"POST", "/api/v1/workspaces/sample/drafts/discard", `{"draft_id":null}`},
		{"PUT", "/api/v1/sessions/session-1/terminal-draft", `{"client_id":"terminal","owner_pid":42,"revision":1,"draft":{"text":"private"}}`},
		{"POST", "/api/v1/sessions/session-1/read-receipt", `{"client_id":"terminal","workspace_id":"sample","through":0}`},
	} {
		for _, credential := range []map[string]string{
			{"Authorization": "Bearer test-api-token"},
			{"Cookie": cookie},
		} {
			headers := map[string]string{"Content-Type": "application/json"}
			for name, value := range credential {
				headers[name] = value
			}
			response := request(app, route.method, route.path, headers, route.body)
			if response.Code != http.StatusForbidden {
				t.Fatalf("%s %s with %v: status = %d, want 403", route.method, route.path, credential, response.Code)
			}
		}
	}
}

func TestWorkspaceAndProjectMutationsRefuseUpgradeDraining(t *testing.T) {
	backend := &FakeBackend{}
	app, server := apiApp(t, backend, nil)
	backend.gate().BeginDraining()
	for _, route := range []struct{ method, path, body string }{
		{"POST", "/api/v1/workspaces", `{"name":"After"}`},
		{"PATCH", "/api/v1/workspaces/sample", `{"name":"After"}`},
		{"POST", "/api/v1/workspaces/sample/touch", ""},
		{"POST", "/api/v1/workspaces/sample/close", ""},
		{"POST", "/api/v1/bundles", `{"source":"owner/repo"}`},
		{"DELETE", "/api/v1/bundles/sample", ""},
		{"POST", "/api/v1/projects/create", `{"repository":"fresh"}`},
		{"POST", "/api/v1/git-identity", `{"name":"A User","email":"a@example.com"}`},
	} {
		response := request(app, route.method, route.path, jsonAPIHeaders, route.body)
		if response.Code != http.StatusServiceUnavailable {
			t.Fatalf("%s %s: status = %d, want 503: %s", route.method, route.path, response.Code, response.Body.String())
		}
	}
	if call, ok, _ := server.bundles.TryRecv(); ok {
		t.Fatalf("a refused bundle reached the backend: %+v", call)
	}
}

func TestDashboardRoutesEnforceTerminalAuthAndMutationsRefuseDrain(t *testing.T) {
	backend := &FakeBackend{}
	server := apiOptionsWithClientState(t, backend, nil, absentPreferencesPath(t), nil)
	server.options.SetLoopbackToken("dashboard-test-token")
	app := serve(server.options)
	cookie := loginCookie(t, app)
	cursor := `{"cursor":{"incarnation":"test","sequence":0,"alert_sequence":0,"subagent_parents":[]}}`
	terminalRoutes := []struct {
		method, path, body string
		checksAdmission    bool
	}{
		{"POST", "/sessions/session-1/interrupt-all", "", true},
		{"POST", "/sessions/session-1/commands", `{"command_id":"id","command":{"type":"clear_queued_prompts"}}`, true},
		{"POST", "/sessions/session-1/startup-prompts", `{"command_id":"id","text":"text","prompt":[],"encoded_draft":"text"}`, true},
		{"DELETE", "/sessions/session-1/startup-prompts/id", "", true},
		{"POST", "/sessions/session-1/startup-prompts/outcomes", `{"command_ids":["id"]}`, false},
		{"POST", "/sessions/session-1/elicitations/elicitation-1/respond", `{"action":"cancel"}`, true},
		{"POST", "/sessions/session-1/sync", "", true},
		{"POST", "/sessions/session-1/abandoned-prompts", `{"bundle_id":"id","text":"draft"}`, true},
		{"POST", "/sessions/lifecycle/start", `{"operation":"force_destroy","options":{"session_id":"session-1"}}`, false},
		{"POST", "/sessions/lifecycle/wait", `{"session_id":"session-1","operation_id":"id"}`, false},
		{"POST", "/sessions/session-1/create/wait", "", false},
		{"POST", "/sessions/session-1/lifecycle/suspend-preflight", `{"dry_run":true,"without_checkpoint":false}`, false},
		{"POST", "/sessions/session-1/lifecycle/cancel", "", false},
		{"POST", "/sessions/import", "", false},
		{"GET", "/audio/transcription-available?preferred_profile=codex", "", false},
		{"POST", "/audio/transcribe?preferred_profile=codex", "", false},
		{"POST", "/dashboard/startup", `{"client_id":"term","workspace_id":"default"}`, false},
		{"POST", "/workspaces/layouts", `{"workspace_ids":["default"]}`, false},
		{"GET", "/sessions/stored-metadata", "", false},
		{"GET", "/sessions/session-1/stored-projection-tail?items=5", "", false},
		{"GET", "/sessions/session-1/stored-items/item-1", "", false},
		{"GET", "/sessions/session-1/stored-agent-message?through=12", "", false},
		{"GET", "/sessions/session-1/stored-summary", "", false},
		{"POST", "/sessions/session-1/tail", cursor, false},
		{"GET", "/sessions/resume-candidates", "", false},
		{"GET", "/sessions/session-1/record", "", false},
		{"GET", "/workspaces/default/go-startup?last_session_id=session-1", "", false},
		{"GET", "/sessions/text-search?q=text", "", false},
		{"GET", "/sessions/session-1/native-agents/child/history?full=true&before_position=12&before_id=item-1", "", false},
		{"POST", "/terminal-clients/term/attach", "", true},
		{"POST", "/terminal-clients/term/detach", "", true},
		{"PUT", "/ui/sidebar-size", `{"size":"standard"}`, true},
		{"PUT", "/workspaces/default/pane-sizes", `{"sizes":{"sessions":"standard","targets":"standard","quota":"standard"}}`, true},
		{"PUT", "/workspaces/default/layout", `{"layout":{"root":{"kind":"pane","id":1},"focus":1,"sessions":{}}}`, true},
		// Container settings admits the save in the runtime after validation.
		{"PUT", "/sessions/session-1/container-settings", `{"resource_allocation":null,"mounts":[],"forgotten_mount_sources":[]}`, false},
	}
	send := func(method, path, body, header, value string) (int, map[string]any) {
		response := request(app, method, "/api/v1"+path, map[string]string{header: value, "Content-Type": "application/json"}, body)
		var decoded map[string]any
		_ = json.Unmarshal(response.Body.Bytes(), &decoded)
		return response.Code, decoded
	}
	backend.gate().BeginDraining()
	for _, route := range terminalRoutes {
		for _, credential := range [][2]string{
			{"Authorization", "Bearer test-api-token"},
			{"Cookie", cookie},
		} {
			if status, _ := send(route.method, route.path, route.body, credential[0], credential[1]); status != http.StatusForbidden {
				t.Fatalf("%s %s with %s: status = %d, want 403", route.method, route.path, credential[0], status)
			}
		}
		if route.checksAdmission {
			status, body := send(route.method, route.path, route.body, "Authorization", "Bearer dashboard-test-token")
			if status != http.StatusServiceUnavailable {
				t.Fatalf("%s %s: status = %d, want 503", route.method, route.path, status)
			}
			if body["code"] != "daemon_handoff" {
				t.Fatalf("%s %s: code = %v", route.method, route.path, body["code"])
			}
		}
	}
	for _, route := range []struct{ method, path, body string }{
		{"POST", "/sessions/session-1/notifications/dismiss", `{"target":{"read_through":12}}`},
		{"PUT", "/operator/away", `{"away":true}`},
		{"PUT", "/sessions/session-1/title", `{"title":"renamed"}`},
		{"PUT", "/sessions/session-1/notifications-ignored", `{"ignored":true}`},
		{"PUT", "/sessions/session-1/workspace", `{"workspace_id":"default"}`},
	} {
		status, body := send(route.method, route.path, route.body, "Authorization", "Bearer test-api-token")
		if status != http.StatusServiceUnavailable {
			t.Fatalf("%s %s: status = %d, want 503", route.method, route.path, status)
		}
		if body["code"] != "daemon_handoff" {
			t.Fatalf("%s %s: code = %v", route.method, route.path, body["code"])
		}
	}
}

func TestCancelMoveReadsBodyWithoutContentTypeAndRejectsUnreadableJSON(t *testing.T) {
	backend := &FakeBackend{profileBackend: true}
	server := apiOptionsWithClientState(t, backend, nil, absentPreferencesPath(t), nil)
	server.options.SetLoopbackToken("terminal-token")
	app := serve(server.options)
	terminal := map[string]string{"Authorization": "Bearer terminal-token"}

	// JSON body without Content-Type must still deliver operation_id instead
	// of silently dropping it to None.
	response := request(app, http.MethodPost, "/api/v1/sessions/session-1/move/cancel", terminal, `{"operation_id":"move-old"}`)
	if response.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want 204: %s", response.Code, response.Body.String())
	}

	// Empty body selects omitted operation_id.
	response = request(app, http.MethodPost, "/api/v1/sessions/session-1/move/cancel", terminal, "")
	if response.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want 204: %s", response.Code, response.Body.String())
	}

	// Unreadable JSON and unknown fields must fail 400 rather than cancelling
	// whichever Move happens to be current.
	for _, badBody := range []string{"not-json", `{"operationId":"move-old"}`} {
		response := request(app, http.MethodPost, "/api/v1/sessions/session-1/move/cancel", terminal, badBody)
		if response.Code != http.StatusBadRequest {
			t.Fatalf("%s: status = %d, want 400", badBody, response.Code)
		}
	}

	moveOld := "move-old"
	want := []profileBackendCancelMove{
		{sessionID: "session-1", operationID: &moveOld},
		{sessionID: "session-1", operationID: nil},
	}
	if got := backend.profile().recordedCancelMoves(); !reflect.DeepEqual(got, want) {
		t.Fatalf("cancelled moves = %+v, want %+v", got, want)
	}
}

func TestQuotaPreferredEndpointDispatchesProfileAndFlagToSetupBackend(t *testing.T) {
	backend := &FakeBackend{profileBackend: true}
	server := apiOptionsWithClientState(t, backend, nil, absentPreferencesPath(t), nil)
	server.options.SetLoopbackToken("terminal-token")
	app := serve(server.options)
	for _, preferred := range []bool{true, false} {
		body := `{"profile_id":"codex","preferred":` + map[bool]string{true: "true", false: "false"}[preferred] + `}`
		response := postJSON(app, "/api/v1/terminal/quota/preferred", map[string]string{"Authorization": "Bearer terminal-token"}, body)
		if response.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200: %s", response.Code, response.Body.String())
		}
		if got := strings.TrimSpace(response.Body.String()); got != "null" {
			t.Fatalf("body = %s, want null", got)
		}
	}
	want := []profileBackendPreferredProfile{{profile: "codex", preferred: true}, {profile: "codex", preferred: false}}
	if got := backend.profile().recordedPreferredProfiles(); !reflect.DeepEqual(got, want) {
		t.Fatalf("preferred profiles = %+v, want %+v", got, want)
	}
}

// The desktop app signs in on its own computer without the six-digit code:
// the loopback credential earns a viewer cookie, which then opens what only a
// signed-in viewer may open (here Settings). Nothing weaker earns one: not an
// agent's API token, not another viewer's cookie, and not no credential.
func TestTheLoopbackCredentialAloneEarnsAViewerSession(t *testing.T) {
	server := apiOptionsWithClientState(t, &FakeBackend{}, nil, absentPreferencesPath(t), nil)
	server.options.SetLoopbackToken("terminal-token")
	app := serve(server.options)
	viewer := loginCookie(t, app)
	for _, refused := range []map[string]string{
		{"Authorization": "Bearer test-api-token"},
		{"Cookie": viewer},
		{},
	} {
		response := request(app, http.MethodPost, "/api/v1/terminal/viewer-session", refused, "")
		if response.Code < 400 {
			t.Fatalf("with %v: status = %d, want a refusal", refused, response.Code)
		}
		// A viewer's own cookie is renewed on any authenticated request; that
		// is the same viewer, not a new one.
		issued, _, _ := strings.Cut(response.Header().Get("Set-Cookie"), ";")
		if viewerID := func(cookie string) string { id, _, _ := strings.Cut(cookie, "."); return id }; issued != "" && viewerID(issued) != viewerID(refused["Cookie"]) {
			t.Fatalf("with %v: a refused request was given viewer cookie %q", refused, issued)
		}
	}
	response := request(app, http.MethodPost, "/api/v1/terminal/viewer-session", map[string]string{"Authorization": "Bearer terminal-token"}, "")
	if response.Code != http.StatusNoContent {
		t.Fatalf("status = %d: %s", response.Code, response.Body.String())
	}
	cookie, _, _ := strings.Cut(response.Header().Get("Set-Cookie"), ";")
	if cookie == "" {
		t.Fatal("no session cookie")
	}
	if settings := request(app, http.MethodGet, "/api/v1/settings", map[string]string{"Cookie": cookie}, ""); settings.Code == http.StatusUnauthorized || settings.Code == http.StatusForbidden {
		t.Fatalf("the issued cookie did not open Settings: %d %s", settings.Code, settings.Body.String())
	}
	if settings := request(app, http.MethodGet, "/api/v1/settings", map[string]string{"Authorization": "Bearer terminal-token"}, ""); settings.Code != http.StatusUnauthorized {
		t.Fatalf("Settings without a cookie answered %d, want 401: the control is not testing the cookie", settings.Code)
	}
}
