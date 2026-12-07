// Port of mj-review-host/src/review_host/reviewer.rs.

package reviewhost

import (
	"context"
	"sync"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
)

// ReviewerAction runs one reviewer action for a running review.
//
// A foreground operation can hold the session's worker for a few seconds
// while a review runs: an export's checkpoint, a recovery copy that started
// just before the review's hold, a move. The worker then refuses or cancels
// the reviewer action, which did nothing, so the review waits that operation
// out and asks again instead of failing (3444, 2026-10-04: an export's
// checkpoint refused the follow-up review's reviewer launch). Preparation has
// the same rule (afterBackgroundWork); this covers the running review. Any
// other error, or one that outlasts LifecycleWait, is returned.
func ReviewerAction(ctx context.Context, control sessionruntime.SessionManagerControl, sessionID string, role *string, action client.ReviewerAction) (client.ReviewerOutcome, error) {
	panic("unported: mj-review-host/src/review_host/reviewer.rs reviewer_action")
}

// LifecycleWait is how long a running review's reviewer action waits out a
// foreground operation holding the session before the review reports the
// refusal.
const LifecycleWait = 300 * time.Second

// PreparationStages is the step of review preparation in progress.
//
// Each step logs when it starts and ends with its duration, so a slow
// preparation names the step it spent its time in, and a cancellation says
// which step it interrupted (#1503).
type PreparationStages struct {
	mu      sync.Mutex
	current *preparationStageEntry
}

// preparationStageEntry is the step in progress and when it started (Rust's
// `Option<(&'static str, Instant)>`).
type preparationStageEntry struct {
	stage   string
	started time.Time
}

// enter starts stage; the returned guard logs its end when released, which
// includes a cancellation ending the step.
func (p *PreparationStages) enter(sessionID string, stage string) *preparationStage {
	panic("unported: mj-review-host/src/review_host/reviewer.rs PreparationStages::enter")
}

// Cancelled is the refusal for a preparation cancelled now, naming the step it
// stopped.
func (p *PreparationStages) Cancelled() string {
	panic("unported: mj-review-host/src/review_host/reviewer.rs PreparationStages::cancelled")
}

// preparationStage is the guard of one step: Rust's `PreparationStage`, which
// logs when dropped. Release it on every path out of the step (defer).
type preparationStage struct {
	sessionID string
	stage     string
	started   time.Time
}

// release is Rust's Drop: it logs that the stage ended.
func (g *preparationStage) release() {
	panic("unported: mj-review-host/src/review_host/reviewer.rs PreparationStage::drop")
}

// ReviewScope is which repositories a review covers, as its requester asked.
// Sealed: one struct per variant.
type ReviewScope interface{ isReviewScope() }

// ReviewScopeWorkingDirectory is the repository that contains the session's
// working directory: the agent's `request_review` without `paths`.
type ReviewScopeWorkingDirectory struct{}

// ReviewScopePaths is the worktrees an agent named, reviewed together.
type ReviewScopePaths struct{ Paths []string }

// ReviewScopeWorkspace is every workspace repository: a person's `/review`,
// `mj review start` or `POST /review`, which name no repository.
type ReviewScopeWorkspace struct{}

func (ReviewScopeWorkingDirectory) isReviewScope() {}
func (ReviewScopePaths) isReviewScope()            {}
func (ReviewScopeWorkspace) isReviewScope()        {}

// CaptureScope is the repositories a review captures, for the worker's
// `CaptureDelta`. nil asks the worker for every workspace repository. The
// worker resolves `.` against the working directory. A worker older than
// worktree review cannot take a scope: it captures every repository for a
// request that names none, and refuses explicit paths. The error is a
// StartRefusal.
func CaptureScope(scope ReviewScope, protocol uint32) (*[]string, error) {
	panic("unported: mj-review-host/src/review_host/reviewer.rs capture_scope")
}

// Prepare gathers everything a review needs that only the database and the
// worker can answer.
//
// The caller cancels preparation by cancelling ctx. The error is a
// StartRefusal.
func Prepare(ctx context.Context, control sessionruntime.SessionManagerControl, environment ReviewEnvironment, sessionID string, config core.ReviewConfig, stages *PreparationStages, scope ReviewScope) (Prepared, error) {
	panic("unported: mj-review-host/src/review_host/reviewer.rs prepare")
}

// BackgroundWorkWait is how long a review waits for other work holding its
// session, such as the automatic recovery copy the same finished turn starts,
// before it gives up.
const BackgroundWorkWait = 120 * time.Second

// HoldBackgroundWork holds the session's background work off its worker until
// the returned hold is released, waiting until deadline for work already
// running. Everything in the review host that sends reviewer work to the
// worker takes this first: the worker refuses that work while a recovery copy
// holds its checkpoint barrier, and only the gate behind this hold knows
// whether one is running. The hold is nil when the environment holds nothing;
// the error is a StartRefusal.
func HoldBackgroundWork(ctx context.Context, environment ReviewEnvironment, sessionID string, deadline time.Time) (BackgroundHold, error) {
	panic("unported: mj-review-host/src/review_host/reviewer.rs hold_background_work")
}

// afterBackgroundWork runs one step of review preparation, trying again while
// a lifecycle operation holds the session.
//
// The review's background hold keeps recovery copies and worker upgrades from
// starting, but a foreground lifecycle operation (a suspend, a move) can
// still refuse or cancel the capture or the reviewer choice. The step tries
// again until deadline instead of giving up. Cancelling the review cancels
// ctx. The error is the step's own, a message.
func afterBackgroundWork[T any](ctx context.Context, gate *core.RecoveryGate, sessionID string, deadline time.Time, step func(ctx context.Context) (T, error)) (T, error) {
	panic("unported: mj-review-host/src/review_host/reviewer.rs after_background_work")
}

// StartRefusalNotice is the transcript line a review that could not start
// leaves behind. The refusal alone ("session is reserved for a lifecycle
// operation") did not say that it was about the review, or what happens to the
// change (I1-14).
func StartRefusalNotice(reason string) string {
	panic("unported: mj-review-host/src/review_host/reviewer.rs start_refusal_notice")
}

// ResolutionNotice is the transcript line a resolution leaves behind, when it
// adds information; false when it adds none.
func ResolutionNotice(phase core.TurnReviewPhase, lastVerdict core.ReviewVerdict) (string, bool) {
	panic("unported: mj-review-host/src/review_host/reviewer.rs resolution_notice")
}

func shortFailureReason(reason string) string {
	panic("unported: mj-review-host/src/review_host/reviewer.rs short_failure_reason")
}

// SeedFromSession is the review's task and user messages from the session
// transcript: the latest user prompt is the task, and every user message since
// the last context boundary is intent. Nothing the primary agent wrote is
// included. The declined findings for the captured repositories are added when
// the review starts.
func SeedFromSession(session *core.MaterializedSession) core.TurnReviewSeed {
	panic("unported: mj-review-host/src/review_host/reviewer.rs seed_from_session")
}
