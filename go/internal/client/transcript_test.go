// Port of the tests in mj-client/src/transcript.rs.

package client

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"
	"unsafe"

	"github.com/BrokkAi/acp-go/jsonvalue"
	"github.com/BrokkAi/acp-go/schema"
	acp "github.com/BrokkAi/acp-go/schema/unstable"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/review"
	"github.com/BrokkAi/mjolnir/go/internal/transcript"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// transcriptPretty is serde_json::to_string_pretty of a value whose JSON
// form is encoded.
func transcriptPretty(t *testing.T, encoded []byte) string {
	t.Helper()
	var out bytes.Buffer
	if err := json.Indent(&out, encoded, "", "  "); err != nil {
		t.Fatal(err)
	}
	return out.String()
}

func transcriptEncode(t *testing.T, v any) []byte {
	t.Helper()
	encoded, err := wiretypes.FeedMarshalJSON(v)
	if err != nil {
		t.Fatal(err)
	}
	return encoded
}

func transcriptItem(position uint64, body core.TranscriptBody) *core.TranscriptItem {
	return &core.TranscriptItem{
		StableID:        fmt.Sprintf("item-%d", position),
		Position:        position,
		CreatedAtMs:     1,
		LastChangedAtMs: 1,
		Body:            body,
	}
}

// transcriptMakeMut is Rust's Arc::make_mut on a transcript slot: the slot
// gets its own copy, so entries that still point at the old item do not see
// the change.
func transcriptMakeMut(slot **core.TranscriptItem) *core.TranscriptItem {
	copied := **slot
	*slot = &copied
	return &copied
}

func transcriptCall(t *testing.T, text string) core.OpaqueToolCall {
	t.Helper()
	return core.OpaqueToolCallFromValue(json.RawMessage(text))
}

func transcriptUserContent(text string) []json.RawMessage {
	encoded, _ := json.Marshal(map[string]string{"type": "text", "text": text})
	return []json.RawMessage{encoded}
}

func TestGoldenMailboxBrowserTranscript(t *testing.T) {
	// Use the actual delivery projection's golden text as browser input.
	delivery, err := os.ReadFile("../transcript/testdata/tests/golden/mailbox-delivery-transcript.txt")
	if err != nil {
		t.Fatal(err)
	}
	_, after, found := strings.Cut(string(delivery), "20: Mailbox events:\n")
	if !found {
		t.Fatal("no mailbox batch")
	}
	batch, _, found := strings.Cut(after, "\n21: ")
	if !found {
		t.Fatal("no end of the mailbox batch")
	}
	entry := core.ChatEntryPlain(2, core.ChatRoleSystem, fmt.Sprintf(
		"Mailbox events:\n%s\n  - Child task Check parser finished: failed\n    支持 Unicode and <script>literal text</script>.\n    - A report bullet stays in this event.",
		batch))
	notice, err := os.ReadFile("testdata/fixtures/review-override-notice.txt")
	if err != nil {
		t.Fatal(err)
	}
	noticeEntry := core.ChatEntryPlain(3, core.ChatRoleSystem, string(notice))
	longNotice := core.ChatEntryPlain(4, core.ChatRoleSystem, fmt.Sprintf(
		"Before-push review override requested by the agent. The agent declined to fix these findings:\n- Finding: [P2] Keep long review context\n  Reason: This finding is outside scope.\nOverridden synthesis (review long-review):\n%s\n%sEND_OF_LONG_REVIEW\nRepositories:\n/workspace/mjolnir: abc123..def456",
		strings.Repeat("Review detail. ", 400), strings.Repeat("Additional review detail.\n", 30)))
	browser := BrowserTranscript([]core.ChatEntry{entry, noticeEntry, longNotice}, 4, 0, nil)
	// As the conversation route sends it to an English reader.
	for i, entry := range browser.Entries {
		worded := entry.WordedIn(l10n.For(l10n.English))
		browser.Entries[i] = &worded
	}
	assertRestGolden(t, "mailbox-browser-transcript", transcriptPretty(t, transcriptEncode(t, browser)))

	// A notice recorded with its words is worded for each reader, and the
	// list it cut says so in the reader's language, as does one recorded
	// before notices kept their words.
	words := l10n.Msg("Before-push review override requested by the agent. The agent declined to fix these findings:\n%s\nOverridden synthesis (review %s):\n%s\nRepositories:\n%s",
		"- Finding: [P2] Keep the existing mailbox ordering\n  Reason: The current order is intentional.\n…[overrides truncated]…",
		"review-18", "Review findings.", "/workspace/mjolnir: abc123..def456 (tree 789abc)\n")
	wordedNotice := core.ChatEntryPlain(5, core.ChatRoleSystem, words.English())
	wordedNotice.Words = &words
	// Since the list kept its words too, its labels and the line that says
	// it was cut are worded as well, and so are the headings of the
	// synthesis, which its reviewers' outcomes word.
	first, second := l10n.Msg("Reviewer %d (session %s)", 1, "alpha"), l10n.Msg("Reviewer %d (session %s)", 2, "beta")
	synthesis := review.SynthesisOf([]core.ReviewerOutcomeSlot{
		{Role: "reviewer-1", Outcome: core.ReviewVerdictFindings{Label: &first, Synthesis: first.English() + "\n[P2] Keep the mailbox order\nacross a restart"}},
		{Role: "reviewer-2", Outcome: core.ReviewFailureOf(l10n.Msg("%s: %s", second, l10n.Msg("%s", "harness exited")))},
	})
	listed := l10n.Msg("Before-push review override requested by the agent. The agent declined to fix these findings:\n%s\nOverridden synthesis (review %s):\n%s\nRepositories:\n%s",
		review.DeclinedNotice([]review.Declined{
			{Finding: review.Bounded{Head: "[P2] Keep the existing mailbox ordering\nacross a live update"}, Reason: review.Bounded{Head: "The current order is intentional."}},
			{Finding: review.Bounded{Head: "[P3] 支持 Unicode and <script>literal text</script>"}, Reason: review.Bounded{Head: "This is outside the requested scope."}},
		}, 168),
		"review-19", synthesis.Within(16*1024, l10n.Msg("…[overridden findings truncated]…")), "/workspace/mjolnir: abc123..def456 (tree 789abc)\n")
	listedNotice := core.ChatEntryPlain(6, core.ChatRoleSystem, listed.English())
	listedNotice.Words = &listed
	// A finding cut before it was stored ends in the line that says so, in
	// the reader's language when collapsed as when expanded; the English
	// summary is what it always was. A finding that quotes that line keeps
	// the quote as written, in place, whether or not it was cut itself.
	longFinding := "[P2] Keep the queue order\nacross a live update, which the protocol needs"
	quoted := "[P3] As before:\n…[finding truncated]…\nstill applies"
	quotedCut := quoted + ", and much more besides that the bound leaves out"
	cut := l10n.Msg("Before-push review override requested by the agent. The agent declined to fix these findings:\n%s\nOverridden synthesis (review %s):\n%s\nRepositories:\n%s",
		review.DeclinedNotice([]review.Declined{
			{Finding: review.BoundTailOf(longFinding, 64, "…[finding truncated]…"), Reason: review.Bounded{Head: "The order is intentional."}},
			{Finding: review.BoundTailOf(quoted, 2*1024, "…[finding truncated]…"), Reason: review.Bounded{Head: "Already declined."}},
			{Finding: review.BoundTailOf(quotedCut, len(quoted)+len("\n…[finding truncated]…"), "…[finding truncated]…"), Reason: review.Bounded{Head: "Already declined."}},
		}, 24*1024),
		"review-20", "Review findings.", "/workspace/mjolnir: abc123..def456 (tree 789abc)\n")
	cutNotice := core.ChatEntryPlain(7, core.ChatRoleSystem, cut.English())
	cutNotice.Words = &cut
	summary := func(language l10n.Language) []string {
		l := l10n.For(language)
		return TranscriptDisclosures(core.ChatRoleSystem, rustLines(core.SanitizeTerminalText(cut.In(l))), &cut)[0].In(l).Summary
	}
	if got, want := summary(l10n.English), []string{
		"- [P2] Keep the queue order across a liv …[finding truncated]…",
		"- [P3] As before: …[finding truncated]… still applies",
		"- [P3] As before: …[finding truncated]… still applies …[finding truncated]…",
	}; !slices.Equal(got, want) {
		t.Fatalf("the English summary is %q, want %q", got, want)
	}
	if got, want := summary("fr"), []string{
		"- [P2] Keep the queue order across a liv …[constat tronqué]…",
		"- [P3] As before: …[finding truncated]… still applies",
		"- [P3] As before: …[finding truncated]… still applies …[constat tronqué]…",
	}; !slices.Equal(got, want) {
		t.Fatalf("the French summary is %q, want %q", got, want)
	}
	french := BrowserTranscript([]core.ChatEntry{noticeEntry, wordedNotice, listedNotice, cutNotice}, 7, 0, nil)
	for i, entry := range french.Entries {
		worded := entry.WordedIn(l10n.For("fr"))
		french.Entries[i] = &worded
	}
	assertRestGolden(t, "review-override-browser-transcript-fr", transcriptPretty(t, transcriptEncode(t, french)))
}

// Turns the harness starts on its own, from relay events through the
// projection to the browser feed. A marker is left out where a neighbouring
// row already shows what started the turn (the mail its wake delivered, or a
// compaction as its first row), and kept where nothing else does, even right
// after mail a hook delivered in the previous turn. Stored rows keep every
// marker, because each one is a turn boundary.
func TestGoldenHarnessTurnMarkersBrowserTranscript(t *testing.T) {
	apply := func(session *core.MaterializedSession, observation core.RelayObservation) uint64 {
		t.Helper()
		event := core.RelayEvent{
			Format:         core.RelayEventFormatV1,
			Ordinal:        session.AppliedEventOrdinal + 1,
			PreviousDigest: session.AppliedEventDigest,
			Observation:    observation,
		}
		event.RecordedAtMs = int64(event.Ordinal) * 100
		digest, err := core.RelayEventDigest(&event)
		if err != nil {
			t.Fatal(err)
		}
		event.Digest = digest
		projected, err := transcript.ProjectRelayEvent(session, &event)
		if err != nil {
			t.Fatal(err)
		}
		if err := transcript.ApplyCommittedProjectionEvent(session, &event, projected.Mutation); err != nil {
			t.Fatal(err)
		}
		return event.Ordinal
	}
	update := func(text string) core.RelayObservation {
		t.Helper()
		var decoded schema.SessionUpdate
		if err := json.Unmarshal([]byte(text), &decoded); err != nil {
			t.Fatal(err)
		}
		return core.RelayObservationSessionUpdate{Update: decoded}
	}
	agent := func(text string) core.RelayObservation {
		encoded, err := json.Marshal(text)
		if err != nil {
			t.Fatal(err)
		}
		return update(`{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":` + string(encoded) + `}}`)
	}
	settle := func(startOrdinal uint64) core.RelayObservation {
		return core.RelayObservationHarnessTurnSettled{
			Autonomous: &core.SettledHarnessTurn{StartOrdinal: startOrdinal, StopReason: "end_turn"},
		}
	}
	started := func() core.RelayObservation { return core.RelayObservationHarnessTurnStarted{StartedAtMs: 0} }

	session := core.MaterializedSessionEmpty("harness-turns")
	// Mail wakes the agent: the message row shows why the turn started.
	message := core.MailboxEvent{
		Key:         "session-message-review",
		Source:      "session_message",
		Wake:        true,
		CreatedAtMs: 50,
		Body: core.MailboxEventBodySessionMessage{
			From: core.Sender{Type: core.SenderSession, ID: "review-session", Title: "Reviewer"},
			Text: "Review clean.",
		},
	}
	apply(&session, core.RelayObservationCommandQueued{
		CommandID:   "mailbox-wake-review",
		Command:     core.RelayCommandMailboxWake{Events: []core.MailboxEvent{message}},
		CreatedAtMs: 100,
	})
	apply(&session, core.RelayObservationCommandStarted{CommandID: "mailbox-wake-review", StartedAtMs: 200})
	apply(&session, agent("Pushing the reviewed commit."))
	apply(&session, core.RelayObservationCommandCompleted{
		CommandID: "mailbox-wake-review",
		Outcome:   core.RelayCommandOutcomePrompt{StopReason: "end_turn"},
	})
	// A compaction is the whole turn, and its row says so.
	compaction := apply(&session, started())
	apply(&session, update(`{
		"sessionUpdate": "tool_call",
		"toolCallId": "compaction-1",
		"title": "Compact conversation",
		"kind": "think",
		"status": "completed",
		"_meta": {"jetbrains": {"air": {"version": 1, "contextCompaction": {"version": 1}}}}
	}`))
	// A hook delivers mail during that turn. It does not explain the next
	// turn.
	hooked := core.MailboxEvent{
		Key:         "session-message-builder",
		Source:      "session_message",
		Wake:        false,
		CreatedAtMs: 950,
		Body: core.MailboxEventBodySessionMessage{
			From: core.Sender{Type: core.SenderSession, ID: "build-session", Title: "Builder"},
			Text: "Build started.",
		},
	}
	hookEvent, leaseID := "PostToolUse", "hook-lease"
	apply(&session, core.RelayObservationMailboxEventsDelivered{
		EventKeys: []string{hooked.Key},
		Path:      core.MailboxDeliveryPathToolHook,
		HookEvent: &hookEvent,
		Events:    []core.MailboxEvent{hooked},
		LeaseID:   &leaseID,
	})
	apply(&session, settle(compaction))
	// Nothing else shows why this turn started, so its marker stays.
	unexplained := apply(&session, started())
	apply(&session, agent("Checking the build again."))
	apply(&session, settle(unexplained))

	stored := make([]any, 0, len(session.Transcript))
	for _, item := range session.Transcript {
		stored = append(stored, fmt.Sprintf("%s: %s", item.StableID, transcript.TranscriptItemText(item)))
	}
	projector := &BrowserTranscriptProjector{}
	browser := transcriptAssertProjection(t, projector, &session)
	encoded, err := jsonvalue.Marshal(jsonvalue.Object{
		{Key: "stored", Value: stored},
		{Key: "browser", Value: json.RawMessage(transcriptEncode(t, browser))},
	})
	if err != nil {
		t.Fatal(err)
	}
	assertRestGolden(t, "harness-turn-markers-browser-transcript", transcriptPretty(t, encoded))
}

func TestGoldenDeliveredMessageBrowserHistory(t *testing.T) {
	session := core.MaterializedSessionEmpty("recipient")
	session.AppliedEventOrdinal = 10
	for _, message := range []struct{ key, sender, text string }{
		{"first", "Reviewer", "One finding.\nThe complete **second line**."},
		{"second", "Builder", "Build passed.\n支持 Unicode."},
	} {
		session.Transcript = append(session.Transcript, &core.TranscriptItem{
			StableID:        core.MessageItemID(message.key),
			Position:        10,
			CreatedAtMs:     1_000,
			LastChangedAtMs: 1_000,
			Body: core.TranscriptBodyMessage{Event: &core.MailboxEvent{
				Key:         message.key,
				Source:      "session_message",
				CreatedAtMs: 900,
				Body: core.MailboxEventBodySessionMessage{
					From: core.Sender{Type: core.SenderSession, ID: message.key + "-sender", Title: message.sender},
					Text: message.text,
				},
			}},
		})
	}
	for _, tool := range []struct {
		position uint64
		id       string
	}{{11, "tool-ask"}, {12, "tool-queued"}} {
		item := transcriptItem(tool.position, core.TranscriptBodyTool{
			Call: transcriptCall(t, fmt.Sprintf(`{"toolCallId":%q, "title":"cargo test", "status":"pending", "kind":"execute"}`, tool.id)),
		})
		item.StableID = transcript.ToolItemID(tool.id)
		session.Transcript = append(session.Transcript, item)
	}
	permission, err := core.ElicitationRequestFromACPParams("tool-permission-0", json.RawMessage(`{
		"mode": "form", "sessionId": "recipient", "message": "Run it?",
		"requestedSchema": {"type":"object", "required":["choice"], "properties":{
			"choice":{"type":"string", "oneOf":[{"const":"approved", "title":"Yes"}]}}}
	}`))
	if err != nil {
		t.Fatal(err)
	}
	askID := "tool-ask"
	permission.ToolPermission = &core.ToolPermissionForm{Skip: true, ToolCallID: &askID}
	session.PendingElicitations = []core.ElicitationRequest{permission}
	session.AppliedEventOrdinal = 12
	projector := &BrowserTranscriptProjector{}
	browser := transcriptAssertProjection(t, projector, &session)
	session.AppliedEventOrdinal = 13
	unchanged := transcriptAssertProjection(t, projector, &session)
	if !transcriptEntriesEqual(unchanged.Entries, browser.Entries) {
		t.Fatal("a batch has independent publication cursors")
	}
	page := core.TranscriptHistoryPage{
		Items:               slices.Clone(session.Transcript),
		Frontier:            session.AppliedEventOrdinal,
		PendingElicitations: session.PendingElicitations,
	}
	history := BrowserHistoryEntries(&page, l10n.Localizer{}, DefaultBrowserToolDisplay())
	combined := jsonvalue.Object{
		{Key: "live", Value: json.RawMessage(transcriptEncode(t, browser))},
		{Key: "earlier", Value: json.RawMessage(transcriptEncode(t, history))},
	}
	encoded, err := jsonvalue.Marshal(combined)
	if err != nil {
		t.Fatal(err)
	}
	assertRestGolden(t, "delivered-message-browser-history", transcriptPretty(t, encoded))

	session.PendingElicitations = nil
	closed := transcriptAssertProjection(t, projector, &session)
	session.PendingElicitations = append(session.PendingElicitations, permission)
	session.AppliedEventOrdinal = 14
	opened := transcriptAssertProjection(t, projector, &session)
	if opened.Entries[2].ToolStatus == nil || *opened.Entries[2].ToolStatus != ToolAwaitingApproval {
		t.Fatalf("tool status %v", opened.Entries[2].ToolStatus)
	}
	if opened.Entries[2].UpdatedSeq != 14 {
		t.Fatalf("updated seq %d", opened.Entries[2].UpdatedSeq)
	}
	if !transcriptEntryEqual(opened.Entries[3], closed.Entries[3]) {
		t.Fatal("the other tool row changed")
	}

	// A completed call can still have an open request. Warm publication
	// must split and rejoin the completed group without an item revision.
	for i := 2; i < len(session.Transcript); i++ {
		item := transcriptMakeMut(&session.Transcript[i])
		tool := item.Body.(core.TranscriptBodyTool)
		tool.Call.Edit(func(value *any) { settingsSet(value, "completed", "status") })
		item.Body = tool
	}
	session.PendingElicitations = nil
	grouped := transcriptAssertProjection(t, projector, &session)
	session.PendingElicitations = append(session.PendingElicitations, permission)
	opened = transcriptAssertProjection(t, projector, &session)
	if opened.PresentationKey == grouped.PresentationKey {
		t.Fatal("the presentation key did not change")
	}
	if !slices.ContainsFunc(opened.Entries, func(entry *BrowserTranscriptEntry) bool {
		return entry.ToolStatus != nil && *entry.ToolStatus == ToolAwaitingApproval
	}) {
		t.Fatal("no row awaits approval")
	}
	session.PendingElicitations = nil
	closed = transcriptAssertProjection(t, projector, &session)
	if closed.PresentationKey != grouped.PresentationKey {
		t.Fatal("the presentation key did not come back")
	}
	if !transcriptEntriesEqual(closed.Entries, grouped.Entries) {
		t.Fatal("the grouped rows did not come back")
	}

	// Full message content also survives the live browser's ordinary
	// tool-output byte/line budgets.
	item := transcriptMakeMut(&session.Transcript[0])
	message := item.Body.(core.TranscriptBodyMessage)
	event := *message.Event
	large := strings.Repeat("支持 Unicode and a complete line.\n", 2_500)
	event.Body = core.MailboxEventBodyParentMessage{Text: large}
	message.Event = &event
	item.Body = message
	browser = projector.Project(&session)
	if strings.Join(browser.Entries[0].Lines, "\n")+"\n" != large {
		t.Fatal("the full message did not survive")
	}
}

func transcriptEntryEqual(a, b *BrowserTranscriptEntry) bool {
	return sameRendering(a, b) && a.UpdatedSeq == b.UpdatedSeq
}

func transcriptEntriesEqual(a, b []*BrowserTranscriptEntry) bool {
	return slices.EqualFunc(a, b, transcriptEntryEqual)
}

func TestStandaloneTerminalOutputSanitizesAnsiAndOscInErrorAndOutput(t *testing.T) {
	session := core.MaterializedSessionEmpty("terminal-controls")
	session.AppliedEventOrdinal = 1
	exitCode := uint32(101)
	lineCount := uint64(1)
	firstError := "\x1b]0;error title\x07\x1b[31mcompile error\x1b[0m"
	session.Transcript = append(session.Transcript, transcriptItem(1, core.TranscriptBodyTerminalOutput{
		Record: core.TerminalOutputRecord{
			TerminalID: "terminal-controls",
			Output:     core.NewPackedText("\x1b[33mcompiler output\x1b[0m\x1b]0;output title\x1b\\"),
			ExitCode:   &exitCode,
		},
		OutputLineCount: &lineCount,
		FirstErrorLine:  &firstError,
	}))
	entries := MaterializedChatEntries(&session)
	if entries[0].Text != "compile error\ncompiler output\nexited 101" {
		t.Fatalf("text %q", entries[0].Text)
	}
}

func TestGhShellV19LabelUsesJoinedTerminal(t *testing.T) {
	item := transcriptItem(1, core.TranscriptBodyTool{
		Call:         transcriptCall(t, `{"toolCallId":"run","title":"shell","kind":"execute","status":"completed","rawInput":{"command":"gh pr view --json number,title"}}`),
		TerminalRefs: []string{"term"},
		Presentation: &core.ToolCallPresentation{SummaryVersion: 19, SourceKind: core.ToolSummarySourceKindRawInput},
	})
	parked := transcriptItem(2, core.TranscriptBodyTerminalOutput{
		Record: core.TerminalOutputRecord{TerminalID: "term", Output: core.PackedTextPlain(`{"number":42,"title":"Repair widget"}`)},
	})
	outputs := core.TerminalOutputsOf([]core.TranscriptItem{*item, *parked})
	entry := MaterializedChatEntryWithOutputs(item, outputs, 2, nil)
	const want = "gh pr view #42 (Repair widget)"
	if lines := BrowserEntry(&entry).Lines; len(lines) == 0 || lines[0] != want {
		t.Fatalf("browser lines %q, want %q", lines, want)
	}
}

func TestAFinishedToolCallEndsAtItsLastChange(t *testing.T) {
	tool := func(status string) BrowserTranscriptEntry {
		item := transcriptItem(2, core.TranscriptBodyTool{
			Call: transcriptCall(t, fmt.Sprintf(`{"toolCallId":"tool-2", "title":"cargo test", "status":%q, "kind":"execute"}`, status)),
		})
		item.CreatedAtMs = 1_000
		item.LastChangedAtMs = 91_000
		entry := MaterializedChatEntry(item, 2)
		return BrowserEntry(&entry)
	}
	for _, status := range []string{"completed", "failed"} {
		entry := tool(status)
		if entry.RecordedAtMs == nil || *entry.RecordedAtMs != 1_000 {
			t.Errorf("%s recorded %v", status, entry.RecordedAtMs)
		}
		if entry.ToolEndedAtMs == nil || *entry.ToolEndedAtMs != 91_000 {
			t.Errorf("%s ended %v", status, entry.ToolEndedAtMs)
		}
	}
	if ended := tool("in_progress").ToolEndedAtMs; ended != nil {
		t.Errorf("a running call ended at %d", *ended)
	}
}

// The viewer's "put back in composer" reads this flag instead of repeating
// the id rules.
// Hard-won: 8b08e8bc1: handback reminders and peer-session messages counted as user authorization
func TestBrowserMarksPromptsMjolnirSubmittedAsGenerated(t *testing.T) {
	user := func(stableID string) BrowserTranscriptEntry {
		item := transcriptItem(2, core.TranscriptBodyUser{Content: transcriptUserContent("Please also update the docs")})
		item.StableID = stableID
		entry := MaterializedChatEntry(item, 2)
		return BrowserEntry(&entry)
	}
	if user("user:prompt-1").Generated {
		t.Error("a typed prompt is generated")
	}
	for _, id := range []string{"user:handback-reminder-5", "user:hold-wake-5", "user:hold-give-up-5", "user:session-message-turn-r1"} {
		if !user(id).Generated {
			t.Errorf("%s is not generated", id)
		}
	}
}

func transcriptAssertProjection(t *testing.T, projector *BrowserTranscriptProjector, session *core.MaterializedSession) WebBrowserTranscript {
	t.Helper()
	cached := projector.Project(session)
	// Everything but the update cursors matches a fresh projection; the
	// cursors are what the projector carries between projections.
	withoutCursors := func(transcript WebBrowserTranscript) any {
		value, err := jsonvalue.Parse(transcriptEncode(t, transcript))
		if err != nil {
			t.Fatal(err)
		}
		entries, _ := settingsArray(settingsGet(value, "entries"))
		for i, entry := range entries {
			object := entry.(jsonvalue.Object)
			object.SwapDelete("updated_seq")
			entries[i] = object
		}
		return value
	}
	fresh := MaterializedBrowserTranscript(session)
	if !wiretypes.SettingsEqual(withoutCursors(cached), withoutCursors(fresh)) {
		t.Fatalf("cached projection differs from a fresh one:\n%s\n%s", transcriptEncode(t, cached), transcriptEncode(t, fresh))
	}
	return cached
}

func TestBrowserPublicationSharesLargeRowsWithoutChangingCursors(t *testing.T) {
	session := core.MaterializedSessionEmpty("shared-publication")
	for position := uint64(1); position <= 8_000; position++ {
		session.Transcript = append(session.Transcript, transcriptItem(position, core.TranscriptBodyUser{
			Content: transcriptUserContent(fmt.Sprintf("Message %d: %s", position,
				strings.Repeat("realistic transcript text and Unicode 支持. ", 40))),
		}))
	}
	session.AppliedEventOrdinal = 8_000
	projector := &BrowserTranscriptProjector{}
	first := projector.Project(&session)
	if !bytes.Equal(transcriptEncode(t, first), transcriptEncode(t, MaterializedBrowserTranscript(&session))) {
		t.Fatal("the projector's first publication differs from a fresh one")
	}
	// The conversations map clones the returned transcript. Its rows and the
	// projector's cursor baseline must still have the same allocation.
	conversation := first
	conversation.Entries = slices.Clone(first.Entries)
	for _, entry := range conversation.Entries {
		if entry != projector.published[entry.Identity()] {
			t.Fatal("a published row is not shared")
		}
	}
	lineBytes := 0
	for _, entry := range first.Entries {
		for _, line := range entry.Lines {
			lineBytes += len(line)
		}
	}
	t.Logf("shared publication measurement: %d source items, %d published rows, %d line bytes; old two copies = %d line bytes, shared = %d",
		len(session.Transcript), len(first.Entries), lineBytes, lineBytes*2, lineBytes)
	snapshot := transcriptEncode(t, conversation)

	session.AppliedEventOrdinal++
	last := transcriptMakeMut(&session.Transcript[len(session.Transcript)-1])
	last.Body = core.TranscriptBodyUser{Content: transcriptUserContent("changed newest item")}
	second := projector.Project(&session)
	for _, entry := range second.Entries {
		if entry != projector.published[entry.Identity()] {
			t.Fatal("a published row is not shared")
		}
		if entry.ID == 8_000 {
			if entry.UpdatedSeq != 8_001 {
				t.Fatalf("changed row cursor %d", entry.UpdatedSeq)
			}
			continue
		}
		index := slices.IndexFunc(first.Entries, func(old *BrowserTranscriptEntry) bool { return old.ID == entry.ID })
		if entry.UpdatedSeq != first.Entries[index].UpdatedSeq {
			t.Fatalf("row %d cursor moved", entry.ID)
		}
	}
	// Later publication cannot mutate the previous conversation snapshot.
	if !bytes.Equal(transcriptEncode(t, conversation), snapshot) {
		t.Fatal("a later publication changed an earlier snapshot")
	}
}

// A browser polling with `after_seq` is sent an entry again only when that
// entry changed, for every item kind: here a tool call and a thought that
// did not change stay behind while a new message is sent.
// Hard-won: 8891aa9adda7: browser polls resent unchanged thought, tool, plan, and terminal entries every time
func TestABrowserIsSentOnlyTheEntriesThatChanged(t *testing.T) {
	session := core.MaterializedSessionEmpty("exact-cursors")
	projector := &BrowserTranscriptProjector{}
	session.Transcript = append(session.Transcript,
		transcriptItem(1, core.TranscriptBodyUser{Content: transcriptUserContent("first")}),
		transcriptItem(2, core.TranscriptBodyTool{
			Call: transcriptCall(t, `{"toolCallId":"tool-2", "title":"Read file", "status":"completed", "kind":"read"}`),
		}),
		transcriptItem(3, core.TranscriptBodyThought{
			Chunks: []json.RawMessage{json.RawMessage(`{"content": {"type": "text", "text": "pondering"}}`)},
		}),
	)
	session.AppliedEventOrdinal = 3
	first := transcriptAssertProjection(t, projector, &session)

	session.Transcript = append(session.Transcript,
		transcriptItem(4, core.TranscriptBodyUser{Content: transcriptUserContent("next")}))
	session.AppliedEventOrdinal = 4
	second := transcriptAssertProjection(t, projector, &session)
	sent := func(transcript WebBrowserTranscript, after uint64) []uint64 {
		var ids []uint64
		for _, entry := range transcript.Entries {
			if entry.UpdatedSeq > after {
				ids = append(ids, entry.ID)
			}
		}
		return ids
	}
	if got := sent(second, first.LatestSeq); !slices.Equal(got, []uint64{4}) {
		t.Fatalf("only the new message is sent again: %v", got)
	}

	// The tool call completing again with new output is a change.
	item := transcriptMakeMut(&session.Transcript[1])
	tool := item.Body.(core.TranscriptBodyTool)
	tool.Call.Edit(func(value *any) { settingsSet(value, "failed", "status") })
	item.Body = tool
	session.AppliedEventOrdinal = 5
	third := transcriptAssertProjection(t, projector, &session)
	if got := sent(third, second.LatestSeq); !slices.Equal(got, []uint64{2}) {
		t.Fatalf("the changed tool call is sent again: %v", got)
	}
}

// Hard-won: e13ed5c7c: parked records rebuilt unchanged entries and disappeared across prefix and tail
func TestParkedOutputPreservesEntryReuseAcrossPrefixAndTail(t *testing.T) {
	session := core.MaterializedSessionEmpty("parked-tail")
	session.Transcript = append(session.Transcript, transcriptItem(1, core.TranscriptBodyTool{
		Call:         transcriptCall(t, `{"toolCallId":"owner", "title":"Execute", "status":"completed", "kind":"execute"}`),
		TerminalRefs: []string{"parked"},
	}))
	for position := uint64(2); position <= 300; position++ {
		session.Transcript = append(session.Transcript, transcriptItem(position, core.TranscriptBodyUser{
			Content: transcriptUserContent(fmt.Sprintf("message %d", position)),
		}))
	}
	exitCode := uint32(0)
	session.Transcript = append(session.Transcript, transcriptItem(301, core.TranscriptBodyTerminalOutputOf(core.TerminalOutputRecord{
		TerminalID: "parked",
		Output:     core.NewPackedText("unique parked output"),
		ExitCode:   &exitCode,
	})))
	session.AppliedEventOrdinal = 301
	previous := MaterializedChatEntries(&session)
	pointer := unsafe.StringData(previous[1].Text)
	reused := MaterializedChatEntriesReusing(&session, previous)
	if unsafe.StringData(reused[1].Text) != pointer {
		t.Fatal("an unchanged entry was rebuilt")
	}
	count := 0
	for _, entry := range reused {
		count += strings.Count(entry.Text, "unique parked output")
		for _, content := range entry.ToolContent {
			count += strings.Count(content.English(), "unique parked output")
		}
	}
	if count != 1 {
		t.Fatalf("parked output appears %d times", count)
	}
}

func TestAdvancingTranscriptWindowPreservesComputedToolDiffstats(t *testing.T) {
	session := core.MaterializedSessionEmpty("sliding-tail")
	for position := uint64(1); position <= 3; position++ {
		session.Transcript = append(session.Transcript, transcriptItem(position, core.TranscriptBodyTool{
			Call: transcriptCall(t, fmt.Sprintf(`{"toolCallId": "tool-%d", "title": "Edit file", "status": "completed", "kind": "edit"}`, position)),
		}))
	}
	session.AppliedEventOrdinal = 3
	diffstats := map[string][]string{"item-2": {"file.rs  +7 −2"}}
	previous := MaterializedChatEntriesWithDiffstats(&session, diffstats)
	session.Transcript = session.Transcript[1:]
	session.Transcript = append(session.Transcript, transcriptItem(4, core.TranscriptBodyUser{Content: transcriptUserContent("continue")}))
	session.AppliedEventOrdinal = 4
	reused := MaterializedChatEntriesReusing(&session, previous)
	if !slices.Equal(reused[0].ToolDiffstats, diffstats["item-2"]) {
		t.Fatalf("diffstats %v", reused[0].ToolDiffstats)
	}
	if len(reused) != 3 || reused[2].StartSeq != 4 {
		t.Fatalf("entries %d, last %d", len(reused), reused[len(reused)-1].StartSeq)
	}
}

func TestIncrementalBrowserProjectionPreservesUpdatesCollapseAndHistoryReplacement(t *testing.T) {
	session := core.MaterializedSessionEmpty("cache-test")
	projector := &BrowserTranscriptProjector{}
	session.Transcript = append(session.Transcript,
		transcriptItem(1, core.TranscriptBodyUser{Content: transcriptUserContent("first")}))
	for position := uint64(2); position <= 3; position++ {
		session.Transcript = append(session.Transcript, transcriptItem(position, core.TranscriptBodyTool{
			Call: transcriptCall(t, fmt.Sprintf(`{"toolCallId":"tool-%d", "title":"Read file", "status":"in_progress", "kind":"read", "content":[{"type":"content", "content":{"type":"text", "text":%q}}]}`,
				position, strings.Repeat("x", 80_000))),
		}))
	}
	session.AppliedEventOrdinal = 3
	transcriptAssertProjection(t, projector, &session)
	// Same-millisecond updates still change content and collapse topology.
	for i := 1; i < len(session.Transcript); i++ {
		item := transcriptMakeMut(&session.Transcript[i])
		tool := item.Body.(core.TranscriptBodyTool)
		tool.Call.Edit(func(value *any) { settingsSet(value, "completed", "status") })
		item.Body = tool
	}
	session.AppliedEventOrdinal = 4
	transcriptAssertProjection(t, projector, &session)
	session.Transcript = append(session.Transcript,
		transcriptItem(5, core.TranscriptBodyUser{Content: transcriptUserContent("next")}))
	session.AppliedEventOrdinal = 5
	projected := transcriptAssertProjection(t, projector, &session)
	if !slices.ContainsFunc(projected.Entries, func(entry *BrowserTranscriptEntry) bool {
		return slices.Contains(entry.Lines, "next")
	}) {
		t.Fatal("the new message is missing")
	}
	// Integrity repair can replace content without changing timestamps or
	// IDs.
	transcriptMakeMut(&session.Transcript[0]).Body = core.TranscriptBodyUser{Content: transcriptUserContent("repaired")}
	transcriptAssertProjection(t, projector, &session)
	session.Transcript = session.Transcript[:1]
	session.AppliedEventOrdinal = 1
	transcriptAssertProjection(t, projector, &session)
}

// A decision response renders expanded on every surface through the one
// presentation seam: a user entry with the readable receipt, the message
// identity kept, and the quoted card context hidden. The mailbox-wake
// marker after it stays hidden, and an ordinary peer message is unchanged.
func TestDecisionResponseReceiptAcrossSurfaces(t *testing.T) {
	card := core.DecisionCard{
		DecisionID: "dec_ship",
		Headline:   "Ship it?",
		Options:    []core.DecisionOption{{ID: "ship", Label: "Ship now", Consequence: "Deploys today"}},
	}
	event := core.DecisionResponseMailboxEvent(card, core.DecisionResponseKindOption, "ship", "note text", 900)
	decisionItem := transcriptItem(2, core.TranscriptBodyMessage{Event: &event})
	decisionItem.StableID = core.MessageItemID(event.Key)
	decisionItem.CreatedAtMs = 1_234
	wantText := "Decision: Ship it?\nSelected: Ship now (ship)\n\nnote text"

	if role := EntryRole(decisionItem); role != core.ChatRoleUser {
		t.Fatalf("entry role %q, want user", role)
	}
	entry := MaterializedChatEntry(decisionItem, 2)
	if entry.Role != core.ChatRoleUser || entry.Text != wantText {
		t.Fatalf("entry %#v", entry)
	}
	if entry.MessageID == nil || *entry.MessageID != "message:decision-response:dec_ship" {
		t.Fatalf("message id %v", entry.MessageID)
	}
	if entry.IncomingMessage == nil || !entry.IncomingMessage.IsDecisionResponse() {
		t.Fatalf("incoming message %#v", entry.IncomingMessage)
	}
	if label := UserLabel(&entry).English(); label != "You · Decision" {
		t.Fatalf("user label %q", label)
	}
	if !EntryMatchesTranscriptItem(&entry, decisionItem) {
		t.Fatal("a rebuilt decision entry does not match its item for reuse")
	}

	peerEvent := core.MailboxEvent{
		Key: "peer-1", Source: "session_message", Wake: true, CreatedAtMs: 950,
		Body: core.MailboxEventBodySessionMessage{
			From: core.Sender{Type: core.SenderSession, ID: "peer-id", Title: "Peer"},
			Text: "peer text",
		},
	}
	peerItem := transcriptItem(4, core.TranscriptBodyMessage{Event: &peerEvent})
	peerItem.StableID = core.MessageItemID(peerEvent.Key)
	peerItem.CreatedAtMs = 2_000
	peerEntry := MaterializedChatEntry(peerItem, 4)
	if peerEntry.Role != core.ChatRoleMessage || peerEntry.Text != "peer text" {
		t.Fatalf("peer entry %#v", peerEntry)
	}
	peerBrowser := BrowserEntry(&peerEntry)
	if peerBrowser.Role != "message" || peerBrowser.Label != "Message from Peer" ||
		peerBrowser.StableID == nil || *peerBrowser.StableID != "message:peer-1" {
		t.Fatalf("peer browser entry %#v", peerBrowser)
	}

	// Web live: expanded user row, stable id kept, no truncation of a long
	// note line, and the following mailbox-wake marker hidden.
	markerItem := transcriptItem(3, core.TranscriptBodySystem{Text: core.HarnessTurnText})
	markerItem.StableID = core.HarnessTurnItemPrefix + "mailbox-wake-1"
	session := core.MaterializedSessionEmpty("decision-receipt")
	session.Transcript = []*core.TranscriptItem{decisionItem, markerItem}
	session.AppliedEventOrdinal = 3
	browser := MaterializedBrowserTranscript(&session)
	if len(browser.Entries) != 1 {
		t.Fatalf("browser entries %#v, want only the decision row", browser.Entries)
	}
	row := browser.Entries[0]
	if row.Role != "user" || row.Label != "You · Decision" || row.Generated {
		t.Fatalf("browser row %#v", row)
	}
	if row.StableID == nil || *row.StableID != "message:decision-response:dec_ship" {
		t.Fatalf("stable id %v", row.StableID)
	}
	wantLines := []string{"Decision: Ship it?", "Selected: Ship now (ship)", "", "note text"}
	if !slices.Equal(row.Lines, wantLines) {
		t.Fatalf("lines %q, want %q", row.Lines, wantLines)
	}
	for _, line := range row.Lines {
		if strings.Contains(line, "quoted-card-context") || strings.Contains(line, "Quoted card context") {
			t.Fatalf("quoted card context leaked into lines %q", row.Lines)
		}
	}
	longEvent := core.DecisionResponseMailboxEvent(card, core.DecisionResponseKindOption, "ship", strings.Repeat("x", 5_000), 900)
	longEntry := core.ChatEntryDecisionResponse(9, &longEvent)
	longRow := BrowserEntry(&longEntry)
	if last := longRow.Lines[len(longRow.Lines)-1]; len(last) != 5_000 {
		t.Fatalf("long decision note truncated to %d bytes", len(last))
	}
	// Nor is it when the response is worded for its reader.
	if want := []string{"Décision : Ship it?", "Option choisie : Ship now (ship)", "", strings.Repeat("x", 5_000)}; !slices.Equal(longRow.WordedIn(l10n.For("fr")).Lines, want) {
		t.Fatalf("worded for a French reader the long note reads %q", longRow.WordedIn(l10n.For("fr")).Lines)
	}
	// Agent and thought entries also carry MessageID, so they must still
	// respect the browser line truncation limit.
	longText := strings.Repeat("a", 5_000)
	for _, tc := range []struct {
		name string
		role core.ChatRole
	}{
		{name: "agent", role: core.ChatRoleAgent},
		{name: "thought", role: core.ChatRoleThought},
	} {
		id := tc.name + "-10"
		mat := core.ChatEntryPlain(10, tc.role, longText)
		mat.MessageID = &id
		got := BrowserEntry(&mat)
		if len(got.Lines) != 1 || len(got.Lines[0]) >= len(longText) {
			t.Fatalf("%s long line bypassed TruncateBrowserLine: len=%d", tc.name, len(got.Lines[0]))
		}
	}

	// Web history: the same receipt, as a user row with the decision label.
	page := core.TranscriptHistoryPage{Items: []*core.TranscriptItem{decisionItem, peerItem}, Frontier: 4}
	history := HistoryEntries(&page, l10n.Localizer{})
	if len(history) != 2 {
		t.Fatalf("history %#v", history)
	}
	if history[0].Role != "user" || history[0].Text != wantText ||
		history[0].Label == nil || *history[0].Label != "You · Decision" ||
		history[0].RecordedAtMs == nil || *history[0].RecordedAtMs != 1_234 {
		t.Fatalf("history decision %#v", history[0])
	}
	if history[1].Role != "message" || history[1].Text != "peer text" ||
		history[1].Label == nil || *history[1].Label != "Message from Peer" {
		t.Fatalf("history peer %#v", history[1])
	}
}

// A system line recorded with its message keeps it all the way to the web
// viewer's entry, where each request words it again: the daemon projects the
// conversation once, in English, for every viewer.
func TestASystemLineRecordedWithWordsKeepsThemInTheBrowserEntry(t *testing.T) {
	words := l10n.Msg("Settings")
	item := &core.TranscriptItem{
		StableID: "system:1",
		Position: 1,
		Body:     core.TranscriptBodySystem{Text: words.English(), Words: &words},
	}
	entry := MaterializedChatEntry(item, 0)
	if entry.Text != "Settings" {
		t.Errorf("the terminal entry says %q in the process's language, want English here", entry.Text)
	}
	browser := BrowserEntry(&entry)
	if browser.Words == nil || browser.Words.In(l10n.For("fr")) != "Paramètres" {
		t.Fatalf("the browser entry holds words %+v, want the recorded message", browser.Words)
	}
	if got := browser.WordedIn(l10n.For("fr")); !slices.Equal(got.Lines, []string{"Paramètres"}) {
		t.Errorf("worded for a French reader the lines are %q", got.Lines)
	}
	plain := MaterializedChatEntry(&core.TranscriptItem{StableID: "system:2", Position: 2, Body: core.TranscriptBodySystem{Text: "Settings"}}, 0)
	if got := BrowserEntry(&plain); got.Words != nil {
		t.Errorf("a line recorded without words holds %+v", got.Words)
	}
}

// The reply to a question is worded for each reader like a system line, but it
// is the user's own row: text in it that looks like a notice opens no
// disclosure, and terminal controls a harness put in a label do not come back
// with its words.
func TestAnAnsweredQuestionIsWordedInTheBrowserEntry(t *testing.T) {
	row := func(words l10n.Message, text string) BrowserTranscriptEntry {
		content, err := json.Marshal(map[string]string{"type": "text", "text": text})
		if err != nil {
			t.Fatal(err)
		}
		entry := MaterializedChatEntry(&core.TranscriptItem{
			StableID: core.ElicitationReplyItemID(1, "accept"), Position: 1,
			Body: core.TranscriptBodyUser{Content: []json.RawMessage{content}, Words: &words},
		}, 0)
		return BrowserEntry(&entry)
	}
	words := l10n.Msg("%s\n\n%s", "Mailbox events:", l10n.Msg("%s: %s", "  - \x1b[31mVerify", l10n.Msg("Yes")))
	browser := row(words, words.English())
	if want := []string{"Mailbox events:", "", "  - Verify: Yes"}; browser.Role != "user" || !slices.Equal(browser.Lines, want) {
		t.Errorf("the %s row reads %q, want %q", browser.Role, browser.Lines, want)
	}
	french := browser.WordedIn(l10n.For("fr"))
	if want := []string{"Mailbox events:", "", "  - Verify : Oui"}; !slices.Equal(french.Lines, want) || french.Disclosures != nil {
		t.Errorf("for a French reader the row reads %q with disclosures %+v, want %q and none", french.Lines, french.Disclosures, want)
	}
	if stale := row(words, "Another text"); stale.Words != nil || !slices.Equal(stale.Lines, []string{"Another text"}) {
		t.Errorf("a row whose words say something else reads %q with words %+v", stale.Lines, stale.Words)
	}
}

func TestFailedCommandKeepsFullOutputForEachReader(t *testing.T) {
	output := strings.Repeat("x", BrowserLineBytes+1) + "\nexited 1"
	item := transcriptItem(1, core.TranscriptBodyTool{
		Call: transcriptCall(t, `{"toolCallId":"fail","title":"Bash","kind":"execute","status":"failed","rawInput":{"command":"false"},"_meta":{"hel.dev/fallback-terminal":true}}`),
		TerminalOutputs: []core.TerminalOutputRecord{
			{TerminalID: "a", Output: core.PackedTextPlain(output), ExitCode: new(uint32(1))},
			{TerminalID: "b", Signal: new("TERM")},
		},
	})
	entry := MaterializedChatEntry(item, 1)
	fr := l10n.For("fr")
	want := "\n" + output + "\ncode de sortie 1\narrêté par TERM"
	if got := EntryTextIn(&entry, TranscriptRenderModeRaw, fr); got != "Bash"+want {
		t.Errorf("raw command lost its title, output or translated statuses: %q", got)
	}
	if got := EntryTextIn(&entry, TranscriptRenderModeRich, fr); got != "false"+want {
		t.Errorf("Rich command lost its summary, output or translated statuses: %q", got)
	}
}

func TestInlineToolProjectionKeepsThoughtsAndPreviewsOutput(t *testing.T) {
	t.Run("terminal status", func(t *testing.T) {
		session := core.MaterializedSessionEmpty("terminal")
		session.Transcript = []*core.TranscriptItem{
			transcriptItem(1, core.TranscriptBodyTool{Call: transcriptCall(t, `{"toolCallId":"run","title":"run","status":"completed"}`), TerminalOutputs: []core.TerminalOutputRecord{{TerminalID: "a", Output: core.PackedTextPlain("exited 0"), ExitCode: new(uint32)}}}),
			transcriptItem(2, core.TranscriptBodyTool{Call: transcriptCall(t, `{"title":123}`)}),
			transcriptItem(3, core.TranscriptBodyTool{Call: transcriptCall(t, `{"toolCallId":"fail","title":"false","status":"failed","_meta":{"hel.dev/fallback-terminal":true}}`), TerminalOutputs: []core.TerminalOutputRecord{{TerminalID: "b", ExitCode: new(uint32(1))}}}),
			transcriptItem(4, core.TranscriptBodyTerminalOutputOf(core.TerminalOutputRecord{TerminalID: "c", Signal: new("TERM")})),
		}
		session.AppliedEventOrdinal = 4
		projected := new(BrowserTranscriptProjector).ProjectWithDisplay(&session, BrowserToolDisplay{Layout: core.ToolOutputInline, OutputLines: 5}, nil)
		if len(projected.Entries) != 4 {
			t.Fatalf("rows %v", projected.Entries)
		}
		for i, row := range projected.Entries {
			before, _ := json.Marshal(row)
			fr := row.WordedIn(l10n.For("fr"))
			switch i {
			case 0:
				if fr.ToolPreview == nil || len(fr.ToolPreview.Head) != 2 || fr.ToolPreview.Head[0].Text != "exited 0" || fr.ToolPreview.Head[1].Text != "code de sortie 0" {
					t.Errorf("preview %+v", fr.ToolPreview)
				}
			case 1:
				if fr.Lines[0] != "[appel d'outil invalide]" || fr.ToolTitle != fr.Lines[0] {
					t.Errorf("invalid %+v", fr)
				}
			case 2:
				if !strings.HasSuffix(fr.Lines[0], "\ncode de sortie 1") || fr.ToolTitle != "false" {
					t.Errorf("fallback %+v", fr)
				}
			case 3:
				if fr.Lines[0] != "arrêté par TERM" {
					t.Errorf("terminal %+v", fr)
				}
			}
			after, _ := json.Marshal(row)
			en, _ := json.Marshal(row.WordedIn(l10n.For(l10n.English)))
			if !bytes.Equal(before, after) || !bytes.Equal(before, en) {
				t.Errorf("shared %s after %s English %s", before, after, en)
			}
		}
	})

	// A row keeps the words of Mjolnir's own line, never a second copy of a
	// large output, and words only what the browser shows.
	t.Run("large output", func(t *testing.T) {
		large := strings.Repeat("x", BrowserLineBytes)
		session := core.MaterializedSessionEmpty("large")
		session.Transcript = []*core.TranscriptItem{
			transcriptItem(1, core.TranscriptBodyTool{Call: transcriptCall(t, `{"toolCallId":"fail","title":"false","status":"failed","_meta":{"hel.dev/fallback-terminal":true}}`), TerminalOutputs: []core.TerminalOutputRecord{{TerminalID: "a", Output: core.PackedTextPlain(large), ExitCode: new(uint32(1))}}}),
			transcriptItem(2, core.TranscriptBodyTerminalOutputOf(core.TerminalOutputRecord{TerminalID: "b", Output: core.PackedTextPlain("one\n" + large + "\nexited 2"), ExitCode: new(uint32(2))})),
			// Output that ends inside an escape sequence keeps its own line,
			// and the status keeps its own.
			transcriptItem(3, core.TranscriptBodyTerminalOutputOf(core.TerminalOutputRecord{TerminalID: "c", Output: core.PackedTextPlain("two\x1b["), ExitCode: new(uint32(3))})),
			transcriptItem(4, core.TranscriptBodyTool{Call: transcriptCall(t, `{"toolCallId":"run","title":"run","status":"completed"}`), TerminalOutputs: []core.TerminalOutputRecord{{TerminalID: "d", Output: core.PackedTextPlain("two\x1b["), ExitCode: new(uint32)}}}),
		}
		session.AppliedEventOrdinal = 4
		projected := new(BrowserTranscriptProjector).ProjectWithDisplay(&session, BrowserToolDisplay{Layout: core.ToolOutputInline, OutputLines: 5}, nil)
		if len(projected.Entries) != 4 {
			t.Fatalf("rows %v", projected.Entries)
		}
		fallback, terminal, escaped, tool := projected.Entries[0], projected.Entries[1], projected.Entries[2], projected.Entries[3]
		var clipped []string
		for _, line := range fallback.Lines {
			clipped = append(clipped, TruncateBrowserLine(l10n.For("fr"), line))
		}
		if !slices.Equal(fallback.WordedIn(l10n.For("fr")).Lines, clipped) {
			t.Errorf("clipped fallback row reworded past its cut")
		}
		if terminal.Words != nil || terminal.LastLineWords == nil || terminal.LastLineWords.English() != "exited 2" {
			t.Fatalf("terminal row words %v, last line %v", terminal.Words, terminal.LastLineWords)
		}
		fr := terminal.WordedIn(l10n.For("fr")).Lines
		last := len(fr) - 1
		if !slices.Equal(fr[:last], terminal.Lines[:last]) || fr[last] != "code de sortie 2" || fr[last-1] != "exited 2" {
			t.Errorf("French terminal row %q", fr)
		}
		if got := escaped.WordedIn(l10n.For("fr")).Lines; !slices.Equal(escaped.Lines, []string{"two", "exited 3"}) || !slices.Equal(got, []string{"two", "code de sortie 3"}) {
			t.Errorf("escaped terminal row %q, in French %q", escaped.Lines, got)
		}
		preview := func(row *BrowserTranscriptEntry, l l10n.Localizer) []string {
			var lines []string
			for _, line := range row.ToolPreview.Head {
				lines = append(lines, line.In(l))
			}
			return lines
		}
		if tool.ToolPreview == nil {
			t.Fatalf("escaped tool row has no preview")
		}
		french := tool.WordedIn(l10n.For("fr"))
		if got := preview(tool, l10n.For(l10n.English)); !slices.Equal(got, []string{"two", "exited 0"}) {
			t.Errorf("escaped tool preview %q", got)
		}
		if got := preview(&french, l10n.For("fr")); !slices.Equal(got, []string{"two", "code de sortie 0"}) {
			t.Errorf("escaped tool preview in French %q", got)
		}
	})

	// A failed command's row is one browser line clipped at its end. Each
	// status line the clipped line still shows is worded for the reader, and
	// the row keeps no more of the output than that line can show.
	t.Run("clipped failed command", func(t *testing.T) {
		failed := func(outputs ...core.TerminalOutputRecord) *BrowserTranscriptEntry {
			session := core.MaterializedSessionEmpty("clipped")
			session.Transcript = []*core.TranscriptItem{transcriptItem(1, core.TranscriptBodyTool{Call: transcriptCall(t, `{"toolCallId":"fail","title":"false","status":"failed","_meta":{"hel.dev/fallback-terminal":true}}`), TerminalOutputs: outputs})}
			session.AppliedEventOrdinal = 1
			projected := new(BrowserTranscriptProjector).ProjectWithDisplay(&session, BrowserToolDisplay{Layout: core.ToolOutputInline, OutputLines: 5}, nil)
			if len(projected.Entries) != 1 {
				t.Fatalf("rows %v", projected.Entries)
			}
			return projected.Entries[0]
		}
		// The line a reader sees: the whole text, worded, sanitized, clipped.
		shown := func(l l10n.Localizer, text string) string {
			return TruncateBrowserLine(l, core.SanitizeTerminalText(text))
		}
		unavailable := func(output string) core.TerminalOutputRecord {
			return core.TerminalOutputRecord{TerminalID: "a", Output: core.PackedTextPlain(output)}
		}
		exited := func(id, output string, code uint32) core.TerminalOutputRecord {
			return core.TerminalOutputRecord{TerminalID: id, Output: core.PackedTextPlain(output), ExitCode: new(code)}
		}
		// The status starts 7 bytes before the cut, so "exit st" shows.
		near := strings.Repeat("x", BrowserLineBytes-len("… [truncated]")-len("false\n\n")-7)
		// CRLF output with a trailing CR, clipped where the whole text is.
		crlf := strings.Repeat("output\r\n", BrowserLineBytes/4) + "\r"
		// Colored output: far longer than a line before it is sanitized.
		huge := strings.Repeat("\x1b[31mé\x1b[0m ", 1<<17)
		colored := strings.Repeat("\x1b[1mab\x1b[0m", 500)
		// Progress redraws: a large output the line shows nothing of.
		redraws := strings.Repeat("\x1b[2K\x1b[1G", 1<<17)
		for _, c := range []struct {
			name            string
			outputs         []core.TerminalOutputRecord
			english, french string
		}{
			{"status at the cut", []core.TerminalOutputRecord{unavailable(near)},
				"false\n" + near + "\nexit status unavailable", "false\n" + near + "\nétat de sortie indisponible"},
			{"earlier status", []core.TerminalOutputRecord{exited("a", "boom", 1), exited("b", crlf, 2)},
				"false\nboom\nexited 1\n" + crlf + "\nexited 2", "false\nboom\ncode de sortie 1\n" + crlf + "\ncode de sortie 2"},
			{"huge output", []core.TerminalOutputRecord{exited("a", huge, 1)},
				"false\n" + huge + "\nexited 1", "false\n" + huge + "\ncode de sortie 1"},
			{"fits once sanitized", []core.TerminalOutputRecord{unavailable(colored)},
				"false\n" + colored + "\nexit status unavailable", "false\n" + colored + "\nétat de sortie indisponible"},
			{"output sanitized away", []core.TerminalOutputRecord{exited("a", redraws, 1)},
				"false\n" + redraws + "\nexited 1", "false\n" + redraws + "\ncode de sortie 1"},
		} {
			row := failed(c.outputs...)
			if got := row.WordedIn(l10n.For(l10n.English)).Lines[0]; got != shown(l10n.For(l10n.English), c.english) {
				t.Errorf("%s: English line %q", c.name, got)
			}
			got := row.WordedIn(l10n.For("fr")).Lines[0]
			if want := shown(l10n.For("fr"), c.french); got != want {
				t.Errorf("%s: French line %q … %q, want %q … %q", c.name, got[:min(len(got), 32)], got[max(0, len(got)-32):], want[:min(len(want), 32)], want[max(0, len(want)-32):])
			}
			if len(got) > BrowserLineBytes || !utf8.ValidString(got) {
				t.Errorf("%s: French line of %d bytes, valid UTF-8 %t", c.name, len(got), utf8.ValidString(got))
			}
			if row.Words != nil && len(row.Words.English()) > 2*BrowserLineBytes {
				t.Errorf("%s: row keeps %d bytes of words", c.name, len(row.Words.English()))
			}
		}
	})

	session := core.MaterializedSessionEmpty("inline-tools")
	session.Transcript = append(session.Transcript,
		transcriptItem(1, core.TranscriptBodyThought{
			Chunks: []json.RawMessage{json.RawMessage(`{"content": {"type": "text", "text": "first thought"}}`)},
		}),
		transcriptItem(2, core.TranscriptBodyTool{
			Call: transcriptCall(t, `{"toolCallId":"tool-2", "title":"Bash", "status":"completed", "kind":"execute",
				"rawInput":{"command":"printf lines"},
				"content":[{"type":"content", "content":{"type":"text", "text":"line1\nline2\nline3\nline4\nline5\nline6\nline7\nline8\nline9"}}]}`),
		}),
		transcriptItem(3, core.TranscriptBodyThought{
			Chunks: []json.RawMessage{json.RawMessage(`{"content": {"type": "text", "text": "second thought"}}`)},
		}),
		transcriptItem(4, core.TranscriptBodyTool{
			Call: transcriptCall(t, `{"toolCallId":"tool-4", "title":"Read file", "status":"completed", "kind":"read",
				"content":[{"type":"content", "content":{"type":"text", "text":"private contents"}}]}`),
		}),
		transcriptItem(5, core.TranscriptBodyTool{
			Call: transcriptCall(t, `{"toolCallId":"tool-5", "title":"Bash", "status":"failed", "kind":"execute",
				"rawInput":{"command":"false"},
				"rawOutput":{"error":"boom"},
				"content":[{"type":"content", "content":{"type":"text", "text":"first\nsecond"}}]}`),
		}),
	)
	session.AppliedEventOrdinal = 5

	projector := &BrowserTranscriptProjector{}
	inline := BrowserToolDisplay{Layout: core.ToolOutputInline, OutputLines: 5}
	projected := projector.ProjectWithDisplay(&session, inline, nil)

	var roles []string
	for _, entry := range projected.Entries {
		roles = append(roles, entry.Role)
	}
	if want := []string{"thought", "tool", "thought", "tool", "tool"}; !slices.Equal(roles, want) {
		t.Fatalf("inline roles = %v, want %v", roles, want)
	}
	tools := map[string]*BrowserTranscriptEntry{}
	for _, entry := range projected.Entries {
		if entry.Role == "tool" && entry.StableID != nil {
			tools[*entry.StableID] = entry
		}
	}
	// The transcript item stable IDs are item-2, item-4, item-5.
	command := tools["item-2"]
	if command == nil || command.ToolTitle != "printf lines" || command.ToolPreview == nil {
		t.Fatalf("command entry = %+v", command)
	}
	wantPreview := BrowserToolPreview{
		Head:    []ToolPreviewLine{{Text: "line1"}, {Text: "line2"}},
		Omitted: 5,
		Tail:    []ToolPreviewLine{{Text: "line8"}, {Text: "line9"}},
	}
	if !browserToolPreviewEqual(command.ToolPreview, &wantPreview) {
		t.Fatalf("command preview = %+v, want %+v", command.ToolPreview, wantPreview)
	}
	if read := tools["item-4"]; read == nil || read.ToolPreview != nil {
		t.Fatalf("read preview = %+v, want nil", read)
	}
	failed := tools["item-5"]
	if failed == nil || failed.ToolPreview == nil || failed.ToolPreview.Omitted != 0 {
		t.Fatalf("failed preview = %+v", failed)
	}
	if got := failed.ToolPreview.Head; len(got) != 3 || got[0].Text != "first" || got[1].Text != "second" ||
		got[2].Error == nil || *got[2].Error != "boom" {
		t.Fatalf("failed preview lines = %+v", got)
	}

	// The limit is respected from the cached preview source, and zero hides it.
	limited := projector.ProjectWithDisplay(&session, BrowserToolDisplay{Layout: core.ToolOutputInline, OutputLines: 1}, nil)
	command = nil
	for _, entry := range limited.Entries {
		if entry.Role == "tool" && entry.StableID != nil && *entry.StableID == "item-2" {
			command = entry
		}
	}
	if command == nil || command.ToolPreview == nil || command.ToolPreview.Omitted != 9 ||
		len(command.ToolPreview.Head) != 0 || len(command.ToolPreview.Tail) != 0 {
		t.Fatalf("one-line preview = %+v", command)
	}
	hidden := projector.ProjectWithDisplay(&session, BrowserToolDisplay{Layout: core.ToolOutputInline, OutputLines: 0}, nil)
	for _, entry := range hidden.Entries {
		if entry.Role == "tool" && entry.ToolPreview != nil {
			t.Fatalf("zero output lines still previews %+v", entry.ToolPreview)
		}
	}
}

func TestInlineToolProjectionLoadsCompactedOutputForPreview(t *testing.T) {
	session := core.MaterializedSessionEmpty("inline-compacted")
	session.Transcript = append(session.Transcript, transcriptItem(1, core.TranscriptBodyTool{
		Call: transcriptCall(t, `{"toolCallId":"tool-1", "title":"Bash", "status":"completed", "kind":"execute",
			"content":[{"type":"diff", "path":"out.txt", "oldText":"", "newText":"changed"}]}`),
		Presentation: &core.ToolCallPresentation{
			Summary:        "printf",
			SourceKind:     core.ToolSummarySourceKindTitle,
			ToolKind:       acp.ToolKindExecute,
			SummaryVersion: transcript.ToolSummaryVersion,
			DetailTrimmed:  true,
		},
	}))
	session.AppliedEventOrdinal = 1
	full := core.MaterializedSessionEmpty("inline-compacted")
	full.Transcript = []*core.TranscriptItem{transcriptItem(1, core.TranscriptBodyTool{
		Call: transcriptCall(t, `{"toolCallId":"tool-1", "title":"Bash", "status":"completed", "kind":"execute",
			"rawInput":{"command":"printf"},
			"content":[{"type":"content", "content":{"type":"text", "text":"compacted output"}}]}`),
	})}
	fullEntries := MaterializedChatEntries(&full)
	projector := &BrowserTranscriptProjector{}
	projected := projector.ProjectWithDisplay(&session, BrowserToolDisplay{Layout: core.ToolOutputInline, OutputLines: 5}, func(entry *core.ChatEntry) *core.ChatEntry {
		if entry.StableID == nil || *entry.StableID != "item-1" {
			return nil
		}
		return &fullEntries[0]
	})
	if len(projected.Entries) != 1 || projected.Entries[0].ToolPreview == nil {
		t.Fatalf("compacted projection = %+v", projected.Entries)
	}
	preview := projected.Entries[0].ToolPreview
	if len(preview.Head) == 0 || preview.Head[0].Text != "compacted output" {
		t.Fatalf("compacted preview = %+v", preview)
	}
}

func TestGroupedToolsKeepIdentityAndAppendCursor(t *testing.T) {
	var entries []core.ChatEntry
	var key string
	for i := uint64(1); i <= 10; i++ {
		id := fmt.Sprintf("tool:%d", i)
		tool := core.ChatEntryTool(i, id, nil, core.ToolStatusRunning)
		tool.StableID = &id
		tool.ToolDetailTrimmed = i == 2
		entries = append(entries, tool)
		after := i - 1
		delta := BrowserTranscript(entries, i, 0, &after)
		if len(delta.Entries) != 1 || delta.Entries[0].ID != i || delta.Entries[0].StableID == nil || *delta.Entries[0].StableID != id || delta.Entries[0].ToolDetailTrimmed != tool.ToolDetailTrimmed {
			t.Fatalf("append %d: %#v", i, delta)
		}
		if i > 1 && delta.PresentationKey != key {
			t.Fatalf("append %d reset cursor", i)
		}
		key = delta.PresentationKey
	}
	inline := DefaultBrowserToolDisplay()
	inline.Layout = core.ToolOutputInline
	if browserTranscriptWithDisplay(entries, 10, 0, nil, inline, nil).PresentationKey == key {
		t.Fatal("inline layout kept grouped key")
	}
	entries = append(entries, core.ChatEntryPlain(11, core.ChatRoleThought, "latest"))
	folded := BrowserTranscript(entries, 11, 0, nil)
	if folded.PresentationKey == key || len(folded.Entries) != 11 || folded.Entries[0].ID != 11 {
		t.Fatalf("fold %#v", folded)
	}
	for i, e := range folded.Entries[1:] {
		if e.StableID == nil || *e.StableID != *entries[i].StableID {
			t.Fatalf("lost tool %d", i)
		}
	}
	entries[4].AwaitingApproval = true
	states := EntryCollapseStates(entries, TranscriptRenderModeRich, core.ToolOutputGrouped, nil)
	if states[4].Kind != EntryCollapseNone || states[0].End != 4 || states[5].End != 11 ||
		states[1].Kind != EntryCollapseGroupMember || states[1].Head != 0 ||
		states[10].Kind != EntryCollapseHidden || states[10].Head != 5 ||
		BrowserTranscript(entries, 11, 0, nil).PresentationKey == folded.PresentationKey {
		t.Fatalf("approval %#v", states)
	}
	entries[4].AwaitingApproval = false
	if BrowserTranscript(entries, 11, 0, nil).PresentationKey != folded.PresentationKey {
		t.Fatal("approval did not rejoin")
	}
}

// The browser draws history text as the server sends it, so the history
// entries remove the escape sequences, controls and bidirectional marks in an
// agent's reply and thoughts, which the transcript keeps.
func TestHistoryStripsDisplayControlsFromAgentText(t *testing.T) {
	chunks := []json.RawMessage{transcriptEncode(t, map[string]any{"content": map[string]string{"type": "text", "text": "abc\u202etxt.exe \x1b[31mred\x1b[0m\u0085 bell\x07"}})}
	page := core.TranscriptHistoryPage{Items: []*core.TranscriptItem{
		transcriptItem(1, core.TranscriptBodyAgent{Chunks: chunks}),
		transcriptItem(2, core.TranscriptBodyThought{Chunks: chunks}),
	}}
	history := HistoryEntries(&page, l10n.Localizer{})
	if len(history) != 2 || history[0].Text != "abctxt.exe red bell" || history[1].Text != "abctxt.exe red bell" {
		t.Fatalf("history with display controls: %#v", history)
	}
}

// A line too long for the browser is clipped for each reader: the marker that
// says so is in the reader's language, and the line with it still fits
// BrowserLineBytes and ends on a whole character, whatever the marker's
// length. That holds for text the browser only clips, for a line worded for
// the reader, whose length depends on the language, and for a tool's preview.
func TestAClippedBrowserLineEndsInTheReadersLanguage(t *testing.T) {
	markers := map[l10n.Language]string{
		l10n.English: "… [truncated]",
		"es":         "… [truncado]",
		"fr":         "… [tronqué]",
		"pt-BR":      "… [truncado]",
		// Longer than English, so the line keeps less of its text.
		l10n.Pseudo: l10n.For(l10n.Pseudo).T("… [truncated]"),
	}
	if len(markers[l10n.Pseudo]) <= len(markers[l10n.English]) {
		t.Errorf("the pseudo-language marker %q is no longer than English", markers[l10n.Pseudo])
	}
	// check is what a reader of language is shown of whole: whole when it
	// fits, otherwise as much of its start as fits whole characters beside the
	// marker.
	end := func(text string) string {
		start := max(0, len(text)-24)
		for start > 0 && !utf8.RuneStart(text[start]) {
			start--
		}
		return text[start:]
	}
	check := func(name string, language l10n.Language, got, whole string) {
		t.Helper()
		if len(whole) <= BrowserLineBytes {
			if got != whole {
				t.Errorf("%s in %s: a line that fits reads %d bytes ending %q", name, language, len(got), end(got))
			}
			return
		}
		kept, marked := strings.CutSuffix(got, markers[language])
		if !marked || !strings.HasPrefix(whole, kept) || !utf8.ValidString(got) || len(got) > BrowserLineBytes || len(got) <= BrowserLineBytes-utf8.UTFMax {
			t.Errorf("%s in %s: %d bytes, valid UTF-8 %t, ending %q", name, language, len(got), utf8.ValidString(got), end(got))
		}
	}
	project := func(items ...*core.TranscriptItem) []*BrowserTranscriptEntry {
		session := core.MaterializedSessionEmpty("clipped")
		session.Transcript = items
		session.AppliedEventOrdinal = uint64(len(items))
		return new(BrowserTranscriptProjector).ProjectWithDisplay(&session, BrowserToolDisplay{Layout: core.ToolOutputInline, OutputLines: 5}, nil).Entries
	}

	// Text an agent wrote, with every alignment of a 2-, 3- and 4-byte
	// character at the cut, and lines just short of and just past the limit.
	var texts []string
	for _, char := range []string{"é", "€", "😀"} {
		for pad := range utf8.UTFMax {
			texts = append(texts, strings.Repeat("a", pad)+strings.Repeat(char, 5_000/len(char)))
		}
	}
	texts = append(texts, strings.Repeat("a", BrowserLineBytes), strings.Repeat("a", BrowserLineBytes+1))
	// A line Mjolnir recorded with its words, which fits in English and not
	// in French.
	settings := l10n.Msg("%s %s", strings.Repeat("s", BrowserLineBytes-len(" Settings")), l10n.Msg("Settings"))
	// A failed command's row (#2793): a status that fits in English and not
	// in French, and output too long for any reader, in characters of
	// several bytes.
	fits := strings.Repeat("x", BrowserLineBytes-len("false\n\nexit status unavailable"))
	long := "x" + strings.Repeat("€", BrowserLineBytes)
	failed := func(position uint64, output string) *core.TranscriptItem {
		return transcriptItem(position, core.TranscriptBodyTool{
			Call:            transcriptCall(t, fmt.Sprintf(`{"toolCallId":"fail-%d","title":"false","status":"failed","_meta":{"hel.dev/fallback-terminal":true}}`, position)),
			TerminalOutputs: []core.TerminalOutputRecord{{TerminalID: "a", Output: core.PackedTextPlain(output)}},
		})
	}
	// A tool's preview: a long output line, and a long error.
	output := strings.Repeat("ü", BrowserLineBytes)
	diagnostic := "z" + strings.Repeat("😀", BrowserLineBytes/4)
	rows := project(
		transcriptItem(1, core.TranscriptBodySystem{Text: settings.English(), Words: &settings}),
		failed(2, fits),
		failed(3, long),
		transcriptItem(4, core.TranscriptBodyTool{Call: transcriptCall(t, fmt.Sprintf(`{"toolCallId":"out","title":"cat","status":"completed","kind":"execute","content":[{"type":"content","content":{"type":"text","text":%q}}]}`, output))}),
		transcriptItem(5, core.TranscriptBodyTool{Call: transcriptCall(t, fmt.Sprintf(`{"toolCallId":"err","title":"cat","status":"failed","kind":"execute","rawOutput":{"error":%q}}`, diagnostic))}),
	)
	if len(rows) != 5 || rows[3].ToolPreview == nil || rows[4].ToolPreview == nil {
		t.Fatalf("rows %v", rows)
	}
	for language := range markers {
		l := l10n.For(language)
		for i, text := range texts {
			agent := core.ChatEntryPlain(uint64(i), core.ChatRoleAgent, text)
			check(fmt.Sprintf("agent text %d", i), language, BrowserEntry(&agent).WordedIn(l).Lines[0], text)
		}
		check("worded system line", language, rows[0].WordedIn(l).Lines[0], settings.In(l))
		// The pseudo-language marks the formats that join a failed command's
		// pieces too, so its text is not a language's text.
		if language != l10n.Pseudo {
			status := l10n.Msg("exit status unavailable").In(l)
			check("failed command that fits in English", language, rows[1].WordedIn(l).Lines[0], "false\n"+fits+"\n"+status)
			check("long failed command", language, rows[2].WordedIn(l).Lines[0], "false\n"+long+"\n"+status)
		}
		check("tool output", language, rows[3].WordedIn(l).ToolPreview.Head[0].Text, output)
		var shownError string
		for _, line := range rows[4].WordedIn(l).ToolPreview.Head {
			if line.Error != nil {
				shownError = *line.Error
			}
		}
		check("tool error", language, shownError, diagnostic)
	}
}

func TestBrowserHistoryLocalInterruptPrecedesTailInterrupt(t *testing.T) {
	tool := transcriptItem(1, core.TranscriptBodyTool{
		Call: transcriptCall(t, `{"toolCallId":"test","title":"Run","status":"completed","kind":"execute"}`),
	})
	tool.LastChangedAtMs = 3
	marker := transcriptItem(2, core.TranscriptBodySystem{Text: "Interrupted"})
	marker.StableID = core.TurnInterruptedItemPrefix + "2"
	marker.CreatedAtMs = 2
	tail := int64(4)
	page := core.TranscriptHistoryPage{Items: []*core.TranscriptItem{tool, marker}, Frontier: 4, TailTurnInterruptedAtMs: &tail}
	history := BrowserHistoryEntries(&page, l10n.Localizer{}, DefaultBrowserToolDisplay())
	if got := *history[0].Tool.ToolStatus; got != ToolEndedAfterInterrupt {
		t.Fatalf("tool state %q, want %q", got, ToolEndedAfterInterrupt)
	}
}
