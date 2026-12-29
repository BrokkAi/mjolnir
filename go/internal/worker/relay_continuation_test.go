// Port of mj-worker/src/relay/continuation_tests.rs.

package worker

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	acpschema "github.com/BrokkAi/acp-go/schema"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func continuationCompleted(t *testing.T, relay *DurableRelay, id string) {
	t.Helper()
	claimed, err := relay.ClaimPendingCommands(true)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(claimed, func(command core.ClaimedRelayCommand) bool { return command.CommandID == id }) {
		t.Fatalf("%s was not claimed: %#v", id, claimed)
	}
	if _, err := relay.RecordCommandCompleted(id, core.RelayCommandOutcomePrompt{StopReason: "end_turn"}); err != nil {
		t.Fatal(err)
	}
}

func continuationAuthorize(t *testing.T, relay *DurableRelay, action core.AssessmentAction) {
	t.Helper()
	if relay.snapshot.Assessment == nil || !relay.snapshot.Assessment.Current() {
		return
	}
	assessment := *relay.snapshot.Assessment
	assessment.Action = &action
	assessment.Status = core.StatusDeferred
	if _, err := relay.appendRelayEvent(nil, core.RelayObservationTurnAssessmentUpdated{Assessment: assessment}); err != nil {
		t.Fatal(err)
	}
}

func continuationOpen(t *testing.T, root string) *DurableRelay {
	t.Helper()
	relay, err := openRelay(t, root, session, "test")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := relay.RecordObservation(core.RelayObservationSessionConfigured{ConfigOptions: []acpschema.SessionConfigOption{}}); err != nil {
		t.Fatal(err)
	}
	return relay
}

// continuationSubmit is relay.submit_command(..).unwrap(): the outer error
// fails the test, and the refusal is returned.
func continuationSubmit(t *testing.T, relay *DurableRelay, commandID string, command core.RelayCommand) (core.RelayResponsePayload, *core.RelayProtocolError) {
	t.Helper()
	payload, refusal, err := relay.submitCommand(commandID, command)
	if err != nil {
		t.Fatal(err)
	}
	return payload, refusal
}

func continuationAccepted(t *testing.T, relay *DurableRelay, commandID string, command core.RelayCommand) core.RelayResponsePayload {
	t.Helper()
	payload, refusal := continuationSubmit(t, relay, commandID, command)
	if refusal != nil {
		t.Fatalf("%s refused: %#v", commandID, refusal)
	}
	return payload
}

func continuationRefused(t *testing.T, relay *DurableRelay, commandID string, command core.RelayCommand, context string) {
	t.Helper()
	if _, refusal := continuationSubmit(t, relay, commandID, command); refusal == nil {
		t.Fatalf("%s %s must be refused", context, commandID)
	}
}

func continuationString(value *string) string {
	if value == nil {
		return "<none>"
	}
	return *value
}

func TestGeneratedPromptsDoNotGrantAuthorization(t *testing.T) {
	relay := continuationOpen(t, t.TempDir())
	submitRelay(relay, "capacity-retry-123", prompt("Continue"))
	continuationCompleted(t, relay, "capacity-retry-123")
	if relay.snapshot.Continuation.UserCommandID != nil {
		t.Fatalf("a capacity retry authorized %s", *relay.snapshot.Continuation.UserCommandID)
	}
	submitRelay(relay, "original-prompt", prompt("Implement and test"))
	continuationCompleted(t, relay, "original-prompt")
	submitRelay(relay, "review-forward-123", prompt("Fix this finding"))
	continuationCompleted(t, relay, "review-forward-123")
	// Hard-won: 8b08e8bc1: handback reminders and peer-session messages counted as user authorization
	for _, id := range []string{
		core.HandbackReminderCommandID(7),
		core.GeneratedPromptSessionMessageTurn.CommandID("peer-1"),
	} {
		submitRelay(relay, id, prompt("Please also update the docs"))
		continuationCompleted(t, relay, id)
	}
	if got := continuationString(relay.snapshot.Continuation.UserCommandID); got != "original-prompt" {
		t.Fatalf("user command = %s", got)
	}
}

func continuationQuotaSchedule(t *testing.T, relay *DurableRelay, resetAtMs *int64) core.RelayCommand {
	t.Helper()
	continuationAuthorize(t, relay, core.AssessmentActionRecoverQuota)
	state := relay.OperationalState()
	var retryAtMs *int64
	if resetAtMs != nil {
		retry := *resetAtMs + 60_000
		retryAtMs = &retry
	}
	if state.Continuation.UserCommandID == nil || state.Continuation.CompletedCommandID == nil {
		t.Fatalf("no completed user request to recover: %#v", state.Continuation)
	}
	return core.RelayCommandSetQuotaRecovery{
		Expected: core.RelayCursor{Ordinal: state.LatestOrdinal, Digest: state.LatestDigest},
		Recovery: &core.QuotaRecovery{
			UserCommandID:      *state.Continuation.UserCommandID,
			CompletedCommandID: *state.Continuation.CompletedCommandID,
			ProfileID:          "isolated-quota-test",
			ResetAtMs:          resetAtMs,
			RetryAtMs:          retryAtMs,
			Notice:             "Quota reset scheduled",
			Submitted:          false,
		},
	}
}

func continuationPastDeadline() *int64 {
	reset := core.EpochMillis() - 60_001
	return &reset
}

// Hard-won: #1562: a lost quota schedule acknowledgement was retried with different stale evidence.
func TestQuotaScheduleReplaysItsOriginalAcceptanceBeforeStaleEvidenceChecks(t *testing.T) {
	root := t.TempDir()
	relay := continuationOpen(t, root)
	submitRelay(relay, "original-prompt", core.RelayCommandPrompt{Prompt: core.PromptBlocks()})
	continuationCompleted(t, relay, "original-prompt")
	command := continuationQuotaSchedule(t, relay, nil)
	first := continuationAccepted(t, relay, "quota-schedule-3", command)
	accepted := relay.snapshot.HandledCommands["quota-schedule-3"].AcceptedOrdinal
	relay.Shutdown() // drop(relay): the reopened relay takes the root's lock.
	relay, err := openRelay(t, root, session, "test")
	if err != nil {
		t.Fatal(err)
	}
	echoed := continuationAccepted(t, relay, "quota-schedule-3", command)
	if !reflect.DeepEqual(echoed, first) {
		t.Fatalf("echoed %#v, first %#v", echoed, first)
	}
	if got := relay.snapshot.HandledCommands["quota-schedule-3"].AcceptedOrdinal; got != accepted {
		t.Fatalf("accepted ordinal = %d, want %d", got, accepted)
	}
}

func continuationQuotaResume(t *testing.T, relay *DurableRelay) core.RelayCommand {
	t.Helper()
	state := relay.OperationalState()
	if state.Continuation.CompletedCommandID == nil {
		t.Fatal("no completed command to resume")
	}
	return core.RelayCommandResumeAfterQuota{
		Expected:           core.RelayCursor{Ordinal: state.LatestOrdinal, Digest: state.LatestDigest},
		CompletedCommandID: *state.Continuation.CompletedCommandID,
	}
}

func continuationQuotaLimited(t *testing.T, relay *DurableRelay) {
	t.Helper()
	relay.snapshot.ManagedSubagent = true
	relay.recoversChildQuota = true
	submitRelay(relay, "user-request", prompt("Implement"))
	if _, err := relay.ClaimPendingCommands(true); err != nil {
		t.Fatal(err)
	}
	if _, err := relay.RecordCommandCompleted("user-request", core.RelayCommandOutcomePrompt{StopReason: "QuotaLimit"}); err != nil {
		t.Fatal(err)
	}
}

func continuationRecordHandback(relay *DurableRelay) {
	submitRelay(relay, "record-handback", core.RelayCommandRecordLocalHandback{Handback: core.SubagentHandback{
		CommandID:    "user-request",
		Message:      "Finished",
		RecordedAtMs: core.EpochMillis(),
	}})
}

func TestRecordedHandbackRefusesChildQuotaRetriesButAllowsSettlement(t *testing.T) {
	relay := continuationOpen(t, t.TempDir())
	continuationQuotaLimited(t, relay)
	due := continuationQuotaSchedule(t, relay, continuationPastDeadline())
	submitRelay(relay, "quota-schedule", due)
	continuationRecordHandback(relay)
	recovery := relay.snapshot.Continuation.QuotaRecovery
	if recovery == nil {
		t.Fatal("called unwrap on a None value")
	}
	if recovery.ResetAtMs != nil || recovery.RetryAtMs != nil {
		t.Fatalf("deadlines (%v, %v), want (None, None)", recovery.ResetAtMs, recovery.RetryAtMs)
	}
	ordinal := relay.snapshot.Assessment.CompletedOrdinal
	retryID := core.GeneratedPromptQuotaRetry.CommandID(ordinal)
	continuationRefused(t, relay, retryID, prompt("Continue"), "a handed-back turn's retry")
	continuationRefused(t, relay, "resume-quota", continuationQuotaResume(t, relay), "a handed-back turn's resume")
	timed := continuationQuotaSchedule(t, relay, continuationPastDeadline())
	continuationRefused(t, relay, "new-timed-quota", timed, "a handed-back turn's timed schedule")
	settlement := continuationQuotaSchedule(t, relay, nil)
	continuationAccepted(t, relay, "settle-quota", settlement)
}

// Hard-won: 5216fb54: quota Move retries lost their completed turn identity.
func TestChildQuotaMoveFrontAdmissionHandlesHeldInputAndHandback(t *testing.T) {
	for _, entry := range []struct{ handedBack, superseded bool }{{false, false}, {true, false}, {false, true}} {
		handedBack, superseded := entry.handedBack, entry.superseded
		relay := continuationOpen(t, t.TempDir())
		continuationQuotaLimited(t, relay)
		continuationAuthorize(t, relay, core.AssessmentActionRecoverQuota)
		ordinal := relay.snapshot.Assessment.CompletedOrdinal
		store := *relay.snapshot.StoreID
		if _, refusal, err := relay.holdInPlaceMoveDispatch("move", store); err != nil || refusal != nil {
			t.Fatalf("hold: %v, %#v", err, refusal)
		}
		assessment := core.DeepClone(relay.snapshot.Assessment)
		continuation := core.DeepClone(relay.snapshot.Continuation)
		submitRelay(relay, "parent-followup", prompt("Follow up"))
		if !superseded {
			// Exercise a held queue whose unrelated entry did not supersede
			// the quota decision. Real user input can supersede it instead.
			relay.snapshot.Assessment = assessment
			relay.snapshot.Continuation = continuation
		}
		if handedBack {
			continuationRecordHandback(relay)
			legacyRetry := core.GeneratedPromptQuotaRetry.CommandID("move")
			if _, refusal, err := relay.submitFrontCommand("move", store, legacyRetry, prompt("Continue")); err != nil || refusal == nil {
				t.Fatalf("a handed-back legacy retry must be refused: %v, %#v", err, refusal)
			}
			assessment := relay.snapshot.Assessment
			relay.snapshot.Assessment = nil
			if _, refusal, err := relay.submitFrontCommand("move", store, legacyRetry, prompt("Continue")); err != nil || refusal == nil {
				t.Fatalf("a handed-back legacy retry without an assessment must be refused: %v, %#v", err, refusal)
			}
			relay.snapshot.Assessment = assessment
		}
		stale := core.GeneratedPromptQuotaRetry.CommandID(ordinal + 1)
		if _, refusal, err := relay.submitFrontCommand("move", store, stale, prompt("Continue")); err != nil || refusal == nil {
			t.Fatalf("a stale retry must be refused: %v, %#v", err, refusal)
		}
		retry := core.GeneratedPromptQuotaRetry.CommandID(ordinal)
		_, refusal, err := relay.submitFrontCommand("move", store, retry, prompt("Continue"))
		if err != nil {
			t.Fatal(err)
		}
		if (refusal == nil) != (!handedBack && !superseded) {
			t.Fatalf("handed back %v, superseded %v: refusal %#v", handedBack, superseded, refusal)
		}
		if !handedBack && !superseded {
			if relay.snapshot.QueuedPrompts[0].CommandID != retry || relay.snapshot.QueuedPrompts[1].CommandID != "parent-followup" {
				t.Fatalf("queued = %#v", relay.snapshot.QueuedPrompts)
			}
		}
	}
}

// Hard-won: 5216fb54: a handback arriving after quota retry admission ran the child twice.
func TestHandbackWithdrawsAnAdmittedHeldQuotaRetryAndReplays(t *testing.T) {
	for _, legacyID := range []bool{false, true} {
		root := t.TempDir()
		relay := continuationOpen(t, root)
		continuationQuotaLimited(t, relay)
		due := continuationQuotaSchedule(t, relay, continuationPastDeadline())
		submitRelay(relay, "quota-schedule", due)
		ordinal := relay.snapshot.Assessment.CompletedOrdinal
		retry := core.GeneratedPromptQuotaRetry.CommandID(ordinal)
		if legacyID {
			retry = core.GeneratedPromptQuotaRetry.CommandID("move")
		}
		store := *relay.snapshot.StoreID
		if _, refusal, err := relay.holdInPlaceMoveDispatch("move", store); err != nil || refusal != nil {
			t.Fatalf("hold: %v, %#v", err, refusal)
		}
		if _, refusal, err := relay.submitFrontCommand("move", store, retry, prompt("Continue")); err != nil || refusal != nil {
			t.Fatalf("front: %v, %#v", err, refusal)
		}
		submitRelay(relay, "parent-followup", prompt("Follow up"))
		if err := relay.persistSnapshot(); err != nil {
			t.Fatal(err)
		}
		snapshotPath := filepath.Join(root, "relay-state.json")
		beforeHandback, err := os.ReadFile(snapshotPath)
		if err != nil {
			t.Fatal(err)
		}
		continuationRecordHandback(relay)
		afterJSON, err := core.SerdeJSON(relay.snapshot)
		if err != nil {
			t.Fatal(err)
		}
		var after core.RelaySnapshot
		if err := json.Unmarshal(afterJSON, &after); err != nil {
			t.Fatal(err)
		}
		if outcome := after.HandledCommands["record-handback"].Outcome; outcome == nil ||
			!core.ValueEqual(outcome, core.RelayCommandOutcome(core.RelayCommandOutcomeQueueChanged{RemovedCommandIds: []string{retry}})) {
			t.Fatalf("handback outcome = %#v", outcome)
		}
		if len(after.QueuedPrompts) != 1 || after.QueuedPrompts[0].CommandID != "parent-followup" {
			t.Fatalf("queued = %#v", after.QueuedPrompts)
		}
		if _, dispatched := after.Dispatches[retry]; dispatched {
			t.Fatalf("%s is still dispatched", retry)
		}
		handled := after.HandledCommands[retry]
		if handled.TerminalOrdinal == nil {
			t.Fatal("the withdrawn retry is terminal")
		}
		if handled.Failure == nil || *handled.Failure != "queued command was removed" {
			t.Fatalf("failure = %v", handled.Failure)
		}
		relay.Shutdown()
		if err := os.WriteFile(snapshotPath, beforeHandback, 0o666); err != nil {
			t.Fatal(err)
		}
		replayed, err := openRelay(t, root, session, "test")
		if err != nil {
			t.Fatal(err)
		}
		expected := after
		// A fresh worker recalculates its idle clock when it reopens.
		expected.IdleSinceMs = replayed.snapshot.IdleSinceMs
		expectedJSON, err := core.SerdeJSON(expected)
		if err != nil {
			t.Fatal(err)
		}
		replayedJSON, err := core.SerdeJSON(replayed.snapshot)
		if err != nil {
			t.Fatal(err)
		}
		if string(replayedJSON) != string(expectedJSON) {
			t.Fatalf("replayed snapshot\n%s\nwant\n%s", replayedJSON, expectedJSON)
		}
		if _, refusal, err := replayed.releaseInPlaceMoveDispatch("move", store, nil); err != nil || refusal != nil {
			t.Fatalf("release: %v, %#v", err, refusal)
		}
		claimed, err := replayed.ClaimPendingCommands(true)
		if err != nil {
			t.Fatal(err)
		}
		if slices.ContainsFunc(claimed, func(command core.ClaimedRelayCommand) bool { return command.CommandID == retry }) {
			t.Fatalf("%s was claimed", retry)
		}
		if !slices.ContainsFunc(claimed, func(command core.ClaimedRelayCommand) bool { return command.CommandID == "parent-followup" }) {
			t.Fatalf("parent-followup was not claimed: %#v", claimed)
		}
	}
}

// Hard-won: 5216fb54: a legacy handback replay removed its subsequently started retry.
func TestLegacyHandbackNoticeKeepsTheQueuedRetryDuringReplay(t *testing.T) {
	root := t.TempDir()
	relay := continuationOpen(t, root)
	continuationQuotaLimited(t, relay)
	continuationAuthorize(t, relay, core.AssessmentActionRecoverQuota)
	ordinal := relay.snapshot.Assessment.CompletedOrdinal
	retry := core.GeneratedPromptQuotaRetry.CommandID(ordinal)
	store := *relay.snapshot.StoreID
	if _, refusal, err := relay.holdInPlaceMoveDispatch("move", store); err != nil || refusal != nil {
		t.Fatalf("hold: %v, %#v", err, refusal)
	}
	if _, refusal, err := relay.submitFrontCommand("move", store, retry, prompt("Continue")); err != nil || refusal != nil {
		t.Fatalf("front: %v, %#v", err, refusal)
	}
	if err := relay.persistSnapshot(); err != nil {
		t.Fatal(err)
	}
	snapshotPath := filepath.Join(root, "relay-state.json")
	before, err := os.ReadFile(snapshotPath)
	if err != nil {
		t.Fatal(err)
	}
	command := core.RelayCommandRecordLocalHandback{Handback: core.SubagentHandback{
		CommandID:    "user-request",
		Message:      "Finished",
		RecordedAtMs: core.EpochMillis(),
	}}
	legacy := "legacy-handback"
	kind := core.RelayCommandKindOf(command)
	for _, observation := range []core.RelayObservation{
		core.RelayObservationCommandQueued{CommandID: legacy, Command: command, CreatedAtMs: core.EpochMillis(), InsertAtFront: false},
		core.RelayObservationCommandStarted{CommandID: legacy, StartedAtMs: core.EpochMillis()},
		core.RelayObservationCommandCompleted{CommandID: legacy, Command: &kind, BarrierCommandID: nil, Outcome: core.RelayCommandOutcomeNoticeRecorded{}},
	} {
		if _, err := relay.appendRelayEvent(&legacy, observation); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := relay.appendRelayEvent(&retry, core.RelayObservationCommandStarted{CommandID: retry, StartedAtMs: core.EpochMillis()}); err != nil {
		t.Fatal(err)
	}
	relay.Shutdown()
	if err := os.WriteFile(snapshotPath, before, 0o666); err != nil {
		t.Fatal(err)
	}
	replayed, err := openRelay(t, root, session, "test")
	if err != nil {
		t.Fatal(err)
	}
	if replayed.snapshot.ActivePrompt == nil || replayed.snapshot.ActivePrompt.CommandID != retry {
		t.Fatalf("active prompt = %#v", replayed.snapshot.ActivePrompt)
	}
	if state := replayed.snapshot.Dispatches[retry].State; state != core.RelayDispatchStatePending {
		t.Fatalf("dispatch state = %v", state)
	}
	if got := len(replayed.snapshot.RecordedHandbacks); got != 1 {
		t.Fatalf("recorded handbacks = %d", got)
	}
}

// Hard-won: 3c8973b87: a mailbox wake hit Kimi's quota with no recoverable request after restore.
func TestMailboxQuotaRecoverySurvivesMissingUserRequestAndPriorCancellation(t *testing.T) {
	// Hard-won: 9c2b74a01: a peer message delivered as a prompt lost the wake's quota identity.
	for _, variant := range []struct{ noUserRequest, asPrompt bool }{
		{true, false}, {false, false}, {true, true}, {false, true},
	} {
		root := t.TempDir()
		relay := continuationOpen(t, root)
		if !variant.noUserRequest {
			submitRelay(relay, "user-request", prompt("Implement and test"))
			continuationCompleted(t, relay, "user-request")
		}
		submitRelay(relay, "cancel-old-work", core.RelayCommandCancelTurn{})
		if _, err := relay.ClaimPendingCommands(true); err != nil {
			t.Fatal(err)
		}
		if _, err := relay.RecordCommandCompleted("cancel-old-work", core.RelayCommandOutcomeCancelled{}); err != nil {
			t.Fatal(err)
		}
		if !relay.snapshot.Continuation.QuotaSuppressed {
			t.Fatal("a cancellation suppresses quota recovery")
		}
		var wakeID string
		if variant.asPrompt {
			// Workers without mailbox delivery get the message as a prompt.
			id := core.GeneratedPromptSessionMessageTurn.CommandID("peer-1")
			submitRelay(relay, id, prompt("Your PR was merged."))
			claimed, err := relay.ClaimPendingCommands(true)
			if err != nil {
				t.Fatal(err)
			}
			if len(claimed) != 1 || claimed[0].CommandID != id {
				t.Fatalf("claimed %#v", claimed)
			}
			wakeID = id
		} else {
			event := core.MailboxEvent{
				Key:         "merged-pr",
				Source:      "github",
				Wake:        true,
				CreatedAtMs: 1,
				Body:        core.MailboxEventBodyPlainText{Text: "Your PR was merged."},
			}
			submitRelay(relay, "deliver-merge", core.RelayCommandDeliverMailboxEvent{Event: event})
			claimed, err := relay.ClaimPendingCommands(true)
			if err != nil {
				t.Fatal(err)
			}
			if len(claimed) != 1 {
				t.Fatalf("claimed %#v", claimed)
			}
			if _, wake := claimed[0].Command.(core.RelayCommandMailboxWake); !wake {
				t.Fatalf("claimed %#v, want a mailbox wake", claimed[0].Command)
			}
			wakeID = claimed[0].CommandID
		}
		code := "provider.api_error"
		status := uint16(429)
		if _, err := relay.RecordCommandCompleted(wakeID, core.RelayCommandOutcomePrompt{
			StopReason: core.QuotaStopReason,
			Diagnostic: &core.TurnDiagnostic{
				Message:    "429 You've reached your 5-hour usage limit. Your quota will reset when the current 5-hour window ends.",
				Code:       &code,
				HTTPStatus: &status,
			},
		}); err != nil {
			t.Fatal(err)
		}
		relay.Shutdown()
		relay = continuationOpen(t, root)
		if got := continuationString(relay.snapshot.Continuation.CompletedCommandID); got != wakeID {
			t.Fatalf("completed command = %s, want %s", got, wakeID)
		}
		wantUser := "user-request"
		if variant.noUserRequest {
			wantUser = wakeID
		}
		if got := continuationString(relay.snapshot.Continuation.UserCommandID); got != wantUser {
			t.Fatalf("user command = %s, want %s", got, wantUser)
		}
		command := continuationQuotaSchedule(t, relay, continuationPastDeadline())
		submitRelay(relay, "quota-schedule", command)
		relay.Shutdown()
		relay = continuationOpen(t, root)
		command = continuationQuotaResume(t, relay)
		submitRelay(relay, "quota-retry", command)
		continuationCompleted(t, relay, "quota-retry")
	}
}

func TestQuotaRetrySurvivesRestartAndADuplicateIsRefused(t *testing.T) {
	root := t.TempDir()
	relay := continuationOpen(t, root)
	submitRelay(relay, "user-request", prompt("Implement and test"))
	continuationCompleted(t, relay, "user-request")
	command := continuationQuotaSchedule(t, relay, continuationPastDeadline())
	submitRelay(relay, "quota-schedule", command)
	relay.Shutdown()
	relay = continuationOpen(t, root)
	if relay.snapshot.Continuation.QuotaRecovery == nil {
		t.Fatal("the scheduled recovery survives a restart")
	}
	command = continuationQuotaResume(t, relay)
	submitRelay(relay, "quota-retry-1", command)
	submitRelay(relay, "quota-retry-1", command)
	if got := continuationString(relay.snapshot.Continuation.UserCommandID); got != "user-request" {
		t.Fatalf("user command = %s", got)
	}
	continuationCompleted(t, relay, "quota-retry-1")
	if got := continuationString(relay.snapshot.Continuation.CompletedCommandID); got != "quota-retry-1" {
		t.Fatalf("completed command = %s", got)
	}
	continuationRefused(t, relay, "duplicate-quota", continuationQuotaResume(t, relay), "a duplicate resume")
	command = continuationQuotaSchedule(t, relay, continuationPastDeadline())
	submitRelay(relay, "quota-schedule-next", command)
	command = continuationQuotaResume(t, relay)
	submitRelay(relay, "quota-retry-2", command)
}

// The daemon decides when the deadline has passed, so a worker whose clock is
// behind still takes the retry. It refuses one with no deadline.
func TestQuotaRetryRequiresAScheduledDeadlineAndIsCancelledByUserWork(t *testing.T) {
	for _, action := range []string{"clock behind", "unknown", "cancel", "prompt"} {
		relay := continuationOpen(t, t.TempDir())
		submitRelay(relay, "user-request", prompt("Implement"))
		continuationCompleted(t, relay, "user-request")
		var reset *int64
		switch action {
		case "clock behind":
			later := core.EpochMillis() + 30*60_000
			reset = &later
		case "unknown":
		default:
			reset = continuationPastDeadline()
		}
		command := continuationQuotaSchedule(t, relay, reset)
		submitRelay(relay, "quota-schedule", command)
		retry := continuationQuotaResume(t, relay)
		switch action {
		case "cancel":
			submitRelay(relay, "cancel-quota", relay.OperationalState().TurnControls.Interrupt)
		case "prompt":
			submitRelay(relay, "new-user", prompt("Stop; explain first"))
		case "clock behind":
			continuationAccepted(t, relay, "quota-retry", retry)
			continue
		}
		continuationRefused(t, relay, "quota-retry", retry, action)
		if (action == "cancel" || action == "prompt") && relay.snapshot.Continuation.QuotaRecovery != nil {
			t.Fatalf("%s: user work withdraws the recovery", action)
		}
	}
}

// F18, session e33442fe: a quota refusal ended three turns the harness had
// started on its own, each scheduled a recovery, and a routine checkpoint
// then cleared the recovery and set quota_suppressed, so nothing resumed at
// the deadline. A checkpoint barrier is housekeeping, not the user taking
// over: the recovery survives it and is submittable once the barrier lifts.
func TestARoutineCheckpointKeepsTheQuotaRecoveryOfASelfStartedTurn(t *testing.T) {
	relay := continuationOpen(t, t.TempDir())
	submitRelay(relay, "user-request", prompt("Implement"))
	continuationCompleted(t, relay, "user-request")
	start := continuationSelfStartedTurn(t, relay)
	// The refused turn is over: nothing about it may hold CanSubmit false.
	facts := relay.ActivityFacts()
	if facts.HarnessTurnStartedAtMs != nil || len(facts.ToolsInFlight) != 0 || !core.CanSubmit(&facts) {
		t.Fatalf("the settled turn still holds the session: %#v", facts)
	}
	command := continuationQuotaSchedule(t, relay, continuationPastDeadline())
	submitRelay(relay, "quota-schedule", command)
	recovery := relay.snapshot.Continuation.QuotaRecovery
	if recovery == nil || recovery.CompletedCommandID != core.HarnessTurnID(start) {
		t.Fatalf("quota recovery = %#v", recovery)
	}

	readyCheckpoint(relay, "routine-checkpoint")
	held := relay.snapshot.Continuation
	if held.QuotaRecovery == nil {
		t.Fatal("the checkpoint kept it")
	}
	if held.QuotaSuppressed {
		t.Fatal("the checkpoint must not suppress quota recovery")
	}
	// While the barrier stands the resume waits, as it must.
	facts = relay.ActivityFacts()
	if core.CanSubmit(&facts) {
		t.Fatal("the barrier holds the resume")
	}
	submitRelay(relay, "release-routine-checkpoint", core.RelayCommandReleaseCheckpoint{BarrierCommandID: "routine-checkpoint"})
	facts = relay.ActivityFacts()
	if !core.CanSubmit(&facts) {
		t.Fatal("the released barrier lets the resume through")
	}
	continuationAccepted(t, relay, "quota-retry", continuationQuotaResume(t, relay))
}

// continuationSelfStartedTurn opens and ends a turn the harness starts on
// its own; it returns its start ordinal.
func continuationSelfStartedTurn(t *testing.T, relay *DurableRelay) uint64 {
	t.Helper()
	if _, err := relay.RecordObservation(core.RelayObservationHarnessTurnStarted{StartedAtMs: 1}); err != nil {
		t.Fatal(err)
	}
	start := relay.snapshot.LatestOrdinal
	if _, err := relay.RecordObservation(core.RelayObservationHarnessTurnSettled{}); err != nil {
		t.Fatal(err)
	}
	return start
}

func TestASelfStartedTurnBecomesTheCompletedTurn(t *testing.T) {
	relay := continuationOpen(t, t.TempDir())
	submitRelay(relay, "user-request", prompt("Implement and test"))
	continuationCompleted(t, relay, "user-request")

	start := continuationSelfStartedTurn(t, relay)
	c := relay.snapshot.Continuation
	id := core.HarnessTurnID(start)
	if got := continuationString(c.CompletedCommandID); got != id {
		t.Fatalf("completed command = %s, want %s", got, id)
	}
	if c.HarnessTurn == nil || c.HarnessTurn.StartPosition != start || c.HarnessTurn.ID != id {
		t.Fatalf("harness turn = %#v", c.HarnessTurn)
	}
	if got := continuationString(c.UserCommandID); got != "user-request" {
		t.Fatalf("user command = %s", got)
	}
}

func TestAStartInsideOurPromptIsNotATurnOfItsOwn(t *testing.T) {
	relay := continuationOpen(t, t.TempDir())
	submitRelay(relay, "user-request", prompt("Implement"))
	if _, err := relay.ClaimPendingCommands(true); err != nil {
		t.Fatal(err)
	}
	// Codex reports native execution for ordinary replies too, and it can
	// outlast the prompt's own result.
	if _, err := relay.RecordObservation(core.RelayObservationHarnessTurnStarted{StartedAtMs: 1}); err != nil {
		t.Fatal(err)
	}
	if _, err := relay.RecordCommandCompleted("user-request", core.RelayCommandOutcomePrompt{StopReason: "end_turn"}); err != nil {
		t.Fatal(err)
	}
	if _, err := relay.RecordObservation(core.RelayObservationHarnessTurnSettled{}); err != nil {
		t.Fatal(err)
	}
	c := relay.snapshot.Continuation
	if got := continuationString(c.CompletedCommandID); got != "user-request" {
		t.Fatalf("completed command = %s", got)
	}
	if c.HarnessTurn != nil {
		t.Fatalf("harness turn = %#v", c.HarnessTurn)
	}
}

func TestASecondSelfStartedTurnClearsAWaitingRecoveryAndItsEndCanScheduleAgain(t *testing.T) {
	relay := continuationOpen(t, t.TempDir())
	submitRelay(relay, "user-request", prompt("Implement"))
	continuationCompleted(t, relay, "user-request")
	continuationSelfStartedTurn(t, relay)
	later := core.EpochMillis() + 3_600_000
	command := continuationQuotaSchedule(t, relay, &later)
	submitRelay(relay, "quota-schedule-1", command)
	if relay.snapshot.Continuation.QuotaRecovery == nil {
		t.Fatal("the recovery is scheduled")
	}

	second := continuationSelfStartedTurn(t, relay)
	c := relay.snapshot.Continuation
	if c.QuotaRecovery != nil {
		t.Fatal("a new turn clears the waiting recovery")
	}
	if c.QuotaSuppressed {
		t.Fatal("the new turn's own check may schedule again")
	}
	if got := continuationString(c.CompletedCommandID); got != core.HarnessTurnID(second) {
		t.Fatalf("completed command = %s", got)
	}
	later = core.EpochMillis() + 3_600_000
	command = continuationQuotaSchedule(t, relay, &later)
	submitRelay(relay, "quota-schedule-2", command)
	if recovery := relay.snapshot.Continuation.QuotaRecovery; recovery == nil || recovery.CompletedCommandID != core.HarnessTurnID(second) {
		t.Fatalf("quota recovery = %#v", recovery)
	}
}

func TestQuotaInterruptTargetsOnlyWaitingRecovery(t *testing.T) {
	relay := continuationOpen(t, t.TempDir())
	check := func(want core.TurnInterruptTarget) {
		t.Helper()
		if got := relay.resolveTurnInterruptTarget(); got != want {
			t.Fatalf("interrupt target = %#v, want %#v", got, want)
		}
	}
	check(nil)

	recovery := &core.QuotaRecovery{UserCommandID: "original", CompletedCommandID: "follow-up"}
	relay.snapshot.Continuation.QuotaRecovery = recovery
	want := core.TurnInterruptTargetQuotaRecovery{CompletedCommandID: "follow-up"}
	check(want)
	recovery.ResetAtMs = new(int64(1))
	recovery.RetryAtMs = new(int64(60_001))
	check(want)

	retry := core.NewCapacityRetry(1, 7, 0)
	relay.snapshot.CapacityRetry = &retry
	check(core.TurnInterruptTargetCapacityRetry{CommandID: retry.CommandID})
	relay.snapshot.CapacityRetry = nil
	recovery.Submitted = true
	check(nil)
}

func TestWaitingQuotaInterruptCompletesLocallyEvenAfterRestart(t *testing.T) {
	for _, crashAfterAcceptance := range []bool{false, true} {
		root := t.TempDir()
		relay := continuationOpen(t, root)
		submitRelay(relay, "user-request", prompt("Implement"))
		continuationCompleted(t, relay, "user-request")
		later := core.EpochMillis() + 3_600_000
		schedule := continuationQuotaSchedule(t, relay, &later)
		submitRelay(relay, "quota-schedule", schedule)
		command := relay.OperationalState().TurnControls.Interrupt
		if !reflect.DeepEqual(command, core.RelayCommand(core.RelayCommandCancelTurnTarget{
			Target: core.TurnInterruptTargetQuotaRecovery{CompletedCommandID: "user-request"},
		})) {
			t.Fatalf("interrupt %#v", command)
		}
		if crashAfterAcceptance {
			id := "interrupt-quota"
			if _, err := relay.appendRelayEvent(&id, core.RelayObservationCommandQueued{
				CommandID:   "interrupt-quota",
				Command:     command,
				CreatedAtMs: 1,
			}); err != nil {
				t.Fatal(err)
			}
			relay.Shutdown()
			relay = continuationOpen(t, root)
		} else {
			submitRelay(relay, "interrupt-quota", command)
		}
		c := relay.snapshot.Continuation
		if c.QuotaRecovery != nil {
			t.Fatalf("quota recovery = %#v", c.QuotaRecovery)
		}
		if !c.QuotaSuppressed {
			t.Fatal("the interrupt suppresses quota recovery")
		}
		if c.WithdrawnOrdinal == nil {
			t.Fatal("the interrupt records its withdrawal")
		}
		if !reflect.DeepEqual(relay.snapshot.HandledCommands["interrupt-quota"].Outcome,
			core.RelayCommandOutcome(core.RelayCommandOutcomeCancelled{})) {
			t.Fatalf("outcome %#v", relay.snapshot.HandledCommands["interrupt-quota"].Outcome)
		}
		claimed, err := relay.ClaimPendingCommands(true)
		if err != nil {
			t.Fatal(err)
		}
		if len(claimed) != 0 {
			t.Fatalf("claimed %#v", claimed)
		}
	}
}

func continuationLimitedGoal(relay *DurableRelay, reason string) {
	controlMethod := "_session/goal"
	createdAt := int64(100_000)
	relay.snapshot.Goal.Capability = &core.GoalCapability{
		Version:       1,
		ControlMethod: "_session/goal",
		Actions:       []string{"resume", "pause"},
	}
	relay.snapshot.Goal.Snapshot = &core.GoalSnapshot{
		Objective:     "Finish the campaign",
		Status:        "limited",
		CreatedAt:     &createdAt,
		ControlMethod: &controlMethod,
		Details:       map[string]any{"limitReason": reason},
	}
}

func TestADueRecoveryResumesAUsageLimitedGoalAndASpentBudgetBlocksEverything(t *testing.T) {
	// "undated" is a recovery whose reset time is unknown; "clock behind" is
	// one the daemon finds due before this worker's clock reaches it.
	for _, reason := range []string{"usage", "clock behind", "undated", "budget"} {
		relay := continuationOpen(t, t.TempDir())
		submitRelay(relay, "user-request", prompt("Implement"))
		continuationCompleted(t, relay, "user-request")
		continuationSelfStartedTurn(t, relay)
		limit, reset := reason, continuationPastDeadline()
		switch reason {
		case "clock behind":
			later := core.EpochMillis() + 30*60_000
			limit, reset = "usage", &later
		case "undated":
			limit, reset = "usage", nil
		}
		command := continuationQuotaSchedule(t, relay, reset)
		submitRelay(relay, "quota-schedule", command)
		continuationLimitedGoal(relay, limit)
		resume := core.RelayCommandGoalControl{Action: core.GoalControlActionResume}
		id := fmt.Sprintf("%s7", core.QuotaGoalResumePrefix)
		_, refusal := continuationSubmit(t, relay, id, resume)
		if reason == "undated" {
			if refusal == nil {
				t.Fatal("a recovery with no deadline refuses the goal resume")
			}
			continue
		}
		if reason == "budget" {
			if refusal == nil {
				t.Fatal("a spent budget refuses the goal resume")
			}
			continuationRefused(t, relay, "quota-retry-7", continuationQuotaResume(t, relay), "a spent budget")
			continue
		}
		if refusal != nil {
			t.Fatalf("a usage-limited goal resumes: %#v", refusal)
		}
		c := relay.snapshot.Continuation
		if c.QuotaRecovery == nil || !c.QuotaRecovery.Submitted {
			t.Fatalf("quota recovery = %#v", c.QuotaRecovery)
		}
		if c.QuotaSuppressed || c.Suppressed {
			t.Fatal("the automated resume keeps recovery enabled")
		}
		if c.CompletedCommandID != nil {
			t.Fatalf("completed command = %s", *c.CompletedCommandID)
		}
	}
}

func TestAUsersOwnGoalResumeStillTakesOverFromAutomation(t *testing.T) {
	relay := continuationOpen(t, t.TempDir())
	submitRelay(relay, "user-request", prompt("Implement"))
	continuationCompleted(t, relay, "user-request")
	continuationLimitedGoal(relay, "budget")
	submitRelay(relay, "goal-resume-by-user", core.RelayCommandGoalControl{Action: core.GoalControlActionResume})
	c := relay.snapshot.Continuation
	if !c.Suppressed || !c.QuotaSuppressed {
		t.Fatalf("a user's resume takes over: %#v", c)
	}
	// A user's native resume may remain in flight for its entire turn.
	claimed, err := relay.ClaimPendingCommands(true)
	if err != nil {
		t.Fatal(err)
	}
	if len(claimed) == 0 || claimed[0].CommandID != "goal-resume-by-user" {
		t.Fatalf("claimed %#v", claimed)
	}
	command := relay.OperationalState().TurnControls.Interrupt
	target := core.TurnInterruptTargetGoalResume{CommandID: "goal-resume-by-user"}
	if !reflect.DeepEqual(command, core.RelayCommand(core.RelayCommandCancelTurnTarget{Target: target})) {
		t.Fatalf("interrupt %#v", command)
	}
	submitRelay(relay, "cancel-explicit-resume", command)
	cancel, err := relay.ClaimPendingCommands(true)
	if err != nil {
		t.Fatal(err)
	}
	if len(cancel) == 0 || cancel[0].CommandID != "cancel-explicit-resume" {
		t.Fatalf("claimed %#v", cancel)
	}
	if !reflect.DeepEqual(cancel[0].Command, command) {
		t.Fatalf("claimed %#v", cancel[0].Command)
	}
	if !relay.OwnsUnpromptedInterrupt(target) {
		t.Fatal("the relay owns the in-flight resume")
	}
	if _, err := relay.RecordCommandCompleted("goal-resume-by-user", core.RelayCommandOutcomeGoalControlled{}); err != nil {
		t.Fatal(err)
	}
	if relay.OwnsUnpromptedInterrupt(target) {
		t.Fatal("a finished resume is no longer owned")
	}
}

func continuationHandbackRequest(t *testing.T, relay *DurableRelay) core.RelayCommand {
	t.Helper()
	turn := relay.snapshot.TurnCompletion
	if turn == nil {
		t.Fatal("no completed turn")
	}
	return core.RelayCommandHandbackReminder{
		CompletedCommandID: turn.CommandID,
		CompletedOrdinal:   turn.CompletedOrdinal,
	}
}

func TestHandbackReminderAdmissionIsDurableAndDeduplicated(t *testing.T) {
	root := t.TempDir()
	relay := continuationOpen(t, root)
	submitRelay(relay, "original-prompt", prompt("Write the report"))
	continuationCompleted(t, relay, "original-prompt")
	request := continuationHandbackRequest(t, relay)
	accepted := continuationAccepted(t, relay, "handback-reminder-test", request)
	want := []acpschema.ContentBlock{relayTextBlock(core.SubagentHandbackReminderText)}
	active := relay.snapshot.ActivePrompt
	if active == nil {
		t.Fatal("no active prompt")
	}
	dispatch, ok := relay.snapshot.Dispatches[active.CommandID]
	if !ok {
		t.Fatalf("active prompt %s has no dispatch", active.CommandID)
	}
	if got, ok := core.RelayCommandPromptBlocks(dispatch.Command); !ok || !reflect.DeepEqual(got, want) {
		t.Fatalf("active prompt = %#v", got)
	}
	for _, message := range relay.snapshot.AssessmentContext.Messages {
		if message.Text == core.SubagentHandbackReminderText {
			t.Fatal("the reminder must not enter the assessment context")
		}
	}
	if got := continuationString(relay.snapshot.Continuation.UserCommandID); got != "original-prompt" {
		t.Fatalf("user command = %s", got)
	}
	if again := continuationAccepted(t, relay, "handback-reminder-test", request); !reflect.DeepEqual(again, accepted) {
		t.Fatalf("retry answered %#v, want %#v", again, accepted)
	}
	relay.Shutdown()
	relay = continuationOpen(t, root)
	if again := continuationAccepted(t, relay, "handback-reminder-test", request); !reflect.DeepEqual(again, accepted) {
		t.Fatalf("retry after restart answered %#v, want %#v", again, accepted)
	}
}

func TestHandbackReminderRejectsNewerInputEvenAfterQueueRemovalAndRestart(t *testing.T) {
	root := t.TempDir()
	relay := continuationOpen(t, root)
	submitRelay(relay, "original-prompt", prompt("Write the report"))
	continuationCompleted(t, relay, "original-prompt")
	request := continuationHandbackRequest(t, relay)
	// Hold input behind a checkpoint so it can be removed before execution.
	readyCheckpoint(relay, "checkpoint-hold")
	submitRelay(relay, "newer-user-prompt", prompt("New instructions"))
	submitRelay(relay, "remove-newer-prompt", core.RelayCommandClearQueuedPrompts{})
	submitRelay(relay, "release-checkpoint", core.RelayCommandReleaseCheckpoint{BarrierCommandID: "checkpoint-hold"})
	relay.Shutdown()
	relay = continuationOpen(t, root)
	facts := relay.ActivityFacts()
	if !core.CanSubmit(&facts) {
		t.Fatal("the session can take a prompt")
	}
	continuationRefused(t, relay, "handback-reminder-stale", request, "a reminder after newer input")
}

func TestHandbackReminderRejectsADifferentCompletedTurn(t *testing.T) {
	relay := continuationOpen(t, t.TempDir())
	submitRelay(relay, "original-prompt", prompt("Write the report"))
	continuationCompleted(t, relay, "original-prompt")
	request := continuationHandbackRequest(t, relay)
	submitRelay(relay, "newer-user-prompt", prompt("New instructions"))
	continuationCompleted(t, relay, "newer-user-prompt")
	continuationRefused(t, relay, "handback-reminder-stale", request, "a reminder for an older turn")
}

func TestHandbackReminderRejectsANewerNativeTurnAfterItSettles(t *testing.T) {
	relay := continuationOpen(t, t.TempDir())
	submitRelay(relay, "original-prompt", prompt("Write the report"))
	continuationCompleted(t, relay, "original-prompt")
	request := continuationHandbackRequest(t, relay)
	if _, err := relay.RecordObservation(core.RelayObservationHarnessTurnStarted{StartedAtMs: 1}); err != nil {
		t.Fatal(err)
	}
	if _, err := relay.RecordObservation(core.RelayObservationHarnessTurnSettled{}); err != nil {
		t.Fatal(err)
	}
	continuationRefused(t, relay, "handback-reminder-stale", request, "a reminder after a native turn")
}

func TestLegacySubagentWaitJournalCommandIsANoopAfterReplay(t *testing.T) {
	root := t.TempDir()
	relay := continuationOpen(t, root)
	submitRelay(relay, "parent-turn", prompt("Delegate the work"))
	command, err := core.UnmarshalRelayCommandJSON([]byte(`{"type":"set_subagent_wait","data":{"active_prompt_id":"parent-turn", "waiting":true}}`))
	if err != nil {
		t.Fatal(err)
	}
	submitRelay(relay, "legacy-wait", command)
	if relay.snapshot.Continuation.AwaitingChildrenSinceMs != nil {
		t.Fatal("a legacy wait no longer marks the parent")
	}
	continuationCompleted(t, relay, "parent-turn")
	encoded, err := json.Marshal(relay.snapshot)
	if err != nil {
		t.Fatal(err)
	}
	var legacy map[string]any
	if err := json.Unmarshal(encoded, &legacy); err != nil {
		t.Fatal(err)
	}
	legacy["continuation"].(map[string]any)["awaiting_children_since_ms"] = 123
	encoded, err = json.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}
	var decoded core.RelaySnapshot
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatal(err)
	}
	if since := decoded.Continuation.AwaitingChildrenSinceMs; since == nil || *since != 123 {
		t.Fatalf("decoded awaiting_children_since_ms = %v", since)
	}
	relay.Shutdown()
	relay = continuationOpen(t, root)
	if relay.snapshot.Continuation.AwaitingChildrenSinceMs != nil {
		t.Fatal("replay keeps the legacy wait a no-op")
	}
}

func TestALegacyAutomaticContinuationIsRefusedLiveButItsJournalEntryStillReplays(t *testing.T) {
	root := t.TempDir()
	relay := continuationOpen(t, root)
	submitRelay(relay, "user-request", prompt("Implement and test"))
	continuationCompleted(t, relay, "user-request")
	state := relay.OperationalState()
	command := core.RelayCommandContinueAuthorizedWork{
		Expected:           core.RelayCursor{Ordinal: state.LatestOrdinal, Digest: state.LatestDigest},
		UserCommandID:      "user-request",
		CompletedCommandID: "user-request",
		Attempt:            2,
	}
	continuationRefused(t, relay, "auto-continue-live", command, "a live automatic continuation")
	// An older worker journalled the command before accepting it.
	commandID := "auto-continue-old"
	if _, err := relay.appendRelayEvent(&commandID, core.RelayObservationCommandQueued{
		CommandID:   commandID,
		Command:     command,
		CreatedAtMs: 1,
	}); err != nil {
		t.Fatal(err)
	}
	c := relay.snapshot.Continuation
	if c.Attempts != 2 || c.CompletedCommandID != nil {
		t.Fatalf("continuation = attempts %d, completed %v", c.Attempts, c.CompletedCommandID)
	}
	relay.Shutdown()
	relay = continuationOpen(t, root)
	c = relay.snapshot.Continuation
	if c.Attempts != 2 || c.CompletedCommandID != nil {
		t.Fatalf("replayed continuation = attempts %d, completed %v", c.Attempts, c.CompletedCommandID)
	}
	if got := continuationString(c.UserCommandID); got != "user-request" {
		t.Fatalf("user command = %s", got)
	}
}
