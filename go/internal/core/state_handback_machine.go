// Port of mj-core/src/state/handback_machine.rs.
//
// Pure decisions for child handback and settlement.

package core

import "slices"

// LocalTurnFacts are the facts used when deciding whether the worker can
// report a finished turn.
type LocalTurnFacts struct {
	Busy             bool
	ReviewOpen       bool
	Unfinished       bool
	HandbackRequired bool
	HasHandback      bool
	// IncompleteMessage: the worker holds only part of the turn's last
	// message (a resumed message id, or a message past the mailbox budget).
	IncompleteMessage bool
	EmptyMailboxWake  bool
}

// FinishSource is what a reported finish carries.
type FinishSource int

const (
	FinishSourceHandback FinishSource = iota
	FinishSourceLastMessage
)

// LocalDeferReason is why the worker leaves a finish to the daemon.
type LocalDeferReason int

const (
	LocalDeferReasonBusy LocalDeferReason = iota
	LocalDeferReasonReview
	LocalDeferReasonUnfinished
	LocalDeferReasonHandbackRequired
	LocalDeferReasonIncompleteMessage
	LocalDeferReasonEmptyWake
)

// LocalFinish is what the worker does with a finished turn.
//
//sumtype:decl
type LocalFinish interface {
	isLocalFinish()
}

// LocalFinishReport: the worker reports the turn itself.
type LocalFinishReport struct{ Source FinishSource }

// LocalFinishDeferToDaemon: the daemon decides.
type LocalFinishDeferToDaemon struct{ Reason LocalDeferReason }

func (LocalFinishReport) isLocalFinish()        {}
func (LocalFinishDeferToDaemon) isLocalFinish() {}

// TrackedLocalTurnStart: the relay can report a turn only when its retained
// tracker identifies it. Nil when it cannot. tracked and expected are nil for
// Rust's None.
func TrackedLocalTurnStart(tracked, expected *uint64, belongs bool) *uint64 {
	if tracked == nil || !belongs || (expected != nil && *expected != *tracked) {
		return nil
	}
	return tracked
}

// LocalFinishContext carries the completed turn and worker-only facts.
type LocalFinishContext struct {
	CommandID          string
	SteeredCommandID   *string
	StopReason         string
	HasDiagnostic      bool
	ActiveMailboxSteer bool
	ActiveHookLease    bool
	KimiTaskPending    bool
	HandbackRequired   bool
	IncompleteMessage  bool
	HasLastMessage     bool
}

// LocalTurnFinish reads the snapshot after promotion. Any newer work leaves
// the report to the daemon.
func (s *RelaySnapshot) LocalTurnFinish(ctx LocalFinishContext) (LocalFinish, *string) {
	busy := s.Execution != RelayExecutionStateIdle ||
		len(s.QueuedPrompts) != 0 || s.ActivePrompt != nil ||
		s.MailboxHookLease != nil || ctx.ActiveMailboxSteer || ctx.ActiveHookLease ||
		slices.ContainsFunc(s.PendingMailboxEvents, func(event MailboxEvent) bool { return event.Wake }) ||
		s.Goal.Running()
	if !busy {
		_, busy = s.PendingCloseBarrierID()
	}
	unfinished := ClassifyPromptCompletion(ctx.StopReason) != PromptCompletionFinished ||
		ctx.HasDiagnostic ||
		(s.CapacityRetry != nil && !s.CapacityRetry.Submitted) ||
		s.RetryAssessment != nil ||
		(s.Continuation.QuotaRecovery != nil && !s.Continuation.QuotaRecovery.Submitted) ||
		ctx.KimiTaskPending
	var message *string
	for _, handback := range slices.Backward(s.RecordedHandbacks) {
		if handback.Answers(ctx.CommandID) ||
			(ctx.SteeredCommandID != nil && handback.Answers(*ctx.SteeredCommandID)) {
			message = new(handback.Message)
			break
		}
	}
	return LocalFinishDecision(&LocalTurnFacts{
		Busy:              busy,
		ReviewOpen:        s.ReviewOpen,
		Unfinished:        unfinished,
		HandbackRequired:  ctx.HandbackRequired,
		HasHandback:       message != nil,
		IncompleteMessage: ctx.IncompleteMessage,
		EmptyMailboxWake:  CarriesMailboxWake(ctx.CommandID) && !ctx.HasLastMessage,
	}), message
}

// LocalFinishDecision is `local_finish_decision`.
func LocalFinishDecision(facts *LocalTurnFacts) LocalFinish {
	var reason LocalDeferReason
	switch {
	case facts.Busy:
		reason = LocalDeferReasonBusy
	case facts.ReviewOpen:
		reason = LocalDeferReasonReview
	case facts.Unfinished:
		reason = LocalDeferReasonUnfinished
	case facts.HandbackRequired && !facts.HasHandback:
		reason = LocalDeferReasonHandbackRequired
	case !facts.HasHandback && facts.IncompleteMessage:
		reason = LocalDeferReasonIncompleteMessage
	case !facts.HasHandback && facts.EmptyMailboxWake:
		reason = LocalDeferReasonEmptyWake
	default:
		source := FinishSourceLastMessage
		if facts.HasHandback {
			source = FinishSourceHandback
		}
		return LocalFinishReport{Source: source}
	}
	return LocalFinishDeferToDaemon{Reason: reason}
}

// HandbackAdmission is whether a recorded handback is kept.
type HandbackAdmission int

const (
	HandbackAdmissionRecord HandbackAdmission = iota
	HandbackAdmissionAlreadyDelivered
	HandbackAdmissionReviewOpen
)

// LocalHandbackRecord is what recording a local handback does.
type LocalHandbackRecord struct {
	Admission  HandbackAdmission
	ClearQuota bool
	Withdraw   []string
}

// RecordLocalHandback is `record_local_handback`.
func RecordLocalHandback(journal *RelaySnapshot, request *SubagentHandback, reviewOpen bool) LocalHandbackRecord {
	admission := HandbackAdmissionRecord
	if reviewOpen {
		admission = HandbackAdmissionReviewOpen
	} else {
		for _, existing := range journal.RecordedHandbacks {
			if ReportAnswers(existing.CommandID, request.CommandID) {
				admission = HandbackAdmissionAlreadyDelivered
				break
			}
		}
	}
	recovery := journal.Continuation.QuotaRecovery
	clearQuota := recovery != nil && recovery.RetryAtMs != nil && request.Answers(recovery.CompletedCommandID)
	withdraw := []string{}
	if assessment := journal.Assessment; assessment != nil && request.Answers(assessment.TurnID) {
		var moveRetry *string
		if hold := journal.InPlaceMoveHold; hold != nil {
			id := GeneratedPromptQuotaRetry.CommandID(hold.OperationID)
			moveRetry = &id
		}
		for _, queued := range journal.QueuedPrompts {
			ordinal, isRetry := GeneratedPromptQuotaRetry.RetryOrdinal(queued.CommandID)
			if (isRetry && ordinal == assessment.CompletedOrdinal) ||
				(moveRetry != nil && *moveRetry == queued.CommandID) {
				withdraw = append(withdraw, queued.CommandID)
			}
		}
	}
	return LocalHandbackRecord{Admission: admission, ClearQuota: clearQuota, Withdraw: withdraw}
}

// PeerFinishState is where a peer finish stands.
//
//sumtype:decl
type PeerFinishState interface {
	isPeerFinishState()
}

type PeerFinishStateSubmitted struct{}
type PeerFinishStateAccepted struct{ Ordinal uint64 }
type PeerFinishStateDeferred struct{ Deferral PeerDeferral }

func (PeerFinishStateSubmitted) isPeerFinishState() {}
func (PeerFinishStateAccepted) isPeerFinishState()  {}
func (PeerFinishStateDeferred) isPeerFinishState()  {}

// PeerDeferral is why a peer finish waits.
type PeerDeferral int

const (
	PeerDeferralNotAccepted PeerDeferral = iota
	PeerDeferralUnknown
)

// PeerOutcome is what submitting a peer finish returned.
//
//sumtype:decl
type PeerOutcome interface {
	isPeerOutcome()
}

type PeerOutcomeAccepted struct{ Ordinal uint64 }
type PeerOutcomeNotAccepted struct{}
type PeerOutcomeLostAck struct{}

func (PeerOutcomeAccepted) isPeerOutcome()    {}
func (PeerOutcomeNotAccepted) isPeerOutcome() {}
func (PeerOutcomeLostAck) isPeerOutcome()     {}

// PeerEffect is what a peer finish step asks the caller to do. The only
// variant is RecordReceipt.
type PeerEffect struct{ RecordReceipt uint64 }

// PeerFinishStep is `peer_finish_step`.
func PeerFinishStep(state PeerFinishState, outcome PeerOutcome) (PeerFinishState, []PeerEffect) {
	if _, submitted := state.(PeerFinishStateSubmitted); !submitted {
		return state, []PeerEffect{}
	}
	switch outcome := outcome.(type) {
	case PeerOutcomeAccepted:
		return PeerFinishStateAccepted{Ordinal: outcome.Ordinal}, []PeerEffect{{RecordReceipt: outcome.Ordinal}}
	case PeerOutcomeNotAccepted:
		return PeerFinishStateDeferred{Deferral: PeerDeferralNotAccepted}, []PeerEffect{}
	case PeerOutcomeLostAck:
		return PeerFinishStateDeferred{Deferral: PeerDeferralUnknown}, []PeerEffect{}
	}
	panic("unclassified peer outcome")
}

// ChildFinishImage is the facts gathered at a single settlement decision
// point.
type ChildFinishImage struct {
	NoticedTurn      *uint64
	CompletedOrdinal uint64
	ReviewOpen       bool
	Orchestrator     bool
	ActiveChildren   *bool
	HandbackQueued   bool
	ReminderTurn     bool
	// ReportFact is nil for Rust's None.
	ReportFact       ReportFact
	ParentWait       *bool
	ReportedFinish   *SubagentFinishIdentity
	Reviewer         bool
	Folded           bool
	Newer            bool
	PlainExists      bool
	CorrectionExists bool
	ConfirmedOrdinal *uint64
	Unanswered       bool
	PeerPossible     bool
	PlainKey         string
	CorrectionKey    string
}

// ReportFact is where the child's report stands.
//
//sumtype:decl
type ReportFact interface {
	isReportFact()
}

type ReportFactTold struct{}
type ReportFactNotNews struct{}
type ReportFactAwaiting struct{}
type ReportFactNotFinished struct{ NewerOrActive bool }

func (ReportFactTold) isReportFact()        {}
func (ReportFactNotNews) isReportFact()     {}
func (ReportFactAwaiting) isReportFact()    {}
func (ReportFactNotFinished) isReportFact() {}

// WaitReason is what a settlement waits on.
type WaitReason int

const (
	WaitReasonReview WaitReason = iota
	WaitReasonChildren
	WaitReasonHandback
)

// ChildEffectKind says which ChildEffect a value is.
type ChildEffectKind int

const (
	ChildEffectKindRemind ChildEffectKind = iota
	ChildEffectKindHoldFollowUp
	ChildEffectKindRecordReminderFailed
	ChildEffectKindMarkNoticed
	ChildEffectKindEnqueueReport
	// ChildEffectKindWait carries its WaitReason.
	ChildEffectKindWait
	ChildEffectKindCheckChildren
	ChildEffectKindCheckParentTurn
	ChildEffectKindRetryPark
	ChildEffectKindParkAfterParentTurn
	ChildEffectKindPark
	ChildEffectKindSettled
)

// ChildEffect is one step a settlement asks for. Wait is meaningful only for
// ChildEffectKindWait.
type ChildEffect struct {
	Kind ChildEffectKind
	Wait WaitReason
}

// ChildEffectOf is a ChildEffect without data.
func ChildEffectOf(kind ChildEffectKind) ChildEffect { return ChildEffect{Kind: kind} }

// ChildEffectWait is `ChildEffect::Wait(reason)`.
func ChildEffectWait(reason WaitReason) ChildEffect {
	return ChildEffect{Kind: ChildEffectKindWait, Wait: reason}
}

// SettleChildStep is `settle_child_step`.
func SettleChildStep(image *ChildFinishImage) []ChildEffect {
	if report := image.ReportFact; report != nil {
		switch report := report.(type) {
		case ReportFactNotNews:
			return []ChildEffect{ChildEffectOf(ChildEffectKindSettled)}
		case ReportFactAwaiting:
			return []ChildEffect{ChildEffectOf(ChildEffectKindRetryPark)}
		case ReportFactNotFinished:
			if report.NewerOrActive {
				return []ChildEffect{ChildEffectOf(ChildEffectKindSettled)}
			}
			return []ChildEffect{ChildEffectOf(ChildEffectKindRetryPark)}
		case ReportFactTold:
			switch {
			case image.ParentWait == nil:
				return []ChildEffect{ChildEffectOf(ChildEffectKindCheckParentTurn)}
			case *image.ParentWait:
				return []ChildEffect{ChildEffectOf(ChildEffectKindParkAfterParentTurn)}
			}
			return []ChildEffect{ChildEffectOf(ChildEffectKindPark)}
		}
		panic("unclassified report fact")
	}
	if image.NoticedTurn != nil && *image.NoticedTurn > image.CompletedOrdinal {
		return []ChildEffect{ChildEffectOf(ChildEffectKindSettled)}
	}
	if image.ReviewOpen {
		return []ChildEffect{ChildEffectWait(WaitReasonReview)}
	}
	if image.Orchestrator {
		switch {
		case image.ActiveChildren == nil:
			return []ChildEffect{ChildEffectOf(ChildEffectKindCheckChildren)}
		case *image.ActiveChildren:
			return []ChildEffect{ChildEffectWait(WaitReasonChildren)}
		}
	}
	if image.HandbackQueued {
		return []ChildEffect{ChildEffectWait(WaitReasonHandback)}
	}
	if image.NoticedTurn == nil || *image.NoticedTurn != image.CompletedOrdinal || image.ReminderTurn {
		return []ChildEffect{
			ChildEffectOf(ChildEffectKindRemind),
			ChildEffectOf(ChildEffectKindMarkNoticed),
			ChildEffectOf(ChildEffectKindEnqueueReport),
		}
	}
	return []ChildEffect{ChildEffectOf(ChildEffectKindEnqueueReport)}
}

// NewerFinish is `newer_finish`: the reported finish completed a later turn
// than the incoming one.
func NewerFinish(reported, incoming *SubagentFinishIdentity) bool {
	if reported == nil {
		return false
	}
	old, hasOld := reported.CompletedOrdinalOf()
	next, hasNext := incoming.CompletedOrdinalOf()
	return hasOld && hasNext && old > next
}

// SettlementSkip is why a settlement enqueues nothing.
type SettlementSkip int

const (
	SettlementSkipReviewer SettlementSkip = iota
	SettlementSkipAlreadyReported
	SettlementSkipFolded
	SettlementSkipNewer
	SettlementSkipAlreadyEnqueued
)

// SettlementPlan is what a settlement enqueues.
//
//sumtype:decl
type SettlementPlan interface {
	isSettlementPlan()
}

type SettlementPlanSkip struct{ Reason SettlementSkip }
type SettlementPlanInsertAccepted struct{ Ordinal uint64 }
type SettlementPlanInsertPending struct{ Key string }

func (SettlementPlanSkip) isSettlementPlan()           {}
func (SettlementPlanInsertAccepted) isSettlementPlan() {}
func (SettlementPlanInsertPending) isSettlementPlan()  {}

// subagentFinishIdentityEqual is Rust's derived PartialEq on the enum: the
// variants' own fields.
func subagentFinishIdentityEqual(a, b *SubagentFinishIdentity) bool {
	if a.Kind != b.Kind {
		return false
	}
	switch a.Kind {
	case SubagentFinishIdentityTurn:
		return a.StartPosition == b.StartPosition && a.CompletedOrdinal == b.CompletedOrdinal && a.State == b.State
	case SubagentFinishIdentityTerminal:
		return a.State == b.State && optionalEqual(a.Detail, b.Detail) &&
			optionalEqual(a.LastCompletedOrdinal, b.LastCompletedOrdinal)
	}
	return *a == *b
}

func optionalEqual[T comparable](a, b *T) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// SettlementPlanOf is `settlement_plan`.
func SettlementPlanOf(image *ChildFinishImage, identity *SubagentFinishIdentity) SettlementPlan {
	if image.Reviewer {
		return SettlementPlanSkip{Reason: SettlementSkipReviewer}
	}
	if image.ReportedFinish != nil && subagentFinishIdentityEqual(image.ReportedFinish, identity) {
		return SettlementPlanSkip{Reason: SettlementSkipAlreadyReported}
	}
	if image.Folded {
		return SettlementPlanSkip{Reason: SettlementSkipFolded}
	}
	if image.Newer {
		return SettlementPlanSkip{Reason: SettlementSkipNewer}
	}
	if image.ConfirmedOrdinal != nil && !image.Unanswered {
		if image.PlainExists {
			return SettlementPlanSkip{Reason: SettlementSkipAlreadyEnqueued}
		}
		return SettlementPlanInsertAccepted{Ordinal: *image.ConfirmedOrdinal}
	}
	if image.PlainExists || image.CorrectionExists {
		return SettlementPlanSkip{Reason: SettlementSkipAlreadyEnqueued}
	}
	correction := image.Unanswered && (image.ConfirmedOrdinal != nil || image.PeerPossible)
	if correction {
		return SettlementPlanInsertPending{Key: image.CorrectionKey}
	}
	return SettlementPlanInsertPending{Key: image.PlainKey}
}

// DurableChildImage is ChildFinishImage as recovered from durable state.
type DurableChildImage = ChildFinishImage

// Recover is `recover`.
func Recover(durable *DurableChildImage) []ChildEffect {
	return SettleChildStep(durable)
}

// ReminderAdmission is what a handback reminder does.
type ReminderAdmission int

const (
	ReminderAdmissionFollowUpSent ReminderAdmission = iota
	ReminderAdmissionNotOwed
	ReminderAdmissionInspectReport
)

// ReminderAdmissionOf is `reminder_admission`.
func ReminderAdmissionOf(handbackTool bool, inFlight []string) ReminderAdmission {
	if handbackTool {
		for _, id := range inFlight {
			if _, _, ok := HoldFollowUpOf(id); ok {
				return ReminderAdmissionFollowUpSent
			}
		}
	}
	if !handbackTool || len(inFlight) != 0 {
		return ReminderAdmissionNotOwed
	}
	return ReminderAdmissionInspectReport
}

// ReportTurnEnded is `report_turn_ended`: the parent's turn that accepted the
// report has ended. acceptedOrdinal and parent are nil for Rust's None.
func ReportTurnEnded(key string, acceptedOrdinal *uint64, parent *ManagedSessionSnapshot) bool {
	if acceptedOrdinal == nil || parent == nil {
		return false
	}
	operational := parent.Operational.Get()
	for _, undelivered := range operational.UndeliveredMailboxEventKeys {
		if undelivered == key {
			return false
		}
	}
	_, idle := parent.Materialized.Execution.(MaterializedExecutionStateIdle)
	return operational.LatestOrdinal >= *acceptedOrdinal &&
		idle &&
		parent.Materialized.ActiveTurn == nil &&
		len(parent.Materialized.QueuedPrompts) == 0
}

// FinishDisposition is where a child's finish stands.
type FinishDisposition int

const (
	FinishDispositionNotFinished FinishDisposition = iota
	FinishDispositionReported
	FinishDispositionReady
)

// FinishDispositionOf is `finish_disposition`.
func FinishDispositionOf(identityPresent, reported, handbackPending bool) FinishDisposition {
	if handbackPending || !identityPresent {
		return FinishDispositionNotFinished
	} else if reported {
		return FinishDispositionReported
	}
	return FinishDispositionReady
}

// ReviewerWaitsForHandback: a queued reviewer handback still belongs to the
// worker until executed.
func ReviewerWaitsForHandback(hasAnswer, handbackQueued bool) bool {
	return !hasAnswer && handbackQueued
}

// DispatchCompletion is `dispatch_completion`: whether a child's ended turn
// is judged now. A turn already settled is judged again: the durable noticed
// turn (SettleChildStep) keeps it from being reported twice, and the child
// may still need parking.
func DispatchCompletion(inFlight, retryHolds bool) bool {
	return !inFlight && !retryHolds
}

// ReminderDecision is what the reminder step decides.
//
//sumtype:decl
type ReminderDecision interface {
	isReminderDecision()
}

type ReminderDecisionRemind struct{}
type ReminderDecisionPending struct{}

// ReminderDecisionHold keeps the child held until its next observation: the
// worker publishes every end of the wait.
type ReminderDecisionHold struct{}
type ReminderDecisionFollowUp struct {
	Kind    HoldFollowUpKind
	Running []string
}
type ReminderDecisionNotOwed struct{}

func (ReminderDecisionRemind) isReminderDecision()   {}
func (ReminderDecisionPending) isReminderDecision()  {}
func (ReminderDecisionHold) isReminderDecision()     {}
func (ReminderDecisionFollowUp) isReminderDecision() {}
func (ReminderDecisionNotOwed) isReminderDecision()  {}

// ReminderStep is `reminder_step`. turnImminent is the worker's word that a
// harness turn of the child's own may be about to open; it publishes the end
// of that wait, so the hold needs no time of its own.
func ReminderStep(report ReportState, turnImminent bool) ReminderDecision {
	switch report := report.(type) {
	case ReportStatePending:
		if report.Remind {
			return ReminderDecisionRemind{}
		}
		return ReminderDecisionPending{}
	case ReportStateHeld:
		if report.FollowUp == nil {
			return ReminderDecisionHold{}
		}
		kind := *report.FollowUp
		if kind == HoldFollowUpKindProcessesExited && turnImminent {
			return ReminderDecisionHold{}
		}
		running := []string{}
		if kind == HoldFollowUpKindGiveUp {
			running = report.WaitingOn
		}
		return ReminderDecisionFollowUp{Kind: kind, Running: running}
	case ReportStateDelivered, ReportStateFallback:
		return ReminderDecisionNotOwed{}
	}
	panic("unclassified report state")
}

// ReminderSubmission is what became of submitting a reminder.
//
//sumtype:decl
type ReminderSubmission interface {
	isReminderSubmission()
}

type ReminderSubmissionFollowUpSent struct{}
type ReminderSubmissionRecordReminder struct{}
type ReminderSubmissionHold struct{}
type ReminderSubmissionRetry struct{}
type ReminderSubmissionRetryFollowUp struct{}
type ReminderSubmissionRecordFailed struct{}

func (ReminderSubmissionFollowUpSent) isReminderSubmission()   {}
func (ReminderSubmissionRecordReminder) isReminderSubmission() {}
func (ReminderSubmissionHold) isReminderSubmission()           {}
func (ReminderSubmissionRetry) isReminderSubmission()          {}
func (ReminderSubmissionRetryFollowUp) isReminderSubmission()  {}
func (ReminderSubmissionRecordFailed) isReminderSubmission()   {}

// ReminderSubmissionOf is `reminder_submission`.
func ReminderSubmissionOf(success, followUp, unconfirmed, refused, imminent bool) ReminderSubmission {
	if success {
		if followUp {
			return ReminderSubmissionFollowUpSent{}
		}
		return ReminderSubmissionRecordReminder{}
	}
	if imminent {
		return ReminderSubmissionHold{}
	}
	if unconfirmed {
		return ReminderSubmissionRetry{}
	}
	if followUp && !refused {
		return ReminderSubmissionRetryFollowUp{}
	}
	return ReminderSubmissionRecordFailed{}
}
