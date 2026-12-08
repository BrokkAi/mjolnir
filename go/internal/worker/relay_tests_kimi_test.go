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
	setVerdictHarness(t, relay, core.HarnessKindKimi)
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
		default:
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

func TestKimiNativeHeldBaselineTurnEndingBeforeTheBoundaryStaysLive(t *testing.T) {
	relay := kimiNativeRelay(t, t.TempDir())
	submitRelay(relay, "wake-prompt", prompt("wake"))
	rtEqual(t, len(rtMust(relay.ClaimPendingCommands(true))), 1)
	// A complete scan materializes the notification turn as baseline while
	// the prompt owns the boundary; it is still live work.
	rtNoErr(relay.KimiNativeTurnsChanged([]KimiNativeTurn{kimiNativeTurnFixture(kimiTurnNumber(1), 1_000, false, true, true)}))
	if !relay.hasHeldHarnessTurn() {
		t.Fatal("the turn is held")
	}
	if relay.kimiHeldNativeTurns[0].Baseline {
		t.Fatal("the held turn is live")
	}
	// Its end arrives incrementally but still carries the baseline flag of
	// the scan that first materialized the turn.
	rtNoErr(relay.KimiNativeTurnsChanged([]KimiNativeTurn{kimiNativeTurnFixture(kimiTurnNumber(1), 1_000, true, true, true)}))
	if relay.kimiHeldNativeTurns[0].Baseline {
		t.Fatal("the held update must preserve live provenance")
	}
	finishPrompt(relay, "wake-prompt")
	events := kimiHarnessTurnEvents(relay)
	rtEqual(t, len(events), 2)
	if !kimiIsStarted(events[0].observation) {
		t.Fatalf("event 0 %#v", events[0].observation)
	}
	if !kimiSettledFrom(events[1].observation, events[0].ordinal) {
		t.Fatalf("event 1 %#v", events[1].observation)
	}
}

func TestKimiNativeLateOriginOnAHarnessTurnConsumesItsTerminationOnce(t *testing.T) {
	relay := kimiNativeRelay(t, t.TempDir())
	// A normal deferred opener owns the harness turn before its notification
	// origin is known.
	rtNoErr(relay.KimiNativeTurnsChanged([]KimiNativeTurn{kimiPromptTurn(1, 1_000, false)}))
	rtNoErr(relay.KimiBackgroundTasksChanged(
		[]KimiBackgroundTask{kimiBuildTask("bash-a"), kimiBuildTask("bash-b")},
		map[string]struct{}{},
		kimiIDSet("bash-a", "bash-b"),
	))
	rtNoErr(relay.KimiBackgroundTasksChanged(nil, map[string]struct{}{}, kimiIDSet("bash-a", "bash-b")))
	rtEqual(t, len(relay.kimiTaskSettlementsPending), 2)

	upgraded := kimiPromptTurn(1, 1_000, false)
	upgraded.Notification = true
	taskID := "bash-b"
	upgraded.NotificationTaskID = &taskID
	rtNoErr(relay.KimiNativeTurnsChanged([]KimiNativeTurn{upgraded.clone()}))
	if got := kimiPendingTaskIDs(relay); !slices.Equal(got, []string{"bash-a"}) {
		t.Fatalf("the late origin consumes only its matching termination: %v", got)
	}
	// Repeated upgrade and an unnamed repeat must not consume again.
	rtNoErr(relay.KimiNativeTurnsChanged([]KimiNativeTurn{upgraded}))
	unnamed := kimiPromptTurn(1, 1_000, false)
	unnamed.Notification = true
	rtNoErr(relay.KimiNativeTurnsChanged([]KimiNativeTurn{unnamed}))
	rtEqual(t, len(relay.kimiTaskSettlementsPending), 1)
	rtNoErr(relay.KimiNativeTurnsChanged([]KimiNativeTurn{kimiPromptTurn(1, 1_000, true)}))
	if relay.ActivityFacts().TaskSettledAtMs == nil {
		t.Fatal("the unmatched termination still owns the gap after the turn settles")
	}
}

func TestKimiNativeLateUnnamedOriginConsumesTheOldestTerminationOnce(t *testing.T) {
	relay := kimiNativeRelay(t, t.TempDir())
	rtNoErr(relay.KimiNativeTurnsChanged([]KimiNativeTurn{kimiPromptTurn(1, 1_000, false)}))
	rtNoErr(relay.KimiBackgroundTasksChanged(
		[]KimiBackgroundTask{kimiBuildTask("bash-unnamed")},
		map[string]struct{}{},
		kimiIDSet("bash-unnamed"),
	))
	rtNoErr(relay.KimiBackgroundTasksChanged(nil, map[string]struct{}{}, kimiIDSet("bash-unnamed")))
	upgraded := kimiPromptTurn(1, 1_000, false)
	upgraded.Notification = true
	rtNoErr(relay.KimiNativeTurnsChanged([]KimiNativeTurn{upgraded.clone()}))
	if len(relay.kimiTaskSettlementsPending) != 0 {
		t.Fatal("the unnamed origin consumes the oldest termination")
	}
	rtNoErr(relay.KimiNativeTurnsChanged([]KimiNativeTurn{upgraded}))
	if len(relay.kimiTaskSettlementsPending) != 0 {
		t.Fatal("a repeated unnamed notification must not consume again")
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

func kimiSettledCount(relay *DurableRelay) int {
	count := 0
	for _, event := range kimiHarnessTurnEvents(relay) {
		if _, ok := event.observation.(core.RelayObservationHarnessTurnSettled); ok {
			count++
		}
	}
	return count
}

func kimiBuildTask(id string) KimiBackgroundTask {
	return KimiBackgroundTask{TaskID: id, Description: "background build", StartedAtMs: 500}
}

func kimiIDSet(ids ...string) map[string]struct{} {
	set := map[string]struct{}{}
	for _, id := range ids {
		set[id] = struct{}{}
	}
	return set
}

func TestKimiNativeSplitStartedThenNotificationPromptIsHeldWhileThePromptRuns(t *testing.T) {
	relay := kimiNativeRelay(t, t.TempDir())
	submitRelay(relay, "wake-prompt", prompt("wake"))
	rtEqual(t, len(rtMust(relay.ClaimPendingCommands(true))), 1)
	// A split announcement: a plain `turn.started` first, the notification
	// `turn.prompt` for the same identity later.
	rtNoErr(relay.KimiNativeTurnsChanged([]KimiNativeTurn{kimiPromptTurn(1, 1_000, false)}))
	if relay.snapshot.HarnessTurn != nil || relay.hasHeldHarnessTurn() {
		t.Fatal("the plain opener is the prompt's")
	}
	notification := kimiPromptTurn(1, 1_000, false)
	notification.Notification = true
	rtNoErr(relay.KimiNativeTurnsChanged([]KimiNativeTurn{notification}))
	if relay.snapshot.HarnessTurn != nil || !relay.hasHeldHarnessTurn() {
		t.Fatal("the notification is held for the boundary")
	}

	finishPrompt(relay, "wake-prompt")
	events := kimiHarnessTurnEvents(relay)
	rtEqual(t, len(events), 1)
	if !kimiIsStarted(events[0].observation) {
		t.Fatalf("events %#v", events)
	}

	ended := notification
	ended.Ended = true
	rtNoErr(relay.KimiNativeTurnsChanged([]KimiNativeTurn{ended}))
	if relay.snapshot.HarnessTurn != nil {
		t.Fatal("the turn settled")
	}
	rtEqual(t, kimiSettledCount(relay), 1)
}

func TestKimiNativeSplitOriginAfterTheBoundaryReopensTheConsumedTurn(t *testing.T) {
	relay := kimiNativeRelay(t, t.TempDir())
	submitRelay(relay, "wake-prompt", prompt("wake"))
	rtEqual(t, len(rtMust(relay.ClaimPendingCommands(true))), 1)
	// The prompt's turn ends and the boundary consumes it before the split
	// notification origin arrives.
	rtNoErr(relay.KimiNativeTurnsChanged([]KimiNativeTurn{kimiPromptTurn(1, 1_000, true)}))
	if relay.snapshot.HarnessTurn != nil {
		t.Fatal("the prompt owns the turn")
	}
	finishPrompt(relay, "wake-prompt")
	rtEqual(t, len(kimiHarnessTurnEvents(relay)), 0)

	notification := kimiPromptTurn(1, 1_000, false)
	notification.Notification = true
	rtNoErr(relay.KimiNativeTurnsChanged([]KimiNativeTurn{notification}))
	events := kimiHarnessTurnEvents(relay)
	rtEqual(t, len(events), 1)
	if !kimiIsStarted(events[0].observation) {
		t.Fatalf("events %#v", events)
	}

	ended := notification
	ended.Ended = true
	rtNoErr(relay.KimiNativeTurnsChanged([]KimiNativeTurn{ended}))
	if relay.snapshot.HarnessTurn != nil {
		t.Fatal("the turn settled")
	}
	rtEqual(t, kimiSettledCount(relay), 1)
}

func TestKimiPromptNativeTurnReportsOnlyPromptOwnership(t *testing.T) {
	relay := kimiNativeRelay(t, t.TempDir())
	submitRelay(relay, "wake-prompt", prompt("wake"))
	rtEqual(t, len(rtMust(relay.ClaimPendingCommands(true))), 1)
	rtNoErr(relay.KimiNativeTurnsChanged([]KimiNativeTurn{kimiPromptTurn(1, 1_000, false)}))
	owned := relay.KimiPromptNativeTurn()
	if owned == nil || owned.ID == nil || *owned.ID != *KimiNativeTurnNumber(1) {
		t.Fatalf("prompt-owned turn %#v", owned)
	}
	// A successor is held, but the prompt still owns its own turn.
	rtNoErr(relay.KimiNativeTurnsChanged([]KimiNativeTurn{kimiNotificationTurn(2, 2_000, false)}))
	if relay.KimiPromptNativeTurn() == nil {
		t.Fatal("the prompt still owns its own turn")
	}
	finishPrompt(relay, "wake-prompt")
	if relay.KimiPromptNativeTurn() != nil {
		t.Fatal("the boundary consumed the prompt-owned turn")
	}
	rtNoErr(relay.KimiNativeTurnsChanged([]KimiNativeTurn{kimiNotificationTurn(2, 2_000, true)}))
	if relay.KimiPromptNativeTurn() != nil {
		t.Fatal("a harness turn is not prompt-owned")
	}
}

func TestKimiNativeNormalSplitKeepsPromptOwnership(t *testing.T) {
	relay := kimiNativeRelay(t, t.TempDir())
	submitRelay(relay, "wake-prompt", prompt("wake"))
	rtEqual(t, len(rtMust(relay.ClaimPendingCommands(true))), 1)
	rtNoErr(relay.KimiNativeTurnsChanged([]KimiNativeTurn{kimiPromptTurn(1, 1_000, false)}))
	// The later record for the same identity stays a normal user turn.
	rtNoErr(relay.KimiNativeTurnsChanged([]KimiNativeTurn{kimiPromptTurn(1, 1_000, true)}))
	if relay.hasHeldHarnessTurn() {
		t.Fatal("nothing is held")
	}
	finishPrompt(relay, "wake-prompt")
	rtEqual(t, len(kimiHarnessTurnEvents(relay)), 0)
	rtNoErr(relay.KimiNativeTurnsChanged([]KimiNativeTurn{kimiPromptTurn(1, 1_000, true)}))
	if len(kimiHarnessTurnEvents(relay)) != 0 {
		t.Fatal("a normal split keeps the prompt's ownership after the boundary")
	}
}

func TestKimiNativeHeldSuccessorEndingBeforeTheBoundarySettlesAtTheBoundary(t *testing.T) {
	relay := kimiNativeRelay(t, t.TempDir())
	submitRelay(relay, "wake-prompt", prompt("wake"))
	rtEqual(t, len(rtMust(relay.ClaimPendingCommands(true))), 1)
	rtNoErr(relay.KimiNativeTurnsChanged([]KimiNativeTurn{kimiNotificationTurn(1, 1_000, false)}))
	if !relay.hasHeldHarnessTurn() {
		t.Fatal("the notification is held")
	}
	// It ends before the ACP prompt response, still while the prompt owns
	// the boundary. The held state must carry the end.
	rtNoErr(relay.KimiNativeTurnsChanged([]KimiNativeTurn{kimiNotificationTurn(1, 1_000, true)}))
	if !relay.hasHeldHarnessTurn() {
		t.Fatal("the ended notification is still held")
	}
	finishPrompt(relay, "wake-prompt")
	events := kimiHarnessTurnEvents(relay)
	rtEqual(t, len(events), 2)
	if !kimiIsStarted(events[0].observation) || !kimiSettledFrom(events[1].observation, events[0].ordinal) {
		t.Fatalf("events %#v", events)
	}
	if relay.snapshot.HarnessTurn != nil {
		t.Fatal("the turn settled at the boundary")
	}
}

func TestKimiNativeBoundaryBatchKeepsNotificationAndDeferredSuccessorsInOrder(t *testing.T) {
	relay := kimiNativeRelay(t, t.TempDir())
	submitRelay(relay, "wake-prompt", prompt("wake"))
	rtEqual(t, len(rtMust(relay.ClaimPendingCommands(true))), 1)
	// One scan before the ACP completion carries the finished notification
	// turn and the deferred wake input's normal opener. Neither is
	// attributed to the prompt; both are applied in journal order after the
	// boundary.
	rtNoErr(relay.KimiNativeTurnsChanged([]KimiNativeTurn{kimiNotificationTurn(1, 1_000, true), kimiPromptTurn(2, 2_000, false)}))
	if relay.snapshot.HarnessTurn != nil {
		t.Fatal("both are held")
	}
	rtEqual(t, len(relay.kimiHeldNativeTurns), 2)
	finishPrompt(relay, "wake-prompt")
	events := kimiHarnessTurnEvents(relay)
	rtEqual(t, len(events), 3)
	if !kimiIsStarted(events[0].observation) || !kimiSettledFrom(events[1].observation, events[0].ordinal) || !kimiIsStarted(events[2].observation) {
		t.Fatalf("events %#v", events)
	}
	open := relay.snapshot.HarnessTurn
	if open == nil {
		t.Fatal("the deferred turn is open")
	}
	rtEqual(t, open.FirstOrdinal, events[2].ordinal)
	rtEqual(t, len(relay.kimiHeldNativeTurns), 0)
}

func TestKimiNativeMultipleTaskTerminationsKeepTheGapUntilEachTurnAppears(t *testing.T) {
	relay := kimiNativeRelay(t, t.TempDir())
	rtNoErr(relay.KimiBackgroundTasksChanged([]KimiBackgroundTask{kimiBuildTask("bash-a"), kimiBuildTask("bash-b")}, kimiIDSet(), kimiIDSet("bash-a", "bash-b")))
	rtNoErr(relay.KimiBackgroundTasksChanged(nil, kimiIDSet(), kimiIDSet("bash-a", "bash-b")))
	rtEqual(t, len(relay.kimiTaskSettlementsPending), 2)
	if relay.ActivityFacts().TaskSettledAtMs == nil {
		t.Fatal("the gap is open")
	}

	rtNoErr(relay.KimiNativeTurnsChanged([]KimiNativeTurn{kimiNotificationTurn(1, 1_000, false)}))
	rtEqual(t, len(relay.kimiTaskSettlementsPending), 1)
	if relay.ActivityFacts().TaskSettledAtMs != nil {
		t.Fatal("the open turn covers the gap")
	}

	rtNoErr(relay.KimiNativeTurnsChanged([]KimiNativeTurn{kimiNotificationTurn(1, 1_000, true)}))
	rtEqual(t, len(relay.kimiTaskSettlementsPending), 1)
	if relay.ActivityFacts().TaskSettledAtMs == nil {
		t.Fatal("the unmatched termination keeps the gap covered")
	}

	rtNoErr(relay.KimiNativeTurnsChanged([]KimiNativeTurn{kimiNotificationTurn(2, 2_000, false)}))
	rtEqual(t, len(relay.kimiTaskSettlementsPending), 0)
	rtNoErr(relay.KimiNativeTurnsChanged([]KimiNativeTurn{kimiNotificationTurn(2, 2_000, true)}))
	if relay.ActivityFacts().TaskSettledAtMs != nil {
		t.Fatal("no unmatched termination remains")
	}
}

func TestKimiNativeTerminationDuringATurnSurvivesAnUnrelatedSuccessor(t *testing.T) {
	relay := kimiNativeRelay(t, t.TempDir())
	rtNoErr(relay.KimiNativeTurnsChanged([]KimiNativeTurn{kimiNotificationTurn(1, 1_000, false)}))
	rtNoErr(relay.KimiBackgroundTasksChanged([]KimiBackgroundTask{kimiBuildTask("bash-held")}, kimiIDSet(), kimiIDSet("bash-held")))
	rtNoErr(relay.KimiBackgroundTasksChanged(nil, kimiIDSet(), kimiIDSet("bash-held")))
	rtEqual(t, len(relay.kimiTaskSettlementsPending), 1)
	if relay.ActivityFacts().TaskSettledAtMs != nil {
		t.Fatal("the autonomous turn itself covers the termination")
	}
	rtNoErr(relay.KimiNativeTurnsChanged([]KimiNativeTurn{kimiNotificationTurn(1, 1_000, true)}))
	if relay.ActivityFacts().TaskSettledAtMs == nil {
		t.Fatal("the settle opens the gap")
	}

	// A normal deferred opener is unrelated to the termination: it must not
	// consume the pending successor.
	rtNoErr(relay.KimiNativeTurnsChanged([]KimiNativeTurn{kimiPromptTurn(2, 2_000, false)}))
	rtEqual(t, len(relay.kimiTaskSettlementsPending), 1)
	if relay.ActivityFacts().TaskSettledAtMs != nil {
		t.Fatal("the open turn covers the gap")
	}
	rtNoErr(relay.KimiNativeTurnsChanged([]KimiNativeTurn{kimiPromptTurn(2, 2_000, true)}))
	rtEqual(t, len(relay.kimiTaskSettlementsPending), 1)
	if relay.ActivityFacts().TaskSettledAtMs == nil {
		t.Fatal("the gap is still owed after the unrelated turn")
	}

	rtNoErr(relay.KimiNativeTurnsChanged([]KimiNativeTurn{kimiNotificationTurn(3, 3_000, false)}))
	rtEqual(t, len(relay.kimiTaskSettlementsPending), 0)
	if relay.ActivityFacts().TaskSettledAtMs != nil {
		t.Fatal("the notification turn answered the gap")
	}
}

func TestKimiNativeNotificationIdentityConsumesOnlyItsOwnTermination(t *testing.T) {
	relay := kimiNativeRelay(t, t.TempDir())
	rtNoErr(relay.KimiBackgroundTasksChanged([]KimiBackgroundTask{kimiBuildTask("bash-a"), kimiBuildTask("bash-b")}, kimiIDSet(), kimiIDSet("bash-a", "bash-b")))
	rtNoErr(relay.KimiBackgroundTasksChanged(nil, kimiIDSet(), kimiIDSet("bash-a", "bash-b")))
	rtEqual(t, len(relay.kimiTaskSettlementsPending), 2)

	// A notification for an unrelated task consumes nothing.
	unrelated := kimiNotificationTurn(1, 1_000, false)
	unseen := "bash-unseen"
	unrelated.NotificationTaskID = &unseen
	rtNoErr(relay.KimiNativeTurnsChanged([]KimiNativeTurn{unrelated}))
	rtEqual(t, len(relay.kimiTaskSettlementsPending), 2)

	second := kimiNotificationTurn(2, 2_000, false)
	named := "bash-b"
	second.NotificationTaskID = &named
	rtNoErr(relay.KimiNativeTurnsChanged([]KimiNativeTurn{second}))
	var remaining []string
	for _, settlement := range relay.kimiTaskSettlementsPending {
		if settlement.taskID != nil {
			remaining = append(remaining, *settlement.taskID)
		}
	}
	if !slices.Equal(remaining, []string{"bash-a"}) {
		t.Fatalf("only the named task's termination is consumed: %v", remaining)
	}
}

func followUpFor(completion *core.TurnCompletion) core.RelayCommand {
	return core.RelayCommandHoldFollowUp{
		CompletedCommandID: completion.CommandID,
		CompletedOrdinal:   completion.CompletedOrdinal,
		Kind:               core.HoldFollowUpKindProcessesExited,
		Running:            []string{},
	}
}

// The daemon's own observation can predate the worker's task-settle fact,
// so a processes-exited wake may arrive while the notification turn is
// still imminent. The worker rechecks its own view and refuses it as
// retryable, so the daemon retries the same id instead of reporting the old
// turn; once the window is over the same id is accepted.
func TestAProcessesExitedWakeWaitsOutAnImminentNotificationTurn(t *testing.T) {
	relay := rtMust(DurableRelayOpen(t.TempDir(), session, "test"))
	rtMust(relay.RecordObservation(core.RelayObservationSessionConfigured{ConfigOptions: nil}))
	submitRelay(relay, "held-task", prompt("work"))
	rtMust(relay.ClaimPendingCommands(true))
	finishPrompt(relay, "held-task")
	completion := relay.OperationalState().TurnCompletion
	if completion == nil {
		t.Fatal("the prompt completion is current")
	}
	rtEqual(t, completion.CommandID, "held-task")
	relay.noteTaskSettled()
	facts := relay.ActivityFacts()
	if !core.TurnImminent(&facts, core.EpochMillis()) {
		t.Fatal("the settle must make a turn imminent for this test")
	}
	_, refused, err := relay.submitCommand("hold-wake-probe", followUpFor(completion))
	rtNoErr(err)
	if refused == nil || refused.Code != core.RelayErrorCodeInvalidState {
		t.Fatalf("refused %#v", refused)
	}
	if !refused.Retryable {
		t.Fatal("an imminent turn is not a stale completion")
	}

	// The same command id is still free: the refusal accepted nothing.
	expired := core.EpochMillis() - core.ImminentTurnWindowMs - 1
	relay.taskSettledAtMs = &expired
	submitRelay(relay, "hold-wake-probe", followUpFor(completion))

	// A later harness ordinal is permanent: it can never become current
	// again, so it takes the non-retryable stale path even after that turn
	// settles.
	relay.Shutdown()
	relay = rtMust(DurableRelayOpen(t.TempDir(), session, "test"))
	rtMust(relay.RecordObservation(core.RelayObservationSessionConfigured{ConfigOptions: nil}))
	submitRelay(relay, "held-task", prompt("work"))
	rtMust(relay.ClaimPendingCommands(true))
	finishPrompt(relay, "held-task")
	completion = relay.OperationalState().TurnCompletion
	if completion == nil {
		t.Fatal("the prompt completion is current")
	}
	rtNoErr(relay.openHarnessTurnIfAllowed())
	_, refused, err = relay.submitCommand("hold-wake-after-open", followUpFor(completion))
	rtNoErr(err)
	if refused == nil || refused.Code != core.RelayErrorCodeInvalidState || refused.Retryable {
		t.Fatalf("a later harness turn makes the old completion permanently stale: %#v", refused)
	}
	rtNoErr(relay.settleHarnessTurn(nil, "end_turn"))
	_, refused, err = relay.submitCommand("hold-wake-after-settle", followUpFor(completion))
	rtNoErr(err)
	if refused == nil || refused.Code != core.RelayErrorCodeInvalidState || refused.Retryable {
		t.Fatalf("a later harness ordinal can never become current again: %#v", refused)
	}
}

func TestKimiNativeTerminationAnsweredByTheSameScanDoesNotArmAWindow(t *testing.T) {
	relay := kimiNativeRelay(t, t.TempDir())
	rtNoErr(relay.KimiBackgroundTasksChanged([]KimiBackgroundTask{kimiBuildTask("bash-same-scan")}, kimiIDSet(), kimiIDSet("bash-same-scan")))
	// The monitor feeds the notification opener before the task level; the
	// task termination in the same scan is already answered.
	turn := kimiNotificationTurn(1, 1_000, false)
	named := "bash-same-scan"
	turn.NotificationTaskID = &named
	rtNoErr(relay.KimiNativeTurnsChanged([]KimiNativeTurn{turn}))
	rtNoErr(relay.KimiBackgroundTasksChanged(nil, kimiIDSet(), kimiIDSet("bash-same-scan")))
	if len(relay.kimiTaskSettlementsPending) != 0 {
		t.Fatal("the opener in this scan already answered the termination")
	}
	rtNoErr(relay.KimiNativeTurnsChanged([]KimiNativeTurn{kimiNotificationTurn(1, 1_000, true)}))
	if relay.ActivityFacts().TaskSettledAtMs != nil {
		t.Fatal("no stale window is armed after the answered turn settles")
	}
}

func TestKimiNativeUnmatchedTerminationExpiresInsteadOfRearming(t *testing.T) {
	relay := kimiNativeRelay(t, t.TempDir())
	rtNoErr(relay.KimiBackgroundTasksChanged([]KimiBackgroundTask{kimiBuildTask("bash-never-notified")}, kimiIDSet(), kimiIDSet("bash-never-notified")))
	rtNoErr(relay.KimiBackgroundTasksChanged(nil, kimiIDSet(), kimiIDSet("bash-never-notified")))
	rtEqual(t, len(relay.kimiTaskSettlementsPending), 1)
	if relay.kimiTaskSettlementsPending[0].deadlineMs == nil || relay.ActivityFacts().TaskSettledAtMs == nil {
		t.Fatal("the gap is open with a deadline")
	}

	// No notification turn ever arrives. Age its only window past the
	// bound: a later unrelated turn must not re-arm the guard.
	expired := core.EpochMillis() - core.ImminentTurnWindowMs - 1
	relay.kimiTaskSettlementsPending[0].deadlineMs = &expired
	rtNoErr(relay.KimiNativeTurnsChanged([]KimiNativeTurn{kimiPromptTurn(1, 1_000, false)}))
	rtNoErr(relay.KimiNativeTurnsChanged([]KimiNativeTurn{kimiPromptTurn(1, 1_000, true)}))
	if len(relay.kimiTaskSettlementsPending) != 0 {
		t.Fatal("the expired settlement is dropped")
	}
	if relay.ActivityFacts().TaskSettledAtMs != nil {
		t.Fatal("an expired unmatched termination must not re-arm on a later completion")
	}
}

func kimiPendingTaskIDs(relay *DurableRelay) []string {
	var ids []string
	for _, settlement := range relay.kimiTaskSettlementsPending {
		if settlement.taskID != nil {
			ids = append(ids, *settlement.taskID)
		}
	}
	return ids
}

func kimiSettledAt(t *testing.T, facts core.ActivityFacts, want int64) {
	t.Helper()
	if facts.TaskSettledAtMs == nil || *facts.TaskSettledAtMs != want {
		t.Fatalf("task settled at %v, want %d", facts.TaskSettledAtMs, want)
	}
}

func TestKimiNativeOpenerDuringAConfigRequestIsReconciledBeforeQueueRelease(t *testing.T) {
	relay := kimiNativeRelay(t, t.TempDir())
	submitRelay(relay, "config-cmd", setConfig("model", "kimi-k3"))
	rtEqual(t, len(rtMust(relay.ClaimPendingCommands(true))), 1)
	rtNoErr(relay.KimiNativeTurnsChanged([]KimiNativeTurn{kimiNotificationTurn(1, 1_000, false)}))
	if relay.snapshot.HarnessTurn != nil {
		t.Fatal("a configuration request owns the boundary")
	}
	if len(relay.kimiHeldNativeTurns) == 0 {
		t.Fatal("the opener is retained")
	}
	submitRelay(relay, "queued-after-config", prompt("next"))

	rtMust(relay.RecordCommandCompleted("config-cmd", core.RelayCommandOutcomeConfigured{}))
	turn := relay.snapshot.AutonomousHarnessTurn()
	if turn == nil {
		t.Fatal("the deferred opener is reconciled at config completion")
	}
	configCompleted := uint64(0)
	found := false
	for _, event := range rtMust(relay.EventsAfter(0, core.RelayEventGenesisDigest)) {
		if completed, ok := event.Observation.(core.RelayObservationCommandCompleted); ok && completed.CommandID == "config-cmd" {
			configCompleted, found = event.Ordinal, true
			break
		}
	}
	if !found {
		t.Fatal("the config completion is journaled")
	}
	if !(turn.FirstOrdinal > configCompleted) {
		t.Fatalf("turn %d, config %d", turn.FirstOrdinal, configCompleted)
	}
	rtEqual(t, queuedCommandIDs(relay), []string{"queued-after-config"})
	if len(rtMust(relay.ClaimPendingCommands(true))) != 0 {
		t.Fatal("the reconciled harness turn holds queued work")
	}
	rtNoErr(relay.KimiNativeTurnsChanged([]KimiNativeTurn{kimiNotificationTurn(1, 1_000, true)}))
	rtEqual(t, rtMust(relay.ClaimPendingCommands(true))[0].CommandID, "queued-after-config")
}

func TestKimiNativeMultipleTurnsDuringAConfigRequestApplyInOrder(t *testing.T) {
	relay := kimiNativeRelay(t, t.TempDir())
	submitRelay(relay, "config-cmd", setConfig("model", "kimi-k3"))
	rtEqual(t, len(rtMust(relay.ClaimPendingCommands(true))), 1)
	// One scan during the configuration request carries a finished turn and
	// the next opener. The ordered queue keeps both; a single slot would lose
	// the first one.
	rtNoErr(relay.KimiNativeTurnsChanged([]KimiNativeTurn{
		kimiNotificationTurn(1, 1_000, true),
		kimiPromptTurn(2, 2_000, false),
	}))
	if relay.snapshot.HarnessTurn != nil {
		t.Fatal("a configuration request owns the boundary")
	}
	rtEqual(t, len(relay.kimiHeldNativeTurns), 2)
	rtMust(relay.RecordCommandCompleted("config-cmd", core.RelayCommandOutcomeConfigured{}))
	events := kimiHarnessTurnEvents(relay)
	rtEqual(t, len(events), 3)
	if !kimiIsStarted(events[0].observation) {
		t.Fatalf("event 0 %#v", events[0].observation)
	}
	if !kimiSettledFrom(events[1].observation, events[0].ordinal) {
		t.Fatalf("event 1 %#v", events[1].observation)
	}
	if !kimiIsStarted(events[2].observation) {
		t.Fatalf("event 2 %#v", events[2].observation)
	}
	open := relay.snapshot.AutonomousHarnessTurn()
	if open == nil {
		t.Fatal("the second turn is open")
	}
	rtEqual(t, open.FirstOrdinal, events[2].ordinal)
}

func TestKimiNativeMultipleTurnsDuringAFailedConfigRequestApplyInOrder(t *testing.T) {
	relay := kimiNativeRelay(t, t.TempDir())
	submitRelay(relay, "config-cmd", setConfig("model", "kimi-k3"))
	rtEqual(t, len(rtMust(relay.ClaimPendingCommands(true))), 1)
	rtNoErr(relay.KimiNativeTurnsChanged([]KimiNativeTurn{
		kimiNotificationTurn(1, 1_000, true),
		kimiPromptTurn(2, 2_000, false),
	}))
	rtEqual(t, len(relay.kimiHeldNativeTurns), 2)
	rtMust(relay.RecordCommandRejected("config-cmd", core.OutcomeReasonAdmissionRejected, "configuration refused"))
	events := kimiHarnessTurnEvents(relay)
	rtEqual(t, len(events), 3)
	if !kimiSettledFrom(events[1].observation, events[0].ordinal) {
		t.Fatalf("event 1 %#v", events[1].observation)
	}
	if !kimiIsStarted(events[2].observation) {
		t.Fatalf("event 2 %#v", events[2].observation)
	}
}

func TestKimiNativeOpenerEndingDuringAConfigRequestSettlesAtReconciliation(t *testing.T) {
	relay := kimiNativeRelay(t, t.TempDir())
	submitRelay(relay, "config-cmd", setConfig("model", "kimi-k3"))
	rtMust(relay.ClaimPendingCommands(true))
	rtNoErr(relay.KimiNativeTurnsChanged([]KimiNativeTurn{kimiNotificationTurn(1, 1_000, true)}))
	rtEqual(t, len(kimiHarnessTurnEvents(relay)), 0)
	rtMust(relay.RecordCommandCompleted("config-cmd", core.RelayCommandOutcomeConfigured{}))
	events := kimiHarnessTurnEvents(relay)
	rtEqual(t, len(events), 2)
	settled, ok := events[1].observation.(core.RelayObservationHarnessTurnSettled)
	if !kimiIsStarted(events[0].observation) || !ok || settled.Autonomous == nil ||
		settled.Autonomous.StartOrdinal != events[0].ordinal || settled.Autonomous.StopReason != "end_turn" {
		t.Fatalf("events %#v", events)
	}
	if relay.snapshot.HarnessTurn != nil {
		t.Fatal("the turn settled")
	}
}

func TestKimiNativeConfigFailureReconcilesTheDeferredOpener(t *testing.T) {
	relay := kimiNativeRelay(t, t.TempDir())
	submitRelay(relay, "config-cmd", setConfig("model", "kimi-k3"))
	rtMust(relay.ClaimPendingCommands(true))
	rtNoErr(relay.KimiNativeTurnsChanged([]KimiNativeTurn{kimiNotificationTurn(1, 1_000, false)}))
	if relay.snapshot.HarnessTurn != nil {
		t.Fatal("the request owns the boundary")
	}
	rtMust(relay.RecordCommandRejected("config-cmd", core.OutcomeReasonAdmissionRejected, "configuration refused"))
	if relay.snapshot.AutonomousHarnessTurn() == nil {
		t.Fatal("a failed configuration still reconciles the retained opener")
	}
}

func TestKimiNativeFreshTerminationStartedAndEndedBetweenScansIsCounted(t *testing.T) {
	relay := kimiNativeRelay(t, t.TempDir())
	// The follower saw task.started + task.terminated in one append, so the
	// active level never contained it.
	rtNoErr(relay.KimiNativeTasksTerminated([]string{"bash-between-scans"}))
	rtNoErr(relay.KimiBackgroundTasksChanged(nil, kimiIDSet(), kimiIDSet()))
	if got := kimiPendingTaskIDs(relay); !slices.Equal(got, []string{"bash-between-scans"}) {
		t.Fatalf("pending %v", got)
	}
	if relay.ActivityFacts().TaskSettledAtMs == nil {
		t.Fatal("the gap is open")
	}

	notification := kimiNotificationTurn(1, 1_000, false)
	named := "bash-between-scans"
	notification.NotificationTaskID = &named
	rtNoErr(relay.KimiNativeTurnsChanged([]KimiNativeTurn{notification}))
	rtEqual(t, len(relay.kimiTaskSettlementsPending), 0)
}

func TestKimiNativeFixedWindowDoesNotResetOnALaterSettle(t *testing.T) {
	relay := kimiNativeRelay(t, t.TempDir())
	rtNoErr(relay.KimiBackgroundTasksChanged([]KimiBackgroundTask{kimiBuildTask("bash-fixed-window")}, kimiIDSet(), kimiIDSet("bash-fixed-window")))
	rtNoErr(relay.KimiBackgroundTasksChanged(nil, kimiIDSet(), kimiIDSet("bash-fixed-window")))
	if relay.kimiTaskWindowDeadlineAtMs == nil {
		t.Fatal("the gap publishes a fixed deadline")
	}
	deadline := *relay.kimiTaskWindowDeadlineAtMs
	facts := relay.ActivityFacts()
	// The public settle time is derived from the deadline.
	kimiSettledAt(t, facts, deadline-core.ImminentTurnWindowMs)
	// A later turn ending inside the window re-publishes the same deadline;
	// it must not move the clock to now and extend the guard.
	relay.refreshKimiTaskWindow()
	if relay.kimiTaskWindowDeadlineAtMs == nil || *relay.kimiTaskWindowDeadlineAtMs != deadline {
		t.Fatalf("deadline %v, want %d", relay.kimiTaskWindowDeadlineAtMs, deadline)
	}
	kimiSettledAt(t, relay.ActivityFacts(), deadline-core.ImminentTurnWindowMs)
	if !core.TurnImminent(&facts, deadline) {
		t.Fatal("imminent at the deadline")
	}
	if core.TurnImminent(&facts, deadline+1) {
		t.Fatal("expiry is exactly the fixed deadline")
	}
	if !core.QuietAt(&facts, deadline+1).IsYes() {
		t.Fatal("quiet after the deadline")
	}
}

func TestKimiNativeStaggeredWindowsHoldUntilTheLatestDeadlineAndConsumeByIdentity(t *testing.T) {
	relay := kimiNativeRelay(t, t.TempDir())
	now := core.EpochMillis()
	early := now + 1_000
	late := now + 59_000
	earlyID, lateID := "bash-early", "bash-late"
	relay.kimiTaskSettlementsPending = []kimiTaskSettlement{
		{taskID: &earlyID, deadlineMs: &early},
		{taskID: &lateID, deadlineMs: &late},
	}
	relay.refreshKimiTaskWindow()
	if relay.kimiTaskWindowDeadlineAtMs == nil || *relay.kimiTaskWindowDeadlineAtMs != late {
		t.Fatalf("the guard must last while any unmatched task is inside its window: %v", relay.kimiTaskWindowDeadlineAtMs)
	}
	kimiSettledAt(t, relay.ActivityFacts(), late-core.ImminentTurnWindowMs)

	// An unrelated turn ending inside the window re-publishes the latest
	// fixed deadline; it must not reset the clock to now.
	rtNoErr(relay.KimiNativeTurnsChanged([]KimiNativeTurn{kimiPromptTurn(1, now, false)}))
	rtNoErr(relay.KimiNativeTurnsChanged([]KimiNativeTurn{kimiPromptTurn(1, now, true)}))
	if relay.kimiTaskWindowDeadlineAtMs == nil || *relay.kimiTaskWindowDeadlineAtMs != late {
		t.Fatalf("deadline %v, want %d", relay.kimiTaskWindowDeadlineAtMs, late)
	}
	facts := relay.ActivityFacts()
	kimiSettledAt(t, facts, late-core.ImminentTurnWindowMs)
	if !core.TurnImminent(&facts, late) || core.TurnImminent(&facts, late+1) {
		t.Fatal("the window ends at the late deadline")
	}

	// The notification naming the late task consumes only that settlement;
	// the earlier task's still-live window owns the public deadline.
	lateTurn := kimiNotificationTurn(2, now+1, false)
	lateTurn.NotificationTaskID = &lateID
	rtNoErr(relay.KimiNativeTurnsChanged([]KimiNativeTurn{lateTurn}))
	rtNoErr(relay.KimiNativeTurnsChanged([]KimiNativeTurn{kimiNotificationTurn(2, now+1, true)}))
	if got := kimiPendingTaskIDs(relay); !slices.Equal(got, []string{"bash-early"}) {
		t.Fatalf("pending %v", got)
	}
	if relay.kimiTaskWindowDeadlineAtMs == nil || *relay.kimiTaskWindowDeadlineAtMs != early {
		t.Fatalf("deadline %v, want %d", relay.kimiTaskWindowDeadlineAtMs, early)
	}
	facts = relay.ActivityFacts()
	kimiSettledAt(t, facts, early-core.ImminentTurnWindowMs)
	if !core.TurnImminent(&facts, early) || core.TurnImminent(&facts, early+1) {
		t.Fatal("the window ends at the early deadline")
	}

	earlyTurn := kimiNotificationTurn(3, now+2, false)
	earlyTurn.NotificationTaskID = &earlyID
	rtNoErr(relay.KimiNativeTurnsChanged([]KimiNativeTurn{earlyTurn}))
	rtNoErr(relay.KimiNativeTurnsChanged([]KimiNativeTurn{kimiNotificationTurn(3, now+2, true)}))
	if len(relay.kimiTaskSettlementsPending) != 0 || relay.kimiTaskWindowDeadlineAtMs != nil || relay.ActivityFacts().TaskSettledAtMs != nil {
		t.Fatal("every settlement was answered")
	}
}
