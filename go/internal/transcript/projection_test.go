// Port of mj-transcript/src/projection/tests.rs.

package transcript

import (
	"bytes"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/BrokkAi/acp-go/jsonvalue"
	"github.com/BrokkAi/acp-go/schema"
	acp "github.com/BrokkAi/acp-go/schema/unstable"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

func projectionEvent(t testing.TB, previous *core.MaterializedSession, observation core.RelayObservation) core.RelayEvent {
	t.Helper()
	event := core.RelayEvent{
		Format:         core.RelayEventFormatV1,
		Ordinal:        previous.AppliedEventOrdinal + 1,
		PreviousDigest: previous.AppliedEventDigest,
		Observation:    observation,
	}
	event.RecordedAtMs = int64(event.Ordinal) * 100
	projectionRedigest(t, &event)
	return event
}

func projectionRedigest(t testing.TB, event *core.RelayEvent) {
	t.Helper()
	digest, err := core.RelayEventDigest(event)
	if err != nil {
		t.Fatalf("relay event digest: %v", err)
	}
	event.Digest = digest
}

// projectionApply returns the mutation that it applied.
func projectionApply(t testing.TB, session *core.MaterializedSession, event core.RelayEvent) core.MaterializedSessionMutation {
	t.Helper()
	projected, err := ProjectRelayEvent(session, &event)
	if err != nil {
		t.Fatalf("project relay event %d: %v", event.Ordinal, err)
	}
	if err := ApplyCommittedProjectionEvent(session, &event, projected.Mutation); err != nil {
		t.Fatalf("apply relay event %d: %v", event.Ordinal, err)
	}
	return projected.Mutation
}

func projectionApplyObservation(t testing.TB, session *core.MaterializedSession, observation core.RelayObservation) {
	t.Helper()
	projectionApply(t, session, projectionEvent(t, session, observation))
}

func projectionApplyIndexedObservation(t testing.TB, session *core.MaterializedSession, index *ProjectionIndex, observation core.RelayObservation) {
	t.Helper()
	next := projectionEvent(t, session, observation)
	projected, err := ProjectRelayEventIndexed(session, index, &next)
	if err != nil {
		t.Fatalf("project relay event %d: %v", next.Ordinal, err)
	}
	if err := ApplyCommittedProjectionEventIndexed(session, index, &next, projected.Mutation); err != nil {
		t.Fatalf("apply relay event %d: %v", next.Ordinal, err)
	}
}

// projectionClone is MaterializedSession::clone: the copy can be projected
// without disturbing the original.
func projectionClone(session *core.MaterializedSession) core.MaterializedSession {
	clone := *session
	clone.Transcript = slices.Clone(session.Transcript)
	clone.QueuedPrompts = slices.Clone(session.QueuedPrompts)
	clone.PendingElicitations = slices.Clone(session.PendingElicitations)
	clone.Configuration = cloneSessionConfiguration(session.Configuration)
	return clone
}

// projectionJSONText is a value's JSON, for comparing values as Rust's
// PartialEq compares them.
func projectionJSONText(t testing.TB, value any) string {
	t.Helper()
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("marshal %T: %v", value, err)
	}
	return string(encoded)
}

func projectionAssertJSONEqual(t testing.TB, got, want any, what string) {
	t.Helper()
	if left, right := projectionJSONText(t, got), projectionJSONText(t, want); left != right {
		t.Fatalf("%s differs:\n got: %s\nwant: %s", what, left, right)
	}
}

func projectionParse(t testing.TB, data []byte) any {
	t.Helper()
	value, err := jsonvalue.Parse(data)
	if err != nil {
		t.Fatalf("parse %s: %v", data, err)
	}
	return value
}

// projectionMember reads a member of a parsed JSON object.
func projectionMember(value any, key string) any {
	object, _ := value.(jsonvalue.Object)
	member, _ := object.Get(key)
	return member
}

func projectionPrompt(text string) core.RelayCommandPrompt {
	return core.RelayCommandPrompt{Prompt: []schema.ContentBlock{textBlock(text)}}
}

func projectionQueued(commandID string, command core.RelayCommand, createdAtMs int64) core.RelayObservationCommandQueued {
	return core.RelayObservationCommandQueued{CommandID: commandID, Command: command, CreatedAtMs: createdAtMs}
}

func projectionStarted(commandID string, startedAtMs int64) core.RelayObservationCommandStarted {
	return core.RelayObservationCommandStarted{CommandID: commandID, StartedAtMs: startedAtMs}
}

func projectionPromptCompleted(commandID, stopReason string) core.RelayObservationCommandCompleted {
	return core.RelayObservationCommandCompleted{
		CommandID: commandID,
		Outcome:   core.RelayCommandOutcomePrompt{StopReason: stopReason},
	}
}

func projectionUpdate(update schema.SessionUpdate) core.RelayObservationSessionUpdate {
	return core.RelayObservationSessionUpdate{Update: update}
}

func projectionUpdateJSON(t testing.TB, text string) core.RelayObservationSessionUpdate {
	t.Helper()
	var update schema.SessionUpdate
	if err := json.Unmarshal([]byte(text), &update); err != nil {
		t.Fatalf("decode session update %s: %v", text, err)
	}
	return core.RelayObservationSessionUpdate{Update: update}
}

func projectionChunk(text string, messageID *string) *schema.ContentChunk {
	chunk := &schema.ContentChunk{Content: textBlock(text)}
	if messageID != nil {
		id := schema.MessageId(*messageID)
		chunk.MessageID = &id
	}
	return chunk
}

// projectionUntaggedAgentChunk is an agent message chunk with no message_id,
// as Grok Build's goal mode streams them.
func projectionUntaggedAgentChunk(text string) core.RelayObservation {
	return projectionUpdate(schema.SessionUpdate{
		Kind:              schema.SessionUpdateKindAgentMessageChunk,
		AgentMessageChunk: projectionChunk(text, nil),
	})
}

// projectionUntaggedThoughtChunk is an agent thought chunk with no
// message_id, mirroring projectionUntaggedAgentChunk.
func projectionUntaggedThoughtChunk(text string) core.RelayObservation {
	return projectionUpdate(schema.SessionUpdate{
		Kind:              schema.SessionUpdateKindAgentThoughtChunk,
		AgentThoughtChunk: projectionChunk(text, nil),
	})
}

func projectionAgentChunk(text, messageID string) core.RelayObservation {
	return projectionUpdate(schema.SessionUpdate{
		Kind:              schema.SessionUpdateKindAgentMessageChunk,
		AgentMessageChunk: projectionChunk(text, &messageID),
	})
}

func projectionThoughtChunk(text, messageID string) core.RelayObservation {
	return projectionUpdate(schema.SessionUpdate{
		Kind:              schema.SessionUpdateKindAgentThoughtChunk,
		AgentThoughtChunk: projectionChunk(text, &messageID),
	})
}

func projectionToolCall(call schema.ToolCall) core.RelayObservation {
	return projectionUpdate(schema.SessionUpdate{Kind: schema.SessionUpdateKindToolCall, ToolCall: &call})
}

func projectionToolCallUpdate(update schema.ToolCallUpdate) core.RelayObservation {
	return projectionUpdate(schema.SessionUpdate{Kind: schema.SessionUpdateKindToolCallUpdate, ToolCallUpdate: &update})
}

func projectionStatus(status schema.ToolCallStatus) *schema.ToolCallStatus {
	return &status
}

// projectionTerminalToolCall is a tool call whose only content is a terminal
// reference, the shape kimi-code sends for every Bash call.
func projectionTerminalToolCall(callID, terminalID string) core.RelayObservation {
	return projectionToolCall(schema.ToolCall{
		ToolCallID: schema.ToolCallId(callID),
		Title:      "shell",
		Content: []schema.ToolCallContent{{
			Kind:     schema.ToolCallContentKindTerminal,
			Terminal: &schema.Terminal{TerminalID: schema.TerminalId(terminalID)},
		}},
	})
}

func projectionTerminalOutput(terminalID string) core.RelayObservation {
	exitCode := uint32(0)
	return core.RelayObservationTerminalOutput{
		TerminalID: terminalID,
		Output:     "build finished\n",
		ExitCode:   &exitCode,
	}
}

func projectionFallbackTerminalTool(terminalID, command string) core.RelayObservation {
	return projectionToolCall(core.FallbackTerminalToolCall(terminalID, command))
}

func projectionAttachedTerminalOutputs(t testing.TB, item *core.TranscriptItem) []core.TerminalOutputRecord {
	t.Helper()
	body, ok := item.Body.(core.TranscriptBodyTool)
	if !ok {
		t.Fatalf("expected a tool item, got %#v", item.Body)
	}
	return body.TerminalOutputs
}

// projectionBytes is a string's bytes as a JSON array, as serde writes
// &[u8].
func projectionBytes(text string) []any {
	values := make([]any, len(text))
	for i := 0; i < len(text); i++ {
		values[i] = int64(text[i])
	}
	return values
}

func projectionRawJSON(t testing.TB, value any) json.RawMessage {
	t.Helper()
	encoded, err := projectionJSON(value)
	if err != nil {
		t.Fatalf("marshal %T: %v", value, err)
	}
	return encoded
}

func projectionKimiRawToolUpdate(t testing.TB, callID, output string) core.RelayObservation {
	return projectionToolCallUpdate(schema.ToolCallUpdate{
		ToolCallID: schema.ToolCallId(callID),
		Status:     projectionStatus(schema.ToolCallStatusCompleted),
		RawOutput: projectionRawJSON(t, jsonvalue.Object{
			{Key: "type", Value: "Bash"},
			{Key: "output", Value: projectionBytes(output)},
			{Key: "exit_code", Value: int64(0)},
			{Key: "command", Value: "cargo test"},
		}),
	})
}

func projectionCallMember(t testing.TB, item *core.TranscriptItem, key string) any {
	t.Helper()
	body, ok := item.Body.(core.TranscriptBodyTool)
	if !ok {
		t.Fatalf("expected a tool item, got %#v", item.Body)
	}
	return projectionMember(projectionParse(t, body.Call.Value()), key)
}

func projectionFindItem(session *core.MaterializedSession, stableID string) *core.TranscriptItem {
	for _, item := range session.Transcript {
		if item.StableID == stableID {
			return item
		}
	}
	return nil
}

func projectionStreamingAgent(session *core.MaterializedSession) bool {
	for _, item := range session.Transcript {
		if body, ok := item.Body.(core.TranscriptBodyAgent); ok && body.Streaming {
			return true
		}
	}
	return false
}

func projectionIsRunning(session *core.MaterializedSession) bool {
	_, running := session.Execution.(core.MaterializedExecutionStateRunning)
	return running
}

func projectionIsIdle(session *core.MaterializedSession) bool {
	_, idle := session.Execution.(core.MaterializedExecutionStateIdle)
	return idle
}

func projectionSystemText(item *core.TranscriptItem) (string, bool) {
	body, ok := item.Body.(core.TranscriptBodySystem)
	return body.Text, ok
}

func uint64Pointer(value uint64) *uint64 { return &value }

func TestHiddenHandoffStateSurvivesPromptDeliveryAndCanonicalExport(t *testing.T) {
	session := core.MaterializedSessionEmpty("handoff-projection")
	source, err := CanonicalSessionFromMaterialized(&session)
	if err != nil {
		t.Fatal(err)
	}
	text := ModelHandoffOpening + "verified state\n\n<retained_recent_context>\nrecent work</retained_recent_context>"
	marked, err := EncodeHandoff(&source, text)
	if err != nil {
		t.Fatal(err)
	}
	projectionApplyObservation(t, &session, projectionQueued("install-context",
		core.RelayCommandInstallPromptContext{Text: marked}, 100))
	if len(session.Transcript) != 0 {
		t.Fatalf("hidden context entered the transcript: %#v", session.Transcript)
	}
	if _, ok := session.Configuration.Values[HandoffStateKey]; !ok {
		t.Fatal("handoff state was not projected")
	}
	projectionApplyObservation(t, &session, projectionQueued("first-prompt", projectionPrompt("continue work"), 200))
	projectionApplyObservation(t, &session, projectionStarted("first-prompt", 300))
	projectionApplyObservation(t, &session, core.RelayObservationSessionConfigured{ConfigOptions: []schema.SessionConfigOption{}})
	canonical, err := CanonicalSessionFromMaterialized(&session)
	if err != nil {
		t.Fatal(err)
	}
	state, ok := ReusableHandoff(&canonical)
	if !ok {
		t.Fatal("no reusable handoff after canonical export")
	}
	if state.Summary != "verified state\n\n<retained_recent_context>\nrecent work</retained_recent_context>" {
		t.Fatalf("summary = %q", state.Summary)
	}
	for _, item := range canonical.Transcript {
		if body, ok := item.Body.(core.CanonicalTranscriptBodyUser); ok &&
			strings.Contains(core.MaterializedContentText(body.Content), "verified state") {
			t.Fatalf("the hidden handoff became a user row: %#v", item)
		}
	}

	pasted := core.MaterializedSessionEmpty("pasted-handoff")
	projectionApplyObservation(t, &pasted, projectionQueued("pasted", projectionPrompt(marked), 100))
	if _, ok := pasted.Configuration.Values[HandoffStateKey]; ok {
		t.Fatal("a pasted handoff installed hidden state")
	}
}

func TestHandoffProvenanceRejectsALaterUpdateToAnOldToolAndClear(t *testing.T) {
	session := core.MaterializedSessionEmpty("handoff-freshness")
	source, err := CanonicalSessionFromMaterialized(&session)
	if err != nil {
		t.Fatal(err)
	}
	source.EventFrontier = 1
	source.Transcript = append(source.Transcript, core.CanonicalTranscriptItem{
		StableID: "tool:old",
		Position: 1,
		Body:     core.CanonicalTranscriptBodyTool{Call: json.RawMessage(`{"toolCallId":"old","status":"in_progress"}`)},
	})
	state, err := HandoffStateCapture(&source, "old state")
	if err != nil {
		t.Fatal(err)
	}
	if valid, err := state.Validate(&source); err != nil || !valid {
		t.Fatalf("validate source = %v, %v", valid, err)
	}
	updated := source
	updated.Transcript = slices.Clone(source.Transcript)
	updated.Transcript[0].Body = core.CanonicalTranscriptBodyTool{Call: json.RawMessage(`{"toolCallId":"old","status":"completed"}`)}
	updated.EventFrontier = 3
	if valid, err := state.Validate(&updated); err != nil || valid {
		t.Fatalf("validate updated = %v, %v", valid, err)
	}

	cleared := source
	cleared.Transcript = slices.Clone(source.Transcript)
	cleared.EventFrontier = 2
	cleared.Transcript = append(cleared.Transcript, core.CanonicalTranscriptItem{
		StableID: "context-cleared:reset",
		Position: 2,
		Body:     core.CanonicalTranscriptBodySystem{Text: "clear"},
	})
	if valid, err := state.Validate(&cleared); err != nil || valid {
		t.Fatalf("validate cleared = %v, %v", valid, err)
	}
}

func projectionRenderedTranscript(session *core.MaterializedSession) string {
	title, ok := session.ResolvedTitle()
	if !ok {
		title = session.SessionID
	}
	rows := make([]string, 0, len(session.Transcript))
	for _, item := range session.Transcript {
		rows = append(rows, fmt.Sprintf("%d: %s", item.Position, TranscriptItemText(item)))
	}
	return fmt.Sprintf("Session: %s\n%s", title, strings.Join(rows, "\n"))
}

func projectionAppendTranscriptState(output *strings.Builder, label string, session *core.MaterializedSession) {
	if output.Len() > 0 {
		output.WriteByte('\n')
	}
	fmt.Fprintf(output, "=== %s (session transcript) ===\n", label)
	output.WriteString(projectionRenderedTranscript(session))
	output.WriteByte('\n')
}

func TestGoldenPlanProposalTranscript(t *testing.T) {
	var output strings.Builder
	session := core.MaterializedSessionEmpty("session-1")
	request := core.NormalizedPlanReview("plan-review-3",
		projectionParse(t, []byte(`{"plan":"1. Read the code\n2. Change it"}`)))
	projectionApplyObservation(t, &session, core.RelayObservationElicitationRequested{Request: request})
	projectionAppendTranscriptState(&output, "decision pending", &session)
	fmt.Fprintf(&output, "pending decisions: %d\n", len(session.PendingElicitations))

	accepted := request.ReplyText(&core.ElicitationResponse{
		Action:  core.ElicitationResponseAccept,
		Content: map[string]core.ElicitationValue{"action": core.ElicitationValueString("implement")},
	})
	projectionApplyObservation(t, &session, core.RelayObservationElicitationResolved{
		ElicitationID: "plan-review-3",
		Action:        "accept",
		Reply:         &accepted,
	})
	projectionAppendTranscriptState(&output, "proposal remains after accepting", &session)
	fmt.Fprintf(&output, "pending decisions: %d\n", len(session.PendingElicitations))

	conversation := core.MaterializedSessionEmpty("session-1")
	projectionApplyObservation(t, &conversation, projectionUntaggedAgentChunk("here is my plan"))
	projectionApplyObservation(t, &conversation, core.RelayObservationElicitationRequested{
		Request: core.NormalizedPlanReview("plan-review-1", projectionParse(t, []byte(`{"plan":"do the work"}`))),
	})
	projectionApplyObservation(t, &conversation, projectionUntaggedAgentChunk("starting now"))
	projectionAppendTranscriptState(&output, "proposal stays between its conversation", &conversation)

	question, err := core.ElicitationRequestFromACPParams("question-1", json.RawMessage(`{
		"mode": "form", "sessionId": "session-1", "message": "How should we build this?",
		"requestedSchema": {"type": "object", "properties": {
			"architecture": {"type": "string", "title": "Architecture", "oneOf": [
				{"const": "thin", "title": "Thin callers"}, {"const": "matrix", "title": "Dynamic matrix"}
			]},
			"architecture_note": {"type": "string", "title": "Other", "_meta": {
				"codex": {"role": "user_note", "questionId": "architecture"}
			}},
			"features": {"type": "array", "title": "Features", "items": {"type": "string", "anyOf": [
				{"const": "tui", "title": "Terminal"}, {"const": "web", "title": "Browser"}
			]}},
			"ratio": {"type": "number", "title": "Ratio"},
			"token": {"type": "string", "title": "Access token", "_meta": {"codex": {"isSecret": true}}},
			"token_note": {"type": "string", "title": "Other token", "_meta": {
				"codex": {"role": "user_note", "questionId": "token"}
			}},
			"verify": {"type": "boolean", "title": "Verify"},
			"workers": {"type": "integer", "title": "Workers"}
		}}
	}`))
	if err != nil {
		t.Fatal(err)
	}
	projectionApplyObservation(t, &conversation, core.RelayObservationElicitationRequested{Request: question})
	response := core.ElicitationResponse{
		Action: core.ElicitationResponseAccept,
		Content: map[string]core.ElicitationValue{
			"architecture_note": core.ElicitationValueString("Keep one owner.\n支持 Unicode"),
			"features":          core.ElicitationValueStringArray{"tui", "web"},
			"ratio":             core.ElicitationValueNumber(1.5),
			"token_note":        core.ElicitationValueString("private-token"),
			"verify":            core.ElicitationValueBoolean(true),
			"workers":           core.ElicitationValueInteger(4),
		},
	}
	if err := question.ValidateResponse(&response); err != nil {
		t.Fatal(err)
	}
	reply := question.ReplyText(&response)
	resolution := core.RelayObservationElicitationResolved{
		ElicitationID: question.ID,
		Action:        "accept",
		Reply:         &reply,
	}
	encoded, err := core.SerdeJSON(resolution)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(encoded, []byte("private-token")) {
		t.Fatalf("a secret answer reached the journal: %s", encoded)
	}
	decoded, err := core.UnmarshalRelayObservationJSON(encoded)
	if err != nil {
		t.Fatal(err)
	}
	projectionApplyObservation(t, &conversation, decoded)
	last := conversation.Transcript[len(conversation.Transcript)-1]
	if _, ok := last.Body.(core.TranscriptBodyUser); !ok {
		t.Fatalf("the answer is not a user row: %#v", last)
	}
	if last.IsTurnStart() {
		t.Fatal("an answer within a turn started a turn")
	}
	projectionApplyObservation(t, &conversation, projectionUntaggedAgentChunk("I will use one owner."))
	projectionAppendTranscriptState(&output, "custom answers and masked secrets between assistant messages", &conversation)

	var restored core.MaterializedSession
	if err := json.Unmarshal([]byte(projectionJSONText(t, conversation)), &restored); err != nil {
		t.Fatal(err)
	}
	projectionAssertJSONEqual(t, restored, conversation, "restored session")
	if projectionRenderedTranscript(&restored) != projectionRenderedTranscript(&conversation) {
		t.Fatal("the restored session renders differently")
	}

	// Harness IDs can repeat after restart; the journal ordinal owns identity.
	for _, response := range []core.ElicitationResponse{
		{Action: core.ElicitationResponseDecline},
		{Action: core.ElicitationResponseCancel},
	} {
		projectionApplyObservation(t, &conversation, core.RelayObservationElicitationRequested{Request: question})
		text := question.ReplyText(&response)
		projectionApplyObservation(t, &conversation, core.RelayObservationElicitationResolved{
			ElicitationID: question.ID,
			Action:        response.ActionName(),
			Reply:         &text,
		})
	}
	projectionApplyObservation(t, &conversation, core.RelayObservationElicitationRequested{Request: question})
	projectionApplyObservation(t, &conversation, core.RelayObservationElicitationResolved{
		ElicitationID: question.ID,
		Action:        "closed",
	})
	projectionAppendTranscriptState(&output, "explicit skip and cancel survive automatic withdrawal", &conversation)

	var reviewerEntries []core.ChatEntry
	recordedAt := int64(100)
	ApplyRuntimeEventToEntries(&reviewerEntries, 1, &recordedAt, core.RuntimeEventElicitationResolved{
		ElicitationID: "review-question",
		Action:        "accept",
		Reply:         &reply,
	})
	fmt.Fprintf(&output, "reviewer reply (%s):\n%s\n", reviewerEntries[0].Role, reviewerEntries[0].Text)

	core.AssertGolden(t, "testdata", "plan-proposal-transcript", output.String())
}

func TestGoldenSessionTitleProjection(t *testing.T) {
	var output strings.Builder

	provisional := core.MaterializedSessionEmpty("session-1")
	projectionApplyObservation(t, &provisional, projectionQueued("prompt-1", projectionPrompt("  fix the flaky\nresume test  "), 100))
	projectionAppendTranscriptState(&output, "first prompt supplies provisional title", &provisional)

	titled := core.MaterializedSessionEmpty("session-1")
	for _, prompt := range []struct {
		commandID, text string
		createdAtMs     int64
	}{{"prompt-1", "first prompt", 100}, {"prompt-2", "second prompt", 200}} {
		projectionApplyObservation(t, &titled, projectionQueued(prompt.commandID, projectionPrompt(prompt.text), prompt.createdAtMs))
	}
	projectionApplyObservation(t, &titled, projectionUpdate(schema.SessionUpdate{
		Kind: schema.SessionUpdateKindSessionInfoUpdate,
		SessionInfoUpdate: &schema.SessionInfoUpdate{
			Title: schema.Nullable[string]{Set: true, Value: "Agent-generated title"},
		},
	}))
	projectionAppendTranscriptState(&output, "harness title replaces provisional title", &titled)

	backfilled := core.MaterializedSessionEmpty("session-1")
	backfilled.Transcript = append(backfilled.Transcript, &core.TranscriptItem{
		StableID:        "user:prompt-1",
		Position:        1,
		CreatedAtMs:     100,
		LastChangedAtMs: 100,
		Body:            core.TranscriptBodyUser{Content: []json.RawMessage{projectionRawJSON(t, textBlock("original task"))}},
	})
	projectionApplyObservation(t, &backfilled, projectionQueued("prompt-2", projectionPrompt("follow-up task"), 200))
	projectionAppendTranscriptState(&output, "first existing prompt backfills title", &backfilled)

	// A mailbox wake sends the rendered event text as its prompt. A harness
	// such as codex-acp titles a new thread from that text, so the wrapper's
	// launch preamble must not become the session's name.
	woken := core.MaterializedSessionEmpty("session-1")
	rendered := core.RenderMailboxEvents([]core.MailboxEvent{projectionMailboxEvent(
		"github:owner/repo#12:merged:interested", "github", true, 100,
		core.MailboxEventBodyGithubPullRequestLifecycle{
			Change:    core.MailboxPullRequestChangeMerged,
			Number:    12,
			Title:     "Fix the parser",
			Actor:     "dana",
			Recipient: core.LifecycleRecipientInterested,
		})})
	projectionApplyObservation(t, &woken, projectionUpdate(schema.SessionUpdate{
		Kind: schema.SessionUpdateKindSessionInfoUpdate,
		SessionInfoUpdate: &schema.SessionInfoUpdate{
			Title: schema.Nullable[string]{Set: true, Value: rendered},
		},
	}))
	projectionAppendTranscriptState(&output, "mailbox events do not name the session", &woken)

	exitCode := int32(7)
	signal := "SIGTERM"
	for _, shell := range []struct {
		commandID, command string
		outcome            core.UserShellResult
	}{
		{"shell-exit", "cargo test -p mj-transcript", core.UserShellResult{
			Command:    "cargo test -p mj-transcript",
			Stdout:     "2 passed",
			Stderr:     "one expected warning",
			ExitCode:   &exitCode,
			DurationMs: 1_234,
			Status:     core.UserShellStatusExited,
		}},
		{"shell-signal", "long-running generator", core.UserShellResult{
			Command:    "long-running generator",
			Stdout:     "partial output",
			Signal:     &signal,
			DurationMs: 2_345,
			Status:     core.UserShellStatusSignaled,
		}},
	} {
		session := core.MaterializedSessionEmpty("session-1")
		projectionApplyObservation(t, &session, projectionQueued(shell.commandID, core.RelayCommandRunUserShell{Command: shell.command}, 300))
		kind := core.RelayCommandKindRunUserShell
		projectionApplyObservation(t, &session, core.RelayObservationCommandCompleted{
			Command:   &kind,
			CommandID: shell.commandID,
			Outcome:   core.RelayCommandOutcomeUserShell{Result: shell.outcome},
		})
		projectionAppendTranscriptState(&output, shell.commandID, &session)
	}

	core.AssertGolden(t, "testdata", "session-title-projection", output.String())
}

func projectionMailboxEvent(key, source string, wake bool, createdAtMs uint64, body core.MailboxEventBody) core.MailboxEvent {
	return core.MailboxEvent{Key: key, Source: source, Wake: wake, CreatedAtMs: createdAtMs, Body: body}
}

func projectionHookDelivery(events []core.MailboxEvent, hookEvent, leaseID string) core.RelayObservationMailboxEventsDelivered {
	keys := make([]string, 0, len(events))
	for _, event := range events {
		keys = append(keys, event.Key)
	}
	return core.RelayObservationMailboxEventsDelivered{
		EventKeys: keys,
		Path:      core.MailboxDeliveryPathToolHook,
		HookEvent: &hookEvent,
		Events:    events,
		LeaseID:   &leaseID,
	}
}

// Hard-won: #4625: an external-events row must omit the by-clause when a merge actor is unavailable.
func TestGoldenMailboxDeliveryTranscript(t *testing.T) {
	session := core.MaterializedSessionEmpty("session-mailbox")
	githubEvent := projectionMailboxEvent("github:owner/repo#12:comment:345", "github", false, 100,
		core.MailboxEventBodyGithubComment{
			ItemKind: core.GithubItemKindPullRequest,
			Number:   12,
			Title:    "Mailbox delivery",
			Author:   "alice",
			Body:     "The first comment line.\nThe second line is omitted from the notice.",
		})
	projectionApplyObservation(t, &session, projectionQueued("github-event", core.RelayCommandDeliverMailboxEvent{Event: githubEvent}, 100))
	projectionApplyObservation(t, &session, projectionHookDelivery([]core.MailboxEvent{githubEvent}, "PostToolUse", "hook-lease"))

	parentEvent := projectionMailboxEvent("parent:message:1", "parent", false, 300,
		core.MailboxEventBodyParentMessage{Text: "Please check this detail.\nThe whole second line must survive delivery."})
	projectionApplyObservation(t, &session, projectionQueued("parent-event", core.RelayCommandDeliverMailboxEvent{Event: parentEvent}, 300))
	promptCommandID := "user-prompt"
	projectionApplyObservation(t, &session, core.RelayObservationMailboxEventsDelivered{
		EventKeys:       []string{parentEvent.Key},
		Path:            core.MailboxDeliveryPathPrompt,
		PromptCommandID: &promptCommandID,
		Events:          []core.MailboxEvent{parentEvent},
	})

	const pullTitle = "Model Rust built-in macro values for CQ07"
	changesRequested := "changes_requested"
	var report core.SubagentFinishedReport
	if err := json.Unmarshal([]byte(`{
		"child_session_id": "child-1", "task_name": "Check parser",
		"state": "failed", "finished": true,
		"output": "Fixed <parser>.\nTests passed: \"parser\".",
		"report_dir": "/reports/child-1", "report_source": "handback",
		"failure": {"summary": "verification timed out"}, "truncated": true
	}`), &report); err != nil {
		t.Fatal(err)
	}
	events := []core.MailboxEvent{
		projectionMailboxEvent("github:repo#4623:interest:session", "github", false, 500,
			core.MailboxEventBodyNewGithubItem{Kind: core.GithubItemKindPullRequest, Number: 4623, Title: pullTitle}),
		projectionMailboxEvent("github:repo#4623:comment:1", "github", true, 502,
			core.MailboxEventBodyGithubComment{
				ItemKind: core.GithubItemKindPullRequest, Number: 4623, Title: pullTitle,
				Author: "alice", Body: "Please check the <macro> case.\nMore detail.",
			}),
		projectionMailboxEvent("github:repo#4624:interest:session", "github", false, 501,
			core.MailboxEventBodyNewGithubItem{
				Kind: core.GithubItemKindIssue, Number: 4624,
				Title: "Per-unit resolution summary: shared tables, driver and Go producer (Milestone 1)",
			}),
		projectionMailboxEvent("github:repo#4623:review:2", "github", true, 503,
			core.MailboxEventBodyGithubReview{
				ItemKind: core.GithubItemKindPullRequest, Number: 4623, Title: pullTitle,
				Author: "bob", Body: "Could you revise the error path?", ReviewState: &changesRequested,
			}),
		projectionMailboxEvent("github:repo#4623:review-comment:3", "github", true, 504,
			core.MailboxEventBodyGithubReviewComment{
				ItemKind: core.GithubItemKindPullRequest, Number: 4623, Title: pullTitle,
				Author: "carol", Body: "This assertion needs a case.",
			}),
		projectionMailboxEvent("github:repo#4623:merged", "github", true, 505,
			core.MailboxEventBodyGithubPullRequestLifecycle{
				Change: core.MailboxPullRequestChangeMerged, Number: 4623, Title: pullTitle,
				Actor: "dana", Recipient: core.LifecycleRecipientCreator,
			}),
		projectionMailboxEvent("github:repo#4623:closed", "github", true, 506,
			core.MailboxEventBodyGithubPullRequestLifecycle{
				Change: core.MailboxPullRequestChangeClosedWithoutMerging, Number: 4623, Title: pullTitle,
				Actor: "erin", Recipient: core.LifecycleRecipientCreator,
			}),
		projectionMailboxEvent("github:repo#4624:merged-unknown", "github", true, 506,
			core.MailboxEventBodyGithubPullRequestLifecycle{
				Change: core.MailboxPullRequestChangeMerged, Number: 4624, Title: "PR without a known merger",
				Recipient: core.LifecycleRecipientCreator,
			}),
		projectionMailboxEvent("github:repo#4623:reopened", "github", true, 507,
			core.MailboxEventBodyGithubPullRequestLifecycle{
				Change: core.MailboxPullRequestChangeReopened, Number: 4623, Title: pullTitle,
				Actor: "frank", Recipient: core.LifecycleRecipientCreator,
			}),
		projectionMailboxEvent("parent:message:2", "parent", true, 508,
			core.MailboxEventBodyParentMessage{Text: "Please verify the edge case."}),
		projectionMailboxEvent("session-message:peer", "session_message", true, 509,
			core.MailboxEventBodySessionMessage{
				From: core.Sender{Type: core.SenderSession, ID: "b6932a80-1234-5678-9abc-def012345678", Title: "Fix cache race"},
				Text: "The lock is fixed; please verify it.",
			}),
		projectionMailboxEvent("session-message:user", "session_message", true, 510,
			core.MailboxEventBodySessionMessage{From: core.Sender{Type: core.SenderUser}, Text: "Please check the final result."}),
		projectionMailboxEvent("api:plain-1", "api", true, 511,
			core.MailboxEventBodyPlainText{Text: "A plain event from the CLI."}),
		projectionMailboxEvent("subagent-finished:child-1", "subagent", false, 512,
			core.MailboxEventBodySubagentFinished{Report: &report}),
		projectionMailboxEvent("github:repo#4623:merged:interested", "github", false, 513,
			core.MailboxEventBodyGithubPullRequestLifecycle{
				Change: core.MailboxPullRequestChangeMerged, Number: 4623, Title: pullTitle,
				Actor: "dana", Recipient: core.LifecycleRecipientInterested,
			}),
	}
	for index, event := range events {
		projectionApplyObservation(t, &session, projectionQueued(fmt.Sprintf("mixed-event-%d", index),
			core.RelayCommandDeliverMailboxEvent{Event: event}, int64(event.CreatedAtMs)))
	}
	projectionApplyObservation(t, &session, projectionQueued("mailbox-wake-mixed-events", core.RelayCommandMailboxWake{Events: events}, 600))

	// A wake starts an autonomous turn, with no invented local user prompt.
	projectionApplyObservation(t, &session, projectionStarted("mailbox-wake-mixed-events", 700))
	projectionApplyObservation(t, &session, projectionUntaggedAgentChunk("Working on the delivered "))
	// Hook acknowledgments can carry a batch, and a replay must retain each
	// original position rather than append another copy.
	hookMessages := []core.MailboxEvent{
		projectionMailboxEvent("hook:one", "session_message", false, 710,
			core.MailboxEventBodySessionMessage{
				From: core.Sender{Type: core.SenderSession, ID: "review-session", Title: "Review agent"},
				Text: "The first review item.\n支持 Unicode and **markdown**.",
			}),
		projectionMailboxEvent("hook:two", "session_message", false, 711,
			core.MailboxEventBodySessionMessage{
				From: core.Sender{Type: core.SenderSession, ID: "untitled-session"},
				Text: "The second item arrives in the same acknowledgment.",
			}),
		projectionMailboxEvent("github:repo#4623:review-comment:9", "github", false, 712,
			core.MailboxEventBodyGithubReviewComment{
				ItemKind: core.GithubItemKindPullRequest, Number: 4623, Title: pullTitle,
				Author: "gina", Body: "A late review note arrives mid-turn.",
			}),
	}
	delivered := projectionHookDelivery(hookMessages, "PostToolUse", "batch-lease")
	projectionApplyObservation(t, &session, delivered)
	projectionApplyObservation(t, &session, delivered)
	// A delivery mid-stream does not split the agent's message: the rest of
	// it joins the same row, and the delivered rows follow the message.
	projectionApplyObservation(t, &session, projectionUntaggedAgentChunk("messages."))

	question, err := core.ElicitationRequestFromACPParams("away-question", json.RawMessage(`{
		"mode":"form", "sessionId":"session", "message":"Claude Code requests permission:\ntouch afk-created.txt",
		"requestedSchema":{"type":"object","properties":{"answer":{"type":"string"}}}
	}`))
	if err != nil {
		t.Fatal(err)
	}
	projectionApplyObservation(t, &session, core.RelayObservationElicitationRequested{Request: question})
	projectionApplyObservation(t, &session, core.RelayObservationElicitationResolved{
		ElicitationID: question.ID,
		Action:        core.OperatorAwayAction,
	})
	notices := []core.MailboxEvent{
		projectionMailboxEvent("operator-away", "operator_away", true, 1000,
			core.MailboxEventBodyOperatorAway{Request: "Claude Code requests permission:\ntouch afk-created.txt"}),
		projectionMailboxEvent("operator-back", "operator_away", true, 1001,
			core.MailboxEventBodyOperatorBack{Requests: []string{"Claude Code requests permission:\ntouch afk-created.txt"}}),
	}
	projectionApplyObservation(t, &session, projectionHookDelivery(notices, "PostToolUse", "operator-notices"))

	core.AssertGolden(t, "testdata", "mailbox-delivery-transcript", projectionRenderedTranscript(&session))
}

// Session 3c3f7e29: a week of GitHub events accumulated in one row at the
// first event's position, so each wake read "Agent continued on its own" with
// no visible cause. A replayed delivery must also find its row when the row
// is older than the live window, or the projector adds a second copy.
func TestMailboxDeliveriesReferenceTheirExternalEventsRow(t *testing.T) {
	commented := "commented"
	github := core.MailboxEvent{
		Key:         "github:repo#7:review:1",
		Source:      "github",
		Wake:        true,
		CreatedAtMs: 1,
		Body: core.MailboxEventBodyGithubReview{
			ItemKind:    core.GithubItemKindPullRequest,
			Number:      7,
			Title:       "Delivery rows",
			Author:      "coderabbitai[bot]",
			ReviewState: &commented,
		},
	}
	message := core.MailboxEvent{
		Key:         "parent:message:1",
		Source:      "parent",
		Wake:        true,
		CreatedAtMs: 2,
		Body:        core.MailboxEventBodyParentMessage{Text: "Check the review."},
	}
	const rowID = "system:mailbox:delivered:github:repo#7:review:1"
	session := core.MaterializedSessionEmpty("references")
	for _, check := range []struct {
		observation core.RelayObservation
		expected    bool
	}{
		{projectionQueued("mailbox-wake-1", core.RelayCommandMailboxWake{Events: []core.MailboxEvent{message, github}}, 3), true},
		{projectionHookDelivery([]core.MailboxEvent{github}, "PostToolBatch", "lease"), true},
		{projectionHookDelivery([]core.MailboxEvent{message}, "PostToolBatch", "lease"), false},
		// A queued event has not reached the agent and makes no row.
		{projectionQueued("queued", core.RelayCommandDeliverMailboxEvent{Event: github}, 4), false},
	} {
		references, err := HistoricalReferencesOf([]core.RelayEvent{projectionEvent(t, &session, check.observation)})
		if err != nil {
			t.Fatal(err)
		}
		if got := slices.Contains(references.IDs, rowID); got != check.expected {
			t.Fatalf("%#v: references row = %v, want %v (%v)", check.observation, got, check.expected, references.IDs)
		}
		if slices.Contains(references.IDs, "system:mailbox:external-events") {
			t.Fatalf("%#v: references the legacy accumulated row", check.observation)
		}
	}

	queuedOnly := core.MaterializedSessionEmpty("queued-only")
	projectionApplyObservation(t, &queuedOnly, projectionQueued("queued", core.RelayCommandDeliverMailboxEvent{Event: github}, 4))
	if len(queuedOnly.Transcript) != 0 {
		t.Fatalf("a queued event made a row: %#v", queuedOnly.Transcript)
	}
}

// Hard-won: 60145fdb: leaving Claude Plan mode selected default Manual permissions instead of the saved policy.
func TestExecutionModeRestorationReportsDurableSuccessAndFailureToClients(t *testing.T) {
	session := core.MaterializedSessionEmpty("restore-mode")
	refused := "auto mode refused"
	kind := core.RelayCommandKindRestoreExecutionMode
	for _, check := range []struct {
		observation core.RelayObservation
		expected    *string
	}{
		{core.RelayObservationCommandCompleted{Command: &kind, CommandID: "restore-mode", Outcome: core.RelayCommandOutcomeConfigured{}}, nil},
		{core.RelayObservationCommandRejected{CommandID: "restore-mode", Command: kind, Message: refused}, &refused},
	} {
		event := projectionEvent(t, &session, check.observation)
		projected, err := ProjectRelayEvent(&session, &event)
		if err != nil {
			t.Fatal(err)
		}
		want := []core.MaterializedConfigResult{{ConfigID: "restore-mode", Value: check.expected}}
		if !reflect.DeepEqual(projected.Mutation.ConfigResults, want) {
			t.Fatalf("config results = %#v, want %#v", projected.Mutation.ConfigResults, want)
		}
	}
}

// Hard-won: 61a1cfaf: session loading discarded Codex goal and command-catalogue state across config replacement.
func TestConfigurationReplacementPreservesGoalsAndRemovesObsoleteAdapterSettings(t *testing.T) {
	session := core.MaterializedSessionEmpty("goal-config")
	projectionApplyObservation(t, &session, projectionUpdateJSON(t, `{
		"sessionUpdate": "session_info_update", "_meta": {
			"mjGoalCapability": {"version": 1, "controlMethod": "_session/goal", "actions": ["pause", "resume", "clear"]},
			"goal": {"objective": "finish", "status": "paused", "createdAt": 1, "tokensUsed": 42, "tokenBudget": 1000},
			"execution": {"version": 1, "revision": 2, "status": "idle"},
			"mjGoalResumeAnswered": "answered"
		}
	}`))
	if session.Configuration.Goal == nil {
		t.Fatal("the goal was not projected")
	}
	goal := *session.Configuration.Goal
	pending := "pending"
	goal.PendingResume = &pending
	goal.Decision = &core.GoalDecision{Goal: *goal.Snapshot, Resume: true}
	installed := goal
	session.Configuration.Goal = &installed
	for _, viaNotification := range []bool{false, true} {
		session.Configuration.Values["obsolete"] = true
		const options = `[{
			"id": "model", "name": "Model", "type": "select", "currentValue": "astra",
			"options": [{"value": "astra", "name": "Astra"}]
		}]`
		var observation core.RelayObservation
		if viaNotification {
			observation = projectionUpdateJSON(t, `{"sessionUpdate": "config_option_update", "configOptions": `+options+`}`)
		} else {
			var configOptions []schema.SessionConfigOption
			if err := json.Unmarshal([]byte(options), &configOptions); err != nil {
				t.Fatal(err)
			}
			observation = core.RelayObservationSessionConfigured{ConfigOptions: configOptions}
		}
		projectionApplyObservation(t, &session, observation)
		projectionAssertJSONEqual(t, session.Configuration.Goal, &goal, "goal")
		if !reflect.DeepEqual(session.Configuration.Values, map[string]any{"model": "astra"}) {
			t.Fatalf("values = %#v", session.Configuration.Values)
		}

		canonical, err := CanonicalSessionFromMaterialized(&session)
		if err != nil {
			t.Fatal(err)
		}
		archivedText := []byte(projectionJSONText(t, canonical))
		archived := projectionParse(t, archivedText)
		archivedGoal := projectionMember(projectionMember(projectionMember(archived, "session"), "configuration"), "mj_goal_state")
		if !jsonvalue.Equal(archivedGoal, projectionParse(t, []byte(projectionJSONText(t, goal)))) {
			t.Fatalf("archived goal = %#v", archivedGoal)
		}
		var decoded core.CanonicalSessionSnapshot
		if err := json.Unmarshal(archivedText, &decoded); err != nil {
			t.Fatal(err)
		}
		restored, err := MaterializedSessionFromCanonical("goal-config", &decoded)
		if err != nil {
			t.Fatal(err)
		}
		projectionAssertJSONEqual(t, restored.Configuration, session.Configuration, "restored configuration")
	}
	cleared := projectionClone(&session)
	projectionApplyObservation(t, &cleared, core.RelayObservationCommandCompleted{
		CommandID: "clear",
		Outcome:   core.RelayCommandOutcomeContextCleared{NativeSessionID: "new"},
	})
	projectionAssertJSONEqual(t, cleared.Configuration.Goal, &core.GoalState{Capability: goal.Capability, Known: true}, "cleared goal")
	projectionAssertJSONEqual(t, cleared.Configuration.Values, session.Configuration.Values, "cleared values")
	projectionApplyObservation(t, &session, core.RelayObservationSessionRestarted{})
	goal.Restart()
	projectionAssertJSONEqual(t, session.Configuration.Goal, &goal, "restarted goal")
	if session.Configuration.Values["model"] != "astra" {
		t.Fatalf("model = %#v", session.Configuration.Values["model"])
	}
}

func TestResumeOpenUpdatesOperationalStateWithoutAddingTranscriptNoise(t *testing.T) {
	session := core.MaterializedSessionEmpty("session")
	resumed := projectionEvent(t, &session, core.RelayObservationSessionOpened{NativeSessionID: "native", Resumed: true})
	projected, err := ProjectRelayEvent(&session, &resumed)
	if err != nil {
		t.Fatal(err)
	}
	if len(projected.Mutation.Transcript) != 0 {
		t.Fatalf("transcript = %#v", projected.Mutation.Transcript)
	}
	// Forms the new bridge issued before the open stay live (2a0aae9d8).
	if projected.Mutation.PendingElicitations != nil {
		t.Fatal("a resumed open cleared pending forms")
	}

	started := projectionEvent(t, &session, core.RelayObservationSessionOpened{NativeSessionID: "native"})
	projected, err = ProjectRelayEvent(&session, &started)
	if err != nil {
		t.Fatal(err)
	}
	if len(projected.Mutation.Transcript) != 1 {
		t.Fatalf("transcript = %#v", projected.Mutation.Transcript)
	}
}

// projectionStartPromptAndQueueASteer starts prompt-1, queues prompt-2
// behind it, and admits a steer of prompt-2 into the running turn. It
// returns the two acceptance ordinals.
func projectionStartPromptAndQueueASteer(t testing.TB, session *core.MaterializedSession) (uint64, uint64) {
	t.Helper()
	queue := func(id string) uint64 {
		projectionApplyObservation(t, session, projectionQueued(id, projectionPrompt(id), 10))
		return session.AppliedEventOrdinal
	}
	first := queue("prompt-1")
	projectionApplyObservation(t, session, projectionStarted("prompt-1", 20))
	second := queue("prompt-2")
	projectionApplyObservation(t, session, projectionQueued("steer-1",
		core.RelayCommandSteer{ActivePromptID: "prompt-1", QueuedPromptID: "prompt-2"}, 30))
	return first, second
}

func projectionSteerPrompt2(t testing.TB, session *core.MaterializedSession) {
	t.Helper()
	projectionApplyObservation(t, session, core.RelayObservationCommandCompleted{
		CommandID: "steer-1",
		Outcome:   core.RelayCommandOutcomeSteered{QueuedCommandID: "prompt-2"},
	})
}

func projectionSettled(start uint64, stopReason string) core.RelayObservationHarnessTurnSettled {
	return core.RelayObservationHarnessTurnSettled{
		Autonomous: &core.SettledHarnessTurn{StartOrdinal: start, StopReason: stopReason},
	}
}

func TestASteeredPromptFinishesWithTheTurnItJoined(t *testing.T) {
	session := core.MaterializedSessionEmpty("session")
	first, second := projectionStartPromptAndQueueASteer(t, &session)
	projectionSteerPrompt2(t, &session)
	if session.ActiveTurn == nil {
		t.Fatal("the running turn is missing")
	}
	turn := *session.ActiveTurn
	if turn.CommandID != "prompt-2" || turn.SteeredInto == nil || *turn.SteeredInto != "prompt-1" {
		t.Fatalf("turn = %#v", turn)
	}

	// Hard-won: #1450 review: a queued prompt rejected under a steered turn marked the running prompt answered
	projectionApplyObservation(t, &session, projectionQueued("prompt-3", projectionPrompt("third"), 31))
	third := session.AppliedEventOrdinal
	projectionApplyObservation(t, &session, core.RelayObservationCommandRejected{
		CommandID: "prompt-3",
		Command:   core.RelayCommandKindPrompt,
		Message:   "refused",
	})
	rejected := session.LastTurnOutcome
	if rejected == nil {
		t.Fatal("the rejection has no outcome")
	}
	if !rejected.Answers(third) || rejected.Answers(first) || rejected.Answers(second) {
		t.Fatalf("rejection answers: third %v first %v second %v", rejected.Answers(third), rejected.Answers(first), rejected.Answers(second))
	}

	projectionApplyObservation(t, &session, projectionPromptCompleted("prompt-1", "EndTurn"))
	if session.ActiveTurn != nil {
		t.Fatal("the turn kept running")
	}
	outcome := session.LastTurnOutcome
	if outcome == nil || outcome.CommandID != "prompt-1" {
		t.Fatalf("outcome = %#v", outcome)
	}
	// `mj wait --turn` finishes once an outcome's acceptance ordinal reaches
	// its target, so a waiter for either prompt now finishes.
	if outcome.AcceptedOrdinal == nil || *outcome.AcceptedOrdinal != second || second <= first {
		t.Fatalf("accepted ordinal = %v, second %d, first %d", outcome.AcceptedOrdinal, second, first)
	}
	if outcome.TurnStartPosition == nil || *outcome.TurnStartPosition != turn.TurnStartPosition {
		t.Fatalf("turn start = %v", outcome.TurnStartPosition)
	}
	if !outcome.Answers(first) || !outcome.Answers(second) {
		t.Fatal("the outcome does not answer both prompts")
	}

	projectionApplyObservation(t, &session, core.RelayObservationHarnessTurnStarted{StartedAtMs: 35})
	firstHarness := session.AppliedEventOrdinal
	projectionApplyObservation(t, &session, projectionSettled(firstHarness, "end_turn"))
	if !session.LastTurnOutcome.Answers(second) {
		t.Fatal("a harness turn forgot the answered prompt")
	}

	// Hard-won: #1450 review: a prompt removed from the queue counted as answered by a later harness turn
	projectionApplyObservation(t, &session, core.RelayObservationHarnessTurnStarted{StartedAtMs: 40})
	start := session.AppliedEventOrdinal
	// Hard-won: #1450 review: a queued configuration change held back the answer for a removed prompt
	projectionApplyObservation(t, &session, projectionQueued("set-config", core.RelayCommandSetConfig{Key: "model", Value: "gpt-9"}, 40))
	projectionApplyObservation(t, &session, projectionQueued("removed", projectionPrompt("removed"), 41))
	removed := session.AppliedEventOrdinal
	removeKind := core.RelayCommandKindRemoveQueuedPrompt
	projectionApplyObservation(t, &session, core.RelayObservationCommandCompleted{
		Command:   &removeKind,
		CommandID: "remove",
		Outcome:   core.RelayCommandOutcomeQueueChanged{RemovedCommandIds: []string{"removed"}},
	})
	if session.LastTurnOutcome.Answers(removed) {
		t.Fatal("the queue change answered the removed prompt")
	}
	projectionApplyObservation(t, &session, projectionSettled(start, "end_turn"))
	outcome = session.LastTurnOutcome
	if !outcome.Answers(first) || !outcome.Answers(second) || !outcome.Answers(removed) {
		t.Fatalf("outcome %#v does not answer every settled prompt", outcome)
	}
}

func TestAPostToolBatchSteerHasTheSameTurnProjectionAsACPSteering(t *testing.T) {
	session := core.MaterializedSessionEmpty("session")
	projectionStartPromptAndQueueASteer(t, &session)
	hookEvent, leaseID := "PostToolBatch", "hook-lease"
	delivery := projectionEvent(t, &session, core.RelayObservationMailboxEventsDelivered{
		EventKeys: []string{"parent-key"},
		Path:      core.MailboxDeliveryPathToolHook,
		HookEvent: &hookEvent,
		Events: []core.MailboxEvent{{
			Key:         "parent-key",
			Source:      "parent",
			Wake:        true,
			CreatedAtMs: 1,
			Body:        core.MailboxEventBodyParentMessage{Text: "message"},
		}},
		LeaseID: &leaseID,
		Steering: &core.MailboxHookSteering{
			CommandID:      "steer-1",
			ActivePromptID: "prompt-1",
			QueuedPromptID: "prompt-2",
		},
	})
	projected, err := ProjectRelayEvent(&session, &delivery)
	if err != nil {
		t.Fatal(err)
	}
	if want := []core.MaterializedMailboxDeliveryEvent{
		core.MaterializedMailboxDeliveryEventAccepted{
			EventKey:        "parent-key",
			SenderSessionID: nil,
			FromParent:      true,
			Ordinal:         delivery.Ordinal,
		},
		core.MaterializedMailboxDeliveryEventExplicitlyAcknowledged{
			EventKeys: []string{"parent-key"},
			Path:      core.ProjectedMailboxPathSteering,
			Ordinal:   delivery.Ordinal,
		},
	}; !reflect.DeepEqual(projected.Mutation.MailboxDeliveries, want) {
		t.Fatalf("mailbox deliveries = %#v", projected.Mutation.MailboxDeliveries)
	}
	events := projected.Mutation.APIEvents
	if len(events) < 2 {
		t.Fatalf("api events = %#v", events)
	}
	started, ok := events[0].(core.ApiEventDataTurnStarted)
	if !ok || started.Turn.CommandID != "prompt-2" || started.Turn.SteeredInto == nil || *started.Turn.SteeredInto != "prompt-1" {
		t.Fatalf("first api event = %#v", events[0])
	}
	ended, ok := events[1].(core.ApiEventDataCommandEnded)
	if !ok || ended.Result.CommandID != "steer-1" || ended.Result.Outcome != core.CommandResultKindSucceeded {
		t.Fatalf("second api event = %#v", events[1])
	}
	projectionApply(t, &session, delivery)
	if len(session.QueuedPrompts) != 0 {
		t.Fatalf("queue = %#v", session.QueuedPrompts)
	}
	if session.ActiveTurn == nil || session.ActiveTurn.CommandID != "prompt-2" ||
		session.ActiveTurn.SteeredInto == nil || *session.ActiveTurn.SteeredInto != "prompt-1" {
		t.Fatalf("active turn = %#v", session.ActiveTurn)
	}
	found := false
	for _, item := range session.Transcript {
		if body, ok := item.Body.(core.TranscriptBodyUser); ok && item.StableID == "user:prompt-2" &&
			core.MaterializedContentText(body.Content) == "prompt-2" {
			found = true
		}
	}
	if !found {
		t.Fatalf("the steered prompt has no user row: %#v", session.Transcript)
	}
}

func TestAnInterruptedSteeredTurnClearsTheRunningTurn(t *testing.T) {
	session := core.MaterializedSessionEmpty("session")
	_, second := projectionStartPromptAndQueueASteer(t, &session)
	projectionSteerPrompt2(t, &session)

	projectionApplyObservation(t, &session, core.RelayObservationCommandInterrupted{
		CommandID: "prompt-1",
		Command:   core.RelayCommandKindPrompt,
		Message:   "stopped",
	})
	if session.ActiveTurn != nil {
		t.Fatal("the steered turn kept running")
	}
	outcome := session.LastTurnOutcome
	if outcome == nil || outcome.AcceptedOrdinal == nil || *outcome.AcceptedOrdinal != second {
		t.Fatalf("outcome = %#v", outcome)
	}
	if !reflect.DeepEqual(outcome.Outcome, core.TurnOutcomeKindInterrupted{Message: "stopped"}) {
		t.Fatalf("outcome kind = %#v", outcome.Outcome)
	}
}

func TestAReturnedSteerLeavesThePromptQueuedAndTheTurnRunning(t *testing.T) {
	session := core.MaterializedSessionEmpty("session")
	projectionStartPromptAndQueueASteer(t, &session)
	projectionApplyObservation(t, &session, core.RelayObservationCommandCompleted{
		CommandID: "steer-1",
		Outcome:   core.RelayCommandOutcomeSteeringReturned{QueuedCommandID: "prompt-2"},
	})
	if session.ActiveTurn == nil || session.ActiveTurn.CommandID != "prompt-1" {
		t.Fatalf("active turn = %#v", session.ActiveTurn)
	}
	if len(session.QueuedPrompts) != 1 || session.QueuedPrompts[0].CommandID != "prompt-2" {
		t.Fatalf("queue = %#v", session.QueuedPrompts)
	}
}

func TestARejectedQueuedPromptRecordsItsAcceptanceOrdinalWithoutATurnStart(t *testing.T) {
	session := core.MaterializedSessionEmpty("session")
	projectionApplyObservation(t, &session, projectionQueued("running", projectionPrompt("run"), 1))
	running := session.AppliedEventOrdinal
	projectionApplyObservation(t, &session, projectionStarted("running", 2))

	projectionApplyObservation(t, &session, projectionQueued("prompt-1", projectionPrompt("go"), 10))
	accepted := session.AppliedEventOrdinal

	projectionApplyObservation(t, &session, core.RelayObservationCommandRejected{
		CommandID: "prompt-1",
		Command:   core.RelayCommandKindPrompt,
		Message:   "transport failed",
	})

	if session.ActiveTurn == nil {
		t.Fatal("the running turn ended")
	}
	if len(session.QueuedPrompts) != 0 {
		t.Fatalf("queue = %#v", session.QueuedPrompts)
	}
	outcome := session.LastTurnOutcome
	if outcome == nil {
		t.Fatal("no outcome")
	}
	if !outcome.Answers(accepted) || outcome.Answers(running) {
		t.Fatal("the rejection answers the wrong prompts")
	}
	if outcome.AcceptedOrdinal == nil || *outcome.AcceptedOrdinal != accepted {
		t.Fatalf("accepted ordinal = %v", outcome.AcceptedOrdinal)
	}
	if outcome.TurnStartPosition != nil {
		t.Fatal("a prompt that never started has no turn in the transcript")
	}
	if !reflect.DeepEqual(outcome.Outcome, core.TurnOutcomeKindRejected{Message: "transport failed"}) {
		t.Fatalf("outcome kind = %#v", outcome.Outcome)
	}

	projectionApplyObservation(t, &session, projectionAgentChunk("partial output", "answer"))
	if !projectionIsRunning(&session) {
		t.Fatalf("execution = %#v", session.Execution)
	}
	if !projectionStreamingAgent(&session) {
		t.Fatal("no open agent stream")
	}
	// A store projected before revision 28 has a user row but no active turn.
	session.ActiveTurn = nil
	if projectionFindItem(&session, "user:running") == nil {
		t.Fatal("no user row for the running prompt")
	}

	// Hard-won: 566f76395: rejecting a prompt started before upgrade left execution running.
	projectionApplyObservation(t, &session, core.RelayObservationCommandRejected{
		CommandID: "running",
		Command:   core.RelayCommandKindPrompt,
		Message:   "transport failed",
	})
	if !projectionIsIdle(&session) {
		t.Fatalf("execution = %#v", session.Execution)
	}
	if projectionStreamingAgent(&session) {
		t.Fatal("an agent stream stayed open")
	}
}

func TestQueuedPromptsKeepTheirOwnAcceptanceOrdinalsThroughTheirTurns(t *testing.T) {
	session := core.MaterializedSessionEmpty("session")
	var accepted []uint64
	for _, commandID := range []string{"prompt-a", "prompt-b"} {
		projectionApplyObservation(t, &session, projectionQueued(commandID, projectionPrompt("go"), 10))
		accepted = append(accepted, session.AppliedEventOrdinal)
	}
	// The second prompt is accepted before the first one starts, which is
	// exactly the ordering that makes "newest turn" the wrong answer.
	if accepted[1] <= accepted[0] {
		t.Fatalf("accepted = %v", accepted)
	}

	for index, commandID := range []string{"prompt-a", "prompt-b"} {
		projectionApplyObservation(t, &session, projectionStarted(commandID, 20))
		projectionApplyObservation(t, &session, projectionPromptCompleted(commandID, "EndTurn"))
		outcome := session.LastTurnOutcome
		if outcome == nil || outcome.AcceptedOrdinal == nil || *outcome.AcceptedOrdinal != accepted[index] {
			t.Fatalf("%s must report the ordinal its own submission returned: %#v", commandID, outcome)
		}
	}
}

// Hard-won: 1389c545: autonomous Claude turns were treated as idle, allowing mid-turn checkpoints and losing recovery work.
func TestAHarnessTurnRunsTheSessionAndMarksWhereItBegan(t *testing.T) {
	session := core.MaterializedSessionEmpty("session")

	projectionApplyObservation(t, &session, core.RelayObservationHarnessTurnStarted{StartedAtMs: 4_200})

	if !reflect.DeepEqual(session.Execution, core.MaterializedExecutionStateRunning{StartedAtMs: 4_200}) {
		t.Fatalf("execution = %#v", session.Execution)
	}
	marker := session.Transcript[len(session.Transcript)-1]
	if marker.StableID != core.HarnessTurnItemPrefix+"1" {
		t.Fatalf("marker = %q", marker.StableID)
	}
	if !marker.IsTurnStart() {
		t.Fatal("the marker does not start a turn")
	}
	if text, ok := projectionSystemText(marker); !ok || text != core.HarnessTurnText {
		t.Fatalf("marker body = %#v", marker.Body)
	}

	projectionApplyObservation(t, &session, projectionAgentChunk("picking this back up", "answer-1"))
	if !projectionStreamingAgent(&session) {
		t.Fatal("output inside the turn streams into a fresh item")
	}

	origin := "task-notification"
	settled := projectionEvent(t, &session, core.RelayObservationHarnessTurnSettled{
		Autonomous: &core.SettledHarnessTurn{StartOrdinal: 1, StopReason: "end_turn"},
		Origin:     &origin,
	})
	projected, err := ProjectRelayEvent(&session, &settled)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(projected.Mutation.APIEvents, func(event core.ApiEventData) bool {
		_, ended := event.(core.ApiEventDataTurnEnded)
		return ended
	}) {
		t.Fatalf("api events = %#v", projected.Mutation.APIEvents)
	}
	if err := ApplyCommittedProjectionEvent(&session, &settled, projected.Mutation); err != nil {
		t.Fatal(err)
	}

	outcome := session.LastTurnOutcome
	if outcome.CommandID != "harness-turn-1" {
		t.Fatalf("command id = %q", outcome.CommandID)
	}
	if outcome.TurnStartPosition == nil || *outcome.TurnStartPosition != 1 {
		t.Fatalf("turn start = %v", outcome.TurnStartPosition)
	}
	if !reflect.DeepEqual(outcome.Outcome, core.TurnOutcomeKindCompleted{StopReason: "end_turn"}) {
		t.Fatalf("outcome kind = %#v", outcome.Outcome)
	}
	if !projectionIsIdle(&session) {
		t.Fatalf("execution = %#v", session.Execution)
	}
	if projectionStreamingAgent(&session) {
		t.Fatal("settling closes the streams a canonical export refuses to hold open")
	}
	if ordinal, ok := core.LatestCompletedTurnOrdinal(&session); !ok || ordinal != 1 {
		t.Fatalf("the finished turn is covered from the marker that began it: %d, %v", ordinal, ok)
	}
	window := core.ProjectionWindowOf(&session)
	if window.LatestTurnStartPosition == nil || *window.LatestTurnStartPosition != 1 {
		t.Fatalf("latest turn start = %v", window.LatestTurnStartPosition)
	}
}

// Hard-won: #1450 review: a Codex tail reused an older autonomous marker.
func TestNativeTailPreservesPromptOutcomeAndAutonomousErrorIsRetained(t *testing.T) {
	session := core.MaterializedSessionEmpty("session")
	projectionApplyObservation(t, &session, core.RelayObservationHarnessTurnStarted{StartedAtMs: 1})
	projectionApplyObservation(t, &session, projectionSettled(1, "error"))
	if !reflect.DeepEqual(session.LastTurnOutcome.Outcome, core.TurnOutcomeKindCompleted{StopReason: "error"}) {
		t.Fatalf("outcome = %#v", session.LastTurnOutcome.Outcome)
	}
	prompt := *session.LastTurnOutcome
	prompt.CommandID = "prompt"
	prompt.AcceptedOrdinal = uint64Pointer(3)
	session.LastTurnOutcome = &prompt
	completed := projectionJSONText(t, session.LastTurnOutcome)
	origin := "codex"
	projectionApplyObservation(t, &session, core.RelayObservationHarnessTurnSettled{Origin: &origin})
	if got := projectionJSONText(t, session.LastTurnOutcome); got != completed {
		t.Fatalf("outcome changed:\n got: %s\nwant: %s", got, completed)
	}
}

func TestAHarnessTurnWithoutOutputKeepsItsDividerAndStopsItsClock(t *testing.T) {
	session := core.MaterializedSessionEmpty("session")
	projectionApplyObservation(t, &session, core.RelayObservationHarnessTurnStarted{StartedAtMs: 4200})
	if !reflect.DeepEqual(session.Execution, core.MaterializedExecutionStateRunning{StartedAtMs: 4200}) {
		t.Fatalf("execution = %#v", session.Execution)
	}
	origin := "autonomous_task_ended"
	projectionApplyObservation(t, &session, core.RelayObservationHarnessTurnSettled{Origin: &origin})
	if !projectionIsIdle(&session) {
		t.Fatalf("execution = %#v", session.Execution)
	}
	if len(session.Transcript) != 1 {
		t.Fatalf("transcript = %#v", session.Transcript)
	}
	marker := session.Transcript[0]
	if marker.StableID != "harness-turn:1" {
		t.Fatalf("marker = %q", marker.StableID)
	}
	if text, ok := projectionSystemText(marker); !ok || text != core.HarnessTurnText {
		t.Fatalf("marker body = %#v", marker.Body)
	}
	if ordinal, ok := core.LatestCompletedTurnOrdinal(&session); !ok || ordinal != 1 {
		t.Fatalf("latest completed turn = %d, %v", ordinal, ok)
	}
}

// Hard-won: db2e99a5: a native turn settling beneath an accepted prompt incorrectly made the session idle.
func TestATurnThatSettlesUnderAnInFlightPromptKeepsTheSessionRunning(t *testing.T) {
	session := core.MaterializedSessionEmpty("session")
	projectionAnnouncePendingTool(t, &session, "pre-marker")
	projectionApplyObservation(t, &session, core.RelayObservationHarnessTurnStarted{StartedAtMs: 4_200})
	projectionAnnouncePendingTool(t, &session, "autonomous-tool")
	// A prompt typed mid-turn dispatches at once, so it is still running
	// when the harness reaches the boundary of the turn it started.
	projectionApplyObservation(t, &session, projectionQueued("prompt-1", projectionPrompt("go"), 10))
	projectionApplyObservation(t, &session, projectionStarted("prompt-1", 20))
	projectionAnnouncePendingTool(t, &session, "prompt-tool")
	projectionApplyObservation(t, &session, projectionAgentChunk("still writing", "answer-1"))

	origin := "task-notification"
	projectionApplyObservation(t, &session, core.RelayObservationHarnessTurnSettled{Origin: &origin, PromptInFlight: true})

	if got := projectionToolStatus(t, &session, "pre-marker"); got != acp.ToolCallStatusFailed {
		t.Fatalf("pre-marker = %v", got)
	}
	if got := projectionToolStatus(t, &session, "autonomous-tool"); got != acp.ToolCallStatusFailed {
		t.Fatalf("autonomous-tool = %v", got)
	}
	if got := projectionToolStatus(t, &session, "prompt-tool"); got != acp.ToolCallStatusPending {
		t.Fatalf("prompt-tool = %v", got)
	}
	if !projectionIsRunning(&session) {
		t.Fatal("the prompt is still running, so the session is not idle")
	}
	if !projectionStreamingAgent(&session) {
		t.Fatal("the prompt's own answer keeps streaming into its item")
	}

	projectionApplyObservation(t, &session, projectionPromptCompleted("prompt-1", "end_turn"))

	if !projectionIsIdle(&session) {
		t.Fatalf("execution = %#v", session.Execution)
	}
	if got := projectionToolStatus(t, &session, "prompt-tool"); got != acp.ToolCallStatusFailed {
		t.Fatalf("prompt-tool = %v", got)
	}
	if projectionStreamingAgent(&session) {
		t.Fatal("an agent stream stayed open")
	}
}

func TestFinishingAnACPPromptPreservesALaterNativeGoalStream(t *testing.T) {
	session := core.MaterializedSessionEmpty("session")
	projectionApplyObservation(t, &session, core.RelayObservationHarnessTurnStarted{StartedAtMs: 4200})
	projectionApplyObservation(t, &session, projectionUpdateJSON(t,
		`{"sessionUpdate":"session_info_update","_meta":{"goal":{"objective":"finish","status":"active"},"execution":{"version":1,"status":"running","turnId":"later"}}}`))
	projectionApplyObservation(t, &session, projectionAgentChunk("autonomous work", "later-answer"))
	projectionApplyObservation(t, &session, projectionPromptCompleted("initial-prompt", "end_turn"))
	if !projectionIsRunning(&session) {
		t.Fatalf("execution = %#v", session.Execution)
	}
	if !projectionStreamingAgent(&session) {
		t.Fatal("the native goal stream was closed")
	}
	origin := "codex"
	projectionApplyObservation(t, &session, core.RelayObservationHarnessTurnSettled{Origin: &origin})
	if !projectionIsIdle(&session) {
		t.Fatalf("execution = %#v", session.Execution)
	}
}

// Hard-won: #1450 follow-up: a cancel during a Codex native tail ended an older harness turn
func TestCancellingACodexNativeTailPreservesThePromptOutcome(t *testing.T) {
	session := core.MaterializedSessionEmpty("session")
	projectionApplyObservation(t, &session, core.RelayObservationHarnessTurnStarted{StartedAtMs: 1})
	projectionApplyObservation(t, &session, projectionSettled(1, "end_turn"))
	projectionApplyObservation(t, &session, projectionQueued("prompt", projectionPrompt("go"), 2))
	projectionApplyObservation(t, &session, projectionStarted("prompt", 3))
	projectionApplyObservation(t, &session, core.RelayObservationHarnessTurnStarted{StartedAtMs: 4})
	projectionApplyObservation(t, &session, projectionPromptCompleted("prompt", "end_turn"))
	outcome := projectionJSONText(t, session.LastTurnOutcome)
	cancelKind := core.RelayCommandKindCancelTurn
	projectionApplyObservation(t, &session, core.RelayObservationCommandCompleted{
		Command:   &cancelKind,
		CommandID: "cancel",
		Outcome:   core.RelayCommandOutcomeCancelled{},
	})
	origin := "codex"
	projectionApplyObservation(t, &session, core.RelayObservationHarnessTurnSettled{Origin: &origin})
	if got := projectionJSONText(t, session.LastTurnOutcome); got != outcome {
		t.Fatalf("outcome changed:\n got: %s\nwant: %s", got, outcome)
	}
	for _, item := range session.Transcript {
		if strings.HasPrefix(item.StableID, core.TurnInterruptedItemPrefix) {
			t.Fatalf("an interrupted row was added: %#v", item)
		}
	}
}

// Hard-won: 1389c545: worker restart left an open autonomous turn that canonical checkpoint export rejected.
func TestARestartDuringAHarnessTurnLeavesAnIdleSessionWithNoOpenStreams(t *testing.T) {
	session := core.MaterializedSessionEmpty("session")
	projectionApplyObservation(t, &session, core.RelayObservationHarnessTurnStarted{StartedAtMs: 4_200})
	projectionApplyObservation(t, &session, projectionAgentChunk("half a sentence", "answer-1"))

	projectionApplyObservation(t, &session, core.RelayObservationSessionRestarted{})

	if got := session.UnreadInterruptionsAfter(0); got != 1 {
		t.Fatalf("unread interruptions = %d", got)
	}
	if got := session.UnreadInterruptionsAfter(session.AppliedEventOrdinal); got != 0 {
		t.Fatalf("unread interruptions after the frontier = %d", got)
	}

	if !projectionIsIdle(&session) {
		t.Fatalf("execution = %#v", session.Execution)
	}
	for _, item := range session.Transcript {
		switch body := item.Body.(type) {
		case core.TranscriptBodyAgent:
			if body.Streaming {
				t.Fatalf("open agent stream %q", item.StableID)
			}
		case core.TranscriptBodyThought:
			if body.Streaming {
				t.Fatalf("open thought stream %q", item.StableID)
			}
		default:
		}
	}
	if _, err := CanonicalSessionFromMaterialized(&session); err != nil {
		t.Fatalf("a restarted session exports without open streams: %v", err)
	}
}

// Hard-won: 1389c545: a plan from a self-started turn overwrote the previous turn's plan.
func TestAPlanFromAHarnessTurnDoesNotOverwriteThePreviousTurnsPlan(t *testing.T) {
	plan := func(content string) core.RelayObservation {
		return projectionUpdate(schema.SessionUpdate{
			Kind: schema.SessionUpdateKindPlan,
			Plan: &schema.Plan{Entries: []schema.PlanEntry{{
				Content:  content,
				Priority: schema.PlanEntryPriorityHigh,
				Status:   schema.PlanEntryStatusInProgress,
			}}},
		})
	}
	session := core.MaterializedSessionEmpty("session")
	projectionApplyObservation(t, &session, projectionQueued("prompt-1", projectionPrompt("go"), 10))
	projectionApplyObservation(t, &session, projectionStarted("prompt-1", 20))
	projectionApplyObservation(t, &session, plan("first turn plan"))
	projectionApplyObservation(t, &session, projectionPromptCompleted("prompt-1", "end_turn"))

	projectionApplyObservation(t, &session, core.RelayObservationHarnessTurnStarted{StartedAtMs: 30})
	projectionApplyObservation(t, &session, plan("second turn plan"))

	plans := 0
	for _, item := range session.Transcript {
		if _, ok := item.Body.(core.TranscriptBodyPlan); ok {
			plans++
		}
	}
	if plans != 2 {
		t.Fatalf("the self-started turn keeps its own plan instead of rewriting the last one: %d plans", plans)
	}
}

// Hard-won: d2f26b4c6: a recovery note broke slash-command presentation.
func TestInterruptedPromptBeforeRestartProducesOneUnreadInterruption(t *testing.T) {
	for _, restartFirst := range []bool{false, true} {
		for _, variant := range []struct {
			original      string
			nativeRunning bool
		}{{"go", false}, {"/compact", false}, {"go", true}, {"/compact", true}} {
			recoveryID := core.RestartContinuationID("prompt")
			session := core.MaterializedSessionEmpty("session")
			projectionApplyObservation(t, &session, projectionQueued("prompt", projectionPrompt(variant.original), 10))
			projectionApplyObservation(t, &session, projectionStarted("prompt", 20))
			// Hard-won: 243c9ecff: a native running update kept an interrupted prompt running.
			if variant.nativeRunning {
				projectionApplyObservation(t, &session, projectionUpdateJSON(t,
					`{"sessionUpdate":"session_info_update","_meta":{"execution":{"version":1,"status":"running","turnId":"prompt"}}}`))
				projectionApplyObservation(t, &session, core.RelayObservationHarnessTurnStarted{StartedAtMs: 21})
				if !session.Configuration.Goal.Running() {
					t.Fatal("the native execution is not running")
				}
			}
			if restartFirst {
				// Hard-won: b8acf76: a restart before its prompt interruption emitted two rows.
				projectionApplyObservation(t, &session, core.RelayObservationSessionRestarted{})
			}
			restarted := core.OutcomeReasonWorkerRestarted
			projectionApplyObservation(t, &session, core.RelayObservationCommandInterrupted{
				ContinuationID: &recoveryID,
				Reason:         &restarted,
				CommandID:      "prompt",
				Command:        core.RelayCommandKindPrompt,
				Message:        "worker restarted",
			})
			if accepted := session.QueuedPrompts[0].AcceptedOrdinal; accepted == nil || *accepted != 1 {
				t.Fatalf("recovery accepted ordinal = %v", accepted)
			}
			interruptedAt := session.AppliedEventOrdinal
			if !projectionIsIdle(&session) {
				t.Fatalf("execution = %#v", session.Execution)
			}
			projectionApplyObservation(t, &session, core.RelayObservationSessionRestarted{})
			if got := session.InterruptionEventOrdinals(); !reflect.DeepEqual(got, []uint64{interruptedAt}) {
				t.Fatalf("interruptions = %v, want [%d]", got, interruptedAt)
			}
			if got := session.UnreadInterruptionsAfter(interruptedAt); got != 0 {
				t.Fatalf("unread interruptions = %d", got)
			}
			projectionApplyObservation(t, &session, core.RelayObservationSessionRestarted{})
			if got := session.InterruptionEventOrdinals(); !reflect.DeepEqual(got, []uint64{interruptedAt}) {
				t.Fatalf("interruptions = %v, want [%d]", got, interruptedAt)
			}
			projectionApplyObservation(t, &session, projectionStarted(recoveryID, 30))
			if accepted := session.ActiveTurn.AcceptedOrdinal; accepted == nil || *accepted != 1 {
				t.Fatalf("active accepted ordinal = %v", accepted)
			}
			item := projectionFindItem(&session, "user:"+recoveryID)
			if item == nil {
				t.Fatal("missing recovery prompt")
			}
			body, ok := item.Body.(core.TranscriptBodyUser)
			if !ok {
				t.Fatal("missing recovery prompt")
			}
			text := func(index int) any { return projectionMember(projectionParse(t, body.Content[index]), "text") }
			if strings.HasPrefix(variant.original, "/") {
				if len(body.Content) != 1 || text(0) != variant.original {
					t.Fatalf("content = %s", body.Content)
				}
			} else {
				if len(body.Content) != 1 || text(0) != core.RestartRecoveryNote {
					t.Fatalf("content = %s", body.Content)
				}
			}
		}
	}
}

// Hard-won: d8947861e: interrupting a mailbox wake left the projected session running.
func assertNoMailboxUserRows(t *testing.T, session *core.MaterializedSession) {
	t.Helper()
	for _, item := range session.Transcript {
		if _, user := item.Body.(core.TranscriptBodyUser); user {
			t.Fatalf("mailbox produced a user row: %#v", item)
		}
	}
}

func TestMailboxWakeKeepsInternalQueueEntryAndPreservesTurnID(t *testing.T) {
	const id = "mailbox-wake-parent"
	message := projectionMailboxEvent("parent:1", "parent", true, 10, core.MailboxEventBodyParentMessage{Text: "Check the review."})
	for name, command := range map[string]core.RelayCommand{
		"live":     core.RelayCommandMailboxWake{Events: []core.MailboxEvent{message}},
		"restored": projectionPrompt("Check the review."),
	} {
		t.Run(name, func(t *testing.T) {
			session := core.MaterializedSessionEmpty("session")
			mutation := projectionApply(t, &session, projectionEvent(t, &session, projectionQueued(id, command, 10)))
			accepted := session.AppliedEventOrdinal
			if len(session.QueuedPrompts) != 1 || session.QueuedPrompts[0].CommandID != id || len(session.QueuedPrompts[0].Content) != 0 || len(mutation.AcceptedCommands) != 1 {
				t.Fatalf("queue = %#v, accepted = %#v", session.QueuedPrompts, mutation.AcceptedCommands)
			}
			if name == "live" {
				if len(mutation.MailboxDeliveries) != 2 || projectionFindItem(&session, core.MessageItemID(message.Key)) == nil {
					t.Fatalf("deliveries = %#v, transcript = %#v", mutation.MailboxDeliveries, session.Transcript)
				}
			} else if len(mutation.MailboxDeliveries) != 0 {
				t.Fatalf("restore repeated deliveries: %#v", mutation.MailboxDeliveries)
			}
			projectionApplyObservation(t, &session, projectionStarted(id, 20))
			want := &core.MaterializedTurn{CommandID: id, AcceptedOrdinal: &accepted, StartedAtMs: 20, TurnStartPosition: session.AppliedEventOrdinal}
			if !projectionIsRunning(&session) || !reflect.DeepEqual(session.ActiveTurn, want) {
				t.Fatalf("execution = %#v, active = %#v", session.Execution, session.ActiveTurn)
			}
			question := projectionEvent(t, &session, core.RelayObservationElicitationRequested{
				Request: core.ElicitationRequest{ID: "question", Message: "Continue?", Fields: []core.ElicitationField{}},
			})
			qMutation := projectionApply(t, &session, question)
			if !slices.ContainsFunc(qMutation.APIEvents, func(event core.ApiEventData) bool {
				input, ok := event.(core.ApiEventDataInputRequired)
				return ok && input.TurnID != nil && *input.TurnID == accepted
			}) {
				t.Fatalf("API events = %#v, want input for turn %d", qMutation.APIEvents, accepted)
			}
			item := projectionFindItem(&session, core.HarnessTurnItemPrefix+id)
			if item == nil || item.Position != want.TurnStartPosition || item.CreatedAtMs != 20 || item.LastChangedAtMs != 20 {
				t.Fatalf("turn marker = %#v", item)
			}
			if text, ok := projectionSystemText(item); !ok || text != core.HarnessTurnText {
				t.Fatalf("turn marker body = %#v", item.Body)
			}
			projectionApplyObservation(t, &session, projectionPromptCompleted(id, "end_turn"))
			if outcome := session.LastTurnOutcome; outcome == nil || outcome.AcceptedOrdinal == nil || *outcome.AcceptedOrdinal != accepted {
				t.Fatalf("turn outcome = %#v, want acceptance %d", outcome, accepted)
			}
			assertNoMailboxUserRows(t, &session)
		})
	}
}

func TestDirectMailboxSteeringKeepsTurnAndQueue(t *testing.T) {
	session := core.MaterializedSessionEmpty("session")
	projectionApplyObservation(t, &session, projectionQueued("mailbox-wake-first", core.RelayCommandMailboxWake{Events: []core.MailboxEvent{
		projectionMailboxEvent("initial:1", "parent", true, 5, core.MailboxEventBodyParentMessage{Text: "Initial."}),
	}}, 5))
	projectionApplyObservation(t, &session, projectionStarted("mailbox-wake-first", 10))
	projectionApplyObservation(t, &session, projectionQueued("next", projectionPrompt("later"), 20))
	projectionApplyObservation(t, &session, core.RelayObservationSessionUpdate{Update: schema.SessionUpdate{
		Kind:              schema.SessionUpdateKindAgentMessageChunk,
		AgentMessageChunk: &schema.ContentChunk{Content: textBlock("before mail")},
	}})
	before := projectionClone(&session)
	events := []core.MailboxEvent{
		projectionMailboxEvent("parent:1", "parent", true, 30, core.MailboxEventBodyParentMessage{Text: "Check the review."}),
		projectionMailboxEvent("api:1", "api", true, 31, core.MailboxEventBodyPlainText{Text: "An update."}),
	}
	keys := []string{events[0].Key, events[1].Key}
	steerObs := core.RelayObservationMailboxEventsDelivered{
		Path: core.MailboxDeliveryPathSteering, EventKeys: keys, Events: events,
	}
	event := projectionEvent(t, &session, steerObs)
	mutation := projectionApply(t, &session, event)
	want := core.MaterializedMailboxDeliveryEventExplicitlyAcknowledged{
		EventKeys: keys, Path: core.ProjectedMailboxPathSteering, Ordinal: event.Ordinal,
	}
	if len(mutation.MailboxDeliveries) != 3 || !reflect.DeepEqual(mutation.MailboxDeliveries[2], want) {
		t.Fatalf("deliveries = %#v", mutation.MailboxDeliveries)
	}
	if !reflect.DeepEqual(session.ActiveTurn, before.ActiveTurn) || !reflect.DeepEqual(session.QueuedPrompts, before.QueuedPrompts) {
		t.Fatalf("active = %#v, queue = %#v", session.ActiveTurn, session.QueuedPrompts)
	}
	for _, id := range []string{core.MessageItemID(keys[0]), core.MailboxEventsItemPrefix + keys[1]} {
		if projectionFindItem(&session, id) == nil {
			t.Fatalf("missing %s in %#v", id, session.Transcript)
		}
	}
	for _, item := range session.Transcript {
		if body, ok := item.Body.(core.TranscriptBodyAgent); ok && body.Streaming {
			t.Fatalf("agent stream remained open after direct mailbox steering: %#v", item)
		}
	}
	projectionApplyObservation(t, &session, core.RelayObservationSessionUpdate{Update: schema.SessionUpdate{
		Kind:              schema.SessionUpdateKindAgentMessageChunk,
		AgentMessageChunk: &schema.ContentChunk{Content: textBlock("after mail")},
	}})
	var agentItems []*core.TranscriptItem
	for _, item := range session.Transcript {
		if _, ok := item.Body.(core.TranscriptBodyAgent); ok {
			agentItems = append(agentItems, item)
		}
	}
	mailItem := projectionFindItem(&session, core.MessageItemID(keys[0]))
	if len(agentItems) != 2 || agentItems[0].Position >= mailItem.Position || agentItems[1].Position <= mailItem.Position {
		t.Fatalf("expected agent streams before and after mailbox row %d, got %#v", mailItem.Position, agentItems)
	}
	// Also verify an open thought stream closes at direct mailbox steering.
	thoughtSession := core.MaterializedSessionEmpty("thought-session")
	projectionApplyObservation(t, &thoughtSession, core.RelayObservationSessionUpdate{Update: schema.SessionUpdate{
		Kind:              schema.SessionUpdateKindAgentThoughtChunk,
		AgentThoughtChunk: &schema.ContentChunk{Content: textBlock("thinking before")},
	}})
	projectionApplyObservation(t, &thoughtSession, steerObs)
	for _, item := range thoughtSession.Transcript {
		if body, ok := item.Body.(core.TranscriptBodyThought); ok && body.Streaming {
			t.Fatalf("thought stream remained open after direct mailbox steering: %#v", item)
		}
	}
	var turnCtx TurnContext
	turnCtx.ObserveRelay(core.RelayObservationSessionUpdate{Update: schema.SessionUpdate{
		Kind:              schema.SessionUpdateKindAgentMessageChunk,
		AgentMessageChunk: &schema.ContentChunk{Content: textBlock("before mail")},
	}}, nil)
	turnCtx.ObserveRelay(steerObs, nil)
	turnCtx.ObserveRelay(core.RelayObservationSessionUpdate{Update: schema.SessionUpdate{
		Kind:              schema.SessionUpdateKindAgentMessageChunk,
		AgentMessageChunk: &schema.ContentChunk{Content: textBlock("after mail")},
	}}, nil)
	if got := turnCtx.state.assistantTextTail; got != "after mail" {
		t.Fatalf("turn context did not split assistant stream at mailbox steer: tail = %q", got)
	}
	assertNoMailboxUserRows(t, &session)
}

func TestHistoricalMailboxSteerKeepsOriginalTurn(t *testing.T) {
	const id = "mailbox-wake-second"
	for _, legacyEntry := range []bool{false, true} {
		session := core.MaterializedSessionEmpty("session")
		projectionApplyObservation(t, &session, projectionQueued("mailbox-wake-first", core.RelayCommandMailboxWake{Events: []core.MailboxEvent{
			projectionMailboxEvent("initial:1", "parent", true, 5, core.MailboxEventBodyParentMessage{Text: "Initial."}),
		}}, 5))
		projectionApplyObservation(t, &session, projectionStarted("mailbox-wake-first", 10))
		original := *session.ActiveTurn
		projectionApplyObservation(t, &session, projectionQueued(id, projectionPrompt("update"), 20))
		if !legacyEntry {
			session.QueuedPrompts = nil
		}
		projectionApplyObservation(t, &session, core.RelayObservationCommandCompleted{
			CommandID: "steer", Outcome: core.RelayCommandOutcomeSteered{QueuedCommandID: id},
		})
		if !reflect.DeepEqual(session.ActiveTurn, &original) || len(session.QueuedPrompts) != 0 {
			t.Fatalf("legacy entry %t: active = %#v, queue = %#v", legacyEntry, session.ActiveTurn, session.QueuedPrompts)
		}
		assertNoMailboxUserRows(t, &session)
	}
}

func TestInterruptedMailboxWakeWithContinuationReturnsToIdle(t *testing.T) {
	session := core.MaterializedSessionEmpty("session")
	const commandID = "mailbox-wake-parent"
	continuationID := core.RestartContinuationID(commandID)
	projectionApplyObservation(t, &session, projectionQueued(commandID, core.RelayCommandMailboxWake{Events: []core.MailboxEvent{{
		Key:         "parent:message:1",
		Source:      "parent",
		Wake:        true,
		CreatedAtMs: 10,
		Body:        core.MailboxEventBodyParentMessage{Text: "Check the review."},
	}}}, 10))
	projectionApplyObservation(t, &session, projectionStarted(commandID, 20))
	if !projectionIsRunning(&session) {
		t.Fatalf("execution = %#v", session.Execution)
	}
	restarted := core.OutcomeReasonWorkerRestarted
	projectionApplyObservation(t, &session, core.RelayObservationCommandInterrupted{
		ContinuationID: &continuationID,
		Reason:         &restarted,
		CommandID:      commandID,
		Command:        core.RelayCommandKindPrompt,
		Message:        "worker restarted",
	})
	if !projectionIsIdle(&session) {
		t.Fatalf("execution = %#v", session.Execution)
	}
	if session.ActiveTurn != nil {
		t.Fatal("the wake kept running")
	}
	if len(session.QueuedPrompts) != 1 || session.QueuedPrompts[0].CommandID != continuationID {
		t.Fatalf("queue = %#v", session.QueuedPrompts)
	}
	projectionApplyObservation(t, &session, projectionStarted(continuationID, 30))
	if session.ActiveTurn == nil || session.ActiveTurn.CommandID != continuationID {
		t.Fatalf("continuation = %#v", session.ActiveTurn)
	}
	assertNoMailboxUserRows(t, &session)
}

// I1-17: a turn the user cancelled ends with an "Interrupted" row, so a
// reader can tell a cut-off reply from a finished one. A finished turn gets
// no such row.
// Hard-won: a1dfcb6b: cancelled prompt output looked complete because the transcript had no Interrupted row.
func TestACancelledTurnEndsWithAnInterruptedRow(t *testing.T) {
	for _, check := range []struct {
		stopReason string
		marked     bool
	}{{"cancelled", true}, {"end_turn", false}} {
		session := core.MaterializedSessionEmpty("session")
		projectionApplyObservation(t, &session, projectionQueued("prompt", projectionPrompt("write a story"), 10))
		projectionApplyObservation(t, &session, projectionStarted("prompt", 20))
		projectionApplyObservation(t, &session, projectionPromptCompleted("prompt", check.stopReason))
		last := session.Transcript[len(session.Transcript)-1]
		text, system := projectionSystemText(last)
		if isMarker := system && text == core.TurnInterruptedText; isMarker != check.marked {
			t.Fatalf("%s: %#v", check.stopReason, session.Transcript)
		}
	}
}

// I2-8: Esc on a turn the harness started on its own (a goal continuation)
// cancelled it but left no "Interrupted" row and no cancelled outcome, which
// an ordinary cancelled turn gets. A stop with nothing running, or one that
// lands on a prompt of ours, adds neither: the prompt's own completion does.
// Hard-won: c8e52abc: cancelling an autonomous harness turn omitted its Interrupted row and cancelled outcome.
func TestACancelOfATurnTheHarnessStartedEndsItAsInterrupted(t *testing.T) {
	cancel := func(session *core.MaterializedSession, commandID string) {
		projectionApplyObservation(t, session, projectionQueued(commandID, core.RelayCommandCancelTurn{}, 40))
		kind := core.RelayCommandKindCancelTurn
		projectionApplyObservation(t, session, core.RelayObservationCommandCompleted{
			Command:   &kind,
			CommandID: commandID,
			Outcome:   core.RelayCommandOutcomeCancelled{},
		})
	}
	interruptedRows := func(session *core.MaterializedSession) int {
		count := 0
		for _, item := range session.Transcript {
			if text, ok := projectionSystemText(item); ok && text == core.TurnInterruptedText {
				count++
			}
		}
		return count
	}

	session := core.MaterializedSessionEmpty("session")
	projectionApplyObservation(t, &session, core.RelayObservationHarnessTurnStarted{StartedAtMs: 30})
	var startedAt uint64
	for _, item := range session.Transcript {
		if strings.HasPrefix(item.StableID, core.HarnessTurnItemPrefix) {
			startedAt = item.Position
			break
		}
	}
	if startedAt == 0 {
		t.Fatal("the harness turn marker is missing")
	}
	cancel(&session, "cancel-1")
	if interruptedRows(&session) != 0 || session.LastTurnOutcome != nil {
		t.Fatal("a cancel before the settlement ended the turn")
	}
	settle := projectionSettled(startedAt, "cancelled")
	projectionApplyObservation(t, &session, settle)
	if interruptedRows(&session) != 1 {
		t.Fatalf("interrupted rows: %#v", session.Transcript)
	}
	outcome := session.LastTurnOutcome
	if outcome == nil {
		t.Fatal("a turn outcome is missing")
	}
	if outcome.Result().Kind != core.TurnResultKindCancelled {
		t.Fatalf("result = %#v", outcome.Result())
	}
	if outcome.TurnStartPosition == nil || *outcome.TurnStartPosition != startedAt {
		t.Fatalf("turn start = %v", outcome.TurnStartPosition)
	}
	if outcome.CommandID != core.HarnessTurnID(startedAt) {
		t.Fatalf("command id = %q", outcome.CommandID)
	}

	if outcome.AcceptedOrdinal != nil {
		t.Fatalf("accepted ordinal = %v", outcome.AcceptedOrdinal)
	}
	cancelled := projectionJSONText(t, session.LastTurnOutcome)
	projectionApplyObservation(t, &session, settle)
	if got := projectionJSONText(t, session.LastTurnOutcome); got != cancelled {
		t.Fatalf("a replayed settlement changed the outcome: %s", got)
	}
	if interruptedRows(&session) != 1 {
		t.Fatalf("interrupted rows: %#v", session.Transcript)
	}

	// Nothing running: nothing to interrupt.
	idle := core.MaterializedSessionEmpty("session")
	cancel(&idle, "cancel-idle")
	if interruptedRows(&idle) != 0 || idle.LastTurnOutcome != nil {
		t.Fatal("a cancel with nothing running interrupted something")
	}

	// A prompt of ours is the running turn: its completion writes the row.
	prompted := core.MaterializedSessionEmpty("session")
	projectionApplyObservation(t, &prompted, projectionQueued("prompt", projectionPrompt("write a story"), 10))
	projectionApplyObservation(t, &prompted, projectionStarted("prompt", 20))
	cancel(&prompted, "cancel-prompt")
	if interruptedRows(&prompted) != 0 || prompted.LastTurnOutcome != nil {
		t.Fatal("a cancel of our prompt wrote its row before the prompt completed")
	}
}

func TestStreamedChunksAreOneUnreadLogicalAgentMessage(t *testing.T) {
	session := core.MaterializedSessionEmpty("session-1")
	projectionApplyObservation(t, &session, projectionAgentChunk("hel", "answer-1"))
	if session.LastMessageAtMs == nil || *session.LastMessageAtMs != 100 {
		t.Fatalf("first text watermark = %v", session.LastMessageAtMs)
	}
	if latest := session.Transcript[0].LatestContentEventOrdinal; latest == nil || *latest != 1 {
		t.Fatalf("latest content ordinal = %v", latest)
	}
	if session.UnreadAgentMessagesAfter(0) != 1 || session.UnreadAgentMessagesAfter(1) != 0 {
		t.Fatal("unread agent messages after the first chunk")
	}

	projectionApplyObservation(t, &session, projectionAgentChunk("lo", "answer-1"))
	if session.LastMessageAtMs == nil || *session.LastMessageAtMs != 200 {
		t.Fatalf("appended text watermark = %v", session.LastMessageAtMs)
	}
	if session.UnreadAgentMessagesAfter(0) != 1 || session.UnreadAgentMessagesAfter(1) != 1 {
		t.Fatal("unread agent messages after the second chunk")
	}
	body, ok := session.Transcript[0].Body.(core.TranscriptBodyAgent)
	if !ok || core.MaterializedChunksText(body.Chunks) != "hello" {
		t.Fatalf("body = %#v", session.Transcript[0].Body)
	}
	if session.Transcript[0].Position != 1 {
		t.Fatalf("position = %d", session.Transcript[0].Position)
	}
	if latest := session.Transcript[0].LatestContentEventOrdinal; latest == nil || *latest != 2 {
		t.Fatalf("latest content ordinal = %v", latest)
	}

	projectionApplyObservation(t, &session, projectionPromptCompleted("prompt-1", "end_turn"))
	// Closing the stream changes the item but carries no text.
	if session.LastMessageAtMs == nil || *session.LastMessageAtMs != 200 {
		t.Fatalf("text watermark after the turn closed = %v", session.LastMessageAtMs)
	}
	if latest := session.Transcript[0].LatestContentEventOrdinal; latest == nil || *latest != 2 {
		t.Fatalf("latest content ordinal = %v", latest)
	}
	if session.UnreadAgentMessagesAfter(2) != 0 {
		t.Fatal("the completion added unread content")
	}
}

func projectionMessageAt(session *core.MaterializedSession) int64 {
	if session.LastMessageAtMs == nil {
		return -1
	}
	return *session.LastMessageAtMs
}

func projectionDeliverMailbox(t testing.TB, session *core.MaterializedSession, event core.MailboxEvent) {
	t.Helper()
	projectionApplyObservation(t, session, projectionQueued("mail-"+event.Key, core.RelayCommandDeliverMailboxEvent{Event: event}, 10))
	projectionApplyObservation(t, session, projectionHookDelivery([]core.MailboxEvent{event}, "PostToolUse", "lease-"+event.Key))
}

// Events apply at ordinal*100 ms, so the expected time names the event that
// carried the message.
func TestMessageTimeAdvancesOnlyForAgentAndUserText(t *testing.T) {
	imagePrompt := core.RelayCommandPrompt{Prompt: []schema.ContentBlock{{
		Kind:  schema.ContentBlockKindImage,
		Image: &schema.ImageContent{Data: "abc", MimeType: "image/png"},
	}}}
	card := core.DecisionCard{
		DecisionID: "card-1",
		Headline:   "Which?",
		Options:    []core.DecisionOption{{ID: "ship", Label: "Ship it"}},
	}
	decision := core.DecisionResponseMailboxEvent(card, core.DecisionResponseKindOption, "ship", "", 15)
	decisionDismiss := core.DecisionResponseMailboxEvent(card, core.DecisionResponseKindDismiss, "", "", 15)
	peer := projectionMailboxEvent("peer:1", "session", false, 10,
		core.MailboxEventBodySessionMessage{From: core.Sender{Type: core.SenderSession}, Text: "peer says hi"})
	parent := projectionMailboxEvent("parent:1", "parent", false, 10, core.MailboxEventBodyParentMessage{Text: "parent says hi"})
	var report core.SubagentFinishedReport
	if err := json.Unmarshal([]byte(`{"child_session_id":"child-1","task_name":"t","state":"completed","finished":true,"output":"done","report_dir":"/r","report_source":"handback"}`), &report); err != nil {
		t.Fatal(err)
	}
	finished := projectionMailboxEvent("subagent:child-1", "subagent", true, 10, core.MailboxEventBodySubagentFinished{Report: &report})
	request := core.NormalizedPlanReview("plan-review-1", projectionParse(t, []byte(`{"plan":"do it"}`)))

	for _, c := range []struct {
		name  string
		steps func(t *testing.T, session *core.MaterializedSession)
		want  int64
	}{
		{"agent text", func(t *testing.T, s *core.MaterializedSession) {
			projectionApplyObservation(t, s, projectionAgentChunk("hi", "m1"))
		}, 100},
		{"blank agent text", func(t *testing.T, s *core.MaterializedSession) {
			projectionApplyObservation(t, s, projectionAgentChunk(" \n", "m1"))
		}, -1},
		{"agent thought", func(t *testing.T, s *core.MaterializedSession) {
			projectionApplyObservation(t, s, projectionThoughtChunk("hmm", "t1"))
		}, -1},
		{"tool call", func(t *testing.T, s *core.MaterializedSession) {
			projectionApplyObservation(t, s, projectionToolCall(schema.ToolCall{ToolCallID: "call-1", Title: "Read"}))
		}, -1},
		{"typed prompt starts", func(t *testing.T, s *core.MaterializedSession) {
			projectionApplyObservation(t, s, projectionQueued("prompt-1", projectionPrompt("fix it"), 10))
			projectionApplyObservation(t, s, projectionStarted("prompt-1", 20))
		}, 10},
		{"image-only prompt", func(t *testing.T, s *core.MaterializedSession) {
			projectionApplyObservation(t, s, projectionQueued("prompt-1", imagePrompt, 10))
			projectionApplyObservation(t, s, projectionStarted("prompt-1", 20))
		}, -1},
		{"auto-continue prompt", func(t *testing.T, s *core.MaterializedSession) {
			projectionApplyObservation(t, s, projectionQueued("auto-continue-1-1", projectionPrompt("Continue."), 10))
			projectionApplyObservation(t, s, projectionStarted("auto-continue-1-1", 20))
		}, -1},
		{"quota-retry prompt", func(t *testing.T, s *core.MaterializedSession) {
			projectionApplyObservation(t, s, projectionQueued("quota-retry-4", projectionPrompt("Continue."), 10))
			projectionApplyObservation(t, s, projectionStarted("quota-retry-4", 20))
		}, -1},
		{"mailbox-wake prompt", func(t *testing.T, s *core.MaterializedSession) {
			projectionApplyObservation(t, s, projectionQueued("mailbox-wake-3", projectionPrompt("You have mail."), 10))
			projectionApplyObservation(t, s, projectionStarted("mailbox-wake-3", 20))
		}, -1},
		{"harness note prompt", func(t *testing.T, s *core.MaterializedSession) {
			projectionApplyObservation(t, s, projectionQueued("prompt-1", projectionPrompt("[HARNESS NOTE: summarize the request]"), 10))
			projectionApplyObservation(t, s, projectionStarted("prompt-1", 20))
		}, -1},
		{"steered prompt", func(t *testing.T, s *core.MaterializedSession) {
			projectionStartPromptAndQueueASteer(t, s)
			projectionSteerPrompt2(t, s)
		}, 10},
		{"elicitation text reply", func(t *testing.T, s *core.MaterializedSession) {
			projectionApplyObservation(t, s, core.RelayObservationElicitationRequested{Request: request})
			reply := request.ReplyText(&core.ElicitationResponse{Action: core.ElicitationResponseAccept,
				Content: map[string]core.ElicitationValue{"action": core.ElicitationValueString("implement")}})
			projectionApplyObservation(t, s, core.RelayObservationElicitationResolved{ElicitationID: "plan-review-1", Action: "accept", Reply: &reply})
		}, 200},
		{"elicitation cancelled", func(t *testing.T, s *core.MaterializedSession) {
			projectionApplyObservation(t, s, core.RelayObservationElicitationRequested{Request: request})
			reply := request.ReplyText(&core.ElicitationResponse{Action: core.ElicitationResponseCancel})
			projectionApplyObservation(t, s, core.RelayObservationElicitationResolved{ElicitationID: "plan-review-1", Action: "cancel", Reply: &reply})
		}, -1},
		{"elicitation declined", func(t *testing.T, s *core.MaterializedSession) {
			projectionApplyObservation(t, s, core.RelayObservationElicitationRequested{Request: request})
			reply := request.ReplyText(&core.ElicitationResponse{Action: core.ElicitationResponseDecline})
			projectionApplyObservation(t, s, core.RelayObservationElicitationResolved{ElicitationID: "plan-review-1", Action: "decline", Reply: &reply})
		}, -1},
		{"decision card response", func(t *testing.T, s *core.MaterializedSession) {
			projectionDeliverMailbox(t, s, decision)
		}, 15},
		{"decision card dismissal", func(t *testing.T, s *core.MaterializedSession) {
			projectionDeliverMailbox(t, s, decisionDismiss)
		}, -1},
		{"peer session message", func(t *testing.T, s *core.MaterializedSession) {
			projectionDeliverMailbox(t, s, peer)
		}, -1},
		{"parent message", func(t *testing.T, s *core.MaterializedSession) {
			projectionDeliverMailbox(t, s, parent)
		}, -1},
		{"sub-agent report", func(t *testing.T, s *core.MaterializedSession) {
			projectionDeliverMailbox(t, s, finished)
		}, -1},
	} {
		t.Run(c.name, func(t *testing.T) {
			session := core.MaterializedSessionEmpty("session-1")
			c.steps(t, &session)
			if got := projectionMessageAt(&session); got != c.want {
				t.Fatalf("message time = %d, want %d", got, c.want)
			}
		})
	}
}

// A person's message counts from when it is sent (queued), not from when its
// turn starts.
func TestQueuedUserMessageMovesMessageTimeWhenSentNotWhenStarted(t *testing.T) {
	session := core.MaterializedSessionEmpty("session-1")
	projectionApplyObservation(t, &session, projectionQueued("prompt-1", projectionPrompt("first"), 50))
	projectionApplyObservation(t, &session, projectionStarted("prompt-1", 60))
	projectionApplyObservation(t, &session, projectionQueued("prompt-2", projectionPrompt("second"), 100))
	if got := projectionMessageAt(&session); got != 100 {
		t.Fatalf("after queueing while a turn runs = %d, want 100", got)
	}
	// Starting the queued prompt later does not move it.
	projectionApplyObservation(t, &session, projectionPromptCompleted("prompt-1", "end_turn"))
	projectionApplyObservation(t, &session, projectionStarted("prompt-2", 300))
	if got := projectionMessageAt(&session); got != 100 {
		t.Fatalf("after starting the queued prompt at 300 = %d, want 100", got)
	}
	projectionApplyObservation(t, &session, projectionAgentChunk("answer", "m1"))
	agentAt := session.AppliedEventOrdinal * 100
	if got := projectionMessageAt(&session); got != int64(agentAt) || got <= 100 {
		t.Fatalf("after the agent text = %d, want %d", got, agentAt)
	}
	projectionApplyObservation(t, &session, projectionQueued("prompt-3", projectionPrompt("third"), 100))
	projectionApplyObservation(t, &session, projectionPromptCompleted("prompt-2", "end_turn"))
	projectionApplyObservation(t, &session, projectionStarted("prompt-3", 900))
	if got := projectionMessageAt(&session); got != int64(agentAt) {
		t.Fatalf("starting a queued prompt moved the time to %d, want %d", got, agentAt)
	}

	// A generated prompt waiting in the queue is not a message.
	generated := core.MaterializedSessionEmpty("session-2")
	projectionApplyObservation(t, &generated, projectionQueued("auto-continue-1-1", projectionPrompt("Continue."), 100))
	projectionApplyObservation(t, &generated, projectionQueued("mailbox-wake-3", projectionPrompt("You have mail."), 100))
	if got := projectionMessageAt(&generated); got != -1 {
		t.Fatalf("generated queued prompts set the time to %d", got)
	}
}

// A person's mailbox message counts from when it was sent (the event's
// CreatedAtMs, stamped when the mail is accepted), never from when it is
// delivered to the agent.
func TestUserMailboxMessageMovesMessageTimeOnAcceptAtCreatedAtMs(t *testing.T) {
	card := core.DecisionCard{
		DecisionID: "dec_1",
		Headline:   "Which?",
		Options:    []core.DecisionOption{{ID: "ship", Label: "Ship it"}},
	}
	userMail := func(decisionID string, createdAtMs int64) core.MailboxEvent {
		c := card
		c.DecisionID = decisionID
		return core.DecisionResponseMailboxEvent(c, core.DecisionResponseKindOption, "ship", "", createdAtMs)
	}
	dismissMail := func(decisionID string, createdAtMs int64) core.MailboxEvent {
		c := card
		c.DecisionID = decisionID
		return core.DecisionResponseMailboxEvent(c, core.DecisionResponseKindDismiss, "", "", createdAtMs)
	}
	accept := func(t *testing.T, s *core.MaterializedSession, event core.MailboxEvent) {
		t.Helper()
		projectionApplyObservation(t, s, projectionQueued("mail-"+event.Key, core.RelayCommandDeliverMailboxEvent{Event: event}, 10))
	}

	// Accepting a response stamps it at once; delivery later does not move it.
	session := core.MaterializedSessionEmpty("session-1")
	response := userMail("card-1", 10)
	accept(t, &session, response)
	if got := projectionMessageAt(&session); got != 10 {
		t.Fatalf("after accepting the response = %d, want 10", got)
	}
	projectionApplyObservation(t, &session, projectionAgentChunk("answer", "m1"))
	if got := projectionMessageAt(&session); got != 200 {
		t.Fatalf("after the agent text = %d, want 200", got)
	}
	projectionApplyObservation(t, &session, projectionHookDelivery([]core.MailboxEvent{response}, "PostToolUse", "lease-1"))
	if got := projectionMessageAt(&session); got != 200 {
		t.Fatalf("delivery at 300 moved the time to %d, want 200", got)
	}
	// Dismissing another card later does not advance an existing watermark.
	dismissed := dismissMail("card-dismiss", 500)
	accept(t, &session, dismissed)
	projectionApplyObservation(t, &session, projectionHookDelivery([]core.MailboxEvent{dismissed}, "PostToolUse", "lease-2"))
	if got := projectionMessageAt(&session); got != 200 {
		t.Fatalf("dismissal at 500 moved the time to %d, want 200", got)
	}

	// A question on an open card is also the person's message.
	question, err := core.ValidateDecisionQuestion(card, "Why?", 1, 25)
	if err != nil {
		t.Fatal(err)
	}
	asked := core.MaterializedSessionEmpty("session-2")
	accept(t, &asked, question)
	if got := projectionMessageAt(&asked); got != 25 {
		t.Fatalf("after accepting the question = %d, want 25", got)
	}

	// A delivery that is the first the projection sees of the mail accepts it.
	replay := core.MaterializedSessionEmpty("session-3")
	projectionApplyObservation(t, &replay, projectionHookDelivery([]core.MailboxEvent{userMail("card-3", 30)}, "PostToolUse", "lease-3"))
	if got := projectionMessageAt(&replay); got != 30 {
		t.Fatalf("delivery-only replay = %d, want 30 and not its delivery time 100", got)
	}

	// Dismissals, mail with no send time, and mail the person did not write never count.
	for name, event := range map[string]core.MailboxEvent{
		"dismissal": dismissMail("card-dismiss-only", 999),
		"unstamped": userMail("card-4", 0),
		"peer":      projectionMailboxEvent("peer:1", "session", false, 999, core.MailboxEventBodySessionMessage{From: core.Sender{Type: core.SenderSession}, Text: "hi"}),
		"parent":    projectionMailboxEvent("parent:1", "parent", false, 999, core.MailboxEventBodyParentMessage{Text: "hi"}),
		"sub-agent": projectionMailboxEvent("subagent:1", "subagent", true, 999, core.MailboxEventBodySubagentFinished{Report: &core.SubagentFinishedReport{ChildSessionID: "child-1"}}),
	} {
		other := core.MaterializedSessionEmpty("session-4")
		accept(t, &other, event)
		projectionApplyObservation(t, &other, projectionHookDelivery([]core.MailboxEvent{event}, "PostToolUse", "lease-4"))
		if got := projectionMessageAt(&other); got != -1 {
			t.Errorf("%s mail set the message time to %d", name, got)
		}
	}
}

func TestMessageTimeIsTheNewestOfAgentAndUserText(t *testing.T) {
	session := core.MaterializedSessionEmpty("session-1")
	projectionApplyObservation(t, &session, projectionQueued("prompt-1", projectionPrompt("question"), 10))
	projectionApplyObservation(t, &session, projectionStarted("prompt-1", 20))
	projectionApplyObservation(t, &session, projectionAgentChunk("answer", "m1"))
	if got := projectionMessageAt(&session); got != 300 {
		t.Fatalf("after the answer = %d, want 300", got)
	}
	projectionApplyObservation(t, &session, projectionPromptCompleted("prompt-1", "end_turn"))
	projectionApplyObservation(t, &session, projectionToolCall(schema.ToolCall{ToolCallID: "call-1", Title: "Read"}))
	if got := projectionMessageAt(&session); got != 300 {
		t.Fatalf("a settled turn and a tool call moved it to %d", got)
	}
}

func TestNativeUserChunkAdvancesMessageTimeOnlyForText(t *testing.T) {
	session := core.MaterializedSessionEmpty("child")
	update := func(block schema.ContentBlock) core.MaterializedSessionMutation {
		event := core.RelayEvent{Ordinal: 3, RecordedAtMs: 700}
		mutation, err := ProjectNativeUpdate(&session, &event, &schema.SessionUpdate{
			Kind:             schema.SessionUpdateKindUserMessageChunk,
			UserMessageChunk: &schema.ContentChunk{Content: block},
		})
		if err != nil {
			t.Fatal(err)
		}
		return mutation
	}
	if got := update(textBlock("hello")).LastMessageAtMs; got == nil || *got != 700 {
		t.Fatalf("text chunk message time = %v, want 700", got)
	}
	image := schema.ContentBlock{Kind: schema.ContentBlockKindImage, Image: &schema.ImageContent{Data: "abc", MimeType: "image/png"}}
	if got := update(image).LastMessageAtMs; got != nil {
		t.Fatalf("image chunk message time = %v, want none", *got)
	}
}

// Import, canonical restore and live adoption have no event stream, so they
// derive the time from the transcript's agent and user text.
func TestMessageTimeIsDerivedFromTheTranscriptWhenThereIsNoEventStream(t *testing.T) {
	at := func(ms int64) *int64 { return &ms }
	user := core.ChatEntryPlain(1, core.ChatRoleUser, "question")
	user.RecordedAtMs = at(30)
	agent := core.ChatEntryPlain(2, core.ChatRoleAgent, "answer")
	agent.RecordedAtMs = at(20)
	tool := core.ChatEntryTool(3, "Read", nil, core.ToolStatusCompleted)
	tool.RecordedAtMs = at(90)
	imported := MaterializedSessionFromEntries("session-1", []core.ChatEntry{user, agent, tool}, 3, core.WorkerPhaseIdle, core.SessionConfiguration{}, nil, nil)
	if got := projectionMessageAt(&imported); got != 30 {
		t.Fatalf("imported message time = %d, want 30", got)
	}

	canonical, err := CanonicalSessionFromMaterialized(&imported)
	if err != nil {
		t.Fatal(err)
	}
	restored, err := MaterializedSessionFromCanonical("session-1", &canonical)
	if err != nil {
		t.Fatal(err)
	}
	if got := projectionMessageAt(&restored); got != 30 {
		t.Fatalf("restored message time = %d, want 30", got)
	}

	snapshot := core.NewRelaySnapshot("session-1")
	state := snapshot.OperationalState()
	state.LatestOrdinal = 5
	state.LatestDigest = strings.Repeat("a", 64)
	adopted, err := MaterializedSessionFromLiveBaseline(&core.LiveSessionBaseline{
		State:                   state,
		Queue:                   []core.LiveQueuedCommand{},
		Questions:               []core.ElicitationRequest{},
		DeliveredInitialPrompts: []core.LiveQueuedCommand{{CommandID: "prompt-1", Command: projectionPrompt("the brief"), CreatedAtMs: 55}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := projectionMessageAt(&adopted); got != 55 {
		t.Fatalf("adopted message time = %d, want 55", got)
	}
	// A prompt still waiting in the queue was sent when it was queued.
	waiting, err := MaterializedSessionFromLiveBaseline(&core.LiveSessionBaseline{
		State: state,
		Queue: []core.LiveQueuedCommand{
			{CommandID: "prompt-2", Command: projectionPrompt("next"), CreatedAtMs: 77},
			{CommandID: "auto-continue-1-1", Command: projectionPrompt("Continue."), CreatedAtMs: 99},
			{CommandID: "mailbox-wake-live", Command: projectionPrompt("update"), CreatedAtMs: 100},
		},
		Questions:               []core.ElicitationRequest{},
		DeliveredInitialPrompts: []core.LiveQueuedCommand{{CommandID: "prompt-1", Command: projectionPrompt("the brief"), CreatedAtMs: 55}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(waiting.QueuedPrompts) != 3 || waiting.QueuedPrompts[2].CommandID != "mailbox-wake-live" || len(waiting.QueuedPrompts[2].Content) != 0 {
		t.Fatalf("adopted queue = %#v", waiting.QueuedPrompts)
	}
	if got := projectionMessageAt(&waiting); got != 77 {
		t.Fatalf("adopted message time with a queued prompt = %d, want 77", got)
	}
}

// A restored session has no event stream, so the message time comes from the
// transcript, the queue and a person's mailbox mail (stamped when it was sent,
// not when it was delivered).
func TestCanonicalRestoreDerivesTheMessageTimeFromTextAndQueuedPrompts(t *testing.T) {
	restore := func(t *testing.T, session core.MaterializedSession) core.MaterializedSession {
		t.Helper()
		canonical, err := CanonicalSessionFromMaterialized(&session)
		if err != nil {
			t.Fatal(err)
		}
		restored, err := MaterializedSessionFromCanonical("session-1", &canonical)
		if err != nil {
			t.Fatal(err)
		}
		return restored
	}
	card := core.DecisionCard{
		DecisionID: "card-1",
		Headline:   "Which?",
		Options:    []core.DecisionOption{{ID: "ship", Label: "Ship it"}},
	}
	reply := core.DecisionResponseMailboxEvent(card, core.DecisionResponseKindOption, "ship", "", 15)
	session := core.MaterializedSessionEmpty("session-1")
	projectionDeliverMailbox(t, &session, reply)
	if row := projectionFindItem(&session, core.MessageItemID(reply.Key)); row == nil || row.LastChangedAtMs <= 15 {
		t.Fatalf("the decision row = %#v", row)
	}
	if got := projectionMessageAt(&session); got != 15 {
		t.Fatalf("live message time = %d, want 15", got)
	}
	if restored := restore(t, session); projectionMessageAt(&restored) != 15 {
		t.Fatalf("restored time = %d, want the mail's 15 and not its delivery time", projectionMessageAt(&restored))
	}

	// Dismissing another card or cancelling/declining a form at a newer time does not bump the restored watermark.
	dismissCard := card
	dismissCard.DecisionID = "card-dismiss"
	projectionDeliverMailbox(t, &session, core.DecisionResponseMailboxEvent(dismissCard, core.DecisionResponseKindDismiss, "", "", 999))
	form := core.NormalizedPlanReview("plan-review-restore", projectionParse(t, []byte(`{"plan":"do it"}`)))
	for _, action := range []core.ElicitationAction{core.ElicitationResponseCancel, core.ElicitationResponseDecline} {
		projectionApplyObservation(t, &session, core.RelayObservationElicitationRequested{Request: form})
		cancelled := form.ReplyText(&core.ElicitationResponse{Action: action})
		projectionApplyObservation(t, &session, core.RelayObservationElicitationResolved{ElicitationID: form.ID, Action: string(action), Reply: &cancelled})
	}
	if restored := restore(t, session); projectionMessageAt(&restored) != 15 {
		t.Fatalf("restored time after dismissal and cancelled/declined forms = %d, want 15", projectionMessageAt(&restored))
	}

	// Identically rendered text from a multiline accepted form answer vs a
	// cancelled/declined form stays unambiguous on live projection, canonical
	// round-trip, and entry import.
	for _, terminal := range []struct {
		word   string
		action core.ElicitationAction
	}{{"Cancelled", core.ElicitationResponseCancel}, {"Skipped", core.ElicitationResponseDecline}} {
		acceptForm := core.ElicitationRequest{
			ID:      "accept-" + terminal.word,
			Message: "Q",
			Fields:  []core.ElicitationField{{ID: "note", Title: "Note", Kind: core.ElicitationFieldKindText{}}},
		}
		cancelForm := core.ElicitationRequest{ID: "cancel-" + terminal.word, Message: "Q\n\nNote: x"}
		acceptReply := acceptForm.ReplyText(&core.ElicitationResponse{
			Action:  core.ElicitationResponseAccept,
			Content: map[string]core.ElicitationValue{"note": core.ElicitationValueString("x\n\n" + terminal.word)},
		})
		cancelReply := cancelForm.ReplyText(&core.ElicitationResponse{Action: terminal.action})
		if acceptReply != cancelReply {
			t.Fatalf("%s: expected identical text, got %q vs %q", terminal.word, acceptReply, cancelReply)
		}

		acceptedSession := core.MaterializedSessionEmpty("accepted-" + terminal.word)
		projectionApplyObservation(t, &acceptedSession, projectionAgentChunk("prior", "m0"))
		projectionApplyObservation(t, &acceptedSession, core.RelayObservationElicitationRequested{Request: acceptForm})
		projectionApplyObservation(t, &acceptedSession, core.RelayObservationElicitationResolved{
			ElicitationID: acceptForm.ID, Action: string(core.ElicitationResponseAccept), Reply: &acceptReply,
		})
		if got := projectionMessageAt(&acceptedSession); got != 300 {
			t.Fatalf("live accepted multiline (%s) = %d, want 300", terminal.word, got)
		}
		if restored := restore(t, acceptedSession); projectionMessageAt(&restored) != 300 {
			t.Fatalf("restored accepted multiline (%s) = %d, want 300", terminal.word, projectionMessageAt(&restored))
		}

		cancelledSession := core.MaterializedSessionEmpty("cancelled-" + terminal.word)
		projectionApplyObservation(t, &cancelledSession, projectionAgentChunk("prior", "m0"))
		projectionApplyObservation(t, &cancelledSession, core.RelayObservationElicitationRequested{Request: cancelForm})
		projectionApplyObservation(t, &cancelledSession, core.RelayObservationElicitationResolved{
			ElicitationID: cancelForm.ID, Action: string(terminal.action), Reply: &cancelReply,
		})
		if got := projectionMessageAt(&cancelledSession); got != 100 {
			t.Fatalf("live %s = %d, want 100", terminal.action, got)
		}
		if restored := restore(t, cancelledSession); projectionMessageAt(&restored) != 100 {
			t.Fatalf("restored %s = %d, want 100", terminal.action, projectionMessageAt(&restored))
		}

		// Runtime entry projection uses the same ID constructor.
		var entries []core.ChatEntry
		at100, at300 := int64(100), int64(300)
		entries = append(entries, core.ChatEntryPlain(1, core.ChatRoleAgent, "prior").WithRecordedAt(&at100))
		ApplyRuntimeEventToEntries(&entries, 3, &at300, core.RuntimeEventElicitationResolved{
			ElicitationID: acceptForm.ID, Action: string(core.ElicitationResponseAccept), Reply: &acceptReply,
		})
		importedAccepted := MaterializedSessionFromEntries("imported-accept", entries, 3, core.WorkerPhaseIdle, core.SessionConfiguration{}, nil, nil)
		if got := projectionMessageAt(&importedAccepted); got != 300 {
			t.Fatalf("imported accepted multiline (%s) = %d, want 300", terminal.word, got)
		}
		var cancelEntries []core.ChatEntry
		cancelEntries = append(cancelEntries, core.ChatEntryPlain(1, core.ChatRoleAgent, "prior").WithRecordedAt(&at100))
		ApplyRuntimeEventToEntries(&cancelEntries, 3, &at300, core.RuntimeEventElicitationResolved{
			ElicitationID: cancelForm.ID, Action: string(terminal.action), Reply: &cancelReply,
		})
		importedCancelled := MaterializedSessionFromEntries("imported-cancel", cancelEntries, 3, core.WorkerPhaseIdle, core.SessionConfiguration{}, nil, nil)
		if got := projectionMessageAt(&importedCancelled); got != 100 {
			t.Fatalf("imported %s = %d, want 100", terminal.action, got)
		}
	}

	projectionApplyObservation(t, &session, projectionAgentChunk("answer", "m1"))
	agentAt := projectionMessageAt(&session)
	if restored := restore(t, session); projectionMessageAt(&restored) != agentAt || agentAt <= 15 {
		t.Fatalf("restored time = %d, want the agent text's %d", projectionMessageAt(&restored), agentAt)
	}

	projectionApplyObservation(t, &session, projectionQueued("prompt-1", projectionPrompt("later"), agentAt+1_000))
	if restored := restore(t, session); projectionMessageAt(&restored) != agentAt+1_000 {
		t.Fatalf("restored time = %d, want the queued prompt's %d", projectionMessageAt(&restored), agentAt+1_000)
	}

	unstampedCard := card
	unstampedCard.DecisionID = "card-2"
	unstamped := core.DecisionResponseMailboxEvent(unstampedCard, core.DecisionResponseKindOption, "ship", "", 0)
	other := core.MaterializedSessionEmpty("session-2")
	projectionDeliverMailbox(t, &other, unstamped)
	if restored := restore(t, other); restored.LastMessageAtMs != nil {
		t.Fatalf("mail without a send time set the message time to %d", *restored.LastMessageAtMs)
	}
}

// Hard-won: 89ee2de3: late ACP agent chunks reopened a stream that could never close before checkpoint export.
func TestAgentChunkWhileIdleIsRecordedClosed(t *testing.T) {
	session := core.MaterializedSessionEmpty("session-1")
	session.Execution = core.MaterializedExecutionStateIdle{}
	projectionApplyObservation(t, &session, projectionAgentChunk("trailing", "msg-1"))
	item := projectionFindItem(&session, "agent:msg-1")
	if item == nil {
		t.Fatal("trailing chunk recorded")
	}
	body, ok := item.Body.(core.TranscriptBodyAgent)
	if !ok || body.Streaming || core.MaterializedChunksText(body.Chunks) != "trailing" {
		t.Fatalf("body = %#v", item.Body)
	}
}

// Hard-won: 89ee2de3: late ACP thought chunks reopened a stream that could never close before checkpoint export.
func TestThoughtChunkWhileIdleIsRecordedClosed(t *testing.T) {
	session := core.MaterializedSessionEmpty("session-1")
	session.Execution = core.MaterializedExecutionStateIdle{}
	projectionApplyObservation(t, &session, projectionThoughtChunk("late thought", "msg-1"))
	item := projectionFindItem(&session, "thought:msg-1")
	if item == nil {
		t.Fatal("trailing thought recorded")
	}
	if body, ok := item.Body.(core.TranscriptBodyThought); !ok || body.Streaming {
		t.Fatalf("body = %#v", item.Body)
	}
}

// Hard-won: 94d3f379: real Grok goal output without message IDs produced thousands of one-token transcript bubbles.
func TestIdleUntaggedAgentChunksCoalesceIntoOneClosedItem(t *testing.T) {
	session := core.MaterializedSessionEmpty("session-1")
	session.Execution = core.MaterializedExecutionStateIdle{}
	for _, word := range []string{"Grok ", "streams ", "one ", "word ", "at ", "a ", "time"} {
		projectionApplyObservation(t, &session, projectionUntaggedAgentChunk(word))
	}
	if len(session.Transcript) != 1 {
		t.Fatalf("transcript = %#v", session.Transcript)
	}
	body, ok := session.Transcript[0].Body.(core.TranscriptBodyAgent)
	if !ok || body.Streaming || core.MaterializedChunksText(body.Chunks) != "Grok streams one word at a time" {
		t.Fatalf("body = %#v", session.Transcript[0].Body)
	}
}

// Hard-won: 94d3f379: real Grok goal output without message IDs produced thousands of one-token transcript bubbles.
func TestIdleUntaggedThoughtChunksCoalesceIntoOneClosedItem(t *testing.T) {
	session := core.MaterializedSessionEmpty("session-1")
	session.Execution = core.MaterializedExecutionStateIdle{}
	for _, word := range []string{"thinking ", "in ", "small ", "pieces"} {
		projectionApplyObservation(t, &session, projectionUntaggedThoughtChunk(word))
	}
	if len(session.Transcript) != 1 {
		t.Fatalf("transcript = %#v", session.Transcript)
	}
	body, ok := session.Transcript[0].Body.(core.TranscriptBodyThought)
	if !ok || body.Streaming || core.MaterializedChunksText(body.Chunks) != "thinking in small pieces" {
		t.Fatalf("body = %#v", session.Transcript[0].Body)
	}
}

func TestBackwardRelayClockNeverRegressesTranscriptChangeTimes(t *testing.T) {
	session := core.MaterializedSessionEmpty("session-1")
	first := projectionEvent(t, &session, projectionAgentChunk("first", "answer-1"))
	first.RecordedAtMs = 1_000
	projectionRedigest(t, &first)
	projectionApply(t, &session, first)

	backward := projectionEvent(t, &session, projectionAgentChunk(" second", "answer-1"))
	backward.RecordedAtMs = 500
	projectionRedigest(t, &backward)
	projectionApply(t, &session, backward)
	if session.Transcript[0].LastChangedAtMs != 1_000 {
		t.Fatalf("last changed = %d", session.Transcript[0].LastChangedAtMs)
	}

	completion := projectionEvent(t, &session, projectionPromptCompleted("prompt-1", "end_turn"))
	completion.RecordedAtMs = 250
	projectionRedigest(t, &completion)
	projectionApply(t, &session, completion)
	if session.Transcript[0].LastChangedAtMs != 1_000 {
		t.Fatalf("last changed = %d", session.Transcript[0].LastChangedAtMs)
	}
	if activity := session.GetLastActivityAtMs(); activity == nil || *activity != 1_000 {
		t.Fatalf("last activity = %v", activity)
	}
	retired := projectionEvent(t, &session, core.RelayObservationFinishedKeysRetired{EventKeys: []string{core.SubagentReportKey("parent", "child", nil)}})
	retired.RecordedAtMs = 2_000
	projectionRedigest(t, &retired)
	projectionApply(t, &session, retired)
	if activity := session.GetLastActivityAtMs(); activity == nil || *activity != 1_000 {
		t.Fatalf("retirement changed last activity = %v", activity)
	}
}

func TestToolUpdateWithoutAnInitialCallIsIgnoredAndAdvancesTheFrontier(t *testing.T) {
	session := core.MaterializedSessionEmpty("session-1")
	title := "updated"
	relayEvent := projectionEvent(t, &session, projectionToolCallUpdate(schema.ToolCallUpdate{
		ToolCallID: "missing-tool",
		Title:      &title,
	}))

	projected, err := ProjectRelayEvent(&session, &relayEvent)
	if err != nil {
		t.Fatalf("a delayed pre-resume tool update is an observable no-op: %v", err)
	}
	if err := ApplyCommittedProjectionEvent(&session, &relayEvent, projected.Mutation); err != nil {
		t.Fatalf("the no-op still advances the committed relay frontier: %v", err)
	}

	if len(session.Transcript) != 0 || session.AppliedEventOrdinal != 1 {
		t.Fatalf("transcript %#v at %d", session.Transcript, session.AppliedEventOrdinal)
	}
}

func TestMetadataOnlyToolUpdateWithoutAnInitialCallIsIgnored(t *testing.T) {
	session := core.MaterializedSessionEmpty("session-1")
	relayEvent := projectionEvent(t, &session, projectionToolCallUpdate(schema.ToolCallUpdate{
		ToolCallID: "pre-resume-tool",
		Meta: jsonvalue.Object{{
			Key:   "terminal_output_delta",
			Value: jsonvalue.Object{{Key: "data", Value: "late output"}},
		}},
	}))

	projected, err := ProjectRelayEvent(&session, &relayEvent)
	if err != nil {
		t.Fatalf("private metadata cannot change the transcript projection: %v", err)
	}
	if err := ApplyCommittedProjectionEvent(&session, &relayEvent, projected.Mutation); err != nil {
		t.Fatalf("the no-op still advances the committed relay frontier: %v", err)
	}

	if len(session.Transcript) != 0 || session.AppliedEventOrdinal != 1 {
		t.Fatalf("transcript %#v at %d", session.Transcript, session.AppliedEventOrdinal)
	}
}

// Hard-won: c823ba502: ACP terminal metadata vanished instead of reaching persisted tool details.
func TestTerminalMetadataRetainsBoundedUnicodeOutputAcrossRestoreAndLateExit(t *testing.T) {
	session := core.MaterializedSessionEmpty("terminal-metadata")
	projectionApplyObservation(t, &session, projectionTerminalToolCall("call-1", "term-1"))
	update := func(session *core.MaterializedSession, meta jsonvalue.Object) {
		encoded := projectionRawJSON(t, jsonvalue.Object{
			{Key: "sessionUpdate", Value: "tool_call_update"},
			{Key: "toolCallId", Value: "call-1"},
			{Key: "_meta", Value: meta},
		})
		projectionApplyObservation(t, session, projectionUpdateJSON(t, string(encoded)))
	}
	// More than a pipe buffer and the retained-output budget, ending partway
	// through a multibyte character if the byte cap ignores UTF-8 boundaries.
	output := strings.Repeat("🦀", 1_048_577) + "\nfirst failure\n"
	update(&session, jsonvalue.Object{{Key: "terminal_output_delta", Value: jsonvalue.Object{
		{Key: "terminal_id", Value: "term-1"},
		{Key: "data", Value: output},
	}}})
	record := projectionAttachedTerminalOutputs(t, session.Transcript[0])[0]
	if !record.Truncated || record.Output.Len() > 4*1024*1024 || !strings.HasSuffix(output, record.Output.Text()) {
		t.Fatalf("record truncated %v, length %d", record.Truncated, record.Output.Len())
	}

	// A daemon rebuilds projection ownership solely from the serialized session.
	var restored core.MaterializedSession
	if err := json.Unmarshal([]byte(projectionJSONText(t, session)), &restored); err != nil {
		t.Fatal(err)
	}
	session = restored
	update(&session, jsonvalue.Object{{Key: "terminal_output_delta", Value: jsonvalue.Object{
		{Key: "terminal_id", Value: "term-1"},
		{Key: "data", Value: "late failure\n"},
	}}})
	update(&session, jsonvalue.Object{{Key: "terminal_exit", Value: jsonvalue.Object{
		{Key: "terminal_id", Value: "term-1"},
		{Key: "exit_code", Value: int64(128)},
		{Key: "signal", Value: nil},
	}}})
	record = projectionAttachedTerminalOutputs(t, session.Transcript[0])[0]
	if !strings.HasSuffix(record.Output.Text(), "first failure\nlate failure\n") {
		t.Fatal("late output was not appended")
	}
	if record.ExitCode == nil || *record.ExitCode != 128 || !record.Truncated {
		t.Fatalf("exit %v, truncated %v", record.ExitCode, record.Truncated)
	}

	// A final snapshot replaces earlier chunks rather than repeating them.
	update(&session, jsonvalue.Object{
		{Key: "terminal_output", Value: jsonvalue.Object{
			{Key: "terminal_id", Value: "term-1"},
			{Key: "data", Value: "complete failure\n"},
		}},
		{Key: "terminal_exit", Value: jsonvalue.Object{
			{Key: "terminal_id", Value: "term-1"},
			{Key: "exit_code", Value: nil},
			{Key: "signal", Value: "SIGTERM"},
		}},
	})
	record = projectionAttachedTerminalOutputs(t, session.Transcript[0])[0]
	if record.Output.Text() != "complete failure\n" || record.ExitCode != nil ||
		record.Signal == nil || *record.Signal != "SIGTERM" || record.Truncated {
		t.Fatalf("record = %q exit %v signal %v truncated %v", record.Output.Text(), record.ExitCode, record.Signal, record.Truncated)
	}
}

// Hard-won: #2068: Codex's exit_code -1 for a killed command dropped the whole terminal exit.
func TestTerminalExitKeepsItsOutputWhenTheExitCodeIsOutsideACPRange(t *testing.T) {
	session := core.MaterializedSessionEmpty("terminal-killed")
	projectionApplyObservation(t, &session, projectionTerminalToolCall("call-1", "term-1"))
	update := func(meta jsonvalue.Object) {
		encoded := projectionRawJSON(t, jsonvalue.Object{
			{Key: "sessionUpdate", Value: "tool_call_update"},
			{Key: "toolCallId", Value: "call-1"},
			{Key: "status", Value: "failed"},
			{Key: "_meta", Value: meta},
		})
		projectionApplyObservation(t, &session, projectionUpdateJSON(t, string(encoded)))
	}
	killed := func(terminalID string) jsonvalue.Object {
		return jsonvalue.Object{
			{Key: "terminal_id", Value: terminalID},
			{Key: "exit_code", Value: int64(-1)},
			{Key: "signal", Value: nil},
		}
	}
	update(jsonvalue.Object{{Key: "terminal_output", Value: jsonvalue.Object{
		{Key: "terminal_id", Value: "term-1"},
		{Key: "data", Value: "streamed\n"},
	}}})

	// The bridge's final snapshot arrives beside the kill and replaces the
	// streamed chunks; ACP's exit status has no form for -1.
	update(jsonvalue.Object{
		{Key: "terminal_output", Value: jsonvalue.Object{
			{Key: "terminal_id", Value: "term-1"},
			{Key: "data", Value: "snapshot\n"},
		}},
		{Key: "terminal_exit", Value: killed("term-1")},
	})
	// A kill with no output still names its terminal.
	update(jsonvalue.Object{{Key: "terminal_exit", Value: killed("term-2")}})

	records := projectionAttachedTerminalOutputs(t, session.Transcript[0])
	if len(records) != 2 {
		t.Fatalf("records = %#v", records)
	}
	if records[0].Output.Text() != "snapshot\n" || records[0].ExitCode != nil || records[0].Signal != nil {
		t.Fatalf("record = %q exit %v signal %v", records[0].Output.Text(), records[0].ExitCode, records[0].Signal)
	}
	if records[1].TerminalID != "term-2" || records[1].ExitCode != nil || records[1].Signal != nil {
		t.Fatalf("record = %#v", records[1])
	}
}

// Hard-won: 111f6dcd: Codex resent a revised tool call as a new item, changing identity and failing every recovery retry.
func TestResentToolCallKeepsIdentityAndReplacesTheCallPayload(t *testing.T) {
	session := core.MaterializedSessionEmpty("session-1")
	projectionApplyObservation(t, &session, projectionToolCall(schema.ToolCall{ToolCallID: "call-1", Title: "read file"}))
	created := *session.Transcript[0]
	if created.Position != 1 || created.CreatedAtMs != 100 {
		t.Fatalf("created = %#v", created)
	}

	resend := projectionEvent(t, &session, projectionToolCall(schema.ToolCall{
		ToolCallID: "call-1",
		Title:      "read file again",
		Status:     projectionStatus(schema.ToolCallStatusCompleted),
	}))
	projected, err := ProjectRelayEvent(&session, &resend)
	if err != nil {
		t.Fatal(err)
	}
	var item *core.TranscriptItem
	for _, change := range projected.Mutation.Transcript {
		if upsert, ok := change.(core.TranscriptMutationUpsert); ok && upsert.Item.StableID == "tool:call-1" {
			item = &upsert.Item
			break
		}
	}
	if item == nil {
		t.Fatal("the re-sent tool call upserts its existing item")
	}
	if item.Position != created.Position || item.CreatedAtMs != created.CreatedAtMs ||
		item.LastChangedAtMs != resend.RecordedAtMs ||
		!reflect.DeepEqual(item.LatestContentEventOrdinal, created.LatestContentEventOrdinal) {
		t.Fatalf("item = %#v, created = %#v", item, created)
	}
	if title := projectionCallMember(t, item, "title"); title != "read file again" {
		t.Fatalf("title = %#v", title)
	}

	if err := ApplyCommittedProjectionEvent(&session, &resend, projected.Mutation); err != nil {
		t.Fatalf("the merged item passes the projection integrity checks: %v", err)
	}
	if len(session.Transcript) != 1 || session.Transcript[0].Position != created.Position {
		t.Fatalf("transcript = %#v", session.Transcript)
	}
}

// Hard-won: 111f6dcd: a revised full call after an incremental update created a second transcript item.
func TestToolCallUpdateThenResentToolCallSurvivesTheProjection(t *testing.T) {
	session := core.MaterializedSessionEmpty("session-1")
	projectionApplyObservation(t, &session, projectionToolCall(schema.ToolCall{ToolCallID: "call-1", Title: "shell"}))
	projectionApplyObservation(t, &session, projectionToolCallUpdate(schema.ToolCallUpdate{
		ToolCallID: "call-1",
		Status:     projectionStatus(schema.ToolCallStatusCompleted),
		RawOutput:  json.RawMessage(`"preserved result"`),
	}))
	projectionApplyObservation(t, &session, projectionToolCall(schema.ToolCall{ToolCallID: "call-1", Title: "shell (retried)"}))

	if len(session.Transcript) != 1 {
		t.Fatalf("transcript = %#v", session.Transcript)
	}
	item := session.Transcript[0]
	if item.Position != 1 || item.CreatedAtMs != 100 || item.LastChangedAtMs != 300 {
		t.Fatalf("item = %#v", item)
	}
	if title := projectionCallMember(t, item, "title"); title != "shell (retried)" {
		t.Fatalf("title = %#v", title)
	}
	if status := item.Body.(core.TranscriptBodyTool).Call.TypedStatus(); status != acp.ToolCallStatusCompleted {
		t.Fatalf("status = %v", status)
	}
	if output := projectionCallMember(t, item, "rawOutput"); output != "preserved result" {
		t.Fatalf("rawOutput = %#v", output)
	}
}

func TestRealToolCallReplacesFallbackAndKeepsItsStartOrder(t *testing.T) {
	session := core.MaterializedSessionEmpty("session-1")
	projectionApplyObservation(t, &session, projectionFallbackTerminalTool("term-1", "cargo test"))
	projectionApplyObservation(t, &session, projectionTerminalToolCall("call-1", "term-1"))
	projectionApplyObservation(t, &session, projectionTerminalOutput("term-1"))

	if len(session.Transcript) != 1 {
		t.Fatalf("the fallback was consumed: %#v", session.Transcript)
	}
	item := session.Transcript[0]
	if item.StableID != "tool:call-1" || item.Position != 1 || len(projectionAttachedTerminalOutputs(t, item)) != 1 {
		t.Fatalf("item = %#v", item)
	}
}

func TestFallbackIsSuppressedWhenRealToolAlreadyClaimsTerminal(t *testing.T) {
	session := core.MaterializedSessionEmpty("session-1")
	projectionApplyObservation(t, &session, projectionTerminalToolCall("call-1", "term-1"))
	projectionApplyObservation(t, &session, projectionFallbackTerminalTool("term-1", "cargo test"))
	projectionApplyObservation(t, &session, projectionTerminalOutput("term-1"))

	if len(session.Transcript) != 1 || session.Transcript[0].StableID != "tool:call-1" ||
		len(projectionAttachedTerminalOutputs(t, session.Transcript[0])) != 1 {
		t.Fatalf("transcript = %#v", session.Transcript)
	}
}

func TestRawResultBeforeTerminalCloseClaimsTheFallback(t *testing.T) {
	session := core.MaterializedSessionEmpty("session-1")
	projectionApplyObservation(t, &session, projectionFallbackTerminalTool("term-1", "cargo test"))
	projectionApplyObservation(t, &session, projectionToolCall(schema.ToolCall{ToolCallID: "call-1", Title: "Execute `cargo test`"}))
	projectionApplyObservation(t, &session, projectionKimiRawToolUpdate(t, "call-1", "build finished\n"))
	projectionApplyObservation(t, &session, projectionTerminalOutput("term-1"))

	if len(session.Transcript) != 1 || session.Transcript[0].StableID != "tool:call-1" ||
		session.Transcript[0].Position != 2 || len(projectionAttachedTerminalOutputs(t, session.Transcript[0])) != 1 {
		t.Fatalf("transcript = %#v", session.Transcript)
	}
}

func TestRawResultAfterTerminalCloseClaimsTheFallback(t *testing.T) {
	session := core.MaterializedSessionEmpty("session-1")
	projectionApplyObservation(t, &session, projectionFallbackTerminalTool("term-1", "cargo test"))
	projectionApplyObservation(t, &session, projectionToolCall(schema.ToolCall{ToolCallID: "call-1", Title: "Execute `cargo test`"}))
	projectionApplyObservation(t, &session, projectionTerminalOutput("term-1"))
	projectionApplyObservation(t, &session, projectionKimiRawToolUpdate(t, "call-1", "build finished\n"))

	if len(session.Transcript) != 1 || session.Transcript[0].StableID != "tool:call-1" ||
		session.Transcript[0].Position != 2 || len(projectionAttachedTerminalOutputs(t, session.Transcript[0])) != 1 {
		t.Fatalf("transcript = %#v", session.Transcript)
	}
}

func TestLateFallbackClaimsOutputFromAFastTerminal(t *testing.T) {
	session := core.MaterializedSessionEmpty("session-1")
	projectionApplyObservation(t, &session, projectionTerminalOutput("term-1"))
	projectionApplyObservation(t, &session, projectionFallbackTerminalTool("term-1", "true"))

	if len(session.Transcript) != 1 || session.Transcript[0].StableID != "tool:hel-terminal:term-1" {
		t.Fatalf("transcript = %#v", session.Transcript)
	}
	body, ok := session.Transcript[0].Body.(core.TranscriptBodyTool)
	if !ok {
		t.Fatal("the parked output became a fallback tool")
	}
	call, err := decodeToolCall(body.Call)
	if err != nil {
		t.Fatal(err)
	}
	if call.Status == nil || *call.Status != schema.ToolCallStatusCompleted {
		t.Fatalf("status = %v", call.Status)
	}
}

func TestIndexedPageProjectionTracksTerminalAndToolReplacements(t *testing.T) {
	session := core.MaterializedSessionEmpty("session-1")
	index := NewProjectionIndex(&session)
	projectionApplyIndexedObservation(t, &session, index, projectionTerminalOutput("term-1"))
	projectionApplyIndexedObservation(t, &session, index, projectionTerminalToolCall("call-1", "term-1"))
	projectionApplyIndexedObservation(t, &session, index, projectionTerminalOutput("term-1"))

	if len(session.Transcript) != 1 || session.Transcript[0].StableID != "tool:call-1" {
		t.Fatalf("parked output was consumed: %#v", session.Transcript)
	}
	outputs := projectionAttachedTerminalOutputs(t, session.Transcript[0])
	if len(outputs) != 1 || outputs[0].TerminalID != "term-1" {
		t.Fatalf("outputs = %#v", outputs)
	}
}

func TestTerminalOutputBeforeTheToolCallAttachesWhenTheCallArrives(t *testing.T) {
	session := core.MaterializedSessionEmpty("session-1")
	projectionApplyObservation(t, &session, projectionTerminalOutput("term-1"))

	// Output nobody refers to yet is parked in its own item rather than
	// dropped, so a terminal a call never names still reaches the reader.
	if len(session.Transcript) != 1 || session.Transcript[0].StableID != "terminal:term-1" {
		t.Fatalf("transcript = %#v", session.Transcript)
	}
	if body, ok := session.Transcript[0].Body.(core.TranscriptBodyTerminalOutput); !ok || body.Record.TerminalID != "term-1" {
		t.Fatalf("body = %#v", session.Transcript[0].Body)
	}

	projectionApplyObservation(t, &session, projectionTerminalToolCall("call-1", "term-1"))

	if len(session.Transcript) != 1 {
		t.Fatalf("the tool call consumes the parked item: %#v", session.Transcript)
	}
	if session.Transcript[0].StableID != "tool:call-1" {
		t.Fatalf("stable id = %q", session.Transcript[0].StableID)
	}
	outputs := projectionAttachedTerminalOutputs(t, session.Transcript[0])
	if len(outputs) != 1 || outputs[0].Output.Text() != "build finished\n" {
		t.Fatalf("outputs = %#v", outputs)
	}

	// Both orderings converge on the same tool body.
	reversed := core.MaterializedSessionEmpty("session-1")
	projectionApplyObservation(t, &reversed, projectionTerminalToolCall("call-1", "term-1"))
	projectionApplyObservation(t, &reversed, projectionTerminalOutput("term-1"))
	projectionAssertJSONEqual(t, projectionAttachedTerminalOutputs(t, reversed.Transcript[0]), outputs,
		"output arriving before or after the call must read the same")
	if reversed.Transcript[0].LastChangedAtMs != 200 {
		t.Fatalf("last changed = %d", reversed.Transcript[0].LastChangedAtMs)
	}
}

func TestMismatchedRawResultDoesNotHideAGenuineOrphanFailure(t *testing.T) {
	session := core.MaterializedSessionEmpty("session-1")
	projectionApplyObservation(t, &session, projectionToolCall(schema.ToolCall{ToolCallID: "call-1", Title: "Execute"}))
	exitCode := uint32(1)
	projectionApplyObservation(t, &session, core.RelayObservationTerminalOutput{
		TerminalID: "term-1",
		Output:     "orphan failure\n",
		ExitCode:   &exitCode,
	})
	projectionApplyObservation(t, &session, projectionToolCallUpdate(schema.ToolCallUpdate{
		ToolCallID: "call-1",
		Status:     projectionStatus(schema.ToolCallStatusCompleted),
		RawOutput: projectionRawJSON(t, jsonvalue.Object{
			{Key: "output", Value: projectionBytes("different output")},
			{Key: "exit_code", Value: int64(1)},
		}),
	}))

	if len(session.Transcript) != 2 {
		t.Fatalf("transcript = %#v", session.Transcript)
	}
	if !slices.ContainsFunc(session.Transcript, func(item *core.TranscriptItem) bool {
		body, ok := item.Body.(core.TranscriptBodyTerminalOutput)
		return ok && body.Record.Output.Text() == "orphan failure\n"
	}) {
		t.Fatalf("the orphan failure is hidden: %#v", session.Transcript)
	}
}

func TestIdenticalOrphanResultsAreNotAssignedArbitrarily(t *testing.T) {
	const output = "same output\n"
	session := core.MaterializedSessionEmpty("session-1")
	projectionApplyObservation(t, &session, projectionToolCall(schema.ToolCall{ToolCallID: "call-1", Title: "Execute"}))
	for _, terminalID := range []string{"term-1", "term-2"} {
		exitCode := uint32(1)
		projectionApplyObservation(t, &session, core.RelayObservationTerminalOutput{
			TerminalID: terminalID,
			Output:     output,
			ExitCode:   &exitCode,
		})
	}
	projectionApplyObservation(t, &session, projectionToolCallUpdate(schema.ToolCallUpdate{
		ToolCallID: "call-1",
		Status:     projectionStatus(schema.ToolCallStatusCompleted),
		RawOutput: projectionRawJSON(t, jsonvalue.Object{
			{Key: "output", Value: projectionBytes(output)},
			{Key: "exit_code", Value: int64(1)},
		}),
	}))

	parked := 0
	for _, item := range session.Transcript {
		if _, ok := item.Body.(core.TranscriptBodyTerminalOutput); ok {
			parked++
		}
	}
	if parked != 2 {
		t.Fatalf("identical concurrent results need an explicit reference: %d parked", parked)
	}
	if outputs := projectionAttachedTerminalOutputs(t, session.Transcript[0]); len(outputs) != 0 {
		t.Fatalf("outputs = %#v", outputs)
	}
}

func TestWholesaleToolCallUpdateKeepsTheAttachedTerminalOutput(t *testing.T) {
	session := core.MaterializedSessionEmpty("session-1")
	projectionApplyObservation(t, &session, projectionTerminalToolCall("call-1", "term-1"))
	projectionApplyObservation(t, &session, projectionTerminalOutput("term-1"))
	// ToolCall::update replaces content wholesale, which is why the output
	// lives beside the call rather than inside it.
	projectionApplyObservation(t, &session, projectionToolCallUpdate(schema.ToolCallUpdate{
		ToolCallID: "call-1",
		Status:     projectionStatus(schema.ToolCallStatusCompleted),
		Content: []schema.ToolCallContent{{
			Kind:     schema.ToolCallContentKindTerminal,
			Terminal: &schema.Terminal{TerminalID: "term-1"},
		}},
	}))

	if len(session.Transcript) != 1 {
		t.Fatalf("transcript = %#v", session.Transcript)
	}
	outputs := projectionAttachedTerminalOutputs(t, session.Transcript[0])
	if len(outputs) != 1 || outputs[0].Output.Text() != "build finished\n" {
		t.Fatalf("outputs = %#v", outputs)
	}
	if status := projectionCallMember(t, session.Transcript[0], "status"); status != "completed" {
		t.Fatalf("status = %#v", status)
	}
}

// Grok Build names the terminal on a mid-flight update and then replaces
// content wholesale with plain text before the terminal is reaped, so the
// close event arrives with nothing in the call pointing at it.
// Hard-won: b364ed85: live Grok updates dropped a prior terminal reference before its output arrived.
func TestAToolCallThatDroppedItsTerminalReferenceStillAttachesTheOutput(t *testing.T) {
	session := core.MaterializedSessionEmpty("session-1")
	projectionApplyObservation(t, &session, projectionTerminalToolCall("call-1", "term-1"))
	projectionApplyObservation(t, &session, projectionToolCallUpdate(schema.ToolCallUpdate{
		ToolCallID: "call-1",
		Status:     projectionStatus(schema.ToolCallStatusCompleted),
		Content: []schema.ToolCallContent{{
			Kind:    schema.ToolCallContentKindContent,
			Content: &schema.Content{Content: textBlock("ran the build")},
		}},
	}))
	projectionApplyObservation(t, &session, projectionTerminalOutput("term-1"))

	if len(session.Transcript) != 1 {
		t.Fatalf("the output attaches instead of parking in its own item: %#v", session.Transcript)
	}
	if session.Transcript[0].StableID != "tool:call-1" {
		t.Fatalf("stable id = %q", session.Transcript[0].StableID)
	}
	outputs := projectionAttachedTerminalOutputs(t, session.Transcript[0])
	if len(outputs) != 1 || outputs[0].Output.Text() != "build finished\n" {
		t.Fatalf("outputs = %#v", outputs)
	}
	body := session.Transcript[0].Body.(core.TranscriptBodyTool)
	if !reflect.DeepEqual(body.TerminalRefs, []string{"term-1"}) {
		t.Fatalf("terminal refs = %v", body.TerminalRefs)
	}
	if len(body.Call.TerminalIDs()) != 0 {
		t.Fatalf("the final call really did drop the reference: %v", body.Call.TerminalIDs())
	}
}

func TestSessionInfoUpdateCapsLargeTitlesInThePublishedProjection(t *testing.T) {
	session := core.MaterializedSessionEmpty("session-1")
	projectionApplyObservation(t, &session, projectionUpdate(schema.SessionUpdate{
		Kind: schema.SessionUpdateKindSessionInfoUpdate,
		SessionInfoUpdate: &schema.SessionInfoUpdate{
			Title: schema.Nullable[string]{Set: true, Value: strings.Repeat("word ", 20_000)},
		},
	}))

	expected := strings.Repeat("word ", 50) + "word…"
	if session.SessionTitle == nil || *session.SessionTitle != expected {
		t.Fatalf("title = %v", session.SessionTitle)
	}
	if title, ok := session.ResolvedTitle(); !ok || title != expected {
		t.Fatalf("resolved title = %q", title)
	}
	if size := len(projectionJSONText(t, session)); size >= 10_000 {
		t.Fatalf("serialized session is %d bytes", size)
	}
}

func TestSessionInfoUpdateWithoutTitlePreservesTheProvisionalTitle(t *testing.T) {
	session := core.MaterializedSessionEmpty("session-1")
	projectionApplyObservation(t, &session, projectionQueued("prompt-1", projectionPrompt("first prompt"), 100))

	projectionApplyObservation(t, &session, projectionUpdate(schema.SessionUpdate{
		Kind: schema.SessionUpdateKindSessionInfoUpdate,
		SessionInfoUpdate: &schema.SessionInfoUpdate{
			UpdatedAt: schema.Nullable[string]{Set: true, Value: "2026-08-31T12:00:00Z"},
		},
	}))

	if session.SessionTitle == nil || *session.SessionTitle != "first prompt" {
		t.Fatalf("title = %v", session.SessionTitle)
	}
}

func TestExplicitSessionTitleClearRestoresThePromptFallback(t *testing.T) {
	session := core.MaterializedSessionEmpty("session-1")
	projectionApplyObservation(t, &session, projectionQueued("prompt-1", projectionPrompt("first prompt"), 100))

	projectionApplyObservation(t, &session, projectionUpdate(schema.SessionUpdate{
		Kind: schema.SessionUpdateKindSessionInfoUpdate,
		SessionInfoUpdate: &schema.SessionInfoUpdate{
			Title: schema.Nullable[string]{Set: true, Null: true},
		},
	}))

	if session.SessionTitle != nil {
		t.Fatalf("title = %q", *session.SessionTitle)
	}
	if title, ok := session.ResolvedTitle(); !ok || title != "first prompt" {
		t.Fatalf("resolved title = %q", title)
	}
}

func projectionQueuedEntry(commandID, text string, queuedAtMs int64) core.MaterializedQueuedPrompt {
	return core.MaterializedQueuedPrompt{
		CommandID:  commandID,
		Kind:       core.QueuedCommandKindPrompt{},
		Content:    []any{json.RawMessage(`{"type":"text","text":"` + text + `"}`)},
		QueuedAtMs: queuedAtMs,
	}
}

func TestQueueChangesProjectOnlyFromTheirCompletionEvents(t *testing.T) {
	session := core.MaterializedSessionEmpty("session-1")
	session.QueuedPrompts = append(session.QueuedPrompts, projectionQueuedEntry("queued-1", "later", 10))

	projectionApplyObservation(t, &session, projectionQueued("remove-1", core.RelayCommandRemoveQueuedPrompt{QueuedCommandID: "queued-1"}, 100))
	if len(session.QueuedPrompts) != 1 {
		t.Fatalf("queue = %#v", session.QueuedPrompts)
	}

	projectionApplyObservation(t, &session, core.RelayObservationCommandCompleted{
		CommandID: "remove-1",
		Outcome:   core.RelayCommandOutcomeQueueChanged{RemovedCommandIds: []string{"queued-1"}},
	})
	if len(session.QueuedPrompts) != 0 {
		t.Fatalf("queue = %#v", session.QueuedPrompts)
	}

	session.QueuedPrompts = append(session.QueuedPrompts,
		projectionQueuedEntry("queued-2", "two", 20),
		projectionQueuedEntry("queued-3", "three", 30))
	projectionApplyObservation(t, &session, projectionQueued("clear-1", core.RelayCommandClearQueuedPrompts{}, 200))
	if len(session.QueuedPrompts) != 2 {
		t.Fatalf("queue = %#v", session.QueuedPrompts)
	}

	projectionApplyObservation(t, &session, core.RelayObservationCommandCompleted{
		CommandID: "clear-1",
		Outcome:   core.RelayCommandOutcomeQueueChanged{RemovedCommandIds: []string{"queued-2", "queued-3"}},
	})
	if len(session.QueuedPrompts) != 0 {
		t.Fatalf("queue = %#v", session.QueuedPrompts)
	}
}

// A configuration change removed from the queue never applies, so its waiter
// reads a rejection row from api_config_results. Without the row the waiter
// polls until its 60 second deadline (#3095).

func projectionQueuedConfigurations() map[string]core.RelayCommand {
	return map[string]core.RelayCommand{
		"set-config":   core.RelayCommandSetConfig{Key: "model", Value: "gpt-9"},
		"set-mode":     core.RelayCommandSetSessionMode{ModeID: "plan"},
		"restore-mode": core.RelayCommandRestoreExecutionMode{},
	}
}

func projectionQueueIDs(session *core.MaterializedSession) []string {
	ids := []string{}
	for _, queued := range session.QueuedPrompts {
		ids = append(ids, queued.CommandID)
	}
	return ids
}

func projectionQueueChanged(removed ...string) core.RelayObservationCommandCompleted {
	return core.RelayObservationCommandCompleted{
		CommandID: "remove",
		Outcome:   core.RelayCommandOutcomeQueueChanged{RemovedCommandIds: removed},
	}
}

func projectionConfigRemoved(ids ...string) []core.MaterializedConfigResult {
	reason := "the queued configuration change was removed"
	results := []core.MaterializedConfigResult{}
	for _, id := range ids {
		results = append(results, core.MaterializedConfigResult{ConfigID: id, Value: &reason, Words: &queuedConfigurationRemoved})
	}
	return results
}

func TestRemovingAQueuedConfigurationChangeRejectsOnlyThatChange(t *testing.T) {
	for name, command := range projectionQueuedConfigurations() {
		t.Run(name, func(t *testing.T) {
			session := core.MaterializedSessionEmpty("remove-config")
			projectionApplyObservation(t, &session, projectionQueued("keep-prompt", projectionPrompt("keep"), 10))
			projectionApplyObservation(t, &session, projectionQueued("removed-config", command, 11))
			projectionApplyObservation(t, &session, projectionQueued("remove-prompt", projectionPrompt("remove"), 12))
			projectionApplyObservation(t, &session, projectionQueued("keep-config", core.RelayCommandSetConfig{Key: "effort", Value: "high"}, 13))
			projectionApplyObservation(t, &session, projectionQueued("remove", core.RelayCommandRemoveQueuedPrompt{QueuedCommandID: "removed-config"}, 14))

			mutation := projectionApply(t, &session, projectionEvent(t, &session, projectionQueueChanged("removed-config")))
			if want := projectionConfigRemoved("removed-config"); !reflect.DeepEqual(mutation.ConfigResults, want) {
				t.Fatalf("config results = %#v, want %#v", mutation.ConfigResults, want)
			}
			if got, want := projectionQueueIDs(&session), []string{"keep-prompt", "remove-prompt", "keep-config"}; !slices.Equal(got, want) {
				t.Fatalf("queue = %v, want %v", got, want)
			}

			// Removing a queued prompt leaves the other entries' waiters alone.
			mutation = projectionApply(t, &session, projectionEvent(t, &session, projectionQueueChanged("remove-prompt")))
			if len(mutation.ConfigResults) != 0 {
				t.Fatalf("removing a prompt wrote config results %#v", mutation.ConfigResults)
			}
		})
	}
}

func TestClearingTheQueueRejectsEveryQueuedConfigurationChangeInQueueOrder(t *testing.T) {
	events := func() ([]core.MaterializedConfigResult, []string) {
		session := core.MaterializedSessionEmpty("clear-config")
		configurations := projectionQueuedConfigurations()
		projectionApplyObservation(t, &session, projectionQueued("prompt-a", projectionPrompt("a"), 10))
		projectionApplyObservation(t, &session, projectionQueued("set-config", configurations["set-config"], 11))
		projectionApplyObservation(t, &session, projectionQueued("prompt-b", projectionPrompt("b"), 12))
		projectionApplyObservation(t, &session, projectionQueued("set-mode", configurations["set-mode"], 13))
		projectionApplyObservation(t, &session, projectionQueued("restore-mode", configurations["restore-mode"], 14))
		projectionApplyObservation(t, &session, projectionQueued("remove", core.RelayCommandClearQueuedPrompts{}, 15))
		// The worker names the removed commands in its own order; a
		// replayed projection must not depend on it.
		mutation := projectionApply(t, &session, projectionEvent(t, &session, projectionQueueChanged("restore-mode", "prompt-b", "set-config", "prompt-a", "set-mode")))
		return mutation.ConfigResults, projectionQueueIDs(&session)
	}
	results, queue := events()
	if want := projectionConfigRemoved("set-config", "set-mode", "restore-mode"); !reflect.DeepEqual(results, want) {
		t.Fatalf("config results = %#v, want %#v", results, want)
	}
	if len(queue) != 0 {
		t.Fatalf("queue = %v", queue)
	}
	replayed, _ := events()
	if !reflect.DeepEqual(replayed, results) {
		t.Fatalf("replayed config results = %#v, want %#v", replayed, results)
	}
}

func TestAQueueChangeNamingAnAppliedConfigurationChangeKeepsItsResult(t *testing.T) {
	session := core.MaterializedSessionEmpty("applied-config")
	projectionApplyObservation(t, &session, projectionQueued("applied", core.RelayCommandSetConfig{Key: "model", Value: "gpt-9"}, 10))
	projectionApplyObservation(t, &session, projectionStarted("applied", 11))
	mutation := projectionApply(t, &session, projectionEvent(t, &session, core.RelayObservationCommandCompleted{
		CommandID: "applied",
		Outcome:   core.RelayCommandOutcomeConfigured{},
	}))
	if want := []core.MaterializedConfigResult{{ConfigID: "applied"}}; !reflect.DeepEqual(mutation.ConfigResults, want) {
		t.Fatalf("config results = %#v, want %#v", mutation.ConfigResults, want)
	}

	// A late or stale removal names a command that left the queue, and one
	// that never was in it.
	mutation = projectionApply(t, &session, projectionEvent(t, &session, projectionQueueChanged("applied", "unknown")))
	if len(mutation.ConfigResults) != 0 {
		t.Fatalf("a queue change overwrote the applied result: %#v", mutation.ConfigResults)
	}
}

func TestASessionModeChangeResultIsReportedToItsWaiter(t *testing.T) {
	kind := core.RelayCommandKindSetSessionMode
	refused := "mode refused"
	for name, test := range map[string]struct {
		observation core.RelayObservation
		result      *string
	}{
		"set":         {core.RelayObservationCommandCompleted{Command: &kind, CommandID: "set-mode", Outcome: core.RelayCommandOutcomeSessionModeSet{}}, nil},
		"rejected":    {core.RelayObservationCommandRejected{CommandID: "set-mode", Command: kind, Message: refused}, &refused},
		"interrupted": {core.RelayObservationCommandInterrupted{CommandID: "set-mode", Command: kind, Message: refused}, &refused},
	} {
		t.Run(name, func(t *testing.T) {
			session := core.MaterializedSessionEmpty("mode-result")
			projectionApplyObservation(t, &session, projectionQueued("set-mode", core.RelayCommandSetSessionMode{ModeID: "plan"}, 10))
			mutation := projectionApply(t, &session, projectionEvent(t, &session, test.observation))
			if want := []core.MaterializedConfigResult{{ConfigID: "set-mode", Value: test.result}}; !reflect.DeepEqual(mutation.ConfigResults, want) {
				t.Fatalf("config results = %#v, want %#v", mutation.ConfigResults, want)
			}
		})
	}
}

func TestRejectedCloseRollsClosingProjectionBackToIdle(t *testing.T) {
	session := core.MaterializedSessionEmpty("session-1")
	projectionApplyObservation(t, &session, projectionQueued("close-1", core.RelayCommandClose{
		BarrierCommandID: "barrier-1",
		Expected:         core.RelayCursor{Ordinal: 0, Digest: strings.Repeat("0", 64)},
	}, 100))
	if _, closing := session.Execution.(core.MaterializedExecutionStateClosing); !closing {
		t.Fatalf("execution = %#v", session.Execution)
	}

	projectionApplyObservation(t, &session, core.RelayObservationCommandRejected{
		CommandID: "close-1",
		Command:   core.RelayCommandKindClose,
		Message:   "ACP close failed",
	})
	if !projectionIsIdle(&session) {
		t.Fatalf("execution = %#v", session.Execution)
	}
}

// Hard-won: 0d9df1dd: rejected command notices exposed internal command IDs in the conversation.
func TestARejectedCommandNoticeDoesNotShowTheCommandID(t *testing.T) {
	session := core.MaterializedSessionEmpty("session-1")
	projectionApplyObservation(t, &session, core.RelayObservationCommandRejected{
		CommandID: "set-config-0123abcd",
		Command:   core.RelayCommandKindSetConfig,
		Message:   `"gpt-9" is not an available model value`,
	})
	var notices []string
	for _, item := range session.Transcript {
		if text, ok := projectionSystemText(item); ok {
			notices = append(notices, text)
		}
	}
	if !reflect.DeepEqual(notices, []string{`"gpt-9" is not an available model value`}) {
		t.Fatalf("notices = %q", notices)
	}
}

func TestStaleInterruptExplainsTheHandoffInTheConversation(t *testing.T) {
	for _, message := range []string{core.InterruptTurnChanged, core.InterruptPromptTurnChanged} {
		session := core.MaterializedSessionEmpty("stale-stop")
		projectionApplyObservation(t, &session, core.RelayObservationCommandRejected{
			CommandID: "old-stop", Command: core.RelayCommandKindCancelTurn, Message: message,
		})
		if len(session.Transcript) != 1 {
			t.Fatalf("expected one notice, got %v", session.Transcript)
		}
		line, ok := session.Transcript[0].Body.(core.TranscriptBodySystem)
		if !ok || line.Text != message || line.Words == nil || line.Words.In(l10n.For("fr")) == line.Text {
			t.Fatalf("expected a translated interrupt notice, got %+v", line)
		}
	}
}

func TestControlCommandOutcomesDoNotEndAnActivePrompt(t *testing.T) {
	session := core.MaterializedSessionEmpty("session-1")
	session.AppliedEventOrdinal = 2
	session.AppliedEventDigest = strings.Repeat("a", 64)
	session.Execution = core.MaterializedExecutionStateRunning{StartedAtMs: 100}
	session.Transcript = append(session.Transcript, &core.TranscriptItem{
		StableID:                  "agent:answer-1",
		Position:                  2,
		LatestContentEventOrdinal: uint64Pointer(2),
		CreatedAtMs:               200,
		LastChangedAtMs:           200,
		Body: core.TranscriptBodyAgent{
			Chunks:    []json.RawMessage{json.RawMessage(`{"content":{"type":"text","text":"working"}}`)},
			Streaming: true,
		},
	})
	streaming := func() bool {
		body, ok := session.Transcript[0].Body.(core.TranscriptBodyAgent)
		return ok && body.Streaming
	}

	projectionApplyObservation(t, &session, core.RelayObservationCommandCompleted{
		CommandID: "config-1",
		Outcome:   core.RelayCommandOutcomeConfigured{},
	})
	if !projectionIsRunning(&session) || !streaming() {
		t.Fatalf("a configuration outcome ended the prompt: %#v", session.Execution)
	}

	projectionApplyObservation(t, &session, core.RelayObservationCommandRejected{
		CommandID: "cancel-1",
		Command:   core.RelayCommandKindCancel,
		Message:   "not cancellable",
	})
	if !projectionIsRunning(&session) || !streaming() {
		t.Fatalf("a rejected cancel ended the prompt: %#v", session.Execution)
	}
}

// Hard-won: ff088d42: a real 15,000-chunk DeepSeek thought caused quadratic projection work and multi-gigabyte RSS.
func TestStreamedTextForOneMessageIDBecomesASingleChunk(t *testing.T) {
	session := core.MaterializedSessionEmpty("session-1")
	session.Execution = core.MaterializedExecutionStateRunning{StartedAtMs: 1}
	for _, token := range []string{"think", "ing ", "it ", "through"} {
		projectionApplyObservation(t, &session, projectionThoughtChunk(token, "msg-1"))
	}
	for _, token := range []string{"here ", "is ", "the ", "answer"} {
		projectionApplyObservation(t, &session, projectionAgentChunk(token, "msg-1"))
	}

	thought := projectionFindItem(&session, "thought:msg-1")
	if thought == nil {
		t.Fatal("thought recorded")
	}
	thoughtBody, ok := thought.Body.(core.TranscriptBodyThought)
	if !ok {
		t.Fatalf("expected a thought body: %#v", thought.Body)
	}
	if len(thoughtBody.Chunks) != 1 || core.MaterializedChunksText(thoughtBody.Chunks) != "thinking it through" {
		t.Fatalf("chunks: %s", thoughtBody.Chunks)
	}

	agent := projectionFindItem(&session, "agent:msg-1")
	if agent == nil {
		t.Fatal("agent message recorded")
	}
	agentBody, ok := agent.Body.(core.TranscriptBodyAgent)
	if !ok {
		t.Fatalf("expected an agent body: %#v", agent.Body)
	}
	if len(agentBody.Chunks) != 1 || core.MaterializedChunksText(agentBody.Chunks) != "here is the answer" {
		t.Fatalf("chunks: %s", agentBody.Chunks)
	}
}

func TestClearPreservesHistoryAndAddsOneDurableContextBoundary(t *testing.T) {
	session := core.MaterializedSessionEmpty("session")
	projectionApplyObservation(t, &session, core.RelayObservationWarning{Message: "earlier history"})
	previous := projectionJSONText(t, session.Transcript[0])
	projectionApplyObservation(t, &session, projectionQueued("clear-request", core.RelayCommandClearContext{}, 200))
	if !projectionIsRunning(&session) {
		t.Fatalf("execution = %#v", session.Execution)
	}
	complete := projectionEvent(t, &session, core.RelayObservationCommandCompleted{
		CommandID: "clear-request",
		Outcome:   core.RelayCommandOutcomeContextCleared{NativeSessionID: "new"},
	})
	projectionApply(t, &session, complete)
	if !projectionIsIdle(&session) {
		t.Fatalf("execution = %#v", session.Execution)
	}
	if got := projectionJSONText(t, session.Transcript[0]); got != previous {
		t.Fatalf("history changed: %s", got)
	}
	boundaries := func() int {
		count := 0
		for _, item := range session.Transcript {
			if core.IsContextBoundary(item.StableID) {
				count++
			}
		}
		return count
	}
	if boundaries() != 1 {
		t.Fatalf("boundaries = %d", boundaries())
	}
	if session.LastTurnOutcome != nil {
		t.Fatal("the clear kept the last turn outcome")
	}
	// The projection refuses duplicate ordinals; command retry deduplication
	// happens in the durable relay before a second event can be emitted.
	if _, err := ProjectRelayEvent(&session, &complete); err == nil {
		t.Fatal("a duplicate ordinal projected")
	}
	if boundaries() != 1 {
		t.Fatalf("boundaries = %d", boundaries())
	}
}

// A notice the relay journal holds with its words becomes a system line that
// keeps them, so each reader words it; one without words stays plain text.
func TestARecordedNoticeBecomesASystemLineThatKeepsItsWords(t *testing.T) {
	session := core.MaterializedSessionEmpty("notice-words")
	words := l10n.Msg("Settings")
	projectionApplyObservation(t, &session, core.RelayObservationNotice{Message: words.English(), Words: &words})
	projectionApplyObservation(t, &session, core.RelayObservationNotice{Message: "Written without words"})
	var lines []core.TranscriptBodySystem
	for _, item := range session.Transcript {
		if body, ok := item.Body.(core.TranscriptBodySystem); ok {
			lines = append(lines, body)
		}
	}
	if len(lines) != 2 {
		t.Fatalf("the transcript holds %d system lines, want 2: %+v", len(lines), lines)
	}
	if lines[0].Text != "Settings" || lines[0].Words == nil || lines[0].Words.In(l10n.For("fr")) != "Paramètres" {
		t.Errorf("the recorded line is %+v, want its English text and its words", lines[0])
	}
	if lines[1].Text != "Written without words" || lines[1].Words != nil {
		t.Errorf("the plain line is %+v, want English text only", lines[1])
	}
}

// The reply to a question keeps the words the worker recorded, through an
// archive too. What agents and the guardian read of it stays English. Every
// other user row has none: the session's worker packs its archive, and an older
// one refuses a field it does not know there.
func TestAnAnsweredQuestionBecomesAUserRowThatKeepsItsWords(t *testing.T) {
	session := core.MaterializedSessionEmpty("reply-words")
	words := l10n.Msg("%s\n\n%s", l10n.Msg("Settings"), l10n.MsgC("question reply", "Skipped"))
	reply := words.English()
	projectionApplyObservation(t, &session, core.RelayObservationElicitationResolved{ElicitationID: "q-1", Action: "decline", Reply: &reply, Words: &words})
	projectionApplyObservation(t, &session, core.RelayObservationElicitationResolved{ElicitationID: "q-2", Action: "decline", Reply: &reply})
	if len(session.Transcript) != 2 {
		t.Fatalf("the transcript holds %d rows, want 2", len(session.Transcript))
	}
	for index, item := range session.Transcript {
		canonical := canonicalItemShared(item)
		restored := MaterializedTranscriptItemFromCanonical(&canonical)
		for _, row := range []*core.TranscriptItem{item, &restored} {
			body, ok := row.Body.(core.TranscriptBodyUser)
			if !ok || TranscriptItemText(row) != "Settings\n\nSkipped" {
				t.Fatalf("row %d reads %q, want the English reply of the user", index, TranscriptItemText(row))
			}
			if index == 1 {
				if body.Words != nil {
					t.Errorf("a reply recorded without words holds %+v", body.Words)
				}
				continue
			}
			if body.Words == nil || body.Words.In(l10n.For("fr")) != "Paramètres\n\nIgnoré" {
				t.Errorf("the reply holds the words %+v", body.Words)
			}
		}
	}
	session.Transcript = append(session.Transcript, &core.TranscriptItem{StableID: "agent:1", Position: 9, Body: core.TranscriptBodyAgent{
		Chunks: []json.RawMessage{json.RawMessage(`{"content":{"type":"text","text":"Skipping it."}}`)},
	}})
	evidence, err := Evidence(&session)
	if err != nil {
		t.Fatal(err)
	}
	if said := projectionJSONText(t, evidence); strings.Count(said, "Skipped") != 2 || strings.Contains(said, "question reply") {
		t.Errorf("the authorization evidence is %s, want the English reply alone", said)
	}
}

// The lines the projection writes itself from what the worker observed carry
// their words too, so a warning reads in each reader's language while the
// English text beside it stays what an older reader and the log show.
func TestAWarningTheWorkerObservedBecomesASystemLineWordedForEachReader(t *testing.T) {
	french := l10n.For("fr")
	restarted := l10n.Msg("worker restarted while the ACP command was in flight; it was not replayed")
	interrupted := func(message string, words *l10n.Message) core.RelayObservationCommandInterrupted {
		return core.RelayObservationCommandInterrupted{CommandID: "prompt-1", Command: core.RelayCommandKindPrompt, Message: message, Words: words}
	}
	for _, test := range []struct {
		observed                core.RelayObservation
		wantEnglish, wantFrench string
	}{
		{core.RelayObservationWarning{Message: "disk is nearly full"},
			"warning: disk is nearly full", "avertissement : disk is nearly full"},
		{core.RelayWarningOf(l10n.Msg("prompt failed: %s", "Internal error")),
			"warning: prompt failed: Internal error", "avertissement : le prompt a échoué : Internal error"},
		{interrupted("bridge failed", nil),
			"Work interrupted: bridge failed", "Travail interrompu : bridge failed"},
		{interrupted(restarted.English(), &restarted),
			"Work interrupted: " + restarted.English(), "Travail interrompu : " + restarted.In(french)},
	} {
		session := core.MaterializedSessionEmpty("warning-words")
		projectionStartPromptAndQueueASteer(t, &session)
		projectionApplyObservation(t, &session, test.observed)
		var line core.TranscriptBodySystem
		for _, item := range session.Transcript {
			if body, ok := item.Body.(core.TranscriptBodySystem); ok {
				line = body
			}
		}
		if line.Text != test.wantEnglish || line.Words == nil || line.Words.In(french) != test.wantFrench {
			t.Errorf("the line is %+v, want %q and words that say %q", line, test.wantEnglish, test.wantFrench)
		}
		if failure, ok := test.observed.(core.RelayObservationCommandInterrupted); ok && session.LastTurnOutcome.Words != failure.Words {
			t.Errorf("the turn's outcome has the words %v, want %v", session.LastTurnOutcome.Words, failure.Words)
		}
	}
	stalled := l10n.Msg("mj stopped waiting for the harness")
	session := core.MaterializedSessionEmpty("turn-words")
	projectionStartPromptAndQueueASteer(t, &session)
	projectionApplyObservation(t, &session, core.RelayObservationCommandCompleted{CommandID: "prompt-1", Outcome: core.RelayCommandOutcomePrompt{
		StopReason: "TurnStalled", Diagnostic: &core.TurnDiagnostic{Message: stalled.English()}, DiagnosticWords: &stalled}})
	if diagnostic := session.LastTurnOutcome.DiagnosticIn(french); diagnostic.Message != stalled.In(french) || diagnostic.Message == stalled.English() {
		t.Errorf("the turn's diagnostic reads in French %q", diagnostic.Message)
	}
}

// A shell command's line changes state by replacing an argument of its stored
// message, so a reworded or translated status cannot stop the change, and a
// line stored by a build that recorded no words still changes in its English.
func TestAUserShellLineChangesStatusThroughItsStoredWordsNotItsText(t *testing.T) {
	french := l10n.For("fr")
	stored, err := json.Marshal(core.TranscriptItem{StableID: "shell", Position: 1,
		Body: userShellBody("make test", userShellQueued(), "out\n", "", true, false)})
	if err != nil {
		t.Fatal(err)
	}
	var item core.TranscriptItem
	if err := json.Unmarshal(stored, &item); err != nil {
		t.Fatal(err)
	}
	queued := item.Body.(core.TranscriptBodySystem)
	wantQueued := "Shell · queued\n$ make test\n\nstdout:\nout\n\n[output continues; final tail will be shown on completion]"
	if queued.Text != wantQueued {
		t.Fatalf("the queued line reads %q, want %q", queued.Text, wantQueued)
	}
	interrupted := userShellInterrupted(userShellWithStatus(queued, userShellRunning(), "running"), "worker stopped", nil)
	if want := strings.Replace(wantQueued, "queued", "interrupted", 1) + "\nerror: worker stopped"; interrupted.Text != want {
		t.Errorf("the interrupted line reads %q, want %q", interrupted.Text, want)
	}
	inFrench := interrupted.Words.In(french)
	if !strings.Contains(inFrench, french.Fc("shell command", "interrupted")) || !strings.Contains(inFrench, "$ make test") || inFrench == interrupted.Text {
		t.Errorf("the interrupted line in French reads %q", inFrench)
	}
	// A command the worker interrupted with a sentence of its own is worded whole.
	reason := l10n.Msg("shell command was cancelled before it started")
	session := core.MaterializedSessionEmpty("session-1")
	projectionApplyObservation(t, &session, projectionQueued("shell", core.RelayCommandRunUserShell{Command: "make test"}, 300))
	projectionApplyObservation(t, &session, core.RelayObservationCommandInterrupted{CommandID: "shell",
		Command: core.RelayCommandKindRunUserShell, Message: reason.English(), Words: &reason})
	line := session.Transcript[len(session.Transcript)-1].Body.(core.TranscriptBodySystem)
	if !strings.HasSuffix(line.Text, "\nerror: shell command was cancelled before it started") {
		t.Errorf("the cancelled line reads %q", line.Text)
	}
	if words := line.Words.In(french); reason.In(french) == reason.English() || !strings.HasSuffix(words, "\n"+french.F("error: %s", reason.In(french))) {
		t.Errorf("the cancelled line in French reads %q", words)
	}
	legacy := userShellInterrupted(core.TranscriptBodySystem{Text: "Shell · running\n$ echo Shell · queued"}, "worker stopped", nil)
	if want := "Shell · interrupted\n$ echo Shell · queued\nerror: worker stopped"; legacy.Text != want || legacy.Words != nil {
		t.Errorf("a line stored without words reads %q, want %q", legacy.Text, want)
	}
}

func TestWindowedCurrentTurnKeepsStreamingAndToolUpdatesIdenticalToFullHistory(t *testing.T) {
	full := core.MaterializedSessionEmpty("window-stream")
	// Multiple settled turns, with enough text to exceed a pipe buffer too.
	for turn := 0; turn < 12; turn++ {
		commandID := fmt.Sprintf("prompt-%d", turn)
		projectionApplyObservation(t, &full, projectionQueued(commandID, projectionPrompt("continue"), 0))
		projectionApplyObservation(t, &full, projectionStarted(commandID, 0))
		for range 100 {
			projectionApplyObservation(t, &full, core.RelayObservationNotice{Message: strings.Repeat("recorded context ", 20)})
		}
	}
	projectionApplyObservation(t, &full, projectionToolCall(schema.ToolCall{
		ToolCallID: "current-tool",
		Title:      "read file",
		Status:     projectionStatus(schema.ToolCallStatusInProgress),
	}))
	projectionApplyObservation(t, &full, projectionUntaggedAgentChunk("first "))
	live := projectionClone(&full)
	window := core.ProjectionWindowOf(&live)
	window.Trim(&live, 1024)
	if window.OmittedItems == 0 || len(live.Transcript) >= len(full.Transcript) {
		t.Fatalf("the window omitted %d items", window.OmittedItems)
	}
	for _, observation := range []core.RelayObservation{
		projectionUntaggedAgentChunk("second"),
		projectionToolCallUpdate(schema.ToolCallUpdate{
			ToolCallID: "current-tool",
			Status:     projectionStatus(schema.ToolCallStatusCompleted),
		}),
	} {
		next := projectionEvent(t, &full, observation)
		projectionApply(t, &full, next)
		projectionApply(t, &live, next)
		window.Trim(&live, 1024)
		for _, item := range live.Transcript {
			durable := projectionFindItem(&full, item.StableID)
			if durable == nil {
				t.Fatalf("%q is not in the full history", item.StableID)
			}
			projectionAssertJSONEqual(t, item, durable, item.StableID)
		}
		if len(live.Transcript)+window.OmittedItems != len(full.Transcript) {
			t.Fatalf("live %d + omitted %d != full %d", len(live.Transcript), window.OmittedItems, len(full.Transcript))
		}
	}
	body, ok := live.Transcript[len(live.Transcript)-1].Body.(core.TranscriptBodyAgent)
	if !ok {
		t.Fatal("agent stream")
	}
	if text := core.MaterializedChunksText(body.Chunks); text != "first second" {
		t.Fatalf("text = %q", text)
	}
	tool := projectionFindItem(&live, "tool:current-tool")
	if tool == nil {
		t.Fatal("tool")
	}
	if status := projectionCallMember(t, tool, "status"); status != "completed" {
		t.Fatalf("status = %#v", status)
	}
}

// Hard-won: 32f1541e: checkpoint recovery failures exposed daemon bookkeeping IDs as transcript messages.
func TestAnInterruptedCheckpointBarrierAddsNothingToTheTranscript(t *testing.T) {
	session := core.MaterializedSessionEmpty("session")
	for _, command := range []core.RelayCommandKind{core.RelayCommandKindBeginCheckpoint, core.RelayCommandKindReleaseCheckpoint} {
		projectionApplyObservation(t, &session, core.RelayObservationCommandInterrupted{
			CommandID: "worker-upgrade-0123abcd",
			Command:   command,
			Message:   "relay restarted without the controller that owned the checkpoint barrier",
		})
	}
	if len(session.Transcript) != 0 {
		t.Fatalf("transcript = %#v", session.Transcript)
	}

	// A person's own command still reports its failure.
	projectionApplyObservation(t, &session, core.RelayObservationCommandRejected{
		CommandID: "clear",
		Command:   core.RelayCommandKindClearContext,
		Message:   "busy",
	})
	if len(session.Transcript) != 1 {
		t.Fatalf("transcript = %#v", session.Transcript)
	}
}

// Issue 1217: the reminder ran as "Agent continued on its own", so the
// transcript hid the prompt the child was obeying.
// Hard-won: e97c0266: a child obeyed an invisible handback reminder and stopped before finishing its task.
func TestAHandbackReminderIsShownAsThePromptThatStartedItsTurn(t *testing.T) {
	session := core.MaterializedSessionEmpty("child")
	projectionApplyObservation(t, &session, projectionQueued("handback-reminder-36", core.RelayCommandHandbackReminder{
		CompletedCommandID: "task",
		CompletedOrdinal:   36,
	}, 10))
	projectionApplyObservation(t, &session, projectionStarted("handback-reminder-36", 20))
	projectionApplyObservation(t, &session, core.RelayObservationHarnessTurnStarted{StartedAtMs: 21})

	if session.ActiveTurn == nil || session.ActiveTurn.CommandID != "handback-reminder-36" {
		t.Fatalf("the reminder's turn = %#v", session.ActiveTurn)
	}
	if !slices.ContainsFunc(session.Transcript, func(item *core.TranscriptItem) bool {
		body, ok := item.Body.(core.TranscriptBodyUser)
		return ok && core.MaterializedContentText(body.Content) == core.SubagentHandbackReminderText
	}) {
		t.Fatalf("the reminder is not shown: %#v", session.Transcript)
	}
	if slices.ContainsFunc(session.Transcript, func(item *core.TranscriptItem) bool {
		text, ok := projectionSystemText(item)
		return ok && text == core.HarnessTurnText
	}) {
		t.Fatal("the reminder's turn reads as the agent continuing on its own")
	}
}

func TestCanonicalRoundTripPreservesCursorAndLogicalPositions(t *testing.T) {
	session := core.MaterializedSessionEmpty("session-1")
	session.AppliedEventOrdinal = 4
	session.AppliedEventDigest = strings.Repeat("a", 64)
	activity := int64(40)
	session.LastActivityAtMs = &activity
	session.LastMessageAtMs = &activity
	title := "Build it"
	session.SessionTitle = &title
	exitCode := uint32(0)
	signal := "SIGKILL"
	session.Transcript = append(session.Transcript,
		&core.TranscriptItem{
			StableID:                  "agent:a",
			Position:                  2,
			LatestContentEventOrdinal: uint64Pointer(4),
			CreatedAtMs:               20,
			LastChangedAtMs:           40,
			Body: core.TranscriptBodyAgent{Chunks: []json.RawMessage{json.RawMessage(
				`{"content":{"type":"text","text":"done"},"messageId":"a","_meta":{"provider":"test"}}`)}},
		},
		&core.TranscriptItem{
			StableID:        "thought:t",
			Position:        3,
			CreatedAtMs:     30,
			LastChangedAtMs: 30,
			Body: core.TranscriptBodyThought{Chunks: []json.RawMessage{json.RawMessage(
				`{"content":{"type":"text","text":"reasoning","_meta":{"contentProvider":"test"}},"messageId":"t","_meta":{"chunkProvider":"test"}}`)}},
		},
		&core.TranscriptItem{
			StableID:        "tool:call-1",
			Position:        4,
			CreatedAtMs:     40,
			LastChangedAtMs: 40,
			Body: core.TranscriptBodyTool{
				Call: core.OpaqueToolCallFromValue(json.RawMessage(`{"toolCallId":"call-1","title":"Read file","kind":"read","status":"completed","content":[{"type":"terminal","terminalId":"term-1"}],"rawInput":{"path":"README.md"},"rawOutput":{"bytes":42},"_meta":{"provider":"test"}}`)),
				TerminalOutputs: []core.TerminalOutputRecord{{
					TerminalID: "term-1",
					Output:     core.NewPackedText("ok\n"),
					Truncated:  true,
					ExitCode:   &exitCode,
				}},
				// "term-3" is a reference the call no longer carries, so only
				// the remembered list can survive the archive round trip.
				TerminalRefs: []string{"term-1", "term-3"},
				Presentation: &core.ToolCallPresentation{
					Summary:        "Read",
					Source:         core.NewPackedText("Read file"),
					SourceKind:     core.ToolSummarySourceKindTitle,
					ToolKind:       acp.ToolKindRead,
					SummaryVersion: ToolSummaryVersion,
				},
			},
		},
		&core.TranscriptItem{
			StableID:        "terminal:term-2",
			Position:        4,
			CreatedAtMs:     40,
			LastChangedAtMs: 40,
			Body: core.TranscriptBodyTerminalOutput{Record: core.TerminalOutputRecord{
				TerminalID: "term-2",
				Output:     core.NewPackedText("orphaned output\n"),
				Signal:     &signal,
			}},
		},
		&core.TranscriptItem{
			StableID:        "plan:4",
			Position:        4,
			CreatedAtMs:     40,
			LastChangedAtMs: 40,
			Body: core.TranscriptBodyPlan{Plan: json.RawMessage(
				`{"entries":[{"content":"finish","priority":"high","status":"in_progress","_meta":{"entryProvider":"test"}}],"_meta":{"planProvider":"test"}}`)},
		},
		&core.TranscriptItem{
			StableID:        PlanProposalItemID(4),
			Position:        4,
			CreatedAtMs:     40,
			LastChangedAtMs: 40,
			Body:            core.TranscriptBodyPlanProposal{ProposalID: "plan-review-1", Plan: "1. Read the code\n2. Change it"},
		},
	)
	session.QueuedPrompts = append(session.QueuedPrompts, core.MaterializedQueuedPrompt{
		CommandID:  "queued-config",
		Kind:       core.QueuedCommandKindSetConfig{Key: "model", Value: "sonnet"},
		Content:    []any{json.RawMessage(`{"type":"text","text":"/model sonnet"}`)},
		QueuedAtMs: 50,
	})
	canonical, err := CanonicalSessionFromMaterialized(&session)
	if err != nil {
		t.Fatal(err)
	}
	if err := canonical.Validate(); err != nil {
		t.Fatal(err)
	}
	want := core.CanonicalQueuedCommandKind{Kind: core.CanonicalQueuedCommandKindSetConfig, Key: "model", Value: "sonnet"}
	if canonical.QueuedPrompts[0].Kind != want {
		t.Fatalf("queued kind = %#v", canonical.QueuedPrompts[0].Kind)
	}
	restored, err := MaterializedSessionFromCanonical("session-1", &canonical)
	if err != nil {
		t.Fatal(err)
	}
	if restored.AppliedEventOrdinal != 4 || restored.Transcript[0].Position != 2 || restored.UnreadAgentMessagesAfter(1) != 1 {
		t.Fatalf("restored = %#v", restored)
	}
	projectionAssertJSONEqual(t, restored, session, "restored session")
}

// The controller reads an autonomous turn's work facts from the outcome this
// projection builds; the settlement is their only source.
func TestAnAutonomousTurnSettlementCarriesItsWorkFactsIntoTheOutcome(t *testing.T) {
	session := core.MaterializedSessionEmpty("session")
	projectionApplyObservation(t, &session, core.RelayObservationHarnessTurnStarted{StartedAtMs: 35})
	start := session.AppliedEventOrdinal
	facts := core.WorkFactsUnavailable("under test")
	settled := projectionSettled(start, "end_turn")
	settled.Autonomous.WorkFacts = &facts
	projectionApplyObservation(t, &session, settled)
	outcome := session.LastTurnOutcome
	if outcome == nil || outcome.WorkFacts == nil {
		t.Fatalf("outcome = %#v", outcome)
	}
	projectionAssertJSONEqual(t, outcome.WorkFacts, &facts, "work facts")
}

// Hard-won: 5c9e20e: live recovery replaced a provider's selectable replacement with a withdrawn accepted model.
func TestLiveRecoveryPrefersASelectableProviderModelOverThePreviousSelection(t *testing.T) {
	for _, check := range []struct {
		current  string
		offered  []string
		expected string
	}{
		{"replacement", []string{"replacement"}, "replacement"},
		{"replacement", []string{"previous", "replacement"}, "replacement"},
		{"unselectable-transcript-id", []string{"previous"}, "previous"},
	} {
		replay := core.MaterializedSessionEmpty("model-recovery")
		replay.Configuration.Values = map[string]any{"model": "previous"}
		worker := core.NewRelaySnapshot("model-recovery")
		worker.Config["model"] = "previous"
		options := make([]jsonvalue.Object, 0, len(check.offered))
		for _, value := range check.offered {
			options = append(options, jsonvalue.Object{{Key: "value", Value: value}, {Key: "name", Value: value}})
		}
		update := projectionRawJSON(t, jsonvalue.Object{
			{Key: "sessionUpdate", Value: "config_option_update"},
			{Key: "configOptions", Value: []any{jsonvalue.Object{
				{Key: "id", Value: "model"},
				{Key: "name", Value: "Model"},
				{Key: "type", Value: "select"},
				{Key: "currentValue", Value: check.current},
				{Key: "options", Value: options},
			}, jsonvalue.Object{
				{Key: "id", Value: "reasoning_effort"},
				{Key: "name", Value: "Effort"},
				{Key: "category", Value: "thought_level"},
				{Key: "type", Value: "select"},
				{Key: "currentValue", Value: "high"},
				{Key: "options", Value: []any{jsonvalue.Object{{Key: "value", Value: "high"}, {Key: "name", Value: "High"}}}},
			}}},
		})
		next := projectionEvent(t, &replay, projectionUpdateJSON(t, string(update)))
		if err := core.ApplyRelayEvent(&worker, &next); err != nil {
			t.Fatal(err)
		}
		projectionApply(t, &replay, next)
		baseline := core.LiveSessionBaseline{State: worker.OperationalState()}
		recovered, err := MaterializedSessionFromLiveBaseline(&baseline)
		if err != nil {
			t.Fatal(err)
		}
		if recovered.Configuration.Values["model"] != check.expected {
			t.Fatalf("%s: recovered model = %#v", check.current, recovered.Configuration.Values["model"])
		}
		if recovered.Configuration.Values["reasoning_effort"] != "high" {
			t.Fatalf("%s: recovered reasoning_effort = %#v", check.current, recovered.Configuration.Values["reasoning_effort"])
		}
		if recovered.Configuration.Values["effort"] != "high" {
			t.Fatalf("%s: recovered effort = %#v", check.current, recovered.Configuration.Values["effort"])
		}
		if check.current == "replacement" && recovered.Configuration.Values["model"] != replay.Configuration.Values["model"] {
			t.Fatalf("recovered %#v, replayed %#v", recovered.Configuration.Values["model"], replay.Configuration.Values["model"])
		}
		canonical, err := CanonicalSessionFromMaterialized(&recovered)
		if err != nil {
			t.Fatal(err)
		}
		restored, err := MaterializedSessionFromCanonical("model-recovery", &canonical)
		if err != nil {
			t.Fatal(err)
		}
		if restored.Configuration.Values["model"] != check.expected {
			t.Fatalf("restored model = %#v", restored.Configuration.Values["model"])
		}
	}

	// Non-select options carrying a canonical category (such as a boolean
	// thought_level toggle) keep their raw provider value during live
	// recovery.
	replay := core.MaterializedSessionEmpty("boolean-effort-recovery")
	worker := core.NewRelaySnapshot("boolean-effort-recovery")
	update := projectionRawJSON(t, jsonvalue.Object{
		{Key: "sessionUpdate", Value: "config_option_update"},
		{Key: "configOptions", Value: []any{jsonvalue.Object{
			{Key: "id", Value: "thinking"},
			{Key: "name", Value: "Thinking"},
			{Key: "category", Value: "thought_level"},
			{Key: "type", Value: "boolean"},
			{Key: "currentValue", Value: true},
		}}},
	})
	next := projectionEvent(t, &replay, projectionUpdateJSON(t, string(update)))
	if err := core.ApplyRelayEvent(&worker, &next); err != nil {
		t.Fatal(err)
	}
	baseline := core.LiveSessionBaseline{State: worker.OperationalState()}
	recovered, err := MaterializedSessionFromLiveBaseline(&baseline)
	if err != nil {
		t.Fatal(err)
	}
	if recovered.Configuration.Values["thinking"] != true {
		t.Fatalf("thinking = %#v", recovered.Configuration.Values["thinking"])
	}
	if recovered.Configuration.Values["effort"] != true {
		t.Fatalf("effort = %#v", recovered.Configuration.Values["effort"])
	}
}

// Hard-won: e06c07a69: mailbox wakes have an active owner but no user row to mark their interruption.
func TestInterruptedMailboxWakeBeforeRestartProducesOneUnreadInterruption(t *testing.T) {
	for _, restartFirst := range []bool{false, true} {
		for _, nativeRunning := range []bool{false, true} {
			session := core.MaterializedSessionEmpty("session")
			projectionApplyObservation(t, &session, projectionQueued("mailbox-wake-parent", core.RelayCommandMailboxWake{Events: []core.MailboxEvent{{
				Key:         "parent-message",
				Source:      "parent",
				Wake:        true,
				CreatedAtMs: 1,
				Body:        core.MailboxEventBodyParentMessage{Text: "continue"},
			}}}, 10))
			projectionApplyObservation(t, &session, projectionStarted("mailbox-wake-parent", 20))
			if session.ActiveTurn == nil || !session.ActiveTurn.BelongsTo("mailbox-wake-parent") {
				t.Fatalf("active turn = %#v", session.ActiveTurn)
			}
			if projectionFindItem(&session, "user:mailbox-wake-parent") != nil {
				t.Fatal("the wake has a user row")
			}
			if nativeRunning {
				projectionApplyObservation(t, &session, projectionUpdateJSON(t,
					`{"sessionUpdate":"session_info_update", "_meta":{"execution":{"version":1,"status":"running","turnId":"wake"}}}`))
			}
			if restartFirst {
				projectionApplyObservation(t, &session, core.RelayObservationSessionRestarted{})
			}
			continuationID := core.RestartContinuationID("mailbox-wake-parent")
			restarted := core.OutcomeReasonWorkerRestarted
			projectionApplyObservation(t, &session, core.RelayObservationCommandInterrupted{
				ContinuationID: &continuationID,
				Reason:         &restarted,
				CommandID:      "mailbox-wake-parent",
				Command:        core.RelayCommandKindPrompt,
				Message:        "bridge restarted",
			})
			interruptedAt := session.AppliedEventOrdinal
			if !projectionIsIdle(&session) {
				t.Fatalf("execution = %#v", session.Execution)
			}
			projectionApplyObservation(t, &session, core.RelayObservationSessionRestarted{})
			if got := session.InterruptionEventOrdinals(); !reflect.DeepEqual(got, []uint64{interruptedAt}) {
				t.Fatalf("interruptions = %v, want [%d]", got, interruptedAt)
			}
		}
	}
}

func TestForegroundToolProjectionRetiresOnlyTheEndingTurn(t *testing.T) {
	promptResult := core.RelayCommandOutcomePrompt{StopReason: "end_turn", Usage: nil, Diagnostic: nil, WorkFacts: nil}
	prompt := core.RelayCommandKindPrompt
	clearContext := core.RelayCommandKindClearContext
	for _, boundary := range []core.RelayObservation{
		core.RelayObservationCommandCompleted{
			CommandID:        "running",
			Command:          &prompt,
			BarrierCommandID: nil,
			Outcome:          promptResult,
		},
		core.RelayObservationCommandInterrupted{
			CommandID:      "running",
			Command:        core.RelayCommandKindPrompt,
			Reason:         nil,
			ContinuationID: nil,
			Message:        "Interrupted",
		},
		core.RelayObservationCommandRejected{
			CommandID: "running",
			Command:   core.RelayCommandKindPrompt,
			Reason:    nil,
			Message:   "Rejected",
		},
		core.RelayObservationCommandCompleted{
			CommandID:        "clear",
			Command:          &clearContext,
			BarrierCommandID: nil,
			Outcome:          core.RelayCommandOutcomeContextCleared{NativeSessionID: "other", Memory: nil},
		},
		core.RelayObservationClosed{},
		core.RelayObservationSessionRestarted{},
		core.RelayObservationHarnessTurnSettled{PromptInFlight: false, Autonomous: nil, Origin: nil},
	} {
		session := core.MaterializedSessionEmpty("tool-projection")
		announce := func(id string) core.RelayObservation {
			return projectionToolCall(schema.ToolCall{ToolCallID: schema.ToolCallId(id), Title: "Build"})
		}
		projectionSeedOlderOpenToolInCompletedTurn(t, &session, "historical-unowned")
		projectionApplyObservation(t, &session, core.RelayObservationSessionRestarted{})
		switch boundary.(type) {
		case core.RelayObservationSessionRestarted, core.RelayObservationHarnessTurnSettled:
			projectionApplyObservation(t, &session, core.RelayObservationHarnessTurnStarted{StartedAtMs: 1})
		default:
			projectionApplyObservation(t, &session, projectionQueued("running", projectionPrompt("Build"), 100))
			projectionApplyObservation(t, &session, projectionStarted("running", 100))
		}
		projectionApplyObservation(t, &session, announce("foreground"))
		projectionApplyObservation(t, &session, projectionFallbackTerminalTool("detached", "Build"))
		projectionApplyObservation(t, &session, core.RelayObservationCommandRejected{
			CommandID: "never-started",
			Command:   core.RelayCommandKindPrompt,
			Reason:    nil,
			Message:   "cancelled before start",
		})
		row := func(session *core.MaterializedSession, id string) core.TranscriptItem {
			t.Helper()
			item := projectionFindItem(session, ToolItemID(id))
			if item == nil {
				t.Fatalf("%T: no row %s", boundary, id)
			}
			return cloneTranscriptItem(item)
		}
		status := func(item core.TranscriptItem) acp.ToolCallStatus {
			t.Helper()
			body, ok := item.Body.(core.TranscriptBodyTool)
			if !ok {
				t.Fatalf("expected tool, got %#v", item.Body)
			}
			return body.Call.TypedStatus()
		}
		before := row(&session, "foreground")
		if got := status(before); got != acp.ToolCallStatusPending {
			t.Fatalf("%T: status before = %v", boundary, got)
		}
		projectionApplyObservation(t, &session, boundary)
		settled := row(&session, "foreground")
		if got := status(settled); got != acp.ToolCallStatusFailed {
			t.Fatalf("%T: settled status = %v", boundary, got)
		}
		if settled.CreatedAtMs != before.CreatedAtMs || settled.Position != before.Position {
			t.Fatalf("%T: settled = %#v, before = %#v", boundary, settled, before)
		}
		if settled.LastChangedAtMs <= before.LastChangedAtMs {
			t.Fatalf("%T: last changed %d, before %d", boundary, settled.LastChangedAtMs, before.LastChangedAtMs)
		}
		if got := status(row(&session, "historical-unowned")); got != acp.ToolCallStatusPending {
			t.Fatalf("%T: historical status = %v", boundary, got)
		}
		if got := status(row(&session, core.FallbackTerminalToolCallID("detached"))); got != acp.ToolCallStatusInProgress {
			t.Fatalf("%T: fallback status = %v", boundary, got)
		}

		update := func(fields schema.ToolCallUpdate) core.RelayObservation {
			fields.ToolCallID = "foreground"
			return projectionToolCallUpdate(fields)
		}
		projectionApplyObservation(t, &session, announce("foreground"))
		projectionApplyObservation(t, &session, update(schema.ToolCallUpdate{Status: projectionStatus(schema.ToolCallStatusInProgress)}))
		projectionAssertJSONEqual(t, row(&session, "foreground"), settled, "the re-announced settled row")

		projectionApplyObservation(t, &session, update(schema.ToolCallUpdate{
			Status:    projectionStatus(schema.ToolCallStatusCompleted),
			RawOutput: json.RawMessage(`"Done"`),
		}))
		updated := row(&session, "foreground")
		if got := status(updated); got != acp.ToolCallStatusCompleted {
			t.Fatalf("%T: updated status = %v", boundary, got)
		}
		if output := projectionCallMember(t, &updated, "rawOutput"); output != "Done" {
			t.Fatalf("%T: rawOutput = %#v", boundary, output)
		}
	}
}

func projectionAnnouncePendingTool(t testing.TB, session *core.MaterializedSession, id string) {
	t.Helper()
	projectionApplyObservation(t, session, projectionToolCall(schema.ToolCall{ToolCallID: schema.ToolCallId(id), Title: "Build"}))
}

func projectionToolStatus(t testing.TB, session *core.MaterializedSession, id string) acp.ToolCallStatus {
	t.Helper()
	item := projectionFindItem(session, ToolItemID(id))
	if item == nil {
		t.Fatalf("no row for tool %s", id)
	}
	body, ok := item.Body.(core.TranscriptBodyTool)
	if !ok {
		t.Fatalf("expected a tool, got %#v", item.Body)
	}
	return body.Call.TypedStatus()
}

func projectionSeedOlderOpenToolInCompletedTurn(t testing.TB, session *core.MaterializedSession, id string) {
	t.Helper()
	projectionApplyObservation(t, session, core.RelayObservationHarnessTurnStarted{StartedAtMs: 10})
	previousStart := session.AppliedEventOrdinal
	projectionAnnouncePendingTool(t, session, id)
	origin := "antigravity"
	projectionApplyObservation(t, session, core.RelayObservationHarnessTurnSettled{
		PromptInFlight: false,
		Origin:         &origin,
		Autonomous: &core.SettledHarnessTurn{
			StartOrdinal: previousStart,
			StopReason:   "end_turn",
			WorkFacts:    nil,
		},
	})
	// Simulate an unsettled row saved by the older projector.
	historical := projectionFindItem(session, ToolItemID(id))
	if historical == nil {
		t.Fatalf("no row for tool %s", id)
	}
	edited := cloneTranscriptItem(historical)
	body, ok := edited.Body.(core.TranscriptBodyTool)
	if !ok {
		t.Fatal("expected a tool")
	}
	body.Call.Edit(func(value *any) {
		object := (*value).(jsonvalue.Object)
		object.Set("status", "pending")
		*value = object
	})
	edited.Body = body
	for i, item := range session.Transcript {
		if item == historical {
			session.Transcript[i] = &edited
		}
	}
}

func TestAutonomousBoundarySettlesAdoptedToolsWithoutChangingPriorTurnHistory(t *testing.T) {
	for _, prefix := range []string{"first", "completed", "restarted"} {
		for _, endsByRestart := range []bool{false, true} {
			session := core.MaterializedSessionEmpty("antigravity-tools")
			origin := "antigravity"
			if prefix != "first" {
				projectionSeedOlderOpenToolInCompletedTurn(t, &session, "historical")
			}
			if prefix == "restarted" {
				projectionApplyObservation(t, &session, core.RelayObservationSessionRestarted{})
			}
			projectionAnnouncePendingTool(t, &session, "adopted")
			projectionApplyObservation(t, &session, core.RelayObservationHarnessTurnStarted{StartedAtMs: 20})
			start := session.AppliedEventOrdinal
			var boundary core.RelayObservation = core.RelayObservationSessionRestarted{}
			if !endsByRestart {
				boundary = core.RelayObservationHarnessTurnSettled{
					PromptInFlight: false,
					Origin:         &origin,
					Autonomous: &core.SettledHarnessTurn{
						StartOrdinal: start,
						StopReason:   "end_turn",
						WorkFacts:    nil,
					},
				}
			}
			projectionApplyObservation(t, &session, boundary)
			if got := projectionToolStatus(t, &session, "adopted"); got != acp.ToolCallStatusFailed {
				t.Fatalf("%s, restart=%t: adopted = %v", prefix, endsByRestart, got)
			}
			if prefix != "first" {
				if got := projectionToolStatus(t, &session, "historical"); got != acp.ToolCallStatusPending {
					t.Fatalf("%s, restart=%t: historical = %v", prefix, endsByRestart, got)
				}
			}
		}
	}
}

func TestRestartingAnIdleSessionSettlesMarkerlessToolsSinceTheLastCompletion(t *testing.T) {
	session := core.MaterializedSessionEmpty("restart-markerless")
	projectionSeedOlderOpenToolInCompletedTurn(t, &session, "historical")
	projectionAnnouncePendingTool(t, &session, "markerless")
	if !projectionIsIdle(&session) {
		t.Fatalf("execution = %#v", session.Execution)
	}

	projectionApplyObservation(t, &session, core.RelayObservationSessionRestarted{})

	if got := projectionToolStatus(t, &session, "markerless"); got != acp.ToolCallStatusFailed {
		t.Fatalf("markerless = %v", got)
	}
	if got := projectionToolStatus(t, &session, "historical"); got != acp.ToolCallStatusPending {
		t.Fatalf("historical = %v", got)
	}
	if ordinals := session.InterruptionEventOrdinals(); len(ordinals) != 0 {
		t.Fatalf("interruptions = %v", ordinals)
	}
}

func TestClearingContextSettlesAutonomousToolsAfterTheClearNotice(t *testing.T) {
	session := core.MaterializedSessionEmpty("clear-autonomous")
	projectionApplyObservation(t, &session, core.RelayObservationHarnessTurnStarted{StartedAtMs: 10})
	projectionAnnouncePendingTool(t, &session, "autonomous")
	projectionApplyObservation(t, &session, core.RelayObservationCommandQueued{
		CommandID:     "clear",
		Command:       core.RelayCommandClearContext{},
		CreatedAtMs:   300,
		InsertAtFront: false,
	})
	if got := projectionToolStatus(t, &session, "autonomous"); got != acp.ToolCallStatusPending {
		t.Fatalf("autonomous before the clear = %v", got)
	}
	clearContext := core.RelayCommandKindClearContext
	projectionApplyObservation(t, &session, core.RelayObservationCommandCompleted{
		CommandID:        "clear",
		Command:          &clearContext,
		BarrierCommandID: nil,
		Outcome:          core.RelayCommandOutcomeContextCleared{NativeSessionID: "cleared", Memory: nil},
	})

	if got := projectionToolStatus(t, &session, "autonomous"); got != acp.ToolCallStatusFailed {
		t.Fatalf("autonomous = %v", got)
	}
	if !projectionIsIdle(&session) {
		t.Fatalf("execution = %#v", session.Execution)
	}
}

func TestMailboxDeliveryFactsCoverAcceptanceWakePromptAndHook(t *testing.T) {
	session := core.MaterializedSessionEmpty("mailbox")
	message := core.MailboxEvent{
		Key:         "key",
		Source:      "peer",
		Wake:        true,
		CreatedAtMs: 1,
		Body: core.MailboxEventBodySessionMessage{
			From: core.Sender{Type: core.SenderSession, ID: "sender", Title: "peer"},
			Text: "secret",
		},
	}
	project := func(observation core.RelayObservation) []core.MaterializedMailboxDeliveryEvent {
		t.Helper()
		event := projectionEvent(t, &session, observation)
		projected, err := ProjectRelayEvent(&session, &event)
		if err != nil {
			t.Fatal(err)
		}
		return projected.Mutation.MailboxDeliveries
	}
	sender := "sender"
	accepted := core.MaterializedMailboxDeliveryEventAccepted{
		EventKey:        "key",
		SenderSessionID: &sender,
		FromParent:      false,
		Ordinal:         1,
	}
	expect := func(got, want []core.MaterializedMailboxDeliveryEvent) {
		t.Helper()
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("mailbox deliveries = %#v, want %#v", got, want)
		}
	}
	expect(project(core.RelayObservationCommandQueued{
		CommandID:     "delivery",
		Command:       core.RelayCommandDeliverMailboxEvent{Event: message},
		CreatedAtMs:   1,
		InsertAtFront: false,
	}), []core.MaterializedMailboxDeliveryEvent{accepted})
	expect(project(core.RelayObservationCommandQueued{
		CommandID:     "auto-continue-restart-1-mailbox-wake-12345678",
		Command:       core.RelayCommandMailboxWake{Events: []core.MailboxEvent{message}},
		CreatedAtMs:   1,
		InsertAtFront: false,
	}), []core.MaterializedMailboxDeliveryEvent{
		accepted,
		core.MaterializedMailboxDeliveryEventClaimedByCommand{
			EventKeys:        []string{"key"},
			CarrierCommandID: "mailbox-wake-12345678",
			Path:             core.ProjectedMailboxPathWake,
			Ordinal:          1,
		},
	})
	delivered := func(path core.MailboxDeliveryPath, promptCommandID *string) core.RelayObservation {
		return core.RelayObservationMailboxEventsDelivered{
			EventKeys:       []string{"key"},
			Path:            path,
			PromptCommandID: promptCommandID,
			HookEvent:       nil,
			Events:          []core.MailboxEvent{message},
			LeaseID:         nil,
			Steering:        nil,
		}
	}
	prompt := "auto-continue-restart-1-prompt-id"
	expect(project(delivered(core.MailboxDeliveryPathPrompt, &prompt)), []core.MaterializedMailboxDeliveryEvent{
		accepted,
		core.MaterializedMailboxDeliveryEventClaimedByCommand{
			EventKeys:        []string{"key"},
			CarrierCommandID: "prompt-id",
			Path:             core.ProjectedMailboxPathPrompt,
			Ordinal:          1,
		},
	})
	expect(project(delivered(core.MailboxDeliveryPathToolHook, nil)), []core.MaterializedMailboxDeliveryEvent{
		accepted,
		core.MaterializedMailboxDeliveryEventExplicitlyAcknowledged{
			EventKeys: []string{"key"},
			Path:      core.ProjectedMailboxPathToolHook,
			Ordinal:   1,
		},
	})
}

func TestMirrorCanonicalRestartClosesAnIdleOrphanedStream(t *testing.T) {
	session := core.MaterializedSessionEmpty("orphan")
	projectionSeedOlderOpenToolInCompletedTurn(t, &session, "historical")
	projectionApplyObservation(t, &session, core.RelayObservationHarnessTurnStarted{StartedAtMs: 100})
	projectionApplyObservation(t, &session, projectionToolCall(schema.ToolCall{ToolCallID: "orphan-tool", Title: "work"}))
	projectionApplyObservation(t, &session, projectionUntaggedAgentChunk("unfinished"))
	if !slices.ContainsFunc(session.Transcript, func(item *core.TranscriptItem) bool {
		agent, ok := item.Body.(core.TranscriptBodyAgent)
		return ok && agent.Streaming
	}) {
		t.Fatal("the chunk did not open a streaming agent item")
	}
	session.Execution = core.MaterializedExecutionStateIdle{}
	projectionApplyObservation(t, &session, core.RelayObservationSessionRestarted{})
	toolIndex := slices.IndexFunc(session.Transcript, func(item *core.TranscriptItem) bool {
		return item.StableID == "tool:orphan-tool"
	})
	if toolIndex < 0 {
		t.Fatal("no tool:orphan-tool item")
	}
	tool, ok := session.Transcript[toolIndex].Body.(core.TranscriptBodyTool)
	if !ok {
		t.Fatal("missing tool")
	}
	if status, ok := tool.Call.RawStatus(); !ok || status != "failed" {
		t.Fatalf("raw status = %q, %v", status, ok)
	}
	if got := projectionToolStatus(t, &session, "historical"); got != acp.ToolCallStatusPending {
		t.Fatalf("historical = %v", got)
	}
	canonical, err := CanonicalSessionFromMaterialized(&session)
	if err != nil {
		t.Fatal(err)
	}
	if err := canonical.Validate(); err != nil {
		t.Fatal(err)
	}
}

// A `/clear` completes without leaving a turn outcome, so the caller that
// waited on the ordinal the relay accepted has nothing to answer from unless
// the command's result names that ordinal. `mj prompt /clear` hangs until its
// timeout otherwise.
// An interrupted clear keeps its reason in pieces for the wait that reports it,
// while the event agents read is English alone.
func TestAnInterruptedClearKeepsItsWords(t *testing.T) {
	classified := core.OutcomeReasonWorkerRestarted
	for _, reason := range []*core.OutcomeReason{&classified, nil} {
		session := core.MaterializedSessionEmpty("session")
		projectionApplyObservation(t, &session, core.RelayObservationCommandQueued{
			CommandID: "clear-request", Command: core.RelayCommandClearContext{}, CreatedAtMs: 200,
		})
		words := l10n.Msg("worker restarted while the ACP command was in flight; it was not replayed")
		interrupted := projectionEvent(t, &session, core.RelayObservationCommandInterrupted{
			CommandID: "clear-request", Command: core.RelayCommandKindClearContext, Reason: reason, Message: words.English(), Words: &words,
		})
		projected, err := ProjectRelayEvent(&session, &interrupted)
		if err != nil {
			t.Fatal(err)
		}
		projectionApply(t, &session, interrupted)
		result := session.LastCommandResult
		if result == nil || result.Message == nil || *result.Message != words.English() || result.Words == nil || result.Words.English() != words.English() {
			t.Fatalf("last command result = %+v", result)
		}
		if events, err := json.Marshal(projected.Mutation.APIEvents); err != nil || strings.Contains(string(events), `"words"`) {
			t.Fatalf("the events are %s (%v), want no words", events, err)
		}
	}
}

func TestAClearedContextAnswersTheOrdinalItsCallerWaitsOn(t *testing.T) {
	session := core.MaterializedSessionEmpty("session")
	queued := projectionEvent(t, &session, core.RelayObservationCommandQueued{
		CommandID:   "clear-request",
		Command:     core.RelayCommandClearContext{},
		CreatedAtMs: 200,
	})
	acceptedOrdinal := queued.Ordinal
	projectionApply(t, &session, queued)

	// A worker that predates the typed command on this observation still says
	// what it did through the outcome.
	completed := projectionEvent(t, &session, core.RelayObservationCommandCompleted{
		CommandID: "clear-request",
		Outcome:   core.RelayCommandOutcomeContextCleared{NativeSessionID: "new"},
	})
	projected, err := ProjectRelayEvent(&session, &completed)
	if err != nil {
		t.Fatal(err)
	}
	mutation := projected.Mutation
	if len(mutation.APIEvents) != 1 {
		t.Fatalf("expected one command result: %#v", mutation.APIEvents)
	}
	ended, ok := mutation.APIEvents[0].(core.ApiEventDataCommandEnded)
	if !ok {
		t.Fatalf("expected one command result: %#v", mutation.APIEvents)
	}
	result := ended.Result
	if result.CommandKind != "clear_context" {
		t.Fatalf("command kind = %q", result.CommandKind)
	}
	if result.Outcome != core.CommandResultKindSucceeded {
		t.Fatalf("outcome = %q", result.Outcome)
	}
	if result.AcceptedOrdinal == nil || *result.AcceptedOrdinal != acceptedOrdinal {
		t.Fatalf("accepted ordinal = %v, want %d", result.AcceptedOrdinal, acceptedOrdinal)
	}
	projectionApply(t, &session, completed)
	if session.LastCommandResult == nil || session.LastCommandResult.AcceptedOrdinal == nil ||
		*session.LastCommandResult.AcceptedOrdinal != acceptedOrdinal {
		t.Fatalf("last command result = %#v", session.LastCommandResult)
	}
	// Attention, quota and the TUI read the turn outcome; the clear still
	// leaves none.
	if session.LastTurnOutcome != nil {
		t.Fatalf("last turn outcome = %#v", session.LastTurnOutcome)
	}
	firstResult := *session.LastCommandResult
	projectionStartPromptAndQueueASteer(t, &session)
	projectionApplyObservation(t, &session, core.RelayObservationCommandCompleted{
		CommandID: "prompt-1",
		Outcome:   core.RelayCommandOutcomePrompt{StopReason: "EndTurn"},
	})
	if session.LastCommandResult == nil || !reflect.DeepEqual(*session.LastCommandResult, firstResult) {
		t.Fatalf("last command result = %#v, want %#v", session.LastCommandResult, firstResult)
	}
	projectionApplyObservation(t, &session, core.RelayObservationCommandQueued{
		CommandID:   "clear-2",
		Command:     core.RelayCommandClearContext{},
		CreatedAtMs: 300,
	})
	nextOrdinal := session.AppliedEventOrdinal
	projectionApplyObservation(t, &session, core.RelayObservationCommandRejected{
		CommandID: "clear-2",
		Command:   core.RelayCommandKindClearContext,
		Message:   "rejected",
	})
	if session.LastCommandResult == nil || session.LastCommandResult.AcceptedOrdinal == nil ||
		*session.LastCommandResult.AcceptedOrdinal != nextOrdinal {
		t.Fatalf("last command result = %#v, want ordinal %d", session.LastCommandResult, nextOrdinal)
	}
}

// A clear that never ran still ends the caller's wait, and says why.
func TestARefusedOrInterruptedClearAnswersTheOrdinalItsCallerWaitsOn(t *testing.T) {
	admissionRejected := core.OutcomeReasonAdmissionRejected
	requestedCancellation := core.OutcomeReasonRequestedCancellation
	workerRestarted := core.OutcomeReasonWorkerRestarted
	for _, tc := range []struct {
		name     string
		ending   core.RelayObservation
		expected core.CommandResultKind
	}{
		{"rejected", core.RelayObservationCommandRejected{
			Reason:    &admissionRejected,
			CommandID: "clear-request",
			Command:   core.RelayCommandKindClearContext,
			Message:   "the session is busy",
		}, core.CommandResultKindRejected},
		{"cancelled", core.RelayObservationCommandInterrupted{
			Reason:    &requestedCancellation,
			CommandID: "clear-request",
			Command:   core.RelayCommandKindClearContext,
			Message:   "clear was cancelled",
		}, core.CommandResultKindCancelled},
		{"restarted", core.RelayObservationCommandInterrupted{
			Reason:    &workerRestarted,
			CommandID: "clear-request",
			Command:   core.RelayCommandKindClearContext,
			Message:   "the worker restarted",
		}, core.CommandResultKindFailed},
		// An unclassified reason must not downgrade the clear to a notice that
		// no wait can answer.
		{"unclassified", core.RelayObservationCommandRejected{
			CommandID: "clear-request",
			Command:   core.RelayCommandKindClearContext,
			Message:   "older adapter",
		}, core.CommandResultKindFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			session := core.MaterializedSessionEmpty("session")
			queued := projectionEvent(t, &session, core.RelayObservationCommandQueued{
				CommandID:   "clear-request",
				Command:     core.RelayCommandClearContext{},
				CreatedAtMs: 200,
			})
			acceptedOrdinal := queued.Ordinal
			projectionApply(t, &session, queued)

			ended := projectionEvent(t, &session, tc.ending)
			projected, err := ProjectRelayEvent(&session, &ended)
			if err != nil {
				t.Fatal(err)
			}
			var result *core.CommandResult
			for _, apiEvent := range projected.Mutation.APIEvents {
				if commandEnded, ok := apiEvent.(core.ApiEventDataCommandEnded); ok {
					result = &commandEnded.Result
					break
				}
			}
			if result == nil {
				t.Fatalf("no command result: %#v", projected.Mutation.APIEvents)
			}
			if result.CommandKind != "clear_context" {
				t.Fatalf("command kind = %q", result.CommandKind)
			}
			if result.Outcome != tc.expected {
				t.Fatalf("outcome = %q, want %q", result.Outcome, tc.expected)
			}
			if result.AcceptedOrdinal == nil || *result.AcceptedOrdinal != acceptedOrdinal {
				t.Fatalf("accepted ordinal = %v, want %d", result.AcceptedOrdinal, acceptedOrdinal)
			}
			projectionApply(t, &session, ended)
			last := session.LastCommandResult
			if last == nil || last.AcceptedOrdinal == nil || *last.AcceptedOrdinal != acceptedOrdinal {
				t.Fatalf("last command result = %#v", last)
			}
			if last.Outcome != tc.expected {
				t.Fatalf("last outcome = %q, want %q", last.Outcome, tc.expected)
			}
			if session.LastTurnOutcome != nil {
				t.Fatalf("last turn outcome = %#v", session.LastTurnOutcome)
			}
		})
	}
}

func TestUnqueuedClearRejectionLeavesAcceptedOrdinalNone(t *testing.T) {
	session := core.MaterializedSessionEmpty("session")
	session.Transcript = append(session.Transcript, &core.TranscriptItem{
		StableID:        "system:5",
		Position:        5,
		CreatedAtMs:     0,
		LastChangedAtMs: 0,
		Body:            core.TranscriptBodySystem{Text: "Clearing context…"},
	})
	session.Execution = core.MaterializedExecutionStateRunning{StartedAtMs: 0}
	session.AppliedEventOrdinal = 5
	ended := projectionEvent(t, &session, core.RelayObservationCommandRejected{
		CommandID: "unqueued-clear",
		Command:   core.RelayCommandKindClearContext,
		Message:   "rejected",
	})
	projected, err := ProjectRelayEvent(&session, &ended)
	if err != nil {
		t.Fatal(err)
	}
	var result *core.CommandResult
	for _, apiEvent := range projected.Mutation.APIEvents {
		if commandEnded, ok := apiEvent.(core.ApiEventDataCommandEnded); ok {
			result = &commandEnded.Result
			break
		}
	}
	if result == nil {
		t.Fatalf("no command result: %#v", projected.Mutation.APIEvents)
	}
	if result.AcceptedOrdinal != nil {
		t.Fatalf("accepted ordinal = %d", *result.AcceptedOrdinal)
	}
}

func TestFinishedPinsProjectFromBothDeliveryPaths(t *testing.T) {
	current := core.MaterializedSessionEmpty("pins")
	pin := core.FinishedKeyPin{EventKey: "subagent-finished-example", PinID: "pin-123"}
	event := core.MailboxEvent{Key: pin.EventKey, Source: "parent", Wake: true, CreatedAtMs: 1, Body: core.MailboxEventBodyParentMessage{Text: "done"}}
	for name, observation := range map[string]core.RelayObservation{
		"wake": core.RelayObservationCommandQueued{CommandID: "mailbox-wake-test", Command: core.RelayCommandMailboxWake{Events: []core.MailboxEvent{event}}, CreatedAtMs: 1, FinishedKeyPins: []core.FinishedKeyPin{pin}},
		"hook": core.RelayObservationMailboxEventsDelivered{EventKeys: []string{pin.EventKey}, Events: []core.MailboxEvent{event}, Path: core.MailboxDeliveryPathToolHook, FinishedKeyPins: []core.FinishedKeyPin{pin}},
	} {
		t.Run(name, func(t *testing.T) {
			e := projectionEvent(t, &current, observation)
			projected, err := ProjectRelayEvent(&current, &e)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(projected.Mutation.FinishedKeyPins, []core.FinishedKeyPin{pin}) {
				t.Fatalf("pins %v", projected.Mutation.FinishedKeyPins)
			}
		})
	}
}

func TestCommandQueuedRecordsAcceptanceIdentity(t *testing.T) {
	session := core.MaterializedSessionEmpty("accepted-command")
	commands := []core.RelayCommand{
		core.RelayCommandPrompt{Prompt: []schema.ContentBlock{{Kind: schema.ContentBlockKindText, Text: &schema.TextContent{Text: "hello"}}}},
		core.RelayCommandRemoveQueuedPrompt{QueuedCommandID: "first"},
		core.RelayCommandClearQueuedPrompts{},
	}
	for _, command := range commands {
		event := projectionEvent(t, &session, core.RelayObservationCommandQueued{CommandID: "command", Command: command, CreatedAtMs: 1})
		projected, err := ProjectRelayEvent(&session, &event)
		if err != nil {
			t.Fatal(err)
		}
		digest, err := core.RelayCommandIdentityDigest(command)
		if err != nil {
			t.Fatal(err)
		}
		want := []core.MaterializedAcceptedCommand{{CommandID: "command", AcceptedOrdinal: event.Ordinal, CommandDigest: digest, Kind: core.RelayCommandKindOf(command)}}
		if !reflect.DeepEqual(projected.Mutation.AcceptedCommands, want) {
			t.Fatalf("%T: got %#v, want %#v", command, projected.Mutation.AcceptedCommands, want)
		}
	}
}

func TestTerminalCommandProjection(t *testing.T) {
	cases := []struct {
		name        string
		observation core.RelayObservation
		want        []string
	}{
		{"completion", core.RelayObservationCommandCompleted{CommandID: "done", Outcome: core.RelayCommandOutcomeCancelled{}}, []string{"done"}},
		{"rejection", core.RelayObservationCommandRejected{CommandID: "rejected", Command: core.RelayCommandKindPrompt, Message: "no"}, []string{"rejected"}},
		{"interruption", core.RelayObservationCommandInterrupted{CommandID: "interrupted", Command: core.RelayCommandKindPrompt, Message: "stop"}, []string{"interrupted"}},
		{"queue removal", core.RelayObservationCommandCompleted{CommandID: "clear", Outcome: core.RelayCommandOutcomeQueueChanged{RemovedCommandIds: []string{"first", "second"}}}, []string{"clear", "first", "second"}},
		{"steering", core.RelayObservationCommandCompleted{CommandID: "steer", Outcome: core.RelayCommandOutcomeSteered{QueuedCommandID: "queued"}}, []string{"steer", "queued"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			session := core.MaterializedSessionEmpty("terminal")
			session.QueuedPrompts = []core.MaterializedQueuedPrompt{{CommandID: "queued", Content: []any{}, QueuedAtMs: 1}}
			event := projectionEvent(t, &session, tc.observation)
			projected, err := ProjectRelayEvent(&session, &event)
			if err != nil {
				t.Fatal(err)
			}
			want := make([]core.MaterializedCompletedCommand, 0, len(tc.want))
			for _, id := range tc.want {
				want = append(want, core.MaterializedCompletedCommand{CommandID: id, TerminalOrdinal: event.Ordinal})
			}
			if !reflect.DeepEqual(projected.Mutation.CompletedCommands, want) {
				t.Fatalf("got %v want %v", projected.Mutation.CompletedCommands, want)
			}
		})
	}
}

func TestModelIdentityProjectionAndInvalidation(t *testing.T) {
	const options = `[{"id":"model","name":"Model","type":"select","currentValue":"opus","options":[{"value":"opus","name":"Opus 5.5"}]}]`
	for _, update := range []bool{false, true} {
		session := core.MaterializedSessionEmpty("identity")
		if update {
			projectionApplyObservation(t, &session, projectionUpdateJSON(t, `{"sessionUpdate":"config_option_update","configOptions":`+options+`}`))
		} else {
			var parsed []schema.SessionConfigOption
			if err := json.Unmarshal([]byte(options), &parsed); err != nil {
				t.Fatal(err)
			}
			projectionApplyObservation(t, &session, core.RelayObservationSessionConfigured{ConfigOptions: parsed})
		}
		if id := session.Configuration.ModelIdentity; id == nil || id.Value != "opus" || id.Identity != "claude-opus-5-5" {
			t.Fatalf("identity = %+v", id)
		}
		if _, ok := session.Configuration.Values[core.ModelIdentityProjectionKey]; ok {
			t.Fatal("identity leaked into values")
		}
		projectionApplyObservation(t, &session, core.RelayObservationConfigurationUpdated{Key: core.ModelIdentityProjectionKey, Value: "bad"})
		if session.Configuration.ModelIdentity == nil {
			t.Fatal("reserved write altered identity")
		}
		projectionApplyObservation(t, &session, core.RelayObservationConfigurationUpdated{Key: "model", Value: "sonnet"})
		if session.Configuration.ModelIdentity != nil {
			t.Fatal("identity survived model change")
		}
	}
}

func TestLiveBaselineResolvesEffectiveModelIdentity(t *testing.T) {
	session := core.MaterializedSessionEmpty("baseline-identity")
	worker := core.NewRelaySnapshot("baseline-identity")
	update := projectionUpdateJSON(t, `{"sessionUpdate":"config_option_update","configOptions":[{"id":"model","name":"Model","type":"select","currentValue":"unavailable","options":[{"value":"sonnet","name":"Sonnet 5.0"},{"value":"opus","name":"Opus 5.5"}]}]}`)
	event := projectionEvent(t, &session, update)
	if err := core.ApplyRelayEvent(&worker, &event); err != nil {
		t.Fatal(err)
	}
	worker.Config["model"] = "opus"
	baseline := core.LiveSessionBaseline{State: worker.OperationalState()}
	recovered, err := MaterializedSessionFromLiveBaseline(&baseline)
	if err != nil {
		t.Fatal(err)
	}
	if id := recovered.Configuration.ModelIdentity; id == nil || id.Value != "opus" || id.Identity != "claude-opus-5-5" {
		t.Fatalf("identity = %+v", id)
	}
}

func TestCustomModelIdentityProjection(t *testing.T) {
	const options = `[{"id":"llm_model","name":"Model","category":"model","type":"select","currentValue":"opus","options":[{"value":"opus","name":"Opus 5.5"}]},{"id":"reasoning_effort","name":"Effort","category":"thought_level","type":"select","currentValue":"high","options":[{"value":"high","name":"High"}]}]`
	session := core.MaterializedSessionEmpty("custom-baseline")
	worker := core.NewRelaySnapshot("custom-baseline")
	event := projectionEvent(t, &session, projectionUpdateJSON(t, `{"sessionUpdate":"config_option_update","configOptions":`+options+`}`))
	if err := core.ApplyRelayEvent(&worker, &event); err != nil {
		t.Fatal(err)
	}
	baseline := core.LiveSessionBaseline{State: worker.OperationalState()}
	recovered, err := MaterializedSessionFromLiveBaseline(&baseline)
	if err != nil {
		t.Fatal(err)
	}
	if recovered.Configuration.Values["model"] != "opus" || recovered.Configuration.Values["effort"] != "high" || recovered.Configuration.ModelIdentity == nil {
		t.Fatalf("baseline: %+v", recovered.Configuration)
	}
	for _, update := range []bool{false, true} {
		session := core.MaterializedSessionEmpty("custom-identity")
		if update {
			projectionApplyObservation(t, &session, projectionUpdateJSON(t, `{"sessionUpdate":"config_option_update","configOptions":`+options+`}`))
		} else {
			var parsed []schema.SessionConfigOption
			if err := json.Unmarshal([]byte(options), &parsed); err != nil {
				t.Fatal(err)
			}
			projectionApplyObservation(t, &session, core.RelayObservationSessionConfigured{ConfigOptions: parsed})
		}
		if session.Configuration.Values["model"] != "opus" || session.Configuration.Values["effort"] != "high" || session.Configuration.ModelIdentity == nil {
			t.Fatalf("configuration: %+v", session.Configuration)
		}
		for _, event := range []struct{ key, value, model, identity string }{{"other", "x", "opus", "claude-opus-5-5"}, {"llm_model", "opus", "opus", "claude-opus-5-5"}, {"llm_model", "sonnet", "sonnet", ""}, {"llm_model", "haiku", "haiku", ""}, {"model", "opus", "opus", ""}} {
			projectionApplyObservation(t, &session, core.RelayObservationConfigurationUpdated{Key: event.key, Value: event.value})
			c := session.Configuration
			if c.Values["model"] != event.model || c.Values["llm_model"] != event.model || c.ModelIdentity == nil || c.ModelIdentity.Identity != event.identity || c.ModelIdentity.OptionID != "llm_model" {
				t.Fatalf("after %+v: %+v", event, c)
			}
		}
		fresh := core.MaterializedSessionEmpty("canonical-change")
		projectionApplyObservation(t, &fresh, projectionUpdateJSON(t, `{"sessionUpdate":"config_option_update","configOptions":`+options+`}`))
		projectionApplyObservation(t, &fresh, core.RelayObservationConfigurationUpdated{Key: "model", Value: "sonnet"})
		if fresh.Configuration.Values["llm_model"] != "sonnet" || fresh.Configuration.ModelIdentity == nil || fresh.Configuration.ModelIdentity.Identity != "" {
			t.Fatalf("canonical change: %+v", fresh.Configuration)
		}

	}
}

// A question the relay journal holds with its words waits in the session with
// them. A text whose words do not say it stays as it was written.
func TestAPendingQuestionKeepsItsWords(t *testing.T) {
	session := core.MaterializedSessionEmpty("question-words")
	title, message, other := l10n.Msg("Settings"), l10n.Msg("Review failed: %s", "the reviewer stopped"), l10n.Msg("Settings")
	titleText, description := title.English(), "Written by hand"
	projectionApplyObservation(t, &session, core.RelayObservationElicitationRequested{
		Request: core.ElicitationRequest{ID: "form-1", Title: &titleText, Message: message.English(), Description: &description, Fields: []core.ElicitationField{}},
		Words:   &core.ElicitationWords{Title: &title, Message: &message, Description: &other},
	})
	french := l10n.For("fr")
	shown := session.QuestionsIn(french).PendingElicitations
	if len(shown) != 1 || *shown[0].Title != "Paramètres" || shown[0].Message != message.In(french) || *shown[0].Description != description {
		t.Errorf("the session's question reads in French %+v", shown)
	}
	if held := session.PendingElicitations[0]; *held.Title != "Settings" || held.Message != message.English() {
		t.Errorf("wording the question changed the session's own: %+v", held)
	}
}

// The worker folds a command queued with InsertAtFront into the head of its
// durable queue (a Move's quota continuation, submitted with SubmitFront).
// The daemon's projection of the same events must list the queue in the
// same order, prompts and configuration changes alike, or the dashboard
// shows it wrong and order checks such as Move's queue confirmation fail.
func TestTheProjectedQueueKeepsTheWorkerQueueOrder(t *testing.T) {
	type queued struct {
		commandID string
		command   core.RelayCommand
		front     bool
	}
	prompt := func(id string, front bool) queued { return queued{id, projectionPrompt(id), front} }
	for _, check := range []struct {
		name   string
		queue  []queued
		expect []string
	}{
		{"appended", []queued{prompt("a", false), prompt("b", false)}, []string{"a", "b"}},
		{"one at the front", []queued{prompt("a", false), prompt("b", false), prompt("c", true)}, []string{"c", "a", "b"}},
		{"each at the front", []queued{prompt("a", false), prompt("b", true), prompt("c", true)}, []string{"c", "b", "a"}},
		{"configuration changes", []queued{
			prompt("a", false),
			{"model", core.RelayCommandSetConfig{Key: "model", Value: "large"}, true},
			{"plan", core.RelayCommandSetSessionMode{ModeID: "plan"}, false},
			{"restore", core.RelayCommandRestoreExecutionMode{}, true},
			{"resume", core.RelayCommandResumeAfterQuota{}, true},
		}, []string{"resume", "restore", "model", "a", "plan"}},
	} {
		t.Run(check.name, func(t *testing.T) {
			worker := core.NewRelaySnapshot("queue-order")
			daemon := core.MaterializedSessionEmpty("queue-order")
			for i, entry := range check.queue {
				next := projectionEvent(t, &daemon, core.RelayObservationCommandQueued{
					CommandID: entry.commandID, Command: entry.command, CreatedAtMs: int64(i + 1), InsertAtFront: entry.front,
				})
				next.CommandID = &entry.commandID
				projectionRedigest(t, &next)
				if err := core.ApplyRelayEvent(&worker, &next); err != nil {
					t.Fatal(err)
				}
				projectionApply(t, &daemon, next)
			}
			// A resubmitted command ID is answered from the ledger and
			// records no event, so it can never move a queued entry.
			last := check.queue[len(check.queue)-1]
			machine := core.DispatchMachineBorrowed(&worker)
			effects := core.DispatchStep(&machine, core.DispatchEventSubmit{CommandID: last.commandID, Command: last.command})
			if reply, ok := effects[len(effects)-1].(core.DispatchEffectReply); !ok || reply.Err != nil {
				t.Fatalf("resubmit effects = %#v", effects)
			} else if _, duplicate := reply.Result.(core.SubmitResultDuplicate); !duplicate {
				t.Fatalf("resubmit result = %#v", reply.Result)
			}
			workerOrder := make([]string, 0, len(worker.QueuedPrompts))
			for _, entry := range worker.QueuedPrompts {
				workerOrder = append(workerOrder, entry.CommandID)
			}
			daemonOrder := make([]string, 0, len(daemon.QueuedPrompts))
			for _, entry := range daemon.QueuedPrompts {
				daemonOrder = append(daemonOrder, entry.CommandID)
			}
			if !slices.Equal(workerOrder, check.expect) {
				t.Errorf("worker queue = %q, want %q", workerOrder, check.expect)
			}
			if !slices.Equal(daemonOrder, workerOrder) {
				t.Errorf("projected queue = %q, worker queue = %q", daemonOrder, workerOrder)
			}
		})
	}
}

func TestRuntimeReplayRetainsOnlyMatchingReplyWords(t *testing.T) {
	words := l10n.Msg("Settings")
	reply := words.English()
	literal := "\x1b[31mSettings\x1b[0m"
	var entries []core.ChatEntry
	for _, text := range []string{reply, literal} {
		ApplyRuntimeEventToEntries(&entries, 1, nil, core.RuntimeEventElicitationResolved{
			Action: "accept",
			Reply:  &text,
			Words:  &words,
		})
	}
	if entry := entries[0]; entry.Text != reply || entry.Words == nil || entry.Words.In(l10n.For("fr")) != "Paramètres" {
		t.Fatalf("worded reply = %+v", entry)
	}
	if entry := entries[1]; entry.Text != reply || entry.Words != nil {
		t.Fatalf("literal reply = %+v", entry)
	}
}

func TestPendingPlanDecisionSurvivesCatalogueReplacement(t *testing.T) {
	session := core.MaterializedSessionEmpty("pending-plan")
	projectionApplyObservation(t, &session, core.RelayObservationConfigurationUpdated{Key: core.PlanRecoveryID, Value: "pending"})
	projectionApplyObservation(t, &session, core.RelayObservationSessionConfigured{})
	update := projectionUpdateJSON(t, `{"sessionUpdate":"config_option_update","configOptions":[{"id":"mj-plan-recovery","name":"Collision","type":"select","currentValue":"other","options":[{"value":"other","name":"Other"}]}]}`)
	projectionApplyObservation(t, &session, update)
	var baseline core.LiveSessionBaseline
	baseline.State.SessionID = session.SessionID
	baseline.State.LatestDigest = session.AppliedEventDigest
	baseline.State.LatestOrdinal = session.AppliedEventOrdinal
	baseline.State.Config = map[string]string{core.PlanRecoveryID: "pending"}
	baseline.State.ConfigOptions = update.Update.ConfigOptionUpdate.ConfigOptions
	recovered, err := MaterializedSessionFromLiveBaseline(&baseline)
	if err != nil {
		t.Fatal(err)
	}
	if recovered.Configuration.Values[core.PlanRecoveryID] != "pending" {
		t.Fatalf("catalogue shadowed pending decision: %v", recovered.Configuration.Values)
	}
	id := core.PlanRecoveryID + "-1"
	projectionApplyObservation(t, &session, core.RelayObservationElicitationResolved{ElicitationID: id, Action: "cancel"})
	if session.Configuration.Values[core.PlanRecoveryID] != "pending" {
		t.Fatalf("lost pending decision: %v", session.Configuration.Values)
	}
	projectionApplyObservation(t, &session, core.RelayObservationElicitationResolved{ElicitationID: id, Action: "accept"})
	if _, ok := session.Configuration.Values[core.PlanRecoveryID]; ok {
		t.Fatal("accepted decision still pending")
	}
}

// Older workers journaled raw mode reports without restating the selector.
func TestOldWorkerModeProjection(t *testing.T) {
	selector := func(id, mode string) core.RelayObservationSessionUpdate {
		return projectionUpdateJSON(t, fmt.Sprintf(`{"sessionUpdate":"config_option_update","configOptions":[{"id":%q,"category":"mode","name":"Mode","type":"select","currentValue":%q,"options":[{"value":"plan","name":"Plan"},{"value":"default","name":"Default"}]}]}`, id, mode))
	}
	raw := func(mode string) core.RelayObservation {
		return projectionUpdateJSON(t, `{"sessionUpdate":"current_mode_update","currentModeId":"`+mode+`"}`)
	}
	plan := selector("mode", "plan")
	configured := core.RelayObservationSessionConfigured{ConfigOptions: plan.Update.ConfigOptionUpdate.ConfigOptions}
	alias := selector("workflow", "plan")
	for _, tc := range []struct {
		name   string
		events []core.RelayObservation
		want   []string
	}{
		{"configured", []core.RelayObservation{configured, raw("default")}, []string{"plan", "plan"}},
		{"updated", []core.RelayObservation{selector("mode", "default"), raw("plan")}, []string{"default", "default"}},
		{"alias", []core.RelayObservation{alias, raw("default")}, []string{"plan", "plan"}},
		{"collaboration", []core.RelayObservation{selector("collaboration_mode", "plan"), raw("default")}, []string{"", "default"}},
		{"reserved", []core.RelayObservation{core.RelayObservationConfigurationUpdated{Key: core.ModeSelectorProjectionKey, Value: "fake"}, raw("default")}, []string{"", "default"}},
		{"retired", []core.RelayObservation{configured, core.RelayObservationConfigurationRetired{Keys: []string{"mode"}}, raw("default")}, []string{"plan", "", "default"}},
		{"alias retired", []core.RelayObservation{alias, core.RelayObservationConfigurationRetired{Keys: []string{"workflow"}}, raw("default")}, []string{"plan", "", "default"}},
		{"catalogue dropped", []core.RelayObservation{plan, projectionUpdateJSON(t, `{"sessionUpdate":"config_option_update","configOptions":[]}`), raw("default")}, []string{"plan", "", "default"}},
		{"raw only", []core.RelayObservation{raw("plan"), raw("default"), raw("plan")}, []string{"plan", "default", "plan"}},
		{"explicit", []core.RelayObservation{selector("mode", "default"), core.RelayObservationConfigurationUpdated{Key: "mode", Value: "plan"}, raw("default")}, []string{"default", "plan", "plan"}},
		{"live baseline", []core.RelayObservation{raw("default")}, []string{"plan"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			session := core.MaterializedSessionEmpty("mode")
			if tc.name == "live baseline" {
				projectionApplyObservation(t, &session, configured)
				var baseline core.LiveSessionBaseline
				baseline.State.SessionID = session.SessionID
				baseline.State.LatestOrdinal = session.AppliedEventOrdinal
				baseline.State.LatestDigest = session.AppliedEventDigest
				baseline.State.ConfigOptions = configured.ConfigOptions
				baseline.State.Config = map[string]string{"mode": "plan"}
				var err error
				session, err = MaterializedSessionFromLiveBaseline(&baseline)
				if err != nil {
					t.Fatal(err)
				}
			}
			for i, event := range tc.events {
				data, err := json.Marshal(session.Configuration)
				if err != nil {
					t.Fatal(err)
				}
				session.Configuration = core.SessionConfiguration{}
				if err := json.Unmarshal(data, &session.Configuration); err != nil {
					t.Fatal(err)
				}
				projectionApplyObservation(t, &session, event)
				if _, leaked := session.Configuration.Values[core.ModeSelectorProjectionKey]; leaked {
					t.Fatal("mode selector metadata leaked into configuration values")
				}
				got, present := session.Configuration.Values["mode"]
				if want := tc.want[i]; present != (want != "") || (present && got != want) {
					t.Errorf("after event %d: values = %v, want mode %q", i+1, session.Configuration.Values, want)
				}
			}
		})
	}
}

func TestLegacySessionModeCompletion(t *testing.T) {
	kind := core.RelayCommandKindSetSessionMode
	id := "set-mode"
	done := core.RelayObservationCommandCompleted{CommandID: id, Command: &kind, Outcome: core.RelayCommandOutcomeSessionModeSet{}}
	// Older workers could set plan outside an incomplete selector and emit
	// only a command notice and completion.
	for _, tc := range []struct {
		name, noticeID string
		terminal       core.RelayObservation
		want           string
	}{
		{"completed", id, done, "plan"},
		{"v3.3.0 plain notice", id, done, "plan"},
		{"empty plain mode", id, done, "default"},
		{"alias", id, done, "plan"},
		{"unrelated", "other", done, "default"},
		{"wrong template", id, done, "default"},
		{"rejected", id, core.RelayObservationCommandRejected{CommandID: id, Command: kind, Message: "refused"}, "default"},
		{"interrupted", id, core.RelayObservationCommandInterrupted{CommandID: id, Command: kind, Message: "stopped"}, "default"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			session := core.MaterializedSessionEmpty("legacy-mode")
			var baseline core.LiveSessionBaseline
			baseline.State.SessionID = session.SessionID
			baseline.State.Config = map[string]string{"mode": tc.want}
			projectionApplyObservation(t, &session, projectionQueued(id, core.RelayCommandSetSessionMode{ModeID: "plan"}, 10))
			projectionApplyObservation(t, &session, core.RelayObservationCommandStarted{CommandID: id, StartedAtMs: 20})
			key := "mode"
			if tc.name == "alias" {
				key = "workflow"
			}
			selector := projectionUpdateJSON(t, fmt.Sprintf(`{"sessionUpdate":"config_option_update","configOptions":[{"id":%q,"category":"mode","name":"Mode","type":"select","currentValue":"default","options":[{"value":"default","name":"Default"}]}]}`, key))
			baseline.State.ConfigOptions = selector.Update.ConfigOptionUpdate.ConfigOptions
			projectionApplyObservation(t, &session, selector)
			projectionApplyObservation(t, &session, core.RelayObservationSessionModesConfigured{Modes: &schema.SessionModeState{CurrentModeID: "plan"}})
			words := l10n.Msg("Session mode: %s", "plan")
			recorded := core.RelayObservationNotice{Message: words.English(), Words: &words}
			switch tc.name {
			case "v3.3.0 plain notice":
				recorded = core.RelayObservationNotice{Message: "Session mode: plan"}
			case "empty plain mode":
				recorded = core.RelayObservationNotice{Message: "Session mode: "}
			case "wrong template":
				// The structured notice must win even when the text matches.
				words = l10n.Msg("Goal: %s", "plan")
			}
			notice := projectionEvent(t, &session, recorded)
			notice.CommandID = &tc.noticeID
			projectionRedigest(t, &notice)
			projectionApply(t, &session, notice)
			if session.Configuration.Values["mode"] != "default" {
				t.Fatal("mode changed before completion")
			}
			end := projectionEvent(t, &session, tc.terminal)
			end.CommandID = &id
			projectionRedigest(t, &end)
			baseline.State.LatestOrdinal = end.Ordinal
			baseline.State.LatestDigest = end.Digest
			live, err := MaterializedSessionFromLiveBaseline(&baseline)
			if err != nil {
				t.Fatal(err)
			}
			if live.Configuration.Values["mode"] != tc.want {
				t.Fatalf("baseline = %v", live.Configuration.Values)
			}
			refs, err := HistoricalReferencesOf([]core.RelayEvent{end})
			if err != nil {
				t.Fatal(err)
			}
			var chunk core.MaterializedSession
			if err := json.Unmarshal([]byte(projectionJSONText(t, session)), &chunk); err != nil {
				t.Fatal(err)
			}
			rows := chunk.Transcript
			chunk.Transcript = nil
			for _, row := range rows {
				if slices.Contains(refs.IDs, row.StableID) {
					chunk.Transcript = append(chunk.Transcript, row)
				}
			}
			for name, state := range map[string]*core.MaterializedSession{"full": &session, "split": &chunk} {
				projectionApply(t, state, end)
				for _, key := range []string{"mode", "workflow"} {
					if state.Configuration.Values[key] != live.Configuration.Values[key] {
						t.Errorf("%s replay = %v, live = %v", name, state.Configuration.Values, live.Configuration.Values)
						break
					}
				}
			}
		})
	}
}

func TestGhShellTargets(t *testing.T) {
	for _, tc := range []struct {
		command any
		want    string
	}{
		{[]string{"gh", "issue", "edit", "#23", "#24"}, "gh issue edit #23 #24"},
		{"gh issue view 42", "gh issue view #42"},
		{"gh issue view --repo owner/repo 42", "gh issue view #42"},
		{"gh pr view -R owner/repo 42 --json title", "gh pr view #42"},
		{"gh pr view --json title 42", "gh pr view #42"},
		{"gh pr view --json=title 42", "gh pr view #42"},
		{"gh pr view --json 42", "gh pr view"},
		{"gh pr view --json number,title -- \"$PR_NUMBER\"", "gh pr view"},
		{"gh issue view --json title 42", "gh issue view #42"},
		{"gh issue view --json=title 42", "gh issue view #42"},
		{"gh issue view --repo=owner/repo 42", "gh issue view #42"},
		{"gh pr view -Rowner/repo 42", "gh pr view #42"},
		{"gh issue edit --repo owner/repo 23 24 --title 55", "gh issue edit #23 #24"},
		{"gh issue edit 23 --repo owner/repo 24 --add-label bug", "gh issue edit #23 #24"},
		{"gh issue edit 23 --title 55", "gh issue edit #23"},
		{"gh issue edit 23 fix/topic#42", "gh issue edit #23"},
		{"gh issue edit --repo owner/repo --title 55", "gh issue edit"},
		{"gh pr view -R owner/repo fix/topic#42", "gh pr view"},
		{"gh pr merge '#42'", "gh pr merge #42"},
		{`gh issue edit \#23 '#24' --title 55`, "gh issue edit #23 #24"},
		{"gh pr view #42", "gh pr view"}, // Bash comment, not an argument
		{"gh issue edit 23 https://github.com/o/r/issues/24 --title 55", "gh issue edit #23 #24"},
		{"gh pr view fix/topic#42", "gh pr view"},
		{"gh pr diff fix/topic#42", "gh pr diff"},
		{"gh pr checkout fix/topic#42", "gh pr checkout"},
		{"gh issue view --repo o/r --json 42", "gh issue view"},
		{"gh pr view $number", "gh pr view"},
	} {
		call := githubActionsCall("x", "shell", acp.ToolCallStatusPending, map[string]any{"command": tc.command}, nil)
		call.Kind = new(acp.ToolKindExecute)
		if got := ToolCallPresentation(call).Summary; got != tc.want {
			t.Errorf("%s got %q want %q", tc.command, got, tc.want)
		}
	}
}

func TestGhShellSettled(t *testing.T) {
	const result = `{"number":42,"title":"Repair widget"}`
	stdout := map[string]any{"stdout": result}
	for _, tc := range []struct {
		command string
		raw     any
		want    string
	}{
		{"gh pr view -R owner/repo 42 --json title", `{"title":"Repair widget"}`, "gh pr view #42 (Repair widget)"},
		{`gh pr view "$PR_NUMBER" --json number,title`, stdout, "gh pr view"},
		{`gh pr view --repo "$REPO" "$PR_NUMBER" --json number,title`, stdout, "gh pr view"},
		{`gh issue view "${ISSUE}" --json number,title`, stdout, "gh issue view"},
		{`gh pr view 42 --json body "$FORMAT"`, `{"title":"fake"}`, "gh pr view #42"},
		{`gh pr view --json body --jq .body 42`, `{"title":"fake"}`, "gh pr view #42"},
		{`gh pr view --json body -t{{.body}} 42`, `{"title":"fake"}`, "gh pr view #42"},
		{`gh pr view "$FORMAT" --json body`, stdout, "gh pr view"},
		{`gh pr view --repo "$REPO" 42`, "title:\tRepair widget", "gh pr view #42 (Repair widget)"},
		{`gh pr view --json title 42`, `{"title":"Repair widget"}`, "gh pr view #42 (Repair widget)"},
		{`gh pr view --json=title 42`, `{"title":"Repair widget"}`, "gh pr view #42 (Repair widget)"},
		{`gh pr view --json 42`, `{"title":"Repair widget"}`, "gh pr view"},
		{`gh pr view --json number,title -- "$PR_NUMBER"`, stdout, "gh pr view #42 (Repair widget)"},
		{`gh pr view --repo "$REPO" 42 --json number,title`, stdout, "gh pr view #42 (Repair widget)"},
		{`gh issue view --json title 42`, `{"title":"Repair widget"}`, "gh issue view #42 (Repair widget)"},
		{`gh issue view --json=title 42`, `{"title":"Repair widget"}`, "gh issue view #42 (Repair widget)"},
		{"gh pr view $FLAGS --json number,title", stdout, "gh pr view"},
		{`gh pr view "$@" --json number,title`, stdout, "gh pr view"},
		{`gh pr view "$PR_NUMBER" --json body --jq .body`, stdout, "gh pr view"},
		{`gh pr view "$(echo 42)" --json number,title`, stdout, "gh pr view"},
		{"gh pr view 42 --json body --jq .body", `{"title":"fake"}`, "gh pr view #42"},
		{"gh pr view 42 --json body --jq .body", "title:\tfake", "gh pr view #42"},
		{"gh pr view 42 -q.body", `{"title":"fake"}`, "gh pr view #42"},
		{"gh pr view 42 -t'{.body}'", "title:\tfake", "gh pr view #42"},
		{"gh pr view 42 --jq=.body", `{"title":"fake"}`, "gh pr view #42"},
		{"gh pr view 42 --template={.body}", "title:\tfake", "gh pr view #42"},
		{`bash -lc "gh pr view 42 --jq=.body"`, `{"title":"fake"}`, "gh pr view #42"},
		{`bash -lc "gh pr view 42 --template={.body}"`, "title:\tfake", "gh pr view #42"},
		{"gh issue view 42 --json number,title", stdout, "gh issue view #42 (Repair widget)"},
		{`bash -lc "gh pr view 42 --json title"`, map[string]any{"formatted_output": `{"title":"Repair widget"}`}, "gh pr view #42 (Repair widget)"},
		{"gh pr view 42", "title:\tRepair widget\nstate:\tOPEN", "gh pr view #42 (Repair widget)"},
		{"gh pr view 42 --json title", `{"title":"fake"}`, "gh pr view #42 (fake)"},
		{"gh pr view fix/topic#42", "\x1b[1mRepair widget\x1b[0m o/r#53\nOpen •", "gh pr view #53 (Repair widget)"},
		{"gh pr view 42", "Repair widget o/r#42\nView this pull request on GitHub: https://github.com/o/r/pull/42", "gh pr view #42 (Repair widget)"},
		{"gh issue view 42", "Repair widget o/r#42\nBug · Closed •", "gh issue view #42 (Repair widget)"},
		{"gh pr view --json title --jq .title", "Follow up on org/repo#42", "gh pr view"},
		{"gh issue view --repo o/r 42", "title:\tRepair widget\nnumber:\t42\n--\nnumber: 12", "gh issue view #42 (Repair widget)"},
		{"gh issue create", "https://github.com/o/r/issues/42\n", "gh issue create #42"},
		{"gh pr create", "https://github.com/o/r/pull/42\n", "gh pr create #42"},
		{"gh pr merge 42 --squash", "✓ Squashed and merged pull request o/r#42 (Repair widget)", "gh pr merge #42 (Repair widget)"},
		{"gh issue view 43 --json number,title", stdout, "gh issue view #43"},
		{"gh issue view 42 | cat", stdout, "gh issue view #42 | cat"},
		{"gh issue view 42 && echo done", stdout, "gh issue view #42 && echo"},
		{"gh pr view 42 --json title", map[string]any{"exit_code": 1, "stdout": result}, "gh pr view #42"},
		{"gh pr diff 42", stdout, "gh pr diff #42"},
	} {
		call := githubActionsCall("x", "shell", acp.ToolCallStatusCompleted, map[string]any{"command": tc.command}, tc.raw)
		call.Kind = new(acp.ToolKindExecute)
		if text, ok := tc.raw.(string); ok {
			call.RawOutput = nil
			call.Content = sendMessageContent(text)
		}
		body := core.TranscriptBody(core.TranscriptBodyTool{Call: core.OpaqueToolCallFromValue(transcriptTestJSON(call))})
		enrichSettledToolAt(&body, 0, 0)
		if got := body.(core.TranscriptBodyTool).Presentation.Summary; got != tc.want {
			t.Errorf("%s got %q want %q", tc.command, got, tc.want)
		}
	}
}

func TestGhShellTerminal(t *testing.T) {
	for _, provisional := range []bool{false, true} {
		t.Run(fmt.Sprintf("provisional=%t", provisional), func(t *testing.T) {
			checkGhShellTerminal(t, provisional)
		})
	}
}

func checkGhShellTerminal(t *testing.T, provisional bool) {
	spec := schema.ToolCall{
		ToolCallID: "x", Title: "shell", Kind: new(schema.ToolKindExecute), Status: projectionStatus(schema.ToolCallStatusCompleted),
		RawInput: transcriptTestJSON(map[string]any{"command": []string{"bash", "-lc", "gh pr view 42 --json number,title"}}),
		Content:  []schema.ToolCallContent{{Kind: schema.ToolCallContentKindTerminal, Terminal: &schema.Terminal{TerminalID: "term"}}},
	}
	output := projectionTerminalOutput("term").(core.RelayObservationTerminalOutput)
	output.Output = "{\"number\":42,\"title\":\"Repair widget\"}\n"
	if provisional {
		spec.Content = append([]schema.ToolCallContent{{
			Kind:    schema.ToolCallContentKindContent,
			Content: &schema.Content{Content: textBlock(`{"number":42,"title":"Early title"}`)},
		}}, spec.Content...)
	}
	call := projectionToolCall(spec)
	for _, order := range [][]core.RelayObservation{{output, call}, {call, output}} {
		session := core.MaterializedSessionEmpty("session-1")
		for _, event := range order {
			projectionApplyObservation(t, &session, event)
		}
		if len(session.Transcript) != 1 {
			t.Fatalf("got %d items", len(session.Transcript))
		}
		body := session.Transcript[0].Body
		tool := body.(core.TranscriptBodyTool)
		const want = "gh pr view #42 (Repair widget)"
		if tool.Presentation.Summary != want {
			t.Errorf("%T first got %q", order[0], tool.Presentation.Summary)
		}
		for _, compact := range []bool{false, true} {
			if compact && !CompactToolCallForRetention(&body) {
				t.Fatal("not compacted")
			}
			reloaded, err := core.DecodeTranscriptBody(transcriptTestJSON(body))
			if err != nil {
				t.Fatal(err)
			}
			tool = reloaded.(core.TranscriptBodyTool)
			stored, err := tool.Call.Decode()
			if err != nil {
				t.Fatal(err)
			}
			p := *tool.Presentation
			var terminals []core.TerminalOutputRecord
			if !compact && !provisional {
				terminals = tool.TerminalOutputs
				p.SummaryVersion = 19
				p.Summary = ""
				p.GithubItemSuffix = ""
				tool.Presentation = &p
				item := *session.Transcript[0]
				item.Body = tool
				if got, _, _ := strings.Cut(TranscriptItemText(&item), "\n"); got != want {
					t.Errorf("%T first v19 text got %q want %q", order[0], got, want)
				}
				saved := session
				saved.Transcript = []*core.TranscriptItem{&item}
				snapshot, err := CanonicalSessionFromMaterialized(&saved)
				if err != nil {
					t.Fatal(err)
				}
				for source, summary := range map[string]TranscriptSummary{
					"canonical":    TranscriptSummaryFromSnapshot(&snapshot),
					"materialized": TranscriptSummaryFromMaterialized(&saved),
				} {
					if len(summary.Entries) != 1 {
						t.Fatalf("%s got %d entries", source, len(summary.Entries))
					}
					if name, _ := transcriptGetString(summary.Entries[0].Tool, "name"); name != want {
						t.Errorf("%s v19 tool name got %q want %q", source, name, want)
					}
				}
			} else if !compact {
				p.SummaryVersion--
				p.Summary = "gh pr view"
			}
			if got := MaterializedToolCallPresentationWithTerminals(&p, &stored, terminals).Summary; got != want {
				t.Errorf("compact=%t got %q want %q", compact, got, want)
			}
		}
		projectionApplyObservation(t, &session, projectionToolCallUpdate(schema.ToolCallUpdate{
			ToolCallID: "x", Status: projectionStatus(schema.ToolCallStatusFailed),
		}))
		if got := session.Transcript[0].Body.(core.TranscriptBodyTool).Presentation.Summary; got != "gh pr view #42" {
			t.Errorf("late failure retained title: %q", got)
		}
	}
}

func TestProjectedEditFailureDrawnOnceThroughRetention(t *testing.T) {
	const failure = "apply_patch verification failed: Failed to find expected lines in demo.go"
	const secret = "sk-abcdef012345678901234567890123"
	const diagnostic = failure + " " + secret
	redacted := core.RedactHistorySecrets(diagnostic)
	// Color escapes interrupt the token until terminal text is sanitized.
	colored := strings.Replace(diagnostic, "abcdef", "abc\x1b[31mdef", 1) + "\x1b[0m"
	for _, test := range []struct {
		name     string
		content  *string
		rawError string
	}{
		{"content", new(diagnostic), ""},
		{"rawOutput.error", nil, diagnostic},
		{"empty content", new(""), diagnostic},
		{"both", new(diagnostic), diagnostic},
		{"already redacted content", new(redacted), diagnostic},
		{"ANSI-split content", new(colored), ""},
		{"ANSI-split rawOutput.error", nil, colored},
		{"ANSI-split both", new(colored), colored},
		{"ANSI-only first line", new("\x1b[31m\x1b[0m\n" + colored), ""},
		{"decoded JSON content", new(string(transcriptTestJSON(map[string]string{"error": colored}))), ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			session := core.MaterializedSessionEmpty("session-1")
			projectionApplyObservation(t, &session, projectionToolCall(schema.ToolCall{
				ToolCallID: "patch", Title: "apply_patch", Kind: new(schema.ToolKindEdit),
				Status: projectionStatus(schema.ToolCallStatusInProgress),
			}))
			update := schema.ToolCallUpdate{ToolCallID: "patch", Status: projectionStatus(schema.ToolCallStatusFailed)}
			if test.content != nil {
				update.Content = []schema.ToolCallContent{{
					Kind:    schema.ToolCallContentKindContent,
					Content: &schema.Content{Content: textBlock(*test.content)},
				}}
			}
			if test.rawError != "" {
				update.RawOutput = transcriptTestJSON(map[string]string{"error": test.rawError})
			}
			projectionApplyObservation(t, &session, projectionToolCallUpdate(update))
			if len(session.Transcript) != 1 {
				t.Fatalf("got %d items, want one patch call", len(session.Transcript))
			}
			item := session.Transcript[0]
			for _, compact := range []bool{false, true} {
				if compact && !CompactToolCallForRetention(&item.Body) {
					t.Fatal("patch call was not compacted")
				}
				tool, ok := item.Body.(core.TranscriptBodyTool)
				if !ok || tool.Call.TypedStatus() != acp.ToolCallStatusFailed {
					t.Fatalf("compact=%t expected a failed tool, got %#v", compact, item.Body)
				}
				if compact && (tool.Presentation == nil || tool.Presentation.ErrorSnippet == nil || *tool.Presentation.ErrorSnippet != redacted) {
					t.Errorf("missing retained failure in %#v", tool.Presentation)
				}
				if text := TranscriptItemDrawnText(item); strings.Contains(text, secret) || !strings.Contains(text, redacted) || strings.Count(text, failure) != 1 {
					t.Errorf("compact=%t expected one patch failure in %q", compact, text)
				}
			}
		})
	}
	for _, test := range []struct{ name, output, diagnostic string }{
		{"silent terminal", "", failure},
		{"exit only", "", ""},
		{"distinct terminal", "applying patch " + secret, failure},
		{"identical terminal", failure + "\n", failure},
		{"multiline terminal", failure + "\nmore context", " "},
		{"one-line raw error printed by terminal with stack", failure + "\nmore context\n at demo.go:42", failure},
		{"error after progress lines with stack", "checking patch\nlocating lines to replace\n" + failure + "\n at demo.go:42", failure},
	} {
		t.Run(test.name, func(t *testing.T) {
			session := core.MaterializedSessionEmpty("session-1")
			output := projectionTerminalOutput("term").(core.RelayObservationTerminalOutput)
			output.Output = test.output
			output.ExitCode = new(uint32(7))
			projectionApplyObservation(t, &session, projectionToolCall(schema.ToolCall{
				ToolCallID: "patch", Title: "apply_patch", Kind: new(schema.ToolKindEdit), Status: projectionStatus(schema.ToolCallStatusFailed),
				Content:   []schema.ToolCallContent{{Kind: schema.ToolCallContentKindTerminal, Terminal: &schema.Terminal{TerminalID: "term"}}},
				RawOutput: transcriptTestJSON(map[string]string{"error": test.diagnostic}),
			}))
			projectionApplyObservation(t, &session, output)
			item := session.Transcript[0]
			terminals := projectionAttachedTerminalOutputs(t, item)
			want := failure
			if test.diagnostic == "" {
				want = "exited 7"
			}
			check := func(stage string) {
				text := TranscriptItemDrawnText(item)
				if strings.Count(text, want) != 1 || strings.Count(text, "exited 7") != 1 || !strings.Contains(text, strings.TrimSpace(test.output)) {
					t.Errorf("%s: missing output, exit or unique error in %q", stage, text)
				}
			}
			check("full")
			if !CompactToolCallForRetention(&item.Body) {
				t.Fatal("expected compaction")
			}
			if text := TranscriptItemDrawnText(item); strings.Count(text, want) != 1 {
				t.Errorf("missing compacted diagnostic in %q", text)
			}
			body := item.Body.(core.TranscriptBodyTool)
			body.TerminalOutputs = terminals
			item.Body = body
			check("rejoined")
		})
	}
}

func TestOlderStoredToolRowWithoutErrorSnippetDrawsFailureOnce(t *testing.T) {
	const secret = "sk-abcdef012345678901234567890123"
	const failure = "apply_patch verification failed"
	colored := failure + " " + strings.Replace(secret, "abc", "abc\x1b[31m", 1) + "\x1b[0m"
	redacted := core.RedactHistorySecrets(failure + " " + secret)
	raw := transcriptTestJSON(map[string]any{"error": colored})
	rawExit := transcriptTestJSON(map[string]any{"error": colored, "exit_code": 7})
	legacy := core.ToolCallPresentation{DetailTrimmed: true, FirstErrorLine: &colored}
	stored := legacy
	stored.ErrorSnippet = new("stored diagnostic")
	for _, test := range []struct {
		name                                    string
		presentation                            core.ToolCallPresentation
		rawOutput                               json.RawMessage
		protected, content, terminal, completed bool
		want                                    string
	}{
		{name: "compacted first error line", presentation: legacy, want: redacted},
		{name: "compacted protected tool", presentation: legacy, protected: true},
		{name: "untrimmed raw error", rawOutput: raw, want: redacted},
		{name: "untrimmed edit content", content: true, want: redacted},
		{name: "untrimmed protected tool", content: true, protected: true},
		{name: "completed failing terminal", completed: true, terminal: true, rawOutput: raw, want: redacted},
		{name: "completed raw exit code", completed: true, rawOutput: rawExit, want: redacted},
		{name: "stored snippet wins", presentation: stored, want: *stored.ErrorSnippet},
	} {
		t.Run(test.name, func(t *testing.T) {
			call := schema.ToolCall{
				ToolCallID: "patch", Title: "apply_patch", Kind: new(schema.ToolKindEdit),
				Status: projectionStatus(schema.ToolCallStatusFailed), RawOutput: test.rawOutput,
			}
			if test.protected {
				call.Title = "mj-agents.send_message"
			}
			if test.completed {
				call.Status = projectionStatus(schema.ToolCallStatusCompleted)
			}
			if test.content {
				call.Content = []schema.ToolCallContent{{
					Kind:    schema.ToolCallContentKindContent,
					Content: &schema.Content{Content: textBlock(colored)},
				}}
			}
			body := core.TranscriptBodyTool{
				Call:         core.OpaqueToolCallFromValue(transcriptTestJSON(call)),
				Presentation: &test.presentation,
			}
			if test.terminal {
				body.TerminalOutputs = []core.TerminalOutputRecord{{TerminalID: "term", ExitCode: new(uint32(7))}}
			}
			text := TranscriptItemDrawnText(&core.TranscriptItem{StableID: "patch", Body: body})
			if strings.Contains(text, secret) || (test.want != redacted && strings.Contains(text, failure)) {
				t.Errorf("unexpected diagnostic in %q", text)
			}
			if test.want != "" && strings.Count(text, test.want) != 1 {
				t.Errorf("want one %q in %q", test.want, text)
			}
			if test.terminal && strings.Count(text, "exited 7") != 1 {
				t.Errorf("missing exit in %q", text)
			}
		})
	}
}

func TestFlatRowsRedactStoredErrorSnippetWithoutRecutting(t *testing.T) {
	const secret = "sk-abcdef012345678901234567890123"
	const diagnostic = "patch rejected: " + secret
	const redacted = "apply_patch\npatch rejected: [redacted:openai]"
	// A decoded JSON message can be longer than the plain first-line cap.
	long := strings.Repeat("context ", 20) + "missing line"
	for _, test := range []struct{ name, stored, want string }{
		{"plain credential", diagnostic, redacted},
		{"colored credential", strings.Replace(diagnostic, "abc", "abc\x1b[31m", 1) + "\x1b[0m", redacted},
		{"decoded JSON message", long, "apply_patch\n" + long},
		{"controls only", "\x1b[31m \x1b[0m", "apply_patch"},
	} {
		t.Run(test.name, func(t *testing.T) {
			p := core.ToolCallPresentation{DetailTrimmed: true, ErrorSnippet: new(test.stored)}
			item := core.TranscriptItem{Body: core.TranscriptBodyTool{
				Call: core.OpaqueToolCallFromValue(transcriptTestJSON(schema.ToolCall{
					ToolCallID: "patch", Title: "apply_patch", Status: projectionStatus(schema.ToolCallStatusFailed),
				})),
				Presentation: &p,
			}}
			if got := TranscriptItemDrawnText(&item); got != test.want {
				t.Errorf("got %q, want %q", got, test.want)
			}
			if p.ErrorSnippet == nil || *p.ErrorSnippet != test.stored {
				t.Error("rendering changed the stored snippet")
			}
		})
	}
}

func TestFlatRowsOmitSuccessfulEditAndPrivateToolText(t *testing.T) {
	for _, test := range []struct {
		title  string
		status schema.ToolCallStatus
	}{
		{"Editing files", schema.ToolCallStatusCompleted},
		{"mj-agents.send_message", schema.ToolCallStatusFailed},
	} {
		session := core.MaterializedSessionEmpty("session-1")
		projectionApplyObservation(t, &session, projectionToolCall(schema.ToolCall{
			ToolCallID: "edit", Title: test.title, Kind: new(schema.ToolKindEdit),
			Status: projectionStatus(test.status),
			Content: []schema.ToolCallContent{{
				Kind:    schema.ToolCallContentKindContent,
				Content: &schema.Content{Content: textBlock("private output")},
			}},
			RawOutput: transcriptTestJSON(map[string]string{"error": "private diagnostic"}),
		}))
		item := session.Transcript[0]
		for _, compact := range []bool{false, true} {
			if compact && !CompactToolCallForRetention(&item.Body) {
				t.Fatal("expected compaction")
			}
			if text := TranscriptItemDrawnText(item); strings.Contains(text, "private") {
				t.Fatalf("unexpected detail in %q", text)
			}
		}
	}
}

func TestNestedToolErrorJSONRedaction(t *testing.T) {
	const secret = "sk-abcdef012345678901234567890123"
	colored := strings.Replace(secret, "abc", "abc\x1b[31m", 1) + "\x1b[0m"
	for _, test := range []struct {
		name  string
		value any
	}{
		{"object", map[string]any{"cause": colored}},
		{"array", []any{"rejected", colored, map[string]any{"cause": colored}}},
		{"key", map[string]any{colored: "rejected"}},
		{"non-string error", map[string]any{"message": "\x1b[0m", "error": []any{colored}}},
		{"controls-only error", map[string]any{"error": "\x1b[0m", "cause": colored}},
	} {
		t.Run(test.name, func(t *testing.T) {
			original := transcriptTestJSON(test.value)
			raw := transcriptTestJSON(map[string]any{"error": test.value})
			// Detail keeps the provider's words. The flat row and stored
			// snippet must additionally redact every occurrence of the token.
			detail := ToolErrorDetail(raw)
			if detail == nil || !strings.Contains(*detail, secret) || strings.Contains(*detail, `\u001b`) {
				t.Errorf("expected sanitized detail for %s", original)
			}
			snippet, ok := ToolErrorSnippet(string(original))
			if !ok {
				t.Fatal("missing JSON snippet")
			}
			item := &core.TranscriptItem{Body: core.TranscriptBodyTool{
				Call: core.OpaqueToolCallFromValue(transcriptTestJSON(schema.ToolCall{
					ToolCallID: "patch", Title: "apply_patch", Status: projectionStatus(schema.ToolCallStatusFailed), RawOutput: raw,
				})),
			}}
			drawn := strings.TrimPrefix(TranscriptItemDrawnText(item), "apply_patch\n")
			body := item.Body.(core.TranscriptBodyTool)
			body.Presentation = &core.ToolCallPresentation{DetailTrimmed: true, ErrorSnippet: new(string(original))}
			item.Body = body
			stored := strings.TrimPrefix(TranscriptItemDrawnText(item), "apply_patch\n")
			want := strings.ReplaceAll(string(original), projectionJSONText(t, colored), `"[redacted:openai]"`)
			want = strings.ReplaceAll(want, `\u001b[0m`, "")
			for _, got := range []string{snippet, drawn, stored} {
				projectionAssertJSONEqual(t, json.RawMessage(got), json.RawMessage(want), "redacted diagnostic")
			}
		})
	}
}

func TestLegacyDiagnosticProtectedTool(t *testing.T) {
	item := core.TranscriptItem{Body: core.TranscriptBodyTool{
		Call: core.OpaqueToolCallFromValue(transcriptTestJSON(schema.ToolCall{
			ToolCallID: "send", Title: "mj-agents.send_message", Status: projectionStatus(schema.ToolCallStatusFailed),
		})),
		Presentation:    &core.ToolCallPresentation{DetailTrimmed: true, ErrorSnippet: new("private message")},
		TerminalOutputs: []core.TerminalOutputRecord{{TerminalID: "term", Output: core.NewPackedText("terminal output"), ExitCode: new(uint32(7))}},
	}}
	if got := TranscriptItemDrawnText(&item); strings.Contains(got, "private") || !strings.Contains(got, "terminal output") || !strings.Contains(got, "exited 7") {
		t.Errorf("expected only terminal details in %q", got)
	}
}

func TestEscapedDiagnostic(t *testing.T) {
	const token = "sk-abc\x1b[31mdef012345678901234567890123\x1b[0m"
	scalar := projectionJSONText(t, token)
	pad := strings.Repeat("界", 150)
	long := strings.Repeat("x", 8192)
	object := `{"cause":` + scalar + `,"tail":"` + long + `"}`
	array := `["` + long[:8130] + `",` + scalar + `,"` + long + `"]`
	quoted := projectionJSONText(t, token+long)
	const path = `"C:\Users\dev\foo.go": syntax error`
	const plain = `{"cause":"missing line…`
	const build = `[1/4] C:\build\file.go: failed`
	const denied = `[ERROR] C:\project\file.go: access denied`
	const quotedPath = `"C:\project\file.go": access denied`
	const partialPath = `{"path":"C:\\u001b\\file.go…`
	const newPath = `{"path":"C:\\Users\\new\\file…`
	report := `{"path":"C:\\build\\file.go","cause":"first\nsecond","tail":"` + long + `"}`
	for _, tc := range []struct{ name, input, want, source string }{
		{"scalar", scalar, `"[redacted:openai]"`, "output"},
		{"long scalar", projectionJSONText(t, token+pad), OneLine(`"[redacted:openai]`+pad+`"`, 120), "output"},
		{"object ellipsis", OneLine(object, toolErrorJSONMaxRunes), "[omitted]", "stored"},
		{"quoted ellipsis", OneLine(quoted, ToolErrorLineMaxRunes), "[omitted]", "stored"},
		{"first error line", *firstErrorLine(object, true), "[omitted]", "legacy"},
		{"array near cut", array[:8192], "[omitted]", "output"},
		{"quoted native cut", quoted[:8192], "[omitted]", "output"},
		{"escape in partial line", `"cause":` + scalar + ",", "[omitted]", "stored"},
		{"escaped final quote", `"unfinished \"`, "[omitted]", "stored"},
		{"Windows path", path, path, "stored"},
		{"clipped report", report, OneLine(report, toolErrorJSONMaxRunes), "clipped"},
		{"password", `{"password":"winter-example"}`, `{"password":"[redacted:credential]"}`, "stored"},
		{"authorization", `{"Authorization":"Custom opaque-value"}`, `{"Authorization":"[redacted:credential]"}`, "stored"},
		{"nested key", `{"cause":{"api_key":"opaque-secret"}}`, `{"cause":{"api_key":"[redacted:credential]"}}`, "stored"},
		{"colored key", `{"pass\u001b[31mword":"winter-example"}`, `{"password":"[redacted:credential]"}`, "stored"},
		{"credential object", `{"password":{"value":"winter-example"}}`, `{"password":"[redacted:credential]"}`, "stored"},
		{"partial password", `{"password":"winter-example","tail":"…`, "[omitted]", "stored"},
		{"error prefix", denied, denied, "stored"},
		{"build prefix", build, build, "stored"},
		{"quoted path", quotedPath, quotedPath, "stored"},
		{"partial path", partialPath, partialPath, "stored"},
		{"partial new path", newPath, newPath, "stored"},
		{"partial newline", `{"cause":"first\nsecond…`, "[omitted]", "stored"},
		{"newline before Basic", `{"cause":"first\nBasic dGVzdDphYmM=…`, "[omitted]", "stored"},
		{"carriage return before Basic", `{"cause":"first\rBasic dGVzdDphYmM=…`, "[omitted]", "stored"},
		{"tab before Basic", `{"cause":"first\tBasic dGVzdDphYmM=…`, "[omitted]", "stored"},
		{"escaped quoted token", `{"cause":"--token \"secret with spaces\"…`, "[omitted]", "stored"},
		{"early unicode", `{"cause":"\u001b[31mfailed","tail":"…`, "[omitted]", "stored"},
		{"cut after unicode", `{"cause":"failed\u001b`, "[omitted]", "stored"},
		{"cut inside unicode", `{"cause":"failed\u00`, "[omitted]", "stored"},
		{"escaped slash", `{"cause":"failed\/…`, "[omitted]", "stored"},
		{"safe password preview", `{"password":"[redacted:credential]","text":"x…`, `{"password":"[redacted:credential]","text":"x…`, "stored"},
		{"nested pending value", `{"items":[1,{"api-key":"opaque…`, "[omitted]", "stored"},
		{"credential after array", `{"items":[{"id":1}],"password":…`, `{"items":[{"id":1}],"password":…`, "stored"},
		{"syntax error after JSON", `{"message":"x"} trailing`, `{"message":"x"} trailing`, "stored"},
		{"plain truncated", plain, plain, "stored"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			snippet, ok := ToolErrorSnippet(tc.input)
			if !ok || snippet != tc.want {
				t.Errorf("snippet %.150q, want %.150q", snippet, tc.want)
			}
			call := schema.ToolCall{ToolCallID: "patch", Title: "apply_patch", Status: projectionStatus(schema.ToolCallStatusFailed)}
			p := core.ToolCallPresentation{DetailTrimmed: tc.source != "output"}
			switch tc.source {
			case "clipped":
				p.ErrorSnippet = &snippet
			case "stored":
				p.ErrorSnippet = &tc.input
			case "legacy":
				p.FirstErrorLine = &tc.input
			case "output":
				call.Content = []schema.ToolCallContent{{Kind: schema.ToolCallContentKindContent, Content: &schema.Content{Content: textBlock(tc.input)}}}
			}
			item := core.TranscriptItem{Body: core.TranscriptBodyTool{Call: core.OpaqueToolCallFromValue(transcriptTestJSON(call)), Presentation: &p}}
			if got := TranscriptItemDrawnText(&item); got != "apply_patch\n"+tc.want {
				t.Errorf("row %.150q, want diagnostic %.150q", got, tc.want)
			}
		})
	}
}

func TestCredentialMarkerCuts(t *testing.T) {
	const prefix = `{"message":"context","password"`
	const safe = prefix + `:"[redacted:credential]"}`
	call := core.OpaqueToolCallFromValue(transcriptTestJSON(schema.ToolCall{
		ToolCallID: "patch", Title: "apply_patch", Status: projectionStatus(schema.ToolCallStatusFailed),
	}))
	check := func(fragment, want string) {
		t.Helper()
		p := &core.ToolCallPresentation{DetailTrimmed: true, ErrorSnippet: &fragment}
		item := core.TranscriptItem{Body: core.TranscriptBodyTool{Call: call, Presentation: p}}
		if got := TranscriptItemDrawnText(&item); got != "apply_patch\n"+want {
			t.Errorf("stored %q drew %q, want %q", fragment, got, want)
		}
	}
	for cut := 1; cut < len(safe); cut++ {
		fragment := safe[:cut] + "…"
		check(fragment, fragment)
	}
	for _, tail := range []string{`"w`, `"[redacted:credential]x`, "tr", "12", `"\\`, "{", "["} {
		check(prefix+":"+tail+"…", "[omitted]")
	}
	// Exercise a real retention cut inside the replacement, after a public field.
	const start = `{"context":"`
	const end = `","password":"[redacted`
	pad := strings.Repeat("x", toolErrorJSONMaxRunes-len(start)-len(end)-1)
	want := start + pad + end + "…"
	got, ok := ToolErrorSnippet(start + pad + `","password":"private"}`)
	if !ok || got != want {
		t.Fatalf("expected a sanitized snippet ending in %q", end+"…")
	}
	check(got, want)
}
