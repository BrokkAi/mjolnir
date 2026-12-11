package controller

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/workerlaunch"
)

type failedWakeEvidenceExecutor struct{ core.ProcessExecutor }

func (failedWakeEvidenceExecutor) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	switch command.Purpose {
	case "probe Mjolnir worker daemon liveness":
		return core.CommandOutput{Stdout: []byte("dead\n")}, nil
	case "detect target platform":
		return core.CommandOutput{}, errors.New("exit evidence unavailable")
	default:
		return core.CommandOutput{}, fmt.Errorf("unexpected command %q", command.Purpose)
	}
}

type failedWakePrepareExecutor struct {
	core.ProcessExecutor
	yielded, published, reacquired bool
}

func (e *failedWakePrepareExecutor) BeginResumableWork() error     { e.yielded = true; return nil }
func (e *failedWakePrepareExecutor) EndResumableWork(string) error { e.reacquired = true; return nil }
func (e *failedWakePrepareExecutor) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	if !e.yielded || e.reacquired {
		return core.CommandOutput{}, errors.New("preparation held admission")
	}
	switch command.Purpose {
	case "detect target platform":
		return core.CommandOutput{Stdout: []byte("AMD64\n")}, nil
	case "verify shared Mjolnir worker":
		return core.CommandOutput{Status: 1}, nil
	case "publish and link Mjolnir worker":
		e.published = true
		return core.CommandOutput{}, nil
	case "remove completed worker upload", "collect unused worker builds":
		return core.CommandOutput{}, nil
	default:
		return core.CommandOutput{}, fmt.Errorf("unexpected command %q", command.Purpose)
	}
}
func (e *failedWakePrepareExecutor) ExecuteWithStdinWithoutDeadline(_ *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	if !e.yielded || e.reacquired {
		return core.CommandOutput{}, errors.New("upload held admission")
	}
	_, err := io.Copy(io.Discard, input)
	return core.CommandOutput{}, err
}

func TestFailedWakeWindowsEvidencePreparesOutsideAdmission(t *testing.T) {
	source := filepath.Join(t.TempDir(), "worker")
	if err := os.WriteFile(source, []byte(core.WorkerBuildStamp()), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MJ_WORKER_BINARY", source)
	backend := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: &core.SshTarget{Destination: "windows", Os: core.SshHostOsWindows}}
	executor := &failedWakePrepareExecutor{}
	got, err := prepareFailedWakeWindowsEvidence(executor, backend, core.LatchRelaySession)
	if err != nil || got != source || !executor.yielded || !executor.published || !executor.reacquired {
		t.Fatalf("source=%q state=%+v err=%v", got, executor, err)
	}
}
func TestFailedUnparkWithUnreadableExitRollsBack(t *testing.T) {
	if !subagentParkInChild(t) {
		return
	}
	installIsolatedWriter(t)
	root := t.TempDir()
	controller := wakingController(t, root, 0)
	owner, err := store.WorkerTestPermit(context.Background(), core.LatchRelaySession, "failed wake evidence")
	requireNoError(t, err)
	if owner == nil {
		t.Fatal("no permit")
	}
	defer owner.Release()
	ctx := owner.ScopeBlocking(context.Background())
	target := controller.State.Sessions.Index(core.LatchRelaySession).Target
	requireNoError(t, store.BeginSubagentUnpark(ctx, core.LatchRelaySession, &store.WorkerRestartIntent{OperationID: owner.OperationID(), Target: target}, nil, nil))
	backend := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: &core.SshTarget{Destination: "windows", Os: core.SshHostOsWindows}}
	err = controller.settleFailedUnpark(ctx, owner, core.LatchRelaySession, errors.New("connection failed"), &controller, nil, nil, workerlaunch.StagedWorkerProfile{}, failedWakeEvidenceExecutor{}, backend, `worker`, "")
	if err == nil || strings.Contains(err.Error(), "unpark remains pending") {
		t.Fatalf("error=%v", err)
	}
	pending, err := store.LoadWorkerRestart(core.LatchRelaySession)
	requireNoError(t, err)
	if pending != nil {
		t.Fatal("unread exit evidence left the pending intent")
	}
	state, known, err := store.LoadSessionState(core.LatchRelaySession)
	requireNoError(t, err)
	if !known || state != core.SessionStateParked {
		t.Fatalf("state=%v known=%v", state, known)
	}
}

type truncatedWakeEvidenceExecutor struct{ core.ProcessExecutor }

func (truncatedWakeEvidenceExecutor) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	switch command.Purpose {
	case "probe Mjolnir worker daemon liveness":
		return core.CommandOutput{Stdout: []byte("dead\n")}, nil
	case "read the Mjolnir worker's exit record":
		return core.CommandOutput{Stdout: []byte(`{"reason":"truncated`)}, nil
	default:
		return core.CommandOutput{}, fmt.Errorf("unexpected command %q", command.Purpose)
	}
}

func TestFailedUnparkWithTruncatedExitRollsBack(t *testing.T) {
	if !subagentParkInChild(t) {
		return
	}
	installIsolatedWriter(t)
	controller := wakingController(t, t.TempDir(), 0)
	owner, err := store.WorkerTestPermit(context.Background(), core.LatchRelaySession, "truncated wake evidence")
	requireNoError(t, err)
	if owner == nil {
		t.Fatal("no permit")
	}
	defer owner.Release()
	ctx := owner.ScopeBlocking(context.Background())
	target := controller.State.Sessions.Index(core.LatchRelaySession).Target
	requireNoError(t, store.BeginSubagentUnpark(ctx, core.LatchRelaySession, &store.WorkerRestartIntent{OperationID: owner.OperationID(), Target: target}, nil, nil))
	backend := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare}
	err = controller.settleFailedUnpark(ctx, owner, core.LatchRelaySession, errors.New("connection failed"), &controller, nil, nil, workerlaunch.StagedWorkerProfile{}, truncatedWakeEvidenceExecutor{}, backend, "worker", "")
	if err == nil || strings.Contains(err.Error(), "unpark remains pending") {
		t.Fatalf("error=%v", err)
	}
	pending, err := store.LoadWorkerRestart(core.LatchRelaySession)
	requireNoError(t, err)
	if pending != nil {
		t.Fatal("truncated exit evidence left the pending intent")
	}
	state, known, err := store.LoadSessionState(core.LatchRelaySession)
	requireNoError(t, err)
	if !known || state != core.SessionStateParked {
		t.Fatalf("state=%v known=%v", state, known)
	}
}
