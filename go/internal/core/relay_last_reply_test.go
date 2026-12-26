package core

import (
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	acpschema "github.com/BrokkAi/acp-go/schema"
)

func TestRelayLastReplyTextSelection(t *testing.T) {
	s := NewRelaySnapshot("s")
	s.Execution = RelayExecutionStateRunning
	s.resetLastReplyItem()
	send := func(text, rating string, ordinal uint64) bool {
		event := RelayObservationSessionUpdate{RatingItem: rating, Update: acpschema.SessionUpdate{Kind: acpschema.SessionUpdateKindAgentMessageChunk, AgentMessageChunk: &acpschema.ContentChunk{Content: credentialsTextBlock(text)}}}
		changed, err := s.ApplySessionUpdate(&event, ordinal, 0)
		if err != nil {
			t.Fatal(err)
		}
		return changed
	}
	if !s.LastReplyItemKnown || s.LastReplyItemID != "" {
		t.Fatal("reset")
	}
	send("answer", "agent:one", 3)
	send("  ", "agent:other", 4)
	if s.LastReplyItemID != "agent:one" || s.LastReplyItemOrdinal != 3 {
		t.Fatalf("reply: %+v", s)
	}
	// Idle trailing chunks arriving after turn completion must not overwrite the completed turn's reply.
	s.Execution = RelayExecutionStateIdle
	send("trailing", "agent:trailing", 5)
	if s.LastReplyItemID != "agent:one" || s.LastReplyItemOrdinal != 3 {
		t.Fatalf("idle trailing chunk overwrote reply: %+v", s)
	}
	s.Execution = RelayExecutionStateRunning
	send("unnamed", "", 6)
	if s.LastReplyItemKnown || s.LastReplyItemID != "" {
		t.Fatal("unnamed fallback")
	}
}

func TestRelayLastReplyNamedChunks(t *testing.T) {
	s := NewRelaySnapshot("s")
	s.Execution = RelayExecutionStateRunning
	s.resetLastReplyItem()
	idA := acpschema.MessageId("A")
	idB := acpschema.MessageId("B")
	chunkA := &acpschema.ContentChunk{MessageID: &idA, Content: credentialsTextBlock("one")}
	eventA := RelayObservationSessionUpdate{Update: acpschema.SessionUpdate{Kind: acpschema.SessionUpdateKindAgentMessageChunk, AgentMessageChunk: chunkA}}
	if _, err := s.ApplySessionUpdate(&eventA, 3, 0); err != nil {
		t.Fatal(err)
	}
	if s.LastReplyItemID != "agent:A" || s.LastReplyItemOrdinal != 3 || !s.LastReplyItemKnown {
		t.Fatal("named reply")
	}
	if _, err := s.ApplySessionUpdate(&eventA, 4, 0); err != nil {
		t.Fatal(err)
	}
	if s.LastReplyItemOrdinal != 3 {
		t.Fatal("token advanced named ordinal")
	}
	// Interleaved named messages A -> B -> A must select A with its resumed ordinal.
	chunkB := &acpschema.ContentChunk{MessageID: &idB, Content: credentialsTextBlock("two")}
	eventB := RelayObservationSessionUpdate{Update: acpschema.SessionUpdate{Kind: acpschema.SessionUpdateKindAgentMessageChunk, AgentMessageChunk: chunkB}}
	if _, err := s.ApplySessionUpdate(&eventB, 5, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ApplySessionUpdate(&eventA, 6, 0); err != nil {
		t.Fatal(err)
	}
	if s.LastReplyItemID != "agent:A" || s.LastReplyItemOrdinal != 6 {
		t.Fatalf("interleaved reply: %+v", s)
	}
	closing := RelayObservationSessionUpdate{RatingItem: "agent:A", Update: acpschema.SessionUpdate{Kind: acpschema.SessionUpdateKindToolCall}}
	if _, err := s.ApplySessionUpdate(&closing, 7, 0); err != nil {
		t.Fatal(err)
	}
	if s.LastReplyItemID != "agent:A" || s.LastReplyItemOrdinal != 6 {
		t.Fatal("tool replaced reply")
	}
	chunkA.Content = acpschema.ContentBlock{Kind: acpschema.ContentBlockKindImage}
	if _, err := s.ApplySessionUpdate(&eventA, 8, 0); err != nil {
		t.Fatal(err)
	}
	if s.LastReplyItemID != "agent:A" {
		t.Fatal("image replaced reply")
	}
	s.applyContextClearedAssessment(9)
	if !s.LastReplyItemKnown || s.LastReplyItemID != "" || s.LastReplyItemOrdinal != 9 {
		t.Fatalf("clear did not record clear ordinal: %+v", s)
	}
}

func TestRelayLastReplyAutonomousTurnReset(t *testing.T) {
	s := NewRelaySnapshot("s")
	s.LastReplyItemID, s.LastReplyItemOrdinal, s.LastReplyItemKnown = "agent:old", 4, true
	s.ApplyHarnessTurnStarted(10, 5)
	if !s.LastReplyItemKnown || s.LastReplyItemID != "" || s.LastReplyItemOrdinal != 0 {
		t.Fatal("autonomous turn did not reset")
	}
	s.LastReplyItemID, s.LastReplyItemOrdinal = "agent:new", 6
	s.ApplyHarnessTurnStarted(11, 7)
	if s.LastReplyItemID != "agent:new" || s.LastReplyItemOrdinal != 6 {
		t.Fatal("running turn lost reply")
	}
}

func TestRelayLastReplyPromptStarts(t *testing.T) {
	commands := []RelayCommand{RelayCommandPrompt{}, RelayCommandHandbackReminder{}, RelayCommandHoldFollowUp{}, RelayCommandMailboxWake{}, RelayCommandContinueAuthorizedWork{}, RelayCommandResumeAfterQuota{}}
	for _, command := range commands {
		t.Run(fmt.Sprintf("%T", command), func(t *testing.T) {
			s := NewRelaySnapshot("s")
			s.LastReplyItemID, s.LastReplyItemOrdinal, s.LastReplyItemKnown = "agent:old", 2, true
			s.HandledCommands["cmd"] = HandledRelayCommand{}
			s.Dispatches["cmd"] = RelayDispatchRecord{Command: command, State: RelayDispatchStateQueued}
			s.QueuedPrompts = append(s.QueuedPrompts, QueuedRelayPrompt{CommandID: "cmd"})
			if err := s.ApplyCommandStarted("cmd", 3, 3); err != nil {
				t.Fatal(err)
			}
			if s.LastReplyItemID != "" || s.LastReplyItemOrdinal != 0 || !s.LastReplyItemKnown {
				t.Fatal("prompt did not reset reply")
			}
		})
	}
}

// A reply that draws nothing (VisibleTextBlank) never names the turn's reply,
// however its text is split into chunks: an escape sequence left open by one
// chunk is still open in the next. The history keeps it; a relay restored
// without one, until the daemon seeds it, keeps the last reply's.
func TestRelayLastReplyIgnoresRepliesThatDrawNothingAtEverySplit(t *testing.T) {
	idA, idB := acpschema.MessageId("A"), acpschema.MessageId("B")
	chunk := func(id *acpschema.MessageId, rating, text string) RelayObservationSessionUpdate {
		return RelayObservationSessionUpdate{RatingItem: rating, Update: acpschema.SessionUpdate{Kind: acpschema.SessionUpdateKindAgentMessageChunk, AgentMessageChunk: &acpschema.ContentChunk{MessageID: id, Content: credentialsTextBlock(text)}}}
	}
	type reply struct {
		id     *acpschema.MessageId
		rating string
	}
	type replyPath struct {
		a, b     reply
		unseeded bool
	}
	paths := map[string]replyPath{
		"named":           {a: reply{id: &idA}, b: reply{id: &idB}},
		"rated":           {a: reply{rating: "agent:A"}, b: reply{rating: "agent:B"}},
		"unrated unnamed": {a: reply{id: &idA}, b: reply{}},
		// The journal rates chunks only with a history.
		"unseeded named":           {a: reply{id: &idA}, b: reply{id: &idB}, unseeded: true},
		"unseeded unrated unnamed": {a: reply{id: &idA}, b: reply{}, unseeded: true},
	}
	// replay sends A's visible answer at ordinal 3, then B's text split at
	// rune index split into chunks at ordinals 4 and 5 (one chunk when the
	// split is at either end).
	replay := func(t *testing.T, p replyPath, text string, split int) *RelaySnapshot {
		t.Helper()
		s := NewRelaySnapshot("s")
		s.Execution = RelayExecutionStateRunning
		s.resetLastReplyItem()
		if p.unseeded {
			s.AssessmentContext = nil
		}
		send := func(r reply, text string, ordinal uint64) {
			event := chunk(r.id, r.rating, text)
			if _, err := s.ApplySessionUpdate(&event, ordinal, 0); err != nil {
				t.Fatal(err)
			}
			if s.AssessmentContext == nil {
				return
			}
			// The relay's escape is that of the reply the chunk went to, as
			// the history lists it.
			written := r.rating
			switch {
			case r.id != nil:
				written = string(*r.id)
			case written == "":
				written = *s.AssessmentContext.OpenAssistantID
			}
			j := slices.IndexFunc(s.AssessmentContext.OpenReplies, func(o OpenReply) bool { return o.ID == written })
			if j < 0 || s.AssessmentContext.OpenReplies[j].Escape != s.ReplyEscape {
				t.Fatalf("relay escape %q, history's open replies %+v", s.ReplyEscape, s.AssessmentContext.OpenReplies)
			}
		}
		send(p.a, "answer", 3)
		runes := []rune(text)
		ordinal := uint64(4)
		for _, part := range []string{string(runes[:split]), string(runes[split:])} {
			if part != "" {
				send(p.b, part, ordinal)
				ordinal++
			}
		}
		return &s
	}
	blank := []string{
		"\x1b[0m",
		"\x1b]0;build title\x07",
		"\x1b]0;build title\x1b\\",
		"\u200f\u200e \n\x1b[1m\t\x1b[0m",
	}
	for name, path := range paths {
		for _, text := range blank {
			for split := range len([]rune(text)) + 1 {
				t.Run(fmt.Sprintf("%s/%q/%d", name, text, split), func(t *testing.T) {
					s := replay(t, path, text, split)
					if s.LastReplyItemID != "agent:A" || s.LastReplyItemOrdinal != 3 || !s.LastReplyItemKnown {
						t.Fatalf("reply = %q at %d (known %v), want agent:A at 3", s.LastReplyItemID, s.LastReplyItemOrdinal, s.LastReplyItemKnown)
					}
				})
			}
		}
	}
	// B draws "done" after an OSC title: it names the reply from the chunk
	// holding its first drawn rune.
	text := "\x1b]0;title\x07done"
	first := len([]rune(text)) - len("done")
	for split := range len([]rune(text)) + 1 {
		t.Run(fmt.Sprintf("visible/%d", split), func(t *testing.T) {
			s := replay(t, paths["named"], text, split)
			want := uint64(4)
			if split > 0 && split <= first {
				want = 5
			}
			if s.LastReplyItemID != "agent:B" || s.LastReplyItemOrdinal != want {
				t.Fatalf("reply = %q at %d, want agent:B at %d", s.LastReplyItemID, s.LastReplyItemOrdinal, want)
			}
		})
	}
}

// An escape left open by a reply without a name ends with that reply: the
// next unnamed reply after a tool call, a new turn or a cleared context
// draws its own text. A named reply's escape continues across a tool call.
// Without a classifier the chunks are unrated, and the relay names the
// unnamed reply only until the daemon seeds its history; the history then
// continues the open reply (a known divergence from the transcript). A rated
// chunk names its reply from the journal, as the transcript does.
func TestRelayLastReplyUnnamedEscapeEndsWithItsReply(t *testing.T) {
	idA, idB := acpschema.MessageId("A"), acpschema.MessageId("B")
	text := func(id *acpschema.MessageId, text string) *RelayObservationSessionUpdate {
		return &RelayObservationSessionUpdate{Update: acpschema.SessionUpdate{Kind: acpschema.SessionUpdateKindAgentMessageChunk, AgentMessageChunk: &acpschema.ContentChunk{MessageID: id, Content: credentialsTextBlock(text)}}}
	}
	toolCall := &RelayObservationSessionUpdate{Update: acpschema.SessionUpdate{Kind: acpschema.SessionUpdateKindToolCall, ToolCall: &acpschema.ToolCall{ToolCallID: "tool", Title: "build"}}}
	apply := func(t *testing.T, s *RelaySnapshot, event *RelayObservationSessionUpdate, ordinal uint64) bool {
		t.Helper()
		changed, err := s.ApplySessionUpdate(event, ordinal, 0)
		if err != nil {
			t.Fatal(err)
		}
		return changed
	}
	breaks := map[string]func(*testing.T, *RelaySnapshot){
		"tool call": func(t *testing.T, s *RelaySnapshot) {
			if !apply(t, s, toolCall, 5) {
				t.Fatal("closing the unnamed escape was not reported as a change")
			}
		},
		"next turn":       func(_ *testing.T, s *RelaySnapshot) { s.resetLastReplyItem() },
		"context cleared": func(_ *testing.T, s *RelaySnapshot) { s.applyContextClearedAssessment(5) },
	}
	for name, end := range breaks {
		t.Run(name, func(t *testing.T) {
			snapshot := NewRelaySnapshot("s")
			s := &snapshot
			s.Execution = RelayExecutionStateRunning
			s.resetLastReplyItem()
			s.AssessmentContext = nil
			apply(t, s, text(&idA, "answer"), 3)
			apply(t, s, text(nil, "\x1b]0;title"), 4)
			if s.LastReplyItemID != "agent:A" || !s.LastReplyItemKnown {
				t.Fatalf("open title named the reply: %+v", s)
			}
			end(t, s)
			apply(t, s, text(nil, "Done."), 6)
			if s.LastReplyItemKnown || s.ReplyEscape != "" {
				t.Fatalf("unnamed reply after %s drew nothing: known %v, escape %q", name, s.LastReplyItemKnown, s.ReplyEscape)
			}
		})
	}
	t.Run("rated", func(t *testing.T) {
		snapshot := NewRelaySnapshot("s")
		s := &snapshot
		s.Execution = RelayExecutionStateRunning
		s.resetLastReplyItem()
		rated := func(event *RelayObservationSessionUpdate, ordinal uint64) bool {
			event.RatingItem = s.MessageRatingItem(&event.Update, ordinal)
			return apply(t, s, event, ordinal)
		}
		rated(text(&idA, "answer"), 3)
		rated(text(nil, "\x1b]0;title"), 4)
		if !rated(toolCall, 5) {
			t.Fatal("the tool call ending the reply was not reported as a change")
		}
		rated(text(nil, "Done."), 6)
		if s.LastReplyItemID != "agent:6" || s.LastReplyItemOrdinal != 6 {
			t.Fatalf("unnamed reply after the tool call: reply %q at %d", s.LastReplyItemID, s.LastReplyItemOrdinal)
		}
	})
	t.Run("named across tool call", func(t *testing.T) {
		snapshot := NewRelaySnapshot("s")
		s := &snapshot
		s.Execution = RelayExecutionStateRunning
		s.resetLastReplyItem()
		apply(t, s, text(&idA, "answer"), 3)
		apply(t, s, text(&idB, "\x1b]0;ti"), 4)
		apply(t, s, toolCall, 5)
		apply(t, s, text(&idB, "tle\x07"), 6)
		if s.LastReplyItemID != "agent:A" || s.LastReplyItemOrdinal != 3 {
			t.Fatalf("reply = %q at %d, want agent:A at 3", s.LastReplyItemID, s.LastReplyItemOrdinal)
		}
	})
	// The transcript joins a named reply's fragments across turns too, so
	// the end of its title in the next turn draws nothing there either, and
	// the reply's text still waits for what it draws.
	// A completed turn ends the history's open replies; the relay keeps the
	// last reply's escape, so the end of its title in an autonomous turn
	// draws nothing either.
	t.Run("named across a completed turn", func(t *testing.T) {
		snapshot := NewRelaySnapshot("s")
		s := &snapshot
		s.Execution = RelayExecutionStateRunning
		s.resetLastReplyItem()
		history := DefaultContextHistory()
		history.User("0", []acpschema.ContentBlock{credentialsTextBlock("Fix it.")})
		s.AssessmentContext = &history
		apply(t, s, text(&idA, "answer"), 3)
		apply(t, s, text(&idB, "\x1b]0;ti"), 4)
		s.applyPromptCompletionAssessment("prompt", "end_turn", nil, 5, 0)
		if len(s.AssessmentContext.OpenReplies) != 0 {
			t.Fatalf("open replies after the turn: %+v", s.AssessmentContext.OpenReplies)
		}
		s.Execution = RelayExecutionStateIdle
		s.ApplyHarnessTurnStarted(0, 6)
		apply(t, s, text(&idB, "tle\x07"), 7)
		if s.LastReplyItemID != "" || !s.LastReplyItemKnown || len(s.AssessmentContext.Messages) != 2 {
			t.Fatalf("the end of B's title drew: reply %q (known %v), history %q", s.LastReplyItemID, s.LastReplyItemKnown, s.AssessmentContext.Messages)
		}
		apply(t, s, text(&idB, "Done."), 8)
		if got := s.AssessmentContext.Messages; s.LastReplyItemID != "agent:B" || len(got) != 3 || got[2].Text != "\x1b]tle\x07Done." {
			t.Fatalf("reply %q, history %q", s.LastReplyItemID, got)
		}
	})
	t.Run("named across a turn start", func(t *testing.T) {
		snapshot := NewRelaySnapshot("s")
		s := &snapshot
		s.Execution = RelayExecutionStateRunning
		s.resetLastReplyItem()
		history := DefaultContextHistory()
		history.User("0", []acpschema.ContentBlock{credentialsTextBlock("Fix it.")})
		s.AssessmentContext = &history
		apply(t, s, text(&idA, "answer"), 3)
		apply(t, s, text(&idB, "\x1b]0;ti"), 4)
		s.resetLastReplyItem()
		apply(t, s, text(&idB, "tle\x07"), 6)
		if s.LastReplyItemID != "" || !s.LastReplyItemKnown || len(s.AssessmentContext.Messages) != 2 {
			t.Fatalf("the end of B's title drew: reply %q (known %v), history %q", s.LastReplyItemID, s.LastReplyItemKnown, s.AssessmentContext.Messages)
		}
		apply(t, s, text(&idB, "Done."), 7)
		if got := s.AssessmentContext.Messages; s.LastReplyItemID != "agent:B" || len(got) != 3 || got[2].Text != "\x1b]0;title\x07Done." {
			t.Fatalf("reply %q, history %q", s.LastReplyItemID, got)
		}
	})
}

// A reply whose entry gave way to the budget leaves no state behind, in a
// long exchange whose autonomous turns a goal runs: when it resumes, in the
// same turn or a later one, it starts a new entry at the end, as on builds
// before #3072. The turn's reply A, which resumed after the others, keeps its
// entry; the daemon's evidence keeps B instead (#3149).
func TestRelayEvictedReplyLeavesNoState(t *testing.T) {
	snapshot := NewRelaySnapshot("s")
	s := &snapshot
	s.Execution = RelayExecutionStateRunning
	s.resetLastReplyItem()
	history := DefaultContextHistory()
	history.User("0", []acpschema.ContentBlock{credentialsTextBlock("Fix it.")})
	s.AssessmentContext = &history
	send := func(id, text string, ordinal uint64) {
		t.Helper()
		messageID := acpschema.MessageId(id)
		event := RelayObservationSessionUpdate{Update: acpschema.SessionUpdate{Kind: acpschema.SessionUpdateKindAgentMessageChunk, AgentMessageChunk: &acpschema.ContentChunk{MessageID: &messageID, Content: credentialsTextBlock(text)}}}
		if _, err := s.ApplySessionUpdate(&event, ordinal, 0); err != nil {
			t.Fatal(err)
		}
	}
	ids := func() []string {
		var ids []string
		for _, m := range s.AssessmentContext.Messages {
			ids = append(ids, m.ID)
		}
		for _, r := range s.AssessmentContext.OpenReplies {
			ids = append(ids, "open:"+r.ID)
		}
		return ids
	}
	send("P", "\x1b]0;p", 1)
	send("A", strings.Repeat("a", 3*1024), 2)
	send("B", strings.Repeat("b", 6*1024), 3)
	send("C", strings.Repeat("c", 6*1024), 4)
	send("A", strings.Repeat("d", 3*1024), 5)
	// B gave way, but P still owns its escape.
	send("P", "\x07", 6)
	if got := ids(); !slices.Equal(got, []string{"user:0", "C", "A", "open:P", "open:C", "open:A"}) {
		t.Fatalf("entries %q after B gave way", got)
	}
	s.resetLastReplyItem()
	send("B", "More.", 7)
	if got := ids(); !slices.Equal(got, []string{"user:0", "C", "A", "B", "open:P", "open:C", "open:A", "open:B"}) {
		t.Fatalf("entries %q after B resumed in the next turn", got)
	}
}

// A reply without a provider id can never continue once its stream ends, so
// it leaves no open escape and no waiting text behind, however many such
// replies a long turn writes; a named reply's state stays, since it may
// resume.
func TestRelayEndedUnnamedRepliesLeaveNoState(t *testing.T) {
	snapshot := NewRelaySnapshot("s")
	s := &snapshot
	s.Execution = RelayExecutionStateRunning
	s.resetLastReplyItem()
	history := DefaultContextHistory()
	history.User("0", []acpschema.ContentBlock{credentialsTextBlock("Fix it.")})
	s.AssessmentContext = &history
	ordinal := uint64(0)
	apply := func(update acpschema.SessionUpdate) {
		t.Helper()
		ordinal++
		event := RelayObservationSessionUpdate{Update: update, RatingItem: s.MessageRatingItem(&update, ordinal)}
		if _, err := s.ApplySessionUpdate(&event, ordinal, 0); err != nil {
			t.Fatal(err)
		}
	}
	chunk := func(id *acpschema.MessageId, text string) acpschema.SessionUpdate {
		return acpschema.SessionUpdate{Kind: acpschema.SessionUpdateKindAgentMessageChunk, AgentMessageChunk: &acpschema.ContentChunk{MessageID: id, Content: credentialsTextBlock(text)}}
	}
	named := acpschema.MessageId("A")
	apply(chunk(&named, "\x1b]0;a"))
	for i := range 50 {
		apply(chunk(nil, "\x1b]0;"+strings.Repeat("t", 5000)))
		apply(acpschema.SessionUpdate{Kind: acpschema.SessionUpdateKindToolCall, ToolCall: &acpschema.ToolCall{ToolCallID: acpschema.ToolCallId(fmt.Sprint("tool-", i)), Title: "build"}})
		if i%10 == 0 {
			s.resetLastReplyItem()
		}
	}
	if got := s.AssessmentContext.OpenReplies; len(got) != 1 || got[0].ID != "A" || got[0].Escape != "\x1b]" {
		t.Fatalf("open replies %+v", got)
	}
}

// Each reply's open escape lives with the reply in the history, so however
// many named replies a long exchange of autonomous turns writes, each ending
// inside an escape, the state stays as bounded as the entries are and the
// assessment checkpoint stays decodable.
func TestRelayNamedRepliesOpenEscapesStayWithinTheCheckpointBudget(t *testing.T) {
	snapshot := NewRelaySnapshot("s")
	s := &snapshot
	s.Execution = RelayExecutionStateRunning
	s.resetLastReplyItem()
	history := DefaultContextHistory()
	history.User("0", []acpschema.ContentBlock{credentialsTextBlock("Fix it.")})
	s.AssessmentContext = &history
	for i := range 5000 {
		id := acpschema.MessageId(fmt.Sprintf("msg_%060d", i))
		text := fmt.Sprintf("Step %d.\x1b]0;t", i)
		if i%2 == 1 {
			text = "\x1b]0;" + strings.Repeat("t", 200)
		}
		event := RelayObservationSessionUpdate{Update: acpschema.SessionUpdate{Kind: acpschema.SessionUpdateKindAgentMessageChunk, AgentMessageChunk: &acpschema.ContentChunk{MessageID: &id, Content: credentialsTextBlock(text)}}}
		if _, err := s.ApplySessionUpdate(&event, uint64(i+1), 0); err != nil {
			t.Fatal(err)
		}
		if i%20 == 0 {
			s.resetLastReplyItem()
		}
	}
	if n := len(s.AssessmentContext.OpenReplies); n > 2*MaxMessages {
		t.Fatalf("%d open replies", n)
	}
	encoded, err := json.Marshal(Checkpoint{Version: 1, Context: s.AssessmentContext, ReplyEscapeItem: s.ReplyEscapeItem, ReplyEscape: s.ReplyEscape})
	if err != nil {
		t.Fatal(err)
	}
	if len(encoded) > 256*1024 {
		t.Fatalf("assessment checkpoint of %d bytes", len(encoded))
	}
	if _, err := CheckpointDecode(json.RawMessage(encoded)); err != nil {
		t.Fatal(err)
	}
}

// Each answered form sets aside the replies before it, and the next reply
// starts a new entry. The history keeps only replies that drew nothing so far,
// however many forms the person answers without a prompt; the relay keeps the
// last reply's open escape.
func TestRelayAnsweredFormsLeaveNoOpenRepliesBehind(t *testing.T) {
	snapshot := NewRelaySnapshot("s")
	s := &snapshot
	s.Execution = RelayExecutionStateRunning
	s.resetLastReplyItem()
	history := DefaultContextHistory()
	history.User("0", []acpschema.ContentBlock{credentialsTextBlock("Fix it.")})
	s.AssessmentContext = &history
	for i := range 1000 {
		id := acpschema.MessageId(fmt.Sprint("msg_", i))
		event := RelayObservationSessionUpdate{Update: acpschema.SessionUpdate{Kind: acpschema.SessionUpdateKindAgentMessageChunk, AgentMessageChunk: &acpschema.ContentChunk{MessageID: &id, Content: credentialsTextBlock(fmt.Sprintf("Step %d.\x1b]0;t", i))}}}
		if _, err := s.ApplySessionUpdate(&event, uint64(i+1), 0); err != nil {
			t.Fatal(err)
		}
		editAssessmentContext(s, func(context *ContextHistory) { context.SetAsideReplies(true) })
	}
	if got := s.AssessmentContext.OpenReplies; len(got) != 0 || s.ReplyEscapeItem != "agent:msg_999" || s.ReplyEscape != "\x1b]" {
		t.Fatalf("open replies %+v, relay escape %q %q", got, s.ReplyEscapeItem, s.ReplyEscape)
	}
}

// While a goal runs, a completed turn leaves its replies open, so text the
// reply writes later still joins it. A dismissal of the turn's question sets
// aside the turn's replies, interleaved or not, and keeps those of the next
// goal turn, which go on.
func TestRelayDismissalSetsAsideACompletedGoalTurn(t *testing.T) {
	snapshot := NewRelaySnapshot("s")
	s := &snapshot
	s.Execution = RelayExecutionStateRunning
	s.Goal = GoalState{Known: true, Execution: &GoalExecution{Status: "running"}}
	s.resetLastReplyItem()
	history := DefaultContextHistory()
	history.User("0", []acpschema.ContentBlock{credentialsTextBlock("Fix it.")})
	s.AssessmentContext = &history
	ordinal := uint64(0)
	send := func(id, text string) {
		t.Helper()
		ordinal++
		messageID := acpschema.MessageId(id)
		event := RelayObservationSessionUpdate{Update: acpschema.SessionUpdate{Kind: acpschema.SessionUpdateKindAgentMessageChunk, AgentMessageChunk: &acpschema.ContentChunk{MessageID: &messageID, Content: credentialsTextBlock(text)}}}
		if _, err := s.ApplySessionUpdate(&event, ordinal, 0); err != nil {
			t.Fatal(err)
		}
	}
	visible := func() []string {
		var shown []string
		for _, m := range s.AssessmentContext.ReaderView().Messages {
			shown = append(shown, m.ID+"="+m.Text)
		}
		return shown
	}
	send("Q", "Shall I ")
	send("B", "Report.")
	send("Q", "commit?")
	ordinal++
	s.applyPromptCompletionAssessment("prompt", "end_turn", nil, ordinal, 0)
	send("Q", " Waiting.")
	send("X", "Next ")
	send("Y", "Other.")
	send("X", "step.")
	editAssessmentContext(s, func(context *ContextHistory) { context.SetAsideReplies(false) })
	if got, want := visible(), []string{"user:0=Fix it.", "Y=Other.", "X=Next step."}; !slices.Equal(got, want) {
		t.Fatalf("visible %q, want %q", got, want)
	}
	send("X", " Done.")
	if got, want := visible(), []string{"user:0=Fix it.", "Y=Other.", "X=Next step. Done."}; !slices.Equal(got, want) {
		t.Fatalf("after X went on: visible %q, want %q", got, want)
	}
}

// Unrated text that names no reply is a reply of its own to the relay: an
// escape such text leaves open while the turn is idle ends at the next turn
// start, so the first unnamed text of the new turn draws, as on builds before
// #3072, although the history continues the reply that wrote last (#3147).
func TestRelayUnratedUnnamedEscapeEndsAtATurnStart(t *testing.T) {
	snapshot := NewRelaySnapshot("s")
	s := &snapshot
	s.Execution = RelayExecutionStateRunning
	s.resetLastReplyItem()
	history := DefaultContextHistory()
	history.User("0", []acpschema.ContentBlock{credentialsTextBlock("Fix it.")})
	s.AssessmentContext = &history
	send := func(id *acpschema.MessageId, text string, ordinal uint64) {
		t.Helper()
		event := RelayObservationSessionUpdate{Update: acpschema.SessionUpdate{Kind: acpschema.SessionUpdateKindAgentMessageChunk, AgentMessageChunk: &acpschema.ContentChunk{MessageID: id, Content: credentialsTextBlock(text)}}}
		if _, err := s.ApplySessionUpdate(&event, ordinal, 0); err != nil {
			t.Fatal(err)
		}
	}
	idA := acpschema.MessageId("A")
	send(&idA, "answer", 1)
	s.Execution = RelayExecutionStateIdle
	send(nil, "\x1b]0;title", 2)
	s.ApplyHarnessTurnStarted(0, 3)
	send(nil, "Done.", 4)
	if s.LastReplyItemKnown || s.ReplyEscape != "" {
		t.Fatalf("unnamed text after the turn start drew nothing: reply %q (known %v), escape %q", s.LastReplyItemID, s.LastReplyItemKnown, s.ReplyEscape)
	}
}

// A provider may name a reply agent:foo, the form the relay gives its items.
// The reply keeps its own open escape, rated or not, through text that names
// it and, rated, text that names no reply.
func TestRelayReplyNamedLikeAnItemKeepsItsEscape(t *testing.T) {
	for _, rated := range []bool{false, true} {
		snapshot := NewRelaySnapshot("s")
		s := &snapshot
		s.Execution = RelayExecutionStateRunning
		s.resetLastReplyItem()
		history := DefaultContextHistory()
		history.User("0", []acpschema.ContentBlock{credentialsTextBlock("Fix it.")})
		s.AssessmentContext = &history
		foo := acpschema.MessageId("agent:foo")
		send := func(id *acpschema.MessageId, text string, ordinal uint64) {
			t.Helper()
			event := RelayObservationSessionUpdate{Update: acpschema.SessionUpdate{Kind: acpschema.SessionUpdateKindAgentMessageChunk, AgentMessageChunk: &acpschema.ContentChunk{MessageID: id, Content: credentialsTextBlock(text)}}}
			if rated {
				event.RatingItem = s.MessageRatingItem(&event.Update, ordinal)
			}
			if _, err := s.ApplySessionUpdate(&event, ordinal, 0); err != nil {
				t.Fatal(err)
			}
		}
		send(&foo, "Hi.\x1b]0;ti", 1)
		// A rated chunk naming no reply continues the open stream.
		continued := &foo
		if rated {
			continued = nil
		}
		send(continued, "tle", 2)
		send(&foo, "\x07", 3)
		if s.LastReplyItemID != "agent:agent:foo" || s.LastReplyItemOrdinal != 1 {
			t.Fatalf("rated %v: the end of the title drew: reply %q at %d", rated, s.LastReplyItemID, s.LastReplyItemOrdinal)
		}
		send(&foo, " Done.", 4)
		want := []EvidenceMessage{
			{ID: "user:0", Role: "user", Text: "Fix it."},
			{ID: "agent:foo", Role: "assistant", Text: "Hi.\x1b]0;title\x07 Done."},
		}
		if got := s.AssessmentContext.Messages; !reflect.DeepEqual(got, want) {
			t.Fatalf("rated %v: history %q", rated, got)
		}
	}
}

// A relay snapshot and history stored by a build before #3072 hold one
// reply's open escape and one reply that drew nothing. The next chunks read
// them as that build would have, and resumed replies then join their
// entries.
func TestRelayAdoptsTheSingleReplyStateOfEarlierBuilds(t *testing.T) {
	stored := NewRelaySnapshot("s")
	stored.Execution = RelayExecutionStateRunning
	stored.LastReplyItemID, stored.LastReplyItemOrdinal, stored.LastReplyItemKnown = "agent:A", 3, true
	stored.ReplyEscapeItem, stored.ReplyEscape = "agent:B", "\x1b]"
	history := DefaultContextHistory()
	history.User("0", []acpschema.ContentBlock{credentialsTextBlock("Fix it.")})
	open := "A"
	history.Messages = append(history.Messages, EvidenceMessage{ID: "A", Role: "assistant", Text: "answer"})
	history.OpenAssistantID = &open
	history.PendingAssistantID, history.PendingAssistantText, history.PendingAssistantEscape = "B", "\x1b]0;ti", "\x1b]"
	stored.AssessmentContext = &history
	saved, err := json.Marshal(stored)
	if err != nil {
		t.Fatal(err)
	}
	var s RelaySnapshot
	if err := json.Unmarshal(saved, &s); err != nil {
		t.Fatal(err)
	}
	send := func(id, text string, ordinal uint64) {
		t.Helper()
		messageID := acpschema.MessageId(id)
		event := RelayObservationSessionUpdate{Update: acpschema.SessionUpdate{Kind: acpschema.SessionUpdateKindAgentMessageChunk, AgentMessageChunk: &acpschema.ContentChunk{MessageID: &messageID, Content: credentialsTextBlock(text)}}}
		if _, err := s.ApplySessionUpdate(&event, ordinal, 0); err != nil {
			t.Fatal(err)
		}
	}
	send("B", "tle\x07", 5)
	if s.LastReplyItemID != "agent:A" || s.LastReplyItemOrdinal != 3 || len(s.AssessmentContext.Messages) != 2 {
		t.Fatalf("the end of B's title drew: reply %q at %d, history %q", s.LastReplyItemID, s.LastReplyItemOrdinal, s.AssessmentContext.Messages)
	}
	send("B", "Done.", 6)
	send("A", " More.", 7)
	want := []EvidenceMessage{
		{ID: "user:0", Role: "user", Text: "Fix it."},
		{ID: "B", Role: "assistant", Text: "\x1b]0;title\x07Done."},
		{ID: "A", Role: "assistant", Text: "answer More."},
	}
	if got := s.AssessmentContext.Messages; !reflect.DeepEqual(got, want) || s.LastReplyItemID != "agent:A" ||
		s.ReplyEscapeItem != "" || s.ReplyEscape != "" || s.AssessmentContext.PendingAssistantID != "" {
		t.Fatalf("history %q, reply %q, legacy escape %q %q", got, s.LastReplyItemID, s.ReplyEscapeItem, s.ReplyEscape)
	}
}

func TestReplyAtMessageLimit(t *testing.T) {
	for _, tc := range []struct{ name, start, next, end, want string }{
		{"first draw", " ", "A", "", "A"},
		{"escape terminator", "\x1b[", "C", "0m", "C"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := DefaultContextHistory()
			for i := range MaxMessages - 1 {
				h.User(fmt.Sprint(i), []acpschema.ContentBlock{credentialsTextBlock("Go.")})
			}
			a, b := "A", "B"
			h.Assistant(&a, 1, tc.start, "")
			h.Assistant(&b, 2, "Report.", "")
			h.Assistant(&tc.next, 3, "Done.", "")
			if tc.end != "" {
				h.Assistant(&a, 4, tc.end, "")
			}
			e := h.Evidence()
			if err := e.Validate(); err != nil {
				t.Errorf("evidence: %v", err)
			}
			if len(h.Messages) != MaxMessages || h.Messages[len(h.Messages)-1].ID != tc.want || !e.AssistantHistoryOmitted || h.FinalReplyOmitted {
				t.Fatalf("messages=%d last=%q omitted=%t final omitted=%t", len(h.Messages), h.Messages[len(h.Messages)-1].ID, e.AssistantHistoryOmitted, h.FinalReplyOmitted)
			}
		})
	}
}
