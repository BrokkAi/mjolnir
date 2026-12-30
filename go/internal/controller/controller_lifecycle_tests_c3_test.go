// Port of the tests of mj-controller/src/controller/lifecycle/tests.rs from
// `origin_delta_move_reuses_the_source_lease_until_quiescence` through
// `legacy_destroying_finishes_from_installed_checkpoint_without_relay_or_export`
// (part C, third file). The Go-only conventions are listed in
// controller_lifecycle_tests_c_test.go.

package controller

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
)

// Hard-won: d64ca35d9: cross-target Move held the source relay while OriginDelta tried to lease it again.
func TestOriginDeltaMoveReusesTheSourceLeaseUntilQuiescence(t *testing.T) {
	lifecycleCRequireLinux(t)
	const child = "MJ_TEST_ORIGIN_DELTA_MOVE_LEASE"
	mode, isChild := os.LookupEnv(child)
	if !isChild {
		for _, mode := range []string{"interrupt", "idle"} {
			test := targets.NewIsolatedTest(targets.TestName(lifecycleTestsModule, t.Name())).
				Env(child, mode).
				Env("MJ_INSTANCE", "origin-delta-move-lease").
				IsolatedStore(t.TempDir())
			if mode == "idle" {
				hook := filepath.Join(t.TempDir(), "hook")
				requireNoError(t, os.WriteFile(hook+".release", nil, 0o600))
				test.Env(core.LatchRelayMaxProtocol, fmt.Sprint(core.RelayIdleMoveProtocol)).
					Env("MJ_TEST_CUT_QUIESCE_HOOK", hook).
					Env("MJ_TEST_CUT_QUIESCE_MODE", "invalid")
			} else {
				test.Env(core.LatchRelayMaxProtocol, fmt.Sprint(core.RelayManagedWorktreeSyncProtocol))
			}
			runIsolatedChild(t, test)
		}
		return
	}
	controller, channels, handle := liveStopFixture(t)
	ctx := t.Context()
	data := os.Getenv("MJ_DATA_DIR")
	admission := store.SessionAdmission(core.LatchRelaySession)
	sourceRelay, err := moveSourceRelayLease(ctx, &admission, &channels.Control, core.LatchRelaySession)
	requireNoError(t, err)
	defer sourceRelay.Drop()
	if !sourceRelay.isHeld() {
		t.Fatal("Move holds the live relay")
	}
	connection := controllerRelayLeaseConnectionMut(&sourceRelay.v0)
	if got := connection.ProtocolVersion(); fmt.Sprint(got) != os.Getenv(core.LatchRelayMaxProtocol) {
		t.Fatalf("unexpected protocol version %d", got)
	}
	original := connection.Client
	pending := "hidden context before origin-delta stop"
	requireNoError(t, connection.InstallPromptContext(ctx, pending))
	operation := SourceRecoveryOperation(controller.State.Sessions.Index(core.LatchRelaySession))
	operation.AcknowledgeInterruption = mode == "interrupt"

	// Rust: `tokio::time::timeout(15s, ..)`; a timeout cancels the call.
	callCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	results := make(chan error, 1)
	executor := NewRecordingProcessExecutor(WorkerCheckpoint{})
	leased := sourceRelay
	sourceRelay = MoveSourceRelay{}
	go func() {
		results <- controller.ExecuteMove(callCtx, &admission, &operation, nil, executor, &channels.Control, leased, LifecycleWorker{})
	}()
	var suspendErr error
	select {
	case suspendErr = <-results:
	case <-time.After(15 * time.Second):
		cancel()
		t.Fatal("origin-delta Move suspend must reuse the lease and finish")
	}
	suspendErr = lifecycleCError(t, suspendErr, "the origin-delta Move suspend succeeded")
	if mode == "idle" {
		if _, err := os.Stat(os.Getenv("MJ_TEST_CUT_QUIESCE_HOOK") + ".requested"); err != nil || !CheckpointWasDeferred(suspendErr) {
			t.Fatalf("idle Move must defer on worker refusal: %v, %v", err, suspendErr)
		}
		if calls := executor.MoveStopCalls(); calls != 0 {
			t.Fatalf("refused idle Move stopped borrowers %d times", calls)
		}
	} else if !strings.Contains(lifecycleCLossyChain(suspendErr), "injected quiescence refusal") {
		t.Fatal(lifecycleCLossyChain(suspendErr))
	} else if calls := executor.MoveStopCalls(); calls != 1 {
		t.Fatalf("confirmed interruption stopped borrowers %d times, want once", calls)
	}
	if got := controller.State.Sessions.Index(core.LatchRelaySession).State; got != core.SessionStateRunning {
		t.Fatalf("state = %v", got)
	}
	snapshot, err := worker.ReadRelaySnapshot(filepath.Join(data, "relay"))
	requireNoError(t, err)
	if snapshot.PendingPromptContext == nil {
		t.Fatal("the relay lost its pending prompt context")
	}
	if snapshot.PendingPromptContext.Text != pending {
		t.Fatalf("pending prompt context = %q", snapshot.PendingPromptContext.Text)
	}
	lease, err := handle.LeaseConnection(ctx, &admission)
	requireNoError(t, err)
	defer lease.Release()
	// Disconnecting the owner releases the worker's checkpoint barrier.
	if mode == "idle" && lease.ConnectionMut().Client == original {
		t.Fatal("the controller returned the refused Move's barrier connection to the actor")
	}
}

func TestOlderWorkerSuspendPreflightRefusesBeforeTouchingWorker(t *testing.T) {
	skipLocalBareOnWindows(t)
	const child = "MJ_TEST_OLDER_WORKER_PREFLIGHT"
	if _, isChild := os.LookupEnv(child); !isChild {
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(lifecycleTestsModule, t.Name())).
			Env(child, "1").
			Env("MJ_INSTANCE", "older-worker-preflight").
			IsolatedStore(t.TempDir()))
		return
	}
	installIsolatedWriter(t)
	ctx := t.Context()
	temp := t.TempDir()
	sessionID := "older-worker-preflight"
	origin, clone := initManagedCloneWithOrigin(t, temp, sessionID)
	requireNoError(t, os.WriteFile(filepath.Join(clone, "untracked.txt"), []byte("dirty\n"), 0o666))

	session := store.CheckpointTestSession(sessionID)
	session.State = core.SessionStateRunning
	attachLocalManagedClone(&session, clone, origin)
	config := lifecycleCLocalBareConfig("local-bare")
	session.TargetTemplateID = "local-bare"
	workerRoot := filepath.Join(temp, "workers", sessionID)
	requireNoError(t, os.MkdirAll(workerRoot, 0o777))
	// Deliberately NO suspend-worker.json (older worker).
	session.Target = core.TargetLocatorLocalBare{WorkerRoot: workerRoot}

	controller := lifecycleCController(config, sessionID, session)
	PersistControllerFixture(&controller)

	policy, err := controller.explicitSuspendExportPolicy(sessionID)
	requireNoError(t, err)
	if policy != checkpointExportPolicyOriginDelta {
		t.Fatalf("older worker on local managed clone with origin must not fall back to v2 capture: %v", policy)
	}

	admission := store.SessionAdmission(sessionID)
	err = controller.SuspendSessionControlled(ctx, &admission, sessionID, core.ProcessExecutor{})
	err = lifecycleCError(t, err, "untracked file must fail preflight before touching the older worker")
	if !strings.Contains(lifecycleCLossyChain(err), "untracked.txt") {
		t.Fatalf("expected untracked file refusal, got: %s", lifecycleCLossyChain(err))
	}
	if got := controller.State.Sessions.Index(sessionID).State; got != core.SessionStateRunning {
		t.Fatalf("state = %v", got)
	}
	if _, err := os.Stat(filepath.Join(workerRoot, core.WorkerSuspendAccepted)); err == nil {
		t.Fatal("refused preflight must not write suspend-operation.json")
	}
	if _, err := os.Stat(filepath.Join(clone, "untracked.txt")); err != nil {
		t.Fatalf("the untracked file is gone: %v", err)
	}
}

// Rust: `SkipHarnessPrepExecutor`, declared in
// `older_worker_suspend_fails_clearly_when_lease_cannot_be_acquired_without_v2_fallback`.
type olderWorkerBusyLeaseSkipHarnessPrepExecutor struct {
	core.CommandExecutorDefaults
}

func (olderWorkerBusyLeaseSkipHarnessPrepExecutor) PauseDeadline() *core.DeadlinePause {
	return core.ProcessExecutor{}.PauseDeadline()
}

func (olderWorkerBusyLeaseSkipHarnessPrepExecutor) CancellationRequestedWithoutDeadline() bool {
	return false
}

func (e olderWorkerBusyLeaseSkipHarnessPrepExecutor) ExecuteWithoutDeadline(command *core.CommandSpec) (core.CommandOutput, error) {
	return e.Execute(command)
}

func (e olderWorkerBusyLeaseSkipHarnessPrepExecutor) ExecuteWithStdinWithoutDeadline(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	return e.ExecuteWithStdin(command, input)
}

func (e olderWorkerBusyLeaseSkipHarnessPrepExecutor) ExecuteCleanup(command *core.CommandSpec) (core.CommandOutput, error) {
	return e.Execute(command)
}

func (e olderWorkerBusyLeaseSkipHarnessPrepExecutor) ExecuteCleanupWithTimeout(command *core.CommandSpec, _ time.Duration) (core.CommandOutput, error) {
	return e.ExecuteCleanup(command)
}

func (olderWorkerBusyLeaseSkipHarnessPrepExecutor) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	if command.Purpose == "export target checkpoint" {
		panic(fmt.Sprintf("assertion `left != right` failed: older worker suspend must not fall back to version-2 export\n  left: %s\n right: %s",
			core.RustDebugString(command.Purpose), core.RustDebugString("export target checkpoint")))
	}
	if command.Purpose == "probe Mjolnir worker daemon liveness" {
		// The stand-in relay represents an older worker that is still live.
		return core.CommandOutput{Status: 0, Stdout: []byte("alive\n"), Stderr: []byte{}}, nil
	}
	if strings.Contains(command.Purpose, "harness") ||
		strings.Contains(command.Purpose, "prepare") ||
		strings.Contains(command.Purpose, "runtime") {
		return core.CommandOutput{Status: 0, Stdout: []byte{}, Stderr: []byte{}}, nil
	}
	return core.ProcessExecutor{}.Execute(command)
}

func (olderWorkerBusyLeaseSkipHarnessPrepExecutor) ExecuteWithStdin(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	if command.Purpose == "export target checkpoint" {
		panic(fmt.Sprintf("assertion `left != right` failed: older worker suspend must not fall back to version-2 export\n  left: %s\n right: %s",
			core.RustDebugString(command.Purpose), core.RustDebugString("export target checkpoint")))
	}
	return core.ProcessExecutor{}.ExecuteWithStdin(command, input)
}

func TestOlderWorkerSuspendFailsClearlyWhenLeaseCannotBeAcquiredWithoutV2Fallback(t *testing.T) {
	skipLocalBareOnWindows(t)
	const child = "MJ_TEST_OLDER_WORKER_BUSY_LEASE"
	if _, isChild := os.LookupEnv(child); !isChild {
		directory := t.TempDir()
		workerBin := filepath.Join(directory, "worker-source")
		// Rust writes the script directly. A Go test binary forks from other
		// goroutines, and a child forked while the file is open for writing
		// keeps it busy past the close (ETXTBSY, #1036), so the write holds
		// the fork lock.
		func() {
			syscall.ForkLock.Lock()
			defer syscall.ForkLock.Unlock()
			requireNoError(t, os.WriteFile(workerBin, []byte(fmt.Sprintf("#!/bin/sh\n# %s\nexit 0\n", core.WorkerBuildStamp())), 0o666))
		}()
		requireNoError(t, os.Chmod(workerBin, 0o755))
		for _, tc := range []struct {
			kind     string
			protocol uint32
		}{
			{"managed", core.RelayManagedWorktreeSyncProtocol - 1},
			{"attached", core.RelaySkipCheckoutHoldersProtocol - 1},
			{"recovery", core.RelaySkipCheckoutHoldersProtocol - 1},
		} {
			runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(lifecycleTestsModule, t.Name())).
				Env(child, tc.kind).
				Env("MJ_INSTANCE", "older-worker-busy-lease").
				Env(core.LatchRelayMaxProtocol, fmt.Sprint(tc.protocol)).
				Env("MJ_WORKER_BINARY", workerBin).
				IsolatedStore(t.TempDir()))
		}
		return
	}
	installIsolatedWriter(t)
	ctx := t.Context()
	data := os.Getenv("MJ_DATA_DIR")
	requireNoError(t, os.MkdirAll(filepath.Join(data, "relay"), 0o777))
	requireNoError(t, os.WriteFile(filepath.Join(data, "relay/unsettled-cancellation"), []byte("keep running"), 0o666))
	origin, clone := initManagedCloneWithOrigin(t, data, core.LatchRelaySession)
	controller, channels, _ := CloseCutControllerWith(t, ctx, core.SessionStateRunning, true)
	controller.Config.Targets["local"] = core.TargetTemplateLocalBare{}
	workerRoot := filepath.Join(data, "workers", core.LatchRelaySession)
	requireNoError(t, os.MkdirAll(workerRoot, 0o777))
	func() {
		session := controller.State.Sessions.IndexMut(core.LatchRelaySession)
		session.TargetTemplateID = "local"
		session.Target = core.TargetLocatorLocalBare{WorkerRoot: workerRoot}
		if os.Getenv(child) != "managed" {
			// This worker already supports quiescence, but predates the holder policy.
			session.ProjectDirectory = &clone
			session.ManagedWorktree = nil
			_, err := worker.InstallSuspendSignal(workerRoot)
			requireNoError(t, err)
		} else {
			attachLocalManagedClone(session, clone, origin)
		}
	}()
	PersistControllerFixture(&controller)
	backend, _, err := controller.workerPlacement(ctx, core.LatchRelaySession)
	requireNoError(t, err)
	launch, err := controller.currentWorkerLaunchConfig(core.LatchRelaySession, &backend)
	requireNoError(t, err)
	requireNoError(t, launch.Write(filepath.Join(workerRoot, "launch.json")))

	prepared := controller.PrepareSuspendUpgradeWorker(ctx, core.LatchRelaySession, olderWorkerBusyLeaseSkipHarnessPrepExecutor{})
	defer prepared.Close()
	ctx = WithCheckpointWorker(ctx, core.LatchRelaySession, prepared)
	admission := store.SessionAdmission(core.LatchRelaySession)
	if os.Getenv(child) == "recovery" {
		// Handoff during upgrade preparation loses the original idle
		// reservation. The worker has since started a turn.
		executor := olderWorkerBusyLeaseSkipHarnessPrepExecutor{}
		requireNoError(t, controller.RecordOriginDeltaSuspendAcceptance(core.LatchRelaySession, core.SessionStateRunning, &core.SuspendConsent{}, executor))
		controller.State.Sessions.IndexMut(core.LatchRelaySession).State = core.SessionStateClosing
		PersistControllerFixture(&controller)
		_, err = controller.RecoverInterruptedCloseManaged(ctx, &admission, core.LatchRelaySession,
			executor, &channels.Control, &core.SuspendConsent{}, func(context.Context) error { return nil }, SuspendSettlementSuspend)
		if !CheckpointWasDeferred(err) {
			t.Fatalf("recovery without interrupt consent must defer: %v", err)
		}
	} else {
		_, err = controller.SuspendSessionManagedControlled(
			ctx,
			&admission,
			core.LatchRelaySession,
			olderWorkerBusyLeaseSkipHarnessPrepExecutor{},
			&channels.Control,
			&core.SuspendConsent{Interrupt: true},
			nil,
			SuspendSettlementSuspend, CheckpointRetryWithoutCheckpoint,
		)
		err = lifecycleCError(t, err, "older worker upgrade must fail when worker is not idle")
		if !strings.Contains(lifecycleCLossyChain(err), "worker is not idle") {
			t.Fatalf("expected clear busy-worker refusal, got: %s", lifecycleCLossyChain(err))
		}
		refusal, ok := core.RefusalOf(err)
		if !ok {
			t.Fatal("checkpoint refusal must reach clients")
		}
		if !strings.Contains(refusal.Message(), "--without-checkpoint") {
			t.Fatalf("refusal = %q", refusal.Message())
		}
	}
	if got := controller.State.Sessions.Index(core.LatchRelaySession).State; got != core.SessionStateRunning {
		t.Fatalf("state = %v", got)
	}
	if _, err := os.Stat(filepath.Join(workerRoot, core.WorkerSuspendAccepted)); err == nil {
		t.Fatal("failed upgrade must clear suspend-operation.json")
	}
}

// The legacy Closing session behind the stand-in relay: an untracked file in
// its managed clone, no installed checkpoint, a local bare target. Rust
// repeats it in `legacy_closing_with_idle_relay_enters_origin_delta_and_refuses_without_consent`
// and `legacy_closing_with_running_relay_enters_origin_delta_and_refuses_without_consent`.
func lifecycleCLegacyClosingWithUntracked(t *testing.T, running bool, settlement SuspendSettlement) {
	lifecycleCClosingWithUntracked(t, running, settlement, "", false)
}

// source is Error or Lost when the close was accepted from that state. With
// direct, the Suspend itself runs against the Closing row and holds no relay
// lease when its preflight refuses; otherwise recovery syncs the live relay
// first and hands it to the suspend.
func lifecycleCClosingWithUntracked(t *testing.T, running bool, settlement SuspendSettlement, source core.SessionState, direct bool) {
	t.Helper()
	installIsolatedWriter(t)
	ctx := t.Context()
	data := os.Getenv("MJ_DATA_DIR")
	origin, clone := initManagedCloneWithOrigin(t, data, core.LatchRelaySession)
	requireNoError(t, os.WriteFile(filepath.Join(clone, "untracked.txt"), []byte("pre-upgrade\n"), 0o666))
	controller, channels, _ := CloseCutControllerWith(t, ctx, core.SessionStateClosing, running)
	controller.Config.Targets["local"] = core.TargetTemplateLocalBare{}
	workerRoot := filepath.Join(data, "workers", core.LatchRelaySession)
	requireNoError(t, os.MkdirAll(workerRoot, 0o777))
	func() {
		session := controller.State.Sessions.IndexMut(core.LatchRelaySession)
		session.State = core.SessionStateClosing
		session.Checkpoint = nil
		session.TargetTemplateID = "local"
		session.Target = core.TargetLocatorLocalBare{WorkerRoot: workerRoot}
		attachLocalManagedClone(session, clone, origin)
	}()
	PersistControllerFixture(&controller)
	if source != "" {
		session := controller.State.Sessions.IndexMut(core.LatchRelaySession)
		session.State = source
		session.SetLastFailure(core.SessionFailureDestruction, "destroy failed")
		requireNoError(t, store.SaveLifecycleSession(session))
		// The intent keeps an Error or Lost row where it is and records it as
		// the source of the close that publishes Closing next.
		requireNoError(t, store.SaveSuspensionIntent(session, nil, &core.SuspendConsent{}))
		session.State = core.SessionStateClosing
		requireNoError(t, store.SaveLifecycleSession(session))
		stored, err := store.LoadSessionRecord(core.LatchRelaySession)
		requireNoError(t, err)
		if stored.StateBeforeClose() != source {
			t.Fatalf("the close was accepted from %v, want %v", stored.StateBeforeClose(), source)
		}
		controller.State.Sessions.Insert(core.LatchRelaySession, *stored)
	}

	admission := store.SessionAdmission(core.LatchRelaySession)
	var err error
	if direct {
		_, err = controller.SuspendSessionManagedControlledReserved(ctx, &admission, core.LatchRelaySession, core.ProcessExecutor{},
			&channels.Control, &core.SuspendConsent{}, func(context.Context) error { return nil }, settlement, CheckpointRetryAfterRepair, nil)
	} else {
		_, err = controller.RecoverInterruptedCloseManaged(
			ctx,
			&admission,
			core.LatchRelaySession,
			core.ProcessExecutor{},
			&channels.Control,
			&core.SuspendConsent{},
			func(context.Context) error { return nil },
			settlement,
		)
	}
	what := "legacy Closing with Idle relay and untracked file must refuse"
	if running {
		what = "legacy Closing with Running relay and untracked file must refuse"
	}
	err = lifecycleCError(t, err, what)
	if chain := lifecycleCLossyChain(err); !strings.Contains(chain, "the stop requested before the upgrade needs consent") {
		t.Fatalf("expected pre-upgrade consent notice, got: %s", chain)
	}
	// A refusal that synced a live harness runs the session again. One that
	// touched no worker leaves an Error or Lost session as it was, with its
	// failure.
	want, wantLastError := core.SessionStateRunning, false
	if direct {
		want, wantLastError = source, true
	}
	got := controller.State.Sessions.Index(core.LatchRelaySession)
	if got.State != want || (source != "" && (got.LastError != nil) != wantLastError) {
		t.Fatalf("state = %v, last error %v; want %v, last error present %v", got.State, got.LastError, want, wantLastError)
	}
	if source != "" {
		durable, err := store.LoadSessionRecord(core.LatchRelaySession)
		requireNoError(t, err)
		if durable.State != want || (durable.LastError != nil) != wantLastError {
			t.Fatalf("durable state = %v, last error %v; want %v, last error present %v", durable.State, durable.LastError, want, wantLastError)
		}
	}
	if _, err := os.Stat(filepath.Join(clone, "untracked.txt")); err != nil {
		t.Fatalf("the untracked file is gone: %v", err)
	}
}

// An Error or Lost session's close that is refused in preflight returns it to
// Running when the refusal synced a live harness on the relay, and otherwise
// leaves it as it was: only an observed harness changes the session's state.
func TestLegacyClosingOfAnErrorOrLostSessionRollsBackOnlyWhatItObserved(t *testing.T) {
	skipLocalBareOnWindows(t)
	const child = "MJ_TEST_LEGACY_CLOSING_FAILED_SOURCE"
	mode := os.Getenv(child)
	if mode == "" {
		name := targets.TestName(lifecycleTestsModule, t.Name())
		for _, mode := range []string{"error-relay", "lost-relay", "error-direct", "lost-direct"} {
			t.Run(mode, func(t *testing.T) {
				runIsolatedChild(t, targets.NewIsolatedTest(name).
					Env(child, mode).
					Env("MJ_INSTANCE", "legacy-closing-failed-source").
					IsolatedStore(t.TempDir()))
			})
		}
		return
	}
	source := core.SessionStateError
	if strings.HasPrefix(mode, "lost") {
		source = core.SessionStateLost
	}
	lifecycleCClosingWithUntracked(t, true, SuspendSettlementSuspend, source, strings.HasSuffix(mode, "direct"))
}

func TestLegacyClosingWithIdleRelayEntersOriginDeltaAndRefusesWithoutConsent(t *testing.T) {
	skipLocalBareOnWindows(t)
	for _, tc := range []struct {
		name       string
		settlement SuspendSettlement
	}{
		{"suspend", SuspendSettlementSuspend},
		{"close", SuspendSettlementPermanentClose},
		{"temporary", SuspendSettlementTemporaryStop},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if inIsolatedStore(t) {
				lifecycleCLegacyClosingWithUntracked(t, false, tc.settlement)
			}
		})
	}
}

func TestLegacyClosingWithRunningRelayEntersOriginDeltaAndRefusesWithoutConsent(t *testing.T) {
	skipLocalBareOnWindows(t)
	const child = "MJ_TEST_LEGACY_CLOSING_RUNNING"
	if _, isChild := os.LookupEnv(child); !isChild {
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(lifecycleTestsModule, t.Name())).
			Env(child, "1").
			Env("MJ_INSTANCE", "legacy-closing-running").
			IsolatedStore(t.TempDir()))
		return
	}
	lifecycleCLegacyClosingWithUntracked(t, true, SuspendSettlementSuspend)
}

// Rust's two legacy-closing tests that finish from an installed checkpoint
// seal the relay the same way: BeginCheckpoint, Close at the cut it
// publishes, CompleteCheckpoint. `waitForClosed` is the one difference.
func lifecycleCSealRelayLikeAPreviousRelease(ctx context.Context, t *testing.T, handle *sessionruntime.ManagedSessionHandle, admission *core.SessionAdmission, waitForClosed bool) {
	t.Helper()
	lease, err := handle.LeaseConnection(ctx, admission)
	requireNoError(t, err)
	barrierID, err := core.NewCommandID("legacy-seal")
	requireNoError(t, err)
	_, err = lease.ConnectionMut().Submit(ctx, barrierID, core.RelayCommandBeginCheckpoint{
		Reason:                     nil,
		PreservesUncertainSteering: false,
	})
	requireNoError(t, err)
	var expected core.RelayCursor
	for ready := false; !ready; {
		snapshot, err := lease.ConnectionMut().Sync(ctx)
		requireNoError(t, err)
		if cursor := snapshot.Operational.Get().CheckpointReady; cursor != nil {
			expected = *cursor
			ready = true
			continue
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(20 * time.Millisecond):
		}
	}
	closeID, err := core.NewCommandID("legacy-close")
	requireNoError(t, err)
	_, err = lease.ConnectionMut().Submit(ctx, closeID, core.RelayCommandClose{
		BarrierCommandID: barrierID,
		Expected:         expected,
	})
	requireNoError(t, err)
	completeID, err := core.NewCommandID("legacy-complete")
	requireNoError(t, err)
	_, err = lease.ConnectionMut().Submit(ctx, completeID, core.RelayCommandCompleteCheckpoint{
		BarrierCommandID: barrierID,
	})
	requireNoError(t, err)
	if waitForClosed {
		requireNoError(t, waitForRelayClosed(ctx, lease.ConnectionMut()))
	}
	lease.Release()
}

func TestLegacyClosingWithClosedRelayFinishesFromInstalledCheckpoint(t *testing.T) {
	skipLocalBareOnWindows(t)
	const child = "MJ_TEST_LEGACY_CLOSING_CLOSED"
	if _, isChild := os.LookupEnv(child); !isChild {
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(lifecycleTestsModule, t.Name())).
			Env(child, "1").
			Env("MJ_INSTANCE", "legacy-closing-closed").
			Env(core.LatchRelayJournalsBeforeClose, core.LateHarnessNotification).
			IsolatedStore(t.TempDir()))
		return
	}
	installIsolatedWriter(t)
	ctx := t.Context()
	data := os.Getenv("MJ_DATA_DIR")
	controller, channels, handle := CloseCutControllerWith(t, ctx, core.SessionStateClosing, false)
	admission := store.SessionAdmission(core.LatchRelaySession)
	// Seal the relay to Closed before recovery, mimicking a previous-release close after seal.
	lifecycleCSealRelayLikeAPreviousRelease(ctx, t, handle, &admission, true)
	archivePath := filepath.Join(data, "legacy-closed.tar.zst")
	verified := WriteCheckpointGateArchive(archivePath, core.LatchRelaySession, 1)
	controller.State.Sessions.IndexMut(core.LatchRelaySession).Checkpoint = &verified
	PersistControllerFixture(&controller)

	_, err := controller.RecoverInterruptedCloseManaged(
		ctx,
		&admission,
		core.LatchRelaySession,
		noExportExecutor{},
		&channels.Control,
		&core.SuspendConsent{},
		nil,
		SuspendSettlementSuspend,
	)
	requireNoError(t, err)
	if got := controller.State.Sessions.Index(core.LatchRelaySession).State; got != core.SessionStateStopped {
		t.Fatalf("state = %v", got)
	}
}

func TestLegacyClosingWithClosingRelayWaitsAndFinishesFromInstalledCheckpoint(t *testing.T) {
	skipLocalBareOnWindows(t)
	const child = "MJ_TEST_LEGACY_CLOSING_CLOSING"
	if _, isChild := os.LookupEnv(child); !isChild {
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(lifecycleTestsModule, t.Name())).
			Env(child, "1").
			Env("MJ_INSTANCE", "legacy-closing-closing").
			Env(core.LatchRelayJournalsBeforeClose, core.LateHarnessNotification).
			IsolatedStore(t.TempDir()))
		return
	}
	installIsolatedWriter(t)
	ctx := t.Context()
	data := os.Getenv("MJ_DATA_DIR")
	controller, channels, handle := CloseCutControllerWith(t, ctx, core.SessionStateClosing, false)
	admission := store.SessionAdmission(core.LatchRelaySession)
	// Seal the relay (BeginCheckpoint + Close + CompleteCheckpoint) without waiting for Closed first.
	lifecycleCSealRelayLikeAPreviousRelease(ctx, t, handle, &admission, false)
	archivePath := filepath.Join(data, "legacy-closing.tar.zst")
	verified := WriteCheckpointGateArchive(archivePath, core.LatchRelaySession, 1)
	controller.State.Sessions.IndexMut(core.LatchRelaySession).Checkpoint = &verified
	PersistControllerFixture(&controller)

	_, err := controller.RecoverInterruptedCloseManaged(
		ctx,
		&admission,
		core.LatchRelaySession,
		noExportExecutor{},
		&channels.Control,
		&core.SuspendConsent{},
		nil,
		SuspendSettlementSuspend,
	)
	requireNoError(t, err)
	if got := controller.State.Sessions.Index(core.LatchRelaySession).State; got != core.SessionStateStopped {
		t.Fatalf("state = %v", got)
	}
}

func TestLegacyDestroyingFinishesFromInstalledCheckpointWithoutRelayOrExport(t *testing.T) {
	skipLocalBareOnWindows(t)
	const child = "MJ_TEST_LEGACY_DESTROYING"
	if _, isChild := os.LookupEnv(child); !isChild {
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(lifecycleTestsModule, t.Name())).
			Env(child, "1").
			Env("MJ_INSTANCE", "legacy-destroying").
			IsolatedStore(t.TempDir()))
		return
	}
	installIsolatedWriter(t)
	ctx := t.Context()
	temp := t.TempDir()
	sessionID := "legacy-destroying"
	workerRoot := filepath.Join(temp, "workers", sessionID)
	requireNoError(t, os.MkdirAll(workerRoot, 0o777))
	session := store.CheckpointTestSession(sessionID)
	session.State = core.SessionStateDestroying
	session.TargetTemplateID = "local-bare"
	session.Target = core.TargetLocatorLocalBare{WorkerRoot: workerRoot}
	archivePath := filepath.Join(temp, "legacy-destroying.tar.zst")
	verified := WriteCheckpointGateArchive(archivePath, sessionID, 1)
	session.Checkpoint = &verified
	controller := lifecycleCController(lifecycleCLocalBareConfig("local-bare"), sessionID, session)
	PersistControllerFixture(&controller)

	// Empty session manager: Destroying must not query any relay.
	channels, err := sessionruntime.SpawnSessionManager(ctx)
	requireNoError(t, err)
	admission := store.SessionAdmission(sessionID)
	_, err = controller.RecoverInterruptedCloseManaged(
		ctx,
		&admission,
		sessionID,
		noExportExecutor{},
		&channels.Control,
		&core.SuspendConsent{},
		nil,
		SuspendSettlementSuspend,
	)
	requireNoError(t, err)
	requireNoError(t, channels.Shutdown.Shutdown(ctx))
	if got := controller.State.Sessions.Index(sessionID).State; got != core.SessionStateStopped {
		t.Fatalf("state = %v", got)
	}
}

func TestSuspendUpgradeRenewsTheIdleReservation(t *testing.T) {
	const child = "MJ_TEST_SUSPEND_UPGRADE_RESERVATION"
	if _, isChild := os.LookupEnv(child); !isChild {
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(lifecycleTestsModule, t.Name())).
			Env(child, "1").
			Env(core.LatchRelayMaxProtocol, fmt.Sprint(core.RelaySkipCheckoutHoldersProtocol-1)).
			IsolatedStore(t.TempDir()))
		return
	}
	installIsolatedWriter(t)
	ctx := t.Context()
	_, channels, handle := CloseCutControllerWith(t, ctx, core.SessionStateRunning, false)
	admission := store.SessionAdmission(handle.SessionID)
	reservation, err := ReserveSuspendIdle(ctx, &admission, &channels.Control, handle.SessionID, false)
	requireNoError(t, err)
	t.Cleanup(reservation.Close)
	held := reservation.lease.(controllerRelayLeaseManaged).lease
	if got := held.ConnectionMut().ProtocolVersion(); got != core.RelaySkipCheckoutHoldersProtocol-1 {
		t.Fatalf("protocol = %d", got)
	}
	requireNoError(t, releaseForSuspendUpgrade(ctx, &reservation.lease))
	lease, acquired, err := idleWorkspaceLeaseAcquireForReplacement(ctx, &admission, handle, core.HarnessKindCodex, core.WorkerReplacementOther)
	requireNoError(t, err)
	if !acquired {
		t.Fatal("old suspend barrier blocked upgrade")
	}
	verified, err := lease.verifyForUpgrade(ctx)
	requireNoError(t, err)
	if !verified || lease.commandID == reservation.barrierCommandID {
		t.Fatal("upgrade did not obtain a fresh idle barrier")
	}
	requireNoError(t, lease.Release(ctx))
	replacement, err := ReserveSuspendIdle(ctx, &admission, &channels.Control, handle.SessionID, false)
	requireNoError(t, err)
	t.Cleanup(replacement.Close)
	requireNoError(t, replacement.ConfirmIdle(ctx))
}

func liveStopFixture(t *testing.T) (Controller, *sessionruntime.SessionManagerChannels, *sessionruntime.ManagedSessionHandle) {
	t.Helper()
	installIsolatedWriter(t)
	ctx := t.Context()
	data := os.Getenv("MJ_DATA_DIR")
	origin, clone := initManagedCloneWithOrigin(t, data, core.LatchRelaySession)
	controller, channels, handle := CloseCutControllerWith(t, ctx, core.SessionStateRunning, false)
	session := controller.State.Sessions.IndexMut(core.LatchRelaySession)
	localBare, ok := session.Target.(core.TargetLocatorLocalBare)
	if !ok {
		t.Fatal("expected a local worker")
	}
	workerRoot := localBare.WorkerRoot
	attachLocalManagedClone(session, clone, origin)
	PersistControllerFixture(&controller)
	requireNoError(t, os.MkdirAll(workerRoot, 0o777))
	backend, _, err := controller.workerPlacement(ctx, core.LatchRelaySession)
	requireNoError(t, err)
	launch, err := controller.currentWorkerLaunchConfig(core.LatchRelaySession, &backend)
	requireNoError(t, err)
	requireNoError(t, launch.Write(filepath.Join(workerRoot, "launch.json")))

	identity, err := core.CurrentWorkerIdentity()
	requireNoError(t, err)
	requireNoError(t, core.WorkerSuspendWrite(workerRoot, core.WorkerSuspendCapability, identity))
	core.InstallFakeWorkerFrom(
		core.ScriptOnlyFakeDispatcher(),
		workerRoot,
		"hel",
		fmt.Sprintf(`if [ "$1 $2" = "worker build-id" ]; then
    echo "%s"
    exit 0
fi
if [ "$1 $2" = "worker quiesce" ]; then
    touch %s
    echo "injected quiescence refusal" >&2
    exit 1
fi
%s
`, core.WorkerBuildStamp(), core.PosixQuote(filepath.Join(workerRoot, "quiesced")), teRestartScript("echo alive", "touch "+core.PosixQuote(filepath.Join(workerRoot, "restarted")), LatchRelayProxyCommand(filepath.Join(data, "relay")))),
	)

	return controller, channels, handle
}

func TestSuspendUpgradeRejectsMissingOrStalePreparationBeforeInterrupt(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !checkpointTestsInCloseCutChild(t, core.LateHarnessNotification) {
		return
	}
	installIsolatedWriter(t)
	const id = core.LatchRelaySession
	ctx := t.Context()
	data := os.Getenv("MJ_DATA_DIR")
	source := filepath.Join(data, "worker-source")
	requireNoError(t, os.WriteFile(source, []byte(core.WorkerBuildStamp()), 0o600))
	t.Setenv("MJ_WORKER_BINARY", source)
	t.Setenv(core.LatchRelayMaxProtocol, fmt.Sprint(core.RelayProtocolVersion))
	controller, channels, handle := CloseCutControllerWith(t, ctx, core.SessionStateRunning, true)
	defer shutdownLatchSessionManager(ctx, t, channels)
	WaitUntilTheActorServesAgain(ctx, handle)
	project := filepath.Join(data, "project")
	requireNoError(t, os.MkdirAll(project, 0o700))
	session := controller.State.Sessions.GetMut(id)
	session.ProjectDirectory = &project
	requireNoError(t, store.SaveSession(session))

	request := errors.New("prepare live replacement")
	check := func(ctx context.Context, cancelled bool, want string) {
		t.Helper()
		executor := newRestartCheckpointExecutor()
		executor.cancelled = func() bool { return cancelled }
		admission := store.SessionAdmission(id)
		defer admission.Release()
		upgrade := controller.upgradeSessionWorkerForSuspend(ctx, &admission, id, executor, &channels.Control, nil, true,
			func() { t.Error("accepted suspend upgrade without current preparation") })
		_, err := store.RunAdmitted(ctx, &admission, id, func(ctx context.Context) (struct{}, error) {
			return struct{}{}, upgrade(ctx)
		})
		if err == nil || !strings.Contains(err.Error(), want) || (want == request.Error() && !errors.Is(err, request)) {
			t.Fatalf("upgrade returned %v, want %q", err, want)
		}
		if commands := executor.purposes(); len(commands) != 0 {
			t.Fatalf("unexpected commands during suspend upgrade: %v", commands)
		}
		restart, err := store.LoadWorkerRestart(id)
		requireNoError(t, err)
		if restart != nil {
			t.Fatal("recorded a worker restart")
		}
		requireNoError(t, handle.SyncNow(ctx))
		if prompt := handle.CurrentView().Snapshot.Operational.Get().ActivePrompt; prompt == nil || prompt.CommandID != "seed-running-prompt" {
			t.Fatalf("running turn interrupted: %+v", prompt)
		}
	}
	const missing = "no replacement prepared for the live worker"
	check(ctx, true, "cancelled before the worker was replaced")
	check(ctx, false, missing)
	check(WithCheckpointWorker(ctx, id, &PreparedWorker{}), false, missing)
	attached := func(prepared *PreparedWorker) context.Context {
		return WithCheckpointLifecycleWorker(ctx, id, LifecycleWorker{Prepared: prepared, Request: request})
	}
	check(attached(nil), false, request.Error())
	check(attached(&PreparedWorker{}), false, request.Error())
	failed := errors.New("harness preparation failed")
	check(attached(&PreparedWorker{Err: failed}), false, failed.Error())
	prepared := controller.PrepareSuspendUpgradeWorker(ctx, id, newRestartCheckpointExecutor())
	defer prepared.Close()
	requireNoError(t, prepared.Err)
	prepared.Err = failed
	check(attached(prepared), false, failed.Error())
	prepared.Launch.GithubSubscribe = !prepared.Launch.GithubSubscribe
	check(attached(prepared), false, request.Error())
	check(WithCheckpointWorker(ctx, id, prepared), false, "worker placement or launch settings changed")
}
