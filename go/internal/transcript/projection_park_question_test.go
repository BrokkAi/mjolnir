package transcript

import (
	"reflect"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

const parkQuestionTestTime = 9_000

// parkQuestionTestSession is a session that finished one turn and was then
// asked whether it may be parked.
func parkQuestionTestSession(t *testing.T) (before, asked core.MaterializedSession, question string) {
	t.Helper()
	session := core.MaterializedSessionEmpty("parked")
	parkQuestionApply(t, &session, projectionQueued("prompt-1", projectionPrompt("work"), 10))
	parkQuestionApply(t, &session, projectionStarted("prompt-1", 20))
	parkQuestionApply(t, &session, projectionAgentChunk("all done", "reply"))
	parkQuestionApply(t, &session, projectionPromptCompleted("prompt-1", "end_turn"))
	parkQuestionApply(t, &session, parkQuestionExecution(t, "idle"))
	before = projectionClone(&session)
	question = core.ParkQuestionCommandID(1)
	parkQuestionApply(t, &session, projectionQueued(question, core.RelayCommandParkQuestion{}, parkQuestionTestTime))
	parkQuestionApply(t, &session, projectionStarted(question, parkQuestionTestTime))
	// Codex reports a turn of its own inside every prompt's.
	parkQuestionApply(t, &session, core.RelayObservationHarnessTurnStarted{StartedAtMs: parkQuestionTestTime}, question)
	parkQuestionApply(t, &session, parkQuestionQuiet(parkQuestionExecution(t, "running")), question)
	parkQuestionApply(t, &session, parkQuestionQuiet(projectionAgentChunk("Nothing is pending.", "answer")), question)
	parkQuestionApply(t, &session, parkQuestionQuiet(projectionUpdateJSON(t,
		`{"sessionUpdate":"tool_call","toolCallId":"park-1","title":"mcp__mj-util__park","status":"in_progress"}`)), question)
	return before, session, question
}

func parkQuestionExecution(t *testing.T, status string) core.RelayObservationSessionUpdate {
	t.Helper()
	return projectionUpdateJSON(t, `{"sessionUpdate":"session_info_update","_meta":{"goal":null,"execution":{"version":1,"status":"`+status+`"}}}`)
}

// parkQuestionApply applies an event as the worker journals it: a command's
// events carry its ID, and so does what happens in the turn of the question
// that during names.
// It returns the quiet turn that the event ended.
func parkQuestionApply(t *testing.T, session *core.MaterializedSession, observation core.RelayObservation, during ...string) *core.MaterializedQuietTurn {
	t.Helper()
	event := projectionEvent(t, session, observation)
	for _, question := range during {
		event.CommandID = &question
	}
	switch observation := observation.(type) {
	case core.RelayObservationCommandQueued:
		event.CommandID = &observation.CommandID
	case core.RelayObservationCommandStarted:
		event.CommandID = &observation.CommandID
	case core.RelayObservationCommandCompleted:
		event.CommandID = &observation.CommandID
	case core.RelayObservationCommandInterrupted:
		event.CommandID = &observation.CommandID
	case core.RelayObservationCommandRejected:
		event.CommandID = &observation.CommandID
	default:
	}
	projectionRedigest(t, &event)
	return projectionApply(t, session, event).QuietTurn
}

func parkQuestionQuiet(observation core.RelayObservation) core.RelayObservation {
	update := observation.(core.RelayObservationSessionUpdate)
	update.Quiet = true
	return update
}

// parkQuestionAssertUnnoticed compares everything but the transcript rows
// themselves with the session as it was before the question.
func parkQuestionAssertUnnoticed(t *testing.T, name string, before, after *core.MaterializedSession) {
	t.Helper()
	header := func(session *core.MaterializedSession) core.MaterializedSession {
		copied := *session
		copied.Transcript = nil
		copied.AppliedEventOrdinal, copied.AppliedEventDigest = 0, ""
		return copied
	}
	projectionAssertJSONEqual(t, header(after), header(before), name)
	wasAt, _ := before.LatestUserPosition()
	isAt, _ := after.LatestUserPosition()
	if wasAt != isAt || after.UnreadAgentMessagesAfter(before.AppliedEventOrdinal) != 0 || len(after.InterruptionEventOrdinals()) != 0 {
		t.Fatalf("%s: the question reads as a message, a reply or an interruption", name)
	}
	for _, item := range after.Transcript {
		if thought, ok := item.Body.(core.TranscriptBodyThought); ok && thought.Streaming {
			t.Fatalf("%s: row %s is still open", name, item.StableID)
		}
		if tool, ok := item.Body.(core.TranscriptBodyTool); ok {
			if status, _ := tool.Call.RawStatus(); status == "in_progress" {
				t.Fatalf("%s: row %s is still running", name, item.StableID)
			}
		}
	}
}

func TestAParkQuestionThatOnlyAnswersOrFailsLeavesTheSessionAsItWas(t *testing.T) {
	interrupted := func(question string) core.RelayObservation {
		return core.RelayObservationCommandInterrupted{CommandID: question, Command: core.RelayCommandKindPrompt, Message: "worker restarted"}
	}
	rejected := func(question string) core.RelayObservation {
		return core.RelayObservationCommandRejected{CommandID: question, Command: core.RelayCommandKindPrompt, Message: "rate limited"}
	}
	usage := &core.TokenUsage{Scope: core.UsageScopeTurn, TotalTokens: 37, InputTokens: 30, OutputTokens: 7}
	ended := func(stopReason string) func(string) core.RelayObservation {
		return func(question string) core.RelayObservation {
			return core.RelayObservationCommandCompleted{CommandID: question, Outcome: core.RelayCommandOutcomePrompt{StopReason: stopReason, Usage: usage, Quiet: true}}
		}
	}
	for name, test := range map[string]struct {
		end     func(string) core.RelayObservation
		usage   *core.TokenUsage
		outcome core.TurnOutcomeKind
	}{
		"answered":    {ended("end_turn"), usage, core.TurnOutcomeKindCompleted{StopReason: "end_turn"}},
		"cancelled":   {ended("cancelled"), usage, core.TurnOutcomeKindCompleted{StopReason: "cancelled"}},
		"interrupted": {interrupted, nil, core.TurnOutcomeKindInterrupted{Message: "worker restarted"}},
		"rejected":    {rejected, nil, core.TurnOutcomeKindRejected{Message: "rate limited"}},
	} {
		t.Run(name, func(t *testing.T) {
			before, session, question := parkQuestionTestSession(t)
			if session.ActiveTurn != nil {
				t.Fatalf("a question that only answers opened the turn %#v", session.ActiveTurn)
			}
			quiet := parkQuestionApply(t, &session, test.end(question))
			start := before.AppliedEventOrdinal + 2
			want := &core.MaterializedQuietTurn{StartedAtMs: parkQuestionTestTime, Outcome: core.MaterializedTurnOutcome{
				CommandID: question, Usage: test.usage, Outcome: test.outcome,
				TurnStartPosition: &start, CompletedOrdinal: session.AppliedEventOrdinal, CompletedAtMs: int64(session.AppliedEventOrdinal) * 100,
			}}
			if !reflect.DeepEqual(quiet, want) {
				t.Fatalf("the usage record is %+v, want %+v", quiet, want)
			}
			// Codex may end its own turn after the prompt's.
			parkQuestionApply(t, &session, core.RelayObservationHarnessTurnSettled{}, question)
			parkQuestionApply(t, &session, parkQuestionQuiet(parkQuestionExecution(t, "idle")), question)
			parkQuestionAssertUnnoticed(t, name, &before, &session)
		})
	}

	t.Run("never started", func(t *testing.T) {
		session := core.MaterializedSessionEmpty("parked")
		question := core.ParkQuestionCommandID(1)
		parkQuestionApply(t, &session, projectionQueued(question, core.RelayCommandParkQuestion{}, parkQuestionTestTime))
		if quiet := parkQuestionApply(t, &session, rejected(question)); quiet != nil {
			t.Fatalf("a question that never ran left the usage record %+v", quiet)
		}
	})

	// The turn that does more is an ordinary one that began with the question:
	// its reply is unread, it moves the session in the list, and the person
	// learns how it ended.
	for name, end := range map[string]func(string) core.RelayObservation{
		"finished":            func(question string) core.RelayObservation { return projectionPromptCompleted(question, "end_turn") },
		"interrupted at work": interrupted,
		"rejected at work":    rejected,
	} {
		t.Run(name, func(t *testing.T) {
			before, session, question := parkQuestionTestSession(t)
			update := projectionUpdateJSON(t, `{"sessionUpdate":"tool_call","toolCallId":"bash-1","title":"ls","status":"in_progress"}`)
			update.ParkWork = &core.ParkWork{CommandID: question, AcceptedOrdinal: 5, StartedAtMs: parkQuestionTestTime}
			parkQuestionApply(t, &session, update, question)
			running, ok := session.Execution.(core.MaterializedExecutionStateRunning)
			if !ok || running.StartedAtMs != parkQuestionTestTime || session.ActiveTurn == nil || !session.ActiveTurn.BelongsTo(question) {
				t.Fatalf("the working question is not a turn: %#v %#v", session.Execution, session.ActiveTurn)
			}
			if *session.LastActivityAtMs <= *before.LastActivityAtMs {
				t.Fatal("the work is not the session's latest activity")
			}
			parkQuestionApply(t, &session, projectionAgentChunk("The job had failed; I restarted it.", "report"), question)
			if session.LastMessageAtMs == nil || *session.LastMessageAtMs <= *before.LastMessageAtMs {
				t.Fatal("the working turn's reply is not the session's latest message")
			}
			if quiet := parkQuestionApply(t, &session, end(question)); quiet != nil {
				t.Fatalf("the working turn is recorded a second time as %+v", quiet)
			}
			outcome := session.LastTurnOutcome
			if session.ActiveTurn != nil || outcome == nil || outcome.CommandID != question || outcome.TurnStartPosition == nil ||
				*outcome.TurnStartPosition != before.AppliedEventOrdinal+2 {
				t.Fatalf("the turn's outcome is %#v", outcome)
			}
			// Codex ends its own turn after the prompt's.
			parkQuestionApply(t, &session, core.RelayObservationHarnessTurnSettled{})
			parkQuestionApply(t, &session, parkQuestionExecution(t, "idle"))
			if _, idle := session.Execution.(core.MaterializedExecutionStateIdle); !idle {
				t.Fatalf("the session is still %#v", session.Execution)
			}
			if session.UnreadAgentMessagesAfter(before.AppliedEventOrdinal) != 1 {
				t.Fatal("the working turn's reply is not unread")
			}
			last := session.Transcript[len(session.Transcript)-1]
			if _, notice := last.Body.(core.TranscriptBodySystem); notice != (name != "finished") {
				t.Fatalf("the conversation ends with %#v", last)
			}
		})
	}
}
