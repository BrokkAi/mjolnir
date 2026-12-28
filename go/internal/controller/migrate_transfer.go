// Port of mj-controller/src/migrate/transfer.rs.

// The two ends of a migration stream: the sender runs on the old host, the
// receiver on the new one. See `protocol` for the frames they exchange.

package controller

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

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
	if data != nil && config != nil {
		return os.SameFile(data, config), nil
	}
	// Hello runs before either destination directory has to exist.
	left, err := canonicalizeMissingPathChecked(dataDir)
	if err != nil {
		return false, err
	}
	right, err := canonicalizeMissingPathChecked(configDir)
	if err != nil {
		return false, err
	}
	return core.HostPathEqual(left, right), nil
}

// Assign whole top-level trees before descending. Config takes precedence
// even for skips and names known to both layouts (profiles).
func (l migrationSourceLayout) scope(name string) TransferScope {
	if l.shared && core.ClassifyConfigEntry(name).Kind == core.ClassificationUnknown &&
		core.ClassifyDataEntry(name).Kind != core.ClassificationUnknown {
		return TransferScopeData
	}
	return TransferScopeConfig
}

// Inventory and both transfer passes walk a shared source once. Carry
// unrecognized names with config so paths referenced by the configuration
// (including credential symlinks) arrive alongside the rewritten file.
func (l migrationSourceLayout) visit(visit func(TransferScope, string) error) error {
	walk := func(root string, scope TransferScope) error {
		entries, err := os.ReadDir(root)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return directoryError(root, err)
		}
		for _, entry := range entries {
			name := entry.Name()
			owner := scope
			if l.shared {
				owner = l.scope(name)
			}
			if err := visit(owner, name); err != nil {
				return err
			}
		}
		return nil
	}
	if err := walk(l.dataDir, TransferScopeData); err != nil || l.shared {
		return err
	}
	return walk(l.configDir, TransferScopeConfig)
}

// The same layout drives preflight inventory, credential checks and both
// scans. Its roots are paths on the source host.
type migrationSourceLayout struct {
	dataDir, configDir, sessionwikiDb string
	shared, includeLogs               bool
	excluded                          map[string]struct{}
	RequiredFiles                     map[scanKey]struct{}
}

func newMigrationSourceLayout(dataDir, configDir, sessionwikiDb string, includeLogs bool) (migrationSourceLayout, error) {
	shared, err := sharedMigrationRoot(dataDir, configDir)
	if err != nil {
		return migrationSourceLayout{}, err
	}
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
	required := map[scanKey]struct{}{}
	if shared {
		// Config is read from its own staging tree before either tree is
		// installed. A link to a data file would be dangling there.
		config := core.ConfigLayoutAt(configDir)
		for _, path := range []string{config.ConfigTOML(), config.SecretsTOML()} {
			present, err := exists(path)
			if err != nil {
				return migrationSourceLayout{}, err
			}
			if present {
				info, err := os.Stat(path)
				if err != nil {
					return migrationSourceLayout{}, fmt.Errorf("resolve migration input %s: %w", path, err)
				}
				if !info.Mode().IsRegular() {
					return migrationSourceLayout{}, fmt.Errorf("migration input %s is not a regular file", path)
				}
				required[scanKey{TransferScopeConfig, filepath.Base(path)}] = struct{}{}
			}
		}
	}
	return migrationSourceLayout{
		RequiredFiles: required,
		dataDir:       dataDir, configDir: configDir, sessionwikiDb: sessionwikiDb,
		shared: shared, includeLogs: includeLogs, excluded: excluded,
	}, nil
}

func (l migrationSourceLayout) configAlias() string {
	if l.shared {
		return l.dataDir
	}
	return ""
}

func (l migrationSourceLayout) root(scope TransferScope) string {
	if scope == TransferScopeData {
		return l.dataDir
	}
	return l.configDir
}

func (l migrationSourceLayout) includes(scope TransferScope, relative string) bool {
	if pathSetContains(l.excluded, core.PathPush(l.root(scope), relative)) {
		return false
	}
	var class core.Classification
	if scope == TransferScopeData {
		if skippedDataName(relative) {
			return false
		}
		class = core.ClassifyDataEntry(relative)
	} else {
		class = core.ClassifyConfigEntry(relative)
	}
	if class.Kind != core.ClassificationKnown {
		return class.Kind == core.ClassificationUnknown
	}
	return class.Action == core.MigrateActionCopy || class.Action == core.MigrateActionCopyOptional && l.includeLogs
}

// The walker preserves directory links instead of traversing them. Only a
// leaf link can be dereferenced without replacing a directory at publication.
func (l migrationSourceLayout) requireCredential(source, relative string, destination HelloAck) error {
	relative = pathSetKey(relative)
	parts := core.PathComponents(relative)
	scope := l.scope(parts[0])
	_, direct, err := resolveInScope(l.root(scope), relative, false)
	if err != nil {
		return err
	}
	if !direct {
		parent, err := core.Canonicalize(filepath.Dir(source))
		if err != nil {
			return fmt.Errorf("resolve parent of credential %s: %w", source, err)
		}
		return fmt.Errorf("credential %s passes through a linked directory; use its direct path %s or move it to a copied directory", source, filepath.Join(parent, filepath.Base(source)))
	}
	prefix := ""
	for _, part := range parts {
		prefix = core.PathPush(prefix, part)
		if !l.includes(scope, prefix) {
			return fmt.Errorf("migration skips %s containing credential %s; move the credential outside that path", prefix, source)
		}
	}
	if scope == TransferScopeData && !destination.SharedRoots && !core.HostPathEqual(destination.DataDir, destination.ConfigDir) {
		return fmt.Errorf("credential %s belongs to the data directory and cannot move to a separate config directory; move it outside %s or migrate to a shared destination", source, parts[0])
	}
	if l.shared && !destination.reportsSharedRoots && !core.PathStartsWith(source, l.configDir) {
		return fmt.Errorf("destination cannot rewrite credential %s through the data directory alias; update the destination or use the config directory spelling", source)
	}
	l.RequiredFiles[scanKey{scope, relative}] = struct{}{}
	return nil
}
