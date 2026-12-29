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
		path, err := sweep.scan(ctx, executor)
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
	// Retain only failures still present in the latest disk inventory.
	unremoved map[string]bool
	lastErr   string
}

type stagingInspection struct {
	unused []string
	failed []string
}

func (s *stagingSweep) scan(ctx context.Context, executor core.CommandExecutor) (string, error) {
	started, removed := time.Now(), 0
	// Shutdown may abandon a blocked read. Only the joined sweep can
	// remove files or publish results while this daemon owns the store.
	deadline := 15 * time.Second
	inspection, err := processProbe(ctx, &deadline, func(probe *core.CancellableProcessExecutor) (stagingInspection, error) {
		staging, err := core.InspectSecretStaging()
		if ctx.Err() != nil {
			return stagingInspection{}, nil
		}
		if executor == nil {
			executor = probe
		}
		// Only a surviving child can still use an older daemon's staging.
		paths := append(staging.Dead, staging.Legacy...)
		unused, _, childErr := workerlaunch.CheckStagingChildren(executor, paths)
		return stagingInspection{unused: unused, failed: staging.Failed}, errors.Join(err, childErr)
	})
	var next map[string]bool
	var leftover string
	for _, path := range inspection.unused {
		if ctx.Err() != nil {
			return "", nil
		}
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
	if ctx.Err() != nil {
		return "", nil
	}
	s.unremoved = next
	if removed > 0 {
		slog.Info("cleared private staging", "count", removed, "elapsed", time.Since(started))
	}
	// A live owner released its lease but could not remove the payload.
	// Report it without deleting it. Doctor lists every affected path.
	if len(inspection.failed) > 0 {
		leftover = inspection.failed[0]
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
	return leftover, err
}
