package daemon

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/BrokkAi/acp-go/schema"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/transcript"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// An unread reply, its Work Complete entry and the session's place in the list
// are the same before, during and after a park question; the
// physical view still shows the worker busy. When the agent works, all of it
// moves as for any turn.
func TestAParkQuestionDoesNotDisturbTheSessionsRow(t *testing.T) {
	session := core.MaterializedSessionEmpty("parent")
	question := ""
	apply := func(observation core.RelayObservation) {
		t.Helper()
		event := core.RelayEvent{
			Format: core.RelayEventFormatV1, Ordinal: session.AppliedEventOrdinal + 1,
			PreviousDigest: session.AppliedEventDigest, Observation: observation,
		}
		event.RecordedAtMs = int64(event.Ordinal) * 100
		if question != "" {
			event.CommandID = &question
		}
		switch observation := observation.(type) {
		case core.RelayObservationCommandQueued:
			event.CommandID = &observation.CommandID
		case core.RelayObservationCommandStarted:
			event.CommandID = &observation.CommandID
		case core.RelayObservationCommandCompleted:
			event.CommandID = &observation.CommandID
		default:
		}
		digest, err := core.RelayEventDigest(&event)
		if err != nil {
			t.Fatal(err)
		}
		event.Digest = digest
		projected, err := transcript.ProjectRelayEvent(&session, &event)
		if err != nil {
			t.Fatal(err)
		}
		if err := transcript.ApplyCommittedProjectionEvent(&session, &event, projected.Mutation); err != nil {
			t.Fatal(err)
		}
	}
	text := func(message string, quiet bool) core.RelayObservation {
		block := schema.ContentBlock{Kind: schema.ContentBlockKindText, Text: &schema.TextContent{Text: message}}
		return core.RelayObservationSessionUpdate{Quiet: quiet, Update: schema.SessionUpdate{
			Kind: schema.SessionUpdateKindAgentMessageChunk, AgentMessageChunk: &schema.ContentChunk{Content: block},
		}}
	}
	call := func(id, title string) core.RelayObservationSessionUpdate {
		return core.RelayObservationSessionUpdate{Update: schema.SessionUpdate{
			Kind: schema.SessionUpdateKindToolCall, ToolCall: &schema.ToolCall{ToolCallID: schema.ToolCallId(id), Title: title},
		}}
	}
	prompt := core.RelayCommandPrompt{Prompt: []schema.ContentBlock{{Kind: schema.ContentBlockKindText, Text: &schema.TextContent{Text: "work"}}}}
	apply(core.RelayObservationCommandQueued{CommandID: "person", Command: prompt, CreatedAtMs: 1})
	apply(core.RelayObservationCommandStarted{CommandID: "person", StartedAtMs: 1})
	apply(text("The migration is finished.", false))
	apply(core.RelayObservationCommandCompleted{CommandID: "person", Outcome: core.RelayCommandOutcomePrompt{StopReason: "end_turn"}})

	live := runtimeTestOperational("parent")
	protocol := core.RelayIdleParkProtocol
	live.RelayProtocolVersion = &protocol
	live.LatestOrdinal = 4
	live.Goal = core.GoalState{Known: true, Execution: &core.GoalExecution{Status: "idle"}}
	rows := map[string]store.WorkCompleteRow{"parent": {SessionID: "parent", State: store.WorkCompleteStateArmed}}
	var previous wiretypes.RuntimeProjection
	type row struct {
		Verdict   *wiretypes.SessionVerdict
		Dashboard *wiretypes.DashboardIdleSnapshot
		Attention *core.SessionAttention
		Activity  client.SessionActivity
		Complete  store.WorkCompleteRow
		Unread    *uint64
		ActiveAt  *int64
	}
	observe := func() row {
		t.Helper()
		next := attnRuntime()
		attnSetOperational(&next, "parent", &live)
		next.Transcripts.Insert("parent", attnTail(&session, 0))
		attnUpdate(&previous, &next)
		previous = next
		mutations, _ := workCompleteTransitions(&next, rows, 50, nil, nil)
		for _, mutation := range mutations {
			rows[mutation.Row.SessionID] = mutation.Row
		}
		return row{
			Verdict:   next.Verdicts.GetShared("parent"),
			Dashboard: next.DashboardIdle.GetShared("parent"),
			Attention: next.Metadata.SessionAttention.GetShared("parent"),
			Activity:  client.SessionActivityOf(&live),
			Complete:  rows["parent"],
			Unread:    next.Transcripts.GetShared("parent").Window.LatestUnreadEventOrdinal,
			ActiveAt:  session.LastActivityAtMs,
		}
	}
	before := observe()
	if before.Complete.State != store.WorkCompleteStateOpen {
		t.Fatalf("the finished turn has no entry: %+v %+v %v", before, *before.Dashboard, *before.Attention)
	}
	same := func(when string) {
		t.Helper()
		if after := observe(); !reflect.DeepEqual(after, before) {
			got, _ := json.Marshal(after)
			want, _ := json.Marshal(before)
			t.Fatalf("%s the row is\n%s\nwant\n%s", when, got, want)
		}
	}

	question = core.ParkQuestionCommandID(1)
	live.ParkInquiry = &core.ParkInquiry{State: core.ParkStateAsked, Since: 1}
	apply(core.RelayObservationCommandQueued{CommandID: question, Command: core.RelayCommandParkQuestion{}, CreatedAtMs: 600})
	live.QueuedPrompts = []core.QueuedRelayPrompt{{CommandID: question}}
	same("with the question queued")
	apply(core.RelayObservationCommandStarted{CommandID: question, StartedAtMs: 700})
	live.QueuedPrompts = nil
	live.ActivePrompt = &core.ActiveRelayPrompt{CommandID: question, StartedAtMs: 700}
	live.Execution = core.RelayExecutionStateRunning
	// Codex reports a turn of its own inside the prompt's.
	live.HarnessTurn = &core.HarnessTurn{StartedAtMs: 700, ParkQuestion: true}
	live.Goal.Execution = &core.GoalExecution{Status: "running"}
	apply(text("Nothing is pending here.", true))
	parkCall := call("park-1", "mcp__mj-util__park")
	parkCall.Quiet = true
	apply(parkCall)
	same("while the agent answers")
	if live.IsQuiet() {
		t.Fatal("the worker counts as quiet while the question runs")
	}
	idle := live
	idle.ActivePrompt, idle.Execution, idle.HarnessTurn = nil, core.RelayExecutionStateIdle, nil
	idle.Goal.Execution = &core.GoalExecution{Status: "idle"}

	answered := session
	apply(core.RelayObservationCommandCompleted{CommandID: question, Outcome: core.RelayCommandOutcomePrompt{StopReason: "end_turn", Quiet: true}})
	running := live
	live.ActivePrompt, live.Execution = nil, core.RelayExecutionStateIdle
	same("before Codex ends its own turn")
	live = idle
	same("after the answer")

	// The same question, but the agent goes on to work.
	session, live = answered, running
	live.ParkInquiry = &core.ParkInquiry{State: core.ParkStateAsked, Since: 1, Worked: true}
	bash := call("bash-1", "systemctl restart job")
	bash.ParkWork = &core.ParkWork{CommandID: question, AcceptedOrdinal: 5, StartedAtMs: 700}
	apply(bash)
	if worked := observe(); !worked.Verdict.Working || worked.Dashboard.SubtreeState != core.DashboardIdleBusy {
		t.Fatalf("the agent's work is not shown: %+v", worked)
	}
	apply(text("The job had failed; I restarted it.", false))
	apply(core.RelayObservationCommandCompleted{CommandID: question, Outcome: core.RelayCommandOutcomePrompt{StopReason: "end_turn"}})
	live = idle
	after := observe()
	if after.Complete.EpisodeID == before.Complete.EpisodeID {
		t.Fatalf("the working turn's end is not shown: %+v", after)
	}
}

func TestIdleRowShowsTheAgentsWaitUntilARealTurn(t *testing.T) {
	relay := core.NewRelaySnapshot("parent")
	relay.Execution = core.RelayExecutionStateIdle
	relay.Goal = core.GoalState{Known: true, Execution: &core.GoalExecution{Status: "idle"}}
	runtime := attnRuntime()
	var previous wiretypes.RuntimeProjection
	check := func(want string, attention core.SessionAttention) {
		t.Helper()
		live := relay.OperationalState()
		attnSetOperational(&runtime, "parent", &live)
		attnUpdate(&previous, &runtime)
		stampNeedsPerson(&runtime, &previous)
		previous = runtime
		data, err := json.Marshal(runtime.Verdicts.GetShared("parent"))
		if err != nil {
			t.Fatal(err)
		}
		var row struct {
			WaitingFor string `json:"waiting_for"`
			Working    bool   `json:"working"`
		}
		if err := json.Unmarshal(data, &row); err != nil {
			t.Fatal(err)
		}
		got := runtime.Metadata.SessionAttention.GetShared("parent")
		if row.WaitingFor != want || *got != attention || row.Working != (attention == core.SessionAttentionWorking) {
			t.Fatalf("row %s attention %s, want %q and %s", data, *got, want, attention)
		}
	}
	start := func(id string, command core.RelayCommand, n uint64) {
		t.Helper()
		if err := relay.ApplyCommandQueued(id, command, 100, false, n, 100, nil); err != nil {
			t.Fatal(err)
		}
		if err := relay.ApplyCommandStarted(id, 200, n+1); err != nil {
			t.Fatal(err)
		}
	}
	question := core.ParkQuestionCommandID(0)
	start(question, core.RelayCommandParkQuestion{}, 1)
	relay.RecordParkAnswer("  CI\t\n\x1b[31mresults\x1b[0m ")
	check("", core.SessionAttentionIdle)
	if err := relay.ApplyCommandCompleted(question, nil, nil, core.RelayCommandOutcomePrompt{StopReason: "end_turn", Quiet: true}, 3, 300); err != nil {
		t.Fatal(err)
	}
	check("CI results", core.SessionAttentionIdle)
	runtime.DecisionCards.Insert("decision", core.DecisionCard{DecisionID: "decision", SessionID: "parent"})
	check("", core.SessionAttentionNeedsInput)
	runtime.DecisionCards.Remove("decision")
	check("CI results", core.SessionAttentionIdle)
	unread, empty := uint64(3), core.MaterializedSessionEmpty("parent")
	runtime.Transcripts.Insert("parent", wiretypes.SessionTailOf(&empty, &core.ProjectionWindow{LatestUnreadEventOrdinal: &unread}, 0))
	check("CI results", core.SessionAttentionUnread)
	runtime.Records.GetMut("parent").ViewedThroughEventOrdinal = unread
	check("CI results", core.SessionAttentionIdle)
	start("person", core.RelayCommandPrompt{}, 4)
	check("", core.SessionAttentionWorking)
	if err := relay.ApplyCommandCompleted("person", nil, nil, core.RelayCommandOutcomePrompt{StopReason: "end_turn"}, 6, 600); err != nil {
		t.Fatal(err)
	}
	relay.Assessment = nil // The real turn has finished assessment.
	check("", core.SessionAttentionIdle)
}
