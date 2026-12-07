// Port of mj-review-host/src/review_host/resolve.rs.

package reviewhost

import (
	"context"
	"sync"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
)

// Resolve cancels every review of the session, and every preparation of one.
// The error says why nothing was cancelled.
func (s *HostState) Resolve(sessionID string, resolution core.Resolution) error {
	panic("unported: mj-review-host/src/review_host/resolve.rs HostState::resolve")
}

func (s *HostState) cancelReview(key ReviewKey) error {
	panic("unported: mj-review-host/src/review_host/resolve.rs HostState::cancel_review")
}

// Fail ends a review that cannot continue without advancing its baseline.
func (s *HostState) Fail(key ReviewKey, message string) {
	panic("unported: mj-review-host/src/review_host/resolve.rs HostState::fail")
}

func (s *HostState) Run(key ReviewKey, requests []core.ReviewRequest) {
	panic("unported: mj-review-host/src/review_host/resolve.rs HostState::run")
}

// finishPush: the host owns verdict delivery; the driver still owns review
// classification. Delivery has two steps. The worker records an approved tree
// in a task; the host then decides what the session's state becomes and
// queues the one durable write that ends the review. It reports whether the
// review is finishing.
func (s *HostState) finishPush(key ReviewKey, requests []core.ReviewRequest) bool {
	panic("unported: mj-review-host/src/review_host/resolve.rs HostState::finish_push")
}

// Deliver: the worker answered for a verdict's approval. Decides what the
// session's state becomes and queues the durable write that ends the review:
// its verdict messages and the row without it, in one step.
func (s *HostState) Deliver(key ReviewKey, approval Approval) {
	panic("unported: mj-review-host/src/review_host/resolve.rs HostState::deliver")
}

// DeliveryFailed: a delivery step did not finish. The review stays open with
// its group stored, and delivery tries again, unless the requester is gone.
func (s *HostState) DeliveryFailed(key ReviewKey, errorText string) {
	panic("unported: mj-review-host/src/review_host/resolve.rs HostState::delivery_failed")
}

func (s *HostState) RetryPushDelivery(key ReviewKey, errorText string) {
	panic("unported: mj-review-host/src/review_host/resolve.rs HostState::retry_push_delivery")
}

// verdictEvents are the messages that tell the requester what a review
// decided, one per repository.
func verdictEvents(owner string, reviewID string, deltas []core.RepoDelta, verdict core.ReviewVerdict, state *core.TurnReviewState) []core.MailboxEvent {
	panic("unported: mj-review-host/src/review_host/resolve.rs verdict_events")
}

// RecordApproval is the worker's part of a verdict: record an approved tree as
// reviewed. A worker that refuses it for good turns the verdict into a
// failure.
func RecordApproval(ctx context.Context, completion PushCompletion) (Approval, error) {
	panic("unported: mj-review-host/src/review_host/resolve.rs record_approval")
}

// CommitDelivery is the durable end of a verdict, in one admitted step: the
// messages that carry it, then the row the host composed without this review.
// The host already took the delivery's commit, so a cancellation can no longer
// stop it.
func CommitDelivery(ctx context.Context, environment ReviewEnvironment, commit DeliveryCommit) (core.ReviewVerdict, error) {
	panic("unported: mj-review-host/src/review_host/resolve.rs commit_delivery")
}

// PushAction sends one reviewer action to the session's worker.
func PushAction(ctx context.Context, control sessionruntime.SessionManagerControl, session string, action client.ReviewerAction) (client.ReviewerOutcome, error) {
	panic("unported: mj-review-host/src/review_host/resolve.rs push_action")
}

// deliveryPhase is where a verdict's delivery is.
type deliveryPhase int

const (
	deliveryPhasePending deliveryPhase = iota
	// deliveryPhaseRecording: the worker is recording the approval; token
	// cancels the wait.
	deliveryPhaseRecording
	deliveryPhaseCommitting
	deliveryPhaseCancelled
)

// Delivery is the transition to committing and user cancellation sharing one
// decision point. Once committing starts there is no worker wait left to
// cancel. The zero value is a delivery in its first phase.
type Delivery struct {
	mu    sync.Mutex
	phase deliveryPhase
	// token is the recording phase's cancellation.
	token *CancellationToken
}

func (d *Delivery) cancellation() *CancellationToken {
	panic("unported: mj-review-host/src/review_host/resolve.rs Delivery::cancellation")
}

func (d *Delivery) beginCommit() bool {
	panic("unported: mj-review-host/src/review_host/resolve.rs Delivery::begin_commit")
}

func (d *Delivery) retry() {
	panic("unported: mj-review-host/src/review_host/resolve.rs Delivery::retry")
}

// Cancel stops the wait for the worker, and reports false when the delivery
// is already committing and cannot be cancelled.
func (d *Delivery) Cancel() bool {
	panic("unported: mj-review-host/src/review_host/resolve.rs Delivery::cancel")
}
