package daemon

import (
	"context"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
)

func TestLateWorkerHandbackSettlesQuotaWithoutStartingMove(t *testing.T) {
	remote := continuationRemote(t)
	env := continuationEnvironment(remote)
	env.startQuotaMove = func(context.Context, core.MoveSessionRequest, string, core.QuotaMoveContinuation, *core.UpgradeWork) (core.MoveOutcome, error) {
		panic("handback must prevent Move")
	}
	original := continuationTestView("one", true)
	continuationQuotaAssessed(&original)
	current := core.DeepClone(original)
	operational := current.Snapshot.Operational.Mut()
	operational.RecordedHandbacks = append(operational.RecordedHandbacks, core.SubagentHandback{CommandID: "request", Message: "Finished", RecordedAtMs: core.EpochMillis()})
	if err := remote.Publisher.Publish(t.Context(), "one", current); err != nil {
		t.Fatal(err)
	}
	if _, err := env.control.WaitForSession(t.Context(), "one", 5*time.Second); err != nil {
		t.Fatal(err)
	}
	gate := core.NewGate()
	work, err := gate.EnterUnlessDraining("quota assessment")
	if err != nil {
		t.Fatal(err)
	}
	reset := core.EpochMillis() + 3_600_000
	fallback := continuationRecoveryFor(&original, &reset)
	request := core.MoveSessionRequest{Preparation: core.MovePreparation{OperationID: "quota-move-test"}}
	done := make(chan error, 1)
	go func() {
		_, err := quotaSchedule(t.Context(), &env, "one", original, planMove{request: &request, destination: "peer", reason: "quota exhausted", fallback: fallback}, gate, work)
		done <- err
	}()
	req, ok := continuationRequest(t, remote, 3*time.Second)
	if !ok {
		t.Fatal("expected quota settlement")
	}
	submit := continuationSubmit(t, req, "quota settlement")
	command, ok := submit.Command.(core.RelayCommandSetQuotaRecovery)
	if !ok || command.Recovery == nil {
		t.Fatalf("command = %#v", submit.Command)
	}
	if command.Recovery.RetryAtMs != nil || command.Recovery.ResetAtMs != nil {
		t.Fatalf("recovery = %#v", command.Recovery)
	}
	submit.Reply.Send(sessionruntime.ClientSubmitReply{Ordinal: 4})
	req, ok = continuationRequest(t, remote, 3*time.Second)
	if !ok {
		t.Fatal("expected settlement sync")
	}
	sync, ok := req.(sessionruntime.RemoteSessionRequestSync)
	if !ok {
		t.Fatalf("settlement sync = %T", req)
	}
	sync.Reply.Send(nil)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if err := remote.Shutdown.Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}
}
