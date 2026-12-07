// Port of the quiescence tests of mj-worker/src/worker_runtime/subagents.rs:
// the queue's reply acknowledgements and persist under a quiescing relay, and
// a direct peer send's admission.

//go:build unix

package worker

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestQuiescenceDirectPeerSendSpoilsCutAndHoldsAdmission(t *testing.T) {
	pair := newWorkerPair(t, peerTestInstance)
	step, release := delayedPeerStep()
	peer := spawnTestPeer(t, pair.childRoot, peerTestChildID, step)
	durable, err := DurableRelayOpen(pair.parentRoot, peerTestParentID, "test")
	subagentsMust(t, err)
	relay := NewRelayCell(durable)
	t.Cleanup(relay.Close)
	endpoint, err := SubagentEndpointOpen(pair.parentRoot)
	subagentsMust(t, err)
	endpoint.relay = relay
	endpoint.presence = unavailablePresence(pair.parentRoot)
	cut := RelayWriteValue(relay, func(guard *DurableRelay) core.RelayCursor { return readyCheckpoint(guard, "barrier-command-1") })
	served, client := subagentsStartCall(t, endpoint, peerSendRequest("cut-send", peerTestChildID, "hello"))
	peer.nextAttempt(t)
	_, receiver := newRuntimeEventChannel(1)
	eventGate := receiver.gate
	mutationGate := relay.mutationGate
	quiesceRequest := func(barrier string, expected core.RelayCursor) core.RelayRequestRequestQuiesce {
		return core.RelayRequestRequestQuiesce{
			Operation: "op", Checkout: pair.parentRoot, ChildSessions: []string{},
			BarrierCommandID: barrier, Expected: expected,
		}
	}
	refusal := RelayWriteValue(relay, func(guard *DurableRelay) quiesceAttempt {
		return tryAcceptQuiesce(guard, eventGate, mutationGate, quiesceRequest("barrier-command-1", cut))
	})
	if refusal.drainMore || refusal.accepted != nil || !quiesceInvalidState(refusal.answer) {
		t.Fatalf("a spoiled cut must be refused: %#v", refusal)
	}
	newCut := RelayWriteValue(relay, func(guard *DurableRelay) core.RelayCursor {
		if _, _, err := guard.CancelCheckpointBarrierOnDisconnect("barrier-command-1"); err != nil {
			t.Fatal(err)
		}
		return readyCheckpoint(guard, "barrier-command-2")
	})
	result := RelayWriteValue(relay, func(guard *DurableRelay) quiesceAttempt {
		return tryAcceptQuiesce(guard, eventGate, mutationGate, quiesceRequest("barrier-command-2", newCut))
	})
	if !result.drainMore {
		t.Fatalf("a direct peer send in flight must be waited for: %#v", result)
	}
	release()
	reply := subagentsReadReply(t, client, nil)
	if reply["accepted"] != true {
		t.Fatalf("%v", reply)
	}
	subagentsJoin(t, served)
	recheck := RelayWriteValue(relay, func(guard *DurableRelay) quiesceAttempt {
		return tryAcceptQuiesce(guard, eventGate, mutationGate, quiesceRequest("barrier-command-2", newCut))
	})
	if recheck.drainMore || recheck.accepted != nil || !quiesceInvalidState(recheck.answer) {
		t.Fatalf("a fresh cut crossed by an in-flight peer send must be refused: %#v", recheck)
	}
	if _, err := os.Stat(filepath.Join(pair.parentRoot, core.WorkerSuspendRequest)); err == nil {
		t.Fatal("a refused quiescence left a suspend request")
	}
	mutationGate.mu.Lock()
	inFlight := mutationGate.inFlight
	mutationGate.quiesced = true
	mutationGate.mu.Unlock()
	if inFlight != 0 {
		t.Fatalf("%d mutations still in flight", inFlight)
	}
	if _, err := subagentsExecuteRequest(context.Background(), peerSendRequest("after", peerTestChildID, "no"), endpoint); err == nil {
		t.Fatal("a send after the gate closed was served")
	}
	peer.shutdown()
}
