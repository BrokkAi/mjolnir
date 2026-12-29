// Port of mj-core/src/relay/dispatch_machine.rs.
//
// Pure decisions for durable relay dispatch.

package core

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

// RetryKind is the retry's worker-owned barriers, evaluated at the same
// serialized cut.
//
//sumtype:decl
type RetryKind interface {
	isRetryKind()
}

// RetryKindAuthentication is Rust's RetryKind::Authentication.
type RetryKindAuthentication struct {
	PendingCheckpoint bool
}

// RetryKindCapacity is Rust's RetryKind::Capacity.
type RetryKindCapacity struct {
	PendingClose  bool
	DueDeadlineMs int64
}

func (RetryKindAuthentication) isRetryKind() {}
func (RetryKindCapacity) isRetryKind()       {}

type AutomaticSteerContext struct {
	Enabled        bool
	CheckpointOnly bool
	HeldClaudeTurn bool
	Antigravity    bool
	HookTurnEnd    bool
}

// SteerValidation is the steer a caller wants to validate. Primary and
// Interrupt are Rust's Option<RelayCommand>: nil for none.
type SteerValidation struct {
	Command   RelayCommand
	Primary   RelayCommand
	Interrupt RelayCommand
}

// QueuedTurnTarget selects the current active turn and queue head for the
// advertised action; nil when there is no active prompt or no queued prompt.
func QueuedTurnTarget(snapshot *RelaySnapshot, steer bool) RelayCommand {
	if snapshot.ActivePrompt == nil || len(snapshot.QueuedPrompts) == 0 {
		return nil
	}
	// Input that arrives during the park question starts the next turn.
	if IsParkQuestion(snapshot.ActivePrompt.CommandID) {
		return nil
	}
	active := snapshot.ActivePrompt.CommandID
	queued := snapshot.QueuedPrompts[0].CommandID
	if steer {
		return RelayCommandSteer{ActivePromptID: active, QueuedPromptID: queued}
	}
	return RelayCommandApplyQueuedFor{ActivePromptID: active, QueuedCommandID: queued}
}

// mayRetryDispatchNow reports whether an automatic retry may enter the queue
// at this instant.
func mayRetryDispatchNow(snapshot *RelaySnapshot, facts ActivityFacts, kind RetryKind) bool {
	if !SteeringOperationAllowsQueuedCommand(snapshot.Steering, nil) {
		return false
	}
	switch kind := kind.(type) {
	case RetryKindAuthentication:
		return CanSubmit(&facts) && !DriverPresent(&facts) && !kind.PendingCheckpoint
	case RetryKindCapacity:
		facts.CapacityRetryArmed = false
		retry := snapshot.CapacityRetry
		return retry != nil && !retry.Submitted && retry.RetryAtMs == kind.DueDeadlineMs &&
			len(snapshot.AssessmentQuestions) == 0 &&
			!snapshot.Goal.BudgetLimited() &&
			!(snapshot.Goal.Snapshot != nil && snapshot.Goal.Snapshot.Status == "paused") &&
			QuietOf(&facts).IsYes() &&
			!kind.PendingClose
	}
	panic(fmt.Sprintf("unknown retry kind %T", kind))
}

func promoteQueued(snapshot *RelaySnapshot, event DispatchEventPromoteQueued) []DispatchEffect {
	if event.ParkedMove || event.LiveBaseline || snapshot.InPlaceMoveHold != nil || snapshot.PlanDecisionPending() {
		return nil
	}
	// Restart recovery precedes previously queued input. Only recovery may
	// bypass uncertain steering or a pending checkpoint.
	var recovery *string
	for _, queued := range snapshot.QueuedPrompts {
		if IsRestartContinuation(queued.CommandID) {
			id := queued.CommandID
			recovery = &id
			break
		}
	}
	steeringAllows := SteeringOperationAllowsQueuedCommand(snapshot.Steering, recovery)
	if event.CheckpointOnly ||
		(recovery != nil && !event.AcpReady) ||
		snapshot.TurnInProgress() ||
		// A cancel can outlive its prompt result. Drain it before starting a new turn.
		snapshot.TurnCancellationPending() ||
		!steeringAllows ||
		snapshot.ConfigurationDispatchInProgress() ||
		snapshot.CheckpointBarrier != nil ||
		snapshot.Execution == RelayExecutionStateClosing ||
		snapshot.Execution == RelayExecutionStateClosed ||
		(recovery == nil && snapshot.PendingCheckpointBarrierOtherThan(nil)) {
		return nil
	}
	if _, closing := snapshot.PendingCloseBarrierID(); closing {
		return nil
	}
	promotion := DispatchEffectQueuePromotion{CommandID: recovery}
	if recovery == nil && len(snapshot.QueuedPrompts) > 0 {
		id := snapshot.QueuedPrompts[0].CommandID
		promotion.CommandID = &id
	}
	return []DispatchEffect{promotion}
}

// TurnInProgress is the relay-owned turn boundary shared by command
// promotion, checkpoint admission, and background-work accounting. Activity
// classification also presents an in-progress /clear as a turn, but that
// command must be allowed to promote itself when the session is otherwise
// idle.
func (snapshot *RelaySnapshot) TurnInProgress() bool {
	return snapshot.ActivePrompt != nil || snapshot.HarnessTurn != nil
}

func (snapshot *RelaySnapshot) PendingCloseBarrierID() (string, bool) {
	for _, commandID := range slices.Sorted(maps.Keys(snapshot.Dispatches)) {
		dispatch := snapshot.Dispatches[commandID]
		switch dispatch.State {
		case RelayDispatchStateCompleted, RelayDispatchStateRejected, RelayDispatchStateInterrupted:
			continue
		default:
		}
		if closeCommand, ok := dispatch.Command.(RelayCommandClose); ok {
			return closeCommand.BarrierCommandID, true
		}
	}
	return "", false
}

func (snapshot *RelaySnapshot) TurnCancellationPending() bool {
	if snapshot.CancellingPromptID != nil {
		return true
	}
	for _, dispatch := range snapshot.Dispatches {
		if RelayCommandIsCancellation(dispatch.Command) &&
			(dispatch.State == RelayDispatchStateQueued ||
				dispatch.State == RelayDispatchStatePending ||
				dispatch.State == RelayDispatchStateInFlight) {
			return true
		}
	}
	return false
}

// ConfigurationDispatchInProgress: a promoted configuration change leaves
// execution idle while it reaches ACP, so the queue needs its own guard to
// stay sequential. Completion, rejection, and interruption all promote the
// next entry.
func (snapshot *RelaySnapshot) ConfigurationDispatchInProgress() bool {
	for _, dispatch := range snapshot.Dispatches {
		if dispatch.State != RelayDispatchStatePending && dispatch.State != RelayDispatchStateInFlight {
			continue
		}
		if RelayCommandIsConfiguration(dispatch.Command) {
			return true
		}
	}
	return false
}

// PendingCheckpointBarrierOtherThan is whether a checkpoint barrier other than
// commandID is queued, pending or in flight.
func (snapshot *RelaySnapshot) PendingCheckpointBarrierOtherThan(commandID *string) bool {
	for id, dispatch := range snapshot.Dispatches {
		if commandID != nil && *commandID == id {
			continue
		}
		if _, checkpoint := dispatch.Command.(RelayCommandBeginCheckpoint); !checkpoint {
			continue
		}
		switch dispatch.State {
		case RelayDispatchStateQueued, RelayDispatchStatePending, RelayDispatchStateInFlight:
			return true
		default:
		}
	}
	return false
}

// Old journal entries still hold the queue until their recorded outcome.
func RelayCommandIsCancellation(command RelayCommand) bool {
	switch command.(type) {
	case RelayCommandCancel, RelayCommandCancelTurn, RelayCommandCancelTurnFor,
		RelayCommandCancelTurnTarget, RelayCommandApplyQueuedFor:
		return true
	default:
	}
	return false
}

// DispatchSnapshot is Rust's Cow<'a, RelaySnapshot>: a snapshot the machine
// either owns or only borrows. Taking ownership of a borrowed one copies it.
type DispatchSnapshot struct {
	snapshot *RelaySnapshot
	owned    bool
}

// DispatchSnapshotOwned is Cow::Owned.
func DispatchSnapshotOwned(snapshot RelaySnapshot) *DispatchSnapshot {
	return &DispatchSnapshot{snapshot: &snapshot, owned: true}
}

// DispatchSnapshotBorrowed is Cow::Borrowed.
func DispatchSnapshotBorrowed(snapshot *RelaySnapshot) *DispatchSnapshot {
	return &DispatchSnapshot{snapshot: snapshot}
}

// intoOwned is Cow::into_owned. Rust moves an owned snapshot out and copies a
// borrowed one; a Go RelaySnapshot passed by value still shares its maps and
// slices with the caller's, so both are copied: a claim that fails to commit
// must leave the caller's image as it was.
func (c *DispatchSnapshot) intoOwned() RelaySnapshot {
	return DeepClone(*c.snapshot)
}

func (c *DispatchSnapshot) clone() *DispatchSnapshot {
	if c == nil {
		return nil
	}
	if c.owned {
		return &DispatchSnapshot{snapshot: ptrTo(DeepClone(*c.snapshot)), owned: true}
	}
	return &DispatchSnapshot{snapshot: c.snapshot}
}

func ptrTo[T any](value T) *T { return &value }

// DispatchMachine is the state for an individual serialized dispatch
// operation.
type DispatchMachine struct {
	committed *DispatchSnapshot
	pending   *pendingCommit
}

// pendingCommit is Rust's PendingCommit: a claim (claims set) or a journal
// write (journal true).
type pendingCommit struct {
	claims  []ClaimedRelayCommand
	journal bool
	settle  *DispatchEffectSettleInterruption
}

// NewDispatchMachine is DispatchMachine::new.
func NewDispatchMachine(committed RelaySnapshot) DispatchMachine {
	return DispatchMachine{committed: DispatchSnapshotOwned(committed)}
}

// DispatchMachineBorrowed is DispatchMachine::borrowed.
func DispatchMachineBorrowed(committed *RelaySnapshot) DispatchMachine {
	return DispatchMachine{committed: DispatchSnapshotBorrowed(committed)}
}

func (m *DispatchMachine) snapshot() *RelaySnapshot {
	if m.committed == nil {
		panic("claim commit is pending")
	}
	return m.committed.snapshot
}

// Snapshot is the committed snapshot the machine decides against.
func (m *DispatchMachine) Snapshot() *RelaySnapshot { return m.snapshot() }

// Clone copies the machine: the copy owns its snapshot, so editing one never
// shows in the other.
func (m DispatchMachine) Clone() DispatchMachine {
	clone := DispatchMachine{committed: m.committed.clone()}
	if m.pending != nil {
		pending := *m.pending
		pending.claims = DeepClone(pending.claims)
		pending.settle = DeepClone(pending.settle)
		clone.pending = &pending
	}
	return clone
}

// DetachClaim: the claim effect owns the staged image, so no snapshot borrow
// survives across the worker's commit. The detached machine only accepts its
// result.
func (m DispatchMachine) DetachClaim() DispatchMachine {
	if m.committed != nil || m.pending == nil || m.pending.journal {
		panic("detach_claim requires a pending claim and no committed snapshot")
	}
	return DispatchMachine{pending: m.pending}
}

// DispatchEvent is an input to Step.
//
//sumtype:decl
type DispatchEvent interface {
	isDispatchEvent()
}

type DispatchEventSubmit struct {
	CommandID string
	Command   RelayCommand
}

type DispatchEventClaimReady struct{ Claims []ClaimedRelayCommand }

type DispatchEventRetryDue struct {
	Facts ActivityFacts
	Kind  RetryKind
}

type DispatchEventPromoteQueued struct {
	ParkedMove, LiveBaseline, CheckpointOnly, AcpReady bool
}

type DispatchEventValidateSteer struct{ Validation SteerValidation }

type DispatchEventResolveSteer struct{ SteeringID string }

type DispatchEventAutomaticSteer struct{ Context AutomaticSteerContext }

type DispatchEventAutomaticSteerCheckpoint struct{ Pending bool }

type DispatchEventAutomaticSteerClose struct{ Pending bool }

type DispatchEventSteeringTransition struct{ Transition SteeringEvent }

type DispatchEventFinalizeSteering struct{}

// The worker checks controls before automatic steering and checkpoints
// after queue promotion. Each check sees its own committed snapshot.
type DispatchEventCheckControls struct{ CancellableTurn *StoredHarnessTurn }
type DispatchEventCheckCheckpoints struct{}

type DispatchEventSelectStarts struct {
	Maximum              int
	MaxCheckpointOrdinal *uint64
}

// DispatchEventSelectClaims: MaxCheckpointOrdinal is Rust's Option<u64>.
type DispatchEventSelectClaims struct {
	Maximum              int
	MaxCheckpointOrdinal *uint64
	SteeringUsesAcp      bool
}

type DispatchEventInterrupt struct {
	CommandID string
	Reason    OutcomeReason
	Message   string
	// Words is Message in pieces, when it is a sentence of ours.
	Words *l10n.Message
}

type DispatchEventValidateCompletion struct {
	CommandID string
	Outcome   RelayCommandOutcome
}

type DispatchEventComplete struct {
	CommandID string
	Outcome   RelayCommandOutcome
}

type DispatchEventReject struct {
	CommandID string
	Reason    OutcomeReason
	Message   string
}

type DispatchEventRecoverCommand struct{ CommandID string }

type DispatchEventFinishLocal struct{ CommandID string }
type DispatchEventCompleteLocal struct{ CommandID string }
type DispatchEventPreparedCommandBatch struct{ Events []RelayEvent }

type DispatchEventPreparedJournal struct{ Event RelayEvent }

type DispatchEventCommitted struct{ Success bool }

// DispatchEventJournalCommitted carries Rust's Option<Box<RelaySnapshot>>:
// nil for none.
type DispatchEventJournalCommitted struct{ Durable *RelaySnapshot }

func (DispatchEventSubmit) isDispatchEvent()                   {}
func (DispatchEventClaimReady) isDispatchEvent()               {}
func (DispatchEventRetryDue) isDispatchEvent()                 {}
func (DispatchEventPromoteQueued) isDispatchEvent()            {}
func (DispatchEventValidateSteer) isDispatchEvent()            {}
func (DispatchEventResolveSteer) isDispatchEvent()             {}
func (DispatchEventAutomaticSteer) isDispatchEvent()           {}
func (DispatchEventAutomaticSteerCheckpoint) isDispatchEvent() {}
func (DispatchEventAutomaticSteerClose) isDispatchEvent()      {}
func (DispatchEventSteeringTransition) isDispatchEvent()       {}
func (DispatchEventFinalizeSteering) isDispatchEvent()         {}
func (DispatchEventCheckControls) isDispatchEvent()            {}
func (DispatchEventCheckCheckpoints) isDispatchEvent()         {}
func (DispatchEventSelectStarts) isDispatchEvent()             {}
func (DispatchEventSelectClaims) isDispatchEvent()             {}
func (DispatchEventInterrupt) isDispatchEvent()                {}
func (DispatchEventValidateCompletion) isDispatchEvent()       {}
func (DispatchEventComplete) isDispatchEvent()                 {}
func (DispatchEventReject) isDispatchEvent()                   {}
func (DispatchEventRecoverCommand) isDispatchEvent()           {}
func (DispatchEventFinishLocal) isDispatchEvent()              {}
func (DispatchEventCompleteLocal) isDispatchEvent()            {}
func (DispatchEventPreparedCommandBatch) isDispatchEvent()     {}
func (DispatchEventPreparedJournal) isDispatchEvent()          {}
func (DispatchEventCommitted) isDispatchEvent()                {}
func (DispatchEventJournalCommitted) isDispatchEvent()         {}

// DispatchEffect is an output of Step: what the caller must do next.
//
//sumtype:decl
type DispatchEffect interface {
	isDispatchEffect()
}

// DispatchEffectReply is Reply(anyhow::Result<SubmitResult>): Err or Result.
type DispatchEffectReply struct {
	Result SubmitResult
	Err    error
}

// DispatchEffectInterrupted is Interrupted(anyhow::Result<InterruptDecision>).
type DispatchEffectInterrupted struct {
	Decision InterruptDecision
	Err      error
}

// Capture the completing prompt's facts before a notice or receipt can
// change the snapshot. Only confirmed settings produce a notice.
type DispatchEffectCompletionValidation struct {
	Notice *RelayObservationNotice
	Prompt *RelayCommandOutcomePrompt
	Err    error
}

// DispatchEffectOutcome is Outcome(anyhow::Result<RelayObservation>).
type DispatchEffectOutcome struct {
	Observation RelayObservation
	Err         error
}

// DispatchClaimable is one (accepted ordinal, command ID) pair.
type DispatchClaimable struct {
	Ordinal   uint64
	CommandID string
}

type DispatchEffectRejections struct{ Rejections []DispatchEventReject }

type DispatchEffectStartCommands struct{ CommandIDs []string }

type DispatchEffectClaimable struct{ Claims []DispatchClaimable }

// DispatchEffectQueuePromotion opens the queue. A nil ID means the queue
// is empty and the worker may consider a mailbox wake. No effect holds it.
type DispatchEffectQueuePromotion struct{ CommandID *string }

type DispatchEffectSteerValid struct{ Valid bool }

// DispatchEffectSteerResolution is SteerResolution(Result<(), &'static str>):
// Refusal empty means Ok.
type DispatchEffectSteerResolution struct{ Refusal string }

type DispatchEffectAutomaticSteerAllowed struct{ Allowed bool }

type DispatchEffectAutomaticSteerNeedsCheckpoint struct{}

type DispatchEffectAutomaticSteerNeedsClose struct{}

// DispatchEffectSteeringState carries Option<SteeringOperation>: nil for none.
type DispatchEffectSteeringState struct{ Steering *SteeringOperation }

type DispatchEffectFinalizeSteering struct{ Resolve bool }

type DispatchEffectRetryAllowed struct{ Allowed bool }

type DispatchEffectRecoveryCommands struct{ CommandIDs []string }

type DispatchEffectRecoveryCommand struct {
	Command RecoveryCommand
	Shell   RelayCommandOutcomeUserShell
}

type DispatchEffectLocalFinish struct {
	Interrupt       *DispatchEventInterrupt
	Notice          *RelayObservationNotice
	Start           bool
	ReleasesHistory bool
	Err             error
}

type DispatchEffectPersistCommandBatch struct{}

type DispatchEffectSettleInterruption struct {
	CommandID string
	Command   RelayCommandKind
	Reason    OutcomeReason
	Message   string
}

type DispatchEffectPersistJournal struct{ Event RelayEvent }

type DispatchEffectPersist struct{ Snapshot *RelaySnapshot }

type DispatchEffectSendToHarness struct{ Claims []ClaimedRelayCommand }

func (DispatchEffectReply) isDispatchEffect()                         {}
func (DispatchEffectInterrupted) isDispatchEffect()                   {}
func (DispatchEffectCompletionValidation) isDispatchEffect()          {}
func (DispatchEffectOutcome) isDispatchEffect()                       {}
func (DispatchEffectRejections) isDispatchEffect()                    {}
func (DispatchEffectStartCommands) isDispatchEffect()                 {}
func (DispatchEffectClaimable) isDispatchEffect()                     {}
func (DispatchEffectQueuePromotion) isDispatchEffect()                {}
func (DispatchEffectSteerValid) isDispatchEffect()                    {}
func (DispatchEffectSteerResolution) isDispatchEffect()               {}
func (DispatchEffectAutomaticSteerAllowed) isDispatchEffect()         {}
func (DispatchEffectAutomaticSteerNeedsCheckpoint) isDispatchEffect() {}
func (DispatchEffectAutomaticSteerNeedsClose) isDispatchEffect()      {}
func (DispatchEffectSteeringState) isDispatchEffect()                 {}
func (DispatchEffectFinalizeSteering) isDispatchEffect()              {}
func (DispatchEffectRetryAllowed) isDispatchEffect()                  {}
func (DispatchEffectRecoveryCommands) isDispatchEffect()              {}
func (DispatchEffectRecoveryCommand) isDispatchEffect()               {}
func (DispatchEffectLocalFinish) isDispatchEffect()                   {}
func (DispatchEffectPersistCommandBatch) isDispatchEffect()           {}
func (DispatchEffectSettleInterruption) isDispatchEffect()            {}
func (DispatchEffectPersistJournal) isDispatchEffect()                {}
func (DispatchEffectPersist) isDispatchEffect()                       {}
func (DispatchEffectSendToHarness) isDispatchEffect()                 {}

// RecoveryCommand is how recovery treats a selected command.
type RecoveryCommand int

const (
	RecoveryCommandRetryClose RecoveryCommand = iota
	RecoveryCommandOther
	RecoveryCommandRetiredCancel
	RecoveryCommandInterruptedShell
)

// AcceptedCommandIDs lists matching dispatches in acceptance order,
// skipping any without a ledger entry.
func (snapshot *RelaySnapshot) AcceptedCommandIDs(keep func(RelayDispatchRecord) bool) []string {
	ids := make([]string, 0)
	for id, dispatch := range snapshot.Dispatches {
		if _, ok := snapshot.HandledCommands[id]; ok && keep(dispatch) {
			ids = append(ids, id)
		}
	}
	slices.SortFunc(ids, func(a, b string) int {
		ordinals := cmp.Compare(snapshot.HandledCommands[a].AcceptedOrdinal, snapshot.HandledCommands[b].AcceptedOrdinal)
		return cmp.Or(ordinals, cmp.Compare(a, b))
	})
	return ids
}

func (snapshot *RelaySnapshot) EffectfulCommandInProgress() bool {
	for _, dispatch := range snapshot.Dispatches {
		if (RelayCommandIsEffectfulACP(dispatch.Command) || RelayCommandIsEffectfulUserShell(dispatch.Command)) &&
			(dispatch.State == RelayDispatchStatePending || dispatch.State == RelayDispatchStateInFlight) {
			return true
		}
	}
	return false
}

func (snapshot *RelaySnapshot) NextQueuedCheckpoint() (string, uint64, bool) {
	ids := snapshot.AcceptedCommandIDs(func(dispatch RelayDispatchRecord) bool {
		_, checkpoint := dispatch.Command.(RelayCommandBeginCheckpoint)
		return checkpoint && dispatch.State == RelayDispatchStateQueued
	})
	if len(ids) == 0 {
		return "", 0, false
	}
	return ids[0], snapshot.HandledCommands[ids[0]].AcceptedOrdinal, true
}

// UncertainHeldPrompt is the queued prompt an Unconfirmed steer holds, or
// "" when no steer is uncertain.
func (s *RelaySnapshot) UncertainHeldPrompt() string {
	if s.Steering == nil {
		return ""
	}
	prompt, _ := s.Steering.UncertainHeldPrompt()
	return prompt
}

// Admission, ACP claim and checkpoint-only dispatch must agree on what
// can preserve an unresolved delivery.
func (s *RelaySnapshot) CheckpointSteeringRefusal(checkpoint RelayCommandBeginCheckpoint) string {
	if !checkpoint.PreservesUncertainSteering && s.UncertainHeldPrompt() != "" {
		return PublicRefusalUncertainSteering
	}
	return ""
}

func (dispatch RelayDispatchRecord) GoalResumeInFlight() bool {
	control, ok := dispatch.Command.(RelayCommandGoalControl)
	return dispatch.State == RelayDispatchStateInFlight && ok && control.Action == GoalControlActionResume
}

// OwnsUnpromptedInterrupt checks the same turn at claim and at delivery.
func (s *RelaySnapshot) OwnsUnpromptedInterrupt(target TurnInterruptTarget, turn *StoredHarnessTurn) bool {
	if s.ActivePrompt != nil {
		return false
	}
	switch target := target.(type) {
	case TurnInterruptTargetAutonomous:
		stop := s.CancellingHarnessTurn
		return turn != nil && turn.FirstOrdinal == target.StartOrdinal &&
			stop != nil && stop.FirstOrdinal == target.StartOrdinal && !stop.Applied
	case TurnInterruptTargetGoalResume:
		return turn == nil && s.Dispatches[target.CommandID].GoalResumeInFlight()
	default:
		return false
	}
}

// Select the whole pass before the first rejection can promote other work.
func (s *RelaySnapshot) preClaimRejections(refusal func(RelayDispatchRecord) string) []DispatchEffect {
	var rejected DispatchEffectRejections
	for _, id := range slices.Sorted(maps.Keys(s.Dispatches)) {
		if message := refusal(s.Dispatches[id]); message != "" {
			rejected.Rejections = append(rejected.Rejections, DispatchEventReject{
				CommandID: id, Reason: OutcomeReasonAdmissionRejected, Message: message,
			})
		}
	}
	return []DispatchEffect{rejected}
}

func (s *RelaySnapshot) staleControl(command RelayCommand, turn *StoredHarnessTurn) string {
	active := func(id string) bool { return s.ActivePrompt != nil && s.ActivePrompt.CommandID == id }
	switch command := command.(type) {
	case RelayCommandCancelTurnTarget:
		var matches bool
		switch target := command.Target.(type) {
		case TurnInterruptTargetActivePrompt:
			matches = active(target.CommandID)
		case TurnInterruptTargetQueuedRestart:
			matches = active(target.CommandID)
		case TurnInterruptTargetCapacityRetry:
			matches = active(target.CommandID)
		default:
			matches = s.OwnsUnpromptedInterrupt(target, turn)
		}
		if !matches {
			return InterruptTurnChanged
		}
	case RelayCommandCancelTurnFor:
		if !active(command.ActivePromptID) {
			return InterruptTurnChanged
		}
	case RelayCommandSteer:
		if !active(command.ActivePromptID) {
			return PublicRefusalTurnChangedBeforeDelivery
		}
	case RelayCommandApplyQueuedFor:
		if !active(command.ActivePromptID) || len(s.QueuedPrompts) == 0 || s.QueuedPrompts[0].CommandID != command.QueuedCommandID {
			return PublicRefusalTurnChangedBeforeDelivery
		}
	default:
	}
	return ""
}

func selectStarts(snapshot *RelaySnapshot, event DispatchEventSelectStarts) []string {
	if snapshot.CheckpointBarrier != nil || event.Maximum == 0 {
		return nil
	}
	barrier, ordinal, queued := snapshot.NextQueuedCheckpoint()
	if !queued {
		ordinal = math.MaxUint64
	}
	controls := snapshot.queuedControlsBefore(ordinal)
	if len(controls) > 0 {
		return controls[:min(len(controls), event.Maximum)]
	}
	if queued && event.MaxCheckpointOrdinal != nil && ordinal <= *event.MaxCheckpointOrdinal &&
		!snapshot.EffectfulCommandInProgress() && !snapshot.TurnInProgress() &&
		(snapshot.Steering == nil || !snapshot.Steering.IsSettling()) {
		return []string{barrier}
	}
	return nil
}

func (snapshot *RelaySnapshot) queuedControlsBefore(before uint64) []string {
	ids := snapshot.AcceptedCommandIDs(func(dispatch RelayDispatchRecord) bool {
		return dispatch.State == RelayDispatchStateQueued &&
			RelayCommandIsEffectfulACP(dispatch.Command) && !RelayCommandIsQueueEntry(dispatch.Command)
	})
	activeOrdinal := uint64(math.MaxUint64)
	if active := snapshot.ActivePrompt; active != nil {
		if handled, ok := snapshot.HandledCommands[active.CommandID]; ok {
			activeOrdinal = handled.AcceptedOrdinal
		}
	}
	running := snapshot.TurnInProgress()
	return slices.DeleteFunc(ids, func(id string) bool {
		accepted := snapshot.HandledCommands[id].AcceptedOrdinal
		// Only controls operating on the running turn may follow the
		// active prompt. Fewer still may cross a queued checkpoint.
		switch snapshot.Dispatches[id].Command.(type) {
		case RelayCommandGoalControl:
			return false
		case RelayCommandCancelTurn, RelayCommandCancelTurnTarget:
			return !running && accepted >= before
		case RelayCommandSteer, RelayCommandCancelTurnFor, RelayCommandApplyQueuedFor:
			return accepted >= before
		case RelayCommandClearContext:
			return running || accepted >= before
		default:
			return accepted > activeOrdinal || accepted >= before
		}
	})
}

// The durable target survives until the control completes, even if the
// worker restarts after the queued prompt was already terminalized.
func (snapshot *RelaySnapshot) IsQueuedRecoveryCancel(command RelayCommand) bool {
	if snapshot.ActivePrompt != nil || snapshot.CancellingPromptID == nil ||
		!IsRestartContinuation(*snapshot.CancellingPromptID) {
		return false
	}
	switch command := command.(type) {
	case RelayCommandCancelTurn:
		return true
	case RelayCommandCancelTurnTarget:
		target, queuedRestart := command.Target.(TurnInterruptTargetQueuedRestart)
		return queuedRestart && *snapshot.CancellingPromptID == target.CommandID
	default:
	}
	return false
}

func (snapshot *RelaySnapshot) IsRelayLocalInterrupt(command RelayCommand) bool {
	if snapshot.IsQueuedRecoveryCancel(command) {
		return true
	}
	exact, ok := command.(RelayCommandCancelTurnTarget)
	if !ok {
		return false
	}
	switch target := exact.Target.(type) {
	case TurnInterruptTargetCapacityRetry:
		// An armed retry has no accepted prompt receipt. If it promoted
		// before cancellation, its dispatch is owned by ACP.
		_, accepted := snapshot.HandledCommands[target.CommandID]
		return !accepted
	case TurnInterruptTargetQuotaRecovery:
		return true
	default:
	}
	return false
}

func (snapshot *RelaySnapshot) IsRelayLocalCommand(command RelayCommand) bool {
	return RelayCommandIsRelayLocal(command) || snapshot.IsRelayLocalInterrupt(command)
}

func relayDispatchSettled(state RelayDispatchState) bool {
	return state == RelayDispatchStateCompleted ||
		state == RelayDispatchStateRejected ||
		state == RelayDispatchStateInterrupted
}

func (snapshot *RelaySnapshot) RecoverRelayLocalIDs() []string {
	return snapshot.AcceptedCommandIDs(func(dispatch RelayDispatchRecord) bool {
		return !relayDispatchSettled(dispatch.State) && snapshot.IsRelayLocalCommand(dispatch.Command)
	})
}

// A restarted relay has no controller to complete a checkpoint barrier,
// whether it was merely accepted, started, or already ready.
func (snapshot *RelaySnapshot) OwnerlessCheckpointIDs() []string {
	return snapshot.AcceptedCommandIDs(func(dispatch RelayDispatchRecord) bool {
		_, barrier := dispatch.Command.(RelayCommandBeginCheckpoint)
		return barrier && !relayDispatchSettled(dispatch.State)
	})
}

// DispatchRecover selects work after relay-local and checkpoint recovery.
func DispatchRecover(durable *DispatchSnapshot) (DispatchMachine, []DispatchEffect) {
	// Retired Cancel has no turn identity. Even a pending one from an old
	// worker must never reach the next harness session.
	ids := durable.snapshot.AcceptedCommandIDs(func(dispatch RelayDispatchRecord) bool {
		_, retired := dispatch.Command.(RelayCommandCancel)
		// Nor is a park question sent late: the session is no longer in the
		// state it was asked in. The agent is asked again after another wait.
		_, question := dispatch.Command.(RelayCommandParkQuestion)
		return dispatch.State == RelayDispatchStateInFlight || ((retired || question) && !relayDispatchSettled(dispatch.State))
	})
	return DispatchMachine{committed: durable}, []DispatchEffect{DispatchEffectRecoveryCommands{CommandIDs: ids}}
}

// SubmitResult is the verdict on a submitted command ID.
//
//sumtype:decl
type SubmitResult interface {
	isSubmitResult()
}

type SubmitResultNew struct{}

type SubmitResultDuplicate struct{ Ordinal uint64 }

type SubmitResultConflict struct{}

func (SubmitResultNew) isSubmitResult()       {}
func (SubmitResultDuplicate) isSubmitResult() {}
func (SubmitResultConflict) isSubmitResult()  {}

// InterruptDecision is what to do about an interrupted command.
//
//sumtype:decl
type InterruptDecision interface {
	isInterruptDecision()
}

// InterruptDecisionAlreadyTerminal is AlreadyTerminal(u64).
type InterruptDecisionAlreadyTerminal struct{ Ordinal uint64 }

// InterruptDecisionRecord is Record(Box<RelayObservation>).
type InterruptDecisionRecord struct{ Observation RelayObservation }

func (InterruptDecisionAlreadyTerminal) isInterruptDecision() {}
func (InterruptDecisionRecord) isInterruptDecision()          {}

// debugAssert is Rust's debug_assert!: a programming error, checked where
// Rust's debug builds check it (tests).
func debugAssert(ok bool, message string) {
	if !ok && testing.Testing() {
		panic(message)
	}
}

func (s *RelaySnapshot) localDispatch(id string) (RelayDispatchRecord, error) {
	dispatch, ok := s.Dispatches[id]
	if !ok {
		return dispatch, fmt.Errorf("unknown relay-local command %s", id)
	}
	if !s.IsRelayLocalCommand(dispatch.Command) {
		return dispatch, fmt.Errorf("command %s is not relay-local", id)
	}
	return dispatch, nil
}

// localFinish chooses the observations before completion. A notice precedes
// the start even on replay, where the transcript keys it on the command ID.
func localFinish(s *RelaySnapshot, id string) []DispatchEffect {
	if s.HandledCommands[id].TerminalOrdinal != nil {
		return nil
	}
	dispatch, err := s.localDispatch(id)
	if err != nil {
		return []DispatchEffect{DispatchEffectLocalFinish{Err: err}}
	}
	command := dispatch.Command
	if s.IsRelayLocalInterrupt(command) {
		var finish DispatchEffectLocalFinish
		if s.IsQueuedRecoveryCancel(command) {
			target := *s.CancellingPromptID
			if s.HandledCommands[target].TerminalOrdinal == nil {
				words := l10n.Msg("User cancelled queued restart recovery")
				finish.Interrupt = &DispatchEventInterrupt{CommandID: target, Reason: OutcomeReasonRequestedCancellation, Message: words.English(), Words: &words}
			}
		}
		return []DispatchEffect{finish}
	}
	finish := DispatchEffectLocalFinish{Start: dispatch.State == RelayDispatchStateQueued, ReleasesHistory: ReleasesHistory(command)}
	switch command := command.(type) {
	case RelayCommandRecordNotice:
		finish.Notice = &RelayObservationNotice{Message: command.Text, Words: command.Words}
	case RelayCommandSetQuotaRecovery:
		if command.Recovery != nil {
			finish.Notice = &RelayObservationNotice{Message: command.Recovery.Notice}
		}
	default:
	}
	return []DispatchEffect{finish}
}

// localOutcome reads the staged view after any interruption, notice and start.
func localOutcome(s *RelaySnapshot, id string, command RelayCommand) RelayCommandOutcome {
	if s.IsRelayLocalInterrupt(command) {
		return RelayCommandOutcomeCancelled{}
	}
	switch command := command.(type) {
	case RelayCommandCompleteCheckpoint:
		return RelayCommandOutcomeCheckpointCompleted{}
	case RelayCommandReleaseCheckpoint:
		return RelayCommandOutcomeCheckpointReleased{}
	case RelayCommandAdvanceRecoveryFloor:
		return RelayCommandOutcomeRecoveryFloorAdvanced{}
	case RelayCommandRecordLocalHandback:
		if ids := RecordLocalHandback(s, &command.Handback, false).Withdraw; len(ids) != 0 {
			return RelayCommandOutcomeQueueChanged{RemovedCommandIds: ids}
		}
	case RelayCommandRemoveQueuedPrompt:
		ids := []string{}
		if queuedIndex(s, command.QueuedCommandID) >= 0 {
			ids = append(ids, command.QueuedCommandID)
		}
		return RelayCommandOutcomeQueueChanged{RemovedCommandIds: ids}
	case RelayCommandClearQueuedPrompts:
		return RelayCommandOutcomeQueueChanged{RemovedCommandIds: s.ClearedQueuedPrompts(id)}
	default:
	}
	return RelayCommandOutcomeNoticeRecorded{}
}

// For settings, read the folded reply catalogue. The request may spell
// the value differently or name a selector the reply no longer offers.
func (s *RelaySnapshot) completionNotice(command RelayCommand, outcome RelayCommandOutcome) *RelayObservationNotice {
	notice := func(words l10n.Message) *RelayObservationNotice {
		return &RelayObservationNotice{Message: words.English(), Words: &words}
	}
	switch command := command.(type) {
	case RelayCommandSetConfig:
		if _, ok := outcome.(RelayCommandOutcomeConfigured); ok {
			if value, offered := s.ConfigInUse(command.Key); offered {
				return notice(l10n.Msg("%s set to %s", command.Key, value))
			}
			return notice(l10n.Msg("The harness accepted the %s change but no longer offers this setting", command.Key))
		}
	case RelayCommandRestoreExecutionMode:
		if _, ok := outcome.(RelayCommandOutcomeConfigured); ok {
			return notice(l10n.Msg("Execution policy restored"))
		}
	case RelayCommandSetSessionMode:
		if _, ok := outcome.(RelayCommandOutcomeSessionModeSet); ok {
			return notice(l10n.Msg("Session mode: %s", command.ModeID))
		}
	case RelayCommandGoalControl:
		if _, ok := outcome.(RelayCommandOutcomeGoalControlled); ok {
			return notice(l10n.Msg("Goal: %s", command.Action.AsStr()))
		}
	default:
	}
	return nil
}

// A TurnSettlement releases the boundary steer and held harness turn
// after any activity transition and classifier handoff.
type TurnSettlement struct {
	PersistActivity bool
	InferIdle       bool
}

// CompletedTurn reads the goal after the completion has been published.
func (s *RelaySnapshot) CompletedTurn(prompt *RelayCommandOutcomePrompt) TurnSettlement {
	return TurnSettlement{
		PersistActivity: !s.Goal.Running(),
		InferIdle:       prompt.StopReason == AwaitingInputStopReason || prompt.StopReason == InferredFinishedStopReason,
	}
}

// FailedTurnSettlement covers both rejected and interrupted prompts. Their activity
// transition is unconditional, including while a goal is running.
func FailedTurnSettlement(command RelayCommandKind) *TurnSettlement {
	if command != RelayCommandKindPrompt {
		return nil
	}
	return &TurnSettlement{PersistActivity: true}
}

// PromoteAfterInterruption uses readiness after all held work has settled.
func PromoteAfterInterruption(reason OutcomeReason, acpReady bool) bool {
	return reason != OutcomeReasonWorkerRestarted || acpReady
}

func commandCompletion(id string, command RelayCommand, outcome RelayCommandOutcome) []DispatchEffect {
	var barrierCommandID *string
	switch command := command.(type) {
	case RelayCommandCompleteCheckpoint:
		barrierCommandID = ptrTo(command.BarrierCommandID)
	case RelayCommandReleaseCheckpoint:
		barrierCommandID = ptrTo(command.BarrierCommandID)
	default:
	}
	kind := RelayCommandKindOf(command)
	return []DispatchEffect{DispatchEffectOutcome{Observation: RelayObservationCommandCompleted{
		BarrierCommandID: barrierCommandID,
		Command:          &kind,
		CommandID:        id,
		Outcome:          outcome,
	}}}
}

// DispatchStep applies one event to the machine and returns the effects the
// caller must carry out.
func DispatchStep(machine *DispatchMachine, event DispatchEvent) []DispatchEffect {
	_, committed := event.(DispatchEventCommitted)
	_, journalCommitted := event.(DispatchEventJournalCommitted)
	debugAssert(machine.pending == nil || committed || journalCommitted,
		"dispatch machine stepped with a commit pending")
	switch event := event.(type) {
	case DispatchEventRetryDue:
		return []DispatchEffect{DispatchEffectRetryAllowed{Allowed: mayRetryDispatchNow(machine.snapshot(), event.Facts, event.Kind)}}
	case DispatchEventFinishLocal:
		return localFinish(machine.snapshot(), event.CommandID)
	case DispatchEventCompleteLocal:
		snapshot := machine.snapshot()
		dispatch, err := snapshot.localDispatch(event.CommandID)
		if err != nil {
			return []DispatchEffect{DispatchEffectOutcome{Err: err}}
		}
		return commandCompletion(event.CommandID, dispatch.Command, localOutcome(snapshot, event.CommandID, dispatch.Command))
	case DispatchEventComplete:
		dispatch, ok := machine.snapshot().Dispatches[event.CommandID]
		if !ok {
			panic(fmt.Sprintf("dispatch %s is not in the snapshot", event.CommandID))
		}
		return commandCompletion(event.CommandID, dispatch.Command, event.Outcome)
	case DispatchEventReject:
		dispatch, ok := machine.snapshot().Dispatches[event.CommandID]
		if !ok {
			return []DispatchEffect{DispatchEffectOutcome{Err: fmt.Errorf("unknown relay command %s", event.CommandID)}}
		}
		reason := event.Reason
		return []DispatchEffect{DispatchEffectOutcome{Observation: RelayObservationCommandRejected{
			Reason:    &reason,
			CommandID: event.CommandID,
			Command:   RelayCommandKindOf(dispatch.Command),
			Message:   event.Message,
		}}}
	case DispatchEventPromoteQueued:
		return promoteQueued(machine.snapshot(), event)
	case DispatchEventValidateSteer:
		validation := event.Validation
		var current RelayCommand
		switch validation.Command.(type) {
		case RelayCommandSteer:
			current = QueuedTurnTarget(machine.snapshot(), true)
		case RelayCommandApplyQueuedFor:
			current = QueuedTurnTarget(machine.snapshot(), false)
		default:
			current = validation.Interrupt
		}
		valid := current != nil && RelayCommandsEqual(current, validation.Command) &&
			((validation.Primary != nil && RelayCommandsEqual(validation.Primary, validation.Command)) ||
				(validation.Interrupt != nil && RelayCommandsEqual(validation.Interrupt, validation.Command)))
		return []DispatchEffect{DispatchEffectSteerValid{Valid: valid}}
	case DispatchEventResolveSteer:
		snapshot := machine.snapshot()
		var refusal string
		switch steering := snapshot.Steering; {
		case steering == nil || steering.CommandID != event.SteeringID:
			refusal = PublicRefusalSteeringChanged
		default:
			if _, held := steering.UncertainHeldPrompt(); !held || snapshot.ActivePrompt != nil {
				refusal = PublicRefusalWaitOriginalTurn
			}
		}
		return []DispatchEffect{DispatchEffectSteerResolution{Refusal: refusal}}
	case DispatchEventAutomaticSteer:
		snapshot := machine.snapshot()
		context := event.Context
		allowed := context.Enabled &&
			!context.CheckpointOnly &&
			!context.HeldClaudeTurn &&
			!(context.Antigravity && len(snapshot.PendingElicitations) != 0) &&
			!context.HookTurnEnd &&
			snapshot.ActivePrompt != nil && !IsParkQuestion(snapshot.ActivePrompt.CommandID) && func() bool {
			prompt := snapshot.ActivePrompt
			dispatch, ok := snapshot.Dispatches[prompt.CommandID]
			if !ok || dispatch.State != RelayDispatchStateInFlight {
				return false
			}
			if snapshot.CancellingPromptID != nil || snapshot.CheckpointBarrier != nil {
				return false
			}
			steering := snapshot.Steering
			return !(steering != nil && (steering.HoldsQueue() ||
				(steering.ActivePromptID == prompt.CommandID && steering.Status != SteeringStatusApplied)))
		}()
		if allowed {
			return []DispatchEffect{DispatchEffectAutomaticSteerNeedsCheckpoint{}}
		}
		return []DispatchEffect{DispatchEffectAutomaticSteerAllowed{Allowed: false}}
	case DispatchEventAutomaticSteerCheckpoint:
		if event.Pending {
			return []DispatchEffect{DispatchEffectAutomaticSteerAllowed{Allowed: false}}
		}
		return []DispatchEffect{DispatchEffectAutomaticSteerNeedsClose{}}
	case DispatchEventAutomaticSteerClose:
		return []DispatchEffect{DispatchEffectAutomaticSteerAllowed{Allowed: !event.Pending}}
	case DispatchEventSteeringTransition:
		steering := SteeringEventApply(event.Transition, machine.snapshot().Steering)
		return []DispatchEffect{DispatchEffectSteeringState{Steering: steering}}
	case DispatchEventFinalizeSteering:
		snapshot := machine.snapshot()
		return []DispatchEffect{DispatchEffectFinalizeSteering{Resolve: steeringEventNeedsFinalization(
			snapshot.Steering, QueuedRelayPromptIDs(snapshot.QueuedPrompts))}}
	case DispatchEventValidateCompletion:
		dispatch, ok := machine.snapshot().Dispatches[event.CommandID]
		var err error
		switch {
		case !ok:
			err = fmt.Errorf("unknown relay command %s", event.CommandID)
		case dispatch.State != RelayDispatchStateInFlight:
			err = fmt.Errorf("relay command %s is not in flight", event.CommandID)
		default:
			if _, barrier := dispatch.Command.(RelayCommandBeginCheckpoint); barrier {
				err = errors.New("checkpoint barriers complete through record_checkpoint_ready")
			}
		}
		if err != nil {
			return []DispatchEffect{DispatchEffectCompletionValidation{Err: err}}
		}
		validation := DispatchEffectCompletionValidation{Notice: machine.snapshot().completionNotice(dispatch.Command, event.Outcome)}
		if prompt, ok := event.Outcome.(RelayCommandOutcomePrompt); ok {
			prompt.WorkFacts = DeepClone(prompt.WorkFacts)
			validation.Prompt = &prompt
		}
		return []DispatchEffect{validation}
	case DispatchEventPreparedCommandBatch:
		// One acceptance or legacy finish can interrupt one queued restart.
		// Only the committed interruption releases its follow-up work.
		pending := &pendingCommit{journal: true}
		for _, staged := range event.Events {
			if interrupted, ok := staged.Observation.(RelayObservationCommandInterrupted); ok {
				debugAssert(pending.settle == nil, "one command batch interrupted two targets")
				pending.settle = &DispatchEffectSettleInterruption{
					CommandID: interrupted.CommandID, Command: interrupted.Command,
					Reason: *interrupted.Reason, Message: interrupted.Message,
				}
			}
		}
		machine.pending = pending
		return []DispatchEffect{DispatchEffectPersistCommandBatch{}}
	case DispatchEventPreparedJournal:
		machine.pending = &pendingCommit{journal: true}
		return []DispatchEffect{DispatchEffectPersistJournal{Event: event.Event}}
	case DispatchEventJournalCommitted:
		if machine.pending == nil || !machine.pending.journal {
			panic("journal commit result without pending journal write")
		}
		settle := machine.pending.settle
		machine.pending = nil
		if event.Durable != nil {
			machine.committed = DispatchSnapshotOwned(*event.Durable)
			if settle != nil {
				return []DispatchEffect{*settle}
			}
		}
		return nil
	case DispatchEventRecoverCommand:
		dispatch, ok := machine.snapshot().Dispatches[event.CommandID]
		if !ok {
			panic(fmt.Sprintf("dispatch %s is not in the snapshot", event.CommandID))
		}
		effect := DispatchEffectRecoveryCommand{Command: RecoveryCommandOther}
		switch command := dispatch.Command.(type) {
		case RelayCommandCancel:
			effect.Command = RecoveryCommandRetiredCancel
		case RelayCommandClose:
			effect.Command = RecoveryCommandRetryClose
		case RelayCommandRunUserShell:
			effect.Command = RecoveryCommandInterruptedShell
			message := "worker restarted while the shell command was running; it was not replayed"
			effect.Shell = RelayCommandOutcomeUserShell{Result: UserShellResult{
				Command: command.Command,
				Status:  UserShellStatusInterrupted,
				Error:   &message,
			}}
		default:
		}
		return []DispatchEffect{effect}
	case DispatchEventCheckControls:
		s := machine.snapshot()
		return s.preClaimRejections(func(dispatch RelayDispatchRecord) string {
			if dispatch.State != RelayDispatchStateQueued && dispatch.State != RelayDispatchStatePending {
				return ""
			}
			return s.staleControl(dispatch.Command, event.CancellableTurn)
		})
	case DispatchEventCheckCheckpoints:
		s := machine.snapshot()
		if s.UncertainHeldPrompt() == "" {
			return []DispatchEffect{DispatchEffectRejections{}}
		}
		return s.preClaimRejections(func(dispatch RelayDispatchRecord) string {
			if checkpoint, ok := dispatch.Command.(RelayCommandBeginCheckpoint); ok && dispatch.State == RelayDispatchStateQueued {
				return s.CheckpointSteeringRefusal(checkpoint)
			}
			return ""
		})
	case DispatchEventSelectStarts:
		return []DispatchEffect{DispatchEffectStartCommands{CommandIDs: selectStarts(machine.snapshot(), event)}}
	case DispatchEventSelectClaims:
		snapshot := machine.snapshot()
		barrier := snapshot.CheckpointBarrier
		var claimable []DispatchClaimable
		ids := snapshot.AcceptedCommandIDs(func(dispatch RelayDispatchRecord) bool {
			return dispatch.State == RelayDispatchStatePending
		})
		for _, id := range ids {
			dispatch := snapshot.Dispatches[id]
			// A prompt may already have been promoted before Plan restoration failed.
			_, steer := dispatch.Command.(RelayCommandSteer)
			if snapshot.PlanDecisionPending() && (steer || RelayCommandIsQueueEntry(dispatch.Command)) {
				continue
			}
			if !event.SteeringUsesAcp && steer {
				continue
			}
			handled := snapshot.HandledCommands[id]
			if barrier != nil {
				if id != *barrier {
					continue
				}
				if event.MaxCheckpointOrdinal == nil || handled.AcceptedOrdinal > *event.MaxCheckpointOrdinal {
					continue
				}
			}
			claimable = append(claimable, DispatchClaimable{Ordinal: handled.AcceptedOrdinal, CommandID: id})
		}
		if len(claimable) > event.Maximum {
			claimable = claimable[:event.Maximum]
		}
		return []DispatchEffect{DispatchEffectClaimable{Claims: claimable}}
	case DispatchEventInterrupt:
		snapshot := machine.snapshot()
		if event.Reason == OutcomeReasonWorkerRestarted {
			if handled, ok := snapshot.HandledCommands[event.CommandID]; ok && handled.TerminalOrdinal != nil {
				return []DispatchEffect{DispatchEffectInterrupted{Decision: InterruptDecisionAlreadyTerminal{Ordinal: *handled.TerminalOrdinal}}}
			}
		}
		dispatch, ok := snapshot.Dispatches[event.CommandID]
		if !ok {
			return []DispatchEffect{DispatchEffectInterrupted{Err: fmt.Errorf("unknown relay command %s", event.CommandID)}}
		}
		command := RelayCommandKindOf(dispatch.Command)
		var continuationID *string
		if event.Reason == OutcomeReasonWorkerRestarted && command == RelayCommandKindPrompt &&
			dispatch.State == RelayDispatchStateInFlight &&
			// The park question is dropped, never continued. When its agent
			// was at work, the conversation shows the interruption.
			!IsParkQuestion(event.CommandID) &&
			(snapshot.CancellingPromptID == nil || *snapshot.CancellingPromptID != event.CommandID) {
			continuationID = ptrTo(snapshot.RestartContinuationID(event.CommandID))
		}
		reason := event.Reason
		return []DispatchEffect{DispatchEffectInterrupted{Decision: InterruptDecisionRecord{Observation: RelayObservationCommandInterrupted{
			ContinuationID: continuationID,
			Reason:         &reason,
			CommandID:      event.CommandID,
			Command:        command,
			Message:        event.Message,
			Words:          event.Words,
		}}}}
	case DispatchEventSubmit:
		handled, ok := machine.snapshot().HandledCommands[event.CommandID]
		if !ok {
			return []DispatchEffect{DispatchEffectReply{Result: SubmitResultNew{}}}
		}
		var live RelayCommand
		if dispatch, ok := machine.snapshot().Dispatches[event.CommandID]; ok {
			live = dispatch.Command
		}
		matches, err := handled.MatchesCommand(live, event.Command)
		switch {
		case err != nil:
			return []DispatchEffect{DispatchEffectReply{Err: err}}
		case matches:
			return []DispatchEffect{DispatchEffectReply{Result: SubmitResultDuplicate{Ordinal: handled.AcceptedOrdinal}}}
		}
		return []DispatchEffect{DispatchEffectReply{Result: SubmitResultConflict{}}}
	case DispatchEventClaimReady:
		if len(event.Claims) == 0 {
			return nil
		}
		if machine.committed == nil {
			panic("claim requires a snapshot")
		}
		next := machine.committed.intoOwned()
		machine.committed = nil
		nativePrompt := false
		for _, claim := range event.Claims {
			dispatch, ok := next.Dispatches[claim.CommandID]
			if !ok {
				panic("claimable command disappeared")
			}
			debugAssert(dispatch.State == RelayDispatchStatePending, "claimed a command that is not pending")
			dispatch.State = RelayDispatchStateInFlight
			if launch := next.AcceptedLaunch; launch != nil {
				switch target := claim.Command.(type) {
				case RelayCommandSetConfig:
					dispatch.EnteringPlan = launch.Harness.IsPlanSelection(target.Key, target.Value)
				case RelayCommandSetSessionMode:
					dispatch.EnteringPlan = launch.Harness.IsPlanSelection("mode", target.ModeID)
				default:
				}
			}
			next.Dispatches[claim.CommandID] = dispatch
			if _, prompt := RelayCommandPromptBlocks(dispatch.Command); prompt {
				nativePrompt = true
			}
		}
		if nativePrompt && next.NativeUseEvidence != nil && next.NativeUseEvidence.Usage == NativeSessionUseUnused {
			next.NativeSessionUsed = true
			next.RecordNativeUse(NativeSessionUseUnknown)
		}
		machine.pending = &pendingCommit{claims: event.Claims}
		return []DispatchEffect{DispatchEffectPersist{Snapshot: &next}}
	case DispatchEventCommitted:
		pending := machine.pending
		machine.pending = nil
		if pending == nil || pending.journal {
			panic("claim commit result without pending claim")
		}
		if event.Success {
			return []DispatchEffect{DispatchEffectSendToHarness{Claims: pending.claims}}
		}
		return nil
	}
	panic(fmt.Sprintf("unknown dispatch event %T", event))
}
