package workerstaging

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
)

// DormantWorkerStore returns the local store, or an empty path if absent.
// Check before creating instance locks and again under those locks.
func DormantWorkerStore(layout core.DataLayout) (string, error) {
	store, _ := storeDirectory(layout.PinnedWorkersDir())
	for _, path := range []string{layout.WorkersDir(), store} {
		info, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			return "", nil
		}
		if err != nil {
			return "", err
		}
		if !info.IsDir() {
			return "", fmt.Errorf("not a worker directory: %s", path)
		}
	}
	return store, nil
}

// CollectDormantWorkerBinaries requires the named instance's start lock,
// store fence and controller lock. Detached workers outlive those locks.
func CollectDormantWorkerBinaries(ctx context.Context, layout core.DataLayout) (uint64, error) {
	pins := layout.PinnedWorkersDir()
	store, err := DormantWorkerStore(layout)
	if err != nil || store == "" {
		return 0, err
	}
	if err := checkDormantRoots(ctx, layout.WorkersDir(), pins, store); err != nil {
		return 0, err
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}

	// Offline resolution uses pins, never the install store. A stopped
	// daemon leaves no snapshot and URL downloads can be unindexed.
	// Leave pins to their owner. Unlinked store copies can be republished.
	slog.Debug("skipped dormant pin cleanup: required worker sources unknown", "cache", pins)
	return collectDormantStore(ctx, store)
}

func checkDormantRoots(ctx context.Context, root, pins, store string) error {
	entries, err := os.ReadDir(root)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		path := filepath.Join(root, entry.Name())
		if path == pins || path == store {
			if !entry.IsDir() {
				return fmt.Errorf("unexpected worker cache %s", path)
			}
			continue
		}
		if !entry.IsDir() {
			continue
		}
		if err := core.ValidateSessionID(entry.Name()); err != nil {
			return fmt.Errorf("unknown worker root %s", path)
		}
		if info, err := os.Lstat(filepath.Join(path, "worker.lock")); err == nil {
			if !info.Mode().IsRegular() {
				return fmt.Errorf("unexpected worker lock at %s", path)
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		held, err := worker.WorkerRootOwnerIsHeld(path)
		if err != nil {
			return err
		}
		if held {
			return fmt.Errorf("detached worker owns %s", path)
		}
		// Legacy workers may serve a socket without holding worker.lock.
		live, err := worker.LegacyControlSocketLive(path)
		if err != nil {
			return fmt.Errorf("probe legacy worker at %s: %w", path, err)
		}
		if live {
			return fmt.Errorf("legacy worker owns %s", path)
		}
	}
	return nil
}
