package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

func sweepDormantWorkers(ctx context.Context) {
	root := core.CurrentDataLayout().InstancesDir()
	info, err := os.Lstat(root)
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	if err != nil || !info.IsDir() {
		slog.Debug("skipped dormant worker sweep: cannot identify instances directory", "path", root, "error", err)
		return
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		slog.Debug("skipped dormant worker sweep: cannot list instances", "path", root, "error", err)
		return
	}
	for _, entry := range entries {
		if ctx.Err() != nil {
			return
		}
		name := entry.Name()
		if !entry.IsDir() || !core.IsValidInstanceName(name) {
			slog.Debug("skipped dormant worker sweep entry: not a named instance directory", "entry", name)
			continue
		}
		layout := core.DataLayoutAt(filepath.Join(root, name))
		reclaimed, err := withDormantInstance(ctx, layout, workerstaging.CollectDormantWorkerBinaries)
		if err != nil {
			slog.Debug("skipped dormant worker cleanup", "instance", name, "reason", err)
		}
		if reclaimed != 0 {
			slog.Info("reclaimed dormant worker binaries", "instance", name, "bytes", reclaimed)
		}
	}
}

// The client holds the start lock through readiness. The daemon takes the
// fence before taking the controller lock and keeps only the latter while
// serving. Hold all three through collection without creating missing state.
func withDormantInstance(ctx context.Context, layout core.DataLayout, collect func(context.Context, core.DataLayout) (uint64, error)) (uint64, error) {
	for _, path := range []string{layout.DaemonStartLock(), layout.DaemonStoreFenceLock(), layout.ControllerLock()} {
		info, err := os.Lstat(path)
		if err != nil {
			return 0, err
		}
		if !info.Mode().IsRegular() {
			return 0, fmt.Errorf("not a regular lock file: %s", path)
		}
		file, err := os.OpenFile(path, os.O_RDWR, 0)
		if err != nil {
			return 0, err
		}
		locked, err := core.TryLockFile(file, false)
		if err != nil || !locked {
			_ = file.Close()
			if err != nil {
				return 0, fmt.Errorf("lock %s: %w", path, err)
			}
			return 0, fmt.Errorf("busy: %s", path)
		}
		defer core.NewFileLock(file).Drop()
	}

	// Clean shutdown removes endpoint metadata. Even a seemingly dead PID
	// can belong to another PID namespace, so leave any residue for startup.
	for _, path := range []string{layout.DaemonJSON(), layout.DaemonContainer(), layout.APIEndpoint()} {
		if _, err := os.Lstat(path); err == nil {
			return 0, fmt.Errorf("daemon metadata present: %s", path)
		} else if !errors.Is(err, os.ErrNotExist) {
			return 0, err
		}
	}
	// A migrated daemon can still use this host's worker roots over SSH.
	info, err := os.Lstat(layout.Database())
	if err != nil {
		return 0, err
	}
	if !info.Mode().IsRegular() {
		return 0, fmt.Errorf("not a regular database file: %s", layout.Database())
	}
	db, err := store.OpenConnectionReadOnly(layout.Database())
	if err != nil {
		return 0, err
	}
	fence, err := store.ReadStoreFence(db)
	if err = errors.Join(err, db.Close()); err != nil {
		return 0, err
	}
	if fence != nil {
		return 0, errors.New("store fenced for migration")
	}
	return collect(ctx, layout)
}
