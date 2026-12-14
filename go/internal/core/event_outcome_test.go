// Port of the tests in mj-core/src/event_outcome.rs.

package core

import (
	"encoding/json"
	"testing"
)

func TestProviderFailureAndUnknownStopRetainDifferentEvidence(t *testing.T) {
	accepted, start := uint64(1), uint64(2)
	turn := MaterializedTurnOutcome{
		CommandID:         "opaque",
		AcceptedOrdinal:   &accepted,
		TurnStartPosition: &start,
		CompletedOrdinal:  3,
		CompletedAtMs:     4,
		Outcome:           TurnOutcomeKindCompleted{StopReason: "provider_error"},
	}
	if reason := turn.Result().Reason; reason == nil || *reason != OutcomeReasonUnrecognizedStopReason {
		t.Fatalf("reason = %v", reason)
	}
	code := "internal_error"
	status := uint16(500)
	turn.Diagnostic = &TurnDiagnostic{
		Message:    "provider returned 500",
		Code:       &code,
		HTTPStatus: &status,
	}
	result := turn.Result()
	if result.Reason == nil || *result.Reason != OutcomeReasonProviderFailure {
		t.Fatalf("reason = %v", result.Reason)
	}
	if result.Kind != TurnResultKindFailed {
		t.Fatalf("kind = %v", result.Kind)
	}
	if result.StopReason == nil || *result.StopReason != "provider_error" {
		t.Fatalf("stop reason = %v", result.StopReason)
	}
}

func TestARefusalIsAProviderFailureNotAnUnrecognizedStop(t *testing.T) {
	accepted, start := uint64(1), uint64(2)
	turn := MaterializedTurnOutcome{
		WorkFacts:         nil,
		AnsweredThrough:   nil,
		CommandID:         "opaque",
		AcceptedOrdinal:   &accepted,
		TurnStartPosition: &start,
		CompletedOrdinal:  3,
		CompletedAtMs:     4,
		Outcome:           TurnOutcomeKindCompleted{StopReason: "Refusal"},
		Usage:             nil,
		Diagnostic: &TurnDiagnostic{
			Message:          "blocked by a content filter",
			Code:             nil,
			HTTPStatus:       nil,
			ResetAt:          nil,
			LoginFingerprint: nil,
		},
	}
	result := turn.Result()
	if result.Kind != TurnResultKindFailed {
		t.Fatalf("kind = %v", result.Kind)
	}
	if result.Reason == nil || *result.Reason != OutcomeReasonProviderFailure {
		t.Fatalf("reason = %v", result.Reason)
	}
}

func TestShellExitFailureDoesNotMakeASuccessfulCancelCommandFail(t *testing.T) {
	exitCode := int32(7)
	shell := UserShellResult{
		Command:    "exit 7",
		ExitCode:   &exitCode,
		DurationMs: 1,
		Status:     UserShellStatusExited,
	}
	failure := CommandResultCompleted("shell", RelayCommandKindRunUserShell, RelayCommandOutcomeUserShell{Result: shell})
	if failure.Outcome != CommandResultKindFailed {
		t.Fatalf("outcome = %v", failure.Outcome)
	}
	if failure.Reason == nil || *failure.Reason != OutcomeReasonNonzeroExit {
		t.Fatalf("reason = %v", failure.Reason)
	}
	cancellation := CommandResultCompleted("stop", RelayCommandKindCancelTurn, RelayCommandOutcomeCancelled{})
	if cancellation.Outcome != CommandResultKindSucceeded {
		t.Fatalf("outcome = %v", cancellation.Outcome)
	}
	if cancellation.Reason != nil {
		t.Fatalf("reason = %v", *cancellation.Reason)
	}
}

func TestHistoricalRuntimeFailuresDeserializeWithAnExplicitUnknownReason(t *testing.T) {
	event, err := UnmarshalRuntimeEvent([]byte(`{"type":"command_interrupted","request_id":"opaque","message":"older adapter"}`))
	if err != nil {
		t.Fatal(err)
	}
	interrupted, ok := event.(RuntimeEventCommandInterrupted)
	if !ok || interrupted.Reason != OutcomeReasonLegacyUnclassified {
		t.Fatalf("event = %#v", event)
	}
}

func TestDurableTurnAssessmentRoundTripsAndHonorsDismissal(t *testing.T) {
	action := AssessmentActionAwaitInput
	attention := AssessmentAttentionImportant
	message := "reply-1"
	outcome := MaterializedTurnOutcome{CommandID: "turn", CompletedOrdinal: 3, Outcome: TurnOutcomeKindCompleted{StopReason: "EndTurn"}, AssessmentAction: &action, AssessmentAttention: &attention, QuestionMessage: &message}
	data, err := json.Marshal(outcome)
	if err != nil {
		t.Fatal(err)
	}
	var restored MaterializedTurnOutcome
	if err := json.Unmarshal(data, &restored); err != nil {
		t.Fatal(err)
	}
	if !restored.RequiresInput(nil) || restored.AssessmentAttention == nil || *restored.AssessmentAttention != attention || restored.QuestionMessage == nil || *restored.QuestionMessage != message {
		t.Fatalf("restored = %+v", restored)
	}
	restored.QuestionDismissed = true
	if restored.RequiresInput(nil) {
		t.Fatal("dismissed assessment still requires input")
	}
	var old MaterializedTurnOutcome
	if err := json.Unmarshal([]byte(`{"command_id":"old","completed_ordinal":1,"completed_at_ms":2,"outcome":{"kind":"completed","stop_reason":"AwaitingInput"}}`), &old); err != nil {
		t.Fatal(err)
	}
	if !old.RequiresInput(nil) {
		t.Fatal("historical outcome lost input request")
	}
}
