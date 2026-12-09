package client

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

type decisionRoundTripper func(*http.Request) (*http.Response, error)

func (f decisionRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestDecisionHTTPResponse(t *testing.T) {
	transport := decisionRoundTripper(func(r *http.Request) (*http.Response, error) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/sessions/session/decisions/dec_1/respond" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		var body map[string]string
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body["kind"] != "note" || body["note"] != "hello" {
			t.Errorf("body %v: %v", body, err)
		}
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"card":{"decision_id":"dec_1","session_id":"session","status":"answered","created_at_ms":1,"updated_at_ms":1,"headline":"Choose","options":[]},"duplicate":true}`))}, nil
	})
	c := &HttpDaemonClient{endpoint: newEndpointState("http://daemon", "test"), http: &http.Client{Transport: transport}}
	result, err := c.RespondDecision(t.Context(), "session", "dec_1", core.DecisionResponseKindNote, "", "hello")
	if err != nil || !result.Duplicate || result.Card.DecisionID != "dec_1" {
		t.Fatalf("response %#v: %v", result, err)
	}
}
