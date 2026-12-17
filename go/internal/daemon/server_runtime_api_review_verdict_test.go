package daemon

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func TestAReviewVerdictForAParkedSubAgentStartsItAndReachesItsRelay(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	storeParentAndChild(t, "child-1")
	storeParentAndChild(t, "child-no-handback")
	conn, err := store.OpenConnection(store.DatabasePath())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.Exec(`UPDATE subagent_sessions SET record_json=jsonb_set(mj_json(record_json),'{handback_tool}','false')::text WHERE child_session_id='child-no-handback'`); err != nil {
		t.Fatal(err)
	}
	verdict := func(key string) core.MailboxEvent {
		checkin := core.ReviewCheckinTargetUser
		round := uint32(3)
		return core.MailboxEvent{Key: key, Source: "review", Wake: true, CreatedAtMs: 1, Body: core.MailboxEventBodyReviewVerdict{ReviewID: "review-1", Repository: "/workspace/app", BaseCommit: "aaaaaaa", HeadCommit: "bbbbbbb", Tree: "ccccccc", Verdict: core.ReviewVerdictFindings{Synthesis: "a finding", Evidence: core.ReviewPassEvidence{ChainRound: &round, Checkin: &checkin}}}}
	}
	environment := &ControllerEnvironment{runtimeField: new(async.OnceLock[*RuntimeState])}
	for _, pair := range [][2]string{{"parent-1", "push-review:parent"}, {"child-1", "push-review:child"}, {"child-no-handback", "push-review:no-handback"}} {
		event := verdict(pair[1])
		state := core.TurnReviewState{ReviewChains: map[string]core.ReviewChainState{"/workspace/app": {Round: 3}}}
		if _, err := environment.DeliverVerdict(pair[0], "review-1", &state, core.FinishedReviewResolutionCompleted, []core.MailboxEvent{event}, nil); err != nil {
			t.Fatal(err)
		}
	}
	pending, err := store.PendingMailboxEvents(10)
	if err != nil || len(pending) != 3 {
		t.Fatalf("pending = %#v, %v", pending, err)
	}
	var row store.MailboxOutboxEntry
	for _, pair := range []struct {
		id     string
		target core.ReviewCheckinTarget
		unpark bool
	}{{"parent-1", core.ReviewCheckinTargetCard, false}, {"child-1", core.ReviewCheckinTargetParent, true}, {"child-no-handback", core.ReviewCheckinTargetUser, true}} {
		found := false
		for _, candidate := range pending {
			if candidate.TargetSessionID != pair.id {
				continue
			}
			found = true
			var event core.MailboxEvent
			if err := json.Unmarshal([]byte(candidate.EventJSON), &event); err != nil {
				t.Fatal(err)
			}
			body, ok := event.Body.(core.MailboxEventBodyReviewVerdict)
			if !ok {
				t.Fatalf("event = %#v", event)
			}
			findings, ok := body.Verdict.(core.ReviewVerdictFindings)
			if !ok || findings.Evidence.Checkin == nil || *findings.Evidence.Checkin != pair.target || candidate.Unpark != pair.unpark {
				t.Fatalf("event = %#v row = %#v", event, candidate)
			}
			if pair.id == "child-1" {
				row = candidate
			}
		}
		if !found {
			t.Fatalf("missing %s", pair.id)
		}
	}
	exports := newParkingTestExports(core.SessionStateParked, nil, true)
	remote, err := sessionruntime.SpawnRemoteSessionManager(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer remote.Shutdown.Close()
	remote.Targets.SendReplace([]sessiontypes.RelaySessionTarget{{SessionID: "child-1", Spec: core.NewCommandSpec("true", nil)}})
	view := continuationTestView("child-1", false)
	protocol := core.RelayProtocolVersion
	view.Snapshot.Operational.Mut().RelayProtocolVersion = &protocol
	if err := remote.Publisher.Publish(t.Context(), "child-1", view); err != nil {
		t.Fatal(err)
	}
	if _, err := remote.Control.Client().WaitForSession(t.Context(), "child-1", 5*time.Second); err != nil {
		t.Fatal(err)
	}
	var event core.MailboxEvent
	if err := json.Unmarshal([]byte(row.EventJSON), &event); err != nil {
		t.Fatal(err)
	}
	machine := core.DeliveryRecover("child-1", []core.DeliveryRow{{Key: event.Key}})
	core.DeliveryStep(&machine, core.DeliveryEventSweep{AttemptID: "attempt"})
	type outcome struct {
		result sweepDelivery
		err    error
	}
	done := make(chan outcome, 1)
	go func() {
		result, err := deliverMailboxEventWithMachine(t.Context(), exports, &remote.Control, "child-1", event, row.Unpark, &machine, struct{ V0, V1 string }{store.MailboxCommandID(event.Key), "attempt"})
		done <- outcome{result, err}
	}()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	request, ok := remote.Requests.Recv(ctx)
	cancel()
	if !ok {
		t.Fatal("no submit")
	}
	submit, ok := request.(sessionruntime.RemoteSessionRequestSubmit)
	if !ok {
		t.Fatalf("request = %T", request)
	}
	if exports.unparks.Load() != 1 {
		t.Fatalf("unparks = %d", exports.unparks.Load())
	}
	command, ok := submit.Command.(core.RelayCommandDeliverMailboxEvent)
	if !ok || command.Event.Key != "push-review:child" {
		t.Fatalf("command = %#v", submit.Command)
	}
	plain, ok := command.Event.Body.(core.MailboxEventBodyPlainText)
	if !ok || !strings.Contains(plain.Text, "call `handback`") {
		t.Fatalf("body = %#v", command.Event.Body)
	}
	submit.Reply.Send(sessionruntime.ClientSubmitReply{Ordinal: 3})
	result := <-done
	delivery, ok := result.result.(sweepDeliveryDelivery)
	if result.err != nil || !ok {
		t.Fatalf("delivery = %#v, %v", result.result, result.err)
	}
	accepted, ok := delivery.value.(store.MailboxEventDeliveryAccepted)
	if !ok || accepted.Value != 3 {
		t.Fatalf("accepted = %#v", delivery.value)
	}
}
