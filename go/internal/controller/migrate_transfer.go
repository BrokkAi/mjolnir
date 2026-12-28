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
func sharedMigrationScope(name string, unknown TransferScope) TransferScope {
	if core.ClassifyConfigEntry(name).Kind != core.ClassificationUnknown {
		return TransferScopeConfig
	}
	if core.ClassifyDataEntry(name).Kind != core.ClassificationUnknown {
		return TransferScopeData
	}
	return unknown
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
				owner = sharedMigrationScope(name, TransferScopeConfig)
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
