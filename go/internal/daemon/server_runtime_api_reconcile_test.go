package daemon

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func recordFinishedChildFixture(t *testing.T, id, command, message string, start, completed, accepted uint64) {
	t.Helper()
	conversation := core.MaterializedSessionEmpty(id)
	conversation.AppliedEventOrdinal = completed
	conversation.AppliedEventDigest = fmt.Sprintf("%064x", completed)
	turn := finishedTurnOutcome(command)
	turn.TurnStartPosition = &start
	turn.CompletedOrdinal = completed
	turn.AcceptedOrdinal = &accepted
	conversation.LastTurnOutcome = &turn
	if err := store.SaveMaterializedSession(&conversation); err != nil {
		t.Fatal(err)
	}
	recorded, err := store.RecordSubagentHandback(id, &core.SubagentHandback{CommandID: command, Message: message, RecordedAtMs: 1})
	if err != nil || !recorded {
		t.Fatalf("handback = %v, %v", recorded, err)
	}
}
func activeReportBackend(queueError *string) (*ApiBackend, *parkingTestExports) {
	view := continuationTestView("parent-1", false)
	view.Snapshot.SubagentQueueError = queueError
	view.Snapshot.Materialized.Execution = core.MaterializedExecutionStateRunning{StartedAtMs: 1}
	accepted := uint64(2)
	view.Snapshot.Materialized.ActiveTurn = &core.MaterializedTurn{CommandID: "parent-turn", AcceptedOrdinal: &accepted, TurnStartPosition: 3, StartedAtMs: 1}
	exports := newParkingTestExports(core.SessionStateParked, nil, false)
	backend := NewApiBackend(client.NewSessionControl(parkingViewControl{id: "parent-1", view: view}), func(string) (core.SessionState, bool) { return core.SessionStateRunning, true }, exports)
	return &backend, exports
}
func TestReportReconcileFailsWhileTheParentQueueConnectsAndARetryRecovers(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	storeParentAndChild(t, "child-1")
	recordFinishedChildFixture(t, "child-1", "task-1", "report after the queue connects", 3, 9, 7)
	connecting := core.DelegationQueueConnecting
	backend, _ := activeReportBackend(&connecting)
	err := backend.reconcileParentReports(t.Context(), "parent-1")
	var pendingQueue *delegationQueueConnecting
	if err == nil || !errors.As(err, &pendingQueue) {
		t.Fatalf("connecting error = %v", err)
	}
	failed := "delegation queue synchronization failed: hello timed out"
	backend, _ = activeReportBackend(&failed)
	err = backend.reconcileParentReports(t.Context(), "parent-1")
	if err == nil || errors.As(err, &pendingQueue) || !strings.Contains(err.Error(), "hello timed out") {
		t.Fatalf("failure = %v", err)
	}
	pending, err := store.PendingMailboxEvents(10)
	if err != nil || len(pending) != 0 {
		t.Fatalf("pending = %#v, %v", pending, err)
	}
	backend, _ = activeReportBackend(nil)
	if err := backend.reconcileParentReports(t.Context(), "parent-1"); err != nil {
		t.Fatal(err)
	}
	pending, err = store.PendingMailboxEvents(10)
	if err != nil || len(pending) != 1 || !strings.Contains(pending[0].EventJSON, "report after the queue connects") {
		t.Fatalf("pending = %#v, %v", pending, err)
	}
}
func TestReportReconcileHoldsAFinishedChildUntilItsReviewCloses(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	storeParentAndChild(t, "child-1")
	recordFinishedChildFixture(t, "child-1", "task-1", "report after the verdict", 3, 9, 7)
	backend, exports := activeReportBackend(nil)
	exports.awaitingReview.Store(true)
	if err := backend.reconcileParentReports(t.Context(), "parent-1"); err != nil {
		t.Fatal(err)
	}
	pending, err := store.PendingMailboxEvents(10)
	if err != nil || len(pending) != 0 {
		t.Fatalf("pending = %#v, %v", pending, err)
	}
	exports.awaitingReview.Store(false)
	if err := backend.reconcileParentReports(t.Context(), "parent-1"); err != nil {
		t.Fatal(err)
	}
	pending, err = store.PendingMailboxEvents(10)
	if err != nil || len(pending) != 1 || !strings.Contains(pending[0].EventJSON, "report after the verdict") {
		t.Fatalf("pending = %#v, %v", pending, err)
	}
}
func TestChildListingsAndReportsCarryTheChildsLiveName(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	storeParentAndChild(t, "child-1")
	recordFinishedChildFixture(t, "child-1", "task-1", "all done", 3, 9, 7)
	backend, exports := activeReportBackend(nil)
	exports.mu.Lock()
	child := exports.records["child-1"]
	name := "Renamed child"
	child.SessionTitleOverride = &name
	exports.records["child-1"] = child
	exports.mu.Unlock()
	// The finished child is settled parked, which the default listing omits.
	answer := backend.executeSubagentToolPrepared(t.Context(), "parent-1", core.SubagentToolRequest{RequestID: "observe", Action: core.SubagentToolActionListAgents{IncludeParked: true}}, nil, nil, core.PeerEvidenceFromMailbox(false), nil)
	if answer.IsError {
		t.Fatal(answer.Message)
	}
	var listing map[string]any
	if err := json.Unmarshal([]byte(answer.Message), &listing); err != nil {
		t.Fatal(err)
	}
	agents, ok := listing["agents"].([]any)
	if !ok || len(agents) == 0 {
		t.Fatalf("listing = %v", listing)
	}
	entry := agents[0].(map[string]any)
	if entry["name"] != "Renamed child" || entry["task_name"] != "audit deps" || entry["child_session_id"] != "child-1" {
		t.Fatalf("entry = %v", entry)
	}
	if err := backend.reconcileParentReports(t.Context(), "parent-1"); err != nil {
		t.Fatal(err)
	}
	pending, err := store.PendingMailboxEvents(10)
	if err != nil || len(pending) != 1 {
		t.Fatalf("pending = %#v, %v", pending, err)
	}
	var event core.MailboxEvent
	if err := json.Unmarshal([]byte(pending[0].EventJSON), &event); err != nil {
		t.Fatal(err)
	}
	body, ok := event.Body.(core.MailboxEventBodySubagentFinished)
	if !ok || body.Report.ChildName == nil || *body.Report.ChildName != "Renamed child" || body.Report.TaskName != "audit deps" {
		t.Fatalf("event = %#v", event)
	}
	rendered := core.RenderMailboxEvent(&event)
	if !strings.Contains(rendered, "child task Renamed child finished (child-1).") || strings.Contains(rendered, "audit deps") {
		t.Fatalf("rendered = %s", rendered)
	}
}
