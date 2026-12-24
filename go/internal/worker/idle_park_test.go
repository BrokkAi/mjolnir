package worker

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// requestPark asks relay for a park reservation with scan as the look at the
// worker's processes, and returns the granted ordinal or the refusal.
func requestPark(t *testing.T, relay *RelayCell, commandID string, minIdle time.Duration, scan func(*WorkObserver) core.Observed[core.ProcessFacts]) (*uint64, string) {
	t.Helper()
	observer := workFactsTestObserver("park", 4_000_000)
	envelope := relayRequest(commandID, core.RelayRequestReserveIdle{
		CommandID: commandID, Park: &core.IdleParkTerms{MinIdleMs: uint64(minIdle.Milliseconds())},
	})
	response := decidePark(context.Background(), relay, envelope, *parkRequestOf(envelope.Request), nil, &observer, nil, scan)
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
	ordinal, refused := requestPark(t, relay, "unreadable", 0, func(observer *WorkObserver) core.Observed[core.ProcessFacts] {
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
	envelope := relayRequest("abandoned", core.RelayRequestReserveIdle{
		CommandID: "abandoned-command", Park: &core.IdleParkTerms{},
	})
	response := decidePark(connection, relay, envelope, *parkRequestOf(envelope.Request), nil, &observer, nil, func(*WorkObserver) core.Observed[core.ProcessFacts] {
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
			ordinal, refused := requestPark(t, relay, "raced-command", 0, func(*WorkObserver) core.Observed[core.ProcessFacts] {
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
	if ordinal, refused := requestPark(t, relay, "quiet-command", 0, parkNoProcesses); ordinal == nil {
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
	if ordinal, refused := requestPark(t, relay, "just-started", 4*time.Hour, parkNoProcesses); ordinal != nil || !strings.Contains(refused, "idle for") {
		t.Fatalf("ordinal %v, refused %q", ordinal, refused)
	}
	clock(5*time.Hour, 0)
	if ordinal, refused := requestPark(t, relay, "just-idle-command", 4*time.Hour, parkNoProcesses); ordinal != nil || !strings.Contains(refused, "idle for") {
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
		if ordinal, refused := requestPark(t, relay, name, 4*time.Hour, parkNoProcesses); ordinal != nil || !strings.Contains(refused, "idle for") {
			t.Fatalf("%s: ordinal %v, refused %q", name, ordinal, refused)
		}
	}
	clock(5*time.Hour, 5*time.Hour)
	if ordinal, refused := requestPark(t, relay, "long-idle", 4*time.Hour, parkNoProcesses); ordinal == nil {
		t.Fatal(refused)
	}
}

// A command ID that was answered once must not be granted again: its barrier
// may have been released since.
func TestARepeatedParkReservationIsRefused(t *testing.T) {
	relay := NewRelayCell(readySuspendRelay(t, t.TempDir()))
	defer relay.Close()
	if ordinal, refused := requestPark(t, relay, "park-command", 0, parkNoProcesses); ordinal == nil {
		t.Fatal(refused)
	}
	relay.Write(func(owner *DurableRelay) { rtMust2(owner.CancelCheckpointBarrierOnDisconnect("park-command")) })
	if again, _ := requestPark(t, relay, "park-command", 0, parkNoProcesses); again != nil || parkHasBarrier(relay) {
		t.Fatal("granted a reservation that was released")
	}
}

// parkTestQueue opens the tool request queue of relay's worker.
func parkTestQueue(relay *RelayCell, root string) *SubagentEndpoint {
	return rtMust(subagentsOpenEndpoint(root, relay, nil, false, nil))
}

// parkTestRequest has queue accept a tool request of the session's agent.
func parkTestRequest(t *testing.T, queue *SubagentEndpoint, id string, action core.SubagentToolAction) {
	t.Helper()
	request := core.SubagentToolRequest{RequestID: id, CreatedAtMs: core.EpochMillis(), Action: action}
	if accepted, _, _, _, err := queue.enqueueMarkedAtOriginWith(request, nil, nil); err != nil || !accepted {
		t.Fatalf("request %s: accepted %v, error %v", id, accepted, err)
	}
}

// A turn can be interrupted after its agent called park and then a tool whose
// request the daemon has not finished, such as a decision it has not stored.
func TestAParkWaitsForAToolRequestWithAnEffect(t *testing.T) {
	root := t.TempDir()
	relay := parkTestRelay(t, root)
	defer relay.Close()
	queue := parkTestQueue(relay, root)
	parkTestRequest(t, queue, "decision", core.SubagentToolActionProposeDecision{})
	refuses := func(step string) {
		t.Helper()
		if id, refused := parkAsk(t, relay, parkNoProcesses); id != "" || !strings.Contains(refused, "tool request") {
			t.Fatalf("%s: asked %q, refused %q", step, id, refused)
		}
		if ordinal, refused := requestPark(t, relay, step+"-command", 0, parkNoProcesses); ordinal != nil || !strings.Contains(refused, "tool request") || parkHasBarrier(relay) {
			t.Fatalf("%s: ordinal %v, refused %q", step, ordinal, refused)
		}
	}
	refuses("queued")
	rtMust(queue.claimRequests([]string{"decision"}))
	refuses("claimed")

	// A request that changes nothing can be repeated, so it refuses nothing.
	parkTestRequest(t, queue, "listing", core.SubagentToolActionListAgents{})
	rtMust(queue.Complete(core.SubagentToolResult{RequestID: "decision"}))
	relay.Write(func(owner *DurableRelay) {
		submitRelay(owner, "second-command", prompt("park this session"))
		rtMust(owner.ClaimPendingCommands(true))
		rtNoErr(owner.recordParkAnswer(""))
		finishPrompt(owner, "second-command")
	})
	if ordinal, refused := requestPark(t, relay, "finished-command", 0, parkNoProcesses); ordinal == nil {
		t.Fatalf("refused beside a request that changes nothing: %s", refused)
	}
}

// The journal does not record a tool request, so only a second look at the
// queue shows one that was accepted after the first.
func TestAParkIsRefusedWhenAToolRequestArrivesWhileProcessesAreListed(t *testing.T) {
	root := t.TempDir()
	relay := NewRelayCell(readySuspendRelay(t, root))
	defer relay.Close()
	queue := parkTestQueue(relay, root)
	ordinal, refused := requestPark(t, relay, "raced-command", 0, func(*WorkObserver) core.Observed[core.ProcessFacts] {
		parkTestRequest(t, queue, "decision", core.SubagentToolActionProposeDecision{})
		return parkNoProcesses(nil)
	})
	if ordinal != nil || !strings.Contains(refused, "tool request") || parkHasBarrier(relay) {
		t.Fatalf("ordinal %v, refused %q", ordinal, refused)
	}
}

// A tool request can also arrive after the park was granted, before or after
// its barrier is ready. It ends the park, and what waited behind the barrier
// goes on once the connection that asked for the park has ended.
func TestAToolRequestEndsAGrantedPark(t *testing.T) {
	for _, ready := range []bool{false, true} {
		t.Run(fmt.Sprintf("ready=%v", ready), func(t *testing.T) {
			root := t.TempDir()
			relay := NewRelayCell(readySuspendRelay(t, root))
			defer relay.Close()
			queue := parkTestQueue(relay, root)
			if ordinal, refused := requestPark(t, relay, "park-command", 0, parkNoProcesses); ordinal == nil {
				t.Fatal(refused)
			}
			if ready {
				rtMust(claimPendingForDispatch(relay, true, 1, nil))
			}
			relay.Write(func(owner *DurableRelay) { submitRelay(owner, "waiting-command", prompt("next")) })
			parkTestRequest(t, queue, "listing", core.SubagentToolActionListAgents{})
			if !parkHasBarrier(relay) {
				t.Fatal("a request that changes nothing ended the park")
			}
			parkTestRequest(t, queue, "decision", core.SubagentToolActionProposeDecision{})
			if parkHasBarrier(relay) || queue.unfinishedEffects() != 1 {
				t.Fatalf("the park goes on beside %d unfinished request(s)", queue.unfinishedEffects())
			}
			if ordinal, refused := requestPark(t, relay, "again-command", 0, parkNoProcesses); ordinal != nil {
				t.Fatalf("parked again: %v %q", ordinal, refused)
			}
			wake := newDispatchWakeChannel()
			rtNoErr(releaseCheckpointBarriers(relay, wake, map[string]struct{}{"park-command": {}}))
			select {
			case <-wake.receive():
			default:
				t.Fatal("nothing wakes the dispatcher for the prompt behind the barrier")
			}
			if claim := rtMust(claimPendingForDispatch(relay, true, 1, nil)); len(claim.pending) != 1 || claim.pending[0].relayCommand.CommandID != "waiting-command" {
				t.Fatalf("claimed %#v", claim.pending)
			}
		})
	}
}

// Only a park gives way. A Suspend, a Move, a checkpoint or an upgrade that
// holds a barrier keeps it when the agent's tool request arrives, also when a
// park of the same worker was given up before.
func TestAToolRequestLeavesTheBarrierOfOtherOperationsAlone(t *testing.T) {
	for name, reserve := range map[string]core.RelayRequest{
		"suspend":    core.RelayRequestReserveSuspendIdle{CommandID: "other-command"},
		"upgrade":    core.RelayRequestReserveIdle{CommandID: "other-command", Unrequested: true},
		"checkpoint": core.RelayRequestSubmit{CommandID: "other-command", Command: core.RelayCommandBeginCheckpoint{}},
	} {
		for _, ready := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s ready=%v", name, ready), func(t *testing.T) {
				root := t.TempDir()
				relay := NewRelayCell(readySuspendRelay(t, root))
				defer relay.Close()
				queue := parkTestQueue(relay, root)
				if ordinal, refused := requestPark(t, relay, "park-command", 0, parkNoProcesses); ordinal == nil {
					t.Fatal(refused)
				}
				relay.Write(func(owner *DurableRelay) {
					rtMust2(owner.CancelCheckpointBarrierOnDisconnect("park-command"))
					rtOkPayload(t, owner.Handle(relayRequest("other", reserve)))
				})
				if ready {
					rtMust(claimPendingForDispatch(relay, true, 1, nil))
				}
				parkTestRequest(t, queue, "decision", core.SubagentToolActionProposeDecision{})
				if !RelayReadValue(relay, func(owner *DurableRelay) bool { return owner.reservationBarrierLive("other-command") }) {
					t.Fatal("the tool request cancelled the barrier")
				}
			})
		}
	}
}
