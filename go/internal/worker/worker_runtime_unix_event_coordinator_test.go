// Go-only test that the relay coordinator task owns the receiving side of the
// runtime event channel, as Rust's coordinator owns (and drops) the receiver
// (mj-worker/src/worker_runtime/unix.rs, start_bridge).

//go:build unix || windows

package worker

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// Once the started event coordinator is stopped as the supervisor stops it,
// a sender's reservation fails at once and a guardian verdict that was
// waiting for its slot answers with the relay event channel error without
// recording the review.
func TestAStoppedEventCoordinatorRefusesNewReservations(t *testing.T) {
	temp := t.TempDir()
	durable, err := openRelay(t, temp, "stopped-coordinator", "test")
	if err != nil {
		t.Fatal(err)
	}
	relay := NewRelayCell(durable)
	events := newRuntimeEventQueue(1)
	setup := &preparedAcpSetup{
		commandsTx: newCommandChannel(1),
		eventsTx:   RuntimeEventSenderFrom(events),
		eventsRx:   runtimeEventReceiverFrom(events),
		userShells: NewUserShellRegistry(temp, map[string]string{}, RuntimeEventSenderFrom(newRuntimeEventQueue(1))),
	}
	endpoint := &GuardianEndpoint{}
	d, spec := guardianReservationDriver(t, endpoint, events)
	task, abort := spawnEventCoordinator(setup, relay, newDispatchWakeChannel(), &taskMonitors{}, nil, nil, newQuiesceQueue(), newCancellationToken())

	done := startGuardianReservationReview(d)
	request := guardianWaitForRequest(t, endpoint)
	stopFailedCoordinator(abort, task)

	if _, err := events.Reserve(context.Background()); !errors.Is(err, async.ErrChannelClosed) {
		t.Fatalf("reserve after the coordinator stopped: %v, want the closed channel", err)
	}
	endpoint.Complete(core.GuardianReviewResult{
		RequestID: request.RequestID,
		Decision:  core.GuardianReviewOutcomeAllow{Stage: "utility_llm"},
	})
	outcome := awaitGuardianReservationOutcome(t, done)
	if outcome.err == nil || !reflect.DeepEqual(outcome.err, error(relayEventChannelError())) {
		t.Fatalf("answer %#v, error %v; want the relay event channel error", outcome.answer, outcome.err)
	}
	if reviews := spec.TurnContext.PriorGuardianReviews(); len(reviews) != 0 {
		t.Fatalf("recorded %#v", reviews)
	}
}
