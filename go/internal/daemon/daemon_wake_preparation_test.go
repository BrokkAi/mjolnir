package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

type wakePreparationExecutor struct {
	core.ProcessExecutor
	live    []string
	cleaned int
}

func (e *wakePreparationExecutor) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	switch command.Purpose {
	case "verify shared Mjolnir worker":
		return core.CommandOutput{Stderr: []byte("hel-run-start\n\nhel-run-exit: 0\n")}, nil
	case "link shared Mjolnir worker":
		data, ok := command.SensitiveStdin()
		if !ok {
			return core.CommandOutput{}, errors.New("missing staging registry")
		}
		if err := json.Unmarshal(data, &e.live); err != nil {
			return core.CommandOutput{}, err
		}
	case "discard private worker staging":
		e.cleaned++
	}
	return core.CommandOutput{}, nil
}
func (e *wakePreparationExecutor) ExecuteCleanup(command *core.CommandSpec) (core.CommandOutput, error) {
	return e.Execute(command)
}
func (e *wakePreparationExecutor) ExecuteCleanupWithTimeout(command *core.CommandSpec, _ time.Duration) (core.CommandOutput, error) {
	return e.Execute(command)
}
func (e *wakePreparationExecutor) ExecuteWithoutDeadline(command *core.CommandSpec) (core.CommandOutput, error) {
	return e.Execute(command)
}

func TestCancelledWakePreparationClosesCandidateAndReleasesStaging(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	const id = "0123456789abcdef0123456789abcdef"
	source := filepath.Join(t.TempDir(), "hel.exe")
	if err := os.WriteFile(source, []byte(core.WorkerBuildStamp()), 0600); err != nil {
		t.Fatal(err)
	}
	locator := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, Workspace: `workspaces\` + id, SSH: &core.SshTarget{Destination: "win.test", Os: core.SshHostOsWindows}}
	executor := &wakePreparationExecutor{}
	stage := func() *workerstaging.PreparedWorkerBinary {
		candidate, err := workerstaging.StageWorkerBinaryForUpgrade(executor, &locator, id, workerstaging.WorkerInstallHost{Path: source})
		if err != nil {
			t.Fatal(err)
		}
		return candidate
	}
	candidate := stage()
	first := candidate.Name()
	if !slices.Contains(executor.live, first) {
		t.Fatalf("candidate not registered: %v", executor.live)
	}
	gate := core.NewRecoveryGate()
	attempt, refusal := gate.TryStart(id, core.BackgroundWorkWorkerPreparation)
	if refusal != nil {
		t.Fatalf("preparation refused: %+v", refusal)
	}
	defer attempt.Release()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	owner, err := ownWakePreparation(ctx, attempt, &controller.PreparedWindowsWake{Backend: locator, Candidate: candidate}, nil, nil)
	if !errors.Is(err, context.Canceled) || owner != nil {
		t.Fatalf("cancelled handoff = %v, %v", owner, err)
	}
	if executor.cleaned != 1 {
		t.Fatalf("candidate cleanup calls = %d", executor.cleaned)
	}
	second := stage()
	defer second.Close()
	if slices.Contains(executor.live, first) || !slices.Contains(executor.live, second.Name()) {
		t.Fatalf("staging registrations after cancellation = %v", executor.live)
	}
}
