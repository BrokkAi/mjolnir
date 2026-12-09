package daemon

import (
	"encoding/json"
	"fmt"
	"reflect"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func TestQueuedInputIsVisibleThroughWaitAndListAgents(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	storeParentAndChild(t, "child-1")
	for _, spec := range []struct {
		id       string
		accepted bool
	}{{"pending-message", false}, {"delivered-message", true}} {
		at := uint64(1)
		if spec.accepted {
			at = 2
		}
		key := "subagent-message-" + spec.id
		event := core.MailboxEvent{Key: key, Source: "parent", Wake: true, CreatedAtMs: at, Body: core.MailboxEventBodyParentMessage{Text: "message " + spec.id}}
		encoded, err := json.Marshal(event)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.EnqueueMailboxEvent(key, "child-1", string(encoded), true, true); err != nil {
			t.Fatal(err)
		}
		if spec.accepted {
			recordMailboxReceipt(t, key, "mailbox-delivered", 12)
		}
	}
	conversation := core.MaterializedSessionEmpty("child-1")
	conversation.AppliedEventOrdinal = 9
	conversation.AppliedEventDigest = fmt.Sprintf("%064x", 9)
	old := finishedTurnOutcome("old-turn")
	conversation.LastTurnOutcome = &old
	if err := store.SaveMaterializedSession(&conversation); err != nil {
		t.Fatal(err)
	}
	if _, err := store.RecordSubagentHandback("child-1", &core.SubagentHandback{CommandID: "old-turn", Message: "old result", RecordedAtMs: 1}); err != nil {
		t.Fatal(err)
	}
	wake := finishedTurnOutcome("mailbox-wake-12345678")
	wake.CompletedOrdinal = 13
	wake.Outcome = core.TurnOutcomeKindCompleted{StopReason: core.PromptUnansweredStopReason}
	raw, err := json.Marshal(map[string]any{"raw_outcome": wake})
	if err != nil {
		t.Fatal(err)
	}
	conn, err := store.OpenConnection(store.DatabasePath())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(`INSERT INTO session_turn_usage VALUES ('child-1',?1,?2,?3,?4)`, wake.CommandID, wake.CompletedOrdinal, wake.TurnStartPosition, string(raw)); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"subagent-message-A", "subagent-message-B", "subagent-message-C"} {
		if _, err := conn.Exec(`INSERT INTO mailbox_delivery_state(session_id,event_key,from_parent,delivery_path,carrier_command_id,updated_at_ms) VALUES ('child-1',?1,1,'wake','mailbox-wake-12345678',1)`, key); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 4; i++ {
		if _, err := conn.Exec(`INSERT INTO mailbox_delivery_state(session_id,event_key,from_parent,delivery_path,explicitly_acknowledged,updated_at_ms) VALUES ('child-1',?1,1,'tool_hook',1,1)`, fmt.Sprintf("subagent-message-projected-ack-%d", i)); err != nil {
			t.Fatal(err)
		}
	}
	projected, err := store.LoadProjectedMailboxDeliveries(conn, "child-1")
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, d := range projected {
		if d.EventKey == "subagent-message-projected-ack-3" && d.Status == core.ProjectedMailboxStatusAcknowledged {
			found = true
		}
	}
	if !found {
		t.Fatalf("acknowledged delivery absent: %#v", projected)
	}
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	for _, failed := range []bool{false, true} {
		parent := continuationTestView("parent-1", false)
		snap := parent.Snapshot
		completions := []core.SubagentCompletion{}
		for _, status := range []string{"delivered", "sent", "accepted", "unknown", "failed"} {
			message, err := json.Marshal(map[string]any{"child_session_id": "child-1", "created_at_ms": 3, "status": status, "via": "turn"})
			if err != nil {
				t.Fatal(err)
			}
			result := core.SubagentToolResult{RequestID: "fixture-" + status, CompletedAtMs: 3, IsError: status == "failed", Message: string(message)}
			completions = append(completions, core.SubagentCompletionFrom(&result))
		}
		requests := []core.SubagentToolRequest{}
		if failed {
			message, err := json.Marshal(map[string]any{"child_session_id": "child-1", "created_at_ms": 1, "status": "failed", "error": "restart refused"})
			if err != nil {
				t.Fatal(err)
			}
			result := core.SubagentToolResult{RequestID: "follow-up", CompletedAtMs: 2, IsError: true, Message: string(message)}
			completions = append(completions, core.SubagentCompletionFrom(&result))
		} else {
			requests = append(requests, core.SubagentToolRequest{RequestID: "follow-up", CreatedAtMs: 1, Action: core.SubagentToolActionSendInput{ChildSessionID: "child-1", Message: "new work"}})
		}
		for _, id := range []string{"pending-message", "delivered-message"} {
			requests = append(requests, core.SubagentToolRequest{RequestID: id, CreatedAtMs: 1, Action: core.SubagentToolActionSendMessage{ChildSessionID: "child-1", Message: "message " + id}})
		}
		snap.SubagentRequests = core.NewSharedSnapshot(requests)
		snap.SubagentCompletions = core.NewSharedSnapshot(completions)
		exports := newParkingTestExports(core.SessionStateParked, nil, false)
		backend := NewApiBackend(client.NewSessionControl(parkingViewControl{id: "parent-1", view: parent}), func(string) (core.SessionState, bool) { return core.SessionStateRunning, true }, exports)
		answer := backend.executeSubagentToolPrepared(t.Context(), "parent-1", core.SubagentToolRequest{RequestID: "observe", Action: core.SubagentToolActionListAgents{}}, nil, nil, core.PeerEvidenceFromMailbox(false), nil)
		if answer.IsError {
			t.Fatal(answer.Message)
		}
		var value map[string]any
		if err := json.Unmarshal([]byte(answer.Message), &value); err != nil {
			t.Fatal(err)
		}
		agents, ok := value["agents"].([]any)
		if !ok || len(agents) == 0 {
			t.Fatalf("agents = %v", value)
		}
		child := agents[0].(map[string]any)
		if child["state"] != "running" {
			t.Fatalf("child = %v", child)
		}
		pending := []any{"follow-up", "pending-message"}
		if failed {
			pending = []any{"pending-message"}
		}
		if !reflect.DeepEqual(child["pending_messages"], pending) || !reflect.DeepEqual(child["pending_inputs"], pending) {
			t.Fatalf("pending = %v", child)
		}
		deliveries, ok := child["message_deliveries"].([]any)
		if !ok {
			t.Fatalf("deliveries = %v", child)
		}
		if child["omitted_delivered_count"] != float64(2) || !reflect.DeepEqual(child["input_deliveries"], deliveries) {
			t.Fatalf("delivery aliases = %v", child)
		}
		find := func(id string) map[string]any {
			for _, item := range deliveries {
				d := item.(map[string]any)
				if d["request_id"] == id {
					return d
				}
			}
			return nil
		}
		if failed {
			d := find("follow-up")
			if d == nil || d["error"] != "restart refused" || d["via"] != "turn" {
				t.Fatalf("failed = %v", d)
			}
		}
		for i := 0; i < 4; i++ {
			if (find(fmt.Sprintf("projected-ack-%d", i)) != nil) != (i >= 2) {
				t.Fatalf("ack visibility: %v", deliveries)
			}
		}
		if find("fixture-delivered") == nil {
			t.Fatalf("delivered fixture absent: %v", deliveries)
		}
		for _, status := range []string{"sent", "accepted", "unknown", "failed"} {
			d := find("fixture-" + status)
			if d == nil || d["status"] != status {
				t.Fatalf("%s = %v", status, d)
			}
		}
		expected := map[string]any{"request_id": "delivered-message", "event_key": "subagent-message-delivered-message", "created_at_ms": float64(2), "status": "unknown", "via": "mailbox", "accepted_ordinal": float64(12)}
		if got := find("delivered-message"); !reflect.DeepEqual(got, expected) {
			t.Fatalf("historic = %v, want %v", got, expected)
		}
		if d := find("pending-message"); d == nil || d["status"] != "queued" {
			t.Fatalf("pending = %v", d)
		}
		var unanswered []string
		for _, item := range deliveries {
			d := item.(map[string]any)
			if d["status"] == "unanswered" {
				unanswered = append(unanswered, d["event_key"].(string))
			}
		}
		if !reflect.DeepEqual(unanswered, []string{"subagent-message-A", "subagent-message-B", "subagent-message-C"}) {
			t.Fatalf("unanswered = %v", unanswered)
		}
	}
}
