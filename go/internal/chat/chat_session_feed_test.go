package chat

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"runtime/pprof"
	"slices"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/transcript"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

func feedTestChat(t *testing.T, session *core.MaterializedSession) (client.ReplacementSessionTestFixture, *ActiveChat) {
	t.Helper()
	fixture := client.NewReplacementSessionTestFixture(session.SessionID, 12)
	fixture.ReplacementView.SendReplace(managedView(*session))
	handle, err := fixture.Control.Session(context.Background(), session.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	return fixture, activeOpenChat(t, handle, nil, fixture.Control, SessionHeaderIdentity{}, "")
}

// Hard-won: 2b229f70: opening a large session blocked the dashboard for seconds.
//
// The preparation, which runs off the event loop, converts the transcript.
// Opening shows those very entries, all of them, at the reader's saved place.
func TestOpeningALongSessionConvertsNothingOnTheEventLoop(t *testing.T) {
	session := longMaterializedSession(512)
	fixture := client.NewReplacementSessionTestFixture(session.SessionID, 12)
	fixture.ReplacementView.SendReplace(managedView(*session))
	handle, err := fixture.Control.Session(context.Background(), session.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	prepared := ActiveChatPrepareWithPersistence(handle, "bundle-1", nil, fixture.Control, SessionHeaderIdentity{}, "", NewNotices(), nil)
	for index := range prepared.entries {
		prepared.entries[index].Text = fmt.Sprintf("prepared %d", index)
	}
	active := prepared.Open()
	t.Cleanup(active.Close)
	saved := SavedTranscriptAnchor{Kind: SavedTranscriptAnchorEntry, StartSeq: session.Transcript[100].Position}
	active.RestoreTranscriptPosition(TranscriptPosition{anchor: saved})
	if active.entries.Len() != 512 || active.latestSeq != session.AppliedEventOrdinal {
		t.Fatalf("%d entries at read position %d", active.entries.Len(), active.latestSeq)
	}
	for index := range 512 {
		if got := active.entries.At(index).Text; got != fmt.Sprintf("prepared %d", index) {
			t.Fatalf("opening converted item %d again: %q", index, got)
		}
	}
	drawnTranscript(active.ChatState, 60, 24)
	place := func() string {
		anchor, ok := active.anchor.(TranscriptAnchorRow)
		if !ok {
			t.Fatalf("anchor %#v", active.anchor)
		}
		return *active.entries.At(anchor.Entry).StableID
	}
	opened := place()
	if opened != session.Transcript[100].StableID {
		t.Fatalf("opened on %s", opened)
	}
	active.applySessionView(<-active.feed.views)
	drawnTranscript(active.ChatState, 60, 24)
	if active.entries.Len() != 512 || active.latestSeq != session.AppliedEventOrdinal || place() != opened {
		t.Fatalf("the first view left %d entries at read position %d, reading %s, was %s",
			active.entries.Len(), active.latestSeq, place(), opened)
	}
}

// The read position is what a read receipt saves, so it must never pass a
// reply that is not on screen, however fast views arrive. A view that keeps
// changing must still arrive.
func TestTheReadPositionAndTheTranscriptAdvanceTogetherUnderABurst(t *testing.T) {
	const views = 400
	opened := longMaterializedSession(512)
	version := func(ordinal uint64) string { return fmt.Sprintf("version %d", ordinal) }
	fixture, active := feedTestChat(t, opened)
	active.setAnchor(TranscriptAnchorRow{Entry: 300, Row: 0})
	top := *active.entries.At(300).StableID
	drawnTranscript(active.ChatState, 60, 24)
	geometry := transcriptScrollbarGeometry(t, active.ChatState)
	scrollbarMouse(active.ChatState, tea.MouseClickMsg{}, geometry.Thumb.Min.X, geometry.Thumb.Min.Y)
	first, last := opened.AppliedEventOrdinal, opened.AppliedEventOrdinal+views
	go func() {
		current := opened
		for ordinal := first + 1; ordinal <= last; ordinal++ {
			next := *current
			next.Transcript = slices.Clone(current.Transcript)
			for _, index := range []int{5, 200, 511} {
				item := current.Transcript[index]
				next.Transcript[index] = agentMessageItem(item.StableID, item.Position, version(ordinal))
			}
			next.AppliedEventOrdinal = ordinal
			fixture.ReplacementView.SendReplace(managedView(next))
			current = &next
			if ordinal%16 == 0 {
				time.Sleep(time.Millisecond)
			}
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	applied := map[uint64]struct{}{}
	for active.latestSeq != last {
		ActiveChatPump(ctx, active)
		if ctx.Err() != nil {
			t.Fatalf("stopped at %d of %d", active.latestSeq, last)
		}
		if active.latestSeq == first {
			continue
		}
		applied[active.latestSeq] = struct{}{}
		for _, index := range []int{5, 200, 511} {
			if got := active.entries.At(index).Text; got != version(active.latestSeq) {
				t.Fatalf("read position %d, but item %d shows %q", active.latestSeq, index, got)
			}
		}
		anchor, ok := active.anchor.(TranscriptAnchorRow)
		if !ok || *active.entries.At(anchor.Entry).StableID != top || !active.TranscriptScrollbarDragging() {
			t.Fatalf("anchor %#v, dragging %v", active.anchor, active.TranscriptScrollbarDragging())
		}
		drawnTranscript(active.ChatState, 60, 24)
		if got := transcriptScrollbarGeometry(t, active.ChatState); got != geometry {
			t.Fatalf("the held thumb moved: %+v, was %+v", got, geometry)
		}
	}
	t.Logf("%d of %d views applied", len(applied), views)
}

// A session keeps only its newest view, but the last one before its actor
// stops must still be shown.
func TestAViewBeingConvertedIsShownBeforeTheFeedCloses(t *testing.T) {
	session := longMaterializedSession(512)
	fixture, active := feedTestChat(t, session)
	next := cloneMaterializedSession(session)
	next.Transcript = append(next.Transcript, agentMessageItem("agent:last", 600, "the last reply"))
	next.AppliedEventOrdinal++
	handle, err := fixture.Control.Session(context.Background(), session.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	active.feed.stop()
	active.feed = followSession(client.NewSessionHandle(&closingSession{SessionHandleBackend: delayedBackend(handle), view: managedView(*next)}), active.entries)
	active.sessionRetiring = true
	activePumpUntil(t, active, 5*time.Second, func() bool { return !active.sessionOpen }, "the feed never closed")
	if active.latestSeq != next.AppliedEventOrdinal || active.entries.At(active.entries.Len()-1).Text != "the last reply" {
		t.Fatalf("position %d, want %d", active.latestSeq, next.AppliedEventOrdinal)
	}
}

func delayedBackend(handle client.SessionHandle) client.SessionHandleBackend {
	return &delayedNativeSession{delegate: handle}
}

// closingSession delivers one more view and then its feed closes.
type closingSession struct {
	client.SessionHandleBackend
	view client.ManagedSessionView
	sent bool
}

func (s *closingSession) CloneBox() client.SessionHandleBackend { return s }

func (s *closingSession) Changed(context.Context) (client.ManagedSessionView, error) {
	if s.sent {
		return client.ManagedSessionView{}, errors.New("session manager stopped")
	}
	s.sent = true
	return s.view, nil
}

func feedGoroutines() int {
	var profile bytes.Buffer
	if err := pprof.Lookup("goroutine").WriteTo(&profile, 2); err != nil {
		panic(err)
	}
	count := 0
	for _, stack := range strings.Split(profile.String(), "\n\n") {
		if strings.Contains(stack, "chat.followSession") || strings.Contains(stack, "chat.runChatRemoteWorker") {
			count++
		}
	}
	return count
}

func TestAClosedChatLeavesNoWorkersWhateverTheyWereDoing(t *testing.T) {
	before, rebuilt := feedGoroutines(), longMaterializedSession(512)
	session := longMaterializedSession(512)
	for round := range 12 {
		fixture, active := feedTestChat(t, session)
		if round%2 == 0 {
			// Idle feeds wait for a change; the others hold a view or convert.
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Millisecond)
			ActiveChatPump(ctx, active)
			cancel()
		}
		next := *session
		next.Transcript = rebuilt.Transcript
		next.AppliedEventOrdinal++
		fixture.ReplacementView.SendReplace(managedView(next))
		active.Close()
		// The reader can switch away before a prepared chat opens.
		handle, err := fixture.Control.Session(context.Background(), session.SessionID)
		if err != nil {
			t.Fatal(err)
		}
		ActiveChatPrepareWithPersistence(handle, "bundle-1", nil, fixture.Control, SessionHeaderIdentity{}, "", NewNotices(), nil)
	}
	deadline := time.Now().Add(5 * time.Second)
	for feedGoroutines() > before {
		if time.Now().After(deadline) {
			t.Fatalf("%d workers remain, %d before", feedGoroutines(), before)
		}
		time.Sleep(time.Millisecond)
	}
}

// A diff summary is computed beside the feed, so it can finish while a view is
// being converted, and a reconnect rebuilds every item with the same content.
func TestADiffSummaryThatFinishesDuringAConversionStays(t *testing.T) {
	build := func(version string) *core.MaterializedSession {
		session := core.MaterializedSessionEmpty("summaries")
		session.Transcript = []*core.TranscriptItem{stallEdit(1), agentMessageItem("agent:2", 2, version)}
		session.AppliedEventOrdinal = 2
		return &session
	}
	session := build("one")
	fixture, active := feedTestChat(t, session)
	active.applySessionView(<-active.feed.views)
	rebuilt := build("two")
	rebuilt.AppliedEventOrdinal = 3
	fixture.ReplacementView.SendReplace(managedView(*rebuilt))
	next := <-active.feed.views
	for next.view.Snapshot.Materialized.AppliedEventOrdinal != 3 {
		next = <-active.feed.views
	}
	want, ok := transcript.MaterializedToolDiffstats(session.Transcript[0])
	if !ok || slices.Equal(next.entries[0].ToolDiffstats, want) {
		t.Fatalf("the fixture has no summary to compute: %v", want)
	}
	active.applyDiffstats(session.Transcript[0], want, nil)
	active.applySessionView(next)
	if got := active.entries.At(0).ToolDiffstats; !slices.Equal(got, want) {
		t.Fatalf("summary %v, want %v", got, want)
	}
	if active.entries.At(1).Text != "two" {
		t.Fatalf("text %q", active.entries.At(1).Text)
	}
}

func stallEdit(position uint64) *core.TranscriptItem {
	return fixtureItem(position, fmt.Sprintf("tool:%d", position), core.TranscriptBodyTool{Call: core.OpaqueToolCallFromValue(
		[]byte(`{"toolCallId":"1","title":"edit","kind":"edit","status":"completed","content":[{"type":"diff","path":"/w/f.go","oldText":"a\nb\n","newText":"a\nc\nd\n"}]}`))})
}

// A conversion that fails must not take the chat down or mark what it could
// not show as read.
func TestAFailedConversionKeepsTheTranscriptAndTheReadPosition(t *testing.T) {
	session := longMaterializedSession(20)
	fixture, active := feedTestChat(t, session)
	broken := cloneMaterializedSession(session)
	// A message row whose event is no message: its conversion panics.
	broken.Transcript = append(broken.Transcript, &core.TranscriptItem{Body: core.TranscriptBodyMessage{Event: &core.MailboxEvent{}}})
	broken.AppliedEventOrdinal++
	view := managedView(*session)
	view.Snapshot.Materialized = *broken
	fixture.ReplacementView.SendReplace(view)
	activePumpUntil(t, active, 5*time.Second, func() bool {
		notice, ok := active.Notice()
		return ok && strings.Contains(notice, "transcript projection failed")
	}, "the failure was not reported")
	if active.latestSeq != session.AppliedEventOrdinal || active.entries.Len() != 20 {
		t.Fatalf("position %d, entries %d", active.latestSeq, active.entries.Len())
	}
	session.AppliedEventOrdinal += 2
	session.Transcript = append(slices.Clone(session.Transcript), agentMessageItem("agent:21", 21, "recovered"))
	fixture.ReplacementView.SendReplace(managedView(*session))
	activePumpUntil(t, active, 5*time.Second, func() bool { return active.latestSeq == session.AppliedEventOrdinal }, "the feed stopped")
}

// Handing a composer back is no sign that a closed feed is open again.
func TestAdoptingAComposerDoesNotReopenAClosedFeed(t *testing.T) {
	_, active := feedTestChat(t, longMaterializedSession(20))
	active.sessionRetiring = true
	active.applySessionView(preparedView{err: errors.New("session manager stopped")})
	active.AdoptLiveComposer(*active.TakeLiveComposer())
	if active.SessionFeedOpen() {
		t.Fatal("the closed feed counts as open")
	}
}

// After a reconnect the last shown view is still the old actor's until the new
// feed delivers. A composer handed back in between must not repeat what that
// view said about the connection.
func TestAComposerAdoptedAfterAReconnectLeavesTheConnectionAlone(t *testing.T) {
	session := longMaterializedSession(20)
	session.QueuedPrompts = []core.MaterializedQueuedPrompt{{
		CommandID: "queued", Content: []any{map[string]any{"type": "text", "text": "later"}},
	}}
	fixture, active := feedTestChat(t, session)
	lost := managedView(*session)
	lost.Error = &wiretypes.ViewError{Kind: wiretypes.ViewErrorKindUnreachable, Message: "old actor"}
	for _, shown := range []client.ManagedSessionView{managedView(*session), lost} {
		active.applySessionView(preparedView{view: shown})
		active.applySessionView(preparedView{err: errors.New("session manager stopped")})
		handle, err := fixture.Control.Session(context.Background(), session.SessionID)
		if err != nil {
			t.Fatal(err)
		}
		active.finishSessionReconnect(handle, nil)
		connection := active.activityConnection
		active.AdoptLiveComposer(*active.TakeLiveComposer())
		if active.activityConnection != connection || active.connectionFeedback != nil {
			t.Fatalf("connection %v, was %v; notice %v", active.activityConnection, connection, active.connectionFeedback)
		}
		if len(active.queuedPrompts) != 1 {
			t.Fatalf("queue %v", active.queuedPrompts)
		}
		// The new feed's first view says how the connection is.
		activePumpUntil(t, active, 5*time.Second, func() bool { return active.activityConnection == client.RelayConnected }, "the new feed delivered nothing")
	}
}

// A recipient rename changes the published summary without advancing the
// sender's journal, even when the same view also updates its queue.
func TestOpenChatShowsRenamedMessageRecipient(t *testing.T) {
	full := toolDetailProjection(t, "sender", 1)
	full.Transcript[0].Body = core.TranscriptBodyTool{Call: core.OpaqueToolCallFromValue([]byte(`{
		"toolCallId":"1","title":"mj-agents.send_message","status":"completed",
		"rawInput":{"session_id":"0e37f2940123","message":"please review"},
		"rawOutput":{"session_title":"Original"}
	}`))}
	compact := activeCloneSession(full)
	trimDetailProjection(t, &compact)
	named := func(session core.MaterializedSession, name string) core.MaterializedSession {
		session = activeCloneSession(session)
		session.Transcript[0] = transcript.WithMessageNames(session.Transcript[0], func(string, int) string { return name })
		return session
	}
	opened := named(compact, "First")
	fixture, active := feedTestChat(t, &opened)
	active.applySessionView(<-active.feed.views)
	chat := active.ChatState
	check := func(name string) {
		t.Helper()
		rows := drawnTranscript(chat, 90, 24)
		if !activeAnyLineContains(rows, "mj_send_message "+name) {
			t.Fatalf("expected recipient %s in %q", name, rows)
		}
	}
	check("First")
	clickToolDetail(t, chat, 1)
	request := activePopToolDetailRequest(t, chat)
	revision, ok := entryToolDetailRevision(&request)
	if !ok {
		t.Fatal("missing detail revision")
	}
	entry := client.ToolDetailChatEntry(request.Source.Item, request.Seq, full.Transcript[0].Body)
	chat.applyToolDetail(chat.toolDetailGeneration, *request.StableID, revision, &entry, nil)
	check("First")

	renamed := named(compact, "Second")
	renamed.QueuedPrompts = []core.MaterializedQueuedPrompt{{
		CommandID: "queued", Content: []any{map[string]any{"type": "text", "text": "later"}},
	}}
	publish := func(session core.MaterializedSession) {
		view := managedView(session)
		view.TailRevision = 1
		fixture.ReplacementView.SendReplace(view)
		// The feed may still have a duplicate opening view in flight.
		for len(active.applied.Snapshot.Materialized.QueuedPrompts) != len(session.QueuedPrompts) {
			active.applySessionView(<-active.feed.views)
		}
	}
	publish(renamed)
	if len(chat.pendingToolDetailRequests) != 0 {
		t.Fatal("rename requested stored detail again")
	}
	check("Second")
	if !activeAnyLineContains(drawnTranscript(chat, 90, 24), "please review") {
		t.Fatal("rename lost the expanded message")
	}
	clickToolDetail(t, chat, 1)
	check("Second")

	beforeQueue := chat.entries.Revision()
	renamed.QueuedPrompts = nil
	publish(renamed)
	if got := chat.entries.Revision(); got != beforeQueue {
		t.Fatalf("queue-only update changed entry revision from %d to %d", beforeQueue, got)
	}
}
