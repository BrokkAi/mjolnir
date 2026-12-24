package daemon

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// Only while holding the daemon store lock and before starting recovery can
// absence mean an interrupted rename or a completed removal with certainty.
func forgetAbsentTreeRemovals() error {
	paths, err := store.ListPendingTreeRemovals()
	if err != nil {
		return err
	}
	for _, path := range paths {
		if _, err := os.Lstat(path); os.IsNotExist(err) {
			if err := store.ForgetTreeRemoval(path); err != nil {
				return err
			}
		}
	}
	return nil
}

func (r *RuntimeState) runTreeRemovals(ctx context.Context, remove func(context.Context, string) error) error {
	failed := make(map[string]bool)
	controller.TreeRetired.NotifyOne()
	for controller.TreeRetired.Notified(ctx) == nil {
		paths, err := store.ListPendingTreeRemovals()
		if err != nil {
			if ctx.Err() == nil {
				slog.Warn("could not list pending tree removals, will retry on next wake", "error", err)
			}
			continue
		}
		for _, path := range paths {
			if ctx.Err() != nil {
				return nil
			}
			if failed[path] {
				continue
			}
			if err := remove(ctx, path); err != nil && ctx.Err() == nil {
				failed[path] = true
				slog.Warn("could not delete retired clone, will retry on daemon startup", "path", path, "error", err)
				r.pushNoticef("", "Could not delete %s: %v. Mjolnir will try again when the daemon restarts.", path, err)
			}
		}
	}
	return nil
}

func removeRetiredTree(ctx context.Context, path string) error {
	start := time.Now()
	target := core.ManagedWorktreeTargetLocal{}
	removed, err := targets.RemoveTreeOnManagedTarget(core.ProcessExecutor{}, target, path, "delete retired clone")
	// An absent tree may still be between recording and rename.
	if err != nil || !removed || ctx.Err() != nil {
		return err
	}
	clones := filepath.Dir(path)
	if err := targets.RemoveEmptyDirectoriesOnManagedTarget(core.ProcessExecutor{}, target, clones, filepath.Dir(clones)); err != nil {
		return err
	}
	if err := store.ForgetTreeRemoval(path); err != nil {
		return err
	}
	slog.Info("deleted retired clone", "path", path, "elapsed_ms", time.Since(start).Milliseconds())
	return nil
}
