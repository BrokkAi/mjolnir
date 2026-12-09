package daemon

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func locallyReportableChildFixture(t *testing.T, id string) core.MaterializedSession {
	t.Helper()
	storeParentAndChild(t, id)
	conversation := core.MaterializedSessionEmpty(id)
	conversation.AppliedEventOrdinal = 9
	conversation.AppliedEventDigest = fmt.Sprintf("%064x", 9)
	turn := finishedTurnOutcome("task-1")
	conversation.LastTurnOutcome = &turn
	if err := store.SaveMaterializedSession(&conversation); err != nil {
		t.Fatal(err)
	}
	recorded, err := store.RecordSubagentHandback(id, &core.SubagentHandback{CommandID: "task-1", Message: "done", RecordedAtMs: 2})
	if err != nil || !recorded {
		t.Fatalf("handback = %v, %v", recorded, err)
	}
	return conversation
}
func TestReconcileRecordsLocalFinishMailAndHoldsParkingUntilParentTurnEnds(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	conversation := locallyReportableChildFixture(t, "child-1")
	identity := core.SubagentFinishIdentity{Kind: core.SubagentFinishIdentityTurn, StartPosition: 3, CompletedOrdinal: 9, State: "completed"}
	key := core.SubagentReportKey("parent-1", "child-1", &identity)
	child := continuationTestView("child-1", false)
	child.Snapshot.Materialized = conversation
	accepted := uint64(9)
	child.Snapshot.Operational.Mut().LocallyReportedFinishes = []core.LocalFinishReceipt{{CompletedOrdinal: 9, CommandID: "task-1", EventKey: key, Identity: identity, ParentAcceptedOrdinal: &accepted}}
	parent := continuationTestView("parent-1", false)
	parent.Snapshot.Operational.Mut().LatestOrdinal = 5
	parent.Snapshot.Operational.Mut().UndeliveredMailboxEventKeys = []string{key}
	parent.Snapshot.Materialized.Execution = core.MaterializedExecutionStateRunning{StartedAtMs: 0}
	views := &parkingMultiControl{views: map[string]client.ManagedSessionView{"child-1": child, "parent-1": parent}}
	backend := NewApiBackend(client.NewSessionControl(views), func(string) (core.SessionState, bool) { return core.SessionStateRunning, true }, newParkingTestExports(core.SessionStateRunning, nil, true))
	result, err := backend.reconcileChildReport(t.Context(), "parent-1", "child-1", 9)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := result.(childReportTold); !ok {
		t.Fatalf("result = %#v", result)
	}
	pending, err := store.PendingMailboxEvents(10)
	if err != nil || len(pending) != 0 {
		t.Fatalf("pending = %#v, %v", pending, err)
	}
	mail, err := store.LoadReportMail("parent-1", "child-1")
	if err != nil || mail == nil || mail.Key != key || mail.AcceptedOrdinal == nil || *mail.AcceptedOrdinal != 9 {
		t.Fatalf("mail = %#v, %v", mail, err)
	}
	conn, err := store.OpenConnection(store.DatabasePath())
	if err != nil {
		t.Fatal(err)
	}
	var acceptedAt *string
	var acceptedOrdinal *int64
	var eventJSON string
	if err := conn.QueryRow(`SELECT accepted_at, accepted_ordinal, event_json FROM mailbox_outbox WHERE event_key=?1`, key).Scan(&acceptedAt, &acceptedOrdinal, &eventJSON); err != nil {
		t.Fatal(err)
	}
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	if acceptedAt == nil || acceptedOrdinal == nil || *acceptedOrdinal != 9 {
		t.Fatalf("receipt = %v, %v", acceptedAt, acceptedOrdinal)
	}
	var event core.MailboxEvent
	if err := json.Unmarshal([]byte(eventJSON), &event); err != nil {
		t.Fatal(err)
	}
	body, ok := event.Body.(core.MailboxEventBodySubagentFinished)
	if !ok || len(body.Report.MessageDeliveries) != 0 || body.Report.Output == nil || *body.Report.Output != "done" {
		t.Fatalf("event = %#v", event)
	}
	live := core.WorkLiveness{CompletedOrdinal: 9, Alive: 2, CheckedAtMs: 1}
	waiting, err := backend.ParkWaitsForParentTurn(t.Context(), "parent-1", "child-1", 9, &live)
	if err != nil || !waiting {
		t.Fatalf("waiting = %v, %v", waiting, err)
	}
	views.mu.Lock()
	parent = views.views["parent-1"]
	parent.Snapshot.Operational.Mut().LatestOrdinal = 9
	parent.Snapshot.Operational.Mut().UndeliveredMailboxEventKeys = nil
	parent.Snapshot.Materialized.Execution = core.MaterializedExecutionStateIdle{}
	views.views["parent-1"] = parent
	views.mu.Unlock()
	waiting, err = backend.ParkWaitsForParentTurn(t.Context(), "parent-1", "child-1", 9, &live)
	if err != nil || waiting {
		t.Fatalf("waiting = %v, %v", waiting, err)
	}
}
func TestReconcileUsesACorrectionKeyForARaceWindowPeerFinish(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	identity := core.SubagentFinishIdentity{Kind: core.SubagentFinishIdentityTurn, StartPosition: 3, CompletedOrdinal: 9, State: "completed"}
	fixture := func(id string, protocol uint32) *ApiBackend {
		t.Helper()
		conversation := locallyReportableChildFixture(t, id)
		wake := finishedTurnOutcome("mailbox-wake-12345678")
		four, five := uint64(4), uint64(5)
		wake.AcceptedOrdinal = &four
		wake.TurnStartPosition = &five
		wake.CompletedOrdinal = 6
		wake.Outcome = core.TurnOutcomeKindCompleted{StopReason: core.PromptUnansweredStopReason}
		encoded, err := json.Marshal(map[string]any{"raw_outcome": wake})
		if err != nil {
			t.Fatal(err)
		}
		conn, err := store.OpenConnection(store.DatabasePath())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := conn.Exec(`INSERT INTO session_turn_usage VALUES (?1,?2,?3,?4,?5)`, id, wake.CommandID, wake.CompletedOrdinal, wake.TurnStartPosition, string(encoded)); err != nil {
			t.Fatal(err)
		}
		if _, err := conn.Exec(`INSERT INTO mailbox_delivery_state(session_id,event_key,from_parent,delivery_path,carrier_command_id,updated_at_ms) VALUES (?1,'parent-mail-1',1,'wake','mailbox-wake-12345678',1)`, id); err != nil {
			t.Fatal(err)
		}
		if err := conn.Close(); err != nil {
			t.Fatal(err)
		}
		view := continuationTestView(id, false)
		view.Snapshot.Materialized = conversation
		view.Snapshot.Operational.Mut().RelayProtocolVersion = &protocol
		exports := newParkingTestExports(core.SessionStateRunning, nil, true)
		exports.mu.Lock()
		exports.records[id] = apiParentRecord(id, "helper")
		exports.mu.Unlock()
		backend := NewApiBackend(client.NewSessionControl(parkingViewControl{id: id, view: view}), func(string) (core.SessionState, bool) { return core.SessionStateRunning, true }, exports)
		return &backend
	}
	protocol := core.RelayColocatedP2PProtocol
	backend := fixture("child-1", protocol)
	result, err := backend.reconcileChildReport(t.Context(), "parent-1", "child-1", 9)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := result.(childReportTold); !ok {
		t.Fatalf("result = %#v", result)
	}
	correction := core.SubagentUnansweredCorrectionKey("parent-1", "child-1", &identity)
	standard := core.SubagentReportKey("parent-1", "child-1", &identity)
	if correction == standard {
		t.Fatal("correction key equals standard")
	}
	events, err := store.PendingMailboxEvents(10)
	if err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, row := range events {
		var event core.MailboxEvent
		if err := json.Unmarshal([]byte(row.EventJSON), &event); err != nil {
			t.Fatal(err)
		}
		if event.Key != correction {
			continue
		}
		found = true
		if !strings.HasPrefix(event.Key, "subagent-finished-unanswered-") {
			t.Fatalf("key = %s", event.Key)
		}
		body, ok := event.Body.(core.MailboxEventBodySubagentFinished)
		if !ok || body.Report.ChildSessionID != "child-1" || !reflect.DeepEqual(body.Report.UnansweredEventKeys, []string{"parent-mail-1"}) {
			t.Fatalf("event = %#v", event)
		}
	}
	if !found {
		t.Fatal("correction absent")
	}
	mail, err := store.LoadReportMail("parent-1", "child-1")
	if err != nil || mail == nil || mail.Key != correction || mail.AcceptedOrdinal != nil {
		t.Fatalf("mail = %#v, %v", mail, err)
	}
	backend = fixture("child-2", protocol-1)
	result, err = backend.reconcileChildReport(t.Context(), "parent-1", "child-2", 9)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := result.(childReportTold); !ok {
		t.Fatalf("result = %#v", result)
	}
	standard = core.SubagentReportKey("parent-1", "child-2", &identity)
	events, err = store.PendingMailboxEvents(10)
	if err != nil {
		t.Fatal(err)
	}
	found = false
	for _, row := range events {
		if row.EventKey == standard {
			found = true
		}
	}
	if !found {
		t.Fatalf("standard key %s absent: %#v", standard, events)
	}
}
