// The decision whether a session's worker may be replaced or parked although
// nobody asked for it: an idle park, the park of a finished sub-agent, and an
// automatic upgrade. Each stops the worker, and stopping a worker ends the
// processes its agent detached from it.
//
// A reservation nobody asked for must never end work. What the relay knows is
// decided on its writer, as every reservation is. What it does not know is
// which processes the agent left behind, such as a server started with nohup.
// Listing them takes too long for the writer, so the list is read first, and
// the decision then refuses when anything that could have started a process
// has happened since.
//
// Nor does the worker know what the agent expects to happen without Mjolnir,
// such as a timer of its own. So an idle session's agent is asked first, and
// parked unless it names what it waits for (core.ParkInquiry). The question is
// asked only when nothing but its answer is missing, so it and the reservation
// are one decision.
//
// The idle time is a condition for asking, not for the parking that follows:
// the question's own turn restarts the idle clock. A session that never had a
// turn is not asked, so there the idle time is the condition for parking.
//
// An upgrade and a sub-agent's park have no terms and no question. Their
// only term is that no process was left behind.

package worker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// parkScan is what was learned off the relay writer for one park decision,
// with the marks that show whether it still holds.
type parkScan struct {
	// launch, ordinal and admissions are read on the relay writer, in the
	// step that finds the session idle, before the processes are.
	launch     *harnessLaunchRecord
	ordinal    uint64
	admissions uint64
	processes  core.Observed[core.ProcessFacts]
	// hookEpoch is what the Antigravity task inventory was synchronized to;
	// nil when it was not refreshed.
	hookEpoch *uint64
}

// parkKind is what a park request asks for.
type parkKind int

const (
	// parkKindTerms is the reservation of an idle park, which carries its
	// terms.
	parkKindTerms parkKind = iota
	// parkKindQuestion is the question to the agent that precedes it.
	parkKindQuestion
	// parkKindReplacement is a reservation nobody asked for, whose only term
	// is the process check: an automatic worker upgrade, and the park of a
	// finished sub-agent. The controller sends both as the same request
	// (core.WorkerReplacementAutomaticUpgrade, core.WorkerReplacementIdlePark).
	parkKindReplacement
)

// parkRequest is what one request asks of the park decision.
type parkRequest struct {
	commandID string
	minIdleMs uint64
	kind      parkKind
}

// parkRequestOf is the park request a relay request carries, or nil. A
// reservation somebody asked for, such as an explicit upgrade or restart, has
// none: it ends the processes by design.
func parkRequestOf(request core.RelayRequest) *parkRequest {
	switch request := request.(type) {
	case core.RelayRequestReserveIdle:
		if request.Park != nil {
			return &parkRequest{commandID: request.CommandID, minIdleMs: request.Park.MinIdleMs, kind: parkKindTerms}
		}
		if request.Unrequested {
			return &parkRequest{commandID: request.CommandID, kind: parkKindReplacement}
		}
	case core.RelayRequestSubmit:
		if question, ok := request.Command.(core.RelayCommandParkQuestion); ok {
			return &parkRequest{commandID: request.CommandID, minIdleMs: question.MinIdleMs, kind: parkKindQuestion}
		}
	default:
	}
	return nil
}

// decidePark answers a park request, the only way a reservation nobody asked
// for is granted. scan is scanProcesses outside tests. The caller checks ctx:
// an answer given after it ended is worth nothing.
func decidePark(ctx context.Context, relay *RelayCell, envelope core.RelayRequestEnvelope, request parkRequest, preparation core.HarnessPreparation, observer *WorkObserver, refresh *antigravityRefreshChannel, scan func(*WorkObserver) core.Observed[core.ProcessFacts]) core.RelayResponseEnvelope {
	answer := func(body core.RelayResponseBody) *core.RelayResponseEnvelope {
		return &core.RelayResponseEnvelope{RequestID: envelope.RequestID, ProtocolVersion: envelope.ProtocolVersion, Body: body}
	}
	refuse := func(reason string) *core.RelayResponseEnvelope {
		if request.kind == parkKindQuestion {
			return answer(core.RelayResponseBodyError{Error: *relayProtocolRefusal(core.RelayErrorCodeInvalidState, reason, false)})
		}
		return answer(core.RelayResponseBodyOk{Payload: core.RelayResponsePayloadIdleReservation{Refused: &reason}})
	}
	// blocked is the answer when no list of processes could change it.
	blocked := func(guard *DurableRelay, inventoryPending bool) *core.RelayResponseEnvelope {
		if rejection := guard.envelopeRejection(&envelope); rejection != nil {
			return answer(rejection)
		}
		// A question already accepted is answered like any repeated command.
		if guard.isQuiesced() || (request.kind == parkKindQuestion && guard.hasHandledCommand(request.commandID)) {
			handled := guard.Handle(envelope)
			return &handled
		}
		if request.kind == parkKindReplacement {
			// The relay answers what no list of processes could change: a
			// confirmation of a barrier already accepted, a worker whose
			// agent never ran, and a session that is not idle. Only a
			// grant needs the list.
			if guard.hasHandledCommand(request.commandID) || guard.hasNoLiveHarness(preparation) ||
				guard.reserveIdleRefused(request.commandID, true, preparation) {
				handled := guard.handleWithPreparation(envelope, nil, preparation)
				return &handled
			}
			return nil
		}
		if reason := guard.parkBlocker(&request, preparation, inventoryPending); reason != "" {
			return refuse(reason)
		}
		return nil
	}

	// A busy session is refused without the cost of the scans. The marks are
	// read in the same step as that decision: work admitted between the two
	// would be part of the baseline, and could start a process and end again
	// while the list is read, with nothing to show for it.
	var learned parkScan
	antigravity := false
	early := RelayWriteValue(relay, func(guard *DurableRelay) *core.RelayResponseEnvelope {
		antigravity = guard.backgroundWork == BackgroundWorkPolicyAntigravityTasks
		learned.launch = guard.harnessLaunchRecord()
		learned.ordinal = guard.LatestOrdinal()
		learned.admissions = guard.unjournaledAdmissions
		return blocked(guard, antigravity)
	})
	if early != nil {
		return *early
	}
	if observer == nil {
		return *refuse("this worker cannot look at its processes")
	}

	if antigravity && refresh != nil {
		learned.hookEpoch = refresh.request(ctx)
	}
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
		guard.parkGranted = request.commandID
		defer func() { guard.parkGranted = "" }()
		if request.kind != parkKindTerms {
			return guard.handleWithPreparation(envelope, nil, preparation)
		}
		next := relayStagedSnapshot(&guard.snapshot)
		next.ReserveParking()
		if err := guard.commitSnapshot(next); err != nil {
			return *refuse(fmt.Sprintf("the reservation could not be saved: %s", err))
		}
		// The terms are met; what is left is the reservation every
		// replacement nobody asked for takes.
		granted := envelope
		granted.Request = core.RelayRequestReserveIdle{CommandID: request.commandID, Unrequested: true}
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
func (r *DurableRelay) parkBlocker(request *parkRequest, preparation core.HarnessPreparation, inventoryPending bool) string {
	if r.verdictHarness == nil {
		return "the session has no agent"
	}
	// Submitting a command ID again answers with its first ordinal, which
	// would grant a barrier that may be long gone.
	if r.hasHandledCommand(request.commandID) {
		return "this reservation was already answered"
	}
	if busy := r.suspendBusyReason(preparation); busy != nil {
		if _, unknown := busy.(core.SuspendBusyReasonUnknownBackgroundWork); !unknown || !inventoryPending {
			return busy.String()
		}
	}
	if reason := r.localParkBlocker(); reason != "" {
		return reason
	}
	inquiry := r.snapshot.CurrentParkInquiry()
	if request.kind != parkKindQuestion && inquiry != nil {
		return inquiry.ParkBlocker()
	}
	if request.kind != parkKindQuestion {
		return r.parkIdleTimeBlocker(request.minIdleMs)
	}
	if reason := r.parkQuestionBlocker(request.commandID, inquiry); reason != "" {
		return reason
	}
	return r.parkIdleTimeBlocker(request.minIdleMs)
}

// localParkBlocker checks worker state at both park reservation and commit.
func (r *DurableRelay) localParkBlocker() string {
	if r.sessionTerminals > 0 {
		return fmt.Sprintf("%d session terminal(s) are open", r.sessionTerminals)
	}
	// Parking would stop the worker's timer until unrelated input resumes the session.
	if count := len(r.snapshot.ScheduledWakes); count > 0 {
		return fmt.Sprintf("%d wakeup(s) or cron job(s) are scheduled", count)
	}
	return ""
}

// parkCommitBlocker is why the worker does not agree to the park that holds
// the barrier of request, or "". It is asked in the step that closes the relay
// for new work, so whatever arrived since the reservation refuses the park, and
// whatever arrives later is refused itself.
//
// Every live park ends here, also one whose reservation could not ask about
// tool requests because a worker upgrade takes the same one. An upgrade does
// not ask: its replacement goes on with the queue.
func (r *DurableRelay) parkCommitBlocker(request *core.RelayRequestRequestQuiesce, preparation core.HarnessPreparation) string {
	// The cut moves with every journaled event, and is spoiled by background
	// work and by a tool request that came or ended since.
	if _, moved := r.closeCutRefusal(request.BarrierCommandID, &request.Expected); moved {
		return "the session did something after it was reserved for parking"
	}
	context := r.workerIdleContext(core.NewIdleContext(r.idleHarness(), core.WorkerReplacementIdlePark), nil).HoldingBarrier()
	state := r.OperationalState()
	state.HarnessPreparation = preparation
	if busy := state.IdleFor(&context).FirstBlocker(); busy != nil {
		return busy.String()
	}
	return r.localParkBlocker()
}

// parkQuestionBlocker is why the agent may not be asked what it waits for, or
// "". An agent that has no way to answer is not asked: its silence would say
// nothing.
func (r *DurableRelay) parkQuestionBlocker(commandID string, inquiry *core.ParkInquiry) string {
	if r.snapshot.ManagedSubagent {
		return "a sub-agent is parked by its hand-back, without a question"
	}
	if reason := inquiry.QuestionBlocker(); reason != "" {
		return reason
	}
	if commandID != core.ParkQuestionCommandID(inquiry.Since) {
		return "the session did something since the question was prepared"
	}
	if r.parkToolBlocker == nil {
		return "the agent is not connected"
	}
	if *r.parkToolBlocker != "" {
		return *r.parkToolBlocker
	}
	// In Plan, a tool call to answer the park question may need approval.
	key := r.verdictHarness.PlanSelectorKey()
	// The fold owns the mode; a legacy mode list it dropped is stale (#3196).
	if mode, ok := r.snapshot.ConfigInUse(key); ok && r.verdictHarness.IsPlanSelection(key, mode) {
		return "the agent is in plan mode, in which a person may have to approve its answer"
	}
	return ""
}

// recordParkAnswer records a call of the park tool: what the agent waits for, or
// "" when nothing is pending. Only a running turn can make the call: one that
// arrived later could speak for a turn the agent has not seen.
func (r *DurableRelay) recordParkAnswer(waitingFor string) error {
	if r.snapshot.ActivePrompt == nil && r.snapshot.HarnessTurn == nil && !r.snapshot.Goal.Running() {
		return errors.New("park can be called only while a turn is running")
	}
	next := relayStagedSnapshot(&r.snapshot)
	next.RecordParkAnswer(waitingFor)
	return r.commitSnapshot(next)
}

// logParkQuestionEnd reports how the question's turn ended. It is the only
// report of a failure: the turn was Mjolnir's, not the person's.
func (r *DurableRelay) logParkQuestionEnd(commandID, outcome string) {
	inquiry := core.ParkInquiry{}
	if current := r.snapshot.ParkInquiry; current != nil {
		inquiry = *current
	}
	slog.Info("park question ended", "command_id", commandID, "outcome", outcome,
		"may_park", inquiry.State == core.ParkStateDone, "waiting_for", inquiry.WaitingFor)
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

// parkAbandonment is the end of a worker that agreed to a park and has nobody
// left to stop it. It is cancelled when the worker must end by itself.
type parkAbandonment struct {
	*cancellationToken
	once sync.Once
}

// abandon has the worker stopped, as the daemon that parked it would have. A
// stop never answers the worker it ends, so whatever comes back leaves a worker
// that still runs and takes no work: it then ends by itself.
func (p *parkAbandonment) abandon(root string) {
	p.once.Do(func() {
		go func() {
			if err := stopThisWorker(root); err != nil {
				slog.Error("the stop of this parked worker failed; the worker ends by itself, and processes its session detached can stay", "error", err.Error())
			}
			p.cancel()
		}()
	})
}
