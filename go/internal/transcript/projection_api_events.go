// Port of mj-transcript/src/projection/api_events.rs.

package transcript

import (
	"reflect"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

// apiEventsDerive is api_events::derive: it retains transitions before the
// database page coalesces its final projection.
//
// index is the projection's lookup state before this event. A command's
// completion reads its queued row from it to name the acceptance ordinal the
// result answers, so a caller that waited on that ordinal can find the result.
func apiEventsDerive(current *core.MaterializedSession, index *ProjectionIndex, event *core.RelayEvent, mutation *core.MaterializedSessionMutation) []core.ApiEventData {
	var events []core.ApiEventData
	if mutation.ActiveTurn != nil && *mutation.ActiveTurn != nil {
		turn := *mutation.ActiveTurn
		if current.ActiveTurn == nil || !reflect.DeepEqual(*current.ActiveTurn, *turn) {
			events = append(events, core.ApiEventDataTurnStarted{Turn: *turn})
		}
	}
	switch observation := event.Observation.(type) {
	case core.RelayObservationAgentInitialized:
		if observation.Runtime != nil {
			events = append(events, core.ApiEventDataRuntimeResolved{Receipt: core.RuntimeReceipt{
				Identity:     *observation.Runtime,
				EventOrdinal: event.Ordinal,
				ObservedAtMs: event.RecordedAtMs,
			}})
		}
	case core.RelayObservationCommandRejected:
		if observation.Command != core.RelayCommandKindPrompt {
			events = append(events, commandFailureEvent(index, observation.CommandID, observation.Command, observation.Message, observation.Reason, observation.Words))
		}
	case core.RelayObservationCommandInterrupted:
		if observation.Command != core.RelayCommandKindPrompt {
			events = append(events, commandFailureEvent(index, observation.CommandID, observation.Command, observation.Message, observation.Reason, observation.Words))
		}
	case core.RelayObservationCommandCompleted:
		// A worker that predates the typed command on this observation still
		// says what it did through the outcome; the clear must answer the
		// caller's wait either way.
		var command core.RelayCommandKind
		known := observation.Command != nil
		if known {
			command = *observation.Command
		} else if _, cleared := observation.Outcome.(core.RelayCommandOutcomeContextCleared); cleared {
			command, known = core.RelayCommandKindClearContext, true
		}
		if known && command != core.RelayCommandKindPrompt {
			if barrier := observation.BarrierCommandID; barrier != nil {
				events = append(events, core.ApiEventDataCommandEnded{Result: core.CommandResultWorker(
					*barrier, core.RelayCommandKindBeginCheckpoint, core.CommandResultKindSucceeded, nil, nil)})
			}
			result := core.CommandResultCompleted(observation.CommandID, command, observation.Outcome)
			if command == core.RelayCommandKindClearContext {
				result.AcceptedOrdinal = clearAcceptedOrdinal(index, observation.CommandID)
			}
			events = append(events, core.ApiEventDataCommandEnded{Result: result})
		}
	case core.RelayObservationMailboxEventsDelivered:
		if steering := observation.Steering; steering != nil {
			outcome := core.RelayCommandOutcomeSteered{QueuedCommandID: steering.QueuedPromptID}
			events = append(events, core.ApiEventDataCommandEnded{Result: core.CommandResultCompleted(
				steering.CommandID, core.RelayCommandKindSteer, outcome)})
		}
	case core.RelayObservationSessionFault:
		events = append(events, core.ApiEventDataSessionFault{
			Reason:    observation.Reason,
			Message:   observation.Message,
			CommandID: event.CommandID,
		})
	default:
	}
	if turn := mutation.LastTurnOutcome; turn != nil {
		if turn.Result().Kind == core.TurnResultKindInputRequired {
			events = append(events, core.ApiEventDataInputRequired{TurnID: turn.AcceptedOrdinal})
		}
		events = append(events, core.ApiEventDataTurnEnded{Turn: core.ApiTurnOutcomeFrom(turn)})
	}
	var turnID *uint64
	if current.ActiveTurn != nil {
		turnID = current.ActiveTurn.AcceptedOrdinal
	}
	if mutation.PendingElicitations != nil {
		pending := *mutation.PendingElicitations
		for i := range pending {
			known := false
			for j := range current.PendingElicitations {
				if reflect.DeepEqual(current.PendingElicitations[j], pending[i]) {
					known = true
					break
				}
			}
			if !known {
				request := pending[i]
				events = append(events, core.ApiEventDataInputRequired{Request: &request, TurnID: turnID})
			}
		}
		for i := range current.PendingElicitations {
			request := &current.PendingElicitations[i]
			stillPending := false
			for j := range pending {
				if pending[j].ID == request.ID {
					stillPending = true
					break
				}
			}
			if stillPending {
				continue
			}
			action := "cleared"
			if resolved, ok := event.Observation.(core.RelayObservationElicitationResolved); ok {
				action = resolved.Action
			}
			events = append(events, core.ApiEventDataInputResolved{
				ElicitationID: request.ID,
				TurnID:        turnID,
				Action:        action,
			})
		}
	}
	return events
}

// commandFailureEvent is the API event for a control command the relay
// rejected or interrupted: a typed command result when the worker classified
// the failure, otherwise the legacy error notice. words is message in pieces,
// or nil; the result keeps them for the wait, and the event is English.
func commandFailureEvent(index *ProjectionIndex, commandID string, command core.RelayCommandKind, message string, reason *core.OutcomeReason, words *l10n.Message) core.ApiEventData {
	var acceptedOrdinal *uint64
	if command == core.RelayCommandKindClearContext {
		acceptedOrdinal = clearAcceptedOrdinal(index, commandID)
	}
	if reason != nil && *reason != core.OutcomeReasonLegacyUnclassified {
		outcome := core.CommandResultKindFailed
		if reason.ExpectedCancellation() {
			outcome = core.CommandResultKindCancelled
		} else if *reason == core.OutcomeReasonAdmissionRejected {
			outcome = core.CommandResultKindRejected
		}
		classified := *reason
		text := message
		result := core.CommandResultWorker(commandID, command, outcome, &classified, &text)
		result.AcceptedOrdinal, result.Words = acceptedOrdinal, words
		return core.ApiEventDataCommandEnded{Result: result}
	}
	if command == core.RelayCommandKindClearContext {
		// A `/clear` ends a turn the caller is waiting on, so it always
		// leaves a result. An unclassified reason must not downgrade it
		// to a notice nobody can answer a wait with.
		text := message
		result := core.CommandResultWorker(commandID, command, core.CommandResultKindFailed, nil, &text)
		result.AcceptedOrdinal, result.Words = acceptedOrdinal, words
		return core.ApiEventDataCommandEnded{Result: result}
	}
	id := commandID
	return core.ApiEventDataLegacyNotice{OriginalType: "error", Message: message, CommandID: &id}
}

// clearAcceptedOrdinal is clear_accepted_ordinal: the relay acceptance
// ordinal of a queued `/clear`, read from the keyed transcript row its queue
// event created. nil when the clear was never queued by this build or when
// the row is absent.
func clearAcceptedOrdinal(index *ProjectionIndex, commandID string) *uint64 {
	item := index.get(clearContextQueuedItemID(commandID))
	if item == nil {
		return nil
	}
	position := item.Position
	return &position
}
