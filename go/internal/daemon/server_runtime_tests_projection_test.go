// Tests of mj-daemon/src/server_runtime/tests.rs (module path
// mj_daemon::server_runtime::tests) lines 2805-2902: how the browser's
// conversation projections are scheduled.

package daemon

import (
	"context"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

func sessionTailForTest(materialized core.MaterializedSession) *wiretypes.SessionTail {
	tail := wiretypes.SessionTailOf(&materialized, &core.ProjectionWindow{}, 20)
	return &tail
}

func tailAt(ordinal uint64) *wiretypes.SessionTail {
	return sessionTailForTest(materializedAt(ordinal))
}

// projectionWait bounds every wait for a projection result. It is not a
// production timeout: it only keeps a broken test from hanging.
const projectionWait = 30 * time.Second

// nextConversationProjection is `timeout(.., completed.recv()).await`.
func nextConversationProjection(t *testing.T, completed *async.MpscReceiver[conversationProjectionResult], what string) conversationProjectionResult {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), projectionWait)
	defer cancel()
	result, ok := completed.Recv(ctx)
	if !ok {
		t.Fatalf("%s: no projection result arrived", what)
	}
	return result
}

// projectionShutdown is the `CancellationToken` a dispatcher is given: it
// ends the projection tasks still waiting for a permit when the test ends.
func projectionShutdown(t *testing.T) context.Context {
	t.Helper()
	shutdown, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	return shutdown
}

// Hard-won: 44ee87bd8: the first browser capture never projected tails already present.
func TestFirstBrowserCaptureProjectsExistingTranscriptTails(t *testing.T) {
	previous := core.NewSnapshotMap[string, core.MaterializedSession]()
	capture := core.NewSnapshotMap[string, core.MaterializedSession]()
	capture.Insert("session-1", materializedAt(1))
	var firstCaptureChanges []core.MaterializedSession
	for _, tail := range previous.Changes(capture, deepEqualValues[core.MaterializedSession]) {
		if tail != nil {
			firstCaptureChanges = append(firstCaptureChanges, *tail)
		}
	}
	if len(firstCaptureChanges) != 1 {
		t.Fatalf("first capture changes = %d, want 1", len(firstCaptureChanges))
	}

	results, completed := async.NewMpsc[conversationProjectionResult](1)
	dispatcher := newConversationProjectionDispatcher(results, projectionShutdown(t))
	for _, tail := range firstCaptureChanges {
		dispatcher.enqueue(sessionTailForTest(tail))
	}
	projected := nextConversationProjection(t, completed, "initial tail was not projected without a later capture")
	if projected.key.ordinal != 1 {
		t.Fatalf("projected ordinal = %d, want 1", projected.key.ordinal)
	}
}

func TestBrowserProjectionEnqueueDoesNotWaitForABlockingPermit(t *testing.T) {
	results, completed := async.NewMpsc[conversationProjectionResult](1)
	dispatcher := newConversationProjectionDispatcherWithPermits(results, projectionShutdown(t), 0)

	// The enqueue runs on its own goroutine so that a dispatcher that waits
	// for a permit fails the test instead of hanging it.
	enqueued := make(chan struct{})
	go func() {
		defer close(enqueued)
		dispatcher.enqueue(tailAt(1))
	}()
	select {
	case <-enqueued:
	case <-time.After(projectionWait):
		t.Fatal("enqueue waited for a blocking permit")
	}
	progress := make(chan struct{})
	go func() { close(progress) }()
	select {
	case <-progress:
	case <-time.After(projectionWait):
		t.Fatal("control progress was starved by transcript projection")
	}
	if _, ok, _ := completed.TryRecv(); ok {
		t.Fatal("a projection completed without a permit")
	}
}

func TestBrowserProjectionKeepsOnlyTheNewestPendingSnapshot(t *testing.T) {
	results, completed := async.NewMpsc[conversationProjectionResult](4)
	dispatcher := newConversationProjectionDispatcherWithPermits(results, projectionShutdown(t), 0)

	dispatcher.enqueue(tailAt(1))
	dispatcher.enqueue(tailAt(3))
	dispatcher.enqueue(tailAt(2))
	pending, queued := dispatcher.pending["session-1"]
	if !queued || pending.key.ordinal != 3 {
		t.Fatalf("pending = %+v (queued %v), want the snapshot at ordinal 3", pending.key, queued)
	}

	dispatcher.permits.addPermits(1)
	first := nextConversationProjection(t, completed, "first projection did not complete")
	if first.key.ordinal != 1 {
		t.Fatalf("first projection ordinal = %d, want 1", first.key.ordinal)
	}
	if _, _, _, ok := dispatcher.finish(first, true); !ok {
		t.Fatal("the first projection was discarded")
	}

	second := nextConversationProjection(t, completed, "coalesced projection did not complete")
	if second.key.ordinal != 3 {
		t.Fatalf("coalesced projection ordinal = %d, want 3", second.key.ordinal)
	}
	if _, _, _, ok := dispatcher.finish(second, true); !ok {
		t.Fatal("the coalesced projection was discarded")
	}
	if len(dispatcher.pending) != 0 {
		t.Fatalf("pending = %+v, want none", dispatcher.pending)
	}
	if len(dispatcher.inFlight) != 0 {
		t.Fatalf("in flight = %+v, want none", dispatcher.inFlight)
	}
}

func TestForgottenProjectionCannotRepopulateAfterASameCursorResume(t *testing.T) {
	results, completed := async.NewMpsc[conversationProjectionResult](4)
	dispatcher := newConversationProjectionDispatcherWithPermits(results, projectionShutdown(t), 0)
	snapshot := tailAt(7)

	dispatcher.enqueue(snapshot)
	dispatcher.forget("session-1")
	dispatcher.enqueue(snapshot)
	dispatcher.permits.addPermits(1)

	old := nextConversationProjection(t, completed, "old projection did not complete")
	if _, _, _, ok := dispatcher.finish(old, true); ok {
		t.Fatal("the forgotten projection repopulated the conversation")
	}

	current := nextConversationProjection(t, completed, "resumed projection did not complete")
	if _, _, _, ok := dispatcher.finish(current, true); !ok {
		t.Fatal("the resumed projection was discarded")
	}
	if len(dispatcher.inFlight) != 0 {
		t.Fatalf("in flight = %+v, want none", dispatcher.inFlight)
	}
}

func TestProjectionClearDoesNotDisturbNewDemand(t *testing.T) {
	results, _ := async.NewMpsc[conversationProjectionResult](1)
	d := newConversationProjectionDispatcherWithPermits(results, projectionShutdown(t), 0)
	d.clear(1)
	tail := tailAt(1)
	d.enqueue(tail)
	old := conversationProjectionResult{sessionID: tail.Header.SessionID, key: conversationProjectionKeyOf(&tail.Header), demandGeneration: 1}
	d.clear(2)
	if len(d.projectors) != 0 || len(d.pending) != 0 || len(d.completed) != 0 || len(d.inFlight) != 0 {
		t.Fatal("clear retained projection state")
	}
	d.enqueue(tail)
	d.finish(old, true)
	if len(d.inFlight) != 1 || len(d.projectors) != 1 {
		t.Fatal("old result disturbed new demand")
	}
}

func TestProjectionRetryAfterRejectionRequeuesWithoutWatchDiff(t *testing.T) {
	results, completed := async.NewMpsc[conversationProjectionResult](4)
	d := newConversationProjectionDispatcherWithPermits(results, projectionShutdown(t), 1)
	d.clear(1)
	mA := materializedAt(5)
	mA.AppliedEventDigest = "a"
	mB := materializedAt(5)
	mB.AppliedEventDigest = "b"
	tailA := sessionTailForTest(mA)
	tailB := sessionTailForTest(mB)
	d.enqueue(tailA)
	first := nextConversationProjection(t, completed, "initial projection A did not complete")
	if _, _, _, ok := d.finish(first, true); !ok {
		t.Fatal("initial projection A was discarded")
	}
	d.retryAfterRejection(mA.SessionID, first.key, tailA, tailB)
	if _, exists := d.completed[mA.SessionID]; exists {
		t.Fatal("retryAfterRejection retained rejected completed key")
	}
	second := nextConversationProjection(t, completed, "retried projection B did not complete")
	if second.key != conversationProjectionKeyOf(&mB) {
		t.Fatalf("retried key = %+v, want digest b", second.key)
	}
	// If another render is already in flight, retryAfterRejection only clears a
	// matching completed entry and leaves pending untouched.
	d.permits = newConversationProjectionGate(0)
	if _, _, _, ok := d.finish(second, true); !ok {
		t.Fatal("retried projection B was discarded")
	}
	d.enqueue(tailA)
	d.retryAfterRejection(mA.SessionID, second.key, tailA, tailB)
	if len(d.pending) != 0 {
		t.Fatalf("retryAfterRejection queued %+v while a newer render was in flight", d.pending)
	}
}
