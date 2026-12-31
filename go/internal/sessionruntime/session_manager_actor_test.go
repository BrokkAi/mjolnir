// Port of the `#[cfg(test)]` modules of
// mj-session-runtime/src/session_manager/actor.rs.

package sessionruntime

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

func TestFinalSyncCancellationReleasesExclusion(t *testing.T) {
	slot := &core.ProjectMemorySyncSlot{}
	target := liveSyncTarget()
	protocol := core.RelayLiveSyncProtocol
	caller, cancel := context.WithCancel(context.Background())
	defer cancel()
	started := make(chan struct{})
	trigger := "final"
	pending := &trigger
	var task syncTask
	scheduleLiveSync(liveSyncWorker{target: &target, protocol: &protocol, caller: caller}, slot, &task, &pending,
		func(ctx context.Context, _ sessiontypes.RelaySessionTarget, guard *core.ProjectMemorySyncGuard, _ string) error {
			defer guard.Release()
			close(started)
			<-ctx.Done()
			return errSyncCancelled
		})
	<-started
	cancel()
	ctx, stop := context.WithTimeout(context.Background(), 5*time.Second)
	defer stop()
	if _, err := task.task.Join(ctx); err != nil {
		t.Fatal(err)
	}
	guard, err := slot.Checkpoint(ctx)
	if err != nil {
		t.Fatal(err)
	}
	guard.Release()
}

func TestLiveSyncFailureDeduplicatedUntilCoveringSuccess(t *testing.T) {
	var output bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&output, nil)))
	defer slog.SetDefault(old)
	state := &lastSyncError{}
	failure := errors.New("capture failed")
	state.report("session", failure, true)
	state.report("session", failure, true)
	if got := bytes.Count(output.Bytes(), []byte("live sync failed")); got != 1 {
		t.Fatalf("repeated failure warnings = %d", got)
	}
	state.report("session", nil, false)
	state.report("session", failure, true)
	if got := bytes.Count(output.Bytes(), []byte("live sync failed")); got != 1 {
		t.Fatalf("partial sync rearmed warning: %d", got)
	}
	state.report("session", nil, true)
	state.report("session", failure, true)
	if got := bytes.Count(output.Bytes(), []byte("live sync failed")); got != 2 {
		t.Fatalf("covering sync did not rearm warning: %d", got)
	}
}

func TestReachabilityClassificationDoesNotBlockForegroundAdmission(t *testing.T) {
	gate := core.NewRecoveryGate()
	send := make(chan struct{})
	running := func(ctx context.Context) (durableOutcome, bool) {
		<-send
		return durableOutcome{State: core.SessionStateRunning}, true
	}
	classified := make(chan bool, 1)
	go func() {
		classified <- reachabilityWarnable(context.Background(), gate, "session", false, running)
	}()
	admission, refusal := gate.TryEnterForeground("session", "test foreground", core.LifecycleOriginPerson)
	if refusal != nil {
		t.Fatalf("classification must not claim the session: %v", refusal.Holders)
	}
	close(send)
	if <-classified {
		t.Fatal("foreground owner is observed")
	}
	if !reachabilityWarnable(context.Background(), gate, "session", true, func(context.Context) (durableOutcome, bool) {
		return durableOutcome{State: core.SessionStateRunning}, true
	}) {
		t.Fatal("integrity failures remain warnings under a lifecycle owner")
	}
	admission.Release()
	quota, refusal := gate.TryStart("session", core.BackgroundWorkQuotaScheduling)
	if refusal != nil {
		t.Fatalf("quota scheduling was refused: %v", refusal.Holders)
	}
	state := func(state core.SessionState) func(context.Context) (durableOutcome, bool) {
		return func(context.Context) (durableOutcome, bool) { return durableOutcome{State: state}, true }
	}
	if !reachabilityWarnable(context.Background(), gate, "session", false, state(core.SessionStateRunning)) {
		t.Fatal("quota scheduling does not own the worker")
	}
	quota.Release()
	replacement, refusal := gate.TryStart("session", core.BackgroundWorkWorkerReplacement)
	if refusal != nil {
		t.Fatalf("worker replacement was refused: %v", refusal.Holders)
	}
	if reachabilityWarnable(context.Background(), gate, "session", false, state(core.SessionStateRunning)) {
		t.Fatal("worker replacement owns the worker")
	}
	replacement.Release()
	if reachabilityWarnable(context.Background(), gate, "session", false, state(core.SessionStateError)) {
		t.Fatal("terminal errors have already been reported")
	}
}

// Hard-won: 39b578023: a watch wake could consume a plan update without releasing storage wait.
func TestWatchedPlanIsAppliedOnceEvenWhenTheWakeWasMarkedSeen(t *testing.T) {
	ctx := context.Background()
	plan := smRecoveryPlan()
	plan.SourceTarget = core.TargetLocatorLocalBare{WorkerRoot: "/test-worker"}
	plan.LivenessProbe = smControlPlan(core.NewCommandSpec("printf", []string{"dead"}))
	target := sessiontypes.RelaySessionTarget{
		SessionID:      "session",
		Spec:           core.NewCommandSpec("sh", []string{"-c", "exit 1"}),
		WorkerRecovery: plan,
	}
	clone := func(plan *sessiontypes.WorkerRecoveryPlan) *sessiontypes.WorkerRecoveryPlan {
		copied := *plan
		return &copied
	}
	sender, receiver := async.NewWatch(clone(plan))
	host := "host"
	probe := time.Now()
	updates, _ := CoalescedUpdateChannel()
	a := sessionActor{
		target: target, workerRecovery: receiver, storageWait: &host, lastRecoveryProbe: probe,
		schedule: syncScheduleImmediately(), viewTx: async.NewWatchCell(client.ManagedSessionView{}), updates: updates,
	}
	a.schedule.after(60 * time.Second)
	deadline := a.schedule.deadline

	sender.SendReplace(clone(plan))
	if err := receiver.Changed(ctx); err != nil {
		t.Fatal(err)
	}
	if a.applyRecoveryUpdate() {
		t.Fatal("an identical plan is not an update")
	}
	if a.storageWait == nil || *a.storageWait != "host" {
		t.Fatalf("storage wait = %v, want host", a.storageWait)
	}
	if !a.lastRecoveryProbe.Equal(probe) {
		t.Fatal("the recovery probe was cleared")
	}
	if !a.schedule.deadline.Equal(deadline) {
		t.Fatal("the schedule moved")
	}

	revised := clone(plan)
	revised.LivenessProbe = smControlPlan(core.NewCommandSpec("printf", []string{"starting"}))
	sender.SendReplace(clone(revised))
	if err := receiver.Changed(ctx); err != nil {
		t.Fatal(err)
	}
	if changed, err := receiver.HasChanged(); err != nil || changed {
		t.Fatalf("the wake marked the plan seen: changed=%v err=%v", changed, err)
	}
	if !a.applyRecoveryUpdate() {
		t.Fatal("a revised plan is an update")
	}
	if !core.ValueEqual(a.target.WorkerRecovery, revised) {
		t.Fatal("the target did not take the revised plan")
	}
	if a.storageWait != nil {
		t.Fatal("storage wait survived a new plan")
	}
	if !a.lastRecoveryProbe.IsZero() {
		t.Fatal("the recovery probe survived a new plan")
	}
	if !a.schedule.deadline.Before(deadline) {
		t.Fatal("the schedule did not come forward")
	}

	a.lastRecoveryProbe = probe
	a.schedule.after(60 * time.Second)
	deadline = a.schedule.deadline
	corrected := clone(a.target.WorkerRecovery)
	corrected.LivenessProbe = smControlPlan(core.NewCommandSpec("printf", []string{"alive"}))
	sender.SendReplace(corrected)
	if !a.applyRecoveryUpdate() {
		t.Fatal("a corrected plan is an update")
	}
	if a.storageWait != nil {
		t.Fatal("storage wait survived a corrected plan")
	}
	if !a.lastRecoveryProbe.IsZero() {
		t.Fatal("the recovery probe survived a corrected plan")
	}
	if !a.schedule.deadline.Before(deadline) {
		t.Fatal("the schedule did not come forward")
	}

	a.schedule.after(60 * time.Second)
	deadline = a.schedule.deadline
	healthy := clone(a.target.WorkerRecovery)
	healthy.LivenessProbe = smControlPlan(core.NewCommandSpec("printf", []string{"dead"}))
	sender.SendReplace(healthy)
	if !a.applyRecoveryUpdate() {
		t.Fatal("a healthy plan is an update")
	}
	if !a.schedule.deadline.Equal(deadline) {
		t.Fatal("an update with nothing waiting moved the schedule")
	}
}

// liveSyncFakeWorker is Rust's FakeWorker of the live sync tests.
type liveSyncFakeWorker struct {
	started   atomic.Int64
	active    atomic.Int64
	maxActive atomic.Int64
	// startedNotify and release hold one permit each, as tokio's
	// Notify::notify_one does.
	startedNotify chan struct{}
	release       chan struct{}
}

func newLiveSyncFakeWorker() *liveSyncFakeWorker {
	return &liveSyncFakeWorker{startedNotify: make(chan struct{}, 1), release: make(chan struct{}, 1)}
}

func (w *liveSyncFakeWorker) sync(guard *core.ProjectMemorySyncGuard) error {
	defer guard.Release()
	active := w.active.Add(1)
	for {
		seen := w.maxActive.Load()
		if active <= seen || w.maxActive.CompareAndSwap(seen, active) {
			break
		}
	}
	w.started.Add(1)
	select {
	case w.startedNotify <- struct{}{}:
	default:
	}
	<-w.release
	w.active.Add(-1)
	return nil
}

func liveSyncTarget() sessiontypes.RelaySessionTarget {
	return sessiontypes.RelaySessionTarget{SessionID: "test", Spec: core.NewCommandSpec("false", nil)}
}

func TestLiveSyncActorDropKeepsSlotUntilTaskExits(t *testing.T) {
	slot := &core.ProjectMemorySyncSlot{}
	target := liveSyncTarget()
	started := make(chan struct{})
	release := make(chan struct{})
	protocol := core.RelayLiveSyncProtocol

	// The actor schedules a sync and stays alive until it is aborted.
	var task syncTask
	scheduled := make(chan struct{})
	actorContext, abortActor := context.WithCancel(context.Background())
	actorDone := make(chan struct{})
	go func() {
		defer close(actorDone)
		attach := "attach"
		pending := &attach
		scheduleLiveSync(liveSyncWorker{target: &target, protocol: &protocol}, slot, &task, &pending,
			func(_ context.Context, _ sessiontypes.RelaySessionTarget, guard *core.ProjectMemorySyncGuard, _ string) error {
				defer guard.Release()
				blocking := core.SpawnBlocking(func() struct{} {
					close(started)
					<-release
					return struct{}{}
				})
				_, err := blocking.Join(context.Background())
				return err
			})
		// Dropping the actor requests cancellation; the task retains the
		// slot until all already-started blocking filesystem work has
		// completed.
		defer task.cancel()
		close(scheduled)
		<-actorContext.Done()
	}()
	<-scheduled
	<-started
	abortActor()
	<-actorDone
	if _, _, ok := slot.StartTurn(); ok {
		t.Fatal("the slot was free while the sync's blocking work ran")
	}
	waiter := make(chan *core.ProjectMemorySyncGuard, 1)
	go func() {
		guard, err := slot.Checkpoint(context.Background())
		if err != nil {
			t.Error(err)
		}
		waiter <- guard
	}()
	for range 64 {
		time.Sleep(time.Millisecond)
	}
	select {
	case <-waiter:
		t.Fatal("the checkpoint took the slot before the task exited")
	default:
	}
	close(release)
	if _, err := task.task.Join(context.Background()); err != nil {
		t.Fatal(err)
	}
	(<-waiter).Release()
	guard, _, ok := slot.StartTurn()
	if !ok {
		t.Fatal("the slot stayed held")
	}
	guard.Release()
}

func TestLiveSyncCancellationReleasesSlotDuringTransfer(t *testing.T) {
	slot := &core.ProjectMemorySyncSlot{}
	guard, cancelled, ok := slot.StartTurn()
	if !ok {
		t.Fatal("the slot was held")
	}
	task := core.Spawn(func() struct{} {
		defer guard.Release()
		<-cancelled.Done()
		return struct{}{}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	acquired, err := slot.Checkpoint(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := task.Join(context.Background()); err != nil {
		t.Fatal(err)
	}
	acquired.Release()
	again, _, ok := slot.StartTurn()
	if !ok {
		t.Fatal("the slot stayed held")
	}
	again.Release()
}

func TestLiveSyncCoalescesTriggersAndRejectsOldWorkers(t *testing.T) {
	ctx := context.Background()
	target := liveSyncTarget()
	slot := &core.ProjectMemorySyncSlot{}
	worker := newLiveSyncFakeWorker()
	var task syncTask
	attach := "attach"
	pending := &attach
	protocol := core.RelayLiveSyncProtocol
	start := func(protocol *uint32) {
		scheduleLiveSync(liveSyncWorker{target: &target, protocol: protocol}, slot, &task, &pending,
			func(_ context.Context, _ sessiontypes.RelaySessionTarget, guard *core.ProjectMemorySyncGuard, _ string) error {
				return worker.sync(guard)
			})
	}
	finish := func() {
		t.Helper()
		if _, err := task.task.Join(ctx); err != nil {
			t.Fatal(err)
		}
		task.task = nil
		task.cancel()
		task.cancel = nil
	}
	started := func() {
		t.Helper()
		select {
		case <-worker.startedNotify:
		case <-time.After(5 * time.Second):
			t.Fatal("the sync never started")
		}
	}
	start(&protocol)
	started()
	for range 3 {
		settled := "turn_settled"
		pending = &settled
		start(&protocol)
	}
	if got := worker.started.Load(); got != 1 {
		t.Fatalf("started = %d, want 1", got)
	}
	worker.release <- struct{}{}
	finish()
	start(&protocol)
	started()
	if got := worker.started.Load(); got != 2 {
		t.Fatalf("started = %d, want 2", got)
	}
	if got := worker.maxActive.Load(); got != 1 {
		t.Fatalf("max active = %d, want 1", got)
	}
	worker.release <- struct{}{}
	finish()
	pending = &attach
	old := core.RelayLiveSyncProtocol - 1
	start(&old)
	if task.task != nil {
		t.Fatal("an old worker started a sync")
	}
	if pending != nil {
		t.Fatalf("pending = %q, want none", *pending)
	}
	if got := worker.started.Load(); got != 2 {
		t.Fatalf("started = %d, want 2", got)
	}
}

// A lifecycle operation can take the connection or the slot from a running
// sync. The sync is not a failure then, and it must run again afterwards.
func TestPreemptedSyncsStayOwed(t *testing.T) {
	target := smTarget("sh")
	_, commands := async.NewMpsc[ActorCommand](1)
	_, retirement := async.NewWatch(false)
	_, recovery := async.NewWatch(target.WorkerRecovery)
	updates, _ := CoalescedUpdateChannel()
	actor := newSessionActor(t.Context(), target, NewActorCommandQueue(commands, target.SessionID),
		async.NewUnbounded[ReturnedConnection](), retirement, async.NewWatchCell(client.ManagedSessionView{}), updates, recovery)
	defer actor.stopStorage()

	actor.lifecycle.ActiveLease = &ActiveLease{ID: 1}
	if err := actor.catchUpForLiveSync(ProjectionRequest{Ordinal: 1, Final: true}); err == nil || isSyncCancelled(err) {
		t.Fatalf("a final sync under a lease = %v, want its failure", err)
	}
	preempted := actor.catchUpForLiveSync(ProjectionRequest{Ordinal: 1})
	if !isSyncCancelled(preempted) {
		t.Fatalf("a live sync under a lease = %v, want it preempted", preempted)
	}
	result, live := async.NewOneshot[async.Result[*FinalSyncReceipt]]()
	result.Send(async.Result[*FinalSyncReceipt]{Err: preempted})
	actor.liveResult = live
	actor.handleMemoryDone(nil)
	if actor.livePending == nil || actor.liveFailures != 0 || !actor.liveRetryAt.IsZero() {
		t.Fatalf("pending = %v, failures = %d, retry at %v; want the sync owed without backoff",
			actor.livePending, actor.liveFailures, actor.liveRetryAt)
	}

	// The relay never answers, so only the preemption ends this sync.
	target.ProjectMemory = &sessiontypes.ProjectMemorySyncTarget{
		CanonicalRoot: t.TempDir(),
		Relay:         recoverySpec("sh", "", "-c", "sleep 60"),
	}
	connection := &StandaloneSession{Client: &RelayClient{protocolVersion: core.RelayProjectMemoryTurnSyncProtocol}}
	actor.memoryPending = true
	scheduleMemorySync(&target, connection, actor.memorySlot, &actor.memory, &actor.memoryPending)
	if actor.memory.task == nil || actor.memoryPending {
		t.Fatal("the project-memory sync did not start")
	}
	ctx, stop := context.WithTimeout(t.Context(), 30*time.Second)
	defer stop()
	guard, err := actor.memorySlot.Checkpoint(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer guard.Release()
	_, err = actor.memory.task.Join(ctx)
	actor.handleMemoryDone(err)
	if !actor.memoryPending {
		t.Fatal("the preempted project-memory sync was lost")
	}
}

func TestCancelTurnMemorySyncLeavesLiveSyncAlone(t *testing.T) {
	target := smTarget("sh")
	_, commands := async.NewMpsc[ActorCommand](1)
	_, retirement := async.NewWatch(false)
	_, recovery := async.NewWatch(target.WorkerRecovery)
	updates, _ := CoalescedUpdateChannel()
	actor := newSessionActor(t.Context(), target, NewActorCommandQueue(commands, target.SessionID),
		async.NewUnbounded[ReturnedConnection](), retirement, async.NewWatchCell(client.ManagedSessionView{}), updates, recovery)
	defer actor.stopStorage()

	// Cancelling a running turn-memory sync marks it preempted so it stays owed
	// if suspend is later cancelled or refused.
	target.ProjectMemory = &sessiontypes.ProjectMemorySyncTarget{
		CanonicalRoot: t.TempDir(),
		Relay:         recoverySpec("sh", "", "-c", "sleep 60"),
	}
	connection := &StandaloneSession{Client: &RelayClient{protocolVersion: core.RelayProjectMemoryTurnSyncProtocol}}
	actor.memoryPending = true
	scheduleMemorySync(&target, connection, actor.memorySlot, &actor.memory, &actor.memoryPending)
	if actor.memory.task == nil || actor.memoryPending {
		t.Fatal("the project-memory sync did not start")
	}
	actor.cancelTurnMemorySync()
	ctx, stop := context.WithTimeout(t.Context(), 30*time.Second)
	defer stop()
	_, err := actor.memory.task.Join(ctx)
	actor.handleMemoryDone(err)
	if !actor.memoryPending {
		t.Fatal("the cancelled turn-memory sync was lost")
	}

	// Live/final syncs own a.liveResult and must not be cancelled.
	cancelled := false
	_, liveRx := async.NewOneshot[async.Result[*FinalSyncReceipt]]()
	actor.liveResult = liveRx
	actor.memory.task = core.Spawn(func() struct{} { return struct{}{} })
	actor.memory.cancel = func() { cancelled = true }
	actor.cancelTurnMemorySync()
	if cancelled {
		t.Fatal("cancelTurnMemorySync cancelled a live sync")
	}
	_, _ = actor.memory.task.Join(ctx)
	actor.liveResult = nil
	actor.memory.task = nil
	actor.memory.cancel = nil
}

func TestFinalLiveSyncSchedulingTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		commands, _ := async.NewMpsc[ManagerCommand](1)
		control := SessionManagerControl{Commands: commands}
		start := time.Now()
		_, err := control.FinalLiveSync(t.Context(), "session", "final", nil, false, &FinalSyncSelection{})
		if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) != relayHandshakeTimeout {
			t.Fatalf("waiting for manager took %s: %v", time.Since(start), err)
		}
	})
}

func TestFinalLiveSyncProgressExtendsActiveWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		commands, manager := async.NewMpsc[ManagerCommand](1)
		control := SessionManagerControl{Commands: commands}
		send, receive := async.NewMpsc[ActorCommand](1)
		done := make(chan error, 1)
		go func() {
			_, err := control.FinalLiveSync(t.Context(), "session", "final", nil, false, &FinalSyncSelection{})
			done <- err
		}()
		find, _ := manager.Recv(t.Context())
		queue := core.ProvisionStage{Kind: core.ProvisionStageWaitingForSshConnection}
		queued := core.CommandActivity{Kind: core.CommandActivityStageStarted, Stage: queue}
		admitted := core.CommandActivity{Kind: core.CommandActivityStageFinished, Stage: queue}
		// An outstanding actor dial cannot mask a stalled bulk operation.
		controlWait := &actorControlWait{}
		controlWait.change(1)
		defer controlWait.change(-1)
		find.(ManagerCommandSession).Reply.Send(&ManagedSessionHandle{Commands: send, controlWait: controlWait})
		command, _ := receive.Recv(t.Context())
		final := command.(ActorCommandFinalLiveSync)
		target := liveSyncTarget()
		protocol := core.RelayLiveSyncProtocol
		var task syncTask
		pending := &final.Trigger
		slot := &core.ProjectMemorySyncSlot{}
		scheduleLiveSync(liveSyncWorker{target: &target, protocol: &protocol, caller: final.Context}, slot, &task, &pending,
			func(ctx context.Context, _ sessiontypes.RelaySessionTarget, guard *core.ProjectMemorySyncGuard, _ string) error {
				defer guard.Release()
				final.wait.observeSSHQueue(queued)
				final.wait.observeSSHQueue(queued)
				final.wait.observeSSHQueue(admitted)
				if err := core.LiveSyncProgress(ctx); err != nil {
					t.Error(err)
				}
				time.Sleep(relayHistoryTimeout + time.Second)
				final.wait.observeSSHQueue(admitted)
				time.Sleep(relayHistoryTimeout - time.Second)
				if err := core.LiveSyncProgress(ctx); err != nil {
					t.Errorf("early cancellation: %v", err)
				}
				<-ctx.Done()
				return errSyncCancelled
			})
		start := time.Now()
		if err := <-done; !errors.Is(err, context.DeadlineExceeded) || time.Since(start) != 3*relayHistoryTimeout {
			t.Fatalf("active wait took %s: %v", time.Since(start), err)
		}
		if _, err := task.task.Join(t.Context()); err != nil {
			t.Fatal(err)
		}
	})
}

func TestFinalLiveSyncDuringActorControl(t *testing.T) {
	for _, mode := range []string{"pipeline", "timed call", "untimed call", "failed dials", "cancel"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				controlWait := &actorControlWait{}
				lookup, manager := async.NewMpsc[ManagerCommand](1)
				control := SessionManagerControl{Commands: lookup}
				send, commands := async.NewMpsc[ActorCommand](1)
				caller, cancel := context.WithCancel(t.Context())
				defer cancel()
				type result struct {
					err error
					at  time.Time
				}
				done := make(chan result, 1)
				go func() {
					_, err := control.FinalLiveSync(caller, SessionID, "final", nil, false, &FinalSyncSelection{})
					done <- result{err, time.Now()}
				}()
				find, _ := manager.Recv(caller)
				find.(ManagerCommandSession).Reply.Send(&ManagedSessionHandle{Commands: send, controlWait: controlWait})
				command, _ := commands.Recv(caller)
				final := command.(ActorCommandFinalLiveSync)
				final.wait.transition(finalWaitMissingWorker)
				// The actor outlives the final sync caller.
				actor := sessionActor{updates: CoalescedUpdateSender{controlWait: controlWait}}
				ctx := actor.controlContext(t.Context())
				start := time.Now()
				want, cause := relayHandshakeTimeout, context.DeadlineExceeded
				switch mode {
				case "failed dials":
					spec := core.NewCommandSpec("test-final-sync-dial", nil)
					proxy := targets.RegisterInProcessProxy(spec.Program, func(_ func(string) (string, bool), _ io.Reader, _, _ io.Writer, killed <-chan struct{}) {
						<-killed // Let each hello time out.
					})
					defer proxy.Unregister()
					for range 2 {
						time.Sleep(relayHandshakeTimeout / 3) // Backoff spends the same budget across attempts.
						if _, err := ConnectRelayClient(ctx, &spec, SessionID); err == nil {
							t.Fatal("silent proxy connected")
						}
						want += relayHandshakeTimeout
					}
				default:
					controller, worker := net.Pipe()
					defer controller.Close()
					defer worker.Close()
					relay := duplexRelayClient(controller, SessionID)
					delay := relayHandshakeTimeout + time.Second
					go func() {
						req, err := readRequestFrame(bufio.NewReader(worker))
						if err != nil {
							t.Error(err)
							return
						}
						time.Sleep(delay)
						state := core.NewRelaySnapshot(SessionID)
						payload := core.RelayResponsePayloadAttached{State: state.OperationalState(), ThroughDigest: core.RelayEventGenesisDigest}
						if err := writeResponseFrame(worker, core.RelayResponseEnvelope{
							RequestID: req.RequestID, ProtocolVersion: req.ProtocolVersion,
							Body: core.RelayResponseBodyOk{Payload: payload},
						}); err != nil {
							t.Error(err)
						}
					}()
					attach := relay.attachRequest(0, core.RelayEventGenesisDigest)
					if mode == "cancel" {
						want, cause = relayHandshakeTimeout+time.Millisecond, context.Canceled
						time.AfterFunc(want, cancel)
					}
					var err error
					switch mode {
					case "pipeline":
						_, err = relay.CallMany(ctx, []core.RelayRequest{attach})
						want += delay
					case "untimed call":
						_, err = relay.callWithDeadline(ctx, attach, nil)
					default:
						_, err = relay.CallWithTimeout(ctx, attach, relayHistoryTimeout)
						if mode != "cancel" {
							want += delay
						}
					}
					if err != nil {
						t.Fatal(err)
					}
				}
				if got := <-done; !errors.Is(got.err, cause) || got.at.Sub(start) != want {
					t.Fatalf("worker wait took %s, want %s: %v", got.at.Sub(start), want, got.err)
				}
			})
		})
	}
}

func TestFinalLiveSyncActorHandoffs(t *testing.T) {
	const child = "MJ_TEST_FINAL_ACTOR_HANDOFFS"
	if !smIsChild(child) {
		smRunInIsolatedChild(t, child, "TestFinalLiveSyncActorHandoffs")
		return
	}
	synctest.Test(t, func(t *testing.T) {
		writer := store.InstallIsolatedTestWriter()
		defer writer.Shutdown()
		session := store.CheckpointTestSession(SessionID)
		if err := store.SaveSession(&session); err != nil {
			t.Fatal(err)
		}
		target := smTarget("final-handoff-relay")
		target.SessionID = SessionID
		proxy := targets.RegisterInProcessProxy(target.Spec.Program, func(_ func(string) (string, bool), stdin io.Reader, stdout, _ io.Writer, _ <-chan struct{}) {
			reader := bufio.NewReader(stdin)
			for _, payload := range []core.RelayResponsePayload{
				core.RelayResponsePayloadHello{Negotiated: core.RelayProtocolVersion, SessionID: SessionID, RelayVersion: "test"},
				core.RelayResponsePayloadSyncPrepared{PrepareID: "empty"},
				core.RelayResponsePayloadSyncReleased{},
			} {
				req, err := readRequestFrame(reader)
				if err != nil {
					return // Cancellation closes the connection without releasing.
				}
				if err := writeResponseFrame(stdout, core.RelayResponseEnvelope{
					ProtocolVersion: req.ProtocolVersion, RequestID: req.RequestID, Body: core.RelayResponseBodyOk{Payload: payload},
				}); err != nil {
					t.Error(err)
					return
				}
			}
		})
		defer proxy.Unregister()
		for _, mode := range []string{"remaining", "cancel", "progress", "publication", "receipt"} {
			checkFinalHandoff(t, target, mode)
		}
	})
}

func checkFinalHandoff(t *testing.T, target sessiontypes.RelaySessionTarget, mode string) {
	t.Helper()
	send, commands := async.NewMpsc[ActorCommand](1)
	_, retirement := async.NewWatch(false)
	_, recovery := async.NewWatch(target.WorkerRecovery)
	updates, _ := CoalescedUpdateChannel()
	updates.controlWait = &actorControlWait{}
	updates.SyncRepositories.Set(func(string, *[]core.SyncRepository) (SyncInputs, error) { return SyncInputs{}, nil })
	actor := newSessionActor(t.Context(), target, NewActorCommandQueue(commands, target.SessionID),
		async.NewUnbounded[ReturnedConnection](), retirement, async.NewWatchCell(client.ManagedSessionView{}), updates, recovery)
	defer actor.stopStorage()
	controller, peer := net.Pipe()
	defer controller.Close()
	defer peer.Close()
	relay := duplexRelayClient(controller, SessionID)
	snapshot := core.NewRelaySnapshot(SessionID)
	state := snapshot.OperationalState()
	actor.connection = &StandaloneSession{Client: relay, Operational: core.NewSharedSnapshot(state)}
	lookup, manager := async.NewMpsc[ManagerCommand](1)
	control := SessionManagerControl{Commands: lookup}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		receipt, err := control.FinalLiveSync(ctx, SessionID, "final", nil, false, &FinalSyncSelection{})
		if err == nil {
			receipt.SyncExclusion.Release()
		}
		done <- err
	}()
	find, _ := manager.Recv(ctx)
	find.(ManagerCommandSession).Reply.Send(&ManagedSessionHandle{Commands: send, controlWait: updates.controlWait})
	command, _ := commands.Recv(ctx)
	actor.handleCommand(command)

	// Start a bounded Attach now and let the test decide when the page arrives.
	page := func(ctx context.Context) func() {
		reply := make(chan error, 1)
		go func() {
			_, err := relay.CallMany(actor.controlContext(ctx), []core.RelayRequest{relay.attachRequest(0, core.RelayEventGenesisDigest)})
			reply <- err
		}()
		req, err := readRequestFrame(bufio.NewReader(peer))
		if err != nil {
			t.Fatal(err)
		}
		return func() {
			if err := readinessPeerReply(peer, req, core.RelayResponsePayloadAttached{State: state, ThroughDigest: core.RelayEventGenesisDigest}); err != nil {
				t.Fatal(err)
			}
			if err := <-reply; err != nil {
				t.Fatal(err)
			}
		}
	}
	finish := page(t.Context()) // Already in flight when the projection request arrives.
	actor.beginPass()
	select {
	case <-actor.projection.Ready():
	case <-actor.memory.task.Done():
		actor.handleMemoryDone(nil)
		t.Fatalf("ended before projection: %v", <-done)
	}
	request, _ := actor.projection.Recv(ctx)
	const spent = 2 * time.Minute
	var want error
	var elapsed time.Duration
	start := time.Now()
	switch mode {
	case "remaining", "progress":
		time.Sleep(500 * time.Second)
		finish()
		time.Sleep(spent)
		if mode == "progress" {
			page(request.ctx)() // Only this request's own page renews its clock.
		}
		finish = page(t.Context())
		time.Sleep(500 * time.Second)
		finish()
		start = time.Now()
		elapsed = relayHistoryTimeout - spent
		if mode == "progress" {
			elapsed = relayHistoryTimeout
		}
		want = context.DeadlineExceeded
	case "cancel":
		cancel()
		synctest.Wait()
		if len(done) == 0 {
			t.Error("cancellation waited for the actor's outstanding page")
		}
		finish()
		want = context.Canceled
	case "publication":
		started, release := make(chan struct{}), make(chan struct{})
		setPublishHook(&livePublishHook{started: started, release: release})
		request.Reply.Send(nil)
		<-started
		time.Sleep(500 * time.Second)
		finish()
		finish = page(t.Context())
		<-command.(ActorCommandFinalLiveSync).Context.Done()
		finish()
		close(release)
		elapsed, want = relayHistoryTimeout, context.DeadlineExceeded
	case "receipt":
		request.Reply.Send(nil)
		<-actor.memory.task.Done()
		time.Sleep(500 * time.Second)
		finish()
		finish = page(t.Context())
		time.Sleep(500 * time.Second)
		finish()
		elapsed = 1000 * time.Second
	}
	if _, err := actor.memory.task.Join(t.Context()); err != nil {
		t.Fatal(err)
	}
	actor.handleMemoryDone(nil)
	if err := <-done; !errors.Is(err, want) || time.Since(start) != elapsed {
		t.Errorf("%s: got %v after %v, want %v after %v", mode, err, time.Since(start), want, elapsed)
	}
}

func TestFinalLiveSyncCancellationAndRetirement(t *testing.T) {
	target := smTarget("sh")
	_, commands := async.NewMpsc[ActorCommand](1)
	_, retirement := async.NewWatch(false)
	_, recovery := async.NewWatch(target.WorkerRecovery)
	updates, _ := CoalescedUpdateChannel()
	actor := newSessionActor(t.Context(), target, NewActorCommandQueue(commands, target.SessionID),
		async.NewUnbounded[ReturnedConnection](), retirement, async.NewWatchCell(client.ManagedSessionView{}), updates, recovery)
	defer actor.stopStorage()
	ctx, cancel := context.WithCancel(t.Context())
	reply, result := async.NewOneshot[async.Result[FinalSyncReceipt]]()
	actor.handleCommand(ActorCommandFinalLiveSync{Context: ctx, Trigger: "final", Reply: reply})
	actor.beginPass()
	actor.schedule.deadline = time.Now().Add(time.Hour)
	cancel()
	if _, ok := actor.nextEvent().(evMemoryReady); !ok {
		t.Fatal("cancellation did not wake the actor")
	}
	actor.beginPass()
	if value, pending, err := result.TryRecv(); pending || err != nil || !errors.Is(value.Err, context.Canceled) || actor.livePending != nil || len(actor.finalPending) != 0 {
		t.Fatalf("cancelled request remained pending or triggered work: %v %v", value.Err, err)
	}
	if err := actor.catchUpForLiveSync(ProjectionRequest{ctx: ctx, Final: true}); !isSyncCancelled(err) {
		t.Fatalf("queued projection: %v", err)
	}
	active, response := async.NewOneshot[async.Result[FinalSyncReceipt]]()
	actor.finalActive = active
	actor.shutdown()
	if value, pending, err := response.TryRecv(); pending || err != nil || value.Err == nil {
		t.Fatalf("retired actor reply: %v %v", value.Err, err)
	}
}

func TestFinalLiveSyncWorkerWait(t *testing.T) {
	for _, mode := range []string{"missing", "checkpoint", "cancel", "shutdown"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				target := smTarget("sh")
				send, commands := async.NewMpsc[ActorCommand](1)
				_, retirement := async.NewWatch(false)
				_, recovery := async.NewWatch(target.WorkerRecovery)
				updates, _ := CoalescedUpdateChannel()
				actor := newSessionActor(t.Context(), target, NewActorCommandQueue(commands, target.SessionID),
					async.NewUnbounded[ReturnedConnection](), retirement, async.NewWatchCell(client.ManagedSessionView{}), updates, recovery)
				defer actor.stopStorage()
				lookup, manager := async.NewMpsc[ManagerCommand](1)
				control := SessionManagerControl{Commands: lookup}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				guard, err := actor.memorySlot.Checkpoint(ctx)
				if err != nil {
					t.Fatal(err)
				}
				selection := &FinalSyncSelection{Exclusion: guard}
				done := make(chan error, 1)
				go func() {
					_, err := control.FinalLiveSync(ctx, target.SessionID, "final", nil, false, selection)
					done <- err
				}()
				find, _ := manager.Recv(ctx)
				find.(ManagerCommandSession).Reply.Send(&ManagedSessionHandle{Commands: send})
				command, _ := commands.Recv(ctx)
				reader := make(chan *core.ProjectMemorySyncGuard, 1)
				if mode != "missing" {
					go func() {
						g, e := actor.memorySlot.Checkpoint(t.Context())
						if e != nil {
							t.Error(e)
						}
						reader <- g
					}()
					synctest.Wait()
				}
				actor.handleCommand(command)
				actor.beginPass()
				if mode != "missing" {
					held := <-reader
					actor.beginPass() // Observe the checkpoint holding the slot.
					time.Sleep(relayHandshakeTimeout + time.Second)
					synctest.Wait()
					select {
					case err := <-done:
						t.Fatalf("expired behind checkpoint: %v", err)
					default:
					}
					switch mode {
					case "cancel":
						cancel()
					case "shutdown":
						actor.shutdown()
					case "checkpoint":
						actor.schedule.deadline = time.Now().Add(time.Hour)
						go func() { time.Sleep(time.Second); held.Release() }()
						if _, ok := actor.nextEvent().(evMemoryReady); !ok {
							t.Fatal("slot release did not wake actor")
						}
						actor.beginPass()
					}
					if mode != "checkpoint" {
						err := <-done
						if err == nil || mode == "cancel" && !errors.Is(err, context.Canceled) {
							t.Fatalf("queued result: %v", err)
						}
						if mode == "cancel" {
							actor.beginPass()
						}
						if _, ok := actor.memorySlot.TryExclusive(); ok {
							t.Fatal("released reader guard")
						}
						held.Release()
					}
				}
				if mode == "missing" || mode == "checkpoint" {
					start := time.Now()
					for i := range 3 {
						if mode == "checkpoint" && i == 1 {
							// A second reader pauses the existing worker wait without renewing it.
							g, err := actor.memorySlot.Checkpoint(ctx)
							if err != nil {
								t.Fatal(err)
							}
							actor.beginPass()
							pause := 2 * relayHandshakeTimeout
							time.Sleep(pause)
							start = start.Add(pause)
							g.Release()
							actor.beginPass()
						}
						time.Sleep(relayHandshakeTimeout / 4)
						actor.beginPass()
					}
					if err := <-done; !errors.Is(err, context.DeadlineExceeded) || time.Since(start) != relayHandshakeTimeout {
						t.Fatalf("worker wait %v: %v", time.Since(start), err)
					}
					actor.beginPass()
				}
				if selection.Exclusion != nil || len(actor.finalPending) != 0 || actor.livePending != nil {
					t.Fatal("retained selection or unexpected pending sync")
				}
				free, ok := actor.memorySlot.TryExclusive()
				if !ok {
					t.Fatal("slot leaked")
				}
				free.Release()
			})
		})
	}
}
