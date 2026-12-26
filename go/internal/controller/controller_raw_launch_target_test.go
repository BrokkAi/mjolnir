package controller

import (
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/launchfence"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

func TestWindowsRawLaunchCleanupUsesPublishedWorker(t *testing.T) {
	const isolated = "MJ_TEST_WINDOWS_RAW_CLEANUP"
	if os.Getenv(isolated) == "" {
		targets.NewIsolatedTest(targets.TestName("controller::tests", t.Name())).Env(isolated, "1").IsolatedStore(t.TempDir()).Run(t)
		return
	}
	digest := strings.Repeat("b", 64)
	workerstaging.PinnedWorkerBinarySources.Set(&workerstaging.WorkerBinarySourceSnapshot{Entries: map[workerstaging.WorkerBinarySourceKey]workerstaging.WorkerBinarySourceResult{
		{Arch: "x86_64", Requirement: workerstaging.WorkerBinaryRequirementWindows}: {Availability: workerstaging.WorkerBinaryAvailabilityRemote{URL: "http://127.0.0.1:1/forbidden", SHA256: digest}},
	}})
	session := store.CheckpointTestSession("session-test")
	session.TargetTemplateID = "winbox"
	session.Target = core.TargetLocatorSshBare{Host: "win.test", Workspace: `.local\share\hel\workspaces\session-test`}
	runtime := core.TargetRuntimeSettingsFromTemplate(windowsTargetConfig().Targets["winbox"])
	session.TargetRuntime = &runtime
	path := `C:\日本語\` + strings.Repeat(`directory\`, 30) + `repo`
	session.ProjectDirectory = &path
	controller := Controller{Config: windowsTargetConfig(), State: core.NewStateState()}
	calls := 0
	executor := &ctlTestExecutor{}
	executor.execute = func(command *core.CommandSpec) (core.CommandOutput, error) {
		calls++
		if command.Purpose == "detect target platform" {
			return core.CommandOutput{Stdout: []byte("AMD64\n")}, nil
		}
		line := strings.Join(command.Args, " ")
		for _, fragment := range []string{digest, "remove-raw-launch-record", path, session.ID} {
			if !strings.Contains(line, fragment) {
				t.Fatalf("command lacks %q: %s", fragment, line)
			}
		}
		if strings.Contains(strings.ToLower(line), "powershell") {
			t.Fatalf("PowerShell command: %s", line)
		}
		return core.CommandOutput{Stderr: []byte("hel-run-start\n\nhel-run-exit: 0\n")}, nil
	}
	if err := controller.removeRawLaunchRecord(&session, executor); err != nil {
		t.Fatal(err)
	}
	if calls != 2 {
		t.Fatalf("commands = %d", calls)
	}
}

// Hard-won: #2053: launch, stop and Destroy refused a checkout or worker path with `%`.
func TestWindowsLaunchControlAndDestroyKeepAPercentPath(t *testing.T) {
	const isolated = "MJ_TEST_WINDOWS_PERCENT_PATH"
	if os.Getenv(isolated) == "" {
		targets.NewIsolatedTest(targets.TestName("controller::tests", t.Name())).Env(isolated, "1").IsolatedStore(t.TempDir()).Run(t)
		return
	}
	digest := strings.Repeat("b", 64)
	workerstaging.PinnedWorkerBinarySources.Set(&workerstaging.WorkerBinarySourceSnapshot{Entries: map[workerstaging.WorkerBinarySourceKey]workerstaging.WorkerBinarySourceResult{
		{Arch: "x86_64", Requirement: workerstaging.WorkerBinaryRequirementWindows}: {Availability: workerstaging.WorkerBinaryAvailabilityRemote{SHA256: digest}},
	}})
	const id = "0123456789abcdef"
	const checkout = `C:\work\100% complete\%TEMP%`
	const root = checkout + `\` + id
	const hel = root + `\hel.exe`
	pinned := workerstaging.WindowsWorkerStoreRoot() + `\` + digest + `\hel.exe`
	locator := core.TargetsTargetLocator{
		Kind:      core.TargetsTargetLocatorSshBare,
		SSH:       &core.SshTarget{Destination: "win.test", Os: core.SshHostOsWindows},
		Workspace: root,
	}
	session := store.CheckpointTestSession(id)
	session.TargetTemplateID = "winbox"
	session.Target = core.TargetLocatorSshBare{Host: "win.test", Workspace: root}
	runtime := core.TargetRuntimeSettingsFromTemplate(windowsTargetConfig().Targets["winbox"])
	session.TargetRuntime = &runtime
	directory := checkout
	session.ProjectDirectory = &directory
	controller := Controller{Config: windowsTargetConfig(), State: core.NewStateState()}

	var ran [][]string
	executor := &ctlTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
		if command.Purpose == "detect target platform" {
			return core.CommandOutput{Stdout: []byte("AMD64\n")}, nil
		}
		if err := command.RefuseUnsupportedHost(core.SshHostOsWindows); err != nil {
			return core.CommandOutput{}, err
		}
		commands, err := core.FakeWindowsCommandLine(command.Args[len(command.Args)-1], map[string]string{"USERPROFILE": `C:\Users\dev`, "TEMP": "EXPANDED"})
		if err != nil {
			return core.CommandOutput{}, err
		}
		// The layout probe prints a line between the `cd` and where.exe.
		entered := len(commands) == 3 && slices.Equal(commands[1], []string{"echo", core.WindowsHomeEntered})
		if (len(commands) != 2 && !entered) || !slices.Equal(commands[0], []string{"cd", "/d", `C:\Users\dev`}) {
			t.Errorf("commands = %q", commands)
		}
		ran = append(ran, commands[len(commands)-1])
		return core.CommandOutput{Stdout: []byte("present\n"), Stderr: []byte("hel-run-start\n\nhel-run-exit: 0\n")}, nil
	}}
	control := func(script targets.ControlScript) func() error {
		return func() error {
			_, err := targets.RunControl(executor, workerstaging.ControlWorker{}, &locator, id, script.IntoLocatorCommand(core.SshTrafficClassControl, &locator, "control"))
			return err
		}
	}
	workerRoot, err := core.WorkerRoot(&locator, id)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range []struct {
		name string
		run  func() error
		want []string
	}{
		{"launch", func() error {
			_, err := targets.ExecuteChecked(executor, workerstaging.StartFencedWorkerCommand(&locator, root, root+`\boot.json`, "operation", 3))
			return err
		}, []string{hel, "worker", "launch", "--root", root, "--config", root + `\boot.json`, "--launch-id", "operation", "--launch-revision", "3"}},
		{"launch layout", func() error {
			_, err := launchfence.ReadLayout(executor, &locator, root)
			return err
		}, []string{"where.exe", "/Q", root + ":" + core.WorkerLaunchStateFile}},
		{"liveness", control(targets.WorkerDaemonLivenessScript(root)), []string{hel, "worker", "liveness", "--root", root}},
		{"holder", control(targets.WorkerDaemonHolderScript(root)), []string{hel, "worker", "holder", "--root", root}},
		{"stop", control(targets.StopWorkerDaemonScript(root)), []string{hel, "worker", "stop", "--root", root}},
		{"kill", control(targets.KillWorkerDaemonScript(root)), []string{hel, "worker", "stop", "--kill", "--root", root}},
		{"directory check", func() error {
			_, err := targets.OperationsFor(&locator, workerstaging.ControlWorker{}).WindowsDirectoryExists(executor, checkout)
			return err
		}, []string{pinned, "worker", "--hel-run", "windows-probe", "--root", checkout, "--mode", "directory"}},
		{"destroy", func() error {
			plan, err := targets.ClosePlan(&locator, id)
			if err != nil {
				return err
			}
			_, err = plan.Execute(executor, workerstaging.ControlWorker{})
			return err
		}, []string{pinned, "worker", "--hel-run", "windows-cleanup", "--root", workerRoot, "--stop", "--path", root, "--path", workerRoot}},
		{"launch record cleanup", func() error { return controller.removeRawLaunchRecord(&session, executor) },
			[]string{pinned, "worker", "--hel-run", "remove-raw-launch-record", "--checkout", checkout, "--session-id", id}},
	} {
		ran = nil
		if err := row.run(); err != nil {
			t.Errorf("%s: %v", row.name, err)
			continue
		}
		if len(ran) != 1 || len(ran[0]) < len(row.want) || !slices.Equal(ran[0][:len(row.want)], row.want) {
			t.Errorf("%s ran %q, want %q", row.name, ran, row.want)
		}
	}
}

func TestRawLaunchCleanupUsesRecordedHostAfterTemplateChanges(t *testing.T) {
	const isolated = "MJ_TEST_RAW_CLEANUP_RECORDED_HOST"
	if os.Getenv(isolated) == "" {
		targets.NewIsolatedTest(targets.TestName("controller::tests", t.Name())).Env(isolated, "1").IsolatedStore(t.TempDir()).Run(t)
		return
	}
	installIsolatedWriter(t)
	digest := strings.Repeat("b", 64)
	workerstaging.PinnedWorkerBinarySources.Set(&workerstaging.WorkerBinarySourceSnapshot{Entries: map[workerstaging.WorkerBinarySourceKey]workerstaging.WorkerBinarySourceResult{
		{Arch: "x86_64", Requirement: workerstaging.WorkerBinaryRequirementWindows}: {Availability: workerstaging.WorkerBinaryAvailabilityRemote{SHA256: digest}},
	}})
	for _, osType := range []core.SshHostOs{core.SshHostOsWindows, core.SshHostOsPosix} {
		for _, removed := range []bool{false, true} {
			name := string(osType)
			if removed {
				name += "-removed"
			} else {
				name += "-repointed"
			}
			t.Run(name, func(t *testing.T) {
				id := "recorded-" + name
				session := store.CheckpointTestSession(id)
				session.TargetTemplateID = "target"
				session.Target = core.TargetLocatorSshBare{Host: "original.test", Workspace: ".local/share/hel/workspaces/" + id}
				original := core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "original.test", Os: osType}, WorkspacePrefix: ".local/share/hel/workspaces"}
				runtime := core.TargetRuntimeSettingsFromTemplate(original)
				session.TargetRuntime = &runtime
				project := "/repo"
				if osType == core.SshHostOsWindows {
					project = `C:\repo`
				}
				session.ProjectDirectory = &project
				if err := store.SaveSession(&session); err != nil {
					t.Fatal(err)
				}
				config := windowsTargetConfig()
				if !removed {
					config.Targets["target"] = core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "other.test", Os: osType}, WorkspacePrefix: ".local/share/hel/workspaces"}
				}
				controller := Controller{Config: config, State: core.NewStateState()}
				commands := 0
				executor := &ctlTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
					commands++
					line := strings.Join(command.Args, " ")
					if !strings.Contains(line, "original.test") || strings.Contains(line, "other.test") {
						t.Fatalf("wrong host: %s", line)
					}
					if command.Purpose == "detect target platform" {
						return core.CommandOutput{Stdout: []byte("AMD64\n")}, nil
					}
					if osType == core.SshHostOsWindows {
						return core.CommandOutput{Stderr: []byte("hel-run-start\n\nhel-run-exit: 0\n")}, nil
					}
					return core.CommandOutput{}, nil
				}}
				if err := controller.removeRawLaunchRecord(&session, executor); err != nil {
					t.Fatal(err)
				}
				if commands == 0 {
					t.Fatal("cleanup never reached the recorded host")
				}
			})
		}
	}
}
