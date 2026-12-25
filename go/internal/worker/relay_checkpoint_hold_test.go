// Port of mj-worker/src/relay/checkpoint_hold_tests.rs.
//
// The worker holds its own journal writes while a checkpoint barrier holds
// its cut (campaign finding I2-3).

package worker

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	acpschema "github.com/BrokkAi/acp-go/schema"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func holdNotification(t *testing.T, text string) acpschema.SessionUpdate {
	t.Helper()
	encoded, err := json.Marshal(map[string]any{"sessionUpdate": "session_info_update", "title": text})
	if err != nil {
		t.Fatal(err)
	}
	var update acpschema.SessionUpdate
	if err := json.Unmarshal(encoded, &update); err != nil {
		t.Fatal(err)
	}
	return update
}

func holdAgentOutput(text string) acpschema.SessionUpdate {
	return acpschema.SessionUpdate{
		Kind:              acpschema.SessionUpdateKindAgentMessageChunk,
		AgentMessageChunk: &acpschema.ContentChunk{Content: relayTextBlock(text)},
	}
}

func holdJournal(t *testing.T, relay *DurableRelay) []core.RelayEvent {
	t.Helper()
	events, err := relay.EventsAfter(0, core.RelayEventGenesisDigest)
	if err != nil {
		t.Fatal(err)
	}
	return events
}

func holdNoticeOrdinal(t *testing.T, relay *DurableRelay, text string) (uint64, bool) {
	t.Helper()
	for _, event := range holdJournal(t, relay) {
		if notice, ok := event.Observation.(core.RelayObservationNotice); ok && notice.Message == text {
			return event.Ordinal, true
		}
	}
	return 0, false
}

// holdNoticeAt is notice_ordinal(..).unwrap(): the notice must be journaled.
func holdNoticeAt(t *testing.T, relay *DurableRelay, text string) uint64 {
	t.Helper()
	ordinal, found := holdNoticeOrdinal(t, relay, text)
	if !found {
		t.Fatalf("notice %q is not journaled", text)
	}
	return ordinal
}

func holdTitleRecorded(t *testing.T, relay *DurableRelay, text string) bool {
	t.Helper()
	return slices.ContainsFunc(holdJournal(t, relay), func(event core.RelayEvent) bool {
		encoded, err := json.Marshal(event.Observation)
		if err != nil {
			t.Fatal(err)
		}
		return strings.Contains(string(encoded), text)
	})
}

func holdConfigured(t *testing.T, root string) *DurableRelay {
	t.Helper()
	relay, err := openRelay(t, root, session, "1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := relay.RecordObservation(core.RelayObservationSessionOpened{NativeSessionID: "native-session"}); err != nil {
		t.Fatal(err)
	}
	if _, err := relay.RecordObservation(core.RelayObservationSessionConfigured{ConfigOptions: []acpschema.SessionConfigOption{}}); err != nil {
		t.Fatal(err)
	}
	return relay
}

func holdRecordNotice(t *testing.T, relay *DurableRelay, text string) {
	t.Helper()
	if _, err := relay.RecordObservation(core.RelayObservationNotice{Message: text}); err != nil {
		t.Fatal(err)
	}
}

func TestCleanShutdownPersistsHeldOutputUnlessCloseSealedTheCut(t *testing.T) {
	for _, sealed := range []bool{false, true} {
		temp := t.TempDir()
		relay := holdConfigured(t, temp)
		cut := readyCheckpoint(relay, "shutdown-barrier")
		if _, err := relay.RecordSessionUpdate(holdNotification(t, "held title")); err != nil {
			t.Fatal(err)
		}
		if _, err := relay.RecordObservation(core.RelayObservationWarning{Message: "held warning"}); err != nil {
			t.Fatal(err)
		}
		if _, err := relay.RecordObservation(core.RelayObservationNativeAgent{Event: core.NativeAgentEventUpdate{
			SessionID: "child",
			Update:    holdNotification(t, "held child output"),
		}}); err != nil {
			t.Fatal(err)
		}
		if got := relay.OperationalState().LatestOrdinal; got != cut.Ordinal {
			t.Fatalf("latest ordinal = %d, want the cut %d", got, cut.Ordinal)
		}
		if sealed {
			submitRelay(relay, "shutdown-close", core.RelayCommandClose{BarrierCommandID: "shutdown-barrier", Expected: cut})
		}
		if err := relay.flushForCleanShutdown(); err != nil {
			t.Fatal(err)
		}
		relay.Shutdown()
		reopened, err := openRelay(t, temp, session, "1.0.0")
		if err != nil {
			t.Fatal(err)
		}
		events := holdJournal(t, reopened)
		encoded, err := core.SerdeJSON(events)
		if err != nil {
			t.Fatal(err)
		}
		text := string(encoded)
		for _, expected := range []string{"held title", "held warning", "held child output"} {
			if strings.Contains(text, expected) == sealed {
				t.Fatalf("%s, sealed=%v: %s", expected, sealed, text)
			}
		}
		reopened.Shutdown()
	}
}

// I2-3: the harness spoke after the close's cut and the worker refused the
// Close. Output that changes no work now waits, so the Close matches its cut,
// and a sealed relay drops what waited instead of writing it past the seal.
// Hard-won: 634af0a3: late harness output moved the journal past the daemon's close cut and made Close fail.
func TestACloseSealsItsCutAlthoughTheHarnessSpokeAfterIt(t *testing.T) {
	relay := holdConfigured(t, t.TempDir())
	cut := readyCheckpoint(relay, "close-barrier")

	if _, err := relay.RecordSessionUpdate(holdNotification(t, "a title chosen after the turn")); err != nil {
		t.Fatal(err)
	}
	holdRecordNotice(t, relay, "said after the cut")
	if !relay.WorkerWritesHeld() {
		t.Fatal("the worker's writes are held behind the cut")
	}
	if got := relay.OperationalState().LatestOrdinal; got != cut.Ordinal {
		t.Fatalf("latest ordinal = %d, want the cut %d", got, cut.Ordinal)
	}

	submitRelay(relay, "close-command", core.RelayCommandClose{BarrierCommandID: "close-barrier", Expected: cut})
	submitRelay(relay, "close-checkpoint-complete", core.RelayCommandCompleteCheckpoint{BarrierCommandID: "close-barrier"})
	if relay.WorkerWritesHeld() {
		t.Fatal("the completed barrier ends the hold")
	}
	if holdTitleRecorded(t, relay, "a title chosen after the turn") {
		t.Fatal("a sealed relay drops what waited")
	}
	if _, found := holdNoticeOrdinal(t, relay, "said after the cut"); found {
		t.Fatal("a sealed relay drops the held notice")
	}
}

// A routine checkpoint releases its barrier after capture and the session
// goes on. What waited is journaled then, in the order it arrived.
func TestAReleasedBarrierJournalsWhatWaitedInOrder(t *testing.T) {
	relay := holdConfigured(t, t.TempDir())
	cut := readyCheckpoint(relay, "routine-barrier")
	for _, text := range []string{"first", "second", "third"} {
		holdRecordNotice(t, relay, text)
	}
	if got := relay.OperationalState().LatestOrdinal; got != cut.Ordinal {
		t.Fatalf("latest ordinal = %d, want the cut %d", got, cut.Ordinal)
	}

	released := submitRelay(relay, "routine-release", core.RelayCommandReleaseCheckpoint{BarrierCommandID: "routine-barrier"})
	first, okFirst := holdNoticeOrdinal(t, relay, "first")
	second, okSecond := holdNoticeOrdinal(t, relay, "second")
	third, okThird := holdNoticeOrdinal(t, relay, "third")
	if !okFirst || !okSecond || !okThird {
		t.Fatal("every held notice is journaled after release")
	}
	if !(released < first && first < second && second < third) {
		t.Fatalf("released %d, notices %d %d %d", released, first, second, third)
	}
}

// A barrier whose controller disconnects ends the hold the same way.
func TestACancelledBarrierJournalsWhatWaited(t *testing.T) {
	relay := holdConfigured(t, t.TempDir())
	readyCheckpoint(relay, "abandoned-barrier")
	holdRecordNotice(t, relay, "waited")
	if _, found := holdNoticeOrdinal(t, relay, "waited"); found {
		t.Fatal("the notice waits behind the barrier")
	}
	if _, _, err := relay.CancelCheckpointBarrierOnDisconnect("abandoned-barrier"); err != nil {
		t.Fatal(err)
	}
	if _, found := holdNoticeOrdinal(t, relay, "waited"); !found {
		t.Fatal("the cancelled barrier journals what waited")
	}
}

// A turn the harness starts on its own during a routine barrier means the
// agent may be writing to the workspace while it is captured. The daemon
// abandons that archive when it sees the turn start past its cursor, so the
// turn must reach the journal at once, as it did before writes were held:
// the hold ends, what waited goes first, and then the turn.
func TestAHarnessTurnDuringARoutineBarrierEndsTheHold(t *testing.T) {
	for _, announced := range []bool{false, true} {
		relay := holdConfigured(t, t.TempDir())
		relay.SetHarnessTurnPolicy(HarnessTurnPolicyClaudeAdapter)
		relay.SetBackgroundWorkPolicy(BackgroundWorkPolicyAirTasks)
		cut := readyCheckpoint(relay, "routine-barrier")
		holdRecordNotice(t, relay, "before the turn")
		if got := relay.OperationalState().LatestOrdinal; got != cut.Ordinal {
			t.Fatalf("latest ordinal = %d, want the cut %d", got, cut.Ordinal)
		}

		if announced {
			if err := relay.applyClaudeTaskFixture("silent-turn", true, true, false, false); err != nil {
				t.Fatal(err)
			}
		} else {
			if _, err := relay.RecordSessionUpdate(holdAgentOutput("working on my own")); err != nil {
				t.Fatal(err)
			}
		}

		if relay.WorkerWritesHeld() {
			t.Fatalf("announced %v: the turn ends the hold", announced)
		}
		started := relay.OperationalState().LastHarnessTurnStartedOrdinal
		if started == nil {
			t.Fatal("the harness turn is journaled")
		}
		turnStarted := *started
		if turnStarted <= cut.Ordinal {
			t.Fatalf("turn started at %d, cut %d", turnStarted, cut.Ordinal)
		}
		if before := holdNoticeAt(t, relay, "before the turn"); before >= turnStarted {
			t.Fatalf("held notice %d journaled after the turn %d", before, turnStarted)
		}
		// Nothing waits for this barrier any more, so the turn's output is
		// journaled as it arrives.
		holdRecordNotice(t, relay, "during the turn")
		if during := holdNoticeAt(t, relay, "during the turn"); during <= turnStarted {
			t.Fatalf("notice during the turn journaled at %d, turn %d", during, turnStarted)
		}
	}
}

// A question for a person cannot wait behind a barrier: nobody could see it
// to answer it. It ends the hold and is journaled at once.
func TestAQuestionDuringABarrierIsJournaledAtOnce(t *testing.T) {
	relay := holdConfigured(t, t.TempDir())
	cut := readyCheckpoint(relay, "question-barrier")
	holdRecordNotice(t, relay, "before the question")
	asked, err := relay.RecordObservation(core.RelayObservationElicitationRequested{Request: core.ElicitationRequest{
		ID:      "question-1",
		Message: "May I continue?",
		Fields:  []core.ElicitationField{},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if asked <= cut.Ordinal {
		t.Fatalf("question journaled at %d, cut %d", asked, cut.Ordinal)
	}
	if before := holdNoticeAt(t, relay, "before the question"); before >= asked {
		t.Fatalf("held notice %d journaled after the question %d", before, asked)
	}
	if relay.WorkerWritesHeld() {
		t.Fatal("the question ends the hold")
	}
}

// The checkpoint's own memory sync enqueues a project-memory notice while
// its barrier is admitted. That delivery must not join the cut it is
// capturing: the worker refuses it, the daemon's durable outbox retries the
// same command, and the agent receives exactly one notice after the barrier
// ends (or after the close resumes).
//
// Hard-won: e8b68529d: a project-memory notice accepted after CheckpointReady moved the relay frontier and made Suspend fail.
func TestAProjectMemoryNoticeCannotMoveAReadyCheckpointCut(t *testing.T) {
	relay := holdConfigured(t, t.TempDir())
	cut := readyCheckpoint(relay, "project-memory-barrier")
	event := core.MailboxEvent{
		Key:         "project-memory:session:before:after:nonce",
		Source:      "project-memory",
		Wake:        false,
		CreatedAtMs: 1,
		Body:        core.MailboxEventBodyPlainText{Text: "Project memory changed. Reread MEMORY.md and the affected notes."},
	}
	deliver := func(event core.MailboxEvent) core.RelayCommand {
		return core.RelayCommandDeliverMailboxEvent{Event: event}
	}

	refused := relay.Handle(relayRequest("deliver-after-cut", core.RelayRequestSubmit{
		CommandID: "mailbox-project-memory-notice",
		Command:   deliver(event),
	}))
	failure, ok := refused.Body.(core.RelayResponseBodyError)
	if !ok {
		t.Fatal("a mailbox delivery must not join a ready checkpoint cut")
	}
	if failure.Error.Code != core.RelayErrorCodeInvalidState {
		t.Fatalf("code = %s", failure.Error.Code)
	}
	if !failure.Error.Retryable {
		t.Fatalf("the outbox must retry this delivery: %#v", failure.Error)
	}
	held := relay.OperationalState()
	if held.LatestOrdinal != cut.Ordinal {
		t.Fatalf("latest ordinal %d, cut %d", held.LatestOrdinal, cut.Ordinal)
	}
	if held.CheckpointReady == nil || !reflect.DeepEqual(*held.CheckpointReady, cut) {
		t.Fatalf("checkpoint ready = %#v, want %#v", held.CheckpointReady, cut)
	}
	if len(held.UndeliveredMailboxEventKeys) != 0 {
		t.Fatalf("undelivered = %v", held.UndeliveredMailboxEventKeys)
	}

	// Releasing the barrier is the daemon retrying after the cut: the same
	// command id is accepted once, and a lost-ack retry does not duplicate it.
	submitRelay(relay, "release-project-memory-barrier", core.RelayCommandReleaseCheckpoint{
		BarrierCommandID: "project-memory-barrier",
	})
	accepted := submitRelay(relay, "mailbox-project-memory-notice", deliver(event))
	if accepted <= cut.Ordinal {
		t.Fatalf("accepted at %d, cut %d", accepted, cut.Ordinal)
	}
	if again := submitRelay(relay, "mailbox-project-memory-notice", deliver(event)); again != accepted {
		t.Fatalf("the retry was accepted at %d, first at %d", again, accepted)
	}
	state := relay.OperationalState()
	if !slices.Equal(state.UndeliveredMailboxEventKeys, []string{"project-memory:session:before:after:nonce"}) {
		t.Fatalf("undelivered = %v", state.UndeliveredMailboxEventKeys)
	}
}

func TestCheckpointHoldReplayedTextPrecedesEventThatEndsHold(t *testing.T) {
	relay := holdConfigured(t, t.TempDir())
	cut := readyCheckpoint(relay, "buffered-hold")
	if _, err := relay.RecordSessionUpdate(holdAgentOutput("held text")); err != nil {
		t.Fatal(err)
	}
	if relay.LatestOrdinal() != cut.Ordinal {
		t.Fatalf("latest ordinal %d, cut %d", relay.LatestOrdinal(), cut.Ordinal)
	}
	if _, err := relay.appendRelayEvent(nil, core.RelayObservationSessionRestarted{}); err != nil {
		t.Fatal(err)
	}
	events := holdJournal(t, relay)
	text := slices.IndexFunc(events, func(event core.RelayEvent) bool {
		_, ok := event.Observation.(core.RelayObservationSessionUpdate)
		return ok
	})
	restart := slices.IndexFunc(events, func(event core.RelayEvent) bool {
		_, ok := event.Observation.(core.RelayObservationSessionRestarted)
		return ok
	})
	if text < 0 || restart < 0 {
		t.Fatalf("text at %d, restart at %d", text, restart)
	}
	if !(text < restart) {
		t.Fatalf("the held text is journaled at %d, after the restart at %d", text, restart)
	}
}

func TestLiveSyncFieldsCapturesQueueAndActivePrompt(t *testing.T) {
	relay := holdConfigured(t, t.TempDir())

	// Empty idle state: queued_prompts round-trips as a non-nil empty slice so
	// restore distinguishes an S-authoritative empty queue from a legacy mirror.
	idleFields, err := relay.liveSyncFields()
	if err != nil {
		t.Fatal(err)
	}
	encodedIdle, err := json.Marshal(idleFields)
	if err != nil {
		t.Fatal(err)
	}
	var decodedIdle core.SyncWorkerFields
	if err := json.Unmarshal(encodedIdle, &decodedIdle); err != nil {
		t.Fatal(err)
	}
	if decodedIdle.QueuedPrompts == nil || len(*decodedIdle.QueuedPrompts) != 0 {
		t.Fatalf("idle QueuedPrompts = %#v, want non-nil empty slice", decodedIdle.QueuedPrompts)
	}
	if decodedIdle.ActivePromptID != nil {
		t.Fatalf("idle ActivePromptID = %v, want nil", decodedIdle.ActivePromptID)
	}

	// Active prompt with claimed mailbox context + queued prompt + queued config.
	mailEvent := core.MailboxEvent{
		Key:         "mail-1",
		Source:      "peer",
		CreatedAtMs: 1,
		Body:        core.MailboxEventBodyOperatorAway{Request: "check this"},
	}
	submitRelay(relay, "deliver-mail-1", core.RelayCommandDeliverMailboxEvent{Event: mailEvent})
	activeID := "active-prompt"
	submitRelay(relay, activeID, core.RelayCommandPrompt{
		Prompt: []acpschema.ContentBlock{{Kind: acpschema.ContentBlockKindText, Text: &acpschema.TextContent{Text: "work"}}},
	})
	claimed, err := relay.ClaimPendingCommands(true)
	if err != nil {
		t.Fatal(err)
	}
	if len(claimed) != 1 || claimed[0].CommandID != activeID {
		t.Fatalf("claimed = %#v, want %q", claimed, activeID)
	}
	submitRelay(relay, "queued-prompt", core.RelayCommandPrompt{
		Prompt: []acpschema.ContentBlock{{Kind: acpschema.ContentBlockKindText, Text: &acpschema.TextContent{Text: "follow-up"}}},
	})
	submitRelay(relay, "queued-config", core.RelayCommandSetConfig{Key: "model", Value: "sonnet"})

	busyFields, err := relay.liveSyncFields()
	if err != nil {
		t.Fatal(err)
	}
	encodedBusy, err := json.Marshal(busyFields)
	if err != nil {
		t.Fatal(err)
	}
	var decodedBusy core.SyncWorkerFields
	if err := json.Unmarshal(encodedBusy, &decodedBusy); err != nil {
		t.Fatal(err)
	}
	if decodedBusy.ActivePromptID == nil || *decodedBusy.ActivePromptID != activeID {
		t.Fatalf("ActivePromptID = %v, want %q", decodedBusy.ActivePromptID, activeID)
	}
	if decodedBusy.QueuedPrompts == nil || len(*decodedBusy.QueuedPrompts) != 2 {
		t.Fatalf("QueuedPrompts = %#v, want 2 entries", decodedBusy.QueuedPrompts)
	}
	if (*decodedBusy.QueuedPrompts)[0].CommandID != "queued-prompt" || len((*decodedBusy.QueuedPrompts)[0].Content) != 1 {
		t.Fatalf("QueuedPrompts[0] = %#v", (*decodedBusy.QueuedPrompts)[0])
	}
	if (*decodedBusy.QueuedPrompts)[1].CommandID != "queued-config" ||
		(*decodedBusy.QueuedPrompts)[1].Kind.Kind != core.CanonicalQueuedCommandKindSetConfig ||
		len((*decodedBusy.QueuedPrompts)[1].Content) != 1 {
		t.Fatalf("QueuedPrompts[1] = %#v", (*decodedBusy.QueuedPrompts)[1])
	}
	if _, ok := decodedBusy.Mailbox.Mailbox.PromptContexts[activeID]; !ok {
		t.Fatalf("expected active prompt mailbox context in %#v", decodedBusy.Mailbox.Mailbox.PromptContexts)
	}
}

func TestLiveSyncFieldsCarriesActiveMailboxWakeMail(t *testing.T) {
	// Case 1: fresh active RelayCommandMailboxWake carries its rendered events
	// into PromptContexts[activeID] even though keys are already delivered.
	relay := holdConfigured(t, t.TempDir())
	wakeEvent := core.MailboxEvent{
		Key:         "child-finished-wake-1",
		Source:      "subagent",
		Wake:        true,
		CreatedAtMs: 10,
		Body:        core.MailboxEventBodyOperatorAway{Request: "child report payload"},
	}
	submitRelay(relay, "deliver-wake-1", core.RelayCommandDeliverMailboxEvent{Event: wakeEvent})
	root := t.TempDir()
	promoted := holdConfigured(t, root)
	submitRelay(promoted, "deliver-wake-1", core.RelayCommandDeliverMailboxEvent{Event: wakeEvent})
	rtMust(promoted.ClaimPendingCommands(false))
	promoted.Shutdown()
	checkpoint := rtMust(openRelayForCheckpoint(t, root, session, "1.0.0"))
	pending := rtMust(checkpoint.liveSyncFields())
	if pending.ActivePromptID != nil || len(*pending.QueuedPrompts) != 1 {
		t.Fatalf("expected queued wake, got %+v", pending)
	}
	wake := (*pending.QueuedPrompts)[0]
	if len(wake.Content) == 0 || !reflect.DeepEqual(pending.Mailbox.WakePrompts[wake.CommandID], wake.Content) || pending.Mailbox.Mailbox.PromptContexts[wake.CommandID] != "" {
		t.Fatalf("pending wake mail = %+v", pending.Mailbox)
	}
	claimed, err := relay.ClaimPendingCommands(true)
	if err != nil {
		t.Fatal(err)
	}
	if len(claimed) != 1 || !core.CarriesMailboxWake(claimed[0].CommandID) {
		t.Fatalf("claimed = %#v, want active mailbox wake", claimed)
	}
	wakeID := claimed[0].CommandID
	fields, err := relay.liveSyncFields()
	if err != nil {
		t.Fatal(err)
	}
	if fields.ActivePromptID == nil || *fields.ActivePromptID != wakeID {
		t.Fatalf("ActivePromptID = %v, want %q", fields.ActivePromptID, wakeID)
	}
	wantText := core.RenderMailboxEvents([]core.MailboxEvent{wakeEvent})
	if got := fields.Mailbox.Mailbox.PromptContexts[wakeID]; got != wantText {
		t.Fatalf("PromptContexts[%q] = %q, want %q", wakeID, got, wantText)
	}
	if _, delivered := fields.Mailbox.Mailbox.DeliveredEventKeys[wakeEvent.Key]; !delivered {
		t.Fatalf("expected %q in DeliveredEventKeys", wakeEvent.Key)
	}
	// Mutating fields must not have mutated relay's own snapshot map.
	if _, mutated := relay.snapshot.MailboxPromptContexts[wakeID]; mutated {
		t.Fatalf("liveSyncFields mutated relay.snapshot.MailboxPromptContexts[%q]", wakeID)
	}

	// Case 2: previously restored active wake (RelayCommandPrompt carrying a
	// mailbox-wake ID, including under a restart continuation envelope) also
	// carries its wake text ahead of any existing prompt context.
	restoredRelay := holdConfigured(t, t.TempDir())
	restoredWakeID := core.RestartContinuationID(core.GeneratedPromptMailboxWake.CommandID("restored1"))
	submitRelay(restoredRelay, restoredWakeID, core.RelayCommandPrompt{
		Prompt: []acpschema.ContentBlock{{Kind: acpschema.ContentBlockKindText, Text: &acpschema.TextContent{Text: "restored child report"}}},
	})
	restoredClaimed, err := restoredRelay.ClaimPendingCommands(true)
	if err != nil {
		t.Fatal(err)
	}
	if len(restoredClaimed) != 1 || restoredClaimed[0].CommandID != restoredWakeID {
		t.Fatalf("restoredClaimed = %#v, want %q", restoredClaimed, restoredWakeID)
	}
	restoredRelay.snapshot.MailboxPromptContexts = map[string]string{restoredWakeID: "extra-mail"}
	restoredFields, err := restoredRelay.liveSyncFields()
	if err != nil {
		t.Fatal(err)
	}
	wantCombined := "restored child report\n\nextra-mail"
	if got := restoredFields.Mailbox.Mailbox.PromptContexts[restoredWakeID]; got != wantCombined {
		t.Fatalf("restored PromptContexts[%q] = %q, want %q", restoredWakeID, got, wantCombined)
	}
}

func TestCheckpointLastReplyRoundTrip(t *testing.T) {
	relay := holdConfigured(t, t.TempDir())
	relay.snapshot.LastReplyItemID = "agent:reply"
	relay.snapshot.LastReplyItemOrdinal = 42
	relay.snapshot.LastReplyItemKnown = true
	fields, err := relay.liveSyncFields()
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	seed := core.RestoredRelaySeed{AssessmentState: fields.AssessmentState, EventFrontierDigest: core.RelayEventGenesisDigest}
	data, err := core.SerdeJSON(seed)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "relay-seed.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	snapshot, err := restoredRelaySnapshot(root, "s")
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.LastReplyItemID != "agent:reply" || snapshot.LastReplyItemOrdinal != 42 || !snapshot.LastReplyItemKnown {
		t.Fatalf("restored reply: %+v", snapshot)
	}
}

func TestLiveSyncFieldsPendingDuringStartup(t *testing.T) {
	root := t.TempDir()
	relay := holdConfigured(t, root)
	submitRelay(relay, "prompt-mail", core.RelayCommandDeliverMailboxEvent{Event: core.MailboxEvent{
		Key: "mail-1", Source: "peer", CreatedAtMs: 1, Body: core.MailboxEventBodyOperatorAway{Request: "check this"},
	}})
	queuePrompt(t, relay, "prompt-first", "work")
	queuePrompt(t, relay, "prompt-second", "follow-up")
	if claimed := rtMust(relay.ClaimPendingCommands(false)); len(claimed) != 0 {
		t.Fatal(claimed)
	}
	live := rtMust(relay.liveSyncFields())
	if live.ActivePromptID == nil || *live.ActivePromptID != "prompt-first" || len(*live.QueuedPrompts) != 1 || (*live.QueuedPrompts)[0].CommandID != "prompt-second" {
		t.Fatalf("live capture = %+v", live)
	}
	relay.Shutdown()
	relay = rtMust(openRelayForCheckpoint(t, root, session, "1.0.0"))
	if active := relay.snapshot.ActivePrompt; active == nil || active.CommandID != "prompt-first" || relay.snapshot.Dispatches["prompt-first"].State != core.RelayDispatchStatePending {
		t.Fatalf("active = %+v", active)
	}
	fields := rtMust(relay.liveSyncFields())
	queue := *fields.QueuedPrompts
	if fields.ActivePromptID != nil || len(queue) != 2 || queue[0].CommandID != "prompt-first" ||
		queue[0].QueuedAtMs != relay.snapshot.ActivePrompt.CreatedAtMs || len(queue[0].Content) != 1 || !strings.Contains(string(queue[0].Content[0]), "work") ||
		queue[1].CommandID != "prompt-second" || len(fields.Mailbox.Mailbox.PendingEvents) != 1 {
		t.Errorf("active = %v, queue = %+v, mail = %+v", fields.ActivePromptID, queue, fields.Mailbox.Mailbox.PendingEvents)
	}

	root = t.TempDir()
	relay = holdConfigured(t, root)
	queuePrompt(t, relay, "prompt-first", "work")
	rtMust(relay.ClaimPendingCommands(false))
	submitRelay(relay, "prompt-cancel", relay.OperationalState().TurnControls.Interrupt)
	relay.Shutdown()
	relay = rtMust(openRelayForCheckpoint(t, root, session, "1.0.0"))
	if id := relay.snapshot.CancellingPromptID; id == nil || *id != "prompt-first" || relay.snapshot.Dispatches[*id].State != core.RelayDispatchStatePending {
		t.Fatal("expected pending prompt with accepted cancellation")
	}
	fields = rtMust(relay.liveSyncFields())
	if fields.ActivePromptID == nil || *fields.ActivePromptID != "prompt-first" || len(*fields.QueuedPrompts) != 0 {
		t.Fatalf("cancelled capture = %+v", fields)
	}
}

// queuedRecoveryCancelLeftUnfinished leaves a relay as a failed write after
// accepting the cancel of a queued restart recovery leaves it: the journal
// holds the cancel, and the recovery, with the frozen context it inherited,
// is still queued.
func queuedRecoveryCancelLeftUnfinished(t *testing.T, root string, legacy bool) *DurableRelay {
	t.Helper()
	relay := rtMust(openRelay(t, root, session, "test"))
	rtNoErr(relay.InstallPromptContext("frozen handoff"))
	submitRelay(relay, "original-turn", prompt("first task"))
	rtMust(relay.ClaimPendingCommands(true))
	submitRelay(relay, "later-prompt", prompt("second task"))
	relay.Shutdown()
	relay = rtMust(openRelay(t, root, session, "test"))
	target := core.RestartContinuationID("original-turn")
	if relay.snapshot.FrozenPromptContexts[target] == "" {
		t.Fatalf("the recovery inherited no frozen context: %+v", relay.snapshot.FrozenPromptContexts)
	}
	interrupt := relay.OperationalState().TurnControls.Interrupt
	rtEqual(t, interrupt, core.RelayCommand(core.RelayCommandCancelTurnTarget{
		Target: core.TurnInterruptTargetQueuedRestart{CommandID: target},
	}))
	if legacy {
		interrupt = core.RelayCommandCancelTurn{}
	}
	id := "interrupt-recovery"
	rtMust(relay.appendRelayEvent(&id, core.RelayObservationCommandQueued{CommandID: id, Command: interrupt, CreatedAtMs: 1}))
	relay.injectCommitWriteFault()
	if err := relay.finishRelayLocalCommand(id); err == nil {
		t.Fatal("the injected fault must fail the local finish")
	}
	if cancelling := relay.snapshot.CancellingPromptID; cancelling == nil || *cancelling != target ||
		!slices.ContainsFunc(relay.snapshot.QueuedPrompts, func(queued core.QueuedRelayPrompt) bool { return queued.CommandID == target }) {
		t.Fatalf("expected an unfinished cancel of the queued recovery: cancelling=%v queue=%+v", cancelling, relay.snapshot.QueuedPrompts)
	}
	return relay
}

// A queued restart recovery whose cancel the journal holds never runs and is
// never captured, even when a failed write left the cancel unfinished on a
// live worker.
func TestUnfinishedQueuedRecoveryCancelIsFinishedBeforeCaptureOrClaim(t *testing.T) {
	target := core.RestartContinuationID("original-turn")
	queueIDs := func(fields core.SyncWorkerFields) []string {
		ids := []string{}
		for _, queued := range *fields.QueuedPrompts {
			ids = append(ids, queued.CommandID)
		}
		return ids
	}
	for _, legacy := range []bool{false, true} {
		// The live capture holds what a checkpoint-only reopen of the same
		// journal holds: the cancel finished, its inherited input retained.
		relay := queuedRecoveryCancelLeftUnfinished(t, t.TempDir(), legacy)
		live := rtMust(relay.liveSyncFields())
		root := t.TempDir()
		queuedRecoveryCancelLeftUnfinished(t, root, legacy).Shutdown()
		reopened := rtMust(openRelayForCheckpoint(t, root, session, "test"))
		final := rtMust(reopened.liveSyncFields())
		if live.ActivePromptID != nil || !reflect.DeepEqual(queueIDs(live), []string{"later-prompt"}) ||
			!reflect.DeepEqual(queueIDs(live), queueIDs(final)) {
			t.Errorf("legacy=%v: live queue=%v active=%v, checkpoint-only queue=%v", legacy, queueIDs(live), live.ActivePromptID, queueIDs(final))
		}
		if live.PendingPromptContext == nil || strings.Count(*live.PendingPromptContext, "frozen handoff") != 1 ||
			!reflect.DeepEqual(live.PendingPromptContext, final.PendingPromptContext) ||
			!reflect.DeepEqual(live.Mailbox, final.Mailbox) {
			t.Errorf("legacy=%v: live context=%v mailbox=%+v, checkpoint-only context=%v mailbox=%+v",
				legacy, live.PendingPromptContext, live.Mailbox, final.PendingPromptContext, final.Mailbox)
		}
		if _, cancelled := relay.snapshot.HandledCommands["interrupt-recovery"].Outcome.(core.RelayCommandOutcomeCancelled); !cancelled ||
			relay.snapshot.HandledCommands[target].TerminalOrdinal == nil {
			t.Errorf("legacy=%v: the capture did not finish the cancel: %+v", legacy, relay.snapshot.HandledCommands["interrupt-recovery"])
		}
		relay.Shutdown()
		reopened.Shutdown()

		// A claim finishes the cancel instead of rejecting it as stale or
		// sending it to the harness, and runs the next prompt.
		relay = queuedRecoveryCancelLeftUnfinished(t, t.TempDir(), legacy)
		rtMust(relay.RecordObservation(core.RelayObservationSessionConfigured{ConfigOptions: []acpschema.SessionConfigOption{}}))
		claimed := rtMust(relay.ClaimPendingCommands(true))
		if len(claimed) != 1 || claimed[0].CommandID != "later-prompt" {
			t.Errorf("legacy=%v: claimed %+v", legacy, claimed)
		}
		if _, cancelled := relay.snapshot.HandledCommands["interrupt-recovery"].Outcome.(core.RelayCommandOutcomeCancelled); !cancelled {
			t.Errorf("legacy=%v: cancel outcome %#v", legacy, relay.snapshot.HandledCommands["interrupt-recovery"].Outcome)
		}
		for _, event := range retainedEvents(relay) {
			if started, ok := event.Observation.(core.RelayObservationCommandStarted); ok &&
				(started.CommandID == target || started.CommandID == "interrupt-recovery") {
				t.Errorf("legacy=%v: %s started", legacy, started.CommandID)
			}
		}
		relay.Shutdown()

		// A capture that cannot finish the cancel fails; the next one does.
		relay = queuedRecoveryCancelLeftUnfinished(t, t.TempDir(), legacy)
		relay.injectCommitWriteFault()
		if _, err := relay.liveSyncFields(); err == nil {
			t.Errorf("legacy=%v: a capture that could not finish the cancel succeeded", legacy)
		}
		if ids := queueIDs(rtMust(relay.liveSyncFields())); !reflect.DeepEqual(ids, []string{"later-prompt"}) {
			t.Errorf("legacy=%v: retried capture queue=%v", legacy, ids)
		}
		relay.Shutdown()
	}
}

// A configuration change leaves the queue when it starts but never becomes
// the active prompt, so a capture taken before it applies must queue it.
func TestLiveSyncFieldsQueuesStartedConfigurationChange(t *testing.T) {
	queueOf := func(fields core.SyncWorkerFields) []string {
		var entries []string
		for _, entry := range *fields.QueuedPrompts {
			entries = append(entries, fmt.Sprintf("%s %q %s=%s", entry.CommandID, entry.Kind.Kind, entry.Kind.Key, entry.Kind.Value))
		}
		return entries
	}
	want := []string{`config-model "set_config" model=opus`, `prompt-after "" =`}
	for _, claimed := range []bool{false, true} {
		root := t.TempDir()
		relay := holdConfigured(t, root)
		submitRelay(relay, "config-model", core.RelayCommandSetConfig{Key: "model", Value: "opus"})
		queuePrompt(t, relay, "prompt-after", "work")
		rtMust(relay.ClaimPendingCommands(claimed))
		state := core.RelayDispatchStatePending
		if claimed {
			state = core.RelayDispatchStateInFlight
		}
		if got := relay.snapshot.Dispatches["config-model"].State; got != state {
			t.Fatalf("claimed=%v: state = %s", claimed, got)
		}
		live := rtMust(relay.liveSyncFields())
		if got := queueOf(live); live.ActivePromptID != nil || !slices.Equal(got, want) {
			t.Errorf("claimed=%v: live capture active=%v queue=%q", claimed, live.ActivePromptID, got)
		}
		relay.Shutdown()
		if claimed {
			continue
		}
		// Final Suspend and Move capture from a worker that cannot apply it.
		relay = rtMust(openRelayForCheckpoint(t, root, session, "1.0.0"))
		fields := rtMust(relay.liveSyncFields())
		if got := queueOf(fields); fields.ActivePromptID != nil || !slices.Equal(got, want) {
			t.Errorf("checkpoint-only capture active=%v queue=%q", fields.ActivePromptID, got)
		}
	}
}
