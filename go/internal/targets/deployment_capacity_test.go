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
