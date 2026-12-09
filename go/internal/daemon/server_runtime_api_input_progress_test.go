package daemon

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/BrokkAi/acp-go/jsonvalue"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// Hard-won: #1381: a failed message delivery rewrote the healthy child's state to failed.
func TestPendingChildInputsHideOldReportsAndAFailedDeliveryLeavesTheChildStateAlone(t *testing.T) {
	view := continuationTestView("parent", false)
	snapshot := view.Snapshot
	requests := []core.SubagentToolRequest{{RequestID: "input", CreatedAtMs: 1, Action: core.SubagentToolActionSendInput{ChildSessionID: "child", Message: "new work"}}}
	snapshot.SubagentRequests = core.NewSharedSnapshot(requests)
	snapshot.SubagentCompletions = core.NewSharedSnapshot([]core.SubagentCompletion{})
	output := "old report"
	old := struct {
		V0 string
		V1 *string
		V2 bool
	}{"completed", &output, true}
	record := apiParentRecord("child", "helper")
	pending := inputProgressFromSnapshot(snapshot)
	state, out, done := pending.Status("child", &record, old)
	if state != "running" || out != nil || done {
		t.Fatalf("pending = %s,%v,%v", state, out, done)
	}
	entry := jsonvalue.Object{}
	pending.Annotate("child", &entry)
	messages, _ := entry.Get("pending_messages")
	inputs, _ := entry.Get("pending_inputs")
	if !reflect.DeepEqual(messages, []any{"input"}) || !reflect.DeepEqual(inputs, messages) {
		t.Fatalf("entry = %#v", entry)
	}
	checkOld := func(p *inputProgress, r *core.SessionRecord) {
		t.Helper()
		s, o, d := p.Status("child", r, old)
		if s != "completed" || o == nil || *o != "old report" || !d {
			t.Fatalf("status = %s,%v,%v", s, o, d)
		}
	}
	for _, state := range []core.SessionState{core.SessionStateError, core.SessionStateLost, core.SessionStateStopped} {
		record.State = state
		checkOld(&pending, &record)
	}
	checkOld(&pending, nil)
	record.State = core.SessionStateRunning
	snapshot.SubagentRequests = core.NewSharedSnapshot([]core.SubagentToolRequest{})
	makeCompletion := func(id string, completed int64, isError bool, body map[string]any) core.SubagentCompletion {
		t.Helper()
		encoded, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		result := core.SubagentToolResult{RequestID: id, CompletedAtMs: completed, IsError: isError, Message: string(encoded)}
		return core.SubagentCompletionFrom(&result)
	}
	completions := []core.SubagentCompletion{makeCompletion("input", 2, true, map[string]any{"child_session_id": "child", "status": "failed", "created_at_ms": 1, "error": "login refused"})}
	snapshot.SubagentCompletions = core.NewSharedSnapshot(completions)
	failed := inputProgressFromSnapshot(snapshot)
	checkOld(&failed, &record)
	failures := func(p *inputProgress) [][2]string {
		var out [][2]string
		for f := range p.FailedDeliveries("child") {
			out = append(out, [2]string{f.RequestID, f.Error})
		}
		return out
	}
	want := [][2]string{{"input", "login refused"}}
	if !reflect.DeepEqual(failures(&failed), want) {
		t.Fatalf("failures = %v", failures(&failed))
	}
	failed.Annotate("child", &entry)
	raw, _ := entry.Get("message_deliveries")
	rows := raw.([]any)
	row := rows[0].(jsonvalue.Object)
	errorValue, _ := row.Get("error")
	via, _ := row.Get("via")
	aliases, _ := entry.Get("input_deliveries")
	if errorValue != "login refused" || via != "turn" || !reflect.DeepEqual(aliases, raw) {
		t.Fatalf("entry = %#v", entry)
	}
	completions = append(completions, makeCompletion("later", 4, false, map[string]any{"child_session_id": "child", "status": "submitted", "created_at_ms": 3, "turn_id": 12}))
	snapshot.SubagentCompletions = core.NewSharedSnapshot(completions)
	recovered := inputProgressFromSnapshot(snapshot)
	checkOld(&recovered, &record)
	if !reflect.DeepEqual(failures(&recovered), want) {
		t.Fatalf("recovered failures = %v", failures(&recovered))
	}
	completions = append(completions, makeCompletion("historic", 5, false, map[string]any{"child_session_id": "child", "status": "delivered", "via": "mailbox", "created_at_ms": 4}))
	snapshot.SubagentCompletions = core.NewSharedSnapshot(completions)
	historic := inputProgressFromSnapshot(snapshot)
	entry = jsonvalue.Object{}
	historic.Annotate("child", &entry)
	raw, _ = entry.Get("message_deliveries")
	rows = raw.([]any)
	found := false
	for _, item := range rows {
		row := item.(jsonvalue.Object)
		id, _ := row.Get("request_id")
		if id == "historic" {
			status, _ := row.Get("status")
			key, _ := row.Get("event_key")
			if status != "unknown" || key != "subagent-message-historic" {
				t.Fatalf("historic = %#v", row)
			}
			found = true
		}
	}
	if !found {
		t.Fatal("historic delivery absent")
	}
}
