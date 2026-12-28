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

// CollectDormantWorkerBinaries requires the named instance's start lock,
// store fence and controller lock. Detached workers outlive those locks.
func CollectDormantWorkerBinaries(ctx context.Context, layout core.DataLayout) (uint64, error) {
	pins := layout.PinnedWorkersDir()
	store, _ := storeDirectory(pins)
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
	entries, err := os.ReadDir(store)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		if entry.Type().IsRegular() && (entry.Name() == ".collected" || entry.Name() == ".lock") {
			continue
		}
		if err := checkDormantBinary(store, entry); err != nil {
			return 0, err
		}
	}
	return collectDormantStore(ctx, store)
}

func checkDormantRoots(ctx context.Context, root, pins, store string) error {
	info, err := os.Lstat(root)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("not a worker directory: %s", root)
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		path := filepath.Join(root, entry.Name())
		if !entry.IsDir() {
			return fmt.Errorf("unexpected worker root %s", path)
		}
		if path == pins || path == store {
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
		if _, err := os.Lstat(filepath.Join(path, "control.sock")); !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("cannot rule out a live worker at %s", path)
		}
	}
	return nil
}

// A dormant cache must contain only published binaries. In particular,
// never follow a redirected directory or retire another process's staging.
func checkDormantBinary(root string, entry os.DirEntry) error {
	path := filepath.Join(root, entry.Name())
	if !entry.IsDir() || !isWorkerDigest(entry.Name()) {
		return fmt.Errorf("unexpected or in-progress worker cache entry %s", path)
	}
	files, err := os.ReadDir(path)
	if err != nil {
		return err
	}
	if len(files) != 1 || files[0].Name() != pinnedWorkerFileName() || !files[0].Type().IsRegular() {
		return fmt.Errorf("ambiguous worker cache entry %s", path)
	}
	return nil
}
