package daemon

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"slices"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/workerlaunch"
)

// A cleanup can fail in a different process, and a user can remove a
// leftover by hand. Neither changes the store or necessarily changes the
// staging root's mtime (an existing lease can just become unlocked).
func (r *RuntimeState) removeLeftoverStaging(ctx context.Context, sweep stagingSweep) {
	for ctx.Err() == nil {
		sweep.scan(ctx, r)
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
	inspect func() (core.SecretStagingInventory, error)
	check   func(core.CommandExecutor, []string) ([]string, []string, error)
	remove  func(string, core.Leftover) bool

	// A failed removal is retried only on the next daemon start.
	unremoved map[string]bool
	lastErr   string
}

func newStagingSweep() stagingSweep {
	return stagingSweep{
		inspect:   core.InspectSecretStaging,
		check:     workerlaunch.CheckStagingChildren,
		remove:    core.RemoveAllLeftover,
		unremoved: make(map[string]bool),
	}
}

// Publish confirmed failures before waiting on unrelated I/O. Only this
// loop changes the warning or remembers failures across passes.
func (s *stagingSweep) scan(ctx context.Context, r *RuntimeState) {
	staging, inspectErr := blockingTask(ctx, "inspect private staging", s.inspect)
	if ctx.Err() != nil {
		return
	}
	paths := append(staging.Dead, staging.Legacy...)
	var leftover string
	if len(staging.Failed) > 0 {
		leftover = staging.Failed[0]
	} else {
		// Keep a known failure visible while checking the other paths.
		for _, path := range paths {
			if s.unremoved[path] {
				leftover = path
				break
			}
		}
	}
	if leftover != "" || inspectErr != nil {
		r.publishStagingWarning(leftover, inspectErr)
	}

	var unused []string
	var childErr error
	if len(paths) > 0 {
		deadline := 15 * time.Second
		check := s.check
		unused, childErr = processProbe(ctx, &deadline, func(probe *core.CancellableProcessExecutor) ([]string, error) {
			unused, _, err := check(probe, paths)
			return unused, err
		})
		if ctx.Err() != nil {
			return
		}
	}
	err := errors.Join(inspectErr, childErr)
	if childErr != nil && leftover == "" {
		r.publishStagingWarning("", err)
	}
	s.logInspectionError(err)

	started, removed := time.Now(), 0
	remove := s.remove
	for _, path := range unused {
		if ctx.Err() != nil {
			return
		}
		if !s.unremoved[path] {
			// Only this verified dead path can outlive cancellation.
			gone, removeErr := blockingTask(ctx, "remove private staging", func() (bool, error) {
				return remove(path, core.LeftoverSecret), nil
			})
			if ctx.Err() != nil {
				return
			}
			if removeErr != nil {
				slog.Error("could not remove private staging", "path", path, "error", removeErr)
			}
			if gone {
				removed++
				continue
			}
			s.unremoved[path] = true
		}
		if leftover == "" {
			leftover = path
			r.publishStagingWarning(leftover, err)
		}
	}
	if ctx.Err() != nil {
		return
	}
	if err == nil {
		// Only a complete inventory can retire a previous failure.
		maps.DeleteFunc(s.unremoved, func(path string, _ bool) bool { return !slices.Contains(paths, path) })
	}
	if removed > 0 {
		slog.Info("cleared private staging", "count", removed, "elapsed", time.Since(started))
	}
	r.publishStagingWarning(leftover, err)
}

func (s *stagingSweep) logInspectionError(err error) {
	var errText string
	if err != nil {
		errText = err.Error()
	}
	if errText != "" && errText != s.lastErr {
		slog.Warn("could not check all private staging; the daemon will check again", "error", err)
	}
	s.lastErr = errText
}
