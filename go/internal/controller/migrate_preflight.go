// Port of mj-controller/src/migrate/preflight.rs.

// Read-only host migration inventory and safety checks.

package controller

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"math"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

type ClassifiedEntry struct {
	Path           string
	Classification core.Classification
	SizeBytes      uint64
}

type HomeCopy struct {
	Source      string
	Destination string
	// Single credential files are dereferenced and copied as regular mode-0600
	// files so links into uncopied directories or A paths cannot dangle on B.
	Private bool
}

type Ec2Resource struct {
	InstanceID string
	Region     string
	AwsProfile *string
}

type MigrationPreflight struct {
	Preconditions store.MigrationPreconditions
	Inventory     store.StoreMigrationInventory
	DataEntries   []ClassifiedEntry
	ConfigEntries []ClassifiedEntry
	HomeCopies    []HomeCopy
	Warnings      []string
	SessionwikiDb string
	EC2Resources  []Ec2Resource
	// Credential files inside the configuration directory (relative to it)
	// that are symlinks on the source. The transfer sends their dereferenced
	// contents as regular mode-0600 files, so no link dangles on the destination.
	DereferenceConfigPaths map[string]struct{}
}

// `destination_exists` runs on B (for example over the already established
// SSH connection). It must check the path itself, including dangling symlinks.
// The caller must run this filesystem scan and remote probes in a supervised
// background task, away from UI event and render loops.
func InspectPreflight(connection *store.Connection, config *core.Config, oldDataRoot string, oldConfigRoot string, oldHome string, newHome string, newDataRoot string, newConfigRoot string, sourceHost string, includeLogs bool, destinationExists func(string) (bool, error)) (MigrationPreflight, error) {
	data := core.DataLayoutAt(oldDataRoot)
	configLayout := core.ConfigLayoutAt(oldConfigRoot)
	failed := func(err error) (MigrationPreflight, error) { return MigrationPreflight{}, err }
	containerHosted, err := exists(data.DaemonContainer())
	if err != nil {
		return failed(err)
	}
	if containerHosted {
		return failed(errors.New("container-hosted daemon cannot migrate; run a native daemon"))
	}
	if config.Daemon.Runtime == core.DaemonRuntimePodman || config.Daemon.Runtime == core.DaemonRuntimeDocker {
		return failed(errors.New("container-hosted daemon cannot migrate; run a native daemon"))
	}
	renamePending, err := exists(data.ConfigRenameJournal())
	if err != nil {
		return failed(err)
	}
	if renamePending {
		return failed(errors.New("finish the pending configuration rename before migrating"))
	}
	if sourceHost[strings.LastIndex(sourceHost, "@")+1:] == "local" {
		return failed(errors.New("source host alias 'local' is reserved; choose another --source-host alias for host A"))
	}
	present, err := destinationExists(core.DataLayoutAt(newDataRoot).Database())
	if err != nil {
		return failed(err)
	}
	if present {
		return failed(errors.New("destination already has an mj.sqlite3; clean it manually or choose --dest-instance"))
	}
	present, err = destinationExists(core.ConfigLayoutAt(newConfigRoot).ConfigTOML())
	if err != nil {
		return failed(err)
	}
	if present {
		return failed(errors.New("destination already has a config.toml; clean it manually or choose --dest-instance"))
	}
	ec2Resources, ec2Warnings, err := inspectEC2Resources(oldConfigRoot)
	if err != nil {
		return failed(err)
	}
	inventory, err := store.InspectMigrationInventory(connection)
	if err != nil {
		return failed(err)
	}
	remoteTemplates := map[string]struct{}{}
	for id, target := range config.Targets {
		if !localRuntimeTemplate(target) {
			remoteTemplates[id] = struct{}{}
		}
	}
	for id := range remoteTemplates {
		inventory.RemoteTemplateIDs[id] = struct{}{}
	}
	localTemplates := map[string]map[string]struct{}{}
	for id, target := range config.Targets {
		if _, remote := remoteTemplates[id]; !remote {
			localTemplates[id] = map[string]struct{}{target.KindName(): {}}
		}
	}
	preconditions, err := store.InspectMigrationPreconditionsWithTemplates(connection, oldDataRoot, localTemplates, remoteTemplates)
	if err != nil {
		return failed(err)
	}
	var homeCopies []HomeCopy
	shared, err := sharedMigrationRoot(oldDataRoot, oldConfigRoot)
	if err != nil {
		return failed(err)
	}
	sessionwikiDb, err := core.SessionIndexDBPath()
	if err != nil {
		return failed(err)
	}
	include := migrationFileFilter(oldDataRoot, oldConfigRoot, sessionwikiDb, shared, includeLogs)
	dereferenceConfigPaths := map[string]struct{}{}
	noteCredential := func(source, relative string) error {
		if shared {
			// The rewrite always places config-relative credentials under
			// newConfigRoot. Only the receiver can resolve destination aliases.
			parts := core.PathComponents(relative)
			scope := sharedMigrationScope(parts[0])
			prefix := ""
			for _, part := range parts {
				prefix = core.PathPush(prefix, part)
				if !include(scope, prefix) {
					return fmt.Errorf("migration skips %s containing credential %s; move the credential outside that path", prefix, source)
				}
			}
			if scope == TransferScopeData && !core.HostPathEqual(newDataRoot, newConfigRoot) {
				return fmt.Errorf("credential %s belongs to the data directory and cannot move to a separate config directory; move it outside %s or migrate to a shared destination", source, parts[0])
			}
		}
		return noteSymlinkedConfigCredential(source, relative, dereferenceConfigPaths)
	}
	warnings := ec2Warnings
	checkedDestinations := map[string]struct{}{}
	for _, id := range sortedKeys(config.Profiles) {
		profile := config.Profiles[id]
		if runtime.GOOS == "darwin" && profile.Kind == core.HarnessKindClaude {
			warnings = append(warnings, fmt.Sprintf("profile %s may use a macOS Keychain login", id))
		}
		sources := profile.Environment.Sources()
		for _, key := range sortedKeys(sources) {
			switch value := sources[key].(type) {
			case core.EnvironmentValueFromEnv:
				warnings = append(warnings, fmt.Sprintf("profile %s uses environment variable %s", id, value.Value))
			case core.EnvironmentValueLiteral:
				if key == "AWS_PROFILE" || key == "AWS_DEFAULT_PROFILE" {
					warnings = append(warnings, fmt.Sprintf("profile %s uses AWS profile %s", id, value.Value))
				} else if key == "SSH_AUTH_SOCK" || filepath.IsAbs(value.Value) {
					warnings = append(warnings, fmt.Sprintf("profile %s environment %s points at host-local path %s", id, key, value.Value))
				}
			default:
			}
		}
		home, err := core.ExpandHome(profile.Home, &oldHome)
		if err != nil {
			return failed(err)
		}
		managed := profile.Kind.ManagedProfileHomeIn(oldConfigRoot, id)
		if core.PathEqual(home, managed) {
			continue
		}
		relative, inside := core.StripNormalPrefix(home, oldHome)
		if !inside {
			warnings = append(warnings, fmt.Sprintf("profile %s uses unmanaged home outside source HOME: %s", id, home))
			present, err := destinationExists(home)
			if err != nil {
				return failed(err)
			}
			if !present {
				return failed(fmt.Errorf("profile %s home is absent on destination: %s", id, home))
			}
			continue
		}
		homeExists, err := exists(home)
		if err != nil {
			return failed(err)
		}
		if homeExists {
			destination := core.PathPush(newHome, relative)
			if err := checkDestination(destination, destinationExists, checkedDestinations); err != nil {
				return failed(err)
			}
			homeCopies = append(homeCopies, HomeCopy{Source: home, Destination: destination, Private: false})
		} else {
			warnings = append(warnings, fmt.Sprintf("profile %s home does not exist on source: %s", id, home))
		}
		if profile.Kind.IsMuse() || profile.Kind == core.HarnessKindOpenCode {
			if nested, ok := profile.Kind.NestedDataDir(home); ok && !core.PathStartsWith(nested, home) {
				if err := planExtraHomeFile(nested, oldHome, newHome, destinationExists, checkedDestinations, &homeCopies, &warnings); err != nil {
					return failed(err)
				}
			}
		}
	}
	var app *string
	if config.Github.App != nil {
		app = &config.Github.App.PrivateKeyPath
	}
	for _, credential := range []struct {
		label string
		path  *string
	}{
		{"GitHub session token", config.Github.SessionTokenPath},
		{"GitHub App key", app},
	} {
		if credential.path == nil {
			continue
		}
		label := credential.label
		source, err := core.ExpandHome(*credential.path, &oldHome)
		if err != nil {
			return failed(err)
		}
		if relative, copied := configRelativeCredential(source, oldConfigRoot); copied {
			regular, err := credentialFileExists(source)
			if err != nil {
				return failed(err)
			}
			if !regular {
				return failed(fmt.Errorf("%s does not exist or is not a regular file on source: %s", label, source))
			}
			if err := noteCredential(source, relative); err != nil {
				return failed(err)
			}
			continue
		}
		if relative, inside := core.StripNormalPrefix(source, oldHome); inside {
			regular, err := credentialFileExists(source)
			if err != nil {
				return failed(err)
			}
			if !regular {
				return failed(fmt.Errorf("%s does not exist or is not a regular file on source: %s", label, source))
			}
			destination := core.PathPush(newHome, relative)
			if err := checkDestination(destination, destinationExists, checkedDestinations); err != nil {
				return failed(err)
			}
			homeCopies = append(homeCopies, HomeCopy{Source: source, Destination: destination, Private: true})
		} else {
			warnings = append(warnings, fmt.Sprintf("%s is outside source HOME: %s", label, source))
			present, err := destinationExists(source)
			if err != nil {
				return failed(err)
			}
			if !present {
				return failed(fmt.Errorf("%s is absent on destination: %s", label, source))
			}
		}
	}
	type identityPath struct {
		path       string
		configured bool
	}
	var identityPaths []identityPath
	addConnection := func(identity *string, args []string, configured bool) {
		if identity != nil {
			identityPaths = append(identityPaths, identityPath{*identity, configured})
		}
		for _, path := range core.ExtractSSHIdentityArgPaths(args) {
			identityPaths = append(identityPaths, identityPath{path, configured})
		}
	}
	for _, id := range sortedKeys(config.Machines) {
		switch machine := config.Machines[id].(type) {
		case core.MachineSsh:
			addConnection(machine.SSH.IdentityFile, machine.SSH.ExtraArgs, true)
		case core.MachineAwsEc2:
			addConnection(machine.IdentityFile, machine.SSHArgs, true)
		case core.MachineLocal:
		}
	}
	for _, id := range sortedKeys(config.Targets) {
		switch target := config.Targets[id].(type) {
		case core.TargetTemplateSshBare:
			addConnection(target.SSH.IdentityFile, target.SSH.ExtraArgs, true)
		case core.TargetTemplateSshPodman:
			addConnection(target.SSH.IdentityFile, target.SSH.ExtraArgs, true)
		case core.TargetTemplateSshDocker:
			addConnection(target.SSH.IdentityFile, target.SSH.ExtraArgs, true)
		case core.TargetTemplateSshAppleContainer:
			addConnection(target.SSH.IdentityFile, target.SSH.ExtraArgs, true)
		case core.TargetTemplateSshNitro:
			addConnection(target.SSH.IdentityFile, target.SSH.ExtraArgs, true)
		case core.TargetTemplateAwsEc2:
			addConnection(target.IdentityFile, target.SSHArgs, true)
		default:
		}
	}
	for _, query := range []string{
		"SELECT target_runtime_json FROM sessions WHERE target_runtime_json IS NOT NULL",
		"SELECT runtime_json FROM environment_workers WHERE runtime_json IS NOT NULL",
	} {
		rows, err := queryTextColumn(connection, query)
		if err != nil {
			return failed(err)
		}
		for _, text := range rows {
			var runtime core.TargetRuntimeSettings
			if err := decodeJSONText(text, &runtime); err != nil {
				return failed(err)
			}
			switch connection := runtime.Connection.(type) {
			case core.TargetConnectionSsh:
				addConnection(connection.SSH.IdentityFile, connection.SSH.ExtraArgs, false)
			case core.TargetConnectionAws:
				addConnection(connection.IdentityFile, connection.SSHArgs, false)
			case core.TargetConnectionLocal:
			}
		}
	}
	rows, err := queryTextColumn(connection, "SELECT managed_worktree FROM sessions WHERE managed_worktree IS NOT NULL")
	if err != nil {
		return failed(err)
	}
	for _, text := range rows {
		var worktree core.ManagedWorktree
		if err := decodeJSONText(text, &worktree); err != nil {
			return failed(err)
		}
		if target, ok := worktree.Target.(core.ManagedWorktreeTargetSsh); ok {
			addConnection(nil, target.SSHArgs, false)
		}
	}
	rows, err = queryTextColumn(connection, "SELECT placement_json FROM environments")
	if err != nil {
		return failed(err)
	}
	for _, text := range rows {
		var placement store.EnvironmentPlacement
		if err := decodeJSONText(text, &placement); err != nil {
			return failed(err)
		}
		if placement.ManagedWorktree != nil {
			if target, ok := placement.ManagedWorktree.Target.(core.ManagedWorktreeTargetSsh); ok {
				addConnection(nil, target.SSHArgs, false)
			}
		}
	}
	for _, identity := range identityPaths {
		configured := identity.configured
		source, err := core.ExpandHome(identity.path, &oldHome)
		if err != nil {
			return failed(err)
		}
		configRelative, configCopied := configRelativeCredential(source, oldConfigRoot)
		_, insideHome := core.StripNormalPrefix(source, oldHome)
		if configCopied || insideHome {
			regular, err := credentialFileExists(source)
			if err != nil {
				return failed(err)
			}
			if !regular {
				if configured {
					return failed(fmt.Errorf("configured SSH identity does not exist or is not a regular file on source: %s", source))
				}
				warnings = append(warnings, fmt.Sprintf("historical SSH identity does not exist or is not a regular file on source: %s", source))
				continue
			}
		}
		if configCopied {
			if err := noteCredential(source, configRelative); err != nil {
				return failed(err)
			}
			continue
		}
		if relative, inside := core.StripNormalPrefix(source, oldHome); inside {
			destination := core.PathPush(newHome, relative)
			if err := checkDestination(destination, destinationExists, checkedDestinations); err != nil {
				return failed(err)
			}
			homeCopies = append(homeCopies, HomeCopy{Source: source, Destination: destination, Private: true})
		} else {
			warnings = append(warnings, fmt.Sprintf("SSH identity outside source HOME: %s", source))
			present, err := destinationExists(source)
			if err != nil {
				return failed(err)
			}
			if !present {
				if configured {
					return failed(fmt.Errorf("configured SSH identity is absent on destination: %s", source))
				}
				warnings = append(warnings, fmt.Sprintf("historical SSH identity is absent on destination: %s", source))
			}
		}
	}
	if config.Phone.TLSCert != nil {
		warnings = append(warnings, fmt.Sprintf("phone TLS certificate: %s", *config.Phone.TLSCert))
	}
	if config.Phone.TLSKey != nil {
		warnings = append(warnings, fmt.Sprintf("phone TLS key: %s", *config.Phone.TLSKey))
	}
	warnings = append(warnings, fmt.Sprintf("phone bind is host-local: %s", config.Phone.Bind))
	for _, id := range sortedKeys(config.Bundles) {
		for _, repository := range config.Bundles[id].Repositories {
			if repository.Local != nil {
				warnings = append(warnings, fmt.Sprintf("bundle %s repository %s uses local path %s", id, repository.ID, *repository.Local))
			}
		}
	}
	for _, id := range sortedKeys(config.Machines) {
		if machine, ok := config.Machines[id].(core.MachineAwsEc2); ok && machine.AWSProfile != nil {
			warnings = append(warnings, fmt.Sprintf("machine %s uses AWS profile %s", id, *machine.AWSProfile))
		}
	}
	for _, id := range sortedKeys(config.Targets) {
		container := config.Targets[id].Container()
		if container == nil {
			continue
		}
		sources := container.Environment.Sources()
		for _, key := range sortedKeys(sources) {
			if literal, ok := sources[key].(core.EnvironmentValueLiteral); ok && (key == "AWS_PROFILE" || key == "AWS_DEFAULT_PROFILE") {
				warnings = append(warnings, fmt.Sprintf("target %s uses AWS profile %s", id, literal.Value))
			}
		}
	}
	for _, resource := range ec2Resources {
		if resource.AwsProfile != nil {
			warnings = append(warnings, fmt.Sprintf("EC2 instance %s uses AWS profile %s", resource.InstanceID, *resource.AwsProfile))
		}
	}
	configJSON, err := json.Marshal(config)
	if err != nil {
		return failed(err)
	}
	var configValue any
	if err := json.Unmarshal(configJSON, &configValue); err != nil {
		return failed(err)
	}
	environmentNames := map[string]struct{}{}
	inspectPreflightCollectEnvRefs(configValue, environmentNames)
	for _, name := range slices.Sorted(maps.Keys(environmentNames)) {
		warnings = append(warnings, fmt.Sprintf("configuration uses environment variable %s", name))
	}
	if socket, ok := os.LookupEnv("SSH_AUTH_SOCK"); ok {
		warnings = append(warnings, fmt.Sprintf("SSH_AUTH_SOCK is host-local: %s", socket))
	}
	if net.ParseIP(strings.Trim(sourceHost[strings.LastIndex(sourceHost, "@")+1:], "[]")) != nil {
		warnings = append(warnings, "source host is an IP literal; a stable SSH name is recommended")
	}
	if len(inventory.UnidentifiedPlacements) != 0 {
		warnings = append(warnings, fmt.Sprintf("%d placements have no machine ID", len(inventory.UnidentifiedPlacements)))
	}
	goPath := configLayout.GoJSON()
	goPresent, err := exists(goPath)
	if err != nil {
		return failed(err)
	}
	if goPresent {
		raw, err := os.ReadFile(goPath)
		if err != nil {
			return failed(err)
		}
		goJSON, err := parseJSONValue(raw)
		if err != nil {
			return failed(fmt.Errorf("parse go.json: %w", err))
		}
		paths := map[string]struct{}{}
		inspectPreflightCollectGoPaths(goJSON, paths)
		for _, path := range slices.Sorted(maps.Keys(paths)) {
			warnings = append(warnings, fmt.Sprintf("fast-start preferences contain host-local path %s", path))
		}
	}
	// Keep private entries even inside a copied profile so their restrictive mode is applied.
	slices.SortStableFunc(homeCopies, func(a, b HomeCopy) int {
		return len(core.PathComponents(a.Source)) - len(core.PathComponents(b.Source))
	})
	var deduplicated []HomeCopy
	for _, copy := range homeCopies {
		if !copy.Private && slices.ContainsFunc(deduplicated, func(parent HomeCopy) bool {
			return !parent.Private && core.PathStartsWith(copy.Source, parent.Source) && core.PathStartsWith(copy.Destination, parent.Destination)
		}) {
			continue
		}
		if copy.Private && slices.ContainsFunc(deduplicated, func(other HomeCopy) bool {
			return other.Private && core.PathEqual(other.Source, copy.Source) && core.PathEqual(other.Destination, copy.Destination)
		}) {
			continue
		}
		deduplicated = append(deduplicated, copy)
	}
	var dataEntries, configEntries []ClassifiedEntry
	err = visitMigrationRoots(oldDataRoot, oldConfigRoot, shared, func(scope TransferScope, name string) error {
		if scope == TransferScopeData {
			return inventoryLayoutVisit(oldDataRoot, core.PathPush(oldDataRoot, name), true, &dataEntries)
		}
		return inventoryLayoutVisit(oldConfigRoot, core.PathPush(oldConfigRoot, name), false, &configEntries)
	})
	if err != nil {
		return failed(err)
	}
	compare := func(a, b ClassifiedEntry) int { return core.ComparePaths(a.Path, b.Path) }
	slices.SortFunc(dataEntries, compare)
	slices.SortFunc(configEntries, compare)
	return MigrationPreflight{
		Preconditions:          preconditions,
		Inventory:              inventory,
		DataEntries:            dataEntries,
		ConfigEntries:          configEntries,
		HomeCopies:             deduplicated,
		Warnings:               warnings,
		SessionwikiDb:          sessionwikiDb,
		EC2Resources:           ec2Resources,
		DereferenceConfigPaths: dereferenceConfigPaths,
	}, nil
}

// Nested in `inspect_preflight` in Rust.
func inspectPreflightCollectEnvRefs(value any, names map[string]struct{}) {
	switch value := value.(type) {
	case map[string]any:
		if name, ok := value["from_env"].(string); ok {
			names[name] = struct{}{}
		}
		for _, member := range value {
			inspectPreflightCollectEnvRefs(member, names)
		}
	case []any:
		for _, element := range value {
			inspectPreflightCollectEnvRefs(element, names)
		}
	}
}

// Nested in `inspect_preflight` in Rust.
func inspectPreflightCollectGoPaths(value any, paths map[string]struct{}) {
	switch value := value.(type) {
	case map[string]any:
		for key, member := range value {
			if key == "directory" || key == "project_directory" {
				if path, ok := member.(string); ok {
					paths[path] = struct{}{}
				}
			}
			inspectPreflightCollectGoPaths(member, paths)
		}
	case []any:
		for _, element := range value {
			inspectPreflightCollectGoPaths(element, paths)
		}
	}
}

func noteSymlinkedConfigCredential(source string, relative string, paths map[string]struct{}) error {
	metadata, err := os.Lstat(source)
	if err != nil {
		return fmt.Errorf("inspect credential %s: %w", source, err)
	}
	if metadata.Mode()&fs.ModeSymlink != 0 {
		paths[pathSetKey(relative)] = struct{}{}
	}
	return nil
}

func exists(path string) (bool, error) {
	_, err := os.Lstat(path)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return false, fmt.Errorf("inspect %s: %w", path, err)
}

// Follow links: private copies require an existing regular-file target.
func credentialFileExists(path string) (bool, error) {
	metadata, err := os.Stat(path)
	if err == nil {
		return metadata.Mode().IsRegular(), nil
	}
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return false, fmt.Errorf("inspect credential %s: %w", path, err)
}

func checkDestination(path string, probe func(string) (bool, error), checked map[string]struct{}) error {
	key := pathSetKey(path)
	if _, seen := checked[key]; seen {
		return nil
	}
	checked[key] = struct{}{}
	present, err := probe(path)
	if err != nil {
		return err
	}
	if present {
		return fmt.Errorf("destination path already exists: %s", path)
	}
	return nil
}

func planExtraHomeFile(source string, oldHome string, newHome string, probe func(string) (bool, error), checked map[string]struct{}, copies *[]HomeCopy, warnings *[]string) error {
	if relative, inside := core.StripNormalPrefix(source, oldHome); inside {
		present, err := exists(source)
		if err != nil {
			return err
		}
		if !present {
			return nil
		}
		destination := core.PathPush(newHome, relative)
		if err := checkDestination(destination, probe, checked); err != nil {
			return err
		}
		*copies = append(*copies, HomeCopy{Source: source, Destination: destination, Private: false})
		return nil
	}
	*warnings = append(*warnings, fmt.Sprintf("profile data outside source HOME: %s", source))
	present, err := probe(source)
	if err != nil {
		return err
	}
	if !present {
		return fmt.Errorf("profile data is absent on destination: %s", source)
	}
	return nil
}

// An inventory failure names the path: the person has to find and fix it,
// and a bare "Permission denied" does not say where.
func inventoryError(action string, path string, errorArg error) error {
	return fmt.Errorf("%s %s: %w", action, path, errorArg)
}

// Conversion measures what stays behind. Migration must read everything it copies.
func skipTreeSizeError(err error, ignorePermission bool) bool {
	if ignorePermission && errors.Is(err, fs.ErrPermission) {
		slog.Debug("untracked size excludes an unreadable path", "error", err)
		return true
	}
	return errors.Is(err, fs.ErrNotExist)
}

func treeSize(path string, ignorePermission bool) (uint64, error) {
	metadata, err := os.Lstat(path)
	if err != nil {
		if skipTreeSizeError(err, ignorePermission) {
			return 0, nil
		}
		return 0, inventoryError("inspect", path, err)
	}
	if !metadata.IsDir() {
		return uint64(metadata.Size()), nil
	}
	var total uint64
	entries, err := os.ReadDir(path)
	if err != nil {
		if skipTreeSizeError(err, ignorePermission) {
			return 0, nil
		}
		return 0, inventoryError("read directory", path, err)
	}
	for _, entry := range entries {
		size, err := treeSize(core.PathPush(path, entry.Name()), ignorePermission)
		if err != nil {
			return 0, err
		}
		if total+size < total {
			return 0, errors.New("migration inventory size exceeds u64")
		}
		total += size
	}
	return total, nil
}

func inventoryLayoutVisit(root string, path string, data bool, output *[]ClassifiedEntry) error {
	relative, ok := core.PathStripPrefix(path, root)
	if !ok {
		return errors.New("prefix not found")
	}
	var class core.Classification
	if data {
		class = core.ClassifyDataEntry(relative)
	} else {
		class = core.ClassifyConfigEntry(relative)
	}
	metadata, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return inventoryError("inspect", path, err)
	}
	// Mixed directories need their individual children classified.
	depth := len(core.PathComponents(relative))
	copyClass := core.Classification{Kind: core.ClassificationKnown, Action: core.MigrateActionCopy}
	mixed := metadata.IsDir() && (data &&
		(((core.PathEqual(relative, "sessions") || (core.PathStartsWith(relative, "sessions") && depth == 2)) && class == copyClass) ||
			core.PathEqual(relative, "workers")) ||
		!data && core.PathEqual(relative, "ec2") && class == copyClass)
	if mixed {
		entries, err := os.ReadDir(path)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return inventoryError("read directory", path, err)
		}
		if len(entries) == 0 {
			*output = append(*output, ClassifiedEntry{Path: relative, Classification: class, SizeBytes: 0})
			return nil
		}
		for _, entry := range entries {
			if err := inventoryLayoutVisit(root, core.PathPush(path, entry.Name()), data, output); err != nil {
				return err
			}
		}
		return nil
	}
	var size uint64
	switch {
	case class.Kind == core.ClassificationNestedStore:
	case class.Kind == core.ClassificationKnown && (class.Action == core.MigrateActionKeepWithLocalWorkers || class.Action == core.MigrateActionSkip || class.Action == core.MigrateActionRecreate):
	default:
		size, err = treeSize(path, false)
		if err != nil {
			return err
		}
	}
	*output = append(*output, ClassifiedEntry{Path: relative, Classification: class, SizeBytes: size})
	return nil
}

func inspectEC2Resources(configRoot string) ([]Ec2Resource, []string, error) {
	root := core.PathPush(configRoot, "ec2")
	if _, err := os.Stat(root); err != nil {
		return nil, nil, nil
	}
	var resources []Ec2Resource
	var warnings []string
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil, nil, err
	}
	for _, entry := range entries {
		directory := core.PathPush(root, entry.Name())
		if metadata, err := os.Stat(directory); err != nil || !metadata.IsDir() {
			continue
		}
		path := core.PathPush(directory, "resources.json")
		present, err := exists(path)
		if err != nil {
			return nil, nil, err
		}
		if !present {
			continue
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return nil, nil, err
		}
		parsed, err := parseJSONValue(raw)
		if err != nil {
			return nil, nil, fmt.Errorf("parse EC2 resource record %s: %w", path, err)
		}
		value, isObject := parsed.(map[string]any)
		if !isObject {
			return nil, nil, fmt.Errorf("EC2 resource record %s is not an object", path)
		}
		state := "active"
		if member, present := value["state"]; present {
			text, ok := member.(string)
			if !ok {
				return nil, nil, fmt.Errorf("invalid state in %s", path)
			}
			state = text
		}
		switch state {
		case "preparing":
			return nil, nil, fmt.Errorf("EC2 resource preparation is unfinished: %s", path)
		case "cleaned_up":
		case "active":
			text := func(key string) (string, error) {
				if member, ok := value[key].(string); ok && member != "" {
					return member, nil
				}
				return "", fmt.Errorf("missing %s in %s", key, path)
			}
			instanceID, ok := value["instance_id"].(string)
			if !ok || instanceID == "" {
				warnings = append(warnings, fmt.Sprintf("active EC2 record %s has no instance ID; ingress cannot be inspected", path))
				continue
			}
			region, err := text("region")
			if err != nil {
				return nil, nil, err
			}
			var profile *string
			if member, ok := value["aws_profile"].(string); ok {
				profile = &member
			}
			resources = append(resources, Ec2Resource{InstanceID: instanceID, Region: region, AwsProfile: profile})
		default:
			return nil, nil, fmt.Errorf("unknown EC2 resource state %s in %s", core.RustDebugString(state), path)
		}
	}
	return resources, warnings, nil
}

type Ec2IngressCheck struct {
	InstanceID       string
	SecurityGroupIDs []string
	Admitted         bool
	AuthorizedGroup  *string
}

// Inspect ingress for B's IPv4, optionally authorizing one source group.
// The caller must obtain the user's explicit choice before setting `authorize`.
func CheckEC2Ingress(clientArg *AwsEc2Client, resource *Ec2Resource, destinationIP net.IP, authorize bool) (Ec2IngressCheck, error) {
	network, err := clientArg.DescribeInstance(resource.InstanceID, &resource.Region, resource.AwsProfile)
	if err != nil {
		return Ec2IngressCheck{}, err
	}
	admitted := false
	for _, group := range network.SecurityGroupIDs {
		cidrs, err := clientArg.DescribeSSHIngressCidrs(group, &resource.Region, resource.AwsProfile)
		if err != nil {
			return Ec2IngressCheck{}, err
		}
		for _, cidr := range cidrs {
			contained, err := cidrContains(cidr, destinationIP)
			if err != nil {
				return Ec2IngressCheck{}, err
			}
			admitted = admitted || contained
		}
	}
	var authorizedGroup *string
	if !admitted && authorize {
		if len(network.SecurityGroupIDs) == 0 {
			return Ec2IngressCheck{}, errors.New("instance has no security group to authorize")
		}
		group := network.SecurityGroupIDs[0]
		key := Ec2GrantKeySSH(group, destinationIP.String()+"/32")
		region := resource.Region
		route := NewEc2GrantRoute(&region, resource.AwsProfile)
		err := clientArg.AuthorizeIngress(&key, &route, "Mjolnir migration destination SSH")
		if err == nil {
			authorizedGroup = &group
		} else if !ec2GrantDuplicate(err) {
			return Ec2IngressCheck{}, err
		}
		admitted = true
	}
	return Ec2IngressCheck{
		InstanceID:       resource.InstanceID,
		SecurityGroupIDs: network.SecurityGroupIDs,
		Admitted:         admitted,
		AuthorizedGroup:  authorizedGroup,
	}, nil
}

// ec2GrantDuplicate is whether authorizing found the rule already there
// (`Ec2ApiError::Duplicate`), which leaves the group admitted without this
// call having granted anything.
func ec2GrantDuplicate(err error) bool {
	_, duplicate := classifyEc2Error(err).(Ec2ApiErrorDuplicate)
	return duplicate
}

func cidrContains(cidr string, ip net.IP) (bool, error) {
	networkText, prefixText, found := strings.Cut(cidr, "/")
	if !found {
		return false, errors.New("invalid IPv4 CIDR")
	}
	network, ok := parseIPv4(networkText)
	if !ok {
		return false, errors.New("invalid IPv4 address syntax")
	}
	prefix, err := parseRustU32(prefixText)
	if err != nil {
		return false, err
	}
	if prefix > 32 {
		return false, errors.New("invalid IPv4 CIDR prefix")
	}
	var mask uint32
	if prefix != 0 {
		mask = math.MaxUint32 << (32 - prefix)
	}
	v4 := ip.To4()
	if v4 == nil {
		return false, errors.New("invalid IPv4 address syntax")
	}
	address := uint32(v4[0])<<24 | uint32(v4[1])<<16 | uint32(v4[2])<<8 | uint32(v4[3])
	return address&mask == network&mask, nil
}

// Check a destination path without following its final symlink.
func DestinationPathExists(executor core.CommandExecutor, destination *core.SshTarget, path string) (bool, error) {
	if !utf8.ValidString(path) {
		return false, errors.New("destination path is not UTF-8")
	}
	command := core.SSHCommand(core.SshTrafficClassControl, destination,
		[]string{"sh", "-c", "test -e \"$1\" || test -L \"$1\"", "mj", path}).
		WithPurpose("inspect migration destination path")
	result, err := executor.Execute(&command)
	if err != nil {
		return false, err
	}
	switch result.Status {
	case 0:
		return true, nil
	case 1:
		return false, nil
	}
	return false, fmt.Errorf("destination path probe failed (%d): %s", result.Status, strings.TrimSpace(core.LossyUTF8(result.Stderr)))
}

// From B, verify its effective SSH configuration can reach A, the expected
// store identity is present, and the container engines still exist on A.
func ProbeSourceFromDestination(executor core.CommandExecutor, destination *core.SshTarget, source *core.SshTarget, sourceDataRoot string, expectedIdentity string, engines []string) (string, error) {
	arguments, err := sourceProbeArguments(sourceDataRoot, expectedIdentity, engines)
	if err != nil {
		return "", err
	}
	output, err := probeNestedSSH(executor, destination, source, arguments)
	if err != nil {
		return "", err
	}
	text, err := stringFromUTF8(output)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(text), nil
}

// The same probe, run by B itself: `executor` runs on B, so `ssh` there uses
// B's own OpenSSH configuration and keys.
func ProbeSourceDirectly(executor core.CommandExecutor, source *core.SshTarget, sourceDataRoot string, expectedIdentity string, engines []string, readOnly bool) (string, error) {
	arguments, err := sourceProbeArguments(sourceDataRoot, expectedIdentity, engines)
	if err != nil {
		return "", err
	}
	output, err := probeSSHDirectly(executor, source, arguments, readOnly)
	if err != nil {
		return "", err
	}
	text, err := stringFromUTF8(output)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(text), nil
}

func sourceProbeArguments(sourceDataRoot string, expectedIdentity string, engines []string) ([]string, error) {
	identity := core.DataLayoutAt(sourceDataRoot).InstanceIdentity()
	if !utf8.ValidString(identity) {
		return nil, errors.New("source instance-identity path is not UTF-8")
	}
	arguments := []string{"sh", "-c", "set -eu; id -un; test \"$(cat \"$1\")\" = \"$2\"; shift 2; for engine do command -v \"$engine\" >/dev/null; done", "mj", identity, expectedIdentity}
	return append(arguments, engines...), nil
}

// Probe a third host with the SSH configuration and credentials effective on B.
func ProbeThirdHostFromDestination(executor core.CommandExecutor, destination *core.SshTarget, thirdHost *core.SshTarget) error {
	_, err := probeNestedSSH(executor, destination, thirdHost, []string{"true"})
	return err
}

// The third-host probe, run by B itself.
func ProbeThirdHostDirectly(executor core.CommandExecutor, thirdHost *core.SshTarget, readOnly bool) error {
	_, err := probeSSHDirectly(executor, thirdHost, []string{"true"}, readOnly)
	return err
}

func batchModeCommand(target *core.SshTarget, arguments []string, readOnly bool) core.CommandSpec {
	// The receiver's preflight is read-only, including during --dry-run. A
	// shared SSH session would create its control socket under the data root;
	// accepting or updating host keys could also write the user's files.
	args := []string{
		"-T",
		"-o",
		"BatchMode=yes",
		"-o",
		"ClearAllForwardings=yes",
		"-o",
		"ControlMaster=no",
		"-o",
		"ControlPath=none",
	}
	if readOnly {
		args = append(args, "-o", "StrictHostKeyChecking=yes", "-o", "UpdateHostKeys=no")
	}
	args = append(args, target.SSHArgs...)
	args = append(args, target.Destination)
	args = append(args, core.RemoteCommandLine(arguments))
	return core.NewCommandSpec("ssh", args).WithUnsharedSSHHost(target)
}

func probeSSHDirectly(executor core.CommandExecutor, target *core.SshTarget, arguments []string, readOnly bool) ([]byte, error) {
	if strings.HasPrefix(target.Destination, "-") {
		return nil, errors.New("SSH destination cannot start with '-'")
	}
	command := batchModeCommand(target, arguments, readOnly).WithPurpose("probe SSH from migration destination")
	output, err := executor.Execute(&command)
	if err != nil {
		return nil, err
	}
	if output.Status != 0 {
		note := ""
		if readOnly {
			note = " (dry-run probes require an already trusted host key)"
		}
		return nil, fmt.Errorf("destination cannot reach %s over SSH%s: %s", target.Destination, note, strings.TrimSpace(core.LossyUTF8(output.Stderr)))
	}
	return output.Stdout, nil
}

func probeNestedSSH(executor core.CommandExecutor, destination *core.SshTarget, target *core.SshTarget, arguments []string) ([]byte, error) {
	inner := batchModeCommand(target, arguments, false)
	command := append([]string{inner.Program}, inner.Args...)
	outer := core.SSHCommand(core.SshTrafficClassControl, destination, command).WithPurpose("probe SSH from migration destination")
	output, err := executor.Execute(&outer)
	if err != nil {
		return nil, err
	}
	if output.Status != 0 {
		return nil, fmt.Errorf("destination cannot reach %s over SSH: %s", target.Destination, strings.TrimSpace(core.LossyUTF8(output.Stderr)))
	}
	return output.Stdout, nil
}

// localRuntimeTemplate is whether a target template runs on the controller's
// own machine: the templates a migration keeps with the old host.
func localRuntimeTemplate(target core.TargetTemplate) bool {
	switch target.(type) {
	case core.TargetTemplateLocalBare, core.TargetTemplateLocalPodman, core.TargetTemplateLocalDocker, core.TargetTemplateAppleContainer:
		return true
	default:
		return false
	}
}

// configRelativeCredential is where a credential sits under the source
// configuration directory, outside its nested stores.
func configRelativeCredential(source string, oldConfigRoot string) (string, bool) {
	relative, ok := core.StripNormalPrefix(source, oldConfigRoot)
	if !ok || core.PathStartsWith(relative, "instances") {
		return "", false
	}
	return relative, true
}

// pathSetKey is the key two paths share in a set exactly when Rust's
// `PathBuf` calls them equal: by component, so a trailing or repeated
// separator makes no difference. The key is the components joined onto an
// empty base, as the transfer's walk builds a relative path.
func pathSetKey(path string) string {
	key := ""
	for _, component := range core.PathComponents(path) {
		key = core.PathPush(key, component)
	}
	return key
}

// parseIPv4 is `Ipv4Addr::from_str`: four decimal octets without leading
// zeros, and nothing else.
func parseIPv4(text string) (uint32, bool) {
	parts := strings.Split(text, ".")
	if len(parts) != 4 {
		return 0, false
	}
	var address uint32
	for _, part := range parts {
		if part == "" || len(part) > 3 || (len(part) > 1 && part[0] == '0') {
			return 0, false
		}
		value := 0
		for index := 0; index < len(part); index++ {
			if part[index] < '0' || part[index] > '9' {
				return 0, false
			}
			value = value*10 + int(part[index]-'0')
		}
		if value > 255 {
			return 0, false
		}
		address = address<<8 | uint32(value)
	}
	return address, true
}

// parseRustU32 is `str::parse::<u32>`, failing with the text of Rust's
// ParseIntError. One leading `+` is accepted.
func parseRustU32(text string) (uint32, error) {
	if text == "" {
		return 0, errors.New("cannot parse integer from empty string")
	}
	digits := strings.TrimPrefix(text, "+")
	if digits == "" {
		return 0, errors.New("invalid digit found in string")
	}
	for index := 0; index < len(digits); index++ {
		if digits[index] < '0' || digits[index] > '9' {
			return 0, errors.New("invalid digit found in string")
		}
	}
	value, err := strconv.ParseUint(digits, 10, 32)
	if err != nil {
		return 0, errors.New("number too large to fit in target type")
	}
	return uint32(value), nil
}

// queryTextColumn is the first column of every row the query returns.
func queryTextColumn(connection *store.Connection, query string) ([]string, error) {
	rows, err := connection.Query(query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var texts []string
	for rows.Next() {
		var text string
		if err := rows.Scan(&text); err != nil {
			return nil, err
		}
		texts = append(texts, text)
	}
	return texts, rows.Err()
}

// decodeJSONText is `serde_json::from_str::<T>`.
func decodeJSONText(text string, value any) error {
	if err := core.SerdeJSONValueError([]byte(text)); err != nil {
		return err
	}
	return json.Unmarshal([]byte(text), value)
}

// parseJSONValue is `serde_json::from_slice::<serde_json::Value>`.
func parseJSONValue(raw []byte) (any, error) {
	if err := core.SerdeJSONValueError(raw); err != nil {
		return nil, err
	}
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		return nil, err
	}
	return value, nil
}
