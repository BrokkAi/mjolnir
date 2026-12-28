package daemon

import (
	"context"
	"log/slog"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/workerlaunch"
)

// Retry while children of an earlier process are still stopping. A failed
// removal is reported once and left for the next daemon start.
func removeLeftoverStaging(ctx context.Context, executor core.CommandExecutor) {
	started, removed := time.Now(), 0
	staging, err := core.InspectSecretStaging()
	if err != nil {
		slog.Warn("could not check all private staging; the next start tries again", "error", err)
	}
	// We own the store, so only a surviving child can still be using
	// an older daemon's staging directory.
	paths := append(staging.Dead, staging.Legacy...)
	for delay := time.Second; ; delay = min(2*delay, time.Minute) {
		unused, busy, err := workerlaunch.CheckStagingChildren(executor, paths)
		if err != nil {
			slog.Warn("could not check all private staging; the next start tries again", "error", err)
		}
		for _, path := range unused {
			if core.RemoveAllLeftover(path, core.LeftoverSecret) {
				removed++
			}
		}
		paths = busy
		if len(paths) == 0 {
			if removed > 0 {
				slog.Info("cleared private staging", "count", removed, "elapsed", time.Since(started))
			}
			return
		}
		slog.Debug("a process still uses private staging", "retry_in", delay)
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
	}
}
