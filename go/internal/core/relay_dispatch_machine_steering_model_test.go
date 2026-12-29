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
// continuation faults, which the R1 model checks separately. The combined
// dmBatchModel checks outstanding sends and outcomes for an active prompt,
// its steer and a cancellation against R1's commit and restart faults.

package core

import (
	"fmt"
	"iter"
	"slices"

	"github.com/BrokkAi/mjolnir/go/internal/modelcheck"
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
	automaticProbe            string
	automaticAllowed          bool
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

func (s dsState) Clone() dsState {
	c := s
	c.snapshot = s.snapshot.Clone()
	if s.pendingWrite != nil {
		write := s.pendingWrite.Clone()
		c.pendingWrite = &write
	}
	if s.pendingEvent != nil {
		event := *s.pendingEvent
		event.CommandID = cloneStringPtr(event.CommandID)
		event.observationJSON = slices.Clone(event.observationJSON)
		if observation, ok := event.Observation.(RelayObservationCommandInterrupted); ok {
			observation.ContinuationID = cloneStringPtr(observation.ContinuationID)
			if observation.Reason != nil {
				reason := *observation.Reason
				observation.Reason = &reason
			}
			event.Observation = observation
		}
		c.pendingEvent = &event
	}
	if s.delivered != nil {
		c.delivered = ptrTo(*s.delivered)
	}
	c.receipts = slices.Clone(s.receipts)
	c.rendered = slices.Clone(s.rendered)
	for i := range c.rendered {
		c.rendered[i].Blocks = dmCloneBlocks(s.rendered[i].Blocks)
	}
	return c
}

func (s dsState) Key() string {
	// This model uses fixed clocks and digests. Key the complete images
	// directly instead of decoding and normalizing them on every edge.
	var pendingEvent any
	if s.pendingEvent != nil {
		pendingEvent = dmJSON(s.pendingEvent.Observation)
	}
	var failedWriteKind any
	if s.failedWriteKind != "" {
		failedWriteKind = s.failedWriteKind
	}
	return dmLines([]any{
		&s.snapshot,
		s.retry.String(),
		s.admitted,
		s.automaticProbe,
		s.automaticAllowed,
		s.steerClaimed,
		s.pendingWrite,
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
	dsActionProbeAutomatic
)

// dsAction is Rust's Action; Delivered is Unknown(bool)'s field.
type dsAction struct {
	kind      dsActionKind
	delivered bool
	block     string
	commandID string
}

// dsSteeringModel is Rust's SteeringModel: OldGate is Option<Retry>, nil for
// none.
type dsSteeringModel struct {
	t                  *testing.T
	oldGate            *dsRetry
	nativeMutant       bool
	omitAutomaticGuard string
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

// Each probe supplies one blocker to the same gate used for admission.
var dsAutomaticBlocks = []string{
	"disabled", "checkpoint-only", "held-claude-turn", "antigravity-elicitation",
	"hook-turn-end", "no-active-prompt", "park-question", "missing-dispatch",
	"unclaimed-prompt", "cancelling-prompt", "checkpoint-barrier", "queued-checkpoint", "pending-close",
}

// These probes start from a committed uncertain outcome.
var dsSteeringBlocks = []string{"uncertain", "earlier-turn-hold", "same-turn-failure"}

func (m *dsSteeringModel) automaticSteer(snapshot RelaySnapshot, block string) bool {
	// Mutants hide only the blocking fact from DispatchStep. The model
	// retains the original state and still requires a refusal.
	omit := block != "" && block == m.omitAutomaticGuard
	context := AutomaticSteerContext{Enabled: true}
	var checkpoint, closing bool
	switch block {
	case "":
	case "disabled":
		context.Enabled = omit
	case "checkpoint-only":
		context.CheckpointOnly = !omit
	case "held-claude-turn":
		context.HeldClaudeTurn = !omit
	case "antigravity-elicitation":
		snapshot.PendingElicitations = map[string]*ElicitationRequest{"ask": {ID: "ask"}}
		context.Antigravity = !omit
	case "hook-turn-end":
		context.HookTurnEnd = !omit
	case "no-active-prompt":
		if !omit {
			snapshot.ActivePrompt = nil
		}
	case "park-question", "missing-dispatch", "unclaimed-prompt":
		if omit {
			break
		}
		snapshot = snapshot.Clone()
		id := snapshot.ActivePrompt.CommandID
		dispatch := snapshot.Dispatches[id]
		switch block {
		case "park-question":
			// Keep the question in flight so only its identity blocks steering.
			snapshot.ActivePrompt.CommandID = ParkQuestionCommandID(1)
			snapshot.Dispatches[snapshot.ActivePrompt.CommandID] = dispatch
		case "missing-dispatch":
			delete(snapshot.Dispatches, id)
		case "unclaimed-prompt":
			dispatch.State = RelayDispatchStatePending
			snapshot.Dispatches[id] = dispatch
		}
	case "cancelling-prompt":
		if !omit {
			snapshot.CancellingPromptID = ptrTo("active")
		}
	case "checkpoint-barrier":
		if !omit {
			snapshot.CheckpointBarrier = ptrTo("checkpoint")
		}
	case "queued-checkpoint":
		checkpoint = !omit
	case "pending-close":
		closing = !omit
	case "uncertain", "earlier-turn-hold", "same-turn-failure":
		// On the original turn both steering guards apply. Vary the
		// target or the outcome to exercise each guard in isolation.
		steering := *snapshot.Steering
		if block == "earlier-turn-hold" {
			steering.ActivePromptID = "earlier"
		}
		if block == "same-turn-failure" {
			steering.Status = SteeringStatusFailed
		}
		snapshot.Steering = &steering
		if omit {
			snapshot.Steering = nil
		}
	default:
		panic(block)
	}

	machine := dsMachine(&snapshot)
	effect := dsLast(DispatchStep(&machine, DispatchEventAutomaticSteer{Context: context}))
	if effect == (DispatchEffectAutomaticSteerAllowed{Allowed: false}) {
		return false
	}
	if _, ok := effect.(DispatchEffectAutomaticSteerNeedsCheckpoint); !ok {
		panic(fmt.Sprintf("automatic steer was %#v", effect))
	}
	effect = dsLast(DispatchStep(&machine, DispatchEventAutomaticSteerCheckpoint{Pending: checkpoint}))
	if effect == (DispatchEffectAutomaticSteerAllowed{Allowed: false}) {
		return false
	}
	if _, ok := effect.(DispatchEffectAutomaticSteerNeedsClose); !ok {
		panic(fmt.Sprintf("checkpoint check was %#v", effect))
	}
	effect = dsLast(DispatchStep(&machine, DispatchEventAutomaticSteerClose{Pending: closing}))
	return effect.(DispatchEffectAutomaticSteerAllowed).Allowed
}

func dsSteeringHeld(snapshot *RelaySnapshot) bool {
	if snapshot.Steering == nil {
		return false
	}
	_, held := snapshot.Steering.UncertainHeldPrompt()
	return held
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
	allowed, ok := dsStep(&projected, DispatchEventRetryDue{Facts: facts, Kind: kind}).(DispatchEffectRetryAllowed)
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
			panic(fmt.Sprintf("recovery of %s was %#v", id, recovery))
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
		if _, ok := dsLast(DispatchStep(&m, DispatchEventPreparedJournal{Event: event})).(DispatchEffectPersistJournal); !ok {
			panic("the interruption was not persisted")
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
			panic("the active prompt claim was not sent")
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
	// A refusal changes no relay state. Record one probe, then rejoin
	// ordinary transitions without permuting independent refusals.
	if s.automaticProbe == "" && s.snapshot.ActivePrompt != nil {
		var blocks []string
		switch {
		case !s.admitted:
			blocks = dsAutomaticBlocks
		case dsSteeringHeld(&s.snapshot):
			blocks = dsSteeringBlocks
		}
		for _, block := range blocks {
			out = append(out, dsAction{kind: dsActionProbeAutomatic, block: block})
		}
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
	promotion := dmPromotionID(&s.snapshot)
	if s.activeDone && !s.promptDone && promotion == "prompt" {
		out = append(out, dsAction{kind: dsActionPromote})
	}
	if s.snapshot.ActivePrompt != nil && s.snapshot.ActivePrompt.CommandID == "prompt" && !s.promptDone {
		out = append(out, dsAction{kind: dsActionFinishPrompt})
	}
	if IsRestartContinuation(promotion) {
		out = append(out, dsAction{kind: dsActionFinishContinuation, commandID: promotion})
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
	s := old.Clone()
	s.automaticProbe, s.automaticAllowed = "", false
	switch action.kind {
	case dsActionProbeAutomatic:
		s.automaticProbe = action.block
		s.automaticAllowed = m.automaticSteer(s.snapshot, action.block)
	case dsActionAdmitSteer:
		command := QueuedTurnTarget(&s.snapshot, true)
		if command == nil {
			panic("active turn and queue head")
		}
		if !m.automaticSteer(s.snapshot, "") {
			panic("automatic steer refused without a blocker")
		}
		effect := dsStep(&s.snapshot, DispatchEventValidateSteer{Validation: SteerValidation{
			Command: command,
			Primary: QueuedTurnTarget(&s.snapshot, true),
		}})
		if valid, ok := effect.(DispatchEffectSteerValid); !ok || !valid.Valid {
			panic(fmt.Sprintf("steer validation was %#v", effect))
		}
		staleTarget := RelayCommandSteer{ActivePromptID: "other", QueuedPromptID: "prompt"}
		stale := dsStep(&s.snapshot, DispatchEventValidateSteer{Validation: SteerValidation{
			Command: staleTarget,
			Primary: QueuedTurnTarget(&s.snapshot, true),
		}})
		if valid, ok := stale.(DispatchEffectSteerValid); !ok || valid.Valid {
			panic(fmt.Sprintf("stale steer validation was %#v", stale))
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
			panic("the steer claim was not sent")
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
		persist, ok := dsStep(&s.snapshot, DispatchEventPreparedJournal{Event: event}).(DispatchEffectPersistJournal)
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
		DispatchStep(&machine, DispatchEventPreparedJournal{Event: event})
		DispatchStep(&machine, DispatchEventJournalCommitted{Durable: &next})
		s.snapshot = machine.snapshot().Clone()
	case dsActionRolledBack, dsActionUnknownWritten, dsActionUnknownUnwritten:
		next := *s.pendingWrite
		event := *s.pendingEvent
		s.pendingWrite, s.pendingEvent = nil, nil
		machine := NewDispatchMachine(s.snapshot.Clone())
		DispatchStep(&machine, DispatchEventPreparedJournal{Event: event})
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
			dsActionSetHold, dsActionClearHold, dsActionProbeAutomatic:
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
		id := action.commandID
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

func (m *dsSteeringModel) system() *modelcheck.System[dsState] {
	sys := modelcheck.New(m.InitStates()...).Actor(m)
	sys.Invariant("held_prompt_not_sent_before_resolution", dmInvariant(func(s dsState) bool {
		return !s.promptStartedUnderHold && (!dsSteeringHeld(&s.snapshot) || dmPromotionID(&s.snapshot) != "prompt")
	}))
	sys.Invariant("no_claim_under_hold", dmInvariant(func(s dsState) bool { return !s.promptStartedUnderHold }))
	sys.Invariant("blocked_automatic_steer_refused", dmInvariant(func(s dsState) bool { return !s.automaticAllowed }))
	sys.Invariant("retry_respects_hold", dmInvariant(func(s dsState) bool { return !s.retryUnderHold }))
	sys.Invariant("same_id_same_result", dmInvariant(func(s dsState) bool { return s.replyValid }))
	sys.Invariant("original_input_rendered_once", dmInvariant(func(s dsState) bool {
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
	}))
	sys.Invariant("terminal_commands_settled", dmInvariant(func(s dsState) bool {
		if len(m.Actions(s)) != 0 {
			return true
		}
		for _, handled := range s.snapshot.HandledCommands {
			if handled.TerminalOrdinal == nil {
				return false
			}
		}
		return true
	}))
	sys.Invariant("never_sent_twice", dmInvariant(func(s dsState) bool {
		ids := slices.Clone(s.receipts)
		slices.Sort(ids)
		return len(slices.Compact(ids)) == len(s.receipts)
	}))
	sys.Invariant("send_implies_native_use_recorded", dmInvariant(func(s dsState) bool {
		return !s.steerClaimed ||
			(s.snapshot.NativeUseEvidence != nil && s.snapshot.NativeUseEvidence.Usage != NativeSessionUseUnused)
	}))
	sys.Invariant("crashed_prompt_not_completed_by_old_harness", dmInvariant(func(s dsState) bool { return !s.oldHarnessCompleted }))
	sys.Reachable("crashed_promoted_prompt", func(s dsState) bool { return s.crashedPromoted && s.promptDone })
	sys.Reachable("unknown_received", func(s dsState) bool { return s.delivered != nil && *s.delivered })
	sys.Reachable("unknown_not_received", func(s dsState) bool { return s.delivered != nil && !*s.delivered })
	sys.Reachable("hold_blocks_retry", func(s dsState) bool { return s.blockedRetry })
	sys.Reachable("capacity_hold_blocks_retry", func(s dsState) bool {
		return s.retry == dsRetryCapacity && s.blockedRetry
	})
	sys.Reachable("authentication_hold_blocks_retry", func(s dsState) bool {
		return s.retry == dsRetryAuthentication && s.blockedRetry
	})
	sys.Reachable("retry_after_resolution", func(s dsState) bool { return s.retryAfterResolution })
	sys.Reachable("resolved_prompt_finishes", func(s dsState) bool { return s.resolved && s.promptDone })
	sys.Reachable("uncertain_recovered", func(s dsState) bool { return s.uncertainRecovered })
	sys.Reachable("steer_write_failure_recovered", func(s dsState) bool { return s.failedWriteRecovered })
	sys.Reachable("rolled_back_recovered", func(s dsState) bool { return s.failedWriteKind == "rolled_back" })
	sys.Reachable("unknown_written_recovered", func(s dsState) bool { return s.failedWriteKind == "unknown_written" })
	sys.Reachable("unknown_unwritten_recovered", func(s dsState) bool { return s.failedWriteKind == "unknown_unwritten" })
	sys.Reachable("move_hold_during_uncertain_steer", func(s dsState) bool { return s.holdSeen })
	sys.Reachable("move_hold_cleared_while_uncertain", func(s dsState) bool { return s.holdClearedUncertain })
	sys.Reachable("retry_blocked_after_recovery", func(s dsState) bool { return s.retryCheckedAfterRecovery })
	return sys
}

func (m *dsSteeringModel) Name() string { return "dispatch" }
func (m *dsSteeringModel) Moves(s dsState) iter.Seq2[string, dsState] {
	return func(yield func(string, dsState) bool) {
		for _, action := range m.Actions(s) {
			next, ok := m.NextState(s, action)
			if ok && !yield(fmt.Sprintf("step %v", action), next) {
				return
			}
		}
	}
}

func TestSteeringAndBothRetriesRespectUncertainHold(t *testing.T) {
	t.Parallel()
	model := &dsSteeringModel{t: t}
	sys := model.system().Acyclic("settles")
	witnesses := slices.Concat(dsAutomaticBlocks, dsSteeringBlocks)
	for _, block := range witnesses {
		sys.Reachable(block, func(s dsState) bool { return s.automaticProbe == block && !s.automaticAllowed })
	}
	witnesses = append(witnesses, "crashed_promoted_prompt", "unknown_received", "unknown_not_received", "hold_blocks_retry", "capacity_hold_blocks_retry", "authentication_hold_blocks_retry", "retry_after_resolution", "resolved_prompt_finishes", "uncertain_recovered", "steer_write_failure_recovered", "rolled_back_recovered", "unknown_written_recovered", "unknown_unwritten_recovered", "move_hold_during_uncertain_steer", "move_hold_cleared_while_uncertain", "retry_blocked_after_recovery")
	dmCheck(t, sys, witnesses...)
}

func TestAutomaticSteerGuardMutantsAreCaught(t *testing.T) {
	t.Parallel()
	for _, block := range slices.Concat(dsAutomaticBlocks, dsSteeringBlocks) {
		t.Run(block, func(t *testing.T) {
			t.Parallel()
			model := &dsSteeringModel{t: t, omitAutomaticGuard: block}
			dmMutantCheck(t, model.system(), "blocked_automatic_steer_refused")
		})
	}
}

func TestNativeUseOmissionMutantIsCaughtDuringSteering(t *testing.T) {
	t.Parallel()
	dmMutantCheck(t, (&dsSteeringModel{t: t, nativeMutant: true}).system(), "send_implies_native_use_recorded")
}

func TestOldRetryQueueCountMutantsAreCaught(t *testing.T) {
	t.Parallel()
	for _, retry := range []dsRetry{dsRetryAuthentication, dsRetryCapacity} {
		model := &dsSteeringModel{t: t, oldGate: ptrTo(retry)}
		dmMutantCheck(t, model.system(), "retry_respects_hold")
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

func (s dsTargetState) Clone() dsTargetState {
	c := s
	c.snapshot = s.snapshot.Clone()
	return c
}

func (s dsTargetState) Key() string {
	return dmLines([]any{
		dmImage(&s.snapshot),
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
	s := old.Clone()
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

func (m *dsTargetModel) system() *modelcheck.System[dsTargetState] {
	sys := modelcheck.New(m.InitStates()...).Actor(m)
	sys.Invariant("advertises_current_target", dmInvariant(func(s dsTargetState) bool { return !s.badAdvertisement }))
	sys.Invariant("admission_rechecks_target", dmInvariant(func(s dsTargetState) bool { return !s.badAdmission }))
	sys.Reachable("stale_active_and_queue_rejected", func(s dsTargetState) bool {
		return s.staleRejected && s.activeChanged && s.queueChanged
	})
	return sys
}

func (m *dsTargetModel) Name() string { return "dispatch" }
func (m *dsTargetModel) Moves(s dsTargetState) iter.Seq2[string, dsTargetState] {
	return func(yield func(string, dsTargetState) bool) {
		for _, action := range m.Actions(s) {
			next, ok := m.NextState(s, action)
			if ok && !yield(fmt.Sprintf("step %v", action), next) {
				return
			}
		}
	}
}

func TestTargetAdvertisementAndAdmissionFollowChangingIDs(t *testing.T) {
	t.Parallel()
	dmCheck(t, (&dsTargetModel{t: t}).system(), "stale_active_and_queue_rejected")
}

func TestStaleTargetAdvertisementMutantIsCaught(t *testing.T) {
	t.Parallel()
	for _, staleActive := range []bool{true, false} {
		model := &dsTargetModel{t: t, staleMutant: ptrTo(staleActive)}
		name := "queue"
		if staleActive {
			name = "active"
		}
		t.Logf("stale %s advertisement", name)
		dmMutantCheck(t, model.system(), "advertises_current_target")
	}
}

// Before claim, the turn and queue can advance independently. Probe each
// boundary with the same controls, including ones addressed to later turns.
// Only selection is observed here, before any rejection is committed.
type dsSelection struct {
	turn, head string
	uncertain  bool
}

func (s dsSelection) Clone() dsSelection { return s }
func (s dsSelection) Key() string {
	return fmt.Sprintf("turn=%s\nhead=%s\nuncertain=%t", s.turn, s.head, s.uncertain)
}

type dsSelector struct{ omit string }

func (dsSelector) Name() string { return "dispatch" }
func (dsSelector) Moves(s dsSelection) iter.Seq2[string, dsSelection] {
	return func(yield func(string, dsSelection) bool) {
		var turns []string
		switch s.turn {
		case "active":
			turns = []string{"replacement", "settled"}
		case "settled":
			turns = []string{"resume"}
		case "resume":
			turns = []string{"autonomous", "resume-ended", "paused"}
		case "autonomous":
			turns = []string{"new-turn", "new-stop", "applied", "missing"}
		}
		for _, turn := range turns {
			next := s
			next.turn = turn
			if !yield(turn, next) {
				return
			}
		}
		if s.head == "prompt" {
			for _, head := range []string{"next", ""} {
				next := s
				next.head = head
				if !yield("head="+head, next) {
					return
				}
			}
		}
		if !s.uncertain {
			s.uncertain = true
			yield("unconfirmed steer", s)
		}
	}
}

func (m dsSelector) fixture(s dsSelection) (RelaySnapshot, *StoredHarnessTurn) {
	snapshot := NewRelaySnapshot("selection")
	const queued, pending, flying = RelayDispatchStateQueued, RelayDispatchStatePending, RelayDispatchStateInFlight
	add := func(id string, state RelayDispatchState, command RelayCommand) {
		snapshot.Dispatches[id] = RelayDispatchRecord{Command: command, State: state}
		snapshot.HandledCommands[id] = HandledRelayCommand{AcceptedOrdinal: uint64(len(snapshot.HandledCommands) + 1)}
	}
	exact := func(target TurnInterruptTarget) RelayCommand { return RelayCommandCancelTurnTarget{Target: target} }
	// Reverse acceptance order makes sorting observable for both events.
	add("steer", pending, dsSteer())
	add("restart", queued, exact(TurnInterruptTargetQueuedRestart{CommandID: "active"}))
	add("goal", pending, exact(TurnInterruptTargetGoalResume{CommandID: "resume"}))
	claimed := flying
	if m.omit == "in-flight" {
		claimed = pending
	}
	add("claimed", claimed, RelayCommandCancelTurnFor{ActivePromptID: "gone"})
	add("capacity", pending, exact(TurnInterruptTargetCapacityRetry{CommandID: "active"}))
	add("cancel", queued, RelayCommandCancelTurnFor{ActivePromptID: "active"})
	add("auto", queued, exact(TurnInterruptTargetAutonomous{StartOrdinal: 42}))
	add("apply", queued, RelayCommandApplyQueuedFor{ActivePromptID: "active", QueuedCommandID: "prompt"})
	add("active-id", pending, exact(TurnInterruptTargetActivePrompt{CommandID: "active"}))
	add("z", queued, RelayCommandBeginCheckpoint{})
	add("preserve", queued, RelayCommandBeginCheckpoint{PreservesUncertainSteering: m.omit != "preserve"})
	add("pending", pending, RelayCommandBeginCheckpoint{})
	add("a", queued, RelayCommandBeginCheckpoint{})

	var turn *StoredHarnessTurn
	switch s.turn {
	case "active", "replacement":
		if m.omit == "turn" {
			s.turn = "active"
		}
		snapshot.ActivePrompt = &ActiveRelayPrompt{CommandID: s.turn}
		// A prompt takes precedence even while a resume is still in flight.
		add("resume", flying, RelayCommandGoalControl{Action: GoalControlActionResume})
	case "paused":
		add("resume", flying, RelayCommandGoalControl{Action: GoalControlActionPause})
	case "resume-ended":
		add("resume", pending, RelayCommandGoalControl{Action: GoalControlActionResume})
	case "settled":
	default:
		add("resume", flying, RelayCommandGoalControl{Action: GoalControlActionResume})
		if s.turn != "resume" {
			turn = &StoredHarnessTurn{Autonomous: true, FirstOrdinal: 42}
			stop := &HarnessTurnCancel{FirstOrdinal: 42}
			switch s.turn {
			case "new-turn":
				turn.FirstOrdinal++
			case "new-stop":
				stop.FirstOrdinal++
			case "applied":
				stop.Applied = m.omit != "applied"
			case "missing":
				stop = nil
			}
			snapshot.HarnessTurn = turn
			snapshot.CancellingHarnessTurn = stop
		}
	}
	if s.head != "" {
		snapshot.QueuedPrompts = []QueuedRelayPrompt{{CommandID: s.head}}
	}
	if m.omit == "head" {
		snapshot.QueuedPrompts = []QueuedRelayPrompt{{CommandID: "prompt"}}
	}
	if s.uncertain && m.omit != "uncertainty" {
		snapshot.Steering = &SteeringOperation{Status: SteeringStatusUnconfirmed, QueuedPromptID: "prompt"}
	}
	return snapshot, turn
}

func (m dsSelector) check(s dsSelection) error {
	snapshot, turn := m.fixture(s)
	check := func(event DispatchEvent, want []DispatchEventReject) error {
		effect := dsStep(&snapshot, event)
		got, ok := effect.(DispatchEffectRejections)
		if !ok || !slices.Equal(got.Rejections, want) {
			return fmt.Errorf("%T returned %+v, want %+v", event, effect, want)
		}
		return nil
	}
	var controls, checkpoints []DispatchEventReject
	reject := func(id, message string) DispatchEventReject {
		return DispatchEventReject{CommandID: id, Reason: OutcomeReasonAdmissionRejected, Message: message}
	}
	interrupt := func(id string) DispatchEventReject { return reject(id, InterruptTurnChanged) }
	apply := reject("apply", PublicRefusalTurnChangedBeforeDelivery)
	auto, goal := interrupt("auto"), interrupt("goal")
	if s.turn == "active" {
		if s.head != "prompt" {
			controls = append(controls, apply)
		}
		controls = append(controls, auto, goal)
	} else {
		controls = append(controls, interrupt("active-id"), apply)
		if s.turn != "autonomous" {
			controls = append(controls, auto)
		}
		controls = append(controls, interrupt("cancel"), interrupt("capacity"))
		if s.turn != "resume" {
			controls = append(controls, goal)
		}
		controls = append(controls, interrupt("restart"), reject("steer", PublicRefusalTurnChangedBeforeDelivery))
	}
	if err := check(DispatchEventCheckControls{CancellableTurn: turn}, controls); err != nil {
		return err
	}
	if s.uncertain {
		checkpoints = []DispatchEventReject{reject("a", PublicRefusalUncertainSteering), reject("z", PublicRefusalUncertainSteering)}
	}
	return check(DispatchEventCheckCheckpoints{}, checkpoints)
}

func (m dsSelector) system() *modelcheck.System[dsSelection] {
	sys := modelcheck.New(dsSelection{turn: "active", head: "prompt"}).Actor(m)
	sys.Invariant("exact_rejections", m.check)
	sys.Reachable("queue_only", func(s dsSelection) bool { return s.turn == "active" && s.head == "next" })
	sys.Reachable("empty_after_replacement", func(s dsSelection) bool { return s.turn == "replacement" && s.head == "" })
	sys.Reachable("resume_then_stop", func(s dsSelection) bool { return s.turn == "applied" && s.uncertain })
	return sys
}

func TestDispatchRejectionsFollowChangingTargets(t *testing.T) {
	t.Parallel()
	if (dsSelector{}).system().Check(t, modelcheck.Options{}).Truncated {
		t.Fatal("truncated rejection search")
	}
}

func TestDispatchRejectionMutantsAreCaught(t *testing.T) {
	t.Parallel()
	for _, omit := range []string{"head", "turn", "in-flight", "applied", "uncertainty", "preserve"} {
		t.Run(omit, func(t *testing.T) {
			t.Parallel()
			dmMutantCheck(t, dsSelector{omit: omit}.system(), "exact_rejections")
		})
	}
}
