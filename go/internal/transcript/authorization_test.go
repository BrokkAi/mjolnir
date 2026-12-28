// Port of the tests in mj-transcript/src/authorization.rs.

package transcript

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/BrokkAi/acp-go/schema"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func authorizationSession(messages [][2]string) core.MaterializedSession {
	session := core.MaterializedSessionEmpty("isolated-authorization-evidence")
	for i, message := range messages {
		role, text := message[0], message[1]
		ordinal := uint64(i)
		var body core.TranscriptBody
		if role == "user" {
			body = core.TranscriptBodyUser{Content: []json.RawMessage{
				transcriptTestJSON(map[string]any{"type": "text", "text": text}),
			}}
		} else {
			body = core.TranscriptBodyAgent{Chunks: []json.RawMessage{
				transcriptTestJSON(map[string]any{"content": map[string]any{"type": "text", "text": text}}),
			}}
		}
		session.Transcript = append(session.Transcript, &core.TranscriptItem{
			StableID:                  fmt.Sprintf("%s:%d", role, i),
			Position:                  ordinal,
			LatestContentEventOrdinal: &ordinal,
			Body:                      body,
		})
	}
	return session
}

func TestEvidencePreservesAuthorizationAcrossThreeExchanges(t *testing.T) {
	s := authorizationSession([][2]string{
		{"user", "Implement the parser, add tests, and commit."},
		{"assistant", "I will use the existing parser interface."},
		{"user", "Also handle empty files."},
		{"assistant", "That fits the plan."},
		{"user", "Go ahead."},
		{"assistant", "Implemented with empty-file support. Shall I add tests?"},
	})
	e, err := Evidence(&s)
	if err != nil {
		t.Fatal(err)
	}
	if len(e.Messages) != 6 || e.Messages[0].Text != "Implement the parser, add tests, and commit." || e.AssistantHistoryOmitted {
		t.Fatalf("evidence %+v", e)
	}
}

func TestEvidenceKeepsTheNewestUserWindowAndMarksOmittedAssistantContext(t *testing.T) {
	// A pasted document is kept by its head and tail, as the worker keeps it.
	oversized := strings.Repeat("x", core.UserBytes+1)
	s := authorizationSession([][2]string{{"user", oversized}, {"assistant", "Done"}})
	e, err := Evidence(&s)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(e.Messages[0].Text, "bytes omitted from the middle") {
		t.Fatalf("first message %q", e.Messages[0].Text[:min(len(e.Messages[0].Text), 200)])
	}
	// A long session keeps the newest whole user messages that fit.
	var long [][2]string
	for i := range 40 {
		long = append(long, [2]string{"user", fmt.Sprintf("step %d %s", i, strings.Repeat("u", 1024))})
		long = append(long, [2]string{"assistant", fmt.Sprintf("done %d", i)})
	}
	s = authorizationSession(long)
	e, err = Evidence(&s)
	if err != nil {
		t.Fatal(err)
	}
	var users []core.EvidenceMessage
	for _, message := range e.Messages {
		if message.Role == "user" {
			users = append(users, message)
		}
	}
	if len(users) >= 40 || !strings.HasPrefix(users[len(users)-1].Text, "step 39 ") || e.Messages[0].Role != "user" {
		t.Fatalf("%d users, first role %q", len(users), e.Messages[0].Role)
	}
	// A long reply is kept by its head and tail, as the worker keeps it, so
	// three of them overflow the assistant budget and the oldest goes.
	longReply := strings.Repeat("x", core.AssistantBytes)
	s = authorizationSession([][2]string{
		{"user", "Implement and test"},
		{"assistant", longReply},
		{"user", "Continue"},
		{"assistant", longReply},
		{"assistant", "Implemented; tests remain " + longReply},
	})
	e, err = Evidence(&s)
	if err != nil {
		t.Fatal(err)
	}
	if !e.AssistantHistoryOmitted || len(e.Messages) != 4 || e.Messages[3].Text != core.TrimMiddle("Implemented; tests remain "+longReply) {
		t.Fatalf("omitted %t, %d messages", e.AssistantHistoryOmitted, len(e.Messages))
	}
}

// A prompt is read as written, so one that only resets a colour is raw
// bytes that draw nothing. It must not use the user budget and push the real
// instruction out, and a long one must not pass as text because trimming adds
// a visible marker. The worker's live history reads the same prompts and
// must keep the same window as the evidence the daemon rebuilds.
func TestEvidenceSkipsPromptsThatDrawNothingBeforeTheBudget(t *testing.T) {
	invisible := strings.Repeat("\x1b[0m", 1000)
	messages := [][2]string{{"user", "Implement the parser."}}
	for range 9 {
		messages = append(messages, [2]string{"user", invisible})
	}
	messages = append(messages,
		[2]string{"user", "\u202c\u2066"},
		[2]string{"user", strings.Repeat("\x1b[0m\u202c", 1000)},
		[2]string{"assistant", "Shall I commit?"})
	s := authorizationSession(messages)
	e, err := Evidence(&s)
	if err != nil {
		t.Fatal(err)
	}
	if len(e.Messages) != 2 || e.Messages[0].Text != "Implement the parser." || e.AssistantHistoryOmitted {
		t.Fatalf("evidence %+v", e)
	}

	live := core.DefaultContextHistory()
	for i, message := range messages {
		role, text := message[0], message[1]
		if role == "user" {
			live.User(fmt.Sprint(i), []schema.ContentBlock{{Kind: schema.ContentBlockKindText, Text: &schema.TextContent{Text: text}}})
		} else {
			id := fmt.Sprintf("%s:%d", role, i)
			live.Assistant(&id, uint64(i), text, "")
		}
	}
	if got := live.Evidence(); !reflect.DeepEqual(got, e) {
		t.Fatalf("worker history %.40q omitted %t\ndaemon evidence %.40q omitted %t",
			got.Messages, got.AssistantHistoryOmitted, e.Messages, e.AssistantHistoryOmitted)
	}
}

// A reply is read as written too. One that is only white space, colour
// resets or bidirectional marks draws nothing: it takes no place in the
// window, so it pushes no earlier reply out, and it is never the final reply,
// however long it is: trimming a long one must not add a visible marker.
// The worker's live history receives each reply in chunks, where text can
// follow an invisible first chunk, and it is saved and restored between any
// two chunks. It must keep the same window as the evidence the daemon
// rebuilds.
func TestEvidenceSkipsRepliesThatDrawNothing(t *testing.T) {
	invisible := [][]string{{"   "}, {"\x1b[0m"}, {"\u202c\u2066"}, {"  ", "\n"}, {"\x1b[", "0m"}, {""}}
	transcript := [][]string{{"Implement the parser."}, {"I will use the existing parser interface."}}
	for i := range core.MaxMessages {
		transcript = append(transcript, invisible[i%len(invisible)])
	}
	unit := "\x1b[0m\u202c"
	long := strings.Repeat(unit, 1000)
	osc := "\x1b]0;" + strings.Repeat("a", 7000)
	transcript = append(transcript,
		[]string{long},
		[]string{strings.Repeat(unit, 400), strings.Repeat(unit, 400), strings.Repeat(unit, 400)},
		[]string{long + "\x1b[", "0m"},
		[]string{osc, "bbb\x07"},
		[]string{"\x1b[" + strings.Repeat("0", 7000), "0m"},
		[]string{long + "\x1b(", "B"},
		[]string{"\x1b[0m", "  ", "Shall I commit?"}, []string{"\n"})
	s := core.MaterializedSessionEmpty("isolated-authorization-evidence")
	live := core.DefaultContextHistory()
	for i, chunks := range transcript {
		ordinal := uint64(i)
		id := fmt.Sprintf("assistant:%d", i)
		var body core.TranscriptBody
		if i == 0 {
			id = "user:0"
			body = core.TranscriptBodyUser{Content: []json.RawMessage{
				transcriptTestJSON(map[string]any{"type": "text", "text": chunks[0]}),
			}}
			live.User("0", []schema.ContentBlock{{Kind: schema.ContentBlockKindText, Text: &schema.TextContent{Text: chunks[0]}}})
		} else {
			agent := core.TranscriptBodyAgent{}
			for _, chunk := range chunks {
				agent.Chunks = append(agent.Chunks, transcriptTestJSON(map[string]any{"content": map[string]any{"type": "text", "text": chunk}}))
				live.Assistant(&id, ordinal, chunk, "")
				saved, err := json.Marshal(live)
				if err != nil {
					t.Fatal(err)
				}
				live = core.ContextHistory{}
				if err := json.Unmarshal(saved, &live); err != nil {
					t.Fatal(err)
				}
			}
			body = agent
		}
		s.Transcript = append(s.Transcript, &core.TranscriptItem{
			StableID: id, Position: ordinal, LatestContentEventOrdinal: &ordinal, Body: body,
		})
	}
	e, err := Evidence(&s)
	if err != nil {
		t.Fatal(err)
	}
	if len(e.Messages) != 3 || e.Messages[2].Text != "\x1b[0m  Shall I commit?" || e.AssistantHistoryOmitted {
		t.Fatalf("evidence %q omitted %t", e.Messages, e.AssistantHistoryOmitted)
	}
	got := live.Evidence()
	if !reflect.DeepEqual(got, e) {
		t.Fatalf("worker history %.60q omitted %t\ndaemon evidence %.60q omitted %t",
			got.Messages, got.AssistantHistoryOmitted, e.Messages, e.AssistantHistoryOmitted)
	}
	if err := got.Validate(); err != nil {
		t.Fatalf("worker evidence: %v", err)
	}

	// Text that ends a long invisible escape draws what follows it. Both
	// sides keep that reply, trimmed the same way however it was chunked.
	for _, chunks := range [][]string{{osc, "bbb\x1b\\Done."}, {osc, "bbb\x1b", "\\Done."}} {
		live := core.DefaultContextHistory()
		live.User("0", []schema.ContentBlock{{Kind: schema.ContentBlockKindText, Text: &schema.TextContent{Text: "Set the title."}}})
		id := "assistant:1"
		for _, chunk := range chunks {
			live.Assistant(&id, 1, chunk, "")
		}
		got := live.Evidence()
		if err := got.Validate(); err != nil || len(got.Messages) != 2 ||
			got.Messages[1].Text != core.TrimMiddle(strings.Join(chunks, "")) {
			t.Fatalf("%q: worker history %q, %v", chunks, got.Messages, err)
		}
	}
}

func evidenceUserItem(position uint64, text string) *core.TranscriptItem {
	return &core.TranscriptItem{StableID: fmt.Sprintf("user:%d", position), Position: position, Body: core.TranscriptBodyUser{Content: []json.RawMessage{
		transcriptTestJSON(map[string]any{"type": "text", "text": text}),
	}}}
}

// evidenceAgentItem is reply id begun at position and last written at
// latest (nil: unknown).
func evidenceAgentItem(id string, position uint64, latest *uint64, text string) *core.TranscriptItem {
	return &core.TranscriptItem{StableID: "agent:" + id, Position: position, LatestContentEventOrdinal: latest, Body: core.TranscriptBodyAgent{Chunks: []json.RawMessage{
		transcriptTestJSON(map[string]any{"content": map[string]any{"type": "text", "text": text}}),
	}}}
}

func evidenceIDs(e core.ContinuationEvidence) []string {
	var ids []string
	for _, m := range e.Messages {
		ids = append(ids, m.ID)
	}
	return ids
}

// Replies placed where each began are kept newest first within the budget.
// A reply written after a later one began may have drawn after it, which
// the store does not record, so the evidence is refused (#3203). An agent
// message stored without a content ordinal, which no current projection
// writes, was last written where it began.
func TestEvidenceRefusesAReplyWrittenAfterALaterOneBegan(t *testing.T) {
	ordinal := func(n uint64) *uint64 { return &n }
	reply := func(c string) string { return strings.Repeat(c, 6000) }
	s := core.MaterializedSessionEmpty("isolated-authorization-evidence")
	s.Transcript = []*core.TranscriptItem{
		evidenceUserItem(1, "Fix it."),
		evidenceAgentItem("A", 2, ordinal(2), reply("a")),
		evidenceAgentItem("B", 3, nil, reply("b")),
		evidenceAgentItem("C", 4, ordinal(5), reply("c")),
	}
	e, err := Evidence(&s)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"user:1", "agent:B", "agent:C"}; !reflect.DeepEqual(evidenceIDs(e), want) || !e.AssistantHistoryOmitted {
		t.Fatalf("evidence %q omitted %t, want %q omitted", evidenceIDs(e), e.AssistantHistoryOmitted, want)
	}
	s.Transcript[1].LatestContentEventOrdinal = ordinal(4)
	if e, err := Evidence(&s); !errors.As(err, new(*EvidenceRefusal)) || !strings.Contains(err.Error(), "resumed after a later reply began") {
		t.Fatalf("evidence %q, %v", evidenceIDs(e), err)
	}
}

// Replies begun before the context was cleared and resumed after it belong
// to the cleared context: the read stops at the boundary before them, so
// they take no budget, a long or still streaming one fails nothing, and
// they are no omitted history.
func TestEvidenceIgnoresRepliesResumedAcrossAContextBoundary(t *testing.T) {
	ordinal := func(n uint64) *uint64 { return &n }
	reply := func(c string) string { return strings.Repeat(c, 6000) }
	for name, boundary := range map[string]*core.TranscriptItem{
		"/clear":          evidenceUserItem(10, "/clear"),
		"context-cleared": {StableID: core.ContextBoundaryPrefix + "10", Position: 10, Body: core.TranscriptBodySystem{Text: "Context cleared"}},
	} {
		t.Run(name, func(t *testing.T) {
			streaming := evidenceAgentItem("S", 4, ordinal(70), "Still writing")
			streaming.Body = core.TranscriptBodyAgent{Chunks: streaming.Body.(core.TranscriptBodyAgent).Chunks, Streaming: true}
			s := core.MaterializedSessionEmpty("isolated-authorization-evidence")
			s.Transcript = []*core.TranscriptItem{
				evidenceUserItem(1, "Old request"),
				evidenceAgentItem("A1", 2, ordinal(80), reply("p")),
				evidenceAgentItem("A2", 3, ordinal(90), reply("q")),
				streaming,
				boundary,
				evidenceUserItem(20, "New request"),
				evidenceAgentItem("B", 30, ordinal(30), reply("b")),
				evidenceAgentItem("C", 40, ordinal(40), reply("c")),
			}
			e, err := Evidence(&s)
			if err != nil {
				t.Fatal(err)
			}
			if want := []string{"user:20", "agent:B", "agent:C"}; !reflect.DeepEqual(evidenceIDs(e), want) || e.AssistantHistoryOmitted {
				t.Fatalf("evidence %q omitted %t, want %q not omitted", evidenceIDs(e), e.AssistantHistoryOmitted, want)
			}
		})
	}
}

// A reply that began before the oldest user message the budget keeps
// answered an evicted one, even when it resumed later: it goes with that
// message and the history is marked as omitting replies.
func TestEvidenceDropsAReplyResumedBeforeTheUserWindow(t *testing.T) {
	ordinal := func(n uint64) *uint64 { return &n }
	s := core.MaterializedSessionEmpty("isolated-authorization-evidence")
	// Seven user messages of 6000 bytes overflow the 32 KiB user budget, so
	// the oldest kept is the third of them; A answered the second and
	// resumed after the last.
	for position := uint64(10); position <= 70; position += 10 {
		s.Transcript = append(s.Transcript, evidenceUserItem(position, strings.Repeat("u", 6000)))
	}
	s.Transcript = append(s.Transcript,
		evidenceAgentItem("A", 25, ordinal(75), "Resumed reply to an evicted request."),
		evidenceAgentItem("B", 80, ordinal(80), "Done."))
	slices.SortFunc(s.Transcript, func(a, b *core.TranscriptItem) int { return cmp.Compare(a.Position, b.Position) })
	e, err := Evidence(&s)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"user:30", "user:40", "user:50", "user:60", "user:70", "agent:B"}; !reflect.DeepEqual(evidenceIDs(e), want) || !e.AssistantHistoryOmitted {
		t.Fatalf("evidence %q omitted %t, want %q omitted", evidenceIDs(e), e.AssistantHistoryOmitted, want)
	}
}

// User messages keep their window under the entry cap: other replies give
// way to them, newest kept, and the turn's reply keeps its entry.
func TestEvidenceRepliesGiveWayToUserMessagesUnderTheEntryCap(t *testing.T) {
	ordinal := func(n uint64) *uint64 { return &n }
	s := core.MaterializedSessionEmpty("isolated-authorization-evidence")
	const exchanges = 220
	for i := uint64(1); i <= exchanges; i++ {
		// Each reply resumed within its exchange.
		s.Transcript = append(s.Transcript,
			evidenceUserItem(10*i, fmt.Sprintf("Step %d.", i)),
			evidenceAgentItem(fmt.Sprint(i), 10*i+1, ordinal(10*i+5), fmt.Sprintf("Did %d.", i)))
	}
	e, err := Evidence(&s)
	if err != nil {
		t.Fatal(err)
	}
	users := 0
	for _, m := range e.Messages {
		if m.Role == "user" {
			users++
		}
	}
	last := e.Messages[len(e.Messages)-1]
	if users != exchanges || len(e.Messages) != core.MaxMessages || !e.AssistantHistoryOmitted || last.ID != fmt.Sprintf("agent:%d", exchanges) ||
		e.Messages[0].ID != "user:10" {
		t.Fatalf("%d users of %d messages, omitted %t, first %q, last %q", users, len(e.Messages), e.AssistantHistoryOmitted, e.Messages[0].ID, last.ID)
	}
}

func TestEvidenceExcludesGeneratedInputAndPriorContext(t *testing.T) {
	s := authorizationSession([][2]string{
		{"user", "Old authorization"},
		{"user", "New request"},
		{"user", "Generated prompt"},
		// A prompt is read as written, but one that draws nothing is no
		// message from the user.
		{"user", "\x1b[0m\u202c"},
		{"assistant", "Finished"},
	})
	boundary := *s.Transcript[0]
	boundary.StableID = "context-cleared:1"
	s.Transcript[0] = &boundary
	generated := *s.Transcript[2]
	generated.StableID = "user:auto-continue-1-1"
	s.Transcript[2] = &generated
	e, err := Evidence(&s)
	if err != nil {
		t.Fatal(err)
	}
	if len(e.Messages) != 2 || e.Messages[0].Text != "New request" {
		t.Fatalf("evidence %+v", e)
	}
	image := *s.Transcript[1]
	image.Body = core.TranscriptBodyUser{Content: []json.RawMessage{json.RawMessage(`{"type":"image","data":"not-text"}`)}}
	s.Transcript[1] = &image
	if _, err := Evidence(&s); !errors.As(err, new(*EvidenceRefusal)) {
		t.Fatalf("expected non-text context refusal, got %v", err)
	}
}

// The daemon trims a long prompt as the worker does. Where the cut falls
// inside an escape sequence, the rest of its payload ('a') must stay
// invisible after the marker on both sides.
func TestEvidenceTrimsAPromptWithoutDrawingACutEscapePayload(t *testing.T) {
	payload := strings.Repeat("a", 60)
	for _, sequence := range []string{
		"\x1b]0;" + payload + "\x07", "\x1bP" + payload + "\x1b\\", "\x1b_" + payload + "\x1b\\",
		"\x1b[" + strings.Repeat("0;", 30) + "m",
	} {
		// Cut after the introducer, inside the payload, and between the
		// two bytes of a string terminator.
		for _, cut := range []int{2, len(sequence) / 2, len(sequence) - 1} {
			visible := strings.Repeat("w", core.MessageTailBytes-len(sequence)+cut)
			prompt := strings.Repeat("v", 6000) + sequence + visible
			s := authorizationSession([][2]string{{"user", prompt}, {"assistant", "Noted."}})
			e, err := Evidence(&s)
			if err != nil {
				t.Fatal(err)
			}
			live := core.DefaultContextHistory()
			live.User("0", []schema.ContentBlock{{Kind: schema.ContentBlockKindText, Text: &schema.TextContent{Text: prompt}}})
			if len(e.Messages) != 2 || len(live.Messages) != 1 || e.Messages[0].Text != live.Messages[0].Text {
				t.Fatalf("%q cut at %d: daemon %.60q, worker %.60q", sequence, cut, e.Messages, live.Messages)
			}
			_, tail, ok := strings.Cut(e.Messages[0].Text, " bytes omitted from the middle of this message ...]\n")
			if drawn := core.SanitizeTerminalText(tail); !ok || drawn != visible {
				t.Fatalf("%q cut at %d: the tail draws %.80q", sequence, cut, drawn)
			}
		}
	}
}
