// Port of mj-daemon/src/daemon/activity_cleanup.rs.

// Disposable API history is reclaimed beside serving, one bounded write at a time.

package daemon

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func activityCleanupRun(ctx context.Context, cancellation context.Context) error {
	afterSeq := uint64(0)
	removed := 0
	reported := time.Now()
	slog.Info("scanning historical API activity for cleanup")
	type batch struct {
		through uint64
		deleted int
		more    bool
		err     error
	}
	for {
		if cancellation.Err() != nil {
			return nil
		}
		// Only the bounded writer job holds admission. The next daemon can
		// safely restart the scan, so draining refuses the next batch.
		work, err := core.UpgradeActivityUnlessDraining("API activity history cleanup")
		if err != nil {
			return nil
		}
		after := afterSeq
		pruned, err := core.SpawnBlocking(func() batch {
			defer work.Release()
			through, deleted, more, err := store.PruneAPIActivityEvents(after)
			return batch{through: through, deleted: deleted, more: more, err: err}
		}).Join(ctx)
		if err != nil {
			return fmt.Errorf("API activity cleanup task failed: %w", err)
		}
		if pruned.err != nil {
			return pruned.err
		}
		if !pruned.more {
			slog.Info("historical API activity cleanup finished", "removed", removed)
			return nil
		}
		afterSeq = pruned.through
		removed += pruned.deleted
		if time.Since(reported) >= 5*time.Second {
			slog.Debug("historical API activity cleanup in progress", "removed", removed, "through", pruned.through)
			reported = time.Now()
		}
		select {
		case <-cancellation.Done():
			return nil
		case <-time.After(25 * time.Millisecond):
		}
	}
}
