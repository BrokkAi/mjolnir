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

func markReviewerFixture(t *testing.T, id string, provisioning bool) {
	t.Helper()
	state, err := store.LoadState()
	if err != nil {
		t.Fatal(err)
	}
	relation, ok := state.Subagents.Get(id)
	if !ok {
		t.Fatal("missing relation")
	}
	relation.Kind = core.SubagentKindReviewer
	state.Subagents.Insert(id, relation)
	if provisioning {
		record, ok := state.Sessions.Get(id)
		if !ok {
			t.Fatal("missing session")
		}
		record.State = core.SessionStateProvisioning
		state.Sessions.Insert(id, record)
	}
	if err := store.SaveState(&state); err != nil {
		t.Fatal(err)
	}
}
func TestReviewerChildrenArePrivateToTheReviewHost(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	storeParentAndChild(t, "child-1")
	markReviewerFixture(t, "child-1", false)
	conversation := core.MaterializedSessionEmpty("child-1")
	conversation.AppliedEventOrdinal = 9
	conversation.AppliedEventDigest = fmt.Sprintf("%064x", 9)
	turn := finishedTurnOutcome("review")
	start, accepted := uint64(3), uint64(7)
	turn.TurnStartPosition = &start
	turn.CompletedOrdinal = 9
	turn.AcceptedOrdinal = &accepted
	conversation.LastTurnOutcome = &turn
	if err := store.SaveMaterializedSession(&conversation); err != nil {
		t.Fatal(err)
	}
	recorded, err := store.RecordSubagentHandback("child-1", &core.SubagentHandback{CommandID: "review", Message: "private JSON result", RecordedAtMs: 1})
	if err != nil || !recorded {
		t.Fatalf("recorded = %v, %v", recorded, err)
	}
	parent := continuationTestView("parent-1", false)
	parent.Snapshot.Materialized.Execution = core.MaterializedExecutionStateRunning{StartedAtMs: 1}
	parent.Snapshot.Materialized.ActiveTurn = &core.MaterializedTurn{CommandID: "parent-turn", TurnStartPosition: 3, StartedAtMs: 1}
	backend := NewApiBackend(client.NewSessionControl(parkingViewControl{id: "parent-1", view: parent}), func(string) (core.SessionState, bool) { return core.SessionStateRunning, true }, newParkingTestExports(core.SessionStateParked, nil, false))
	result := backend.executeSubagentToolPrepared(t.Context(), "parent-1", core.SubagentToolRequest{RequestID: "list-workers", CreatedAtMs: 1, Action: core.SubagentToolActionListAgents{}}, nil, nil, core.PeerEvidenceFromMailbox(false), nil)
	if result.IsError {
		t.Fatal(result.Message)
	}
	var body map[string]any
	if err := json.Unmarshal([]byte(result.Message), &body); err != nil {
		t.Fatal(err)
	}
	agents, ok := body["agents"].([]any)
	if !ok || len(agents) != 0 {
		t.Fatalf("body = %v", body)
	}
	if err := backend.reconcileParentReports(t.Context(), "parent-1"); err != nil {
		t.Fatal(err)
	}
	pending, err := store.PendingMailboxEvents(10)
	if err != nil || len(pending) != 0 {
		t.Fatalf("pending = %#v, %v", pending, err)
	}
}
func TestSendMessageCannotQueueInputForAReviewChildDuringStartup(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	storeParentAndChild(t, "review-child")
	markReviewerFixture(t, "review-child", true)
	peer := apiParentRecord("peer-1", "peer")
	if err := store.SaveSession(&peer); err != nil {
		t.Fatal(err)
	}
	manager, err := sessionruntime.SpawnSessionManager(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err := manager.Control.RestoreStarting(t.Context(), "review-child"); err != nil {
		t.Fatal(err)
	}
	backend := NewApiBackend(manager.Control.Client(), func(string) (core.SessionState, bool) { return core.SessionStateRunning, true }, newParkingTestExports(core.SessionStateRunning, nil, true))
	for _, sender := range []string{"parent-1", "peer-1"} {
		request := core.SubagentToolRequest{RequestID: sender + "-send", CreatedAtMs: 1, Action: core.SubagentToolActionSendMessage{ChildSessionID: "review-child", Message: "unexpected input"}}
		answer := backend.executeSubagentToolPrepared(t.Context(), sender, request, nil, nil, core.PeerEvidenceFromMailbox(false), nil)
		if !answer.IsError || !strings.Contains(answer.Message, "target session review-child does not exist or was destroyed") {
			t.Fatalf("%s = %#v", sender, answer)
		}
	}
	next, err := store.NextStartupDelivery("review-child")
	if err != nil || next != nil {
		t.Fatalf("startup = %#v, %v", next, err)
	}
	pending, err := store.PendingMailboxEvents(10)
	if err != nil || len(pending) != 0 {
		t.Fatalf("pending = %#v, %v", pending, err)
	}
	if err := manager.Shutdown.Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}
}
