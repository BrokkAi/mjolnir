package worker

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// requestPark asks relay for a park reservation with scan as the look at the
// worker's processes, and returns the granted ordinal or the refusal.
func requestPark(t *testing.T, relay *RelayCell, commandID string, minIdle time.Duration, scan func(*WorkObserver) core.Observed[core.ProcessFacts]) (*uint64, string) {
	t.Helper()
	return requestReservation(t, relay, core.RelayRequestReserveIdle{
		CommandID: commandID, Park: &core.IdleParkTerms{MinIdleMs: uint64(minIdle.Milliseconds())},
	}, scan, nil)
}

// requestReservation is requestPark for any reservation nobody asked for, and
// for a worker whose harness preparation is preparation.
func requestReservation(t *testing.T, relay *RelayCell, request core.RelayRequestReserveIdle, scan func(*WorkObserver) core.Observed[core.ProcessFacts], preparation core.HarnessPreparation) (*uint64, string) {
	t.Helper()
	observer := workFactsTestObserver("park", 4_000_000)
	envelope := relayRequest(request.CommandID, request)
	response := decidePark(context.Background(), relay, envelope, *parkRequestOf(envelope.Request), preparation, &observer, nil, scan)
	// A park says why it was refused. A replacement nobody asked for is also
	// refused without a reason, by the relay's own verdict that the session is
	// not idle.
	if reservation, ok := rtOkPayload(t, response).(core.RelayResponsePayloadIdleReservation); ok &&
		request.Park == nil && reservation.Ordinal == nil && reservation.Refused == nil {
		return nil, "the relay found the session not idle"
	}
	return parkAnswer(t, relay, request.CommandID, response)
}

// parkReservations are the reservations nobody asked for whose grant waits for
// the look at the worker's processes. The second is the one of an automatic
// worker upgrade and of a sub-agent's park.
var parkReservations = []struct {
	name    string
	request func(commandID string) core.RelayRequestReserveIdle
}{
	{"an idle park", func(commandID string) core.RelayRequestReserveIdle {
		return core.RelayRequestReserveIdle{CommandID: commandID, Park: &core.IdleParkTerms{}}
	}},
	{"a replacement nobody asked for", func(commandID string) core.RelayRequestReserveIdle {
		return core.RelayRequestReserveIdle{CommandID: commandID, Unrequested: true}
	}},
}

// reserveIdleAsDispatched answers an idle reservation as a connection does: one
// nobody asked for goes through decidePark, with no process to find, and the
// rest to the relay itself.
func reserveIdleAsDispatched(cell *RelayCell, commandID string, unrequested bool) core.RelayResponseEnvelope {
	envelope := relayRequest(commandID, core.RelayRequestReserveIdle{CommandID: commandID, Unrequested: unrequested})
	if park := parkRequestOf(envelope.Request); park != nil {
		observer := workFactsTestObserver("park", 4_000_000)
		return decidePark(context.Background(), cell, envelope, *park, nil, &observer, nil, parkNoProcesses)
	}
	return RelayWriteValue(cell, func(owner *DurableRelay) core.RelayResponseEnvelope { return owner.Handle(envelope) })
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
		return owner.snapshot.CheckpointHeldOrPending()
	})
}

// "Unknown" is not "none": a process table that cannot be read refuses.
func TestAParkIsRefusedWhenTheProcessTableCannotBeRead(t *testing.T) {
	for _, kind := range parkReservations {
		t.Run(kind.name, func(t *testing.T) {
			relay := NewRelayCell(readySuspendRelay(t, t.TempDir()))
			defer relay.Close()
			ordinal, refused := requestReservation(t, relay, kind.request("unreadable"), func(observer *WorkObserver) core.Observed[core.ProcessFacts] {
				return scanProcessesFrom(observer, func(string) (ProcessTable, error) {
					return ProcessTable{}, errors.New("no process table")
				})
			}, nil)
			if ordinal != nil || !strings.Contains(refused, "no process table") || parkHasBarrier(relay) {
				t.Fatalf("ordinal %v, refused %q", ordinal, refused)
			}
		})
	}
}

// A reservation that nobody receives would hold its barrier for good.
func TestAParkLeavesNoBarrierWhenItsConnectionEndsDuringTheScan(t *testing.T) {
	for _, kind := range parkReservations {
		t.Run(kind.name, func(t *testing.T) {
			relay := NewRelayCell(readySuspendRelay(t, t.TempDir()))
			defer relay.Close()
			connection, end := context.WithCancel(context.Background())
			defer end()
			observer := workFactsTestObserver("park", 4_000_000)
			envelope := relayRequest("abandoned", kind.request("abandoned-command"))
			response := decidePark(connection, relay, envelope, *parkRequestOf(envelope.Request), nil, &observer, nil, func(*WorkObserver) core.Observed[core.ProcessFacts] {
				end()
				return parkNoProcesses(nil)
			})
			if ordinal, refused := parkAnswer(t, relay, "abandoned-command", response); ordinal != nil || parkHasBarrier(relay) {
				t.Fatalf("an abandoned park took the reservation: ordinal %v, refused %q", ordinal, refused)
			}
		})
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
		{"an AIR background task that has ended", func(t *testing.T, relay *RelayCell) {
			relay.Write(func(owner *DurableRelay) {
				owner.SetBackgroundWorkPolicy(BackgroundWorkPolicyAirTasks)
				rtNoErr(owner.AirTaskChanged("root", core.AirTaskUpdateSpawned{TaskID: "build", Description: "make", CanStop: true}))
				rtNoErr(owner.AirTaskChanged("root", core.AirTaskUpdateFinished{TaskID: "build", Settled: true}))
			})
		}},
		{"a restart of the agent", func(t *testing.T, relay *RelayCell) {
			relay.Write(func(owner *DurableRelay) {
				owner.ClearAcpReadiness()
				owner.setAcpReady(true)
			})
		}},
	} {
		for _, kind := range parkReservations {
			t.Run(kind.name+": "+row.name, func(t *testing.T) {
				relay := NewRelayCell(readySuspendRelay(t, t.TempDir()))
				defer relay.Close()
				ordinal, refused := requestReservation(t, relay, kind.request("raced-command"), func(*WorkObserver) core.Observed[core.ProcessFacts] {
					listed := parkNoProcesses(nil)
					done := make(chan struct{})
					go func() {
						defer close(done)
						row.work(t, relay)
					}()
					<-done
					return listed
				}, nil)
				if ordinal != nil || parkHasBarrier(relay) {
					t.Fatalf("parked over it: ordinal %v, refused %q", ordinal, refused)
				}
			})
		}
	}
	// The same steps with nothing in between are granted, so the rows above
	// were refused for the work.
	for _, kind := range parkReservations {
		relay := NewRelayCell(readySuspendRelay(t, t.TempDir()))
		defer relay.Close()
		if ordinal, refused := requestReservation(t, relay, kind.request("quiet-command"), parkNoProcesses, nil); ordinal == nil {
			t.Fatalf("%s: an idle session was refused: %s", kind.name, refused)
		}
	}
}

// What the decision knew of the session is read in the step that found it
// idle. A terminal admitted after that step, while the Antigravity task
// inventory is refreshed, and closed again during the scan has started and
// ended a process the list may not show.
func TestAParkIsRefusedWhenAWorkIsAdmittedBetweenTheDecisionAndTheScan(t *testing.T) {
	for _, kind := range parkReservations {
		t.Run(kind.name, func(t *testing.T) {
			durable := readySuspendRelay(t, t.TempDir())
			durable.SetBackgroundWorkPolicy(BackgroundWorkPolicyAntigravityTasks)
			inventoryKnown := true
			durable.backgroundWorkKnown = &inventoryKnown
			relay := NewRelayCell(durable)
			defer relay.Close()
			var release func()
			refresh := newAntigravityRefreshChannel()
			go func() {
				for reply := range refresh.requests {
					var err error
					release, err = sessionTerminalAdmission(relay)(core.RelaySessionTerminalEnsure)
					if err != nil {
						t.Error(err)
					}
					epoch := RelayReadValue(relay, func(owner *DurableRelay) uint64 { return owner.AntigravityHookEpoch() })
					reply <- &epoch
				}
			}()
			defer close(refresh.requests)
			observer := workFactsTestObserver("park", 4_000_000)
			envelope := relayRequest("between-command", kind.request("between-command"))
			response := decidePark(context.Background(), relay, envelope, *parkRequestOf(envelope.Request), nil, &observer, refresh, func(*WorkObserver) core.Observed[core.ProcessFacts] {
				release()
				return parkNoProcesses(nil)
			})
			if release == nil {
				t.Fatal("the decision was refused before the scan")
			}
			if ordinal, _ := parkAnswer(t, relay, "between-command", response); ordinal != nil || parkHasBarrier(relay) {
				t.Fatalf("parked over work admitted before the scan: ordinal %v", ordinal)
			}
		})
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
	return rtMust(subagentsOpenEndpoint(root, relay, nil, nil, false, nil))
}

// parkTestRequest has queue accept a tool request of the session's agent.
func parkTestRequest(t *testing.T, queue *SubagentEndpoint, id string, action core.SubagentToolAction) {
	t.Helper()
	request := core.SubagentToolRequest{RequestID: id, CreatedAtMs: core.EpochMillis(), Action: action}
	if accepted, _, _, _, err := queue.enqueueMarkedAtOriginWith(t.Context(), nil, request, nil, nil); err != nil || !accepted {
		t.Fatalf("request %s: accepted %v, error %v", id, accepted, err)
	}
}

// A turn can be interrupted after its agent called park and then a tool whose
// request the daemon has not finished, such as a decision it has not stored.
// A Suspend waits for it as a park does: a Suspend retires the worker root
// that holds it, which would lose the queued request (#2711). A replacement
// goes on with the queue on the same root, so it does not wait.
func TestAParkWaitsForAToolRequestWithAnEffect(t *testing.T) {
	root := t.TempDir()
	relay := parkTestRelay(t, root)
	defer relay.Close()
	queue := parkTestQueue(relay, root)
	parkTestRequest(t, queue, "decision", core.SubagentToolActionProposeDecision{})
	// granted has a reservation answered with an ordinal, and lets its barrier go.
	granted := func(step string, request core.RelayRequest) {
		t.Helper()
		RelayWriteValue(relay, func(owner *DurableRelay) struct{} {
			var ordinal *uint64
			switch answer := rtOkPayload(t, owner.Handle(relayRequest(step, request))).(type) {
			case core.RelayResponsePayloadIdleReservation:
				ordinal = answer.Ordinal
			case core.RelayResponsePayloadSuspendReservation:
				ordinal = answer.Ordinal
			default:
			}
			if ordinal == nil {
				t.Fatalf("%s: not granted", step)
			}
			rtMust(owner.ClaimPendingCommands(true))
			rtMust(owner.RecordCheckpointReady(step))
			_, _, err := owner.CancelCheckpointBarrierOnDisconnect(step)
			rtNoErr(err)
			return struct{}{}
		})
		if parkHasBarrier(relay) {
			t.Fatalf("%s: the barrier stays", step)
		}
	}
	refuses := func(step string) {
		t.Helper()
		if id, refused := parkAsk(t, relay, parkNoProcesses); id != "" || !strings.Contains(refused, "tool request") {
			t.Fatalf("%s: asked %q, refused %q", step, id, refused)
		}
		if ordinal, refused := requestPark(t, relay, step+"-command", 0, parkNoProcesses); ordinal != nil || !strings.Contains(refused, "tool request") || parkHasBarrier(relay) {
			t.Fatalf("%s: ordinal %v, refused %q", step, ordinal, refused)
		}
		suspend := RelayWriteValue(relay, func(owner *DurableRelay) core.RelayResponseEnvelope {
			return owner.Handle(relayRequest(step+"-suspend", core.RelayRequestReserveSuspendIdle{CommandID: step + "-suspend"}))
		})
		if reservation := rtOkPayload(t, suspend).(core.RelayResponsePayloadSuspendReservation); reservation.Refused == nil ||
			!strings.Contains(reservation.Refused.String(), "tool request") || parkHasBarrier(relay) {
			t.Fatalf("%s: suspend %#v", step, reservation)
		}
	}
	refuses("queued")
	granted("replacement", core.RelayRequestReserveIdle{CommandID: "replacement"})
	rtMust(queue.claimRequests([]string{"decision"}))
	refuses("claimed")

	// A request that changes nothing can be repeated, so it refuses nothing.
	parkTestRequest(t, queue, "listing", core.SubagentToolActionListAgents{})
	rtMust(queue.Complete(core.SubagentToolResult{RequestID: "decision"}))
	granted("finished-suspend", core.RelayRequestReserveSuspendIdle{CommandID: "finished-suspend"})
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

// What no list of processes could change is answered without one: a barrier
// already accepted is confirmed, a worker whose agent never ran has no process
// to find, and a session that is not idle is refused. Whatever else the relay
// is asked for a replacement nobody asked for is refused unless the decision
// above granted it.
func TestAReplacementNobodyAskedForNeedsNoListWhenNoListCouldChangeTheAnswer(t *testing.T) {
	noList := func(*WorkObserver) core.Observed[core.ProcessFacts] {
		t.Error("the processes were listed")
		return parkNoProcesses(nil)
	}
	replacement := func(commandID string) core.RelayRequestReserveIdle {
		return core.RelayRequestReserveIdle{CommandID: commandID, Unrequested: true}
	}
	t.Run("the confirmation of an accepted barrier", func(t *testing.T) {
		relay := NewRelayCell(readySuspendRelay(t, t.TempDir()))
		defer relay.Close()
		granted, refused := requestReservation(t, relay, replacement("accepted"), parkNoProcesses, nil)
		if granted == nil {
			t.Fatal(refused)
		}
		// The processes are not asked again, and may have started since.
		confirmed, refused := requestReservation(t, relay, replacement("accepted"), noList, nil)
		if confirmed == nil || *confirmed != *granted {
			t.Fatalf("ordinal %v, refused %q, after %d", confirmed, refused, *granted)
		}
	})
	t.Run("a worker whose agent never ran", func(t *testing.T) {
		for _, name := range []string{"failed preparation", "checkpoint only"} {
			relay := readySuspendRelay(t, t.TempDir())
			var preparation core.HarnessPreparation
			if name == "failed preparation" {
				preparation = core.HarnessPreparationFailed{Step: "start-bridge", Error: "bridge failed to open", AtMs: 1}
			} else {
				relay.checkpointOnly = true
			}
			cell := NewRelayCell(relay)
			if ordinal, refused := requestReservation(t, cell, replacement("no-agent"), noList, preparation); ordinal == nil {
				t.Errorf("%s: refused: %s", name, refused)
			}
			cell.Close()
		}
	})
	t.Run("a session that is not idle", func(t *testing.T) {
		relay := NewRelayCell(readySuspendRelay(t, t.TempDir()))
		defer relay.Close()
		relay.Write(func(owner *DurableRelay) {
			submitRelay(owner, "turn-command", prompt("work"))
			rtMust(owner.ClaimPendingCommands(true))
		})
		if ordinal, _ := requestReservation(t, relay, replacement("busy"), noList, nil); ordinal != nil || parkHasBarrier(relay) {
			t.Fatalf("a busy session was reserved: ordinal %v", ordinal)
		}
	})
	t.Run("a request that did not go through the decision", func(t *testing.T) {
		relay := NewRelayCell(readySuspendRelay(t, t.TempDir()))
		defer relay.Close()
		response := reserveDirectly(relay, replacement("unlooked"))
		if ordinal, refused := parkAnswer(t, relay, "unlooked", response); ordinal != nil || !strings.Contains(refused, "did not look at its processes") || parkHasBarrier(relay) {
			t.Fatalf("ordinal %v, refused %q", ordinal, refused)
		}
		// One somebody asked for ends the processes by design.
		asked := reserveDirectly(relay, core.RelayRequestReserveIdle{CommandID: "asked-replacement"})
		if ordinal, refused := parkAnswer(t, relay, "asked-replacement", asked); ordinal == nil {
			t.Fatalf("refused: %s", refused)
		}
	})
}

func reserveDirectly(relay *RelayCell, request core.RelayRequestReserveIdle) core.RelayResponseEnvelope {
	return RelayWriteValue(relay, func(owner *DurableRelay) core.RelayResponseEnvelope {
		return owner.Handle(relayRequest(request.CommandID, request))
	})
}
