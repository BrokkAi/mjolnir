// The decision whether a session's worker may be parked: stopped while the
// session is idle, although nobody asked for it.
//
// Parking must never end work. What the relay knows is decided on its writer,
// as every reservation is. What it does not know is which processes the agent
// left behind, such as a server started with nohup. Listing them takes too
// long for the writer, so the list is read first, and the decision then
// refuses when anything that could have started a process has happened since.

package worker

import (
	"context"
	"fmt"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// parkScan is what was learned off the relay writer for one park decision,
// with the marks that show whether it still holds.
type parkScan struct {
	// launch, ordinal and admissions are read on the relay writer before the
	// processes are.
	launch     *harnessLaunchRecord
	ordinal    uint64
	admissions uint64
	processes  core.Observed[core.ProcessFacts]
	// hookEpoch is what the Antigravity task inventory was synchronized to;
	// nil when it was not refreshed.
	hookEpoch *uint64
}

// reserveIdleForPark answers a ReserveIdle that carries park terms. scan is
// scanProcesses outside tests. The caller checks ctx: an answer given after it
// ended is worth nothing.
func reserveIdleForPark(ctx context.Context, relay *RelayCell, envelope core.RelayRequestEnvelope, preparation core.HarnessPreparation, observer *WorkObserver, refresh *antigravityRefreshChannel, scan func(*WorkObserver) core.Observed[core.ProcessFacts]) core.RelayResponseEnvelope {
	request := envelope.Request.(core.RelayRequestReserveIdle)
	answer := func(body core.RelayResponseBody) *core.RelayResponseEnvelope {
		return &core.RelayResponseEnvelope{RequestID: envelope.RequestID, ProtocolVersion: envelope.ProtocolVersion, Body: body}
	}
	refuse := func(reason string) *core.RelayResponseEnvelope {
		return answer(core.RelayResponseBodyOk{Payload: core.RelayResponsePayloadIdleReservation{Refused: &reason}})
	}
	// blocked is the answer when no list of processes could change it.
	blocked := func(guard *DurableRelay, inventoryPending bool) *core.RelayResponseEnvelope {
		if rejection := guard.envelopeRejection(&envelope); rejection != nil {
			return answer(rejection)
		}
		if guard.isQuiesced() {
			handled := guard.Handle(envelope)
			return &handled
		}
		if reason := guard.parkBlocker(&request, preparation, inventoryPending); reason != "" {
			return refuse(reason)
		}
		return nil
	}

	// A busy session is refused without the cost of the scans.
	antigravity := false
	early := RelayWriteValue(relay, func(guard *DurableRelay) *core.RelayResponseEnvelope {
		antigravity = guard.backgroundWork == BackgroundWorkPolicyAntigravityTasks
		return blocked(guard, antigravity)
	})
	if early != nil {
		return *early
	}
	if observer == nil {
		return *refuse("this worker cannot look at its processes")
	}

	var learned parkScan
	if antigravity && refresh != nil {
		learned.hookEpoch = refresh.request(ctx)
	}
	relay.Write(func(guard *DurableRelay) {
		learned.launch = guard.harnessLaunchRecord()
		learned.ordinal = guard.LatestOrdinal()
		learned.admissions = guard.unjournaledAdmissions
	})
	processes, err := workFactsBlocking(func() core.Observed[core.ProcessFacts] { return scan(observer) })
	if err != nil {
		processes = core.ObservedUnavailable[core.ProcessFacts](err.Error())
	}
	learned.processes = processes

	return RelayWriteValue(relay, func(guard *DurableRelay) core.RelayResponseEnvelope {
		// The list takes long enough for the caller's connection to end
		// meanwhile. Nobody would then release a barrier taken here.
		if ctx.Err() != nil {
			return *refuse("the connection that asked has ended")
		}
		if refused := blocked(guard, false); refused != nil {
			return *refused
		}
		if reason := guard.parkScanBlocker(&learned); reason != "" {
			return *refuse(reason)
		}
		// The terms are met; what is left is the reservation every
		// replacement nobody asked for takes.
		granted := envelope
		granted.Request = core.RelayRequestReserveIdle{CommandID: request.CommandID, Unrequested: true}
		response := guard.handleWithPreparation(granted, nil, preparation)
		if ok, isOk := response.Body.(core.RelayResponseBodyOk); isOk {
			if reservation, isReservation := ok.Payload.(core.RelayResponsePayloadIdleReservation); isReservation && reservation.Ordinal == nil {
				return *refuse("the session is not idle")
			}
		}
		return response
	})
}

// parkBlocker is why the relay's own state forbids parking now, or "". The
// verdict is the one for Suspend, not for a replacement: a replaced worker
// takes up an armed retry or an open review at once, a parked one does not.
// With inventoryPending, a task inventory that is only unknown does not count,
// because the caller is about to refresh it.
func (r *DurableRelay) parkBlocker(request *core.RelayRequestReserveIdle, preparation core.HarnessPreparation, inventoryPending bool) string {
	if r.verdictHarness == nil {
		return "the session has no agent"
	}
	// A repeated command ID asks whether the reservation still holds. Its own
	// barrier is the one thing that does not count against it.
	var ownBarrier *string
	if r.hasHandledCommand(request.CommandID) {
		if !r.reservationBarrierLive(request.CommandID) {
			return "this reservation was already cancelled or released"
		}
		ownBarrier = &request.CommandID
	}
	if busy := r.suspendBusyReasonIgnoringBarrier(preparation, ownBarrier); busy != nil {
		if _, unknown := busy.(core.SuspendBusyReasonUnknownBackgroundWork); !unknown || !inventoryPending {
			return busy.String()
		}
	}
	if r.sessionTerminals > 0 {
		return fmt.Sprintf("%d session terminal(s) are open", r.sessionTerminals)
	}
	if r.scheduledWakes > 0 {
		return fmt.Sprintf("%d wakeup(s) or cron job(s) are scheduled", r.scheduledWakes)
	}
	return r.parkIdleTimeBlocker(request.Park.MinIdleMs)
}

// parkIdleTimeBlocker is why the session has not been idle for minIdleMs, or
// "".
func (r *DurableRelay) parkIdleTimeBlocker(minIdleMs uint64) string {
	if r.snapshot.ActivityWasIdle == nil || !*r.snapshot.ActivityWasIdle {
		// The idle clock follows changes of activity and has not seen this
		// one. Start it, so that a later request can succeed.
		if err := r.persistActivityTransition(); err != nil {
			return fmt.Sprintf("the idle clock could not be saved: %s", err)
		}
		if r.snapshot.ActivityWasIdle == nil || !*r.snapshot.ActivityWasIdle {
			return "the session is not idle"
		}
	}
	// A nil IdleSinceMs beside an idle clock means the session was already
	// idle when this worker opened.
	since := r.idleFloorMs
	if idle := r.snapshot.IdleSinceMs; idle != nil {
		since = max(since, *idle)
	}
	// A wall clock that was set back makes the time negative: not known to be
	// long enough.
	if idleMs := core.SaturatingSubInt64(core.EpochMillis(), since); idleMs < 0 || uint64(idleMs) < minIdleMs {
		return fmt.Sprintf("the session has been idle for %d ms of the required %d ms", idleMs, minIdleMs)
	}
	return ""
}

// parkScanBlocker is why learned forbids parking now, or "": a process was
// found, the processes are not known, or learned may no longer be true.
func (r *DurableRelay) parkScanBlocker(learned *parkScan) string {
	if r.backgroundWork == BackgroundWorkPolicyAntigravityTasks &&
		(learned.hookEpoch == nil || *learned.hookEpoch != r.AntigravityHookEpoch()) {
		return "the Antigravity task inventory is not synchronized"
	}
	// Without a configured harness every process counts as the harness's, so
	// a scan that found none proves nothing.
	if learned.launch == nil {
		return "the agent is not ready, so its processes cannot be told from its work"
	}
	facts := learned.processes.Value
	switch {
	case facts == nil:
		return "the worker's processes are unknown: " + learned.processes.Reason
	case facts.Running > 0:
		// Processes counted in Unattributed do not refuse. They are neither
		// under the worker nor readable, so stopping the worker does not end
		// them.
		reason := fmt.Sprintf("%d process(es) are still running", facts.Running)
		if len(facts.Shown) > 0 {
			reason += fmt.Sprintf(", such as %d (%s)", facts.Shown[0].Pid, facts.Shown[0].Command)
		}
		return reason
	case r.harnessLaunchRecord() != learned.launch:
		return "the agent was restarted while its processes were listed"
	case r.LatestOrdinal() != learned.ordinal || r.unjournaledAdmissions != learned.admissions:
		return "the session did something while its processes were listed"
	}
	return ""
}
