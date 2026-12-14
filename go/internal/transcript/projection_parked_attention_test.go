package transcript

import (
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestAssessmentProjectionPersistsAttentionAndDoesNotAdvanceIdleClock(t *testing.T) {
	session := core.MaterializedSessionEmpty("session")
	last := int64(100)
	session.LastActivityAtMs = &last
	answered := uint64(1)
	session.LastTurnOutcome = &core.MaterializedTurnOutcome{CommandID: "turn", CompletedOrdinal: 1, CompletedAtMs: 100, Outcome: core.TurnOutcomeKindCompleted{StopReason: "EndTurn"}, AnsweredThrough: &answered}
	assessment := core.TurnAssessmentPending("turn", 1, 100, core.CompletionEvidence{StopReason: "EndTurn"})
	assessment.Status = core.StatusAssessed
	important := core.AssessmentAttentionImportant
	question := core.AssessmentActionAwaitInput
	message := "message-1"
	assessment.Attention, assessment.Action, assessment.QuestionMessage = &important, &question, &message
	projectionApplyObservation(t, &session, core.RelayObservationTurnAssessmentUpdated{Assessment: assessment})
	outcome := session.LastTurnOutcome
	if outcome.AnsweredThrough == nil || *outcome.AnsweredThrough != answered {
		t.Fatalf("assessment changed answered frontier: %+v", outcome.AnsweredThrough)
	}
	if outcome.AssessmentAttention == nil || *outcome.AssessmentAttention != important || outcome.AssessmentAction == nil || *outcome.AssessmentAction != question || outcome.QuestionMessage == nil || *outcome.QuestionMessage != message || !outcome.RequiresInput(nil) {
		t.Fatalf("outcome = %+v", outcome)
	}
	if session.LastActivityAtMs == nil || *session.LastActivityAtMs != last {
		t.Fatalf("assessment advanced activity: %v", session.LastActivityAtMs)
	}
	projectionApplyObservation(t, &session, core.RelayObservationQuestionTargetUpdated{Question: core.InferredQuestion{TurnID: "turn", CompletedOrdinal: 1}, QuestionMessage: "message-2"})
	if *session.LastActivityAtMs != last || session.LastTurnOutcome.QuestionMessage == nil || *session.LastTurnOutcome.QuestionMessage != "message-2" {
		t.Fatalf("target = %+v activity=%v", session.LastTurnOutcome, session.LastActivityAtMs)
	}
	projectionApplyObservation(t, &session, core.RelayObservationQuestionLocatorFinished{CompletedOrdinal: 1, QuestionMessage: nil})
	if *session.LastActivityAtMs != last || session.LastTurnOutcome.QuestionMessage != nil {
		t.Fatalf("locator = %+v activity=%v", session.LastTurnOutcome, session.LastActivityAtMs)
	}
	dismissed := assessment
	dismissed.Status, dismissed.Reason = core.StatusSuperseded, "question_dismissed"
	projectionApplyObservation(t, &session, core.RelayObservationTurnAssessmentUpdated{Assessment: dismissed})
	if !session.LastTurnOutcome.QuestionDismissed || session.LastTurnOutcome.AssessmentAction != nil || session.LastTurnOutcome.AssessmentAttention != nil || session.LastTurnOutcome.QuestionMessage != nil {
		t.Fatalf("assessment dismissal = %+v", session.LastTurnOutcome)
	}
	projectionApplyObservation(t, &session, core.RelayObservationTurnAssessmentUpdated{Assessment: assessment})
	projectionApplyObservation(t, &session, core.RelayObservationCommandQueued{CommandID: "read", Command: core.RelayCommandNotificationsRead{Through: 1}})
	if session.LastTurnOutcome.AssessmentAttention != nil || session.LastTurnOutcome.AssessmentAction == nil {
		t.Fatalf("read = %+v", session.LastTurnOutcome)
	}
	projectionApplyObservation(t, &session, core.RelayObservationCommandQueued{CommandID: "dismiss", Command: core.RelayCommandDismissQuestion{Question: core.InferredQuestion{TurnID: "turn", CompletedOrdinal: 1}}})
	if !session.LastTurnOutcome.QuestionDismissed || session.LastTurnOutcome.RequiresInput(nil) || session.LastTurnOutcome.AssessmentAction != nil {
		t.Fatalf("dismiss = %+v", session.LastTurnOutcome)
	}
}

func TestAssessmentProjectionIgnoresOlderTurnAndClearsNotifications(t *testing.T) {
	session := core.MaterializedSessionEmpty("session")
	action := core.AssessmentActionAwaitInput
	session.LastTurnOutcome = &core.MaterializedTurnOutcome{CommandID: "current", CompletedOrdinal: 4, Outcome: core.TurnOutcomeKindCompleted{StopReason: "AwaitingInput"}, AssessmentAction: &action}
	other := core.TurnAssessmentPending("other", 3, 1, core.CompletionEvidence{StopReason: "EndTurn"})
	projectionApplyObservation(t, &session, core.RelayObservationTurnAssessmentUpdated{Assessment: other})
	if session.LastTurnOutcome.AssessmentAction == nil {
		t.Fatal("older assessment changed current outcome")
	}
	projectionApplyObservation(t, &session, core.RelayObservationCommandQueued{CommandID: "clear", Command: core.RelayCommandClearNotifications{Revision: 1}})
	if !session.LastTurnOutcome.QuestionDismissed || session.LastTurnOutcome.RequiresInput(nil) {
		t.Fatalf("clear = %+v", session.LastTurnOutcome)
	}
}
