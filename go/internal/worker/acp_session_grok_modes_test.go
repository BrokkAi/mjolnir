package worker

import (
	"errors"
	"testing"

	"github.com/BrokkAi/acp-go/schema"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// Grok Build 2.0 advertises its modes, and the advertised list is the whole
// truth: a list without Plan refuses it rather than trying it anyway, as the
// fallback for Grok Build 1.0's missing list would.
func TestGrokSessionModeRefusesPlanWhenTheAdvertisedModesOmitIt(t *testing.T) {
	modes := &schema.SessionModeState{
		CurrentModeID: "default",
		AvailableModes: []schema.SessionMode{
			{ID: "default", Name: "Default"},
			{ID: "ask", Name: "Ask"},
		},
	}
	err := applySessionMode(t.Context(), nil, "session", core.HarnessKindGrok, nil, modes, "plan")
	var refusal *localSelectionRefusal
	if !errors.As(err, &refusal) {
		t.Fatalf("applySessionMode = %v, want a local refusal", err)
	}
}
