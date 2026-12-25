// Port of wire_budget_queue_refusal_keeps_the_worker_connection from
// mj-session-runtime/src/session_manager/tests.rs.

//go:build unix

package sessionruntime

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
)

func TestWireBudgetQueueRefusalKeepsTheWorkerConnection(t *testing.T) {
	const child = "MJ_TEST_WIRE_BUDGET_QUEUE_CHILD"
	if !smIsChild(child) {
		smRunInIsolatedChild(t, child, "TestWireBudgetQueueRefusalKeepsTheWorkerConnection")
		return
	}
	ctx := context.Background()
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	RegisterLeasedRelaySession()
	root := smRelayRoot(t)
	opened, err := worker.DurableRelayOpen(root, core.LeasedRelaySession, "test")
	if err != nil {
		t.Fatal(err)
	}
	relay := &lockedRelay{relay: opened}
	target := LeasedRelayTarget(root)
	relayClient, peer := relayAckRacePeer(t, relay, nil)
	connection, err := connectStandaloneInner(ctx, &target, relayClient, nil)
	if err != nil {
		t.Fatal(err)
	}
	gate := core.NewRecoveryGate()
	beforeFence := func() uint64 {
		relay.mu.Lock()
		defer relay.mu.Unlock()
		return relay.relay.LatestOrdinal()
	}()
	hold := gate.AcquireCloseKind(core.LeasedRelaySession, core.CloseKindClose)
	_, fencedErr := SubmitActorCommand(ctx, gate, &target, &connection, "fenced-prompt", smPrompt("must not send"), smActorSync(gate, &target, &connection))
	var notSent NotSent
	if fencedErr == nil || !errors.As(fencedErr, &notSent) {
		t.Fatalf("a fenced submission was not reported as not sent: %v", fencedErr)
	}
	if fenceFailure := SubmitFailureOf(fencedErr); fenceFailure.Failure.Unconfirmed || fenceFailure.Failure.Refused {
		t.Fatalf("failure = %+v", fenceFailure)
	}
	updates, _ := CoalescedUpdateChannel()
	updates.SessionGate = gate
	reply, answered := async.NewOneshot[SubmitReply]()
	if snapshot, err := DeliverSubmit(ctx, &target, &connection, DeferredSubmit{
		QueuedAt:  time.Now(),
		CommandID: "fenced-delivery",
		Command:   smPrompt("must not send"),
		Reply:     reply,
	}, updates, smActorSync(gate, &target, &connection)); snapshot != nil || err != nil {
		t.Fatalf("a submission that never reached the worker caught up: %v, %v", snapshot, err)
	}
	if answer, err := answered.Recv(ctx); err != nil || answer.Failure == nil {
		t.Fatalf("a fenced delivery was accepted: %v, %v", answer, err)
	}
	if connection == nil {
		t.Fatal("local fencing must preserve the relay connection")
	}
	func() {
		relay.mu.Lock()
		defer relay.mu.Unlock()
		if got := relay.relay.LatestOrdinal(); got != beforeFence {
			t.Fatalf("latest ordinal %d, want %d", got, beforeFence)
		}
	}()
	hold.Release()
	queuedID := strings.Repeat("q", 128)
	refusedID := strings.Repeat("r", 128)
	command := smPrompt("do the work")
	if _, err := SubmitActorCommand(ctx, gate, &target, &connection, "active-prompt", command, smActorSync(gate, &target, &connection)); err != nil {
		t.Fatal(err)
	}
	if _, err := SubmitActorCommand(ctx, gate, &target, &connection, queuedID, command, smActorSync(gate, &target, &connection)); err != nil {
		t.Fatal(err)
	}
	before := func() uint64 {
		relay.mu.Lock()
		defer relay.mu.Unlock()
		// Use two events so neither observation reaches the separate event
		// budget and gets truncated before it can fill the operational state.
		if _, err := relay.relay.RecordObservation(core.RelayObservationConfigurationUpdated{
			Key:   "wire-budget-padding",
			Value: strings.Repeat("z", 32*1024),
		}); err != nil {
			t.Fatal(err)
		}
		snapshot, err := worker.ReadRelaySnapshot(root)
		if err != nil {
			t.Fatal(err)
		}
		key := "wire-budget-fixture"
		snapshot.Config[key] = ""
		encoded, err := core.SerdeJSON(snapshot.OperationalState())
		if err != nil {
			t.Fatal(err)
		}
		used := len(encoded)
		if _, err := relay.relay.RecordObservation(core.RelayObservationConfigurationUpdated{
			Key:   key,
			Value: strings.Repeat("z", core.RelayStateByteBudget-used-80),
		}); err != nil {
			t.Fatal(err)
		}
		return relay.relay.LatestOrdinal()
	}()

	_, err = SubmitActorCommand(ctx, gate, &target, &connection, refusedID, command, smActorSync(gate, &target, &connection))
	if err == nil {
		t.Fatal("a full queue accepted another prompt")
	}
	failure := SubmitFailureOf(err)
	if failure.Code == nil || *failure.Code != core.RelayErrorCodeInvalidState {
		t.Fatalf("code = %v, want InvalidState", failure.Code)
	}
	if !failure.Failure.Refused {
		t.Fatal("the full queue was not a refusal")
	}
	if failure.Failure.Unconfirmed {
		t.Fatal("the full queue was reported unconfirmed")
	}
	if want := "The session queue is full. Wait for queued prompts to run or remove queued input, then try again."; failure.Failure.Message != want {
		t.Fatalf("message = %q, want %q", failure.Failure.Message, want)
	}
	if connection == nil {
		t.Fatal("the refusal dropped the worker connection")
	}
	func() {
		relay.mu.Lock()
		defer relay.mu.Unlock()
		if got := relay.relay.LatestOrdinal(); got != before {
			t.Fatalf("latest ordinal %d, want %d", got, before)
		}
		queue := relay.relay.OperationalState().QueuedPrompts
		if len(queue) != 1 {
			t.Fatalf("queue = %v", queue)
		}
		if queue[0].CommandID != queuedID {
			t.Fatalf("queued %q, want %q", queue[0].CommandID, queuedID)
		}
	}()

	if _, err := SubmitActorCommand(ctx, gate, &target, &connection, "remove-old-prompt",
		core.RelayCommandRemoveQueuedPrompt{QueuedCommandID: queuedID}, smActorSync(gate, &target, &connection)); err != nil {
		t.Fatal(err)
	}
	if _, err := SubmitActorCommand(ctx, gate, &target, &connection, refusedID, command, smActorSync(gate, &target, &connection)); err != nil {
		t.Fatal(err)
	}
	relay.mu.Lock()
	queue := relay.relay.OperationalState().QueuedPrompts
	relay.mu.Unlock()
	if len(queue) == 0 || queue[0].CommandID != refusedID {
		t.Fatalf("queue = %v, want the previously refused prompt first", queue)
	}
	connection.Close()
	if attachments := <-peer; len(attachments) != 1 {
		t.Fatalf("the connection attached %d times, want 1: %v", len(attachments), attachments)
	}
}
