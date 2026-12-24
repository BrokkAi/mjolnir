package daemon

import (
	"context"
	"log/slog"
	"path/filepath"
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

func removeRetiredTree(ctx context.Context, path string) error {
	start := time.Now()
	target := core.ManagedWorktreeTargetLocal{}
	removed, err := targets.RemoveTreeOnManagedTarget(core.ProcessExecutor{}, target, path, "delete retired clone")
	if err != nil || ctx.Err() != nil {
		return err
	}
	if removed {
		clones := filepath.Dir(path)
		if err := targets.RemoveEmptyDirectoriesOnManagedTarget(core.ProcessExecutor{}, target, clones, filepath.Dir(clones)); err != nil {
			return err
		}
		slog.Info("deleted retired clone", "path", path, "elapsed_ms", time.Since(start).Milliseconds())
	}
	return store.ForgetTreeRemoval(path)
}
