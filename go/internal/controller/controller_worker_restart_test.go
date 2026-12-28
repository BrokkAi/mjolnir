// Port of the `#[cfg(test)]` module of mj-controller/src/controller/worker_restart.rs.

package controller

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// Hard-won: b9c3a05: issue #1001 left a restarted session marked running after its relay died
func TestADeadTransportAfterReconnectMarksTheRestartAsLeavingNoWorker(t *testing.T) {
	died := fmt.Errorf("wait for ACP session after restarting the worker for checkpoint: %w",
		sessionruntime.NewRelayTransportDead("relay proxy disconnected during attach"))
	if !WorkerRestartLeftNoWorkerMarks(markIfTransportDied(died)) {
		t.Fatal("a dead transport after the reconnect must mark the restart as leaving no worker")
	}

	slow := fmt.Errorf("wait for ACP session after restarting the worker for checkpoint: %w",
		errors.New("timed out waiting for the ACP session"))
	slow = markIfTransportDied(slow)
	if WorkerRestartLeftNoWorkerMarks(slow) {
		t.Fatalf("%v", slow)
	}
}

// Hard-won: 337bc5e follow-up: checkout repair held swap admission through slow harness readiness.
func TestCheckoutRepairReleasesSwapAdmissionAfterDurableLaunchBeforeReadiness(t *testing.T) {
	skipLocalBareOnWindows(t)
	const (
		id    = "aabbccddeeff00112233445566778899"
		label = "checkout repair swap regression"
		child = "MJ_CHECKOUT_SWAP_HANDOFF_TEST"
	)
	if !checkpointTestsInChild(t, child, func(test *targets.IsolatedTest, root string) {
		test.IsolatedStore(root)
	}) {
		return
	}
	installIsolatedWriter(t)
	skipWhenUnported(t, func() {
		var started, discarded, yielded atomic.Bool
		restartPhase := func() *store.WorkerRestartPhase {
			phase, err := store.WorkerRestartPhaseOf(id)
			requireNoError(t, err)
			return phase
		}
		awaitingReadiness := func() bool {
			phase := restartPhase()
			return phase != nil && *phase == store.WorkerRestartPhaseAwaitingReadiness
		}
		labelActive := func() bool { return slices.Contains(core.UpgradeActiveLabels(), label) }
		executor := &checkpointTestsExecutor{
			execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
				if !yielded.Load() && !labelActive() {
					t.Errorf("the swap admission was released before the handoff yielded (%s)", command.Purpose)
				}
				if command.Purpose == "discard queued prompts before repaired worker startup" {
					if started.Load() {
						t.Error("queued prompts were discarded after the worker started")
					}
					intent, err := store.LoadWorkerRestart(id)
					requireNoError(t, err)
					if intent != nil {
						t.Error("a restart intent was recorded before the queue disposition")
					}
					discarded.Store(true)
				}
				if command.Purpose == "start detached Mjolnir worker" {
					if !discarded.Load() {
						t.Error("the worker started before the queue disposition")
					}
					if !awaitingReadiness() {
						t.Error("the worker started before its restart awaited readiness")
					}
					started.Store(true)
				}
				return core.CommandOutput{Status: 0}, nil
			},
			beginResumable: func() error {
				if !started.Load() {
					t.Error("the handoff yielded before the worker started")
				}
				if !awaitingReadiness() {
					t.Error("the handoff yielded before the restart awaited readiness")
				}
				yielded.Store(true)
				return nil
			},
			cancelled: func() bool {
				yielded := yielded.Load()
				if yielded && labelActive() {
					t.Error("the swap admission was still held after the handoff yielded")
				}
				return yielded
			},
		}
		directory := t.TempDir()
		root := directory + "/" + id
		backend := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: root}
		record := store.CheckpointTestSession(id)
		record.Target = core.TargetLocatorLocalBare{WorkerRoot: root}
		record.TargetTemplateID = "localhost"
		record.State = core.SessionStateError
		requireNoError(t, store.SaveSession(&record))
		controller := Controller{Config: core.DefaultConfig(), State: core.NewStateState()}
		controller.State.Sessions.Insert(id, record)
		reconnect := core.NewCommandSpec("unused", nil)
		swap, err := core.UpgradeActivityUnlessDraining(label)
		requireNoError(t, err)
		settings := []byte(`{"session_id":"fixture","harness":"claude","bridge_command":"/usr/bin/false","bridge_args":[],"environment":{},"cwd":"workspace","execution_policy":true}`)
		discard := "discard-before-boot"
		type restarted struct {
			connection sessionruntime.StandaloneSession
			err        error
		}
		result := store.WorkerTestScopeAsync(context.Background(), id, func(ctx context.Context) restarted {
			connection, err := controller.restartWorkerWithInstalledBinary(ctx, id, newFenceFixtureExecutor(t, executor), installedWorkerRestart{
				Backend:              &backend,
				WorkerRoot:           root,
				Reconnect:            &reconnect,
				Settings:             settings,
				Prepared:             true,
				DiscardQueuedPrompts: &discard,
				StagedAwsProfile:     nil,
				SwapAdmission:        swap,
				Messages:             &restartForUpgrade,
			})
			return restarted{connection: connection, err: err}
		})
		if result.err == nil {
			t.Fatal("handoff must cancel observation")
		}
		if !strings.Contains(result.err.Error(), "cancelled") {
			t.Fatalf("%v", result.err)
		}
		if !yielded.Load() {
			t.Fatal("the handoff never yielded")
		}
		if !awaitingReadiness() {
			t.Fatalf("the restart is not awaiting readiness: %v", restartPhase())
		}
	})
}

// failingStop refuses every command, so the stop of a restart fails.
func failingStop() *checkpointTestsExecutor {
	return &checkpointTestsExecutor{
		execute: func(*core.CommandSpec) (core.CommandOutput, error) {
			return core.CommandOutput{Status: 1, Stderr: []byte("permission denied")}, nil
		},
	}
}

// stopSucceedsThenFails fails every command after the first (the stop: a
// local bare target's host is this machine, so nothing probes it first), so a
// restart gets past its stop and then loses the worker it was replacing.
// executed holds the programs run.
func stopSucceedsThenFails() (executor *checkpointTestsExecutor, executed func() []string) {
	var mutex sync.Mutex
	var programs []string
	executor = &checkpointTestsExecutor{
		execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
			mutex.Lock()
			defer mutex.Unlock()
			programs = append(programs, command.Program)
			// The first command is the stop.
			if len(programs) <= 1 {
				return core.CommandOutput{Status: 0}, nil
			}
			return core.CommandOutput{Status: 1, Stderr: []byte("no such target")}, nil
		},
	}
	return executor, func() []string {
		mutex.Lock()
		defer mutex.Unlock()
		return slices.Clone(programs)
	}
}

func bareRestartController() Controller {
	return Controller{Config: core.DefaultConfig(), State: core.NewStateState()}
}

func TestRestartWithoutRecordedTargetDoesNotStopWorker(t *testing.T) {
	const id = "aabbccddeeff00112233445566778899"
	controller := bareRestartController()
	called := false
	executor := &checkpointTestsExecutor{execute: func(*core.CommandSpec) (core.CommandOutput, error) {
		called = true
		return core.CommandOutput{}, nil
	}}
	err := store.WorkerTestScopeAsync(context.Background(), id, func(ctx context.Context) error {
		_, err := controller.restartWorkerWithInstalledBinary(ctx, id, executor, installedWorkerRestart{})
		return err
	})
	if err == nil || !strings.Contains(err.Error(), "session has no recorded target; cannot start its worker") || called {
		t.Fatalf("err=%v command called=%v", err, called)
	}
}

// restartError restarts the worker of a session that has no durable record
// and reports why it failed; restarted is true when it unexpectedly did not.
//
// The restart asks the executor to stop the worker. A Windows controller runs
// its own machine's worker control directly (a local root is not read through
// the executor), so there the session sits on a POSIX SSH host, whose control
// scripts go through it, as a local bare root's do elsewhere.
func restartError(sessionID string, executor core.CommandExecutor) (failure error, restarted bool) {
	workerRoot := core.LocalPathFixture("/tmp/mjolnir-restart-test/" + sessionID)
	backend := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: workerRoot}
	if runtime.GOOS == "windows" {
		backend = core.TargetsTargetLocator{
			Kind:      core.TargetsTargetLocatorSshBare,
			SSH:       &core.SshTarget{Destination: "user@restart.example", SSHArgs: []string{}},
			Workspace: "/w",
			WorkerID:  &sessionID,
		}
		root, err := core.WorkerRoot(&backend, sessionID)
		if err != nil {
			return err, false
		}
		workerRoot = root
	}
	reconnect := core.NewCommandSpec("unused", nil)
	controller := bareRestartController()
	record := store.CheckpointTestSession(sessionID)
	record.Target = core.TargetLocatorLocalBare{WorkerRoot: workerRoot}
	if runtime.GOOS == "windows" {
		record.Target = core.TargetLocatorSshBare{Host: "restart.example", Workspace: "/w", WorkerID: &sessionID}
	}
	if err := store.SaveSession(&record); err != nil {
		return err, false
	}
	controller.State.Sessions.Insert(sessionID, record)
	type outcome struct {
		restarted bool
		err       error
	}
	result := store.WorkerTestScopeAsync(context.Background(), sessionID, func(ctx context.Context) outcome {
		_, err := controller.restartWorkerWithInstalledBinary(ctx, sessionID, executor, installedWorkerRestart{
			Backend:              &backend,
			WorkerRoot:           workerRoot,
			Reconnect:            &reconnect,
			Launch:               nil,
			Prepared:             false,
			DiscardQueuedPrompts: nil,
			StagedAwsProfile:     nil,
			SwapAdmission:        nil,
			Messages:             &restartForCheckpoint,
		})
		return outcome{restarted: err == nil, err: err}
	})
	return result.err, result.restarted
}

func TestARestartThatCouldNotStopTheWorkerLeavesItRunning(t *testing.T) {
	if !checkpointTestsInChild(t, "MJ_TEST_TESTARESTARTTHATCOULDNOTSTOPTHEWORKERLEAVESITRUNNING", func(test *targets.IsolatedTest, root string) { test.IsolatedStore(root) }) {
		return
	}
	installIsolatedWriter(t)
	skipWhenUnported(t, func() {
		failure, restarted := restartError("0123456789abcdef0123456789abcdef", failingStop())
		if restarted {
			t.Fatal("a failing executor unexpectedly restarted the worker")
		}
		if WorkerRestartLeftNoWorkerMarks(failure) {
			t.Fatalf("a failed stop may leave the old worker alive: %v", failure)
		}
	})
}

// Hard-won: b9c3a05: issue #1001 left a session marked running after stop succeeded but restart failed
func TestARestartThatStoppedTheWorkerAndThenFailedIsMarked(t *testing.T) {
	if !checkpointTestsInChild(t, "MJ_TEST_TESTARESTARTTHATSTOPPEDTHEWORKERANDTHENFAILEDISMARKED", func(test *targets.IsolatedTest, root string) { test.IsolatedStore(root) }) {
		return
	}
	installIsolatedWriter(t)
	skipWhenUnported(t, func() {
		executor, executed := stopSucceedsThenFails()

		failure, restarted := restartError("0123456789abcdef0123456789abcdef", executor)

		if restarted {
			t.Fatal("a failing executor unexpectedly restarted the worker")
		}
		if !WorkerRestartLeftNoWorkerMarks(failure) {
			t.Fatalf("the worker was stopped and nothing replaced it: %v", failure)
		}
		if len(executed()) == 0 {
			t.Fatal("the restart should have failed after its stop, not before it")
		}
	})
}

func TestCheckpointRestartWaitsForUpgradeWhileRecoveryDefersAndAnotherSessionRuns(t *testing.T) {
	if !checkpointTestsInChild(t, "MJ_TEST_TESTCHECKPOINTRESTARTWAITSFORUPGRADEWHILERECOVERYDEFERSANDANOTHERSESSIONRUNS", func(test *targets.IsolatedTest, root string) { test.IsolatedStore(root) }) {
		return
	}
	installIsolatedWriter(t)
	skipWhenUnported(t, func() {
		// failingCommands refuses every command and counts them.
		failingCommands := func() (*checkpointTestsExecutor, *atomic.Int64) {
			var commands atomic.Int64
			return &checkpointTestsExecutor{
				execute: func(*core.CommandSpec) (core.CommandOutput, error) {
					commands.Add(1)
					return core.CommandOutput{Status: 1, Stderr: []byte("stop refused")}, nil
				},
			}, &commands
		}
		const id = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		upgrading, err := store.WorkerTestPermit(context.Background(), id, "worker upgrade")
		requireNoError(t, err)
		if upgrading == nil {
			t.Fatal("the worker upgrade was refused its permit")
		}
		defer upgrading.Release()
		executor, commands := failingCommands()
		type checkpoint struct {
			failure   error
			restarted bool
		}
		done := make(chan checkpoint, 1)
		go func() {
			failure, restarted := restartError(id, executor)
			done <- checkpoint{failure: failure, restarted: restarted}
		}()
		// The foreground restart cancels the upgrade when it reserves the
		// session. Until then it may still be saving the fixture to SQLite.
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		upgrade, ok := upgrading.Admission().Background()
		if !ok {
			t.Fatal("expected a background worker upgrade")
		}
		requireNoError(t, core.WaitUntilCancelled(ctx, upgrade.Cancellation()))
		recovery := sessiontypes.WorkerRecoveryPlan{
			SourceTarget:  core.TargetLocatorLocalBare{WorkerRoot: "/unused"},
			LivenessProbe: targets.WorkerControlPlanFromCommandSpec(core.NewCommandSpec("probe", nil)),
			Restart:       targets.WorkerControlPlanFromCommandPlan(core.CommandPlan{Description: "restart"}),
		}
		sessionID := id
		outcome, err := sessionruntime.RecoverWorkerControlled(context.Background(), recovery, true, &sessionID, executor)
		requireNoError(t, err)
		if outcome.Kind != sessionruntime.WorkerRecoveryOutcomeKindSuppressed {
			t.Fatalf("recovery over a held worker upgrade = %+v, want suppressed", outcome)
		}
		otherExecutor, otherCommands := failingCommands()
		other := make(chan checkpoint, 1)
		go func() {
			failure, restarted := restartError("bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", otherExecutor)
			other <- checkpoint{failure: failure, restarted: restarted}
		}()
		select {
		case <-other:
		case <-done:
			t.Fatal("the checkpoint restart did not wait for the worker upgrade")
		case <-ctx.Done():
			t.Fatal("another session's restart waited for the upgrade")
		}
		if otherCommands.Load() != 1 {
			t.Fatalf("commands run by the other session = %d, want 1", otherCommands.Load())
		}
		if commands.Load() != 0 {
			t.Fatalf("commands run while the upgrade held the worker = %d", commands.Load())
		}
		upgrading.Release()
		select {
		case result := <-done:
			if result.restarted {
				t.Fatal("a failing executor unexpectedly restarted the worker")
			}
			if WorkerRestartLeftNoWorkerMarks(result.failure) {
				t.Fatalf("%v", result.failure)
			}
		case <-ctx.Done():
			t.Fatal("the checkpoint restart never ran after the upgrade ended")
		}
		if commands.Load() != 1 {
			t.Fatalf("commands run by the checkpoint restart = %d, want 1", commands.Load())
		}
	})
}
