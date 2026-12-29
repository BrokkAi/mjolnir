// Port of mj-core/src/relay/snapshot/transition.rs.
//
// Single owner of relay observation classification and transition routing.
//
// Both the live worker commit path and legacy replay call
// RelayObservationStateful and RelaySnapshot.ApplyStatefulObservation so
// frontier-only fast paths and replay can never disagree on which
// observations mutate durable state or which domain method handles them.

package core

import (
	"fmt"
)

// StatefulObservation is the proof token witnessing that a RelayObservation
// mutates durable snapshot payload beyond the event frontier. Only
// RelayObservationStateful makes one.
type StatefulObservation struct {
	observation RelayObservation
}

// RelayObservationStateful classifies whether this observation moves durable
// relay state beyond the event frontier (LatestOrdinal / LatestDigest)
// (Rust's RelayObservation::stateful). The second result is false for a
// frontier-only observation.
//
// Assistant text updates authorization evidence. Stream boundaries can
// enqueue the completed message for rating.
func RelayObservationStateful(observation RelayObservation) (StatefulObservation, bool) {
	var mutatesState bool
	switch observation := observation.(type) {
	case RelayObservationQuestionTargetUpdated, RelayObservationQuestionLocatorFinished,
		RelayObservationManagedSubagentConfigured, RelayObservationWorkLivenessChanged,
		RelayObservationHandbackCheckStarted, RelayObservationTurnAssessmentUpdated,
		RelayObservationSteeringUnconfirmed, RelayObservationAgentInitialized, RelayObservationSessionOpened,
		RelayObservationSessionConfigured, RelayObservationSessionModesConfigured, RelayObservationCommandQueued,
		RelayObservationCommandStarted, RelayObservationCommandCompleted, RelayObservationRetryAssessmentStarted,
		RelayObservationRetryAssessmentResolved, RelayObservationCommandRejected,
		RelayObservationCommandInterrupted, RelayObservationMailboxHookLeaseCreated,
		RelayObservationMailboxHookLeaseReturned, RelayObservationMailboxEventsDelivered,
		RelayObservationFinishedKeysRetired,
		RelayObservationConfigurationRetired, RelayObservationConfigurationUpdated, RelayObservationCheckpointReady,
		// A restart ends any turn the harness started on its own, so it now
		// moves durable state instead of only the frontier.
		RelayObservationSessionRestarted, RelayObservationHarnessTurnStarted, RelayObservationHarnessTurnSettled,
		RelayObservationGuardianReviewed, RelayObservationElicitationRequested, RelayObservationElicitationResolved,
		RelayObservationElicitationsCleared, RelayObservationClosing, RelayObservationClosed:
		mutatesState = true
	case RelayObservationSessionUpdate:
		mutatesState = observation.ParkWork != nil || observation.ReplyItem != "" ||
			(SessionUpdateChangesState(&observation.Update) && !observation.quietText())
	case RelayObservationNativeAgent:
		_, update := observation.Event.(NativeAgentEventUpdate)
		mutatesState = !update
	case RelayObservationPermissionAutoApproved, RelayObservationSessionFault, RelayObservationWarning,
		RelayObservationUserShellOutput, RelayObservationTerminalOutput, RelayObservationNotice,
		// Only a mirror restore projects it; no worker journals it.
		RelayObservationPromptRequeued:
		mutatesState = false
	default:
		panic(fmt.Sprintf("unknown relay observation %T", observation))
	}
	if !mutatesState {
		return StatefulObservation{}, false
	}
	return StatefulObservation{observation: observation}, true
}

// ensureMaps gives the snapshot the maps the transitions write to: Rust's
// BTreeMaps are never absent, a Go map decoded from absent JSON is nil.
func (s *RelaySnapshot) ensureMaps() {
	if s.HandledCommands == nil {
		s.HandledCommands = map[string]HandledRelayCommand{}
	}
	if s.Dispatches == nil {
		s.Dispatches = map[string]RelayDispatchRecord{}
	}
	if s.Config == nil {
		s.Config = map[string]string{}
	}
}

// ApplyStatefulObservation applies a classified stateful observation to this
// snapshot.
//
// Callers advance the event frontier separately via AdvanceFrontier.
func (s *RelaySnapshot) ApplyStatefulObservation(stateful StatefulObservation, ordinal uint64, recordedAtMs int64, digest string) error {
	return s.applyStatefulObservation(stateful, ordinal, recordedAtMs, digest, currentQueueRules)
}

func (s *RelaySnapshot) applyStatefulObservation(stateful StatefulObservation, ordinal uint64, recordedAtMs int64, digest string, rules relayQueueRules) error {
	s.ensureMaps()
	switch observation := stateful.observation.(type) {
	case RelayObservationManagedSubagentConfigured:
		s.ApplyManagedSubagentConfigured(observation.Managed)
	case RelayObservationWorkLivenessChanged:
		s.ApplyWorkLivenessChanged(observation.Liveness)
	case RelayObservationQuestionTargetUpdated:
		s.ApplyQuestionTargetUpdated(observation.Question.CompletedOrdinal, observation.QuestionMessage, ordinal)
	case RelayObservationQuestionLocatorFinished:
		s.ApplyQuestionLocatorFinished(observation.CompletedOrdinal, observation.QuestionMessage, ordinal)
	case RelayObservationHandbackCheckStarted:
		s.ApplyHandbackCheckStarted(observation.AssignmentID)
	case RelayObservationTurnAssessmentUpdated:
		if err := s.ApplyTurnAssessmentUpdated(&observation.Assessment, ordinal, recordedAtMs); err != nil {
			return err
		}
	case RelayObservationSteeringUnconfirmed:
		if err := s.ApplySteeringUnconfirmed(observation.CommandID, observation.Message); err != nil {
			return err
		}
	case RelayObservationAgentInitialized:
		if err := s.ApplyAgentInitialized(observation.Capabilities, observation.AgentInfo, observation.Runtime, ordinal, recordedAtMs); err != nil {
			return err
		}
	case RelayObservationSessionOpened:
		s.ApplySessionOpened(observation.NativeSessionID, observation.NativeContinuityLost, observation.Resumed,
			observation.ReplacedUnusedNativeSessionID, ordinal)
	case RelayObservationSessionConfigured:
		s.ApplySessionConfigured(observation.ConfigOptions)
	case RelayObservationSessionModesConfigured:
		s.ApplySessionModesConfigured(observation.Modes)
	case RelayObservationCommandQueued:
		if err := s.applyCommandQueued(observation.CommandID, observation.Command, observation.CreatedAtMs,
			observation.InsertAtFront, ordinal, recordedAtMs, observation.FinishedKeyPins, rules); err != nil {
			return err
		}
	case RelayObservationCommandStarted:
		if err := s.applyCommandStarted(observation.CommandID, observation.StartedAtMs, ordinal, rules); err != nil {
			return err
		}
	case RelayObservationCommandCompleted:
		if err := s.ApplyCommandCompleted(observation.CommandID, observation.Command, observation.BarrierCommandID,
			observation.Outcome, ordinal, recordedAtMs); err != nil {
			return err
		}
	case RelayObservationRetryAssessmentStarted:
		if err := s.ApplyRetryAssessmentStarted(observation.CommandID, &observation.Evidence, ordinal); err != nil {
			return err
		}
	case RelayObservationRetryAssessmentResolved:
		s.ApplyRetryAssessmentResolved(observation.CommandID, observation.AssessmentOrdinal, observation.Retryable, ordinal, recordedAtMs)
	case RelayObservationCommandRejected:
		s.finishFailedPromptMessage(observation.CommandID)
		if err := s.ApplyCommandRejected(observation.CommandID, observation.Command, observation.Message, ordinal); err != nil {
			return err
		}
	case RelayObservationCommandInterrupted:
		s.finishFailedPromptMessage(observation.CommandID)
		if err := s.ApplyCommandInterrupted(observation.CommandID, observation.Command, observation.Message,
			observation.Reason, observation.ContinuationID, ordinal, recordedAtMs); err != nil {
			return err
		}
	case RelayObservationConfigurationRetired:
		s.RetireConfiguration(observation.Keys)
	case RelayObservationConfigurationUpdated:
		s.ApplyConfigurationUpdated(observation.Key, observation.Value)
	case RelayObservationCheckpointReady:
		if err := s.ApplyCheckpointReady(observation.CommandID, observation.Through, ordinal, digest); err != nil {
			return err
		}
	case RelayObservationHarnessTurnStarted:
		s.ApplyHarnessTurnStarted(observation.StartedAtMs, ordinal)
	case RelayObservationHarnessTurnSettled:
		if turn := observation.Autonomous; turn != nil {
			s.endTurnMessage(turn.StopReason)
		} else {
			s.queueMessage()
		}
		s.ApplyHarnessTurnSettled(observation.PromptInFlight, observation.Autonomous, ordinal, recordedAtMs)
	case RelayObservationSessionRestarted:
		s.finishMessage()
		s.ApplySessionRestarted()
	case RelayObservationClosing:
		s.finishMessage()
		s.ApplyClosing()
	case RelayObservationClosed:
		s.finishMessage()
		s.ApplyClosed()
	case RelayObservationSessionUpdate:
		changed, err := s.ApplySessionUpdate(&observation, ordinal, recordedAtMs)
		if err != nil {
			return err
		}
		debugAssert(changed, "stateful SessionUpdate must mutate snapshot state")
	case RelayObservationNativeAgent:
		changed := s.ApplyNativeAgentEvent(observation.Event)
		debugAssert(changed, "stateful NativeAgent event must mutate snapshot state")
	case RelayObservationGuardianReviewed:
		s.ApplyGuardianReviewed(&observation.Review)
	case RelayObservationElicitationRequested:
		if _, plan := PlanReviewProposal(&observation.Request); plan {
			s.finishMessage()
		} else {
			s.queueMessage()
		}
		s.ApplyElicitationRequested(&observation.Request)
	case RelayObservationElicitationResolved:
		if observation.Reply != nil || observation.Answers != nil {
			s.finishMessage()
		}
		s.ApplyElicitationResolved(observation.ElicitationID, observation.Action, observation.Reply,
			observation.Answers, observation.PermissionDecision, ordinal)
	case RelayObservationElicitationsCleared:
		s.ApplyElicitationsCleared()
	case RelayObservationMailboxHookLeaseCreated:
		if err := s.ApplyMailboxHookLeaseCreated(&observation.Lease); err != nil {
			return err
		}
	case RelayObservationMailboxHookLeaseReturned:
		if err := s.ApplyMailboxHookLeaseReturned(observation.LeaseID); err != nil {
			return err
		}
	case RelayObservationMailboxEventsDelivered:
		if err := s.ApplyMailboxEventsDelivered(observation.EventKeys, observation.Path, observation.PromptCommandID,
			observation.HookEvent, observation.Events, observation.LeaseID, observation.Steering, ordinal, observation.FinishedKeyPins); err != nil {
			return err
		}
	case RelayObservationFinishedKeysRetired:
		s.ApplyFinishedKeysRetired(observation.EventKeys)
	case RelayObservationPermissionAutoApproved, RelayObservationSessionFault, RelayObservationWarning,
		RelayObservationUserShellOutput, RelayObservationTerminalOutput, RelayObservationNotice:
		panic("frontier-only observation cannot construct StatefulObservation")
	default:
		return fmt.Errorf("unknown relay observation %T", observation)
	}
	return nil
}
