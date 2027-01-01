// Port of `recover_move_source_stop_fences_pending_worker_quiescence` of
// mj-controller/src/controller/move_session/tests.rs (Rust lines 4753-5573):
// a source stop recovered behind the scripted relay, in each of the states a
// daemon restart can leave it in.

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
)

// teProcessBase runs commands as `ProcessExecutor` does and takes the trait's
// defaults for everything else, as the Rust test executors that name only
// part of `CommandExecutor` do.
type teProcessBase struct {
	core.CommandExecutorDefaults
}

func (teProcessBase) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	return core.ProcessExecutor{}.Execute(command)
}

func (b teProcessBase) ExecuteCleanup(command *core.CommandSpec) (core.CommandOutput, error) {
	return b.Execute(command)
}

func (b teProcessBase) ExecuteCleanupWithTimeout(command *core.CommandSpec, _ time.Duration) (core.CommandOutput, error) {
	return b.ExecuteCleanup(command)
}

func (teProcessBase) ExecuteWithoutDeadline(command *core.CommandSpec) (core.CommandOutput, error) {
	return core.ProcessExecutor{}.ExecuteWithoutDeadline(command)
}

func (teProcessBase) ExecuteWithStdin(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	return core.ProcessExecutor{}.ExecuteWithStdin(command, input)
}

func (teProcessBase) ExecuteWithStdinWithoutDeadline(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	return core.ProcessExecutor{}.ExecuteWithStdinWithoutDeadline(command, input)
}

func (teProcessBase) CancellationRequestedWithoutDeadline() bool { return false }

func (teProcessBase) PauseDeadline() *core.DeadlinePause { return core.DeadlinePauseNone() }

// teHandoffProbe is the `Probe` of the `handoff_wait` and
// `handoff_readmission` modes: resumable work must not nest, and ending it is
// refused when a handoff has closed admission.
type teHandoffProbe struct {
	teProcessBase
	t        *testing.T
	active   atomic.Bool
	shutdown atomic.Bool
	began    atomic.Int64
	ended    atomic.Int64
	refuse   bool
}

func (p *teHandoffProbe) CancellationRequestedWithoutDeadline() bool { return p.ShutdownInterrupted() }

func (p *teHandoffProbe) ShutdownInterrupted() bool { return p.shutdown.Load() }

func (p *teHandoffProbe) BeginResumableWork() error {
	if p.active.Swap(true) {
		p.t.Error("resumable work must not nest")
	}
	p.began.Add(1)
	return nil
}

func (p *teHandoffProbe) EndResumableWork(string) error {
	if !p.active.Swap(false) {
		p.t.Error("resumable work ended without beginning")
	}
	p.ended.Add(1)
	if p.refuse {
		return errors.New("handoff closed admission")
	}
	return nil
}

// teStopBeforeCapture is the `StopBeforeCapture` of the `retry_stale` mode.
type teStopBeforeCapture struct {
	teProcessBase
}

func (teStopBeforeCapture) StopBorrowedWorkersBeforeQuiesce(context.Context) error {
	return errors.New("fresh capture required")
}

// teExists is `Path::exists`.
func teExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// teWaitForActorGone waits, for at most five seconds, until the session
// manager has no actor for the session.
func teWaitForActorGone(t *testing.T, ctx context.Context, channels *sessionruntime.SessionManagerChannels, id string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		handle, err := channels.Control.FindSession(ctx, id)
		requireNoError(t, err)
		if handle == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the session actor did not go away")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// teLaunchJSON is the `launch.json` of a live harness worker that the tests
// install next to a script-only fake.
func teLaunchJSON(t *testing.T, id string) []byte {
	t.Helper()
	encoded, err := json.Marshal(map[string]any{
		"session_id": id, "harness": "codex", "bridge_command": "/usr/bin/false",
		"bridge_args": []string{}, "environment": map[string]any{}, "cwd": "workspace", "execution_policy": true,
	})
	requireNoError(t, err)
	return encoded
}

// Hard-won: #1977: the fixture's relay process outlived its test and wrote during TempDir cleanup.
func TestRecoverMoveSourceStopFencesPendingWorkerQuiescence(t *testing.T) { //nolint:tparallel // the child runs serially with process-global state; only its parent runs subtests in parallel
	skipLocalBareOnWindows(t)
	const child = "MJ_TEST_MOVE_STOP_RECOVERY_CHILD"
	var modes []string
	for _, mode := range []string{
		"empty",
		"pending_managed",
		"pending_in_place",
		"pending_late_socket",
		"pending_reject",
		"pending_no_actor",
		"pending_actor_attach",
		"late_request",
		"late_reject",
		"reject",
		"stays_open",
		"pre_request",
		"non_origin_checkpoint_only",
		"retry_stale",
		"running_failed",
		"running_cancelled",
		"empty_failed",
		"empty_cancelled",
		"recorded_failed",
		"recorded_cancelled",
		"recorded_cancel_during_restart",
		"restart_failure",
		"late_disconnect",
		"dead_cancelled",
		"live_disconnected",
		"handoff_wait",
		"handoff_readmission",
	} {
		if mode == "late_disconnect" && runtime.GOOS != "linux" {
			continue
		}
		modes = append(modes, mode)
	}
	if !teInChild(t, child, modes, func(test *targets.IsolatedTest, root string, mode string) {
		if mode == "pending_reject" {
			mode = "reject"
		}
		test.Env("MJ_TEST_MOVE_RECOVERY_MODE", mode).
			Env("MJ_TEST_MOVE_RECOVERY_WIRE_ROOT", filepath.Join(root, "data", "workers", core.LatchRelaySession)).
			Env(core.LatchRelayMaxProtocol, strconv.FormatUint(uint64(core.RelayProtocolVersion), 10))
		if mode == "non_origin_checkpoint_only" {
			test.Env(core.LatchCheckpointOnly, "1")
		}
	}) {
		return
	}
	enableFencedWorkerFixture(t)
	mode := os.Getenv(child)
	installIsolatedWriter(t)
	skipWhenUnported(t, func() { teRecoverMoveSourceStopMode(t, mode) })
}

// teSourceStop is what every mode of the test shares: the live session behind
// the scripted relay, in `Closing`, its checkout and the worker's wire root.
type teSourceStop struct {
	t          *testing.T
	ctx        context.Context
	mode       string
	controller Controller
	channels   *sessionruntime.SessionManagerChannels
	handle     *sessionruntime.ManagedSessionHandle
	id         string
	root       string
	checkout   string
	operation  core.MoveOperation
	admission  core.SessionAdmission
}

func (s *teSourceStop) dataDirectory() string { return os.Getenv("MJ_DATA_DIR") }

// The script of a fake worker that restarts the source: `worker liveness`
// runs liveness, `worker run` runs run and `worker proxy` runs proxy.
func teRestartScript(liveness string, run string, proxy string) string {
	return fmt.Sprintf("case \"$1 $2\" in\n'worker liveness') %s;;\n'worker run') %s;;\n'worker proxy') %s;;\n*) exit 1;;\nesac\n",
		liveness, run, proxy)
}

// The proxy cannot serve until the accepted launch has run its script. The
// cancellation case releases the same gate only after recording cancellation.
func teRestartGate(t *testing.T, root, proxy string, cancel bool) (string, string) {
	t.Helper()
	gate := filepath.Join(root, "restart-gate")
	marker := core.PosixQuote(filepath.Join(root, "source-restarted"))
	gatePath := core.PosixQuote(gate)
	run := "touch " + marker
	if !cancel {
		run += "; touch " + gatePath
	}
	return run, core.TestShellGate(t, gatePath) + "; " + proxy
}

func teRecoverMoveSourceStopMode(t *testing.T, mode string) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	if mode == "non_origin_checkpoint_only" {
		relayRoot := filepath.Join(os.Getenv("MJ_DATA_DIR"), "relay")
		requireNoError(t, os.MkdirAll(relayRoot, 0o777))
		relay, err := worker.DurableRelayOpen(relayRoot, core.LatchRelaySession, "test")
		requireNoError(t, err)
		relay.Shutdown()
	}
	controller, channels, handle := CloseCutControllerWith(t, ctx, core.SessionStateClosing, false)
	id := core.LatchRelaySession
	root := os.Getenv("MJ_TEST_MOVE_RECOVERY_WIRE_ROOT")
	checkout := filepath.Join(root, "origin", ".mj/clones", id)
	requireNoError(t, os.MkdirAll(checkout, 0o777))
	session := controller.State.Sessions.GetMut(id)
	session.ProjectDirectory = &checkout
	session.ManagedWorktree = &core.ManagedWorktree{
		SourceRepository:       filepath.Join(root, "origin"),
		SourceProjectDirectory: filepath.Join(root, "origin"),
		WorktreeRoot:           checkout,
		Branch:                 "main",
		BaseCommit:             nil,
		Kind:                   core.ManagedCheckoutKindClone,
		Target:                 core.ManagedWorktreeTargetLocal{},
	}
	requireNoError(t, store.SaveLifecycleSession(session))
	operation := SourceRecoveryOperation(session)
	operation.CancellationRequested = mode != "late_disconnect"
	admission := store.SessionAdmission(id)
	s := &teSourceStop{
		t:          t,
		ctx:        ctx,
		mode:       mode,
		controller: controller,
		channels:   channels,
		handle:     handle,
		id:         id,
		root:       root,
		checkout:   checkout,
		operation:  operation,
		admission:  admission,
	}
	s.run()
}

func (s *teSourceStop) run() {
	t, mode, id, root := s.t, s.mode, s.id, s.root
	controller, channels, handle := &s.controller, s.channels, s.handle
	operation, admission := &s.operation, &s.admission
	ctx := s.ctx
	var executor core.CommandExecutor = core.ProcessExecutor{}
	if mode == "running_failed" || mode == "running_cancelled" {
		session := controller.State.Sessions.GetMut(id)
		session.State = core.SessionStateRunning
		requireNoError(t, store.SaveLifecycleSession(session))
		operation.CancellationRequested = mode == "running_cancelled"
		message := "source temporarily unreachable"
		operation.Error = &message
		requireNoError(t, store.SaveMoveOperation(operation))
		outcome, err := controller.RecoverMoveManagedControlled(ctx, admission, *operation, executor, &channels.Control, LifecycleWorker{})
		requireNoError(t, err)
		want, wantPhase := "failed", core.MovePhaseFailed
		if mode == "running_cancelled" {
			want, wantPhase = "cancelled", core.MovePhaseCancelled
		}
		if outcome.Outcome != want {
			t.Fatalf("outcome = %q, want %q", outcome.Outcome, want)
		}
		if got := controller.State.Sessions.Index(id).State; got != core.SessionStateRunning {
			t.Fatalf("state = %v, want Running", got)
		}
		saved, err := store.LoadMoveOperation(id)
		requireNoError(t, err)
		if saved == nil {
			t.Fatal("the Move was not saved")
		}
		if saved.Phase != wantPhase {
			t.Fatalf("phase = %v, want %v", saved.Phase, wantPhase)
		}
		if saved.Error == nil || *saved.Error != "source temporarily unreachable" {
			t.Fatalf("error = %v", saved.Error)
		}
		if mode == "running_cancelled" && !saved.IsResolved() {
			t.Fatal("a cancelled Move is not resolved")
		}
		return
	}
	if mode == "non_origin_checkpoint_only" {
		store.TestGit(s.checkout, []string{"init", "-b", "main"})
		applies, err := originDeltaSuspendApplies(controller, id, executor)
		requireNoError(t, err)
		if applies {
			t.Fatal("an origin delta suspend applies")
		}
		probe, err := handle.LeaseConnection(ctx, admission)
		requireNoError(t, err)
		observed, err := probe.ConnectionMut().Sync(ctx)
		requireNoError(t, err)
		if !observed.Operational.Get().CheckpointOnly {
			t.Fatalf("fixture is not checkpoint-only: %+v", observed.Operational.Get())
		}
		probe.Release()
		requireNoError(t, controller.recoverMoveSourceStop(ctx, admission, operation, executor, &channels.Control))
		if got := controller.State.Sessions.Index(id).State; got != core.SessionStateRunning {
			t.Fatalf("state = %v, want Running", got)
		}
		if !operation.SourceCheckpointOnly {
			t.Fatal("the Move is not checkpoint-only")
		}
		if operation.CheckpointRetained() {
			t.Fatal("the Move retains a checkpoint")
		}
		return
	}
	requireNoError(t, core.WorkerSuspendWrite(root, core.WorkerSuspendAccepted, "suspend-operation"))
	if mode == "reject" || mode == "pending_reject" || mode == "stays_open" {
		core.InstallScriptOnlyFake(root, "hel", "case \"$1 $2\" in\n'worker liveness') echo alive;;\n*) exit 1;;\nesac\n")
		requireNoError(t, os.WriteFile(filepath.Join(root, "launch.json"), teLaunchJSON(t, id), 0o666))
	}
	lease, err := handle.LeaseConnection(ctx, admission)
	requireNoError(t, err)
	barrier := "recovery-barrier-command"
	_, err = lease.ConnectionMut().Submit(ctx, barrier, core.RelayCommandBeginCheckpoint{Reason: nil, PreservesUncertainSteering: false})
	requireNoError(t, err)
	_, err = waitForCheckpointBarrier(ctx, lease.ConnectionMut(), id, barrier, 10*time.Second, interruptWhileRunning, core.HarnessKindCodex)
	requireNoError(t, err)
	if mode == "pending_in_place" {
		operation.InPlace = true
		_, closed, err := closeCheckpointBarrier(ctx, lease.ConnectionMut(), &barrier)
		requireNoError(t, err)
		if !closed {
			t.Fatal("could not close fixture barrier")
		}
	}
	lease.Release()
	if strings.HasPrefix(mode, "pending_") {
		s.pendingBoot()
		return
	}
	if mode == "handoff_wait" || mode == "handoff_readmission" {
		s.handoff()
		return
	}
	drained := filepath.Join(root, "test-drained")
	if mode == "late_disconnect" {
		executor = s.startDrainingWorker(drained)
	}
	if mode == "pre_request" || mode == "retry_stale" || mode == "recorded_failed" || mode == "recorded_cancelled" ||
		mode == "recorded_cancel_during_restart" || mode == "restart_failure" {
		requireNoError(t, core.WorkerSuspendWrite(root, core.WorkerSuspendRequest, core.SuspendRequest{
			Operation:     "suspend-operation",
			Worker:        core.WorkerIdentity{Pid: 999_999_999, Start: 1},
			Checkout:      s.checkout,
			ChildSessions: []string{},
		}))
	}
	if mode == "recorded_failed" || mode == "recorded_cancelled" {
		requireNoError(t, core.WorkerSuspendWrite(root, core.WorkerSuspendReceipt, core.SuspendReceipt{
			Operation: "suspend-operation",
			Error:     nil,
		}))
	}
	if mode == "retry_stale" {
		s.retryStale()
		return
	}
	if mode == "dead_cancelled" || mode == "live_disconnected" {
		s.deadOrLive()
		return
	}
	switch mode {
	case "empty_failed", "empty_cancelled", "recorded_failed", "recorded_cancelled",
		"recorded_cancel_during_restart", "restart_failure":
		s.reconcile()
		return
	}
	_, err = teTimeout(t, 15*time.Second, "recover_move_source_stop", func(ctx context.Context) (struct{}, error) {
		return struct{}{}, controller.recoverMoveSourceStop(ctx, admission, operation, executor, &channels.Control)
	})
	if mode == "late_disconnect" {
		requireNoError(t, err)
		if !teExists(drained) {
			t.Fatal("recovery did not wait for the draining worker")
		}
		if operation.SourceCheckpointOnly {
			t.Fatal("the draining worker must not be replaced by a checkpoint worker")
		}
	}
	if mode == "reject" || mode == "stays_open" {
		if err == nil {
			t.Fatal("the source stop succeeded")
		}
		if mode == "stays_open" {
			if text := alternateErrorText(err); !strings.Contains(text, "could not confirm cut barrier closed") {
				t.Fatalf("%s", text)
			}
		}
		if got := controller.State.Sessions.Index(id).State; got != core.SessionStateClosing {
			t.Fatalf("mode=%s: state = %v, want Closing", mode, got)
		}
	} else {
		requireNoError(t, err)
		if mode == "empty" {
			if got := controller.State.Sessions.Index(id).State; got != core.SessionStateRunning {
				t.Fatalf("state = %v, want Running", got)
			}
			if teExists(filepath.Join(root, core.WorkerSuspendAccepted)) {
				t.Fatal("the accepted record survived")
			}
		} else {
			if got := controller.State.Sessions.Index(id).State; got != core.SessionStateClosing {
				t.Fatalf("mode=%s: state = %v, want Closing", mode, got)
			}
			if !teExists(filepath.Join(root, core.WorkerSuspendAccepted)) {
				t.Fatal("the accepted record is gone")
			}
		}
	}
	if mode == "empty" || mode == "late_request" {
		lease, err := handle.LeaseConnection(ctx, admission)
		requireNoError(t, err)
		snapshot, err := lease.ConnectionMut().Sync(ctx)
		requireNoError(t, err)
		if snapshot.Operational.Get().CheckpointBarrier != nil {
			t.Fatal("the checkpoint barrier is still open")
		}
		lease.Release()
	}
	if mode == "late_disconnect" {
		requireNoError(t, os.Remove(filepath.Join(root, "test-arm-disconnect")))
		controller.Config.Targets["removed-local"] = core.TargetTemplateLocalBare{}
		marker := filepath.Join(root, "source-restarted")
		proxy := LatchRelayProxyCommand(filepath.Join(s.dataDirectory(), "relay"))
		run, proxy := teRestartGate(t, root, proxy, false)
		core.InstallFakeWorker(root, "hel", fmt.Sprintf(
			"case \"$1 $2\" in\n'worker run') %s;;\n'worker proxy') %s;;\n*) exit 1;;\nesac\n",
			run, proxy))
		previous := *controller.State.Sessions.Index(id)
		restarted, err := store.RunAdmitted(ctx, admission, id, func(ctx context.Context) (bool, error) {
			operation := SourceRecoveryOperation(&previous)
			return controller.restartRetainedMoveSource(ctx, admission, &operation, &previous, executor)
		})
		requireNoError(t, err)
		if !restarted {
			t.Fatal("the source was not restarted")
		}
		if !teExists(marker) {
			t.Fatal("the source is restarted only after the worker exits")
		}
		if got := controller.State.Sessions.Index(id).State; got != core.SessionStateRunning {
			t.Fatalf("state = %v, want Running", got)
		}
	}
}
