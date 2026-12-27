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
