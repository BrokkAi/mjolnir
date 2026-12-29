package targets

import (
	"errors"
	"fmt"
	"iter"
	"log/slog"
	"os"
	"slices"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// CapacityHosts groups the configuration into probe routes, one per
// SSH connection, local machine or AWS fleet. The daemon can tell which
// routes share one host only from their measurements. A single route to
// a name keeps its ssh:<host> ID. Several use their connection digests.
//
// Active records decide whether disabled targets still draw on RAM.
// An entry's NitroPool is whether every non-Nitro target on its connection is
// disabled with no live session, even when it has no Nitro target and the
// flag then decides nothing here: the caller that groups connections by
// machine resolves it across them. An entry samples the Nitro pool when its
// connection has a Nitro target.
func CapacityHosts(config *core.Config, activeRecords iter.Seq[*core.SessionRecord]) []core.DeploymentCapacityTarget {
	return capacityGroups(config, activeRecords, true)
}

// routeCapacityID is the capacity entry of a connection that is not its
// host name's only one, and of one only a live session uses.
func routeCapacityID(ssh *core.SshTarget) string { return "ssh-route:" + core.StorageConnectionOf(ssh) }

func capacityGroups(config *core.Config, activeRecords iter.Seq[*core.SessionRecord], byRoute bool) []core.DeploymentCapacityTarget {
	hosts := map[string]*core.DeploymentCapacityTarget{}
	for _, targetID := range sortedKeys(config.Targets) {
		template := config.Targets[targetID]
		host := core.DeploymentCapacityTarget{Kind: core.DeploymentCapacityKindHost}
		switch template.(type) {
		case core.TargetTemplateLocalBare, core.TargetTemplateLocalPodman, core.TargetTemplateLocalDocker, core.TargetTemplateAppleContainer:
			host.ID, host.Host, host.Local = core.LocalCapacityHostID, "local", true
		case core.TargetTemplateSshBare, core.TargetTemplateSshPodman, core.TargetTemplateSshDocker,
			core.TargetTemplateSshAppleContainer, core.TargetTemplateSshNitro:
			ssh := TemplateSSH(template)
			host.ID, host.Host = core.SSHCapacityHostID(ssh.Host), ssh.Host
			if byRoute {
				connection := core.SshTargetFromSshConnection(&ssh)
				host.ID = routeCapacityID(&connection)
			}
		case core.TargetTemplateAwsEc2:
			host.ID, host.Host, host.Kind = awsFleetID(targetID), targetID, core.DeploymentCapacityKindAwsFleet
		case nil:
			continue
		}
		entry := hosts[host.ID]
		if entry == nil {
			if host.Kind == core.DeploymentCapacityKindHost {
				host.StableIdentity = &core.HostCapacityIdentity{
					Connections:        []core.HostCapacityConnection{},
					NitroPool:          !host.Local,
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
		identity := entry.StableIdentity
		connectionIndex(identity, template)
		// A host with a Nitro sandbox, on which every target that draws on
		// memory is one, through whichever login, has the sandbox pool as
		// its only memory budget. A host shared with other runtimes keeps
		// its physical memory as their budget, because their sessions draw
		// on all of it, and its sandboxes must fit both.
		//
		// A disabled target with no live session draws on no memory.
		// `mj ec2 create` registers a Nitro host with a disabled bare
		// sibling, which must not add physical memory less the host reserve
		// as a second budget.
		_, nitro := template.(core.TargetTemplateSshNitro)
		if nitro {
			identity.NitroTargetIDs = append(identity.NitroTargetIDs, targetID)
		}
		if !nitro && identity.NitroPool {
			_, disabled := config.DisabledTargets[targetID]
			identity.NitroPool = disabled && !hasActiveSession(activeRecords, targetID)
		}
	}
	grouped := make([]core.DeploymentCapacityTarget, 0, len(hosts))
	connectionsOf := map[string]int{}
	for _, entry := range hosts {
		if entry.StableIdentity != nil && !entry.Local {
			connectionsOf[entry.Host]++
		}
	}
	for _, entry := range hosts {
		switch {
		case entry.StableIdentity == nil || entry.Local:
		case byRoute:
			if connectionsOf[entry.Host] == 1 {
				entry.ID = core.SSHCapacityHostID(entry.Host)
			}
		case !entry.StableIdentity.SamplesNitroPool():
			entry.StableIdentity.NitroPool = false
		}
		grouped = append(grouped, *entry)
	}
	slices.SortFunc(grouped, func(a, b core.DeploymentCapacityTarget) int { return strings.Compare(a.ID, b.ID) })
	return grouped
}

// awsFleetID is the capacity entry of the AWS fleet a target launches into.
func awsFleetID(targetID string) string { return "aws:" + targetID }

// connectionIndex is the position in identity of template's SSH connection,
// which it adds when the host has none for it yet.
func connectionIndex(identity *core.HostCapacityIdentity, template core.TargetTemplate) int {
	connection := templateConnection(template)
	position := slices.IndexFunc(identity.Connections, func(known core.HostCapacityConnection) bool {
		return SSHTargetsEqual(known.SSH, connection)
	})
	if position < 0 {
		position = len(identity.Connections)
		identity.Connections = append(identity.Connections, core.HostCapacityConnection{SSH: connection})
	}
	return position
}

// ConnectionTargetIDs are the configured targets of host that reach it
// through ssh, the connection connectionIndex gives each of them, sorted.
func ConnectionTargetIDs(host *core.DeploymentCapacityTarget, config *core.Config, ssh core.SshTarget) []string {
	ids := []string{}
	for _, targetID := range host.TargetIDs {
		if template, ok := config.Targets[targetID]; ok && SSHTargetsEqual(templateConnection(template), ssh) {
			ids = append(ids, targetID)
		}
	}
	slices.Sort(ids)
	return ids
}

// StorageConnectionTargetIDs are the configured targets whose SSH connection
// is connection (core.StorageConnectionOf), sorted.
func StorageConnectionTargetIDs(config *core.Config, connection string) []string {
	ids := []string{}
	for _, targetID := range sortedKeys(config.Targets) {
		template := config.Targets[targetID]
		if template.SSHConnection() == nil {
			continue
		}
		if ssh := templateConnection(template); core.StorageConnectionOf(&ssh) == connection {
			ids = append(ids, targetID)
		}
	}
	return ids
}

// templateConnection is the SSH connection template reaches its host
// through.
func templateConnection(template core.TargetTemplate) core.SshTarget {
	ssh := TemplateSSH(template)
	return core.SshTargetFromSshConnection(&ssh)
}

func hasActiveSession(activeRecords iter.Seq[*core.SessionRecord], targetID string) bool {
	for session := range activeRecords {
		if session.TargetTemplateID == targetID && session.State.IsActive() {
			return true
		}
	}
	return false
}

// StoredTargets is the configuration whose runtimes' own storage is measured:
// every enabled runtime (core.Config.OfferedTargets), less a standard local
// one whose engine is not installed here (RuntimeMissingOnHost, the answer
// the daemon's availability reads). Doctor's free-space check and the
// daemon's capacity poller both ask this.
//
// Where an engine keeps its data depends on whether it is installed, not on
// whether it works: a full disk can be why Docker or Podman does not start
// (#2934), so a failing engine's storage is still measured. A missing one's
// is not, because the probe would measure the nearest existing ancestor
// (`/var/lib` for `/var/lib/docker`) instead. A switched-off runtime takes no
// new work (core.Config.EnsureTargetEnabled); the daemon still measures it
// while a session runs there (DeploymentCapacityTargets).
func StoredTargets(config *core.Config) core.Config {
	path, pathOK := os.LookupEnv("PATH")
	local := config.WithLocalTargets()
	return local.OfferedTargets(func(id string) bool {
		return RuntimeMissingOnHost(local.Targets[id], path, pathOK)
	})
}

// DeploymentCapacityTargets is doctor's free-space plan. Doctor runs no
// CPU probes to identify machines, so reports all paths under the configured
// host name. The daemon uses DeploymentCapacityRoutes below.
// readLocalStoragePaths supplies the local mbx paths and must not be nil.
//
// Every configured host keeps its own paths. A runtime's own paths
// (worker roots, workspace prefix, build cache) are measured while
// StoredTargets keeps it. A live session brings the paths it writes to
// whatever its target is configured as now (core.StateState.SessionStorage,
// which needs state's environment-owner bindings): its engine storage, worker
// root, project directory, staged profile and recorded build cache. They are
// measured on the host the session's locator names, through the connection
// the session's commands run through: an SSH host has one storage probe per
// distinct connection, each reading its own home and quota, and a connection
// only a live session uses is probed as well. A session whose connection
// cannot be resolved has its absolute paths measured through every connection
// of the host, and its relative ones not at all. An EC2 session, chosen by its
// locator, is measured by the probe of the fleet it launched into. A host or
// fleet no configured target reaches (the target was removed or now points
// elsewhere) is measured through an entry of its own, which has no targets and
// is not published.
func DeploymentCapacityTargets(config *core.Config, state *core.StateState, readLocalStoragePaths func() ([]string, error)) []core.DeploymentCapacityTarget {
	return deploymentCapacity(config, state, StoredTargets(config), readLocalStoragePaths, false)
}

// DeploymentCapacityRoutes is DeploymentCapacityTargets for the entries
// CapacityHosts groups. Each SSH connection has its own storage probe.
// POSIX connections also sample CPU and memory (including the Nitro pool
// for Nitro targets). A connection only a live session uses gets an entry
// of its own with no targets.
func DeploymentCapacityRoutes(config *core.Config, state *core.StateState, readLocalStoragePaths func() ([]string, error)) []core.DeploymentCapacityTarget {
	return deploymentCapacity(config, state, StoredTargets(config), readLocalStoragePaths, true)
}

// DeploymentCapacityRoutesWithStored builds DeploymentCapacityRoutes using a
// pre-captured StoredTargets snapshot so callers caching on offered engines
// derive both the cache key and the probe plan from the same availability read.
func DeploymentCapacityRoutesWithStored(config *core.Config, state *core.StateState, stored core.Config, readLocalStoragePaths func() ([]string, error)) []core.DeploymentCapacityTarget {
	return deploymentCapacity(config, state, stored, readLocalStoragePaths, true)
}

func deploymentCapacity(config *core.Config, state *core.StateState, stored core.Config, readLocalStoragePaths func() ([]string, error), byRoute bool) []core.DeploymentCapacityTarget {
	active := activeCapacitySessions(state)
	hosts := capacityGroups(config, slices.Values(active), byRoute)
	measured := func(targetID string) bool {
		_, offered := stored.Targets[targetID]
		return offered
	}
	windowsLaunch := windowsLaunchPaths(config, active)
	live := liveSessionStorage(state, config, active)
	hosts = append(hosts, live.uncoveredHosts(hosts, byRoute)...)
	var routes []storageRoute
	for index := range hosts {
		host := &hosts[index]
		host.Probes, host.StorageProbes, host.LocalStoragePaths = []core.CommandSpec{}, []core.CommandSpec{}, []string{}
		switch {
		case host.Kind == core.DeploymentCapacityKindAwsFleet:
			addFleetProbes(host, config, live.ec2[host.ID])
		case host.Local:
			addLocalStoragePaths(host, config, live.local, measured, readLocalStoragePaths)
		default:
			addSSHHostConnections(host, index, config, measured, byRoute, &routes)
		}
	}
	addLiveRoutes(hosts, live, &routes)
	for _, route := range routes {
		host := &hosts[route.owner]
		connection := core.StorageConnectionOf(&route.ssh)
		host.StableIdentity.StorageConnections = append(host.StableIdentity.StorageConnections, connection)
		route.paths = append(route.paths, windowsLaunch[connection]...)
		host.StorageProbes = append(host.StorageProbes, SSHHostStorageCommand(&route.ssh, sortedDedup(route.paths)))
	}
	return hosts
}

// liveStorage is what the live sessions write to: on this machine, on each
// SSH host by the storage board's name for it, and on each EC2 instance. An
// SSH host can be named "local" too, and a target ID can name an AWS fleet
// after a session launched elsewhere through it, so which machine a session
// runs on comes from its locator, not from those names.
type liveStorage struct {
	local []string
	// ssh are the sessions on each SSH host, in session ID order.
	ssh map[string][]liveSSHSession
	// ec2 are the EC2 sessions of each fleet, by the fleet's capacity entry
	// ID, in session ID order.
	ec2 map[string][]liveEC2Session
}

// liveEC2Session is a live session on an EC2 instance and the paths it writes
// to there. owner is whether it owns its workspace: a sub-agent works in its
// environment owner's, and its own locator names a workspace that does not
// exist.
type liveEC2Session struct {
	session  *core.SessionRecord
	instance string
	owner    bool
	paths    []string
}

// liveSSHSession is a live session on an SSH host: the paths it writes to and
// the connection its commands run through, nil with err set when it does not
// resolve (once, here, for every reader).
type liveSSHSession struct {
	session *core.SessionRecord
	ssh     *core.SshTarget
	err     error
	paths   []string
}

func activeCapacitySessions(state *core.StateState) []*core.SessionRecord {
	var active []*core.SessionRecord
	for session := range state.Sessions.Values() {
		if session.State.IsActive() {
			active = append(active, session)
		}
	}
	return active
}

// liveSessionStorage reads each active session's paths once. A session that
// has recorded no target yet is still being provisioned.
func liveSessionStorage(state *core.StateState, config *core.Config, active []*core.SessionRecord) liveStorage {
	live := liveStorage{local: []string{}, ssh: map[string][]liveSSHSession{}, ec2: map[string][]liveEC2Session{}}
	sessions := slices.DeleteFunc(active, func(s *core.SessionRecord) bool { return s.Target == nil })
	slices.SortFunc(sessions, func(a, b *core.SessionRecord) int { return strings.Compare(a.ID, b.ID) })
	for _, session := range sessions {
		storage, err := state.SessionStorage(session, config)
		if err != nil {
			// Every live session has an environment binding; one without
			// is a broken invariant, and its directories go unmeasured.
			// This runs on every probe refresh, so it is not a WARN that
			// would repeat for the same session.
			slog.Debug("a live session's storage cannot be measured", "session_id", session.ID, "error", err)
			continue
		}
		paths := slices.DeleteFunc(sortedDedup(storage.Measured()), func(path string) bool { return path == "" })
		switch target := session.Target.(type) {
		case core.TargetLocatorLocalBare, core.TargetLocatorLocalPodman, core.TargetLocatorLocalDocker, core.TargetLocatorAppleContainer:
			live.local = append(live.local, paths...)
		case core.TargetLocatorSshHostBare, core.TargetLocatorSshBare, core.TargetLocatorSshPodman, core.TargetLocatorSshDocker,
			core.TargetLocatorSshAppleContainer, core.TargetLocatorSshNitro:
			entry := liveSSHSession{session: session, paths: paths}
			if locator, err := BackendLocator(session.Target, session, config); err != nil {
				entry.err = err
			} else if locator.SSH == nil {
				entry.err = errors.New("no SSH connection")
			} else {
				entry.ssh = locator.SSH
			}
			live.ssh[storage.Host] = append(live.ssh[storage.Host], entry)
		case core.TargetLocatorAwsEc2:
			fleet := awsFleetID(session.TargetTemplateID)
			owner, _ := state.EnvironmentOwners.Get(session.ID)
			live.ec2[fleet] = append(live.ec2[fleet], liveEC2Session{session: session, instance: target.InstanceID, owner: owner == session.ID, paths: paths})
		}
	}
	live.local = sortedDedup(live.local)
	return live
}

// uncoveredHosts are the entries for hosts that live sessions write to and no
// entry of hosts probes: the local machine when no configured target is local,
// each SSH host no configured connection reaches, and each fleet EC2 sessions
// launched into that is no longer an AWS target. byRoute makes an entry of
// each connection a live session runs through that no entry has, even when its
// host has other connections: then hosts holds one connection per entry, and
// each entry here does too.
func (l liveStorage) uncoveredHosts(hosts []core.DeploymentCapacityTarget, byRoute bool) []core.DeploymentCapacityTarget {
	localCovered, sshCovered, routeCovered, fleetCovered := false, map[string]bool{}, map[string]bool{}, map[string]bool{}
	for index := range hosts {
		host := &hosts[index]
		switch {
		case host.Local:
			localCovered = true
		case host.Kind == core.DeploymentCapacityKindHost:
			for _, connection := range host.StableIdentity.Connections {
				sshCovered[core.SSHHostName(connection.SSH.Destination)] = true
				routeCovered[core.StorageConnectionOf(&connection.SSH)] = true
			}
		default:
			fleetCovered[host.ID] = true
		}
	}
	untargeted := func(id, name string) core.DeploymentCapacityTarget {
		return core.DeploymentCapacityTarget{
			ID: id, Host: name, Kind: core.DeploymentCapacityKindHost, TargetIDs: []string{},
			StableIdentity: &core.HostCapacityIdentity{
				Connections: []core.HostCapacityConnection{}, LocalTemplatePaths: []string{},
			},
		}
	}
	extra := []core.DeploymentCapacityTarget{}
	if len(l.local) != 0 && !localCovered {
		host := untargeted(core.LocalCapacityHostID, "local")
		host.Local = true
		extra = append(extra, host)
	}
	for _, name := range sortedKeys(l.ssh) {
		routes := l.routesTo(name)
		if byRoute {
			for _, route := range routes.routes {
				if !routeCovered[core.StorageConnectionOf(&route.ssh)] {
					host := untargeted(routeCapacityID(&route.ssh), name)
					host.StableIdentity.Connections = append(host.StableIdentity.Connections, core.HostCapacityConnection{SSH: route.ssh})
					extra = append(extra, host)
				}
			}
		}
		if sshCovered[name] {
			continue
		}
		host := untargeted(core.SSHCapacityHostID(name), name)
		switch {
		case len(routes.routes) == 0:
			message := fmt.Sprintf("live sessions write to %s, whose SSH connection is unknown: %s", name, strings.Join(routes.failures, "; "))
			host.ProbeError = &message
		case byRoute:
			// Each route already has its own entry above.
			continue
		default:
			for _, route := range routes.routes {
				host.StableIdentity.Connections = append(host.StableIdentity.Connections, core.HostCapacityConnection{SSH: route.ssh})
			}
		}
		extra = append(extra, host)
	}
	for _, id := range sortedKeys(l.ec2) {
		if !fleetCovered[id] {
			extra = append(extra, core.DeploymentCapacityTarget{
				ID: id, Host: l.ec2[id][0].session.TargetTemplateID, Kind: core.DeploymentCapacityKindAwsFleet, TargetIDs: []string{},
			})
		}
	}
	return extra
}

// storageRoute is one connection an SSH host's storage is measured through and
// the paths to measure through it.
type storageRoute struct {
	ssh   core.SshTarget
	paths []string
	// owner is the index of the capacity entry that probes the route. A route
	// is probed once however many entries reach its host.
	owner int
}

// liveRoutes are the connections the live sessions on one host run through.
type liveRoutes struct {
	// routes are the distinct connections to the host (SSHTargetsEqual),
	// in session ID order, each with its sessions' paths.
	routes []storageRoute
	// A different login can measure only paths absolute on its OS.
	unresolved []string
	failures   []string
}

// routesTo is how the live sessions on the host name connect to it.
func (l liveStorage) routesTo(name string) liveRoutes {
	var out liveRoutes
	for _, live := range l.ssh[name] {
		session := live.session
		unresolved := func(reason string) {
			out.failures = append(out.failures, fmt.Sprintf("session %s: %s", session.ID, reason))
			out.unresolved = append(out.unresolved, live.paths...)
		}
		switch {
		case live.err != nil:
			unresolved(live.err.Error())
		case core.SSHHostName(live.ssh.Destination) != name:
			// A session that recorded no connection takes its target's
			// current one, which can be another host.
			unresolved("its target now connects to " + live.ssh.Destination)
		default:
			at := indexOfRoute(out.routes, live.ssh)
			if at < 0 {
				out.routes = append(out.routes, storageRoute{ssh: *live.ssh})
				at = len(out.routes) - 1
			}
			out.routes[at].paths = append(out.routes[at].paths, live.paths...)
		}
	}
	return out
}

// addFleetProbes gives an AWS fleet paired probes per live instance, measuring the
// paths of every session on it through the locator of a workspace owner on it
// whose locator resolves, or else of the first other session whose locator
// does; an instance none of them reaches is the fleet's ProbeError. Sessions
// share an instance when an EC2 sub-agent keeps its parent's locator: a probe
// each would count the instance's totals twice, and each sample would replace
// the other's reading on the board.
func addFleetProbes(host *core.DeploymentCapacityTarget, config *core.Config, sessions []liveEC2Session) {
	type instance struct {
		locator   *core.TargetsTargetLocator
		sessionID string
		owner     bool
		err       error
		paths     []string
	}
	instances, order := map[string]*instance{}, []*instance{}
	for _, live := range sessions {
		known := instances[live.instance]
		if known == nil {
			known = &instance{}
			instances[live.instance] = known
			order = append(order, known)
		}
		known.paths = append(known.paths, live.paths...)
		if known.owner || known.locator != nil && !live.owner {
			continue
		}
		if locator, err := BackendLocator(live.session.Target, live.session, config); err != nil {
			known.err = err
		} else {
			known.locator, known.sessionID, known.owner = &locator, live.session.ID, live.owner
		}
	}
	for _, known := range order {
		err := known.err
		if known.locator != nil {
			var command core.CommandSpec
			if command, err = AWSAllocatedCapacityCommand(known.locator, known.sessionID); err == nil {
				// The first path supplies the mount's figures, which can
				// differ by project quota even on the same filesystem.
				paths := []string{known.locator.Workspace}
				pushUnique(&paths, sortedDedup(slices.Concat(ec2StoragePaths[:], known.paths)))
				host.Probes = append(host.Probes, command)
				host.StorageProbes = append(host.StorageProbes, SSHHostStorageCommand(known.locator.SSH, paths))
				host.FleetWorkspaces = append(host.FleetWorkspaces, known.locator.Workspace)
				continue
			}
		}
		message := err.Error()
		host.ProbeError = &message
	}
}

// addLocalStoragePaths names the paths to measure on this machine. CPU and
// memory come from sysinfo; storage is measured over the paths by
// MeasureLocalStorage. sessionPaths are the live sessions' own.
func addLocalStoragePaths(host *core.DeploymentCapacityTarget, config *core.Config, sessionPaths []string, measured func(targetID string) bool, readLocalStoragePaths func() ([]string, error)) {
	mbxPaths, err := readLocalStoragePaths()
	if err != nil {
		// The caller reports StorageWarning: only it knows whether this
		// failure is new.
		mbxPaths = nil
		warning := strings.Join(strings.Fields("mbx config: "+err.Error()), " ")
		host.StorageWarning = &warning
	}
	paths := []string{}
	pushUnique(&paths, localHostStoragePaths(mbxPaths))
	for _, targetID := range host.TargetIDs {
		if measured(targetID) {
			pushUnique(&paths, localRuntimeStoragePaths(config.Targets[targetID]))
		}
	}
	paths = sortedDedup(paths)
	host.StableIdentity.LocalTemplatePaths = slices.Clone(paths)
	host.LocalStoragePaths = sortedDedup(append(paths, sessionPaths...))
}

// addSSHHostConnections gives an SSH host, the capacity entry at index, one
// CPU probe per configured POSIX connection, and records each connection as a
// storage route owned by the first entry that configures it (addLiveRoutes
// gives the live sessions' routes). A route measures what that connection can
// read, against its own home and quota: the common SSH host paths, the runtime
// paths of the targets that connect through it, and the paths of the live
// sessions that run through it. A host no configured target reaches publishes
// no CPU and memory, so it gets storage probes only, unless byRoute: a
// connection only a live session uses is then sampled like any other, which
// tells what machine it reaches.
func addSSHHostConnections(host *core.DeploymentCapacityTarget, index int, config *core.Config, measured func(targetID string) bool, byRoute bool, routes *[]storageRoute) {
	connections := host.StableIdentity.Connections
	for _, targetID := range host.TargetIDs {
		template := config.Targets[targetID]
		position := connectionIndex(host.StableIdentity, template)
		if measured(targetID) {
			paths := &connections[position].Paths
			pushUnique(paths, sshRuntimeStoragePaths(template))
			if template.HostOS().IsWindows() {
				pushUnique(paths, core.WindowsHarnessStoragePaths(core.TemplateSite(template).Environment))
			}
		}
	}
	host.StableIdentity.StorageConnections = []string{}
	for position := range connections {
		connection := &connections[position]
		connection.Paths = sortedDedup(connection.Paths)
		if at := indexOfRoute(*routes, &connection.SSH); at >= 0 {
			(*routes)[at].paths = append((*routes)[at].paths, connection.Paths...)
		} else {
			*routes = append(*routes, storageRoute{ssh: connection.SSH, paths: append(sshHostStoragePaths(connection.SSH.Os), connection.Paths...), owner: index})
		}
		switch {
		case connection.SSH.Os.IsWindows(), len(host.TargetIDs) == 0 && !byRoute:
		case host.StableIdentity.SamplesNitroPool():
			host.Probes = append(host.Probes, SSHNitroHostCapacityCommand(&connection.SSH))
		default:
			host.Probes = append(host.Probes, SSHHostCapacityCommand(&connection.SSH))
		}
	}
}

// A profile has no machine binding. When several Windows logins could run
// it, wait for the launch to select one before sending its private paths.
// Once a session has a locator, liveSessionStorage uses its recorded route.
func windowsLaunchPaths(config *core.Config, active []*core.SessionRecord) map[string][]string {
	byTarget := map[string]string{}
	paths := map[string][]string{}
	for id, template := range config.EnabledTargets() {
		if ssh := template.SSHConnection(); ssh != nil && ssh.Os.IsWindows() {
			login := core.SshTargetFromSshConnection(ssh)
			byTarget[id] = core.StorageConnectionOf(&login)
			paths[byTarget[id]] = nil
		}
	}
	add := func(id string, profile core.HarnessProfile) {
		connection := byTarget[id]
		env := profile.EnvironmentAt(core.TemplateSite(config.Targets[id]))
		paths[connection] = append(paths[connection], core.WindowsHarnessStoragePaths(env)...)
	}
	if len(paths) == 1 {
		for id := range byTarget {
			for _, profile := range config.EnabledProfiles() {
				if _, refused := core.TargetLaunchRefusal(profile.Kind, core.SshHostOsWindows); !refused {
					add(id, profile)
				}
			}
		}
	} else if len(paths) > 1 {
		for _, session := range active {
			if session.Target == nil && byTarget[session.TargetTemplateID] != "" {
				add(session.TargetTemplateID, config.Profiles[session.LastProfile])
			}
		}
	}
	return paths
}

func indexOfRoute(routes []storageRoute, ssh *core.SshTarget) int {
	return slices.IndexFunc(routes, func(known storageRoute) bool { return SSHTargetsEqual(known.ssh, *ssh) })
}

// addLiveRoutes gives each route the paths of the live sessions that run
// through it, whatever entry owns it. A route only a live session uses is
// owned by the first entry that reaches its host. A live session whose
// connection is unknown has its absolute paths measured through every route to
// its host.
func addLiveRoutes(hosts []core.DeploymentCapacityTarget, live liveStorage, routes *[]storageRoute) {
	for _, name := range sortedKeys(live.ssh) {
		owner := slices.IndexFunc(hosts, func(host core.DeploymentCapacityTarget) bool {
			return host.Kind == core.DeploymentCapacityKindHost && !host.Local &&
				slices.ContainsFunc(host.StableIdentity.Connections, func(connection core.HostCapacityConnection) bool {
					return core.SSHHostName(connection.SSH.Destination) == name
				})
		})
		if owner < 0 {
			continue
		}
		sessions := live.routesTo(name)
		for _, route := range sessions.routes {
			at := indexOfRoute(*routes, &route.ssh)
			if at < 0 {
				*routes = append(*routes, storageRoute{ssh: route.ssh, paths: sshHostStoragePaths(route.ssh.Os), owner: owner})
				at = len(*routes) - 1
			}
			(*routes)[at].paths = append((*routes)[at].paths, route.paths...)
		}
		for index := range *routes {
			route := &(*routes)[index]
			if core.SSHHostName(route.ssh.Destination) != name {
				continue
			}
			for _, path := range sessions.unresolved {
				if core.IsAbsoluteIncludingUNCForSSH(route.ssh.Os, path) {
					route.paths = append(route.paths, path)
				}
			}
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

// SSHTargetsEqual reports whether two SSH targets use the same connection and host OS.
func SSHTargetsEqual(left, right core.SshTarget) bool {
	return core.SameStorageTarget(left, right)
}

// sortedDedup is `paths.sort(); paths.dedup()`.
func sortedDedup(paths []string) []string {
	sorted := slices.Clone(paths)
	slices.Sort(sorted)
	return slices.Compact(sorted)
}

// The directories Mjolnir writes to on an SSH host whatever runs there,
// relative to the SSH user's home where they live there: the upload staging
// and binary caches. Each is measured at its nearest existing ancestor.
func sshHostStoragePaths(hostOS core.SshHostOs) []string {
	if hostOS.IsWindows() {
		return append([]string{core.WindowsWorkerDataRoot(), core.WindowsWorkerStoreRoot()}, core.WindowsHarnessStoragePaths(nil)...)
	}
	return []string{
		core.RemoteCacheDirectory,
		core.DefaultBuildCacheDirectory,
		core.TemporaryDirectory,
	}
}

// The directories one runtime writes to on its SSH host, relative to the SSH
// user's home where they live there: worker roots and the workspace prefix,
// or the container engine's storage, and its mbx cache.
func sshRuntimeStoragePaths(template core.TargetTemplate) []string {
	paths := []string{}
	switch template := template.(type) {
	case core.TargetTemplateSshBare:
		paths = append(paths, core.TextForSSH(template.SSH.Os, core.RemoteWorkersDirectory),
			core.TextForSSH(template.SSH.Os, core.RemoteProfilesDirectory))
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

// The paths the local probe measures whatever runs here.
func localHostStoragePaths(mbxPaths []string) []string {
	paths := []string{
		core.CurrentDataLayout().Root(),
		core.TemporaryDirectory,
	}
	return append(paths, mbxPaths...)
}

// The paths the local probe measures for one local runtime.
func localRuntimeStoragePaths(template core.TargetTemplate) []string {
	paths := []string{}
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
