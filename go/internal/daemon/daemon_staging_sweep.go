package daemon

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/workerlaunch"
)

// A cleanup can fail in a different process, and a user can remove a
// leftover by hand. Neither changes the store or necessarily changes the
// staging root's mtime (an existing lease can just become unlocked).
func (r *RuntimeState) removeLeftoverStaging(ctx context.Context, executor core.CommandExecutor) {
	var sweep stagingSweep
	for ctx.Err() == nil {
		path, err := sweep.scan(executor)
		r.publishStagingWarning(path, err)
		select {
		case <-ctx.Done():
			return
		case <-time.After(5 * time.Second):
		}
	}
}

// Only this task writes the warning. The feed can retain the immutable
// words for as long as a client holds a snapshot.
func (r *RuntimeState) publishStagingWarning(path string, err error) {
	var next *l10n.Message
	switch {
	case path != "":
		next = new(l10n.Msg("Run `%s` to check temporary private data left at %s.", core.MjCommand("doctor"), path))
	case err != nil:
		next = new(l10n.Msg("Could not check temporary private data. Run `%s`.", core.MjCommand("doctor")))
	}
	previous := r.stagingWarning.Load()
	if previous == next || previous != nil && next != nil && previous.English() == next.English() {
		return
	}
	r.stagingWarning.Store(next)
	r.publishRevision()
}

type stagingSweep struct {
	// Do not repeat a failed removal (or its ERROR log) on each poll.
	// Retain only failures still present in the latest disk inventory.
	unremoved map[string]bool
	lastErr   string
}

func (s *stagingSweep) scan(executor core.CommandExecutor) (string, error) {
	started, removed := time.Now(), 0
	staging, err := core.InspectSecretStaging()
	// We own the store, so only a surviving child can still be using
	// an older daemon's staging directory.
	paths := append(staging.Dead, staging.Legacy...)
	unused, _, childErr := workerlaunch.CheckStagingChildren(executor, paths)
	var next map[string]bool
	var leftover string
	for _, path := range unused {
		if !s.unremoved[path] && core.RemoveAllLeftover(path, core.LeftoverSecret) {
			removed++
			continue
		}
		if next == nil {
			next = make(map[string]bool)
		}
		next[path] = true
		if leftover == "" {
			leftover = path
		}
	}
	s.unremoved = next
	if removed > 0 {
		slog.Info("cleared private staging", "count", removed, "elapsed", time.Since(started))
	}
	// A live owner released its lease but could not remove the payload.
	// Report it without deleting it. Doctor lists every affected path.
	if len(staging.Failed) > 0 {
		leftover = staging.Failed[0]
	}
	// An inspection failure can change while the same leftover remains visible.
	err = errors.Join(err, childErr)
	var errText string
	if err != nil {
		errText = err.Error()
	}
	if errText != "" && errText != s.lastErr {
		slog.Warn("could not check all private staging; the daemon will check again", "error", err)
	}
	s.lastErr = errText
	return leftover, err
}
