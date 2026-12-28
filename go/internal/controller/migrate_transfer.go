// Port of mj-controller/src/migrate/transfer.rs.

// The two ends of a migration stream: the sender runs on the old host, the
// receiver on the new one. See `protocol` for the frames they exchange.

package controller

import (
	"errors"
	"io/fs"
	"os"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// Compare the directories themselves so aliases (including symlinks) work.
// The data directory exists by publication time, but config may be absent.
func sharedMigrationRoot(dataDir, configDir string) (bool, error) {
	if core.HostPathEqual(dataDir, configDir) {
		return true, nil
	}
	data, err := os.Stat(dataDir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return false, err
	}
	config, err := os.Stat(configDir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return false, err
	}
	return data != nil && config != nil && os.SameFile(data, config), nil
}

// Assign whole top-level trees before descending. Config takes precedence
// even for skips and names known to both layouts (profiles).
func sharedMigrationScope(name string) TransferScope {
	if core.ClassifyConfigEntry(name).Kind == core.ClassificationUnknown &&
		core.ClassifyDataEntry(name).Kind != core.ClassificationUnknown {
		return TransferScopeData
	}
	return TransferScopeConfig
}

// Inventory and both transfer passes walk a shared source once. Carry
// unrecognized names with config so paths referenced by the configuration
// (including credential symlinks) arrive alongside the rewritten file.
func visitMigrationRoots(dataDir, configDir string, shared bool, visit func(TransferScope, string) error) error {
	walk := func(root string, scope TransferScope) error {
		entries, err := os.ReadDir(root)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return directoryError(root, err)
		}
		for _, entry := range entries {
			name := entry.Name()
			owner := scope
			if shared {
				owner = sharedMigrationScope(name)
			}
			if err := visit(owner, name); err != nil {
				return err
			}
		}
		return nil
	}
	if err := walk(dataDir, TransferScopeData); err != nil || shared {
		return err
	}
	return walk(configDir, TransferScopeConfig)
}

// migrationFileFilter makes preflight credential checks follow the exact
// same directory pruning and file selection as the sender.
func migrationFileFilter(dataDir, configDir, sessionwikiDb string, shared, includeLogs bool) func(TransferScope, string) bool {
	// The index travels as a database, never as a file. A shared
	// root can give the same file two different absolute names.
	excluded := map[string]struct{}{}
	exclude := func(path string) {
		excluded[path] = struct{}{}
		if shared {
			if rel, ok := core.StripNormalPrefix(path, dataDir); ok {
				excluded[core.PathPush(configDir, rel)] = struct{}{}
			} else if rel, ok := core.StripNormalPrefix(path, configDir); ok {
				excluded[core.PathPush(dataDir, rel)] = struct{}{}
			}
		}
	}
	for _, suffix := range []string{"", "-wal", "-shm"} {
		exclude(sessionwikiDb + suffix)
	}
	exclude(core.DataLayoutAt(dataDir).SessionwikiDir())
	return func(scope TransferScope, relative string) bool {
		var class core.Classification
		if scope == TransferScopeData {
			if skippedDataName(relative) || pathSetContains(excluded, core.PathPush(dataDir, relative)) {
				return false
			}
			class = core.ClassifyDataEntry(relative)
		} else {
			if pathSetContains(excluded, core.PathPush(configDir, relative)) {
				return false
			}
			class = core.ClassifyConfigEntry(relative)
		}
		if class.Kind != core.ClassificationKnown {
			return class.Kind == core.ClassificationUnknown
		}
		return class.Action == core.MigrateActionCopy || class.Action == core.MigrateActionCopyOptional && includeLogs
	}
}
