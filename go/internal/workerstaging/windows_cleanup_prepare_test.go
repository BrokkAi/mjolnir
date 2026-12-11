package workerstaging

import (
	"os"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

func TestWindowsCleanupPreparationDoesNotPublishWithoutConfirmedMiss(t *testing.T) {
	const isolated = "MJ_TEST_WINDOWS_CLEANUP_PREPARATION"
	if os.Getenv(isolated) == "" {
		targets.NewIsolatedTest(targets.TestName("worker::tests", t.Name())).Env(isolated, "1").IsolatedStore(t.TempDir()).Run()
		return
	}
	digest := strings.Repeat("a", 64)
	PinnedWorkerBinarySources.Set(&WorkerBinarySourceSnapshot{Entries: map[WorkerBinarySourceKey]WorkerBinarySourceResult{{Arch: "x86_64", Requirement: WorkerBinaryRequirementWindows}: {Availability: WorkerBinaryAvailabilityRemote{URL: "http://127.0.0.1:1/forbidden", SHA256: digest}}}})
	locator := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: &core.SshTarget{Destination: "test", Os: core.SshHostOsWindows}}
	for _, tc := range []struct {
		name    string
		output  core.CommandOutput
		wantErr bool
	}{
		{name: "present", output: core.CommandOutput{Stderr: []byte("hel-run-start\nhel-run-exit: 0\n")}},
		{name: "started then stopped", output: core.CommandOutput{Status: 1, Stderr: []byte("hel-run-start\n")}, wantErr: true},
		{name: "transport failure", output: core.CommandOutput{Status: 255}, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			executor := &workerTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
				calls++
				if command.Purpose == "detect target platform" {
					return core.CommandOutput{Stdout: []byte("AMD64\n")}, nil
				}
				if calls != 2 || !strings.Contains(strings.Join(command.Args, " "), digest) {
					t.Fatalf("unexpected command: %v", command.Args)
				}
				return tc.output, nil
			}}
			err := PrepareWindowsCleanupWorker(executor, locator)
			if (err != nil) != tc.wantErr || calls != 2 {
				t.Fatalf("err=%v calls=%d", err, calls)
			}
		})
	}
}
