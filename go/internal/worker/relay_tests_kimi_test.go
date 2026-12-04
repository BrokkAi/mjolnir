// Port of mj-worker/src/relay/tests.rs: the Kimi native-turn tests.

package worker

import (
	"slices"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// kimiNativeRelay is a relay whose Kimi harness-turn policy and native task
// level are ready.
func kimiNativeRelay(t *testing.T, root string) *DurableRelay {
	t.Helper()
	relay := rtMust(DurableRelayOpen(root, session, "1.0.0"))
	relay.SetHarnessTurnPolicy(HarnessTurnPolicyKimiNative)
	relay.SetBackgroundWorkPolicy(BackgroundWorkPolicyKimiTasks)
	relay.SetTurnVerdictHarness(core.HarnessKindKimi)
	relay.setAcpReady(true)
	rtMust(relay.RecordObservation(core.RelayObservationSessionConfigured{ConfigOptions: nil}))
	rtNoErr(relay.KimiBackgroundTasksChanged(nil, map[string]struct{}{}, map[string]struct{}{}))
	return relay
}

func kimiNativeTurnFixture(id *uint64, startedAtMs int64, ended, notification, baseline bool) KimiNativeTurn {
	turn := KimiNativeTurn{StartedAtMs: startedAtMs, Ended: ended, Baseline: baseline, Notification: notification}
	if id != nil {
		turn.ID = KimiNativeTurnNumber(*id)
	}
	return turn
}

func kimiTurnNumber(id uint64) *uint64 { return &id }

func kimiNotificationTurn(id uint64, startedAtMs int64, ended bool) KimiNativeTurn {
	return kimiNativeTurnFixture(&id, startedAtMs, ended, true, false)
}

func kimiPromptTurn(id uint64, startedAtMs int64, ended bool) KimiNativeTurn {
	return kimiNativeTurnFixture(&id, startedAtMs, ended, false, false)
}

// kimiTurnEvent is Rust's `(ordinal, observation)` pair.
type kimiTurnEvent struct {
	ordinal     uint64
	observation core.RelayObservation
}

func kimiHarnessTurnEvents(relay *DurableRelay) []kimiTurnEvent {
	var events []kimiTurnEvent
	for _, event := range rtMust(relay.EventsAfter(0, core.RelayEventGenesisDigest)) {
		switch event.Observation.(type) {
		case core.RelayObservationHarnessTurnStarted, core.RelayObservationHarnessTurnSettled:
			events = append(events, kimiTurnEvent{event.Ordinal, event.Observation})
		}
	}
	return events
}

func kimiSettledStopReasons(relay *DurableRelay) []string {
	var reasons []string
	for _, event := range kimiHarnessTurnEvents(relay) {
		if settled, ok := event.observation.(core.RelayObservationHarnessTurnSettled); ok && settled.Autonomous != nil {
			reasons = append(reasons, settled.Autonomous.StopReason)
		}
	}
	return reasons
}

func kimiIsStarted(observation core.RelayObservation) bool {
	_, ok := observation.(core.RelayObservationHarnessTurnStarted)
	return ok
}

func kimiSettledFrom(observation core.RelayObservation, start uint64) bool {
	settled, ok := observation.(core.RelayObservationHarnessTurnSettled)
	return ok && settled.Autonomous != nil && settled.Autonomous.StartOrdinal == start
}

func TestKimiNativeDriverlessTurnBlocksReplacementAndSettlesOnce(t *testing.T) {
	relay := kimiNativeRelay(t, t.TempDir())
	start := relay.snapshot.LatestOrdinal + 1
	rtNoErr(relay.KimiNativeTurnsChanged([]KimiNativeTurn{kimiNotificationTurn(1, 1_000, false)}))
	turn := relay.snapshot.AutonomousHarnessTurn()
	if turn == nil {
		t.Fatal("the notification turn is a harness turn")
	}
	rtEqual(t, turn.FirstOrdinal, start)
	if !relay.turnInProgress() {
		t.Fatal("the turn is in progress")
	}
	facts := relay.ActivityFacts()
	if facts.HarnessTurnStartedAtMs == nil || *facts.HarnessTurnStartedAtMs != turn.StartedAtMs {
		t.Fatalf("facts %#v", facts)
	}
	if state := core.Classify(&facts); state.Kind != core.ActivityStateTurn {
		t.Fatalf("activity %#v", state)
	}
	operational := relay.OperationalState()
	if operational.SafeToReplace(core.HarnessKindKimi) {
		t.Fatal("an open Kimi harness turn is not safe to replace")
	}
	response := relay.Handle(relayRequest("reserve", core.RelayRequestReserveIdle{CommandID: "upgrade"}))
	ok, isOk := response.Body.(core.RelayResponseBodyOk)
	reservation, isReservation := ok.Payload.(core.RelayResponsePayloadIdleReservation)
	if !isOk || !isReservation || reservation.Ordinal != nil {
		t.Fatalf("an open Kimi harness turn must refuse an idle reservation: %#v", response.Body)
	}

	rtNoErr(relay.KimiNativeTurnsChanged([]KimiNativeTurn{kimiNotificationTurn(1, 1_000, true)}))
	if relay.snapshot.HarnessTurn != nil {
		t.Fatal("the turn settled")
	}
	rtEqual(t, relay.snapshot.Execution, core.RelayExecutionStateIdle)
	completion := relay.snapshot.TurnCompletion
	if completion == nil {
		t.Fatal("the settled turn records its outcome")
	}
	rtEqual(t, completion.CommandID, core.HarnessTurnID(start))
	settled := 0
	for _, event := range kimiHarnessTurnEvents(relay) {
		observation, ok := event.observation.(core.RelayObservationHarnessTurnSettled)
		if ok && observation.Origin != nil && *observation.Origin == "kimi" && observation.Autonomous != nil &&
			observation.Autonomous.StopReason == "end_turn" && observation.Autonomous.StartOrdinal == start {
			settled++
		}
	}
	rtEqual(t, settled, 1)
	if relay.ActivityFacts().HarnessTurnStartedAtMs != nil {
		t.Fatal("the facts still show the settled turn")
	}

	// The follower retains the ended turn until a newer opener replaces it.
	rtNoErr(relay.KimiNativeTurnsChanged([]KimiNativeTurn{kimiNotificationTurn(1, 1_000, true)}))
	settledCount := 0
	for _, event := range kimiHarnessTurnEvents(relay) {
		if _, ok := event.observation.(core.RelayObservationHarnessTurnSettled); ok {
			settledCount++
		}
	}
	if settledCount != 1 {
		t.Fatalf("a retained ended turn must not settle twice: %d", settledCount)
	}
}

func TestKimiNativeFailedTurnUsesTheExistingStopReasons(t *testing.T) {
	relay := kimiNativeRelay(t, t.TempDir())
	rtNoErr(relay.KimiNativeTurnsChanged([]KimiNativeTurn{kimiNotificationTurn(1, 1_000, false)}))
	failed := kimiNotificationTurn(1, 1_000, true)
	failed.Failed = true
	failed.Diagnostic = core.TurnDiagnosticFromProvider(acpFeaturesJSON(t, `{"message":"provider refused the request","code":"internal"}`))
	rtNoErr(relay.KimiNativeTurnsChanged([]KimiNativeTurn{failed}))
	rtEqual(t, kimiSettledStopReasons(relay), []string{"error"})

	rtNoErr(relay.KimiNativeTurnsChanged([]KimiNativeTurn{kimiNotificationTurn(2, 2_000, false)}))
	quota := kimiNotificationTurn(2, 2_000, true)
	quota.Failed = true
	quota.Diagnostic = core.TurnDiagnosticFromProvider(acpFeaturesJSON(t, `{"message":"Five-hour usage limit exceeded","code":"provider.auth_error","details":{"statusCode":403}}`))
	rtNoErr(relay.KimiNativeTurnsChanged([]KimiNativeTurn{quota}))
	rtEqual(t, kimiSettledStopReasons(relay), []string{"error", core.QuotaStopReason})
}

func TestKimiNativeHeldSuccessorStartsAfterThePromptBoundary(t *testing.T) {
	relay := kimiNativeRelay(t, t.TempDir())
	submitRelay(relay, "wake-prompt", prompt("wake"))
	rtEqual(t, len(rtMust(relay.ClaimPendingCommands(true))), 1)
	rtNoErr(relay.KimiNativeTurnsChanged([]KimiNativeTurn{kimiPromptTurn(1, 1_000, false)}))
	if relay.snapshot.HarnessTurn != nil {
		t.Fatal("the prompt owns its turn")
	}
	// The prompt turn ends and Kimi's own successor opens in one append batch.
	rtNoErr(relay.KimiNativeTurnsChanged([]KimiNativeTurn{kimiPromptTurn(1, 1_000, true), kimiNotificationTurn(2, 2_000, false)}))
	if relay.snapshot.HarnessTurn != nil {
		t.Fatal("the successor must wait for the prompt boundary")
	}
	if !relay.hasHeldHarnessTurn() {
		t.Fatal("the successor is held")
	}
	submitRelay(relay, "queued-followup", prompt("next"))
	completed := relay.snapshot.LatestOrdinal
	finishPrompt(relay, "wake-prompt")
	turn := relay.snapshot.AutonomousHarnessTurn()
	if turn == nil {
		t.Fatal("the held successor opens at the boundary")
	}
	start := turn.FirstOrdinal
	events := kimiHarnessTurnEvents(relay)
	rtEqual(t, len(events), 1)
	rtEqual(t, events[0].ordinal, start)
	if !(events[0].ordinal > completed) || !kimiIsStarted(events[0].observation) {
		t.Fatalf("events %#v after %d", events, completed)
	}
	if relay.hasHeldHarnessTurn() {
		t.Fatal("the held turn was promoted")
	}
	rtEqual(t, queuedCommandIDs(relay), []string{"queued-followup"})
	rtEqual(t, len(rtMust(relay.ClaimPendingCommands(true))), 0)

	rtNoErr(relay.KimiNativeTurnsChanged([]KimiNativeTurn{kimiNotificationTurn(2, 2_000, true)}))
	if relay.snapshot.HarnessTurn != nil {
		t.Fatal("the successor settled")
	}
	claimed := rtMust(relay.ClaimPendingCommands(true))
	rtEqual(t, len(claimed), 1)
	rtEqual(t, claimed[0].CommandID, "queued-followup")
}

func TestKimiNativeFirstScanBaselineOpenSuccessorIsHeldAtThePromptBoundary(t *testing.T) {
	relay := kimiNativeRelay(t, t.TempDir())
	submitRelay(relay, "wake-prompt", prompt("wake"))
	rtEqual(t, len(rtMust(relay.ClaimPendingCommands(true))), 1)
	// The monitor's first scan can already find Kimi's notification turn
	// open, so the turn is baseline. It is still an opener and must be held
	// for the prompt boundary; offering it to the harness-turn admission
	// would refuse it because the prompt owns the turn, losing the successor.
	rtNoErr(relay.KimiNativeTurnsChanged([]KimiNativeTurn{kimiNativeTurnFixture(kimiTurnNumber(1), 1_000, false, true, true)}))
	if relay.snapshot.HarnessTurn != nil || !relay.hasHeldHarnessTurn() || len(kimiHarnessTurnEvents(relay)) != 0 {
		t.Fatalf("turn %#v, held %v", relay.snapshot.HarnessTurn, relay.hasHeldHarnessTurn())
	}

	finishPrompt(relay, "wake-prompt")
	events := kimiHarnessTurnEvents(relay)
	rtEqual(t, len(events), 1)
	if !kimiIsStarted(events[0].observation) || relay.hasHeldHarnessTurn() {
		t.Fatalf("events %#v", events)
	}
}

func TestKimiNativeBaselineEndedTurnDuringAPromptStaysConsumed(t *testing.T) {
	relay := kimiNativeRelay(t, t.TempDir())
	submitRelay(relay, "wake-prompt", prompt("wake"))
	rtEqual(t, len(rtMust(relay.ClaimPendingCommands(true))), 1)
	// An already-ended turn in the first scan is history, never a boundary.
	rtNoErr(relay.KimiNativeTurnsChanged([]KimiNativeTurn{kimiNativeTurnFixture(kimiTurnNumber(1), 1_000, true, false, true)}))
	if relay.snapshot.HarnessTurn != nil || relay.hasHeldHarnessTurn() {
		t.Fatal("a baseline ended turn is history")
	}
	finishPrompt(relay, "wake-prompt")
	rtEqual(t, len(kimiHarnessTurnEvents(relay)), 0)
	rtNoErr(relay.KimiNativeTurnsChanged([]KimiNativeTurn{kimiNativeTurnFixture(kimiTurnNumber(1), 1_000, true, false, true)}))
	if len(kimiHarnessTurnEvents(relay)) != 0 {
		t.Fatal("a retained baseline ended turn stays history")
	}
}

func TestKimiNativeDeferredWakeTurnSettlesAndReopensInOneBatch(t *testing.T) {
	relay := kimiNativeRelay(t, t.TempDir())
	rtNoErr(relay.KimiNativeTurnsChanged([]KimiNativeTurn{kimiNotificationTurn(1, 1_000, false)}))
	first := relay.snapshot.HarnessTurn.FirstOrdinal
	submitRelay(relay, "queued-followup", prompt("next"))
	// Kimi ends its notification turn and starts the deferred mailbox-wake
	// input's own turn in one append. The start must be journaled in the
	// same lock hold so queued work never sees an idle gap.
	rtNoErr(relay.KimiNativeTurnsChanged([]KimiNativeTurn{kimiNotificationTurn(1, 1_000, true), kimiPromptTurn(2, 2_000, false)}))
	events := kimiHarnessTurnEvents(relay)
	rtEqual(t, len(events), 3)
	if !kimiIsStarted(events[0].observation) || !kimiSettledFrom(events[1].observation, first) || !kimiIsStarted(events[2].observation) {
		t.Fatalf("events %#v", events)
	}
	second := relay.snapshot.HarnessTurn.FirstOrdinal
	rtEqual(t, second, events[2].ordinal)
	rtEqual(t, queuedCommandIDs(relay), []string{"queued-followup"})
	rtEqual(t, len(rtMust(relay.ClaimPendingCommands(true))), 0)

	rtNoErr(relay.KimiNativeTurnsChanged([]KimiNativeTurn{kimiPromptTurn(2, 2_000, true)}))
	if relay.snapshot.HarnessTurn != nil {
		t.Fatal("the deferred turn settled")
	}
	claimed := rtMust(relay.ClaimPendingCommands(true))
	rtEqual(t, claimed[0].CommandID, "queued-followup")
}

func TestKimiNativeSuccessorThatEndsInTheSameBatchPublishesItsFinish(t *testing.T) {
	relay := kimiNativeRelay(t, t.TempDir())
	rtNoErr(relay.KimiNativeTurnsChanged([]KimiNativeTurn{kimiNotificationTurn(1, 1_000, false)}))
	first := relay.snapshot.HarnessTurn.FirstOrdinal
	rtNoErr(relay.KimiNativeTurnsChanged([]KimiNativeTurn{kimiNotificationTurn(1, 1_000, true), kimiPromptTurn(2, 2_000, true)}))
	events := kimiHarnessTurnEvents(relay)
	rtEqual(t, len(events), 4)
	secondStart := events[2].ordinal
	completion := relay.snapshot.TurnCompletion
	if completion == nil {
		t.Fatal("the deferred turn's own outcome is recorded")
	}
	rtEqual(t, completion.CommandID, core.HarnessTurnID(secondStart))
	if relay.snapshot.HarnessTurn != nil {
		t.Fatal("no turn stays open")
	}
	rtEqual(t, relay.snapshot.Execution, core.RelayExecutionStateIdle)
	if !slices.ContainsFunc(events, func(event kimiTurnEvent) bool { return kimiSettledFrom(event.observation, first) }) {
		t.Fatalf("events %#v", events)
	}
}

func TestKimiNativeBaselineTurnIsHistoryButBaselineOpenStillOpens(t *testing.T) {
	relay := kimiNativeRelay(t, t.TempDir())
	historical := kimiNativeTurnFixture(kimiTurnNumber(1), 1_000, true, true, true)
	rtNoErr(relay.KimiNativeTurnsChanged([]KimiNativeTurn{historical}))
	rtEqual(t, len(kimiHarnessTurnEvents(relay)), 0)
	rtNoErr(relay.KimiNativeTurnsChanged([]KimiNativeTurn{historical}))
	if len(kimiHarnessTurnEvents(relay)) != 0 {
		t.Fatal("a retained baseline turned must stay history")
	}

	rtNoErr(relay.KimiNativeTurnsChanged([]KimiNativeTurn{kimiNativeTurnFixture(kimiTurnNumber(2), 2_000, false, true, true)}))
	if relay.snapshot.HarnessTurn == nil {
		t.Fatal("an open baseline turn re-opens after a restart")
	}
}

func TestKimiNativePromptTurnEndingBeforeItsResponseIsNotAHarnessTurn(t *testing.T) {
	relay := kimiNativeRelay(t, t.TempDir())
	submitRelay(relay, "work-prompt", prompt("task"))
	rtEqual(t, len(rtMust(relay.ClaimPendingCommands(true))), 1)
	// Kimi journals turn.ended a few milliseconds before the ACP response;
	// the prompt still owns the boundary.
	rtNoErr(relay.KimiNativeTurnsChanged([]KimiNativeTurn{kimiPromptTurn(1, 1_000, true)}))
	if relay.snapshot.HarnessTurn != nil {
		t.Fatal("the prompt owns the boundary")
	}
	finishPrompt(relay, "work-prompt")
	rtEqual(t, len(kimiHarnessTurnEvents(relay)), 0)
	rtNoErr(relay.KimiNativeTurnsChanged([]KimiNativeTurn{kimiPromptTurn(1, 1_000, true)}))
	if len(kimiHarnessTurnEvents(relay)) != 0 {
		t.Fatal("the prompt's own ended turn must not open later")
	}
}

func TestKimiTaskTerminationMarksTheNotificationGapUntilItExpiresOrTheTurnOpens(t *testing.T) {
	relay := kimiNativeRelay(t, t.TempDir())
	task := KimiBackgroundTask{TaskID: "bash-gap", Description: "background build", StartedAtMs: 500}
	rtNoErr(relay.KimiBackgroundTasksChanged([]KimiBackgroundTask{task}, map[string]struct{}{}, map[string]struct{}{"bash-gap": {}}))
	if relay.ActivityFacts().TaskSettledAtMs != nil {
		t.Fatal("no task settled yet")
	}
	rtNoErr(relay.KimiBackgroundTasksChanged(nil, map[string]struct{}{"tool-gap": {}}, map[string]struct{}{"bash-gap": {}}))
	facts := relay.ActivityFacts()
	if facts.TaskSettledAtMs == nil {
		t.Fatal("a termination records when it settled")
	}
	settled := *facts.TaskSettledAtMs
	// The notification turn may arrive later than one poll: the gap stays
	// covered, and it expires deterministically when no turn ever opens.
	if !core.TurnImminent(&facts, settled+600) {
		t.Fatal("the notification turn is imminent")
	}
	if quiet := core.QuietAt(&facts, settled+600); quiet.Kind != core.QuietNo ||
		quiet.NoReason != "background task settled; its notification turn is about to start" {
		t.Fatalf("quiet %#v", quiet)
	}
	if core.TurnImminent(&facts, settled+core.ImminentTurnWindowMs+1) {
		t.Fatal("the gap expires")
	}
	if !core.QuietAt(&facts, settled+core.ImminentTurnWindowMs+1).IsYes() {
		t.Fatal("quiet after the gap")
	}

	rtNoErr(relay.KimiNativeTurnsChanged([]KimiNativeTurn{kimiNotificationTurn(1, 2_000, false)}))
	if relay.ActivityFacts().TaskSettledAtMs != nil {
		t.Fatal("the promised turn opening ends the gap")
	}
	if relay.snapshot.HarnessTurn == nil {
		t.Fatal("the notification turn opened")
	}
}

func TestKimiTaskTerminationDuringAPromptWaitsForTheBoundary(t *testing.T) {
	relay := kimiNativeRelay(t, t.TempDir())
	submitRelay(relay, "work-prompt", prompt("task"))
	rtEqual(t, len(rtMust(relay.ClaimPendingCommands(true))), 1)
	task := KimiBackgroundTask{TaskID: "bash-boundary", Description: "background build", StartedAtMs: 500}
	rtNoErr(relay.KimiBackgroundTasksChanged([]KimiBackgroundTask{task}, map[string]struct{}{}, map[string]struct{}{"bash-boundary": {}}))
	rtNoErr(relay.KimiBackgroundTasksChanged(nil, map[string]struct{}{}, map[string]struct{}{"bash-boundary": {}}))
	if relay.ActivityFacts().TaskSettledAtMs != nil {
		t.Fatal("a prompt owns the boundary, so the gap cannot publish yet")
	}
	finishPrompt(relay, "work-prompt")
	if relay.ActivityFacts().TaskSettledAtMs == nil {
		t.Fatal("the prompt boundary applies the deferred settle")
	}
}
