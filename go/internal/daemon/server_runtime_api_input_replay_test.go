package daemon

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func TestReplayedChildInputReusesDurableAcceptanceWithoutASecondPrompt(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	storeParentAndChild(t, "child-1")
	for _, active := range []bool{true, false} {
		conversation := core.MaterializedSessionEmpty("child-1")
		conversation.AppliedEventOrdinal = 9
		conversation.AppliedEventDigest = fmt.Sprintf("%064x", 9)
		if active {
			conversation.Execution = core.MaterializedExecutionStateRunning{StartedAtMs: 1}
			accepted := uint64(3)
			conversation.ActiveTurn = &core.MaterializedTurn{CommandID: "subagent-input-request", AcceptedOrdinal: &accepted, TurnStartPosition: 4, StartedAtMs: 1}
		} else {
			turn := finishedTurnOutcome("subagent-input-request")
			conversation.LastTurnOutcome = &turn
		}
		if err := store.SaveMaterializedSession(&conversation); err != nil {
			t.Fatal(err)
		}
		backend, delivered := parkedScriptedBackend(newParkingTestExports(core.SessionStateRunning, nil, false), "child-1")
		answer := sendInputFixture(t.Context(), backend, "already delivered")
		if answer.IsError {
			t.Fatal(answer.Message)
		}
		var result map[string]any
		if err := json.Unmarshal([]byte(answer.Message), &result); err != nil {
			t.Fatal(err)
		}
		if result["turn_id"] != float64(3) {
			t.Fatalf("result = %v", result)
		}
		if _, ok, _ := delivered.submitted.TryRecv(); ok {
			t.Fatal("replayed prompt submitted")
		}
	}
	for _, spec := range []struct {
		ordinal uint64
		command string
	}{{10, "subagent-input-request"}, {11, "newer-turn"}} {
		generation, err := store.ReadProjectionGeneration("child-1")
		if err != nil {
			t.Fatal(err)
		}
		turn := finishedTurnOutcome(spec.command)
		mutation := core.MaterializedSessionMutation{LastTurnOutcome: &turn}
		if _, err := store.ApplyProjectionEvent("child-1", generation, spec.ordinal, fmt.Sprintf("%064x", spec.ordinal-1), fmt.Sprintf("%064x", spec.ordinal), &mutation); err != nil {
			t.Fatal(err)
		}
	}
	backend, delivered := parkedScriptedBackend(newParkingTestExports(core.SessionStateParked, nil, false), "child-1")
	answer := sendInputFixture(t.Context(), backend, "already completed and collected")
	if answer.IsError {
		t.Fatal(answer.Message)
	}
	var result map[string]any
	if err := json.Unmarshal([]byte(answer.Message), &result); err != nil {
		t.Fatal(err)
	}
	if result["turn_id"] != float64(3) {
		t.Fatalf("result = %v", result)
	}
	if _, ok, _ := delivered.submitted.TryRecv(); ok {
		t.Fatal("historical replay submitted prompt")
	}
}
