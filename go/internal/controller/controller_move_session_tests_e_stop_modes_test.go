// The modes of `recover_move_source_stop_fences_pending_worker_quiescence`
// of mj-controller/src/controller/move_session/tests.rs that end in a branch of
// their own (Rust lines 4957-5485); the test itself is in
// controller_move_session_tests_e_stop_test.go.

package controller

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/profilecatalog"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// The `handoff_wait` and `handoff_readmission` modes: a daemon handoff
// interrupts the stalled relay probe, or refuses to readmit the Move.
func (s *teSourceStop) handoff() {
	t, mode, id, root := s.t, s.mode, s.id, s.root
	controller, channels := &s.controller, s.channels
	operation, admission := &s.operation, &s.admission
	probe := &teHandoffProbe{t: t, refuse: mode == "handoff_readmission"}
	var err error
	if mode == "handoff_wait" {
		requireNoError(t, channels.Targets.Send([]sessiontypes.RelaySessionTarget{}))
		teWaitForActorGone(t, s.ctx, channels, id)
		started := time.Now()
		stop := make(chan struct{})
		defer close(stop)
		go func() {
			for !probe.active.Load() {
				select {
				case <-stop:
					return
				case <-time.After(time.Millisecond):
				}
			}
			probe.shutdown.Store(true)
		}()
		_, err = teTimeout(t, time.Second, "handoff must interrupt the stalled relay probe", func(ctx context.Context) (struct{}, error) {
			return struct{}{}, controller.recoverMoveSourceStop(ctx, admission, operation, probe, &channels.Control)
		})
		if elapsed := time.Since(started); elapsed >= time.Second {
			t.Fatalf("handoff must interrupt the stalled relay probe: took %v", elapsed)
		}
	} else {
		err = controller.recoverMoveSourceStop(s.ctx, admission, operation, probe, &channels.Control)
	}
	if err == nil {
		t.Fatal("the source stop succeeded")
	}
	want := "handoff closed admission"
	if mode == "handoff_wait" {
		want = "handed off"
	}
	if text := alternateErrorText(err); !strings.Contains(text, want) {
		t.Fatalf("%s does not contain %q", text, want)
	}
	if got := probe.began.Load(); got != 1 {
		t.Fatalf("began = %d, want 1", got)
	}
	if got := probe.ended.Load(); got != 1 {
		t.Fatalf("ended = %d, want 1", got)
	}
	if probe.active.Load() {
		t.Fatal("the resumable work is still open")
	}
	if got := controller.State.Sessions.Index(id).State; got != core.SessionStateClosing {
		t.Fatalf("state = %v, want Closing", got)
	}
	if !teExists(filepath.Join(root, core.WorkerSuspendAccepted)) {
		t.Fatal("the accepted record is gone")
	}
	if teExists(filepath.Join(root, core.WorkerSuspendRequest)) {
		t.Fatal("a request was recorded")
	}
}

// teDrainingChild is the process of the `late_disconnect` mode that stands
// for a worker still draining after the suspend request.
type teDrainingChild struct {
	t    *testing.T
	done chan struct{}
	err  error
}

// Rust: `Child::try_wait` is some.
func (c *teDrainingChild) exited() bool {
	select {
	case <-c.done:
		return true
	default:
		return false
	}
}

// Rust: `Child::wait().unwrap()`. An exit status is not an error here.
func (c *teDrainingChild) wait() {
	c.t.Helper()
	<-c.done
	var exit *exec.ExitError
	if c.err != nil && !errors.As(c.err, &exit) {
		c.t.Fatal(c.err)
	}
}

func (s *teSourceStop) startDrainingWorker() *teDrainingChild {
	t, root := s.t, s.root
	command := exec.Command("sh", "-c",
		"n=0; while [ ! -e \"$1\" ] && [ \"$n\" -lt 200 ]; do n=$((n+1)); sleep 0.05; done",
		"sh", filepath.Join(root, "test-drain-release"))
	requireNoError(t, core.SpawnChild(command))
	child := &teDrainingChild{t: t, done: make(chan struct{})}
	go func() {
		child.err = command.Wait()
		close(child.done)
	}()
	stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", command.Process.Pid))
	requireNoError(t, err)
	text := string(stat)
	closing := strings.LastIndex(text, ")")
	if closing < 0 {
		t.Fatalf("no command name in %q", text)
	}
	fields := strings.Fields(text[closing+1:])
	if len(fields) <= 19 {
		t.Fatalf("short stat line %q", text)
	}
	start, err := strconv.ParseUint(fields[19], 10, 64)
	requireNoError(t, err)
	requireNoError(t, core.WorkerSuspendWrite(root, "test-draining-worker.json", core.WorkerIdentity{
		Pid:   uint32(command.Process.Pid),
		Start: start,
	}))
	go func() {
		request := filepath.Join(root, core.WorkerSuspendRequest)
		deadline := time.Now().Add(10 * time.Second)
		for !teExists(request) {
			if time.Now().After(deadline) {
				t.Error("the suspend request never appeared")
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		time.Sleep(300 * time.Millisecond)
		if err := os.WriteFile(filepath.Join(root, "test-drain-release"), []byte("release"), 0o666); err != nil {
			t.Error(err)
		}
	}()
	requireNoError(t, os.WriteFile(filepath.Join(root, "test-arm-disconnect"), []byte("armed"), 0o666))
	return child
}

// The `retry_stale` mode: a retained source that stops before the capture is
// restarted and its stale checkpoint does not become this Move's capture.
func (s *teSourceStop) retryStale() {
	t, id, root := s.t, s.id, s.root
	controller, channels := &s.controller, s.channels
	operation, admission := &s.operation, &s.admission
	controller.Config.Targets["removed-local"] = core.TargetTemplateLocalBare{}
	marker := filepath.Join(root, "source-restarted")
	proxy := LatchRelayProxyCommand(filepath.Join(s.dataDirectory(), "relay"))
	run, proxy := teRestartGate(t, root, proxy, false)
	core.InstallFakeWorker(root, "hel", teRestartScript(
		fmt.Sprintf("if [ -e '%s' ]; then echo alive; else echo dead; fi", marker),
		run,
		proxy,
	))
	operation.CancellationRequested = false
	if controller.State.Sessions.Index(id).Checkpoint == nil {
		t.Fatal("the source starts with a stale checkpoint")
	}
	generation, err := store.LoadSuspendGeneration(id)
	requireNoError(t, err)
	if generation != nil {
		t.Fatal("the session has a suspend generation")
	}
	err = controller.ExecuteMove(s.ctx, admission, operation, nil, &teStopBeforeCapture{}, &channels.Control, MoveSourceRelay{}, LifecycleWorker{})
	if err == nil {
		t.Fatal("the Move succeeded")
	}
	if text := alternateErrorText(err); !strings.Contains(text, "fresh capture required") {
		t.Fatalf("%s", text)
	}
	if !teExists(marker) {
		t.Fatal("retained source must be restarted")
	}
	if got := controller.State.Sessions.Index(id).State; got != core.SessionStateRunning {
		t.Fatalf("state = %v, want Running", got)
	}
	if operation.Checkpoint != nil {
		t.Fatal("old session checkpoint must not become this Move's capture")
	}
	if operation.CheckpointRetained() {
		t.Fatal("the Move retains a checkpoint")
	}
}

// The `dead_cancelled` and `live_disconnected` modes: a dead source restarts
// when its cancelled Move is recovered, and a live one is never replaced.
func (s *teSourceStop) deadOrLive() {
	t, mode, id, root := s.t, s.mode, s.id, s.root
	controller, channels := &s.controller, s.channels
	operation, admission := &s.operation, &s.admission
	executor := core.ProcessExecutor{}
	marker := filepath.Join(root, "source-restarted")
	proxy := LatchRelayProxyCommand(filepath.Join(s.dataDirectory(), "relay"))
	live := mode == "live_disconnected"
	run := fmt.Sprintf("touch '%s'", marker)
	if !live {
		run, proxy = teRestartGate(t, root, proxy, false)
	}
	liveWord := "false"
	if live {
		liveWord = "true"
	}
	script := teRestartScript(
		fmt.Sprintf("if %s || [ -e '%s' ]; then echo alive; else echo dead; fi", liveWord, marker),
		run,
		proxy,
	)
	if live {
		core.InstallScriptOnlyFake(root, "hel", script)
		requireNoError(t, os.WriteFile(filepath.Join(root, "launch.json"), teLaunchJSON(t, id), 0o666))
	} else {
		core.InstallFakeWorker(root, "hel", script)
	}
	probe, err := originDeltaSuspendLoad(controller, id, executor)
	requireNoError(t, err)
	liveMode, present, err := probe.liveWorkerMode(executor)
	requireNoError(t, err)
	if live {
		if !present || liveMode != core.WorkerRunModeHarness {
			t.Fatalf("live worker mode = %v, %v", liveMode, present)
		}
	} else if present {
		t.Fatalf("live worker mode = %v, want none", liveMode)
	}
	requireNoError(t, channels.Targets.Send([]sessiontypes.RelaySessionTarget{}))
	teWaitForActorGone(t, s.ctx, channels, id)
	if live {
		_, err := teTimeout(t, 15*time.Second, "recover_move_source_stop", func(ctx context.Context) (struct{}, error) {
			return struct{}{}, controller.recoverMoveSourceStop(ctx, admission, operation, executor, &channels.Control)
		})
		if err == nil {
			t.Fatal("the source stop succeeded")
		}
		if alternateErrorText(err) == "" {
			t.Fatal("the error is empty")
		}
		if got := controller.State.Sessions.Index(id).State; got != core.SessionStateClosing {
			t.Fatalf("state = %v, want Closing", got)
		}
		if teExists(marker) {
			t.Fatal("live worker must never be replaced")
		}
		if !teExists(filepath.Join(root, core.WorkerSuspendAccepted)) {
			t.Fatal("the accepted record is gone")
		}
		return
	}
	controller.Config.Targets["removed-local"] = core.TargetTemplateLocalBare{}
	message := "source stop was interrupted"
	operation.Error = &message
	requireNoError(t, store.SaveMoveOperation(operation))
	outcome, err := teTimeout(t, 15*time.Second, "recover_move_managed_controlled", func(ctx context.Context) (core.MoveOutcome, error) {
		return controller.RecoverMoveManagedControlled(ctx, admission, *operation, executor, &channels.Control, LifecycleWorker{})
	})
	requireNoError(t, err)
	if outcome.Outcome != "cancelled" {
		t.Fatalf("outcome = %+v", outcome)
	}
	if got := controller.State.Sessions.Index(id).State; got != core.SessionStateRunning {
		t.Fatalf("state = %v, want Running", got)
	}
	if !teExists(marker) {
		t.Fatal("dead source must restart")
	}
	if teExists(filepath.Join(root, core.WorkerSuspendAccepted)) {
		t.Fatal("the accepted record survived")
	}
	saved, err := store.LoadMoveOperation(id)
	requireNoError(t, err)
	if saved == nil || !saved.IsResolved() {
		t.Fatalf("the Move is not resolved: %+v", saved)
	}
}

// The modes whose Move is finished with an unreadable stop: the Move is
// interrupted, refuses a new Move while the stop is reconciled, and the
// reconciliation then settles it.
func (s *teSourceStop) reconcile() {
	t, mode, id, root := s.t, s.mode, s.id, s.root
	controller, channels := &s.controller, s.channels
	operation, admission := &s.operation, &s.admission
	ctx := s.ctx
	executor := core.ProcessExecutor{}
	cancelledMode := strings.HasSuffix(mode, "cancelled")
	operation.CancellationRequested = cancelledMode
	requireNoError(t, store.SaveMoveOperation(operation))
	outcome, err := controller.FinishMoveResult(
		operation,
		async.Result[struct{}]{Err: errors.New("stop readback unavailable")},
		executor,
	)
	requireNoError(t, err)
	if outcome.Outcome != "interrupted" {
		t.Fatalf("outcome = %+v", outcome)
	}
	if operation.Phase != core.MovePhaseCapturing {
		t.Fatalf("phase = %v, want Capturing", operation.Phase)
	}
	if got := controller.State.Sessions.Index(id).State; got != core.SessionStateClosing {
		t.Fatalf("state = %v, want Closing", got)
	}
	catalog := profilecatalog.NewProfileCatalog(context.Background())
	_, refusal := controller.PrepareMoveSessionControlled(ctx, catalog, operation.Selection, executor, nil)
	if refusal == nil {
		t.Fatal("a Move was prepared while the source stop is reconciled")
	}
	if text := alternateErrorText(refusal); !strings.Contains(text, "source stop is still being reconciled") {
		t.Fatalf("%s", text)
	}
	if strings.HasPrefix(mode, "recorded") || mode == "restart_failure" {
		controller.Config.Targets["removed-local"] = core.TargetTemplateLocalBare{}
		marker := filepath.Join(root, "source-restarted")
		proxy := LatchRelayProxyCommand(filepath.Join(s.dataDirectory(), "relay"))
		var run string
		liveness := fmt.Sprintf("if [ -e '%s' ]; then echo alive; else echo dead; fi", marker)
		if mode == "restart_failure" {
			proxy, run, liveness = "exit 1", "exit 1", "exit 1"
		} else {
			run, proxy = teRestartGate(t, root, proxy, mode == "recorded_cancel_during_restart")
		}
		core.InstallFakeWorker(root, "hel", teRestartScript(liveness, run, proxy))
	}
	if mode == "restart_failure" {
		clear(controller.Config.Profiles)
	}
	cancelled := new(atomic.Bool)
	cancellable := core.NewCancellableProcessExecutor(cancelled)
	var canceller chan error
	if mode == "recorded_cancel_during_restart" {
		canceller = make(chan error, 1)
		marker := filepath.Join(root, "source-restarted")
		go func() {
			deadline := time.Now().Add(10 * time.Second)
			for !teExists(marker) && time.Now().Before(deadline) {
				time.Sleep(time.Millisecond)
			}
			if !teExists(marker) {
				canceller <- errors.New("restart did not begin")
				return
			}
			cancelled.Store(true)
			canceller <- os.WriteFile(filepath.Join(root, "restart-gate"), []byte("ready\n"), 0o600)
		}()
	}
	recovered, err := teTimeout(t, 15*time.Second, mode+": source-stop reconciliation must finish", func(ctx context.Context) (core.MoveOutcome, error) {
		return controller.RecoverMoveManagedControlled(ctx, admission, *operation, cancellable, &channels.Control, LifecycleWorker{})
	})
	requireNoError(t, err)
	if canceller != nil {
		requireNoError(t, <-canceller)
	}
	if mode == "restart_failure" {
		if recovered.Outcome != "interrupted" {
			t.Fatalf("mode=%s outcome=%+v state=%v", mode, recovered, controller.State.Sessions.Index(id).State)
		}
		if got := controller.State.Sessions.Index(id).State; got != core.SessionStateClosing {
			t.Fatalf("state = %v, want Closing", got)
		}
		saved, err := store.LoadMoveOperation(id)
		requireNoError(t, err)
		if saved == nil {
			t.Fatal("the Move was not saved")
		}
		if saved.RecoverySession != nil {
			t.Fatal("the Move recorded a recovery session")
		}
		return
	}
	settled := cancelledMode || mode == "recorded_cancel_during_restart"
	want := "failed"
	if settled {
		want = "cancelled"
	}
	if recovered.Outcome != want {
		t.Fatalf("outcome = %q, want %q", recovered.Outcome, want)
	}
	if got := controller.State.Sessions.Index(id).State; got != core.SessionStateRunning {
		t.Fatalf("state = %v, want Running", got)
	}
	saved, err := store.LoadMoveOperation(id)
	requireNoError(t, err)
	if saved == nil {
		t.Fatal("the Move was not saved")
	}
	if settled {
		if !saved.IsResolved() {
			t.Fatal("the cancelled Move is not resolved")
		}
		superseded, err := controller.SettleSupersededMoveForClose(
			ctx,
			admission,
			id,
			executor,
			&channels.Control,
			nil,
			SuspendSettlementSuspend,
		)
		requireNoError(t, err)
		if superseded {
			t.Fatal("a resolved Move was settled as superseded")
		}
	}
	destinationHome := filepath.Join(root, "destination-home")
	requireNoError(t, os.MkdirAll(destinationHome, 0o777))
	controller.Config.Profiles["destination"] = core.NewHarnessProfile(core.HarnessKindCodex, destinationHome)
	controller.Config.Targets["local-bare"] = core.TargetTemplateLocalBare{}
	if _, err := controller.PrepareMoveSessionControlled(ctx, catalog, saved.Selection, executor, nil); err != nil {
		t.Fatalf("the restored source must admit an ordinary Move: %s", alternateErrorText(err))
	}
}
