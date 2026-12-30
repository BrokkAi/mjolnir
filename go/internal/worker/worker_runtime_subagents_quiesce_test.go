// Port of the quiescence tests of mj-worker/src/worker_runtime/subagents.rs:
// the queue's reply acknowledgements and persist under a quiescing relay, and
// a direct peer send's admission.

//go:build unix || windows

package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestQuiescenceDirectPeerSendSpoilsCutAndHoldsAdmission(t *testing.T) {
	pair := newWorkerPair(t, peerTestInstance)
	step, release := delayedPeerStep()
	peer := spawnTestPeer(t, pair.childRoot, peerTestChildID, step)
	durable, err := openRelay(t, pair.parentRoot, peerTestParentID, "test")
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

func TestQuiescencePreservesInProcessUtilityReplyAfterDaemonCompletion(t *testing.T) {
	root := t.TempDir()
	durable, err := openRelay(t, root, "018f9dd2-a3b4-7c8d-9000-123456789abc", "test")
	subagentsMust(t, err)
	relay := NewRelayCell(durable)
	t.Cleanup(relay.Close)
	endpoint, err := SubagentEndpointOpen(root)
	subagentsMust(t, err)
	endpoint.relay = relay
	changed := endpoint.generations().Changed()
	caller := endpoint.clone()
	type outcome struct {
		result *core.SubagentToolResult
		err    error
	}
	pending := make(chan outcome, 1)
	go func() {
		result, err := caller.execute(context.Background(), core.SubagentToolActionSubscribeGithub{Target: subscribeTarget("#42")})
		pending <- outcome{result, err}
	}()
	select {
	case <-changed:
	case <-time.After(5 * time.Second):
		t.Fatal("the request never reached the queue")
	}
	requests, _ := endpoint.snapshot()
	if len(requests) != 1 {
		t.Fatalf("requests = %v", requests)
	}
	id := requests[0].RequestID
	if _, err := endpoint.claimRequests([]string{id}); err != nil {
		t.Fatal(err)
	}
	// The caller must see the completion only after the gate has closed. In
	// Rust the caller is a task that is not polled until the test awaits; a
	// goroutine runs at once. So the daemon's completion and receipt
	// are stored, and the gate closed, in one hold of the queue lock that the
	// caller needs to read the result; the caller is woken after.
	endpoint.state.mu.Lock()
	err = endpoint.storeResult(&endpoint.state.state, core.SubagentToolResult{RequestID: id, CompletedAtMs: 1, IsError: false, Message: "{}"})
	if err == nil {
		// The daemon's receipt, as acknowledgeReplies records it.
		next := endpoint.state.state.clone()
		next.daemonAcknowledged[id] = struct{}{}
		if err = endpoint.persist(&next); err == nil {
			endpoint.state.state = next
		}
	}
	relay.mutationGate.mu.Lock()
	relay.mutationGate.quiesced = true
	relay.mutationGate.mu.Unlock()
	endpoint.state.mu.Unlock()
	subagentsMust(t, err)
	endpoint.completed.SendReplace(struct{}{})
	select {
	case done := <-pending:
		if done.err != nil || done.result.Message != "{}" {
			t.Fatalf("result = %+v, %v", done.result, done.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the in-process reply was lost")
	}
	func() {
		endpoint.state.mu.Lock()
		defer endpoint.state.mu.Unlock()
		state := &endpoint.state.state
		if _, acknowledged := state.daemonAcknowledged[id]; !acknowledged {
			t.Fatal("the daemon acknowledgement was lost")
		}
		if _, err := os.Stat(endpoint.resultPath(id)); err != nil {
			t.Fatalf("the result body was removed: %v", err)
		}
		before, err := os.ReadFile(endpoint.path)
		subagentsMust(t, err)
		var saved queueState
		subagentsMust(t, json.Unmarshal(before, &saved))
		if _, acknowledged := saved.callerAcknowledged[id]; acknowledged {
			t.Fatal("the caller's receipt was written after the gate closed")
		}
		changed := state.clone()
		changed.callerAcknowledged[id] = struct{}{}
		if err := endpoint.persist(&changed); err == nil {
			t.Fatal("a quiesced gate let the queue change")
		}
		after, err := os.ReadFile(endpoint.path)
		subagentsMust(t, err)
		if !bytes.Equal(before, after) {
			t.Fatal("a refused write changed the queue file")
		}
	}()
}

func TestQuiescenceLocalFinishHoldsAdmissionThroughPeerAndReceipt(t *testing.T) {
	pair := newWorkerPair(t, peerTestInstance)
	endpoint, relay := localReportChildEndpoint(t, pair)
	step, release := delayedPeerStep()
	parent := spawnTestPeer(t, pair.parentRoot, peerTestParentID, step)
	cut := RelayWriteValue(relay, func(guard *DurableRelay) core.RelayCursor { return readyCheckpoint(guard, "barrier-1") })
	endpoint.spawnLocalFinish(localReportReportable())
	attempt := parent.nextAttempt(t)
	_, receiver := newRuntimeEventChannel(1)
	eventGate := receiver.gate
	mutationGate := relay.mutationGate
	request := core.RelayRequestRequestQuiesce{
		Operation: "operation", Checkout: pair.childRoot, ChildSessions: []string{},
		BarrierCommandID: "barrier-1", Expected: cut,
	}
	waiting := RelayWriteValue(relay, func(guard *DurableRelay) quiesceAttempt {
		return tryAcceptQuiesce(guard, eventGate, mutationGate, request)
	})
	if !waiting.drainMore {
		t.Fatalf("a local finish in flight must be waited for: %#v", waiting)
	}
	writerStarted, writerRelease := make(chan struct{}), make(chan struct{})
	relay.WriteDetached(func(*DurableRelay) {
		close(writerStarted)
		<-writerRelease
	})
	<-writerStarted
	release()
	deadline := time.Now().Add(5 * time.Second)
	for !slices.Contains(parent.undelivered(), attempt.eventKey) {
		if time.Now().After(deadline) {
			t.Fatal("the parent never accepted the finish")
		}
		time.Sleep(time.Millisecond)
	}
	inFlight := func() int {
		mutationGate.mu.Lock()
		defer mutationGate.mu.Unlock()
		return mutationGate.inFlight
	}
	if inFlight() == 0 {
		t.Fatal("receipt is still waiting for the relay writer")
	}
	close(writerRelease)
	localReportWaitForReceipt(t, endpoint, 7)
	deadline = time.Now().Add(5 * time.Second)
	for inFlight() != 0 {
		if time.Now().After(deadline) {
			t.Fatal("the receipt never released its admission")
		}
		time.Sleep(time.Millisecond)
	}
	decision := RelayWriteValue(relay, func(guard *DurableRelay) quiesceAttempt {
		return tryAcceptQuiesce(guard, eventGate, mutationGate, request)
	})
	if decision.drainMore || decision.accepted != nil {
		t.Fatalf("the settled finish must let the quiescence answer: %#v", decision)
	}
	mutationGate.mu.Lock()
	mutationGate.quiesced = true
	mutationGate.mu.Unlock()
	relay.Write(func(guard *DurableRelay) {
		operation := "operation"
		guard.setQuiescedOperation(&operation)
	})
	endpoint.spawnLocalFinish(localReportReportable())
	parent.noAttempt(t)
	parent.shutdown()
}

// The server closes its socket on context cancellation. Waiting for that
// close, rather than the client's, orders cancellation before admission.
type disconnectServerConn struct {
	net.Conn
	closed chan struct{}
	once   sync.Once
}

func (c *disconnectServerConn) Close() error {
	c.once.Do(func() { close(c.closed) })
	return c.Conn.Close()
}

func TestSubagentDisconnectBeforeAdmission(t *testing.T) {
	for _, request := range []core.SubagentToolRequest{
		peerSendRequest("send_message", peerTestChildID, "hello"),
		{RequestID: "close", Action: core.SubagentToolActionCloseAgent{ChildSessionID: peerTestChildID}},
	} {
		t.Run(request.RequestID, func(t *testing.T) {
			root := t.TempDir()
			endpoint, err := SubagentEndpointOpen(root)
			subagentsMust(t, err)
			relay := NewRelayCell(rtMust(openRelay(t, root, peerTestParentID, "test")))
			defer relay.Close()
			endpoint.relay = relay

			block := make(chan struct{})
			started := make(chan struct{})
			relay.WriteDetached(func(*DurableRelay) { close(started); <-block })
			<-started
			release := sync.OnceFunc(func() { close(block) })
			q := relay.writer.queue
			waiting := func() bool { q.mu.Lock(); defer q.mu.Unlock(); return len(q.items) > 0 }
			defer release()
			client, server := subagentsSocketPair(t)
			conn := &disconnectServerConn{Conn: server, closed: make(chan struct{})}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			served := make(chan error, 1)
			go func() { served <- subagentsServeOne(ctx, conn, endpoint) }()
			subagentsMust(t, json.NewEncoder(client).Encode(request))
			timeout := time.After(10 * time.Second)
			for !waiting() {
				select {
				case err := <-served:
					t.Fatalf("returned before admission wait: %v", err)
				case <-timeout:
					t.Fatal("never reached admission wait")
				default:
					runtime.Gosched()
				}
			}
			subagentsMust(t, client.Close())
			select {
			case <-conn.closed:
			case <-timeout:
				t.Error("server did not observe disconnect while blocked")
			}
			release()
			select {
			case err := <-served:
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("disconnected request returned %v", err)
				}
			case <-timeout:
				t.Fatal("disconnected request did not finish")
			}
			if endpoint.requestKnown(request.RequestID) {
				t.Fatal("admitted a disconnected caller")
			}
		})
	}
}

func TestSubagentLaneRefusalPreservesCheckpoint(t *testing.T) {
	root := t.TempDir()
	endpoint, err := SubagentEndpointOpen(root)
	subagentsMust(t, err)
	relay := NewRelayCell(rtMust(openRelay(t, root, peerTestParentID, "test")))
	defer relay.Close()
	endpoint.relay = relay
	lane := endpoint.admission.control
	for range cap(lane) {
		lane <- struct{}{}
	}
	cut := RelayWriteValue(relay, func(guard *DurableRelay) core.RelayCursor {
		return readyCheckpoint(guard, "barrier-1")
	})
	reply, err := subagentsExecuteRequest(t.Context(), core.SubagentToolRequest{
		RequestID: "list", CreatedAtMs: core.EpochMillis(), Action: core.SubagentToolActionListAgents{},
	}, endpoint)
	subagentsMust(t, err)
	if reply.Accepted || !reply.ControlLaneFull {
		t.Fatalf("expected full control lane refusal, got %+v", reply)
	}
	relay.Write(func(guard *DurableRelay) {
		if !guard.hasLiveCheckpointCut() || !guard.atCheckpointCut("barrier-1", &cut) {
			t.Error("refused request spoiled the ready checkpoint")
		}
	})
	gate := relay.mutationGate
	gate.mu.Lock()
	defer gate.mu.Unlock()
	if gate.inFlight != 0 {
		t.Errorf("%d mutations still in flight", gate.inFlight)
	}
}

func TestSubagentRefusalWhileWaitingForWriterPreservesCheckpoint(t *testing.T) {
	for _, reason := range []string{"deadline", "cancel"} {
		t.Run(reason, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				root := t.TempDir()
				endpoint, err := SubagentEndpointOpen(root)
				subagentsMust(t, err)
				relay := newTestRelayCell(t, rtMust(openRelay(t, root, peerTestParentID, "test")))
				endpoint.relay = relay
				cut := RelayWriteValue(relay, func(guard *DurableRelay) core.RelayCursor {
					return readyCheckpoint(guard, "barrier-1")
				})
				block := make(chan struct{})
				relay.WriteDetached(func(*DurableRelay) { <-block })
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				ms := time.Now().Add(time.Minute).UnixMilli()
				request := core.SubagentToolRequest{
					RequestID: "retry", CreatedAtMs: core.EpochMillis(), ReplyDeadlineMs: &ms,
					Action: core.SubagentToolActionListAgents{},
				}
				done := make(chan struct{})
				var reply socketReply
				var callErr error
				go func() {
					defer close(done)
					reply, callErr = subagentsExecuteRequest(ctx, request, endpoint)
				}()
				synctest.Wait()
				if len(endpoint.admission.control) != 1 {
					t.Error("retry did not hold a control slot while waiting for the writer")
				}
				if reason == "deadline" {
					time.Sleep(time.Minute)
				} else {
					cancel()
				}
				close(block)
				<-done
				if reason == "deadline" {
					subagentsMust(t, callErr)
					if reply.Accepted || reply.ControlLaneFull || reply.Result == nil || !reply.Result.IsError {
						t.Fatalf("expired retry: %+v", reply)
					}
				} else if !errors.Is(callErr, context.Canceled) {
					t.Fatalf("canceled retry returned %v", callErr)
				}
				if endpoint.requestKnown(request.RequestID) {
					t.Fatal("enqueued a refused retry")
				}
				relay.Write(func(guard *DurableRelay) {
					if !guard.hasLiveCheckpointCut() || !guard.atCheckpointCut("barrier-1", &cut) {
						t.Error("refused retry spoiled the ready checkpoint")
					}
				})
			})
		})
	}
}

func TestSubagentDisconnectAfterEnqueue(t *testing.T) {
	for _, request := range []core.SubagentToolRequest{
		{RequestID: "control", Action: core.SubagentToolActionListAgents{}},
		subagentsSpawnRequest("spawn"),
	} {
		t.Run(request.RequestID, func(t *testing.T) {
			root := t.TempDir()
			endpoint, err := SubagentEndpointOpen(root)
			subagentsMust(t, err)
			lane := endpoint.admission.control
			if request.RequestID == "spawn" {
				lane = endpoint.admission.long
			}
			// Leave exactly one slot for two successive callers.
			for range cap(lane) - 1 {
				lane <- struct{}{}
			}
			for _, id := range []string{"first", "next"} {
				request.RequestID = id
				request.CreatedAtMs = core.EpochMillis()
				changed := endpoint.generations().Changed()
				client, server := subagentsSocketPair(t)
				served := make(chan error, 1)
				go func() { served <- subagentsServeOne(t.Context(), server, endpoint) }()
				subagentsMust(t, json.NewEncoder(client).Encode(request))
				select {
				case <-changed:
				case err := <-served:
					t.Fatalf("%s returned before enqueue: %v", id, err)
				case <-time.After(5 * time.Second):
					t.Fatalf("%s never enqueued", id)
				}
				subagentsMust(t, client.Close())
				select {
				case err := <-served:
					if !errors.Is(err, context.Canceled) {
						t.Fatalf("disconnect returned %v", err)
					}
				case <-time.After(5 * time.Second):
					t.Fatalf("%s still waiting for daemon after disconnect (%d/%d slots occupied)", id, len(lane), cap(lane))
				}
				endpoint.state.mu.Lock()
				_, left := endpoint.state.state.answeredWithoutAck[id]
				endpoint.state.mu.Unlock()
				if !left {
					t.Fatalf("missing caller departure for %s", id)
				}
			}
			reopened, err := SubagentEndpointOpen(root)
			subagentsMust(t, err)
			ids := []string{"first", "next"}
			pickup, err := reopened.claimRequests(ids)
			subagentsMust(t, err)
			if !slices.Equal(pickup.claimed, ids) {
				t.Fatalf("daemon claimed %v", pickup.claimed)
			}
		})
	}
}

func TestSubagentHandbackSurvivesDisconnectAfterEnqueue(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		endpoint, err := SubagentEndpointOpen(t.TempDir())
		subagentsMust(t, err)
		client, server := net.Pipe()
		served := make(chan error, 1)
		go func() { served <- subagentsServeOne(t.Context(), server, endpoint) }()
		request := core.SubagentToolRequest{
			RequestID: "report", CreatedAtMs: core.EpochMillis(),
			Action: core.SubagentToolActionHandback{Message: "finished"},
		}
		subagentsMust(t, json.NewEncoder(client).Encode(request))
		synctest.Wait()
		claimed, err := endpoint.claimRequests([]string{request.RequestID})
		subagentsMust(t, err)
		if len(claimed.claimed) != 1 {
			t.Fatal("handback never enqueued")
		}
		subagentsMust(t, client.Close())
		// Drain any cancellation triggered by EOF before the daemon answers.
		synctest.Wait()
		completion, err := endpoint.Complete(core.SubagentToolResult{
			RequestID: request.RequestID, CompletedAtMs: core.EpochMillis(), Message: "ok",
		})
		subagentsMust(t, err)
		if !completion.delivered {
			t.Fatal("worker abandoned handback after disconnect")
		}
		select {
		case err := <-served:
			if errors.Is(err, context.Canceled) {
				t.Fatal("disconnect canceled handback")
			}
		case <-time.After(5 * time.Second):
			t.Fatal("handback still waiting after completion")
		}
	})
}
