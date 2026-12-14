package client

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestHistoryClientSendsRawArgumentsAndDetailQuery(t *testing.T) {
	type call struct {
		method, uri, body string
	}
	var calls []call
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		calls = append(calls, call{method: r.Method, uri: r.RequestURI, body: string(body)})
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"session_id":"s","ok":true}`)
	}))
	t.Cleanup(server.Close)
	api, err := NewHttpDaemonClient(server.URL, "token")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	begin := int64(-1)
	role := "dialogue"
	search, err := api.HistorySearch(ctx, core.HistoryQuerySearchHistory{Query: "needle", Limit: 3})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := api.HistoryRead(ctx, core.HistoryQueryReadSession{SessionID: "s", SliceBegin: &begin, Role: &role}); err != nil {
		t.Fatal(err)
	}
	if _, err := api.HistoryActions(ctx, core.HistoryQueryQueryActions{FailedOnly: true, Limit: 4}); err != nil {
		t.Fatal(err)
	}
	limit := uint64(128)
	if _, err := api.HistoryAction(ctx, "action/one ?", true, true, &limit); err != nil {
		t.Fatal(err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(search, &decoded); err != nil || decoded["ok"] != true {
		t.Fatalf("raw result %s: %v", search, err)
	}
	if len(calls) != 4 {
		t.Fatalf("calls %#v", calls)
	}
	for i, path := range []string{"/api/v1/history/search", "/api/v1/history/read", "/api/v1/history/actions"} {
		if calls[i].method != http.MethodPost || calls[i].uri != path {
			t.Errorf("call %d: %#v", i, calls[i])
		}
		var body map[string]any
		if err := json.Unmarshal([]byte(calls[i].body), &body); err != nil {
			t.Fatal(err)
		}
		if _, envelope := body["tool"]; envelope {
			t.Errorf("call %d sent relay envelope: %s", i, calls[i].body)
		}
		if _, envelope := body["arguments"]; envelope {
			t.Errorf("call %d sent relay envelope: %s", i, calls[i].body)
		}
	}
	if !strings.Contains(calls[0].body, `"query":"needle"`) || !strings.Contains(calls[1].body, `"slice_begin":-1`) || !strings.Contains(calls[2].body, `"failed_only":true`) {
		t.Fatalf("argument bodies %#v", calls)
	}
	if calls[3].method != http.MethodGet || !strings.HasPrefix(calls[3].uri, "/api/v1/history/actions/action%2Fone%20%3F?") || !strings.Contains(calls[3].uri, "include_input=true") || !strings.Contains(calls[3].uri, "include_output=true") || !strings.Contains(calls[3].uri, "output_limit=128") {
		t.Fatalf("detail call %#v", calls[3])
	}
}
