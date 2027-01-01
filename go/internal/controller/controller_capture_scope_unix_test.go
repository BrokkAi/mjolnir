//go:build unix

package controller

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

// fifoBootHold holds a worker at its PID file, which it writes after it takes
// the root's lock and before it publishes its socket. Opening a FIFO that has
// no reader blocks the write.
type fifoBootHold struct {
	pidFile string
	// yieldedAt is when the daemon last gave up admission; nil while it holds it.
	yieldedAt atomic.Pointer[time.Time]
	// reader stays open until the test ends, so the worker's write succeeds.
	reader *os.File
}

func holdBootAtPidFile(t *testing.T, root string) workerBootHold {
	t.Helper()
	hold := &fifoBootHold{pidFile: filepath.Join(root, core.WorkerPIDFile)}
	requireNoError(t, syscall.Mkfifo(hold.pidFile, 0o600))
	t.Cleanup(func() { _ = hold.reader.Close() })
	return hold
}

func (h *fifoBootHold) HoldsUpgradeAdmission() bool {
	return h.yieldedAt.Load() == nil
}

func (h *fifoBootHold) AdmissionYielded(yielded bool) error {
	if yielded {
		now := time.Now()
		if !h.yieldedAt.CompareAndSwap(nil, &now) {
			return errors.New("nested BeginResumableWork during worker recovery")
		}
	} else if h.yieldedAt.Swap(nil) == nil {
		return errors.New("unmatched EndResumableWork during worker recovery")
	}
	return nil
}

func (h *fifoBootHold) Release(ctx context.Context) error {
	// Only the wait for the held worker keeps admission yielded this long.
	for {
		if since := h.yieldedAt.Load(); since != nil && time.Since(*since) >= time.Second {
			break
		}
		select {
		case <-ctx.Done():
			return errors.New("the daemon never waited for the booting worker without its admission")
		case <-time.After(10 * time.Millisecond):
		}
	}
	if slices.Contains(core.UpgradeActiveLabels(), startWorkerLabel) {
		return errors.New("the daemon took swap admission before the booting worker was ready")
	}
	// Free the path first, so that a worker started later writes its own file.
	held := h.pidFile + ".held"
	if err := os.Rename(h.pidFile, held); err != nil {
		return err
	}
	// A reader unblocks the write. This open does not wait for a writer.
	reader, err := os.OpenFile(held, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	h.reader = reader
	return nil
}

// A daemon that restarts while a Move's source worker boots must wait for that
// worker, without delaying another handoff, before it captures from the source
// or restores the source's agent.
//
// Hard-won: #2435: a Move after a daemon restart refused a source worker that was still booting
func TestMoveWaitsForASourceWorkerThatIsStillBooting(t *testing.T) { //nolint:tparallel // the child runs serially with process-global state; only its parent runs subtests in parallel
	runCaptureScopeModes(t, []string{"booting_restart", "booting_rollback"}, holdBootAtPidFile)
}

// The relay can replay an opened session before the replacement configures
// its harness. Only a resolved observation may consume the restart.
func TestMoveLeavesAPendingHarnessBootToItsOwner(t *testing.T) { //nolint:tparallel // isolated children use process-global state
	const child = "MJ_TEST_PENDING_HARNESS_BOOT_CHILD"
	if !teInChild(t, child, []string{"preparing", "ready", "clear", "failed", "closed", "dead", "handoff", "wrong_build", "prepared", "foreign", "retargeted", "held", "held_ready", "actor", "standalone"}, nil) {
		return
	}
	mode := os.Getenv(child)
	installIsolatedWriter(t)
	sessionruntime.RegisterLeasedRelaySession()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	id := core.LeasedRelaySession
	root := filepath.Join(sessionruntime.RelayRootForTest(t), id)
	requireNoError(t, os.Mkdir(root, 0o777))
	seed, err := worker.DurableRelayOpen(root, id, "1.0.0")
	requireNoError(t, err)
	_, err = seed.RecordObservation(core.RelayObservationSessionOpened{NativeSessionID: "replacement"})
	requireNoError(t, err)
	switch mode {
	case "closed":
		_, err = seed.RecordObservation(core.RelayObservationClosed{})
		requireNoError(t, err)
	case "failed", "preparing", "held":
		var preparation core.HarnessPreparation = core.HarnessPreparationPreparing{Step: "prepare", SinceMs: 1}
		if mode == "failed" {
			preparation = core.HarnessPreparationFailed{Step: "prepare", Error: "fixture failed", AtMs: 1}
		}
		body, err := core.SerdeJSON(preparation)
		requireNoError(t, err)
		requireNoError(t, os.WriteFile(filepath.Join(root, "preparation.json"), body, 0o600))
	default:
		requireNoError(t, os.WriteFile(filepath.Join(root, "report-acp-ready"), nil, 0o600))
	}
	seed.Shutdown()
	record, err := store.ReadDurableSessionRecord(id)
	requireNoError(t, err)
	record.Target = core.TargetLocatorLocalBare{WorkerRoot: root}
	record.ProjectDirectory = &root
	record.NativeSessionID = new("previous")
	record.StagedAwsProfile = new("source")
	record.LaunchedAwsProvider = new(core.LaunchExternal)
	requireNoError(t, store.SaveSession(record))
	controller, err := ControllerLoad()
	requireNoError(t, err)
	owner, err := store.WorkerTestPermit(ctx, id, "test pending harness boot")
	requireNoError(t, err)
	defer owner.Release()
	scope := owner.Scope(ctx)
	build := ""
	if mode == "wrong_build" {
		build = "different-build"
	}
	requireNoError(t, owner.BeginRestart(scope, record.Target, build))
	staged := new("destination")
	if mode != "prepared" {
		requireNoError(t, store.AdvanceWorkerRestart(scope, id, owner.BootID(), store.WorkerRestartPhaseSwapping))
		if mode == "clear" {
			staged = nil
		}
		requireNoError(t, store.RecordWorkerRestartAWS(scope, id, owner.BootID(), &staged, core.LaunchCodexAWS))
		requireNoError(t, store.AdvanceWorkerRestart(scope, id, owner.BootID(), store.WorkerRestartPhaseAwaitingReadiness))
	}
	backend := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: root}
	target := sessionruntime.LeasedRelayTarget(root)
	probe := &checkpointTestsExecutor{execute: func(*core.CommandSpec) (core.CommandOutput, error) {
		return core.CommandOutput{Stdout: []byte("alive\n")}, nil
	}}
	if mode == "held" || mode == "held_ready" {
		connection, err := sessionruntime.ConnectStandaloneSession(ctx, &target)
		requireNoError(t, err)
		relay := MoveSourceRelay{v0: controllerRelayLeaseStandalone{value: connection}, v1: owner.Clone()}
		defer relay.Drop()
		admission := owner.Admission().Clone()
		defer admission.Release()
		operation := SourceRecoveryOperation(record)
		operation.AcknowledgeInterruption = true
		requireNoError(t, store.SaveMoveOperation(&operation))
		capture := core.SuspendCapture{Operation: operation.OperationID, Checkout: root}
		controller.Config.Profiles[record.LastProfile] = core.NewHarnessProfile(core.HarnessKindCodex, t.TempDir())
		controller.Config.Targets[record.TargetTemplateID] = core.TargetTemplateLocalBare{}
		if mode == "held_ready" {
			probe.execute = func(command *core.CommandSpec) (core.CommandOutput, error) {
				return core.CommandOutput{}, errors.New("unexpected command with held source: " + command.Purpose)
			}
		}
		err = controller.prepareMoveSourceCheckpoint(ctx, &admission, id, probe, nil, &operation, &relay, &capture, nil)
		if mode == "held" {
			requireErrorContains(t, err, "worker replacement is still booting; reconnect before restarting it")
		} else {
			requireNoError(t, err)
		}
		requireLiveMoveSource(t, id, &operation)
		if !relay.isHeld() || controllerRelayLeaseConnectionMut(&relay.v0) != connection {
			t.Fatal("Move lost its live source connection")
		}
	} else {
		handoff := errors.New("daemon handing off")
		other := core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(filepath.Dir(root), "other", id)}
		switch mode {
		case "dead":
			probe.execute = func(*core.CommandSpec) (core.CommandOutput, error) {
				return core.CommandOutput{Stdout: []byte("dead\n")}, nil
			}
		case "foreign":
			controller.State.Sessions.GetMut(id).Target = other
			requireNoError(t, store.SaveSession(controller.State.Sessions.GetShared(id)))
			probe.beginResumable = func() error { return errors.New("waited for another target's boot") }
		case "retargeted":
			probe.endResumable = func(string) error {
				changed := *record
				changed.Target = other
				return store.SaveSession(&changed)
			}
		case "handoff":
			probe.endResumable = func(string) error { return handoff }
		}
		admission := owner.Admission().Clone()
		defer admission.Release()
		var manager *sessionruntime.SessionManagerControl
		if mode == "actor" || mode == "standalone" {
			channels := sessionruntime.SpawnSessionManagerForTest(t, ctx, nil, nil)
			manager = &channels.Control
			var attach *sessionruntime.SessionManagerChannels
			if mode == "actor" {
				attach = channels
			}
			const program = "checkpoint-boot-probe"
			checkBootRelayOwner(t, ctx, &admission, program, target, attach)
			target.Spec.Program = program
		}
		_, err = controller.settlePendingCheckpointBoot(scope, &admission, id, probe, manager, &backend, root, &target.Spec)
		switch mode {
		case "dead":
			requireNoError(t, err)
			// A dead source cannot activate from a replayed hello. Only the
			// launch fence can release its intent for the checkpoint worker.
			intent, err := store.LoadWorkerRestart(id)
			requireNoError(t, err)
			if intent == nil || intent.OperationID != owner.BootID() {
				t.Fatal("dead boot retired before fencing")
			}
			requireNoError(t, workerstaging.SettleDeadWorkerForRepair(scope, owner, record.Target, probe, &backend, root))
		case "retargeted":
			requireErrorContains(t, err, "worker target changed")
		case "handoff":
			if !errors.Is(err, handoff) {
				t.Fatalf("readmission: %v", err)
			}
		default:
			requireNoError(t, err)
		}
	}
	pending, err := store.LoadWorkerRestart(id)
	requireNoError(t, err)
	wantPending := mode == "foreign" || mode == "retargeted" || mode == "preparing" || mode == "handoff" || mode == "held"
	if (pending != nil) != wantPending || pending != nil && pending.OperationID != owner.BootID() {
		t.Fatalf("%s: restart %+v, want pending=%t", mode, pending, wantPending)
	}
	wantAWS, wantNative := record.WorkerAWS(), "previous"
	switch mode {
	case "ready", "clear", "closed", "held_ready", "actor", "standalone":
		wantAWS = core.WorkerAWS{StagedAwsProfile: staged, LaunchedAwsProvider: new(core.LaunchCodexAWS)}
		wantNative = "replacement"
	}
	check := func(where string, s *core.SessionRecord) {
		t.Helper()
		if !reflect.DeepEqual(s.WorkerAWS(), wantAWS) || s.NativeSessionID == nil || *s.NativeSessionID != wantNative {
			t.Fatalf("%s %s: got profile %v provider %v native %v, want %v %v %s", mode, where, optionalString(s.StagedAwsProfile), optionalString(s.LaunchedAwsProvider), optionalString(s.NativeSessionID), optionalString(wantAWS.StagedAwsProfile), optionalString(wantAWS.LaunchedAwsProvider), wantNative)
		}
	}
	current := controller.State.Sessions.GetShared(id)
	check("controller", current)
	durable, err := store.ReadDurableSessionRecord(id)
	requireNoError(t, err)
	check("database", durable)
	if mode == "retargeted" {
		return
	} // A stale controller must not overwrite the changed placement.
	requireNoError(t, store.SaveSession(current))
	durable, err = store.ReadDurableSessionRecord(id)
	requireNoError(t, err)
	check("after save", durable)
}

func requireLiveMoveSource(t *testing.T, id string, op *core.MoveOperation) *core.MoveOperation {
	t.Helper()
	saved, err := store.LoadMoveOperation(id)
	requireNoError(t, err)
	if op.SourceCheckpointOnly || saved == nil || saved.SourceCheckpointOnly {
		t.Fatal("Move committed to checkpoint-only recovery of a live source")
	}
	return saved
}

// Only a resolved boot can reach the interrupting stop. The host stop
// cannot report readiness that races its request.
func TestMovePendingBootAtInterruptingStop(t *testing.T) { //nolint:tparallel // isolated children use process-global state
	const child = "MJ_TEST_MOVE_PENDING_STOP"
	if !teInChild(t, child, []string{"preparing", "unheld_preparing", "ready_at_stop", "ready_lease_failed"}, nil) {
		return
	}
	mode := os.Getenv(child)
	leaseFailed := mode == "ready_lease_failed"
	unheld := mode == "unheld_preparing" || leaseFailed
	installIsolatedWriter(t)
	ctx := t.Context()
	id := core.LatchRelaySession
	data := os.Getenv("MJ_DATA_DIR")
	gate := filepath.Join(data, "relay", "resume-discard-before-ready")
	requireNoError(t, os.MkdirAll(filepath.Dir(gate), 0o755))
	requireNoError(t, os.WriteFile(gate, nil, 0o600))
	c, channels, _ := CloseCutControllerPlaced(t, ctx, core.SessionStateRunning, false, func(s *core.SessionRecord, _ *core.Config) {
		s.ProjectDirectory = &data
		s.NativeSessionID = new("previous")
		s.StagedAwsProfile = new("source")
		s.LaunchedAwsProvider = new(core.LaunchExternal)
	})
	admission := store.SessionAdmission(id)
	defer admission.Release()
	// Removing the actor alone makes WaitForSession fail. Keep an actor
	// whose transport dies so leasing succeeds with an empty connection.
	relayRoot := filepath.Dir(gate)
	resetActor := func(dead bool) {
		t.Helper()
		requireNoError(t, channels.Targets.Send([]sessiontypes.RelaySessionTarget{}))
		teWaitForActorGone(t, ctx, channels, id)
		target := LatchRelayTarget(relayRoot, nil, ReleaseSupportSupported, false)
		if dead {
			target.Spec = core.NewCommandSpec("sh", []string{"-c", "exit 1"})
		}
		requireNoError(t, channels.Targets.Send([]sessiontypes.RelaySessionTarget{target}))
	}
	if unheld {
		resetActor(true)
	}
	source, err := moveSourceRelayLease(ctx, &admission, &channels.Control, id)
	requireNoError(t, err)
	defer source.Drop()
	if source.isHeld() == unheld {
		t.Fatalf("unexpected initial lease for %s", mode)
	}
	owner := source.v1
	ctx = owner.Scope(ctx)
	previous := *c.State.Sessions.GetShared(id)
	requireNoError(t, owner.BeginRestart(ctx, previous.Target, ""))
	bootID := owner.BootID()
	requireNoError(t, store.AdvanceWorkerRestart(ctx, id, bootID, store.WorkerRestartPhaseSwapping))
	requireNoError(t, store.RecordWorkerRestartAWS(ctx, id, bootID, new(new("destination")), core.LaunchCodexAWS))
	requireNoError(t, store.AdvanceWorkerRestart(ctx, id, bootID, store.WorkerRestartPhaseAwaitingReadiness))
	op := SourceRecoveryOperation(&previous)
	op.AcknowledgeInterruption = true
	requireNoError(t, store.SaveMoveOperation(&op))
	backend, root, err := c.workerPlacement(ctx, id)
	requireNoError(t, err)
	requireNoError(t, os.MkdirAll(root, 0o755))
	launch, err := c.currentWorkerLaunchConfig(id, &backend)
	requireNoError(t, err)
	requireNoError(t, launch.Write(filepath.Join(root, "launch.json")))
	identity, err := core.CurrentWorkerIdentity()
	requireNoError(t, err)
	requireNoError(t, core.WorkerSuspendWrite(root, core.WorkerSuspendCapability, identity))
	stop := filepath.Join(data, "stop")
	run := filepath.Join(data, "run")
	// Once this file exists the fixture's host stop succeeds.
	accept := filepath.Join(data, "accept-stop")
	quiesced := filepath.Join(data, "quiesced")
	// After a successful quiesce, the proxy serves a checkpoint-only worker,
	// but only once the launch has run. Earlier proxies stay in agent mode.
	proxy := LatchRelayProxyCommand(relayRoot)
	stopped := filepath.Join(data, "stopped")
	q := core.PosixQuote
	core.InstallScriptOnlyFake(root, "hel", `case "$1 $2" in
 'worker liveness') echo alive;;
 'worker proxy')
  if [ -e `+q(quiesced)+` ]; then
   `+core.TestShellGate(t, q(run))+`
   `+core.LatchCheckpointOnly+`=1 `+proxy+`
  else
   `+proxy+`
  fi;;
 'worker run') touch `+q(run)+`;;
 'worker stop')
  [ "$3" = --help ] && exit 0
  [ -e `+q(quiesced)+` ] && exit 0
  touch `+q(stopped)+`; exit 1;;
 'worker quiesce')
  touch `+q(stop)+`
  if [ -e `+q(accept)+` ]; then touch `+q(quiesced)+`; exit 0; fi
  echo 'fixture refused live stop' >&2; exit 1;;
 *) exit 2;;
 esac
`)
	attempt := &originDeltaSuspend{controller: &c, move: &op, sessionID: id, backend: backend, root: root, checkout: data, operation: op.OperationID}
	executor := core.ProcessExecutor{}
	scope := attempt.captureScope()
	prepare := func() error {
		return c.prepareMoveSourceCheckpoint(ctx, &admission, id, executor, &channels.Control, &op, &source, &scope, nil)
	}
	// The source worker is reachable but the actor's transport is not.
	requireLostLease := func(err error) {
		t.Helper()
		requireErrorContains(t, err, "lost its connection to the source worker")
		if refusal, ok := core.RefusalOf(err); !ok || refusal.IsFinal() {
			t.Fatalf("lost lease should allow a Move retry: %v", err)
		}
		if source.isHeld() || teExists(stop) || teExists(stopped) || teExists(run) {
			t.Fatal("unexpected live lease, stop or run after transport failure")
		}
	}
	requireNoRestart := func() {
		t.Helper()
		pending, err := store.LoadWorkerRestart(id)
		requireNoError(t, err)
		if pending != nil {
			t.Fatalf("restart not retired: %+v", pending)
		}
	}
	// The committed replacement stays committed, whatever a later Move does.
	requireCommitted := func() {
		t.Helper()
		requireNoRestart()
		requireLiveMoveSource(t, id, &op)
		wantAWS := core.WorkerAWS{StagedAwsProfile: new("destination"), LaunchedAwsProvider: new(core.LaunchCodexAWS)}
		wantNative := "native-session"
		saved, err := store.ReadDurableSessionRecord(id)
		requireNoError(t, err)
		for view, s := range map[string]*core.SessionRecord{"controller": c.State.Sessions.GetShared(id), "saved": saved} {
			if !reflect.DeepEqual(s.WorkerAWS(), wantAWS) || optionalString(s.NativeSessionID) != wantNative {
				t.Fatalf("%s: profile %s, provider %s, native %s", view, optionalString(s.StagedAwsProfile), optionalString(s.LaunchedAwsProvider), optionalString(s.NativeSessionID))
			}
		}
	}
	liveStop := func(executor core.CommandExecutor) error {
		t.Helper()
		_, _, err := c.prepareCheckpointStop(source.v1.Scope(t.Context()), &admission, id, executor, attempt, &previous, &source.v0, false, &suspendCapture{}, false, true, SuspendSettlementSuspend, CheckpointRetryWithoutCheckpoint, false, "")
		return err
	}
	if mode == "preparing" || mode == "unheld_preparing" {
		err := prepare()
		if unheld {
			requireLostLease(err)
		} else {
			requireErrorContains(t, err, "worker replacement is still booting; reconnect before restarting it")
		}
		pending, err := store.LoadWorkerRestart(id)
		requireNoError(t, err)
		if pending == nil || pending.OperationID != bootID || teExists(stop) || teExists(stopped) || teExists(run) {
			t.Fatalf("interrupted pending boot: %+v", pending)
		}
		// A new daemon resumes the saved Move without the old lease.
		source.Drop()
		ctx = t.Context()
		op = *requireLiveMoveSource(t, id, &op)
		if unheld {
			resetActor(false)
		}
	}
	requireNoError(t, os.Remove(gate))
	err = prepare()
	if leaseFailed {
		requireLostLease(err)
		requireCommitted()
		// A later daemon retries the saved Move while the actor is still
		// disconnected. The settled replacement neither restarts nor turns the
		// Move into checkpoint-only recovery.
		source.Drop()
		ctx = t.Context()
		op = *requireLiveMoveSource(t, id, &op)
		requireLostLease(prepare())
		requireCommitted()
		resetActor(false)
		requireNoError(t, prepare())
		// The restored worker is ready, and the Move still holds its live source.
		snapshot, held := source.snapshot()
		if !held || !snapshot.Operational.Get().NativeSessionIsReady() {
			t.Fatal("the restored source worker is not ready")
		}
		requireCommitted()
		// The host stop now succeeds and the source worker exits: its recorded
		// identity has this process's PID with a different start time.
		requireNoError(t, os.WriteFile(accept, nil, 0o600))
		exited := identity
		exited.Start++
		requireNoError(t, core.WorkerSuspendWrite(root, core.WorkerSuspendRequest, core.SuspendRequest{
			Operation: op.OperationID, Worker: exited, Checkout: data,
		}))
		requireNoError(t, liveStop(newFenceFixtureExecutor(t, core.ProcessExecutor{})))
		if !teExists(quiesced) || !teExists(run) {
			t.Fatalf("live stop: quiesced=%t, checkpoint worker started=%t", teExists(quiesced), teExists(run))
		}
		if snapshot, held := source.snapshot(); !held || !snapshot.Operational.Get().CheckpointOnly {
			t.Fatal("the stop did not return a checkpoint-only relay")
		}
		requireNoRestart()
		requireLiveMoveSource(t, id, &op)
		return
	}
	requireNoError(t, err)
	err = liveStop(executor)
	requireErrorContains(t, err, "fixture refused live stop")
	if _, held, err := source.sync(ctx, id); err != nil || !held {
		t.Fatalf("Move lost its live source lease: held=%t, err=%v", held, err)
	}
	if teExists(stopped) || teExists(run) {
		t.Fatal("a refused quiesce stopped or started a worker")
	}
	requireCommitted()
}
