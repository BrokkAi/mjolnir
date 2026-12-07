// Port of mj-review-host/src/review_host/recovery.rs.

package reviewhost

import (
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// RestoreGroup reattaches durable reviewer work without waiting for a worker
// turn. The error is the reason the stored group cannot be restored.
func (s *HostState) RestoreGroup(sessionID string, open core.OpenReview) error {
	panic("unported: mj-review-host/src/review_host/recovery.rs HostState::restore_group")
}
