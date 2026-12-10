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
// Assistant text also updates bounded authorization evidence. Other
// transcript observations only advance the frontier and report false.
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
		RelayObservationConfigurationUpdated, RelayObservationCheckpointReady,
		// A restart ends any turn the harness started on its own, so it now
		// moves durable state instead of only the frontier.
		RelayObservationSessionRestarted, RelayObservationHarnessTurnStarted, RelayObservationHarnessTurnSettled,
		RelayObservationGuardianReviewed, RelayObservationElicitationRequested, RelayObservationElicitationResolved,
		RelayObservationElicitationsCleared, RelayObservationClosing, RelayObservationClosed:
		mutatesState = true
	case RelayObservationSessionUpdate:
		mutatesState = SessionUpdateChangesState(&observation.Update)
	case RelayObservationNativeAgent:
		_, update := observation.Event.(NativeAgentEventUpdate)
		mutatesState = !update
	case RelayObservationPermissionAutoApproved, RelayObservationSessionFault, RelayObservationWarning,
		RelayObservationUserShellOutput, RelayObservationTerminalOutput, RelayObservationNotice:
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
		if err := s.ApplyCommandQueued(observation.CommandID, observation.Command, observation.CreatedAtMs,
			observation.InsertAtFront, ordinal, recordedAtMs); err != nil {
			return err
		}
		s.ApplyFinishedKeyPins(observation.FinishedKeyPins)
	case RelayObservationCommandStarted:
		if err := s.ApplyCommandStarted(observation.CommandID, observation.StartedAtMs); err != nil {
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
		if err := s.ApplyCommandRejected(observation.CommandID, observation.Command, observation.Message, ordinal); err != nil {
			return err
		}
	case RelayObservationCommandInterrupted:
		if err := s.ApplyCommandInterrupted(observation.CommandID, observation.Command, observation.Message,
			observation.Reason, observation.ContinuationID, ordinal, recordedAtMs); err != nil {
			return err
		}
	case RelayObservationConfigurationUpdated:
		s.ApplyConfigurationUpdated(observation.Key, observation.Value)
	case RelayObservationCheckpointReady:
		if err := s.ApplyCheckpointReady(observation.CommandID, observation.Through, ordinal, digest); err != nil {
			return err
		}
	case RelayObservationHarnessTurnStarted:
		s.ApplyHarnessTurnStarted(observation.StartedAtMs, ordinal)
	case RelayObservationHarnessTurnSettled:
		s.ApplyHarnessTurnSettled(observation.PromptInFlight, observation.Autonomous, ordinal, recordedAtMs)
	case RelayObservationSessionRestarted:
		s.ApplySessionRestarted()
	case RelayObservationClosing:
		s.ApplyClosing()
	case RelayObservationClosed:
		s.ApplyClosed()
	case RelayObservationSessionUpdate:
		changed, err := s.ApplySessionUpdate(&observation.Update, ordinal)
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
		s.ApplyElicitationRequested(&observation.Request)
	case RelayObservationElicitationResolved:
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
			observation.HookEvent, observation.Events, observation.LeaseID, observation.Steering, ordinal); err != nil {
			return err
		}
		s.ApplyFinishedKeyPins(observation.FinishedKeyPins)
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
