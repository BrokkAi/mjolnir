// Port of the tests in mj-core/src/activity/tools.rs.

package core

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/BrokkAi/acp-go/schema"
)

func toolsInFlightCall(t *testing.T, id string, status schema.ToolCallStatus) *schema.SessionUpdate {
	t.Helper()
	var update schema.SessionUpdate
	text := fmt.Sprintf(`{"sessionUpdate":"tool_call","toolCallId":%q,"title":%q,"status":%q}`, id, id, status)
	if err := json.Unmarshal([]byte(text), &update); err != nil {
		t.Fatalf("tool call update: %v", err)
	}
	return &update
}

// Quiet reports the recorded finish of the last tool call and whether no
// call is in flight in any tracked thread: quiet before the first finish
// (the caller floors it at readiness), not quiet while one runs in the
// parent or in a native child session, and forgotten with the generation
// that recorded it. The finish instant is the recorded one, not the
// start of the step the call belonged to.
func TestToolActivityGoesQuietAtTheRecordedFinish(t *testing.T) {
	var tools ToolsInFlight
	if finished, quiet := tools.QuietSinceMs(); !quiet || finished != 0 {
		t.Fatalf("quiet before any finish = %d, %v; want 0, true", finished, quiet)
	}
	tools.ObserveForOwnerRecorded(toolsInFlightCall(t, "one", schema.ToolCallStatusInProgress), 1_000, 1_000, ForegroundOwnerUnowned{})
	if _, quiet := tools.QuietSinceMs(); quiet {
		t.Fatal("quiet was known while a tool call was in flight")
	}
	var update schema.SessionUpdate
	text := fmt.Sprintf(`{"sessionUpdate":"tool_call_update","toolCallId":%q,"status":%q}`, "one", schema.ToolCallStatusCompleted)
	if err := json.Unmarshal([]byte(text), &update); err != nil {
		t.Fatalf("tool call update: %v", err)
	}
	// The step the call belonged to began at 1_000; it was recorded
	// finished at 9_000.
	tools.ObserveForOwnerRecorded(&update, 1_000, 9_000, ForegroundOwnerUnowned{})
	if finished, quiet := tools.QuietSinceMs(); !quiet || finished != 9_000 {
		t.Fatalf("quiet = %d, %v; want 9000, true", finished, quiet)
	}
	// A native child session's open call holds quiet off exactly like the
	// parent's — and only quiet hears it: Snapshot and IsEmpty behave as
	// if the call were never recorded. Retiring the child quiets at the
	// boundary.
	tools.ObserveNativeAgentTool("child-1", toolsInFlightCall(t, "child-tool", schema.ToolCallStatusInProgress), 10_000)
	if _, quiet := tools.QuietSinceMs(); quiet {
		t.Fatal("quiet was known while a native child tool was in flight")
	}
	if got := tools.Snapshot(); len(got) != 0 {
		t.Fatalf("Snapshot includes native calls: %+v", got)
	}
	if !tools.IsEmpty() {
		t.Fatal("IsEmpty heard a native call")
	}
	before := EpochMillis()
	tools.RetireNativeAgent("child-1")
	if finished, quiet := tools.QuietSinceMs(); !quiet || finished < before || finished > EpochMillis() {
		t.Fatalf("quiet after child retire = %d, %v; want a moment at the boundary", finished, quiet)
	}
	// A native call's own finishing status moves the quiet moment to its
	// recorded instant.
	tools.ObserveNativeAgentTool("child-1", toolsInFlightCall(t, "child-tool-2", schema.ToolCallStatusInProgress), 20_000)
	var done schema.SessionUpdate
	doneText := fmt.Sprintf(`{"sessionUpdate":"tool_call_update","toolCallId":%q,"status":%q}`, "child-tool-2", schema.ToolCallStatusCompleted)
	if err := json.Unmarshal([]byte(doneText), &done); err != nil {
		t.Fatalf("tool call update: %v", err)
	}
	tools.ObserveNativeAgentTool("child-1", &done, 25_000)
	if finished, quiet := tools.QuietSinceMs(); !quiet || finished != 25_000 {
		t.Fatalf("quiet after native finish = %d, %v; want 25000, true", finished, quiet)
	}
	// A retirement with no finishing status quiets at the boundary.
	tools.ObserveForOwnerRecorded(toolsInFlightCall(t, "two", schema.ToolCallStatusInProgress), 10_000, 10_000, ForegroundOwnerPrompt{Value: "p"})
	if _, quiet := tools.QuietSinceMs(); quiet {
		t.Fatal("quiet was known while a tool call was in flight")
	}
	before = EpochMillis()
	tools.RetireOwner(ForegroundOwnerPrompt{Value: "p"})
	if finished, quiet := tools.QuietSinceMs(); !quiet || finished < before || finished > EpochMillis() {
		t.Fatalf("quiet after retire = %d, %v; want a moment at the boundary", finished, quiet)
	}
	tools.Clear()
	if finished, quiet := tools.QuietSinceMs(); !quiet || finished != 0 {
		t.Fatalf("quiet survived into the next generation: %d, %v", finished, quiet)
	}
}

func TestAStatusChangeRestartsTheClockButARepeatDoesNot(t *testing.T) {
	var tools ToolsInFlight
	tools.ObserveForOwner(toolsInFlightCall(t, "one", schema.ToolCallStatusPending), 1_000, ForegroundOwnerUnowned{})
	tools.ObserveForOwner(toolsInFlightCall(t, "one", schema.ToolCallStatusPending), 5_000, ForegroundOwnerUnowned{})
	if got := tools.Snapshot()[0].StartedAtMs; got != 1_000 {
		t.Fatalf("started = %d", got)
	}
	tools.ObserveForOwner(toolsInFlightCall(t, "one", schema.ToolCallStatusInProgress), 9_000, ForegroundOwnerUnowned{})
	if got := tools.Snapshot()[0].StartedAtMs; got != 9_000 {
		t.Fatalf("started = %d", got)
	}
}
