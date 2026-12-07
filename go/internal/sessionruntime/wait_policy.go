// Port of mj-session-runtime/src/wait_policy.rs.

// When a turn has ended and what a wait answers. One owner for the wait API,
// delegation and the session manager's direct observations.

package sessionruntime

import "github.com/BrokkAi/mjolnir/go/internal/core"

// ApiBackgroundWork is the observed provider-owned background work; absent
// when no live snapshot is available.
type ApiBackgroundWork struct {
	Known *bool                    `json:"known"`
	Tasks []core.BackgroundCommand `json:"tasks"`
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
	// A parked sub-agent stays on the dashboard with its parent.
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
	}
	return false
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
	panic("unported: mj-session-runtime/src/wait_policy.rs map_stop_reason")
}

// WaitObservation is everything one pass of the wait loop knows about a
// session.
type WaitObservation struct {
	Assessment *core.Summary
	// TurnAssessment is the worker's assessment record for the turn that
	// ended last, whether a prompt or a turn the harness started itself. It
	// owns Jev's verdict on that turn.
	TurnAssessment *core.TurnAssessment
	// Activity is the worker's activity state. It alone answers whether the
	// session is idle, as it does for the dashboard.
	Activity            core.ActivityState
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
	// HoldGiveUpAtMs is when a held child, waiting for those processes, is
	// asked to hand back what it has. The wait wakes then.
	HoldGiveUpAtMs *int64
	// Handback is the report a child handed back, and the turn it answers.
	Handback *Handback
}

// Handback is a child's report and the turn it answers (Rust's `(String,
// String)`).
type Handback struct {
	Report string
	TurnID string
}

func (o *WaitObservation) ObserveTurn(execution core.MaterializedExecutionState, activeTurn *core.MaterializedTurn, lastTurnOutcome *core.MaterializedTurnOutcome, lastCommandResult *core.CommandResult, queuedCommandIDs []string) {
	panic("unported: mj-session-runtime/src/wait_policy.rs WaitObservation::observe_turn")
}

// ObserveWorkerTurn reads turn resolution from one worker publication.
// Delegation and the wait API must not announce an ending before this worker
// finishes its assessment or retries the request.
func (o *WaitObservation) ObserveWorkerTurn(snapshot *core.ManagedSessionSnapshot) {
	panic("unported: mj-session-runtime/src/wait_policy.rs WaitObservation::observe_worker_turn")
}

func ChildTurnPending(snapshot *core.ManagedSessionSnapshot) bool {
	panic("unported: mj-session-runtime/src/wait_policy.rs WaitObservation::child_turn_pending")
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
// record says otherwise: Jev read the reply as a question for the user, or as
// a quota stop. A quota recovery recorded for the turn answers `quota_limit`
// with its notice, whether or not a resume is scheduled: the resume is a new
// command.
func (o *WaitObservation) TurnEnd(outcome *core.MaterializedTurnOutcome) *WaitDecision {
	panic("unported: mj-session-runtime/src/wait_policy.rs WaitObservation::turn_end")
}

// resubmits is whether the worker is sending the request of the turn that
// left outcome again. A server retry carries the turn it retries in its
// command id, so this holds while the retry is armed, queued or running, and
// the retry's own ending is what answers for the turn. A restart continuation
// likewise carries out the interrupted request.
func (o *WaitObservation) resubmits(outcome *core.MaterializedTurnOutcome) bool {
	panic("unported: mj-session-runtime/src/wait_policy.rs WaitObservation::resubmits")
}

// settled is whether the session has settled. The worker's activity state owns
// this. The rest are facts the worker cannot know: whether the daemon can hand
// the session a prompt, a prompt queued behind the active turn, and a prompt
// handed over at creation that has not ended as a turn yet. That prompt may
// not even show in the worker's view while it is submitted.
func (o *WaitObservation) settled() bool {
	panic("unported: mj-session-runtime/src/wait_policy.rs WaitObservation::settled")
}

// Next is what the session does next, for the answer: the worker's activity
// state, unless the session is idle (nil).
func (o *WaitObservation) Next() *core.ActivityState {
	panic("unported: mj-session-runtime/src/wait_policy.rs WaitObservation::next")
}

// inputRequest is what a `return_on_input` wait answers while the harness asks
// for structured input.
func (o *WaitObservation) inputRequest() *WaitDecision {
	panic("unported: mj-session-runtime/src/wait_policy.rs WaitObservation::input_request")
}

// ApplySubagentReport folds a child's recorded report into this observation,
// judged against the turn this observation saw finish.
func (o *WaitObservation) ApplySubagentReport(handbackTool bool, report *core.SubagentReport, nowMs int64) {
	panic("unported: mj-session-runtime/src/wait_policy.rs WaitObservation::apply_subagent_report")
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
	TurnID     *uint64
	// Turn is which transcript positions the finished turn covers, so its
	// summary can be read.
	Turn *TurnSpan
}

func SimpleWaitDecision(outcome WaitOutcome, message *string) WaitDecision {
	panic("unported: mj-session-runtime/src/wait_policy.rs WaitDecision::simple")
}

func WaitDecisionFromOutcome(outcome *core.MaterializedTurnOutcome) WaitDecision {
	panic("unported: mj-session-runtime/src/wait_policy.rs WaitDecision::from_outcome")
}

// WaitDecisionFromCommandResult is how the command the wait targets ended,
// from its durable result. A command that is not a prompt leaves no turn
// outcome, so this is the only answer a wait on its acceptance ordinal has.
func WaitDecisionFromCommandResult(result *core.CommandResult) WaitDecision {
	panic("unported: mj-session-runtime/src/wait_policy.rs WaitDecision::from_command_result")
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
	panic("unported: mj-session-runtime/src/wait_policy.rs resolve_wait")
}

// StartStatus is how far a created session's follow-up has got: a sealed
// interface over StartStatusPending, StartStatusSubmitted and
// StartStatusFailed. Served in M2.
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
