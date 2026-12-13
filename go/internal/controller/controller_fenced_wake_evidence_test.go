package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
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
	return core.CommandOutput{}, fmt.Errorf("unexpected command %q", command.Purpose)
}

func TestFailedWakeStaleFencedExit(t *testing.T)    { testFailedWakeFencedExit(t, false) }
func TestFailedWakeMatchingFencedExit(t *testing.T) { testFailedWakeFencedExit(t, true) }

func testFailedWakeFencedExit(t *testing.T, matching bool) {
	t.Helper()
	if !subagentParkInChild(t) {
		return
	}
	installIsolatedWriter(t)
	root := t.TempDir()
	controller := wakingController(t, root, 0)
	owner, err := store.WorkerTestPermit(context.Background(), core.LatchRelaySession, "fenced wake evidence")
	requireNoError(t, err)
	defer owner.Release()
	ctx := owner.ScopeBlocking(context.Background())
	target := controller.State.Sessions.Index(core.LatchRelaySession).Target
	requireNoError(t, store.BeginSubagentUnpark(ctx, core.LatchRelaySession, &store.WorkerRestartIntent{OperationID: owner.OperationID(), Target: target}, nil, nil))
	launchID := "previous-launch"
	if matching {
		launchID = owner.OperationID()
	}
	data, err := json.Marshal(map[string]any{"launch_id": launchID, "reason": "startup failed", "harness_startup_failure": map[string]string{"message": "workspace disappeared", "kind": "working_directory_unavailable"}})
	requireNoError(t, err)
	requireNoError(t, os.WriteFile(filepath.Join(root, core.FencedWorkerExitFile), data, 0600))
	backend := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare}
	_ = controller.settleFailedUnpark(ctx, owner, core.LatchRelaySession, errors.New("connection failed"), &controller, nil, nil, workerlaunch.StagedWorkerProfile{}, fencedWakeExecutor{}, backend, root)
	state, known, err := store.LoadSessionState(core.LatchRelaySession)
	requireNoError(t, err)
	want := core.SessionStateParked
	if matching {
		want = core.SessionStateError
	}
	if !known || state != want {
		t.Fatalf("state = %v (known %v), want %v", state, known, want)
	}
}
