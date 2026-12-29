package targets

import (
	"slices"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// An SSH host can be named "local", which is also the storage board's name for
// the daemon's machine. A live session there whose target was removed is
// measured through its own SSH login, never by the daemon machine's probe,
// whether or not a local target is configured.
func TestASessionOnAnSSHHostNamedLocalIsNotMeasuredOnTheDaemonsMachine(t *testing.T) {
	user := "build"
	removed := core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "local", User: &user}}
	runtime := core.TargetRuntimeSettingsFromTemplate(removed)
	session := core.SessionRecord{
		ID:               "live",
		TargetTemplateID: "removed-target",
		State:            core.SessionStateRunning,
		Target:           core.TargetLocatorSshBare{Host: "local", Workspace: "/srv/ws/live"},
		TargetRuntime:    &runtime,
	}
	for name, configured := range map[string]map[string]core.TargetTemplate{
		"with a local target":    {"localhost": core.TargetTemplateLocalBare{}, "other": core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "other.test"}}},
		"without a local target": {"other": core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "other.test"}}},
	} {
		t.Run(name, func(t *testing.T) {
			config := core.DefaultConfig()
			config.Targets = configured
			state := core.NewStateState()
			state.Sessions.Insert(session.ID, session)
			state.EnvironmentOwners.Insert(session.ID, session.ID)

			hosts := DeploymentCapacityTargets(&config, &state, func() ([]string, error) { return nil, nil })
			var ssh *core.DeploymentCapacityTarget
			for index := range hosts {
				host := &hosts[index]
				if host.Local && slices.ContainsFunc(host.LocalStoragePaths, func(path string) bool { return strings.HasPrefix(path, "/srv/ws") }) {
					t.Errorf("the daemon's machine measures the SSH session's workspace: %v", host.LocalStoragePaths)
				}
				if host.ID == core.SSHCapacityHostID("local") {
					ssh = host
				}
			}
			if ssh == nil || ssh.ProbeError != nil || len(ssh.StorageProbes) != 1 {
				ids := []string{}
				for _, host := range hosts {
					ids = append(ids, host.ID)
				}
				t.Fatalf("no SSH probe for the host named local among %v", ids)
			}
			probe := ssh.StorageProbes[0]
			if probe.SSHDestination == nil || *probe.SSHDestination != "build@local" || !strings.Contains(strings.Join(probe.Args, " "), "/srv/ws/live") {
				t.Errorf("the SSH probe does not measure the workspace through build@local: %v %v", probe.SSHDestination, probe.Args)
			}
		})
	}
}

// Two logins reach one host. A live session's paths are measured through its
// own login, which reads them against its own home, and never through the
// other login, even when the session's login is no longer configured.
func TestALiveSessionsPathsAreMeasuredThroughItsOwnLogin(t *testing.T) {
	const host = "shared.test"
	alice, bob := "alice", "bob"
	aliceTarget := core.TargetTemplateSshBare{SSH: core.SshConnection{Host: host, User: &alice}}
	bobTarget := core.TargetTemplateSshBare{SSH: core.SshConnection{Host: host, User: &bob}}
	runtime := core.TargetRuntimeSettingsFromTemplate(bobTarget)
	session := core.SessionRecord{
		ID:               "bob-live",
		TargetTemplateID: "bob-target",
		State:            core.SessionStateRunning,
		Target:           core.TargetLocatorSshBare{Host: host, Workspace: "/srv/bob/ws/bob-live"},
		TargetRuntime:    &runtime,
	}
	for name, configured := range map[string]map[string]core.TargetTemplate{
		"both logins configured":      {"alice-target": aliceTarget, "bob-target": bobTarget},
		"the session's login removed": {"alice-target": aliceTarget},
	} {
		t.Run(name, func(t *testing.T) {
			config := core.DefaultConfig()
			config.Targets = configured
			state := core.NewStateState()
			state.Sessions.Insert(session.ID, session)
			state.EnvironmentOwners.Insert(session.ID, session.ID)

			hosts := DeploymentCapacityTargets(&config, &state, func() ([]string, error) { return nil, nil })
			measuredBy := map[string]string{}
			for _, entry := range hosts {
				for _, probe := range entry.StorageProbes {
					if probe.SSHDestination != nil && core.SSHHostName(*probe.SSHDestination) == host {
						measuredBy[*probe.SSHDestination] += strings.Join(probe.Args, " ")
					}
				}
			}
			if args := measuredBy["alice@"+host]; strings.Contains(args, "bob-live") {
				t.Errorf("alice's probe measures bob's session: %s", args)
			}
			if args := measuredBy["bob@"+host]; !strings.Contains(args, core.RemoteWorkersDirectory+"/bob-live") {
				t.Errorf("no probe through bob@%s measures bob's worker root: %v", host, measuredBy)
			}
		})
	}
}

// Two capacity entries (hosts written `alice@build` and `bob@build`) share the
// clean host name `build`. A live session's route to it is probed once, by one
// entry, with the common paths, its targets' paths and the session's own.
func TestALiveRouteOfAHostTwoCapacityEntriesShareIsProbedOnce(t *testing.T) {
	aliceTarget := core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "alice@build"}}
	bobTarget := core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "bob@build"}}
	runtime := core.TargetRuntimeSettingsFromTemplate(aliceTarget)
	session := core.SessionRecord{
		ID:               "alice-live",
		TargetTemplateID: "alice-target",
		State:            core.SessionStateRunning,
		Target:           core.TargetLocatorSshBare{Host: "alice@build", Workspace: "/srv/alice/ws/alice-live"},
		TargetRuntime:    &runtime,
	}
	config := core.DefaultConfig()
	config.Targets = map[string]core.TargetTemplate{"alice-target": aliceTarget, "bob-target": bobTarget}
	state := core.NewStateState()
	state.Sessions.Insert(session.ID, session)
	state.EnvironmentOwners.Insert(session.ID, session.ID)

	hosts := DeploymentCapacityTargets(&config, &state, func() ([]string, error) { return nil, nil })
	var alice []core.CommandSpec
	var identities []string
	for _, entry := range hosts {
		identities = append(identities, entry.StableIdentity.StorageConnections...)
		for _, probe := range entry.StorageProbes {
			if probe.SSHDestination != nil && *probe.SSHDestination == "alice@build" {
				alice = append(alice, probe)
			}
		}
	}
	if len(alice) != 1 {
		t.Fatalf("alice's route is probed %d times, want once", len(alice))
	}
	args := strings.Join(alice[0].Args, " ")
	for _, want := range []string{core.RemoteWorkersDirectory + "/alice-live", "/srv/alice/ws/alice-live"} {
		if !strings.Contains(args, want) {
			t.Errorf("the probe does not measure %s: %s", want, args)
		}
	}
	if len(identities) != 2 {
		t.Errorf("the entries name %d storage connections, want one for each route", len(identities))
	}
}

// A host with a Nitro target reads the sandbox pool through every login,
// besides reporting physical memory, because the sandboxes are admitted against
// the pool and its other containers against physical memory. Every login runs
// the same probe, whichever way the targets are named. The pool is the host's only
// budget (StableIdentity.NitroPool) when nothing else draws on its memory: a
// disabled sibling with no live session draws on none. A host with no Nitro
// target has no pool to ask for.
func TestAHostWithANitroTargetReadsItsPoolThroughEveryLogin(t *testing.T) {
	connection := func(user string) core.SshConnection {
		return core.SshConnection{Host: "shared.test", User: &user}
	}
	for _, test := range []struct {
		name            string
		disabled, live  bool
		noNitro         bool
		sharedLogin     bool
		wantPoolIsAlone bool
	}{
		{name: "an enabled Podman target"},
		{name: "an enabled Podman target through the same login", sharedLogin: true},
		{name: "a disabled Podman target", disabled: true, wantPoolIsAlone: true},
		{name: "a disabled Podman target through the same login", disabled: true, sharedLogin: true, wantPoolIsAlone: true},
		{name: "a disabled Podman target with a live session", disabled: true, live: true},
		{name: "only disabled Podman targets", disabled: true, noNitro: true},
	} {
		for _, names := range [][2]string{{"a", "b"}, {"b", "a"}} {
			t.Run(test.name+" named "+names[1], func(t *testing.T) {
				podmanLogin := "bob"
				if test.sharedLogin {
					podmanLogin = "alice"
				}
				config := core.DefaultConfig()
				config.Targets = map[string]core.TargetTemplate{
					names[0]: core.TargetTemplateSshNitro{SSH: connection("alice")},
					names[1]: core.TargetTemplateSshPodman{SSH: connection(podmanLogin)},
				}
				if test.disabled {
					config.DisabledTargets = map[string]struct{}{names[1]: {}}
				}
				if test.noNitro {
					config.Targets[names[0]] = core.TargetTemplateSshPodman{SSH: connection("alice")}
					config.DisabledTargets[names[0]] = struct{}{}
				}
				state := core.NewStateState()
				if test.live {
					state.Sessions.Insert("live", core.SessionRecord{ID: "live", TargetTemplateID: names[1], State: core.SessionStateRunning})
				}
				hosts := DeploymentCapacityTargets(&config, &state, func() ([]string, error) { return nil, nil })
				index := slices.IndexFunc(hosts, func(host core.DeploymentCapacityTarget) bool {
					return host.ID == core.SSHCapacityHostID("shared.test")
				})
				wantProbes := 2
				if test.sharedLogin {
					wantProbes = 1
				}
				if index < 0 || len(hosts[index].Probes) != wantProbes {
					t.Fatalf("no host with %d capacity probes among %+v", wantProbes, hosts)
				}
				host := hosts[index]
				for _, probe := range host.Probes {
					if pool := strings.Contains(probe.Args[len(probe.Args)-1], "memory.pool.total="); pool != !test.noNitro {
						t.Errorf("%s reads the pool: %t, want %t", *probe.SSHDestination, pool, !test.noNitro)
					}
				}
				if host.StableIdentity.NitroPool != test.wantPoolIsAlone {
					t.Errorf("the pool is the host's only budget: %t, want %t", host.StableIdentity.NitroPool, test.wantPoolIsAlone)
				}
			})
		}
	}
}

// DeploymentCapacityRoutes gives each SSH connection an entry of its own, with
// one connection and one probe each, named by host when the host has one
// connection. A connection only a live session uses is sampled too, with no
// targets, so the daemon can tell what machine the retained session is on.
func TestRoutesGiveEachConnectionOneEntryAndOneProbe(t *testing.T) {
	login := func(host, user string) core.SshConnection { return core.SshConnection{Host: host, User: &user} }
	config := core.DefaultConfig()
	config.Targets = map[string]core.TargetTemplate{
		"nitro": core.TargetTemplateSshNitro{SSH: login("shared.test", "alice")},
		"bare":  core.TargetTemplateSshBare{SSH: login("shared.test", "bob")},
		"solo":  core.TargetTemplateSshBare{SSH: login("solo.test", "alice")},
	}
	config.DisabledTargets = map[string]struct{}{"bare": {}}
	carol := login("shared.test", "carol")
	runtime := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateSshBare{SSH: carol})
	state := core.NewStateState()
	state.Sessions.Insert("live", core.SessionRecord{
		ID: "live", TargetTemplateID: "removed", State: core.SessionStateRunning,
		Target:        core.TargetLocatorSshBare{Host: "shared.test", Workspace: "/srv/carol/ws/live"},
		TargetRuntime: &runtime,
	})
	state.EnvironmentOwners.Insert("live", "live")

	byDestination := map[string]core.DeploymentCapacityTarget{}
	for _, entry := range DeploymentCapacityRoutes(&config, &state, func() ([]string, error) { return nil, nil }) {
		if len(entry.StableIdentity.Connections) != 1 || len(entry.Probes) != 1 || len(entry.StorageProbes) != 1 {
			t.Errorf("%s has %d connections, %d probes and %d storage probes, want one each", entry.ID, len(entry.StableIdentity.Connections), len(entry.Probes), len(entry.StorageProbes))
			continue
		}
		byDestination[entry.StableIdentity.Connections[0].SSH.Destination] = entry
	}
	if len(byDestination) != 4 {
		t.Fatalf("got entries for %d connections, want 4", len(byDestination))
	}
	reads := func(entry core.DeploymentCapacityTarget) bool {
		return strings.Contains(entry.Probes[0].Args[len(entry.Probes[0].Args)-1], "memory.pool.total=")
	}
	solo := byDestination["alice@solo.test"]
	if solo.ID != core.SSHCapacityHostID("solo.test") || !slices.Equal(solo.TargetIDs, []string{"solo"}) {
		t.Errorf("the host's only connection is %s with targets %v", solo.ID, solo.TargetIDs)
	}
	nitro, bare, live := byDestination["alice@shared.test"], byDestination["bob@shared.test"], byDestination["carol@shared.test"]
	for _, entry := range []core.DeploymentCapacityTarget{nitro, bare, live} {
		if !strings.HasPrefix(entry.ID, "ssh-route:") {
			t.Errorf("%s is one of several connections to %s, want an ssh-route ID", entry.ID, entry.Host)
		}
	}
	if !reads(nitro) || reads(bare) || reads(live) {
		t.Errorf("pool read by nitro %t, bare %t, live-only %t, want only the Nitro connection", reads(nitro), reads(bare), reads(live))
	}
	if !bare.StableIdentity.NitroPool || len(live.TargetIDs) != 0 {
		t.Errorf("the disabled bare connection's NitroPool is %t and the live-only one has targets %v", bare.StableIdentity.NitroPool, live.TargetIDs)
	}
	if args := strings.Join(live.StorageProbes[0].Args, " "); !strings.Contains(args, "/srv/carol/ws/live") {
		t.Errorf("the live-only probe does not measure the session's workspace: %s", args)
	}
}

func TestCapacityFiltersInactiveSessionsBeforeSorting(t *testing.T) {
	state := core.NewStateState()
	state.Sessions.Insert("inactive", core.SessionRecord{ID: "inactive", State: core.SessionStateStopped})
	state.Sessions.Insert("live", core.SessionRecord{ID: "live", State: core.SessionStateRunning})
	if got := activeCapacitySessions(&state); len(got) != 1 || got[0].ID != "live" {
		t.Fatal("unexpected active sessions", got)
	}
}

func TestDeploymentCapacityRoutesWithStoredUsesProvidedSnapshot(t *testing.T) {
	config := core.DefaultConfig()
	config.Targets = map[string]core.TargetTemplate{
		"local-docker": core.TargetTemplateLocalDocker{},
	}
	state := core.NewStateState()
	stored := config.WithLocalTargets()
	t.Setenv("PATH", t.TempDir())
	got := DeploymentCapacityRoutesWithStored(&config, &state, stored, func() ([]string, error) { return nil, nil })
	without := DeploymentCapacityRoutesWithStored(&config, &state, core.Config{}, func() ([]string, error) { return nil, nil })
	wantPaths := localRuntimeStoragePaths(config.Targets["local-docker"])
	if len(wantPaths) == 0 {
		t.Fatal("expected local-docker runtime storage paths")
	}
	localPaths := func(hosts []core.DeploymentCapacityTarget) []string {
		for _, host := range hosts {
			if host.Local {
				return host.LocalStoragePaths
			}
		}
		return nil
	}
	if !slices.Contains(localPaths(got), wantPaths[0]) {
		t.Fatalf("expected provided stored snapshot to include %s even when PATH lacks docker, got %v", wantPaths[0], localPaths(got))
	}
	if slices.Contains(localPaths(without), wantPaths[0]) {
		t.Fatalf("expected empty stored snapshot to omit %s, got %v", wantPaths[0], localPaths(without))
	}
}

// The same SSH login can be configured with both host operating systems.
// Doctor groups by host, while the daemon schedules each route separately.
func TestStorageRoutesDistinguishHostOSOnTheSameSSHLogin(t *testing.T) {
	user := "alice"
	posix := core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "example.test", User: &user}}
	windows := posix
	windows.SSH.Os = core.SshHostOsWindows
	noLocalPaths := func() ([]string, error) { return nil, nil }
	for name, templates := range map[string]map[string]core.TargetTemplate{
		"POSIX first":   {"a": posix, "b": windows},
		"Windows first": {"a": windows, "b": posix},
	} {
		t.Run(name, func(t *testing.T) {
			config := core.DefaultConfig()
			config.Targets = templates
			state := core.NewStateState()
			hosts := DeploymentCapacityTargets(&config, &state, noLocalPaths)
			if len(hosts) != 1 || len(hosts[0].StableIdentity.Connections) != 2 || len(hosts[0].StorageProbes) != 2 {
				t.Fatal("doctor must measure both connections on one host")
			}
			probes := hosts[0].StorageProbes
			if probes[0].StorageConnection() == probes[1].StorageConnection() {
				t.Fatal("Windows and POSIX probes share a storage board entry")
			}
			routes := DeploymentCapacityRoutes(&config, &state, noLocalPaths)
			if len(routes) != 2 || routes[0].StableIdentity.SameSource(routes[1].StableIdentity) {
				t.Fatal("the daemon must schedule independent Windows and POSIX readings")
			}
			for _, route := range routes {
				if len(route.TargetIDs) != 1 || len(route.StorageProbes) != 1 {
					t.Fatalf("route %s has targets %v and %d storage probes", route.ID, route.TargetIDs, len(route.StorageProbes))
				}
				ssh := templateConnection(templates[route.TargetIDs[0]])
				if route.StorageProbes[0].StorageConnection() != core.StorageConnectionOf(&ssh) || len(route.Probes) != 1 || route.Probes[0].IsWindowsCommand() != ssh.Os.IsWindows() {
					t.Errorf("wrong probes for %s", route.TargetIDs[0])
				}
			}
		})
	}
}

// The installation can land on a separate volume from both the SSH login
// and a live session's workspace. Paths may contain cmd metacharacters.
func TestWindowsSSHStoragePlansOverrideAndWorkspaceDrives(t *testing.T) {
	template := core.TargetTemplateSshBare{
		SSH:             core.SshConnection{Host: "win", Os: core.SshHostOsWindows},
		WorkspacePrefix: `E:\New projects`,
	}
	config := core.DefaultConfig()
	config.Targets = map[string]core.TargetTemplate{"win": template}
	profile := core.HarnessProfile{Enabled: true}
	profile.Environment.Insert("LoCalAppData", `d:\Cache & 100% private`)
	config.Profiles = map[string]core.HarnessProfile{"dev": profile}
	state := core.NewStateState()
	probe := func(want ...string) core.CommandSpec {
		t.Helper()
		routes := DeploymentCapacityRoutes(&config, &state, func() ([]string, error) { return nil, nil })
		for _, route := range routes {
			if !slices.Contains(route.TargetIDs, "win") || len(route.StorageProbes) != 1 {
				continue
			}
			command := route.StorageProbes[0]
			if !command.IsWindowsCommand() || strings.Contains(strings.Join(command.Args, " "), "private") {
				t.Fatalf("unexpected Windows storage command %q", command.Args)
			}
			for _, path := range want {
				if !slices.Contains(command.WindowsStoragePaths(), path) {
					t.Fatalf("missing %q in %q", path, command.WindowsStoragePaths())
				}
			}
			return command
		}
		t.Fatalf("missing Windows storage probe")
		return core.CommandSpec{}
	}
	const cache = `d:\Cache & 100% private\mjolnir\harnesses`
	probe(cache, `d:\Cache & 100% private\mjolnir\node`, template.WorkspacePrefix, core.WindowsWorkerStoreRoot())
	other := template
	other.SSH.Host = "other"
	config.Targets["other"] = other
	if unbound := probe(); slices.Contains(unbound.WindowsStoragePaths(), cache) {
		t.Fatal("unselected profile paths sent to several logins")
	}
	session := core.SessionRecord{
		ID: "live", TargetTemplateID: "win", LastProfile: "dev", State: core.SessionStateRunning,
		Target: core.TargetLocatorSshBare{Host: "win", Workspace: `F:\old\live`},
	}
	state.Sessions.Insert(session.ID, session)
	state.EnvironmentOwners.Insert(session.ID, session.ID)
	command := probe(cache, template.WorkspacePrefix, `F:\old\live`)
	for _, route := range DeploymentCapacityRoutes(&config, &state, func() ([]string, error) { return nil, nil }) {
		if route.Host == "other" && slices.Contains(route.StorageProbes[0].WindowsStoragePaths(), cache) {
			t.Fatal("live profile shared with another login")
		}
	}
	paths, err := state.SessionStorage(&session, &config)
	if err != nil || paths.Connection != command.StorageConnection() || !slices.Contains(paths.All(), cache) {
		t.Fatalf("session storage %+v, %v", paths, err)
	}

	// Bare templates have no environment table. Exercise the target-only
	// override at the runtime settings boundary used by the planner.
	config.Profiles["dev"] = core.HarnessProfile{Enabled: true}
	settings := core.TargetRuntimeSettingsFromTemplate(template)
	settings.Environment["LOCALAPPDATA"] = `G:\private`
	session.TargetRuntime = &settings
	state.Sessions.Insert(session.ID, session)
	probe(template.WorkspacePrefix, `F:\old\live`, `G:\private\mjolnir\harnesses`)
}
