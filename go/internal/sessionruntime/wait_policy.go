// Port of mj-session-runtime/src/wait_policy.rs.

// When a turn has ended and what a wait answers. One owner for the wait API,
// delegation and the session manager's direct observations.

package sessionruntime

import (
	"encoding/json"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

// ApiBackgroundWork is the observed provider-owned background work; absent
// when no live snapshot is available.
type ApiBackgroundWork struct {
	Known *bool                    `json:"known"`
	Tasks []core.BackgroundCommand `json:"tasks"`
}

func (w ApiBackgroundWork) MarshalJSON() ([]byte, error) {
	type plain ApiBackgroundWork
	if w.Tasks == nil {
		w.Tasks = []core.BackgroundCommand{}
	}
	return json.Marshal(plain(w))
}

func (w *ApiBackgroundWork) UnmarshalJSON(data []byte) error {
	type plain ApiBackgroundWork
	return core.SerdeDecodeStruct(data, (*plain)(w), false)
}

// ApiBackgroundWorkFrom is Rust's `From<&RelayOperationalState>`.
func ApiBackgroundWorkFrom(state *core.RelayOperationalState) ApiBackgroundWork {
	// A cloned Vec is never absent: an empty one still writes `[]`.
	tasks := make([]core.BackgroundCommand, len(state.BackgroundCommands))
	copy(tasks, state.BackgroundCommands)
	return ApiBackgroundWork{Known: state.BackgroundWorkKnown, Tasks: tasks}
}

// WaitRequest is the body of `POST /sessions/{id}/wait`. Rust:
// deny_unknown_fields.
type WaitRequest struct {
	// ReturnOnInput returns when the harness presents a structured input
	// request.
	ReturnOnInput bool `json:"return_on_input" serde:"default"`
	// TurnID waits for this specific prompt. Absent means "wait until the
	// session is idle with nothing queued", which is what a caller that lost
	// its turn id wants.
	TurnID      *uint64 `json:"turn_id" serde:"default"`
	TimeoutSecs *uint64 `json:"timeout_secs" serde:"default"`
}

func (r *WaitRequest) UnmarshalJSON(data []byte) error {
	type plain WaitRequest
	return core.SerdeDecodeStruct(data, (*plain)(r), true)
}

// WaitOutcome is how a wait ended (snake_case).
type WaitOutcome string

const (
	// WaitOutcomeInputRequired: a structured elicitation needs an answer;
	// only returned by opt-in waits.
	WaitOutcomeInputRequired WaitOutcome = "input_required"
	// WaitOutcomeFinished: the turn completed normally.
	WaitOutcomeFinished WaitOutcome = "finished"
	// WaitOutcomeError: the turn failed, was rejected, or the session
	// reported an error.
	WaitOutcomeError WaitOutcome = "error"
	// WaitOutcomeCancelled: the turn was cancelled or interrupted.
	WaitOutcomeCancelled WaitOutcome = "cancelled"
	// WaitOutcomeQuotaLimit: the model was at capacity and no retry is armed.
	WaitOutcomeQuotaLimit WaitOutcome = "quota_limit"
	// WaitOutcomeTimeout: the wait's deadline passed with the turn still
	// running.
	WaitOutcomeTimeout WaitOutcome = "timeout"
	// WaitOutcomeStopped: the session stopped or is stopping, so no turn can
	// finish on it.
	WaitOutcomeStopped WaitOutcome = "stopped"
)

// ViewerLifecycleCategory is the small set of states a phone reasons about,
// alongside the precise state (kebab-case).
//
// A phone groups and filters by this; it shows the precise `state` string as
// the word it prints. Collapsing here rather than in the browser keeps one
// definition of "live" in the controller.
type ViewerLifecycleCategory string

const (
	ViewerLifecycleCategoryLive       ViewerLifecycleCategory = "live"
	ViewerLifecycleCategoryStarting   ViewerLifecycleCategory = "starting"
	ViewerLifecycleCategorySuspending ViewerLifecycleCategory = "suspending"
	ViewerLifecycleCategorySuspended  ViewerLifecycleCategory = "suspended"
	ViewerLifecycleCategoryFailed     ViewerLifecycleCategory = "failed"
)

// ViewerLifecycleCategoryOf is the category of a precise session state.
func ViewerLifecycleCategoryOf(state core.SessionState) ViewerLifecycleCategory {
	switch state {
	case core.SessionStateProvisioning:
		return ViewerLifecycleCategoryStarting
	// A parked session stays on the dashboard, a sub-agent with its parent.
	case core.SessionStateRunning, core.SessionStateDisconnected, core.SessionStateCheckpointing, core.SessionStateParked:
		return ViewerLifecycleCategoryLive
	case core.SessionStateClosing, core.SessionStateDestroying, core.SessionStateStartupCleanup:
		return ViewerLifecycleCategorySuspending
	case core.SessionStateStopped:
		return ViewerLifecycleCategorySuspended
	case core.SessionStateLost, core.SessionStateError, core.SessionStateDestroyedWithDataLoss:
		return ViewerLifecycleCategoryFailed
	}
	panic("unknown session state " + string(state))
}

// IsDashboardVisible is whether this session belongs on the dashboard.
// Stopped and failed sessions belong to the resume flow instead, which is
// where a person can do something about them.
func (c ViewerLifecycleCategory) IsDashboardVisible() bool {
	switch c {
	case ViewerLifecycleCategoryLive, ViewerLifecycleCategoryStarting, ViewerLifecycleCategorySuspending:
		return true
	default:
		return false
	}
}

// MapStopReason classifies a harness stop reason.
//
// Stop reasons are free text the harness chooses, so the comparison is
// case-insensitive and tolerates both `end_turn` and `endTurn`. Anything
// unrecognized is an error carrying the raw reason, because silently calling
// an unknown ending "finished" would tell the caller its work succeeded when
// nobody knows that it did. The message is nil unless the outcome is an
// error.
func MapStopReason(stopReason string) (WaitOutcome, *string) {
	switch core.ClassifyPromptCompletion(stopReason) {
	case core.PromptCompletionInputRequired:
		return WaitOutcomeInputRequired, nil
	case core.PromptCompletionFinished:
		return WaitOutcomeFinished, nil
	case core.PromptCompletionCancelled:
		return WaitOutcomeCancelled, nil
	case core.PromptCompletionQuotaLimit:
		return WaitOutcomeQuotaLimit, nil
	default:
		// Refused and Error.
		raw := stopReason
		return WaitOutcomeError, &raw
	}
}

// WaitObservation is everything one pass of the wait loop knows about a
// session.
type WaitObservation struct {
	Assessment *core.Summary
	// TurnAssessment is the worker's assessment record for the turn that
	// ended last, whether a prompt or a turn the harness started itself. It
	// owns Jev's verdict on that turn.
	TurnAssessment *core.TurnAssessment
	// Activity is the worker's activity state.
	Activity core.ActivityState
	// DashboardIdle is the shared IdleFor dashboard idle verdict evaluated on
	// the live worker snapshot when available, so API wait responses and
	// untargeted settling agree with daemon verdicts rather than falling back
	// to raw GLiDE ActivityState.
	DashboardIdle       *core.DashboardIdleState
	BackgroundWork      *ApiBackgroundWork
	PendingElicitations []core.ElicitationRequest
	Lifecycle           *ViewerLifecycleCategory
	// Resuming: a resume operation owns this session now. Its durable record
	// still says stopped (it stays stopped until the archive has been
	// verified), so without this a wait would answer `stopped` for a session
	// that is on its way up.
	Resuming bool
	// Closing: a close owns this session now. Like Resuming, this ends
	// nothing: the wait follows the close until it finishes.
	Closing bool
	// CloseFailure is the reason a close recorded on a session that is alive
	// again, which is what a close that failed leaves behind. It is published
	// only until the next action or transition for the session succeeds, so
	// it always refers to a close nobody has recovered from.
	CloseFailure *string
	// CannotTakePrompt: the session cannot take a prompt yet: it is still
	// provisioning, a lifecycle operation owns it, or its worker is not
	// attached. A wait with no target turn keeps waiting, because "finished"
	// would invite a prompt that is then refused.
	CannotTakePrompt bool
	// LaunchFailed: a recorded launch failure names this session.
	LaunchFailed bool
	// LaunchError is why the launch failed, when a reason was recorded.
	LaunchError     *string
	Execution       core.MaterializedExecutionState
	ActiveTurn      *core.MaterializedTurn
	LastTurnOutcome *core.MaterializedTurnOutcome
	// LastCommandResult is the durable result of the command the wait
	// targets, read by its relay acceptance ordinal. A command that ends
	// without a turn (a `/clear`, whose completion deliberately leaves no turn
	// outcome) is answerable only through this.
	LastCommandResult *core.CommandResult
	// Queued are the command ids of the prompts queued behind the active turn.
	Queued                 []string
	CapacityRetry          *core.CapacityRetry
	RetryAssessmentPending bool
	QuotaRecovery          *core.QuotaRecovery
	StartStatus            StartStatus
	// Subagent: this session is a Mjolnir sub-agent child, whose answer says
	// where its report came from.
	Subagent bool
	// ReportPendingFor is the finished turn, by command id, whose child still
	// owes its report. Mjolnir reminds the child to hand it back, so like an
	// armed retry the turn is not an ending yet.
	ReportPendingFor *string
	// WorkLiveness is whether the processes the child's last turn left
	// running are alive, as its worker published it. Only the live snapshot
	// carries it.
	WorkLiveness core.Liveness
	// Handback is the report a child handed back, and the turn it answers.
	Handback *Handback
}

// DefaultWaitObservation is Rust's `WaitObservation::default()`: an idle
// activity and an idle execution, which the Go zero value does not mean.
func DefaultWaitObservation() WaitObservation {
	return WaitObservation{
		Activity:  core.DefaultActivityState(),
		Execution: core.MaterializedExecutionStateIdle{},
	}
}

// cloneValue is Rust's `Option<T>::clone` for a plain struct: nil stays nil,
// and the copy shares nothing the struct itself owns.
func cloneValue[T any](value *T) *T {
	if value == nil {
		return nil
	}
	copied := *value
	return &copied
}

// Handback is a child's report and the turn it answers (Rust's `(String,
// String)`).
type Handback struct {
	Report string
	TurnID string
}

func (o *WaitObservation) ObserveTurn(execution core.MaterializedExecutionState, activeTurn *core.MaterializedTurn, lastTurnOutcome *core.MaterializedTurnOutcome, lastCommandResult *core.CommandResult, queuedCommandIDs []string) {
	o.Execution = execution
	o.ActiveTurn = activeTurn
	o.LastTurnOutcome = lastTurnOutcome
	o.LastCommandResult = lastCommandResult
	o.Queued = queuedCommandIDs
}

// ObserveWorkerTurn reads turn resolution from one worker publication.
// Delegation and the wait API must not announce an ending before this worker
// finishes its assessment or retries the request.
func (o *WaitObservation) ObserveWorkerTurn(snapshot *core.ManagedSessionSnapshot) {
	materialized := &snapshot.Materialized
	queued := make([]string, 0, len(materialized.QueuedPrompts))
	for index := range materialized.QueuedPrompts {
		queued = append(queued, materialized.QueuedPrompts[index].CommandID)
	}
	o.ObserveTurn(
		materialized.Execution,
		cloneValue(materialized.ActiveTurn),
		cloneValue(materialized.LastTurnOutcome),
		cloneValue(materialized.LastCommandResult),
		queued,
	)
	operational := snapshot.Operational.Get()
	o.CapacityRetry = cloneValue(operational.CapacityRetry)
	o.RetryAssessmentPending = operational.RetryAssessmentPending
	o.TurnAssessment = cloneValue(operational.Assessment)
	o.QuotaRecovery = nil
	if recovery := operational.Continuation.QuotaRecovery; recovery != nil && !recovery.Submitted {
		o.QuotaRecovery = cloneValue(recovery)
	}
}

func ChildTurnPending(snapshot *core.ManagedSessionSnapshot) bool {
	observation := DefaultWaitObservation()
	observation.Subagent = true
	observation.ObserveWorkerTurn(snapshot)
	return observation.LastTurnOutcome == nil || observation.TurnEnd(observation.LastTurnOutcome) == nil
}

// TurnEnd is how the turn that left outcome ended, or nil while it has not.
//
// A turn has ended once the worker has stopped working on its request. It has
// not while the worker is about to send that same request again (a server
// retry armed for it, or that retry queued or running), while Jev is still
// reading its reply, or while a sub-agent child still owes its report for it.
// Nothing that starts a new command holds it: a turn the harness starts
// itself, background work, an expected continuation, a later prompt or a
// goal. Those are what the session does next.
//
// How it ended is the harness outcome, except where the turn's own assessment
// record says otherwise: Jev read the reply as a question for the user (also
// when the turn's open Decision Card carries it), or as a quota stop. A quota recovery recorded for the turn answers `quota_limit`
// with its notice, whether or not a resume is scheduled: the resume is a new
// command.
func (o *WaitObservation) TurnEnd(outcome *core.MaterializedTurnOutcome) *WaitDecision {
	if o.resubmits(outcome) || (o.ReportPendingFor != nil && *o.ReportPendingFor == outcome.CommandID) {
		return nil
	}
	var verdict *core.TurnAssessment
	if o.TurnAssessment != nil && o.TurnAssessment.AppliesTo(outcome) {
		verdict = o.TurnAssessment
	}
	// Only a request Jev has yet to answer holds the turn. A failed check
	// waits minutes to retry, with no limit on retries, so holding on it
	// would let a broken Jev profile keep every turn wait open; the turn
	// then ends with the harness outcome.
	if verdict != nil && verdict.Status == core.StatusPending {
		return nil
	}
	result := WaitDecisionFromOutcome(outcome)
	var action *core.AssessmentAction
	if verdict != nil {
		action = verdict.Action
	}
	var recovery *core.QuotaRecovery
	if o.QuotaRecovery != nil && o.QuotaRecovery.CompletedCommandID == outcome.CommandID {
		recovery = o.QuotaRecovery
	}
	recoverQuota := action != nil && *action == core.AssessmentActionRecoverQuota
	// Managed workers record quota directly without a classifier result.
	// The recovery decision still owns this turn until it records a
	// no-retry notice or the continuation runs.
	if o.Subagent && recovery == nil && recoverQuota && verdict != nil && verdict.Status == core.StatusDeferred {
		return nil
	}
	if recovery != nil || recoverQuota {
		result.Outcome = WaitOutcomeQuotaLimit
		if recovery != nil {
			notice := recovery.Notice
			result.Message, result.MessageWords = &notice, recovery.Words
		}
	} else if result.Outcome == WaitOutcomeFinished && (outcome.RequiresInput(verdict) ||
		// The turn's open Decision Card carries its question: superseded,
		// so not a verdict above, but the turn still waits for the user.
		(o.TurnAssessment != nil && o.TurnAssessment.MatchesCompletion(outcome) && o.TurnAssessment.DecisionCardOpen())) {
		result.Outcome = WaitOutcomeInputRequired
		stopReason := core.AwaitingInputStopReason
		result.StopReason = &stopReason
	}
	return &result
}

// resubmits is whether the worker is sending the request of the turn that
// left outcome again. A server retry carries the turn it retries in its
// command id, so this holds while the retry is armed, queued or running, and
// the retry's own ending is what answers for the turn. A restart continuation
// likewise carries out the interrupted request.
func (o *WaitObservation) resubmits(outcome *core.MaterializedTurnOutcome) bool {
	retries := func(commandID string) bool { return outcome.IsResubmittedBy(commandID, o.Subagent) }
	if o.CapacityRetry != nil && !o.CapacityRetry.Submitted && retries(o.CapacityRetry.CommandID) {
		return true
	}
	if o.ActiveTurn != nil {
		if retries(o.ActiveTurn.CommandID) || (o.ActiveTurn.SteeredInto != nil && retries(*o.ActiveTurn.SteeredInto)) {
			return true
		}
	}
	for _, commandID := range o.Queued {
		if retries(commandID) {
			return true
		}
	}
	return false
}

// settled is whether the session has settled. The worker's activity state owns
// this. The rest are facts the worker cannot know: whether the daemon can hand
// the session a prompt, a prompt queued behind the active turn, and a prompt
// handed over at creation that has not ended as a turn yet. That prompt may
// not even show in the worker's view while it is submitted.
func (o *WaitObservation) settled() bool {
	firstPromptOpen := false
	switch status := o.StartStatus.(type) {
	case StartStatusPending:
		firstPromptOpen = true
	case StartStatusSubmitted:
		firstPromptOpen = o.LastTurnOutcome == nil || !o.LastTurnOutcome.Answers(status.TurnID)
	default:
	}
	idle := o.Activity.IsIdle()
	if o.DashboardIdle != nil {
		idle = idle && *o.DashboardIdle != core.DashboardIdleBusy
	}
	return idle && !o.CannotTakePrompt && !firstPromptOpen && len(o.Queued) == 0
}

// Next is what the session does next, for the answer: the worker's activity
// state, unless the session is idle (nil).
func (o *WaitObservation) Next() *core.ActivityState {
	if o.Activity.IsIdle() {
		return nil
	}
	activity := o.Activity
	return &activity
}

// inputRequest is what a `return_on_input` wait answers while the harness asks
// for structured input.
func (o *WaitObservation) inputRequest() *WaitDecision {
	if len(o.PendingElicitations) == 0 {
		return nil
	}
	message := "the harness needs a response to a structured input request"
	decision := WaitDecision{Outcome: WaitOutcomeInputRequired, Message: &message}
	if o.ActiveTurn != nil && o.ActiveTurn.AcceptedOrdinal != nil {
		turnID := *o.ActiveTurn.AcceptedOrdinal
		decision.TurnID = &turnID
	}
	return &decision
}

// ApplySubagentReport folds a child's recorded report into this observation,
// judged against the turn this observation saw finish.
func (o *WaitObservation) ApplySubagentReport(handbackTool bool, report *core.SubagentReport, nowMs int64) {
	o.Subagent = true
	turn := o.LastTurnOutcome
	if turn == nil {
		return
	}
	inFlight := []string{}
	if o.ActiveTurn != nil {
		inFlight = append(inFlight, o.ActiveTurn.CommandID)
	}
	switch state := core.ReportStateOf(handbackTool, report, turn, &o.WorkLiveness, inFlight, nowMs).(type) {
	// A held child waits for its own processes: its turn is no ending yet.
	case core.ReportStatePending, core.ReportStateHeld:
		commandID := turn.CommandID
		o.ReportPendingFor = &commandID
	case core.ReportStateDelivered:
		o.Handback = &Handback{Report: state.Message, TurnID: turn.CommandID}
	case core.ReportStateFallback:
	}
}

// TurnSpan is the transcript positions one finished turn covers.
//
// A turn is a span, not a starting point. The session keeps recording after a
// turn ends (a harness resume notice arrives as an agent message of its own)
// and only what falls inside the span is that turn's work.
type TurnSpan struct {
	StartPosition     uint64
	CompletedPosition uint64
}

// WaitDecision is what one pass of the wait loop concluded, before the turn
// summary is read.
type WaitDecision struct {
	Outcome    WaitOutcome
	StopReason *string
	Message    *string
	// MessageWords is Message in pieces, when it is a sentence of ours.
	MessageWords *l10n.Message
	TurnID       *uint64
	// Turn is which transcript positions the finished turn covers, so its
	// summary can be read.
	Turn *TurnSpan
}

func SimpleWaitDecision(outcome WaitOutcome, message *string) WaitDecision {
	return WaitDecision{Outcome: outcome, Message: message}
}

func WaitDecisionFromOutcome(outcome *core.MaterializedTurnOutcome) WaitDecision {
	result := outcome.Result()
	var kind WaitOutcome
	switch result.Kind {
	case core.TurnResultKindCompleted:
		kind = WaitOutcomeFinished
	case core.TurnResultKindInputRequired:
		kind = WaitOutcomeInputRequired
	case core.TurnResultKindCancelled:
		kind = WaitOutcomeCancelled
	case core.TurnResultKindFailed:
		if result.Reason != nil && *result.Reason == core.OutcomeReasonQuotaLimit {
			kind = WaitOutcomeQuotaLimit
		} else {
			kind = WaitOutcomeError
		}
	default:
		// Rejected and Interrupted.
		kind = WaitOutcomeError
	}
	decision := WaitDecision{
		Outcome:      kind,
		StopReason:   result.StopReason,
		Message:      result.Message,
		MessageWords: outcome.Words,
		TurnID:       outcome.AcceptedOrdinal,
	}
	if outcome.TurnStartPosition != nil {
		decision.Turn = &TurnSpan{
			StartPosition:     *outcome.TurnStartPosition,
			CompletedPosition: outcome.CompletedOrdinal,
		}
	}
	return decision
}

// WaitDecisionFromCommandResult is how the command the wait targets ended,
// from its durable result. A command that is not a prompt leaves no turn
// outcome, so this is the only answer a wait on its acceptance ordinal has.
func WaitDecisionFromCommandResult(result *core.CommandResult) WaitDecision {
	var outcome WaitOutcome
	switch result.Outcome {
	case core.CommandResultKindSucceeded:
		outcome = WaitOutcomeFinished
	case core.CommandResultKindCancelled:
		outcome = WaitOutcomeCancelled
	default:
		// Rejected and Failed.
		outcome = WaitOutcomeError
	}
	return WaitDecision{
		Outcome:      outcome,
		Message:      result.Message,
		MessageWords: result.Words,
		TurnID:       result.AcceptedOrdinal,
	}
}

// ResolveWait decides whether this observation ends the wait; nil when it
// does not.
//
// A wait asks one of two questions, and each has one owner. With a turn
// (`--turn N`, and `mj prompt`, which passes the turn it submitted): did
// prompted turn N end, and how? WaitObservation.TurnEnd answers that. Without
// one: has the session settled? WaitObservation.settled answers that, from the
// worker's activity state.
//
// A session that is carrying an error from some earlier, unrelated action is
// not a reason to fail the turn the caller asked about: the session error
// badge has no expiry, and reporting it here made every later wait on that
// session return `error` while the turn ran on perfectly well. A turn that
// really did fail reports `error` through its own outcome.
//
// The rules run in order, and the order is the point:
//
// 0. A create or resume ends nothing while it owns the session. The wait
// follows the attempt until its owner reports how it ended. A close running
// for it ends nothing either, for the same reason in reverse: the wait
// follows it and reports how it ended. A close that left the session alive
// failed, and this is the only place left to say so, because the request that
// asked for it was answered when it was admitted. That reason outlives the
// wait that started it, on purpose: a close can fail before the next command
// has even connected, and it is cleared as soon as anything for the session
// succeeds.
// 1. A stopped or stopping session ends the wait as `stopped`, superseding
// any initialization result that raced with the close request.
// 2. A launch failure or failed initialization is reported before a turn; a
// durable failed lifecycle ends it as `error` even after a daemon restart.
// 3. A wait on turn N answers first from the durable result of the command
// accepted at exactly N, when one was recorded: a command that ends without a
// turn (`/clear`) has no turn outcome at all. Otherwise it answers once the
// latest turn outcome was accepted at or after N and that turn has ended. It
// never waits for what the session does next; the response names that as
// `next`. A session keeps only its latest outcome, so the answer can describe
// a later turn than N.
// 4. A wait without a turn answers once the session has settled, with how the
// latest turn ended. A settled session with no turn at all has nothing to wait
// for and answers `finished` at once.
//
// Either form with `return_on_input` answers `input_required` while the
// harness asks for structured input, unless turn N has already ended.
func ResolveWait(observation *WaitObservation, request *WaitRequest) *WaitDecision {
	stopping := false
	if observation.Lifecycle != nil {
		stopping = *observation.Lifecycle == ViewerLifecycleCategorySuspended || *observation.Lifecycle == ViewerLifecycleCategorySuspending
	}
	switch observation.Execution.(type) {
	case core.MaterializedExecutionStateClosing, core.MaterializedExecutionStateClosed:
		stopping = true
	default:
	}
	// A create or resume owns the session. Keep waiting under the caller's
	// deadline while that attempt is still running.
	if observation.Resuming {
		return nil
	}
	if observation.CloseFailure != nil {
		reason := *observation.CloseFailure
		decision := SimpleWaitDecision(WaitOutcomeError, &reason)
		return &decision
	}
	// The close owns the session; its own deadline still bounds this wait.
	if observation.Closing {
		return nil
	}
	if stopping {
		// A resume that failed rolled the record back to stopped and left
		// its reason there. Reporting it is the difference between "the
		// session is stopped" and knowing why it did not come up.
		message := "the session is stopped or stopping"
		if observation.LaunchError != nil {
			message = *observation.LaunchError
		}
		decision := SimpleWaitDecision(WaitOutcomeStopped, &message)
		return &decision
	}
	if observation.LaunchFailed {
		message := "the session failed to launch"
		if observation.LaunchError != nil {
			message = *observation.LaunchError
		}
		decision := SimpleWaitDecision(WaitOutcomeError, &message)
		return &decision
	}
	if failed, ok := observation.StartStatus.(StartStatusFailed); ok {
		message := failed.Message
		decision := SimpleWaitDecision(WaitOutcomeError, &message)
		return &decision
	}
	if observation.Lifecycle != nil && *observation.Lifecycle == ViewerLifecycleCategoryFailed {
		// A close that left the session dead recorded why; saying only
		// that it failed would throw that away.
		message := "the session is in a failed state"
		if observation.LaunchError != nil {
			message = *observation.LaunchError
		}
		decision := SimpleWaitDecision(WaitOutcomeError, &message)
		return &decision
	}
	if request.TurnID != nil {
		target := *request.TurnID
		// The result of the command accepted at exactly `target` answers
		// first. It is the only answer for a command that ends without a
		// turn, and it must win over the session's latest turn outcome,
		// which a later prompt would otherwise pass off as this command's
		// ending.
		if result := observation.LastCommandResult; result != nil && result.AcceptedOrdinal != nil && *result.AcceptedOrdinal == target {
			decision := WaitDecisionFromCommandResult(result)
			return &decision
		}
		var ended *WaitDecision
		if outcome := observation.LastTurnOutcome; outcome != nil && outcome.Answers(target) {
			ended = observation.TurnEnd(outcome)
		}
		if ended == nil && request.ReturnOnInput {
			return observation.inputRequest()
		}
		return ended
	}
	if request.ReturnOnInput {
		if asking := observation.inputRequest(); asking != nil {
			return asking
		}
	}
	if !observation.settled() {
		return nil
	}
	if outcome := observation.LastTurnOutcome; outcome != nil {
		return observation.TurnEnd(outcome)
	}
	decision := SimpleWaitDecision(WaitOutcomeFinished, nil)
	return &decision
}

// StartStatus is how far a created session's follow-up has got: a sealed
// interface over StartStatusPending, StartStatusSubmitted and
// StartStatusFailed. Served in M2.
//
//sumtype:decl
type StartStatus interface{ isStartStatus() }

// StartStatusPending: the session is still provisioning, or its harness is not
// ready.
type StartStatusPending struct{}

// StartStatusSubmitted: the follow-up prompt was submitted and accepted as
// this turn.
type StartStatusSubmitted struct{ TurnID uint64 }

// StartStatusFailed: the session could not be started, or the follow-up could
// not be applied.
type StartStatusFailed struct{ Message string }

func (StartStatusPending) isStartStatus()   {}
func (StartStatusSubmitted) isStartStatus() {}
func (StartStatusFailed) isStartStatus()    {}
