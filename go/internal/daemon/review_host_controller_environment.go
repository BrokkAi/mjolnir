// Port of mj-daemon/src/review_host/controller_environment.rs.

// The review host's environment in the daemon: reviews run against the
// controller's store and the daemon's own runtime state.

package daemon

import (
	"context"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/profilecatalog"
	"github.com/BrokkAi/mjolnir/go/internal/reviewhost"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// The production environment: the controller as it is on disk right now.
//
// It is reloaded per call rather than held, because a review is rare and the
// answer must reflect the config as it stands when the review starts -- the
// daemon reloads config.toml every 500 ms for the same reason.
//
// Rust derives: Default
type ControllerEnvironment struct {
	manager      *sessionruntime.SessionManagerControl
	runtimeField sharedReviewerRuntime
	// The daemon's gate for recovery copies and worker upgrades, which a
	// review waits behind instead of racing for the session's lease.
	Background *core.RecoveryGate
}

// The daemon installs its profile catalog after the review host starts.
type sharedProfileCatalog = *sessionruntime.OnceLock[*profilecatalog.ProfileCatalog]

type sharedReviewerRuntime = *sessionruntime.OnceLock[*RuntimeState]

// The daemon's reviewer profile service, once it has started.
func (c *ControllerEnvironment) profileBackend(ctx context.Context) (*ApiBackend, error) {
	panic("unported: mj-daemon/src/review_host/controller_environment.rs ControllerEnvironment::profile_backend")
}

func (c *ControllerEnvironment) runtime(ctx context.Context) (*RuntimeState, error) {
	panic("unported: mj-daemon/src/review_host/controller_environment.rs ControllerEnvironment::runtime")
}

// Rust: `ReviewEnvironment::review_refusal`.
func (c *ControllerEnvironment) ReviewRefusal(sessionID string) error {
	panic("unported: mj-daemon/src/review_host/controller_environment.rs ControllerEnvironment::review_refusal")
}

// Rust: `ReviewEnvironment::enqueue_verdict`.
func (c *ControllerEnvironment) EnqueueVerdict(sessionID string, event *core.MailboxEvent) error {
	panic("unported: mj-daemon/src/review_host/controller_environment.rs ControllerEnvironment::enqueue_verdict")
}

// Rust: `ReviewEnvironment::reviewer_children`.
func (c *ControllerEnvironment) ReviewerChildren() ([]reviewhost.ReviewerChildRelation, error) {
	panic("unported: mj-daemon/src/review_host/controller_environment.rs ControllerEnvironment::reviewer_children")
}

// Rust: `ReviewEnvironment::reviewer_child_standing`.
func (c *ControllerEnvironment) ReviewerChildStanding(child string) (reviewhost.ChildStanding, error) {
	panic("unported: mj-daemon/src/review_host/controller_environment.rs ControllerEnvironment::reviewer_child_standing")
}

// Rust: `ReviewEnvironment::session_exists`.
func (c *ControllerEnvironment) SessionExists(sessionID string) (bool, error) {
	panic("unported: mj-daemon/src/review_host/controller_environment.rs ControllerEnvironment::session_exists")
}

// Rust: `ReviewEnvironment::register_child`.
func (c *ControllerEnvironment) RegisterChild(sessionID string, reviewer reviewhost.ReviewerIdentity, role core.ReviewChildRole, prompt string, requestKey string, workingDirectory *string) (string, error) {
	panic("unported: mj-daemon/src/review_host/controller_environment.rs ControllerEnvironment::register_child")
}

// Rust: `ReviewEnvironment::start_child`.
func (c *ControllerEnvironment) StartChild(ctx context.Context, child string) error {
	panic("unported: mj-daemon/src/review_host/controller_environment.rs ControllerEnvironment::start_child")
}

// Rust: `ReviewEnvironment::close_child`.
func (c *ControllerEnvironment) CloseChild(ctx context.Context, child string) error {
	panic("unported: mj-daemon/src/review_host/controller_environment.rs ControllerEnvironment::close_child")
}

// Rust: `ReviewEnvironment::check`.
func (c *ControllerEnvironment) Check(sessionID string, profile string) error {
	panic("unported: mj-daemon/src/review_host/controller_environment.rs ControllerEnvironment::check")
}

// Rust: `ReviewEnvironment::resolve`.
func (c *ControllerEnvironment) Resolve(ctx context.Context, handle sessionruntime.ManagedSessionHandle, config core.ReviewConfig) ([]core.ResolvedReviewSettings, error) {
	panic("unported: mj-daemon/src/review_host/controller_environment.rs ControllerEnvironment::resolve")
}

// Rust: `ReviewEnvironment::resolve_choice`.
func (c *ControllerEnvironment) ResolveChoice(ctx context.Context, choice core.SubagentChoice) (core.ResolvedReviewSettings, error) {
	panic("unported: mj-daemon/src/review_host/controller_environment.rs ControllerEnvironment::resolve_choice")
}

// Rust: `ReviewEnvironment::load_state`.
func (c *ControllerEnvironment) LoadState(sessionID string) (core.TurnReviewState, error) {
	panic("unported: mj-daemon/src/review_host/controller_environment.rs ControllerEnvironment::load_state")
}

// Rust: `ReviewEnvironment::save_state`.
func (c *ControllerEnvironment) SaveState(sessionID string, state *core.TurnReviewState) error {
	panic("unported: mj-daemon/src/review_host/controller_environment.rs ControllerEnvironment::save_state")
}

// Rust: `ReviewEnvironment::save_reviewer_outcome`.
func (c *ControllerEnvironment) SaveReviewerOutcome(sessionID string, state *core.TurnReviewState, reports []store.AcceptedReport) error {
	panic("unported: mj-daemon/src/review_host/controller_environment.rs ControllerEnvironment::save_reviewer_outcome")
}

// Rust: `ReviewEnvironment::close_review`.
func (c *ControllerEnvironment) CloseReview(sessionID string, reviewID string, state *core.TurnReviewState, resolution core.FinishedReviewResolution) error {
	panic("unported: mj-daemon/src/review_host/controller_environment.rs ControllerEnvironment::close_review")
}

// Rust: `ReviewEnvironment::clear_interrupted`.
func (c *ControllerEnvironment) ClearInterrupted() ([]string, error) {
	panic("unported: mj-daemon/src/review_host/controller_environment.rs ControllerEnvironment::clear_interrupted")
}

// Rust: `ReviewEnvironment::active_groups`.
func (c *ControllerEnvironment) ActiveGroups() ([]struct {
	V0 string
	V1 core.TurnReviewState
}, error) {
	panic("unported: mj-daemon/src/review_host/controller_environment.rs ControllerEnvironment::active_groups")
}

// Rust: `ReviewEnvironment::hold_background_work`.
func (c *ControllerEnvironment) HoldBackgroundWork(ctx context.Context, sessionID string, deadline time.Time) reviewhost.BackgroundHold {
	panic("unported: mj-daemon/src/review_host/controller_environment.rs ControllerEnvironment::hold_background_work")
}

func validateReviewProfile(sessionID string, session *core.SessionRecord, profile string) error {
	panic("unported: mj-daemon/src/review_host/controller_environment.rs validate_review_profile")
}
