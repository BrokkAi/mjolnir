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
		targets.NewIsolatedTest(targets.TestName("controller::tests", t.Name())).Env(isolated, "1").IsolatedStore(t.TempDir()).Run()
		return
	}
	digest := strings.Repeat("b", 64)
	workerstaging.PinnedWorkerBinarySources.Set(&workerstaging.WorkerBinarySourceSnapshot{Entries: map[workerstaging.WorkerBinarySourceKey]workerstaging.WorkerBinarySourceResult{
		{Arch: "x86_64", Requirement: workerstaging.WorkerBinaryRequirementWindows}: {Availability: workerstaging.WorkerBinaryAvailabilityRemote{URL: "http://127.0.0.1:1/forbidden", SHA256: digest}},
	}})
	session := store.CheckpointTestSession("session-test")
	session.TargetTemplateID = "winbox"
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
		return core.CommandOutput{Stderr: []byte("hel-run-start\nhel-run-exit: 0\n")}, nil
	}
	if err := controller.removeRawLaunchRecord(&session, executor); err != nil {
		t.Fatal(err)
	}
	if calls != 2 {
		t.Fatalf("commands = %d", calls)
	}
}
