package targets

import (
	"errors"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// A stopped container must stay stopped. Exercise the CLI boundary, including
// the swap ceiling that would block growth past the original size on Docker.
func TestResizeStoppedContainer(t *testing.T) {
	ssh := testSSH()
	for _, tc := range []struct {
		kind       core.TargetsTargetLocatorKind
		engine     string
		remote     bool
		swap, flag string
	}{
		{core.TargetsTargetLocatorLocalDocker, "docker", false, "123", " --memory-swap 8589934592"},
		{core.TargetsTargetLocatorSshDocker, "docker", true, "-1", ""},
		{core.TargetsTargetLocatorLocalPodman, "podman", false, "0", ""},
		{core.TargetsTargetLocatorSshPodman, "podman", true, "123", " --memory-swap 8589934592"},
	} {
		t.Run(string(tc.kind), func(t *testing.T) {
			locator := &core.TargetsTargetLocator{Kind: tc.kind, ContainerID: "container-name"}
			if tc.remote {
				locator.SSH = &ssh
			}
			size := core.SessionResourceAllocationContainer{Cpus: 2, MemoryBytes: 4 << 30}
			stopped := strings.Replace(retainedInspection(nil), `"Running":true`, `"Running":false`, 1)
			stopped = strings.Replace(stopped, `"Memory":0`, `"Memory":0,"MemorySwap":`+tc.swap, 1)
			updated := false
			executor := &testExecutor{execute: func(cmd *core.CommandSpec) (core.CommandOutput, error) {
				if cmd.Purpose == "inspect retained session container" {
					return core.CommandOutput{Stdout: []byte(stopped)}, nil
				}
				if cmd.Purpose == "check Docker daemon" || cmd.Purpose == "check Podman cgroup controllers" {
					return core.CommandOutput{Stdout: []byte(`{"ServerVersion":"27","OSType":"linux","cgroupVersion":"v2","cgroupControllers":["cpu","memory"]}`)}, nil
				}
				line := strings.ReplaceAll(cmd.Program+" "+strings.Join(cmd.Args, " "), "'", "")
				if updated || (cmd.Program == "ssh") != tc.remote || !strings.Contains(line, tc.engine+" update --cpus 2 --memory 4294967296"+tc.flag+" source-id") {
					t.Fatalf("unexpected command %q", line)
				}
				updated = true
				return core.CommandOutput{}, nil
			}}
			command, err := PrepareContainerResize(locator, "session-fixture", size, executor)
			if err != nil || updated {
				t.Fatalf("prepare updated %v, err %v", updated, err)
			}
			if err := ApplyContainerResize(command, executor); err != nil || !updated {
				t.Fatalf("updated %v, err %v", updated, err)
			}
		})
	}
}

func TestResizeRunningContainerChecksBeforeShrinking(t *testing.T) {
	locator := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalDocker, ContainerID: "container-name"}
	size := core.SessionResourceAllocationContainer{Cpus: 2, MemoryBytes: 1 << 30}
	for _, tc := range []struct{ session, usage, want string }{
		{"someone-else", "", "foreign container"},
		{"session-fixture", "1073741825", "1073741825"},
		{"session-fixture", "unknown", "read container memory usage"},
		{"session-fixture", "123", "engine refused"},
	} {
		checked := false
		executor := &testExecutor{execute: func(cmd *core.CommandSpec) (core.CommandOutput, error) {
			switch cmd.Args[0] {
			case "container":
				return core.CommandOutput{Stdout: []byte(retainedInspection(nil))}, nil
			case "info":
				return core.CommandOutput{Stdout: []byte(`{"ServerVersion":"27","OSType":"linux"}`)}, nil
			case "exec":
				if tc.usage == "" {
					t.Fatal("exec in foreign container")
				}
				checked = true
				return core.CommandOutput{Stdout: []byte(tc.usage + "\n")}, nil
			case "update":
				if !checked {
					t.Fatal("update before usage check")
				}
				return core.CommandOutput{Status: 1, Stderr: []byte("engine refused")}, nil
			}
			return core.CommandOutput{}, errors.New("unexpected command")
		}}
		command, err := PrepareContainerResize(locator, tc.session, size, executor)
		if err == nil {
			err = ApplyContainerResize(command, executor)
		}
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("want %q, got %v", tc.want, err)
		}
	}
}

func TestResizeRefusesIgnoredLimits(t *testing.T) {
	for _, tc := range []struct {
		kind core.TargetsTargetLocatorKind
		info string
	}{
		{core.TargetsTargetLocatorLocalDocker, `{"ServerVersion":"27","OSType":"linux","CgroupDriver":"none"}`},
		{core.TargetsTargetLocatorLocalPodman, `{"cgroupVersion":"v2","cgroupControllers":["memory"]}`},
		{core.TargetsTargetLocatorLocalPodman, `{"cgroupVersion":"v1","security":{"rootless":true}}`},
	} {
		executor := &testExecutor{execute: func(cmd *core.CommandSpec) (core.CommandOutput, error) {
			if cmd.Args[0] == "container" {
				return core.CommandOutput{Stdout: []byte(retainedInspection(nil))}, nil
			}
			return core.CommandOutput{Stdout: []byte(tc.info)}, nil
		}}
		command, err := PrepareContainerResize(&core.TargetsTargetLocator{Kind: tc.kind, ContainerID: "container-name"}, "session-fixture", core.SessionResourceAllocationContainer{Cpus: 2, MemoryBytes: 1 << 30}, executor)
		if command != nil || err == nil || !strings.Contains(err.Error(), "cannot enforce") {
			t.Fatalf("%s: %v, %v", tc.info, command, err)
		}
	}
}
