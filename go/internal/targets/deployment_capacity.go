package targets

import (
	"fmt"
	"iter"
	"log/slog"
	"slices"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// The directories the live sessions on one target write to.
func sessionStoragePaths(state *core.StateState, targetID string) []string {
	paths := []string{}
	for _, session := range state.Sessions.All() {
		if session.TargetTemplateID != targetID || !session.State.IsActive() {
			continue
		}
		checkout, err := state.Checkout(session.ID)
		if err != nil || session.Target == nil {
			continue
		}
		var projectDirectory *string
		if directory, ok := checkout.ProjectDirectory(); ok {
			projectDirectory = &directory
		}
		storage := core.SessionStoragePathsOf(session.Target, session.ID, projectDirectory)
		paths = append(paths, storage.All()...)
	}
	return paths
}

// CapacityHosts groups the configured targets by the host or AWS fleet they
// deploy to. It is the one owner of which capacity entry a target belongs to:
// the poller, the published capacity and launch admission each group the
// configuration they are working from with it. It does no I/O, and the
// entries have no probes or storage paths yet.
//
// activeRecords are the live sessions. They decide only whether a disabled
// target still draws on its host's memory.
func CapacityHosts(config *core.Config, activeRecords iter.Seq[*core.SessionRecord]) []core.DeploymentCapacityTarget {
	hosts := map[string]*core.DeploymentCapacityTarget{}
	for _, targetID := range sortedKeys(config.Targets) {
		template := config.Targets[targetID]
		host := core.DeploymentCapacityTarget{Kind: core.DeploymentCapacityKindHost}
		switch template.(type) {
		case core.TargetTemplateLocalBare, core.TargetTemplateLocalPodman, core.TargetTemplateLocalDocker, core.TargetTemplateAppleContainer:
			host.ID, host.Host, host.Local = "local", "local", true
		case core.TargetTemplateSshBare, core.TargetTemplateSshPodman, core.TargetTemplateSshDocker,
			core.TargetTemplateSshAppleContainer, core.TargetTemplateSshNitro:
			ssh := TemplateSSH(template)
			// The capacity probe is a POSIX script; a Windows host is
			// not sampled.
			if ssh.Os.IsWindows() {
				continue
			}
			host.ID, host.Host = "ssh:"+ssh.Host, ssh.Host
		case core.TargetTemplateAwsEc2:
			host.ID, host.Host, host.Kind = "aws:"+targetID, targetID, core.DeploymentCapacityKindAwsFleet
		case nil:
			continue
		}
		entry := hosts[host.ID]
		if entry == nil {
			if host.Kind == core.DeploymentCapacityKindHost {
				host.StableIdentity = &core.HostCapacityIdentity{
					Connections:        []core.HostCapacityConnection{},
					LocalTemplatePaths: []string{},
				}
			}
			entry = &host
			hosts[host.ID] = entry
		}
		entry.TargetIDs = append(entry.TargetIDs, targetID)
		if template.SSHConnection() == nil {
			continue
		}
		connection := &entry.StableIdentity.Connections[connectionIndex(entry.StableIdentity, template)]
		// The flag marks a connection on which every target is a Nitro
		// sandbox, whose memory total is the engine's pool. A host shared
		// with other runtimes keeps its physical memory as the total,
		// because their sessions draw on all of it.
		//
		// A disabled target with no live session draws on no memory.
		// `mj ec2 create` registers a Nitro host with a disabled bare
		// sibling, which must not turn the pool back into physical memory
		// less the host reserve.
		if _, nitro := template.(core.TargetTemplateSshNitro); !nitro && connection.Nitro {
			_, disabled := config.DisabledTargets[targetID]
			connection.Nitro = disabled && !hasActiveSession(activeRecords, targetID)
		}
	}
	grouped := make([]core.DeploymentCapacityTarget, 0, len(hosts))
	for _, id := range sortedKeys(hosts) {
		grouped = append(grouped, *hosts[id])
	}
	return grouped
}

// connectionIndex is the position in identity of template's SSH connection,
// which it adds when the host has none for it yet.
func connectionIndex(identity *core.HostCapacityIdentity, template core.TargetTemplate) int {
	ssh := TemplateSSH(template)
	connection := core.SshTargetFromSshConnection(&ssh)
	position := slices.IndexFunc(identity.Connections, func(known core.HostCapacityConnection) bool {
		return SSHTargetsEqual(known.SSH, connection)
	})
	if position < 0 {
		position = len(identity.Connections)
		identity.Connections = append(identity.Connections, core.HostCapacityConnection{SSH: connection, Nitro: true})
	}
	return position
}

func hasActiveSession(activeRecords iter.Seq[*core.SessionRecord], targetID string) bool {
	for session := range activeRecords {
		if session.TargetTemplateID == targetID && session.State.IsActive() {
			return true
		}
	}
	return false
}

// DeploymentCapacityTargets adds the probes and storage paths to CapacityHosts.
// readLocalStoragePaths supplies the local mbx paths and must not be nil.
func DeploymentCapacityTargets(config *core.Config, state *core.StateState, readLocalStoragePaths func() ([]string, error)) []core.DeploymentCapacityTarget {
	hosts := CapacityHosts(config, state.Sessions.Values())
	for index := range hosts {
		host := &hosts[index]
		host.Probes, host.LocalStoragePaths = []core.CommandSpec{}, []string{}
		switch {
		case host.Kind == core.DeploymentCapacityKindAwsFleet:
			addFleetProbes(host, config, state)
		case host.Local:
			addLocalStoragePaths(host, config, state, readLocalStoragePaths)
		default:
			addSSHHostProbes(host, config, state)
		}
	}
	return hosts
}

// addFleetProbes gives an AWS fleet one probe per live instance.
func addFleetProbes(host *core.DeploymentCapacityTarget, config *core.Config, state *core.StateState) {
	for _, session := range state.Sessions.All() {
		if !slices.Contains(host.TargetIDs, session.TargetTemplateID) || !session.State.IsActive() || session.Target == nil {
			continue
		}
		locator, err := BackendLocator(session.Target, session, config)
		var command core.CommandSpec
		if err == nil {
			command, err = AWSAllocatedCapacityCommand(&locator, session.ID)
		}
		if err != nil {
			message := err.Error()
			host.ProbeError = &message
			continue
		}
		host.Probes = append(host.Probes, command)
	}
}

// addLocalStoragePaths names the paths to measure on this machine. CPU and
// memory come from sysinfo; storage is measured over the paths by
// MeasureLocalStorage.
func addLocalStoragePaths(host *core.DeploymentCapacityTarget, config *core.Config, state *core.StateState, readLocalStoragePaths func() ([]string, error)) {
	mbxPaths, err := readLocalStoragePaths()
	if err != nil {
		slog.Warn("local mbx configuration could not be read; omitting mbx paths from local disk capacity", "error", err.Error())
		mbxPaths = nil
		warning := strings.Join(strings.Fields("mbx config: "+err.Error()), " ")
		host.StorageWarning = &warning
	}
	paths, sessionPaths := []string{}, []string{}
	for _, targetID := range host.TargetIDs {
		pushUnique(&paths, localStoragePaths(config.Targets[targetID], mbxPaths))
		sessionPaths = append(sessionPaths, sessionStoragePaths(state, targetID)...)
	}
	paths = sortedDedup(paths)
	host.StableIdentity.LocalTemplatePaths = slices.Clone(paths)
	pushUnique(&paths, sessionPaths)
	host.LocalStoragePaths = sortedDedup(paths)
}

// addSSHHostProbes gives an SSH host one probe per connection, each measuring
// the paths of the targets that use that connection.
func addSSHHostProbes(host *core.DeploymentCapacityTarget, config *core.Config, state *core.StateState) {
	connections := host.StableIdentity.Connections
	sessionPaths := make([][]string, len(connections))
	for _, targetID := range host.TargetIDs {
		template := config.Targets[targetID]
		index := connectionIndex(host.StableIdentity, template)
		pushUnique(&connections[index].Paths, sshStoragePaths(template))
		// Each live session's own directories: a project or clone can sit
		// on a filesystem of its own.
		sessionPaths[index] = append(sessionPaths[index], sessionStoragePaths(state, targetID)...)
	}
	for index := range connections {
		connection := &connections[index]
		connection.Paths = sortedDedup(connection.Paths)
		paths := slices.Clone(connection.Paths)
		pushUnique(&paths, sessionPaths[index])
		paths = sortedDedup(paths)
		if connection.Nitro {
			host.Probes = append(host.Probes, SSHNitroHostCapacityCommand(&connection.SSH, paths))
		} else {
			host.Probes = append(host.Probes, SSHHostCapacityCommand(&connection.SSH, paths))
		}
	}
}

// TemplateSSH is the SSH connection of an SSH target template.
func TemplateSSH(template core.TargetTemplate) core.SshConnection {
	switch template := template.(type) {
	case core.TargetTemplateSshBare:
		return template.SSH
	case core.TargetTemplateSshPodman:
		return template.SSH
	case core.TargetTemplateSshDocker:
		return template.SSH
	case core.TargetTemplateSshAppleContainer:
		return template.SSH
	case core.TargetTemplateSshNitro:
		return template.SSH
	case core.TargetTemplateLocalBare, core.TargetTemplateLocalPodman, core.TargetTemplateLocalDocker,
		core.TargetTemplateAppleContainer, core.TargetTemplateAwsEc2:
	}
	panic(fmt.Sprintf("target template %T has no SSH connection", template))
}

// SSHTargetsEqual reports whether two SSH targets use the same connection.
func SSHTargetsEqual(left, right core.SshTarget) bool {
	return left.Destination == right.Destination && slices.Equal(left.SSHArgs, right.SSHArgs)
}

// sortedDedup is `paths.sort(); paths.dedup()`.
func sortedDedup(paths []string) []string {
	sorted := slices.Clone(paths)
	slices.Sort(sorted)
	return slices.Compact(sorted)
}

// The directories Mjolnir writes to on an SSH host for one target, relative
// to the SSH user's home where they live there: worker roots, the upload
// staging and binary caches, and the workspace prefix or the container
// engine's storage. Each is measured at its nearest existing ancestor.
func sshStoragePaths(template core.TargetTemplate) []string {
	paths := []string{
		core.RemoteCacheDirectory,
		core.DefaultBuildCacheDirectory,
		core.TemporaryDirectory,
	}
	switch template := template.(type) {
	case core.TargetTemplateSshBare:
		paths = append(paths, core.RemoteWorkersDirectory)
		paths = append(paths, core.RemoteProfilesDirectory)
		// A prefix that names no directory gets no session, so there is
		// nothing to measure.
		if prefix, ok := core.WorkspacePrefixForSSH(template.SSH.Os, template.WorkspacePrefix); ok {
			paths = append(paths, prefix)
		}
	case core.TargetTemplateSshPodman:
		paths = append(paths, core.ContainerStoragePodman.Path())
	case core.TargetTemplateSshDocker:
		paths = append(paths, core.ContainerStorageDocker.Path())
	case core.TargetTemplateSshNitro:
		paths = append(paths, core.ContainerStorageMicrovm.Path())
	default:
	}
	if directory, ok := buildCacheDirectory(template); ok {
		paths = append(paths, directory)
	}
	return paths
}

// A target's configured mbx cache directory, when it names one.
func buildCacheDirectory(template core.TargetTemplate) (string, bool) {
	container := template.Container()
	if container == nil || container.BuildCache == nil || container.BuildCache.Directory == nil {
		return "", false
	}
	return *container.BuildCache.Directory, true
}

// The paths the local probe measures for one local target.
func localStoragePaths(template core.TargetTemplate, mbxPaths []string) []string {
	paths := []string{
		core.CurrentDataLayout().Root(),
		core.TemporaryDirectory,
	}
	paths = append(paths, mbxPaths...)
	switch template.(type) {
	case core.TargetTemplateLocalPodman:
		paths = append(paths, core.LocalHomePath(core.ContainerStoragePodman.Path()))
	case core.TargetTemplateLocalDocker:
		paths = append(paths, core.ContainerStorageDocker.Path())
	default:
	}
	if directory, ok := buildCacheDirectory(template); ok {
		paths = append(paths, directory)
	}
	return paths
}

func pushUnique(paths *[]string, more []string) {
	for _, path := range more {
		if path != "" && !slices.Contains(*paths, path) {
			*paths = append(*paths, path)
		}
	}
}

func sortedKeys[K ~string, V any](entries map[K]V) []K {
	keys := make([]K, 0, len(entries))
	for key := range entries {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}
