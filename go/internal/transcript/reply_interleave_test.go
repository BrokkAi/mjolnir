package transcript

import (
	"encoding/json"
	"fmt"
	"math/rand"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/BrokkAi/acp-go/schema"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// interleaveStep is one user prompt or agent update: a text chunk of reply id ("" for a
// reply without a name), or a tool call when tool is set.
type interleaveStep struct {
	id, text   string
	tool, user bool
}

type interleaveResult struct {
	live, rebuilt core.ContinuationEvidence
	open          *string
	lastReply     string
	lastOrdinal   uint64
	locator       []string
}

// replayInterleaved sends an initial prompt and then steps through both sides as a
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
	s.AssessmentContext = &history
	session := core.MaterializedSessionEmpty("isolated-interleaved-replies")
	prompt := func(id string) {
		s.AssessmentContext.User(id, []schema.ContentBlock{{Kind: schema.ContentBlockKindText, Text: &schema.TextContent{Text: "Fix it."}}})
		session.Transcript = append(session.Transcript, &core.TranscriptItem{
			StableID: "user:" + id,
			Body: core.TranscriptBodyUser{Content: []json.RawMessage{
				transcriptTestJSON(map[string]any{"type": "text", "text": "Fix it."}),
			}},
		})
	}
	prompt("0")
	for i, step := range steps {
		if step.user {
			prompt(fmt.Sprint(i + 1))
			continue
		}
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
		if rated {
			h := s.AssessmentContext
			end := len(h.Messages)
			if end > core.MaxMessages {
				t.Fatalf("step %d: %d messages", i, end)
			}
			if s.LastReplyItemID != "" && "agent:"+strings.TrimPrefix(h.Messages[end-1].ID, "agent:") != s.LastReplyItemID {
				t.Fatalf("step %d: last %q, relay %q", i, h.Messages[end-1].ID, s.LastReplyItemID)
			}
			for _, r := range slices.Backward(h.OpenReplies) {
				if r.State == core.OpenReplyEntry {
					end--
					if end < 0 || h.Messages[end].ID != r.ID {
						t.Fatalf("step %d: open reply %q does not match history %q", i, r.ID, h.Messages)
					}
				}
			}
		}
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

// checkExchanges compares the worker's and the daemon's entries as a set
// within each exchange, sorting each exchange's replies by ID in place: the
// worker orders replies by when each last drew, the daemon by where each
// began. Each reply is one joined entry on both sides.
func checkExchanges(t *testing.T, r interleaveResult) {
	t.Helper()
	for _, e := range []core.ContinuationEvidence{r.live, r.rebuilt} {
		for start := 0; start < len(e.Messages); {
			end := start + 1
			for end < len(e.Messages) && e.Messages[end].Role == "assistant" {
				end++
			}
			replies := e.Messages[start+1 : end]
			start = end
			slices.SortFunc(replies, func(a, b core.EvidenceMessage) int { return strings.Compare(a.ID, b.ID) })
			for i := 1; i < len(replies); i++ {
				if replies[i].ID == replies[i-1].ID {
					t.Fatalf("split reply %q", replies[i].ID)
				}
			}
		}
	}
	if !reflect.DeepEqual(r.live, r.rebuilt) {
		t.Fatalf("worker %s differs from daemon %s", interleaveSummary(r.live), interleaveSummary(r.rebuilt))
	}
}

func TestLiveHistoryRandomInterleavings(t *testing.T) {
	for _, seed := range []int64{3072, 3149} {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			rng := rand.New(rand.NewSource(seed))
			var steps []interleaveStep
			for exchange := range 5 {
				if exchange > 0 {
					steps = append(steps, interleaveStep{user: true})
				}
				for i := range 12 + rng.Intn(20) {
					id := fmt.Sprintf("%d-%c", exchange, 'A'+rng.Intn(4))
					if i > 0 && rng.Intn(6) == 0 {
						id = ""
					}
					text := fmt.Sprint(i)
					if i > 0 && rng.Intn(4) == 0 {
						text = "\x1b[0m"
					}
					steps = append(steps, interleaveStep{id: id, text: text})
				}
			}
			checkExchanges(t, replayInterleaved(t, true, steps))
		})
	}
}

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
			checkExchanges(t, r)
		})
	}
}

// The worker orders by last drawn write and keeps A over budget.
// The daemon orders by first position and drops A (#3149).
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
	if want := []string{"user:0", "agent:C", "agent:A"}; !reflect.DeepEqual(ids, want) || !r.live.AssistantHistoryOmitted ||
		r.lastReply != "agent:A" || len(r.locator) == 0 || r.locator[len(r.locator)-1] != "A" {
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
