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
	directory, err := core.SecretStagingDir()
	if err != nil {
		slog.Warn("could not locate what an earlier daemon staged; the next start tries again", "error", err)
		return nil
	}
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
	started, removed := time.Now(), 0
	for delay := time.Second; ; delay = min(2*delay, time.Minute) {
		running, ok := workerlaunch.RunningProcessArguments(executor)
		if !ok {
			slog.Warn("left what an earlier daemon staged in place; the next start tries again", "count", len(leftovers))
			return
		}
		leftovers = slices.DeleteFunc(leftovers, func(path string) bool {
			// The earlier daemon may have spelled the data directory in another
			// way, through a link for example. The random name is the same.
			name := filepath.Join(filepath.Base(filepath.Dir(path)), filepath.Base(path))
			if slices.ContainsFunc(running, func(arguments string) bool { return strings.Contains(arguments, name) }) {
				return false
			}
			// A failure is reported there, and the next start tries again.
			if core.RemoveAllLeftover(path, core.LeftoverSecret) {
				removed++
			}
			return true
		})
		if len(leftovers) == 0 {
			if removed > 0 {
				slog.Info("cleared what an earlier daemon staged", "count", removed, "elapsed", time.Since(started))
			}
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
