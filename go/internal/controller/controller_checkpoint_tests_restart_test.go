// Port of the restart-admission, failed-final-sync and relay-job tests of
// mj-controller/src/controller/checkpoint/tests.rs.

package controller

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

func grantTestRestart() bool { return true }

func preparedRestart(t *testing.T, ctx context.Context, c *Controller, executor core.CommandExecutor) LifecycleWorker {
	t.Helper()
	p := c.PrepareRestartWorker(ctx, core.LatchRelaySession, executor)
	requireNoError(t, p.Err)
	t.Cleanup(p.Close)
	return LifecycleWorker{Prepared: p, Request: errors.New("unexpected restart preparation request")}
}

// A preparation can fail before it knows which settings it was for. Its error
// says nothing about the settings as they are now, so Restart prepares again.
func TestRestartSessionWorkerPreparesAgainAfterAFailureForUnknownSettings(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !checkpointTestsInCloseCutChild(t, core.LateHarnessNotification) {
		return
	}
	installIsolatedWriter(t)
	ctx := context.Background()
	controller, channels, handle := CloseCutControllerWith(t, ctx, core.SessionStateRunning, false)
	WaitUntilTheActorServesAgain(ctx, handle)
	projectDirectory := filepath.Join(os.Getenv("MJ_DATA_DIR"), "project")
	requireNoError(t, os.MkdirAll(projectDirectory, 0o777))
	session := controller.State.Sessions.GetMut(core.LatchRelaySession)
	session.ProjectDirectory = &projectDirectory
	requireNoError(t, store.SaveSession(session))
	executor := newRestartCheckpointExecutor()
	backend, _, err := controller.workerPlacement(ctx, core.LatchRelaySession)
	requireNoError(t, err)
	admission := store.SessionAdmission(core.LatchRelaySession)
	again := errors.New("prepare again")
	err = controller.RestartSessionWorker(ctx, &admission, core.LatchRelaySession, executor, &channels.Control, true, grantTestRestart,
		func() { t.Error("accepted without a prepared worker") },
		LifecycleWorker{Prepared: &PreparedWorker{Backend: backend, Err: errors.New("session profile is missing")}, Request: again}, nil)
	if !errors.Is(err, again) {
		t.Fatalf("got %v, want another preparation", err)
	}
	pending, err := store.LoadWorkerRestart(core.LatchRelaySession)
	requireNoError(t, err)
	if pending != nil {
		t.Fatalf("a worker restart was recorded: %+v", pending)
	}
}

// Hard-won: #1769: `mj restart` refused busy workers with suspend-upgrade wording
// and reused suspend's swap admission label.
func TestRestartSessionWorkerUsesRestartAdmissionAndBusyRefusal(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !checkpointTestsInCloseCutChild(t, core.LateHarnessNotification) {
		return
	}
	installIsolatedWriter(t)
	skipWhenUnported(t, func() {
		ctx := context.Background()
		controller, channels, handle := CloseCutControllerWith(t, ctx, core.SessionStateRunning, false)
		WaitUntilTheActorServesAgain(ctx, handle)
		dataDirectory := os.Getenv("MJ_DATA_DIR")
		projectDirectory := filepath.Join(dataDirectory, "project")
		requireNoError(t, os.MkdirAll(projectDirectory, 0o777))
		session := controller.State.Sessions.GetMut(core.LatchRelaySession)
		session.ProjectDirectory = &projectDirectory
		requireNoError(t, store.SaveSession(session))
		admission := store.SessionAdmission(core.LatchRelaySession)

		// Keep the stand-in worker non-idle while execution stays idle so the
		// interrupt path reaches the busy refusal without waiting on CancelTurn.
		barrierLease, err := handle.LeaseConnection(ctx, &admission)
		requireNoError(t, err)
		barrierID, err := core.NewCommandID("checkpoint")
		requireNoError(t, err)
		_, err = barrierLease.ConnectionMut().Submit(ctx, barrierID, core.RelayCommandBeginCheckpoint{Reason: nil, PreservesUncertainSteering: false})
		requireNoError(t, err)
		_, err = waitForCheckpointBarrier(
			ctx,
			barrierLease.ConnectionMut(),
			core.LatchRelaySession,
			barrierID,
			checkpointBarrierTimeout,
			interruptWhileRunning,
			controller.State.Sessions.GetShared(core.LatchRelaySession).HarnessKind,
		)
		requireNoError(t, err)
		barrierLease.Release()

		executor := newRestartCheckpointExecutor()
		worker := preparedRestart(t, ctx, &controller, executor)
		restartError := controller.RestartSessionWorker(ctx, &admission, core.LatchRelaySession, executor, &channels.Control, true, grantTestRestart,
			func() { panic("busy worker must not accept restart") }, worker, nil)
		if restartError == nil {
			t.Fatal("busy worker must refuse restart")
		}
		restartRefusal, ok := core.RefusalOf(restartError)
		if !ok {
			t.Fatalf("busy restart must return a typed refusal: %v", restartError)
		}
		if restartRefusal.Kind() != core.RefusalKindPrecondition {
			t.Fatalf("refusal kind = %v", restartRefusal.Kind())
		}
		message := restartRefusal.Message()
		if !strings.Contains(message, "cannot restart session worker: worker is not idle") {
			t.Fatalf("%s", message)
		}
		if !strings.Contains(message, fmt.Sprintf("mj interrupt-turn --session %s", core.LatchRelaySession)) {
			t.Fatalf("%s", message)
		}
		if !strings.Contains(message, fmt.Sprintf("mj restart --session %s", core.LatchRelaySession)) {
			t.Fatalf("%s", message)
		}
		if strings.Contains(message, "suspend") || strings.Contains(message, "upgrade older worker") {
			t.Fatalf("%s", message)
		}
		if labels := executor.endResumableLabels(); !slices.Equal(labels, []string{syncHeldAdmissionLabel}) {
			t.Fatalf("end resumable labels = %v", labels)
		}

		// Hold the session lease across an interrupt=false restart call so the
		// caller pauses inside idle acquisition while holding the swap admission.
		heldLease, err := handle.LeaseConnection(ctx, &admission)
		requireNoError(t, err)
		swapCheck := make(chan error, 1)
		go func() {
			swapCheck <- controller.RestartSessionWorker(ctx, &admission, core.LatchRelaySession, executor, &channels.Control, false, grantTestRestart,
				func() { panic("busy worker must not accept restart") }, worker, nil)
		}()
		sawRestartSwap := false
		deadline := time.Now().Add(10 * time.Second)
		for !sawRestartSwap && time.Now().Before(deadline) {
			select {
			case result := <-swapCheck:
				t.Fatalf("restart returned before the held lease was dropped: %v", result)
			case <-time.After(10 * time.Millisecond):
				labels := core.UpgradeActiveLabels()
				if slices.Contains(labels, "worker swap for restart") {
					if slices.Contains(labels, "worker swap before stopping the session") {
						t.Fatalf("restart must not reuse suspend's swap admission label: %v", labels)
					}
					sawRestartSwap = true
				}
			}
		}
		if !sawRestartSwap {
			t.Fatal("restart never acquired the restart swap admission label")
		}
		heldLease.Release()
		var deferred error
		select {
		case deferred = <-swapCheck:
		case <-time.After(time.Minute):
			t.Fatal("the non-interrupt restart never returned")
		}
		if deferred == nil {
			t.Fatal("non-interrupt restart over a busy worker must defer")
		}
		if !CheckpointWasDeferred(deferred) {
			t.Fatalf("%v", deferred)
		}

		ctx = WithCheckpointWorker(ctx, core.LatchRelaySession, preparedRestart(t, ctx, &controller, executor).Prepared)
		upgrade := controller.upgradeSessionWorkerForSuspend(ctx, &admission, core.LatchRelaySession, executor, &channels.Control, nil, true,
			func() { panic("busy worker must not accept suspend upgrade") })
		_, suspendError := store.RunAdmitted(ctx, &admission, core.LatchRelaySession, func(ctx context.Context) (struct{}, error) {
			return struct{}{}, upgrade(ctx)
		})
		if suspendError == nil {
			t.Fatal("busy worker must refuse suspend upgrade")
		}
		suspendRefusal, ok := core.RefusalOf(suspendError)
		if !ok {
			t.Fatalf("busy suspend upgrade must return a typed refusal: %v", suspendError)
		}
		if !strings.Contains(suspendRefusal.Message(), "cannot upgrade older worker before stopping the session: worker is not idle") {
			t.Fatalf("%s", suspendRefusal.Message())
		}
		// The two restarts above took admission back once each.
		wantLabels := []string{syncHeldAdmissionLabel, syncHeldAdmissionLabel,
			syncHeldAdmissionLabel, "finish worker upgrade before stopping the session"}
		if labels := executor.endResumableLabels(); !slices.Equal(labels, wantLabels) {
			t.Fatalf("end resumable labels = %v, want %v", labels, wantLabels)
		}
		shutdownLatchSessionManager(ctx, t, channels)
	})
}

func unscopedCheckpointWorker(t *testing.T, ctx context.Context) (Controller, *sessionruntime.SessionManagerChannels, *sessionruntime.ManagedSessionHandle) {
	t.Helper()
	data := os.Getenv("MJ_DATA_DIR")
	repository := CommittedRepository(t)
	controller, channels, handle := CloseCutController(t, ctx, core.SessionStateRunning)
	channels.Control.InstallSyncRepositoryProvider(func(string, *[]core.SyncRepository) (sessionruntime.SyncInputs, error) {
		return sessionruntime.SyncInputs{}, errors.New("injected final sync provider failure")
	})
	controller.Config.Targets["local"] = core.TargetTemplateLocalBare{}
	session := controller.State.Sessions.GetMut(core.LatchRelaySession)
	session.TargetTemplateID = "local"
	session.ProjectDirectory = &repository
	local, isLocal := session.Target.(core.TargetLocatorLocalBare)
	if !isLocal {
		t.Fatal("expected local worker")
	}
	workerRoot := local.WorkerRoot
	requireNoError(t, os.MkdirAll(workerRoot, 0o777))
	requireNoError(t, store.SaveSession(session))
	backend, _, err := controller.workerPlacement(ctx, core.LatchRelaySession)
	requireNoError(t, err)
	launch, err := controller.currentWorkerLaunchConfig(core.LatchRelaySession, &backend)
	requireNoError(t, err)
	launch.RunMode = core.WorkerRunModeCheckpointOnly
	requireNoError(t, launch.Write(filepath.Join(workerRoot, "launch.json")))
	proxy := LatchRelayProxyCommand(filepath.Join(data, "relay"))
	core.InstallFakeWorker(workerRoot, "hel", fmt.Sprintf(
		"case \"$1 $2\" in\n'worker liveness') echo alive;;\n'worker stop') exit 0;;\n'worker proxy') if grep -Eq '\"run_mode\"[[:space:]]*:[[:space:]]*\"checkpoint_only\"' '%s/worker-settings.json'; then export MJ_TEST_LATCH_CHECKPOINT_ONLY=1; else unset MJ_TEST_LATCH_CHECKPOINT_ONLY; fi; %s;;\n*) exit 1;;\nesac\n",
		workerRoot, proxy,
	))
	return controller, channels, handle
}

// A failed final sync must give the running session its connection and sync slot back.
func TestAFailedFinalSyncReturnsTheSessionToRunningAndReleasesItsBarrier(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !checkpointTestsInCloseCutChild(t, core.LateHarnessNotification) {
		return
	}
	installIsolatedWriter(t)
	skipWhenUnported(t, func() {
		ctx := context.Background()
		controller, channels, handle := unscopedCheckpointWorker(t, ctx)
		admission := store.SessionAdmission(core.LatchRelaySession)
		slot := channels.Control.SessionGate.ProjectMemorySyncSlot(core.LatchRelaySession)
		stops := 0
		process := core.ProcessExecutor{}
		executor := newFenceFixtureExecutor(t, &checkpointTestsExecutor{
			executeWithStdin: process.ExecuteWithStdin,
			execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
				if command.Purpose == "stop Mjolnir worker daemon" {
					stops++
					if guard, free := slot.TryExclusive(); free {
						guard.Release()
						t.Errorf("worker stop %d left the live sync slot free", stops)
					}
				}
				return process.Execute(command)
			},
		})
		executor.publishFiles = true
		_, err := controller.SuspendSessionManagedControlled(ctx, &admission, core.LatchRelaySession, executor, &channels.Control,
			&core.SuspendConsent{}, nil, SuspendSettlementSuspend, CheckpointRetryWithoutCheckpoint)
		if err == nil || !strings.Contains(err.Error(), "injected final sync provider failure") {
			t.Fatalf("the suspend did not report the provider failure: %v", err)
		}
		if stops != 2 {
			t.Errorf("got %d worker stops, want one for capture scope replacement and one for rollback", stops)
		}
		if state := controller.State.Sessions.GetShared(core.LatchRelaySession).State; state != core.SessionStateRunning {
			t.Fatalf("in-memory state = %v", state)
		}
		persisted, err := store.LoadState()
		requireNoError(t, err)
		if state := persisted.Sessions.GetShared(core.LatchRelaySession).State; state != core.SessionStateRunning {
			t.Fatalf("persisted state = %v", state)
		}
		WaitUntilTheActorServesAgain(ctx, handle)
		lease, err := handle.LeaseConnection(ctx, &admission)
		requireNoError(t, err)
		snapshot, err := lease.ConnectionMut().Sync(ctx)
		requireNoError(t, err)
		lease.Release()
		if snapshot.Operational.Get().CheckpointBarrier != nil {
			t.Fatalf("the barrier is still open: %v", *snapshot.Operational.Get().CheckpointBarrier)
		}
		guard, err := channels.Control.HoldLiveSync(ctx, core.LatchRelaySession)
		requireNoError(t, err)
		guard.Release()
		shutdownLatchSessionManager(ctx, t, channels)
	})
}

// statusJob is the relay job credential sync stands in for: it asks the
// connection it runs on for its status.
type statusJob struct {
	reply chan error
}

func (j *statusJob) WakeWhenUsable() bool { return false }

func (j *statusJob) Run(ctx context.Context, relay *sessionruntime.RelayClient) {
	_, err := relay.Status(ctx)
	j.reply <- err
}

func (j *statusJob) Refuse(err error) {
	j.reply <- err
}

// Credential sync used to open a relay connection of its own to every live
// worker every minute. It now runs as a job on the session actor's own
// connection: no second connection reaches the worker, and while a
// lifecycle operation holds the connection the job is deferred rather than
// connecting around it.
// Hard-won: a6ec3266c340: periodic credential sync opened about nine throwaway remote relay connections per session every five minutes
func TestARelayJobRunsOnTheActorsOwnConnectionAndDefersToALease(t *testing.T) {
	if !checkpointTestsInChild(t, "MJ_TEST_RELAY_JOB_CHILD", func(test *targets.IsolatedTest, root string) {
		test.Env("MJ_DATA_DIR", root)
	}) {
		return
	}
	installIsolatedWriter(t)
	skipWhenUnported(t, func() {
		ctx := context.Background()
		runStatus := func(handle *sessionruntime.ManagedSessionHandle) error {
			job := &statusJob{reply: make(chan error, 1)}
			handle.RunOnConnection(ctx, job)
			return <-job.reply
		}

		relayRoot := t.TempDir()
		startLog := filepath.Join(t.TempDir(), "relay-starts")
		registerLatchSession(t)
		channels := spawnLatchSessionManager(ctx, t)
		sendLatchTargets(t, channels, LatchRelayTarget(relayRoot, &startLog, ReleaseSupportSupported, false))
		handle := waitForLatchSession(ctx, t, channels)
		WaitUntilTheActorServesAgain(ctx, handle)
		if starts := relayStarts(startLog); starts != 1 {
			t.Fatalf("relay starts = %d, want 1", starts)
		}

		requireNoError(t, runStatus(handle))
		if starts := relayStarts(startLog); starts != 1 {
			t.Fatalf("the job must use the actor's connection, not open another: %d starts", starts)
		}

		admission := store.SessionAdmission(handle.SessionID)
		lease, err := handle.LeaseConnection(ctx, &admission)
		requireNoError(t, err)
		deferred := runStatus(handle)
		if deferred == nil || !sessionruntime.RelayJobDeferredMarks(deferred) {
			t.Fatalf("a job under a lease must be deferred: %v", deferred)
		}
		lease.Release()
		WaitUntilTheActorServesAgain(ctx, handle)
		requireNoError(t, runStatus(handle))
		if starts := relayStarts(startLog); starts != 1 {
			t.Fatalf("relay starts = %d, want 1", starts)
		}
		shutdownLatchSessionManager(ctx, t, channels)
	})
}
