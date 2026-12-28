// Tests of mj-daemon/src/server_runtime/tests.rs (module path
// mj_daemon::server_runtime::tests) lines 2805-2902: how the browser's
// conversation projections are scheduled.

package daemon

import (
	"context"
	"encoding/json"
	"slices"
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
	tail := func(ordinal uint64, text string) *wiretypes.SessionTail {
		m := materializedAt(ordinal)
		content := json.RawMessage(`{"type":"text","text":"` + text + `"}`)
		m.Transcript = []*core.TranscriptItem{{
			StableID: "user:1", Position: 1, LatestContentEventOrdinal: &ordinal,
			Body: core.TranscriptBodyUser{Content: []json.RawMessage{content}},
		}}
		return sessionTailForTest(m)
	}
	results, completed := async.NewMpsc[conversationProjectionResult](1)
	d := newConversationProjectionDispatcherWithPermits(results, projectionShutdown(t), 0)
	six, five := tail(6, "rejected"), tail(5, "published")
	d.enqueue(six)
	d.enqueuePublication(six, five)
	if len(d.pending) != 0 {
		t.Fatal("rollback unexpectedly queued behind ordinal 6")
	}
	d.permits.addPermits(1)
	finish := func(want string) conversationProjectionResult {
		t.Helper()
		result := nextConversationProjection(t, completed, want)
		_, _, transcript, ok := d.finish(result, true)
		if !ok || len(transcript.Entries) != 1 || !slices.Equal(transcript.Entries[0].Lines, []string{want}) {
			t.Fatalf("projection = %+v (accepted %v), want one row with %q", transcript, ok, want)
		}
		return result
	}
	first := finish("rejected")
	projector := d.projectors[first.sessionID]
	d.retryAfterRejection(first.sessionID, first.key, five)
	if d.projectors[first.sessionID] == projector {
		t.Fatal("rollback reused the rejected projector")
	}
	if second := finish("published"); second.key != conversationProjectionKeyOf(&five.Header) {
		t.Fatalf("retried key = %+v, want published ordinal 5", second.key)
	}
}

func TestProjectionRetryAfterRejectionPublicationKey(t *testing.T) {
	for _, change := range []string{"missing", "identical", "coalesced", "digest", "display"} {
		t.Run(change, func(t *testing.T) {
			results, completed := async.NewMpsc[conversationProjectionResult](1)
			d := newConversationProjectionDispatcher(results, projectionShutdown(t))
			d.setDisplay(d.display, 1)
			d.enqueue(tailAt(5))
			first := nextConversationProjection(t, completed, "initial projection")
			id, key, _, ok := d.finish(first, true)
			if !ok {
				t.Fatal("initial projection discarded")
			}
			latest := tailAt(5)
			switch change {
			case "missing":
				latest = nil
			case "digest":
				latest.Header.AppliedEventDigest = "repair"
			case "display":
				d.setDisplay(d.display, 2)
			}
			d.retryAfterRejection(id, key, latest)
			if _, exists := d.completed[id]; exists {
				t.Fatal("retained rejected completed key")
			}
			if change == "missing" || change == "identical" || change == "coalesced" {
				if len(d.inFlight) != 0 {
					t.Fatal("retried before the next publication")
				}
				// The owner may have repaired the digest and changed it back
				// before the watch was read, leaving no transcript diff.
				if change != "coalesced" {
					next := tailAt(6)
					d.enqueuePublication(latest, next)
					latest = next
				}
				var published wiretypes.RuntimeProjection
				published.Transcripts.Insert(id, *latest)
				d.resumeRejected(&published)
				if len(d.retryOnRevision) != 0 || len(d.pending) != 0 || len(d.inFlight) != 1 {
					t.Fatal("expected exactly one render after the publication")
				}
			}
			want := conversationProjectionKeyOf(&latest.Header)
			want.display = d.displayRevision
			if got := nextConversationProjection(t, completed, "changed publication"); got.key != want {
				t.Fatalf("projection key = %+v, want %+v", got.key, want)
			}
		})
	}
}

func TestProjectionRejectionLeavesCoalescedRenderInFlight(t *testing.T) {
	results, completed := async.NewMpsc[conversationProjectionResult](1)
	d := newConversationProjectionDispatcher(results, projectionShutdown(t))
	d.enqueue(tailAt(5))
	d.enqueue(tailAt(6))
	d.enqueue(tailAt(7))
	first := nextConversationProjection(t, completed, "initial projection")
	id, key, _, ok := d.finish(first, true)
	if !ok {
		t.Fatal("initial projection discarded")
	}
	projector := d.projectors[id]
	repair := tailAt(7)
	repair.Header.AppliedEventDigest = "repair"
	d.retryAfterRejection(id, key, repair)
	if len(d.completed) != 0 || len(d.pending) != 0 || d.projectors[id] != projector {
		t.Fatal("rejection retained completed key or disturbed coalesced render")
	}
	second := nextConversationProjection(t, completed, "coalesced projection")
	if _, got, _, ok := d.finish(second, true); !ok || got != conversationProjectionKeyOf(&tailAt(7).Header) {
		t.Fatalf("coalesced key = %+v (accepted %v), want original ordinal 7", got, ok)
	}
}
