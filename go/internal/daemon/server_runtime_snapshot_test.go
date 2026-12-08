package daemon

import (
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestLegacyUnknownRequestAndCurrentEmptyRequestAreDistinct(t *testing.T) {
	snapshot := core.NewRelaySnapshot("compatibility")
	live := snapshot.OperationalState()
	assessment := core.TurnAssessmentPending("turn", 1, 1, core.CompletionEvidenceBounded("EndTurn", nil))
	assessment.Status = core.StatusAssessed
	awaitInput := core.AssessmentActionAwaitInput
	assessment.Action = &awaitInput
	legacy := "agent:legacy"
	assessment.QuestionMessage = &legacy
	live.Assessment = &assessment
	legacyProtocol := core.RelayOpenRequestProtocol - 1
	live.RelayProtocolVersion = &legacyProtocol
	if message, ok := questionMessage(&live, core.SessionAttentionNeedsInput); !ok || message != "agent:legacy" {
		t.Fatalf("a legacy worker's inferred question: %q %v", message, ok)
	}
	currentProtocol := core.RelayOpenRequestProtocol
	live.RelayProtocolVersion = &currentProtocol
	if message, ok := questionMessage(&live, core.SessionAttentionNeedsInput); ok {
		t.Fatalf("a current worker with no open request has no message: %q", message)
	}
	original := "agent:original"
	live.OpenRequest = &core.OpenRequest{
		Question:        core.InferredQuestion{TurnID: "older", CompletedOrdinal: 0},
		QuestionMessage: &original,
	}
	if message, ok := questionMessage(&live, core.SessionAttentionNeedsInput); !ok || message != "agent:original" {
		t.Fatalf("the open request's message: %q %v", message, ok)
	}
	if message, ok := questionMessage(&live, core.SessionAttentionWorking); ok {
		t.Fatalf("a working session has no question message: %q", message)
	}
}
