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
	"reflect"
	"slices"
	"strings"
	"testing"

	acpschema "github.com/BrokkAi/acp-go/schema"

	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

// RetryKind carries the inputs specific to a retry attempt.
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

// BlocksAutomaticRetry reports whether the work waits on a person or the
// session is ending. This withdraws authentication intent and prevents a
// due capacity retry from entering the queue.
func (s *RelaySnapshot) BlocksAutomaticRetry() bool {
	_, closing := s.PendingCloseBarrierID()
	return closing || len(s.AssessmentQuestions) > 0 || s.Goal.BudgetLimited() ||
		(s.Goal.Snapshot != nil && s.Goal.Snapshot.Status == "paused")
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
		deadline, armed := snapshot.CapacityRetry.Deadline()
		return armed && deadline == kind.DueDeadlineMs &&
			!snapshot.BlocksAutomaticRetry() && QuietOf(&facts).IsYes()
	}
	panic(fmt.Sprintf("unknown retry kind %T", kind))
}

func promoteQueued(snapshot *RelaySnapshot, event DispatchEventPromoteQueued) []DispatchEffect {
	if event.StartupPrefix || event.LiveBaseline || snapshot.InPlaceMoveHold != nil || snapshot.PlanDecisionPending() {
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
		snapshot.SealedByClose() ||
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

// Keep the head selected before expiry, but read the published snapshot
// after any hook return. Only an empty queue can request a mailbox wake.
func (s *RelaySnapshot) resumePromotion(event DispatchEventResumePromotion) []DispatchEffect {
	if id := event.Promotion.CommandID; id != nil {
		ordinal := uint64(math.MaxUint64)
		if queued, ok := s.HandledCommands[*id]; ok {
			ordinal = queued.AcceptedOrdinal
		}
		for shell := range s.ActiveUserShells {
			if running, ok := s.HandledCommands[shell]; ok && running.AcceptedOrdinal < ordinal {
				return nil
			}
		}
		return []DispatchEffect{event.Promotion}
	}
	if event.SteerLeased || event.HookLeased || s.MailboxHookLease != nil {
		return nil
	}
	first := FirstWakingMailboxEvent(s.PendingMailboxEvents)
	if first == nil {
		return nil
	}
	check := DispatchEffectCheckMailboxWake{}
	if event.Codex {
		check.ParentPartition = new(first.IsParentMessage())
	}
	return []DispatchEffect{check}
}

// Command consumes activity facts at the same serialized cut. With no
// reservations, the first waking event guarantees a nonempty partition.
func (check DispatchEffectCheckMailboxWake) Command(s *RelaySnapshot, facts ActivityFacts) *RelayCommandMailboxWake {
	if !CanSubmit(&facts) || s.TurnCancellationPending() {
		return nil
	}
	return &RelayCommandMailboxWake{Events: s.PendingMailboxPartition(LocalMailboxLeases{}, check.ParentPartition)}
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

// CheckpointHeldOrPending excludes new mail and local admissions as soon
// as a checkpoint is queued, even before the barrier is held.
func (snapshot *RelaySnapshot) CheckpointHeldOrPending() bool {
	return snapshot.CheckpointBarrier != nil || snapshot.PendingCheckpointBarrierOtherThan(nil)
}

// PendingCheckpointBarrierOtherThan is whether a checkpoint barrier other than
// commandID is queued, pending or in flight.
func (snapshot *RelaySnapshot) PendingCheckpointBarrierOtherThan(commandID *string) bool {
	for id, dispatch := range snapshot.Dispatches {
		if commandID != nil && *commandID == id {
			continue
		}
		if dispatch.liveCheckpoint() {
			return true
		}
	}
	return false
}

func (d RelayDispatchRecord) liveCheckpoint() bool {
	_, checkpoint := d.Command.(RelayCommandBeginCheckpoint)
	return checkpoint && (d.State == RelayDispatchStateQueued || d.State == RelayDispatchStatePending || d.State == RelayDispatchStateInFlight)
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
	CommandID           string
	Command             RelayCommand
	Codex, Quiesced     bool
	ParkQuestionGranted string
}

// Only a new command reaches inspection. The worker supplies facts for its
// command kind, including the result of reading any prompt attachments.
type DispatchEventInspectSubmission struct {
	CommandID                      string
	Command                        RelayCommand
	InsertAtFront, CheckpointOnly  bool
	ClearSupported, BackgroundWork bool
	AttachmentErr                  error
	WakePartition                  []MailboxEvent
	InterruptTarget                TurnInterruptTarget
	HeldClaudeTurn                 bool
	Controls                       TurnControls
}

type DispatchEventSubmissionFlushed struct {
	CommandID      string
	Command        RelayCommand
	CheckpointOnly bool
	WorkReserved   bool
	CutSpoiledFor  *string
}

type DispatchEventSubmissionDigest struct {
	Floor  RelayCommandAdvanceRecoveryFloor
	Digest string
	Found  bool
}

type DispatchEventSubmissionActivity struct {
	Command RelayCommand
	Facts   ActivityFacts
}

type DispatchEventClaimReady struct{ Claims []ClaimedRelayCommand }

type DispatchEventRetryDue struct {
	Facts ActivityFacts
	Kind  RetryKind
}

type DispatchEventPromoteQueued struct {
	StartupPrefix, LiveBaseline, CheckpointOnly, AcpReady bool
}

type DispatchEventResumePromotion struct {
	Promotion                      DispatchEffectQueuePromotion
	SteerLeased, HookLeased, Codex bool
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
	Codex                bool
	Leases               LocalMailboxLeases
}

type MailboxSteerPreflight struct {
	CheckpointOnly  bool
	AcpConfigured   bool
	SteerLeased     bool
	BlockedPromptID string
}

// DispatchEventSelectMailboxSteer describes the routes available after
// expiry has returned any expired hook lease to the pending list.
type DispatchEventSelectMailboxSteer struct {
	Leases      LocalMailboxLeases
	WholeBatch  bool
	Codex       bool
	CodexParent bool
}

type DispatchEventBoundaryTurnEnded struct {
	ActivePromptID string
	UsesACP        bool
	Lease          *MailboxHookLease
}

type DispatchEventAckMailboxSteer struct {
	LeaseID, ActivePromptID string
	HeldID                  *string
	Events                  []MailboxEvent
}

type DispatchEventAckMailboxHook struct {
	LeaseID  string
	Local    *MailboxHookLease
	Quiesced bool
}

type DispatchEventLocalLifecycle struct{ CommandID string }

type DispatchEventSelectShellStarts struct {
	MaximumRuns                  int
	LiveBaseline, CheckpointOnly bool
}

type DispatchEventControllerDisconnected struct {
	CommandID string
	Quiesced  bool
}

type DispatchEventCheckpointReady struct{ CommandID string }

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
	Words     *l10n.Message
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

func (DispatchEventInspectSubmission) isDispatchEvent()        {}
func (DispatchEventSubmissionFlushed) isDispatchEvent()        {}
func (DispatchEventSubmissionDigest) isDispatchEvent()         {}
func (DispatchEventSubmissionActivity) isDispatchEvent()       {}
func (DispatchEventSubmit) isDispatchEvent()                   {}
func (DispatchEventClaimReady) isDispatchEvent()               {}
func (DispatchEventRetryDue) isDispatchEvent()                 {}
func (DispatchEventPromoteQueued) isDispatchEvent()            {}
func (DispatchEventResumePromotion) isDispatchEvent()          {}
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
func (DispatchEventSelectMailboxSteer) isDispatchEvent()       {}
func (DispatchEventSelectClaims) isDispatchEvent()             {}
func (DispatchEventBoundaryTurnEnded) isDispatchEvent()        {}
func (DispatchEventAckMailboxSteer) isDispatchEvent()          {}
func (DispatchEventAckMailboxHook) isDispatchEvent()           {}
func (DispatchEventLocalLifecycle) isDispatchEvent()           {}
func (DispatchEventSelectShellStarts) isDispatchEvent()        {}
func (DispatchEventControllerDisconnected) isDispatchEvent()   {}
func (DispatchEventCheckpointReady) isDispatchEvent()          {}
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

// Capture the operation before returning its lease can change the snapshot.
type DispatchEffectBoundarySteer struct {
	Steering    *MailboxHookSteering
	ReturnLease bool
	Err         error
}

// ReleaseStale clears a matching steer lease whose turn is gone. A live
// acknowledgement releases ownership only when its delivery is published.
type DispatchEffectMailboxAck struct {
	ReleaseStale bool
	CommandID    *string
	Delivery     *RelayObservationMailboxEventsDelivered
	Err          error
}

// A lifecycle pass may reject, wait, or claim after an optional start.
type DispatchEffectLocalLifecycle struct {
	Reject *DispatchEventReject
	Start  bool
	Claim  *ClaimedRelayCommand
}

type DispatchEffectClaimable struct {
	Claims  []DispatchClaimable
	Mailbox *RelayObservationMailboxEventsDelivered
}

type DispatchEffectMailboxSteer struct {
	ActivePromptID string
	Events         []MailboxEvent
}

// DispatchEffectQueuePromotion opens the queue. A nil ID means the queue
// is empty. After expiry only a head ready to start emits this effect again.
type DispatchEffectQueuePromotion struct{ CommandID *string }

// Sample worker activity only when a wake is possible.
type DispatchEffectCheckMailboxWake struct{ ParentPartition *bool }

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
func (DispatchEffectBoundarySteer) isDispatchEffect()                 {}
func (DispatchEffectMailboxAck) isDispatchEffect()                    {}
func (DispatchEffectLocalLifecycle) isDispatchEffect()                {}
func (DispatchEffectMailboxSteer) isDispatchEffect()                  {}
func (DispatchEffectClaimable) isDispatchEffect()                     {}
func (DispatchEffectQueuePromotion) isDispatchEffect()                {}
func (DispatchEffectCheckMailboxWake) isDispatchEffect()              {}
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
	snapshot.sortByAcceptance(ids)
	return ids
}

func (snapshot *RelaySnapshot) sortByAcceptance(ids []string) {
	slices.SortFunc(ids, func(a, b string) int {
		ordinals := cmp.Compare(snapshot.HandledCommands[a].AcceptedOrdinal, snapshot.HandledCommands[b].AcceptedOrdinal)
		return cmp.Or(ordinals, cmp.Compare(a, b))
	})
}

func (d RelayDispatchRecord) localLifecycleCandidate() bool {
	if d.State != RelayDispatchStateQueued && d.State != RelayDispatchStatePending {
		return false
	}
	switch d.Command.(type) {
	case RelayCommandBeginCheckpoint, RelayCommandClose:
		return true
	default:
		return false
	}
}

// LocalLifecycleIDs fixes the pass before any start or rejection can promote
// work. A missing receipt retains the local coordinator's zero ordinal.
func (s *RelaySnapshot) LocalLifecycleIDs() []string {
	var ids []string
	for id, d := range s.Dispatches {
		if d.localLifecycleCandidate() {
			ids = append(ids, id)
		}
	}
	s.sortByAcceptance(ids)
	return ids
}

// Re-read steering and the barrier after each earlier command in this pass.
func (s *RelaySnapshot) localLifecycle(id string) DispatchEffectLocalLifecycle {
	d := s.Dispatches[id]
	if !d.localLifecycleCandidate() {
		return DispatchEffectLocalLifecycle{}
	}
	if checkpoint, ok := d.Command.(RelayCommandBeginCheckpoint); ok {
		if s.Steering != nil && s.Steering.IsSettling() {
			return DispatchEffectLocalLifecycle{}
		}
		if refusal := s.CheckpointSteeringRefusal(checkpoint); refusal != "" {
			return DispatchEffectLocalLifecycle{Reject: &DispatchEventReject{
				CommandID: id, Reason: OutcomeReasonAdmissionRejected, Message: refusal,
			}}
		}
	}
	// Close seals the cut on acceptance but waits for its release to run.
	if s.CheckpointBarrier != nil {
		return DispatchEffectLocalLifecycle{}
	}
	return DispatchEffectLocalLifecycle{
		Start: d.State == RelayDispatchStateQueued,
		Claim: &ClaimedRelayCommand{CommandID: id, Command: d.Command, AcceptedOrdinal: s.HandledCommands[id].AcceptedOrdinal},
	}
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

// WorkerWritesHeld reports whether this ready cut still holds worker output.
// Ending a hold early only affects the barrier it named.
func (s *RelaySnapshot) WorkerWritesHeld(endedFor *string) bool {
	return s.CheckpointReadyThrough != nil && s.CheckpointBarrier != nil &&
		(endedFor == nil || *endedFor != *s.CheckpointBarrier)
}

// EndsCheckpointHold applies to a write already selected for publication.
// Queuing a control introduces its command before a dispatch record exists.
func (s *RelaySnapshot) EndsCheckpointHold(endedFor, commandID *string, observation RelayObservation) bool {
	if !s.WorkerWritesHeld(endedFor) {
		return false
	}
	if _, closing := s.PendingCloseBarrierID(); closing {
		return false
	}
	var command RelayCommand
	if queued, ok := observation.(RelayObservationCommandQueued); ok {
		command = queued.Command
	} else if commandID != nil {
		command = s.Dispatches[*commandID].Command
	}
	switch command.(type) {
	case RelayCommandBeginCheckpoint, RelayCommandCompleteCheckpoint, RelayCommandReleaseCheckpoint, RelayCommandClose:
		return false
	default:
		return true
	}
}

type HeldWriteDisposition uint8

const (
	KeepHeldWrites HeldWriteDisposition = iota
	DropHeldWrites
	ReplayHeldWrites
)

func (s *RelaySnapshot) SettleHeldWrites(endedFor *string) HeldWriteDisposition {
	if s.WorkerWritesHeld(endedFor) {
		return KeepHeldWrites
	}
	if _, closing := s.PendingCloseBarrierID(); closing {
		return DropHeldWrites
	}
	return ReplayHeldWrites
}

// Only output known not to change agent work may wait behind a ready cut.
func ObservationCanWait(observation RelayObservation) bool {
	switch observed := observation.(type) {
	case RelayObservationSessionUpdate, RelayObservationNotice, RelayObservationWarning:
		return true
	case RelayObservationNativeAgent:
		_, update := observed.Event.(NativeAgentEventUpdate)
		return update
	default:
		return false
	}
}

// SessionUpdateCanWait previews a held update without advancing the goal.
// Probe the adapter's turn evidence only for an unchanged goal. The worker
// applies the update afresh after replaying any earlier writes.
func (s *RelaySnapshot) SessionUpdateCanWait(update *acpschema.SessionUpdate, opensTurn func(*acpschema.SessionUpdate) bool) (bool, error) {
	goal := s.Goal
	if _, err := goal.Apply(update); err != nil {
		return false, err
	}
	return reflect.DeepEqual(goal, s.Goal) && !opensTurn(update), nil
}

// A cancellation suppresses its queued run even if the cancellation's
// receipt is missing. Only accepted commands can themselves start.
func (s *RelaySnapshot) selectShellStarts(event DispatchEventSelectShellStarts) []DispatchClaimable {
	if event.CheckpointOnly || s.CheckpointBarrier != nil {
		return nil
	}
	slots := event.MaximumRuns
	if event.LiveBaseline || s.InPlaceMoveHold != nil {
		slots = 0
	}
	cutoff := uint64(math.MaxUint64)
	if _, ordinal, ok := s.NextQueuedCheckpoint(); ok {
		cutoff = ordinal
	}
	cancelled := map[string]bool{}
	for _, d := range s.Dispatches {
		if cancel, ok := d.Command.(RelayCommandCancelUserShell); ok && d.State == RelayDispatchStateQueued {
			cancelled[cancel.ShellCommandID] = true
		}
	}
	ids := s.AcceptedCommandIDs(func(d RelayDispatchRecord) bool {
		return d.State == RelayDispatchStateQueued && RelayCommandIsEffectfulUserShell(d.Command)
	})
	// Walk acceptance order once. Only runs consume slots or wait behind
	// a queued checkpoint. A full pool must still admit a cancellation.
	selected := make([]DispatchClaimable, 0, len(ids))
	for _, id := range ids {
		accepted := s.HandledCommands[id].AcceptedOrdinal
		if _, run := s.Dispatches[id].Command.(RelayCommandRunUserShell); run {
			if slots <= 0 || accepted >= cutoff || cancelled[id] {
				continue
			}
			slots--
		}
		selected = append(selected, DispatchClaimable{CommandID: id, Ordinal: accepted})
	}
	return selected
}

// UnstartedShellInterruption handles a cancellation that found no process.
// A registered shell, even one whose exit awaits folding, owns its result.
func (s *RelaySnapshot) UnstartedShellInterruption(id string, notRunning bool) *DispatchEventInterrupt {
	if _, active := s.ActiveUserShells[id]; !notRunning || !active {
		return nil
	}
	words := l10n.Msg("shell command was cancelled before it started")
	return &DispatchEventInterrupt{CommandID: id, Reason: OutcomeReasonRequestedCancellation, Message: words.English(), Words: &words}
}

func (s *RelaySnapshot) inFlightCommand(id string) (RelayCommand, error) {
	dispatch, ok := s.Dispatches[id]
	if !ok {
		return nil, fmt.Errorf("unknown relay command %s", id)
	}
	if dispatch.State != RelayDispatchStateInFlight {
		return nil, fmt.Errorf("relay command %s is not in flight", id)
	}
	return dispatch.Command, nil
}

func (s *RelaySnapshot) checkpointReady(id string) DispatchEffectOutcome {
	command, err := s.inFlightCommand(id)
	if err != nil {
		return DispatchEffectOutcome{Err: err}
	}
	if s.CheckpointBarrier == nil || *s.CheckpointBarrier != id {
		return DispatchEffectOutcome{Err: fmt.Errorf("checkpoint barrier %s is not active", id)}
	}
	if s.CheckpointReadyThrough != nil {
		return DispatchEffectOutcome{Err: fmt.Errorf("checkpoint barrier %s is already ready", id)}
	}
	if _, checkpoint := command.(RelayCommandBeginCheckpoint); !checkpoint {
		return DispatchEffectOutcome{Err: fmt.Errorf("command %s is not a checkpoint barrier", id)}
	}
	if s.LatestOrdinal == math.MaxUint64 {
		return DispatchEffectOutcome{Err: errors.New("relay event ordinal exhausted")}
	}
	return DispatchEffectOutcome{Observation: RelayObservationCheckpointReady{CommandID: id, Through: s.LatestOrdinal + 1}}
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

// SubmitResult either ends admission or asks the worker for the next
// observation. Only New enters the journal, with the effective command.
//
//sumtype:decl
type SubmitResult interface {
	isSubmitResult()
}

type SubmitResultNew struct{ Command RelayCommand }
type SubmitResultDuplicate struct{ Ordinal uint64 }
type SubmitResultConflict struct{ Refusal RelayProtocolError }
type SubmitResultRefused struct {
	Refusal    RelayProtocolError
	StaleQuota *RelayCursor
}
type SubmitResultInspect struct {
	Command         RelayCommand
	ParentPartition *bool
}
type SubmitResultFlush struct{ Command RelayCommand }
type SubmitResultNeedsDigest struct {
	Floor RelayCommandAdvanceRecoveryFloor
}
type SubmitResultNeedsActivity struct{ Command RelayCommand }

func (SubmitResultNew) isSubmitResult()           {}
func (SubmitResultDuplicate) isSubmitResult()     {}
func (SubmitResultConflict) isSubmitResult()      {}
func (SubmitResultRefused) isSubmitResult()       {}
func (SubmitResultInspect) isSubmitResult()       {}
func (SubmitResultFlush) isSubmitResult()         {}
func (SubmitResultNeedsDigest) isSubmitResult()   {}
func (SubmitResultNeedsActivity) isSubmitResult() {}

func relayBudgetExceeded(err error) bool {
	var budget *RelayBudgetExceeded
	return errors.As(err, &budget)
}

// CommandAcceptanceRefusal maps a full queue only during acceptance.
// Preparation and settlement failures still reach the caller as errors.
func CommandAcceptanceRefusal(err error) *RelayProtocolError {
	if !relayBudgetExceeded(err) {
		return nil
	}
	return new(NewRelayProtocolError(RelayErrorCodeInvalidState, "The session queue is full. Wait for queued prompts to run or remove queued input, then try again.", false, nil))
}

func invalidRequest(message string) SubmitResult {
	return SubmitResultRefused{Refusal: NewRelayProtocolError(RelayErrorCodeInvalidRequest, message, false, nil)}
}

func invalidState(message string) SubmitResult {
	return SubmitResultRefused{Refusal: NewRelayProtocolError(RelayErrorCodeInvalidState, message, false, nil)}
}

// QuiescedRejection applies to new commands and changes to a Move hold.
func QuiescedRejection(quiesced bool) *RelayProtocolError {
	if !quiesced {
		return nil
	}
	return new(NewRelayProtocolError(RelayErrorCodeInvalidState, "relay session is quiescing", false, nil))
}

func (s *RelaySnapshot) submit(event DispatchEventSubmit) (SubmitResult, error) {
	commandID, command := event.CommandID, event.Command
	// Normalize context commands for identity without rejecting a retry: its
	// original acceptance predates today's validation rules.
	invalidContext := false
	if prompt, ok := command.(RelayCommandPrompt); ok {
		if maintenance, args, isContext := ContextCommandOf(prompt.Prompt); isContext {
			invalidContext = len(prompt.Prompt) != 1 ||
				(maintenance == ContextCommandClear && args != "") ||
				(maintenance == ContextCommandCompact && args != "" && event.Codex)
		}
	}
	submitted := command
	if !invalidContext {
		submitted = NormalizeRelayCommand(command)
	}

	if handled, ok := s.HandledCommands[commandID]; ok {
		matches, err := handled.MatchesCommand(s.Dispatches[commandID].Command, submitted)
		if err != nil {
			return nil, err
		}
		if matches {
			return SubmitResultDuplicate{Ordinal: handled.AcceptedOrdinal}, nil
		}
		return SubmitResultConflict{Refusal: NewRelayProtocolError(RelayErrorCodeInvalidRequest, "command ID was already used for a different command", false, nil)}, nil
	}
	return s.newSubmission(event, submitted, invalidContext), nil
}

func (s *RelaySnapshot) newSubmission(event DispatchEventSubmit, submitted RelayCommand, invalidContext bool) SubmitResult {
	commandID, command := event.CommandID, event.Command
	if _, retired := command.(RelayCommandCancel); retired {
		return invalidRequest("cancel is retired. Use the worker's published turn controls")
	}
	if delivery, ok := command.(RelayCommandDeliverMailboxEvent); ok {
		key := delivery.Event.Key
		_, delivered := s.DeliveredMailboxEventKeys[key]
		known := delivered || slices.ContainsFunc(s.PendingMailboxEvents, func(pending MailboxEvent) bool {
			return pending.Key == key
		})
		if lease := s.MailboxHookLease; lease != nil {
			known = known || slices.ContainsFunc(lease.Events, func(leased MailboxEvent) bool {
				return leased.Key == key
			})
		}
		if known {
			// A producer may retry after losing the ACK, or independently
			// submit the same event under a fresh command ID. Pending events
			// are always deduplicated; delivered keys cover the retry window.
			return SubmitResultDuplicate{Ordinal: s.LatestOrdinal}
		}
	}
	if refusal := QuiescedRejection(event.Quiesced); refusal != nil {
		return SubmitResultRefused{Refusal: *refusal}
	}
	if err := EnsureSerializedBudget(command, RelayCommandByteBudget, "relay command"); err != nil {
		return invalidRequest(err.Error())
	}
	if !ValidCommandID(commandID) {
		return invalidRequest("invalid command ID")
	}
	// A wake is known by its ID wherever its type is gone: restored from a
	// checkpoint or replayed, it is a plain prompt under its wake ID. So a
	// wake needs that ID, and that ID names only a wake or such a prompt.
	wakeID := CarriesMailboxWake(commandID)
	var misnamed bool
	switch command.(type) {
	case RelayCommandMailboxWake:
		misnamed = !wakeID
	case RelayCommandPrompt:
		misnamed = false
	default:
		misnamed = wakeID
	}
	if misnamed {
		return invalidRequest("a mailbox-wake command ID names only a mailbox wake or the prompt it was saved as")
	}
	// The park question is known by its ID as well.
	_, parkQuestion := command.(RelayCommandParkQuestion)
	if parkQuestion != IsParkQuestion(commandID) {
		return invalidRequest("a park-question command ID names only the park question")
	}
	if parkQuestion && event.ParkQuestionGranted != commandID {
		return invalidState("this worker did not look at its processes")
	}
	if invalidContext {
		return invalidRequest("This context command does not support these arguments or attachments")
	}
	command = submitted
	if s.ClearContextInProgress() {
		return invalidState("Context is being cleared; wait for the new conversation")
	}
	if install, ok := command.(RelayCommandInstallPromptContext); ok &&
		(strings.TrimSpace(install.Text) == "" ||
			s.ActivePrompt != nil ||
			(s.PendingPromptContext != nil && s.PendingPromptContext.AttachedCommandID != nil)) {
		return invalidRequest("cannot install empty prompt context or replace context attached to an active prompt")
	}

	inspect := SubmitResultInspect{Command: command}
	if wake, ok := command.(RelayCommandMailboxWake); ok && event.Codex && len(wake.Events) > 0 {
		inspect.ParentPartition = new(wake.Events[0].IsParentMessage())
	}
	return inspect
}

func (s *RelaySnapshot) inspectSubmission(facts *DispatchEventInspectSubmission) SubmitResult {
	command := facts.Command
	if _, clear := command.(RelayCommandClearContext); clear {
		if !facts.ClearSupported {
			return invalidState("This harness does not support /clear")
		}
		if s.NativeSessionID == nil ||
			s.Execution != RelayExecutionStateIdle ||
			s.unfinishedDispatch() ||
			len(s.QueuedPrompts) > 0 ||
			s.Goal.Running() ||
			s.Goal.Active() ||
			s.Goal.PendingResume != nil ||
			s.Goal.Decision != nil ||
			s.HarnessTurn != nil ||
			len(s.ActiveUserShells) > 0 ||
			facts.BackgroundWork ||
			s.CheckpointBarrier != nil ||
			s.CapacityRetry != nil {
			return invalidState("/clear requires an idle session with no queued or background work; finish or cancel that work first")
		}
	}
	if facts.AttachmentErr != nil {
		return invalidRequest(facts.AttachmentErr.Error())
	}
	pendingCloseBarrier, closePending := s.PendingCloseBarrierID()
	completesPendingClose := false
	if complete, ok := command.(RelayCommandCompleteCheckpoint); ok && closePending {
		completesPendingClose = complete.BarrierCommandID == pendingCloseBarrier
	}
	if closePending && !completesPendingClose {
		return invalidState("relay session is sealed for close")
	}
	if s.SealedByClose() && !completesPendingClose {
		return invalidState("relay session is closing")
	}
	if prompt, ok := command.(RelayCommandPrompt); ok && len(prompt.Prompt) == 0 {
		return invalidRequest("prompt is empty")
	}
	if shell, ok := command.(RelayCommandRunUserShell); ok && strings.TrimSpace(shell.Command) == "" {
		return invalidRequest("shell command is empty")
	}
	if cancel, ok := command.(RelayCommandCancelUserShell); ok {
		if _, active := s.ActiveUserShells[cancel.ShellCommandID]; !active {
			return invalidState("there is no active shell command with that ID")
		}
	}
	if config, ok := command.(RelayCommandSetConfig); ok &&
		(strings.TrimSpace(config.Key) == "" || strings.TrimSpace(config.Value) == "") {
		return invalidRequest("configuration key and value are required")
	}
	if notice, ok := command.(RelayCommandRecordNotice); ok && strings.TrimSpace(notice.Text) == "" {
		return invalidRequest("notice text is required")
	}
	if delivery, ok := command.(RelayCommandDeliverMailboxEvent); ok {
		// Journal the effective wake decision once, after deduplication and
		// before budget checks. Retrying the same mailbox key after idle
		// cannot make it wake again.
		if s.OperatorInterruptID != "" {
			delivery.Event.Wake = false
			command = delivery
		}
		event := delivery.Event
		if strings.TrimSpace(event.Key) == "" ||
			len(event.Key) > RelayMailboxKeyByteBudget ||
			strings.TrimSpace(event.Source) == "" ||
			!event.HasRenderableContent() {
			return invalidRequest("mailbox event key, source, and content are required")
		}
		pending := slices.Clone(s.PendingMailboxEvents)
		if lease := s.MailboxHookLease; lease != nil {
			pending = append(pending, lease.Events...)
		}
		pending = append(pending, event)
		if EnsureSerializedBudget(pending, RelayMailboxByteBudget, "pending mailbox events") != nil {
			return invalidRequest("session mailbox is full; deliver pending events before adding another")
		}
	}
	if wake, ok := command.(RelayCommandMailboxWake); ok {
		if FirstWakingMailboxEvent(wake.Events) == nil ||
			!mailboxEventsEqual(facts.WakePartition, wake.Events) {
			return invalidState("mailbox wake must carry all pending events of its partition, including a waking event")
		}
	}
	// A late cancellation must not advance the checkpoint cursor or leave a
	// cancellation queued for a future turn after the barrier releases.
	switch command.(type) {
	case RelayCommandCancelTurn, RelayCommandGoalControl:
		if s.CheckpointBarrier != nil {
			return invalidState("the checkpoint barrier is already admitted")
		}
	default:
	}
	// Mail changes what the agent sees, so it cannot slide into a cut that is
	// already being captured. The daemon's durable outbox owns the event and
	// retries this same command after the barrier ends, or after a close
	// resumes the session: the cut stays exactly what the barrier made, and
	// the agent still receives the message once. This is the one serialized
	// decision point for mailbox delivery and checkpoint cuts; a checkpoint's
	// own project-memory notice is enqueued while its barrier is admitted and
	// must be deferred by this refusal.
	if _, mail := command.(RelayCommandDeliverMailboxEvent); mail && s.CheckpointHeldOrPending() {
		return SubmitResultRefused{Refusal: NewRelayProtocolError(RelayErrorCodeInvalidState,
			"the checkpoint barrier is already admitted; deliver mailbox events after it", true, nil)}
	}
	refusal := s.ValidateNotificationCommand(command)
	if refusal == nil {
		refusal = s.validateTurnControl(command, facts)
	}
	if refusal != nil {
		return invalidState(refusal.Error())
	}
	if remove, ok := command.(RelayCommandRemoveQueuedPrompt); ok {
		// Protect normal wakes from user queue removal, while still allowing
		// explicit discard of a legacy unconfirmed steering hold.
		if !s.RemovableQueuedPrompt(remove.QueuedCommandID) {
			return invalidRequest("cannot remove a mailbox wake")
		}
		if !slices.ContainsFunc(s.QueuedPrompts, func(queued QueuedRelayPrompt) bool {
			return queued.CommandID == remove.QueuedCommandID
		}) {
			return invalidRequest("unknown queued prompt")
		}
	}
	var barrierCommandID *string
	switch barrier := command.(type) {
	case RelayCommandCompleteCheckpoint:
		barrierCommandID = &barrier.BarrierCommandID
	case RelayCommandReleaseCheckpoint:
		barrierCommandID = &barrier.BarrierCommandID
	default:
	}
	if barrierCommandID != nil &&
		(s.CheckpointBarrier == nil || *s.CheckpointBarrier != *barrierCommandID ||
			s.CheckpointReadyThrough == nil) {
		return invalidState("checkpoint barrier is not active")
	}
	switch command.(type) {
	case RelayCommandAdvanceRecoveryFloor, RelayCommandClose, RelayCommandSetQuotaRecovery,
		RelayCommandResumeAfterQuota, RelayCommandSeedAssessmentContext:
		return SubmitResultFlush{Command: command}
	default:
	}

	return s.admitSubmission(facts.CommandID, command, facts.CheckpointOnly, facts.InsertAtFront)
}

func (s *RelaySnapshot) afterSubmissionFlush(event DispatchEventSubmissionFlushed) SubmitResult {
	switch command := event.Command.(type) {
	case RelayCommandAdvanceRecoveryFloor:
		through := command.Through
		if through.Ordinal > s.LatestOrdinal {
			return invalidState(fmt.Sprintf("recovery floor %d is ahead of the relay frontier %d", through.Ordinal, s.LatestOrdinal))
		}
		if through.Ordinal < s.RecoveryFloorOrdinal {
			return invalidState(fmt.Sprintf("recovery floor %d is behind the current floor %d", through.Ordinal, s.RecoveryFloorOrdinal))
		}
		if ValidateRelayDigest(through.Digest, "recovery floor digest") != nil {
			return invalidState("recovery floor digest is malformed")
		}
		return SubmitResultNeedsDigest{Floor: command}
	case RelayCommandClose:
		if message, refused := s.CloseCutRefusal(command.BarrierCommandID, &command.Expected, event.WorkReserved, event.CutSpoiledFor); refused {
			return invalidState(message)
		}
	default:
	}
	return s.admitSubmission(event.CommandID, event.Command, event.CheckpointOnly, false)
}

// Garbage collection can only advance through an event on this journal's chain.
func checkFloorDigest(event DispatchEventSubmissionDigest) SubmitResult {
	through := event.Floor.Through
	if !event.Found {
		return invalidState(fmt.Sprintf("relay digest is unavailable at event %d", through.Ordinal))
	}
	if through.Digest != event.Digest {
		return invalidState(fmt.Sprintf("recovery floor digest does not match the relay event chain at event %d", through.Ordinal))
	}
	return SubmitResultNew{Command: event.Floor}
}

func (s *RelaySnapshot) admitSubmission(commandID string, command RelayCommand, checkpointOnly, insertAtFront bool) SubmitResult {
	if checkpointOnly && !RelayCommandIsRelayLocal(command) {
		switch command.(type) {
		case RelayCommandBeginCheckpoint, RelayCommandClose:
		default:
			return invalidState("session is being preserved for Move; resume it to run commands")
		}
	}

	if _, prompt := command.(RelayCommandPrompt); s.ManagedSubagent && prompt {
		producer := GeneratedPromptQuotaRetry
		ordinal, ordinalRetry := producer.RetryOrdinal(commandID)
		activeMoveRetry := insertAtFront && s.InPlaceMoveHold != nil &&
			producer.CommandID(s.InPlaceMoveHold.OperationID) == commandID
		continuation := &s.Continuation
		assessment := s.Assessment
		ordinalInvalid := ordinalRetry &&
			!(assessment != nil && assessment.CompletedOrdinal == ordinal &&
				!s.turnHandedBack(assessment.TurnID) &&
				continuation.UserCommandID != nil &&
				s.quotaRecoveryAdmissibleWithQueue(*continuation.UserCommandID, assessment.TurnID,
					insertAtFront && s.InPlaceMoveHold != nil))
		moveHandedBack := activeMoveRetry &&
			((assessment != nil && s.turnHandedBack(assessment.TurnID)) ||
				(continuation.CompletedCommandID != nil && s.turnHandedBack(*continuation.CompletedCommandID)))
		if ordinalInvalid || moveHandedBack {
			return invalidRequest("the child quota continuation no longer matches its completed turn")
		}
	}
	if schedule, ok := command.(RelayCommandSetQuotaRecovery); ok {
		valid := schedule.Expected.Ordinal == s.LatestOrdinal &&
			schedule.Expected.Digest == s.LatestDigest
		if recovery := schedule.Recovery; valid && recovery != nil {
			deadlines := false
			switch {
			case recovery.ResetAtMs != nil && recovery.RetryAtMs != nil:
				reset := *recovery.ResetAtMs
				deadlines = reset <= math.MaxInt64-60_000 && reset+60_000 == *recovery.RetryAtMs
			case recovery.ResetAtMs == nil && recovery.RetryAtMs == nil:
				deadlines = true
			}
			valid = s.quotaRecoveryAdmissible(recovery.UserCommandID, recovery.CompletedCommandID) &&
				(recovery.RetryAtMs == nil || !s.turnHandedBack(recovery.CompletedCommandID)) &&
				recovery.Armed() &&
				len(recovery.Notice) <= 4096 &&
				recovery.ProfileID != "" &&
				deadlines
		}
		if !valid {
			return SubmitResultRefused{
				Refusal:    NewRelayProtocolError(RelayErrorCodeInvalidState, "quota recovery evidence is stale", false, nil),
				StaleQuota: &schedule.Expected,
			}
		}
	}
	if _, ok := command.(RelayCommandGoalControl); ok && IsQuotaGoalResume(commandID) {
		return SubmitResultNeedsActivity{Command: command}
	}
	if resume, ok := command.(RelayCommandResumeAfterQuota); ok {
		recovery := s.quotaRecoveryForResume()
		if resume.Expected.Ordinal != s.LatestOrdinal || resume.Expected.Digest != s.LatestDigest ||
			recovery == nil || recovery.CompletedCommandID != resume.CompletedCommandID {
			return invalidState("quota recovery is not scheduled or its evidence changed")
		}
		return SubmitResultNeedsActivity{Command: command}
	}
	var completedCommandID string
	var completedOrdinal uint64
	handback := false
	switch reminder := command.(type) {
	case RelayCommandHandbackReminder:
		completedCommandID, completedOrdinal, handback = reminder.CompletedCommandID, reminder.CompletedOrdinal, true
	case RelayCommandHoldFollowUp:
		completedCommandID, completedOrdinal, handback = reminder.CompletedCommandID, reminder.CompletedOrdinal, true
	default:
	}
	if handback {
		turn := s.TurnCompletion
		current := turn != nil && turn.CommandID == completedCommandID && turn.CompletedOrdinal == completedOrdinal
		if !current || s.AcceptedInputAfter(completedOrdinal) {
			return invalidState("handback reminder or hold follow-up completion is stale or the worker has accepted newer input")
		}
		return SubmitResultNeedsActivity{Command: command}
	}
	// Legacy: automatic continuation was removed (#1532). Journals still
	// replay the command, but a live one is never accepted.
	if _, legacy := command.(RelayCommandContinueAuthorizedWork); legacy {
		return invalidState("automatic continuation is no longer supported")
	}
	if seed, ok := command.(RelayCommandSeedAssessmentContext); ok {
		evidence := seed.Context.Evidence()
		if seed.Expected.Ordinal != s.LatestOrdinal ||
			seed.Expected.Digest != s.LatestDigest ||
			evidence.Validate() != nil {
			return invalidState("assessment context frontier changed or evidence is invalid")
		}
	}
	return SubmitResultNew{Command: command}
}

func (s *RelaySnapshot) checkSubmissionActivity(command RelayCommand, facts *ActivityFacts) DispatchEffectReply {
	switch control := command.(type) {
	case RelayCommandGoalControl:
		recovery := s.quotaRecoveryForResume()
		valid := control.Action == GoalControlActionResume &&
			s.Goal.ResumableAfterQuota() &&
			CanSubmit(facts) &&
			recovery != nil &&
			s.quotaRecoveryAdmissible(recovery.UserCommandID, recovery.CompletedCommandID)
		if !valid {
			return DispatchEffectReply{Result: invalidState("quota goal resume has no scheduled recovery or its goal changed")}
		}
	case RelayCommandResumeAfterQuota:
		recovery := s.Continuation.QuotaRecovery
		if recovery == nil || !CanSubmit(facts) || !s.quotaRecoveryAdmissible(recovery.UserCommandID, control.CompletedCommandID) {
			return DispatchEffectReply{Result: invalidState("quota recovery is not scheduled or its evidence changed")}
		}
	case RelayCommandHandbackReminder, RelayCommandHoldFollowUp:
		// The completion is still current. A processes-exited wake also
		// waits while the harness may be about to start a turn of its own:
		// admitting it now would either be deferred behind that turn or, once
		// the turn exists, make this completion permanently stale. Together
		// with the ordinary availability blockers this is retryable, so the
		// daemon keeps the hold and retries the same id.
		followUp, isFollowUp := command.(RelayCommandHoldFollowUp)
		imminentTurn := isFollowUp && followUp.Kind == HoldFollowUpKindProcessesExited &&
			facts.TurnImminent
		if _, closing := s.PendingCloseBarrierID(); imminentTurn || !CanSubmit(facts) || closing {
			return DispatchEffectReply{Result: SubmitResultRefused{Refusal: NewRelayProtocolError(RelayErrorCodeInvalidState, "the worker cannot take a prompt right now", true, nil)}}
		}
	default:
		return DispatchEffectReply{Err: fmt.Errorf("unexpected command awaiting submission activity %T", command)}
	}
	return DispatchEffectReply{Result: SubmitResultNew{Command: command}}
}

// Prompt and goal resumes require a scheduled recovery for a turn that
// has not handed back. The daemon decides when the deadline has passed.
func (s *RelaySnapshot) quotaRecoveryForResume() *QuotaRecovery {
	r := s.Continuation.QuotaRecovery
	if !r.Armed() || r.RetryAtMs == nil || s.turnHandedBack(r.CompletedCommandID) {
		return nil
	}
	return r
}

func (s *RelaySnapshot) turnHandedBack(completed string) bool {
	return slices.ContainsFunc(s.RecordedHandbacks, func(handback SubagentHandback) bool {
		return handback.Answers(completed)
	})
}

// quotaRecoveryAdmissible is whether a quota recovery for this completion
// may be recorded. A turn, background work, a goal or plan mode does not
// prevent that, since none gets past the limit; resuming also needs
// CanSubmit.
func (s *RelaySnapshot) quotaRecoveryAdmissible(user, completed string) bool {
	return s.quotaRecoveryAdmissibleWithQueue(user, completed, false)
}

func (s *RelaySnapshot) quotaRecoveryAdmissibleWithQueue(user, completed string, allowQueued bool) bool {
	c := &s.Continuation
	assessment := s.Assessment
	_, closing := s.PendingCloseBarrierID()
	return !c.QuotaSuppressed &&
		(assessment == nil ||
			(assessment.Current() && assessment.Action != nil && *assessment.Action == AssessmentActionRecoverQuota)) &&
		len(s.AssessmentQuestions) == 0 &&
		!s.Goal.BudgetLimited() &&
		c.UserCommandID != nil && *c.UserCommandID == user &&
		c.CompletedCommandID != nil && *c.CompletedCommandID == completed &&
		(allowQueued || len(s.QueuedPrompts) == 0) &&
		!closing
}

// CanClaimMailboxSteer runs before expiry, which may itself need a write.
// A refused attempt must leave even an expired lease alone.
func (s *RelaySnapshot) CanClaimMailboxSteer(check MailboxSteerPreflight) bool {
	if check.CheckpointOnly || !check.AcpConfigured || s.InPlaceMoveHold != nil || s.CheckpointHeldOrPending() {
		return false
	}
	_, closing := s.PendingCloseBarrierID()
	return !closing && !check.SteerLeased && s.mailboxSteerTarget(check.BlockedPromptID)
}

func (s *RelaySnapshot) mailboxSteerTarget(blocked string) bool {
	return s.ActivePrompt != nil && s.ActivePrompt.CommandID != blocked
}

// WholeMailboxSteerAllowed also guards wake reservation in the hook drain.
// A queued prompt takes precedence over a whole-batch steer.
func (s *RelaySnapshot) WholeMailboxSteerAllowed(blocked string) bool {
	return s.InPlaceMoveHold == nil && len(s.QueuedPrompts) == 0 && s.mailboxSteerTarget(blocked)
}

func (s *RelaySnapshot) selectMailboxSteer(event DispatchEventSelectMailboxSteer) DispatchEffectMailboxSteer {
	if s.ActivePrompt == nil {
		return DispatchEffectMailboxSteer{}
	}
	var events []MailboxEvent
	switch {
	case event.WholeBatch && s.MailboxHookLease == nil && event.Leases.Hook == nil:
		events = s.PendingMailboxPartition(event.Leases, nil)
	case event.Codex:
		// User input may pass queued work. Parent messages can steer only
		// at a tool boundary with an empty queue. Peer mail never steers.
		events = s.pendingMailboxEventsWhere(event.Leases, func(e *MailboxEvent) bool {
			return e.IsFromUser() || (e.IsParentMessage() && event.CodexParent && len(s.QueuedPrompts) == 0)
		})
	}
	if FirstWakingMailboxEvent(events) != nil {
		return DispatchEffectMailboxSteer{ActivePromptID: s.ActivePrompt.CommandID, Events: events}
	}
	return DispatchEffectMailboxSteer{}
}

// MailboxSteerRelease treats an empty request ID as a wildcard. Only the
// original turn suppresses a retry, even when a later turn is active.
func (s *RelaySnapshot) MailboxSteerRelease(requestID, leaseID, promptID string) (release, block bool) {
	if requestID != "" && requestID != leaseID {
		return false, false
	}
	return true, s.ActivePrompt != nil && s.ActivePrompt.CommandID == promptID
}

// Only the first eligible claim within the limit can capture new mail.
// A replay with existing context must not pass the batch to another prompt.
func (s *RelaySnapshot) claimPromptMail(claims []DispatchClaimable, event DispatchEventSelectClaims) *RelayObservationMailboxEventsDelivered {
	for _, candidate := range claims {
		id := candidate.CommandID
		dispatch, ok := s.Dispatches[id]
		if !ok || !RelayCommandAcceptsPromptContext(dispatch.Command) || (event.Codex && CarriesMailboxWake(id)) {
			continue
		}
		if _, owned := s.MailboxPromptContexts[id]; owned {
			return nil
		}
		var partition *bool
		if event.Codex {
			partition = ptrTo(false)
		}
		events := s.PendingMailboxPartition(event.Leases, partition)
		if len(events) == 0 {
			return nil
		}
		return &RelayObservationMailboxEventsDelivered{
			EventKeys: MailboxEventKeys(events), Events: events,
			Path: MailboxDeliveryPathPrompt, PromptCommandID: &id,
		}
	}
	return nil
}

// PrepareClaim reads the published snapshot after any prompt mail delivery.
func (s *RelaySnapshot) PrepareClaim(candidate DispatchClaimable, steeringUsesAcp bool) ClaimedRelayCommand {
	id := candidate.CommandID
	dispatch, ok := s.Dispatches[id]
	if !ok {
		panic("claimable command disappeared")
	}
	claim := ClaimedRelayCommand{
		CommandID: id, AcceptedOrdinal: candidate.Ordinal, Command: dispatch.Command,
		QuotaInterruptedInput: slices.Clone(s.QuotaPromptContexts[id]),
	}
	if _, steer := dispatch.Command.(RelayCommandSteer); steer && steeringUsesAcp && len(s.QueuedPrompts) > 0 {
		head := s.QueuedPrompts[0].CommandID
		if target, ok := s.Dispatches[head]; ok && !CarriesMailboxWake(head) {
			if prompt, ok := RelayCommandPromptBlocks(target.Command); ok {
				claim.SteeringPrompt = &ClaimedSteeringPrompt{QueuedCommandID: head, Prompt: slices.Clone(prompt)}
			}
		}
	}
	if RelayCommandAcceptsPromptContext(dispatch.Command) {
		var contexts []string
		if context, ok := s.MailboxPromptContexts[id]; ok {
			contexts = append(contexts, context)
		}
		if context, ok := s.FrozenPromptContexts[id]; ok {
			contexts = append(contexts, context)
		}
		if len(contexts) > 0 {
			claim.HiddenPromptContext = ptrTo(strings.Join(contexts, "\n\n"))
		}
	}
	return claim
}

func (s *RelaySnapshot) boundaryTurnEnded(event DispatchEventBoundaryTurnEnded) DispatchEffectBoundarySteer {
	op := s.Steering
	if event.UsesACP || op == nil || op.ActivePromptID != event.ActivePromptID || !op.IsSettling() {
		return DispatchEffectBoundarySteer{}
	}
	dispatch, ok := s.Dispatches[op.CommandID]
	if !ok {
		return DispatchEffectBoundarySteer{Err: errors.New("boundary steer command disappeared before its turn ended")}
	}
	target := op.hookSteering()
	if !target.matchesCommand(dispatch.Command) {
		return DispatchEffectBoundarySteer{Err: errors.New("boundary steer command changed before its turn ended")}
	}
	lease := event.Lease
	return DispatchEffectBoundarySteer{
		Steering:    &target,
		ReturnLease: lease != nil && lease.Steering != nil && *lease.Steering == target,
	}
}

// BoundarySteerCompletion reads the state after any lease return. A failed
// completion can retry from the durable start without starting twice.
func (s *RelaySnapshot) BoundarySteerCompletion(target MailboxHookSteering) (RelayObservationCommandCompleted, bool, error) {
	state := s.Dispatches[target.CommandID].State
	if state != RelayDispatchStateQueued && state != RelayDispatchStatePending {
		return RelayObservationCommandCompleted{}, false, errors.New("boundary steer command is not pending at its turn end")
	}
	return RelayObservationCommandCompleted{
		Command:   ptrTo(RelayCommandKindSteer),
		CommandID: target.CommandID,
		Outcome:   RelayCommandOutcomeSteeringReturned{QueuedCommandID: target.QueuedPromptID},
	}, state == RelayDispatchStateQueued, nil
}

func (s *RelaySnapshot) ackMailboxSteer(event DispatchEventAckMailboxSteer) DispatchEffectMailboxAck {
	if event.HeldID == nil || *event.HeldID != event.LeaseID {
		return DispatchEffectMailboxAck{}
	}
	if s.ActivePrompt == nil || s.ActivePrompt.CommandID != event.ActivePromptID {
		return DispatchEffectMailboxAck{ReleaseStale: true}
	}
	return DispatchEffectMailboxAck{Delivery: &RelayObservationMailboxEventsDelivered{
		EventKeys: MailboxEventKeys(event.Events), Events: slices.Clone(event.Events),
		Path: MailboxDeliveryPathSteering, PromptCommandID: &event.ActivePromptID,
	}}
}

func ackMailboxHook(event DispatchEventAckMailboxHook) DispatchEffectMailboxAck {
	if event.Quiesced {
		return DispatchEffectMailboxAck{Err: errors.New("relay session is quiescing")}
	}
	lease := event.Local
	if lease == nil || lease.LeaseID != event.LeaseID {
		return DispatchEffectMailboxAck{}
	}
	// A local hook claims from pending. Supplying a LeaseID would instead
	// require a durable lease when replaying this delivery.
	delivery := &RelayObservationMailboxEventsDelivered{
		EventKeys: MailboxEventKeys(lease.Events), Events: slices.Clone(lease.Events),
		Path: MailboxDeliveryPathToolHook, HookEvent: ptrTo(lease.HookEvent),
	}
	ack := DispatchEffectMailboxAck{Delivery: delivery}
	if lease.Steering != nil {
		delivery.Steering = ptrTo(*lease.Steering)
		ack.CommandID = ptrTo(lease.Steering.CommandID)
	}
	return ack
}

// JournalCommandID assigns unkeyed events to the park question even while
// its harness turn is settling. Notices belong only to their own command.
// Inspect the recorded observation, since clamping can replace it.
func (s *RelaySnapshot) JournalCommandID(commandID *string, recorded RelayObservation) *string {
	if commandID != nil {
		return ptrTo(*commandID)
	}
	if _, notice := recorded.(RelayObservationNotice); !notice {
		if question := s.ParkQuestionTurn(); question != "" {
			return &question
		}
	}
	return nil
}

// JournalCompletion uses the explicit command, before turn attribution.
// Mark a park prompt quiet only while the question has done no work.
func (s *RelaySnapshot) JournalCompletion(commandID *string, completed RelayObservationCommandCompleted) RelayObservationCommandCompleted {
	if prompt, ok := completed.Outcome.(RelayCommandOutcomePrompt); ok && commandID != nil &&
		IsParkQuestion(*commandID) && s.QuietParkQuestion() {
		prompt.Quiet = true
		completed.Outcome = prompt
	}
	return completed
}

// JournalSessionUpdate uses the same turn for the quiet decision, work
// marker and reply. A quiet answer must never open or extend a reply.
func (s *RelaySnapshot) JournalSessionUpdate(value RelayObservationSessionUpdate, ordinal uint64, rated bool, calls ParkToolCalls) (RelayObservationSessionUpdate, ParkToolCalls) {
	if s.QuietParkQuestion() {
		active := s.ActivePrompt
		var work bool
		calls, work = calls.observe(active.CommandID, &value.Update)
		if work {
			value.ParkWork = &ParkWork{
				CommandID:       active.CommandID,
				AcceptedOrdinal: s.HandledCommands[active.CommandID].AcceptedOrdinal,
				StartedAtMs:     active.StartedAtMs,
			}
		} else {
			value.Quiet = true
		}
	}
	s.RecordReplyItem(&value, ordinal, rated)
	return value, calls
}

// A journal acknowledgement may consume only its own reservation.
type MailboxLeaseAck uint8

const (
	MailboxAckNone MailboxLeaseAck = iota
	MailboxAckHook
	MailboxAckSteer
)

// FinishedKeysToPin checks every consumed key against the live leases,
// even when the journal event follows an earlier staged observation.
// Only finish reports need a new pin, in delivery order.
func (local LocalMailboxLeases) FinishedKeysToPin(observation RelayObservation, ack MailboxLeaseAck) ([]string, error) {
	var keys []string
	var steering bool
	switch value := observation.(type) {
	case RelayObservationMailboxEventsDelivered:
		keys = value.EventKeys
		steering = value.Steering != nil
	case RelayObservationCommandQueued:
		if wake, ok := value.Command.(RelayCommandMailboxWake); ok {
			keys = MailboxEventKeys(wake.Events)
		}
	default:
		return nil, nil
	}
	if len(local.Steer) > 0 || local.Hook != nil {
		consumed := make(map[string]bool, len(keys))
		for _, key := range keys {
			consumed[key] = true
		}
		conflicts := func(event MailboxEvent) bool { return consumed[event.Key] }
		if ack != MailboxAckSteer && slices.ContainsFunc(local.Steer, conflicts) {
			return nil, errors.New("mailbox events are leased to ACP steering")
		}
		if hook := local.Hook; ack != MailboxAckHook && hook != nil {
			if slices.ContainsFunc(hook.Events, conflicts) {
				return nil, errors.New("mailbox events are leased to a tool hook")
			}
			if hook.Steering != nil && steering {
				return nil, errors.New("steering is leased to a tool hook")
			}
		}
	}
	var finished []string
	for _, key := range keys {
		if IsSubagentFinishedKey(key) {
			finished = append(finished, key)
		}
	}
	return finished, nil
}

// Keep the cut fixed. The daemon can offer the same pins on its next sweep.
func (s *RelaySnapshot) FinishedKeysToRetire(pins []FinishedKeyPin, endedFor, spoiledFor *string) []string {
	if s.WorkerWritesHeld(endedFor) || s.HasLiveCheckpointCut(spoiledFor) || s.SealedByClose() {
		return nil
	}
	return s.MatchingFinishedKeyPins(pins)
}

func (s *RelaySnapshot) MailboxHookLeaseReturn(reason MailboxHookLeaseReturnReason) *RelayObservationMailboxHookLeaseReturned {
	if s.MailboxHookLease == nil {
		return nil
	}
	return &RelayObservationMailboxHookLeaseReturned{LeaseID: s.MailboxHookLease.LeaseID, Reason: reason}
}

func (s *RelaySnapshot) validSteer(validation SteerValidation) bool {
	var current RelayCommand
	switch validation.Command.(type) {
	case RelayCommandSteer:
		current = QueuedTurnTarget(s, true)
	case RelayCommandApplyQueuedFor:
		current = QueuedTurnTarget(s, false)
	default:
		current = validation.Interrupt
	}
	return current != nil && RelayCommandsEqual(current, validation.Command) &&
		((validation.Primary != nil && RelayCommandsEqual(validation.Primary, validation.Command)) ||
			(validation.Interrupt != nil && RelayCommandsEqual(validation.Interrupt, validation.Command)))
}

func (s *RelaySnapshot) resolveSteerRefusal(id string) string {
	steering := s.Steering
	if steering == nil || steering.CommandID != id {
		return PublicRefusalSteeringChanged
	}
	if _, held := steering.UncertainHeldPrompt(); !held || s.ActivePrompt != nil {
		return PublicRefusalWaitOriginalTurn
	}
	return ""
}

func (s *RelaySnapshot) validateTurnControl(command RelayCommand, facts *DispatchEventInspectSubmission) error {
	holdsQueue := s.Steering != nil && s.Steering.HoldsQueue()
	switch command := command.(type) {
	case RelayCommandDismissQuestion:
		request := s.OpenRequest()
		if request == nil || request.Question != command.Question ||
			s.ActivePrompt != nil ||
			s.HarnessTurn != nil ||
			len(s.QueuedPrompts) > 0 ||
			len(s.AssessmentQuestions) > 0 {
			return errors.New(PublicRefusalQuestionInactive)
		}
	case RelayCommandBeginCheckpoint:
		if refusal := s.CheckpointSteeringRefusal(command); refusal != "" {
			return errors.New(refusal)
		}
	case RelayCommandCancelTurnTarget:
		current := facts.InterruptTarget
		active, currentActive := current.(TurnInterruptTargetActivePrompt)
		promoted := false
		switch target := command.Target.(type) {
		case TurnInterruptTargetQueuedRestart:
			promoted = currentActive && target.CommandID == active.CommandID && IsRestartContinuation(target.CommandID)
		case TurnInterruptTargetCapacityRetry:
			promoted = currentActive && target.CommandID == active.CommandID && IsCapacityRetryCommand(target.CommandID)
		default:
		}
		heldClaudeTurn := currentActive && facts.HeldClaudeTurn
		if heldClaudeTurn || (!reflect.DeepEqual(current, command.Target) && !promoted) {
			return errors.New(PublicRefusalTurnChanged)
		}
	case RelayCommandCancelTurnFor:
		active, ok := facts.InterruptTarget.(TurnInterruptTargetActivePrompt)
		if facts.HeldClaudeTurn || !ok || active.CommandID != command.ActivePromptID {
			return errors.New(PublicRefusalTurnChanged)
		}
	case RelayCommandSteer, RelayCommandApplyQueuedFor:
		controls := facts.Controls
		validation := SteerValidation{Command: command, Interrupt: controls.Interrupt}
		if controls.Primary != nil {
			validation.Primary = controls.Primary.Command
		}
		if !s.validSteer(validation) {
			return errors.New(PublicRefusalTurnChanged)
		}
	case RelayCommandCancelTurn:
		if s.TurnCancellationPending() {
			return errors.New(PublicRefusalCancelPending)
		}
	case RelayCommandResolveSteering:
		if refusal := s.resolveSteerRefusal(command.SteeringID); refusal != "" {
			return errors.New(refusal)
		}
	case RelayCommandRemoveQueuedPrompt:
		if holdsQueue && s.Steering.QueuedPromptID == command.QueuedCommandID && s.ActivePrompt != nil {
			return errors.New(PublicRefusalWaitRemovePrompt)
		}
	case RelayCommandClearQueuedPrompts:
		if holdsQueue && s.ActivePrompt != nil {
			return errors.New(PublicRefusalWaitClearQueue)
		}
	default:
	}
	return nil
}

// unfinishedDispatch is whether any dispatch is still waiting or running.
// Terminal records stay in the ledger until the daemon acknowledges their
// events, so they are history, not work.
func (s *RelaySnapshot) unfinishedDispatch() bool {
	for _, dispatch := range s.Dispatches {
		switch dispatch.State {
		case RelayDispatchStateQueued, RelayDispatchStatePending, RelayDispatchStateInFlight:
			return true
		default:
		}
	}
	return false
}

// CloseCutRefusal is why a Close at this cut must be refused, or false when
// the cut is still the one the barrier made. The only place Close acceptance
// reads the cut: the barrier, its ready cursor, the journal frontier, and
// whether work started after it.
func (s *RelaySnapshot) CloseCutRefusal(barrierCommandID string, expected *RelayCursor, reserved bool, spoiled *string) (string, bool) {
	if !s.AtCheckpointCut(barrierCommandID, expected) {
		return "close does not match the current checkpoint cut", true
	}
	if reserved {
		return "in-flight session work started after the checkpoint cut", true
	}
	if spoiled != nil && *spoiled == barrierCommandID {
		return "background work started after the checkpoint cut or checkpoint state changed", true
	}
	return "", false
}

func (s *RelaySnapshot) SealedByClose() bool {
	return s.Execution == RelayExecutionStateClosing || s.Execution == RelayExecutionStateClosed
}

// HasLiveCheckpointCut checks the ready cut against the current frontier.
func (s *RelaySnapshot) HasLiveCheckpointCut(spoiledFor *string) bool {
	return s.CheckpointBarrier != nil &&
		(spoiledFor == nil || *spoiledFor != *s.CheckpointBarrier) &&
		s.AtCheckpointCut(*s.CheckpointBarrier, &RelayCursor{Ordinal: s.LatestOrdinal, Digest: s.LatestDigest})
}

// AtCheckpointCut is whether expected is still the ready cut of the barrier
// barrierCommandID, with nothing journaled after it.
func (s *RelaySnapshot) AtCheckpointCut(barrierCommandID string, expected *RelayCursor) bool {
	return s.CheckpointBarrier != nil && *s.CheckpointBarrier == barrierCommandID &&
		s.CheckpointReadyThrough != nil && s.CheckpointReadyDigest != nil &&
		*s.CheckpointReadyThrough == expected.Ordinal && *s.CheckpointReadyDigest == expected.Digest &&
		s.LatestOrdinal == expected.Ordinal &&
		s.LatestDigest == expected.Digest
}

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

// SmallerInterruption uses the snapshot after a failed append. If settlement
// failed after publication, the original dispatch is already gone. Only a
// rejected continuation can shrink by releasing the original prompt payload.
func (s *RelaySnapshot) SmallerInterruption(recorded RelayObservationCommandInterrupted, err error) *RelayObservationCommandInterrupted {
	if _, dispatched := s.Dispatches[recorded.CommandID]; !dispatched || recorded.ContinuationID == nil || !relayBudgetExceeded(err) {
		return nil
	}
	recorded.ContinuationID = nil
	return &recorded
}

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
			finish.Notice = &RelayObservationNotice{Message: command.Recovery.Notice, Words: command.Recovery.Words}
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
			Words:     event.Words,
		}}}
	case DispatchEventPromoteQueued:
		return promoteQueued(machine.snapshot(), event)
	case DispatchEventResumePromotion:
		return machine.snapshot().resumePromotion(event)
	case DispatchEventValidateSteer:
		return []DispatchEffect{DispatchEffectSteerValid{Valid: machine.snapshot().validSteer(event.Validation)}}
	case DispatchEventResolveSteer:
		return []DispatchEffect{DispatchEffectSteerResolution{Refusal: machine.snapshot().resolveSteerRefusal(event.SteeringID)}}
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
	case DispatchEventBoundaryTurnEnded:
		return []DispatchEffect{machine.snapshot().boundaryTurnEnded(event)}
	case DispatchEventAckMailboxSteer:
		return []DispatchEffect{machine.snapshot().ackMailboxSteer(event)}
	case DispatchEventAckMailboxHook:
		return []DispatchEffect{ackMailboxHook(event)}
	case DispatchEventLocalLifecycle:
		return []DispatchEffect{machine.snapshot().localLifecycle(event.CommandID)}
	case DispatchEventSelectShellStarts:
		return []DispatchEffect{DispatchEffectClaimable{Claims: machine.snapshot().selectShellStarts(event)}}
	case DispatchEventCheckpointReady:
		return []DispatchEffect{machine.snapshot().checkpointReady(event.CommandID)}
	case DispatchEventControllerDisconnected:
		if event.Quiesced || !machine.snapshot().Dispatches[event.CommandID].liveCheckpoint() {
			return []DispatchEffect{DispatchEffectOutcome{}}
		}
		return []DispatchEffect{DispatchEffectOutcome{Observation: RelayObservationCommandInterrupted{
			Reason:    ptrTo(OutcomeReasonControllerDisconnected),
			CommandID: event.CommandID,
			Command:   RelayCommandKindBeginCheckpoint,
			Message:   "checkpoint barrier cancelled because its controller disconnected",
		}}}
	case DispatchEventValidateCompletion:
		command, err := machine.snapshot().inFlightCommand(event.CommandID)
		if _, barrier := command.(RelayCommandBeginCheckpoint); barrier {
			err = errors.New("checkpoint barriers complete through record_checkpoint_ready")
		}
		if err != nil {
			return []DispatchEffect{DispatchEffectCompletionValidation{Err: err}}
		}
		validation := DispatchEffectCompletionValidation{Notice: machine.snapshot().completionNotice(command, event.Outcome)}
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
	case DispatchEventSelectMailboxSteer:
		return []DispatchEffect{machine.snapshot().selectMailboxSteer(event)}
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
		return []DispatchEffect{DispatchEffectClaimable{
			Claims: claimable, Mailbox: snapshot.claimPromptMail(claimable, event),
		}}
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
		result, err := machine.snapshot().submit(event)
		return []DispatchEffect{DispatchEffectReply{Result: result, Err: err}}
	case DispatchEventInspectSubmission:
		return []DispatchEffect{DispatchEffectReply{Result: machine.snapshot().inspectSubmission(&event)}}
	case DispatchEventSubmissionFlushed:
		return []DispatchEffect{DispatchEffectReply{Result: machine.snapshot().afterSubmissionFlush(event)}}
	case DispatchEventSubmissionDigest:
		return []DispatchEffect{DispatchEffectReply{Result: checkFloorDigest(event)}}
	case DispatchEventSubmissionActivity:
		return []DispatchEffect{machine.snapshot().checkSubmissionActivity(event.Command, &event.Facts)}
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

// AcceptedInputAfter reports whether newer input invalidates a decision
// based on the given turn outcome, even if that input was interrupted.
func (s *RelaySnapshot) AcceptedInputAfter(completedOrdinal uint64) bool {
	latestPrompt := s.LatestPromptAcceptedOrdinal
	lastHarnessTurn := s.LastHarnessTurnStartedOrdinal
	nativeOpened := s.NativeSessionOpenedOrdinal
	return (latestPrompt != nil && *latestPrompt >= completedOrdinal) ||
		(lastHarnessTurn != nil && *lastHarnessTurn > completedOrdinal) ||
		(nativeOpened != nil && *nativeOpened > completedOrdinal) ||
		s.ActivePrompt != nil ||
		len(s.QueuedPrompts) > 0
}
