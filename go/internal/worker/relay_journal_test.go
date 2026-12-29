// Port of mj-worker/src/relay/journal.rs (its #[cfg(test)] items) and of
// mj-worker/src/relay/journal/tests.rs.

package worker

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/acp-go/jsonvalue"
	acpschema "github.com/BrokkAi/acp-go/schema"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/modelcheck"
	"github.com/BrokkAi/mjolnir/go/internal/transcript"
)

func (r *DurableRelay) retainedEventBodyCount() int {
	return len(r.hotEvents)
}

// --- helpers for the journal tests ---

func journalTestOpen(t *testing.T, root, sessionID, version string) *DurableRelay {
	t.Helper()
	relay, err := openRelay(t, root, sessionID, version)
	if err != nil {
		t.Fatalf("open relay at %s: %v", root, err)
	}
	// The test owns the relay, so it shuts it down: registered after the
	// t.TempDir that made root, this runs before the removal.
	t.Cleanup(relay.Shutdown)
	return relay
}

func journalTestRecord(t *testing.T, relay *DurableRelay, observation core.RelayObservation) uint64 {
	t.Helper()
	ordinal, err := relay.RecordObservation(observation)
	if err != nil {
		t.Fatalf("record %T: %v", observation, err)
	}
	return ordinal
}

func journalTestWarning(t *testing.T, relay *DurableRelay, message string) uint64 {
	t.Helper()
	return journalTestRecord(t, relay, core.RelayObservationWarning{Message: message})
}

func journalTestClaim(t *testing.T, relay *DurableRelay) []core.ClaimedRelayCommand {
	t.Helper()
	claimed, err := relay.ClaimPendingCommands(true)
	if err != nil {
		t.Fatalf("claim pending commands: %v", err)
	}
	return claimed
}

func journalTestEndTurn() core.RelayCommandOutcomePrompt {
	return core.RelayCommandOutcomePrompt{StopReason: "end_turn"}
}

func journalTestComplete(t *testing.T, relay *DurableRelay, commandID string, outcome core.RelayCommandOutcome) {
	t.Helper()
	if _, err := relay.RecordCommandCompleted(commandID, outcome); err != nil {
		t.Fatalf("complete %s: %v", commandID, err)
	}
}

func journalTestTextChunk(text string) acpschema.SessionUpdate {
	return acpschema.SessionUpdate{
		Kind: acpschema.SessionUpdateKindAgentMessageChunk,
		AgentMessageChunk: &acpschema.ContentChunk{Content: acpschema.ContentBlock{
			Kind: acpschema.ContentBlockKindText,
			Text: &acpschema.TextContent{Text: text},
		}},
	}
}

func journalTestTextBlock(text string) acpschema.ContentBlock {
	return acpschema.ContentBlock{Kind: acpschema.ContentBlockKindText, Text: &acpschema.TextContent{Text: text}}
}

func journalTestSessionUpdate(t *testing.T, relay *DurableRelay, update acpschema.SessionUpdate) {
	t.Helper()
	if _, err := relay.RecordSessionUpdate(update); err != nil {
		t.Fatalf("record session update: %v", err)
	}
}

func journalTestSessionConfigured(t *testing.T, relay *DurableRelay) {
	t.Helper()
	journalTestRecord(t, relay, core.RelayObservationSessionConfigured{ConfigOptions: []acpschema.SessionConfigOption{}})
}

func journalTestAppend(t *testing.T, relay *DurableRelay, commandID string, observation core.RelayObservation) {
	t.Helper()
	if _, err := relay.appendRelayEvent(&commandID, observation); err != nil {
		t.Fatalf("append %T: %v", observation, err)
	}
}

func journalTestAcknowledged(body core.RelayResponseBody) (core.RelayResponsePayloadAcknowledged, bool) {
	ok, isOk := body.(core.RelayResponseBodyOk)
	if !isOk {
		return core.RelayResponsePayloadAcknowledged{}, false
	}
	acknowledged, isAcknowledged := ok.Payload.(core.RelayResponsePayloadAcknowledged)
	return acknowledged, isAcknowledged
}

func journalTestProtocolError(body core.RelayResponseBody) (core.RelayProtocolError, bool) {
	failed, isError := body.(core.RelayResponseBodyError)
	return failed.Error, isError
}

func journalTestErrorCode(body core.RelayResponseBody, code core.RelayErrorCode) bool {
	failed, isError := journalTestProtocolError(body)
	return isError && failed.Code == code
}

func journalTestEventsAfter(t *testing.T, relay *DurableRelay, ordinal uint64, digest string) []core.RelayEvent {
	t.Helper()
	events, err := relay.EventsAfter(ordinal, digest)
	if err != nil {
		t.Fatalf("events after %d: %v", ordinal, err)
	}
	return events
}

func journalTestJSON(t *testing.T, value any) string {
	t.Helper()
	encoded, err := workerRuntimeMarshalJSON(value)
	if err != nil {
		t.Fatalf("encode %T: %v", value, err)
	}
	return string(encoded)
}

func journalTestPath(root string) (journal, active string) {
	journal = filepath.Join(root, core.RelayJournalDir)
	return journal, filepath.Join(journal, core.RelayActiveSegment)
}

func journalTestFileSize(t *testing.T, path string) int64 {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info.Size()
}

func journalTestReadFile(t *testing.T, path string) []byte {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func journalTestWriteFile(t *testing.T, path string, body []byte) {
	t.Helper()
	if err := os.WriteFile(path, body, 0o644); err != nil {
		t.Fatal(err)
	}
}

func journalTestSignedEvent(t *testing.T, event core.RelayEvent) core.RelayEvent {
	t.Helper()
	digest, err := core.RelayEventDigest(&event)
	if err != nil {
		t.Fatal(err)
	}
	event.Digest = digest
	return event
}

func journalTestWriteEvent(t *testing.T, file *os.File, event core.RelayEvent) {
	t.Helper()
	encoded := journalTestJSON(t, event)
	if _, err := file.WriteString(encoded + "\n"); err != nil {
		t.Fatal(err)
	}
}

func journalTestHasRestartContinuation(relay *DurableRelay) bool {
	for id := range relay.snapshot.HandledCommands {
		if core.IsRestartContinuation(id) {
			return true
		}
	}
	return false
}

func journalTestAnyEvent(relay *DurableRelay, matches func(observation core.RelayObservation) bool) bool {
	return slices.ContainsFunc(retainedEvents(relay), func(event core.RelayEvent) bool {
		return matches(event.Observation)
	})
}

func journalTestBlocksForCommand(t *testing.T, claimed core.ClaimedRelayCommand) []acpschema.ContentBlock {
	t.Helper()
	blocks, ok := core.RelayCommandPromptBlocksForCommand(claimed.Command, claimed.CommandID)
	if !ok {
		t.Fatalf("command %s has no prompt blocks: %#v", claimed.CommandID, claimed.Command)
	}
	return blocks
}

func journalTestPromptBlocks(t *testing.T, command core.RelayCommand) []acpschema.ContentBlock {
	t.Helper()
	blocks, ok := core.RelayCommandPromptBlocks(command)
	if !ok {
		t.Fatalf("command has no prompt blocks: %#v", command)
	}
	return blocks
}

// --- tests ---

func TestGuardianReviewsSurviveJournalReplayWithoutDuplicatingPendingVerdicts(t *testing.T) {
	temp := t.TempDir()
	relay := journalTestOpen(t, temp, session, "test")
	journalTestRecord(t, relay, core.RelayObservationSessionOpened{NativeSessionID: "original"})
	review := func(id string) core.PriorGuardianReview {
		return core.PriorGuardianReview{
			ReviewID:      &id,
			Tool:          "Bash",
			ActionSummary: id,
			Outcome:       core.OutcomeDeny,
		}
	}
	first := review("one")
	second := review("two")
	expected := []core.PriorGuardianReview{first, second}
	context := relay.TurnContext()
	for _, review := range expected {
		context.RecordPriorGuardianReview(core.DeepClone(review))
	}
	// Echo the first settled verdict while the second is still in flight.
	for _, review := range []core.PriorGuardianReview{first, second, second} {
		journalTestRecord(t, relay, core.RelayObservationGuardianReviewed{Review: core.DeepClone(review)})
		if got := context.PriorGuardianReviews(); !reflect.DeepEqual(got, expected) {
			t.Fatalf("live reviews %#v, want %#v", got, expected)
		}
	}
	if got := relay.snapshot.PriorGuardianReviewsClone(); !reflect.DeepEqual(got, expected) {
		t.Fatalf("durable reviews %#v, want %#v", got, expected)
	}

	exportLegacyRoot(relay)
	if err := os.Remove(filepath.Join(temp, core.RelayStateFile)); err != nil {
		t.Fatal(err)
	}
	relay.Shutdown()
	relay = journalTestOpen(t, temp, session, "test")
	if got := relay.TurnContext().PriorGuardianReviews(); !reflect.DeepEqual(got, expected) {
		t.Fatalf("replayed live reviews %#v, want %#v", got, expected)
	}
	if got := relay.snapshot.PriorGuardianReviewsClone(); !reflect.DeepEqual(got, expected) {
		t.Fatalf("replayed durable reviews %#v, want %#v", got, expected)
	}

	relay.SetTurnVerdictHarness(core.HarnessKindCodex)
	submitRelay(relay, "clear-context", core.RelayCommandClearContext{})
	journalTestClaim(t, relay)
	journalTestComplete(t, relay, "clear-context", core.RelayCommandOutcomeContextCleared{NativeSessionID: "new-native-session"})
	if got := relay.TurnContext().PriorGuardianReviews(); len(got) != 0 {
		t.Fatalf("live reviews after a clear %#v", got)
	}
	if got := relay.snapshot.PriorGuardianReviewsClone(); len(got) != 0 {
		t.Fatalf("durable reviews after a clear %#v", got)
	}
	relay.Shutdown()
	relay = journalTestOpen(t, temp, session, "test")
	if got := relay.TurnContext().PriorGuardianReviews(); len(got) != 0 {
		t.Fatalf("reopened live reviews after a clear %#v", got)
	}
}

// Hard-won: b62fe3b: later notices evicted the turn facts still read by the process watcher.
func TestCurrentTurnWorkReceiptSurvivesAcknowledgedControlFloodAndRestart(t *testing.T) {
	temp := t.TempDir()
	relay := journalTestOpen(t, temp, session, "new")
	submitRelay(relay, "watched-turn", prompt("start background work"))
	journalTestClaim(t, relay)
	process := core.ProcessIdentity{Pid: 4242, Start: "same-process"}
	journalTestComplete(t, relay, "watched-turn", core.RelayCommandOutcomePrompt{
		StopReason: "end_turn",
		WorkFacts: &core.WorkFacts{
			ObservedAtMs: 77,
			Processes: core.ObservedKnown(core.ProcessFacts{
				Running:      1,
				Shown:        []core.RunningProcess{},
				Omitted:      1,
				Identities:   []core.ProcessIdentity{process},
				Unattributed: 0,
			}),
			Worktree: core.ObservedUnavailable[core.WorktreeFacts]("not inspected"),
		},
	})
	withoutRelayCommitVerify(relay.db, func() {
		for index := 0; index <= core.RelayRetryIDRetention; index++ {
			submitRelay(relay, fmt.Sprintf("work-notice-%d", index), core.RelayCommandRecordNotice{Text: "later notice"})
		}
	})
	through := relay.LatestOrdinal()
	acknowledgeRelay(relay, "ack-work-notices", through)
	rtNoErr(relay.flushForCleanShutdown())
	if _, found := relay.snapshot.HandledCommands["work-notice-0"]; found {
		t.Fatal("the oldest notice receipt should have been pruned")
	}

	relay.Shutdown()
	relay = journalTestOpen(t, temp, session, "new")
	_, identities, _ := relay.watchedWork()
	if !reflect.DeepEqual(identities, []core.ProcessIdentity{process}) {
		t.Fatalf("watched processes = %+v", identities)
	}
}

// journalTestSnapshotValue is serde_json::to_value of a fresh snapshot, as an
// order-preserving JSON object.
func journalTestSnapshotValue(t *testing.T) jsonvalue.Object {
	t.Helper()
	fresh := core.NewRelaySnapshot(session)
	var value jsonvalue.Object
	if err := json.Unmarshal([]byte(journalTestJSON(t, fresh)), &value); err != nil {
		t.Fatal(err)
	}
	return value
}

func TestRevision16SnapshotAndJournalReplayLegacyMailboxText(t *testing.T) {
	snapshotRoot := t.TempDir()
	snapshot := journalTestSnapshotValue(t)
	snapshot.Set("format_version", json.Number("16"))
	snapshot.Set("pending_mailbox_events", []any{jsonvalue.ObjectOf(map[string]any{
		"key":           "legacy:snapshot",
		"source":        "github",
		"wake":          false,
		"text":          "event from revision-16 snapshot",
		"created_at_ms": json.Number("10"),
	})})
	journalTestWriteFile(t, filepath.Join(snapshotRoot, core.RelayStateFile), []byte(journalTestJSON(t, snapshot)))
	snapshotRelay := journalTestOpen(t, snapshotRoot, session, "test")
	if snapshotRelay.snapshot.FormatVersion != core.RelayStateVersion {
		t.Fatalf("format version %d", snapshotRelay.snapshot.FormatVersion)
	}
	if body, ok := snapshotRelay.snapshot.PendingMailboxEvents[0].Body.(core.MailboxEventBodyPlainText); !ok ||
		body.Text != "event from revision-16 snapshot" {
		t.Fatalf("snapshot mailbox body = %#v", snapshotRelay.snapshot.PendingMailboxEvents[0].Body)
	}

	// The revision-16 wire shapes, written by hand as serde wrote them.
	legacyEvent := `{"key":"legacy:journal","source":"github","wake":false,"text":"event from revision-16 journal","created_at_ms":20}`
	observation := `{"type":"command_queued","data":{"command_id":"legacy-journal-command","command":{"type":"deliver_mailbox_event","data":{"event":` +
		legacyEvent + `}},"created_at_ms":20}}`
	payload := `{"ordinal":1,"recorded_at_ms":20,"command_id":"legacy-journal-command","observation":` + observation + `}`

	journalRoot := t.TempDir()
	journal, active := journalTestPath(journalRoot)
	if err := os.MkdirAll(journal, 0o755); err != nil {
		t.Fatal(err)
	}
	revision16 := journalTestSnapshotValue(t)
	revision16.Set("format_version", json.Number("16"))
	journalTestWriteFile(t, filepath.Join(journalRoot, core.RelayStateFile), []byte(journalTestJSON(t, revision16)))

	digest := sha256.New()
	digest.Write(core.RelayEventDigestDomainV2)
	digest.Write([]byte(payload))
	record := `{"format":2,"ordinal":1,"digest":"` + core.LowerHex(digest.Sum(nil)) +
		`","recorded_at_ms":20,"command_id":"legacy-journal-command","observation":` + observation + "}"
	journalTestWriteFile(t, active, []byte(record+"\n"))

	journalRelay := journalTestOpen(t, journalRoot, session, "test")
	if journalRelay.LatestOrdinal() < 1 {
		t.Fatalf("latest ordinal %d", journalRelay.LatestOrdinal())
	}
	if journalRelay.snapshot.FormatVersion != core.RelayStateVersion {
		t.Fatalf("format version %d", journalRelay.snapshot.FormatVersion)
	}
	if !slices.ContainsFunc(journalRelay.snapshot.PendingMailboxEvents, func(event core.MailboxEvent) bool {
		body, ok := event.Body.(core.MailboxEventBodyPlainText)
		return event.Key == "legacy:journal" && ok && body.Text == "event from revision-16 journal"
	}) {
		t.Fatalf("pending mailbox events = %+v", journalRelay.snapshot.PendingMailboxEvents)
	}
}

// A relay that dies mid-turn keeps every chunk it acknowledged, and the relay
// that reopens recovers its committed frontier.
// Hard-won: ce467bc6f: restoring tails closed an open reply and lost its prefix on the next chunk.
func TestARelayThatDiesMidStreamRecoversItsUnpersistedChunks(t *testing.T) {
	temp := t.TempDir()
	relay := journalTestOpen(t, temp, session, "1.0.0")
	// The prompt stays promoted but unclaimed, so recovery has no in-flight
	// ACP command to interrupt and the frontier is exactly what was
	// journaled.
	submitRelay(relay, "interrupted-prompt", prompt("stream"))
	for index := range 8 {
		journalTestSessionUpdate(t, relay, journalTestTextChunk(fmt.Sprintf("chunk %d", index)))
	}
	rtNoErr(relay.flushPendingTextChunk())
	frontier := relay.LatestOrdinal()
	digest := relay.LatestDigest()
	// No teardown: the process is gone before anything else is written.
	relay.Shutdown()

	reopened := journalTestOpen(t, temp, session, "1.0.0")
	if reopened.LatestOrdinal() != frontier || reopened.LatestDigest() != digest {
		t.Fatalf("reopened at %d, want %d", reopened.LatestOrdinal(), frontier)
	}
	if events := journalTestEventsAfter(t, reopened, 0, core.RelayEventGenesisDigest); uint64(len(events)) != frontier {
		t.Fatalf("%d events retained, want %d", len(events), frontier)
	}
	journalTestSessionUpdate(t, reopened, journalTestTextChunk("chunk 8"))
	rtNoErr(reopened.flushPendingTextChunk())
	facts := core.ActivityFacts{}
	evidence := reopened.TurnContext().Evidence(core.HarnessKindCodex, core.TurnPhaseRunning, &facts, 0)
	var expected strings.Builder
	for index := range 9 {
		fmt.Fprintf(&expected, "chunk %d", index)
	}
	if evidence.AssistantTextTail != expected.String() {
		t.Fatalf("assistant tail = %q", evidence.AssistantTextTail)
	}
}

// A catch-up acknowledgement wrote relay-state.json twice: once for the ACK,
// then again for a collection that had nothing to collect.
func TestAnAcknowledgementWithNothingToCollectDoesNotRewriteTheSnapshot(t *testing.T) {
	temp := t.TempDir()
	relay := journalTestOpen(t, temp, session, "1.0.0")
	// Pin retained history at a verified checkpoint and let the collection
	// that follows it finish.
	ready := readyCheckpoint(relay, "catch-up-barrier")
	acknowledgeRelay(relay, "ack-catch-up-barrier", ready.Ordinal)
	submitRelay(relay, "complete-catch-up", core.RelayCommandCompleteCheckpoint{BarrierCommandID: "catch-up-barrier"})
	journalTestWarning(t, relay, "streamed past the floor")
	through := relay.LatestOrdinal()
	acknowledgeRelay(relay, "ack-catch-up", through)

	// From here any snapshot write fails, so a redundant one is visible.
	relay.injectCommitWriteFault()
	repeated := acknowledgeRelay(relay, "ack-catch-up-again", through)
	if acknowledged, ok := journalTestAcknowledged(repeated.Body); !ok || acknowledged.ThroughOrdinal != through {
		t.Fatalf("history collection rewrote an unchanged snapshot: %#v", repeated.Body)
	}
}

func TestRestartFinishesADurablyAcceptedQueueRemoval(t *testing.T) {
	temp := t.TempDir()
	relay := journalTestOpen(t, temp, session, "1.0.0")
	submitRelay(relay, "active-prompt", prompt("active"))
	submitRelay(relay, "queued-prompt", prompt("remove me"))
	journalTestAppend(t, relay, "remove-after-crash", core.RelayObservationCommandQueued{
		CommandID:   "remove-after-crash",
		Command:     core.RelayCommandRemoveQueuedPrompt{QueuedCommandID: "queued-prompt"},
		CreatedAtMs: core.EpochMillis(),
	})

	relay.Shutdown()
	relay = journalTestOpen(t, temp, session, "1.0.0")
	if queued := relay.OperationalState().QueuedPrompts; len(queued) != 0 {
		t.Fatalf("queued prompts = %+v", queued)
	}
	if !journalTestAnyEvent(relay, func(observation core.RelayObservation) bool {
		completed, ok := observation.(core.RelayObservationCommandCompleted)
		if !ok || completed.CommandID != "remove-after-crash" {
			return false
		}
		changed, ok := completed.Outcome.(core.RelayCommandOutcomeQueueChanged)
		return ok && slices.Equal(changed.RemovedCommandIds, []string{"queued-prompt"})
	}) {
		t.Fatal("the queue removal was not finished")
	}
}

func TestRestartFinishesADurablyAcceptedQueueClear(t *testing.T) {
	temp := t.TempDir()
	relay := journalTestOpen(t, temp, session, "1.0.0")
	submitRelay(relay, "active-prompt", prompt("active"))
	submitRelay(relay, "queued-one", prompt("one"))
	submitRelay(relay, "queued-two", prompt("two"))
	journalTestAppend(t, relay, "clear-after-crash", core.RelayObservationCommandQueued{
		CommandID:   "clear-after-crash",
		Command:     core.RelayCommandClearQueuedPrompts{},
		CreatedAtMs: core.EpochMillis(),
	})

	relay.Shutdown()
	relay = journalTestOpen(t, temp, session, "1.0.0")
	if queued := relay.OperationalState().QueuedPrompts; len(queued) != 0 {
		t.Fatalf("queued prompts = %+v", queued)
	}
	if !journalTestAnyEvent(relay, func(observation core.RelayObservation) bool {
		completed, ok := observation.(core.RelayObservationCommandCompleted)
		if !ok || completed.CommandID != "clear-after-crash" {
			return false
		}
		changed, ok := completed.Outcome.(core.RelayCommandOutcomeQueueChanged)
		return ok && slices.Equal(changed.RemovedCommandIds, []string{"queued-one", "queued-two"})
	}) {
		t.Fatal("the queue clear was not finished")
	}
}

func TestRestartFinishesCheckpointCompletionBeforeReleasingOwnerlessBarriers(t *testing.T) {
	temp := t.TempDir()
	relay := journalTestOpen(t, temp, session, "1.0.0")
	ready := readyCheckpoint(relay, "barrier-command")
	journalTestAppend(t, relay, "complete-after-crash", core.RelayObservationCommandQueued{
		CommandID:   "complete-after-crash",
		Command:     core.RelayCommandCompleteCheckpoint{BarrierCommandID: "barrier-command"},
		CreatedAtMs: core.EpochMillis(),
	})

	relay.Shutdown()
	relay = journalTestOpen(t, temp, session, "1.0.0")
	if relay.snapshot.RecoveryFloorOrdinal != ready.Ordinal {
		t.Fatalf("recovery floor %d, want %d", relay.snapshot.RecoveryFloorOrdinal, ready.Ordinal)
	}
	if relay.snapshot.CheckpointBarrier != nil {
		t.Fatalf("checkpoint barrier %q survived", *relay.snapshot.CheckpointBarrier)
	}
	if journalTestAnyEvent(relay, func(observation core.RelayObservation) bool {
		interrupted, ok := observation.(core.RelayObservationCommandInterrupted)
		return ok && interrupted.CommandID == "barrier-command"
	}) {
		t.Fatal("the completed barrier was interrupted")
	}
}

func TestRestartInterruptsOwnerlessCheckpointButPreservesAcceptedClose(t *testing.T) {
	temp := t.TempDir()
	relay := journalTestOpen(t, temp, session, "1.0.0")
	expected := readyCheckpoint(relay, "close-barrier")
	submitRelay(relay, "accepted-close", core.RelayCommandClose{BarrierCommandID: "close-barrier", Expected: expected})

	relay.Shutdown()
	relay = journalTestOpen(t, temp, session, "1.0.0")
	if !journalTestAnyEvent(relay, func(observation core.RelayObservation) bool {
		interrupted, ok := observation.(core.RelayObservationCommandInterrupted)
		return ok && interrupted.CommandID == "close-barrier" &&
			interrupted.Command == core.RelayCommandKindBeginCheckpoint &&
			interrupted.Reason != nil && *interrupted.Reason == core.OutcomeReasonOwnerLostOnRestart
	}) {
		t.Fatal("the ownerless barrier was not interrupted")
	}
	if execution := relay.OperationalState().Execution; execution != core.RelayExecutionStateClosing {
		t.Fatalf("execution = %v", execution)
	}
	claimed := journalTestClaim(t, relay)
	if len(claimed) != 1 || claimed[0].CommandID != "accepted-close" {
		t.Fatalf("claimed = %+v", claimed)
	}
	if _, closing := claimed[0].Command.(core.RelayCommandClose); !closing {
		t.Fatalf("claimed command = %#v", claimed[0].Command)
	}

	// Crash again after claiming the close. Check storage before another
	// claim can mask a retry restored only in memory.
	relay.Shutdown()
	relay = journalTestOpen(t, temp, session, "1.0.0")
	stored := rtMust(relayDBLoadSnapshot(relay.db.conn))
	rtEqual(t, stored.Dispatches["accepted-close"].State, core.RelayDispatchStatePending)
	rtEqual(t, journalTestClaim(t, relay), claimed)
}

func TestRestartInterruptsPendingBarrierBeforeEarlierInFlightPrompt(t *testing.T) {
	root := t.TempDir()
	relay := journalTestOpen(t, root, session, "test")
	submitRelay(relay, "active-prompt", prompt("working"))
	rtEqual(t, len(journalTestClaim(t, relay)), 1)
	submitRelay(relay, "waiting-barrier", core.RelayCommandBeginCheckpoint{})
	relay.Shutdown()

	relay = journalTestOpen(t, root, session, "test")
	type interruption struct {
		id     string
		reason core.OutcomeReason
	}
	var interrupted []interruption
	for _, event := range retainedEvents(relay) {
		if obs, ok := event.Observation.(core.RelayObservationCommandInterrupted); ok {
			if obs.Reason == nil {
				t.Fatalf("missing interruption reason for %s", obs.CommandID)
			}
			interrupted = append(interrupted, interruption{obs.CommandID, *obs.Reason})
		}
	}
	rtEqual(t, interrupted, []interruption{
		{"waiting-barrier", core.OutcomeReasonOwnerLostOnRestart},
		{"active-prompt", core.OutcomeReasonWorkerRestarted},
	})
}

func TestRestartCompletesOnlyTheRunningShellAsInterrupted(t *testing.T) {
	root := t.TempDir()
	relay := journalTestOpen(t, root, session, "test")
	submitRelay(relay, "running-shell", core.RelayCommandRunUserShell{Command: "printf once"})
	rtEqual(t, len(rtMust(relay.ClaimPendingUserShellCommandsUpTo(1))), 1)
	submitRelay(relay, "pending-shell", core.RelayCommandRunUserShell{Command: "printf next"})
	relay.Shutdown()

	relay = journalTestOpen(t, root, session, "test")
	outcome, ok := relay.snapshot.HandledCommands["running-shell"].Outcome.(core.RelayCommandOutcomeUserShell)
	if !ok || outcome.Result.Status != core.UserShellStatusInterrupted || outcome.Result.Command != "printf once" || outcome.Result.Error == nil {
		t.Fatalf("interrupted shell result = %#v", outcome)
	}
	claimed := rtMust(relay.ClaimPendingUserShellCommandsUpTo(2))
	rtEqual(t, len(claimed), 1)
	rtEqual(t, claimed[0].CommandID, "pending-shell")
}

func TestRelayCommandSubmissionIsIdempotentAcrossRestart(t *testing.T) {
	temp := t.TempDir()
	first := journalTestOpen(t, temp, session, "1.0.0")
	firstOrdinal := submitRelay(first, "stable-command", prompt("once"))
	first.Shutdown()
	relay := journalTestOpen(t, temp, session, "1.0.0")
	if repeated := submitRelay(relay, "stable-command", prompt("once")); repeated != firstOrdinal {
		t.Fatalf("repeated submit accepted at %d, want %d", repeated, firstOrdinal)
	}
	queued := 0
	for _, event := range retainedEvents(relay) {
		if observed, ok := event.Observation.(core.RelayObservationCommandQueued); ok && observed.CommandID == "stable-command" {
			queued++
		}
	}
	if queued != 1 {
		t.Fatalf("stable-command queued %d times", queued)
	}

	response := relay.Handle(relayRequest("request-conflict", core.RelayRequestSubmit{
		CommandID: "stable-command",
		Command:   prompt("different"),
	}))
	if !journalTestErrorCode(response.Body, core.RelayErrorCodeInvalidRequest) {
		t.Fatalf("conflicting submit = %#v", response.Body)
	}
}

func TestCommandIdempotencySurvivesAckUntilCheckpointCoversTerminalEvent(t *testing.T) {
	temp := t.TempDir()
	relay := journalTestOpen(t, temp, session, "1.0.0")
	accepted := submitRelay(relay, "checkpointed-command", prompt("once"))
	if claimed := journalTestClaim(t, relay); claimed[0].CommandID != "checkpointed-command" {
		t.Fatalf("claimed %s", claimed[0].CommandID)
	}
	journalTestComplete(t, relay, "checkpointed-command", journalTestEndTurn())
	terminal := relay.LatestOrdinal()
	attachRelay(relay, "attach-idempotency", 0)
	acknowledgeRelay(relay, "ack-idempotency", terminal)
	if repeated := submitRelay(relay, "checkpointed-command", prompt("once")); repeated != accepted {
		t.Fatalf("ACK must not prune the stable command ID: %d != %d", repeated, accepted)
	}

	coverWithCheckpoint(relay, "idempotency-barrier")
	if repeated := submitRelay(relay, "checkpointed-command", prompt("once")); repeated != accepted {
		t.Fatalf("a checkpoint alone must not forget a recent command ID: %d != %d", repeated, accepted)
	}
}

// completePrompt submits, dispatches and finishes one prompt, returning its
// acceptance ordinal.
func completePrompt(relay *DurableRelay, commandID string) uint64 {
	accepted := submitRelay(relay, commandID, prompt(commandID))
	claimed, err := relay.ClaimPendingCommands(true)
	if err != nil {
		panic(err)
	}
	if claimed[0].CommandID != commandID {
		panic(fmt.Sprintf("claimed %s, expected %s", claimed[0].CommandID, commandID))
	}
	if _, err := relay.RecordCommandCompleted(commandID, journalTestEndTurn()); err != nil {
		panic(err)
	}
	return accepted
}

// coverWithCheckpoint acknowledges everything and completes a checkpoint that
// covers it, which is what lets journal collection prune below the new
// frontier.
func coverWithCheckpoint(relay *DurableRelay, barrier string) {
	latest := relay.LatestOrdinal()
	attachRelay(relay, "attach-"+barrier, 0)
	acknowledgeRelay(relay, "ack-"+barrier, latest)
	ready := readyCheckpoint(relay, barrier)
	acknowledgeRelay(relay, "ack-ready-"+barrier, ready.Ordinal)
	submitRelay(relay, "complete-"+barrier, core.RelayCommandCompleteCheckpoint{BarrierCommandID: barrier})
}

// Hard-won: 50a0277d2: retained terminal bodies exceeded the worker snapshot budget.
func TestOnlyTheNewestTerminalCommandIDsSurviveCollection(t *testing.T) {
	temp := t.TempDir()
	relay := journalTestOpen(t, temp, session, "1.0.0")
	oldest := completePrompt(relay, "oldest-command")
	second := completePrompt(relay, "second-command")
	withoutRelayCommitVerify(relay.db, func() {
		for n := range retainedTerminalCommands - 1 {
			commandID := fmt.Sprintf("filler-command-%d", n)
			submitRelay(relay, commandID, prompt(strings.Repeat("x", 25*1024)))
			journalTestClaim(t, relay)
			journalTestComplete(t, relay, commandID, journalTestEndTurn())
		}
	})
	coverWithCheckpoint(relay, "ring-barrier")
	if _, found := relay.snapshot.HandledCommands["oldest-command"]; found {
		t.Fatal("the oldest terminal ID beyond the retained count is pruned")
	}
	if repeated := submitRelay(relay, "second-command", prompt("second-command")); repeated != second {
		t.Fatalf("the newest retained IDs still answer a retry with the original acceptance: %d != %d", repeated, second)
	}
	statePath := filepath.Join(temp, core.RelayStateFile)
	if size := journalTestFileSize(t, statePath); size >= 1024*1024 {
		t.Fatalf("512 retained receipts must stay far below the snapshot budget: %d bytes", size)
	}

	relay.Shutdown()
	relay = journalTestOpen(t, temp, session, "1.0.0")
	retainedID := fmt.Sprintf("filler-command-%d", retainedTerminalCommands-2)
	accepted := relay.snapshot.HandledCommands[retainedID].AcceptedOrdinal
	before := relay.LatestOrdinal()
	if repeated := submitRelay(relay, retainedID, prompt(strings.Repeat("x", 25*1024))); repeated != accepted {
		t.Fatalf("retained retry accepted at %d, want %d", repeated, accepted)
	}
	if relay.LatestOrdinal() != before {
		t.Fatal("a retained retry must append no work")
	}
	if claimed := journalTestClaim(t, relay); len(claimed) != 0 {
		t.Fatalf("claimed %+v", claimed)
	}
	if _, protocolError, err := relay.submitCommand(retainedID, prompt("different body")); err != nil || protocolError == nil {
		t.Fatalf("a different body under a retained id must be refused: %v %v", protocolError, err)
	}
	if renewed := submitRelay(relay, "oldest-command", prompt("oldest-command")); renewed <= oldest {
		t.Fatalf("a pruned ID is a new command again: %d <= %d", renewed, oldest)
	}
}

func TestRestartRedispatchesAPromotedConfigurationChange(t *testing.T) {
	temp := t.TempDir()
	relay := journalTestOpen(t, temp, session, "1.0.0")
	submitRelay(relay, "config-command", setConfig("model", "sonnet"))
	// The change was started but never handed to ACP.
	if queued := queuedCommandIDs(relay); len(queued) != 0 {
		t.Fatalf("queued = %v", queued)
	}

	relay.Shutdown()
	relay = journalTestOpen(t, temp, session, "1.0.0")
	claimed := journalTestClaim(t, relay)
	if len(claimed) != 1 || claimed[0].CommandID != "config-command" {
		t.Fatalf("claimed = %+v", claimed)
	}
	if _, setsConfig := claimed[0].Command.(core.RelayCommandSetConfig); !setsConfig {
		t.Fatalf("claimed command = %#v", claimed[0].Command)
	}
}

func TestRestartAdoptsAConfigAcceptedOutsideTheDurableQueue(t *testing.T) {
	temp := t.TempDir()
	relay := journalTestOpen(t, temp, session, "1.0.0")
	// The prompt is started but never handed to ACP, so restarting keeps it
	// active instead of interrupting it.
	submitRelay(relay, "active-prompt", prompt("running"))
	submitRelay(relay, "config-queued", setConfig("model", "sonnet"))

	exportLegacyRoot(relay)

	// Rewrite the durable snapshot the way an older relay wrote it: the
	// configuration change is accepted, but not in the command queue.
	statePath := filepath.Join(temp, core.RelayStateFile)
	var state jsonvalue.Object
	if err := json.Unmarshal(journalTestReadFile(t, statePath), &state); err != nil {
		t.Fatal(err)
	}
	queuedValue, _ := state.Get("queued_prompts")
	var kept []any
	for _, queued := range queuedValue.([]any) {
		if id, _ := queued.(jsonvalue.Object).Get("command_id"); id != "config-queued" {
			kept = append(kept, queued)
		}
	}
	if kept == nil {
		kept = []any{}
	}
	state.Set("queued_prompts", kept)
	journalTestWriteFile(t, statePath, []byte(journalTestJSON(t, state)))

	relay.Shutdown()
	relay = journalTestOpen(t, temp, session, "1.0.0")
	if queued := queuedCommandIDs(relay); !slices.Equal(queued, []string{"config-queued"}) {
		t.Fatalf("queued = %v", queued)
	}
	if claimed := journalTestClaim(t, relay); claimed[0].CommandID != "active-prompt" {
		t.Fatalf("claimed %s", claimed[0].CommandID)
	}
	finishPrompt(relay, "active-prompt")
	if claimed := journalTestClaim(t, relay); claimed[0].CommandID != "config-queued" {
		t.Fatalf("claimed %s", claimed[0].CommandID)
	}
}

func TestAcknowledgementGarbageCollectsWithoutACheckpoint(t *testing.T) {
	temp := t.TempDir()
	relay := journalTestOpen(t, temp, session, "1.0.0")
	journalTestWarning(t, relay, "remember me")
	attach := attachRelay(relay, "attach-1", 0)
	ok, _ := attach.Body.(core.RelayResponseBodyOk)
	if attached, isAttached := ok.Payload.(core.RelayResponsePayloadAttached); !isAttached ||
		attached.ThroughOrdinal != 1 || len(attached.Events) != 1 {
		t.Fatalf("attach = %#v", attach.Body)
	}
	acknowledged := acknowledgeRelay(relay, "ack-1", 1)
	if payload, isAcknowledged := journalTestAcknowledged(acknowledged.Body); !isAcknowledged || payload.ThroughOrdinal != 1 {
		t.Fatalf("acknowledge = %#v", acknowledged.Body)
	}
	if retained := retainedEvents(relay); len(retained) != 0 {
		t.Fatalf("ACK is the durable journal retention boundary: %d events retained", len(retained))
	}

	ready := readyCheckpoint(relay, "gc-barrier")
	acknowledgeRelay(relay, "ack-checkpoint", ready.Ordinal)
	submitRelay(relay, "complete-checkpoint", core.RelayCommandCompleteCheckpoint{BarrierCommandID: "gc-barrier"})
	for _, event := range retainedEvents(relay) {
		if event.Ordinal <= ready.Ordinal {
			t.Fatalf("event %d below the checkpoint %d is retained", event.Ordinal, ready.Ordinal)
		}
	}

	relay.Shutdown()
	relay = journalTestOpen(t, temp, session, "1.0.0")
	stale := attachRelay(relay, "attach-stale", 0)
	failed, isError := journalTestProtocolError(stale.Body)
	detail, desynchronized := failed.Detail.(core.RelayErrorDetailDesynchronized)
	if !isError || failed.Code != core.RelayErrorCodeDesynchronized || !desynchronized ||
		detail.EarliestAvailable != ready.Ordinal {
		t.Fatalf("stale attach = %#v", stale.Body)
	}
	if detail.UnreadableHistory {
		t.Fatalf("ordinary desynchronization must not flag unreadable_history: %#v", detail)
	}
}

func TestFailedGCPersistenceKeepsCommandIdempotencyInMemory(t *testing.T) {
	temp := t.TempDir()
	relay := journalTestOpen(t, temp, session, "1.0.0")
	accepted := completePrompt(relay, "keep-idempotent")
	// Enough newer terminal commands that this one is due for pruning.
	withoutRelayCommitVerify(relay.db, func() {
		for n := range retainedTerminalCommands {
			completePrompt(relay, fmt.Sprintf("newer-command-%d", n))
		}
	})
	terminal := relay.LatestOrdinal()
	digest := relay.LatestDigest()
	relay.snapshot.AcknowledgedThrough = terminal
	relay.snapshot.AcknowledgedDigest = digest
	relay.snapshot.RecoveryFloorOrdinal = terminal
	relay.snapshot.RecoveryFloorDigest = digest
	relay.acknowledgementGCPending = true

	relay.injectCommitWriteFault()
	err := relay.garbageCollectRelayHistory()
	if err == nil || err.Error() == "" {
		t.Fatalf("collection error = %v", err)
	}
	if _, found := relay.snapshot.HandledCommands["keep-idempotent"]; !found {
		t.Fatal("a failed write forgot the command ID")
	}
	if repeated := submitRelay(relay, "keep-idempotent", prompt("keep-idempotent")); repeated != accepted {
		t.Fatalf("retry accepted at %d, want %d", repeated, accepted)
	}
}

func TestRetryResumesARelayLocalCommandAfterSnapshotPersistenceFailure(t *testing.T) {
	temp := t.TempDir()
	relay := journalTestOpen(t, temp, session, "1.0.0")
	relay.injectCommitWriteFault()
	command := core.RelayCommandClearQueuedPrompts{}

	failed := relay.Handle(relayRequest("first-local-attempt", core.RelayRequestSubmit{
		CommandID: "retry-local",
		Command:   command,
	}))
	if !journalTestErrorCode(failed.Body, core.RelayErrorCodeInternal) {
		t.Fatalf("first attempt = %#v", failed.Body)
	}
	if _, found := relay.snapshot.Dispatches["retry-local"]; found {
		t.Fatal("the failed attempt left a dispatch")
	}
	if _, found := relay.snapshot.HandledCommands["retry-local"]; found {
		t.Fatal("the failed attempt left a receipt")
	}

	retried := relay.Handle(relayRequest("retry-local-attempt", core.RelayRequestSubmit{
		CommandID: "retry-local",
		Command:   command,
	}))
	ok, _ := retried.Body.(core.RelayResponseBodyOk)
	if _, accepted := ok.Payload.(core.RelayResponsePayloadAccepted); !accepted {
		t.Fatalf("retry = %#v", retried.Body)
	}
	if _, found := relay.snapshot.Dispatches["retry-local"]; found {
		t.Fatal("the finished local command still has a dispatch")
	}
	if relay.snapshot.HandledCommands["retry-local"].TerminalOrdinal == nil {
		t.Fatal("the local command has no terminal ordinal")
	}
}

func TestFailedAckPersistenceDoesNotAdvanceDurableCursor(t *testing.T) {
	temp := t.TempDir()
	relay := journalTestOpen(t, temp, session, "1.0.0")
	journalTestWarning(t, relay, "retain until durable")
	through := relay.LatestOrdinal()
	acknowledgeRelay(relay, "deferred-ack", through)
	relay.injectCommitWriteFault()
	if relay.flushForCleanShutdown() == nil {
		t.Fatal("the flush must fail while the snapshot cannot be written")
	}
	if relay.durableAcknowledgedThrough != 0 {
		t.Fatalf("durable acknowledgement = %d", relay.durableAcknowledgedThrough)
	}
	if len(relay.hotEvents) != 1 {
		t.Fatalf("%d hot events", len(relay.hotEvents))
	}
	acknowledgeRelay(relay, "retry-ack", through)
	rtNoErr(relay.flushForCleanShutdown())
	if relay.durableAcknowledgedThrough != through {
		t.Fatalf("durable acknowledgement = %d, want %d", relay.durableAcknowledgedThrough, through)
	}
	if count := relay.retainedEventBodyCount(); count != 0 {
		t.Fatalf("%d hot events retained", count)
	}
}

func TestFailedClaimPersistenceLeavesTheCommandClaimable(t *testing.T) {
	temp := t.TempDir()
	relay := journalTestOpen(t, temp, session, "1.0.0")
	submitRelay(relay, "claim-retry", prompt("run once"))
	if state := relay.snapshot.Dispatches["claim-retry"].State; state != core.RelayDispatchStatePending {
		t.Fatalf("dispatch state = %v", state)
	}
	relay.injectCommitWriteFault()

	if _, err := relay.ClaimPendingCommands(true); err == nil {
		t.Fatal("claim succeeded without a durable snapshot")
	}
	if state := relay.snapshot.Dispatches["claim-retry"].State; state != core.RelayDispatchStatePending {
		t.Fatalf("dispatch state after the failed claim = %v", state)
	}

	claimed := journalTestClaim(t, relay)
	if len(claimed) != 1 || claimed[0].CommandID != "claim-retry" {
		t.Fatalf("claimed = %+v", claimed)
	}
	if state := relay.snapshot.Dispatches["claim-retry"].State; state != core.RelayDispatchStateInFlight {
		t.Fatalf("dispatch state after the claim = %v", state)
	}
}

// A relay that truncated an event must still be able to reopen the journal
// it wrote — the readback path bounds lines by the same budget.
// Hard-won: be7c009d: an oversized ACP observation previously made append fatal to the live worker.
func TestATruncatedEventCanBeReadBackAfterReopening(t *testing.T) {
	temp := t.TempDir()
	relay := journalTestOpen(t, temp, session, "1.0.0")
	journalTestSessionUpdate(t, relay, journalTestTextChunk(strings.Repeat("y", 3*1024*1024)))

	relay.Shutdown()
	if reopened := journalTestOpen(t, temp, session, "1.0.0"); reopened.LatestOrdinal() != 1 {
		t.Fatalf("latest ordinal %d", reopened.LatestOrdinal())
	}
}

func TestLargeRelayHistoryStaysDiskBackedAndReplaysAcrossPages(t *testing.T) {
	const eventCount = 80
	const messageBytes = 64 * 1024

	temp := t.TempDir()
	relay := journalTestOpen(t, temp, session, "1.0.0")
	for index := range eventCount {
		journalTestWarning(t, relay, fmt.Sprintf("%04d:%s", index, strings.Repeat("x", messageBytes)))
	}
	if count := relay.retainedEventBodyCount(); count != core.RelayHotEventCapacity {
		t.Fatalf("%d hot events", count)
	}
	expectedLatest := relay.LatestOrdinal()
	expectedDigest := relay.LatestDigest()
	relay.Shutdown()

	relay.Shutdown()
	relay = journalTestOpen(t, temp, session, "1.0.0")
	if relay.LatestOrdinal() != expectedLatest || relay.LatestDigest() != expectedDigest {
		t.Fatalf("reopened at %d", relay.LatestOrdinal())
	}
	if count := relay.retainedEventBodyCount(); count != core.RelayHotEventCapacity {
		t.Fatalf("%d hot events after reopening", count)
	}

	cursor := core.RelayCursor{Ordinal: 0, Digest: core.RelayEventGenesisDigest}
	replayed, pages := 0, 0
	for cursor.Ordinal < expectedLatest {
		response := relay.Handle(relayRequest(fmt.Sprintf("paged-replay-%d", pages), core.RelayRequestAttach{
			AfterOrdinal: cursor.Ordinal,
			AfterDigest:  cursor.Digest,
		}))
		ok, _ := response.Body.(core.RelayResponseBodyOk)
		attached, isAttached := ok.Payload.(core.RelayResponsePayloadAttached)
		if !isAttached {
			t.Fatalf("disk-backed replay failed: %#v", response.Body)
		}
		if len(attached.Events) == 0 {
			t.Fatal("an attach page was empty")
		}
		for _, event := range attached.Events {
			if err := core.ValidateRelayEvent(cursor.Ordinal, cursor.Digest, &event); err != nil {
				t.Fatal(err)
			}
			cursor.Ordinal = event.Ordinal
			cursor.Digest = event.Digest
		}
		if cursor.Ordinal != attached.ThroughOrdinal || cursor.Digest != attached.ThroughDigest {
			t.Fatalf("page ended at %d, through %d", cursor.Ordinal, attached.ThroughOrdinal)
		}
		replayed += len(attached.Events)
		pages++
	}
	if replayed != eventCount {
		t.Fatalf("replayed %d events", replayed)
	}
	if pages < 2 {
		t.Fatal("history unexpectedly fit in one replay page")
	}
	if cursor.Digest != expectedDigest {
		t.Fatal("replay ended on the wrong digest")
	}
}

const journalTestFrontierDigest = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

// Hard-won: ce467bc6f: absent restored assessment history erased evidence replayed from the journal.
func TestRestoredRelayContinuesAfterCanonicalEventFrontier(t *testing.T) {
	temp := t.TempDir()
	journalTestWriteFile(t, core.RestoredRelaySeedPath(temp), []byte(`{"event_frontier":41,`+
		`"event_frontier_digest":"`+journalTestFrontierDigest+`",`+
		`"queued_prompts":[{"command_id":"restored-command","content":[{"type":"text","text":"continue offline"}],"queued_at_ms":1234}]}`))

	relay := journalTestOpen(t, temp, session, "1.0.0")
	if relay.LatestOrdinal() != 42 || relay.AcknowledgedThrough() != 41 {
		t.Fatalf("latest %d, acknowledged %d", relay.LatestOrdinal(), relay.AcknowledgedThrough())
	}
	if claimed := journalTestClaim(t, relay); claimed[0].CommandID != "restored-command" {
		t.Fatalf("claimed %s", claimed[0].CommandID)
	}
	if ordinal := journalTestWarning(t, relay, "restored"); ordinal != 43 {
		t.Fatalf("warning recorded at %d", ordinal)
	}

	relay.Shutdown()
	relay = journalTestOpen(t, temp, session, "1.0.0")
	if events := journalTestEventsAfter(t, relay, 41, journalTestFrontierDigest); events[0].Ordinal != 42 {
		t.Fatalf("first event %d", events[0].Ordinal)
	}
	// Hard-won: 7211dfd7b: an unavailable saved prompt became an initialized empty tail.
	relay.Shutdown()
	relay = journalTestOpen(t, temp, session, "recovery-still-queued")
	recovery := relay.snapshot.QueuedPrompts[0].CommandID
	journalTestSessionConfigured(t, relay)
	journalTestClaim(t, relay)
	facts := core.ActivityFacts{}
	if tail := relay.TurnContext().Evidence(core.HarnessKindCodex, core.TurnPhaseRunning, &facts, 0).UserPromptTail; tail != "continue offline" {
		t.Fatalf("user prompt tail = %q", tail)
	}

	journalTestComplete(t, relay, recovery, journalTestEndTurn())
	submitRelay(relay, "post-restore-prompt", prompt("new work after restoration"))
	journalTestClaim(t, relay)
	journalTestSessionUpdate(t, relay, journalTestTextChunk("actual restored-session reply"))
	if relay.snapshot.AssessmentContext != nil {
		t.Fatal("the restored relay has assessment context")
	}
	rtNoErr(relay.flushPendingTextChunk())
	relay.Shutdown()
	relay = journalTestOpen(t, temp, session, "reopened-without-assessment")
	evidence := relay.TurnContext().Evidence(core.HarnessKindCodex, core.TurnPhaseRunning, &facts, 0)
	if evidence.UserPromptTail != "new work after restoration" ||
		evidence.AssistantTextTail != "actual restored-session reply" {
		t.Fatalf("evidence tails = %q / %q", evidence.UserPromptTail, evidence.AssistantTextTail)
	}
}

func TestRestoredRelayRebuildsAQueuedConfigurationChange(t *testing.T) {
	temp := t.TempDir()
	journalTestWriteFile(t, core.RestoredRelaySeedPath(temp), []byte(`{"event_frontier":41,`+
		`"event_frontier_digest":"`+journalTestFrontierDigest+`",`+
		`"queued_prompts":[`+
		`{"command_id":"restored-config","kind":{"set_config":{"key":"model","value":"sonnet"}},"content":[{"type":"text","text":"/model sonnet"}],"queued_at_ms":1234},`+
		`{"command_id":"restored-prompt","content":[{"type":"text","text":"continue offline"}],"queued_at_ms":1235}]}`))

	relay := journalTestOpen(t, temp, session, "1.0.0")
	claimed := journalTestClaim(t, relay)
	if len(claimed) != 1 || claimed[0].CommandID != "restored-config" {
		t.Fatalf("claimed = %+v", claimed)
	}
	if !reflect.DeepEqual(claimed[0].Command, setConfig("model", "sonnet")) {
		t.Fatalf("a restored configuration change must not become a prompt: %#v", claimed[0].Command)
	}

	journalTestComplete(t, relay, "restored-config", core.RelayCommandOutcomeConfigured{})
	if claimed := journalTestClaim(t, relay); claimed[0].CommandID != "restored-prompt" {
		t.Fatalf("claimed %s", claimed[0].CommandID)
	}
}

// Session teardown deletes the worker root while its daemon may still be
// alive. A durable write that recreated the root would leave a snapshot with
// no journal behind it, and no later resume could reopen that.
// Hard-won: 2e7f5ec9: a detached worker recreated a closed session root and broke the next resume.
func TestRelayWritesFailInsteadOfRecreatingADeletedWorkerRoot(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows does not remove a root whose relay.db is open, so teardown cannot delete it under a live relay")
	}
	temp := t.TempDir()
	root := filepath.Join(temp, "worker-root")
	relay := journalTestOpen(t, root, session, "1.0.0")
	journalTestWarning(t, relay, "before teardown")
	through := relay.LatestOrdinal()
	digest := relay.LatestDigest()
	if err := os.RemoveAll(root); err != nil {
		t.Fatal(err)
	}

	acknowledged := relay.Handle(relayRequest("acknowledge-after-teardown", core.RelayRequestAcknowledge{
		ThroughOrdinal: through,
		ThroughDigest:  digest,
	}))
	if _, ok := acknowledged.Body.(core.RelayResponseBodyOk); !ok {
		t.Fatalf("acknowledging only advances the in-memory cursor: %#v", acknowledged.Body)
	}
	if relay.flushForCleanShutdown() == nil {
		t.Fatal("flushing into a removed root must fail")
	}
	if relayPathExists(root) {
		t.Fatal("the snapshot write resurrected the root")
	}

	if _, err := relay.RecordObservation(core.RelayObservationWarning{Message: "after teardown"}); err == nil {
		t.Fatal("a journal append into a removed root succeeded")
	}
	if relayPathExists(root) {
		t.Fatal("the journal append resurrected the root")
	}
}

func TestRestoredRelayRejectsAnInvalidCanonicalFrontier(t *testing.T) {
	for _, seed := range []string{
		// Unparseable frontier.
		`{"event_frontier":"forty-one"}`,
		// Well-formed JSON whose digest is not a relay event digest.
		`{"event_frontier":41,"event_frontier_digest":"nope"}`,
		// A non-genesis frontier claiming the genesis digest.
		`{"event_frontier":41,"event_frontier_digest":"` + core.RelayEventGenesisDigest + `"}`,
	} {
		temp := t.TempDir()
		journalTestWriteFile(t, core.RestoredRelaySeedPath(temp), []byte(seed))
		_, err := openRelay(t, temp, session, "1.0.0")
		if err == nil {
			t.Fatalf("invalid frontier should fail: %s", seed)
		}
		if !strings.Contains(err.Error(), core.RestoredRelaySeedFile) {
			t.Fatalf("%v", err)
		}
		if relayPathExists(filepath.Join(temp, core.RelayStateFile)) {
			t.Fatal("a rejected seed wrote a snapshot")
		}
	}
}

// Hard-won: 50a0277d2: terminal bodies made a worker's own snapshot impossible to reopen.
func TestOversizedLegacyTerminalLedgerOpensAndPersistsCompactly(t *testing.T) {
	temp := t.TempDir()
	snapshot := journalTestSnapshotValue(t)
	command := prompt(strings.Repeat("x", 25*1024))
	commandValue := journalTestValue(t, command)
	handled := journalTestMember(t, snapshot, "handled_commands")
	dispatches := journalTestMember(t, snapshot, "dispatches")
	for index := int64(0); index < 330; index++ {
		id := fmt.Sprintf("legacy-%d", index)
		handled.Set(id, jsonvalue.Object{
			{Key: "command", Value: commandValue},
			{Key: "accepted_ordinal", Value: index*2 + 1},
			{Key: "terminal_ordinal", Value: index*2 + 2},
		})
		dispatches.Set(id, jsonvalue.Object{
			{Key: "command", Value: commandValue},
			{Key: "state", Value: "completed"},
		})
	}
	snapshot.Set("handled_commands", handled)
	snapshot.Set("dispatches", dispatches)
	snapshot.Set("format_version", int64(19))
	for _, field := range []string{"latest_ordinal", "acknowledged_through", "recovery_floor_ordinal"} {
		snapshot.Set(field, int64(660))
	}
	for _, field := range []string{"latest_digest", "acknowledged_digest", "recovery_floor_digest"} {
		snapshot.Set(field, strings.Repeat("a", 64))
	}
	legacy, err := workerRuntimeMarshalPretty(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	if len(legacy) <= 16*1024*1024 {
		t.Fatalf("legacy snapshot is only %d bytes", len(legacy))
	}
	path := filepath.Join(temp, core.RelayStateFile)
	journalTestWriteFile(t, path, legacy)
	relay := journalTestOpen(t, temp, session, "1.0.0")
	if compact := journalTestReadFile(t, path); len(compact) >= 256*1024 {
		t.Fatalf("compacted snapshot is %d bytes", len(compact))
	}
	if len(relay.snapshot.Dispatches) != 0 {
		t.Fatalf("%d dispatches kept", len(relay.snapshot.Dispatches))
	}
	for id, handled := range relay.snapshot.HandledCommands {
		if handled.TerminalIdentity == nil {
			t.Fatalf("receipt %s has no terminal identity", id)
		}
	}
	if accepted := submitRelay(relay, "legacy-329", command); accepted != 659 {
		t.Fatalf("legacy retry accepted at %d", accepted)
	}
	if relay.LatestOrdinal() != 660 {
		t.Fatalf("latest ordinal %d", relay.LatestOrdinal())
	}
	relay.Shutdown()
	journalTestOpen(t, temp, session, "1.0.0").Shutdown()
}

// journalTestValue is serde_json::to_value: value as an order-preserving
// JSON value.
func journalTestValue(t *testing.T, value any) any {
	t.Helper()
	parsed, err := jsonvalue.Parse([]byte(journalTestJSON(t, value)))
	if err != nil {
		t.Fatal(err)
	}
	return parsed
}

// journalTestMember is object[key] as an object, copied so the caller can
// change it and set it back.
func journalTestMember(t *testing.T, object jsonvalue.Object, key string) jsonvalue.Object {
	t.Helper()
	value, ok := object.Get(key)
	if !ok {
		t.Fatalf("no %s member", key)
	}
	member, ok := value.(jsonvalue.Object)
	if !ok {
		t.Fatalf("%s is %T, not an object", key, value)
	}
	return member.Clone()
}

func TestRevision29MigratesLivePayloadsAndLegacyReceiptsThroughReplay(t *testing.T) {
	temp := t.TempDir()
	path := filepath.Join(temp, core.RelayStateFile)
	relay := journalTestOpen(t, temp, session, "test")
	// An otherwise unchanged open still commits the migration.
	exportLegacyRoot(relay)
	var idle jsonvalue.Object
	if err := json.Unmarshal(journalTestReadFile(t, path), &idle); err != nil {
		t.Fatal(err)
	}
	idle.Set("format_version", int64(29))
	journalTestWriteFile(t, path, []byte(journalTestJSON(t, idle)))
	relay.Shutdown()
	relay = journalTestOpen(t, temp, session, "test")
	if version := relay.snapshot.FormatVersion; version != core.RelayStateVersion {
		t.Fatalf("persisted format version %d", version)
	}

	withMeta := func(meta string) core.RelayCommand {
		command := prompt("uncompacted terminal body").(core.RelayCommandPrompt)
		var object jsonvalue.Object
		if err := json.Unmarshal([]byte(meta), &object); err != nil {
			t.Fatal(err)
		}
		command.Prompt[0].Text.Meta = object
		return command
	}
	old := withMeta(`{"z":{"b":2,"a":1},"a":0}`)
	oldOrdinal := submitRelay(relay, "legacy-terminal", old)
	journalTestClaim(t, relay)
	finishPrompt(relay, "legacy-terminal")
	compacted := prompt("compacted terminal body")
	compactedOrdinal := submitRelay(relay, "compact-terminal", compacted)
	journalTestClaim(t, relay)
	finishPrompt(relay, "compact-terminal")

	active := prompt("active payload lives in dispatch")
	activeOrdinal := submitRelay(relay, "active-prompt", active)
	queued := prompt("queued payload lives in dispatch")
	queuedOrdinal := submitRelay(relay, "queued-prompt", queued)
	config := core.RelayCommandSetConfig{Key: "model", Value: "sonnet"}
	configOrdinal := submitRelay(relay, "queued-config", config)
	legacy, ok := journalTestValue(t, relay.snapshot).(jsonvalue.Object)
	if !ok {
		t.Fatal("the snapshot is not an object")
	}
	activePrompt := journalTestMember(t, legacy, "active_prompt")
	if id, _ := activePrompt.Get("command_id"); id != "active-prompt" {
		t.Fatalf("active prompt %v", id)
	}
	legacy.Set("format_version", int64(29))
	// Write the replaced fields literally, using the legacy flattened queue
	// layout.
	activePrompt.Set("prompt", journalTestValue(t, journalTestPromptBlocks(t, active)))
	legacy.Set("active_prompt", activePrompt)
	queuedValue, _ := legacy.Get("queued_prompts")
	queuedPrompts := slices.Clone(queuedValue.([]any))
	head := queuedPrompts[0].(jsonvalue.Object).Clone()
	head.Set("prompt", journalTestValue(t, journalTestPromptBlocks(t, queued)))
	queuedPrompts[0] = head
	next := queuedPrompts[1].(jsonvalue.Object).Clone()
	next.Set("key", "model")
	next.Set("value", "sonnet")
	queuedPrompts[1] = next
	legacy.Set("queued_prompts", queuedPrompts)
	handled := journalTestMember(t, legacy, "handled_commands")
	for _, entry := range []struct {
		id      string
		command core.RelayCommand
	}{
		{"active-prompt", active},
		{"queued-prompt", queued},
		{"queued-config", config},
		{"legacy-terminal", old},
	} {
		receipt := journalTestMember(t, handled, entry.id)
		receipt.Set("command", journalTestValue(t, entry.command))
		handled.Set(entry.id, receipt)
	}
	legacyTerminal := journalTestMember(t, handled, "legacy-terminal")
	legacyTerminal.Delete("terminal_identity")
	handled.Set("legacy-terminal", legacyTerminal)
	legacy.Set("handled_commands", handled)
	// A legacy terminal receipt can have a body even with no dispatch.
	if _, dispatched := journalTestMember(t, legacy, "dispatches").Get("legacy-terminal"); dispatched {
		t.Fatal("the legacy terminal command is still dispatched")
	}
	tailOrdinal := journalTestRecord(t, relay, core.RelayObservationWarning{
		Message: "journal record after the legacy snapshot",
	})
	exportLegacyRoot(relay)
	journalTestWriteFile(t, path, []byte(journalTestJSON(t, legacy)))

	relay.Shutdown()
	relay = journalTestOpen(t, temp, session, "test")
	if relay.LatestOrdinal() != tailOrdinal {
		t.Fatalf("latest ordinal %d, want %d", relay.LatestOrdinal(), tailOrdinal)
	}
	if ids := queuedCommandIDs(relay); !slices.Equal(ids, []string{"queued-prompt", "queued-config"}) {
		t.Fatalf("queued %q", ids)
	}
	var stored jsonvalue.Object
	if err := json.Unmarshal(rtMust(core.SerdeJSON(&relay.snapshot)), &stored); err != nil {
		t.Fatal(err)
	}
	snapshot := relay.snapshot.Clone()
	if snapshot.FormatVersion != core.RelayStateVersion {
		t.Fatalf("format version %d", snapshot.FormatVersion)
	}
	if snapshot.LatestOrdinal != tailOrdinal {
		t.Fatalf("persisted latest ordinal %d, want %d", snapshot.LatestOrdinal, tailOrdinal)
	}
	if snapshot.ActivePrompt == nil || snapshot.ActivePrompt.CommandID != "active-prompt" {
		t.Fatalf("active prompt %+v", snapshot.ActivePrompt)
	}
	if _, kept := journalTestMember(t, stored, "active_prompt").Get("prompt"); kept {
		t.Fatal("the active prompt kept its body")
	}
	storedQueue, _ := stored.Get("queued_prompts")
	storedPrompts := storedQueue.([]any)
	if _, kept := storedPrompts[0].(jsonvalue.Object).Get("prompt"); kept {
		t.Fatal("the queued prompt kept its body")
	}
	for _, key := range []string{"key", "value"} {
		if _, kept := storedPrompts[1].(jsonvalue.Object).Get(key); kept {
			t.Fatalf("the queued configuration change kept its %s", key)
		}
	}
	storedHandled := journalTestMember(t, stored, "handled_commands")
	for _, member := range storedHandled {
		if _, kept := member.Value.(jsonvalue.Object).Get("command"); kept {
			t.Fatalf("receipt %s kept its command", member.Key)
		}
	}
	if len(snapshot.Dispatches) != 3 {
		t.Fatalf("%d dispatches", len(snapshot.Dispatches))
	}
	if !relayCommandEqual(snapshot.Dispatches["active-prompt"].Command, active) {
		t.Fatalf("active dispatch %#v", snapshot.Dispatches["active-prompt"].Command)
	}
	if !relayCommandEqual(snapshot.Dispatches["queued-prompt"].Command, queued) {
		t.Fatalf("queued dispatch %#v", snapshot.Dispatches["queued-prompt"].Command)
	}

	reordered := withMeta(`{"a":0,"z":{"a":1,"b":2}}`)
	for _, retry := range []struct {
		id      string
		command core.RelayCommand
		ordinal uint64
	}{
		{"legacy-terminal", reordered, oldOrdinal},
		{"compact-terminal", compacted, compactedOrdinal},
		{"active-prompt", active, activeOrdinal},
		{"queued-prompt", queued, queuedOrdinal},
		{"queued-config", config, configOrdinal},
	} {
		if accepted := submitRelay(relay, retry.id, retry.command); accepted != retry.ordinal {
			t.Fatalf("%s retry accepted at %d, want %d", retry.id, accepted, retry.ordinal)
		}
	}
	if relay.LatestOrdinal() != tailOrdinal {
		t.Fatalf("latest ordinal %d, want %d", relay.LatestOrdinal(), tailOrdinal)
	}
}

// Hard-won: 1c150431b: a never-delivered request vanished from the recovery prompt.
// Hard-won: 00050db89: caller-owned recovery IDs could prevent every subsequent restart.
// Hard-won: ebb2e9611: a caller-held generation wedged restart recovery.
func TestRestartContinuationRecoveryIsIdempotentAndPreservesNeverDeliveredBlocks(t *testing.T) {
	originalID := strings.Repeat("a", 128)
	for cut := 0; cut <= 2; cut++ {
		temp := t.TempDir()
		relay := journalTestOpen(t, temp, session, "1.0.0")
		originalBlocks := []acpschema.ContentBlock{
			journalTestTextBlock("finish the task"),
			{Kind: acpschema.ContentBlockKindImage, Image: &acpschema.ImageContent{Data: "aW1hZ2U=", MimeType: "image/png"}},
			journalTestTextBlock("Keep the original image and these Unicode instructions: 日本語."),
		}
		submitRelay(relay, originalID, core.RelayCommandPrompt{Prompt: core.DeepClone(originalBlocks)})
		journalTestClaim(t, relay)
		submitRelay(relay, "later-user-input", prompt("next task"))
		occupied := core.RestartContinuationID(originalID)
		occupiedNext := core.RestartContinuationID(occupied)
		for _, id := range []string{occupied, occupiedNext} {
			submitRelay(relay, id, core.RelayCommandNotificationsRead{Through: 0})
		}
		recoveryID := core.RestartContinuationID(occupiedNext)
		if cut == 1 {
			if _, err := relay.RecordCommandInterrupted(originalID, core.OutcomeReasonWorkerRestarted, "worker restarted"); err != nil {
				t.Fatal(err)
			}
		}
		if cut == 2 {
			// The one durable event exists, but cleanup/promotion did not run.
			reason := core.OutcomeReasonWorkerRestarted
			continuation := recoveryID
			journalTestAppend(t, relay, originalID, core.RelayObservationCommandInterrupted{
				ContinuationID: &continuation,
				CommandID:      originalID,
				Command:        core.RelayCommandKindPrompt,
				Reason:         &reason,
				Message:        "worker restarted",
			})
		}
		for range 2 {
			relay.Shutdown()
			relay = journalTestOpen(t, temp, session, "1.0.0")
			before := relay.LatestOrdinal()
			if _, err := relay.RecordCommandInterrupted(originalID, core.OutcomeReasonWorkerRestarted, "repeated recovery"); err != nil {
				t.Fatal(err)
			}
			if relay.LatestOrdinal() != before {
				t.Fatalf("recovery mode %d: a repeated interruption appended an event", cut)
			}
		}
		relay.Shutdown()
		relay = journalTestOpen(t, temp, session, "1.0.0")
		continued := 0
		for _, event := range retainedEvents(relay) {
			if interrupted, ok := event.Observation.(core.RelayObservationCommandInterrupted); ok &&
				interrupted.ContinuationID != nil && *interrupted.ContinuationID == recoveryID {
				continued++
			}
		}
		if continued != 1 {
			t.Fatalf("recovery mode %d: %d continuation events", cut, continued)
		}
		journalTestSessionConfigured(t, relay)
		claimed := journalTestClaim(t, relay)
		if len(claimed) != 1 || claimed[0].CommandID != recoveryID {
			t.Fatalf("recovery mode %d: claimed %+v", cut, claimed)
		}
		recoveryBlocks := core.DeepClone(journalTestBlocksForCommand(t, claimed[0]))
		if journalTestJSON(t, journalTestPromptBlocks(t, claimed[0].Command)) != journalTestJSON(t, originalBlocks) {
			t.Fatalf("recovery mode %d: recovery blocks lost the original request", cut)
		}
		if len(recoveryBlocks) != 1 {
			t.Fatalf("recovery must not replay the request: %d blocks", len(recoveryBlocks))
		}
		if recoveryBlocks[0].Kind != acpschema.ContentBlockKindText || recoveryBlocks[0].Text == nil {
			t.Fatal("missing recovery note")
		}
		note := recoveryBlocks[0].Text.Text
		if !core.IsControlOriginPrompt(note) {
			t.Fatalf("recovery note is not control-origin: %q", note)
		}
		if core.IsUserAuthoredMessage(&recoveryID, note) {
			t.Fatalf("recovery note reads as user-authored: %q", note)
		}
		if !strings.Contains(note, "check whether it already took effect") || !strings.Contains(note, "external side effects") {
			t.Fatalf("recovery note = %q", note)
		}

		// A second restart interrupts recovery itself: it gets its own wake,
		// still ahead of the user's queued work, without a retry budget.
		relay.Shutdown()
		relay = journalTestOpen(t, temp, session, "1.0.0")
		journalTestSessionConfigured(t, relay)
		second := journalTestClaim(t, relay)
		if len(second) != 1 || second[0].CommandID != core.RestartContinuationID(recoveryID) {
			t.Fatalf("second recovery claimed %+v", second)
		}
		if journalTestJSON(t, journalTestBlocksForCommand(t, second[0])) != journalTestJSON(t, recoveryBlocks) {
			t.Fatal("a second restart must send only the recovery note")
		}
		journalTestComplete(t, relay, second[0].CommandID, journalTestEndTurn())
		if claimed := journalTestClaim(t, relay); claimed[0].CommandID != "later-user-input" {
			t.Fatalf("claimed %s", claimed[0].CommandID)
		}
	}
}

func TestRestartContinuationHonorsCancellationEvenWhenTheWorkerDiesBeforeAck(t *testing.T) {
	for _, cancel := range []core.RelayCommand{
		nil,
		core.RelayCommandCancelTurn{},
		core.RelayCommandCancelTurnFor{ActivePromptID: "interrupted-turn"},
	} {
		temp := t.TempDir()
		relay := journalTestOpen(t, temp, session, "1.0.0")
		submitRelay(relay, "interrupted-turn", prompt("finish the task"))
		journalTestClaim(t, relay)
		if cancel != nil {
			submitRelay(relay, "cancel-command", cancel)
			journalTestClaim(t, relay)
		} else if _, err := relay.RecordCommandInterrupted("interrupted-turn", core.OutcomeReasonRequestedCancellation, "user pressed Esc"); err != nil {
			t.Fatal(err)
		}
		relay.Shutdown()
		relay = journalTestOpen(t, temp, session, "1.0.0")
		if claimed := journalTestClaim(t, relay); len(claimed) != 0 {
			t.Fatalf("claimed %+v after cancellation %#v", claimed, cancel)
		}
		if journalTestHasRestartContinuation(relay) {
			t.Fatalf("a cancelled turn was continued after %#v", cancel)
		}
	}
}

// Hard-won: 00050db89: permission Cancel did not suppress recovery of the stopped prompt.
func TestPermissionCancellationPreventsRestartContinuationBeforePromptSettles(t *testing.T) {
	for _, testCase := range []struct {
		id      string
		action  string
		stopped bool
		stale   bool
	}{
		{"tool-permission-1", "cancel", true, false},
		{"tool-permission-1", "cancel", false, true},
		{"tool-permission-1", "decline", false, false},
		{"tool-permission-1", "closed", false, false},
		{"ordinary-question", "cancel", false, false},
	} {
		temp := t.TempDir()
		relay := journalTestOpen(t, temp, session, "test")
		submitRelay(relay, "original", prompt("finish the task"))
		journalTestClaim(t, relay)
		request := core.ElicitationRequest{ID: testCase.id, Message: "Allow command?", Fields: []core.ElicitationField{}}
		if strings.HasPrefix(testCase.id, "tool-permission-") {
			request.ToolPermission = &core.ToolPermissionForm{Skip: true}
		}
		journalTestRecord(t, relay, core.RelayObservationElicitationRequested{Request: request})
		target := "original"
		if testCase.stale {
			journalTestComplete(t, relay, "original", journalTestEndTurn())
			submitRelay(relay, "newer-prompt", prompt("new task"))
			journalTestClaim(t, relay)
			target = "newer-prompt"
		}
		journalTestRecord(t, relay, core.RelayObservationElicitationResolved{ElicitationID: testCase.id, Action: testCase.action})
		cancelling := relay.snapshot.CancellingPromptID
		if testCase.stopped != (cancelling != nil && *cancelling == target) || (!testCase.stopped && cancelling != nil) {
			t.Fatalf("%+v: cancelling prompt = %v", testCase, cancelling)
		}
		// The prompt has not acknowledged cancellation. Crash now.
		relay.Shutdown()
		relay = journalTestOpen(t, temp, session, "test")
		_, continued := relay.snapshot.HandledCommands[core.RestartContinuationID(target)]
		if continued != !testCase.stopped {
			t.Fatalf("%+v: continued = %v", testCase, continued)
		}
	}
}

// Hard-won: 1d399ac64: interrupt during reload left queued recovery running afterwards.
func TestInterruptQueuedRecoveryFinishesLocallyAcrossPartialCompletion(t *testing.T) {
	for _, row := range []struct {
		cut    int
		legacy bool
	}{{0, false}, {1, false}, {2, false}, {0, true}} {
		cut := row.cut
		temp := t.TempDir()
		relay := journalTestOpen(t, temp, session, "test")
		submitRelay(relay, "original-turn", prompt("first task"))
		journalTestClaim(t, relay)
		submitRelay(relay, "later-prompt", prompt("second task"))
		relay.Shutdown()
		relay = journalTestOpen(t, temp, session, "test")
		target := core.RestartContinuationID("original-turn")
		if relay.isAcpReady() {
			t.Fatal("the reopened relay has no ACP session yet")
		}
		command := relay.OperationalState().TurnControls.Interrupt
		if !reflect.DeepEqual(command, core.RelayCommand(core.RelayCommandCancelTurnTarget{
			Target: core.TurnInterruptTargetQueuedRestart{CommandID: target},
		})) {
			t.Fatalf("cut %d: interrupt %#v", cut, command)
		}
		if row.legacy {
			command = core.RelayCommandCancelTurn{}
		}
		if cut == 0 {
			submitRelay(relay, "interrupt-reload", command)
		} else {
			journalTestAppend(t, relay, "interrupt-reload", core.RelayObservationCommandQueued{
				CommandID:   "interrupt-reload",
				Command:     command,
				CreatedAtMs: 1,
			})
			if cancelling := relay.snapshot.CancellingPromptID; cancelling == nil || *cancelling != target {
				t.Fatalf("cut %d: cancelling prompt = %v", cut, cancelling)
			}
			if cut == 2 {
				if _, err := relay.RecordCommandInterrupted(target, core.OutcomeReasonRequestedCancellation,
					"User cancelled queued restart recovery"); err != nil {
					t.Fatal(err)
				}
			}
		}
		relay.Shutdown()
		relay = journalTestOpen(t, temp, session, "test")
		if _, cancelled := relay.snapshot.HandledCommands["interrupt-reload"].Outcome.(core.RelayCommandOutcomeCancelled); !cancelled {
			t.Fatalf("cut %d: interrupt outcome = %#v", cut, relay.snapshot.HandledCommands["interrupt-reload"].Outcome)
		}
		if relay.snapshot.HandledCommands[target].TerminalOrdinal == nil {
			t.Fatalf("cut %d: the recovery never finished", cut)
		}
		if relay.snapshot.CancellingPromptID != nil {
			t.Fatalf("cut %d: still cancelling %s", cut, *relay.snapshot.CancellingPromptID)
		}
		events := retainedEvents(relay)
		for _, event := range events {
			if started, ok := event.Observation.(core.RelayObservationCommandStarted); ok &&
				(started.CommandID == target || started.CommandID == "interrupt-reload") {
				t.Fatalf("cut %d: %s started", cut, started.CommandID)
			}
		}
		projection := core.MaterializedSessionEmpty(session)
		for _, event := range events {
			update, err := transcript.ProjectRelayEvent(&projection, &event)
			if err != nil {
				t.Fatal(err)
			}
			if err := transcript.ApplyCommittedProjectionEvent(&projection, &event, update.Mutation); err != nil {
				t.Fatal(err)
			}
		}
		if kind := projection.LastTurnOutcome.Result().Kind; kind != core.TurnResultKindCancelled {
			t.Fatalf("cut %d: last turn outcome %v", cut, kind)
		}
		journalTestSessionConfigured(t, relay)
		next := journalTestClaim(t, relay)
		if len(next) != 1 || next[0].CommandID != "later-prompt" {
			t.Fatalf("cut %d: claimed %+v", cut, next)
		}
	}
}

// Hard-won: d2f26b4c6: goal recovery suppressed ordinary interrupted requests.
func TestRestartContinuationPreservesOrdinaryUserWorkAlongsideANativeGoal(t *testing.T) {
	for _, nativeID := range []string{"", "native-goal-session"} {
		temp := t.TempDir()
		relay := journalTestOpen(t, temp, session, "1.0.0")
		if nativeID != "" {
			journalTestRecord(t, relay, core.RelayObservationSessionOpened{NativeSessionID: nativeID, Resumed: true})
		}
		var update acpschema.SessionUpdate
		if err := json.Unmarshal([]byte(`{"sessionUpdate":"session_info_update","_meta":{`+
			`"mjGoalCapability":{"version":1,"controlMethod":"_session/goal","actions":["resume","pause"]},`+
			`"goal":{"objective":"finish campaign","status":"active","createdAt":123,"controlMethod":"_session/goal"},`+
			`"execution":{"version":1,"status":"running"}}}`), &update); err != nil {
			t.Fatal(err)
		}
		journalTestSessionUpdate(t, relay, update)
		submitRelay(relay, "interrupted-turn", prompt("Write the requested documentation"))
		journalTestClaim(t, relay)
		relay.Shutdown()
		relay = journalTestOpen(t, temp, session, "1.0.0")
		journalTestSessionConfigured(t, relay)
		recovered := journalTestClaim(t, relay)
		if len(recovered) != 1 {
			t.Fatalf("recovered %+v", recovered)
		}
		if journalTestJSON(t, recovered[0].Command) != journalTestJSON(t, prompt("Write the requested documentation")) {
			t.Fatalf("recovered command = %#v", recovered[0].Command)
		}
	}
}

// Hard-won: 1c150431b: recovery discarded requests never persisted by the harness.
func TestRestartContinuationMovesAMaximumRequestWithMoreThan16MibQueued(t *testing.T) {
	temp := t.TempDir()
	relay := journalTestOpen(t, temp, session, "1.0.0")
	overhead := len(journalTestJSON(t, prompt("")))
	original := prompt(strings.Repeat("x", core.RelayCommandByteBudget-overhead))
	if size := len(journalTestJSON(t, original)); size != core.RelayCommandByteBudget {
		t.Fatalf("original request is %d bytes", size)
	}
	submitRelay(relay, "maximum-request", original)
	journalTestClaim(t, relay)
	queued := 17
	// The loop reopens the database three times, each of which reloads the
	// snapshot. Verify once after all the commits instead of after each one.
	previousSkipVerify := relay.db.skipVerify
	relay.db.skipVerify = true
	defer func() { relay.db.skipVerify = previousSkipVerify }()
	for index := range queued {
		submitRelay(relay, fmt.Sprintf("queued-large-request-%d", index), original)
	}
	var stored int64
	for _, name := range []string{"relay.db", "relay.db-wal"} {
		if info, err := os.Stat(filepath.Join(temp, name)); err == nil {
			stored += info.Size()
		}
	}
	if stored <= 16*1024*1024 {
		t.Fatalf("relay state is only %d bytes", stored)
	}
	// Claim is durable, but ACP never received this request.
	for range 3 {
		relay.db.skipVerify = previousSkipVerify
		relay.Shutdown()
		relay = journalTestOpen(t, temp, session, "1.0.0")
		previousSkipVerify = relay.db.skipVerify
		relay.db.skipVerify = true
		journalTestSessionConfigured(t, relay)
		recovered := journalTestClaim(t, relay)
		if len(recovered) != 1 {
			t.Fatalf("recovered %+v", recovered)
		}
		if err := core.EnsureSerializedBudget(recovered[0].Command, core.RelayCommandByteBudget, "stored recovery command"); err != nil {
			t.Fatal(err)
		}
		blocks := journalTestBlocksForCommand(t, recovered[0])
		if len(relay.snapshot.QueuedPrompts) != queued {
			t.Fatalf("%d queued prompts, want %d", len(relay.snapshot.QueuedPrompts), queued)
		}
		if journalTestJSON(t, journalTestPromptBlocks(t, recovered[0].Command)) != journalTestJSON(t, journalTestPromptBlocks(t, original)) {
			t.Fatal("the recovered request lost the original blocks")
		}
		if len(blocks) != 1 {
			t.Fatalf("%d recovered blocks", len(blocks))
		}
	}
	if relayDBVerifyCommits && !previousSkipVerify {
		relay.db.verifyCommittedSnapshot(relay.db.committedSnapshot())
	}
}

// Hard-won: 1c150431b: a mailbox wake's task was missing from its restart continuation.
func TestRestartContinuationPreservesMailboxWakeContentWithoutRedeliveringItsEvents(t *testing.T) {
	temp := t.TempDir()
	relay := journalTestOpen(t, temp, session, "1.0.0")
	journalTestSessionConfigured(t, relay)
	submitRelay(relay, "deliver-task", core.RelayCommandDeliverMailboxEvent{Event: core.MailboxEvent{
		Key:         "restart-task",
		Source:      "github",
		Wake:        true,
		CreatedAtMs: 1,
		Body: core.MailboxEventBodyPlainText{
			Text: strings.Repeat("<", 768*1024) + "Finish <the task> & preserve its instructions.",
		},
	}})
	claimed := journalTestClaim(t, relay)
	if _, wake := claimed[0].Command.(core.RelayCommandMailboxWake); !wake {
		t.Fatalf("claimed %#v", claimed[0].Command)
	}
	originalBlocks := core.DeepClone(journalTestPromptBlocks(t, claimed[0].Command))
	if size := len(journalTestJSON(t, originalBlocks)); size <= core.RelayEventByteBudget {
		t.Fatalf("original blocks are only %d bytes", size)
	}
	originalCommand := journalTestJSON(t, claimed[0].Command)
	deliveries := core.DeepClone(relay.snapshot.DeliveredMailboxEventKeys)
	for attempt := range 2 {
		relay.Shutdown()
		relay = journalTestOpen(t, temp, session, "1.0.0")
		journalTestSessionConfigured(t, relay)
		recovered := journalTestClaim(t, relay)
		if len(recovered) != 1 {
			t.Fatalf("recovered %+v", recovered)
		}
		if journalTestJSON(t, journalTestPromptBlocks(t, recovered[0].Command)) != journalTestJSON(t, originalBlocks) {
			t.Fatal("the recovery lost the wake's content")
		}
		if blocks := journalTestBlocksForCommand(t, recovered[0]); len(blocks) != 1 {
			t.Fatalf("recovery must not replay the wake: %d blocks", len(blocks))
		}
		if journalTestJSON(t, recovered[0].Command) != originalCommand {
			t.Fatal("the recovered command differs from the original")
		}
		if attempt == 1 {
			journalTestComplete(t, relay, recovered[0].CommandID, journalTestEndTurn())
			if claimed := journalTestClaim(t, relay); len(claimed) != 0 {
				t.Fatalf("claimed %+v", claimed)
			}
		}
		if !reflect.DeepEqual(relay.snapshot.DeliveredMailboxEventKeys, deliveries) {
			t.Fatalf("deliveries = %v, want %v", relay.snapshot.DeliveredMailboxEventKeys, deliveries)
		}
		if len(relay.snapshot.PendingMailboxEvents) != 0 {
			t.Fatalf("pending mailbox events = %+v", relay.snapshot.PendingMailboxEvents)
		}
	}
}

// Hard-won: d2f26b4c6: a second mailbox claim wedged an inherited recovery ID.
func TestRestartContinuationKeepsAnExistingMailboxClaimAndLeavesNewMailPending(t *testing.T) {
	temp := t.TempDir()
	relay := journalTestOpen(t, temp, session, "test")
	journalTestSessionConfigured(t, relay)
	event := func(key string) core.MailboxEvent {
		return core.MailboxEvent{Key: key, Source: "parent", Wake: true, CreatedAtMs: 1, Body: core.MailboxEventBodyParentMessage{Text: key}}
	}
	// Queue the prompt first so the mailbox rides its claim, rather than
	// starting a separate wake before the prompt is accepted.
	submitRelay(relay, "user-request", prompt("continue the task"))
	submitRelay(relay, "deliver-first", core.RelayCommandDeliverMailboxEvent{Event: event("first")})
	claimed := journalTestClaim(t, relay)
	originalContext := claimed[0].HiddenPromptContext
	submitRelay(relay, "deliver-second", core.RelayCommandDeliverMailboxEvent{Event: event("second")})
	relay.Shutdown()
	relay = journalTestOpen(t, temp, session, "test")
	journalTestSessionConfigured(t, relay)
	recovery := journalTestClaim(t, relay)
	if len(recovery) != 1 {
		t.Fatalf("recovery %+v", recovery)
	}
	if !reflect.DeepEqual(recovery[0].HiddenPromptContext, originalContext) {
		t.Fatalf("hidden context = %v, want %v", recovery[0].HiddenPromptContext, originalContext)
	}
	if journalTestJSON(t, relay.snapshot.PendingMailboxEvents) != journalTestJSON(t, []core.MailboxEvent{event("second")}) {
		t.Fatalf("pending mailbox events = %+v", relay.snapshot.PendingMailboxEvents)
	}
	finishPrompt(relay, recovery[0].CommandID)
	wake := journalTestClaim(t, relay)
	command, isWake := wake[0].Command.(core.RelayCommandMailboxWake)
	if !isWake || journalTestJSON(t, command.Events) != journalTestJSON(t, []core.MailboxEvent{event("second")}) {
		t.Fatalf("wake = %#v", wake[0].Command)
	}
}

// Hard-won: 3b487762f: removing a queued recovery orphaned its inherited mailbox context.
func TestRemovingAQueuedRestartContinuationReleasesItsMailboxContext(t *testing.T) {
	temp := t.TempDir()
	relay := journalTestOpen(t, temp, session, "test")
	journalTestSessionConfigured(t, relay)
	submitRelay(relay, "user-request", prompt("continue the task"))
	submitRelay(relay, "deliver-first", core.RelayCommandDeliverMailboxEvent{Event: core.MailboxEvent{
		Key:         "first",
		Source:      "parent",
		Wake:        true,
		CreatedAtMs: 1,
		Body:        core.MailboxEventBodyParentMessage{Text: "first"},
	}})
	journalTestClaim(t, relay)
	// Reopen without readiness, so the recovery stays queued.
	relay.Shutdown()
	relay = journalTestOpen(t, temp, session, "test")
	recovery := relay.snapshot.QueuedPrompts[0].CommandID
	if !core.IsRestartContinuation(recovery) {
		t.Fatalf("%s is not a restart continuation", recovery)
	}
	if _, found := relay.snapshot.MailboxPromptContexts[recovery]; !found {
		t.Fatal("the recovery holds no mailbox context")
	}
	submitRelay(relay, "remove-recovery", core.RelayCommandRemoveQueuedPrompt{QueuedCommandID: recovery})
	if len(relay.snapshot.QueuedPrompts) != 0 || len(relay.snapshot.MailboxPromptContexts) != 0 {
		t.Fatalf("queued %+v, contexts %v", relay.snapshot.QueuedPrompts, relay.snapshot.MailboxPromptContexts)
	}
}

// Hard-won: 1d399ac64: a transfer rejected by the operational-state budget wedged recovery.
func TestRestartContinuationReportsOperationalQueueExhaustion(t *testing.T) {
	temp := t.TempDir()
	relay := journalTestOpen(t, temp, session, "test")
	journalTestAppend(t, relay, "original-turn", core.RelayObservationCommandQueued{
		CommandID:   "original-turn",
		Command:     prompt("finish task"),
		CreatedAtMs: core.EpochMillis(),
	})
	// A compact start timestamp keeps the new queue envelope larger than the
	// active entry even with the shorter generation/root recovery ID.
	journalTestRecord(t, relay, core.RelayObservationCommandStarted{CommandID: "original-turn", StartedAtMs: 0})
	journalTestClaim(t, relay)
	relay.ClearAcpReadiness()
	for index := 0; ; index++ {
		key := fmt.Sprintf("fill-state-%d", index)
		trial := relay.snapshot.Clone()
		trial.Config[key] = ""
		remaining := core.RelayStateByteBudget - len(journalTestJSON(t, trial.OperationalState())) - 1
		length := min(remaining, 256*1024)
		journalTestRecord(t, relay, core.RelayObservationConfigurationUpdated{Key: key, Value: strings.Repeat("z", length)})
		if length == remaining {
			break
		}
	}
	before, digest := relay.LatestOrdinal(), relay.LatestDigest()
	words := l10n.Msg("Worker restarted.")
	event := core.DispatchEventInterrupt{CommandID: "original-turn", Reason: core.OutcomeReasonWorkerRestarted, Message: words.English(), Words: &words}
	receipt, terminal, err := interruptionDecision(&relay.snapshot, event)
	if err != nil || terminal != nil || receipt.ContinuationID == nil {
		t.Fatalf("expected restart continuation, got %+v, terminal %v, error %v", receipt, terminal, err)
	}

	// The full receipt must fail in staging, leaving the first write fault
	// armed for the smaller retry. A failed retry must not publish a warning.
	relay.injectCommitWriteFault()
	_, err = relay.appendRelayEvent(&event.CommandID, receipt)
	var budget *core.RelayBudgetExceeded
	if !errors.As(err, &budget) || budget.Budget != core.RelayStateByteBudget || relay.db.fault == nil {
		t.Fatalf("expected operational budget failure before write, got %v, fault armed %v", err, relay.db.fault != nil)
	}
	if _, err := relay.recordInterruption(event); err == nil || !strings.Contains(err.Error(), "injected write failure") || relay.db.fault != nil {
		t.Fatalf("expected retry write failure, got %v, fault armed %v", err, relay.db.fault != nil)
	}
	if relay.LatestOrdinal() != before || len(journalTestEventsAfter(t, relay, before, digest)) != 0 {
		t.Fatal("failed retry published journal events")
	}

	ordinal, err := relay.recordInterruption(event)
	if err != nil || ordinal != before+1 {
		t.Fatalf("interruption ordinal %d, want %d, error %v", ordinal, before+1, err)
	}
	receipt.ContinuationID = nil
	check := func() {
		t.Helper()
		events := journalTestEventsAfter(t, relay, before, digest)
		if len(events) != 2 || events[0].Ordinal != ordinal || !reflect.DeepEqual(events[0].Observation, receipt) {
			t.Fatalf("want a single interruption %+v followed by a warning, got %+v", receipt, events)
		}
		warning, ok := events[1].Observation.(core.RelayObservationWarning)
		if !ok || !strings.Contains(warning.Message, "queue is full") || journalTestHasRestartContinuation(relay) {
			t.Fatalf("expected queue warning without continuation, got %+v", events[1])
		}
	}
	check()
	relay.Shutdown()
	relay = journalTestOpen(t, temp, session, "test")
	check()
	if repeated, err := relay.recordInterruption(event); err != nil || repeated != ordinal {
		t.Fatalf("repeated interruption returned %d, want %d, error %v", repeated, ordinal, err)
	}
	check()
}

// Hard-won: d2f26b4c6: adding a note changed slash-command routing after restart.
func TestRestartContinuationPreservesSlashCommandRouting(t *testing.T) {
	for _, text := range []string{"/compact", "/review changes"} {
		temp := t.TempDir()
		relay := journalTestOpen(t, temp, session, "test")
		submitRelay(relay, "slash-command", prompt(text))
		journalTestClaim(t, relay)
		relay.Shutdown()
		relay = journalTestOpen(t, temp, session, "test")
		journalTestSessionConfigured(t, relay)
		recovery := journalTestClaim(t, relay)
		blocks := journalTestBlocksForCommand(t, recovery[0])
		if journalTestJSON(t, blocks) != journalTestJSON(t, journalTestPromptBlocks(t, prompt(text))) {
			t.Fatalf("%s: recovery blocks = %s", text, journalTestJSON(t, blocks))
		}
		if !core.PromptIsSlashCommand(blocks) {
			t.Fatalf("%s no longer routes as a slash command", text)
		}
	}
}

func TestAcknowledgeDefersPersistenceAndCoalescingIgnoresAttach(t *testing.T) {
	temp := t.TempDir()
	relay := journalTestOpen(t, temp, session, "test")
	journalTestWarning(t, relay, "first")
	through := relay.LatestOrdinal()
	rtNoErr(relay.persistSnapshot())
	before := relay.timing.snapshotPersists
	acknowledgeRelay(relay, "ack", through)
	rtEqual(t, relay.timing.snapshotPersists, before)
	rtEqual(t, relay.durableAcknowledgedThrough, uint64(0))
	rtEqual(t, relay.retainedEventBodyCount(), 1)
	for range 100 {
		journalTestSessionUpdate(t, relay, journalTestTextChunk("a"))
	}
	latest := relay.LatestOrdinal()
	if _, ok := relay.pendingTextChunkDeadline(); !ok {
		t.Fatal("buffered text has no deadline")
	}
	relay.Handle(relayRequest("status", core.RelayRequestStatus{}))
	relay.Handle(relayRequest("attach", core.RelayRequestAttach{
		AfterOrdinal:     through,
		AfterDigest:      relay.LatestDigest(),
		KnownStateDigest: nil,
	}))
	rtEqual(t, relay.LatestOrdinal(), latest)
	rtEqual(t, relay.durableAcknowledgedThrough, uint64(0))
	if relay.pendingTextChunk == nil {
		t.Fatal("a status or attach request flushed the buffered text")
	}
	rtNoErr(relay.flushForCleanShutdown())
	rtEqual(t, relay.durableAcknowledgedThrough, through)
	rtEqual(t, relay.LatestOrdinal(), latest+1)
	last := relay.hotEvents[len(relay.hotEvents)-1]
	update, ok := last.Observation.(core.RelayObservationSessionUpdate)
	if !ok || update.Update.Kind != acpschema.SessionUpdateKindAgentMessageChunk ||
		update.Update.AgentMessageChunk.Content.Kind != acpschema.ContentBlockKindText {
		t.Fatalf("expected a message text chunk: %#v", last.Observation)
	}
	rtEqual(t, update.Update.AgentMessageChunk.Content.Text.Text, strings.Repeat("a", 100))
	relay.Shutdown()
	reopened := journalTestOpen(t, temp, session, "test")
	rtEqual(t, reopened.snapshot.AcknowledgedThrough, through)
	rtEqual(t, reopened.LatestOrdinal(), latest+1)
}

func TestCoalescingFlushesOnSizeAndNonmergeableBoundary(t *testing.T) {
	temp := t.TempDir()
	relay := journalTestOpen(t, temp, session, "test")
	journalTestSessionUpdate(t, relay, journalTestTextChunk(strings.Repeat("a", 16*1024)))
	if relay.pendingTextChunk != nil {
		t.Fatal("a chunk of the flush size must not be buffered")
	}
	first := relay.LatestOrdinal()
	journalTestSessionUpdate(t, relay, journalTestTextChunk("message"))
	thought := acpschema.ContentChunk{Content: journalTestTextBlock("thought")}
	journalTestSessionUpdate(t, relay, acpschema.SessionUpdate{
		Kind:              acpschema.SessionUpdateKindAgentThoughtChunk,
		AgentThoughtChunk: &thought,
	})
	rtEqual(t, relay.LatestOrdinal(), first+1)
	// An expired pending chunk flushes immediately even when another mergeable
	// chunk arrives continuously without a quiet pause.
	relay.pendingTextChunk.firstBufferedAt = relay.pendingTextChunk.firstBufferedAt.Add(-60 * time.Millisecond)
	continued := acpschema.ContentChunk{Content: journalTestTextBlock(" continued")}
	journalTestSessionUpdate(t, relay, acpschema.SessionUpdate{
		Kind:              acpschema.SessionUpdateKindAgentThoughtChunk,
		AgentThoughtChunk: &continued,
	})
	if relay.pendingTextChunk != nil {
		t.Fatal("an expired chunk must flush when the next one arrives")
	}
	rtEqual(t, relay.LatestOrdinal(), first+2)
}

func TestQuotaRecoveryFlushesTextAfterIDValidationBeforeCursorCheck(t *testing.T) {
	relay := journalTestOpen(t, t.TempDir(), session, "test")
	submitRelay(relay, "quota-prompt", prompt("hello"))
	journalTestClaim(t, relay)
	cursor := core.RelayCursor{Ordinal: relay.LatestOrdinal(), Digest: relay.LatestDigest()}
	journalTestSessionUpdate(t, relay, journalTestTextChunk("buffered reply"))
	if relay.pendingTextChunk == nil {
		t.Fatal("expected buffered text")
	}

	// Clearing recovery needs only a matching cursor. The buffered reply
	// invalidates that cursor as soon as the command reaches the flush.
	clearRecovery := core.RelayCommandSetQuotaRecovery{Expected: cursor}
	submit := func(id string) core.RelayResponseBody {
		return relay.Handle(relayRequest("request-"+id, core.RelayRequestSubmit{
			CommandID: id,
			Command:   clearRecovery,
		})).Body
	}
	if body := submit("short"); !journalTestErrorCode(body, core.RelayErrorCodeInvalidRequest) {
		t.Fatalf("malformed command ID = %#v", body)
	}
	if relay.pendingTextChunk == nil || relay.LatestOrdinal() != cursor.Ordinal {
		t.Fatal("malformed command flushed text")
	}
	if body := submit("clear-recovery"); !journalTestErrorCode(body, core.RelayErrorCodeInvalidState) {
		t.Fatalf("pre-flush cursor = %#v", body)
	}
	if relay.pendingTextChunk != nil || relay.LatestOrdinal() <= cursor.Ordinal {
		t.Fatal("quota recovery did not publish buffered text")
	}
	clearRecovery.Expected = core.RelayCursor{Ordinal: relay.LatestOrdinal(), Digest: relay.LatestDigest()}
	submitRelay(relay, "clear-recovery", clearRecovery)
}

func TestQuiescedRelayReturnsOriginalOrdinalForDuplicateSubmit(t *testing.T) {
	relay := journalTestOpen(t, t.TempDir(), session, "test")
	command := prompt("once")
	original := submitRelay(relay, "original-prompt", command)
	latest := journalTestWarning(t, relay, "after acceptance")
	operation := "move"
	relay.setQuiescedOperation(&operation)
	defer relay.setQuiescedOperation(nil)

	response := relay.Handle(relayRequest("request-new", core.RelayRequestSubmit{
		CommandID: "another-prompt",
		Command:   command,
	}))
	if !journalTestErrorCode(response.Body, core.RelayErrorCodeInvalidState) {
		t.Fatalf("new submission while quiesced = %#v", response.Body)
	}
	if got := submitRelay(relay, "original-prompt", command); got != original {
		t.Fatalf("duplicate ordinal = %d, want %d", got, original)
	}
	if got := relay.LatestOrdinal(); got != latest {
		t.Fatalf("quiesced submissions advanced ordinal from %d to %d", latest, got)
	}
}

func TestSeedAssessmentContextFlushesBufferedTextBeforeCursorCheck(t *testing.T) {
	temp := t.TempDir()
	relay := journalTestOpen(t, temp, session, "test")
	submitRelay(relay, "seed-prompt-1", prompt("hello"))
	journalTestClaim(t, relay)
	staleCursor := core.RelayCursor{Ordinal: relay.LatestOrdinal(), Digest: relay.LatestDigest()}
	journalTestSessionUpdate(t, relay, journalTestTextChunk("buffered reply"))
	if relay.pendingTextChunk == nil {
		t.Fatal("the reply is buffered")
	}
	seedContext := core.DefaultContextHistory()
	seedContext.User("seed-prompt-1", []acpschema.ContentBlock{journalTestTextBlock("hello")})
	seedContext.Assistant(nil, staleCursor.Ordinal, "older reply", "")
	rejected := relay.Handle(relayRequest("seed-stale-cursor", core.RelayRequestSubmit{
		CommandID: "seed-assessment-stale",
		Command: core.RelayCommandSeedAssessmentContext{
			Expected: staleCursor,
			Context:  seedContext,
		},
	}))
	if !journalTestErrorCode(rejected.Body, core.RelayErrorCodeInvalidState) {
		t.Fatalf("seeding at a stale cursor = %#v", rejected.Body)
	}
	if relay.pendingTextChunk != nil {
		t.Fatal("the buffered text was not flushed")
	}
	authorization := relay.snapshot.AuthorizationContext()
	if authorization == nil || !slices.ContainsFunc(authorization.Messages, func(message core.EvidenceMessage) bool {
		return message.Role == "assistant" && strings.Contains(message.Text, "buffered reply")
	}) {
		t.Fatalf("authorization context = %#v", authorization)
	}
}

func TestRoutinePreparePendingAssessmentDoesNotFlushBufferedText(t *testing.T) {
	temp := t.TempDir()
	relay := journalTestOpen(t, temp, session, "test")
	relay.SetTurnVerdictHarness(core.HarnessKindClaude)
	before := relay.LatestOrdinal()
	journalTestRecord(t, relay, core.RelayObservationSessionUpdate{Update: journalTestTextChunk("hello")})
	rtEqual(t, relay.LatestOrdinal(), before)
	rtEqual(t, relay.durableAcknowledgedThrough, uint64(0))
	if relay.pendingTextChunk == nil {
		t.Fatal("the chunk is buffered")
	}
	rtNoErr(relay.preparePendingAssessment())
	if relay.LatestOrdinal() != before {
		t.Fatal("routine assessment polling during streaming must not flush buffered chunks")
	}
	if relay.pendingTextChunk == nil {
		t.Fatal("the chunk is still buffered")
	}
}

// Interleave an accepted acknowledgement and dirty native-use evidence
// with a frontier-only notice. The following commit can flush the remaining
// changes, roll back and retry, or fail a sync and fence the writer.
type commitTrace struct {
	steps []string
	err   error
}

func (s commitTrace) Clone() commitTrace {
	return commitTrace{steps: slices.Clone(s.steps), err: s.err}
}
func (s commitTrace) Key() string { return strings.Join(s.steps, "\n") }

type commitWriter struct{ root, mutant string }

func (commitWriter) Name() string { return "writer" }
func (w commitWriter) Moves(s commitTrace) iter.Seq2[string, commitTrace] {
	return func(yield func(string, commitTrace) bool) {
		var actions []string
		switch len(s.steps) {
		case 0, 1, 2:
			actions = []string{"ack", "dirty", "notice"}
		case 3:
			actions = []string{"frontier", "batch"}
		case 4:
			actions = []string{"success", "rollback", "sync"}
		}
		for _, action := range actions {
			if slices.Contains(s.steps, action) {
				continue
			}
			next := s.Clone()
			next.steps = append(next.steps, action)
			if len(next.steps) == 5 {
				next.err = w.replay(next.steps)
			}
			if !yield(action, next) {
				return
			}
		}
	}
}

// Replay each complete history in its own database. Digests and store IDs
// belong to that replay only and never identify model states.
func (w commitWriter) replay(steps []string) error {
	dir := dbMust(os.MkdirTemp(w.root, "relay-"))
	r := dbMust(DurableRelayOpen(dir, session, "test"))
	defer r.Shutdown()
	dbMust(r.appendRelayEvent(nil, core.RelayObservationSessionOpened{NativeSessionID: "native"}))
	durable := r.snapshot.Clone()
	live := durable.Clone()
	check := func() error {
		if !core.ValueEqual(*r.db.committedSnapshot(), durable) {
			return fmt.Errorf("committed cache disagrees with last successful write")
		}
		if !core.ValueEqual(dbMust(relayDBLoadSnapshot(r.db.conn)), durable) {
			return fmt.Errorf("SQLite disagrees with last successful write")
		}
		if !core.ValueEqual(r.snapshot, live) {
			return fmt.Errorf("working image lost accepted changes or kept rolled-back state")
		}
		if r.durableAcknowledgedThrough != durable.AcknowledgedThrough {
			return fmt.Errorf("durable acknowledgement advanced independently of commit")
		}
		outbox := dbMust(r.db.recentOutboxEvents(core.RelayHotEventCapacity))
		// Only events decoded from disk retain the original observation JSON.
		if uint64(len(outbox)) != durable.LatestOrdinal-durable.AcknowledgedThrough ||
			!slices.EqualFunc(outbox, r.hotEvents, func(stored, hot core.RelayEvent) bool {
				return stored.Ordinal == hot.Ordinal && stored.Digest == hot.Digest && core.ValidateRelayEventSelf(&hot) == nil
			}) {
			return fmt.Errorf("outbox and hot events must retain exactly the unacknowledged suffix")
		}
		return nil
	}
	write := func(kind, outcome string) error {
		reader := r.db.committedSnapshot()
		before := durable.Clone()
		next := live.Clone()
		switch outcome {
		case "rollback":
			r.injectCommitWriteFault()
		case "sync":
			r.injectCommitSyncFault()
		}
		var err error
		if kind == "batch" {
			err = r.persistSnapshot()
		} else {
			event := dbMust(r.prepareRelayEvent(nil, core.RelayObservationNotice{Message: "update"}, core.MailboxAckNone))
			next.AdvanceFrontier(live.LatestOrdinal+1, event.Digest)
			machine := core.DispatchMachineBorrowed(&r.snapshot)
			_, err = r.commitPreparedRelayEvent(&machine, event, core.MailboxAckNone)
		}
		if (err == nil) != (outcome == "success") || r.db.fault != nil {
			return fmt.Errorf("%s %s returned %v", kind, outcome, err)
		}
		if !core.ValueEqual(*reader, before) {
			return fmt.Errorf("commit mutated a previously published snapshot")
		}
		switch outcome {
		case "success":
			durable, live = next, next
			if w.mutant == "stale-native" && kind == "frontier" {
				r.db.committed.NativeUseEvidence = before.NativeUseEvidence
			}
		case "rollback":
			// The accepted acknowledgement outlives the failed write.
			ack, digest := live.AcknowledgedThrough, live.AcknowledgedDigest
			live = durable.Clone()
			live.AcknowledgedThrough, live.AcknowledgedDigest = ack, digest
			switch w.mutant {
			case "lose-ack":
				r.snapshot.AcknowledgedThrough = durable.AcknowledgedThrough
			case "publish-failed":
				r.db.committed = &next
			case "ack-durable":
				r.durableAcknowledgedThrough = ack
			case "prune-early":
				r.hotEvents = nil
			}
		case "sync":
			// A real sync error has unknown durability. Demand a fence,
			// without asserting which image will survive on disk.
			// A frontier append advanced the live image in place. A staged
			// batch still has its original working image.
			if kind == "frontier" {
				before.AcknowledgedThrough, before.AcknowledgedDigest = live.AcknowledgedThrough, live.AcknowledgedDigest
				live = before
			}
			if !core.ValueEqual(r.snapshot, live) {
				return fmt.Errorf("incorrect working image after sync failure")
			}
			if !core.ValueEqual(*r.db.committedSnapshot(), durable) {
				return fmt.Errorf("sync failure published an unconfirmed image")
			}
			if w.mutant == "unfenced" {
				r.fatalSyncError = nil
			}
			if _, err := r.appendRelayEvent(nil, core.RelayObservationNotice{Message: "blocked"}); err == nil || r.persistSnapshot() == nil {
				return fmt.Errorf("journal accepted another write after sync failure")
			}
			return nil
		}
		return check()
	}
	for _, step := range steps[:3] {
		switch step {
		case "ack":
			_, refusal, err := r.acknowledge(live.LatestOrdinal, live.LatestDigest)
			if err != nil || refusal != nil {
				return fmt.Errorf("acknowledgement failed: %v %v", refusal, err)
			}
			live.AcknowledgedThrough, live.AcknowledgedDigest = live.LatestOrdinal, live.LatestDigest
		case "dirty":
			// Supply the dirty input to the frontier commit from 07fc9d32b.
			// MarkNativeSessionUsed now commits a staged snapshot itself.
			r.snapshot.NativeSessionUsed = true
			r.snapshot.RecordNativeUse(core.NativeSessionUseUsed)
			live.NativeSessionUsed = true
			live.RecordNativeUse(core.NativeSessionUseUsed)
		case "notice":
			if err := write("frontier", "success"); err != nil {
				return err
			}
		}
	}
	kind, outcome := steps[3], steps[4]
	if err := write(kind, outcome); err != nil || outcome == "sync" {
		return err
	}
	if outcome == "rollback" {
		if err := write(kind, "success"); err != nil {
			return err
		}
	}
	r.Shutdown()
	db, reopened, err := relayDBOpenOrMigrate(dir, session)
	if err != nil {
		return err
	}
	defer db.close()
	if !core.ValueEqual(reopened, durable) || !core.ValueEqual(*db.committedSnapshot(), durable) {
		return fmt.Errorf("reopened database lost committed state")
	}
	return nil
}

func commitCacheSystem(root, mutant string, steps ...string) *modelcheck.System[commitTrace] {
	return modelcheck.New(commitTrace{steps: steps}).Actor(commitWriter{root, mutant}).
		Invariant("cache_matches_commit", func(s commitTrace) error { return s.err })
}

func TestRelayCommitCacheAndRollback(t *testing.T) {
	t.Parallel()
	sys := commitCacheSystem(t.TempDir(), "")
	sys.Reachable("dirty_flush_before_rollback", func(s commitTrace) bool {
		return slices.Equal(s.steps, []string{"dirty", "notice", "ack", "frontier", "rollback"})
	})
	sys.Reachable("staged_rollback", func(s commitTrace) bool {
		return slices.Equal(s.steps, []string{"notice", "ack", "dirty", "batch", "rollback"})
	})
	res := sys.Acyclic("finite").Check(t, modelcheck.Options{})
	if res.Truncated {
		t.Fatal("commit exploration truncated")
	}
	for _, outcome := range []string{"success", "rollback", "sync"} {
		// Six orderings, each followed by either commit path.
		if got := res.Coverage["writer/"+outcome]; got != 12 {
			t.Fatalf("%s covered %d times, want 12", outcome, got)
		}
	}
}

func TestRelayCommitCacheMutantsAreCaught(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ mutant, want string }{
		{"stale-native", "committed cache"},
		{"lose-ack", "working image"},
		{"publish-failed", "committed cache"},
		{"ack-durable", "durable acknowledgement"},
		{"prune-early", "outbox and hot events"},
		{"unfenced", "journal accepted"},
	} {
		t.Run(tc.mutant, func(t *testing.T) {
			t.Parallel()
			sys := commitCacheSystem(t.TempDir(), tc.mutant, "dirty", "notice", "ack")
			res := sys.Explore(modelcheck.Options{StopOnProperty: "cache_matches_commit", Workers: 1})
			v, ok := res.Violation("cache_matches_commit")
			if !ok || !strings.HasPrefix(v.Err.Error(), tc.want) {
				t.Fatalf("want violation of %q, got %v", tc.want, v.Err)
			}
			t.Log(modelcheck.FormatViolation(v))
		})
	}
}

// A relay-local command (the cancel of a queued restart recovery, or a
// notice) is accepted and finished in one commit. Each history replays on a
// fresh relay: a submit whose commit, or a write after it, fails and is
// retried; or a legacy acceptance with no finish, which opening the relay
// completes (with its own commit failing first).
type localFinishTrace struct {
	steps []string
	err   error
	// late: a submit reported failure after its command was durable.
	late bool
}

func (s localFinishTrace) Clone() localFinishTrace {
	s.steps = slices.Clone(s.steps)
	return s
}
func (s localFinishTrace) Key() string { return strings.Join(s.steps, "/") }

type localFinishWriter struct{ root, mutant string }

func (localFinishWriter) Name() string { return "finish" }
func (w localFinishWriter) Moves(s localFinishTrace) iter.Seq2[string, localFinishTrace] {
	return func(yield func(string, localFinishTrace) bool) {
		var actions []string
		switch {
		case len(s.steps) == 0:
			actions = []string{"cancel", "notice"}
		case len(s.steps) == 1:
			actions = []string{"submit", "legacy"}
		case len(s.steps) > 2:
			return
		case s.steps[1] == "submit":
			actions = []string{"none", "fail0", "fail1", "fail2"}
		default:
			actions = []string{"none", "fail"}
		}
		for _, action := range actions {
			next := s.Clone()
			next.steps = append(next.steps, action)
			if len(next.steps) == 3 {
				next.late, next.err = w.replay(next.steps)
			}
			if !yield(action, next) {
				return
			}
		}
	}
}

func (w localFinishWriter) replay(steps []string) (late bool, err error) {
	command, path, fault := steps[0], steps[1], steps[2]
	dir := dbMust(os.MkdirTemp(w.root, "relay-"))
	r := dbMust(DurableRelayOpen(dir, session, "test"))
	defer func() { r.Shutdown() }()
	reopen := func() {
		r.Shutdown()
		r = dbMust(DurableRelayOpen(dir, session, "test"))
	}
	// As relayWithQueuedRecovery: the recovery of "original-turn", with its
	// inherited context, is queued ahead of "later-prompt".
	rtNoErr(r.InstallPromptContext("frozen handoff"))
	submitRelay(r, "original-turn", prompt("first task"))
	dbMust(r.ClaimPendingCommands(true))
	submitRelay(r, "later-prompt", prompt("second task"))
	reopen()

	id := "local-finish"
	target := core.RestartContinuationID("original-turn")
	var cmd core.RelayCommand = core.RelayCommandRecordNotice{Text: "note"}
	wantWork, wantJournal := []string{target, "later-prompt"}, []string{"queued", "notice", "started", "completed"}
	if command == "cancel" {
		cmd = r.OperationalState().TurnControls.Interrupt
		wantWork, wantJournal = []string{"later-prompt"}, []string{"queued", "interrupted", "completed"}
	}
	queued := core.RelayObservationCommandQueued{CommandID: id, Command: cmd, CreatedAtMs: 1}
	submit := func(requestID string) core.RelayResponseBody {
		return r.Handle(relayRequest(requestID, core.RelayRequestSubmit{CommandID: id, Command: cmd})).Body
	}
	check := func(where string) error {
		var journal []string
		for _, event := range retainedEvents(r) {
			switch observed := event.Observation.(type) {
			case core.RelayObservationCommandQueued:
				if observed.CommandID == id {
					journal = append(journal, "queued")
				}
			case core.RelayObservationCommandInterrupted:
				if observed.CommandID == target {
					journal = append(journal, "interrupted")
				}
			case core.RelayObservationNotice:
				if observed.Message == "note" {
					journal = append(journal, "notice")
				}
			case core.RelayObservationCommandStarted:
				if observed.CommandID == id {
					journal = append(journal, "started")
				}
			case core.RelayObservationCommandCompleted:
				if observed.CommandID == id {
					journal = append(journal, "completed")
				}
			default:
			}
		}
		var work []string
		if active := r.snapshot.ActivePrompt; active != nil {
			work = append(work, active.CommandID)
		}
		for _, entry := range r.snapshot.QueuedPrompts {
			work = append(work, entry.CommandID)
		}
		if !slices.Equal(journal, wantJournal) || !slices.Equal(work, wantWork) ||
			r.snapshot.HandledCommands[id].TerminalOrdinal == nil ||
			(command == "cancel" && r.snapshot.HandledCommands[target].TerminalOrdinal == nil) {
			return fmt.Errorf("%s: journal %v, work %v; want %v and %v", where, journal, work, wantJournal, wantWork)
		}
		return nil
	}

	if path == "legacy" {
		dbMust(r.appendRelayEvent(&id, queued))
		if fault == "fail" {
			before := r.snapshot.Clone()
			r.injectCommitWriteFault()
			finishErr := r.finishRelayLocalCommand(id)
			r.clearCommitFault()
			if finishErr == nil || !core.ValueEqual(r.snapshot, before) {
				return false, fmt.Errorf("a finish that rolled back changed the relay: %v", finishErr)
			}
		}
		reopen()
		return false, check("reopened")
	}
	if fault != "none" {
		r.injectCommitWriteFaultAfter(int(fault[len(fault)-1] - '0'))
	}
	var failed bool
	switch w.mutant {
	case "split-commits":
		_, appendErr := r.appendRelayEvent(&id, queued)
		failed = appendErr != nil || r.finishRelayLocalCommand(id) != nil
	case "no-effect":
		_, appendErr := r.appendRelayEvent(&id, queued)
		kind := core.RelayCommandKindOf(cmd)
		outcome := core.RelayCommandOutcome(core.RelayCommandOutcomeNoticeRecorded{})
		if command == "cancel" {
			outcome = core.RelayCommandOutcomeCancelled{}
		}
		if appendErr == nil {
			_, appendErr = r.appendRelayEvent(&id, core.RelayObservationCommandCompleted{CommandID: id, Command: &kind, Outcome: outcome})
		}
		failed = appendErr != nil
	default:
		_, failed = submit("request-1").(core.RelayResponseBodyError)
	}
	// The injected fault is consumed when a commit failed on purpose.
	consumed := fault != "none" && r.db.fault == nil
	r.clearCommitFault()
	handled, accepted := r.snapshot.HandledCommands[id]
	_, durable := r.db.committedSnapshot().HandledCommands[id]
	switch {
	case accepted && handled.TerminalOrdinal == nil:
		return false, fmt.Errorf("command accepted without its finish")
	case accepted != durable:
		return false, fmt.Errorf("the live relay (%v) and its committed snapshot (%v) disagree on acceptance", accepted, durable)
	case fault == "fail0" && accepted:
		return false, fmt.Errorf("a failed first commit left the command accepted")
	case failed && !consumed:
		return false, fmt.Errorf("the submit failed without the injected fault")
	case !failed && !accepted:
		return false, fmt.Errorf("an accepted response left no receipt")
	}
	// The retry is the same command: accepted once, or answered from its receipt.
	body, _ := submit("request-2").(core.RelayResponseBodyOk)
	if reply, ok := body.Payload.(core.RelayResponsePayloadAccepted); !ok || reply.CommandID != id || reply.Ordinal != r.snapshot.HandledCommands[id].AcceptedOrdinal {
		return false, fmt.Errorf("the retry answered %#v", body)
	}
	if err := check("live"); err != nil {
		return false, err
	}
	reopen()
	return consumed && failed && accepted, check("reopened")
}

func localFinishSystem(root, mutant string) *modelcheck.System[localFinishTrace] {
	return modelcheck.New(localFinishTrace{}).Actor(localFinishWriter{root, mutant}).
		Invariant("local_finish_durable", func(s localFinishTrace) error { return s.err })
}

func TestRelayLocalFinishAcrossRollbackRetryAndLegacyReopen(t *testing.T) {
	t.Parallel()
	sys := localFinishSystem(t.TempDir(), "")
	sys.Reachable("write_fails_after_durable_finish", func(s localFinishTrace) bool { return s.late })
	sys.Reachable("legacy_finish_rolls_back", func(s localFinishTrace) bool {
		return len(s.steps) == 3 && s.steps[1] == "legacy" && s.steps[2] == "fail"
	})
	if res := sys.Check(t, modelcheck.Options{}); res.Truncated {
		t.Fatal("local finish exploration truncated")
	}
}

func TestRelayLocalFinishMutantsAreCaught(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ mutant, want string }{
		{"split-commits", "accepted without its finish"},
		{"no-effect", "journal"},
	} {
		t.Run(tc.mutant, func(t *testing.T) {
			t.Parallel()
			res := localFinishSystem(t.TempDir(), tc.mutant).Explore(modelcheck.Options{StopOnProperty: "local_finish_durable", Workers: 1})
			v, ok := res.Violation("local_finish_durable")
			if !ok || !strings.Contains(v.Err.Error(), tc.want) {
				t.Fatalf("want violation containing %q, got %v", tc.want, v.Err)
			}
			t.Log(modelcheck.FormatViolation(v))
		})
	}
}

func TestFrontierOnlyEventsCommitWithoutStagingAndRestoreAckOnWriteFailure(t *testing.T) {
	temp := t.TempDir()
	relay := journalTestOpen(t, temp, session, "test")
	inProgress := acpschema.ToolCallStatusInProgress
	updates := []core.RelayObservation{
		core.RelayObservationSessionUpdate{Update: acpschema.SessionUpdate{
			Kind:     acpschema.SessionUpdateKindToolCall,
			ToolCall: &acpschema.ToolCall{ToolCallID: "frontier-tool", Title: "build", Status: &inProgress},
		}},
		core.RelayObservationNotice{Message: "notice"},
		core.RelayObservationNativeAgent{Event: core.NativeAgentEventUpdate{
			SessionID: "child",
			Update:    journalTestTextChunk("child output"),
		}},
	}
	for index, observation := range updates {
		previousDigest := relay.snapshot.LatestDigest
		journalTestRecord(t, relay, observation)
		if relay.snapshot.LatestOrdinal != uint64(index)+1 {
			t.Fatalf("latest ordinal %d, want %d", relay.snapshot.LatestOrdinal, index+1)
		}
		if relay.snapshot.LatestDigest == previousDigest {
			t.Fatalf("the digest did not move for observation %d", index)
		}
		if !core.ValueEqual(*relay.db.committedSnapshot(), relay.snapshot) {
			t.Fatalf("the committed snapshot differs from the relay's after observation %d", index)
		}
	}
	if len(relay.foregroundTools.Snapshot()) == 0 {
		t.Fatal("the tool call is not in flight")
	}
	if relay.timing.stageCloneUs != 0 {
		t.Fatalf("stage clone time %d, want 0", relay.timing.stageCloneUs)
	}
	if relay.timing.budgetSerializeUs != 0 {
		t.Fatalf("budget serialize time %d, want 0", relay.timing.budgetSerializeUs)
	}
	expectedOrdinal := relay.snapshot.LatestOrdinal
	expectedDigest := relay.snapshot.LatestDigest
	relay.Shutdown()
	relay = journalTestOpen(t, temp, session, "test")
	if relay.snapshot.LatestOrdinal != expectedOrdinal {
		t.Fatalf("reopened ordinal %d, want %d", relay.snapshot.LatestOrdinal, expectedOrdinal)
	}
	if relay.snapshot.LatestDigest != expectedDigest {
		t.Fatalf("reopened digest %s, want %s", relay.snapshot.LatestDigest, expectedDigest)
	}
	through := relay.LatestOrdinal()
	digest := relay.LatestDigest()
	acknowledgeRelay(relay, "frontier-ack", through)
	if relay.snapshot.AcknowledgedThrough != through {
		t.Fatalf("acknowledged through %d, want %d", relay.snapshot.AcknowledgedThrough, through)
	}
	if relay.snapshot.AcknowledgedDigest != digest {
		t.Fatalf("acknowledged digest %s, want %s", relay.snapshot.AcknowledgedDigest, digest)
	}
	relay.injectCommitWriteFault()
	if _, err := relay.RecordObservation(core.RelayObservationNotice{Message: "must roll back"}); err == nil {
		t.Fatal("the failed write was accepted")
	}
	if relay.snapshot.LatestOrdinal != through {
		t.Fatalf("latest ordinal %d after rollback, want %d", relay.snapshot.LatestOrdinal, through)
	}
	if relay.snapshot.LatestDigest != digest {
		t.Fatalf("latest digest %s after rollback, want %s", relay.snapshot.LatestDigest, digest)
	}
	if relay.snapshot.AcknowledgedThrough != through {
		t.Fatalf("acknowledged through %d after rollback, want %d", relay.snapshot.AcknowledgedThrough, through)
	}
	if relay.snapshot.AcknowledgedDigest != digest {
		t.Fatalf("acknowledged digest %s after rollback, want %s", relay.snapshot.AcknowledgedDigest, digest)
	}
}

func TestFrontierCommitSyncsCommittedCacheWhenCheckpointHoldFlushesDirtyNativeUse(t *testing.T) {
	temp := t.TempDir()
	relay := journalTestOpen(t, temp, session, "test")
	journalTestRecord(t, relay, core.RelayObservationSessionOpened{NativeSessionID: "native-1"})
	checkpointReason := "checkpoint"
	submitRelay(relay, "checkpoint-1", core.RelayCommandBeginCheckpoint{
		Reason:                     &checkpointReason,
		PreservesUncertainSteering: false,
	})
	claimed := journalTestClaim(t, relay)
	if len(claimed) != 1 {
		t.Fatalf("claimed %d commands, want 1", len(claimed))
	}
	if _, err := relay.RecordCheckpointReady("checkpoint-1"); err != nil {
		t.Fatal(err)
	}
	if relay.snapshot.CheckpointReadyThrough == nil {
		t.Fatal("the checkpoint is not ready")
	}

	// Queue a frontier-only notice behind the ready checkpoint hold.
	journalTestRecord(t, relay, core.RelayObservationNotice{Message: "buffered during checkpoint hold"})
	// Mutating native-use evidence spoils the cut and replays the buffered
	// notice before the explicit snapshot save; the committed cache must
	// capture both.
	if err := relay.MarkNativeSessionUsed(); err != nil {
		t.Fatal(err)
	}
	usedEvidence := func() {
		t.Helper()
		if !relay.snapshot.NativeSessionUsed {
			t.Fatal("the native session is not marked used")
		}
		evidence := relay.snapshot.NativeUseEvidence
		if evidence == nil || evidence.Usage != core.NativeSessionUseUsed {
			t.Fatalf("native use evidence %+v", evidence)
		}
	}
	usedEvidence()
	if !core.ValueEqual(*relay.db.committedSnapshot(), relay.snapshot) {
		t.Fatal("the committed snapshot differs from the relay's")
	}

	// Both a rolled-back write and a fatal sync failure afterward must
	// preserve the committed native-use evidence.
	relay.injectCommitWriteFault()
	if _, err := relay.RecordObservation(core.RelayObservationNotice{Message: "rolled back after native use"}); err == nil {
		t.Fatal("the failed write was accepted")
	}
	usedEvidence()
	relay.injectCommitSyncFault()
	if _, err := relay.RecordObservation(core.RelayObservationNotice{Message: "sync failure after native use"}); err == nil {
		t.Fatal("the failed sync was accepted")
	}
	usedEvidence()
}

func TestPreparedRestartJournalAndCheckpoint(t *testing.T) {
	root := t.TempDir()

	id := core.RestartContinuationID("task-root")
	history := core.HiddenPromptContextBlock("historical task")
	cmd := core.RelayCommandPrompt{PreparedRestart: true, Prompt: []acpschema.ContentBlock{
		history,
		{Kind: acpschema.ContentBlockKindImage, Image: &acpschema.ImageContent{Data: "aW1hZ2U=", MimeType: "image/png"}},
		journalTestTextBlock(core.RestartRecoveryNote),
	}}
	content := make([]json.RawMessage, len(cmd.Prompt))
	for i, block := range cmd.Prompt {
		content[i] = rtMust(core.SerdeJSON(block))
	}
	seed := core.RestoredRelaySeed{
		EventFrontier:       7,
		EventFrontierDigest: strings.Repeat("a", 64),
		QueuedPrompts:       []core.CanonicalQueuedPrompt{{CommandID: id, Content: content, PreparedRestart: true}},
	}
	seed.Mailbox = &core.CanonicalMailbox{QuotaInput: core.CanonicalQuotaInput{
		Claimed:              map[string][]json.RawMessage{id: {json.RawMessage(`{"type":"text","text":"older task"}`)}},
		FrozenPromptContexts: map[string]string{id: "frozen handoff"},
	}}
	rtNoErr(os.WriteFile(core.RestoredRelaySeedPath(root), rtMust(json.Marshal(seed)), 0o644))
	relay := journalTestOpen(t, root, session, "1.0.0")
	relay.Shutdown()
	relay = journalTestOpen(t, root, session, "1.0.0")
	queued, err := relay.liveSyncQueuedPrompts(relay.snapshot.QueuedPrompts)
	if err != nil || len(queued) != 1 || queued[0].CommandID != id {
		t.Fatalf("queue %+v: %v", queued, err)
	}
	restored, err := queued[0].RelayCommand()
	if err != nil || !reflect.DeepEqual(restored, cmd) {
		t.Fatalf("restored %+v: %v", restored, err)
	}
	journalTestSessionConfigured(t, relay)
	journalTestClaim(t, relay)
	relay.Shutdown()
	relay = journalTestOpen(t, root, session, "1.0.0")
	journalTestSessionConfigured(t, relay)
	claimed := journalTestClaim(t, relay)
	if len(claimed) != 1 || claimed[0].CommandID != core.RestartContinuationID(id) || !reflect.DeepEqual(claimed[0].Command, cmd) {
		t.Fatalf("retry %+v", claimed)
	}
	rtMust(relay.RecordCommandCompleted(claimed[0].CommandID, core.RelayCommandOutcomePrompt{StopReason: core.QuotaStopReason}))
	want := append([]acpschema.ContentBlock{journalTestTextBlock("older task"), core.HiddenPromptContextBlock("frozen handoff")}, cmd.Prompt...)
	submitRelay(relay, "quota-retry-prompt", core.RelayCommandPrompt{Prompt: core.PromptBlocks()})
	retry := journalTestClaim(t, relay)
	if len(retry) != 1 || retry[0].HiddenPromptContext != nil {
		t.Fatalf("quota retry %+v", retry)
	}
	if got := retry[0].QuotaInterruptedInput; !reflect.DeepEqual(got, want) {
		t.Fatalf("quota replay %s, want %s", rtMust(core.SerdeJSON(got)), rtMust(core.SerdeJSON(want)))
	}
}

// A command outcome is published when its journal event commits. A write that
// settlement runs afterwards reports its own failure without taking the
// outcome back, and the dispatch machine has already seen the outcome.
func TestTerminalPublicationPrecedesSettlementFailure(t *testing.T) {
	for _, tc := range []struct {
		name            string
		commitsToAllow  int
		wantPublication bool
	}{
		{"settlement write fails after publication", 1, true},
		{"outcome write fails before publication", 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			relay := journalTestOpen(t, root, session, "1.0.0")
			journalTestSessionConfigured(t, relay)
			commandID := "prompt-first"
			submitRelay(relay, commandID, prompt("Do the work"))
			if claimed := journalTestClaim(t, relay); len(claimed) != 1 || claimed[0].CommandID != commandID {
				t.Fatalf("claimed %+v", claimed)
			}
			if relay.snapshot.ActivityWasIdle == nil || *relay.snapshot.ActivityWasIdle {
				t.Fatal("an in-flight command must leave the activity clock busy, so completing it settles with a write")
			}

			// The machine owns its snapshot, so it shows what the dispatch
			// decision saw rather than the relay's live memory.
			machine := core.NewDispatchMachine(relay.snapshot.Clone())
			wantFrontier := machine.Snapshot().LatestOrdinal
			kind := core.RelayCommandKindOf(relay.snapshot.Dispatches[commandID].Command)
			outcome := core.RelayObservationCommandCompleted{
				Command:   &kind,
				CommandID: commandID,
				Outcome:   core.RelayCommandOutcomePrompt{StopReason: "end_turn"},
			}
			if err := relay.prepareJournalAppend(&commandID, outcome); err != nil {
				t.Fatal(err)
			}
			event := dbMust(relay.prepareRelayEvent(&commandID, outcome, core.MailboxAckNone))

			relay.injectCommitWriteFaultAfter(tc.commitsToAllow)
			ordinal, err := relay.commitPreparedRelayEvent(&machine, event, core.MailboxAckNone)
			if err == nil || ordinal != 0 {
				t.Fatalf("commitPreparedRelayEvent returned ordinal %d, error %v", ordinal, err)
			}
			if relay.db.fault != nil {
				t.Fatal("the injected write fault did not fire")
			}

			terminal := func(snapshot *core.RelaySnapshot) *uint64 {
				return snapshot.HandledCommands[commandID].TerminalOrdinal
			}
			var want *uint64
			if tc.wantPublication {
				want = &event.Ordinal
				wantFrontier = event.Ordinal
			}
			rtEqual(t, machine.Snapshot().LatestOrdinal, wantFrontier)
			rtEqual(t, terminal(machine.Snapshot()), want)
			// The machine's snapshot is the published outcome alone: the idle
			// clock settlement tried to write is not part of it.
			if idle := machine.Snapshot().ActivityWasIdle; idle == nil || *idle {
				t.Fatalf("machine activity clock %v includes the settlement write", idle)
			}
			rtEqual(t, terminal(&relay.snapshot), want)
			rtEqual(t, terminal(relay.db.committedSnapshot()), want)

			// A reopened relay recovers an unfinished command with its own
			// event at the same ordinal, so the journal is checked by digest.
			relay.Shutdown()
			reopened := journalTestOpen(t, root, session, "1.0.0")
			durable := slices.ContainsFunc(retainedEvents(reopened), func(stored core.RelayEvent) bool {
				return stored.Ordinal == event.Ordinal && stored.Digest == event.Digest
			})
			if durable != tc.wantPublication {
				t.Fatalf("outcome event durable after reopen: %v, want %v", durable, tc.wantPublication)
			}
		})
	}
}

// Every prepared event, single or batched, reports its journal result to the
// dispatch machine whether the write succeeds or rolls back. A machine left
// with a pending commit panics on its next step.
func TestPreparedEventsReportTheJournalResultToTheMachine(t *testing.T) {
	for _, kind := range []string{"frontier notice", "session opened", "retirement batch"} {
		for _, rollback := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s rollback=%t", kind, rollback), func(t *testing.T) {
				relay := journalTestOpen(t, t.TempDir(), session, "1.0.0")
				journalTestSessionConfigured(t, relay)
				machine := core.NewDispatchMachine(relay.snapshot.Clone())
				before := relay.snapshot.LatestOrdinal
				batch := relay.newRelayEventBatch()
				var event core.RelayEvent
				switch kind {
				case "frontier notice":
					event = dbMust(relay.prepareRelayEvent(nil, core.RelayObservationNotice{Message: "update"}, core.MailboxAckNone))
				case "session opened":
					event = dbMust(relay.prepareRelayEvent(nil, core.RelayObservationSessionOpened{NativeSessionID: "native"}, core.MailboxAckNone))
				default:
					rtMust(relay.stageRelayEvent(&batch, nil, core.RelayObservationConfigurationRetired{Keys: []string{"model"}}))
				}
				if rollback {
					relay.injectCommitWriteFault()
				}
				var err error
				if kind == "retirement batch" {
					_, err = relay.commitRelayEventBatch(&machine, &batch)
				} else {
					_, err = relay.commitPreparedRelayEvent(&machine, event, core.MailboxAckNone)
				}
				if (err != nil) != rollback || relay.db.fault != nil {
					t.Fatalf("commit returned %v, pending fault %v", err, relay.db.fault)
				}
				want := before + 1
				if rollback {
					want = before
					rtEqual(t, relay.snapshot.LatestOrdinal, before)
				}
				rtEqual(t, machine.Snapshot().LatestOrdinal, want)
				defer func() {
					if recovered := recover(); recovered != nil {
						t.Fatalf("the machine never heard the journal result: %v", recovered)
					}
				}()
				core.DispatchStep(&machine, core.DispatchEventSelectShellStarts{})
			})
		}
	}
}

// journalTestCommandNotices returns the notices recorded for commandID and
// the ordinal of its terminal event (0 before it ends).
func journalTestCommandNotices(relay *DurableRelay, commandID string) (notices []core.RelayEvent, terminal uint64) {
	for _, event := range retainedEvents(relay) {
		if event.CommandID == nil || *event.CommandID != commandID {
			continue
		}
		switch event.Observation.(type) {
		case core.RelayObservationNotice:
			notices = append(notices, event)
		case core.RelayObservationCommandCompleted:
			terminal = event.Ordinal
		default:
		}
	}
	return notices, terminal
}

func TestCompletionNoticePrecedesItsTerminalEventAndSurvivesAFirstAppendFailure(t *testing.T) {
	for _, row := range []struct {
		name    string
		command core.RelayCommand
		outcome core.RelayCommandOutcome
		want    string
		prepare func(*testing.T, *DurableRelay)
	}{
		{"SetConfig", setConfig("model", "new-model"), core.RelayCommandOutcomeConfigured{}, "model set to new-model",
			func(t *testing.T, relay *DurableRelay) {
				runtimeRelayRecordAcceptedModel(t, relay, runtimeRelayModelOption("new-model", [2]string{"new-model", "New"}), "new-model")
			}},
		{"SessionMode", core.RelayCommandSetSessionMode{ModeID: "plan"}, core.RelayCommandOutcomeSessionModeSet{}, "Session mode: plan", nil},
		{"RestoreExecutionMode", core.RelayCommandRestoreExecutionMode{}, core.RelayCommandOutcomeConfigured{}, "Execution policy restored", nil},
		{"GoalControl", core.RelayCommandGoalControl{Action: core.GoalControlActionPause}, core.RelayCommandOutcomeGoalControlled{}, "Goal: pause", nil},
	} {
		t.Run(row.name, func(t *testing.T) {
			temp := t.TempDir()
			relay := journalTestOpen(t, temp, session, "test")
			submitRelay(relay, "setting-command", row.command)
			journalTestClaim(t, relay)
			if row.prepare != nil {
				row.prepare(t, relay)
			}
			before := relay.LatestOrdinal()
			relay.injectCommitWriteFault()
			if _, err := relay.RecordCommandCompleted("setting-command", row.outcome); err == nil {
				t.Fatal("the injected first append did not fail the completion")
			}
			if notices, terminal := journalTestCommandNotices(relay, "setting-command"); len(notices) != 0 || terminal != 0 ||
				relay.LatestOrdinal() != before || relay.snapshot.HandledCommands["setting-command"].TerminalOrdinal != nil {
				t.Fatalf("a failed first append left %d notices, terminal %d, latest %d (was %d)", len(notices), terminal, relay.LatestOrdinal(), before)
			}
			journalTestComplete(t, relay, "setting-command", row.outcome)
			for _, reopened := range []bool{false, true} {
				if reopened {
					relay.Shutdown()
					relay = journalTestOpen(t, temp, session, "test")
				}
				notices, terminal := journalTestCommandNotices(relay, "setting-command")
				if len(notices) != 1 || terminal == 0 || notices[0].Ordinal >= terminal {
					t.Fatalf("reopened=%v: %d notices, terminal %d", reopened, len(notices), terminal)
				}
				notice := notices[0].Observation.(core.RelayObservationNotice)
				if notice.Message != row.want || notice.Words == nil || notice.Words.English() != row.want {
					t.Fatalf("reopened=%v: notice %q words %v, want %q", reopened, notice.Message, notice.Words, row.want)
				}
			}
		})
	}
}

func TestRestartInterruptionPromotesQueuedWorkOnlyWhenTheBridgeIsReady(t *testing.T) {
	// Interrupt a setting, not a prompt. A prompt's restart continuation
	// would independently block promotion until the bridge is ready.
	for _, row := range []struct {
		name           string
		reason         core.OutcomeReason
		ready, promote bool
	}{
		{"restart and ready", core.OutcomeReasonWorkerRestarted, true, true},
		{"restart and not ready", core.OutcomeReasonWorkerRestarted, false, false},
		{"other reason and not ready", core.OutcomeReasonRequestedCancellation, false, true},
	} {
		t.Run(row.name, func(t *testing.T) {
			relay := journalTestOpen(t, t.TempDir(), session, "test")
			relay.setAcpReady(true)
			submitRelay(relay, "setting-command", setConfig("model", "new-model"))
			journalTestClaim(t, relay)
			submitRelay(relay, "later-turn-1", prompt("next"))
			rtEqual(t, queuedCommandIDs(relay), []string{"later-turn-1"})
			if !row.ready {
				relay.ClearAcpReadiness()
			}
			if _, err := relay.RecordCommandInterrupted("setting-command", row.reason, "interrupted"); err != nil {
				t.Fatal(err)
			}
			if row.promote {
				if active := relay.snapshot.ActivePrompt; active == nil || active.CommandID != "later-turn-1" {
					t.Fatalf("expected queued prompt to start, got %+v", active)
				}
			} else {
				rtEqual(t, queuedCommandIDs(relay), []string{"later-turn-1"})
			}
		})
	}
}

func TestMailboxSteerAckRetriesSameLeaseAfterWriteFailure(t *testing.T) {
	r := rtMust(openRelayForHarness(t, t.TempDir(), session, "test", core.HarnessKindDsh, nil))
	r.SetSteeringSupported(rtBool(true))
	r.SetAutomaticSteering(true)
	r.setAcpReady(true)
	queuePrompt(t, r, "prompt-first", "work")
	rtEqual(t, len(rtMust(r.ClaimPendingCommands(true))), 1)
	event := mailboxFixtureEvent("steer-retry", true)
	submitRelay(r, "deliver-mailbox", core.RelayCommandDeliverMailboxEvent{Event: event})
	steer := rtMust(r.ClaimPendingMailboxSteer(true))
	if steer == nil {
		t.Fatal("missing steer")
	}
	before := r.LatestOrdinal()
	rtEqual(t, rtMust(r.AckMailboxSteer("stale", steer.ActivePromptID)), false)
	r.injectCommitWriteFault()
	if ok, err := r.AckMailboxSteer(steer.LeaseID, steer.ActivePromptID); ok || err == nil || r.db.fault != nil {
		t.Fatalf("expected a failed write, got ack %v, error %v", ok, err)
	}
	rtEqual(t, r.LatestOrdinal(), before)
	rtEqual(t, r.snapshot.PendingMailboxEvents, []core.MailboxEvent{event})
	if rtMust(r.ClaimPendingMailboxSteer(true)) != nil {
		t.Fatal("failed ack allowed a second claim")
	}
	rtEqual(t, rtMust(r.AckMailboxSteer(steer.LeaseID, steer.ActivePromptID)), true)
	rtEqual(t, r.snapshot.SteeredPromptContexts[steer.ActivePromptID], steer.Prompt)
	rtEqual(t, rtMust(r.AckMailboxSteer(steer.LeaseID, steer.ActivePromptID)), false)
}

func TestQuiescedHookAckPreservesLocalLeaseUntilReturn(t *testing.T) {
	r := journalTestOpen(t, t.TempDir(), session, "test")
	event := mailboxFixtureEvent("local-hook", false)
	submitRelay(r, "deliver-mailbox", core.RelayCommandDeliverMailboxEvent{Event: event})
	_, _, id := requestMailboxDrainForTest(t, r, "drain-mailbox")
	if id == nil {
		t.Fatal("missing hook lease")
	}
	before := r.LatestOrdinal()
	op := "suspend"
	r.setQuiescedOperation(&op)
	if _, err := r.ackMailbox(*id); err == nil {
		t.Fatal("ack while quiesced succeeded")
	}
	r.setQuiescedOperation(nil)
	if r.activeHookLease == nil || r.activeHookLease.LeaseID != *id {
		t.Fatal("quiescence discarded the hook lease")
	}
	rtNoErr(r.returnMailboxHookLease(core.MailboxHookLeaseReturnReasonTimeout))
	rtEqual(t, rtMust(r.ackMailbox(*id)), core.RelayResponsePayloadMailboxAcknowledged{Acknowledged: false})
	rtEqual(t, r.LatestOrdinal(), before)
	rtEqual(t, r.snapshot.PendingMailboxEvents, []core.MailboxEvent{event})
}

func TestDurableHookLeaseReturnRetriesAfterWriteFailure(t *testing.T) {
	r := journalTestOpen(t, t.TempDir(), session, "test")
	event := mailboxFixtureEvent("legacy-hook", false)
	submitRelay(r, "deliver-mailbox", core.RelayCommandDeliverMailboxEvent{Event: event})
	lease := core.MailboxHookLease{
		LeaseID: "legacy", Events: []core.MailboxEvent{event}, HookEvent: "PostToolBatch",
		ExpiresAtMs: time.Now().Add(time.Hour).UnixMilli(),
	}
	rtMust(r.appendRelayEvent(nil, core.RelayObservationMailboxHookLeaseCreated{Lease: lease}))
	before := r.LatestOrdinal()
	// Only a live local hook can acknowledge mail. A legacy lease must be returned through the journal.
	rtEqual(t, rtMust(r.ackMailbox(lease.LeaseID)), core.RelayResponsePayloadMailboxAcknowledged{Acknowledged: false})
	r.injectCommitWriteFault()
	if err := r.returnMailboxHookLease(core.MailboxHookLeaseReturnReasonWorkerRestart); err == nil || r.db.fault != nil {
		t.Fatal("expected a failed lease return write")
	}
	rtEqual(t, r.LatestOrdinal(), before)
	rtEqual(t, r.snapshot.MailboxHookLease, &lease)
	rtNoErr(r.returnMailboxHookLease(core.MailboxHookLeaseReturnReasonWorkerRestart))
	if r.snapshot.MailboxHookLease != nil || r.LatestOrdinal() <= before {
		t.Fatal("retry did not publish a durable lease return")
	}
	rtEqual(t, r.snapshot.PendingMailboxEvents, []core.MailboxEvent{event})
}

func TestMailboxSteerClaimRereadsHookLeaseAfterPreflightAndDurableExpiry(t *testing.T) {
	r := rtMust(openRelayForHarness(t, t.TempDir(), session, "test", core.HarnessKindDsh, nil))
	t.Cleanup(r.Shutdown)
	r.SetSteeringSupported(rtBool(true))
	r.SetAutomaticSteering(true)
	r.setAcpReady(true)
	queuePrompt(t, r, "prompt-first", "work")
	rtEqual(t, len(rtMust(r.ClaimPendingCommands(true))), 1)
	event := mailboxFixtureEvent("leased-wake", true)
	submitRelay(r, "deliver-mailbox", core.RelayCommandDeliverMailboxEvent{Event: event})
	lease := core.MailboxHookLease{
		LeaseID: "durable", Events: []core.MailboxEvent{event}, HookEvent: "PostToolBatch",
		ExpiresAtMs: 1,
	}
	rtMust(r.appendRelayEvent(nil, core.RelayObservationMailboxHookLeaseCreated{Lease: lease}))
	before := r.LatestOrdinal()
	heldLease := func() bool { return r.snapshot.MailboxHookLease != nil }

	// The lease is past its deadline, but a claim the preflight refuses must not expire it.
	if rtMust(r.ClaimPendingMailboxSteer(false)) != nil || !heldLease() || r.LatestOrdinal() != before {
		t.Fatal("a refused claim expired the hook lease")
	}
	// A failed durable return reports the error and leaves the lease for the retry.
	r.injectCommitWriteFault()
	if steer, err := r.ClaimPendingMailboxSteer(true); steer != nil || err == nil || r.db.fault != nil {
		t.Fatalf("expected a failed lease return, got steer %v, error %v", steer, err)
	}
	if !heldLease() || r.activeMailboxSteer != nil || r.LatestOrdinal() != before {
		t.Fatal("a failed lease return changed the lease or claimed a steer")
	}
	// The retry reads the returned lease in the same call and steers the returned mail.
	steer := rtMust(r.ClaimPendingMailboxSteer(true))
	if steer == nil || heldLease() || r.LatestOrdinal() <= before {
		t.Fatalf("retry did not return the lease durably and steer: %v", steer)
	}
	rtEqual(t, steer.Prompt, []acpschema.ContentBlock{relayTextBlock(core.RenderMailboxEvents([]core.MailboxEvent{event}))})
}

func TestMailboxSteerReleaseSuppressionIsScopedToTheLeasedPrompt(t *testing.T) {
	r := rtMust(openRelayForHarness(t, t.TempDir(), session, "test", core.HarnessKindDsh, nil))
	t.Cleanup(r.Shutdown)
	r.SetSteeringSupported(rtBool(true))
	r.SetAutomaticSteering(true)
	r.setAcpReady(true)
	queuePrompt(t, r, "prompt-first", "work")
	rtEqual(t, len(rtMust(r.ClaimPendingCommands(true))), 1)
	first := mailboxFixtureEvent("first-wake", true)
	submitRelay(r, "deliver-first", core.RelayCommandDeliverMailboxEvent{Event: first})

	// With no lease, a release changes nothing and does not suppress the prompt.
	rtNoErr(r.ReleaseMailboxSteer("", ""))
	steer := rtMust(r.ClaimPendingMailboxSteer(true))
	if steer == nil {
		t.Fatal("a release without a lease suppressed steering")
	}
	// The empty lease ID releases whichever lease is held and suppresses retries on its prompt.
	rtNoErr(r.ReleaseMailboxSteer("", ""))
	if r.activeMailboxSteer != nil || rtMust(r.ClaimPendingMailboxSteer(true)) != nil {
		t.Fatal("a wildcard release kept the lease or allowed a retry on the same prompt")
	}
	rtEqual(t, r.snapshot.PendingMailboxEvents, []core.MailboxEvent{first})

	// The turn ends, the pending mail starts its own turn, and steering resumes there.
	finishPrompt(r, "prompt-first")
	claimed := rtMust(r.ClaimPendingCommands(true))
	rtEqual(t, len(claimed), 1)
	rtEqual(t, claimed[0].Command, core.RelayCommandMailboxWake{Events: []core.MailboxEvent{first}})
	second := mailboxFixtureEvent("second-wake", true)
	submitRelay(r, "deliver-second", core.RelayCommandDeliverMailboxEvent{Event: second})
	next := rtMust(r.ClaimPendingMailboxSteer(true))
	if next == nil || next.ActivePromptID != claimed[0].CommandID {
		t.Fatalf("suppression outlived the prompt it was set for: %v", next)
	}
	rtEqual(t, next.Prompt, []acpschema.ContentBlock{relayTextBlock(core.RenderMailboxEvents([]core.MailboxEvent{second}))})
}

func TestCodexWakePartitionIsChosenAfterDurableHookLeaseExpiry(t *testing.T) {
	r := rtMust(openRelayForHarness(t, t.TempDir(), session, "test", core.HarnessKindCodex, nil))
	setVerdictHarness(t, r, core.HarnessKindCodex)
	r.setAcpReady(true)
	journalTestSessionConfigured(t, r)
	r.checkpointOnly = true // hold promotion until the lease exists
	peer := core.MailboxEvent{Key: "peer-quiet", Source: "peer", CreatedAtMs: 1, Body: core.MailboxEventBodyPlainText{Text: "older peer note"}}
	parentQuiet := mailboxFixtureEvent("parent-quiet", false)
	parentWake := mailboxFixtureEvent("parent-wake", true)
	laterQuiet := mailboxFixtureEvent("later-quiet", false)
	for _, event := range []core.MailboxEvent{peer, parentQuiet, parentWake, laterQuiet} {
		submitRelay(r, "deliver-"+event.Key, core.RelayCommandDeliverMailboxEvent{Event: event})
	}
	// The batch hook holds all pending mail until its durable return.
	pending := core.DeepClone(r.snapshot.PendingMailboxEvents)
	lease := core.MailboxHookLease{LeaseID: "expired", Events: pending, HookEvent: "PostToolBatch", ExpiresAtMs: 1}
	rtMust(r.appendRelayEvent(nil, core.RelayObservationMailboxHookLeaseCreated{Lease: lease}))
	before := r.LatestOrdinal()
	r.checkpointOnly = false

	// A failed return must leave the lease intact and queue no wake.
	r.injectCommitWriteFault()
	if _, started, err := r.promoteNextQueuedCommand(); started || err == nil || r.db.fault != nil {
		t.Fatalf("expected a failed lease expiry, got started %v, error %v", started, err)
	}
	if r.LatestOrdinal() != before || len(r.snapshot.Dispatches) != 0 {
		t.Fatal("a failed expiry wrote to the journal")
	}
	rtEqual(t, r.snapshot.MailboxHookLease, &lease)

	// On retry the first wake selects parent mail, including quiet messages
	// on either side. The older peer note stays pending.
	ordinal, started, err := r.promoteNextQueuedCommand()
	rtNoErr(err)
	if !started || r.snapshot.MailboxHookLease != nil || ordinal <= before {
		t.Fatalf("retry did not expire the lease and start the wake: ordinal %d, started %v", ordinal, started)
	}
	events := retainedEvents(r)
	last := events[len(events)-1]
	rtEqual(t, ordinal, last.Ordinal)
	start, ok := last.Observation.(core.RelayObservationCommandStarted)
	if !ok || !core.CarriesMailboxWake(start.CommandID) {
		t.Fatalf("expected a mailbox wake start, got %+v", last.Observation)
	}
	rtEqual(t, len(r.snapshot.Dispatches), 1)
	dispatch := r.snapshot.Dispatches[start.CommandID]
	rtEqual(t, dispatch.State, core.RelayDispatchStatePending)
	rtEqual(t, dispatch.Command, core.RelayCommandMailboxWake{Events: []core.MailboxEvent{parentQuiet, parentWake, laterQuiet}})
	rtEqual(t, r.snapshot.PendingMailboxEvents, []core.MailboxEvent{peer})
}

func TestPrepareRelayEventOnStagedMailboxBatch(t *testing.T) {
	// No journal attached. Stage one record without advancing the live relay.
	r := DurableRelay{snapshot: core.NewRelaySnapshot(session)}
	base := core.NewRelaySnapshot(session)
	first := rtMust(r.prepareRelayEvent(nil, core.RelayObservationWarning{Message: "batch"}, core.MailboxAckNone))
	if err := core.ApplyRelayEvent(&base, &first); err != nil {
		t.Fatal(err)
	}
	hook := mailboxFixtureEvent("hook", true)
	steer := mailboxFixtureEvent("steer", true)
	steering := &core.MailboxHookSteering{CommandID: "cmd", ActivePromptID: "active", QueuedPromptID: "queued"}
	r.activeHookLease = &core.MailboxHookLease{Events: []core.MailboxEvent{hook}, Steering: steering}
	r.activeMailboxSteer = &activeMailboxSteer{events: []core.MailboxEvent{steer}}

	z, a := core.SubagentFinishedKeyPrefix+"z", core.SubagentFinishedKeyPrefix+"a"
	wake := core.RelayObservationCommandQueued{CommandID: "wake", Command: core.RelayCommandMailboxWake{
		Events: []core.MailboxEvent{mailboxFixtureEvent(z, true), steer, mailboxFixtureEvent(a, true)},
	}}
	delivery := core.RelayObservationMailboxEventsDelivered{Path: core.MailboxDeliveryPathToolHook, EventKeys: []string{z, hook.Key, a}}
	seen := map[string]bool{}
	check := func(obs core.RelayObservation, owner, other core.MailboxLeaseAck) core.RelayObservation {
		t.Helper()
		for _, ack := range []core.MailboxLeaseAck{core.MailboxAckNone, other} {
			if _, err := r.prepareRelayEventOn(&base, nil, obs, ack); err == nil {
				t.Fatalf("%T accepted despite lease with ack %d", obs, ack)
			}
		}
		event := rtMust(r.prepareRelayEventOn(&base, nil, obs, owner))
		rtEqual(t, event.Ordinal, first.Ordinal+1)
		return event.Observation
	}
	checkPins := func(pins []core.FinishedKeyPin) {
		t.Helper()
		rtEqual(t, len(pins), 2)
		for i, key := range []string{z, a} {
			rtEqual(t, pins[i].EventKey, key)
			id := pins[i].PinID
			if !strings.HasPrefix(id, "pin-") || seen[id] {
				t.Fatalf("expected fresh pin, got %q", id)
			}
			seen[id] = true
		}
	}
	checkPins(check(wake, core.MailboxAckSteer, core.MailboxAckHook).(core.RelayObservationCommandQueued).FinishedKeyPins)
	checkPins(check(delivery, core.MailboxAckHook, core.MailboxAckSteer).(core.RelayObservationMailboxEventsDelivered).FinishedKeyPins)
	check(core.RelayObservationMailboxEventsDelivered{Path: core.MailboxDeliveryPathToolHook, Steering: steering}, core.MailboxAckHook, core.MailboxAckSteer)
	rtEqual(t, r.snapshot.LatestOrdinal, uint64(0))
	rtEqual(t, base.LatestOrdinal, first.Ordinal)
}

func TestPrepareRelayEventOnStagedTurn(t *testing.T) {
	r := DurableRelay{snapshot: core.NewRelaySnapshot("session"), verdictClient: &VerdictClient{}}
	batch := r.newRelayEventBatch()
	chunk := core.RelayObservationSessionUpdate{Update: journalTestTextChunk("text")}
	first := rtMust(r.stageRelayEvent(&batch, nil, chunk))
	base := batch.current().Clone()
	prepare := func(id *string, obs core.RelayObservation) core.RelayEvent {
		return rtMust(r.prepareRelayEventOn(&base, id, obs, core.MailboxAckNone))
	}

	// The reply is open only in the batch. Classification follows the live worker.
	base.ManagedSubagent = true
	next := prepare(nil, chunk)
	rtEqual(t, next.Ordinal, first+1)
	reply := next.Observation.(core.RelayObservationSessionUpdate)
	rtEqual(t, reply.ReplyItem, fmt.Sprintf("agent:%d", first))
	rtEqual(t, reply.Unrated, false)

	question := core.ParkQuestionCommandID(1)
	base.ActivePrompt = &core.ActiveRelayPrompt{CommandID: question, StartedAtMs: 20}
	base.HandledCommands[question] = core.HandledRelayCommand{AcceptedOrdinal: 2}
	// The live relay has no active prompt. Both the owner and quietness
	// must come from the same staged turn.
	answer := prepare(nil, chunk)
	rtEqual(t, answer.CommandID, &question)
	quiet := answer.Observation.(core.RelayObservationSessionUpdate)
	rtEqual(t, quiet.Quiet, true)
	rtEqual(t, quiet.ReplyItem, "")
	other := "other"
	rtEqual(t, prepare(&other, chunk).CommandID, &other)
	rtEqual(t, prepare(nil, core.RelayObservationNotice{Message: "note"}).CommandID, (*string)(nil))
	done := prepare(&question, core.RelayObservationCommandCompleted{CommandID: question, Outcome: journalTestEndTurn()})
	rtEqual(t, done.Observation.(core.RelayObservationCommandCompleted).Outcome.(core.RelayCommandOutcomePrompt).Quiet, true)

	// Only a different tool begins work, even if a progress update
	// renames the park call. The staged receipt owns the work marker.
	call := parkCall()
	prepare(nil, core.RelayObservationSessionUpdate{Update: call})
	progress := acpschema.SessionUpdate{Kind: acpschema.SessionUpdateKindToolCallUpdate,
		ToolCallUpdate: &acpschema.ToolCallUpdate{ToolCallID: call.ToolCall.ToolCallID, Title: &other}}
	continued := prepare(nil, core.RelayObservationSessionUpdate{Update: progress})
	rtEqual(t, continued.Observation.(core.RelayObservationSessionUpdate).Quiet, true)
	r.snapshot.ActivePrompt = &core.ActiveRelayPrompt{CommandID: question, StartedAtMs: 10}
	r.snapshot.HandledCommands[question] = core.HandledRelayCommand{AcceptedOrdinal: 1}
	r.snapshot.ParkInquiry = &core.ParkInquiry{Worked: true}
	work := prepare(nil, core.RelayObservationSessionUpdate{Update: toolCallUpdate()})
	rtEqual(t, work.Observation.(core.RelayObservationSessionUpdate).ParkWork, &core.ParkWork{CommandID: question, AcceptedOrdinal: 2, StartedAtMs: 20})
}
