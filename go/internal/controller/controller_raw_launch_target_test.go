package controller

import (
	"os"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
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
