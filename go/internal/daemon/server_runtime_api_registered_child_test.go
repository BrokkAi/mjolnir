package daemon

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/server"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// Hard-won: cdb6971bc: a registered child without an attached relay was misrouted as unmanaged.
func TestSendToRegisteredChildBeforeAttachmentQueuesMailboxWithoutATurn(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	manager, err := sessionruntime.SpawnSessionManager(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	registration, err := manager.Control.RegisterStartingBlocking("child-1")
	if err != nil {
		t.Fatal(err)
	}
	storeParentAndChild(t, "child-1")
	if err := registration.Publish(); err != nil {
		t.Fatal(err)
	}
	handle, err := manager.Control.Client().FindSession(t.Context(), "child-1")
	if err != nil || handle != nil {
		t.Fatalf("attached session = %#v, %v", handle, err)
	}
	backend := NewApiBackend(manager.Control.Client(), func(string) (core.SessionState, bool) { return core.SessionStateRunning, true }, newParkingTestExports(core.SessionStateRunning, nil, true))
	request := core.SubagentToolRequest{RequestID: "before-attachment", CreatedAtMs: 1, Action: core.SubagentToolActionSendMessage{ChildSessionID: "child-1", Message: "queued during startup"}}
	for range 2 {
		delivery, err := backend.deliverSubagentInput(t.Context(), "child-1", "queued during startup", &request, core.PeerEvidenceFromMailbox(false))
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := delivery.(subagentInputDeliveryMailbox); !ok {
			t.Fatalf("delivery = %#v", delivery)
		}
	}
	pending, err := store.PendingMailboxEvents(10)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 1 || !strings.Contains(pending[0].EventJSON, "queued during startup") {
		t.Fatalf("pending = %#v", pending)
	}
	_, found, err := store.LoadPromptAcceptance("child-1", core.GeneratedPromptSubagentInputID(request.RequestID))
	if err != nil || found {
		t.Fatalf("prompt acceptance = %v, %v", found, err)
	}
	title := "Child Worker"
	response := server.SessionMessageResponse{SessionID: "child-1", SessionTitle: &title, Via: "mailbox", ManagedChild: true}
	result := func() map[string]any {
		t.Helper()
		value, err := subagentMessageResult(t.Context(), response, request.RequestID)
		if err != nil {
			t.Fatal(err)
		}
		encoded, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		var decoded map[string]any
		if err := json.Unmarshal(encoded, &decoded); err != nil {
			t.Fatal(err)
		}
		return decoded
	}
	queued := result()
	if queued["status"] != "queued" || queued["event_key"] != "subagent-message-before-attachment" {
		t.Fatalf("queued = %v", queued)
	}
	started, err := store.BeginMailboxAttempt("subagent-message-before-attachment", "delivery-command", "test-attempt")
	if err != nil || !started {
		t.Fatalf("begin = %v, %v", started, err)
	}
	if v := result(); v["status"] != "queued" {
		t.Fatalf("in-flight = %v", v)
	}
	if err := store.MarkMailboxEventFailed("subagent-message-before-attachment", "recipient unavailable"); err != nil {
		t.Fatal(err)
	}
	uncertain := result()
	note, ok := uncertain["note"].(string)
	if uncertain["status"] != "uncertain" || !ok || !strings.Contains(note, "recipient unavailable") {
		t.Fatalf("uncertain = %v", uncertain)
	}
	if err := store.MarkMailboxEventAcceptedForAttempt("subagent-message-before-attachment", "delivery-command", 9, "test-attempt"); err != nil {
		t.Fatal(err)
	}
	accepted := result()
	if accepted["status"] != "accepted" || accepted["event_key"] != queued["event_key"] || accepted["session_title"] != title {
		t.Fatalf("accepted = %v", accepted)
	}
	conn, err := store.OpenConnection(store.DatabasePath())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(`INSERT INTO mailbox_delivery_state(session_id,event_key,updated_at_ms,discarded_reason) VALUES ('child-1',?1,1,?2)`, queued["event_key"], store.MailboxClearedReason); err != nil {
		t.Fatal(err)
	}
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := subagentMessageResult(t.Context(), response, request.RequestID); err == nil || !strings.Contains(err.Error(), "message was discarded by /clear") {
		t.Fatalf("discard error = %v", err)
	}
	wire, err := json.Marshal(response)
	if err != nil {
		t.Fatal(err)
	}
	var object map[string]any
	if err := json.Unmarshal(wire, &object); err != nil {
		t.Fatal(err)
	}
	if _, present := object["session_title"]; present {
		t.Fatalf("HTTP wire response unexpectedly included session_title: %v", object)
	}
	for _, field := range []string{"event_key", "session_title"} {
		bad := map[string]any{}
		for k, v := range object {
			bad[k] = v
		}
		bad[field] = "unexpected"
		encoded, err := json.Marshal(bad)
		if err != nil {
			t.Fatal(err)
		}
		var decoded server.SessionMessageResponse
		if err := json.Unmarshal(encoded, &decoded); err == nil {
			t.Fatalf("unexpected %s decoded", field)
		}
	}
	if err := manager.Shutdown.Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}
}
