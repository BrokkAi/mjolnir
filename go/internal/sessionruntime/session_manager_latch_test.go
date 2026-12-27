// Port of mj-session-runtime/src/session_manager/tests.rs: the idle suspend
// and final live sync tests, which run an actor against the latch stand-in
// relay (see session_manager_relay_test.go for the helpers).

package sessionruntime

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
)

// smLatchTarget is a relay target served by the latch stand-in relay of this
// test binary.
func smLatchTarget(t *testing.T, root string, maxProtocol *uint32) sessiontypes.RelaySessionTarget {
	t.Helper()
	spec := worker.StandInRelayCommand("TestLatchRelayChildServesStdio")
	spec.Env[core.LatchRelayRoot] = root
	if maxProtocol != nil {
		spec.Env[core.LatchRelayMaxProtocol] = strconv.FormatUint(uint64(*maxProtocol), 10)
	}
	return sessiontypes.RelaySessionTarget{SessionID: core.LatchRelaySession, Spec: spec}
}

func smRegisterLatchSession(t *testing.T) {
	t.Helper()
	record := store.CheckpointTestSession(core.LatchRelaySession)
	if err := store.SaveSession(&record); err != nil {
		t.Fatal(err)
	}
}

// smEnterSuspend takes the foreground admission a suspend holds.
func smEnterSuspend(t *testing.T) *core.ForegroundAdmission {
	t.Helper()
	var cancelled atomic.Bool
	admission, err := core.NewRecoveryGate().EnterForeground(context.Background(), core.LatchRelaySession, "suspend",
		core.LifecycleOriginPerson, &cancelled, core.ProcessExecutor{})
	if err != nil {
		t.Fatal(err)
	}
	return admission
}

func TestIdleSuspendPreservesActiveReviewer(t *testing.T) {
	const child = "MJ_TEST_IDLE_SUSPEND_REVIEWER"
	if !smIsChild(child) {
		smRunInIsolatedChild(t, child, "TestIdleSuspendPreservesActiveReviewer")
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	smRegisterLatchSession(t)
	root := t.TempDir()
	// Once the test writes block, the next connection, the reviewer's, holds
	// as it starts until the test releases it.
	block := filepath.Join(root, "block")
	target := smLatchTarget(t, root, nil)
	target.Spec.Env[core.StandInRelayStartHold] = block
	actor := smStartActor(t, target)
	ctx := context.Background()
	handle := &ManagedSessionHandle{SessionID: core.LatchRelaySession, Commands: actor.commands, Releases: actor.releases, View: actor.view}
	if err := handle.SyncNow(ctx); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(block, []byte("block"), 0o644); err != nil {
		t.Fatal(err)
	}
	type reviewed struct {
		outcome client.ReviewerOutcome
		err     error
	}
	reviewer := make(chan reviewed, 1)
	reviewerHandle := handle.Clone()
	go func() {
		outcome, err := reviewerHandle.Reviewer(ctx, client.ReviewerActionCaptureDelta{})
		reviewer <- reviewed{outcome: outcome, err: err}
	}()
	smEventually(t, 10*time.Second, "the reviewer started", func() bool {
		_, err := os.Stat(block + ".reached")
		return err == nil
	})
	admission := smEnterSuspend(t)
	_, err := handle.LeaseConnectionForIdleSuspend(ctx, admission, "barrier")
	if err == nil || !strings.Contains(err.Error(), "review in progress") {
		t.Fatalf("lease for idle suspend: %v, want a review in progress refusal", err)
	}
	select {
	case <-reviewer:
		t.Fatal("suspend must not cancel the reviewer")
	default:
	}
	if err := os.WriteFile(block+".release", []byte("release"), 0o644); err != nil {
		t.Fatal(err)
	}
	select {
	case result := <-reviewer:
		if result.err != nil && strings.Contains(result.err.Error(), "cancelled for session lifecycle") {
			t.Fatalf("suspend cancelled the reviewer: %v", result.err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the reviewer never finished")
	}
	if err := handle.SyncNow(ctx); err != nil {
		t.Fatal(err)
	}
	admission.Release()
	actor.retirement.SendReplace(true)
	<-actor.done
}

func TestIdleSuspendOldWorkerRefusesAndKeepsConnectionUsable(t *testing.T) {
	const child = "MJ_TEST_IDLE_SUSPEND_OLD_WORKER"
	if !smIsChild(child) {
		smRunInIsolatedChild(t, child, "TestIdleSuspendOldWorkerRefusesAndKeepsConnectionUsable")
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	smRegisterLatchSession(t)
	root := t.TempDir()
	old := core.RelayAtomicSuspendProtocol - 1
	actor := smStartActor(t, smLatchTarget(t, root, &old))
	ctx := context.Background()
	handle := &ManagedSessionHandle{SessionID: core.LatchRelaySession, Commands: actor.commands, Releases: actor.releases, View: actor.view}
	admission := smEnterSuspend(t)
	_, err := handle.LeaseConnectionForIdleSuspend(ctx, admission, "barrier")
	if err == nil || !strings.Contains(err.Error(), "worker predates atomic suspend") {
		t.Fatalf("lease for idle suspend: %v, want a refusal naming the old worker", err)
	}
	lease, err := handle.LeaseConnection(ctx, admission)
	if err != nil {
		t.Fatal(err)
	}
	lease.Release()
	admission.Release()
	actor.retirement.SendReplace(true)
	<-actor.done
}

func TestIdleSuspendRefusesBufferedTurnBeforeBarrierReady(t *testing.T) {
	const child = "MJ_TEST_IDLE_SUSPEND_BUFFERED_TURN"
	if !smIsChild(child) {
		smRunInIsolatedChild(t, child, "TestIdleSuspendRefusesBufferedTurnBeforeBarrierReady")
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	smRegisterLatchSession(t)
	root := t.TempDir()
	current := core.RelayProtocolVersion
	if err := os.WriteFile(filepath.Join(root, "idle-suspend-buffered-turn"), []byte("race"), 0o644); err != nil {
		t.Fatal(err)
	}
	actor := smStartActor(t, smLatchTarget(t, root, &current))
	ctx := context.Background()
	handle := &ManagedSessionHandle{SessionID: core.LatchRelaySession, Commands: actor.commands, Releases: actor.releases, View: actor.view}
	admission := smEnterSuspend(t)
	_, err := handle.LeaseConnectionForIdleSuspend(ctx, admission, "barrier-command")
	if err == nil {
		t.Fatal("a buffered turn was suspended")
	}
	message := err.Error()
	if !strings.Contains(message, "the harness is in a turn") || !strings.Contains(message, "--interrupt") {
		t.Fatalf("message = %q", message)
	}
	lease, err := handle.LeaseConnection(ctx, admission)
	if err != nil {
		t.Fatal(err)
	}
	snapshot := lease.ConnectionMut().Snapshot()
	if snapshot.Operational.Get().Execution != core.RelayExecutionStateRunning {
		t.Fatalf("execution = %v, want Running", snapshot.Operational.Get().Execution)
	}
	if snapshot.Operational.Get().CheckpointBarrier != nil {
		t.Fatal("the refused suspend left a checkpoint barrier")
	}
	_, busy, err := lease.ConnectionMut().ReserveSuspendIdle(ctx, "next-barrier")
	if err != nil {
		t.Fatal(err)
	}
	if _, running := busy.(core.SuspendBusyReasonRunningOrStartingTurn); !running {
		t.Fatalf("busy = %#v, want RunningOrStartingTurn", busy)
	}
	lease.Release()
	admission.Release()
	actor.retirement.SendReplace(true)
	<-actor.done
}

// smFinalSync asks the actor for a final live sync and returns its answer.
func smFinalSync(t *testing.T, commands async.MpscSender[ActorCommand]) *async.OneshotReceiver[async.Result[FinalSyncReceipt]] {
	t.Helper()
	reply, response := async.NewOneshot[async.Result[FinalSyncReceipt]]()
	err := commands.Send(context.Background(), ActorCommandFinalLiveSync{Trigger: "test", HistoryOnly: false, Repositories: nil, Reply: reply})
	if err != nil {
		t.Fatal(err)
	}
	return response
}

func smWaitConnected(t *testing.T, actor *smActorChannels) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := actor.view.WaitFor(ctx, func(view client.ManagedSessionView) bool { return view.Connected }); err != nil {
		t.Fatalf("old worker connection: %v", err)
	}
}

func TestFinalLiveSyncOldWorkerFailsWaiter(t *testing.T) {
	const child = "MJ_TEST_FINAL_SYNC_OLD_WORKER"
	if !smIsChild(child) {
		smRunInIsolatedChild(t, child, "TestFinalLiveSyncOldWorkerFailsWaiter")
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	smRegisterLatchSession(t)
	root := t.TempDir()
	old := core.RelayLiveSyncProtocol - 1
	actor := smStartActor(t, smLatchTarget(t, root, &old))
	smWaitConnected(t, actor)
	response := smFinalSync(t, actor.commands)
	answer := smMustRecv(t, response, 10*time.Second, "the final waiter must finish")
	if answer.Err == nil || !strings.Contains(answer.Err.Error(), "protocol too old") {
		t.Fatalf("error = %v, want a protocol too old failure", answer.Err)
	}
	actor.retirement.SendReplace(true)
	<-actor.done
}

func TestFinalLiveSyncManagedWorker105FailsWaiter(t *testing.T) {
	const child = "MJ_TEST_FINAL_SYNC_MANAGED_105"
	if !smIsChild(child) {
		smRunInIsolatedChild(t, child, "TestFinalLiveSyncManagedWorker105FailsWaiter")
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	smRegisterLatchSession(t)
	root := t.TempDir()
	old := core.RelayManagedWorktreeSyncProtocol - 1
	target := smLatchTarget(t, root, &old)
	commandsTx, commandsRx := async.NewMpsc[ActorCommand](4)
	releases := async.NewUnbounded[ReturnedConnection]()
	retirementTx, retirementRx := async.NewWatch(false)
	viewTx := async.NewWatchCell(client.ManagedSessionView{})
	viewRx := viewTx.Reader()
	updates, _ := CoalescedUpdateChannel()
	_, recoveryRx := async.NewWatch(target.WorkerRecovery)
	var provider SyncRepositoryProvider = func(string, *[]core.SyncRepository) (SyncInputs, error) {
		return SyncInputsFromRepositories([]core.SyncRepository{{ID: "repo", Checkout: "/repo", Primary: true, Managed: true}}), nil
	}
	if !updates.SyncRepositories.Set(provider) {
		t.Fatal("install provider")
	}
	done := make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		defer close(done)
		RunSessionActor(ctx, target, commandsRx, releases, retirementRx, viewTx, updates, recoveryRx)
	}()
	waiting, stop := context.WithTimeout(context.Background(), 10*time.Second)
	defer stop()
	if _, err := viewRx.WaitFor(waiting, func(view client.ManagedSessionView) bool { return view.Connected }); err != nil {
		t.Fatalf("old worker connection: %v", err)
	}
	response := smFinalSync(t, commandsTx)
	answer := smMustRecv(t, response, 10*time.Second, "the final waiter must finish")
	want := "worker does not support managed linked-worktree capture for final sync"
	if answer.Err == nil || !strings.Contains(answer.Err.Error(), want) {
		t.Fatalf("error = %v, want %q", answer.Err, want)
	}
	retirementTx.SendReplace(true)
	<-done
}

func TestFinalLiveSyncWaiterFailsWhenActorDrops(t *testing.T) {
	// A worker that never says hello keeps the actor in its first sync, so
	// the final sync waits in the actor's queue.
	hung := smTarget("sh")
	commands, receiver := async.NewMpsc[ActorCommand](1)
	releases := async.NewUnbounded[ReturnedConnection]()
	_, retirement := async.NewWatch(false)
	viewTx := async.NewWatchCell(client.ManagedSessionView{})
	updates, _ := CoalescedUpdateChannel()
	_, recovery := async.NewWatch(hung.WorkerRecovery)
	ctx, drop := context.WithCancel(context.Background())
	defer drop()
	done := make(chan struct{})
	go func() {
		defer close(done)
		RunSessionActor(ctx, hung, receiver, releases, retirement, viewTx, updates, recovery)
	}()
	slot := updates.SessionGate.ProjectMemorySyncSlot(hung.SessionID)
	guard, err := slot.Checkpoint(ctx)
	if err != nil {
		t.Fatal(err)
	}
	reply, response := async.NewOneshot[async.Result[FinalSyncReceipt]]()
	if err := commands.Send(ctx, ActorCommandFinalLiveSync{Context: ctx, Trigger: "test", selection: guard, Reply: reply}); err != nil {
		t.Fatal(err)
	}
	if _, pending, _ := response.TryRecv(); !pending {
		t.Fatal("the waiter was answered before the actor dropped")
	}
	// Dropping the actor drops what it still holds: the waiter's reply closes.
	drop()
	<-done
	waiting, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if answer, err := response.Recv(waiting); err == nil && answer.Err == nil {
		t.Fatal("a dropped actor completed the final sync")
	}
	if err := slot.WaitAvailable(waiting); err != nil {
		t.Fatalf("actor dropped the request but held the publication slot: %v", err)
	}
}

// smMissingWorkspaceNotice runs an actor whose worker is dead and whose
// working directory is missing, and returns the published notice and the
// error a pending final sync receives.
func smMissingWorkspaceNotice(t *testing.T, missing string) (notice string, waiter error) {
	t.Helper()
	target := sessiontypes.RelaySessionTarget{
		SessionID: core.LeasedRelaySession,
		Spec:      core.NewCommandSpec("sh", []string{"-c", "exit 1"}),
		WorkerRecovery: &sessiontypes.WorkerRecoveryPlan{
			SourceTarget:  smRecoverySourceTarget(),
			Workspace:     &sessiontypes.WorkerWorkspace{Target: core.ManagedWorktreeTargetLocal{}, Directory: missing},
			LivenessProbe: smControlPlan(core.NewCommandSpec("printf", []string{"dead\n"})),
			Restart: targets.WorkerControlPlanFromCommandPlan(core.CommandPlan{
				Description: "unused",
				Commands:    []core.CommandSpec{},
			}),
		},
	}
	commandsTx, commandsRx := async.NewMpsc[ActorCommand](4)
	releases := async.NewUnbounded[ReturnedConnection]()
	retirementTx, retirementRx := async.NewWatch(false)
	viewTx := async.NewWatchCell(client.ManagedSessionView{})
	updates, _ := CoalescedUpdateChannel()
	_, recoveryRx := async.NewWatch(target.WorkerRecovery)
	response := smFinalSync(t, commandsTx)
	done := make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		defer close(done)
		RunSessionActor(ctx, target, commandsRx, releases, retirementRx, viewTx, updates, recoveryRx)
	}()
	answer := smMustRecv(t, response, 15*time.Second, "the pending final waiter must finish")
	waiting, stop := context.WithTimeout(context.Background(), 15*time.Second)
	defer stop()
	view, err := viewTx.Reader().WaitFor(waiting, func(view client.ManagedSessionView) bool {
		return view.Error != nil && view.Error.Kind == wiretypes.ViewErrorKindTargetMissing
	})
	if err != nil {
		t.Fatalf("missing workspace was not reported: %v", err)
	}
	retirementTx.SendReplace(true)
	<-done
	return view.Error.Message, answer.Err
}

// A pending final sync fails with the missing working directory, and the
// notice's advice matches the state the daemon then records with it: Error,
// which Resume repairs, when the session has a recovery copy; Lost, which
// Resume cannot restore, when it has none.
func TestFinalLiveSyncPendingWaiterFailsWhenWorkspaceMissing(t *testing.T) {
	const child = "MJ_TEST_FINAL_SYNC_MISSING_WORKSPACE"
	if !smIsChild(child) {
		smRunInIsolatedChild(t, child, "TestFinalLiveSyncPendingWaiterFailsWhenWorkspaceMissing")
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	smRegisterWithRecoveryTarget(t)
	missing := filepath.Join(t.TempDir(), "missing")
	trace := core.MjCommand("trace --session " + core.LeasedRelaySession)
	check := func(withCopy bool, want, refuse string, recorded core.SessionState) {
		t.Helper()
		record, err := store.LoadSessionRecord(core.LeasedRelaySession)
		if err != nil || record == nil {
			t.Fatalf("load session: %v", err)
		}
		record.State = core.SessionStateRunning
		if withCopy {
			record.Checkpoint = &core.CheckpointMetadata{
				ArchivePath:   filepath.Join(t.TempDir(), "checkpoint.tar.zst"),
				Sha256:        strings.Repeat("a", 64),
				CreatedAt:     "2026-12-27T00:00:00Z",
				EventFrontier: 1,
			}
		}
		if err := store.SaveSession(record); err != nil {
			t.Fatal(err)
		}
		notice, waiter := smMissingWorkspaceNotice(t, missing)
		if waiter == nil || !strings.Contains(waiter.Error(), "the session's target is missing; "+notice) {
			t.Fatalf("final waiter error %v does not carry the notice %q", waiter, notice)
		}
		if strings.Contains(notice, missing) || !strings.Contains(notice, trace) {
			t.Fatalf("notice names its path or lacks %s: %s", trace, notice)
		}
		if !strings.Contains(notice, want) || strings.Contains(notice, refuse) {
			t.Fatalf("notice %q must say %q and not %q", notice, want, refuse)
		}
		state, marked, err := store.MarkSessionTargetMissing(core.LeasedRelaySession, notice, "2026-12-27T00:01:00Z")
		if err != nil || !marked || state != recorded {
			t.Fatalf("recording the notice = %v, %v, %v; want %v", state, marked, err, recorded)
		}
	}
	check(false, "no recovery copy", "Resume", core.SessionStateLost)
	check(true, "Resume can try to rebuild", "no recovery copy", core.SessionStateError)
}
