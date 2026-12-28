// Port of mj-controller/src/migrate/rewrite.rs.

package controller

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// Replace a session's shared Codex login with a private copy after cutover.
func DetachCodexAuthSymlink(workerRoot string) (bool, error) {
	profile := filepath.Join(workerRoot, "profile")
	metadata, err := os.Lstat(profile)
	if err != nil {
		return false, err
	}
	if core.ModeIsLink(metadata.Mode()) || !metadata.IsDir() {
		return false, nil
	}
	auth := filepath.Join(profile, "auth.json")
	metadata, err = os.Lstat(auth)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if metadata.Mode()&fs.ModeSymlink == 0 {
		return false, nil
	}
	bytes, err := os.ReadFile(auth)
	if err != nil {
		return false, fmt.Errorf("read Codex login through symlink: %w", err)
	}
	if err := core.SerdeJSONValueError(bytes); err != nil {
		return false, fmt.Errorf("validate Codex login JSON: %w", err)
	}
	temporary, err := os.CreateTemp(profile, ".tmp")
	if err != nil {
		return false, err
	}
	// The temporary file goes with a failed replacement, as a NamedTempFile
	// does when it is dropped unpersisted.
	persisted := false
	defer func() {
		if !persisted {
			_ = temporary.Close()
			_ = os.Remove(temporary.Name())
		}
	}()
	if err := temporary.Chmod(0o600); err != nil {
		return false, err
	}
	if _, err := temporary.Write(bytes); err != nil {
		return false, err
	}
	if err := temporary.Sync(); err != nil {
		return false, err
	}
	if err := temporary.Close(); err != nil {
		return false, err
	}
	if err := os.Rename(temporary.Name(), auth); err != nil {
		return false, fmt.Errorf("replace Codex login symlink: %w", err)
	}
	persisted = true
	return true, nil
}

// Inputs captured on the source before its staged configuration is edited.
//
// Rust derives: Debug, Clone, Serialize, Deserialize
type StagedConfigRewriteSpec struct {
	configAlias     string             // Derived from the store rewrite spec on the receiver.
	OldConfigRoot   string             `json:"old_config_root"`
	NewConfigRoot   string             `json:"new_config_root"`
	OldHome         string             `json:"old_home"`
	NewHome         string             `json:"new_home"`
	SourceMachineID core.MachineID     `json:"source_machine_id"`
	SourceSSH       core.SshConnection `json:"source_ssh"`
	// Every old template ID and local kind recorded by the store inventory.
	HistoricalLocalTemplates map[string]map[string]struct{} `json:"historical_local_templates"`
}

func (s *StagedConfigRewriteSpec) migrationPaths() core.MigrationPaths {
	return core.MigrationPaths{
		OldConfig: s.OldConfigRoot, ConfigAlias: s.configAlias, NewConfig: s.NewConfigRoot,
		OldHome: s.OldHome, NewHome: s.NewHome,
	}
}

// stagedConfigRewriteSpecWire is the spec as serde writes it: the kinds of
// each template are a `BTreeSet<String>`, an array in sorted order.
type stagedConfigRewriteSpecWire struct {
	OldConfigRoot            string              `json:"old_config_root"`
	NewConfigRoot            string              `json:"new_config_root"`
	OldHome                  string              `json:"old_home"`
	NewHome                  string              `json:"new_home"`
	SourceMachineID          core.MachineID      `json:"source_machine_id"`
	SourceSSH                core.SshConnection  `json:"source_ssh"`
	HistoricalLocalTemplates map[string][]string `json:"historical_local_templates"`
}

// MarshalJSON writes the template kinds as serde writes a BTreeSet: sorted,
// and a map with no entries as `{}`.
func (s StagedConfigRewriteSpec) MarshalJSON() ([]byte, error) {
	templates := make(map[string][]string, len(s.HistoricalLocalTemplates))
	for id, kinds := range s.HistoricalLocalTemplates {
		templates[id] = slices.Sorted(maps.Keys(kinds))
	}
	return core.SerdeJSON(stagedConfigRewriteSpecWire{
		OldConfigRoot:            s.OldConfigRoot,
		NewConfigRoot:            s.NewConfigRoot,
		OldHome:                  s.OldHome,
		NewHome:                  s.NewHome,
		SourceMachineID:          s.SourceMachineID,
		SourceSSH:                s.SourceSSH,
		HistoricalLocalTemplates: templates,
	})
}

// UnmarshalJSON requires every field, as serde's derive does.
func (s *StagedConfigRewriteSpec) UnmarshalJSON(data []byte) error {
	var wire stagedConfigRewriteSpecWire
	if err := core.SerdeDecodeStruct(data, &wire, false); err != nil {
		return err
	}
	templates := make(map[string]map[string]struct{}, len(wire.HistoricalLocalTemplates))
	for id, kinds := range wire.HistoricalLocalTemplates {
		set := make(map[string]struct{}, len(kinds))
		for _, kind := range kinds {
			set[kind] = struct{}{}
		}
		templates[id] = set
	}
	*s = StagedConfigRewriteSpec{
		OldConfigRoot:            wire.OldConfigRoot,
		NewConfigRoot:            wire.NewConfigRoot,
		OldHome:                  wire.OldHome,
		NewHome:                  wire.NewHome,
		SourceMachineID:          wire.SourceMachineID,
		SourceSSH:                wire.SourceSSH,
		HistoricalLocalTemplates: templates,
	}
	return nil
}

// sshConnectionsEqual is the derived `PartialEq` of Rust's `SshConnection`.
func sshConnectionsEqual(a *core.SshConnection, b *core.SshConnection) bool {
	return a.Host == b.Host &&
		optionalStringEqual(a.User, b.User) &&
		optionalStringEqual(a.IdentityFile, b.IdentityFile) &&
		slices.Equal(a.ExtraArgs, b.ExtraArgs)
}

func optionalStringEqual(a *string, b *string) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// ownedSSHConnection is a copy of ssh whose identity file and arguments no
// other connection shares, so relocating its paths changes this one only.
func ownedSSHConnection(ssh core.SshConnection) core.SshConnection {
	if ssh.IdentityFile != nil {
		identity := *ssh.IdentityFile
		ssh.IdentityFile = &identity
	}
	ssh.ExtraArgs = slices.Clone(ssh.ExtraArgs)
	return ssh
}

// relocateSSHPaths moves the identity file and arguments of ssh from the old
// configuration and home to the new ones.
func relocateSSHPaths(identityFile **string, args []string, spec *StagedConfigRewriteSpec) {
	if *identityFile != nil {
		identity := **identityFile
		spec.migrationPaths().RelocateSSHIdentityPath(&identity)
		*identityFile = &identity
	}
	spec.migrationPaths().RelocateSSHArgs(args)
}

// Add a machine for the source and equivalent SSH templates while keeping
// this host's local templates available for new sessions.
func RewriteStagedConfigAndFiles(sourceConfigPath string, outputConfigPath string, spec *StagedConfigRewriteSpec) (store.SourceTemplateMap, error) {
	if sourceConfigPath == outputConfigPath {
		return nil, errors.New("source and output config paths must differ")
	}
	if spec.SourceSSH.Host == "local" {
		return nil, errors.New("source host alias 'local' is reserved; choose another --source-host alias for host A")
	}
	loaded, err := core.ConfigLoadFrom(sourceConfigPath)
	if err != nil {
		return nil, err
	}
	config := loaded.WithLocalTargets()
	sourceSSH := ownedSSHConnection(spec.SourceSSH)
	if sourceSSH.IdentityFile != nil {
		spec.migrationPaths().RelocateEc2Path(sourceSSH.IdentityFile)
	}
	spec.migrationPaths().RelocateEc2SSHArgs(sourceSSH.ExtraArgs)
	if spec.SourceMachineID.IsLocal() {
		return nil, errors.New("source machine ID must differ from local")
	}
	if _, exists := config.Machines[spec.SourceMachineID]; exists {
		return nil, errors.New("source machine ID already exists")
	}
	for _, machine := range config.Machines {
		if ssh, ok := machine.(core.MachineSsh); ok && sshConnectionsEqual(&ssh.SSH, &sourceSSH) {
			return nil, errors.New("source SSH connection is already configured")
		}
	}
	// The machines and targets are this function's own: they are copied
	// before their paths move, so no other config shares what is changed.
	config.Machines = maps.Clone(config.Machines)
	for id, machine := range config.Machines {
		switch machine := machine.(type) {
		case core.MachineSsh:
			machine.SSH = ownedSSHConnection(machine.SSH)
			relocateSSHPaths(&machine.SSH.IdentityFile, machine.SSH.ExtraArgs, spec)
			config.Machines[id] = machine
		case core.MachineAwsEc2:
			machine.SSHArgs = slices.Clone(machine.SSHArgs)
			relocateSSHPaths(&machine.IdentityFile, machine.SSHArgs, spec)
			config.Machines[id] = machine
		case core.MachineLocal:
		}
	}
	// Fused target settings carry a second copy of SSH options; keep the
	// resolved templates consistent with their machine when saving.
	config.Targets = maps.Clone(config.Targets)
	for id, target := range config.Targets {
		switch target := target.(type) {
		case core.TargetTemplateSshBare:
			target.SSH = ownedSSHConnection(target.SSH)
			relocateSSHPaths(&target.SSH.IdentityFile, target.SSH.ExtraArgs, spec)
			config.Targets[id] = target
		case core.TargetTemplateSshPodman:
			target.SSH = ownedSSHConnection(target.SSH)
			relocateSSHPaths(&target.SSH.IdentityFile, target.SSH.ExtraArgs, spec)
			config.Targets[id] = target
		case core.TargetTemplateSshDocker:
			target.SSH = ownedSSHConnection(target.SSH)
			relocateSSHPaths(&target.SSH.IdentityFile, target.SSH.ExtraArgs, spec)
			config.Targets[id] = target
		case core.TargetTemplateSshAppleContainer:
			target.SSH = ownedSSHConnection(target.SSH)
			relocateSSHPaths(&target.SSH.IdentityFile, target.SSH.ExtraArgs, spec)
			config.Targets[id] = target
		case core.TargetTemplateSshNitro:
			target.SSH = ownedSSHConnection(target.SSH)
			relocateSSHPaths(&target.SSH.IdentityFile, target.SSH.ExtraArgs, spec)
			config.Targets[id] = target
		case core.TargetTemplateAwsEc2:
			target.SSHArgs = slices.Clone(target.SSHArgs)
			relocateSSHPaths(&target.IdentityFile, target.SSHArgs, spec)
			config.Targets[id] = target
		default:
		}
	}
	localID := core.MachineID(core.LocalMachineID)
	if config.Machines == nil {
		config.Machines = map[core.MachineID]core.Machine{}
	}
	existing, found := config.Machines[localID]
	if !found {
		existing = core.MachineLocal{}
		config.Machines[localID] = existing
	}
	local, isLocal := existing.(core.MachineLocal)
	if !isLocal {
		return nil, errors.New("local machine is not local")
	}
	buildCache := local.TargetBuildCache
	local.TargetBuildCache = nil
	config.Machines[localID] = local
	config.Machines[spec.SourceMachineID] = core.MachineSsh{
		SSH:              ownedSSHConnection(sourceSSH),
		WorkspacePrefix:  core.DefaultWorkspacePrefix,
		TargetBuildCache: buildCache,
	}
	type localTemplate struct {
		id     string
		kind   string
		suffix string
		target core.TargetTemplate
	}
	var localTemplates []localTemplate
	for _, id := range slices.Sorted(maps.Keys(config.Targets)) {
		target := config.Targets[id]
		if kind, suffix, ok := rewriteStagedConfigAndFilesKindAndSuffix(target); ok {
			localTemplates = append(localTemplates, localTemplate{id: id, kind: kind, suffix: suffix, target: target})
		}
	}
	mapping := store.SourceTemplateMap{}
	byKind := map[string]string{}
	for _, entry := range localTemplates {
		base := fmt.Sprintf("%s-%s", spec.SourceMachineID, entry.suffix)
		id := base
		if _, taken := byKind[entry.kind]; taken {
			id = fmt.Sprintf("%s-%s", base, entry.id)
		}
		if _, exists := config.Targets[id]; exists {
			return nil, fmt.Errorf("migrated target ID %s already exists", core.RustDebugString(id))
		}
		config.Targets[id] = rewriteStagedConfigAndFilesSSHTemplate(entry.target, &sourceSSH)
		if bare, ok := entry.target.(core.TargetTemplateLocalBare); ok {
			// They name the source's directories, as its build cache does.
			bare.WritablePaths = nil
			config.Targets[entry.id] = bare
		}
		if _, taken := byKind[entry.kind]; !taken {
			byKind[entry.kind] = id
		}
		if mapping[entry.id] == nil {
			mapping[entry.id] = map[string]string{}
		}
		mapping[entry.id][entry.kind] = id
	}
	for _, oldID := range slices.Sorted(maps.Keys(spec.HistoricalLocalTemplates)) {
		for _, kind := range slices.Sorted(maps.Keys(spec.HistoricalLocalTemplates[oldID])) {
			if _, recorded := mapping[oldID][kind]; recorded {
				continue
			}
			id, known := byKind[kind]
			if !known {
				defaults := core.DefaultConfig().WithLocalTargets()
				var container *core.ContainerTemplate
				for _, defaultID := range slices.Sorted(maps.Keys(defaults.Targets)) {
					if container = defaults.Targets[defaultID].Container(); container != nil {
						break
					}
				}
				if container == nil {
					return nil, errors.New("no default container settings")
				}
				var target core.TargetTemplate
				switch kind {
				case "local-bare":
					target = core.TargetTemplateLocalBare{}
				case "local-podman":
					target = core.TargetTemplateLocalPodman{ContainerTemplate: *container}
				case "local-docker":
					target = core.TargetTemplateLocalDocker{ContainerTemplate: *container}
				case "apple-container":
					target = core.TargetTemplateAppleContainer{ContainerTemplate: *container}
				default:
					return nil, fmt.Errorf("unknown historical local runtime %s", core.RustDebugString(kind))
				}
				_, suffix, _ := rewriteStagedConfigAndFilesKindAndSuffix(target)
				id = fmt.Sprintf("%s-%s", spec.SourceMachineID, suffix)
				if _, exists := config.Targets[id]; exists {
					return nil, fmt.Errorf("migrated target ID %s already exists", core.RustDebugString(id))
				}
				config.Targets[id] = rewriteStagedConfigAndFilesSSHTemplate(target, &sourceSSH)
				byKind[kind] = id
			}
			if mapping[oldID] == nil {
				mapping[oldID] = map[string]string{}
			}
			mapping[oldID][kind] = id
		}
	}
	for id, profile := range config.Profiles {
		managed := profile.Kind.ManagedProfileHomeIn(spec.OldConfigRoot, id)
		expandedHome, err := core.ExpandHome(profile.Home, &spec.OldHome)
		if err != nil {
			return nil, err
		}
		if core.PathEqual(expandedHome, managed) {
			profile.Home = profile.Kind.ManagedProfileHomeIn(spec.NewConfigRoot, id)
		} else if relative, ok := core.StripNormalPrefix(expandedHome, spec.OldHome); ok {
			profile.Home = core.PathPush(spec.NewHome, relative)
		}
		config.Profiles[id] = profile
	}
	relocateCredential := func(path *string) error {
		expanded, err := core.ExpandHome(*path, &spec.OldHome)
		if err != nil {
			return err
		}
		*path = expanded
		spec.migrationPaths().RelocateSSHIdentityPath(path)
		return nil
	}
	if config.Github.SessionTokenPath != nil {
		path := *config.Github.SessionTokenPath
		if err := relocateCredential(&path); err != nil {
			return nil, err
		}
		config.Github.SessionTokenPath = &path
	}
	if config.Github.App != nil {
		app := *config.Github.App
		if err := relocateCredential(&app.PrivateKeyPath); err != nil {
			return nil, err
		}
		config.Github.App = &app
	}
	config.Daemon = core.DefaultDaemonConfig()
	if err := config.Validate(); err != nil {
		return nil, err
	}
	if err := config.SaveTo(outputConfigPath); err != nil {
		return nil, err
	}
	return mapping, nil
}

// Nested in `rewrite_staged_config_and_files` in Rust.
func rewriteStagedConfigAndFilesKindAndSuffix(target core.TargetTemplate) (string, string, bool) {
	switch target.(type) {
	case core.TargetTemplateLocalBare:
		return "local-bare", "bare", true
	case core.TargetTemplateLocalPodman:
		return "local-podman", "podman", true
	case core.TargetTemplateLocalDocker:
		return "local-docker", "docker", true
	case core.TargetTemplateAppleContainer:
		return "apple-container", "apple-container", true
	default:
		return "", "", false
	}
}

// Nested in `rewrite_staged_config_and_files` in Rust.
func rewriteStagedConfigAndFilesSSHTemplate(target core.TargetTemplate, ssh *core.SshConnection) core.TargetTemplate {
	owned := ownedSSHConnection(*ssh)
	switch target := target.(type) {
	case core.TargetTemplateLocalBare:
		return core.TargetTemplateSshBare{
			SSH:             owned,
			Permissions:     core.PermissionModeGuardian,
			WorkspacePrefix: core.DefaultWorkspacePrefix,
			WritablePaths:   target.WritablePaths,
		}
	case core.TargetTemplateLocalPodman:
		return core.TargetTemplateSshPodman{SSH: owned, ContainerTemplate: target.ContainerTemplate}
	case core.TargetTemplateLocalDocker:
		return core.TargetTemplateSshDocker{SSH: owned, ContainerTemplate: target.ContainerTemplate}
	case core.TargetTemplateAppleContainer:
		return core.TargetTemplateSshAppleContainer{SSH: owned, ContainerTemplate: target.ContainerTemplate}
	case core.TargetTemplateAwsEc2, core.TargetTemplateSshBare, core.TargetTemplateSshPodman,
		core.TargetTemplateSshDocker, core.TargetTemplateSshAppleContainer, core.TargetTemplateSshNitro:
		panic("unreachable: ssh_template takes a local runtime")
	}
	panic("unreachable: ssh_template takes a local runtime")
}
