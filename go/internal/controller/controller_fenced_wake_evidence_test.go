package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
	"github.com/BrokkAi/mjolnir/go/internal/workerlaunch"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

func TestWakeExitMatchesLaunch(t *testing.T) {
	var exit workerstaging.WorkerExitRecord
	if err := json.Unmarshal([]byte(`{"launch_id":"old","reason":"no space left on device"}`), &exit); err != nil {
		t.Fatal(err)
	}
	if wakeExitMatchesLaunch(&exit, "new") || wakeExitMatchesLaunch(&exit, "") {
		t.Fatal("accepted stale evidence")
	}
	if !wakeExitMatchesLaunch(&exit, "old") {
		t.Fatal("ignored matching evidence")
	}
}

type fencedWakeExecutor struct{ core.ProcessExecutor }

func (fencedWakeExecutor) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	if command.Purpose == "probe Mjolnir worker daemon liveness" {
		return core.CommandOutput{Stdout: []byte("dead\n")}, nil
	}
	if command.Purpose == "inspect worker command receipts" {
		return core.CommandOutput{Stdout: []byte(`{"handled_commands":{"parked-move:missing-directory-move":false,"parked-move-started:missing-directory-move":false}}`)}, nil
	}
	return core.CommandOutput{}, fmt.Errorf("unexpected command %q", command.Purpose)
}

func TestFailedWakeStaleFencedExit(t *testing.T)    { testFailedWakeFencedExit(t, false, false) }
func TestFailedWakeMatchingFencedExit(t *testing.T) { testFailedWakeFencedExit(t, true, false) }

// Hard-won: #1898: a Move that found the working directory gone left the child in Error on the destination profile.
func TestParkedMoveWithoutItsWorkingDirectoryReturnsToTheSource(t *testing.T) {
	testFailedWakeFencedExit(t, true, true)
}

func testFailedWakeFencedExit(t *testing.T, matching, moving bool) {
	t.Helper()
	if !subagentParkInChild(t) {
		return
	}
	installIsolatedWriter(t)
	t.Setenv(subagentParkPlacementKey, string(parkOnLocalBare))
	root := t.TempDir()
	controller := wakingController(t, root, 0)
	backend, workerRoot, err := controller.workerPlacement(context.Background(), core.LatchRelaySession)
	requireNoError(t, err)
	owner, err := store.WorkerTestPermit(context.Background(), core.LatchRelaySession, "fenced wake evidence")
	requireNoError(t, err)
	defer owner.Release()
	ctx := owner.ScopeBlocking(context.Background())
	source := *controller.State.Sessions.Index(core.LatchRelaySession)
	target := source.Target
	var move *struct {
		V0 *core.SessionRecord
		V1 core.ParkedMoveLaunch
	}
	var destination *core.SessionRecord
	if moving {
		moved := source
		moved.LastProfile = "destination"
		destination = &moved
		move = &struct {
			V0 *core.SessionRecord
			V1 core.ParkedMoveLaunch
		}{V0: destination, V1: core.ParkedMoveLaunch{OperationID: "missing-directory-move"}}
	}
	requireNoError(t, store.BeginSubagentUnpark(ctx, core.LatchRelaySession, &store.WorkerRestartIntent{OperationID: owner.OperationID(), Target: target}, destination, nil))
	launchID := "previous-launch"
	if matching {
		launchID = owner.OperationID()
	}
	data, err := json.Marshal(map[string]any{"launch_id": launchID, "reason": "startup failed", "harness_startup_failure": map[string]string{"message": "workspace disappeared", "kind": "working_directory_unavailable"}})
	requireNoError(t, err)
	requireNoError(t, os.WriteFile(filepath.Join(workerRoot, core.FencedWorkerExitFile), data, 0600))
	executor := newFenceFixtureExecutor(t, fencedWakeExecutor{})
	pending := worker.LaunchRecord{Revision: 1, OperationID: owner.OperationID(), State: worker.LaunchPending}
	stateBytes, err := json.Marshal(pending)
	requireNoError(t, err)
	requireNoError(t, os.WriteFile(filepath.Join(workerRoot, core.WorkerLaunchStateFile), stateBytes, 0600))
	executor.fence.launch.With(func(record *worker.LaunchRecord) { *record = pending })
	settled := controller.settleFailedUnpark(ctx, owner, core.LatchRelaySession, errors.New("connection failed"), &controller, &source, move, workerlaunch.StagedWorkerProfile{}, executor, &backend, workerRoot)
	state, known, err := store.LoadSessionState(core.LatchRelaySession)
	requireNoError(t, err)
	want := core.SessionStateParked
	if matching && !moving {
		want = core.SessionStateError
	}
	if matching && (settled == nil || !strings.Contains(settled.Error(), "workspace disappeared")) {
		t.Fatalf("settle error = %v, want the missing directory", settled)
	}
	if !known || state != want {
		t.Fatalf("state = %v (known %v), want %v", state, known, want)
	}
	record, err := store.LoadSessionRecord(core.LatchRelaySession)
	requireNoError(t, err)
	if record.LastProfile != source.LastProfile {
		t.Fatalf("last_profile = %q, want the source's %q", record.LastProfile, source.LastProfile)
	}
	executor.fence.launch.With(func(record *worker.LaunchRecord) {
		if record.State != worker.LaunchRevoked {
			t.Fatalf("launch state = %q, want revoked", record.State)
		}
	})
}

func TestFailedWakeAcceptedHeldRemainsRunning(t *testing.T) {
	if !subagentParkInChild(t) {
		return
	}
	installIsolatedWriter(t)
	t.Setenv(subagentParkPlacementKey, string(parkOnLocalBare))
	controller := wakingController(t, t.TempDir(), 0)
	backend, root, err := controller.workerPlacement(context.Background(), core.LatchRelaySession)
	requireNoError(t, err)
	owner, err := store.WorkerTestPermit(context.Background(), core.LatchRelaySession, "held wake")
	requireNoError(t, err)
	defer owner.Release()
	ctx := owner.ScopeBlocking(context.Background())
	target := controller.State.Sessions.Index(core.LatchRelaySession).Target
	requireNoError(t, store.BeginSubagentUnpark(ctx, core.LatchRelaySession, &store.WorkerRestartIntent{OperationID: owner.OperationID(), Target: target}, nil, nil))
	executor := newFenceFixtureExecutor(t, fencedWakeExecutor{})
	executor.occupied = true
	accepted := worker.LaunchRecord{Revision: 1, OperationID: owner.OperationID(), State: worker.LaunchAccepted}
	stateBytes, err := json.Marshal(accepted)
	requireNoError(t, err)
	requireNoError(t, os.WriteFile(filepath.Join(root, core.WorkerLaunchStateFile), stateBytes, 0600))
	executor.fence.launch.With(func(record *worker.LaunchRecord) { *record = accepted })
	_ = controller.settleFailedUnpark(ctx, owner, core.LatchRelaySession, errors.New("connection failed"), &controller, nil, nil, workerlaunch.StagedWorkerProfile{}, executor, &backend, root)
	state, known, err := store.LoadSessionState(core.LatchRelaySession)
	requireNoError(t, err)
	if !known || state != core.SessionStateRunning {
		t.Fatalf("state = %v (known %v), want running", state, known)
	}
}

// A fenced worker that died before writing an exit leaves the reserved
// padded `null` placeholder. That is "no exit record": the local wake
// path must not error on it or log at WARN.
func TestFailedWakeFencedExitPlaceholderNull(t *testing.T) {
	if !subagentParkInChild(t) {
		return
	}
	installIsolatedWriter(t)
	t.Setenv(subagentParkPlacementKey, string(parkOnLocalBare))
	controller := wakingController(t, t.TempDir(), 0)
	backend, workerRoot, err := controller.workerPlacement(context.Background(), core.LatchRelaySession)
	requireNoError(t, err)
	owner, err := store.WorkerTestPermit(context.Background(), core.LatchRelaySession, "fenced wake placeholder")
	requireNoError(t, err)
	defer owner.Release()
	ctx := owner.ScopeBlocking(context.Background())
	target := controller.State.Sessions.Index(core.LatchRelaySession).Target
	requireNoError(t, store.BeginSubagentUnpark(ctx, core.LatchRelaySession, &store.WorkerRestartIntent{OperationID: owner.OperationID(), Target: target}, nil, nil))
	placeholder := append([]byte("null"), bytes.Repeat([]byte{' '}, worker.ReservedExitRecordBytes-len("null"))...)
	placeholder[worker.ReservedExitRecordBytes-1] = '\n'
	requireNoError(t, os.WriteFile(filepath.Join(workerRoot, core.FencedWorkerExitFile), placeholder, 0600))
	executor := newFenceFixtureExecutor(t, fencedWakeExecutor{})
	pending := worker.LaunchRecord{Revision: 1, OperationID: owner.OperationID(), State: worker.LaunchPending}
	stateBytes, err := json.Marshal(pending)
	requireNoError(t, err)
	requireNoError(t, os.WriteFile(filepath.Join(workerRoot, core.WorkerLaunchStateFile), stateBytes, 0600))
	executor.fence.launch.With(func(record *worker.LaunchRecord) { *record = pending })
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	err = controller.settleFailedUnpark(ctx, owner, core.LatchRelaySession, errors.New("connection failed"), &controller, nil, nil, workerlaunch.StagedWorkerProfile{}, executor, &backend, workerRoot)
	slog.SetDefault(previous)
	if err == nil || err.Error() != "connection failed" {
		t.Fatalf("settle error = %v, want the observed failure", err)
	}
	if strings.Contains(logs.String(), "level=WARN") {
		t.Fatalf("placeholder exit record logged at WARN: %s", logs.String())
	}
	state, known, err := store.LoadSessionState(core.LatchRelaySession)
	requireNoError(t, err)
	if !known || state != core.SessionStateParked {
		t.Fatalf("state = %v (known %v), want parked (no exit record)", state, known)
	}
}

func TestFailedWakeLegacyExit(t *testing.T) {
	if !subagentParkInChild(t) {
		return
	}
	installIsolatedWriter(t)
	t.Setenv(subagentParkPlacementKey, string(parkOnLocalBare))
	controller := wakingController(t, t.TempDir(), 0)
	backend, root, err := controller.workerPlacement(context.Background(), core.LatchRelaySession)
	requireNoError(t, err)
	owner, err := store.WorkerTestPermit(context.Background(), core.LatchRelaySession, "legacy wake evidence")
	requireNoError(t, err)
	defer owner.Release()
	ctx := owner.ScopeBlocking(context.Background())
	target := controller.State.Sessions.Index(core.LatchRelaySession).Target
	requireNoError(t, store.BeginSubagentUnpark(ctx, core.LatchRelaySession, &store.WorkerRestartIntent{OperationID: owner.OperationID(), Target: target}, nil, nil))
	data := []byte(`{"reason":"startup failed","harness_startup_failure":{"message":"workspace disappeared","kind":"working_directory_unavailable"}}`)
	requireNoError(t, os.WriteFile(filepath.Join(root, core.WorkerExitFile), data, 0600))
	executor := newFenceFixtureExecutor(t, fencedWakeExecutor{})
	_ = controller.settleFailedUnpark(ctx, owner, core.LatchRelaySession, errors.New("connection failed"), &controller, nil, nil, workerlaunch.StagedWorkerProfile{}, executor, &backend, root)
	state, known, err := store.LoadSessionState(core.LatchRelaySession)
	requireNoError(t, err)
	if !known || state != core.SessionStateError {
		t.Fatalf("state = %v (known %v), want error", state, known)
	}
}
