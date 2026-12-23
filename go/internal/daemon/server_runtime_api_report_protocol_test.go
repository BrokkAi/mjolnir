package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func TestReconcileCancelledChildReportDoesNotWakeParent(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	requested := core.OutcomeReasonRequestedCancellation
	lost := core.OutcomeReasonOwnerLostOnRestart
	cases := []struct {
		id, command, state, intent string
		outcome                    core.TurnOutcomeKind
		receipt, handback, wake    bool
	}{
		{"cancelled-child", "task-1", "interrupted", "task-1", core.TurnOutcomeKindCompleted{StopReason: "Cancelled"}, true, false, false},
		{"completed-child", "task-1", "completed", "", core.TurnOutcomeKindCompleted{StopReason: "end_turn"}, false, true, true},
		{"lost-child", "task-1", "interrupted", "task-1", core.TurnOutcomeKindInterrupted{Message: "worker restarted", Reason: &lost}, true, false, true},
		{"empty-wake-child", "mailbox-wake-12345678", "completed", "mailbox-wake-12345678", core.TurnOutcomeKindInterrupted{Message: "cancelled", Reason: &requested}, true, false, false},
		{"single-cancel-child", "task-1", "interrupted", "", core.TurnOutcomeKindCompleted{StopReason: "Cancelled"}, true, false, true},
		{"unrelated-receipt-child", "task-1", "interrupted", "other-turn", core.TurnOutcomeKindCompleted{StopReason: "Cancelled"}, true, false, true},
		{"failed-submit-child", "task-1", "interrupted", "task-1", core.TurnOutcomeKindCompleted{StopReason: "Cancelled"}, false, false, true},
	}
	backend, exports := activeReportBackend(nil)
	for _, child := range cases {
		storeParentAndChild(t, child.id)
		conversation := core.MaterializedSessionEmpty(child.id)
		conversation.AppliedEventOrdinal = 9
		conversation.AppliedEventDigest = fmt.Sprintf("%064x", 9)
		turn := finishedTurnOutcome(child.command)
		accepted := uint64(7)
		turn.AcceptedOrdinal = &accepted
		turn.Outcome = child.outcome
		conversation.LastTurnOutcome = &turn
		if err := store.SaveMaterializedSession(&conversation); err != nil {
			t.Fatal(err)
		}
		if child.receipt || child.intent != "" {
			id, err := core.NewCommandID("interrupt-turn")
			if err != nil {
				t.Fatal(err)
			}
			if child.intent != "" {
				if err := store.RecordDescendantInterrupt(child.id, id, child.intent); err != nil {
					t.Fatal(err)
				}
			}
			if child.receipt {
				conn, err := store.OpenConnection(store.DatabasePath())
				if err != nil {
					t.Fatal(err)
				}
				_, err = conn.Exec(`INSERT INTO materialized_accepted_commands(session_id,command_id,accepted_ordinal,command_digest) VALUES (?1,?2,8,'digest')`, child.id, id)
				closeErr := conn.Close()
				if err != nil || closeErr != nil {
					t.Fatalf("insert receipt: %v; close: %v", err, closeErr)
				}
			}
		}
		if child.handback {
			recorded, err := store.RecordSubagentHandback(child.id, &core.SubagentHandback{CommandID: child.command, Message: "done", RecordedAtMs: 1})
			if err != nil || !recorded {
				t.Fatalf("handback = %v, %v", recorded, err)
			}
		}
		record := apiParentRecord(child.id, "helper")
		record.State = core.SessionStateParked
		exports.mu.Lock()
		exports.records[child.id] = record
		exports.mu.Unlock()
	}
	if err := backend.reconcileParentReports(t.Context(), "parent-1"); err != nil {
		t.Fatal(err)
	}
	rows, err := store.PendingMailboxEvents(10)
	if err != nil || len(rows) != len(cases) {
		t.Fatalf("pending = %#v, %v; want %d reports", rows, err, len(cases))
	}
	expected := make(map[string]struct {
		state string
		wake  bool
	}, len(cases))
	for _, child := range cases {
		expected[child.id] = struct {
			state string
			wake  bool
		}{child.state, child.wake}
	}
	for _, row := range rows {
		var event core.MailboxEvent
		if err := json.Unmarshal([]byte(row.EventJSON), &event); err != nil {
			t.Fatal(err)
		}
		body, ok := event.Body.(core.MailboxEventBodySubagentFinished)
		if !ok || body.Report == nil || row.TargetSessionID != "parent-1" {
			t.Fatalf("unexpected report: %#v, %#v", row, event)
		}
		report := body.Report
		want, found := expected[report.ChildSessionID]
		if !found {
			t.Errorf("unexpected or duplicate child report: %#v", report)
			continue
		}
		delete(expected, report.ChildSessionID)
		if report.State != want.state || event.Wake != want.wake {
			t.Errorf("%s report state = %q, wake = %v; want %q, %v", report.ChildSessionID, report.State, event.Wake, want.state, want.wake)
		}
	}
	if len(expected) != 0 {
		t.Errorf("missing reports: %v", expected)
	}
	// A stale Interrupt All must not promise silence after the original
	// single cancellation has already issued its waking report.
	if err := store.RecordDescendantInterrupt("single-cancel-child", "late", "task-1"); err == nil || !strings.Contains(err.Error(), "already reported") {
		t.Fatalf("late interrupt = %v", err)
	}
}

func TestReportReconcileRecoversUnreportedFinishesAndIgnoresParentOptOut(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	storeParentAndChild(t, "child-1")
	recordFinishedChildFixture(t, "child-1", "task-1", "report recovered after restart", 3, 9, 7)
	backend, exports := activeReportBackend(nil)
	exports.mu.Lock()
	parent := exports.records["parent-1"]
	parent.NoGithubEvents = true
	exports.records["parent-1"] = parent
	exports.mu.Unlock()
	for range 2 {
		if err := backend.reconcileParentReports(t.Context(), "parent-1"); err != nil {
			t.Fatal(err)
		}
	}
	pending, err := store.PendingMailboxEvents(10)
	if err != nil || len(pending) != 1 {
		t.Fatalf("pending = %#v, %v", pending, err)
	}
	if pending[0].TargetSessionID != "parent-1" || !pending[0].Unpark {
		t.Fatalf("row = %#v", pending[0])
	}
	var event core.MailboxEvent
	if err := json.Unmarshal([]byte(pending[0].EventJSON), &event); err != nil {
		t.Fatal(err)
	}
	body, ok := event.Body.(core.MailboxEventBodySubagentFinished)
	if !event.Wake || !ok || body.Report.Output == nil || *body.Report.Output != "report recovered after restart" || body.Report.TaskName != "audit deps" || body.Report.Parked == nil || !*body.Report.Parked {
		t.Fatalf("event = %#v", event)
	}
	relation, err := store.LoadSubagent("child-1")
	if err != nil || relation == nil || relation.ReportedFinish == nil {
		t.Fatalf("relation = %#v, %v", relation, err)
	}
	for _, protocol := range []uint32{32, 33, 40, core.RelaySubagentFinishedProtocol, core.RelayFinishFactsProtocol} {
		remote, err := sessionruntime.SpawnRemoteSessionManager(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		defer remote.Shutdown.Close()
		remote.Targets.SendReplace([]sessiontypes.RelaySessionTarget{{SessionID: "parent-1", Spec: core.NewCommandSpec("true", nil)}})

		view := continuationTestView("parent-1", false)
		view.Snapshot.Operational.Mut().RelayProtocolVersion = &protocol
		if err := remote.Publisher.Publish(t.Context(), "parent-1", view); err != nil {
			t.Fatal(err)
		}
		if _, err := remote.Control.Client().WaitForSession(t.Context(), "parent-1", 5*time.Second); err != nil {
			t.Fatal(err)
		}
		machine := core.DeliveryRecover("parent-1", []core.DeliveryRow{{Key: event.Key}})
		core.DeliveryStep(&machine, core.DeliveryEventSweep{AttemptID: "attempt"})
		type outcome struct {
			result sweepDelivery
			err    error
		}
		done := make(chan outcome, 1)
		go func() {
			result, err := deliverMailboxEventWithMachine(t.Context(), exports, &remote.Control, "parent-1", event, false, &machine, struct{ V0, V1 string }{store.MailboxCommandID(event.Key), "attempt"})
			done <- outcome{result, err}
		}()
		if protocol < core.RelayLegacyMailboxProtocol {
			result := <-done
			delivery, ok := result.result.(sweepDeliveryDelivery)
			if result.err != nil || !ok {
				t.Fatalf("protocol %d: %#v, %v", protocol, result.result, result.err)
			}
			if _, ok := delivery.value.(store.MailboxEventDeliveryPending); !ok {
				t.Fatalf("protocol %d: %#v", protocol, delivery)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
			_, ok = remote.Requests.Recv(ctx)
			cancel()
			if ok {
				t.Fatal("legacy worker received request")
			}
			continue
		}
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		request, ok := remote.Requests.Recv(ctx)
		cancel()
		if !ok {
			t.Fatalf("protocol %d: no submit", protocol)
		}
		submit, ok := request.(sessionruntime.RemoteSessionRequestSubmit)
		if !ok {
			t.Fatalf("request = %T", request)
		}
		command, ok := submit.Command.(core.RelayCommandDeliverMailboxEvent)
		if !ok {
			t.Fatalf("command = %#v", submit.Command)
		}
		if protocol < core.RelayFinishFactsProtocol {
			plain, ok := command.Event.Body.(core.MailboxEventBodyPlainText)
			if !ok || !strings.Contains(plain.Text, "report recovered after restart") || !strings.Contains(plain.Text, "Mjolnir wrote this message") {
				t.Fatalf("legacy event = %#v", command.Event)
			}
		} else if _, ok := command.Event.Body.(core.MailboxEventBodySubagentFinished); !ok {
			t.Fatalf("event = %#v", command.Event)
		}
		submit.Reply.Send(sessionruntime.ClientSubmitReply{Ordinal: 40})
		result := <-done
		delivery, ok := result.result.(sweepDeliveryDelivery)
		if result.err != nil || !ok {
			t.Fatalf("delivery = %#v, %v", result.result, result.err)
		}
		accepted, ok := delivery.value.(store.MailboxEventDeliveryAccepted)
		if !ok || accepted.Value != 40 {
			t.Fatalf("accepted = %#v", delivery.value)
		}
	}
}
