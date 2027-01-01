package controller

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

// The old agent serves only the leased stdio connection. The reconnect
// command reaches a socket only after the real checkpoint worker starts.
type barrierAgentExecutor struct {
	teProcessBase
	agent *sessionruntime.StandaloneSession
	dead  bool
}

func (e *barrierAgentExecutor) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	if e.agent != nil {
		switch command.Purpose {
		case "probe Mjolnir worker daemon liveness":
			if e.dead {
				return core.CommandOutput{Stdout: []byte("dead\n")}, nil
			}
			return core.CommandOutput{Stdout: []byte("alive\n")}, nil
		case "stop Mjolnir worker daemon":
			e.agent.Close()
			e.agent = nil
			return core.CommandOutput{}, nil
		}
	}
	return e.teProcessBase.Execute(command)
}

func TestChildCloseBarrierObservesPendingAgentAfterCommit(t *testing.T) { //nolint:tparallel // Only the parent runs parallel subtests. The isolated child installs a process-global store writer.
	skipLocalBareOnWindows(t)
	const child = "MJ_TEST_BARRIER_AGENT"
	if !teInChild(t, child, []string{"ready", "veto", "incomplete", "unreadable_fence"}, func(test *targets.IsolatedTest, _, _ string) {
		test.Env("MJ_WORKER_BINARY", core.TestWorkerExecutable())
	}) {
		return
	}
	installIsolatedWriter(t)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	t.Cleanup(cancel)
	mode := os.Getenv(child)
	const id = core.LeasedRelaySession
	root := filepath.Join(os.Getenv("MJ_DATA_DIR"), "workers", id)
	requireNoError(t, os.MkdirAll(root, 0o700))
	config := seedCaptureWorker(t, root, id, t.TempDir())
	project := t.TempDir()
	session := store.CheckpointTestSession(id)
	session.TargetTemplateID = "local"
	session.Target = core.TargetLocatorLocalBare{WorkerRoot: root}
	session.ProjectDirectory = &project
	session.NoProjectMemory = true
	session.State = core.SessionStateClosing
	session.NativeSessionID = nil
	requireNoError(t, store.SaveSession(&session))
	c := Controller{Config: config, State: core.NewStateState()}
	c.State.EnvironmentOwners.Insert(id, id)
	c.State.Sessions.Insert(id, session)
	backend := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: root}
	plan, err := targets.ReconnectPlan(&backend, id)
	requireNoError(t, err)
	if mode == "ready" {
		t.Cleanup(func() {
			stop, err := targets.StopWorkerPlan(&backend, id, "stop checkpoint worker")
			requireNoError(t, err)
			_, err = stop.Execute(core.ProcessExecutor{}, workerstaging.ControlWorker{})
			requireNoError(t, err)
		})
	}
	target := sessionruntime.LeasedRelayTarget(root)
	incomplete := mode == "incomplete" || mode == "unreadable_fence"
	if incomplete {
		// A fresh relay has no native session yet.
		target = sessionruntime.LeasedRelayTarget(t.TempDir())
	} else {
		requireNoError(t, os.WriteFile(filepath.Join(root, "report-acp-ready"), nil, 0o600))
	}
	agent, err := sessionruntime.ConnectStandaloneSession(ctx, &target)
	requireNoError(t, err)
	var relay controllerRelayLease = controllerRelayLeaseStandalone{value: agent}
	t.Cleanup(func() { controllerRelayLeaseConnectionMut(&relay).Close() })
	snapshot, err := agent.Sync(ctx)
	requireNoError(t, err)
	if core.WorkerRestartNativeReady(snapshot.Operational.Get()) == incomplete {
		t.Fatal("unexpected fixture readiness")
	}

	owner, err := store.WorkerTestPermit(ctx, id, "child close barrier")
	requireNoError(t, err)
	t.Cleanup(owner.Release)
	ctx = owner.Scope(ctx)
	requireNoError(t, owner.BeginRestart(ctx, session.Target, ""))
	boot := owner.BootID()
	requireNoError(t, store.AdvanceWorkerRestart(ctx, id, boot, store.WorkerRestartPhaseSwapping))
	requireNoError(t, store.AdvanceWorkerRestart(ctx, id, boot, store.WorkerRestartPhaseAwaitingReadiness))
	executor := &barrierAgentExecutor{agent: agent}
	wantFailure := "still booting"
	if mode == "unreadable_fence" {
		executor.dead = true
		requireNoError(t, os.WriteFile(filepath.Join(root, core.WorkerLaunchStateFile), []byte("{"), 0o600))
		wantFailure = "read the worker launch fence before settling a dead worker"
	}
	calls := 0
	veto := errors.New("cancel close")
	before := func(context.Context) error {
		calls++
		pending, err := store.LoadWorkerRestart(id)
		requireNoError(t, err)
		if pending == nil || pending.OperationID != boot || executor.agent == nil {
			t.Fatal("agent changed before commit")
		}
		if mode == "veto" {
			return veto
		}
		return nil
	}
	cause := checkpointBarrierUnreachableNotAdmitted("child-close")
	outcome, err := c.recoverCheckpointBarrier(ctx, id, executor, &relay, &backend, root, &plan.Commands[0], before, &cause)
	if calls != 1 {
		t.Fatalf("commit calls = %d", calls)
	}
	pending, loadErr := store.LoadWorkerRestart(id)
	requireNoError(t, loadErr)
	if mode == "ready" {
		requireNoError(t, err)
		if _, ok := outcome.(barrierRecoveryOutcomeRestarted); !ok || pending != nil || executor.agent != nil || !controllerRelayLeaseConnectionMut(&relay).Snapshot().Operational.Get().CheckpointOnly {
			t.Fatalf("restart outcome %T, pending %+v", outcome, pending)
		}
		return
	}
	if mode == "veto" {
		requireNoError(t, err)
		if rejected, ok := outcome.(barrierRecoveryOutcomeCloseRejected); !ok || rejected.value != veto {
			t.Fatalf("outcome = %#v", outcome)
		}
	} else if !errors.Is(err, &cause) || !strings.Contains(err.Error(), wantFailure) {
		t.Fatalf("lost barrier or restart error: %v", err)
	}
	stored, loadErr := store.ReadDurableSessionRecord(id)
	requireNoError(t, loadErr)
	if pending == nil || pending.OperationID != boot || executor.agent == nil || stored.State != core.SessionStateClosing || stored.NativeSessionID != nil {
		t.Fatalf("close changed the pending boot: %+v, state %v, native %v", pending, stored.State, stored.NativeSessionID)
	}
	_, err = agent.Sync(ctx)
	requireNoError(t, err)
}
