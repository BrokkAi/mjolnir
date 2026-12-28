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

// A missing destination suffix is allowed, but a dangling link or a
// lookup error must not be mistaken for a new destination directory.
func canonicalizeMissingPathChecked(path string) (string, error) {
	existing := path
	var suffix []string
	for {
		_, err := os.Lstat(existing)
		if err == nil {
			break
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		name, ok := core.HostPathFileName(existing)
		if !ok {
			return "", err
		}
		parent, ok := core.HostPathParent(existing)
		if !ok {
			return "", err
		}
		suffix = append(suffix, name)
		existing = parent
	}
	resolved, err := core.Canonicalize(existing)
	if err != nil {
		return "", err
	}
	for i := len(suffix) - 1; i >= 0; i-- {
		resolved = core.Join(resolved, suffix[i])
	}
	return resolved, nil
}

func (h HelloAck) sharedRoots() bool {
	return h.SharedRoots || core.HostPathEqual(h.DataDir, h.ConfigDir)
}

// Config owns the shared profiles directory. classify leaves each local
// worker's home on the source when descending into it.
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
	managedProfiles                   []string
	localWorkers                      map[string]struct{}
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

func managedProfileHome(kind core.HarnessKind, id, home, configDir, alias string) bool {
	return core.PathEqual(home, kind.ManagedProfileHomeIn(configDir, id)) ||
		alias != "" && core.PathEqual(home, kind.ManagedProfileHomeIn(alias, id))
}

func (l migrationSourceLayout) checkConfigAlias(source string, destination HelloAck) error {
	if l.shared && !destination.reportsSharedRoots && !core.PathStartsWith(source, l.configDir) {
		return fmt.Errorf("destination cannot rewrite %s through the data directory alias; update the destination or use the config directory spelling", source)
	}
	return nil
}

func (l migrationSourceLayout) sshPaths(oldHome string) core.MigrationPaths {
	return core.MigrationPaths{OldConfig: l.configDir, ConfigAlias: l.configAlias(), OldHome: oldHome}
}

func (l migrationSourceLayout) checkEC2SSHAliases(paths []string, oldHome string, destination HelloAck) error {
	ssh := l.sshPaths(oldHome)
	for _, path := range paths {
		if source, _, ok := ssh.ManagedEC2Path(path); ok {
			if err := l.checkConfigAlias(source, destination); err != nil {
				return err
			}
		}
	}
	return nil
}

func (l migrationSourceLayout) root(scope TransferScope) string {
	if scope == TransferScopeData {
		return l.dataDir
	}
	return l.configDir
}

// Refresh under the controller guard too. Workers can appear during pre-sync.
func (l *migrationSourceLayout) setLocalWorkers(ids map[string]struct{}) error {
	if !l.shared {
		return nil
	}
	for _, id := range l.managedProfiles {
		if _, worker := ids[id]; worker {
			return fmt.Errorf("%s belongs to both a configured login and a local worker; move the login before migrating", core.DataLayoutAt(l.dataDir).ProfileRoot(id))
		}
	}
	l.localWorkers = ids
	return nil
}

func (l migrationSourceLayout) classify(scope TransferScope, relative string) core.Classification {
	if scope == TransferScopeData {
		return core.ClassifyDataEntry(relative)
	}
	if l.shared && core.PathStartsWith(relative, "profiles") {
		parts := core.PathComponents(relative)
		if len(parts) > 1 {
			if _, worker := l.localWorkers[parts[1]]; worker {
				return core.ClassifyDataEntry(relative)
			}
		}
	}
	return core.ClassifyConfigEntry(relative)
}

func (l migrationSourceLayout) includes(scope TransferScope, relative string) bool {
	if pathSetContains(l.excluded, core.PathPush(l.root(scope), relative)) {
		return false
	}
	if scope == TransferScopeData && skippedDataName(relative) {
		return false
	}
	class := l.classify(scope, relative)
	if class.Kind != core.ClassificationKnown {
		return class.Kind == core.ClassificationUnknown
	}
	return class.Action == core.MigrateActionCopy || class.Action == core.MigrateActionCopyOptional && l.includeLogs
}

// Follow only directory links the sender can relocate. Require the leaf at
// its scanned location so a credential symlink there is still dereferenced.
func (l migrationSourceLayout) requireCredential(source, relative string, destination HelloAck) error {
	relative = pathSetKey(relative)
	parts := core.PathComponents(relative)
	scope := l.scope(parts[0])
	if scope == TransferScopeData && !destination.sharedRoots() {
		return fmt.Errorf("credential %s belongs to the data directory and cannot move to a separate config directory; move it outside %s or migrate to a shared destination", source, parts[0])
	}
	if !l.shared {
		// Separate config trees keep their existing links and targets together.
		if _, direct, err := resolveInScope(l.configDir, relative, false); err != nil || !direct {
			return err
		}
	}
	prefix := ""
	hops := 0
	for len(parts) > 0 {
		prefix = core.PathPush(prefix, parts[0])
		parts = parts[1:]
		if !l.includes(scope, prefix) {
			return fmt.Errorf("migration skips %s containing credential %s; move the credential outside that path", prefix, source)
		}
		if !l.shared || len(parts) == 0 {
			continue
		}
		path := core.PathPush(l.root(scope), prefix)
		info, err := os.Lstat(path)
		if err != nil {
			return fmt.Errorf("inspect parent of credential %s: %w", source, err)
		}
		if info.IsDir() {
			continue
		}
		// Match Linux's limit on symlink traversals per pathname lookup.
		hops++
		if hops > 40 {
			return fmt.Errorf("too many directory links for credential %s; use its direct path", source)
		}
		target, err := os.Readlink(path)
		if err != nil {
			return fmt.Errorf("read directory link for credential %s: %w", source, err)
		}
		suffix := l.sharedLinkSuffix(scanKey{scope, prefix}, target)
		switch suffix {
		case "":
			return fmt.Errorf("cannot relocate directory link %s for credential %s; use a relative link inside the shared directory", path, source)
		case ".":
			if !destination.sharedRoots() && l.scope(parts[0]) != scope {
				return fmt.Errorf("credential %s crosses separate destination directories through %s; use its direct path or migrate to a shared destination", source, path)
			}
		default:
			parts = append(core.PathComponents(suffix), parts...)
		}
		scope = l.scope(parts[0])
		prefix = ""
	}
	if err := l.checkConfigAlias(source, destination); err != nil {
		return err
	}
	l.RequiredFiles[scanKey{scope, prefix}] = struct{}{}
	return nil
}
