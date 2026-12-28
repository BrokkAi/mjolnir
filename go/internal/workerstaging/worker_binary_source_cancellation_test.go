package workerstaging

import (
	"errors"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

func TestPinnedFallbackResolutionCancelsCacheLockWait(t *testing.T) {
	const isolated = "MJ_TEST_CANCEL_FALLBACK_CACHE_LOCK_WAIT"
	if os.Getenv(isolated) == "" {
		targets.NewIsolatedTest(targets.TestName("worker::tests", t.Name())).Env(isolated, "1").IsolatedStore(t.TempDir()).Run(t)
		return
	}
	hold, err := pinnedCacheUseExclusive(core.CurrentDataLayout().PinnedWorkersDir())
	if err != nil || hold == nil {
		t.Fatalf("exclusive cache lock: %v", err)
	}
	defer hold.drop()

	localKey := WorkerBinarySourceKey{Arch: rustArch(), Requirement: WorkerBinaryRequirementLocalHost}
	portableKey := WorkerBinarySourceKey{Arch: "x86_64", Requirement: WorkerBinaryRequirementPortableLinux}
	entries := map[WorkerBinarySourceKey]WorkerBinarySourceResult{}
	for _, key := range []WorkerBinarySourceKey{localKey, portableKey} {
		entries[key] = WorkerBinarySourceResult{Error: "no worker source at startup"}
	}
	PinnedWorkerBinarySources.Set(&WorkerBinarySourceSnapshot{Entries: entries})

	callers := []struct {
		name string
		run  func(core.CommandExecutor) error
	}{
		{
			name: "WorkerBinaryFor",
			run: func(executor core.CommandExecutor) error {
				_, err := WorkerBinaryFor(&core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare}, executor)
				return err
			},
		},
		{
			name: "PreflightHostWorkerBinary",
			run: func(executor core.CommandExecutor) error {
				return PreflightHostWorkerBinary(core.TargetTemplateLocalBare{}, executor)
			},
		},
		{
			name: "WorkerSourceProblem",
			run: func(executor core.CommandExecutor) error {
				return workerSourceProblem(core.TargetTemplateLocalBare{}, executor)
			},
		},
		{
			name: "PrestageHostContainerWorker",
			run: func(executor core.CommandExecutor) error {
				return PrestageHostContainerWorker(executor, &core.SshTarget{Destination: "prestage.invalid"},
					targets.TargetPlatform{Os: targets.TargetOsLinux, Architecture: "x86_64"})
			},
		},
	}
	for _, caller := range callers {
		t.Run(caller.name, func(t *testing.T) {
			var cancelled atomic.Bool
			executor := &workerTestExecutor{
				cancelled: cancelled.Load,
				execute: func(*core.CommandSpec) (core.CommandOutput, error) {
					return core.CommandOutput{Status: 1}, nil
				},
			}
			t.Cleanup(func() { cancelled.Store(true) })
			done := make(chan error, 1)
			go func() { done <- caller.run(executor) }()
			select {
			case err := <-done:
				t.Fatalf("resolution did not wait for the cache lock: %v", err)
			case <-time.After(100 * time.Millisecond):
			}
			cancelled.Store(true)
			select {
			case err := <-done:
				if !errors.Is(err, core.ErrOperationCancelled) {
					t.Fatalf("cancellation error: %v", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("cancelled fallback resolution did not stop")
			}
		})
	}
}
