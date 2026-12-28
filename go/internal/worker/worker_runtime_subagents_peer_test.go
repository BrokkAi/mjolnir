// Port of the peer_accelerator tests of
// mj-worker/src/worker_runtime/subagents.rs.

//go:build unix || windows

package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func peerSendRequest(requestID, target, text string) core.SubagentToolRequest {
	return core.SubagentToolRequest{
		RequestID:   requestID,
		CreatedAtMs: 7,
		Action:      core.SubagentToolActionSendMessage{ChildSessionID: target, Message: text},
	}
}

// unavailablePresence: zero grace, the daemon was already down before the
// send.
func unavailablePresence(root string) *DaemonPresence {
	return openDaemonPresenceWithGrace(root, 0)
}

func connectedPresence(root string) (*DaemonPresence, *ConnectionPresence) {
	presence := openDaemonPresenceWithGrace(root, 45*time.Second)
	connection := presence.connect()
	presence.queueDrained(connection.ConnectionID())
	return presence, connection
}

// deliverEventToTarget simulates the daemon's catch-up delivery of an
// already-queued request, and consumes the attempt it produces on the test
// target.
func deliverEventToTarget(t *testing.T, endpoint *SubagentEndpoint, peer *testPeer, requestID, text string) {
	t.Helper()
	send, ok := endpoint.localPeer.prepareSendMessage(peerTestChildID, requestID, text, 7)
	if !ok {
		t.Fatal("the child resolves")
	}
	outcome := submitPeerMailboxTo(t.Context(), &send.target, &send.event, nil)
	if _, accepted := outcome.(peerSubmitAccepted); !accepted {
		t.Fatalf("daemon catch-up delivery must be accepted: %#v", outcome)
	}
	if attempt := peer.nextAttempt(t); attempt.eventKey != send.eventKey {
		t.Fatal(attempt.eventKey)
	}
}

func setPeerCheckpointBarrier(t *testing.T, peer *testPeer) {
	t.Helper()
	peer.withRelay(func(relay *DurableRelay) {
		reason := "test barrier"
		submitRelay(relay, "barrier-command-1", core.RelayCommandBeginCheckpoint{Reason: &reason})
		if _, err := relay.ClaimPendingCommands(true); err != nil {
			t.Fatal(err)
		}
		barrier := relay.OperationalState().CheckpointBarrier
		if barrier == nil || *barrier != "barrier-command-1" {
			t.Fatalf("%v", barrier)
		}
	})
}

// peerQueueState runs inspect on the endpoint's queue under its lock.
func peerQueueState(endpoint *SubagentEndpoint, inspect func(state *queueState)) {
	endpoint.state.mu.Lock()
	defer endpoint.state.mu.Unlock()
	inspect(&endpoint.state.state)
}

func peerHas(set map[string]struct{}, id string) bool {
	_, ok := set[id]
	return ok
}

// peerCall serves one socket call and returns its reply.
func peerCall(t *testing.T, endpoint *SubagentEndpoint, request core.SubagentToolRequest) map[string]any {
	t.Helper()
	served, client := subagentsStartCall(t, endpoint, request)
	reply := subagentsReadReply(t, client, nil)
	subagentsJoin(t, served)
	return reply
}

// Parent -> own borrowed child over the sibling's real control.sock with no
// daemon collecting at all.
func TestColocatedSendMessageAcceleratesToOwnChildWithNoDaemon(t *testing.T) {
	pair := newWorkerPair(t, peerTestInstance)
	peer := spawnTestPeer(t, pair.childRoot, peerTestChildID)
	endpoint, err := SubagentEndpointOpen(pair.parentRoot)
	subagentsMust(t, err)
	endpoint.presence = unavailablePresence(pair.parentRoot)

	reply := peerCall(t, endpoint, peerSendRequest("request-1", peerTestChildID, "keep going"))
	if reply["accepted"] != true {
		t.Fatalf("%v", reply)
	}
	payload := subagentsRefusalPayload(t, reply)
	if payload["status"] != "accepted" || payload["via"] != "mailbox" ||
		payload["event_key"] != "subagent-message-request-1" || payload["child_session_id"] != peerTestChildID ||
		payload["session_title"] != "task-"+peerTestChildID {
		t.Fatalf("%v", payload)
	}
	if _, ok := payload["turn_id"]; ok {
		t.Fatalf("%v", payload)
	}
	peerQueueState(endpoint, func(state *queueState) {
		if _, ok := state.requests["request-1"]; !ok {
			t.Fatal("the durable request stays for the daemon's catch-up")
		}
		if !peerHas(state.answeredWithoutAck, "request-1") || len(state.completions) != 0 {
			t.Fatalf("%+v", state)
		}
		if len(state.unconfirmedSendOrder) != 0 {
			t.Fatal("the accepted send confirms itself")
		}
	})
	attempt := peer.nextAttempt(t)
	if attempt.eventKey != "subagent-message-request-1" || len(attempt.afterEventKeys) != 0 {
		t.Fatalf("%+v", attempt)
	}
	if keys := peer.undelivered(); !reflect.DeepEqual(keys, []string{"subagent-message-request-1"}) {
		t.Fatalf("the target is woken exactly once: %v", keys)
	}
}

// Own borrowed child -> parent, with the session-message event shape the
// daemon also uses.
func TestColocatedSendMessageAcceleratesToTheParentWithNoDaemon(t *testing.T) {
	pair := newWorkerPair(t, peerTestInstance)
	peer := spawnTestPeer(t, pair.parentRoot, peerTestParentID)
	endpoint, err := SubagentEndpointOpen(pair.childRoot)
	subagentsMust(t, err)
	endpoint.presence = unavailablePresence(pair.childRoot)

	reply := peerCall(t, endpoint, peerSendRequest("request-2", peerTestParentID, "report ready"))
	if reply["accepted"] != true {
		t.Fatalf("%v", reply)
	}
	payload := subagentsRefusalPayload(t, reply)
	if payload["status"] != "accepted" || payload["event_key"] != "session-message-request-2" ||
		payload["session_id"] != peerTestParentID {
		t.Fatalf("%v", payload)
	}
	if turn, ok := payload["turn_id"]; !ok || turn != nil {
		t.Fatalf("%v", payload)
	}
	if _, ok := payload["child_session_id"]; ok {
		t.Fatalf("%v", payload)
	}
	if _, ok := payload["session_title"]; ok {
		t.Fatalf("parent peer has no task name, got session_title: %v", payload)
	}
	attempt := peer.nextAttempt(t)
	want := core.MailboxEventBody(core.MailboxEventBodySessionMessage{
		From: core.Sender{Type: core.SenderSession, ID: peerTestChildID, Title: "task-" + peerTestChildID},
		Text: "report ready",
	})
	if !reflect.DeepEqual(attempt.event.Body, want) {
		t.Fatalf("%#v", attempt.event.Body)
	}
}

// A fast daemon completion owns the caller even when the accelerator
// accepted first: no receipt is leaked, and the real result wins.
func TestFastDaemonCompletionWinsOverTheAccelerator(t *testing.T) {
	pair := newWorkerPair(t, peerTestInstance)
	step, release := delayedPeerStep()
	peer := spawnTestPeer(t, pair.childRoot, peerTestChildID, step)
	endpoint, err := SubagentEndpointOpen(pair.parentRoot)
	subagentsMust(t, err)

	served, client := subagentsStartCall(t, endpoint, peerSendRequest("request-3", peerTestChildID, "keep going"))
	peer.nextAttempt(t)
	_, err = endpoint.Complete(subagentsTestDone("request-3"))
	subagentsMust(t, err)
	release()

	reply := subagentsReadReply(t, client, nil)
	subagentsJoin(t, served)
	if reply["accepted"] != true ||
		subagentsGet(reply, "result", "request_id") != "request-3" || subagentsGet(reply, "result", "message") != "done" {
		t.Fatalf("%v", reply)
	}
	peerQueueState(endpoint, func(state *queueState) {
		if len(state.answeredWithoutAck) != 0 {
			t.Fatal("a real completion answers the caller; no synthetic receipt")
		}
		if len(state.unconfirmedSendOrder) != 0 {
			t.Fatalf("%v", state.unconfirmedSendOrder)
		}
		if _, ok := state.completions["request-3"]; !ok {
			t.Fatal("the completion is stored")
		}
	})
}

// A lost target ACK resubmits the exact same command_id; the target's
// Layer-1 ledger returns Accepted without a second wake.
func TestLostPeerAckResubmitsTheSameCommandWithoutDoubleDelivery(t *testing.T) {
	pair := newWorkerPair(t, peerTestInstance)
	peer := spawnTestPeer(t, pair.childRoot, peerTestChildID, peerStepAcceptThenDrop{})
	endpoint, err := SubagentEndpointOpen(pair.parentRoot)
	subagentsMust(t, err)
	endpoint.presence = unavailablePresence(pair.parentRoot)

	reply := peerCall(t, endpoint, peerSendRequest("request-4", peerTestChildID, "keep going"))
	if payload := subagentsRefusalPayload(t, reply); payload["status"] != "accepted" {
		t.Fatalf("%v", payload)
	}
	first := peer.nextAttempt(t)
	second := peer.nextAttempt(t)
	if first.commandID != second.commandID {
		t.Fatal("the resubmit must reuse the deterministic command_id")
	}
	if keys := peer.undelivered(); !reflect.DeepEqual(keys, []string{first.eventKey}) {
		t.Fatalf("the accepted first attempt is not delivered twice: %v", keys)
	}
	peerQueueState(endpoint, func(state *queueState) {
		if _, ok := state.requests["request-4"]; !ok || !peerHas(state.answeredWithoutAck, "request-4") {
			t.Fatalf("%+v", state)
		}
	})
}

// When the resubmit cannot prove acceptance, the send is reported as an
// unknown outcome and never withdrawn.
func TestUnconfirmableLostPeerAckReportsUnknownWithoutWithdrawing(t *testing.T) {
	pair := newWorkerPair(t, peerTestInstance)
	peer := spawnTestPeer(t, pair.childRoot, peerTestChildID, peerStepAcceptThenDrop{}, peerStepDropConnection{})
	endpoint, err := SubagentEndpointOpen(pair.parentRoot)
	subagentsMust(t, err)
	endpoint.presence = unavailablePresence(pair.parentRoot)

	reply := peerCall(t, endpoint, peerSendRequest("request-5", peerTestChildID, "keep going"))
	if reply["accepted"] != true {
		t.Fatalf("%v", reply)
	}
	payload := subagentsRefusalPayload(t, reply)
	if payload["status"] != "daemon_unavailable_outcome_unknown" || payload["claimed"] != true || payload["request_id"] != "request-5" {
		t.Fatalf("%v", payload)
	}
	peerQueueState(endpoint, func(state *queueState) {
		if _, ok := state.requests["request-5"]; !ok {
			t.Fatal("an unconfirmable send is never withdrawn")
		}
		if !peerHas(state.answeredWithoutAck, "request-5") || len(state.claimedRequests) != 0 {
			t.Fatalf("%+v", state)
		}
		if order := state.unconfirmedSendOrder[peerTestChildID]; len(order) != 1 {
			t.Fatalf("the uncertain send keeps its ordering place: %v", order)
		}
	})
	body, err := os.ReadFile(filepath.Join(pair.parentRoot, DaemonReturnNoticeFile))
	subagentsMust(t, err)
	var notice map[string]any
	subagentsMust(t, json.Unmarshal(body, &notice))
	if !reflect.DeepEqual(notice["unknown_outcome_tools"], []any{"send_message"}) {
		t.Fatalf("%v", notice)
	}

	first := peer.nextAttempt(t)
	second := peer.nextAttempt(t)
	if first.commandID != second.commandID {
		t.Fatal("the resubmit reuses the command id")
	}
	if keys := peer.undelivered(); !reflect.DeepEqual(keys, []string{first.eventKey}) {
		t.Fatalf("%v", keys)
	}
}

// A target that accepted the frame and then vanished cannot be resubmitted,
// so the send stays queued as an unknown outcome.
func TestLostPeerAckAfterTargetVanishedReportsUnknown(t *testing.T) {
	pair := newWorkerPair(t, peerTestInstance)
	peer := spawnTestPeerOnce(t, pair.childRoot, peerTestChildID, peerStepAcceptThenDrop{})
	endpoint, err := SubagentEndpointOpen(pair.parentRoot)
	subagentsMust(t, err)
	endpoint.presence = unavailablePresence(pair.parentRoot)

	reply := peerCall(t, endpoint, peerSendRequest("request-10", peerTestChildID, "keep going"))
	if payload := subagentsRefusalPayload(t, reply); payload["status"] != "daemon_unavailable_outcome_unknown" {
		t.Fatalf("%v", payload)
	}
	if reply["accepted"] != true {
		t.Fatalf("%v", reply)
	}
	peerQueueState(endpoint, func(state *queueState) {
		if _, ok := state.requests["request-10"]; !ok || !peerHas(state.answeredWithoutAck, "request-10") ||
			peerHas(state.claimedRequests, "request-10") {
			t.Fatalf("%+v", state)
		}
	})
	attempt := peer.nextAttempt(t)
	if keys := peer.undelivered(); !reflect.DeepEqual(keys, []string{attempt.eventKey}) {
		t.Fatalf("the first attempt was accepted exactly once: %v", keys)
	}
	peer.noAttempt(t)
}

// An explicit refusal of the idempotent resubmit proves the target never
// accepted the first attempt, so Milestone 2's withdrawal runs.
// A refusal of a resubmit cannot resolve the first lost acknowledgement.
func TestExplicitResubmitRefusalPreservesTheLostAckSend(t *testing.T) {
	pair := newWorkerPair(t, peerTestInstance)
	peer := spawnTestPeer(t, pair.childRoot, peerTestChildID, peerStepDropConnection{})
	setPeerCheckpointBarrier(t, peer)
	endpoint, err := SubagentEndpointOpen(pair.parentRoot)
	subagentsMust(t, err)
	endpoint.presence = unavailablePresence(pair.parentRoot)

	reply := peerCall(t, endpoint, peerSendRequest("request-6", peerTestChildID, "keep going"))
	if reply["accepted"] != true {
		t.Fatalf("%v", reply)
	}
	if payload := subagentsRefusalPayload(t, reply); payload["status"] != "daemon_unavailable_outcome_unknown" {
		t.Fatalf("%v", payload)
	}
	peerQueueState(endpoint, func(state *queueState) {
		if _, queued := state.requests["request-6"]; !queued {
			t.Fatal("the request stays queued")
		}
		if !peerHas(state.peerDeliveryUnconfirmed, "request-6") {
			t.Fatal("the lost acknowledgement stays unconfirmed")
		}
		if !peerHas(state.answeredWithoutAck, "request-6") {
			t.Fatal("the caller is answered without an acknowledgement")
		}
	})
	if first, second := peer.nextAttempt(t), peer.nextAttempt(t); first.commandID != second.commandID {
		t.Fatal("the resubmit reuses the command id")
	}
}

// Ordering across routes: a barriered message stays unconfirmed; a later
// peer send is refused until its exact predecessor reaches the target, then
// both are pruned from the unconfirmed order.
func TestPeerOrderWaitsForPredecessorsAndPrunesThem(t *testing.T) {
	pair := newWorkerPair(t, peerTestInstance)
	peer := spawnTestPeer(t, pair.childRoot, peerTestChildID)
	setPeerCheckpointBarrier(t, peer)
	endpoint, err := SubagentEndpointOpen(pair.parentRoot)
	subagentsMust(t, err)
	presence, connection := connectedPresence(pair.parentRoot)
	defer connection.Close()
	endpoint.presence = presence

	for _, message := range []struct{ id, text string }{{"message-1", "first"}, {"message-2", "second"}} {
		served, client := subagentsStartCall(t, endpoint, peerSendRequest(message.id, peerTestChildID, message.text))
		attempt := peer.nextAttempt(t)
		if len(attempt.afterEventKeys) != 0 && attempt.afterEventKeys[0] != "subagent-message-message-1" {
			t.Fatalf("%v", attempt.afterEventKeys)
		}
		// The daemon route completes it while the target is held.
		_, err := endpoint.Complete(subagentsTestDone(message.id))
		subagentsMust(t, err)
		reply := subagentsReadReply(t, client, nil)
		subagentsJoin(t, served)
		if subagentsGet(reply, "result", "message") != "done" {
			t.Fatalf("%v", reply)
		}
	}
	peerQueueState(endpoint, func(state *queueState) {
		var keys []string
		for _, send := range state.unconfirmedSendOrder[peerTestChildID] {
			keys = append(keys, send[1])
		}
		if !slices.Equal(keys, []string{"subagent-message-message-1", "subagent-message-message-2"}) {
			t.Fatalf("%v", keys)
		}
	})

	peer.withRelay(func(relay *DurableRelay) {
		if _, _, err := relay.CancelCheckpointBarrierOnDisconnect("barrier-command-1"); err != nil {
			t.Fatal(err)
		}
		if barrier := relay.OperationalState().CheckpointBarrier; barrier != nil {
			t.Fatalf("%v", *barrier)
		}
	})
	deliverEventToTarget(t, endpoint, peer, "message-1", "first")

	// Message 3 still cannot overtake message 2, which never reached the
	// target, so the daemon keeps the ordering.
	served, client := subagentsStartCall(t, endpoint, peerSendRequest("message-3", peerTestChildID, "third"))
	third := peer.nextAttempt(t)
	if !slices.Equal(third.afterEventKeys, []string{"subagent-message-message-2"}) {
		t.Fatalf("the single newest predecessor stands for the whole prefix: %v", third.afterEventKeys)
	}
	_, err = endpoint.Complete(subagentsTestDone("message-3"))
	subagentsMust(t, err)
	reply := subagentsReadReply(t, client, nil)
	subagentsJoin(t, served)
	if subagentsGet(reply, "result", "message") != "done" {
		t.Fatalf("%v", reply)
	}

	deliverEventToTarget(t, endpoint, peer, "message-2", "second")
	deliverEventToTarget(t, endpoint, peer, "message-3", "third")

	served, client = subagentsStartCall(t, endpoint, peerSendRequest("message-4", peerTestChildID, "fourth"))
	fourth := peer.nextAttempt(t)
	if !slices.Equal(fourth.afterEventKeys, []string{"subagent-message-message-3"}) {
		t.Fatalf("%v", fourth.afterEventKeys)
	}
	reply = subagentsReadReply(t, client, nil)
	subagentsJoin(t, served)
	if payload := subagentsRefusalPayload(t, reply); payload["status"] != "accepted" {
		t.Fatalf("%v", payload)
	}
	peerQueueState(endpoint, func(state *queueState) {
		if len(state.unconfirmedSendOrder) != 0 {
			t.Fatalf("all proven predecessors and this send are pruned: %v", state.unconfirmedSendOrder)
		}
	})
}

func peerQueuedResult(id string) core.SubagentToolResult {
	return core.SubagentToolResult{RequestID: id, CompletedAtMs: 2, IsError: false, Message: `{"status":"queued","via":"mailbox"}`}
}

// Twenty daemon-routed sends that completed as queued must not permanently
// lock out the accelerator: one newest predecessor is enough, and an
// accepted send prunes the whole prefix.
func TestTwentyQueuedDaemonSendsDoNotLockOutTheAccelerator(t *testing.T) {
	pair := newWorkerPair(t, peerTestInstance)
	peer := spawnTestPeer(t, pair.childRoot, peerTestChildID)
	setPeerCheckpointBarrier(t, peer)
	endpoint, err := SubagentEndpointOpen(pair.parentRoot)
	subagentsMust(t, err)
	presence, connection := connectedPresence(pair.parentRoot)
	defer connection.Close()
	endpoint.presence = presence

	for index := 1; index <= 20; index++ {
		requestID := fmt.Sprintf("queued-%d", index)
		served, client := subagentsStartCall(t, endpoint, peerSendRequest(requestID, peerTestChildID, "queued while parked"))
		attempt := peer.nextAttempt(t)
		expected := []string{}
		if index > 1 {
			expected = []string{fmt.Sprintf("subagent-message-queued-%d", index-1)}
		}
		if !slices.Equal(attempt.afterEventKeys, expected) {
			t.Fatalf("send %d: %v", index, attempt.afterEventKeys)
		}
		_, err := endpoint.Complete(peerQueuedResult(requestID))
		subagentsMust(t, err)
		reply := subagentsReadReply(t, client, nil)
		subagentsJoin(t, served)
		if subagentsRefusalPayload(t, reply)["status"] != "queued" {
			t.Fatalf("%v", reply)
		}
	}
	peerQueueState(endpoint, func(state *queueState) {
		if len(state.unconfirmedSendOrder[peerTestChildID]) != 20 || len(state.peerAcceptedRequests) != 0 {
			t.Fatalf("%+v", state)
		}
	})

	peer.withRelay(func(relay *DurableRelay) {
		if _, _, err := relay.CancelCheckpointBarrierOnDisconnect("barrier-command-1"); err != nil {
			t.Fatal(err)
		}
	})
	// The daemon's catch-up reaches the 20th event; by FIFO the target holds
	// everything before it.
	deliverEventToTarget(t, endpoint, peer, "queued-20", "queued while parked")

	served, client := subagentsStartCall(t, endpoint, peerSendRequest("after-outage", peerTestChildID, "now live"))
	attempt := peer.nextAttempt(t)
	if !slices.Equal(attempt.afterEventKeys, []string{"subagent-message-queued-20"}) {
		t.Fatalf("%v", attempt.afterEventKeys)
	}
	reply := subagentsReadReply(t, client, nil)
	subagentsJoin(t, served)
	if payload := subagentsRefusalPayload(t, reply); payload["status"] != "accepted" {
		t.Fatalf("%v", payload)
	}
	peerQueueState(endpoint, func(state *queueState) {
		if len(state.unconfirmedSendOrder) != 0 {
			t.Fatalf("the whole 20-entry prefix is pruned: %v", state.unconfirmedSendOrder)
		}
	})
}

// Two concurrent calls for one request ID must not submit twice or withdraw
// while the first submission is still in flight.
func TestConcurrentIdenticalSendSubmitsOnceAndNeverWithdraws(t *testing.T) {
	pair := newWorkerPair(t, peerTestInstance)
	step, release := delayedPeerStep()
	peer := spawnTestPeer(t, pair.childRoot, peerTestChildID, step)
	endpoint, err := SubagentEndpointOpen(pair.parentRoot)
	subagentsMust(t, err)
	// The daemon is already unavailable, so the old code's withdrawal check
	// is live for the second caller while the first is blocked.
	endpoint.presence = unavailablePresence(pair.parentRoot)
	request := peerSendRequest("same-request", peerTestChildID, "keep going")

	firstServed, firstClient := subagentsStartCall(t, endpoint, request)
	if attempt := peer.nextAttempt(t); attempt.eventKey != "subagent-message-same-request" {
		t.Fatal(attempt.eventKey)
	}

	secondServed, secondClient := subagentsStartCall(t, endpoint, request)
	time.Sleep(100 * time.Millisecond)
	peerQueueState(endpoint, func(state *queueState) {
		if !peerHas(state.peerSendInFlight, "same-request") {
			t.Fatal("the first caller still owns the submission")
		}
		if _, queued := state.requests["same-request"]; !queued {
			t.Fatal("the waiting caller must never withdraw the request")
		}
		if peerHas(state.answeredWithoutAck, "same-request") {
			t.Fatal("nothing is answered yet")
		}
	})
	// No second submit while the first is in flight.
	peer.noAttempt(t)

	release()
	first := subagentsReadReply(t, firstClient, nil)
	subagentsJoin(t, firstServed)
	second := subagentsReadReply(t, secondClient, nil)
	subagentsJoin(t, secondServed)

	if subagentsRefusalPayload(t, first)["status"] != "accepted" || subagentsRefusalPayload(t, second)["status"] != "accepted" {
		t.Fatalf("%v %v", first, second)
	}
	peerQueueState(endpoint, func(state *queueState) {
		if !peerHas(state.peerAcceptedRequests, "same-request") || !peerHas(state.answeredWithoutAck, "same-request") ||
			peerHas(state.peerSendInFlight, "same-request") {
			t.Fatalf("%+v", state)
		}
	})
	peer.noAttempt(t)
}

// A caller retrying an already-accelerated request gets the same synthetic
// answer without a second submit or ordering entry.
func TestRetriedAcceleratedSendReturnsTheSameAnswerWithoutResending(t *testing.T) {
	pair := newWorkerPair(t, peerTestInstance)
	peer := spawnTestPeer(t, pair.childRoot, peerTestChildID)
	endpoint, err := SubagentEndpointOpen(pair.parentRoot)
	subagentsMust(t, err)
	request := peerSendRequest("request-7", peerTestChildID, "keep going")

	first := peerCall(t, endpoint, request)
	if payload := subagentsRefusalPayload(t, first); payload["status"] != "accepted" {
		t.Fatalf("%v", payload)
	}
	if attempt := peer.nextAttempt(t); attempt.eventKey != "subagent-message-request-7" {
		t.Fatal(attempt.eventKey)
	}

	retried := peerCall(t, endpoint, request)
	if payload := subagentsRefusalPayload(t, retried); payload["status"] != "accepted" {
		t.Fatalf("%v", retried)
	}
	peer.noAttempt(t)
	peerQueueState(endpoint, func(state *queueState) {
		if len(state.requests) != 1 || len(state.unconfirmedSendOrder) != 0 || !peerHas(state.peerAcceptedRequests, "request-7") {
			t.Fatalf("%+v", state)
		}
	})
}

// A retry of an outcome-unknown send must not claim acceptance unless a
// target actually confirms the idempotent resubmit.
func TestRetriedOutcomeUnknownSendClaimsAcceptanceOnlyWhenTargetConfirms(t *testing.T) {
	// The target vanished after a post-write accept, so no retry can confirm
	// it while it stays unreachable.
	t.Run("vanished", func(t *testing.T) {
		pair := newWorkerPair(t, peerTestInstance)
		peer := spawnTestPeerOnce(t, pair.childRoot, peerTestChildID, peerStepAcceptThenDrop{})
		endpoint, err := SubagentEndpointOpen(pair.parentRoot)
		subagentsMust(t, err)
		endpoint.presence = unavailablePresence(pair.parentRoot)
		request := peerSendRequest("unknown-retry", peerTestChildID, "keep going")

		first := peerCall(t, endpoint, request)
		if payload := subagentsRefusalPayload(t, first); payload["status"] != "daemon_unavailable_outcome_unknown" {
			t.Fatalf("%v", payload)
		}
		if attempt := peer.nextAttempt(t); !strings.HasSuffix(attempt.eventKey, "unknown-retry") {
			t.Fatal(attempt.eventKey)
		}
		peerQueueState(endpoint, func(state *queueState) {
			if len(state.peerAcceptedRequests) != 0 {
				t.Fatal("no target accepted it")
			}
		})

		retried := peerCall(t, endpoint, request)
		if payload := subagentsRefusalPayload(t, retried); payload["status"] != "daemon_unavailable_outcome_unknown" {
			t.Fatalf("a retry of an unknown outcome must not claim acceptance: %v", payload)
		}
		peer.noAttempt(t)
		peerQueueState(endpoint, func(state *queueState) {
			if _, queued := state.requests["unknown-retry"]; len(state.peerAcceptedRequests) != 0 ||
				!peerHas(state.answeredWithoutAck, "unknown-retry") || !queued {
				t.Fatalf("%+v", state)
			}
		})
	})

	// The target recovers and its Layer-1 dedup confirms the same command
	// ID, so the retry may report acceptance.
	t.Run("recovered", func(t *testing.T) {
		pair := newWorkerPair(t, peerTestInstance)
		peer := spawnTestPeer(t, pair.childRoot, peerTestChildID,
			peerStepAcceptThenDrop{}, peerStepDropConnection{}, peerStepRelay{})
		endpoint, err := SubagentEndpointOpen(pair.parentRoot)
		subagentsMust(t, err)
		endpoint.presence = unavailablePresence(pair.parentRoot)
		request := peerSendRequest("recovered-retry", peerTestChildID, "keep going")

		first := peerCall(t, endpoint, request)
		if payload := subagentsRefusalPayload(t, first); payload["status"] != "daemon_unavailable_outcome_unknown" {
			t.Fatalf("%v", payload)
		}
		peerQueueState(endpoint, func(state *queueState) {
			if peerHas(state.peerAcceptedRequests, "recovered-retry") {
				t.Fatal("not yet confirmed")
			}
		})
		if first, second := peer.nextAttempt(t), peer.nextAttempt(t); first.commandID != second.commandID {
			t.Fatal("the resubmit reuses the command id")
		}

		retried := peerCall(t, endpoint, request)
		if payload := subagentsRefusalPayload(t, retried); payload["status"] != "accepted" {
			t.Fatalf("%v", payload)
		}
		if attempt := peer.nextAttempt(t); attempt.eventKey != "subagent-message-recovered-retry" {
			t.Fatal(attempt.eventKey)
		}
		peerQueueState(endpoint, func(state *queueState) {
			if !peerHas(state.peerAcceptedRequests, "recovered-retry") || !peerHas(state.answeredWithoutAck, "recovered-retry") {
				t.Fatalf("%+v", state)
			}
		})
		if keys := peer.undelivered(); !reflect.DeepEqual(keys, []string{"subagent-message-recovered-retry"}) {
			t.Fatalf("the idempotent retry confirms the accepted event exactly once: %v", keys)
		}
	})
}

// A daemon poll that reconnects while the resubmit is in flight makes the
// unknown-outcome decision resume waiting instead of arming a stale outage
// notice.
func TestReconnectedDaemonPreventsAStaleUnknownOutcome(t *testing.T) {
	pair := newWorkerPair(t, peerTestInstance)
	endpoint, err := SubagentEndpointOpen(pair.parentRoot)
	subagentsMust(t, err)
	clock := newPausedClock()
	presence := openDaemonPresenceOn(pair.parentRoot, 45*time.Second, clock)
	endpoint.presence = presence
	_, err = endpoint.enqueue(subagentsTestRequest("still-running"))
	subagentsMust(t, err)
	clock.advance(45 * time.Second)
	if !presence.isQueueUnavailableNow() {
		t.Fatal("the queue is unavailable after the grace")
	}
	// The resubmit took long enough for the daemon to reconnect and start
	// polling again.
	connection := presence.connect()
	defer connection.Close()
	presence.queueDrained(connection.ConnectionID())
	if presence.isQueueUnavailableNow() {
		t.Fatal("the reconnected queue is available")
	}

	reply, done, err := endpoint.answerPeerSendUnavailable("still-running", "send_message", presence)
	subagentsMust(t, err)
	if done {
		t.Fatalf("a fresh poll must resume the ordinary wait: %+v", reply)
	}
	peerQueueState(endpoint, func(state *queueState) {
		if _, queued := state.requests["still-running"]; peerHas(state.answeredWithoutAck, "still-running") || !queued {
			t.Fatalf("%+v", state)
		}
	})
	if _, err := os.Stat(filepath.Join(pair.parentRoot, DaemonReturnNoticeFile)); err == nil {
		t.Fatal("no stale outage notice may be armed")
	}
}

// The daemon's claim and the peer-send slot are one serialized decision:
// while a peer submission owns an ID the claim is a retryable refusal, and
// after it settles the claim returns the committed mailbox route
// atomically.
func TestClaimIsRefusedDuringAPeerSendAndReturnsTheRouteAfter(t *testing.T) {
	pair := newWorkerPair(t, peerTestInstance)
	endpoint, err := SubagentEndpointOpen(pair.parentRoot)
	subagentsMust(t, err)
	_, err = endpoint.enqueue(peerSendRequest("claimed-during-send", peerTestChildID, "keep going"))
	subagentsMust(t, err)
	send, ok := endpoint.localPeer.prepareSendMessage(peerTestChildID, "claimed-during-send", "keep going", 7)
	if !ok {
		t.Fatal("the child resolves")
	}
	reclaim, err := endpoint.reclaimPeerSend("claimed-during-send", &send)
	subagentsMust(t, err)
	if reclaim.claim != peerSendClaimAcquired || reclaim.guard == nil {
		t.Fatalf("expected the peer slot: %+v", reclaim)
	}
	guard := reclaim.guard
	subagentsMust(t, endpoint.commitPeerMailboxRoute("claimed-during-send", send.eventKey))

	_, err = endpoint.claimRequests([]string{"claimed-during-send"})
	var inFlight *claimRequestsPeerSendInFlight
	if !errors.As(err, &inFlight) || !slices.Equal(inFlight.ids, []string{"claimed-during-send"}) {
		t.Fatalf("%v", err)
	}
	peerQueueState(endpoint, func(state *queueState) {
		if peerHas(state.claimedRequests, "claimed-during-send") {
			t.Fatal("a refused claim must not mutate the queue")
		}
	})
	body := claimSubagentRequestsBody(endpoint, []string{"claimed-during-send"}, core.RelayProtocolVersion)
	refusal, ok := body.(core.RelayResponseBodyError)
	if !ok {
		t.Fatalf("expected a retryable refusal: %#v", body)
	}
	if refusal.Error.Code != core.RelayErrorCodeInvalidState || !refusal.Error.Retryable {
		t.Fatalf("the dispatcher must retry the claim: %#v", refusal)
	}
	guard.release()

	claims, err := endpoint.claimRequests([]string{"claimed-during-send"})
	subagentsMust(t, err)
	if !slices.Equal(claims.claimed, []string{"claimed-during-send"}) ||
		!slices.Equal(claims.peerAcceptedRequestIDs, []string{"claimed-during-send"}) {
		t.Fatalf("the committed route travels with the claim: %+v", claims)
	}
	if claims.peerEventKeys["claimed-during-send"] != send.eventKey {
		t.Fatalf("peer event keys = %v, want %s", claims.peerEventKeys, send.eventKey)
	}
	queueFile := filepath.Join(pair.parentRoot, subagentQueue)
	readStored := func() queueState {
		var stored queueState
		data, err := os.ReadFile(queueFile)
		subagentsMust(t, err)
		subagentsMust(t, json.Unmarshal(data, &stored))
		return stored
	}
	if readStored().peerMailboxEventKeys["claimed-during-send"] != send.eventKey {
		t.Fatal("the event key was not persisted")
	}
	body = claimSubagentRequestsBody(endpoint, []string{"claimed-during-send"}, core.RelayProtocolVersion)
	old := claimSubagentRequestsBody(endpoint, []string{"claimed-during-send"}, core.RelayPeerDeliveryEvidenceProtocol-1)
	encode := func(value any) string {
		encoded, err := json.Marshal(value)
		subagentsMust(t, err)
		return string(encoded)
	}
	if strings.Contains(encode(old), "peer_may_have_delivered_request_ids") ||
		strings.Contains(encode(old), "peer_event_keys") {
		t.Fatalf("an older protocol receives the delivery evidence: %s", encode(old))
	}
	if !strings.Contains(encode(body), "peer_may_have_delivered_request_ids") ||
		!strings.Contains(encode(body), send.eventKey) {
		t.Fatalf("the delivery evidence is missing: %s", encode(body))
	}
	subagentsMust(t, endpoint.clearPeerDeliveryUnconfirmed("claimed-during-send"))
	refused, err := endpoint.claimRequests([]string{"claimed-during-send"})
	subagentsMust(t, err)
	if !slices.Equal(refused.peerAcceptedRequestIDs, []string{"claimed-during-send"}) ||
		len(refused.peerMayHaveDeliveredRequestIDs) != 0 {
		t.Fatalf("%+v", refused)
	}
	t.Cleanup(func() {
		_, err := endpoint.Complete(core.SubagentToolResult{
			RequestID: "claimed-during-send", CompletedAtMs: 1, IsError: false, Message: "done",
		})
		subagentsMust(t, err)
		if _, kept := readStored().peerMailboxEventKeys["claimed-during-send"]; kept {
			t.Fatal("completion keeps the event key")
		}
	})
	ok2, isOk := body.(core.RelayResponseBodyOk)
	payload, isClaimed := ok2.Payload.(core.RelayResponsePayloadSubagentRequestsClaimed)
	if !isOk || !isClaimed {
		t.Fatalf("expected an atomic claim reply: %#v", body)
	}
	if !slices.Equal(payload.Claimed, []string{"claimed-during-send"}) ||
		!slices.Equal(payload.PeerAcceptedRequestIDs, []string{"claimed-during-send"}) {
		t.Fatalf("%+v", payload)
	}
}

// Once the daemon claimed a request, a retry never takes the peer slot or
// submits over the peer socket.
func TestDaemonClaimedRequestIsNotSubmittedOverThePeerSocket(t *testing.T) {
	pair := newWorkerPair(t, peerTestInstance)
	peer := spawnTestPeer(t, pair.childRoot, peerTestChildID)
	endpoint, err := SubagentEndpointOpen(pair.parentRoot)
	subagentsMust(t, err)
	endpoint.presence = unavailablePresence(pair.parentRoot)
	request := peerSendRequest("daemon-first", peerTestChildID, "keep going")
	_, err = endpoint.enqueue(request)
	subagentsMust(t, err)
	claims, err := endpoint.claimRequests([]string{"daemon-first"})
	subagentsMust(t, err)
	if !slices.Equal(claims.claimed, []string{"daemon-first"}) {
		t.Fatalf("%+v", claims)
	}

	reply := peerCall(t, endpoint, request)
	if payload := subagentsRefusalPayload(t, reply); payload["status"] != "daemon_unavailable_outcome_unknown" {
		t.Fatalf("%v", payload)
	}
	peer.noAttempt(t)
	peerQueueState(endpoint, func(state *queueState) {
		if _, queued := state.requests["daemon-first"]; peerHas(state.peerSendInFlight, "daemon-first") || !queued {
			t.Fatalf("%+v", state)
		}
		for _, order := range state.unconfirmedSendOrder {
			if slices.ContainsFunc(order, func(send [2]string) bool { return send[0] == "daemon-first" }) {
				t.Fatal("a daemon-claimed request never joins the peer ordering")
			}
		}
	})
}

// A sender crash after the target accepted the submit leaves the durable
// route and uncertainty behind. After restart the daemon sees the mailbox
// route, and an outage retry is outcome-unknown instead of a withdrawal.
func TestACrashedSenderKeepsTheMailboxRouteAndNeverWithdraws(t *testing.T) {
	pair := newWorkerPair(t, peerTestInstance)
	peer := spawnTestPeerOnce(t, pair.childRoot, peerTestChildID, peerStepAcceptThenDrop{})
	endpoint, err := SubagentEndpointOpen(pair.parentRoot)
	subagentsMust(t, err)
	_, err = endpoint.enqueue(peerSendRequest("crash-route", peerTestChildID, "keep going"))
	subagentsMust(t, err)
	send, ok := endpoint.localPeer.prepareSendMessage(peerTestChildID, "crash-route", "keep going", 7)
	if !ok {
		t.Fatal("the child resolves")
	}
	outcome, err := submitPeerMailboxWithCommit(t.Context(), &send.target, &send.event, nil,
		func() error { return endpoint.commitPeerMailboxRoute("crash-route", send.eventKey) })
	subagentsMust(t, err)
	if outcome != (peerSubmitLostAck{}) {
		t.Fatalf("%#v", outcome)
	}
	peer.shutdown()

	endpoint, err = SubagentEndpointOpen(pair.parentRoot)
	subagentsMust(t, err)
	peerQueueState(endpoint, func(state *queueState) {
		if len(state.peerAcceptedRequests) != 0 || len(state.peerSendInFlight) != 0 ||
			!peerHas(state.peerMailboxRoutedRequests, "crash-route") || !peerHas(state.peerDeliveryUnconfirmed, "crash-route") {
			t.Fatalf("%+v", state)
		}
	})
	feed := defaultSubagentFeed()
	page, err := feed.Poll(endpoint, nil)
	subagentsMust(t, err)
	if !slices.Equal(page.PeerAcceptedRequestIDs, []string{"crash-route"}) {
		t.Fatalf("the committed mailbox route survives the crash: %v", page.PeerAcceptedRequestIDs)
	}

	endpoint.presence = unavailablePresence(pair.parentRoot)
	reply := peerCall(t, endpoint, peerSendRequest("crash-route", peerTestChildID, "keep going"))
	if payload := subagentsRefusalPayload(t, reply); payload["status"] != "daemon_unavailable_outcome_unknown" {
		t.Fatalf("an unconfirmed delivery is never withdrawn: %v", reply)
	}
	peerQueueState(endpoint, func(state *queueState) {
		if _, queued := state.requests["crash-route"]; !queued || !peerHas(state.peerMailboxRoutedRequests, "crash-route") {
			t.Fatalf("%+v", state)
		}
	})

	claims, err := endpoint.claimRequests([]string{"crash-route"})
	subagentsMust(t, err)
	if !slices.Equal(claims.claimed, []string{"crash-route"}) || !slices.Equal(claims.peerAcceptedRequestIDs, []string{"crash-route"}) {
		t.Fatalf("%+v", claims)
	}
}

// A waiter that finds the peer slot in flight must yield rather than spin
// while the daemon is unavailable (Rust runs it on a single-threaded
// runtime).
func TestWaitingForTheDaemonYieldsWhileAPeerSendIsInFlight(t *testing.T) {
	pair := newWorkerPair(t, peerTestInstance)
	endpoint, err := SubagentEndpointOpen(pair.parentRoot)
	subagentsMust(t, err)
	endpoint.presence = openDaemonPresenceWithGrace(pair.parentRoot, 0)
	_, err = endpoint.enqueue(peerSendRequest("peer-busy", peerTestChildID, "keep going"))
	subagentsMust(t, err)
	send, ok := endpoint.localPeer.prepareSendMessage(peerTestChildID, "peer-busy", "keep going", 7)
	if !ok {
		t.Fatal("the child resolves")
	}
	subagentsMust(t, endpoint.commitPeerMailboxRoute("peer-busy", send.eventKey))
	reclaim, err := endpoint.reclaimPeerSend("peer-busy", &send)
	subagentsMust(t, err)
	if reclaim.claim != peerSendClaimAcquired {
		t.Fatalf("expected the peer slot: %+v", reclaim)
	}
	guard := reclaim.guard
	var yielded atomic.Bool
	go func() {
		time.Sleep(50 * time.Millisecond)
		yielded.Store(true)
	}()
	go func() {
		time.Sleep(200 * time.Millisecond)
		guard.release()
	}()
	deadline := time.Now().Add(2 * time.Second)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	reply, err := endpoint.waitForDaemonResult(ctx, "peer-busy", "send_message", deadline)
	if err != nil {
		t.Fatalf("the waiter must not starve the runtime: %v", err)
	}
	if !yielded.Load() {
		t.Fatal("another task must run while the peer slot is in flight")
	}
	if reply.result == nil || !reply.result.IsError {
		t.Fatalf("an unconfirmed delivery must not be withdrawn: %+v", reply)
	}
}

// Cross-instance roots, short prefixes, reviewers, oracles, and
// older-protocol siblings all fall through to the daemon. With the daemon
// already unavailable they fail fast and cleanly.
func TestNonColocatedTargetsFallThroughAndFailFast(t *testing.T) {
	// A short prefix never resolves locally: the daemon must apply its
	// global ambiguity check.
	t.Run("short prefix", func(t *testing.T) {
		pair := newWorkerPair(t, peerTestInstance)
		endpoint, err := SubagentEndpointOpen(pair.parentRoot)
		subagentsMust(t, err)
		endpoint.presence = unavailablePresence(pair.parentRoot)
		reply := peerCall(t, endpoint, peerSendRequest("short", peerTestChildID[:16], "keep going"))
		if payload := subagentsRefusalPayload(t, reply); payload["status"] != "daemon_unavailable" {
			t.Fatalf("%v", payload)
		}
		peerQueueState(endpoint, func(state *queueState) {
			if len(state.requests) != 0 {
				t.Fatalf("%v", state.requests)
			}
		})
	})

	// A sibling created by another Mjolnir instance shares the host but not
	// this queue's ordering scope.
	t.Run("cross instance", func(t *testing.T) {
		pair := newWorkerPair(t, peerTestInstance)
		parent := peerTestParentID
		worker := core.SubagentKindWorker
		writeWorkerIdentity(t, pair.childRoot, peerTestChildID, &parent, &worker, false, "another-instance")
		endpoint, err := SubagentEndpointOpen(pair.parentRoot)
		subagentsMust(t, err)
		endpoint.presence = unavailablePresence(pair.parentRoot)
		reply := peerCall(t, endpoint, peerSendRequest("cross", peerTestChildID, "keep going"))
		if payload := subagentsRefusalPayload(t, reply); payload["status"] != "daemon_unavailable" {
			t.Fatalf("%v", payload)
		}
		peerQueueState(endpoint, func(state *queueState) {
			if len(state.requests) != 0 {
				t.Fatalf("%v", state.requests)
			}
		})
	})

	// Reviewer children and this session's own oracle are never a peer
	// mailbox target.
	for _, sibling := range []struct {
		id     string
		kind   core.SubagentKind
		oracle bool
	}{
		{peerTestReviewer, core.SubagentKindReviewer, false},
		{"cccccccccccccccccccccccccccccccc", core.SubagentKindOracle, true},
	} {
		t.Run(string(sibling.kind), func(t *testing.T) {
			pair := newWorkerPair(t, peerTestInstance)
			parent := peerTestParentID
			kind := sibling.kind
			writeWorkerIdentity(t, filepath.Join(pair.temporary, sibling.id), sibling.id, &parent, &kind, sibling.oracle, peerTestInstance)
			endpoint, err := SubagentEndpointOpen(pair.parentRoot)
			subagentsMust(t, err)
			endpoint.presence = unavailablePresence(pair.parentRoot)
			reply := peerCall(t, endpoint, peerSendRequest("special", sibling.id, "keep going"))
			if payload := subagentsRefusalPayload(t, reply); payload["status"] != "daemon_unavailable" {
				t.Fatalf("%v", payload)
			}
		})
	}

	// A sibling on an older relay protocol refuses the hello before any
	// submit frame, which is a safe fallback.
	t.Run("older protocol", func(t *testing.T) {
		pair := newWorkerPair(t, peerTestInstance)
		peer := spawnTestPeer(t, pair.childRoot, peerTestChildID, peerStepIncompatibleProtocol{})
		endpoint, err := SubagentEndpointOpen(pair.parentRoot)
		subagentsMust(t, err)
		endpoint.presence = unavailablePresence(pair.parentRoot)
		reply := peerCall(t, endpoint, peerSendRequest("old", peerTestChildID, "keep going"))
		if reply["accepted"] != false {
			t.Fatalf("%v", reply)
		}
		if payload := subagentsRefusalPayload(t, reply); payload["status"] != "daemon_unavailable" {
			t.Fatalf("%v", payload)
		}
		peer.noAttempt(t)
	})
}

// Daemon catch-up: the claim and completion retire the accelerated caller's
// receipt, and the target's Layer-1 dedup means no second turn starts.
func TestDaemonCatchUpCompletesAnAcceleratedSendWithoutAReceiptLeak(t *testing.T) {
	pair := newWorkerPair(t, peerTestInstance)
	peer := spawnTestPeer(t, pair.childRoot, peerTestChildID)
	endpoint, err := SubagentEndpointOpen(pair.parentRoot)
	subagentsMust(t, err)

	reply := peerCall(t, endpoint, peerSendRequest("request-8", peerTestChildID, "keep going"))
	if payload := subagentsRefusalPayload(t, reply); payload["status"] != "accepted" {
		t.Fatalf("%v", payload)
	}
	if attempt := peer.nextAttempt(t); attempt.eventKey != "subagent-message-request-8" {
		t.Fatal(attempt.eventKey)
	}

	claims, err := endpoint.claimRequests([]string{"request-8"})
	subagentsMust(t, err)
	if !slices.Equal(claims.claimed, []string{"request-8"}) {
		t.Fatalf("%+v", claims)
	}
	_, err = endpoint.Complete(subagentsTestDone("request-8"))
	subagentsMust(t, err)
	peerQueueState(endpoint, func(state *queueState) {
		if !peerHas(state.callerAcknowledged, "request-8") {
			t.Fatal("a completion of an answered-without-ack request supplies the receipt")
		}
		if peerHas(state.answeredWithoutAck, "request-8") || len(state.claimedRequests) != 0 || len(state.requests) != 0 {
			t.Fatalf("%+v", state)
		}
	})
	subagentsMust(t, endpoint.acknowledgeReplies([]string{"request-8"}))
	if _, err := os.Stat(endpoint.resultPath("request-8")); err == nil {
		t.Fatal("the receipt retires once the daemon acknowledges its page")
	}

	// The daemon's catch-up delivery submits the same deterministic command
	// id; the target dedups it instead of waking twice.
	deliverEventToTarget(t, endpoint, peer, "request-8", "keep going")
	if keys := peer.undelivered(); !reflect.DeepEqual(keys, []string{"subagent-message-request-8"}) {
		t.Fatalf("%v", keys)
	}
}

// Reusing a request ID that already names another queued operation stays
// bound to the original queued target/action and never delivers to a
// different sibling.
func TestRepeatedRequestIDStaysBoundToOriginalQueuedTarget(t *testing.T) {
	const childBID = "11111111111111111111111111111111"
	pair := newWorkerPair(t, peerTestInstance)
	childBRoot := filepath.Join(filepath.Dir(pair.parentRoot), childBID)
	parent := peerTestParentID
	worker := core.SubagentKindWorker
	writeWorkerIdentity(t, childBRoot, childBID, &parent, &worker, false, peerTestInstance)

	peerA := spawnTestPeer(t, pair.childRoot, peerTestChildID)
	peerB := spawnTestPeer(t, childBRoot, childBID)
	endpoint, err := SubagentEndpointOpen(pair.parentRoot)
	subagentsMust(t, err)

	// Case 1: an already-queued send to child A, retried with the same
	// request ID pointing at child B, must deliver only to child A.
	_, err = endpoint.enqueue(peerSendRequest("shared-id", peerTestChildID, "for child A"))
	subagentsMust(t, err)
	reply := peerCall(t, endpoint, peerSendRequest("shared-id", childBID, "for child B"))
	payload := subagentsRefusalPayload(t, reply)
	if payload["status"] != "accepted" || payload["child_session_id"] != peerTestChildID {
		t.Fatalf("%v", payload)
	}
	if keys := peerA.undelivered(); !reflect.DeepEqual(keys, []string{"subagent-message-shared-id"}) {
		t.Fatalf("%v", keys)
	}
	if keys := peerB.undelivered(); len(keys) != 0 {
		t.Fatalf("child B must never receive an event for a request ID bound to child A: %v", keys)
	}

	// Case 2: an already-queued non-send operation (ListAgents), retried
	// with a send targeting child B, must stay bound to the original
	// daemon-only operation and never contact child B.
	_, err = endpoint.enqueue(core.SubagentToolRequest{RequestID: "list-id", CreatedAtMs: 7, Action: core.SubagentToolActionListAgents{}})
	subagentsMust(t, err)
	served, client := subagentsStartCall(t, endpoint, peerSendRequest("list-id", childBID, "must not deliver"))
	_, err = endpoint.Complete(subagentsTestDone("list-id"))
	subagentsMust(t, err)
	listReply := subagentsReadReply(t, client, nil)
	subagentsJoin(t, served)
	if subagentsGet(listReply, "result", "message") != "done" {
		t.Fatalf("%v", listReply)
	}
	if keys := peerB.undelivered(); len(keys) != 0 {
		t.Fatalf("child B must never receive an event for a request ID bound to ListAgents: %v", keys)
	}
}

// When one caller withdraws a request during an outage, a concurrent waiter
// that had seen the peer slot busy must observe the withdrawal instead of
// reclaiming and delivering the withdrawn send.
func TestWithdrawnSendIsNeverReclaimedByAConcurrentWaiter(t *testing.T) {
	pair := newWorkerPair(t, peerTestInstance)
	endpoint, err := SubagentEndpointOpen(pair.parentRoot)
	subagentsMust(t, err)
	endpoint.presence = unavailablePresence(pair.parentRoot)

	request := peerSendRequest("withdrawn-race", peerTestChildID, "do not deliver after withdraw")
	prepared := endpoint.preparePeerSend(&request)
	if prepared == nil {
		t.Fatal("the child resolves")
	}
	// Simulate caller 1 having enqueued and acquired the peer slot, while
	// caller 2 queues behind it in runPeerSend (Busy).
	accepted, cached, _, plan1, err := endpoint.enqueueMarkedAtOriginWith(t.Context(), nil, request, nil, prepared)
	subagentsMust(t, err)
	if !accepted || cached != nil || plan1 == nil || plan1.guard == nil {
		t.Fatalf("caller 1 owns the slot: %v %v %+v", accepted, cached, plan1)
	}
	guard1 := plan1.guard

	served2, client2 := subagentsStartCall(t, endpoint, request)
	// Let caller 2 reach waitForPeerSendRelease before caller 1 withdraws the
	// request (Rust yields ten times).
	time.Sleep(100 * time.Millisecond)

	// Caller 1 fell back before writing, released its guard, and withdrew
	// the request during the outage. Rust's single-threaded test runs the
	// release and the withdrawal with no await between them, so caller 2
	// cannot reclaim in between; the Go test gives the release's wake-up
	// only after the withdrawal, by clearing the slot first and releasing
	// (which then only notifies) afterwards.
	endpoint.state.mu.Lock()
	delete(endpoint.state.state.peerSendInFlight, "withdrawn-race")
	endpoint.state.mu.Unlock()
	withdrawn, err := endpoint.answerUnavailable("withdrawn-race", "send_message", endpoint.presence, false)
	subagentsMust(t, err)
	if reply, ok := withdrawn.(unavailableReplyAnswered); !ok || reply.answer.accepted {
		t.Fatalf("%#v", withdrawn)
	}
	guard1.release()

	// Even if the peer comes online immediately after withdrawal, caller 2
	// must see Withdrawn and never deliver the message.
	peer := spawnTestPeer(t, pair.childRoot, peerTestChildID)
	reply2 := subagentsReadReply(t, client2, nil)
	subagentsJoin(t, served2)
	if reply2["accepted"] != false {
		t.Fatalf("%v", reply2)
	}
	if payload := subagentsRefusalPayload(t, reply2); payload["status"] != "daemon_unavailable" {
		t.Fatalf("%v", reply2)
	}
	if keys := peer.undelivered(); len(keys) != 0 {
		t.Fatalf("a withdrawn send must never be delivered after a caller was told it was safe to retry: %v", keys)
	}
}

// The synthetic reply's note and delivery mode mirror the daemon's
// post-#1717 result for a turn-boundary mailbox delivery.
func TestAcceleratedReplyMatchesTheDaemonDeliveryBoundaryShape(t *testing.T) {
	pair := newWorkerPair(t, peerTestInstance)
	peer := spawnTestPeer(t, pair.childRoot, peerTestChildID)
	peer.withRelay(func(relay *DurableRelay) { relay.SetMailboxDeliveryMode(core.MailboxDeliveryModeTurnBoundary) })
	endpoint, err := SubagentEndpointOpen(pair.parentRoot)
	subagentsMust(t, err)

	reply := peerCall(t, endpoint, peerSendRequest("request-9", peerTestChildID, "keep going"))
	payload := subagentsRefusalPayload(t, reply)
	if payload["status"] != "accepted" || payload["mailbox_delivery"] != "turn_boundary" {
		t.Fatalf("%v", payload)
	}
	if payload["note"] != "If the recipient is working, delivery is deferred until its current turn ends." {
		t.Fatalf("%v", payload)
	}
}

func TestRefusedRetryPreservesPriorLostAckEvidence(t *testing.T) {
	pair := newWorkerPair(t, peerTestInstance)
	peer := spawnTestPeer(t, pair.childRoot, peerTestChildID, peerStepAcceptThenDrop{}, peerStepRefuse{})
	endpoint, err := SubagentEndpointOpen(pair.parentRoot)
	subagentsMust(t, err)
	request := peerSendRequest("lost-then-refused", peerTestChildID, "keep going")
	_, err = endpoint.enqueue(request)
	subagentsMust(t, err)
	send, ok := endpoint.localPeer.prepareSendMessage(peerTestChildID, "lost-then-refused", "keep going", 7)
	if !ok {
		t.Fatal("the child resolves")
	}
	first, err := submitPeerMailboxWithCommit(t.Context(), &send.target, &send.event, nil,
		func() error { return endpoint.commitPeerMailboxRoute("lost-then-refused", send.eventKey) })
	subagentsMust(t, err)
	if first != (peerSubmitLostAck{}) {
		t.Fatalf("%#v", first)
	}
	served, client := subagentsStartCall(t, endpoint, request)
	peer.nextAttempt(t)
	peer.nextAttempt(t)
	var claim claimedSubagentRequests
	deadline := time.Now().Add(10 * time.Second)
	for {
		claim, err = endpoint.claimRequests([]string{"lost-then-refused"})
		var inFlight *claimRequestsPeerSendInFlight
		if err == nil {
			break
		}
		if !errors.As(err, &inFlight) {
			t.Fatalf("unexpected claim error: %v", err)
		}
		if time.Now().After(deadline) {
			t.Fatal("the claim stayed refused")
		}
		time.Sleep(time.Millisecond)
	}
	if !slices.Equal(claim.peerMayHaveDeliveredRequestIDs, []string{"lost-then-refused"}) {
		t.Fatalf("%+v", claim)
	}
	peerQueueState(endpoint, func(state *queueState) {
		if !peerHas(state.peerDeliveryUnconfirmed, "lost-then-refused") {
			t.Fatal("the refusal cleared the earlier lost acknowledgement")
		}
	})
	_, err = endpoint.Complete(subagentsTestDone("lost-then-refused"))
	subagentsMust(t, err)
	subagentsReadReply(t, client, nil)
	subagentsJoin(t, served)
	peer.shutdown()
}

func TestFirstPeerRefusalClearsUnconfirmedDelivery(t *testing.T) {
	pair := newWorkerPair(t, peerTestInstance)
	peer := spawnTestPeer(t, pair.childRoot, peerTestChildID, peerStepRefuse{})
	endpoint, err := SubagentEndpointOpen(pair.parentRoot)
	subagentsMust(t, err)
	served, client := subagentsStartCall(t, endpoint, peerSendRequest("first-refusal", peerTestChildID, "hello"))
	peer.nextAttempt(t)
	var claim claimedSubagentRequests
	deadline := time.Now().Add(10 * time.Second)
	for {
		claim, err = endpoint.claimRequests([]string{"first-refusal"})
		var inFlight *claimRequestsPeerSendInFlight
		if err == nil {
			break
		}
		if !errors.As(err, &inFlight) {
			t.Fatalf("unexpected claim error: %v", err)
		}
		if time.Now().After(deadline) {
			t.Fatal("the claim stayed refused")
		}
		time.Sleep(time.Millisecond)
	}
	if !slices.Equal(claim.peerAcceptedRequestIDs, []string{"first-refusal"}) ||
		len(claim.peerMayHaveDeliveredRequestIDs) != 0 {
		t.Fatalf("%+v", claim)
	}
	_, err = endpoint.Complete(subagentsTestDone("first-refusal"))
	subagentsMust(t, err)
	subagentsReadReply(t, client, nil)
	subagentsJoin(t, served)
	peer.shutdown()
}

// A disconnect ends the caller's peer attempt. The daemon must be able to
// claim the request, using the original event key if a submit may have landed.
func TestSubagentDisconnectDuringPeerSend(t *testing.T) {
	for _, phase := range []string{"hello", "submit"} {
		t.Run(phase, func(t *testing.T) {
			pair := newWorkerPair(t, peerTestInstance)
			endpoint, err := SubagentEndpointOpen(pair.parentRoot)
			subagentsMust(t, err)
			endpoint.presence = unavailablePresence(pair.parentRoot)
			request := peerSendRequest("disconnect", peerTestChildID, "keep going")
			var peer *testPeer
			var listener *testLocalListener
			if phase == "submit" {
				step, release := delayedPeerStep()
				peer = spawnTestPeer(t, pair.childRoot, peerTestChildID, step)
				defer release()
			} else {
				listener = testListenLocal(t, filepath.Join(pair.childRoot, peerControlSocket))
				defer listener.Close()
				subagentsMust(t, listener.listener.SetDeadline(time.Now().Add(ioTimeout)))
			}
			served, client := subagentsStartCall(t, endpoint, request)
			var key string
			if phase == "submit" {
				key = peer.nextAttempt(t).eventKey
			} else {
				conn, err := listener.Accept()
				subagentsMust(t, err)
				defer conn.Close()
				subagentsMust(t, conn.SetReadDeadline(time.Now().Add(ioTimeout)))
				var hello core.RelayRequestEnvelope
				subagentsMust(t, json.NewDecoder(conn).Decode(&hello))
			}
			subagentsMust(t, client.Close())
			select {
			case err := <-served:
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("disconnect returned %v", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("still waiting on the peer after disconnect")
			}
			ids := []string{request.RequestID}
			claims, err := endpoint.claimRequests(ids)
			subagentsMust(t, err)
			if !slices.Equal(claims.claimed, ids) || claims.peerEventKeys[request.RequestID] != key ||
				(len(claims.peerMayHaveDeliveredRequestIDs) != 0) != (phase == "submit") {
				t.Fatalf("wrong route after disconnect during %s: %+v", phase, claims)
			}
		})
	}
}
