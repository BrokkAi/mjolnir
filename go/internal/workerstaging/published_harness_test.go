package workerstaging

import (
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
)

func TestPreparePublishedHarnessUsesBootInputs(t *testing.T) {
	locator := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare}
	var called bool
	executor := &workerTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
		called = true
		if args := strings.Join(command.Args, " "); !strings.Contains(args, "prepare-harness --config /root/worker-boot-a.json") {
			t.Fatalf("unexpected command arguments: %s", args)
		}
		return core.CommandOutput{}, nil
	}}
	record := worker.LaunchRecord{State: worker.LaunchPending, OperationID: "a", BootInputs: "/root/worker-boot-a.json"}
	if err := PreparePublishedManagedHarness(executor, &locator, "/root", record); err != nil || !called {
		t.Fatalf("prepare: called=%v err=%v", called, err)
	}
	called = false
	record.State = worker.LaunchRevoked
	if err := PreparePublishedManagedHarness(executor, &locator, "/root", record); err == nil || called {
		t.Fatalf("revoked launch: called=%v err=%v", called, err)
	}
}
