package workerstaging

import (
	"os"
	"path/filepath"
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
	source := filepath.Join(t.TempDir(), "hel.exe")
	if err := os.WriteFile(source, []byte(core.WorkerBuildStamp()), 0600); err != nil {
		t.Fatal(err)
	}
	digest, err := core.WorkerExecutableDigest(source)
	if err != nil {
		t.Fatal(err)
	}
	PinnedWorkerBinarySources.Set(&WorkerBinarySourceSnapshot{Entries: map[WorkerBinarySourceKey]WorkerBinarySourceResult{{Arch: "x86_64", Requirement: WorkerBinaryRequirementWindows}: {Availability: WorkerBinaryAvailabilityLocal{Path: source}}}})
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
				args := strings.Join(command.Args, " ")
				if calls != 2 || !strings.Contains(args, digest) || !strings.Contains(args, "ensure") {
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
