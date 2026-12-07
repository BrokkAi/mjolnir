// Port of mj-review-host/src/review_host/persist.rs.

package reviewhost

import (
	"fmt"
)

// BriefSkippedNotice is what the requester is told when the reviewers run
// without a brief.
func BriefSkippedNotice(reason string) string {
	return fmt.Sprintf("Review started without a relation brief: %s", reason)
}

// prepared is one preparation finished. This is the one place that decides
// whether the review may open: only now are its roots known, and nothing else
// can run between this decision and the insert into PendingOpen.
func (s *HostState) prepared(request uint64, prepared Result[Prepared]) {
	panic("unported: mj-review-host/src/review_host/persist.rs HostState::prepared")
}

// openReview opens a review that may open: allocates it, writes its durable
// marker, and holds its roots from here on.
func (s *HostState) openReview(sessionID string, prepared Prepared, cancel *CancellationToken, reply PushReply) {
	panic("unported: mj-review-host/src/review_host/persist.rs HostState::open_review")
}

func (s *HostState) StateSaved(sessionID string, completion PersistenceCompletion, result error) {
	panic("unported: mj-review-host/src/review_host/persist.rs HostState::state_saved")
}
