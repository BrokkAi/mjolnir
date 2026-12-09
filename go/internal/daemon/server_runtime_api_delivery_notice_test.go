package daemon

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

type deliveryFixture struct {
	id                 string
	created, completed int64
	body               map[string]any
}

func parentWithDeliveriesFixture(t *testing.T, deliveries []deliveryFixture) client.ManagedSessionView {
	t.Helper()
	parent := continuationTestView("parent-1", false)
	var completions []core.SubagentCompletion
	for _, d := range deliveries {
		body := core.DeepClone(d.body)
		body["child_session_id"] = "child-1"
		body["created_at_ms"] = d.created
		encoded, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		result := core.SubagentToolResult{RequestID: d.id, CompletedAtMs: d.completed, IsError: body["status"] == "failed", Message: string(encoded)}
		completions = append(completions, core.SubagentCompletionFrom(&result))
	}
	parent.Snapshot.SubagentCompletions = core.NewSharedSnapshot(completions)
	return parent
}
func reportBackendForView(view client.ManagedSessionView, exports *parkingTestExports) *ApiBackend {
	backend := NewApiBackend(client.NewSessionControl(parkingViewControl{id: "parent-1", view: view}), func(string) (core.SessionState, bool) { return core.SessionStateRunning, true }, exports)
	return &backend
}

// Hard-won: #1459: a failed message was never reported once a newer message to the same child had been delivered.
func TestAnOlderMessageThatFailsAfterANewerOneWasDeliveredIsReportedOnce(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	storeParentAndChild(t, "child-1")
	conversation := core.MaterializedSessionEmpty("child-1")
	conversation.AppliedEventOrdinal = 9
	conversation.AppliedEventDigest = fmt.Sprintf("%064x", 9)
	conversation.Execution = core.MaterializedExecutionStateRunning{StartedAtMs: 1}
	if err := store.SaveMaterializedSession(&conversation); err != nil {
		t.Fatal(err)
	}
	notReady := "child was not ready for queued message within 30 minutes"
	parent := parentWithDeliveriesFixture(t, []deliveryFixture{{"newer", 2, 3, map[string]any{"status": "submitted", "turn_id": 12}}, {"older", 1, 4, map[string]any{"status": "failed", "error": notReady}}})
	backend := reportBackendForView(parent, newParkingTestExports(core.SessionStateRunning, nil, false))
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
	if !ok || body.Report.State != "running" || body.Report.Finished {
		t.Fatalf("event = %#v", event)
	}
	if rendered := core.RenderMailboxEvent(&event); !strings.Contains(rendered, "Message older failed: "+notReady) {
		t.Fatalf("rendered = %s", rendered)
	}
}

// Hard-won: #1459: a reconcile that could not read the parent's queue told again a finish and failures reported before the upgrade.
func TestToldFinishesAndFailuresAreNotToldAgainWhateverTheParentQueueShows(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	storeParentAndChild(t, "child-1")
	failedTurn := func(ordinal uint64) {
		t.Helper()
		conversation := core.MaterializedSessionEmpty("child-1")
		conversation.AppliedEventOrdinal = ordinal
		conversation.AppliedEventDigest = fmt.Sprintf("%064x", ordinal)
		turn := finishedTurnOutcome("task")
		turn.CompletedOrdinal = ordinal
		turn.Outcome = core.TurnOutcomeKindRejected{Message: "ACP prompt returned no session updates"}
		conversation.LastTurnOutcome = &turn
		if err := store.SaveMaterializedSession(&conversation); err != nil {
			t.Fatal(err)
		}
	}
	failedTurn(9)
	earlier := map[string]any{"status": "failed", "error": "restart refused"}
	newest := map[string]any{"status": "failed", "error": "login refused"}
	withFailures := func() client.ManagedSessionView {
		return parentWithDeliveriesFixture(t, []deliveryFixture{{"earlier", 1, 2, earlier}, {"newest", 3, 4, newest}})
	}
	exports := newParkingTestExports(core.SessionStateParked, nil, false)
	detail := "Message newest: login refused"
	ordinal := uint64(9)
	marker := core.SubagentFinishIdentity{Kind: core.SubagentFinishIdentityTerminal, State: "failed", Detail: &detail, LastCompletedOrdinal: &ordinal}
	first, err := json.Marshal(map[string]any{"request_id": "earlier", "status": "failed", "error": "restart refused"})
	if err != nil {
		t.Fatal(err)
	}
	second, err := json.Marshal(map[string]any{"request_id": "newest", "status": "failed", "error": "login refused"})
	if err != nil {
		t.Fatal(err)
	}
	report := core.SubagentFinishedReport{ChildSessionID: "child-1", TaskName: "audit deps", State: "failed", Finished: true, MessageDeliveries: []json.RawMessage{first, second}}
	if err := store.EnqueueSubagentReports("parent-1", []store.SubagentFinishReport{{Identity: marker, Report: report}}, nil); err != nil {
		t.Fatal(err)
	}
	count := func() int {
		t.Helper()
		events, err := store.PendingMailboxEvents(10)
		if err != nil {
			t.Fatal(err)
		}
		return len(events)
	}
	unknown := reportBackendForView(client.ManagedSessionView{}, exports)
	if err := unknown.reconcileParentReports(t.Context(), "parent-1"); err != nil {
		t.Fatal(err)
	}
	status, err := unknown.reconcileChildReport(t.Context(), "parent-1", "child-1", 9)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := status.(childReportTold); !ok || count() != 1 {
		t.Fatalf("status = %#v, count %d", status, count())
	}
	if err := reportBackendForView(withFailures(), exports).reconcileParentReports(t.Context(), "parent-1"); err != nil {
		t.Fatal(err)
	}
	if count() != 1 {
		t.Fatalf("repeat count = %d", count())
	}
	failedTurn(10)
	if err := reportBackendForView(continuationTestView("parent-1", false), exports).reconcileParentReports(t.Context(), "parent-1"); err != nil {
		t.Fatal(err)
	}
	if count() != 2 {
		t.Fatalf("new finish count = %d", count())
	}
	if err := reportBackendForView(withFailures(), exports).reconcileParentReports(t.Context(), "parent-1"); err != nil {
		t.Fatal(err)
	}
	if count() != 2 {
		t.Fatalf("failure replay count = %d", count())
	}
}
