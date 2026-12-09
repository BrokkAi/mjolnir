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

func observedWorkFixture() core.WorkFacts {
	head := core.NewHeadCommit("1a2b3c4d5e6f")
	branch := "task"
	return core.WorkFacts{ObservedAtMs: uint64(core.EpochMillis()) - 5000, Processes: core.ObservedKnown(core.ProcessFacts{Running: 1, Shown: []core.RunningProcess{{Pid: 41301, ElapsedSecs: 250, Command: "sleep 600", Detached: true}}, Identities: []core.ProcessIdentity{{Pid: 41301, Start: "boot:1"}}}), Worktree: core.ObservedKnown(core.WorktreeFacts{Directory: "/work/task", Head: &head, Branch: &branch, Changed: 1, Untracked: 1, Shown: []core.ChangedPath{{Status: "?", Path: "notes.txt"}}})}
}
func TestAFailedTurnSaysTheChildIsStillUsableButAnErroredChildDoesNot(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	storeParentAndChild(t, "child-1")
	conversation := core.MaterializedSessionEmpty("child-1")
	conversation.AppliedEventOrdinal = 9
	conversation.AppliedEventDigest = fmt.Sprintf("%064x", 9)
	turn := finishedTurnOutcome("task")
	turn.Outcome = core.TurnOutcomeKindRejected{Message: "ACP prompt returned no session updates"}
	conversation.LastTurnOutcome = &turn
	if err := store.SaveMaterializedSession(&conversation); err != nil {
		t.Fatal(err)
	}
	backend, exports := activeReportBackend(nil)
	list := func() map[string]any {
		t.Helper()
		// The finished child is settled parked, which the default listing omits.
		answer := backend.executeSubagentToolPrepared(t.Context(), "parent-1", core.SubagentToolRequest{RequestID: "observe", Action: core.SubagentToolActionListAgents{IncludeParked: true}}, nil, nil, core.PeerEvidenceFromMailbox(false), nil)
		if answer.IsError {
			t.Fatal(answer.Message)
		}
		var listing map[string]any
		if err := json.Unmarshal([]byte(answer.Message), &listing); err != nil {
			t.Fatal(err)
		}
		return listing["agents"].([]any)[0].(map[string]any)
	}
	child := list()
	if child["state"] != "failed" || child["promptable"] != true {
		t.Fatalf("child = %v", child)
	}
	if err := backend.reconcileParentReports(t.Context(), "parent-1"); err != nil {
		t.Fatal(err)
	}
	events, err := store.PendingMailboxEvents(10)
	if err != nil || len(events) != 1 {
		t.Fatalf("events = %#v, %v", events, err)
	}
	var event core.MailboxEvent
	if err := json.Unmarshal([]byte(events[0].EventJSON), &event); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(core.RenderMailboxEvent(&event), "Still usable: send_message resumes this child.") {
		t.Fatalf("event = %#v", event)
	}
	exports.setChildState(core.SessionStateError)
	child = list()
	if child["state"] != "error" {
		t.Fatalf("child = %v", child)
	}
	if _, ok := child["promptable"]; ok {
		t.Fatalf("errored child = %v", child)
	}
}
func TestAReminderAfterAnAutonomousTurnNamesTheRunningProcesses(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	backend, submitted := reminderBackend()
	view := continuationTestView("child-1", false)
	protocol := core.RelayProtocolVersion
	view.Snapshot.Operational.Mut().RelayProtocolVersion = &protocol
	backend.sessions = client.NewSessionControl(parkingScriptedControl{session: &parkingScriptedSession{parkingViewSession: parkingViewSession{id: "child-1", view: view}, script: submitted, ordinal: 1}})
	turn := finishedTurnOutcome(core.HarnessTurnID(3))
	facts := observedWorkFixture()
	turn.WorkFacts = &facts
	liveness := core.Liveness{Known: true}
	if _, err := backend.RemindSubagentToHandBack(t.Context(), "child-1", true, &turn, &liveness, nil, nil); err != nil {
		t.Fatal(err)
	}
	sent, ok, _ := submitted.submitted.TryRecv()
	if !ok {
		t.Fatal("reminder absent")
	}
	command, ok := sent.command.(core.RelayCommandHandbackReminder)
	if !ok || len(command.Running) != 1 || !strings.Contains(command.Running[0], "sleep 600") {
		t.Fatalf("command = %#v", sent.command)
	}
}
func finishReportFixture(t *testing.T, facts *core.WorkFacts, completed bool) (*core.SubagentFinishedReport, map[string]any, *ApiBackend) {
	t.Helper()
	storeParentAndChild(t, "child-1")
	conversation := core.MaterializedSessionEmpty("child-1")
	conversation.AppliedEventOrdinal = 9
	conversation.AppliedEventDigest = fmt.Sprintf("%064x", 9)
	turn := finishedTurnOutcome("task")
	if !completed {
		turn.Outcome = core.TurnOutcomeKindRejected{Message: "ACP prompt returned no session updates"}
	}
	turn.WorkFacts = facts
	conversation.LastTurnOutcome = &turn
	if err := store.SaveMaterializedSession(&conversation); err != nil {
		t.Fatal(err)
	}
	if completed {
		ok, err := store.RecordSubagentHandback("child-1", &core.SubagentHandback{CommandID: "task", Message: "done", RecordedAtMs: 1})
		if err != nil || !ok {
			t.Fatalf("handback = %v, %v", ok, err)
		}
	}
	backend, _ := activeReportBackend(nil)
	if err := backend.reconcileParentReports(t.Context(), "parent-1"); err != nil {
		t.Fatal(err)
	}
	events, err := store.PendingMailboxEvents(10)
	if err != nil {
		t.Fatal(err)
	}
	var report *core.SubagentFinishedReport
	if len(events) > 0 {
		var event core.MailboxEvent
		if err := json.Unmarshal([]byte(events[0].EventJSON), &event); err != nil {
			t.Fatal(err)
		}
		body, ok := event.Body.(core.MailboxEventBodySubagentFinished)
		if !ok {
			t.Fatalf("event = %#v", event)
		}
		report = body.Report
	}
	// The finished child is settled parked, which the default listing omits.
	answer := backend.executeSubagentToolPrepared(t.Context(), "parent-1", core.SubagentToolRequest{RequestID: "observe", Action: core.SubagentToolActionListAgents{IncludeParked: true}}, nil, nil, core.PeerEvidenceFromMailbox(false), nil)
	if answer.IsError {
		t.Fatal(answer.Message)
	}
	var listing map[string]any
	if err := json.Unmarshal([]byte(answer.Message), &listing); err != nil {
		t.Fatal(err)
	}
	return report, listing["agents"].([]any)[0].(map[string]any), backend
}
func TestAFinishReportCarriesWhatTheWorkerObservedAndListAgentsRepeatsIt(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	observed := observedWorkFixture()
	report, child, _ := finishReportFixture(t, &observed, false)
	if report == nil || !reflect.DeepEqual(report.Facts, &observed) {
		t.Fatalf("report = %#v", report)
	}
	facts := child["facts"].(map[string]any)["finish"].(map[string]any)
	raw, err := json.Marshal(facts["lines"])
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	if err := json.Unmarshal(raw, &lines); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(lines, observed.RenderLines()) || facts["observed_secs_ago"].(float64) < 5 {
		t.Fatalf("facts = %v", facts)
	}
}
func TestAnOutcomeWithoutFactsIsReportedAsUnavailableWithTheReason(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	report, child, _ := finishReportFixture(t, nil, true)
	if report == nil || report.Facts == nil || !strings.Contains(strings.Join(report.Facts.RenderLines(), "\n"), "unavailable (the child's worker predates this version)") {
		t.Fatalf("report = %#v", report)
	}
	if _, ok := child["facts"]; ok {
		t.Fatalf("child = %v", child)
	}
}
func TestAnEndingThatWasNotACompletedPromptTookNoObservation(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	report, _, _ := finishReportFixture(t, nil, false)
	if report == nil || report.Facts == nil || !strings.Contains(strings.Join(report.Facts.RenderLines(), "\n"), "the turn ended without completing, so its worker took no observation") {
		t.Fatalf("report = %#v", report)
	}
}

func TestAFinishedChildWhoseLastDeliveryFailedIsReportedWithItsRecordedFacts(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	storeParentAndChild(t, "child-1")
	conversation := core.MaterializedSessionEmpty("child-1")
	conversation.AppliedEventOrdinal = 9
	conversation.AppliedEventDigest = fmt.Sprintf("%064x", 9)
	turn := finishedTurnOutcome("task")
	turn.Outcome = core.TurnOutcomeKindRejected{Message: "ACP prompt returned no session updates"}
	observed := observedWorkFixture()
	turn.WorkFacts = &observed
	conversation.LastTurnOutcome = &turn
	if err := store.SaveMaterializedSession(&conversation); err != nil {
		t.Fatal(err)
	}
	parent := continuationTestView("parent-1", false)
	parent.Snapshot.Materialized.Execution = core.MaterializedExecutionStateRunning{StartedAtMs: 1}
	accepted := uint64(2)
	parent.Snapshot.Materialized.ActiveTurn = &core.MaterializedTurn{CommandID: "parent-turn", AcceptedOrdinal: &accepted, TurnStartPosition: 3, StartedAtMs: 1}
	encoded, err := json.Marshal(map[string]any{"child_session_id": "child-1", "created_at_ms": 1, "status": "failed", "error": "the child's session was gone"})
	if err != nil {
		t.Fatal(err)
	}
	result := core.SubagentToolResult{RequestID: "m1", CompletedAtMs: 2, IsError: true, Message: string(encoded)}
	parent.Snapshot.SubagentCompletions = core.NewSharedSnapshot([]core.SubagentCompletion{core.SubagentCompletionFrom(&result)})
	backend := NewApiBackend(client.NewSessionControl(parkingViewControl{id: "parent-1", view: parent}), func(string) (core.SessionState, bool) { return core.SessionStateRunning, true }, newParkingTestExports(core.SessionStateParked, nil, false))
	if err := backend.reconcileParentReports(t.Context(), "parent-1"); err != nil {
		t.Fatal(err)
	}
	relation, err := store.LoadSubagent("child-1")
	if err != nil || relation == nil || relation.ReportedFinish == nil || relation.ReportedFinish.Kind != core.SubagentFinishIdentityTurn || relation.ReportedFinish.CompletedOrdinal != 9 {
		t.Fatalf("relation = %#v, %v", relation, err)
	}
	events, err := store.PendingMailboxEvents(10)
	if err != nil || len(events) != 2 {
		t.Fatalf("events = %#v, %v", events, err)
	}
	var finishes, notices []string
	for _, row := range events {
		var event core.MailboxEvent
		if err := json.Unmarshal([]byte(row.EventJSON), &event); err != nil {
			t.Fatal(err)
		}
		body, ok := event.Body.(core.MailboxEventBodySubagentFinished)
		if !ok {
			t.Fatalf("event = %#v", event)
		}
		if body.Report.Finished {
			finishes = append(finishes, core.RenderMailboxEvent(&event))
		} else {
			notices = append(notices, core.RenderMailboxEvent(&event))
		}
	}
	if len(finishes) != 1 || !strings.Contains(finishes[0], "pid 41301") || strings.Contains(finishes[0], "without a completed turn") || len(notices) != 1 || !strings.Contains(notices[0], "Message m1 failed: the child's session was gone") {
		t.Fatalf("finishes = %v, notices = %v", finishes, notices)
	}
}
