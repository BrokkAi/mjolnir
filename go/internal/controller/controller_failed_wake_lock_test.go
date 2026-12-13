package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
	"github.com/BrokkAi/mjolnir/go/internal/workerlaunch"
)

type realWakeFenceExecutor struct {
	fencedWakeExecutor
	root string
}

func (e realWakeFenceExecutor) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	if slices.Contains(command.Args, "read-launch") {
		record, err := worker.ReadLaunchRecord(e.root)
		if err != nil {
			return core.CommandOutput{}, err
		}
		data, err := json.Marshal(record)
		return core.CommandOutput{Stdout: data}, err
	}
	if slices.Contains(command.Args, "revoke-launch") {
		arg := func(name string) string {
			i := slices.Index(command.Args, name)
			if i < 0 || i+1 >= len(command.Args) {
				return ""
			}
			return command.Args[i+1]
		}
		revision, err := strconv.ParseUint(arg("--expected-revision"), 10, 64)
		if err != nil {
			return core.CommandOutput{}, err
		}
		result, err := worker.RevokeLaunch(e.root, revision, worker.LaunchState(arg("--expected-state")), arg("--operation-id"))
		return core.CommandOutput{Stdout: []byte(result)}, err
	}
	return e.fencedWakeExecutor.Execute(command)
}

func TestFailedWakeRealFenceRevokes(t *testing.T) { testFailedWakeRealFence(t, false) }
func TestFailedWakeRealFenceHeld(t *testing.T)    { testFailedWakeRealFence(t, true) }

func testFailedWakeRealFence(t *testing.T, held bool) {
	if !subagentParkInChild(t) {
		return
	}
	{
		installIsolatedWriter(t)
		t.Setenv(subagentParkPlacementKey, string(parkOnLocalBare))
		controller := wakingController(t, t.TempDir(), 0)
		backend, root, err := controller.workerPlacement(context.Background(), core.LatchRelaySession)
		requireNoError(t, err)
		owner, err := store.WorkerTestPermit(context.Background(), core.LatchRelaySession, "real wake fence")
		requireNoError(t, err)
		defer owner.Release()
		ctx := owner.ScopeBlocking(context.Background())
		target := controller.State.Sessions.Index(core.LatchRelaySession).Target
		requireNoError(t, store.BeginSubagentUnpark(ctx, core.LatchRelaySession, &store.WorkerRestartIntent{OperationID: owner.OperationID(), Target: target}, nil, nil))
		settings := []byte(`{"session_id":"test","harness":"codex","bridge_command":"codex-acp","bridge_args":[],"environment":{},"cwd":"/workspace","execution_policy":"configured_approvals"}`)
		digest := sha256.Sum256(settings)
		result, err := worker.PublishSettingsLaunch(root, 0, "", owner.OperationID(), "test-build", settings, hex.EncodeToString(digest[:]))
		requireNoError(t, err)
		if result != worker.LaunchPublished {
			t.Fatalf("publish = %s", result)
		}
		record, err := worker.ReadLaunchRecord(root)
		requireNoError(t, err)
		var holder *worker.WorkerRootOwner
		if held {
			holder, err = worker.WorkerRootOwnerAcquire(root)
			requireNoError(t, err)
			result, err = holder.AcceptLaunch(record.Revision, record.OperationID, record.BuildID, record.BootInputs)
			requireNoError(t, err)
			if result != worker.LaunchDidAccept {
				t.Fatalf("accept = %s", result)
			}
			defer holder.Release()
		}
		_ = controller.settleFailedUnpark(ctx, owner, core.LatchRelaySession, errors.New("connection failed"), &controller, nil, nil, workerlaunch.StagedWorkerProfile{}, realWakeFenceExecutor{root: root}, &backend, root)
		state, known, err := store.LoadSessionState(core.LatchRelaySession)
		requireNoError(t, err)
		expected := core.SessionStateParked
		if held {
			expected = core.SessionStateRunning
		}
		if !known || state != expected {
			t.Fatalf("state = %v (known %v), want %v", state, known, expected)
		}
		if !held {
			holder, err = worker.WorkerRootOwnerAcquire(root)
			requireNoError(t, err)
			defer holder.Release()
			result, err = holder.AcceptLaunch(record.Revision, record.OperationID, record.BuildID, record.BootInputs)
			requireNoError(t, err)
			if result != worker.LaunchUnexpectedRevision {
				t.Fatalf("delayed accept = %s", result)
			}
		}
	}
}
