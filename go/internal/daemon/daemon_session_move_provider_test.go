package daemon

import (
	"errors"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestAutomaticQuotaMoveAdmissionRequiresRecoveryEnabled(t *testing.T) {
	config := core.DefaultConfig()
	config.Jev.Enabled = false
	state := testRuntimeStateWith(t, controller.Controller{Config: config, State: core.NewStateState()})
	request := core.MoveSessionRequest{Preparation: core.MovePreparation{
		OperationID: "quota-recovery-off",
		Selection:   core.MoveSelection{SessionID: "one"},
	}}
	_, err := state.admitMoveSession(t.Context(), request, nil, &struct {
		V0 string
		V1 core.QuotaMoveContinuation
	}{"quota stop", core.QuotaMoveContinuationPrompt})
	if !errors.Is(err, errAutomaticQuotaRecoveryDisabled) {
		t.Fatalf("admission error = %v, want recovery-disabled refusal", err)
	}
}

func TestMoveLifecycleDedupIncludesOnlyPresentProviderPin(t *testing.T) {
	request := core.MoveSessionRequest{Preparation: core.MovePreparation{Selection: core.MoveSelection{SessionID: "session"}}}
	legacy, err := moveLifecycleRequestKey(request, nil)
	if err != nil {
		t.Fatal(err)
	}
	want, err := core.SerdeJSON([]any{request.Preparation.Selection, request.Queue, request.AcknowledgeInterruption, nil})
	if err != nil {
		t.Fatal(err)
	}
	if legacy != string(want) {
		t.Fatalf("legacy key changed: %s", legacy)
	}
	request.ExpectedProvider = core.QuotaProviderOpenAI{}
	openAI, err := moveLifecycleRequestKey(request, nil)
	if err != nil {
		t.Fatal(err)
	}
	request.ExpectedProvider = core.QuotaProviderOther{Value: "proxy"}
	proxy, err := moveLifecycleRequestKey(request, nil)
	if err != nil {
		t.Fatal(err)
	}
	if legacy == openAI || legacy == proxy || openAI == proxy {
		t.Fatal("different provider pins must not join the same lifecycle")
	}
}
