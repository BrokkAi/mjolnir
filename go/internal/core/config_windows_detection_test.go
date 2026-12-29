package core

import (
	"fmt"
	"strings"
	"testing"
)

func TestWithDetectedWindows(t *testing.T) {
	cfg := configTestFromTOML(t, fmt.Sprintf("version = %d\n[machines.win]\nkind = \"ssh\"\nhost = \"win.test\"\nos = \"posix\"\n", ConfigVersion))
	cfg = configTestFromTOML(t, configTestTOML(t, cfg))
	ssh := cfg.Machines["win"].(MachineSsh).SSH
	if !ssh.Os.IsPosix() {
		t.Fatal(ssh)
	}
	for _, id := range []string{"one", "two"} {
		cfg.Targets[id] = TargetTemplateSshBare{SSH: ssh}
	}
	cfg.DisabledTargets = map[string]struct{}{"two": {}}
	updated, changed, err := cfg.WithDetectedWindows("win", ssh)
	if err != nil || !changed || cfg.Machines["win"].(MachineSsh).SSH.Os.IsWindows() {
		t.Fatal(err, changed)
	}
	for _, id := range []string{"one", "two"} {
		if !updated.Targets[id].(TargetTemplateSshBare).SSH.Os.IsWindows() || cfg.Targets[id].(TargetTemplateSshBare).SSH.Os.IsWindows() {
			t.Fatal(id)
		}
	}
	if _, changed, err := updated.WithDetectedWindows("win", ssh); changed || err != nil {
		t.Fatal(changed, err)
	}
	if _, changed, err := cfg.WithDetectedWindows("win", SshConnection{Host: "other.test"}); changed || err != nil {
		t.Fatal(changed, err)
	}
	// A second machine already records the host as Windows: recording this
	// one too would make the configuration invalid, so it is refused.
	twin := cfg.Machines["win"].(MachineSsh)
	twin.SSH.Os = SshHostOsWindows
	collision := cfg
	collision.Machines = map[MachineID]Machine{"win": cfg.Machines["win"], "win-twin": twin}
	if _, changed, err := collision.WithDetectedWindows("win", ssh); changed || err == nil || !strings.Contains(err.Error(), "machine win-twin already records it") {
		t.Fatal(changed, err)
	}
	cfg.Targets["container"] = TargetTemplateSshPodman{SSH: ssh}
	if _, changed, err := cfg.WithDetectedWindows("win", ssh); changed || err == nil || cfg.Machines["win"].(MachineSsh).SSH.Os.IsWindows() {
		t.Fatal(changed, err)
	}
	// With several runtimes that are not bare, the refusal always names the
	// first by id, whatever order the map yields them in.
	cfg.Targets["a-docker"] = TargetTemplateSshDocker{SSH: ssh}
	for range 20 {
		_, _, err := cfg.WithDetectedWindows("win", ssh)
		if err == nil || !strings.Contains(err.Error(), "runtime a-docker (docker)") {
			t.Fatal(err)
		}
	}
}
