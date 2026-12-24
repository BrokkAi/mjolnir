package sessionruntime

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/client"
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

// Cancel on a permission form can be refused because the turn changed. The
// form is still open then, so the person reads why, in their language, and the
// refusal must not pass for one that says the form has ended.
func TestACancelRefusedByAChangedTurnIsWordedAndLeavesTheFormOpen(t *testing.T) {
	for _, changed := range []core.TurnChanged{{}, {PromptOpen: true}} {
		wire, err := json.Marshal(core.NewRelayProtocolError(core.RelayErrorCodeInvalidState, "reworded", false,
			core.RelayErrorDetailTurnChanged(changed)))
		if err != nil {
			t.Fatal(err)
		}
		var received core.RelayProtocolError
		if err := json.Unmarshal(wire, &received); err != nil {
			t.Fatalf("the detail does not survive the relay: %v (%s)", err, wire)
		}
		refused := elicitationRefusal(&RelayRejected{Err: received})
		var refusal core.Refusal
		if !errors.As(refused, &refusal) || refused.Error() != changed.Error() || client.IsElicitationNotPending(refused) {
			t.Fatalf("prompt open %t: refused with %v", changed.PromptOpen, refused)
		}
		if words := refusal.MessageIn(l10n.For("fr")); words == changed.Error() {
			t.Fatalf("prompt open %t: the refusal is not translated: %s", changed.PromptOpen, words)
		}
	}
}
