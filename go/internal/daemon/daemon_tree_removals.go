package daemon

import (
	"context"
	"log/slog"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// runTreeRemovals deletes the trees an earlier daemon left (inherited) and
// each tree a rename hands over. Every path names a finished rename, or one
// that an earlier daemon never made, so an absent tree needs no more work.
func (r *RuntimeState) runTreeRemovals(ctx context.Context, inherited []string, remove func(context.Context, string) error) error {
	start := func(path string) {
		goLogged("retired clone removal", func() {
			if err := remove(ctx, path); err != nil && ctx.Err() == nil {
				slog.Warn("could not delete retired clone, will retry on daemon startup", "path", path, "error", err)
				r.pushNoticef("", "Could not delete %s: %v. Mjolnir will try again when the daemon restarts.", path, err)
			}
		})
	}
	for _, path := range inherited {
		start(path)
	}
	for {
		path, ok := controller.RetiredTrees.Recv(ctx)
		if !ok {
			return nil
		}
		start(path)
	}
}

// removeRetiredTree touches only path. Its parent stays even when empty: a
// Resume can be about to create a clone in it.
func removeRetiredTree(ctx context.Context, path string) error {
	start := time.Now()
	removed, err := targets.RemoveTreeOnManagedTarget(core.ProcessExecutor{}, core.ManagedWorktreeTargetLocal{}, path, "delete retired clone")
	if err != nil || ctx.Err() != nil {
		return err
	}
	if removed {
		slog.Info("deleted retired clone", "path", path, "elapsed_ms", time.Since(start).Milliseconds())
	}
	return store.ForgetTreeRemoval(path)
}
