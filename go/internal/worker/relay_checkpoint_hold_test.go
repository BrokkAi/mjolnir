// Port of mj-worker/src/relay/checkpoint_hold_tests.rs.
//
// The worker holds its own journal writes while a checkpoint barrier holds
// its cut (campaign finding I2-3).

package worker

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	acpschema "github.com/BrokkAi/acp-go/schema"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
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

func TestInvalidGoalUpdateLeavesCheckpointHoldIntact(t *testing.T) {
	relay := holdConfigured(t, t.TempDir())
	defer relay.Shutdown()
	cut := readyCheckpoint(relay, "goal-barrier")
	holdRecordNotice(t, relay, "before title")
	rtMust(relay.RecordSessionUpdate(holdNotification(t, "held title")))

	var invalid acpschema.SessionUpdate
	rtNoErr(json.Unmarshal([]byte(`{"sessionUpdate":"session_info_update","_meta":{"mjGoalCapability":false}}`), &invalid))
	if _, err := relay.RecordSessionUpdate(invalid); err == nil || !strings.Contains(err.Error(), "decode goal capability") {
		t.Fatalf("invalid goal capability returned %v", err)
	}
	holdRecordNotice(t, relay, "after title")
	if !relay.WorkerWritesHeld() || relay.LatestOrdinal() != cut.Ordinal {
		t.Fatalf("invalid update disturbed cut %d, latest %d", cut.Ordinal, relay.LatestOrdinal())
	}

	released := submitRelay(relay, "goal-release", core.RelayCommandReleaseCheckpoint{BarrierCommandID: "goal-barrier"})
	var updates []uint64
	for _, event := range holdJournal(t, relay) {
		if _, ok := event.Observation.(core.RelayObservationSessionUpdate); ok && event.Ordinal > cut.Ordinal {
			updates = append(updates, event.Ordinal)
		}
	}
	before := holdNoticeAt(t, relay, "before title")
	after := holdNoticeAt(t, relay, "after title")
	if !holdTitleRecorded(t, relay, "held title") || len(updates) != 1 || !(released < before && before < updates[0] && updates[0] < after) {
		t.Fatalf("release %d, notices %d and %d, updates %v", released, before, after, updates)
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
	relay.snapshot.ReplyEscapeItem, relay.snapshot.ReplyEscape = "agent:next", "\x1b]"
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
	if snapshot.LastReplyItemID != "agent:reply" || snapshot.LastReplyItemOrdinal != 42 || !snapshot.LastReplyItemKnown ||
		snapshot.ReplyEscapeItem != "agent:next" || snapshot.ReplyEscape != "\x1b]" {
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

// relayWithQueuedRecovery is a reopened relay whose restart recovery of
// "original-turn", with the frozen context it inherited, is queued ahead of
// "later-prompt". It returns the published interrupt, or the legacy cancel.
func relayWithQueuedRecovery(t *testing.T, root string, legacy bool) (*DurableRelay, core.RelayCommand) {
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
	return relay, interrupt
}

func TestLocalBatchPublicationGatesInterruptionSettlement(t *testing.T) {
	for _, fault := range []string{"publication", "idle clock", "none"} {
		t.Run(fault, func(t *testing.T) {
			relay, cancel := relayWithQueuedRecovery(t, t.TempDir(), false)
			id := "cancel-recovery"
			batch := relay.newRelayEventBatch()
			rtMust(relay.stageRelayEvent(&batch, &id, core.RelayObservationCommandQueued{CommandID: id, Command: cancel, CreatedAtMs: 1}))
			rtNoErr(relay.stageRelayLocalFinish(&batch, id))
			// A legacy snapshot without an idle bit forces a settlement write.
			batch.after[len(batch.after)-1].ActivityWasIdle = nil
			machine := core.NewDispatchMachine(relay.snapshot.Clone())
			before := machine.Snapshot()
			want := batch.current().LatestOrdinal
			switch fault {
			case "publication":
				relay.injectCommitWriteFault()
				want = relay.snapshot.LatestOrdinal
			case "idle clock":
				relay.injectCommitWriteFaultAfter(1)
			}
			settle, err := relay.commitRelayEventBatch(&machine, &batch)
			if (err == nil) != (fault == "none") || (settle != nil) != (fault == "none") || relay.db.fault != nil {
				t.Fatalf("settle returned %t, err %v, pending fault %v", settle != nil, err, relay.db.fault)
			}
			// Reporting the unchanged live image as a successful publication
			// would replace the machine's owned snapshot at the same ordinal.
			if fault == "publication" && machine.Snapshot() != before {
				t.Fatal("rollback replaced the dispatch snapshot")
			}
			rtEqual(t, machine.Snapshot().LatestOrdinal, want)
			rtEqual(t, relay.db.committedSnapshot().LatestOrdinal, want)
			if fault != "publication" {
				if machine.Snapshot().ActivityWasIdle != nil {
					t.Fatal("dispatch saw a later settlement instead of the published batch")
				}
				for _, commandID := range []string{id, core.RestartContinuationID("original-turn")} {
					if machine.Snapshot().HandledCommands[commandID].TerminalOrdinal == nil {
						t.Fatalf("dispatch missed terminal receipt for %s", commandID)
					}
				}
			}
			if settle != nil {
				rtNoErr(settle())
			}
		})
	}
}

// A relay-local command is accepted and finished in one commit: whichever
// commit fails, the live relay, its capture and a reopen of its journal hold
// either the whole command or none of it.
func TestRelayLocalCommandIsAcceptedWithItsFinish(t *testing.T) {
	// The work the relay will run, in order: the active prompt, then the
	// queue.
	liveWork := func(relay *DurableRelay) []string {
		ids := []string{}
		if active := relay.snapshot.ActivePrompt; active != nil {
			ids = append(ids, active.CommandID)
		}
		for _, queued := range relay.snapshot.QueuedPrompts {
			ids = append(ids, queued.CommandID)
		}
		return ids
	}
	capturedWork := func(fields core.SyncWorkerFields) []string {
		ids := []string{}
		if fields.ActivePromptID != nil {
			ids = append(ids, *fields.ActivePromptID)
		}
		for _, queued := range *fields.QueuedPrompts {
			ids = append(ids, queued.CommandID)
		}
		return ids
	}
	recovery := core.RestartContinuationID("original-turn")
	type scenario struct {
		name string
		// open returns the relay and the command under test.
		open func(t *testing.T, root string) (*DurableRelay, core.RelayCommand)
		// before and after are the work without and with the command.
		before, after []string
	}
	queuedWork := func(command core.RelayCommand) func(*testing.T, string) (*DurableRelay, core.RelayCommand) {
		return func(t *testing.T, root string) (*DurableRelay, core.RelayCommand) {
			relay := rtMust(openRelay(t, root, session, "test"))
			submitRelay(relay, "active-prompt", prompt("active-prompt"))
			submitRelay(relay, "queued-prompt-1", prompt("queued-prompt-1"))
			submitRelay(relay, "queued-prompt-2", prompt("queued-prompt-2"))
			return relay, command
		}
	}
	scenarios := []scenario{
		{"remove", queuedWork(core.RelayCommandRemoveQueuedPrompt{QueuedCommandID: "queued-prompt-1"}), []string{"active-prompt", "queued-prompt-1", "queued-prompt-2"}, []string{"active-prompt", "queued-prompt-2"}},
		{"clear", queuedWork(core.RelayCommandClearQueuedPrompts{}), []string{"active-prompt", "queued-prompt-1", "queued-prompt-2"}, []string{"active-prompt"}},
		{"cancel queued recovery", func(t *testing.T, root string) (*DurableRelay, core.RelayCommand) {
			return relayWithQueuedRecovery(t, root, false)
		}, []string{recovery, "later-prompt"}, []string{"later-prompt"}},
		{"legacy cancel of queued recovery", func(t *testing.T, root string) (*DurableRelay, core.RelayCommand) {
			return relayWithQueuedRecovery(t, root, true)
		}, []string{recovery, "later-prompt"}, []string{"later-prompt"}},
	}
	for _, scenario := range scenarios {
		// Enough commits to fail every write the command could make.
		for succeeding := range 4 {
			t.Run(fmt.Sprintf("%s/fail after %d commits", scenario.name, succeeding), func(t *testing.T) {
				root := t.TempDir()
				relay, command := scenario.open(t, root)
				relay.injectCommitWriteFaultAfter(succeeding)
				response := relay.Handle(relayRequest("request-relay-local", core.RelayRequestSubmit{CommandID: "relay-local-command", Command: command}))
				relay.clearCommitFault()
				// The submit makes one commit: when it fails nothing is
				// accepted; when it succeeds the command is finished, even if
				// a later write fails.
				committed := succeeding > 0
				checkReceipt := func(where string, snapshot *core.RelaySnapshot) {
					handled, accepted := snapshot.HandledCommands["relay-local-command"]
					if accepted != committed || (committed && handled.TerminalOrdinal == nil) {
						t.Errorf("%s: committed=%v, but accepted=%v receipt=%+v", where, committed, accepted, handled)
					}
				}
				want := scenario.before
				if committed {
					want = scenario.after
				} else if _, refused := response.Body.(core.RelayResponseBodyError); !refused {
					t.Errorf("a submit whose commit failed answered %#v", response.Body)
				}
				checkReceipt("live", &relay.snapshot)
				// A prompt queued after the command is never removed by it.
				submitRelay(relay, "prompt-after-command", prompt("after the command"))
				want = append(slices.Clone(want), "prompt-after-command")
				live := liveWork(relay)
				captured := capturedWork(rtMust(relay.liveSyncFields()))
				relay.Shutdown()
				reopened := rtMust(openRelayForCheckpoint(t, root, session, "test"))
				defer reopened.Shutdown()
				checkReceipt("reopened", &reopened.snapshot)
				final := capturedWork(rtMust(reopened.liveSyncFields()))
				if !reflect.DeepEqual(live, want) || !reflect.DeepEqual(captured, want) || !reflect.DeepEqual(final, want) {
					t.Errorf("want %v; live %v, captured %v, reopened %v", want, live, captured, final)
				}
			})
		}
	}
}

// A journal from a worker that committed the cancel of a queued restart
// recovery before finishing it, and stopped between the two, is finished
// when the relay opens: the recovery never runs, and the finished cancel
// keeps its inherited input, as a normal cancel does.
func TestLegacyUnfinishedQueuedRecoveryCancelIsFinishedOnOpen(t *testing.T) {
	target := core.RestartContinuationID("original-turn")
	acceptedAlone := func(t *testing.T, legacy bool) string {
		root := t.TempDir()
		relay, interrupt := relayWithQueuedRecovery(t, root, legacy)
		id := "interrupt-recovery"
		rtMust(relay.appendRelayEvent(&id, core.RelayObservationCommandQueued{CommandID: id, Command: interrupt, CreatedAtMs: 1}))
		relay.Shutdown()
		return root
	}
	for _, legacy := range []bool{false, true} {
		relay := rtMust(openRelayForCheckpoint(t, acceptedAlone(t, legacy), session, "test"))
		fields := rtMust(relay.liveSyncFields())
		ids := []string{}
		for _, queued := range *fields.QueuedPrompts {
			ids = append(ids, queued.CommandID)
		}
		if fields.ActivePromptID != nil || !reflect.DeepEqual(ids, []string{"later-prompt"}) {
			t.Errorf("legacy=%v: queue=%v active=%v", legacy, ids, fields.ActivePromptID)
		}
		if fields.PendingPromptContext == nil || strings.Count(*fields.PendingPromptContext, "frozen handoff") != 1 {
			t.Errorf("legacy=%v: context=%v", legacy, fields.PendingPromptContext)
		}
		if _, cancelled := relay.snapshot.HandledCommands["interrupt-recovery"].Outcome.(core.RelayCommandOutcomeCancelled); !cancelled ||
			relay.snapshot.HandledCommands[target].TerminalOrdinal == nil {
			t.Errorf("legacy=%v: the cancel is unfinished: %+v", legacy, relay.snapshot.HandledCommands["interrupt-recovery"])
		}
		relay.Shutdown()

		// A claim runs the next prompt; neither the recovery nor the cancel
		// starts.
		relay = rtMust(openRelay(t, acceptedAlone(t, legacy), session, "test"))
		rtMust(relay.RecordObservation(core.RelayObservationSessionConfigured{ConfigOptions: []acpschema.SessionConfigOption{}}))
		claimed := rtMust(relay.ClaimPendingCommands(true))
		if len(claimed) != 1 || claimed[0].CommandID != "later-prompt" {
			t.Errorf("legacy=%v: claimed %+v", legacy, claimed)
		}
		for _, event := range retainedEvents(relay) {
			if started, ok := event.Observation.(core.RelayObservationCommandStarted); ok &&
				(started.CommandID == target || started.CommandID == "interrupt-recovery") {
				t.Errorf("legacy=%v: %s started", legacy, started.CommandID)
			}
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

// A Clear that a worker predating this change accepted but did not finish,
// and that then queued more prompts, removes at open only what was queued
// before the Clear.
func TestLegacyUnfinishedClearKeepsLaterPromptsOnOpen(t *testing.T) {
	root := t.TempDir()
	relay := rtMust(openRelay(t, root, session, "test"))
	submitRelay(relay, "active-prompt", prompt("active"))
	submitRelay(relay, "queued-prompt-1", prompt("q1"))
	submitRelay(relay, "queued-prompt-2", prompt("q2"))
	id := "clear-queued-prompts"
	rtMust(relay.appendRelayEvent(&id, core.RelayObservationCommandQueued{CommandID: id, Command: core.RelayCommandClearQueuedPrompts{}, CreatedAtMs: 1}))
	submitRelay(relay, "prompt-after-clear", prompt("after the clear"))
	relay.Shutdown()

	reopened := rtMust(openRelayForCheckpoint(t, root, session, "test"))
	defer reopened.Shutdown()
	ids := []string{}
	for _, queued := range reopened.snapshot.QueuedPrompts {
		ids = append(ids, queued.CommandID)
	}
	if !reflect.DeepEqual(ids, []string{"prompt-after-clear"}) {
		t.Errorf("queue after open = %v", ids)
	}
	completed, ok := reopened.snapshot.HandledCommands[id].Outcome.(core.RelayCommandOutcomeQueueChanged)
	if !ok || !reflect.DeepEqual(completed.RemovedCommandIds, []string{"queued-prompt-1", "queued-prompt-2"}) {
		t.Errorf("clear outcome = %#v", reopened.snapshot.HandledCommands[id].Outcome)
	}
}

func TestLiveSyncModeOrder(t *testing.T) {
	for _, mode := range []core.RelayCommand{core.RelayCommandSetSessionMode{ModeID: "plan"}, core.RelayCommandRestoreExecutionMode{}} {
		for _, state := range []string{"queued", "pending", "claimed"} {
			t.Run(fmt.Sprintf("%T/%s", mode, state), func(t *testing.T) {
				r := holdConfigured(t, t.TempDir())
				defer r.Shutdown()
				if state == "queued" {
					submitRelay(r, "active-prompt", prompt("active-prompt"))
					rtMust(r.ClaimPendingCommands(true))
				}
				submitRelay(r, "mode-command", mode)
				queuePrompt(t, r, "later-prompt", "later-prompt")
				if state != "queued" {
					rtMust(r.ClaimPendingCommands(state == "claimed"))
				}
				fields := rtMust(r.liveSyncFields())
				var ids []string
				for _, q := range *fields.QueuedPrompts {
					ids = append(ids, q.CommandID)
				}
				if !slices.Equal(ids, []string{"mode-command", "later-prompt"}) {
					t.Fatalf("capture = %v", ids)
				}
				if got := (*fields.QueuedPrompts)[0].Kind; got != core.QueueKind(mode) {
					t.Fatalf("kind = %+v", got)
				}
				root := t.TempDir()
				seed := core.RestoredRelaySeed{QueuedPrompts: *fields.QueuedPrompts, EventFrontierDigest: core.RelayEventGenesisDigest}
				journalTestWriteFile(t, core.RestoredRelaySeedPath(root), rtMust(core.SerdeJSON(seed)))
				restored := holdConfigured(t, root)
				defer restored.Shutdown()
				claimed := rtMust(restored.ClaimPendingCommands(true))
				if len(claimed) != 1 || claimed[0].CommandID != "mode-command" || !reflect.DeepEqual(claimed[0].Command, mode) {
					t.Fatalf("restored claim = %+v", claimed)
				}
				if state == "queued" {
					finishPrompt(r, "active-prompt")
					got := rtMust(r.ClaimPendingCommands(true))
					if len(got) != 1 || got[0].CommandID != "mode-command" {
						t.Errorf("claimed = %+v", got)
					}
				}
			})
		}
	}
}

// A file journal from a worker that kept mode changes outside the queue
// replays under that worker's rules: its queue clears and starts still
// match. Opening the relay finishes what that worker left unfinished, then
// adopts the mode change that still waits behind the saved queue, whose
// order it keeps.
func TestLegacyQueuedModeAdoptedBehindSavedQueue(t *testing.T) {
	modeID, laterID, clearID := "mode-command", "later-prompt", "clear-queue"
	earlierID, frontID := "earlier-prompt", "move-continuation"
	mode := core.RelayCommandSetSessionMode{ModeID: "plan"}
	queued := func(id string, command core.RelayCommand, at int64) core.RelayObservation {
		return core.RelayObservationCommandQueued{CommandID: id, Command: command, CreatedAtMs: at}
	}
	clearKind := core.RelayCommandKindClearQueuedPrompts
	// An older worker cleared only what its queue held, which left out the
	// mode change.
	clearQueue := []core.RelayObservation{
		queued(clearID, core.RelayCommandClearQueuedPrompts{}, 4),
		core.RelayObservationCommandCompleted{CommandID: clearID, Command: &clearKind,
			Outcome: core.RelayCommandOutcomeQueueChanged{RemovedCommandIds: []string{laterID}}},
	}
	for _, test := range []struct {
		name string
		// saved is journaled and saved in the snapshot; tail is the
		// crash tail the snapshot does not hold.
		saved, tail []core.RelayObservation
		queue       []string
		modeState   core.RelayDispatchState
		// removed are prompts the clear removed.
		removed []string
	}{
		{name: "waiting", saved: []core.RelayObservation{queued(modeID, mode, 1), queued(laterID, prompt("work"), 2)},
			queue: []string{laterID, modeID}, modeState: core.RelayDispatchStateQueued},
		// A continuation submitted to the front stays ahead of prompts
		// accepted before it.
		{name: "front entry", saved: []core.RelayObservation{
			queued(earlierID, prompt("first"), 1), queued(modeID, mode, 2), queued(laterID, prompt("work"), 3),
			core.RelayObservationCommandQueued{CommandID: frontID, Command: prompt("continue"), CreatedAtMs: 4, InsertAtFront: true},
		}, queue: []string{frontID, earlierID, laterID, modeID}, modeState: core.RelayDispatchStateQueued},
		{name: "started in tail", saved: []core.RelayObservation{queued(modeID, mode, 1), queued(laterID, prompt("work"), 2)},
			tail:  []core.RelayObservation{core.RelayObservationCommandStarted{CommandID: modeID, StartedAtMs: 3}},
			queue: []string{laterID}, modeState: core.RelayDispatchStatePending},
		{name: "cleared in tail", saved: []core.RelayObservation{queued(modeID, mode, 1), queued(laterID, prompt("work"), 2)},
			tail:  clearQueue,
			queue: []string{modeID}, modeState: core.RelayDispatchStateQueued, removed: []string{laterID}},
		// Before 3ec9db7bdd a worker could stop after accepting a clear and
		// before finishing it; opening finishes it against that worker's queue.
		{name: "clear accepted in tail", saved: []core.RelayObservation{queued(modeID, mode, 1), queued(laterID, prompt("work"), 2)},
			tail:  clearQueue[:1],
			queue: []string{modeID}, modeState: core.RelayDispatchStateQueued, removed: []string{laterID}},
		{name: "queued and cleared in tail", saved: []core.RelayObservation{queued(laterID, prompt("work"), 2)},
			tail:  append([]core.RelayObservation{queued(modeID, core.RelayCommandRestoreExecutionMode{}, 3)}, clearQueue...),
			queue: []string{modeID}, modeState: core.RelayDispatchStateQueued, removed: []string{laterID}},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			r := holdConfigured(t, root)
			for _, observation := range test.saved {
				var id string
				switch o := observation.(type) {
				case core.RelayObservationCommandQueued:
					id = o.CommandID
				default:
					t.Fatalf("unexpected saved observation %T", observation)
				}
				rtMust(r.appendRelayEvent(&id, observation))
			}
			// The older worker's snapshot, where only prompts are queued.
			old := r.snapshot.Clone()
			old.QueuedPrompts = slices.DeleteFunc(old.QueuedPrompts, func(entry core.QueuedRelayPrompt) bool {
				return entry.CommandID == modeID
			})
			exportLegacyRoot(r)
			journalTestWriteFile(t, filepath.Join(root, core.RelayStateFile), rtMust(core.SerdeJSON(&old)))
			journal := filepath.Join(root, core.RelayJournalDir, core.RelayActiveSegment)
			ordinal, digest := old.LatestOrdinal, old.LatestDigest
			for index, observation := range test.tail {
				var id string
				switch o := observation.(type) {
				case core.RelayObservationCommandQueued:
					id = o.CommandID
				case core.RelayObservationCommandStarted:
					id = o.CommandID
				case core.RelayObservationCommandCompleted:
					id = o.CommandID
				default:
					t.Fatalf("unexpected tail observation %T", observation)
				}
				ordinal++
				event := core.RelayEvent{Format: core.RelayEventFormatV1, Ordinal: ordinal, PreviousDigest: digest,
					RecordedAtMs: int64(10 + index), CommandID: &id, Observation: observation}
				event.Digest = rtMust(core.RelayEventDigest(&event))
				digest = event.Digest
				file := rtMust(os.OpenFile(journal, os.O_APPEND|os.O_WRONLY, 0o666))
				if _, err := file.Write(append(rtMust(core.SerdeJSON(event)), '\n')); err != nil {
					t.Fatal(err)
				}
				if err := file.Close(); err != nil {
					t.Fatal(err)
				}
			}
			// The second open finds nothing more to adopt.
			for range 2 {
				opened := rtMust(openRelayForCheckpoint(t, root, session, "1.0.0"))
				var queue []string
				for _, entry := range opened.snapshot.QueuedPrompts {
					queue = append(queue, entry.CommandID)
				}
				mode := opened.snapshot.Dispatches[modeID]
				var removed []string
				for _, id := range []string{earlierID, laterID} {
					if failure := opened.snapshot.HandledCommands[id].Failure; failure != nil && *failure == "queued command was removed" {
						removed = append(removed, id)
					}
				}
				opened.Shutdown()
				if !slices.Equal(queue, test.queue) || mode.State != test.modeState || !slices.Equal(removed, test.removed) {
					t.Fatalf("queue = %v, mode dispatch = %+v, removed = %v", queue, mode, removed)
				}
			}
		})
	}
}

func TestLiveSyncFieldsCapturesSteeringHoldWithQueuedPrompt(t *testing.T) {
	relay := holdConfigured(t, t.TempDir())
	submitRelay(relay, "active-command", prompt("first"))
	rtMust(relay.ClaimPendingCommands(true))
	submitRelay(relay, "queued-command", prompt("next"))
	check := func(want *core.CanonicalUncertainSteering) {
		t.Helper()
		fields := rtMust(relay.liveSyncFields())
		rtEqual(t, fields.Steering, &core.SyncSteeringState{Uncertain: want})
		if fields.QueuedPrompts == nil || len(*fields.QueuedPrompts) != 1 || (*fields.QueuedPrompts)[0].CommandID != "queued-command" {
			t.Fatalf("expected queued prompt at ordinal %d, got %#v", fields.Ordinal, fields.QueuedPrompts)
		}
	}
	check(nil)
	submitRelay(relay, "steer-command", core.RelayCommandSteer{ActivePromptID: "active-command", QueuedPromptID: "queued-command"})
	rtMust(relay.ClaimPendingCommands(true))
	check(&core.CanonicalUncertainSteering{CommandID: "steer-command", ActivePromptID: "active-command", QueuedPromptID: "queued-command"})
	rtMust(relay.RecordCommandInterrupted("steer-command", core.OutcomeReasonRuntimeFailure, "connection lost"))
	rtMust(relay.RecordCommandInterrupted("active-command", core.OutcomeReasonRuntimeFailure, "harness stopped"))

	check(&core.CanonicalUncertainSteering{CommandID: "steer-command", ActivePromptID: "active-command", QueuedPromptID: "queued-command", Message: relay.snapshot.Steering.Message})
	submitRelay(relay, "resolve-command", core.RelayCommandResolveSteering{SteeringID: "steer-command"})
	resolved := rtMust(relay.liveSyncFields())
	rtEqual(t, resolved.Steering, &core.SyncSteeringState{})
	if resolved.ActivePromptID == nil || *resolved.ActivePromptID != "queued-command" {
		t.Fatalf("resolved prompt not active: %v", resolved.ActivePromptID)
	}
}

func TestLiveSyncScheduledWakesRestoreFromSeed(t *testing.T) {
	relay := holdConfigured(t, t.TempDir())
	expires := int64(9000)
	wakes := []core.ScheduledWake{
		{ID: "daily", Cron: "0 8 * * *", Recurring: true, Prompt: "report", NextFireAtMs: 5000, ExpiresAtMs: &expires},
		{ID: "progress", Reason: "follow up", Prompt: "check progress", NextFireAtMs: 6000},
	}
	next := relay.snapshot
	next.ScheduledWakes = core.DeepClone(wakes)
	rtNoErr(relay.commitSnapshot(next))
	fields := rtMust(relay.liveSyncFields())
	var decoded core.SyncWorkerFields
	rtNoErr(json.Unmarshal(rtMust(core.SerdeJSON(fields)), &decoded))
	seed := core.RestoredRelaySeed{
		EventFrontier:       decoded.Ordinal,
		EventFrontierDigest: relay.snapshot.LatestDigest,
		Mailbox:             &decoded.Mailbox.Mailbox,
	}
	root := t.TempDir()
	rtNoErr(os.WriteFile(core.RestoredRelaySeedPath(root), rtMust(core.SerdeJSON(seed)), 0o600))
	snapshot := rtMust(restoredRelaySnapshot(root, session))
	if !reflect.DeepEqual(snapshot.ScheduledWakes, wakes) {
		t.Fatalf("restored wakes = %+v, want %+v", snapshot.ScheduledWakes, wakes)
	}
}

func TestLiveSyncMailboxLeaseRestorePolicies(t *testing.T) {
	relay := holdConfigured(t, t.TempDir())
	queuePrompt(t, relay, "restore-active", "running")
	submitRelay(relay, "restore-queued", prompt("task"))
	rtMust(relay.ClaimPendingCommands(false))
	first, second := mailboxFixtureEvent("restore-leased", false), mailboxFixtureEvent("restore-pending", false)
	submitRelay(relay, "restore-first", core.RelayCommandDeliverMailboxEvent{Event: first})
	// Replay a journaled lease. Current hook drains leave leased mail in the pending queue.
	rtMust(relay.appendRelayEvent(nil, core.RelayObservationMailboxHookLeaseCreated{Lease: core.MailboxHookLease{
		LeaseID: "restore-lease", Events: []core.MailboxEvent{first}, HookEvent: "PostToolBatch", ExpiresAtMs: math.MaxInt64,
	}}))
	submitRelay(relay, "restore-second", core.RelayCommandDeliverMailboxEvent{Event: second})
	claimed := []acpschema.ContentBlock{relayTextBlock("claimed")}
	steered := []acpschema.ContentBlock{relayTextBlock("steered")}
	pending := []acpschema.ContentBlock{relayTextBlock("pending")}
	next := relay.snapshot
	next.MailboxPromptContexts = map[string]string{"restore-queued": "context"}
	next.QuotaPromptContexts = map[string][]acpschema.ContentBlock{"restore-queued": claimed}
	next.SteeredPromptContexts = map[string][]acpschema.ContentBlock{"restore-queued": steered}
	next.QuotaInterruptedInput = pending
	rtNoErr(relay.commitSnapshot(next))

	if relay.snapshot.MailboxHookLease == nil {
		t.Fatal("lease ended before capture")
	}
	fields := rtMust(relay.liveSyncFields())
	canonical := core.CanonicalSessionSnapshot{
		EventFrontier: fields.Ordinal, EventFrontierDigest: relay.snapshot.LatestDigest,
		Mailbox: &fields.Mailbox.Mailbox, QueuedPrompts: *fields.QueuedPrompts,
	}
	fifo := []core.MailboxEvent{first, second}
	rtEqual(t, canonical.Mailbox.PendingEvents, fifo)
	for _, tc := range []struct {
		policy               checkpoint.QueueRestorePolicy
		keepQueue, deferMail bool
	}{
		{checkpoint.QueueRestorePolicyRestore, true, false},
		{checkpoint.QueueRestorePolicyDiscard, false, false},
		{checkpoint.QueueRestorePolicyDefer, true, true},
		{checkpoint.QueueRestorePolicyDiscardDeferringMail, false, true},
	} {
		t.Run(string(tc.policy), func(t *testing.T) {
			seed := rtMust(checkpoint.RelaySeedForRestore(&canonical, core.HarnessKindCodex, false, tc.policy))
			root := t.TempDir()
			rtNoErr(os.WriteFile(core.RestoredRelaySeedPath(root), rtMust(core.SerdeJSON(seed)), 0o600))
			got := rtMust(restoredRelaySnapshot(root, session))
			if got.MailboxHookLease != nil {
				t.Fatal("restored the source worker's lease")
			}
			if tc.deferMail {
				rtEqual(t, len(got.PendingMailboxEvents), 0)
			} else {
				rtEqual(t, got.PendingMailboxEvents, fifo)
			}
			if tc.keepQueue {
				rtEqual(t, got.MailboxPromptContexts, next.MailboxPromptContexts)
				rtEqual(t, got.QuotaPromptContexts, next.QuotaPromptContexts)
				rtEqual(t, got.SteeredPromptContexts, next.SteeredPromptContexts)
				rtEqual(t, got.QuotaInterruptedInput, pending)
			} else {
				rtEqual(t, len(got.MailboxPromptContexts), 0)
				rtEqual(t, len(got.QuotaPromptContexts), 0)
				rtEqual(t, len(got.SteeredPromptContexts), 0)
				rtEqual(t, got.QuotaInterruptedInput, slices.Concat(claimed, steered, pending))
			}
		})
	}
}

// Isolate each reason for the reservation. A blocked monitor start
// declines, a finish retries, and cancellation still wins over retry.
func TestCheckpointReservesMonitorAdmissions(t *testing.T) {
	for _, phase := range []string{"held", "pending"} {
		t.Run(phase, func(t *testing.T) {
			relay := readySuspendRelay(t, t.TempDir())
			defer relay.Shutdown()
			if relay.workerReserved() || !rtMust(relay.registerMonitor("monitor", "watching")) {
				t.Fatal("an idle relay refused a monitor")
			}
			if phase == "held" {
				relay.snapshot.CheckpointBarrier = new("held-barrier")
			} else {
				submitRelay(relay, "pending-barrier", core.RelayCommandBeginCheckpoint{})
			}
			rtEqual(t, relay.snapshot.CheckpointBarrier != nil, phase == "held")
			rtEqual(t, relay.pendingCheckpointBarrier(), phase == "pending")
			if !relay.workerReserved() {
				t.Fatal("the barrier did not reserve the worker")
			}
			ordinal, mailbox := relay.snapshot.LatestOrdinal, len(relay.snapshot.PendingMailboxEvents)
			if rtMust(relay.registerMonitor("other", "other")) || len(relay.activeMonitors) != 1 {
				t.Fatal("a monitor registered behind the barrier")
			}
			rtEqual(t, rtMust(relay.finishMonitorWithWake("monitor", "done")), MonitorFinishOutcomeRetry)
			if _, registered := relay.activeMonitors["monitor"]; !registered || len(relay.activeMonitors) != 1 {
				t.Fatal("a refused finish changed the monitors")
			}
			rtEqual(t, relay.snapshot.LatestOrdinal, ordinal)
			rtEqual(t, len(relay.snapshot.PendingMailboxEvents), mailbox)
			if !relay.cancelMonitor("monitor") {
				t.Fatal("the monitor was not running")
			}
			rtEqual(t, rtMust(relay.finishMonitorWithWake("monitor", "done")), MonitorFinishOutcomeCancelled)
			if len(relay.activeMonitors) != 0 {
				t.Fatal("the cancelled monitor stayed registered")
			}
		})
	}
}
