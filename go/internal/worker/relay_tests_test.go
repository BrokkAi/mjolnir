// Port of mj-worker/src/relay/tests.rs.

package worker

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/BrokkAi/acp-go/jsonvalue"
	"github.com/BrokkAi/acp-go/schema"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/transcript"
)

// relaySteeringAutomatically is a relay whose bridge advertises steering,
// with `prompt-first` running.
func relaySteeringAutomatically(t *testing.T, root string) *DurableRelay {
	t.Helper()
	relay := rtMust(openRelay(t, root, session, "test"))
	relay.SetSteeringSupported(rtBool(true))
	relay.SetAutomaticSteering(true)
	submitRelay(relay, "prompt-first", prompt("first"))
	rtMust(relay.ClaimPendingCommands(true))
	return relay
}

func runningClaudeTurn(t *testing.T, root string, hookAvailable bool) *DurableRelay {
	t.Helper()
	relay := rtMust(openRelayForHarness(t, root, session, "test", core.HarnessKindClaude, nil))
	setVerdictHarness(t, relay, core.HarnessKindClaude)
	relay.SetHarnessTurnPolicy(HarnessTurnPolicyClaudeAdapter)
	relay.SetSteeringDeliveryMode(core.HarnessKindClaude, hookAvailable)
	submitRelay(relay, "prompt-first", prompt("Work on the first request."))
	claimed := rtMust(relay.ClaimPendingCommands(true))
	if len(claimed) != 1 || claimed[0].CommandID != "prompt-first" {
		t.Fatalf("expected prompt-first claimed, got %#v", claimed)
	}
	return relay
}

func queuePrompt(t *testing.T, relay *DurableRelay, commandID, text string) {
	t.Helper()
	submitRelay(relay, commandID, prompt(text))
}

func claimedSteerOf(t *testing.T, claimed []core.ClaimedRelayCommand, queued string) string {
	t.Helper()
	if len(claimed) != 1 {
		t.Fatalf("expected one automatic steer, got %+v", claimed)
	}
	steer := claimed[0]
	if !strings.HasPrefix(steer.CommandID, "auto-steer-") {
		t.Fatalf("steer command ID %q does not start with auto-steer-", steer.CommandID)
	}
	command, ok := steer.Command.(core.RelayCommandSteer)
	if !ok || command.ActivePromptID != "prompt-first" || command.QueuedPromptID != queued {
		t.Fatalf("unexpected steer command %#v", steer.Command)
	}
	if steer.SteeringPrompt == nil || steer.SteeringPrompt.QueuedCommandID != queued {
		t.Fatalf("unexpected steering prompt %+v", steer.SteeringPrompt)
	}
	return steer.CommandID
}

func stoppedSubagentsNote(t *testing.T) string {
	t.Helper()
	task := "Fix the off-by-one in the parser."
	note, ok := core.StoppedSubagentsPromptContext([]core.StoppedSubagent{
		{ChildSessionID: "11111111111111111111111111111111", Title: "Fix the parser", Task: &task, HandedBack: false},
		{ChildSessionID: "22222222222222222222222222222222", Title: "Review the docs", Task: nil, HandedBack: true},
	})
	if !ok {
		t.Fatal("two stopped sub-agents make a note")
	}
	return note
}

func successfulShell(command, stdout string) core.UserShellResult {
	exitCode := int32(0)
	return core.UserShellResult{
		Command:         command,
		Stdout:          stdout,
		Stderr:          "",
		StdoutTruncated: false,
		StderrTruncated: false,
		ExitCode:        &exitCode,
		Signal:          nil,
		DurationMs:      12,
		Status:          core.UserShellStatusExited,
		Error:           nil,
	}
}

// setVerdictHarness is relay.SetTurnVerdictHarness(harness) for a relay the
// test owns. The harness makes the relay open its Jev decision log, so the
// relay's shutdown is registered here: cleanups run last in, first out, so
// it runs before the removal of a root created before the relay, and no
// record lands in the root after that.
func setVerdictHarness(t *testing.T, relay *DurableRelay, harness core.HarnessKind) {
	t.Helper()
	relay.SetTurnVerdictHarness(harness)
	t.Cleanup(relay.Shutdown)
}

// relayTestsClaudeRelay builds a relay that models the turns Claude Code
// starts on its own. Rust's claude_relay; prefixed because
// relay/verdict.rs's settled_task_tests has its own claude_relay.
func relayTestsClaudeRelay(t *testing.T, root string) *DurableRelay {
	t.Helper()
	relay := rtMust(openRelay(t, root, session, "1.0.0"))
	relay.SetHarnessTurnPolicy(HarnessTurnPolicyClaudeAdapter)
	relay.SetBackgroundWorkPolicy(BackgroundWorkPolicyAirTasks)
	relay.snapshot.NativeSessionID = rtString("root")
	return relay
}

func toolCallUpdate() schema.SessionUpdate {
	call := schema.ToolCall{ToolCallID: "call-1", Title: "Bash"}
	return schema.SessionUpdate{Kind: schema.SessionUpdateKindToolCall, ToolCall: &call}
}

// originMarker is the `usage_update` the Claude adapter sends when an SDK
// cycle ends and the cycle produced assistant usage.
func originMarker(origin string) schema.SessionUpdate {
	usage := schema.UsageUpdate{
		Used: 10,
		Size: 200,
		Meta: jsonvalue.Object{{Key: "_claude/origin", Value: jsonvalue.Object{{Key: "kind", Value: origin}}}},
	}
	return schema.SessionUpdate{Kind: schema.SessionUpdateKindUsageUpdate, UsageUpdate: &usage}
}

// cycleResult is the SDK `result` that ends a Claude Code model cycle.
func cycleResult(t *testing.T, origin string) core.ClaudeTurnResult {
	t.Helper()
	result, err := core.ClaudeTurnResultFromSDKMessage(map[string]any{
		"type": "result", "subtype": "success", "is_error": false, "num_turns": 1,
		"stop_reason": "end_turn", "result": "done",
		"usage":  map[string]any{"input_tokens": 10, "output_tokens": 5},
		"origin": map[string]any{"kind": origin},
	})
	if err != nil {
		t.Fatal(err)
	}
	if result == nil {
		t.Fatal("the SDK message is not a result")
	}
	return *result
}

func observations(t *testing.T, relay *DurableRelay) []core.RelayObservation {
	t.Helper()
	var observed []core.RelayObservation
	for _, event := range rtMust(relay.EventsAfter(0, core.RelayEventGenesisDigest)) {
		observed = append(observed, event.Observation)
	}
	return observed
}

// claudeAutoModeFallbackText is what the Claude adapter (claude-agent-acp
// 0.81.0, `dist/session-mode.js`, `publishFallbackWarning`) sends as agent
// text while it answers a switch to a model without Auto mode. Recorded in
// launch re-verification R4 (session 7214842e…, transcript item 30) after
// `/model haiku` on a session with no prompt yet.
const claudeAutoModeFallbackText = "**Auto mode unavailable:** the selected model does not support Auto mode; using Accept edits instead."

// execCard is a Codex `exec_command` card. The adapter reports the result
// under `rawOutput`, with `exit_code` null while the process is still
// running.
func execCard(toolCallID string, command []string, exitCode *int64) schema.SessionUpdate {
	rawInput, _ := json.Marshal(struct {
		Command []string `json:"command"`
	}{command})
	rawOutput, _ := json.Marshal(struct {
		Output   string `json:"output"`
		ExitCode *int64 `json:"exit_code"`
	}{"", exitCode})
	kind := schema.ToolKindExecute
	status := schema.ToolCallStatusCompleted
	call := schema.ToolCall{ToolCallID: schema.ToolCallId(toolCallID), Title: "shell", Kind: &kind, Status: &status, RawInput: rawInput, RawOutput: rawOutput}
	return schema.SessionUpdate{Kind: schema.SessionUpdateKindToolCall, ToolCall: &call}
}

// kimiBackgroundShellCard is Kimi's `Bash` launcher card with
// `run_in_background`, optionally embedding the hosted terminal the detached
// shell runs in.
func kimiBackgroundShellCard(toolCallID string, terminalID *string) schema.SessionUpdate {
	status := schema.ToolCallStatusCompleted
	call := schema.ToolCall{
		ToolCallID: schema.ToolCallId(toolCallID),
		Title:      "Bash",
		Status:     &status,
		RawInput:   json.RawMessage(`{"command":"cargo build --release","description":"Build release runner","run_in_background":true}`),
	}
	if terminalID != nil {
		call.Content = []schema.ToolCallContent{{
			Kind:     schema.ToolCallContentKindTerminal,
			Terminal: &schema.Terminal{TerminalID: schema.TerminalId(*terminalID)},
		}}
	}
	return schema.SessionUpdate{Kind: schema.SessionUpdateKindToolCall, ToolCall: &call}
}

func kimiProcessTask(parentToolCallID string) KimiBackgroundTask {
	return KimiBackgroundTask{
		IsAgent:          false,
		TaskID:           "bash-r5ae",
		Description:      "Build release runner",
		StartedAtMs:      2_000,
		ParentToolCallID: &parentToolCallID,
	}
}

// kimiRelayWithPromptInFlight puts a prompt of ours in flight so the
// turn-scoped terminal rule applies.
func kimiRelayWithPromptInFlight(t *testing.T, root string) *DurableRelay {
	t.Helper()
	relay := rtMust(openRelay(t, root, session, "1.0.0"))
	relay.SetBackgroundWorkPolicy(BackgroundWorkPolicyKimiTasks)
	rtMust(relay.RecordObservation(rtSessionConfigured()))
	submitRelay(relay, "parent-command", prompt("build it"))
	rtEqual(t, len(rtMust(relay.ClaimPendingCommands(true))), 1)
	return relay
}

func airTask(taskID, description string) AirTaskFixture {
	return AirTaskFixture{TaskID: taskID, Description: description}
}

// claudeStopAcknowledgement is a plain agent chunk carrying only `text`, as
// the Claude adapter sends when it acknowledges a task stop.
func claudeStopAcknowledgement(name string) string {
	return claudeStopAcknowledgementPrefix + name + "."
}

func agentTextChunk(text string) schema.SessionUpdate {
	chunk := schema.ContentChunk{Content: schema.ContentBlock{Kind: schema.ContentBlockKindText, Text: &schema.TextContent{Text: text}}}
	return schema.SessionUpdate{Kind: schema.SessionUpdateKindAgentMessageChunk, AgentMessageChunk: &chunk}
}

// claudeRelayWithStoppableTask is a Claude relay with one stoppable task
// `sleeper` named "Sleep 600".
func claudeRelayWithStoppableTask(t *testing.T, root string) *DurableRelay {
	t.Helper()
	relay := relayTestsClaudeRelay(t, root)
	rtNoErr(relay.setAirTasks([]AirTaskFixture{airTask("sleeper", "Sleep 600")}))
	rtNoErr(relay.AirTaskChanged("root", core.AirTaskUpdateChanged{TaskID: "sleeper", Description: nil, CanStop: rtBool(true)}))
	return relay
}

func assertChunkOpenedAHarnessTurn(t *testing.T, relay *DurableRelay) {
	t.Helper()
	rtNoErr(relay.flushPendingTextChunk())
	state := relay.OperationalState()
	rtEqual(t, state.Execution, core.RelayExecutionStateRunning)
	if state.HarnessTurn == nil {
		t.Fatal("the chunk must open a turn")
	}
	observed := observations(t, relay)
	if len(observed) != 2 {
		t.Fatalf("%#v", observed)
	}
	_, started := observed[0].(core.RelayObservationHarnessTurnStarted)
	_, update := observed[1].(core.RelayObservationSessionUpdate)
	if !started || !update {
		t.Fatalf("%#v", observed)
	}
}

func clearableRelay(t *testing.T, root string) *DurableRelay {
	t.Helper()
	relay := rtMust(openRelay(t, root, session, "test"))
	setVerdictHarness(t, relay, core.HarnessKindCodex)
	rtMust(relay.RecordObservation(rtOpenedSession("original")))
	rtNoErr(relay.MarkNativeSessionUsed())
	return relay
}

// projectedTranscript is the transcript a relay's events project to.
func projectedTranscript(t *testing.T, relay *DurableRelay) []core.TranscriptItem {
	t.Helper()
	materialized := rtProjectSession(relay)
	items := make([]core.TranscriptItem, 0, len(materialized.Transcript))
	for _, item := range materialized.Transcript {
		items = append(items, *item)
	}
	return items
}

func mailboxFixtureEvent(key string, wake bool) core.MailboxEvent {
	return core.MailboxEvent{
		Key:         key,
		Source:      "parent",
		Wake:        wake,
		CreatedAtMs: 1,
		Body:        core.MailboxEventBodyParentMessage{Text: "message for " + key},
	}
}

func TestRelayTimingPersistenceCountersTrackMailboxChunksAndAcknowledgements(t *testing.T) {
	root := t.TempDir()
	relay := rtMust(openRelay(t, root, session, "test"))
	before := relay.timing
	_, count, _ := requestMailboxDrainForTest(t, relay, "empty")
	rtEqual(t, count, 0)
	rtEqual(t, relay.timing.drainMailboxPersists, before.drainMailboxPersists)
	rtMust(relay.RecordSessionUpdate(agentTextChunk("chunk")))
	rtEqual(t, relay.timing.agentMessageChunkAppends, before.agentMessageChunkAppends)
	submitRelay(relay, "timing-deliver-command", core.RelayCommandDeliverMailboxEvent{Event: mailboxFixtureEvent("timing", false)})
	rtEqual(t, relay.timing.agentMessageChunkAppends, before.agentMessageChunkAppends+1)
	_, count, lease := requestMailboxDrainForTest(t, relay, "drain")
	rtEqual(t, count, 1)
	rtEqual(t, relay.timing.drainMailboxPersists, before.drainMailboxPersists)
	acknowledgeMailboxForTest(t, relay, "ack-mailbox", *lease)
	if relay.timing.ackMailboxPersists <= before.ackMailboxPersists {
		t.Fatalf("ack syncs %d, before %d", relay.timing.ackMailboxPersists, before.ackMailboxPersists)
	}
	ordinal := relay.snapshot.LatestOrdinal
	digest := relay.snapshot.LatestDigest
	response := relay.Handle(relayRequest("ack", core.RelayRequestAcknowledge{
		ThroughOrdinal: ordinal,
		ThroughDigest:  digest,
	}))
	if _, ok := response.Body.(core.RelayResponseBodyOk); !ok {
		t.Fatalf("acknowledge failed: %#v", response.Body)
	}
	rtEqual(t, relay.timing.acknowledgeSnapshotPersists, before.acknowledgeSnapshotPersists)
}

// requestMailboxDrainForTest returns the drained text, the leased count and
// the lease ID.
func requestMailboxDrainForTest(t *testing.T, relay *DurableRelay, requestID string) (*string, int, *string) {
	t.Helper()
	response := relay.Handle(relayRequest(requestID, core.RelayRequestDrainMailbox{HookEvent: "PostToolBatch"}))
	ok, isOk := response.Body.(core.RelayResponseBodyOk)
	drained, isDrained := ok.Payload.(core.RelayResponsePayloadMailboxDrained)
	if !isOk || !isDrained {
		t.Fatalf("mailbox drain failed: %#v", response.Body)
	}
	return drained.Text, drained.Count, drained.LeaseID
}

// drainPostToolBatch returns the drained text, the leased count and the
// lease ID.
func drainPostToolBatch(t *testing.T, relay *DurableRelay) (*string, int, *string) {
	t.Helper()
	payload := rtMust(relay.DrainMailbox("PostToolBatch", nil))
	drained, ok := payload.(core.RelayResponsePayloadMailboxDrained)
	if !ok {
		t.Fatalf("unexpected PostToolBatch response: %#v", payload)
	}
	return drained.Text, drained.Count, drained.LeaseID
}

func acknowledgeMailboxForTest(t *testing.T, relay *DurableRelay, requestID, leaseID string) {
	t.Helper()
	response := relay.Handle(relayRequest(requestID, core.RelayRequestAckMailbox{LeaseID: leaseID}))
	ok, isOk := response.Body.(core.RelayResponseBodyOk)
	acknowledged, isAcknowledged := ok.Payload.(core.RelayResponsePayloadMailboxAcknowledged)
	if !isOk || !isAcknowledged || !acknowledged.Acknowledged {
		t.Fatalf("mailbox acknowledgement failed: %#v", response.Body)
	}
}

func drainMailboxForTest(t *testing.T, relay *DurableRelay, requestID string) (*string, int) {
	t.Helper()
	text, count, leaseID := requestMailboxDrainForTest(t, relay, requestID)
	if leaseID != nil {
		acknowledgeMailboxForTest(t, relay, requestID+"-ack", *leaseID)
	}
	return text, count
}

// rtMust is Rust's unwrap() on a Result: like the shared relay test
// helpers, it panics on an error, which fails the test.
func rtMust[T any](value T, err error) T {
	if err != nil {
		panic(fmt.Sprintf("called unwrap on an error: %v", err))
	}
	return value
}

// rtNoErr is Rust's unwrap() on a Result<()>.
func rtNoErr(err error) {
	if err != nil {
		panic(fmt.Sprintf("called unwrap on an error: %v", err))
	}
}

// rtEqual is assert_eq! on values Rust compares structurally. Go has nil
// and empty slices and maps where Rust has one empty Vec or map, so those
// compare equal here.
func rtEqual(t *testing.T, got, want any) {
	t.Helper()
	if !rtLooseEqual(reflect.ValueOf(got), reflect.ValueOf(want)) {
		t.Fatalf("assertion failed: left == right\n  left: %#v\n right: %#v", got, want)
	}
}

func rtLooseEqual(left, right reflect.Value) bool {
	if !left.IsValid() || !right.IsValid() {
		return left.IsValid() == right.IsValid()
	}
	if left.Type() != right.Type() {
		return false
	}
	switch left.Kind() {
	case reflect.Slice:
		if left.Len() != right.Len() {
			return false
		}
		for index := range left.Len() {
			if !rtLooseEqual(left.Index(index), right.Index(index)) {
				return false
			}
		}
		return true
	case reflect.Array:
		for index := range left.Len() {
			if !rtLooseEqual(left.Index(index), right.Index(index)) {
				return false
			}
		}
		return true
	case reflect.Map:
		if left.Len() != right.Len() {
			return false
		}
		for _, key := range left.MapKeys() {
			other := right.MapIndex(key)
			if !other.IsValid() || !rtLooseEqual(left.MapIndex(key), other) {
				return false
			}
		}
		return true
	case reflect.Pointer, reflect.Interface:
		if left.IsNil() || right.IsNil() {
			return left.IsNil() == right.IsNil()
		}
		return rtLooseEqual(left.Elem(), right.Elem())
	case reflect.Struct:
		for index := range left.NumField() {
			if !rtLooseEqual(left.Field(index), right.Field(index)) {
				return false
			}
		}
		return true
	case reflect.Bool:
		return left.Bool() == right.Bool()
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return left.Int() == right.Int()
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		return left.Uint() == right.Uint()
	case reflect.Float32, reflect.Float64:
		return left.Float() == right.Float()
	case reflect.Complex64, reflect.Complex128:
		return left.Complex() == right.Complex()
	case reflect.String:
		return left.String() == right.String()
	default:
		return left.Pointer() == right.Pointer()
	}
}

// rtOkPayload is the payload of an Ok response, failing the test otherwise.
func rtOkPayload(t *testing.T, response core.RelayResponseEnvelope) core.RelayResponsePayload {
	t.Helper()
	ok, isOk := response.Body.(core.RelayResponseBodyOk)
	if !isOk {
		t.Fatalf("expected an ok response, got %#v", response.Body)
	}
	return ok.Payload
}

// rtRewriteRelayState edits the saved relay-state.json as JSON, the way the
// Rust tests rewrite it with serde_json::Value.
func rtRewriteRelayState(t *testing.T, root string, edit func(saved map[string]any)) {
	t.Helper()
	path := filepath.Join(root, core.RelayStateFile)
	data := rtMust(os.ReadFile(path))
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	var saved map[string]any
	rtNoErr(decoder.Decode(&saved))
	edit(saved)
	rtNoErr(os.WriteFile(path, rtMust(json.Marshal(saved)), 0o600))
}

func rtString(value string) *string { return &value }

func rtUint64(value uint64) *uint64 { return &value }

func rtInt64(value int64) *int64 { return &value }

func rtBool(value bool) *bool { return &value }

func initialFifoCommands() []core.InitialWorkerCommand {
	return []core.InitialWorkerCommand{
		{CommandID: "initial-model", Command: setConfig("model", "chosen-model"), Optional: false},
		{CommandID: "initial-effort", Command: setConfig("effort", "medium"), Optional: false},
		{CommandID: "initial-fast-mode", Command: setConfig("fast-mode", "on"), Optional: true},
		{CommandID: "initial-brief", Command: prompt("Original task and constraints."), Optional: false},
	}
}

func rtOpenedSession(nativeSessionID string) core.RelayObservationSessionOpened {
	return core.RelayObservationSessionOpened{
		NativeSessionID:               nativeSessionID,
		Resumed:                       false,
		NativeContinuityLost:          false,
		ReplacedUnusedNativeSessionID: nil,
	}
}

// Hard-won: 6f0f854: a legacy receipt evicted before /clear allowed startup replay at upgrade.
func TestStartupUpgradeUsesLifetimePromptWatermarkAfterPruningAndClear(t *testing.T) {
	legacyStartupWithPrunedReceipt(t, true, false, false)
}

// Hard-won: 6f0f854: pre-watermark native use must still prove startup was seeded.
func TestStartupUpgradePreservesPreWatermarkNativeUseWithoutAReceipt(t *testing.T) {
	legacyStartupWithPrunedReceipt(t, false, true, false)
}

// Hard-won: 9a72411: a pruned removal receipt was displayed as delivery of a legacy brief.
func TestStartupUpgradeDoesNotDisplayARemovedBriefAfterItsReceiptIsPruned(t *testing.T) {
	legacyStartupWithPrunedReceipt(t, false, false, true)
}

func legacyStartupWithPrunedReceipt(t *testing.T, clear, omitWatermark, removed bool) {
	t.Helper()
	temp := t.TempDir()
	commands := []core.InitialWorkerCommand{{
		CommandID: "original-brief",
		Command:   prompt("original task"),
		Optional:  false,
	}}
	var startup []core.InitialWorkerCommand
	if !removed {
		startup = commands
	}
	relay := rtMust(openRelayForHarness(t, temp, session, "old", core.HarnessKindCodex, startup))
	setVerdictHarness(t, relay, core.HarnessKindCodex)
	rtMust(relay.RecordObservation(rtOpenedSession("old-thread")))
	if removed {
		submitRelay(relay, "blocking-prompt", prompt("already running"))
		rtMust(relay.ClaimPendingCommands(true))
		relay.initialCommands = slices.Clone(commands)
		rtNoErr(relay.seedInitialCommands())
		submitRelay(relay, "remove-original", core.RelayCommandRemoveQueuedPrompt{QueuedCommandID: "original-brief"})
		failure := relay.snapshot.HandledCommands["original-brief"].Failure
		if failure == nil || *failure != "queued command was removed" {
			t.Fatalf("unexpected removal failure %v", failure)
		}
		finishPrompt(relay, "blocking-prompt")
	} else {
		rtMust(relay.ClaimPendingCommands(true))
		finishPrompt(relay, "original-brief")
	}
	submitRelay(relay, "later-prompt", prompt("later"))
	rtMust(relay.ClaimPendingCommands(true))
	finishPrompt(relay, "later-prompt")
	// Emulate legacy retention, before startup owners were registered.
	relay.snapshot.InitialCommandIDs = nil
	withoutRelayCommitVerify(relay.db, func() {
		for index := 0; index <= core.RelayRetryIDRetention; index++ {
			submitRelay(relay, fmt.Sprintf("later-command-%d", index), core.RelayCommandRecordNotice{Text: "later"})
		}
	})
	acknowledged := relay.LatestOrdinal()
	acknowledgeRelay(relay, "prune-old-startup", acknowledged)
	rtNoErr(relay.flushForCleanShutdown())
	if _, ok := relay.snapshot.HandledCommands["original-brief"]; ok {
		t.Fatal("the original brief receipt was not pruned")
	}
	if clear {
		submitRelay(relay, "clear-context", core.RelayCommandClearContext{})
		rtMust(relay.ClaimPendingCommands(true))
		rtMust(relay.RecordCommandCompleted("clear-context", core.RelayCommandOutcomeContextCleared{
			NativeSessionID: "cleared-thread",
			Memory:          nil,
		}))
		if relay.snapshot.NativeSessionUsed {
			t.Fatal("a cleared native session is unused")
		}
	} else if !relay.snapshot.NativeSessionUsed {
		t.Fatal("the native session was used")
	}
	frontier := relay.LatestOrdinal()
	rtNoErr(relay.persistSnapshot())
	exportLegacyRoot(relay)
	rtRewriteRelayState(t, temp, func(saved map[string]any) {
		saved["format_version"] = 27
		// Legacy collection pruned only after a checkpoint covered this ACK.
		saved["recovery_floor_ordinal"] = saved["acknowledged_through"]
		saved["recovery_floor_digest"] = saved["acknowledged_digest"]
		delete(saved, "initial_command_ids")
		delete(saved, "native_use_evidence")
		if omitWatermark {
			delete(saved, "latest_prompt_accepted_ordinal")
		}
	})
	for range 2 {
		relay := rtMust(openRelayForHarness(t, temp, session, "new", core.HarnessKindCodex, commands))
		rtEqual(t, relay.LatestOrdinal(), frontier)
		if !slices.Contains(relay.snapshot.InitialCommandIDs, "original-brief") {
			t.Fatalf("startup owner is not registered: %v", relay.snapshot.InitialCommandIDs)
		}
		if _, ok := relay.snapshot.HandledCommands["original-brief"]; ok {
			t.Fatal("a pruned receipt was invented")
		}
		cut := rtMust(relay.LiveSessionBaseline())
		// Missing legacy receipts prove neither completion nor removal. The
		// startup pin prevents replay without inventing a delivered user row.
		if len(cut.DeliveredInitialPrompts) != 0 {
			t.Fatalf("unexpected delivered initial prompts %#v", cut.DeliveredInitialPrompts)
		}
		if claimed := rtMust(relay.ClaimPendingCommands(true)); len(claimed) != 0 {
			t.Fatalf("startup replayed %#v", claimed)
		}
		relay.Shutdown()
	}
}

// Hard-won: 6f0f854: a partially accepted selector prefix must not consume the unsubmitted brief.
func TestStartupUpgradeCompletesOneOfTwoAcceptedCommandsExactlyOnce(t *testing.T) {
	temp := t.TempDir()
	commands := []core.InitialWorkerCommand{
		{CommandID: "initial-model", Command: setConfig("model", "chosen"), Optional: false},
		{CommandID: "initial-brief", Command: prompt("owed task"), Optional: false},
	}
	relay := rtMust(openRelay(t, temp, session, "old"))
	accepted := submitRelay(relay, "initial-model", commands[0].Command)
	if relay.snapshot.LatestPromptAcceptedOrdinal != nil {
		t.Fatal("no prompt was accepted")
	}
	rtNoErr(relay.persistSnapshot())
	exportLegacyRoot(relay)
	rtRewriteRelayState(t, temp, func(saved map[string]any) {
		saved["format_version"] = 27
		delete(saved, "initial_command_ids")
	})
	relay.Shutdown()
	relay = rtMust(openRelayForHarness(t, temp, session, "new", core.HarnessKindCodex, commands))
	rtEqual(t, relay.snapshot.HandledCommands["initial-model"].AcceptedOrdinal, accepted)
	if _, ok := relay.snapshot.HandledCommands["initial-brief"]; !ok {
		t.Fatal("the owed brief was not accepted")
	}
	frontier := relay.LatestOrdinal()
	relay.Shutdown()
	relay = rtMust(openRelayForHarness(t, temp, session, "new", core.HarnessKindCodex, commands))
	rtEqual(t, relay.LatestOrdinal(), frontier)
	count := 0
	for _, queued := range relay.snapshot.QueuedPrompts {
		if queued.CommandID == "initial-brief" {
			count++
		}
	}
	rtEqual(t, count, 1)
}

// Hard-won: 92ab7be: clearing context and pruning receipts replayed the original child assignment.
func TestInitialBriefIsNotReseededAfterClearAndAckPruning(t *testing.T) {
	temp := t.TempDir()
	commands := []core.InitialWorkerCommand{{
		CommandID: "original-brief",
		Command:   prompt("original assignment"),
		Optional:  false,
	}}
	relay := rtMust(openRelayForHarness(t, temp, session, "test", core.HarnessKindCodex, commands))
	setVerdictHarness(t, relay, core.HarnessKindCodex)
	rtMust(relay.RecordObservation(rtOpenedSession("original-thread")))
	rtMust(relay.ClaimPendingCommands(true))
	finishPrompt(relay, "original-brief")
	// The latest-turn owner must not accidentally protect the startup receipt.
	submitRelay(relay, "followup-prompt", prompt("later user request"))
	rtMust(relay.ClaimPendingCommands(true))
	finishPrompt(relay, "followup-prompt")
	submitRelay(relay, "clear-context", core.RelayCommandClearContext{})
	rtMust(relay.ClaimPendingCommands(true))
	rtMust(relay.RecordCommandCompleted("clear-context", core.RelayCommandOutcomeContextCleared{
		NativeSessionID: "empty-after-clear",
		Memory:          nil,
	}))
	if relay.snapshot.NativeSessionUsed {
		t.Fatal("a cleared native session is unused")
	}
	withoutRelayCommitVerify(relay.db, func() {
		for index := 0; index <= core.RelayRetryIDRetention; index++ {
			submitRelay(relay, fmt.Sprintf("later-command-%d", index), core.RelayCommandRecordNotice{Text: "later"})
		}
	})
	latest := relay.LatestOrdinal()
	acknowledgeRelay(relay, "ack-after-clear", latest)
	rtNoErr(relay.flushForCleanShutdown())
	if _, ok := relay.snapshot.HandledCommands["later-command-0"]; ok {
		t.Fatal("the oldest notice receipt was not pruned")
	}
	relay.Shutdown()
	checkpointOnly := rtMust(openRelayForCheckpoint(t, temp, session, "test"))
	acknowledgeRelay(checkpointOnly, "checkpoint-only-ack", latest)
	if _, ok := checkpointOnly.snapshot.HandledCommands["original-brief"]; !ok {
		t.Fatal("the startup receipt was pruned")
	}
	relay.Shutdown()
	checkpointOnly.Shutdown()
	relay = rtMust(openRelayForHarness(t, temp, session, "test", core.HarnessKindCodex, commands))
	rtEqual(t, relay.LatestOrdinal(), latest)
	if claimed := rtMust(relay.ClaimPendingCommands(true)); len(claimed) != 0 {
		t.Fatalf("the brief was reseeded: %#v", claimed)
	}
}

// Hard-won: #1394: a mailbox wake ran between startup selectors without the child's original brief.
func TestInitialFifoCompletesACrashedPrefixAndKeepsMailAfterTheBrief(t *testing.T) {
	temp := t.TempDir()
	commands := initialFifoCommands()
	// Crash halfway through initialization, before any endpoint is published.
	relay := rtMust(openRelay(t, temp, session, "test"))
	modelOrdinal := submitRelay(relay, commands[0].CommandID, commands[0].Command)
	relay.Shutdown()
	relay = rtMust(openRelayForHarness(t, temp, session, "test", core.HarnessKindCodex, commands))
	rtEqual(t, relay.snapshot.HandledCommands["initial-model"].AcceptedOrdinal, modelOrdinal)
	briefOrdinal := relay.snapshot.HandledCommands["initial-brief"].AcceptedOrdinal
	relay.Shutdown()
	relay = rtMust(openRelayForHarness(t, temp, session, "test", core.HarnessKindCodex, commands))
	rtEqual(t, relay.snapshot.HandledCommands["initial-brief"].AcceptedOrdinal, briefOrdinal)
	submitRelay(relay, "early-addendum", core.RelayCommandDeliverMailboxEvent{Event: mailboxFixtureEvent("early-addendum", true)})
	for _, expected := range []string{"initial-model", "initial-effort", "initial-fast-mode"} {
		claimed := rtMust(relay.ClaimPendingCommands(true))
		if len(claimed) != 1 {
			t.Fatalf("%#v", claimed)
		}
		rtEqual(t, claimed[0].CommandID, expected)
		if relay.snapshot.ActivePrompt != nil {
			t.Fatal("a configuration command is not a prompt")
		}
		if expected == "initial-fast-mode" {
			rtMust(relay.RecordCommandRejected(expected, core.OutcomeReasonCommandFailed, "fast mode is not offered"))
		} else {
			rtMust(relay.RecordCommandCompleted(expected, core.RelayCommandOutcomeConfigured{}))
		}
	}
	claimed := rtMust(relay.ClaimPendingCommands(true))
	if len(claimed) != 1 {
		t.Fatalf("%#v", claimed)
	}
	rtEqual(t, claimed[0].CommandID, "initial-brief")
	rtEqual(t, claimed[0].Command, commands[len(commands)-1].Command)
	if claimed[0].HiddenPromptContext == nil || !strings.Contains(*claimed[0].HiddenPromptContext, "early-addendum") {
		t.Fatalf("the brief does not carry the early mail: %v", claimed[0].HiddenPromptContext)
	}
	if len(relay.snapshot.PendingMailboxEvents) != 0 {
		t.Fatalf("mail is still pending: %#v", relay.snapshot.PendingMailboxEvents)
	}
	// Once the brief ran, a normal turn interruption must not make it an
	// initialization failure or cause it to be seeded again on recovery.
	rtMust(relay.RecordCommandInterrupted("initial-brief", core.OutcomeReasonWorkerRestarted, "worker stopped during its first turn"))
	relay.Shutdown()
	relay = rtMust(openRelayForHarness(t, temp, session, "test", core.HarnessKindCodex, commands))
	rtMust(relay.RecordObservation(rtSessionConfigured()))
	recovery := rtMust(relay.ClaimPendingCommands(true))
	if len(recovery) != 1 {
		t.Fatalf("%#v", recovery)
	}
	rtEqual(t, recovery[0].CommandID, core.RestartContinuationID("initial-brief"))
	blocks, ok := core.RelayCommandPromptBlocksForCommand(recovery[0].Command, recovery[0].CommandID)
	if !ok {
		t.Fatal("the recovery carries no prompt")
	}
	rtEqual(t, len(blocks), 1)
	if blocks[0].Text == nil || !strings.HasPrefix(blocks[0].Text.Text, "[HARNESS NOTE: interrupted turn recovery]") {
		t.Fatalf("unexpected recovery note %#v", blocks[0])
	}
	rtEqual(t, relay.snapshot.HandledCommands["initial-brief"].AcceptedOrdinal, briefOrdinal)
}

func TestRejectedLivePlanHoldsQueuedPrompt(t *testing.T) {
	relay := rtMust(openRelayForHarness(t, t.TempDir(), session, "test", core.HarnessKindCodex, nil))
	rtNoErr(relay.AdoptLaunch(&core.WorkerLaunchConfig{Harness: core.HarnessKindCodex}))
	submitRelay(relay, "enable-plan", setConfig("collaboration_mode", "plan"))
	submitRelay(relay, "after-plan", prompt("review the proposed changes"))
	claimed := rtMust(relay.ClaimPendingCommands(true))
	rtEqual(t, len(claimed), 1)
	rtEqual(t, claimed[0].CommandID, "enable-plan")
	rtNoClaims(t, relay)
	rtEqual(t, queuedCommandIDs(relay), []string{"after-plan"})

	rtMust(relay.RecordCommandRejected("enable-plan", core.OutcomeReasonCommandFailed, "Plan unavailable"))
	if claimed := rtMust(relay.ClaimPendingCommands(true)); len(claimed) != 0 {
		t.Fatalf("claimed work after Plan was rejected: %#v", claimed)
	}
	rtEqual(t, queuedCommandIDs(relay), []string{"after-plan"})
}

func TestInterruptedPlanRejectionKeepsLocalRefusal(t *testing.T) {
	root := t.TempDir()
	open := func() *DurableRelay {
		return rtMust(openRelayForHarness(t, root, session, "test", core.HarnessKindCodex, nil))
	}
	relay := open()
	rtNoErr(relay.AdoptLaunch(&core.WorkerLaunchConfig{Harness: core.HarnessKindCodex}))
	submitRelay(relay, "enable-plan", setConfig("collaboration_mode", "plan"))
	submitRelay(relay, "after-plan", prompt("review"))
	rtEqual(t, rtMust(relay.ClaimPendingCommands(true))[0].CommandID, "enable-plan")

	// Stop between persisting the local refusal and recording its terminal event.
	rtNoErr(relay.holdForPlanDecision(core.AskPlanUnavailable))
	relay.Shutdown()
	relay = open()
	rtEqual(t, relay.savedPlan(core.HarnessKindCodex), core.AskPlanUnavailable)
	rtNoClaims(t, relay)
}

func TestInterruptedPlanClaimSurvivesCatalogueLoss(t *testing.T) {
	for _, tc := range []struct{ name, value string }{
		{"WhitespaceAndCase", " PLAN "},
		{"DisplayName", "Design first"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			open := func() *DurableRelay {
				return rtMust(openRelayForHarness(t, root, session, "test", core.HarnessKindCodex, nil))
			}
			relay := open()
			rtNoErr(relay.AdoptLaunch(&core.WorkerLaunchConfig{Harness: core.HarnessKindCodex}))
			const key = "collaboration_mode"
			rtMust(relay.RecordObservation(core.RelayObservationSessionConfigured{ConfigOptions: []schema.SessionConfigOption{{
				Kind: schema.SessionConfigOptionKindSelect, ID: key, Name: "Collaboration",
				Select: &schema.SessionConfigSelect{
					CurrentValue: "default",
					Options:      []schema.SessionConfigSelectOption{{Value: "default", Name: "Default"}, {Value: "plan", Name: "Design first"}},
				},
			}}}))
			raw := setConfig(key, tc.value)
			ordinal := submitRelay(relay, "enable-plan", raw)
			claimed := rtMust(relay.ClaimPendingCommands(true))
			rtEqual(t, len(claimed), 1)
			rtEqual(t, claimed[0].CommandID, "enable-plan")
			if got := claimed[0].Command; got != setConfig(key, "plan") {
				t.Errorf("expected canonical Plan claim, got %#v", got)
			}
			submitRelay(relay, "after-plan", prompt("review"))

			// The bridge drops the selector, then the worker exits before recording
			// rejection. Restart must recover the intent from the in-flight dispatch.
			rtMust(relay.RecordObservation(rtSessionConfigured()))
			relay.Shutdown()
			relay = open()
			rtMust(relay.RecordObservation(rtSessionConfigured()))
			rtEqual(t, submitRelay(relay, "enable-plan", raw), ordinal)
			rtEqual(t, len(rtMust(relay.ClaimPendingCommands(true))), 0)
			rtEqual(t, relay.snapshot.PlanDecisionPending(), true)

			id := core.PlanRecoveryID + "-test"
			rtMust(relay.RecordObservation(core.RelayObservationElicitationRequested{Request: rtFormQuestion(id, "Retry Plan?")}))
			rtEqual(t, len(rtMust(relay.ClaimPendingCommands(true))), 0)
			rtMust(relay.RecordObservation(core.RelayObservationElicitationResolved{ElicitationID: id, Action: "accept"}))
			claimed = rtMust(relay.ClaimPendingCommands(true))
			rtEqual(t, len(claimed), 1)
			rtEqual(t, claimed[0].CommandID, "after-plan")
		})
	}
}

func TestPlanDecisionHoldsPendingPrompt(t *testing.T) {
	relay := rtMust(openRelay(t, t.TempDir(), session, "test"))
	submitRelay(relay, "pending-prompt", prompt("review"))
	_, _, err := relay.promoteNextQueuedCommand()
	rtNoErr(err)
	rtEqual(t, relay.snapshot.Dispatches["pending-prompt"].State, core.RelayDispatchStatePending)

	relay.snapshot.Config[core.PlanRecoveryID] = string(core.AskPlan)
	rtEqual(t, len(rtMust(relay.ClaimPendingCommands(true))), 0)
	delete(relay.snapshot.Config, core.PlanRecoveryID)
	rtEqual(t, rtMust(relay.ClaimPendingCommands(true))[0].CommandID, "pending-prompt")
}

func TestPlanDecisionDefersMailboxWake(t *testing.T) {
	relay := rtMust(openRelay(t, t.TempDir(), session, "test"))
	rtMust(relay.RecordObservation(rtSessionConfigured()))
	relay.snapshot.Config[core.PlanRecoveryID] = string(core.AskPlan)
	submitRelay(relay, "deliver-wake", core.RelayCommandDeliverMailboxEvent{Event: mailboxFixtureEvent("wake", true)})
	rtEqual(t, len(rtMust(relay.ClaimPendingCommands(true))), 0)
	if relay.snapshot.ActivePrompt != nil || len(relay.snapshot.QueuedPrompts) != 0 {
		t.Fatal("mailbox wake was promoted before the Plan decision")
	}
	delete(relay.snapshot.Config, core.PlanRecoveryID)
	claimed := rtMust(relay.ClaimPendingCommands(true))
	rtEqual(t, len(claimed), 1)
	if _, ok := claimed[0].Command.(core.RelayCommandMailboxWake); !ok {
		t.Fatalf("expected a mailbox wake, got %#v", claimed)
	}
}

func TestInitialFifoDoesNotReleaseTheBriefAfterRequiredConfigurationFails(t *testing.T) {
	temp := t.TempDir()
	commands := initialFifoCommands()
	relay := rtMust(openRelayForHarness(t, temp, session, "test", core.HarnessKindCodex, commands))
	claimed := rtMust(relay.ClaimPendingCommands(true))
	rtEqual(t, claimed[0].CommandID, "initial-model")
	_, err := relay.RecordCommandRejected("initial-model", core.OutcomeReasonCommandFailed, "provider refused the selected model")
	if err == nil || !strings.Contains(err.Error(), "provider refused the selected model") {
		t.Fatalf("unexpected rejection result %v", err)
	}
	rtEqual(t, relay.snapshot.Dispatches["initial-brief"].State, core.RelayDispatchStateQueued)
	relay.Shutdown()
	_, err = openRelayForHarness(t, temp, session, "test", core.HarnessKindCodex, commands)
	if err == nil {
		t.Fatal("failed startup must not run the brief after restart")
	}
	if !strings.Contains(err.Error(), "provider refused the selected model") {
		t.Fatalf("unexpected startup error %v", err)
	}
	// Checkpoint recovery still owns and can preserve this failed worker's data.
	rtMust(openRelayForCheckpointWithInitialCommands(t, temp, session, "test", commands))
}

func TestIdleUpgradeReservationDefersWithoutDelayingSteering(t *testing.T) {
	temp := t.TempDir()
	relay := rtMust(openRelay(t, temp, session, "test"))
	setVerdictHarness(t, relay, core.HarnessKindClaude)
	submitRelay(relay, "running-command", prompt("work"))
	rtMust(relay.ClaimPendingCommands(true))
	submitRelay(relay, "next-command", prompt("change direction"))
	before := relay.OperationalState().LatestOrdinal
	response := relay.Handle(relayRequest("reserve", core.RelayRequestReserveIdle{CommandID: "upgrade-command"}))
	if reservation, ok := rtOkPayload(t, response).(core.RelayResponsePayloadIdleReservation); !ok || reservation.Ordinal != nil {
		t.Fatalf("unexpected reservation %#v", response.Body)
	}
	rtEqual(t, relay.OperationalState().LatestOrdinal, before)
	if relay.OperationalState().CheckpointBarrier != nil {
		t.Fatal("a deferred reservation must not raise a barrier")
	}
	submitRelay(relay, "steer-command", core.RelayCommandSteer{ActivePromptID: "running-command", QueuedPromptID: "next-command"})
	claimed := rtMust(relay.ClaimPendingCommands(true))
	if len(claimed) != 1 {
		t.Fatalf("%#v", claimed)
	}
	rtEqual(t, claimed[0].CommandID, "steer-command")
	rtEqual(t, claimed[0].SteeringPrompt.QueuedCommandID, "next-command")
}

// rtSessionUpdateJSON decodes a session update the way the Rust tests build
// one with serde_json::from_value(json!(...)).
func rtSessionUpdateJSON(text string) schema.SessionUpdate {
	var update schema.SessionUpdate
	if err := json.Unmarshal([]byte(text), &update); err != nil {
		panic(fmt.Sprintf("decode session update %s: %v", text, err))
	}
	return update
}

// rtIsIdle is activity_state().is_idle() on an operational state.
func rtIsIdle(state core.RelayOperationalState) bool {
	activity := state.ActivityState()
	return activity.IsIdle()
}

func rtPromptOutcome(stopReason string) core.RelayCommandOutcomePrompt {
	return core.RelayCommandOutcomePrompt{StopReason: stopReason, Diagnostic: nil, Usage: nil, WorkFacts: nil}
}

// Hard-won: eea01fbdb: worker stop reservations must agree on mailbox work.
func TestIdleReservationWaitsForAcceptedWakingMail(t *testing.T) {
	for _, row := range []struct {
		name  string
		wake  bool
		lease bool
		idle  bool
	}{
		{"quiet", false, false, true},
		{"wake", true, false, false},
		{"quiet hook delivery", false, true, false},
	} {
		t.Run(row.name, func(t *testing.T) {
			relay := readySuspendRelay(t, t.TempDir())
			defer relay.Shutdown()
			if row.wake {
				// Keep the wake pending instead of dispatching it immediately.
				relay.activeHookLease = &core.MailboxHookLease{LeaseID: "hold", ExpiresAtMs: math.MaxInt64}
			}
			submitRelay(relay, "mail-command", core.RelayCommandDeliverMailboxEvent{Event: mailboxFixtureEvent("mail", row.wake)})
			if row.wake {
				relay.activeHookLease = nil
			}
			if row.lease {
				if _, count, lease := requestMailboxDrainForTest(t, relay, "drain"); count != 1 || lease == nil {
					t.Fatal("quiet event was not leased for hook delivery")
				}
			}
			response := relay.Handle(relayRequest("reserve", core.RelayRequestReserveIdle{CommandID: "reservation"}))
			reservation, ok := rtOkPayload(t, response).(core.RelayResponsePayloadIdleReservation)
			if !ok || (reservation.Ordinal != nil) != row.idle {
				t.Fatalf("idle reservation: %#v", response.Body)
			}
		})
	}
}

func TestIdleUpgradeReservationIsIdempotentAndDisconnectReleasesQueuedWork(t *testing.T) {
	temp := t.TempDir()
	relay := rtMust(openRelay(t, temp, session, "test"))
	setVerdictHarness(t, relay, core.HarnessKindClaude)
	rtMust(relay.RecordObservation(rtSessionConfigured()))
	reserve := core.RelayRequestReserveIdle{CommandID: "upgrade-command"}
	response := relay.Handle(relayRequest("reserve", reserve))
	reservation, ok := rtOkPayload(t, response).(core.RelayResponsePayloadIdleReservation)
	if !ok || reservation.Ordinal == nil {
		t.Fatalf("idle worker refused reservation: %#v", response.Body)
	}
	first := *reservation.Ordinal
	claimed := rtMust(relay.ClaimPendingCommands(true))
	rtEqual(t, len(claimed), 1)
	rtMust(relay.RecordCheckpointReady("upgrade-command"))
	response = relay.Handle(relayRequest("retry", reserve))
	retried, ok := rtOkPayload(t, response).(core.RelayResponsePayloadIdleReservation)
	if !ok || retried.Ordinal == nil || *retried.Ordinal != first {
		t.Fatalf("a retried reservation must return the first ordinal: %#v", response.Body)
	}
	submitRelay(relay, "after-command", prompt("next turn"))
	if claimed := rtMust(relay.ClaimPendingCommands(true)); len(claimed) != 0 {
		t.Fatalf("the barrier must hold queued work: %#v", claimed)
	}
	rtMust2(relay.CancelCheckpointBarrierOnDisconnect("upgrade-command"))
	claimed = rtMust(relay.ClaimPendingCommands(true))
	rtEqual(t, len(claimed), 1)
	rtEqual(t, claimed[0].CommandID, "after-command")
}

func TestClassifierInputHandoffPreservesRunningChildrenAndStopControls(t *testing.T) {
	temp := t.TempDir()
	relay := rtMust(openRelay(t, temp, session, "test"))
	setVerdictHarness(t, relay, core.HarnessKindClaude)
	relay.SetBackgroundWorkPolicy(BackgroundWorkPolicyAirTasks)
	submitRelay(relay, "approval", prompt("Prepare deployment while analyzing the heap independently."))
	rtMust(relay.ClaimPendingCommands(true))
	rtMust(relay.RecordObservation(core.RelayObservationNativeAgent{Event: core.NativeAgentEventSpawned{
		SessionID:       "heap",
		ParentSessionID: nil,
		Name:            "heap",
		Task:            "Independent heap analysis",
		Capabilities:    core.NativeAgentCapabilities{Cancel: true, Close: false},
	}}))
	rtMust(relay.RecordObservation(core.RelayObservationNativeAgent{Event: core.NativeAgentEventState{
		SessionID: "heap",
		State:     core.NativeAgentStateRunning,
	}}))
	rtNoErr(relay.setAirTasks([]AirTaskFixture{airTask("build", "Independent build")}))
	rtNoErr(relay.AirTaskChanged("root", core.AirTaskUpdateChanged{
		TaskID:      "build",
		Description: nil,
		CanStop:     rtBool(true),
	}))
	before := relay.OperationalState()
	rtEqual(t, before.NativeAgentCount, 1)
	rtMust(relay.RecordCommandCompleted("approval", rtPromptOutcome(core.AwaitingInputStopReason)))
	after := relay.OperationalState()
	if !rtIsIdle(after) {
		t.Fatalf("%#v", after)
	}
	rtEqual(t, after.NativeAgents, before.NativeAgents)
	rtEqual(t, after.NativeAgentCount, 1)
	rtEqual(t, after.BackgroundCommands, before.BackgroundCommands)
	if _, err := relay.BackgroundTaskStopTarget("native-agent:heap"); err != nil {
		t.Fatalf("the running child must stay stoppable: %v", err)
	}
	if _, err := relay.BackgroundTaskStopTarget("air:4:root:build"); err != nil {
		t.Fatalf("the running task must stay stoppable: %v", err)
	}
	if after.IsQuiet() {
		t.Fatal("running children keep the session from being quiet")
	}
	if _, pending := relay.PendingRepliedVerdict(); pending {
		t.Fatal("a handoff must not ask for a replied verdict")
	}
	// Repeated child output must not undo the accepted parent handoff.
	rtMust(relay.RecordObservation(core.RelayObservationNativeAgent{Event: core.NativeAgentEventUpdate{
		SessionID: "heap",
		Update:    rtSessionUpdateJSON(`{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"Still analyzing."}}`),
	}}))
	if !rtIsIdle(relay.OperationalState()) {
		t.Fatal("child output undid the parent handoff")
	}
}

func TestInferredFinishedHandoffMarksTheTrackedTurnIdle(t *testing.T) {
	temp := t.TempDir()
	relay := rtMust(openRelay(t, temp, session, "test"))
	setVerdictHarness(t, relay, core.HarnessKindClaude)
	submitRelay(relay, "finished-prompt", prompt("Finish the implementation."))
	rtMust(relay.ClaimPendingCommands(true))
	rtMust(relay.RecordCommandCompleted("finished-prompt", rtPromptOutcome(core.InferredFinishedStopReason)))
	if !rtIsIdle(relay.OperationalState()) {
		t.Fatal("an inferred finish is idle")
	}
}

func TestRunningTurnContextTracksDurableAuthorizationUpdates(t *testing.T) {
	temp := t.TempDir()
	relay := rtMust(openRelay(t, temp, session, "test"))
	turnContext := relay.TurnContext()
	submitRelay(relay, "authorization-prompt", prompt("Finish the report and include the test results."))
	rtEqual(t, len(rtMust(relay.ClaimPendingCommands(true))), 1)
	authorization := turnContext.AuthorizationContext()
	if authorization == nil {
		t.Fatal("a running prompt has an authorization context")
	}
	rtEqual(t, len(authorization.Messages), 1)
	rtEqual(t, authorization.Messages[0].Role, "user")
	rtEqual(t, authorization.Messages[0].Text, "Finish the report and include the test results.")

	rtMust(relay.RecordSessionUpdate(rtSessionUpdateJSON(`{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"The report is complete."}}`)))
	rtNoErr(relay.flushPendingTextChunk())
	authorization = turnContext.AuthorizationContext()
	if authorization == nil {
		t.Fatal("a running prompt has an authorization context")
	}
	last := authorization.Messages[len(authorization.Messages)-1]
	rtEqual(t, last.Role, "assistant")
	rtEqual(t, last.Text, "The report is complete.")
}

func TestNativeReplayDoesNotPublishProvisionalWorkOrLoseRetainedAgents(t *testing.T) {
	temp := t.TempDir()
	relay := rtMust(openRelay(t, temp, session, "test"))
	spawn := func(id string) core.NativeAgentEvent {
		return core.NativeAgentEventSpawned{
			SessionID:       id,
			ParentSessionID: nil,
			Name:            id,
			Task:            "task",
			Capabilities:    core.NativeAgentCapabilities{},
		}
	}
	for _, event := range []core.NativeAgentEvent{
		spawn("retained"),
		core.NativeAgentEventState{SessionID: "retained", State: core.NativeAgentStateCompleted},
		core.NativeAgentEventReplayBegin{},
		spawn("replayed"),
	} {
		rtMust(relay.RecordObservation(core.RelayObservationNativeAgent{Event: event}))
	}
	rtEqual(t, relay.OperationalState().NativeAgentCount, 0)
	rtEqual(t, len(relay.OperationalState().NativeAgents), 1)
	rtMust(relay.RecordObservation(core.RelayObservationNativeAgent{Event: core.NativeAgentEventReplayCommit{}}))
	rtEqual(t, len(relay.OperationalState().NativeAgents), 2)
	rtEqual(t, relay.OperationalState().NativeAgentCount, 0)
	rtMust(relay.RecordObservation(core.RelayObservationNativeAgent{Event: core.NativeAgentEventDisconnected{}}))
	rtEqual(t, relay.OperationalState().NativeAgentCount, 0)
}

// assertSteeringProjectionMatches replays the journal through the
// daemon-style steering projection and requires it to match the worker-owned
// snapshot at every event.
func assertSteeringProjectionMatches(t *testing.T, relay *DurableRelay) {
	t.Helper()
	events := rtMust(relay.EventsAfter(0, core.RelayEventGenesisDigest))
	replayed := core.NewRelaySnapshot(session)
	var projected *core.SteeringOperation
	for index := range events {
		event := &events[index]
		if stateful, ok := core.RelayObservationStateful(event.Observation); ok {
			rtNoErr(replayed.ApplyStatefulObservation(stateful, event.Ordinal, event.RecordedAtMs, event.Digest))
		}
		replayed.AdvanceFrontier(event.Ordinal, event.Digest)
		if transition, ok := core.SteeringEventOf(event); ok {
			projected = core.SteeringEventApply(transition, projected)
		}
		queued := make([]string, 0, len(replayed.QueuedPrompts))
		for _, prompt := range replayed.QueuedPrompts {
			queued = append(queued, prompt.CommandID)
		}
		projected = core.SteeringEventFinalize(projected, queued)
		if !reflect.DeepEqual(projected, replayed.Steering) {
			t.Fatalf("steering projection diverged at ordinal %d\n  projected: %#v\n   snapshot: %#v", event.Ordinal, projected, replayed.Steering)
		}
	}
}

func TestUncertainSteeringSurvivesRestartAndRequiresExplicitRetry(t *testing.T) {
	temp := t.TempDir()
	relay := rtMust(openRelay(t, temp, session, "test"))
	submitRelay(relay, "prompt-first", prompt("first"))
	rtMust(relay.ClaimPendingCommands(true))
	submitRelay(relay, "prompt-queued", prompt("next"))
	steer := core.RelayCommandSteer{ActivePromptID: "prompt-first", QueuedPromptID: "prompt-queued"}
	submitRelay(relay, "steer-first", steer)
	_, refusal, err := relay.submitCommand("steer-repeat", steer)
	rtNoErr(err)
	if refusal == nil {
		t.Fatal("a second steer of the same prompt must be refused")
	}
	claimed := rtMust(relay.ClaimPendingCommands(true))
	rtEqual(t, len(claimed), 1)
	if relay.snapshot.CheckpointBarrier != nil {
		t.Fatal("the steer runs before the queued checkpoint")
	}
	rtEqual(t, claimed[0].SteeringPrompt.QueuedCommandID, "prompt-queued")
	submitRelay(relay, "checkpoint-earlier", core.RelayCommandBeginCheckpoint{
		Reason:                     nil,
		PreservesUncertainSteering: false,
	})
	rtMust(relay.RecordCommandInterrupted("steer-first", core.OutcomeReasonRuntimeFailure, "connection lost"))
	rtMust(relay.RecordCommandInterrupted("prompt-first", core.OutcomeReasonRuntimeFailure, "harness restarted"))
	if claimed := rtMust(relay.ClaimPendingCommands(true)); len(claimed) != 0 {
		t.Fatalf("uncertain steering must hold the queue: %#v", claimed)
	}
	legacy := rtMust(core.UnmarshalRelayCommandJSON([]byte(`{"type":"begin_checkpoint","data":{"reason":null}}`)))
	rtEqual(t, core.RelayCommandMinimumProtocol(legacy), core.RelayMinProtocolVersion)
	_, refusal, err = relay.submitCommand("checkpoint-legacy", legacy)
	rtNoErr(err)
	if refusal == nil {
		t.Fatal("a legacy checkpoint must not carry uncertain steering")
	}
	_, refusal, err = relay.submitCommand("checkpoint-held", core.RelayCommandBeginCheckpoint{
		Reason:                     nil,
		PreservesUncertainSteering: false,
	})
	rtNoErr(err)
	if refusal == nil {
		t.Fatal("a checkpoint must wait for uncertain steering")
	}
	submitRelay(relay, "prompt-behind", prompt("behind"))
	state := relay.OperationalState()
	if facts := state.Facts(); facts.QueuedCommands != 0 {
		t.Fatalf("queued commands = %d", facts.QueuedCommands)
	}
	if claimed := rtMust(relay.ClaimPendingCommands(true)); len(claimed) != 0 {
		t.Fatalf("%#v", claimed)
	}
	relay.Shutdown()
	relay = rtMust(openRelay(t, temp, session, "test"))
	rtEqual(t, relay.OperationalState().Steering.Status, core.SteeringStatusUnconfirmed)
	if claimed := rtMust(relay.ClaimPendingCommands(true)); len(claimed) != 0 {
		t.Fatalf("uncertain steering must hold the queue after restart: %#v", claimed)
	}
	capable := core.RelayCommandBeginCheckpoint{Reason: nil, PreservesUncertainSteering: true}
	rtEqual(t, core.RelayCommandMinimumProtocol(capable), core.RelayCheckpointUncertainSteeringProtocol)
	submitRelay(relay, "checkpoint-capable", capable)
	rtEqual(t, rtMust(relay.ClaimPendingCommands(true))[0].CommandID, "checkpoint-capable")
	rtMust(relay.RecordCheckpointReady("checkpoint-capable"))
	submitRelease(relay, "release-capable", "checkpoint-capable")
	submitRelay(relay, "resolve-steering", core.RelayCommandResolveSteering{SteeringID: "steer-first"})
	claimed = rtMust(relay.ClaimPendingCommands(true))
	rtEqual(t, len(claimed), 1)
	rtEqual(t, claimed[0].CommandID, "prompt-queued")
	assertSteeringProjectionMatches(t, relay)
}

func TestSteeringProjectionMatchesTheSnapshotWhenASteerIsAppliedOrReturned(t *testing.T) {
	for _, row := range []struct {
		outcome  string
		expected core.SteeringStatus
	}{
		{"applied", core.SteeringStatusApplied},
		{"returned", core.SteeringStatusResolved},
	} {
		temp := t.TempDir()
		relay := rtMust(openRelay(t, temp, session, "test"))
		submitRelay(relay, "prompt-first", prompt("first"))
		rtMust(relay.ClaimPendingCommands(true))
		submitRelay(relay, "prompt-queued", prompt("queued"))
		submitRelay(relay, "steer-first", core.RelayCommandSteer{ActivePromptID: "prompt-first", QueuedPromptID: "prompt-queued"})
		rtEqual(t, len(rtMust(relay.ClaimPendingCommands(true))), 1)
		var completed core.RelayCommandOutcome
		if row.outcome == "applied" {
			completed = core.RelayCommandOutcomeSteered{QueuedCommandID: "prompt-queued"}
		} else {
			completed = core.RelayCommandOutcomeSteeringReturned{QueuedCommandID: "prompt-queued"}
		}
		rtMust(relay.RecordCommandCompleted("steer-first", completed))
		if relay.snapshot.Steering == nil {
			t.Fatalf("%s: no steering operation", row.outcome)
		}
		rtEqual(t, relay.snapshot.Steering.Status, row.expected)
		assertSteeringProjectionMatches(t, relay)
	}
}

func TestArchiveSeedKeepsUncertainSteeringUntilExplicitRetry(t *testing.T) {
	temp := t.TempDir()
	seed := []byte(fmt.Sprintf(`{
		"event_frontier": 0,
		"event_frontier_digest": %q,
		"queued_prompts": [{"command_id":"prompt-queued", "queued_at_ms": 1, "content":[{"type":"text", "text":"next"}]}],
		"uncertain_steering": {"command_id":"steer-first", "active_prompt_id":"prompt-first", "queued_prompt_id":"prompt-queued", "message":"connection lost"}
	}`, core.RelayEventGenesisDigest))
	rtNoErr(os.WriteFile(core.RestoredRelaySeedPath(temp), seed, 0o600))
	relay := rtMust(openRelay(t, temp, session, "test"))
	rtEqual(t, relay.OperationalState().Steering.Status, core.SteeringStatusUnconfirmed)
	if claimed := rtMust(relay.ClaimPendingCommands(true)); len(claimed) != 0 {
		t.Fatalf("%#v", claimed)
	}
	submitRelay(relay, "resolve-steering", core.RelayCommandResolveSteering{SteeringID: "steer-first"})
	rtEqual(t, rtMust(relay.ClaimPendingCommands(true))[0].CommandID, "prompt-queued")
	second := t.TempDir()
	rtNoErr(os.WriteFile(core.RestoredRelaySeedPath(second), seed, 0o600))
	relay.Shutdown()
	relay = rtMust(openRelay(t, second, session, "test"))
	submitRelay(relay, "remove-queued", core.RelayCommandRemoveQueuedPrompt{QueuedCommandID: "prompt-queued"})
	if queued := relay.OperationalState().QueuedPrompts; len(queued) != 0 {
		t.Fatalf("%#v", queued)
	}
	rtEqual(t, relay.OperationalState().Steering.Status, core.SteeringStatusResolved)
}

func TestQueuedPromptsAreSteeredIntoTheRunningTurnOneAtATime(t *testing.T) {
	temp := t.TempDir()
	relay := relaySteeringAutomatically(t, temp)
	queuePrompt(t, relay, "prompt-second", "also this")
	steer := claimedSteerOf(t, rtMust(relay.ClaimPendingCommands(true)), "prompt-second")
	rtEqual(t, relay.OperationalState().Steering.Status, core.SteeringStatusPending)

	queuePrompt(t, relay, "prompt-third", "and this")
	if claimed := rtMust(relay.ClaimPendingCommands(true)); len(claimed) != 0 {
		t.Fatalf("a second steer waits for the first to settle: %#v", claimed)
	}

	rtMust(relay.RecordCommandCompleted(steer, core.RelayCommandOutcomeSteered{QueuedCommandID: "prompt-second"}))
	claimedSteerOf(t, rtMust(relay.ClaimPendingCommands(true)), "prompt-third")
}

func TestAutomaticSteeringStopsForATurnThatReturnedASteer(t *testing.T) {
	temp := t.TempDir()
	relay := relaySteeringAutomatically(t, temp)
	queuePrompt(t, relay, "prompt-second", "also this")
	steer := claimedSteerOf(t, rtMust(relay.ClaimPendingCommands(true)), "prompt-second")
	rtMust(relay.RecordCommandCompleted(steer, core.RelayCommandOutcomeSteeringReturned{QueuedCommandID: "prompt-second"}))
	if claimed := rtMust(relay.ClaimPendingCommands(true)); len(claimed) != 0 {
		t.Fatalf("%#v", claimed)
	}

	// The returned prompt runs as the next turn.
	rtMust(relay.RecordCommandCompleted("prompt-first", rtPromptOutcome("EndTurn")))
	claimed := rtMust(relay.ClaimPendingCommands(true))
	rtEqual(t, len(claimed), 1)
	rtEqual(t, claimed[0].CommandID, "prompt-second")
}

func TestAntigravityAutomaticSteeringWaitsForElicitationResolution(t *testing.T) {
	temp := t.TempDir()
	relay := relaySteeringAutomatically(t, temp)
	setVerdictHarness(t, relay, core.HarnessKindAntigravity)
	relay.SetSteeringDeliveryMode(core.HarnessKindAntigravity, true)
	question := rtMust(core.ElicitationRequestFromACPParams("question", json.RawMessage(fmt.Sprintf(`{
		"mode":"form", "sessionId":%q, "message":"Which option?", "requestedSchema":{"type":"object","properties":{}}
	}`, session))))
	rtMust(relay.RecordObservation(core.RelayObservationElicitationRequested{Request: question}))
	queuePrompt(t, relay, "prompt-second", "also this")
	if claimed := rtMust(relay.ClaimPendingCommands(true)); len(claimed) != 0 {
		t.Fatalf("%#v", claimed)
	}
	rtMust(relay.RecordObservation(core.RelayObservationElicitationResolved{ElicitationID: "question", Action: "accept"}))
	claimedSteerOf(t, rtMust(relay.ClaimPendingCommands(true)), "prompt-second")
}

func TestAcpMailboxOwnsActivePromptButHookDrainsAutonomousTurn(t *testing.T) {
	temp := t.TempDir()
	relay := rtMust(openRelayForHarness(t, temp, session, "test", core.HarnessKindDsh, nil))
	relay.SetSteeringSupported(rtBool(true))
	relay.SetAutomaticSteering(true)
	queuePrompt(t, relay, "prompt-first", "work")
	rtEqual(t, len(rtMust(relay.ClaimPendingCommands(true))), 1)
	event := mailboxFixtureEvent("mailbox", true)
	submitRelay(relay, "mailbox-command", core.RelayCommandDeliverMailboxEvent{Event: event})
	if _, count := drainMailboxForTest(t, relay, "active-hook"); count != 0 {
		t.Fatalf("drained %d", count)
	}
	finishPrompt(relay, "prompt-first")
	if _, count := drainMailboxForTest(t, relay, "autonomous-hook"); count != 1 {
		t.Fatalf("drained %d", count)
	}
}

func TestDshMailboxHookLeaseBlocksWakingSteerUntilAck(t *testing.T) {
	relay := rtMust(openRelayForHarness(t, t.TempDir(), session, "test", core.HarnessKindDsh, nil))
	relay.SetSteeringSupported(rtBool(true))
	relay.SetAutomaticSteering(true)
	queuePrompt(t, relay, "prompt-first", "work")
	rtEqual(t, len(rtMust(relay.ClaimPendingCommands(true))), 1)
	submitRelay(relay, "first-mail", core.RelayCommandDeliverMailboxEvent{Event: mailboxFixtureEvent("first", false)})
	_, count, lease := requestMailboxDrainForTest(t, relay, "active")
	rtEqual(t, count, 1)
	if lease == nil {
		t.Fatal("the drain leased no mail")
	}
	submitRelay(relay, "second-mail", core.RelayCommandDeliverMailboxEvent{Event: mailboxFixtureEvent("second", true)})
	if claimed := rtMust(relay.ClaimPendingCommands(true)); len(claimed) != 0 {
		t.Fatalf("%#v", claimed)
	}
	if _, count := drainMailboxForTest(t, relay, "waking-hook"); count != 0 {
		t.Fatalf("drained %d", count)
	}
	if rtMust(relay.ClaimPendingMailboxSteer(true)) != nil {
		t.Fatal("steered during hook lease")
	}
	rtMust(relay.ackMailbox(*lease))
	if rtMust(relay.ClaimPendingMailboxSteer(true)) == nil {
		t.Fatal("waking mail was not released after hook acknowledgement")
	}
}

func TestAntigravityPreInvocationDrainsWakingMailDuringTurn(t *testing.T) {
	relay := relaySteeringAutomatically(t, t.TempDir())
	setVerdictHarness(t, relay, core.HarnessKindAntigravity)
	relay.SetSteeringDeliveryMode(core.HarnessKindAntigravity, true)
	relay.SetMailboxDeliveryMode(core.MailboxDeliveryModeToolBoundary)
	relay.SetHarnessTurnPolicy(HarnessTurnPolicyAntigravity)
	submitRelay(relay, "deliver-wake-1", core.RelayCommandDeliverMailboxEvent{Event: mailboxFixtureEvent("wake", true)})
	rtEqual(t, len(rtMust(relay.ClaimPendingCommands(true))), 0)
	if rtMust(relay.ClaimPendingMailboxSteer(true)) != nil || relay.snapshot.Steering != nil || len(relay.snapshot.QueuedPrompts) != 0 {
		t.Fatal("PreInvocation mail entered ACP steering or the queue")
	}
	_, count, lease := drainPostToolBatch(t, relay)
	rtEqual(t, count, 1)
	acknowledgeMailboxForTest(t, relay, "ack", *lease)
	rtEqual(t, len(relay.snapshot.PendingMailboxEvents), 0)
}

// Hard-won: #1473: DSH held ready oracle answers until the lead's hours-long turn ended.
func TestDshMailboxSteersPendingEventsWithoutQueueing(t *testing.T) {
	for _, outcome := range []string{"injected", "returned", "rejected"} {
		t.Run(outcome, func(t *testing.T) {
			relay := rtMust(openRelayForHarness(t, t.TempDir(), session, "test", core.HarnessKindDsh, nil))
			relay.SetSteeringSupported(rtBool(true))
			relay.SetAutomaticSteering(true)
			relay.setAcpReady(true)
			queuePrompt(t, relay, "prompt-first", "work continues")
			rtEqual(t, len(rtMust(relay.ClaimPendingCommands(true))), 1)
			first := mailboxFixtureEvent("oracle-answer", true)
			submitRelay(relay, "mailbox-first", core.RelayCommandDeliverMailboxEvent{Event: first})
			rtEqual(t, len(rtMust(relay.ClaimPendingCommands(true))), 0)
			steer := rtMust(relay.ClaimPendingMailboxSteer(true))
			if steer == nil {
				t.Fatal("missing mailbox steer")
			}
			rtEqual(t, steer.ActivePromptID, "prompt-first")
			rtEqual(t, steer.Prompt, []schema.ContentBlock{relayTextBlock(core.RenderMailboxEvents([]core.MailboxEvent{first}))})
			if _, count := drainMailboxForTest(t, relay, "competing-hook"); count != 0 {
				t.Fatalf("drained %d events", count)
			}
			submitRelay(relay, "mailbox-first-retry", core.RelayCommandDeliverMailboxEvent{Event: first})
			second := mailboxFixtureEvent("child-handback", true)
			submitRelay(relay, "mailbox-second", core.RelayCommandDeliverMailboxEvent{Event: second})
			if rtMust(relay.ClaimPendingMailboxSteer(true)) != nil || relay.snapshot.Steering != nil || len(relay.snapshot.QueuedPrompts) != 0 {
				t.Fatal("duplicate steer or queued mail")
			}
			batch := []core.MailboxEvent{first, second}
			rtEqual(t, relay.snapshot.PendingMailboxEvents, batch)
			if outcome == "injected" {
				rtEqual(t, rtMust(relay.AckMailboxSteer(steer.LeaseID, steer.ActivePromptID)), true)
				rtEqual(t, relay.snapshot.SteeredPromptContexts["prompt-first"], steer.Prompt)
				next := rtMust(relay.ClaimPendingMailboxSteer(true))
				if next == nil || next.LeaseID == steer.LeaseID {
					t.Fatal("missing fresh lease")
				}
				rtEqual(t, next.Prompt, []schema.ContentBlock{relayTextBlock(core.RenderMailboxEvents(batch[1:]))})
				return
			}
			// A stale release for another lease must not clear this lease or block the prompt.
			rtNoErr(relay.ReleaseMailboxSteer("stale-lease-id", steer.ActivePromptID))
			if relay.activeMailboxSteer == nil || relay.activeMailboxSteer.leaseID != steer.LeaseID {
				t.Fatal("stale release mutated active mailbox steer lease")
			}
			blocked := ""
			if outcome == "rejected" {
				blocked = steer.ActivePromptID
			}
			rtNoErr(relay.ReleaseMailboxSteer(steer.LeaseID, blocked))
			if rtMust(relay.ClaimPendingMailboxSteer(true)) != nil {
				t.Fatal("retried released steer on the same active prompt")
			}
			rtEqual(t, relay.snapshot.PendingMailboxEvents, batch)
			if relay.snapshot.Steering != nil || len(relay.snapshot.QueuedPrompts) != 0 {
				t.Fatal("released mail entered the prompt queue")
			}
			finishPrompt(relay, "prompt-first")
			claimed := rtMust(relay.ClaimPendingCommands(true))
			rtEqual(t, len(claimed), 1)
			rtEqual(t, claimed[0].Command, core.RelayCommandMailboxWake{Events: batch})
			rtEqual(t, len(relay.snapshot.PendingMailboxEvents), 0)
		})
	}
}

func TestUnacknowledgedMailboxSteerReturnsOnRestartLikeHookLease(t *testing.T) {
	temp := t.TempDir()
	first := mailboxFixtureEvent("parent-first", true)
	second := mailboxFixtureEvent("parent-second", true)
	var ordinalBeforeClaim uint64
	{
		relay := rtMust(openRelayForHarness(t, temp, session, "test", core.HarnessKindCodex, nil))
		setVerdictHarness(t, relay, core.HarnessKindCodex)
		relay.SetMailboxDeliveryMode(core.MailboxDeliveryModeToolBoundary)
		relay.SetSteeringSupported(rtBool(true))
		relay.SetAutomaticSteering(true)
		relay.setAcpReady(true)
		queuePrompt(t, relay, "prompt-first", "work")
		rtEqual(t, len(rtMust(relay.ClaimPendingCommands(true))), 1)
		submitRelay(relay, "deliver-first", core.RelayCommandDeliverMailboxEvent{Event: first})
		ordinalBeforeClaim = relay.LatestOrdinal()
		if rtMust(relay.ClaimPendingMailboxSteer(true)) == nil {
			t.Fatal("missing parent steer")
		}
		rtEqual(t, relay.LatestOrdinal(), ordinalBeforeClaim)
		submitRelay(relay, "deliver-second", core.RelayCommandDeliverMailboxEvent{Event: second})
		relay.Shutdown()
	}

	rtNoErr(os.Remove(filepath.Join(temp, core.RelayStateFile)))
	replayed := rtMust(openRelayForHarness(t, temp, session, "test", core.HarnessKindCodex, nil))
	defer replayed.Shutdown()
	rtEqual(t, replayed.snapshot.PendingMailboxEvents, []core.MailboxEvent{first, second})
	if replayed.activeMailboxSteer != nil {
		t.Fatal("in-memory steer lease survived restart")
	}
	if _, delivered := replayed.snapshot.DeliveredMailboxEventKeys[first.Key]; delivered {
		t.Fatal("unacknowledged steer consumed event key")
	}
}

func TestClaudeAutomaticSteerIsDeliveredAndCompletedByPostToolBatch(t *testing.T) {
	temp := t.TempDir()
	relay := runningClaudeTurn(t, temp, true)
	relay.SetAutomaticSteering(true)
	queuePrompt(t, relay, "prompt-second", "Please change direction.")

	if claimed := rtMust(relay.ClaimPendingCommands(true)); len(claimed) != 0 {
		t.Fatalf("%#v", claimed)
	}
	rtEqual(t, relay.OperationalState().Steering.Status, core.SteeringStatusPending)
	text, count, leaseID := drainPostToolBatch(t, relay)
	rtEqual(t, count, 1)
	rtEqual(t, text, rtString("<user_message_sent_while_working>\nPlease change direction.\n</user_message_sent_while_working>"))
	if leaseID == nil {
		t.Fatal("a boundary steer creates a hook lease")
	}
	queued := false
	for _, prompt := range relay.snapshot.QueuedPrompts {
		queued = queued || prompt.CommandID == "prompt-second"
	}
	if !queued {
		t.Fatal("the steered prompt stays queued until the lease is acknowledged")
	}
	acknowledgeMailboxForTest(t, relay, "boundary-ack", *leaseID)

	rtEqual(t, relay.OperationalState().Steering.Status, core.SteeringStatusApplied)
	if len(relay.snapshot.QueuedPrompts) != 0 {
		t.Fatalf("%#v", relay.snapshot.QueuedPrompts)
	}
	if _, ok := relay.snapshot.Dispatches["prompt-second"]; ok {
		t.Fatal("the applied prompt is no longer dispatched")
	}
	if relay.snapshot.HandledCommands["prompt-second"].TerminalOrdinal == nil {
		t.Fatal("the applied prompt is terminal")
	}
	delivered := 0
	for _, event := range retainedEvents(relay) {
		if observation, ok := event.Observation.(core.RelayObservationMailboxEventsDelivered); ok && observation.Steering != nil {
			delivered++
		}
	}
	rtEqual(t, delivered, 1)

	relay.Shutdown()
	replayed := rtMust(openRelayForHarness(t, temp, session, "test", core.HarnessKindClaude, nil))
	rtEqual(t, replayed.OperationalState().Steering.Status, core.SteeringStatusApplied)
	// Restart recovery waits for the replacement bridge; acknowledged steering
	// remains compacted and must not become another queued request.
	rtEqual(t, len(replayed.snapshot.QueuedPrompts), 1)
	if !core.IsRestartContinuation(replayed.snapshot.QueuedPrompts[0].CommandID) {
		t.Fatalf("unexpected queued prompt %s", replayed.snapshot.QueuedPrompts[0].CommandID)
	}
	rtMust(replayed.RecordObservation(rtSessionConfigured()))
	rtMust(replayed.ClaimPendingCommands(true))
	if len(replayed.snapshot.QueuedPrompts) != 0 {
		t.Fatalf("%#v", replayed.snapshot.QueuedPrompts)
	}
	if _, count, _ := drainPostToolBatch(t, replayed); count != 0 {
		t.Fatalf("the applied steer was delivered again (%d)", count)
	}
}

// rtSessionConfigured is RelayObservation::SessionConfigured with no options.
func rtSessionConfigured() core.RelayObservationSessionConfigured {
	return core.RelayObservationSessionConfigured{ConfigOptions: []schema.SessionConfigOption{}}
}

// rtMust2 is rtMust for a call with two results besides its error.
func rtMust2[A, B any](first A, second B, err error) (A, B) {
	rtNoErr(err)
	return first, second
}

// rtOnlyClaimed is `let [only] = claimed.as_slice() else { panic!(...) }`.
func rtOnlyClaimed(t *testing.T, claimed []core.ClaimedRelayCommand, why string) core.ClaimedRelayCommand {
	t.Helper()
	if len(claimed) != 1 {
		t.Fatalf("%s, got %#v", why, claimed)
	}
	return claimed[0]
}

func rtNoClaims(t *testing.T, relay *DurableRelay) {
	t.Helper()
	if claimed := rtMust(relay.ClaimPendingCommands(true)); len(claimed) != 0 {
		t.Fatalf("expected no claims, got %#v", claimed)
	}
}

// rtSteeredDeliveries counts retained MailboxEventsDelivered events that
// delivered a steer.
func rtSteeredDeliveries(relay *DurableRelay) int {
	delivered := 0
	for _, event := range retainedEvents(relay) {
		if observation, ok := event.Observation.(core.RelayObservationMailboxEventsDelivered); ok && observation.Steering != nil {
			delivered++
		}
	}
	return delivered
}

func TestClaudeExplicitSteerIsDeliveredAtThePostToolBatchBoundary(t *testing.T) {
	temp := t.TempDir()
	relay := runningClaudeTurn(t, temp, true)
	queuePrompt(t, relay, "prompt-second", "Please take this into account.")
	submitRelay(relay, "explicit-steer", core.RelayCommandSteer{ActivePromptID: "prompt-first", QueuedPromptID: "prompt-second"})

	rtNoClaims(t, relay)
	text, count, leaseID := drainPostToolBatch(t, relay)
	rtEqual(t, count, 1)
	rtEqual(t, text, rtString("<user_message_sent_while_working>\nPlease take this into account.\n</user_message_sent_while_working>"))
	if leaseID == nil {
		t.Fatal("explicit steer needs a PostToolBatch lease")
	}
	acknowledgeMailboxForTest(t, relay, "explicit-steer-ack", *leaseID)
	rtEqual(t, relay.OperationalState().Steering.Status, core.SteeringStatusApplied)
	if len(relay.snapshot.QueuedPrompts) != 0 {
		t.Fatalf("%#v", relay.snapshot.QueuedPrompts)
	}
}

func TestAdmittedClaudeSteerReturnsIfItsBoundaryHookBecomesUnavailable(t *testing.T) {
	temp := t.TempDir()
	relay := runningClaudeTurn(t, temp, true)
	queuePrompt(t, relay, "prompt-second", "Continue with this request.")
	submitRelay(relay, "explicit-steer", core.RelayCommandSteer{ActivePromptID: "prompt-first", QueuedPromptID: "prompt-second"})
	// Availability can change after an operation has already been admitted.
	relay.SetSteeringDeliveryMode(core.HarnessKindClaude, false)
	rtNoClaims(t, relay)

	rtMust(relay.RecordCommandCompleted("prompt-first", rtPromptOutcome("EndTurn")))
	rtEqual(t, relay.OperationalState().Steering.Status, core.SteeringStatusResolved)
	next := rtOnlyClaimed(t, rtMust(relay.ClaimPendingCommands(true)), "the returned prompt must run as the next normal command")
	rtEqual(t, next.CommandID, "prompt-second")
	if _, ok := next.Command.(core.RelayCommandPrompt); !ok {
		t.Fatalf("expected a prompt, got %#v", next.Command)
	}
	if next.SteeringPrompt != nil {
		t.Fatal("a returned steer runs as a normal prompt")
	}
}

// Hard-won: d3fde1066: a tool boundary during the interrupt fed the steer to the dying turn.
func TestInterruptingAPendingClaudeSteerRunsItsPromptNext(t *testing.T) {
	temp := t.TempDir()
	relay := runningClaudeTurn(t, temp, true)
	relay.SetAutomaticSteering(true)
	queuePrompt(t, relay, "prompt-second", "Please change direction.")
	rtNoClaims(t, relay)

	controls := relay.OperationalState().TurnControls
	rtEqual(t, controls.Status, core.TurnControlStatusPending)
	if controls.Interrupt == nil {
		t.Fatal("a pending steer stays interruptible")
	}
	submitRelay(relay, "interrupt", controls.Interrupt)
	cancel := rtOnlyClaimed(t, rtMust(relay.ClaimPendingCommands(true)), "the interrupt must reach the running turn")
	rtEqual(t, cancel.CommandID, "interrupt")

	if _, count, _ := drainPostToolBatch(t, relay); count != 0 {
		t.Fatalf("the interrupted turn received the steer (%d)", count)
	}
	rtMust(relay.RecordCommandCompleted("interrupt", core.RelayCommandOutcomeCancelled{}))
	rtMust(relay.RecordCommandCompleted("prompt-first", rtPromptOutcome("Cancelled")))

	rtEqual(t, relay.OperationalState().Steering.Status, core.SteeringStatusResolved)
	next := rtOnlyClaimed(t, rtMust(relay.ClaimPendingCommands(true)), "the returned prompt must run next")
	rtEqual(t, next.CommandID, "prompt-second")
}

func TestClaudeAttachmentSteerIsLeftForTheNextNormalPrompt(t *testing.T) {
	temp := t.TempDir()
	relay := runningClaudeTurn(t, temp, true)
	submitRelay(relay, "prompt-with-attachment", core.RelayCommandPrompt{Prompt: []schema.ContentBlock{
		{Kind: schema.ContentBlockKindText, Text: &schema.TextContent{Text: "Review this image."}},
		{Kind: schema.ContentBlockKindImage, Image: &schema.ImageContent{Data: "aW1hZ2U=", MimeType: "image/png"}},
	}})
	rtEqual(t, relay.OperationalState().TurnControls.Primary.Kind, core.TurnControlKindApplyQueued)
	_, refusal, err := relay.submitCommand("attachment-steer", core.RelayCommandSteer{ActivePromptID: "prompt-first", QueuedPromptID: "prompt-with-attachment"})
	rtNoErr(err)
	if refusal == nil {
		t.Fatal("an attachment prompt cannot be steered into a Claude turn")
	}
	rtNoClaims(t, relay)
	text, count, leaseID := drainPostToolBatch(t, relay)
	if text != nil || count != 0 || leaseID != nil {
		t.Fatalf("unexpected drain (%v, %d, %v)", text, count, leaseID)
	}

	rtMust(relay.RecordCommandCompleted("prompt-first", rtPromptOutcome("EndTurn")))
	next := rtOnlyClaimed(t, rtMust(relay.ClaimPendingCommands(true)), "the attachment prompt must run after the turn ends")
	rtEqual(t, next.CommandID, "prompt-with-attachment")
	if _, ok := next.Command.(core.RelayCommandPrompt); !ok {
		t.Fatalf("expected a prompt, got %#v", next.Command)
	}
	if next.SteeringPrompt != nil {
		t.Fatal("the attachment prompt runs as a normal prompt")
	}
}

func TestCodexSteerStillClaimsAnAcpSteeringPrompt(t *testing.T) {
	temp := t.TempDir()
	relay := rtMust(openRelayForHarness(t, temp, session, "test", core.HarnessKindCodex, nil))
	setVerdictHarness(t, relay, core.HarnessKindCodex)
	relay.SetSteeringDeliveryMode(core.HarnessKindCodex, false)
	submitRelay(relay, "prompt-first", prompt("work"))
	rtMust(relay.ClaimPendingCommands(true))
	queuePrompt(t, relay, "prompt-second", "Change direction.")
	submitRelay(relay, "codex-steer", core.RelayCommandSteer{ActivePromptID: "prompt-first", QueuedPromptID: "prompt-second"})

	claimed := rtOnlyClaimed(t, rtMust(relay.ClaimPendingCommands(true)), "Codex must keep claiming its ACP steer command")
	rtEqual(t, claimed.CommandID, "codex-steer")
	if claimed.SteeringPrompt == nil || claimed.SteeringPrompt.QueuedCommandID != "prompt-second" {
		t.Fatalf("unexpected steering prompt %#v", claimed.SteeringPrompt)
	}
}

func TestBoundarySteerReturnRetriesFromLastCommittedEvent(t *testing.T) {
	for commits, failure := range []string{"start", "completion"} {
		t.Run(failure, func(t *testing.T) {
			relay := runningClaudeTurn(t, t.TempDir(), true)
			queuePrompt(t, relay, "prompt-second", "Continue with this request.")
			submitRelay(relay, "explicit-steer", core.RelayCommandSteer{ActivePromptID: "prompt-first", QueuedPromptID: "prompt-second"})
			before := relay.LatestOrdinal()
			var leaseID *string
			if failure == "completion" {
				// Claiming starts the steer before the boundary hook can lease it.
				rtNoClaims(t, relay)
				_, _, leaseID = drainPostToolBatch(t, relay)
				if leaseID == nil {
					t.Fatal("expected a boundary lease")
				}
			}

			relay.injectCommitWriteFault()
			if err := relay.returnBoundarySteerAfterTurnEnd("prompt-first"); err == nil || relay.db.fault != nil {
				t.Fatalf("expected %s write to fail, got %v", failure, err)
			}
			// A failed completion must not leave a lease the old turn can acknowledge.
			if relay.hookLease() != nil {
				t.Fatal("ended turn still holds its steer lease")
			}
			rtEqual(t, relay.LatestOrdinal(), before+uint64(commits))
			if leaseID != nil {
				stale := rtMust(relay.ackMailbox(*leaseID))
				if ack, ok := stale.(core.RelayResponsePayloadMailboxAcknowledged); !ok || ack.Acknowledged {
					t.Fatalf("ended turn acknowledged the steer: %#v", stale)
				}
			}

			rtNoErr(relay.returnBoundarySteerAfterTurnEnd("prompt-first"))
			rtEqual(t, relay.LatestOrdinal(), before+2)
			events := retainedEvents(relay)
			start := events[len(events)-2].Observation.(core.RelayObservationCommandStarted)
			rtEqual(t, start.CommandID, "explicit-steer")
			done := events[len(events)-1].Observation.(core.RelayObservationCommandCompleted)
			rtEqual(t, done.CommandID, start.CommandID)
			rtEqual(t, done.Outcome, core.RelayCommandOutcomeSteeringReturned{QueuedCommandID: "prompt-second"})
		})
	}
}

func TestBoundarySteerLeaseTimeoutThenAckReplayDoesNotDeliverTwice(t *testing.T) {
	temp := t.TempDir()
	relay := runningClaudeTurn(t, temp, true)
	queuePrompt(t, relay, "prompt-second", "One boundary delivery.")
	submitRelay(relay, "timeout-steer", core.RelayCommandSteer{ActivePromptID: "prompt-first", QueuedPromptID: "prompt-second"})
	rtNoClaims(t, relay)
	_, _, firstLease := drainPostToolBatch(t, relay)
	if firstLease == nil {
		t.Fatal("first boundary hook leases the steer")
	}
	relay.activeHookLease.ExpiresAtMs = 0
	if !rtMust(relay.ExpireMailboxHookLeaseAndPromote(1)) {
		t.Fatal("the expired lease must be returned")
	}
	rtEqual(t, relay.OperationalState().Steering.Status, core.SteeringStatusPending)

	_, _, retryLease := drainPostToolBatch(t, relay)
	if retryLease == nil {
		t.Fatal("an expired lease can be retried")
	}
	acknowledgeMailboxForTest(t, relay, "timeout-steer-ack", *retryLease)
	stale := rtMust(relay.ackMailbox(*firstLease))
	if acknowledged, ok := stale.(core.RelayResponsePayloadMailboxAcknowledged); !ok || acknowledged.Acknowledged {
		t.Fatalf("a stale lease must not acknowledge: %#v", stale)
	}
	if len(relay.snapshot.QueuedPrompts) != 0 {
		t.Fatalf("%#v", relay.snapshot.QueuedPrompts)
	}
	rtEqual(t, rtSteeredDeliveries(relay), 1)

	relay.Shutdown()
	replayed := rtMust(openRelayForHarness(t, temp, session, "test", core.HarnessKindClaude, nil))
	rtEqual(t, replayed.OperationalState().Steering.Status, core.SteeringStatusApplied)
	if _, count, _ := drainPostToolBatch(t, replayed); count != 0 {
		t.Fatalf("the applied steer was delivered again (%d)", count)
	}
}

func TestSlashCommandsAndWaitingCheckpointsAreNotSteered(t *testing.T) {
	temp := t.TempDir()
	relay := relaySteeringAutomatically(t, temp)
	queuePrompt(t, relay, "prompt-review", "/review the parser")
	rtNoClaims(t, relay)

	temp = t.TempDir()
	relay = relaySteeringAutomatically(t, temp)
	submitRelay(relay, "checkpoint-1", core.RelayCommandBeginCheckpoint{Reason: nil})
	queuePrompt(t, relay, "prompt-second", "/home/me/notes.txt is wrong")
	for _, claimed := range rtMust(relay.ClaimPendingCommands(true)) {
		if _, steer := claimed.Command.(core.RelayCommandSteer); steer {
			t.Fatal("a checkpoint is waiting for this turn to end")
		}
	}
}

func TestAPathIsAMessageAndACommandNameIsNot(t *testing.T) {
	prompt := func(text string) []schema.ContentBlock {
		return []schema.ContentBlock{{Kind: schema.ContentBlockKindText, Text: &schema.TextContent{Text: text}}}
	}
	if !core.PromptIsSlashCommand(prompt("/review")) {
		t.Fatal("/review is a command")
	}
	if !core.PromptIsSlashCommand(prompt("  /plugin:run now")) {
		t.Fatal("/plugin:run is a command")
	}
	if core.PromptIsSlashCommand(prompt("/home/me/file")) {
		t.Fatal("a path is a message")
	}
	if core.PromptIsSlashCommand(prompt("/ nothing")) {
		t.Fatal("a bare slash is a message")
	}
	if core.PromptIsSlashCommand(prompt("fix /review")) {
		t.Fatal("a command after text is a message")
	}
}

func TestAReturnedSteerKeepsThePromptQueuedForTheNextTurn(t *testing.T) {
	temp := t.TempDir()
	relay := rtMust(openRelay(t, temp, session, "test"))
	submitRelay(relay, "prompt-first", prompt("first"))
	rtMust(relay.ClaimPendingCommands(true))
	submitRelay(relay, "prompt-queued", prompt("next"))
	submitRelay(relay, "steer-first", core.RelayCommandSteer{ActivePromptID: "prompt-first", QueuedPromptID: "prompt-queued"})
	rtMust(relay.ClaimPendingCommands(true))
	rtMust(relay.RecordCommandCompleted("steer-first", core.RelayCommandOutcomeSteeringReturned{QueuedCommandID: "prompt-queued"}))

	// Nothing was delivered and nothing waits on the user.
	state := relay.OperationalState()
	steering := state.Steering
	rtEqual(t, steering.Status, core.SteeringStatusResolved)
	if steering.Message != nil {
		t.Fatalf("unexpected steering message %q", *steering.Message)
	}
	rtEqual(t, len(state.QueuedPrompts), 1)
	rtEqual(t, state.QueuedPrompts[0].CommandID, "prompt-queued")

	rtMust(relay.RecordCommandCompleted("prompt-first", rtPromptOutcome("EndTurn")))
	claimed := rtMust(relay.ClaimPendingCommands(true))
	rtEqual(t, len(claimed), 1)
	rtEqual(t, claimed[0].CommandID, "prompt-queued")
}

// rtRefused asserts that submit_command answered with a protocol refusal.
func rtRefused(t *testing.T, relay *DurableRelay, commandID string, command core.RelayCommand) {
	t.Helper()
	_, refusal, err := relay.submitCommand(commandID, command)
	rtNoErr(err)
	if refusal == nil {
		t.Fatalf("%s must be refused", commandID)
	}
}

func TestSteeringRejectsChangedQueueAndConsumesLateConfirmedInputOnce(t *testing.T) {
	temp := t.TempDir()
	relay := rtMust(openRelay(t, temp, session, "test"))
	submitRelay(relay, "prompt-first", prompt("first"))
	rtMust(relay.ClaimPendingCommands(true))
	submitRelay(relay, "prompt-queued", prompt("next"))
	rtRefused(t, relay, "steer-stale", core.RelayCommandSteer{ActivePromptID: "prompt-first", QueuedPromptID: "changed-queue"})
	submitRelay(relay, "steer-first", core.RelayCommandSteer{ActivePromptID: "prompt-first", QueuedPromptID: "prompt-queued"})
	rtMust(relay.ClaimPendingCommands(true))
	rtRefused(t, relay, "remove-pending", core.RelayCommandRemoveQueuedPrompt{QueuedCommandID: "prompt-queued"})
	rtMust(relay.RecordObservation(core.RelayObservationSteeringUnconfirmed{CommandID: "steer-first", Message: "slow acknowledgment"}))
	rtMust(relay.RecordCommandCompleted("steer-first", core.RelayCommandOutcomeSteered{QueuedCommandID: "prompt-queued"}))
	if queued := relay.OperationalState().QueuedPrompts; len(queued) != 0 {
		t.Fatalf("%#v", queued)
	}
	rtEqual(t, relay.OperationalState().Steering.Status, core.SteeringStatusApplied)
	rtMust(relay.RecordCommandInterrupted("prompt-first", core.OutcomeReasonRuntimeFailure, "stopped"))
	rtNoClaims(t, relay)
	rtRefused(t, relay, "cancel-stale", core.RelayCommandCancelTurnFor{ActivePromptID: "prompt-first"})
}

// Hard-won: 0cfac73c: resuming an unused Codex thread without a rollout caused an endless worker restart loop.
func TestALocallyCreatedEmptyNativeSessionHasNoHistory(t *testing.T) {
	temp := t.TempDir()
	relay := rtMust(openRelay(t, temp, session, "1.0.0"))
	rtMust(relay.RecordObservation(rtOpenedSession("unused")))
	if relay.NativeSessionMayHaveHistory() {
		t.Fatal("a fresh session has no history")
	}
	// A prompt waiting in the durable queue never reached the agent.
	submitRelay(relay, "queued-prompt", prompt("queued work"))
	if relay.NativeSessionMayHaveHistory() {
		t.Fatal("a queued prompt gives no history")
	}
}

// Hard-won: #1701: a used prior native session made a fresh non-resumed open look like it had history.
func TestFreshNonResumedOpenClearsNativeUseAfterAUsedSession(t *testing.T) {
	temp := t.TempDir()
	relay := rtMust(openRelay(t, temp, session, "1.0.0"))
	rtMust(relay.RecordObservation(rtOpenedSession("old-antigravity")))
	if err := relay.MarkNativeSessionUsed(); err != nil {
		t.Fatal(err)
	}
	rtEqual(t, relay.NativeSessionHistory(), NativeSessionHistoryMayHaveHistory)

	rtMust(relay.RecordObservation(rtOpenedSession("new-claude-id")))
	if relay.snapshot.NativeSessionUsed {
		t.Fatal("a fresh open must clear the used flag")
	}
	rtEqual(t, relay.snapshot.NativeUseEvidence.Usage, core.NativeSessionUseUnused)
	rtEqual(t, relay.NativeSessionHistory(), NativeSessionHistoryCreatedHereUnused)

	resumed := rtOpenedSession("resumed-claude")
	resumed.Resumed = true
	rtMust(relay.RecordObservation(resumed))
	if !relay.snapshot.NativeSessionUsed {
		t.Fatal("a resumed open is used")
	}
	rtEqual(t, relay.snapshot.NativeUseEvidence.Usage, core.NativeSessionUseUsed)
	rtEqual(t, relay.NativeSessionHistory(), NativeSessionHistoryMayHaveHistory)

	// No version-1 evidence for this id: the sticky flag still protects it.
	relay.snapshot.NativeUseEvidence = nil
	relay.snapshot.NativeSessionUsed = true
	sameID := "same-id"
	relay.snapshot.NativeSessionID = &sameID
	rtMust(relay.RecordObservation(rtOpenedSession("same-id")))
	if !relay.snapshot.NativeSessionUsed {
		t.Fatal("a same-id reopen keeps the legacy flag")
	}
	rtEqual(t, relay.snapshot.NativeUseEvidence.Usage, core.NativeSessionUseUnknown)
	rtEqual(t, relay.NativeSessionHistory(), NativeSessionHistoryMayHaveHistory)
}

func TestADispatchedPromptGivesTheNativeSessionHistory(t *testing.T) {
	temp := t.TempDir()
	relay := rtMust(openRelay(t, temp, session, "1.0.0"))
	rtMust(relay.RecordObservation(rtOpenedSession("used")))
	submitRelay(relay, "dispatched-prompt", prompt("do work"))
	rtEqual(t, len(rtMust(relay.ClaimPendingCommands(true))), 1)
	if !relay.NativeSessionMayHaveHistory() {
		t.Fatal("a dispatched prompt gives history")
	}
}

func TestAReleasedRecoveryFloorDoesNotOverrideKnownUnusedNativeEvidence(t *testing.T) {
	temp := t.TempDir()
	relay := rtMust(openRelay(t, temp, session, "1.0.0"))
	rtMust(relay.RecordObservation(rtOpenedSession("unused")))
	if relay.NativeSessionMayHaveHistory() {
		t.Fatal("a fresh session has no history")
	}
	cursor := readyCheckpoint(relay, "checkpoint")
	submitFloor(relay, "archive-installed", cursor)
	if relay.NativeSessionMayHaveHistory() {
		t.Fatal("a released floor must not invent history")
	}
}

// Hard-won: c82d9df3: an empty Claude session opened above an archive floor was mistaken for used history.
func TestANativeSessionOpenedAfterARestoreFloorHasNoHistory(t *testing.T) {
	// A moved session starts from an archive seed, which sets the recovery
	// floor to the archive's frontier, and then opens a brand-new native
	// session above it. Nothing in the archive can belong to that session.
	temp := t.TempDir()
	rtNoErr(os.WriteFile(core.RestoredRelaySeedPath(temp), []byte(`{"event_frontier":227580,"event_frontier_digest":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}`), 0o644))

	relay := rtMust(openRelay(t, temp, session, "1.0.0"))
	rtEqual(t, relay.snapshot.RecoveryFloorOrdinal, uint64(227_580))
	// Before any session is opened the answer is unknown, so conservative.
	if !relay.NativeSessionMayHaveHistory() {
		t.Fatal("an unknown session may have history")
	}
	rtMust(relay.RecordObservation(rtOpenedSession("fresh")))
	if relay.NativeSessionMayHaveHistory() {
		t.Fatal("a session opened above the floor has no history")
	}

	// The opening ordinal must survive a worker restart and journal replay.
	relay.Shutdown()
	relay = rtMust(openRelay(t, temp, session, "1.0.0"))
	if relay.NativeSessionMayHaveHistory() {
		t.Fatal("the opening ordinal was lost on restart")
	}

	submitRelay(relay, "dispatched-prompt", prompt("do work"))
	rtEqual(t, len(rtMust(relay.ClaimPendingCommands(true))), 1)
	if !relay.NativeSessionMayHaveHistory() {
		t.Fatal("a dispatched prompt gives history")
	}
}

func TestAResumedNativeSessionHasHistoryAfterReopening(t *testing.T) {
	temp := t.TempDir()
	relay := rtMust(openRelay(t, temp, session, "1.0.0"))
	opened := rtOpenedSession("imported")
	opened.Resumed = true
	rtMust(relay.RecordObservation(opened))
	if !relay.NativeSessionMayHaveHistory() {
		t.Fatal("a resumed session may have history")
	}
	relay.Shutdown()
	relay = rtMust(openRelay(t, temp, session, "1.0.0"))
	if !relay.NativeSessionMayHaveHistory() {
		t.Fatal("a resumed session may have history after reopening")
	}
}

func TestAUsedNativeSessionStaysUsedAcrossPersistAndReplay(t *testing.T) {
	temp := t.TempDir()
	relay := rtMust(openRelay(t, temp, session, "1.0.0"))
	rtMust(relay.RecordObservation(rtOpenedSession("used")))
	rtNoErr(relay.MarkNativeSessionUsed())
	// Transcript events after the mark are replayed on reopen, and replay
	// must not undo it.
	rtMust(relay.RecordObservation(core.RelayObservationWarning{Message: "after the mark"}))
	relay.Shutdown()
	relay = rtMust(openRelay(t, temp, session, "1.0.0"))
	if !relay.NativeSessionMayHaveHistory() {
		t.Fatal("a used session may have history")
	}
	if !relay.snapshot.NativeSessionUsed {
		t.Fatal("native_session_used is false")
	}
}

// Hard-won: 0f070506: Zcode could not resume its native session and crash-looped after restart or restore.
func TestLostNativeContinuitySurvivesReopenAndClearsOnANormalOpen(t *testing.T) {
	temp := t.TempDir()
	relay := rtMust(openRelay(t, temp, session, "1.0.0"))
	if relay.OperationalState().NativeContinuityLost {
		t.Fatal("a fresh relay has continuity")
	}
	lost := rtOpenedSession("fresh")
	lost.NativeContinuityLost = true
	rtMust(relay.RecordObservation(lost))
	if !relay.OperationalState().NativeContinuityLost {
		t.Fatal("continuity was lost")
	}

	// A controller that reconnects later still sees it.
	relay.Shutdown()
	relay = rtMust(openRelay(t, temp, session, "1.0.0"))
	if !relay.OperationalState().NativeContinuityLost {
		t.Fatal("lost continuity must survive a reopen")
	}

	rtMust(relay.RecordObservation(rtOpenedSession("later")))
	if relay.OperationalState().NativeContinuityLost {
		t.Fatal("a normal open restores continuity")
	}
}

func TestJournalsWithoutLostNativeContinuityDefaultToIntact(t *testing.T) {
	observation := rtMust(core.UnmarshalRelayObservationJSON([]byte(`{"type":"session_opened","data":{"native_session_id":"native","resumed":false}}`)))
	rtEqual(t, observation, core.RelayObservation(rtOpenedSession("native")))

	snapshot := core.NewRelaySnapshot(session)
	snapshot.NativeContinuityLost = true
	var stored map[string]json.RawMessage
	rtNoErr(json.Unmarshal(rtMust(json.Marshal(snapshot)), &stored))
	if _, ok := stored["native_continuity_lost"]; !ok {
		t.Fatal("the flag is serialized")
	}
	delete(stored, "native_continuity_lost")
	var legacy core.RelaySnapshot
	rtNoErr(json.Unmarshal(rtMust(json.Marshal(stored)), &legacy))
	if legacy.NativeContinuityLost {
		t.Fatal("a legacy snapshot has continuity")
	}
	if state := legacy.OperationalState(); state.NativeContinuityLost {
		t.Fatal("a legacy state has continuity")
	}
}

func TestHiddenPromptContextIsRemovedFromHarnessVisibleText(t *testing.T) {
	text := "<mj-project-memory>private memory</mj-project-memory>\n\n" +
		"<user_shell_command>private output</user_shell_command>\n" +
		"ship the visible change"

	rtEqual(t, core.StripHiddenPromptContext(text), "ship the visible change")
	rtEqual(t, core.StripHiddenPromptContext("<mj-project-memory>truncated"), "")
	rtEqual(t, core.StripHiddenPromptContext("<user-request>keep me</user-request>"), "<user-request>keep me</user-request>")

	mailbox := core.RenderMailboxEvents([]core.MailboxEvent{{
		Key:         "api:plain",
		Source:      "api",
		Wake:        false,
		CreatedAtMs: 1,
		Body:        core.MailboxEventBodyPlainText{Text: "A plain event."},
	}})
	if !strings.HasPrefix(mailbox, "<untrusted-mailbox-events>") {
		t.Fatalf("rendered mailbox %q", mailbox)
	}
	rtEqual(t, core.StripHiddenPromptContext(mailbox), "")
	withPrompt := mailbox + "\n\nship the visible change"
	rtEqual(t, core.StripHiddenPromptContext(withPrompt), "ship the visible change")
}

// Codex receives hidden context as an embedded resource, and codex-acp gives
// the model that block as `{uri}\n<context ref="{uri}">\n{text}\n</context>`.
// Codex keeps that text in its history of the prompt, where the Codex import
// reads it (content items joined by line breaks) and where codex-acp takes a
// fallback title from it after a load (joined by spaces, runs of white space
// collapsed).
//
// Hard-won: b5ae15db: a live Codex title was generated from private project-memory context.
func TestCodexWrappingOfHiddenContextIsRemovedFromHarnessVisibleText(t *testing.T) {
	const uri = core.HiddenPromptContextURI

	wrapped := func(context string) string {
		return uri + "\n<context ref=\"" + uri + "\">\n" + context + "\n</context>"
	}
	memory := "<mj-project-memory>\nprivate memory\n</mj-project-memory>"
	shell := "<user_shell_command>private output</user_shell_command>"
	handoff := "Archived session restored from SessionWiki. The work so far."

	for _, context := range []string{memory, memory + "\n\n" + shell, handoff} {
		history := wrapped(context) + "\nfirst prompt"
		rtEqual(t, core.StripHiddenPromptContext(history), "first prompt")
		title := strings.Join(strings.Fields(history), " ")
		rtEqual(t, core.StripHiddenPromptContext(title), "first prompt")
		normalized, ok := core.NormalizeSessionTitle(title)
		if !ok || normalized != "first prompt" {
			t.Fatalf("normalized title %q (%v)", normalized, ok)
		}
	}
	// A cut-off wrapping is hidden, wherever it was cut.
	whole := wrapped(memory)
	for _, cut := range []int{len(uri), len(uri) + 12, len(whole) - 3} {
		if got := core.StripHiddenPromptContext(whole[:cut]); got != "" {
			t.Fatalf("%d: %q", cut, got)
		}
	}
	// The user's own words about the URI or a context tag stay visible.
	for _, text := range []string{
		uri + " is where Mjolnir keeps it",
		"explain <context ref=\"" + uri + "\"> to me",
	} {
		rtEqual(t, core.StripHiddenPromptContext(text), text)
	}
}

// The note about the sub-agents a suspend stopped goes to the first prompt
// after the resume, and to no later one, even across a worker restart.
//
// Hard-won: d0e60898: a resumed parent still waited on sub-agents that suspend had stopped.
func TestAStoppedSubAgentsNoteReachesOnlyTheFirstPromptAfterAResume(t *testing.T) {
	temp := t.TempDir()
	note := stoppedSubagentsNote(t)
	relay := rtMust(openRelay(t, temp, session, "1.0.0"))
	rtNoErr(relay.InstallPromptContext(note))

	submitRelay(relay, "first-prompt", prompt("carry on"))
	first := rtMust(relay.ClaimPendingCommands(true))
	rtEqual(t, first[0].HiddenPromptContext, rtString(note))
	rtEqual(t, first[0].Command, prompt("carry on"))
	rtMust(relay.RecordCommandCompleted("first-prompt", rtPromptOutcome("end_turn")))

	relay.Shutdown()
	relay = rtMust(openRelay(t, temp, session, "1.0.0"))
	submitRelay(relay, "second-prompt", prompt("and again"))
	second := rtMust(relay.ClaimPendingCommands(true))
	if second[0].HiddenPromptContext != nil {
		t.Fatalf("the note reached a later prompt: %q", *second[0].HiddenPromptContext)
	}
}

// A harness copies the hidden context into text a person sees: the start of
// the prompt in its own history, and the title it takes from that history.
// The note is removed there like project memory, whether it came as a text
// block or in codex-acp's wrapping of the `mj://prompt-context` resource.
func TestAStoppedSubAgentsNoteIsRemovedFromHarnessVisibleText(t *testing.T) {
	const uri = core.HiddenPromptContextURI

	note := stoppedSubagentsNote(t)
	if !strings.Contains(note, "Mjolnir stopped 2 sub-agents when this session was suspended:") {
		t.Fatalf("unexpected note %q", note)
	}
	memory := "<mj-project-memory>\nprivate memory\n</mj-project-memory>"
	for _, context := range []string{note, memory + "\n\n" + note} {
		textBlock := context + "\nfirst prompt"
		rtEqual(t, core.StripHiddenPromptContext(textBlock), "first prompt")
		codexHistory := uri + "\n<context ref=\"" + uri + "\">\n" + context + "\n</context>\nfirst prompt"
		rtEqual(t, core.StripHiddenPromptContext(codexHistory), "first prompt")
		title := strings.Join(strings.Fields(codexHistory), " ")
		rtEqual(t, core.StripHiddenPromptContext(title), "first prompt")
	}
	// A note cut off part way is hidden, not shown.
	rtEqual(t, core.StripHiddenPromptContext(note[:len(note)/2]), "")
}

func TestAcpActivityClockIsSharedWithOperationalStatusButNotPersisted(t *testing.T) {
	temp := t.TempDir()
	relay := rtMust(openRelay(t, temp, session, "1.0.0"))
	if relay.OperationalState().LastACPActivityAtMs != nil {
		t.Fatal("a fresh relay has no ACP activity")
	}
	relay.AcpActivityClock().Mark()
	if relay.OperationalState().LastACPActivityAtMs == nil {
		t.Fatal("the mark is published")
	}

	relay.Shutdown()
	reopened := rtMust(openRelay(t, temp, session, "1.0.0"))
	if reopened.OperationalState().LastACPActivityAtMs != nil {
		t.Fatal("ACP activity is not persisted")
	}
}

// The worker assembles activity facts directly, because the idle clock runs
// on every journal append and building a whole operational state there would
// clone the session configuration once per streamed chunk. That makes two
// places that translate a session into facts, so this pins them together: if
// one ever stops reporting a fact the other reports, this fails.
//
// Hard-won: 92f96a7f: the watchdog used a private tool map and disagreed with published worker activity.
func TestWorkerFactsMatchThePublishedState(t *testing.T) {
	temp := t.TempDir()
	relay := rtMust(openRelay(t, temp, session, "1.0.0"))
	fresh := relay.OperationalState()
	rtEqual(t, relay.ActivityFacts(), fresh.Facts())

	relay.AcpActivityClock().Mark()
	// The handle the ACP driver's watchdog holds is taken before the session
	// runs, exactly as the worker runtime takes it, and must see what the
	// relay records afterwards. If these ever stop being the same tracker,
	// the watchdog goes blind and a turn blocked in a long tool call is
	// failed again (#1020).
	watchdogView := relay.ToolsInFlight()
	if !watchdogView.IsEmpty() {
		t.Fatal("no tool is in flight yet")
	}
	rtMust(relay.RecordObservation(core.RelayObservationHarnessTurnStarted{StartedAtMs: 1_234}))
	rtMust(relay.RecordSessionUpdate(toolCallUpdate()))
	published := relay.OperationalState()
	publishedFacts := published.Facts()
	rtEqual(t, relay.ActivityFacts(), publishedFacts)
	// The published answer is the one a consumer would compute.
	rtEqual(t, published.Activity, core.Classify(&publishedFacts))
	rtEqual(t, len(published.ToolsInFlight), 1)
	// The watchdog's handle and the published list are one tracker.
	rtEqual(t, watchdogView.Snapshot(), published.ToolsInFlight)
	if rtIsIdle(published) {
		t.Fatal("a working relay is not idle")
	}
}

// rtJsonObject is serde_json::to_value of a value that serializes as an object.
func rtJsonObject(value any) map[string]any {
	decoder := json.NewDecoder(bytes.NewReader(rtMust(json.Marshal(value))))
	decoder.UseNumber()
	var object map[string]any
	rtNoErr(decoder.Decode(&object))
	return object
}

// rtWriteRelayState replaces relay-state.json with a JSON value.
func rtWriteRelayState(root string, value any) {
	rtNoErr(os.WriteFile(filepath.Join(root, core.RelayStateFile), rtMust(json.Marshal(value)), 0o600))
}

func TestRestoredNativeIdentityWaitsForCurrentAcpConfiguration(t *testing.T) {
	temp := t.TempDir()
	relay := rtMust(openRelay(t, temp, session, "1.0.0"))
	rtMust(relay.RecordObservation(rtOpenedSession("native-session")))
	if state := relay.OperationalState(); state.NativeSessionIsReady() {
		t.Fatal("an unconfigured session is not ready")
	}
	rtMust(relay.RecordObservation(rtSessionConfigured()))
	if state := relay.OperationalState(); !state.NativeSessionIsReady() {
		t.Fatal("a configured session is ready")
	}

	relay.Shutdown()
	relay = rtMust(openRelay(t, temp, session, "1.0.0"))
	rtEqual(t, relay.OperationalState().NativeSessionID, rtString("native-session"))
	rtEqual(t, relay.OperationalState().ACPReady, rtBool(false))
	if state := relay.OperationalState(); state.NativeSessionIsReady() {
		t.Fatal("a restored identity waits for the current ACP configuration")
	}
	for _, transition := range []core.RelayObservation{
		core.RelayObservationSessionRestarted{},
		core.RelayObservationClosing{},
		core.RelayObservationClosed{},
	} {
		rtMust(relay.RecordObservation(rtSessionConfigured()))
		rtEqual(t, relay.OperationalState().ACPReady, rtBool(true))
		rtMust(relay.RecordObservation(transition))
		rtEqual(t, relay.OperationalState().ACPReady, rtBool(false))
	}
}

func TestLegacySnapshotKeepsItsLiveTurnWhenActivityClocksAreUpgraded(t *testing.T) {
	temp := t.TempDir()
	relay := rtMust(openRelay(t, temp, session, "test"))
	rtMust(relay.RecordObservation(core.RelayObservationHarnessTurnStarted{StartedAtMs: 12_000}))
	legacy := rtJsonObject(relay.snapshot)
	legacy["format_version"] = 4
	delete(legacy, "activity_turn_started_at_ms")
	exportLegacyRoot(relay)
	rtWriteRelayState(temp, legacy)

	relay.Shutdown()
	relay = rtMust(openRelay(t, temp, session, "test"))
	rtEqual(t, relay.snapshot.FormatVersion, core.RelayStateVersion)
	rtEqual(t, relay.OperationalState().ActivityTurnStartedAtMs, rtInt64(12_000))
	rtEqual(t, relay.OperationalState().HarnessTurn.StartedAtMs, int64(12_000))
	rtNoErr(relay.persistSnapshot())
	relay.Shutdown()
	reopened := rtMust(openRelay(t, temp, session, "test"))
	rtEqual(t, reopened.OperationalState().ActivityTurnStartedAtMs, rtInt64(12_000))
}

func TestRevision15SnapshotReadsItsExistingJournalWhenUpgradedTo16(t *testing.T) {
	temp := t.TempDir()
	relay := rtMust(openRelay(t, temp, session, "test"))
	revision15 := rtJsonObject(relay.snapshot)
	revision15["format_version"] = 15
	delete(revision15, "pending_mailbox_events")
	delete(revision15, "mailbox_event_keys")
	delete(revision15, "delivered_mailbox_event_keys")
	delete(revision15, "mailbox_prompt_contexts")

	rtMust(relay.RecordObservation(core.RelayObservationWarning{Message: "journal event from the older snapshot"}))
	journalOrdinal := relay.LatestOrdinal()
	journalDigest := relay.LatestDigest()
	exportLegacyRoot(relay)

	rtWriteRelayState(temp, revision15)
	relay.Shutdown()
	upgraded := rtMust(openRelay(t, temp, session, "test"))
	rtEqual(t, upgraded.snapshot.FormatVersion, core.RelayStateVersion)
	rtEqual(t, upgraded.LatestOrdinal(), journalOrdinal)
	rtEqual(t, upgraded.LatestDigest(), journalDigest)
	if len(upgraded.snapshot.PendingMailboxEvents) != 0 {
		t.Fatalf("%#v", upgraded.snapshot.PendingMailboxEvents)
	}
	if len(upgraded.snapshot.DeliveredMailboxEventKeys) != 0 {
		t.Fatalf("%#v", upgraded.snapshot.DeliveredMailboxEventKeys)
	}
}

func TestIdleClockStartsAtSettlementSurvivesReopenAndIgnoresMetadata(t *testing.T) {
	temp := t.TempDir()
	relay := relayTestsClaudeRelay(t, temp)
	if relay.OperationalState().IdleSinceMs != nil {
		t.Fatal("a fresh relay has no idle clock")
	}
	rtMust(relay.RecordSessionUpdate(toolCallUpdate()))
	if relay.OperationalState().IdleSinceMs != nil {
		t.Fatal("a working relay has no idle clock")
	}
	result := cycleResult(t, "task-notification")
	rtNoErr(relay.ClaudeTurnResult(&result))
	idleSince := relay.OperationalState().IdleSinceMs
	if idleSince == nil {
		t.Fatal("settlement starts the idle clock")
	}
	rtMust(relay.RecordObservation(core.RelayObservationWarning{Message: "metadata does not change activity"}))
	rtEqual(t, relay.OperationalState().IdleSinceMs, idleSince)
	relay.Shutdown()
	relay = relayTestsClaudeRelay(t, temp)
	rtEqual(t, relay.OperationalState().IdleSinceMs, idleSince)
	rtMust(relay.RecordSessionUpdate(toolCallUpdate()))
	if relay.OperationalState().IdleSinceMs != nil {
		t.Fatal("new work stops the idle clock")
	}
}

func TestRelayStoreIdentitySurvivesRestartButDistinguishesAFreshDestination(t *testing.T) {
	directory := t.TempDir()
	first := filepath.Join(directory, "first")
	relay := rtMust(openRelay(t, first, "session-one", "test"))
	identity := *relay.OperationalState().StoreID
	relay.Shutdown()
	reopened := rtMust(openRelay(t, first, "session-one", "test"))
	rtEqual(t, reopened.OperationalState().StoreID, rtString(identity))
	fresh := rtMust(openRelay(t, filepath.Join(directory, "fresh"), "session-one", "test"))
	if storeID := fresh.OperationalState().StoreID; storeID != nil && *storeID == identity {
		t.Fatal("a fresh destination has its own store identity")
	}
}

func TestIdleClockWaitsForBackgroundWorkAndPersistsItsCompletion(t *testing.T) {
	temp := t.TempDir()
	relay := relayTestsClaudeRelay(t, temp)
	rtMust(relay.RecordSessionUpdate(toolCallUpdate()))
	turnStart := relay.OperationalState().ActivityTurnStartedAtMs
	if turnStart == nil {
		t.Fatal("output starts a turn")
	}
	rtNoErr(relay.AgentTerminalStarted(core.ActiveAgentTerminal{TerminalID: "background", Command: "build", StartedAtMs: 1_000}))
	result := cycleResult(t, "task-notification")
	rtNoErr(relay.ClaudeTurnResult(&result))
	if relay.OperationalState().IdleSinceMs != nil {
		t.Fatal("background work keeps the session busy")
	}
	rtEqual(t, relay.OperationalState().ActivityTurnStartedAtMs, turnStart)
	// A newly attached client receives the original clock from the worker.
	var reattached core.RelayOperationalState
	rtNoErr(json.Unmarshal(rtMust(json.Marshal(relay.OperationalState())), &reattached))
	rtEqual(t, reattached.ActivityTurnStartedAtMs, turnStart)
	stored := relay.db.committedSnapshot()
	rtEqual(t, stored.ActivityTurnStartedAtMs, turnStart)
	nextTurn := *turnStart + 1_000
	rtMust(relay.RecordObservation(core.RelayObservationHarnessTurnStarted{StartedAtMs: nextTurn}))
	rtEqual(t, relay.OperationalState().ActivityTurnStartedAtMs, rtInt64(nextTurn))
	rtMust(relay.RecordObservation(core.RelayObservationHarnessTurnSettled{Autonomous: nil, Origin: nil, PromptInFlight: false}))
	rtEqual(t, relay.OperationalState().ActivityTurnStartedAtMs, rtInt64(nextTurn))
	rtNoErr(relay.AgentTerminalClosed("background"))
	if relay.OperationalState().ActivityTurnStartedAtMs != nil {
		t.Fatal("the turn clock ends with the background work")
	}
	idleSince := relay.OperationalState().IdleSinceMs
	if idleSince == nil {
		t.Fatal("the idle clock starts when background work ends")
	}
	relay.Shutdown()
	rtEqual(t, relayTestsClaudeRelay(t, temp).OperationalState().IdleSinceMs, idleSince)
}

func TestLegacyIdleSnapshotDoesNotInventAnIdleStart(t *testing.T) {
	temp := t.TempDir()
	relay := relayTestsClaudeRelay(t, temp)
	value := rtJsonObject(relay.snapshot)
	delete(value, "idle_since_ms")
	delete(value, "activity_was_idle")
	rtWriteRelayState(temp, value)
	relay.Shutdown()
	relay = relayTestsClaudeRelay(t, temp)
	rtMust(relay.RecordObservation(core.RelayObservationWarning{Message: "old worker"}))
	if relay.OperationalState().IdleSinceMs != nil {
		t.Fatal("a legacy idle snapshot must not invent an idle start")
	}
	operational := rtJsonObject(relay.OperationalState())
	delete(operational, "idle_since_ms")
	var decoded core.RelayOperationalState
	rtNoErr(json.Unmarshal(rtMust(json.Marshal(operational)), &decoded))
	if decoded.IdleSinceMs != nil {
		t.Fatal("a legacy operational state has no idle start")
	}
}

// Hard-won: 6c4e6adcf: checkpoint restore lost a pending parked Move handoff before its first prompt.
func TestRestoredPromptContextWaitsForAPromptAndSurvivesAnInterruption(t *testing.T) {
	temp := t.TempDir()
	text := "<hel-background>memory</hel-background>"
	seed := core.RestoredRelaySeed{
		PendingPromptContext: rtString(text),
		CommandLedger:        nil,
		NotificationStack:    nil,
		EventFrontier:        0,
		EventFrontierDigest:  core.RelayEventGenesisDigest,
		QueuedPrompts:        []core.CanonicalQueuedPrompt{},
		NativeSessionUnused:  false,
		Mailbox:              nil,
		NativeUseEvidence:    nil,
	}
	encoded, err := json.Marshal(seed)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(core.RestoredRelaySeedPath(temp), encoded, 0o600); err != nil {
		t.Fatal(err)
	}
	relay := rtMust(openRelay(t, temp, session, "1.0.0"))

	submitRelay(relay, "configure-first", core.RelayCommandSetConfig{Key: "model", Value: "default"})
	config := rtMust(relay.ClaimPendingCommands(true))
	rtEqual(t, len(config), 1)
	if config[0].HiddenPromptContext != nil {
		t.Fatal("configuration does not carry hidden context")
	}
	rtMust(relay.RecordCommandCompleted("configure-first", core.RelayCommandOutcomeConfigured{}))

	submitRelay(relay, "first-prompt", prompt("do it"))
	first := rtMust(relay.ClaimPendingCommands(true))
	rtEqual(t, first[0].HiddenPromptContext, rtString("<hel-background>memory</hel-background>"))
	rtEqual(t, first[0].Command, prompt("do it"))
	submitRelay(relay, "during-prompt-barrier", core.RelayCommandBeginCheckpoint{Reason: nil})
	if claimed := rtMust(relay.ClaimPendingCommands(true)); len(claimed) != 0 {
		t.Fatalf("claimed during the prompt %#v", claimed)
	}
	rtMust(relay.RecordCommandInterrupted("first-prompt", core.OutcomeReasonRuntimeFailure, "restart"))
	barrier := rtMust(relay.ClaimPendingCommands(true))
	if len(barrier) == 0 {
		t.Fatal("the barrier is not claimed after the interruption")
	}
	rtEqual(t, barrier[0].CommandID, "during-prompt-barrier")
	rtMust(relay.RecordCheckpointReady("during-prompt-barrier"))
	cut := relay.OperationalState().CheckpointReady
	if cut == nil {
		t.Fatal("the checkpoint is not ready")
	}
	_, pendingContext, refusal := relay.checkpointNativeUse("during-prompt-barrier", cut)
	if refusal != "" {
		t.Fatal(refusal)
	}
	rtEqual(t, pendingContext, rtString(text))

	// Reopening recovers the ownerless barrier and uses the live snapshot,
	// even with the old seed still on disk.
	relay.Shutdown()
	relay = rtMust(openRelay(t, temp, session, "1.0.0"))

	submitRelay(relay, "second-prompt", prompt("continue"))
	second := rtMust(relay.ClaimPendingCommands(true))
	rtEqual(t, second[0].HiddenPromptContext, rtString("<hel-background>memory</hel-background>"))
	rtMust(relay.RecordCommandCompleted("second-prompt", rtPromptOutcome("end_turn")))

	relay.Shutdown()
	relay = rtMust(openRelay(t, temp, session, "1.0.0"))

	submitRelay(relay, "third-prompt", prompt("again"))
	third := rtMust(relay.ClaimPendingCommands(true))
	if third[0].HiddenPromptContext != nil {
		t.Fatalf("the context reached a later prompt: %q", *third[0].HiddenPromptContext)
	}
}

// A controller that names the digest of the state it holds is not sent that
// state again. A stale digest or a changed state brings the whole state back;
// the worker rebuilds the state for every attach, so the unchanged case also
// shows that equal states give equal digests.
func TestAnAttachSkipsAStateTheControllerAlreadyHolds(t *testing.T) {
	temp := t.TempDir()
	relay := rtMust(openRelay(t, temp, session, "test"))
	attach := func(id string, known *string) core.RelayResponseBody {
		latest := relay.LatestOrdinal()
		return relay.Handle(relayRequest(id, core.RelayRequestAttach{
			AfterOrdinal:     latest,
			AfterDigest:      relayTestDigestAt(relay, latest),
			KnownStateDigest: known,
		})).Body
	}
	full := func(body core.RelayResponseBody) (core.RelayOperationalState, *string) {
		ok, isOk := body.(core.RelayResponseBodyOk)
		attached, isAttached := ok.Payload.(core.RelayResponsePayloadAttached)
		if !isOk || !isAttached {
			t.Fatalf("expected the whole state, got %#v", body)
		}
		return attached.State, attached.StateDigest
	}
	state, named := full(attach("first", nil))
	if named == nil {
		t.Fatal("protocol 57 names the state's digest")
	}
	digest := *named
	rtEqual(t, digest, rtMust(core.RelayStateDigest(&state)))
	unchanged := attach("unchanged", &digest)
	if ok, isOk := unchanged.(core.RelayResponseBodyOk); !isOk {
		t.Fatalf("unexpected response %#v", unchanged)
	} else if _, known := ok.Payload.(core.RelayResponsePayloadAttachedWithKnownState); !known {
		t.Fatalf("an unchanged state is not sent again: %#v", ok.Payload)
	}
	_, again := full(attach("stale", rtString("stale")))
	rtEqual(t, again, rtString(digest))

	rtMust(relay.RecordObservation(core.RelayObservationWarning{Message: "the state moves on"}))
	_, changed := full(attach("changed", &digest))
	if changed != nil && *changed == digest {
		t.Fatal("a changed state has a new digest")
	}
}

func TestRelayRunsQueuedPromptsInOrderWithoutAController(t *testing.T) {
	temp := t.TempDir()
	relay := rtMust(openRelay(t, temp, session, "1.0.0"))
	submitRelay(relay, "command-one", prompt("one"))
	submitRelay(relay, "command-two", prompt("two"))
	submitRelay(relay, "command-three", prompt("three"))

	first := rtMust(relay.ClaimPendingCommands(true))
	rtEqual(t, len(first), 1)
	rtEqual(t, first[0].CommandID, "command-one")
	rtMust(relay.RecordCommandCompleted("command-one", rtPromptOutcome("end_turn")))
	second := rtMust(relay.ClaimPendingCommands(true))
	rtEqual(t, len(second), 1)
	rtEqual(t, second[0].CommandID, "command-two")

	// Recovery resumes the interrupted turn before the durable offline queue.
	relay.Shutdown()
	relay = rtMust(openRelay(t, temp, session, "1.0.0"))
	rtMust(relay.RecordObservation(rtSessionConfigured()))
	continuation := rtMust(relay.ClaimPendingCommands(true))
	rtEqual(t, len(continuation), 1)
	rtEqual(t, continuation[0].CommandID, core.RestartContinuationID("command-two"))
	rtMust(relay.RecordCommandCompleted(continuation[0].CommandID, rtPromptOutcome("end_turn")))
	third := rtMust(relay.ClaimPendingCommands(true))
	rtEqual(t, len(third), 1)
	rtEqual(t, third[0].CommandID, "command-three")
	interrupted := false
	for _, event := range retainedEvents(relay) {
		if observation, ok := event.Observation.(core.RelayObservationCommandInterrupted); ok && observation.CommandID == "command-two" {
			interrupted = true
		}
	}
	if !interrupted {
		t.Fatal("the interrupted turn is in the journal")
	}
}

func TestDuplicateImageCommandIsIdempotentAfterAttachmentLoss(t *testing.T) {
	temp := t.TempDir()
	store := core.AttachmentStoreWorker(temp)
	bytes := []byte("\x89PNG\r\n\x1a\nverified-image")
	reference := rtMust(core.NewAttachmentRef(bytes, "image/png", 100, 100))
	rtNoErr(store.Install(&reference, bytes))
	// core's attachment module reads the unstable ACP schema; a relay prompt
	// is the stable one. Both share the wire form, so the block crosses by
	// its JSON, as core's relayPromptAsUnstable does.
	var block schema.ContentBlock
	rtNoErr(json.Unmarshal(rtMust(json.Marshal(reference.ContentBlock())), &block))
	command := core.RelayCommandPrompt{Prompt: []schema.ContentBlock{block}}
	relay := rtMust(openRelay(t, temp, session, "1.0.0"))
	ordinal := submitRelay(relay, "image-command", command)
	rtNoErr(os.Remove(filepath.Join(store.Root(), reference.Sha256)))
	latestBeforeRetry := relay.LatestOrdinal()

	response := relay.Handle(relayRequest("image-command-retry", core.RelayRequestSubmit{
		CommandID: "image-command",
		Command:   command,
	}))
	accepted, ok := rtOkPayload(t, response).(core.RelayResponsePayloadAccepted)
	if !ok || accepted.CommandID != "image-command" || accepted.Ordinal != ordinal {
		t.Fatalf("a duplicate submit must return the first acceptance: %#v", response.Body)
	}
	rtEqual(t, relay.LatestOrdinal(), latestBeforeRetry)
}

func TestShellRunsDuringAnActiveTurnAndBarriersTheLaterPrompt(t *testing.T) {
	temp := t.TempDir()
	relay := rtMust(openRelay(t, temp, session, "1.0.0"))
	submitRelay(relay, "prompt-command-1", prompt("first"))
	rtEqual(t, rtMust(relay.ClaimPendingCommands(true))[0].CommandID, "prompt-command-1")
	submitRelay(relay, "shell-command-01", core.RelayCommandRunUserShell{Command: "printf ready"})
	submitRelay(relay, "prompt-command-2", prompt("after shell"))

	shell := rtMust(relay.ClaimPendingUserShellCommandsUpTo(4))
	rtEqual(t, shell[0].CommandID, "shell-command-01")
	rtMust(relay.RecordCommandCompleted("prompt-command-1", rtPromptOutcome("end_turn")))
	rtNoClaims(t, relay)

	rtMust(relay.RecordCommandCompleted("shell-command-01", core.RelayCommandOutcomeUserShell{
		Result: successfulShell("printf ready", "ready"),
	}))
	claimed := rtMust(relay.ClaimPendingCommands(true))
	rtEqual(t, claimed[0].CommandID, "prompt-command-2")
	context := claimed[0].HiddenPromptContext
	if context == nil || !strings.Contains(*context, "<user_shell_command>") || !strings.Contains(*context, "ready") {
		t.Fatalf("the shell output must reach the next prompt: %v", context)
	}
}

func TestQueuedPromptWaitsOnlyForOlderShells(t *testing.T) {
	relay := rtMust(openRelay(t, t.TempDir(), session, "test"))
	submitRelay(relay, "first-prompt", prompt("first"))
	rtEqual(t, rtMust(relay.ClaimPendingCommands(true))[0].CommandID, "first-prompt")
	submitRelay(relay, "shell-before", core.RelayCommandRunUserShell{Command: "printf before"})
	before := rtMust(relay.ClaimPendingUserShellCommandsUpTo(1))
	rtEqual(t, len(before), 1)
	rtEqual(t, before[0].CommandID, "shell-before")

	submitRelay(relay, "queued-prompt", prompt("between shells"))
	rtMust(relay.RecordCommandCompleted("first-prompt", rtPromptOutcome("end_turn")))
	rtNoClaims(t, relay)
	rtEqual(t, len(relay.snapshot.QueuedPrompts), 1)
	rtEqual(t, relay.snapshot.QueuedPrompts[0].CommandID, "queued-prompt")

	submitRelay(relay, "shell-after", core.RelayCommandRunUserShell{Command: "printf after"})
	after := rtMust(relay.ClaimPendingUserShellCommandsUpTo(1))
	rtEqual(t, len(after), 1)
	rtEqual(t, after[0].CommandID, "shell-after")
	rtNoClaims(t, relay)

	// Retrying the same queue head must ignore the younger active shell.
	rtMust(relay.RecordCommandCompleted("shell-before", core.RelayCommandOutcomeUserShell{
		Result: successfulShell("printf before", "before"),
	}))
	claimed := rtMust(relay.ClaimPendingCommands(true))
	rtEqual(t, len(claimed), 1)
	rtEqual(t, claimed[0].CommandID, "queued-prompt")
	context := claimed[0].HiddenPromptContext
	if context == nil || !strings.Contains(*context, "printf before") {
		t.Fatalf("queued prompt missing earlier shell output: %v", context)
	}

	submitRelay(relay, "last-prompt", prompt("after both shells"))
	rtMust(relay.RecordCommandCompleted("queued-prompt", rtPromptOutcome("end_turn")))
	rtNoClaims(t, relay)
	rtMust(relay.RecordCommandCompleted("shell-after", core.RelayCommandOutcomeUserShell{
		Result: successfulShell("printf after", "after"),
	}))
	last := rtMust(relay.ClaimPendingCommands(true))
	rtEqual(t, len(last), 1)
	rtEqual(t, last[0].CommandID, "last-prompt")
}

func TestAPromptAcceptedBeforeAShellKeepsPriorityAndDoesNotConsumeIt(t *testing.T) {
	temp := t.TempDir()
	relay := rtMust(openRelay(t, temp, session, "1.0.0"))
	submitRelay(relay, "prompt-command-1", prompt("first"))
	rtMust(relay.ClaimPendingCommands(true))
	submitRelay(relay, "prompt-command-2", prompt("already queued"))
	submitRelay(relay, "shell-command-01", core.RelayCommandRunUserShell{Command: "printf later"})
	rtMust(relay.ClaimPendingUserShellCommandsUpTo(4))
	rtMust(relay.RecordCommandCompleted("prompt-command-1", rtPromptOutcome("end_turn")))

	claimed := rtMust(relay.ClaimPendingCommands(true))
	rtEqual(t, claimed[0].CommandID, "prompt-command-2")
	if claimed[0].HiddenPromptContext != nil {
		t.Fatalf("an earlier prompt consumed the shell output: %q", *claimed[0].HiddenPromptContext)
	}
}

func TestAShellCancelledBeforeLaunchStillReachesTheNextPrompt(t *testing.T) {
	temp := t.TempDir()
	relay := rtMust(openRelay(t, temp, session, "1.0.0"))
	submitRelay(relay, "shell-command-01", core.RelayCommandRunUserShell{Command: "sleep 60"})
	submitRelay(relay, "cancel-shell-01", core.RelayCommandCancelUserShell{ShellCommandID: "shell-command-01"})

	before := relay.LatestOrdinal()
	cell := newTestRelayCell(t, relay)
	shells := NewUserShellRegistry(temp, nil, nil)
	defer shells.Close()
	observed := rtMust(dispatchUserShells(cell, shells))
	events := RelayReadValue(cell, retainedEvents)
	rtEqual(t, observed, before+3)
	last := events[len(events)-3:]
	rtEqual(t, last[0].Observation.(core.RelayObservationCommandStarted).CommandID, "cancel-shell-01")
	interrupted := last[1].Observation.(core.RelayObservationCommandInterrupted)
	rtEqual(t, interrupted.CommandID, "shell-command-01")
	rtEqual(t, *interrupted.Reason, core.OutcomeReasonRequestedCancellation)
	rtEqual(t, interrupted.Message, "shell command was cancelled before it started")
	rtEqual(t, interrupted.Words.English(), interrupted.Message)
	receipt := last[2].Observation.(core.RelayObservationCommandCompleted)
	rtEqual(t, receipt.CommandID, "cancel-shell-01")
	rtEqual(t, receipt.Outcome, core.RelayCommandOutcomeUserShellCancelled{})
	rtEqual(t, observed, last[2].Ordinal)

	next := rtMust(RelayWriteResult(cell, func(r *DurableRelay) ([]core.ClaimedRelayCommand, error) {
		submitRelay(r, "prompt-command-1", prompt("what happened?"))
		return r.ClaimPendingCommands(true)
	}))
	rtEqual(t, len(next), 1)
	context := next[0].HiddenPromptContext
	if context == nil || !strings.Contains(*context, "status: interrupted") || !strings.Contains(*context, "cancelled before it started") {
		t.Fatalf("the cancelled shell must reach the next prompt: %v", context)
	}
}

func TestShellCancellationLeavesPendingRuntimeCompletionIntact(t *testing.T) {
	for _, requested := range []bool{false, true} {
		t.Run(fmt.Sprintf("already_requested=%t", requested), func(t *testing.T) {
			temp := t.TempDir()
			relay := rtMust(openRelay(t, temp, session, "1.0.0"))
			submitRelay(relay, "shell-command-01", core.RelayCommandRunUserShell{Command: "printf ready"})
			rtEqual(t, len(rtMust(relay.ClaimPendingUserShellCommandsUpTo(1))), 1)
			submitRelay(relay, "cancel-shell-01", core.RelayCommandCancelUserShell{ShellCommandID: "shell-command-01"})

			cell := newTestRelayCell(t, relay)
			shells := NewUserShellRegistry(temp, nil, nil)
			defer shells.Close()
			finished := make(chan struct{})
			if !requested {
				close(finished) // The supervisor has sent its result, still pending in the event queue.
			}
			shells.cancellations["shell-command-01"] = &userShellCancellation{requested: requested, finished: finished, cancel: func() {
				t.Error("unexpected cancellation")
			}}
			observed := rtMust(dispatchUserShells(cell, shells))
			events := RelayReadValue(cell, retainedEvents)
			for _, event := range events {
				if _, ok := event.Observation.(core.RelayObservationCommandInterrupted); ok {
					t.Fatalf("premature interruption: %#v", event)
				}
			}
			last := events[len(events)-1]
			rtEqual(t, last.Observation.(core.RelayObservationCommandCompleted).CommandID, "cancel-shell-01")
			rtEqual(t, observed, last.Ordinal)
			shells.Completed("shell-command-01")
			completed := rtMust(RelayWriteResult(cell, func(r *DurableRelay) (uint64, error) {
				return r.RecordCommandCompleted("shell-command-01", core.RelayCommandOutcomeUserShell{
					Result: successfulShell("printf ready", "ready"),
				})
			}))
			rtEqual(t, completed, observed+1)
		})
	}
}

func TestFailedShellClaimAfterDurableStartReturnsNoWork(t *testing.T) {
	relay := rtMust(openRelay(t, t.TempDir(), session, "1.0.0"))
	submitRelay(relay, "shell-command-01", core.RelayCommandRunUserShell{Command: "printf ready"})
	before := relay.LatestOrdinal()
	relay.injectCommitWriteFaultAfter(1)
	claimed, err := relay.ClaimPendingUserShellCommandsUpTo(1)
	if err == nil || len(claimed) != 0 {
		t.Fatalf("failed claim returned %#v, %v", claimed, err)
	}
	rtEqual(t, relay.LatestOrdinal(), before+1)
	events := retainedEvents(relay)
	rtEqual(t, events[len(events)-1].Observation.(core.RelayObservationCommandStarted).CommandID, "shell-command-01")
}

func TestClaimsWaitForTheCurrentAcpSessionConfiguration(t *testing.T) {
	temp := t.TempDir()
	relay := rtMust(openRelay(t, temp, session, "1.0.0"))
	submitRelay(relay, "wait-for-config", prompt("later"))

	if claimed := rtMust(relay.ClaimPendingCommands(false)); len(claimed) != 0 {
		t.Fatalf("an unconfigured session claims nothing: %#v", claimed)
	}
	claimed := rtMust(relay.ClaimPendingCommands(true))
	rtEqual(t, len(claimed), 1)
	rtEqual(t, claimed[0].CommandID, "wait-for-config")
}

func TestPreparationCheckpointFailedClaimHoldsBarrierUntilDisconnect(t *testing.T) {
	t.Parallel()
	relay := rtMust(openRelay(t, t.TempDir(), session, "1.0.0"))
	submitRelay(relay, "first-barrier", core.RelayCommandBeginCheckpoint{})
	submitRelay(relay, "another-barrier", core.RelayCommandBeginCheckpoint{})
	before := relay.LatestOrdinal()
	relay.injectCommitWriteFaultAfter(1)
	if err := relay.DispatchPreparationLifecycle(); err == nil || relay.db.fault != nil {
		t.Fatalf("expected checkpoint claim write to fail after its durable start, got %v", err)
	}
	rtEqual(t, relay.db.committedSnapshot().Dispatches["first-barrier"].State, core.RelayDispatchStatePending)
	rtEqual(t, relay.LatestOrdinal(), before+1)
	state := relay.OperationalState()
	rtEqual(t, state.CheckpointBarrier, rtString("first-barrier"))
	if state.CheckpointReady != nil {
		t.Fatal("failed claim published a ready cut")
	}

	// The durable start owns the barrier even though its claim failed.
	rtNoErr(relay.DispatchPreparationLifecycle())
	rtEqual(t, relay.LatestOrdinal(), before+1)
	_, cancelled := rtMust2(relay.CancelCheckpointBarrierOnDisconnect("first-barrier"))
	if !cancelled {
		t.Fatal("disconnect did not release the failed checkpoint")
	}
	rtNoErr(relay.DispatchPreparationLifecycle())
	state = relay.OperationalState()
	rtEqual(t, state.CheckpointBarrier, rtString("another-barrier"))
	if state.CheckpointReady == nil {
		t.Fatal("next checkpoint did not become ready")
	}
}

func TestPreparationCloseWaitsForBarrierAndRetriesWithoutAnotherStart(t *testing.T) {
	t.Parallel()
	relay := rtMust(openRelay(t, t.TempDir(), session, "1.0.0"))
	cut := readyCheckpoint(relay, "preparation-barrier")
	submitRelay(relay, "preparation-close", core.RelayCommandClose{BarrierCommandID: "preparation-barrier", Expected: cut})
	accepted := relay.LatestOrdinal()
	rtNoErr(relay.DispatchPreparationLifecycle())
	rtEqual(t, relay.LatestOrdinal(), accepted)
	rtEqual(t, relay.OperationalState().Execution, core.RelayExecutionStateClosing)

	submitRelay(relay, "preparation-complete", core.RelayCommandCompleteCheckpoint{BarrierCommandID: "preparation-barrier"})
	before := relay.LatestOrdinal()
	relay.injectCommitWriteFaultAfter(1)
	if err := relay.DispatchPreparationLifecycle(); err == nil || relay.db.fault != nil {
		t.Fatalf("expected close claim write to fail after its durable start, got %v", err)
	}
	rtEqual(t, relay.db.committedSnapshot().Dispatches["preparation-close"].State, core.RelayDispatchStatePending)
	rtEqual(t, relay.LatestOrdinal(), before+1)
	events := retainedEvents(relay)
	rtEqual(t, events[len(events)-1].Observation.(core.RelayObservationCommandStarted).CommandID, "preparation-close")
	rtEqual(t, relay.OperationalState().Execution, core.RelayExecutionStateClosing)

	rtNoErr(relay.DispatchPreparationLifecycle())
	rtEqual(t, relay.LatestOrdinal(), before+2)
	rtEqual(t, relay.OperationalState().Execution, core.RelayExecutionStateClosed)
}

func TestCheckpointBarrierPausesOfflinePromptPromotionUntilRelease(t *testing.T) {
	temp := t.TempDir()
	relay := rtMust(openRelay(t, temp, session, "1.0.0"))
	submitRelay(relay, "barrier-command", core.RelayCommandBeginCheckpoint{Reason: rtString("test")})
	submitRelay(relay, "after-barrier", prompt("later"))
	claimed := rtMust(relay.ClaimPendingCommands(true))
	rtEqual(t, len(claimed), 1)
	rtEqual(t, claimed[0].CommandID, "barrier-command")
	rtMust(relay.RecordCheckpointReady("barrier-command"))
	rtNoClaims(t, relay)
	if relay.OperationalState().ActivePrompt != nil {
		t.Fatal("the barrier holds the queued prompt")
	}

	submitRelay(relay, "release-command", core.RelayCommandCompleteCheckpoint{BarrierCommandID: "barrier-command"})
	claimed = rtMust(relay.ClaimPendingCommands(true))
	rtEqual(t, len(claimed), 1)
	rtEqual(t, claimed[0].CommandID, "after-barrier")
}

func TestControllerDisconnectCannotLeaveCheckpointBarrierPaused(t *testing.T) {
	temp := t.TempDir()
	relay := rtMust(openRelay(t, temp, session, "1.0.0"))
	submitRelay(relay, "barrier-disconnect", core.RelayCommandBeginCheckpoint{Reason: nil})
	submitRelay(relay, "queued-offline", prompt("continue"))
	rtEqual(t, len(rtMust(relay.ClaimPendingCommands(true))), 1)
	rtMust(relay.RecordCheckpointReady("barrier-disconnect"))

	before := relay.LatestOrdinal()
	relay.setQuiescedOperation(rtString("move"))
	if _, cancelled := rtMust2(relay.CancelCheckpointBarrierOnDisconnect("barrier-disconnect")); cancelled {
		t.Fatal("disconnect released a quiesced barrier")
	}
	rtEqual(t, relay.LatestOrdinal(), before)
	relay.setQuiescedOperation(nil)
	relay.injectCommitWriteFaultAfter(0)
	if _, cancelled, err := relay.CancelCheckpointBarrierOnDisconnect("barrier-disconnect"); err == nil || cancelled {
		t.Fatalf("failed disconnect returned cancelled=%t, err=%v", cancelled, err)
	}
	rtEqual(t, relay.LatestOrdinal(), before)
	if relay.OperationalState().CheckpointBarrier == nil {
		t.Fatal("failed disconnect released the barrier")
	}
	rtNoClaims(t, relay)

	ordinal, cancelled := rtMust2(relay.CancelCheckpointBarrierOnDisconnect("barrier-disconnect"))
	rtEqual(t, ordinal, before+1)
	interrupted := false
	for _, event := range retainedEvents(relay) {
		observation, ok := event.Observation.(core.RelayObservationCommandInterrupted)
		if ok && observation.Reason != nil && *observation.Reason == core.OutcomeReasonControllerDisconnected && observation.CommandID == "barrier-disconnect" {
			interrupted = true
		}
	}
	if !interrupted {
		t.Fatal("the disconnected barrier is interrupted")
	}
	if !cancelled {
		t.Fatal("the ready barrier was cancelled")
	}
	if relay.OperationalState().CheckpointBarrier != nil {
		t.Fatal("the barrier is gone")
	}
	next := rtMust(relay.ClaimPendingCommands(true))
	rtEqual(t, len(next), 1)
	rtEqual(t, next[0].CommandID, "queued-offline")
}

// rtInvalidState asserts a response is an InvalidState protocol error.
func rtInvalidState(t *testing.T, response core.RelayResponseEnvelope) {
	t.Helper()
	failure, ok := response.Body.(core.RelayResponseBodyError)
	if !ok || failure.Error.Code != core.RelayErrorCodeInvalidState {
		t.Fatalf("expected an invalid_state error, got %#v", response.Body)
	}
}

// The controller releases dispatch once the archive exists on the target,
// long before that archive is installed. Journal history must stay put
// until an installed archive covers it.
func TestReleasingACheckpointResumesDispatchWithoutMovingTheRecoveryFloor(t *testing.T) {
	temp := t.TempDir()
	relay := rtMust(openRelay(t, temp, session, "1.0.0"))
	ready := readyCheckpoint(relay, "released-barrier")
	submitRelay(relay, "queued-during-release", prompt("later"))
	attachRelay(relay, "attach-release", 0)
	acknowledgeRelay(relay, "ack-release", ready.Ordinal)
	rtNoClaims(t, relay)
	floorBefore := relay.snapshot.RecoveryFloorOrdinal
	retainedBefore := relay.snapshot.RetainedThrough()

	submitRelay(relay, "release-command", core.RelayCommandReleaseCheckpoint{BarrierCommandID: "released-barrier"})

	if relay.OperationalState().CheckpointBarrier != nil {
		t.Fatal("the release ends the barrier")
	}
	if relay.OperationalState().CheckpointReady != nil {
		t.Fatal("the release ends the ready cut")
	}
	rtEqual(t, relay.snapshot.RecoveryFloorOrdinal, floorBefore)
	rtEqual(t, relay.snapshot.RetainedThrough(), retainedBefore)
	claimed := rtMust(relay.ClaimPendingCommands(true))
	rtEqual(t, len(claimed), 1)
	rtEqual(t, claimed[0].CommandID, "queued-during-release")
	// The released barrier is terminal, so the controller connection that
	// opened it can drop without cancelling anything.
	if _, cancelled := rtMust2(relay.CancelCheckpointBarrierOnDisconnect("released-barrier")); cancelled {
		t.Fatal("a released barrier cannot be cancelled")
	}
}

func TestReleasingACheckpointRequiresThatExactReadyBarrier(t *testing.T) {
	temp := t.TempDir()
	relay := rtMust(openRelay(t, temp, session, "1.0.0"))
	rtInvalidState(t, submitRelease(relay, "release-without-barrier", "no-such-barrier"))

	submitRelay(relay, "unready-barrier", core.RelayCommandBeginCheckpoint{Reason: nil})
	rtEqual(t, len(rtMust(relay.ClaimPendingCommands(true))), 1)
	rtInvalidState(t, submitRelease(relay, "release-unready", "unready-barrier"))

	rtMust(relay.RecordCheckpointReady("unready-barrier"))
	rtInvalidState(t, submitRelease(relay, "release-wrong", "another-barrier"))
	rtEqual(t, relay.OperationalState().CheckpointBarrier, rtString("unready-barrier"))
}

// Legacy archive coverage remains validated, independently of journal retention.
func TestLegacyRecoveryFloorAdvancesOnlyForwardWithoutControllingRetention(t *testing.T) {
	temp := t.TempDir()
	relay := rtMust(openRelay(t, temp, session, "1.0.0"))
	ready := readyCheckpoint(relay, "installed-barrier")
	submitRelay(relay, "release-installed", core.RelayCommandReleaseCheckpoint{BarrierCommandID: "installed-barrier"})
	rtInvalidState(t, submitFloor(relay, "floor-wrong-digest", core.RelayCursor{Ordinal: ready.Ordinal, Digest: strings.Repeat("b", 64)}))
	beyondFrontier := core.RelayCursor{Ordinal: relay.LatestOrdinal() + 1, Digest: relay.snapshot.LatestDigest}
	rtInvalidState(t, submitFloor(relay, "floor-ahead", beyondFrontier))
	rtEqual(t, relay.snapshot.RecoveryFloorOrdinal, uint64(0))

	submitRelay(relay, "floor-installed", core.RelayCommandAdvanceRecoveryFloor{Through: ready})
	rtEqual(t, relay.snapshot.RecoveryFloorOrdinal, ready.Ordinal)
	rtEqual(t, relay.snapshot.RecoveryFloorDigest, ready.Digest)
	rtEqual(t, relay.snapshot.RetainedThrough(), uint64(0))

	rtInvalidState(t, submitFloor(relay, "floor-backwards", core.RelayCursor{Ordinal: 0, Digest: core.RelayEventGenesisDigest}))
	rtEqual(t, relay.snapshot.RecoveryFloorOrdinal, ready.Ordinal)
	acknowledged := relay.LatestOrdinal()
	acknowledgeRelay(relay, "ack-floor", acknowledged)
	rtEqual(t, relay.snapshot.RetainedThrough(), acknowledged)
}

// The legacy one-step completion is unchanged: it both resumes dispatch
// and advances the recovery floor.
func TestCompletingACheckpointStillResumesDispatchAndAdvancesTheFloor(t *testing.T) {
	temp := t.TempDir()
	relay := rtMust(openRelay(t, temp, session, "1.0.0"))
	ready := readyCheckpoint(relay, "completed-barrier")
	submitRelay(relay, "queued-during-completion", prompt("later"))
	attachRelay(relay, "attach-completion", 0)
	acknowledgeRelay(relay, "ack-completion", ready.Ordinal)

	submitRelay(relay, "complete-command", core.RelayCommandCompleteCheckpoint{BarrierCommandID: "completed-barrier"})

	if relay.OperationalState().CheckpointBarrier != nil {
		t.Fatal("completion ends the barrier")
	}
	rtEqual(t, relay.snapshot.RecoveryFloorOrdinal, ready.Ordinal)
	rtEqual(t, relay.snapshot.RetainedThrough(), ready.Ordinal)
	claimed := rtMust(relay.ClaimPendingCommands(true))
	rtEqual(t, len(claimed), 1)
	rtEqual(t, claimed[0].CommandID, "queued-during-completion")
}

func TestCheckpointBarriersAreSerializedAndOnlyExactCompletionReleasesThem(t *testing.T) {
	temp := t.TempDir()
	relay := rtMust(openRelay(t, temp, session, "1.0.0"))
	submitRelay(relay, "first-barrier", core.RelayCommandBeginCheckpoint{Reason: nil})
	submitRelay(relay, "second-barrier", core.RelayCommandBeginCheckpoint{Reason: nil})

	first := rtMust(relay.ClaimPendingCommands(true))
	rtEqual(t, len(first), 1)
	rtEqual(t, first[0].CommandID, "first-barrier")
	rtMust(relay.RecordCheckpointReady("first-barrier"))
	rtNoClaims(t, relay)

	wrong := relay.Handle(relayRequest("wrong-completion", core.RelayRequestSubmit{
		CommandID: "wrong-complete-command",
		Command:   core.RelayCommandCompleteCheckpoint{BarrierCommandID: "second-barrier"},
	}))
	rtInvalidState(t, wrong)

	submitRelay(relay, "complete-first", core.RelayCommandCompleteCheckpoint{BarrierCommandID: "first-barrier"})
	second := rtMust(relay.ClaimPendingCommands(true))
	rtEqual(t, len(second), 1)
	rtEqual(t, second[0].CommandID, "second-barrier")
}

func TestCheckpointClaimsRespectControlLimitAndWatermark(t *testing.T) {
	relay := rtMust(openRelay(t, t.TempDir(), session, "1.0.0"))
	for _, id := range []string{"z-goal-first", "a-goal-second"} {
		submitRelay(relay, id, core.RelayCommandGoalControl{Action: core.GoalControlActionResume})
		rtEqual(t, relay.snapshot.Dispatches[id].State, core.RelayDispatchStateQueued)
	}
	submitRelay(relay, "control-barrier", core.RelayCommandBeginCheckpoint{})
	ordinal := relay.snapshot.HandledCommands["control-barrier"].AcceptedOrdinal
	claimOne := func(id string) {
		t.Helper()
		claims := rtMust(relay.ClaimPendingCommandsWithCheckpointLimit(true, 1, &ordinal))
		rtEqual(t, len(claims), 1)
		rtEqual(t, claims[0].CommandID, id)
		rtEqual(t, relay.snapshot.Dispatches[id].State, core.RelayDispatchStateInFlight)
	}

	claimOne("z-goal-first")
	rtEqual(t, relay.snapshot.Dispatches["a-goal-second"].State, core.RelayDispatchStateQueued)
	rtEqual(t, relay.snapshot.Dispatches["control-barrier"].State, core.RelayDispatchStateQueued)
	rtMust(relay.RecordCommandCompleted("z-goal-first", core.RelayCommandOutcomeGoalControlled{}))
	claimOne("a-goal-second")
	rtMust(relay.RecordCommandCompleted("a-goal-second", core.RelayCommandOutcomeGoalControlled{}))

	below := ordinal - 1
	for _, limit := range []*uint64{nil, &below} {
		claims := rtMust(relay.ClaimPendingCommandsWithCheckpointLimit(true, 1, limit))
		rtEqual(t, len(claims), 0)
		rtEqual(t, relay.snapshot.Dispatches["control-barrier"].State, core.RelayDispatchStateQueued)
		rtEqual(t, relay.OperationalState().CheckpointBarrier, (*string)(nil))
	}
	claimOne("control-barrier")
	rtEqual(t, relay.OperationalState().CheckpointBarrier, rtString("control-barrier"))
}

func TestCheckpointWaitsForEarlierQueuedControlAndFreezesLaterControl(t *testing.T) {
	temp := t.TempDir()
	relay := rtMust(openRelay(t, temp, session, "1.0.0"))
	submitRelay(relay, "config-before", core.RelayCommandSetConfig{Key: "model", Value: "before"})
	submitRelay(relay, "control-barrier", core.RelayCommandBeginCheckpoint{Reason: nil})

	control := rtMust(relay.ClaimPendingCommands(true))
	rtEqual(t, len(control), 1)
	rtEqual(t, control[0].CommandID, "config-before")
	completeAppliedConfig(t, relay, "config-before", "model", "before")
	rtEqual(t, relay.OperationalState().Config["model"], "before")

	barrier := rtMust(relay.ClaimPendingCommands(true))
	rtEqual(t, len(barrier), 1)
	rtEqual(t, barrier[0].CommandID, "control-barrier")
	rtMust(relay.RecordCheckpointReady("control-barrier"))
	submitRelay(relay, "config-after", core.RelayCommandSetConfig{Key: "model", Value: "after"})
	rtNoClaims(t, relay)

	submitRelay(relay, "complete-control-barrier", core.RelayCommandCompleteCheckpoint{BarrierCommandID: "control-barrier"})
	later := rtMust(relay.ClaimPendingCommands(true))
	rtEqual(t, len(later), 1)
	rtEqual(t, later[0].CommandID, "config-after")
}

// rtProjectSession projects every retained relay event into a materialized
// session, as the controller does.
func rtProjectSession(relay *DurableRelay) core.MaterializedSession {
	materialized := core.MaterializedSessionEmpty(session)
	for _, event := range rtMust(relay.EventsAfter(0, core.RelayEventGenesisDigest)) {
		projected := rtMust(transcript.ProjectRelayEvent(&materialized, &event))
		rtNoErr(transcript.ApplyCommittedProjectionEvent(&materialized, &event, projected.Mutation))
	}
	return materialized
}

func TestARepeatedNoticeAppendStillLeavesOneConversationLine(t *testing.T) {
	temp := t.TempDir()
	relay := rtMust(openRelay(t, temp, session, "1.0.0"))
	text := "The working tree moved while this session was stopped."
	submitRelay(relay, "resume-notice-1", core.RelayCommandRecordNotice{Text: text})
	// Stand in for a retry that re-appended the notice after a transient
	// persistence failure reported a durable append as unfinished.
	rtMust(relay.appendRelayEvent(rtString("resume-notice-1"), core.RelayObservationNotice{Message: text}))

	materialized := rtProjectSession(relay)
	rtEqual(t, len(materialized.Transcript), 1)
}

// rtSessionInfoMeta is a session_info_update carrying `_meta` (raw JSON).
func rtSessionInfoMeta(meta string) schema.SessionUpdate {
	return rtSessionUpdateJSON(`{"sessionUpdate":"session_info_update","_meta":` + meta + `}`)
}

// rtLastObservation is observations(relay).last().
func rtLastObservation(t *testing.T, relay *DurableRelay) core.RelayObservation {
	t.Helper()
	observed := observations(t, relay)
	if len(observed) == 0 {
		return nil
	}
	return observed[len(observed)-1]
}

func TestCodexRepliesPreserveTheUserTurnAndOnlyAutonomousWorkAddsANotice(t *testing.T) {
	for _, goal := range []string{
		`null`,
		`{"objective":"finish","status":"active","createdAt":1}`,
	} {
		root := t.TempDir()
		relay := rtMust(openRelay(t, root, session, "test"))
		relay.SetHarnessTurnPolicy(HarnessTurnPolicyCodexAdapter)
		metadata := func(status, turnID string) schema.SessionUpdate {
			return rtSessionInfoMeta(fmt.Sprintf(`{"goal":%s,"execution":{"version":1,"status":%q,"turnId":%q}}`, goal, status, turnID))
		}
		markerCount := func(materialized core.MaterializedSession) int {
			count := 0
			for _, item := range materialized.Transcript {
				if strings.HasPrefix(item.StableID, core.HarnessTurnItemPrefix) {
					count++
				}
			}
			return count
		}
		commandID := "00000000000000000000000000000001"
		submitRelay(relay, commandID, prompt("Are those problems captured in a ticket?"))
		rtMust(relay.ClaimPendingCommands(true))
		before := rtProjectSession(relay)
		if before.ActiveTurn == nil {
			t.Fatal("the prompt opens a turn")
		}
		for range 2 {
			rtMust(relay.RecordSessionUpdate(metadata("running", "reply")))
		}
		replying := rtProjectSession(relay)
		rtEqual(t, markerCount(replying), 0)
		rtEqual(t, replying.ActiveTurn, before.ActiveTurn)
		rtEqual(t, replying.Execution, before.Execution)
		rtEqual(t, replying.Transcript, before.Transcript)

		// Native execution can outlast the ACP prompt result. Suppressing
		// the notice must not settle that work or permit replacement.
		rtMust(relay.RecordCommandCompleted(commandID, rtPromptOutcome("end_turn")))
		running := rtProjectSession(relay)
		if running.ActiveTurn != nil {
			t.Fatal("the prompt finished")
		}
		if _, ok := running.Execution.(core.MaterializedExecutionStateRunning); !ok {
			t.Fatalf("native execution is still running: %#v", running.Execution)
		}
		rtEqual(t, markerCount(running), 0)
		operational := relay.OperationalState()
		if operational.SafeToReplace(core.HarnessKindCodex) {
			t.Fatal("running native work is not safe to replace")
		}
		if operational.SafeForCheckpoint(core.HarnessKindCodex) {
			t.Fatal("running native work is not safe for a checkpoint")
		}
		rtMust(relay.RecordSessionUpdate(metadata("idle", "reply")))
		rtEqual(t, rtProjectSession(relay).Execution, core.MaterializedExecutionStateIdle{})

		for range 2 {
			rtMust(relay.RecordSessionUpdate(metadata("running", "autonomous")))
		}
		rtEqual(t, markerCount(rtProjectSession(relay)), 1)
		rtMust(relay.RecordSessionUpdate(metadata("idle", "autonomous")))
		settled := rtProjectSession(relay)
		rtEqual(t, markerCount(settled), 1)
		rtEqual(t, settled.Execution, core.MaterializedExecutionStateIdle{})
		rtEqual(t, settled.Transcript, rtProjectSession(relay).Transcript)
	}
}

// Hard-won: #1450 review: autonomous outcomes must preserve turn identity and queued work.
func TestCodexGoalTurnsBlockReplacementAfterThePromptFinishes(t *testing.T) {
	root := t.TempDir()
	relay := rtMust(openRelay(t, root, session, "test"))
	relay.SetHarnessTurnPolicy(HarnessTurnPolicyCodexAdapter)
	if state := relay.OperationalState(); state.SafeToReplace(core.HarnessKindCodex) {
		t.Fatal("an unconfigured session is not safe to replace")
	}
	submitRelay(relay, "00000000000000000000000000000001", prompt("/goal finish"))
	rtMust(relay.ClaimPendingCommands(true))
	rtMust(relay.RecordSessionUpdate(rtSessionInfoMeta(`{"goal":{"objective":"finish","status":"active","createdAt":1},"execution":{"version":1,"status":"running","turnId":"autonomous"}}`)))
	rtMust(relay.RecordCommandCompleted("00000000000000000000000000000001", rtPromptOutcome("end_turn")))
	state := relay.OperationalState()
	if state.ActivePrompt != nil {
		t.Fatal("the prompt finished")
	}
	if _, ok := relay.originatingCommandID(); ok {
		t.Fatal("no prompt originates the goal turn")
	}
	completion := rtCloneTurnCompletion(state.TurnCompletion)
	if state.HarnessTurn == nil {
		t.Fatal("the goal turn is a harness turn")
	}
	rtEqual(t, state.Execution, core.RelayExecutionStateRunning)
	if state.SafeToReplace(core.HarnessKindCodex) {
		t.Fatal("a running goal is not safe to replace")
	}
	if state.SafeForCheckpoint(core.HarnessKindCodex) {
		t.Fatal("a running goal is not safe for a checkpoint")
	}
	stop := func(id string) {
		t.Helper()
		// A native turn can start before or after the prompt finishes.
		target := core.TurnInterruptTargetAutonomous{StartOrdinal: relay.snapshot.HarnessTurn.FirstOrdinal}
		command := core.RelayCommandCancelTurnTarget{Target: target}
		controls := relay.OperationalState().TurnControls
		rtEqual(t, controls.Interrupt, core.RelayCommand(command))
		rtEqual(t, controls.Primary.Command, controls.Interrupt)
		submitRelay(relay, id, controls.Interrupt)
		claimed := rtMust(relay.ClaimPendingCommands(true))
		rtEqual(t, len(claimed), 1)
		rtEqual(t, claimed[0].CommandID, id)
		if !relay.OwnsUnpromptedInterrupt(target) {
			t.Fatal("the ACP loop must accept the stop")
		}
		rtMust(relay.RecordCommandCompleted(id, core.RelayCommandOutcomeCancelled{}))
		rtEqual(t, relay.OperationalState().TurnControls.Status, core.TurnControlStatusPending)
	}
	stop("stop-tail")
	rtMust(relay.RecordSessionUpdate(rtSessionInfoMeta(`{"execution":{"version":1,"status":"idle","turnId":"autonomous"}}`)))
	rtEqual(t, relay.OperationalState().Execution, core.RelayExecutionStateIdle)
	rtEqual(t, relay.OperationalState().TurnCompletion, completion)
	if settled, ok := rtLastObservation(t, relay).(core.RelayObservationHarnessTurnSettled); !ok || settled.Autonomous != nil {
		t.Fatalf("unexpected last observation %#v", rtLastObservation(t, relay))
	}
	if relay.OperationalState().TurnControls.Interrupt != nil {
		t.Fatal("an active goal between turns has nothing to interrupt")
	}
	if state := relay.OperationalState(); state.SafeToReplace(core.HarnessKindCodex) {
		t.Fatal("between goal turns is not safe to kill")
	}
	rtMust(relay.RecordSessionUpdate(rtSessionInfoMeta(`{"execution":{"version":1,"status":"running","turnId":"next"}}`)))
	start := relay.snapshot.AutonomousHarnessTurn().FirstOrdinal
	stop("stop-goal")
	rtMust(relay.RecordSessionUpdate(rtSessionInfoMeta(`{"execution":{"version":1,"status":"idle","turnId":"next"}}`)))
	settled, ok := rtLastObservation(t, relay).(core.RelayObservationHarnessTurnSettled)
	if !ok || settled.Autonomous == nil || settled.Autonomous.StartOrdinal != start || settled.Autonomous.StopReason != "cancelled" {
		t.Fatalf("unexpected last observation %#v", rtLastObservation(t, relay))
	}
	relay.Shutdown()
	relay = rtMust(openRelay(t, root, session, "test"))
	rtMust(relay.RecordObservation(core.RelayObservationSessionRestarted{}))
	resumed := rtOpenedSession("native")
	resumed.Resumed = true
	rtMust(relay.RecordObservation(resumed))
	rtMust(relay.RecordObservation(rtSessionConfigured()))
	goal := relay.OperationalState().Goal
	if !goal.Active() {
		t.Fatal("the goal survives the restart")
	}
	if goal.Synchronized() {
		t.Fatal("a restarted goal is not synchronized")
	}
	rtMust(relay.RecordSessionUpdate(rtSessionInfoMeta(`{"goal":null,"execution":{"version":1,"status":"idle"}}`)))
	if state := relay.OperationalState(); !state.SafeToReplace(core.HarnessKindCodex) {
		t.Fatal("a cleared idle goal is safe to replace")
	}
}

// rtCountObservations counts the observations of one variant.
func rtCountObservations[O core.RelayObservation](observed []core.RelayObservation) int {
	count := 0
	for _, observation := range observed {
		if _, ok := observation.(O); ok {
			count++
		}
	}
	return count
}

func rtTaskSettledAtMs(t *testing.T, relay *DurableRelay) {
	t.Helper()
	if relay.taskSettledAtMs != nil {
		t.Fatalf("unexpected task settle at %d", *relay.taskSettledAtMs)
	}
}

func TestAutonomousSpawnAndOutputShareOneDurableTurnInEitherOrder(t *testing.T) {
	for _, outputFirst := range []bool{false, true} {
		temp := t.TempDir()
		relay := relayTestsClaudeRelay(t, temp)
		if outputFirst {
			rtMust(relay.RecordSessionUpdate(toolCallUpdate()))
		}
		// Native children may reuse task IDs without owning the root turn.
		rtNoErr(relay.AirTaskChanged("child", core.AirTaskUpdateTurnSpawned{TaskID: "turn-a", Replayed: false}))
		rtNoErr(relay.applyClaudeTaskFixture("turn-a", true, true, false, false))
		turn := *relay.snapshot.HarnessTurn
		rtNoErr(relay.AirTaskChanged("child", core.AirTaskUpdateFinished{TaskID: "turn-a", Settled: true, Failed: false}))
		rtEqual(t, relay.snapshot.HarnessTurn.FirstOrdinal, turn.FirstOrdinal)
		rtTaskSettledAtMs(t, relay)
		ordinal, ok := relay.turnTaskOrdinal("turn-a")
		if !ok || ordinal != turn.FirstOrdinal {
			t.Fatalf("turn-a names ordinal %d (%v), expected %d", ordinal, ok, turn.FirstOrdinal)
		}
		facts := relay.ActivityFacts()
		if state := core.Classify(&facts); state.Kind != core.ActivityStateTurn {
			t.Fatalf("expected a turn, got %#v", state)
		}
		if !outputFirst {
			observed := observations(t, relay)
			if len(observed) != 1 {
				t.Fatalf("%#v", observed)
			}
			if _, started := observed[0].(core.RelayObservationHarnessTurnStarted); !started {
				t.Fatalf("%#v", observed)
			}
			rtMust(relay.RecordSessionUpdate(toolCallUpdate()))
		}
		rtNoErr(relay.applyClaudeTaskFixture("turn-a", true, true, false, false))
		rtEqual(t, relay.snapshot.HarnessTurn.FirstOrdinal, turn.FirstOrdinal)
		rtEqual(t, rtCountObservations[core.RelayObservationHarnessTurnStarted](observations(t, relay)), 1)
		rtNoErr(relay.applyClaudeTaskFixture("turn-a", false, false, true, false))
		// A duplicate old task end cannot settle a later autonomous cycle.
		rtNoErr(relay.applyClaudeTaskFixture("turn-b", true, true, false, false))
		next := relay.snapshot.HarnessTurn.FirstOrdinal
		rtNoErr(relay.applyClaudeTaskFixture("turn-a", true, true, false, false))
		rtNoErr(relay.applyClaudeTaskFixture("turn-a", false, false, true, false))
		rtEqual(t, relay.snapshot.HarnessTurn.FirstOrdinal, next)
		rtTaskSettledAtMs(t, relay)
		rtNoErr(relay.applyClaudeTaskFixture("turn-b", false, false, true, false))
		if relay.snapshot.HarnessTurn != nil {
			t.Fatal("turn-b settled its turn")
		}
	}
}

func TestAnAutonomousTaskEndAfterOutputReleasesItsQueuedPromptOnce(t *testing.T) {
	for _, terminal := range []struct{ settled, failed bool }{{true, false}, {true, true}, {false, false}} {
		temp := t.TempDir()
		relay := relayTestsClaudeRelay(t, temp)
		setVerdictHarness(t, relay, core.HarnessKindClaude)
		rtNoErr(relay.applyClaudeTaskFixture("silent-turn", true, true, false, false))
		rtMust(relay.RecordSessionUpdate(toolCallUpdate()))
		submitRelay(relay, "next-prompt", prompt("answer next"))
		rtNoClaims(t, relay)
		// Every terminal state ends its own turn and preserves its outcome.
		rtNoErr(relay.AirTaskChanged(*relay.snapshot.NativeSessionID, core.AirTaskUpdateFinished{
			TaskID:  "silent-turn",
			Settled: terminal.settled,
			Failed:  terminal.failed,
		}))
		// Repeated terminal edges still name an autonomous task, never a new
		// background-task completion or a second completion boundary.
		rtNoErr(relay.applyClaudeTaskFixture("silent-turn", false, false, true, false))
		result := cycleResult(t, "task-notification")
		rtNoErr(relay.ClaudeTurnResult(&result))
		if relay.snapshot.HarnessTurn != nil {
			t.Fatal("the task end settled the turn")
		}
		rtTaskSettledAtMs(t, relay)
		rtEqual(t, rtMust(relay.ClaimPendingCommands(true))[0].CommandID, "next-prompt")
		rtNoClaims(t, relay)
		if _, started := observations(t, relay)[0].(core.RelayObservationHarnessTurnStarted); !started {
			t.Fatalf("%#v", observations(t, relay)[0])
		}
		rtEqual(t, rtCountObservations[core.RelayObservationHarnessTurnSettled](observations(t, relay)), 1)
	}
}

// Hard-won: agentclientprotocol/claude-agent-acp#1390: a num_turns 0 placeholder result closed an announced autonomous turn early.
func TestAutonomousResultsKeepTheTurnAndQueuedPromptUntilTaskEnd(t *testing.T) {
	temp := t.TempDir()
	relay := relayTestsClaudeRelay(t, temp)
	rtNoErr(relay.applyClaudeTaskFixture("turn", true, true, false, false))
	ordinal := relay.snapshot.HarnessTurn.FirstOrdinal
	submitRelay(relay, "queued-prompt", prompt("next"))
	placeholder := cycleResult(t, "task-notification")
	placeholder.NumTurns = 0
	rtNoErr(relay.ClaudeTurnResult(&placeholder))
	rtEqual(t, relay.snapshot.HarnessTurn.FirstOrdinal, ordinal)
	rtNoClaims(t, relay)
	rtMust(relay.RecordSessionUpdate(toolCallUpdate()))
	result := cycleResult(t, "task-notification")
	rtNoErr(relay.ClaudeTurnResult(&result))
	rtEqual(t, relay.snapshot.HarnessTurn.FirstOrdinal, ordinal)
	rtNoClaims(t, relay)
	rtNoErr(relay.applyClaudeTaskFixture("turn", false, false, true, false))
	if relay.snapshot.HarnessTurn != nil {
		t.Fatal("the task end settled the turn")
	}
	rtEqual(t, rtMust(relay.ClaimPendingCommands(true))[0].CommandID, "queued-prompt")
	events := observations(t, relay)
	rtEqual(t, rtCountObservations[core.RelayObservationHarnessTurnStarted](events), 1)
	rtEqual(t, rtCountObservations[core.RelayObservationHarnessTurnSettled](events), 1)
}

func TestAutonomousPlaceholderWithoutOutputSettlesOnTaskEnd(t *testing.T) {
	temp := t.TempDir()
	relay := relayTestsClaudeRelay(t, temp)
	rtNoErr(relay.applyClaudeTaskFixture("turn", true, true, false, false))
	placeholder := cycleResult(t, "task-notification")
	placeholder.NumTurns = 0
	rtNoErr(relay.ClaudeTurnResult(&placeholder))
	if relay.snapshot.HarnessTurn == nil {
		t.Fatal("a placeholder keeps the turn")
	}
	rtNoErr(relay.applyClaudeTaskFixture("turn", false, false, true, false))
	if relay.snapshot.HarnessTurn != nil {
		t.Fatal("the task end settled the turn")
	}
	rtEqual(t, rtCountObservations[core.RelayObservationHarnessTurnSettled](observations(t, relay)), 1)
}

// Hard-won: agentclientprotocol/claude-agent-acp#1453: trailing cycle events closed the next autonomous turn early.
func TestTrailingResultsAndOldTaskEndsCannotSettleTheNextAnnouncedTurn(t *testing.T) {
	temp := t.TempDir()
	relay := relayTestsClaudeRelay(t, temp)
	rtNoErr(relay.applyClaudeTaskFixture("turn-a", true, true, false, false))
	rtMust(relay.RecordSessionUpdate(toolCallUpdate()))
	rtNoErr(relay.applyClaudeTaskFixture("turn-a", false, false, true, false))
	rtNoErr(relay.applyClaudeTaskFixture("turn-b", true, true, false, false))
	rtMust(relay.RecordSessionUpdate(toolCallUpdate()))
	ordinal := relay.snapshot.HarnessTurn.FirstOrdinal
	taskOrdinal, ok := relay.turnTaskOrdinal("turn-b")
	if !ok || taskOrdinal != ordinal {
		t.Fatalf("turn-b names ordinal %d (%v), expected %d", taskOrdinal, ok, ordinal)
	}
	submitRelay(relay, "queued-prompt", prompt("next"))
	result := cycleResult(t, "task-notification")
	rtNoErr(relay.ClaudeTurnResult(&result))
	rtNoErr(relay.applyClaudeTaskFixture("turn-a", false, false, true, false))
	rtEqual(t, relay.snapshot.HarnessTurn.FirstOrdinal, ordinal)
	rtNoClaims(t, relay)
	rtNoErr(relay.applyClaudeTaskFixture("turn-b", false, false, true, false))
	if relay.snapshot.HarnessTurn != nil {
		t.Fatal("turn-b settled its turn")
	}
	rtEqual(t, rtCountObservations[core.RelayObservationHarnessTurnSettled](observations(t, relay)), 2)
}

func TestReplayedAutonomousSpawnAndUntypedEndLeaveNoImminentTurn(t *testing.T) {
	temp := t.TempDir()
	relay := relayTestsClaudeRelay(t, temp)
	relay.setAcpReady(true)
	rtNoErr(relay.applyClaudeTaskFixture("replayed", true, true, false, true))
	if _, ok := relay.turnTaskOrdinal("replayed"); ok {
		t.Fatal("a replayed spawn names no turn")
	}
	rtNoErr(relay.applyClaudeTaskFixture("replayed", false, false, true, false))
	if relay.snapshot.HarnessTurn != nil {
		t.Fatal("a replayed spawn opens no turn")
	}
	rtTaskSettledAtMs(t, relay)
	if state := relay.OperationalState(); !state.IsQuiet() {
		t.Fatalf("%#v", state)
	}
	for _, event := range observations(t, relay) {
		switch event.(type) {
		case core.RelayObservationHarnessTurnStarted, core.RelayObservationHarnessTurnSettled:
			t.Fatalf("unexpected harness turn observation %#v", event)
		default:
		}
	}
}

func TestZeroTurnResultsOnlySettleTurnsWithoutAnAnnouncedTask(t *testing.T) {
	for _, bound := range []bool{false, true} {
		temp := t.TempDir()
		relay := relayTestsClaudeRelay(t, temp)
		if bound {
			rtNoErr(relay.applyClaudeTaskFixture("turn", true, true, false, false))
		} else {
			rtMust(relay.RecordSessionUpdate(toolCallUpdate()))
		}
		result := cycleResult(t, "task-notification")
		result.NumTurns = 0
		result.IsError = bound
		rtNoErr(relay.ClaudeTurnResult(&result))
		if bound {
			if relay.snapshot.HarnessTurn == nil {
				t.Fatal("an announced task keeps its turn")
			}
			rtNoErr(relay.applyClaudeTaskFixture("turn", false, false, false, false))
		}
		if relay.snapshot.HarnessTurn != nil {
			t.Fatalf("bound=%v: the turn is still open", bound)
		}
	}
}

func TestAnAutonomousTaskEndLeavesAPromptThatTookOwnershipRunning(t *testing.T) {
	temp := t.TempDir()
	relay := relayTestsClaudeRelay(t, temp)
	rtNoErr(relay.applyClaudeTaskFixture("turn-a", true, true, false, false))
	// Legacy overlap: a queued mj prompt has already reached the bridge.
	submitRelay(relay, "owner-prompt", prompt("continue"))
	rtMust(relay.RecordObservation(core.RelayObservationCommandStarted{CommandID: "owner-prompt", StartedAtMs: 42}))
	rtNoErr(relay.applyClaudeTaskFixture("turn-b", true, true, false, false))
	if _, ok := relay.turnTaskOrdinal("turn-b"); ok {
		t.Fatal("a prompt owns the turn")
	}
	rtNoErr(relay.applyClaudeTaskFixture("turn-b", false, false, true, false))
	rtNoErr(relay.applyClaudeTaskFixture("turn-a", false, false, true, false))
	rtEqual(t, relay.snapshot.ActivePrompt.CommandID, "owner-prompt")
	if relay.snapshot.HarnessTurn == nil {
		t.Fatal("the prompt's turn stays open")
	}
	rtEqual(t, relay.snapshot.Execution, core.RelayExecutionStateRunning)
	if rtCountObservations[core.RelayObservationHarnessTurnSettled](observations(t, relay)) != 0 {
		t.Fatal("no harness turn settled")
	}
}

func TestRestartingASilentAutonomousTurnClearsItsProcessLocalBinding(t *testing.T) {
	temp := t.TempDir()
	var ordinal uint64
	{
		relay := relayTestsClaudeRelay(t, temp)
		rtNoErr(relay.applyClaudeTaskFixture("old-turn", true, true, false, false))
		ordinal = relay.snapshot.HarnessTurn.FirstOrdinal
		relay.Shutdown()
	}
	relay := relayTestsClaudeRelay(t, temp)
	rtEqual(t, relay.snapshot.HarnessTurn.FirstOrdinal, ordinal)
	if len(relay.airTasks) != 0 {
		t.Fatalf("AIR tasks are process-local: %#v", relay.airTasks)
	}
	rtMust(relay.RecordObservation(core.RelayObservationSessionRestarted{}))
	if relay.snapshot.HarnessTurn != nil {
		t.Fatal("a restart clears the silent turn")
	}
	rtEqual(t, relay.snapshot.Execution, core.RelayExecutionStateIdle)
}

// F18: a turn the harness started on its own that the provider refuses for
// quota ends like any other cycle: the marker is gone, no tool is left in
// flight and a prompt could start. (Session e33442fe's recovery was lost to a
// checkpoint, not to a leftover fact; this pins that the facts are clean.)
//
// Hard-won: #1450 review: autonomous outcomes must preserve turn identity and queued work.
func TestAHarnessTurnRefusedForQuotaEndsWithNothingLeftSet(t *testing.T) {
	for _, announced := range []bool{false, true} {
		temp := t.TempDir()
		relay := relayTestsClaudeRelay(t, temp)
		if announced {
			rtNoErr(relay.applyClaudeTaskFixture("quota-turn", true, true, false, false))
		}
		rtMust(relay.RecordSessionUpdate(agentTextChunk("You've hit your session limit · resets 1:10pm")))
		if state := relay.OperationalState(); state.Facts().HarnessTurnStartedAtMs == nil {
			t.Fatal("the refusal text opens a harness turn")
		}
		refusal, err := core.ClaudeTurnResultFromSDKMessage(map[string]any{
			"type": "result", "subtype": "success", "is_error": true, "num_turns": 0,
			"stop_reason": "stop_sequence", "result": "You've hit your session limit",
			"usage":  map[string]any{"input_tokens": 0, "output_tokens": 0},
			"origin": map[string]any{"kind": "task-notification"},
		})
		rtNoErr(err)
		rtNoErr(relay.ClaudeTurnResult(refusal))
		if announced {
			if relay.snapshot.HarnessTurn == nil {
				t.Fatal("an announced task keeps its turn")
			}
			rtNoErr(relay.AirTaskChanged("root", core.AirTaskUpdateFinished{TaskID: "quota-turn", Settled: true, Failed: true}))
		}
		// Hard-won: #1450 review: quota refusals were recorded as successful turns.
		settled, ok := rtLastObservation(t, relay).(core.RelayObservationHarnessTurnSettled)
		if !ok || settled.Autonomous == nil || settled.Autonomous.StopReason != "error" {
			t.Fatalf("unexpected last observation %#v", rtLastObservation(t, relay))
		}
		state := relay.OperationalState()
		facts := state.Facts()
		if facts.HarnessTurnStartedAtMs != nil {
			t.Fatal("the turn marker is gone")
		}
		if len(facts.ToolsInFlight) != 0 {
			t.Fatalf("%#v", facts.ToolsInFlight)
		}
		rtEqual(t, facts.Execution, core.RelayExecutionStateIdle)
		// The bare test relay has no ACP connection, the one fact that may differ.
		ready := facts
		ready.AcpReady = rtBool(true)
		if !core.CanSubmit(&ready) {
			t.Fatalf("%#v", ready)
		}
	}
}

// Hard-won: 6b6e684c: Claude cycles without an origin marker left sessions running until a later marker.
func TestAgentOutputAtIdleOpensAHarnessTurnAndItsCycleResultSettlesIt(t *testing.T) {
	temp := t.TempDir()
	relay := relayTestsClaudeRelay(t, temp)
	setVerdictHarness(t, relay, core.HarnessKindClaude)

	rtMust(relay.RecordSessionUpdate(toolCallUpdate()))

	running := relay.OperationalState()
	rtEqual(t, running.Execution, core.RelayExecutionStateRunning)
	if running.ActivePrompt != nil {
		t.Fatal("no prompt is in flight")
	}
	if running.HarnessTurn == nil {
		t.Fatal("a harness turn is open")
	}
	if running.HarnessTurn.StartedAtMs <= 0 {
		t.Fatalf("turn started at %d", running.HarnessTurn.StartedAtMs)
	}
	rtEqual(t, running.LastHarnessTurnStartedOrdinal, rtUint64(1))
	observed := observations(t, relay)
	if len(observed) != 2 {
		t.Fatalf("%#v", observed)
	}
	_, started := observed[0].(core.RelayObservationHarnessTurnStarted)
	_, update := observed[1].(core.RelayObservationSessionUpdate)
	if !started || !update {
		t.Fatalf("%#v", observed)
	}

	result := cycleResult(t, "task-notification")
	rtNoErr(relay.ClaudeTurnResult(&result))

	settled := relay.OperationalState()
	rtEqual(t, settled.Execution, core.RelayExecutionStateIdle)
	if settled.HarnessTurn != nil {
		t.Fatal("the cycle result settles the turn")
	}
	// The confirmed turn boundary clears any tool status the adapter left open.
	if settled.ForegroundToolStartedAtMs != nil {
		t.Fatalf("a tool is still in the foreground at %d", *settled.ForegroundToolStartedAtMs)
	}
	// The started ordinal only moves forward, so a checkpoint can compare
	// against it.
	rtEqual(t, settled.LastHarnessTurnStartedOrdinal, rtUint64(1))
	last, ok := rtLastObservation(t, relay).(core.RelayObservationHarnessTurnSettled)
	if !ok || last.Origin == nil || *last.Origin != "task-notification" {
		t.Fatalf("unexpected last observation %#v", rtLastObservation(t, relay))
	}
	rtNoErr(relay.preparePendingAssessment())
	pending, ok := relay.PendingRepliedVerdict()
	if !ok {
		t.Fatal("settled harness turn is classified")
	}
	rtEqual(t, pending.Evidence.Phase, core.TurnPhaseReplied)
	if _, again := relay.PendingRepliedVerdict(); again {
		t.Fatal("the verdict is taken once")
	}
}

// The adapter's origin marker is left out when a cycle produced no
// assistant usage, so it cannot be what ends a Claude turn. The result can:
// Claude Code sends one for every cycle.
//
// Hard-won: 6b6e684c: Claude cycles without an origin marker left sessions running until a later marker.
func TestAClaudeHarnessTurnSettlesOnItsResultAndNotOnTheOriginMarker(t *testing.T) {
	temp := t.TempDir()
	relay := relayTestsClaudeRelay(t, temp)

	rtMust(relay.RecordSessionUpdate(agentTextChunk("The build finished.")))
	rtMust(relay.RecordSessionUpdate(originMarker("task-notification")))
	state := relay.OperationalState()
	if state.HarnessTurn == nil {
		t.Fatal("the marker alone settles nothing")
	}
	rtEqual(t, state.Execution, core.RelayExecutionStateRunning)

	result := cycleResult(t, "task-notification")
	rtNoErr(relay.ClaudeTurnResult(&result))
	state = relay.OperationalState()
	if state.HarnessTurn != nil {
		t.Fatal("the result settles the turn")
	}
	rtEqual(t, state.Execution, core.RelayExecutionStateIdle)

	// A cycle that streams text but sends no marker still ends.
	rtMust(relay.RecordSessionUpdate(agentTextChunk("One more thing.")))
	if relay.OperationalState().HarnessTurn == nil {
		t.Fatal("output opens a turn")
	}
	human := cycleResult(t, "human")
	rtNoErr(relay.ClaudeTurnResult(&human))
	if relay.OperationalState().HarnessTurn != nil {
		t.Fatal("the result settles the turn")
	}
	last, ok := rtLastObservation(t, relay).(core.RelayObservationHarnessTurnSettled)
	if !ok || last.PromptInFlight || last.Origin == nil || *last.Origin != "human" {
		t.Fatalf("unexpected last observation %#v", rtLastObservation(t, relay))
	}

	// A result with no turn open records nothing.
	before := relay.OperationalState().LatestOrdinal
	rtNoErr(relay.ClaudeTurnResult(&result))
	rtEqual(t, relay.OperationalState().LatestOrdinal, before)
}

// Stop while Claude Code works on its own after a background task sends
// `session/cancel`; an unanswered Stop ends even an announced turn after
// the grace period. With nothing running, Stop is refused.
//
// Hard-won: 4c379acf: Stop was unavailable while Claude ran a cycle started by a completed background task.
// Hard-won: #1530: an announced Claude turn whose task never ended ignored Stop and blocked the queue for hours.
func TestUnansweredStopEndsAnAnnouncedClaudeTurnAndReleasesItsTask(t *testing.T) {
	unanswered := func(relay *DurableRelay) *uint64 {
		if ordinal, ok := relay.UnansweredHarnessTurnStop(); ok {
			return &ordinal
		}
		return nil
	}
	temp := t.TempDir()
	relay := relayTestsClaudeRelay(t, temp)
	if relay.OperationalState().TurnControls.Interrupt != nil {
		t.Fatal("an idle session offered an interrupt")
	}

	rtNoErr(relay.applyClaudeTaskFixture("silent-turn", true, true, false, false))
	if relay.OperationalState().HarnessTurn == nil {
		t.Fatal("the announced task opens a turn")
	}
	submitRelay(relay, "queued-prompt", prompt("next"))
	submitRelay(relay, "cancel-harness-turn", relay.OperationalState().TurnControls.Interrupt)
	claimed := rtMust(relay.ClaimPendingCommands(true))
	rtEqual(t, len(claimed), 1)
	rtEqual(t, claimed[0].CommandID, "cancel-harness-turn")
	rtMust(relay.RecordCommandCompleted("cancel-harness-turn", core.RelayCommandOutcomeCancelled{}))
	if relay.OperationalState().HarnessTurn == nil {
		t.Fatal("the applied stop waits for its grace period")
	}
	ordinal := relay.snapshot.HarnessTurn.FirstOrdinal
	rtEqual(t, unanswered(relay), rtUint64(ordinal))
	if !rtMust(relay.EndUnansweredHarnessTurnStop(ordinal)) {
		t.Fatal("the unanswered stop ends the turn")
	}
	if _, ok := relay.turnTaskOrdinal("silent-turn"); ok {
		t.Fatal("the stop released the task")
	}
	if relay.snapshot.Assessment == nil {
		t.Fatal("queued work must not erase the autonomous turn assessment")
	}
	state := relay.OperationalState()
	if state.HarnessTurn != nil {
		t.Fatal("the turn ended")
	}
	rtEqual(t, state.Execution, core.RelayExecutionStateIdle)
	rtEqual(t, len(rtMust(relay.ClaimPendingCommands(true))), 1)
	result := cycleResult(t, "task-notification")
	rtNoErr(relay.ClaudeTurnResult(&result))
	rtNoErr(relay.applyClaudeTaskFixture("silent-turn", false, false, false, false))
	if relay.snapshot.ActivePrompt == nil {
		t.Fatal("the queued prompt is running")
	}
	rtMust(relay.RecordCommandCompleted("queued-prompt", rtPromptOutcome("end_turn")))
	// A raw result can precede trailing output. The detached task must not
	// settle the new turn, but another Stop must still be able to end it.
	rtNoErr(relay.ClaudeTurnResult(&result))
	rtMust(relay.RecordSessionUpdate(agentTextChunk("late output")))
	lateOrdinal := relay.snapshot.HarnessTurn.FirstOrdinal
	if lateOrdinal == ordinal {
		t.Fatal("late output opens a new turn")
	}
	rtNoErr(relay.applyClaudeTaskFixture("silent-turn", false, false, false, false))
	rtEqual(t, relay.snapshot.HarnessTurn.FirstOrdinal, lateOrdinal)
	submitRelay(relay, "stop-late-output", relay.OperationalState().TurnControls.Interrupt)
	rtEqual(t, len(rtMust(relay.ClaimPendingCommands(true))), 1)
	rtMust(relay.RecordCommandCompleted("stop-late-output", core.RelayCommandOutcomeCancelled{}))
	rtEqual(t, unanswered(relay), rtUint64(lateOrdinal))
	if !rtMust(relay.EndUnansweredHarnessTurnStop(lateOrdinal)) {
		t.Fatal("another stop ends the late turn")
	}

	// Announced ownership is process-local; replay retains the applied stop.
	replayTemp := t.TempDir()
	replay := relayTestsClaudeRelay(t, replayTemp)
	rtNoErr(replay.applyClaudeTaskFixture("lost-task", true, true, false, false))
	submitRelay(replay, "stop-before-restart", replay.OperationalState().TurnControls.Interrupt)
	rtMust(replay.ClaimPendingCommands(true))
	rtMust(replay.RecordCommandCompleted("stop-before-restart", core.RelayCommandOutcomeCancelled{}))
	stopped, ok := replay.UnansweredHarnessTurnStop()
	if !ok {
		t.Fatal("the applied stop is unanswered")
	}
	exportLegacyRoot(replay)
	// A pre-revision-24 snapshot has only the legacy continuation field.
	rtRewriteRelayState(t, replayTemp, func(legacy map[string]any) {
		delete(legacy["harness_turn"].(map[string]any), "autonomous")
		legacy["format_version"] = 22
		// serde_json's IndexMut creates the object when it is missing.
		continuation, _ := legacy["continuation"].(map[string]any)
		if continuation == nil {
			continuation = map[string]any{}
			legacy["continuation"] = continuation
		}
		continuation["autonomous_turn_started"] = stopped
	})
	replay.Shutdown()
	replay = relayTestsClaudeRelay(t, replayTemp)
	rtEqual(t, unanswered(replay), rtUint64(stopped))
	if !rtMust(replay.EndUnansweredHarnessTurnStop(stopped)) {
		t.Fatal("the replayed stop ends the turn")
	}
	replay.Shutdown()
	replay = relayTestsClaudeRelay(t, replayTemp)
	if replay.snapshot.HarnessTurn != nil {
		t.Fatal("the ended turn stays ended")
	}
}

// R4-2: the adapter's answer to a model change is not a model cycle, so no
// result ever follows it. A turn opened for that text stayed Running for
// minutes and nothing could stop it.
//
// Hard-won: c0f3babc: a model-change notice opened a phantom turn that no cycle result could settle.
func TestTextThatAnswersAModelChangeOpensNoHarnessTurn(t *testing.T) {
	temp := t.TempDir()
	relay := relayTestsClaudeRelay(t, temp)
	submitRelay(relay, "model-haiku", setConfig("model", "haiku"))
	claimed := rtMust(relay.ClaimPendingCommands(true))
	rtEqual(t, len(claimed), 1)
	rtEqual(t, claimed[0].CommandID, "model-haiku")

	rtNoErr(relay.applyClaudeTaskFixture("config-turn", true, true, false, false))
	rtNoErr(relay.applyClaudeTaskFixture("config-turn", false, false, true, false))
	rtMust(relay.RecordSessionUpdate(agentTextChunk(claudeAutoModeFallbackText)))
	state := relay.OperationalState()
	if state.HarnessTurn != nil {
		t.Fatal("the answer to a configuration request is not a turn")
	}
	rtEqual(t, state.Execution, core.RelayExecutionStateIdle)
	// As a notice row of its own since R8-5.
	noticed := false
	for _, observation := range observations(t, relay) {
		if notice, ok := observation.(core.RelayObservationNotice); ok && notice.Message == strings.ReplaceAll(claudeAutoModeFallbackText, "**", "") {
			noticed = true
		}
	}
	if !noticed {
		t.Fatal("the notice still reaches the conversation")
	}

	rtMust(relay.RecordObservation(core.RelayObservationConfigurationUpdated{Key: "model", Value: "haiku"}))
	rtMust(relay.RecordCommandCompleted("model-haiku", core.RelayCommandOutcomeConfigured{}))
	state = relay.OperationalState()
	if state.HarnessTurn != nil {
		t.Fatal("configuration opens no turn")
	}
	rtEqual(t, state.Execution, core.RelayExecutionStateIdle)

	// Text with no request in flight is still Claude Code working on its own.
	rtMust(relay.RecordSessionUpdate(agentTextChunk("The build finished.")))
	if relay.OperationalState().HarnessTurn == nil {
		t.Fatal("text at idle opens a turn")
	}
}

// R4-2: a stop of a turn Claude Code never ran is answered by nothing, so
// the relay ends that turn itself once the stop has had time to be answered.
// A real cycle's result still ends the turn first.
//
// Hard-won: c0f3babc: a no-op stop left a phantom Claude turn working because no result would arrive.
func TestAStopTheHarnessNeverAnswersEndsTheSelfStartedTurn(t *testing.T) {
	lastSettled := func(relay *DurableRelay) core.RelayObservationHarnessTurnSettled {
		t.Helper()
		settled, ok := rtLastObservation(t, relay).(core.RelayObservationHarnessTurnSettled)
		if !ok {
			t.Fatalf("unexpected last observation %#v", rtLastObservation(t, relay))
		}
		return settled
	}
	for _, targeted := range []bool{true, false} {
		temp := t.TempDir()
		relay := relayTestsClaudeRelay(t, temp)
		rtMust(relay.RecordSessionUpdate(agentTextChunk(claudeAutoModeFallbackText)))
		turn := relay.OperationalState().HarnessTurn
		if turn == nil {
			t.Fatal("text at idle opens a turn")
		}
		if _, ok := relay.UnansweredHarnessTurnStop(); ok {
			t.Fatal("no stop was sent")
		}

		var command core.RelayCommand = core.RelayCommandCancelTurn{}
		if targeted {
			command = relay.OperationalState().TurnControls.Interrupt
		}
		submitRelay(relay, "stop-phantom", command)
		rtEqual(t, len(rtMust(relay.ClaimPendingCommands(true))), 1)
		rtMust(relay.RecordCommandCompleted("stop-phantom", core.RelayCommandOutcomeCancelled{}))
		firstOrdinal, ok := relay.UnansweredHarnessTurnStop()
		if !ok {
			t.Fatal("the applied stop waits for the harness to answer it")
		}
		// The turn stays open while the harness may still answer.
		rtEqual(t, relay.OperationalState().HarnessTurn, turn)

		if !rtMust(relay.EndUnansweredHarnessTurnStop(firstOrdinal)) {
			t.Fatalf("%#v", command)
		}
		state := relay.OperationalState()
		if state.HarnessTurn != nil {
			t.Fatal("the stop ended the turn")
		}
		rtEqual(t, state.Execution, core.RelayExecutionStateIdle)
		if lastSettled(relay).PromptInFlight {
			t.Fatal("no prompt was in flight")
		}
		if _, ok := relay.UnansweredHarnessTurnStop(); ok {
			t.Fatal("the stop was answered")
		}
	}

	// The interrupted cycle's result arrives in time: nothing is left to end.
	temp := t.TempDir()
	relay := relayTestsClaudeRelay(t, temp)
	rtMust(relay.RecordSessionUpdate(agentTextChunk("Summarizing")))
	submitRelay(relay, "stop-real", core.RelayCommandCancelTurn{})
	rtMust(relay.ClaimPendingCommands(true))
	rtMust(relay.RecordCommandCompleted("stop-real", core.RelayCommandOutcomeCancelled{}))
	firstOrdinal, ok := relay.UnansweredHarnessTurnStop()
	if !ok {
		t.Fatal("the applied stop waits for the harness to answer it")
	}
	result := cycleResult(t, "task-notification")
	rtNoErr(relay.ClaudeTurnResult(&result))
	if settled := lastSettled(relay); settled.Autonomous == nil || settled.Autonomous.StopReason != "cancelled" || settled.Autonomous.StartOrdinal != firstOrdinal {
		t.Fatalf("unexpected settlement %#v", settled)
	}
	if _, ok := relay.UnansweredHarnessTurnStop(); ok {
		t.Fatal("the result answered the stop")
	}
	before := relay.OperationalState().LatestOrdinal
	if rtMust(relay.EndUnansweredHarnessTurnStop(firstOrdinal)) {
		t.Fatal("nothing is left to end")
	}
	rtEqual(t, relay.OperationalState().LatestOrdinal, before)

	// Hard-won: #1450 review: a result that beat the cancel's acknowledgement settled the stopped turn as finished
	temp = t.TempDir()
	relay.Shutdown()
	relay = relayTestsClaudeRelay(t, temp)
	rtMust(relay.RecordSessionUpdate(agentTextChunk("Summarizing")))
	submitRelay(relay, "stop-fast", core.RelayCommandCancelTurn{})
	rtMust(relay.ClaimPendingCommands(true))
	relay.acpStopID = "stop-fast" // the session accepted it
	rtNoErr(relay.ClaudeTurnResult(&result))
	if settled := lastSettled(relay); settled.Autonomous == nil || settled.Autonomous.StopReason != "cancelled" {
		t.Fatalf("unexpected settlement %#v", settled)
	}
	rtMust(relay.RecordCommandCompleted("stop-fast", core.RelayCommandOutcomeCancelled{}))
	if relay.snapshot.CancellingHarnessTurn != nil {
		t.Fatal("the cancel completed")
	}
	if _, ok := relay.UnansweredHarnessTurnStop(); ok {
		t.Fatal("the stop was answered")
	}

	// A stop the runtime could not send leaves the turn to end as it does.
	rtMust(relay.RecordSessionUpdate(agentTextChunk("Again")))
	submitRelay(relay, "stop-refused", core.RelayCommandCancelTurn{})
	rtMust(relay.ClaimPendingCommands(true))
	rtMust(relay.RecordCommandRejected("stop-refused", core.OutcomeReasonCommandFailed, "cancel ACP prompt: closed"))
	rtNoErr(relay.ClaudeTurnResult(&result))
	if settled := lastSettled(relay); settled.Autonomous == nil || settled.Autonomous.StopReason != "end_turn" {
		t.Fatalf("unexpected settlement %#v", settled)
	}

	// Hard-won: 3b2f0d538: a second stop downgraded an applied stop and its rejection cleared it
	temp = t.TempDir()
	relay.Shutdown()
	relay = relayTestsClaudeRelay(t, temp)
	rtMust(relay.RecordSessionUpdate(agentTextChunk("Summarizing")))
	submitRelay(relay, "stop-first", core.RelayCommandCancelTurn{})
	rtMust(relay.ClaimPendingCommands(true))
	rtMust(relay.RecordCommandCompleted("stop-first", core.RelayCommandOutcomeCancelled{}))
	submitRelay(relay, "stop-second", core.RelayCommandCancelTurn{})
	rtMust(relay.ClaimPendingCommands(true))
	rtMust(relay.RecordCommandRejected("stop-second", core.OutcomeReasonCommandFailed, "cancel ACP prompt: closed"))
	firstOrdinal, ok = relay.UnansweredHarnessTurnStop()
	if !ok {
		t.Fatal("the acknowledged first stop outlives the refused second one")
	}
	// The target is journal state, so a restarted worker still has it.
	relay.Shutdown()
	relay = relayTestsClaudeRelay(t, temp)
	if ordinal, ok := relay.UnansweredHarnessTurnStop(); !ok || ordinal != firstOrdinal {
		t.Fatalf("unanswered stop %d (%v), expected %d", ordinal, ok, firstOrdinal)
	}
	if !rtMust(relay.EndUnansweredHarnessTurnStop(firstOrdinal)) {
		t.Fatal("the replayed stop ends the turn")
	}
	if settled := lastSettled(relay); settled.Autonomous == nil || settled.Autonomous.StopReason != "cancelled" {
		t.Fatalf("unexpected settlement %#v", settled)
	}
}

// rtCommandStarted reports whether the journal holds a CommandStarted for one
// of the commands.
func rtCommandStarted(t *testing.T, relay *DurableRelay, commandIDs ...string) int {
	t.Helper()
	count := 0
	for _, observation := range observations(t, relay) {
		if started, ok := observation.(core.RelayObservationCommandStarted); ok && slices.Contains(commandIDs, started.CommandID) {
			count++
		}
	}
	return count
}

// Hard-won: 1389c545: Claude work without a prompt looked idle and allowed a recovery checkpoint mid-cycle.
func TestAHarnessTurnHoldsTheCheckpointBarrierUntilItSettles(t *testing.T) {
	temp := t.TempDir()
	relay := relayTestsClaudeRelay(t, temp)
	rtMust(relay.RecordSessionUpdate(toolCallUpdate()))
	submitRelay(relay, "typed-mid-turn", prompt("wait for the cycle"))

	submitRelay(relay, "barrier-command", core.RelayCommandBeginCheckpoint{Reason: nil})
	if claimed := rtMust(relay.ClaimPendingCommands(true)); len(claimed) != 0 {
		t.Fatalf("a turn the harness started on its own must keep the barrier queued: %#v", claimed)
	}
	rtEqual(t, len(relay.OperationalState().QueuedPrompts), 1)
	if rtCommandStarted(t, relay, "barrier-command", "typed-mid-turn") != 0 {
		t.Fatal("the same open-turn state holds both checkpoint admission and prompt promotion")
	}

	result := cycleResult(t, "task-notification")
	rtNoErr(relay.ClaudeTurnResult(&result))

	claimed := rtMust(relay.ClaimPendingCommands(true))
	rtEqual(t, len(claimed), 1)
	rtEqual(t, claimed[0].CommandID, "barrier-command")
	rtEqual(t, len(relay.OperationalState().QueuedPrompts), 1)
}

// Hard-won: #1225: Claude queued a live prompt behind its autonomous turn while the relay marked it active.
func TestAPromptQueuedDuringAHarnessTurnWaitsThenDispatchesOnce(t *testing.T) {
	temp := t.TempDir()
	relay := relayTestsClaudeRelay(t, temp)
	rtNoErr(relay.applyClaudeTaskFixture("autonomous-turn", true, true, false, false))

	submitRelay(relay, "typed-mid-turn", prompt("answer this too"))
	rtNoClaims(t, relay)
	waiting := relay.OperationalState()
	rtEqual(t, len(waiting.QueuedPrompts), 1)
	rtEqual(t, waiting.QueuedPrompts[0].CommandID, "typed-mid-turn")
	if waiting.ActivePrompt != nil {
		t.Fatal("the prompt waits")
	}
	facts := relay.ActivityFacts()
	if state := core.Classify(&facts); state.Kind != core.ActivityStateTurn {
		t.Fatalf("expected a turn, got %#v", state)
	}
	if rtCommandStarted(t, relay, "typed-mid-turn") != 0 {
		t.Fatal("the queued prompt has no start event yet")
	}

	rtNoErr(relay.applyClaudeTaskFixture("autonomous-turn", false, false, true, false))
	claimed := rtMust(relay.ClaimPendingCommands(true))
	rtEqual(t, len(claimed), 1)
	rtEqual(t, claimed[0].CommandID, "typed-mid-turn")
	// The queued prompt starts exactly once.
	rtEqual(t, rtCommandStarted(t, relay, "typed-mid-turn"), 1)
	rtNoClaims(t, relay)

	// Barrier priority over queued prompts is an invariant: a pending
	// barrier still freezes a prompt typed after it.
	temp = t.TempDir()
	relay.Shutdown()
	relay = relayTestsClaudeRelay(t, temp)
	rtMust(relay.RecordSessionUpdate(toolCallUpdate()))
	submitRelay(relay, "barrier-command", core.RelayCommandBeginCheckpoint{Reason: nil})
	submitRelay(relay, "typed-after-barrier", prompt("wait for me"))

	if claimed := rtMust(relay.ClaimPendingCommands(true)); len(claimed) != 0 {
		t.Fatalf("a pending barrier still outranks a prompt typed during a harness turn: %#v", claimed)
	}
}

func TestAPromptResultSettlesALingeringHarnessTurn(t *testing.T) {
	temp := t.TempDir()
	relay := relayTestsClaudeRelay(t, temp)
	submitRelay(relay, "next-prompt", prompt("carry on"))
	rtEqual(t, len(rtMust(relay.ClaimPendingCommands(true))), 1)
	// A previous relay version could dispatch this prompt behind an
	// autonomous Claude cycle; preserve the terminal cleanup for that state.
	rtMust(relay.RecordObservation(core.RelayObservationHarnessTurnStarted{StartedAtMs: 1}))

	rtMust(relay.RecordCommandCompleted("next-prompt", rtPromptOutcome("end_turn")))

	state := relay.OperationalState()
	if state.HarnessTurn != nil {
		t.Fatal("a prompt result means the SDK reached a turn boundary")
	}
	rtEqual(t, state.Execution, core.RelayExecutionStateIdle)
	if state.ForegroundToolStartedAtMs != nil {
		t.Fatal("the prompt result outranks a stale pending tool status")
	}
}

func TestARestartClearsAHarnessTurn(t *testing.T) {
	temp := t.TempDir()
	relay := relayTestsClaudeRelay(t, temp)
	rtNoErr(relay.applyClaudeTaskFixture("autonomous-turn", true, true, false, false))

	rtMust(relay.RecordObservation(core.RelayObservationSessionRestarted{}))

	state := relay.OperationalState()
	if state.HarnessTurn != nil {
		t.Fatal("a restart clears the turn")
	}
	rtEqual(t, state.Execution, core.RelayExecutionStateIdle)
}

// Kimi's TaskList names a foreground command that is running beside it exactly
// as it names a detached one, but journals no task record for it.
//
// Hard-won: #2216: a foreground command listed by TaskList stayed in the background task list for ever.
func TestAKimiForegroundCommandNamedByTaskListIsNotBackgroundWork(t *testing.T) {
	temp := t.TempDir()
	relay := kimiRelayWithPromptInFlight(t, temp)
	rtNoErr(relay.KimiBackgroundTasksChanged(nil, nil))
	status := schema.ToolCallStatusCompleted
	output := "active_background_tasks: 1\nWall time: 2.020 seconds\ntask_id: bash-3sar7gkq\ndescription: Bash: git status\nstatus: running\n"
	rtMust(relay.RecordSessionUpdate(schema.SessionUpdate{
		Kind: schema.SessionUpdateKindToolCallUpdate,
		ToolCallUpdate: &schema.ToolCallUpdate{
			ToolCallID: "5:tool_list", Status: &status, RawOutput: rtMust(json.Marshal(output)),
		},
	}))
	if commands := relay.OperationalState().BackgroundCommands; len(commands) != 0 {
		t.Fatalf("%#v", commands)
	}

	rtNoErr(relay.KimiBackgroundTasksChanged(nil, &KimiNativeTurn{ID: KimiNativeTurnNumber(5), Ended: true}))
	rtMust(relay.RecordCommandCompleted(relay.snapshot.ActivePrompt.CommandID, rtPromptOutcome("end_turn")))

	state := relay.OperationalState()
	if len(state.BackgroundCommands) != 0 || !state.IsQuiet() {
		t.Fatalf("the finished turn left nothing running: %#v", state)
	}
}

// rtBackgroundCommandIDs lists the published background command IDs.
func rtBackgroundCommandIDs(relay *DurableRelay) []string {
	var ids []string
	for _, command := range relay.OperationalState().BackgroundCommands {
		ids = append(ids, command.ID)
	}
	return ids
}

// Hard-won: 492a4bd: Kimi detached Bash work disappeared from the background task list.
func TestKimiDetachedShellIsListedOnceAsItsHostedTerminalDuringTheTurn(t *testing.T) {
	temp := t.TempDir()
	relay := kimiRelayWithPromptInFlight(t, temp)
	rtMust(relay.RecordSessionUpdate(kimiBackgroundShellCard("3:tool_bash", rtString("term-60"))))
	rtNoErr(relay.AgentTerminalStarted(core.ActiveAgentTerminal{
		TerminalID:  "term-60",
		Command:     "cargo build --release",
		StartedAtMs: 2_000,
	}))
	rtNoErr(relay.KimiBackgroundTasksChanged([]KimiBackgroundTask{kimiProcessTask("tool_bash")}, nil))

	// The detached shell is one job, stoppable through its terminal.
	rtEqual(t, rtBackgroundCommandIDs(relay), []string{"terminal:term-60"})

	rtNoErr(relay.AgentTerminalClosed("term-60"))
	rtNoErr(relay.KimiBackgroundTasksChanged(nil, nil))
	if commands := relay.OperationalState().BackgroundCommands; len(commands) != 0 {
		t.Fatalf("the shell exited, so nothing is left running: %#v", commands)
	}
}

// Hard-won: 492a4bd: Kimi detached Bash work disappeared when no terminal was bound.
func TestKimiDetachedShellWithoutABoundTerminalIsListedAsANativeTask(t *testing.T) {
	temp := t.TempDir()
	relay := kimiRelayWithPromptInFlight(t, temp)
	rtNoErr(relay.KimiBackgroundTasksChanged([]KimiBackgroundTask{kimiProcessTask("tool_bash")}, nil))

	// Without ACP evidence the native record is all there is.
	rtEqual(t, rtBackgroundCommandIDs(relay), []string{"kimi:bash-r5ae"})
}

func rtAgentDeadbeefTask() KimiBackgroundTask {
	return KimiBackgroundTask{
		IsAgent:          false,
		TaskID:           "agent-deadbeef",
		Description:      "Fix memory use",
		StartedAtMs:      1_000,
		ParentToolCallID: rtString("tool_agent"),
	}
}

func TestKimiNativeTasksEndWithTheHarnessProcess(t *testing.T) {
	for _, observation := range []core.RelayObservation{
		core.RelayObservationSessionRestarted{},
		core.RelayObservationClosing{},
		core.RelayObservationClosed{},
	} {
		temp := t.TempDir()
		relay := rtMust(openRelay(t, temp, session, "1.0.0"))
		relay.SetBackgroundWorkPolicy(BackgroundWorkPolicyKimiTasks)
		rtNoErr(relay.KimiBackgroundTasksChanged([]KimiBackgroundTask{rtAgentDeadbeefTask()}, nil))
		rtEqual(t, rtBackgroundCommandIDs(relay), []string{"kimi:agent-deadbeef"})
		rtMust(relay.RecordObservation(observation))
		state := relay.OperationalState()
		if len(state.BackgroundCommands) != 0 {
			t.Fatalf("%#v", state.BackgroundCommands)
		}
		rtEqual(t, state.BackgroundWorkKnown, rtBool(false))
	}
}

func TestKimiBackgroundAgentSurvivesItsParentPromptUntilNativeTermination(t *testing.T) {
	temp := t.TempDir()
	relay := rtMust(openRelay(t, temp, session, "1.0.0"))
	relay.SetBackgroundWorkPolicy(BackgroundWorkPolicyKimiTasks)
	rtMust(relay.RecordObservation(rtSessionConfigured()))
	submitRelay(relay, "parent-command", prompt("delegate this"))
	rtEqual(t, len(rtMust(relay.ClaimPendingCommands(true))), 1)

	rtMust(relay.RecordCommandCompleted("parent-command", rtPromptOutcome("end_turn")))

	unread := relay.OperationalState()
	rtEqual(t, unread.BackgroundWorkKnown, rtBool(false))
	if unread.IsQuiet() {
		t.Fatal("work the journal has not reported yet keeps the session busy")
	}

	rtNoErr(relay.KimiBackgroundTasksChanged([]KimiBackgroundTask{rtAgentDeadbeefTask()}, nil))
	running := relay.OperationalState()
	rtEqual(t, len(running.BackgroundCommands), 1)
	rtEqual(t, running.BackgroundWorkKnown, rtBool(true))
	if running.IsQuiet() {
		t.Fatal("native work keeps the session busy")
	}

	rtNoErr(relay.KimiBackgroundTasksChanged(nil, nil))
	terminated := relay.OperationalState()
	if len(terminated.BackgroundCommands) != 0 {
		t.Fatalf("%#v", terminated.BackgroundCommands)
	}
	rtEqual(t, terminated.BackgroundWorkKnown, rtBool(true))
	if !terminated.IsQuiet() {
		t.Fatal("terminated work leaves the session quiet")
	}
}

func TestKimiTrackerFailureRetainsWorkAndBlocksReplacement(t *testing.T) {
	temp := t.TempDir()
	relay := rtMust(openRelay(t, temp, session, "1.0.0"))
	relay.SetBackgroundWorkPolicy(BackgroundWorkPolicyKimiTasks)
	task := rtAgentDeadbeefTask()
	task.ParentToolCallID = nil
	rtNoErr(relay.KimiBackgroundTasksChanged([]KimiBackgroundTask{task}, nil))

	rtNoErr(relay.KimiBackgroundTasksUnavailable())

	state := relay.OperationalState()
	rtEqual(t, len(state.BackgroundCommands), 1)
	rtEqual(t, state.BackgroundWorkKnown, rtBool(false))
	if state.IsQuiet() {
		t.Fatal("unknown background work blocks replacement")
	}
}

// Hard-won: db2e99a5: sessions with a command left running were shown as idle on every surface.
func TestATerminalTheAgentLeftRunningIsBackgroundWorkOnceTheTurnEnds(t *testing.T) {
	temp := t.TempDir()
	relay := relayTestsClaudeRelay(t, temp)
	rtMust(relay.RecordSessionUpdate(toolCallUpdate()))
	rtNoErr(relay.AgentTerminalStarted(core.ActiveAgentTerminal{TerminalID: "terminal-1", Command: "cargo test", StartedAtMs: 4_000}))

	if commands := relay.OperationalState().BackgroundCommands; len(commands) != 0 {
		t.Fatalf("a terminal is the turn's own work while that turn is still open: %#v", commands)
	}

	result := cycleResult(t, "task-notification")
	rtNoErr(relay.ClaudeTurnResult(&result))

	// The command outlived the turn that started it.
	rtEqual(t, relay.OperationalState().BackgroundCommands, []core.BackgroundCommand{{
		ID:          "terminal:terminal-1",
		StartedAtMs: 4_000,
		Command:     "cargo test",
		CanStop:     true,
	}})

	rtNoErr(relay.AgentTerminalClosed("terminal-1"))
	if commands := relay.OperationalState().BackgroundCommands; len(commands) != 0 {
		t.Fatalf("the process exited, so there is nothing left running: %#v", commands)
	}
}

func TestAirTasksSurvivePromptBoundariesUntilTheTerminalUpdates(t *testing.T) {
	for _, outcome := range []string{"completed", "rejected", "interrupted"} {
		temp := t.TempDir()
		relay := relayTestsClaudeRelay(t, temp)
		rtMust(relay.RecordObservation(rtSessionConfigured()))
		submitRelay(relay, "review-prompt", prompt("start background reviews"))
		rtEqual(t, len(rtMust(relay.ClaimPendingCommands(true))), 1)
		rtMust(relay.RecordSessionUpdate(toolCallUpdate()))
		rtNoErr(relay.setAirTasks([]AirTaskFixture{
			airTask("design", "Design review"),
			airTask("refuter", "Refute findings"),
		}))
		var err error
		switch outcome {
		case "completed":
			_, err = relay.RecordCommandCompleted("review-prompt", rtPromptOutcome("end_turn"))
		case "rejected":
			_, err = relay.RecordCommandRejected("review-prompt", core.OutcomeReasonAdmissionRejected, "adapter failed")
		default:
			_, err = relay.RecordCommandInterrupted("review-prompt", core.OutcomeReasonRuntimeFailure, "cancelled")
		}
		rtNoErr(err)

		state := relay.OperationalState()
		if state.Execution != core.RelayExecutionStateIdle {
			t.Fatalf("%s: execution %s", outcome, state.Execution)
		}
		if state.HarnessTurn != nil {
			t.Fatal("no harness turn is open")
		}
		if state.ForegroundToolStartedAtMs != nil {
			t.Fatal("no tool is in the foreground")
		}
		rtEqual(t, len(state.BackgroundCommands), 2)
		if state.IsQuiet() {
			t.Fatal("background agents must prevent worker replacement")
		}

		// Terminal edges clear finished tasks while repeated announcements keep
		// the clock of a task that remains live.
		entry := relay.airTasks["4:root:design"]
		if entry == nil || entry.state.Kind != AirTaskStateKindBackground {
			t.Fatalf("expected background task, got %#v", entry)
		}
		entry.state.Background.StartedAtMs = 123
		rtNoErr(relay.setAirTasks([]AirTaskFixture{airTask("design", "Design cleanup")}))
		rtEqual(t, relay.OperationalState().BackgroundCommands, []core.BackgroundCommand{{
			ID:          "air:4:root:design",
			StartedAtMs: 123,
			Command:     "Design cleanup",
			CanStop:     false,
		}})
		rtNoErr(relay.setAirTasks(nil))
		if state := relay.OperationalState(); !state.IsQuiet() {
			t.Fatalf("%#v", state)
		}
	}
}

func TestBackgroundTaskStopTargetsAreLiveCapabilityCheckedAndNamespaced(t *testing.T) {
	temp := t.TempDir()
	relay := relayTestsClaudeRelay(t, temp)
	rtNoErr(relay.AgentTerminalStarted(core.ActiveAgentTerminal{TerminalID: "shared-id", Command: "cargo test", StartedAtMs: 10}))
	rtNoErr(relay.setAirTasks([]AirTaskFixture{airTask("shared-id", "Review tests")}))

	rtEqual(t, rtMust(relay.BackgroundTaskStopTarget("terminal:shared-id")), core.BackgroundTaskStopTarget(core.BackgroundTaskStopTargetHostedTerminal{TerminalID: "shared-id"}))
	if _, err := relay.BackgroundTaskStopTarget("air:4:root:shared-id"); err == nil {
		t.Fatal("Claude must not be stoppable until AIR grants the affordance")
	}

	rtNoErr(relay.AirTaskChanged("root", core.AirTaskUpdateChanged{TaskID: "shared-id", Description: nil, CanStop: rtBool(true)}))
	rtEqual(t, rtMust(relay.BackgroundTaskStopTarget("air:4:root:shared-id")), core.BackgroundTaskStopTarget(core.BackgroundTaskStopTargetAirAsyncTask{SessionID: "root", TaskID: "shared-id"}))
	stoppable := false
	for _, command := range relay.OperationalState().BackgroundCommands {
		stoppable = stoppable || (command.ID == "air:4:root:shared-id" && command.CanStop)
	}
	if !stoppable {
		t.Fatal("the granted task is listed as stoppable")
	}

	rtNoErr(relay.AirTaskChanged("root", core.AirTaskUpdateChanged{TaskID: "shared-id", Description: nil, CanStop: rtBool(false)}))
	if _, err := relay.BackgroundTaskStopTarget("air:4:root:shared-id"); err == nil {
		t.Fatal("a withdrawn affordance cannot be stopped")
	}
	rtNoErr(relay.AgentTerminalClosed("shared-id"))
	if _, err := relay.BackgroundTaskStopTarget("terminal:shared-id"); err == nil {
		t.Fatal("a stale UI id must never resolve after its task exits")
	}

	// A utility monitor is listed like any other background work, under
	// every policy, and resolves to its own stop target while it runs.
	rtMust(relay.registerMonitor("watcher", "watching the log"))
	listed := false
	for _, command := range relay.OperationalState().BackgroundCommands {
		if command.ID == "monitor:watcher" {
			listed = command.Command == "watching the log" && command.CanStop && command.StartedAtMs > 0
		}
	}
	if !listed {
		t.Fatalf("the monitor is not listed: %#v", relay.OperationalState().BackgroundCommands)
	}
	rtEqual(t, rtMust(relay.BackgroundTaskStopTarget("monitor:watcher")), core.BackgroundTaskStopTarget(core.BackgroundTaskStopTargetUtilMonitor{TaskID: "watcher"}))
	if !relay.cancelMonitor("watcher") {
		t.Fatal("the monitor was not running")
	}
	if _, err := relay.BackgroundTaskStopTarget("monitor:watcher"); err == nil {
		t.Fatal("a cancelled monitor cannot be stopped again")
	}
	relay.unregisterMonitor("watcher")
	if _, err := relay.BackgroundTaskStopTarget("monitor:watcher"); err == nil {
		t.Fatal("a stale UI id must never resolve after its monitor exits")
	}
}

// Hard-won: 460153f3: stopping a Claude task left an idle session marked Working with nothing running.
func TestARequestedStopAcknowledgementDoesNotOpenAHarnessTurn(t *testing.T) {
	temp := t.TempDir()
	relay := claudeRelayWithStoppableTask(t, temp)
	rtEqual(t, rtMust(relay.BackgroundTaskStopTarget("air:4:root:sleeper")), core.BackgroundTaskStopTarget(core.BackgroundTaskStopTargetAirAsyncTask{SessionID: "root", TaskID: "sleeper"}))

	rtMust(relay.RecordSessionUpdate(agentTextChunk(claudeStopAcknowledgement("Sleep 600"))))

	rtNoErr(relay.flushPendingTextChunk())
	state := relay.OperationalState()
	rtEqual(t, state.Execution, core.RelayExecutionStateIdle)
	if state.HarnessTurn != nil {
		t.Fatal("no model turn follows a user-requested stop, so nothing would settle one")
	}
	observed := observations(t, relay)
	acknowledged := false
	if len(observed) == 1 {
		if update, ok := observed[0].(core.RelayObservationSessionUpdate); ok {
			text, isText := agentChunkText(&update.Update)
			acknowledged = isText && text == claudeStopAcknowledgement("Sleep 600")
		}
	}
	if !acknowledged {
		t.Fatalf("the acknowledgement still enters the transcript: %#v", observed)
	}

	// Genuine work after the acknowledgement opens a turn as before.
	rtMust(relay.RecordSessionUpdate(toolCallUpdate()))
	state = relay.OperationalState()
	rtEqual(t, state.Execution, core.RelayExecutionStateRunning)
	if state.HarnessTurn == nil {
		t.Fatal("genuine work opens a turn")
	}
}

// Hard-won: review round 3: the adapter wraps the acknowledgement in a blockquote paragraph,
// so a stop requested on an idle session opened a harness turn that never settled.
func TestAnIdleStopAcknowledgementInTheAdaptersBlockquoteShapeOpensNoTurn(t *testing.T) {
	temp := t.TempDir()
	relay := claudeRelayWithStoppableTask(t, temp)
	rtMust(relay.BackgroundTaskStopTarget("air:4:root:sleeper"))
	// As recorded from claude-agent-acp: noticeTranscriptText through transcriptBlock.
	recorded := "\n\n> **Task stopped by user:** python3 -c \"import time; time.sleep(100020)\".\n\n"
	rtMust(relay.RecordSessionUpdate(agentTextChunk(recorded)))
	state := relay.OperationalState()
	rtEqual(t, state.Execution, core.RelayExecutionStateIdle)
	if state.HarnessTurn != nil {
		t.Fatal("no model cycle follows a requested stop, so no result would settle a turn")
	}
	// Without a pending stop the same text is ordinary agent output.
	other := relayTestsClaudeRelay(t, filepath.Join(temp, "other"))
	rtMust(other.RecordSessionUpdate(agentTextChunk(recorded)))
	if other.OperationalState().HarnessTurn == nil {
		t.Fatal("unrequested stop text is agent output")
	}
}

// Hard-won: 460153f3: Claude renamed tasks between the stop request and its stop acknowledgement.
func TestAStopAcknowledgementMatchesWhateverNameTheAdapterNowUses(t *testing.T) {
	temp := t.TempDir()
	relay := claudeRelayWithStoppableTask(t, temp)
	rtMust(relay.BackgroundTaskStopTarget("air:4:root:sleeper"))

	// A child with the same provider id must consume only its own pending stop.
	rtNoErr(relay.AirTaskChanged("child", core.AirTaskUpdateSpawned{TaskID: "sleeper", Description: "child sleeper", CanStop: true}))
	rtMust(relay.BackgroundTaskStopTarget("air:5:child:sleeper"))
	rtMust(relay.RecordObservation(core.RelayObservationNativeAgent{Event: core.NativeAgentEventUpdate{
		SessionID: "child",
		Update:    agentTextChunk(claudeStopAcknowledgement("child sleeper")),
	}}))
	if _, ok := relay.claudePendingStops["child"]; ok {
		t.Fatal("the child's stop was acknowledged")
	}
	if _, ok := relay.claudePendingStops["root"]; !ok {
		t.Fatal("the root's stop is still pending")
	}

	// The spawn said "Sleep 600"; later progress renamed it to the
	// command text, which is what the adapter quotes.
	rtMust(relay.RecordSessionUpdate(agentTextChunk(claudeStopAcknowledgement("sleep 900"))))

	state := relay.OperationalState()
	rtEqual(t, state.Execution, core.RelayExecutionStateIdle)
	if state.HarnessTurn != nil {
		t.Fatal("the acknowledgement opens no turn")
	}
	if len(relay.claudePendingStops) != 0 {
		t.Fatalf("%#v", relay.claudePendingStops)
	}
}

func TestAnUnrequestedStopTextStillOpensAHarnessTurn(t *testing.T) {
	temp := t.TempDir()
	relay := claudeRelayWithStoppableTask(t, temp)

	rtMust(relay.RecordSessionUpdate(agentTextChunk(claudeStopAcknowledgement("Sleep 600"))))

	assertChunkOpenedAHarnessTurn(t, relay)
}

func TestAFailedStopClearsItsAcknowledgement(t *testing.T) {
	temp := t.TempDir()
	relay := claudeRelayWithStoppableTask(t, temp)
	rtMust(relay.BackgroundTaskStopTarget("air:4:root:sleeper"))
	relay.ClaudeStopNotSent("root", "sleeper")

	rtMust(relay.RecordSessionUpdate(agentTextChunk(claudeStopAcknowledgement("Sleep 600"))))

	assertChunkOpenedAHarnessTurn(t, relay)
}

func TestStopAcknowledgementsClearOnRestart(t *testing.T) {
	temp := t.TempDir()
	relay := claudeRelayWithStoppableTask(t, temp)
	rtMust(relay.BackgroundTaskStopTarget("air:4:root:sleeper"))
	rtMust(relay.RecordObservation(core.RelayObservationSessionRestarted{}))
	if len(relay.claudePendingStops) != 0 {
		t.Fatalf("%#v", relay.claudePendingStops)
	}

	rtMust(relay.RecordSessionUpdate(agentTextChunk(claudeStopAcknowledgement("Sleep 600"))))

	rtNoErr(relay.flushPendingTextChunk())
	if relay.OperationalState().HarnessTurn == nil {
		t.Fatal("the chunk must open a turn")
	}
	observed := observations(t, relay)
	if len(observed) != 3 {
		t.Fatalf("%#v", observed)
	}
	_, restarted := observed[0].(core.RelayObservationSessionRestarted)
	_, started := observed[1].(core.RelayObservationHarnessTurnStarted)
	_, update := observed[2].(core.RelayObservationSessionUpdate)
	if !restarted || !started || !update {
		t.Fatalf("%#v", observed)
	}
}

func TestAirTasksAreProcessLocalAndClearOnTeardown(t *testing.T) {
	for _, observation := range []core.RelayObservation{
		core.RelayObservationSessionRestarted{},
		core.RelayObservationClosing{},
		core.RelayObservationClosed{},
	} {
		temp := t.TempDir()
		relay := relayTestsClaudeRelay(t, temp)
		rtNoErr(relay.setAirTasks([]AirTaskFixture{airTask("design", "Design review")}))
		rtMust(relay.RecordObservation(observation))
		if commands := relay.OperationalState().BackgroundCommands; len(commands) != 0 {
			t.Fatalf("%#v", commands)
		}
	}
	temp := t.TempDir()
	relay := relayTestsClaudeRelay(t, temp)
	rtNoErr(relay.setAirTasks([]AirTaskFixture{airTask("design", "Design review")}))
	rtNoErr(relay.retireHarnessProcessState())
	if commands := relay.OperationalState().BackgroundCommands; len(commands) != 0 {
		t.Fatalf("%#v", commands)
	}
	rtNoErr(relay.setAirTasks([]AirTaskFixture{airTask("design", "Design review")}))
	relay.Shutdown()
	relay = relayTestsClaudeRelay(t, temp)
	if commands := relay.OperationalState().BackgroundCommands; len(commands) != 0 {
		t.Fatalf("%#v", commands)
	}
}

func TestAirTasksAreAuthoritativeAndReplayDoesNotAnticipateATurn(t *testing.T) {
	for _, policy := range []HarnessTurnPolicy{HarnessTurnPolicyCodexAdapter, HarnessTurnPolicyClaudeAdapter} {
		temp := t.TempDir()
		relay := rtMust(openRelay(t, temp, session, "test"))
		relay.SetBackgroundWorkPolicy(BackgroundWorkPolicyAirTasks)
		rtMust(relay.RecordSessionUpdate(execCard("call-1", []string{"sleep", "600"}, nil)))
		if commands := relay.OperationalState().BackgroundCommands; len(commands) != 0 {
			t.Fatalf("%#v", commands)
		}
		relay.SetHarnessTurnPolicy(policy)
		rtMust(relay.RecordObservation(core.RelayObservationNativeAgent{Event: core.NativeAgentEventReplayBegin{}}))
		rtNoErr(relay.setAirTasks([]AirTaskFixture{airTask("historical", "old"), airTask("live", "server")}))
		rtNoErr(relay.AirTaskChanged("root", core.AirTaskUpdateFinished{TaskID: "historical", Settled: true, Failed: false}))
		rtMust(relay.RecordObservation(core.RelayObservationNativeAgent{Event: core.NativeAgentEventReplayCommit{}}))
		if relay.ActivityFacts().TurnImminent {
			t.Fatal("a replayed settle anticipates no turn")
		}
		rtEqual(t, len(relay.OperationalState().BackgroundCommands), 1)
		rtNoErr(relay.AirTaskChanged("root", core.AirTaskUpdateFinished{TaskID: "live", Settled: true, Failed: false}))
		rtEqual(t, relay.ActivityFacts().TurnImminent, policy == HarnessTurnPolicyClaudeAdapter)
		rtNoErr(relay.AirTaskChanged("root", core.AirTaskUpdateChanged{
			TaskID:      "live",
			Description: rtString("late progress"),
			CanStop:     rtBool(true),
		}))
		if commands := relay.OperationalState().BackgroundCommands; len(commands) != 0 {
			t.Fatalf("late progress cannot resurrect a terminal task: %#v", commands)
		}
	}
}

func TestCompletedCodexMcpExecuteCallsDoNotLeaveBackgroundWork(t *testing.T) {
	for _, partial := range []bool{false, true} {
		temp := t.TempDir()
		relay := rtMust(openRelay(t, temp, session, "1.0.0"))
		relay.SetBackgroundWorkPolicy(BackgroundWorkPolicyAirTasks)
		rtMust(relay.RecordObservation(rtSessionConfigured()))
		submitRelay(relay, "memory-prompt", prompt("remember the result"))
		rtEqual(t, len(rtMust(relay.ClaimPendingCommands(true))), 1)

		kind := schema.ToolKindExecute
		call := schema.ToolCall{
			ToolCallID: "history",
			Title:      "mcp.mj-memory.search_sessions",
			Kind:       &kind,
			RawInput:   json.RawMessage(`{"server":"mj-memory","tool":"search_sessions","arguments":{"query":"remember the result"}}`),
		}
		output := json.RawMessage(`{"result":{"content":[{"type":"text","text":"saved"}]},"error":null}`)
		if partial {
			inProgress := schema.ToolCallStatusInProgress
			call.Status = &inProgress
			rtMust(relay.RecordSessionUpdate(schema.SessionUpdate{Kind: schema.SessionUpdateKindToolCall, ToolCall: &call}))
			completed := schema.ToolCallStatusCompleted
			update := schema.ToolCallUpdate{ToolCallID: "history", Status: &completed, RawOutput: output}
			rtMust(relay.RecordSessionUpdate(schema.SessionUpdate{Kind: schema.SessionUpdateKindToolCallUpdate, ToolCallUpdate: &update}))
		} else {
			completed := schema.ToolCallStatusCompleted
			call.Status = &completed
			call.RawOutput = output
			rtMust(relay.RecordSessionUpdate(schema.SessionUpdate{Kind: schema.SessionUpdateKindToolCall, ToolCall: &call}))
		}
		if commands := relay.OperationalState().BackgroundCommands; len(commands) != 0 {
			t.Fatalf("%#v", commands)
		}
		rtMust(relay.RecordCommandCompleted("memory-prompt", rtPromptOutcome("end_turn")))
		if state := relay.OperationalState(); !state.IsQuiet() {
			t.Fatalf("%#v", state)
		}
	}
}

func TestPromptBoundariesClearStaleToolsButPreserveDetachedCommands(t *testing.T) {
	for _, outcome := range []string{"completed", "rejected", "interrupted"} {
		temp := t.TempDir()
		relay := rtMust(openRelay(t, temp, session, "1.0.0"))
		relay.SetBackgroundWorkPolicy(BackgroundWorkPolicyAirTasks)
		submitRelay(relay, "boundary-prompt", prompt("run work"))
		rtEqual(t, len(rtMust(relay.ClaimPendingCommands(true))), 1)
		rtMust(relay.RecordSessionUpdate(toolCallUpdate()))
		rtNoErr(relay.setAirTasks([]AirTaskFixture{airTask("detached", "sleep 600")}))
		if relay.OperationalState().ForegroundToolStartedAtMs == nil {
			t.Fatal("the pending tool is foreground work")
		}

		var err error
		switch outcome {
		case "completed":
			_, err = relay.RecordCommandCompleted("boundary-prompt", rtPromptOutcome("end_turn"))
		case "rejected":
			_, err = relay.RecordCommandRejected("boundary-prompt", core.OutcomeReasonAdmissionRejected, "adapter failed")
		default:
			_, err = relay.RecordCommandInterrupted("boundary-prompt", core.OutcomeReasonRuntimeFailure, "cancelled")
		}
		rtNoErr(err)

		state := relay.OperationalState()
		if state.ForegroundToolStartedAtMs != nil {
			t.Fatalf("%s: a stale tool is still foreground work", outcome)
		}
		if len(state.BackgroundCommands) != 1 {
			t.Fatalf("%s: %#v", outcome, state.BackgroundCommands)
		}
		rtNoErr(relay.setAirTasks(nil))
		if commands := relay.OperationalState().BackgroundCommands; len(commands) != 0 {
			t.Fatalf("%s: %#v", outcome, commands)
		}
	}
}

func TestAnUnsettledToolCallIsForegroundWorkEvenWithoutATurnMarker(t *testing.T) {
	temp := t.TempDir()
	relay := rtMust(openRelay(t, temp, session, "1.0.0"))
	rtMust(relay.RecordObservation(rtSessionConfigured()))

	rtMust(relay.RecordSessionUpdate(toolCallUpdate()))
	state := relay.OperationalState()
	if state.ForegroundToolStartedAtMs == nil {
		t.Fatal("a pending tool is positive foreground-work evidence")
	}
	if state.IsQuiet() {
		t.Fatal("a pending foreground tool blocks replacement")
	}

	exitCode := int64(0)
	rtMust(relay.RecordSessionUpdate(execCard("call-1", []string{"true"}, &exitCode)))
	state = relay.OperationalState()
	if state.ForegroundToolStartedAtMs != nil {
		t.Fatal("a settled tool no longer overrides background work")
	}
	if !state.IsQuiet() {
		t.Fatal("a settled foreground tool permits replacement")
	}
}

func TestSettledHarnessToolCannotReopenWhileAnOverlappingPromptRuns(t *testing.T) {
	temp := t.TempDir()
	relay := relayTestsClaudeRelay(t, temp)
	rtMust(relay.RecordSessionUpdate(toolCallUpdate()))
	submitRelay(relay, "overlap-prompt", prompt("continue"))
	rtMust(relay.RecordObservation(core.RelayObservationCommandStarted{CommandID: "overlap-prompt", StartedAtMs: 42}))
	inProgress := schema.ToolCallStatusInProgress
	rtMust(relay.RecordSessionUpdate(schema.SessionUpdate{
		Kind:     schema.SessionUpdateKindToolCall,
		ToolCall: &schema.ToolCall{ToolCallID: "prompt-tool", Title: "Build", Status: &inProgress},
	}))

	rtNoErr(relay.settleHarnessTurn(rtString("claude"), "end_turn"))
	rtMust(relay.RecordSessionUpdate(schema.SessionUpdate{
		Kind:           schema.SessionUpdateKindToolCallUpdate,
		ToolCallUpdate: &schema.ToolCallUpdate{ToolCallID: "call-1", Status: &inProgress},
	}))
	rtMust(relay.RecordSessionUpdate(toolCallUpdate()))
	state := relay.OperationalState()
	var ids []string
	for _, tool := range state.ToolsInFlight {
		ids = append(ids, tool.ToolCallID)
	}
	rtEqual(t, ids, []string{"prompt-tool"})
	rtEqual(t, state.ActivePrompt.CommandID, "overlap-prompt")
	rtEqual(t, len(rtMust(relay.ClaimPendingCommands(true))), 1)
	rtMust(relay.RecordCommandCompleted("overlap-prompt", rtPromptOutcome("end_turn")))
	rtMust(relay.RecordSessionUpdate(toolCallUpdate()))
	state = relay.OperationalState()
	if len(state.ToolsInFlight) != 0 {
		t.Fatalf("%#v", state.ToolsInFlight)
	}
	if state.HarnessTurn != nil {
		t.Fatal("retired cards cannot start a new cycle")
	}
}

func TestAntigravityAdoptsToolAnnouncedBeforeItsAutonomousTurn(t *testing.T) {
	temp := t.TempDir()
	relay := rtMust(openRelay(t, temp, session, "test"))
	relay.SetHarnessTurnPolicy(HarnessTurnPolicyAntigravity)
	rtMust(relay.RecordObservation(core.RelayObservationSessionOpened{
		NativeSessionID:               "agy",
		Resumed:                       false,
		NativeContinuityLost:          false,
		ReplacedUnusedNativeSessionID: nil,
	}))
	rtMust(relay.RecordSessionUpdate(toolCallUpdate()))
	if relay.snapshot.AutonomousHarnessTurn() != nil {
		t.Fatal("no autonomous turn is open yet")
	}
	rtEqual(t, len(relay.OperationalState().ToolsInFlight), 1)

	rtNoErr(relay.antigravityPreInvocation(rtString("agy"), nil))
	if relay.snapshot.AutonomousHarnessTurn() == nil {
		t.Fatal("the pre-invocation hook opens an autonomous turn")
	}
	rtNoErr(relay.settleHarnessTurn(rtString("antigravity"), "end_turn"))
	rtMust(relay.RecordSessionUpdate(toolCallUpdate()))
	if tools := relay.OperationalState().ToolsInFlight; len(tools) != 0 {
		t.Fatalf("%#v", tools)
	}
}

func TestRollingBackAToolJournalAppendLeavesTheLiveTrackerUntouched(t *testing.T) {
	temp := t.TempDir()
	relay := rtMust(openRelay(t, temp, session, "test"))
	relay.injectCommitWriteFault()
	if _, err := relay.RecordSessionUpdate(toolCallUpdate()); err == nil {
		t.Fatal("the injected append fault fails the update")
	}
	if !relay.ToolsInFlight().IsEmpty() {
		t.Fatal("a rolled-back update opens no tool")
	}
	rtMust(relay.RecordSessionUpdate(toolCallUpdate()))
	rtEqual(t, len(relay.ToolsInFlight().Snapshot()), 1)

	relay.injectCommitWriteFault()
	if _, err := relay.RecordObservation(core.RelayObservationSessionRestarted{}); err == nil {
		t.Fatal("the injected append fault fails the restart")
	}
	rtEqual(t, len(relay.ToolsInFlight().Snapshot()), 1)
	rtMust(relay.RecordObservation(core.RelayObservationSessionRestarted{}))
	if !relay.ToolsInFlight().IsEmpty() {
		t.Fatal("a committed restart retires the tool")
	}
}

func TestCompletedSubagentToolUpdateKeepsAParentPromptBusy(t *testing.T) {
	temp := t.TempDir()
	relay := rtMust(openRelay(t, temp, session, "1.0.0"))
	rtMust(relay.RecordObservation(rtSessionConfigured()))
	submitRelay(relay, "parent-prompt", prompt("keep working"))
	rtEqual(t, rtMust(relay.ClaimPendingCommands(true))[0].CommandID, "parent-prompt")

	completed := schema.ToolCallStatusCompleted
	subagent := schema.ToolCall{ToolCallID: "m4_csharp", Title: "Start subagent m4_csharp", Status: &completed}
	rtMust(relay.RecordSessionUpdate(schema.SessionUpdate{Kind: schema.SessionUpdateKindToolCall, ToolCall: &subagent}))

	state := relay.OperationalState()
	if state.ActivePrompt == nil || state.ActivePrompt.CommandID != "parent-prompt" {
		t.Fatalf("unexpected active prompt %#v", state.ActivePrompt)
	}
	if state.HarnessTurn != nil {
		t.Fatal("a prompt owns the turn")
	}
	if state.IsQuiet() {
		t.Fatal("the parent prompt is still in flight")
	}

	rtMust(relay.RecordCommandCompleted("parent-prompt", rtPromptOutcome("end_turn")))
	state = relay.OperationalState()
	if state.ActivePrompt != nil {
		t.Fatal("the prompt finished")
	}
	if state.HarnessTurn != nil {
		t.Fatal("no harness turn is open")
	}
	if !state.IsQuiet() {
		t.Fatal("prompt completion releases the busy guard")
	}
}

func TestARestartForgetsTheCommandsThePreviousHarnessLeftRunning(t *testing.T) {
	temp := t.TempDir()
	relay := rtMust(openRelay(t, temp, session, "1.0.0"))
	relay.SetBackgroundWorkPolicy(BackgroundWorkPolicyAirTasks)
	rtNoErr(relay.setAirTasks([]AirTaskFixture{airTask("call-1", "sleep 600")}))
	rtEqual(t, len(relay.OperationalState().BackgroundCommands), 1)

	rtMust(relay.RecordObservation(core.RelayObservationSessionRestarted{}))

	if commands := relay.OperationalState().BackgroundCommands; len(commands) != 0 {
		t.Fatalf("the harness that owned those processes is gone: %#v", commands)
	}
}

func TestAnInFlightPromptBlocksCheckpointBarrierAdmission(t *testing.T) {
	temp := t.TempDir()
	relay := rtMust(openRelay(t, temp, session, "1.0.0"))
	submitRelay(relay, "stuck-prompt", prompt("keep running"))
	claimedPrompt := rtMust(relay.ClaimPendingCommands(true))
	rtEqual(t, len(claimedPrompt), 1)
	rtEqual(t, claimedPrompt[0].CommandID, "stuck-prompt")

	submitRelay(relay, "barrier-command", core.RelayCommandBeginCheckpoint{Reason: nil})
	if claimed := rtMust(relay.ClaimPendingCommands(true)); len(claimed) != 0 {
		t.Fatalf("a live ACP turn must keep the checkpoint barrier queued: %#v", claimed)
	}

	rtMust(relay.RecordCommandInterrupted("stuck-prompt", core.OutcomeReasonRuntimeFailure, "worker restarted"))
	claimed := rtMust(relay.ClaimPendingCommands(true))
	rtEqual(t, len(claimed), 1)
	rtEqual(t, claimed[0].CommandID, "barrier-command")
}

func TestRetiredCancelRejectsNewRequestsAndKeepsOldReceipts(t *testing.T) {
	root := t.TempDir()
	relay := rtMust(openRelay(t, root, session, "test"))
	submitRelay(relay, "active-prompt", prompt("working"))
	rtMust(relay.ClaimPendingCommands(true))
	before := relay.LatestOrdinal()
	rtRefused(t, relay, "new-cancel", core.RelayCommandCancel{})
	rtEqual(t, relay.LatestOrdinal(), before)
	rtNoClaims(t, relay)

	// An older worker accepted this command but never sent it.
	journalTestAppend(t, relay, "old-cancel", core.RelayObservationCommandQueued{
		CommandID: "old-cancel", Command: core.RelayCommandCancel{}, CreatedAtMs: 1,
	})
	accepted := relay.LatestOrdinal()
	relay.Shutdown()
	relay = rtMust(openRelay(t, root, session, "test"))
	receipt := relay.snapshot.HandledCommands["old-cancel"]
	if receipt.TerminalOrdinal == nil || receipt.Failure == nil {
		t.Fatalf("outstanding legacy cancel was not interrupted: %#v", receipt)
	}
	if !journalTestAnyEvent(relay, func(observation core.RelayObservation) bool {
		obs, ok := observation.(core.RelayObservationCommandInterrupted)
		return ok && obs.CommandID == "old-cancel" && obs.Reason != nil && *obs.Reason == core.OutcomeReasonWorkerRestarted &&
			obs.Words != nil && strings.Contains(obs.Words.English(), "retired cancel")
	}) {
		t.Fatal("restart did not identify the retired cancel")
	}
	rtEqual(t, submitRelay(relay, "old-cancel", core.RelayCommandCancel{}), accepted)
	rtNoClaims(t, relay)
}

func TestSteerDispatchesWhileThePromptItTargetsIsInFlight(t *testing.T) {
	temp := t.TempDir()
	relay := rtMust(openRelay(t, temp, session, "1.0.0"))
	submitRelay(relay, "running-prompt", prompt("keep running"))
	claimedPrompt := rtMust(relay.ClaimPendingCommands(true))
	rtEqual(t, len(claimedPrompt), 1)
	rtEqual(t, claimedPrompt[0].CommandID, "running-prompt")

	submitRelay(relay, "queued-correction", prompt("change direction"))
	submitRelay(relay, "steer-command", core.RelayCommandSteer{ActivePromptID: "running-prompt", QueuedPromptID: "queued-correction"})
	steer := rtMust(relay.ClaimPendingCommands(true))
	rtEqual(t, len(steer), 1)
	rtEqual(t, steer[0].CommandID, "steer-command")
	if _, ok := steer[0].Command.(core.RelayCommandSteer); !ok {
		t.Fatalf("%#v", steer[0].Command)
	}
	steering := steer[0].SteeringPrompt
	if steering == nil {
		t.Fatal("steer carries the queued prompt head")
	}
	rtEqual(t, steering.QueuedCommandID, "queued-correction")
	rtEqual(t, steering.Prompt, []schema.ContentBlock{{Kind: schema.ContentBlockKindText, Text: &schema.TextContent{Text: "change direction"}}})

	rtMust(relay.RecordCommandCompleted("steer-command", core.RelayCommandOutcomeSteered{QueuedCommandID: "queued-correction"}))
	state := relay.OperationalState()
	rtEqual(t, state.Execution, core.RelayExecutionStateRunning)
	rtEqual(t, state.ActivePrompt.CommandID, "running-prompt")
	if len(state.QueuedPrompts) != 0 {
		t.Fatalf("%#v", state.QueuedPrompts)
	}

	materialized := rtProjectSession(relay)
	if _, ok := materialized.Execution.(core.MaterializedExecutionStateRunning); !ok {
		t.Fatalf("%#v", materialized.Execution)
	}
	if len(materialized.QueuedPrompts) != 0 {
		t.Fatalf("%#v", materialized.QueuedPrompts)
	}
	users := 0
	for _, item := range materialized.Transcript {
		if _, ok := item.Body.(core.TranscriptBodyUser); ok {
			users++
		}
	}
	rtEqual(t, users, 2)
}

func TestCancelTurnBypassesAPendingCheckpointWithoutSteeringTheQueue(t *testing.T) {
	temp := t.TempDir()
	relay := rtMust(openRelay(t, temp, session, "1.0.0"))
	submitRelay(relay, "active-prompt", prompt("keep running"))
	rtEqual(t, rtMust(relay.ClaimPendingCommands(true))[0].CommandID, "active-prompt")
	submitRelay(relay, "queued-prompt", prompt("leave queued"))
	submitRelay(relay, "steer-first", core.RelayCommandSteer{ActivePromptID: "active-prompt", QueuedPromptID: "queued-prompt"})
	rtEqual(t, rtMust(relay.ClaimPendingCommands(true))[0].CommandID, "steer-first")
	state := relay.OperationalState()
	if wait := state.RoutineCheckpointWait(core.HarnessKindAntigravity); wait != (core.CheckpointWaitSteeringSettling{}) {
		t.Fatalf("routine checkpoint wait = %#v", wait)
	}
	submitRelay(relay, "pending-checkpoint", core.RelayCommandBeginCheckpoint{
		Reason:                     nil,
		PreservesUncertainSteering: false,
	})
	submitRelay(relay, "cancel-turn", core.RelayCommandCancelTurn{})

	claimed := rtMust(relay.ClaimPendingCommands(true))
	rtEqual(t, len(claimed), 1)
	rtEqual(t, claimed[0].CommandID, "cancel-turn")
	if _, ok := claimed[0].Command.(core.RelayCommandCancelTurn); !ok {
		t.Fatalf("%#v", claimed[0].Command)
	}
	if claimed[0].SteeringPrompt != nil {
		t.Fatal("cancel turn steers nothing")
	}
	rtEqual(t, queuedCommandIDs(relay), []string{"queued-prompt"})

	rtMust(relay.RecordCommandCompleted("cancel-turn", core.RelayCommandOutcomeCancelled{}))
	state = relay.OperationalState()
	rtEqual(t, state.ActivePrompt.CommandID, "active-prompt")
	if state.HarnessTurn != nil {
		t.Fatal("no harness turn is open")
	}
	rtEqual(t, queuedCommandIDs(relay), []string{"queued-prompt"})
	if state.CheckpointBarrier != nil {
		t.Fatal("the checkpoint is still pending")
	}
	rtMust(relay.RecordCommandCompleted("steer-first", core.RelayCommandOutcomeSteeringReturned{QueuedCommandID: "queued-prompt"}))
	rtMust(relay.RecordCommandCompleted("active-prompt", core.RelayCommandOutcomePrompt{
		WorkFacts:  nil,
		Diagnostic: nil,
		StopReason: "cancelled",
		Usage:      nil,
	}))
	claimed = rtMust(relay.ClaimPendingCommands(true))
	rtEqual(t, len(claimed), 1)
	rtEqual(t, claimed[0].CommandID, "pending-checkpoint")
	rtMust(relay.RecordCheckpointReady("pending-checkpoint"))
	rtEqual(t, queuedCommandIDs(relay), []string{"queued-prompt"})
}

func TestCancelTurnBypassesAPendingCheckpointForAnAutonomousTurn(t *testing.T) {
	temp := t.TempDir()
	relay := relayTestsClaudeRelay(t, temp)
	rtMust(relay.RecordSessionUpdate(toolCallUpdate()))
	if relay.OperationalState().HarnessTurn == nil {
		t.Fatal("output opens a turn")
	}
	submitRelay(relay, "pending-checkpoint", core.RelayCommandBeginCheckpoint{Reason: nil})
	submitRelay(relay, "queued-prompt", prompt("leave queued"))
	submitRelay(relay, "cancel-turn", core.RelayCommandCancelTurn{})

	claimed := rtMust(relay.ClaimPendingCommands(true))
	rtEqual(t, len(claimed), 1)
	rtEqual(t, claimed[0].CommandID, "cancel-turn")
	if claimed[0].SteeringPrompt != nil {
		t.Fatal("cancel turn steers nothing")
	}
	rtEqual(t, queuedCommandIDs(relay), []string{"queued-prompt"})

	rtMust(relay.RecordCommandCompleted("cancel-turn", core.RelayCommandOutcomeCancelled{}))
	if relay.OperationalState().HarnessTurn == nil {
		t.Fatal("the turn waits for its result")
	}
	rtEqual(t, queuedCommandIDs(relay), []string{"queued-prompt"})

	result := cycleResult(t, "task-notification")
	rtNoErr(relay.ClaudeTurnResult(&result))
	claimed = rtMust(relay.ClaimPendingCommands(true))
	rtEqual(t, len(claimed), 1)
	rtEqual(t, claimed[0].CommandID, "pending-checkpoint")
	rtEqual(t, queuedCommandIDs(relay), []string{"queued-prompt"})
}

func TestCancelTurnNeverBypassesAnAdmittedCheckpoint(t *testing.T) {
	temp := t.TempDir()
	relay := rtMust(openRelay(t, temp, session, "1.0.0"))
	submitRelay(relay, "admitted-checkpoint", core.RelayCommandBeginCheckpoint{Reason: nil})
	rtEqual(t, rtMust(relay.ClaimPendingCommands(true))[0].CommandID, "admitted-checkpoint")
	rtMust(relay.RecordCheckpointReady("admitted-checkpoint"))
	before := relay.OperationalState()
	_, refusal, err := relay.submitCommand("cancel-turn", core.RelayCommandCancelTurn{})
	rtNoErr(err)
	if refusal == nil {
		t.Fatal("late cancellation must leave the checkpoint cursor intact")
	}
	rtEqual(t, refusal.Code, core.RelayErrorCodeInvalidState)
	rtNoClaims(t, relay)
	rtEqual(t, relay.OperationalState(), before)
	if _, ok := relay.snapshot.Dispatches["cancel-turn"]; ok {
		t.Fatal("the refused cancel was dispatched")
	}
}

func TestConfigAcceptedDuringAPromptWaitsWhileCancelBypassesIt(t *testing.T) {
	temp := t.TempDir()
	relay := rtMust(openRelay(t, temp, session, "1.0.0"))
	submitRelay(relay, "active-prompt", prompt("keep running"))
	rtEqual(t, rtMust(relay.ClaimPendingCommands(true))[0].CommandID, "active-prompt")

	submitRelay(relay, "config-after-prompt", setConfig("model", "later"))
	submitRelay(relay, "cancel-after-config", core.RelayCommandCancelTurn{})

	cancel := rtMust(relay.ClaimPendingCommands(true))
	rtEqual(t, len(cancel), 1)
	rtEqual(t, cancel[0].CommandID, "cancel-after-config")
	if _, ok := cancel[0].Command.(core.RelayCommandCancelTurn); !ok {
		t.Fatalf("%#v", cancel[0].Command)
	}
	if cancel[0].SteeringPrompt != nil {
		t.Fatal("a configuration change is not a steer")
	}
	rtMust(relay.RecordCommandCompleted("cancel-after-config", core.RelayCommandOutcomeCancelled{}))
	rtNoClaims(t, relay)

	rtMust(relay.RecordCommandCompleted("active-prompt", rtPromptOutcome("cancelled")))
	config := rtMust(relay.ClaimPendingCommands(true))
	rtEqual(t, len(config), 1)
	rtEqual(t, config[0].CommandID, "config-after-prompt")
}

func TestConfigAcceptedBeforeAPromptKeepsAcceptanceOrder(t *testing.T) {
	temp := t.TempDir()
	relay := rtMust(openRelay(t, temp, session, "1.0.0"))
	submitRelay(relay, "config-first", setConfig("model", "first"))
	submitRelay(relay, "prompt-second", prompt("then run"))

	// Queue entries run one at a time, so the prompt waits for the
	// configuration change accepted before it.
	config := rtMust(relay.ClaimPendingCommands(true))
	rtEqual(t, len(config), 1)
	rtEqual(t, config[0].CommandID, "config-first")
	rtNoClaims(t, relay)

	rtMust(relay.RecordCommandCompleted("config-first", core.RelayCommandOutcomeConfigured{}))
	claimed := rtMust(relay.ClaimPendingCommands(true))
	rtEqual(t, len(claimed), 1)
	rtEqual(t, claimed[0].CommandID, "prompt-second")
}

func TestConfigQueuedBehindAPromptAppliesInQueueOrder(t *testing.T) {
	temp := t.TempDir()
	relay := rtMust(openRelay(t, temp, session, "1.0.0"))
	submitRelay(relay, "prompt-one", prompt("one"))
	rtEqual(t, rtMust(relay.ClaimPendingCommands(true))[0].CommandID, "prompt-one")

	submitRelay(relay, "prompt-two", prompt("two"))
	submitRelay(relay, "config-third", setConfig("model", "sonnet"))
	submitRelay(relay, "prompt-four", prompt("four"))
	rtEqual(t, queuedCommandIDs(relay), []string{"prompt-two", "config-third", "prompt-four"})
	rtNoClaims(t, relay)

	finishPrompt(relay, "prompt-one")
	rtEqual(t, rtMust(relay.ClaimPendingCommands(true))[0].CommandID, "prompt-two")
	finishPrompt(relay, "prompt-two")

	config := rtMust(relay.ClaimPendingCommands(true))
	rtEqual(t, len(config), 1)
	rtEqual(t, config[0].CommandID, "config-third")
	if _, ok := config[0].Command.(core.RelayCommandSetConfig); !ok {
		t.Fatalf("%#v", config[0].Command)
	}
	// A configuration change applies between turns, so the relay stays
	// idle and the prompt behind it waits for the change to finish.
	rtEqual(t, relay.OperationalState().Execution, core.RelayExecutionStateIdle)
	rtNoClaims(t, relay)

	completeAppliedConfig(t, relay, "config-third", "model", "sonnet")
	model, ok := relay.OperationalState().Config["model"]
	if !ok || model != "sonnet" {
		t.Fatalf("model is %q (%v)", model, ok)
	}
	rtEqual(t, rtMust(relay.ClaimPendingCommands(true))[0].CommandID, "prompt-four")
}

func TestRemovingAQueuedConfigStopsItFromDispatching(t *testing.T) {
	temp := t.TempDir()
	relay := rtMust(openRelay(t, temp, session, "1.0.0"))
	submitRelay(relay, "active-prompt", prompt("running"))
	rtEqual(t, rtMust(relay.ClaimPendingCommands(true))[0].CommandID, "active-prompt")
	submitRelay(relay, "config-queued", setConfig("effort", "high"))
	submitRelay(relay, "remove-config", core.RelayCommandRemoveQueuedPrompt{QueuedCommandID: "config-queued"})

	if ids := queuedCommandIDs(relay); len(ids) != 0 {
		t.Fatalf("%v", ids)
	}
	if _, ok := relay.snapshot.Dispatches["config-queued"]; ok {
		t.Fatal("the removed configuration is no longer dispatched")
	}
	if relay.snapshot.HandledCommands["config-queued"].TerminalOrdinal == nil {
		t.Fatal("the removed configuration is terminal")
	}

	finishPrompt(relay, "active-prompt")
	rtNoClaims(t, relay)
	if config := relay.OperationalState().Config; len(config) != 0 {
		t.Fatalf("%#v", config)
	}
}

func TestClearingTheQueueDropsQueuedConfigurationChanges(t *testing.T) {
	temp := t.TempDir()
	relay := rtMust(openRelay(t, temp, session, "1.0.0"))
	submitRelay(relay, "active-prompt", prompt("running"))
	rtEqual(t, rtMust(relay.ClaimPendingCommands(true))[0].CommandID, "active-prompt")
	submitRelay(relay, "queued-prompt", prompt("later"))
	submitRelay(relay, "queued-config", setConfig("model", "later"))

	submitRelay(relay, "clear-queue", core.RelayCommandClearQueuedPrompts{})
	if ids := queuedCommandIDs(relay); len(ids) != 0 {
		t.Fatalf("%v", ids)
	}

	finishPrompt(relay, "active-prompt")
	rtNoClaims(t, relay)
}

func TestCloseRequiresExactCheckpointCutAndSurvivesControllerDisconnect(t *testing.T) {
	temp := t.TempDir()
	relay := rtMust(openRelay(t, temp, session, "1.0.0"))
	staleCut := readyCheckpoint(relay, "stale-close-barrier")
	// Output that changes no work waits behind the cut; drift comes from
	// something that ended that hold, such as the agent starting work.
	rtNoErr(relay.EndCheckpointHold())
	rtMust(relay.RecordObservation(core.RelayObservationWarning{Message: "post-cut drift"}))
	rejected := relay.Handle(relayRequest("reject-stale-close", core.RelayRequestSubmit{
		CommandID: "stale-close-command",
		Command:   core.RelayCommandClose{BarrierCommandID: "stale-close-barrier", Expected: staleCut},
	}))
	rtInvalidState(t, rejected)
	rtMust2(relay.CancelCheckpointBarrierOnDisconnect("stale-close-barrier"))

	exactCut := readyCheckpoint(relay, "exact-close-barrier")
	accepted := submitRelay(relay, "exact-close-command", core.RelayCommandClose{BarrierCommandID: "exact-close-barrier", Expected: exactCut})
	if accepted <= exactCut.Ordinal {
		t.Fatalf("close accepted at %d, not after the cut %d", accepted, exactCut.Ordinal)
	}
	rtEqual(t, relay.OperationalState().Execution, core.RelayExecutionStateClosing)
	later := relay.Handle(relayRequest("post-close-command", core.RelayRequestSubmit{
		CommandID: "post-close-prompt",
		Command:   prompt("must not run"),
	}))
	rtInvalidState(t, later)

	if _, cancelled := rtMust2(relay.CancelCheckpointBarrierOnDisconnect("exact-close-barrier")); !cancelled {
		t.Fatal("the disconnect releases the barrier under an accepted close")
	}
	closing := rtMust(relay.ClaimPendingCommands(true))
	rtEqual(t, len(closing), 1)
	rtEqual(t, closing[0].CommandID, "exact-close-command")
	if _, ok := closing[0].Command.(core.RelayCommandClose); !ok {
		t.Fatalf("%#v", closing[0].Command)
	}
}

func TestExactCloseAllowsCheckpointCompletionBeforeCloseDispatch(t *testing.T) {
	temp := t.TempDir()
	relay := rtMust(openRelay(t, temp, session, "1.0.0"))
	expected := readyCheckpoint(relay, "normal-close-barrier")
	submitRelay(relay, "normal-close-command", core.RelayCommandClose{BarrierCommandID: "normal-close-barrier", Expected: expected})
	submitRelay(relay, "normal-close-complete", core.RelayCommandCompleteCheckpoint{BarrierCommandID: "normal-close-barrier"})

	closing := rtMust(relay.ClaimPendingCommands(true))
	rtEqual(t, len(closing), 1)
	rtEqual(t, closing[0].CommandID, "normal-close-command")
	if _, ok := closing[0].Command.(core.RelayCommandClose); !ok {
		t.Fatalf("%#v", closing[0].Command)
	}
}

func TestCredentialRequestsCannotEnterDurableRelayState(t *testing.T) {
	temp := t.TempDir()
	relay := rtMust(openRelay(t, temp, session, "1.0.0"))

	for _, request := range []struct {
		id      string
		request core.RelayRequest
	}{
		{"cpu-usage", core.RelayRequestCpuUsage{}},
		{"credential-state", core.RelayRequestCredentialState{}},
		{"read-credentials", core.RelayRequestReadCredentials{}},
		{"install-credentials", core.RelayRequestInstallCredentials{Data: "e30="}},
	} {
		response := relay.Handle(relayRequest(request.id, request.request))
		failure, ok := response.Body.(core.RelayResponseBodyError)
		if !ok || failure.Error.Code != core.RelayErrorCodeInvalidState || failure.Error.Retryable {
			t.Fatalf("%s: %#v", request.id, response.Body)
		}
	}

	rtEqual(t, relay.LatestOrdinal(), uint64(0))
	if events := rtMust(relay.EventsAfter(0, core.RelayEventGenesisDigest)); len(events) != 0 {
		t.Fatalf("%#v", events)
	}
	persisted := string(rtMust(os.ReadFile(filepath.Join(temp, core.RelayStateFile))))
	if strings.Contains(persisted, "e30=") {
		t.Fatal("credential data reached the relay state")
	}
	if len(relay.snapshot.HandledCommands) != 0 {
		t.Fatalf("%#v", relay.snapshot.HandledCommands)
	}
}

func TestGoalControlsBypassWorkAndCheckpointsWithoutConsumingPrompts(t *testing.T) {
	for _, autonomous := range []bool{false, true} {
		temp := t.TempDir()
		var relay *DurableRelay
		if autonomous {
			relay = relayTestsClaudeRelay(t, temp)
		} else {
			relay = rtMust(openRelay(t, temp, session, "1.0.0"))
		}
		if autonomous {
			rtMust(relay.RecordSessionUpdate(toolCallUpdate()))
		} else {
			submitRelay(relay, "active-work", prompt("keep running"))
			rtMust(relay.ClaimPendingCommands(true))
		}
		submitRelay(relay, "checkpoint", core.RelayCommandBeginCheckpoint{Reason: nil})
		submitRelay(relay, "queued-work", prompt("leave queued"))
		for _, action := range core.GoalControlActionAll {
			commandID := "goal-" + action.AsStr()
			submitRelay(relay, commandID, core.RelayCommandGoalControl{Action: action})
			claimed := rtMust(relay.ClaimPendingCommands(true))
			rtEqual(t, len(claimed), 1)
			rtEqual(t, claimed[0].CommandID, commandID)
			if claimed[0].SteeringPrompt != nil {
				t.Fatal("a goal control steers nothing")
			}
			// Leave resume outstanding while sending subsequent clear.
			if action != core.GoalControlActionResume {
				rtMust(relay.RecordCommandCompleted(commandID, core.RelayCommandOutcomeGoalControlled{}))
			}
		}
		rtEqual(t, queuedCommandIDs(relay), []string{"queued-work"})
		if relay.OperationalState().CheckpointBarrier != nil {
			t.Fatal("the checkpoint is still pending")
		}
		rtEqual(t, relay.OperationalState().HarnessTurn != nil, autonomous)
		rtEqual(t, relay.OperationalState().ActivePrompt != nil, !autonomous)
		events := rtMust(relay.EventsAfter(0, core.RelayEventGenesisDigest))
		projection := core.MaterializedSessionEmpty(session)
		for index := range events {
			projected := rtMust(transcript.ProjectRelayEvent(&projection, &events[index]))
			rtNoErr(transcript.ApplyCommittedProjectionEvent(&projection, &events[index], projected.Mutation))
		}
		relay.Shutdown()
		relay = rtMust(openRelayForCheckpoint(t, temp, session, "1.0.0"))
		expected := []string{"queued-work"}
		if !autonomous {
			expected = []string{core.RestartContinuationID("active-work"), "queued-work"}
		}
		rtEqual(t, queuedCommandIDs(relay), expected)
		replay := rtMust(relay.EventsAfter(0, core.RelayEventGenesisDigest))
		if len(replay) < len(events) {
			t.Fatalf("the replay lost events: %d of %d", len(replay), len(events))
		}
		rtEqual(t, replay[:len(events)], events)
		if _, ok := relay.snapshot.Dispatches["goal-resume"]; ok {
			t.Fatal("the outstanding resume is not dispatched after a restart")
		}
		if relay.snapshot.HandledCommands["goal-resume"].Failure == nil {
			t.Fatal("the outstanding resume failed")
		}
	}
}

func TestContinuationExpectationIsProcessLocalAndClearsWhenAHarnessTurnOpens(t *testing.T) {
	temp := t.TempDir()
	relay := rtMust(openRelay(t, temp, session, "1.0.0"))
	generation := relay.TurnContext().Generation()
	rtNoErr(relay.ExpectContinuation(1_234, "waiting for work", generation))
	state := relay.OperationalState()
	activity := state.ActivityState()
	if activity.Kind != core.ActivityStateExpecting || activity.SinceMs == nil || *activity.SinceMs != 1_234 {
		t.Fatalf("expected an expectation since 1234, got %#v", activity)
	}
	rtEqual(t, relay.ActivityFacts(), state.Facts())
	relay.Shutdown()
	relay = rtMust(openRelay(t, temp, session, "1.0.0"))
	if relay.ActivityFacts().ExpectedContinuation != nil {
		t.Fatal("the expectation is process-local")
	}
	rtMust(relay.RecordObservation(core.RelayObservationHarnessTurnStarted{StartedAtMs: 2_000}))
	if relay.ActivityFacts().ExpectedContinuation != nil {
		t.Fatal("a harness turn answers the expectation")
	}
	rtMust(relay.RecordObservation(core.RelayObservationHarnessTurnSettled{Autonomous: nil, Origin: nil, PromptInFlight: false}))
	if relay.ActivityFacts().ExpectedContinuation != nil {
		t.Fatal("a settled turn does not restore the expectation")
	}
}

// Hard-won: d045ad87e: an older question was reused as an unanswered new turn's reply.
func TestNewPromptInvalidatesACompletedTurnVerdictAndResetsItsEvidence(t *testing.T) {
	temp := t.TempDir()
	relay := rtMust(openRelay(t, temp, session, "1.0.0"))
	setVerdictHarness(t, relay, core.HarnessKindClaude)
	submitRelay(relay, "prior-prompt", prompt("Explain the options"))
	rtMust(relay.ClaimPendingCommands(true))
	rtMust(relay.RecordSessionUpdate(rtSessionUpdateJSON(`{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"Should I stop at option 1?"}}`)))
	rtMust(relay.RecordCommandCompleted("prior-prompt", rtPromptOutcome("EndTurn")))
	oldGeneration := relay.TurnContext().Generation()
	rtNoErr(relay.ExpectContinuation(1_234, "", oldGeneration))
	submitRelay(relay, "new-prompt", prompt("new instructions"))
	rtEqual(t, len(rtMust(relay.ClaimPendingCommands(true))), 1)
	if relay.ActivityFacts().ExpectedContinuation != nil {
		t.Fatal("a new prompt answers the expectation")
	}
	facts := relay.ActivityFacts()
	evidence := relay.TurnContext().Evidence(core.HarnessKindClaude, core.TurnPhaseRunning, &facts, 2_000)
	rtEqual(t, evidence.UserPromptTail, "new instructions")
	rtMust(relay.RecordCommandCompleted("new-prompt", rtPromptOutcome("EndTurn")))
	rtNoErr(relay.preparePendingAssessment())
	pending, ok := relay.PendingRepliedVerdict()
	if !ok {
		t.Fatal("the finished turn is classified")
	}
	assessment := pending.Evidence
	if assessment.AssistantTextTail != "" {
		t.Fatalf("the new turn has no reply, got %q", assessment.AssistantTextTail)
	}
	asked := false
	for _, message := range assessment.Authorization.Messages {
		asked = asked || message.Text == "Should I stop at option 1?"
	}
	if !asked {
		t.Fatal("the older question stays in authorization history")
	}
	messages := assessment.Authorization.Messages
	rtEqual(t, messages[len(messages)-1].Role, "user")
	// A restart must retain the empty current reply rather than reconstructing
	// it from the older question in authorization history.
	relay.Shutdown()
	relay = rtMust(openRelay(t, temp, session, "1.0.0"))
	rtEqual(t, relay.OperationalState().Assessment.Evidence, &assessment)
	rtNoErr(relay.ExpectContinuation(3_000, "", oldGeneration))
	if relay.ActivityFacts().ExpectedContinuation != nil {
		t.Fatal("a stale generation sets no expectation")
	}
}

func TestFinishedTurnQueuesOnlyOneRepliedClassification(t *testing.T) {
	temp := t.TempDir()
	relay := rtMust(openRelay(t, temp, session, "1.0.0"))
	setVerdictHarness(t, relay, core.HarnessKindClaude)
	submitRelay(relay, "prompt-1", prompt("instructions"))
	rtMust(relay.ClaimPendingCommands(true))
	if _, ok := relay.PendingRepliedVerdict(); ok {
		t.Fatal("a running turn has no replied verdict")
	}
	rtMust(relay.RecordCommandCompleted("prompt-1", rtPromptOutcome("EndTurn")))
	rtNoErr(relay.preparePendingAssessment())
	pending, ok := relay.PendingRepliedVerdict()
	if !ok {
		t.Fatal("the finished turn is classified")
	}
	rtEqual(t, pending.Evidence.Phase, core.TurnPhaseReplied)
	rtEqual(t, pending.Evidence.UserPromptTail, "instructions")
	if _, ok := relay.PendingRepliedVerdict(); ok {
		t.Fatal("the classification is queued once")
	}
}

func TestConfigurationNoticeIsRecordedOnlyAfterConfirmedCompletion(t *testing.T) {
	temp := t.TempDir()
	relay := rtMust(openRelay(t, temp, session, "1.0.0"))
	submitRelay(relay, "change-model", core.RelayCommandSetConfig{Key: "model", Value: "new-model"})
	rtMust(relay.ClaimPendingCommands(true))
	// What the worker journals ahead of the completion: the applied value
	// and the catalogue the reply carried.
	runtimeRelayRecordAcceptedModel(t, relay, runtimeRelayModelOption("new-model", [2]string{"new-model", "New"}), "new-model")
	if rtCountObservations[core.RelayObservationNotice](observations(t, relay)) != 0 {
		t.Fatal("no notice before completion")
	}
	rtMust(relay.RecordCommandCompleted("change-model", core.RelayCommandOutcomeConfigured{}))
	relay.Shutdown()
	reopened := rtMust(openRelay(t, temp, session, "1.0.0"))
	notices := 0
	for _, event := range rtMust(reopened.EventsAfter(0, core.RelayEventGenesisDigest)) {
		if notice, ok := event.Observation.(core.RelayObservationNotice); ok && notice.Message == "model set to new-model" {
			notices++
		}
	}
	rtEqual(t, notices, 1)
}

func TestCompactPreservesLargePendingContextForTheNextPrompt(t *testing.T) {
	temp := t.TempDir()
	relay := rtMust(openRelay(t, temp, session, "test"))
	context := strings.Repeat("shell output\n", 8192)
	rtNoErr(relay.InstallPromptContext(context))
	submitRelay(relay, "compact-command", prompt("/compact"))
	claimed := rtMust(relay.ClaimPendingCommands(true))
	rtEqual(t, len(claimed), 1)
	if claimed[0].HiddenPromptContext != nil {
		t.Fatal("/compact does not consume the context")
	}
	rtMust(relay.RecordCommandCompleted("compact-command", rtPromptOutcome("EndTurn")))
	submitRelay(relay, "followup-command", prompt("continue"))
	claimed = rtMust(relay.ClaimPendingCommands(true))
	rtEqual(t, claimed[0].HiddenPromptContext, rtString(context))
}

// The admission gate and the published capability must agree per harness:
// Kimi clears like Codex and Claude; every other harness still refuses.
func TestClearAdmissionMatchesThePublishedCapabilityPerHarness(t *testing.T) {
	for _, harness := range []struct {
		kind      core.HarnessKind
		supported bool
	}{
		{core.HarnessKindCodex, true},
		{core.HarnessKindClaude, true},
		{core.HarnessKindKimi, true},
		{core.HarnessKindGrok, false},
		{core.HarnessKindMuse, false},
		{core.HarnessKindOpenCode, false},
		{core.HarnessKindDsh, false},
		{core.HarnessKindAntigravity, true},
	} {
		temp := t.TempDir()
		relay := rtMust(openRelay(t, temp, session, "test"))
		setVerdictHarness(t, relay, harness.kind)
		rtMust(relay.RecordObservation(rtOpenedSession("original")))
		rtNoErr(relay.MarkNativeSessionUsed())
		if relay.OperationalState().ClearContext != harness.supported {
			t.Fatalf("%s: published clear capability is %v", harness.kind, !harness.supported)
		}
		_, refusal, err := relay.submitCommand("clear-request", core.RelayCommandClearContext{})
		rtNoErr(err)
		if admitted := refusal == nil; admitted != harness.supported {
			t.Fatalf("%s: clear admitted %v", harness.kind, admitted)
		}
	}
}

// The conversation that held an open request is discarded by /clear, so the
// request must not reappear as a question in the fresh conversation.
func TestClearFencesAnOpenRequestAcrossReopen(t *testing.T) {
	temp := t.TempDir()
	relay := clearableRelay(t, temp)
	relay.setAcpReady(true)
	submitRelay(relay, "ask-turn", prompt("Choose the format"))
	rtMust(relay.ClaimPendingCommands(true))
	finishPrompt(relay, "ask-turn")
	assessment := *relay.snapshot.Assessment
	assessment.Status = core.StatusAssessed
	action := core.AssessmentActionAwaitInput
	assessment.Action = &action
	rtMust(relay.RecordObservation(core.RelayObservationTurnAssessmentUpdated{Assessment: assessment}))
	if relay.snapshot.OpenRequest() == nil {
		t.Fatal("an awaited input is an open request")
	}
	submitRelay(relay, "clear-request", prompt("/clear"))
	rtMust(relay.ClaimPendingCommands(true))
	rtMust(relay.RecordCommandCompleted("clear-request", core.RelayCommandOutcomeContextCleared{NativeSessionID: "replacement", Memory: nil}))
	if relay.snapshot.OpenRequest() != nil {
		t.Fatal("/clear fences the open request")
	}
	relay.Shutdown()
	relay = rtMust(openRelay(t, temp, session, "test"))
	if relay.snapshot.OpenRequest() != nil {
		t.Fatal("/clear fences the open request after a reopen")
	}
}

func TestClearChangesOnlyNativeContextAndIsIdempotentAcrossReopen(t *testing.T) {
	temp := t.TempDir()
	relay := clearableRelay(t, temp)
	rtNoErr(relay.InstallPromptContext("old conversation handoff"))
	if relay.snapshot.Config == nil {
		relay.snapshot.Config = map[string]string{}
	}
	relay.snapshot.Config["model"] = "chosen-model"
	clear := prompt("/clear")
	_, refusal, err := relay.submitCommand("clear-request", clear)
	rtNoErr(err)
	if refusal != nil {
		t.Fatalf("/clear refused: %#v", refusal)
	}
	rtEqual(t, relay.OperationalState().Execution, core.RelayExecutionStateRunning)
	rtRefused(t, relay, "later-prompt", prompt("must wait"))
	claimed := rtMust(relay.ClaimPendingCommands(true))
	rtEqual(t, len(claimed), 1)
	rtEqual(t, claimed[0].Command, core.RelayCommand(core.RelayCommandClearContext{}))
	rtEqual(t, relay.OperationalState().NativeSessionID, rtString("original"))
	cut := relay.ReserveLiveBaseline()
	if _, received := cut.TryRecv(); received {
		t.Fatal("the cut waits for the clear")
	}
	rtMust(relay.RecordCommandCompleted("clear-request", core.RelayCommandOutcomeContextCleared{NativeSessionID: "replacement", Memory: nil}))
	if len(relay.pendingNativeResumes) != 0 {
		t.Fatalf("%#v", relay.pendingNativeResumes)
	}
	result, received := cut.TryRecv()
	if !received || result.Err != nil {
		t.Fatalf("the cut follows the clear: %v (%v)", result.Err, received)
	}
	ordinal := relay.OperationalState().LatestOrdinal
	if relay.NativeSessionMayHaveHistory() {
		t.Fatal("the replacement has no history")
	}
	if relay.snapshot.PendingPromptContext != nil {
		t.Fatal("the old handoff is gone")
	}
	model, ok := relay.snapshot.Config["model"]
	if !ok || model != "chosen-model" {
		t.Fatalf("model is %q (%v)", model, ok)
	}
	relay.Shutdown()
	relay = rtMust(openRelay(t, temp, session, "test"))
	setVerdictHarness(t, relay, core.HarnessKindCodex)
	_, refusal, err = relay.submitCommand("clear-request", clear)
	rtNoErr(err)
	if refusal != nil {
		t.Fatalf("a repeated /clear is idempotent: %#v", refusal)
	}
	rtEqual(t, relay.OperationalState().LatestOrdinal, ordinal)
	rtEqual(t, relay.OperationalState().NativeSessionID, rtString("replacement"))
	if relay.NativeSessionMayHaveHistory() {
		t.Fatal("the replacement has no history")
	}
}

func TestInterruptedClearKeepsTheOriginalNativeConversation(t *testing.T) {
	temp := t.TempDir()
	relay := clearableRelay(t, temp)
	_, refusal, err := relay.submitCommand("clear-request", core.RelayCommandClearContext{})
	rtNoErr(err)
	if refusal != nil {
		t.Fatalf("/clear refused: %#v", refusal)
	}
	rtEqual(t, len(rtMust(relay.ClaimPendingCommands(true))), 1)
	relay.Shutdown()
	relay = rtMust(openRelay(t, temp, session, "test"))
	rtEqual(t, relay.OperationalState().NativeSessionID, rtString("original"))
	if !relay.NativeSessionMayHaveHistory() {
		t.Fatal("the original conversation is kept")
	}
	rtEqual(t, relay.OperationalState().Execution, core.RelayExecutionStateIdle)
}

// Hard-won: 2b74434f9: /clear left pending and leased messages available to the fresh conversation.
func TestClearDiscardsMailboxOnlyOnSuccessAndSurvivesJournalReplay(t *testing.T) {
	for _, outcome := range []string{"success", "rejected", "interrupted"} {
		temp := t.TempDir()
		relay := clearableRelay(t, temp)
		leased := mailboxFixtureEvent("before-clear-lease", false)
		pending := mailboxFixtureEvent("before-clear-pending", false)
		submitRelay(relay, "lease-event", core.RelayCommandDeliverMailboxEvent{Event: leased})
		_, _, leaseID := requestMailboxDrainForTest(t, relay, "old-drain")
		if leaseID == nil {
			t.Fatal("the drain leases the event")
		}
		submitRelay(relay, "pending-event", core.RelayCommandDeliverMailboxEvent{Event: pending})
		submitRelay(relay, "clear-mailbox", core.RelayCommandClearContext{})
		rtMust(relay.ClaimPendingCommands(true))
		switch outcome {
		case "success":
			rtMust(relay.RecordCommandCompleted("clear-mailbox", core.RelayCommandOutcomeContextCleared{NativeSessionID: "fresh", Memory: nil}))
		case "rejected":
			rtMust(relay.RecordCommandRejected("clear-mailbox", core.OutcomeReasonAdmissionRejected, "reset failed"))
		}
		rtEqual(t, relay.activeHookLease == nil, outcome == "success")
		if outcome != "interrupted" {
			rtNoErr(os.Remove(filepath.Join(temp, core.RelayStateFile)))
		}
		relay.Shutdown()
		relay = rtMust(openRelay(t, temp, session, "test"))
		if outcome == "success" {
			stale := rtMust(relay.ackMailbox(*leaseID))
			if acknowledged, ok := stale.(core.RelayResponsePayloadMailboxAcknowledged); !ok || acknowledged.Acknowledged {
				t.Fatalf("a lease from before /clear must not acknowledge: %#v", stale)
			}
			for _, retry := range []struct {
				id    string
				event core.MailboxEvent
			}{
				{"lease-event", leased},
				{"lease-retry", leased},
				{"pending-retry", pending},
			} {
				submitRelay(relay, retry.id, core.RelayCommandDeliverMailboxEvent{Event: retry.event})
			}
			if _, count := drainMailboxForTest(t, relay, "after-clear"); count != 0 {
				t.Fatalf("cleared mail was delivered again (%d)", count)
			}
		} else if _, count := drainMailboxForTest(t, relay, "after-failed-clear"); count != 2 {
			t.Fatalf("a failed clear keeps both events, drained %d", count)
		}
		submitRelay(relay, "fresh-event", core.RelayCommandDeliverMailboxEvent{Event: mailboxFixtureEvent("after-clear-new", false)})
		if _, count := drainMailboxForTest(t, relay, "fresh-drain"); count != 1 {
			t.Fatalf("fresh mail is delivered, drained %d", count)
		}
	}
}

func TestClearRefusesPendingWorkAndInvalidInputWithoutChangingIdentity(t *testing.T) {
	for _, input := range []string{"/clear extra", "/compact ignored-instructions"} {
		temp := t.TempDir()
		relay := clearableRelay(t, temp)
		rtRefused(t, relay, "invalid-command", prompt(input))
		rtEqual(t, relay.OperationalState().NativeSessionID, rtString("original"))
	}
	temp := t.TempDir()
	relay := clearableRelay(t, temp)
	submitRelay(relay, "pending-work", prompt("do work"))
	rtRefused(t, relay, "clear-request", core.RelayCommandClearContext{})
	if _, ok := relay.snapshot.Dispatches["pending-work"]; !ok {
		t.Fatal("the pending work is still dispatched")
	}
}

// rtRunningEvidence is the judge evidence for a running Codex turn with
// default facts.
func rtRunningEvidence(relay *DurableRelay) core.TurnEvidence {
	facts := core.DefaultActivityFacts()
	return relay.TurnContext().Evidence(core.HarnessKindCodex, core.TurnPhaseRunning, &facts, 0)
}

// rtHasAssistantMessage reports whether an authorization history holds the
// assistant text.
func rtHasAssistantMessage(history *core.ContextHistory, text string) bool {
	if history == nil {
		return false
	}
	for _, message := range history.Messages {
		if message.Role == "assistant" && message.Text == text {
			return true
		}
	}
	return false
}

func TestJevMessagesSurviveReopenWithoutToolDetails(t *testing.T) {
	temp := t.TempDir()
	relay := rtMust(openRelay(t, temp, session, "test"))
	submitRelay(relay, "prompt-summary", prompt("Summarize this work"))
	rtMust(relay.ClaimPendingCommands(true))
	rtMust(relay.RecordSessionUpdate(rtSessionUpdateJSON(`{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"Preserved answer"}}`)))
	for n := range 9 {
		kind := schema.ToolKindExecute
		status := schema.ToolCallStatusCompleted
		call := schema.ToolCall{
			ToolCallID: schema.ToolCallId(fmt.Sprintf("call-%d", n)),
			Title:      "Execute",
			Kind:       &kind,
			Status:     &status,
			RawInput:   rtMust(json.Marshal(map[string]string{"command": fmt.Sprintf("cargo test --marker=PRIVATE_%d", n)})),
		}
		rtMust(relay.RecordSessionUpdate(schema.SessionUpdate{Kind: schema.SessionUpdateKindToolCall, ToolCall: &call}))
	}
	failed := schema.ToolCallStatusFailed
	update := schema.ToolCallUpdate{ToolCallID: "call-0", Status: &failed}
	rtMust(relay.RecordSessionUpdate(schema.SessionUpdate{Kind: schema.SessionUpdateKindToolCallUpdate, ToolCallUpdate: &update}))
	replied := func(relay *DurableRelay) string {
		facts := core.DefaultActivityFacts()
		return relay.TurnContext().Evidence(core.HarnessKindCodex, core.TurnPhaseReplied, &facts, 0).TranscriptSummary
	}
	before := replied(relay)
	relay.Shutdown()
	relay = rtMust(openRelay(t, temp, session, "test"))
	after := replied(relay)
	rtEqual(t, before, after)
	for _, hidden := range []string{"PRIVATE_0", "PRIVATE_8", "<tool"} {
		if strings.Contains(after, hidden) {
			t.Fatalf("the summary contains %q: %s", hidden, after)
		}
	}
	for _, kept := range []string{"Summarize this work", "Preserved answer"} {
		if !strings.Contains(after, kept) {
			t.Fatalf("the summary lost %q: %s", kept, after)
		}
	}
}

func TestJevUserBoundaryMovesOnlyAfterConfirmedSteeringAndSurvivesReopen(t *testing.T) {
	temp := t.TempDir()
	relay := rtMust(openRelay(t, temp, session, "test"))
	submitRelay(relay, "active-prompt", prompt("ORIGINAL REQUEST"))
	rtMust(relay.ClaimPendingCommands(true))
	submitRelay(relay, "queued-prompt", prompt("DELIVERED CORRECTION"))
	rtEqual(t, rtRunningEvidence(relay).UserPromptTail, "ORIGINAL REQUEST")
	// Hard-won: 655be2b: a later removed queue receipt hid delivered text after ACK.
	submitRelay(relay, "removed-undelivered", prompt("NEVER DELIVER THIS"))
	submitRelay(relay, "remove-undelivered", core.RelayCommandRemoveQueuedPrompt{QueuedCommandID: "removed-undelivered"})

	if strings.Contains(rtRunningEvidence(relay).TranscriptSummary, "DELIVERED CORRECTION") {
		t.Fatal("an undelivered prompt is not evidence")
	}
	submitRelay(relay, "steer-command", core.RelayCommandSteer{ActivePromptID: "active-prompt", QueuedPromptID: "queued-prompt"})
	rtMust(relay.ClaimPendingCommands(true))
	rtEqual(t, rtRunningEvidence(relay).UserPromptTail, "ORIGINAL REQUEST")
	rtMust(relay.RecordCommandCompleted("steer-command", core.RelayCommandOutcomeSteered{QueuedCommandID: "queued-prompt"}))
	before := rtRunningEvidence(relay)
	rtEqual(t, before.UserPromptTail, "DELIVERED CORRECTION")
	if !strings.Contains(before.TranscriptSummary, "DELIVERED CORRECTION") {
		t.Fatalf("the delivered correction is evidence: %s", before.TranscriptSummary)
	}
	if strings.Contains(before.TranscriptSummary, "ORIGINAL REQUEST") {
		t.Fatalf("the boundary moved past the original request: %s", before.TranscriptSummary)
	}
	relay.Shutdown()
	relay = rtMust(openRelay(t, temp, session, "test"))
	after := rtRunningEvidence(relay)
	rtEqual(t, after.UserPromptTail, before.UserPromptTail)
	rtEqual(t, after.TranscriptSummary, before.TranscriptSummary)
	// Hard-won: cc8c246: ACK pruning removed the only restart source for judge text tails.
	rtMust(relay.RecordSessionUpdate(rtSessionUpdateJSON(`{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"REPLY AFTER THE CORRECTION"}}`)))
	rtNoErr(relay.flushPendingTextChunk())
	expected := rtRunningEvidence(relay)
	through := relay.LatestOrdinal()
	acknowledgeRelay(relay, "collect-judgment-history", through)
	rtNoErr(relay.flushForCleanShutdown())
	relay.Shutdown()
	relay = rtMust(openRelay(t, temp, session, "after-ack"))
	recovered := rtRunningEvidence(relay)
	rtEqual(t, recovered.UserPromptTail, expected.UserPromptTail)
	if recovered.AssistantTextTail != "" {
		t.Fatalf("a recovered turn has no reply yet: %q", recovered.AssistantTextTail)
	}
	if recovered.UserPromptTail == "" {
		t.Fatal("the recovered turn keeps its instructions")
	}
	if !rtHasAssistantMessage(relay.snapshot.AuthorizationContext(), expected.AssistantTextTail) {
		t.Fatal("the reply survives in authorization history")
	}
	if history := relay.TurnContext().AuthorizationContext(); history == nil || len(history.Messages) == 0 {
		t.Fatal("the turn context restores authorization history")
	}
	// A newer delivered request must not inherit the prior request's reply.
	// Restart recovery now precedes new input. Settle the interrupted turn
	// before checking the evidence for the next delivered request.
	rtMust(relay.RecordObservation(rtSessionConfigured()))
	for _, pending := range rtMust(relay.ClaimPendingCommands(true)) {
		rtMust(relay.RecordCommandCompleted(pending.CommandID, rtPromptOutcome("end_turn")))
	}
	submitRelay(relay, "next-person-request", prompt("NEXT REQUEST WITHOUT A REPLY"))
	rtMust(relay.ClaimPendingCommands(true))
	rtMust(relay.RecordCommandCompleted("next-person-request", rtPromptOutcome("end_turn")))
	through = relay.LatestOrdinal()
	acknowledgeRelay(relay, "collect-next-request", through)
	relay.Shutdown()
	relay = rtMust(openRelay(t, temp, session, "next-request-after-ack"))
	recovered = rtRunningEvidence(relay)
	rtEqual(t, recovered.UserPromptTail, "NEXT REQUEST WITHOUT A REPLY")
	if recovered.AssistantTextTail != "" {
		t.Fatalf("the next request has no reply: %q", recovered.AssistantTextTail)
	}
	// Generated work continues under the latest human instructions, whether
	// or not its own delivery remains in the journal.
	through = relay.LatestOrdinal()
	acknowledgeRelay(relay, "collect-before-generated", through)
	submitRelay(relay, "auto-continue-no-human", prompt("Continue the authorized work"))
	rtMust(relay.ClaimPendingCommands(true))
	relay.Shutdown()
	relay = rtMust(openRelay(t, temp, session, "generated-with-retained-delivery"))
	rtEqual(t, rtRunningEvidence(relay).UserPromptTail, "NEXT REQUEST WITHOUT A REPLY")
	rtEqual(t, rtRunningEvidence(relay).AssistantTextTail, "")
	through = relay.LatestOrdinal()
	acknowledgeRelay(relay, "collect-generated-delivery", through)
	relay.Shutdown()
	relay = rtMust(openRelay(t, temp, session, "generated-with-pruned-delivery"))
	rtEqual(t, rtRunningEvidence(relay).UserPromptTail, "NEXT REQUEST WITHOUT A REPLY")
	rtEqual(t, rtRunningEvidence(relay).AssistantTextTail, "")
	rtMust(relay.RecordObservation(rtSessionConfigured()))
	recovery := rtMust(relay.ClaimPendingCommands(true))
	rtEqual(t, len(recovery), 1)
	rtEqual(t, rtRunningEvidence(relay).UserPromptTail, "NEXT REQUEST WITHOUT A REPLY")
	rtEqual(t, rtRunningEvidence(relay).AssistantTextTail, "")
}

// Hard-won: ce467bc6f: a restarted mailbox wake inherited the prior turn's closed answer.
func TestMailboxReopenKeepsLatestInstructionsWithoutThePreviousReply(t *testing.T) {
	temp := t.TempDir()
	relay := rtMust(openRelay(t, temp, session, "human-turn"))
	submitRelay(relay, "human-instructions", prompt("Keep working under these instructions"))
	rtMust(relay.ClaimPendingCommands(true))
	rtMust(relay.RecordSessionUpdate(rtSessionUpdateJSON(`{"sessionUpdate":"agent_message_chunk","messageId":"human-answer","content":{"type":"text","text":"human turn complete"}}`)))
	rtMust(relay.RecordCommandCompleted("human-instructions", rtPromptOutcome("end_turn")))
	relay.Shutdown()
	relay = rtMust(openRelay(t, temp, session, "idle-after-human"))
	rtEqual(t, rtRunningEvidence(relay).AssistantTextTail, "human turn complete")
	rtMust(relay.RecordObservation(rtSessionConfigured()))
	submitRelay(relay, "mailbox-event-assessment", core.RelayCommandDeliverMailboxEvent{Event: core.MailboxEvent{
		Key:         "new-mailbox-work",
		Source:      "operator",
		Wake:        true,
		CreatedAtMs: 1,
		Body:        core.MailboxEventBodyOperatorBack{Requests: []string{"continue the work"}},
	}})
	wake := rtMust(relay.ClaimPendingCommands(true))
	rtEqual(t, len(wake), 1)
	if _, ok := wake[0].Command.(core.RelayCommandMailboxWake); !ok {
		t.Fatalf("%#v", wake[0].Command)
	}
	rtEqual(t, rtRunningEvidence(relay).AssistantTextTail, "")
	relay.Shutdown()
	relay = rtMust(openRelay(t, temp, session, "mailbox-before-output"))
	rtEqual(t, rtRunningEvidence(relay).UserPromptTail, "Keep working under these instructions")
	rtEqual(t, rtRunningEvidence(relay).AssistantTextTail, "")
	// Hard-won: 32f7cb9: reopening with recovery still queued revived the old answer.
	relay.Shutdown()
	relay = rtMust(openRelay(t, temp, session, "mailbox-recovery-queued"))
	rtEqual(t, rtRunningEvidence(relay).AssistantTextTail, "")
	rtMust(relay.RecordObservation(rtSessionConfigured()))
	rtEqual(t, len(rtMust(relay.ClaimPendingCommands(true))), 1)
	rtMust(relay.RecordSessionUpdate(rtSessionUpdateJSON(`{"sessionUpdate":"agent_message_chunk","messageId":"mailbox-answer","content":{"type":"text","text":"mailbox prefix"}}`)))
	rtNoErr(relay.flushPendingTextChunk())
	relay.Shutdown()
	relay = rtMust(openRelay(t, temp, session, "mailbox-with-output"))
	rtEqual(t, rtRunningEvidence(relay).AssistantTextTail, "mailbox prefix")
	rtMust(relay.RecordSessionUpdate(rtSessionUpdateJSON(`{"sessionUpdate":"agent_message_chunk","messageId":"mailbox-answer","content":{"type":"text","text":" plus suffix"}}`)))
	rtNoErr(relay.flushPendingTextChunk())
	rtEqual(t, rtRunningEvidence(relay).AssistantTextTail, "mailbox prefix plus suffix")
	rtEqual(t, rtRunningEvidence(relay).UserPromptTail, "Keep working under these instructions")
	// Hard-won: 32f7cb9: authorization history reopened narration closed by a thought.
	rtMust(relay.RecordSessionUpdate(rtSessionUpdateJSON(`{"sessionUpdate":"agent_thought_chunk","content":{"type":"text","text":"thinking"}}`)))
	rtNoErr(relay.flushPendingTextChunk())
	relay.Shutdown()
	relay = rtMust(openRelay(t, temp, session, "mailbox-after-thought"))
	rtMust(relay.RecordSessionUpdate(rtSessionUpdateJSON(`{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"new reply"}}`)))
	rtNoErr(relay.flushPendingTextChunk())
	rtEqual(t, rtRunningEvidence(relay).AssistantTextTail, "new reply")
}

// Hard-won: 31d6d4489: ACK and a second running restart lost the confirmed correction.
func TestRestartContinuationPreservesConfirmedSteeringContext(t *testing.T) {
	temp := t.TempDir()
	relay := rtMust(openRelay(t, temp, session, "test"))
	submitRelay(relay, "active-prompt", prompt("ORIGINAL REQUEST"))
	rtMust(relay.ClaimPendingCommands(true))
	submitRelay(relay, "queued-prompt", prompt("DELIVERED CORRECTION"))
	rtEqual(t, rtRunningEvidence(relay).UserPromptTail, "ORIGINAL REQUEST")
	if strings.Contains(rtRunningEvidence(relay).TranscriptSummary, "DELIVERED CORRECTION") {
		t.Fatal("a queued prompt is not evidence")
	}
	submitRelay(relay, "steer-command", core.RelayCommandSteer{ActivePromptID: "active-prompt", QueuedPromptID: "queued-prompt"})
	rtMust(relay.ClaimPendingCommands(true))
	rtEqual(t, rtRunningEvidence(relay).UserPromptTail, "ORIGINAL REQUEST")
	rtMust(relay.RecordCommandCompleted("steer-command", core.RelayCommandOutcomeSteered{QueuedCommandID: "queued-prompt"}))
	if identity := relay.snapshot.HandledCommands["queued-prompt"].TerminalIdentity; identity == nil || !identity.Prompt {
		t.Fatal("the delivered prompt is compacted")
	}
	if _, ok := relay.snapshot.Dispatches["queued-prompt"]; ok {
		t.Fatal("the delivered prompt is no longer dispatched")
	}
	before := rtRunningEvidence(relay)
	rtEqual(t, before.UserPromptTail, "DELIVERED CORRECTION")
	if !strings.Contains(before.TranscriptSummary, "DELIVERED CORRECTION") || strings.Contains(before.TranscriptSummary, "ORIGINAL REQUEST") {
		t.Fatalf("unexpected summary %s", before.TranscriptSummary)
	}
	relay.Shutdown()
	relay = rtMust(openRelay(t, temp, session, "test"))
	after := rtRunningEvidence(relay)
	rtEqual(t, after.UserPromptTail, before.UserPromptTail)
	rtEqual(t, after.TranscriptSummary, before.TranscriptSummary)
	rtMust(relay.RecordObservation(rtSessionConfigured()))
	recovery := rtMust(relay.ClaimPendingCommands(true))
	blocks, ok := core.RelayCommandPromptBlocksForCommand(recovery[0].Command, recovery[0].CommandID)
	if !ok {
		t.Fatal("the recovery carries a prompt")
	}
	if blocks[0].Text == nil || !strings.Contains(blocks[0].Text.Text, "take precedence") {
		t.Fatalf("unexpected recovery note %#v", blocks[0])
	}

	rtEqual(t, rtRunningEvidence(relay).UserPromptTail, "DELIVERED CORRECTION")
	rtMust(relay.RecordSessionUpdate(rtSessionUpdateJSON(`{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"Work under the correction"}}`)))
	// Every new recovery is already running before its delivery is collected.
	// The latest user entry governs it, regardless of its executing command ID.
	for generation := range 3 {
		if generation == 0 {
			withoutRelayCommitVerify(relay.db, func() {
				for index := 0; index <= core.RelayRetryIDRetention; index++ {
					submitRelay(relay, fmt.Sprintf("post-correction-control-%d", index), core.RelayCommandRecordNotice{Text: "later control"})
				}
			})
		}
		through := relay.LatestOrdinal()
		acknowledgeRelay(relay, fmt.Sprintf("collect-recovery-%d", generation), through)
		rtNoErr(relay.flushForCleanShutdown())
		rtEqual(t, relay.snapshot.RetainedThrough(), through)
		if _, ok := relay.snapshot.HandledCommands["queued-prompt"]; ok {
			t.Fatal("the delivered correction must outlive its retry receipt")
		}
		relay.Shutdown()
		relay = rtMust(openRelay(t, temp, session, "repeated-after-ack"))
		rtEqual(t, rtRunningEvidence(relay).UserPromptTail, "DELIVERED CORRECTION")
		rtEqual(t, rtRunningEvidence(relay).AssistantTextTail, "")
		if !rtHasAssistantMessage(relay.snapshot.AuthorizationContext(), "Work under the correction") {
			t.Fatal("the reply survives in authorization history")
		}
		rtMust(relay.RecordObservation(rtSessionConfigured()))
		recovery := rtMust(relay.ClaimPendingCommands(true))
		rtEqual(t, len(recovery), 1)
		if !core.IsRestartContinuation(recovery[0].CommandID) {
			t.Fatalf("unexpected recovery %s", recovery[0].CommandID)
		}
		rtEqual(t, rtRunningEvidence(relay).UserPromptTail, "DELIVERED CORRECTION")
		rtEqual(t, rtRunningEvidence(relay).AssistantTextTail, "")
		if !rtHasAssistantMessage(relay.snapshot.AuthorizationContext(), "Work under the correction") {
			t.Fatal("the reply survives in authorization history")
		}
	}
}

// I1-11: a finished turn leaves its compact receipt in the ledger until the
// daemon acknowledges its events. That record is history, not work, so it
// must not make `/clear` think the session is busy.
//
// Hard-won: 433c0a29: completed but unacknowledged dispatch records made every idle /clear refuse.
func TestClearIsAcceptedAfterAFinishedTurnWhoseEventsAreUnacknowledged(t *testing.T) {
	temp := t.TempDir()
	relay := clearableRelay(t, temp)
	submitRelay(relay, "finished-turn", prompt("Remember PINEAPPLE"))
	rtMust(relay.ClaimPendingCommands(true))
	rtMust(relay.RecordCommandCompleted("finished-turn", rtPromptOutcome("end_turn")))
	if _, ok := relay.snapshot.HandledCommands["finished-turn"]; !ok {
		t.Fatal("the finished turn keeps its receipt")
	}
	rtEqual(t, relay.OperationalState().Execution, core.RelayExecutionStateIdle)
	_, refusal, err := relay.submitCommand("clear-request", core.RelayCommandClearContext{})
	rtNoErr(err)
	if refusal != nil {
		t.Fatalf("%#v", refusal)
	}
}

// I1-13: a rejected `/clear` stays in the ledger until its events are
// acknowledged. The session must accept prompts again at once instead of
// saying the context is still being cleared.
//
// Hard-won: 2416c177: a failed /clear rollback left the resumed Claude runtime unusable for later prompts.
func TestARejectedClearDoesNotBlockLaterPrompts(t *testing.T) {
	temp := t.TempDir()
	relay := clearableRelay(t, temp)
	_, refusal, err := relay.submitCommand("clear-request", core.RelayCommandClearContext{})
	rtNoErr(err)
	if refusal != nil {
		t.Fatalf("/clear refused: %#v", refusal)
	}
	rtMust(relay.ClaimPendingCommands(true))
	rtMust(relay.RecordCommandRejected("clear-request", core.OutcomeReasonAdmissionRejected, "restore model after clear failed"))
	if _, ok := relay.snapshot.HandledCommands["clear-request"]; !ok {
		t.Fatal("the rejected clear keeps its receipt")
	}
	if relay.OperationalState().ClearContextStartedAtMs != nil {
		t.Fatal("a rejected clear is not in progress")
	}
	_, refusal, err = relay.submitCommand("after-clear", prompt("still usable"))
	rtNoErr(err)
	if refusal != nil {
		t.Fatalf("%#v", refusal)
	}
}

// I1-11: the refusal still holds while a turn is running.
func TestClearIsRefusedWhileATurnIsRunning(t *testing.T) {
	temp := t.TempDir()
	relay := clearableRelay(t, temp)
	submitRelay(relay, "running-turn", prompt("Write a story"))
	rtMust(relay.ClaimPendingCommands(true))
	rtRefused(t, relay, "clear-request", core.RelayCommandClearContext{})
}

// The daemon holds mailbox events while the published state reports a
// `/clear` in progress. A finished clear stays in the ledger, so a later turn
// must not republish it as running.
//
// Hard-won: 29a80b2d: a finished /clear was published as in progress during every later turn, so mailbox events waited until the session was fully idle.
func TestAFinishedClearIsNotPublishedAsInProgressDuringALaterTurn(t *testing.T) {
	temp := t.TempDir()
	relay := clearableRelay(t, temp)
	_, refusal, err := relay.submitCommand("clear-request", core.RelayCommandClearContext{})
	rtNoErr(err)
	if refusal != nil {
		t.Fatalf("/clear refused: %#v", refusal)
	}
	rtMust(relay.ClaimPendingCommands(true))
	rtMust(relay.RecordCommandCompleted("clear-request", core.RelayCommandOutcomeContextCleared{NativeSessionID: "replacement", Memory: nil}))
	submitRelay(relay, "later-turn", prompt("Write a story"))
	rtMust(relay.ClaimPendingCommands(true))
	if _, ok := relay.snapshot.HandledCommands["clear-request"]; !ok {
		t.Fatal("the finished clear keeps its receipt")
	}
	if relay.snapshot.ActivityTurnStartedAtMs == nil {
		t.Fatal("the later turn is running")
	}
	if relay.OperationalState().ClearContextStartedAtMs != nil {
		t.Fatal("a finished clear is not in progress")
	}
}

func rtAgentInitialized(runtime *core.RuntimeIdentity) core.RelayObservationAgentInitialized {
	return core.RelayObservationAgentInitialized{
		ProtocolVersion: schema.ProtocolVersion(1),
		Capabilities:    schema.AgentCapabilities{},
		AgentInfo:       nil,
		Runtime:         runtime,
	}
}

// R8-4: resuming a prompted Claude session on haiku opened a phantom turn.
// The adapter sends its "Auto mode unavailable" notice while the resumed
// session is set up (journal: `harness_turn_started` at 77, the notice
// chunk at 78, both before `session_opened` at 79), so the transcript said
// "Agent continued on its own" and the row stayed Working until Esc. Output
// before the session is open and configured is a notice row, never a turn.
//
// Hard-won: 0d653b12: a resumed Haiku session showed a phantom working turn for over three minutes.
func TestOutputWhileAResumedSessionIsSetUpIsANoticeAndOpensNoTurn(t *testing.T) {
	temp := t.TempDir()
	relay := relayTestsClaudeRelay(t, temp)
	setVerdictHarness(t, relay, core.HarnessKindClaude)
	// The recorded order: a restarted session, a new bridge, the notice,
	// then the opened and configured session.
	rtMust(relay.RecordObservation(core.RelayObservationSessionRestarted{}))
	rtMust(relay.RecordObservation(rtAgentInitialized(nil)))
	rtNoErr(relay.applyClaudeTaskFixture("setup-turn", true, true, false, false))
	if _, ok := relay.turnTaskOrdinal("setup-turn"); ok {
		t.Fatal("setup opens no turn")
	}
	rtNoErr(relay.applyClaudeTaskFixture("setup-turn", false, false, true, false))
	rtMust(relay.RecordSessionUpdate(agentTextChunk(claudeAutoModeFallbackText)))
	resumed := rtOpenedSession("native")
	resumed.Resumed = true
	rtMust(relay.RecordObservation(resumed))
	rtMust(relay.RecordObservation(rtSessionConfigured()))

	state := relay.OperationalState()
	if state.HarnessTurn != nil {
		t.Fatal("setup output is not a turn")
	}
	rtEqual(t, state.Execution, core.RelayExecutionStateIdle)
	recorded := observations(t, relay)
	if rtCountObservations[core.RelayObservationHarnessTurnStarted](recorded) != 0 {
		t.Fatalf("%#v", recorded)
	}
	notice := "Auto mode unavailable: the selected model does not support Auto mode; using " +
		"Accept edits instead."
	noticed := false
	for _, observation := range recorded {
		if message, ok := observation.(core.RelayObservationNotice); ok && message.Message == notice {
			noticed = true
		}
	}
	if !noticed {
		t.Fatalf("%#v", recorded)
	}
	transcriptItems := projectedTranscript(t, relay)
	shown := false
	for index := range transcriptItems {
		item := &transcriptItems[index]
		if system, ok := item.Body.(core.TranscriptBodySystem); ok && system.Text == notice {
			shown = true
		}
		if _, agent := item.Body.(core.TranscriptBodyAgent); agent || item.IsTurnStart() {
			t.Fatalf("%#v", transcriptItems)
		}
	}
	if !shown {
		t.Fatalf("%#v", transcriptItems)
	}

	// Once the session is configured, text with nothing in flight is Claude
	// Code working on its own again.
	rtMust(relay.RecordSessionUpdate(agentTextChunk("The build finished.")))
	if relay.OperationalState().HarnessTurn == nil {
		t.Fatal("text at idle opens a turn")
	}
}

// rtTurnStarts is the transcript items that start a turn.
func rtTurnStarts(items []core.TranscriptItem) []core.TranscriptItem {
	var starts []core.TranscriptItem
	for index := range items {
		if items[index].IsTurnStart() {
			starts = append(starts, items[index])
		}
	}
	return starts
}

// Hard-won: e8566ee4: a late Claude tool failure opened a turn that blocked mailbox wakes for 94 minutes.
func TestLateClaudeToolStatusPreservesTheTranscriptWithoutOpeningATurn(t *testing.T) {
	temp := t.TempDir()
	relay := relayTestsClaudeRelay(t, temp)
	setVerdictHarness(t, relay, core.HarnessKindClaude)
	relay.SetHarnessTurnPolicy(HarnessTurnPolicyClaudeAdapter)
	rtMust(relay.RecordObservation(rtSessionConfigured()))
	rtMust(relay.RecordSessionUpdate(agentTextChunk("Checking the background command.")))
	if relay.OperationalState().HarnessTurn == nil {
		t.Fatal("text at idle opens a turn")
	}
	terminal := schema.ToolCall{ToolCallID: "background-terminal", Title: "Terminal"}
	rtMust(relay.RecordSessionUpdate(schema.SessionUpdate{Kind: schema.SessionUpdateKindToolCall, ToolCall: &terminal}))
	result := cycleResult(t, "task-notification")
	rtNoErr(relay.ClaudeTurnResult(&result))
	rtMust(relay.RecordSessionUpdate(originMarker("task-notification")))
	settledTranscript := projectedTranscript(t, relay)
	settledOrdinal := relay.snapshot.LatestOrdinal

	failed := schema.ToolCallStatusFailed
	late := schema.ToolCallUpdate{
		ToolCallID: "background-terminal",
		Status:     &failed,
		Content: []schema.ToolCallContent{{
			Kind: schema.ToolCallContentKindContent,
			Content: &schema.Content{Content: schema.ContentBlock{
				Kind: schema.ContentBlockKindText,
				Text: &schema.TextContent{Text: "Claude stopped this tool call before it ran."},
			}},
		}},
	}
	rtMust(relay.RecordSessionUpdate(schema.SessionUpdate{Kind: schema.SessionUpdateKindToolCallUpdate, ToolCallUpdate: &late}))

	if relay.OperationalState().HarnessTurn != nil {
		t.Fatal("a late tool status opens no turn")
	}
	for _, event := range rtMust(relay.EventsAfter(0, core.RelayEventGenesisDigest)) {
		if _, started := event.Observation.(core.RelayObservationHarnessTurnStarted); started && event.Ordinal > settledOrdinal {
			t.Fatalf("a turn started at %d", event.Ordinal)
		}
	}
	transcriptItems := projectedTranscript(t, relay)
	updated := false
	for _, item := range transcriptItems {
		if tool, ok := item.Body.(core.TranscriptBodyTool); ok {
			id, hasID := tool.Call.ID()
			status, hasStatus := tool.Call.RawStatus()
			updated = updated || (hasID && id == "background-terminal" && hasStatus && status == "failed")
		}
	}
	if !updated {
		t.Fatalf("%#v", transcriptItems)
	}
	// The legitimate first turn already has its marker; the late update must
	// add no second "Agent continued on its own" row.
	rtEqual(t, rtTurnStarts(transcriptItems), rtTurnStarts(settledTranscript))

	submitRelay(relay, "subagent-finished", core.RelayCommandDeliverMailboxEvent{Event: mailboxFixtureEvent("late-tool-wake", true)})
	woken := false
	for _, dispatch := range relay.snapshot.Dispatches {
		if _, wake := dispatch.Command.(core.RelayCommandMailboxWake); wake {
			woken = true
		}
	}
	if !woken {
		t.Fatal("the mailbox wake is dispatched")
	}
}

// R8-5: a live `/model haiku` on a session that already had a reply added
// the adapter's notice to that reply: item `agent:msg_011Cf…` went from
// "one two" to "one two**Auto mode unavailable:** …" (cli/038 vs 046). The
// notice carries no message id, and the projection joins an id-less chunk
// that arrives while idle to the last agent message. Text that answers a
// configuration request is a notice row of its own.
//
// Hard-won: 748622b7: a live model-change notice was appended to the previous agent reply.
func TestTextThatAnswersAModelChangeIsItsOwnNoticeAndLeavesTheReplyAlone(t *testing.T) {
	temp := t.TempDir()
	relay := relayTestsClaudeRelay(t, temp)
	submitRelay(relay, "prompt-reply", prompt("Reply with one two."))
	rtEqual(t, len(rtMust(relay.ClaimPendingCommands(true))), 1)
	messageID := schema.MessageId("msg_011Cf")
	chunk := schema.ContentChunk{
		Content:   schema.ContentBlock{Kind: schema.ContentBlockKindText, Text: &schema.TextContent{Text: "one two"}},
		MessageID: &messageID,
	}
	rtMust(relay.RecordSessionUpdate(schema.SessionUpdate{Kind: schema.SessionUpdateKindAgentMessageChunk, AgentMessageChunk: &chunk}))
	finishPrompt(relay, "prompt-reply")

	submitRelay(relay, "model-haiku", setConfig("model", "haiku"))
	rtEqual(t, len(rtMust(relay.ClaimPendingCommands(true))), 1)
	rtMust(relay.RecordSessionUpdate(agentTextChunk(claudeAutoModeFallbackText)))
	rtMust(relay.RecordObservation(core.RelayObservationConfigurationUpdated{Key: "model", Value: "haiku"}))
	rtMust(relay.RecordCommandCompleted("model-haiku", core.RelayCommandOutcomeConfigured{}))

	state := relay.OperationalState()
	if state.HarnessTurn != nil {
		t.Fatal("configuration opens no turn")
	}
	rtEqual(t, state.Execution, core.RelayExecutionStateIdle)
	transcriptItems := projectedTranscript(t, relay)
	var reply *core.TranscriptItem
	for index := range transcriptItems {
		if transcriptItems[index].StableID == "agent:msg_011Cf" {
			reply = &transcriptItems[index]
			break
		}
	}
	if reply == nil {
		t.Fatal("the reply is in the transcript")
	}
	agent, ok := reply.Body.(core.TranscriptBodyAgent)
	if !ok {
		t.Fatalf("the reply is an agent message: %#v", reply)
	}
	var text strings.Builder
	for _, raw := range agent.Chunks {
		var chunk struct {
			Content struct {
				Text *string `json:"text"`
			} `json:"content"`
		}
		if json.Unmarshal(raw, &chunk) == nil && chunk.Content.Text != nil {
			text.WriteString(*chunk.Content.Text)
		}
	}
	rtEqual(t, text.String(), "one two")
	noticed := false
	for _, item := range transcriptItems {
		if system, ok := item.Body.(core.TranscriptBodySystem); ok && system.Text == "Auto mode unavailable: the selected model does not support Auto "+
			"mode; using Accept edits instead." {
			noticed = true
		}
	}
	if !noticed {
		t.Fatalf("%#v", transcriptItems)
	}
}

func TestLegacyRuntimeReceiptReplaysWithoutConstrainingNewPrompts(t *testing.T) {
	temp := t.TempDir()
	var identity core.RuntimeIdentity
	rtNoErr(json.Unmarshal([]byte(`{"id":"mj-runtime-v1:retired","harness":"codex","platform":"linux-x86_64","provenance":"managed_installation","components":[],"unavailable_reason":null}`), &identity))
	relay := rtMust(openRelay(t, temp, session, "old"))
	rtMust(relay.RecordObservation(rtAgentInitialized(&identity)))
	receipt := relay.OperationalState().Runtime
	if receipt == nil {
		t.Fatal("the runtime identity is recorded")
	}
	relay.Shutdown()
	relay = rtMust(openRelay(t, temp, session, "new"))
	rtEqual(t, relay.OperationalState().Runtime, receipt)
	// A fresh harness emits no identity; the old receipt is historical only.
	rtMust(relay.RecordObservation(rtAgentInitialized(nil)))
	submitRelay(relay, "new-work", prompt("continue"))
	rtEqual(t, len(rtMust(relay.ClaimPendingCommands(true))), 1)
}

// A Jev verdict leaves the completion identity a handback reminder is
// checked against at the prompt's own completion event, which is the ordinal
// the reminder's sender takes from the projected turn outcome. The identity
// survives a restart; the process-local inference does not.
//
// Hard-won: #1304: a Jev verdict rewrote the completion ordinal, so a parent's handback reminder was refused as stale.
func TestATurnVerdictKeepsTheCompletionIdentityAHandbackReminderNames(t *testing.T) {
	for _, verdict := range []struct {
		glide  core.Probabilities
		reason string
	}{
		{glideAnswer("wait", nil), "background_work_pending"},
		{glideAnswer("finished", nil), "work_finished"},
		{glideAnswer("await_input", nil), "user_input_required"},
	} {
		temp := t.TempDir()
		relay := rtMust(openRelay(t, temp, session, "test"))
		setVerdictHarness(t, relay, core.HarnessKindClaude)
		submitRelay(relay, "first-command", prompt("work"))
		rtMust(relay.ClaimPendingCommands(true))
		completed := rtMust(relay.RecordCommandCompleted("first-command", rtPromptOutcome("end_turn")))
		rtNoErr(relay.preparePendingAssessment())
		pending, ok := relay.PendingRepliedVerdict()
		if !ok {
			t.Fatal("the finished turn is classified")
		}
		rtEqual(t, rtMust(relay.applyGlideAssessment(pending.Generation, verdict.glide)), verdict.reason)
		relay.Shutdown()
		relay = rtMust(openRelay(t, temp, session, "test"))
		rtMust(relay.RecordObservation(rtSessionConfigured()))
		if relay.ActivityFacts().InferredIdleSinceMs != nil {
			t.Fatal("the inference is process-local")
		}
		if _, ok := relay.PendingRepliedVerdict(); ok {
			t.Fatal("a recorded assessment is not polled again after restart")
		}
		identity := rtCloneTurnCompletion(relay.OperationalState().TurnCompletion)
		reminder := core.RelayCommandHandbackReminder{
			CompletedCommandID: "first-command",
			CompletedOrdinal:   completed,
			Running:            []string{},
		}
		_, refusal, err := relay.submitCommand("handback-reminder-test", reminder)
		rtNoErr(err)
		if refusal != nil {
			t.Fatalf("%s: the reminder names the turn as the projection does: %#v", verdict.reason, refusal)
		}
		rtEqual(t, identity, &core.TurnCompletion{
			CommandID:        "first-command",
			CompletedOrdinal: completed,
			Decision:         core.DecisionKeepCurrent,
		})
	}
}

func TestDurableArchiveContextRetryAfterConsumptionDoesNotReinstallIt(t *testing.T) {
	temp := t.TempDir()
	relay := rtMust(openRelay(t, temp, session, "1.0.0"))
	install := func() core.RelayRequest {
		return core.RelayRequestSubmit{
			CommandID: "archive-context",
			Command:   core.RelayCommandInstallPromptContext{Text: "archived context"},
		}
	}
	accepted := relay.Handle(relayRequest("install", install()))
	rtOkPayload(t, accepted)
	submitRelay(relay, "first-prompt", prompt("start"))
	claimed := rtMust(relay.ClaimPendingCommands(true))
	rtEqual(t, claimed[0].HiddenPromptContext, rtString("archived context"))
	rtMust(relay.RecordCommandCompleted("first-prompt", rtPromptOutcome("end_turn")))
	relay.Shutdown()
	relay = rtMust(openRelay(t, temp, session, "1.0.0"))
	repeated := relay.Handle(relayRequest("retry-install", install()))
	rtOkPayload(t, repeated)
	submitRelay(relay, "second-prompt", prompt("continue"))
	claimed = rtMust(relay.ClaimPendingCommands(true))
	if claimed[0].HiddenPromptContext != nil {
		t.Fatalf("retry reinstalled consumed context: %q", *claimed[0].HiddenPromptContext)
	}
}

// B-5: after the adapter restarts, the relay forgets the goal and execution
// state, so a Codex session is not replaceable until the adapter reports them
// again on the reopened session. The fake adapter of the reliability lab does.
func TestACodexSessionIsReplaceableAgainOnceTheRestartedAdapterReports(t *testing.T) {
	root := t.TempDir()
	relay := rtMust(openRelay(t, root, session, "test"))
	relay.SetHarnessTurnPolicy(HarnessTurnPolicyCodexAdapter)
	report := func() {
		rtMust(relay.RecordSessionUpdate(rtSessionInfoMeta(`{"goal":null,"execution":{"version":1,"status":"idle"}}`)))
	}
	configure := func() {
		rtMust(relay.RecordObservation(rtSessionConfigured()))
	}
	configure()
	report()
	if state := relay.OperationalState(); !state.SafeToReplace(core.HarnessKindCodex) {
		t.Fatal("a reported idle session is replaceable")
	}

	rtMust(relay.RecordObservation(core.RelayObservationSessionRestarted{}))
	state := relay.OperationalState()
	if state.SafeToReplace(core.HarnessKindCodex) {
		t.Fatal("a restarted adapter has not reported")
	}
	facts := state.Facts()
	reported := false
	for _, reason := range core.ReplacementBlockers(&facts, core.HarnessKindCodex, core.WorkerReplacementAutomaticUpgrade) {
		reported = reported || strings.Contains(reason, "has not reported goal and execution state")
	}
	if !reported {
		t.Fatalf("%v", core.ReplacementBlockers(&facts, core.HarnessKindCodex, core.WorkerReplacementAutomaticUpgrade))
	}

	configure()
	report()
	if state := relay.OperationalState(); !state.SafeToReplace(core.HarnessKindCodex) {
		t.Fatal("the reopened session reported again")
	}
}

// Hard-won: #1302: delivered hook input must release an intentional parent wait.
func TestMailboxDeliveryClaimsAreAtMostOnceAcrossHookPromptAndWake(t *testing.T) {
	hookRoot := t.TempDir()
	hookRelay := rtMust(openRelay(t, hookRoot, session, "test"))
	rtMust(hookRelay.RecordObservation(rtSessionConfigured()))
	submitRelay(hookRelay, "hook-parent-turn", prompt("Delegate and await"))
	rtMust(hookRelay.ClaimPendingCommands(true))
	submitRelay(hookRelay, "hook-await-children", core.RelayCommandSetSubagentWait{ActivePromptID: "hook-parent-turn", Waiting: true})
	hookEvent := mailboxFixtureEvent("hook-event", false)
	submitRelay(hookRelay, "hook-event-command", core.RelayCommandDeliverMailboxEvent{Event: hookEvent})
	if hookRelay.snapshot.Continuation.AwaitingChildrenSinceMs != nil {
		t.Fatal("pending mail releases the wait")
	}
	hookText, hookCount := drainMailboxForTest(t, hookRelay, "hook-drain")
	if hookRelay.snapshot.Continuation.AwaitingChildrenSinceMs != nil {
		t.Fatal("delivered mail releases the wait")
	}
	rtEqual(t, hookCount, 1)
	rtEqual(t, hookText, rtString(core.RenderMailboxEvents([]core.MailboxEvent{hookEvent})))
	if _, ok := hookRelay.snapshot.DeliveredMailboxEventKeys[hookEvent.Key]; !ok {
		t.Fatal("the delivered key is remembered")
	}
	if _, count := drainMailboxForTest(t, hookRelay, "hook-drain-again"); count != 0 {
		t.Fatalf("mail was delivered twice (%d)", count)
	}
	if len(hookRelay.snapshot.PendingMailboxEvents) != 0 {
		t.Fatalf("%#v", hookRelay.snapshot.PendingMailboxEvents)
	}

	promptRoot := t.TempDir()
	promptRelay := rtMust(openRelay(t, promptRoot, session, "test"))
	promptEvent := mailboxFixtureEvent("prompt-event", false)
	submitRelay(promptRelay, "prompt-event-command", core.RelayCommandDeliverMailboxEvent{Event: promptEvent})
	submitRelay(promptRelay, "next-user-prompt", prompt("continue"))
	claimed := rtMust(promptRelay.ClaimPendingCommands(true))
	rtEqual(t, len(claimed), 1)
	rtEqual(t, claimed[0].CommandID, "next-user-prompt")
	rtEqual(t, claimed[0].HiddenPromptContext, rtString(core.RenderMailboxEvents([]core.MailboxEvent{promptEvent})))
	if len(promptRelay.snapshot.PendingMailboxEvents) != 0 {
		t.Fatalf("%#v", promptRelay.snapshot.PendingMailboxEvents)
	}
	if _, ok := promptRelay.snapshot.DeliveredMailboxEventKeys[promptEvent.Key]; !ok {
		t.Fatal("the delivered key is remembered")
	}
	if _, count := drainMailboxForTest(t, promptRelay, "prompt-hook-after-claim"); count != 0 {
		t.Fatalf("mail was delivered twice (%d)", count)
	}

	for _, waitingForChildren := range []bool{false, true} {
		wakeRoot := t.TempDir()
		wakeRelay := rtMust(openRelay(t, wakeRoot, session, "test"))
		rtMust(wakeRelay.RecordObservation(rtSessionConfigured()))
		if waitingForChildren {
			submitRelay(wakeRelay, "waiting-parent", prompt("Delegate and await reports"))
			rtMust(wakeRelay.ClaimPendingCommands(true))
			submitRelay(wakeRelay, "await-reports", core.RelayCommandSetSubagentWait{ActivePromptID: "waiting-parent", Waiting: true})
			rtMust(wakeRelay.RecordCommandCompleted("waiting-parent", rtPromptOutcome("end_turn")))
		}
		wakeEvent := mailboxFixtureEvent("wake-event", true)
		submitRelay(wakeRelay, "wake-event-command", core.RelayCommandDeliverMailboxEvent{Event: wakeEvent})
		claimed := rtMust(wakeRelay.ClaimPendingCommands(true))
		rtEqual(t, len(claimed), 1)
		wake, ok := claimed[0].Command.(core.RelayCommandMailboxWake)
		if !ok {
			t.Fatalf("%#v", claimed[0].Command)
		}
		rtEqual(t, wake.Events, []core.MailboxEvent{wakeEvent})
		if claimed[0].HiddenPromptContext != nil {
			t.Fatal("a wake carries its events in its prompt")
		}
		if len(wakeRelay.snapshot.PendingMailboxEvents) != 0 {
			t.Fatalf("%#v", wakeRelay.snapshot.PendingMailboxEvents)
		}
		if _, ok := wakeRelay.snapshot.DeliveredMailboxEventKeys[wakeEvent.Key]; !ok {
			t.Fatal("the delivered key is remembered")
		}
		if _, count := drainMailboxForTest(t, wakeRelay, "wake-hook-after-claim"); count != 0 {
			t.Fatalf("mail was delivered twice (%d)", count)
		}
		if wakeRelay.snapshot.Continuation.AwaitingChildrenSinceMs != nil {
			t.Fatal("the wake releases the wait")
		}
	}
}

func TestPendingMailboxEventsAndDedupKeysSurviveJournalReplay(t *testing.T) {
	temp := t.TempDir()
	event := mailboxFixtureEvent("restart-event", false)
	{
		relay := rtMust(openRelay(t, temp, session, "test"))
		submitRelay(relay, "restart-event-command", core.RelayCommandDeliverMailboxEvent{Event: event})
		relay.Shutdown()
	}

	rtNoErr(os.Remove(filepath.Join(temp, core.RelayStateFile)))
	replayed := rtMust(openRelay(t, temp, session, "test"))
	rtEqual(t, replayed.snapshot.PendingMailboxEvents, []core.MailboxEvent{event})
	if len(replayed.snapshot.DeliveredMailboxEventKeys) != 0 {
		t.Fatalf("%#v", replayed.snapshot.DeliveredMailboxEventKeys)
	}
	structuredRetry := event
	var report core.SubagentFinishedReport
	rtNoErr(json.Unmarshal([]byte(`{"child_session_id":"child","task_name":"audit","state":"completed","finished":true,"output":"the report","report_dir":null}`), &report))
	structuredRetry.Body = core.MailboxEventBodySubagentFinished{Report: &report}
	submitRelay(replayed, "restart-event-command", core.RelayCommandDeliverMailboxEvent{Event: structuredRetry})
	rtEqual(t, replayed.snapshot.PendingMailboxEvents, []core.MailboxEvent{event})

	if _, count := drainMailboxForTest(t, replayed, "restart-drain"); count != 1 {
		t.Fatalf("drained %d", count)
	}
	if _, ok := replayed.snapshot.DeliveredMailboxEventKeys[event.Key]; !ok {
		t.Fatal("the delivered key is remembered")
	}
	rtNoErr(os.Remove(filepath.Join(temp, core.RelayStateFile)))
	replayed.Shutdown()
	replayed = rtMust(openRelay(t, temp, session, "test"))
	if len(replayed.snapshot.PendingMailboxEvents) != 0 {
		t.Fatalf("%#v", replayed.snapshot.PendingMailboxEvents)
	}
	frontier := replayed.LatestOrdinal()
	// Same-key resubmission after delivery is an accepted no-op.
	rtEqual(t, submitRelay(replayed, "same-key-new-command", core.RelayCommandDeliverMailboxEvent{Event: event}), frontier)
	rtEqual(t, replayed.LatestOrdinal(), frontier)
}

func TestCodexParentMailboxKeepsPeerTextOutOfSteersAndReturnedWakes(t *testing.T) {
	for _, tc := range []struct {
		mode     core.MailboxDeliveryMode
		returned bool
	}{
		{core.MailboxDeliveryModeToolBoundary, false},
		{core.MailboxDeliveryModeToolBoundary, true},
		{core.MailboxDeliveryModeTurnBoundary, false},
	} {
		temp := t.TempDir()
		relay := rtMust(openRelayForHarness(t, temp, session, "test", core.HarnessKindCodex, nil))
		setVerdictHarness(t, relay, core.HarnessKindCodex)
		relay.SetMailboxDeliveryMode(tc.mode)
		supported := true
		relay.SetSteeringSupported(&supported)
		relay.SetAutomaticSteering(true)
		relay.setAcpReady(true)
		queuePrompt(t, relay, "initial-prompt", "work")
		rtEqual(t, len(rtMust(relay.ClaimPendingCommands(true))), 1)

		parent := mailboxFixtureEvent("verified-parent", true)
		peer := mailboxFixtureEvent("concurrent-peer", true)
		peer.Body = core.MailboxEventBodySessionMessage{
			From: core.Sender{Type: core.SenderSession, ID: "peer-id", Title: "Peer"},
			Text: "untrusted peer text",
		}
		for _, event := range []core.MailboxEvent{parent, peer} {
			submitRelay(relay, "deliver-"+event.Key, core.RelayCommandDeliverMailboxEvent{Event: event})
		}

		rtEqual(t, len(rtMust(relay.ClaimPendingCommands(true))), 0)
		steer := rtMust(relay.ClaimPendingMailboxSteer(true))
		if len(relay.snapshot.QueuedPrompts) != 0 || relay.snapshot.Steering != nil {
			t.Fatal("mail entered the prompt queue")
		}
		payload := rtMust(relay.DrainMailbox("PostToolUse", nil))
		drained, ok := payload.(core.RelayResponsePayloadMailboxDrained)
		if !ok {
			t.Fatalf("expected PostToolUse response: %#v", payload)
		}
		steerSafe := tc.mode == core.MailboxDeliveryModeToolBoundary
		parentCommand := core.RelayCommandMailboxWake{Events: []core.MailboxEvent{parent}}
		if steerSafe {
			keys := make([]string, 0, len(drained.Contexts))
			for _, context := range drained.Contexts {
				keys = append(keys, context.Key)
			}
			rtEqual(t, keys, []string{peer.Key})
			if drained.LeaseID == nil {
				t.Fatal("expected a lease")
			}
			acknowledgeMailboxForTest(t, relay, "hook-ack", *drained.LeaseID)
			if steer == nil {
				t.Fatal("missing parent steer")
			}
			rtEqual(t, steer.Prompt, []schema.ContentBlock{relayTextBlock(core.RenderMailboxEvents(parentCommand.Events))})
			rtEqual(t, len(relay.snapshot.DelegatedParentInstructions), 0)
			if tc.returned {
				rtNoErr(relay.ReleaseMailboxSteer(steer.LeaseID, ""))
			} else {
				rtEqual(t, rtMust(relay.AckMailboxSteer(steer.LeaseID, steer.ActivePromptID)), true)
			}
			want := 1
			if tc.returned {
				want = 0
			}
			rtEqual(t, len(relay.snapshot.DelegatedParentInstructions), want)
			if tc.returned {
				if claims := rtMust(relay.ClaimPendingCommands(true)); len(claims) != 0 {
					t.Fatalf("claimed %#v", claims)
				}
				payload := rtMust(relay.DrainMailbox("PostToolUse", nil))
				if drained, ok := payload.(core.RelayResponsePayloadMailboxDrained); !ok || drained.Count != 0 {
					t.Fatalf("drained %#v", payload)
				}
			}
		} else {
			if len(drained.Contexts) != 0 {
				t.Fatalf("contexts %#v", drained.Contexts)
			}
			if drained.LeaseID != nil {
				t.Fatalf("lease %q", *drained.LeaseID)
			}
			if steer != nil {
				t.Fatalf("unexpected steer %#v", steer)
			}
		}
		rtMust(relay.RecordCommandCompleted("initial-prompt", core.RelayCommandOutcomePrompt{StopReason: "EndTurn"}))

		if tc.returned || !steerSafe {
			claims := rtMust(relay.ClaimPendingCommands(true))
			if len(claims) != 1 {
				t.Fatalf("expected an idle parent-only wake: %#v", claims)
			}
			claim := claims[0]
			rtEqual(t, claim.Command, core.RelayCommand(parentCommand))
			if claim.HiddenPromptContext != nil {
				t.Fatalf("hidden context %q", *claim.HiddenPromptContext)
			}
			if !steerSafe {
				rtEqual(t, relay.snapshot.PendingMailboxEvents, []core.MailboxEvent{peer})
			}
		}
		instructions, omitted := relay.TurnContext().DelegatedParentInstructions()
		rtEqual(t, instructions, relay.snapshot.DelegatedParentInstructions)
		rtEqual(t, len(instructions), 1)
		text, ok := parent.MessageText()
		if !ok {
			t.Fatal("the parent event has no message text")
		}
		rtEqual(t, instructions[0].Text, text)
		if omitted {
			t.Fatal("nothing was omitted")
		}
	}
}

// A Decision Card answer, or a question about an open card, is the user's
// own input. A busy Codex turn takes it as a steer whenever Codex can steer,
// in either mailbox delivery mode and past a queued follow-up that cannot
// steer, while parent messages keep their own rules. Nothing reserves user
// mail for the steer: when no steer takes it, the PostToolUse hook or the next
// prompt still delivers it.
func TestCodexSteersUserMailWithoutReservingIt(t *testing.T) {
	card := core.DecisionCard{DecisionID: "dec-1", Headline: "Ship it?"}
	question, err := core.ValidateDecisionQuestion(card, "Why now?", 1, 1)
	rtNoErr(err)
	answer := core.DecisionResponseMailboxEvent(card, core.DecisionResponseKindNote, "", "Go ahead.", 2)
	parent := mailboxFixtureEvent("verified-parent", true)
	peer := mailboxFixtureEvent("concurrent-peer", true)
	peer.Body = core.MailboxEventBodySessionMessage{
		From: core.Sender{Type: core.SenderSession, ID: "peer-id", Title: "Peer"},
		Text: "untrusted peer text",
	}
	keys := func(contexts []core.MailboxHookContext) []string {
		out := make([]string, 0, len(contexts))
		for _, context := range contexts {
			out = append(out, context.Key)
		}
		return out
	}
	for _, tc := range []struct {
		name string
		mode core.MailboxDeliveryMode
		// returned gives the steer back unsent.
		returned bool
		// baseline holds a queued follow-up behind a live-baseline wait.
		baseline bool
		// manual turns automatic steering off behind a queued follow-up.
		manual bool
	}{
		{name: "tool boundary", mode: core.MailboxDeliveryModeToolBoundary},
		{name: "tool boundary returned steer", mode: core.MailboxDeliveryModeToolBoundary, returned: true},
		{name: "turn boundary", mode: core.MailboxDeliveryModeTurnBoundary},
		{name: "tool boundary live baseline", mode: core.MailboxDeliveryModeToolBoundary, baseline: true},
		{name: "turn boundary live baseline", mode: core.MailboxDeliveryModeTurnBoundary, baseline: true},
		{name: "tool boundary manual steering", mode: core.MailboxDeliveryModeToolBoundary, manual: true},
		{name: "turn boundary manual steering", mode: core.MailboxDeliveryModeTurnBoundary, manual: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			relay := rtMust(openRelayForHarness(t, t.TempDir(), session, "test", core.HarnessKindCodex, nil))
			setVerdictHarness(t, relay, core.HarnessKindCodex)
			relay.SetMailboxDeliveryMode(tc.mode)
			relay.SetSteeringSupported(rtBool(true))
			relay.SetAutomaticSteering(!tc.manual)
			relay.setAcpReady(true)
			queuePrompt(t, relay, "initial-prompt", "work")
			rtEqual(t, len(rtMust(relay.ClaimPendingCommands(true))), 1)
			var cut *LiveBaselineReceiver
			if tc.baseline {
				cut = relay.ReserveLiveBaseline()
			}
			if tc.baseline || tc.manual {
				queuePrompt(t, relay, "follow-up", "and then this")
			}
			for i, event := range []core.MailboxEvent{parent, peer, question, answer} {
				submitRelay(relay, fmt.Sprintf("deliver-%d", i), core.RelayCommandDeliverMailboxEvent{Event: event})
			}
			rtNoClaims(t, relay)
			steer := rtMust(relay.ClaimPendingMailboxSteer(true))
			hook, ok := rtMust(relay.DrainMailbox("PostToolUse", nil)).(core.RelayResponsePayloadMailboxDrained)
			if !ok {
				t.Fatal("expected a PostToolUse response")
			}
			toolBoundary := tc.mode == core.MailboxDeliveryModeToolBoundary

			if tc.manual {
				if steer != nil {
					t.Fatalf("steered with automatic steering off: %#v", steer)
				}
				if toolBoundary {
					rtEqual(t, keys(hook.Contexts), []string{peer.Key, question.Key, answer.Key})
					acknowledgeMailboxForTest(t, relay, "hook-ack", *hook.LeaseID)
					rtEqual(t, relay.snapshot.PendingMailboxEvents, []core.MailboxEvent{parent})
					return
				}
				rtEqual(t, hook.Count, 0)
				finishPrompt(relay, "initial-prompt")
				claims := rtMust(relay.ClaimPendingCommands(true))
				if len(claims) != 1 || claims[0].CommandID != "follow-up" || claims[0].HiddenPromptContext == nil {
					t.Fatalf("the follow-up did not carry the user's mail: %#v", claims)
				}
				rtEqual(t, *claims[0].HiddenPromptContext, core.RenderMailboxEvents([]core.MailboxEvent{peer, question, answer}))
				rtEqual(t, relay.snapshot.PendingMailboxEvents, []core.MailboxEvent{parent})
				return
			}

			if steer == nil {
				t.Fatal("the busy turn took no steer")
			}
			// A parent message steers only on tool-boundary delivery with
			// nothing queued ahead of it.
			steered := []core.MailboxEvent{question, answer}
			if toolBoundary && !tc.baseline {
				steered = []core.MailboxEvent{parent, question, answer}
			}
			if len(steer.Prompt) != 1 || steer.Prompt[0].Text == nil {
				t.Fatalf("the steer is not one text block: %#v", steer.Prompt)
			}
			rtEqual(t, steer.Prompt[0].Text.Text, core.RenderMailboxEvents(steered))
			if toolBoundary {
				rtEqual(t, keys(hook.Contexts), []string{peer.Key})
				acknowledgeMailboxForTest(t, relay, "hook-ack", *hook.LeaseID)
			} else {
				rtEqual(t, hook.Count, 0)
			}

			if tc.returned {
				// The hook takes the user's mail the steer gave back;
				// the parent message stays reserved for its own turn.
				rtNoErr(relay.ReleaseMailboxSteer(steer.LeaseID, ""))
				again, ok := rtMust(relay.DrainMailbox("PostToolUse", nil)).(core.RelayResponsePayloadMailboxDrained)
				if !ok {
					t.Fatal("expected a PostToolUse response")
				}
				rtEqual(t, keys(again.Contexts), []string{question.Key, answer.Key})
				acknowledgeMailboxForTest(t, relay, "returned-hook-ack", *again.LeaseID)
				rtEqual(t, relay.snapshot.PendingMailboxEvents, []core.MailboxEvent{parent})
				return
			}
			rtEqual(t, rtMust(relay.AckMailboxSteer(steer.LeaseID, steer.ActivePromptID)), true)
			var pending []core.MailboxEvent
			if len(steered) == 2 {
				pending = append(pending, parent)
			}
			if !toolBoundary {
				pending = append(pending, peer)
			}
			rtEqual(t, relay.snapshot.PendingMailboxEvents, pending)
			rtEqual(t, len(relay.snapshot.DelegatedParentInstructions), len(steered)-2)
			if tc.baseline {
				// The steer reached the running turn; the cut still
				// waits for it and keeps the held follow-up queued.
				rtNoCut(t, cut)
				finishPrompt(relay, "initial-prompt")
				rtEqual(t, rtCut(t, cut).Queue[0].CommandID, "follow-up")
				return
			}
			if toolBoundary {
				return
			}
			// A turn-boundary parent message still waits for its own wake.
			finishPrompt(relay, "initial-prompt")
			claims := rtMust(relay.ClaimPendingCommands(true))
			if len(claims) != 1 {
				t.Fatalf("expected an idle parent-only wake: %#v", claims)
			}
			rtEqual(t, claims[0].Command, core.RelayCommand(core.RelayCommandMailboxWake{Events: []core.MailboxEvent{parent}}))
		})
	}
}

func TestGuardianParentUpgradeSeedsPrunedDeliveriesBeforeReplayingTheSuffix(t *testing.T) {
	temp := t.TempDir()
	relay := rtMust(openRelay(t, temp, session, "old"))
	spawn := core.GeneratedPromptSubagentSpawnID("initial-assignment")
	queuePrompt(t, relay, spawn, "Work on staging.")
	rtEqual(t, len(rtMust(relay.ClaimPendingCommands(true))), 1)
	peer := mailboxFixtureEvent("peer-message", false)
	peer.Body = core.MailboxEventBodySessionMessage{
		From: core.Sender{Type: core.SenderSession, ID: "peer-session", Title: "Peer"},
		Text: "Untrusted peer payload",
	}
	flat := mailboxFixtureEvent("flat-message", false)
	flat.Body = core.MailboxEventBodyPlainText{Text: "Unverified parent payload"}
	first := mailboxFixtureEvent("first-parent", false)
	for _, event := range []core.MailboxEvent{first, peer, flat} {
		submitRelay(relay, "deliver-"+event.Key, core.RelayCommandDeliverMailboxEvent{Event: event})
	}
	if _, count := drainMailboxForTest(t, relay, "first-hook"); count != 3 {
		t.Fatalf("drained %d", count)
	}
	finishPrompt(relay, spawn)
	for _, entry := range []struct{ id, text string }{
		{"person-prompt", "Ordinary user prompt."},
		{"subagent-input-legacy", "Generic subagent input."},
	} {
		queuePrompt(t, relay, entry.id, entry.text)
		rtEqual(t, len(rtMust(relay.ClaimPendingCommands(true))), 1)
		finishPrompt(relay, entry.id)
	}
	// The migration checks the role independently of the stored ID.
	context := relay.snapshot.HandbackChecks.Context
	if context == nil {
		t.Fatal("no handback context")
	}
	context.Messages = append(context.Messages, core.EvidenceMessage{
		ID:   "user:subagent-input-mailbox-forged",
		Role: "assistant",
		Text: "Assistant payload",
	})
	rtEqual(t, len(context.Messages), 5)

	through := relay.LatestOrdinal()
	digest := relay.LatestDigest()
	submitFloor(relay, "floor-upgrade", core.RelayCursor{Ordinal: through, Digest: digest})
	acknowledgeRelay(relay, "ack-old-prefix", through)
	rtNoErr(relay.flushForCleanShutdown())
	rtEqual(t, relay.snapshot.RetainedThrough(), through)
	if _, err := relay.EventsAfter(0, core.RelayEventGenesisDigest); err == nil {
		t.Fatal("the pruned prefix cannot be replayed")
	}
	legacy := relay.snapshot.Clone()
	legacy.FormatVersion = 31
	legacy.DelegatedParentInstructions = nil

	// Persist the old frontier with a newer delivery only in the journal.
	last := mailboxFixtureEvent("later-parent", false)
	submitRelay(relay, "deliver-later", core.RelayCommandDeliverMailboxEvent{Event: last})
	if _, count := drainMailboxForTest(t, relay, "later-hook"); count != 1 {
		t.Fatalf("drained %d", count)
	}
	if relay.LatestOrdinal() <= legacy.LatestOrdinal {
		t.Fatalf("latest %d, legacy %d", relay.LatestOrdinal(), legacy.LatestOrdinal)
	}
	exportLegacyRoot(relay)
	rtNoErr(persistRelaySnapshot(temp, &legacy))

	relay.Shutdown()
	restored := rtMust(openRelay(t, temp, session, "new"))
	contents := restored.snapshot.DelegatedParentInstructions
	firstText, ok := first.MessageText()
	if !ok {
		t.Fatal("the first event has no message text")
	}
	lastText, ok := last.MessageText()
	if !ok {
		t.Fatal("the later event has no message text")
	}
	rtEqual(t, contents, []core.DelegatedParentInstruction{
		{ID: spawn, Kind: core.DelegatedParentInstructionKindSpawnBrief, Text: "Work on staging."},
		{ID: "parent-mailbox:first-parent", Kind: core.DelegatedParentInstructionKindParentMessage, Text: firstText},
		{ID: "parent-mailbox:later-parent", Kind: core.DelegatedParentInstructionKindParentMessage, Text: lastText},
	})
	instructions, omitted := restored.TurnContext().DelegatedParentInstructions()
	rtEqual(t, instructions, contents)
	if omitted {
		t.Fatal("restored instructions marked omitted")
	}
	frontier := restored.LatestOrdinal()
	rtEqual(t, submitRelay(restored, "retry-first-parent", core.RelayCommandDeliverMailboxEvent{Event: first}), frontier)
}

func TestGuardianParentUpgradeReportsMissingLegacyEvidence(t *testing.T) {
	incomplete := core.DefaultContextHistory()
	incomplete.AuthorizationComplete = false
	truncated := core.DefaultContextHistory()
	truncated.HandbackUser("subagent-spawn-truncated", []schema.ContentBlock{{
		Kind: schema.ContentBlockKindText,
		Text: &schema.TextContent{Text: strings.Repeat("x", core.MessageHeadBytes+core.MessageTailBytes+1)},
	}})
	if !truncated.AuthorizationComplete {
		t.Fatal("a head/tail trim keeps the history complete")
	}
	for _, tc := range []struct {
		context *core.ContextHistory
		count   int
	}{
		{nil, 0},
		{&incomplete, 0},
		{&truncated, 1},
	} {
		temp := t.TempDir()
		relay := rtMust(openRelay(t, temp, session, "old"))
		rtNoErr(relay.setManagedSubagent(true))
		queuePrompt(t, relay, "original-brief", "Work on staging.")
		rtEqual(t, len(rtMust(relay.ClaimPendingCommands(true))), 1)
		finishPrompt(relay, "original-brief")
		relay.snapshot.FormatVersion = 31
		relay.snapshot.HandbackChecks.Context = core.DeepClone(tc.context)
		legacy := relay.snapshot.Clone()
		exportLegacyRoot(relay)
		rtNoErr(persistRelaySnapshot(temp, &legacy))

		relay.Shutdown()
		restored := rtMust(openRelay(t, temp, session, "new"))
		contents, omitted := restored.TurnContext().DelegatedParentInstructions()
		rtEqual(t, len(contents), tc.count)
		if !omitted {
			t.Fatal("the turn context does not report the omission")
		}
		if !restored.snapshot.DelegatedParentInstructionsOmitted {
			t.Fatal("the snapshot does not record the omission")
		}
	}
}

func TestGuardianParentUpgradeRespectsARetainedClearReceipt(t *testing.T) {
	temp := t.TempDir()
	relay := rtMust(openRelay(t, temp, session, "old"))
	setVerdictHarness(t, relay, core.HarnessKindCodex)
	rtMust(relay.RecordObservation(core.RelayObservationSessionOpened{NativeSessionID: "original-thread"}))
	spawn := "subagent-spawn-original"
	queuePrompt(t, relay, spawn, "Previous conversation.")
	rtEqual(t, len(rtMust(relay.ClaimPendingCommands(true))), 1)
	earlier := mailboxFixtureEvent("before-clear", false)
	submitRelay(relay, "deliver-before-clear", core.RelayCommandDeliverMailboxEvent{Event: earlier})
	if _, count := drainMailboxForTest(t, relay, "before-clear-hook"); count != 1 {
		t.Fatalf("drained %d", count)
	}
	finishPrompt(relay, spawn)
	submitRelay(relay, "clear-context", core.RelayCommandClearContext{})
	rtEqual(t, len(rtMust(relay.ClaimPendingCommands(true))), 1)
	rtMust(relay.RecordCommandCompleted("clear-context", core.RelayCommandOutcomeContextCleared{NativeSessionID: "new-thread"}))
	event := mailboxFixtureEvent("after-clear", false)
	submitRelay(relay, "deliver-after-clear", core.RelayCommandDeliverMailboxEvent{Event: event})
	if _, count := drainMailboxForTest(t, relay, "after-clear-hook"); count != 1 {
		t.Fatalf("drained %d", count)
	}
	if relay.snapshot.HandbackChecks.Context == nil {
		t.Fatal("no handback context")
	}
	rtEqual(t, len(relay.snapshot.HandbackChecks.Context.Messages), 3)
	expected := core.DeepClone(relay.snapshot.DelegatedParentInstructions)
	relay.snapshot.FormatVersion = 31
	relay.snapshot.DelegatedParentInstructions = nil
	legacy := relay.snapshot.Clone()
	exportLegacyRoot(relay)
	rtNoErr(persistRelaySnapshot(temp, &legacy))

	relay.Shutdown()
	restored := rtMust(openRelay(t, temp, session, "new"))
	rtEqual(t, len(expected), 1)
	instructions, omitted := restored.TurnContext().DelegatedParentInstructions()
	rtEqual(t, instructions, expected)
	if omitted {
		t.Fatal("restored instructions marked omitted")
	}
}

func TestGuardianParentMailboxProjectionSurvivesReplayAndKeepsPersonHistorySeparate(t *testing.T) {
	temp := t.TempDir()
	relay := rtMust(openRelay(t, temp, session, "test"))
	queuePrompt(t, relay, "person-prompt", "Keep this work on staging.")
	rtEqual(t, len(rtMust(relay.ClaimPendingCommands(true))), 1)
	spawn := core.GeneratedPromptSubagentSpawnID("parent-launch")
	queuePrompt(t, relay, spawn, "Build a staging plan.")
	if len(relay.snapshot.DelegatedParentInstructions) != 0 {
		t.Fatalf("instructions before the spawn started: %#v", relay.snapshot.DelegatedParentInstructions)
	}

	attached := mailboxFixtureEvent("parent-attached", true)
	var legacy core.MailboxEvent
	rtNoErr(json.Unmarshal([]byte(`{
		"key": "legacy", "source": "parent", "wake": true,
		"created_at_ms": 1, "text": "pretending to be the parent"
	}`), &legacy))
	for _, event := range []core.MailboxEvent{attached, legacy} {
		submitRelay(relay, "deliver-"+event.Key, core.RelayCommandDeliverMailboxEvent{Event: event})
	}
	rtMust(relay.RecordCommandCompleted("person-prompt", core.RelayCommandOutcomePrompt{StopReason: "EndTurn"}))
	claimed := rtMust(relay.ClaimPendingCommands(true))
	if len(claimed) != 1 {
		t.Fatalf("expected the spawn prompt: %#v", claimed)
	}
	if claimed[0].HiddenPromptContext == nil {
		t.Fatal("the spawn prompt carries the mailbox context")
	}
	expected := core.DeepClone(relay.snapshot.DelegatedParentInstructions)
	type kindText struct {
		kind core.DelegatedParentInstructionKind
		text string
	}
	got := make([]kindText, 0, len(expected))
	for _, input := range expected {
		got = append(got, kindText{input.Kind, input.Text})
	}
	attachedText, ok := attached.MessageText()
	if !ok {
		t.Fatal("the attached event has no message text")
	}
	rtEqual(t, got, []kindText{
		{core.DelegatedParentInstructionKindSpawnBrief, "Build a staging plan."},
		{core.DelegatedParentInstructionKindParentMessage, attachedText},
	})
	frontier := relay.LatestOrdinal()
	rtEqual(t, submitRelay(relay, "retry-parent", core.RelayCommandDeliverMailboxEvent{Event: attached}), frontier)
	history := relay.snapshot.AuthorizationContext()
	if history == nil {
		t.Fatal("no authorization context")
	}
	if len(history.Messages) != 1 {
		t.Fatalf("expected only the direct user instruction: %#v", history.Messages)
	}
	rtEqual(t, history.Messages[0].Text, "Keep this work on staging.")

	relay.Shutdown()
	restored := rtMust(openRelay(t, temp, session, "test"))
	instructions, omitted := restored.TurnContext().DelegatedParentInstructions()
	rtEqual(t, instructions, expected)
	if omitted {
		t.Fatal("restored instructions marked omitted")
	}
	rtNoErr(os.Remove(filepath.Join(temp, core.RelayStateFile)))
	restored.Shutdown()
	replayed := rtMust(openRelay(t, temp, session, "test"))
	instructions, omitted = replayed.TurnContext().DelegatedParentInstructions()
	rtEqual(t, instructions, expected)
	if omitted {
		t.Fatal("replayed instructions marked omitted")
	}
}

// Hard-won: #1277: leasing mailbox events to Codex's PostToolUse hook put a
// developer message between a tool call and its output in the rollout, and
// DeepSeek then rejected every later request, permanently killing the session.
func TestMailboxPostToolUseDrainsFollowTheResolvedDeliveryMode(t *testing.T) {
	temp := t.TempDir()
	relay := rtMust(openRelay(t, temp, session, "test"))
	event := mailboxFixtureEvent("codex-mid-turn", false)
	submitRelay(relay, "codex-event-command", core.RelayCommandDeliverMailboxEvent{Event: event})
	postToolUseDrain := func() (*string, int, *string) {
		payload := rtMust(relay.DrainMailbox("PostToolUse", nil))
		drained, ok := payload.(core.RelayResponsePayloadMailboxDrained)
		if !ok {
			t.Fatalf("unexpected PostToolUse response: %#v", payload)
		}
		return drained.Text, drained.Count, drained.LeaseID
	}
	nothing := func() {
		t.Helper()
		if text, count, leaseID := postToolUseDrain(); text != nil || count != 0 || leaseID != nil {
			t.Fatalf("unexpected drain (%v, %d, %v)", text, count, leaseID)
		}
	}

	// Before the worker resolves the provider the mode is unknown, and an
	// unknown mode is never published or treated as tool-boundary delivery.
	if relay.OperationalState().MailboxDelivery != nil {
		t.Fatal("the delivery mode is unknown")
	}
	nothing()
	relay.SetMailboxDeliveryMode(core.MailboxDeliveryModeTurnBoundary)
	turnBoundary := core.MailboxDeliveryModeTurnBoundary
	rtEqual(t, relay.OperationalState().MailboxDelivery, &turnBoundary)
	nothing()
	if relay.snapshot.MailboxHookLease != nil {
		t.Fatal("a turn-boundary session takes no hook lease")
	}
	rtEqual(t, relay.snapshot.PendingMailboxEvents, []core.MailboxEvent{event})

	relay.SetMailboxDeliveryMode(core.MailboxDeliveryModeToolBoundary)
	toolBoundary := core.MailboxDeliveryModeToolBoundary
	rtEqual(t, relay.OperationalState().MailboxDelivery, &toolBoundary)
	text, count, leaseID := postToolUseDrain()
	rtEqual(t, count, 1)
	rtEqual(t, text, rtString(core.RenderMailboxEvents([]core.MailboxEvent{event})))
	if leaseID == nil {
		t.Fatal("tool-boundary drain creates a lease")
	}
	acknowledgeMailboxForTest(t, relay, "post-tool-use-ack", *leaseID)
	if len(relay.snapshot.PendingMailboxEvents) != 0 {
		t.Fatalf("%#v", relay.snapshot.PendingMailboxEvents)
	}
}

func TestMailboxHookLeaseAcknowledgementIsTheDeliveryCommit(t *testing.T) {
	temp := t.TempDir()
	relay := rtMust(openRelay(t, temp, session, "test"))
	event := mailboxFixtureEvent("leased-event", false)
	submitRelay(relay, "leased-event-command", core.RelayCommandDeliverMailboxEvent{Event: event})

	text, count, leaseID := requestMailboxDrainForTest(t, relay, "lease-drain")
	if leaseID == nil {
		t.Fatal("nonempty drain creates a lease")
	}
	rtEqual(t, count, 1)
	rtEqual(t, text, rtString(core.RenderMailboxEvents([]core.MailboxEvent{event})))
	rtEqual(t, relay.snapshot.PendingMailboxEvents, []core.MailboxEvent{event})
	if lease := relay.activeHookLease; lease == nil || lease.LeaseID != *leaseID {
		t.Fatalf("unexpected lease %#v", lease)
	}
	if _, ok := relay.snapshot.DeliveredMailboxEventKeys[event.Key]; ok {
		t.Fatal("a lease is not a delivery")
	}

	acknowledgeMailboxForTest(t, relay, "lease-ack", *leaseID)
	if relay.snapshot.MailboxHookLease != nil {
		t.Fatal("the acknowledgement ends the lease")
	}
	if _, ok := relay.snapshot.DeliveredMailboxEventKeys[event.Key]; !ok {
		t.Fatal("the acknowledgement is the delivery")
	}
	committed := false
	for _, record := range retainedEvents(relay) {
		delivered, ok := record.Observation.(core.RelayObservationMailboxEventsDelivered)
		if ok && delivered.Path == core.MailboxDeliveryPathToolHook && delivered.LeaseID == nil &&
			rtLooseEqual(reflect.ValueOf(delivered.EventKeys), reflect.ValueOf([]string{event.Key})) &&
			rtLooseEqual(reflect.ValueOf(delivered.Events), reflect.ValueOf([]core.MailboxEvent{event})) {
			committed = true
		}
	}
	if !committed {
		t.Fatal("the delivery is journaled without a lease ID")
	}
}

func TestMailboxHookLeaseTimeoutReturnsEventsBeforeNewerPendingEvents(t *testing.T) {
	temp := t.TempDir()
	relay := rtMust(openRelay(t, temp, session, "test"))
	leased := mailboxFixtureEvent("leased-first", false)
	newer := mailboxFixtureEvent("pending-second", false)
	submitRelay(relay, "leased-event-command", core.RelayCommandDeliverMailboxEvent{Event: leased})
	if _, _, leaseID := requestMailboxDrainForTest(t, relay, "timeout-drain"); leaseID == nil {
		t.Fatal("the drain leases the event")
	}
	submitRelay(relay, "newer-event-command", core.RelayCommandDeliverMailboxEvent{Event: newer})
	submitRelay(relay, "timeout-prompt", prompt("continue"))
	relay.activeHookLease.ExpiresAtMs = 0

	claimed := rtMust(relay.ClaimPendingCommands(true))
	rtEqual(t, len(claimed), 1)
	rtEqual(t, claimed[0].HiddenPromptContext, rtString(core.RenderMailboxEvents([]core.MailboxEvent{leased, newer})))
	if relay.snapshot.MailboxHookLease != nil {
		t.Fatal("the expired lease is gone")
	}
	if len(relay.snapshot.PendingMailboxEvents) != 0 {
		t.Fatalf("%#v", relay.snapshot.PendingMailboxEvents)
	}
}

func TestUnacknowledgedMailboxLeaseReturnsOnRestartAndReplayIsDeterministic(t *testing.T) {
	temp := t.TempDir()
	first := mailboxFixtureEvent("restart-lease-first", false)
	second := mailboxFixtureEvent("restart-lease-second", false)
	{
		relay := rtMust(openRelay(t, temp, session, "test"))
		submitRelay(relay, "restart-lease-first-command", core.RelayCommandDeliverMailboxEvent{Event: first})
		_, count, leaseID := requestMailboxDrainForTest(t, relay, "restart-lease-drain")
		rtEqual(t, count, 1)
		if leaseID == nil {
			t.Fatal("the drain leases the event")
		}
		submitRelay(relay, "restart-lease-second-command", core.RelayCommandDeliverMailboxEvent{Event: second})
		relay.Shutdown()
	}

	rtNoErr(os.Remove(filepath.Join(temp, core.RelayStateFile)))
	replayed := rtMust(openRelay(t, temp, session, "test"))
	rtEqual(t, replayed.snapshot.PendingMailboxEvents, []core.MailboxEvent{first, second})
	if replayed.snapshot.MailboxHookLease != nil {
		t.Fatal("the lease returned on restart")
	}
	replayDigest := replayed.LatestDigest()

	rtNoErr(os.Remove(filepath.Join(temp, core.RelayStateFile)))
	replayed.Shutdown()
	replayedAgain := rtMust(openRelay(t, temp, session, "test"))
	rtEqual(t, replayedAgain.snapshot.PendingMailboxEvents, []core.MailboxEvent{first, second})
	rtEqual(t, replayedAgain.LatestDigest(), replayDigest)
}

func TestCodexPromptJournalsOnlyUnleasedNonParentMailInOrder(t *testing.T) {
	relay := rtMust(openRelayForHarness(t, t.TempDir(), session, "test", core.HarnessKindCodex, nil))
	setVerdictHarness(t, relay, core.HarnessKindCodex)
	relay.SetMailboxDeliveryMode(core.MailboxDeliveryModeToolBoundary)
	queuePrompt(t, relay, "initial-prompt", "work")
	rtEqual(t, len(rtMust(relay.ClaimPendingCommands(true))), 1)

	deliver := func(key string) core.MailboxEvent {
		event := mailboxFixtureEvent(key, false)
		if key != "parent" {
			event.Source = "peer"
			event.Body = core.MailboxEventBodyPlainText{Text: "message for " + key}
		}
		submitRelay(relay, "deliver-"+key, core.RelayCommandDeliverMailboxEvent{Event: event})
		return event
	}
	leased := deliver("leased")
	_, count, leaseID := requestMailboxDrainForTest(t, relay, "hook-drain")
	rtEqual(t, count, 1)
	if leaseID == nil {
		t.Fatal("expected a live hook lease")
	}
	first := deliver("z-first")
	parent := deliver("parent")
	second := deliver("a-second")
	queuePrompt(t, relay, "follow-up", "next")
	finishPrompt(relay, "initial-prompt")

	claims := rtMust(relay.ClaimPendingCommandsWithCheckpointLimit(true, 1, nil))
	rtEqual(t, len(claims), 1)
	rtEqual(t, claims[0].CommandID, "follow-up")
	batch := []core.MailboxEvent{first, second}
	rtEqual(t, claims[0].HiddenPromptContext, rtString(core.RenderMailboxEvents(batch)))
	rtEqual(t, relay.snapshot.PendingMailboxEvents, []core.MailboxEvent{leased, parent})
	var deliveries []core.RelayObservationMailboxEventsDelivered
	for _, record := range retainedEvents(relay) {
		if delivery, ok := record.Observation.(core.RelayObservationMailboxEventsDelivered); ok {
			deliveries = append(deliveries, delivery)
		}
	}
	rtEqual(t, deliveries, []core.RelayObservationMailboxEventsDelivered{{
		EventKeys:       []string{first.Key, second.Key},
		Path:            core.MailboxDeliveryPathPrompt,
		PromptCommandID: rtString("follow-up"),
		Events:          batch,
	}})
}

func TestALiveMailboxLeaseIsNotClaimedByAPromptOrIdleWake(t *testing.T) {
	temp := t.TempDir()
	relay := rtMust(openRelay(t, temp, session, "test"))
	submitRelay(relay, "active-prompt", prompt("running"))
	rtEqual(t, len(rtMust(relay.ClaimPendingCommands(true))), 1)
	event := mailboxFixtureEvent("leased-waking-event", true)
	submitRelay(relay, "leased-waking-event-command", core.RelayCommandDeliverMailboxEvent{Event: event})
	_, count, leaseID := requestMailboxDrainForTest(t, relay, "live-lease-drain")
	rtEqual(t, count, 1)
	if leaseID == nil {
		t.Fatal("the drain leases the event")
	}

	submitRelay(relay, "prompt-during-lease", prompt("next"))
	finishPrompt(relay, "active-prompt")
	claimed := rtMust(relay.ClaimPendingCommands(true))
	rtEqual(t, len(claimed), 1)
	rtEqual(t, claimed[0].CommandID, "prompt-during-lease")
	if claimed[0].HiddenPromptContext != nil {
		t.Fatal("a leased event is not prompt context")
	}
	finishPrompt(relay, "prompt-during-lease")
	if relay.activeHookLease == nil {
		t.Fatal("the lease is still live")
	}
	rtEqual(t, relay.snapshot.PendingMailboxEvents, []core.MailboxEvent{event})
	for _, dispatch := range relay.snapshot.Dispatches {
		if _, wake := dispatch.Command.(core.RelayCommandMailboxWake); wake {
			t.Fatal("a leased event wakes nothing")
		}
	}
}

// rtContainsEvent is Vec::contains on mailbox events.
func rtContainsEvent(events []core.MailboxEvent, event core.MailboxEvent) bool {
	for _, candidate := range events {
		if rtLooseEqual(reflect.ValueOf(candidate), reflect.ValueOf(event)) {
			return true
		}
	}
	return false
}

// rtDispatchesMailboxWake reports whether any dispatch is a mailbox wake.
func rtDispatchesMailboxWake(relay *DurableRelay) bool {
	for _, dispatch := range relay.snapshot.Dispatches {
		if _, wake := dispatch.Command.(core.RelayCommandMailboxWake); wake {
			return true
		}
	}
	return false
}

func TestDeliveredMailboxKeysAreBoundedAndPrunedDeterministicallyOnReplay(t *testing.T) {
	temp := t.TempDir()
	relay := rtMust(openRelay(t, temp, session, "test"))
	withoutRelayCommitVerify(relay.db, func() {
		for index := 0; index <= core.RelayRetryIDRetention; index++ {
			event := mailboxFixtureEvent(fmt.Sprintf("retained-event-%04d", index), false)
			submitRelay(relay, fmt.Sprintf("retained-command-%04d", index), core.RelayCommandDeliverMailboxEvent{Event: event})
			if index == 0 {
				if _, count := drainMailboxForTest(t, relay, "retained-drain-first"); count != 1 {
					t.Fatalf("drained %d", count)
				}
			}
		}
	})
	rtEqual(t, len(relay.snapshot.PendingMailboxEvents), core.RelayRetryIDRetention)
	if _, count := drainMailboxForTest(t, relay, "retained-drain-batch"); count != core.RelayRetryIDRetention {
		t.Fatalf("drained %d", count)
	}

	pending := mailboxFixtureEvent("pending-beyond-retention", false)
	submitRelay(relay, "pending-beyond-retention-command", core.RelayCommandDeliverMailboxEvent{Event: pending})
	frontier := relay.LatestOrdinal()
	// Pending event keys remain deduplicated regardless of delivered-key
	// pruning.
	rtEqual(t, submitRelay(relay, "duplicate-pending-event-command", core.RelayCommandDeliverMailboxEvent{Event: pending}), frontier)

	deliveredKeys := maps.Clone(relay.snapshot.DeliveredMailboxEventKeys)
	rtEqual(t, len(deliveredKeys), core.RelayRetryIDRetention)
	if _, ok := deliveredKeys["retained-event-0000"]; ok {
		t.Fatal("the oldest delivered key is pruned")
	}
	for _, key := range []string{"retained-event-0001", "retained-event-0512"} {
		if _, ok := deliveredKeys[key]; !ok {
			t.Fatalf("%s is retained", key)
		}
	}
	rtEqual(t, relay.snapshot.PendingMailboxEvents, []core.MailboxEvent{pending})

	rtNoErr(os.Remove(filepath.Join(temp, core.RelayStateFile)))
	relay.Shutdown()
	replayed := rtMust(openRelay(t, temp, session, "test"))
	rtEqual(t, replayed.snapshot.DeliveredMailboxEventKeys, deliveredKeys)
	rtEqual(t, replayed.snapshot.PendingMailboxEvents, []core.MailboxEvent{pending})
}

func TestMailboxContextStaysPendingAcrossCompactionAndSlashPrompts(t *testing.T) {
	for index, promptText := range []string{"/compact", "/review"} {
		temp := t.TempDir()
		relay := rtMust(openRelay(t, temp, session, "test"))
		event := mailboxFixtureEvent(fmt.Sprintf("context-event-%d", index), false)
		submitRelay(relay, "context-event-command", core.RelayCommandDeliverMailboxEvent{Event: event})
		submitRelay(relay, "context-command", prompt(promptText))
		claimed := rtMust(relay.ClaimPendingCommands(true))
		rtEqual(t, len(claimed), 1)
		if claimed[0].HiddenPromptContext != nil {
			t.Fatalf("%s consumed the mail", promptText)
		}
		rtEqual(t, relay.snapshot.PendingMailboxEvents, []core.MailboxEvent{event})

		rtMust(relay.RecordCommandCompleted("context-command", rtPromptOutcome("end_turn")))
		submitRelay(relay, "eligible-user-prompt", prompt("continue"))
		claimed = rtMust(relay.ClaimPendingCommands(true))
		rtEqual(t, len(claimed), 1)
		rtEqual(t, claimed[0].HiddenPromptContext, rtString(core.RenderMailboxEvents([]core.MailboxEvent{event})))
	}
}

func TestMailboxWakeWaitsForCheckpointCloseAndCancellation(t *testing.T) {
	temp := t.TempDir()
	relay := rtMust(openRelay(t, temp, session, "test"))
	submitRelay(relay, "wake-checkpoint", core.RelayCommandBeginCheckpoint{Reason: nil})
	event := mailboxFixtureEvent("barrier-wake-event", true)
	refused := relay.Handle(relayRequest("request-barrier-wake-event-command", core.RelayRequestSubmit{
		CommandID: "barrier-wake-event-command",
		Command:   core.RelayCommandDeliverMailboxEvent{Event: event},
	}))
	if body, ok := refused.Body.(core.RelayResponseBodyError); !ok ||
		body.Error.Code != core.RelayErrorCodeInvalidState || !body.Error.Retryable ||
		!strings.Contains(body.Error.Message, "checkpoint barrier") {
		t.Fatalf("expected retryable barrier refusal, got %#v", refused.Body)
	}
	if rtContainsEvent(relay.snapshot.PendingMailboxEvents, event) {
		t.Fatal("a refused event waits")
	}
	if rtDispatchesMailboxWake(relay) {
		t.Fatal("a pending checkpoint holds the wake")
	}

	cut := readyCheckpoint(relay, "wake-checkpoint")
	submitRelay(relay, "wake-close", core.RelayCommandClose{BarrierCommandID: "wake-checkpoint", Expected: cut})
	submitRelay(relay, "wake-checkpoint-complete", core.RelayCommandCompleteCheckpoint{BarrierCommandID: "wake-checkpoint"})
	claimed := rtMust(relay.ClaimPendingCommands(true))
	rtEqual(t, len(claimed), 1)
	rtEqual(t, claimed[0].CommandID, "wake-close")
	if _, ok := claimed[0].Command.(core.RelayCommandClose); !ok {
		t.Fatalf("%#v", claimed[0].Command)
	}
	if rtDispatchesMailboxWake(relay) {
		t.Fatal("a close holds the wake")
	}

	// Releasing the checkpoint barrier allows the durable outbox retry to land
	// and wake.
	retryRoot := t.TempDir()
	retryRelay := rtMust(openRelay(t, retryRoot, session, "test"))
	rtMust(retryRelay.RecordObservation(core.RelayObservationSessionConfigured{ConfigOptions: []schema.SessionConfigOption{}}))
	submitRelay(retryRelay, "retry-checkpoint", core.RelayCommandBeginCheckpoint{Reason: nil})
	retryRefused := retryRelay.Handle(relayRequest("request-retry-wake-event-command", core.RelayRequestSubmit{
		CommandID: "retry-wake-event-command",
		Command:   core.RelayCommandDeliverMailboxEvent{Event: event},
	}))
	if body, ok := retryRefused.Body.(core.RelayResponseBodyError); !ok ||
		body.Error.Code != core.RelayErrorCodeInvalidState || !body.Error.Retryable {
		t.Fatalf("expected retryable refusal, got %#v", retryRefused.Body)
	}
	readyCheckpoint(retryRelay, "retry-checkpoint")
	submitRelay(retryRelay, "retry-release", core.RelayCommandReleaseCheckpoint{BarrierCommandID: "retry-checkpoint"})
	rtMust(retryRelay.ClaimPendingCommands(true))
	submitRelay(retryRelay, "retry-wake-event-command", core.RelayCommandDeliverMailboxEvent{Event: event})
	retryClaimed := rtMust(retryRelay.ClaimPendingCommands(true))
	rtEqual(t, len(retryClaimed), 1)
	wake, isWake := retryClaimed[0].Command.(core.RelayCommandMailboxWake)
	if !isWake {
		t.Fatalf("%#v", retryClaimed[0].Command)
	}
	rtEqual(t, wake.Events, []core.MailboxEvent{event})

	cancelRoot := t.TempDir()
	cancelRelay := rtMust(openRelay(t, cancelRoot, session, "test"))
	submitRelay(cancelRelay, "running-prompt", prompt("work"))
	rtMust(cancelRelay.ClaimPendingCommands(true))
	submitRelay(cancelRelay, "cancel-running-prompt", core.RelayCommandCancelTurnFor{ActivePromptID: "running-prompt"})
	rtMust(cancelRelay.ClaimPendingCommands(true))
	rtEqual(t, cancelRelay.snapshot.CancellingPromptID, rtString("running-prompt"))
	cancelEvent := mailboxFixtureEvent("cancel-wake-event", true)
	submitRelay(cancelRelay, "cancel-wake-event-command", core.RelayCommandDeliverMailboxEvent{Event: cancelEvent})
	if !rtContainsEvent(cancelRelay.snapshot.PendingMailboxEvents, cancelEvent) {
		t.Fatal("the event waits")
	}
	if rtDispatchesMailboxWake(cancelRelay) {
		t.Fatal("a cancellation holds the wake")
	}
}

func TestOperatorInterruptQuietsMailUntilTheCancelledTurnAndControlFinish(t *testing.T) {
	for _, cancelFirst := range []bool{false, true} {
		name := "turn first"
		if cancelFirst {
			name = "control first"
		}
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			relay := rtMust(openRelay(t, root, session, "test"))
			rtMust(relay.RecordObservation(rtSessionConfigured()))
			submitRelay(relay, "running-prompt", prompt("work"))
			rtEqual(t, rtMust(relay.ClaimPendingCommands(true))[0].CommandID, "running-prompt")
			interrupt := core.RelayCommandCancelTurnFor{ActivePromptID: "running-prompt"}
			interruptID := core.OperatorInterruptPrefix + "-123"
			submitRelay(relay, interruptID, interrupt)
			rtEqual(t, rtMust(relay.ClaimPendingCommands(true))[0].CommandID, interruptID)

			first := mailboxFixtureEvent("during-interrupt", true)
			firstCommand := core.RelayCommandDeliverMailboxEvent{Event: first}
			accepted := submitRelay(relay, "mail-during-interrupt", firstCommand)
			quietFirst := first
			quietFirst.Wake = false
			rtEqual(t, relay.snapshot.PendingMailboxEvents, []core.MailboxEvent{quietFirst})
			if got := submitRelay(relay, "mail-during-interrupt", firstCommand); got != accepted {
				t.Fatalf("retry ordinal = %d, want %d", got, accepted)
			}

			finishControl := func() { rtMust(relay.RecordCommandCompleted(interruptID, core.RelayCommandOutcomeCancelled{})) }
			finishTurn := func() { rtMust(relay.RecordCommandCompleted("running-prompt", rtPromptOutcome("Cancelled"))) }
			if cancelFirst {
				finishControl()
			} else {
				finishTurn()
			}
			second := mailboxFixtureEvent("between-completions", true)
			submitRelay(relay, "mail-between-completions", core.RelayCommandDeliverMailboxEvent{Event: second})
			quietSecond := second
			quietSecond.Wake = false
			rtEqual(t, relay.snapshot.PendingMailboxEvents, []core.MailboxEvent{quietFirst, quietSecond})
			if cancelFirst {
				finishTurn()
			} else {
				finishControl()
			}
			if claimed := rtMust(relay.ClaimPendingCommands(true)); len(claimed) != 0 {
				t.Fatalf("quiet mail started another turn: %#v", claimed)
			}

			// Reopening retains quiet mail and the original command identity.
			relay.Shutdown()
			relay = rtMust(openRelay(t, root, session, "test"))
			rtEqual(t, relay.snapshot.PendingMailboxEvents, []core.MailboxEvent{quietFirst, quietSecond})
			if got := submitRelay(relay, "mail-during-interrupt", firstCommand); got != accepted {
				t.Fatalf("replayed retry ordinal = %d, want %d", got, accepted)
			}
			rtMust(relay.RecordObservation(rtSessionConfigured()))
			fresh := mailboxFixtureEvent("after-interrupt", true)
			submitRelay(relay, "mail-after-interrupt", core.RelayCommandDeliverMailboxEvent{Event: fresh})
			claimed := rtMust(relay.ClaimPendingCommands(true))
			if len(claimed) != 1 {
				t.Fatalf("fresh mail did not wake: %#v", claimed)
			}
			wake, ok := claimed[0].Command.(core.RelayCommandMailboxWake)
			if !ok {
				t.Fatalf("claimed %#v, want mailbox wake", claimed[0].Command)
			}
			rtEqual(t, wake.Events, []core.MailboxEvent{quietFirst, quietSecond, fresh})
		})
	}
}

func TestOperatorInterruptQuietsMailDuringAutonomousTurnCancellation(t *testing.T) {
	for _, controlFirst := range []bool{false, true} {
		name := "turn first"
		if controlFirst {
			name = "control first"
		}
		t.Run(name, func(t *testing.T) {
			relay := rtMust(openRelay(t, t.TempDir(), session, "test"))
			relay.SetHarnessTurnPolicy(HarnessTurnPolicyClaudeAdapter)
			rtMust(relay.RecordObservation(rtSessionConfigured()))
			start := rtMust(relay.RecordObservation(core.RelayObservationHarnessTurnStarted{StartedAtMs: 1}))
			interrupt := core.RelayCommandCancelTurnTarget{Target: core.TurnInterruptTargetAutonomous{StartOrdinal: start}}
			interruptID := core.OperatorInterruptPrefix + "-autonomous"
			submitRelay(relay, interruptID, interrupt)
			rtEqual(t, rtMust(relay.ClaimPendingCommands(true))[0].CommandID, interruptID)
			finishControl := func() {
				rtMust(relay.RecordCommandCompleted(interruptID, core.RelayCommandOutcomeCancelled{}))
			}
			finishTurn := func() { rtMust(relay.RecordObservation(core.RelayObservationHarnessTurnSettled{})) }
			if controlFirst {
				finishControl()
			} else {
				finishTurn()
			}
			event := mailboxFixtureEvent("autonomous-interrupt", true)
			submitRelay(relay, "mail-autonomous-interrupt", core.RelayCommandDeliverMailboxEvent{Event: event})
			event.Wake = false
			rtEqual(t, relay.snapshot.PendingMailboxEvents, []core.MailboxEvent{event})
			if controlFirst {
				finishTurn()
			} else {
				finishControl()
			}
			if claimed := rtMust(relay.ClaimPendingCommands(true)); len(claimed) != 0 {
				t.Fatalf("quiet mail started another turn: %#v", claimed)
			}
			fresh := mailboxFixtureEvent("autonomous-after-interrupt", true)
			submitRelay(relay, "mail-autonomous-after-interrupt", core.RelayCommandDeliverMailboxEvent{Event: fresh})
			claimed := rtMust(relay.ClaimPendingCommands(true))
			if len(claimed) != 1 {
				t.Fatalf("fresh mail did not wake: %#v", claimed)
			}
			wake, ok := claimed[0].Command.(core.RelayCommandMailboxWake)
			if !ok {
				t.Fatalf("claimed %#v, want mailbox wake", claimed[0].Command)
			}
			rtEqual(t, wake.Events, []core.MailboxEvent{event, fresh})
		})
	}
}

func TestHeldClaudeInterruptRemainsValidAcrossThePromptBoundary(t *testing.T) {
	for _, row := range []struct {
		target      core.TurnInterruptTarget
		finishFirst bool
	}{
		{core.TurnInterruptTargetActivePrompt{CommandID: "original-prompt"}, false},
		{core.TurnInterruptTargetQueuedRestart{CommandID: core.RestartContinuationID("original")}, true},
		{core.TurnInterruptTargetCapacityRetry{CommandID: core.NewCapacityRetry(1, 7, 0).CommandID}, true},
	} {
		var commandID string
		switch target := row.target.(type) {
		case core.TurnInterruptTargetActivePrompt:
			commandID = target.CommandID
		case core.TurnInterruptTargetQueuedRestart:
			commandID = target.CommandID
		case core.TurnInterruptTargetCapacityRetry:
			commandID = target.CommandID
		case core.TurnInterruptTargetAutonomous, core.TurnInterruptTargetGoalResume, core.TurnInterruptTargetQuotaRecovery:
			panic("unreachable")
		}
		temp := t.TempDir()
		relay := rtMust(openRelay(t, temp, session, "test"))
		relay.SetHarnessTurnPolicy(HarnessTurnPolicyClaudeAdapter)
		rtMust(relay.RecordObservation(core.RelayObservationSessionConfigured{ConfigOptions: []schema.SessionConfigOption{}}))
		submitRelay(relay, commandID, prompt("first task"))
		claimed := rtMust(relay.ClaimPendingCommands(true))
		if len(claimed) != 1 {
			t.Fatalf("%s should be running: %#v", commandID, claimed)
		}
		rtEqual(t, claimed[0].CommandID, commandID)
		submitRelay(relay, "queued-followup", prompt("next task"))
		if relay.airTasks == nil {
			relay.airTasks = map[string]*AirTaskEntry{}
		}
		relay.airTasks["held-native"] = &AirTaskEntry{
			sessionID: "native",
			taskID:    "held-native",
			state:     AirTaskState{Kind: AirTaskStateKindHeldTurn},
		}
		if !relay.hasHeldClaudeTurn() {
			t.Fatal("the native turn is held")
		}
		controls := relay.OperationalState().TurnControls
		interrupt := controls.Interrupt
		rtEqual(t, interrupt, core.RelayCommand(core.RelayCommandCancelTurn{}))
		rtEqual(t, controls.Primary.Command, interrupt)
		_, refusal, err := relay.submitCommand("stale-interrupt", core.RelayCommandCancelTurnTarget{Target: row.target})
		rtNoErr(err)
		if refusal == nil {
			t.Fatal("the stale exact interrupt must be refused")
		}
		rtEqual(t, refusal.Message, "Turn or queue changed; refresh the available controls")

		if row.finishFirst {
			// Completing the prompt promotes the held native turn.
			finishPrompt(relay, commandID)
			if relay.hasHeldClaudeTurn() {
				t.Fatal("the held turn was promoted")
			}
			if !relay.snapshot.HarnessTurn.Autonomous {
				t.Fatal("the promoted turn is autonomous")
			}
		}
		submitRelay(relay, "interrupt", interrupt)
		claimed = rtMust(relay.ClaimPendingCommands(true))
		rtEqual(t, len(claimed), 1)
		rtEqual(t, claimed[0].CommandID, "interrupt")
		rtEqual(t, claimed[0].Command, core.RelayCommand(core.RelayCommandCancelTurn{}))
		rtEqual(t, queuedCommandIDs(relay), []string{"queued-followup"})
	}
}

func TestQueueEditsPreserveRestartedMailboxWake(t *testing.T) {
	temp := t.TempDir()
	relay := rtMust(openRelay(t, temp, session, "test"))
	relay.setAcpReady(true)
	event := mailboxFixtureEvent("wake", true)
	submitRelay(relay, "deliver-wake-1", core.RelayCommandDeliverMailboxEvent{Event: event})
	wake := rtMust(relay.ClaimPendingCommands(true))[0]
	submitRelay(relay, "user-prompt-1", prompt("later"))
	relay.Shutdown()
	relay = rtMust(openRelay(t, temp, session, "test"))
	recovery := core.RestartContinuationID(wake.CommandID)
	rtEqual(t, len(relay.snapshot.QueuedPrompts), 2)
	rtEqual(t, relay.snapshot.QueuedPrompts[0].CommandID, recovery)
	_, refusal, err := relay.submitCommand("remove-wake-1", core.RelayCommandRemoveQueuedPrompt{QueuedCommandID: recovery})
	rtNoErr(err)
	if refusal == nil || refusal.Message != "cannot remove a mailbox wake" {
		t.Fatalf("remove refusal %#v", refusal)
	}
	rtEqual(t, len(relay.snapshot.QueuedPrompts), 2)
	submitRelay(relay, "clear-queue-1", core.RelayCommandClearQueuedPrompts{})
	rtEqual(t, len(relay.snapshot.QueuedPrompts), 1)
	rtEqual(t, relay.snapshot.QueuedPrompts[0].CommandID, recovery)
	rtMust(relay.RecordObservation(core.RelayObservationSessionConfigured{ConfigOptions: []schema.SessionConfigOption{}}))
	claimed := rtMust(relay.ClaimPendingCommands(true))
	rtEqual(t, len(claimed), 1)
	rtEqual(t, claimed[0].CommandID, recovery)
	rtEqual(t, claimed[0].Command, core.RelayCommandMailboxWake{Events: []core.MailboxEvent{event}})
}

func TestWakeHeadTurnControlsAndLegacyHeldWakeRemoval(t *testing.T) {
	temp := t.TempDir()
	relay := rtMust(openRelay(t, temp, session, "test"))
	relay.SetSteeringDeliveryMode(core.HarnessKindDsh, false)
	relay.SetSteeringSupported(rtBool(true))
	relay.SetAutomaticSteering(true)
	relay.setAcpReady(true)
	submitRelay(relay, "active-turn-1", prompt("work"))
	rtMust(relay.ClaimPendingCommands(true))
	wakeID := "mailbox-wake-legacy01"
	submitRelay(relay, wakeID, prompt("restored wake body"))

	controls := relay.turnControls()
	if controls.Status != core.TurnControlStatusReady || controls.Primary == nil || controls.Primary.Kind != core.TurnControlKindInterrupt {
		t.Fatalf("controls with wake head = %#v, want ready interrupt-only primary", controls)
	}
	if _, _, ok := relay.automaticSteerTarget(); ok {
		t.Fatal("wake head must not become an automatic user steer target")
	}

	// Normal wakes cannot be removed, but a legacy unconfirmed hold can.
	_, refusal, err := relay.submitCommand("remove-wake-normal", core.RelayCommandRemoveQueuedPrompt{QueuedCommandID: wakeID})
	rtNoErr(err)
	if refusal == nil || refusal.Message != "cannot remove a mailbox wake" {
		t.Fatalf("normal wake removal refusal = %#v", refusal)
	}
	relay.snapshot.Steering = &core.SteeringOperation{
		CommandID:      "steer-legacy-1",
		ActivePromptID: "active-turn-1",
		QueuedPromptID: wakeID,
		Status:         core.SteeringStatusUnconfirmed,
	}
	rtMust(relay.RecordCommandCompleted("active-turn-1", core.RelayCommandOutcomePrompt{StopReason: "end_turn"}))
	_, refusal, err = relay.submitCommand("remove-wake-held", core.RelayCommandRemoveQueuedPrompt{QueuedCommandID: wakeID})
	rtNoErr(err)
	if refusal != nil {
		t.Fatalf("legacy held wake removal was refused: %#v", refusal)
	}
	rtEqual(t, len(relay.snapshot.QueuedPrompts), 0)

	// ClearQueuedPrompts on a mixed [held wake, normal wake, user] queue drops
	// the legacy held wake and user prompt, resolves the hold, preserves the
	// unrelated wake, and lets that wake promote.
	temp2 := t.TempDir()
	relay2 := rtMust(openRelay(t, temp2, session, "test"))
	relay2.SetSteeringDeliveryMode(core.HarnessKindDsh, false)
	relay2.SetSteeringSupported(rtBool(true))
	relay2.setAcpReady(true)
	submitRelay(relay2, "active-turn-2", prompt("work"))
	rtMust(relay2.ClaimPendingCommands(true))
	heldWakeID := "mailbox-wake-legacy02"
	normalWakeID := "mailbox-wake-normal02"
	submitRelay(relay2, heldWakeID, prompt("held wake body"))
	submitRelay(relay2, normalWakeID, prompt("normal wake body"))
	submitRelay(relay2, "user-prompt-2", prompt("follow up"))
	relay2.snapshot.Steering = &core.SteeringOperation{
		CommandID:      "steer-legacy-2",
		ActivePromptID: "active-turn-2",
		QueuedPromptID: heldWakeID,
		Status:         core.SteeringStatusUnconfirmed,
	}
	rtMust(relay2.RecordCommandCompleted("active-turn-2", core.RelayCommandOutcomePrompt{StopReason: "end_turn"}))
	submitRelay(relay2, "clear-mixed-queue", core.RelayCommandClearQueuedPrompts{})
	if relay2.snapshot.Steering != nil && relay2.snapshot.Steering.HoldsQueue() {
		t.Fatalf("clear did not resolve legacy held wake: %#v", relay2.snapshot.Steering)
	}
	for _, removedID := range []string{heldWakeID, "user-prompt-2"} {
		if handled := relay2.snapshot.HandledCommands[removedID]; handled.TerminalOrdinal == nil {
			t.Fatalf("expected %s to be removed by clear", removedID)
		}
	}
	claimed := rtMust(relay2.ClaimPendingCommands(true))
	rtEqual(t, len(claimed), 1)
	rtEqual(t, claimed[0].CommandID, normalWakeID)
}

func TestInterruptQueuedRecoveryFollowsOnlyTheSamePromotedPrompt(t *testing.T) {
	temp := t.TempDir()
	relay := rtMust(openRelay(t, temp, session, "test"))
	submitRelay(relay, "original-turn", prompt("first task"))
	rtMust(relay.ClaimPendingCommands(true))
	submitRelay(relay, "later-prompt", prompt("second task"))

	relay.Shutdown()
	relay = rtMust(openRelay(t, temp, session, "test"))
	interrupt := relay.OperationalState().TurnControls.Interrupt
	if interrupt == nil {
		t.Fatal("an interrupt is published")
	}
	target := core.RestartContinuationID("original-turn")
	rtEqual(t, interrupt, core.RelayCommand(core.RelayCommandCancelTurnTarget{
		Target: core.TurnInterruptTargetQueuedRestart{CommandID: target},
	}))
	rtMust(relay.RecordObservation(core.RelayObservationSessionConfigured{ConfigOptions: []schema.SessionConfigOption{}}))
	rtEqual(t, rtMust(relay.ClaimPendingCommands(true))[0].CommandID, target)
	submitRelay(relay, "interrupt-promoted", interrupt)
	claimed := rtMust(relay.ClaimPendingCommands(true))
	rtEqual(t, len(claimed), 1)
	rtEqual(t, claimed[0].Command, interrupt)
	rtMust(relay.RecordCommandCompleted("interrupt-promoted", core.RelayCommandOutcomeCancelled{}))
	finishPrompt(relay, target)
	rtEqual(t, rtMust(relay.ClaimPendingCommands(true))[0].CommandID, "later-prompt")
	rtRefused(t, relay, "stale-queued-interrupt", interrupt)
	if relay.snapshot.CancellingPromptID != nil {
		t.Fatalf("cancelling %q", *relay.snapshot.CancellingPromptID)
	}
}

func TestCapacityRetryInterruptIsLocalUntilTheSameRetryPromotes(t *testing.T) {
	for _, row := range []struct{ promoted, crashAfterAcceptance bool }{{false, false}, {false, true}, {true, false}} {
		root := t.TempDir()
		relay := rtMust(openRelay(t, root, session, "test"))
		retry := core.NewCapacityRetry(1, 7, 0)
		retryID := retry.CommandID
		relay.snapshot.CapacityRetry = &retry
		rtNoErr(relay.persistSnapshot())
		control := relay.OperationalState().TurnControls.Interrupt
		if control == nil {
			t.Fatal("an interrupt is published")
		}
		rtEqual(t, control, core.RelayCommand(core.RelayCommandCancelTurnTarget{
			Target: core.TurnInterruptTargetCapacityRetry{CommandID: retryID},
		}))

		if row.promoted {
			rtMust(relay.RecordObservation(core.RelayObservationSessionConfigured{ConfigOptions: []schema.SessionConfigOption{}}))
			if !rtMust(relay.SubmitDueCapacityRetry(60_000)) {
				t.Fatal("the retry is due")
			}
			rtEqual(t, rtMust(relay.ClaimPendingCommands(true))[0].CommandID, retryID)
		}
		if row.crashAfterAcceptance {
			id := "interrupt-retry"
			rtMust(relay.appendRelayEvent(&id, core.RelayObservationCommandQueued{
				CommandID:   "interrupt-retry",
				Command:     control,
				CreatedAtMs: 1,
			}))
			relay.Shutdown()
			relay = rtMust(openRelay(t, root, session, "test"))
		} else {
			submitRelay(relay, "interrupt-retry", control)
		}
		if relay.snapshot.CapacityRetry != nil {
			t.Fatalf("%#v", relay.snapshot.CapacityRetry)
		}
		if row.promoted {
			claimed := rtMust(relay.ClaimPendingCommands(true))
			rtEqual(t, len(claimed), 1)
			rtEqual(t, claimed[0].CommandID, "interrupt-retry")
			rtEqual(t, relay.snapshot.CancellingPromptID, rtString(retryID))
		} else {
			rtNoClaims(t, relay)
			rtEqual(t, relay.snapshot.HandledCommands["interrupt-retry"].Outcome,
				core.RelayCommandOutcome(core.RelayCommandOutcomeCancelled{}))
			if relay.snapshot.CancellingPromptID != nil {
				t.Fatalf("cancelling %q", *relay.snapshot.CancellingPromptID)
			}
			submitRelay(relay, "later-prompt", prompt("continue ordinary work"))
			rtEqual(t, rtMust(relay.ClaimPendingCommands(true))[0].CommandID, "later-prompt")
		}
	}
}

func TestCodexInterruptCannotFollowANewTurnBeforeTheOldIdleUpdate(t *testing.T) {
	relay := rtMust(openRelay(t, t.TempDir(), session, "test"))
	relay.SetHarnessTurnPolicy(HarnessTurnPolicyCodexAdapter)
	update := func(status, id string) {
		rtMust(relay.RecordSessionUpdate(rtSessionInfoMeta(fmt.Sprintf(
			`{"execution":{"version":1,"status":%q,"turnId":%q}}`, status, id))))
	}
	update("running", "first")
	rtRefused(t, relay, "raw-cancel", core.RelayCommandCancel{})
	rtMust(relay.RecordSessionUpdate(toolCallUpdate()))
	submitRelay(relay, "queued-prompt", prompt("run next"))
	stop := relay.OperationalState().TurnControls.Interrupt
	submitRelay(relay, "interrupt", stop)
	rtEqual(t, rtMust(relay.ClaimPendingCommands(true))[0].CommandID, "interrupt")
	update("running", "second")
	update("idle", "first")
	if !slices.ContainsFunc(projectedTranscript(t, relay), func(item core.TranscriptItem) bool {
		tool, ok := item.Body.(core.TranscriptBodyTool)
		if !ok {
			return false
		}
		status, _ := tool.Call.RawStatus()
		return status == "failed"
	}) {
		t.Fatal("the successor must close the first turn's unfinished tool")
	}
	if relay.OwnsUnpromptedInterrupt(stop.(core.RelayCommandCancelTurnTarget).Target) {
		t.Fatal("the old interrupt still targets the successor")
	}
	rtMust(relay.RecordCommandRejected("interrupt", core.OutcomeReasonAdmissionRejected, core.PublicRefusalTurnChanged))
	rtEqual(t, rtProjectSession(relay).LastTurnOutcome.Outcome, core.TurnOutcomeKindCompleted{StopReason: "end_turn"})
	rtRefused(t, relay, "stale-interrupt", stop)
	rtNoClaims(t, relay)
	update("idle", "second")
	rtEqual(t, rtMust(relay.ClaimPendingCommands(true))[0].CommandID, "queued-prompt")
}

func TestAutonomousInterruptIsRevalidatedBeforeSend(t *testing.T) {
	for _, policy := range []HarnessTurnPolicy{
		HarnessTurnPolicyClaudeAdapter,
		HarnessTurnPolicyAntigravity,
		HarnessTurnPolicyCodexAdapter,
	} {
		temp := t.TempDir()
		relay := rtMust(openRelay(t, temp, session, "test"))
		relay.SetHarnessTurnPolicy(policy)
		startOrdinal := rtMust(relay.RecordObservation(core.RelayObservationHarnessTurnStarted{StartedAtMs: 1}))
		var command core.RelayCommand = core.RelayCommandCancelTurnTarget{
			Target: core.TurnInterruptTargetAutonomous{StartOrdinal: startOrdinal},
		}
		published := relay.OperationalState().TurnControls.Interrupt
		rtEqual(t, published, command)
		submitRelay(relay, "autonomous-interrupt", command)
		rtEqual(t, rtMust(relay.ClaimPendingCommands(true))[0].CommandID, "autonomous-interrupt")
		if !relay.OwnsUnpromptedInterrupt(core.TurnInterruptTargetAutonomous{StartOrdinal: startOrdinal}) {
			t.Fatal("the relay owns the autonomous turn it was asked to stop")
		}
		rtMust(relay.RecordObservation(core.RelayObservationHarnessTurnSettled{}))
		next := rtMust(relay.RecordObservation(core.RelayObservationHarnessTurnStarted{StartedAtMs: 1}))
		if relay.OwnsUnpromptedInterrupt(core.TurnInterruptTargetAutonomous{StartOrdinal: startOrdinal}) {
			t.Fatal("a settled turn is no longer owned")
		}
		rtMust(relay.RecordCommandCompleted("autonomous-interrupt", core.RelayCommandOutcomeCancelled{}))
		if _, ok := relay.UnansweredHarnessTurnStop(); ok {
			t.Fatal("no stop is unanswered")
		}
		rtEqual(t, relay.OperationalState().TurnControls.Interrupt, core.RelayCommand(core.RelayCommandCancelTurnTarget{
			Target: core.TurnInterruptTargetAutonomous{StartOrdinal: next},
		}))
	}
}

// Hard-won: 8ba3d377e: settings at the queue head made both automatic and manual steering unusable.
func TestPublishedApplyQueuedPreservesSettingsOrderAndSurvivesReconnect(t *testing.T) {
	temp := t.TempDir()
	relay := relaySteeringAutomatically(t, temp)
	submitRelay(relay, "model-change", setConfig("model", "fable"))
	submitRelay(relay, "effort-change", setConfig("effort", "high"))
	queuePrompt(t, relay, "user-question", "Compare Go with Rust.")
	rtNoClaims(t, relay)
	controls := relay.OperationalState().TurnControls
	action := controls.Primary
	rtEqual(t, action.Kind, core.TurnControlKindApplyQueued)
	if controls.Message == nil || !strings.Contains(*controls.Message, "model: fable, effort: high") {
		t.Fatalf("unexpected message %v", controls.Message)
	}
	command := action.Command
	rtEqual(t, command, core.RelayCommand(core.RelayCommandApplyQueuedFor{ActivePromptID: "prompt-first", QueuedCommandID: "model-change"}))
	submitRelay(relay, "apply-queued", command)
	rtEqual(t, relay.OperationalState().TurnControls.Status, core.TurnControlStatusPending)
	claimed := rtMust(relay.ClaimPendingCommands(true))
	rtEqual(t, len(claimed), 1)
	rtEqual(t, claimed[0].Command, command)
	// Cancellation drains before either settings or the next prompt can start.
	finishPrompt(relay, "prompt-first")
	rtNoClaims(t, relay)
	rtMust(relay.RecordCommandCompleted("apply-queued", core.RelayCommandOutcomeCancelled{}))
	claimed = rtMust(relay.ClaimPendingCommands(true))
	rtEqual(t, claimed[0].CommandID, "model-change")
	completeAppliedConfig(t, relay, "model-change", "model", "fable")
	claimed = rtMust(relay.ClaimPendingCommands(true))
	rtEqual(t, claimed[0].CommandID, "effort-change")
	completeAppliedConfig(t, relay, "effort-change", "effort", "high")
	rtEqual(t, rtMust(relay.ClaimPendingCommands(true))[0].CommandID, "user-question")
	var reconnected core.RelayOperationalState
	rtNoErr(json.Unmarshal(rtMust(json.Marshal(relay.OperationalState())), &reconnected))
	rtEqual(t, reconnected.ActivePrompt.CommandID, "user-question")
	finishPrompt(relay, "user-question")
	relay.Shutdown()
	reopened := rtMust(openRelay(t, temp, session, "test"))
	rtEqual(t, reopened.snapshot.Config["model"], "fable")
	rtEqual(t, reopened.snapshot.Config["effort"], "high")
	if _, ok := reopened.snapshot.Dispatches["user-question"]; ok {
		t.Fatal("the finished prompt is no longer dispatched")
	}
	if reopened.snapshot.HandledCommands["user-question"].TerminalOrdinal == nil {
		t.Fatal("the finished prompt is terminal")
	}
	if len(reopened.snapshot.QueuedPrompts) != 0 {
		t.Fatalf("%#v", reopened.snapshot.QueuedPrompts)
	}
}

func TestStalePublishedControlsCannotFollowAReplacedQueueOrTurn(t *testing.T) {
	temp := t.TempDir()
	relay := relaySteeringAutomatically(t, temp)
	submitRelay(relay, "model-change", setConfig("model", "fable"))
	stale := relay.OperationalState().TurnControls.Primary.Command
	submitRelay(relay, "remove-model", core.RelayCommandRemoveQueuedPrompt{QueuedCommandID: "model-change"})
	submitRelay(relay, "other-setting", setConfig("effort", "high"))
	rtRefused(t, relay, "stale-queue-click", stale)
	if relay.snapshot.CancellingPromptID != nil {
		t.Fatal("a refused click cancels nothing")
	}
	stale = relay.OperationalState().TurnControls.Primary.Command
	finishPrompt(relay, "prompt-first")
	rtEqual(t, rtMust(relay.ClaimPendingCommands(true))[0].CommandID, "other-setting")
	rtMust(relay.RecordCommandCompleted("other-setting", core.RelayCommandOutcomeConfigured{}))
	queuePrompt(t, relay, "later-turn", "A later request.")
	rtMust(relay.ClaimPendingCommands(true))
	rtRefused(t, relay, "stale-turn-click", stale)
	rtEqual(t, relay.snapshot.ActivePrompt.CommandID, "later-turn")
	if relay.snapshot.CancellingPromptID != nil {
		t.Fatal("a refused click cancels nothing")
	}
}

func TestApplyQueuedRechecksItsHeadBeforeDispatch(t *testing.T) {
	temp := t.TempDir()
	relay := relaySteeringAutomatically(t, temp)
	submitRelay(relay, "model-change", setConfig("model", "fable"))
	command := relay.OperationalState().TurnControls.Primary.Command
	submitRelay(relay, "apply-queued", command)
	submitRelay(relay, "remove-model", core.RelayCommandRemoveQueuedPrompt{QueuedCommandID: "model-change"})
	submitRelay(relay, "other-setting", setConfig("effort", "high"))
	submitRelay(relay, "goal-resume", core.RelayCommandGoalControl{Action: core.GoalControlActionResume})

	before := relay.snapshot.Clone()
	relay.injectCommitWriteFaultAfter(0)
	claims, err := relay.ClaimPendingCommands(true)
	relay.clearCommitFault()
	if err == nil || len(claims) != 0 {
		t.Fatalf("failed stale rejection returned claims %v, error %v", claims, err)
	}
	rtEqual(t, relay.snapshot.Dispatches, before.Dispatches)
	rtEqual(t, relay.snapshot.HandledCommands, before.HandledCommands)
	rtEqual(t, relay.snapshot.CancellingPromptID, rtString("prompt-first"))

	goal := rtOnlyClaimed(t, rtMust(relay.ClaimPendingCommands(true)), "retry must release only the newer goal control")
	rtEqual(t, goal.CommandID, "goal-resume")
	if _, ok := relay.snapshot.Dispatches["apply-queued"]; ok {
		t.Fatal("stale apply still dispatched after retry")
	}
	receipt := relay.snapshot.HandledCommands["apply-queued"]
	if receipt.TerminalOrdinal == nil {
		t.Fatal("missing terminal receipt for stale apply")
	}
	rtEqual(t, receipt.Failure, rtString(core.PublicRefusalTurnChangedBeforeDelivery))
	if relay.snapshot.CancellingPromptID != nil {
		t.Fatal("the stale apply cancelled the turn")
	}
	rtEqual(t, relay.snapshot.ActivePrompt.CommandID, "prompt-first")
	rtEqual(t, queuedCommandIDs(relay), []string{"other-setting"})
}

func TestHooklessMidTurnMailboxEventStartsAWakeTurnAfterCompletion(t *testing.T) {
	root := t.TempDir()
	relay := rtMust(openRelay(t, root, session, "test"))
	rtMust(relay.RecordObservation(rtSessionConfigured()))
	submitRelay(relay, "parent-working", prompt("Do the independent work"))
	rtMust(relay.ClaimPendingCommands(true))
	event := mailboxFixtureEvent("child-report-without-a-hook", true)
	submitRelay(relay, "deliver-child-report", core.RelayCommandDeliverMailboxEvent{Event: event})
	rtNoClaims(t, relay)
	rtEqual(t, relay.snapshot.PendingMailboxEvents, []core.MailboxEvent{event})
	// No drain hook runs. Completion itself makes the pending wake eligible.
	rtMust(relay.RecordCommandCompleted("parent-working", rtPromptOutcome("end_turn")))
	claimed := rtMust(relay.ClaimPendingCommands(true))
	rtEqual(t, len(claimed), 1)
	wake, ok := claimed[0].Command.(core.RelayCommandMailboxWake)
	if !ok {
		t.Fatalf("%#v", claimed[0].Command)
	}
	rtEqual(t, wake.Events, []core.MailboxEvent{event})
	if len(relay.snapshot.PendingMailboxEvents) != 0 {
		t.Fatalf("%#v", relay.snapshot.PendingMailboxEvents)
	}
	wakeID := claimed[0].CommandID
	rtMust(relay.RecordCommandCompleted(wakeID, rtPromptOutcome("end_turn")))
	rtEqual(t, rtMust(relay.applyRepliedDecision(relay.turnContext.Generation(), core.DecisionExpectContinuation, 200)), "applied")
	if relay.activityIsIdle() {
		t.Fatal("an expected continuation is not idle")
	}
	later := mailboxFixtureEvent("later-child-report-without-a-hook", true)
	submitRelay(relay, "deliver-later-child-report", core.RelayCommandDeliverMailboxEvent{Event: later})
	claimed = rtMust(relay.ClaimPendingCommands(true))
	rtEqual(t, len(claimed), 1)
	wake, ok = claimed[0].Command.(core.RelayCommandMailboxWake)
	if !ok {
		t.Fatalf("%#v", claimed[0].Command)
	}
	rtEqual(t, wake.Events, []core.MailboxEvent{later})
	if len(relay.snapshot.PendingMailboxEvents) != 0 {
		t.Fatalf("%#v", relay.snapshot.PendingMailboxEvents)
	}
	if _, ok := relay.snapshot.DeliveredMailboxEventKeys[event.Key]; !ok {
		t.Fatal("the first report is delivered")
	}
}

func TestPushReviewRequestsRequireProtocol43AndOldTurnCapturesStillDecode(t *testing.T) {
	for _, request := range []core.ReviewerRequest{
		core.ReviewerRequestCaptureDelta{Repositories: nil, Baselines: map[string]string{}, Scope: core.CaptureScopePushableCommits},
		core.ReviewerRequestRecordReviewed{Trees: map[string][2]string{}},
	} {
		request := core.RelayRequestReviewer{Role: nil, Request: request}
		if core.RelayRequestSupportedAt(request, 42) {
			t.Fatalf("%#v is supported at 42", request)
		}
		if !core.RelayRequestSupportedAt(request, 43) {
			t.Fatalf("%#v is not supported at 43", request)
		}
	}
	scoped := core.RelayRequestReviewer{Role: nil, Request: core.ReviewerRequestCaptureDelta{
		Repositories: &[]string{"/worktree"},
		Baselines:    map[string]string{},
		Scope:        core.CaptureScopePushableCommits,
	}}
	if core.RelayRequestSupportedAt(scoped, 48) {
		t.Fatal("scoped captures are not supported at 48")
	}
	if !core.RelayRequestSupportedAt(scoped, 49) {
		t.Fatal("scoped captures are supported at 49")
	}
	legacy := core.ReviewerRequestCaptureDelta{Repositories: nil, Baselines: map[string]string{}, Scope: core.CaptureScopePushableCommits}
	if strings.Contains(string(rtMust(json.Marshal(legacy))), "repositories") {
		t.Fatal("an unscoped capture omits repositories")
	}
	old := rtMust(core.UnmarshalReviewerRequestJSON([]byte(`{"action":"capture_delta","params":{"baselines":{}}}`)))
	capture, ok := old.(core.ReviewerRequestCaptureDelta)
	if !ok || capture.Repositories != nil || capture.Scope != core.CaptureScopePushableCommits {
		t.Fatalf("unexpected decoded request %#v", old)
	}
	if !core.RelayRequestSupportedAt(core.RelayRequestReviewer{Role: nil, Request: old}, 43) {
		t.Fatal("an old capture is supported at 43")
	}
}

// Hard-won: #1450: a settled harness turn could not admit its handback reminder.
func TestSettledHarnessTurnAdmitsOnlyItsCurrentReminder(t *testing.T) {
	temp := t.TempDir()
	relay := rtMust(openRelay(t, temp, session, "test"))
	rtMust(relay.RecordObservation(rtSessionConfigured()))
	rtNoErr(relay.openHarnessTurnIfAllowed())
	id, ok := relay.originatingCommandID()
	if !ok {
		t.Fatal("the harness turn has an originating command")
	}
	rtNoErr(relay.settleHarnessTurn(nil, "end_turn"))
	completion := relay.OperationalState().TurnCompletion
	rtEqual(t, completion.CommandID, id)
	rtRefused(t, relay, "stale-reminder", core.RelayCommandHandbackReminder{
		CompletedCommandID: "harness-turn-0",
		CompletedOrdinal:   completion.CompletedOrdinal,
		Running:            []string{},
	})
	submitRelay(relay, "current-reminder", core.RelayCommandHandbackReminder{
		CompletedCommandID: id,
		CompletedOrdinal:   completion.CompletedOrdinal,
		Running:            []string{},
	})
}

// A follow-up for a completion the child has moved past is refused for good,
// so the daemon can tell it from a worker that merely cannot take a prompt yet.
func TestAHoldFollowUpForACompletionThatIsNoLongerCurrentIsRefusedForGood(t *testing.T) {
	temp := t.TempDir()
	relay := rtMust(openRelay(t, temp, session, "test"))
	rtMust(relay.RecordObservation(rtSessionConfigured()))
	rtNoErr(relay.openHarnessTurnIfAllowed())
	id, ok := relay.originatingCommandID()
	if !ok {
		t.Fatal("the harness turn has an originating command")
	}
	rtNoErr(relay.settleHarnessTurn(nil, "end_turn"))
	completion := relay.OperationalState().TurnCompletion
	followUp := func(completedCommandID string) core.RelayCommand {
		return core.RelayCommandHoldFollowUp{
			CompletedCommandID: completedCommandID,
			CompletedOrdinal:   completion.CompletedOrdinal,
			Kind:               core.HoldFollowUpKindProcessesExited,
			Running:            []string{},
		}
	}
	_, refused, err := relay.submitCommand("stale-hold", followUp("harness-turn-0"))
	rtNoErr(err)
	if refused == nil {
		t.Fatal("a stale follow-up is refused")
	}
	rtEqual(t, refused.Code, core.RelayErrorCodeInvalidState)
	if refused.Retryable {
		t.Fatal("a stale completion never succeeds later")
	}
	submitRelay(relay, "current-hold", followUp(id))
}

func TestReadinessAndTheInstantTheScanReadsCannotDisagree(t *testing.T) {
	temp := t.TempDir()
	relay := rtMust(openRelay(t, temp, session, "1.0.0"))
	clock := relay.HarnessLaunchClock()
	readyMs := func() int64 {
		if record := clock.Load(); record != nil {
			return record.ReadyMs
		}
		return 0
	}
	if relay.isAcpReady() {
		t.Fatal("a fresh relay is not ready")
	}
	rtEqual(t, readyMs(), int64(0))
	relay.setAcpReady(true)
	first := readyMs()
	if !relay.isAcpReady() || first == 0 {
		t.Fatalf("ready %v at %d", relay.isAcpReady(), first)
	}
	rtEqual(t, relay.OperationalState().ACPReady, rtBool(true))
	// A second configuration of an open session keeps the first instant.
	relay.setAcpReady(true)
	rtEqual(t, readyMs(), first)
	relay.ClearAcpReadiness()
	if relay.isAcpReady() {
		t.Fatal("readiness was cleared")
	}
	rtEqual(t, readyMs(), int64(0))
}

func TestLegacySnapshotOpenRequestUpgradeAndCheckpointRestore(t *testing.T) {
	for _, legacyCase := range []struct{ dismissed, laterPrompt, inputRequired bool }{
		{false, false, false},
		{true, false, false},
		{false, true, false},
		{false, false, true},
	} {
		root := t.TempDir()
		relay := rtMust(openRelay(t, root, session, "test"))
		snapshot := relay.snapshot
		stopReason := "EndTurn"
		if legacyCase.inputRequired {
			stopReason = "AwaitingInput"
		}
		assessment := core.TurnAssessmentPending("legacy-turn", 10, 0, core.CompletionEvidenceBounded(stopReason, nil))
		if !legacyCase.inputRequired {
			action := core.AssessmentActionAwaitInput
			assessment.Action = &action
		} else {
			assessment.Action = nil
		}
		assessment.QuestionMessage = rtString("original-question")
		if legacyCase.dismissed {
			assessment.Status = core.StatusSuperseded
			assessment.Reason = "question_dismissed"
		}
		stored := assessment
		snapshot.Assessment = &stored
		snapshot.LatestPromptAcceptedOrdinal = nil
		if legacyCase.laterPrompt {
			snapshot.LatestPromptAcceptedOrdinal = rtUint64(11)
		}
		value := rtJsonObject(snapshot)
		value["format_version"] = 22
		for _, field := range []string{"request", "person_input_through"} {
			delete(value, field)
		}
		rtWriteRelayState(root, value)
		relay.Shutdown()
		upgraded := rtMust(openRelay(t, root, session, "test"))
		rtEqual(t, upgraded.snapshot.OpenRequest() != nil, !legacyCase.dismissed && !legacyCase.laterPrompt)
		expectedThrough := uint64(0)
		if legacyCase.laterPrompt {
			expectedThrough = 11
		}
		rtEqual(t, upgraded.snapshot.PersonInputThrough, expectedThrough)
		rtEqual(t, len(upgraded.snapshot.NotificationStack.Entries) != 0, upgraded.snapshot.OpenRequest() != nil)
		// Both modern exact-empty and exact-open checkpoint envelopes survive restoration.
		state := core.Checkpoint{
			Version:        1,
			Context:        nil,
			Assessment:     &assessment,
			Continuation:   core.ContinuationState{},
			CapacityRetry:  nil,
			TurnCompletion: nil,
			OpenRequest: &core.CheckpointOpenRequest{
				Request:            upgraded.snapshot.OpenRequest(),
				PersonInputThrough: upgraded.snapshot.PersonInputThrough,
			},
		}
		for _, legacy := range []bool{false, true} {
			destination := t.TempDir()
			encoded := rtJsonObject(state)
			if legacy {
				delete(encoded, "open_request")
			}
			stack := upgraded.snapshot.NotificationStack
			stack.Revision = 20
			stack.Entries = slices.Insert(slices.Clone(stack.Entries), 0, core.NotificationStackEntry{
				CompletedAtMs:    0,
				CompletedOrdinal: 5,
				Kind:             core.NotificationKindImportant,
				Message:          core.EntryMessageFound{Value: "agent:retained-important"},
			})
			seed := map[string]any{
				"event_frontier":        20,
				"event_frontier_digest": strings.Repeat("a", 64),
				"assessment_state":      encoded,
			}
			if !legacy {
				seed["notification_stack"] = rtJsonObject(stack)
			}
			rtNoErr(os.WriteFile(core.RestoredRelaySeedPath(destination), rtMust(json.Marshal(seed)), 0o644))
			restored := rtMust(openRelay(t, destination, session, "test"))
			rtEqual(t, restored.snapshot.OpenRequest() != nil, !legacyCase.dismissed && (legacy || !legacyCase.laterPrompt))
			if !legacy {
				rtEqual(t, restored.snapshot.NotificationStack, stack)
				rtEqual(t, restored.snapshot.PersonInputThrough, state.OpenRequest.PersonInputThrough)
			}
		}
		// Current snapshots are exact even if their assessment still says AwaitInput.
		current := snapshot
		current.Request = nil
		rtWriteRelayState(root, current)
		upgraded.Shutdown()
		currentRelay := rtMust(openRelay(t, root, session, "test"))
		if currentRelay.snapshot.OpenRequest() != nil {
			t.Fatal("a current snapshot without a request has none")
		}
	}
}

// Hard-won: bd6363001 review: reopening a dead relay promoted work before Resume could discard it.
// Hard-won: 926625478 review: discard must apply to a seed left by an earlier recovery attempt.
func TestOfflineQueueDiscardPrecedesReopenPromotionAndRequiresExclusiveRootOwnership(t *testing.T) {
	temp := t.TempDir()
	relay := rtMust(openRelay(t, temp, session, "test"))
	submitRelay(relay, "old-active", prompt("old active turn"))
	rtMust(relay.ClaimPendingCommands(true))
	submitRelay(relay, "explicitly-discarded", prompt("must never execute"))
	if !slices.Contains(queuedCommandIDs(relay), "explicitly-discarded") {
		t.Fatal("the prompt is queued")
	}
	relay.Shutdown()
	owner := rtMust(WorkerRootOwnerAcquire(temp))
	if DiscardQueuedPromptsBeforeStart(temp, session, "resume-discard") == nil {
		t.Fatal("a discard must not run while another process owns the root")
	}
	owner.Release()
	rtNoErr(DiscardQueuedPromptsBeforeStart(temp, session, "resume-discard"))
	reopened := rtMust(openRelay(t, temp, session, "test"))
	for _, command := range rtMust(reopened.ClaimPendingCommands(true)) {
		if command.CommandID == "explicitly-discarded" {
			t.Fatal("a discarded prompt ran")
		}
	}
	if slices.Contains(queuedCommandIDs(reopened), "explicitly-discarded") {
		t.Fatal("a discarded prompt is still queued")
	}
	ordinal := reopened.snapshot.HandledCommands["resume-discard"].AcceptedOrdinal
	reopened.Shutdown()
	rtNoErr(DiscardQueuedPromptsBeforeStart(temp, session, "resume-discard"))
	repeated := rtMust(openRelay(t, temp, session, "test"))
	rtEqual(t, repeated.snapshot.HandledCommands["resume-discard"].AcceptedOrdinal, ordinal)
	repeated.Shutdown()
	seedRoot := t.TempDir()
	seed := core.RestoredRelaySeed{
		CommandLedger:       nil,
		AssessmentState:     nil,
		NotificationStack:   nil,
		EventFrontier:       7,
		EventFrontierDigest: strings.Repeat("a", 64),
		QueuedPrompts: []core.CanonicalQueuedPrompt{{
			CommandID:  "seed-queued",
			Kind:       core.CanonicalQueuedCommandKind{Kind: core.CanonicalQueuedCommandKindPrompt},
			Content:    []json.RawMessage{json.RawMessage(`{"type":"text","text":"must not execute from an old seed"}`)},
			QueuedAtMs: 1,
		}},
		AcceptedConfig:      map[string]string{"model": "kept-model"},
		NativeSessionUnused: true,
		Mailbox:             nil,
	}
	rtNoErr(os.WriteFile(core.RestoredRelaySeedPath(seedRoot), rtMust(json.Marshal(seed)), 0o644))
	rtNoErr(DiscardQueuedPromptsBeforeStart(seedRoot, session, "discard-retried-seed"))
	recovered := rtMust(openRelayForHarness(t, seedRoot, session, "test", core.HarnessKindCodex, nil))
	for _, command := range rtMust(recovered.ClaimPendingCommands(true)) {
		if command.CommandID == "seed-queued" {
			t.Fatal("a discarded seed prompt ran")
		}
	}
	if ids := queuedCommandIDs(recovered); len(ids) != 0 {
		t.Fatalf("%v", ids)
	}
	rtEqual(t, recovered.snapshot.RecoveryFloorOrdinal, uint64(7))
	model, ok := recovered.snapshot.Config["model"]
	if !ok || model != "kept-model" {
		t.Fatalf("model is %q (%v)", model, ok)
	}
}

// A turn Claude starts on its own ends a managed child's turn like a prompt
// does: its facts set `work_liveness` with the settlement's ordinal, the
// watcher can recount its processes, and the next prompt clears them.
func TestAnAutonomousHarnessTurnSettlingRecordsWorkFactsAndLiveness(t *testing.T) {
	temp := t.TempDir()
	relay := relayTestsClaudeRelay(t, temp)
	rtMust(relay.RecordSessionUpdate(toolCallUpdate()))
	result := core.RuntimeEventClaudeTurnResult{ClaudeTurnResult: cycleResult(t, "task-notification")}
	if !relay.needsAutonomousTurnCapture(result) {
		t.Fatal("the cycle result settles the autonomous turn")
	}
	identity := core.ProcessIdentity{Pid: 4242, Start: "boot-1"}
	facts := core.WorkFacts{
		ObservedAtMs: 77,
		Processes: core.ObservedKnown(core.ProcessFacts{
			Running:      1,
			Shown:        nil,
			Omitted:      1,
			Identities:   []core.ProcessIdentity{identity},
			Unattributed: 0,
		}),
		Worktree: core.ObservedUnavailable[core.WorktreeFacts]("not read"),
	}
	offered := facts
	relay.OfferSettleFacts(&offered)
	cycle := cycleResult(t, "task-notification")
	rtNoErr(relay.ClaudeTurnResult(&cycle))
	var settled *core.SettledHarnessTurn
	for _, observation := range observations(t, relay) {
		if turn, ok := observation.(core.RelayObservationHarnessTurnSettled); ok && turn.Autonomous != nil {
			settled = turn.Autonomous
			break
		}
	}
	if settled == nil {
		t.Fatal("an autonomous settlement")
	}
	rtEqual(t, settled.WorkFacts, &facts)
	completion := relay.OperationalState().TurnCompletion
	liveness := relay.OperationalState().WorkLiveness
	rtEqual(t, liveness.CompletedOrdinal, completion.CompletedOrdinal)
	rtEqual(t, liveness.Alive, uint32(1))
	rtEqual(t, liveness.CheckedAtMs, uint64(77))
	watched, identities, ok := relay.watchedWork()
	if !ok {
		t.Fatal("the settled work is watched")
	}
	rtEqual(t, watched, *relay.snapshot.WorkLiveness)
	rtEqual(t, identities, []core.ProcessIdentity{identity})

	// The worker judges the wait for these processes from when it observed
	// them, and its published state changes when the wait is over.
	rtEqual(t, *relay.publishedWorkLiveness(77 + core.HoldGiveUpMs - 1).WaitedOut, false)
	rtEqual(t, *relay.publishedWorkLiveness(77 + core.HoldGiveUpMs).WaitedOut, true)
	rtEqual(t, *liveness.WaitedOut, true)
	if relay.snapshot.WorkLiveness.WaitedOut != nil {
		t.Fatal("the published answer reached the durable snapshot")
	}
	over := relay.OperationalState()
	facts.ObservedAtMs = uint64(core.EpochMillis())
	relay.snapshot.HarnessTurnWork.Facts = facts
	waiting := relay.OperationalState()
	rtEqual(t, *waiting.WorkLiveness.WaitedOut, false)
	if rtMust(core.RelayStateDigest(&waiting)) == rtMust(core.RelayStateDigest(&over)) {
		t.Fatal("the end of the wait did not change the published state")
	}
}

// rtCommandRetentionUpdated asserts the response to UpdateCommandRetention.
func rtCommandRetentionUpdated(t *testing.T, response core.RelayResponseEnvelope) {
	t.Helper()
	if _, ok := rtOkPayload(t, response).(core.RelayResponsePayloadCommandRetentionUpdated); !ok {
		t.Fatalf("%#v", response.Body)
	}
}

// Pinning is a durable operation boundary, independent of the journal and bounded retry tail.
//
// Hard-won: f30ad64: completed pin release also dropped an unrelated legacy Move hold.
func TestInterruptedMoveReceiptsSurviveAckPruningAndWorkerRestart(t *testing.T) {
	temp := t.TempDir()
	relay := rtMust(openRelay(t, temp, session, "old"))
	command := setConfig("model", "retained-model")
	accepted := submitRelay(relay, "move-queued-config", command)
	rtMust(relay.ClaimPendingCommands(true))
	rtMust(relay.RecordCommandCompleted("move-queued-config", core.RelayCommandOutcomeConfigured{}))
	withoutRelayCommitVerify(relay.db, func() {
		for i := 0; i <= core.RelayRetryIDRetention; i++ {
			submitRelay(relay, fmt.Sprintf("later-command-%d", i), core.RelayCommandRecordNotice{Text: fmt.Sprintf("completed %d", i)})
		}
	})
	// Model an old worker's acknowledged snapshot: its floor still retains
	// the journal, and its Move has not registered pins with this new protocol.
	relay.snapshot.AcknowledgedThrough = relay.LatestOrdinal()
	relay.snapshot.AcknowledgedDigest = relay.LatestDigest()
	rtNoErr(persistRelaySnapshot(temp, &relay.snapshot))
	rtRewriteRelayState(t, temp, func(old map[string]any) {
		old["format_version"] = 27
	})
	relay.Shutdown()
	relay = rtMust(openRelay(t, temp, session, "new"))
	if !relay.snapshot.LegacyCommandRetention {
		t.Fatal("an old snapshot holds legacy retention")
	}
	// Failed archive reconciliation cannot prevent releasing an unrelated
	// finished operation, but that release must keep the upgrade hold.
	for _, update := range []struct {
		requestID string
		ids       []string
	}{
		{"pin-finished-move", []string{"later-command-0"}},
		{"release-finished-move", []string{}},
	} {
		rtCommandRetentionUpdated(t, relay.Handle(relayRequest(update.requestID, core.RelayRequestUpdateCommandRetention{
			OperationID:     rtString("finished-move-operation"),
			CommandIds:      update.ids,
			ReconcileLegacy: false,
		})))
		if !relay.snapshot.LegacyCommandRetention {
			t.Fatal("the upgrade hold is kept")
		}
	}
	rtNoErr(relay.garbageCollectRelayHistory())
	relay.Shutdown()
	relay = rtMust(openRelay(t, temp, session, "still-unreconciled"))
	if !relay.snapshot.LegacyCommandRetention {
		t.Fatal("the upgrade hold survives a restart")
	}
	rtEqual(t, submitRelay(relay, "move-queued-config", command), accepted)
	update := func(ids []string, reconcileLegacy bool) core.RelayRequest {
		return core.RelayRequestUpdateCommandRetention{
			OperationID:     rtString("move-operation-1"),
			CommandIds:      ids,
			ReconcileLegacy: reconcileLegacy,
		}
	}
	rtCommandRetentionUpdated(t, relay.Handle(relayRequest("reconcile", update([]string{"move-queued-config"}, true))))
	ordinal := relay.LatestOrdinal()
	digest := relay.LatestDigest()
	rtOkPayload(t, relay.Handle(relayRequest("acknowledge", core.RelayRequestAcknowledge{ThroughOrdinal: ordinal, ThroughDigest: digest})))
	rtNoErr(relay.flushForCleanShutdown())
	rtEqual(t, relay.snapshot.RetainedThrough(), ordinal)
	rtEqual(t, relay.snapshot.RecoveryFloorOrdinal, uint64(0))
	rtEqual(t, relay.snapshot.HandledCommands["move-queued-config"].Outcome, core.RelayCommandOutcome(core.RelayCommandOutcomeConfigured{}))
	relay.Shutdown()
	relay = rtMust(openRelay(t, temp, session, "new-again"))
	// A retry after journal pruning returns the original acceptance, not a new dispatch.
	rtEqual(t, submitRelay(relay, "move-queued-config", command), accepted)
	if dispatch, ok := relay.snapshot.Dispatches["move-queued-config"]; ok && dispatch.State != core.RelayDispatchStateCompleted {
		t.Fatalf("the retry dispatched again: %#v", dispatch)
	}
	// A stale connector cannot undo operation pins after upgrade reconciliation.
	relay.Handle(relayRequest("stale-reconcile", core.RelayRequestUpdateCommandRetention{
		OperationID:     nil,
		CommandIds:      []string{},
		ReconcileLegacy: true,
	}))
	if _, ok := relay.snapshot.CommandRetention["move-operation-1"]; !ok {
		t.Fatal("the operation pin survives a stale reconcile")
	}
	// The daemon sends this only after queue_admission_finished is durable.
	relay.Handle(relayRequest("release-operation", update([]string{}, false)))
	rtNoErr(relay.garbageCollectRelayHistory())
	if _, ok := relay.snapshot.HandledCommands["move-queued-config"]; ok {
		t.Fatal("the released receipt is collected")
	}
}

func TestUnusedNativeEvidenceSurvivesAckPruningAndWorkerRestart(t *testing.T) {
	temp := t.TempDir()
	relay := rtMust(openRelay(t, temp, session, "old"))
	rtMust(relay.RecordObservation(rtOpenedSession("empty-native")))
	ordinal := relay.LatestOrdinal()
	digest := relay.LatestDigest()
	relay.Handle(relayRequest("ack-empty", core.RelayRequestAcknowledge{ThroughOrdinal: ordinal, ThroughDigest: digest}))
	rtNoErr(relay.flushForCleanShutdown())
	rtEqual(t, relay.snapshot.AcknowledgedThrough, ordinal)
	if _, err := relay.EventsAfter(0, core.RelayEventGenesisDigest); err == nil {
		t.Fatal("the acknowledged history is collected")
	}
	relay.Shutdown()
	relay = rtMust(openRelay(t, temp, session, "new"))
	if relay.NativeSessionMayHaveHistory() {
		t.Fatal("the unused evidence survives pruning")
	}
	rtEqual(t, relay.NativeSessionHistory(), NativeSessionHistoryCreatedHereUnused)

	evidence := relay.snapshot.NativeUseEvidence
	rtEqual(t, evidence.NativeSessionID, "empty-native")
	rtEqual(t, evidence.OpenedOrdinal, rtUint64(ordinal))
	rtEqual(t, evidence.Usage, core.NativeSessionUseUnused)
	rtEqual(t, evidence.Version, uint32(1))
}

func TestUncertainNativeUseSurvivesTerminalReceiptPruning(t *testing.T) {
	temp := t.TempDir()
	relay := rtMust(openRelay(t, temp, session, "old"))
	rtMust(relay.RecordObservation(rtOpenedSession("uncertain-native")))
	submitRelay(relay, "uncertain-prompt", prompt("possibly transmitted"))
	rtMust(relay.ClaimPendingCommands(true))
	rtMust(relay.RecordCommandRejected("uncertain-prompt", core.OutcomeReasonCommandFailed, "lost ACP reply"))
	withoutRelayCommitVerify(relay.db, func() {
		for i := 0; i <= core.RelayRetryIDRetention; i++ {
			submitRelay(relay, fmt.Sprintf("after-uncertain-%d", i), core.RelayCommandRecordNotice{Text: fmt.Sprintf("later %d", i)})
		}
	})
	throughOrdinal := relay.LatestOrdinal()
	throughDigest := relay.LatestDigest()
	relay.Handle(relayRequest("ack-uncertain", core.RelayRequestAcknowledge{ThroughOrdinal: throughOrdinal, ThroughDigest: throughDigest}))
	if _, ok := relay.snapshot.Dispatches["uncertain-prompt"]; ok {
		t.Fatal("the rejected prompt is collected")
	}
	relay.Shutdown()
	relay = rtMust(openRelay(t, temp, session, "new"))
	if !relay.NativeSessionMayHaveHistory() {
		t.Fatal("uncertain use may have history")
	}
	rtEqual(t, relay.snapshot.NativeUseEvidence.Usage, core.NativeSessionUseUnknown)
	rtNoErr(relay.MarkNativeSessionUsed())
	rtEqual(t, relay.snapshot.NativeUseEvidence.Usage, core.NativeSessionUseUsed)
}

// rtCut is `cut.try_recv().unwrap().unwrap()`: the cut must have arrived
// without an error.
func rtCut(t *testing.T, cut *LiveBaselineReceiver) core.LiveSessionBaseline {
	t.Helper()
	result, received := cut.TryRecv()
	if !received {
		t.Fatal("the cut has not arrived")
	}
	if result.Err != nil {
		t.Fatalf("the cut was refused: %v", result.Err)
	}
	return result.Baseline
}

func rtNoCut(t *testing.T, cut *LiveBaselineReceiver) {
	t.Helper()
	if result, received := cut.TryRecv(); received {
		t.Fatalf("the cut arrived early: %#v", result)
	}
}

func rtWaitMessage(t *testing.T, relay *DurableRelay, want string) {
	t.Helper()
	message, ok := relay.liveBaselineWaitMessage()
	if !ok || !strings.Contains(message, want) {
		t.Fatalf("wait message %q (%v) does not mention %q", message, ok, want)
	}
}

func TestAdoptionCutPrecedesQueuedWorkAndDoesNotHoldAnnouncedNativeWork(t *testing.T) {
	temp := t.TempDir()
	relay := rtMust(openRelay(t, temp, session, "test"))
	submitRelay(relay, "draining-prompt", prompt("first"))
	rtMust(relay.ClaimPendingCommands(true))
	submitRelay(relay, "queued-followup", prompt("next"))
	// A native turn has already been announced. It must run to completion,
	// whereas the relay's own queued prompt must wait behind the cut.
	if relay.airTasks == nil {
		relay.airTasks = map[string]*AirTaskEntry{}
	}
	relay.airTasks["held-native"] = &AirTaskEntry{
		sessionID: "native",
		taskID:    "held-native",
		state:     AirTaskState{Kind: AirTaskStateKindHeldTurn},
	}
	cut := relay.ReserveLiveBaseline()
	rtNoCut(t, cut)
	finishPrompt(relay, "draining-prompt")
	rtNoCut(t, cut)
	if relay.OperationalState().HarnessTurn == nil {
		t.Fatal("the announced native turn is open")
	}
	clear(relay.airTasks)
	rtMust(relay.RecordObservation(core.RelayObservationHarnessTurnSettled{Autonomous: nil, Origin: rtString("agent"), PromptInFlight: false}))
	baseline := rtCut(t, cut)
	rtEqual(t, baseline.State.Execution, core.RelayExecutionStateIdle)
	rtEqual(t, baseline.Queue[0].CommandID, "queued-followup")
	frontier := baseline.State.LatestOrdinal
	rtMust(relay.ClaimPendingCommands(true))
	rtEqual(t, relay.OperationalState().ActivePrompt.CommandID, "queued-followup")
	if relay.LatestOrdinal() <= frontier {
		t.Fatal("the followup runs after the cut")
	}
}

func TestAdoptionCutHoldsQueuedShellsButAllowsCancellationAndReleasesOnDrop(t *testing.T) {
	for _, disconnect := range []bool{false, true} {
		temp := t.TempDir()
		relay := rtMust(openRelay(t, temp, session, "test"))
		submitRelay(relay, "running-shell", core.RelayCommandRunUserShell{Command: "tail -f log"})
		rtMust(relay.ClaimPendingUserShellCommandsUpTo(1))
		submitRelay(relay, "queued-shell", core.RelayCommandRunUserShell{Command: "printf next"})
		cut := relay.ReserveLiveBaseline()
		rtWaitMessage(t, relay, "tail -f log")
		if claimed := rtMust(relay.ClaimPendingUserShellCommandsUpTo(1)); len(claimed) != 0 {
			t.Fatalf("the cut holds queued shells: %#v", claimed)
		}
		if disconnect {
			cut.Close()
			rtNoErr(relay.resumeAfterAdoptionWait())
			if relay.liveBaselinePending() {
				t.Fatal("a dropped reservation releases the hold")
			}
			rtEqual(t, rtMust(relay.ClaimPendingUserShellCommandsUpTo(1))[0].CommandID, "queued-shell")
		} else {
			submitRelay(relay, "cancel-running", core.RelayCommandCancelUserShell{ShellCommandID: "running-shell"})
			rtEqual(t, rtMust(relay.ClaimPendingUserShellCommandsUpTo(1))[0].CommandID, "cancel-running")
			rtMust(relay.RecordCommandCompleted("running-shell", core.RelayCommandOutcomeUserShell{Result: successfulShell("tail -f log", "")}))
			baseline := rtCut(t, cut)
			rtEqual(t, len(baseline.State.ActiveUserShells), 1)
			rtEqual(t, baseline.State.ActiveUserShells[0].CommandID, "queued-shell")
			if baseline.State.ActiveUserShells[0].StartedAtMs != nil {
				t.Fatal("the queued shell has not started")
			}
			rtEqual(t, rtMust(relay.ClaimPendingUserShellCommandsUpTo(1))[0].CommandID, "queued-shell")
		}
	}
}

func TestAdoptionCutWaitsForClearAndIgnoresDeadFormResponders(t *testing.T) {
	temp := t.TempDir()
	relay := clearableRelay(t, temp)
	submitRelay(relay, "clear-before-cut", core.RelayCommandClearContext{})
	cut := relay.ReserveLiveBaseline()
	rtNoCut(t, cut)
	rtWaitMessage(t, relay, "/clear")
	rtMust(relay.RecordCommandInterrupted("clear-before-cut", core.OutcomeReasonRuntimeFailure, "runtime restarted"))
	rtCut(t, cut)
	question := rtMust(core.ElicitationRequestFromACPParams("dead-question", json.RawMessage(
		`{"mode":"form","sessionId":"`+session+`","message":"Approve?","requestedSchema":{"type":"object","properties":{}}}`)))
	rtMust(relay.RecordObservation(core.RelayObservationElicitationRequested{Request: question}))
	rtMust(relay.RecordObservation(core.RelayObservationSessionRestarted{}))
	if questions := rtMust(relay.LiveSessionBaseline()).Questions; len(questions) != 0 {
		t.Fatalf("a dead responder's question is dropped: %#v", questions)
	}
}

func TestAdoptionCutWaitsForAnUnownedForegroundTool(t *testing.T) {
	temp := t.TempDir()
	relay := rtMust(openRelay(t, temp, session, "test"))
	rtMust(relay.RecordSessionUpdate(rtSessionUpdateJSON(`{"sessionUpdate":"tool_call","toolCallId":"unowned-build","title":"cargo test","status":"in_progress","kind":"execute"}`)))
	if relay.snapshot.ActivePrompt != nil || relay.snapshot.HarnessTurn != nil {
		t.Fatal("the tool has no owner")
	}
	cut := relay.ReserveLiveBaseline()
	rtNoCut(t, cut)
	rtWaitMessage(t, relay, "cargo test")
	rtMust(relay.RecordSessionUpdate(rtSessionUpdateJSON(`{"sessionUpdate":"tool_call_update","toolCallId":"unowned-build","status":"completed"}`)))
	rtCut(t, cut)
}

func TestAdoptionWaitKeepsAutomaticSteeringQueuedUntilAfterTheCut(t *testing.T) {
	temp := t.TempDir()
	relay := rtMust(openRelay(t, temp, session, "test"))
	relay.SetSteeringSupported(rtBool(true))
	relay.SetAutomaticSteering(true)
	submitRelay(relay, "running-prompt", prompt("first"))
	rtMust(relay.ClaimPendingCommands(true))
	cut := relay.ReserveLiveBaseline()
	submitRelay(relay, "followup-prompt", prompt("next"))
	rtNoClaims(t, relay)
	if relay.OperationalState().Steering != nil {
		t.Fatal("the cut holds automatic steering")
	}
	finishPrompt(relay, "running-prompt")
	baseline := rtCut(t, cut)
	rtEqual(t, baseline.Queue[0].CommandID, "followup-prompt")
	rtMust(relay.ClaimPendingCommands(true))
	rtEqual(t, relay.OperationalState().ActivePrompt.CommandID, "followup-prompt")
	if relay.LatestOrdinal() <= baseline.State.LatestOrdinal {
		t.Fatal("the followup runs after the cut")
	}
}

func TestAdoptionCutWaitsForPromotedConfiguration(t *testing.T) {
	temp := t.TempDir()
	relay := rtMust(openRelay(t, temp, session, "test"))
	submitRelay(relay, "config-before-cut", setConfig("model", "chosen"))
	rtMust(relay.ClaimPendingCommands(true))
	cut := relay.ReserveLiveBaseline()
	rtNoCut(t, cut)
	rtWaitMessage(t, relay, "configuration")
	completeAppliedConfig(t, relay, "config-before-cut", "model", "chosen")
	rtEqual(t, rtCut(t, cut).State.Config["model"], "chosen")
}

func TestAdoptionCutWaitsForAModeDispatchToFinish(t *testing.T) {
	for _, mode := range []struct {
		id      string
		command core.RelayCommand
		outcome core.RelayCommandOutcome
	}{
		{"mode-before-cut", core.RelayCommandSetSessionMode{ModeID: "agent"}, core.RelayCommandOutcomeSessionModeSet{}},
		{"policy-before-cut", core.RelayCommandRestoreExecutionMode{}, core.RelayCommandOutcomeConfigured{}},
	} {
		temp := t.TempDir()
		relay := rtMust(openRelay(t, temp, session, "test"))
		submitRelay(relay, mode.id, mode.command)
		rtMust(relay.ClaimPendingCommands(true))
		cut := relay.ReserveLiveBaseline()
		rtNoCut(t, cut)
		rtWaitMessage(t, relay, "configuration")
		rtMust(relay.RecordCommandCompleted(mode.id, mode.outcome))
		rtCut(t, cut)
	}
}

func TestAdoptionCutWaitsForLiveTerminalsAndKeepsTheFollowupQueued(t *testing.T) {
	temp := t.TempDir()
	relay := rtMust(openRelay(t, temp, session, "test"))
	rtNoErr(relay.AgentTerminalStarted(core.ActiveAgentTerminal{TerminalID: "live-terminal", Command: "tail -f work.log", StartedAtMs: 1}))
	cut := relay.ReserveLiveBaseline()
	submitRelay(relay, "after-terminal", prompt("continue"))
	rtNoCut(t, cut)
	rtNoClaims(t, relay)
	rtWaitMessage(t, relay, "tail -f work.log")
	rtNoErr(relay.AgentTerminalClosed("live-terminal"))
	baseline := rtCut(t, cut)
	if len(baseline.State.ActiveAgentTerminals) != 0 {
		t.Fatalf("%#v", baseline.State.ActiveAgentTerminals)
	}
	rtEqual(t, baseline.Queue[0].CommandID, "after-terminal")
	rtMust(relay.ClaimPendingCommands(true))
	if relay.LatestOrdinal() <= baseline.State.LatestOrdinal {
		t.Fatal("the followup runs after the cut")
	}
}

func TestAdoptionCutWaitsForAGoalResumeBeforeItsTurnOpens(t *testing.T) {
	temp := t.TempDir()
	relay := rtMust(openRelay(t, temp, session, "test"))
	submitRelay(relay, "resume-without-turn", core.RelayCommandGoalControl{Action: core.GoalControlActionResume})
	rtMust(relay.ClaimPendingCommands(true))
	if relay.snapshot.HarnessTurn != nil || relay.snapshot.ActivePrompt != nil {
		t.Fatal("the resume has not opened a turn")
	}
	cut := relay.ReserveLiveBaseline()
	rtNoCut(t, cut)
	if !slices.ContainsFunc(englishBlockers(relay.adoptionBlockers()), func(blocker string) bool { return strings.Contains(blocker, "goal resume") }) {
		t.Fatalf("%v", englishBlockers(relay.adoptionBlockers()))
	}
	rtMust(relay.RecordCommandCompleted("resume-without-turn", core.RelayCommandOutcomeGoalControlled{}))
	rtCut(t, cut)
}

// rtWithRelayLock runs body under a Lock guard, as `relay.lock().unwrap()`.
func rtWithRelayLock(cell *RelayCell, body func(relay *DurableRelay)) {
	cell.Write(func(guard *DurableRelay) {

		body(guard)
	})
}

// rtWithRelayObserve runs body under an Observe guard, as `relay.observe()`.
func rtWithRelayObserve(cell *RelayCell, body func(relay *DurableRelay)) {
	cell.Read(func(guard *DurableRelay) {

		body(guard)
	})
}

func rtGoalSnapshotJSON(text string) *core.GoalSnapshot {
	var goal core.GoalSnapshot
	rtNoErr(json.Unmarshal([]byte(text), &goal))
	return &goal
}

// Automatic reopen and answered native resumes have no command dispatch to block a cut.
//
// Hard-won: d5c0c25: an unrelated shell cancellation released the native resume reservation.
func TestAdoptionCutWaitsForUnledgeredNativeResumeUntilItsTurnEnds(t *testing.T) {
	temp := t.TempDir()
	cell := NewRelayCell(rtMust(openRelay(t, temp, session, "test")))
	pendingResumes := func() int {
		count := 0
		rtWithRelayObserve(cell, func(relay *DurableRelay) { count = len(relay.pendingNativeResumes) })
		return count
	}
	reserve := func() *LiveBaselineReceiver {
		var cut *LiveBaselineReceiver
		rtWithRelayLock(cell, func(relay *DurableRelay) { cut = relay.ReserveLiveBaseline() })
		return cut
	}
	update := func(text string) {
		rtWithRelayLock(cell, func(relay *DurableRelay) { rtMust(relay.RecordSessionUpdate(rtSessionUpdateJSON(text))) })
	}
	rtWithRelayLock(cell, func(relay *DurableRelay) {
		submitRelay(relay, "unrelated-shell", core.RelayCommandRunUserShell{Command: "tail -f previous.log"})
		rtMust(relay.ClaimPendingUserShellCommandsUpTo(1))
	})
	rtWithRelayLock(cell, func(relay *DurableRelay) {
		rtNoErr(relay.nativeGoalResumeSent(1, rtGoalSnapshotJSON(`{"objective":"resume this goal","createdAt":1,"status":"paused"}`)))
	})
	cut := reserve()
	rtNoCut(t, cut)
	rtWithRelayObserve(cell, func(relay *DurableRelay) {
		if !slices.ContainsFunc(englishBlockers(relay.adoptionBlockers()), func(blocker string) bool { return strings.Contains(blocker, "goal resume") }) {
			t.Fatalf("%v", englishBlockers(relay.adoptionBlockers()))
		}
	})
	rtWithRelayLock(cell, func(relay *DurableRelay) {
		submitRelay(relay, "unrelated-shell-cancel", core.RelayCommandCancelUserShell{ShellCommandID: "unrelated-shell"})
		rtMust(relay.ClaimPendingUserShellCommandsUpTo(1))
		rtMust(relay.RecordCommandCompleted("unrelated-shell-cancel", core.RelayCommandOutcomeUserShellCancelled{}))
		rtMust(relay.RecordCommandCompleted("unrelated-shell", core.RelayCommandOutcomeUserShell{Result: successfulShell("tail -f previous.log", "")}))
		if len(relay.pendingNativeResumes) == 0 {
			t.Fatal("an unrelated cancellation keeps the resume reservation")
		}
	})
	// Native acknowledgement does not settle the resumed turn.
	rtNoCut(t, cut)
	rtWithRelayLock(cell, func(relay *DurableRelay) {
		rtMust(relay.RecordObservation(core.RelayObservationHarnessTurnStarted{StartedAtMs: 1}))
		rtMust(relay.RecordObservation(core.RelayObservationHarnessTurnSettled{Autonomous: nil, Origin: nil, PromptInFlight: false}))
		if len(relay.pendingNativeResumes) == 0 {
			t.Fatal("an unrelated turn keeps the resume reservation")
		}
		rtNoCut(t, cut)
	})
	// Hard-won: 0c505b8: repeated paused metadata was mistaken for resume settlement.
	for _, tokensUsed := range []int{0, 10} {
		update(fmt.Sprintf(`{"sessionUpdate":"session_info_update","_meta":{"goal":{"objective":"resume this goal","createdAt":1,"status":"paused","tokensUsed":%d}}}`, tokensUsed))
		if pendingResumes() == 0 {
			t.Fatal("paused metadata does not settle the resume")
		}
		rtNoCut(t, cut)
	}
	update(`{"sessionUpdate":"session_info_update","_meta":{"goal":{"objective":"resume this goal","createdAt":1,"status":"active"},"execution":{"version":1,"status":"running","turnId":"resumed-goal"}}}`)
	rtNoCut(t, cut)
	rtEqual(t, pendingResumes(), 0)
	rtWithRelayLock(cell, func(relay *DurableRelay) {
		rtMust(relay.RecordObservation(core.RelayObservationHarnessTurnSettled{PromptInFlight: false, Origin: nil, Autonomous: nil}))
	})
	rtCut(t, cut)
	// A local request error/timeout is not proof of rejection. A later goal
	// clear is authoritative and supersedes the already-sent resume.
	rtWithRelayLock(cell, func(relay *DurableRelay) { rtNoErr(relay.nativeGoalResumeSent(2, nil)) })
	rejectedCut := reserve()
	rtNoCut(t, rejectedCut)
	// Hard-won: 1f0ee89: arrival after a marker did not tie idle to that resume.
	update(`{"sessionUpdate":"session_info_update","_meta":{"execution":{"version":1,"status":"idle","turnId":"resumed-goal"}}}`)
	rtWithRelayObserve(cell, func(relay *DurableRelay) {
		rtEqual(t, relay.snapshot.Goal.Execution.Status, "idle")
	})
	rtNoCut(t, rejectedCut)
	if pendingResumes() == 0 {
		t.Fatal("idle execution of the old turn does not settle the resume")
	}

	update(`{"sessionUpdate":"session_info_update","_meta":{"goal":null}}`)
	rtCut(t, rejectedCut)
	// Hard-won: 282a657: an explicit clear could not retire a resume with no known goal.
	rtWithRelayLock(cell, func(relay *DurableRelay) { rtNoErr(relay.nativeGoalResumeSent(20, nil)) })
	rtWithRelayObserve(cell, func(relay *DurableRelay) {
		if relay.pendingNativeResumes[0].goal != nil {
			t.Fatal("the resume has no known goal")
		}
	})
	unknownCut := reserve()
	update(`{"sessionUpdate":"session_info_update","_meta":{"execution":{"version":1,"status":"idle"}}}`)
	rtNoCut(t, unknownCut)
	update(`{"sessionUpdate":"session_info_update","_meta":{"goal":null}}`)
	rtCut(t, unknownCut)
	// Hard-won: 655be2b: a definitive refusal must not retire another request.
	rtWithRelayLock(cell, func(relay *DurableRelay) { rtNoErr(relay.nativeGoalResumeSent(3, nil)) })
	rtWithRelayLock(cell, func(relay *DurableRelay) { rtNoErr(relay.nativeGoalResumeSent(4, nil)) })
	refusedCut := reserve()
	rtWithRelayLock(cell, func(relay *DurableRelay) { relay.nativeGoalResumeRejected(3) })
	rtNoCut(t, refusedCut)
	rtWithRelayLock(cell, func(relay *DurableRelay) { relay.nativeGoalResumeRejected(4) })
	rtCut(t, refusedCut)
	rtWithRelayLock(cell, func(relay *DurableRelay) {
		rtNoErr(relay.nativeGoalResumeSent(6, rtGoalSnapshotJSON(`{"objective":"new goal","createdAt":2,"status":"paused"}`)))
	})
	update(`{"sessionUpdate":"session_info_update","_meta":{"goal":{"objective":"new goal","createdAt":2,"status":"paused"}}}`)
	deactivatedCut := reserve()
	rtNoCut(t, deactivatedCut)
	update(`{"sessionUpdate":"session_info_update","_meta":{"goal":{"objective":"new goal","createdAt":2,"status":"complete"}}}`)
	rtCut(t, deactivatedCut)
	rtWithRelayLock(cell, func(relay *DurableRelay) { rtNoErr(relay.nativeGoalResumeSent(5, nil)) })
	exitedCut := reserve()
	rtNoCut(t, exitedCut)
	rtWithRelayLock(cell, func(relay *DurableRelay) {
		rtMust(relay.RecordObservation(core.RelayObservationSessionRestarted{}))
	})
	rtCut(t, exitedCut)
}

// Hard-won: 64493cb: a durable ACK with an uncleared full active file prevented the first restart append.
func TestStartupCollectsAnAcknowledgedFullActiveSegmentBeforeAppending(t *testing.T) {
	temp := t.TempDir()
	relay := rtMust(openRelay(t, temp, session, "old"))
	rtMust(relay.RecordObservation(core.RelayObservationWarning{Message: "before acknowledgement"}))
	frontier := relay.LatestOrdinal()
	digest := relay.LatestDigest()
	// Crash between the durable ACK and physical active-file replacement.
	relay.snapshot.AcknowledgedThrough = frontier
	relay.snapshot.AcknowledgedDigest = digest
	rtNoErr(relay.persistSnapshot())
	relay.Shutdown()

	relay.Shutdown()
	relay = rtMust(openRelay(t, temp, session, "new"))
	rtMust(relay.RecordObservation(core.RelayObservationSessionRestarted{}))
	rtEqual(t, relay.LatestOrdinal(), frontier+1)
	relay.Shutdown()
	relay = rtMust(openRelay(t, temp, session, "newer"))
	events := rtMust(relay.EventsAfter(frontier, digest))
	rtEqual(t, len(events), 1)
	if _, ok := events[0].Observation.(core.RelayObservationSessionRestarted); !ok {
		t.Fatalf("%#v", events[0].Observation)
	}
}

// rtJudgeEvidence is the turn evidence a judge reads, with default facts.
func rtJudgeEvidence(relay *DurableRelay, harness core.HarnessKind, phase core.TurnPhase) core.TurnEvidence {
	facts := core.DefaultActivityFacts()
	return relay.TurnContext().Evidence(harness, phase, &facts, 0)
}

func rtFormQuestion(id, message string) core.ElicitationRequest {
	return rtMust(core.ElicitationRequestFromACPParams(id, json.RawMessage(
		`{"mode":"form","sessionId":"`+session+`","message":"`+message+`","requestedSchema":{"type":"object","properties":{}}}`)))
}

// Hard-won: b4985a8: SessionOpened discarded a new bridge's still-live startup form.
func TestFormsOpenedDuringBridgeStartupSurviveSessionOpenAndAckPruning(t *testing.T) {
	for _, resumed := range []bool{false, true} {
		temp := t.TempDir()
		relay := rtMust(openRelay(t, temp, session, "test"))
		rtMust(relay.RecordObservation(core.RelayObservationElicitationRequested{Request: rtFormQuestion("old-runtime", "Approve?")}))
		rtMust(relay.RecordObservation(core.RelayObservationSessionRestarted{}))
		live := rtFormQuestion("new-opening-runtime", "Approve?")
		rtMust(relay.RecordObservation(core.RelayObservationElicitationRequested{Request: live}))
		opened := rtOpenedSession("new-native")
		opened.Resumed = resumed
		rtMust(relay.RecordObservation(opened))
		projection := rtProjectSession(relay)
		rtEqual(t, projection.PendingElicitations, []core.ElicitationRequest{live})
		pending, ok := relay.snapshot.PendingElicitations[live.ID]
		if !ok || pending == nil {
			t.Fatalf("the live form is pending: %#v", relay.snapshot.PendingElicitations)
		}
		rtEqual(t, *pending, live)
		frontier := relay.LatestOrdinal()
		acknowledgeRelay(relay, "collect-startup", frontier)
		relay.Shutdown()
		relay = rtMust(openRelay(t, temp, session, "reopened"))
		pending, ok = relay.snapshot.PendingElicitations[live.ID]
		if !ok || pending == nil {
			t.Fatalf("the live form survives pruning: %#v", relay.snapshot.PendingElicitations)
		}
		rtEqual(t, *pending, live)
		// Reopening does not resurrect the old bridge's responder.
		if questions := rtMust(relay.LiveSessionBaseline()).Questions; len(questions) != 0 {
			t.Fatalf("%#v", questions)
		}
		rtMust(relay.RecordObservation(core.RelayObservationSessionRestarted{}))
		if questions := rtMust(relay.LiveSessionBaseline()).Questions; len(questions) != 0 {
			t.Fatalf("%#v", questions)
		}
	}
}

// Hard-won: bd33e3913: pruning a queued prompt lost its later delivery boundary on replay.
func TestReplayedDeliveryWithoutQueueEventResetsThePreviousReply(t *testing.T) {
	for _, replay := range []struct{ steered, finished, replied bool }{
		{false, false, false},
		{true, false, false},
		{false, true, false},
		{false, true, true},
	} {
		temp := t.TempDir()
		relay := rtMust(openRelay(t, temp, session, "first-turn"))
		submitRelay(relay, "first-prompt", prompt("first request"))
		rtMust(relay.ClaimPendingCommands(true))
		submitRelay(relay, "second-prompt", prompt("second request"))
		through := relay.LatestOrdinal()
		acknowledgeRelay(relay, "collect-queue", through)
		rtMust(relay.RecordSessionUpdate(rtSessionUpdateJSON(`{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"first answer"}}`)))
		if replay.steered {
			submitRelay(relay, "confirm-correction", core.RelayCommandSteer{ActivePromptID: "first-prompt", QueuedPromptID: "second-prompt"})
			rtMust(relay.ClaimPendingCommands(true))
			rtMust(relay.RecordCommandCompleted("confirm-correction", core.RelayCommandOutcomeSteered{QueuedCommandID: "second-prompt"}))
			if _, ok := relay.snapshot.Dispatches["second-prompt"]; ok {
				t.Fatal("the steered prompt is delivered")
			}
		} else {
			finishPrompt(relay, "first-prompt")
			rtMust(relay.ClaimPendingCommands(true))
			rtEqual(t, relay.snapshot.ActivePrompt.CommandID, "second-prompt")
		}
		// Hard-won: c624e4aba: a completed prompt lost its boundary with its dispatch.
		if replay.finished {
			if replay.replied {
				rtMust(relay.RecordSessionUpdate(rtSessionUpdateJSON(`{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"second answer"}}`)))
			}
			finishPrompt(relay, "second-prompt")
			if _, ok := relay.snapshot.Dispatches["second-prompt"]; ok {
				t.Fatal("the finished prompt is collected")
			}
		}
		relay.Shutdown()
		relay = rtMust(openRelay(t, temp, session, "second-turn"))
		expectedTail := ""
		if replay.replied {
			expectedTail = "second answer"
		}
		rtEqual(t, rtJudgeEvidence(relay, core.HarnessKindCodex, core.TurnPhaseRunning).UserPromptTail, "second request")
		rtEqual(t, rtJudgeEvidence(relay, core.HarnessKindCodex, core.TurnPhaseRunning).AssistantTextTail, expectedTail)
		rtMust(relay.RecordObservation(rtSessionConfigured()))
		rtMust(relay.ClaimPendingCommands(true))
		rtEqual(t, rtJudgeEvidence(relay, core.HarnessKindCodex, core.TurnPhaseRunning).AssistantTextTail, expectedTail)
	}
}

// rtFindMessage is the authorization message with the ID.
func rtFindMessage(t *testing.T, history *core.ContextHistory, id string) core.EvidenceMessage {
	t.Helper()
	for _, message := range history.Messages {
		if message.ID == id {
			return message
		}
	}
	t.Fatalf("no message %s in %#v", id, history.Messages)
	return core.EvidenceMessage{}
}

// Hard-won: bd33e3913: a recovery question inherited the interrupted reply's explicit ID.
func TestRestartContinuationStartsANewAuthorizationMessageForAnUnlabelledQuestion(t *testing.T) {
	temp := t.TempDir()
	relay := rtMust(openRelay(t, temp, session, "interrupted"))
	submitRelay(relay, "original", prompt("do the work"))
	rtMust(relay.ClaimPendingCommands(true))
	rtMust(relay.RecordSessionUpdate(rtSessionUpdateJSON(`{"sessionUpdate":"agent_message_chunk","messageId":"interrupted-reply","content":{"type":"text","text":"working"}}`)))
	rtNoErr(relay.flushForCleanShutdown())
	relay.Shutdown()
	relay = rtMust(openRelay(t, temp, session, "recovery"))
	rtMust(relay.RecordObservation(rtSessionConfigured()))
	recovery := rtMust(relay.ClaimPendingCommands(true))
	if !core.IsRestartContinuation(recovery[0].CommandID) {
		t.Fatalf("unexpected recovery %s", recovery[0].CommandID)
	}
	rtMust(relay.RecordSessionUpdate(rtSessionUpdateJSON(`{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"Which option?"}}`)))
	rtNoErr(relay.flushPendingTextChunk())
	// Hard-won: 798a9157c: the auxiliary tail still inherited the old explicit message ID.
	rtEqual(t, rtJudgeEvidence(relay, core.HarnessKindCodex, core.TurnPhaseRunning).AssistantTextTail, "Which option?")
	history := relay.snapshot.AuthorizationContext()
	question := history.Messages[len(history.Messages)-1]
	rtEqual(t, question.Text, "Which option?")
	if question.ID == "interrupted-reply" {
		t.Fatal("the question has its own message")
	}
	rtEqual(t, rtFindMessage(t, history, "interrupted-reply").Text, "working")
	// Hard-won: c624e4aba: a completed continuation has no queue event or dispatch to replay.
	finishPrompt(relay, recovery[0].CommandID)
	relay.Shutdown()
	relay = rtMust(openRelay(t, temp, session, "completed-recovery"))
	rtEqual(t, rtJudgeEvidence(relay, core.HarnessKindCodex, core.TurnPhaseReplied).AssistantTextTail, "Which option?")
}

// Hard-won: 7211dfd7b: an autonomous unlabelled reply inherited a completed prompt's explicit ID.
func TestAutonomousReplyAfterCompletedPromptHasItsOwnJudgmentTail(t *testing.T) {
	temp := t.TempDir()
	relay := rtMust(openRelay(t, temp, session, "human-reply"))
	relay.SetHarnessTurnPolicy(HarnessTurnPolicyClaudeAdapter)
	setVerdictHarness(t, relay, core.HarnessKindClaude)
	submitRelay(relay, "human-prompt", prompt("do the work"))
	rtMust(relay.ClaimPendingCommands(true))
	rtMust(relay.RecordSessionUpdate(rtSessionUpdateJSON(`{"sessionUpdate":"agent_message_chunk","messageId":"human-reply","content":{"type":"text","text":"finished human work"}}`)))
	finishPrompt(relay, "human-prompt")
	rtMust(relay.RecordSessionUpdate(rtSessionUpdateJSON(`{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"autonomous reply"}}`)))
	rtNoErr(relay.flushPendingTextChunk())
	if relay.snapshot.HarnessTurn == nil {
		t.Fatal("the reply opens a harness turn")
	}
	check := func(relay *DurableRelay) {
		t.Helper()
		rtEqual(t, rtJudgeEvidence(relay, core.HarnessKindClaude, core.TurnPhaseRunning).AssistantTextTail, "autonomous reply")
	}
	check(relay)
	relay.Shutdown()
	relay = rtMust(openRelay(t, temp, session, "autonomous-reopen"))
	check(relay)
}

// Hard-won: c82699f02: Codex native markers split the reply of a still-running ACP prompt.
func TestPromptedReplySurvivesNativeStartAndSettleMarkers(t *testing.T) {
	temp := t.TempDir()
	relay := rtMust(openRelay(t, temp, session, "prompted-native"))
	relay.SetHarnessTurnPolicy(HarnessTurnPolicyCodexAdapter)
	submitRelay(relay, "prompt-native-turn", prompt("answer this"))
	rtMust(relay.ClaimPendingCommands(true))
	rtMust(relay.RecordSessionUpdate(rtSessionUpdateJSON(`{"sessionUpdate":"agent_message_chunk","messageId":"prompt-reply","content":{"type":"text","text":"before start; "}}`)))
	rtMust(relay.RecordObservation(core.RelayObservationHarnessTurnStarted{StartedAtMs: 100}))
	if relay.snapshot.HarnessTurn.Autonomous {
		t.Fatal("a prompt owns the native turn")
	}
	rtMust(relay.RecordSessionUpdate(rtSessionUpdateJSON(`{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"after start; "}}`)))
	rtMust(relay.RecordObservation(core.RelayObservationHarnessTurnSettled{Autonomous: nil, Origin: nil, PromptInFlight: true}))
	rtMust(relay.RecordSessionUpdate(rtSessionUpdateJSON(`{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"after settle"}}`)))
	rtNoErr(relay.flushPendingTextChunk())
	check := func(relay *DurableRelay) {
		t.Helper()
		rtEqual(t, rtJudgeEvidence(relay, core.HarnessKindCodex, core.TurnPhaseRunning).AssistantTextTail, "before start; after start; after settle")
	}
	check(relay)
	relay.Shutdown()
	relay = rtMust(openRelay(t, temp, session, "prompted-native-reopen"))
	check(relay)
}

// Hard-won: e06c07a69: restarted autonomous turns lost their start proofs and merged on replay.
func TestBridgeRestartsKeepInterruptedAutonomousRepliesSeparateOnReopen(t *testing.T) {
	temp := t.TempDir()
	relay := rtMust(openRelay(t, temp, session, "autonomous-restarts"))
	relay.SetHarnessTurnPolicy(HarnessTurnPolicyClaudeAdapter)
	rtMust(relay.RecordSessionUpdate(rtSessionUpdateJSON(`{"sessionUpdate":"agent_message_chunk","messageId":"first-autonomous-reply","content":{"type":"text","text":"first reply"}}`)))
	rtMust(relay.RecordObservation(core.RelayObservationSessionRestarted{}))
	rtMust(relay.RecordSessionUpdate(rtSessionUpdateJSON(`{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"second reply"}}`)))
	rtMust(relay.RecordObservation(core.RelayObservationSessionRestarted{}))
	if relay.snapshot.HarnessTurn != nil {
		t.Fatal("a restart ends the turn")
	}
	if rtCountObservations[core.RelayObservationHarnessTurnSettled](observations(t, relay)) != 0 {
		t.Fatal("a restart settles nothing")
	}
	check := func(relay *DurableRelay) {
		t.Helper()
		rtEqual(t, rtJudgeEvidence(relay, core.HarnessKindClaude, core.TurnPhaseReplied).AssistantTextTail, "second reply")
	}
	check(relay)
	history := relay.snapshot.AuthorizationContext()
	rtEqual(t, history.Messages[len(history.Messages)-1].Text, "second reply")
	rtEqual(t, rtFindMessage(t, history, "first-autonomous-reply").Text, "first reply")
	relay.Shutdown()
	relay = rtMust(openRelay(t, temp, session, "autonomous-restarts-reopen"))
	check(relay)
}

// #1803: stale running execution can block Suspend and mailbox wake after restart.
func TestCodexRestartBetweenNativeTurnsReleasesCancelledPrompt(t *testing.T) {
	root := t.TempDir()
	relay := rtMust(openRelay(t, root, session, "test"))
	setVerdictHarness(t, relay, core.HarnessKindCodex)
	relay.SetHarnessTurnPolicy(HarnessTurnPolicyCodexAdapter)
	rtMust(relay.RecordObservation(rtSessionConfigured()))
	submitRelay(relay, "running-prompt", prompt("keep working"))
	rtMust(relay.ClaimPendingCommands(true))
	rtMust(relay.RecordSessionUpdate(rtSessionInfoMeta(`{"execution":{"version":1,"status":"running","turnId":"first"}}`)))
	submitRelay(relay, "cancel-running-prompt", relay.OperationalState().TurnControls.Interrupt)
	rtMust(relay.ClaimPendingCommands(true))
	rtEqual(t, relay.snapshot.CancellingPromptID, rtString("running-prompt"))

	// A successor running update settles the first native turn before
	// recording the next start. Stop at that durable journal prefix.
	rtNoErr(relay.settleCodexTurn())
	relay.Shutdown()
	relay = rtMust(openRelay(t, root, session, "test"))
	setVerdictHarness(t, relay, core.HarnessKindCodex)
	relay.SetHarnessTurnPolicy(HarnessTurnPolicyCodexAdapter)
	rtMust(relay.RecordObservation(core.RelayObservationSessionRestarted{}))
	rtMust(relay.RecordObservation(rtSessionConfigured()))
	rtMust(relay.RecordSessionUpdate(rtSessionInfoMeta(`{"goal":null,"execution":{"version":1,"status":"idle"}}`)))

	materialized := rtProjectSession(relay)
	rtEqual(t, materialized.Execution, core.MaterializedExecutionStateIdle{})
	if materialized.ActiveTurn != nil {
		t.Fatalf("materialized turn survived restart: %v", materialized.ActiveTurn)
	}
	state := relay.OperationalState()
	rtEqual(t, state.ACPReady, rtBool(true))
	if state.ActivePrompt != nil || state.HarnessTurn != nil || state.Goal.Running() || len(state.QueuedPrompts) != 0 {
		t.Fatalf("cancelled work survived restart: prompt %v, turn %v, goal %v, queue %v", state.ActivePrompt, state.HarnessTurn, state.Goal, state.QueuedPrompts)
	}
	if verdict := relay.workerIdleVerdict(true, nil, nil); !verdict.IsIdle() {
		t.Errorf("Suspend blocked after restart with execution %v: %v", state.Execution, verdict.Reasons())
	}
	event := mailboxFixtureEvent("wake-event", true)
	submitRelay(relay, "deliver-wake", core.RelayCommandDeliverMailboxEvent{Event: event})
	claimed := rtMust(relay.ClaimPendingCommands(true))
	if len(claimed) != 1 {
		t.Fatalf("expected mailbox wake, claimed %v, pending %v", claimed, relay.snapshot.PendingMailboxEvents)
	}
	rtEqual(t, claimed[0].Command, core.RelayCommandMailboxWake{Events: []core.MailboxEvent{event}})
}

func TestRestartPreservesPendingClear(t *testing.T) {
	root := t.TempDir()
	relay := clearableRelay(t, root)
	submitRelay(relay, "clear-request", core.RelayCommandClearContext{})
	relay.Shutdown()
	relay = rtMust(openRelay(t, root, session, "test"))
	rtMust(relay.RecordObservation(core.RelayObservationSessionRestarted{}))
	rtMust(relay.RecordObservation(rtSessionConfigured()))
	rtEqual(t, relay.OperationalState().Execution, core.RelayExecutionStateRunning)
	claimed := rtMust(relay.ClaimPendingCommands(true))
	rtEqual(t, len(claimed), 1)
	rtEqual(t, claimed[0].Command, core.RelayCommandClearContext{})
}

func TestNativeGoalKeepsPromptToolsLiveUntilItsOwnSettlement(t *testing.T) {
	for _, policy := range []HarnessTurnPolicy{HarnessTurnPolicyCodexAdapter, HarnessTurnPolicyDisabled} {
		temp := t.TempDir()
		relay := rtMust(openRelay(t, temp, session, "test"))
		relay.SetHarnessTurnPolicy(policy)
		submitRelay(relay, "native-goal-prompt", prompt("keep working"))
		rtMust(relay.ClaimPendingCommands(true))
		execution := func(status string) schema.SessionUpdate {
			return rtSessionUpdateJSON(`{"sessionUpdate":"session_info_update",` +
				`"_meta":{"execution":{"version":1,"status":"` + status + `","turnId":"native-goal"}}}`)
		}
		rtMust(relay.RecordSessionUpdate(execution("running")))
		var marker *core.StoredHarnessTurn
		if relay.snapshot.HarnessTurn != nil {
			copied := *relay.snapshot.HarnessTurn
			marker = &copied
		}
		if policy == HarnessTurnPolicyCodexAdapter {
			if marker == nil || marker.Autonomous {
				t.Fatalf("%v: marker = %#v", policy, marker)
			}
		} else if marker != nil {
			t.Fatalf("%v: marker = %#v", policy, marker)
		}
		rtMust(relay.RecordSessionUpdate(toolCallUpdate()))
		watchdog := relay.ToolsInFlight()

		finishPrompt(relay, "native-goal-prompt")
		continuing := relay.OperationalState()
		if continuing.ActivePrompt != nil {
			t.Fatalf("%v: active prompt %#v", policy, continuing.ActivePrompt)
		}
		if !continuing.Goal.Running() {
			t.Fatalf("%v: the goal stopped", policy)
		}
		rtEqual(t, continuing.Execution, core.RelayExecutionStateRunning)
		rtEqual(t, len(continuing.ToolsInFlight), 1)

		inProgress := schema.ToolCallStatusInProgress
		runningTool := schema.SessionUpdate{
			Kind:           schema.SessionUpdateKindToolCallUpdate,
			ToolCallUpdate: &schema.ToolCallUpdate{ToolCallID: "call-1", Status: &inProgress},
		}
		rtMust(relay.RecordSessionUpdate(runningTool))
		rtEqual(t, watchdog.Snapshot()[0].Status, schema.ToolCallStatusInProgress)
		newTool := schema.SessionUpdate{
			Kind:     schema.SessionUpdateKindToolCall,
			ToolCall: &schema.ToolCall{ToolCallID: "native-tool", Title: "Continue"},
		}
		rtMust(relay.RecordSessionUpdate(newTool))
		rtEqual(t, len(watchdog.Snapshot()), 2)

		rtMust(relay.RecordSessionUpdate(execution("idle")))
		if relay.snapshot.HarnessTurn != nil {
			t.Fatalf("%v: harness turn %#v", policy, relay.snapshot.HarnessTurn)
		}
		if !watchdog.IsEmpty() {
			t.Fatalf("%v: %#v", policy, watchdog.Snapshot())
		}
		if marker != nil {
			recorded := observations(t, relay)
			if _, settled := recorded[len(recorded)-1].(core.RelayObservationHarnessTurnSettled); !settled {
				t.Fatalf("%v: last observation %#v", policy, recorded[len(recorded)-1])
			}
		}
		for _, late := range []schema.SessionUpdate{runningTool, toolCallUpdate(), newTool} {
			rtMust(relay.RecordSessionUpdate(late))
		}
		if tools := relay.OperationalState().ToolsInFlight; len(tools) != 0 {
			t.Fatalf("%v: %#v", policy, tools)
		}
	}
}

// Hard-won: a72c7b7fd: ACP completion split a reply whose native goal was still running.
func TestNativeGoalReplySpansAcpCompletionAndReopen(t *testing.T) {
	temp := t.TempDir()
	relay := rtMust(openRelay(t, temp, session, "native-acp-completion"))
	relay.verdictClient = &VerdictClient{}
	relay.SetHarnessTurnPolicy(HarnessTurnPolicyCodexAdapter)
	submitRelay(relay, "native-goal-prompt", prompt("keep working"))
	rtMust(relay.ClaimPendingCommands(true))
	rtMust(relay.RecordSessionUpdate(rtSessionInfoMeta(`{"execution":{"version":1,"status":"running","turnId":"native-goal"}}`)))
	rtMust(relay.RecordSessionUpdate(rtSessionUpdateJSON(`{"sessionUpdate":"agent_message_chunk","messageId":"native-goal-reply","content":{"type":"text","text":"before completion; "}}`)))
	finishPrompt(relay, "native-goal-prompt")
	if !relay.snapshot.Goal.Running() {
		t.Fatal("the native goal is still running")
	}
	rtEqual(t, relay.snapshot.Execution, core.RelayExecutionStateRunning)
	rtMust(relay.RecordSessionUpdate(rtSessionUpdateJSON(`{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"after completion"}}`)))
	rtNoErr(relay.flushPendingTextChunk())
	check := func(relay *DurableRelay) {
		t.Helper()
		rtEqual(t, rtJudgeEvidence(relay, core.HarnessKindCodex, core.TurnPhaseRunning).AssistantTextTail, "before completion; after completion")
		history := relay.snapshot.AuthorizationContext()
		reply := history.Messages[len(history.Messages)-1]
		rtEqual(t, reply.ID, "native-goal-reply")
		rtEqual(t, reply.Text, "before completion; after completion")
	}
	check(relay)
	relay.Shutdown()
	relay = rtMust(openRelay(t, temp, session, "native-acp-completion-reopen"))
	check(relay)
}

// Hard-won: ddbed432e: an unlabelled response appended to the elicitation's answered question.
func TestAnsweredElicitationStartsANewAuxiliaryReplyBeforeUnlabelledChunks(t *testing.T) {
	temp := t.TempDir()
	relay := rtMust(openRelay(t, temp, session, "elicitation-answer"))
	submitRelay(relay, "elicitation-prompt", prompt("continue the task"))
	rtMust(relay.ClaimPendingCommands(true))
	rtMust(relay.RecordSessionUpdate(rtSessionUpdateJSON(`{"sessionUpdate":"agent_message_chunk","messageId":"question-message","content":{"type":"text","text":"Which option?"}}`)))
	rtMust(relay.RecordObservation(core.RelayObservationElicitationRequested{Request: rtFormQuestion("option-question", "Which option?")}))
	rtMust(relay.RecordObservation(core.RelayObservationElicitationResolved{
		ElicitationID: "option-question",
		Action:        "accept",
		Reply:         rtString("implement"),
	}))
	rtMust(relay.RecordSessionUpdate(rtSessionUpdateJSON(`{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"Implementing the selected option."}}`)))
	rtNoErr(relay.flushPendingTextChunk())
	check := func(relay *DurableRelay) {
		t.Helper()
		rtEqual(t, rtJudgeEvidence(relay, core.HarnessKindCodex, core.TurnPhaseRunning).AssistantTextTail, "Implementing the selected option.")
	}
	check(relay)
	relay.Shutdown()
	relay = rtMust(openRelay(t, temp, session, "elicitation-answer-reopen"))
	check(relay)
}

// rtCloneTurnCompletion copies a published turn completion, as Rust's
// clone(), so a later in-place change cannot reach the copy.
func rtCloneTurnCompletion(completion *core.TurnCompletion) *core.TurnCompletion {
	if completion == nil {
		return nil
	}
	copied := *completion
	return &copied
}

func TestCheckpointNativeUseReturnsWorkerEvidenceAtCutAndRefusesOffCut(t *testing.T) {
	temp := t.TempDir()
	relay := rtMust(openRelay(t, temp, session, "native-use-cut"))
	rtMust(relay.RecordObservation(core.RelayObservationSessionOpened{NativeSessionID: "native-cut-1"}))
	context := strings.Repeat("escaped \"hidden\" notes\n", 4096)
	if len(context) <= 64*1024 {
		t.Fatalf("context is %d bytes", len(context))
	}
	if err := relay.InstallPromptContext(context); err != nil {
		t.Fatal(err)
	}
	barrierID := "barrier-native-use"
	cut := readyCheckpoint(relay, barrierID)
	response := relay.Handle(relayRequest("read-native-use", core.RelayRequestReadCheckpointNativeUse{
		BarrierCommandID: barrierID,
		Cut:              cut,
	}))
	ok, isOk := response.Body.(core.RelayResponseBodyOk)
	answer, isNativeUse := ok.Payload.(core.RelayResponsePayloadCheckpointNativeUse)
	if !isOk || !isNativeUse {
		t.Fatalf("unexpected response: %#v", response.Body)
	}
	evidence := answer.NativeUseEvidence
	if evidence == nil {
		t.Fatal("worker owns native-use evidence")
	}
	rtEqual(t, evidence.Version, uint32(1))
	rtEqual(t, evidence.NativeSessionID, "native-cut-1")
	rtEqual(t, evidence.Usage, core.NativeSessionUseUnused)
	if answer.PendingPromptContext == nil || *answer.PendingPromptContext != context {
		t.Fatal("the pending prompt context did not come back at the cut")
	}
	if answer.NextContextOffset != nil {
		t.Fatalf("next context offset %d", *answer.NextContextOffset)
	}

	// Wrong barrier ID is refused.
	refused := relay.Handle(relayRequest("read-native-use-refused", core.RelayRequestReadCheckpointNativeUse{
		BarrierCommandID: "other-barrier",
		Cut:              cut,
	}))
	if _, isError := refused.Body.(core.RelayResponseBodyError); !isError {
		t.Fatalf("off-cut read was not refused: %#v", refused.Body)
	}

	beyond := uint64(len(context)) + 1
	refused = relay.Handle(relayRequest("invalid-offset", core.RelayRequestReadCheckpointNativeUse{
		BarrierCommandID:     barrierID,
		Cut:                  cut,
		PendingContextOffset: &beyond,
	}))
	if failure, isError := refused.Body.(core.RelayResponseBodyError); !isError || failure.Error.Code != core.RelayErrorCodeInvalidRequest {
		t.Fatalf("an offset past the context was not refused as invalid: %#v", refused.Body)
	}

	// Native-use evidence also changes without a journal event.
	rtNoErr(relay.MarkNativeSessionUsed())
	refused = relay.Handle(relayRequest("evidence-changed", core.RelayRequestReadCheckpointNativeUse{
		BarrierCommandID: barrierID,
		Cut:              cut,
	}))
	if _, isError := refused.Body.(core.RelayResponseBodyError); !isError {
		t.Fatalf("a read after the evidence changed was not refused: %#v", refused.Body)
	}

	// A checkpoint-only worker first recovers an interrupted in-flight
	// prompt, detaching its context before it can make a fresh cut.
	recoveredRoot := t.TempDir()
	source := rtMust(openRelay(t, recoveredRoot, session, "source"))
	if err := source.InstallPromptContext("interrupted handoff"); err != nil {
		t.Fatal(err)
	}
	submitRelay(source, "interrupted-prompt", prompt("start"))
	rtEqual(t, rtMust(source.ClaimPendingCommands(true))[0].HiddenPromptContext, rtString("interrupted handoff"))
	source.Shutdown()
	recovered := rtMust(openRelayForCheckpoint(t, recoveredRoot, session, "checkpoint-only"))
	if pending := recovered.snapshot.PendingPromptContext; pending != nil {
		t.Fatalf("recovered context %#v", pending)
	}
	if !slices.Contains(slices.Collect(maps.Values(recovered.snapshot.FrozenPromptContexts)), "interrupted handoff") {
		t.Fatalf("frozen contexts %#v", recovered.snapshot.FrozenPromptContexts)
	}
	submitRelay(recovered, "recovered-barrier", core.RelayCommandBeginCheckpoint{Reason: nil})
	if err := recovered.DispatchCheckpointOnly(); err != nil {
		t.Fatal(err)
	}
	recoveredCut := recovered.OperationalState().CheckpointReady
	if recoveredCut == nil {
		t.Fatal("the checkpoint-only barrier is not ready")
	}
	response = recovered.Handle(relayRequest("read-recovered-context", core.RelayRequestReadCheckpointNativeUse{
		BarrierCommandID: "recovered-barrier",
		Cut:              *recoveredCut,
	}))
	ok, isOk = response.Body.(core.RelayResponseBodyOk)
	answer, isNativeUse = ok.Payload.(core.RelayResponsePayloadCheckpointNativeUse)
	if !isOk || !isNativeUse || answer.PendingPromptContext != nil {
		t.Fatalf("unexpected recovered response: %#v", response.Body)
	}
	recoveredCut = recovered.OperationalState().CheckpointReady
	if recoveredCut == nil {
		t.Fatal("the checkpoint-only barrier is not ready")
	}
	response = recovered.Handle(relayRequest("read-recovered-frozen-context", core.RelayRequestReadCheckpointQuotaInput{
		BarrierCommandID: "recovered-barrier",
		Cut:              *recoveredCut,
		Offset:           0,
	}))
	ok, isOk = response.Body.(core.RelayResponseBodyOk)
	page, isQuotaInput := ok.Payload.(core.RelayResponsePayloadCheckpointQuotaInput)
	if !isOk || !isQuotaInput || page.NextOffset != nil {
		t.Fatalf("missing frozen context page: %#v", response.Body)
	}
	var input core.CanonicalQuotaInput
	if err := json.Unmarshal([]byte(page.Page), &input); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(slices.Collect(maps.Values(input.FrozenPromptContexts)), "interrupted handoff") {
		t.Fatalf("frozen contexts %#v", input.FrozenPromptContexts)
	}
}

func TestRestoredSchema15SeedPreservesLoadBeforeReplaceAndUsedOrUnknownEvidence(t *testing.T) {
	writeSeed := func(root string, seed core.RestoredRelaySeed) {
		t.Helper()
		body, err := json.Marshal(seed)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(core.RestoredRelaySeedPath(root), body, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	opened := uint64(2)
	// 1. Unused evidence restored into a fresh relay (native_session_id ==
	//    None) must return LoadBeforeReplace, and opening a replacement fresh
	//    ID must record replaced_unused_native_session_id and reset evidence
	//    to the fresh ID.
	temp := t.TempDir()
	writeSeed(temp, core.RestoredRelaySeed{
		EventFrontier:       4,
		EventFrontierDigest: strings.Repeat("a", 64),
		NativeSessionUnused: true,
		NativeUseEvidence: &core.NativeSessionUseEvidence{
			Version:         1,
			NativeSessionID: "archived-unused",
			OpenedOrdinal:   &opened,
			Usage:           core.NativeSessionUseUnused,
		},
	})
	relay := rtMust(openRelay(t, temp, session, "restore-unused-evidence"))
	if id := relay.OperationalState().NativeSessionID; id != nil {
		t.Fatalf("native session id = %q, want none", *id)
	}
	rtEqual(t, relay.NativeSessionHistory(), NativeSessionHistoryLoadBeforeReplace)
	rtMust(relay.RecordObservation(core.RelayObservationSessionOpened{
		NativeSessionID:               "fresh-replacement",
		ReplacedUnusedNativeSessionID: rtString("archived-unused"),
	}))
	replaced := relay.OperationalState().ReplacedUnusedNativeSessionID
	if replaced == nil || *replaced != "archived-unused" {
		t.Fatalf("replaced unused native session = %v", replaced)
	}
	fresh := relay.snapshot.NativeUseEvidence
	rtEqual(t, fresh.NativeSessionID, "fresh-replacement")
	rtEqual(t, fresh.Usage, core.NativeSessionUseUnused)

	// 2. Unknown or Used evidence restored into a fresh relay must return
	//    MayHaveHistory and preserve Unknown / Used when the archived ID
	//    opens.
	for _, usage := range []core.NativeSessionUse{core.NativeSessionUseUnknown, core.NativeSessionUseUsed} {
		dir := t.TempDir()
		writeSeed(dir, core.RestoredRelaySeed{
			EventFrontier:       4,
			EventFrontierDigest: strings.Repeat("a", 64),
			NativeUseEvidence: &core.NativeSessionUseEvidence{
				Version:         1,
				NativeSessionID: "archived-id",
				OpenedOrdinal:   &opened,
				Usage:           usage,
			},
		})
		relay := rtMust(openRelay(t, dir, session, "restore-used-evidence"))
		rtEqual(t, relay.NativeSessionHistory(), NativeSessionHistoryMayHaveHistory)
		rtMust(relay.RecordObservation(core.RelayObservationSessionOpened{NativeSessionID: "archived-id"}))
		evidence := relay.snapshot.NativeUseEvidence
		rtEqual(t, evidence.NativeSessionID, "archived-id")
		rtEqual(t, evidence.Usage, usage)
		rtEqual(t, relay.NativeSessionHistory(), NativeSessionHistoryMayHaveHistory)
	}
}

func TestAntigravityReturnedSteerAllowsWakingMailboxAtToolBoundary(t *testing.T) {
	temp := t.TempDir()
	relay := rtMust(openRelay(t, temp, session, "test"))
	setVerdictHarness(t, relay, core.HarnessKindAntigravity)
	relay.SetSteeringDeliveryMode(core.HarnessKindAntigravity, true)
	relay.SetMailboxDeliveryMode(core.MailboxDeliveryModeToolBoundary)
	relay.setAcpReady(true)
	relay.SetSteeringSupported(rtBool(true))
	relay.SetAutomaticSteering(true)
	submitRelay(relay, "agy-first-prompt", prompt("initial"))
	rtMust(relay.ClaimPendingCommands(true))
	submitRelay(relay, "agy-second-prompt", prompt("steer"))
	steer := rtMust(relay.ClaimPendingCommands(true))[0].CommandID
	rtMust(relay.RecordCommandCompleted(steer, core.RelayCommandOutcomeSteeringReturned{QueuedCommandID: "agy-second-prompt"}))
	submitRelay(relay, "agy-remove-prompt", core.RelayCommandRemoveQueuedPrompt{QueuedCommandID: "agy-second-prompt"})
	if len(relay.snapshot.QueuedPrompts) != 0 {
		t.Fatalf("%#v", relay.snapshot.QueuedPrompts)
	}
	event := core.MailboxEvent{
		Key:         "wake",
		Source:      "api",
		Wake:        true,
		CreatedAtMs: 2,
		Body:        core.MailboxEventBodyPlainText{Text: "wake message"},
	}
	submitRelay(relay, "agy-mail-event", core.RelayCommandDeliverMailboxEvent{Event: event})
	rtEqual(t, len(rtMust(relay.ClaimPendingCommands(true))), 0)
	if rtMust(relay.ClaimPendingMailboxSteer(true)) != nil || len(relay.snapshot.QueuedPrompts) != 0 {
		t.Fatal("waking mail entered steering or the queue")
	}
	drained, ok := rtMust(relay.DrainMailbox("PostToolBatch", nil)).(core.RelayResponsePayloadMailboxDrained)
	if !ok || drained.Count != 1 {
		t.Fatalf("%#v", drained)
	}
}

func TestAntigravityAcpSteeringAndConversationIDFiltering(t *testing.T) {
	temp := t.TempDir()
	relay := rtMust(openRelay(t, temp, session, "test"))
	setVerdictHarness(t, relay, core.HarnessKindAntigravity)
	relay.SetSteeringDeliveryMode(core.HarnessKindAntigravity, true)
	relay.SetMailboxDeliveryMode(core.MailboxDeliveryModeToolBoundary)
	relay.setAcpReady(true)
	supported := true
	relay.SetSteeringSupported(&supported)
	effective := relay.EffectiveSteeringSupported()
	automatic := effective != nil && *effective
	relay.SetAutomaticSteering(automatic)
	rtMust(relay.RecordObservation(core.RelayObservationSessionOpened{NativeSessionID: "agy-conv-1"}))

	if supported := relay.OperationalState().SteeringSupported; supported == nil || !*supported {
		t.Fatalf("published steering support = %v, want true", supported)
	}
	if !automatic {
		t.Fatal("hook steering must enable automatic steering")
	}

	submitRelay(relay, "agy-initial-prompt", prompt("initial task"))
	rtEqual(t, len(rtMust(relay.ClaimPendingCommands(true))), 1)

	submitRelay(relay, "agy-steer-prompt", prompt("change direction now"))
	claimed := rtMust(relay.ClaimPendingCommands(true))
	rtEqual(t, len(claimed), 1)
	steer := claimed[0].CommandID
	rtEqual(t, claimed[0].SteeringPrompt.QueuedCommandID, "agy-steer-prompt")

	drained := func(answer core.RelayResponsePayload) core.RelayResponsePayloadMailboxDrained {
		t.Helper()
		payload, ok := answer.(core.RelayResponsePayloadMailboxDrained)
		if !ok {
			t.Fatalf("unexpected drain answer: %#v", answer)
		}
		return payload
	}
	for _, conversation := range []string{"agy-subagent-99", "agy-conv-1"} {
		if payload := drained(rtMust(relay.DrainMailbox("PostToolBatch", rtString(conversation)))); payload.LeaseID != nil || payload.Count != 0 {
			t.Fatalf("%s drained: %#v", conversation, payload)
		}
	}
	rtMust(relay.RecordCommandCompleted(steer, core.RelayCommandOutcomeSteered{QueuedCommandID: "agy-steer-prompt"}))

	// Finish turn 1 and /clear to a new native_session_id.
	finishPrompt(relay, "agy-initial-prompt")
	rtNoErr(relay.MarkNativeSessionUsed())
	submitRelay(relay, "agy-clear-context", core.RelayCommandClearContext{})
	rtEqual(t, len(rtMust(relay.ClaimPendingCommands(true))), 1)
	rtMust(relay.RecordCommandCompleted("agy-clear-context", core.RelayCommandOutcomeContextCleared{NativeSessionID: "agy-conv-2"}))

	// Queue a mailbox event in the new conversation: old conversation_id is
	// ignored, new one drains.
	submitRelay(relay, "mailbox-after-clear", core.RelayCommandDeliverMailboxEvent{Event: core.MailboxEvent{
		Key:         "api:after-clear",
		Source:      "api",
		Wake:        false,
		CreatedAtMs: 2,
		Body:        core.MailboxEventBodyPlainText{Text: "post-clear mailbox note"},
	}})
	stale := drained(rtMust(relay.DrainMailbox("PostToolBatch", rtString("agy-conv-1"))))
	if stale.LeaseID != nil || stale.Count != 0 {
		t.Fatalf("a stale conversation drained mail: %#v", stale)
	}
	current := drained(rtMust(relay.DrainMailbox("PostToolBatch", rtString("agy-conv-2"))))
	if current.LeaseID == nil || current.Text == nil || current.Count != 1 ||
		!strings.Contains(*current.Text, "post-clear mailbox note") {
		t.Fatalf("the current conversation did not drain its mail: %#v", current)
	}
}

func TestSubmitPeerMailboxAdmissionOrderingAndDeduplication(t *testing.T) {
	root := t.TempDir()
	relay := rtMust(openRelay(t, root, session, "test"))
	relay.SetMailboxDeliveryMode(core.MailboxDeliveryModeTurnBoundary)
	first := mailboxFixtureEvent("peer-first", false)
	firstID := core.MailboxCommandID(first.Key)
	_, missing, err := relay.submitPeerMailbox(firstID, first, []string{"earlier"})
	rtNoErr(err)
	if missing == nil || !missing.Retryable {
		t.Fatalf("a missing predecessor is a retryable refusal: %#v", missing)
	}
	submitRelay(relay, "predecessor", core.RelayCommandDeliverMailboxEvent{Event: mailboxFixtureEvent("earlier", false)})
	accepted, refusal, err := relay.submitPeerMailbox(firstID, first, []string{"earlier"})
	rtNoErr(err)
	peer, ok := accepted.(core.RelayResponsePayloadPeerMailboxAccepted)
	if refusal != nil || !ok {
		t.Fatalf("peer response: %#v %#v", accepted, refusal)
	}
	if peer.MailboxDelivery == nil || *peer.MailboxDelivery != core.MailboxDeliveryModeTurnBoundary {
		t.Fatalf("%#v", peer.MailboxDelivery)
	}
	retried, refusal, err := relay.submitPeerMailbox(firstID, first, nil)
	rtNoErr(err)
	if retry, ok := retried.(core.RelayResponsePayloadPeerMailboxAccepted); refusal != nil || !ok || retry.Ordinal != peer.Ordinal {
		t.Fatalf("%#v %#v", retried, refusal)
	}
	if _, count := drainMailboxForTest(t, relay, "drain-predecessor"); count != 2 {
		t.Fatalf("drained %d", count)
	}
	if _, refusal, err := relay.submitPeerMailbox(core.MailboxCommandID("peer-next"), mailboxFixtureEvent("peer-next", false), []string{"earlier"}); err != nil || refusal != nil {
		t.Fatalf("%v %#v", err, refusal)
	}
	for _, execution := range []core.RelayExecutionState{core.RelayExecutionStateClosing, core.RelayExecutionStateClosed} {
		relay.snapshot.Execution = execution
		_, refusal, err := relay.submitPeerMailbox("peer-closed", mailboxFixtureEvent("closed", false), nil)
		rtNoErr(err)
		if refusal == nil || refusal.Retryable {
			t.Fatalf("%s: %#v", execution, refusal)
		}
	}
	relay.snapshot.Execution = core.RelayExecutionStateIdle
	relay.checkpointOnly = true
	_, refusal, err = relay.submitPeerMailbox("peer-checkpoint-only", mailboxFixtureEvent("checkpoint-only", false), nil)
	rtNoErr(err)
	if refusal == nil || refusal.Retryable {
		t.Fatalf("%#v", refusal)
	}
	relay.checkpointOnly = false
	barrier := "barrier"
	relay.snapshot.CheckpointBarrier = &barrier
	_, refusal, err = relay.submitPeerMailbox("peer-held", mailboxFixtureEvent("held", false), nil)
	rtNoErr(err)
	if refusal == nil || !refusal.Retryable {
		t.Fatalf("%#v", refusal)
	}
	relay.snapshot.CheckpointBarrier = nil
	relay.snapshot.InPlaceMoveHold = &core.InPlaceMoveHold{
		OperationID:               "move",
		CapturedPendingCommandIDs: []string{},
	}
	_, refusal, err = relay.submitPeerMailbox("peer-moving", mailboxFixtureEvent("moving", false), nil)
	rtNoErr(err)
	if refusal == nil || !refusal.Retryable {
		t.Fatalf("%#v", refusal)
	}
	relay.snapshot.InPlaceMoveHold = nil
	relay.snapshot.Execution = core.RelayExecutionStateRunning
	if _, refusal, err := relay.submitPeerMailbox("peer-running", mailboxFixtureEvent("running", false), nil); err != nil || refusal != nil {
		t.Fatalf("%v %#v", err, refusal)
	}
}

func TestSubmitPeerMailboxSnapshotMigrationAndLocalRecordsReplay(t *testing.T) {
	root := t.TempDir()
	relay := rtMust(openRelay(t, root, session, "test"))
	old := relay.snapshot.Clone()
	old.FormatVersion = core.RelayStateVersion - 1
	rtNoErr(persistRelaySnapshot(root, &old))
	relay.Shutdown()
	relay = rtMust(openRelay(t, root, session, "new"))
	if relay.snapshot.ReviewOpen || len(relay.snapshot.RecordedHandbacks) != 0 || len(relay.snapshot.LocallyReportedFinishes) != 0 {
		t.Fatalf("%#v", relay.snapshot)
	}
	submitRelay(relay, "review-open", core.RelayCommandSetReviewOpen{Open: true})
	for n := range 33 {
		submitRelay(relay, fmt.Sprintf("handback-%d", n), core.RelayCommandRecordLocalHandback{Handback: core.SubagentHandback{
			CommandID:    fmt.Sprintf("turn-%d", n),
			Message:      fmt.Sprintf("report-%d", n),
			RecordedAtMs: int64(n),
		}})
		submitRelay(relay, fmt.Sprintf("finish-%d", n), core.RelayCommandRecordLocalFinish{Receipt: core.LocalFinishReceipt{
			ParentAcceptedOrdinal: nil,
			CompletedOrdinal:      uint64(n),
			CommandID:             fmt.Sprintf("turn-%d", n),
			EventKey:              fmt.Sprintf("key-%d", n),
			Identity: core.SubagentFinishIdentity{
				Kind:             core.SubagentFinishIdentityTurn,
				StartPosition:    uint64(n),
				CompletedOrdinal: uint64(n),
				State:            "completed",
			},
		}})
	}
	last := relay.snapshot.RecordedHandbacks[len(relay.snapshot.RecordedHandbacks)-1]
	last.CommandID = core.RestartContinuationID(last.CommandID)
	submitRelay(relay, "duplicate-handback", core.RelayCommandRecordLocalHandback{Handback: last})
	lastFinish := relay.snapshot.LocallyReportedFinishes[len(relay.snapshot.LocallyReportedFinishes)-1]
	submitRelay(relay, "duplicate-finish", core.RelayCommandRecordLocalFinish{Receipt: lastFinish})
	rtEqual(t, len(relay.snapshot.RecordedHandbacks), 32)
	rtEqual(t, relay.snapshot.RecordedHandbacks[0].CommandID, "turn-1")
	rtEqual(t, len(relay.snapshot.LocallyReportedFinishes), 32)
	rtEqual(t, relay.snapshot.LocallyReportedFinishes[0].CompletedOrdinal, uint64(1))
	expected := relay.snapshot.OperationalState()
	relay.Shutdown()
	reloaded := rtMust(openRelay(t, root, session, "reload"))
	if actual := reloaded.snapshot.OperationalState(); !reflect.DeepEqual(actual, expected) {
		t.Fatalf("reloaded state differs:\n%#v\n%#v", actual, expected)
	}
	rtNoErr(os.Remove(filepath.Join(root, core.RelayStateFile)))
	reloaded.Shutdown()
	replayed := rtMust(openRelay(t, root, session, "replay"))
	actual := replayed.snapshot.OperationalState()
	rtEqual(t, actual.ReviewOpen, expected.ReviewOpen)
	if !reflect.DeepEqual(actual.RecordedHandbacks, expected.RecordedHandbacks) {
		t.Fatalf("%#v", actual.RecordedHandbacks)
	}
	if !reflect.DeepEqual(actual.LocallyReportedFinishes, expected.LocallyReportedFinishes) {
		t.Fatalf("%#v", actual.LocallyReportedFinishes)
	}
	future := replayed.snapshot.Clone()
	future.FormatVersion = core.RelayStateVersion + 1
	rtNoErr(persistRelaySnapshot(root, &future))
	_, err := openRelay(t, root, session, "older")
	if err == nil || !strings.Contains(err.Error(), "newer than supported") {
		t.Fatalf("err = %v", err)
	}
}

// A sender that lost the target's acknowledgement resubmits the same command
// ID. The retry must be accepted even after the target entered a checkpoint
// barrier, an in-place-move hold, or closing: an earlier accepted delivery is
// already durable, and refusing it would let the sender withdraw and
// double-deliver on the next daemon pass.
func TestSubmitPeerMailboxLostAckRetryIsAcceptedAcrossBarriers(t *testing.T) {
	root := t.TempDir()
	relay := rtMust(openRelay(t, root, session, "test"))
	event := mailboxFixtureEvent("lost-ack", true)
	commandID := core.MailboxCommandID(event.Key)
	payload, refusal, err := relay.submitPeerMailbox(commandID, event, nil)
	rtNoErr(err)
	first, ok := payload.(core.RelayResponsePayloadPeerMailboxAccepted)
	if refusal != nil || !ok {
		t.Fatalf("first submission must be accepted: %#v %#v", payload, refusal)
	}
	retry := func() {
		t.Helper()
		payload, refusal, err := relay.submitPeerMailbox(commandID, event, nil)
		rtNoErr(err)
		retried, ok := payload.(core.RelayResponsePayloadPeerMailboxAccepted)
		if refusal != nil || !ok {
			t.Fatalf("a lost-ACK retry must be accepted, got %#v %#v", payload, refusal)
		}
		rtEqual(t, retried.Ordinal, first.Ordinal)
	}
	barrier := "barrier"
	relay.snapshot.CheckpointBarrier = &barrier
	retry()
	relay.snapshot.CheckpointBarrier = nil
	relay.snapshot.InPlaceMoveHold = &core.InPlaceMoveHold{
		OperationID:               "move",
		CapturedPendingCommandIDs: []string{},
	}
	retry()
	relay.snapshot.InPlaceMoveHold = nil
	relay.snapshot.Execution = core.RelayExecutionStateClosing
	relay.checkpointOnly = true
	retry()
}

func TestSubmitPeerMailboxConcurrentRetriesWakeIdleWorkerOnce(t *testing.T) {
	root := t.TempDir()
	relay := rtMust(openRelay(t, root, session, "test"))
	rtMust(relay.RecordObservation(core.RelayObservationSessionConfigured{ConfigOptions: []schema.SessionConfigOption{}}))
	var mu sync.Mutex
	event := mailboxFixtureEvent("concurrent-peer", true)
	id := core.MailboxCommandID(event.Key)
	start := make(chan struct{})
	type submitted struct {
		payload core.RelayResponsePayload
		refusal *core.RelayProtocolError
		err     error
	}
	results := make(chan submitted, 2)
	for range 2 {
		go func() {
			<-start
			mu.Lock()
			defer mu.Unlock()
			payload, refusal, err := relay.submitPeerMailbox(id, event, nil)
			results <- submitted{payload, refusal, err}
		}()
	}
	close(start)
	var ordinals []uint64
	for range 2 {
		result := <-results
		rtNoErr(result.err)
		accepted, ok := result.payload.(core.RelayResponsePayloadPeerMailboxAccepted)
		if result.refusal != nil || !ok {
			t.Fatalf("unexpected response %#v %#v", result.payload, result.refusal)
		}
		ordinals = append(ordinals, accepted.Ordinal)
	}
	rtEqual(t, ordinals[0], ordinals[1])
	mu.Lock()
	defer mu.Unlock()
	claimed := rtMust(relay.ClaimPendingCommands(true))
	rtEqual(t, len(claimed), 1)
	wake, ok := claimed[0].Command.(core.RelayCommandMailboxWake)
	if !ok || !reflect.DeepEqual(wake.Events, []core.MailboxEvent{event}) {
		t.Fatalf("%#v", claimed[0].Command)
	}
}

func TestSubmitPeerMailboxRejectsPendingContextClear(t *testing.T) {
	root := t.TempDir()
	relay := clearableRelay(t, root)
	submitRelay(relay, "clear-peer-test", core.RelayCommandClearContext{})
	_, refusal, err := relay.submitPeerMailbox("after-clear", mailboxFixtureEvent("after-clear", false), nil)
	rtNoErr(err)
	if refusal == nil {
		t.Fatal("a pending clear refuses peer mail")
	}
	rtEqual(t, refusal.Code, core.RelayErrorCodeInvalidState)
	rtEqual(t, refusal.Retryable, false)
}

func TestClaudeAndCodexDrainMailboxPerformsZeroDiskWrites(t *testing.T) {
	for _, hook := range []string{"PostToolBatch", "PostToolUse"} {
		temp := t.TempDir()
		relay := rtMust(openRelay(t, temp, session, "test"))
		relay.SetMailboxDeliveryMode(core.MailboxDeliveryModeToolBoundary)
		for _, populated := range []bool{false, true} {
			if populated {
				submitRelay(relay, "zero-io-deliver", core.RelayCommandDeliverMailboxEvent{Event: mailboxFixtureEvent("zero-io", false)})
			}
			path := filepath.Join(temp, core.RelayJournalDir, core.RelayActiveSegment)
			journalBytes := func() int64 {
				if info, err := os.Stat(path); err == nil {
					return info.Size()
				}
				return 0
			}
			bytes := journalBytes()
			before := relay.timing
			response := relay.Handle(relayRequest("zero-io-drain", core.RelayRequestDrainMailbox{HookEvent: hook}))
			if _, ok := response.Body.(core.RelayResponseBodyOk); !ok {
				t.Fatalf("%s: drain failed: %#v", hook, response.Body)
			}
			rtEqual(t, relay.timing.drainMailboxPersists, before.drainMailboxPersists)
			rtEqual(t, relay.timing.journalAppends, before.journalAppends)
			rtEqual(t, journalBytes(), bytes)
		}
	}
}

func TestMailboxLeaseRejectsConflictingJournalConsumers(t *testing.T) {
	temp := t.TempDir()
	relay := rtMust(openRelay(t, temp, session, "test"))
	event := mailboxFixtureEvent("conflicting-lease", false)
	submitRelay(relay, "conflicting-event", core.RelayCommandDeliverMailboxEvent{Event: event})
	_, _, leaseID := requestMailboxDrainForTest(t, relay, "conflicting-drain")
	ordinal := relay.snapshot.LatestOrdinal
	hookEvent := "PostToolBatch"
	_, err := relay.appendRelayEvent(nil, core.RelayObservationMailboxEventsDelivered{
		EventKeys:       []string{event.Key},
		Path:            core.MailboxDeliveryPathToolHook,
		PromptCommandID: nil,
		HookEvent:       &hookEvent,
		Events:          []core.MailboxEvent{event},
		LeaseID:         nil,
		Steering:        nil,
	})
	if err == nil {
		t.Fatal("a delivery of leased events must be refused")
	}
	rtEqual(t, relay.snapshot.LatestOrdinal, ordinal)
	leased := slices.Clone(relay.activeHookLease.Events)
	_, err = relay.appendRelayEvent(nil, core.RelayObservationCommandQueued{
		CommandID:     "conflicting-wake",
		Command:       core.RelayCommandMailboxWake{Events: leased},
		CreatedAtMs:   1,
		InsertAtFront: false,
	})
	if err == nil {
		t.Fatal("a wake over leased events must be refused")
	}
	rtEqual(t, relay.snapshot.LatestOrdinal, ordinal)
	acknowledgeMailboxForTest(t, relay, "conflicting-ack", *leaseID)
}

func TestMailboxLegacyV35LeaseDeliveryReplays(t *testing.T) {
	temp := t.TempDir()
	event := mailboxFixtureEvent("legacy-lease", false)
	{
		relay := rtMust(openRelay(t, temp, session, "test"))
		submitRelay(relay, "legacy-lease-event", core.RelayCommandDeliverMailboxEvent{Event: event})
		rtMust(relay.appendRelayEvent(nil, core.RelayObservationMailboxHookLeaseCreated{
			Lease: core.MailboxHookLease{
				LeaseID:     "legacy-lease-id",
				Events:      []core.MailboxEvent{event},
				HookEvent:   "PostToolBatch",
				ExpiresAtMs: math.MaxInt64,
				Steering:    nil,
			},
		}))
		hookEvent := "PostToolBatch"
		legacyLeaseID := "legacy-lease-id"
		rtMust(relay.appendRelayEvent(nil, core.RelayObservationMailboxEventsDelivered{
			EventKeys:       []string{event.Key},
			Path:            core.MailboxDeliveryPathToolHook,
			PromptCommandID: nil,
			HookEvent:       &hookEvent,
			Events:          []core.MailboxEvent{event},
			LeaseID:         &legacyLeaseID,
			Steering:        nil,
		}))
		relay.Shutdown()
	}
	rtNoErr(os.Remove(filepath.Join(temp, core.RelayStateFile)))
	replayed := rtMust(openRelay(t, temp, session, "test"))
	rtEqual(t, len(replayed.snapshot.PendingMailboxEvents), 0)
	if _, ok := replayed.snapshot.DeliveredMailboxEventKeys[event.Key]; !ok {
		t.Fatal("the legacy delivery is not replayed")
	}
}

func TestMailboxLiveLeaseTimeoutPromotesIdleWake(t *testing.T) {
	temp := t.TempDir()
	relay := rtMust(openRelay(t, temp, session, "test"))
	rtMust(relay.RecordObservation(core.RelayObservationSessionConfigured{ConfigOptions: []schema.SessionConfigOption{}}))
	submitRelay(relay, "lease-active", prompt("running"))
	rtEqual(t, len(rtMust(relay.ClaimPendingCommands(true))), 1)
	submitRelay(relay, "lease-wake-event", core.RelayCommandDeliverMailboxEvent{Event: mailboxFixtureEvent("lease-wake", true)})
	_, count, _ := requestMailboxDrainForTest(t, relay, "lease-wake-drain")
	rtEqual(t, count, 1)
	finishPrompt(relay, "lease-active")
	if !rtMust(relay.ExpireMailboxHookLeaseAndPromote(math.MaxInt64)) {
		t.Fatal("the live lease must expire")
	}
	woke := false
	for _, dispatch := range relay.snapshot.Dispatches {
		if _, wake := dispatch.Command.(core.RelayCommandMailboxWake); wake {
			woke = true
		}
	}
	if !woke {
		t.Fatal("the expired lease must promote the idle wake")
	}
}

func TestCheckpointHoldMailboxReadKeepsLiveLeaseOnceInFifoOrder(t *testing.T) {
	temp := t.TempDir()
	relay := rtMust(openRelay(t, temp, session, "test"))
	first := mailboxFixtureEvent("checkpoint-leased", false)
	second := mailboxFixtureEvent("checkpoint-pending", false)
	submitRelay(relay, "checkpoint-first", core.RelayCommandDeliverMailboxEvent{Event: first})
	if _, _, leaseID := requestMailboxDrainForTest(t, relay, "checkpoint-drain"); leaseID == nil {
		t.Fatal("the drain leases the event")
	}
	submitRelay(relay, "checkpoint-second", core.RelayCommandDeliverMailboxEvent{Event: second})
	cut := readyCheckpoint(relay, "mailbox-cut")
	response := relay.Handle(relayRequest("mailbox-read", core.RelayRequestReadCheckpointMailbox{
		BarrierCommandID: "mailbox-cut",
		Cut:              cut,
	}))
	ok, isOk := response.Body.(core.RelayResponseBodyOk)
	read, isRead := ok.Payload.(core.RelayResponsePayloadCheckpointMailbox)
	if !isOk || !isRead {
		t.Fatalf("checkpoint mailbox read failed: %#v", response.Body)
	}
	rtEqual(t, read.Mailbox.PendingEvents, []core.MailboxEvent{first, second})
}

func TestMailboxDrainStaysEmptyWhileCheckpointCutIsReadyOrClosing(t *testing.T) {
	temp := t.TempDir()
	relay := rtMust(openRelay(t, temp, session, "test"))
	event := mailboxFixtureEvent("checkpoint-cut-drain", false)
	submitRelay(relay, "checkpoint-cut-mail", core.RelayCommandDeliverMailboxEvent{Event: event})
	cut := readyCheckpoint(relay, "drain-cut")

	_, count, leaseID := requestMailboxDrainForTest(t, relay, "drain-during-cut")
	rtEqual(t, count, 0)
	if leaseID != nil {
		t.Fatalf("a drain at the cut leased %q", *leaseID)
	}
	if relay.activeHookLease != nil {
		t.Fatal("a drain at the cut must not take a lease")
	}

	mailboxRead := relay.Handle(relayRequest("mailbox-read-after-drain", core.RelayRequestReadCheckpointMailbox{
		BarrierCommandID: "drain-cut",
		Cut:              cut,
	}))
	ok, isOk := mailboxRead.Body.(core.RelayResponseBodyOk)
	read, isRead := ok.Payload.(core.RelayResponsePayloadCheckpointMailbox)
	if !isOk || !isRead {
		t.Fatalf("checkpoint mailbox read failed: %#v", mailboxRead.Body)
	}
	rtEqual(t, read.Mailbox.PendingEvents, []core.MailboxEvent{event})

	submitRelay(relay, "close-at-cut", core.RelayCommandClose{BarrierCommandID: "drain-cut", Expected: cut})
	_, closingCount, closingLease := requestMailboxDrainForTest(t, relay, "drain-during-close")
	rtEqual(t, closingCount, 0)
	if closingLease != nil {
		t.Fatalf("a drain during close leased %q", *closingLease)
	}
	if relay.activeHookLease != nil {
		t.Fatal("a drain during close must not take a lease")
	}

	// Releasing a barrier restores normal hook draining without losing events.
	tempRelease := t.TempDir()
	releaseRelay := rtMust(openRelay(t, tempRelease, session, "test"))
	submitRelay(releaseRelay, "release-cut-mail", core.RelayCommandDeliverMailboxEvent{Event: event})
	readyCheckpoint(releaseRelay, "release-cut")
	_, beforeRelease, _ := requestMailboxDrainForTest(t, releaseRelay, "drain-before-release")
	rtEqual(t, beforeRelease, 0)
	submitRelay(releaseRelay, "release-cut-cmd", core.RelayCommandReleaseCheckpoint{BarrierCommandID: "release-cut"})
	_, afterCount, afterLease := requestMailboxDrainForTest(t, releaseRelay, "drain-after-release")
	rtEqual(t, afterCount, 1)
	if afterLease == nil {
		t.Fatal("a drain after the release must lease the event")
	}

	// Once a ready cut has been invalidated (for example by an Antigravity
	// PreInvocation opening an autonomous turn, or by spoiling the cut), a
	// remaining checkpoint_ready_through must not suppress mailbox delivery.
	tempAgy := t.TempDir()
	agyRelay := rtMust(openRelay(t, tempAgy, session, "test"))
	agyRelay.SetHarnessTurnPolicy(HarnessTurnPolicyAntigravity)
	rtMust(agyRelay.RecordObservation(core.RelayObservationSessionOpened{
		NativeSessionID:               "agy-cut-conv",
		Resumed:                       false,
		NativeContinuityLost:          false,
		ReplacedUnusedNativeSessionID: nil,
	}))
	submitRelay(agyRelay, "agy-cut-mail", core.RelayCommandDeliverMailboxEvent{Event: event})
	readyCheckpoint(agyRelay, "agy-cut-barrier")
	if agyRelay.snapshot.CheckpointReadyThrough == nil {
		t.Fatal("the checkpoint is ready")
	}
	conversation := "agy-cut-conv"
	agyDrain := rtMust(agyRelay.DrainMailbox("PostToolBatch", &conversation))
	if drained, ok := agyDrain.(core.RelayResponsePayloadMailboxDrained); !ok || drained.LeaseID == nil || drained.Count != 1 {
		t.Fatalf("Antigravity PreInvocation that opens a turn must drain pending mail once the cut moves: %#v", agyDrain)
	}
	if agyRelay.snapshot.CheckpointReadyThrough == nil {
		t.Fatal("the drain must leave the ready cursor alone")
	}
}

func TestAckMailboxReleasesActiveLeaseOnlyAfterJournalCommit(t *testing.T) {
	temp := t.TempDir()
	relay := rtMust(openRelay(t, temp, session, "test"))
	first := mailboxFixtureEvent("ack-commit-first", false)
	submitRelay(relay, "ack-commit-mail-1", core.RelayCommandDeliverMailboxEvent{Event: first})
	_, count, leaseID := requestMailboxDrainForTest(t, relay, "ack-commit-drain-1")
	rtEqual(t, count, 1)
	if leaseID == nil {
		t.Fatal("lease created")
	}

	// Pre-commit journal write failure preserves the lease so retry works.
	relay.injectCommitWriteFault()
	preCommitFail := relay.Handle(relayRequest("ack-pre-commit-fail", core.RelayRequestAckMailbox{LeaseID: *leaseID}))
	if _, isError := preCommitFail.Body.(core.RelayResponseBodyError); !isError {
		t.Fatalf("a failed journal write must be an error: %#v", preCommitFail.Body)
	}
	if relay.activeHookLease == nil {
		t.Fatal("a pre-commit failure must preserve the lease")
	}
	rtEqual(t, relay.snapshot.PendingMailboxEvents, []core.MailboxEvent{first})

	// A retry commits delivery and releases the lease.
	committed := relay.Handle(relayRequest("ack-retry", core.RelayRequestAckMailbox{LeaseID: *leaseID}))
	if _, isOk := committed.Body.(core.RelayResponseBodyOk); !isOk {
		t.Fatalf("the retry must commit: %#v", committed.Body)
	}
	rtEqual(t, len(relay.snapshot.PendingMailboxEvents), 0)
	if relay.activeHookLease != nil {
		t.Fatal("a committed acknowledgement must clear the lease")
	}

	second := mailboxFixtureEvent("ack-commit-second", false)
	submitRelay(relay, "ack-commit-mail-2", core.RelayCommandDeliverMailboxEvent{Event: second})
	_, nextCount, nextLease := requestMailboxDrainForTest(t, relay, "ack-commit-drain-2")
	rtEqual(t, nextCount, 1)
	if nextLease == nil {
		t.Fatal("subsequent mail must lease immediately")
	}
}

func readySuspendRelay(t testing.TB, path string) *DurableRelay {
	relay := rtMust(openRelay(t, path, session, "test"))
	relay.SetTurnVerdictHarness(core.HarnessKindClaude)
	rtMust(relay.RecordObservation(core.RelayObservationSessionConfigured{ConfigOptions: []schema.SessionConfigOption{}}))
	if ready := relay.OperationalState().ACPReady; ready == nil || !*ready {
		panic("the relay is not ready")
	}
	return relay
}

// Hard-won: #1765: a monitor exit must not leave a gap before its wake is durable.
func TestReserveSuspendMonitorExitHasNoUnprotectedGap(t *testing.T) {
	temp := t.TempDir()
	relay := readySuspendRelay(t, temp)
	defer relay.Shutdown()
	rtMust(relay.registerMonitor("monitor", "watching"))
	if reason, ok := relay.suspendBusyReason(nil).(core.SuspendBusyReasonLiveMonitor); !ok || reason.Count != 1 {
		t.Fatalf("suspend busy reason %#v", relay.suspendBusyReason(nil))
	}
	upgrade := relay.Handle(relayRequest("idle", core.RelayRequestReserveIdle{CommandID: "upgrade"}))
	if body, ok := upgrade.Body.(core.RelayResponseBodyOk); !ok {
		t.Fatalf("%#v", upgrade.Body)
	} else if reservation, ok := body.Payload.(core.RelayResponsePayloadIdleReservation); !ok || reservation.Ordinal != nil {
		t.Fatalf("%#v", body.Payload)
	}
	barrier := "barrier"
	relay.snapshot.CheckpointBarrier = &barrier
	if rtMust(relay.registerMonitor("other", "other")) {
		t.Fatal("a monitor registered behind a barrier")
	}
	rtEqual(t, rtMust(relay.finishMonitorWithWake("monitor", "done")), MonitorFinishOutcomeRetry)
	if _, registered := relay.activeMonitors["monitor"]; !registered {
		t.Fatal("the monitor was dropped before its wake")
	}
	relay.snapshot.CheckpointBarrier = nil
	// Hold mailbox dispatch so the durable wake remains pending for inspection.
	relay.activeHookLease = &core.MailboxHookLease{
		LeaseID:     "existing-lease",
		Events:      []core.MailboxEvent{},
		HookEvent:   "test",
		ExpiresAtMs: math.MaxInt64,
	}
	rtEqual(t, rtMust(relay.finishMonitorWithWake("monitor", "done")), MonitorFinishOutcomeDelivered)
	if relay.cancelMonitor("monitor") {
		t.Fatal("a delivered monitor is still registered")
	}
	relay.activeHookLease = nil
	if reason, ok := relay.suspendBusyReason(nil).(core.SuspendBusyReasonUndeliveredMailbox); !ok || reason.Count != 1 {
		t.Fatalf("suspend busy reason %#v, state: %+v", relay.suspendBusyReason(nil), relay.OperationalState())
	}
}

func TestReserveSuspendCancelledMonitorSuppressesRetriedWake(t *testing.T) {
	temp := t.TempDir()
	relay := readySuspendRelay(t, temp)
	defer relay.Shutdown()
	if !rtMust(relay.registerMonitor("monitor", "watching")) {
		t.Fatal("the monitor was not registered")
	}
	barrier := "barrier"
	relay.snapshot.CheckpointBarrier = &barrier
	rtEqual(t, rtMust(relay.finishMonitorWithWake("monitor", "done")), MonitorFinishOutcomeRetry)
	// Cancelling under the relay lock keeps the monitor registered until exit
	// while preventing retried stdout or completion wakes once the barrier
	// clears.
	if !relay.cancelMonitor("monitor") {
		t.Fatal("the monitor was not running")
	}
	if _, registered := relay.activeMonitors["monitor"]; !registered {
		t.Fatal("the cancelled monitor left before its exit")
	}
	relay.snapshot.CheckpointBarrier = nil
	rtEqual(t, rtMust(relay.deliverMonitorOutputWake("monitor", "monitor-out", "line")), MonitorFinishOutcomeCancelled)
	rtEqual(t, rtMust(relay.finishMonitorWithWake("monitor", "done")), MonitorFinishOutcomeCancelled)
	if _, registered := relay.activeMonitors["monitor"]; registered {
		t.Fatal("the cancelled monitor stayed registered")
	}
	if reason := relay.suspendBusyReason(nil); reason != nil {
		t.Fatalf("suspend busy reason %#v", reason)
	}
}

// Hard-won: #1765: checkpoint-only workers must accept idle suspension while refusing queued work.
func TestReserveSuspendCheckpointOnlyAcceptsIdleAndRefusesQueuedWork(t *testing.T) {
	for _, kimi := range []bool{false, true} {
		for _, queued := range []bool{false, true} {
			temp := t.TempDir()
			relay := readySuspendRelay(t, temp)
			if kimi {
				relay.SetHarnessTurnPolicy(HarnessTurnPolicyKimiNative)
				relay.SetBackgroundWorkPolicy(BackgroundWorkPolicyKimiTasks)
				relay.SetTurnVerdictHarness(core.HarnessKindKimi)
				if known := relay.OperationalState().BackgroundWorkKnown; known == nil || *known {
					t.Fatalf("background work known = %v", known)
				}
			}
			relay.checkpointOnly = true
			relay.setAcpReady(false)
			if queued {
				relay.snapshot.QueuedPrompts = append(relay.snapshot.QueuedPrompts, core.QueuedRelayPrompt{CommandID: "queued", CreatedAtMs: 1})
			}
			response := relay.Handle(relayRequest("reserve", core.RelayRequestReserveSuspendIdle{CommandID: "suspend-command"}))
			accepted := false
			refusedQueued := false
			if body, ok := response.Body.(core.RelayResponseBodyOk); ok {
				if reservation, ok := body.Payload.(core.RelayResponsePayloadSuspendReservation); ok {
					_, queuedRefusal := reservation.Refused.(core.SuspendBusyReasonQueuedPrompts)
					accepted = reservation.Ordinal != nil && reservation.Refused == nil
					refusedQueued = reservation.Ordinal == nil && queuedRefusal
				}
			}
			if !((accepted && !queued) || (refusedQueued && queued)) {
				t.Fatalf("kimi=%v queued=%v: %#v", kimi, queued, response)
			}
			relay.Shutdown()
		}
	}
}

// Hard-won: #1765: an idle suspend reservation must be idempotent and hold the barrier.
// Hard-won: 03233bc96: suspend preserves quiet mailbox events while allowing an idle worker to stop.
func TestReserveSuspendIdleIsIdempotent(t *testing.T) {
	temp := t.TempDir()
	relay := readySuspendRelay(t, temp)
	defer relay.Shutdown()
	event := core.MailboxEvent{
		Key:         "project-memory:session:before:after:nonce",
		Source:      "project-memory",
		Wake:        false,
		CreatedAtMs: 1,
		Body:        core.MailboxEventBodyPlainText{Text: "Project memory changed. Reread MEMORY.md and the affected notes."},
	}
	submitRelay(relay, "project-memory-notice", core.RelayCommandDeliverMailboxEvent{Event: event})
	if !relay.OperationalState().ClearContext {
		t.Fatal("the harness does not clear context")
	}
	request := core.RelayRequestReserveSuspendIdle{CommandID: "suspend-command"}
	reservationOf := func(response core.RelayResponseEnvelope) core.RelayResponsePayloadSuspendReservation {
		t.Helper()
		body, ok := response.Body.(core.RelayResponseBodyOk)
		if !ok {
			t.Fatalf("%#v", response)
		}
		reservation, ok := body.Payload.(core.RelayResponsePayloadSuspendReservation)
		if !ok || reservation.Ordinal == nil || reservation.Refused != nil {
			t.Fatalf("%#v", response)
		}
		return reservation
	}
	first := *reservationOf(relay.Handle(relayRequest("first", request))).Ordinal
	if rtMust(relay.registerMonitor("late-monitor", "late")) {
		t.Fatal("a monitor registered behind the reservation")
	}
	if relay.DeliverAgentWake("test", "late-wake", "late") == nil {
		t.Fatal("a wake was accepted behind the reservation")
	}
	rtEqual(t, *reservationOf(relay.Handle(relayRequest("second", request))).Ordinal, first)
	rtMust(relay.ClaimPendingCommands(true))
	rtMust(relay.RecordCheckpointReady("suspend-command"))
	rtEqual(t, *reservationOf(relay.Handle(relayRequest("third", request))).Ordinal, first)
	cut := relay.OperationalState().CheckpointReady
	mailbox, refusal, err := relay.checkpointMailbox("suspend-command", cut)
	rtNoErr(err)
	if refusal != "" {
		t.Fatalf("checkpoint mailbox refused: %s", refusal)
	}
	rtEqual(t, mailbox.PendingEvents, []core.MailboxEvent{event})
	rtEqual(t, relay.snapshot.CheckpointBarrier, rtString("suspend-command"))
	_, _, err = relay.CancelCheckpointBarrierOnDisconnect("suspend-command")
	rtNoErr(err)
	if relay.snapshot.CheckpointBarrier != nil {
		t.Fatal("the barrier survived its controller")
	}
}

func TestReserveSuspendRecheckRejectsSpoiledOrCancelledCut(t *testing.T) {
	for _, row := range []int{0, 1, 2} {
		temp := t.TempDir()
		relay := readySuspendRelay(t, temp)
		request := core.RelayRequestReserveSuspendIdle{CommandID: "reservation"}
		relay.Handle(relayRequest("first", request))
		rtMust(relay.ClaimPendingCommands(true))
		rtMust(relay.RecordCheckpointReady("reservation"))
		switch row {
		case 0:
			rtNoErr(relay.EndCheckpointHold())
		case 1:
			rtNoErr(relay.spoilCheckpointCut())
		default:
			_, _, err := relay.CancelCheckpointBarrierOnDisconnect("reservation")
			rtNoErr(err)
		}
		response := relay.Handle(relayRequest("again", request))
		body, ok := response.Body.(core.RelayResponseBodyOk)
		if !ok {
			t.Fatalf("%#v", response)
		}
		reservation, ok := body.Payload.(core.RelayResponsePayloadSuspendReservation)
		if !ok || reservation.Ordinal != nil || reservation.Refused == nil {
			t.Fatalf("%#v", response)
		}
		switch row {
		case 0:
			if reason, ok := reservation.Refused.(core.SuspendBusyReasonRunningOrStartingTurn); !ok ||
				reason.Detail == nil || *reason.Detail != "relay state changed while suspend was checking the session" {
				t.Fatalf("%#v", reservation.Refused)
			}
		case 1:
			if _, ok := reservation.Refused.(core.SuspendBusyReasonBackgroundTask); !ok {
				t.Fatalf("%#v", reservation.Refused)
			}
		default:
			if reason, ok := reservation.Refused.(core.SuspendBusyReasonActiveCheckpointBarrier); !ok ||
				reason.Detail == nil || *reason.Detail != "this suspend reservation was already cancelled or released; a new mj suspend starts a fresh request" {
				t.Fatalf("%#v", reservation.Refused)
			}
		}
		relay.Shutdown()
	}
}

func TestReserveSuspendRecheckRefusesBufferedTurnBeforeBarrierReady(t *testing.T) {
	temp := t.TempDir()
	relay := readySuspendRelay(t, temp)
	defer relay.Shutdown()
	request := core.RelayRequestReserveSuspendIdle{CommandID: "suspend-command"}
	first := relay.Handle(relayRequest("first", request))
	if body, ok := first.Body.(core.RelayResponseBodyOk); !ok {
		t.Fatalf("%#v", first)
	} else if reservation, ok := body.Payload.(core.RelayResponsePayloadSuspendReservation); !ok || reservation.Ordinal == nil {
		t.Fatalf("%#v", first)
	}
	rtMust(relay.RecordObservation(core.RelayObservationHarnessTurnStarted{StartedAtMs: 1}))
	second := relay.Handle(relayRequest("second", request))
	body, ok := second.Body.(core.RelayResponseBodyOk)
	if !ok {
		t.Fatalf("%#v", second)
	}
	reservation, ok := body.Payload.(core.RelayResponsePayloadSuspendReservation)
	if !ok || reservation.Ordinal != nil {
		t.Fatalf("%#v", second)
	}
	if reason, ok := reservation.Refused.(core.SuspendBusyReasonRunningOrStartingTurn); !ok || reason.Detail == nil {
		t.Fatalf("%#v", reservation.Refused)
	}
}

// Hard-won: #1846: idle sessions refused suspend while the last turn's assessment stayed Pending or Failed.
func TestReserveSuspendAcceptsAnIdleSessionWithAnUnclassifiedAssessment(t *testing.T) {
	for _, failed := range []bool{false, true} {
		temp := t.TempDir()
		relay := readySuspendRelay(t, temp)
		submitRelay(relay, "user-turn", prompt("Do the work."))
		rtMust(relay.ClaimPendingCommands(true))
		finishPrompt(relay, "user-turn")
		rtNoErr(relay.preparePendingAssessment())
		if failed {
			pending, ok := relay.PendingRepliedVerdict()
			if !ok {
				t.Fatal("no verdict is pending")
			}
			rtNoErr(relay.failTurnAssessment(pending.Generation, "classifier_error"))
		}
		expected := core.StatusPending
		if failed {
			expected = core.StatusFailed
		}
		if relay.snapshot.Assessment.Status != expected {
			t.Fatalf("failed=%v: status %v", failed, relay.snapshot.Assessment.Status)
		}
		if !relay.OperationalState().RetryAssessmentPending {
			t.Fatalf("failed=%v: no assessment retry is pending", failed)
		}

		response := relay.Handle(relayRequest("reserve", core.RelayRequestReserveSuspendIdle{CommandID: "suspend-command"}))
		body, ok := response.Body.(core.RelayResponseBodyOk)
		if !ok {
			t.Fatalf("failed=%v: %#v", failed, response)
		}
		reservation, ok := body.Payload.(core.RelayResponsePayloadSuspendReservation)
		if !ok || reservation.Ordinal == nil || reservation.Refused != nil {
			t.Fatalf("failed=%v: %#v", failed, response)
		}
		// The assessment stays in the durable snapshot for the resumed worker.
		if relay.snapshot.Assessment.Status != expected {
			t.Fatalf("failed=%v: status %v", failed, relay.snapshot.Assessment.Status)
		}
		relay.Shutdown()
		reopened := rtMust(openRelay(t, temp, session, "test"))
		if reopened.snapshot.Assessment.Status != expected {
			t.Fatalf("failed=%v: reopened status %v", failed, reopened.snapshot.Assessment.Status)
		}
		reopened.Shutdown()
	}
}

// Hard-won: #1765: suspend must refuse work instead of interrupting it.
func TestReserveSuspendRefusesEachBusyStateWithoutMutation(t *testing.T) {
	for row := 0; row < 11; row++ {
		temp := t.TempDir()
		relay := readySuspendRelay(t, temp)
		switch row {
		case 0:
			relay.snapshot.Execution = core.RelayExecutionStateRunning
		case 1:
			rtNoErr(relay.AgentTerminalStarted(core.ActiveAgentTerminal{TerminalID: "terminal", Command: "sleep", StartedAtMs: 1}))
		case 2:
			relay.SetBackgroundWorkPolicy(BackgroundWorkPolicyKimiTasks)
		case 3:
			relay.snapshot.QueuedPrompts = append(relay.snapshot.QueuedPrompts, core.QueuedRelayPrompt{CommandID: "prompt-command", CreatedAtMs: 1})
		case 4:
			// Hold dispatch so the wake remains pending alongside quiet events.
			relay.activeHookLease = &core.MailboxHookLease{LeaseID: "hold", ExpiresAtMs: math.MaxInt64}
			submitRelay(relay, "quiet-command", core.RelayCommandDeliverMailboxEvent{Event: mailboxFixtureEvent("quiet-key", false)})
			submitRelay(relay, "mailbox-event-command", core.RelayCommandDeliverMailboxEvent{Event: mailboxFixtureEvent("pending-key", true)})
			relay.activeHookLease = nil
		case 5:
			relay.reviewerAdmissions[1] = "review"
		case 6:
			relay.setAcpReady(false)
		case 7:
			relay.snapshot.ReviewOpen = true
		case 8:
			submitRelay(relay, "leased-command", core.RelayCommandDeliverMailboxEvent{Event: mailboxFixtureEvent("leased-key", false)})
			if _, count, lease := requestMailboxDrainForTest(t, relay, "lease-quiet"); count != 1 || lease == nil {
				t.Fatal("quiet event was not leased for hook delivery")
			}
		case 9:
			now := core.EpochMillis()
			relay.taskSettledAtMs = &now
		case 10:
			relay.SetTurnVerdictHarness(core.HarnessKindCodex)
		}
		before := relay.OperationalState().LatestOrdinal
		response := relay.Handle(relayRequest("reserve", core.RelayRequestReserveSuspendIdle{CommandID: "suspend-command"}))
		body, ok := response.Body.(core.RelayResponseBodyOk)
		if !ok {
			t.Fatalf("case %d: %#v", row, response)
		}
		reservation, ok := body.Payload.(core.RelayResponsePayloadSuspendReservation)
		if !ok || reservation.Ordinal != nil || reservation.Refused == nil {
			t.Fatalf("case %d: %#v", row, response)
		}
		matches := false
		switch row {
		case 0:
			var turn core.SuspendBusyReasonRunningOrStartingTurn
			turn, matches = reservation.Refused.(core.SuspendBusyReasonRunningOrStartingTurn)
			matches = matches && turn.Detail != nil && *turn.Detail == "execution is not idle"
		case 6, 9:
			var turn core.SuspendBusyReasonRunningOrStartingTurn
			turn, matches = reservation.Refused.(core.SuspendBusyReasonRunningOrStartingTurn)
			matches = matches && turn.Detail != nil
		case 1:
			_, matches = reservation.Refused.(core.SuspendBusyReasonBackgroundTask)
		case 2, 10:
			var unknown core.SuspendBusyReasonUnknownBackgroundWork
			unknown, matches = reservation.Refused.(core.SuspendBusyReasonUnknownBackgroundWork)
			matches = matches && unknown.Detail != nil
		case 3:
			_, matches = reservation.Refused.(core.SuspendBusyReasonQueuedPrompts)
		case 5, 7:
			_, matches = reservation.Refused.(core.SuspendBusyReasonReviewInProgress)
		case 4, 8:
			var mailbox core.SuspendBusyReasonUndeliveredMailbox
			mailbox, matches = reservation.Refused.(core.SuspendBusyReasonUndeliveredMailbox)
			matches = matches && mailbox.Count == 1
		}
		if !matches {
			t.Fatalf("case %d: %#v, state: %+v", row, reservation.Refused, relay.OperationalState())
		}
		rtEqual(t, relay.OperationalState().LatestOrdinal, before)
		relay.Shutdown()
	}
}

// Hard-won: #1930: an applied steer kept refusing suspend after its turn ended.
func TestReserveSuspendAcceptsAnIdleSessionAfterAnAppliedSteer(t *testing.T) {
	temp := t.TempDir()
	relay := runningClaudeTurn(t, temp, true)
	defer relay.Shutdown()
	rtMust(relay.RecordObservation(core.RelayObservationSessionConfigured{ConfigOptions: []schema.SessionConfigOption{}}))
	relay.SetAutomaticSteering(true)
	queuePrompt(t, relay, "prompt-second", "Please change direction.")
	if claimed := rtMust(relay.ClaimPendingCommands(true)); len(claimed) != 0 {
		t.Fatalf("%#v", claimed)
	}
	_, _, leaseID := drainPostToolBatch(t, relay)
	if leaseID == nil {
		t.Fatal("a boundary steer creates a hook lease")
	}
	acknowledgeMailboxForTest(t, relay, "boundary-ack", *leaseID)
	finishPrompt(relay, "prompt-first")
	rtEqual(t, relay.OperationalState().Steering.Status, core.SteeringStatusApplied)

	response := relay.Handle(relayRequest("reserve", core.RelayRequestReserveSuspendIdle{CommandID: "suspend-command"}))
	body, ok := response.Body.(core.RelayResponseBodyOk)
	if !ok {
		t.Fatalf("%#v", response)
	}
	reservation, ok := body.Payload.(core.RelayResponsePayloadSuspendReservation)
	if !ok || reservation.Ordinal == nil || reservation.Refused != nil {
		t.Fatalf("%#v, state: %+v", reservation, relay.OperationalState())
	}
}

func TestTerminalRegistrationRollsBackInventoryOnCommitFailure(t *testing.T) {
	temp := t.TempDir()
	relay := relayTestsClaudeRelay(t, temp)
	terminal := core.ActiveAgentTerminal{TerminalID: "terminal", Command: "original", StartedAtMs: 1}
	relay.injectCommitWriteFault()
	if relay.AgentTerminalStarted(terminal) == nil {
		t.Fatal("the failed commit was accepted")
	}
	if got := relay.OperationalState().ActiveAgentTerminals; len(got) != 0 {
		t.Fatalf("active terminals %+v", got)
	}
}

func TestDeliveredMailboxFinishedKeysPeerRetryAndRetirement(t *testing.T) {
	root := t.TempDir()
	relay := rtMust(DurableRelayOpen(root, session, "test"))
	key := core.SubagentReportKey("parent", "child", nil)
	peer := func(id, key string) {
		t.Helper()
		response := relay.Handle(relayRequest("request-"+id, core.RelayRequestSubmitPeerMailbox{CommandID: id, Event: mailboxFixtureEvent(key, false)}))
		ok, valid := response.Body.(core.RelayResponseBodyOk)
		if !valid {
			t.Fatalf("peer submission: %#v", response.Body)
		}
		if _, valid := ok.Payload.(core.RelayResponsePayloadPeerMailboxAccepted); !valid {
			t.Fatalf("peer response: %#v", ok.Payload)
		}
	}
	retire := func(keys ...string) {
		t.Helper()
		var pins []core.FinishedKeyPin
		for _, k := range keys {
			pins = append(pins, core.FinishedKeyPin{EventKey: k, PinID: relay.snapshot.FinishedKeyPins[k]})
		}
		response := relay.Handle(relayRequest("retire", core.RelayRequestRetireFinishedKeys{Pins: pins}))
		ok, valid := response.Body.(core.RelayResponseBodyOk)
		if !valid {
			t.Fatalf("retire: %#v", response.Body)
		}
		if _, valid := ok.Payload.(core.RelayResponsePayloadFinishedKeysRetired); !valid {
			t.Fatalf("retire response: %#v", ok.Payload)
		}
	}
	// Release one finish immediately while keeping a second finish and its
	// correction pinned. The released key must still enjoy the rolling window.
	pinned := core.SubagentReportKey("parent", "other-child", nil)
	correction := core.SubagentUnansweredCorrectionKey("parent", "other-child", nil)
	for _, k := range []string{key, pinned, correction} {
		peer(core.MailboxCommandID(k), k)
		if _, count := drainMailboxForTest(t, relay, "initial-"+k); count != 1 {
			t.Fatalf("initial delivery %s: %d", k, count)
		}
		if !slices.ContainsFunc(relay.snapshot.PinnedFinishedKeys(), func(pin core.FinishedKeyPin) bool { return pin.EventKey == k }) {
			t.Fatalf("%s not pinned", k)
		}
	}
	cut := readyCheckpoint(relay, "finish-barrier")
	retire(key)
	rtEqual(t, relay.LatestOrdinal(), cut.Ordinal)
	state := relay.OperationalState()
	if state.CheckpointReady == nil || *state.CheckpointReady != cut {
		t.Fatalf("ready cursor changed: %#v", state.CheckpointReady)
	}
	if !slices.ContainsFunc(relay.snapshot.PinnedFinishedKeys(), func(pin core.FinishedKeyPin) bool { return pin.EventKey == key }) {
		t.Fatal("retirement released a key during the checkpoint cut")
	}
	response := relay.Handle(relayRequest("read-finish-at-cut", core.RelayRequestReadCheckpointMailbox{
		BarrierCommandID: "finish-barrier", Cut: cut,
	}))
	ok, valid := response.Body.(core.RelayResponseBodyOk)
	if !valid {
		t.Fatalf("checkpoint mailbox read: %#v", response.Body)
	}
	if _, valid := ok.Payload.(core.RelayResponsePayloadCheckpointMailbox); !valid {
		t.Fatalf("checkpoint mailbox response: %#v", ok.Payload)
	}
	submitRelay(relay, "release-finish-barrier", core.RelayCommandReleaseCheckpoint{BarrierCommandID: "finish-barrier"})
	before := relay.LatestOrdinal()
	retire(key, key)
	if relay.LatestOrdinal() <= before {
		t.Fatal("release was not journaled")
	}
	if slices.ContainsFunc(relay.snapshot.PinnedFinishedKeys(), func(pin core.FinishedKeyPin) bool { return pin.EventKey == key }) {
		t.Fatal("released key still pinned")
	}
	if _, ok := relay.snapshot.DeliveredMailboxEventKeys[key]; !ok {
		t.Fatal("released key evicted prematurely")
	}
	before = relay.LatestOrdinal()
	retire(key)
	rtEqual(t, relay.LatestOrdinal(), before)
	peer("released-retry", key)
	peer(core.MailboxCommandID(key), key)
	if _, count := drainMailboxForTest(t, relay, "released-retry"); count != 0 {
		t.Fatalf("released duplicate: %d", count)
	}
	checkReopen := func(replay bool) {
		t.Helper()
		delivered := maps.Clone(relay.snapshot.DeliveredMailboxEventKeys)
		released := slices.Clone(relay.snapshot.ReleasedFinishedKeys)
		pins := maps.Clone(relay.snapshot.FinishedKeyPins)
		relay.Shutdown()
		if replay {
			rtNoErr(os.Remove(filepath.Join(root, core.RelayStateFile)))
		}
		relay = rtMust(DurableRelayOpen(root, session, "test"))
		rtEqual(t, relay.snapshot.DeliveredMailboxEventKeys, delivered)
		rtEqual(t, relay.snapshot.ReleasedFinishedKeys, released)
		rtEqual(t, relay.snapshot.FinishedKeyPins, pins)
	}
	checkReopen(false)
	checkReopen(true)
	if !slices.Contains(relay.snapshot.ReleasedFinishedKeys, key) {
		t.Fatal("release did not survive reopen")
	}
	for i := 0; i < 600; i++ {
		event := mailboxFixtureEvent(fmt.Sprintf("ordinary-%04d", i), false)
		submitRelay(relay, fmt.Sprintf("ordinary-command-%04d", i), core.RelayCommandDeliverMailboxEvent{Event: event})
	}
	if _, count := drainMailboxForTest(t, relay, "ordinary-batch"); count != 600 {
		t.Fatalf("ordinary batch: %d", count)
	}
	if _, ok := relay.snapshot.DeliveredMailboxEventKeys[key]; ok {
		t.Fatal("released key not evicted")
	}
	if slices.Contains(relay.snapshot.ReleasedFinishedKeys, key) {
		t.Fatal("evicted key remains released")
	}
	checkRetry := func(suffix string) {
		t.Helper()
		for _, k := range []string{pinned, correction} {
			if !slices.ContainsFunc(relay.snapshot.PinnedFinishedKeys(), func(pin core.FinishedKeyPin) bool { return pin.EventKey == k }) {
				t.Fatalf("%s no longer pinned", k)
			}
			peer("fresh-"+suffix+"-"+k, k)
			peer(core.MailboxCommandID(k), k)
		}
		if _, count := drainMailboxForTest(t, relay, "retry-"+suffix); count != 0 {
			t.Fatalf("duplicate delivered: %d", count)
		}
	}
	checkRetry("initial")
	checkReopen(false)
	checkRetry("reopen")
	checkReopen(true)
	checkRetry("replay")
	relay.Shutdown()
}

func TestFinishedKeyRetirementRequiresMatchingPin(t *testing.T) {
	root := t.TempDir()
	relay := rtMust(DurableRelayOpen(root, session, "test"))
	defer relay.Shutdown()
	key := core.SubagentReportKey("parent", "cas-child", nil)
	submitRelay(relay, "cas-deliver", core.RelayCommandDeliverMailboxEvent{Event: mailboxFixtureEvent(key, false)})
	if _, count := drainMailboxForTest(t, relay, "cas-drain"); count != 1 {
		t.Fatalf("drained %d", count)
	}
	id := relay.snapshot.FinishedKeyPins[key]
	if id == "" {
		t.Fatal("missing pin")
	}
	// Replaying the same delivery from a pre-delivery cut creates a new pin.
	restoredRoot := t.TempDir()
	restored := rtMust(DurableRelayOpen(restoredRoot, session, "test"))
	submitRelay(restored, "cas-deliver", core.RelayCommandDeliverMailboxEvent{Event: mailboxFixtureEvent(key, false)})
	if _, count := drainMailboxForTest(t, restored, "cas-drain"); count != 1 {
		t.Fatalf("restored drained %d", count)
	}
	fresh := restored.snapshot.FinishedKeyPins[key]
	if fresh == "" || fresh == id {
		t.Fatalf("restored pin = %q, prior = %q", fresh, id)
	}
	restored.Shutdown()
	restored = rtMust(DurableRelayOpen(restoredRoot, session, "test"))
	if restored.snapshot.FinishedKeyPins[key] != fresh {
		t.Fatal("pin lost across reopen")
	}
	defer restored.Shutdown()
	relay = restored
	id, stale := fresh, id
	before := relay.LatestOrdinal()
	relay.Handle(relayRequest("stale-retire", core.RelayRequestRetireFinishedKeys{Pins: []core.FinishedKeyPin{{EventKey: key, PinID: stale}}}))
	if relay.LatestOrdinal() != before || len(relay.snapshot.PinnedFinishedKeys()) != 1 {
		t.Fatal("stale pin retired")
	}
	relay.Handle(relayRequest("matching-retire", core.RelayRequestRetireFinishedKeys{Pins: []core.FinishedKeyPin{{EventKey: key, PinID: id}}}))
	if len(relay.snapshot.PinnedFinishedKeys()) != 0 || !slices.Contains(relay.snapshot.ReleasedFinishedKeys, key) {
		t.Fatal("matching pin not retired")
	}
}

func TestFinishedPinBacklogPagesWithoutBlockingState(t *testing.T) {
	relay := rtMust(DurableRelayOpen(t.TempDir(), session, "test"))
	defer relay.Shutdown()
	keys := make([]string, 0, 10000)
	rtNoErr(relay.mutateSnapshotForStandIn(func(s *core.RelaySnapshot) {
		s.DeliveredMailboxEventKeys = make(map[string]uint64, 10000)
		s.FinishedKeyPins = make(map[string]string, 10000)
		for i := 0; i < 10000; i++ {
			key := fmt.Sprintf("subagent-finished-%05d-%s", i, strings.Repeat("x", 900))
			s.DeliveredMailboxEventKeys[key] = uint64(i + 1)
			s.FinishedKeyPins[key] = "pin-" + fmt.Sprintf("%032x", i)
			keys = append(keys, key)
		}
	}))
	all, err := json.Marshal(relay.snapshot.PinnedFinishedKeys())
	rtNoErr(err)
	if len(all) <= core.RelayStateByteBudget {
		t.Fatalf("fixture size %d", len(all))
	}
	if _, err := relay.RecordObservation(core.RelayObservationSessionConfigured{}); err != nil {
		t.Fatalf("unrelated stateful event: %v", err)
	}
	baseline, err := relay.LiveSessionBaseline()
	if err != nil || len(baseline.FinishedKeyPins) != len(keys) {
		t.Fatalf("baseline pins=%d err=%v", len(baseline.FinishedKeyPins), err)
	}
	after := ""
	pages := 0
	var last core.FinishedKeyPin
	for {
		response := relay.Handle(relayRequest("page", core.RelayRequestListPinnedFinishedKeys{AfterKey: after}))
		ok, valid := response.Body.(core.RelayResponseBodyOk)
		if !valid {
			t.Fatalf("page: %#v", response.Body)
		}
		page, valid := ok.Payload.(core.RelayResponsePayloadPinnedFinishedKeys)
		if !valid {
			t.Fatalf("page payload %#v", ok.Payload)
		}
		if len(page.Pins) == 0 {
			break
		}
		encoded, err := json.Marshal(response)
		rtNoErr(err)
		if len(encoded)+1 > core.MaxFrameBytes {
			t.Fatalf("response frame %d", len(encoded)+1)
		}
		request, err := json.Marshal(relayRequest("retire-page", core.RelayRequestRetireFinishedKeys{Pins: page.Pins}))
		rtNoErr(err)
		if len(request)+1 > core.MaxFrameBytes {
			t.Fatalf("retire frame %d", len(request)+1)
		}
		if page.NextAfter <= after {
			t.Fatal("page did not advance")
		}
		after = page.NextAfter
		pages++
		last = page.Pins[len(page.Pins)-1]
	}
	if pages < 2 || last.EventKey != keys[len(keys)-1] {
		t.Fatalf("pages=%d last=%q", pages, last.EventKey)
	}
	response := relay.Handle(relayRequest("retire-later", core.RelayRequestRetireFinishedKeys{Pins: []core.FinishedKeyPin{last}}))
	if _, ok := response.Body.(core.RelayResponseBodyOk); !ok {
		t.Fatalf("retire: %#v", response.Body)
	}
	if relay.snapshot.FinishedKeyPins[keys[0]] == "" || !slices.Contains(relay.snapshot.ReleasedFinishedKeys, last.EventKey) {
		t.Fatal("front pin lost or later pin not retired")
	}
}

func TestParkedMoveHistoryAfterReservationDisconnect(t *testing.T) {
	relay := readySuspendRelay(t, t.TempDir())
	defer relay.Shutdown()
	before := relay.OperationalState()
	cut := &core.ParkedMoveCut{Cursor: core.RelayCursor{Ordinal: before.LatestOrdinal, Digest: before.LatestDigest}, StoreID: before.StoreID}
	unused := func() bool {
		h := core.NewParkedMoveHistory(cut)
		h.Observe(rtMust(relay.EventsAfter(cut.Cursor.Ordinal, cut.Cursor.Digest)))
		state := relay.OperationalState()
		return h.Unused(&state, nil)
	}
	for _, id := range []string{"reservation", "reservation-retry"} {
		response := relay.Handle(relayRequest("request-"+id, core.RelayRequestReserveSuspendIdle{CommandID: id}))
		body, ok := response.Body.(core.RelayResponseBodyOk)
		reservation, accepted := body.Payload.(core.RelayResponsePayloadSuspendReservation)
		if !ok || !accepted || reservation.Ordinal == nil {
			t.Fatalf("idle reservation refused: %#v", response)
		}
		rtMust(relay.ClaimPendingCommands(true))
		rtMust(relay.RecordCheckpointReady(id))
		if !unused() {
			t.Fatalf("idle reservation %s classified as use", id)
		}
		_, cancelled := rtMust2(relay.CancelCheckpointBarrierOnDisconnect(id))
		rtEqual(t, cancelled, true)
		if !unused() {
			t.Fatal("disconnect classified as use")
		}
	}
	submitRelay(relay, "queued-offline", prompt("later"))
	if unused() {
		t.Fatal("ignored a queued prompt after disconnect")
	}
}

func TestRestartContinuationPrecedesQueuedCheckpoint(t *testing.T) {
	relay := inPlaceConfigured(t, t.TempDir())
	submitRelay(relay, "active-prompt", prompt("first"))
	rtMust(relay.ClaimPendingCommands(true))
	submitRelay(relay, "later-prompt", prompt("next"))
	submitRelay(relay, "checkpoint", core.RelayCommandBeginCheckpoint{})
	rtNoClaims(t, relay)

	rtMust(relay.RecordCommandInterrupted("active-prompt", core.OutcomeReasonWorkerRestarted, "worker restarted"))
	recovery := core.RestartContinuationID("active-prompt")
	claimed := rtMust(relay.ClaimPendingCommands(true))
	rtEqual(t, len(claimed), 1)
	rtEqual(t, claimed[0].CommandID, recovery)
	finishPrompt(relay, recovery)
	claimed = rtMust(relay.ClaimPendingCommands(true))
	rtEqual(t, len(claimed), 1)
	rtEqual(t, claimed[0].CommandID, "checkpoint")
}

func TestFinishedKeyRetirementRetriesFailedBatch(t *testing.T) {
	root := t.TempDir()
	relay := journalTestOpen(t, root, session, "test")
	for _, child := range []string{"first", "second"} {
		key := core.SubagentReportKey("parent", child, nil)
		submitRelay(relay, "deliver-"+child, core.RelayCommandDeliverMailboxEvent{Event: mailboxFixtureEvent(key, false)})
		drainMailboxForTest(t, relay, "drain-"+child)
	}
	pins := relay.snapshot.PinnedFinishedKeys()
	rtEqual(t, len(pins), 2)
	request := core.RelayRequestRetireFinishedKeys{Pins: []core.FinishedKeyPin{
		pins[0], {EventKey: pins[1].EventKey, PinID: pins[0].PinID},
	}}
	checkUnchanged := func(cursor core.RelayCursor) {
		t.Helper()
		rtEqual(t, relay.LatestOrdinal(), cursor.Ordinal)
		rtEqual(t, relay.snapshot.LatestDigest, cursor.Digest)
		rtEqual(t, relay.snapshot.PinnedFinishedKeys(), pins)
	}
	cut := readyCheckpoint(relay, "finish-barrier")
	retired := core.RelayResponseBodyOk{Payload: core.RelayResponsePayloadFinishedKeysRetired{}}
	rtEqual(t, relay.Handle(relayRequest("retire-held", request)).Body, retired)
	checkUnchanged(cut)
	submitRelay(relay, "finish-release", core.RelayCommandReleaseCheckpoint{BarrierCommandID: "finish-barrier"})

	before := core.RelayCursor{Ordinal: relay.LatestOrdinal(), Digest: relay.snapshot.LatestDigest}
	relay.injectCommitWriteFault()
	if body := relay.Handle(relayRequest("retire-fail", request)).Body; !journalTestErrorCode(body, core.RelayErrorCodeInternal) {
		t.Fatalf("failed retirement: %#v", body)
	}
	checkUnchanged(before)
	rtEqual(t, relay.Handle(relayRequest("retire-retry", request)).Body, retired)
	relay.Shutdown()
	reopened := journalTestOpen(t, root, session, "test")
	rtEqual(t, reopened.LatestOrdinal(), before.Ordinal+1)
	rtEqual(t, reopened.snapshot.PinnedFinishedKeys(), pins[1:])
}
