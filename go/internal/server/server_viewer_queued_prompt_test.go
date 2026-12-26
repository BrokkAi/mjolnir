package server

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestViewerQueuedPromptKindWireParity(t *testing.T) {
	app := newViewerApp(t, nil, func(snapshot *ViewerSnapshot) {
		original, ok := snapshot.Sessions.Get("session-1")
		if !ok {
			t.Fatal("sample session missing")
		}
		session := *original
		session.Verdict.LiveDashboard = true
		session.QueuedPrompts = []ViewerQueuedPrompt{
			{ID: "prompt", Kind: core.QueuedCommandKindPrompt{}, Text: "hello", CreatedAt: "now"},
			{ID: "config", Kind: core.QueuedCommandKindSetConfig{Key: "model", Value: "example"}, Text: "configure", CreatedAt: "now"},
			{ID: "mode", Kind: core.QueuedCommandKindSetSessionMode{ModeID: "plan"}, Text: "/plan on", CreatedAt: "now"},
			{ID: "restore", Kind: core.QueuedCommandKindRestoreExecutionMode{}, Text: "/plan off", CreatedAt: "now"},
		}
		snapshot.Sessions.Rows.Insert("session-1", session)
	}, nil)
	cookie := loginCookie(t, app.handler)
	response := request(app.handler, http.MethodGet, "/api/v1/snapshot", cookieHeader(cookie), "")
	if response.Code != http.StatusOK {
		t.Fatalf("snapshot status %d: %s", response.Code, response.Body)
	}
	var wire struct {
		Sessions []struct {
			ID            string          `json:"id"`
			QueuedPrompts json.RawMessage `json:"queued_prompts"`
		} `json:"sessions"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &wire); err != nil {
		t.Fatal(err)
	}
	if len(wire.Sessions) != 1 || wire.Sessions[0].ID != "session-1" {
		t.Fatalf("snapshot rows: %s", response.Body)
	}
	queuedJSON := wire.Sessions[0].QueuedPrompts
	var entries []map[string]json.RawMessage
	if err := json.Unmarshal(queuedJSON, &entries); err != nil {
		t.Fatal(err)
	}
	if len(entries) != 4 {
		t.Fatalf("queued prompts: %s", queuedJSON)
	}
	if _, ok := entries[0]["kind"]; ok {
		t.Fatalf("prompt kind present: %s", entries[0]["kind"])
	}
	var config map[string]map[string]string
	if err := json.Unmarshal(entries[1]["kind"], &config); err != nil {
		t.Fatalf("config kind: %v", err)
	}
	if len(config) != 1 || config["set_config"]["key"] != "model" || config["set_config"]["value"] != "example" {
		t.Fatalf("config kind: %s", entries[1]["kind"])
	}
	if got := string(entries[2]["kind"]); got != `{"set_session_mode":{"mode_id":"plan"}}` {
		t.Fatalf("session mode kind: %s", got)
	}
	if got := string(entries[3]["kind"]); got != `"restore_execution_mode"` {
		t.Fatalf("restore execution mode kind: %s", got)
	}
	var decoded []ViewerQueuedPrompt
	if err := json.Unmarshal(queuedJSON, &decoded); err != nil {
		t.Fatalf("decode queued prompts: %v", err)
	}
	if len(decoded) != 4 || decoded[0].Kind == nil || !decoded[0].Kind.IsPrompt() {
		t.Fatalf("decoded prompts: %#v", decoded)
	}
	configKind, ok := decoded[1].Kind.(core.QueuedCommandKindSetConfig)
	if !ok || configKind.Key != "model" || configKind.Value != "example" {
		t.Fatalf("decoded config kind: %#v", decoded[1].Kind)
	}
	if mode, ok := decoded[2].Kind.(core.QueuedCommandKindSetSessionMode); !ok || mode.ModeID != "plan" {
		t.Fatalf("decoded session mode kind: %#v", decoded[2].Kind)
	}
	if _, ok := decoded[3].Kind.(core.QueuedCommandKindRestoreExecutionMode); !ok {
		t.Fatalf("decoded restore execution mode kind: %#v", decoded[3].Kind)
	}
}
