// Port of mj-review-host/src/review_host/notices.rs.

package reviewhost

import (
	"context"

	"github.com/BrokkAi/mjolnir/go/internal/client"
)

// RecordNotice puts one controller-authored line into the session's
// conversation, so a resolution is visible on every surface rather than in
// one UI's notice bar.
func (s *HostState) RecordNotice(sessionID string, text string) {
	panic("unported: mj-review-host/src/review_host/notices.rs HostState::record_notice")
}

// ReviewStep runs one reviewer action for the default role and feeds its
// outcome back to the review that asked for it.
func (s *HostState) ReviewStep(key ReviewKey, action client.ReviewerAction, intoStep func(Result[client.ReviewerOutcome]) ReviewStep) {
	panic("unported: mj-review-host/src/review_host/notices.rs HostState::review_step")
}

// SpawnReviewer runs one reviewer action and hands its outcome to intoEvent,
// which returns the event to send the host, or nil for none.
func (s *HostState) SpawnReviewer(sessionID string, role *string, action client.ReviewerAction, intoEvent func(Result[client.ReviewerOutcome]) HostEvent) {
	panic("unported: mj-review-host/src/review_host/notices.rs HostState::spawn_reviewer")
}

// Publish republishes what surfaces read: one view for each of the session's
// open reviews, and a placeholder for each preparation and operation in
// flight. Called after every state change, so a snapshot poll and a phone
// request see the same reviews.
func (s *HostState) Publish(sessionID string) {
	panic("unported: mj-review-host/src/review_host/notices.rs HostState::publish")
}

// Shutdown stops the host's work and drains the persistence lane; the error
// is why the lane did not end cleanly.
func (s *HostState) Shutdown(ctx context.Context) error {
	panic("unported: mj-review-host/src/review_host/notices.rs HostState::shutdown")
}
