// Port of mj-review-host/src/review_host/slots.rs.

package reviewhost

import (
	"github.com/BrokkAi/mjolnir/go/internal/client"
)

// Roots are the roots the review owns until it is dropped. They come from the
// capture, which outlives the stored group, so closing a review does not
// release its roots before the host counts the close.
func (s *ReviewSlot) Roots() []string {
	panic("unported: mj-review-host/src/review_host/slots.rs ReviewSlot::roots")
}

func (s *ReviewSlot) SyncGroup() {
	panic("unported: mj-review-host/src/review_host/slots.rs ReviewSlot::sync_group")
}

func (s *ReviewSlot) View(sessionID string, reviewID string) client.RuntimeReviewView {
	panic("unported: mj-review-host/src/review_host/slots.rs ReviewSlot::view")
}

// Answer tells the caller of `request_review` how its review went: what was
// accepted, or why not (a StartRefusal). A nil reply (no caller) does
// nothing.
func Answer(reply *OpenReply, result error) {
	panic("unported: mj-review-host/src/review_host/slots.rs answer")
}

// Unexpected words an outcome the host did not ask for.
func Unexpected(outcome Result[client.ReviewerOutcome]) string {
	panic("unported: mj-review-host/src/review_host/slots.rs unexpected")
}
