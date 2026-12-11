// Port of mj-controller/src/controller/checkpoint/persist.rs.

package controller

import (
	"fmt"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func (c *Controller) persistFailedCheckpointStateOrRestore(sessionID string, previous *core.SessionRecord, primary error) error {
	if err := c.persistSessionState(sessionID); err != nil {
		return c.restorePriorSessionAfterPersistenceFailure(
			sessionID,
			previous,
			&core.CleanupError{Message: fmt.Sprintf("failed to persist the checkpoint rollback state: %v: %s", err, primary), Wrapped: primary, Primary: primary, Cleanup: err},
		)
	}
	return primary
}
