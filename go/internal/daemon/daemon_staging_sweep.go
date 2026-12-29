package daemon

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/workerlaunch"
)

// A cleanup can fail in a different process, and a user can remove a
// leftover by hand. Neither changes the store or necessarily changes the
// staging root's mtime (an existing lease can just become unlocked).
func (r *RuntimeState) removeLeftoverStaging(ctx context.Context, executor core.CommandExecutor, remove func(string, core.Leftover) bool) {
	var sweep stagingSweep
	for ctx.Err() == nil {
		path, err := sweep.scan(ctx, executor, remove)
		if ctx.Err() != nil {
			return
		}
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
	// Only a complete inventory can retire a previous failure.
	unremoved map[string]bool
	lastErr   string
}

type stagingResult struct {
	unremoved map[string]bool
	leftover  string
	removed   int
}

func (s *stagingSweep) scan(ctx context.Context, executor core.CommandExecutor, remove func(string, core.Leftover) bool) (string, error) {
	started := time.Now()
	previous := maps.Clone(s.unremoved)
	deadline := 15 * time.Second
	// A blocked pass may outlive shutdown. It can finish removing a dead
	// owner's unique path, but only the joined loop updates daemon state.
	result, err := processProbe(ctx, &deadline, func(probe *core.CancellableProcessExecutor) (stagingResult, error) {
		var next stagingResult
		staging, err := core.InspectSecretStaging()
		if ctx.Err() != nil {
			return next, nil
		}
		if executor == nil {
			executor = probe
		}
		// Only a surviving child can still use an older daemon's staging.
		paths := append(staging.Dead, staging.Legacy...)
		unused, _, childErr := workerlaunch.CheckStagingChildren(executor, paths)
		for _, path := range unused {
			if ctx.Err() != nil {
				return next, nil
			}
			if !previous[path] && remove(path, core.LeftoverSecret) {
				next.removed++
				continue
			}
			if next.unremoved == nil {
				next.unremoved = make(map[string]bool)
			}
			next.unremoved[path] = true
			if next.leftover == "" {
				next.leftover = path
			}
		}
		// Report failed cleanup by a live owner without deleting its files.
		if len(staging.Failed) > 0 {
			next.leftover = staging.Failed[0]
		}
		return next, errors.Join(err, childErr)
	})
	if ctx.Err() != nil {
		return "", nil
	}
	if err != nil && s.unremoved != nil {
		maps.Copy(s.unremoved, result.unremoved)
	} else {
		s.unremoved = result.unremoved
	}
	if result.removed > 0 {
		slog.Info("cleared private staging", "count", result.removed, "elapsed", time.Since(started))
	}
	// An inspection failure can change while the same leftover remains visible.
	var errText string
	if err != nil {
		errText = err.Error()
	}
	if errText != "" && errText != s.lastErr {
		slog.Warn("could not check all private staging; the daemon will check again", "error", err)
	}
	s.lastErr = errText
	return result.leftover, err
}
