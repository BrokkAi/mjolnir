// Port of the tests in mj-targets/src/targets/container_upgrade.rs.

package targets

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// Runs the Linux container's tar/flock protocol on a real filesystem.
func TestControlStateArchiveStoresHardLinkBytesAndRestoreNeverWritesThroughLinks(t *testing.T) {
	skipUnlessLinux(t)
	directory := t.TempDir()
	root := filepath.Join(directory, "control")
	stage := filepath.Join(directory, "stage")
	if err := os.Mkdir(root, 0o755); err != nil {
		t.Fatal(err)
	}
	oldStore := filepath.Join(directory, "old-store")
	newStore := filepath.Join(directory, "new-store")
	old := strings.Repeat("o", 256*1024)
	replacement := strings.Repeat("n", 256*1024)
	writeFile(t, oldStore, old)
	writeFile(t, newStore, replacement)
	if err := os.Link(oldStore, filepath.Join(root, "hel")); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(oldStore, filepath.Join(root, "second-hel")); err != nil {
		t.Fatal(err)
	}
	plan := ContainerUpgradeTestPlan("55555555555555555555555555555555")
	plan.Locator = core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: root}
	plan.controlState = &controlState{Root: root, StagingDirectory: stage, Excludes: []string{}}
	if err := os.Chmod(root, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := plan.CaptureControlState(core.ProcessExecutor{}); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(root, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(root, "hel")); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(newStore, filepath.Join(root, "hel")); err != nil {
		t.Fatal(err)
	}
	if err := plan.RestoreControlState(core.ProcessExecutor{}); err != nil {
		t.Fatal(err)
	}
	if readFile(t, filepath.Join(root, "hel")) != old {
		t.Fatal("the restored worker does not hold the captured bytes")
	}
	if readFile(t, newStore) != replacement {
		t.Fatal("the restore wrote through a hard link")
	}
	if readFile(t, oldStore) != old {
		t.Fatal("the capture changed its source")
	}
	info, err := os.Stat(root)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o700 {
		t.Fatalf("%o", info.Mode().Perm())
	}
	first, err := os.Stat(filepath.Join(root, "hel"))
	if err != nil {
		t.Fatal(err)
	}
	second, err := os.Stat(filepath.Join(root, "second-hel"))
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(first, second) {
		t.Fatal("the restore split the hard links")
	}
}

// containerUpgradeResources removes the isolated test's containers and
// volumes when it ends.
type containerUpgradeResources struct {
	containers []string
	volumes    []string
}

func (r containerUpgradeResources) drop() {
	for _, group := range []struct {
		resource string
		names    []string
	}{{"container", r.containers}, {"volume", r.volumes}} {
		for _, name := range group.names {
			command := core.NewCommandSpec("podman", []string{group.resource, "rm", "--force", name})
			if _, err := (core.ProcessExecutor{}).ExecuteCleanup(&command); err != nil {
				slog.Warn("isolated container upgrade test cleanup failed", "error", err, "name", name)
			}
		}
	}
}

func failReplacementRun() *testExecutor {
	return &testExecutor{
		execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
			if command.Purpose == "start replacement on retained storage" {
				return core.CommandOutput{}, errors.New("injected engine failure after retaining the stopped source")
			}
			return core.ProcessExecutor{}.Execute(command)
		},
	}
}

func retainedInspectionExecutor(inspection string) *testExecutor {
	return &testExecutor{
		execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
			switch command.Purpose {
			case "inspect retained session container":
				return core.CommandOutput{Status: 0, Stdout: []byte(inspection), Stderr: []byte{}}, nil
			case "inspect selected upgrade image":
				return core.CommandOutput{Status: 0, Stdout: []byte("sha256:prepared\n"), Stderr: []byte{}}, nil
			default:
				return core.CommandOutput{}, fmt.Errorf("unexpected fixture command %s", command.Purpose)
			}
		},
	}
}

func retainedInspection(securityOpt []string) string {
	encoded, err := json.Marshal([]any{map[string]any{
		"Id":    "source-id",
		"Name":  "/container-name",
		"Image": "sha256:source-image",
		"Config": map[string]any{
			"Image": "example/image:old",
			"Labels": map[string]string{
				"dev.mj.managed": "true",
				"dev.mj.session": "session-fixture",
			},
			"User":       "",
			"Env":        []string{},
			"WorkingDir": "",
			"Cmd":        []string{"sh", "-c", KeepaliveScript},
			"Entrypoint": nil,
		},
		"HostConfig": map[string]any{
			"Memory":         0,
			"NanoCpus":       0,
			"PidsLimit":      nil,
			"NetworkMode":    "default",
			"Privileged":     false,
			"ReadonlyRootfs": false,
			"Devices":        nil,
			"PortBindings":   nil,
			"UsernsMode":     "",
			"SecurityOpt":    securityOpt,
			"CapAdd":         []string{"PERFMON"},
			"CapDrop":        []string{},
		},
		"Mounts": []any{map[string]any{
			"Type":        "bind",
			"Source":      "/tmp",
			"Destination": "/",
			"RW":          true,
			"Propagation": "rprivate",
			"Options":     []string{},
		}},
		"State": map[string]any{"Running": true},
	}})
	if err != nil {
		panic(err)
	}
	return string(encoded)
}

func inspectFixture(locator *core.TargetsTargetLocator, securityOpt []string) (RetainedContainer, error) {
	return InspectRetainedContainer(
		locator,
		"session-fixture",
		"example/image:new",
		"operation-fixture",
		"/workspace/session-fixture",
		"/var/lib/hel/workers/session-fixture",
		map[string]struct{}{},
		false,
		retainedInspectionExecutor(retainedInspection(securityOpt)),
	)
}

// Hard-won: #2555: Podman 4 writes the entrypoint as a string, so no container it made could be replaced.
//
// Podman 5 writes an entrypoint cleared with --entrypoint "" as [""] (#2561).
func TestRetainedInspectionReadsEachEnginesEntrypoint(t *testing.T) {
	shell := []string{"sh", "-c", KeepaliveScript}
	for _, testCase := range []struct {
		name, entrypoint string
		command          []string
		// refusal is part of the expected error, "" when the container is accepted.
		refusal string
	}{
		{"Podman 4 none", `""`, shell, ""},
		{"Podman 4 replacement", `"sh"`, shell[1:], ""},
		{"Podman 4 image entrypoint", `"/bin/echo"`, shell, "custom container entrypoint"},
		{"Podman 4 joined words", `"sh -c"`, shell[2:], "custom container entrypoint"},
		{"null", `null`, shell, ""},
		{"empty list", `[]`, shell, ""},
		{"Podman 5 cleared", `[""]`, shell, ""},
		{"list replacement", `["sh"]`, shell[1:], ""},
		{"list image entrypoint", `["/bin/echo"]`, shell, "custom container entrypoint"},
		// An engine skips only a lone empty word; it would run these as written.
		{"two empty words", `["", ""]`, shell, "custom container entrypoint"},
		{"empty word before sh", `["", "sh"]`, shell[1:], "custom container entrypoint"},
		{"blank word", `[" "]`, shell, "custom container entrypoint"},
	} {
		var inspection []map[string]any
		if err := json.Unmarshal([]byte(retainedInspection([]string{})), &inspection); err != nil {
			t.Fatal(err)
		}
		config := inspection[0]["Config"].(map[string]any)
		config["Entrypoint"], config["Cmd"] = json.RawMessage(testCase.entrypoint), testCase.command
		encoded, err := json.Marshal(inspection)
		if err != nil {
			t.Fatal(err)
		}
		_, err = InspectRetainedContainer(
			localPodmanLocator("container-name", core.TargetsPodmanWorkspaceLocator{}),
			"session-fixture",
			"example/image:new",
			"operation-fixture",
			"/workspace/session-fixture",
			"/var/lib/hel/workers/session-fixture",
			map[string]struct{}{},
			false,
			retainedInspectionExecutor(string(encoded)),
		)
		if testCase.refusal == "" && err != nil {
			t.Errorf("%s: %v", testCase.name, err)
		}
		if testCase.refusal != "" && (err == nil || !strings.Contains(err.Error(), testCase.refusal)) {
			t.Errorf("%s: %v, want %q", testCase.name, err, testCase.refusal)
		}
	}
}

func TestRetainedGpuOverridesRequireALabelAndOnlyAllowGpuDevices(t *testing.T) {
	for _, docker := range []bool{false, true} {
		locator := localPodmanLocator("container-name", core.TargetsPodmanWorkspaceLocator{})
		if docker {
			locator = &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalDocker, ContainerID: "container-name"}
		}
		var inspection []map[string]any
		if err := json.Unmarshal([]byte(retainedInspection([]string{})), &inspection); err != nil {
			t.Fatal(err)
		}
		inspection[0]["Config"].(map[string]any)["Labels"].(map[string]any)[containerGpusLabel] = "0,2"
		host := inspection[0]["HostConfig"].(map[string]any)
		host["ShmSize"] = 1073741824
		if docker {
			host["CapAdd"] = []any{}
			host["DeviceRequests"] = []any{map[string]any{
				"Driver": "nvidia", "Capabilities": []any{[]any{"gpu"}}, "Count": 0, "DeviceIDs": []any{"0", "2"},
			}}
		} else {
			host["Devices"] = []any{
				map[string]any{"PathOnHost": "/dev/nvidia0"}, "/dev/nvidiactl", "/dev/nvidia-uvm",
				"/dev/nvidia-modeset", "/dev/dri/card1", "/dev/dri/renderD128",
			}
			inspection[0]["Config"].(map[string]any)["CreateCommand"] = []any{
				"podman", "run", "--device", "nvidia.com/gpu=0", "--device=nvidia.com/gpu=2", "--", "image",
			}
		}
		inspect := func(value []map[string]any) (RetainedContainer, error) {
			encoded, err := json.Marshal(value)
			if err != nil {
				t.Fatal(err)
			}
			return InspectRetainedContainer(
				locator,
				"session-fixture",
				"example/image:new",
				"operation-fixture",
				"/workspace/session-fixture",
				"/var/lib/hel/workers/session-fixture",
				map[string]struct{}{},
				false,
				retainedInspectionExecutor(string(encoded)),
			)
		}
		clone := func() []map[string]any {
			encoded, err := json.Marshal(inspection)
			if err != nil {
				t.Fatal(err)
			}
			var copied []map[string]any
			if err := json.Unmarshal(encoded, &copied); err != nil {
				t.Fatal(err)
			}
			return copied
		}
		if !docker {
			wsl := clone()
			wsl[0]["Config"].(map[string]any)["Labels"].(map[string]any)[containerGpusLabel] = "all"
			wsl[0]["Config"].(map[string]any)["CreateCommand"] = []any{
				"podman", "run", "--device", "nvidia.com/gpu=all", "--", "image",
			}
			wsl[0]["HostConfig"].(map[string]any)["Devices"] = []any{map[string]any{"PathOnHost": "/dev/dxg"}}
			retained, err := inspect(wsl)
			if err != nil || retained.gpus == nil || !retained.gpus.All {
				t.Fatalf("WSL2 retained as %+v, %v", retained.gpus, err)
			}
		}
		retained, err := inspect(inspection)
		if err != nil {
			t.Fatal(err)
		}
		if retained.gpus == nil || retained.gpus.AsConfigValue() != "0,2" {
			t.Fatalf("docker=%t gpus %+v", docker, retained.gpus)
		}
		if retained.shmSize != 1073741824 {
			t.Fatalf("docker=%t shm size %d", docker, retained.shmSize)
		}
		inherited := clone()
		inherited[0]["Config"].(map[string]any)["Labels"].(map[string]any)[containerGpusLabel] = "all"
		inherited[0]["HostConfig"].(map[string]any)[map[bool]string{true: "DeviceRequests", false: "Devices"}[docker]] = []any{}
		if !docker {
			inherited[0]["Config"].(map[string]any)["CreateCommand"] = []any{"podman", "run", "--detach", "image"}
		}
		if retained, err := inspect(inherited); err != nil || retained.gpus != nil {
			t.Fatalf("docker=%t: an inherited label granted GPUs: %+v, %v", docker, retained.gpus, err)
		}
		if !docker {
			omittedNodes := clone()
			omittedNodes[0]["HostConfig"].(map[string]any)["Devices"] = []any{}
			retained, err := inspect(omittedNodes)
			if err != nil || retained.gpus == nil || retained.gpus.AsConfigValue() != "0,2" {
				t.Fatalf("a request recorded only in the create command was dropped: %+v, %v", retained.gpus, err)
			}
		}
		mismatch := clone()
		mismatch[0]["Config"].(map[string]any)["Labels"].(map[string]any)[containerGpusLabel] = "all"
		if _, err := inspect(mismatch); err == nil {
			t.Fatalf("docker=%t: a label that disagrees with the engine's GPUs was retained", docker)
		}
		if docker {
			all := clone()
			all[0]["Config"].(map[string]any)["Labels"].(map[string]any)[containerGpusLabel] = "all"
			all[0]["HostConfig"].(map[string]any)["DeviceRequests"] = []any{
				map[string]any{"Capabilities": []any{[]any{"gpu"}}, "Count": -1, "DeviceIDs": nil},
			}
			retained, err := inspect(all)
			if err != nil || retained.gpus == nil || !retained.gpus.All {
				t.Fatalf("all GPUs retained as %+v, %v", retained.gpus, err)
			}
		} else {
			for _, bad := range []string{"/dev/sda", "/dev/dri/card1/../sda", "/dev/dri/controlD64"} {
				invalid := clone()
				invalid[0]["HostConfig"].(map[string]any)["Devices"] = []any{bad}
				if _, err := inspect(invalid); err == nil {
					t.Fatalf("%s was retained", bad)
				}
			}
		}
		unlabeled := clone()
		delete(unlabeled[0]["Config"].(map[string]any)["Labels"].(map[string]any), containerGpusLabel)
		if _, err := inspect(unlabeled); err == nil {
			t.Fatalf("docker=%t: GPU devices without the label were retained", docker)
		}
		if docker {
			host["DeviceRequests"] = []any{map[string]any{"Capabilities": []any{[]any{"tpu"}}}}
		} else {
			host["Devices"] = []any{map[string]any{"PathOnHost": "/dev/sda"}}
		}
		if _, err := inspect(inspection); err == nil {
			t.Fatalf("docker=%t: a non-GPU device override was retained", docker)
		}
	}
}

func TestRetainedPodmanContainerMayCarryTheManagedSecurityOption(t *testing.T) {
	locator := localPodmanLocator("container-name", core.TargetsPodmanWorkspaceLocator{})
	retained, err := inspectFixture(locator, []string{"label=disable"})
	if err != nil {
		t.Fatal(err)
	}
	if retained.Name != "container-name" {
		t.Fatal(retained.Name)
	}
}

// Nothing runs in a stopped container, so its tools are unknown rather than
// missing. A parked session's upgrade checks them after it has woken.
func TestOnlyAParkedSessionsStoppedContainerDefersTheTarCheck(t *testing.T) {
	var inspection []map[string]any
	if err := json.Unmarshal([]byte(retainedInspection([]string{})), &inspection); err != nil {
		t.Fatal(err)
	}
	inspection[0]["Mounts"].([]any)[0].(map[string]any)["Destination"] = "/workspace"
	for _, test := range []struct{ running, parked, checks bool }{
		{running: false, parked: true, checks: false},
		{running: true, parked: true, checks: true},
		{running: false, parked: false, checks: true},
	} {
		inspection[0]["State"] = map[string]any{"Running": test.running}
		encoded, err := json.Marshal(inspection)
		if err != nil {
			t.Fatal(err)
		}
		fixture := retainedInspectionExecutor(string(encoded))
		checked := false
		executor := &testExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
			if command.Purpose == "verify control-state transfer support" {
				checked = true
				return core.CommandOutput{Status: 125}, nil
			}
			return fixture.Execute(command)
		}}
		_, err = InspectRetainedContainer(localPodmanLocator("container-name", core.TargetsPodmanWorkspaceLocator{}), "session-fixture", "example/image:new", "operation-fixture",
			"/workspace/session-fixture", "/var/lib/hel/workers/session-fixture", map[string]struct{}{}, test.parked, executor)
		if checked != test.checks || (err != nil) != test.checks {
			t.Errorf("%+v: checked %v, error %v", test, checked, err)
		}
	}
}

func TestUpgradeShedsEnvironmentTheSessionNowDeliversFromASecretReference(t *testing.T) {
	locator := localPodmanLocator("container-name", core.TargetsPodmanWorkspaceLocator{})
	var inspection []map[string]any
	if err := json.Unmarshal([]byte(retainedInspection([]string{})), &inspection); err != nil {
		t.Fatal(err)
	}
	inspection[0]["Config"].(map[string]any)["Env"] = []string{"API_KEY=sk-secret-value", "MODE=fast", "PATH=/usr/bin"}
	encoded, err := json.Marshal(inspection)
	if err != nil {
		t.Fatal(err)
	}
	retained, err := InspectRetainedContainer(
		locator,
		"session-fixture",
		"example/image:new",
		"operation-fixture",
		"/workspace/session-fixture",
		"/var/lib/hel/workers/session-fixture",
		map[string]struct{}{"API_KEY": {}},
		false,
		retainedInspectionExecutor(string(encoded)),
	)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"MODE=fast", "PATH=/usr/bin"}; !slices.Equal(retained.environment, want) {
		t.Fatalf("environment %q, want %q", retained.environment, want)
	}

	// A check in the new image finds commands as the replacement will, and
	// puts no other value of the session's environment on a command line.
	image := "sha256:target"
	retained.PreparedImage = &image
	var args []string
	if _, err := retained.RunInPreparedImage("true", &testExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
		args = command.Args
		return core.CommandOutput{}, nil
	}}); err != nil {
		t.Fatal(err)
	}
	if text := strings.Join(args, " "); !strings.Contains(text, "--env PATH=/usr/bin ") || strings.Contains(text, "MODE") {
		t.Fatalf("image check arguments %q", args)
	}
}

// The replacement gets the old container's PATH, even an empty one. Every check
// of the image must search that PATH and report it, or an image can pass and
// fail after the commit (#2511).
func TestImageChecksSearchTheReplacementsPath(t *testing.T) {
	custom, empty := "/old/bin", ""
	for _, retained := range []*string{nil, &empty, &custom} {
		plan := ContainerUpgradeTestPlan("018f9dd2-a3b4-7c8d-9000-0123456789ab")
		if retained != nil {
			plan.environment = []string{"PATH=" + *retained}
		}
		var args []string
		noShell := &testExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
			if command.Args[0] != "run" {
				return core.CommandOutput{}, nil
			}
			args = command.Args
			return core.CommandOutput{Status: 127, Stderr: []byte("executable file `sh` not found in $PATH")}, nil
		}}
		check := func(err error) {
			t.Helper()
			var missing *MissingImageCommands
			if !errors.As(err, &missing) || !reflect.DeepEqual(missing.SearchPath, retained) {
				t.Errorf("got %v, want a missing command searched in %v", err, retained)
			}
			sent := slices.IndexFunc(args, func(arg string) bool { return strings.HasPrefix(arg, "PATH=") })
			if (sent >= 0) != (retained != nil) || (retained != nil && args[sent] != "PATH="+*retained) {
				t.Errorf("image check arguments %q, want PATH %v", args, retained)
			}
		}
		check(plan.Prepare(false, noShell))
		_, err := plan.RunInPreparedImage("true", noShell)
		check(err)
		check(plan.MissingInPreparedImage(nil, "uname"))
	}

	// Output after the answer names no missing command.
	plan := ContainerUpgradeTestPlan("018f9dd2-a3b4-7c8d-9000-0123456789ab")
	if err := plan.Prepare(false, &testExecutor{execute: func(*core.CommandSpec) (core.CommandOutput, error) {
		return core.CommandOutput{Stdout: []byte("\nmkdir: created directory '/var/lib/hel'\n")}, nil
	}}); err != nil {
		t.Error(err)
	}
}

func TestRetainedContainerRejectsASecurityOptionTheReplacementWouldDrop(t *testing.T) {
	podman := localPodmanLocator("container-name", core.TargetsPodmanWorkspaceLocator{})
	_, err := inspectFixture(podman, []string{"seccomp=unconfined"})
	if err == nil || !strings.Contains(err.Error(), "storage-preserving upgrades do not support") {
		t.Fatalf("%v", err)
	}

	docker := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalDocker, ContainerID: "container-name"}
	_, err = inspectFixture(docker, []string{"label=disable"})
	if err == nil || !strings.Contains(err.Error(), "storage-preserving upgrades do not support") {
		t.Fatalf("%v", err)
	}
}

func TestReplacementDropsOnlyTheLimitsTheDestinationCannotEnforce(t *testing.T) {
	t.Setenv("MJ_DATA_DIR", t.TempDir())
	sessionID := "55555555555555555555555555555555"
	for _, testCase := range []struct {
		engine  string
		info    string
		dropped string
		kept    string
	}{
		{
			"podman",
			`{"cgroupVersion":"v2","cgroupControllers":["pids","cpu"]}`,
			"--memory",
			"--cpus",
		},
		{
			"docker",
			`{"ServerVersion":"27.5.1","OSType":"linux","SecurityOptions":["name=rootless"],"CgroupVersion":"2","CgroupDriver":"systemd","CpuCfsQuota":false,"MemoryLimit":true}`,
			"--cpus",
			"--memory",
		},
	} {
		plan := ContainerUpgradeTestPlan(sessionID)
		plan.SourceID = "source-id"
		plan.mounts = nil
		plan.memory = 8 * 1024 * 1024 * 1024
		plan.nanoCpus = 4_000_000_000
		if testCase.engine == "docker" {
			plan.Locator = core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalDocker, ContainerID: plan.Name}
		}
		var backup []map[string]any
		if err := json.Unmarshal([]byte(retainedInspection([]string{})), &backup); err != nil {
			t.Fatal(err)
		}
		backup[0]["Config"].(map[string]any)["Labels"].(map[string]any)["dev.mj.session"] = sessionID
		backup[0]["State"].(map[string]any)["Running"] = false
		encoded, err := json.Marshal(backup)
		if err != nil {
			t.Fatal(err)
		}
		failure := func(message string) core.CommandOutput {
			return core.CommandOutput{Status: 1, Stdout: []byte{}, Stderr: []byte(message)}
		}
		executor := newPodmanPreflightExecutor(
			failure("no such container"),
			podmanOutput(string(encoded)),
			podmanOutput(testCase.info),
			failure("fixture stops after capturing the run command"),
		)
		err = plan.Replace(sessionID, "test-instance", executor)
		if err == nil || !strings.Contains(err.Error(), "fixture stops") {
			t.Fatalf("%s: %v", testCase.engine, err)
		}
		commands := executor.seen
		if commands[2].Program != testCase.engine {
			t.Fatalf("%s: third command runs %s", testCase.engine, commands[2].Program)
		}
		if commands[2].Args[0] != "info" {
			t.Fatalf("%s: third command is %q", testCase.engine, commands[2].Args)
		}
		run := commands[3]
		if run.Args[0] != "run" {
			t.Fatalf("%s: fourth command is %q", testCase.engine, run.Args)
		}
		if slices.Contains(run.Args, testCase.dropped) {
			t.Fatalf("%s: %q keeps %s", testCase.engine, run.Args, testCase.dropped)
		}
		if !slices.Contains(run.Args, testCase.kept) {
			t.Fatalf("%s: %q lacks %s", testCase.engine, run.Args, testCase.kept)
		}
		if !slices.Contains(run.Args, "--pids-limit") {
			t.Fatalf("%s: %q lacks --pids-limit", testCase.engine, run.Args)
		}
	}
}

func mustInspect(t *testing.T, host *core.ImageHost, name string) *inspection {
	t.Helper()
	record, err := inspect(host, name, core.ProcessExecutor{})
	if err != nil {
		t.Fatal(err)
	}
	if record == nil {
		t.Fatalf("%s is missing", name)
	}
	return record
}

func mustChecked(t *testing.T, host *core.ImageHost, args ...string) core.CommandOutput {
	t.Helper()
	output, err := checked(host, args, core.ProcessExecutor{})
	if err != nil {
		t.Fatal(err)
	}
	return output
}

// Hard-won: #1326: automatic recreation deleted uncheckpointed workspace and cache storage.
func TestReplacementRecoveryReattachesTheSameStorageWithoutACheckpoint(t *testing.T) {
	skipUnlessIgnoredTestsRequested(t, "requires rootless Podman, cached 2.51.0/2.52.0 images, and MJ_INSTANCE=container-upgrade-regression")
	if instance, ok := core.InstanceName(); !ok || instance != "container-upgrade-regression" {
		t.Fatal(instance)
	}
	session, err := core.NewSessionID()
	if err != nil {
		t.Fatal(err)
	}
	name := mustResourceName(t, session)
	cache := name + "-test-cache"
	workspace := "/workspace/" + session
	largeEnvironment := make([]string, 0, 20)
	for index := range 20 {
		largeEnvironment = append(largeEnvironment, fmt.Sprintf("MJ_UPGRADE_ENV_%d=%s", index, strings.Repeat("e", 4096)))
	}
	template := containerTemplate("ghcr.io/brokkai/mjolnir/session-base:2.51.0", core.ImagePullPolicyNever,
		[]string{"--mount", fmt.Sprintf("type=volume,source=%s,target=/cache", cache)},
		core.TargetsPodmanWorkspaceStorage{Kind: core.TargetsPodmanWorkspaceStoragePodmanVolume})
	storage, err := core.PodmanWorkspaceLocatorNamed(&template, name)
	if err != nil {
		t.Fatal(err)
	}
	if storage.EffectiveKind() != core.TargetsPodmanWorkspaceLocatorVolume {
		t.Fatal("unreachable")
	}
	volume := storage.Name
	// Drop the containers before this retained host directory.
	directory := t.TempDir()
	resources := containerUpgradeResources{
		containers: []string{name, name + "-upgrade-test-operation"},
		volumes:    []string{cache, volume, ContainerTemporaryVolumeName(name)},
	}
	defer resources.drop()
	host := core.ImageHost{Kind: core.ImageHostLocalPodman}
	mustChecked(t, &host, "volume", "create", cache)
	for _, assignment := range largeEnvironment {
		template.ExtraRunArgs = append(template.ExtraRunArgs, "--env", assignment)
	}
	locator := localPodmanLocator(name, storage)
	root, err := core.WorkerRoot(locator, session)
	if err != nil {
		t.Fatal(err)
	}
	// A source can carry a value too long for env-file transport. Refuse it
	// before stopping anything, rather than discovering the limit on the far
	// side of replacement.
	unsupported := template
	unsupported.ExtraRunArgs = append(slices.Clone(template.ExtraRunArgs[:2]),
		"--env", "MJ_UPGRADE_TOO_LONG="+strings.Repeat("e", 70*1024))
	run, err := podmanContainerRun(&unsupported, name, session, "test-instance", nil, nil, workspace)
	if err != nil {
		t.Fatal(err)
	}
	started, err := core.ProcessExecutor{}.Execute(&run)
	if err != nil {
		t.Fatal(err)
	}
	if started.Status != 0 {
		t.Fatalf("%s", started.Stderr)
	}
	source := mustInspect(t, &host, name)
	if !slices.ContainsFunc(source.HostConfig.CapAdd, func(capability string) bool {
		return trimCapPrefixes(capability) == "PERFMON"
	}) {
		t.Fatalf("%q", source.HostConfig.CapAdd)
	}
	_, err = InspectRetainedContainer(locator, session, "ghcr.io/brokkai/mjolnir/session-base:2.52.0", "unsupported", workspace, root, map[string]struct{}{}, false, core.ProcessExecutor{})
	if err == nil || !strings.Contains(err.Error(), "oversized environment") {
		t.Fatalf("%v", err)
	}
	unchanged := mustInspect(t, &host, name)
	if unchanged.ID != source.ID || !unchanged.State.Running {
		t.Fatal("the refused source changed")
	}
	mustChecked(t, &host, "rm", "--force", name)
	start, err := podmanContainerRun(&template, name, session, "test-instance", nil, nil, workspace)
	if err != nil {
		t.Fatal(err)
	}
	started, err = core.ProcessExecutor{}.Execute(&start)
	if err != nil {
		t.Fatal(err)
	}
	if started.Status != 0 {
		t.Fatalf("%s", started.Stderr)
	}
	// Exercise the SSH-side env-file transport through the real engine, with
	// more than a pipe buffer so input/output ordering matters.
	transport := host.Command([]string{
		"podman", "run", "--rm", "--pull=never", "--env-file", "/dev/stdin", "--entrypoint", "sh", template.Image,
		"-c", "test \"${#MJ_UPGRADE_ENV_0}\" -eq 4096 && test \"${#MJ_UPGRADE_ENV_19}\" -eq 4096",
	}, "verify engine stdin environment transport").
		WithSensitiveStdin([]byte(strings.Join(largeEnvironment, "\n") + "\n"))
	output, err := core.ProcessExecutor{}.Execute(&transport)
	if err != nil {
		t.Fatal(err)
	}
	if output.Status != 0 {
		t.Fatalf("%s", output.Stderr)
	}
	script := fmt.Sprintf("set -eu; mkdir -p '%s/uncheckpointed-cache' '%s'; printf workspace >'%s/uncheckpointed-cache/marker'; printf cache >/cache/marker; printf journal >'%s/journal-marker'; printf manual >/manual-layer-marker",
		workspace, root, workspace, root)
	mustChecked(t, &host, "exec", name, "sh", "-c", script)
	plan, err := InspectRetainedContainer(locator, session, "ghcr.io/brokkai/mjolnir/session-base:2.52.0", "test-operation", workspace, root, map[string]struct{}{}, false, core.ProcessExecutor{})
	if err != nil {
		t.Fatal(err)
	}
	// Use the cached immutable target, keeping this isolated test offline.
	image := mustChecked(t, &host, "image", "inspect", "--format", "{{.Id}}", plan.TargetImage)
	prepared := strings.TrimSpace(string(image.Stdout))
	plan.PreparedImage = &prepared
	retained := slices.Clone(plan.mounts)
	if err := plan.CaptureControlState(core.ProcessExecutor{}); err != nil {
		t.Fatal(err)
	}
	if err := plan.Replace(session, "test-instance", failReplacementRun()); err == nil {
		t.Fatal("the injected engine failure was lost")
	}
	backup := mustInspect(t, &host, plan.BackupName)
	if backup.ID != plan.SourceID || backup.State.Running {
		t.Fatal("the source was not retained stopped")
	}
	// Simulate a daemon replacement after the engine failed. Recovery gets
	// only the serialized plan; no checkpoint exists anywhere in this test.
	encoded, err := json.Marshal(plan)
	if err != nil {
		t.Fatal(err)
	}
	var recovered RetainedContainer
	if err := json.Unmarshal(encoded, &recovered); err != nil {
		t.Fatal(err)
	}
	if err := recovered.Replace(session, "test-instance", core.ProcessExecutor{}); err != nil {
		t.Fatal(err)
	}
	if err := recovered.RestoreControlState(core.ProcessExecutor{}); err != nil {
		t.Fatal(err)
	}
	if err := recovered.Replace(session, "test-instance", core.ProcessExecutor{}); err != nil {
		t.Fatal(err)
	}
	upgraded := mustInspect(t, &host, name)
	if !reflect.DeepEqual(upgraded.HostConfig.CapAdd, source.HostConfig.CapAdd) {
		t.Fatalf("%q %q", upgraded.HostConfig.CapAdd, source.HostConfig.CapAdd)
	}
	replacement, err := InspectRetainedContainer(locator, session, plan.TargetImage, "observation", workspace, root, map[string]struct{}{}, false, core.ProcessExecutor{})
	if err != nil {
		t.Fatal(err)
	}
	if replacement.SourceID == plan.SourceID {
		t.Fatal("the replacement kept the source's identity")
	}
	if !reflect.DeepEqual(replacement.mounts, retained) {
		t.Fatalf("%v %v", replacement.mounts, retained)
	}
	script = fmt.Sprintf("set -eu; test \"$(cat '%s/uncheckpointed-cache/marker')\" = workspace; test \"$(cat /cache/marker)\" = cache; test \"$(cat '%s/journal-marker')\" = journal; test ! -e /manual-layer-marker; test \"${#MJ_UPGRADE_ENV_0}\" -eq 4096; test \"${#MJ_UPGRADE_ENV_19}\" -eq 4096",
		workspace, root)
	mustChecked(t, &host, "exec", name, "sh", "-c", script)
	if err := recovered.Finish(session, core.ProcessExecutor{}); err != nil {
		t.Fatal(err)
	}
	if err := recovered.Finish(session, core.ProcessExecutor{}); err != nil {
		t.Fatal(err)
	}
	if record, err := inspect(&host, plan.BackupName, core.ProcessExecutor{}); err != nil || record != nil {
		t.Fatalf("%v %v", record, err)
	}
	// A layout we cannot preserve must fail before any container mutation.
	if _, err := InspectRetainedContainer(locator, session, plan.TargetImage, "unsupported", "/layer-only-workspace", root, map[string]struct{}{}, false, core.ProcessExecutor{}); err == nil {
		t.Fatal("a layer-only workspace was accepted")
	}
	if record := mustInspect(t, &host, plan.Name); record.ID != replacement.SourceID {
		t.Fatal("the refused inspection changed the container")
	}

	// Docker-style workspaces can be ordinary recorded bind attachments.
	// Historical recovery must recognize their data instead of replaying
	// repository checkpoint contents over them, even without a Podman
	// workspace-volume locator.
	mustChecked(t, &host, "rm", "--force", plan.Name)
	writeFile(t, filepath.Join(directory, "uncheckpointed"), "retained attachment")
	legacy := localPodmanLocator(plan.Name, core.TargetsPodmanWorkspaceLocator{Kind: core.TargetsPodmanWorkspaceLocatorContainerLayer})
	mounts := []core.AdditionalMount{{Source: directory, Destination: workspace, Access: core.MountAccessRw}}
	restore, err := RecoverRemovedContainer(legacy, &template, session, "test-instance", mounts, workspace, false, core.ProcessExecutor{})
	if err != nil {
		t.Fatal(err)
	}
	if restore {
		t.Fatal("recovery asked to restore over a retained attachment")
	}
	mustChecked(t, &host, "exec", plan.Name, "test", "-f", workspace+"/uncheckpointed")
}

// trimCapPrefixes is Rust's `trim_start_matches("CAP_")`.
func trimCapPrefixes(capability string) string {
	for strings.HasPrefix(capability, "CAP_") {
		capability = capability[len("CAP_"):]
	}
	return capability
}

// Hard-won: #1898: a parked sub-agent's wake that starts the source by name just before it is renamed must not leave every retry of the upgrade refused.
func TestReplacementStopsASourceThatAWakeRestartedBeforeTheRename(t *testing.T) {
	// Podman reports a container that is stopping or paused as not running,
	// although it still has processes.
	for _, live := range []string{"running", "stopping", "paused"} {
		t.Run(live, func(t *testing.T) { replaceASourceThatIsLive(t, live) })
	}
}

func replaceASourceThatIsLive(t *testing.T, live string) {
	t.Setenv("MJ_DATA_DIR", t.TempDir())
	session := "0123456789abcdef0123456789abcdef"
	plan := ContainerUpgradeTestPlan(session)
	names := map[string]string{plan.Name: plan.SourceID}
	running := map[string]bool{plan.SourceID: true}
	engine := &testExecutor{}
	engine.execute = func(command *core.CommandSpec) (core.CommandOutput, error) {
		if command.Program != "podman" {
			return core.CommandOutput{}, nil
		}
		args := command.Args
		switch args[0] {
		case "container", "inspect":
			name := args[len(args)-1]
			id, found := names[name]
			if !found && name == plan.SourceID {
				id, found = name, true
			}
			if !found {
				return core.CommandOutput{Status: 1, Stderr: []byte("no such container")}, nil
			}
			status := "exited"
			if running[id] {
				status = live
			}
			body, err := json.Marshal([]any{map[string]any{
				"Id": id, "Name": name, "Image": "sha256:source",
				"Config": map[string]any{"Image": plan.CurrentImage, "User": "0:0", "WorkingDir": "", "Env": []string{},
					"Labels": map[string]string{core.ManagedLabel: "true", core.SessionLabel: session}},
				"HostConfig": map[string]any{"NetworkMode": "bridge"},
				"Mounts":     []any{},
				"State":      map[string]any{"Status": status, "Running": status == "running"},
			}})
			return core.CommandOutput{Stdout: body}, err
		case "kill":
			running[args[1]] = false
		case "rename":
			running[plan.SourceID] = true // the wake's start, just before the rename
			delete(names, plan.Name)
			names[args[2]] = plan.SourceID
		case "run":
			if running[plan.SourceID] {
				t.Error("the replacement started beside its running source")
			}
			names[plan.Name] = "replacement"
			running["replacement"] = true
		}
		return core.CommandOutput{}, nil
	}
	if err := plan.Replace(session, "test-instance", engine); err != nil {
		t.Fatal(err)
	}
	if !running["replacement"] {
		t.Fatal("the replacement did not start")
	}
}

// fakeVM is the one VM the fake engine runs.
type fakeVM struct {
	id              string
	running         bool
	labels          map[string]string
	staged          *string
	applied         bool
	hasPreviousRoot bool
	pinnedImage     *string
}

// fakeNitroEngine is the engine's rules for one VM, as the controller sees
// them: one VM owns the volumes, so the replacement is the same VM with
// another root disk and another id, and `start` is admitted only when no
// other VM of this session runs.
type fakeNitroEngine struct {
	testExecutor
	vm  fakeVM
	log []string
	// fail fails the next command whose verb starts with this text.
	fail string
}

func newFakeNitroEngine(t *testing.T, session string) *fakeNitroEngine {
	engine := &fakeNitroEngine{vm: fakeVM{
		id:      "source-id",
		running: true,
		labels: map[string]string{
			"dev.mj.managed": "true",
			"dev.mj.session": session,
		},
	}}
	engine.execute = func(command *core.CommandSpec) (core.CommandOutput, error) {
		return engine.run(t, command)
	}
	return engine
}

func (e *fakeNitroEngine) inspection() string {
	status := "exited"
	if e.vm.running {
		status = "running"
	}
	encoded, err := json.Marshal([]any{map[string]any{
		"Id":        e.vm.id,
		"Name":      "nitro-name",
		"Image":     "sha256:source-image",
		"ImageName": "example/image:old",
		"Config": map[string]any{
			"Image":      "example/image:old",
			"Labels":     e.vm.labels,
			"User":       "0:0",
			"Env":        []string{"HOME=/home/hel"},
			"WorkingDir": "",
			"Cmd":        []string{"sh", "-c", KeepaliveScript},
			"Entrypoint": []string{},
		},
		"HostConfig": map[string]any{"Memory": uint64(4294967296), "NanoCpus": uint64(2000000000), "NetworkMode": "nitro"},
		"Mounts": []any{
			map[string]any{"Type": "volume", "Name": "nitro-name-tmp", "Source": "/v/tmp", "Destination": "/tmp", "RW": true},
			map[string]any{"Type": "volume", "Name": "nitro-name-workspace", "Source": "/v/ws", "Destination": "/workspace/session-fixture", "RW": true},
		},
		"State": map[string]any{"Status": status, "Running": e.vm.running},
	}})
	if err != nil {
		panic(err)
	}
	return string(encoded)
}

func (e *fakeNitroEngine) run(t *testing.T, command *core.CommandSpec) (core.CommandOutput, error) {
	ok := func(stdout string) (core.CommandOutput, error) {
		return core.CommandOutput{Status: 0, Stdout: []byte(stdout), Stderr: []byte{}}, nil
	}
	// ssh sends the remote command as one quoted line.
	remote := ""
	if len(command.Args) != 0 {
		remote = command.Args[len(command.Args)-1]
	}
	if command.Purpose == "initialize session container home" {
		// HOME initialization is a shell transaction of engine execs, after
		// the replacement VM has started.
		if !strings.Contains(remote, core.EngineShellWords(core.MicrovmEngine)) {
			t.Errorf("HOME initialization does not go through the engine: %s", remote)
		}
		if !e.vm.running {
			t.Error("HOME initialization ran before the replacement VM started")
		}
		e.log = append(e.log, "exec initialize-home")
		return ok("")
	}
	position := strings.Index(remote, "mj-microvm")
	if position < 0 {
		return core.CommandOutput{}, fmt.Errorf("unexpected command that does not go through the engine: %s", remote)
	}
	var words []string
	for _, word := range strings.Fields(remote[position+len("mj-microvm"):]) {
		if word = strings.Trim(word, "'"); word != "" {
			words = append(words, word)
		}
	}
	verb := strings.Join(words, " ")
	if e.fail != "" && strings.HasPrefix(verb, e.fail) {
		e.fail = ""
		return core.CommandOutput{}, fmt.Errorf("injected failure of `%s`", verb)
	}
	e.log = append(e.log, verb)
	vm := &e.vm
	switch {
	case words[0] == "container" && words[1] == "inspect":
		return ok(e.inspection())
	case words[0] == "image":
		return ok("sha256:target-image\n")
	// Guest commands: the tar probe, capture and restore.
	case words[0] == "exec":
		return ok("--one-file-system --unlink-first --strip-components --no-recursion --occurrence")
	case words[0] == "container" && words[1] == "replace-root":
		operation := words[slices.Index(words, "--operation")+1]
		switch words[2] {
		case "stage":
			vm.staged = &operation
			pinned := words[len(words)-1]
			vm.pinnedImage = &pinned
		case "apply":
			if vm.running {
				t.Error("the engine refuses to swap a running VM")
			}
			if vm.staged == nil || *vm.staged != operation {
				t.Errorf("applied %s with %v staged", operation, vm.staged)
			}
			if !vm.applied {
				vm.applied = true
				vm.hasPreviousRoot = true
				vm.id = "replacement-id"
				vm.labels["dev.mj.container-upgrade"] = operation
			}
		case "release":
			vm.staged = nil
			vm.pinnedImage = nil
			vm.hasPreviousRoot = false
		default:
			return core.CommandOutput{}, fmt.Errorf("unexpected replace-root %s", words[2])
		}
		return ok("")
	case words[0] == "stop":
		vm.running = false
		return ok("")
	case words[0] == "start":
		vm.running = true
		return ok("")
	default:
		return core.CommandOutput{}, fmt.Errorf("unexpected engine verb %s", words[0])
	}
}

// No VM may run beside its replacement (two kernels on one ext4 volume), and
// a failure between any two engine calls must resume.
func TestNitroReplacementSwapsTheRootOfTheStoppedVMAndResumesAfterEachFailure(t *testing.T) {
	session := "session-fixture"
	locator := &core.TargetsTargetLocator{
		Kind:        core.TargetsTargetLocatorSshNitro,
		SSH:         &core.SshTarget{Destination: "host", SSHArgs: []string{}},
		ContainerID: "nitro-name",
	}
	for _, failing := range []string{"", "stop", "container replace-root apply", "start"} {
		engine := newFakeNitroEngine(t, session)
		plan, err := InspectRetainedContainer(locator, session, "example/image:new", "op1",
			"/workspace/session-fixture", "/var/lib/hel/workers/session-fixture", map[string]struct{}{}, false, engine)
		if err != nil {
			t.Fatal(err)
		}
		if plan.controlState == nil {
			t.Fatal("the worker root is on the replaced disk")
		}
		plan.ImagePinReserved = true
		if err := plan.Prepare(false, engine); err != nil {
			t.Fatal(err)
		}
		if engine.vm.pinnedImage == nil || *engine.vm.pinnedImage != "target-image" {
			t.Fatalf("%v", engine.vm.pinnedImage)
		}
		if current, err := plan.SourceIsCurrent(engine); err != nil || !current {
			t.Fatalf("%v %v", current, err)
		}
		engine.fail = failing
		if failing != "" {
			if err := plan.Replace(session, "test-instance", engine); err == nil {
				t.Fatalf("%q: the injected failure was lost", failing)
			}
		}
		if err := plan.Replace(session, "test-instance", engine); err != nil {
			t.Fatal(err)
		}
		if err := plan.Replace(session, "test-instance", engine); err != nil {
			t.Fatal(err)
		}
		verbs := slices.Clone(engine.log)
		applied := 0
		for _, verb := range verbs {
			if strings.HasPrefix(verb, "container replace-root apply") {
				applied++
			}
		}
		if applied < 1 || applied > 2 {
			t.Fatalf("%q: %q", failing, verbs)
		}
		// The source stops before the swap and the VM starts only after it.
		position := func(prefix string) int {
			for index := len(verbs) - 1; index >= 0; index-- {
				if strings.HasPrefix(verbs[index], prefix) {
					return index
				}
			}
			t.Fatalf("no %s in %q", prefix, verbs)
			return -1
		}
		if position("stop") >= position("container replace-root apply") {
			t.Fatalf("%q", verbs)
		}
		if position("container replace-root apply") >= position("start") {
			t.Fatalf("%q", verbs)
		}
		if !engine.vm.running {
			t.Fatal("the replacement VM is not running")
		}
		if current, err := plan.SourceIsCurrent(engine); err != nil || current {
			t.Fatalf("%v %v", current, err)
		}

		if failing == "" {
			err = plan.Release(session, engine)
		} else {
			err = plan.Finish(session, engine)
		}
		if err != nil {
			t.Fatal(err)
		}
		vm := engine.vm
		if vm.hasPreviousRoot || vm.pinnedImage != nil || vm.staged != nil {
			t.Fatalf("%+v", vm)
		}
		if vm.labels["dev.mj.container-upgrade"] != "op1" {
			t.Fatalf("%v", vm.labels)
		}
	}
}

func TestReleaseRetiresOnlyAnInstalledReplacementsBackup(t *testing.T) {
	const session = "session-1"
	for _, kind := range []core.TargetsTargetLocatorKind{core.TargetsTargetLocatorLocalPodman, core.TargetsTargetLocatorLocalDocker} {
		for _, installed := range []bool{false, true} {
			plan := ContainerUpgradeTestPlan(session)
			plan.Locator.Kind = kind
			plan.ImagePinReserved = true
			removed, untagged := false, false
			engine := &testExecutor{execute: func(cmd *core.CommandSpec) (core.CommandOutput, error) {
				args := cmd.Args
				switch args[0] {
				case "-c":
				case "container":
					id := plan.SourceID
					if args[2] == plan.Name && installed {
						id = "replacement"
					} else if args[2] == plan.Name || removed {
						return core.CommandOutput{Status: 1, Stderr: []byte("no such container")}, nil
					}
					return core.CommandOutput{Stdout: []byte(fmt.Sprintf(`[{"Id":%q,"Name":"fixture","Image":"sha256:image","Mounts":[],"HostConfig":{},"State":{"Status":"exited","Running":false},"Config":{"Image":"fixture","Labels":{"dev.mj.managed":"true","dev.mj.session":%q,"dev.mj.container-upgrade":%q}}}]`, id, session, plan.OperationID))}, nil
				case "rm":
					removed = slices.Equal(args, []string{"rm", plan.SourceID})
				case "image":
					if args[1] == "inspect" {
						return core.CommandOutput{Stdout: []byte(*plan.PreparedImage)}, nil
					}
					untagged = args[1] == "rm"
				case "untag":
					untagged = true
				default:
					t.Fatal(args)
				}
				return core.CommandOutput{}, nil
			}}
			if err := plan.Release(session, engine); err != nil {
				t.Fatal(err)
			}
			if removed != installed || !untagged {
				t.Errorf("%v installed=%v removed=%v untagged=%v", kind, installed, removed, untagged)
			}
		}
	}
	// A plan that never reserved its pin never reached the host, so ending it
	// must not wait on a host that may be unreachable.
	for _, kind := range []core.TargetsTargetLocatorKind{core.TargetsTargetLocatorLocalPodman, core.TargetsTargetLocatorLocalDocker, core.TargetsTargetLocatorSshNitro} {
		plan := ContainerUpgradeTestPlan(session)
		plan.Locator.Kind = kind
		plan.Locator.SSH = &core.SshTarget{Destination: "host", SSHArgs: []string{}}
		engine := &testExecutor{execute: func(cmd *core.CommandSpec) (core.CommandOutput, error) {
			t.Errorf("%v: an unreserved release ran %q", kind, cmd.Args)
			return core.CommandOutput{}, nil
		}}
		if err := plan.Release(session, engine); err != nil {
			t.Fatal(err)
		}
	}
}
