package daemon

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

func TestBrowserRejectedWarmupRetriesPublishedNames(t *testing.T) {
	const sender = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const recipient = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	records := core.NewStateState()
	records.EnvironmentOwners.Insert(sender, sender)
	records.Sessions.Insert(sender, feedRecord(sender, core.SessionStateRunning))
	owner := newRuntimeStateOwner(controller.Controller{Config: core.DefaultConfig(), State: records}, nil)
	tail := messageTailForTest(sender, `{"session_id":"`+recipient+`"}`)
	owner.transcripts.Insert(sender, tail)
	state := &RuntimeState{ownerField: async.NewMutex(owner), revisions: newRuntimeRevisions(0)}
	initLocked(&state.browser, defaultBrowserState())
	gen, release := state.acquireBrowserConversations()
	defer release()

	results, completed := async.NewMpsc[conversationProjectionResult](1)
	dispatcher := newConversationProjectionDispatcher(results, projectionShutdown(t))
	dispatcher.clear(gen)
	stale := tail
	stale.Header.AppliedEventDigest = "stale"
	dispatcher.enqueue(&stale)
	_, rejected, view, ok := dispatcher.finish(nextConversationProjection(t, completed, "warmup"), true)
	if !ok || !state.installBrowserConversation(sender, rejected, view, gen) {
		t.Fatal("stale warmup did not request a retry")
	}

	var raw wiretypes.RuntimeProjection
	raw.Transcripts.Insert(sender, tail)
	var history runtimeHistory
	for _, name := range []string{"Live recipient", "Renamed", "recorded"} {
		record := feedRecord(recipient, core.SessionStateRunning)
		record.Title = name
		raw.Records.Insert(recipient, record)
		previous := history.full.Transcripts.GetShared(sender)
		publishMessageTails(&history, raw)
		latest := history.full.Transcripts.Index(sender)
		if previous == nil {
			dispatcher.retryAfterRejection(sender, rejected, latest)
		} else {
			dispatcher.enqueuePublication(previous, latest)
		}
		_, key, view, ok := dispatcher.finish(nextConversationProjection(t, completed, name), true)
		if !ok || key != conversationProjectionKeyOf(&tail.Header) || state.installBrowserConversation(sender, key, view, gen) {
			t.Fatalf("unexpected projection for %q: %+v", name, key)
		}
		checkBrowserSend(t, state, sender, name)
		feedWithOwner(state, func(owner *runtimeStateOwner) {
			item := owner.transcripts.Index(sender).Materialized().Transcript[0]
			if got := item.Body.(core.TranscriptBodyTool).Presentation.Summary; got != "mj_send_message recorded" {
				t.Errorf("publication %q changed raw summary to %q", name, got)
			}
		})
	}
}

func TestBrowserToolDisplayControlsProjection(t *testing.T) {
	id := "session"
	records := core.NewStateState()
	records.EnvironmentOwners.Insert(id, id)
	records.Sessions.Insert(id, feedRecord(id, core.SessionStateRunning))
	state := testRuntimeStateHolding(t, records)
	materialized := core.MaterializedSessionEmpty(id)
	materialized.AppliedEventOrdinal = 3
	materialized.Transcript = []*core.TranscriptItem{
		{
			StableID:        "thought:1",
			Position:        1,
			CreatedAtMs:     1,
			LastChangedAtMs: 1,
			Body: core.TranscriptBodyThought{
				Chunks: []json.RawMessage{json.RawMessage(`{"content":{"type":"text","text":"thinking"}}`)},
			},
		},
		{
			StableID:        "tool:1",
			Position:        2,
			CreatedAtMs:     2,
			LastChangedAtMs: 2,
			Body: core.TranscriptBodyTool{
				Call: core.OpaqueToolCallFromValue(json.RawMessage(
					`{"toolCallId":"tool-1","title":"Bash","status":"completed","kind":"execute","rawInput":{"command":"printf one"},"content":[{"type":"content","content":{"type":"text","text":"one"}}]}`)),
			},
		},
		{
			StableID:        "tool:2",
			Position:        3,
			CreatedAtMs:     3,
			LastChangedAtMs: 3,
			Body: core.TranscriptBodyTool{
				Call: core.OpaqueToolCallFromValue(json.RawMessage(
					`{"toolCallId":"tool-2","title":"Bash","status":"completed","kind":"execute","rawInput":{"command":"printf two"},"content":[{"type":"content","content":{"type":"text","text":"two"}}]}`)),
			},
		},
	}
	feedWithOwner(state, func(owner *runtimeStateOwner) {
		owner.transcripts.Insert(id, wiretypes.SessionTailOf(&materialized, &core.ProjectionWindow{}, 20))
	})

	grouped, err := state.projectBrowserConversation(t.Context(), t.Context(), id)
	if err != nil || grouped == nil {
		t.Fatalf("grouped projection: %v %v", grouped, err)
	}
	// Grouped tools stay one row each, with their own stable IDs, for the
	// browser to draw as one list; only inline rows carry a title and preview.
	if len(grouped.Entries) != 3 || grouped.Entries[0].Role != "thought" {
		t.Fatalf("grouped has %d entries, want a thought and two tools", len(grouped.Entries))
	}
	for i, tool := range grouped.Entries[1:] {
		want := materialized.Transcript[i+1].StableID
		if tool.Role != "tool" || tool.StableID == nil || *tool.StableID != want || tool.ToolTitle != "" || tool.ToolPreview != nil {
			t.Fatalf("grouped tool %s = %+v", want, *tool)
		}
	}

	revision, changed := state.setBrowserToolDisplay(client.BrowserToolDisplay{Layout: core.ToolOutputInline, OutputLines: 5})
	if !changed || revision == 0 {
		t.Fatalf("display change = (%d, %v)", revision, changed)
	}
	inline, err := state.projectBrowserConversation(t.Context(), t.Context(), id)
	if err != nil || inline == nil {
		t.Fatalf("inline projection: %v %v", inline, err)
	}
	if len(inline.Entries) != 3 || inline.Entries[0].Role != "thought" {
		t.Fatalf("inline entries = %+v", inline.Entries)
	}
	tool := inline.Entries[1]
	if tool.Role != "tool" || tool.ToolTitle != "printf one" || tool.ToolPreview == nil ||
		len(tool.ToolPreview.Head) != 1 || tool.ToolPreview.Head[0].Text != "one" {
		t.Fatalf("inline tool = %+v", tool)
	}

	// A result from the previous display revision is rejected once the display
	// changes, so an in-flight grouped render cannot replace inline rows.
	gen, release := state.acquireBrowserConversations()
	defer release()
	key := conversationProjectionKeyOf(&materialized)
	key.display = revision
	if state.installBrowserConversation(id, key, *inline, gen) {
		t.Fatal("inline install requested retry")
	}
	nextRevision, changed := state.setBrowserToolDisplay(client.BrowserToolDisplay{Layout: core.ToolOutputGrouped, OutputLines: 5})
	if !changed || nextRevision <= revision {
		t.Fatalf("second display change = (%d, %v)", nextRevision, changed)
	}
	if !state.installBrowserConversation(id, key, *inline, gen) {
		t.Fatal("stale display result was accepted")
	}
	groupedKey := conversationProjectionKeyOf(&materialized)
	groupedKey.display = nextRevision
	if state.installBrowserConversation(id, groupedKey, *grouped, gen) {
		t.Fatal("grouped install requested retry")
	}
}

// A session's preview is made from its conversation's projection, which keeps
// a long line unclipped for each reader to clip. The preview clips it before
// trimming it, so a line that starts or ends with spaces at the cut still
// shows that it is clipped. A message's lines are never clipped, there as in
// the conversation.
func TestASessionPreviewClipsALongLineBeforeTrimmingIt(t *testing.T) {
	agent := core.ChatEntryPlain(1, core.ChatRoleAgent, "first\n    "+strings.Repeat("y", 5_000)+"\n"+strings.Repeat("z", client.BrowserLineBytes)+"     tail")
	entry := client.BrowserEntry(&agent)
	message := strings.Repeat(" ", client.BrowserLineBytes) + "the message"
	whole := client.BrowserTranscriptEntry{Role: "message", Label: "Message from Peer", Lines: []string{message}, WholeLines: true}
	preview := conversationPreviewOf(conversationProjectionKey{ordinal: 1}, &client.WebBrowserTranscript{Entries: []*client.BrowserTranscriptEntry{&entry, &whole}})
	if len(preview.lines) != 4 || preview.lines[0] != "Agent: first" {
		t.Fatalf("preview %q", preview.lines)
	}
	for _, line := range preview.lines[1:3] {
		if !strings.HasSuffix(line, "… [truncated]") || len(line) > client.BrowserLineBytes {
			t.Errorf("preview line of %d bytes ends %q", len(line), line[len(line)-20:])
		}
	}
	if preview.lines[3] != "Message from Peer: the message" {
		t.Errorf("message preview %q", preview.lines[3])
	}
	// A reader of another language sees the marker in theirs, as the
	// conversation shows it, and the message still whole.
	spanish := client.PreviewLines(preview.entries, l10n.For("es"))
	for i, line := range spanish[1:3] {
		if !strings.HasSuffix(line, "… [truncado]") || len(line) > client.BrowserLineBytes {
			t.Errorf("Spanish preview line %d of %d bytes ends %q", i+1, len(line), line[max(0, len(line)-20):])
		}
	}
	if spanish[3] != preview.lines[3] {
		t.Errorf("Spanish message preview %q", spanish[3])
	}
}

func checkBrowserSend(t *testing.T, state *RuntimeState, id, name string) *client.WebBrowserTranscript {
	t.Helper()
	got, err := state.projectBrowserConversation(t.Context(), t.Context(), id)
	if err != nil || got == nil {
		t.Fatalf("browser read: %v %v", got, err)
	}
	if name != "" && len(got.Entries) != 1 {
		t.Fatalf("got %d rows, want one send", len(got.Entries))
	}
	if name != "" && (len(got.Entries[0].Lines) == 0 || got.Entries[0].Lines[0] != "mj_send_message "+name) {
		t.Fatalf("want current recipient %q, got %+v", name, got.Entries[0].Lines)
	}
	return got
}

func TestBrowserSendPresentationKey(t *testing.T) {
	if isolateRuntimeFeedTest(t, daemonTestsModule) {
		return
	}
	const id = "session"
	records := core.NewStateState()
	records.EnvironmentOwners.Insert(id, id)
	records.Sessions.Insert(id, feedRecord(id, core.SessionStateRunning))
	state := testRuntimeStateHolding(t, records)
	gen, release := state.acquireBrowserConversations()
	defer release()
	results, completed := async.NewMpsc[conversationProjectionResult](1)
	dispatcher := newConversationProjectionDispatcher(results, projectionShutdown(t))
	dispatcher.clear(gen)
	var previous *wiretypes.SessionTail
	project := func(ordinal uint64, status, name string, wantResetThrough uint64) string {
		t.Helper()
		m := core.MaterializedSessionEmpty(id)
		m.AppliedEventOrdinal = ordinal
		if name != "" {
			output := "null"
			if status == "completed" {
				output = `{"session_id":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","status":"accepted","via":"mailbox"}`
			}
			call := core.OpaqueToolCallFromValue(json.RawMessage(`{"toolCallId":"send","title":"mj-agents.send_message","status":"` + status + `","rawInput":{"session_id":"bbbbbbbb"},"rawOutput":` + output + `}`))
			p := &core.ToolCallPresentation{Summary: "mj_send_message bbbbbbbb", SummaryVersion: 18, SourceKind: core.ToolSummarySourceKindRawInput}
			m.Transcript = []*core.TranscriptItem{{StableID: "tool:send", Position: 1, LastChangedAtMs: int64(ordinal), Body: core.TranscriptBodyTool{Call: call, Presentation: p}}}
		}
		tail := sessionTailForTest(m)
		feedWithOwner(state, func(owner *runtimeStateOwner) { owner.transcripts.Insert(id, *tail) })
		recipient := feedRecord("bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", core.SessionStateRunning)
		recipient.SessionTitleOverride = new(name)
		records.Sessions.Insert(recipient.ID, recipient)
		published := namedTail(*tail, &records)
		dispatcher.enqueuePublication(previous, &published)
		previous = &published
		_, key, view, ok := dispatcher.finish(nextConversationProjection(t, completed, status), true)
		if !ok || state.installBrowserConversation(id, key, view, gen) {
			t.Fatal("projection rejected")
		}
		got := checkBrowserSend(t, state, id, name)
		if got.ResetThroughSeq != wantResetThrough {
			t.Errorf("ordinal %d (%q): ResetThroughSeq = %d, want %d", ordinal, name, got.ResetThroughSeq, wantResetThrough)
		}
		return got.PresentationKey
	}
	before := project(1, "", "", 1)
	send := project(2, "in_progress", "bbbbbbbb", 1)
	result := project(3, "completed", "Investigate CI", 1)
	if send != before || result != send {
		t.Errorf("ordinary send and result changed presentation key: %q -> %q -> %q", before, send, result)
	}

	renamed := project(3, "completed", "Fix CI", 3)
	if renamed == result {
		t.Error("same-ordinal rename retained presentation key")
	}
	queued := *previous
	queued.Header.QueuedPrompts = []core.MaterializedQueuedPrompt{{CommandID: "follow-up", Kind: core.QueuedCommandKindPrompt{}, Content: []any{}}}
	dispatcher.enqueuePublication(previous, &queued)
	if _, started := dispatcher.inFlight[id]; started {
		t.Fatal("queue-only update restarted the browser projection")
	}
	got, err := state.projectBrowserConversation(t.Context(), t.Context(), id)
	if err != nil || got == nil || got.PresentationKey != renamed {
		t.Fatalf("queue-only update did not preserve the renamed presentation: %v %v", got, err)
	}
	if got.ResetThroughSeq != 3 {
		t.Errorf("queue-only update: ResetThroughSeq = %d, want 3", got.ResetThroughSeq)
	}
	project(4, "completed", "Fix CI", 3)
}

func TestBrowserOneShotRecipientRename(t *testing.T) {
	const sender = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const recipient = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	records := core.NewStateState()
	records.EnvironmentOwners.Insert(sender, sender)
	records.Sessions.Insert(sender, feedRecord(sender, core.SessionStateRunning))
	record := feedRecord(recipient, core.SessionStateRunning)
	record.Title = "Original"
	records.Sessions.Insert(recipient, record)
	owner := newRuntimeStateOwner(controller.Controller{Config: core.DefaultConfig(), State: records}, nil)
	owner.transcripts.Insert(sender, messageTailForTest(sender, `{"session_id":"`+recipient+`"}`))
	state := &RuntimeState{ownerField: async.NewMutex(owner), revisions: newRuntimeRevisions(0)}
	initLocked(&state.browser, defaultBrowserState())

	// Keep every read in flight until all three have captured their inputs.
	held := make([]func(), maxConcurrentConversationProjections)
	for i := range held {
		release, err := state.browserProjectionPermits().acquire(t.Context(), false)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(release)
		held[i] = release
	}
	type result struct {
		view *client.WebBrowserTranscript
		err  error
	}
	var reads [3]chan result
	for i, wantFlights := range []int{1, 1, 2} {
		if i == 1 {
			state.revisions.publish()
		}
		if i == 2 {
			feedWithOwner(state, func(owner *runtimeStateOwner) {
				owner.editSessions(func(sessions *core.SnapshotMap[string, core.SessionRecord]) any {
					record.Title = "Renamed"
					sessions.Insert(recipient, record)
					return nil
				})
			})
		}
		reads[i] = make(chan result, 1)
		go func() {
			view, err := state.projectBrowserConversation(t.Context(), t.Context(), sender)
			reads[i] <- result{view, err}
		}()
		var flights int
		feedEventually(t, 2*time.Second, time.Millisecond, "browser reads registered", func() bool {
			waiters := 0
			state.browser.With(func(b *browserState) {
				flights = len(b.oneShots)
				for _, f := range b.oneShots {
					waiters += f.waiters
				}
			})
			return waiters == i+1
		})
		if flights != wantFlights {
			t.Errorf("%d readers joined %d flights, want %d", i+1, flights, wantFlights)
		}
	}
	for _, release := range held {
		release()
	}
	for i, name := range []string{"Original", "Original", "Renamed"} {
		got := <-reads[i]
		if got.err != nil || got.view == nil || len(got.view.Entries) != 1 || len(got.view.Entries[0].Lines) == 0 {
			t.Errorf("read %d: want recipient %q, got %+v, err %v", i+1, name, got.view, got.err)
		} else if line := got.view.Entries[0].Lines[0]; line != "mj_send_message "+name {
			t.Errorf("read %d: want recipient %q, got %q", i+1, name, line)
		}
	}
}
