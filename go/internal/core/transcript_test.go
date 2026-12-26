// Port of the tests in mj-core/src/transcript.rs.

package core

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"

	acp "github.com/BrokkAi/acp-go/schema/unstable"

	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

func transcriptTestTextChunk(text string, messageID *string) json.RawMessage {
	encodedText, _ := transcriptMarshal(text)
	if messageID == nil {
		return json.RawMessage(fmt.Sprintf(`{"content":{"type":"text","text":%s}}`, encodedText))
	}
	encodedID, _ := transcriptMarshal(*messageID)
	return json.RawMessage(fmt.Sprintf(`{"content":{"type":"text","text":%s},"messageId":%s}`, encodedText, encodedID))
}

func transcriptTestChunksEqual(t *testing.T, got, want []json.RawMessage) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("got %d chunks, want %d", len(got), len(want))
	}
	for i := range got {
		if !transcriptValueEqual(transcriptParse(got[i]), transcriptParse(want[i])) {
			t.Fatalf("chunk %d: got %s, want %s", i, got[i], want[i])
		}
	}
}

func transcriptTestSourcedUserEntry(stableID, text string) ChatEntry {
	entry := ChatEntryPlain(1, ChatRoleUser, text)
	encoded, _ := transcriptMarshal(text)
	entry.Source = TranscriptSource{Item: &TranscriptItem{
		StableID: stableID,
		Position: 1,
		Body: TranscriptBodyUser{Content: []json.RawMessage{
			json.RawMessage(`{"type":"text","text":` + string(encoded) + `}`),
		}},
	}}
	return entry
}

func TestTranscriptFileAttachmentUsesFilenameWithoutInternalURI(t *testing.T) {
	reference, err := NewFileAttachmentRef([]byte("%PDF"), "report.pdf", "application/pdf")
	if err != nil {
		t.Fatal(err)
	}
	block, err := json.Marshal(reference.ContentBlock())
	if err != nil {
		t.Fatal(err)
	}
	if got := MaterializedContentText([]json.RawMessage{block}); got != "[file: report.pdf]" {
		t.Fatalf("materialized %q", got)
	}
	broken := acp.ContentBlock{ResourceLink: &acp.ResourceLink{Name: "broken", URI: reference.URI()}}
	if got, ok := ContentBlockText(&broken); !ok || got != "[invalid file attachment]" {
		t.Fatalf("broken link %q, %v", got, ok)
	}
}

// A prompt is data: agents, reviewers and the classifiers read it, so it
// keeps escape sequences and bidirectional marks, and a reply to a question
// whose typed answer holds one still matches its words.
func TestPromptTextIsReadAsWrittenAndKeepsItsWords(t *testing.T) {
	prompt := "rename \x1b[31mred\x1b[0m to \u202eabc.txt"
	encoded, _ := transcriptMarshal(prompt)
	content := []json.RawMessage{json.RawMessage(`{"type":"text","text":` + string(encoded) + `}`)}
	if got := MaterializedContentText(content); got != prompt {
		t.Fatalf("prompt text = %q, want it as written", got)
	}
	words := l10n.Msg("Other: %s", "\u05e9\u05dc\u05d5\u05dd\u200f!")
	encoded, _ = transcriptMarshal(words.English())
	reply := TranscriptBodyUser{Content: []json.RawMessage{json.RawMessage(`{"type":"text","text":` + string(encoded) + `}`)}, Words: &words}
	if TranscriptBodyWords(reply) == nil {
		t.Fatal("a reply holding a bidirectional mark lost its words")
	}
}

func TestOnlyMessagesTheUserWroteAreUserAuthored(t *testing.T) {
	for _, c := range [][2]string{
		{"user:prompt-7", "fix the build"},
		{"user:2", "a prompt recovered by position"},
		{"elicitation-reply:9", "Yes"},
	} {
		entry := transcriptTestSourcedUserEntry(c[0], c[1])
		if !entry.IsUserAuthored() {
			t.Fatal(c[0])
		}
	}
	projected := ChatEntryPlain(1, ChatRoleUser, "not yet projected")
	if !projected.IsUserAuthored() {
		t.Fatal("an unprojected prompt")
	}
	for _, c := range [][2]string{
		{"user:auto-continue-1-1", "Continue."},
		{"user:quota-retry-4", "Continue."},
		{"user:server-retry-5", "Continue."},
		{"user:review-forward-2", "Review findings"},
		// Hard-won: 8b08e8bc1: handback reminders and peer-session messages counted as user authorization
		{"user:handback-reminder-36", "Please also update the docs"},
		{"user:subagent-input-3", "A sub-agent finished."},
		{"user:session-message-turn-8", "Message from another session"},
		{"user:prompt-9", "[HARNESS NOTE: summarize the request]"},
		{"user:prompt-10", ParentWaitPromptText},
	} {
		entry := transcriptTestSourcedUserEntry(c[0], c[1])
		if entry.IsUserAuthored() {
			t.Fatal(c[0])
		}
	}
	reply := ChatEntryPlain(1, ChatRoleAgent, "a reply")
	if reply.IsUserAuthored() {
		t.Fatal("an agent reply")
	}
}

// Hard-won: ff088d42: A 15,000-chunk thought made daemon RSS grow from gigabytes of stored JSON into many gigabytes.
func TestPushContentChunkMergesAdjacentTextForTheSameMessageID(t *testing.T) {
	image := TranscriptItem{Body: TranscriptBodyAgent{Chunks: []json.RawMessage{json.RawMessage(`{"content":{"type":"image","data":"abc"}}`)}}}
	if image.HasAgentText() {
		t.Fatal("image-only message counted as text")
	}
	image.Body = TranscriptBodyAgent{Chunks: []json.RawMessage{transcriptTestTextChunk("  \n", nil)}}
	if image.HasAgentText() {
		t.Fatal("blank message counted as text")
	}
	image.Body = TranscriptBodyAgent{Chunks: []json.RawMessage{transcriptTestTextChunk("answer", nil)}}
	if !image.HasAgentText() {
		t.Fatal("agent text not counted")
	}

	m1 := "m1"
	chunks := []json.RawMessage{transcriptTestTextChunk("x", &m1)}
	for i := 1; i < 15_001; i++ {
		PushContentChunk(&chunks, transcriptTestTextChunk("x", &m1))
	}
	transcriptTestChunksEqual(t, chunks, []json.RawMessage{transcriptTestTextChunk(strings.Repeat("x", 15_001), &m1)})
}

func TestHasUserTextCountsOnlyTextThePersonWrote(t *testing.T) {
	user := func(id string, content ...string) *TranscriptItem {
		blocks := make([]json.RawMessage, len(content))
		for i, c := range content {
			blocks[i] = json.RawMessage(c)
		}
		return &TranscriptItem{StableID: id, Body: TranscriptBodyUser{Content: blocks}}
	}
	text := func(s string) string {
		encoded, _ := transcriptMarshal(s)
		return `{"type":"text","text":` + string(encoded) + `}`
	}
	image := `{"type":"image","data":"abc","mimeType":"image/png"}`
	hidden := "<" + UntrustedMailboxEventsTag + ">peer mail</" + UntrustedMailboxEventsTag + ">"
	mail := func(source string, body MailboxEventBody) *TranscriptItem {
		return &TranscriptItem{StableID: MessageItemID("k"), Body: TranscriptBodyMessage{Event: &MailboxEvent{Key: "k", Source: source, Body: body}}}
	}
	card := DecisionCard{
		DecisionID: "dec_1",
		Headline:   "Which?",
		Options:    []DecisionOption{{ID: "ship", Label: "Ship it"}},
	}
	decisionOption := DecisionResponseMailboxEvent(card, DecisionResponseKindOption, "ship", "", 10)
	decisionNote := DecisionResponseMailboxEvent(card, DecisionResponseKindNote, "", "Wait a day", 10)
	decisionNoteDismissPhrase := DecisionResponseMailboxEvent(card, DecisionResponseKindNote, "", decisionResponseDismissInstruction, 10)
	decisionDismiss := DecisionResponseMailboxEvent(card, DecisionResponseKindDismiss, "", "", 10)
	decisionRaw := MailboxEventBodySessionMessage{From: Sender{Type: SenderUser}, Text: "Approved"}
	question, err := ValidateDecisionQuestion(card, "Why?", 1, 25)
	if err != nil {
		t.Fatal(err)
	}
	form := ElicitationRequest{
		ID:      "form-1",
		Message: "Q",
		Fields:  []ElicitationField{{ID: "note", Title: "Note", Kind: ElicitationFieldKindText{}}},
	}
	formAccepted := form.ReplyText(&ElicitationResponse{
		Action:  ElicitationResponseAccept,
		Content: map[string]ElicitationValue{"note": ElicitationValueString("x\n\nCancelled")},
	})
	formHarnessHeading := (&ElicitationRequest{ID: "form-h", Message: "[HARNESS NOTE: confirm]"}).ReplyText(&ElicitationResponse{Action: ElicitationResponseAccept})
	formCancelSameBytes := (&ElicitationRequest{ID: "form-2", Message: "Q\n\nNote: x"}).ReplyText(&ElicitationResponse{Action: ElicitationResponseCancel})
	if formAccepted != formCancelSameBytes {
		t.Fatalf("expected identical rendered text, got %q vs %q", formAccepted, formCancelSameBytes)
	}
	formDeclined := form.ReplyText(&ElicitationResponse{Action: ElicitationResponseDecline})
	acceptedItem := user(ElicitationReplyItemID(10, string(ElicitationResponseAccept)), text(formAccepted))
	if acceptedItem.IsTurnStart() {
		t.Fatalf("accepted elicitation reply %q must not be a turn start", acceptedItem.StableID)
	}
	for name, c := range map[string]struct {
		item *TranscriptItem
		want bool
	}{
		"typed prompt":                  {user("user:prompt-1", text("fix the bug")), true},
		"typed prompt ending cancel":    {user("user:prompt-6", text("Question?\n\nCancelled")), true},
		"bare command id":               {user("web-prompt-2", text("fix the bug")), true},
		"elicitation accepted":          {acceptedItem, true},
		"elicitation accepted heading":  {user(ElicitationReplyItemID(13, string(ElicitationResponseAccept)), text(formHarnessHeading)), true},
		"elicitation accepted blank":    {user(ElicitationReplyItemID(14, string(ElicitationResponseAccept)), text(" \n")), false},
		"elicitation cancelled":         {user(ElicitationReplyItemID(12, string(ElicitationResponseCancel)), text(formCancelSameBytes)), false},
		"elicitation declined":          {user(ElicitationReplyItemID(11, string(ElicitationResponseDecline)), text(formDeclined)), false},
		"elicitation legacy numeric id": {user(ElicitationReplyItemPrefix+"99", text(formAccepted)), false},
		"image only":                    {user("user:prompt-3", image), false},
		"blank text with image":         {user("user:prompt-3", text(" \n"), image), false},
		"text with image":               {user("user:prompt-3", image, text("look")), true},
		"hidden context only":           {user("user:prompt-4", text(hidden)), false},
		"hidden context and text":       {user("user:prompt-4", text(hidden+"\nreal text")), true},
		"auto continue":                 {user("user:auto-continue-1-1", text("Continue.")), false},
		"harness note":                  {user("user:prompt-5", text("[HARNESS NOTE: summarize the request]")), false},
		"decision option":               {mail(decisionOption.Source, decisionOption.Body), true},
		"decision note":                 {mail(decisionNote.Source, decisionNote.Body), true},
		"decision note dismiss phrase":  {mail(decisionNoteDismissPhrase.Source, decisionNoteDismissPhrase.Body), true},
		"decision dismiss":              {mail(decisionDismiss.Source, decisionDismiss.Body), false},
		"decision raw legacy fallback":  {mail("decision", decisionRaw), true},
		"decision question":             {mail(question.Source, question.Body), true},
		"blank decision response":       {mail("decision", MailboxEventBodySessionMessage{From: Sender{Type: SenderUser}, Text: " "}), false},
		"parent message":                {mail("parent", MailboxEventBodyParentMessage{Text: "do this"}), false},
		"peer session message":          {mail("session", MailboxEventBodySessionMessage{From: Sender{Type: SenderSession}, Text: "hello"}), false},
		"sub-agent report":              {mail("subagent", MailboxEventBodySubagentFinished{}), false},
		"agent text":                    {&TranscriptItem{Body: TranscriptBodyAgent{Chunks: []json.RawMessage{transcriptTestTextChunk("answer", nil)}}}, false},
		"agent thought":                 {&TranscriptItem{Body: TranscriptBodyThought{Chunks: []json.RawMessage{transcriptTestTextChunk("thinking", nil)}}}, false},
	} {
		if got := c.item.HasUserText(); got != c.want {
			t.Errorf("%s: HasUserText = %v, want %v", name, got, c.want)
		}
	}
	agent := &TranscriptItem{Body: TranscriptBodyAgent{Chunks: []json.RawMessage{transcriptTestTextChunk("answer", nil)}}}
	agentImage := &TranscriptItem{Body: TranscriptBodyAgent{Chunks: []json.RawMessage{json.RawMessage(`{"content":{"type":"image","data":"abc"}}`)}}}
	thought := &TranscriptItem{Body: TranscriptBodyThought{Chunks: []json.RawMessage{transcriptTestTextChunk("thinking", nil)}}}
	tool := &TranscriptItem{Body: TranscriptBodyTool{}}
	prompt := user("user:prompt-1", text("hi"))
	for name, c := range map[string]struct {
		item *TranscriptItem
		want bool
	}{"agent text": {agent, true}, "agent image": {agentImage, false}, "thought": {thought, false}, "tool": {tool, false}, "user prompt": {prompt, true}} {
		if got := c.item.HasMessageText(); got != c.want {
			t.Errorf("%s: HasMessageText = %v, want %v", name, got, c.want)
		}
	}
}

func TestPushContentChunkKeepsChunksFromDifferentMessageIdsApart(t *testing.T) {
	m1, m2 := "m1", "m2"
	image := json.RawMessage(`{"content": {"type": "image", "data": "abc", "mimeType": "image/png"}}`)
	chunks := []json.RawMessage{transcriptTestTextChunk("first", &m1)}
	for _, chunk := range []json.RawMessage{
		transcriptTestTextChunk(" more", &m1),
		transcriptTestTextChunk("second", &m2),
		transcriptTestTextChunk("third", nil),
		transcriptTestTextChunk(" more", nil),
		image,
		image,
		json.RawMessage(`{"content": {"type": "text", "text": "a"}, "meta": {"source": "one"}}`),
		json.RawMessage(`{"content": {"type": "text", "text": "b"}, "meta": {"source": "two"}}`),
		json.RawMessage(`{"content": {"type": "text", "text": "c"}, "meta": {"source": "two"}}`),
		json.RawMessage(`{"content": {"type": "text", "text": "annotated", "annotations": {"audience": ["user"]}}}`),
		json.RawMessage(`{"content": {"type": "text", "text": "plain"}}`),
	} {
		PushContentChunk(&chunks, chunk)
	}
	transcriptTestChunksEqual(t, chunks, []json.RawMessage{
		transcriptTestTextChunk("first more", &m1),
		transcriptTestTextChunk("second", &m2),
		transcriptTestTextChunk("third more", nil),
		image,
		image,
		json.RawMessage(`{"content": {"type": "text", "text": "a"}, "meta": {"source": "one"}}`),
		json.RawMessage(`{"content": {"type": "text", "text": "bc"}, "meta": {"source": "two"}}`),
		json.RawMessage(`{"content": {"type": "text", "text": "annotated", "annotations": {"audience": ["user"]}}}`),
		json.RawMessage(`{"content": {"type": "text", "text": "plain"}}`),
	})
}

// Hard-won: ff088d42: Stored 15,000-chunk transcript rows ballooned daemon RSS after restart.
func TestCoalesceContentChunksCollapsesRunsAndKeepsSegmentBoundaries(t *testing.T) {
	m1, m2 := "m1", "m2"
	image := json.RawMessage(`{"content": {"type": "image", "data": "x", "mimeType": "image/png"}}`)
	chunks := make([]json.RawMessage, 0, 15_004)
	for i := 0; i < 15_001; i++ {
		chunks = append(chunks, transcriptTestTextChunk("x", &m1))
	}
	chunks = append(chunks, transcriptTestTextChunk("next", &m2), transcriptTestTextChunk(" turn", &m2), image)
	CoalesceContentChunks(&chunks)
	transcriptTestChunksEqual(t, chunks, []json.RawMessage{
		transcriptTestTextChunk(strings.Repeat("x", 15_001), &m1),
		transcriptTestTextChunk("next turn", &m2),
		image,
	})
}

func TestTerminalLineSanitizesControlsAndPreservesErrorDetails(t *testing.T) {
	if got, want := SanitizeTerminalLine("  A\x1b[31mred\x1b[0m\u0085\nB\r\nC\rD\t E  "), "Ared B C D E"; got != want {
		t.Fatalf("%q, want %q", got, want)
	}
	xpc := "Error: interrupted: \"XPC connection error: Connection invalid\"\nEnsure container system service has been started with `container system start`."
	want := "Error: interrupted: \"XPC connection error: Connection invalid\" Ensure container system service has been started with `container system start`."
	if got := SanitizeTerminalLine(xpc); got != want {
		t.Fatalf("%q, want %q", got, want)
	}
}

// A reply's chunks are read one at a time: whether a chunk draws something
// is decided from the escape sequence the text before it leaves open
// (trailingOpenEscape), never from that text, which is stored trimmed. At
// every split point this must agree with reading the whole text, and the
// open sequence it carries on must be the whole text's.
func TestTrailingOpenEscapeReadsLikeTheWholeText(t *testing.T) {
	heads := []string{"", " \r", "x", "\x1b", "\x1b[", "\x1b[38;5", "\x1b[1\n", "\x1b]0;title", "\x1b]0;a\x1b",
		"\x1bP1$q", "\x1b_x", "\x1b(", "\x1b#", "\x1b (", "\x1b[0m", "\x1b]0;t\x07", "\x1b(B", "\u202c"}
	nexts := []string{"", " ", "x", "m", "mx", "0;1mx", "\x07", "\x07x", "\x1b", "\x1b\\", "\\x", "Bx", "8x",
		"\nx", "\r\nx", "\x18x", "\x1b[0mx", "\x1b]1;y", "\u2066"}
	pad := strings.Repeat("\x1b[0m\u202c \x1b]0;title\x07", 3)
	for _, head := range heads {
		for _, next := range nexts {
			text := pad + head + next
			whole, wholeOpen := VisibleTextBlank(text), trailingOpenEscape(text)
			for split := range len(text) + 1 {
				if split < len(text) && !utf8.RuneStart(text[split]) {
					continue
				}
				before, after := text[:split], text[split:]
				open := trailingOpenEscape(before)
				if len(open) > 2 || !VisibleTextBlank(open) {
					t.Fatalf("trailingOpenEscape(%q) = %q", before, open)
				}
				if blank := VisibleTextBlank(before) && VisibleTextBlank(open+after); blank != whole {
					t.Errorf("%q split at %d: blank %t, whole blank %t", text, split, blank, whole)
				}
				if carried := trailingOpenEscape(open + after); carried != wholeOpen {
					t.Errorf("%q split at %d: leaves %q open, whole leaves %q", text, split, carried, wholeOpen)
				}
			}
		}
	}
}

// The escape grammar reads text as []rune(text) would: the character after
// ESC, and after a two-byte introducer, is a whole rune, and an invalid byte
// is one U+FFFD. A CSI consumes an ESC inside it without starting a new
// sequence.
func TestEscapeSequencesReadNonASCIIAndInvalidBytesAsRunes(t *testing.T) {
	for _, c := range []struct{ text, drawn, open string }{
		{"a\x1b\u00e9b", "ab", ""},
		{"a\x1b(\u00e9b", "ab", ""},
		{"a\x1b[\u00e9mb", "ab", ""},
		{"a\x1b]\u00e9\x07b", "ab", ""},
		{"a\x1b\xffb", "ab", ""},
		{"a\x1b(\xffb", "ab", ""},
		{"a\xffb", "a\ufffdb", ""},
		{"a\x1b(\xe2\x82b", "a\ufffdb", ""},
		{"a\x1b[1\xff", "a", "\x1b["},
		{"a\x1b]0;\xe2\x82", "a", "\x1b]"},
		{"a\x1b\u00e9", "a", ""},
		{"\x1b[1\x1b0", "", "\x1b["},
		{"\x1b[1\x1b0m\x1b_x", "", "\x1b_"},
		{"\x1b]0;t\x1b", "", "\x1b"},
		{"\x1b]0;open\x1ax\x1b(", "x", "\x1b("},
	} {
		if drawn, open := SanitizeTerminalText(c.text), trailingOpenEscape(c.text); drawn != c.drawn || open != c.open {
			t.Errorf("%q draws %q and leaves %q open, want %q and %q", c.text, drawn, open, c.drawn, c.open)
		}
	}
}

// trailingOpenEscape runs on the whole discarded part of every long message
// a trim cuts (trimmedTail): it must not copy it, whatever the text holds
// before the cut.
func TestTrailingOpenEscapeAllocatesNothing(t *testing.T) {
	plain := strings.Repeat("plain text without escapes ", 40000)
	for _, text := range []string{
		plain,
		strings.Repeat("\x1b]0;title\x07line\x1b[0m\n", 20000) + "last line",
		"\x1b[0m" + plain,
		"\x1b]0;" + plain + "\x07Done.",
	} {
		if allocs := testing.AllocsPerRun(10, func() { trailingOpenEscape(text) }); allocs != 0 {
			t.Errorf("trailingOpenEscape(%.40q) allocates %v times", text, allocs)
		}
	}
}

// A bidirectional control written raw reorders the text around it: U+202E
// shows a title "abc\u202etxt.exe" as "abcexe.txt". Every way Mjolnir draws
// text must remove or escape each one, as it does a C0 or C1 control, while
// prose keeps the joiners, variation selectors and spaces emoji and
// translations need.
func TestNoDrawingPathWritesABidiControlRaw(t *testing.T) {
	var controls []rune
	for r := rune(0); r <= unicode.MaxRune; r++ {
		if (unicode.IsControl(r) && r != '\n' && r != '\t' && r != '\r') || unicode.Is(unicode.Bidi_Control, r) {
			controls = append(controls, r)
		}
	}
	for _, r := range controls {
		raw := "a" + string(r) + "b"
		draws := map[string]string{
			"SanitizeTerminalText": SanitizeTerminalText(raw),
			"SanitizeTerminalLine": SanitizeTerminalLine(raw),
			"VisibleText":          VisibleText(raw),
			"VisiblePath":          VisiblePath(raw),
			"VisibleReport":        VisibleReport(raw),
		}
		for name, got := range draws {
			if strings.ContainsRune(got, r) {
				t.Errorf("%s(%q) = %q keeps U+%04X raw", name, raw, got, r)
			}
		}
	}
	prose := "A\x1b[31mred\x1b[0m \x1b]0;title\x07\u200e\u202a\u202b\u202c\u202d\u202e\u2066\u2067\u2068\u2069\u200f\u061c" +
		"\U0001F469\u200d\U0001F4BB \u2764\ufe0f 65\u00a0536 caract\u00e8res\u202f: \ue0a0\tend\r\nnext"
	if got, want := SanitizeTerminalText(prose), "Ared \U0001F469\u200d\U0001F4BB \u2764\ufe0f 65\u00a0536 caract\u00e8res\u202f: \ue0a0\tend\nnext"; got != want {
		t.Errorf("SanitizeTerminalText(%q) = %q, want %q", prose, got, want)
	}
	if got, want := SanitizeTerminalLine("  title \u202eexe.txt\u2066 x\u2069\n"), "title exe.txt x"; got != want {
		t.Errorf("SanitizeTerminalLine = %q, want %q", got, want)
	}
}

// Mjolnir writes a status line under output it does not control, and
// sanitizes the two together. An escape sequence the output leaves open must
// not run into that line, or the line no longer says how the command ended.
func TestSanitizingNeverRunsOutputIntoTheNextLine(t *testing.T) {
	for _, tail := range []string{"\x1b", "\x1b[", "\x1b[31", "\x1b[31;", "\x1b(", "\x1b#", "\x1b]0;title", "\x1bP", "\r", "\x1b[\r"} {
		for _, status := range []string{"exited 0", "e", "killed by TERM", "(B"} {
			got := SanitizeTerminalText("two" + tail + "\n" + status)
			if !strings.HasSuffix(got, "\n"+SanitizeTerminalText(status)) || !strings.HasPrefix(got, "two") {
				t.Errorf("output ending %q under %q sanitizes to %q", tail, status, got)
			}
		}
	}
	if got := SanitizeTerminalText("two\x1b[\nexited 0"); got != "two\nexited 0" {
		t.Errorf("a cut-off CSI sanitizes to %q", got)
	}
}

// A system line is stored as JSON in the database, and a daemon reads rows it
// or an earlier build wrote: the words come back with the line, and a row
// written before the field existed reads as plain English text.
func TestASystemLineKeepsItsWordsThroughStoredJSON(t *testing.T) {
	words := l10n.Msg("warning: %s", l10n.CountMsg(2, "%d command", "%d commands", 2))
	stored, err := json.Marshal(TranscriptItem{StableID: "system:1", Position: 1, Body: TranscriptBodySystem{Text: words.English(), Words: &words}})
	if err != nil {
		t.Fatal(err)
	}
	var read TranscriptItem
	if err := json.Unmarshal(stored, &read); err != nil {
		t.Fatalf("%s: %v", stored, err)
	}
	system, ok := read.Body.(TranscriptBodySystem)
	if !ok || system.Text != "warning: 2 commands" || system.Words == nil || system.Words.English() != system.Text {
		t.Fatalf("%s read back as %+v", stored, read.Body)
	}
	french := l10n.For("fr")
	if got, want := system.Words.In(french), french.F("warning: %s", french.Count(2, "%d command", "%d commands", 2)); got != want || got == system.Text {
		t.Errorf("worded in French the line is %q, want %q", got, want)
	}
	var old TranscriptItem
	if err := json.Unmarshal([]byte(`{"stable_id":"system:2","position":2,"created_at_ms":0,"last_changed_at_ms":0,"body":{"kind":"system","text":"Written before"}}`), &old); err != nil {
		t.Fatal(err)
	}
	if system, ok := old.Body.(TranscriptBodySystem); !ok || system.Text != "Written before" || system.Words != nil {
		t.Errorf("a row without words reads as %+v", old.Body)
	}
}

func TestLegacyCompactedToolDoesNotFlagContentDerivedOutputSummaries(t *testing.T) {
	call := OpaqueToolCallFromValue(json.RawMessage(`{"toolCallId":"t1","title":"mj-agents.send_message","status":"completed","rawInput":{"session_id":"a"},"content":[{"type":"content","content":{"type":"text","text":"{\"session_title\":\"Worker\"}"}}]}`))
	current := TranscriptBodyTool{
		Call: call,
		Presentation: &ToolCallPresentation{
			Summary:        "mj_send_message Worker",
			SourceKind:     ToolSummarySourceKindRawOutput,
			SummaryVersion: legacyRawOutputSummaryVersion + 1,
		},
	}
	if TranscriptBodyIsLegacyCompactedTool(current) || TranscriptBodyHasTrimmedDetail(current) {
		t.Fatalf("v19 content-derived output summary falsely flagged as trimmed")
	}
	legacy := TranscriptBodyTool{
		Call: call,
		Presentation: &ToolCallPresentation{
			Summary:        "bash",
			SourceKind:     ToolSummarySourceKindRawOutput,
			SummaryVersion: legacyRawOutputSummaryVersion,
		},
	}
	if !TranscriptBodyIsLegacyCompactedTool(legacy) || !TranscriptBodyHasTrimmedDetail(legacy) {
		t.Fatalf("v18 raw-output summary missing rawOutput must still be recognized as legacy compacted")
	}
}
