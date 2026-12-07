// Port of mj-daemon/src/daemon/notices.rs.

// Delivery of durable failure notices to whichever worker is available.

package daemon

import (
	"context"
	"time"
)

// How long one delivery opportunity waits for a worker replacement. A notice
// that misses this window stays in the store; the next lifecycle completion
// for its session starts another opportunity.
const deliveryAttempts int = 8

const initialBackoff time.Duration = 200 * time.Millisecond

const maxBackoff time.Duration = 2 * time.Second

// Start a best-effort delivery round for one session. Safe to call any number
// of times: command IDs are stable, the relay deduplicates them, and deleting
// an already-delivered row succeeds.
func spawnPendingNoticeDelivery(state *RuntimeState, sessionID string) {
	panic("unported: mj-daemon/src/daemon/notices.rs spawn_pending_notice_delivery")
}

// Record every notice this session still owes the conversation. The session
// manager is absent while the session is stopped, suspended, or between
// workers; the attempt then leaves the rows untouched for a later round.
func deliverPendingNoticesWith(ctx context.Context, state *RuntimeState, sessionID string, attempts int) {
	panic("unported: mj-daemon/src/daemon/notices.rs deliver_pending_notices_with")
}

// Resume delivery for notices left by an earlier daemon. Workers reattach
// asynchronously after startup; each session's bounded rounds cover that
// window and leave the rest to the next lifecycle completion.
func restorePendingSessionNotices(ctx context.Context, state *RuntimeState) error {
	panic("unported: mj-daemon/src/daemon/notices.rs restore_pending_session_notices")
}
