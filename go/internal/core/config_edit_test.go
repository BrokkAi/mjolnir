package core

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Settings used to save a workspace_prefix that every new session on the machine
// then refused (#2303). A file that already holds one still loads and still takes
// unrelated edits.
func TestAnEditIsHeldToTheWorkspacePrefixRuleThatCreatesSessions(t *testing.T) {
	connection := func(host string, os SshHostOs) SshConnection { return SshConnection{Host: host, Os: os} }
	machine := func(host string, os SshHostOs, prefix string) MachineSsh {
		return MachineSsh{SSH: connection(host, os), WorkspacePrefix: prefix}
	}
	bare := func(machine MachineSsh) TargetTemplate {
		return TargetTemplateSshBare{SSH: machine.SSH, Permissions: PermissionModeGuardian, WorkspacePrefix: machine.WorkspacePrefix}
	}
	podman := func(machine MachineSsh) TargetTemplate {
		return TargetTemplateSshPodman{SSH: machine.SSH, ContainerTemplate: ContainerTemplate{
			Image: DefaultSessionImage, PullPolicy: ImagePullPolicyAuto, WorkspaceStorage: PodmanWorkspaceStoragePodmanVolume{},
		}}
	}
	// set gives box this machine, and every bare runtime on it the same.
	set := func(next MachineSsh) func(*Config) {
		return func(config *Config) {
			config.Machines["box"] = next
			for id, target := range config.Targets {
				if _, ok := target.(TargetTemplateSshBare); ok {
					config.Targets[id] = bare(next)
				}
			}
		}
	}
	posix, windows := SshHostOsPosix, SshHostOsWindows
	type edit struct {
		name   string
		before MachineSsh
		change func(*Config)
		// refused is text the refusal holds; empty when the edit saves.
		refused string
	}
	cases := []edit{
		{"an unrelated setting", machine("box", posix, "./"), func(config *Config) { config.Spinner = SpinnerStyleWave }, ""},
		{"another host for the same machine", machine("box", posix, "./"), set(machine("moved", posix, "./")), ""},
		{"a bad prefix for another bad one", machine("box", posix, "./"), set(machine("box", posix, "//")), `"//"`},
		{"a bad prefix corrected", machine("box", posix, "./"), set(machine("box", posix, "~/work")), ""},
		{"an operating system the prefix is wrong for", machine("box", posix, "/srv/work"), set(machine("box", windows, "/srv/work")), `C:\workspaces`},
		{"an operating system the prefix is right for", machine("box", posix, "~/work"), set(machine("box", windows, "~/work")), ""},
		{"a prefix wrong on both, moved to another operating system", machine("box", posix, "./"), set(machine("box", windows, "./")), `"./"`},
		{"a bare runtime renamed", machine("box", posix, "./"), func(config *Config) {
			config.Targets["renamed"] = config.Targets["box"]
			delete(config.Targets, "box")
		}, ""},
		{"a bare runtime added to a bad prefix", machine("box", posix, "./"), func(config *Config) {
			config.Targets["second"] = config.Targets["box"]
		}, `machine "box": workspace_prefix "./"`},
		{"a container runtime added to a bad prefix", machine("box", posix, "./"), func(config *Config) {
			config.Targets["container"] = podman(machine("box", posix, "./"))
		}, ""},
		{"a machine renamed", machine("box", posix, "./"), func(config *Config) {
			config.Machines["renamed"] = config.Machines["box"]
			delete(config.Machines, "box")
		}, ""},
		{"a machine renamed and given a bad prefix", machine("box", posix, "~/work"), func(config *Config) {
			set(machine("box", posix, "./"))(config)
			config.Machines["renamed"] = config.Machines["box"]
			delete(config.Machines, "box")
		}, `machine "renamed": workspace_prefix "./"`},
		{"a machine copied to another host", machine("box", posix, "./"), func(config *Config) {
			config.Machines["copy"] = machine("other", posix, "./")
		}, `machine "copy": workspace_prefix "./"`},
		{"a runtime that brings its own machine", machine("box", posix, "~/work"), func(config *Config) {
			config.Targets["new"] = bare(machine("other", posix, "~/."))
		}, `machine "other": workspace_prefix "~/."`},
	}
	for _, prefix := range []string{"~/.", "./", "//"} {
		cases = append(cases, edit{"posix " + prefix, machine("box", posix, "~/work"), set(machine("box", posix, prefix)), "/srv/workspaces"})
	}
	for _, prefix := range []string{`C:\`, `\srv`, `~/C:\data`, "/srv/work", LegacyWorkspacePrefix} {
		cases = append(cases, edit{"posix " + prefix, machine("box", posix, "~/work"), set(machine("box", posix, prefix)), ""})
	}
	for _, prefix := range []string{"~/.", "./", "//", `C:\`, `\srv`, `~/C:\data`, "/srv/work", `C:\work\..\other`} {
		cases = append(cases, edit{"windows " + prefix, machine("box", windows, "~/work"), set(machine("box", windows, prefix)), `C:\workspaces`})
	}
	for _, prefix := range []string{`C:\work`, `~\work`, LegacyWorkspacePrefix} {
		cases = append(cases, edit{"windows " + prefix, machine("box", windows, "~/work"), set(machine("box", windows, prefix)), ""})
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.toml")
			before := DefaultConfig()
			before.Machines = map[MachineID]Machine{"box": tc.before}
			before.Targets = map[string]TargetTemplate{"box": bare(tc.before)}
			if err := before.SaveTo(path); err != nil {
				t.Fatal(err)
			}
			written := readFileText(t, path)
			wanted := DefaultConfig()
			_, _, err := ConfigUpdateTo(path, func(config *Config) (struct{}, error) {
				tc.change(config)
				wanted.Machines, wanted.Targets = maps.Clone(config.Machines), maps.Clone(config.Targets)
				return struct{}{}, nil
			})
			if tc.refused != "" {
				if err == nil || !strings.Contains(err.Error(), tc.refused) {
					t.Fatalf("error %v, want one that says %s", err, tc.refused)
				}
				if got := readFileText(t, path); got != written {
					t.Fatalf("a refused edit wrote the file:\n%s", got)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			loaded, err := ConfigLoadFrom(path)
			if err != nil {
				t.Fatal(err)
			}
			if !maps.EqualFunc(loaded.Machines, wanted.Machines, machineEqual) || len(loaded.Targets) != len(wanted.Targets) {
				t.Fatalf("saved %+v %+v, want %+v %+v", loaded.Machines, loaded.Targets, wanted.Machines, wanted.Targets)
			}
		})
	}
}

// A copy that stands beside the original is a new machine; only a machine
// whose old id is gone is the same one renamed. Validate refuses two machines
// with one connection too, but this rule must not rest on that.
func TestAMachineCopiedOnTheSameHostIsNotARename(t *testing.T) {
	machine := MachineSsh{SSH: SshConnection{Host: "box"}, WorkspacePrefix: "./"}
	previous, next := DefaultConfig(), DefaultConfig()
	previous.Machines = map[MachineID]Machine{"box": machine}
	next.Machines = map[MachineID]Machine{"renamed": machine}
	if err := next.ValidateEditFrom(previous); err != nil {
		t.Fatalf("a rename: %v", err)
	}
	next.Machines = map[MachineID]Machine{"box": machine, "copy": machine}
	if err := next.ValidateEditFrom(previous); err == nil || !strings.Contains(err.Error(), `machine "copy"`) {
		t.Fatalf("a copy beside the original: %v", err)
	}
}

// A file from before machines were split from runtimes has no machine to
// compare by id until it is loaded, and an unrelated save migrates it.
func TestAnOldFileWithABadWorkspacePrefixTakesAnUnrelatedEdit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	old := "version = 10\n\n[targets.box]\nkind = \"ssh-bare\"\nhost = \"box.test\"\npermissions = \"yolo\"\nworkspace_prefix = \"./\"\n"
	if err := os.WriteFile(path, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ConfigUpdateTo(path, func(config *Config) (struct{}, error) {
		config.Spinner = SpinnerStyleWave
		return struct{}{}, nil
	}); err != nil {
		t.Fatal(err)
	}
	text := readFileText(t, path)
	for _, want := range []string{fmt.Sprintf("version = %d", ConfigVersion), "[machines.\"box.test\"]", "workspace_prefix = \"./\""} {
		if !strings.Contains(text, want) {
			t.Fatalf("no %s in\n%s", want, text)
		}
	}
}

func readFileText(t *testing.T, path string) string {
	t.Helper()
	text, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(text)
}
