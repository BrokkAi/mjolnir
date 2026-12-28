package targets

import (
	"errors"
	"fmt"
	"slices"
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
				if _, retryErr := PreparePendingContainerResize(locator, "session-fixture", "source-id", size, executor); retryErr == nil || retryErr.Error() != err.Error() {
					t.Fatalf("expected same overflow refusal on retry, got %v", retryErr)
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
				if checked && tc.usage != "123" {
					t.Fatal("inspected after a successful sample command")
				}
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

func TestResizeCommandLosesContainer(t *testing.T) {
	locator := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalDocker, ContainerID: "container-name"}
	present := core.CommandOutput{Stdout: []byte(retainedInspection(nil))}
	missing := core.CommandOutput{Status: 1, Stderr: []byte("no such container")}
	prepare := &testExecutor{execute: func(cmd *core.CommandSpec) (core.CommandOutput, error) {
		if cmd.Args[0] == "info" {
			return core.CommandOutput{Stdout: []byte(`{"ServerVersion":"27","OSType":"linux"}`)}, nil
		}
		return present, nil
	}}
	plan, err := PrepareContainerResize(locator, "session-fixture", core.SessionResourceAllocationContainer{Cpus: 2, MemoryBytes: 4 << 30}, prepare)
	if err != nil {
		t.Fatal(err)
	}
	for _, command := range []struct {
		name string
		run  func(*ContainerResize, core.CommandExecutor) error
	}{
		{"exec", CheckContainerResizeMemory},
		{"update", ApplyContainerResize},
	} {
		for _, tc := range []struct {
			name       string
			commandErr error
			inspection core.CommandOutput
			inspectErr error
			want       error
		}{
			{"missing", nil, missing, nil, ErrRetainedContainerMissing},
			{"still present", nil, present, nil, nil},
			{"inspect failed", nil, missing, errors.New("transport failure"), nil},
			{"cancelled", core.ErrOperationCancelled, missing, nil, core.ErrOperationCancelled},
		} {
			t.Run(command.name+"/"+tc.name, func(t *testing.T) {
				ran, inspected := false, false
				executor := &testExecutor{execute: func(cmd *core.CommandSpec) (core.CommandOutput, error) {
					if !ran && cmd.Args[0] == command.name {
						ran = true
						return core.CommandOutput{Status: 1, Stderr: []byte("command failed")}, tc.commandErr
					}
					if !ran || inspected || !slices.Equal(cmd.Args, []string{"container", "inspect", "source-id"}) {
						t.Fatalf("unexpected inspection %v", cmd.Args)
					}
					inspected = true
					return tc.inspection, tc.inspectErr
				}}
				err := command.run(plan, executor)
				if !ran || inspected != (tc.commandErr == nil) {
					t.Errorf("ran %v, inspected after failure %v", ran, inspected)
				}
				if tc.want != nil {
					if !errors.Is(err, tc.want) {
						t.Fatalf("got %v, want %v", err, tc.want)
					}
				} else if err == nil || !strings.Contains(err.Error(), "command failed") {
					t.Fatalf("lost original command failure: %v", err)
				}
			})
		}
	}
}

func TestPendingResizeReplay(t *testing.T) {
	locator := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalDocker, ContainerID: "container-name"}
	const gib = 1 << 30
	size := core.SessionResourceAllocationContainer{Cpus: 2, MemoryBytes: gib}
	for _, tc := range []struct {
		name             string
		old, swap, after int64
	}{
		{"no previous limit", 0, 123, 2 * gib},
		{"disabled", 2 * gib, 2 * gib, gib},
		{"unset", 2 * gib, 0, 0},
		{"unlimited", 2 * gib, -1, -1},
		{"finite", 2 * gib, 5 * gib, 4 * gib},
	} {
		t.Run(tc.name, func(t *testing.T) {
			memory, swap := tc.old, tc.swap
			wantID := locator.ContainerID
			samples := 0
			executor := &testExecutor{execute: func(cmd *core.CommandSpec) (core.CommandOutput, error) {
				switch cmd.Args[0] {
				case "container":
					if cmd.Args[2] != wantID {
						t.Fatalf("expected inspection of %s, got %v", wantID, cmd.Args)
					}
					record := strings.Replace(retainedInspection(nil), `"Memory":0`, fmt.Sprintf(`"Memory":%d,"MemorySwap":%d`, memory, swap), 1)
					return core.CommandOutput{Stdout: []byte(record)}, nil
				case "info":
					return core.CommandOutput{Stdout: []byte(`{"ServerVersion":"27","OSType":"linux"}`)}, nil
				case "exec":
					samples++
					return core.CommandOutput{Stdout: []byte("123")}, nil
				}
				return core.CommandOutput{}, errors.New("unexpected command")
			}}
			first, err := PrepareContainerResize(locator, "session-fixture", size, executor)
			if err != nil {
				t.Fatal(err)
			}
			wantID = "source-id"
			for _, wantSamples := range []int{1, 0} {
				samples = 0
				retry, err := PreparePendingContainerResize(locator, "session-fixture", first.ContainerID(), size, executor)
				if err != nil {
					t.Fatal(err)
				}
				if !slices.Equal(first.update.Args, retry.update.Args) {
					t.Fatalf("changed update from %v to %v", first.update.Args, retry.update.Args)
				}
				if err := CheckContainerResizeMemory(retry, executor); err != nil || samples != wantSamples {
					t.Fatalf("got %d samples, want %d, err %v", samples, wantSamples, err)
				}
				memory, swap = gib, tc.after
			}
		})
	}
}

func TestPendingResizeRequiresOriginalContainer(t *testing.T) {
	locator := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalDocker, ContainerID: "container-name"}
	size := core.SessionResourceAllocationContainer{Cpus: 2, MemoryBytes: 1 << 30}
	for _, id := range []string{"", "replacement", "missing"} {
		executor := &testExecutor{execute: func(cmd *core.CommandSpec) (core.CommandOutput, error) {
			if id == "" || !slices.Equal(cmd.Args, []string{"container", "inspect", id}) {
				t.Fatalf("unexpected command %v", cmd)
			}
			if id == "missing" {
				return core.CommandOutput{Status: 1, Stderr: []byte("no such container")}, nil
			}
			return core.CommandOutput{Stdout: []byte(retainedInspection(nil))}, nil
		}}
		plan, err := PreparePendingContainerResize(locator, "session-fixture", id, size, executor)
		if plan != nil || err == nil || errors.Is(err, ErrRetainedContainerMissing) != (id == "missing") {
			t.Fatalf("id %q: plan %v, err %v", id, plan, err)
		}
	}
}
