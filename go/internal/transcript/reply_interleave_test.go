package transcript

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/BrokkAi/acp-go/schema"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// interleaveStep is one agent update: a text chunk of reply id ("" for a
// reply without a name), or a tool call when tool is set.
type interleaveStep struct {
	id, text string
	tool     bool
}

type interleaveResult struct {
	live, rebuilt core.ContinuationEvidence
	open          *string
	lastReply     string
	lastOrdinal   uint64
	locator       []string
}

// replayInterleaved sends one prompt and then steps through both sides as a
// session runs them: the worker's relay snapshot, which keeps the live
// assessment history, and the daemon's transcript projection, from which it
// rebuilds the evidence. With rated set, each chunk is journaled with the
// rating item the worker selects, as when the session has a classifier; and
// the snapshot is saved and restored between chunks.
func replayInterleaved(t *testing.T, rated bool, steps []interleaveStep) interleaveResult {
	t.Helper()
	s := core.NewRelaySnapshot("isolated-interleaved-replies")
	s.Execution = core.RelayExecutionStateRunning
	s.LastReplyItemKnown = true
	history := core.DefaultContextHistory()
	history.User("0", []schema.ContentBlock{{Kind: schema.ContentBlockKindText, Text: &schema.TextContent{Text: "Fix it."}}})
	s.AssessmentContext = &history
	session := core.MaterializedSessionEmpty("isolated-interleaved-replies")
	session.Transcript = append(session.Transcript, &core.TranscriptItem{
		StableID: "user:0",
		Body: core.TranscriptBodyUser{Content: []json.RawMessage{
			transcriptTestJSON(map[string]any{"type": "text", "text": "Fix it."}),
		}},
	})
	for i, step := range steps {
		update := schema.SessionUpdate{Kind: schema.SessionUpdateKindAgentMessageChunk}
		if step.tool {
			update = schema.SessionUpdate{Kind: schema.SessionUpdateKindToolCall, ToolCall: &schema.ToolCall{ToolCallID: schema.ToolCallId(fmt.Sprint("tool-", i)), Title: "build"}}
		} else {
			var id *string
			if step.id != "" {
				id = &step.id
			}
			update.AgentMessageChunk = projectionChunk(step.text, id)
		}
		ordinal := session.AppliedEventOrdinal + 1
		observation := core.RelayObservationSessionUpdate{Update: update}
		if rated {
			observation.RatingItem = s.MessageRatingItem(&update, ordinal)
		}
		if _, err := s.ApplySessionUpdate(&observation, ordinal, int64(ordinal)*100); err != nil {
			t.Fatal(err)
		}
		saved, err := json.Marshal(s)
		if err != nil {
			t.Fatal(err)
		}
		s = core.RelaySnapshot{}
		if err := json.Unmarshal(saved, &s); err != nil {
			t.Fatal(err)
		}
		projectionApplyObservation(t, &session, observation)
	}
	rebuilt, err := Evidence(&session)
	if err != nil {
		t.Fatalf("daemon evidence: %v", err)
	}
	live := s.AssessmentContext.Evidence()
	// The worker names a reply by its provider id, the transcript by its item.
	for i := range live.Messages {
		if m := &live.Messages[i]; m.Role == "assistant" && !strings.HasPrefix(m.ID, "agent:") {
			m.ID = "agent:" + m.ID
		}
	}
	return interleaveResult{
		live: live, rebuilt: rebuilt, open: s.AssessmentContext.OpenAssistantID,
		lastReply: s.LastReplyItemID, lastOrdinal: s.LastReplyItemOrdinal,
		locator: core.Build(s.AssessmentContext).MessageIDs,
	}
}

func interleaveSummary(e core.ContinuationEvidence) string {
	var parts []string
	for _, m := range e.Messages {
		text := m.Text
		if len(text) > 24 {
			text = fmt.Sprintf("%.12s…(%d bytes)", text, len(text))
		}
		parts = append(parts, fmt.Sprintf("%s=%q", m.ID, text))
	}
	return fmt.Sprintf("[%s] omitted=%t", strings.Join(parts, " "), e.AssistantHistoryOmitted)
}

// The live history keeps the window the daemon rebuilds from the
// transcript, which joins every fragment of one provider id into one item at
// the place where the reply began, however replies interleave.
func TestLiveHistoryJoinsInterleavedRepliesAsTheTranscriptDoes(t *testing.T) {
	cases := map[string][]interleaveStep{
		"escape split by another reply":         {{id: "A", text: "\x1b["}, {id: "B", text: "visible"}, {id: "A", text: "0m"}},
		"resumed visible reply":                 {{id: "A", text: "Hello "}, {id: "B", text: "Other."}, {id: "A", text: "world."}},
		"blank start drawn after another reply": {{id: "A", text: "\x1b[1m"}, {id: "B", text: "Other."}, {id: "A", text: "Done."}},
		"two blank starts":                      {{id: "A", text: "\x1b]0;a"}, {id: "B", text: "\x1b]0;b"}, {id: "C", text: "Third."}, {id: "B", text: "\x07Second."}, {id: "A", text: "\x07First."}},
		"resumed across a tool call":            {{id: "A", text: "Hello "}, {id: "B", text: "Other."}, {tool: true}, {id: "A", text: "world."}},
		"visible reply ends inside an escape":   {{id: "A", text: "Hi\x1b]0;t"}, {id: "B", text: "Other."}, {id: "A", text: "\x07"}},
	}
	// Without a classifier, text that names no reply continues the newest
	// reply that drew nothing, with that reply's open escape. (Where the
	// transcript's newest stream is another reply, the two still differ.)
	unrated := map[string][]interleaveStep{
		"unrated: unnamed text after a blank reply and a drawn one": {{id: "A", text: "\x1b["}, {id: "B", text: "visible"}, {text: " tail"}},
		"unrated: unnamed text ends a blank reply's escape":         {{id: "A", text: "hi"}, {id: "B", text: "\x1b["}, {text: "0m"}, {text: "Done."}},
	}
	for name, steps := range unrated {
		cases[name] = steps
	}
	for name, steps := range cases {
		t.Run(name, func(t *testing.T) {
			r := replayInterleaved(t, !strings.HasPrefix(name, "unrated: "), steps)
			open := "<nil>"
			if r.open != nil {
				open = *r.open
			}
			t.Logf("worker history:   %s open=%s locator=%q", interleaveSummary(r.live), open, r.locator)
			t.Logf("daemon evidence:  %s", interleaveSummary(r.rebuilt))
			if !reflect.DeepEqual(r.live, r.rebuilt) {
				t.Errorf("worker history differs from the daemon's evidence")
			}
		})
	}
}

// Over the budget, the worker keeps the turn's reply, the one the relay
// names, wherever it began; the daemon's evidence keeps the newest replies by
// where each began and drops it (#3149).
func TestLiveHistoryKeepsTheTurnsReplyOverTheBudget(t *testing.T) {
	big := func(c string, n int) string { return strings.Repeat(c, n) }
	r := replayInterleaved(t, true, []interleaveStep{
		{id: "A", text: big("a", 3*1024)}, {id: "B", text: big("b", 6*1024)}, {id: "C", text: big("c", 6*1024)}, {id: "A", text: big("d", 3*1024) + " Shall I commit?"},
	})
	t.Logf("worker history:   %s locator=%q", interleaveSummary(r.live), r.locator)
	t.Logf("daemon evidence:  %s", interleaveSummary(r.rebuilt))
	var ids []string
	for _, m := range r.live.Messages {
		ids = append(ids, m.ID)
	}
	if want := []string{"user:0", "agent:A", "agent:C"}; !reflect.DeepEqual(ids, want) || !r.live.AssistantHistoryOmitted ||
		r.lastReply != "agent:A" || len(r.locator) == 0 || r.locator[0] != "A" {
		t.Fatalf("worker history %q (omitted %v), last reply %q, locator %q", ids, r.live.AssistantHistoryOmitted, r.lastReply, r.locator)
	}
}

// The relay snapshot names the turn's reply only from text that draws: an
// escape sequence one reply leaves open stays open while another reply
// writes, so its end is not taken as visible text.
func TestLastReplyKeepsEachReplysOpenEscape(t *testing.T) {
	r := replayInterleaved(t, true, []interleaveStep{
		{id: "A", text: "answer"}, {id: "B", text: "\x1b]0;ti"}, {id: "A", text: " continued"}, {id: "B", text: "tle\x07"},
	})
	t.Logf("last reply %q at %d; worker history %s", r.lastReply, r.lastOrdinal, interleaveSummary(r.live))
	t.Logf("daemon evidence %s", interleaveSummary(r.rebuilt))
	if r.lastReply != "agent:A" {
		t.Errorf("last reply = %q at %d, want agent:A", r.lastReply, r.lastOrdinal)
	}
}
