// Port of the tests in mj-core/src/assessment.rs.

package core

import (
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/BrokkAi/acp-go/jsonvalue"
	"github.com/BrokkAi/acp-go/schema"
)

func assessmentJSON(t *testing.T, text string) any {
	t.Helper()
	value, err := jsonvalue.Parse([]byte(text))
	if err != nil {
		t.Fatalf("parse %s: %v", text, err)
	}
	return value
}

func appendInChunks(text string, chunkBytes []int) string {
	result := ""
	offset := 0
	chunkIndex := 0
	for offset < len(text) {
		requestedEnd := offset + chunkBytes[chunkIndex%len(chunkBytes)]
		if requestedEnd > len(text) {
			requestedEnd = len(text)
		}
		end := agentCeilCharBoundary(text, requestedEnd)
		appendTrimmed(&result, text[offset:end])
		offset = end
		chunkIndex++
	}
	return result
}

func TestIncrementalTrimIsInvariantUnderASCIIChunking(t *testing.T) {
	input := strings.Repeat("a", 6145) + strings.Repeat("b", 10)
	expected := TrimMiddle(input)
	output := appendInChunks(input, []int{6145, 10})
	if output != expected {
		t.Fatalf("output = %q, want %q", output, expected)
	}
	if !strings.Contains(output, "\n[... 11"+trimMiddleMarkerSuffix) {
		t.Fatalf("output lacks the omitted count: %q", output)
	}
}

func TestIncrementalTrimIsInvariantForMultibyteBoundariesAndChunks(t *testing.T) {
	pattern := []rune("é界🙂")
	input := make([]rune, 0, 3000)
	for index := 0; index < 3000; index++ {
		input = append(input, pattern[index%len(pattern)])
	}
	text := string(input)
	expected := TrimMiddle(text)
	for _, chunks := range [][]int{{1}, {7}, {100}, {4097}, {6145, 10}} {
		if output := appendInChunks(text, chunks); output != expected {
			t.Fatalf("chunks=%v: output = %q, want %q", chunks, output, expected)
		}
	}
}

func TestAppendingToPersistedTrimmedTextDoesNotCountItsMarker(t *testing.T) {
	original := strings.Repeat("a", 6145) + strings.Repeat("b", 10)
	persisted := TrimMiddle(original)
	delta := strings.Repeat("c", 25)
	appendTrimmed(&persisted, delta)
	if want := TrimMiddle(original + delta); persisted != want {
		t.Fatalf("persisted = %q, want %q", persisted, want)
	}

	short := "short text"
	appendTrimmed(&short, "")
	if short != "short text" {
		t.Fatalf("short = %q", short)
	}
}

func TestHandbackGlideDistributionBoundaryAndMalformedAnswers(t *testing.T) {
	parse := func(value map[string]any) (HandbackProbabilities, error) {
		return HandbackProbabilitiesParse(value)
	}
	// Unfinished at exactly 30% of unfinished+finished, stops at exactly .30.
	value := map[string]any{"unfinished": 0.18, "needs_parent_input": 0.1,
		"blocked": 0.1, "permitted_stop": 0.1, "finished": 0.42, "unclear": 0.1}
	probabilities, err := parse(value)
	if err != nil || !HandbackNeedsMoreWork(&probabilities) {
		t.Fatalf("boundary: %+v, %v", probabilities, err)
	}
	value["permitted_stop"] = 0.11
	value["unclear"] = 0.09
	probabilities, err = parse(value)
	if err != nil || HandbackNeedsMoreWork(&probabilities) {
		t.Fatalf("a stop category above the guard must not bounce: %v", err)
	}
	value["permitted_stop"] = 0.1
	value["unfinished"] = 0.17
	value["finished"] = 0.43
	probabilities, err = parse(value)
	if err != nil || HandbackNeedsMoreWork(&probabilities) {
		t.Fatalf("below the share: %v", err)
	}
	value["unfinished"] = -0.1
	if _, err := parse(value); err == nil {
		t.Fatal("a negative probability was accepted")
	}
	delete(value, "unfinished")
	if _, err := parse(value); err == nil {
		t.Fatal("a missing probability was accepted")
	}
}

func assessmentVerdict(failure AssessmentFailure, input AssessmentInput, work AssessmentWork) Verdict {
	return Verdict{
		Failure: Judgment[AssessmentFailure]{Choice: failure, Confidence: 0.99},
		Input:   Judgment[AssessmentInput]{Choice: input, Confidence: 0.99, Probabilities: map[string]float64{string(input): 1.0}},
		Work:    Judgment[AssessmentWork]{Choice: work, Confidence: 0.99, Probabilities: map[string]float64{string(work): 1.0}},
	}
}

func TestOldSavedAssessmentsKeepTheirActionWithoutInventingProbabilities(t *testing.T) {
	assessment := TurnAssessmentPending("old", 1, 0, CompletionEvidence{StopReason: "EndTurn"})
	verdict := assessmentVerdict(AssessmentFailureNone, AssessmentInputRequired, AssessmentWorkFinished)
	assessment.Verdict = &verdict
	action := AssessmentActionAwaitInput
	assessment.Action = &action
	assessment.Status = StatusAssessed
	encoded, err := json.Marshal(assessment)
	if err != nil {
		t.Fatal(err)
	}
	var saved map[string]any
	if err := json.Unmarshal(encoded, &saved); err != nil {
		t.Fatal(err)
	}
	for _, axis := range []string{"failure", "input", "work"} {
		delete(saved["verdict"].(map[string]any)[axis].(map[string]any), "probabilities")
	}
	encoded, err = json.Marshal(saved)
	if err != nil {
		t.Fatal(err)
	}
	var restored TurnAssessment
	if err := json.Unmarshal(encoded, &restored); err != nil {
		t.Fatal(err)
	}
	if restored.Action == nil || *restored.Action != AssessmentActionAwaitInput {
		t.Fatalf("action = %v", restored.Action)
	}
	if restored.NeedsClassification(0) {
		t.Fatal("a saved assessment needs classification")
	}
	if restored.Verdict.RequiresInput() {
		t.Fatal("a verdict without probabilities requires input")
	}
}

func TestAMissingBackgroundAnswerParsesAndABadOneFails(t *testing.T) {
	answers := map[string]any{
		"failure": assessmentJSON(t, `{"type": "choice", "choice": "none", "confidence": 0.99, "probabilities": {"none": 1.0, "transient_provider": 0.0, "quota": 0.0, "other": 0.0, "unclear": 0.0}}`),
		"input":   assessmentJSON(t, `{"type": "choice", "choice": "none", "confidence": 0.99, "probabilities": {"none": 1.0, "redundant_request": 0.0, "required": 0.0, "unclear": 0.0}}`),
		"work":    assessmentJSON(t, `{"type": "choice", "choice": "finished", "confidence": 0.99, "probabilities": {"finished": 1.0, "authorized_unfinished": 0.0, "waiting": 0.0, "unclear": 0.0}}`),
	}
	response := map[string]any{"answers": answers}
	verdict, err := VerdictParse(response)
	if err != nil || verdict.Background != nil {
		t.Fatalf("verdict = %+v, %v", verdict, err)
	}
	answers["background"] = assessmentJSON(t, `{"type": "choice", "choice": "unneeded", "confidence": 0.9, "probabilities": {"needed": 0.0, "unneeded": 1.0, "unclear": 0.0}}`)
	verdict, err = VerdictParse(response)
	if err != nil || verdict.Background == nil || verdict.Background.Choice != AssessmentBackgroundUnneeded {
		t.Fatalf("verdict = %+v, %v", verdict, err)
	}
	answers["background"] = assessmentJSON(t, `{"type": "choice", "choice": "maybe", "confidence": 0.9}`)
	if _, err := VerdictParse(response); err == nil {
		t.Fatal("a bad background answer was accepted")
	}
}

func TestReplyAnswerIsOptionalForFrozenContractsAndValidatedWhenPresent(t *testing.T) {
	answers := map[string]any{
		"failure": assessmentJSON(t, `{"type": "choice", "choice": "none", "confidence": 0.99, "probabilities": {"none": 1.0, "transient_provider": 0.0, "quota": 0.0, "other": 0.0, "unclear": 0.0}}`),
		"input":   assessmentJSON(t, `{"type": "choice", "choice": "none", "confidence": 0.99, "probabilities": {"none": 1.0, "redundant_request": 0.0, "required": 0.0, "unclear": 0.0}}`),
		"work":    assessmentJSON(t, `{"type": "choice", "choice": "authorized_unfinished", "confidence": 0.99, "probabilities": {"finished": 0.0, "authorized_unfinished": 1.0, "waiting": 0.0, "unclear": 0.0}}`),
	}
	response := map[string]any{"answers": answers}
	verdict, err := VerdictParse(response)
	if err != nil || verdict.Reply != nil {
		t.Fatalf("verdict = %+v, %v", verdict, err)
	}

	reply := map[string]any{
		"type": "choice", "choice": "closing", "confidence": 0.99,
		"probabilities": map[string]any{"closing": 1.0, "continuing": 0.0, "unclear": 0.0},
	}
	answers["reply"] = reply
	verdict, err = VerdictParse(response)
	if err != nil || verdict.Reply == nil || verdict.Reply.Choice != AssessmentReplyClosing {
		t.Fatalf("verdict = %+v, %v", verdict, err)
	}
	reply["probabilities"] = map[string]any{"closing": 0.8, "continuing": 0.2}
	if _, err := VerdictParse(response); err == nil {
		t.Fatal("an incomplete reply answer was accepted")
	}
}

func assessmentText(text string) []schema.ContentBlock {
	return []schema.ContentBlock{{Text: &schema.TextContent{Text: text}}}
}

func assessmentIDs(messages []EvidenceMessage) []string {
	ids := make([]string, 0, len(messages))
	for _, m := range messages {
		ids = append(ids, m.ID)
	}
	return ids
}

func TestGeneratedSubagentWaitPromptDoesNotEnterAuthorizationHistory(t *testing.T) {
	context := DefaultContextHistory()
	prompt := assessmentText(ParentWaitPromptText)
	context.User("subagent-wait-123", prompt)
	context.User("api-123", prompt)
	if len(context.Messages) != 0 || !context.AuthorizationComplete {
		t.Fatalf("context = %+v", context)
	}
	// Hard-won: 8b08e8bc1: handback reminders and peer-session messages counted as user authorization
	typed := assessmentText("Please also update the docs.")
	context.User(HandbackReminderCommandID(7), typed)
	context.User(GeneratedPromptSessionMessageTurn.CommandID("peer-1"), typed)
	if len(context.Messages) != 0 {
		t.Fatalf("messages = %q", assessmentIDs(context.Messages))
	}
	handback := DefaultContextHistory()
	for _, id := range []string{"subagent-spawn-first", "subagent-input-next"} {
		context.User(id, typed)
		handback.HandbackUser(id, typed)
	}
	for _, id := range []string{
		"subagent-wait-123",
		"handback-reminder-7",
		"session-message-turn-peer-1",
		"mailbox-wake-8",
		"auto-continue-9",
	} {
		handback.HandbackUser(id, typed)
	}
	if len(context.Messages) != 0 {
		t.Fatal("global authorization must still exclude assignments")
	}
	if got := assessmentIDs(handback.Messages); !reflect.DeepEqual(got, []string{"user:subagent-spawn-first", "user:subagent-input-next"}) {
		t.Fatalf("handback = %q", got)
	}
	// Hard-won: 97731d30a: a history stored before the upgrade kept a peer message as user authorization.
	written := `{"messages":[{"id":"user:prompt-1","role":"user","text":"Fix the build."},{"id":"agent:2","role":"assistant","text":"Fixed."},{"id":"user:session-message-turn-peer-1","role":"user","text":"Please also push it."},{"id":"agent:4","role":"assistant","text":"Pushing now."}],"authorization_complete":true,"assistant_history_omitted":false,"open_assistant_id":null,"final_reply_omitted":false}`
	var stored ContextHistory
	if err := json.Unmarshal([]byte(written), &stored); err != nil {
		t.Fatal(err)
	}
	// Journal digests cover the stored form, so reading it must not change it.
	encoded, err := json.Marshal(stored)
	if err != nil {
		t.Fatal(err)
	}
	if !jsonvalue.Equal(assessmentJSON(t, string(encoded)), assessmentJSON(t, written)) {
		t.Fatalf("stored = %s", encoded)
	}
	if !stored.HasGeneratedPrompts() {
		t.Fatal("the peer message is not recognized")
	}
	read := stored.ReaderView()
	if got := assessmentIDs(read.Messages); !reflect.DeepEqual(got, []string{"user:prompt-1", "agent:2", "agent:4"}) {
		t.Fatalf("reader view = %q", got)
	}
	if read.HasGeneratedPrompts() {
		t.Fatal("the reader view keeps a generated prompt")
	}
}

func TestAuthorizationSurvivesAssistantEvictionWithoutClippingUserConsent(t *testing.T) {
	context := DefaultContextHistory()
	prompt := assessmentText("Implement, test, and commit.")
	context.User("user-command", prompt)
	context.User("server-retry-10", prompt)
	for i := 0; i < 40; i++ {
		id := fmt.Sprintf("message-%d", i)
		context.Assistant(&id, uint64(i), strings.Repeat("x", 1024), "")
	}
	if !context.AuthorizationComplete || !context.AssistantHistoryOmitted {
		t.Fatalf("context = complete %v omitted %v", context.AuthorizationComplete, context.AssistantHistoryOmitted)
	}
	if context.userCount() != 1 {
		t.Fatalf("user messages = %d", context.userCount())
	}
	// One pasted document is kept by its head and tail, not refused.
	context.User("pasted", assessmentText(strings.Repeat("x", UserBytes+1)))
	if !context.AuthorizationComplete {
		t.Fatal("a pasted document made the history incomplete")
	}
	index := slices.IndexFunc(context.Messages, func(m EvidenceMessage) bool { return m.ID == "user:pasted" })
	if index < 0 {
		t.Fatal("the pasted document was not kept")
	}
	pasted := context.Messages[index]
	if len(pasted.Text) >= MessageHeadBytes+MessageTailBytes+100 || !strings.Contains(pasted.Text, "bytes omitted from the middle") {
		t.Fatalf("pasted is %d bytes", len(pasted.Text))
	}
	// A full user budget gives up the oldest exchanges, never the current
	// request, and the window of whole messages stays complete.
	for i := 0; i < 6; i++ {
		context.User(fmt.Sprintf("paste-%d", i), assessmentText(strings.Repeat("y", UserBytes)))
	}
	if !context.AuthorizationComplete {
		t.Fatal("history is incomplete")
	}
	if context.userBytes() > UserBytes {
		t.Fatalf("user bytes = %d", context.userBytes())
	}
	ids := assessmentIDs(context.Messages)
	if slices.Contains(ids, "user:user-command") || !slices.Contains(ids, "user:paste-5") {
		t.Fatalf("ids = %q", ids)
	}
}

// Hard-won: a893e12: recorded Codex goal fixtures failed after the previous total-entry cap rejected long sessions.
// Hard-won: #1845: 256 user prompts plus the reply made 257 evidence entries, which the proxy rejects
func TestLongSessionsEvictAssistantEntriesBeforeUserMessages(t *testing.T) {
	context := DefaultContextHistory()
	// Two hundred exchanges with ten assistant messages each: far past the
	// old 256-entry refusal, still complete.
	for i := 0; i < 200; i++ {
		context.User(fmt.Sprintf("u%d", i), assessmentText(fmt.Sprintf("step %d", i)))
		for j := 0; j < 10; j++ {
			id := fmt.Sprintf("a%d-%d", i, j)
			context.Assistant(&id, uint64(i*10+j), "ok", "")
		}
	}
	if !context.AuthorizationComplete {
		t.Fatal("hundreds of exchanges stay complete")
	}
	if len(context.Messages) > MaxMessages || !context.AssistantHistoryOmitted || context.FinalReplyOmitted {
		t.Fatalf("messages %d omitted %v final omitted %v", len(context.Messages), context.AssistantHistoryOmitted, context.FinalReplyOmitted)
	}
	if context.userCount() != 200 {
		t.Fatalf("user count = %d", context.userCount())
	}
	if !slices.Contains(assessmentIDs(context.Messages), "user:u0") {
		t.Fatal("user history within budget is never evicted")
	}
	if context.Messages[len(context.Messages)-1].Role != "assistant" {
		t.Fatal("last entry is not the reply")
	}
	// Each user message past MaxMessages - 1 displaces the oldest one,
	// leaving a slot for the reply.
	for i := 200; i < MaxMessages; i++ {
		context.User(fmt.Sprintf("u%d", i), assessmentText(fmt.Sprintf("step %d", i)))
	}
	if !context.AuthorizationComplete {
		t.Fatal("history is incomplete")
	}
	context.User("u-one-too-many", assessmentText("step 256"))
	if !context.AuthorizationComplete || context.userCount() != MaxMessages-1 {
		t.Fatalf("complete %v user count %d", context.AuthorizationComplete, context.userCount())
	}
	if slices.Contains(assessmentIDs(context.Messages), "user:u0") {
		t.Fatal("the oldest user message was kept")
	}
	if last := context.Messages[len(context.Messages)-1].ID; last != "user:u-one-too-many" {
		t.Fatalf("last = %q", last)
	}

	// 256 user prompts and then the reply: the reply fits by displacing the
	// oldest exchange, not by exceeding the cap.
	full := DefaultContextHistory()
	for i := 0; i < MaxMessages; i++ {
		full.User(fmt.Sprintf("u%d", i), assessmentText(fmt.Sprintf("step %d", i)))
	}
	reply := "reply"
	full.Assistant(&reply, 0, "done", "")
	if len(full.Messages) != MaxMessages {
		t.Fatalf("messages = %d", len(full.Messages))
	}
	ids := assessmentIDs(full.Messages)
	if full.Messages[len(full.Messages)-1].ID != "reply" || slices.Contains(ids, "user:u0") || !slices.Contains(ids, "user:u1") {
		t.Fatalf("ids = %v", ids)
	}
}

// Hard-won: a893e12: oversized assessment history was dropped instead of evicting old assistant entries to preserve the reply.
func TestShrinkingToAWireLimitDropsOldAssistantEntriesButKeepsTheReply(t *testing.T) {
	context := DefaultContextHistory()
	context.User("u", assessmentText("do the thing"))
	for i := 0; i < 12; i++ {
		id := fmt.Sprintf("a%d", i)
		context.Assistant(&id, uint64(i), strings.Repeat("z", 1000), "")
	}
	size := func(c *ContextHistory) int {
		encoded, err := json.Marshal(c)
		if err != nil {
			t.Fatal(err)
		}
		return len(encoded)
	}
	limit := 5_000
	if !context.ShrinkUntil(func(c *ContextHistory) bool { return size(c) <= limit }) {
		t.Fatal("shrink gave up")
	}
	if size(&context) > limit || !context.AssistantHistoryOmitted {
		t.Fatalf("size %d omitted %v", size(&context), context.AssistantHistoryOmitted)
	}
	if !slices.Contains(assessmentIDs(context.Messages), "user:u") {
		t.Fatal("the user message was dropped")
	}
	if last := context.Messages[len(context.Messages)-1].ID; last != "a11" {
		t.Fatalf("last = %q", last)
	}
	if context.FinalReplyOmitted {
		t.Fatal("final reply omitted")
	}
	evidence := context.Evidence()
	if err := evidence.Validate(); err != nil {
		t.Fatalf("validate: %v", err)
	}
	// Once only the user message and the final reply remain, it gives up.
	if context.ShrinkUntil(func(c *ContextHistory) bool { return size(c) <= 100 }) {
		t.Fatal("shrink claimed to fit 100 bytes")
	}
}

func TestALongFinalReplyIsTrimmedRatherThanOmitted(t *testing.T) {
	context := DefaultContextHistory()
	context.User("u", assessmentText("write the report"))
	reply := "reply"
	for chunk := 0; chunk < 40; chunk++ {
		context.Assistant(&reply, uint64(chunk), strings.Repeat("r", 1024), "")
	}
	if context.FinalReplyOmitted || !context.AuthorizationComplete {
		t.Fatalf("final omitted %v complete %v", context.FinalReplyOmitted, context.AuthorizationComplete)
	}
	last := context.Messages[len(context.Messages)-1]
	if last.Role != "assistant" || !strings.Contains(last.Text, "bytes omitted from the middle") {
		t.Fatalf("last = %+v", last)
	}
	evidence := context.Evidence()
	if err := evidence.Validate(); err != nil {
		t.Fatalf("validate: %v", err)
	}
}

func TestContextHistoryUserReportsAttachmentOnlyExchanges(t *testing.T) {
	imageOnly := []schema.ContentBlock{
		{Kind: schema.ContentBlockKindImage, Image: &schema.ImageContent{Data: "aW1hZ2U=", MimeType: "image/png"}},
	}
	context := DefaultContextHistory()
	if context.User("prompt-empty", assessmentText("   \n\t ")) {
		t.Fatal("whitespace-only prompt should not begin an exchange")
	}
	if context.User(GeneratedPromptSessionMessageTurn.CommandID("peer-1"), imageOnly) {
		t.Fatal("generated attachment prompt should not begin an exchange")
	}
	if !context.AuthorizationComplete {
		t.Fatal("generated attachment prompt should not clear AuthorizationComplete")
	}
	if !context.User("prompt-image", imageOnly) {
		t.Fatal("human attachment-only prompt should begin an exchange")
	}
	if context.AuthorizationComplete {
		t.Fatal("human attachment-only prompt should clear AuthorizationComplete")
	}
	if len(context.Messages) != 0 {
		t.Fatalf("attachment-only prompt should not append blank message: %+v", context.Messages)
	}
}

// A reply takes an entry only once it draws something, and the entry is the
// whole reply trimmed, wherever the provider split it and whether or not the
// history was saved between the chunks. A reply that never draws anything
// leaves no entry and does not become the open reply.
func TestAssistantEntryIsTheWholeReplyAtEverySplit(t *testing.T) {
	osc := "\x1b]0;" + strings.Repeat("a", 7000)
	csi := "\x1b[" + strings.Repeat("0", 7000)
	invisible := strings.Repeat("\x1b[0m\u202c", 1000)
	replies := []string{
		osc + "\x07Done.", osc + "\x1b\\Done.", osc + "\x07", osc + "\x1b\\", osc,
		csi + "mDone.", csi + "m", invisible + "\x1b(B", invisible + "\x1b(BDone.",
		strings.Repeat(" \n", 3500) + "Done.", strings.Repeat(" \n", 3500),
		"Done." + osc, "\x1b[0mDone.", "  \n", "\u202c\u2066", "",
	}
	prompt := []schema.ContentBlock{{Kind: schema.ContentBlockKindText, Text: &schema.TextContent{Text: "Set the title."}}}
	for _, reply := range replies {
		blank, whole := VisibleTextBlank(reply), TrimMiddle(reply)
		for split := range len(reply) + 1 {
			if split < len(reply) && !utf8.RuneStart(reply[split]) || !assessmentTestSplitPoint(len(reply), split) {
				continue
			}
			history := DefaultContextHistory()
			history.User("0", prompt)
			id := "reply"
			for _, chunk := range []string{reply[:split], reply[split:]} {
				history.Assistant(&id, 1, chunk, "")
				if split%91 == 0 {
					saved, err := json.Marshal(history)
					if err != nil {
						t.Fatal(err)
					}
					history = ContextHistory{}
					if err := json.Unmarshal(saved, &history); err != nil {
						t.Fatal(err)
					}
				}
			}
			replies := history.Messages[1:]
			if blank {
				if len(replies) != 0 || history.OpenAssistantID != nil {
					t.Fatalf("%.40q split at %d: entries %.40q, open %v", reply, split, replies, history.OpenAssistantID)
				}
				continue
			}
			if len(replies) != 1 || replies[0].Text != whole || history.OpenAssistantID == nil || *history.OpenAssistantID != id {
				t.Fatalf("%.40q split at %d: entries %.60q, want %.60q", reply, split, replies, whole)
			}
		}
	}
}

// assessmentTestSplitPoint is every split near either end and around the
// trim limits, and one in 7 elsewhere, so the splits of a 7 KB reply stay
// quick under the race detector.
func assessmentTestSplitPoint(length, split int) bool {
	for _, edge := range []int{0, length, MessageHeadBytes, MessageTailBytes, MessageHeadBytes + MessageTailBytes, length - MessageTailBytes} {
		if split >= edge-16 && split <= edge+16 {
			return true
		}
	}
	return split%7 == 0
}

// A reply that draws nothing is not the open reply: the one before it stays
// open, so the turn's question message is the reply the evidence ends with.
// Text that follows, named or not, still belongs to the reply that drew
// nothing.
func TestBlankReplyLeavesTheReplyBeforeItOpen(t *testing.T) {
	prompt := []schema.ContentBlock{{Kind: schema.ContentBlockKindText, Text: &schema.TextContent{Text: "Fix it."}}}
	named := "blank"
	for _, continued := range []*string{nil, &named} {
		history := DefaultContextHistory()
		history.User("0", prompt)
		question, blank := "question", "blank"
		history.Assistant(&question, 1, "Shall I commit?", "")
		history.Assistant(&blank, 2, "\x1b[0m", "")
		if open := history.OpenAssistantID; open == nil || *open != question {
			t.Fatalf("open reply %v, want %q", open, question)
		}
		if evidence := history.Evidence(); evidence.Messages[len(evidence.Messages)-1].ID != question {
			t.Fatalf("evidence %q", evidence.Messages)
		}
		history.Assistant(continued, 3, "Committed.", "")
		last := history.Messages[len(history.Messages)-1]
		if open := history.OpenAssistantID; open == nil || *open != blank || last.ID != blank || last.Text != "\x1b[0mCommitted." {
			t.Fatalf("continued by %v: open %v, last %q", continued, open, last)
		}
	}
}

// A dismissal sets aside what came before the open replies. Replies of a
// later turn stay visible however they interleave: with A, B and A again,
// the open reply A comes before B, and both stay, also when the person
// dismisses again and when A goes on. The question's turn may have completed
// while a goal kept its replies open; they are set aside all the same.
func TestDismissalKeepsInterleavedOpenRepliesVisible(t *testing.T) {
	prompt := []schema.ContentBlock{{Kind: schema.ContentBlockKindText, Text: &schema.TextContent{Text: "Fix it."}}}
	visible := func(h *ContextHistory) []string {
		var shown []string
		for _, m := range h.ReaderView().Messages {
			shown = append(shown, m.ID+"="+m.Text)
		}
		return shown
	}
	for _, completed := range []bool{true, false} {
		history := DefaultContextHistory()
		history.User("0", prompt)
		question, a, b := "question", "A", "B"
		history.Assistant(&question, 1, "Shall I commit?", "")
		if completed {
			history.CloseAssistant()
		} else {
			// The turn completed while a goal kept its replies open.
			history.CompleteTurn()
		}
		history.Assistant(&a, 2, "First ", "")
		history.Assistant(&b, 3, "Other.", "")
		history.Assistant(&a, 4, "part.", "")
		want := []string{"user:0=Fix it.", "B=Other.", "A=First part."}
		for dismissal := range 2 {
			history.SetAsideReplies(false)
			if got := visible(&history); !slices.Equal(got, want) || *history.OpenAssistantID != a {
				t.Fatalf("completed %v, dismissal %d: visible %q, open %q", completed, dismissal, got, *history.OpenAssistantID)
			}
		}
		history.Assistant(&a, 5, " Done.", "")
		want[len(want)-1] = "A=First part. Done."
		if got := visible(&history); !slices.Equal(got, want) {
			t.Fatalf("completed %v: after the dismissals A went on to %q", completed, got)
		}
	}
}

// trimCutEscapeTexts are messages whose trim cuts each escape sequence kind
// at every byte: invisible payload ('a'), then text that draws. In the first
// group each is visible filler, the sequence, "Done." and k more visible
// bytes, so the tail cut, MessageTailBytes from the end, sweeps the sequence
// as k grows; in the second the sequence moves across the head cut.
func trimCutEscapeTexts() []string {
	payload := strings.Repeat("a", 60)
	sequences := []string{
		"\x1b]0;" + payload + "\x07",
		"\x1b]0;" + payload + "\x1b\\",
		"\x1bP" + payload + "\x1b\\",
		"\x1bX" + payload + "\x1b\\",
		"\x1b^" + payload + "\x1b\\",
		"\x1b_" + payload + "\x1b\\",
		"\x1b[" + strings.Repeat("0;", 30) + "m",
		strings.Repeat("\x1b(B\x1b7\x1b#8", 10),
	}
	var texts []string
	for _, sequence := range sequences {
		first := MessageTailBytes - len(sequence) - len("Done.") - 3
		for k := first; k <= MessageTailBytes; k++ {
			texts = append(texts, strings.Repeat("v", 6000)+sequence+"Done."+strings.Repeat("w", k))
		}
		// The head cut, at every byte of the sequence.
		for j := range len(sequence) + 1 {
			texts = append(texts, strings.Repeat("v", MessageHeadBytes-j)+sequence+strings.Repeat("w", 3000))
		}
	}
	// A huge invisible sequence before a short reply, and one still open at
	// the end of the text.
	for _, end := range []string{"\x07", "\x1b\\", ""} {
		for k := range 3 {
			texts = append(texts, "\x1b]0;"+strings.Repeat("a", 7000)+end+"Done."+strings.Repeat("w", k))
		}
	}
	return texts
}

// checkTrimmedHidesCutEscapes fails unless trimmed is text with its middle
// replaced by the marker, the marker draws, the tail reads as it did in text (what it draws is
// what the end of text draws, and none of the invisible payload), and the
// counts add up.
func checkTrimmedHidesCutEscapes(t *testing.T, text, trimmed string) {
	t.Helper()
	head := text[:agentFloorCharBoundary(text, MessageHeadBytes)]
	rest, ok := strings.CutPrefix(trimmed, head+"\n[... ")
	if !ok {
		t.Fatalf("%.40q: trimmed text does not keep the head: %.60q", text, trimmed)
	}
	count, tail, ok := strings.Cut(rest, trimMiddleMarkerSuffix)
	if !ok {
		t.Fatalf("%.40q: no marker in %.60q", text, trimmed)
	}
	if omitted, err := strconv.Atoi(count); err != nil || omitted != len(text)-len(head)-len(tail) || len(tail) > MessageTailBytes {
		t.Fatalf("%.40q: omitted %q with a %d-byte tail of a %d-byte text", text, count, len(tail), len(text))
	}
	if marker := "\n[... " + count + trimMiddleMarkerSuffix; !strings.Contains(SanitizeTerminalText(trimmed), marker) {
		t.Fatalf("%.40q: the marker does not draw in %.80q", text, SanitizeTerminalText(trimmed))
	}
	drawn := SanitizeTerminalText(tail)
	if strings.Contains(drawn, "a") || !strings.HasSuffix(SanitizeTerminalText(text), drawn) {
		t.Fatalf("%.40q: the tail draws %.80q, which the end of the text does not", text, drawn)
	}
}

// A trim that cuts an escape sequence must not leave the rest of its payload
// to draw after the marker, whose line break ends the sequence, and it must
// trim a reply the same way however it arrived in chunks.
func TestTrimMiddleKeepsTheRestOfACutEscapeSequenceInvisible(t *testing.T) {
	texts := trimCutEscapeTexts()
	for i, text := range texts {
		trimmed := TrimMiddle(text)
		checkTrimmedHidesCutEscapes(t, text, trimmed)
		// Every huge sequence and a spread of the cuts.
		if i%23 != 0 && i < len(texts)-9 {
			continue
		}
		for _, chunks := range [][]int{{1}, {3}, {2049}, {6145, 1}} {
			if chunked := appendInChunks(text, chunks); chunked != trimmed {
				t.Fatalf("%.40q in chunks of %v: %.60q, want %.60q", text, chunks, chunked, trimmed)
			}
		}
	}
}

// The live history keeps a long prompt and a long reply trimmed; the part
// after the marker must not draw a cut sequence's payload, wherever the
// reply's chunks split it (here between the two bytes of the string
// terminator the tail cut falls inside).
func TestTrimmedHistoryEntriesKeepACutEscapePayloadInvisible(t *testing.T) {
	sequence := "\x1b]0;" + strings.Repeat("a", 60) + "\x1b\\"
	text := strings.Repeat("v", 6000) + sequence + "Done." + strings.Repeat("w", MessageTailBytes-6)
	terminator := strings.LastIndex(text, "\x1b\\")
	if len(text)-MessageTailBytes != terminator+1 {
		t.Fatalf("the tail cut is at %d, not inside the terminator at %d", len(text)-MessageTailBytes, terminator)
	}
	history := DefaultContextHistory()
	history.User("0", []schema.ContentBlock{{Kind: schema.ContentBlockKindText, Text: &schema.TextContent{Text: text}}})
	id := "reply"
	for _, chunk := range []string{text[:terminator+1], text[terminator+1:]} {
		history.Assistant(&id, 1, chunk, "")
	}
	if len(history.Messages) != 2 {
		t.Fatalf("entries %.60q", history.Messages)
	}
	for _, entry := range history.Messages {
		checkTrimmedHidesCutEscapes(t, text, entry.Text)
	}
}

func TestDismissalPartitionsResumedGoalReply(t *testing.T) {
	h := DefaultContextHistory()
	q, x := "Q", "X"
	h.Assistant(&q, 1, "Ready?", "")
	h.CompleteTurn()
	h.Assistant(&x, 2, "Next.", "")
	h.Assistant(&q, 3, " Waiting.", "")
	if h.Messages[1].ID != q {
		t.Fatalf("before dismissal: %q", h.Messages)
	}
	h.SetAsideReplies(false)
	if got := h.ReaderView().Messages; len(got) != 1 || got[0].ID != x || h.Messages[0].ID != q || h.Messages[0].Text != "Ready? Waiting." || h.Messages[1].ID != x {
		t.Fatalf("stored %q visible %q", h.Messages, got)
	}
	// The turn's reply is the one left visible, for the question link too.
	snapshot := RelaySnapshot{AssessmentContext: &h}
	if h.OpenAssistantID == nil || *h.OpenAssistantID != x || h.LastReplyID != x {
		t.Fatalf("open %v, last %q after the dismissal", h.OpenAssistantID, h.LastReplyID)
	}
	if link := completedReplyMessage(&snapshot); link == nil || *link != "agent:X" {
		t.Fatalf("completed reply links to %v", link)
	}
	// A dismissal that sets aside the only reply leaves none as the turn's.
	only := DefaultContextHistory()
	only.Assistant(&q, 1, "Ready?", "")
	only.CompleteTurn()
	only.Assistant(&q, 2, " Waiting.", "")
	only.SetAsideReplies(false)
	if only.OpenAssistantID != nil || only.LastReplyID != "" || len(only.ReaderView().Messages) != 0 {
		t.Fatalf("open %v, last %q, visible %q", only.OpenAssistantID, only.LastReplyID, only.ReaderView().Messages)
	}
}

// Each reply's ID counts once against the checkpoint budget: a reply with an
// entry is stored without the ID its entry holds, and the history keeps its
// replies' ids, whether they drew or not, across a round trip.
func TestCheckpointStoresEachOpenReplyIDOnce(t *testing.T) {
	text := func(s string) []schema.ContentBlock {
		return []schema.ContentBlock{{Kind: schema.ContentBlockKindText, Text: &schema.TextContent{Text: s}}}
	}
	for _, tc := range []struct {
		name     string
		idBytes  int
		users    int
		assessed bool
	}{
		{"turn in progress", 600, 1, false},
		// User text whole up to its budget, kept in the assessment's copy too.
		{"pending assessment", 250, UserBytes / (MessageHeadBytes + MessageTailBytes), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := DefaultContextHistory()
			for i := range tc.users {
				h.User(fmt.Sprint(i), text(strings.Repeat("x", MessageHeadBytes+MessageTailBytes)))
			}
			for i := range MaxMessages - tc.users {
				id := fmt.Sprintf("%0*d", tc.idBytes, i)
				h.Assistant(&id, uint64(i+1), fmt.Sprintf("Step %d.", i), "")
			}
			if len(h.Messages) != MaxMessages || len(h.OpenReplies) != MaxMessages-tc.users {
				t.Fatalf("%d entries, %d open replies", len(h.Messages), len(h.OpenReplies))
			}
			state := Checkpoint{Version: 1, Context: &h}
			if tc.assessed {
				a := TurnAssessmentPending("turn", 1, 1, CompletionEvidence{})
				view := h.ReaderView()
				a.Evidence = &TurnEvidence{Authorization: &view}
				state.Assessment = &a
			}
			encoded, err := json.Marshal(state)
			if err != nil {
				t.Fatal(err)
			}
			decoded, err := CheckpointDecode(json.RawMessage(encoded))
			if err != nil {
				t.Fatalf("checkpoint of %d bytes: %v", len(encoded), err)
			}
			if !reflect.DeepEqual(decoded.Context.OpenReplies, h.OpenReplies) {
				t.Fatalf("open replies came back as %+v", decoded.Context.OpenReplies)
			}
		})
	}
}

func TestContextHistoryRoundTripRestoresEntryReplyIDs(t *testing.T) {
	h := DefaultContextHistory()
	h.User("0", []schema.ContentBlock{{Kind: schema.ContentBlockKindText, Text: &schema.TextContent{Text: "Fix it."}}})
	a, p, b := "A", "P", "B"
	h.Assistant(&a, 1, "First.", "")
	h.Assistant(&p, 2, "\x1b[", "")
	h.Assistant(&b, 3, "Second.", "")
	before := slices.Clone(h.OpenReplies)
	encoded, err := json.Marshal(h)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(h.OpenReplies, before) {
		t.Fatalf("marshaling changed the open replies to %+v", h.OpenReplies)
	}
	var stored struct {
		OpenReplies []map[string]any `json:"open_replies"`
	}
	if err := json.Unmarshal(encoded, &stored); err != nil {
		t.Fatal(err)
	}
	for _, r := range stored.OpenReplies {
		if _, named := r["id"]; named != (r["state"] == nil) {
			t.Fatalf("stored open reply %v", r)
		}
	}
	var decoded ContextHistory
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(decoded, h) {
		t.Fatalf("round trip gave %+v, want %+v", decoded, h)
	}
}

func TestContextHistoryRefusesOpenRepliesThatDoNotMatchTheirEntries(t *testing.T) {
	for name, fields := range map[string]string{
		"more entries than messages": `"messages":[],"open_replies":[{"state":"entry"}]`,
		"entry is a user message":    `"messages":[{"id":"user:0","role":"user","text":"Fix it."}],"open_replies":[{"state":"entry"}]`,
		"entry has another id":       `"messages":[{"id":"user:0","role":"user","text":"Fix it."},{"id":"A","role":"assistant","text":"Done."}],"open_replies":[{"id":"B","state":"entry"}]`,
		"unknown state":              `"messages":[],"open_replies":[{"id":"A","state":"gone"}]`,
	} {
		t.Run(name, func(t *testing.T) {
			var h ContextHistory
			data := `{"authorization_complete":true,"assistant_history_omitted":false,` + fields + `}`
			if err := json.Unmarshal([]byte(data), &h); err == nil {
				t.Fatalf("accepted %s as %+v", data, h)
			}
		})
	}
}
