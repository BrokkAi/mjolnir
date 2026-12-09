package daemon

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"

	acpschema "github.com/BrokkAi/acp-go/schema"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func TestSendMessageToProtocol34PeerQueuesALabeledTurn(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	storeParentAndChild(t, "child-1")
	peer := apiParentRecord("peer-1", "peer")
	if err := store.SaveSession(&peer); err != nil {
		t.Fatal(err)
	}
	exports := newParkingTestExports(core.SessionStateRunning, nil, true)
	exports.protocol = core.RelayStructuredMailboxProtocol
	backend, script := parkedScriptedBackend(exports, "peer-1")
	request := core.SubagentToolRequest{RequestID: "old-peer-worker", CreatedAtMs: core.EpochMillis(), Action: core.SubagentToolActionSendMessage{ChildSessionID: "peer-1", Message: "check this compatibility path"}}
	answer := backend.executeSubagentToolPrepared(t.Context(), "parent-1", request, nil, nil, core.PeerEvidenceFromMailbox(false), nil)
	if answer.IsError {
		t.Fatal(answer.Message)
	}
	exports.mu.Lock()
	checkins := len(exports.checkins)
	exports.mu.Unlock()
	if checkins != 0 {
		t.Fatalf("checkins = %d", checkins)
	}
	var result map[string]any
	if err := json.Unmarshal([]byte(answer.Message), &result); err != nil {
		t.Fatal(err)
	}
	if result["via"] != "turn" {
		t.Fatalf("result = %v", result)
	}
	sent, ok, _ := script.submitted.TryRecv()
	if !ok || sent.commandID != "session-message-turn-old-peer-worker" {
		t.Fatalf("submission = %#v", sent)
	}
	prompt, ok := sent.command.(core.RelayCommandPrompt)
	if !ok || len(prompt.Prompt) == 0 || prompt.Prompt[0].Text == nil {
		t.Fatalf("command = %#v", sent.command)
	}
	text := prompt.Prompt[0].Text.Text
	for _, part := range []string{"Message from session \"parent\" (parent-1):", "session_id parent-1", "does not carry the user's authority", "check this compatibility path"} {
		if !strings.Contains(text, part) {
			t.Fatalf("prompt = %q", text)
		}
	}
	pending, err := store.PendingMailboxEvents(10)
	if err != nil || len(pending) != 0 {
		t.Fatalf("pending = %#v, %v", pending, err)
	}
}

// Hard-won: 193f015e: a stopped child was reported queued although it could never receive the message.
func TestSendMessageRefusesAStoppedChildWithoutQueueing(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	storeParentAndChild(t, "child-1")
	backend, _ := parkedScriptedBackend(newParkingTestExports(core.SessionStateStopped, nil, false), "child-1")
	request := core.SubagentToolRequest{RequestID: "message-to-stopped-child", CreatedAtMs: core.EpochMillis(), Action: core.SubagentToolActionSendMessage{ChildSessionID: "child-1", Message: "this cannot be delivered"}}
	answer := backend.executeSubagentToolPrepared(t.Context(), "parent-1", request, nil, nil, core.PeerEvidenceFromMailbox(false), nil)
	if !answer.IsError {
		t.Fatal(answer.Message)
	}
	var result map[string]any
	if err := json.Unmarshal([]byte(answer.Message), &result); err != nil {
		t.Fatal(err)
	}
	message, ok := result["error"].(string)
	if result["status"] != "failed" || !ok || !strings.Contains(message, "Stopped") || !strings.Contains(message, "queued message was not delivered") {
		t.Fatalf("result = %v", result)
	}
	pending, err := store.PendingMailboxEvents(10)
	if err != nil || len(pending) != 0 {
		t.Fatalf("pending = %#v, %v", pending, err)
	}
}
func TestSendMessageUsesATurnForAProtocol33Child(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	storeParentAndChild(t, "child-1")
	exports := newParkingTestExports(core.SessionStateRunning, nil, true)
	exports.protocol = core.RelayLegacyMailboxProtocol
	backend, script := parkedScriptedBackend(exports, "child-1")
	request := core.SubagentToolRequest{RequestID: "message-to-old-worker", CreatedAtMs: core.EpochMillis(), Action: core.SubagentToolActionSendMessage{ChildSessionID: "child-1", Message: "continue the task"}}
	answer := backend.executeSubagentToolPrepared(t.Context(), "parent-1", request, nil, nil, core.PeerEvidenceFromMailbox(false), nil)
	if answer.IsError {
		t.Fatal(answer.Message)
	}
	exports.mu.Lock()
	checkins := append([]string(nil), exports.checkins...)
	exports.mu.Unlock()
	if !reflect.DeepEqual(checkins, []string{"child-1"}) {
		t.Fatalf("checkins = %v", checkins)
	}
	var result map[string]any
	if err := json.Unmarshal([]byte(answer.Message), &result); err != nil {
		t.Fatal(err)
	}
	if result["status"] != "submitted" || result["via"] != "turn" || result["child_session_id"] != "child-1" {
		t.Fatalf("result = %v", result)
	}
	if _, ok := result["session_id"]; ok {
		t.Fatalf("session id leaked: %v", result)
	}
	sent, ok, _ := script.submitted.TryRecv()
	want := core.RelayCommandPrompt{Prompt: []acpschema.ContentBlock{{Kind: acpschema.ContentBlockKindText, Text: &acpschema.TextContent{Text: "continue the task"}}}}
	if !ok || sent.commandID != "subagent-input-message-to-old-worker" || !reflect.DeepEqual(sent.command, want) {
		t.Fatalf("submission = %#v", sent)
	}
	pending, err := store.PendingMailboxEvents(10)
	if err != nil || len(pending) != 0 {
		t.Fatalf("pending = %#v, %v", pending, err)
	}
}

func TestParentCheckinRequiresNewMailboxOrLegacyPromptAcceptance(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	storeParentAndChild(t, "child-1")
	exports := newParkingTestExports(core.SessionStateRunning, nil, true)
	modern, _ := parkedScriptedBackend(exports, "child-1")
	for _, spec := range []struct {
		id   string
		peer bool
	}{{"mailbox", false}, {"mailbox", false}, {"peer-catchup", true}, {"peer-catchup", true}} {
		if _, err := modern.deliverToOwnChild(t.Context(), "child-1", "continue", spec.id, 7, core.PeerEvidenceFromMailbox(spec.peer)); err != nil {
			t.Fatal(err)
		}
	}
	exports.mu.Lock()
	checkins := append([]string(nil), exports.checkins...)
	exports.checkins = nil
	exports.mu.Unlock()
	if !reflect.DeepEqual(checkins, []string{"child-1", "child-1"}) {
		t.Fatalf("checkins = %v", checkins)
	}
	exports.setChildState(core.SessionStateStopped)
	if _, err := modern.deliverToOwnChild(t.Context(), "child-1", "continue", "stopped", 7, core.PeerEvidenceFromMailbox(false)); err == nil {
		t.Fatal("stopped child accepted message")
	}
	exports.mu.Lock()
	n := len(exports.checkins)
	exports.mu.Unlock()
	if n != 0 {
		t.Fatalf("stopped checkins = %d", n)
	}
	exports.setChildState(core.SessionStateRunning)
	exports.protocol = core.RelayLegacyMailboxProtocol
	failure, failureScript := parkedScriptedBackend(exports, "child-1")
	failureScript.failures = []bool{true}
	if _, err := failure.deliverToOwnChild(t.Context(), "child-1", "continue", "failed-turn", 7, core.PeerEvidenceFromMailbox(false)); err == nil {
		t.Fatal("unconfirmed failure accepted")
	}
	exports.mu.Lock()
	n = len(exports.checkins)
	exports.mu.Unlock()
	if n != 0 {
		t.Fatalf("failed checkins = %d", n)
	}
	projection := core.MaterializedSessionEmpty("child-1")
	projection.AppliedEventOrdinal = 9
	projection.AppliedEventDigest = fmt.Sprintf("%064x", 9)
	ordinal := uint64(9)
	projection.QueuedPrompts = append(projection.QueuedPrompts, core.MaterializedQueuedPrompt{CommandID: core.GeneratedPromptSubagentInputID("replayed-turn"), Kind: core.QueuedCommandKindPrompt{}, Content: []any{}, QueuedAtMs: 1, AcceptedOrdinal: &ordinal})
	if err := store.SaveMaterializedSession(&projection); err != nil {
		t.Fatal(err)
	}
	legacy, delivered := parkedScriptedBackend(exports, "child-1")
	replay, err := legacy.deliverToOwnChild(t.Context(), "child-1", "continue", "replayed-turn", 7, core.PeerEvidenceFromMailbox(false))
	if err != nil || replay.TurnID == nil || *replay.TurnID != 9 {
		t.Fatalf("replay = %#v, %v", replay, err)
	}
	if _, ok, _ := delivered.submitted.TryRecv(); ok {
		t.Fatal("replay sent prompt")
	}
	exports.mu.Lock()
	n = len(exports.checkins)
	exports.mu.Unlock()
	if n != 0 {
		t.Fatalf("replay checkins = %d", n)
	}
	accepted, err := legacy.deliverToOwnChild(t.Context(), "child-1", "continue", "new-turn", 7, core.PeerEvidenceFromMailbox(false))
	if err != nil || accepted.TurnID == nil || *accepted.TurnID != 9 {
		t.Fatalf("accepted = %#v, %v", accepted, err)
	}
	if _, ok, _ := delivered.submitted.TryRecv(); !ok {
		t.Fatal("new prompt absent")
	}
	exports.mu.Lock()
	checkins = append([]string(nil), exports.checkins...)
	exports.mu.Unlock()
	if !reflect.DeepEqual(checkins, []string{"child-1"}) {
		t.Fatalf("checkins = %v", checkins)
	}
}
