// Port of mj-review-host/src/review_host/begin.rs.

package reviewhost

import (
	"context"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
)

// ConfirmReviewOpen answers a `RequestReview` caller once this session's
// worker journals that a review is open.
//
// Every publication goes through this host, so this is where an in-flight
// close is ordered before the new open: the caller waits for the close to
// finish and for `SetReviewOpen { open: true }` to commit.
func (s *HostState) ConfirmReviewOpen(sessionID string, reply *sessionruntime.OneshotSender[struct{}]) {
	panic("unported: mj-review-host/src/review_host/begin.rs HostState::confirm_review_open")
}

// DesiredReviewOpen is whether this session's worker should consider a review
// open.
//
// This is the host's own HasOpenWork view plus startup: until the
// interrupted-review sweep ends, a worker must not settle a handback locally,
// because a review may exist that has not been restored yet.
func (s *HostState) DesiredReviewOpen(sessionID string) bool {
	panic("unported: mj-review-host/src/review_host/begin.rs HostState::desired_review_open")
}

// SyncAllReviewOpen publishes the desired value for every session whose
// worker reports a different one. Cheap when nothing differs.
func (s *HostState) SyncAllReviewOpen() {
	panic("unported: mj-review-host/src/review_host/begin.rs HostState::sync_all_review_open")
}

// SyncReviewOpen publishes `review_open` to one protocol-101 worker when the
// worker's last view disagrees with what the host wants.
//
// A submission that never arrives is retried by the next view that still
// disagrees; nothing here blocks the host's task, and a disconnected worker is
// never an error.
func (s *HostState) SyncReviewOpen(sessionID string) {
	panic("unported: mj-review-host/src/review_host/begin.rs HostState::sync_review_open")
}

// publishReviewOpen submits and confirms one `SetReviewOpen` on the session's
// own relay connection.
func publishReviewOpen(ctx context.Context, control sessionruntime.SessionManagerControl, sessionID string, open bool) error {
	panic("unported: mj-review-host/src/review_host/begin.rs publish_review_open")
}

// Observe records one session's view for reviewer-child questions and
// recovery.
func (s *HostState) Observe(sessionID string, snapshot *core.MaterializedSession, protocol *uint32) {
	panic("unported: mj-review-host/src/review_host/begin.rs HostState::observe")
}

func (s *HostState) BeginPush(sessionID string, scope ReviewScope, reply PushReply) {
	panic("unported: mj-review-host/src/review_host/begin.rs HostState::begin_push")
}

// SpawnPreparation prepares the review that request asked for: captures its
// change and chooses its reviewers, then tells the host, which decides whether
// it may open.
func (s *HostState) SpawnPreparation(request uint64, sessionID string, scope ReviewScope, cancel *CancellationToken, config core.ReviewConfig) {
	panic("unported: mj-review-host/src/review_host/begin.rs HostState::spawn_preparation")
}

// AcceptedReview is what the caller of an accepted review is told: the
// repositories it covers (a JSON object in jsonvalue's representation).
func AcceptedReview(captured []core.RepoDelta) any {
	panic("unported: mj-review-host/src/review_host/begin.rs accepted_review")
}

// runReviewOff accepts a review request from a session whose review is off.
// It performs no review; it only records the current trees as allowed to
// push, after the host agrees that no open review owns them.
func runReviewOff(ctx context.Context, control sessionruntime.SessionManagerControl, link OperationLink, sessionID string, scope ReviewScope) (any, error) {
	panic("unported: mj-review-host/src/review_host/begin.rs run_review_off")
}

// ResolveConfirmOpenWaiters resolves every `RequestReview` caller waiting for
// this session's open.
func ResolveConfirmOpenWaiters(sync *ReviewOpenSync) {
	panic("unported: mj-review-host/src/review_host/begin.rs resolve_confirm_open_waiters")
}
