// Port of mj-session-runtime/src/session_manager/tests.rs: the idle suspend
// and final live sync tests, which run an actor against the latch stand-in
// relay (see session_manager_relay_test.go for the helpers).

package sessionruntime

import (
	"context"
	"fmt"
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
)

// smLatchTarget is a relay target served by the latch stand-in relay of this
// test binary, under the given worker launch script prefix.
func smLatchTarget(t *testing.T, root string, prefix string, maxProtocol *uint32) sessiontypes.RelaySessionTarget {
	t.Helper()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	script := prefix + "\"$0\" -test.run '^TestLatchRelayChildServesStdio$' -test.v | grep --line-buffered '^{'"
	spec := core.NewCommandSpec("sh", []string{"-c", script, executable})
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
	prefix := `if [ -e "$MJ_TEST_LATCH_RELAY_ROOT/block" ]; then touch "$MJ_TEST_LATCH_RELAY_ROOT/reviewer-started"; while [ ! -e "$MJ_TEST_LATCH_RELAY_ROOT/release" ]; do sleep 0.01; done; fi; `
	actor := smStartActor(t, smLatchTarget(t, root, prefix, nil))
	ctx := context.Background()
	handle := &ManagedSessionHandle{SessionID: core.LatchRelaySession, Commands: actor.commands, Releases: actor.releases, View: actor.view}
	if err := handle.SyncNow(ctx); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "block"), []byte("block"), 0o644); err != nil {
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
		_, err := os.Stat(filepath.Join(root, "reviewer-started"))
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
	if err := os.WriteFile(filepath.Join(root, "release"), []byte("release"), 0o644); err != nil {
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
	actor := smStartActor(t, smLatchTarget(t, root, "", &old))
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
	actor := smStartActor(t, smLatchTarget(t, root, "", &current))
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
	actor := smStartActor(t, smLatchTarget(t, root, "", &old))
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
	target := smLatchTarget(t, root, "", &old)
	commandsTx, commandsRx := async.NewMpsc[ActorCommand](4)
	releases := async.NewUnbounded[ReturnedConnection]()
	retirementTx, retirementRx := async.NewWatch(false)
	viewTx, viewRx := async.NewWatch(client.ManagedSessionView{})
	updates, _ := CoalescedUpdateChannel()
	_, recoveryRx := async.NewWatch(target.WorkerRecovery)
	var provider SyncRepositoryProvider = func(context.Context, string, *[]core.SyncRepository) (SyncInputs, error) {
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
	viewTx, _ := async.NewWatch(client.ManagedSessionView{})
	updates, _ := CoalescedUpdateChannel()
	_, recovery := async.NewWatch(hung.WorkerRecovery)
	ctx, drop := context.WithCancel(context.Background())
	defer drop()
	done := make(chan struct{})
	go func() {
		defer close(done)
		RunSessionActor(ctx, hung, receiver, releases, retirement, viewTx, updates, recovery)
	}()
	response := smFinalSync(t, commands)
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
}

func TestFinalLiveSyncPendingWaiterFailsWhenWorkspaceMissing(t *testing.T) {
	const child = "MJ_TEST_FINAL_SYNC_MISSING_WORKSPACE"
	if !smIsChild(child) {
		smRunInIsolatedChild(t, child, "TestFinalLiveSyncPendingWaiterFailsWhenWorkspaceMissing")
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	smRegisterWithRecoveryTarget(t)
	directory := t.TempDir()
	target := sessiontypes.RelaySessionTarget{
		SessionID: core.LeasedRelaySession,
		Spec:      core.NewCommandSpec("sh", []string{"-c", "exit 1"}),
		WorkerRecovery: &sessiontypes.WorkerRecoveryPlan{
			SourceTarget: smRecoverySourceTarget(),
			Workspace: &sessiontypes.WorkerWorkspace{
				Target:    core.ManagedWorktreeTargetLocal{},
				Directory: filepath.Join(directory, "missing"),
			},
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
	viewTx, _ := async.NewWatch(client.ManagedSessionView{})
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
	if answer.Err == nil || !strings.Contains(answer.Err.Error(), "the session's target is missing") {
		t.Fatalf("error = %v, want a missing target failure", answer.Err)
	}
	retirementTx.SendReplace(true)
	<-done
}

func TestFinalLiveSyncCancelRunningReleasesSlot(t *testing.T) {
	const child = "MJ_TEST_FINAL_CANCEL_RUNNING"
	if !smIsChild(child) {
		smRunInIsolatedChild(t, child, "TestFinalLiveSyncCancelRunningReleasesSlot")
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	smRegisterLatchSession(t)
	current := core.RelayProtocolVersion
	actor := smStartActor(t, smLatchTarget(t, t.TempDir(), "", &current))
	smWaitConnected(t, actor)
	slot := actor.sender.SessionGate.ProjectMemorySyncSlot(core.LatchRelaySession)
	hold, err := slot.Checkpoint(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{}, 1)
	cancelled := make(chan struct{})
	release := make(chan struct{})
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	actor.sender.SyncRepositories.Set(func(ctx context.Context, _ string, _ *[]core.SyncRepository) (SyncInputs, error) {
		started <- struct{}{}
		<-ctx.Done()
		close(cancelled)
		<-release
		return SyncInputs{}, ctx.Err()
	})
	response := smFinalSync(t, actor.commands)
	handle := &ManagedSessionHandle{SessionID: core.LatchRelaySession, Commands: actor.commands, Releases: actor.releases, View: actor.view}
	if err := handle.SyncNow(context.Background()); err != nil {
		t.Fatal(err)
	}
	hold.Release()
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("final sync did not start")
	}
	response.Drop()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	select {
	case <-cancelled:
	case <-ctx.Done():
		t.Fatal("provider did not see cancellation")
	}
	if guard, ok := slot.TryExclusive(); ok {
		guard.Release()
		t.Fatal("slot released before provider returned")
	}
	close(release)
	if err := slot.WaitAvailable(ctx); err != nil {
		t.Fatalf("cancelled sync retained slot: %v", err)
	}
	guard, ok := slot.TryExclusive()
	if !ok {
		t.Fatal("slot not available after cancellation")
	}
	guard.Release()
	actor.retirement.SendReplace(true)
	<-actor.done
}

func TestFinalLiveSyncCancelQueuedBehindSlot(t *testing.T) {
	const child = "MJ_TEST_FINAL_CANCEL_QUEUED"
	if !smIsChild(child) {
		smRunInIsolatedChild(t, child, "TestFinalLiveSyncCancelQueuedBehindSlot")
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	smRegisterLatchSession(t)
	current := core.RelayProtocolVersion
	actor := smStartActor(t, smLatchTarget(t, t.TempDir(), "", &current))
	smWaitConnected(t, actor)
	slot := actor.sender.SessionGate.ProjectMemorySyncSlot(core.LatchRelaySession)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	guard, err := slot.Checkpoint(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	actor.sender.SyncRepositories.Set(func(context.Context, string, *[]core.SyncRepository) (SyncInputs, error) {
		calls.Add(1)
		return SyncInputs{}, fmt.Errorf("provider sentinel")
	})
	abandoned := smFinalSync(t, actor.commands)
	handle := &ManagedSessionHandle{SessionID: core.LatchRelaySession, Commands: actor.commands, Releases: actor.releases, View: actor.view}
	if err := handle.SyncNow(ctx); err != nil {
		t.Fatal(err)
	}
	abandoned.Drop()
	if err := handle.SyncNow(ctx); err != nil {
		t.Fatal(err)
	}
	next := smFinalSync(t, actor.commands)
	guard.Release()
	answer := smMustRecv(t, next, 10*time.Second, "the next final sync must finish")
	if answer.Err == nil || !strings.Contains(answer.Err.Error(), "provider sentinel") {
		t.Fatalf("next sync: %v", answer.Err)
	}
	actor.retirement.SendReplace(true)
	<-actor.done
	if count := calls.Load(); count != 1 {
		t.Fatalf("provider called %d times, want only the next final sync", count)
	}
}

func TestFinalLiveSyncCancelPreservesQueuedOrdinarySync(t *testing.T) {
	const child = "MJ_TEST_FINAL_CANCEL_PRESERVES_ORDINARY"
	if !smIsChild(child) {
		smRunInIsolatedChild(t, child, "TestFinalLiveSyncCancelPreservesQueuedOrdinarySync")
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	smRegisterLatchSession(t)
	current := core.RelayProtocolVersion
	actor := smStartActor(t, smLatchTarget(t, t.TempDir(), "", &current))
	smWaitConnected(t, actor)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	slot := actor.sender.SessionGate.ProjectMemorySyncSlot(core.LatchRelaySession)
	guard, err := slot.Checkpoint(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer guard.Release()
	calls := make(chan bool, 2)
	actor.sender.SyncRepositories.Set(func(_ context.Context, _ string, selected *[]core.SyncRepository) (SyncInputs, error) {
		calls <- selected == nil
		return SyncInputs{}, fmt.Errorf("provider sentinel")
	})
	handle := &ManagedSessionHandle{SessionID: core.LatchRelaySession, Commands: actor.commands, Releases: actor.releases, View: actor.view}
	admission := smEnterSuspend(t)
	lease, err := handle.LeaseConnection(ctx, admission)
	if err != nil {
		t.Fatal(err)
	}
	// Returning the connection delivers the same trigger that a settled turn sets.
	ordinary := "turn_settled"
	lease.ConnectionMut().liveSyncTrigger = &ordinary
	lease.Release()
	admission.Release()
	if err := handle.SyncNow(ctx); err != nil {
		t.Fatal(err)
	}
	reply, response := async.NewOneshot[async.Result[FinalSyncReceipt]]()
	repositories := []core.SyncRepository{}
	if err := actor.commands.Send(ctx, ActorCommandFinalLiveSync{Trigger: "cancelled-final", Repositories: &repositories, Reply: reply}); err != nil {
		t.Fatal(err)
	}
	if err := handle.SyncNow(ctx); err != nil {
		t.Fatal(err)
	}
	response.Drop()
	if err := handle.SyncNow(ctx); err != nil {
		t.Fatal(err)
	}
	guard.Release()
	select {
	case ordinary := <-calls:
		if !ordinary {
			t.Fatal("cancelled final sync ran instead of ordinary sync")
		}
	case <-ctx.Done():
		t.Fatal("ordinary sync did not run")
	}
	actor.retirement.SendReplace(true)
	<-actor.done
	select {
	case <-calls:
		t.Fatal("unexpected additional sync ran")
	default:
	}
}

func TestFinalLiveSyncCancelWithoutConnection(t *testing.T) {
	const child = "MJ_TEST_FINAL_CANCEL_DISCONNECTED"
	if !smIsChild(child) {
		smRunInIsolatedChild(t, child, "TestFinalLiveSyncCancelWithoutConnection")
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	smRegisterLatchSession(t)
	current := core.RelayProtocolVersion
	actor := smStartActor(t, smLatchTarget(t, t.TempDir(), "", &current))
	smWaitConnected(t, actor)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	handle := &ManagedSessionHandle{SessionID: core.LatchRelaySession, Commands: actor.commands, Releases: actor.releases, View: actor.view}
	admission := smEnterSuspend(t)
	lease, err := handle.LeaseConnection(ctx, admission)
	if err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	actor.sender.SyncRepositories.Set(func(context.Context, string, *[]core.SyncRepository) (SyncInputs, error) {
		calls.Add(1)
		return SyncInputs{}, fmt.Errorf("provider sentinel")
	})
	abandoned := smFinalSync(t, actor.commands)
	_ = handle.SyncNow(ctx) // Barrier: the final request has entered the actor.
	abandoned.Drop()
	_ = handle.SyncNow(ctx) // Barrier: the actor has processed cancellation.
	next := smFinalSync(t, actor.commands)
	lease.Release()
	answer := smMustRecv(t, next, 10*time.Second, "the next final sync must finish")
	if answer.Err == nil || !strings.Contains(answer.Err.Error(), "provider sentinel") {
		t.Fatalf("next sync: %v", answer.Err)
	}
	admission.Release()
	actor.retirement.SendReplace(true)
	<-actor.done
	if count := calls.Load(); count != 1 {
		t.Fatalf("provider called %d times, want only the next final sync", count)
	}
}
