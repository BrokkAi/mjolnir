// Port of mj-review-host/src/review_host/dispatch.rs.

package reviewhost

import (
	"context"
)

// Handle processes one event and reports true once shutdown has drained
// persistence and the host loop may stop.
func (s *HostState) Handle(ctx context.Context, event HostEvent) bool {
	panic("unported: mj-review-host/src/review_host/dispatch.rs HostState::handle")
}

func (s *HostState) dispatch(ctx context.Context, event HostEvent) bool {
	panic("unported: mj-review-host/src/review_host/dispatch.rs HostState::dispatch")
}

func (s *HostState) handleWithoutStartupFailure(ctx context.Context, event HostEvent) bool {
	panic("unported: mj-review-host/src/review_host/dispatch.rs HostState::handle_without_startup_failure")
}

// Step applies one asynchronous result to the review that asked for it.
func (s *HostState) Step(sessionID string, epoch uint64, step ReviewStep) {
	panic("unported: mj-review-host/src/review_host/dispatch.rs HostState::step")
}

// DropReviewIfOwnerGone is the one decision for "the requester is gone",
// asked after any save of this review's state fails: the real store refuses
// every such save once the session's record is deleted. A record that is
// definitely gone ends the review through ReviewStepOwnerGone; otherwise,
// including when the lookup fails, otherwise (nil for none) is applied and the
// caller's own retry stands. The lookup runs off the host loop.
func (s *HostState) DropReviewIfOwnerGone(sessionID string, epoch uint64, otherwise ReviewStep) {
	panic("unported: mj-review-host/src/review_host/dispatch.rs HostState::drop_review_if_owner_gone")
}

// RetainSessions releases the retained last-view for every session no longer
// in the live set, so a stopped or destroyed session's MaterializedSession
// (its full transcript) does not linger. The in-flight review state in
// `reviews`/`closing` is separate and keeps its own lifetime.
func (s *HostState) RetainSessions(live map[string]struct{}) {
	panic("unported: mj-review-host/src/review_host/dispatch.rs HostState::retain_sessions")
}
