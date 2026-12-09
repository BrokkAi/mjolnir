package daemon

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func holdChildStartFixture(t *testing.T) string {
	t.Helper()
	id, err := core.NewCommandID("held-startup")
	if err != nil {
		t.Fatal(err)
	}
	step, err := json.Marshal(store.StartupStepApiPrompt{Text: "initial"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.EnqueueStartupDeliveries([]store.StartupDelivery{{SessionID: "child-1", CommandID: id, StepJSON: string(step), Phase: "pending", GroupID: &id}}); err != nil {
		t.Fatal(err)
	}
	return id
}
func sendInputFixture(ctx context.Context, backend *ApiBackend, message string) core.SubagentToolResult {
	return backend.executeSubagentToolPrepared(ctx, "parent-1", core.SubagentToolRequest{RequestID: "request", CreatedAtMs: core.EpochMillis(), Action: core.SubagentToolActionSendInput{ChildSessionID: "child-1", Message: message}}, nil, nil, core.PeerEvidenceFromMailbox(false), nil)
}
func TestQueuedInputWaitsForInitialPromptWithALegacyWorker(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	storeParentAndChild(t, "child-1")
	backend, delivered := parkedScriptedBackend(newParkingTestExports(core.SessionStateRunning, nil, false), "child-1")
	startup := holdChildStartFixture(t)
	done := make(chan core.SubagentToolResult, 1)
	go func() { done <- sendInputFixture(t.Context(), backend, "follow-up") }()
	select {
	case answer := <-done:
		t.Fatalf("input finished before startup: %#v", answer)
	case <-time.After(50 * time.Millisecond):
	}
	if _, ok, _ := delivered.submitted.TryRecv(); ok {
		t.Fatal("prompt delivered before startup")
	}
	for _, label := range core.UpgradeActiveLabels() {
		if strings.HasPrefix(label, "subagent input delivery") {
			t.Fatalf("startup wait held admission: %v", label)
		}
	}
	handle, err := backend.sessions.Session(t.Context(), "child-1")
	if err != nil {
		t.Fatal(err)
	}
	turn, err := submitPromptWithID(t.Context(), &handle, "initial", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SetStartupDeliveryPhase(startup, "delivering", nil); err != nil {
		t.Fatal(err)
	}
	if err := store.SetStartupDeliveryAccepted(startup, &turn); err != nil {
		t.Fatal(err)
	}
	if err := store.SetStartupDeliveryPhase(startup, "done", nil); err != nil {
		t.Fatal(err)
	}
	var answer core.SubagentToolResult
	select {
	case answer = <-done:
	case <-time.After(time.Second):
		t.Fatal("queued input did not complete")
	}
	if answer.IsError {
		t.Fatal(answer.Message)
	}
	var result map[string]any
	if err := json.Unmarshal([]byte(answer.Message), &result); err != nil {
		t.Fatal(err)
	}
	if result["via"] != "turn" {
		t.Fatalf("result = %v", result)
	}
	var prompts []string
	for {
		sent, ok, _ := delivered.submitted.TryRecv()
		if !ok {
			break
		}
		if prompt, ok := sent.command.(core.RelayCommandPrompt); ok {
			var text string
			for _, block := range prompt.Prompt {
				if block.Text != nil {
					text += block.Text.Text
				}
			}
			prompts = append(prompts, text)
		}
	}
	if len(prompts) != 2 || prompts[0] != "initial" || prompts[1] != "follow-up" {
		t.Fatalf("prompts = %v", prompts)
	}
}
func TestQueuedInputReportsStartupFailureAndNeverDeliversAfterClose(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	storeParentAndChild(t, "child-1")
	for _, closed := range []bool{false, true} {
		exports := newParkingTestExports(core.SessionStateRunning, nil, false)
		backend, delivered := parkedScriptedBackend(exports, "child-1")
		startup := holdChildStartFixture(t)
		done := make(chan core.SubagentToolResult, 1)
		go func() { done <- sendInputFixture(t.Context(), backend, "must not run") }()
		select {
		case answer := <-done:
			t.Fatalf("input finished before startup: %#v", answer)
		case <-time.After(25 * time.Millisecond):
		}
		if closed {
			exports.setChildState(core.SessionStateStopped)
		} else if err := store.FailStartupGroup("child-1", startup, "provider login refused"); err != nil {
			t.Fatal(err)
		}
		var answer core.SubagentToolResult
		select {
		case answer = <-done:
		case <-time.After(time.Second):
			t.Fatal("input did not finish")
		}
		if !answer.IsError {
			t.Fatal(answer.Message)
		}
		var value map[string]any
		if err := json.Unmarshal([]byte(answer.Message), &value); err != nil {
			t.Fatal(err)
		}
		expected := "provider login refused"
		if closed {
			expected = "Stopped"
		}
		reason, ok := value["error"].(string)
		if value["child_session_id"] != "child-1" || value["status"] != "failed" || !ok || !strings.Contains(reason, expected) {
			t.Fatalf("value = %v", value)
		}
		if _, ok, _ := delivered.submitted.TryRecv(); ok {
			t.Fatal("input delivered after failure")
		}
	}
}

// Hard-won: ba6c3427: a refused first prompt left an idle live child while hiding the startup cause.
func TestAChildRecordedFailedAfterARefusedStartupReportsItsCause(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	storeParentAndChild(t, "child-1")
	cause := "this agent does not offer high as a effort"
	exports := newParkingTestExports(core.SessionStateError, nil, false)
	exports.mu.Lock()
	child := exports.records["child-1"]
	child.LastError = &cause
	exports.records["child-1"] = child
	exports.mu.Unlock()
	backend, delivered := parkedScriptedBackend(exports, "child-1")
	startup := holdChildStartFixture(t)
	if err := store.FailStartupGroup("child-1", startup, cause); err != nil {
		t.Fatal(err)
	}
	answer := sendInputFixture(t.Context(), backend, "must not run")
	if !answer.IsError {
		t.Fatal(answer.Message)
	}
	var value map[string]any
	if err := json.Unmarshal([]byte(answer.Message), &value); err != nil {
		t.Fatal(err)
	}
	if value["error"] != "child startup failed: "+cause {
		t.Fatalf("value = %v", value)
	}
	if _, ok, _ := delivered.submitted.TryRecv(); ok {
		t.Fatal("input delivered")
	}
	if exports.unparks.Load() != 0 {
		t.Fatal("failed child unparked")
	}
	listed := backend.executeSubagentToolPrepared(t.Context(), "parent-1", core.SubagentToolRequest{RequestID: "request", CreatedAtMs: core.EpochMillis(), Action: core.SubagentToolActionListAgents{}}, nil, nil, core.PeerEvidenceFromMailbox(false), nil)
	if listed.IsError {
		t.Fatal(listed.Message)
	}
	if err := json.Unmarshal([]byte(listed.Message), &value); err != nil {
		t.Fatal(err)
	}
	agents, ok := value["agents"].([]any)
	if !ok || len(agents) == 0 || agents[0].(map[string]any)["state"] != "error" {
		t.Fatalf("listing = %v", value)
	}
}
