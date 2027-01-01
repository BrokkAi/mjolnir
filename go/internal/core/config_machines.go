// Port of mj-core/src/config/machines.rs.
//
// Machines (the hosts sessions run on) and the stored form of the runtimes
// that run on them.
//
// The configuration file keeps these apart. [machines.<id>] describes a host:
// this computer (always present, always called `local`), an SSH host, or an
// EC2 launch template. Each machine owns its SSH connection details, the
// remote directory bare runtimes keep workspaces in, and the mbx build cache
// every runtime on that machine shares. [targets.<id>] describes a runtime --
// `bare`, `podman`, `docker`, `apple-container` or `nitro` -- and names the
// machine it runs on.
//
// In memory nothing is split: every consumer still matches on the fused
// TargetTemplate, which pairs a host with a runtime. This file is the only
// place that joins a stored runtime to its machine (ResolveTarget) and takes a
// fused target back apart (StoredTargetOf).

package core

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

// LocalMachineID is the id of the machine Mjolnir itself runs on. It always
// exists, whether or not the file has a [machines.local] table.
const LocalMachineID = "local"

// MachineID is the id of a machine: the key of a [machines.<id>] table, the
// machine a runtime names, and the machine_id a stored placement records.
//
// Holding one proves the text passed ValidateID, so a machine id read from
// the file, the database or the API is checked once, where it enters:
// NewMachineID and the JSON and text decoders validate. Go cannot forbid the
// conversion MachineID(text); other code converts unchecked text only to look
// a machine up, which Rust does through Borrow<str>.
type MachineID string

// NewMachineID is a machine id, or an error naming why id is not one.
func NewMachineID(id string) (MachineID, error) {
	if err := ValidateID("machine", id); err != nil {
		return "", err
	}
	return MachineID(id), nil
}

// IsLocal reports whether id names the machine Mjolnir itself runs on.
func (id MachineID) IsLocal() bool { return id == LocalMachineID }

func (id MachineID) String() string { return string(id) }

// UnmarshalJSON reads a machine id string and validates it (serde
// try_from = "String").
func (id *MachineID) UnmarshalJSON(data []byte) error {
	var text string
	if err := json.Unmarshal(data, &text); err != nil {
		return err
	}
	parsed, err := NewMachineID(text)
	if err != nil {
		return err
	}
	*id = parsed
	return nil
}

// UnmarshalText validates a machine id used as a map key.
func (id *MachineID) UnmarshalText(text []byte) error {
	parsed, err := NewMachineID(string(text))
	if err != nil {
		return err
	}
	*id = parsed
	return nil
}

func localMachineID() MachineID { return LocalMachineID }

func isLocalMachineID(id MachineID) bool { return id.IsLocal() }

// Machine is one host that runtimes run on (tag = "kind", kebab-case). Fields
// of this type are read with UnmarshalMachineJSON.
//
//sumtype:decl
type Machine interface {
	isMachine()
	// KindName is the `kind` spelling used in the configuration file.
	KindName() string
	// BuildCache is the build cache every runtime on this machine shares,
	// when it has overrides of its own.
	BuildCache() *TargetBuildCache
	validate(id MachineID) error
	MarshalJSON() ([]byte, error)
}

// MachineLocal is this computer. Only the id `local` may hold it.
type MachineLocal struct {
	TargetBuildCache *TargetBuildCache
}

type MachineSsh struct {
	SSH SshConnection
	// WorkspacePrefix is where bare runtimes on this machine keep their
	// workspaces, relative to the login home.
	WorkspacePrefix  string
	TargetBuildCache *TargetBuildCache
}

// MachineAwsEc2 is an EC2 launch template. Instances from it run a bare
// harness only.
type MachineAwsEc2 struct {
	AWSProfile            *string          `json:"aws_profile,omitempty"`
	Region                string           `json:"region"`
	LaunchTemplate        string           `json:"launch_template"`
	LaunchTemplateVersion *string          `json:"launch_template_version,omitempty"`
	SSHUser               string           `json:"ssh_user"`
	AddressSource         AwsAddressSource `json:"address_source"`
	IdentityFile          *string          `json:"identity_file,omitempty"`
	SSHArgs               []string         `json:"ssh_args,omitempty"`
}

func machineKindName(m Machine) string {
	switch m.(type) {
	case MachineLocal:
		return "local"
	case MachineSsh:
		return "ssh"
	case MachineAwsEc2:
		return "aws-ec2"
	}
	panic(fmt.Sprintf("unknown machine %T", m))
}

func machineBuildCache(m Machine) *TargetBuildCache {
	switch m := m.(type) {
	case MachineLocal:
		return m.TargetBuildCache
	case MachineSsh:
		return m.TargetBuildCache
	case MachineAwsEc2:
		// An EC2 instance is created per session, so it shares no cache.
		return nil
	}
	panic(fmt.Sprintf("unknown machine %T", m))
}

// machineSetBuildCache replaces the build cache of the machine machine holds
// (Rust's Machine::set_build_cache); an EC2 machine has none.
func machineSetBuildCache(machine *Machine, value *TargetBuildCache) {
	switch m := (*machine).(type) {
	case MachineLocal:
		m.TargetBuildCache = value
		*machine = m
	case MachineSsh:
		m.TargetBuildCache = value
		*machine = m
	case MachineAwsEc2:
	}
}

func machineValidate(m Machine, id MachineID) error {
	switch m := m.(type) {
	case MachineLocal:
		if !isLocalMachineID(id) {
			return l10n.NewError("machine %s is this machine, which is always called %s",
				debugString(string(id)), debugString(LocalMachineID))
		}
		if m.TargetBuildCache != nil {
			return m.TargetBuildCache.validate(string(id), ThisMachineOS())
		}
		return nil
	case MachineSsh:
		if isLocalMachineID(id) {
			return l10n.NewError("machine %s is reserved for this machine", debugString(LocalMachineID))
		}
		if err := m.SSH.validate(string(id)); err != nil {
			return err
		}
		if err := validateWorkspacePrefix(m.WorkspacePrefix, "machine %s has an unsafe workspace prefix", debugString(string(id))); err != nil {
			return err
		}
		if m.TargetBuildCache != nil {
			return m.TargetBuildCache.validate(string(id), m.SSH.Os)
		}
		return nil
	case MachineAwsEc2:
		if isLocalMachineID(id) {
			return l10n.NewError("machine %s is reserved for this machine", debugString(LocalMachineID))
		}
		if configBlank(m.Region) || configBlank(m.LaunchTemplate) || configBlank(m.SSHUser) {
			return l10n.NewError("AWS machine %s requires region, launch_template, and ssh_user", debugString(string(id)))
		}
		if m.AWSProfile != nil && *m.AWSProfile == "" ||
			m.LaunchTemplateVersion != nil && *m.LaunchTemplateVersion == "" {
			return l10n.NewError("AWS machine %s contains an empty optional value", debugString(string(id)))
		}
		return nil
	}
	panic(fmt.Sprintf("unknown machine %T", m))
}

func marshalMachineJSON(m Machine) ([]byte, error) {
	var object serdeObject
	object.field("kind", m.KindName())
	switch m := m.(type) {
	case MachineLocal:
		object.fieldUnless(isDefaultTargetBuildCache(m.TargetBuildCache), "build_cache", m.TargetBuildCache)
	case MachineSsh:
		object.flatten(m.SSH)
		object.field("workspace_prefix", m.WorkspacePrefix)
		object.fieldUnless(isDefaultTargetBuildCache(m.TargetBuildCache), "build_cache", m.TargetBuildCache)
	case MachineAwsEc2:
		object.fieldUnless(m.AWSProfile == nil, "aws_profile", m.AWSProfile)
		object.field("region", m.Region)
		object.field("launch_template", m.LaunchTemplate)
		object.fieldUnless(m.LaunchTemplateVersion == nil, "launch_template_version", m.LaunchTemplateVersion)
		object.field("ssh_user", m.SSHUser)
		object.field("address_source", m.AddressSource)
		object.fieldUnless(m.IdentityFile == nil, "identity_file", m.IdentityFile)
		object.fieldUnless(len(m.SSHArgs) == 0, "ssh_args", m.SSHArgs)
	}
	return object.finish()
}

// UnmarshalMachineJSON reads a Machine.
func UnmarshalMachineJSON(data []byte) (Machine, error) {
	kind, err := serdeTag(data, "kind")
	if err != nil {
		return nil, err
	}
	fields, err := decodeObject(data)
	if err != nil {
		return nil, err
	}
	buildCache := func() (*TargetBuildCache, error) {
		raw, ok := fields["build_cache"]
		if !ok {
			return nil, nil
		}
		return unmarshalTargetBuildCacheJSON(raw)
	}
	switch kind {
	case "local":
		cache, err := buildCache()
		return MachineLocal{TargetBuildCache: cache}, err
	case "ssh":
		var connection SshConnection
		if err := json.Unmarshal(data, &connection); err != nil {
			return nil, err
		}
		value := MachineSsh{SSH: connection, WorkspacePrefix: defaultNamedMachinePrefix()}
		if prefix, ok := fields["workspace_prefix"]; ok {
			if err := json.Unmarshal(prefix, &value.WorkspacePrefix); err != nil {
				return nil, err
			}
		}
		value.TargetBuildCache, err = buildCache()
		return value, err
	case "aws-ec2":
		if err := requireFields(data, "region", "launch_template", "ssh_user"); err != nil {
			return nil, err
		}
		value := MachineAwsEc2{AddressSource: AwsAddressSourcePublicDNS}
		err := json.Unmarshal(data, &value)
		return value, err
	}
	return nil, serdeUnknownVariant(kind, "local", "ssh", "aws-ec2")
}

// validateMachines validates every machine in machines, plus the checks that
// only make sense across the whole collection.
func validateMachines(machines map[MachineID]Machine) error {
	ids := sortedKeys(machines)
	for _, id := range ids {
		if err := machines[id].validate(id); err != nil {
			return err
		}
	}
	type sshMachine struct {
		id         MachineID
		connection SshConnection
	}
	var ssh []sshMachine
	for _, id := range ids {
		if machine, ok := machines[id].(MachineSsh); ok {
			ssh = append(ssh, sshMachine{id, machine.SSH})
		}
	}
	for index, current := range ssh {
		for _, other := range ssh[:index] {
			if SSHConnectionEqual(other.connection, current.connection) {
				return l10n.NewError("machines %s and %s describe the same host",
					debugString(string(other.id)), debugString(string(current.id)))
			}
		}
	}
	return nil
}

// WorkspacePrefixError explains why bare sessions cannot use this machine's
// workspace directory. A saved machine can still have such a prefix.
func (m MachineSsh) WorkspacePrefixError(id MachineID) error {
	os, prefix := m.SSH.Os, m.WorkspacePrefix
	if _, ok := WorkspacePrefixForSSH(os, prefix); ok {
		return nil
	}
	if os.IsWindows() {
		return l10n.NewError(`machine %s: workspace_prefix %s must name a directory below the login's home, such as ~/workspaces, or below the root of a drive, such as C:\workspaces, without ..`,
			debugString(string(id)), debugString(prefix))
	}
	return l10n.NewError("machine %s: workspace_prefix %s must name a directory below the login's home, such as ~/workspaces, or an absolute path below the root, such as /srv/workspaces, without ..",
		debugString(string(id)), debugString(prefix))
}

// ValidateEditFrom refuses an edit that turned previous into c when it gives
// an SSH machine a workspace_prefix no session can use, by the rule that
// creates sessions. Validate cannot apply that rule, because it also runs on
// load: a file that holds such a prefix must keep loading, and saving any
// other setting must keep working. So a machine whose prefix and operating
// system the edit left alone passes.
func (c Config) ValidateEditFrom(previous Config) error {
	before, after := storedSSHMachines(previous), storedSSHMachines(c)
	for _, id := range sortedKeys(after) {
		now := after[id]
		err := now.WorkspacePrefixError(id)
		if err == nil {
			continue
		}
		was, existed := before[id]
		if !existed {
			was, existed = renamedSSHMachine(now.SSH, before, after)
		}
		if existed && was.SSH.Os == now.SSH.Os && was.WorkspacePrefix == now.WorkspacePrefix {
			continue
		}
		return err
	}
	return nil
}

// storedSSHMachines is every SSH machine a save of config would store,
// including one that only a runtime brings.
func storedSSHMachines(config Config) map[MachineID]MachineSsh {
	machines := make(map[MachineID]Machine, len(config.Machines))
	maps.Copy(machines, config.Machines)
	for _, id := range sortedKeys(config.Targets) {
		StoredTargetOf(id, config.Targets[id], machines)
	}
	ssh := map[MachineID]MachineSsh{}
	for id, machine := range machines {
		if machine, ok := machine.(MachineSsh); ok {
			ssh[id] = machine
		}
	}
	return ssh
}

// renamedSSHMachine is the machine of before that reached ssh under an id
// after no longer has. While that id is still there, the machine is a copy of
// it, not the same machine renamed.
func renamedSSHMachine(ssh SshConnection, before, after map[MachineID]MachineSsh) (MachineSsh, bool) {
	for _, id := range sortedKeys(before) {
		if _, kept := after[id]; !kept && SSHConnectionEqual(before[id].SSH, ssh) {
			return before[id], true
		}
	}
	return MachineSsh{}, false
}

// WithDetectedWindows is c with the SSH machine machineID recorded as a
// Windows host, after a probe over asked found that it runs Windows. This is
// the one place that record changes. The machine and every runtime on it take
// the new operating system together, because saving matches a runtime to its
// machine by the whole connection. changed is false when there is nothing to
// record: the machine already records Windows, or it no longer reaches asked,
// so the answer describes a host this configuration does not name. A Windows
// machine runs a bare harness only, so another runtime on it, a workspace
// directory Windows cannot use, or another machine already recording the
// host as Windows refuses the change and names the fix.
func (c Config) WithDetectedWindows(machineID MachineID, asked SshConnection) (updated Config, changed bool, err error) {
	machine, ok := c.Machines[machineID].(MachineSsh)
	asked.Os = SshHostOsPosix
	if !ok || !SSHConnectionEqual(machine.SSH, asked) {
		return c, false, nil
	}
	var runtimes []string
	// MachineRuntimes walks runtimes in id order, so the refusal names the
	// same runtime every time a machine has several that are not bare.
	for id, target := range c.MachineRuntimes(machineID) {
		if _, bare := target.(TargetTemplateSshBare); !bare {
			return c, false, RefusalPreconditionf(
				"%s runs Windows, where Mjolnir runs only a bare harness, but runtime %s (%s) runs on its machine %s. Remove that runtime in Settings › Runtimes, or point it at a Linux or macOS machine.",
				asked.Host, id, RuntimeKindName(target), string(machineID))
		}
		runtimes = append(runtimes, id)
	}
	machine.SSH.Os = SshHostOsWindows
	// Another machine may already record this host as Windows; recording it
	// here too would make two machines describe the same host.
	for _, otherID := range sortedKeys(c.Machines) {
		other, ok := c.Machines[otherID].(MachineSsh)
		if ok && otherID != machineID && SSHConnectionEqual(other.SSH, machine.SSH) {
			return c, false, RefusalPreconditionf(
				"%s runs Windows, and machine %s already records it as a Windows host, so machine %s would describe the same host. Remove one of the two machines in Settings › Machines.",
				asked.Host, string(otherID), string(machineID))
		}
	}
	if err := machine.WorkspacePrefixError(machineID); err != nil {
		return c, false, err
	}
	c.Machines = maps.Clone(c.Machines)
	c.Machines[machineID] = machine
	c.Targets = maps.Clone(c.Targets)
	for _, id := range runtimes {
		bare := c.Targets[id].(TargetTemplateSshBare)
		bare.SSH.Os = SshHostOsWindows
		c.Targets[id] = bare
	}
	return c, true, nil
}

// StoredTarget is one runtime as the configuration file stores it: a kind,
// the machine it runs on, and the settings that belong to the runtime rather
// than the host (tag = "kind", kebab-case). Fields of this type are read with
// UnmarshalStoredTargetJSON.
//
//sumtype:decl
type StoredTarget interface {
	isStoredTarget()
	// Machine is the machine this runtime runs on.
	Machine() MachineID
	container() *ContainerTemplate
	MarshalJSON() ([]byte, error)
}

type StoredTargetBare struct {
	MachineID MachineID
	// Permissions is only meaningful on an SSH machine; a bare runtime on
	// this machine always uses the configured approvals.
	Permissions *PermissionMode
	// WritablePaths is described on TargetTemplateLocalBare.
	WritablePaths []string
}

type StoredTargetPodman struct {
	MachineID         MachineID
	ContainerTemplate ContainerTemplate
}

type StoredTargetDocker struct {
	MachineID         MachineID
	ContainerTemplate ContainerTemplate
}

type StoredTargetAppleContainer struct {
	MachineID         MachineID
	ContainerTemplate ContainerTemplate
}

// StoredTargetNitro is an AWS Nitro Sandbox: a microVM per session on an EC2
// host reached over SSH. Only an SSH machine can hold it, so the machine is
// required.
type StoredTargetNitro struct {
	MachineID         MachineID
	ContainerTemplate ContainerTemplate
}

// storedTargetKinds is the five runtime kinds a version 11 configuration may
// name.
var storedTargetKinds = [5]string{"bare", "podman", "docker", "apple-container", "nitro"}

func storedTargetMachine(s StoredTarget) MachineID {
	switch s := s.(type) {
	case StoredTargetBare:
		return s.MachineID
	case StoredTargetPodman:
		return s.MachineID
	case StoredTargetDocker:
		return s.MachineID
	case StoredTargetAppleContainer:
		return s.MachineID
	case StoredTargetNitro:
		return s.MachineID
	}
	panic(fmt.Sprintf("unknown stored target %T", s))
}

func storedTargetContainer(s StoredTarget) *ContainerTemplate {
	var container ContainerTemplate
	switch s := s.(type) {
	case StoredTargetPodman:
		container = s.ContainerTemplate
	case StoredTargetDocker:
		container = s.ContainerTemplate
	case StoredTargetAppleContainer:
		container = s.ContainerTemplate
	case StoredTargetNitro:
		container = s.ContainerTemplate
	default:
		return nil
	}
	return &container
}

func storedTargetKind(s StoredTarget) string {
	switch s.(type) {
	case StoredTargetBare:
		return "bare"
	case StoredTargetPodman:
		return "podman"
	case StoredTargetDocker:
		return "docker"
	case StoredTargetAppleContainer:
		return "apple-container"
	case StoredTargetNitro:
		return "nitro"
	}
	panic(fmt.Sprintf("unknown stored target %T", s))
}

func marshalStoredTargetJSON(s StoredTarget) ([]byte, error) {
	var object serdeObject
	object.field("kind", storedTargetKind(s))
	_, nitro := s.(StoredTargetNitro)
	object.fieldUnless(!nitro && isLocalMachineID(s.Machine()), "machine", s.Machine())
	switch s := s.(type) {
	case StoredTargetBare:
		object.fieldUnless(s.Permissions == nil, "permissions", s.Permissions)
		object.fieldUnless(len(s.WritablePaths) == 0, "writable_paths", s.WritablePaths)
	default:
		object.flatten(*s.container())
	}
	return object.finish()
}

// UnmarshalStoredTargetJSON reads a StoredTarget.
func UnmarshalStoredTargetJSON(data []byte) (StoredTarget, error) {
	kind, err := serdeTag(data, "kind")
	if err != nil {
		return nil, err
	}
	fields, err := decodeObject(data)
	if err != nil {
		return nil, err
	}
	machine := localMachineID()
	if raw, ok := fields["machine"]; ok {
		if err := json.Unmarshal(raw, &machine); err != nil {
			return nil, err
		}
	} else if kind == "nitro" {
		return nil, missingField("machine")
	}
	container := func() (ContainerTemplate, error) {
		var value ContainerTemplate
		err := json.Unmarshal(data, &value)
		return value, err
	}
	switch kind {
	case "bare":
		value := StoredTargetBare{MachineID: machine}
		if raw, ok := fields["permissions"]; ok && string(raw) != "null" {
			var mode PermissionMode
			if err := json.Unmarshal(raw, &mode); err != nil {
				return nil, err
			}
			value.Permissions = &mode
		}
		if raw, ok := fields["writable_paths"]; ok {
			if err := json.Unmarshal(raw, &value.WritablePaths); err != nil {
				return nil, err
			}
		}
		return value, nil
	case "podman":
		value, err := container()
		return StoredTargetPodman{MachineID: machine, ContainerTemplate: value}, err
	case "docker":
		value, err := container()
		return StoredTargetDocker{MachineID: machine, ContainerTemplate: value}, err
	case "apple-container":
		value, err := container()
		return StoredTargetAppleContainer{MachineID: machine, ContainerTemplate: value}, err
	case "nitro":
		value, err := container()
		return StoredTargetNitro{MachineID: machine, ContainerTemplate: value}, err
	}
	return nil, serdeUnknownVariant(kind, storedTargetKinds[:]...)
}

// machineFor is the machine a runtime names, with `local` supplied even when
// the file has no [machines.local] table.
func machineFor(id string, machineID MachineID, machines map[MachineID]Machine) (Machine, error) {
	if machine, ok := machines[machineID]; ok {
		return machine, nil
	}
	if isLocalMachineID(machineID) {
		return MachineLocal{}, nil
	}
	return nil, l10n.NewError("target %s names machine %s, which is not defined", debugString(id), debugString(string(machineID)))
}

// ResolveTarget joins a stored runtime to its machine, producing the fused
// target every other part of Mjolnir works with.
func ResolveTarget(id string, target StoredTarget, machines map[MachineID]Machine) (TargetTemplate, error) {
	machineID := target.Machine()
	machine, err := machineFor(id, machineID, machines)
	if err != nil {
		return nil, err
	}
	if container := target.container(); container != nil && !isDefaultTargetBuildCache(container.BuildCache) {
		return nil, l10n.NewError("target %s sets build_cache, which now belongs to [machines.%s]", debugString(id), machineID)
	}
	withCache := func(container ContainerTemplate) ContainerTemplate {
		container.BuildCache = cloneTargetBuildCache(machine.BuildCache())
		return container
	}
	ec2Only := func() error {
		return l10n.NewError("target %s: an EC2 machine runs a bare harness only", debugString(id))
	}
	windowsBareOnly := func() error {
		return l10n.NewError("target %s: a Windows SSH machine runs a bare harness only", debugString(id))
	}
	switch target := target.(type) {
	case StoredTargetBare:
		switch machine := machine.(type) {
		case MachineLocal:
			if target.Permissions != nil {
				return nil, l10n.NewError("target %s sets permissions, which only applies to a bare runtime on an SSH machine", debugString(id))
			}
			return TargetTemplateLocalBare{WritablePaths: slices.Clone(target.WritablePaths)}, nil
		case MachineSsh:
			permissions := PermissionModeGuardian
			if target.Permissions != nil {
				permissions = *target.Permissions
			}
			return TargetTemplateSshBare{
				SSH: machine.SSH, Permissions: permissions, WorkspacePrefix: machine.WorkspacePrefix,
				WritablePaths: slices.Clone(target.WritablePaths),
			}, nil
		case MachineAwsEc2:
			if target.Permissions != nil {
				return nil, l10n.NewError("target %s sets permissions, which only applies to a bare runtime on an SSH machine", debugString(id))
			}
			if len(target.WritablePaths) != 0 {
				return nil, l10n.NewError("target %s sets writable_paths, which does not apply to an EC2 machine", debugString(id))
			}
			return TargetTemplateAwsEc2{
				AWSProfile:            cloneStringPointer(machine.AWSProfile),
				Region:                machine.Region,
				LaunchTemplate:        machine.LaunchTemplate,
				LaunchTemplateVersion: cloneStringPointer(machine.LaunchTemplateVersion),
				SSHUser:               machine.SSHUser,
				AddressSource:         machine.AddressSource,
				IdentityFile:          cloneStringPointer(machine.IdentityFile),
				SSHArgs:               slices.Clone(machine.SSHArgs),
			}, nil
		}
	case StoredTargetPodman:
		switch machine := machine.(type) {
		case MachineLocal:
			return TargetTemplateLocalPodman{ContainerTemplate: withCache(target.ContainerTemplate)}, nil
		case MachineSsh:
			if machine.SSH.Os.IsWindows() {
				return nil, windowsBareOnly()
			}
			return TargetTemplateSshPodman{SSH: machine.SSH, ContainerTemplate: withCache(target.ContainerTemplate)}, nil
		case MachineAwsEc2:
			return nil, ec2Only()
		}
	case StoredTargetDocker:
		switch machine := machine.(type) {
		case MachineLocal:
			return TargetTemplateLocalDocker{ContainerTemplate: withCache(target.ContainerTemplate)}, nil
		case MachineSsh:
			if machine.SSH.Os.IsWindows() {
				return nil, windowsBareOnly()
			}
			return TargetTemplateSshDocker{SSH: machine.SSH, ContainerTemplate: withCache(target.ContainerTemplate)}, nil
		case MachineAwsEc2:
			return nil, ec2Only()
		}
	case StoredTargetAppleContainer:
		switch machine := machine.(type) {
		case MachineLocal:
			return TargetTemplateAppleContainer{ContainerTemplate: withCache(target.ContainerTemplate)}, nil
		case MachineSsh:
			if machine.SSH.Os.IsWindows() {
				return nil, windowsBareOnly()
			}
			return TargetTemplateSshAppleContainer{SSH: machine.SSH, ContainerTemplate: withCache(target.ContainerTemplate)}, nil
		case MachineAwsEc2:
			return nil, ec2Only()
		}
	case StoredTargetNitro:
		switch machine := machine.(type) {
		case MachineLocal:
			return nil, l10n.NewError("target %s: a Nitro sandbox runs on an SSH machine, not on this machine", debugString(id))
		case MachineSsh:
			if machine.SSH.Os.IsWindows() {
				return nil, windowsBareOnly()
			}
			return TargetTemplateSshNitro{SSH: machine.SSH, ContainerTemplate: withCache(target.ContainerTemplate)}, nil
		case MachineAwsEc2:
			return nil, ec2Only()
		}
	}
	panic(fmt.Sprintf("unknown stored target %T on machine %T", target, machine))
}

// machineIDFor is the id of the machine in machines equal to wanted,
// inserting it under a collision-free id derived from base when it is not
// there yet.
func machineIDFor(machines map[MachineID]Machine, wanted Machine, base string) MachineID {
	for _, id := range sortedKeys(machines) {
		if machineEqual(machines[id], wanted) {
			return id
		}
	}
	id := generatedMachineID(machines, base)
	machines[id] = wanted
	return id
}

// generatedMachineID is a machine id derived from base that no machine in
// machines holds yet. A base that is not a valid id falls back to `machine`.
func generatedMachineID(machines map[MachineID]Machine, base string) MachineID {
	if ValidateID("machine", base) != nil {
		base = "machine"
	}
	id, err := NewMachineID(UniqueConfigID(machines, base))
	if err != nil {
		panic("a derived machine id is a valid configuration id")
	}
	return id
}

// localMachineFor is the id of this machine, making sure machines holds it
// and that it owns the build cache settings a local container runtime
// carried.
func localMachineFor(machines map[MachineID]Machine, buildCache *TargetBuildCache, targetID string) MachineID {
	entry, ok := machines[LocalMachineID]
	if !ok {
		entry = MachineLocal{}
	}
	foldBuildCache(&entry, buildCache, LocalMachineID, targetID)
	machines[LocalMachineID] = entry
	return LocalMachineID
}

// sshMachineID is the id of the SSH machine in machines reaching ssh,
// creating it when absent. At most one machine may hold a given connection,
// so the connection alone identifies it.
func sshMachineID(machines map[MachineID]Machine, ssh SshConnection, workspacePrefix *string, buildCache *TargetBuildCache, targetID string) MachineID {
	id, found := findSSHMachine(machines, ssh)
	if !found {
		base := targetID
		if ValidateID("machine", ssh.Host) == nil {
			base = ssh.Host
		}
		id = generatedMachineID(machines, base)
		prefix := defaultNamedMachinePrefix()
		if workspacePrefix != nil {
			prefix = *workspacePrefix
		}
		machines[id] = MachineSsh{SSH: ssh, WorkspacePrefix: prefix}
	}
	machine := machines[id]
	if current, ok := machine.(MachineSsh); ok && workspacePrefix != nil &&
		current.WorkspacePrefix != *workspacePrefix {
		slog.Warn("keeping the workspace directory already set for this machine and ignoring the one on this runtime",
			"machine_id", string(id), "target_id", targetID)
	}
	foldBuildCache(&machine, buildCache, string(id), targetID)
	machines[id] = machine
	return id
}

// foldBuildCache moves a container runtime's build cache overrides onto its
// machine, which owns them now. The first non-default setting for a machine
// wins.
func foldBuildCache(machine *Machine, buildCache *TargetBuildCache, machineID, targetID string) {
	if buildCache == nil || buildCache.IsDefault() {
		return
	}
	existing := (*machine).BuildCache()
	switch {
	case existing == nil:
		machineSetBuildCache(machine, cloneTargetBuildCache(buildCache))
	case !targetBuildCacheEqual(*existing, *buildCache):
		slog.Warn("keeping the build cache settings already set for this machine and ignoring the ones on this runtime",
			"machine_id", machineID, "target_id", targetID)
	}
}

// StoredTargetOf takes a fused target apart (Rust's stored_target): it
// returns the runtime as the file stores it, and makes sure machines holds
// the host it runs on.
//
// This is both what saving does and how a configuration written before
// version 11 is migrated, because a legacy [targets.<id>] table parses into
// exactly the same fused TargetTemplate.
func StoredTargetOf(id string, target TargetTemplate, machines map[MachineID]Machine) StoredTarget {
	withoutCache := func(container ContainerTemplate) ContainerTemplate {
		container.BuildCache = nil
		return container
	}
	switch target := target.(type) {
	case TargetTemplateLocalBare:
		return StoredTargetBare{MachineID: LocalMachineID, WritablePaths: slices.Clone(target.WritablePaths)}
	case TargetTemplateLocalPodman:
		return StoredTargetPodman{
			MachineID:         localMachineFor(machines, target.ContainerTemplate.BuildCache, id),
			ContainerTemplate: withoutCache(target.ContainerTemplate),
		}
	case TargetTemplateLocalDocker:
		return StoredTargetDocker{
			MachineID:         localMachineFor(machines, target.ContainerTemplate.BuildCache, id),
			ContainerTemplate: withoutCache(target.ContainerTemplate),
		}
	case TargetTemplateAppleContainer:
		return StoredTargetAppleContainer{
			MachineID:         localMachineFor(machines, target.ContainerTemplate.BuildCache, id),
			ContainerTemplate: withoutCache(target.ContainerTemplate),
		}
	case TargetTemplateSshBare:
		prefix := target.WorkspacePrefix
		permissions := target.Permissions
		return StoredTargetBare{
			MachineID:     sshMachineID(machines, target.SSH, &prefix, nil, id),
			Permissions:   &permissions,
			WritablePaths: slices.Clone(target.WritablePaths),
		}
	case TargetTemplateSshPodman:
		return StoredTargetPodman{
			MachineID:         sshMachineID(machines, target.SSH, nil, target.ContainerTemplate.BuildCache, id),
			ContainerTemplate: withoutCache(target.ContainerTemplate),
		}
	case TargetTemplateSshDocker:
		return StoredTargetDocker{
			MachineID:         sshMachineID(machines, target.SSH, nil, target.ContainerTemplate.BuildCache, id),
			ContainerTemplate: withoutCache(target.ContainerTemplate),
		}
	case TargetTemplateSshAppleContainer:
		return StoredTargetAppleContainer{
			MachineID:         sshMachineID(machines, target.SSH, nil, target.ContainerTemplate.BuildCache, id),
			ContainerTemplate: withoutCache(target.ContainerTemplate),
		}
	case TargetTemplateSshNitro:
		return StoredTargetNitro{
			MachineID:         sshMachineID(machines, target.SSH, nil, target.ContainerTemplate.BuildCache, id),
			ContainerTemplate: withoutCache(target.ContainerTemplate),
		}
	case TargetTemplateAwsEc2:
		machine, _ := awsMachine(target)
		return StoredTargetBare{MachineID: machineIDFor(machines, machine, id)}
	}
	panic(fmt.Sprintf("unknown target template %T", target))
}

// awsMachine is the EC2 machine an EC2 target launches from. Two EC2 targets
// are on the same machine exactly when every launch setting matches.
func awsMachine(target TargetTemplate) (Machine, bool) {
	ec2, ok := target.(TargetTemplateAwsEc2)
	if !ok {
		return nil, false
	}
	return MachineAwsEc2(ec2), true
}

// findSSHMachine is the id of the SSH machine reaching ssh. At most one
// machine may hold a given connection, so the connection alone identifies it.
func findSSHMachine(machines map[MachineID]Machine, ssh SshConnection) (MachineID, bool) {
	for _, id := range sortedKeys(machines) {
		if machine, ok := machines[id].(MachineSsh); ok && SSHConnectionEqual(machine.SSH, ssh) {
			return id, true
		}
	}
	return "", false
}

// TargetMachineID is the id of the machine in machines a fused target runs
// on, matched the way saving matches it, or false when no machine there holds
// it yet. Every local runtime runs on `local`, which exists whether or not
// machines names it.
func TargetMachineID(target TargetTemplate, machines map[MachineID]Machine) (MachineID, bool) {
	switch target := target.(type) {
	case TargetTemplateLocalBare, TargetTemplateLocalPodman, TargetTemplateLocalDocker, TargetTemplateAppleContainer:
		return LocalMachineID, true
	case TargetTemplateSshBare:
		return findSSHMachine(machines, target.SSH)
	case TargetTemplateSshPodman:
		return findSSHMachine(machines, target.SSH)
	case TargetTemplateSshDocker:
		return findSSHMachine(machines, target.SSH)
	case TargetTemplateSshAppleContainer:
		return findSSHMachine(machines, target.SSH)
	case TargetTemplateSshNitro:
		return findSSHMachine(machines, target.SSH)
	case TargetTemplateAwsEc2:
		wanted, _ := awsMachine(target)
		for _, id := range sortedKeys(machines) {
			if machineEqual(machines[id], wanted) {
				return id, true
			}
		}
		return "", false
	}
	panic(fmt.Sprintf("unknown target template %T", target))
}

// RuntimeKindName is the runtime half of a fused target: `bare`, `podman`,
// `docker`, `apple-container` or `nitro`, as [targets.<id>] spells its
// `kind`.
func RuntimeKindName(target TargetTemplate) string {
	switch target.(type) {
	case TargetTemplateLocalBare, TargetTemplateSshBare, TargetTemplateAwsEc2:
		return "bare"
	case TargetTemplateLocalPodman, TargetTemplateSshPodman:
		return "podman"
	case TargetTemplateLocalDocker, TargetTemplateSshDocker:
		return "docker"
	case TargetTemplateAppleContainer, TargetTemplateSshAppleContainer:
		return "apple-container"
	case TargetTemplateSshNitro:
		return "nitro"
	}
	panic(fmt.Sprintf("unknown target template %T", target))
}

// legacyKindAdvice is the version 11 spelling a configuration written before
// the split should use, named in the error a version 11 file gets for an old
// `kind`: the new kind and what to name as its machine.
func legacyKindAdvice(kind string) (string, string, bool) {
	const ssh = "the id of an [machines.<id>] entry with kind = \"ssh\""
	switch kind {
	case "local-bare":
		return "bare", LocalMachineID, true
	case "local-podman":
		return "podman", LocalMachineID, true
	case "local-docker":
		return "docker", LocalMachineID, true
	case "ssh-bare":
		return "bare", ssh, true
	case "ssh-podman":
		return "podman", ssh, true
	case "ssh-docker":
		return "docker", ssh, true
	case "aws-ec2":
		return "bare", "the id of an [machines.<id>] entry with kind = \"aws-ec2\"", true
	}
	return "", "", false
}

func (MachineLocal) isMachine()  {}
func (MachineSsh) isMachine()    {}
func (MachineAwsEc2) isMachine() {}

func (m MachineLocal) KindName() string              { return machineKindName(m) }
func (m MachineLocal) BuildCache() *TargetBuildCache { return machineBuildCache(m) }
func (m MachineLocal) validate(id MachineID) error   { return machineValidate(m, id) }
func (m MachineLocal) MarshalJSON() ([]byte, error)  { return marshalMachineJSON(m) }

func (m MachineSsh) KindName() string              { return machineKindName(m) }
func (m MachineSsh) BuildCache() *TargetBuildCache { return machineBuildCache(m) }
func (m MachineSsh) validate(id MachineID) error   { return machineValidate(m, id) }
func (m MachineSsh) MarshalJSON() ([]byte, error)  { return marshalMachineJSON(m) }

func (m MachineAwsEc2) KindName() string              { return machineKindName(m) }
func (m MachineAwsEc2) BuildCache() *TargetBuildCache { return machineBuildCache(m) }
func (m MachineAwsEc2) validate(id MachineID) error   { return machineValidate(m, id) }
func (m MachineAwsEc2) MarshalJSON() ([]byte, error)  { return marshalMachineJSON(m) }

func (StoredTargetBare) isStoredTarget()           {}
func (StoredTargetPodman) isStoredTarget()         {}
func (StoredTargetDocker) isStoredTarget()         {}
func (StoredTargetAppleContainer) isStoredTarget() {}
func (StoredTargetNitro) isStoredTarget()          {}

func (s StoredTargetBare) Machine() MachineID            { return storedTargetMachine(s) }
func (s StoredTargetBare) container() *ContainerTemplate { return storedTargetContainer(s) }
func (s StoredTargetBare) MarshalJSON() ([]byte, error)  { return marshalStoredTargetJSON(s) }

func (s StoredTargetPodman) Machine() MachineID            { return storedTargetMachine(s) }
func (s StoredTargetPodman) container() *ContainerTemplate { return storedTargetContainer(s) }
func (s StoredTargetPodman) MarshalJSON() ([]byte, error)  { return marshalStoredTargetJSON(s) }

func (s StoredTargetDocker) Machine() MachineID            { return storedTargetMachine(s) }
func (s StoredTargetDocker) container() *ContainerTemplate { return storedTargetContainer(s) }
func (s StoredTargetDocker) MarshalJSON() ([]byte, error)  { return marshalStoredTargetJSON(s) }

func (s StoredTargetAppleContainer) Machine() MachineID            { return storedTargetMachine(s) }
func (s StoredTargetAppleContainer) container() *ContainerTemplate { return storedTargetContainer(s) }
func (s StoredTargetAppleContainer) MarshalJSON() ([]byte, error)  { return marshalStoredTargetJSON(s) }

func (s StoredTargetNitro) Machine() MachineID            { return storedTargetMachine(s) }
func (s StoredTargetNitro) container() *ContainerTemplate { return storedTargetContainer(s) }
func (s StoredTargetNitro) MarshalJSON() ([]byte, error)  { return marshalStoredTargetJSON(s) }

// configBlank is Rust's `value.trim().is_empty()`.
func configBlank(value string) bool { return strings.TrimSpace(value) == "" }

// SSHConnectionEqual is SshConnection's PartialEq: an absent list equals an
// empty one, as Rust's empty Vec does.
func SSHConnectionEqual(a, b SshConnection) bool {
	return a.Host == b.Host && a.Os == b.Os && configOptionalEqual(a.User, b.User) && configOptionalEqual(a.IdentityFile, b.IdentityFile) &&
		slices.Equal(a.ExtraArgs, b.ExtraArgs)
}

// targetBuildCacheEqual is TargetBuildCache's PartialEq.
func targetBuildCacheEqual(a, b TargetBuildCache) bool {
	return configOptionalEqual(a.Enabled, b.Enabled) && configOptionalEqual(a.Directory, b.Directory) &&
		configOptionalEqual(a.ToolsDirectory, b.ToolsDirectory) && configOptionalEqual(a.MaxTotalSize, b.MaxTotalSize) &&
		configOptionalEqual(a.Remote, b.Remote) && configOptionalEqual(a.RemoteRegion, b.RemoteRegion) &&
		configOptionalEqual(a.Scheduler.CPUs, b.Scheduler.CPUs) && configOptionalEqual(a.Scheduler.Memory, b.Scheduler.Memory)
}

func optionalTargetBuildCacheEqual(a, b *TargetBuildCache) bool {
	if a == nil || b == nil {
		return a == b
	}
	return targetBuildCacheEqual(*a, *b)
}

func cloneTargetBuildCache(value *TargetBuildCache) *TargetBuildCache {
	if value == nil {
		return nil
	}
	copied := *value
	return &copied
}

// configOptionalEqual is Option<T>'s PartialEq on pointers.
func configOptionalEqual[T comparable](a, b *T) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// machineEqual is Machine's PartialEq.
func machineEqual(a, b Machine) bool {
	switch a := a.(type) {
	case MachineLocal:
		b, ok := b.(MachineLocal)
		return ok && optionalTargetBuildCacheEqual(a.TargetBuildCache, b.TargetBuildCache)
	case MachineSsh:
		b, ok := b.(MachineSsh)
		return ok && SSHConnectionEqual(a.SSH, b.SSH) && a.WorkspacePrefix == b.WorkspacePrefix &&
			optionalTargetBuildCacheEqual(a.TargetBuildCache, b.TargetBuildCache)
	case MachineAwsEc2:
		b, ok := b.(MachineAwsEc2)
		return ok && configOptionalEqual(a.AWSProfile, b.AWSProfile) && a.Region == b.Region &&
			a.LaunchTemplate == b.LaunchTemplate && configOptionalEqual(a.LaunchTemplateVersion, b.LaunchTemplateVersion) &&
			a.SSHUser == b.SSHUser && a.AddressSource == b.AddressSource &&
			configOptionalEqual(a.IdentityFile, b.IdentityFile) && slices.Equal(a.SSHArgs, b.SSHArgs)
	}
	return false
}

// MachinesEqual reports whether two configurations name the same machines
// with the same settings.
func MachinesEqual(a, b map[MachineID]Machine) bool {
	return maps.EqualFunc(a, b, machineEqual)
}

// PlacementNoLongerConfigured is the configuration's evidence that a recorded
// remote placement's machine was removed. It is read from the configuration
// each time, never stored, so adding the machine back undoes it. A legacy
// placement without a machine identity cannot prove removal. runtime is the
// placement's recorded access settings, nil when it recorded none.
func PlacementNoLongerConfigured(locator TargetLocator, machineID *MachineID, runtime *TargetRuntimeSettings, config *Config) bool {
	if machineID == nil || machineID.IsLocal() {
		return false
	}
	machine := *machineID
	if !LocatorNeedsConnection(locator) {
		return false
	}
	if _, configured := config.Machines[machine]; configured {
		return false
	}
	// SSH locators retain the host, but not the connection's user or port;
	// the recorded access settings hold those. A machine on the same host
	// may be this machine renamed unless its user or port certainly differ
	// (compareSSHPlaces). Without recorded SSH settings only the host is
	// known, so a matching host never proves loss.
	var recorded *SshConnection
	if runtime != nil {
		if connection, ok := runtime.Connection.(TargetConnectionSsh); ok {
			recorded = &connection.SSH
		}
	}
	var host string
	hasHost := true
	switch locator := locator.(type) {
	case TargetLocatorSshHostBare:
		host = locator.Host
	case TargetLocatorSshBare:
		host = locator.Host
	case TargetLocatorSshPodman:
		host = locator.Host
	case TargetLocatorSshDocker:
		host = locator.Host
	case TargetLocatorSshAppleContainer:
		host = locator.Host
	case TargetLocatorSshNitro:
		host = locator.Host
	default:
		hasHost = false
	}
	if !hasHost {
		return true
	}
	return !configuredSSHMayBeRenamed(host, recorded, config)
}

// SSHMachineNoLongerConfigured is the configuration's evidence that the SSH
// machine an execution plan ran on was removed: machineID is no longer
// configured and no configured SSH machine may be it renamed. Like
// PlacementNoLongerConfigured it is read from the configuration each time. A
// missing, empty or local machine identity, or a missing target, cannot prove
// removal. The target's destination may hold the user (`bob@box`).
func SSHMachineNoLongerConfigured(ssh *SshTarget, machineID *MachineID, config *Config) bool {
	if ssh == nil || machineID == nil || *machineID == "" || machineID.IsLocal() {
		return false
	}
	if _, configured := config.Machines[*machineID]; configured {
		return false
	}
	recorded := sshConnectionTo(ssh.Destination, ssh.SSHArgs)
	return !configuredSSHMayBeRenamed(recorded.Host, &recorded, config)
}

// configuredSSHMayBeRenamed reports whether a configured SSH machine may be
// the removed one under another name: one on the same host, unless recorded
// (nil when the placement kept no SSH settings) certainly logs in as another
// user or on another port (compareSSHPlaces). Without recorded settings only
// the host is known, so a matching host decides. With them, compareSSHPlaces
// also reads a host that holds a user (`bob@box`).
func configuredSSHMayBeRenamed(host string, recorded *SshConnection, config *Config) bool {
	for _, candidate := range config.Machines {
		ssh, ok := candidate.(MachineSsh)
		if !ok {
			continue
		}
		if recorded == nil {
			if ssh.SSH.Host == host {
				return true
			}
		} else if compareSSHPlaces(*recorded, ssh.SSH) != sshPlaceDifferent {
			return true
		}
	}
	return false
}
