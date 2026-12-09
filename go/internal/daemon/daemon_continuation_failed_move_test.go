package daemon

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
)

func TestFailedMovePublishesNoticeOnDisconnectAndReleasesRefusedWait(t *testing.T) {
	remote := continuationRemote(t)
	state := testRuntimeStateWith(t, controller.Controller{Config: core.DefaultConfig()})
	env := continuationEnvironment(remote)
	env.childSwitchRuntime = state
	env.startQuotaMove = func(_ context.Context, _ core.MoveSessionRequest, _ string, _ core.QuotaMoveContinuation, work *core.UpgradeWork) (core.MoveOutcome, error) {
		defer work.Release()
		private, recovery := "internal path leaked", "Retry the Move to restore the checkpoint."
		return core.MoveOutcome{SessionID: "one", OperationID: "op-move-1", Outcome: "failed", Error: &private, Recovery: &recovery, ProfileID: "test", TargetTemplateID: "localhost"}, nil
	}
	gate := core.NewGate()
	disconnected := continuationTestView("one", true)
	continuationQuotaAssessed(&disconnected)
	disconnected.Connected = false
	publishAndAwaitView(t, remote, "one", core.DeepClone(disconnected), func(v client.ManagedSessionView) bool { return !v.Connected && v.Snapshot != nil })
	reset := core.EpochMillis() + 3_600_000
	fallback := continuationRecoveryFor(&disconnected, &reset)
	request := core.MoveSessionRequest{Preparation: core.MovePreparation{OperationID: "quota-move-test"}}
	work, err := gate.EnterUnlessDraining("quota assessment")
	if err != nil {
		t.Fatal(err)
	}
	_, err = quotaSchedule(t.Context(), &env, "one", disconnected, planMove{request: &request, destination: "peer", reason: "quota exhausted", fallback: fallback}, gate, work)
	if err == nil {
		t.Fatal("disconnected source must keep fallback pending")
	}
	notices := noticeTexts(state)
	if len(notices) != 1 || !strings.Contains(notices[0], "Retry the Move to restore the checkpoint.") || strings.Contains(notices[0], "internal path leaked") {
		t.Fatalf("notices = %v", notices)
	}
	connected := continuationTestView("one", true)
	continuationQuotaAssessed(&connected)
	publishAndAwaitView(t, remote, "one", core.DeepClone(connected), func(v client.ManagedSessionView) bool { return v.Connected && v.Snapshot != nil })
	work, err = gate.EnterUnlessDraining("quota assessment")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := quotaSchedule(t.Context(), &env, "one", connected, planMove{request: &request, destination: "peer", reason: "quota exhausted", fallback: fallback}, gate, work)
		done <- err
	}()
	req, ok := continuationRequest(t, remote, 3*time.Second)
	if !ok {
		t.Fatal("expected initial Wait")
	}
	submit := continuationSubmit(t, req, "initial Wait")
	submit.Reply.Send(sessionruntime.ClientSubmitReply{Failure: &client.SubmitFailure{Message: "quota recovery evidence is stale", Refused: true}})
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("stale cursor refusal must end admitted attempt")
		}
	case <-remote.Requests.Requests.Ready():
		req, ok, _ := remote.Requests.Requests.TryRecv()
		t.Fatalf("stale refusal looped under admission: %#v (received=%v)", req, ok)
	case <-time.After(5 * time.Second):
		t.Fatal("waiting for refused quota wait timed out")
	}
	if labels := gate.ActiveLabels(); len(labels) != 0 {
		t.Fatalf("refused quota wait held admission: %v", labels)
	}
	if unanswered(&env, "one") || finished(&env, "one", &connected) {
		t.Fatal("refusal must leave no unanswered exchange or finished turn")
	}
	if _, ok, _ := remote.Requests.Requests.TryRecv(); ok {
		t.Fatal("stale refusal looped under admission")
	}
	if err := remote.Shutdown.Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}
}
