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

// A host with a Nitro target asks the engine for its pool through every login,
// besides reporting physical memory, because the sandboxes are admitted against
// the pool and its other containers against physical memory. The poller takes
// the first login that answers, so the login that runs the sandboxes comes
// first, whichever way the targets are named. The pool is the host's only
// budget (StableIdentity.NitroPool) when nothing else draws on its memory: a
// disabled sibling with no live session draws on none. A host with no Nitro
// target has no pool to ask for.
func TestAHostWithANitroTargetAsksTheEngineForItsPoolThroughEveryLogin(t *testing.T) {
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
					if pool := strings.Contains(probe.Args[len(probe.Args)-1], "microvm.info="); pool != !test.noNitro {
						t.Errorf("%s asks the engine for the pool: %t, want %t", *probe.SSHDestination, pool, !test.noNitro)
					}
				}
				if first := *host.Probes[0].SSHDestination; !test.noNitro && !strings.HasPrefix(first, "alice@") {
					t.Errorf("the first probe goes through %s, not the login that runs the sandboxes", first)
				}
				if host.StableIdentity.NitroPool != test.wantPoolIsAlone {
					t.Errorf("the pool is the host's only budget: %t, want %t", host.StableIdentity.NitroPool, test.wantPoolIsAlone)
				}
			})
		}
	}
}
