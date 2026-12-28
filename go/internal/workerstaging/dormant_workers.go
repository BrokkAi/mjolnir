package workerstaging

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
	"github.com/BrokkAi/mjolnir/go/internal/workerstore"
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

// Retirement can be interrupted before or after unlinking the worker.
// Leave the age and link checks on retired binaries to the store collector.
func checkDormantBinary(root string, entry os.DirEntry) error {
	name := entry.Name()
	path := filepath.Join(root, name)
	if entry.Type().IsRegular() && (name == ".collected" || name == ".lock" || strings.HasPrefix(name, ".retired-")) {
		return nil
	}
	if !entry.IsDir() {
		return fmt.Errorf("unexpected worker cache entry %s", path)
	}
	transfer := workerstore.IsTransferDirectory(name)
	if transfer {
		info, err := entry.Info()
		if err != nil {
			return err
		}
		// Match the collectors' 24-hour grace period for abandoned transfers.
		if !info.ModTime().Before(time.Now().Add(-24 * time.Hour)) {
			return fmt.Errorf("recent worker transfer %s", path)
		}
	}
	transient := transfer || strings.HasPrefix(name, ".gc-")
	if !transient && !isWorkerDigest(name) {
		return fmt.Errorf("unexpected worker cache directory %s", path)
	}
	files, err := os.ReadDir(path)
	if err != nil {
		return err
	}
	if transient && len(files) == 0 {
		return nil
	}
	if len(files) == 1 && files[0].Type().IsRegular() {
		// installBinaryAt can be interrupted before promoting its private
		// link into the transport directory's final hel.
		file := files[0].Name()
		if file == pinnedWorkerFileName() || (strings.HasPrefix(name, ".transport-") && strings.HasPrefix(file, "hel.hel.store-")) {
			return nil
		}
	}
	return fmt.Errorf("ambiguous worker cache entry %s", path)
}
