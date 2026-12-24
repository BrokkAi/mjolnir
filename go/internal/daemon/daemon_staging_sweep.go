package daemon

import (
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/workerlaunch"
)

// leftoverStaging lists the staging directories (core.CreateSecretStaging) of
// earlier daemons. The daemon calls it while it owns the store and before it
// stages anything itself, so every directory listed belonged to a daemon that
// is gone.
func leftoverStaging() []string {
	directory := core.CurrentDataLayout().StagingDir()
	entries, err := os.ReadDir(directory)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			slog.Warn("could not list what an earlier daemon staged; the next start tries again",
				"path", directory, "error", err)
		}
		return nil
	}
	leftovers := make([]string, 0, len(entries))
	for _, entry := range entries {
		leftovers = append(leftovers, filepath.Join(directory, entry.Name()))
	}
	return leftovers
}

// removeLeftoverStaging removes each of leftovers once no running process
// names it. A worker that an earlier daemon started on a staged directory
// stops when that daemon dies, but it can still be stopping when this daemon
// starts, and would recreate what was removed under it. Cancelling ctx ends
// the wait; the next start removes the rest.
func removeLeftoverStaging(ctx context.Context, executor core.CommandExecutor, leftovers []string) {
	if len(leftovers) == 0 {
		return
	}
	started, count := time.Now(), len(leftovers)
	for delay := time.Second; ; delay = min(2*delay, time.Minute) {
		running, ok := workerlaunch.RunningProcessArguments(executor)
		if !ok {
			slog.Warn("left what an earlier daemon staged in place; the next start tries again", "count", len(leftovers))
			return
		}
		leftovers = slices.DeleteFunc(leftovers, func(path string) bool {
			if slices.ContainsFunc(running, func(arguments string) bool { return strings.Contains(arguments, path) }) {
				return false
			}
			core.RemoveAllLeftover(path, core.LeftoverSecret)
			return true
		})
		if len(leftovers) == 0 {
			slog.Info("cleared what an earlier daemon staged", "count", count, "elapsed", time.Since(started))
			return
		}
		slog.Debug("a process still uses what an earlier daemon staged", "count", len(leftovers), "retry_in", delay)
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
	}
}
