//go:build unix || windows

package worker

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// subagentsContentFetch is a request that writes to the caller's target but
// changes no child: the case MutatesChildState does not describe.
func subagentsContentFetch(id string) core.SubagentToolRequest {
	return core.SubagentToolRequest{RequestID: id, CreatedAtMs: 1, Action: core.SubagentToolActionFetch{SessionID: "child", Path: "notes.md"}}
}

// assertNothingOutstanding fails unless the queue holds no request, no fact
// about one, no reply body, and no completion that still counts against the
// admission bound.
func assertNothingOutstanding(t *testing.T, endpoint *SubagentEndpoint) {
	t.Helper()
	endpoint.state.mu.Lock()
	defer endpoint.state.mu.Unlock()
	state := &endpoint.state.state
	if len(state.requests) != 0 {
		t.Fatalf("outstanding requests = %v", state.requests)
	}
	for name, count := range map[string]int{
		"claimed":              len(state.claimedRequests),
		"answered without ack": len(state.answeredWithoutAck),
		"peer accepted":        len(state.peerAcceptedRequests),
		"mailbox routed":       len(state.peerMailboxRoutedRequests),
		"mailbox event keys":   len(state.peerMailboxEventKeys),
		"unconfirmed":          len(state.peerDeliveryUnconfirmed),
		"send order":           len(state.unconfirmedSendOrder),
		"pending reviews":      len(state.pendingLocalReviewRequests),
	} {
		if count != 0 {
			t.Fatalf("%d %s entries outlived their requests", count, name)
		}
	}
	for id := range state.completions {
		_, caller := state.callerAcknowledged[id]
		_, daemon := state.daemonAcknowledged[id]
		if !caller || !daemon {
			t.Fatalf("%s holds an admission slot: caller acknowledged %v, daemon acknowledged %v", id, caller, daemon)
		}
	}
	bodies, err := os.ReadDir(filepath.Join(filepath.Dir(endpoint.path), "subagent-replies"))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if len(bodies) != 0 {
		t.Fatalf("%d reply bodies are left", len(bodies))
	}
}

// A claimed call without side effects gets the retryable answer when the
// daemon stops collecting, leaves nothing behind even across a worker
// restart, and whatever the daemon still does with it later changes nothing.
func TestAClaimedReadIsWithdrawnAndItsLateCompletionIsDropped(t *testing.T) {
	for tool, action := range map[string]core.SubagentToolAction{
		"list_agents": core.SubagentToolActionListAgents{},
		"fetch":       core.SubagentToolActionFetch{SessionID: "child", Path: ".", Ls: true},
		"read_remote": core.SubagentToolActionReadRemote{SessionID: "child", Path: "notes.md"},
	} {
		t.Run(tool, func(t *testing.T) {
			directory := t.TempDir()
			endpoint, err := SubagentEndpointOpen(directory)
			subagentsMust(t, err)
			clock := newPausedClock()
			presence := openDaemonPresenceOn(directory, 45*time.Second, clock)
			endpoint.presence = presence
			daemon := presence.connect()
			presence.queueDrained(daemon.ConnectionID())
			feed := defaultSubagentFeed()

			request := core.SubagentToolRequest{RequestID: "read", CreatedAtMs: 1, Action: action}
			served, client := subagentsStartCall(t, endpoint, request)
			subagentsWaitQueued(endpoint, "read")
			page, err := feed.Poll(endpoint, nil)
			subagentsMust(t, err)
			claims, err := endpoint.claimRequests([]string{"read"})
			subagentsMust(t, err)
			if !slices.Equal(claims.claimed, []string{"read"}) {
				t.Fatalf("%+v", claims)
			}
			clock.advance(45 * time.Second)
			reply := subagentsReadReply(t, client, clock)
			subagentsJoin(t, served)
			payload := subagentsRefusalPayload(t, reply)
			if reply["accepted"] != false || reply["acknowledgment_required"] != false ||
				payload["status"] != "daemon_unavailable" || payload["accepted"] != false || payload["claimed"] != nil {
				t.Fatalf("%v", reply)
			}
			notice := readDaemonReturnNotice(t, filepath.Join(directory, DaemonReturnNoticeFile))
			if !slices.Equal(notice.BlockedTools, []string{tool}) || len(notice.UnknownOutcomeTools) != 0 {
				t.Fatalf("%+v", notice)
			}
			assertNothingOutstanding(t, endpoint)
			reopened, err := SubagentEndpointOpen(directory)
			subagentsMust(t, err)
			assertNothingOutstanding(t, reopened)

			// The daemon was only stalled: it finishes, and claims again.
			delivered, err := endpoint.Complete(subagentsTestDone("read"))
			subagentsMust(t, err)
			claims, err = endpoint.claimRequests([]string{"read"})
			subagentsMust(t, err)
			if delivered || len(claims.claimed) != 0 {
				t.Fatalf("delivered %v, claims %+v", delivered, claims)
			}
			page, err = feed.Poll(endpoint, &page.Sequence)
			subagentsMust(t, err)
			if len(page.Changes) != 1 || page.Changes[0] != (core.SubagentQueueChangeRetired{RequestIDValue: "read"}) {
				t.Fatalf("%+v", page.Changes)
			}
			endpoint.state.mu.Lock()
			completions := len(endpoint.state.state.completions)
			endpoint.state.mu.Unlock()
			if completions != 0 {
				t.Fatal("a late completion was stored")
			}
			assertNothingOutstanding(t, endpoint)
		})
	}
}

// A caller that goes away without acknowledging the reply leaves its request
// outstanding under the same ID, and the slot is free as soon as the daemon
// has completed the request and acknowledged the completion.
func TestACallerThatGoesAwayHoldsNoAdmissionSlot(t *testing.T) {
	const id = "abandoned"
	mutation := core.SubagentToolRequest{RequestID: id, CreatedAtMs: 1,
		Action: core.SubagentToolActionSendInput{ChildSessionID: "child", Message: "continue"}}
	complete := func(t *testing.T, endpoint *SubagentEndpoint) {
		t.Helper()
		_, err := endpoint.Complete(subagentsTestDone(id))
		subagentsMust(t, err)
	}
	for name, leave := range map[string]func(t *testing.T, endpoint *SubagentEndpoint) *SubagentEndpoint{
		"worker restarts while the request is queued": func(t *testing.T, endpoint *SubagentEndpoint) *SubagentEndpoint {
			_, err := endpoint.enqueue(subagentsContentFetch(id))
			subagentsMust(t, err)
			reopened, err := SubagentEndpointOpen(filepath.Dir(endpoint.path))
			subagentsMust(t, err)
			return reopened
		},
		"worker restarts after the request completed": func(t *testing.T, endpoint *SubagentEndpoint) *SubagentEndpoint {
			_, err := endpoint.enqueue(subagentsContentFetch(id))
			subagentsMust(t, err)
			complete(t, endpoint)
			reopened, err := SubagentEndpointOpen(filepath.Dir(endpoint.path))
			subagentsMust(t, err)
			return reopened
		},
		"input is answered as queued": func(t *testing.T, endpoint *SubagentEndpoint) *SubagentEndpoint {
			served, client := subagentsStartCall(t, endpoint, mutation)
			if reply := subagentsReadReply(t, client, nil); reply["acknowledgment_required"] != false {
				t.Fatalf("%v", reply)
			}
			subagentsJoin(t, served)
			return endpoint
		},
		"caller dies during the call": func(t *testing.T, endpoint *SubagentEndpoint) *SubagentEndpoint {
			served, client := subagentsStartCall(t, endpoint, subagentsContentFetch(id))
			subagentsWaitQueued(endpoint, id)
			subagentsMust(t, client.Close())
			complete(t, endpoint)
			// Whether the write to the closed socket fails is up to the
			// platform.
			select {
			case err := <-served:
				t.Logf("the call ended: %v", err)
			case <-time.After(ioTimeout):
				t.Fatal("the call never ended")
			}
			return endpoint
		},
		"caller dies between the reply and its acknowledgement": func(t *testing.T, endpoint *SubagentEndpoint) *SubagentEndpoint {
			served, client := subagentsStartCall(t, endpoint, subagentsContentFetch(id))
			subagentsWaitQueued(endpoint, id)
			complete(t, endpoint)
			if reply := subagentsReadReply(t, client, nil); reply["acknowledgment_required"] != true {
				t.Fatalf("%v", reply)
			}
			subagentsJoin(t, served)
			return endpoint
		},
		"call is cancelled": func(t *testing.T, endpoint *SubagentEndpoint) *SubagentEndpoint {
			ctx, cancel := context.WithCancel(t.Context())
			ended := make(chan error, 1)
			go func() {
				_, err := subagentsExecuteRequest(ctx, subagentsContentFetch(id), endpoint)
				ended <- err
			}()
			subagentsWaitQueued(endpoint, id)
			cancel()
			if err := <-ended; err == nil {
				t.Fatal("a cancelled call was answered")
			}
			return endpoint
		},
	} {
		t.Run(name, func(t *testing.T) {
			endpoint, err := SubagentEndpointOpen(t.TempDir())
			subagentsMust(t, err)
			endpoint = leave(t, endpoint)

			// The ID stays bound to the first request, whatever repeats it.
			repeat := subagentsTestRequest(id)
			queued, _ := endpoint.snapshot()
			cached, err := endpoint.enqueue(repeat)
			subagentsMust(t, err)
			if after, _ := endpoint.snapshot(); len(after) != len(queued) || (cached == nil) != (len(queued) == 1) {
				t.Fatalf("queued %v, then %v with reply %v", queued, after, cached)
			}
			if len(queued) == 1 {
				if queued[0].Action == repeat.Action {
					t.Fatal("the original action was replaced")
				}
				complete(t, endpoint)
			}
			cached, err = endpoint.enqueue(repeat)
			subagentsMust(t, err)
			if cached == nil || *cached != subagentsTestDone(id) {
				t.Fatalf("the late result was lost: %v", cached)
			}

			subagentsMust(t, endpoint.acknowledgeReplies([]string{id}, false))
			assertNothingOutstanding(t, endpoint)
			cached, err = endpoint.enqueue(repeat)
			subagentsMust(t, err)
			if cached == nil || !strings.Contains(cached.Message, "already completed") {
				t.Fatalf("a retired request was admitted again: %v", cached)
			}
		})
	}
}

// Callers, the outage that withdraws their calls, and the daemon's claims,
// completions and page acknowledgements all race. Whoever wins, every call
// ends with one consistent answer and nothing left in the queue.
func TestOutageAndCompletionRacesLeaveNothingOutstanding(t *testing.T) {
	directory := t.TempDir()
	endpoint, err := SubagentEndpointOpen(directory)
	subagentsMust(t, err)
	clock := newPausedClock()
	presence := openDaemonPresenceOn(directory, 45*time.Second, clock)
	endpoint.presence = presence
	feed := defaultSubagentFeed()
	var acknowledged *uint64

	outcomes := map[string]int{}
	for round := range 40 {
		connection := presence.connect()
		presence.queueDrained(connection.ConnectionID())
		type call struct {
			request  core.SubagentToolRequest
			claimed  bool
			reply    socketReply
			err      error
			finished chan struct{}
		}
		calls := make([]*call, 8)
		ids := make([]string, len(calls))
		for index := range calls {
			ids[index] = fmt.Sprintf("call-%d-%d", round, index)
			request := subagentsTestRequest(ids[index])
			if index%2 == 1 {
				request = subagentsContentFetch(ids[index])
			}
			calls[index] = &call{request: request, claimed: index < 6, finished: make(chan struct{})}
			go func(call *call) {
				defer close(call.finished)
				call.reply, call.err = subagentsExecuteRequest(t.Context(), call.request, endpoint)
				if call.err == nil && call.reply.AcknowledgmentRequired {
					call.err = endpoint.acknowledgeReplies([]string{call.request.RequestID}, true)
				}
			}(calls[index])
		}
		for _, id := range ids {
			subagentsWaitQueued(endpoint, id)
		}
		claims, err := endpoint.claimRequests(ids[:6])
		subagentsMust(t, err)
		if !slices.Equal(claims.claimed, ids[:6]) {
			t.Fatalf("%+v", claims)
		}

		var racing sync.WaitGroup
		failures := make(chan error, len(calls))
		racing.Go(func() {
			clock.advance(45 * time.Second)
			clock.settle()
		})
		for index, id := range ids[:6] {
			racing.Go(func() {
				time.Sleep(time.Duration((round+index)%8) * 500 * time.Microsecond)
				if _, err := endpoint.Complete(subagentsTestDone(id)); err != nil {
					failures <- err
				}
			})
		}
		if round%3 == 0 {
			racing.Go(func() {
				time.Sleep(time.Duration(round%5) * time.Millisecond)
				presence.queuePollStarted(connection.ConnectionID())
			})
		}
		racing.Wait()
		close(failures)
		for err := range failures {
			t.Fatal(err)
		}
		// The daemon is back for whatever it was not told was withdrawn.
		if round%3 == 0 {
			for _, id := range ids[6:] {
				claims, err := endpoint.claimRequests([]string{id})
				subagentsMust(t, err)
				if len(claims.claimed) != 0 {
					calls[slices.Index(ids, id)].claimed = true
					_, err = endpoint.Complete(subagentsTestDone(id))
					subagentsMust(t, err)
				}
			}
		}
		for _, call := range calls {
			select {
			case <-call.finished:
			case <-time.After(ioTimeout):
				t.Fatalf("%s was never answered", call.request.RequestID)
			}
			subagentsMust(t, call.err)
		}
		for {
			page, err := feed.Poll(endpoint, acknowledged)
			subagentsMust(t, err)
			acknowledged = &page.Sequence
			if len(page.Changes) == 0 {
				break
			}
		}

		assertNothingOutstanding(t, endpoint)
		endpoint.state.mu.Lock()
		for _, call := range calls {
			id := call.request.RequestID
			_, completed := endpoint.state.state.completions[id]
			var outcome string
			switch {
			case !call.reply.Accepted:
				outcome = "withdrawn"
				if call.claimed && !call.request.Action.SideEffectFree() {
					t.Errorf("%s was claimed and may have taken effect, but was withdrawn", id)
				}
				if completed {
					t.Errorf("%s was withdrawn but its completion was stored", id)
				}
			case call.reply.AcknowledgmentRequired:
				outcome = "completed"
			default:
				outcome = "outcome unknown"
				if call.request.Action.SideEffectFree() {
					t.Errorf("%s has no outcome to be unknown", id)
				}
				if !completed {
					t.Errorf("%s was answered as unknown but its completion was lost", id)
				}
			}
			outcomes[outcome]++
		}
		endpoint.state.mu.Unlock()
		if t.Failed() {
			t.FailNow()
		}
		connection.Close()
	}
	t.Logf("outcomes: %v", outcomes)
}
