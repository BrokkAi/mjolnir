package transcript

import (
	"testing"

	"github.com/BrokkAi/acp-go/schema"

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

func TestAgentInitializedProjectsImageCapability(t *testing.T) {
	for _, supported := range []bool{true, false} {
		session := core.MaterializedSessionEmpty("session")
		projectionApplyObservation(t, &session, core.RelayObservationAgentInitialized{Capabilities: schema.AgentCapabilities{PromptCapabilities: &schema.PromptCapabilities{Image: &supported}}})
		got := session.Configuration.PromptImagesSupported
		if got == nil || *got != supported {
			t.Fatalf("image capability = %v, want %v", got, supported)
		}
		projectionApplyObservation(t, &session, core.RelayObservationSessionConfigured{})
		got = session.Configuration.PromptImagesSupported
		if got == nil || *got != supported {
			t.Fatalf("configuration replacement lost capability: %v", got)
		}
	}
}

func TestParkedNotificationStackPreservesOlderEntries(t *testing.T) {
	session := core.MaterializedSessionEmpty("session")
	important := core.AssessmentAttentionImportant
	assess := func(ordinal uint64, attention *core.AssessmentAttention) {
		a := core.TurnAssessmentPending("turn", ordinal, int64(ordinal), core.CompletionEvidence{StopReason: "EndTurn"})
		a.Status, a.Attention = core.StatusAssessed, attention
		projectionApplyObservation(t, &session, core.RelayObservationTurnAssessmentUpdated{Assessment: a})
	}
	assess(1, &important)
	assess(2, nil)
	if stack := session.Configuration.NotificationStack; stack == nil || len(stack.Entries) != 1 || stack.Entries[0].CompletedOrdinal != 1 {
		t.Fatalf("normal turn lost earlier entry: %+v", stack)
	}
	assess(2, &important)
	if stack := session.Configuration.NotificationStack; len(stack.Entries) != 2 || stack.Entries[1].CompletedOrdinal != 2 {
		t.Fatalf("two important turns: %+v", stack)
	}
	projectionApplyObservation(t, &session, core.RelayObservationCommandQueued{CommandID: "read", Command: core.RelayCommandNotificationsRead{Through: 1}})
	if stack := session.Configuration.NotificationStack; len(stack.Entries) != 1 || stack.Entries[0].CompletedOrdinal != 2 {
		t.Fatalf("read through: %+v", stack)
	}
	projectionApplyObservation(t, &session, core.RelayObservationCommandQueued{CommandID: "clear", Command: core.RelayCommandClearNotifications{Revision: 1}})
	if len(session.Configuration.NotificationStack.Entries) != 0 {
		t.Fatal("clear left entries")
	}
	assess(3, &important)
	projectionApplyObservation(t, &session, core.RelayObservationCommandQueued{CommandID: "person-prompt", Command: projectionPrompt("continue")})
	if len(session.Configuration.NotificationStack.Entries) != 0 {
		t.Fatal("person prompt left entries")
	}
}

func TestParkedNotificationQuestionLocatorAndAutomaticPrompt(t *testing.T) {
	session := core.MaterializedSessionEmpty("session")
	action := core.AssessmentActionAwaitInput
	assessment := core.TurnAssessmentPending("turn", 1, 1, core.CompletionEvidence{StopReason: "EndTurn"})
	assessment.Status, assessment.Action = core.StatusAssessed, &action
	projectionApplyObservation(t, &session, core.RelayObservationTurnAssessmentUpdated{Assessment: assessment})
	projectionApplyObservation(t, &session, core.RelayObservationCommandQueued{CommandID: core.GeneratedPromptSubagentSpawnID("auto"), Command: projectionPrompt("automatic")})
	if len(session.Configuration.NotificationStack.Entries) != 1 {
		t.Fatal("automatic prompt cleared question")
	}
	projectionApplyObservation(t, &session, core.RelayObservationQuestionTargetUpdated{Question: core.InferredQuestion{TurnID: "turn", CompletedOrdinal: 1}, QuestionMessage: "agent:question"})
	if got := session.Configuration.NotificationStack.Entries[0].Message; got != (core.EntryMessageFound{Value: "agent:question"}) {
		t.Fatalf("question target: %#v", got)
	}
	second := core.MaterializedSessionEmpty("second")
	projectionApplyObservation(t, &second, core.RelayObservationTurnAssessmentUpdated{Assessment: assessment})
	projectionApplyObservation(t, &second, core.RelayObservationQuestionLocatorFinished{CompletedOrdinal: 1})
	if got := second.Configuration.NotificationStack.Entries[0].Message; got != (core.EntryMessageNone{}) {
		t.Fatalf("locator: %#v", got)
	}
}
