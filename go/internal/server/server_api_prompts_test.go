// Port of the prompt and interrupt tests of mj-server/src/server/api/tests.rs.
//
// A Rust `#[tokio::test(start_paused = true)]` test runs here in a
// testing/synctest bubble: the clock is fake and advances only while every
// goroutine of the bubble is blocked, which is what tokio's paused clock does.
// The server, its backend and every channel the test uses are made inside the
// bubble.

package server

import (
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// promptHeaders are the headers of a JSON request with the API token.
func promptHeaders() map[string]string {
	headers := map[string]string{"Content-Type": "application/json"}
	for name, value := range apiBearer {
		headers[name] = value
	}
	return headers
}

func TestAPromptWaitingOnATransitionKeepsTheExistingReadinessDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		backend := &FakeBackend{}
		app, _ := apiApp(t, backend, func(snapshot *ViewerSnapshot) {
			lifecycleOwnsSession(ViewerOperationKindMove, core.SessionStateRunning)(snapshot)
			// A transition can be published before the operation is registered.
			firstSession(snapshot).Operation = nil
		})
		response := startViewerRequest(app, http.MethodPost, "/api/v1/sessions/session-1/prompt",
			promptHeaders(), `{"text":"keep this input"}`)
		select {
		case <-response:
			t.Fatal("the prompt answered before the readiness deadline")
		case <-time.After(59 * time.Second):
		}
		var answered bool
		select {
		case recorded := <-response:
			answered = true
			if recorded.Code != http.StatusConflict {
				t.Fatalf("status = %d, want 409: %s", recorded.Code, recorded.Body.String())
			}
			if !strings.Contains(recorded.Body.String(), "60 seconds") {
				t.Fatalf("body = %s", recorded.Body.String())
			}
		case <-time.After(2 * time.Second):
		}
		if !answered {
			t.Fatal("the existing readiness deadline still bounds the request")
		}
		if got := backend.prompts.Len(); got != 0 {
			t.Fatalf("%d prompts submitted", got)
		}
	})
}
