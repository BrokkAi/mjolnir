package daemon

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func TestChildProviderRetryKeepsListingsNotificationsAndParkingPending(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	storeParentAndChild(t, "child-1")
	exports := newParkingTestExports(core.SessionStateRunning, nil, false)
	backendFor := func(view client.ManagedSessionView) *ApiBackend {
		backend := NewApiBackend(client.NewSessionControl(parkingViewControl{id: "child-1", view: view}), func(string) (core.SessionState, bool) { return core.SessionStateRunning, true }, exports)
		return &backend
	}
	pending := func(view client.ManagedSessionView, phase string, checkObservation bool) {
		t.Helper()
		if checkObservation {
			observation, ok := sessionruntime.DelegationObservationFromView(&view)
			if !ok || observation.Outcome != nil {
				t.Fatalf("%s observation = %#v", phase, observation)
			}
		}
		backend := backendFor(view)
		listed := backend.executeSubagentToolPrepared(t.Context(), "parent-1", core.SubagentToolRequest{RequestID: "list-" + phase, CreatedAtMs: 1, Action: core.SubagentToolActionListAgents{}}, nil, nil, core.PeerEvidenceFromMailbox(false), nil)
		if listed.IsError {
			t.Fatalf("%s: %s", phase, listed.Message)
		}
		var value map[string]any
		if err := json.Unmarshal([]byte(listed.Message), &value); err != nil {
			t.Fatal(err)
		}
		agents := value["agents"].([]any)
		if len(agents) != 1 || agents[0].(map[string]any)["state"] != "running" {
			t.Fatalf("%s listing = %#v", phase, value)
		}
		if err := backend.reconcileParentReports(t.Context(), "parent-1"); err != nil {
			t.Fatal(err)
		}
		events, err := store.PendingMailboxEvents(10)
		if err != nil || len(events) != 0 {
			t.Fatalf("%s events = %#v, %v", phase, events, err)
		}
	}
	view := continuationTestView("child-1", false)
	snapshot := view.Snapshot
	snapshot.Materialized = core.MaterializedSessionEmpty("child-1")
	turn := finishedTurnOutcome("task")
	turn.Outcome = core.TurnOutcomeKindCompleted{StopReason: "error"}
	code := "service"
	turn.Diagnostic = &core.TurnDiagnostic{Message: "Selected model is at capacity. Please try a different model.", Code: &code}
	snapshot.Materialized.AppliedEventOrdinal = turn.CompletedOrdinal
	snapshot.Materialized.AppliedEventDigest = fmt.Sprintf("%064x", turn.CompletedOrdinal)
	snapshot.Materialized.LastTurnOutcome = &turn
	assessment := core.TurnAssessmentPending(turn.CommandID, turn.CompletedOrdinal, turn.CompletedAtMs, core.CompletionEvidenceBounded("error", turn.Diagnostic))
	snapshot.Operational.Mut().Assessment = &assessment
	if err := store.SaveMaterializedSession(&snapshot.Materialized); err != nil {
		t.Fatal(err)
	}
	pending(view, "assessment", true)
	older := core.DeepClone(view)
	older.Snapshot.Materialized.LastTurnOutcome.CompletedOrdinal--
	older.Snapshot.Operational.Mut().Assessment = nil
	pending(older, "projection-before-worker-view", false)
	disconnected := core.DeepClone(view)
	disconnected.Connected = false
	pending(disconnected, "disconnected", true)
	assessment.Status = core.StatusScheduled
	action := core.AssessmentActionRetryProvider
	assessment.Action = &action
	retry := core.NewCapacityRetry(1, turn.CompletedOrdinal, 1)
	snapshot.Operational.Mut().Assessment = &assessment
	snapshot.Operational.Mut().CapacityRetry = &retry
	pending(view, "armed", true)
	retry.Submitted = true
	snapshot.Operational.Mut().CapacityRetry = &retry
	snapshot.Operational.Mut().Assessment = nil
	ten := uint64(10)
	snapshot.Materialized.QueuedPrompts = append(snapshot.Materialized.QueuedPrompts, core.MaterializedQueuedPrompt{CommandID: retry.CommandID, Content: []any{}, QueuedAtMs: 2, AcceptedOrdinal: &ten})
	if err := store.SaveMaterializedSession(&snapshot.Materialized); err != nil {
		t.Fatal(err)
	}
	pending(view, "queued", true)
	snapshot.Materialized.QueuedPrompts = nil
	snapshot.Materialized.Execution = core.MaterializedExecutionStateRunning{StartedAtMs: 2}
	snapshot.Materialized.ActiveTurn = &core.MaterializedTurn{CommandID: retry.CommandID, AcceptedOrdinal: &ten, TurnStartPosition: 11, StartedAtMs: 2}
	if err := store.SaveMaterializedSession(&snapshot.Materialized); err != nil {
		t.Fatal(err)
	}
	pending(view, "running", true)
	eleven := uint64(11)
	turn.CommandID = retry.CommandID
	turn.AcceptedOrdinal = &ten
	turn.TurnStartPosition = &eleven
	turn.CompletedOrdinal = 20
	snapshot.Materialized.Execution = core.MaterializedExecutionStateIdle{}
	snapshot.Materialized.ActiveTurn = nil
	snapshot.Materialized.AppliedEventOrdinal = 20
	snapshot.Materialized.AppliedEventDigest = fmt.Sprintf("%064x", 20)
	snapshot.Materialized.LastTurnOutcome = &turn
	snapshot.Operational.Mut().CapacityRetry = nil
	assessment = core.TurnAssessmentPending(turn.CommandID, turn.CompletedOrdinal, turn.CompletedAtMs, core.CompletionEvidenceBounded("error", turn.Diagnostic))
	snapshot.Operational.Mut().Assessment = &assessment
	if err := store.SaveMaterializedSession(&snapshot.Materialized); err != nil {
		t.Fatal(err)
	}
	pending(view, "second-assessment", true)
	assessment.Status = core.StatusAssessed
	snapshot.Operational.Mut().Assessment = &assessment
	observation, ok := sessionruntime.DelegationObservationFromView(&view)
	if !ok || observation.Outcome == nil {
		t.Fatalf("observation = %#v", observation)
	}
	backend := backendFor(view)
	for range 2 {
		if err := backend.reconcileParentReports(t.Context(), "parent-1"); err != nil {
			t.Fatal(err)
		}
	}
	events, err := store.PendingMailboxEvents(10)
	if err != nil || len(events) != 1 {
		t.Fatalf("events = %#v, %v", events, err)
	}
	var event core.MailboxEvent
	if err := json.Unmarshal([]byte(events[0].EventJSON), &event); err != nil {
		t.Fatal(err)
	}
	body, ok := event.Body.(core.MailboxEventBodySubagentFinished)
	if !ok || body.Report.State != "failed" || body.Report.Output == nil || !strings.Contains(*body.Report.Output, "Selected model is at capacity") {
		t.Fatalf("event = %#v", event)
	}
}
