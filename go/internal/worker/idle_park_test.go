package worker

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// parkRequest asks relay for a park reservation with scan as the look at the
// worker's processes, and returns the granted ordinal or the refusal.
func parkRequest(t *testing.T, relay *RelayCell, commandID string, minIdle time.Duration, scan func(*WorkObserver) core.Observed[core.ProcessFacts]) (*uint64, string) {
	t.Helper()
	observer := workFactsTestObserver("park", 4_000_000)
	response := reserveIdleForPark(context.Background(), relay, relayRequest(commandID, core.RelayRequestReserveIdle{
		CommandID: commandID, Park: &core.IdleParkTerms{MinIdleMs: uint64(minIdle.Milliseconds())},
	}), nil, &observer, nil, scan)
	return parkAnswer(t, relay, commandID, response)
}

// parkAnswer is the answer to a park reservation. It fails unless the answer
// is either a grant or a refusal with a reason.
func parkAnswer(t *testing.T, relay *RelayCell, commandID string, response core.RelayResponseEnvelope) (*uint64, string) {
	t.Helper()
	reservation, ok := rtOkPayload(t, response).(core.RelayResponsePayloadIdleReservation)
	if !ok || (reservation.Ordinal == nil) == (reservation.Refused == nil) {
		t.Fatalf("park answer %#v", response.Body)
	}
	if reservation.Refused != nil {
		return nil, *reservation.Refused
	}
	return reservation.Ordinal, ""
}

func parkNoProcesses(*WorkObserver) core.Observed[core.ProcessFacts] {
	return core.ObservedKnown(core.ProcessFacts{})
}

func parkHasBarrier(relay *RelayCell) bool {
	return RelayWriteValue(relay, func(owner *DurableRelay) bool {
		return owner.snapshot.CheckpointBarrier != nil || owner.pendingCheckpointBarrier()
	})
}

// "Unknown" is not "none": a process table that cannot be read refuses.
func TestAParkIsRefusedWhenTheProcessTableCannotBeRead(t *testing.T) {
	relay := NewRelayCell(readySuspendRelay(t, t.TempDir()))
	defer relay.Close()
	ordinal, refused := parkRequest(t, relay, "unreadable", 0, func(observer *WorkObserver) core.Observed[core.ProcessFacts] {
		return scanProcessesFrom(observer, func(string) (ProcessTable, error) {
			return ProcessTable{}, errors.New("no process table")
		})
	})
	if ordinal != nil || !strings.Contains(refused, "no process table") || parkHasBarrier(relay) {
		t.Fatalf("ordinal %v, refused %q", ordinal, refused)
	}
}

// A reservation that nobody receives would hold its barrier for good.
func TestAParkLeavesNoBarrierWhenItsConnectionEndsDuringTheScan(t *testing.T) {
	relay := NewRelayCell(readySuspendRelay(t, t.TempDir()))
	defer relay.Close()
	connection, end := context.WithCancel(context.Background())
	defer end()
	observer := workFactsTestObserver("park", 4_000_000)
	response := reserveIdleForPark(connection, relay, relayRequest("abandoned", core.RelayRequestReserveIdle{
		CommandID: "abandoned-command", Park: &core.IdleParkTerms{},
	}), nil, &observer, nil, func(*WorkObserver) core.Observed[core.ProcessFacts] {
		end()
		return parkNoProcesses(nil)
	})
	if ordinal, refused := parkAnswer(t, relay, "abandoned-command", response); ordinal != nil || parkHasBarrier(relay) {
		t.Fatalf("an abandoned park took the reservation: ordinal %v, refused %q", ordinal, refused)
	}
}

// Work that begins after the processes were listed can have started one that
// the list does not show. That holds for work that is over again by the time
// of the decision, and for work the journal does not record.
func TestAParkIsRefusedWhenWorkBeginsWhileProcessesAreListed(t *testing.T) {
	for _, row := range []struct {
		name string
		work func(t *testing.T, relay *RelayCell)
	}{
		{"a turn that is still running", func(t *testing.T, relay *RelayCell) {
			relay.Write(func(owner *DurableRelay) {
				submitRelay(owner, "turn-command", prompt("work"))
				rtMust(owner.ClaimPendingCommands(true))
			})
		}},
		{"a turn that has ended", func(t *testing.T, relay *RelayCell) {
			relay.Write(func(owner *DurableRelay) {
				submitRelay(owner, "turn-command", prompt("work"))
				rtMust(owner.ClaimPendingCommands(true))
				finishPrompt(owner, "turn-command")
			})
		}},
		{"a terminal that was closed again", func(t *testing.T, relay *RelayCell) {
			release, err := sessionTerminalAdmission(relay)(core.RelaySessionTerminalEnsure)
			if err != nil {
				t.Error(err)
				return
			}
			release()
		}},
		{"a monitor that has ended", func(t *testing.T, relay *RelayCell) {
			relay.Write(func(owner *DurableRelay) {
				rtMust(owner.registerMonitor("monitor", "watching"))
				owner.unregisterMonitor("monitor")
			})
		}},
		{"a restart of the agent", func(t *testing.T, relay *RelayCell) {
			relay.Write(func(owner *DurableRelay) {
				owner.ClearAcpReadiness()
				owner.setAcpReady(true)
			})
		}},
	} {
		t.Run(row.name, func(t *testing.T) {
			relay := NewRelayCell(readySuspendRelay(t, t.TempDir()))
			defer relay.Close()
			ordinal, refused := parkRequest(t, relay, "raced-command", 0, func(*WorkObserver) core.Observed[core.ProcessFacts] {
				listed := parkNoProcesses(nil)
				done := make(chan struct{})
				go func() {
					defer close(done)
					row.work(t, relay)
				}()
				<-done
				return listed
			})
			if ordinal != nil || refused == "" || parkHasBarrier(relay) {
				t.Fatalf("parked over it: ordinal %v, refused %q", ordinal, refused)
			}
		})
	}
	// The same steps with nothing in between are granted, so the rows above
	// were refused for the work.
	relay := NewRelayCell(readySuspendRelay(t, t.TempDir()))
	defer relay.Close()
	if ordinal, refused := parkRequest(t, relay, "quiet-command", 0, parkNoProcesses); ordinal == nil {
		t.Fatalf("an idle session was refused: %s", refused)
	}
}

// The idle clock survives a restart of the worker. A worker that was just
// started, because its session was woken or the host rebooted, still gets the
// whole interval.
func TestAParkMeasuresIdleTimeFromTheWorkersStart(t *testing.T) {
	relay := NewRelayCell(readySuspendRelay(t, t.TempDir()))
	defer relay.Close()
	clock := func(opened, idle time.Duration) {
		relay.Write(func(owner *DurableRelay) {
			now := core.EpochMillis()
			since := now - idle.Milliseconds()
			owner.idleFloorMs = now - opened.Milliseconds()
			owner.snapshot.IdleSinceMs = &since
		})
	}
	clock(0, 5*time.Hour)
	if ordinal, refused := parkRequest(t, relay, "just-started", 4*time.Hour, parkNoProcesses); ordinal != nil || !strings.Contains(refused, "idle for") {
		t.Fatalf("ordinal %v, refused %q", ordinal, refused)
	}
	clock(5*time.Hour, 0)
	if ordinal, refused := parkRequest(t, relay, "just-idle-command", 4*time.Hour, parkNoProcesses); ordinal != nil || !strings.Contains(refused, "idle for") {
		t.Fatalf("ordinal %v, refused %q", ordinal, refused)
	}
	// The journal and its idle clock do not show when such work ends.
	for name, work := range map[string]func(){
		"closed-terminal": func() {
			release, err := sessionTerminalAdmission(relay)(core.RelaySessionTerminalEnsure)
			if err != nil {
				t.Fatal(err)
			}
			release()
		},
		"stopped-monitor": func() {
			relay.Write(func(owner *DurableRelay) {
				rtMust(owner.registerMonitor("monitor", "watching"))
				owner.cancelMonitor("monitor")
				rtMust(owner.finishMonitorWithWake("monitor", "ended"))
			})
		},
	} {
		clock(5*time.Hour, 5*time.Hour)
		work()
		if ordinal, refused := parkRequest(t, relay, name, 4*time.Hour, parkNoProcesses); ordinal != nil || !strings.Contains(refused, "idle for") {
			t.Fatalf("%s: ordinal %v, refused %q", name, ordinal, refused)
		}
	}
	clock(5*time.Hour, 5*time.Hour)
	if ordinal, refused := parkRequest(t, relay, "long-idle", 4*time.Hour, parkNoProcesses); ordinal == nil {
		t.Fatal(refused)
	}
}

// Repeating an accepted command ID asks again. It confirms the barrier while
// nothing changed, and refuses for work that appeared under the barrier and
// for a barrier that is gone.
func TestARepeatedParkReservationIsCheckedAgain(t *testing.T) {
	relay := NewRelayCell(readySuspendRelay(t, t.TempDir()))
	defer relay.Close()
	first, refused := parkRequest(t, relay, "park-command", 0, parkNoProcesses)
	if first == nil {
		t.Fatal(refused)
	}
	relay.Write(func(owner *DurableRelay) {
		rtMust(owner.ClaimPendingCommands(true))
		rtMust(owner.RecordCheckpointReady("park-command"))
	})
	if again, refused := parkRequest(t, relay, "park-command", 0, parkNoProcesses); again == nil || *again != *first {
		t.Fatalf("the held reservation was not confirmed: %v %q", again, refused)
	}
	if again, _ := parkRequest(t, relay, "park-command", 0, func(*WorkObserver) core.Observed[core.ProcessFacts] {
		return core.ObservedKnown(core.ProcessFacts{Running: 1})
	}); again != nil {
		t.Fatal("confirmed over a process that appeared under the barrier")
	}
	relay.Write(func(owner *DurableRelay) { submitRelay(owner, "queued-command", prompt("next")) })
	if again, _ := parkRequest(t, relay, "park-command", 0, parkNoProcesses); again != nil {
		t.Fatal("confirmed over a prompt queued behind the barrier")
	}

	released := NewRelayCell(readySuspendRelay(t, t.TempDir()))
	defer released.Close()
	if ordinal, refused := parkRequest(t, released, "park-command", 0, parkNoProcesses); ordinal == nil {
		t.Fatal(refused)
	}
	released.Write(func(owner *DurableRelay) { rtMust2(owner.CancelCheckpointBarrierOnDisconnect("park-command")) })
	if again, _ := parkRequest(t, released, "park-command", 0, parkNoProcesses); again != nil {
		t.Fatal("confirmed a reservation that was released")
	}
}
