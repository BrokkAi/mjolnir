package worker

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/acp-go/jsonvalue"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func autoParkReservation(t *testing.T, relay *DurableRelay, request core.RelayRequestReserveAutoParkIdle) core.RelayResponsePayloadAutoParkReservation {
	t.Helper()
	response := relay.Handle(relayRequest("reserve-auto-park", request))
	body, ok := response.Body.(core.RelayResponseBodyOk)
	if !ok {
		t.Fatalf("%#v", response)
	}
	reservation, ok := body.Payload.(core.RelayResponsePayloadAutoParkReservation)
	if !ok {
		t.Fatalf("%#v", body.Payload)
	}
	return reservation
}

func autoParkConfirmation(t *testing.T, relay *DurableRelay, request core.RelayRequestConfirmAutoParkIdle) core.RelayResponsePayloadAutoParkConfirmed {
	t.Helper()
	response := relay.handleWithPreparation(relayRequest("confirm-auto-park", request), nil, nil, 77)
	body, ok := response.Body.(core.RelayResponseBodyOk)
	if !ok {
		t.Fatalf("%#v", response)
	}
	confirmed, ok := body.Payload.(core.RelayResponsePayloadAutoParkConfirmed)
	if !ok {
		t.Fatalf("%#v", body.Payload)
	}
	return confirmed
}

func autoParkReady(t *testing.T, relay *DurableRelay, commandID string) (uint64, int64) {
	t.Helper()
	reservation := autoParkReservation(t, relay, core.RelayRequestReserveAutoParkIdle{CommandID: commandID})
	if reservation.Ordinal == nil {
		t.Fatalf("reservation was refused: %#v", reservation)
	}
	claimed, err := relay.ClaimPendingCommands(true)
	if err != nil || len(claimed) != 1 {
		t.Fatalf("claim barrier: %v %#v", err, claimed)
	}
	if _, err := relay.RecordCheckpointReady(commandID); err != nil {
		t.Fatal(err)
	}
	launch := relay.harnessLaunch.Load()
	if relay.snapshot.CheckpointReadyThrough == nil || launch == nil || launch.ReadyMs <= 0 {
		t.Fatalf("checkpoint or launch is not ready: %#v %#v", relay.snapshot.CheckpointReadyThrough, launch)
	}
	return *relay.snapshot.CheckpointReadyThrough, launch.ReadyMs
}

func autoParkWaitTimers(t *testing.T, relay *RelayCell, count int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		actual := RelayReadValue(relay, func(relay *DurableRelay) int { return len(relay.activeTimers) })
		if actual == count {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("active timer count is %d, want %d", actual, count)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestAutoParkIdleClockDefersWithoutJournalingBarrier(t *testing.T) {
	relay := readySuspendRelay(t, t.TempDir())
	defer relay.Shutdown()
	now := core.EpochMillis()
	idleSince := now - 10_000
	relay.workerStartMs = now
	relay.lastBlockerEndedMs = now
	relay.snapshot.IdleSinceMs = &idleSince
	before := relay.snapshot.LatestOrdinal
	reservation := autoParkReservation(t, relay, core.RelayRequestReserveAutoParkIdle{CommandID: "too-new", MinIdleMs: 60_000})
	if reservation.Ordinal != nil || reservation.BusyReason != nil || reservation.RetryAfterMs == nil ||
		*reservation.RetryAfterMs <= 0 || *reservation.RetryAfterMs > 60_000 {
		t.Fatalf("%#v", reservation)
	}
	if relay.snapshot.LatestOrdinal != before {
		t.Fatal("a minimum-idle refusal journaled a barrier")
	}
	if _, dispatched := relay.snapshot.Dispatches["too-new"]; dispatched {
		t.Fatal("a minimum-idle refusal admitted a barrier")
	}
	relay.workerStartMs = now - 61_000
	relay.lastBlockerEndedMs = now - 61_000
	idleSince = now - 61_000
	relay.snapshot.IdleSinceMs = &idleSince
	reservation = autoParkReservation(t, relay, core.RelayRequestReserveAutoParkIdle{CommandID: "old-enough", MinIdleMs: 60_000})
	if reservation.Ordinal == nil {
		t.Fatalf("%#v", reservation)
	}
}

func TestAutoParkBlockerEndsAdvanceTheIdleFloor(t *testing.T) {
	for _, kind := range []string{"monitor", "timer", "turn"} {
		t.Run(kind, func(t *testing.T) {
			relay := readySuspendRelay(t, t.TempDir())
			defer relay.Shutdown()
			relay.lastBlockerEndedMs = core.EpochMillis() - 10_000
			before := relay.lastBlockerEndedMs
			switch kind {
			case "monitor":
				if registered, err := relay.registerMonitor("monitor", "watching"); err != nil || !registered {
					t.Fatalf("%v %v", registered, err)
				}
				relay.unregisterMonitor("monitor")
			case "timer":
				if registered, err := relay.registerTimer("timer", "wakeup"); err != nil || !registered {
					t.Fatalf("%v %v", registered, err)
				}
				relay.unregisterTimer("timer")
			case "turn":
				submitRelay(relay, "turn-command", prompt("work"))
				if _, err := relay.ClaimPendingCommands(true); err != nil {
					t.Fatal(err)
				}
				finishPrompt(relay, "turn-command")
			}
			if relay.lastBlockerEndedMs <= before {
				t.Fatalf("blocker end did not advance: before=%d after=%d", before, relay.lastBlockerEndedMs)
			}
			reservation := autoParkReservation(t, relay, core.RelayRequestReserveAutoParkIdle{CommandID: "fresh-blocker", MinIdleMs: 60_000})
			if reservation.RetryAfterMs == nil || reservation.Ordinal != nil {
				t.Fatalf("%#v", reservation)
			}
		})
	}
}

func TestAutoParkStrictBlockersRefuseReservation(t *testing.T) {
	tests := []struct {
		name  string
		setup func(*DurableRelay)
	}{
		{name: "review", setup: func(relay *DurableRelay) { relay.snapshot.ReviewOpen = true }},
		{name: "terminal", setup: func(relay *DurableRelay) { relay.sessionTerminals = 1 }},
		{name: "monitor", setup: func(relay *DurableRelay) {
			if _, err := relay.registerMonitor("monitor", "watching"); err != nil {
				panic(err)
			}
		}},
		{name: "timer", setup: func(relay *DurableRelay) {
			if _, err := relay.registerTimer("timer", "cron"); err != nil {
				panic(err)
			}
		}},
		{name: "waking mail", setup: func(relay *DurableRelay) {
			if err := relay.DeliverAgentWake("test", "wake", "wake"); err != nil {
				panic(err)
			}
		}},
		{name: "hook lease", setup: func(relay *DurableRelay) {
			relay.activeHookLease = &core.MailboxHookLease{LeaseID: "lease"}
		}},
		{name: "local review", setup: func(relay *DurableRelay) {
			relay.autoParkLocalBusy = func() *string { reason := "a local review request is still pending"; return &reason }
		}},
		{name: "peer send", setup: func(relay *DurableRelay) {
			relay.autoParkLocalBusy = func() *string { reason := "a peer mailbox send is still in flight"; return &reason }
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			relay := readySuspendRelay(t, t.TempDir())
			defer relay.Shutdown()
			test.setup(relay)
			reservation := autoParkReservation(t, relay, core.RelayRequestReserveAutoParkIdle{CommandID: "blocked"})
			if reservation.Ordinal != nil || reservation.BusyReason == nil {
				t.Fatalf("%#v", reservation)
			}
		})
	}
}

func TestAutoParkPassiveMailDoesNotBlockAndSurvivesReopen(t *testing.T) {
	root := t.TempDir()
	relay := readySuspendRelay(t, root)
	if err := relay.DeliverAgentMessage("project-memory", "passive", "note"); err != nil {
		t.Fatal(err)
	}
	reservation := autoParkReservation(t, relay, core.RelayRequestReserveAutoParkIdle{CommandID: "passive-mail"})
	if reservation.Ordinal == nil {
		t.Fatalf("%#v", reservation)
	}
	relay.Shutdown()
	reopened, err := openRelay(t, root, session, "test")
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Shutdown()
	if len(reopened.snapshot.PendingMailboxEvents) != 1 || reopened.snapshot.PendingMailboxEvents[0].Wake {
		t.Fatalf("%#v", reopened.snapshot.PendingMailboxEvents)
	}
}

func TestAutoParkConfirmRejectsChangedCutWorkAndLaunch(t *testing.T) {
	for _, test := range []struct {
		name  string
		spoil func(*DurableRelay, int64)
	}{
		{name: "spoiled cut", spoil: func(relay *DurableRelay, _ int64) {
			if err := relay.spoilCheckpointCut(); err != nil {
				panic(err)
			}
		}},
		{name: "concurrent work", spoil: func(relay *DurableRelay, _ int64) { relay.sessionTerminals = 1 }},
		{name: "launch change", spoil: func(relay *DurableRelay, readyMs int64) {
			relay.harnessLaunch.Store(&harnessLaunchRecord{ReadyMs: readyMs + 1})
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			relay := readySuspendRelay(t, t.TempDir())
			defer relay.Shutdown()
			cursor, launchReadyMs := autoParkReady(t, relay, "park-command")
			test.spoil(relay, launchReadyMs)
			confirmed := autoParkConfirmation(t, relay, core.RelayRequestConfirmAutoParkIdle{
				CommandID: "park-command", ReadyCursor: cursor, LaunchReadyMs: launchReadyMs,
			})
			if confirmed.Confirmed || confirmed.Reason == nil || relay.autoParkSealedFor != nil {
				t.Fatalf("%#v seal=%v", confirmed, relay.autoParkSealedFor)
			}
		})
	}
}

func TestAutoParkConfirmedSealRefusesWorkAndReleases(t *testing.T) {
	for _, release := range []string{"barrier", "connection"} {
		t.Run(release, func(t *testing.T) {
			relay := readySuspendRelay(t, t.TempDir())
			cursor, launchReadyMs := autoParkReady(t, relay, "park-command")
			confirmed := autoParkConfirmation(t, relay, core.RelayRequestConfirmAutoParkIdle{
				CommandID: "park-command", ReadyCursor: cursor, LaunchReadyMs: launchReadyMs,
			})
			if !confirmed.Confirmed || relay.autoParkSealedFor == nil {
				t.Fatalf("%#v", confirmed)
			}
			if _, err := relay.registerMonitor("late-monitor", "late"); err == nil {
				t.Fatal("a monitor was admitted after confirmation")
			}
			if _, err := relay.registerTimer("late-timer", "late"); err == nil {
				t.Fatal("a timer was admitted after confirmation")
			}
			if err := relay.DeliverAgentWake("test", "late-wake", "late"); err == nil {
				t.Fatal("a waking delivery was admitted after confirmation")
			}
			if _, refusal, err := relay.submitCommand("late-prompt", prompt("late")); err != nil || refusal == nil {
				t.Fatalf("prompt refusal=%v err=%v", refusal, err)
			}
			cell := NewRelayCell(relay)
			defer cell.Close()
			if _, err := sessionTerminalAdmission(cell)(); err == nil {
				t.Fatal("a session terminal was admitted after confirmation")
			}
			if release == "connection" {
				cell.Write(func(relay *DurableRelay) {
					relay.releaseAutoParkSealForConnection(1)
					if relay.autoParkSealedFor == nil {
						t.Fatal("another connection released the seal")
					}
					relay.releaseAutoParkSealForConnection(77)
				})
				if relay.autoParkSealedFor != nil {
					t.Fatal("the owning connection did not release the seal")
				}
			}
			cell.Write(func(relay *DurableRelay) {
				if _, _, err := relay.CancelCheckpointBarrierOnDisconnect("park-command"); err != nil {
					t.Fatal(err)
				}
			})
			if relay.autoParkSealedFor != nil {
				t.Fatal("barrier release left the seal in place")
			}
			before := RelayReadValue(cell, func(relay *DurableRelay) int64 { return relay.lastBlockerEndedMs })
			admit := sessionTerminalAdmission(cell)
			releaseTerminal, err := admit()
			if err != nil {
				t.Fatal(err)
			}
			releaseTerminal()
			deadline := time.Now().Add(time.Second)
			for RelayReadValue(cell, func(relay *DurableRelay) int64 { return relay.lastBlockerEndedMs }) <= before {
				if time.Now().After(deadline) {
					t.Fatal("terminal close did not advance the idle floor")
				}
				time.Sleep(5 * time.Millisecond)
			}
		})
	}
}

func TestCheckAutoParkProcessesResponses(t *testing.T) {
	durable := readySuspendRelay(t, t.TempDir())
	readyCheckpoint(durable, "process-check")
	cell := NewRelayCell(durable)
	defer cell.Close()
	observer := workFactsTestObserver("process-check", 4_000_000)
	observer.HarnessLaunch.Store(&harnessLaunchRecord{ReadyMs: 1000})
	request := relayRequest("processes", core.RelayRequestCheckAutoParkProcesses{CommandID: "process-check"})
	check := func(observer *WorkObserver, scan func(*WorkObserver) core.Observed[core.ProcessFacts]) core.RelayResponsePayloadAutoParkProcesses {
		t.Helper()
		response, err := checkAutoParkProcessesResponseWithScan(context.Background(), cell, request, observer, scan)
		if err != nil {
			t.Fatal(err)
		}
		body, ok := response.Body.(core.RelayResponseBodyOk)
		if !ok {
			t.Fatalf("%#v", response)
		}
		return body.Payload.(core.RelayResponsePayloadAutoParkProcesses)
	}
	cleanScan := func(*WorkObserver) core.Observed[core.ProcessFacts] {
		return core.ObservedKnown(core.ProcessFacts{Unattributed: 100})
	}
	clean := check(&observer, cleanScan)
	if !clean.Clean || clean.LaunchReadyMs == nil || *clean.LaunchReadyMs != 1000 || clean.RunningCount != 0 {
		t.Fatalf("%#v", clean)
	}
	running := check(&observer, func(*WorkObserver) core.Observed[core.ProcessFacts] {
		return core.ObservedKnown(core.ProcessFacts{Running: 2})
	})
	if running.Clean || running.RunningCount != 2 || running.Reason == nil {
		t.Fatalf("%#v", running)
	}
	failed := check(&observer, func(*WorkObserver) core.Observed[core.ProcessFacts] {
		return core.ObservedUnavailable[core.ProcessFacts]("scan failed")
	})
	if failed.Clean || failed.Reason == nil || *failed.Reason != "scan failed" {
		t.Fatalf("%#v", failed)
	}
	if answer := check(nil, cleanScan); answer.Clean || answer.Reason == nil {
		t.Fatalf("%#v", answer)
	}
	notReady := workFactsTestObserver("process-check", 4_000_000)
	notReady.HarnessLaunch.Store(&harnessLaunchRecord{})
	if answer := check(&notReady, cleanScan); answer.Clean || answer.Reason == nil {
		t.Fatalf("%#v", answer)
	}
	changed := check(&observer, func(observer *WorkObserver) core.Observed[core.ProcessFacts] {
		observer.HarnessLaunch.Store(&harnessLaunchRecord{ReadyMs: 1001})
		return core.ObservedKnown(core.ProcessFacts{})
	})
	if changed.Clean || changed.Reason == nil || !strings.Contains(*changed.Reason, "changed") {
		t.Fatalf("%#v", changed)
	}
	wrongBarrier := relayRequest("wrong-barrier", core.RelayRequestCheckAutoParkProcesses{CommandID: "other"})
	response, err := checkAutoParkProcessesResponseWithScan(context.Background(), cell, wrongBarrier, &observer, cleanScan)
	if err != nil {
		t.Fatal(err)
	}
	answer := response.Body.(core.RelayResponseBodyOk).Payload.(core.RelayResponsePayloadAutoParkProcesses)
	if answer.Clean || answer.Reason == nil || *answer.Reason != "checkpoint barrier is not active" {
		t.Fatalf("%#v", answer)
	}
}

func TestUtilTimerAdmissionsGenerationAndBarrierRefusal(t *testing.T) {
	root := t.TempDir()
	durable := readySuspendRelay(t, root)
	cell := NewRelayCell(durable)
	defer cell.Close()
	guard := utilMCPTestService(t, root, cell, newDispatchWakeChannel())
	defer guard.Shutdown()
	view, err := utilMCPCronCreate(guard.service, jsonvalue.Object{
		{Key: "cron", Value: "0 0 29 2 *"}, {Key: "prompt", Value: "later"},
	})
	if err != nil {
		t.Fatal(err)
	}
	autoParkWaitTimers(t, cell, 1)
	idValue, _ := view.(jsonvalue.Object).Get("id")
	if _, err := utilMCPCronDelete(guard.service, idValue.(string)); err != nil {
		t.Fatal(err)
	}
	autoParkWaitTimers(t, cell, 0)
	schedule := func(prompt string, minimum time.Duration) error {
		_, err := guard.service.schedule(jsonvalue.Object{
			{Key: "delay_seconds", Value: int64(60)}, {Key: "prompt", Value: prompt}, {Key: "reason", Value: "test"},
		}, minimum)
		return err
	}
	if err := schedule("old", 30*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	if err := schedule("new", 150*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	guard.service.wakeupMu.Lock()
	newGeneration := guard.service.wakeup.generation
	guard.service.wakeupMu.Unlock()
	time.Sleep(60 * time.Millisecond)
	cell.Read(func(relay *DurableRelay) {
		if len(relay.activeTimers) != 1 {
			t.Fatalf("replacement left timers %#v", relay.activeTimers)
		}
		if _, found := relay.activeTimers[fmt.Sprintf("wakeup:%d", newGeneration)]; !found {
			t.Fatalf("old wakeup cleared its replacement: %#v", relay.activeTimers)
		}
	})
	if _, err := guard.service.schedule(jsonvalue.Object{{Key: "stop", Value: true}}, time.Millisecond); err != nil {
		t.Fatal(err)
	}
	autoParkWaitTimers(t, cell, 0)
	cell.Write(func(relay *DurableRelay) { readyCheckpoint(relay, "timer-barrier") })
	if _, err := utilMCPCronCreate(guard.service, jsonvalue.Object{
		{Key: "cron", Value: "0 0 29 2 *"}, {Key: "prompt", Value: "refused"},
	}); err == nil {
		t.Fatal("cron was created behind a barrier")
	}
	if err := schedule("refused", time.Millisecond); err == nil {
		t.Fatal("a wakeup was scheduled behind a barrier")
	}
	autoParkWaitTimers(t, cell, 0)
}

func TestUtilWakeupFailedDeliveryRetainsAdmission(t *testing.T) {
	root := t.TempDir()
	durable := readySuspendRelay(t, root)
	cell := NewRelayCell(durable)
	defer cell.Close()
	wake := newDispatchWakeChannel()
	guard := utilMCPTestService(t, root, cell, wake)
	defer guard.Shutdown()
	cell.Write(func(relay *DurableRelay) { relay.injectCommitWriteFault() })
	if _, err := guard.service.schedule(jsonvalue.Object{
		{Key: "delay_seconds", Value: int64(60)}, {Key: "prompt", Value: "retry"}, {Key: "reason", Value: "test"},
	}, 5*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	cell.Read(func(relay *DurableRelay) {
		if len(relay.activeTimers) != 1 {
			t.Fatal("failed delivery released the wakeup admission")
		}
	})
	select {
	case <-wake.wakes:
	case <-time.After(3 * time.Second):
		t.Fatal("the wakeup was not retried")
	}
	autoParkWaitTimers(t, cell, 0)
}

func TestTimersBlockIdleAndSuspendReservations(t *testing.T) {
	relay := readySuspendRelay(t, t.TempDir())
	defer relay.Shutdown()
	if registered, err := relay.registerTimer("timer", "scheduled wakeup"); err != nil || !registered {
		t.Fatalf("%v %v", registered, err)
	}
	response := relay.Handle(relayRequest("idle", core.RelayRequestReserveIdle{CommandID: "idle", Unrequested: true}))
	body := response.Body.(core.RelayResponseBodyOk)
	if reservation := body.Payload.(core.RelayResponsePayloadIdleReservation); reservation.Ordinal != nil {
		t.Fatalf("%#v", reservation)
	}
	busy := relay.suspendBusyReasonIgnoringBarrier(nil, nil)
	if busy == nil || !strings.Contains(busy.String(), "timer") {
		t.Fatalf("%#v", busy)
	}
}

func TestSelectProcessesCountsOrphanedJobMember(t *testing.T) {
	scan := workFactsContext("/bin/hel")
	scan.ObserverChildren[110] = struct{}{}
	rows := []ProcRow{
		workFactsRow(workFactsWorker, 1, 900000, true),
		workFactsRow(101, workFactsWorker, 800000, true),
		workFactsRow(105, 101, 800000, true),
		workFactsRow(110, workFactsWorker, 1000, true),
		workFactsRow(300, 999, 20000, true),
	}
	facts := selectProcesses(rows, &scan, workFactsDescribe)
	if facts.Running != 1 || len(facts.Shown) != 1 || facts.Shown[0].Pid != 300 || !facts.Shown[0].Detached {
		t.Fatalf("orphaned job member: %+v", facts)
	}
}
