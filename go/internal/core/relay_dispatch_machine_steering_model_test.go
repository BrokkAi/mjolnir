// Port of mj-core/src/relay/dispatch_machine/steering_model.rs.
//
// Steering and retry interleavings for one active prompt and one queued
// prompt. The environment supplies an approved retry intent after the active
// outcome; production `step` owns steer validation, hold resolution and retry
// gating. It models a crash at any point, both durability outcomes and
// rollback of the steer's interruption write, and a Move hold while
// uncertain. Failed interruption writes occur after the active turn ends;
// steer admission and claim commits succeed. Recovery interrupts all
// in-flight commands and runs restart continuations to completion
// atomically. It does not compose these with R1's lost replies, Close, or
// continuation faults, which the R1 model checks separately. A combined model
// with multiple pending sends and outcomes (an active prompt and an in-flight
// steer) remains a follow-up.

package core

import (
	"slices"
	"testing"

	acpschema "github.com/BrokkAi/acp-go/schema"
)

type dsRetry uint8

const (
	dsRetryAuthentication dsRetry = iota
	dsRetryCapacity
)

func (r dsRetry) String() string {
	if r == dsRetryAuthentication {
		return "Authentication"
	}
	return "Capacity"
}

type dsRendered struct {
	ID     string                   `json:"id"`
	Blocks []acpschema.ContentBlock `json:"blocks"`
}

type dsState struct {
	snapshot                  RelaySnapshot
	retry                     dsRetry
	admitted                  bool
	steerClaimed              bool
	pendingWrite              *RelaySnapshot
	pendingEvent              *RelayEvent
	failureLeft               bool
	holdLeft                  bool
	failedWriteRecovered      bool
	failedWriteKind           string // "" is None
	uncertainRecovered        bool
	holdSeen                  bool
	holdClearedUncertain      bool
	retryCheckedAfterRecovery bool
	delivered                 *bool
	activeDone                bool
	retryTried                bool
	retryAfterResolution      bool
	blockedRetry              bool
	retryUnderHold            bool
	promptStartedUnderHold    bool
	promptDone                bool
	crashedPromoted           bool
	oldHarnessCompleted       bool
	resolved                  bool
	resent                    bool
	replyValid                bool
	crashLeft                 bool
	receipts                  []string
	rendered                  []dsRendered
}

func (s dsState) clone() dsState {
	c := s
	c.snapshot = s.snapshot.Clone()
	if s.pendingWrite != nil {
		write := s.pendingWrite.Clone()
		c.pendingWrite = &write
	}
	if s.pendingEvent != nil {
		event := *s.pendingEvent
		c.pendingEvent = &event
	}
	if s.delivered != nil {
		c.delivered = ptrTo(*s.delivered)
	}
	c.receipts = slices.Clone(s.receipts)
	c.rendered = slices.Clone(s.rendered)
	return c
}

func (s dsState) key(t testing.TB) string {
	var pendingWrite any
	if s.pendingWrite != nil {
		pendingWrite = dmImage(t, s.pendingWrite)
	}
	var pendingEvent any
	if s.pendingEvent != nil {
		pendingEvent = dmJSON(t, s.pendingEvent.Observation)
	}
	var failedWriteKind any
	if s.failedWriteKind != "" {
		failedWriteKind = s.failedWriteKind
	}
	return dmJSON(t, []any{
		dmImage(t, &s.snapshot),
		s.retry.String(),
		s.admitted,
		s.steerClaimed,
		pendingWrite,
		pendingEvent,
		s.failureLeft,
		s.holdLeft,
		s.failedWriteRecovered,
		failedWriteKind,
		s.uncertainRecovered,
		s.holdSeen,
		s.holdClearedUncertain,
		s.retryCheckedAfterRecovery,
		s.delivered,
		s.activeDone,
		s.retryTried,
		s.retryAfterResolution,
		s.blockedRetry,
		s.retryUnderHold,
		s.promptStartedUnderHold,
		s.promptDone,
		s.crashedPromoted,
		s.oldHarnessCompleted,
		s.resolved,
		s.resent,
		s.replyValid,
		s.crashLeft,
		s.receipts,
		s.rendered,
	})
}

type dsActionKind uint8

const (
	dsActionAdmitSteer dsActionKind = iota
	dsActionClaimSteer
	dsActionUnknown
	dsActionCommitSteer
	dsActionRolledBack
	dsActionUnknownWritten
	dsActionUnknownUnwritten
	dsActionFinishActive
	dsActionTryRetry
	dsActionResolve
	dsActionPromote
	dsActionFinishPrompt
	dsActionFinishContinuation
	dsActionResend
	dsActionCrash
	dsActionSetHold
	dsActionClearHold
)

// dsAction is Rust's Action; Delivered is Unknown(bool)'s field.
type dsAction struct {
	kind      dsActionKind
	delivered bool
}

// dsSteeringModel is Rust's SteeringModel: OldGate is Option<Retry>, nil for
// none.
type dsSteeringModel struct {
	t            *testing.T
	oldGate      *dsRetry
	nativeMutant bool
}

func dsSteer() RelayCommand {
	return RelayCommandSteer{ActivePromptID: "active", QueuedPromptID: "prompt"}
}

func dsMachine(snapshot *RelaySnapshot) DispatchMachine {
	return DispatchMachineBorrowed(snapshot)
}

// dsLast is Rust's `.pop()` on the effects of a step.
func dsLast(effects []DispatchEffect) DispatchEffect {
	if len(effects) == 0 {
		return nil
	}
	return effects[len(effects)-1]
}

func dsStep(snapshot *RelaySnapshot, event DispatchEvent) DispatchEffect {
	machine := dsMachine(snapshot)
	return dsLast(DispatchStep(&machine, event))
}

func dsSteeringHeld(snapshot *RelaySnapshot) bool {
	if snapshot.Steering == nil {
		return false
	}
	_, held := snapshot.Steering.UncertainHeldPrompt()
	return held
}

func dsMayPromote(snapshot *RelaySnapshot, commandID string) bool {
	held, ok := dsStep(snapshot, DispatchEventQueuedDispatchHold{}).(DispatchEffectQueuedDispatchHeld)
	if !ok || held.Held {
		return false
	}
	allowed, ok := dsStep(snapshot, DispatchEventSteeringQueueAllowed{CommandID: &commandID}).(DispatchEffectSteeringQueueAllowed)
	return ok && allowed.Allowed
}

func dsFacts(snapshot *RelaySnapshot) ActivityFacts {
	facts := DefaultActivityFacts()
	facts.Execution = snapshot.Execution
	if snapshot.ActivePrompt != nil {
		facts.PromptStartedAtMs = ptrTo(snapshot.ActivePrompt.StartedAtMs)
	}
	facts.QueuedCommands = SteeringOperationQueuedWorkCount(snapshot.Steering, QueuedRelayPromptIDs(snapshot.QueuedPrompts))
	facts.CapacityRetryArmed = snapshot.CapacityRetry != nil && !snapshot.CapacityRetry.Submitted
	return facts
}

func dsRetryAllowed(snapshot *RelaySnapshot, retry dsRetry, oldGate *dsRetry) bool {
	facts := dsFacts(snapshot)
	// The historical bug asks the same production step with the hold omitted
	// while retaining the old queued-work count computed from the held image.
	projected := snapshot.Clone()
	if oldGate != nil && *oldGate == retry {
		projected.Steering = nil
	}
	var kind RetryKind
	switch retry {
	case dsRetryAuthentication:
		kind = RetryKindAuthentication{PendingCheckpoint: false}
	case dsRetryCapacity:
		kind = RetryKindCapacity{PendingClose: false, DueDeadlineMs: 60_000}
	}
	allowed, ok := dsStep(&projected, DispatchEventRetryDue{Facts: facts, Kind: kind, NowMs: 60_000}).(DispatchEffectRetryAllowed)
	return ok && allowed.Allowed
}

func dsComplete(t *testing.T, snapshot *RelaySnapshot, id string) {
	t.Helper()
	outcome := RelayCommandOutcomePrompt{StopReason: "end_turn"}
	decision, ok := dsStep(snapshot, DispatchEventComplete{CommandID: id, Outcome: outcome}).(DispatchEffectOutcome)
	if !ok || decision.Err != nil {
		panic("completion decision")
	}
	dmApply(t, snapshot, decision.Observation)
}

func dsRecoverAll(t *testing.T, snapshot *RelaySnapshot) {
	t.Helper()
	_, effects := DispatchRecover(DispatchSnapshotOwned(snapshot.Clone()))
	list, ok := dsLast(effects).(DispatchEffectRecoveryCommands)
	if !ok {
		panic("recovery commands")
	}
	for _, id := range list.CommandIDs {
		m := dsMachine(snapshot)
		if recovery, ok := dsLast(DispatchStep(&m, DispatchEventRecoverCommand{CommandID: id})).(DispatchEffectRecoveryCommand); !ok || recovery.Command != RecoveryCommandOther {
			t.Fatalf("recovery of %s was %#v", id, recovery)
		}
		interrupted, ok := dsLast(DispatchStep(&m, DispatchEventInterrupt{CommandID: id, Reason: OutcomeReasonWorkerRestarted, Message: "worker restarted"})).(DispatchEffectInterrupted)
		if !ok || interrupted.Err != nil {
			panic("restart interruption")
		}
		record, ok := interrupted.Decision.(InterruptDecisionRecord)
		if !ok {
			panic("restart interruption")
		}
		event := RelayEvent{
			Format:       RelayEventFormatV2,
			Ordinal:      snapshot.LatestOrdinal + 1,
			Digest:       "digest",
			RecordedAtMs: 0,
			CommandID:    ptrTo(id),
			Observation:  record.Observation,
		}
		if _, ok := dsLast(DispatchStep(&m, DispatchEventPreparedInterrupt{Event: event})).(DispatchEffectPersistJournal); !ok {
			t.Fatal("the interruption was not persisted")
		}
		next := snapshot.Clone()
		dmApply(t, &next, event.Observation)
		committed := next.Clone()
		DispatchStep(&m, DispatchEventJournalCommitted{Durable: &committed})
		*snapshot = next
	}
}

func dsClaimAndReceive(t *testing.T, s *dsState, id string, nativeMutant bool) {
	t.Helper()
	command := s.snapshot.Dispatches[id].Command
	claim := ClaimedRelayCommand{
		CommandID:       id,
		AcceptedOrdinal: s.snapshot.HandledCommands[id].AcceptedOrdinal,
		Command:         command,
	}
	m := dsMachine(&s.snapshot)
	persist, ok := dsLast(DispatchStep(&m, DispatchEventClaimReady{Claims: []ClaimedRelayCommand{claim}})).(DispatchEffectPersist)
	if !ok {
		panic("prompt claim")
	}
	next := *persist.Snapshot
	if nativeMutant {
		next.NativeSessionUsed = false
		next.RecordNativeUse(NativeSessionUseUnused)
	}
	pending := m.DetachClaim()
	sent, ok := dsLast(DispatchStep(&pending, DispatchEventCommitted{Success: true})).(DispatchEffectSendToHarness)
	if !ok {
		panic("claim commit")
	}
	s.snapshot = next
	for _, claim := range sent.Claims {
		s.receipts = append(s.receipts, claim.CommandID)
		if id != "prompt" {
			blocks, _ := RelayCommandPromptBlocksForCommand(command, id)
			s.rendered = append(s.rendered, dsRendered{ID: id, Blocks: slices.Clone(blocks)})
		}
	}
}

func (m *dsSteeringModel) Key(s dsState) string { return s.key(m.t) }

func (m *dsSteeringModel) InitStates() []dsState {
	t := m.t
	var states []dsState
	for _, retry := range []dsRetry{dsRetryAuthentication, dsRetryCapacity} {
		snapshot := NewRelaySnapshot("steering-model")
		snapshot.NativeSessionID = ptrTo("native")
		snapshot.RecordNativeUse(NativeSessionUseUnused)
		dmAdd(&snapshot, "active", dmPrompt(), 1)
		dmAdd(&snapshot, "prompt", dmPrompt(), 2)
		snapshot.LatestOrdinal = 2
		dmApply(t, &snapshot, RelayObservationCommandStarted{CommandID: "active", StartedAtMs: 0})
		machine := dsMachine(&snapshot)
		claim := ClaimedRelayCommand{CommandID: "active", AcceptedOrdinal: 1, Command: dmPrompt()}
		persist, ok := dsLast(DispatchStep(&machine, DispatchEventClaimReady{Claims: []ClaimedRelayCommand{claim}})).(DispatchEffectPersist)
		if !ok {
			panic("active prompt claim")
		}
		pending := machine.DetachClaim()
		if _, ok := dsLast(DispatchStep(&pending, DispatchEventCommitted{Success: true})).(DispatchEffectSendToHarness); !ok {
			t.Fatal("the active prompt claim was not sent")
		}
		snapshot = *persist.Snapshot
		if m.nativeMutant {
			snapshot.NativeSessionUsed = false
			snapshot.RecordNativeUse(NativeSessionUseUnused)
		}
		blocks, _ := RelayCommandPromptBlocksForCommand(dmPrompt(), "active")
		states = append(states, dsState{
			snapshot:    snapshot,
			retry:       retry,
			failureLeft: true,
			holdLeft:    true,
			replyValid:  true,
			crashLeft:   true,
			receipts:    []string{"active"},
			rendered:    []dsRendered{{ID: "active", Blocks: slices.Clone(blocks)}},
		})
	}
	return states
}

func (m *dsSteeringModel) Actions(s dsState) []dsAction {
	var out []dsAction
	if s.pendingWrite != nil {
		out = append(out, dsAction{kind: dsActionCommitSteer})
		if s.crashLeft {
			out = append(out, dsAction{kind: dsActionCrash})
		}
		if s.failureLeft && s.activeDone {
			out = append(out, dsAction{kind: dsActionRolledBack}, dsAction{kind: dsActionUnknownWritten}, dsAction{kind: dsActionUnknownUnwritten})
		}
		return out
	}
	if !s.admitted && s.snapshot.ActivePrompt != nil && s.snapshot.ActivePrompt.CommandID == "active" {
		out = append(out, dsAction{kind: dsActionAdmitSteer})
	}
	steer, steerKnown := s.snapshot.Dispatches["steer"]
	if s.admitted && !s.steerClaimed && steerKnown && steer.State == RelayDispatchStateQueued {
		out = append(out, dsAction{kind: dsActionClaimSteer})
	}
	if s.steerClaimed && steerKnown && steer.State == RelayDispatchStateInFlight {
		out = append(out, dsAction{kind: dsActionUnknown, delivered: false}, dsAction{kind: dsActionUnknown, delivered: true})
	}
	if active, ok := s.snapshot.Dispatches["active"]; s.steerClaimed && !s.activeDone && ok && active.State == RelayDispatchStateInFlight {
		out = append(out, dsAction{kind: dsActionFinishActive})
	}
	if s.activeDone && !s.retryTried {
		out = append(out, dsAction{kind: dsActionTryRetry})
	}
	if s.activeDone && dsSteeringHeld(&s.snapshot) && !s.resolved {
		out = append(out, dsAction{kind: dsActionResolve})
	}
	if s.activeDone && !s.promptDone && s.snapshot.ActivePrompt == nil &&
		dsMayPromote(&s.snapshot, "prompt") &&
		len(s.snapshot.QueuedPrompts) > 0 && s.snapshot.QueuedPrompts[0].CommandID == "prompt" {
		out = append(out, dsAction{kind: dsActionPromote})
	}
	if s.snapshot.ActivePrompt != nil && s.snapshot.ActivePrompt.CommandID == "prompt" && !s.promptDone {
		out = append(out, dsAction{kind: dsActionFinishPrompt})
	}
	if s.snapshot.ActivePrompt == nil && len(s.snapshot.QueuedPrompts) > 0 &&
		IsRestartContinuation(s.snapshot.QueuedPrompts[0].CommandID) &&
		dsMayPromote(&s.snapshot, s.snapshot.QueuedPrompts[0].CommandID) {
		out = append(out, dsAction{kind: dsActionFinishContinuation})
	}
	// R1 explores lost replies at all stages; this scenario checks the
	// same-ID retry after settlement and a crash to avoid redundant paths.
	if !s.resent && s.promptDone && !s.crashLeft {
		out = append(out, dsAction{kind: dsActionResend})
	}
	if s.crashLeft {
		out = append(out, dsAction{kind: dsActionCrash})
	}
	if dsSteeringHeld(&s.snapshot) && s.holdLeft && s.snapshot.InPlaceMoveHold == nil {
		out = append(out, dsAction{kind: dsActionSetHold})
	}
	if s.snapshot.InPlaceMoveHold != nil {
		out = append(out, dsAction{kind: dsActionClearHold})
	}
	return out
}

func (m *dsSteeringModel) NextState(old dsState, action dsAction) (dsState, bool) {
	t := m.t
	s := old.clone()
	switch action.kind {
	case dsActionAdmitSteer:
		command := QueuedTurnTarget(&s.snapshot, true)
		if command == nil {
			panic("active turn and queue head")
		}
		automatic := dsStep(&s.snapshot, DispatchEventAutomaticSteer{Context: AutomaticSteerContext{Enabled: true}})
		if _, ok := automatic.(DispatchEffectAutomaticSteerNeedsCheckpoint); !ok {
			t.Fatalf("automatic steer was %#v", automatic)
		}
		if _, ok := dsStep(&s.snapshot, DispatchEventAutomaticSteerCheckpoint{Pending: false}).(DispatchEffectAutomaticSteerNeedsClose); !ok {
			t.Fatal("the checkpoint check did not ask for the close check")
		}
		if allowed, ok := dsStep(&s.snapshot, DispatchEventAutomaticSteerClose{Pending: false}).(DispatchEffectAutomaticSteerAllowed); !ok || !allowed.Allowed {
			t.Fatal("the close check did not allow the steer")
		}
		effect := dsStep(&s.snapshot, DispatchEventValidateSteer{Validation: SteerValidation{
			Command: command,
			Primary: QueuedTurnTarget(&s.snapshot, true),
		}})
		if valid, ok := effect.(DispatchEffectSteerValid); !ok || !valid.Valid {
			t.Fatalf("steer validation was %#v", effect)
		}
		staleTarget := RelayCommandSteer{ActivePromptID: "other", QueuedPromptID: "prompt"}
		stale := dsStep(&s.snapshot, DispatchEventValidateSteer{Validation: SteerValidation{
			Command: staleTarget,
			Primary: QueuedTurnTarget(&s.snapshot, true),
		}})
		if valid, ok := stale.(DispatchEffectSteerValid); !ok || valid.Valid {
			t.Fatalf("stale steer validation was %#v", stale)
		}
		dmApply(t, &s.snapshot, RelayObservationCommandQueued{CommandID: "steer", Command: command, CreatedAtMs: 0})
		s.admitted = true
	case dsActionClaimSteer:
		dmApply(t, &s.snapshot, RelayObservationCommandStarted{CommandID: "steer", StartedAtMs: 0})
		machine := dsMachine(&s.snapshot)
		claim := ClaimedRelayCommand{
			CommandID:       "steer",
			AcceptedOrdinal: s.snapshot.HandledCommands["steer"].AcceptedOrdinal,
			Command:         dsSteer(),
		}
		persist, ok := dsLast(DispatchStep(&machine, DispatchEventClaimReady{Claims: []ClaimedRelayCommand{claim}})).(DispatchEffectPersist)
		if !ok {
			panic("steer claim")
		}
		pending := machine.DetachClaim()
		if _, ok := dsLast(DispatchStep(&pending, DispatchEventCommitted{Success: true})).(DispatchEffectSendToHarness); !ok {
			t.Fatal("the steer claim was not sent")
		}
		s.snapshot = *persist.Snapshot
		s.steerClaimed = true
	case dsActionUnknown:
		if action.delivered {
			s.receipts = append(s.receipts, "steer")
		}
		interrupted, ok := dsStep(&s.snapshot, DispatchEventInterrupt{CommandID: "steer", Reason: OutcomeReasonRuntimeFailure, Message: "unknown delivery"}).(DispatchEffectInterrupted)
		if !ok || interrupted.Err != nil {
			panic("steer interruption")
		}
		record, ok := interrupted.Decision.(InterruptDecisionRecord)
		if !ok {
			panic("steer interruption")
		}
		event := RelayEvent{
			Format:       RelayEventFormatV2,
			Ordinal:      s.snapshot.LatestOrdinal + 1,
			Digest:       "digest",
			RecordedAtMs: 0,
			CommandID:    ptrTo("steer"),
			Observation:  record.Observation,
		}
		persist, ok := dsStep(&s.snapshot, DispatchEventPreparedInterrupt{Event: event}).(DispatchEffectPersistJournal)
		if !ok {
			panic("steer interruption persistence")
		}
		next := s.snapshot.Clone()
		dmApply(t, &next, persist.Event.Observation)
		s.pendingEvent = &persist.Event
		s.pendingWrite = &next
		s.delivered = ptrTo(action.delivered)
	case dsActionCommitSteer:
		next := *s.pendingWrite
		event := *s.pendingEvent
		s.pendingWrite, s.pendingEvent = nil, nil
		machine := NewDispatchMachine(s.snapshot.Clone())
		DispatchStep(&machine, DispatchEventPreparedInterrupt{Event: event})
		DispatchStep(&machine, DispatchEventJournalCommitted{Durable: &next})
		s.snapshot = machine.snapshot().Clone()
	case dsActionRolledBack, dsActionUnknownWritten, dsActionUnknownUnwritten:
		next := *s.pendingWrite
		event := *s.pendingEvent
		s.pendingWrite, s.pendingEvent = nil, nil
		machine := NewDispatchMachine(s.snapshot.Clone())
		DispatchStep(&machine, DispatchEventPreparedInterrupt{Event: event})
		DispatchStep(&machine, DispatchEventJournalCommitted{})
		s.failureLeft = false
		switch action.kind {
		case dsActionRolledBack:
			s.failedWriteKind = "rolled_back"
		case dsActionUnknownWritten:
			s.failedWriteKind = "unknown_written"
		case dsActionUnknownUnwritten:
			s.failedWriteKind = "unknown_unwritten"
		case dsActionAdmitSteer, dsActionClaimSteer, dsActionUnknown, dsActionCommitSteer,
			dsActionFinishActive, dsActionTryRetry, dsActionResolve, dsActionPromote,
			dsActionFinishPrompt, dsActionFinishContinuation, dsActionResend, dsActionCrash,
			dsActionSetHold, dsActionClearHold:
			panic("unreachable")
		}
		if action.kind == dsActionUnknownWritten {
			s.snapshot = next
		}
		dsRecoverAll(t, &s.snapshot)
		s.failedWriteRecovered = true
	case dsActionFinishActive:
		dsComplete(t, &s.snapshot, "active")
		if s.retry == dsRetryCapacity {
			retry := NewCapacityRetry(1, 1, 0)
			s.snapshot.CapacityRetry = &retry
		}
		s.activeDone = true
	case dsActionTryRetry:
		allowed := dsRetryAllowed(&s.snapshot, s.retry, m.oldGate)
		held := dsSteeringHeld(&s.snapshot)
		s.retryUnderHold = s.retryUnderHold || (allowed && held)
		s.blockedRetry = s.blockedRetry || (!allowed && held)
		s.retryCheckedAfterRecovery = s.retryCheckedAfterRecovery ||
			(!allowed && held && (s.uncertainRecovered || s.failedWriteRecovered))
		s.retryAfterResolution = s.retryAfterResolution || (allowed && s.resolved)
		s.retryTried = true
	case dsActionResolve:
		if resolution, ok := dsStep(&s.snapshot, DispatchEventResolveSteer{SteeringID: "steer"}).(DispatchEffectSteerResolution); !ok || resolution.Refusal != "" {
			panic("resolve")
		}
		state, ok := dsStep(&s.snapshot, DispatchEventSteeringTransition{Transition: SteeringEventResolveCompleted{}}).(DispatchEffectSteeringState)
		if !ok {
			panic("transition")
		}
		s.snapshot.Steering = state.Steering
		s.resolved = true
	case dsActionPromote:
		s.promptStartedUnderHold = s.promptStartedUnderHold || dsSteeringHeld(&s.snapshot) || s.snapshot.InPlaceMoveHold != nil
		blocks, _ := RelayCommandPromptBlocksForCommand(s.snapshot.Dispatches["prompt"].Command, "prompt")
		s.rendered = append(s.rendered, dsRendered{ID: "prompt", Blocks: slices.Clone(blocks)})
		dmApply(t, &s.snapshot, RelayObservationCommandStarted{CommandID: "prompt", StartedAtMs: 0})
		dsClaimAndReceive(t, &s, "prompt", m.nativeMutant)
	case dsActionFinishPrompt:
		s.oldHarnessCompleted = s.oldHarnessCompleted || s.crashedPromoted
		dsComplete(t, &s.snapshot, "prompt")
		s.promptDone = true
	case dsActionFinishContinuation:
		id := s.snapshot.QueuedPrompts[0].CommandID
		dmApply(t, &s.snapshot, RelayObservationCommandStarted{CommandID: id, StartedAtMs: 0})
		dsClaimAndReceive(t, &s, id, m.nativeMutant)
		dsComplete(t, &s.snapshot, id)
	case dsActionResend:
		expected := s.snapshot.HandledCommands["prompt"].AcceptedOrdinal
		effect := dsStep(&s.snapshot, DispatchEventSubmit{CommandID: "prompt", Command: dmPrompt()})
		reply, ok := effect.(DispatchEffectReply)
		if duplicate, isDuplicate := reply.Result.(SubmitResultDuplicate); !ok || reply.Err != nil || !isDuplicate || duplicate.Ordinal != expected {
			s.replyValid = false
		}
		conflict := dsStep(&s.snapshot, DispatchEventSubmit{CommandID: "prompt", Command: RelayCommandCancel{}})
		reply, ok = conflict.(DispatchEffectReply)
		if _, isConflict := reply.Result.(SubmitResultConflict); !ok || reply.Err != nil || !isConflict {
			s.replyValid = false
		}
		s.resent = true
	case dsActionCrash:
		s.pendingWrite, s.pendingEvent = nil, nil
		s.crashedPromoted = s.crashedPromoted || (s.snapshot.ActivePrompt != nil && s.snapshot.ActivePrompt.CommandID == "prompt")
		dsRecoverAll(t, &s.snapshot)
		if handled, ok := s.snapshot.HandledCommands["active"]; ok && handled.TerminalOrdinal != nil {
			s.activeDone = true
		}
		if handled, ok := s.snapshot.HandledCommands["prompt"]; ok && handled.TerminalOrdinal != nil {
			s.promptDone = true
		}
		s.crashLeft = false
		s.uncertainRecovered = dsSteeringHeld(&s.snapshot)
	case dsActionSetHold:
		s.holdLeft = false
		s.holdSeen = true
		s.snapshot.InPlaceMoveHold = &InPlaceMoveHold{OperationID: "move", CapturedPendingCommandIDs: []string{}}
	case dsActionClearHold:
		s.holdClearedUncertain = s.holdClearedUncertain || dsSteeringHeld(&s.snapshot)
		s.snapshot.InPlaceMoveHold = nil
	}
	return s, true
}

func (m *dsSteeringModel) Properties() []ModelProperty[dsState] {
	return []ModelProperty[dsState]{
		ModelAlwaysProperty("held_prompt_not_sent_before_resolution", func(s dsState) bool {
			return !s.promptStartedUnderHold && (!dsSteeringHeld(&s.snapshot) || !dsMayPromote(&s.snapshot, "prompt"))
		}),
		ModelAlwaysProperty("no_claim_under_hold", func(s dsState) bool { return !s.promptStartedUnderHold }),
		ModelAlwaysProperty("retry_respects_hold", func(s dsState) bool { return !s.retryUnderHold }),
		ModelAlwaysProperty("same_id_same_result", func(s dsState) bool { return s.replyValid }),
		ModelAlwaysProperty("original_input_rendered_once", func(s dsState) bool {
			for _, id := range []string{"active", "prompt"} {
				count := 0
				for _, rendered := range s.rendered {
					if rendered.ID == id && len(rendered.Blocks) != 0 {
						count++
					}
				}
				if count > 1 {
					return false
				}
			}
			return true
		}),
		ModelAlwaysProperty("terminal_commands_settled", func(s dsState) bool {
			if !isTerminal[dsState, dsAction](m, s) {
				return true
			}
			for _, handled := range s.snapshot.HandledCommands {
				if handled.TerminalOrdinal == nil {
					return false
				}
			}
			return true
		}),
		ModelAlwaysProperty("never_sent_twice", func(s dsState) bool {
			ids := slices.Clone(s.receipts)
			slices.Sort(ids)
			return len(slices.Compact(ids)) == len(s.receipts)
		}),
		// R1 checks every send; this scenario checks the same invariant once
		// steering has reached its claim, including promoted sends.
		ModelAlwaysProperty("send_implies_native_use_recorded", func(s dsState) bool {
			return !s.steerClaimed ||
				(s.snapshot.NativeUseEvidence != nil && s.snapshot.NativeUseEvidence.Usage != NativeSessionUseUnused)
		}),
		ModelAlwaysProperty("crashed_prompt_not_completed_by_old_harness", func(s dsState) bool { return !s.oldHarnessCompleted }),
		ModelSometimesProperty("crashed_promoted_prompt", func(s dsState) bool { return s.crashedPromoted && s.promptDone }),
		ModelSometimesProperty("unknown_received", func(s dsState) bool { return s.delivered != nil && *s.delivered }),
		ModelSometimesProperty("unknown_not_received", func(s dsState) bool { return s.delivered != nil && !*s.delivered }),
		ModelSometimesProperty("hold_blocks_retry", func(s dsState) bool { return s.blockedRetry }),
		ModelSometimesProperty("capacity_hold_blocks_retry", func(s dsState) bool {
			return s.retry == dsRetryCapacity && s.blockedRetry
		}),
		ModelSometimesProperty("authentication_hold_blocks_retry", func(s dsState) bool {
			return s.retry == dsRetryAuthentication && s.blockedRetry
		}),
		ModelSometimesProperty("retry_after_resolution", func(s dsState) bool { return s.retryAfterResolution }),
		ModelSometimesProperty("resolved_prompt_finishes", func(s dsState) bool { return s.resolved && s.promptDone }),
		ModelSometimesProperty("uncertain_recovered", func(s dsState) bool { return s.uncertainRecovered }),
		ModelSometimesProperty("steer_write_failure_recovered", func(s dsState) bool { return s.failedWriteRecovered }),
		ModelSometimesProperty("rolled_back_recovered", func(s dsState) bool { return s.failedWriteKind == "rolled_back" }),
		ModelSometimesProperty("unknown_written_recovered", func(s dsState) bool { return s.failedWriteKind == "unknown_written" }),
		ModelSometimesProperty("unknown_unwritten_recovered", func(s dsState) bool { return s.failedWriteKind == "unknown_unwritten" }),
		ModelSometimesProperty("move_hold_during_uncertain_steer", func(s dsState) bool { return s.holdSeen }),
		ModelSometimesProperty("move_hold_cleared_while_uncertain", func(s dsState) bool { return s.holdClearedUncertain }),
		ModelSometimesProperty("retry_blocked_after_recovery", func(s dsState) bool { return s.retryCheckedAfterRecovery }),
	}
}

func TestSteeringAndBothRetriesRespectUncertainHold(t *testing.T) {
	t.Parallel()
	model := &dsSteeringModel{t: t}
	assertAcyclic[dsState, dsAction](t, model)
	ModelCheckBFS[dsState, dsAction](model).AssertProperties(t)
}

func TestNativeUseOmissionMutantIsCaughtDuringSteering(t *testing.T) {
	t.Parallel()
	checker := ModelCheckBFS[dsState, dsAction](&dsSteeringModel{t: t, nativeMutant: true})
	t.Logf("steering native-use omission: %v", checker.AssertAnyDiscovery(t, "send_implies_native_use_recorded").IntoActions())
}

func TestOldRetryQueueCountMutantsAreCaught(t *testing.T) {
	t.Parallel()
	for _, retry := range []dsRetry{dsRetryAuthentication, dsRetryCapacity} {
		model := &dsSteeringModel{t: t, oldGate: ptrTo(retry)}
		checker := ModelCheckBFS[dsState, dsAction](model)
		t.Logf("old %s retry gate: %v", retry, checker.AssertAnyDiscovery(t, "retry_respects_hold").IntoActions())
	}
}

// Target selection is checked separately with independently changing active
// and queued IDs. The surrounding lifecycle is abstracted; selection and
// admission themselves call the production machine.
type dsTargetState struct {
	snapshot         RelaySnapshot
	advertised       RelayCommand // nil is None
	original         RelayCommand
	activeChanged    bool
	queueChanged     bool
	advertisedOnce   bool
	refreshed        bool
	admitted         bool
	badAdvertisement bool
	badAdmission     bool
	staleRejected    bool
}

func (s dsTargetState) clone() dsTargetState {
	c := s
	c.snapshot = s.snapshot.Clone()
	return c
}

func (s dsTargetState) key(t testing.TB) string {
	return dmJSON(t, []any{
		dmImage(t, &s.snapshot),
		s.advertised,
		s.original,
		s.activeChanged,
		s.queueChanged,
		s.advertisedOnce,
		s.refreshed,
		s.admitted,
		s.badAdvertisement,
		s.badAdmission,
		s.staleRejected,
	})
}

type dsTargetAction uint8

const (
	dsTargetAdvertise dsTargetAction = iota
	dsTargetChangeActive
	dsTargetChangeQueue
	dsTargetAdmit
)

// dsTargetModel is Rust's TargetModel: StaleMutant is Option<bool>.
type dsTargetModel struct {
	t           *testing.T
	staleMutant *bool
}

func dsExpectedTarget(snapshot *RelaySnapshot) RelayCommand {
	return RelayCommandSteer{
		ActivePromptID: snapshot.ActivePrompt.CommandID,
		QueuedPromptID: snapshot.QueuedPrompts[0].CommandID,
	}
}

func (m *dsTargetModel) Key(s dsTargetState) string { return s.key(m.t) }

func (m *dsTargetModel) InitStates() []dsTargetState {
	steering := &dsSteeringModel{t: m.t}
	snapshot := steering.InitStates()[0].snapshot
	original := QueuedTurnTarget(&snapshot, true)
	if original == nil {
		panic("an active prompt and a queued prompt")
	}
	return []dsTargetState{{snapshot: snapshot, original: original}}
}

func (m *dsTargetModel) Actions(s dsTargetState) []dsTargetAction {
	var out []dsTargetAction
	if s.admitted {
		return out
	}
	if !s.advertisedOnce || (!s.refreshed && (s.activeChanged || s.queueChanged)) {
		out = append(out, dsTargetAdvertise)
	}
	if s.advertisedOnce && !s.activeChanged {
		out = append(out, dsTargetChangeActive)
	}
	if s.advertisedOnce && !s.queueChanged {
		out = append(out, dsTargetChangeQueue)
	}
	if s.advertised != nil && !s.admitted {
		out = append(out, dsTargetAdmit)
	}
	return out
}

func (m *dsTargetModel) NextState(old dsTargetState, action dsTargetAction) (dsTargetState, bool) {
	s := old.clone()
	switch action {
	case dsTargetAdvertise:
		current := QueuedTurnTarget(&s.snapshot, true)
		advertised := current
		if staleActive := m.staleMutant; staleActive != nil && s.advertisedOnce {
			stale := advertised.(RelayCommandSteer)
			original := s.original.(RelayCommandSteer)
			if *staleActive {
				stale.ActivePromptID = original.ActivePromptID
			} else {
				stale.QueuedPromptID = original.QueuedPromptID
			}
			advertised = stale
		}
		s.badAdvertisement = s.badAdvertisement || !RelayCommandsEqual(advertised, dsExpectedTarget(&s.snapshot))
		s.refreshed = s.refreshed || s.advertisedOnce
		s.advertisedOnce = true
		s.advertised = advertised
	case dsTargetChangeActive:
		active := *s.snapshot.ActivePrompt
		active.CommandID = "next-active"
		s.snapshot.ActivePrompt = &active
		s.activeChanged = true
	case dsTargetChangeQueue:
		s.snapshot.QueuedPrompts[0].CommandID = "next-queued"
		s.queueChanged = true
	case dsTargetAdmit:
		command := s.advertised
		current := QueuedTurnTarget(&s.snapshot, true)
		validation, ok := dsStep(&s.snapshot, DispatchEventValidateSteer{Validation: SteerValidation{Command: command, Primary: current}}).(DispatchEffectSteerValid)
		valid := ok && validation.Valid
		s.badAdmission = s.badAdmission || valid != RelayCommandsEqual(dsExpectedTarget(&s.snapshot), command)
		s.staleRejected = s.staleRejected || (!valid && (s.activeChanged || s.queueChanged))
		s.admitted = true
	}
	return s, true
}

func (m *dsTargetModel) Properties() []ModelProperty[dsTargetState] {
	return []ModelProperty[dsTargetState]{
		ModelAlwaysProperty("advertises_current_target", func(s dsTargetState) bool { return !s.badAdvertisement }),
		ModelAlwaysProperty("admission_rechecks_target", func(s dsTargetState) bool { return !s.badAdmission }),
		ModelSometimesProperty("stale_active_and_queue_rejected", func(s dsTargetState) bool {
			return s.staleRejected && s.activeChanged && s.queueChanged
		}),
	}
}

func TestTargetAdvertisementAndAdmissionFollowChangingIDs(t *testing.T) {
	t.Parallel()
	ModelCheckBFS[dsTargetState, dsTargetAction](&dsTargetModel{t: t}).AssertProperties(t)
}

func TestStaleTargetAdvertisementMutantIsCaught(t *testing.T) {
	t.Parallel()
	for _, staleActive := range []bool{true, false} {
		checker := ModelCheckBFS[dsTargetState, dsTargetAction](&dsTargetModel{t: t, staleMutant: ptrTo(staleActive)})
		name := "queue"
		if staleActive {
			name = "active"
		}
		t.Logf("stale %s advertisement: %v", name, checker.AssertAnyDiscovery(t, "advertises_current_target").IntoActions())
	}
}
