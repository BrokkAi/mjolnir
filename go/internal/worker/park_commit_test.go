//go:build unix || windows

package worker

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// parkCommitFixture is an idle session's worker with its tool request queue
// and the connection of a daemon that has reserved it.
type parkCommitFixture struct {
	relay      *RelayCell
	queue      *SubagentEndpoint
	connection *quiesceConnection
}

func newParkCommitFixture(t *testing.T) *parkCommitFixture {
	t.Helper()
	root := t.TempDir()
	relay := NewRelayCell(readySuspendRelay(t, root))
	t.Cleanup(relay.Close)
	return &parkCommitFixture{relay: relay, queue: parkTestQueue(relay, root), connection: quiesceServe(t, relay, defaultConnectionRuntime())}
}

// reserve takes the plain reservation, which upgrades, sub-agent parks and
// parks instead of an upgrade share.
func (f *parkCommitFixture) reserve(t *testing.T) {
	t.Helper()
	response, err := f.connection.exchange("reserve", core.RelayRequestReserveIdle{CommandID: "park-command"})
	rtNoErr(err)
	if ordinal, refused := parkAnswer(t, f.relay, "park-command", response); ordinal == nil {
		t.Fatalf("not reserved: %s", refused)
	}
}

// ready has the worker stop at the reservation, and returns its cut.
func (f *parkCommitFixture) ready() core.RelayCursor {
	return RelayWriteValue(f.relay, func(owner *DurableRelay) core.RelayCursor {
		rtMust(owner.ClaimPendingCommands(true))
		rtMust(owner.RecordCheckpointReady("park-command"))
		return *owner.OperationalState().CheckpointReady
	})
}

func parkCommitRequest(cut core.RelayCursor) core.RelayRequestRequestQuiesce {
	return core.RelayRequestRequestQuiesce{Park: true, Operation: "park-command", BarrierCommandID: "park-command", Expected: cut}
}

// commit asks the worker to agree, and returns its refusal.
func (f *parkCommitFixture) commit(t *testing.T, cut core.RelayCursor) string {
	t.Helper()
	response, err := f.connection.exchange("commit", parkCommitRequest(cut))
	rtNoErr(err)
	switch answer := rtOkPayload(t, response).(type) {
	case core.RelayResponsePayloadQuiesceAccepted:
		return ""
	case core.RelayResponsePayloadIdleReservation:
		if answer.Refused != nil {
			return *answer.Refused
		}
	default:
	}
	t.Fatalf("commit answered %#v", response.Body)
	return ""
}

// A reservation can be minutes old when the daemon wants to stop the worker.
// The journal shows no tool request, so the daemon cannot see one that came
// since. An upgrade takes the same reservation beside such a request, because
// its replacement goes on with the queue; only the park is refused.
func TestAParkIsNotAgreedAfterTheSessionDidSomething(t *testing.T) {
	decision := core.SubagentToolActionProposeDecision{}
	for _, row := range []struct {
		name                   string
		before, waiting, at    func(t *testing.T, f *parkCommitFixture)
		refused                string
		promptGoesOnAfterwards bool
	}{
		{name: "a tool request before the reservation", refused: "1 tool request(s)",
			before: func(t *testing.T, f *parkCommitFixture) { parkTestRequest(t, f.queue, "decision", decision) }},
		{name: "a tool request before the worker stopped at the reservation", refused: "1 tool request(s)",
			waiting: func(t *testing.T, f *parkCommitFixture) { parkTestRequest(t, f.queue, "decision", decision) }},
		{name: "a tool request at the reservation", refused: "after it was reserved",
			at: func(t *testing.T, f *parkCommitFixture) { parkTestRequest(t, f.queue, "decision", decision) }},
		{name: "a tool request that is finished again", refused: "after it was reserved",
			at: func(t *testing.T, f *parkCommitFixture) {
				parkTestRequest(t, f.queue, "decision", decision)
				rtMust(f.queue.Complete(core.SubagentToolResult{RequestID: "decision"}))
			}},
		{name: "a prompt", refused: "after it was reserved", promptGoesOnAfterwards: true,
			at: func(_ *testing.T, f *parkCommitFixture) {
				f.relay.Write(func(owner *DurableRelay) { submitRelay(owner, "prompt-command", prompt("one more thing")) })
			}},
	} {
		t.Run(row.name, func(t *testing.T) {
			f := newParkCommitFixture(t)
			step := func(act func(*testing.T, *parkCommitFixture)) {
				if act != nil {
					act(t, f)
				}
			}
			step(row.before)
			f.reserve(t)
			step(row.waiting)
			cut := f.ready()
			step(row.at)
			if refused := f.commit(t, cut); !strings.Contains(refused, row.refused) {
				t.Fatalf("refused %q, want %q", refused, row.refused)
			}
			// A refusal leaves nothing behind once the daemon lets go.
			rtNoErr(f.connection.client.Close())
			if err := quiesceJoined(t, 10*time.Second, f.connection.task, "the connection"); err != nil {
				t.Fatal(err)
			}
			if f.relay.parkAbandoned.isCancelled() || parkHasBarrier(f.relay) {
				t.Fatal("a refused park still ends the worker or holds its barrier")
			}
			parkTestRequest(t, f.queue, "next", core.SubagentToolActionProposeDecision{})
			if row.promptGoesOnAfterwards {
				claimed := RelayWriteValue(f.relay, func(owner *DurableRelay) []core.ClaimedRelayCommand { return rtMust(owner.ClaimPendingCommands(true)) })
				if len(claimed) != 1 || claimed[0].CommandID != "prompt-command" {
					t.Fatalf("claimed %#v", claimed)
				}
			}
		})
	}
}

// A worker that agreed to a park takes no more work, so it must also end when
// the stop it runs on itself does not end it. That stop is this test program
// here, which refuses to be a worker.
func TestAnAbandonedParkEndsTheWorkerWhenItsStopFails(t *testing.T) {
	for _, row := range []struct {
		name string
		root string
	}{
		{name: "the stop ends and leaves the worker running", root: t.TempDir()},
		{name: "the stop cannot start", root: filepath.Join(t.TempDir(), "gone")},
	} {
		t.Run(row.name, func(t *testing.T) {
			park := parkAbandonment{cancellationToken: newCancellationToken()}
			park.abandon(row.root)
			select {
			case <-park.cancelled():
			case <-time.After(20 * time.Second):
				t.Fatal("the worker stays")
			}
		})
	}
}

// A tool request and the park race for the session: exactly one of them gets
// it, so a request that was accepted is never left with a stopped worker.
func TestAToolRequestAndAParkNeverBothSucceed(t *testing.T) {
	requests, parks := 0, 0
	for round := range 60 {
		root := t.TempDir()
		relay := NewRelayCell(readySuspendRelay(t, root))
		queue := parkTestQueue(relay, root)
		cut := RelayWriteValue(relay, func(owner *DurableRelay) core.RelayCursor { return readyCheckpoint(owner, "park-command") })
		start, accepted := make(chan struct{}), make(chan bool, 1)
		go func() {
			<-start
			request := core.SubagentToolRequest{RequestID: "decision", CreatedAtMs: core.EpochMillis(), Action: core.SubagentToolActionProposeDecision{}}
			took, _, _, _, err := queue.enqueueMarkedAtOriginWith(t.Context(), nil, request, nil, nil)
			accepted <- took && err == nil
		}()
		close(start)
		// Vary who comes first.
		time.Sleep(time.Duration(round) * 5 * time.Microsecond)
		// A request that is being saved is waited for, as a connection does.
		attempt := quiesceAttempt{drainMore: true}
		for attempt.drainMore {
			attempt = RelayWriteValue(relay, func(owner *DurableRelay) quiesceAttempt {
				return tryAcceptQuiesce(owner, &runtimeEventGate{}, relay.mutationGate, parkCommitRequest(cut))
			})
		}
		_, parked := attempt.answer.(core.RelayResponseBodyOk).Payload.(core.RelayResponsePayloadQuiesceAccepted)
		requested := <-accepted
		if parked == requested {
			t.Fatalf("parked %v, request accepted %v", parked, requested)
		}
		if parked {
			parks++
		} else {
			requests++
		}
		relay.Close()
	}
	t.Logf("the request won %d times, the park %d times", requests, parks)
}

func TestScheduledWakeBlocksOnlyParking(t *testing.T) {
	const want = "1 wakeup(s) or cron job(s) are scheduled"
	for _, job := range []core.ScheduledWake{
		{ID: "wakeup-test", Reason: "timer", Prompt: "report"},
		{ID: "cron", Cron: "* * * * *", Prompt: "report"},
	} {
		job.NextFireAtMs = time.Now().Add(time.Hour).UnixMilli()
		id := job.ID
		if job.Cron == "" {
			id = ""
		}
		t.Run(job.ID+"/reserve", func(t *testing.T) {
			f := newParkCommitFixture(t)
			service := utilMCPService{ctx: t.Context(), relay: f.relay}
			rtMust(service.changeSchedule(id, &job))
			if ordinal, reason := requestPark(t, f.relay, "park-command", 0, parkNoProcesses); ordinal != nil || reason != want {
				t.Fatalf("park with pending wake: ordinal=%v reason=%q", ordinal, reason)
			}
			rtMust(service.changeSchedule(id, nil))
			if ordinal, reason := requestPark(t, f.relay, "after-delete", 0, parkNoProcesses); ordinal == nil {
				t.Fatalf("park after deletion refused: %s", reason)
			}
		})
		t.Run(job.ID+"/commit", func(t *testing.T) {
			f := newParkCommitFixture(t)
			service := utilMCPService{ctx: t.Context(), relay: f.relay}
			rtMust(service.changeSchedule(id, &job))
			f.reserve(t)
			if reason := f.commit(t, f.ready()); reason != want {
				t.Fatalf("park after replacement reservation refused with %q, want %q", reason, want)
			}
		})
	}
}
