package daemon

import (
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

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
