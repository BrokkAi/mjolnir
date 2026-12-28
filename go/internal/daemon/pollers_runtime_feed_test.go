// Port of mj-daemon/src/pollers/runtime_feed_tests.rs, the inline module
// `refresh_notice_tests` of pollers/runtime_feed.rs and the tests of
// pollers/tests.rs that exercise runtime_feed.rs.

package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	uv "github.com/charmbracelet/ultraviolet"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/chat"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

func feedSessionRecord(id string) core.SessionRecord {
	return core.SessionRecord{

		ID:               id,
		WorkspaceID:      "workspace-1",
		Title:            "Session " + id,
		HarnessKind:      core.HarnessKindCodex,
		LastProfile:      "profile-1",
		BundleID:         "bundle-1",
		TargetTemplateID: "target-1",
		State:            core.SessionStateRunning,
		CreatedAt:        "2026-01-01T00:00:00Z",
		UpdatedAt:        "2026-01-01T00:00:00Z",
	}
}

// runtimeFeedView is `runtime_view` of runtime_feed_tests.rs: a session with
// operational state.
func runtimeFeedView(sessionID string, projectionOrdinal uint64, projectionDigest string) wiretypes.RuntimeSessionView {
	view := operationalView(sessionID, runtimeTestOperational(sessionID))
	view.ProjectionOrdinal = projectionOrdinal
	view.ProjectionDigest = projectionDigest
	view.Connected = true
	return view
}

// runtimeView is `runtime_view` of tests.rs: a session with no operational
// state.
func runtimeView(sessionID string, projectionOrdinal uint64, projectionDigest string) wiretypes.RuntimeSessionView {
	return wiretypes.RuntimeSessionView{
		SessionID:         sessionID,
		ProjectionOrdinal: projectionOrdinal,
		ProjectionDigest:  projectionDigest,
		Connected:         true,
	}
}

func feedProjection(sessionID string, ordinal uint64, digest string) *wiretypes.SessionTail {
	materialized := core.MaterializedSessionEmpty(sessionID)
	materialized.AppliedEventOrdinal = ordinal
	materialized.AppliedEventDigest = digest
	return sessionTailForTest(materialized)
}

func feedSnapshot(revision uint64, sessions []wiretypes.RuntimeSessionView, records []core.SessionRecord) wiretypes.RuntimeProjection {
	projection := wiretypes.RuntimeProjection{Revision: revision}
	for _, record := range records {
		projection.Records.Insert(record.ID, record)
	}
	for _, session := range sessions {
		projection.Sessions.Insert(session.SessionID, session)
	}
	return projection
}

// feedPoll is one poll the feed started under test: the revision it asked
// after, and where the test answers it.
type feedPoll struct {
	afterRevision uint64
	finish        chan feedPollAnswer
}

type feedPollAnswer struct {
	projection wiretypes.RuntimeProjection
	err        error
}

// answer completes the poll.
func (p feedPoll) answer(projection wiretypes.RuntimeProjection, err error) {
	p.finish <- feedPollAnswer{projection: projection, err: err}
}

// scriptedFeed is a feed whose polls the test answers one at a time.
type scriptedFeed struct {
	feed  RuntimeFeed
	polls chan feedPoll
}

func spawnScriptedFeed(t *testing.T, load func(context.Context, string) (storedProjection, error)) *scriptedFeed {
	t.Helper()
	polls := make(chan feedPoll, 16)
	feed := spawnRuntimeFeedWith("workspace-1", func(ctx context.Context, _ string, after uint64) (wiretypes.RuntimeProjection, error) {
		request := feedPoll{afterRevision: after, finish: make(chan feedPollAnswer, 1)}
		polls <- request
		select {
		case answer := <-request.finish:
			return answer.projection, answer.err
		case <-ctx.Done():
			return wiretypes.RuntimeProjection{}, ctx.Err()
		}
	}, load)
	t.Cleanup(feed.Drop)
	return &scriptedFeed{feed: feed, polls: polls}
}

func (f *scriptedFeed) nextPoll(t *testing.T) feedPoll {
	t.Helper()
	select {
	case poll := <-f.polls:
		return poll
	case <-time.After(5 * time.Second):
		t.Fatal("the feed did not start a poll")
		return feedPoll{}
	}
}

func recvFeedUpdate(t *testing.T, feed *RuntimeFeed) RuntimeFeedUpdate {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	update, ok := feed.Updates.Recv(ctx)
	if !ok {
		t.Fatal("the feed did not publish an update")
	}
	return update
}

func waitForFlag(t *testing.T, flag *atomic.Bool) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for !flag.Load() {
		if time.Now().After(deadline) {
			t.Fatal("aborted feed work was dropped")
		}
		time.Sleep(time.Millisecond)
	}
}

func TestRuntimeFeedPublishesRecordsSnapshotBeforeSessionProjection(t *testing.T) {
	feed := spawnScriptedFeed(t, func(_ context.Context, sessionID string) (storedProjection, error) {
		return feedProjection(sessionID, 4, "digest-4"), nil
	})

	poll := feed.nextPoll(t)
	if poll.afterRevision != 0 {
		t.Fatalf("the initial poll asked after %d", poll.afterRevision)
	}
	poll.answer(feedSnapshot(1, []wiretypes.RuntimeSessionView{runtimeFeedView("session-1", 4, "digest-4")},
		[]core.SessionRecord{feedSessionRecord("session-1")}), nil)

	switch first := recvFeedUpdate(t, &feed.feed).(type) {
	case RuntimeFeedUpdateSnapshot:
		if first.Value.Records.Len() != 1 || first.Value.Records.GetShared("session-1").ID != "session-1" {
			t.Fatalf("records = %v", first.Value.Records.Len())
		}
		// Hard-won: b417a7c: the snapshot lost its live views, so chats dropped their policy keys
		if !first.Value.Sessions.ContainsKey("session-1") {
			t.Fatal("the snapshot lost its live views")
		}
	case RuntimeFeedUpdateSession:
		t.Fatal("session projection preceded its snapshot")
	case RuntimeFeedUpdateError:
		t.Fatalf("unexpected feed error: %s", first.Value)
	}

	switch second := recvFeedUpdate(t, &feed.feed).(type) {
	case RuntimeFeedUpdateSession:
		if second.SessionID != "session-1" {
			t.Fatalf("session = %q", second.SessionID)
		}
		if got := second.View.Snapshot.Materialized.AppliedEventOrdinal; got != 4 {
			t.Fatalf("applied ordinal = %d", got)
		}
	case RuntimeFeedUpdateSnapshot:
		t.Fatal("session projection did not follow snapshot")
	case RuntimeFeedUpdateError:
		t.Fatalf("unexpected feed error: %s", second.Value)
	}
}

// The feed forgets the fingerprint of a session that leaves the daemon's
// snapshot, so it must say so: a consumer that kept its own copy would wait
// forever for a view this feed treats as already sent. The same unchanged
// view is sent again when the session returns.
func TestRuntimeFeedSkipsUnchangedFingerprintsAndLoadsChangedProjections(t *testing.T) {
	var loadCount atomic.Int64
	feed := spawnScriptedFeed(t, func(_ context.Context, sessionID string) (storedProjection, error) {
		var ordinal uint64
		switch count := loadCount.Add(1) - 1; count {
		case 0:
			ordinal = 1
		case 1:
			ordinal = 2
		default:
			panic(fmt.Sprintf("unexpected projection load %d", count))
		}
		return feedProjection(sessionID, ordinal, fmt.Sprintf("digest-%d", ordinal)), nil
	})
	expect := func(want string) {
		t.Helper()
		update := recvFeedUpdate(t, &feed.feed)
		switch update.(type) {
		case RuntimeFeedUpdateSnapshot:
			if want != "snapshot" {
				t.Fatalf("got a snapshot, want %s", want)
			}
		case RuntimeFeedUpdateSession:
			if want != "session" {
				t.Fatalf("got a session, want %s", want)
			}
		default:
			t.Fatalf("got %T, want %s", update, want)
		}
	}

	feed.nextPoll(t).answer(feedSnapshot(1, []wiretypes.RuntimeSessionView{runtimeFeedView("session-1", 1, "digest-1")}, nil), nil)
	expect("snapshot")
	expect("session")

	poll := feed.nextPoll(t)
	if poll.afterRevision != 1 {
		t.Fatalf("the unchanged poll asked after %d", poll.afterRevision)
	}
	poll.answer(feedSnapshot(2, []wiretypes.RuntimeSessionView{runtimeFeedView("session-1", 1, "digest-1")}, nil), nil)
	expect("snapshot")
	if got := loadCount.Load(); got != 1 {
		t.Fatalf("loads = %d", got)
	}

	poll = feed.nextPoll(t)
	if poll.afterRevision != 2 {
		t.Fatalf("the changed poll asked after %d", poll.afterRevision)
	}
	poll.answer(feedSnapshot(3, []wiretypes.RuntimeSessionView{runtimeFeedView("session-1", 2, "digest-2")}, nil), nil)
	expect("snapshot")
	expect("session")
	if got := loadCount.Load(); got != 2 {
		t.Fatalf("loads = %d", got)
	}
}

// Hard-won: 8b3a7286: the TUI could not open a session after Move left the runtime snapshot
func TestASessionLeavingTheSnapshotIsAnnouncedAndRepublishedOnReturn(t *testing.T) {
	feed := spawnScriptedFeed(t, func(_ context.Context, sessionID string) (storedProjection, error) {
		return feedProjection(sessionID, 1, "digest-1"), nil
	})
	answer := func(sessions []wiretypes.RuntimeSessionView) RuntimeFeedUpdate {
		t.Helper()
		feed.nextPoll(t).answer(feedSnapshot(1, sessions, nil), nil)
		snapshot, ok := recvFeedUpdate(t, &feed.feed).(RuntimeFeedUpdateSnapshot)
		if !ok {
			t.Fatal("the answer was not followed by its snapshot")
		}
		if len(sessions) == 0 {
			return snapshot
		}
		return recvFeedUpdate(t, &feed.feed)
	}

	published := answer([]wiretypes.RuntimeSessionView{runtimeFeedView("session-1", 1, "digest-1")})
	if session, ok := published.(RuntimeFeedUpdateSession); !ok || session.SessionID != "session-1" {
		t.Fatalf("published = %#v", published)
	}
	removed := answer(nil)
	if gone, ok := removed.(RuntimeFeedUpdateSnapshot); !ok || !gone.Value.Sessions.IsEmpty() {
		t.Fatalf("removed = %#v", removed)
	}
	republished := answer([]wiretypes.RuntimeSessionView{runtimeFeedView("session-1", 1, "digest-1")})
	if session, ok := republished.(RuntimeFeedUpdateSession); !ok || session.SessionID != "session-1" {
		t.Fatalf("republished = %#v", republished)
	}
}

func TestRuntimeFeedReportsPollFailureAndRecovers(t *testing.T) {
	feed := spawnScriptedFeed(t, func(context.Context, string) (storedProjection, error) { return nil, nil })

	poll := feed.nextPoll(t)
	if poll.afterRevision != 0 {
		t.Fatalf("the failing poll asked after %d", poll.afterRevision)
	}
	poll.answer(wiretypes.RuntimeProjection{}, errors.New("first poll failed"))
	switch update := recvFeedUpdate(t, &feed.feed).(type) {
	case RuntimeFeedUpdateError:
		if !strings.Contains(update.Value, "first poll failed") {
			t.Fatalf("error = %q", update.Value)
		}
	default:
		t.Fatalf("poll failure was not surfaced: %#v", update)
	}

	// The feed retries after its 250 ms pause.
	poll = feed.nextPoll(t)
	if poll.afterRevision != 0 {
		t.Fatalf("the recovery poll asked after %d", poll.afterRevision)
	}
	poll.answer(feedSnapshot(1, nil, nil), nil)
	if snapshot, ok := recvFeedUpdate(t, &feed.feed).(RuntimeFeedUpdateSnapshot); !ok || snapshot.Value.Revision != 1 {
		t.Fatal("the recovery snapshot was not published")
	}
}

func TestAWorkerWithoutAProjectionIsNotRetriedUntilItsViewChanges(t *testing.T) {
	feed := spawnScriptedFeed(t, func(context.Context, string) (storedProjection, error) {
		panic("a worker without a projection must not read one")
	})
	for revision := uint64(1); revision <= 2; revision++ {
		view := runtimeFeedView("session", 0, "")
		view.Operational = nil
		view.Connected = false
		feed.nextPoll(t).answer(feedSnapshot(revision, []wiretypes.RuntimeSessionView{view}, nil), nil)
		if _, ok := recvFeedUpdate(t, &feed.feed).(RuntimeFeedUpdateSnapshot); !ok {
			t.Fatal("expected a snapshot")
		}
		if revision == 1 {
			if _, ok := recvFeedUpdate(t, &feed.feed).(RuntimeFeedUpdateSession); !ok {
				t.Fatal("expected the session's view")
			}
		}
	}
	// The next poll starts only after the preceding publication is complete.
	feed.nextPoll(t)
	if _, ok, _ := feed.feed.Updates.TryRecv(); ok {
		t.Fatal("an unchanged worker was published again")
	}
}

func TestDroppingRuntimeFeedCancelsADelayedPoll(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var pollDropped atomic.Bool
		started := make(chan struct{}, 1)
		feed := spawnRuntimeFeedWith("workspace-1", func(ctx context.Context, _ string, _ uint64) (wiretypes.RuntimeProjection, error) {
			started <- struct{}{}
			<-ctx.Done()
			pollDropped.Store(true)
			return wiretypes.RuntimeProjection{}, ctx.Err()
		}, func(context.Context, string) (storedProjection, error) { return nil, nil })
		select {
		case <-started:
		case <-time.After(5 * time.Second):
			t.Fatal("the delayed poll did not start")
		}

		feed.Drop()
		waitForFlag(t, &pollDropped)
	})
}

func TestDroppingRuntimeFeedCancelsADelayedProjectionLoad(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var loadDropped atomic.Bool
		started := make(chan struct{}, 1)
		feed := spawnRuntimeFeedWith("workspace-1", func(context.Context, string, uint64) (wiretypes.RuntimeProjection, error) {
			return feedSnapshot(1, []wiretypes.RuntimeSessionView{runtimeFeedView("session-1", 1, "digest-1")}, nil), nil
		}, func(ctx context.Context, _ string) (storedProjection, error) {
			started <- struct{}{}
			<-ctx.Done()
			loadDropped.Store(true)
			return nil, ctx.Err()
		})
		t.Cleanup(feed.Drop)
		if _, ok := recvFeedUpdate(t, &feed).(RuntimeFeedUpdateSnapshot); !ok {
			t.Fatal("expected a snapshot")
		}
		select {
		case <-started:
		case <-time.After(5 * time.Second):
			t.Fatal("the delayed load did not start")
		}

		feed.Drop()
		waitForFlag(t, &loadDropped)
	})
}

// Hard-won: d1572bd123: four slow tails kept later sessions from attaching during upgrade.
func TestBlockedSessionLoadsDoNotQueueOtherSessions(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var sessions []wiretypes.RuntimeSessionView
		for id := 1; id <= 5; id++ {
			sessions = append(sessions, runtimeFeedView(fmt.Sprintf("session-%d", id), 1, "digest-1"))
		}
		started := make(chan string, len(sessions))
		dropped := make(chan string, len(sessions))
		feed := spawnRuntimeFeedWith("workspace-1", func(context.Context, string, uint64) (wiretypes.RuntimeProjection, error) {
			return feedSnapshot(1, sessions, nil), nil
		}, func(ctx context.Context, sessionID string) (storedProjection, error) {
			started <- sessionID
			if sessionID != "session-5" {
				<-ctx.Done()
				dropped <- sessionID
				return nil, ctx.Err()
			}
			return feedProjection(sessionID, 1, "digest-1"), nil
		})
		t.Cleanup(feed.Drop)
		if _, ok := recvFeedUpdate(t, &feed).(RuntimeFeedUpdateSnapshot); !ok {
			t.Fatal("expected a snapshot")
		}
		timeout := time.After(5 * time.Second)
		for range sessions {
			select {
			case <-started:
			case <-timeout:
				t.Fatal("a session read waited on another session")
			}
		}
		if update, ok := recvFeedUpdate(t, &feed).(RuntimeFeedUpdateSession); !ok || update.SessionID != "session-5" {
			t.Fatalf("expected fifth session, got %+v", update)
		}
		feed.Drop()
		for range len(sessions) - 1 {
			select {
			case <-dropped:
			case <-timeout:
				t.Fatal("a pending read survived cancellation")
			}
		}
	})
}

func TestRuntimeProjectionViewReportsAPersistentMismatchAfterBoundedRetries(t *testing.T) {
	var convergence projectionConvergence
	for range projectionConvergenceRetries {
		_, ready := runtimeProjectionView(runtimeFeedView("session-1", 7, "digest-7"),
			storedResult(feedProjection("session-1", 6, "digest-6")), &convergence)
		if ready {
			t.Fatal("a lagging projection was published within the retry window")
		}
	}

	view, ready := runtimeProjectionView(runtimeFeedView("session-1", 7, "digest-7"),
		storedResult(feedProjection("session-1", 6, "digest-6")), &convergence)
	if !ready {
		t.Fatal("bounded mismatch produces an error view")
	}
	if view.Connected {
		t.Fatal("an integrity failure view is connected")
	}
	if view.Error == nil || view.Error.Kind != wiretypes.ViewErrorKindProjectionIntegrity ||
		!strings.Contains(view.Error.Message, "contains only 6") {
		t.Fatalf("error = %#v", view.Error)
	}
	if view.Snapshot != nil {
		t.Fatal("an integrity failure view has a snapshot")
	}
}

// scriptedPolls answers each poll with the next snapshot, then waits.
func scriptedPolls(snapshots ...wiretypes.RuntimeProjection) func(context.Context, string, uint64) (wiretypes.RuntimeProjection, error) {
	var next atomic.Int64
	return func(ctx context.Context, _ string, _ uint64) (wiretypes.RuntimeProjection, error) {
		index := int(next.Add(1)) - 1
		if index < len(snapshots) {
			return snapshots[index], nil
		}
		<-ctx.Done()
		return wiretypes.RuntimeProjection{}, ctx.Err()
	}
}

func nextSessionUpdate(t *testing.T, feed *RuntimeFeed) client.ManagedSessionView {
	t.Helper()
	for {
		switch update := recvFeedUpdate(t, feed).(type) {
		case RuntimeFeedUpdateSession:
			return *update.View
		case RuntimeFeedUpdateError:
			t.Fatalf("unexpected feed error: %s", update.Value)
		case RuntimeFeedUpdateSnapshot:
		}
	}
}

// A tail fetched at a cursor the daemon has already let go of is not a
// broken session: the feed takes a new snapshot and fetches again.
func TestAnExpiredTailCursorIsFetchedAgainRatherThanReported(t *testing.T) {
	poll := scriptedPolls(
		feedSnapshot(1, []wiretypes.RuntimeSessionView{runtimeFeedView("session-1", 1, "digest-1")}, nil),
		feedSnapshot(1, []wiretypes.RuntimeSessionView{runtimeFeedView("session-1", 1, "digest-1")}, nil),
	)
	var reads atomic.Int64
	feed := spawnRuntimeFeedWith("workspace-1", poll, func(_ context.Context, sessionID string) (storedProjection, error) {
		if reads.Add(1) == 1 {
			return nil, &tailCursorExpired{}
		}
		return feedProjection(sessionID, 1, "digest-1"), nil
	})
	t.Cleanup(feed.Drop)

	view := nextSessionUpdate(t, &feed)
	if view.Error != nil {
		t.Fatalf("%#v", view.Error)
	}
	if view.Snapshot == nil {
		t.Fatal("the refetched tail was not published")
	}
}

// A relay actor reloaded from the store can change an item's content
// without moving the session's ordinal. The tail changed, so the session's
// view is published again.
func TestATailThatChangedAtTheSameOrdinalIsPublishedAgain(t *testing.T) {
	materialized := func(sessionID, text string) core.MaterializedSession {
		session := core.MaterializedSessionEmpty(sessionID)
		session.AppliedEventOrdinal = 1
		session.AppliedEventDigest = "digest-1"
		chunk, err := json.Marshal(map[string]any{"content": map[string]any{"type": "text", "text": text}})
		if err != nil {
			t.Fatal(err)
		}
		ordinal := uint64(1)
		session.Transcript = []*core.TranscriptItem{{
			StableID:                  "agent:1",
			Position:                  1,
			LatestContentEventOrdinal: &ordinal,
			Body:                      core.TranscriptBodyAgent{Chunks: []json.RawMessage{chunk}, Streaming: false},
		}}
		return session
	}
	tail := func(text string) wiretypes.SessionTail {
		session := materialized("session-1", text)
		window := core.ProjectionWindow{}
		return wiretypes.SessionTailOf(&session, &window, 16)
	}
	withTail := func(revision uint64, text string) wiretypes.RuntimeProjection {
		projection := feedSnapshot(revision, []wiretypes.RuntimeSessionView{runtimeFeedView("session-1", 1, "digest-1")}, nil)
		projection.Transcripts.Insert("session-1", tail(text))
		return projection
	}
	var loadIndex atomic.Int64
	feed := spawnRuntimeFeedWith("workspace-1", scriptedPolls(withTail(1, "full output"), withTail(2, "compacted")),
		func(_ context.Context, sessionID string) (storedProjection, error) {
			text := "compacted"
			if loadIndex.Add(1) == 1 {
				text = "full output"
			}
			return sessionTailForTest(materialized(sessionID, text)), nil
		})
	t.Cleanup(feed.Drop)

	full := nextSessionUpdate(t, &feed)
	if text := rawChunkText(full.Snapshot.Materialized.Transcript[0]); !strings.Contains(text, "full output") {
		t.Fatalf("%s", text)
	}
	compacted := nextSessionUpdate(t, &feed)
	if text := rawChunkText(compacted.Snapshot.Materialized.Transcript[0]); !strings.Contains(text, "compacted") {
		t.Fatalf("%s", text)
	}
}

func TestRemoteHandleFollowsRecipientRenameAtSameOrdinal(t *testing.T) {
	if isolateRuntimeFeedTest(t, daemonTestsModule) {
		return
	}
	const id = "sender"
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	manager, err := sessionruntime.SpawnRemoteSessionManager(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := manager.Shutdown.Shutdown(t.Context()); err != nil {
			t.Error(err)
		}
	}()
	if err := manager.Targets.Send([]sessiontypes.RelaySessionTarget{{SessionID: id}}); err != nil {
		t.Fatal(err)
	}

	runtime := runtimeFeedView(id, 1, "digest-1")
	call := core.OpaqueToolCallFromValue(json.RawMessage(`{"toolCallId":"send","title":"mj-agents.send_message","status":"completed","rawInput":{"session_id":"bbbbbbbb"}}`))
	m := feedProjection(id, 1, "digest-1").Header
	m.Transcript = []*core.TranscriptItem{{StableID: "tool:send", Position: 1, LastChangedAtMs: 1,
		Body: core.TranscriptBodyTool{Call: call}}}
	raw := sessionTailForTest(m)
	named := func(name string) wiretypes.SessionTail {
		records := core.NewStateState()
		recipient := feedRecord("bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", core.SessionStateRunning)
		recipient.SessionTitleOverride = &name
		records.Sessions.Insert(recipient.ID, recipient)
		return namedTail(*raw, &records)
	}
	tail := named("First")
	feed := spawnScriptedFeed(t, func(_ context.Context, _ string) (storedProjection, error) {
		loaded := tail
		return &loaded, nil
	})
	publish := func(revision uint64) {
		t.Helper()
		snapshot := feedSnapshot(revision, []wiretypes.RuntimeSessionView{runtime}, nil)
		// The first poll loads the subscribed tail lazily.
		if revision > 1 {
			snapshot.Transcripts.Insert(id, tail)
		}
		feed.nextPoll(t).answer(snapshot, nil)
		if err := manager.Publisher.Publish(ctx, id, nextSessionUpdate(t, &feed.feed)); err != nil {
			t.Fatal(err)
		}
	}
	publish(1)
	handle, err := manager.Control.WaitForSessionReady(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	active := chat.ActiveChatOpen(handle.Client(), "bundle", nil, manager.Control.Client(), chat.SessionHeaderIdentity{}, "", chat.NewNotices())
	defer active.Close()
	check := func(view client.ManagedSessionView, name string, queued int, revision uint64) {
		t.Helper()
		if view.TailRevision != revision {
			t.Fatalf("tail revision = %d, want %d", view.TailRevision, revision)
		}
		m := view.Snapshot.Materialized
		summary := m.Transcript[0].Body.(core.TranscriptBodyTool).Presentation.Summary
		if summary != "mj_send_message "+name || len(m.QueuedPrompts) != queued {
			t.Fatalf("got %q with %d queued, want recipient %s with %d queued", summary, len(m.QueuedPrompts), name, queued)
		}
		for {
			buffer := uv.NewBuffer(90, 24)
			active.DrawIn(chat.NewFrame(buffer), chat.ChatRegions{Transcript: buffer.Bounds(), Overlay: buffer.Bounds()}, false, true, false)
			if strings.Contains(buffer.String(), summary) {
				break
			}
			if ctx.Err() != nil {
				t.Fatalf("open chat missed %q: %s", summary, buffer.String())
			}
			chat.ActiveChatPump(ctx, active)
		}
	}
	changed := func(name string, queued int, revision uint64) {
		t.Helper()
		view, err := handle.Changed(ctx)
		if err != nil {
			t.Fatalf("waiting for %s: %v", name, err)
		}
		check(view, name, queued, revision)
	}
	check(handle.CurrentView(), "First", 0, 1)
	tail = named("Second")
	publish(2)
	changed("Second", 0, 2)

	// Let both publications reach the actor before consuming the watch.
	observer := handle.Clone()
	tail = named("Third")
	publish(3)
	tail.Header.QueuedPrompts = []core.MaterializedQueuedPrompt{{CommandID: "queued", Kind: core.QueuedCommandKindPrompt{}, Content: []any{}}}
	publish(4)
	for len(observer.CurrentView().Snapshot.Materialized.QueuedPrompts) == 0 {
		if _, err := observer.Changed(ctx); err != nil {
			t.Fatal(err)
		}
	}
	changed("Third", 1, 3)
	tail.Header.QueuedPrompts = nil
	publish(5)
	changed("Third", 0, 3)
}

func rawChunkText(item *core.TranscriptItem) string {
	agent, ok := item.Body.(core.TranscriptBodyAgent)
	if !ok {
		return ""
	}
	var text strings.Builder
	for _, chunk := range agent.Chunks {
		text.Write(chunk)
	}
	return text.String()
}

func storedResult(projection storedProjection) async.Result[storedProjection] {
	return async.Result[storedProjection]{Value: projection}
}

// Hard-won: 372572b0: a normal stopped-daemon missing daemon.json was reported as a runtime file error.
func TestAStoppedDaemonIsReportedAsStoppedNotAsAFileError(t *testing.T) {
	stopped := fmt.Errorf("connect: %w", client.DaemonNotRunning{MetadataPath: "/data/daemon.json"})
	if got, want := refreshFailureNotice(stopped), "Mjolnir daemon is stopped; sessions refresh when it starts again."; got != want {
		t.Fatalf("notice = %q", got)
	}
	if got, want := refreshFailureNotice(errors.New("unexpected end of file")), "Could not refresh sessions: unexpected end of file"; got != want {
		t.Fatalf("notice = %q", got)
	}
}

// The poller used to re-read and re-deserialise every live session's whole
// transcript on every runtime snapshot, then compare ordinals to discover
// that nothing had moved. On a real session that is 28,066 rows and
// 635 MiB, per poll. The comparison has to happen before the read.
// Hard-won: 8ba5512a: every unchanged poll reread a large transcript and delayed the prompt
func TestAnUnchangedSessionIsRecognisedWithoutReadingItsTranscript(t *testing.T) {
	runtime := runtimeView("session-1", 42, "digest-42")
	published := publishedViewOf(&runtime)

	if !published.matches(&runtime) {
		t.Fatal("an identical snapshot was treated as a change, so it would be re-read")
	}

	// Config can change attention without changing any worker projection fact.
	repair := runtime
	repair.Attention = core.SessionAttentionFailed
	if published.matches(&repair) {
		t.Fatal("an attention change was skipped as unchanged")
	}

	// Anything a viewer would notice has to defeat the skip.
	advanced := runtimeView("session-1", 43, "digest-43")
	if published.matches(&advanced) {
		t.Fatal("a moved projection was mistaken for an unchanged one")
	}

	// A digest change at the same ordinal is a rewritten projection, not a
	// quiet one: the convergence path exists precisely for this.
	rewritten := runtimeView("session-1", 42, "digest-other")
	if published.matches(&rewritten) {
		t.Fatal("a rewritten projection at the same ordinal was skipped")
	}

	// The transcript can stand still while the agent starts a turn, and a
	// viewer has to see that.
	busy := runtimeView("session-1", 42, "digest-42")
	busy.Connected = false
	if published.matches(&busy) {
		t.Fatal("a disconnect was skipped as unchanged")
	}
}

// Hard-won: 17824a09: Luna found a lifecycle rollback race that falsely reported projection corruption
func TestProjectionRollbackRaceRetriesBeforeReportingIntegrityFailure(t *testing.T) {
	mismatch := projectionMismatch{
		publishedOrdinal: 39,
		publishedDigest:  "published",
		durableOrdinal:   36,
		durableDigest:    "durable",
	}
	var convergence projectionConvergence

	for range projectionConvergenceRetries {
		if !convergence.shouldRetry("session-1", mismatch) {
			t.Fatal("a mismatch within the window was not retried")
		}
	}
	if convergence.shouldRetry("session-1", mismatch) {
		t.Fatal("a persistent mismatch must still become an integrity error")
	}

	convergence.converged("session-1")
	if len(convergence.attempts) != 0 {
		t.Fatalf("attempts = %v", convergence.attempts)
	}
}

func TestAChangedProjectionMismatchGetsItsOwnConvergenceWindow(t *testing.T) {
	var convergence projectionConvergence
	staleLineage := projectionMismatch{
		publishedOrdinal: 39,
		publishedDigest:  "old-lineage",
		durableOrdinal:   36,
		durableDigest:    "checkpoint",
	}
	for range int(projectionConvergenceRetries) + 1 {
		convergence.shouldRetry("session-1", staleLineage)
	}
	equalFrontierDifferentLineage := projectionMismatch{
		publishedOrdinal: 39,
		publishedDigest:  "old-lineage",
		durableOrdinal:   39,
		durableDigest:    "new-lineage",
	}

	if !convergence.shouldRetry("session-1", equalFrontierDifferentLineage) {
		t.Fatal("a changed mismatch did not get its own window")
	}
}
