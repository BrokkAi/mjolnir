package daemon

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func TestReconcileSyncsWorkerRecordedHandbacksBeforeJudging(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	storeParentAndChild(t, "child-1")
	conversation := core.MaterializedSessionEmpty("child-1")
	conversation.AppliedEventOrdinal = 9
	conversation.AppliedEventDigest = fmt.Sprintf("%064x", 9)
	turn := finishedTurnOutcome("task-1")
	conversation.LastTurnOutcome = &turn
	if err := store.SaveMaterializedSession(&conversation); err != nil {
		t.Fatal(err)
	}
	report, err := store.LoadSubagentReport("child-1")
	if err != nil || report.Handback != nil {
		t.Fatalf("report = %#v, %v", report, err)
	}
	legacy := core.SubagentHandback{CommandID: "task-1", Message: "old daemon report", RecordedAtMs: 1}
	if recorded, err := store.RecordSubagentHandback("child-1", &legacy); err != nil || !recorded {
		t.Fatalf("seed legacy report: %v, %v", recorded, err)
	}
	view := continuationTestView("child-1", false)
	view.Snapshot.Materialized = conversation
	protocol := core.RelayProtocolVersion
	op := view.Snapshot.Operational.Mut()
	op.RelayProtocolVersion = &protocol
	op.RecordedHandbacks = []core.SubagentHandback{{CommandID: "task-1", Message: "the worker's report", RecordedAtMs: 2}}
	backend := NewApiBackend(client.NewSessionControl(parkingViewControl{id: "child-1", view: view}), func(string) (core.SessionState, bool) { return core.SessionStateRunning, true }, newParkingTestExports(core.SessionStateRunning, nil, true))
	result, err := backend.reconcileChildReport(t.Context(), "parent-1", "child-1", 9)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := result.(childReportTold); !ok {
		t.Fatalf("result = %#v", result)
	}
	report, err = store.LoadSubagentReport("child-1")
	if err != nil || report.Handback == nil || report.Handback.Message != "the worker's report" {
		t.Fatalf("report = %#v, %v", report, err)
	}
	stored, err := store.LoadSubagentTurnHandback("child-1", "task-1")
	if err != nil || stored == nil || stored.Message != "the worker's report" || stored.RecordedAtMs != 2 {
		t.Fatalf("turn report = %#v, %v", stored, err)
	}
	events, err := store.PendingMailboxEvents(10)
	if err != nil {
		t.Fatal(err)
	}
	var found *core.SubagentFinishedReport
	for _, row := range events {
		var event core.MailboxEvent
		if err := json.Unmarshal([]byte(row.EventJSON), &event); err != nil {
			t.Fatal(err)
		}
		if body, ok := event.Body.(core.MailboxEventBodySubagentFinished); ok {
			found = body.Report
			break
		}
	}
	if found == nil || found.Output == nil || *found.Output != "the worker's report" {
		t.Fatalf("report = %#v", found)
	}
}

func TestSyncChildHandbacksReconcilesBatch(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	storeParentAndChild(t, "child-1")
	matching := core.SubagentHandback{CommandID: "turn-a", Message: "same", RecordedAtMs: 1}
	conflicting := core.SubagentHandback{CommandID: "turn-b", Message: "old", RecordedAtMs: 2}
	historical := core.SubagentHandback{CommandID: "historical", Message: "old history", RecordedAtMs: 0}
	for _, report := range []core.SubagentHandback{historical, matching, conflicting} {
		if recorded, err := store.RecordSubagentHandback("child-1", &report); err != nil || !recorded {
			t.Fatalf("seed report: %v, %v", recorded, err)
		}
	}
	winner := core.SubagentHandback{CommandID: "turn-b", Message: "worker", RecordedAtMs: 3}
	missing := core.SubagentHandback{CommandID: "turn-c", Message: "new", RecordedAtMs: 4}
	op := &core.RelayOperationalState{RecordedHandbacks: []core.SubagentHandback{matching, winner, missing}}
	if err := syncChildHandbacksFromView(t.Context(), "child-1", op); err != nil {
		t.Fatal(err)
	}
	stored, err := store.LoadSubagentTurnHandbacks("child-1", op.RecordedHandbacks)
	if err != nil {
		t.Fatal(err)
	}
	if _, exists := stored[historical.CommandID]; exists {
		t.Fatalf("historical report included: %#v", stored)
	}
	for _, expected := range op.RecordedHandbacks {
		if got := stored[expected.CommandID]; got != expected {
			t.Fatalf("turn %s = %#v, want %#v", expected.CommandID, got, expected)
		}
	}
}
