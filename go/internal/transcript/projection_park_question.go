package transcript

import (
	"errors"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// The park question's turn is in the conversation but is not the session's: as
// long as the agent only answers, the projection starts no turn, publishes no
// outcome and keeps the reply, so nothing that reads those can alert, count or
// reorder. What the turn used is recorded apart, for the usage reports alone.
// The worker marks the events; the first tool call that does more carries
// core.ParkWork, and from there the turn is projected like any other.

// ofParkQuestion is whether event belongs to a park question's turn, quiet or
// not. The worker puts the question's ID on every event of its turn.
func ofParkQuestion(event *core.RelayEvent) bool {
	return event.CommandID != nil && core.IsParkQuestion(*event.CommandID)
}

// parkQuestionWorks is whether the running turn is a park question's in which
// the agent did more than answer: only then does the question have a turn.
func parkQuestionWorks(current *core.MaterializedSession, commandID string) bool {
	return current.ActiveTurn != nil && current.ActiveTurn.BelongsTo(commandID)
}

func parkQuestionItemID(commandID string) string { return core.HarnessTurnItemPrefix + commandID }

// projectParkQuestionStarted shows the question, on the marker of a turn that
// no message started: every reader of the person's messages looks past it. The
// question was never in the projected queue, which holds what is waiting to
// become a turn.
func projectParkQuestionStarted(index *ProjectionIndex, event *core.RelayEvent, observation *core.RelayObservationCommandStarted, mutation *core.MaterializedSessionMutation) {
	closeStreams(index, mutation, event.RecordedAtMs)
	upsert(mutation, core.TranscriptItem{
		StableID:        parkQuestionItemID(observation.CommandID),
		Position:        event.Ordinal,
		CreatedAtMs:     observation.StartedAtMs,
		LastChangedAtMs: observation.StartedAtMs,
		Body:            core.TranscriptBodySystem{Text: core.ParkQuestionText(0)},
	})
	mutation.QuietTurnStarted = &core.MaterializedTurn{
		CommandID: observation.CommandID, TurnStartPosition: event.Ordinal, StartedAtMs: observation.StartedAtMs,
	}
}

// projectParkWork starts the turn that the question's has become. It began with
// the question.
func projectParkWork(index *ProjectionIndex, work *core.ParkWork, mutation *core.MaterializedSessionMutation) error {
	question := index.get(parkQuestionItemID(work.CommandID))
	if question == nil {
		return errors.New("the park question's turn has no question in the transcript")
	}
	accepted := work.AcceptedOrdinal
	turn := &core.MaterializedTurn{
		CommandID:         work.CommandID,
		AcceptedOrdinal:   &accepted,
		TurnStartPosition: question.Position,
		StartedAtMs:       work.StartedAtMs,
	}
	mutation.ActiveTurn = &turn
	setExecution(mutation, core.MaterializedExecutionStateRunning{StartedAtMs: work.StartedAtMs})
	return nil
}

// endParkQuestion ends a question's turn that did nothing but answer, or that
// failed before it did more. Nobody waits for it, so its outcome is a quiet turn
// and not the session's last; the worker's log has the failure. A question that
// never started used nothing and leaves none.
func endParkQuestion(index *ProjectionIndex, event *core.RelayEvent, commandID string, outcome core.MaterializedTurnOutcome, mutation *core.MaterializedSessionMutation) {
	mutation.CompletedCommands = append(mutation.CompletedCommands, core.MaterializedCompletedCommand{CommandID: commandID, TerminalOrdinal: event.Ordinal})
	question := index.get(parkQuestionItemID(commandID))
	if question == nil {
		return
	}
	start := question.Position
	outcome.CommandID = commandID
	outcome.TurnStartPosition = &start
	outcome.CompletedOrdinal = event.Ordinal
	outcome.CompletedAtMs = event.RecordedAtMs
	mutation.QuietTurn = &outcome
	settleForegroundTools(index, mutation, &start, event)
	closeStreams(index, mutation, event.RecordedAtMs)
}
