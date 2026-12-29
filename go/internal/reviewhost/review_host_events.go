// Port of mj-review-host/src/review_host/events.rs.

package reviewhost

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/review"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// HostEvent is what the host's task processes, in order. It is sealed: one
// struct per Rust variant, named HostEvent plus the variant. Events that hold
// a oneshot sender are dropped through dropHostEvent when the host stops
// without processing them.
//
//sumtype:decl
type HostEvent interface{ isHostEvent() }

type HostEventSessionSuspended struct {
	SessionID string
	Reply     *async.OneshotSender[error]
}

type HostEventRecordRootCheckin struct {
	SessionID, Root string
	Round           uint32
	Reply           *async.OneshotSender[error]
}

type HostEventRespondReviewCheckin struct {
	In    store.RespondDecisionInput
	Root  string
	Round uint32
	Reply *async.OneshotSender[async.Result[store.RespondDecisionOutcome]]
}

type HostEventProposeReviewCheckin struct {
	In    store.ProposeDecisionInput
	Reply *async.OneshotSender[async.Result[store.ProposeDecisionOutcome]]
}
type HostEventWithdrawReviewCheckin struct {
	SessionID, DecisionID, Root string
	Round                       uint32
	Reply                       *async.OneshotSender[async.Result[store.WithdrawDecisionOutcome]]
}

type HostEventRootCheckinSaved struct {
	Lookup            *HostEventProposeReviewCheckin
	Found             bool
	Proposal          *HostEventProposeReviewCheckin
	ProposalOutcome   store.ProposeDecisionOutcome
	Withdrawal        *HostEventWithdrawReviewCheckin
	WithdrawalOutcome store.WithdrawDecisionOutcome
	SessionID, Root   string
	DecisionID        string
	Round             uint32
	SupervisorRoots   []string
	Supervisor        bool
	Response          *async.OneshotSender[async.Result[store.RespondDecisionOutcome]]
	Outcome           store.RespondDecisionOutcome
	Changed           bool
	Err               error
	Reply             *async.OneshotSender[error]
}

// HostEventRecordSupervisorCheckin records a supervisor check-in.
type HostEventRecordSupervisorCheckin struct {
	SessionID string
}

// HostEventView is one session's latest view.
type HostEventView struct {
	SessionID string
	// Snapshot is nil when the view has none.
	Snapshot *core.MaterializedSession
	// Protocol is the relay protocol of the session's worker, as its view
	// reports.
	Protocol *uint32
	// WorkerReviewOpen is whether the worker's relay currently considers a
	// review open.
	WorkerReviewOpen *bool
	// ReviewTools is whether the worker gave its harness the review tools,
	// nil when its view does not say.
	ReviewTools *bool
}

// HostEventReviewOpenPublished: a `SetReviewOpen` publication finished.
// Success records what the worker now holds; a failure is retried only when
// the next view disagrees.
type HostEventReviewOpenPublished struct {
	SessionID string
	Desired   bool
	Result    error
}

// HostEventConfirmReviewOpen: a `RequestReview` completion waits until the
// worker's journal says a review is open. The host serializes this with every
// publication, so a stale close can never land after the new open.
type HostEventConfirmReviewOpen struct {
	SessionID string
	Reply     *async.OneshotSender[struct{}]
}

// HostEventRetain: drop the retained last-view (with its full transcript) for
// every session no longer in the live set. Without this, `sessions` keeps a
// MaterializedSession per session ever observed and never releases it.
type HostEventRetain struct {
	Live map[string]struct{}
}

// hostEventRetainSession finishes cleanup for one session that had an in-flight
// save when HostEventRetain arrived, revalidated against LastRetainLive.
type hostEventRetainSession struct {
	SessionID string
}

// HostEventStartPush starts a push review.
type HostEventStartPush struct {
	SessionID   string
	Scope       ReviewScope
	DefaultBase bool
	Reply       *async.OneshotSender[async.Result[any]]
}

// HostEventOverridePush declines findings of a push review.
type HostEventOverridePush struct {
	SessionID string
	Path      *string
	Overrides []core.ReviewOverride
	Reply     *async.OneshotSender[async.Result[any]]
}

// HostEventSetPushBase moves a push review base.
type HostEventSetPushBase struct {
	SessionID string
	Commit    string
	Path      *string
	Reply     *async.OneshotSender[async.Result[any]]
}

// HostEventOperationRequest: a task running a push-review operation
// (override, baseline, review off) asks the host to decide something about
// review state. The host is the one owner of that state; the task only does
// the worker's part.
type HostEventOperationRequest struct {
	Operation uint64
	Request   OperationRequest
	Reply     *async.OneshotSender[async.Result[OperationAnswer]]
}

// HostEventOperationFinished: a push-review operation ended, on any path.
// This releases whatever the operation reserved and answers its caller.
type HostEventOperationFinished struct {
	Operation uint64
}

// HostEventPrepared is one attempt at preparing the review that request
// Request asked for.
type HostEventPrepared struct {
	Request  uint64
	Prepared async.Result[Prepared]
}

// HostEventSessionLoaded is a session's stored review state, read so that
// events waiting for it can run.
type HostEventSessionLoaded struct {
	SessionID string
	Result    async.Result[core.TurnReviewState]
}

// HostEventStateSaved: a queued save finished.
type HostEventStateSaved struct {
	SessionID  string
	Completion PersistenceCompletion
	Result     error
}

// HostEventStep is one asynchronous step of a review that was open when it
// started.
//
// Epoch is which review asked. mjolnir's orchestrator tags every review
// outcome with one and drops the ones that no longer match
// (`mj-core/src/orchestrator.rs`, `review_outcome_rx`), because a result
// arriving after its review was cancelled would otherwise be applied to
// whatever review is open now. Session id alone is not enough: a session can
// start its next review immediately.
type HostEventStep struct {
	SessionID string
	Epoch     uint64
	Step      ReviewStep
}

// HostEventHasOpenReview asks whether the session has a review open: being
// prepared, being opened, or running. The verdict is queued for delivery
// before the review closes, so a review that is gone has either queued its
// verdict or never produced one. The error of the reply is an
// OpenReviewUnknown.
type HostEventHasOpenReview struct {
	hold      uint64
	SessionID string
	Reply     *async.OneshotSender[async.Result[bool]]
}

type releaseSettlement struct{ token uint64 }

func (releaseSettlement) isHostEvent() {}

// HostEventCloseChild is a finished reviewer child whose review no longer
// tracks it. The host owns every reviewer child close, so the delegation loop
// hands it here instead of closing it again itself.
type HostEventCloseChild struct {
	ChildSessionID string
}

// HostEventChildEnded: a reviewer child's session reached a terminal state.
// The role it served fails unless it already has an outcome.
type HostEventChildEnded struct {
	ChildSessionID string
	Reason         l10n.Message
}

// HostEventReviewerFinished is a reviewer's report.
type HostEventReviewerFinished struct {
	SessionID      string
	ChildSessionID string
	Report         ReviewerReport
	Reply          *async.OneshotSender[error]
}

// HostEventReviewerEndNotSaved: an ended reviewer's failure could not be
// saved.
type HostEventReviewerEndNotSaved struct {
	ChildSessionID string
	Reason         l10n.Message
	Error          string
}

// HostEventReviewerOutcomeSaved: the save of a reviewer's outcome finished.
type HostEventReviewerOutcomeSaved struct {
	SessionID string
	Epoch     uint64
	Requests  []core.ReviewRequest
	Result    error
}

// HostEventChildRegistered: a reviewer child was registered (or refused).
type HostEventChildRegistered struct {
	SessionID string
	Epoch     uint64
	Role      string
	Result    async.Result[string]
}

// HostEventRoleFailed: a role cannot run.
type HostEventRoleFailed struct {
	SessionID      string
	Epoch          uint64
	Role           string
	ChildSessionID *string
	Reason         l10n.Message
}

// HostEventRetryPushDelivery: delivery of a push verdict is tried again.
type HostEventRetryPushDelivery struct {
	SessionID string
	Epoch     uint64
}

// HostEventReviewerStandingUnread: the store would not say whether a
// reviewer's session had ended, or what it handed back. The role stays
// pending until a later read answers.
type HostEventReviewerStandingUnread struct {
	SessionID string
	Epoch     uint64
	Role      string
	Origin    StandingRead
	Error     string
}

// HostEventRetryReviewerStanding: read a reviewer's standing again.
type HostEventRetryReviewerStanding struct {
	SessionID string
	Epoch     uint64
	Role      string
	Origin    StandingRead
}

// HostEventQuestionTarget asks which reviewer child owns a question.
type HostEventQuestionTarget struct {
	SessionID      string
	ChildSessionID string
	QuestionID     string
	Reply          *async.OneshotSender[*QuestionTarget]
}

// QuestionTarget is the reviewer child and question a reviewer question id
// names (Rust's `(String, String)`).
type QuestionTarget struct {
	ChildSessionID string
	QuestionID     string
}

// HostEventResolve is a legacy serialized resolution request.
type HostEventResolve struct {
	SessionID  string
	Resolution core.Resolution
	Reply      *async.OneshotSender[error]
}

// HostEventInterrupted is the reviews a daemon restart interrupted, so each
// session's conversation says what happened to it.
type HostEventInterrupted struct {
	Interrupted []string
}

// HostEventRestoreGroups restores the durable review groups.
type HostEventRestoreGroups struct {
	Groups            []SessionReviewRow
	AbandonedChildren []string
}

// HostEventStartupRecoveryFailed: the startup sweep failed.
type HostEventStartupRecoveryFailed struct {
	Error string
}

// HostEventReviewOpenSessions asks for the sessions whose publication state
// the host still holds. Test-only in Rust (`#[cfg(test)]`); always compiled
// here, as Go has no cfg(test).
type HostEventReviewOpenSessions struct {
	Reply *async.OneshotSender[[]string]
}

// HostEventShutdown stops the host after its persistence lane drained.
type HostEventShutdown struct {
	Reply *async.OneshotSender[error]
}

// HostEventChildClosed is a reviewer child close that ended. Rust's host loop
// selects on the close JoinSet beside its events; Go delivers the close task's
// end as an event, so one goroutine still receives from one place. Result is
// the close's own result, and Stopped is why the task ended without one (a
// panic).
type HostEventChildClosed struct {
	ID      uint64
	Result  error
	Stopped error
}

func (HostEventRecordSupervisorCheckin) isHostEvent() {}
func (HostEventSessionSuspended) isHostEvent()        {}
func (HostEventRecordRootCheckin) isHostEvent()       {}
func (HostEventProposeReviewCheckin) isHostEvent()    {}
func (HostEventWithdrawReviewCheckin) isHostEvent()   {}
func (HostEventRespondReviewCheckin) isHostEvent()    {}
func (HostEventRootCheckinSaved) isHostEvent()        {}
func (HostEventView) isHostEvent()                    {}
func (HostEventReviewOpenPublished) isHostEvent()     {}
func (HostEventConfirmReviewOpen) isHostEvent()       {}
func (HostEventRetain) isHostEvent()                  {}
func (hostEventRetainSession) isHostEvent()           {}
func (HostEventStartPush) isHostEvent()               {}
func (HostEventOverridePush) isHostEvent()            {}
func (HostEventSetPushBase) isHostEvent()             {}
func (HostEventOperationRequest) isHostEvent()        {}
func (HostEventOperationFinished) isHostEvent()       {}
func (HostEventPrepared) isHostEvent()                {}
func (HostEventSessionLoaded) isHostEvent()           {}
func (HostEventStateSaved) isHostEvent()              {}
func (HostEventStep) isHostEvent()                    {}
func (HostEventHasOpenReview) isHostEvent()           {}
func (HostEventCloseChild) isHostEvent()              {}
func (HostEventChildEnded) isHostEvent()              {}
func (HostEventReviewerFinished) isHostEvent()        {}
func (HostEventReviewerEndNotSaved) isHostEvent()     {}
func (HostEventReviewerOutcomeSaved) isHostEvent()    {}
func (HostEventChildRegistered) isHostEvent()         {}
func (HostEventRoleFailed) isHostEvent()              {}
func (HostEventRetryPushDelivery) isHostEvent()       {}
func (HostEventReviewerStandingUnread) isHostEvent()  {}
func (HostEventRetryReviewerStanding) isHostEvent()   {}
func (HostEventQuestionTarget) isHostEvent()          {}
func (HostEventResolve) isHostEvent()                 {}
func (HostEventInterrupted) isHostEvent()             {}
func (HostEventRestoreGroups) isHostEvent()           {}
func (HostEventStartupRecoveryFailed) isHostEvent()   {}
func (HostEventReviewOpenSessions) isHostEvent()      {}
func (HostEventShutdown) isHostEvent()                {}
func (HostEventChildClosed) isHostEvent()             {}

// dropHostEvent is Rust dropping an event nobody processed: every oneshot
// sender it holds is dropped, so its waiter learns the host stopped.
func dropHostEvent(event HostEvent) {
	switch event := event.(type) {
	case HostEventSessionSuspended:
		event.Reply.Drop()
	case HostEventRecordRootCheckin:
		event.Reply.Drop()
	case HostEventRespondReviewCheckin:
		event.Reply.Drop()
	case HostEventProposeReviewCheckin:
		event.Reply.Drop()
	case HostEventWithdrawReviewCheckin:
		event.Reply.Drop()
	case HostEventRootCheckinSaved:
		if event.Lookup != nil {
			event.Lookup.Reply.Drop()
		}
		if event.Proposal != nil {
			event.Proposal.Reply.Drop()
		}
		if event.Withdrawal != nil {
			event.Withdrawal.Reply.Drop()
		}
		if event.Response != nil {
			event.Response.Drop()
		}
		if event.Reply != nil {
			event.Reply.Drop()
		}
	case HostEventConfirmReviewOpen:
		event.Reply.Drop()
	case HostEventStartPush:
		event.Reply.Drop()
	case HostEventOverridePush:
		event.Reply.Drop()
	case HostEventSetPushBase:
		event.Reply.Drop()
	case HostEventOperationRequest:
		event.Reply.Drop()
	case HostEventPrepared:
		// A prepared review nobody opens lets go of its background hold.
		if event.Prepared.Err == nil {
			event.Prepared.Value.release()
		}
	case releaseSettlement:
	case HostEventHasOpenReview:
		event.Reply.Drop()
	case HostEventReviewerFinished:
		event.Reply.Drop()
	case HostEventQuestionTarget:
		event.Reply.Drop()
	case HostEventResolve:
		event.Reply.Drop()
	case HostEventReviewOpenSessions:
		event.Reply.Drop()
	case HostEventShutdown:
		event.Reply.Drop()
	default:
		// The remaining events hold nothing whose drop a waiter observes.
	}
}

// sendHostEvent is Rust's `events.send(event)`: a host that has stopped
// refuses the event, and the event is dropped with whatever it holds, so no
// waiter is left blocked and no hold leaks.
func sendHostEvent(events *async.Unbounded[HostEvent], event HostEvent) error {
	if err := events.Send(event); err != nil {
		dropHostEvent(event)
		return err
	}
	return nil
}

// StandingRead is why a reviewer's standing is being read, which decides what
// happens once a read answers after failing. Sealed: StandingReadRestored and
// StandingReadEnded.
//
//sumtype:decl
type StandingRead interface {
	isStandingRead()
	// String is Rust's Debug (`Restored`, `Ended { child_session_id: "..",
	// reason: ".." }`), which the retry log prints.
	String() string
}

// StandingReadRestored: launching a reviewer restored after a restart.
type StandingReadRestored struct{}

// StandingReadEnded: the reviewer's session ended; a handback it saved is its
// outcome.
type StandingReadEnded struct {
	ChildSessionID string
	Reason         l10n.Message
}

func (StandingReadRestored) isStandingRead() {}
func (StandingReadEnded) isStandingRead()    {}

func (StandingReadRestored) String() string { return "Restored" }

func (r StandingReadEnded) String() string {
	return fmt.Sprintf("Ended { child_session_id: %s, reason: %s }", core.RustDebugString(r.ChildSessionID), core.RustDebugString(r.Reason.English()))
}

// PersistenceCompletion is what the host does when a save finishes. Each names
// the review it is about (PersistenceCompletionReviewID), because a session can
// have several open at once. Sealed: one struct per variant.
//
//sumtype:decl
type PersistenceCompletion interface{ isPersistenceCompletion() }

// PersistenceCompletionOpen: the review's durable marker was written.
type PersistenceCompletionOpen struct{ ReviewID string }

// PersistenceCompletionCaptured: the captured delta was saved.
type PersistenceCompletionCaptured struct{ ReviewID string }

// PersistenceCompletionClose: the review's row was cleared.
type PersistenceCompletionClose struct {
	ReviewID   string
	Resolution core.FinishedReviewResolution
}

// PersistenceCompletionLaunchChild: a reviewer's registration was saved.
type PersistenceCompletionLaunchChild struct {
	ReviewID string
	Role     string
}

func (PersistenceCompletionOpen) isPersistenceCompletion()        {}
func (PersistenceCompletionCaptured) isPersistenceCompletion()    {}
func (PersistenceCompletionClose) isPersistenceCompletion()       {}
func (PersistenceCompletionLaunchChild) isPersistenceCompletion() {}

// PersistenceCompletionReviewID is Rust's `PersistenceCompletion::review_id`.
func PersistenceCompletionReviewID(completion PersistenceCompletion) string {
	switch completion := completion.(type) {
	case PersistenceCompletionOpen:
		return completion.ReviewID
	case PersistenceCompletionCaptured:
		return completion.ReviewID
	case PersistenceCompletionClose:
		return completion.ReviewID
	case PersistenceCompletionLaunchChild:
		return completion.ReviewID
	}
	panic(fmt.Sprintf("unknown persistence completion %T", completion))
}

// OperationRequest is what an operation's task asks the host to decide.
// Sealed: one struct per variant.
//
//sumtype:decl
type OperationRequest interface{ isOperationRequest() }

// OperationRequestReserveOverride selects the findings verdict an override
// answers and reserves its roots. Roots is what the task resolved the
// caller's `path` to, when it named one and the worker can resolve it; nil
// otherwise.
type OperationRequestReserveOverride struct {
	Protocol uint32
	Roots    *[]string
}

// OperationRequestReserveBase reserves the one repository a baseline move
// changes. Root is nil when the worker cannot resolve it without a capture.
type OperationRequestReserveBase struct {
	Protocol uint32
	Root     *string
}

// OperationRequestReserveCaptured reserves the repositories a review-off
// request captured.
type OperationRequestReserveCaptured struct {
	Protocol uint32
	Roots    []string
}

// OperationRequestDeclineFindings records the declined findings of the
// selected verdict, and answers with the save's acknowledgement. HeadCommits
// are the commits the override's recapture reported, so a same-tree amend
// updates the chain's recorded head.
type OperationRequestDeclineFindings struct {
	Overrides   []core.ReviewOverride
	HeadCommits map[string]string
}

// OperationRequestFinishOverride: the override's ref is recorded: retire the
// selected verdict.
type OperationRequestFinishOverride struct{ OverrideCount int }

// OperationRequestFinishBase: a baseline moved in Root: stop covering it with
// declined findings.
type OperationRequestFinishBase struct {
	Root    string
	Changed bool
}

func (OperationRequestReserveOverride) isOperationRequest() {}
func (OperationRequestReserveBase) isOperationRequest()     {}
func (OperationRequestReserveCaptured) isOperationRequest() {}
func (OperationRequestDeclineFindings) isOperationRequest() {}
func (OperationRequestFinishOverride) isOperationRequest()  {}
func (OperationRequestFinishBase) isOperationRequest()      {}

// OperationAnswer is the host's answer to an OperationRequest. Sealed.
//
//sumtype:decl
type OperationAnswer interface{ isOperationAnswer() }

// OperationAnswerReserved: the roots are reserved. For an override, Findings
// is the verdict it answers.
type OperationAnswerReserved struct {
	Findings *core.PushFindingsRecord
}

// OperationAnswerSaved: the change is queued; the receiver answers once it is
// durable.
type OperationAnswerSaved struct {
	Saved *async.OneshotReceiver[error]
}

// OperationAnswerDone: nothing more to say.
type OperationAnswerDone struct{}

func (OperationAnswerReserved) isOperationAnswer() {}
func (OperationAnswerSaved) isOperationAnswer()    {}
func (OperationAnswerDone) isOperationAnswer()     {}

// PersistenceRequest is one request of the ordered persistence lane. Sealed:
// one struct per variant.
//
//sumtype:decl
type PersistenceRequest interface{ isPersistenceRequest() }

// PersistenceRequestSweepInterrupted is the restart sweep, the first request
// of every lane.
type PersistenceRequestSweepInterrupted struct{}

// PersistenceRequestLoad reads a session's stored review state.
type PersistenceRequestLoad struct {
	SessionID string
	Reply     *async.OneshotSender[async.Result[core.TurnReviewState]]
}

// PersistenceRequestSaveAcknowledged saves a row and answers when it is
// durable.
type PersistenceRequestSaveAcknowledged struct {
	Override  *core.ReviewRunOverrideUpdate
	Operation string
	SessionID string
	State     *core.TurnReviewState
	Reply     *async.OneshotSender[error]
}

type PersistenceRequestSaveRootCheckin struct {
	Lookup          *HostEventProposeReviewCheckin
	Proposal        *HostEventProposeReviewCheckin
	Withdrawal      *HostEventWithdrawReviewCheckin
	SessionID, Root string
	DecisionID      string
	Round           uint32
	SupervisorRoots []string
	Supervisor      bool
	ResponseInput   *store.RespondDecisionInput
	Response        *async.OneshotSender[async.Result[store.RespondDecisionOutcome]]
	Changed         bool
	State           *core.TurnReviewState
	Reply           *async.OneshotSender[error]
}

// PersistenceRequestSaveReviewerOutcome saves a reviewer's settled outcome.
type PersistenceRequestSaveReviewerOutcome struct {
	SessionID string
	Epoch     uint64
	State     *core.TurnReviewState
	// Reports is the text the host settled this save's roles from, which the
	// store writes verbatim instead of reading the child's mutable handback.
	Reports  []store.AcceptedReport
	Requests []core.ReviewRequest
	Reply    *async.OneshotSender[error]
}

// PersistenceRequestFinishPush is the worker's part of a verdict: record an
// approved tree.
type PersistenceRequestFinishPush struct {
	Completion *PushCompletion
}

// PersistenceRequestDeliver is the durable end of a verdict, in one admitted
// step: the verdict messages and the row without the review they end.
type PersistenceRequestDeliver struct {
	Commit *DeliveryCommit
}

// PersistenceRequestSave saves a row; Completion (nil for none) says what the
// host does when it finishes.
type PersistenceRequestSave struct {
	SessionID  string
	State      *core.TurnReviewState
	Completion PersistenceCompletion
}

func (PersistenceRequestSweepInterrupted) isPersistenceRequest()    {}
func (PersistenceRequestLoad) isPersistenceRequest()                {}
func (PersistenceRequestSaveAcknowledged) isPersistenceRequest()    {}
func (PersistenceRequestSaveRootCheckin) isPersistenceRequest()     {}
func (PersistenceRequestSaveReviewerOutcome) isPersistenceRequest() {}
func (PersistenceRequestFinishPush) isPersistenceRequest()          {}
func (PersistenceRequestDeliver) isPersistenceRequest()             {}
func (PersistenceRequestSave) isPersistenceRequest()                {}

// DeliveryCommit is everything the lane needs to end a review's verdict
// delivery. The host composed State; the lane writes it.
type DeliveryCommit struct {
	SessionID  string
	Epoch      uint64
	ReviewID   string
	State      core.TurnReviewState
	Runs       []core.ReviewRunRecord
	Events     []core.MailboxEvent
	Verdict    core.ReviewVerdict
	Resolution core.FinishedReviewResolution
	Delivery   *Delivery
	// Admission is held across the commit so a daemon handoff waits for it;
	// the commit releases it when it ends.
	Admission *core.UpgradeWork
}

// ReviewStep is one asynchronous step's result, belonging to exactly one
// review. Sealed: one struct per variant.
//
//sumtype:decl
type ReviewStep interface{ isReviewStep() }

// ReviewStepDelta is the capture of the review's change.
type ReviewStepDelta struct {
	Result async.Result[[]core.RepoDelta]
}

// ReviewStepPushRecorded: the worker recorded (or refused) the approved trees
// of a verdict.
type ReviewStepPushRecorded struct {
	Result async.Result[Approval]
}

// ReviewStepPushDelivered: the verdict was delivered.
type ReviewStepPushDelivered struct {
	Result async.Result[core.ReviewVerdict]
	Chains map[string]core.ReviewChainState
	Runs   []core.ReviewRunRecord
	State  core.TurnReviewState
}

// ReviewStepPushRetry: delivery failed and the requesting session still
// exists, or could not be looked up: the delivery is tried again.
type ReviewStepPushRetry struct {
	Error string
}

// ReviewStepOwnerGone: a save failed because the requesting session's record
// is gone, so no verdict or review state can be saved for it.
type ReviewStepOwnerGone struct{}

func (ReviewStepDelta) isReviewStep()         {}
func (ReviewStepPushRecorded) isReviewStep()  {}
func (ReviewStepPushDelivered) isReviewStep() {}
func (ReviewStepPushRetry) isReviewStep()     {}
func (ReviewStepOwnerGone) isReviewStep()     {}

// Approval is what recording a verdict's approval decided.
type Approval struct {
	// Verdict is the verdict to deliver. A clean one the worker refused to
	// record is a failure.
	Verdict core.ReviewVerdict
	// Recorded is whether the trees were recorded as reviewed, so the review
	// bases moved.
	Recorded bool
}

// Prepared is everything one blocking preparation gathered before a review
// can start.
type Prepared struct {
	Seed core.TurnReviewSeed
	// Protocol is the relay protocol of the session's worker when it
	// captured.
	Protocol  uint32
	Reviewers []ReviewerIdentity
	// BriefWriter is the brief writer, when the settings enable one and it
	// resolved; nil otherwise.
	BriefWriter *ReviewerIdentity
	// BriefSkipped is why a configured brief writer will not run, for the
	// requester. Its zero value means there is nothing to say.
	BriefSkipped l10n.Message
	// Captured is the committed work captured before choosing reviewers.
	Captured []core.RepoDelta
	// Landed maps each root the worker reported landed on the remote default
	// branch to the head commit the controller asked it to check. Empty for a
	// worker that predates landing detection.
	Landed map[string]string
	// Background keeps recovery copies and worker upgrades off the session
	// from preparation until the review closes; moved into the review's slot.
	// nil when nothing is held.
	Background BackgroundHold
}

// release is Rust dropping a Prepared that never became a review: its
// background hold is released, and so are the placements reserved for its
// reviewers and brief writer, whose children were never registered. Nothing
// else holds those reviewers yet, so no registration can be committing one.
func (p *Prepared) release() {
	if p.Background != nil {
		p.Background.Release()
		p.Background = nil
	}
	for index := range p.Reviewers {
		p.Reviewers[index].Reservation.Release()
	}
	if p.BriefWriter != nil {
		p.BriefWriter.Reservation.Release()
	}
}

// PendingOpen is a review whose durable marker is being written. It owns its
// roots from here on, so a request that overlaps it is refused.
type PendingOpen struct {
	Epoch    uint64
	Reply    *OpenReply
	Prepared Prepared
	Open     core.OpenReview
	Cancel   *async.CancellationToken
	Driver   *review.TurnReviewDriver
	Requests []core.ReviewRequest
	// Landed names the roots whose review chain and declined-finding coverage
	// clear once this review's durable marker is saved. Kept off owner.Part
	// until PersistenceCompletionOpen succeeds (and overlaid in Compose) so a
	// failed open needs no rollback.
	Landed          []string
	WaitingCheckins []HostEvent
}

// release is Rust dropping a PendingOpen whose review did not open: the
// prepared review's background hold is released.
func (p *PendingOpen) release() {
	for _, event := range p.WaitingCheckins {
		dropHostEvent(event)
	}
	p.WaitingCheckins = nil
	p.Prepared.release()
}

// OpenReply is the caller of `request_review`, who is told once the review is
// accepted.
type OpenReply struct {
	Reply *async.OneshotSender[async.Result[any]]
	// Accepted is what the caller is told when the review is accepted (a JSON
	// value in jsonvalue's representation).
	Accepted any
}

// ReviewKey is a review's key: which session asked and which review it is.
// Reviews of one session are adjacent in every map keyed by it. Rust's
// BTreeMap order is Compare's.
type ReviewKey struct {
	SessionID string
	ReviewID  string
}

// Compare is Rust's derived Ord: by session id, then review id.
func (k ReviewKey) Compare(other ReviewKey) int {
	if order := strings.Compare(k.SessionID, other.SessionID); order != 0 {
		return order
	}
	return strings.Compare(k.ReviewID, other.ReviewID)
}

// ReviewerIdentity is a resolved reviewer.
type ReviewerIdentity = core.ResolvedReviewSettings

// ReviewerReport is what a reviewer child gave the host. Handbacks and ended
// sessions both arrive as reports, so HostState.ReviewerFinished decides
// every reviewer outcome and failure one at a time, behind a saving outcome.
// Sealed.
//
//sumtype:decl
type ReviewerReport interface{ isReviewerReport() }

// ReviewerReportAnswer is the text of its handback.
type ReviewerReportAnswer struct{ Text string }

// ReviewerReportFailed: it ended without one; Reason says why.
type ReviewerReportFailed struct{ Reason l10n.Message }

func (ReviewerReportAnswer) isReviewerReport() {}
func (ReviewerReportFailed) isReviewerReport() {}

// ReviewerHandback is a reviewer's report with the caller waiting for it.
type ReviewerHandback struct {
	ChildSessionID string
	Report         ReviewerReport
	Reply          *async.OneshotSender[error]
}

// ReviewSlot is one open review and its execution context.
type ReviewSlot struct {
	// Epoch is which review this is. Asynchronous results name it, and
	// results that name another are dropped.
	Epoch     uint64
	Driver    *review.TurnReviewDriver
	Reviewers []ReviewerIdentity
	// Open is this review's part of the session's stored row.
	Open core.OpenReview
	// Protocol is the relay protocol of the session's worker when the review
	// opened.
	Protocol uint32
	// Background is released when the slot is removed, which is how every
	// review ends (Rust's `_background`); nil when nothing is held.
	Background BackgroundHold
	Finishing  bool
	// LeavingRow: the host queued a save that takes this review out of the
	// stored row, so later saves leave it out too.
	LeavingRow     bool
	Delivery       *Delivery
	RetryDelay     time.Duration
	StartReply     *OpenReply
	PendingOutcome *PendingOutcome
	QueuedOutcomes []ReviewerHandback
	// EndedWhileQueued is the reviewers that ended while their handback
	// waited in QueuedOutcomes, with the reason. That handback is their
	// outcome, so no standing read is made yet; the entry moves to the save
	// of that handback, which reports the end again if the save fails.
	EndedWhileQueued map[string]l10n.Message
}

// release is Rust dropping a ReviewSlot: the background hold is released and
// every waiting handback reply is dropped. A reviewer (or the brief writer)
// whose child never registered still holds its placement in the shared cell;
// dropping the slot gives it back. Registration commits the reservation out
// of the cell first, so a registered reviewer's Release here finds the cell
// empty and does nothing, as Rust's drop of the emptied box does.
func releaseActiveGroupReservations(group *core.ActiveReviewGroup) {
	if group == nil {
		return
	}
	for index := range group.Reviewers {
		group.Reviewers[index].Reservation.Release()
	}
	if group.BriefWriter != nil {
		group.BriefWriter.Reservation.Release()
	}
}

func (s *ReviewSlot) release() {
	if s.Background != nil {
		s.Background.Release()
		s.Background = nil
	}
	for index := range s.Reviewers {
		s.Reviewers[index].Reservation.Release()
	}
	releaseActiveGroupReservations(s.Open.ActiveGroup)
	if s.StartReply != nil {
		s.StartReply.Reply.Drop()
		s.StartReply = nil
	}
	for _, handback := range s.QueuedOutcomes {
		handback.Reply.Drop()
	}
	s.QueuedOutcomes = nil
}

// PendingOutcome is the outcome being saved: the state to return to if the
// save fails, and the reviewer end that save is the only record of.
type PendingOutcome struct {
	Prior core.OpenReview
	// Ended is the child and reason of an end noted while this handback was
	// queued; nil when none.
	Ended *ChildEnd
}

// ChildEnd is a reviewer child and the reason its session ended (Rust's
// `(String, String)`).
type ChildEnd struct {
	ChildSessionID string
	Reason         l10n.Message
}

// TakeRetryDelay is the wait before the next retry of anything this review
// retries (push delivery, a restored reviewer's standing read); each call
// doubles the next wait up to 30 s.
func (s *ReviewSlot) TakeRetryDelay() time.Duration {
	delay := s.RetryDelay
	s.RetryDelay = min(delay*2, 30*time.Second)
	return delay
}

func (s *HostState) initialRetryDelay() time.Duration {
	if s.retryDelay != 0 {
		return s.retryDelay
	}
	return time.Second
}

// HostState is everything the host's task owns. Only the host loop goroutine
// reads or writes it.
type HostState struct {
	retryDelay  time.Duration
	Control     sessionruntime.SessionManagerControl
	Config      ReviewConfigSource
	Environment ReviewEnvironment
	Shared      *HostShared
	Events      *async.Unbounded[HostEvent]
	// Persistence is the persistence lane's sending side; nil once the
	// shutdown took it.
	Persistence     *async.Unbounded[PersistenceRequest]
	PersistenceTask *core.JoinHandle[struct{}]
	ChildClosures   *ChildClosures
	// ChildClosureOwners is the child and the attempts of every close in
	// flight, by task id.
	ChildClosureOwners map[uint64]*ChildClose
	// SweepQueue is the reviewer children a restart found finished, closed
	// SweepCloseWidth at a time. An old store holds tens of thousands
	// (19,196 in the live one). A close that fails retries on its own,
	// outside this queue.
	SweepQueue []string
	// Reviews is the open reviews. A session's reviews cover disjoint
	// repository roots. Rust's BTreeMap order is ReviewKey.Compare's.
	Reviews map[ReviewKey]*ReviewSlot
	// Preparations is the reviews being prepared, by request number.
	// Preparation is asynchronous and has no roots yet, so it cannot
	// conflict; that is decided when a preparation is ready to open
	// (HostState.prepared).
	Preparations map[uint64]*Preparation
	// Operations is the push-review operations (override, baseline, review
	// off) in flight.
	Operations map[uint64]*Operation
	// PendingOpen is the reviews whose durable active marker is being
	// written. They are not visible and start no agents until that write
	// succeeds.
	PendingOpen map[ReviewKey]*PendingOpen
	// Closing is the reviews whose durable active marker is being cleared.
	// Their resolved view remains until the ordered write completes.
	Closing                    map[ReviewKey]struct{}
	AwaitingCapturePersistence map[ReviewKey][]core.ReviewRequest
	// ReviewState is the one owner of each session's review state: the part
	// of its stored row that is not an open review, with what decides who may
	// change it. Tasks never read or write the row; they ask the host.
	ReviewState map[string]*SessionReviews
	// Loading is the events that wait for a session's stored state to be
	// read.
	Loading             map[string][]HostEvent
	PendingDeliveries   map[string]*pendingDeliveryBarrier
	PendingRootCheckins map[string][]HostEvent
	LastRetainLive      map[string]struct{}
	// NextEpoch distinguishes reviews. Every asynchronous step carries the
	// epoch of the review that asked for it, so a late result cannot land on
	// its successor.
	NextEpoch uint64
	// Sessions is the last view seen per session: its execution state, for
	// the Running to Idle edge, and its materialized transcript, for the
	// seed.
	Sessions           map[string]*SessionWatch
	StartupReady       bool
	StartupFailure     *string
	DeferredHandbacks  []DeferredHandback
	DeferredAdmissions []HostEvent
	settlementHolds    map[uint64]string
	deferredPushes     map[string][]HostEvent
	// ReviewOpen is the per-session `review_open` publication: what the
	// worker last reported, and the desired value most recently sent to it.
	// Protocol-101 workers decide from this whether a handback may settle
	// locally.
	ReviewOpen map[string]*ReviewOpenSync
	// ctx is what the tasks this state spawns run under (see taskContext).
	// HostLoop sets it.
	ctx context.Context
}

type pendingDeliveryBarrier struct {
	Epoch  uint64
	Events []HostEvent
}

// DeferredHandback is a reviewer's report held until the startup sweep ends
// (Rust's `(String, ReviewerHandback)`).
type DeferredHandback struct {
	SessionID string
	Handback  ReviewerHandback
}

// drop is Rust dropping the HostState when the host's task ends: the
// remaining reply senders are dropped and the remaining holds released.
func (s *HostState) drop() {
	s.ChildClosures.abort()
	for _, slot := range s.Reviews {
		slot.release()
	}
	for _, pending := range s.PendingOpen {
		if pending.Reply != nil {
			pending.Reply.Reply.Drop()
		}
		pending.release()
	}
	for _, preparation := range s.Preparations {
		preparation.Cancel.Cancel()
		preparation.Reply.Drop()
	}
	for _, operation := range s.Operations {
		operation.Abort()
		operation.Reply.Drop()
	}
	for _, waiting := range s.Loading {
		for _, event := range waiting {
			dropHostEvent(event)
		}
	}
	for _, waiting := range s.PendingRootCheckins {
		for _, event := range waiting {
			dropHostEvent(event)
		}
	}
	for _, pending := range s.PendingDeliveries {
		for _, event := range pending.Events {
			dropHostEvent(event)
		}
	}
	for _, deferred := range s.DeferredHandbacks {
		deferred.Handback.Reply.Drop()
	}
	for _, waiting := range s.deferredPushes {
		for _, event := range waiting {
			dropHostEvent(event)
		}
	}
	for _, event := range s.DeferredAdmissions {
		dropHostEvent(event)
	}
	for _, sync := range s.ReviewOpen {
		for _, waiter := range sync.ConfirmOpenWaiters {
			waiter.Drop()
		}
	}
}

// taskContext is the context the tasks the host spawns run under: it ends
// with the host's loop, as a stopped host's tasks find their channels closed.
func (s *HostState) taskContext() context.Context {
	if s.ctx == nil {
		return context.Background()
	}
	return s.ctx
}

// ReviewOpenSync is one session's worker `review_open` agreement.
type ReviewOpenSync struct {
	// Protocol is the relay protocol the session's view reports.
	Protocol *uint32
	// WorkerOpen is `operational.review_open` from the session's latest
	// view.
	WorkerOpen *bool
	// InFlight is the desired value a publish task is currently submitting.
	// At most one publication runs per session, so transitions cannot
	// overtake each other.
	InFlight *bool
	// FailedDesired is the value whose publication failed since the last
	// view. A failure is retried only when a view shows the worker still
	// disagrees, never in a tight loop while the worker is unreachable.
	FailedDesired *bool
	// ConfirmOpenWaiters is the `RequestReview` callers waiting for the
	// worker to journal `open`. They resolve only after `true` commits (or
	// the attempt fails), never before an earlier close has finished.
	ConfirmOpenWaiters []*async.OneshotSender[struct{}]
}

// Preparation is a review being prepared: its capture and its reviewer
// choice.
type Preparation struct {
	SessionID   string
	Scope       ReviewScope
	DefaultBase bool
	// Cancel is the one record of whether the review was cancelled before it
	// opened. Preparation races it, so cancelling stops whichever step is
	// running.
	Cancel *async.CancellationToken
	// BaseGeneration is the session's base generation when this attempt
	// started. A review that closed since moved a base, and this capture may
	// be older than it.
	BaseGeneration uint64
	Reply          *async.OneshotSender[async.Result[any]]
}

// Operation is a push-review operation whose task runs on the worker's side.
type Operation struct {
	SessionID string
	Name      string
	Task      *core.JoinHandle[struct{}]
	// Abort stops the task: the context its work runs under. A task stopped
	// this way sends nothing, as an aborted Rust future does.
	Abort  context.CancelFunc
	Result *async.OneshotReceiver[async.Result[any]]
	Reply  *async.OneshotSender[async.Result[any]]
}

// SessionReviews is the part of a session's stored review row that is not an
// open review, and what decides who may change it.
type SessionReviews struct {
	// Part is the declined findings and the outstanding findings records.
	// OpenReviews is always empty here; the open reviews are the host's
	// slots.
	Part core.TurnReviewState
	// BaseGeneration counts every close of one of this session's reviews and
	// every override or baseline move: anything that can move a review base.
	// A preparation that captured before the count changed captured before
	// that move.
	BaseGeneration uint64
	// Reservations is the repository roots held by an operation that is about
	// to change refs.
	Reservations []Reservation
}

// Reservation is the roots one operation holds while it changes refs.
type Reservation struct {
	Operation uint64
	Label     string
	Roots     ReservedRoots
	// Findings is the findings verdict an override selected, by review ID.
	Findings *string
	// Retired is the verdict the override retired once its ref was recorded.
	// If the operation then fails, the save that would have made that durable
	// did not, and the verdict comes back so a retry still finds it.
	Retired *core.PushFindingsRecord
}

// ReservedRoots is what a reservation holds. Sealed.
//
//sumtype:decl
type ReservedRoots interface{ isReservedRoots() }

// ReservedRootsRoots holds these repositories only.
type ReservedRootsRoots struct{ Roots []string }

// ReservedRootsEverything holds every repository of the session: the worker
// cannot say which roots the operation touches.
type ReservedRootsEverything struct{}

func (ReservedRootsRoots) isReservedRoots()      {}
func (ReservedRootsEverything) isReservedRoots() {}

// SessionWatch is the last view the host saw of a session.
type SessionWatch struct {
	Materialized *core.MaterializedSession
	// Protocol is the worker's protocol as of the latest view.
	Protocol *uint32
	// ReviewTools is whether the worker gave its harness the review tools;
	// nil when the latest view does not say.
	ReviewTools *bool
}

// HostLoop is the host's task: it processes events in order until a shutdown
// drained the persistence lane. When it ends it closes the events channel, so
// later sends fail ("the review host stopped"), drops what was still queued
// (dropHostEvent) and the state (HostState.drop).
func HostLoop(ctx context.Context, state *HostState, events *async.Unbounded[HostEvent]) {
	state.ctx = ctx
	defer func() {
		events.Close()
		for {
			event, ok, _ := events.TryRecv()
			if !ok {
				break
			}
			dropHostEvent(event)
		}
		state.drop()
	}()
	for {
		event, ok := events.Recv(ctx)
		if !ok {
			return
		}
		if state.Handle(ctx, event) {
			return
		}
	}
}

// PersistenceLoop is the ordered persistence lane's task: one request at a
// time, in order, until its sending side is closed and every delivery in
// flight has finished.
func PersistenceLoop(ctx context.Context, environment ReviewEnvironment, events *async.Unbounded[HostEvent], requests *async.Unbounded[PersistenceRequest]) {
	// What the lane waits for, in one queue so it waits in one place: the next
	// request, the end of the request channel, and the end of a verdict's
	// worker step (Rust selects on the channel and a JoinSet).
	type deliveryDone struct {
		id   uint64
		step ReviewStep
		err  error
	}
	type laneItem struct {
		request PersistenceRequest
		done    *deliveryDone
		closed  bool
	}
	lane := async.NewUnbounded[laneItem]()
	spawnTask("review persistence requests", func() {
		for {
			request, ok := requests.Recv(ctx)
			if !ok {
				_ = lane.Send(laneItem{closed: true})
				return
			}
			_ = lane.Send(laneItem{request: request})
		}
	})
	type deliveryOwner struct {
		sessionID string
		epoch     uint64
	}
	deliveries := map[uint64]deliveryOwner{}
	var nextDelivery uint64
	accepting := true
	for accepting || len(deliveries) > 0 {
		item, ok := lane.Recv(ctx)
		if !ok {
			return
		}
		switch {
		case item.closed:
			accepting = false
			continue
		case item.done != nil:
			owner := deliveries[item.done.id]
			delete(deliveries, item.done.id)
			if item.done.err == nil {
				_ = events.Send(HostEventStep{SessionID: owner.sessionID, Epoch: owner.epoch, Step: item.done.step})
			} else {
				reason := fmt.Sprintf("push review verdict task stopped: %s", item.done.err)
				_ = events.Send(HostEventStep{
					SessionID: owner.sessionID,
					Epoch:     owner.epoch,
					Step:      ReviewStepPushDelivered{Result: async.Result[core.ReviewVerdict]{Err: errors.New(reason)}},
				})
			}
			continue
		}
		switch request := item.request.(type) {
		case PersistenceRequestLoad:
			state, err := blockingResult(ctx, "review state load stopped", func() (core.TurnReviewState, error) {
				return environment.LoadState(request.SessionID)
			})
			request.Reply.Send(async.Result[core.TurnReviewState]{Value: state, Err: err})
		case PersistenceRequestSaveRootCheckin:
			label := "review-checkin-unlock"
			switch {
			case request.Lookup != nil || request.Proposal != nil:
				label = "review-checkin-propose"
			case request.Withdrawal != nil:
				label = "review-checkin-withdraw"
			}
			admission, err := core.UpgradeActivity(label)
			var result store.RespondDecisionOutcome
			var proposed store.ProposeDecisionOutcome
			var withdrawn store.WithdrawDecisionOutcome
			var found bool
			if err == nil {
				type saveResult struct {
					response  store.RespondDecisionOutcome
					proposed  store.ProposeDecisionOutcome
					withdrawn store.WithdrawDecisionOutcome
					found     bool
					cleared   []string
				}
				saved, saveErr := blockingResult(ctx, "review check-in save stopped", func() (saveResult, error) {
					defer admission.Release()
					if request.Lookup != nil {
						_, found, err := environment.LoadDecisionCard(request.SessionID, "dec_"+request.Lookup.In.RequestID)
						return saveResult{found: found}, err
					}
					if request.Proposal != nil {
						out, err := environment.ProposeReviewCheckinDecision(request.Proposal.In, request.Root, request.Round, request.State)
						return saveResult{proposed: out}, err
					}
					if request.Withdrawal != nil {
						out, err := environment.WithdrawReviewCheckinDecision(request.SessionID, request.DecisionID, request.State)
						return saveResult{withdrawn: out}, err
					}
					if request.ResponseInput != nil {
						out, err := environment.RespondReviewCheckinDecision(*request.ResponseInput, request.State)
						return saveResult{response: out}, err
					}
					if request.Supervisor {
						roots, err := environment.CommitSupervisorCheckin(request.SessionID, request.State)
						return saveResult{cleared: roots}, err
					}
					if err := environment.SaveState(request.SessionID, request.State, nil); err != nil {
						return saveResult{}, err
					}
					return saveResult{}, nil
				})
				result, err = saved.response, saveErr
				proposed, withdrawn, found = saved.proposed, saved.withdrawn, saved.found
				if request.Supervisor {
					request.SupervisorRoots = saved.cleared
				}
			}
			saved := HostEventRootCheckinSaved{Lookup: request.Lookup, Found: found, Proposal: request.Proposal, ProposalOutcome: proposed, Withdrawal: request.Withdrawal, WithdrawalOutcome: withdrawn, SessionID: request.SessionID, Root: request.Root, Round: request.Round, DecisionID: request.DecisionID, SupervisorRoots: request.SupervisorRoots, Supervisor: request.Supervisor, Err: err, Reply: request.Reply, Response: request.Response, Outcome: result, Changed: request.Changed}
			if err := events.Send(saved); err != nil {
				dropHostEvent(saved)
			}
		case PersistenceRequestSaveAcknowledged:
			// Only local persistence holds admission, never worker queues.
			admission, err := core.UpgradeActivityUnlessDraining(request.Operation)
			if err != nil {
				request.Reply.Send(fmt.Errorf("review state save deferred for daemon handoff: %s; repeat the request after restart", err))
				continue
			}
			_, err = blockingResult(ctx, "review state save stopped", func() (struct{}, error) {
				defer admission.Release()
				err := environment.SaveState(request.SessionID, request.State, request.Override)
				if err != nil {
					slog.Warn("review state save failed", "session_id", request.SessionID, "error", err)
				}
				return struct{}{}, err
			})
			request.Reply.Send(err)
		case PersistenceRequestSaveReviewerOutcome:
			_, err := blockingResult(ctx, "review outcome save stopped", func() (struct{}, error) {
				return struct{}{}, environment.SaveReviewerOutcome(request.SessionID, request.State, request.Reports)
			})
			request.Reply.Send(err)
			if sendErr := events.Send(HostEventReviewerOutcomeSaved{
				SessionID: request.SessionID,
				Epoch:     request.Epoch,
				Requests:  request.Requests,
				Result:    err,
			}); sendErr != nil {
				slog.Warn("review outcome saved after host stopped; next daemon replays it", "error", sendErr)
			}
		case PersistenceRequestFinishPush:
			completion := request.Completion
			id := nextDelivery
			nextDelivery++
			deliveries[id] = deliveryOwner{sessionID: completion.SessionID, epoch: completion.Epoch}
			go func() {
				done := deliveryDone{id: id}
				defer func() {
					if p := async.CapturePanic(recover()); p != nil {
						slog.Error("push review verdict task stopped", "session_id", completion.SessionID, "panic", p.Error(), "stack", p.Stack)
						done.err = fmt.Errorf("task panicked: %v", p)
					}
					_ = lane.Send(laneItem{done: &done})
				}()
				approval, err := RecordApproval(ctx, *completion)
				done.step = ReviewStepPushRecorded{Result: async.Result[Approval]{Value: approval, Err: err}}
			}()
		case PersistenceRequestDeliver:
			// Local persistence, like every save: it finishes before the lane
			// takes another request, so the rows the host composed reach the
			// store in the order it composed them.
			commit := request.Commit
			delivered, err := CommitDelivery(ctx, environment, *commit)
			_ = events.Send(HostEventStep{
				SessionID: commit.SessionID,
				Epoch:     commit.Epoch,
				Step:      ReviewStepPushDelivered{Result: async.Result[core.ReviewVerdict]{Value: delivered.verdict, Err: err}, Chains: delivered.chains, State: delivered.state, Runs: commit.Runs},
			})
		case PersistenceRequestSweepInterrupted:
			sweepInterrupted(ctx, environment, events)
		case PersistenceRequestSave:
			closing, isClose := request.Completion.(PersistenceCompletionClose)
			_, err := blockingResult(ctx, "review state persistence task stopped", func() (struct{}, error) {
				if isClose {
					return struct{}{}, environment.CloseReview(request.SessionID, closing.ReviewID, request.State, closing.Resolution)
				}
				return struct{}{}, environment.SaveState(request.SessionID, request.State, nil)
			})
			if request.Completion != nil {
				_ = events.Send(HostEventStateSaved{SessionID: request.SessionID, Completion: request.Completion, Result: err})
			} else if err != nil {
				slog.Warn("could not record how far this session has been reviewed", "session_id", request.SessionID, "error", err)
			}
		}
	}
}

// sweepInterrupted is the restart sweep, the first request of every lane: it
// finds the durable reviewer groups to resume and the reviewer children no
// group owns, clears the reviews a restart interrupted, and reports all three
// to the host.
func sweepInterrupted(ctx context.Context, environment ReviewEnvironment, events *async.Unbounded[HostEvent]) {
	type swept struct {
		interrupted []string
		children    []string
		groups      []SessionReviewRow
	}
	type outcome struct {
		value swept
		err   error
	}
	joined, joinErr := core.SpawnBlocking(func() outcome {
		groups, err := environment.ActiveGroups()
		if err != nil {
			return outcome{err: err}
		}
		type retainedKey struct{ parent, requestKey string }
		retained := map[retainedKey]struct{}{}
		for _, row := range groups {
			// A review without a group was cut off before it opened; the
			// clearing below reports it.
			for _, open := range row.State.OpenReviews {
				group := open.ActiveGroup
				if group == nil {
					continue
				}
				driver, err := review.TurnReviewDriverRestore(group.Driver)
				if err != nil {
					return outcome{err: err}
				}
				awaited := driver.AwaitedCommands()
				for _, item := range group.Registrations {
					if slices.ContainsFunc(awaited, func(command [2]string) bool { return command[0] == item.Role }) {
						retained[retainedKey{row.SessionID, core.SubagentKindReviewer.RequestKey(item.RequestKey)}] = struct{}{}
					}
				}
			}
		}
		relations, err := environment.ReviewerChildren()
		if err != nil {
			return outcome{err: err}
		}
		var children []string
		for _, relation := range relations {
			if _, kept := retained[retainedKey{relation.ParentSessionID, relation.RequestKey}]; !kept {
				children = append(children, relation.ChildSessionID)
			}
		}
		interrupted, err := environment.ClearInterrupted()
		if err != nil {
			return outcome{err: err}
		}
		return outcome{value: swept{interrupted: interrupted, children: children, groups: groups}}
	}).Join(ctx)
	switch {
	case joinErr != nil:
		slog.Warn("the interrupted-review sweep did not run", "error", joinErr)
		_ = events.Send(HostEventStartupRecoveryFailed{Error: joinErr.Error()})
	case joined.err != nil:
		slog.Warn("could not clear interrupted reviews", "error", joined.err)
		_ = events.Send(HostEventStartupRecoveryFailed{Error: joined.err.Error()})
	default:
		if len(joined.value.interrupted) > 0 {
			_ = events.Send(HostEventInterrupted{Interrupted: joined.value.interrupted})
		}
		_ = events.Send(HostEventRestoreGroups{Groups: joined.value.groups, AbandonedChildren: joined.value.children})
	}
}

// PushCompletion is a verdict's worker step: the approval to record.
type PushCompletion struct {
	SessionID string
	Epoch     uint64
	Control   sessionruntime.SessionManagerControl
	Deltas    []core.RepoDelta
	Verdict   core.ReviewVerdict
	Delivery  *Delivery
}
