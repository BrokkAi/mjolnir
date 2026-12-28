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
			plan, err := PrepareContainerResize(locator, "session-fixture", size, executor)
			if err != nil || updated {
				t.Fatalf("prepare updated %v, err %v", updated, err)
			}
			if uncertain, err := ApplyContainerResize(plan, executor); uncertain || err != nil || !updated {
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
		if err == nil {
			_, err = ApplyContainerResize(plan, executor)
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

func TestResizeReadback(t *testing.T) {
	ssh := testSSH()
	locator := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshPodman, SSH: &ssh, ContainerID: "container-name"}
	size := core.SessionResourceAllocationContainer{Cpus: 2, MemoryBytes: 4 << 30}
	fixture := strings.NewReplacer(`"Memory":0`, `"Memory":4294967296`, `"NanoCpus":0`, `"NanoCpus":2000000000`).Replace(retainedInspection(nil))
	var output core.CommandOutput
	var executeErr error
	name := "container-name"
	executor := &testExecutor{execute: func(cmd *core.CommandSpec) (core.CommandOutput, error) {
		if cmd.Purpose == "check Podman cgroup controllers" {
			return core.CommandOutput{Stdout: []byte(`{"cgroupVersion":"v2","cgroupControllers":["cpu","memory"]}`)}, nil
		}
		if cmd.Program != "ssh" || cmd.Purpose != "inspect retained session container" || !strings.Contains(strings.Join(cmd.Args, " "), name) {
			t.Fatalf("unexpected command %v", cmd)
		}
		return output, executeErr
	}}
	for _, tc := range []struct {
		from, to string
		match    bool
	}{
		{"2000000000", "2000000001", false},
		{"4294967296", "4294967295", false},
		{"2000000000", "2000000000", true},
	} {
		output.Stdout = []byte(strings.Replace(fixture, tc.from, tc.to, 1))
		plan, err := PrepareContainerResize(locator, "session-fixture", size, executor)
		if err != nil || plan.AlreadyApplied != tc.match {
			t.Fatalf("%v: plan %v, err %v", tc, plan, err)
		}
		if tc.match {
			if uncertain, err := ApplyContainerResize(plan, executor); uncertain || err != nil {
				t.Fatalf("no-op: %v %v", uncertain, err)
			}
		}
	}
	output.Stdout = []byte(strings.Replace(fixture, "2000000000", "1000000000", 1))
	plan, err := PrepareContainerResize(locator, "session-fixture", size, executor)
	if err != nil {
		t.Fatal(err)
	}
	name = "source-id"
	output.Stdout = []byte(fixture)
	if got, err := InspectContainerSize(plan, executor); err != nil || got != size {
		t.Fatalf("got %v, %v", got, err)
	}
	for _, tc := range []struct{ from, to, want string }{
		{"source-id", "replacement", "different ID"},
		{"session-fixture", "other", "foreign container"},
		{"2000000000", "2000000001", "NanoCpus"},
		{"2000000000", "0", "NanoCpus"},
		{"4294967296", "0", "Memory"},
	} {
		output.Stdout = []byte(strings.Replace(fixture, tc.from, tc.to, 1))
		if _, err := InspectContainerSize(plan, executor); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%v: %v", tc, err)
		}
	}
	output = core.CommandOutput{Status: 1, Stderr: []byte("no such container")}
	if _, err := InspectContainerSize(plan, executor); !errors.Is(err, ErrRetainedContainerMissing) {
		t.Fatal(err)
	}
	executeErr = errors.New("transport failed")
	if _, err := InspectContainerSize(plan, executor); !errors.Is(err, executeErr) {
		t.Fatal(err)
	}
}

func TestResizeUpdateFailure(t *testing.T) {
	ssh := testSSH()
	lost := errors.New("result lost")
	for _, tc := range []struct {
		remote    bool
		status    int
		failure   error
		uncertain bool
	}{
		{false, 255, nil, false},
		{true, 255, nil, true},
		{true, 125, nil, false},
		{false, 0, lost, true},
		{true, 0, lost, true},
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
		uncertain, err := ApplyContainerResize(plan, executor)
		if uncertain != tc.uncertain || err == nil || (tc.failure != nil && !errors.Is(err, lost)) || (tc.failure == nil && err.Error() != "engine error") {
			t.Fatalf("%v: uncertain %v, err %v", tc, uncertain, err)
		}
	}
}
