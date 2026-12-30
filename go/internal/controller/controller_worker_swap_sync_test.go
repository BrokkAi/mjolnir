//go:build !windows

package controller

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
)

// syncSwapExecutor looks at the session's sync slot when the swap stops the
// worker, then fails the stop so that no replacement process is needed.
type syncSwapExecutor struct {
	suspendHandoffExecutor
	syncs    *core.ProjectMemorySyncSlot
	ended    atomic.Bool
	stops    int
	tooEarly bool
	unheld   bool
	// cancelAfterSync cancels the operation once the wait for the sync is over.
	cancelAfterSync bool
	// cancelAtSwap cancels the operation when a suspend upgrade takes its
	// worker swap, after the sync wait and the interrupt and before the idle
	// reservation.
	cancelAtSwap bool
	syncHeld     atomic.Bool
	cancelled    atomic.Bool
}

func (e *syncSwapExecutor) BeginResumableWork() error {
	if e.cancelAtSwap && e.syncHeld.Load() {
		e.cancelled.Store(true)
	}
	return e.suspendHandoffExecutor.BeginResumableWork()
}

func (e *syncSwapExecutor) EndResumableWork(label string) error {
	if label == syncHeldAdmissionLabel {
		e.syncHeld.Store(true)
		if e.cancelAfterSync {
			e.cancelled.Store(true)
		}
	}
	return e.suspendHandoffExecutor.EndResumableWork(label)
}

func (e *syncSwapExecutor) CancellationRequested() bool { return e.cancelled.Load() }

func (e *syncSwapExecutor) CancellationRequestedWithoutDeadline() bool { return e.cancelled.Load() }

func (e *syncSwapExecutor) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	if command.Purpose != "stop Mjolnir worker daemon" {
		return e.suspendHandoffExecutor.Execute(command)
	}
	e.observeStop()
	return core.CommandOutput{Status: 1}, nil
}

func (e *syncSwapExecutor) observeStop() {
	e.stops++
	e.tooEarly = e.tooEarly || !e.ended.Load()
	if guard, free := e.syncs.TryExclusive(); free {
		guard.Release()
		e.unheld = true
	}
}

// Hard-won: #2951: worker upgrades stopped workers under a running live sync, which failed with a broken pipe.
func TestWorkerSwapWaitsForTheRunningSyncBeforeItStopsTheWorker(t *testing.T) {
	if !checkpointTestsInCloseCutChild(t, core.LateHarnessNotification) {
		return
	}
	controller, channels := suspendUpgradeFixture(t)
	const id = core.LatchRelaySession
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	// The automatic upgrade reads its launch settings again from disk.
	_, _, err := core.ConfigUpdate(func(config *core.Config) (struct{}, error) {
		*config = controller.Config
		return struct{}{}, nil
	})
	requireNoError(t, err)
	slot := channels.Control.SessionGate.ProjectMemorySyncSlot(id)
	older := "older-build"
	for _, swap := range []struct {
		name string
		// lifecycle: a person's request, which cancels the running sync and
		// holds handoff admission. An automatic upgrade gives way instead.
		lifecycle bool
		// prepare runs on the test's goroutine, which alone may fail the
		// test, and returns the swap.
		prepare func(t *testing.T, admission *core.SessionAdmission, executor core.CommandExecutor) func() error
	}{
		{"automatic upgrade", false, func(_ *testing.T, admission *core.SessionAdmission, executor core.CommandExecutor) func() error {
			return func() error {
				outcome, err := controller.UpgradeSessionWorker(ctx, admission, id, executor, &channels.Control, &older)
				if _, deferred := outcome.(WorkerUpgradeOutcomeDeferred); err == nil && !deferred {
					return fmt.Errorf("the upgrade ended before the stop: %#v", outcome)
				}
				return err
			}
		}},
		{"restart", true, func(t *testing.T, admission *core.SessionAdmission, executor core.CommandExecutor) func() error {
			worker := preparedRestart(t, ctx, controller, executor)
			return func() error {
				return controller.RestartSessionWorker(ctx, admission, id, executor, &channels.Control, false, grantTestRestart, func() {}, worker, nil)
			}
		}},
		{"suspend upgrade", true, func(t *testing.T, admission *core.SessionAdmission, executor core.CommandExecutor) func() error {
			ctx := WithCheckpointWorker(ctx, id, preparedRestart(t, ctx, controller, executor).Prepared)
			return func() error {
				_, err := store.RunAdmitted(ctx, admission, id, func(ctx context.Context) (struct{}, error) {
					return struct{}{}, controller.upgradeSessionWorkerForSuspend(ctx, admission, id, executor, &channels.Control, nil, false, func() {})(ctx)
				})
				return err
			}
		}},
	} {
		t.Run(swap.name, func(t *testing.T) {
			var running *core.ProjectMemorySyncGuard
			var turn context.Context
			for started := false; !started; {
				requireNoError(t, slot.WaitAvailable(ctx))
				running, turn, started = slot.StartTurn()
			}
			defer running.Release()
			executor := &syncSwapExecutor{suspendHandoffExecutor: suspendHandoffExecutor{CommandExecutor: newRestartCheckpointExecutor()}, syncs: slot}
			if swap.lifecycle {
				requireNoError(t, executor.EndResumableWork("lifecycle"))
				defer func() { requireNoError(t, executor.BeginResumableWork()) }()
			}
			admission := store.SessionAdmission(id)
			defer admission.Release()
			swapped := make(chan error, 1)
			run := swap.prepare(t, &admission, executor)
			go func() { swapped <- run() }()
			select {
			case <-ctx.Done():
				t.Fatal("the swap neither ended nor cancelled the sync")
			case <-turn.Done():
				if !swap.lifecycle {
					t.Error("the automatic upgrade cancelled the running sync")
				}
			case err := <-swapped:
				if swap.lifecycle || err != nil {
					t.Fatalf("the swap ended without cancelling the sync: %v", err)
				}
				go func() {
					// The actor can start a sync of its own between two attempts.
					var err error
					for err == nil {
						if err = slot.WaitAvailable(ctx); err == nil {
							err = run()
						}
						if err == nil {
							err = ctx.Err()
						}
					}
					swapped <- err
				}()
			}
			// A sync can take long to end, and a daemon handoff must not wait for it.
			if labels := core.UpgradeActiveLabels(); len(labels) != 0 {
				t.Errorf("the swap waits for the sync under handoff admission: %v", labels)
			}
			executor.ended.Store(true)
			running.Release()
			err := <-swapped
			if executor.stops == 0 {
				t.Fatalf("the swap never stopped the worker: %v", err)
			}
			if executor.tooEarly || executor.unheld {
				t.Fatalf("stopped the worker before the sync ended = %v, with the slot free = %v", executor.tooEarly, executor.unheld)
			}
			requireNoError(t, slot.WaitAvailable(ctx))
			// The failed stop left its restart intent, which refuses the next swap.
			owner, err := store.WorkerPermitAcquire(ctx, id, &admission)
			requireNoError(t, err)
			defer owner.Release()
			pending, err := store.LoadWorkerRestart(id)
			requireNoError(t, err)
			requireNoError(t, store.FinishWorkerRestart(owner.Scope(ctx), id, pending.OperationID))
		})
	}
	// Cancellation can win the control before its executor flag is visible.
	for _, tc := range []struct {
		name            string
		cancelAfterSync bool
		grantCommit     func() bool
	}{
		{"restart cancelled as the sync ends", true, grantTestRestart},
		{"restart cancelled at commit", false, func() bool { return false }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			executor := &syncSwapExecutor{suspendHandoffExecutor: suspendHandoffExecutor{CommandExecutor: newRestartCheckpointExecutor()}, syncs: slot, cancelAfterSync: tc.cancelAfterSync}
			requireNoError(t, executor.EndResumableWork("lifecycle"))
			defer func() { requireNoError(t, executor.BeginResumableWork()) }()
			admission := store.SessionAdmission(id)
			defer admission.Release()
			worker := preparedRestart(t, ctx, controller, executor)
			err := controller.RestartSessionWorker(ctx, &admission, id, executor, &channels.Control, true,
				tc.grantCommit, func() { t.Error("accepted a cancelled restart") }, worker, nil)
			pending, loadErr := store.LoadWorkerRestart(id)
			requireNoError(t, loadErr)
			if !errors.Is(err, core.ErrOperationCancelled) || executor.stops != 0 || pending != nil {
				t.Fatalf("restart returned %v, stopped the worker %d times and left a restart intent = %v", err, executor.stops, pending != nil)
			}
			requireNoError(t, slot.WaitAvailable(ctx))
		})
	}
	// A hold published while the Restart waits for the sync refuses it
	// before the worker is replaced, as a cancel does.
	t.Run("restart held as the sync ends", func(t *testing.T) {
		executor := &syncSwapExecutor{suspendHandoffExecutor: suspendHandoffExecutor{CommandExecutor: newRestartCheckpointExecutor()}, syncs: slot}
		requireNoError(t, executor.EndResumableWork("lifecycle"))
		defer func() { requireNoError(t, executor.BeginResumableWork()) }()
		admission := store.SessionAdmission(id)
		defer admission.Release()
		worker := preparedRestart(t, ctx, controller, executor)
		holds := func(string) (l10n.Message, bool) { return l10n.Message{}, executor.syncHeld.Load() }
		err := controller.RestartSessionWorker(ctx, &admission, id, executor, &channels.Control, true, grantTestRestart, func() { t.Error("accepted a held restart") }, worker, holds)
		pending, loadErr := store.LoadWorkerRestart(id)
		requireNoError(t, loadErr)
		if !isAccountHold(err) || executor.stops != 0 || pending != nil {
			t.Fatalf("a held restart returned %v, stopped the worker %d times and left a restart intent = %v", err, executor.stops, pending != nil)
		}
		requireNoError(t, slot.WaitAvailable(ctx))
	})
	// A cancel that arrives after the interrupt and before the swap is
	// accepted stops it before acceptance, with nothing changed or held.
	for _, interrupt := range []bool{false, true} {
		t.Run(fmt.Sprintf("suspend upgrade cancelled after the interrupt, interrupt=%v", interrupt), func(t *testing.T) {
			executor := &syncSwapExecutor{suspendHandoffExecutor: suspendHandoffExecutor{CommandExecutor: newRestartCheckpointExecutor()}, syncs: slot, cancelAtSwap: true}
			ctx := WithCheckpointWorker(ctx, id, preparedRestart(t, ctx, controller, executor).Prepared)
			requireNoError(t, executor.EndResumableWork("lifecycle"))
			defer func() { requireNoError(t, executor.BeginResumableWork()) }()
			admission := store.SessionAdmission(id)
			defer admission.Release()
			_, err := store.RunAdmitted(ctx, &admission, id, func(ctx context.Context) (struct{}, error) {
				return struct{}{}, controller.upgradeSessionWorkerForSuspend(ctx, &admission, id, executor, &channels.Control, nil, interrupt, func() { t.Error("accepted a cancelled worker upgrade") })(ctx)
			})
			pending, loadErr := store.LoadWorkerRestart(id)
			requireNoError(t, loadErr)
			if pending != nil {
				// Retired here so that one failure does not refuse the next case.
				owner, err := store.WorkerPermitAcquire(ctx, id, &admission)
				requireNoError(t, err)
				requireNoError(t, store.FinishWorkerRestart(owner.Scope(ctx), id, pending.OperationID))
				owner.Release()
			}
			if !executor.cancelled.Load() || !errors.Is(err, core.ErrOperationCancelled) || executor.stops != 0 || pending != nil {
				t.Fatalf("cancelled=%v: a cancelled worker upgrade returned %v, stopped the worker %d times and left a restart intent = %v", executor.cancelled.Load(), err, executor.stops, pending != nil)
			}
			requireNoError(t, slot.WaitAvailable(ctx))
			// The idle reservation was given back: the worker can be reserved again.
			handle, err := channels.Control.WaitForSession(ctx, id, upgradeLeaseTimeout)
			requireNoError(t, err)
			lease, acquired, err := idleWorkspaceLeaseAcquireForReplacement(ctx, &admission, handle, controller.State.Sessions.GetShared(id).HarnessKind, core.WorkerReplacementOther)
			requireNoError(t, err)
			if !acquired {
				t.Fatal("the worker could not be reserved after the cancelled upgrade")
			}
			requireNoError(t, lease.Release(ctx))
		})
	}
}

// checkSyncBeforeStop holds a sync turn on slot and runs a worker stop: the stop
// must cancel the turn, wait for it without handoff admission and stop only
// while it holds the slot. Leasing the actor's relay does not end a running
// sync, which reads the worker over a connection of its own.
func checkSyncBeforeStop(t *testing.T, slot *core.ProjectMemorySyncSlot, base core.CommandExecutor, run func(context.Context, *syncSwapExecutor) error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	var running *core.ProjectMemorySyncGuard
	var turn context.Context
	for started := false; !started; {
		requireNoError(t, slot.WaitAvailable(ctx))
		running, turn, started = slot.StartTurn()
	}
	defer running.Release()
	executor := &syncSwapExecutor{suspendHandoffExecutor: suspendHandoffExecutor{CommandExecutor: base}, syncs: slot}
	requireNoError(t, executor.EndResumableWork("lifecycle"))
	defer func() { requireNoError(t, executor.BeginResumableWork()) }()
	done := make(chan error, 1)
	go func() { done <- run(ctx, executor) }()
	select {
	case <-ctx.Done():
		t.Fatal("timed out waiting for sync cancellation")
	case err := <-done:
		t.Fatalf("operation ended with live sync still holding the slot: stops=%d before sync ended=%v: %v", executor.stops, executor.tooEarly, err)
	case <-turn.Done():
	}
	// The actor can hold separate admission for a pending session update.
	// Cancellation signals that the lifecycle has yielded. It cannot take
	// admission back until we release the running turn below.
	if executor.slot != nil {
		t.Error("the lifecycle waited for sync under handoff admission")
	}
	executor.ended.Store(true)
	running.Release()
	err := <-done
	if executor.stops == 0 || executor.tooEarly || executor.unheld {
		t.Fatalf("stops=%d before sync ended=%v slot free=%v: %v", executor.stops, executor.tooEarly, executor.unheld, err)
	}
	requireNoError(t, slot.WaitAvailable(ctx))
}

func TestMoveWaitsForSyncBeforeReplacingSource(t *testing.T) {
	if !checkpointTestsInCloseCutChild(t, core.LateHarnessNotification) {
		return
	}
	controller, channels := suspendUpgradeFixture(t)
	const id = core.LatchRelaySession
	operation := SourceRecoveryOperation(controller.State.Sessions.Index(id))
	operation.SourceCheckpointOnly = true
	admission := store.SessionAdmission(id)
	defer admission.Release()
	var relay MoveSourceRelay
	defer relay.Drop()
	checkSyncBeforeStop(t, channels.Control.SessionGate.ProjectMemorySyncSlot(id), newRestartCheckpointExecutor(), func(ctx context.Context, e *syncSwapExecutor) error {
		return controller.prepareMoveSourceCheckpoint(ctx, &admission, id, e, &channels.Control, &operation, &relay, nil, nil)
	})
}

func TestChildCloseWaitsForSyncBeforeStop(t *testing.T) {
	if !checkpointTestsInCloseCutChild(t, core.LateHarnessNotification) {
		return
	}
	controller, channels := suspendUpgradeFixture(t)
	const id = core.LatchRelaySession
	relation := failedSubagentRelation(id)
	controller.State.Subagents.Insert(id, core.SubagentMetadataFrom(&relation))
	admission := store.SessionAdmission(id)
	defer admission.Release()
	checkSyncBeforeStop(t, channels.Control.SessionGate.ProjectMemorySyncSlot(id), newRestartCheckpointExecutor(), func(ctx context.Context, e *syncSwapExecutor) error {
		// The relay Close stops this worker without a shell command.
		_, err := controller.SuspendSubagentControlled(ctx, &admission, id, e, &channels.Control, func(context.Context) error {
			e.observeStop()
			return nil
		})
		return err
	})
}

func TestMoveRecoveryWaitsForSyncBeforeStop(t *testing.T) {
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	controller, id, operation := cleanMoveCaptureFixture(t)
	manager, err := sessionruntime.SpawnSessionManager(t.Context())
	requireNoError(t, err)
	defer shutdownLatchSessionManager(context.Background(), t, manager)
	admission := store.SessionAdmission(id)
	defer admission.Release()
	checkSyncBeforeStop(t, manager.Control.SessionGate.ProjectMemorySyncSlot(id), core.ProcessExecutor{}, func(ctx context.Context, e *syncSwapExecutor) error {
		_, err := store.RunAdmitted(ctx, &admission, id, func(ctx context.Context) (struct{}, error) {
			return struct{}{}, controller.recoverMoveFinalCapture(ctx, &admission, id, &operation, e, &manager.Control)
		})
		return err
	})
}

// #3353: Suspend replaces an unsealed checkpoint worker whose launch lacks
// the requested capture scope. The actor's relay lease cannot stop a live
// sync that already owns a separate connection.
func TestSuspendWaitsForSyncBeforeReplacingUnscopedWorker(t *testing.T) {
	if !checkpointTestsInCloseCutChild(t, core.LateHarnessNotification) {
		return
	}
	installIsolatedWriter(t)
	controller, channels, _ := unscopedCheckpointWorker(t, t.Context())
	defer shutdownLatchSessionManager(context.Background(), t, channels)
	const id = core.LatchRelaySession
	admission := store.SessionAdmission(id)
	defer admission.Release()
	base := newFenceFixtureExecutor(t, core.ProcessExecutor{})
	base.publishFiles = true
	checkSyncBeforeStop(t, channels.Control.SessionGate.ProjectMemorySyncSlot(id), base, func(ctx context.Context, e *syncSwapExecutor) error {
		_, err := controller.SuspendSessionManagedControlled(ctx, &admission, id, e, &channels.Control, &core.SuspendConsent{}, nil, SuspendSettlementSuspend, CheckpointRetryWithoutCheckpoint)
		return err
	})
}

func TestSuspendRecordsCancellationWhileJoiningSync(t *testing.T) {
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	const id = "cancel-while-joining-sync"
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	controller, root := interruptedLocalSuspendFixture(t, t.TempDir(), id)
	checkout := t.TempDir()
	controller.State.Sessions.IndexMut(id).ProjectDirectory = &checkout
	PersistControllerFixture(&controller)
	attempt, err := originDeltaSuspendLoad(&controller, id, core.ProcessExecutor{})
	requireNoError(t, err)
	requireNoError(t, attempt.accept(core.ProcessExecutor{}, true, true))
	consent := core.SuspendConsent{}
	requireNoError(t, store.SaveSuspensionIntent(controller.State.Sessions.Index(id), nil, &consent))
	manager := sessionruntime.SessionManagerControl{SessionGate: core.NewRecoveryGate()}
	slot := manager.SessionGate.ProjectMemorySyncSlot(id)
	running, turn, ok := slot.StartTurn()
	if !ok {
		t.Fatal("could not start ordinary sync")
	}
	defer running.Release()
	admission := store.SessionAdmission(id)
	defer admission.Release()
	var cancelled atomic.Bool
	done := make(chan error, 1)
	go func() {
		_, err := controller.RecoverInterruptedCloseManaged(ctx, &admission, id, core.NewCancellableProcessExecutor(&cancelled), &manager, &consent, func(context.Context) error {
			return errors.New("cancelled Suspend entered teardown")
		}, SuspendSettlementSuspend)
		done <- err
	}()
	select {
	case <-turn.Done():
		cancelled.Store(true)
	case err := <-done:
		t.Fatalf("recovery ended before joining sync: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	var recorded bool
	for !recorded && ctx.Err() == nil {
		recorded, err = store.LoadClosingCancelRequested(id)
		requireNoError(t, err)
		if !recorded {
			time.Sleep(time.Millisecond)
		}
	}
	lifecycleCRequireAbsent(t, filepath.Join(root, core.WorkerSuspendRestart), "restart record")
	running.Release()
	err = <-done
	if !recorded || err == nil || controller.State.Sessions.Index(id).State != core.SessionStateParked {
		t.Fatalf("recorded cancellation before sync ended = %v, recovery = %v", recorded, err)
	}
	requireNoError(t, slot.WaitAvailable(ctx))
}

func TestSuspendRecoveryHonorsClosingCancellationForParkedSession(t *testing.T) {
	checkParkedCancellation(t, false)
}

func TestRepeatedSuspendWithoutCheckpointHonorsClosingCancellation(t *testing.T) {
	checkParkedCancellation(t, true)
}

func checkParkedCancellation(t *testing.T, repeat bool) {
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	const id = "parked-cancel-after-handoff"
	controller, _ := interruptedLocalSuspendFixture(t, t.TempDir(), id)
	checkout := t.TempDir()
	controller.State.Sessions.IndexMut(id).ProjectDirectory = &checkout
	PersistControllerFixture(&controller)
	executor := core.ProcessExecutor{}
	attempt, err := originDeltaSuspendLoad(&controller, id, executor)
	requireNoError(t, err)
	requireNoError(t, attempt.accept(executor, true, true))
	consent := core.SuspendConsent{}
	session := controller.State.Sessions.Index(id)
	requireNoError(t, store.SaveSuspensionIntent(session, nil, &consent))
	requireNoError(t, store.RecordClosingCancelRequested(session))
	if repeat {
		consent.WithoutCheckpoint = true
		consent.ConfirmNoCheckpoint = true
		requireNoError(t, store.SaveSuspensionIntent(session, nil, &consent))
	}
	manager := sessionruntime.SessionManagerControl{SessionGate: core.NewRecoveryGate()}
	admission := store.SessionAdmission(id)
	defer admission.Release()
	_, err = controller.RecoverInterruptedCloseManaged(t.Context(), &admission, id, executor, &manager, &consent, func(context.Context) error {
		t.Fatal("cancelled Suspend entered teardown")
		return nil
	}, SuspendSettlementSuspend)
	if err == nil || controller.State.Sessions.Index(id).State != core.SessionStateParked {
		t.Fatalf("recovery = %v, state = %v", err, controller.State.Sessions.Index(id).State)
	}
}

func TestChildCloseHonorsClosingCancellation(t *testing.T) {
	checkUnsealedCancellation(t, true, "")
}

func TestSuspendWithoutCheckpointHonorsClosingCancellation(t *testing.T) {
	checkUnsealedCancellation(t, false, "")
}

// A close accepted from Error or Lost that finds a live harness on its unsealed
// relay runs the session again: Error or Lost would keep that harness out of
// the sessions that are polled, and its old failure no longer applies.
func TestChildCloseOfAnErrorSessionWithALiveHarnessRunsAgain(t *testing.T) {
	checkUnsealedCancellation(t, true, core.SessionStateError)
}

func TestChildCloseOfALostSessionWithALiveHarnessRunsAgain(t *testing.T) {
	checkUnsealedCancellation(t, true, core.SessionStateLost)
}

func TestSuspendOfAnErrorSessionWithALiveHarnessRunsAgain(t *testing.T) {
	checkUnsealedCancellation(t, false, core.SessionStateError)
}

func TestSuspendOfALostSessionWithALiveHarnessRunsAgain(t *testing.T) {
	checkUnsealedCancellation(t, false, core.SessionStateLost)
}

// source is the state the close was accepted from when it is Error or Lost.
func checkUnsealedCancellation(t *testing.T, child bool, source core.SessionState) {
	if !checkpointTestsInCloseCutChild(t, core.LateHarnessNotification) {
		return
	}
	controller, channels := suspendUpgradeFixture(t)
	const id = core.LatchRelaySession
	session := controller.State.Sessions.IndexMut(id)
	consent := core.SuspendConsent{WithoutCheckpoint: !child, ConfirmNoCheckpoint: !child}
	if source != "" {
		session.State = source
		session.SetLastFailure(core.SessionFailureDestruction, "destroy failed")
		requireNoError(t, store.SaveLifecycleSession(session))
		// The intent keeps an Error or Lost row where it is and records it as
		// the source of the close that publishes Closing next.
		requireNoError(t, store.SaveSuspensionIntent(session, nil, &consent))
	}
	session.State = core.SessionStateClosing
	requireNoError(t, store.SaveLifecycleSession(session))
	if source == "" {
		requireNoError(t, store.SaveSuspensionIntent(session, nil, &consent))
	}
	requireNoError(t, store.RecordClosingCancelRequested(session))
	stored, err := store.LoadSessionRecord(id)
	requireNoError(t, err)
	if source != "" && stored.StateBeforeClose() != source {
		t.Fatalf("the close was accepted from %v, want %v", stored.StateBeforeClose(), source)
	}
	controller.State.Sessions.Insert(id, *stored)
	admission := store.SessionAdmission(id)
	defer admission.Release()
	before := func(context.Context) error {
		return errors.New("cancelled close entered teardown")
	}
	if child {
		relation := failedSubagentRelation(id)
		controller.State.Subagents.Insert(id, core.SubagentMetadataFrom(&relation))
		_, err = controller.SuspendSubagentControlled(t.Context(), &admission, id, newRestartCheckpointExecutor(), &channels.Control, before)
	} else {
		_, err = controller.RecoverInterruptedCloseManaged(t.Context(), &admission, id, newRestartCheckpointExecutor(), &channels.Control, &consent, before, SuspendSettlementSuspend)
	}
	if !errors.Is(err, ErrCloseCancelledBeforeCommit) || controller.State.Sessions.Index(id).State != core.SessionStateRunning {
		t.Fatalf("recovery = %v, state = %v", err, controller.State.Sessions.Index(id).State)
	}
	durable, err := store.LoadSessionRecord(id)
	requireNoError(t, err)
	live := controller.State.Sessions.Index(id)
	if durable.State != core.SessionStateRunning || !durable.HasPollableTarget() || !live.HasPollableTarget() ||
		durable.Target == nil || durable.LastError != nil || live.LastError != nil {
		t.Fatalf("after the cancelled close: durable %v (pollable %v, target %v, last error %v), memory last error %v",
			durable.State, durable.HasPollableTarget(), durable.Target != nil, durable.LastError, live.LastError)
	}
	if vetoed, err := store.LoadClosingCancelRequested(id); err != nil || vetoed {
		t.Fatalf("the closing cancellation was not cleared: %v, %v", vetoed, err)
	}
}

func TestChildCloseFailedCheckpointWorkerStopRetainsError(t *testing.T) {
	if !checkpointTestsInCloseCutChild(t, core.LateHarnessNotification) {
		return
	}
	const id = core.LatchRelaySession
	controller, channels := checkpointOnlyCancellationFixture(t)
	relation := failedSubagentRelation(id)
	controller.State.Subagents.Insert(id, core.SubagentMetadataFrom(&relation))
	session := controller.State.Sessions.IndexMut(id)
	session.State = core.SessionStateClosing
	requireNoError(t, store.SaveLifecycleSession(session))
	requireNoError(t, store.RecordClosingCancelRequested(session))
	admission := store.SessionAdmission(id)
	defer admission.Release()
	var failure error
	checkSyncBeforeStop(t, channels.Control.SessionGate.ProjectMemorySyncSlot(id), newRestartCheckpointExecutor(), func(ctx context.Context, e *syncSwapExecutor) error {
		_, failure = controller.SuspendSubagentControlled(ctx, &admission, id, e, &channels.Control, nil)
		return failure
	})
	checkCancelledCheckpointResult(t, controller, failure, true)
}

func checkCancelledCheckpointRecord(t *testing.T) {
	t.Helper()
	const id = core.LatchRelaySession
	durable, err := store.ReadDurableSessionRecord(id)
	requireNoError(t, err)
	cancelled, err := store.LoadClosingCancelRequested(id)
	requireNoError(t, err)
	if durable.State != core.SessionStateError || durable.Target == nil || cancelled {
		t.Errorf("state = %v, target = %v, cancelled = %v", durable.State, durable.Target, cancelled)
	}
}

func checkCancelledCheckpointResult(t *testing.T, controller *Controller, failure error, failStop bool) {
	t.Helper()
	const id = core.LatchRelaySession
	if failure == nil || (failStop && !strings.Contains(failure.Error(), "stop the checkpoint worker")) {
		t.Errorf("failed stop = %v, recovery = %v", failStop, failure)
	}
	checkCancelledCheckpointRecord(t)
	reloaded, err := store.LoadState()
	requireNoError(t, err)
	for _, session := range []*core.SessionRecord{controller.State.Sessions.Index(id), reloaded.Sessions.Index(id)} {
		if session.State != core.SessionStateError || session.Target == nil {
			t.Errorf("state = %v, target = %v", session.State, session.Target)
		}
	}
}

func checkpointOnlyCancellationFixture(t *testing.T) (*Controller, *sessionruntime.SessionManagerChannels) {
	t.Helper()
	const id = core.LatchRelaySession
	// A checkpoint worker only opens an existing journal.
	root := filepath.Join(os.Getenv("MJ_DATA_DIR"), "relay")
	requireNoError(t, os.MkdirAll(root, 0o700))
	journal, err := worker.DurableRelayOpen(root, id, "1.0.0")
	requireNoError(t, err)
	journal.Shutdown()
	t.Setenv(core.LatchCheckpointOnly, "1")
	return suspendUpgradeFixture(t)
}

func TestCancelledLegacySuspendWithoutCheckpointStopsCheckpointWorker(t *testing.T) {
	checkLegacyCheckpointCancellation(t, false, false)
}

func TestCancelledLegacySuspendWithoutCheckpointFailedStopRetainsError(t *testing.T) {
	checkLegacyCheckpointCancellation(t, true, false)
}

func TestCancelledLegacySuspendWithoutCheckpointHandoffAfterStop(t *testing.T) {
	checkLegacyCheckpointCancellation(t, false, true)
}

func checkLegacyCheckpointCancellation(t *testing.T, failStop, handoff bool) {
	if !checkpointTestsInCloseCutChild(t, core.LateHarnessNotification) {
		return
	}
	const id = core.LatchRelaySession
	controller, channels := checkpointOnlyCancellationFixture(t)
	session := controller.State.Sessions.IndexMut(id)
	session.State = core.SessionStateClosing
	requireNoError(t, store.SaveLifecycleSession(session))
	// Legacy recovery has a durable intent but no ACCEPTED marker.
	consent := core.SuspendConsent{WithoutCheckpoint: true, ConfirmNoCheckpoint: true}
	requireNoError(t, store.SaveSuspensionIntent(session, nil, &consent))
	requireNoError(t, store.RecordClosingCancelRequested(session))
	executor := newRestartCheckpointExecutor()
	execute := executor.execute
	stops := 0
	refused := false
	if handoff {
		executor.endResumable = func(string) error {
			if stops == 0 {
				return nil
			}
			refused = true
			checkCancelledCheckpointRecord(t)
			return core.UpgradeHandoffWaitingRefusal()
		}
	}
	executor.execute = func(command *core.CommandSpec) (core.CommandOutput, error) {
		if command.Purpose == "stop Mjolnir worker daemon" {
			stops++
			checkCancelledCheckpointRecord(t)
			if failStop {
				return core.CommandOutput{Status: 1}, nil
			}
			return core.CommandOutput{Status: 0}, nil
		}
		return execute(command)
	}
	admission := store.SessionAdmission(id)
	defer admission.Release()
	_, failure := controller.RecoverInterruptedCloseManaged(t.Context(), &admission, id, executor, &channels.Control, &consent, func(context.Context) error {
		t.Error("cancelled Suspend entered teardown")
		return errors.New("unexpected teardown")
	}, SuspendSettlementSuspend)
	if stops != 1 || refused != handoff {
		t.Errorf("stops = %d, refused = %v, recovery = %v", stops, refused, failure)
	}
	if handoff {
		reason, _ := core.RefusalOf(failure)
		if code, _ := reason.Code(); code != core.HandoffRefusalCode {
			t.Errorf("expected handoff refusal, got %v", failure)
		}
	}
	checkCancelledCheckpointResult(t, controller, failure, failStop)
}

func TestSuspendUpgradeReusesCheckpointWorkerUnderPermit(t *testing.T) {
	if !checkpointTestsInCloseCutChild(t, core.LateHarnessNotification) {
		return
	}
	controller, channels := suspendUpgradeFixture(t)
	const id = core.LatchRelaySession
	commands := newRestartCheckpointExecutor()
	executor := &syncSwapExecutor{
		suspendHandoffExecutor: suspendHandoffExecutor{CommandExecutor: commands},
		syncs:                  channels.Control.SessionGate.ProjectMemorySyncSlot(id),
		cancelAtSwap:           true,
	}
	prepared := preparedRestart(t, t.Context(), controller, executor)
	ctx := WithCheckpointWorker(t.Context(), id, prepared.Prepared)
	stages := []string{"prepare exact managed harness", "link shared Mjolnir worker into session"}
	before := commands.purposes()
	for _, stage := range stages {
		if !slices.Contains(before, stage) {
			t.Fatalf("checkpoint preparation did not run %q: %v", stage, before)
		}
	}
	requireNoError(t, executor.EndResumableWork("lifecycle"))
	defer func() { requireNoError(t, executor.BeginResumableWork()) }()
	admission := store.SessionAdmission(id)
	defer admission.Release()
	_, err := store.RunAdmitted(ctx, &admission, id, func(ctx context.Context) (struct{}, error) {
		return struct{}{}, controller.upgradeSessionWorkerForSuspend(ctx, &admission, id, executor, &channels.Control, nil, false, func() {
			t.Error("accepted a cancelled worker upgrade")
		})(ctx)
	})
	if !executor.cancelled.Load() || !errors.Is(err, core.ErrOperationCancelled) || executor.stops != 0 {
		t.Fatalf("expected cancellation at swap before stop, got cancelled=%v, err=%v, stops=%d", executor.cancelled.Load(), err, executor.stops)
	}
	underPermit := commands.purposes()[len(before):]
	for _, stage := range stages {
		if slices.Contains(underPermit, stage) {
			t.Errorf("suspend upgrade repeated %q under the worker permit: %v", stage, underPermit)
		}
	}
}
