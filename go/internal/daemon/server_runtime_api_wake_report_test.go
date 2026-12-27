package daemon

import (
	"encoding/json"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/BrokkAi/acp-go/jsonvalue"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func projectedWakeFixture(t *testing.T, answered bool) (*store.ChildReportView, []store.ProjectedMailboxDelivery) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "store.sqlite3")
	record := store.CheckpointTestSession("child")
	if err := store.SaveSessionTo(path, &record); err != nil {
		t.Fatal(err)
	}
	conn, err := store.OpenConnection(path)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	prior := finishedTurnOutcome("subagent-input-original")
	one := uint64(1)
	prior.AcceptedOrdinal = &one
	prior.TurnStartPosition = &one
	prior.CompletedOrdinal = 3
	wake := finishedTurnOutcome("mailbox-wake-12345678")
	four, five := uint64(4), uint64(5)
	wake.AcceptedOrdinal = &four
	wake.TurnStartPosition = &five
	wake.CompletedOrdinal = 6
	wake.Outcome = core.TurnOutcomeKindCompleted{StopReason: core.PromptUnansweredStopReason}
	for _, turn := range []core.MaterializedTurnOutcome{prior, wake} {
		body, err := json.Marshal(map[string]any{"raw_outcome": turn})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := conn.Exec(`INSERT INTO session_turn_usage VALUES (?1,?2,?3,?4,?5)`, "child", turn.CommandID, turn.CompletedOrdinal, turn.TurnStartPosition, string(body)); err != nil {
			t.Fatal(err)
		}
	}
	bodyJSON, err := json.Marshal(core.TranscriptBodyAgent{Chunks: []json.RawMessage{json.RawMessage(`{"content":{"type":"text","text":"earlier report"}}`)}})
	if err != nil {
		t.Fatal(err)
	}
	body := string(bodyJSON)
	if _, err := conn.Exec(`INSERT INTO materialized_transcript_items(session_id,stable_id,position,latest_content_event_ordinal,created_at_ms,last_changed_at_ms,item_kind,update_ordinal,body_json) VALUES ('child','answer',2,2,2,2,'agent',2,?1)`, body); err != nil {
		t.Fatal(err)
	}
	peer := "peer"
	for _, d := range []struct {
		key    string
		parent bool
		sender *string
	}{{"parent-1", true, nil}, {"peer-1", false, &peer}} {
		if _, err := conn.Exec(`INSERT INTO mailbox_delivery_state(session_id,event_key,from_parent,sender_session_id,delivery_path,carrier_command_id,updated_at_ms) VALUES ('child',?1,?2,?3,'wake','mailbox-wake-12345678',1)`, d.key, d.parent, d.sender); err != nil {
			t.Fatal(err)
		}
	}
	if answered {
		if _, err := conn.Exec(`INSERT INTO subagent_turn_handbacks VALUES ('child','mailbox-wake-12345678','wake report',1)`); err != nil {
			t.Fatal(err)
		}
	}
	report, err := store.LoadChildReportView(conn, "child")
	if err != nil || report == nil {
		t.Fatalf("report = %#v, %v", report, err)
	}
	deliveries, err := store.LoadProjectedMailboxDeliveries(conn, "child")
	if err != nil {
		t.Fatal(err)
	}
	return report, deliveries
}

// Hard-won: #1705: an unanswered wake hid the child's report from its parent.
func TestUnansweredWakeNoticeRetainsTheReportAndNamesTheMessages(t *testing.T) {
	view, deliveries := projectedWakeFixture(t, false)
	if view.FinalMessage == nil || *view.FinalMessage != "earlier report" {
		t.Fatalf("report = %#v", view)
	}
	one := uint64(1)
	progress := childProgress{Report: core.ReportStateFallback{}, state: childStateNoFailure{}, LastCompletedOrdinal: &one}
	applyProjectedChildReport(&progress, view, deliveries)
	if !reflect.DeepEqual(progress.unansweredEventKeys, []string{"parent-1"}) {
		t.Fatalf("unanswered = %v", progress.unansweredEventKeys)
	}
	output := "earlier report"
	entry := waitAgentEntry("child", "completed", &output, true, &progress, false)
	object := entry.(*jsonvalue.Object)
	object.Set("task_name", "audit")
	input := inputProgress{}
	input.addMailboxMessages(nil, map[string][]store.ProjectedMailboxDelivery{"child": deliveries})
	input.Annotate("child", entry)
	encoded, err := json.Marshal(entry)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	if err := json.Unmarshal(encoded, &fields); err != nil {
		t.Fatal(err)
	}
	rows, ok := fields["message_deliveries"].([]any)
	if !ok {
		t.Fatalf("entry = %v", fields)
	}
	for _, key := range []string{"parent-1", "peer-1"} {
		found := false
		for _, row := range rows {
			r := row.(map[string]any)
			if r["event_key"] == key && r["status"] == "unanswered" {
				found = true
			}
		}
		if !found {
			t.Fatalf("%s absent: %v", key, rows)
		}
	}
	var report core.SubagentFinishedReport
	if err := json.Unmarshal(encoded, &report); err != nil {
		t.Fatal(err)
	}
	event := core.MailboxEvent{Key: "child-finish", Source: "subagent", Wake: true, CreatedAtMs: 1, Body: core.MailboxEventBodySubagentFinished{Report: &report}}
	rendered := core.RenderMailboxEvent(&event)
	for _, text := range []string{"earlier report", "parent-1", "Message peer-1: unanswered via wake"} {
		if !strings.Contains(rendered, text) {
			t.Fatalf("rendered = %s", rendered)
		}
	}
	var advice []string
	for _, line := range strings.Split(rendered, "\n") {
		if strings.Contains(line, "Resend your message") {
			advice = append(advice, line)
		}
	}
	if len(advice) != 1 || !strings.Contains(advice[0], "parent-1") {
		t.Fatalf("advice = %v", advice)
	}
}

// Hard-won: #1705: a tool handback during an empty wake was called unanswered.
func TestUnansweredWakeHandbackCountsAsAnAnswer(t *testing.T) {
	view, deliveries := projectedWakeFixture(t, true)
	if view.FinalMessage == nil || *view.FinalMessage != "wake report" {
		t.Fatalf("report = %#v", view)
	}
	for _, d := range deliveries {
		if d.Status != core.ProjectedMailboxStatusAcknowledged {
			t.Fatalf("delivery = %#v", d)
		}
	}
}

func TestSubstantiveTurnFailureSetsChildStateEvenWithHandback(t *testing.T) {
	view, _ := projectedWakeFixture(t, true)
	view.Turn.Outcome = core.TurnOutcomeKindRejected{Message: "provider failed"}
	one := uint64(1)
	progress := childProgress{LastCompletedOrdinal: &one, Report: core.ReportStateDelivered{Message: "wake report"}, reportView: childReportSelectionSelected{value: view}, state: childStateFailed{state: "failed", reason: "provider failed", providerFailure: true}}
	record := store.CheckpointTestSession("child")
	record.State = core.SessionStateRunning
	summary := synthesizedChildSummary("child", core.MaterializedExecutionStateIdle{})
	summary.AppliedEventOrdinal = 6
	state, _, finished := subagentStatus(&record, &summary, nil, nil, false, &progress)
	if state != "failed" || !finished {
		t.Fatalf("status = %s, %v", state, finished)
	}
}

func TestNoSubstantiveReportDoesNotReuseTheWakesOutput(t *testing.T) {
	wake := finishedTurnOutcome("mailbox-wake-12345678")
	wake.Outcome = core.TurnOutcomeKindCompleted{StopReason: core.PromptUnansweredStopReason}
	one := uint64(1)
	progress := childProgress{LastCompletedOrdinal: &one, Report: core.ReportStateFallback{}, reportView: childReportSelectionSelected{}, Answer: &wake, state: childStateNoFailure{}}
	record := store.CheckpointTestSession("child")
	record.State = core.SessionStateRunning
	summary := synthesizedChildSummary("child", core.MaterializedExecutionStateIdle{})
	summary.AppliedEventOrdinal = 9
	unrelated := "unrelated"
	summary.LastAgentMessage = &unrelated
	state, output, finished := subagentStatus(&record, &summary, nil, &unrelated, false, &progress)
	if state != "completed" || output != nil || !finished {
		t.Fatalf("status = %s, %v, %v", state, output, finished)
	}
}

// Hard-won: 5216fb54: quota after a delivered handback hid the child's report.
func TestHandbackRemainsAuthoritativeWhenClosingTurnHitsQuota(t *testing.T) {
	report, _ := projectedWakeFixture(t, true)
	report.Turn.Outcome = core.TurnOutcomeKindCompleted{StopReason: "QuotaLimit"}
	turn := core.DeepClone(report.Turn)
	progress := settledChildProgress(core.ReportStateDelivered{Message: "wake report"})
	progress.Answer = &turn
	ordinal := turn.CompletedOrdinal
	progress.LastCompletedOrdinal = &ordinal
	progress.reportView = childReportSelectionSelected{value: report}
	view := continuationTestView("child", false)
	view.Snapshot.Materialized.LastTurnOutcome = &turn
	view.Snapshot.Operational.Mut().Continuation.QuotaRecovery = &core.QuotaRecovery{UserCommandID: turn.CommandID, CompletedCommandID: turn.CommandID, ProfileID: "profile", Notice: "quota exhausted"}
	backend := NewApiBackend(client.NewSessionControl(apiControl{sessionID: "no-actor"}), func(string) (core.SessionState, bool) { return core.SessionStateRunning, true }, apiNoExports{})
	record := store.CheckpointTestSession("child")
	record.State = core.SessionStateRunning
	summary := synthesizedChildSummary("child", core.MaterializedExecutionStateIdle{})
	summary.AppliedEventOrdinal = turn.CompletedOrdinal
	children := []struct {
		V0 string
		V1 *core.MaterializedSessionSummary
		V2 childProgress
	}{{"child", &summary, progress}}
	if err := backend.resolveChildStates(t.Context(), children, []childObservation{{record: &record, view: &view}}); err != nil {
		t.Fatal(err)
	}
	resolved := children[0].V2
	if _, ok := resolved.state.(childStateNoFailure); !ok {
		t.Fatalf("state = %#v", resolved.state)
	}
	state, output, finished := subagentStatus(&record, &summary, nil, nil, false, &resolved)
	if state != "completed" || output == nil || *output != "wake report" || !finished {
		t.Fatalf("status = %s, %v, %v", state, output, finished)
	}
	failed := core.DeepClone(resolved)
	selected := failed.reportView.(childReportSelectionSelected)
	selected.value.Turn.Outcome = core.TurnOutcomeKindRejected{Message: "provider failed"}
	failed.reportView = selected
	actual, _, err := backend.childState(t.Context(), "child", &failed, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := actual.(childStateFailed); !ok {
		t.Fatalf("failed state = %#v", actual)
	}
}
