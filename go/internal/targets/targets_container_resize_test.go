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
		kind               core.TargetsTargetLocatorKind
		engine             string
		remote             bool
		memory, swap, flag string
	}{
		{core.TargetsTargetLocatorLocalDocker, "docker", false, "2147483648", "3221225472", " --memory-swap 5368709120"},
		{core.TargetsTargetLocatorLocalDocker, "docker", false, "8589934592", "8589934592", " --memory-swap 4294967296"},
		{core.TargetsTargetLocatorLocalDocker, "docker", false, "2147483648", "4294967296", " --memory-swap 6442450944"},
		{core.TargetsTargetLocatorLocalDocker, "docker", false, "0", "123", " --memory-swap 8589934592"},
		{core.TargetsTargetLocatorLocalDocker, "docker", false, "2147483648", "9223372036854775807", "overflow"},
		{core.TargetsTargetLocatorSshDocker, "docker", true, "0", "-1", ""},
		{core.TargetsTargetLocatorLocalPodman, "podman", false, "0", "0", ""},
		{core.TargetsTargetLocatorSshPodman, "podman", true, "4294967296", "12884901888", " --memory-swap 12884901888"},
	} {
		t.Run(string(tc.kind), func(t *testing.T) {
			locator := &core.TargetsTargetLocator{Kind: tc.kind, ContainerID: "container-name"}
			if tc.remote {
				locator.SSH = &ssh
			}
			size := core.SessionResourceAllocationContainer{Cpus: 2, MemoryBytes: 4 << 30}
			stopped := strings.Replace(retainedInspection(nil), `"Running":true`, `"Running":false`, 1)
			stopped = strings.Replace(stopped, `"Memory":0`, `"Memory":`+tc.memory+`,"MemorySwap":`+tc.swap, 1)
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
			plan, err := PrepareContainerResize(locator, "session-fixture", size, executor)
			if tc.flag == "overflow" {
				if err == nil || !strings.Contains(err.Error(), "container limits are too large") {
					t.Fatalf("expected overflow refusal, got %v", err)
				}
				return
			}
			if err != nil || updated {
				t.Fatalf("prepare updated %v, err %v", updated, err)
			}
			if err := CheckContainerResizeMemory(plan, executor); err != nil {
				t.Fatal(err)
			}
			if err := ApplyContainerResize(plan, executor); err != nil || !updated {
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
		plan, err := PrepareContainerResize(locator, tc.session, size, executor)
		if checked {
			t.Error("sampled memory before dispatch")
		}
		if err == nil {
			err = CheckContainerResizeMemory(plan, executor)
		}
		if err == nil {
			err = ApplyContainerResize(plan, executor)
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
		plan, err := PrepareContainerResize(&core.TargetsTargetLocator{Kind: tc.kind, ContainerID: "container-name"}, "session-fixture", core.SessionResourceAllocationContainer{Cpus: 2, MemoryBytes: 1 << 30}, executor)
		if plan != nil || err == nil || !strings.Contains(err.Error(), "cannot enforce") {
			t.Fatalf("%s: %v, %v", tc.info, plan, err)
		}
	}
}

func TestResizeUpdateFailure(t *testing.T) {
	ssh := testSSH()
	lost := errors.New("result lost")
	for _, tc := range []struct {
		remote  bool
		status  int
		failure error
	}{
		{false, 1, nil},
		{true, 255, nil},
		{true, 125, nil},
		{false, 0, lost},
		{true, 0, lost},
	} {
		locator := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalDocker, ContainerID: "container-name"}
		if tc.remote {
			locator.Kind = core.TargetsTargetLocatorSshDocker
			locator.SSH = &ssh
		}
		executor := &testExecutor{execute: func(cmd *core.CommandSpec) (core.CommandOutput, error) {
			switch cmd.Purpose {
			case "inspect retained session container":
				return core.CommandOutput{Stdout: []byte(strings.Replace(retainedInspection(nil), `"Running":true`, `"Running":false`, 1))}, nil
			case "check Docker daemon":
				return core.CommandOutput{Stdout: []byte(`{"ServerVersion":"27","OSType":"linux"}`)}, nil
			case "resize container":
				return core.CommandOutput{Status: tc.status, Stderr: []byte("failed\nCaused by:\nengine error\n")}, tc.failure
			}
			t.Fatalf("unexpected command %v", cmd)
			return core.CommandOutput{}, nil
		}}
		plan, err := PrepareContainerResize(locator, "session-fixture", core.SessionResourceAllocationContainer{Cpus: 2, MemoryBytes: 4 << 30}, executor)
		if err != nil {
			t.Fatal(err)
		}
		err = ApplyContainerResize(plan, executor)
		if err == nil || (tc.failure != nil && !errors.Is(err, lost)) || (tc.failure == nil && err.Error() != "engine error") {
			t.Fatalf("%v: err %v", tc, err)
		}
	}
}
