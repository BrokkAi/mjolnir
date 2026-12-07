// Port of mj-review-host/src/review_host/host.rs.

package reviewhost

import (
	"context"
	"sync"
	"sync/atomic"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
)

// TurnReviewHost is a handle on the review host. Cheap to copy; every method
// is a message.
type TurnReviewHost struct {
	Events *core.Unbounded[HostEvent]
	Shared *HostShared
}

// ViewKey is a review view's key in HostShared.Views: the session and then
// the review key (Rust's `(String, String)`). A review in preparation or an
// operation in flight has a placeholder view whose key starts with `~`, after
// every review's.
type ViewKey struct {
	SessionID string
	ReviewKey string
}

// HostShared is what surfaces read without waiting for the host's task.
type HostShared struct {
	// Mu guards Views.
	Mu sync.Mutex
	// Views is every open review's view, by session and then review key. Rust
	// keeps a BTreeMap; readers sort by (SessionID, ReviewKey).
	Views   map[ViewKey]client.RuntimeReviewView
	Changed func()
	// Shutdown is the result of the one shutdown (nil is Ok).
	Shutdown OnceCell[error]
	// Stopping is set when the daemon asks the host to stop, before the
	// host's task ends. A host gone without it set stopped on its own.
	Stopping atomic.Bool
}

// String is Rust's Debug.
func (h TurnReviewHost) String() string { return "TurnReviewHost" }

func (h TurnReviewHost) RecordSupervisorCheckin(sessionID string) {
	panic("unported: mj-review-host/src/review_host/host.rs TurnReviewHost::record_supervisor_checkin")
}

// SpawnIn is the same, against a caller-supplied environment. config is read
// at each trigger decision.
func SpawnIn(control sessionruntime.SessionManagerControl, config ReviewConfigSource, environment ReviewEnvironment) TurnReviewHost {
	panic("unported: mj-review-host/src/review_host/host.rs TurnReviewHost::spawn_in")
}

// SpawnInNotifying starts the host's task and the persistence lane's, and
// calls changed whenever a surface view is added, changed or removed.
func SpawnInNotifying(control sessionruntime.SessionManagerControl, config ReviewConfigSource, environment ReviewEnvironment, changed func()) TurnReviewHost {
	panic("unported: mj-review-host/src/review_host/host.rs TurnReviewHost::spawn_in_notifying")
}

// RetainSessions prunes the retained last-views to the live session set. The
// daemon calls this from its reconcile so a stopped or destroyed session's
// transcript is released rather than retained in `sessions` forever.
func (h TurnReviewHost) RetainSessions(live map[string]struct{}) {
	panic("unported: mj-review-host/src/review_host/host.rs TurnReviewHost::retain_sessions")
}

// Observe reports one session's latest view. This is the trigger's only
// input.
func (h TurnReviewHost) Observe(sessionID string, view *client.ManagedSessionView) {
	panic("unported: mj-review-host/src/review_host/host.rs TurnReviewHost::observe")
}

// BeginPush starts a push review. The error is a StartRefusal.
func (h TurnReviewHost) BeginPush(ctx context.Context, sessionID string, scope ReviewScope) (any, error) {
	panic("unported: mj-review-host/src/review_host/host.rs TurnReviewHost::begin_push")
}

// OverridePush declines findings of a push review. The error is a
// StartRefusal.
func (h TurnReviewHost) OverridePush(ctx context.Context, sessionID string, path *string, overrides []core.ReviewOverride) (any, error) {
	panic("unported: mj-review-host/src/review_host/host.rs TurnReviewHost::override_push")
}

// SetPushBase moves a push review base. The error is a StartRefusal.
func (h TurnReviewHost) SetPushBase(ctx context.Context, sessionID string, commit string, path *string) (any, error) {
	panic("unported: mj-review-host/src/review_host/host.rs TurnReviewHost::set_push_base")
}

// Start is a person's review of every workspace repository: `/review`,
// `mj review start` and `POST /review` name no repository.
func (h TurnReviewHost) Start(ctx context.Context, sessionID string) error {
	panic("unported: mj-review-host/src/review_host/host.rs TurnReviewHost::start")
}

// ConfirmReviewOpen waits until the session's worker has journaled that a
// review is open.
//
// The host is the one serialized publisher of `review_open`, so this waits
// through any publication already in flight (including a stale close) and
// resolves only after `SetReviewOpen { open: true }` commits. A failed
// attempt also resolves the caller, so a disconnected worker never blocks a
// `RequestReview`; the next view retries the publication.
func (h TurnReviewHost) ConfirmReviewOpen(ctx context.Context, sessionID string) {
	panic("unported: mj-review-host/src/review_host/host.rs TurnReviewHost::confirm_review_open")
}

// HasOpenReview is whether sessionID has a review open. The host's own slots
// answer, so callers never infer this from a copy of the review views. A
// session with an open review is waiting for its verdict. The error is an
// OpenReviewUnknown.
func (h TurnReviewHost) HasOpenReview(ctx context.Context, sessionID string) (bool, error) {
	panic("unported: mj-review-host/src/review_host/host.rs TurnReviewHost::has_open_review")
}

// stopped is why the host's task no longer answers.
func (h TurnReviewHost) stopped() OpenReviewUnknown {
	panic("unported: mj-review-host/src/review_host/host.rs TurnReviewHost::stopped")
}

// FailStartupRecovery puts the host in the state a failed startup recovery
// leaves it in. For tests; compiled always, so that the daemon's tests reach
// it.
func (h TurnReviewHost) FailStartupRecovery(errorText string) {
	panic("unported: mj-review-host/src/review_host/host.rs TurnReviewHost::fail_startup_recovery")
}

// CloseChild hands a finished reviewer child to the host's closer. The host
// retries the close with backoff until it succeeds; callers must not close the
// child again themselves.
func (h TurnReviewHost) CloseChild(childSessionID string) {
	panic("unported: mj-review-host/src/review_host/host.rs TurnReviewHost::close_child")
}

// ChildEnded reports that a reviewer child's session ended (stopped,
// destroyed or failed). The daemon's record owner calls this once per such
// transition. A role that already has an outcome, and a child no open group
// tracks, are left alone.
func (h TurnReviewHost) ChildEnded(childSessionID string, reason string) {
	panic("unported: mj-review-host/src/review_host/host.rs TurnReviewHost::child_ended")
}

// ReviewerFinished reports a reviewer's handback (answer nil: it finished
// without calling handback).
func (h TurnReviewHost) ReviewerFinished(ctx context.Context, sessionID string, childSessionID string, answer *string) error {
	panic("unported: mj-review-host/src/review_host/host.rs TurnReviewHost::reviewer_finished")
}

// ReviewerEndedWithoutHandback reports that a reviewer's turn ended with no
// handback and says how the turn ended. A turn that was interrupted or
// rejected is not a reviewer that forgot to hand back, so the caller words
// the reason from the turn.
func (h TurnReviewHost) ReviewerEndedWithoutHandback(ctx context.Context, sessionID string, childSessionID string, reason string) error {
	panic("unported: mj-review-host/src/review_host/host.rs TurnReviewHost::reviewer_ended_without_handback")
}

func (h TurnReviewHost) reportReviewer(ctx context.Context, sessionID string, childSessionID string, report ReviewerReport) error {
	panic("unported: mj-review-host/src/review_host/host.rs TurnReviewHost::report_reviewer")
}

// Resolve handles a legacy serialized resolution request. Only before-push
// cancellation remains valid; ordinary turn reviews resolve themselves.
func (h TurnReviewHost) Resolve(ctx context.Context, sessionID string, resolution core.Resolution) error {
	panic("unported: mj-review-host/src/review_host/host.rs TurnReviewHost::resolve")
}

// Shutdown stops accepting review work and drains the ordered persistence
// lane before the daemon shuts its database writer down.
func (h TurnReviewHost) Shutdown(ctx context.Context) error {
	panic("unported: mj-review-host/src/review_host/host.rs TurnReviewHost::shutdown")
}

// Views is every open review, for a snapshot a surface renders: a session's
// reviews together, each with a placeholder for one still being prepared.
func (h TurnReviewHost) Views() []client.RuntimeReviewView {
	panic("unported: mj-review-host/src/review_host/host.rs TurnReviewHost::views")
}

// View is one session's review, if it has one: its first, or a placeholder
// when it has only a review in preparation.
func (h TurnReviewHost) View(sessionID string) (client.RuntimeReviewView, bool) {
	panic("unported: mj-review-host/src/review_host/host.rs TurnReviewHost::view")
}

// ViewsOf is every review of one session that a surface shows.
func (h TurnReviewHost) ViewsOf(sessionID string) []client.RuntimeReviewView {
	panic("unported: mj-review-host/src/review_host/host.rs TurnReviewHost::views_of")
}

// QuestionTarget is the reviewer child and question an elicitation id of a
// reviewer's question names, when the session's open review owns that child.
func (h TurnReviewHost) QuestionTarget(ctx context.Context, sessionID string, elicitationID string) (QuestionTarget, bool) {
	panic("unported: mj-review-host/src/review_host/host.rs TurnReviewHost::question_target")
}

// OpenReviewUnknownKind is why the host could not say whether a session has
// an open review.
type OpenReviewUnknownKind int

const (
	// OpenReviewUnknownKindRecoveryFailed: its startup recovery failed and it
	// did not restore this session. Reason says why.
	OpenReviewUnknownKindRecoveryFailed OpenReviewUnknownKind = iota
	// OpenReviewUnknownKindNotReady: its startup sweep has not finished
	// restoring reviews yet.
	OpenReviewUnknownKindNotReady
	// OpenReviewUnknownKindShuttingDown: the daemon is stopping; the next
	// daemon restores open reviews.
	OpenReviewUnknownKindShuttingDown
	// OpenReviewUnknownKindHostStopped: the host task ended while the daemon
	// was still running.
	OpenReviewUnknownKindHostStopped
)

// OpenReviewUnknown is why the host could not say whether a session has an
// open review: a kind and, for a failed recovery, its reason. It is an error
// and comparable (Rust's derived PartialEq).
type OpenReviewUnknown struct {
	Kind   OpenReviewUnknownKind
	Reason string
}

// OpenReviewUnknownRecoveryFailed is `OpenReviewUnknown::RecoveryFailed`.
func OpenReviewUnknownRecoveryFailed(reason string) OpenReviewUnknown {
	return OpenReviewUnknown{Kind: OpenReviewUnknownKindRecoveryFailed, Reason: reason}
}

// Error is Rust's Debug, which is all the enum has.
func (u OpenReviewUnknown) Error() string {
	panic("unported: mj-review-host/src/review_host/host.rs OpenReviewUnknown Debug")
}
