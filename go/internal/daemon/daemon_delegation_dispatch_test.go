// Port of the inline tests of mj-daemon/src/daemon/delegation/dispatch.rs.

package daemon

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// observe is `SubagentDispatch::observe`, which Rust compiles for tests only.
func (s *subagentDispatch) observe(parent string, requests []core.SubagentToolRequest) {
	s.ObserveWithPeer(parent, requests, map[string]struct{}{})
}

func dispatchInput(id, child string, createdAtMs int64) core.SubagentToolRequest {
	return core.SubagentToolRequest{
		OriginatingCommandID: nil,
		RequestID:            id,
		CreatedAtMs:          createdAtMs,
		Action:               core.SubagentToolActionSendInput{ChildSessionID: child, Message: id},
	}
}

func dispatchResult(id string) delegationResult {
	return delegationResult{
		result: core.SubagentToolResult{
			RequestID:     id,
			CompletedAtMs: 2,
			IsError:       false,
			Message:       "done",
		},
		persisted: true,
	}
}

func dispatchIDs(ready []readyJob) []string {
	ids := []string{}
	for _, item := range ready {
		ids = append(ids, item.V0.V1)
	}
	return ids
}

// lastJob is `ready.pop().unwrap().1`.
func lastJob(t *testing.T, ready []readyJob) job {
	t.Helper()
	if len(ready) == 0 {
		t.Fatal("called `Option::unwrap()` on a `None` value")
	}
	return ready[len(ready)-1].V1
}

func isExecute(value job) bool {
	_, ok := value.(jobExecute)
	return ok
}

func isDeliver(value job) bool {
	_, ok := value.(jobDeliver)
	return ok
}

func requireEqual(t *testing.T, got, want any) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %#v, want %#v", got, want)
	}
}

func TestOrdersChildMessagesWithoutBlockingOtherChildren(t *testing.T) {
	var queue subagentDispatch
	message := dispatchInput("message", "a", 3)
	message.Action = core.SubagentToolActionSendMessage{ChildSessionID: "a", Message: "note"}
	queue.observe("p", []core.SubagentToolRequest{
		dispatchInput("second", "a", 2),
		dispatchInput("first", "a", 1),
		dispatchInput("other", "b", 2),
		message,
	})
	now := time.Now().Add(1 * time.Second)
	requireEqual(t, dispatchIDs(queue.Ready(now)), []string{"first", "other"})
	if ready := queue.Ready(now); len(ready) != 0 {
		t.Fatalf("expected nothing ready, got %v", dispatchIDs(ready))
	}
	first := identity{"p", "first"}
	queue.Unaccepted(first)
	if ready := queue.Ready(time.Now()); len(ready) != 0 {
		t.Fatalf("expected nothing ready, got %v", dispatchIDs(ready))
	}
	requireEqual(t, dispatchIDs(queue.Ready(now.Add(2*time.Second))), []string{"first"})
	queue.Executed(first, dispatchResult("first"))
	requireEqual(t, dispatchIDs(queue.Ready(now)), []string{"first"})
	queue.Delivered(first, true, nil)
	requireEqual(t, dispatchIDs(queue.Ready(now)), []string{"second"})
	second := identity{"p", "second"}
	queue.Executed(second, dispatchResult("second"))
	requireEqual(t, dispatchIDs(queue.Ready(now)), []string{"second"})
	queue.Delivered(second, true, nil)
	requireEqual(t, dispatchIDs(queue.Ready(now)), []string{"message"})
}

// Hard-won: #1287: removing a worker request is not a delivery acknowledgement.
func TestALostDeliveryAcknowledgementRetriesTheResultWithoutReexecuting(t *testing.T) {
	var queue subagentDispatch
	request := dispatchInput("first", "a", 1)
	queue.observe("p", []core.SubagentToolRequest{request})
	id := identity{"p", "first"}
	if !isExecute(lastJob(t, queue.Ready(time.Now()))) {
		t.Fatal("expected an execution")
	}
	queue.Executed(id, dispatchResult("first"))
	if !isDeliver(lastJob(t, queue.Ready(time.Now()))) {
		t.Fatal("expected a delivery")
	}
	unreachable := "unreachable"
	queue.Delivered(id, false, &unreachable)
	queue.observe("p", nil)
	if ready := queue.Ready(time.Now()); len(ready) != 0 {
		t.Fatalf("expected nothing ready, got %v", dispatchIDs(ready))
	}
	if !isDeliver(lastJob(t, queue.Ready(time.Now().Add(2*time.Second)))) {
		t.Fatal("expected a delivery")
	}
	queue.Delivered(id, true, nil)
	// A snapshot captured before delivery must not resurrect executed work.
	queue.observe("p", []core.SubagentToolRequest{request})
	if ready := queue.Ready(time.Now()); len(ready) != 0 {
		t.Fatalf("expected nothing ready, got %v", dispatchIDs(ready))
	}
	queue.observe("p", nil)
	if len(queue.entries) != 0 {
		t.Fatalf("entries left: %v", queue.entries)
	}
}

func TestReplacementDaemonRebuildsPendingWorkFromTheWorkerQueue(t *testing.T) {
	request := dispatchInput("first", "a", 1)
	var old subagentDispatch
	old.observe("p", []core.SubagentToolRequest{request})
	if got := len(old.Ready(time.Now())); got != 1 {
		t.Fatalf("ready = %d, want 1", got)
	}
	var replacement subagentDispatch
	replacement.observe("p", []core.SubagentToolRequest{request})
	ready := replacement.Ready(time.Now())
	if len(ready) == 0 {
		t.Fatal("called `Option::unwrap()` on a `None` value")
	}
	requireEqual(t, ready[len(ready)-1].V0, identity{"p", "first"})
}

func TestActorReplacementPreservesAnExecutedResultUntilDelivery(t *testing.T) {
	var queue subagentDispatch
	request := dispatchInput("first", "a", 1)
	id := identity{"p", "first"}
	queue.observe("p", []core.SubagentToolRequest{request})
	if !isExecute(lastJob(t, queue.Ready(time.Now()))) {
		t.Fatal("expected an execution")
	}
	queue.Executed(id, dispatchResult("first"))
	queue.Retire("p")
	if ready := queue.Ready(time.Now()); len(ready) != 0 {
		t.Fatalf("expected nothing ready, got %v", dispatchIDs(ready))
	}
	queue.observe("p", []core.SubagentToolRequest{request})
	if !isDeliver(lastJob(t, queue.Ready(time.Now()))) {
		t.Fatal("expected a delivery")
	}
	queue.Delivered(id, true, nil)
	if ready := queue.Ready(time.Now()); len(ready) != 0 {
		t.Fatalf("expected nothing ready, got %v", dispatchIDs(ready))
	}
	queue.observe("p", nil)
	if len(queue.entries) != 0 {
		t.Fatalf("entries left: %v", queue.entries)
	}
}

func TestSaturatedExecutionKeepsControlAndResultDeliveryAvailable(t *testing.T) {
	var queue subagentDispatch
	requests := make([]core.SubagentToolRequest, 0, 102)
	for n := int64(0); n < 100; n++ {
		requests = append(requests, dispatchInput(fmt.Sprintf("input-%d", n), fmt.Sprintf("child-%d", n), n))
	}
	queue.observe("parent", requests)
	first := queue.Ready(time.Now())
	if len(first) != 32 {
		t.Fatalf("first = %d, want 32", len(first))
	}
	if ready := queue.Ready(time.Now()); len(ready) != 0 {
		t.Fatalf("expected nothing ready, got %v", dispatchIDs(ready))
	}
	message := dispatchInput("message", "child-100", 101)
	message.Action = core.SubagentToolActionSendMessage{ChildSessionID: "child-100", Message: "note"}
	closing := dispatchInput("close", "child-close", 102)
	closing.Action = core.SubagentToolActionCloseAgent{ChildSessionID: "child-close"}
	requests = append(requests, message, closing)
	queue.observe("parent", requests)
	control := queue.Ready(time.Now())
	if len(control) != 1 {
		t.Fatalf("control = %d, want 1", len(control))
	}
	requireEqual(t, control[0].V0.V1, "close")
	queue.Executed(first[0].V0, dispatchResult(first[0].V0.V1))
	next := queue.Ready(time.Now())
	if len(next) != 2 {
		t.Fatalf("next = %d, want 2", len(next))
	}
	delivering := false
	for _, item := range next {
		delivering = delivering || isDeliver(item.V1)
	}
	if !delivering {
		t.Fatal("expected a delivery among the next jobs")
	}
}

func TestListingExecutesAndDeliversWithEveryOtherLaneSaturated(t *testing.T) {
	var queue subagentDispatch
	var requests []core.SubagentToolRequest
	for n := int64(0); n < 65; n++ {
		spawn := dispatchInput(fmt.Sprintf("spawn-%d", n), "", n)
		spawn.Action = core.SubagentToolActionSpawnOrchestrator{
			TaskName:            fmt.Sprintf("task-%d", n),
			Instructions:        "work",
			Target:              nil,
			Repos:               nil,
			NoGithubCredentials: false,
		}
		closing := dispatchInput(fmt.Sprintf("close-%d", n), "", n)
		closing.Action = core.SubagentToolActionCloseAgent{ChildSessionID: fmt.Sprintf("child-%d", n)}
		requests = append(requests, spawn, closing)
	}
	queue.observe("parent", requests)
	first := queue.Ready(time.Now())
	if len(first) != 64 {
		t.Fatalf("first = %d, want 64", len(first))
	}
	for _, item := range first {
		if strings.HasPrefix(item.V0.V1, "spawn") {
			queue.Executed(item.V0, dispatchResult(item.V0.V1))
		}
	}
	next := queue.Ready(time.Now())
	deliveries := 0
	for _, item := range next {
		if isDeliver(item.V1) {
			deliveries++
		}
	}
	if deliveries != 32 {
		t.Fatalf("deliveries = %d, want 32", deliveries)
	}
	listing := dispatchInput("list", "", 100)
	listing.Action = core.SubagentToolActionListAgents{}
	requests = append(requests, listing)
	queue.observe("parent", requests)
	listed := queue.Ready(time.Now())
	if len(listed) != 1 || !isExecute(listed[0].V1) {
		t.Fatal("only listing should execute")
	}
	id := listed[0].V0
	requireEqual(t, id.V1, "list")
	queue.Executed(id, dispatchResult(id.V1))
	ready := queue.Ready(time.Now())
	if len(ready) != 1 || !isDeliver(ready[0].V1) || ready[0].V0.V1 != "list" {
		t.Fatalf("expected only the listing's delivery, got %v", dispatchIDs(ready))
	}
}

func TestAWithdrawnRequestIsRetiredWithoutExecuting(t *testing.T) {
	// Both a durable tool and ListAgents pass through the same single
	// pending-to-executing transition, so the daemon claims both there.
	listing := dispatchInput("listing", "", 1)
	listing.Action = core.SubagentToolActionListAgents{}
	for _, request := range []core.SubagentToolRequest{dispatchInput("withdrawn", "child", 1), listing} {
		var queue subagentDispatch
		queue.observe("parent", []core.SubagentToolRequest{request})
		ready := queue.Ready(time.Now())
		if len(ready) == 0 {
			t.Fatal("called `Option::unwrap()` on a `None` value")
		}
		id := ready[len(ready)-1].V0
		queue.Withdrawn(id)
		if ready := queue.Ready(time.Now()); len(ready) != 0 {
			t.Fatalf("a withdrawn request never executes: %#v", request.Action)
		}
		// A stale queue page that still lists it must not resurrect it.
		queue.observe("parent", []core.SubagentToolRequest{request})
		if ready := queue.Ready(time.Now()); len(ready) != 0 {
			t.Fatalf("a stale page resurrected %#v", request.Action)
		}
		// Once the worker retires it from its page, the entry is gone.
		queue.observe("parent", nil)
		if len(queue.entries) != 0 {
			t.Fatalf("entries left: %v", queue.entries)
		}
	}
}

func TestFailedEffectTaskRetriesDurableExecutionInsteadOfInventingResult(t *testing.T) {
	var queue subagentDispatch
	queue.observe("parent", []core.SubagentToolRequest{dispatchInput("request", "child", 1)})
	ready := queue.Ready(time.Now())
	if len(ready) == 0 {
		t.Fatal("called `Option::unwrap()` on a `None` value")
	}
	id := ready[len(ready)-1].V0
	queue.FailedTask(id, "failed")
	if ready := queue.Ready(time.Now()); len(ready) != 0 {
		t.Fatalf("expected nothing ready, got %v", dispatchIDs(ready))
	}
	if !isExecute(lastJob(t, queue.Ready(time.Now().Add(2*time.Second)))) {
		t.Fatal("expected an execution")
	}
}

// Hard-won: #1574: real delivery failures retried every second without backoff.
func TestDeliveryFailuresBackOffAndSuccessResetsTheCount(t *testing.T) {
	var queue subagentDispatch
	queue.observe("parent", []core.SubagentToolRequest{dispatchInput("retry", "child", 1)})
	id := identity{"parent", "retry"}
	queue.Ready(time.Now())
	queue.Executed(id, dispatchResult("retry"))
	var previous time.Duration
	for failure := uint32(1); failure <= 12; failure++ {
		before := time.Now()
		// Only a new cause is reported; repeats are not.
		unreachable := "unreachable"
		if got := queue.Delivered(id, false, &unreachable); got != (failure == 1) {
			t.Fatalf("failure %d: reported = %v", failure, got)
		}
		delivery, ok := queue.entries[id].phase.(phaseDelivery)
		if !ok {
			t.Fatal("a failed delivery keeps its result for retry")
		}
		expected := core.BackoffDelay(completionRetryBase, completionFailureCap, failure)
		delay := delivery.v1.Sub(before)
		if delay < expected || delay >= expected+1*time.Second {
			t.Fatalf("failure %d: %v is not about %v", failure, delay, expected)
		}
		if expected < previous {
			t.Fatalf("failure %d: %v shrank from %v", failure, expected, previous)
		}
		previous = expected
	}
	requireEqual(t, previous, completionFailureCap)
	refused := "refused"
	if !queue.Delivered(id, false, &refused) {
		t.Fatal("a new cause is reported")
	}
	queue.Delivered(id, true, nil)
	requireEqual(t, queue.entries[id].failures, uint32(0))
}

// The claim reply's peer-accepted IDs travel with the execution job, so
// execution keeps the mailbox route even if the queue page was stale.
func TestAClaimedPeerRouteMarksTheExecutionJob(t *testing.T) {
	var queue subagentDispatch
	request := dispatchInput("first", "a", 1)
	queue.ObserveWithPeer("p", []core.SubagentToolRequest{request}, map[string]struct{}{"first": {}})
	ready := queue.Ready(time.Now())
	if len(ready) != 1 {
		t.Fatalf("the request should execute once, got %d jobs", len(ready))
	}
	execute, ok := ready[0].V1.(jobExecute)
	if !ok {
		t.Fatal("the request should execute once")
	}
	if !execute.v1 {
		t.Fatal("the execution job lost the peer-accepted route")
	}

	// A still-pending request follows the newest observation.
	var key identity
	found := false
	for candidate := range queue.entries {
		if candidate.V1 == "first" {
			key, found = candidate, true
		}
	}
	if !found {
		t.Fatal("called `Option::unwrap()` on a `None` value")
	}
	held := queue.entries[key]
	held.phase = phasePending{time.Now().Add(30 * time.Second)}
	queue.entries[key] = held
	queue.observe("p", []core.SubagentToolRequest{request})
	if _, ok := queue.entries[identity{"p", "first"}].phase.(phasePending); !ok {
		t.Fatal("the delayed entry stays pending")
	}
	if queue.entries[identity{"p", "first"}].peerAccepted {
		t.Fatal("a still-pending request must follow the newest observation")
	}
}

// Hard-won: #1574: attempts waiting on a held session kept dispatch slots from other sessions.
func TestADeferredAttemptDoesNotOccupyADispatchSlot(t *testing.T) {
	var queue subagentDispatch
	requests := make([]core.SubagentToolRequest, 0, 33)
	for n := int64(0); n < 33; n++ {
		requests = append(requests, dispatchInput(fmt.Sprintf("request-%d", n), fmt.Sprintf("child-%d", n), n))
	}
	queue.observe("parent", requests)
	started := queue.Ready(time.Now())
	if len(started) != 32 {
		t.Fatalf("started = %d, want 32", len(started))
	}
	if ready := queue.Ready(time.Now()); len(ready) != 0 {
		t.Fatalf("expected nothing ready, got %v", dispatchIDs(ready))
	}
	queue.Deferral(started[0].V0).Store(true)
	if got := len(queue.Ready(time.Now())); got != 1 {
		t.Fatalf("ready = %d, want 1", got)
	}
}
