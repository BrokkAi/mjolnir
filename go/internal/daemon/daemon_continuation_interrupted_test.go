package daemon

import (
	"context"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestAutomaticMoveInterruptedReturnsErrorWithoutWaiting(t *testing.T) {
	remote := continuationRemote(t)
	env := continuationEnvironment(remote)
	env.startQuotaMove = func(_ context.Context, request core.MoveSessionRequest, _ string, _ core.QuotaMoveContinuation, work *core.UpgradeWork) (core.MoveOutcome, error) {
		work.Release()
		return core.MoveOutcome{SessionID: "one", OperationID: request.Preparation.OperationID, Outcome: "interrupted", ProfileID: "destination", TargetTemplateID: "local"}, nil
	}
	blocked := continuationTestView("one", true)
	continuationQuotaAssessed(&blocked)
	fallback := continuationRecoveryFor(&blocked, nil)
	gate := core.NewGate()
	work, err := gate.EnterUnlessDraining("quota assessment")
	if err != nil {
		t.Fatal(err)
	}
	request := core.MoveSessionRequest{Preparation: core.MovePreparation{OperationID: "quota-move-test"}}
	_, err = quotaSchedule(t.Context(), &env, "one", blocked, planMove{request: &request, destination: "destination", reason: "quota", fallback: fallback}, gate, work)
	if err == nil || !strings.Contains(err.Error(), "is awaiting recovery") {
		t.Fatalf("error = %v", err)
	}
	if _, ok, _ := remote.Requests.Requests.TryRecv(); ok {
		t.Fatal("interrupted Move submitted Wait")
	}
	if err := remote.Shutdown.Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}
}
