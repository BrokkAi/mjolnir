package daemon

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

type pausedWindowsCleanupProbe struct {
	core.ProcessExecutor
	entered chan struct{}
	release chan struct{}
}

func (e *pausedWindowsCleanupProbe) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	if command.Purpose == "detect target platform" {
		return core.CommandOutput{Stdout: []byte("AMD64\n")}, nil
	}
	close(e.entered)
	<-e.release
	return core.CommandOutput{Stderr: []byte("hel-run-start\nhel-run-exit: 0\n")}, nil
}

func TestWindowsCleanupPreparationDoesNotHoldAdmission(t *testing.T) {
	const isolated = "MJ_TEST_CLEANUP_NO_ADMISSION"
	if os.Getenv(isolated) == "" {
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName("daemon::tests", t.Name())).Env(isolated, "1").IsolatedStore(t.TempDir()))
		return
	}
	workerstaging.PinnedWorkerBinarySources.Set(&workerstaging.WorkerBinarySourceSnapshot{Entries: map[workerstaging.WorkerBinarySourceKey]workerstaging.WorkerBinarySourceResult{
		{Arch: "x86_64", Requirement: workerstaging.WorkerBinaryRequirementWindows}: {Availability: workerstaging.WorkerBinaryAvailabilityRemote{URL: "http://127.0.0.1:1/forbidden", SHA256: strings.Repeat("a", 64)}},
	}})
	executor := &pausedWindowsCleanupProbe{entered: make(chan struct{}), release: make(chan struct{})}
	locator := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: &core.SshTarget{Destination: "test", Os: core.SshHostOsWindows}}
	done := make(chan error, 1)
	go func() {
		done <- prepareWindowsCleanupHostsUsing(context.Background(), []core.TargetsTargetLocator{locator}, executor)
	}()
	select {
	case <-executor.entered:
	case err := <-done:
		t.Fatalf("preparation ended before probing: %v", err)
	}
	labels := core.UpgradeGate().ActiveLabels()
	close(executor.release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if len(labels) != 0 {
		t.Fatalf("host preparation held upgrade admission: %v", labels)
	}
}
