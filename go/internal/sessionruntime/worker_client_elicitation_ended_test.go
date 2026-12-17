package sessionruntime

import (
	"encoding/json"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

// A worker says an answered elicitation had ended in the error's detail, so
// its sentence can be reworded; a worker from before the detail said it only
// in the sentence, and stopping an older worker's refusal from being read
// would restore a draft the reviewer no longer waits for.
func TestAnEndedElicitationIsReadFromTheDetailAndFromAnOlderWorkersSentence(t *testing.T) {
	ended := core.ElicitationNotPending{ElicitationID: "form-1"}
	current := core.NewRelayProtocolError(core.RelayErrorCodeInvalidState, "reworded: that form is gone", false,
		core.RelayErrorDetailElicitationNotPending{ElicitationID: ended.ElicitationID})
	wire, err := json.Marshal(current)
	if err != nil {
		t.Fatal(err)
	}
	var received core.RelayProtocolError
	if err := json.Unmarshal(wire, &received); err != nil {
		t.Fatalf("the detail does not survive the relay: %v (%s)", err, wire)
	}
	if !elicitationHadEnded(&RelayRejected{Err: received}) {
		t.Errorf("a reworded refusal with the detail is not read as ended: %s", wire)
	}
	older := core.NewRelayProtocolError(core.RelayErrorCodeInvalidState, ended.Error(), false, nil)
	if !elicitationHadEnded(&RelayRejected{Err: older}) {
		t.Errorf("an older worker's refusal %q is not read as ended", older.Message)
	}
	other := core.NewRelayProtocolError(core.RelayErrorCodeInvalidState, "relay session is quiescing", false, nil)
	if elicitationHadEnded(&RelayRejected{Err: other}) {
		t.Error("another invalid-state refusal is read as an ended elicitation")
	}
}

func TestStalePermissionCancelKeepsTheFormAndExplainsTheHandoff(t *testing.T) {
	rejection := &RelayRejected{Err: core.NewRelayProtocolError(core.RelayErrorCodeInvalidState, core.InterruptPromptTurnChanged, false, nil)}
	err := elicitationFailure(rejection)
	if !IsFinalRejection(err) || elicitationHadEnded(err) {
		t.Fatalf("expected a connected worker and a pending permission, got %v", err)
	}
	refusal, ok := core.RefusalOf(err)
	if !ok || refusal.Message() != core.InterruptPromptTurnChanged || refusal.MessageIn(l10n.For("fr")) == refusal.Message() {
		t.Fatalf("expected a localized handoff explanation, got %v", err)
	}
}
