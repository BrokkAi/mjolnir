// Port of mj-daemon/src/daemon/activity_cleanup.rs.

// Rows that nothing reads again are reclaimed beside serving, one bounded write at a time.

package daemon

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// startupStepCleanupBatch is how many steps one write reads. Removing all of
// them takes about 30 ms, measured on a store with 264,336 leftover steps.
const startupStepCleanupBatch = 500

func storeCleanupRun(ctx context.Context, cancellation context.Context) {
	if core.UpgradeWaitForStartupRecovery(cancellation) != nil {
		return
	}
	var steps store.StartupStepCursor
	for _, cleanup := range []struct {
		// name is also the label of the handoff admission each batch holds.
		name  string
		batch func() (removed int, more bool, err error)
	}{
		{"startup steps of deleted sessions cleanup", func() (int, bool, error) {
			next, removed, err := store.PruneOrphanedStartupSteps(steps, startupStepCleanupBatch)
			if next != nil {
				steps = *next
			}
			return removed, next != nil, err
		}},
		{"API activity history cleanup", func() (int, bool, error) {
			_, removed, more, err := store.PruneAPIActivityEvents()
			return removed, more, err
		}},
	} {
		if err := cleanUpInBatches(ctx, cancellation, cleanup.name, cleanup.batch); err != nil {
			slog.Warn("store cleanup stopped; the next daemon will retry", "cleanup", cleanup.name, "error", alternateText(err))
		}
	}
}

func cleanUpInBatches(ctx context.Context, cancellation context.Context, name string, remove func() (removed int, more bool, err error)) error {
	total := 0
	reported := time.Now()
	type batch struct {
		removed int
		more    bool
		err     error
	}
	for {
		if cancellation.Err() != nil {
			return nil
		}
		// Only the bounded writer job holds admission. The next daemon can
		// resume the scan, so draining refuses the next batch.
		work, err := core.UpgradeActivityUnlessDraining(name)
		if err != nil {
			return nil
		}
		done, err := core.SpawnBlocking(func() batch {
			defer work.Release()
			removed, more, err := remove()
			return batch{removed: removed, more: more, err: err}
		}).Join(ctx)
		if err != nil {
			return fmt.Errorf("cleanup task failed: %w", err)
		}
		if done.err != nil {
			return done.err
		}
		if !done.more {
			if total > 0 {
				slog.Info("store cleanup finished", "cleanup", name, "removed", total)
			}
			return nil
		}
		total += done.removed
		if time.Since(reported) >= 5*time.Second {
			slog.Debug("store cleanup in progress", "cleanup", name, "removed", total)
			reported = time.Now()
		}
		select {
		case <-cancellation.Done():
			return nil
		case <-time.After(25 * time.Millisecond):
		}
	}
}
