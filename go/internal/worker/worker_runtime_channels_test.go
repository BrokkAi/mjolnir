// Go-only tests of the runtime event channel's reservation, which stands in
// for Rust's Sender::reserve and the permit a form answer is recorded under
// (mj-worker/src/acp.rs, emit_elicitation_resolution).

package worker

import (
	"context"
	"slices"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/transcript"
)

func channelTestForm(id string) core.ElicitationRequest {
	return core.ElicitationRequest{ID: id, Message: "Proceed with " + id + "?", Fields: []core.ElicitationField{}}
}

// Two answers resolved at once must reach the relay in the order the turn
// context recorded them; otherwise the live answers change order when the
// relay echoes them back.
func TestConcurrentFormAnswersReachTheRelayInTheOrderTheyWereRecorded(t *testing.T) {
	forms := []core.ElicitationRequest{channelTestForm("form-a"), channelTestForm("form-b")}
	response := core.ElicitationResponse{Action: core.ElicitationResponseAccept, Content: map[string]core.ElicitationValue{}}
	for round := range 20000 {
		turnContext := &transcript.TurnContext{}
		events := newRuntimeEventQueue(acpEventChannelCapacity)
		start := make(chan struct{})
		results := make(chan error, len(forms))
		for index := range forms {
			go func() {
				<-start
				results <- emitElicitationResolution(context.Background(), RuntimeEventSenderFrom(events), turnContext, &forms[index], nil, "accept", &response, nil)
			}()
		}
		close(start)
		for range forms {
			if err := <-results; err != nil {
				t.Fatal(err)
			}
		}
		recorded := []string{}
		for _, input := range turnContext.TrustedUserInputs() {
			id, ok := input.ElicitationID()
			if !ok {
				t.Fatalf("round %d: input %q names no form", round, input.ID)
			}
			recorded = append(recorded, id)
		}
		sent := []string{}
		for range forms {
			resolved, ok := recvTest(events.rx).(core.RuntimeEventElicitationResolved)
			if !ok {
				t.Fatalf("round %d: the relay received something other than a resolution", round)
			}
			sent = append(sent, resolved.ElicitationID)
		}
		if !slices.Equal(sent, recorded) {
			t.Fatalf("round %d: sent %q, recorded %q", round, sent, recorded)
		}
	}
}

// An answer whose echo cannot reach the relay is not recorded: it would
// stay in the live answers without ever being journaled.
func TestAFormAnswerTheRelayCannotTakeIsNotRecorded(t *testing.T) {
	form := channelTestForm("form-a")
	response := core.ElicitationResponse{Action: core.ElicitationResponseAccept, Content: map[string]core.ElicitationValue{}}

	stopped := newRuntimeEventQueue(1)
	stopped.rx.Drop()
	full := newRuntimeEventQueue(1)
	if err := full.TrySend(core.RuntimeEventNotice{Message: "queued"}); err != nil {
		t.Fatal(err)
	}
	ended, cancel := context.WithCancel(context.Background())
	cancel()
	for _, testCase := range []struct {
		name   string
		ctx    context.Context
		events *runtimeEventQueue
		queued int
	}{
		{"the coordinator stopped", context.Background(), stopped, 0},
		{"the context ended while the channel was full", ended, full, 1},
	} {
		turnContext := &transcript.TurnContext{}
		err := emitElicitationResolution(testCase.ctx, RuntimeEventSenderFrom(testCase.events), turnContext, &form, nil, "accept", &response, nil)
		if err != errRelayEventCoordinatorStopped {
			t.Fatalf("%s: error %v", testCase.name, err)
		}
		if inputs := turnContext.TrustedUserInputs(); len(inputs) != 0 {
			t.Fatalf("%s: recorded %#v", testCase.name, inputs)
		}
		if queued := testCase.events.rx.Len(); queued != testCase.queued {
			t.Fatalf("%s: %d events queued, want %d", testCase.name, queued, testCase.queued)
		}
		// No reservation is left behind.
		if available := testCase.events.AvailableCapacity(); available != 1-testCase.queued {
			t.Fatalf("%s: %d slots free, want %d", testCase.name, available, 1-testCase.queued)
		}
	}
}

// sendTestCommand sends command, waiting for room (Rust:
// `commands.send(command).await.unwrap()`).
func sendTestCommand(commands *commandChannel, command CommandRequest) {
	if err := commands.Send(context.Background(), command); err != nil {
		panic(err)
	}
}

// recvTest is `<-rx` on a queue the test reads from alone: it waits for the
// next value, and yields the zero value once the queue is closed and drained,
// as receiving from a closed Go channel did.
func recvTest[T any](rx *async.MpscReceiver[T]) T {
	value, _ := rx.Recv(context.Background())
	return value
}
