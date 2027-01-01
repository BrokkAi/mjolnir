// Port of mj-core/src/relay/dispatch_machine/model.rs.
//
// Bounded model of accepted ordinary prompts and Close commands.
// Admission, checkpoint ownership and completion follow-ups are outside R1.
// Assumption: a SQLite COMMIT reporting an fsync error after its WAL commit
// frame became durable is not modeled. On a request-handler path the worker
// continues with its pre-commit image if that happens; that ambiguity remains
// an open risk.

package core

import (
	"bytes"
	"encoding/json"
	"fmt"
	"iter"
	"math"
	"reflect"

	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/modelcheck"
	"os"
	"slices"
	"strings"
	"testing"

	acpschema "github.com/BrokkAi/acp-go/schema"
)

type dmWriteKind uint8

const (
	dmWriteClaim dmWriteKind = iota
	dmWriteJournal
	dmWriteCloseRecovery
)

type dmWrite struct {
	kind     dmWriteKind
	snapshot RelaySnapshot
	id       string
}

type dmReceipt struct {
	CommandID     string                   `json:"command_id"`
	ContinuedFrom *string                  `json:"continued_from"`
	Rendered      []acpschema.ContentBlock `json:"rendered"`
}

type dmState struct {
	machine              DispatchMachine
	withClose            bool
	durable              RelaySnapshot
	write                *dmWrite
	send                 *string
	received             []dmReceipt
	originalInputCount   uint8
	outcomePending       *string
	recovery             bool
	replies              [2]uint8 // 0: not offered, 1: lost, 2: received
	replyValid           bool
	crashes              uint8
	failures             uint8
	drops                uint8
	holds                uint8
	claimedUnderHold     bool
	holdSeen             bool
	crashedInflight      bool
	crashedBeforeReceipt bool
	completed            bool
	lostThenResent       bool
}

// clone copies the state, so that a transition never edits the state it
// starts from.
func (s dmState) Clone() dmState {
	c := s
	c.machine = s.machine.Clone()
	c.durable = s.durable.Clone()
	if s.write != nil {
		write := *s.write
		write.snapshot = s.write.snapshot.Clone()
		c.write = &write
	}
	c.send = cloneStringPtr(s.send)
	c.received = slices.Clone(s.received)
	for i := range c.received {
		c.received[i].ContinuedFrom = cloneStringPtr(s.received[i].ContinuedFrom)
		c.received[i].Rendered = dmCloneBlocks(s.received[i].Rendered)
	}
	c.outcomePending = cloneStringPtr(s.outcomePending)
	return c
}

// dmNormalized: the checker compares only this normalized view. Every ordinal
// is capped at 16: this model starts with two ordinals and permits at most one
// crash, one failed write and one completion per accepted command, so fewer
// than 16 journal transitions can occur. Thus no in-bound ordering or
// difference is changed. Digests and timestamps are never inspected in these
// transitions.
func dmNormalized(value any, key string) any {
	switch {
	case strings.Contains(key, "digest") || strings.HasSuffix(key, "_at_ms") || strings.HasSuffix(key, "_since_ms"):
		return nil
	case strings.Contains(key, "ordinal") || strings.HasSuffix(key, "_through"):
		if number, ok := value.(json.Number); ok {
			if n, err := number.Int64(); err == nil && n >= 0 {
				return json.Number(fmt.Sprint(min(n, 16)))
			}
		}
	}
	switch value := value.(type) {
	case map[string]any:
		for key, member := range value {
			value[key] = dmNormalized(member, key)
		}
	case []any:
		for i, member := range value {
			value[i] = dmNormalized(member, key)
		}
	}
	return value
}

// dmImage is serde_json::to_value of the snapshot with dmNormalized applied.
func dmImage(snapshot *RelaySnapshot) any {
	encoded, err := relayMarshalJSON(snapshot)
	if err != nil {
		panic(err)
	}
	decoder := json.NewDecoder(bytes.NewReader(encoded))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		panic(err)
	}
	return dmNormalized(value, "")
}

func dmJSON(value any) string {
	encoded, err := json.Marshal(value)
	if err != nil {
		panic(err)
	}
	return string(encoded)
}

func (s dmState) Key() string {
	var pending any
	if s.machine.pending != nil {
		if s.machine.pending.journal {
			pending = []any{"journal"}
		} else {
			ids := make([]string, 0, len(s.machine.pending.claims))
			for _, claim := range s.machine.pending.claims {
				ids = append(ids, claim.CommandID)
			}
			pending = []any{"claim", ids}
		}
	}
	var write any
	if s.write != nil {
		switch s.write.kind {
		case dmWriteClaim:
			write = []any{"claim", dmImage(&s.write.snapshot), s.write.id}
		case dmWriteJournal:
			write = []any{"journal", dmImage(&s.write.snapshot), s.write.id}
		case dmWriteCloseRecovery:
			write = []any{"close", dmImage(&s.write.snapshot)}
		}
	}
	var committed any
	if s.machine.committed != nil {
		committed = dmImage(s.machine.committed.snapshot)
	}
	return dmLines([]any{
		s.withClose,
		committed,
		dmImage(&s.durable),
		pending,
		write,
		s.send,
		s.received,
		s.originalInputCount,
		s.outcomePending,
		s.recovery,
		s.replies,
		s.replyValid,
		s.crashes,
		s.failures,
		s.drops,
		s.holds,
		s.claimedUnderHold,
		s.holdSeen,
		s.crashedInflight,
		s.crashedBeforeReceipt,
		s.completed,
		s.lostThenResent,
	})
}

type dmActionKind uint8

const (
	dmActionStart dmActionKind = iota
	dmActionClaim
	dmActionCommit
	dmActionFailBefore
	dmActionFailAfter
	dmActionReceive
	dmActionComplete
	dmActionFail
	dmActionInterrupt
	dmActionCrash
	dmActionRecover
	dmActionReply
	dmActionLoseReply
	dmActionResend
	dmActionSetHold
	dmActionClearHold
	dmActionLivelock
)

// dmAction is Rust's Action: ID is the command of Start and Claim, N the
// reply slot of Reply, LoseReply and Resend.
type dmAction struct {
	kind dmActionKind
	id   string
	n    int
}

type dmMutant uint8

const (
	dmMutantNone dmMutant = iota
	dmMutantNative
	dmMutantRender
	dmMutantSameID
	dmMutantPreservedQueue
	dmMutantLivelock
)

type dmRelayModel struct {
	t        *testing.T
	mutant   dmMutant
	failures uint8
	crashes  uint8
	drops    uint8
	holds    uint8
}

func dmPrompt() RelayCommand {
	return RelayCommandPrompt{Prompt: []acpschema.ContentBlock{relayTextBlock("original")}}
}

func dmClose() RelayCommand {
	return RelayCommandClose{
		BarrierCommandID: "barrier",
		Expected:         RelayCursor{Ordinal: 1, Digest: "cut"},
	}
}

func dmApply(t testing.TB, snapshot *RelaySnapshot, observation RelayObservation) {
	t.Helper()
	ordinal := snapshot.LatestOrdinal + 1
	stateful, ok := RelayObservationStateful(observation)
	if !ok {
		panic(fmt.Sprintf("%T is not stateful", observation))
	}
	if err := snapshot.ApplyStatefulObservation(stateful, ordinal, 0, "digest"); err != nil {
		panic(err)
	}
	snapshot.AdvanceFrontier(ordinal, "digest")
}

func dmAdd(snapshot *RelaySnapshot, id string, command RelayCommand, ordinal uint64) {
	snapshot.Dispatches[id] = RelayDispatchRecord{Command: command, State: RelayDispatchStateQueued}
	snapshot.HandledCommands[id] = HandledRelayCommand{AcceptedOrdinal: ordinal}
	if RelayCommandIsQueueEntry(command) {
		snapshot.QueuedPrompts = append(snapshot.QueuedPrompts, QueuedRelayPrompt{CommandID: id, CreatedAtMs: 0})
	}
}

func dmFixture(withClose bool, model *dmRelayModel) dmState {
	snapshot := NewRelaySnapshot("model")
	snapshot.NativeSessionID = ptrTo("native")
	snapshot.RecordNativeUse(NativeSessionUseUnused)
	dmAdd(&snapshot, "prompt", dmPrompt(), 1)
	if withClose {
		dmAdd(&snapshot, "close", dmClose(), 2)
		snapshot.Execution = RelayExecutionStateClosing
	}
	snapshot.LatestOrdinal = 1
	if withClose {
		snapshot.LatestOrdinal = 2
	}
	replies := [2]uint8{0, 2}
	if withClose {
		replies[1] = 0
	}
	return dmState{
		machine:    NewDispatchMachine(snapshot.Clone()),
		withClose:  withClose,
		durable:    snapshot,
		replies:    replies,
		replyValid: true,
		crashes:    model.crashes,
		failures:   model.failures,
		drops:      model.drops,
		holds:      model.holds,
	}
}

func dmOriginal(id string) string {
	if IsRestartContinuation(id) {
		return "prompt"
	}
	return id
}

func dmPendingID(snapshot *RelaySnapshot) (string, bool) {
	machine := DispatchMachineBorrowed(snapshot)
	maximum := ^uint64(0)
	effects := DispatchStep(&machine, DispatchEventSelectClaims{Maximum: 1, MaxCheckpointOrdinal: &maximum, SteeringUsesAcp: true})
	claimable, ok := effects[len(effects)-1].(DispatchEffectClaimable)
	if !ok {
		panic("unreachable")
	}
	if len(claimable.Claims) == 0 {
		return "", false
	}
	return claimable.Claims[0].CommandID, true
}

func dmQueuedID(snapshot *RelaySnapshot) (string, bool) {
	// Close acceptance seals the queue. Otherwise recovery gets queue priority.
	if snapshot.Execution == RelayExecutionStateClosed {
		return "", false
	}
	if dispatch, ok := snapshot.Dispatches["close"]; ok && dispatch.State == RelayDispatchStateQueued {
		return "close", true
	}
	id := dmPromotionID(snapshot)
	return id, id != ""
}

// R1 and R2 run with a configured harness and no transient worker holds.
func dmPromotionID(snapshot *RelaySnapshot) string {
	machine := DispatchMachineBorrowed(snapshot)
	effects := DispatchStep(&machine, DispatchEventPromoteQueued{AcpReady: true})
	if len(effects) != 0 {
		if id := effects[0].(DispatchEffectQueuePromotion).CommandID; id != nil {
			return *id
		}
	}
	return ""
}

func (m *dmRelayModel) stageJournal(s *dmState, id string, observation RelayObservation) {
	next := s.machine.snapshot().Clone()
	event := RelayEvent{
		Format:      RelayEventFormatV2,
		Ordinal:     next.LatestOrdinal + 1,
		Digest:      "digest",
		CommandID:   &id,
		Observation: observation,
	}
	effects := DispatchStep(&s.machine, DispatchEventPreparedJournal{Event: event})
	persist := effects[len(effects)-1].(DispatchEffectPersistJournal)
	dmApply(m.t, &next, persist.Event.Observation)
	s.write = &dmWrite{kind: dmWriteJournal, snapshot: next, id: id}
}

func (m *dmRelayModel) InitStates() []dmState {
	return []dmState{dmFixture(false, m), dmFixture(true, m)}
}

func (m *dmRelayModel) Actions(s dmState) []dmAction {
	var out []dmAction
	if m.mutant == dmMutantLivelock {
		out = append(out, dmAction{kind: dmActionLivelock})
	}
	if s.crashes > 0 {
		out = append(out, dmAction{kind: dmActionCrash})
	}
	if s.write != nil {
		out = append(out, dmAction{kind: dmActionCommit})
		if s.failures > 0 {
			out = append(out, dmAction{kind: dmActionFailBefore}, dmAction{kind: dmActionFailAfter})
		}
		return out
	}
	for n := range 2 {
		if s.replies[n] == 0 {
			out = append(out, dmAction{kind: dmActionReply, n: n})
			if s.drops > 0 {
				out = append(out, dmAction{kind: dmActionLoseReply, n: n})
			}
		}
		if s.replies[n] == 1 {
			out = append(out, dmAction{kind: dmActionResend, n: n})
		}
	}
	if s.machine.snapshot().InPlaceMoveHold != nil {
		out = append(out, dmAction{kind: dmActionClearHold})
	} else if s.holds > 0 {
		pendingQueueEntry := false
		for _, dispatch := range s.machine.snapshot().Dispatches {
			if dispatch.State == RelayDispatchStatePending && RelayCommandIsQueueEntry(dispatch.Command) {
				pendingQueueEntry = true
			}
		}
		if !pendingQueueEntry {
			out = append(out, dmAction{kind: dmActionSetHold})
		}
	}
	if s.recovery {
		out = append(out, dmAction{kind: dmActionRecover})
		return out
	}
	if s.send != nil {
		out = append(out, dmAction{kind: dmActionReceive})
		return out
	}
	if s.outcomePending != nil {
		out = append(out, dmAction{kind: dmActionComplete}, dmAction{kind: dmActionFail}, dmAction{kind: dmActionInterrupt})
		return out
	}
	if id, ok := dmPendingID(s.machine.snapshot()); ok {
		out = append(out, dmAction{kind: dmActionClaim, id: id})
	} else if id, ok := dmQueuedID(s.machine.snapshot()); ok {
		out = append(out, dmAction{kind: dmActionStart, id: id})
	}
	return out
}

func (m *dmRelayModel) NextState(old dmState, action dmAction) (dmState, bool) {
	t := m.t
	s := old.Clone()
	switch action.kind {
	case dmActionLivelock:
	case dmActionReply:
		s.replies[action.n] = 2
	case dmActionLoseReply:
		s.replies[action.n] = 1
		s.drops--
	case dmActionResend:
		id, command := "prompt", dmPrompt()
		if action.n != 0 {
			id, command = "close", dmClose()
		}
		effects := DispatchStep(&s.machine, DispatchEventSubmit{CommandID: id, Command: command})
		duplicate, ok := effects[len(effects)-1].(DispatchEffectReply)
		if !ok || duplicate.Err != nil {
			s.replyValid = false
		} else if result, ok := duplicate.Result.(SubmitResultDuplicate); !ok || result.Ordinal != uint64(action.n+1) {
			s.replyValid = false
		}
		effects = DispatchStep(&s.machine, DispatchEventSubmit{CommandID: id, Command: RelayCommandCancel{}})
		conflict, ok := effects[len(effects)-1].(DispatchEffectReply)
		if !ok || conflict.Err != nil {
			s.replyValid = false
		} else if _, ok := conflict.Result.(SubmitResultConflict); !ok {
			s.replyValid = false
		}
		s.replies[action.n] = 2
		s.lostThenResent = true
	case dmActionSetHold:
		s.holds--
		s.holdSeen = true
		s.durable = s.machine.snapshot().Clone()
		s.durable.InPlaceMoveHold = &InPlaceMoveHold{
			OperationID:               "move",
			CapturedPendingCommandIDs: []string{},
		}
		s.machine = NewDispatchMachine(s.durable.Clone())
	case dmActionClearHold:
		s.durable = s.machine.snapshot().Clone()
		s.durable.InPlaceMoveHold = nil
		s.machine = NewDispatchMachine(s.durable.Clone())
	case dmActionStart:
		id := action.id
		if id != "close" {
			s.claimedUnderHold = s.claimedUnderHold || s.durable.InPlaceMoveHold != nil
		}
		next := s.machine.snapshot().Clone()
		dmApply(t, &next, RelayObservationCommandStarted{CommandID: id, StartedAtMs: 0})
		s.durable = next.Clone()
		s.machine = NewDispatchMachine(next)
	case dmActionClaim:
		id := action.id
		dispatch := s.machine.snapshot().Dispatches[id]
		if RelayCommandIsQueueEntry(dispatch.Command) {
			s.claimedUnderHold = s.claimedUnderHold || s.machine.snapshot().InPlaceMoveHold != nil
		}
		claim := ClaimedRelayCommand{
			CommandID:       id,
			AcceptedOrdinal: s.machine.snapshot().HandledCommands[id].AcceptedOrdinal,
			Command:         dispatch.Command,
		}
		effects := DispatchStep(&s.machine, DispatchEventClaimReady{Claims: []ClaimedRelayCommand{claim}})
		persist, ok := effects[len(effects)-1].(DispatchEffectPersist)
		if !ok {
			panic("claim must persist")
		}
		s.write = &dmWrite{kind: dmWriteClaim, snapshot: *persist.Snapshot, id: id}
	case dmActionCommit, dmActionFailBefore, dmActionFailAfter:
		success := action.kind == dmActionCommit
		wrote := success || action.kind == dmActionFailAfter
		recoveryFailed := s.recovery && !success
		if !success {
			s.failures--
		}
		write := *s.write
		s.write = nil
		switch write.kind {
		case dmWriteClaim:
			snapshot := write.snapshot
			if wrote {
				if m.mutant == dmMutantNative && write.id != "close" {
					snapshot.RecordNativeUse(NativeSessionUseUnused)
				}
				s.durable = snapshot
			}
			effects := DispatchStep(&s.machine, DispatchEventCommitted{Success: success})
			s.machine = NewDispatchMachine(s.durable.Clone())
			sends := false
			for _, effect := range effects {
				if _, ok := effect.(DispatchEffectSendToHarness); ok {
					sends = true
				}
			}
			if success && sends {
				s.send = ptrTo(write.id)
			}
		case dmWriteJournal:
			snapshot := write.snapshot
			if wrote {
				if m.mutant == dmMutantPreservedQueue && write.id == "close" && snapshot.Execution == RelayExecutionStateClosed {
					delete(snapshot.Dispatches, "prompt")
					delete(snapshot.HandledCommands, "prompt")
					snapshot.QueuedPrompts = slices.DeleteFunc(snapshot.QueuedPrompts, func(p QueuedRelayPrompt) bool {
						return p.CommandID == "prompt"
					})
				}
				s.durable = snapshot.Clone()
			}
			var result DispatchEventJournalCommitted
			if success {
				result.Durable = ptrTo(snapshot.Clone())
			}
			DispatchStep(&s.machine, result)
			if success {
				if handled, ok := snapshot.HandledCommands[write.id]; ok && handled.Outcome != nil {
					s.completed = true
				}
				s.outcomePending = nil
				if s.recovery {
					inFlight := false
					for _, dispatch := range snapshot.Dispatches {
						if dispatch.State == RelayDispatchStateInFlight {
							inFlight = true
						}
					}
					if !inFlight {
						s.recovery = false
					}
				}
			}
		case dmWriteCloseRecovery:
			snapshot := write.snapshot
			if wrote {
				s.durable = snapshot.Clone()
			}
			if success {
				s.machine = NewDispatchMachine(snapshot)
				s.recovery = false
			}
		}
		if !success {
			// Recovery errors escape open_with_harness before the worker
			// publishes its socket. Coordinator errors stop the live worker,
			// except after it has become Closed.
			machine, _ := DispatchRecover(DispatchSnapshotOwned(s.durable.Clone()))
			s.machine = machine
			s.send = nil
			s.outcomePending = nil
			s.recovery = recoveryFailed || s.durable.Execution != RelayExecutionStateClosed
		}
	case dmActionReceive:
		id := *s.send
		s.send = nil
		command := s.machine.snapshot().Dispatches[id].Command
		var rendered []acpschema.ContentBlock
		if blocks, ok := RelayCommandPromptBlocksForCommand(command, id); ok {
			rendered = slices.Clone(blocks)
		}
		if m.mutant == dmMutantRender && IsRestartContinuation(id) {
			blocks, _ := RelayCommandPromptBlocks(command)
			rendered = append(rendered, blocks...)
		}
		for _, block := range rendered {
			if block.Kind == acpschema.ContentBlockKindText && block.Text != nil && block.Text.Text == "original" {
				s.originalInputCount++
				break
			}
		}
		var continuedFrom *string
		if IsRestartContinuation(id) {
			continuedFrom = ptrTo("prompt")
		}
		s.received = append(s.received, dmReceipt{CommandID: id, ContinuedFrom: continuedFrom, Rendered: rendered})
		s.outcomePending = ptrTo(id)
	case dmActionComplete, dmActionFail, dmActionInterrupt:
		id := *s.outcomePending
		var observation RelayObservation
		switch action.kind {
		case dmActionComplete:
			effects := DispatchStep(&s.machine, DispatchEventValidateCompletion{CommandID: id})
			if validation, ok := effects[len(effects)-1].(DispatchEffectCompletionValidation); !ok || validation.Err != nil {
				s.outcomePending = nil
				return s, true
			}
			var outcome RelayCommandOutcome = RelayCommandOutcomePrompt{StopReason: "end_turn"}
			if id == "close" {
				outcome = RelayCommandOutcomeClosed{}
			}
			effects = DispatchStep(&s.machine, DispatchEventComplete{CommandID: id, Outcome: outcome})
			decision, ok := effects[len(effects)-1].(DispatchEffectOutcome)
			if !ok || decision.Err != nil {
				panic("completion decision")
			}
			observation = decision.Observation
		case dmActionFail:
			effects := DispatchStep(&s.machine, DispatchEventReject{CommandID: id, Reason: OutcomeReasonCommandFailed, Message: "failed"})
			decision, ok := effects[len(effects)-1].(DispatchEffectOutcome)
			if !ok || decision.Err != nil {
				panic("rejection decision")
			}
			observation = decision.Observation
		case dmActionInterrupt:
			effects := DispatchStep(&s.machine, DispatchEventInterrupt{CommandID: id, Reason: OutcomeReasonRuntimeStopped, Message: "interrupted"})
			interrupted, ok := effects[len(effects)-1].(DispatchEffectInterrupted)
			if !ok || interrupted.Err != nil {
				panic("interruption decision")
			}
			record, ok := interrupted.Decision.(InterruptDecisionRecord)
			if !ok {
				panic("interruption decision")
			}
			observation = record.Observation
		case dmActionStart, dmActionClaim, dmActionCommit, dmActionFailBefore, dmActionFailAfter,
			dmActionReceive, dmActionCrash, dmActionRecover, dmActionReply, dmActionLoseReply,
			dmActionResend, dmActionSetHold, dmActionClearHold, dmActionLivelock:
			panic("unreachable")
		}
		m.stageJournal(&s, id, observation)
	case dmActionCrash:
		s.crashes--
		for _, dispatch := range s.durable.Dispatches {
			if dispatch.State == RelayDispatchStateInFlight {
				s.crashedInflight = true
			}
		}
		s.crashedBeforeReceipt = s.crashedBeforeReceipt || (s.crashedInflight && len(s.received) == 0)
		machine, _ := DispatchRecover(DispatchSnapshotOwned(s.durable.Clone()))
		s.machine = machine
		s.write = nil
		s.send = nil
		s.outcomePending = nil
		s.recovery = true
	case dmActionRecover:
		machine, effects := DispatchRecover(DispatchSnapshotOwned(s.durable.Clone()))
		list, ok := effects[len(effects)-1].(DispatchEffectRecoveryCommands)
		if !ok {
			panic("recovery list")
		}
		if len(list.CommandIDs) == 0 {
			s.machine = machine
			s.recovery = false
			return s, true
		}
		id := list.CommandIDs[0]
		recovered := DispatchStep(&machine, DispatchEventRecoverCommand{CommandID: id})
		disposition, ok := recovered[len(recovered)-1].(DispatchEffectRecoveryCommand)
		if !ok {
			panic("recovery decision")
		}
		s.machine = machine
		if disposition.Command == RecoveryCommandRetryClose || m.mutant == dmMutantSameID {
			next := s.durable.Clone()
			dispatch := next.Dispatches[id]
			dispatch.State = RelayDispatchStatePending
			next.Dispatches[id] = dispatch
			s.write = &dmWrite{kind: dmWriteCloseRecovery, snapshot: next}
		} else {
			effects := DispatchStep(&s.machine, DispatchEventInterrupt{CommandID: id, Reason: OutcomeReasonWorkerRestarted, Message: "worker restarted"})
			interrupted, ok := effects[len(effects)-1].(DispatchEffectInterrupted)
			if !ok || interrupted.Err != nil {
				panic("recovery interruption")
			}
			record, ok := interrupted.Decision.(InterruptDecisionRecord)
			if !ok {
				panic("recovery interruption")
			}
			m.stageJournal(&s, id, record.Observation)
		}
	}
	return s, true
}

func (m *dmRelayModel) system() *modelcheck.System[dmState] {
	sys := modelcheck.New(m.InitStates()...).Actor(m)
	sys.Invariant("original_input_rendered_once", dmInvariant(func(s dmState) bool {
		return s.originalInputCount <= 1
	}))
	sys.Invariant("never_sent_twice", dmInvariant(func(s dmState) bool {
		for _, receipt := range s.received {
			if receipt.CommandID == "close" {
				continue
			}
			count := 0
			for _, other := range s.received {
				if other.CommandID == receipt.CommandID {
					count++
				}
			}
			if count > 1 {
				return false
			}
		}
		return true
	}))
	sys.Invariant("send_implies_native_use_recorded", dmInvariant(func(s dmState) bool {
		for _, receipt := range s.received {
			if dmOriginal(receipt.CommandID) == "prompt" {
				return s.durable.NativeUseEvidence != nil && s.durable.NativeUseEvidence.Usage != NativeSessionUseUnused
			}
		}
		return true
	}))
	sys.Invariant("journal_frontier", dmInvariant(func(s dmState) bool {
		return s.machine.committed == nil || s.machine.snapshot().LatestOrdinal == s.durable.LatestOrdinal
	}))
	sys.Invariant("same_id_same_result", dmInvariant(func(s dmState) bool { return s.replyValid }))
	sys.Invariant("no_claim_under_hold", dmInvariant(func(s dmState) bool { return !s.claimedUnderHold }))
	sys.Invariant("terminal_commands_settled", dmInvariant(func(s dmState) bool {
		if len(m.Actions(s)) != 0 {
			return true
		}
		ids := []string{"prompt"}
		if s.withClose {
			ids = append(ids, "close")
		}
		for _, id := range slices.Sorted(mapKeys(s.machine.snapshot().HandledCommands)) {
			if !slices.Contains(ids, id) {
				ids = append(ids, id)
			}
		}
		for _, id := range ids {
			if handled, ok := s.durable.HandledCommands[id]; ok && handled.TerminalOrdinal != nil {
				continue
			}
			dispatch, ok := s.durable.Dispatches[id]
			if s.durable.Execution == RelayExecutionStateClosed && ok && dispatch.State == RelayDispatchStateQueued &&
				slices.ContainsFunc(s.durable.QueuedPrompts, func(p QueuedRelayPrompt) bool { return p.CommandID == id }) {
				continue
			}
			return false
		}
		return true
	}))
	sys.Reachable("command_completed", func(s dmState) bool { return s.completed })
	sys.Reachable("closed_with_preserved_queue", func(s dmState) bool {
		dispatch, ok := s.durable.Dispatches["prompt"]
		return s.durable.Execution == RelayExecutionStateClosed &&
			ok && dispatch.State == RelayDispatchStateQueued &&
			slices.ContainsFunc(s.durable.QueuedPrompts, func(p QueuedRelayPrompt) bool { return p.CommandID == "prompt" })
	})
	sys.Reachable("terminal_reached", func(s dmState) bool {
		return len(m.Actions(s)) == 0
	})
	if m.crashes > 0 {
		sys.Reachable("crash_with_inflight", func(s dmState) bool { return s.crashedInflight })
	}
	if m.crashes > 0 {
		sys.Reachable("crash_after_claim_before_receipt", func(s dmState) bool { return s.crashedBeforeReceipt })
	}
	if m.drops > 0 {
		sys.Reachable("resend_after_lost_reply", func(s dmState) bool { return s.lostThenResent })
	}
	if m.holds > 0 {
		sys.Reachable("move_hold_reached", func(s dmState) bool { return s.holdSeen })
	}
	return sys
}

func (m *dmRelayModel) Name() string { return "dispatch" }
func (m *dmRelayModel) Moves(s dmState) iter.Seq2[string, dmState] {
	return func(yield func(string, dmState) bool) {
		for _, action := range m.Actions(s) {
			next, ok := m.NextState(s, action)
			if ok && !yield(fmt.Sprintf("step %v", action), next) {
				return
			}
		}
	}
}

func dmModel(t *testing.T, mutant dmMutant) *dmRelayModel {
	return &dmRelayModel{t: t, mutant: mutant, crashes: 1, failures: 0, drops: 1, holds: 0}
}

func TestAcceptedRelayCommandsAreSafeAndSettle(t *testing.T) {
	t.Parallel()
	model := dmModel(t, dmMutantNone)
	dmCheck(t, model.system().Acyclic("settles"), model.witnesses()...)
}

func TestQueuedCommandsRespectMoveHold(t *testing.T) {
	t.Parallel()
	model := dmModel(t, dmMutantNone)
	model.crashes = 0
	model.drops = 0
	model.holds = 1
	dmCheck(t, model.system().Acyclic("settles"), model.witnesses()...)
}

// Rust: #[ignore = "deeper fault configuration; run with --ignored"]. It runs
// when MJ_RUN_IGNORED_TESTS=1 asks for it, as `cargo test -- --ignored` does.
func TestAcceptedRelayCommandsSettleWithCommitFailures(t *testing.T) {
	t.Parallel()
	if os.Getenv("MJ_RUN_IGNORED_TESTS") != "1" {
		t.Skip("deeper fault configuration; run with MJ_RUN_IGNORED_TESTS=1, as Rust's --ignored")
	}
	model := dmModel(t, dmMutantNone)
	model.failures = 1
	model.holds = 1
	dmCheck(t, model.system().Acyclic("settles"), model.witnesses()...)
}

func TestHistoricalAndPreservedQueueMutantsAreCaught(t *testing.T) {
	t.Parallel()
	for _, mutant := range []struct {
		mutant   dmMutant
		name     string
		property string
	}{
		{dmMutantNative, "Native", "send_implies_native_use_recorded"},
		{dmMutantRender, "Render", "original_input_rendered_once"},
		{dmMutantSameID, "SameId", "never_sent_twice"},
		{dmMutantPreservedQueue, "PreservedQueue", "terminal_commands_settled"},
	} {
		model := dmModel(t, mutant.mutant)
		model.drops = 0
		model.holds = 0
		if mutant.mutant == dmMutantNative || mutant.mutant == dmMutantPreservedQueue {
			model.crashes = 0
		}
		dmMutantCheck(t, model.system(), mutant.property)
	}
}

func TestLivelockMutantIsCaught(t *testing.T) {
	t.Parallel()
	model := dmModel(t, dmMutantLivelock)
	model.crashes = 0
	model.drops = 0
	model.holds = 0
	res := model.system().Acyclic("livelock").Explore(modelcheck.Options{})
	if res.Truncated {
		t.Fatal("livelock exploration truncated")
	}
	report, found := res.Violation("livelock")
	if !found {
		t.Fatal("livelock must be caught")
	}
	t.Log(modelcheck.FormatViolation(report))
}

func mapKeys[K comparable, V any](m map[K]V) func(func(K) bool) {
	return func(yield func(K) bool) {
		for key := range m {
			if !yield(key) {
				return
			}
		}
	}
}

func dmLines(values []any) string {
	var out strings.Builder
	for _, value := range values {
		out.WriteString(dmJSON(value))
		out.WriteByte('\n')
	}
	return out.String()
}

func dmInvariant[S any](ok func(S) bool) func(S) error {
	return func(s S) error {
		if !ok(s) {
			return fmt.Errorf("invariant failed")
		}
		return nil
	}
}
func dmCheck[S modelcheck.State[S]](t *testing.T, sys *modelcheck.System[S], witnesses ...string) {
	t.Helper()
	res := sys.Explore(modelcheck.Options{})
	if res.Truncated {
		t.Error("exploration truncated")
	}
	for _, v := range res.Violations {
		t.Error(modelcheck.FormatViolation(v))
	}
	for _, name := range witnesses {
		if _, ok := res.Witness(name); !ok {
			t.Errorf("missing witness %s", name)
		}
	}
}
func dmMutantCheck[S modelcheck.State[S]](t *testing.T, sys *modelcheck.System[S], name string) {
	t.Helper()
	res := sys.Explore(modelcheck.Options{StopOnProperty: name})
	v, ok := res.Violation(name)
	if !ok {
		t.Fatalf("mutant did not violate %s (truncated=%v)", name, res.Truncated)
	}
	t.Log(modelcheck.FormatViolation(v))
}

func (m *dmRelayModel) witnesses() []string {
	names := []string{"command_completed", "closed_with_preserved_queue", "terminal_reached"}
	if m.crashes > 0 {
		names = append(names, "crash_with_inflight", "crash_after_claim_before_receipt")
	}
	if m.drops > 0 {
		names = append(names, "resend_after_lost_reply")
	}
	if m.holds > 0 {
		names = append(names, "move_hold_reached")
	}
	return names
}

// Receipts contain ACP union pointers as well as slices.
func dmCloneBlocks(blocks []acpschema.ContentBlock) []acpschema.ContentBlock {
	if blocks == nil {
		return nil
	}
	data, err := json.Marshal(blocks)
	if err != nil {
		panic(err)
	}
	var result []acpschema.ContentBlock
	if err := json.Unmarshal(data, &result); err != nil {
		panic(err)
	}
	return result
}

// Exercise the promotion boundary independently of R1's journal faults.
// A hold can arrive before or after ordinary input and a restart. Put the
// restart behind that input so selecting the FIFO head blindly is visible.
type dmPromotionState struct {
	ordinary bool
	restart  bool
	hold     string
}

func (s dmPromotionState) Clone() dmPromotionState { return s }
func (s dmPromotionState) Key() string {
	return dmLines([]any{s.ordinary, s.restart, s.hold})
}

var dmPromotionHolds = []string{
	"parked-move", "live-baseline", "in-place-move", "plan", "checkpoint-only",
	"no-acp", "active-prompt", "harness-turn", "cancelling", "pending-cancel",
	"configuration", "steering", "active-checkpoint", "queued-checkpoint",
	"closing", "closed", "pending-close",
}

type dmPromotionModel struct{ mutant string }

func (dmPromotionModel) Name() string { return "promotion" }
func (dmPromotionModel) Moves(s dmPromotionState) iter.Seq2[string, dmPromotionState] {
	return func(yield func(string, dmPromotionState) bool) {
		if !s.ordinary && !yield("queue prompt", dmPromotionState{ordinary: true, hold: s.hold}) {
			return
		}
		if s.ordinary && !s.restart && !yield("queue restart", dmPromotionState{ordinary: true, restart: true, hold: s.hold}) {
			return
		}
		if s.hold == "" {
			for _, hold := range dmPromotionHolds {
				s.hold = hold
				if !yield("hold "+hold, s) {
					return
				}
			}
		}
	}
}

func (m dmPromotionModel) check(s dmPromotionState) error {
	snapshot := NewRelaySnapshot("promotion")
	restart := RestartContinuationID("original")
	if s.ordinary {
		dmAdd(&snapshot, "prompt", dmPrompt(), 1)
	}
	if s.restart && m.mutant != "head-only" {
		dmAdd(&snapshot, restart, dmPrompt(), 2)
	}
	event := DispatchEventPromoteQueued{AcpReady: true}
	hold := s.hold
	if m.mutant == hold {
		hold = ""
	}
	switch hold {
	case "parked-move":
		event.StartupPrefix = true
	case "live-baseline":
		event.LiveBaseline = true
	case "in-place-move":
		snapshot.InPlaceMoveHold = &InPlaceMoveHold{OperationID: "move"}
	case "plan":
		snapshot.Config = map[string]string{PlanRecoveryID: string(AskPlan)}
	case "checkpoint-only":
		event.CheckpointOnly = true
	case "no-acp":
		event.AcpReady = false
	case "active-prompt":
		snapshot.ActivePrompt = &ActiveRelayPrompt{CommandID: "active"}
	case "harness-turn":
		snapshot.HarnessTurn = &StoredHarnessTurn{}
	case "cancelling":
		snapshot.CancellingPromptID = ptrTo("active")
	case "pending-cancel":
		snapshot.Dispatches["cancel"] = RelayDispatchRecord{Command: RelayCommandCancelTurn{}, State: RelayDispatchStateInFlight}
	case "configuration":
		snapshot.Dispatches["config"] = RelayDispatchRecord{Command: RelayCommandSetConfig{}, State: RelayDispatchStatePending}
	case "steering":
		snapshot.Steering = &SteeringOperation{Status: SteeringStatusUnconfirmed, QueuedPromptID: "prompt"}
	case "active-checkpoint":
		snapshot.CheckpointBarrier = ptrTo("checkpoint")
	case "queued-checkpoint":
		dmAdd(&snapshot, "checkpoint", RelayCommandBeginCheckpoint{}, 3)
		if m.mutant == "seal-on-queue" {
			snapshot.CheckpointBarrier = ptrTo("checkpoint")
		}
	case "closing":
		snapshot.Execution = RelayExecutionStateClosing
	case "closed":
		snapshot.Execution = RelayExecutionStateClosed
	case "pending-close":
		dmAdd(&snapshot, "close", dmClose(), 3)
	}
	// Only an unsealed checkpoint and a steering hold admit recovery.
	// Ordinary input and mailbox consideration do not require a ready ACP.
	want := "held"
	switch {
	case s.restart && (s.hold == "" || s.hold == "queued-checkpoint" || s.hold == "steering"):
		want = restart
	case !s.restart && (s.hold == "" || s.hold == "no-acp"):
		want = "mailbox"
		if s.ordinary {
			want = "prompt"
		}
	}
	got := "held"
	if effect := dsStep(&snapshot, event); effect != nil {
		got = "mailbox"
		if id := effect.(DispatchEffectQueuePromotion).CommandID; id != nil {
			got = *id
		}
	}
	if got != want {
		return fmt.Errorf("promotion was %q, want %q", got, want)
	}
	return nil
}

func (m dmPromotionModel) system() *modelcheck.System[dmPromotionState] {
	return modelcheck.New(dmPromotionState{}).Actor(m).Invariant("fifo_promotion", m.check)
}

func TestFIFOPromotionRespectsHoldsAndRecoveryPriority(t *testing.T) {
	t.Parallel()
	sys := dmPromotionModel{}.system().Acyclic("settles")
	sys.Reachable("recovery_behind_checkpoint", func(s dmPromotionState) bool {
		return s.restart && s.hold == "queued-checkpoint"
	})
	dmCheck(t, sys, "recovery_behind_checkpoint")
}

func TestFIFOPromotionMutantsAreCaught(t *testing.T) {
	t.Parallel()
	for _, mutant := range slices.Concat(dmPromotionHolds, []string{"head-only", "seal-on-queue"}) {
		t.Run(mutant, func(t *testing.T) {
			t.Parallel()
			dmMutantCheck(t, dmPromotionModel{mutant: mutant}.system(), "fifo_promotion")
		})
	}
}

// Probe each dispatch state with a mixed batch. Restart can race promotion
// of the queued continuation or acceptance of the capacity retry target.
type dmRestartState struct {
	state            RelayDispatchState
	target           string
	active, accepted bool
}

func (s dmRestartState) Clone() dmRestartState { return s }
func (s dmRestartState) Key() string           { return dmLines([]any{s.state, s.target, s.active, s.accepted}) }

type dmRestartModel struct{ mutant string }

func (dmRestartModel) Name() string { return "restart" }
func (dmRestartModel) Moves(s dmRestartState) iter.Seq2[string, dmRestartState] {
	return func(yield func(string, dmRestartState) bool) {
		if s.target == "" {
			for _, target := range []string{"ordinary", "restart"} {
				if !yield("cancel "+target, dmRestartState{s.state, target, s.active, s.accepted}) {
					return
				}
			}
		}
		if !s.active && !yield("promote continuation", dmRestartState{s.state, s.target, true, s.accepted}) {
			return
		}
		if !s.accepted && !yield("accept capacity retry", dmRestartState{s.state, s.target, s.active, true}) {
			return
		}
		switch s.state {
		case RelayDispatchStateCompleted, RelayDispatchStateRejected, RelayDispatchStateInterrupted:
			return
		case RelayDispatchStateQueued:
			yield("start", dmRestartState{RelayDispatchStatePending, s.target, s.active, s.accepted})
		case RelayDispatchStatePending:
			yield("claim", dmRestartState{RelayDispatchStateInFlight, s.target, s.active, s.accepted})
		case RelayDispatchStateInFlight:
			for _, end := range []RelayDispatchState{RelayDispatchStateCompleted, RelayDispatchStateRejected, RelayDispatchStateInterrupted} {
				if !yield(string(end), dmRestartState{end, s.target, s.active, s.accepted}) {
					return
				}
			}
		}
	}
}

func (m dmRestartModel) check(s dmRestartState) error {
	snapshot := NewRelaySnapshot("restart")
	restart := RestartContinuationID("original")
	switch s.target {
	case "restart":
		snapshot.CancellingPromptID = &restart
	case "ordinary":
		snapshot.CancellingPromptID = ptrTo("ordinary")
	}
	if (s.target == "" && m.mutant == "absent-target") || (s.target == "ordinary" && m.mutant == "ordinary-target") {
		snapshot.CancellingPromptID = &restart
	}
	if s.active && m.mutant != "active" {
		snapshot.ActivePrompt = &ActiveRelayPrompt{CommandID: restart}
	}
	if s.accepted && m.mutant != "accepted" {
		snapshot.HandledCommands["retry"] = HandledRelayCommand{AcceptedOrdinal: 1}
	}
	// Hide one command's special treatment, leaving its receipt intact.
	add := func(id string, cmd RelayCommand, ordinal uint64) {
		if m.mutant == id {
			cmd = dmPrompt()
		}
		snapshot.Dispatches[id] = RelayDispatchRecord{Command: cmd, State: s.state}
		snapshot.HandledCommands[id] = HandledRelayCommand{AcceptedOrdinal: ordinal}
	}
	add("local", RelayCommandClearQueuedPrompts{}, 2)
	add("cancel-turn", RelayCommandCancelTurn{}, 3)
	add("exact", RelayCommandCancelTurnTarget{Target: TurnInterruptTargetQueuedRestart{CommandID: restart}}, 4)
	add("capacity", RelayCommandCancelTurnTarget{Target: TurnInterruptTargetCapacityRetry{CommandID: "retry"}}, 5)
	add("quota", RelayCommandCancelTurnTarget{Target: TurnInterruptTargetQuotaRecovery{}}, 6)
	stale := RestartContinuationID("previous")
	if m.mutant == "stale" {
		stale = restart
	}
	add("stale-target", RelayCommandCancelTurnTarget{Target: TurnInterruptTargetQueuedRestart{CommandID: stale}}, 7)
	add("checkpoint", RelayCommandBeginCheckpoint{}, 7)
	add("park", RelayCommandParkQuestion{}, 8)
	add("retired", RelayCommandCancel{}, 9)
	add("shell", RelayCommandRunUserShell{Command: "printf once"}, 10)
	add("close", dmClose(), 10)
	add("prompt", dmPrompt(), 11)
	add("missing", dmPrompt(), 12)
	if m.mutant != "missing-receipt" {
		delete(snapshot.HandledCommands, "missing")
	}
	if m.mutant == "order" {
		snapshot.HandledCommands["park"] = HandledRelayCommand{AcceptedOrdinal: 12}
	}
	if m.mutant == "terminal" && s.state == RelayDispatchStateCompleted {
		snapshot.Dispatches["prompt"] = RelayDispatchRecord{Command: dmPrompt(), State: RelayDispatchStateInFlight}
	}

	var local, barriers, interrupted []string
	switch s.state {
	case RelayDispatchStateCompleted, RelayDispatchStateRejected, RelayDispatchStateInterrupted:
		// Settled commands stay out of every batch.
	case RelayDispatchStateQueued, RelayDispatchStatePending, RelayDispatchStateInFlight:
		local = append(local, "local")
		if s.target == "restart" && !s.active {
			local = append(local, "cancel-turn", "exact")
		}
		if !s.accepted {
			local = append(local, "capacity")
		}
		local = append(local, "quota")
		barriers = []string{"checkpoint"}
		interrupted = []string{"park", "retired"}
		if s.state == RelayDispatchStateInFlight {
			interrupted = []string{"stale-target", "park", "retired", "close", "shell", "prompt"}
			if s.accepted {
				interrupted = append([]string{"capacity"}, interrupted...)
			}
			if s.target != "restart" || s.active {
				interrupted = append([]string{"cancel-turn", "exact"}, interrupted...)
			}
		}
	}
	// Abstract journal settlement between phases. Worker tests reopen
	// the real journal to exercise the writes and their side effects.
	finish := func(ids []string) {
		for _, id := range ids {
			dispatch := snapshot.Dispatches[id]
			dispatch.State = RelayDispatchStateCompleted
			snapshot.Dispatches[id] = dispatch
		}
	}
	if got := snapshot.RecoverRelayLocalIDs(); !slices.Equal(got, local) {
		return fmt.Errorf("local IDs %v, want %v", got, local)
	}
	finish(local)
	if got := snapshot.OwnerlessCheckpointIDs(); !slices.Equal(got, barriers) {
		return fmt.Errorf("ownerless IDs %v, want %v", got, barriers)
	}
	finish(barriers)
	machine, effects := DispatchRecover(DispatchSnapshotBorrowed(&snapshot))
	ids := dsLast(effects).(DispatchEffectRecoveryCommands).CommandIDs
	if !slices.Equal(ids, interrupted) {
		return fmt.Errorf("remaining IDs %v, want %v", ids, interrupted)
	}
	// Change the live command after selection to isolate per-ID decisions.
	if m.mutant == "retired-wording" {
		snapshot.Dispatches["retired"] = RelayDispatchRecord{Command: dmPrompt(), State: s.state}
	}
	if m.mutant == "retry-prompt" {
		snapshot.Dispatches["prompt"] = RelayDispatchRecord{Command: dmClose(), State: s.state}
	}
	for _, id := range ids {
		effect := dsLast(DispatchStep(&machine, DispatchEventRecoverCommand{CommandID: id})).(DispatchEffectRecoveryCommand)
		want := RecoveryCommandOther
		switch id {
		case "retired":
			want = RecoveryCommandRetiredCancel
		case "close":
			want = RecoveryCommandRetryClose
		case "shell":
			want = RecoveryCommandInterruptedShell
			result := effect.Shell.Result
			if result.Command != "printf once" || result.Status != UserShellStatusInterrupted || result.Error == nil || *result.Error == "" {
				return fmt.Errorf("interrupted shell result %+v", result)
			}
		}
		if effect.Command != want {
			return fmt.Errorf("%s disposition %v, want %v", id, effect.Command, want)
		}
	}
	return nil
}

func (m dmRestartModel) system() *modelcheck.System[dmRestartState] {
	return modelcheck.New(dmRestartState{state: RelayDispatchStateQueued}).Actor(m).Invariant("restart_disposition", m.check)
}

func TestRestartDispositionsFollowDurableState(t *testing.T) {
	t.Parallel()
	sys := dmRestartModel{}.system().Acyclic("settles")
	sys.Reachable("claimed_after_both_promotions", func(s dmRestartState) bool {
		return s.state == RelayDispatchStateInFlight && s.target == "restart" && s.active && s.accepted
	})
	dmCheck(t, sys, "claimed_after_both_promotions")
}

func TestRestartDispositionMutantsAreCaught(t *testing.T) {
	t.Parallel()
	for _, mutant := range []string{
		"local", "cancel-turn", "exact", "capacity", "quota", "active", "accepted", "stale",
		"absent-target", "ordinary-target",
		"checkpoint", "park", "retired", "retired-wording", "close", "shell", "retry-prompt",
		"missing-receipt", "order", "terminal",
	} {
		t.Run(mutant, func(t *testing.T) {
			t.Parallel()
			dmMutantCheck(t, dmRestartModel{mutant: mutant}.system(), "restart_disposition")
		})
	}
}

// The worker first journals a batch of starts and then selects pending
// claims. A runtime drain can advance the checkpoint cut before or after
// other work arrives. Each decision gets the full caller-supplied limit.
type dmClaimState struct {
	work string
	cut  uint64
	one  bool
}

func (s dmClaimState) Clone() dmClaimState { return s }
func (s dmClaimState) Key() string         { return dmLines([]any{s.work, s.cut, s.one}) }

var dmCheckpointHolds = []string{"prompt", "autonomous", "settling", "acp-pending", "acp-running", "shell-pending", "shell-running"}

type dmClaimModel struct{ mutant string }

func (dmClaimModel) Name() string { return "claims" }
func (dmClaimModel) Moves(s dmClaimState) iter.Seq2[string, dmClaimState] {
	return func(yield func(string, dmClaimState) bool) {
		if s.work == "" {
			for _, work := range slices.Concat(dmCheckpointHolds, []string{"installed", "controls", "harness-controls", "idle", "pending", "plan", "hook", "no-barrier"}) {
				if !yield(work, dmClaimState{work, s.cut, s.one}) {
					return
				}
			}
		}
		if !s.one && !yield("limit to one", dmClaimState{s.work, s.cut, true}) {
			return
		}
		switch s.cut {
		case 0:
			yield("drain to just before checkpoint", dmClaimState{s.work, 9, s.one})
		case 9:
			yield("drain through checkpoint", dmClaimState{s.work, 10, s.one})
		}
	}
}

func (m dmClaimModel) check(s dmClaimState) error {
	snapshot := NewRelaySnapshot("claims")
	add := func(id string, command RelayCommand, ordinal uint64, state RelayDispatchState) {
		snapshot.Dispatches[id] = RelayDispatchRecord{Command: command, State: state}
		snapshot.HandledCommands[id] = HandledRelayCommand{AcceptedOrdinal: ordinal}
	}
	const queued, pending = RelayDispatchStateQueued, RelayDispatchStatePending
	if s.work != "no-barrier" {
		add("later", RelayCommandBeginCheckpoint{}, 11, queued)
		add("z-tie", RelayCommandBeginCheckpoint{}, 10, queued)
		add("seal", RelayCommandBeginCheckpoint{}, 10, queued)
	}
	maximum := math.MaxInt
	if s.one {
		maximum = 1
	}
	var cut *uint64
	if s.cut != 0 {
		cut = &s.cut
	}
	start := DispatchEventSelectStarts{Maximum: maximum, MaxCheckpointOrdinal: cut}
	claim := DispatchEventSelectClaims{Maximum: maximum, MaxCheckpointOrdinal: cut, SteeringUsesAcp: true}
	var starts, claims []string
	switch s.work {
	case "":
		if s.cut == 10 {
			starts = []string{"seal"}
		}
	case "prompt":
		if m.mutant != s.work {
			snapshot.ActivePrompt = &ActiveRelayPrompt{CommandID: "active"}
		}
	case "autonomous":
		if m.mutant != s.work {
			snapshot.HarnessTurn = &StoredHarnessTurn{}
		}
	case "settling":
		if m.mutant != s.work {
			snapshot.Steering = &SteeringOperation{Status: SteeringStatusPending}
		}
	case "acp-pending", "acp-running", "shell-pending", "shell-running":
		// A missing receipt prevents selection but does not make a busy relay idle.
		if m.mutant != s.work {
			command := dmPrompt()
			if strings.HasPrefix(s.work, "shell") {
				command = RelayCommandRunUserShell{}
			}
			state := pending
			if strings.HasSuffix(s.work, "running") {
				state = RelayDispatchStateInFlight
			}
			snapshot.Dispatches["busy"] = RelayDispatchRecord{Command: command, State: state}
		}
	case "installed":
		add("seal", RelayCommandBeginCheckpoint{}, 10, pending)
		add("earlier", RelayCommandGoalControl{}, 2, pending)
		add("later-goal", RelayCommandGoalControl{}, 13, queued)
		if m.mutant != "installed" {
			snapshot.CheckpointBarrier = ptrTo("seal")
		}
		if s.cut == 10 {
			claims = []string{"seal"}
		}
	case "controls":
		snapshot.ActivePrompt = &ActiveRelayPrompt{CommandID: "active"}
		if m.mutant != "active-order" {
			snapshot.HandledCommands["active"] = HandledRelayCommand{AcceptedOrdinal: 3}
		}
		add("clear", RelayCommandClearContext{}, 1, queued)
		add("early", dmClose(), 2, queued)
		add("late", dmClose(), 4, queued)
		add("steer", RelayCommandSteer{}, 5, queued)
		add("for", RelayCommandCancelTurnFor{}, 6, queued)
		add("apply", RelayCommandApplyQueuedFor{}, 7, queued)
		add("equal", RelayCommandCancelTurnFor{}, 10, queued)
		add("after", RelayCommandCancelTurnFor{}, 11, queued)
		add("cancel", RelayCommandCancelTurn{}, 12, queued)
		add("exact", RelayCommandCancelTurnTarget{}, 13, queued)
		add("goal", RelayCommandGoalControl{}, 14, queued)
		starts = []string{"early", "steer", "for", "apply", "cancel", "exact", "goal"}
	case "harness-controls":
		if m.mutant != "prompt-only" {
			snapshot.HarnessTurn = &StoredHarnessTurn{}
		}
		add("clear", RelayCommandClearContext{}, 1, queued)
		add("cancel", RelayCommandCancelTurn{}, 12, queued)
		add("exact", RelayCommandCancelTurnTarget{}, 13, queued)
		starts = []string{"cancel", "exact"}
	case "idle":
		add("clear", RelayCommandClearContext{}, 5, queued)
		add("restore", RelayCommandRestoreExecutionMode{}, 1, queued)
		add("shell", RelayCommandRunUserShell{}, 2, queued)
		add("late", RelayCommandCancelTurn{}, 12, queued)
		add("goal", RelayCommandGoalControl{}, 13, queued)
		starts = []string{"clear", "goal"}
	case "no-barrier":
		// Missing receipts and the strict upper bound still apply without a barrier.
		add("unaccepted", RelayCommandGoalControl{}, 1, queued)
		if m.mutant != "receipt" {
			delete(snapshot.HandledCommands, "unaccepted")
		}
		add("clear", RelayCommandClearContext{}, 12, queued)
		add("last", dmClose(), math.MaxUint64, queued)
		starts = []string{"clear"}
	case "pending":
		// Older pending work competes with starts for the claim limit.
		add("old", RelayCommandGoalControl{}, 1, pending)
		add("z", RelayCommandGoalControl{}, 2, queued)
		add("a", RelayCommandGoalControl{}, 2, queued)
		starts = []string{"a", "z"}
		claims = []string{"old", "a", "z"}
	case "plan", "hook":
		add("steer", RelayCommandSteer{}, 1, pending)
		add("prompt", dmPrompt(), 2, pending)
		add("goal", RelayCommandGoalControl{}, 3, pending)
		if s.work == "plan" {
			if m.mutant != "plan" {
				snapshot.Config = map[string]string{PlanRecoveryID: string(AskPlan)}
			}
			claims = []string{"goal"}
		} else {
			claim.SteeringUsesAcp = m.mutant == "hook"
			claims = []string{"prompt", "goal"}
		}
	}
	if claims == nil {
		claims = starts
	}
	if s.one && len(starts) > 1 {
		starts = starts[:1]
	}
	if s.one && len(claims) > 1 {
		claims = claims[:1]
	}
	switch m.mutant {
	case "start-cut":
		start.MaxCheckpointOrdinal = ptrTo(uint64(10))
	case "claim-cut":
		claim.MaxCheckpointOrdinal = ptrTo(uint64(10))
	case "start-limit":
		start.Maximum = math.MaxInt
	case "claim-limit":
		claim.Maximum = math.MaxInt
	case "no-bypass", "no-exact":
		if s.work == "controls" {
			id := "cancel"
			if m.mutant == "no-exact" {
				id = "exact"
			}
			add(id, RelayCommandCancelTurnFor{}, snapshot.HandledCommands[id].AcceptedOrdinal, queued)
		}
	case "goal-waits":
		if s.work == "idle" {
			add("goal", dmClose(), 13, queued)
		}
	case "cross-checkpoint":
		if s.work == "controls" {
			add("after", RelayCommandCancelTurn{}, 11, queued)
		}
	case "no-clear-hold":
		if s.work == "controls" {
			add("clear", dmClose(), 1, queued)
		}
	case "tie-break":
		if s.work == "pending" {
			snapshot.HandledCommands["z"] = HandledRelayCommand{AcceptedOrdinal: 1}
		}
	}
	ids := dsStep(&snapshot, start).(DispatchEffectStartCommands).CommandIDs
	if !slices.Equal(ids, starts) {
		return fmt.Errorf("start %v, want %v", ids, starts)
	}
	for i, id := range ids {
		if m.mutant != "stale-snapshot" {
			if err := snapshot.ApplyCommandStarted(id, 0, 20+uint64(i)); err != nil {
				return err
			}
		}
	}
	got := dsStep(&snapshot, claim).(DispatchEffectClaimable).Claims
	var want []DispatchClaimable
	for _, id := range claims {
		want = append(want, DispatchClaimable{CommandID: id, Ordinal: snapshot.HandledCommands[id].AcceptedOrdinal})
	}
	if !slices.Equal(got, want) {
		return fmt.Errorf("claim %v, want %v", got, want)
	}
	return nil
}

func (m dmClaimModel) system() *modelcheck.System[dmClaimState] {
	return modelcheck.New(dmClaimState{}).Actor(m).Invariant("claim_order", m.check)
}

func TestQueuedStartsPrecedePendingClaimSelection(t *testing.T) {
	t.Parallel()
	sys := dmClaimModel{}.system().Acyclic("settles")
	sys.Reachable("limited_claim_at_cut", func(s dmClaimState) bool { return s.one && s.cut == 10 && s.work == "pending" })
	dmCheck(t, sys, "limited_claim_at_cut")
}

func TestClaimOrderMutantsAreCaught(t *testing.T) {
	t.Parallel()
	for _, mutant := range slices.Concat(dmCheckpointHolds, []string{
		"installed", "active-order", "plan", "hook", "start-cut", "claim-cut", "start-limit", "claim-limit",
		"no-bypass", "goal-waits", "no-exact", "cross-checkpoint", "no-clear-hold", "tie-break", "receipt", "stale-snapshot", "prompt-only",
	}) {
		t.Run(mutant, func(t *testing.T) {
			t.Parallel()
			dmMutantCheck(t, dmClaimModel{mutant: mutant}.system(), "claim_order")
		})
	}
}

// A prompt is running when a steer and a turn cancellation are claimed
// together. Sends leave the committed batch in order. Both replies can be
// outstanding, and either control can settle first. The ACP driver settles
// a pending steer before publishing the prompt's finish.
type dmBatchResult struct{ ID, Result string }

type dmBatchState struct {
	snapshot    RelaySnapshot
	claimed     bool
	sends       []ClaimedRelayCommand
	outstanding []dmBatchResult
	terminal    []dmBatchResult
	fault       string
}

func (s dmBatchState) Clone() dmBatchState {
	s.snapshot = s.snapshot.Clone()
	s.sends = DeepClone(s.sends)
	s.outstanding = slices.Clone(s.outstanding)
	s.terminal = slices.Clone(s.terminal)
	return s
}

func (s dmBatchState) Key() string {
	return dmLines([]any{&s.snapshot, s.claimed, s.sends, s.outstanding, s.terminal, s.fault})
}

type dmBatchModel struct {
	t        *testing.T
	mutant   string
	base     uint64
	accepted []ClaimedRelayCommand
	faults   bool
}

// Keep faults in the same search but out of the paths proving progress.
func (m dmBatchModel) Name() string {
	if m.faults {
		return "fault"
	}
	return "batch"
}

type dmBatchWrite struct {
	name string
	kind dmActionKind
}

func (m dmBatchModel) writes() []dmBatchWrite {
	if m.faults {
		return []dmBatchWrite{{"rollback", dmActionFailBefore}, {"lost-commit", dmActionFailAfter}}
	}
	return []dmBatchWrite{{"commit", dmActionCommit}}
}

func (m dmBatchModel) Moves(s dmBatchState) iter.Seq2[string, dmBatchState] {
	return func(yield func(string, dmBatchState) bool) {
		if s.fault != "" || len(s.terminal) == 3 {
			return
		}
		if !s.claimed {
			m.claim(s, yield)
			return
		}
		if m.faults && !yield("crash", m.restart(s.Clone(), "crash")) {
			return
		}
		if !m.faults && len(s.sends) > 0 && s.validPayload(s.sends[0]) {
			id := s.sends[0].CommandID
			results := []string{"cancelled"}
			if id == "steer" {
				results = []string{"applied", "returned", "unknown"}
			}
			for _, result := range results {
				next := s.Clone()
				next.sends = next.sends[1:]
				next.outstanding = append(next.outstanding, dmBatchResult{id, result})
				if !yield("receive "+id+" "+result, next) {
					return
				}
			}
		}
		for i, reply := range s.outstanding {
			if reply.ID == "active" && (len(s.terminal) < 2 || m.mutant == "stall") {
				continue
			}
			if !m.settle(s, i, yield) {
				return
			}
		}
	}
}

func (m dmBatchModel) claim(s dmBatchState, yield func(string, dmBatchState) bool) {
	selected := dsStep(&s.snapshot, DispatchEventSelectClaims{Maximum: 2, SteeringUsesAcp: true}).(DispatchEffectClaimable)
	var claims []ClaimedRelayCommand
	for _, c := range selected.Claims {
		claims = append(claims, s.snapshot.PrepareClaim(c, true))
	}
	machine := dsMachine(&s.snapshot)
	persist := dsLast(DispatchStep(&machine, DispatchEventClaimReady{Claims: claims})).(DispatchEffectPersist)
	for _, action := range m.writes() {
		next := s.Clone()
		next.claimed = action.kind != dmActionFailBefore
		if next.claimed {
			next.snapshot = persist.Snapshot.Clone()
		}
		pending := machine.DetachClaim()
		send, _ := dsLast(DispatchStep(&pending, DispatchEventCommitted{Success: action.kind == dmActionCommit})).(DispatchEffectSendToHarness)
		if action.kind != dmActionCommit {
			next = m.restart(next, action.name+" claim")
			if m.mutant == "send-on-error" {
				send.Claims = claims
			}
		}
		// Observe the actual send effect even when an error forced a
		// restart. Neither failed commit may release the batch.
		next.sends = slices.Clone(send.Claims)
		if action.kind == dmActionCommit {
			switch m.mutant {
			case "drop-send":
				next.sends = next.sends[:1]
			case "drop-steering-prompt":
				next.sends[0].SteeringPrompt = nil
			case "reverse":
				slices.Reverse(next.sends)
			case "duplicate":
				next.sends[1] = next.sends[0]
			}
		}
		if !yield(action.name+" claim", next) {
			return
		}
	}
}

// A reply is an input, not a prepared snapshot. Stage it against the
// latest durable image only when the single journal writer takes it.
func (m dmBatchModel) settle(s dmBatchState, i int, yield func(string, dmBatchState) bool) bool {
	reply := s.outstanding[i]
	var observation RelayObservation
	if reply.Result == "unknown" {
		interrupted := dsStep(&s.snapshot, DispatchEventInterrupt{CommandID: reply.ID, Reason: OutcomeReasonRuntimeFailure, Message: "unknown delivery"}).(DispatchEffectInterrupted)
		observation = interrupted.Decision.(InterruptDecisionRecord).Observation
	} else {
		var outcome RelayCommandOutcome
		switch reply.Result {
		case "applied":
			outcome = RelayCommandOutcomeSteered{QueuedCommandID: "prompt"}
		case "returned":
			outcome = RelayCommandOutcomeSteeringReturned{QueuedCommandID: "prompt"}
		case "cancelled":
			outcome = RelayCommandOutcomeCancelled{}
		case "finished":
			outcome = RelayCommandOutcomePrompt{StopReason: "cancelled"}
		}
		decision := dsStep(&s.snapshot, DispatchEventComplete{CommandID: reply.ID, Outcome: outcome}).(DispatchEffectOutcome)
		observation = decision.Observation
	}
	writer := dmRelayModel{t: m.t}
	staged := dmState{machine: dsMachine(&s.snapshot), durable: s.snapshot, failures: 1}
	writer.stageJournal(&staged, reply.ID, observation)
	for _, action := range m.writes() {
		written, _ := writer.NextState(staged, dmAction{kind: action.kind})
		next := s.Clone()
		next.snapshot = written.durable
		next.outstanding = slices.Delete(next.outstanding, i, i+1)
		if action.kind != dmActionFailBefore {
			next.terminal = append(next.terminal, reply)
		}
		switch m.mutant {
		case "forget-sibling":
			next.outstanding = nil
		case "forget-receipt":
			if action.kind == dmActionCommit {
				delete(next.snapshot.HandledCommands, reply.ID)
			}
		case "swap-commit":
			if action.kind == dmActionFailAfter {
				next.snapshot = s.snapshot.Clone()
			}
		}
		name := action.name + " " + reply.ID
		if action.kind != dmActionCommit {
			next = m.restart(next, name)
		}
		if !yield(name, next) {
			return false
		}
	}
	return true
}

// After one fault, stop at reopen before the next claim poll. The
// independent ledger expects an interruption for every still in-flight
// ID in acceptance order. A rolled-back claim leaves both controls pending.
func (m dmBatchModel) restart(s dmBatchState, fault string) dmBatchState {
	s.fault = fault
	s.sends = nil
	if m.mutant != "stale-reply" {
		s.outstanding = nil
	}
	for _, accepted := range m.accepted {
		id := accepted.CommandID
		if (id == "active" || s.claimed) && !slices.ContainsFunc(s.terminal, func(r dmBatchResult) bool { return r.ID == id }) {
			s.terminal = append(s.terminal, dmBatchResult{id, "restarted"})
		}
	}
	dsRecoverAll(m.t, &s.snapshot)
	if m.mutant == "release-hold" && dsSteeringHeld(&s.snapshot) {
		s.snapshot.Steering.Status = SteeringStatusResolved
	}
	return s
}

func (s dmBatchState) validPayload(send ClaimedRelayCommand) bool {
	if send.CommandID != "steer" {
		return send.SteeringPrompt == nil
	}
	prompt, ok := s.snapshot.Dispatches["prompt"].Command.(RelayCommandPrompt)
	return ok && send.SteeringPrompt != nil && send.SteeringPrompt.QueuedCommandID == "prompt" &&
		ValueEqual(send.SteeringPrompt.Prompt, prompt.Prompt)
}

func (m dmBatchModel) check(s dmBatchState) error {
	snapshot := &s.snapshot
	if snapshot.LatestOrdinal != m.base+uint64(len(s.terminal)) {
		return fmt.Errorf("frontier %d disagrees with ledger %v", snapshot.LatestOrdinal, s.terminal)
	}
	work := make(map[string]int)
	for i, send := range s.sends {
		if i > 0 && send.AcceptedOrdinal <= s.sends[i-1].AcceptedOrdinal {
			return fmt.Errorf("send order: %v", s.sends)
		}
		if send.AcceptedOrdinal != snapshot.HandledCommands[send.CommandID].AcceptedOrdinal || !RelayCommandsEqual(send.Command, snapshot.Dispatches[send.CommandID].Command) {
			return fmt.Errorf("wrong send identity: %v", send)
		}
		if !s.validPayload(send) {
			return fmt.Errorf("wrong steering payload for %s: %+v", send.CommandID, send.SteeringPrompt)
		}
		work[send.CommandID]++
	}
	for _, reply := range s.outstanding {
		work[reply.ID]++
	}
	status := SteeringStatusPending
	var consumedAt *uint64
	for _, accepted := range m.accepted {
		id := accepted.CommandID
		// A retried submission must still find its original receipt,
		// including after terminal dispatch compaction.
		reply := dsStep(snapshot, DispatchEventSubmit{CommandID: id, Command: accepted.Command}).(DispatchEffectReply)
		if reply.Err != nil || reply.Result != (SubmitResultDuplicate{Ordinal: accepted.AcceptedOrdinal}) {
			return fmt.Errorf("lost receipt for %s: %+v", id, reply)
		}
		handled := snapshot.HandledCommands[id]
		index := slices.IndexFunc(s.terminal, func(r dmBatchResult) bool { return r.ID == id })
		inFlight := index < 0 && (id == "active" || s.claimed)
		validate := dsStep(snapshot, DispatchEventValidateCompletion{CommandID: id}).(DispatchEffectCompletionValidation)
		if (validate.Err == nil) != inFlight {
			return fmt.Errorf("completion gate for %s, in flight %t: %v", id, inFlight, validate.Err)
		}
		count := work[id]
		delete(work, id)
		if count > 1 || (count == 1) != inFlight {
			return fmt.Errorf("outstanding work for %s: %d, in flight %t", id, count, inFlight)
		}
		if index < 0 {
			if handled.TerminalOrdinal != nil || (!inFlight && snapshot.Dispatches[id].State != RelayDispatchStatePending) {
				return fmt.Errorf("premature terminal %s", id)
			}
			continue
		}
		ordinal := m.base + uint64(index) + 1
		if handled.TerminalOrdinal == nil || *handled.TerminalOrdinal != ordinal {
			return fmt.Errorf("wrong terminal ordinal for %s, want %d", id, ordinal)
		}
		result := s.terminal[index].Result
		var valid bool
		switch result {
		case "applied":
			status, consumedAt = SteeringStatusApplied, &ordinal
			valid = handled.Outcome == (RelayCommandOutcomeSteered{QueuedCommandID: "prompt"})
		case "returned":
			status = SteeringStatusResolved
			valid = handled.Outcome == (RelayCommandOutcomeSteeringReturned{QueuedCommandID: "prompt"})
		case "cancelled":
			valid = handled.Outcome == (RelayCommandOutcomeCancelled{})
		case "finished":
			prompt, ok := handled.Outcome.(RelayCommandOutcomePrompt)
			valid = ok && prompt.StopReason == "cancelled"
		case "unknown", "restarted":
			if id == "steer" {
				status = SteeringStatusUnconfirmed
			}
			message := "worker restarted"
			if result == "unknown" {
				message = "unknown delivery"
			}
			valid = handled.Outcome == nil && handled.Failure != nil && *handled.Failure == message
		}
		if !valid {
			return fmt.Errorf("wrong receipt for %s: want %s, got %+v", id, result, handled)
		}
	}
	if len(work) != 0 {
		return fmt.Errorf("unclaimed work: %v", work)
	}
	steer := snapshot.Steering
	if steer == nil || steer.CommandID != "steer" || steer.ActivePromptID != "active" || steer.QueuedPromptID != "prompt" || steer.Status != status {
		return fmt.Errorf("steering hold: got %+v, want %s", steer, status)
	}
	target, ok := snapshot.HandledCommands["prompt"]
	if !ok || !ValueEqual(target.TerminalOrdinal, consumedAt) {
		return fmt.Errorf("steered prompt receipt disagrees with %v", s.terminal)
	}
	var queued []string
	if consumedAt == nil {
		queued = []string{"prompt"}
	}
	if !slices.Equal(slices.Collect(QueuedRelayPromptIDs(snapshot.QueuedPrompts)), queued) {
		return fmt.Errorf("queue after %v: got %v, want %v", s.terminal, snapshot.QueuedPrompts, queued)
	}
	if (status == SteeringStatusPending || status == SteeringStatusUnconfirmed) && dmPromotionID(snapshot) == "prompt" {
		return fmt.Errorf("promoted during %s steer", status)
	}
	return nil
}

func dmBatchSystem(t *testing.T, mutant string) *modelcheck.System[dmBatchState] {
	steering := dsSteeringModel{t: t}
	admitted, _ := steering.NextState(steering.InitStates()[0], dsAction{kind: dsActionAdmitSteer})
	snapshot := admitted.snapshot
	dmApply(t, &snapshot, RelayObservationCommandQueued{CommandID: "cancel", Command: RelayCommandCancelTurn{}})
	starts := dsStep(&snapshot, DispatchEventSelectStarts{Maximum: 2}).(DispatchEffectStartCommands)
	if !slices.Equal(starts.CommandIDs, []string{"steer", "cancel"}) {
		t.Fatalf("control starts: %v", starts.CommandIDs)
	}
	for _, id := range starts.CommandIDs {
		dmApply(t, &snapshot, RelayObservationCommandStarted{CommandID: id})
	}
	m := dmBatchModel{t: t, mutant: mutant, base: snapshot.LatestOrdinal}
	for _, id := range []string{"active", "steer", "cancel"} {
		m.accepted = append(m.accepted, ClaimedRelayCommand{CommandID: id, AcceptedOrdinal: snapshot.HandledCommands[id].AcceptedOrdinal, Command: snapshot.Dispatches[id].Command})
	}
	initial := dmBatchState{snapshot: snapshot, outstanding: []dmBatchResult{{"active", "finished"}}}
	sys := modelcheck.New(initial).Actor(m).Invariant("batch_ownership", m.check)
	m.faults = true
	return sys.Actor(m).Recoverable("drains", func(s dmBatchState) bool {
		return len(s.sends) == 0 && len(s.outstanding) == 0 && (s.fault != "" || len(s.terminal) == 3)
	}, "batch")
}

func TestConcurrentRelayOutcomesSurviveCommitAndRestart(t *testing.T) {
	t.Parallel()
	sys := dmBatchSystem(t, "")
	sys.Reachable("two_sends", func(s dmBatchState) bool { return len(s.sends) == 2 })
	sys.Reachable("three_outcomes", func(s dmBatchState) bool { return len(s.outstanding) == 3 })
	sys.Reachable("cancel_first", func(s dmBatchState) bool {
		return s.fault == "" && len(s.terminal) == 3 && s.terminal[0].ID == "cancel" && s.terminal[1].Result == "returned"
	})
	sys.Reachable("steer_first", func(s dmBatchState) bool {
		return s.fault == "" && len(s.terminal) == 3 && s.terminal[0].Result == "applied" && s.terminal[1].Result == "cancelled"
	})
	sys.Reachable("crash_between_replies", func(s dmBatchState) bool {
		return s.fault == "crash" && len(s.terminal) == 3 && s.terminal[0].Result == "cancelled" && s.terminal[1].Result == "restarted"
	})
	sys.Reachable("uncertain_restart", func(s dmBatchState) bool { return s.fault == "rollback steer" && dsSteeringHeld(&s.snapshot) })
	sys.Reachable("applied_restart", func(s dmBatchState) bool {
		return s.fault == "lost-commit steer" && s.snapshot.Steering != nil && s.snapshot.Steering.Status == SteeringStatusApplied
	})
	sys.Reachable("unconfirmed_finish", func(s dmBatchState) bool {
		return s.fault == "" && len(s.terminal) == 3 && dsSteeringHeld(&s.snapshot)
	})
	res := sys.Acyclic("finite").Check(t, modelcheck.Options{})
	if res.Truncated {
		t.Fatal("truncated batch search")
	}
}

func TestConcurrentRelayOutcomeMutantsAreCaught(t *testing.T) {
	t.Parallel()
	t.Run("stall", func(t *testing.T) {
		t.Parallel()
		dmMutantCheck(t, dmBatchSystem(t, "stall"), "drains")
	})
	for _, mutant := range []string{"send-on-error", "drop-send", "drop-steering-prompt", "reverse", "duplicate", "forget-sibling", "forget-receipt", "swap-commit", "stale-reply", "release-hold"} {
		t.Run(mutant, func(t *testing.T) {
			t.Parallel()
			dmMutantCheck(t, dmBatchSystem(t, mutant), "batch_ownership")
		})
	}
}

func TestDispatchLocalFinishFromStagedPrefix(t *testing.T) {
	t.Parallel()
	const id = "local"
	restart := RestartContinuationID("original")
	cancel := RelayCommandCancelTurnTarget{Target: TurnInterruptTargetQueuedRestart{CommandID: restart}}
	retry := GeneratedPromptQuotaRetry.CommandID(7)
	words := l10n.Msg("Test notice")
	notice := RelayCommandOutcomeNoticeRecorded{}
	cancelled := RelayCommandOutcomeCancelled{}
	for _, tc := range []struct {
		name                                     string
		command                                  RelayCommand
		outcome                                  RelayCommandOutcome
		notice                                   *RelayObservationNotice
		barrier                                  *string
		release, started, interrupt, interrupted bool
	}{
		{name: "remove", command: RelayCommandRemoveQueuedPrompt{QueuedCommandID: "early"}, outcome: RelayCommandOutcomeQueueChanged{RemovedCommandIds: []string{"early"}}},
		{name: "late clear", command: RelayCommandClearQueuedPrompts{}, started: true, outcome: RelayCommandOutcomeQueueChanged{RemovedCommandIds: []string{"early"}}},
		{name: "handback", command: RelayCommandRecordLocalHandback{Handback: SubagentHandback{CommandID: "other"}}, outcome: notice},
		{name: "withdraw retry", command: RelayCommandRecordLocalHandback{Handback: SubagentHandback{CommandID: "turn"}}, outcome: RelayCommandOutcomeQueueChanged{RemovedCommandIds: []string{retry}}},
		{name: "started notice", command: RelayCommandRecordNotice{Text: words.English(), Words: &words}, started: true, notice: &RelayObservationNotice{Message: words.English(), Words: &words}, outcome: notice},
		{name: "quota", command: RelayCommandSetQuotaRecovery{Recovery: &QuotaRecovery{Notice: "quota"}}, notice: &RelayObservationNotice{Message: "quota"}, outcome: notice},
		{name: "unset quota", command: RelayCommandSetQuotaRecovery{}, outcome: notice},
		{name: "checkpoint", command: RelayCommandCompleteCheckpoint{BarrierCommandID: "begin"}, barrier: ptrTo("begin"), release: true, outcome: RelayCommandOutcomeCheckpointCompleted{}},
		{name: "release", command: RelayCommandReleaseCheckpoint{BarrierCommandID: "begin"}, barrier: ptrTo("begin"), outcome: RelayCommandOutcomeCheckpointReleased{}},
		{name: "floor", command: RelayCommandAdvanceRecoveryFloor{}, release: true, outcome: RelayCommandOutcomeRecoveryFloorAdvanced{}},
		{name: "queued restart", command: cancel, interrupt: true, outcome: cancelled},
		{name: "already interrupted", command: cancel, interrupted: true, outcome: cancelled},
		{name: "armed retry", command: RelayCommandCancelTurnTarget{Target: TurnInterruptTargetCapacityRetry{CommandID: "armed"}}, outcome: cancelled},
		{name: "quota cancel", command: RelayCommandCancelTurnTarget{Target: TurnInterruptTargetQuotaRecovery{}}, outcome: cancelled},
		{name: "unknown"},
		{name: "nonlocal", command: dmPrompt()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := NewRelaySnapshot("local")
			dmAdd(&s, "early", dmPrompt(), 1)
			if tc.command != nil {
				dmAdd(&s, id, tc.command, 2)
			}
			if tc.started {
				if err := s.ApplyCommandStarted(id, 0, 5); err != nil {
					t.Fatal(err)
				}
			}
			dmAdd(&s, "late", dmPrompt(), 3)
			if _, ok := tc.command.(RelayCommandRecordLocalHandback); ok {
				s.Assessment = &TurnAssessment{TurnID: "turn", CompletedOrdinal: 7}
				dmAdd(&s, retry, dmPrompt(), 4)
			}
			if tc.interrupt || tc.interrupted {
				s.CancellingPromptID = &restart
				if tc.interrupted {
					s.HandledCommands[restart] = HandledRelayCommand{TerminalOrdinal: ptrTo(uint64(4))}
				} else {
					dmAdd(&s, restart, dmPrompt(), 0)
				}
			}
			m := DispatchMachineBorrowed(&s)
			finish := DispatchEventFinishLocal{CommandID: id}
			effects := DispatchStep(&m, finish)
			if len(effects) != 1 {
				t.Fatalf("finish effects = %#v", effects)
			}
			got := effects[0].(DispatchEffectLocalFinish)
			complete := DispatchEventCompleteLocal{CommandID: id}
			if tc.outcome == nil {
				if got.Err == nil {
					t.Fatalf("expected rejection, got %#v", got)
				}
				effects = DispatchStep(&m, complete)
				if len(effects) != 1 || effects[0].(DispatchEffectOutcome).Err == nil {
					t.Fatalf("expected completion rejection, got %#v", effects)
				}
				return
			}
			start := !tc.started && tc.outcome != cancelled
			if got.Err != nil || got.Start != start || got.ReleasesHistory != tc.release || !reflect.DeepEqual(got.Notice, tc.notice) || (got.Interrupt != nil) != tc.interrupt {
				t.Fatalf("finish = %#v", got)
			}
			if e := got.Interrupt; e != nil && (e.CommandID != restart || e.Reason != OutcomeReasonRequestedCancellation || e.Words == nil || e.Message != e.Words.English()) {
				t.Fatalf("interrupt = %#v", e)
			}
			if start {
				if err := s.ApplyCommandStarted(id, 0, 5); err != nil {
					t.Fatal(err)
				}
			}
			kind := RelayCommandKindOf(tc.command)
			want := RelayObservationCommandCompleted{CommandID: id, Command: &kind, BarrierCommandID: tc.barrier, Outcome: tc.outcome}
			effects = DispatchStep(&m, complete)
			if !reflect.DeepEqual(effects, []DispatchEffect{DispatchEffectOutcome{Observation: want}}) {
				t.Fatalf("completion = %#v, want %#v", effects, want)
			}
			s.HandledCommands[id] = HandledRelayCommand{TerminalOrdinal: ptrTo(uint64(6))}
			if effects := DispatchStep(&m, finish); len(effects) != 0 {
				t.Fatalf("terminal finish = %#v", effects)
			}
		})
	}
}

func TestCommandBatchSettlesOnlyAfterPublication(t *testing.T) {
	t.Parallel()
	base := NewRelaySnapshot("local")
	machine := NewDispatchMachine(base)
	interrupted := RelayObservationCommandInterrupted{
		CommandID: RestartContinuationID("turn"), Command: RelayCommandKindPrompt,
		Reason: ptrTo(OutcomeReasonRequestedCancellation), Message: "cancelled",
	}
	events := []RelayEvent{
		{Ordinal: 1, Observation: interrupted},
		{Ordinal: 2, Observation: RelayObservationCommandCompleted{CommandID: "cancel", Outcome: RelayCommandOutcomeCancelled{}}},
	}
	if got := DispatchStep(&machine, DispatchEventPreparedCommandBatch{Events: events}); !reflect.DeepEqual(got, []DispatchEffect{DispatchEffectPersistCommandBatch{}}) {
		t.Fatalf("before publication got %+v", got)
	}
	rollback := machine.Clone()
	if got := DispatchStep(&rollback, DispatchEventJournalCommitted{}); len(got) != 0 || rollback.Snapshot().LatestOrdinal != base.LatestOrdinal {
		t.Fatalf("rollback released work or advanced the frontier: %+v", got)
	}
	committed := base.Clone()
	committed.LatestOrdinal = 2
	want := DispatchEffectSettleInterruption{CommandID: interrupted.CommandID, Command: interrupted.Command, Reason: *interrupted.Reason, Message: interrupted.Message}
	if got := DispatchStep(&machine, DispatchEventJournalCommitted{Durable: &committed}); !reflect.DeepEqual(got, []DispatchEffect{want}) || machine.Snapshot().LatestOrdinal != 2 {
		t.Fatalf("published batch got %+v, want %+v", got, want)
	}
}

// Goal state is sampled after the receipt. A successor can take ownership
// later, between turn settlement and selection of the local report.
type dmFollowState struct {
	stop            string
	goal, successor bool
}

func (s dmFollowState) Clone() dmFollowState { return s }
func (s dmFollowState) Key() string          { return dmLines([]any{s.stop, s.goal, s.successor}) }

type dmFollowModel struct{ mutant string }

func (dmFollowModel) Name() string { return "follow-up" }
func (dmFollowModel) Moves(s dmFollowState) iter.Seq2[string, dmFollowState] {
	return func(yield func(string, dmFollowState) bool) {
		if s.stop == "" {
			for _, stop := range []string{"end_turn", "cancelled", AwaitingInputStopReason, InferredFinishedStopReason} {
				for _, goal := range []bool{false, true} {
					if !yield(fmt.Sprintf("publish %s with goal running=%t", stop, goal), dmFollowState{stop: stop, goal: goal}) {
						return
					}
				}
			}
		} else if !s.goal && !s.successor {
			s.successor = true
			yield("start successor", s)
		}
	}
}

func (m dmFollowModel) check(s dmFollowState) error {
	if s.stop == "" {
		return nil
	}
	view := NewRelaySnapshot("follow")
	dmAdd(&view, "turn", dmPrompt(), 1)
	if err := view.ApplyCommandStarted("turn", 0, 2); err != nil {
		return err
	}
	setDispatchState(&view, "turn", RelayDispatchStateInFlight)
	outcome := RelayCommandOutcomePrompt{StopReason: s.stop, WorkFacts: &WorkFacts{ObservedAtMs: 17}}
	valid := dsStep(&view, DispatchEventValidateCompletion{CommandID: "turn", Outcome: outcome}).(DispatchEffectCompletionValidation)
	if m.mutant == "borrow-facts" {
		valid.Prompt = &outcome
	}
	prompt := valid.Prompt
	if valid.Err != nil || valid.Notice != nil || prompt == nil || prompt.StopReason != s.stop ||
		prompt.WorkFacts == outcome.WorkFacts || !ValueEqual(prompt.WorkFacts, outcome.WorkFacts) {
		return fmt.Errorf("missing or borrowed turn facts for %s", s.stop)
	}
	receipt := dsStep(&view, DispatchEventComplete{CommandID: "turn", Outcome: outcome}).(DispatchEffectOutcome)
	if receipt.Err != nil {
		return receipt.Err
	}
	done := receipt.Observation.(RelayObservationCommandCompleted)
	if err := view.ApplyCommandCompleted(done.CommandID, done.Command, done.BarrierCommandID, done.Outcome, 3, 0); err != nil {
		return err
	}
	if s.goal {
		view.Goal.Execution = &GoalExecution{Status: "running"}
	}
	turn := view.CompletedTurn(prompt)
	switch m.mutant {
	case "stale-goal":
		turn.PersistActivity = true
	case "miss-handoff":
		turn.InferIdle = false
	case "always-infer":
		turn.InferIdle = true
	}
	handoff := s.stop == "awaiting_input" || s.stop == "inferred_finished"
	if turn.PersistActivity == s.goal || turn.InferIdle != handoff {
		return fmt.Errorf("wrong settlement %+v after %+v", turn, s)
	}
	view.Execution = RelayExecutionStateIdle
	if s.successor && m.mutant != "early-report" {
		dmAdd(&view, "next", dmPrompt(), 4)
		if err := view.ApplyCommandStarted("next", 0, 5); err != nil {
			return err
		}
	}
	got, _ := view.LocalTurnFinish(LocalFinishContext{CommandID: "turn", StopReason: prompt.StopReason})
	var want LocalFinish = LocalFinishReport{Source: FinishSourceLastMessage}
	switch {
	case s.goal || s.successor:
		want = LocalFinishDeferToDaemon{Reason: LocalDeferReasonBusy}
	case s.stop == "cancelled" || s.stop == AwaitingInputStopReason:
		want = LocalFinishDeferToDaemon{Reason: LocalDeferReasonUnfinished}
	}
	if got != want {
		return fmt.Errorf("after %+v got %#v, want %#v", s, got, want)
	}
	return nil
}

func (m dmFollowModel) system() *modelcheck.System[dmFollowState] {
	return modelcheck.New(dmFollowState{}).Actor(m).Invariant("turn_follow_up", m.check)
}

func TestCompletedTurnFollowsPublishedState(t *testing.T) {
	t.Parallel()
	sys := dmFollowModel{}.system().Acyclic("settles")
	sys.Reachable("successor", func(s dmFollowState) bool { return s.successor && s.stop == "end_turn" })
	sys.Reachable("goal_handoff", func(s dmFollowState) bool { return s.goal && s.stop == InferredFinishedStopReason })
	dmCheck(t, sys, "successor", "goal_handoff")
}

func TestTurnFollowUpMutantsAreCaught(t *testing.T) {
	t.Parallel()
	for _, mutant := range []string{"borrow-facts", "stale-goal", "miss-handoff", "always-infer", "early-report"} {
		t.Run(mutant, func(t *testing.T) {
			t.Parallel()
			dmMutantCheck(t, dmFollowModel{mutant}.system(), "turn_follow_up")
		})
	}
}

func TestOnlyConfirmedSettingsProduceNotices(t *testing.T) {
	t.Parallel()
	s := NewRelaySnapshot("settings")
	dmAdd(&s, "setting", RelayCommandSetConfig{Key: "removed"}, 1)
	validate := func(outcome RelayCommandOutcome) DispatchEffectCompletionValidation {
		return dsStep(&s, DispatchEventValidateCompletion{CommandID: "setting", Outcome: outcome}).(DispatchEffectCompletionValidation)
	}
	if v := validate(RelayCommandOutcomeConfigured{}); v.Err == nil || v.Notice != nil {
		t.Fatalf("unstarted setting: %+v", v)
	}
	setDispatchState(&s, "setting", RelayDispatchStateInFlight)
	if v := validate(RelayCommandOutcomeSessionModeSet{}); v.Err != nil || v.Notice != nil {
		t.Fatalf("unconfirmed setting: %+v", v)
	}
	if v := validate(RelayCommandOutcomeConfigured{}); v.Err != nil || v.Notice == nil || v.Notice.Message != "The harness accepted the removed change but no longer offers this setting" {
		t.Fatalf("withdrawn setting: %+v", v)
	}
}

func TestFailedTurnReleasesPromptWorkOnly(t *testing.T) {
	t.Parallel()
	if turn := FailedTurnSettlement(RelayCommandKindPrompt); turn == nil || !turn.PersistActivity || turn.InferIdle {
		t.Fatalf("failed prompt settlement: %+v", turn)
	}
	if turn := FailedTurnSettlement(RelayCommandKindSetConfig); turn != nil {
		t.Fatalf("failed setting released a prompt: %+v", turn)
	}
}

// A producer can retry the original ID or redeliver the key under a new
// one. Losing the acknowledgement must not make either attempt new work.
type dmAdmissionState struct {
	mail                        uint8
	checkpoint                  RelayDispatchState
	held, quiesced, interrupted bool
}

func (s dmAdmissionState) Clone() dmAdmissionState { return s }
func (s dmAdmissionState) Key() string {
	return dmLines([]any{s.mail, s.checkpoint, s.held, s.quiesced, s.interrupted})
}

type dmAdmissionModel struct{ mutant string }

func (dmAdmissionModel) Name() string { return "admission" }
func (dmAdmissionModel) Moves(s dmAdmissionState) iter.Seq2[string, dmAdmissionState] {
	return func(yield func(string, dmAdmissionState) bool) {
		if s.quiesced {
			return
		}
		if s.mail < 3 && s.checkpoint == "" && !s.held {
			next := s
			next.mail++
			if !yield([]string{"accept mail", "lease to hook", "acknowledge lease"}[s.mail], next) {
				return
			}
		}
		// Vary the dispatch record independently of the held barrier so
		// neither can mask a missing check for the other.
		if s.checkpoint == "" {
			for _, state := range []RelayDispatchState{
				RelayDispatchStateQueued, RelayDispatchStatePending, RelayDispatchStateInFlight,
				RelayDispatchStateCompleted, RelayDispatchStateRejected, RelayDispatchStateInterrupted,
			} {
				next := s
				next.checkpoint = state
				if !yield("checkpoint "+string(state), next) {
					return
				}
			}
		}
		if !s.held {
			next := s
			next.held = true
			if !yield("take checkpoint cut", next) {
				return
			}
		}
		if !s.interrupted {
			next := s
			next.interrupted = true
			if !yield("operator interrupt", next) {
				return
			}
		}
		s.quiesced = true
		yield("quiesce", s)
	}
}

func (m dmAdmissionModel) check(s dmAdmissionState) error {
	const original = "original-mail"
	view := NewRelaySnapshot("admission")
	event := MailboxEvent{Key: "one", Source: "daemon", Body: MailboxEventBodyPlainText{Text: "work"}, Wake: true}
	delivery := RelayCommandDeliverMailboxEvent{Event: event}
	if s.mail > 0 {
		if err := view.ApplyCommandQueued(original, delivery, 0, false, 1, 0, nil); err != nil {
			return err
		}
		if err := view.ApplyCommandCompleted(original, nil, nil, RelayCommandOutcomeNoticeRecorded{}, 2, 0); err != nil {
			return err
		}
	}
	lease := MailboxHookLease{LeaseID: "lease", HookEvent: "PostToolUse", Events: []MailboxEvent{event}}
	if s.mail >= 2 {
		if err := view.ApplyMailboxHookLeaseCreated(&lease); err != nil {
			return err
		}
	}
	if s.mail == 3 {
		if err := view.ApplyMailboxEventsDelivered([]string{event.Key}, MailboxDeliveryPathToolHook, nil, &lease.HookEvent, lease.Events, &lease.LeaseID, nil, 4, nil); err != nil {
			return err
		}
	}
	if s.checkpoint != "" {
		view.Dispatches["checkpoint"] = RelayDispatchRecord{Command: RelayCommandBeginCheckpoint{}, State: s.checkpoint}
	}
	if s.held {
		view.CheckpointBarrier = new("held")
	}
	if s.interrupted {
		view.OperatorInterruptID = "interrupt"
	}
	view.LatestOrdinal = 9
	switch m.mutant {
	case "forget-id":
		delete(view.HandledCommands, original)
	case "forget-pending":
		view.PendingMailboxEvents = nil
	case "forget-lease":
		view.MailboxHookLease = nil
	case "forget-delivery":
		view.DeliveredMailboxEventKeys = nil
	case "ignore-pending-cut":
		delete(view.Dispatches, "checkpoint")
	case "ignore-cut":
		view.CheckpointBarrier = nil
	case "retain-terminal":
		if s.checkpoint == RelayDispatchStateCompleted {
			dmAdd(&view, "checkpoint", RelayCommandBeginCheckpoint{}, 5)
		}
	case "rewake":
		view.OperatorInterruptID = ""
	}
	submit := func(id string, command RelayCommand) SubmitResult {
		reply := dsStep(&view, DispatchEventSubmit{CommandID: id, Command: command, Quiesced: s.quiesced && m.mutant != "ignore-quiesce"}).(DispatchEffectReply)
		if inspect, ok := reply.Result.(SubmitResultInspect); ok {
			return dsStep(&view, DispatchEventInspectSubmission{CommandID: id, Command: inspect.Command}).(DispatchEffectReply).Result
		}
		return reply.Result
	}
	if s.mail > 0 {
		if got := submit(original, delivery); got != (SubmitResultDuplicate{Ordinal: 1}) {
			return fmt.Errorf("original receipt: %+v", got)
		}
		if got, ok := submit(original, dmPrompt()).(SubmitResultConflict); !ok || got.Refusal.Code != RelayErrorCodeInvalidRequest || got.Refusal.Retryable {
			return fmt.Errorf("ID reuse missed conflict")
		}
		if got := submit("retry-mail", delivery); got != (SubmitResultDuplicate{Ordinal: 9}) {
			return fmt.Errorf("known key: %+v", got)
		}
	}
	delivery.Event.Key = "fresh"
	got := submit("new-mail", delivery)
	blocked := s.held || s.checkpoint == RelayDispatchStateQueued ||
		s.checkpoint == RelayDispatchStatePending || s.checkpoint == RelayDispatchStateInFlight
	if s.quiesced || blocked {
		refused, ok := got.(SubmitResultRefused)
		if m.mutant == "never-retry" {
			refused.Refusal.Retryable = false
		}
		if !ok || refused.Refusal.Code != RelayErrorCodeInvalidState || refused.Refusal.Retryable != !s.quiesced {
			return fmt.Errorf("wrong mailbox refusal %+v for %+v", got, s)
		}
	} else {
		accepted, ok := got.(SubmitResultNew)
		delivery.Event.Wake = !s.interrupted
		if !ok || !RelayCommandsEqual(accepted.Command, delivery) {
			return fmt.Errorf("effective delivery %+v, want %+v", got, delivery)
		}
	}
	// Steering checks the checkpoint before lease expiry. Quiesce is
	// separate from this preflight, even when it refused fresh mail.
	view.Dispatches["active"] = RelayDispatchRecord{Command: dmPrompt(), State: RelayDispatchStateInFlight}
	view.ActivePrompt = &ActiveRelayPrompt{CommandID: "active"}
	switch m.mutant {
	case "steer-past-pending":
		delete(view.Dispatches, "checkpoint")
	case "steer-past-held":
		view.CheckpointBarrier = nil
	}
	if view.CanClaimMailboxSteer(MailboxSteerPreflight{AcpConfigured: true}) == blocked {
		return fmt.Errorf("wrong mailbox steer preflight for %+v", s)
	}
	return nil
}

func (m dmAdmissionModel) system() *modelcheck.System[dmAdmissionState] {
	return modelcheck.New(dmAdmissionState{}).Actor(m).Invariant("admission_order", m.check)
}

func TestMailboxAdmissionAcrossCheckpointAndQuiesce(t *testing.T) {
	t.Parallel()
	sys := dmAdmissionModel{}.system().Acyclic("settles")
	sys.Reachable("retry_at_cut", func(s dmAdmissionState) bool { return s.mail == 3 && s.held && s.quiesced })
	res := sys.Check(t, modelcheck.Options{})
	if _, ok := res.Witness("retry_at_cut"); !ok || res.Truncated || res.States != 4*7*2*2*2 {
		t.Fatal("expected every mail, checkpoint, hold, quiesce and interrupt combination")
	}
}

func TestSubmissionMutantsAreCaught(t *testing.T) {
	t.Parallel()
	for _, mutant := range []string{
		"forget-id", "forget-pending", "forget-lease", "forget-delivery", "rewake", "ignore-quiesce", "never-retry",
		"ignore-pending-cut", "ignore-cut", "retain-terminal", "steer-past-pending", "steer-past-held",
	} {
		t.Run(mutant, func(t *testing.T) {
			t.Parallel()
			dmMutantCheck(t, dmAdmissionModel{mutant}.system(), "admission_order")
		})
	}
}

func TestDispatchSubmissionBoundaries(t *testing.T) {
	const id = "boundary-command"
	s := &RelaySnapshot{Execution: RelayExecutionStateIdle, NativeSessionID: new("native"), LatestOrdinal: 5}
	step := func(event DispatchEvent) SubmitResult {
		t.Helper()
		reply := dsStep(s, event).(DispatchEffectReply)
		if reply.Err != nil {
			t.Fatalf("%T: %v", event, reply.Err)
		}
		return reply.Result
	}
	want := func(got, expected SubmitResult) {
		t.Helper()
		if !reflect.DeepEqual(got, expected) {
			t.Fatalf("got %#v, want %#v", got, expected)
		}
	}
	refused := func(got SubmitResult, code RelayErrorCode, retry bool) {
		t.Helper()
		r, ok := got.(SubmitResultRefused)
		if !ok || r.Refusal.Code != code || r.Refusal.Retryable != retry {
			t.Fatalf("got %#v, want refusal %v retryable=%v", got, code, retry)
		}
	}
	inspect := func(raw, normalized RelayCommand, facts DispatchEventInspectSubmission) SubmitResult {
		t.Helper()
		if facts.CommandID == "" {
			facts.CommandID = id
		}
		got := step(DispatchEventSubmit{CommandID: facts.CommandID, Command: raw, Codex: true})
		want(got, SubmitResultInspect{Command: normalized})
		facts.Command = got.(SubmitResultInspect).Command
		return step(facts)
	}

	const invalid, unavailable = RelayErrorCodeInvalidRequest, RelayErrorCodeInvalidState
	compact := RelayCommandPrompt{Prompt: []acpschema.ContentBlock{relayTextBlock("/compact details")}}
	refused(step(DispatchEventSubmit{CommandID: id, Command: compact, Codex: true}), invalid, false)
	clearPrompt := RelayCommandPrompt{Prompt: []acpschema.ContentBlock{relayTextBlock("/clear")}}
	clearCommand := RelayCommandClearContext{}
	// The wake ID is checked against the original prompt before normalization.
	const wake = "mailbox-wake-boundary"
	refused(step(DispatchEventSubmit{CommandID: wake, Command: clearCommand}), invalid, false)
	clearFacts := DispatchEventInspectSubmission{CommandID: wake, ClearSupported: true}
	want(inspect(clearPrompt, clearCommand, clearFacts), SubmitResultNew{Command: clearCommand})
	clearFacts.BackgroundWork = true
	refused(inspect(clearPrompt, clearCommand, clearFacts), unavailable, false)

	held := DispatchEventInspectSubmission{CheckpointOnly: true}
	local := RelayCommandRecordNotice{Text: "saved"}
	want(inspect(local, local, held), SubmitResultNew{Command: local})
	prompt := dmPrompt()
	refused(inspect(prompt, prompt, held), unavailable, false)

	facts := DispatchEventInspectSubmission{}
	reminder := RelayCommandHandbackReminder{CompletedCommandID: "finished", CompletedOrdinal: 4}
	s.TurnCompletion = &TurnCompletion{CommandID: "finished", CompletedOrdinal: 4}
	s.LatestPromptAcceptedOrdinal = new(uint64(5))
	refused(inspect(reminder, reminder, facts), unavailable, false)
	s.LatestPromptAcceptedOrdinal = nil
	got := inspect(reminder, reminder, facts)
	want(got, SubmitResultNeedsActivity{Command: reminder})
	activity := DispatchEventSubmissionActivity{Command: got.(SubmitResultNeedsActivity).Command,
		Facts: ActivityFacts{Execution: RelayExecutionStateIdle, CheckpointBarrier: true}}
	refused(step(activity), unavailable, true)
	activity.Facts.CheckpointBarrier = false
	want(step(activity), SubmitResultNew{Command: reminder})

	s.RecoveryFloorOrdinal = 2
	digest := strings.Repeat("a", 64)
	for _, through := range []RelayCursor{
		{Ordinal: 1, Digest: digest}, {Ordinal: 6, Digest: digest},
		{Ordinal: 3, Digest: "bad"}, {Ordinal: 3, Digest: digest},
	} {
		floor := RelayCommandAdvanceRecoveryFloor{Through: through}
		got := inspect(floor, floor, facts)
		want(got, SubmitResultFlush{Command: floor})
		got = step(DispatchEventSubmissionFlushed{CommandID: id, Command: got.(SubmitResultFlush).Command})
		if through.Ordinal != 3 || through.Digest != digest {
			refused(got, unavailable, false)
			continue
		}
		want(got, SubmitResultNeedsDigest{Floor: floor})
		read := DispatchEventSubmissionDigest{Floor: got.(SubmitResultNeedsDigest).Floor, Digest: digest}
		refused(step(read), unavailable, false)
		read.Found, read.Digest = true, strings.Repeat("b", 64)
		refused(step(read), unavailable, false)
		read.Digest = digest
		want(step(read), SubmitResultNew{Command: floor})
	}

	s.Dispatches = map[string]RelayDispatchRecord{
		"close-command": {State: RelayDispatchStatePending, Command: dmClose()},
	}
	s.CheckpointBarrier, s.CheckpointReadyThrough = new("barrier"), new(uint64(5))
	refused(inspect(prompt, prompt, facts), unavailable, false)
	broken := DispatchEventInspectSubmission{AttachmentErr: fmt.Errorf("missing attachment")}
	refused(inspect(prompt, prompt, broken), invalid, false)
	s.Execution = RelayExecutionStateClosing
	complete := RelayCommandCompleteCheckpoint{BarrierCommandID: "barrier"}
	want(inspect(complete, complete, facts), SubmitResultNew{Command: complete})
}

// Probe both live decisions at each point where the controller could leave.
// The final branches isolate inconsistent inputs to the ready decision.
type dmCutState struct {
	phase    string
	quiesced bool
}

func (s dmCutState) Clone() dmCutState { return s }

func (s dmCutState) Key() string { return fmt.Sprint(s.phase, s.quiesced) }

type dmCutModel struct{ mutant string }

func (dmCutModel) Name() string { return "checkpoint" }

func (dmCutModel) Moves(s dmCutState) iter.Seq2[string, dmCutState] {
	return func(yield func(string, dmCutState) bool) {
		if s.quiesced {
			return
		}
		var phases []string
		switch s.phase {
		case "missing":
			phases = []string{"queued"}
		case "queued":
			phases = []string{"pending"}
		case "pending":
			phases = []string{"active"}
		case "active":
			phases = []string{"ready", "other-owner", "no-owner", "wrong-kind", "exhausted", "not-started"}
		case "ready":
			phases = []string{"completed"}
		}
		for _, p := range phases {
			if !yield(p, dmCutState{phase: p}) {
				return
			}
		}
		s.quiesced = true
		yield("quiesce", s)
	}
}

func (m dmCutModel) check(s dmCutState) error {
	const id = "cut"
	v := NewRelaySnapshot("cut")
	v.LatestOrdinal = 17
	v.CheckpointBarrier = new(id)
	d := RelayDispatchRecord{Command: RelayCommandBeginCheckpoint{}, State: RelayDispatchStateInFlight}
	switch s.phase {
	case "missing", "queued":
		d.State = RelayDispatchStateQueued
		v.CheckpointBarrier = nil
	case "pending":
		d.State = RelayDispatchStatePending
		v.CheckpointBarrier = nil
	case "not-started":
		d.State = RelayDispatchStatePending
	case "ready":
		v.CheckpointReadyThrough = new(uint64(15))
	case "completed":
		d.State = RelayDispatchStateCompleted
		v.CheckpointBarrier = nil
	case "other-owner":
		v.CheckpointBarrier = new("other")
	case "no-owner":
		v.CheckpointBarrier = nil
	case "wrong-kind":
		d.Command = dmClose()
	case "exhausted":
		v.LatestOrdinal = math.MaxUint64
	}
	if s.phase != "missing" {
		dmAdd(&v, id, d.Command, 7)
		v.Dispatches[id] = d
	}
	// Remove one disqualifier without changing the oracle's phase.
	if m.mutant == "allow-"+s.phase {
		v.CheckpointBarrier = new(id)
		v.CheckpointReadyThrough = nil
		v.LatestOrdinal = 17
		v.Dispatches[id] = RelayDispatchRecord{Command: RelayCommandBeginCheckpoint{}, State: RelayDispatchStateInFlight}
	}
	ready := dsStep(&v, DispatchEventCheckpointReady{CommandID: id}).(DispatchEffectOutcome)
	if s.phase == "active" {
		if ready.Err != nil || ready.Observation != (RelayObservationCheckpointReady{CommandID: id, Through: 18}) {
			return fmt.Errorf("ready: %+v", ready)
		}
	} else if ready.Err == nil || ready.Observation != nil {
		return fmt.Errorf("invalid ready: %+v", ready)
	}

	if m.mutant == "disconnect-"+s.phase {
		v.Dispatches[id] = RelayDispatchRecord{Command: RelayCommandBeginCheckpoint{}, State: RelayDispatchStateQueued}
	}
	if m.mutant == "miss-"+s.phase {
		delete(v.Dispatches, id)
	}
	got := dsStep(&v, DispatchEventControllerDisconnected{CommandID: id, Quiesced: s.quiesced && m.mutant != "ignore-quiesce"}).(DispatchEffectOutcome)
	var want RelayObservation
	if !s.quiesced && s.phase != "missing" && s.phase != "completed" && s.phase != "wrong-kind" {
		want = RelayObservationCommandInterrupted{CommandID: id, Command: RelayCommandKindBeginCheckpoint, Reason: new(OutcomeReasonControllerDisconnected), Message: "checkpoint barrier cancelled because its controller disconnected"}
	}
	if got.Err != nil || !reflect.DeepEqual(got.Observation, want) {
		return fmt.Errorf("disconnect: %+v want %+v", got, want)
	}
	return nil
}

func (m dmCutModel) system() *modelcheck.System[dmCutState] {
	return modelcheck.New(dmCutState{phase: "missing"}).Actor(m).Invariant("checkpoint_outcomes", m.check)
}

func TestLiveCheckpointDecisionsAcrossQuiesce(t *testing.T) {
	t.Parallel()
	sys := dmCutModel{}.system().Acyclic("settles")
	sys.Reachable("quiesced_ready", func(s dmCutState) bool { return s.phase == "ready" && s.quiesced })
	dmCheck(t, sys, "quiesced_ready")
}

func TestLiveCheckpointMutantsAreCaught(t *testing.T) {
	t.Parallel()
	for _, mutant := range []string{
		"allow-ready", "allow-other-owner", "allow-no-owner", "allow-wrong-kind", "allow-exhausted", "allow-not-started",
		"disconnect-missing", "disconnect-completed", "disconnect-wrong-kind",
		"miss-queued", "miss-pending", "miss-active", "miss-ready", "ignore-quiesce",
	} {
		t.Run(mutant, func(t *testing.T) {
			t.Parallel()
			dmMutantCheck(t, dmCutModel{mutant}.system(), "checkpoint_outcomes")
		})
	}
}

// Vary capacity, cancellation and checkpoint progress independently. Holds
// are alternatives because each alone must suppress all runs.
type dmShellState struct {
	slots, cancel, cut int
	hold               string
}

func (s dmShellState) Clone() dmShellState { return s }

func (s dmShellState) Key() string { return fmt.Sprintf("%v", s) }

type dmShellModel struct{ mutant string }

func (dmShellModel) Name() string { return "shell" }

func (dmShellModel) Moves(s dmShellState) iter.Seq2[string, dmShellState] {
	return func(yield func(string, dmShellState) bool) {
		if s.slots < 4 {
			n := s
			n.slots++
			if !yield("free slot", n) {
				return
			}
		}
		if s.cancel < 3 {
			n := s
			n.cancel++
			if !yield([]string{"queue cancel", "lose cancel receipt", "start cancel"}[s.cancel], n) {
				return
			}
		}
		if s.cut < 2 {
			n := s
			n.cut++
			if !yield([]string{"queue checkpoint", "take barrier"}[s.cut], n) {
				return
			}
		}
		if s.hold == "" {
			for _, hold := range []string{"move", "baseline", "checkpoint-only"} {
				s.hold = hold
				if !yield(hold, s) {
					return
				}
			}
		}
	}
}

func (m dmShellModel) check(s dmShellState) error {
	v := NewRelaySnapshot("shell")
	run := RelayCommandRunUserShell{Command: "pwd"}
	dmAdd(&v, "target", run, 1)
	dmAdd(&v, "b", run, 2)
	dmAdd(&v, "a", run, 2)
	dmAdd(&v, "late", run, 7)
	dmAdd(&v, "missing", run, 3)
	if m.mutant != "invent-receipt" {
		delete(v.HandledCommands, "missing")
	}
	dmAdd(&v, "started", run, 3)
	if m.mutant != "restart" {
		v.Dispatches["started"] = RelayDispatchRecord{Command: run, State: RelayDispatchStateInFlight}
	}
	if s.cancel > 0 {
		dmAdd(&v, "cancel", RelayCommandCancelUserShell{ShellCommandID: "target"}, 6)
		if s.cancel == 2 && m.mutant != "invent-cancel" {
			delete(v.HandledCommands, "cancel")
		}
		if s.cancel == 3 && m.mutant != "requeue" {
			d := v.Dispatches["cancel"]
			d.State = RelayDispatchStateInFlight
			v.Dispatches["cancel"] = d
		}
		if m.mutant == "forget-target" && s.cancel == 2 {
			delete(v.Dispatches, "cancel")
		}
	}
	if s.cut == 1 && m.mutant != "ignore-cut" {
		dmAdd(&v, "cut", RelayCommandBeginCheckpoint{}, 4)
		dmAdd(&v, "at-cut", run, 4)
	}
	if s.cut == 2 && m.mutant != "ignore-barrier" {
		v.CheckpointBarrier = new("cut")
	}
	if s.hold == "move" && m.mutant != "ignore-move" {
		v.InPlaceMoveHold = &InPlaceMoveHold{OperationID: "move"}
	}
	event := DispatchEventSelectShellStarts{
		MaximumRuns:    s.slots,
		LiveBaseline:   s.hold == "baseline" && m.mutant != "ignore-baseline",
		CheckpointOnly: s.hold == "checkpoint-only" && m.mutant != "ignore-only",
	}
	if m.mutant == "extra-slot" {
		event.MaximumRuns++
	}
	got := dsStep(&v, event).(DispatchEffectClaimable).Claims
	if m.mutant == "cap-cancel" && len(got) > s.slots {
		got = got[:s.slots]
	}
	if m.mutant == "reverse" {
		slices.Reverse(got)
	}
	var want []DispatchClaimable
	if s.cut != 2 && s.hold != "checkpoint-only" {
		if s.hold == "" {
			if s.cancel == 0 || s.cancel == 3 {
				want = append(want, DispatchClaimable{Ordinal: 1, CommandID: "target"})
			}
			want = append(want, DispatchClaimable{Ordinal: 2, CommandID: "a"}, DispatchClaimable{Ordinal: 2, CommandID: "b"})
			if s.cut == 0 {
				want = append(want, DispatchClaimable{Ordinal: 7, CommandID: "late"})
			}
			want = want[:min(s.slots, len(want))]
		}
		if s.cancel == 1 {
			at := len(want)
			if at > 0 && want[at-1].CommandID == "late" {
				at--
			}
			want = slices.Insert(want, at, DispatchClaimable{Ordinal: 6, CommandID: "cancel"})
		}
	}
	if !slices.Equal(got, want) {
		return fmt.Errorf("claims %v want %v", got, want)
	}
	return nil
}

func (m dmShellModel) system() *modelcheck.System[dmShellState] {
	return modelcheck.New(dmShellState{}).Actor(m).Invariant("shell_starts", m.check)
}

func TestShellStartsAcrossCheckpointAndCancellation(t *testing.T) {
	t.Parallel()
	sys := dmShellModel{}.system().Acyclic("settles")
	sys.Reachable("cancel_without_capacity", func(s dmShellState) bool { return s.cancel == 1 && s.slots == 0 && s.cut == 1 && s.hold == "move" })
	sys.Reachable("missing_cancel_receipt", func(s dmShellState) bool { return s.cancel == 2 && s.slots == 4 && s.cut == 0 && s.hold == "" })
	dmCheck(t, sys, "cancel_without_capacity", "missing_cancel_receipt")
}

func TestShellStartMutantsAreCaught(t *testing.T) {
	t.Parallel()
	for _, mutant := range []string{
		"invent-receipt", "restart", "invent-cancel", "requeue", "forget-target", "ignore-cut", "ignore-barrier",
		"ignore-move", "ignore-baseline", "ignore-only", "extra-slot", "cap-cancel", "reverse",
	} {
		t.Run(mutant, func(t *testing.T) {
			t.Parallel()
			dmMutantCheck(t, dmShellModel{mutant}.system(), "shell_starts")
		})
	}
}

func TestOnlyActiveUnstartedShellIsInterrupted(t *testing.T) {
	v := NewRelaySnapshot("shell")
	v.ActiveUserShells = map[string]ActiveUserShell{"shell": {CommandID: "shell"}}
	words := l10n.Msg("shell command was cancelled before it started")
	want := &DispatchEventInterrupt{CommandID: "shell", Reason: OutcomeReasonRequestedCancellation, Message: words.English(), Words: &words}
	if got := v.UnstartedShellInterruption("shell", true); !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v want %+v", got, want)
	}
	if v.UnstartedShellInterruption("shell", false) != nil || v.UnstartedShellInterruption("other", true) != nil {
		t.Error("interrupted running or inactive shell")
	}
}

// Vary the facts that can change between two commands in a local pass.
// A start is durable even when the subsequent claim rolls back.
type dmLifecycleState struct {
	steer                      string
	blocked, pending, rollback bool
}

func (s dmLifecycleState) Clone() dmLifecycleState { return s }
func (s dmLifecycleState) Key() string             { return fmt.Sprint(s) }

type dmLifecycleModel struct{ mutant string }

func (dmLifecycleModel) Name() string { return "lifecycle" }
func (dmLifecycleModel) Moves(s dmLifecycleState) iter.Seq2[string, dmLifecycleState] {
	return func(yield func(string, dmLifecycleState) bool) {
		if s.steer == "" {
			n := s
			n.steer = "settling"
			if !yield("steer", n) {
				return
			}
		} else if s.steer == "settling" {
			n := s
			n.steer = "uncertain"
			if !yield("lose reply", n) {
				return
			}
		}
		if !s.blocked {
			n := s
			n.blocked = true
			if !yield("install barrier", n) {
				return
			}
		}
		if !s.pending {
			n := s
			n.pending = true
			if !yield("already started", n) {
				return
			}
		}
		if !s.rollback {
			s.rollback = true
			yield("fail claim", s)
		}
	}
}

func (m dmLifecycleModel) check(s dmLifecycleState) error {
	v := NewRelaySnapshot("local")
	dmAdd(&v, "prompt", dmPrompt(), 1)
	dmAdd(&v, "close", dmClose(), 3)
	dmAdd(&v, "keep", RelayCommandBeginCheckpoint{PreservesUncertainSteering: true}, 2)
	dmAdd(&v, "cut", RelayCommandBeginCheckpoint{}, 2)
	dmAdd(&v, "legacy", dmClose(), 4)
	delete(v.HandledCommands, "legacy")
	v.Dispatches["done"] = RelayDispatchRecord{Command: dmClose(), State: RelayDispatchStateCompleted}
	v.Dispatches["busy"] = RelayDispatchRecord{Command: RelayCommandBeginCheckpoint{}, State: RelayDispatchStateInFlight}
	if s.pending {
		for _, id := range []string{"close", "keep", "cut"} {
			d := v.Dispatches[id]
			d.State = RelayDispatchStatePending
			v.Dispatches[id] = d
		}
	}
	if s.blocked && m.mutant != "ignore-barrier" {
		v.CheckpointBarrier = new("busy")
	}
	if s.steer == "settling" && m.mutant != "ignore-settling" {
		v.Steering = &SteeringOperation{Status: SteeringStatusPending}
	}
	if s.steer == "uncertain" && m.mutant != "ignore-uncertain" {
		v.Steering = &SteeringOperation{Status: SteeringStatusUnconfirmed, QueuedPromptID: "prompt"}
	}
	ids := v.LocalLifecycleIDs()
	if m.mutant == "wrong-order" {
		slices.Reverse(ids)
	}
	if !slices.Equal(ids, []string{"legacy", "cut", "keep", "close"}) {
		return fmt.Errorf("local pass %v", ids)
	}
	for _, id := range []string{"prompt", "busy", "done", "absent"} {
		if got := dsStep(&v, DispatchEventLocalLifecycle{CommandID: id}); got != (DispatchEffectLocalLifecycle{}) {
			return fmt.Errorf("unexpected local work for %s: %s", id, dmJSON(got))
		}
	}
	for _, id := range ids[1:] {
		plan := dsStep(&v, DispatchEventLocalLifecycle{CommandID: id}).(DispatchEffectLocalLifecycle)
		if m.mutant == "barrier-before-refusal" && s.blocked {
			plan.Reject = nil
		}
		if m.mutant == "restart-pending" && plan.Claim != nil {
			plan.Start = true
		}
		if m.mutant == "skip-start" {
			plan.Start = false
		}
		if m.mutant == "stall-close" && s.steer != "" && id == "close" {
			plan.Claim = nil
		}
		if m.mutant == "stall-preserving" && s.steer == "uncertain" && id == "keep" {
			plan.Claim = nil
		}
		want := DispatchEffectLocalLifecycle{}
		switch {
		case id == "cut" && s.steer == "uncertain":
			want.Reject = &DispatchEventReject{CommandID: id, Reason: OutcomeReasonAdmissionRejected, Message: PublicRefusalUncertainSteering}
		case s.blocked, id != "close" && s.steer == "settling":
		default:
			want.Start = !s.pending
			want.Claim = &ClaimedRelayCommand{CommandID: id, Command: v.Dispatches[id].Command, AcceptedOrdinal: v.HandledCommands[id].AcceptedOrdinal}
		}
		if !reflect.DeepEqual(plan, want) {
			return fmt.Errorf("%s decision %s want %s", id, dmJSON(plan), dmJSON(want))
		}
		if plan.Claim == nil {
			continue
		}
		// Probe this candidate in isolation, including its actual start fold.
		durable := v.Clone()
		if plan.Start {
			if err := durable.ApplyCommandStarted(id, 10, 5); err != nil {
				return err
			}
		}
		machine := DispatchMachineBorrowed(&durable)
		claims := []ClaimedRelayCommand{*plan.Claim}
		stage := dsLast(DispatchStep(&machine, DispatchEventClaimReady{Claims: claims})).(DispatchEffectPersist)
		if durable.Dispatches[id].State != RelayDispatchStatePending || stage.Snapshot.Dispatches[id].State != RelayDispatchStateInFlight {
			return fmt.Errorf("%s staged outside claim", id)
		}
		machine = machine.DetachClaim()
		success := !s.rollback || m.mutant == "release-on-failure"
		result := dsLast(DispatchStep(&machine, DispatchEventCommitted{Success: success}))
		if m.mutant == "drop-release" {
			result = nil
		}
		var expected DispatchEffect
		if !s.rollback {
			expected = DispatchEffectSendToHarness{Claims: []ClaimedRelayCommand{*want.Claim}}
		}
		if !reflect.DeepEqual(result, expected) {
			return fmt.Errorf("%s claim reply %s want %s", id, dmJSON(result), dmJSON(expected))
		}
	}
	return nil
}

func (m dmLifecycleModel) system() *modelcheck.System[dmLifecycleState] {
	return modelcheck.New(dmLifecycleState{}).Actor(m).Invariant("local_claim", m.check)
}

func TestLocalLifecycleClaimsFollowPublication(t *testing.T) {
	t.Parallel()
	sys := dmLifecycleModel{}.system().Acyclic("settles")
	sys.Reachable("failed_pending_close", func(s dmLifecycleState) bool { return s.pending && !s.blocked && s.rollback && s.steer == "settling" })
	dmCheck(t, sys, "failed_pending_close")
}

func TestLocalLifecycleMutantsAreCaught(t *testing.T) {
	t.Parallel()
	for _, mutant := range []string{
		"wrong-order", "ignore-barrier", "ignore-settling", "ignore-uncertain", "barrier-before-refusal",
		"restart-pending", "skip-start", "stall-close", "stall-preserving", "release-on-failure", "drop-release",
	} {
		t.Run(mutant, func(t *testing.T) {
			t.Parallel()
			dmMutantCheck(t, dmLifecycleModel{mutant}.system(), "local_claim")
		})
	}
}

// Replay, drop and early release are distinct. A sealed cut still holds
// output until the barrier ends. An old release must never free a new cut.
type dmHeldState struct{ cut, close string }

func (s dmHeldState) Clone() dmHeldState { return s }
func (s dmHeldState) Key() string        { return s.cut + "/" + s.close }

type dmHeldModel struct{ mutant string }

func (dmHeldModel) Name() string { return "held" }
func (dmHeldModel) Moves(s dmHeldState) iter.Seq2[string, dmHeldState] {
	return func(yield func(string, dmHeldState) bool) {
		var cuts []string
		switch s.cut {
		case "":
			cuts = []string{"starting", "orphan-ready"}
		case "starting":
			cuts = []string{"ready"}
		case "ready":
			cuts = []string{"released", "ended"}
		case "ended":
			cuts = []string{"next"}
		}
		for _, cut := range cuts {
			if !yield(cut, dmHeldState{cut, s.close}) {
				return
			}
		}
		if s.close == "" && s.cut == "ready" {
			yield("seal", dmHeldState{s.cut, "accepted"})
		} else if s.close == "accepted" && s.cut == "released" {
			yield("finish", dmHeldState{s.cut, "done"})
		}
	}
}

func (m dmHeldModel) check(s dmHeldState) error {
	v := NewRelaySnapshot("held")
	var ended *string
	switch s.cut {
	case "starting":
		v.CheckpointBarrier = new("cut")
	case "orphan-ready":
		v.CheckpointReadyThrough = new(uint64(5))
	case "ready", "ended", "next":
		v.CheckpointBarrier, v.CheckpointReadyThrough = new("cut"), new(uint64(5))
		if s.cut != "ready" {
			ended = new("cut")
		}
		if s.cut == "next" {
			v.CheckpointBarrier = new("next")
		}
	}
	if s.close != "" {
		dmAdd(&v, "seal", dmClose(), 6)
		if s.close == "done" {
			v.Dispatches["seal"] = RelayDispatchRecord{Command: dmClose(), State: RelayDispatchStateCompleted}
		}
	}
	if m.mutant == "forget-release" {
		ended = nil
	}
	if m.mutant == "release-next" && s.cut == "next" {
		ended = new("next")
	}
	if m.mutant == "lose-close" {
		delete(v.Dispatches, "seal")
	}
	if m.mutant == "early-ready" && s.cut == "starting" {
		v.CheckpointReadyThrough = new(uint64(5))
	}
	if m.mutant == "orphan-holds" && s.cut == "orphan-ready" {
		v.CheckpointBarrier = new("gone")
	}
	held, sealed := s.cut == "ready" || s.cut == "next", s.close == "accepted"
	want := ReplayHeldWrites
	if held {
		want = KeepHeldWrites
	} else if sealed {
		want = DropHeldWrites
	}
	got := v.SettleHeldWrites(ended)
	if m.mutant == "drop-early" && sealed {
		got = DropHeldWrites
	}
	if m.mutant == "replay-sealed" && got == DropHeldWrites {
		got = ReplayHeldWrites
	}
	if m.mutant == "drop-completed" && s.close == "done" {
		got = DropHeldWrites
	}
	if v.WorkerWritesHeld(ended) != held || got != want {
		return fmt.Errorf("hold %v disposition %v want %v", held, got, want)
	}

	end := held && !sealed
	if v.EndsCheckpointHold(ended, nil, RelayObservationNotice{}) != end ||
		v.EndsCheckpointHold(ended, new("unknown"), RelayObservationWarning{}) != end {
		return fmt.Errorf("unowned publication should end hold: %t", end)
	}
	for _, c := range []struct {
		id      string
		command RelayCommand
	}{
		{"begin", RelayCommandBeginCheckpoint{}},
		{"complete", RelayCommandCompleteCheckpoint{}},
		{"release", RelayCommandReleaseCheckpoint{}},
		{"close", dmClose()},
		{"ordinary", dmPrompt()},
	} {
		// A completed control isolates the lookup from the pending-close guard.
		v.Dispatches[c.id] = RelayDispatchRecord{Command: c.command, State: RelayDispatchStateCompleted}
		published := v.EndsCheckpointHold(ended, &c.id, RelayObservationCommandCompleted{CommandID: c.id})
		// Queueing supplies its own command even if a conflicting entry exists.
		other := RelayCommand(RelayCommandBeginCheckpoint{})
		if c.id != "ordinary" {
			other = dmPrompt()
		}
		v.Dispatches[c.id] = RelayDispatchRecord{Command: other, State: RelayDispatchStateCompleted}
		queued := v.EndsCheckpointHold(ended, &c.id, RelayObservationCommandQueued{CommandID: c.id, Command: c.command})
		if m.mutant == "stored-"+c.id {
			published = end
		}
		if m.mutant == "queue-"+c.id {
			queued = end
		}
		if m.mutant == "guard-ordinary" && c.id == "ordinary" {
			queued = false
		}
		wantEnd := end && c.id == "ordinary"
		if published != wantEnd || queued != wantEnd {
			return fmt.Errorf("%s stored=%v queued=%v want %v", c.id, published, queued, wantEnd)
		}
	}
	return nil
}

func (m dmHeldModel) system() *modelcheck.System[dmHeldState] {
	return modelcheck.New(dmHeldState{}).Actor(m).Invariant("cut_ownership", m.check)
}

func TestCheckpointHoldFollowsCutAndSeal(t *testing.T) {
	t.Parallel()
	sys := dmHeldModel{}.system().Acyclic("settles")
	sys.Reachable("sealed_release", func(s dmHeldState) bool { return s.close == "accepted" && s.cut == "released" })
	sys.Reachable("new_cut", func(s dmHeldState) bool { return s.cut == "next" && s.close == "" })
	dmCheck(t, sys, "sealed_release", "new_cut")
}

func TestCheckpointHoldMutantsAreCaught(t *testing.T) {
	t.Parallel()
	for _, mutant := range []string{
		"forget-release", "release-next", "lose-close", "early-ready", "orphan-holds",
		"drop-early", "replay-sealed", "drop-completed", "guard-ordinary",
		"queue-begin", "queue-complete", "queue-release", "queue-close",
		"stored-begin", "stored-complete", "stored-release", "stored-close",
	} {
		t.Run(mutant, func(t *testing.T) {
			t.Parallel()
			dmMutantCheck(t, dmHeldModel{mutant}.system(), "cut_ownership")
		})
	}
}

func TestCheckpointDefersOnlyOutput(t *testing.T) {
	t.Parallel()
	for _, obs := range []RelayObservation{
		RelayObservationNotice{}, RelayObservationWarning{}, RelayObservationSessionUpdate{},
		RelayObservationNativeAgent{Event: NativeAgentEventUpdate{}},
	} {
		if !ObservationCanWait(obs) {
			t.Errorf("unexpected immediate output %T", obs)
		}
	}
	if ObservationCanWait(RelayObservationNativeAgent{Event: NativeAgentEventDisconnected{}}) || ObservationCanWait(RelayObservationCommandStarted{}) {
		t.Error("deferred a state change")
	}
	v := NewRelaySnapshot("hold")
	update := goalUpdate(t, `{"jetbrains":{"air":{"goal":{"objective":"finish","status":"active","createdAt":12,"tokensUsed":42,"tokenBudget":100}}}}`)
	noProbe := func(*acpschema.SessionUpdate) bool {
		t.Fatal("probed turn before validating goal change")
		return false
	}
	if wait, err := v.SessionUpdateCanWait(update, noProbe); err != nil || wait || v.Goal.Active() {
		t.Fatalf("changed goal: wait %v err %v", wait, err)
	}
	if wait, err := v.SessionUpdateCanWait(goalUpdate(t, `{"mjGoalCapability":false}`), noProbe); err == nil || wait {
		t.Fatal("deferred invalid goal")
	}
	if _, err := v.Goal.Apply(update); err != nil {
		t.Fatal(err)
	}
	for _, opens := range []bool{false, true} {
		wait, err := v.SessionUpdateCanWait(update, func(*acpschema.SessionUpdate) bool { return opens })
		if err != nil || wait == opens {
			t.Fatalf("unchanged goal, opens=%v wait=%v err=%v", opens, wait, err)
		}
	}
}

// Race the original acknowledgement against lease replacement, turn exit
// and quiescence. A legacy journal lease can be returned but never supplies
// the current process's acknowledgement.
type dmLeaseState struct {
	route, owner, turn string
	quiesced           bool
}

func (s dmLeaseState) Clone() dmLeaseState { return s }
func (s dmLeaseState) Key() string         { return fmt.Sprint(s) }

type dmLeaseModel struct{ mutant string }

func (dmLeaseModel) Name() string { return "mailbox" }

func (dmLeaseModel) Moves(s dmLeaseState) iter.Seq2[string, dmLeaseState] {
	return func(yield func(string, dmLeaseState) bool) {
		if s.route == "" {
			for _, route := range []string{"acp", "hook", "mixed", "context"} {
				if !yield(route, dmLeaseState{route: route, owner: "local", turn: "active"}) {
					return
				}
			}
			return
		}
		if s.owner == "local" {
			for _, owner := range []string{"released", "replacement", "legacy"} {
				if owner == "legacy" && s.route == "acp" {
					continue
				}
				next := s
				next.owner = owner
				if !yield(owner, next) {
					return
				}
			}
		}
		if s.route == "acp" {
			next := s
			switch s.turn {
			case "active":
				next.turn = ""
				yield("end", next)
			case "":
				next.turn = "other"
				yield("next", next)
			}
		} else if !s.quiesced {
			s.quiesced = true
			yield("quiesce", s)
		}
	}
}

func dmBoundarySnapshot() RelaySnapshot {
	v := NewRelaySnapshot("lease")
	v.ActivePrompt = &ActiveRelayPrompt{CommandID: "active"}
	dmAdd(&v, "prompt", dmPrompt(), 1)
	dmAdd(&v, "steer", dsSteer(), 2)
	setDispatchState(&v, "steer", RelayDispatchStatePending)
	v.Steering = &SteeringOperation{CommandID: "steer", ActivePromptID: "active", QueuedPromptID: "prompt", Status: SteeringStatusPending}
	return v
}

func (m dmLeaseModel) check(s dmLeaseState) error {
	if s.route == "" {
		return nil
	}
	v := NewRelaySnapshot("lease")
	if s.turn != "" {
		v.ActivePrompt = &ActiveRelayPrompt{CommandID: s.turn}
	}
	keys := []string{"z", "a"}
	events := []MailboxEvent{
		{Key: "z", Source: "operator", Body: MailboxEventBodyPlainText{Text: "first"}},
		{Key: "a", Source: "operator", Body: MailboxEventBodyPlainText{Text: "second"}},
	}
	if s.route == "context" {
		keys, events = []string{}, nil
	}
	lease := MailboxHookLease{LeaseID: "old", HookEvent: "PostToolBatch", Events: slices.Clone(events)}
	want := RelayObservationMailboxEventsDelivered{Path: MailboxDeliveryPathToolHook, HookEvent: ptrTo("PostToolBatch"), Events: events, EventKeys: keys}
	var commandID *string
	if s.route == "mixed" || s.route == "context" {
		v = dmBoundarySnapshot()
		target, text, ok := v.PendingHookSteering()
		if !ok || text != "original" {
			return fmt.Errorf("lost queued text %q", text)
		}
		lease.Steering = &target
		want.Steering = &MailboxHookSteering{CommandID: "steer", ActivePromptID: "active", QueuedPromptID: "prompt"}
		commandID = ptrTo("steer")
	}
	v.PendingMailboxEvents = slices.Clone(events)
	var local *MailboxHookLease
	switch s.owner {
	case "replacement":
		lease.LeaseID = "new"
		fallthrough
	case "local":
		local = &lease
	case "legacy":
		v.MailboxHookLease = &lease
		v.PendingMailboxEvents = nil
		if m.mutant == "ack-legacy" {
			local = &lease
		}
	}
	reason := MailboxHookLeaseReturnReasonWorkerRestart
	returned := v.MailboxHookLeaseReturn(reason)
	if m.mutant == "forget-return" {
		returned = nil
	}
	var expected *RelayObservationMailboxHookLeaseReturned
	if s.owner == "legacy" {
		expected = &RelayObservationMailboxHookLeaseReturned{LeaseID: "old", Reason: reason}
	}
	if !reflect.DeepEqual(returned, expected) {
		return fmt.Errorf("lease return %v want %v", returned, expected)
	}

	var ack DispatchEffectMailboxAck
	if s.route == "acp" {
		event := DispatchEventAckMailboxSteer{LeaseID: "old", ActivePromptID: "active"}
		if local != nil {
			event.HeldID, event.Events = &local.LeaseID, local.Events
		}
		if m.mutant == "wrong-acp-id" {
			event.HeldID = ptrTo("old")
		}
		ack = dsStep(&v, event).(DispatchEffectMailboxAck)
		want.Path, want.HookEvent, want.PromptCommandID = MailboxDeliveryPathSteering, nil, ptrTo("active")
	} else {
		event := DispatchEventAckMailboxHook{LeaseID: "old", Local: local, Quiesced: s.quiesced}
		if m.mutant == "ignore-quiescence" {
			event.Quiesced = false
		}
		if m.mutant == "wrong-hook-id" && s.owner == "replacement" {
			event.LeaseID = "new"
		}
		ack = dsStep(&v, event).(DispatchEffectMailboxAck)
	}
	if m.mutant == "retain-stale" {
		ack.ReleaseStale = false
	}
	if m.mutant == "drop-command" {
		ack.CommandID = nil
	}
	if d := ack.Delivery; d != nil {
		switch m.mutant {
		case "reverse":
			slices.Reverse(d.EventKeys)
		case "use-durable":
			d.LeaseID = ptrTo("old")
		case "lose-context":
			d.Steering = nil
		case "borrow-events":
			d.Events = lease.Events
		}
	}
	// A later local lease edit must not rewrite a prepared delivery.
	if len(lease.Events) > 0 {
		lease.Events[0].Key = "changed"
	}
	lease.HookEvent = "changed"
	if lease.Steering != nil {
		lease.Steering.CommandID = "changed"
	}
	if s.quiesced {
		if ack.Err == nil || ack.Err.Error() != "relay session is quiescing" {
			return fmt.Errorf("quiescence: %v", ack.Err)
		}
		ack.Err = nil
	} else if s.owner == "local" && s.turn == "active" {
		if !reflect.DeepEqual(ack.CommandID, commandID) || !reflect.DeepEqual(ack.Delivery, &want) || ack.ReleaseStale || ack.Err != nil {
			return fmt.Errorf("delivery %+v command %v want %+v command %v", ack.Delivery, ack.CommandID, want, commandID)
		}
		d := ack.Delivery
		if err := v.ApplyMailboxEventsDelivered(d.EventKeys, d.Path, d.PromptCommandID, d.HookEvent, d.Events, d.LeaseID, d.Steering, 3, nil); err != nil {
			return err
		}
		if len(v.PendingMailboxEvents) != 0 || (commandID != nil && len(v.QueuedPrompts) != 0) {
			return fmt.Errorf("delivery left pending input")
		}
		return nil
	}
	stale := s.owner == "local" && s.turn != "active"
	if ack != (DispatchEffectMailboxAck{ReleaseStale: stale}) {
		return fmt.Errorf("ack %+v want only release=%v", ack, stale)
	}
	return nil
}

func (m dmLeaseModel) system() *modelcheck.System[dmLeaseState] {
	return modelcheck.New(dmLeaseState{}).Actor(m).Invariant("lease_ownership", m.check)
}

func TestMailboxAckFollowsLeaseOwnership(t *testing.T) {
	t.Parallel()
	sys := dmLeaseModel{}.system().Acyclic("settles")
	sys.Reachable("stale_turn", func(s dmLeaseState) bool { return s.turn == "other" && s.owner == "local" })
	sys.Reachable("quiesced_replacement", func(s dmLeaseState) bool { return s.quiesced && s.owner == "replacement" })
	sys.Reachable("legacy_context", func(s dmLeaseState) bool { return s.route == "context" && s.owner == "legacy" })
	dmCheck(t, sys, "stale_turn", "quiesced_replacement", "legacy_context")
}

func TestMailboxAckMutantsAreCaught(t *testing.T) {
	t.Parallel()
	for _, mutant := range []string{"ack-legacy", "forget-return", "wrong-acp-id", "ignore-quiescence", "wrong-hook-id", "retain-stale", "drop-command", "reverse", "use-durable", "lose-context", "borrow-events"} {
		t.Run(mutant, func(t *testing.T) {
			t.Parallel()
			dmMutantCheck(t, dmLeaseModel{mutant}.system(), "lease_ownership")
		})
	}
}

// A new hook offer is stricter than returning a steer at turn end. In
// particular, cancellation blocks new input but must not strand a steer.
func TestBoundarySteerOfferAndReturn(t *testing.T) {
	t.Parallel()
	target := MailboxHookSteering{CommandID: "steer", ActivePromptID: "active", QueuedPromptID: "prompt"}
	for _, block := range []string{"ready", "acp", "other-turn", "absent", "uncertain", "missing", "kind", "active", "queued", "cancelling", "head", "nontext", "waiting", "sent"} {
		v := dmBoundarySnapshot()
		lease := MailboxHookLease{Steering: ptrTo(target)}
		event := DispatchEventBoundaryTurnEnded{ActivePromptID: "active", Lease: &lease}
		switch block {
		case "acp":
			event.UsesACP = true
		case "other-turn":
			event.ActivePromptID = "other"
		case "absent":
			v.Steering = nil
		case "uncertain":
			v.Steering.Status = SteeringStatusUnconfirmed
		case "missing":
			delete(v.Dispatches, "steer")
		case "kind", "active", "queued":
			d := v.Dispatches["steer"]
			switch block {
			case "kind":
				d.Command = dmPrompt()
			case "active":
				d.Command = RelayCommandSteer{ActivePromptID: "other", QueuedPromptID: "prompt"}
			case "queued":
				d.Command = RelayCommandSteer{ActivePromptID: "active", QueuedPromptID: "other"}
			}
			v.Dispatches["steer"] = d
		case "cancelling":
			v.CancellingPromptID = ptrTo("active")
		case "head":
			v.QueuedPrompts = slices.Insert(v.QueuedPrompts, 0, QueuedRelayPrompt{CommandID: "other"})
		case "nontext":
			v.Dispatches["prompt"] = RelayDispatchRecord{Command: RelayCommandPrompt{}}
		case "waiting":
			setDispatchState(&v, "steer", RelayDispatchStateQueued)
		case "sent":
			setDispatchState(&v, "steer", RelayDispatchStateInFlight)
		}
		_, _, offered := v.PendingHookSteering()
		if offered != (block == "ready" || block == "acp" || block == "other-turn") {
			t.Errorf("%s: offer=%v", block, offered)
		}
		got := dsStep(&v, event).(DispatchEffectBoundarySteer)
		switch block {
		case "acp", "other-turn", "absent", "uncertain":
			if got != (DispatchEffectBoundarySteer{}) {
				t.Errorf("%s: unexpected return %+v", block, got)
			}
		case "missing", "kind", "active", "queued":
			message := "boundary steer command changed before its turn ended"
			if block == "missing" {
				message = "boundary steer command disappeared before its turn ended"
			}
			if got.Err == nil || got.Err.Error() != message || got.Steering != nil || got.ReturnLease {
				t.Errorf("%s: bad refusal %+v", block, got)
			}
		default:
			if got.Err != nil || got.Steering == nil || *got.Steering != target || !got.ReturnLease {
				t.Errorf("%s: lost lease return %+v", block, got)
				continue
			}
			done, start, err := v.BoundarySteerCompletion(*got.Steering)
			if block == "sent" {
				if err == nil || err.Error() != "boundary steer command is not pending at its turn end" {
					t.Errorf("in flight: %v", err)
				}
				continue
			}
			want := RelayObservationCommandCompleted{Command: ptrTo(RelayCommandKindSteer), CommandID: "steer", Outcome: RelayCommandOutcomeSteeringReturned{QueuedCommandID: "prompt"}}
			if err != nil || start != (block == "waiting") || !reflect.DeepEqual(done, want) {
				t.Errorf("%s: completion %+v start %v err %v", block, done, start, err)
			}
		}
	}
}

func TestBoundarySteerReturnsOnlyItsOwnLease(t *testing.T) {
	t.Parallel()
	v := dmBoundarySnapshot()
	for _, other := range []*MailboxHookSteering{
		nil,
		{CommandID: "other", ActivePromptID: "active", QueuedPromptID: "prompt"},
		{CommandID: "steer", ActivePromptID: "other", QueuedPromptID: "prompt"},
		{CommandID: "steer", ActivePromptID: "active", QueuedPromptID: "other"},
	} {
		event := DispatchEventBoundaryTurnEnded{ActivePromptID: "active", Lease: &MailboxHookLease{Steering: other}}
		got := dsStep(&v, event).(DispatchEffectBoundarySteer)
		if got.Err != nil || got.Steering == nil || got.ReturnLease {
			t.Errorf("unrelated lease %+v: %+v", other, got)
		}
	}
}

// Queueing input and returning a hook lease can happen in either order.
// At each cut, reserve a steer and offer the remaining mail to a prompt.
type dmMailClaimState struct {
	route, hook     string
	queued, expired bool
}

func (s dmMailClaimState) Clone() dmMailClaimState { return s }
func (s dmMailClaimState) Key() string             { return fmt.Sprint(s) }

type dmMailClaimModel struct{ mutant string }

func (dmMailClaimModel) Name() string { return "claim" }
func (dmMailClaimModel) Moves(s dmMailClaimState) iter.Seq2[string, dmMailClaimState] {
	return func(yield func(string, dmMailClaimState) bool) {
		if s.route == "" {
			for _, route := range []string{"whole", "tool", "turn", "off"} {
				for _, hook := range []string{"local", "legacy"} {
					if !yield(route+" "+hook, dmMailClaimState{route: route, hook: hook}) {
						return
					}
				}
			}
			return
		}
		if !s.queued {
			next := s
			next.queued = true
			if !yield("queue", next) {
				return
			}
		}
		if !s.expired {
			s.expired = true
			yield("expire", s)
		}
	}
}

func (m dmMailClaimModel) check(s dmMailClaimState) error {
	if s.route == "" {
		return nil
	}
	user := MailboxEventBodySessionMessage{From: Sender{Type: SenderUser}, Text: "user"}
	first := MailboxEvent{Key: "z", Wake: true, Body: user}
	parent := MailboxEvent{Key: "parent", Wake: true, Body: MailboxEventBodyParentMessage{Text: "parent"}}
	peer := MailboxEvent{Key: "peer", Body: MailboxEventBodyPlainText{Text: "peer"}}
	last := MailboxEvent{Key: "a", Body: user}
	all := []MailboxEvent{first, parent, peer, last}
	v := NewRelaySnapshot("claim")
	v.ActivePrompt = &ActiveRelayPrompt{CommandID: "active"}
	if s.queued {
		dmAdd(&v, "queued", dmPrompt(), 1)
	}
	hook := &MailboxHookLease{LeaseID: "hook", Events: []MailboxEvent{first}}
	local := LocalMailboxLeases{}
	v.PendingMailboxEvents = slices.Clone(all)
	if s.hook == "legacy" {
		v.MailboxHookLease = hook
		v.PendingMailboxEvents = v.PendingMailboxEvents[1:]
		if s.expired {
			if err := v.ApplyMailboxHookLeaseReturned("hook"); err != nil {
				return err
			}
		}
	} else if !s.expired {
		local.Hook = hook
	}

	codex := s.route == "tool" || s.route == "turn"
	event := DispatchEventSelectMailboxSteer{
		Leases: local, WholeBatch: s.route == "whole" && v.WholeMailboxSteerAllowed(""),
		Codex: codex, CodexParent: s.route == "tool",
	}
	switch m.mutant {
	case "ignore-hook":
		event.Leases.Hook = nil
	case "ignore-queue":
		event.WholeBatch = s.route == "whole"
	case "lose-parent":
		event.CodexParent = false
	case "parent-always":
		event.CodexParent = true
	}
	got := dsStep(&v, event).(DispatchEffectMailboxSteer)
	switch m.mutant {
	case "quiet":
		if codex && len(got.Events) == 0 {
			got.Events = []MailboxEvent{last}
		}
	case "reverse":
		slices.Reverse(got.Events)
	case "peer":
		if codex {
			got.Events = append(got.Events, peer)
		}
	}
	// Derive expected batches from the fixture, independently of production
	// classification and key filtering.
	var steer, prompt []MailboxEvent
	switch {
	case s.route == "whole" && s.expired && !s.queued:
		steer = all
	case codex:
		prompt = []MailboxEvent{peer}
		if s.expired {
			steer = append(steer, first)
		}
		if s.route == "tool" && !s.queued {
			steer = append(steer, parent)
		}
		if len(steer) > 0 {
			steer = append(steer, last)
		} else {
			prompt = append(prompt, last)
		}
	case s.expired:
		prompt = all
	default:
		prompt = all[1:]
	}
	want := DispatchEffectMailboxSteer{Events: steer}
	if len(steer) > 0 {
		want.ActivePromptID = "active"
	}
	if !reflect.DeepEqual(got, want) {
		return fmt.Errorf("steer %+v want %+v", got, want)
	}

	local.Steer = got.Events
	dmAdd(&v, "prompt", dmPrompt(), 2)
	setDispatchState(&v, "prompt", RelayDispatchStatePending)
	v.FrozenPromptContexts = map[string]string{"prompt": "frozen"}
	selection := DispatchEventSelectClaims{Maximum: 1, Codex: codex, Leases: local}
	switch m.mutant {
	case "forget-steer":
		selection.Leases.Steer = nil
	case "forget-hook":
		selection.Leases.Hook = nil
	case "capture-parent":
		selection.Codex = false
	}
	selected := dsStep(&v, selection).(DispatchEffectClaimable)
	if len(selected.Claims) != 1 || selected.Claims[0].CommandID != "prompt" {
		return fmt.Errorf("missing prompt claim")
	}
	var delivery *RelayObservationMailboxEventsDelivered
	context := "frozen"
	if len(prompt) > 0 {
		var keys []string
		for _, e := range prompt {
			keys = append(keys, e.Key)
		}
		delivery = &RelayObservationMailboxEventsDelivered{EventKeys: keys, Path: MailboxDeliveryPathPrompt, PromptCommandID: ptrTo("prompt"), Events: prompt}
		context = RenderMailboxEvents(prompt) + "\n\nfrozen"
	}
	if !reflect.DeepEqual(selected.Mailbox, delivery) {
		return fmt.Errorf("prompt delivery %+v want %+v", selected.Mailbox, delivery)
	}
	if d := selected.Mailbox; d != nil && m.mutant != "skip-write" {
		if err := v.ApplyMailboxEventsDelivered(d.EventKeys, d.Path, d.PromptCommandID, d.HookEvent, d.Events, d.LeaseID, d.Steering, 3, nil); err != nil {
			return err
		}
	}
	claim := v.PrepareClaim(selected.Claims[0], true)
	if claim.HiddenPromptContext == nil || *claim.HiddenPromptContext != context {
		return fmt.Errorf("claim lost published or frozen context")
	}
	return nil
}

func (m dmMailClaimModel) system() *modelcheck.System[dmMailClaimState] {
	return modelcheck.New(dmMailClaimState{}).Actor(m).Invariant("exclusive_capture", m.check)
}

func TestMailboxClaimAcrossHookExpiry(t *testing.T) {
	t.Parallel()
	sys := dmMailClaimModel{}.system().Acyclic("settles")
	sys.Reachable("shared", func(s dmMailClaimState) bool {
		return s.route == "tool" && s.hook == "local" && !s.queued && !s.expired
	})
	sys.Reachable("returned", func(s dmMailClaimState) bool { return s.route == "whole" && s.hook == "legacy" && s.expired })
	sys.Reachable("queued", func(s dmMailClaimState) bool { return s.route == "turn" && s.queued && s.expired })
	dmCheck(t, sys, "shared", "returned", "queued")
}

func TestMailboxClaimMutantsAreCaught(t *testing.T) {
	t.Parallel()
	for _, mutant := range []string{"ignore-hook", "ignore-queue", "lose-parent", "parent-always", "quiet", "reverse", "peer",
		"forget-steer", "forget-hook", "capture-parent", "skip-write"} {
		t.Run(mutant, func(t *testing.T) {
			t.Parallel()
			dmMutantCheck(t, dmMailClaimModel{mutant}.system(), "exclusive_capture")
		})
	}
}

func TestMailboxSteerPreflightAndRelease(t *testing.T) {
	t.Parallel()
	for _, block := range []string{"ready", "checkpoint-only", "unconfigured", "move", "barrier", "queued", "close", "idle", "leased", "blocked"} {
		v := NewRelaySnapshot("preflight")
		v.ActivePrompt = &ActiveRelayPrompt{CommandID: "active"}
		check := MailboxSteerPreflight{AcpConfigured: true, BlockedPromptID: "prior"}
		switch block {
		case "checkpoint-only":
			check.CheckpointOnly = true
		case "unconfigured":
			check.AcpConfigured = false
		case "move":
			v.InPlaceMoveHold = &InPlaceMoveHold{}
		case "barrier":
			v.CheckpointBarrier = ptrTo("cut")
		case "queued":
			dmAdd(&v, "cut", RelayCommandBeginCheckpoint{}, 1)
		case "close":
			dmAdd(&v, "close", dmClose(), 1)
		case "idle":
			v.ActivePrompt = nil
		case "leased":
			check.SteerLeased = true
		case "blocked":
			check.BlockedPromptID = "active"
		}
		if v.CanClaimMailboxSteer(check) != (block == "ready") {
			t.Errorf("incorrect preflight for %s", block)
		}
		for _, request := range []string{"", "lease", "stale"} {
			for _, turn := range []string{"active", "prior"} {
				release, suppress := v.MailboxSteerRelease(request, "lease", turn)
				want := request != "stale"
				if release != want || suppress != (want && block != "idle" && turn == "active") {
					t.Errorf("%s request %q turn %s: release %v suppress %v", block, request, turn, release, suppress)
				}
			}
		}
	}
}

func TestMailboxCaptureHonorsClaimLimitAndExistingContext(t *testing.T) {
	t.Parallel()
	v := NewRelaySnapshot("capture")
	wake := GeneratedPromptMailboxWake.CommandID("restored")
	for i, id := range []string{wake, "first", "second"} {
		dmAdd(&v, id, dmPrompt(), uint64(i+1))
		setDispatchState(&v, id, RelayDispatchStatePending)
	}
	v.PendingMailboxEvents = []MailboxEvent{{Key: "mail", Body: MailboxEventBodyPlainText{Text: "quiet"}}}
	check := func(codex bool, limit int, want string) {
		t.Helper()
		result := dsStep(&v, DispatchEventSelectClaims{Maximum: limit, Codex: codex}).(DispatchEffectClaimable)
		if want == "" {
			if result.Mailbox != nil {
				t.Errorf("unexpected capture %+v", result.Mailbox)
			}
		} else if result.Mailbox == nil || result.Mailbox.PromptCommandID == nil || *result.Mailbox.PromptCommandID != want {
			t.Errorf("capture %+v want %s", result.Mailbox, want)
		}
	}
	check(false, 1, wake)
	check(true, 1, "")
	check(true, 3, "first")
	v.MailboxPromptContexts = map[string]string{"first": ""}
	check(true, 3, "")
}

func TestMailboxPartitionSeparatesBorrowedAndOwnedEvents(t *testing.T) {
	t.Parallel()
	v := NewRelaySnapshot("partition")
	v.PendingMailboxEvents = []MailboxEvent{
		{Key: "steer"}, {Key: "hook"}, {Key: "legacy"},
		{Key: "parent", Body: MailboxEventBodyParentMessage{Text: "parent"}},
		{Key: "copy", Body: MailboxEventBodyOperatorAway{OpenCards: []string{"card"}}},
	}
	local := LocalMailboxLeases{Steer: []MailboxEvent{{Key: "steer"}}, Hook: &MailboxHookLease{Events: []MailboxEvent{{Key: "hook"}}}}
	v.MailboxHookLease = &MailboxHookLease{Events: []MailboxEvent{{Key: "legacy"}}}
	if got := MailboxEventKeys(v.PendingMailboxPartition(local, ptrTo(true))); !slices.Equal(got, []string{"parent"}) {
		t.Fatalf("parent partition %v", got)
	}
	got := v.PendingMailboxPartition(local, nil)
	if !slices.Equal(MailboxEventKeys(got), []string{"parent", "copy"}) {
		t.Fatalf("all partition %v", got)
	}
	got[1].Body.(MailboxEventBodyOperatorAway).OpenCards[0] = "changed"
	if v.PendingMailboxEvents[4].Body.(MailboxEventBodyOperatorAway).OpenCards[0] != "card" {
		t.Fatal("claim borrowed nested pending data")
	}
}

// Probe admission and its continuation at every cut of a shell completion
// racing a reservation release. A durable return restores the first wake
// ahead of a later wake on the opposite side of the Codex partition.
type dmResumeState struct {
	route, lease       string
	released, finished bool
}

func (s dmResumeState) Clone() dmResumeState { return s }
func (s dmResumeState) Key() string          { return fmt.Sprint(s) }

type dmResumeModel struct{ mutant string }

func (dmResumeModel) Name() string { return "resume" }
func (dmResumeModel) Moves(s dmResumeState) iter.Seq2[string, dmResumeState] {
	return func(yield func(string, dmResumeState) bool) {
		if s.route == "" {
			for _, route := range []string{"older", "equal", "younger", "missing-head", "missing-shell", "parent", "peer", "all", "quiet"} {
				for _, lease := range []string{"hook", "legacy", "steer"} {
					if !yield(route+" "+lease, dmResumeState{route: route, lease: lease}) {
						return
					}
				}
			}
			return
		}
		if !s.released {
			next := s
			next.released = true
			if !yield("release", next) {
				return
			}
		}
		if !s.finished {
			s.finished = true
			yield("finish shell", s)
		}
	}
}

func (m dmResumeModel) check(s dmResumeState) error {
	if s.route == "" {
		return nil
	}
	v := NewRelaySnapshot("resume")
	var shell uint64
	queued := true
	switch s.route {
	case "older", "missing-shell":
		shell = 1
	case "equal":
		shell = 2
	case "younger", "missing-head":
		shell = 3
	default:
		queued = false
	}
	if queued {
		dmAdd(&v, "head", dmPrompt(), 2)
		if s.route == "missing-head" {
			delete(v.HandledCommands, "head")
		}
	}
	if !s.finished {
		v.ActiveUserShells = map[string]ActiveUserShell{"shell": {CommandID: "shell"}}
		if s.route != "missing-shell" {
			v.HandledCommands["shell"] = HandledRelayCommand{AcceptedOrdinal: shell}
		}
	}

	parent := MailboxEventBodyParentMessage{Text: "parent"}
	peer := MailboxEventBodyPlainText{Text: "peer"}
	p := MailboxEvent{Key: "p", Body: parent, Wake: s.route != "quiet"}
	q := MailboxEvent{Key: "q", Body: peer, Wake: s.route != "quiet"}
	a := MailboxEvent{Key: "a", Body: parent}
	b := MailboxEvent{Key: "b", Body: peer}
	all := []MailboxEvent{b, p, q, a}
	want := all
	switch s.route {
	case "parent":
		want = []MailboxEvent{p, a}
	case "peer":
		all = []MailboxEvent{a, q, p, b}
		want = []MailboxEvent{q, b}
	}
	v.PendingMailboxEvents = slices.Clone(all)
	if s.lease == "legacy" {
		v.MailboxHookLease = &MailboxHookLease{LeaseID: "lease", Events: v.PendingMailboxEvents[:2]}
		v.PendingMailboxEvents = v.PendingMailboxEvents[2:]
	}
	head, ok := dsStep(&v, DispatchEventPromoteQueued{AcpReady: true}).(DispatchEffectQueuePromotion)
	if !ok {
		return fmt.Errorf("queue did not open")
	}
	event := DispatchEventResumePromotion{
		Promotion:   head,
		Codex:       s.route != "all",
		HookLeased:  s.lease == "hook" && !s.released,
		SteerLeased: s.lease == "steer" && !s.released,
	}
	if s.lease == "legacy" && s.released && m.mutant != "stale" {
		if err := v.ApplyMailboxHookLeaseReturned("lease"); err != nil {
			return err
		}
	}

	m.mutate(s, &v, &event)
	next := dsStep(&v, event)
	if queued {
		if !s.finished && (s.route == "older" || s.route == "missing-head") {
			if next != nil {
				return fmt.Errorf("older shell bypassed by %T", next)
			}
		} else if start, ok := next.(DispatchEffectQueuePromotion); !ok || start.CommandID == nil || *start.CommandID != "head" {
			return fmt.Errorf("expected start of head, got %+v", next)
		}
		return nil
	}
	if !s.released || s.route == "quiet" {
		if next != nil {
			return fmt.Errorf("unexpected activity probe %T", next)
		}
		return nil
	}
	check, ok := next.(DispatchEffectCheckMailboxWake)
	if !ok {
		return fmt.Errorf("missing wake probe")
	}
	facts := ActivityFacts{Execution: RelayExecutionStateIdle, ActiveUserShells: len(v.ActiveUserShells)}
	if m.mutant == "ignore-activity" {
		facts.ActiveUserShells = 0
	}
	command := check.Command(&v, facts)
	if !s.finished {
		if command != nil {
			return fmt.Errorf("wake during shell")
		}
		return nil
	}
	if command == nil {
		return fmt.Errorf("missing wake")
	}
	if m.mutant == "reverse" {
		slices.Reverse(command.Events)
	}
	if !reflect.DeepEqual(command.Events, want) {
		return fmt.Errorf("wake %v want %v", MailboxEventKeys(command.Events), MailboxEventKeys(want))
	}
	offline := facts
	offline.AcpReady = ptrTo(false)
	if check.Command(&v, offline) != nil {
		return fmt.Errorf("wake before ACP readiness")
	}
	// Isolate the second cancellation check from the pre-expiry guard.
	if m.mutant != "ignore-cancel" {
		v.CancellingPromptID = ptrTo("prior")
	}
	if check.Command(&v, facts) != nil {
		return fmt.Errorf("wake while cancelling")
	}
	return nil
}

func (m dmResumeModel) mutate(s dmResumeState, v *RelaySnapshot, event *DispatchEventResumePromotion) {
	switch m.mutant {
	case "ignore-hook":
		event.HookLeased = false
	case "ignore-steer":
		event.SteerLeased = false
	case "ignore-legacy":
		v.MailboxHookLease = nil
	case "ignore-shell":
		v.ActiveUserShells = nil
	case "equal-blocks":
		if s.route == "equal" {
			v.HandledCommands["shell"] = HandledRelayCommand{AcceptedOrdinal: 1}
		}
	case "missing-head-zero":
		if s.route == "missing-head" {
			v.HandledCommands["head"] = HandledRelayCommand{}
		}
	case "missing-shell-zero":
		if s.route == "missing-shell" {
			v.HandledCommands["shell"] = HandledRelayCommand{}
		}
	case "drop-head":
		event.Promotion.CommandID = nil
	case "unpartitioned":
		event.Codex = false
	case "quiet-wakes":
		if s.route == "quiet" {
			v.PendingMailboxEvents[0].Wake = true
		}
	}
}

func (m dmResumeModel) system() *modelcheck.System[dmResumeState] {
	return modelcheck.New(dmResumeState{}).Actor(m).Invariant("promotion_after_expiry", m.check)
}

func TestPromotionAfterLeaseExpiry(t *testing.T) {
	t.Parallel()
	sys := dmResumeModel{}.system().Acyclic("settles")
	sys.Reachable("return", func(s dmResumeState) bool {
		return s.lease == "legacy" && s.route == "parent" && s.released && s.finished
	})
	sys.Reachable("overtake", func(s dmResumeState) bool {
		return s.route == "younger" && !s.finished && !s.released
	})
	dmCheck(t, sys, "return", "overtake")
}

func TestPromotionAfterLeaseExpiryMutantsAreCaught(t *testing.T) {
	t.Parallel()
	for _, mutant := range []string{"ignore-hook", "ignore-steer", "ignore-legacy", "ignore-shell", "equal-blocks",
		"missing-head-zero", "missing-shell-zero", "drop-head", "unpartitioned", "quiet-wakes", "stale", "ignore-activity", "reverse", "ignore-cancel"} {
		t.Run(mutant, func(t *testing.T) {
			t.Parallel()
			dmMutantCheck(t, dmResumeModel{mutant}.system(), "promotion_after_expiry")
		})
	}
}

// The two reservations can clear in either order. Once both clear, use
// the selected pin keys in a real wake or delivery fold and offer a sweep.
type dmPinState struct {
	route, cut  string
	steer, hook bool
}

func (s dmPinState) Clone() dmPinState { return s }
func (s dmPinState) Key() string       { return fmt.Sprint(s) }

type dmPinModel struct{ mutant string }

func (dmPinModel) Name() string { return "pins" }
func (dmPinModel) Moves(s dmPinState) iter.Seq2[string, dmPinState] {
	return func(yield func(string, dmPinState) bool) {
		switch {
		case s.route == "":
			for _, route := range []string{"wake", "delivery"} {
				if !yield(route, dmPinState{route: route, steer: true, hook: true}) {
					return
				}
			}
		case s.hook || s.steer:
			if s.hook {
				next := s
				next.hook = false
				if !yield("return hook", next) {
					return
				}
			}
			if s.steer {
				s.steer = false
				yield("release steer", s)
			}
		case s.cut == "":
			for _, cut := range []string{"open", "held", "ready", "spoiled", "other-spoiled", "advanced", "changed-digest", "closing", "closed"} {
				s.cut = cut
				if !yield("publish "+cut, s) {
					return
				}
			}
		}
	}
}

func (m dmPinModel) check(s dmPinState) error {
	if s.route == "" {
		return nil
	}
	finish := SubagentReportKey("parent", "child", nil)
	correction := SubagentUnansweredCorrectionKey("parent", "child", nil)
	keys := []string{correction, "steer", "hook", finish}
	var events []MailboxEvent
	for _, key := range keys {
		events = append(events, MailboxEvent{Key: key, Source: "peer", Wake: true, Body: MailboxEventBodyPlainText{Text: key}})
	}
	var obs RelayObservation = RelayObservationMailboxEventsDelivered{EventKeys: keys, Path: MailboxDeliveryPathToolHook, HookEvent: ptrTo("PostToolBatch")}
	wake := RelayCommandMailboxWake{Events: events}
	if s.route == "wake" {
		obs = RelayObservationCommandQueued{Command: wake}
	}
	local := LocalMailboxLeases{}
	if s.steer && m.mutant != "ignore-steer" {
		local.Steer = events[1:2]
	}
	if s.hook && m.mutant != "ignore-hook" {
		local.Hook = &MailboxHookLease{Events: events[2:3], Steering: &MailboxHookSteering{}}
	}
	if s.cut == "" {
		return m.checkLeases(s, local, obs, []string{correction, finish})
	}

	selected, err := local.FinishedKeysToPin(obs, MailboxAckNone)
	if err != nil {
		return err
	}
	v := NewRelaySnapshot("pins")
	v.PendingMailboxEvents = slices.Clone(events)
	var pins []FinishedKeyPin
	for _, key := range selected {
		pins = append(pins, FinishedKeyPin{EventKey: key, PinID: "new-" + key})
	}
	if s.route == "wake" {
		err = v.ApplyCommandQueued(GeneratedPromptMailboxWake.CommandID("wake"), wake, 0, false, 1, 0, pins)
	} else {
		err = v.ApplyMailboxEventsDelivered(keys, MailboxDeliveryPathToolHook, nil, ptrTo("PostToolBatch"), nil, nil, nil, 1, pins)
	}
	if err != nil {
		return err
	}
	if len(v.PendingMailboxEvents) != 0 || len(v.PinnedFinishedKeys()) != 2 {
		return fmt.Errorf("incorrect published pins %v", v.PinnedFinishedKeys())
	}
	return m.checkSweep(s, &v, finish, correction)
}

func (m dmPinModel) checkLeases(s dmPinState, local LocalMailboxLeases, obs RelayObservation, want []string) error {
	// A disjoint batch can still be pinned. Leave duplicate validation
	// to the journal fold and never reorder or collapse candidate keys.
	disjoint := RelayObservationMailboxEventsDelivered{EventKeys: []string{want[0], want[1], want[0]}}
	if m.mutant == "overlap" {
		disjoint.EventKeys = append(disjoint.EventKeys, "steer")
	}
	keys, err := local.FinishedKeysToPin(disjoint, MailboxAckNone)
	if err != nil || !slices.Equal(keys, []string{want[0], want[1], want[0]}) {
		return fmt.Errorf("disjoint keys %v, %v", keys, err)
	}
	for _, ack := range []MailboxLeaseAck{MailboxAckNone, MailboxAckHook, MailboxAckSteer} {
		owner := ack
		if m.mutant == "no-owner" {
			owner = MailboxAckNone
		}
		got, err := local.FinishedKeysToPin(obs, owner)
		var refusal string
		switch {
		case s.steer && ack != MailboxAckSteer:
			refusal = "mailbox events are leased to ACP steering"
		case s.hook && ack != MailboxAckHook:
			refusal = "mailbox events are leased to a tool hook"
		}
		if m.mutant == "reorder" {
			slices.Reverse(got)
		}
		if m.mutant == "pin-ordinary" && err == nil {
			got = append(got, "hook")
		}
		if refusal != "" {
			if err == nil || err.Error() != refusal || len(got) != 0 {
				return fmt.Errorf("ack %d got %v, %v want %s", ack, got, err, refusal)
			}
		} else if err != nil || !slices.Equal(got, want) {
			return fmt.Errorf("ack %d selected %v, %v want %v", ack, got, err, want)
		}

		// A steering-only delivery can conflict even without keys.
		delivery := RelayObservationMailboxEventsDelivered{Steering: &MailboxHookSteering{}}
		if m.mutant == "lose-steering" {
			delivery.Steering = nil
		}
		got, err = local.FinishedKeysToPin(delivery, owner)
		if s.hook && ack != MailboxAckHook {
			if err == nil || err.Error() != "steering is leased to a tool hook" {
				return fmt.Errorf("ack %d steering conflict %v", ack, err)
			}
		} else if err != nil || len(got) != 0 {
			return fmt.Errorf("unexpected steering-only pins %v, %v", got, err)
		}
	}
	return nil
}

func (m dmPinModel) checkSweep(s dmPinState, v *RelaySnapshot, finish, correction string) error {
	v.LatestOrdinal, v.LatestDigest = 1, "cut"
	var ended, spoiled *string
	switch s.cut {
	case "open":
	case "closing":
		v.Execution = RelayExecutionStateClosing
	case "closed":
		v.Execution = RelayExecutionStateClosed
	default:
		v.CheckpointBarrier = ptrTo("barrier")
		v.CheckpointReadyThrough = ptrTo(uint64(1))
		v.CheckpointReadyDigest = ptrTo("cut")
		ended = ptrTo("barrier")
		switch s.cut {
		case "held":
			ended = ptrTo("prior")
			v.LatestOrdinal++ // isolate the hold from a live cut
		case "spoiled":
			spoiled = ptrTo("barrier")
		case "other-spoiled":
			spoiled = ptrTo("prior")
		case "advanced":
			v.LatestOrdinal++
		case "changed-digest":
			v.LatestDigest = "changed"
		}
	}
	current := FinishedKeyPin{EventKey: finish, PinID: "new-" + finish}
	stale := FinishedKeyPin{EventKey: correction, PinID: "previous"}
	switch m.mutant {
	case "ignore-hold":
		ended = ptrTo("barrier")
	case "ignore-ready":
		spoiled = ptrTo("barrier")
	case "ignore-spoil":
		spoiled = nil
	case "ignore-seal":
		v.Execution = RelayExecutionStateIdle
	case "stale":
		stale.PinID = "new-" + correction
	case "lost-match":
		current.PinID = "previous"
	}
	offer := []FinishedKeyPin{stale, current, current}
	got := v.FinishedKeysToRetire(offer, ended, spoiled)
	switch s.cut {
	case "held", "ready", "other-spoiled", "closing", "closed":
		if len(got) != 0 {
			return fmt.Errorf("retired %v across %s", got, s.cut)
		}
		return nil
	}
	if m.mutant == "duplicate" {
		got = append(got, finish)
	}
	if !slices.Equal(got, []string{finish}) {
		return fmt.Errorf("retirement selected %v want only %s", got, finish)
	}
	v.ApplyFinishedKeysRetired(got)
	if m.mutant == "forget-release" {
		v.ReleasedFinishedKeys = nil
	}
	if len(v.FinishedKeysToRetire(offer, ended, spoiled)) != 0 || len(v.PinnedFinishedKeys()) != 1 || v.DeliveredMailboxEventKeys[finish] != 1 {
		return fmt.Errorf("retirement replay changed deduplication or pin ownership")
	}
	return nil
}

func (m dmPinModel) system() *modelcheck.System[dmPinState] {
	return modelcheck.New(dmPinState{}).Actor(m).Invariant("pin_ownership", m.check)
}

func TestMailboxPinsFollowLeaseAndRetirement(t *testing.T) {
	t.Parallel()
	sys := dmPinModel{}.system().Acyclic("settles")
	sys.Reachable("delivery", func(s dmPinState) bool { return s.route == "delivery" && s.cut == "ready" })
	sys.Reachable("wake", func(s dmPinState) bool { return s.route == "wake" && s.cut == "spoiled" })
	dmCheck(t, sys, "delivery", "wake")
}

func TestMailboxPinMutantsAreCaught(t *testing.T) {
	t.Parallel()
	for _, mutant := range []string{"overlap", "ignore-steer", "ignore-hook", "no-owner", "reorder", "pin-ordinary", "lose-steering",
		"ignore-hold", "ignore-ready", "ignore-spoil", "ignore-seal", "stale", "lost-match", "duplicate", "forget-release"} {
		t.Run(mutant, func(t *testing.T) {
			t.Parallel()
			dmMutantCheck(t, dmPinModel{mutant}.system(), "pin_ownership")
		})
	}
}

// A park question can finish before the harness settles its side of the
// turn. Attribution outlives quietness, but cannot follow a new prompt.
type dmJournalTurnState struct {
	phase       string
	open, rated bool
}

func (s dmJournalTurnState) Clone() dmJournalTurnState { return s }
func (s dmJournalTurnState) Key() string               { return fmt.Sprint(s) }

type dmJournalTurnModel struct{ mutant string }

func (dmJournalTurnModel) Name() string { return "turn" }
func (dmJournalTurnModel) Moves(s dmJournalTurnState) iter.Seq2[string, dmJournalTurnState] {
	return func(yield func(string, dmJournalTurnState) bool) {
		var phases []string
		switch s.phase {
		case "":
			for _, open := range []bool{false, true} {
				for _, rated := range []bool{false, true} {
					if !yield("ask", dmJournalTurnState{phase: "asking", open: open, rated: rated}) {
						return
					}
				}
			}
		case "asking":
			phases = []string{"worked", "tail", "settled"}
		case "worked":
			phases = []string{"settled"}
		case "tail":
			phases = []string{"ordinary", "settled"}
		}
		for _, phase := range phases {
			s.phase = phase
			if !yield(phase, s) {
				return
			}
		}
	}
}

func (m dmJournalTurnModel) check(s dmJournalTurnState) error {
	if s.phase == "" {
		return nil
	}
	v := NewRelaySnapshot("turn")
	question := ParkQuestionCommandID(1)
	v.ActivePrompt = &ActiveRelayPrompt{CommandID: question, StartedAtMs: 12}
	v.HandledCommands[question] = HandledRelayCommand{AcceptedOrdinal: 3}
	v.ApplyHarnessTurnStarted(13, 4)
	var owner *string
	switch s.phase {
	case "asking", "worked":
		owner = &question
	case "tail":
		v.ActivePrompt = nil
		owner = &question
	case "ordinary":
		v.ActivePrompt = &ActiveRelayPrompt{CommandID: "next"}
	case "settled":
		v.ActivePrompt, v.HarnessTurn = nil, nil
	}
	if s.phase == "worked" {
		call := acpschema.SessionUpdate{Kind: acpschema.SessionUpdateKindToolCall, ToolCall: &acpschema.ToolCall{ToolCallID: "run", Title: "Bash"}}
		work, _ := v.JournalSessionUpdate(RelayObservationSessionUpdate{Update: call}, 5, s.rated, ParkToolCalls{})
		if _, err := v.ApplySessionUpdate(&work, 5, 14); err != nil {
			return err
		}
	}
	open := ""
	if s.open {
		open = "agent:earlier"
		v.MessageStream = &MessageStream{Open: open}
	}
	switch m.mutant {
	case "lose-tail":
		v.HarnessTurn = nil
	case "lose-prompt":
		if s.phase == "ordinary" {
			v.ActivePrompt = nil
		}
	case "forget-work":
		v.ParkInquiry = nil
	case "lose-open":
		v.MessageStream = nil
	}
	other := "other"
	notice := RelayObservationNotice{Message: "line"}
	warning := RelayObservationWarning{Message: "event"}
	for _, probe := range []struct {
		id   *string
		obs  RelayObservation
		want *string
	}{
		{nil, notice, nil}, {nil, warning, owner}, {&other, notice, &other}, {&other, warning, &other},
	} {
		got := v.JournalCommandID(probe.id, probe.obs)
		if m.mutant == "attribute-notice" && probe.id == nil && probe.obs == notice {
			got = owner
		}
		if m.mutant == "alias-id" && probe.id != nil {
			got = probe.id
		}
		if !reflect.DeepEqual(got, probe.want) || (got != nil && got == probe.id) {
			return fmt.Errorf("%s: incorrect journal owner for %T", s.phase, probe.obs)
		}
	}
	quiet := s.phase == "asking"
	for _, id := range []*string{nil, &other, &question} {
		explicit := id
		if m.mutant == "inherit-completion" && id == nil {
			explicit = owner
		}
		completion := RelayObservationCommandCompleted{CommandID: question, Outcome: RelayCommandOutcomePrompt{}}
		got := v.JournalCompletion(explicit, completion)
		if got.Outcome.(RelayCommandOutcomePrompt).Quiet != (quiet && id == &question) {
			return fmt.Errorf("%s: wrong quiet completion (explicit %t, question %t)", s.phase, id != nil, id == &question)
		}
	}
	return m.checkUpdates(&v, quiet, open, s.rated)
}

func (m dmJournalTurnModel) checkUpdates(v *RelaySnapshot, quiet bool, open string, rated bool) error {
	ordinal, classify := uint64(8), rated
	if m.mutant == "wrong-ordinal" {
		ordinal++
	}
	if m.mutant == "lose-rating" {
		classify = false
	}
	prepare := func(update acpschema.SessionUpdate, calls ParkToolCalls) (RelayObservationSessionUpdate, ParkToolCalls) {
		return v.JournalSessionUpdate(RelayObservationSessionUpdate{Update: update}, ordinal, classify, calls)
	}
	unnamed := open
	if unnamed == "" {
		unnamed = "agent:8"
	}
	for _, named := range []bool{false, true} {
		chunk := &acpschema.ContentChunk{Content: credentialsTextBlock("answer")}
		want := unnamed
		if named {
			want = "agent:message"
			if m.mutant != "lose-name" {
				chunk.MessageID = ptrTo(acpschema.MessageId("message"))
			}
		}
		if quiet {
			want = ""
		}
		got, _ := prepare(acpschema.SessionUpdate{Kind: acpschema.SessionUpdateKindAgentMessageChunk, AgentMessageChunk: chunk}, ParkToolCalls{})
		if got.Quiet != quiet || got.ParkWork != nil || got.ReplyItem != want || got.Unrated != (want != "" && !rated) {
			return fmt.Errorf("text: quiet %t item %q unrated %t, want quiet %t item %q rated %t", got.Quiet, got.ReplyItem, got.Unrated, quiet, want, rated)
		}
	}

	tool := func(id acpschema.ToolCallId, title string) acpschema.SessionUpdate {
		return acpschema.SessionUpdate{Kind: acpschema.SessionUpdateKindToolCall, ToolCall: &acpschema.ToolCall{ToolCallID: id, Title: title}}
	}
	work := tool("build", "Bash")
	if m.mutant == "lose-tool" {
		work.ToolCall.Title = "ToolSearch"
	}
	got, _ := prepare(work, ParkToolCalls{})
	var marker *ParkWork
	if quiet {
		marker = &ParkWork{CommandID: ParkQuestionCommandID(1), AcceptedOrdinal: 3, StartedAtMs: 12}
	}
	if got.Quiet || !reflect.DeepEqual(got.ParkWork, marker) || got.ReplyItem != open || got.Unrated != (open != "" && !rated) {
		return fmt.Errorf("tool: wrong work marker %v or closing item %q", got.ParkWork, got.ReplyItem)
	}
	if !quiet {
		return nil
	}

	// Learning a second answer call must not teach the first state its
	// ID. Progress can be retitled, and a new question can reuse the ID.
	search, first := prepare(tool("search", "ToolSearch"), ParkToolCalls{})
	answer, both := prepare(tool("answer", "mcp__mj-util__park"), first)
	if !search.Quiet || !answer.Quiet || search.ReplyItem != "" || answer.ReplyItem != "" {
		return fmt.Errorf("park lookup or answer began work")
	}
	progress := acpschema.SessionUpdate{Kind: acpschema.SessionUpdateKindToolCallUpdate,
		ToolCallUpdate: &acpschema.ToolCallUpdate{ToolCallID: "answer"}}
	untitled, prior := prepare(progress, first)
	progress.ToolCallUpdate.Title = ptrTo("other")
	if m.mutant == "lose-call" {
		both = first
	}
	unknown, _ := prepare(progress, prior)
	known, _ := prepare(progress, both)
	if !untitled.Quiet || unknown.Quiet || unknown.ParkWork == nil || !known.Quiet || known.ParkWork != nil || known.ReplyItem != "" {
		return fmt.Errorf("incorrect answer call history")
	}
	if m.mutant != "reuse-call" {
		v.ActivePrompt = &ActiveRelayPrompt{CommandID: ParkQuestionCommandID(2)}
	}
	reused, _ := prepare(progress, both)
	if reused.Quiet || reused.ParkWork == nil || reused.ParkWork.CommandID != ParkQuestionCommandID(2) {
		return fmt.Errorf("call recognition escaped its question")
	}
	return nil
}

func (m dmJournalTurnModel) system() *modelcheck.System[dmJournalTurnState] {
	return modelcheck.New(dmJournalTurnState{}).Actor(m).Invariant("journal_turn", m.check)
}

func TestJournalTurnAttributionAndReplies(t *testing.T) {
	t.Parallel()
	sys := dmJournalTurnModel{}.system().Acyclic("settles")
	sys.Reachable("worked", func(s dmJournalTurnState) bool { return s.phase == "worked" && s.rated })
	sys.Reachable("tail", func(s dmJournalTurnState) bool { return s.phase == "tail" && !s.rated && s.open })
	dmCheck(t, sys, "worked", "tail")
}

func TestJournalTurnMutantsAreCaught(t *testing.T) {
	t.Parallel()
	for _, mutant := range []string{"lose-tail", "lose-prompt", "forget-work", "lose-open", "attribute-notice",
		"alias-id", "inherit-completion", "lose-rating", "lose-name", "wrong-ordinal", "lose-tool", "lose-call", "reuse-call"} {
		t.Run(mutant, func(t *testing.T) {
			t.Parallel()
			dmMutantCheck(t, dmJournalTurnModel{mutant}.system(), "journal_turn")
		})
	}
}

// A budget error can reject the append or come from settlement after the
// receipt is durable. Replay each cut on the same in-flight prompt.
type dmInterruptionState struct {
	cancelled    bool
	first, retry string
}

func (s dmInterruptionState) Clone() dmInterruptionState { return s }
func (s dmInterruptionState) Key() string                { return fmt.Sprint(s) }

func (s dmInterruptionState) retryable() bool {
	return !s.cancelled && (s.first == "budget" || s.first == "wrapped")
}

type dmInterruptionModel struct{ mutant string }

func (dmInterruptionModel) Name() string { return "interrupt" }
func (dmInterruptionModel) Moves(s dmInterruptionState) iter.Seq2[string, dmInterruptionState] {
	return func(yield func(string, dmInterruptionState) bool) {
		if s.first == "" {
			for _, cancelled := range []bool{false, true} {
				for _, result := range []string{"budget", "wrapped", "write", "settlement", "success"} {
					if !yield(result, dmInterruptionState{cancelled: cancelled, first: result}) {
						return
					}
				}
			}
		} else if s.retry == "" && s.retryable() {
			for _, result := range []string{"budget", "write", "settlement", "success"} {
				s.retry = result
				if !yield("retry "+result, s) {
					return
				}
			}
		}
	}
}

func (m dmInterruptionModel) check(s dmInterruptionState) error {
	if s.first == "" {
		return nil
	}
	v := NewRelaySnapshot("interrupt")
	dmAdd(&v, "turn", dmPrompt(), 1)
	if err := v.ApplyCommandStarted("turn", 0, 2); err != nil {
		return err
	}
	setDispatchState(&v, "turn", RelayDispatchStateInFlight)
	if s.cancelled {
		v.CancellingPromptID = new("turn")
	}
	words := l10n.Msg("Worker restarted.")
	event := DispatchEventInterrupt{CommandID: "turn", Reason: OutcomeReasonWorkerRestarted, Message: words.English(), Words: &words}
	decision := dsStep(&v, event).(DispatchEffectInterrupted)
	record := decision.Decision.(InterruptDecisionRecord).Observation.(RelayObservationCommandInterrupted)
	if (record.ContinuationID == nil) != s.cancelled {
		return fmt.Errorf("wrong restart decision for %v", s)
	}
	budget := EnsureByteBudget(2, 1, "state")
	for attempt, result := range []string{s.first, s.retry} {
		if result == "" {
			break
		}
		var failure error
		switch result {
		case "success", "settlement":
			if err := v.ApplyCommandInterrupted(record.CommandID, record.Command, record.Message, record.Reason, record.ContinuationID, 3, 0); err != nil {
				return err
			}
			if result == "settlement" {
				failure = budget
				if m.mutant == "stale-dispatch" {
					v.Dispatches["turn"] = RelayDispatchRecord{Command: dmPrompt(), State: RelayDispatchStateInFlight}
				}
			}
		case "budget":
			failure = budget
		case "wrapped":
			failure = fmt.Errorf("stage: %w", budget)
			if m.mutant == "lose-cause" {
				failure = fmt.Errorf("stage: %s", budget)
			}
		case "write":
			failure = fmt.Errorf("%s", budget) // Same text, no typed cause.
			if m.mutant == "mask-write" {
				failure = budget
			}
		}
		if m.mutant == "invent-continuation" && record.ContinuationID == nil {
			record.ContinuationID = new("invented")
		}
		smaller := v.SmallerInterruption(record, failure)
		want := attempt == 0 && s.retryable()
		if (smaller != nil) != want {
			return fmt.Errorf("retry after %v attempt %d = %t", s, attempt+1, smaller != nil)
		}
		if smaller == nil {
			break
		}
		switch m.mutant {
		case "retain-continuation":
			smaller.ContinuationID = record.ContinuationID
		case "drop-words":
			smaller.Words = nil
		}
		record.ContinuationID = nil
		if !reflect.DeepEqual(*smaller, record) {
			return fmt.Errorf("retry changed receipt for %v: %+v", s, *smaller)
		}
		record = *smaller
	}
	return nil
}

func (m dmInterruptionModel) system() *modelcheck.System[dmInterruptionState] {
	return modelcheck.New(dmInterruptionState{}).Actor(m).Invariant("smaller_receipt", m.check)
}

func TestInterruptionRetryAfterBudgetRejection(t *testing.T) {
	t.Parallel()
	sys := dmInterruptionModel{}.system().Acyclic("settles")
	sys.Reachable("retry", func(s dmInterruptionState) bool { return s.first == "wrapped" && s.retry == "success" })
	sys.Reachable("published", func(s dmInterruptionState) bool { return !s.cancelled && s.first == "settlement" })
	dmCheck(t, sys, "retry", "published")
}

func TestInterruptionRetryMutantsAreCaught(t *testing.T) {
	t.Parallel()
	for _, mutant := range []string{"stale-dispatch", "invent-continuation", "mask-write", "lose-cause", "retain-continuation", "drop-words"} {
		t.Run(mutant, func(t *testing.T) {
			t.Parallel()
			dmMutantCheck(t, dmInterruptionModel{mutant}.system(), "smaller_receipt")
		})
	}
}

// Two retry commands distinguish an announcement of this command from a
// prior one. Reopening forgets just the process-local announcement.
type dmCapacityState struct {
	phase              string
	command, announced uint64
}

func (s dmCapacityState) Clone() dmCapacityState { return s }
func (s dmCapacityState) Key() string            { return fmt.Sprint(s) }

type dmCapacityModel struct{ mutant string }

func (dmCapacityModel) Name() string { return "capacity" }
func (dmCapacityModel) Moves(s dmCapacityState) iter.Seq2[string, dmCapacityState] {
	return func(yield func(string, dmCapacityState) bool) {
		if s.announced != 0 {
			reopened := s
			reopened.announced = 0
			if !yield("reopen", reopened) {
				return
			}
		}
		switch s.phase {
		case "":
			yield("arm", dmCapacityState{phase: "pending", command: 1})
		case "pending":
			if s.announced != s.command {
				announced := s
				announced.announced = s.command
				if !yield("publish notice", announced) {
					return
				}
			}
			s.phase = "submitted"
			if !yield("submit retry", s) {
				return
			}
			s.phase = "superseded"
			yield("submit user input", s)
		case "submitted":
			if s.command == 1 {
				yield("arm next retry", dmCapacityState{phase: "pending", command: 2, announced: s.announced})
			}
		}
	}
}

func (m dmCapacityModel) check(s dmCapacityState) error {
	v := NewRelaySnapshot("retry")
	var due int64
	if s.command != 0 {
		retry := NewCapacityRetry(uint32(s.command), s.command, 1000)
		v.CapacityRetry = &retry
		due = retry.RetryAtMs
		if s.phase != "pending" {
			id := retry.CommandID
			if s.phase == "superseded" {
				id = "user"
			}
			if err := v.ApplyCommandQueued(id, dmPrompt(), 0, false, 3, 0, nil); err != nil {
				return err
			}
		}
	}
	pending := s.phase == "pending"
	announced := ""
	if s.announced != 0 {
		announced = GeneratedPromptServerRetry.CommandID(s.announced)
	}
	retry := v.CapacityRetry
	if (retry != nil) != (pending || s.phase == "submitted") {
		return fmt.Errorf("wrong retained backoff for %v", s)
	}
	switch m.mutant {
	case "forget-submission":
		if retry != nil {
			retry.Submitted = false
		}
	case "drop-pending":
		retry = nil
	case "forget-notice":
		announced = ""
	case "reuse-notice":
		if announced != "" && retry != nil {
			announced = retry.CommandID
		}
	}
	deadline, armed := retry.Deadline()
	if m.mutant == "shift-deadline" && armed {
		deadline++
	}
	if armed != pending || (armed && deadline != due) || (!armed && deadline != 0) {
		return fmt.Errorf("deadline for %v = %d, %t", s, deadline, armed)
	}
	if retry.NeedsNotice(announced) != (pending && s.announced != s.command) {
		return fmt.Errorf("wrong notice selection for %v", s)
	}
	projected := v.OperationalState().CapacityRetry
	if m.mutant == "expose-submitted" && s.phase == "submitted" {
		projected = retry
	}
	if (projected != nil) != pending || (pending && (*projected != *retry || projected == retry)) {
		return fmt.Errorf("wrong operational retry for %v", s)
	}
	raw := RelayOperationalState{CapacityRetry: retry}
	_, running := raw.RunningTurnOrRetry()
	if running != pending || raw.Facts().CapacityRetryArmed != pending {
		return fmt.Errorf("wrong activity for %v", s)
	}
	// Hold unrelated gates open, even for a submitted retry. A zero timer
	// must not accidentally match the absence of a deadline.
	facts := DefaultActivityFacts()
	facts.CapacityRetryArmed = pending
	for _, fired := range []int64{0, due, due + 1} {
		kind := RetryKindCapacity{DueDeadlineMs: fired}
		if m.mutant == "stale-timer" {
			kind.DueDeadlineMs = due
		}
		allowed := dsStep(&v, DispatchEventRetryDue{Facts: facts, Kind: kind}).(DispatchEffectRetryAllowed)
		if allowed.Allowed != (pending && fired == due) {
			return fmt.Errorf("timer %d for %v allowed=%t", fired, s, allowed.Allowed)
		}
	}
	return nil
}

func (m dmCapacityModel) system() *modelcheck.System[dmCapacityState] {
	return modelcheck.New(dmCapacityState{}).Actor(m).Invariant("pending_retry", m.check)
}

func TestCapacityRetrySelectionAcrossReopen(t *testing.T) {
	t.Parallel()
	sys := dmCapacityModel{}.system()
	sys.Reachable("replacement", func(s dmCapacityState) bool { return s.phase == "pending" && s.command == 2 && s.announced == 1 })
	sys.Recoverable("forget_announcement", func(s dmCapacityState) bool { return s.announced == 0 })
	if sys.Check(t, modelcheck.Options{}).Truncated {
		t.Fatal("capacity retry search truncated")
	}
}

func TestCapacityRetrySelectionMutantsAreCaught(t *testing.T) {
	t.Parallel()
	for _, mutant := range []string{"forget-submission", "drop-pending", "forget-notice", "reuse-notice", "shift-deadline", "expose-submitted", "stale-timer"} {
		t.Run(mutant, func(t *testing.T) {
			t.Parallel()
			dmMutantCheck(t, dmCapacityModel{mutant}.system(), "pending_retry")
		})
	}
}

// Vary the durable blockers independently of activity. A pending checkpoint
// can delay authentication submission without withdrawing the failed turn.
type dmRetryGateState struct {
	question bool
	goal     string
	close    RelayDispatchState
}

func (s dmRetryGateState) Clone() dmRetryGateState { return s }
func (s dmRetryGateState) Key() string             { return fmt.Sprint(s) }

type dmRetryGateModel struct{ mutant string }

func (dmRetryGateModel) Name() string { return "retry gate" }
func (dmRetryGateModel) Moves(s dmRetryGateState) iter.Seq2[string, dmRetryGateState] {
	return func(yield func(string, dmRetryGateState) bool) {
		next := s
		next.question = !s.question
		if !yield("toggle assessment question", next) {
			return
		}
		next = s
		for _, goal := range []string{"", "active", "paused", "budget", "usage"} {
			next.goal = goal
			if goal != s.goal && !yield("goal "+goal, next) {
				return
			}
		}
		next = s
		switch s.close {
		case "":
			next.close = RelayDispatchStateQueued
		case RelayDispatchStateQueued:
			next.close = RelayDispatchStatePending
		case RelayDispatchStatePending:
			next.close = RelayDispatchStateInFlight
		case RelayDispatchStateInFlight:
			for _, terminal := range []RelayDispatchState{RelayDispatchStateCompleted, RelayDispatchStateRejected, RelayDispatchStateInterrupted} {
				next.close = terminal
				if !yield(string(terminal), next) {
					return
				}
			}
			return
		default:
			return
		}
		yield(string(next.close), next)
	}
}

func (m dmRetryGateModel) check(s dmRetryGateState) error {
	v := NewRelaySnapshot("retry")
	if s.question && m.mutant != "ignore-question" {
		v.AssessmentQuestions = []string{"Proceed?"}
	}
	goal := s.goal
	switch {
	case goal == "budget" && m.mutant == "ignore-budget":
		goal = "usage"
	case goal == "usage" && m.mutant == "block-usage":
		goal = "budget"
	case goal == "paused" && m.mutant == "ignore-pause":
		goal = ""
	}
	switch goal {
	case "budget", "usage":
		v.Goal.Snapshot = &GoalSnapshot{Status: "limited", Details: map[string]any{"limitReason": goal}}
	case "active", "paused":
		v.Goal.Snapshot = &GoalSnapshot{Status: goal}
	}
	if s.close != "" && m.mutant != "ignore-close" {
		state := s.close
		if m.mutant == "retain-close" {
			state = RelayDispatchStatePending
		}
		v.Dispatches["close"] = RelayDispatchRecord{Command: dmClose(), State: state}
	}

	closing := s.close == RelayDispatchStateQueued || s.close == RelayDispatchStatePending || s.close == RelayDispatchStateInFlight
	want := !s.question && s.goal != "paused" && s.goal != "budget" && !closing
	completion := CompletionFacts{AcceptedOrdinal: 1, TerminalOrdinal: ptrTo(uint64(2)), AuthFailureToken: ptrTo("old")}
	intent := RetryIntentOf(&IntentFacts{CopiesOmitRefreshToken: true, Completion: &completion, WithdrawnByState: v.BlocksAutomaticRetry()})
	if (intent != nil) != want {
		return fmt.Errorf("authentication intent for %v = %v", s, intent)
	}
	// Keep driver and quietness checks open to expose each blocker alone.
	facts := DefaultActivityFacts()
	if intent != nil {
		for _, checkpoint := range []bool{false, true} {
			kind := RetryKindAuthentication{PendingCheckpoint: checkpoint && m.mutant != "ignore-checkpoint"}
			allowed := dsStep(&v, DispatchEventRetryDue{Facts: facts, Kind: kind}).(DispatchEffectRetryAllowed)
			if allowed.Allowed == checkpoint {
				return fmt.Errorf("authentication dispatch for %v, checkpoint=%t allowed=%t", s, checkpoint, allowed.Allowed)
			}
		}
	}
	retry := NewCapacityRetry(1, 1, 0)
	v.CapacityRetry = &retry
	facts.CapacityRetryArmed = true
	kind := RetryKindCapacity{DueDeadlineMs: retry.RetryAtMs}
	allowed := dsStep(&v, DispatchEventRetryDue{Facts: facts, Kind: kind}).(DispatchEffectRetryAllowed)
	if allowed.Allowed != want {
		return fmt.Errorf("capacity dispatch for %v allowed=%t", s, allowed.Allowed)
	}
	return nil
}

func (m dmRetryGateModel) system() *modelcheck.System[dmRetryGateState] {
	return modelcheck.New(dmRetryGateState{}).Actor(m).Invariant("automatic_retry_gate", m.check)
}

func TestAutomaticRetryGate(t *testing.T) {
	t.Parallel()
	sys := dmRetryGateModel{}.system()
	if res := sys.Check(t, modelcheck.Options{}); res.Truncated || res.States != 2*5*7 {
		t.Fatal("expected every question, goal and close combination")
	}
}

func TestAutomaticRetryGateMutantsAreCaught(t *testing.T) {
	t.Parallel()
	for _, mutant := range []string{"ignore-question", "ignore-budget", "ignore-pause", "ignore-close", "block-usage", "retain-close", "ignore-checkpoint"} {
		t.Run(mutant, func(t *testing.T) {
			t.Parallel()
			dmMutantCheck(t, dmRetryGateModel{mutant}.system(), "automatic_retry_gate")
		})
	}
}

// A recovery without a timer still blocks manual Move and local finish.
// Vary owner and handback independently to isolate the resume guards even
// when a real submission would also have cleared the completion identity.
type dmQuotaState struct {
	record, change, handback string
}

func (s dmQuotaState) Clone() dmQuotaState { return s }
func (s dmQuotaState) Key() string         { return fmt.Sprint(s) }

type dmQuotaModel struct{ mutant string }

func (dmQuotaModel) Name() string { return "quota" }
func (dmQuotaModel) Moves(s dmQuotaState) iter.Seq2[string, dmQuotaState] {
	return func(yield func(string, dmQuotaState) bool) {
		if s.change == "" {
			for _, change := range []string{"suppress", "new user", "new completion"} {
				next := s
				next.change = change
				if !yield(change, next) {
					return
				}
			}
		}
		if s.handback == "" {
			for _, id := range []string{"turn", "other"} {
				next := s
				next.handback = id
				if !yield("report "+id, next) {
					return
				}
			}
		}
		switch s.record {
		case "":
			s.record = "abstain"
			if !yield("abstain", s) {
				return
			}
			s.record = "scheduled"
		case "scheduled":
			s.record = "submitted"
		case "submitted":
			s.record = "settled"
		default:
			return
		}
		yield(s.record, s)
	}
}

func (m dmQuotaModel) check(s dmQuotaState) error {
	v := NewRelaySnapshot("quota")
	c := &v.Continuation
	c.UserCommandID, c.CompletedCommandID = new("user"), new("turn")
	switch s.change {
	case "suppress":
		c.QuotaSuppressed = true
	case "new user":
		c.UserCommandID = new("later")
	case "new completion":
		c.CompletedCommandID = new("later")
	}
	if s.handback != "" && m.mutant != "forget-handback" {
		v.RecordedHandbacks = []SubagentHandback{{CommandID: s.handback}}
	}
	submitted := s.record == "submitted" || s.record == "settled"
	if s.record != "" {
		r := &QuotaRecovery{UserCommandID: "user", CompletedCommandID: "turn", ProfileID: "profile", Submitted: submitted}
		if s.record == "scheduled" || s.record == "submitted" {
			r.ResetAtMs, r.RetryAtMs = new(int64(1)), new(int64(60_001))
		}
		c.QuotaRecovery = r
		switch m.mutant {
		case "drop-abstention":
			if s.record == "abstain" {
				c.QuotaRecovery = nil
			}
		case "forget-submission":
			r.Submitted = false
		case "invent-deadline":
			r.RetryAtMs = new(int64(60_001))
		}
	}

	armed := s.record == "abstain" || s.record == "scheduled"
	op := v.OperationalState()
	if c.QuotaRecovery.Armed() != armed || op.HasRunningTurnOrRetry() != armed {
		return fmt.Errorf("wrong quota activity for %v", s)
	}
	if op.SafeToMove(HarnessKindClaude, MovePurposeManual) == armed || !op.SafeToMove(HarnessKindClaude, MovePurposeQuotaRetry) {
		return fmt.Errorf("wrong Move exemption for %v", s)
	}
	// Login recovery carries a worker's owed authentication retry, not a
	// quota recovery, so an armed one still blocks it.
	if op.SafeToMove(HarnessKindClaude, MovePurposeLoginRecovery) == armed {
		return fmt.Errorf("wrong login recovery Move exemption for %v", s)
	}
	if m.mutant == "forget-owner" {
		op.Continuation = ContinuationState{UserCommandID: new("user"), CompletedCommandID: new("turn"), QuotaRecovery: c.QuotaRecovery}
	}
	if (SourceCutMachineQuotaRecovery(&op) != nil) != (armed && s.change == "") {
		return fmt.Errorf("wrong source cut for %v", s)
	}
	finish, _ := v.LocalTurnFinish(LocalFinishContext{CommandID: "turn", StopReason: "end_turn"})
	if (finish == LocalFinishDeferToDaemon{Reason: LocalDeferReasonUnfinished}) != armed {
		return fmt.Errorf("wrong local finish for %v: %v", s, finish)
	}

	// Both commands must respect the same scheduled recovery. Only the
	// prompt checks the requested completion and frontier before activity.
	scheduled := s.record == "scheduled" && s.handback != "turn"
	resume := RelayCommandResumeAfterQuota{Expected: RelayCursor{Digest: v.LatestDigest}, CompletedCommandID: "turn"}
	check := func(event DispatchEvent, want SubmitResult) error {
		reply := dsStep(&v, event).(DispatchEffectReply)
		if reply.Err != nil || !reflect.DeepEqual(reply.Result, want) {
			return fmt.Errorf("%T for %v: got %+v, want %+v", event, s, reply, want)
		}
		return nil
	}
	refused := invalidState("quota recovery is not scheduled or its evidence changed")
	prompt := refused
	if scheduled {
		prompt = SubmitResultNeedsActivity{Command: resume}
	}
	if err := check(DispatchEventSubmissionFlushed{CommandID: "retry", Command: resume}, prompt); err != nil {
		return err
	}
	facts := DefaultActivityFacts()
	if scheduled {
		stale := resume
		stale.CompletedCommandID = "other"
		if err := check(DispatchEventSubmissionFlushed{CommandID: "retry", Command: stale}, refused); err != nil {
			return err
		}
		stale = resume
		stale.Expected.Ordinal++
		if err := check(DispatchEventSubmissionFlushed{CommandID: "retry", Command: stale}, refused); err != nil {
			return err
		}
		prompt = refused
		if s.change == "" {
			prompt = SubmitResultNew{Command: resume}
		}
		if err := check(DispatchEventSubmissionActivity{Command: resume, Facts: facts}, prompt); err != nil {
			return err
		}
	}
	v.Goal = GoalState{
		Capability: &GoalCapability{Version: 1, ControlMethod: "_session/goal", Actions: []string{"resume"}},
		Snapshot: &GoalSnapshot{Status: "limited", Details: map[string]any{"limitReason": "usage"},
			CreatedAt: new(int64(1)), ControlMethod: new("_session/goal")},
	}
	goal := RelayCommandGoalControl{Action: GoalControlActionResume}
	result := invalidState("quota goal resume has no scheduled recovery or its goal changed")
	if scheduled && s.change == "" {
		result = SubmitResultNew{Command: goal}
	}
	if err := check(DispatchEventSubmissionActivity{Command: goal, Facts: facts}, result); err != nil {
		return err
	}

	v.ApplyHarnessTurnStarted(1, 1)
	if (c.QuotaRecovery != nil) != submitted {
		return fmt.Errorf("wrong retained recovery after harness start for %v", s)
	}
	return nil
}

func (m dmQuotaModel) system() *modelcheck.System[dmQuotaState] {
	return modelcheck.New(dmQuotaState{}).Actor(m).Invariant("quota_recovery", m.check)
}

func TestQuotaRecoveryAcrossSubmissionAndHandback(t *testing.T) {
	t.Parallel()
	sys := dmQuotaModel{}.system().Acyclic("finite")
	if res := sys.Check(t, modelcheck.Options{}); res.Truncated || res.States != 5*4*3 {
		t.Fatal("expected every recovery, owner and handback combination")
	}
}

func TestQuotaRecoveryMutantsAreCaught(t *testing.T) {
	t.Parallel()
	for _, mutant := range []string{"drop-abstention", "forget-submission", "invent-deadline", "forget-owner", "forget-handback"} {
		t.Run(mutant, func(t *testing.T) {
			t.Parallel()
			dmMutantCheck(t, dmQuotaModel{mutant}.system(), "quota_recovery")
		})
	}
}
