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
	for _, child := range []struct {
		id, reason string
	}{
		{"cancelled-child", "Cancelled"},
		{"completed-child", "end_turn"},
		{"lost-child", "owner_lost"},
	} {
		storeParentAndChild(t, child.id)
		conversation := core.MaterializedSessionEmpty(child.id)
		conversation.AppliedEventOrdinal = 9
		conversation.AppliedEventDigest = fmt.Sprintf("%064x", 9)
		turn := finishedTurnOutcome("task-1")
		accepted := uint64(7)
		turn.AcceptedOrdinal = &accepted
		turn.Outcome = core.TurnOutcomeKindCompleted{StopReason: child.reason}
		if child.reason == "owner_lost" {
			reason := core.OutcomeReasonOwnerLostOnRestart
			turn.Outcome = core.TurnOutcomeKindInterrupted{Message: "worker restarted", Reason: &reason}
		}
		conversation.LastTurnOutcome = &turn
		if err := store.SaveMaterializedSession(&conversation); err != nil {
			t.Fatal(err)
		}
		if child.reason == "end_turn" {
			recorded, err := store.RecordSubagentHandback(child.id, &core.SubagentHandback{CommandID: "task-1", Message: "done", RecordedAtMs: 1})
			if err != nil || !recorded {
				t.Fatalf("handback = %v, %v", recorded, err)
			}
		}
	}
	backend, exports := activeReportBackend(nil)
	exports.mu.Lock()
	for _, id := range []string{"cancelled-child", "completed-child", "lost-child"} {
		record := apiParentRecord(id, "helper")
		record.State = core.SessionStateParked
		exports.records[id] = record
	}
	exports.mu.Unlock()
	if err := backend.reconcileParentReports(t.Context(), "parent-1"); err != nil {
		t.Fatal(err)
	}
	rows, err := store.PendingMailboxEvents(10)
	if err != nil || len(rows) != 3 {
		t.Fatalf("pending = %#v, %v; want three reports", rows, err)
	}
	seen := map[string]bool{}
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
		seen[report.ChildSessionID] = true
		switch report.ChildSessionID {
		case "cancelled-child":
			if report.State != "interrupted" || event.Wake {
				t.Errorf("cancelled report state = %q, wake = %v; want interrupted, false", report.State, event.Wake)
			}
		case "completed-child":
			if report.State != "completed" || !event.Wake {
				t.Errorf("completed report state = %q, wake = %v; want completed, true", report.State, event.Wake)
			}
		case "lost-child":
			if report.State != "interrupted" || !event.Wake {
				t.Errorf("unexpected interruption report state = %q, wake = %v; want interrupted, true", report.State, event.Wake)
			}
		default:
			t.Errorf("unexpected child report: %#v", report)
		}
	}
	if !seen["cancelled-child"] || !seen["completed-child"] || !seen["lost-child"] {
		t.Fatalf("reports found = %v", seen)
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
	if pending[0].TargetSessionID != "parent-1" || pending[0].Unpark {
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
