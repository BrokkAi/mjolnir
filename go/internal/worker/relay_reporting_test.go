// Port of mj-worker/src/relay/reporting_tests.rs.
//
// Local-report decisions and their parity with the transcript projection.

package worker

import (
	"fmt"
	"math"
	"strings"
	"testing"

	acpschema "github.com/BrokkAi/acp-go/schema"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/transcript"
)

func reportingRecordChunk(relay *DurableRelay, text string) {
	rtMust(relay.RecordSessionUpdate(agentTextChunk(text)))
}

func reportingRecordChunkWithID(relay *DurableRelay, text, messageID string) {
	id := acpschema.MessageId(messageID)
	chunk := acpschema.ContentChunk{Content: acpschema.ContentBlock{Kind: acpschema.ContentBlockKindText, Text: &acpschema.TextContent{Text: text}}, MessageID: &id}
	rtMust(relay.RecordSessionUpdate(acpschema.SessionUpdate{Kind: acpschema.SessionUpdateKindAgentMessageChunk, AgentMessageChunk: &chunk}))
}

func reportingRecordThought(relay *DurableRelay, text string) {
	chunk := acpschema.ContentChunk{Content: acpschema.ContentBlock{Kind: acpschema.ContentBlockKindText, Text: &acpschema.TextContent{Text: text}}}
	rtMust(relay.RecordSessionUpdate(acpschema.SessionUpdate{Kind: acpschema.SessionUpdateKindAgentThoughtChunk, AgentThoughtChunk: &chunk}))
}

func reportingRecordToolCall(relay *DurableRelay) {
	call := acpschema.ToolCall{ToolCallID: "tool-1", Title: "run a command"}
	rtMust(relay.RecordSessionUpdate(acpschema.SessionUpdate{Kind: acpschema.SessionUpdateKindToolCall, ToolCall: &call}))
}

func reportingStartPrompt(t *testing.T, relay *DurableRelay, commandID, text string) {
	t.Helper()
	submitRelay(relay, commandID, prompt(text))
	rtMust(relay.ClaimPendingCommands(true))
	if active := relay.snapshot.ActivePrompt; active == nil || active.CommandID != commandID {
		t.Fatalf("%s must be the running prompt", commandID)
	}
}

func reportingCompletePrompt(relay *DurableRelay, commandID string) *ReportableLocalFinish {
	rtMust(relay.RecordCommandCompleted(commandID, core.RelayCommandOutcomePrompt{StopReason: "end_turn"}))
	return relay.takeReportableLocalFinish()
}

func reportingProjected(t *testing.T, events []core.RelayEvent) core.MaterializedSession {
	t.Helper()
	materialized := core.MaterializedSessionEmpty(session)
	for index := range events {
		event := &events[index]
		projected, err := transcript.ProjectRelayEvent(&materialized, event)
		if err != nil {
			t.Fatalf("project %d: %v", event.Ordinal, err)
		}
		if err := transcript.ApplyCommittedProjectionEvent(&materialized, event, projected.Mutation); err != nil {
			t.Fatal(err)
		}
	}
	return materialized
}

// reportingProjectedLastMessage is the same selection
// last_materialized_agent_message_within makes in the store: the
// highest-position agent item in the span with non-empty text.
func reportingProjectedLastMessage(materialized *core.MaterializedSession, start, end uint64) *string {
	var best *string
	var bestPosition uint64
	var bestStableID string
	for _, item := range materialized.Transcript {
		if item.Position <= start || item.Position > end || item.LatestContentEventOrdinal == nil {
			continue
		}
		agent, ok := item.Body.(core.TranscriptBodyAgent)
		if !ok {
			continue
		}
		text := core.MaterializedChunksText(agent.Chunks)
		if core.VisibleTextBlank(text) {
			continue
		}
		// Rust's max_by keeps the last of equal maxima.
		if best == nil || item.Position > bestPosition ||
			(item.Position == bestPosition && item.StableID >= bestStableID) {
			best, bestPosition, bestStableID = &text, item.Position, item.StableID
		}
	}
	return best
}

// reportingAssertParity: both owners of a finish agree on the span and the
// text a parent receives.
func reportingAssertParity(t *testing.T, relay *DurableRelay, finish *ReportableLocalFinish) {
	t.Helper()
	materialized := reportingProjected(t, retainedEvents(relay))
	turn := materialized.LastTurnOutcome
	if turn == nil {
		t.Fatal("the projection recorded the finished turn")
	}
	if turn.CommandID != finish.CommandID {
		t.Fatalf("command_id = %q, want %q", turn.CommandID, finish.CommandID)
	}
	if turn.TurnStartPosition == nil || *turn.TurnStartPosition != finish.StartPosition {
		t.Fatalf("turn_start_position = %v, want %d", turn.TurnStartPosition, finish.StartPosition)
	}
	if turn.CompletedOrdinal != finish.CompletedOrdinal {
		t.Fatalf("completed_ordinal = %d, want %d", turn.CompletedOrdinal, finish.CompletedOrdinal)
	}
	projected := reportingProjectedLastMessage(&materialized, finish.StartPosition, finish.CompletedOrdinal)
	if reportingShow(finish.LastAssistantMessage) != reportingShow(projected) {
		t.Fatalf("the relay and the transcript projection disagree on the reported message: %s != %s",
			reportingShow(finish.LastAssistantMessage), reportingShow(projected))
	}
}

func reportingShow(text *string) string {
	if text == nil {
		return "None"
	}
	return fmt.Sprintf("Some(%q)", *text)
}

func reportingAssertMessage(t *testing.T, got *string, want string, message ...any) {
	t.Helper()
	if got == nil || *got != want {
		t.Fatalf("message = %s, want %q %s", reportingShow(got), want, fmt.Sprint(message...))
	}
}

func reportingOpen(t *testing.T) *DurableRelay {
	t.Helper()
	return rtMust(openRelay(t, t.TempDir(), session, "test"))
}

func TestANormalTurnReportsTheLastInterleavedAssistantSegment(t *testing.T) {
	relay := reportingOpen(t)
	reportingStartPrompt(t, relay, "prompt-turn", "do the work")
	reportingRecordChunk(relay, "first segment")
	reportingRecordThought(relay, "thinking")
	reportingRecordChunk(relay, " after the thought")
	reportingRecordToolCall(relay)
	reportingRecordChunk(relay, "final answer")
	finish := reportingCompletePrompt(relay, "prompt-turn")
	if finish == nil {
		t.Fatal("a clean turn reports locally")
	}
	if finish.CommandID != "prompt-turn" {
		t.Fatalf("command_id = %q", finish.CommandID)
	}
	reportingAssertMessage(t, finish.LastAssistantMessage, "final answer")
	if finish.HandbackMessage != nil {
		t.Fatalf("handback_message = %q", *finish.HandbackMessage)
	}
	reportingAssertParity(t, relay, finish)
}

// A parent reads what its child wrote. The terminal rule that drops escape
// sequences, controls and bidirectional marks belongs where text is drawn, so
// both owners of a finish must hand the parent the child's exact text, even
// when one escape sequence is split across two chunks. A later message that
// draws nothing (it only resets the colour) is not the reply.
func TestAReportedMessageKeepsTheControlsTheChildWrote(t *testing.T) {
	relay := reportingOpen(t)
	reportingStartPrompt(t, relay, "prompt-turn", "do the work")
	first := "renamed abc\u202etxt.exe\u2066 \x1b[3"
	second := "1mred\x1b[0m\r\nbell\x07 \u0085next\x1b]0;title\x07"
	reportingRecordChunkWithID(relay, first, "reply")
	reportingRecordChunkWithID(relay, second, "reply")
	reportingRecordChunkWithID(relay, "\x1b[0m\u202c \r\n", "reset")
	finish := reportingCompletePrompt(relay, "prompt-turn")
	if finish == nil {
		t.Fatal("a clean turn reports locally")
	}
	reportingAssertMessage(t, finish.LastAssistantMessage, first+second)
	reportingAssertParity(t, relay, finish)
}

func TestASteeredTurnReportsFromTheSteerEvent(t *testing.T) {
	relay := reportingOpen(t)
	reportingStartPrompt(t, relay, "prompt-turn", "do the work")
	reportingRecordChunk(relay, "before the steer")
	submitRelay(relay, "queued-turn", prompt("also do this"))
	submitRelay(relay, "steer-command", core.RelayCommandSteer{ActivePromptID: "prompt-turn", QueuedPromptID: "queued-turn"})
	rtMust(relay.ClaimPendingCommands(true))
	beforeSteer := relay.snapshot.LatestOrdinal
	rtMust(relay.RecordCommandCompleted("steer-command", core.RelayCommandOutcomeSteered{QueuedCommandID: "queued-turn"}))
	steerOrdinal := beforeSteer + 1
	reportingRecordChunk(relay, "after the steer")
	finish := reportingCompletePrompt(relay, "prompt-turn")
	if finish == nil {
		t.Fatal("the ended turn reports")
	}
	if finish.StartPosition != steerOrdinal {
		t.Fatalf("the steered turn starts at the steer event: %d != %d", finish.StartPosition, steerOrdinal)
	}
	reportingAssertMessage(t, finish.LastAssistantMessage, "after the steer")
	reportingAssertParity(t, relay, finish)
}

func TestAnAutonomousTurnReportsItsOwnSpan(t *testing.T) {
	relay := reportingOpen(t)
	rtMust(relay.RecordObservation(core.RelayObservationHarnessTurnStarted{StartedAtMs: 1}))
	turn := relay.snapshot.AutonomousHarnessTurn()
	if turn == nil {
		t.Fatal("the harness turn is open")
	}
	start := turn.FirstOrdinal
	reportingRecordChunk(relay, "autonomous answer")
	if err := relay.settleHarnessTurn(nil, "end_turn"); err != nil {
		t.Fatal(err)
	}
	finish := relay.takeReportableLocalFinish()
	if finish == nil {
		t.Fatal("a clean autonomous turn reports locally")
	}
	if finish.CommandID != core.HarnessTurnID(start) {
		t.Fatalf("command_id = %q", finish.CommandID)
	}
	if finish.StartPosition != start {
		t.Fatalf("start_position = %d, want %d", finish.StartPosition, start)
	}
	reportingAssertMessage(t, finish.LastAssistantMessage, "autonomous answer")
	reportingAssertParity(t, relay, finish)
}

func TestARestartContinuationMatchesTheHandbackOfTheCommandItCarries(t *testing.T) {
	relay := reportingOpen(t)
	relay.setHandbackTool(true)
	relay.setAcpReady(true)
	continuation := core.RestartContinuationID("prompt-turn")
	reportingStartPrompt(t, relay, continuation, "continue")
	reportingRecordChunk(relay, "resumed answer")
	// The child wrote its report against the outer prompt while the restart
	// continuation was running.
	submitRelay(relay, "local-handback-report", core.RelayCommandRecordLocalHandback{
		Handback: core.SubagentHandback{CommandID: "prompt-turn", Message: "the report", RecordedAtMs: 1},
	})
	finish := reportingCompletePrompt(relay, continuation)
	if finish == nil {
		t.Fatal("the carried turn finds its handback")
	}
	if finish.CommandID != continuation {
		t.Fatalf("command_id = %q", finish.CommandID)
	}
	reportingAssertMessage(t, finish.HandbackMessage, "the report")
	reportingAssertParity(t, relay, finish)
}

func TestATurnFollowedByPromotedWorkIsNotReportedLocally(t *testing.T) {
	relay := reportingOpen(t)
	reportingStartPrompt(t, relay, "prompt-turn", "do the work")
	reportingRecordChunk(relay, "first answer")
	submitRelay(relay, "queued-next", prompt("next task"))
	if finish := reportingCompletePrompt(relay, "prompt-turn"); finish != nil {
		t.Fatal("Turn A must not be reported once Turn B was promoted inside the completion")
	}
	if active := relay.snapshot.ActivePrompt; active == nil || active.CommandID != "queued-next" {
		t.Fatalf("active prompt = %+v", active)
	}
}

func TestFailedPromotionPreservesLocalTurn(t *testing.T) {
	relay := reportingOpen(t)
	reportingStartPrompt(t, relay, "prompt-turn", "do the work")
	reportingRecordChunk(relay, "first answer")
	submitRelay(relay, "queued-next", prompt("next task"))

	// Commit completion and the activity transition, then fail promotion.
	relay.injectCommitWriteFaultAfter(2)
	_, err := relay.RecordCommandCompleted("prompt-turn", core.RelayCommandOutcomePrompt{StopReason: "end_turn"})
	if err == nil || !strings.Contains(err.Error(), "injected write failure") {
		t.Fatalf("expected promotion write failure, got %v", err)
	}
	if relay.snapshot.HandledCommands["prompt-turn"].TerminalOrdinal == nil {
		t.Fatal("missing terminal receipt before promotion")
	}
	rtEqual(t, relay.snapshot.Dispatches["queued-next"].State, core.RelayDispatchStateQueued)
	if turn := &relay.localTurn; !localTurnBelongsTo(turn, "prompt-turn") || turn.startPosition == nil {
		t.Fatal("local report selection consumed the turn before promotion succeeded")
	}
	if relay.pendingLocalFinish != nil {
		t.Fatal("failed promotion left a pending local report")
	}
}

func TestAHandbackToolTurnWithoutAReportDefersToTheDaemon(t *testing.T) {
	relay := reportingOpen(t)
	relay.setHandbackTool(true)
	reportingStartPrompt(t, relay, "prompt-turn", "do the work")
	reportingRecordChunk(relay, "answer without a report")
	if reportingCompletePrompt(relay, "prompt-turn") != nil {
		t.Fatal("a handback-tool turn without a report reported locally")
	}
}

func TestAnEmptyMailboxWakeTurnDefersToTheDaemon(t *testing.T) {
	relay := reportingOpen(t)
	wake := core.GeneratedPromptMailboxWake.CommandID("1234")
	reportingStartPrompt(t, relay, wake, "")
	if reportingCompletePrompt(relay, wake) != nil {
		t.Fatal("an empty wake turn reported locally")
	}
}

func TestAnOpenReviewBlocksLocalReporting(t *testing.T) {
	relay := reportingOpen(t)
	submitRelay(relay, "review-open", core.RelayCommandSetReviewOpen{Open: true})
	reportingStartPrompt(t, relay, "prompt-turn", "do the work")
	reportingRecordChunk(relay, "answer")
	if reportingCompletePrompt(relay, "prompt-turn") != nil {
		t.Fatal("an open review allowed a local report")
	}
	submitRelay(relay, "review-closed", core.RelayCommandSetReviewOpen{Open: false})
}

func TestAFailedTurnDoesNotReportLocally(t *testing.T) {
	relay := reportingOpen(t)
	reportingStartPrompt(t, relay, "prompt-turn", "do the work")
	reportingRecordChunk(relay, "partial answer")
	rtMust(relay.RecordCommandCompleted("prompt-turn", core.RelayCommandOutcomePrompt{StopReason: "cancelled"}))
	if relay.takeReportableLocalFinish() != nil {
		t.Fatal("a cancelled turn reported locally")
	}
}

// Codex announces a harness turn inside every ordinary prompt. That must not
// replace the prompt's own span, or no Codex prompt could report locally.
func TestACodexHarnessTurnStartInsideAPromptKeepsThePromptSpan(t *testing.T) {
	relay := reportingOpen(t)
	reportingStartPrompt(t, relay, "prompt-turn", "do the work")
	rtMust(relay.RecordObservation(core.RelayObservationHarnessTurnStarted{StartedAtMs: 1}))
	reportingRecordChunk(relay, "codex answer")
	finish := reportingCompletePrompt(relay, "prompt-turn")
	if finish == nil {
		t.Fatal("a Codex prompt with a mid-turn harness start still reports")
	}
	if finish.CommandID != "prompt-turn" {
		t.Fatalf("command_id = %q", finish.CommandID)
	}
	reportingAssertMessage(t, finish.LastAssistantMessage, "codex answer")
	reportingAssertParity(t, relay, finish)
}

// Text produced by a rejected prompt belongs to no reportable turn; a later
// autonomous turn must not carry it into its report.
func TestAnInterruptedPromptMessageDoesNotLeakIntoTheNextTurn(t *testing.T) {
	relay := reportingOpen(t)
	reportingStartPrompt(t, relay, "prompt-turn", "do the work")
	reportingRecordChunk(relay, "text from the failed prompt")
	rtMust(relay.RecordCommandRejected("prompt-turn", core.OutcomeReasonAdmissionRejected, "rejected"))
	rtMust(relay.RecordObservation(core.RelayObservationHarnessTurnStarted{StartedAtMs: 2}))
	reportingRecordChunk(relay, "clean autonomous answer")
	if err := relay.settleHarnessTurn(nil, "end_turn"); err != nil {
		t.Fatal(err)
	}
	finish := relay.takeReportableLocalFinish()
	if finish == nil {
		t.Fatal("the autonomous turn reports")
	}
	reportingAssertMessage(t, finish.LastAssistantMessage, "clean autonomous answer", "the rejected prompt's text must not leak")
	reportingAssertParity(t, relay, finish)
}

// A rebuild from retained events must judge Codex's mid-turn
// HarnessTurnStarted against the prompt that was running at that point in
// the journal, not the final snapshot.
func TestARestartRebuildKeepsACodexPromptSpan(t *testing.T) {
	relay := reportingOpen(t)
	reportingStartPrompt(t, relay, "prompt-turn", "do the work")
	rtMust(relay.RecordObservation(core.RelayObservationHarnessTurnStarted{StartedAtMs: 1}))
	reportingRecordChunk(relay, "before the rebuild")
	relay.rebuildLocalTurn()
	if relay.localTurn.commandID == nil || *relay.localTurn.commandID != "prompt-turn" {
		t.Fatal("the replay must keep the prompt's span")
	}
	if relay.localTurn.startPosition == nil {
		t.Fatal("the rebuilt span has a start")
	}
	if relay.localTurn.steeredCommandID != nil {
		t.Fatalf("steered_command_id = %q", *relay.localTurn.steeredCommandID)
	}
	reportingRecordChunk(relay, "after the rebuild")
	finish := reportingCompletePrompt(relay, "prompt-turn")
	if finish == nil {
		t.Fatal("the rebuilt tracker still knows the prompt's span")
	}
	if finish.CommandID != "prompt-turn" {
		t.Fatalf("command_id = %q", finish.CommandID)
	}
	reportingAssertMessage(t, finish.LastAssistantMessage, "before the rebuildafter the rebuild")
	reportingAssertParity(t, relay, finish)
}

// The Antigravity settlement path runs outside the ordinary event recorder,
// so it must leave exactly one takeable finish and no stale one behind.
func TestAnAntigravitySettleProducesOneTakeableFinish(t *testing.T) {
	relay := reportingOpen(t)
	relay.SetHarnessTurnPolicy(HarnessTurnPolicyAntigravity)
	relay.SetBackgroundWorkPolicy(BackgroundWorkPolicyAntigravityTasks)
	rtMust(relay.RecordObservation(core.RelayObservationSessionOpened{NativeSessionID: "native-1"}))
	rtMust(relay.RecordObservation(core.RelayObservationHarnessTurnStarted{StartedAtMs: 1}))
	reportingRecordChunk(relay, "antigravity answer")
	conversation, fullyIdle, reason := "native-1", true, "END_TURN"
	if err := relay.antigravityStop(&conversation, &fullyIdle, &reason, nil); err != nil {
		t.Fatal(err)
	}
	if !relay.HasPendingAntigravityTurnSettle() {
		t.Fatal("the stop leaves a pending settle")
	}
	if !rtMust(relay.SettlePendingAntigravityHarnessTurn()) {
		t.Fatal("the pending turn settles")
	}
	finish := relay.takeReportableLocalFinish()
	if finish == nil {
		t.Fatal("the antigravity settle produces a reportable finish")
	}
	reportingAssertMessage(t, finish.LastAssistantMessage, "antigravity answer")
	if relay.takeReportableLocalFinish() != nil {
		t.Fatal("the finish is taken once, not left stale")
	}
	reportingAssertParity(t, relay, finish)
}

// ACP assigns each assistant message its own message_id. The transcript
// projection starts a new item for a new id, so a report must not join two
// messages that the parent will see as separate items.
func TestANewMessageIDStartsANewReportedSegment(t *testing.T) {
	relay := reportingOpen(t)
	reportingStartPrompt(t, relay, "prompt-turn", "do the work")
	reportingRecordChunkWithID(relay, "first answer", "msg-1")
	reportingRecordChunkWithID(relay, "second answer", "msg-2")
	finish := reportingCompletePrompt(relay, "prompt-turn")
	if finish == nil {
		t.Fatal("a clean turn reports locally")
	}
	reportingAssertMessage(t, finish.LastAssistantMessage, "second answer",
		"only the message with the latest id is the turn's last assistant message")
	reportingAssertParity(t, relay, finish)
}

// A worker reopened after an autonomous turn's start left the retained hot
// event window cannot prove the turn's span or message, so the daemon must
// judge the settlement.
func TestAnAutonomousSettleWhoseStartWasEvictedIsNotReported(t *testing.T) {
	relay := reportingOpen(t)
	rtMust(relay.RecordObservation(core.RelayObservationHarnessTurnStarted{StartedAtMs: 1}))
	turn := relay.snapshot.AutonomousHarnessTurn()
	if turn == nil {
		t.Fatal("the harness turn is open")
	}
	start := turn.FirstOrdinal
	for range core.RelayHotEventCapacity + 1 {
		reportingRecordChunk(relay, "answer ")
		rtNoErr(relay.flushPendingTextChunk())
	}
	if len(relay.hotEvents) == 0 || relay.hotEvents[0].Ordinal <= start {
		t.Fatal("the turn's start must be outside the retained hot events")
	}
	relay.rebuildLocalTurn()
	if relay.localTurn.startPosition != nil {
		t.Fatal("replay never observed the evicted start")
	}
	if err := relay.settleHarnessTurn(nil, "end_turn"); err != nil {
		t.Fatal(err)
	}
	if relay.takeReportableLocalFinish() != nil {
		t.Fatal("the daemon owns a finish whose start this replay cannot prove")
	}
}

// ACP can reuse an explicit message id after another message or a tool call
// interrupted it. The projection then keeps that id's earlier item, so the
// current segment is only a suffix of the canonical message; without a
// handback the daemon must report the whole materialized message.
func TestAResumedMessageIDDefersToTheDaemonWithoutAHandback(t *testing.T) {
	relay := reportingOpen(t)
	reportingStartPrompt(t, relay, "prompt-turn", "do the work")
	reportingRecordChunkWithID(relay, "first answer", "msg-1")
	reportingRecordChunkWithID(relay, "second answer", "msg-2")
	reportingRecordChunkWithID(relay, "resumed answer", "msg-1")
	if reportingCompletePrompt(relay, "prompt-turn") != nil {
		t.Fatal("a resumed message id must defer to the canonical materialized message")
	}
}

// The resumed-id deferral protects lastMessage() only; a handback names the
// report explicitly and still reports locally.
func TestAResumedMessageIDStillReportsARecordedHandback(t *testing.T) {
	relay := reportingOpen(t)
	relay.setHandbackTool(true)
	reportingStartPrompt(t, relay, "prompt-turn", "do the work")
	reportingRecordChunkWithID(relay, "first answer", "msg-1")
	reportingRecordChunkWithID(relay, "second answer", "msg-2")
	reportingRecordChunkWithID(relay, "resumed answer", "msg-1")
	submitRelay(relay, "local-handback-report", core.RelayCommandRecordLocalHandback{
		Handback: core.SubagentHandback{CommandID: "prompt-turn", Message: "the explicit report", RecordedAtMs: 1},
	})
	finish := reportingCompletePrompt(relay, "prompt-turn")
	if finish == nil {
		t.Fatal("a handback reports despite the resume")
	}
	if finish.CommandID != "prompt-turn" {
		t.Fatalf("command_id = %q", finish.CommandID)
	}
	reportingAssertMessage(t, finish.HandbackMessage, "the explicit report")
	reportingAssertMessage(t, finish.LastAssistantMessage, "resumed answer",
		"the handback wins even though the local segment is a suffix")
}

// The worker keeps at most the mailbox budget of a message. A message that
// outgrows it is only partly held, so the worker cannot tell which message is
// last or what it says: here the part it keeps is a window title that draws
// nothing, while the daemon reads the whole message and its final answer. The
// worker defers to the daemon, also after rebuilding from the journal, unless
// a handback names the report, and the next turn reports normally.
func TestAMessagePastTheMailboxBudgetDefersToTheDaemon(t *testing.T) {
	const piece = 256 * 1024
	recordOversized := func(relay *DurableRelay) {
		reportingRecordChunkWithID(relay, "visible earlier answer", "earlier")
		reportingRecordChunkWithID(relay, "\x1b]0;", "final")
		for sent := 0; sent <= core.RelayMailboxByteBudget; sent += piece {
			reportingRecordChunkWithID(relay, strings.Repeat("x", piece), "final")
		}
		reportingRecordChunkWithID(relay, "\x07final answer", "final")
	}
	relay := reportingOpen(t)
	reportingStartPrompt(t, relay, "prompt-turn", "do the work")
	recordOversized(relay)
	relay.rebuildLocalTurn()
	if !relay.localTurn.incompleteMessage {
		t.Fatal("the rebuilt turn must still know it holds only part of a message")
	}
	if finish := reportingCompletePrompt(relay, "prompt-turn"); finish != nil {
		t.Fatalf("a message past the budget reported %s locally", reportingShow(finish.LastAssistantMessage))
	}
	reportingStartPrompt(t, relay, "next-turn", "and the next one")
	reportingRecordChunk(relay, "fresh answer")
	finish := reportingCompletePrompt(relay, "next-turn")
	if finish == nil {
		t.Fatal("the next turn reports locally")
	}
	reportingAssertMessage(t, finish.LastAssistantMessage, "fresh answer")

	relay = reportingOpen(t)
	relay.setHandbackTool(true)
	reportingStartPrompt(t, relay, "prompt-turn", "do the work")
	recordOversized(relay)
	submitRelay(relay, "local-handback-report", core.RelayCommandRecordLocalHandback{
		Handback: core.SubagentHandback{CommandID: "prompt-turn", Message: "the explicit report", RecordedAtMs: 1},
	})
	finish = reportingCompletePrompt(relay, "prompt-turn")
	if finish == nil {
		t.Fatal("a handback reports despite the oversized message")
	}
	reportingAssertMessage(t, finish.HandbackMessage, "the explicit report")
}

// pendingMailboxEvents are the mailbox events still waiting for delivery
// (Rust's cfg(test) DurableRelay::pending_mailbox_events).
func (r *DurableRelay) pendingMailboxEvents() []core.MailboxEvent {
	return r.snapshot.PendingMailboxEvents
}

// recordedHandbacks is Rust's cfg(test) DurableRelay::recorded_handbacks.
func (r *DurableRelay) recordedHandbacks() []core.SubagentHandback {
	return r.snapshot.RecordedHandbacks
}

// locallyReportedFinishes is Rust's cfg(test)
// DurableRelay::locally_reported_finishes.
func (r *DurableRelay) locallyReportedFinishes() []core.LocalFinishReceipt {
	return r.snapshot.LocallyReportedFinishes
}

// The tests of the hook_lease_tests module in mj-worker/src/relay/reporting.rs.

func TestReportingBlocksSteeringOnlyMailboxHookLease(t *testing.T) {
	temp := t.TempDir()
	relay := rtMust(openRelay(t, temp, "reporting-lease", "test"))
	reportable := func(relay *DurableRelay) bool {
		return relay.reportableLocalFinish(1, 2, "prompt", nil, "end_turn", nil, nil) != nil
	}
	if !reportable(relay) {
		t.Fatal("a relay without a lease reports its local finish")
	}
	relay.activeHookLease = &core.MailboxHookLease{
		LeaseID:     "steering-only",
		Events:      []core.MailboxEvent{},
		HookEvent:   "PostToolBatch",
		ExpiresAtMs: math.MaxInt64,
		Steering: &core.MailboxHookSteering{
			CommandID:      "steer",
			ActivePromptID: "active",
			QueuedPromptID: "queued",
		},
	}
	if reportable(relay) {
		t.Fatal("a steering-only hook lease must block the report")
	}
	relay.activeHookLease = nil
	if !reportable(relay) {
		t.Fatal("releasing the lease reopens the report")
	}
}
