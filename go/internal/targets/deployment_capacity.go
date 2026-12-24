package targets

import (
	"fmt"
	"log/slog"
	"slices"
	"sort"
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

// DeploymentCapacityTargets assembles host and fleet probes from the configured targets.
// readLocalStoragePaths supplies the local mbx paths and must not be nil.
func DeploymentCapacityTargets(config *core.Config, state *core.StateState, readLocalStoragePaths func() ([]string, error)) []core.DeploymentCapacityTarget {
	var localIDs []string
	// Per host: its target ids, and per SSH connection the paths to measure.
	// The flag marks a connection on which every target is a Nitro
	// sandbox, whose memory total is the engine's pool. A host shared
	// with other runtimes keeps its physical memory as the total, because
	// their sessions draw on all of it.
	sshHosts := map[string]*deploymentCapacityTargetsHostProbes{}
	targetList := []core.DeploymentCapacityTarget{}
	for _, targetID := range sortedKeys(config.Targets) {
		template := config.Targets[targetID]
		switch template := template.(type) {
		case core.TargetTemplateLocalBare, core.TargetTemplateLocalPodman, core.TargetTemplateLocalDocker, core.TargetTemplateAppleContainer:
			localIDs = append(localIDs, targetID)
		case core.TargetTemplateSshBare, core.TargetTemplateSshPodman, core.TargetTemplateSshDocker,
			core.TargetTemplateSshAppleContainer, core.TargetTemplateSshNitro:
			ssh := TemplateSSH(template)
			// The capacity probe is a POSIX script; a Windows host is
			// not sampled.
			if ssh.Os.IsWindows() {
				continue
			}
			entry := sshHosts[ssh.Host]
			if entry == nil {
				entry = &deploymentCapacityTargetsHostProbes{}
				sshHosts[ssh.Host] = entry
			}
			entry.targetIDs = append(entry.targetIDs, targetID)
			connection := core.SshTargetFromSshConnection(&ssh)
			_, nitro := template.(core.TargetTemplateSshNitro)
			position := slices.IndexFunc(entry.connections, func(known *hostConnection) bool {
				return SSHTargetsEqual(known.ssh, connection)
			})
			if position < 0 {
				entry.connections = append(entry.connections, &hostConnection{ssh: connection, nitro: true})
				position = len(entry.connections) - 1
			}
			// A disabled target with no live session draws on no
			// memory. `mj ec2 create` registers a Nitro host with a
			// disabled bare sibling, which must not turn the pool
			// back into physical memory less the host reserve.
			_, disabled := config.DisabledTargets[targetID]
			drawsMemory := !disabled
			if !drawsMemory {
				for _, session := range state.Sessions.All() {
					if session.TargetTemplateID == targetID && session.State.IsActive() {
						drawsMemory = true
						break
					}
				}
			}
			if drawsMemory {
				entry.connections[position].nitro = entry.connections[position].nitro && nitro
			}
			pushUnique(&entry.connections[position].paths, sshStoragePaths(template))
			// Each live session's own directories: a project or
			// clone can sit on a filesystem of its own.
			entry.connections[position].sessions = append(entry.connections[position].sessions, sessionStoragePaths(state, targetID)...)
		case core.TargetTemplateAwsEc2:
			probes := []core.CommandSpec{}
			var probeError *string
			for _, session := range state.Sessions.All() {
				if session.TargetTemplateID != targetID || !session.State.IsActive() || session.Target == nil {
					continue
				}
				locator, err := BackendLocator(session.Target, session, config)
				var command core.CommandSpec
				if err == nil {
					command, err = AWSAllocatedCapacityCommand(&locator, session.ID)
				}
				if err != nil {
					message := err.Error()
					probeError = &message
					continue
				}
				probes = append(probes, command)
			}
			targetList = append(targetList, core.DeploymentCapacityTarget{
				StableIdentity:    nil,
				ID:                "aws:" + targetID,
				Host:              targetID,
				TargetIDs:         []string{targetID},
				Kind:              core.DeploymentCapacityKindAwsFleet,
				Local:             false,
				Probes:            probes,
				LocalStoragePaths: []string{},
				StorageWarning:    nil,
				ProbeError:        probeError,
			})
		}
	}
	if len(localIDs) != 0 {
		// CPU and memory come from sysinfo; storage is measured over the
		// paths by `targets::measure_local_storage`.
		paths := []string{}
		var storageWarning *string
		mbxPaths, err := readLocalStoragePaths()
		if err != nil {
			slog.Warn("local mbx configuration could not be read; omitting mbx paths from local disk capacity", "error", err.Error())
			mbxPaths = nil
			warning := strings.Join(strings.Fields("mbx config: "+err.Error()), " ")
			storageWarning = &warning
		}
		sessionPaths := []string{}
		for _, targetID := range localIDs {
			if template, ok := config.Targets[targetID]; ok {
				pushUnique(&paths, localStoragePaths(template, mbxPaths))
			}
			sessionPaths = append(sessionPaths, sessionStoragePaths(state, targetID)...)
		}
		paths = sortedDedup(paths)
		localTemplatePaths := slices.Clone(paths)
		pushUnique(&paths, sessionPaths)
		paths = sortedDedup(paths)
		targetList = append(targetList, core.DeploymentCapacityTarget{
			StableIdentity: &core.HostCapacityIdentity{
				Connections:        []core.HostCapacityConnection{},
				LocalTemplatePaths: localTemplatePaths,
			},
			ID:                "local",
			Host:              "local",
			TargetIDs:         localIDs,
			Kind:              core.DeploymentCapacityKindHost,
			Local:             true,
			Probes:            []core.CommandSpec{},
			LocalStoragePaths: paths,
			StorageWarning:    storageWarning,
			ProbeError:        nil,
		})
	}
	for _, host := range sortedKeys(sshHosts) {
		entry := sshHosts[host]
		for _, connection := range entry.connections {
			connection.paths = sortedDedup(connection.paths)
		}
		identity := core.HostCapacityIdentity{
			Connections:        []core.HostCapacityConnection{},
			LocalTemplatePaths: []string{},
		}
		probes := []core.CommandSpec{}
		for _, connection := range entry.connections {
			identity.Connections = append(identity.Connections, core.HostCapacityConnection{
				SSH:   connection.ssh,
				Nitro: connection.nitro,
				Paths: slices.Clone(connection.paths),
			})
			paths := slices.Clone(connection.paths)
			pushUnique(&paths, connection.sessions)
			paths = sortedDedup(paths)
			ssh := connection.ssh
			if connection.nitro {
				probes = append(probes, SSHNitroHostCapacityCommand(&ssh, paths))
			} else {
				probes = append(probes, SSHHostCapacityCommand(&ssh, paths))
			}
		}
		targetList = append(targetList, core.DeploymentCapacityTarget{
			StableIdentity:    &identity,
			ID:                "ssh:" + host,
			Host:              host,
			TargetIDs:         entry.targetIDs,
			Kind:              core.DeploymentCapacityKindHost,
			Local:             false,
			Probes:            probes,
			LocalStoragePaths: []string{},
			StorageWarning:    nil,
			ProbeError:        nil,
		})
	}
	sort.SliceStable(targetList, func(left, right int) bool { return targetList[left].ID < targetList[right].ID })
	return targetList
}

// Nested in `deployment_capacity_targets` in Rust: one host's target ids and
// its SSH connections (the Rust tuple `(Vec<String>, Vec<(SshTarget,
// Vec<String>, bool, Vec<String>)>)`, named here).
//
// Declaration changed from the generated tuple-of-anonymous-structs.
type deploymentCapacityTargetsHostProbes struct {
	targetIDs   []string
	connections []*hostConnection
}

// hostConnection is one SSH connection of a host: the paths to measure, the
// flag that says every target on it is a Nitro sandbox, and the live
// sessions' own directories.
type hostConnection struct {
	ssh      core.SshTarget
	paths    []string
	nitro    bool
	sessions []string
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
