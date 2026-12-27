// Request bodies the Rust serde decoders refuse and the Go decoders once
// accepted: an unknown ResumeQueueDisposition, a null Vec, and a Move or
// container upgrade request without its required members. A refused request
// never reaches the backend or the controller.

package server

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestValidationParityRefusedBodiesNeverReachTheBackend(t *testing.T) {
	recorded := &dashboardRecorder{profileBackend: &profileBackend{}}
	backend := &FakeBackend{dashboardBackend: recorded}
	server := apiOptionsWithClientState(t, backend, nil, absentPreferencesPath(t), nil)
	server.options.SetLoopbackToken("terminal-token")
	app := serve(server.options)
	terminal := map[string]string{"Authorization": "Bearer terminal-token", "Content-Type": "application/json"}
	for _, route := range []struct {
		method, path, body string
		status             int
	}{
		// forgotten_mount_sources is a Vec: serde refuses a null, accepts [].
		{"PUT", "/sessions/session-1/container-settings", `{"resource_allocation":null,"mounts":[],"forgotten_mount_sources":null}`, 422},
		{"PUT", "/sessions/session-1/container-settings", `{"mounts":[],"forgotten_mount_sources":[],"mount_history":[]}`, 422},
		{"PUT", "/sessions/session-1/container-settings", `{"resource_allocation":null,"mounts":null,"forgotten_mount_sources":[]}`, 422},
		{"PUT", "/sessions/session-1/container-settings", `{"resource_allocation":null,"mounts":[]}`, 422},
		// MoveSessionRequest requires preparation and acknowledge_interruption.
		{"POST", "/sessions/session-1/lifecycle/move", `{}`, 422},
		{"POST", "/sessions/session-1/lifecycle/move", `{"preparation":null,"acknowledge_interruption":false}`, 422},
	} {
		response := request(app, route.method, "/api/v1"+route.path, terminal, route.body)
		if response.Code != route.status {
			t.Errorf("%s %s %s: status = %d, want %d: %s", route.method, route.path, route.body, response.Code, route.status, response.Body.String())
		}
	}
	if calls := recorded.calls.All(); len(calls) != 0 {
		t.Fatalf("refused requests reached the backend: %v", calls)
	}
}

func TestValidationParityResumeQueueMustBeStartOrDiscard(t *testing.T) {
	for _, body := range []string{`{"queue":"bogus"}`, `{"queue":""}`, `{"queue":123}`} {
		app, server := apiApp(t, backendHoldingTheSessionWorkspace(), makeStopped)
		done := startViewerRequest(app, http.MethodPost, "/api/v1/sessions/session-1/resume",
			map[string]string{"Authorization": apiBearer["Authorization"], "Content-Type": "application/json"}, body)
		var response *httptest.ResponseRecorder
		select {
		case response = <-done:
		case <-time.After(3 * time.Second):
			action, ok, _ := server.actions.TryRecv()
			t.Errorf("resume %s: the request was accepted and is waiting for the controller (%v %#v)", body, ok, action.Action)
			continue
		}
		if response.Code != http.StatusUnprocessableEntity {
			t.Errorf("resume %s: status = %d, want 422: %s", body, response.Code, response.Body.String())
		}
		if action, ok, _ := server.actions.TryRecv(); ok {
			t.Errorf("resume %s: a refused queue reached the controller: %#v", body, action.Action)
		}
	}
}

func TestValidationParityActionsRefuseBadResumeMoveAndUpgradeBodies(t *testing.T) {
	for _, body := range []string{
		`{"action":"resume","session_id":"session-1","workspace_id":"default","profile_id":"p","target_id":"t","queue":"bogus"}`,
		`{"action":"resume","session_id":"session-1","workspace_id":"default","profile_id":"p","target_id":"t","queue":null}`,
		`{"action":"move","request":{}}`,
		`{"action":"upgrade-container","request":{}}`,
	} {
		app, server := apiApp(t, backendHoldingTheSessionWorkspace(), makeStopped)
		response := postJSON(app, "/api/v1/actions", apiBearer, body)
		if response.Code != http.StatusBadRequest {
			t.Errorf("%s: status = %d, want 400: %s", body, response.Code, response.Body.String())
		}
		if action, ok, _ := server.actions.TryRecv(); ok {
			t.Errorf("%s: a refused action reached the controller: %#v", body, action.Action)
		}
	}
}
