package daemon

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	acpschema "github.com/BrokkAi/acp-go/schema"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func deliveredPromptFixture(script *parkingScript) []string {
	var prompts []string
	for {
		sent, ok, _ := script.submitted.TryRecv()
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
	return prompts
}
func TestSendInputStartsAParkedChildAgainAndResendsOnlyAPromptAParkTurnedAway(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	storeParentAndChild(t, "child-1")
	exports := newParkingTestExports(core.SessionStateParked, nil, false)
	backend, delivered := parkedScriptedBackend(exports, "child-1")
	answer := sendInputFixture(t.Context(), backend, "check the tests too")
	if answer.IsError {
		t.Fatal(answer.Message)
	}
	var result map[string]any
	if err := json.Unmarshal([]byte(answer.Message), &result); err != nil {
		t.Fatal(err)
	}
	// The routing hold covers wake and is released before input returns.
	exports.mu.Lock()
	remaining := exports.holds["child-1"]
	exports.mu.Unlock()
	if exports.unparkWithoutHold.Load() || remaining != 0 {
		t.Fatalf("wake without hold = %v, remaining holds = %d", exports.unparkWithoutHold.Load(), remaining)
	}
	record, _ := exports.SessionRecord("child-1")
	if result["turn_id"] != float64(9) || exports.unparks.Load() != 1 || record.State != core.SessionStateRunning || !reflect.DeepEqual(deliveredPromptFixture(delivered), []string{"check the tests too"}) {
		t.Fatalf("result = %v, state = %v", result, record.State)
	}
	exports = newParkingTestExports(core.SessionStateRunning, nil, false)
	backend, delivered = parkedScriptedBackend(exports, "child-1")
	delivered.failures = []bool{false}
	delivered.onFailure = func() { exports.setChildState(core.SessionStateParked) }
	answer = sendInputFixture(t.Context(), backend, "and the docs")
	record, _ = exports.SessionRecord("child-1")
	if answer.IsError || exports.unparks.Load() != 1 || record.State != core.SessionStateRunning || !reflect.DeepEqual(deliveredPromptFixture(delivered), []string{"and the docs"}) {
		t.Fatalf("answer = %#v, state = %v", answer, record.State)
	}
	exports = newParkingTestExports(core.SessionStateRunning, nil, false)
	backend, delivered = parkedScriptedBackend(exports, "child-1")
	delivered.failures = []bool{true}
	delivered.onFailure = func() { exports.setChildState(core.SessionStateParked) }
	answer = sendInputFixture(t.Context(), backend, "once only")
	if !answer.IsError || exports.unparks.Load() != 0 || len(deliveredPromptFixture(delivered)) != 0 {
		t.Fatalf("answer = %#v", answer)
	}
}

// Hard-won: 7029361e: send_input failed during a park because its receipt lookup was not retried.
func TestSendInputWaitsOutAParkThatHoldsTheChild(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	storeParentAndChild(t, "child-1")
	backend, delivered := parkedScriptedBackend(newParkingTestExports(core.SessionStateRunning, nil, false), "child-1")
	delivered.reservedSyncs.Store(3)
	answer := sendInputFixture(t.Context(), backend, "one more thing")
	if answer.IsError {
		t.Fatal(answer.Message)
	}
	if got := deliveredPromptFixture(delivered); !reflect.DeepEqual(got, []string{"one more thing"}) {
		t.Fatalf("prompts = %v", got)
	}
}
func TestQueuedInputKeepsItsCommandWhenWakeAdmissionLosesToHandoff(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	storeParentAndChild(t, "child-1")
	exports := newParkingTestExports(core.SessionStateParked, nil, false)
	exports.deferUnpark.Store(true)
	backend, delivered := parkedScriptedBackend(exports, "child-1")
	answer := sendInputFixture(t.Context(), backend, "continue after handoff")
	if answer.IsError {
		t.Fatal(answer.Message)
	}
	if exports.unparks.Load() != 2 {
		t.Fatalf("unparks = %d", exports.unparks.Load())
	}
	sent, ok, _ := delivered.submitted.TryRecv()
	want := core.RelayCommandPrompt{Prompt: []acpschema.ContentBlock{{Kind: acpschema.ContentBlockKindText, Text: &acpschema.TextContent{Text: "continue after handoff"}}}}
	if !ok || sent.commandID != "subagent-input-request" || !reflect.DeepEqual(sent.command, want) {
		t.Fatalf("sent = %#v", sent)
	}
	if _, ok, _ := delivered.submitted.TryRecv(); ok {
		t.Fatal("input delivered twice")
	}
}

func TestAFailedRestartLeavesTheChildParkedAndTellsTheParentWhy(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	storeParentAndChild(t, "child-1")
	exports := newParkingTestExports(core.SessionStateParked, errors.New("the parent's container ran out of process slots (pids.current 8192 of pids.max 8192)"), false)
	backend, delivered := parkedScriptedBackend(exports, "child-1")
	answer := sendInputFixture(t.Context(), backend, "check the tests too")
	if !answer.IsError || !strings.Contains(answer.Message, "still parked") || !strings.Contains(answer.Message, "retry") || !strings.Contains(answer.Message, "ran out of process slots (pids.current 8192 of pids.max 8192)") {
		t.Fatalf("answer = %#v", answer)
	}
	child, _ := exports.SessionRecord("child-1")
	if child.State != core.SessionStateParked || len(deliveredPromptFixture(delivered)) != 0 {
		t.Fatalf("child = %#v", child)
	}
}
