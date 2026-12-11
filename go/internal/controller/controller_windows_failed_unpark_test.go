package controller

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/workerlaunch"
)

type failedWakeReadOnlyExecutor struct {
	core.ProcessExecutor
	present   bool
	liveness  string
	reads     int
	platforms int
}

func (e *failedWakeReadOnlyExecutor) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	switch command.Purpose {
	case "probe Mjolnir worker daemon liveness":
		return core.CommandOutput{Stdout: []byte(e.liveness + "\n")}, nil
	case "detect target platform":
		e.platforms++
		return core.CommandOutput{Stdout: []byte("AMD64\n")}, nil
	case "":
		if !strings.Contains(strings.Join(command.Args, " "), "windows-probe") {
			return core.CommandOutput{}, fmt.Errorf("unexpected command: %v", command.Args)
		}
		e.reads++
		if !e.present {
			return core.CommandOutput{Status: 1, Stderr: []byte("missing build")}, nil
		}
		return core.CommandOutput{Stdout: []byte(`{"reason":"startup failed","harness_startup_failure":{"message":"workspace disappeared","kind":"working_directory_unavailable"}}`), Stderr: []byte("hel-run-start\nhel-run-exit: 0\n")}, nil
	default:
		return core.CommandOutput{}, fmt.Errorf("forbidden publication or store operation %q", command.Purpose)
	}
}

func TestFailedUnparkWindowsLiveOrUnknownSkipsEvidence(t *testing.T) {
	for _, liveness := range []string{"alive", "starting", "invalid"} {
		t.Run(liveness, func(t *testing.T) {
			backend := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: &core.SshTarget{Destination: "windows", Os: core.SshHostOsWindows}}
			executor := &failedWakeReadOnlyExecutor{liveness: liveness}
			controller := &Controller{}
			err := controller.settleFailedUnpark(context.Background(), nil, "session", errors.New("connection failed"), controller, nil, nil, workerlaunch.StagedWorkerProfile{}, executor, backend, "worker")
			if err == nil || executor.reads != 0 || executor.platforms != 0 {
				t.Fatalf("err=%v reads=%d platforms=%d", err, executor.reads, executor.platforms)
			}
		})
	}
}

func TestFailedUnparkWindowsEvidencePresent(t *testing.T) { failedUnparkWindowsEvidence(t, true) }
func TestFailedUnparkWindowsEvidenceAbsent(t *testing.T)  { failedUnparkWindowsEvidence(t, false) }

func failedUnparkWindowsEvidence(t *testing.T, present bool) {
	t.Helper()
	if !subagentParkInChild(t) {
		return
	}
	installIsolatedWriter(t)
	source := filepath.Join(t.TempDir(), "worker")
	if err := os.WriteFile(source, []byte(core.WorkerBuildStamp()), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MJ_WORKER_BINARY", source)
	controller := wakingController(t, t.TempDir(), 0)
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
	executor := &failedWakeReadOnlyExecutor{present: present, liveness: "dead"}
	err = controller.settleFailedUnpark(ctx, owner, core.LatchRelaySession, errors.New("connection failed"), &controller, nil, nil, workerlaunch.StagedWorkerProfile{}, executor, backend, "worker")
	if err == nil || executor.reads != 1 {
		t.Fatalf("error=%v reads=%d", err, executor.reads)
	}
	pending, err := store.LoadWorkerRestart(core.LatchRelaySession)
	requireNoError(t, err)
	if pending != nil {
		t.Fatal("failed wake intent remains")
	}
	state, known, err := store.LoadSessionState(core.LatchRelaySession)
	requireNoError(t, err)
	expected := core.SessionStateParked
	if present {
		expected = core.SessionStateError
	}
	if !known || state != expected {
		t.Fatalf("state=%v known=%v expected=%v", state, known, expected)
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
	err = controller.settleFailedUnpark(ctx, owner, core.LatchRelaySession, errors.New("connection failed"), &controller, nil, nil, workerlaunch.StagedWorkerProfile{}, truncatedWakeEvidenceExecutor{}, backend, "worker")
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
