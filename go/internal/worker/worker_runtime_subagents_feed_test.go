// Port of the tests in mj-worker/src/worker_runtime/subagents/feed.rs.

//go:build unix || windows

package worker

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestQueueChangesAreByteBoundedAndCompletionDuringPagingIsNotLost(t *testing.T) {
	directory := t.TempDir()
	endpoint, err := SubagentEndpointOpen(directory)
	subagentsMust(t, err)
	for i := range 12 {
		_, err := endpoint.enqueue(core.SubagentToolRequest{
			RequestID:   fmt.Sprintf("request-%02d", i),
			CreatedAtMs: int64(i),
			Action:      core.SubagentToolActionSendMessage{ChildSessionID: "child", Message: strings.Repeat("λ", 450_000)},
		})
		subagentsMust(t, err)
	}
	// Preparation can expose no endpoint before opening a persisted queue.
	// Its initial generation must not be mistaken for an observed empty one.
	endpoint, err = SubagentEndpointOpen(directory)
	subagentsMust(t, err)
	feed := defaultSubagentFeed()
	preparing, err := feed.Poll(nil, nil)
	subagentsMust(t, err)
	first, err := feed.Poll(endpoint, &preparing.Sequence)
	subagentsMust(t, err)
	if !first.HasMore {
		t.Fatal("the first page must leave more")
	}
	again, err := feed.Poll(endpoint, nil)
	subagentsMust(t, err)
	if !feedPagesEqual(first, again) {
		t.Fatal("an unacknowledged page is sent again unchanged")
	}
	firstID := first.Changes[0].RequestID()
	_, err = endpoint.Complete(core.SubagentToolResult{
		RequestID:     firstID,
		CompletedAtMs: 20,
		IsError:       false,
		Message:       "completed while its request page was in flight",
	})
	subagentsMust(t, err)
	seen := map[string]core.SubagentQueueChange{}
	page := first
	for {
		encoded, err := workerRuntimeMarshalJSON(page)
		subagentsMust(t, err)
		if len(encoded) >= core.RelayReplayByteBudget {
			t.Fatalf("page of %d bytes", len(encoded))
		}
		for _, change := range page.Changes {
			seen[change.RequestID()] = change
		}
		more := page.HasMore
		sequence := page.Sequence
		page, err = feed.Poll(endpoint, &sequence)
		subagentsMust(t, err)
		if !more {
			break
		}
	}
	if len(seen) != 12 {
		t.Fatalf("seen %d changes", len(seen))
	}
	if _, ok := seen[firstID].(core.SubagentQueueChangeCompleted); !ok {
		t.Fatalf("%s = %#v", firstID, seen[firstID])
	}
	if len(page.Changes) != 0 {
		t.Fatalf("changes = %v", page.Changes)
	}
}

// feedPagesEqual is SubagentQueuePage equality.
func feedPagesEqual(a, b core.SubagentQueuePage) bool {
	left, err := workerRuntimeMarshalJSON(a)
	if err != nil {
		return false
	}
	right, err := workerRuntimeMarshalJSON(b)
	return err == nil && string(left) == string(right)
}

// Every page, including an unchanged one, carries the peer-accepted request
// IDs still queued for the daemon's catch-up.
func TestPeerAcceptedRequestsArePublishedWithQueuedRequests(t *testing.T) {
	directory := t.TempDir()
	endpoint, err := SubagentEndpointOpen(directory)
	subagentsMust(t, err)
	for _, id := range []string{"accepted", "plain"} {
		_, err := endpoint.enqueue(core.SubagentToolRequest{RequestID: id, CreatedAtMs: 1, Action: core.SubagentToolActionListAgents{}})
		subagentsMust(t, err)
	}
	endpoint.state.mu.Lock()
	endpoint.state.state.peerAcceptedRequests["accepted"] = struct{}{}
	endpoint.state.mu.Unlock()

	feed := defaultSubagentFeed()
	page, err := feed.Poll(endpoint, nil)
	subagentsMust(t, err)
	if !slices.Equal(page.PeerAcceptedRequestIDs, []string{"accepted"}) {
		t.Fatalf("%v", page.PeerAcceptedRequestIDs)
	}
	// A reconnecting daemon that last acknowledged this page still needs the
	// fact, so an unchanged generation resends it.
	unchanged, err := feed.Poll(endpoint, &page.Sequence)
	subagentsMust(t, err)
	if !slices.Equal(unchanged.PeerAcceptedRequestIDs, []string{"accepted"}) {
		t.Fatalf("%v", unchanged.PeerAcceptedRequestIDs)
	}

	_, err = endpoint.Complete(core.SubagentToolResult{RequestID: "accepted", CompletedAtMs: 2, IsError: false, Message: "done"})
	subagentsMust(t, err)
	completed, err := feed.Poll(endpoint, &unchanged.Sequence)
	subagentsMust(t, err)
	if len(completed.PeerAcceptedRequestIDs) != 0 {
		t.Fatalf("a completed request needs no catch-up route: %v", completed.PeerAcceptedRequestIDs)
	}
}

// A brand-new in-flight peer send is hidden from the daemon until its guard
// settles; the guard's generation bump republishes it together with the
// committed mailbox route.
func TestAnInFlightPeerSendIsHiddenThenPublishedOnRelease(t *testing.T) {
	directory := t.TempDir()
	endpoint, err := SubagentEndpointOpen(directory)
	subagentsMust(t, err)
	_, err = endpoint.enqueue(core.SubagentToolRequest{
		RequestID:   "peer-send",
		CreatedAtMs: 1,
		Action:      core.SubagentToolActionSendMessage{ChildSessionID: "child", Message: "keep going"},
	})
	subagentsMust(t, err)
	endpoint.state.mu.Lock()
	endpoint.state.state.peerSendInFlight["peer-send"] = struct{}{}
	endpoint.state.state.peerMailboxRoutedRequests["peer-send"] = struct{}{}
	endpoint.state.mu.Unlock()
	guard := endpoint.peerSendGuard("peer-send")
	feed := defaultSubagentFeed()
	hidden, err := feed.Poll(endpoint, nil)
	subagentsMust(t, err)
	for _, change := range hidden.Changes {
		if change.RequestID() == "peer-send" {
			t.Fatal("an unsettled peer submission must stay invisible")
		}
	}
	if len(hidden.PeerAcceptedRequestIDs) != 0 {
		t.Fatalf("%v", hidden.PeerAcceptedRequestIDs)
	}

	changed := endpoint.generations().Changed()
	guard.release()
	select {
	case <-changed:
	case <-time.After(time.Second):
		t.Fatal("the guard release wakes the generation watch")
	}
	published, err := feed.Poll(endpoint, &hidden.Sequence)
	subagentsMust(t, err)
	if !slices.ContainsFunc(published.Changes, func(change core.SubagentQueueChange) bool { return change.RequestID() == "peer-send" }) {
		t.Fatalf("%v", published.Changes)
	}
	if !slices.Equal(published.PeerAcceptedRequestIDs, []string{"peer-send"}) {
		t.Fatalf("the durable mailbox route is published with the request: %v", published.PeerAcceptedRequestIDs)
	}
}
