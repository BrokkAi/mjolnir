// Port of the tests of mj-worker/src/runtime_event_channel.rs.

//go:build unix || windows

package worker

import (
	"context"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestQuiescenceWaitingOnAnUnsentPermitIsWokenWhenItIsDropped(t *testing.T) {
	sender, receiver := newRuntimeEventChannel(1)
	permit, err := sender.Reserve(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	gate := receiver.gate
	changed := gate.changedCh()
	gate.mu.Lock()
	queued := gate.queued
	gate.mu.Unlock()
	if queued != 1 {
		t.Fatalf("queued = %d, want 1", queued)
	}
	permit.Release()
	select {
	case <-changed:
	case <-time.After(time.Second):
		t.Fatal("the waiter was not woken when the permit was dropped")
	}
	gate.mu.Lock()
	queued = gate.queued
	gate.mu.Unlock()
	if queued != 0 {
		t.Fatalf("queued = %d, want 0", queued)
	}
}

func TestQuiescenceCloseWaitsForAdmittedReplyAndSealsAdmission(t *testing.T) {
	shutdown := &quiesceShutdown{}
	guard := shutdown.tryBeginReply()
	if guard == nil {
		t.Fatal("the reply was not admitted")
	}
	closing := make(chan *core.SuspendRequest, 1)
	go func() { closing <- shutdown.closeAndWait(context.Background()) }()
	select {
	case <-closing:
		t.Fatal("the close returned before the admitted reply was delivered")
	case <-time.After(50 * time.Millisecond):
	}
	if shutdown.tryBeginReply() != nil {
		t.Fatal("admission stayed open after the close began")
	}
	request := core.SuspendRequest{
		Operation:     "op",
		Worker:        core.WorkerIdentity{Pid: 42, Start: 1},
		Checkout:      "/checkout",
		ChildSessions: []string{"child"},
	}
	shutdown.recordAccepted(request)
	select {
	case <-closing:
		t.Fatal("the close returned before the admitted reply was delivered")
	default:
	}
	guard.release()
	var accepted *core.SuspendRequest
	select {
	case accepted = <-closing:
	case <-time.After(time.Second):
		t.Fatal("the close did not return once the reply was delivered")
	}
	if accepted == nil {
		t.Fatal("the accepted request was lost")
	}
	if accepted.Operation != request.Operation || accepted.Worker != request.Worker ||
		accepted.Checkout != request.Checkout || len(accepted.ChildSessions) != 1 ||
		accepted.ChildSessions[0] != request.ChildSessions[0] {
		t.Fatalf("accepted %+v, want %+v", accepted, request)
	}
	if shutdown.tryBeginReply() != nil {
		t.Fatal("admission reopened")
	}
}
