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
// reply without a name), a chunk of it with media's content when media is
// set, or a tool call, thought or plan, each of which ends every open reply.
type interleaveStep struct {
	id, text                  string
	media                     *schema.ContentBlock
	tool, user, thought, plan bool
}

// interleaveMedia is one content block of each kind other than text.
var interleaveMedia = []schema.ContentBlock{
	{Kind: schema.ContentBlockKindImage, Image: &schema.ImageContent{Data: "YQ==", MimeType: "image/png"}},
	{Kind: schema.ContentBlockKindAudio, Audio: &schema.AudioContent{Data: "YQ==", MimeType: "audio/wav"}},
	{Kind: schema.ContentBlockKindResourceLink, ResourceLink: &schema.ResourceLink{Name: "log", URI: "https://example.com/log"}},
	{Kind: schema.ContentBlockKindResource, Resource: &schema.EmbeddedResource{Resource: schema.EmbeddedResourceResource{
		TextResourceContents: &schema.TextResourceContents{Text: "Resource text.", URI: "file:///log"},
	}}},
}

type interleaveResult struct {
	live, rebuilt core.ContinuationEvidence
	rebuiltErr    error
	open          *string
	lastReply     string
	lastOrdinal   uint64
	locator       []string
}

// replayInterleaved sends an initial prompt and then steps through both sides as a
// session runs them: the worker's relay snapshot, which keeps the live
// assessment history, and the daemon's transcript projection, from which it
// rebuilds the evidence. Each update is journaled with the item the worker
// selects, rated when rated is set, as when the session has a classifier;
// and the snapshot is saved and restored between chunks. After each chunk both
// sides must have put its text in the same item, the relay's last reply
// must be the history's, and a session without a classifier has no rating
// to run.
func replayInterleaved(t *testing.T, rated bool, steps []interleaveStep) interleaveResult {
	t.Helper()
	s := core.NewRelaySnapshot("isolated-interleaved-replies")
	s.Execution = core.RelayExecutionStateRunning
	s.LastReplyItemKnown = true
	history := core.DefaultContextHistory()
	s.AssessmentContext = &history
	session := core.MaterializedSessionEmpty("isolated-interleaved-replies")
	session.Execution = core.MaterializedExecutionStateRunning{}
	// A prompt takes the next relay ordinal, as the projection records it.
	prompt := func(id string) {
		s.AssessmentContext.User(id, []schema.ContentBlock{{Kind: schema.ContentBlockKindText, Text: &schema.TextContent{Text: "Fix it."}}})
		session.AppliedEventOrdinal++
		session.Transcript = append(session.Transcript, &core.TranscriptItem{
			StableID: "user:" + id,
			Position: session.AppliedEventOrdinal,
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
		switch {
		case step.tool:
			update = schema.SessionUpdate{Kind: schema.SessionUpdateKindToolCall, ToolCall: &schema.ToolCall{ToolCallID: schema.ToolCallId(fmt.Sprint("tool-", i)), Title: "build"}}
		case step.thought:
			update = schema.SessionUpdate{Kind: schema.SessionUpdateKindAgentThoughtChunk, AgentThoughtChunk: projectionChunk("Thinking.", nil)}
		case step.plan:
			update = schema.SessionUpdate{Kind: schema.SessionUpdateKindPlan, Plan: &schema.Plan{Entries: []schema.PlanEntry{{
				Content: "Build", Priority: schema.PlanEntryPriorityHigh, Status: schema.PlanEntryStatusInProgress,
			}}}}
		default:
			var id *string
			if step.id != "" {
				id = &step.id
			}
			update.AgentMessageChunk = projectionChunk(step.text, id)
			if step.media != nil {
				update.AgentMessageChunk.Content = *step.media
			}
		}
		ordinal := session.AppliedEventOrdinal + 1
		observation := core.RelayObservationSessionUpdate{Update: update}
		s.RecordReplyItem(&observation, ordinal, rated)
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
		h := s.AssessmentContext
		if !rated && len(s.PendingRatings) != 0 {
			t.Fatalf("step %d: a session without a classifier rates %d replies", i, len(s.PendingRatings))
		}
		if update.AgentMessageChunk != nil && step.media == nil {
			if worker, daemon := interleaveItemID(h.LastReplyID), interleaveItemOf(session, ordinal); worker != daemon {
				t.Fatalf("step %d: the worker gives the text to %s, the daemon to %s", i, worker, daemon)
			}
		}
		if open := h.OpenAssistantID; open != nil && (!s.LastReplyItemKnown || s.LastReplyItemID != interleaveItemID(*open)) {
			t.Fatalf("step %d: the relay's last reply is %q (known %v), the history's %q", i, s.LastReplyItemID, s.LastReplyItemKnown, *open)
		}
		if rated {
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
	// The turn ends: the daemon reads only replies that finished streaming.
	for _, item := range session.Transcript {
		switch body := item.Body.(type) {
		case core.TranscriptBodyAgent:
			body.Streaming = false
			item.Body = body
		case core.TranscriptBodyThought:
			body.Streaming = false
			item.Body = body
		default:
		}
	}
	rebuilt, rebuiltErr := Evidence(&session)
	live := s.AssessmentContext.Evidence()
	// The worker names a reply by its provider id, the transcript by its item.
	for i := range live.Messages {
		if m := &live.Messages[i]; m.Role == "assistant" && !strings.HasPrefix(m.ID, "agent:") {
			m.ID = "agent:" + m.ID
		}
	}
	return interleaveResult{
		live: live, rebuilt: rebuilt, rebuiltErr: rebuiltErr, open: s.AssessmentContext.OpenAssistantID,
		lastReply: s.LastReplyItemID, lastOrdinal: s.LastReplyItemOrdinal,
		locator: core.Build(s.AssessmentContext).MessageIDs,
	}
}

// interleaveItemID is the transcript item of a reply the history names: a
// named reply by its provider id.
func interleaveItemID(id string) string {
	if strings.HasPrefix(id, "agent:") {
		return id
	}
	return "agent:" + id
}

// interleaveItemOf is the transcript item that took the chunk of event
// ordinal.
func interleaveItemOf(session core.MaterializedSession, ordinal uint64) string {
	for _, item := range session.Transcript {
		if item.LatestContentEventOrdinal != nil && *item.LatestContentEventOrdinal == ordinal {
			return item.StableID
		}
	}
	return "<none>"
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

// checkExchanges compares the worker's and the daemon's evidence. The
// daemon refuses it when a reply of the latest exchange was written after a
// later one began, since the store keeps no record of which of its writes
// drew (#3203); otherwise the latest exchange matches in order. Earlier
// exchanges compare as sets, sorting each one's replies by ID in place: there
// the worker orders replies by when each last drew, the daemon by where each
// began.
// Each reply is one joined entry on both sides.
func checkExchanges(t *testing.T, r interleaveResult) {
	t.Helper()
	if r.rebuiltErr != nil {
		if refusedUnplaceable(r.rebuiltErr) {
			return
		}
		t.Fatalf("daemon evidence: %v", r.rebuiltErr)
	}
	for _, e := range []core.ContinuationEvidence{r.live, r.rebuilt} {
		latest := len(e.Messages)
		for latest > 0 && e.Messages[latest-1].Role == "assistant" {
			latest--
		}
		for start := 0; start < len(e.Messages); {
			end := start + 1
			for end < len(e.Messages) && e.Messages[end].Role == "assistant" {
				end++
			}
			replies := e.Messages[start+1 : end]
			if start != latest-1 {
				slices.SortFunc(replies, func(a, b core.EvidenceMessage) int { return strings.Compare(a.ID, b.ID) })
			}
			start = end
			for i := 1; i < len(replies); i++ {
				if slices.ContainsFunc(replies[:i], func(m core.EvidenceMessage) bool { return m.ID == replies[i].ID }) {
					t.Fatalf("split reply %q", replies[i].ID)
				}
			}
		}
	}
	if !reflect.DeepEqual(r.live, r.rebuilt) {
		t.Fatalf("worker %s differs from daemon %s", interleaveSummary(r.live), interleaveSummary(r.rebuilt))
	}
}

// refusedUnplaceable says whether the daemon refused evidence because a
// reply was written after a later one began, which a seed cannot place.
func refusedUnplaceable(err error) bool {
	return strings.Contains(err.Error(), "resumed after a later reply began") ||
		strings.Contains(err.Error(), "resumed across the latest prompt")
}

// With media set, some text chunks are chunks of another kind instead, and
// with settled set, each reply of the last exchange has an ID of its own, so
// none resumes after another and the daemon must place them all; both are
// chosen without drawing from rng so each seed keeps its other steps.
func TestLiveHistoryRandomInterleavings(t *testing.T) {
	for _, rated := range []bool{true, false} {
		for _, seed := range []int64{3072, 3147, 3149} {
			for _, media := range []bool{false, true} {
				for _, settled := range []bool{false, true} {
					t.Run(fmt.Sprintf("rated %v seed %d media %v settled %v", rated, seed, media, settled), func(t *testing.T) {
						rng := rand.New(rand.NewSource(seed))
						var steps []interleaveStep
						for exchange := range 5 {
							if exchange > 0 {
								steps = append(steps, interleaveStep{user: true})
							}
							for i := range 12 + rng.Intn(20) {
								id := fmt.Sprintf("%d-%c", exchange, 'A'+rng.Intn(4))
								if settled && exchange == 4 {
									id = fmt.Sprintf("%d-%d", exchange, i)
								}
								if i > 0 && rng.Intn(6) == 0 {
									id = ""
								}
								text := fmt.Sprint(i)
								if i > 0 && rng.Intn(4) == 0 {
									text = "\x1b[0m"
								}
								step := interleaveStep{id: id, text: text}
								if i > 0 {
									switch rng.Intn(16) {
									case 0:
										step = interleaveStep{tool: true}
									case 1:
										step = interleaveStep{thought: true}
									case 2:
										step = interleaveStep{plan: true}
									case 3, 4:
										if media {
											step.media = &interleaveMedia[i%len(interleaveMedia)]
										}
									default:
									}
								}
								steps = append(steps, step)
							}
						}
						r := replayInterleaved(t, rated, steps)
						if settled && r.rebuiltErr != nil {
							t.Fatalf("daemon evidence: %v", r.rebuiltErr)
						}
						checkExchanges(t, r)
					})
				}
			}
		}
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
		"reply of an image alone":               {{id: "A", text: "One."}, {id: "B", media: &interleaveMedia[0]}},
		"image between an escape's chunks":      {{id: "A", text: "\x1b]0;t"}, {id: "A", media: &interleaveMedia[0]}, {id: "A", text: "\x07Done."}},
	}
	// Without a classifier, text that names no reply continues the reply
	// that wrote last, with that reply's open escape, until a tool call,
	// thought or plan ends it (#3147).
	unrated := map[string][]interleaveStep{
		"unrated: unnamed text after a blank reply and a drawn one": {{id: "A", text: "\x1b["}, {id: "B", text: "visible"}, {text: " tail"}},
		"unrated: unnamed text ends a blank reply's escape":         {{id: "A", text: "hi"}, {id: "B", text: "\x1b["}, {text: "0m"}, {text: "Done."}},
		"unrated: unnamed text after a resumed reply":               {{id: "A", text: "One."}, {id: "B", text: "Two."}, {id: "A", text: " More."}, {text: " Tail."}},
		"unrated: unnamed text after a tool call":                   {{id: "A", text: "One."}, {tool: true}, {text: "Two."}},
		"unrated: unnamed text after a thought":                     {{text: "One."}, {thought: true}, {text: "Two."}},
		"unrated: unnamed text after a plan":                        {{text: "One."}, {plan: true}, {text: "Two."}},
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
			// After the person's next prompt and its reply, the replies are
			// an earlier exchange and the daemon seeds again.
			r = replayInterleaved(t, !strings.HasPrefix(name, "unrated: "), append(slices.Clone(steps), interleaveStep{user: true}, interleaveStep{id: "Z", text: "Next."}))
			if r.rebuiltErr != nil {
				t.Fatalf("daemon evidence after the next prompt: %v", r.rebuiltErr)
			}
			checkExchanges(t, r)
		})
	}
}

// Text that names no reply continues a reply begun with an image, or with
// content of another kind, on both sides, rated or not (#3147). Neither
// side's evidence holds that content: B is "Two." in both (#3250).
func TestTextAfterAReplyBegunWithMediaJoinsIt(t *testing.T) {
	for _, rated := range []bool{true, false} {
		for i := range interleaveMedia {
			r := replayInterleaved(t, rated, []interleaveStep{{id: "A", text: "One."}, {id: "B", media: &interleaveMedia[i]}, {text: "Two."}})
			checkSame(t, r)
		}
	}
}

// checkSame compares the worker's and the daemon's evidence exactly, order
// included.
func checkSame(t *testing.T, r interleaveResult) {
	t.Helper()
	if r.rebuiltErr != nil {
		t.Fatalf("daemon evidence: %v", r.rebuiltErr)
	}
	if !reflect.DeepEqual(r.live, r.rebuilt) {
		t.Fatalf("worker %s differs from daemon %s", interleaveSummary(r.live), interleaveSummary(r.rebuilt))
	}
}

// seededLocator is the question locator's reply IDs over the history the
// daemon seeds a worker with (continuationService.startSeed).
func seededLocator(e core.ContinuationEvidence) []string {
	return core.Build(&core.ContextHistory{Messages: e.Messages, AuthorizationComplete: true, AssistantHistoryOmitted: e.AssistantHistoryOmitted}).MessageIDs
}

// A reply that resumes after a later one began may be the turn's reply: the
// worker moves it last each time it draws, but the store keeps no record of
// which of its writes drew, so a chunk that draws nothing reads the same. The
// daemon refuses the evidence rather than place the reply where it began,
// where it would sit before later replies and could fall outside the
// question locator's last 32 (#3203), and it never moves the reply last
// for a chunk that draws nothing. Once the person's next prompt is answered
// the replies are an earlier exchange and the daemon seeds again.
func TestDaemonRefusesEvidenceWhenAReplyResumesAfterALaterOne(t *testing.T) {
	big := func(c string, n int) string { return strings.Repeat(c, n) }
	question := " Shall I commit?"
	many := []interleaveStep{{id: "A", text: "Looking."}}
	for i := range 32 {
		many = append(many, interleaveStep{id: fmt.Sprint("B", i), text: fmt.Sprint(i)})
	}
	drawing := map[string][]interleaveStep{
		"resumed": {{id: "A", text: "Looking."}, {id: "B", text: "Tests pass."}, {id: "A", text: question}},
		"resumed over the budget": {
			{id: "A", text: big("a", 3*1024)}, {id: "B", text: big("b", 6*1024)}, {id: "C", text: big("c", 6*1024)},
			{id: "A", text: big("d", 3*1024-len(question)) + question},
		},
		"resumed after 32 replies": append(slices.Clone(many), interleaveStep{id: "A", text: question}),
	}
	nonDrawing := map[string]interleaveStep{"escape": {id: "A", text: "\x1b[0m"}, "line break": {id: "A", text: "\n"}}
	for i, media := range interleaveMedia {
		nonDrawing[fmt.Sprint("media ", i)] = interleaveStep{id: "A", media: &media}
	}
	for name, step := range nonDrawing {
		drawing["nothing drawn: "+name] = []interleaveStep{{id: "A", text: "Tests pass."}, {id: "B", text: "Shall I commit?"}, step}
	}
	for name, steps := range drawing {
		t.Run(name, func(t *testing.T) {
			r := replayInterleaved(t, true, steps)
			t.Logf("worker history:   %s locator=%q", interleaveSummary(r.live), r.locator)
			want := "A"
			if strings.HasPrefix(name, "nothing drawn: ") {
				want = "B"
			}
			if r.lastReply != "agent:"+want || len(r.locator) == 0 || r.locator[len(r.locator)-1] != want {
				t.Fatalf("last reply %q, worker locator %q, want %s last", r.lastReply, r.locator, want)
			}
			if r.rebuiltErr == nil || !strings.Contains(r.rebuiltErr.Error(), "resumed after a later reply began") {
				t.Fatalf("daemon evidence %s, %v", interleaveSummary(r.rebuilt), r.rebuiltErr)
			}
			// An earlier exchange's replies give way to the budget by where
			// each began, not by when each last drew, so only the seed and
			// its last entry are compared.
			r = replayInterleaved(t, true, append(slices.Clone(steps), interleaveStep{user: true}, interleaveStep{id: "Z", text: "Next."}))
			if n := len(r.rebuilt.Messages); r.rebuiltErr != nil || r.rebuilt.Messages[n-1].ID != "agent:Z" {
				t.Fatalf("daemon evidence after the next prompt %s, %v", interleaveSummary(r.rebuilt), r.rebuiltErr)
			}
		})
	}
}

// A reply over the entry size is kept by its head and tail on both sides,
// so a long reply still fits and its question at the end survives.
func TestLiveHistoryKeepsALongReplyTrimmed(t *testing.T) {
	big := func(c string, n int) string { return strings.Repeat(c, n) }
	var steps []interleaveStep
	steps = append(steps, interleaveStep{id: "B", text: big("b", 6*1024)}, interleaveStep{id: "C", text: big("c", 6*1024)}, interleaveStep{id: "A", text: big("a", 3*1024)})
	// The turn's reply streams 20 KiB more in 1 KiB chunks, more than the
	// whole assistant budget.
	for range 20 {
		steps = append(steps, interleaveStep{id: "A", text: big("d", 1024)})
	}
	steps = append(steps, interleaveStep{id: "A", text: " Shall I commit?"})
	r := replayInterleaved(t, true, steps)
	t.Logf("worker history:   %s", interleaveSummary(r.live))
	t.Logf("daemon evidence:  %s", interleaveSummary(r.rebuilt))
	if r.rebuiltErr != nil || len(r.rebuilt.Messages) != 3 {
		t.Fatalf("daemon evidence %s, %v", interleaveSummary(r.rebuilt), r.rebuiltErr)
	}
	a := r.rebuilt.Messages[2]
	if a.ID != "agent:A" || !strings.HasSuffix(a.Text, " Shall I commit?") || !strings.Contains(a.Text, "bytes omitted from the middle") {
		t.Fatalf("long reply %s", interleaveSummary(core.ContinuationEvidence{Messages: []core.EvidenceMessage{a}}))
	}
	checkExchanges(t, r)
}

// A provider message that resumes after the person's next prompt is one
// transcript item, so the daemon cannot tell its text before the prompt
// from its text after it. It places the item where it began: a question
// asked before the person answered stays before the answer. With no other
// reply after the prompt the evidence ends with the person's message and is
// refused, as when no seed is possible; a reply begun later and written
// after it makes it whole. When the resumed message wrote after the newest
// reply began, it may be the turn's reply, and the evidence is refused.
func TestResumedReplyAfterAPromptStaysBeforeThePrompt(t *testing.T) {
	steps := []interleaveStep{{id: "A", text: "Shall I commit?"}, {user: true}, {id: "A", text: " Understood."}}
	r := replayInterleaved(t, true, steps)
	t.Logf("worker history:   %s locator=%q", interleaveSummary(r.live), r.locator)
	if !reflect.DeepEqual(r.locator, []string{"A"}) || r.live.Messages[len(r.live.Messages)-1].Text != " Understood." {
		t.Fatalf("worker history %s, locator %q", interleaveSummary(r.live), r.locator)
	}
	if r.rebuiltErr == nil || !strings.Contains(r.rebuiltErr.Error(), "missing final assistant reply") {
		t.Fatalf("daemon evidence %s, %v", interleaveSummary(r.rebuilt), r.rebuiltErr)
	}
	r = replayInterleaved(t, true, append(steps, interleaveStep{id: "B", text: "Left it uncommitted."}))
	t.Logf("daemon evidence:  %s", interleaveSummary(r.rebuilt))
	want := []core.EvidenceMessage{
		{ID: "user:0", Role: "user", Text: "Fix it."},
		{ID: "agent:A", Role: "assistant", Text: "Shall I commit? Understood."},
		{ID: "user:2", Role: "user", Text: "Fix it."},
		{ID: "agent:B", Role: "assistant", Text: "Left it uncommitted."},
	}
	if r.rebuiltErr != nil || !reflect.DeepEqual(r.rebuilt.Messages, want) {
		t.Fatalf("daemon evidence %s, %v", interleaveSummary(r.rebuilt), r.rebuiltErr)
	}
	if locator := seededLocator(r.rebuilt); !reflect.DeepEqual(locator, []string{"agent:B"}) {
		t.Fatalf("seeded locator %q", locator)
	}
	r = replayInterleaved(t, true, []interleaveStep{
		{id: "A", text: "Shall I commit?"}, {user: true}, {id: "B", text: "Checking."}, {id: "A", text: " Understood."},
	})
	if r.rebuiltErr == nil || !strings.Contains(r.rebuiltErr.Error(), "resumed across the latest prompt") {
		t.Fatalf("daemon evidence %s, %v", interleaveSummary(r.rebuilt), r.rebuiltErr)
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
