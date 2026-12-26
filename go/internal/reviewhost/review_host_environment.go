// Port of mj-review-host/src/review_host/environment.rs.

package reviewhost

import (
	"context"
	"errors"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// ReviewEnvironment is the controller operations a review needs to select and
// run its child.
//
// It is an interface so the host's own tests can drive a whole review without
// a container, a harness, or the developer's own `config.toml`. The daemon
// installs ControllerEnvironment, which loads the real controller.
//
// Every error is the String of Rust's `Result<_, String>`: a sentence for a
// person or the log. Rust's trait has default bodies for some methods; Go's
// interface lists them all, and an implementation embeds
// ReviewEnvironmentDefaults for the defaults that stand alone and calls
// DefaultSaveReviewerOutcome and DefaultCloseReview for the two that go
// through SaveState.
type ReviewEnvironment interface {
	LoadDecisionCard(sessionID, decisionID string) (core.DecisionCard, bool, error)
	ProposeReviewCheckinDecision(in store.ProposeDecisionInput, root string, round uint32, state *core.TurnReviewState) (store.ProposeDecisionOutcome, error)
	WithdrawReviewCheckinDecision(sessionID, decisionID string, state *core.TurnReviewState) (store.WithdrawDecisionOutcome, error)
	RespondReviewCheckinDecision(in store.RespondDecisionInput, state *core.TurnReviewState) (store.RespondDecisionOutcome, error)
	CommitSupervisorCheckin(sessionID string, state *core.TurnReviewState) ([]string, error)

	// Check refuses, with a sentence for a person, when this session cannot
	// be reviewed under profile.
	Check(sessionID, profile string) error

	// ReviewRefusal refuses a session whose project source cannot be
	// reviewed even before asking the worker to capture a delta. Blocking:
	// production reads the accepted project snapshot from the controller
	// database. Default: nil.
	ReviewRefusal(sessionID string) error

	// Resolve chooses the reviewers. A cancelled review ends ctx.
	Resolve(ctx context.Context, handle *sessionruntime.ManagedSessionHandle, config core.ReviewConfig) ([]core.ResolvedReviewSettings, error)

	// ResolveChoice resolves one model choice, such as the brief writer's,
	// to a profile that can run beside sessionID, the reviewed session.
	ResolveChoice(ctx context.Context, sessionID string, choice core.SubagentChoice) (core.ResolvedReviewSettings, error)

	RegisterChild(sessionID string, reviewer *ReviewerIdentity, role core.ReviewChildRole, prompt string, requestKey string, workingDirectory *string) (string, error)

	StartChild(ctx context.Context, child string) error

	CloseChild(ctx context.Context, child string) error

	// LoadState reads how far this session has been reviewed. Blocking: it
	// reads the controller's database.
	LoadState(sessionID string) (core.TurnReviewState, error)

	// SaveState records how far this session has been reviewed. Blocking:
	// the host routes it through its ordered persistence lane rather than
	// calling it on the task that owns review state. Newly settled findings
	// and their partial mailbox messages commit together while peers remain.
	SaveState(sessionID string, state *core.TurnReviewState, update *core.ReviewRunOverrideUpdate) error

	// SaveReviewerOutcome records review state together with the text the
	// host settled roles from.
	//
	// The host owns that decision, so the store must not re-derive it: a
	// reviewer child's handback row can be replaced by a later command, and
	// reading it here would pair unrelated text with a settled verdict.
	// Default: DefaultSaveReviewerOutcome.
	SaveReviewerOutcome(sessionID string, state *core.TurnReviewState, reports []store.AcceptedReport) error

	// CloseReview writes state, which no longer lists the review reviewID,
	// and records that review's per-role output, in one durable write. The
	// default (DefaultCloseReview) keeps a test environment that has no
	// store.
	CloseReview(sessionID, reviewID string, state *core.TurnReviewState, resolution core.FinishedReviewResolution) error

	// ClearInterrupted clears the in-flight flag of every review a restart
	// interrupted, and reports whose they were. Baselines are deliberately
	// left alone: the interrupted review never advanced one, so the next
	// review covers the same change and nothing is lost.
	ClearInterrupted() ([]string, error)

	// ActiveGroups: durable groups are resumed rather than swept as
	// interrupted reviews. Default: none.
	ActiveGroups() ([]SessionReviewRow, error)

	// DeliverVerdict atomically saves the review state and verdict.
	DeliverVerdict(sessionID, reviewID string, state *core.TurnReviewState, resolution core.FinishedReviewResolution, events []core.MailboxEvent, runs []core.ReviewRunRecord) (map[string]core.ReviewChainState, error)

	// ReviewerChildren is the reviewer children the durable sub-agent index
	// owns. Default: none.
	ReviewerChildren() ([]ReviewerChildRelation, error)

	// ReviewerChildStanding is what the store holds about one reviewer
	// child: whether its session has ended, and the handback it recorded, if
	// any. Blocking: production reads the controller's database. Default:
	// the zero ChildStanding.
	ReviewerChildStanding(child string) (ChildStanding, error)

	// ReviewerOutcomes is the outcome each reviewer of the finished review
	// reviewID settled with, in launch order, as its per-role output records
	// them; none when the store has no record of it. Blocking: production
	// reads the controller's database. Default: none.
	ReviewerOutcomes(sessionID, reviewID string) ([]core.ReviewerOutcomeSlot, error)

	// SessionExists reports whether the store still has this session's
	// record. A destroyed session has none, and nothing about its reviews
	// can be saved again. Blocking: production reads the controller's
	// database. Default: true.
	SessionExists(sessionID string) (bool, error)

	// HoldBackgroundWork holds the session against background work for as
	// long as a review needs its worker: waits until no recovery copy or
	// worker upgrade is running (bounded by the caller's review preparation
	// deadline), then keeps new ones from starting until the returned hold is
	// released.
	//
	// A recovery copy takes the session's lease, which cancels reviewer
	// actions in flight (R4-9), and a checkpoint or worker replacement makes
	// the worker refuse reviewer work. Both are started by the same finished
	// turn that starts the review, so waiting for them to settle was not
	// enough: one could start a moment later, while the review chose its
	// reviewer (Series 34 #3444, 2026-10-03). The hold closes that window. An
	// environment with no background work holds nothing: it returns nil.
	HoldBackgroundWork(ctx context.Context, sessionID string, deadline time.Time) BackgroundHold
}

// ReviewEnvironmentDefaults are the trait defaults that stand alone. Embed it
// in a ReviewEnvironment and override what the environment really answers.
type ReviewEnvironmentDefaults struct{}

// ReviewRefusal is the default: no refusal.
func (ReviewEnvironmentDefaults) ReviewRefusal(string) error { return nil }

// ActiveGroups is the default: no groups.
func (ReviewEnvironmentDefaults) ActiveGroups() ([]SessionReviewRow, error) { return nil, nil }

func (ReviewEnvironmentDefaults) LoadDecisionCard(string, string) (core.DecisionCard, bool, error) {
	return core.DecisionCard{}, false, nil
}
func (ReviewEnvironmentDefaults) ProposeReviewCheckinDecision(store.ProposeDecisionInput, string, uint32, *core.TurnReviewState) (store.ProposeDecisionOutcome, error) {
	return store.ProposeDecisionOutcome{}, errors.New("review check-in proposal unavailable")
}
func (ReviewEnvironmentDefaults) WithdrawReviewCheckinDecision(string, string, *core.TurnReviewState) (store.WithdrawDecisionOutcome, error) {
	return store.WithdrawDecisionOutcome{}, errors.New("review check-in withdrawal unavailable")
}
func (ReviewEnvironmentDefaults) RespondReviewCheckinDecision(in store.RespondDecisionInput, state *core.TurnReviewState) (store.RespondDecisionOutcome, error) {
	return store.RespondDecisionOutcome{}, errors.New("review check-in response unavailable")
}
func (ReviewEnvironmentDefaults) CommitSupervisorCheckin(_ string, state *core.TurnReviewState) ([]string, error) {
	return state.RecordSupervisorCheckinRoots(), nil
}
func (ReviewEnvironmentDefaults) DeliverVerdict(string, string, *core.TurnReviewState, core.FinishedReviewResolution, []core.MailboxEvent, []core.ReviewRunRecord) (map[string]core.ReviewChainState, error) {
	return nil, errors.New("review verdict delivery unavailable")
}

// ReviewerChildren is the default: none.
func (ReviewEnvironmentDefaults) ReviewerChildren() ([]ReviewerChildRelation, error) {
	return nil, nil
}

// ReviewerChildStanding is the default: nothing is known.
func (ReviewEnvironmentDefaults) ReviewerChildStanding(string) (ChildStanding, error) {
	return ChildStanding{}, nil
}

// ReviewerOutcomes is the default: no review was recorded.
func (ReviewEnvironmentDefaults) ReviewerOutcomes(string, string) ([]core.ReviewerOutcomeSlot, error) {
	return nil, nil
}

// SessionExists is the default: the session exists.
func (ReviewEnvironmentDefaults) SessionExists(string) (bool, error) { return true, nil }

// HoldBackgroundWork is the default: nothing is held.
func (ReviewEnvironmentDefaults) HoldBackgroundWork(context.Context, string, time.Time) BackgroundHold {
	return nil
}

// DefaultSaveReviewerOutcome is the trait's default SaveReviewerOutcome: it
// saves the state and ignores the reports.
func DefaultSaveReviewerOutcome(environment ReviewEnvironment, sessionID string, state *core.TurnReviewState) error {
	return environment.SaveState(sessionID, state, nil)
}

// DefaultCloseReview is the trait's default CloseReview: it saves the state
// and ignores the review and its resolution.
func DefaultCloseReview(environment ReviewEnvironment, sessionID string, state *core.TurnReviewState) error {
	return environment.SaveState(sessionID, state, nil)
}

// ReviewerChildRelation is a reviewer child the durable sub-agent index owns
// before its ID reaches review state.
type ReviewerChildRelation struct {
	ParentSessionID string
	RequestKey      string
	ChildSessionID  string
}

// ChildStanding is what the store holds about a reviewer child, read at one
// moment.
type ChildStanding struct {
	// Ended is why its session can no longer run, or nil while it still can.
	Ended *l10n.Message
	// Handback is the report it handed back, whether or not the review has
	// taken it yet.
	Handback *core.SubagentHandback
}

// answerToStartup is the handback text, when the report answers the startup
// prompt of the reviewer registered under requestKey; nil otherwise.
func (s ChildStanding) answerToStartup(requestKey string) *string {
	startupKey := core.SubagentKindReviewer.StartupRequestKey(requestKey)
	group := core.GeneratedPromptSubagentSpawnID(startupKey)
	commandID := store.StartupStepID(group, "prompt")
	// Daemons predating worker preload used the registration key directly.
	legacyID := store.StartupStepID(requestKey, "prompt")
	if s.Handback == nil || !(s.Handback.Answers(commandID) || s.Handback.Answers(legacyID)) {
		return nil
	}
	message := s.Handback.Message
	return &message
}

// AnswerTo is the handback text, when the report answers the turn commandID
// names: the same rule delegation applies to a finished reviewer turn; nil
// otherwise.
func (s ChildStanding) AnswerTo(commandID string) *string {
	if s.Handback == nil || !s.Handback.Answers(commandID) {
		return nil
	}
	message := s.Handback.Message
	return &message
}

// BackgroundHold keeps background work off a session while a review needs its
// worker. Releasing it lets recovery copies and worker upgrades start again.
// Rust's `Box<dyn Send + Sync>` is released by dropping it; the holder
// releases it wherever the Rust code drops the value that owns it.
type BackgroundHold interface {
	Release()
}

// SessionReviewRow is one session's stored review row (Rust's `(String,
// TurnReviewState)` pair).
type SessionReviewRow struct {
	SessionID string
	State     core.TurnReviewState
}
