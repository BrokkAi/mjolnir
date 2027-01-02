package controller

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	acpschema "github.com/BrokkAi/acp-go/schema"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

// scopeExecutor runs real commands. It ends the first daemon's work as soon as
// its worker is launched (interrupt), and refuses to start the harness that a
// refused capture restores, which this fixture does not have.
type scopeExecutor struct {
	teProcessBase
	id            string
	interrupt     context.CancelFunc
	probeCommands *[]string
	// refuseStart refuses every start, for a rollback with no refused capture.
	refuseStart bool
	hold        workerBootHold
}

// workerBootHold keeps the first daemon's replacement worker booting, alive but
// without its control socket, until the next daemon waits for it.
type workerBootHold interface {
	// AdmissionYielded reports each time an executor gives up or takes back the
	// daemon's upgrade admission.
	AdmissionYielded(yielded bool) error
	HoldsUpgradeAdmission() bool
	// Release lets the worker go on once the daemon waits without admission.
	// It fails if the daemon does not do that.
	Release(ctx context.Context) error
}

var errScopeHarnessStart = errors.New("the fixture has no harness to restore")

const (
	scopeStop  = "stop Mjolnir worker daemon"
	scopeStart = "start detached Mjolnir worker"
)

func (e scopeExecutor) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	start := command.Purpose == scopeStart
	if start || e.probeCommands != nil && command.Purpose == scopeStop {
		move, err := store.LoadMoveOperation(e.id)
		if err != nil {
			return core.CommandOutput{}, err
		}
		if e.probeCommands != nil && move != nil && move.SourceCheckpointOnly {
			*e.probeCommands = append(*e.probeCommands, command.Purpose)
		}
		if start && (e.refuseStart || move != nil && move.Error != nil) {
			return core.CommandOutput{}, errScopeHarnessStart
		}
	}
	output, err := e.teProcessBase.Execute(command)
	if start && e.interrupt != nil {
		e.interrupt()
	}
	return output, err
}

func (e scopeExecutor) HoldsUpgradeAdmission() bool {
	return e.hold == nil || e.hold.HoldsUpgradeAdmission()
}

func (e scopeExecutor) BeginResumableWork() error {
	if e.hold != nil {
		return e.hold.AdmissionYielded(true)
	}
	return nil
}

func (e scopeExecutor) EndResumableWork(string) error {
	if e.hold != nil {
		return e.hold.AdmissionYielded(false)
	}
	return nil
}

// A worker started while Move probes its source has no capture scope, so it
// never checked who holds the checkout. The next daemon must not capture from
// it, but can inspect it for rollback or finish a close it already accepted.
func TestCaptureNeverReusesAWorkerThatDidNotCheckItsScope(t *testing.T) { //nolint:tparallel // the child runs serially with process-global state; only its parent runs subtests in parallel
	skipLocalBareOnWindows(t)
	runCaptureScopeModes(t, []string{"outside_holder", "no_holder", "unsettled_restart", "sealed", "rollback_probe"}, nil)
}

// runCaptureScopeModes runs each mode in its own process. holdBoot, when set,
// keeps the first daemon's replacement worker booting.
func runCaptureScopeModes(t *testing.T, modes []string, holdBoot func(t *testing.T, root string) workerBootHold) {
	const child = "MJ_TEST_CAPTURE_SCOPE_CHILD"
	if !teInChild(t, child, modes, func(test *targets.IsolatedTest, _ string, _ string) {
		test.Env("MJ_WORKER_BINARY", core.TestWorkerExecutable())
	}) {
		return
	}
	mode := os.Getenv(child)
	// The first daemon hands off before its restarted worker is ready.
	unsettled := mode == "unsettled_restart" || holdBoot != nil
	installIsolatedWriter(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	id := core.LatchRelaySession
	data := os.Getenv("MJ_DATA_DIR")
	root := filepath.Join(data, "workers", id)
	profile := filepath.Join(data, "profile")
	source := filepath.Join(data, "source")
	checkout := filepath.Join(source, ".mj", "clones", id)
	for _, directory := range []string{root, profile, filepath.Dir(checkout)} {
		requireNoError(t, os.MkdirAll(directory, 0o777))
	}
	requireNoError(t, os.Rename(CommittedRepository(t), checkout))
	NetworkRemoteFor(t, checkout)

	config := seedCaptureWorker(t, root, id, profile)
	session := store.CheckpointTestSession(id)
	if mode == "booting_restart" {
		// Only the booting worker knows which native session its journal recovered.
		session.NativeSessionID = nil
	}
	session.TargetTemplateID = "local"
	session.NoProjectMemory = true
	session.State = core.SessionStateClosing
	session.Checkpoint = nil
	session.ProjectDirectory = &checkout
	session.ManagedWorktree = &core.ManagedWorktree{
		SourceRepository: source, SourceProjectDirectory: source, WorktreeRoot: checkout, Branch: "master",
		Kind: core.ManagedCheckoutKindClone, Target: core.ManagedWorktreeTargetLocal{},
	}
	session.Target = core.TargetLocatorLocalBare{WorkerRoot: root}
	requireNoError(t, store.SaveSession(&session))
	state := core.NewStateState()
	state.EnvironmentOwners.Insert(id, id)
	state.Sessions.Insert(id, session)
	controller := Controller{Config: config, State: state}
	operation := SourceRecoveryOperation(&session)
	operation.Selection.TargetTemplateID = ctlStr("local")
	operation.AcknowledgeInterruption = true
	requireNoError(t, store.SaveMoveOperation(&operation))

	backend := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: root}
	daemon := captureWorkerManager(t, ctx, backend, id, func(_ string, repositories *[]core.SyncRepository) (sessionruntime.SyncInputs, error) {
		if repositories == nil {
			return sessionruntime.SyncInputsFromRepositories(nil), nil
		}
		return sessionruntime.SyncInputsFromRepositories(*repositories), nil
	})
	liveWorker := func() (string, *core.SuspendCapture) {
		t.Helper()
		pid, err := os.ReadFile(filepath.Join(root, core.WorkerPIDFile))
		requireNoError(t, err)
		launch, err := (&originDeltaSuspend{sessionID: id, backend: backend, root: root}).liveWorkerLaunch(core.ProcessExecutor{})
		requireNoError(t, err)
		if launch == nil || launch.RunMode != core.WorkerRunModeCheckpointOnly {
			t.Fatalf("no live checkpoint-only worker: %+v", launch)
		}
		return strings.TrimSpace(string(pid)), launch.SuspendCapture
	}

	// The first daemon probes the source, then hands off.
	firstWorker := controller.PrepareCheckpointWorker(id, &operation.OperationID, core.ProcessExecutor{})
	defer firstWorker.Close()
	first := daemon()
	admission := store.SessionAdmission(id)
	var probeCommands []string
	probe := scopeExecutor{id: id, probeCommands: &probeCommands}
	var hold workerBootHold
	if holdBoot != nil {
		hold = holdBoot(t, root)
	}
	probeCtx, interrupt := context.WithCancel(WithCheckpointWorker(ctx, id, firstWorker))
	defer interrupt()
	if unsettled {
		probe.interrupt = interrupt
	}
	var relay MoveSourceRelay
	err := controller.prepareMoveSourceCheckpoint(probeCtx, &admission, id, probe, &first.Control, &operation, &relay, nil, nil)
	if !slices.Equal(probeCommands, []string{scopeStop, scopeStart}) {
		t.Fatalf("probe commands with durable SourceCheckpointOnly: %v (prepare: %v)", probeCommands, err)
	}
	saved, loadErr := store.LoadMoveOperation(id)
	requireNoError(t, loadErr)
	if saved == nil || !saved.SourceCheckpointOnly {
		t.Fatalf("lost SourceCheckpointOnly after the probe: %+v", saved)
	}
	pending, loadErr := store.LoadWorkerRestart(id)
	requireNoError(t, loadErr)
	if unsettled {
		if err == nil || pending == nil {
			t.Fatalf("the first daemon settled its worker restart: %v, %+v", err, pending)
		}
	} else {
		requireNoError(t, err)
		if pending != nil {
			t.Fatalf("the worker restart is still pending: %+v", pending)
		}
	}
	if mode == "sealed" {
		relay.Drop()
		relay, err = moveSourceRelayLease(ctx, &admission, &first.Control, id)
		requireNoError(t, err)
		connection := controllerRelayLeaseConnectionMut(&relay.v0)
		_, err = connection.Submit(ctx, "seal-barrier", core.RelayCommandBeginCheckpoint{})
		requireNoError(t, err)
		ready, err := waitForCheckpointBarrier(ctx, connection, id, "seal-barrier", 10*time.Second, interruptWhileRunning, core.HarnessKindCodex)
		requireNoError(t, err)
		_, err = connection.Submit(ctx, "seal-close", core.RelayCommandClose{
			BarrierCommandID: "seal-barrier", Expected: *ready.Operational.Get().CheckpointReady,
		})
		requireNoError(t, err)
	}
	relay.Drop()
	admission.Release()
	requireNoError(t, first.Shutdown.Shutdown(ctx))

	// Rollback must leave a borrower's process in the checkout. Other
	// cases use an unrelated process with no session marker.
	holder := exec.Command("sleep", "300")
	holder.Env = []string{"PATH=" + os.Getenv("PATH")}
	var borrower string
	if mode == "rollback_probe" {
		borrower, err = core.NewSessionID()
		requireNoError(t, err)
		holder.Env = append(holder.Env, "MJ_SESSION_ID="+borrower)
		holder.Dir = checkout
	} else if mode == "outside_holder" || mode == "sealed" {
		holder.Dir = checkout
	}
	requireNoError(t, core.SpawnChild(holder))
	defer func() {
		_ = holder.Process.Kill()
		_ = holder.Wait()
	}()

	secondWorker := controller.PrepareCheckpointWorker(id, &operation.OperationID, core.ProcessExecutor{})
	defer secondWorker.Close()
	ctx = WithCheckpointWorker(ctx, id, secondWorker)
	second := daemon()
	admission = store.SessionAdmission(id)
	executor := scopeExecutor{id: id}
	if mode == "sealed" || mode == "rollback_probe" {
		probed, _ := liveWorker()
		attempt, err := loadMoveSuspend(&controller, id, executor)
		requireNoError(t, err)
		if borrower != "" {
			attempt.childSessions = []string{borrower}
		}
		requireNoError(t, attempt.accept(executor, false, false))
		if mode == "rollback_probe" {
			requireNoError(t, attempt.recordRestart(ErrCloseCancelledBeforeCommit, executor))
		}
		_, err = store.RunAdmitted(ctx, &admission, id, func(ctx context.Context) (struct{}, error) {
			lease, err := attempt.startWorker(ctx, &controller, &admission, id, executor.teProcessBase, &second.Control, core.WorkerRunModeCheckpointOnly, false, false)(ctx)
			if err != nil {
				return struct{}{}, err
			}
			defer controllerRelayLeaseRelease(lease)
			if mode == "rollback_probe" {
				_, err := controllerRelayLeaseSyncSnapshot(ctx, &lease)
				return struct{}{}, err
			}
			return struct{}{}, waitForRelayClosed(ctx, controllerRelayLeaseConnectionMut(&lease))
		})
		requireNoError(t, err)
		if pid, scope := liveWorker(); pid != probed || scope != nil {
			t.Fatalf("the probe worker %s was replaced by %s with %+v", probed, pid, scope)
		}
		if err := holder.Process.Signal(syscall.Signal(0)); err != nil {
			t.Fatalf("inspecting the relay stopped a checkout process: %v", err)
		}
		requireNoError(t, second.Shutdown.Shutdown(ctx))
		return
	}

	if !unsettled {
		if _, scope := liveWorker(); scope != nil {
			t.Fatalf("the probe worker has a capture scope: %+v", scope)
		}
	}
	requireNoError(t, controller.recoverMoveSourceStop(ctx, &admission, &operation, executor, &second.Control))
	if hold != nil {
		launch, err := (&originDeltaSuspend{sessionID: id, backend: backend, root: root}).liveWorkerLaunch(core.ProcessExecutor{})
		requireNoError(t, err)
		if _, statErr := os.Stat(filepath.Join(root, "control.sock")); launch == nil || !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("the replacement is not booting: %+v, control.sock: %v", launch, statErr)
		}
		executor.hold = hold
		releaseCtx, stop := context.WithCancel(ctx)
		released := make(chan error, 1)
		go func() { released <- hold.Release(releaseCtx) }()
		defer func() {
			stop()
			requireNoError(t, <-released)
			if !executor.HoldsUpgradeAdmission() {
				t.Error("daemon did not reacquire upgrade admission")
			}
		}()
	}
	if mode == "booting_rollback" {
		executor.refuseStart = true
		previous := *controller.State.Sessions.Index(id)
		_, err := store.RunAdmitted(ctx, &admission, id, func(ctx context.Context) (bool, error) {
			return controller.restartRetainedMoveSource(ctx, &admission, &operation, &previous, executor)
		})
		if !errors.Is(err, errScopeHarnessStart) {
			t.Fatalf("the rollback did not reach the harness start: %v", err)
		}
		requireNoError(t, second.Shutdown.Shutdown(ctx))
		return
	}
	_, err = controller.suspendSessionForMove(ctx, &admission, id, executor, &second.Control, &operation,
		SourceTargetDispositionRetainForInPlaceSwap, MoveSourceRelay{})
	pinned, loadErr := store.LoadSuspendGeneration(id)
	requireNoError(t, loadErr)
	if mode == "outside_holder" {
		if err == nil || pinned != nil {
			t.Fatalf("captured %+v while an unrelated process held the checkout: %v", pinned, err)
		}
		refusal, readErr := store.LoadMoveOperation(id)
		requireNoError(t, readErr)
		if refusal == nil || refusal.Error == nil ||
			!strings.Contains(*refusal.Error, "cannot prove these processes belong to this session") ||
			!strings.Contains(*refusal.Error, strconv.Itoa(holder.Process.Pid)) {
			t.Fatalf("the refusal does not name the holder %d: %+v (%v)", holder.Process.Pid, refusal, err)
		}
		if err := holder.Process.Signal(syscall.Signal(0)); err != nil {
			t.Fatalf("the refused capture stopped the unrelated process: %v", err)
		}
	} else {
		requireNoError(t, err)
		if pinned == nil {
			t.Fatal("no capture was pinned")
		}
		if mode == "booting_restart" {
			saved, err := store.LoadMoveOperation(id)
			requireNoError(t, err)
			if saved == nil || saved.RecoverySession == nil || optionalString(saved.RecoverySession.NativeSessionID) != "native-session" {
				t.Fatal("the sealed Move source lost the native session recovered from the worker journal")
			}
		}
		// Capture stops the worker; its settings remain.
		launch, _, err := readLaunchConfig(&backend, id, root, executor)
		requireNoError(t, err)
		accepted, present, err := core.WorkerSuspendRead[core.SuspendCapture](root, core.WorkerSuspendAccepted)
		requireNoError(t, err)
		if !present || launch.SuspendCapture == nil || !launch.SuspendCapture.Equal(accepted) {
			t.Fatalf("captured from a worker started with %+v, accepted %+v", launch.SuspendCapture, accepted)
		}
	}
	requireNoError(t, second.Shutdown.Shutdown(ctx))
}

func seedCaptureWorker(t *testing.T, root, id, profile string) core.Config {
	t.Helper()
	seed, err := worker.DurableRelayOpen(root, id, "1.0.0")
	requireNoError(t, err)
	_, err = seed.RecordObservation(core.RelayObservationSessionOpened{NativeSessionID: "native-session", Resumed: true})
	requireNoError(t, err)
	_, err = seed.RecordObservation(core.RelayObservationSessionConfigured{ConfigOptions: []acpschema.SessionConfigOption{}})
	requireNoError(t, err)
	seed.Shutdown()
	config, _, err := core.ConfigUpdate(func(config *core.Config) (struct{}, error) {
		config.Profiles["codex"] = core.NewHarnessProfile(core.HarnessKindCodex, profile)
		config.Targets["local"] = core.TargetTemplateLocalBare{}
		return struct{}{}, nil
	})
	requireNoError(t, err)
	return config
}

func captureWorkerManager(t *testing.T, ctx context.Context, backend core.TargetsTargetLocator, id string, provider sessionruntime.SyncRepositoryProvider) func() *sessionruntime.SessionManagerChannels {
	t.Helper()
	t.Cleanup(func() {
		plan, err := targets.StopWorkerPlan(&backend, id, "stop the capture scope test worker")
		requireNoError(t, err)
		_, err = plan.Execute(core.ProcessExecutor{}, workerstaging.ControlWorker{})
		requireNoError(t, err)
	})
	reconnect, err := targets.ReconnectPlan(&backend, id)
	requireNoError(t, err)
	return func() *sessionruntime.SessionManagerChannels {
		channels, err := sessionruntime.SpawnSessionManager(ctx)
		requireNoError(t, err)
		channels.Control.InstallSyncRepositoryProvider(provider)
		requireNoError(t, channels.Targets.Send([]sessiontypes.RelaySessionTarget{{SessionID: id, Spec: reconnect.Commands[0]}}))
		_, err = channels.Control.WaitForSession(ctx, id, 10*time.Second)
		requireNoError(t, err)
		return channels
	}
}

// sourceProbeExecutor stands in for the host's liveness probe and counts the
// resumable intervals and every other command a decision runs.
type sourceProbeExecutor struct {
	teProcessBase
	liveness      core.CommandOutput
	livenessErr   error
	readmitErr    error
	began, ended  int
	others        []string
	livenessCalls int
}

func (e *sourceProbeExecutor) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	if command.Purpose == "probe Mjolnir worker daemon liveness" {
		e.livenessCalls++
		return e.liveness, e.livenessErr
	}
	e.others = append(e.others, command.Purpose)
	return core.CommandOutput{}, errors.New("unexpected command " + command.Purpose)
}

func (e *sourceProbeExecutor) BeginResumableWork() error { e.began++; return nil }

func (e *sourceProbeExecutor) EndResumableWork(string) error { e.ended++; return e.readmitErr }

// Without a lease, only death or a worker that cannot start its harness
// permits checkpoint-only replacement. Reuse a direct observation if present.
func TestUnleasedMoveSourceRecoversOnlyFromADeadOrHarnesslessWorker(t *testing.T) {
	ctx := t.Context()
	errReadmit := errors.New("admission was not regained")
	snapshot := func(state core.RelayOperationalState) *core.ManagedSessionSnapshot {
		return &core.ManagedSessionSnapshot{Operational: core.NewSharedSnapshot(state)}
	}
	alive := core.CommandOutput{Stdout: []byte("alive\n")}
	dead := core.CommandOutput{Stdout: []byte("dead\n")}
	for _, test := range []struct {
		name                        string
		observed                    *core.ManagedSessionSnapshot
		liveness                    core.CommandOutput
		livenessErr, readmitErr     error
		checkpointOnly, unreachable bool
		wantRefusal                 bool
	}{
		{name: "confirmed dead", liveness: dead},
		{name: "live checkpoint-only over status", liveness: alive, checkpointOnly: true},
		{name: "observed checkpoint-only", observed: snapshot(core.RelayOperationalState{CheckpointOnly: true})},
		{name: "observed failed preparation", observed: snapshot(core.RelayOperationalState{
			HarnessPreparation: core.HarnessPreparationFailed{Step: "install", Error: "unavailable"},
		})},
		{name: "observed unknown state", observed: &core.ManagedSessionSnapshot{}, wantRefusal: true},
		{name: "observed closing", observed: snapshot(core.RelayOperationalState{Execution: core.RelayExecutionStateClosing}), wantRefusal: true},
		{name: "observed closed", observed: snapshot(core.RelayOperationalState{Execution: core.RelayExecutionStateClosed}), wantRefusal: true},
		{name: "observed ready", observed: snapshot(core.RelayOperationalState{NativeSessionID: ctlStr("native")}), wantRefusal: true},
		{name: "observed starting", observed: snapshot(core.RelayOperationalState{ACPReady: new(false)}), wantRefusal: true},
		{name: "observed preparing", observed: snapshot(core.RelayOperationalState{
			HarnessPreparation: core.HarnessPreparationPreparing{Step: "install", SinceMs: 1},
		}), wantRefusal: true},
		{name: "host says starting", liveness: core.CommandOutput{Stdout: []byte("starting\n")}, wantRefusal: true},
		{name: "unknown liveness", livenessErr: errors.New("probe failed"), wantRefusal: true},
		{name: "liveness command failed", liveness: core.CommandOutput{Status: 1, Stdout: []byte("dead\n")}, wantRefusal: true},
		{name: "alive but unreachable over status", liveness: alive, unreachable: true, wantRefusal: true},
		{name: "healthy live worker", liveness: alive, wantRefusal: true},
		// A dead worker is recovered only while the daemon holds admission again.
		{name: "dead but not readmitted", liveness: dead, readmitErr: errReadmit},
	} {
		t.Run(test.name, func(t *testing.T) {
			// Route liveness through the executor on every host, including
			// Windows where a missing local root answers without a command.
			const root = "/remote/worker"
			backend := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: &core.SshTarget{Destination: "probe.example"}}
			relayRoot := t.TempDir()
			reconnect := LatchRelayTarget(relayRoot, nil, ReleaseSupportSupported, false).Spec
			if test.checkpointOnly {
				// A checkpoint-only worker opens the journal a harness worker left.
				seed, err := worker.DurableRelayOpen(relayRoot, core.LatchRelaySession, "1.0.0")
				requireNoError(t, err)
				_, err = seed.RecordObservation(core.RelayObservationSessionOpened{NativeSessionID: "native-session", Resumed: true})
				requireNoError(t, err)
				seed.Shutdown()
				reconnect.Env[core.LatchCheckpointOnly] = "1"
			}
			if test.unreachable {
				// The test binary exits without a relay handshake.
				reconnect = core.NewCommandSpec(os.Args[0], []string{"-test.run=^$"})
			}
			executor := &sourceProbeExecutor{liveness: test.liveness, livenessErr: test.livenessErr, readmitErr: test.readmitErr}
			err := requireUnleasedSourceRepair(ctx, executor, &backend, core.LatchRelaySession, root, &reconnect, test.observed)
			switch {
			case test.readmitErr != nil:
				if !errors.Is(err, test.readmitErr) {
					t.Fatalf("error = %v, want %v", err, test.readmitErr)
				}
			case test.wantRefusal:
				if refusal, ok := core.RefusalOf(err); !ok || refusal.IsFinal() {
					t.Fatalf("error = %v, want a nonfinal refusal", err)
				}
			default:
				requireNoError(t, err)
			}
			wantProbes := 0
			if test.observed == nil {
				wantProbes = 1
			}
			if executor.livenessCalls != wantProbes || len(executor.others) != 0 {
				t.Fatalf("probes = %d (want %d), other commands %v", executor.livenessCalls, wantProbes, executor.others)
			}
			if executor.began != executor.ended || executor.began != wantProbes {
				t.Fatalf("resumable intervals began %d, ended %d, want %d", executor.began, executor.ended, wantProbes)
			}
		})
	}
}
