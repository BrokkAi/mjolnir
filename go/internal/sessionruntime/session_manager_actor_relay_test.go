// Port of mj-session-runtime/src/session_manager/tests.rs: the tests that run
// a session manager or a standalone connection against a stand-in relay and
// the controller database (see session_manager_relay_test.go for the
// helpers).

package sessionruntime

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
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

func TestSessionAdoptionDeadlineAlsoBoundsAnUnansweredManagerRequest(t *testing.T) {
	commands, requests := async.NewMpsc[ManagerCommand](1)
	modelPolicies, _ := async.NewWatch(map[string]SessionModelPolicy{})
	_, sessionCPU := async.NewWatch(SessionCpuTable{})
	control := SessionManagerControl{
		SessionGate:      core.NewRecoveryGate(),
		CredentialWakes:  NewCredentialWakes(),
		HarnessFailure:   &async.OnceLock[HarnessFailureHandler]{},
		GuardianStage1:   &async.OnceLock[GuardianStage1]{},
		GuardianStats:    &async.OnceLock[GuardianStatsRecorder]{},
		SyncRepositories: &async.OnceLock[SyncRepositoryProvider]{},
		ModelPolicies:    modelPolicies,
		Commands:         commands,
		Launches:         async.NewUnbounded[StartingEvent](),
		SessionCPU:       sessionCPU,
	}
	type waited struct {
		handle *ManagedSessionHandle
		err    error
	}
	finished := make(chan waited, 1)
	go func() {
		handle, err := control.WaitForSession(context.Background(), "muse", 20*time.Millisecond)
		finished <- waited{handle: handle, err: err}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	request, ok := requests.Recv(ctx)
	if !ok {
		t.Fatal("no Session lookup command")
	}
	lookup, isLookup := request.(ManagerCommandSession)
	if !isLookup {
		t.Fatalf("expected Session lookup command, got %T", request)
	}
	// Retain the reply without answering, like an unresponsive manager.
	select {
	case result := <-finished:
		if result.err == nil {
			t.Fatal("an unanswered lookup produced a handle")
		}
		if !strings.Contains(result.err.Error(), "did not become available") {
			t.Fatalf("error = %v", result.err)
		}
	case <-time.After(time.Second):
		t.Fatal("the adoption deadline must bound an individual request")
	}
	select {
	case <-lookup.Reply.Closed():
	case <-time.After(time.Second):
		t.Fatal("the abandoned lookup's reply was not closed")
	}
}

// Hard-won: fc669db12: a command could win selection just before a new plan cleared TargetMissing.
func TestPendingPlanIsAppliedBeforeCommandRejectsMissingTarget(t *testing.T) {
	// Rust parks a queue reservation whose waker publishes the plan while the
	// actor dequeues the job, which puts the plan between the command's
	// selection and its handling. Go handles that command directly with the
	// plan already published and not yet seen, which is the same state.
	target := smTarget("sh")
	plan := smRecoveryPlan()
	target.WorkerRecovery = plan
	corrected := *plan
	corrected.LivenessProbe = smControlPlan(core.NewCommandSpec("printf", []string{"starting"}))
	recovery, recoveryRx := async.NewWatch(target.WorkerRecovery)
	_, commandsRx := async.NewMpsc[ActorCommand](1)
	releases := async.NewUnbounded[ReturnedConnection]()
	_, retirementRx := async.NewWatch(false)
	viewTx := async.NewWatchCell(client.ManagedSessionView{
		Error: &wiretypes.ViewError{Kind: wiretypes.ViewErrorKindTargetMissing, Message: "old workspace missing"},
	})
	updates, _ := CoalescedUpdateChannel()
	actor := newSessionActor(context.Background(), target, NewActorCommandQueue(commandsRx, "session-1"), releases, retirementRx, viewTx, updates, recoveryRx)
	defer actor.stopStorage()

	recovery.SendReplace(&corrected)
	job, result := smRelayJobPair(true)
	if actor.handleCommand(ActorCommandRelayJob{Job: job}) {
		t.Fatal("the actor stopped")
	}
	err := smMustRecv(t, result, time.Second, "the actor answered the job")
	if err == nil {
		t.Fatal("the job ran without a connection")
	}
	if !RelayJobDeferredMarks(err) {
		t.Fatalf("stale missing-target error: %v", err)
	}
	if err.Error() != RelayJobReconnecting {
		t.Fatalf("error = %q, want %q", err, RelayJobReconnecting)
	}
}

// An unreachable worker still has a root. Only the actor can choose
// to write it, after ruling out a lifecycle lease (#2784).
func TestUnreachableActorDeliversGithubTokenUnlessLeased(t *testing.T) {
	target := smTarget("sh")
	_, commands := async.NewMpsc[ActorCommand](1)
	_, retirement := async.NewWatch(false)
	_, recovery := async.NewWatch(target.WorkerRecovery)
	updates, _ := CoalescedUpdateChannel()
	view := async.NewWatchCell(client.ManagedSessionView{})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	actor := newSessionActor(ctx, target, NewActorCommandQueue(commands, target.SessionID),
		async.NewUnbounded[ReturnedConnection](), retirement, view, updates, recovery)
	defer actor.stopStorage()

	writes := 0
	deliver := func() error {
		reply, result := async.NewOneshot[error]()
		job := &syncGithubTokenJob{sessionID: target.SessionID, token: new("renewed"), reply: reply, writeRoot: func(ctx context.Context, _ *core.ForegroundAdmission) error {
			writes++
			if attempt, refusal := updates.SessionGate.TryStart(target.SessionID, core.BackgroundWorkRelayRecovery); refusal == nil {
				attempt.Release()
				return errors.New("recovery admitted during root write")
			}
			return nil
		}}
		actor.handleCommand(ActorCommandRelayJob{Job: job})
		if actor.rootWrite.task != nil {
			<-actor.rootWrite.task.Done()
			actor.rootWriteRunning()
		}
		return smMustRecv(t, result, time.Second, "the actor answered the job")
	}
	if err := deliver(); err == nil || err.Error() != RelayJobReconnecting || writes != 0 {
		t.Fatalf("initial connection: %d writes, error %v", writes, err)
	}
	view.SendReplace(client.ManagedSessionView{Error: viewUnreachable("worker stopped")})
	if err := deliver(); err != nil || writes != 1 {
		t.Fatalf("unreachable: %d writes, error %v", writes, err)
	}
	held, refusal := updates.SessionGate.TryEnterForeground(target.SessionID, "restart", core.LifecycleOriginPerson)
	if refusal != nil {
		t.Fatal(refusal)
	}
	err := deliver()
	held.Release()
	if err == nil || writes != 1 {
		t.Fatalf("between leases: %d writes, error %v", writes, err)
	}
	actor.lifecycle.ActiveLease = &ActiveLease{ID: 1}
	if err := deliver(); err == nil || writes != 1 {
		t.Fatalf("leased: %d writes, error %v", writes, err)
	}
}

func TestUnreachableActorStopsDuringGithubTokenWrite(t *testing.T) {
	for _, stop := range []string{"retirement", "parent cancellation"} {
		t.Run(stop, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				target := smTarget("unused-relay")
				commands, rx := async.NewMpsc[ActorCommand](1)
				retire, retirement := async.NewWatch(false)
				_, recovery := async.NewWatch(target.WorkerRecovery)
				updates, _ := CoalescedUpdateChannel()
				failure := viewUnreachable("worker stopped")
				view := async.NewWatchCell(client.ManagedSessionView{Error: failure})
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				actor := newSessionActor(ctx, target, NewActorCommandQueue(rx, target.SessionID),
					async.NewUnbounded[ReturnedConnection](), retirement, view, updates, recovery)
				started := make(chan context.Context, 1)
				cleanup := make(chan struct{})
				release := sync.OnceFunc(func() { close(cleanup) })
				reply, result := async.NewOneshot[error]()
				job := &syncGithubTokenJob{sessionID: target.SessionID, token: new("renewed"), reply: reply, writeRoot: func(ctx context.Context, _ *core.ForegroundAdmission) error {
					started <- ctx
					<-cleanup
					return ctx.Err()
				}}
				if err := commands.Send(ctx, ActorCommandRelayJob{Job: job}); err != nil {
					t.Fatal(err)
				}
				done := make(chan struct{})
				go func() { defer close(done); actor.run() }()
				defer func() { cancel(); release(); <-done }()
				synctest.Wait()
				var writeCtx context.Context
				select {
				case writeCtx = <-started:
				default:
					t.Fatal("root write did not start")
				}
				checkRecoveryBlocked := func() {
					t.Helper()
					if attempt, refusal := updates.SessionGate.TryStart(target.SessionID, core.BackgroundWorkRelayRecovery); refusal == nil {
						attempt.Release()
						t.Error("recovery admitted before root cleanup finished")
					}
				}
				checkRecoveryBlocked()
				// Let the initial reconnect deadline pass before asking for another reply.
				time.Sleep(time.Second)
				synctest.Wait()
				if view.Borrow().Error != failure {
					t.Error("tick reconnected during root write")
				}
				probe, answer := async.NewOneshot[error]()
				if err := commands.Send(ctx, ActorCommandSync{Reply: probe}); err != nil {
					t.Fatal(err)
				}
				synctest.Wait()
				var deferred *RelayJobDeferred
				if refusal, pending, err := answer.TryRecv(); pending || err != nil || !errors.As(refusal, &deferred) || deferred.Reason != RelayJobReconnecting {
					t.Errorf("expected reconnect deferral during root write, got %v pending=%v err=%v", refusal, pending, err)
				}
				if view.Borrow().Error != failure {
					t.Error("explicit sync reconnected during root write")
				}
				if stop == "retirement" {
					retire.SendReplace(true)
				} else {
					cancel()
				}
				synctest.Wait()
				if writeCtx.Err() != context.Canceled || (stop == "retirement" && actor.ctx.Err() != nil) {
					t.Errorf("unexpected cancellation after %s, write=%v actor=%v", stop, writeCtx.Err(), actor.ctx.Err())
				}
				checkRecoveryBlocked()
				select {
				case <-done:
					t.Error("actor exited before root cleanup")
				default:
				}
				release()
				synctest.Wait()
				select {
				case <-done:
				default:
					t.Fatal("actor did not exit after cleanup")
				}
				if err := smMustRecv(t, result, time.Second, "root write reply"); !errors.Is(err, context.Canceled) {
					t.Errorf("root write returned %v", err)
				}
				attempt, refusal := updates.SessionGate.TryStart(target.SessionID, core.BackgroundWorkRelayRecovery)
				if refusal != nil {
					t.Fatal(refusal)
				}
				attempt.Release()
			})
		})
	}
}

// smRegisterWithRecoveryTarget registers the leased relay session and gives
// its record the target the test's recovery plans name.
func smRegisterWithRecoveryTarget(t *testing.T) {
	t.Helper()
	RegisterLeasedRelaySession()
	record, err := store.LoadSessionRecord(core.LeasedRelaySession)
	if err != nil || record == nil {
		t.Fatalf("leased relay session record: %v %v", record, err)
	}
	record.Target = smRecoverySourceTarget()
	if err := store.SaveSession(record); err != nil {
		t.Fatal(err)
	}
}

// smMissingWorkspaceTarget is the relay target of the missing workspace
// tests: its worker is unreachable, its workspace is missing, and restarting
// it touches restarted.
// smWriteFenceWorker installs a stand-in worker that answers the launch fence
// and touches restarted when it runs. A local Windows worker starts through
// `worker launch` rather than `worker run`.
func smWriteFenceWorker(t *testing.T, root, restarted string) {
	t.Helper()
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	// Forward slashes are valid to Windows, to its POSIX shell and in JSON.
	shellRoot := core.PosixQuote(filepath.ToSlash(root))
	script := fmt.Sprintf(`#!/bin/sh
case "$2" in
 build-id) printf '%%s\n' %s ;;
 read-launch) if [ -f %s/worker-launch-state.json ]; then cat %s/worker-launch-state.json; else printf '{}'; fi ;;
 publish-launch)
  while [ "$#" -gt 0 ]; do case "$1" in --operation-id) op="$2"; shift ;; --settings-digest) digest="$2"; shift ;; esac; shift; done
  cat > %s/settings
  if command -v sha256sum >/dev/null; then sum=sha256sum; else sum='shasum -a 256'; fi
  [ "$($sum < %s/settings | cut -d' ' -f1)" = "$digest" ] || exit 1
  printf '{"revision":1,"operation_id":"%%s","state":"pending","build_id":"%%s","boot_inputs":"%%s/boot"}' "$op" %s %s > %s/worker-launch-state.json
  printf published ;;
 revoke-launch) printf already-accepted ;;
 finish-cutover) printf published ;;
 run | launch) sed 's/"state":"pending"/"state":"accepted"/' %s/worker-launch-state.json > %s/accepted && mv %s/accepted %s/worker-launch-state.json && touch %s ;;
 *) exit 1 ;;
esac
`, core.PosixQuote(core.WorkerBuildID()), shellRoot, shellRoot, shellRoot, shellRoot, core.PosixQuote(core.WorkerBuildID()), shellRoot, shellRoot, shellRoot, shellRoot, shellRoot, shellRoot, core.PosixQuote(filepath.ToSlash(restarted)))
	core.InstallFakeWorker(root, "hel", script)
}

func smMissingWorkspaceTarget(t *testing.T, missing, restarted string) sessiontypes.RelaySessionTarget {
	t.Helper()
	root := filepath.Join(t.TempDir(), core.LeasedRelaySession)
	smWriteFenceWorker(t, root, restarted)
	source := core.TargetLocatorLocalBare{WorkerRoot: root}
	record, err := store.LoadSessionRecord(core.LeasedRelaySession)
	if err != nil || record == nil {
		t.Fatalf("load session: %v", err)
	}
	record.Target = source
	if err := store.SaveSession(record); err != nil {
		t.Fatal(err)
	}
	return sessiontypes.RelaySessionTarget{
		SessionID: core.LeasedRelaySession,
		Spec:      core.NewCommandSpec("sh", []string{"-c", "exit 1"}),
		WorkerRecovery: &sessiontypes.WorkerRecoveryPlan{
			SourceTarget:  source,
			Workspace:     &sessiontypes.WorkerWorkspace{Target: core.ManagedWorktreeTargetLocal{}, Directory: missing},
			LivenessProbe: smControlPlan(core.NewCommandSpec("printf", []string{"dead\n"})),
			LaunchRoot:    root, LaunchLocator: core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: root},
			LaunchRefresh: &sessiontypes.WorkerLaunchRefreshPlan{Settings: []byte(`{}`)},
		},
	}
}

func smRecordMissingTarget(context.Context, string, MissingTargetObservation) (bool, func(), error) {
	return true, nil, nil
}

// Hard-won: #1444: a missing workspace kept producing alternating relay errors.
func TestMissingWorkspaceActorParksUntilItsTargetChanges(t *testing.T) {
	const child = "MJ_TEST_MISSING_WORKSPACE_ACTOR_CHILD"
	if !smIsChild(child) {
		smRunInIsolatedChild(t, child, "TestMissingWorkspaceActorParksUntilItsTargetChanges")
		return
	}
	// The parked actor's 70 seconds pass on the bubble's clock, as they did
	// on tokio's paused one.
	synctest.Test(t, func(t *testing.T) {
		writer := store.InstallIsolatedTestWriter()
		defer writer.Shutdown()
		var logs lockedLog
		previous := slog.Default()
		slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn})))
		defer slog.SetDefault(previous)
		smRegisterWithRecoveryTarget(t)
		directory := t.TempDir()
		missing := filepath.Join(directory, "worktree")
		restarted := filepath.Join(directory, "worker-restarted")
		target := smMissingWorkspaceTarget(t, missing, restarted)
		manager := SpawnSessionManagerForTest(t, context.Background(), nil, nil)
		manager.Control.InstallMissingTargetHandler(smRecordMissingTarget)
		manager.Targets.SendReplace([]sessiontypes.RelaySessionTarget{target})
		handle, err := manager.Control.WaitForSession(context.Background(), core.LeasedRelaySession, 5*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		view := handle.View.Clone()
		waiting, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		for {
			if err := view.Changed(waiting); err != nil {
				t.Fatalf("missing workspace was not reported: %v", err)
			}
			if current := view.BorrowAndUpdate(); current.Error != nil && current.Error.Kind == wiretypes.ViewErrorKindTargetMissing {
				// Every viewer reads the message, so it names no path. It
				// points to the trace, and a warning there names the path.
				trace := core.MjCommand("trace --session " + core.LeasedRelaySession)
				if strings.Contains(current.Error.Message, missing) || !strings.Contains(current.Error.Message, trace) {
					t.Fatalf("missing workspace notice names its path or lacks %s: %s", trace, current.Error.Message)
				}
				if text := logs.String(); !strings.Contains(text, "level=WARN") || !strings.Contains(text, "session_id="+core.LeasedRelaySession+" ") || !strings.Contains(text, "path="+missing) {
					t.Fatalf("no session warning names %s:\n%s", missing, text)
				}
				break
			}
		}
		cancel()
		err = handle.SyncNow(context.Background())
		if err == nil || !strings.Contains(err.Error(), "working directory") || strings.Contains(err.Error(), missing) {
			t.Fatalf("a parked actor must reject new relay work with its definitive cause and no path: %v", err)
		}
		time.Sleep(35 * time.Second)
		if changed, _ := view.HasChanged(); changed {
			t.Fatal("definitive view was replaced")
		}
		if err := os.Mkdir(missing, 0o755); err != nil {
			t.Fatal(err)
		}
		time.Sleep(35 * time.Second)
		if _, err := os.Stat(restarted); err == nil {
			t.Fatal("parked actor restarted the worker")
		}

		target.Spec = core.NewCommandSpec("sh", []string{"-c", "exit 1 # revised target"})
		manager.Targets.SendReplace([]sessiontypes.RelaySessionTarget{target})
		deadline := time.Now().Add(15 * time.Second)
		for {
			if _, err := os.Stat(restarted); err == nil {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("new target did not resume recovery")
			}
			time.Sleep(10 * time.Millisecond)
		}
		if err := manager.Shutdown.Shutdown(context.Background()); err != nil {
			t.Fatal(err)
		}
	})
}

// Hard-won: 39b578023: a new recovery plan left the same actor parked on a missing workspace.
func TestMissingWorkspaceActorRetriesWhenRecoveryPlanChanges(t *testing.T) {
	const child = "MJ_TEST_MISSING_WORKSPACE_PLAN_CHANGE_CHILD"
	if !smIsChild(child) {
		smRunInIsolatedChild(t, child, "TestMissingWorkspaceActorRetriesWhenRecoveryPlanChanges")
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	smRegisterWithRecoveryTarget(t)
	directory := t.TempDir()
	missing := filepath.Join(directory, "missing-workspace")
	restored := filepath.Join(directory, "restored-workspace")
	restarted := filepath.Join(directory, "worker-restarted")
	if err := os.Mkdir(restored, 0o755); err != nil {
		t.Fatal(err)
	}
	target := smMissingWorkspaceTarget(t, missing, restarted)
	manager := SpawnSessionManagerForTest(t, context.Background(), nil, nil)
	manager.Control.InstallMissingTargetHandler(smRecordMissingTarget)
	manager.Targets.SendReplace([]sessiontypes.RelaySessionTarget{target})
	handle, err := manager.Control.WaitForSession(context.Background(), core.LeasedRelaySession, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	view := handle.View.Clone()
	waiting, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if _, err := view.WaitFor(waiting, func(current client.ManagedSessionView) bool {
		return current.Error != nil && current.Error.Kind == wiretypes.ViewErrorKindTargetMissing
	}); err != nil {
		t.Fatalf("missing workspace was not reported: %v", err)
	}
	if _, err := os.Stat(restarted); err == nil {
		t.Fatal("the worker restarted onto a missing workspace")
	}
	plan := *target.WorkerRecovery
	workspace := *plan.Workspace
	workspace.Directory = restored
	plan.Workspace = &workspace
	target.WorkerRecovery = &plan
	manager.Targets.SendReplace([]sessiontypes.RelaySessionTarget{target})
	same, err := manager.Control.WaitForSession(context.Background(), core.LeasedRelaySession, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if handle.Commands != same.Commands {
		t.Fatal("plan update replaced the actor")
	}
	smEventually(t, 15*time.Second, "actor did not retry recovery with the updated workspace", func() bool {
		current := view.Borrow()
		missingNow := current.Error != nil && current.Error.Kind == wiretypes.ViewErrorKindTargetMissing
		_, restartedErr := os.Stat(restarted)
		return !missingNow && restartedErr == nil
	})
	if _, err := os.Stat(missing); err == nil {
		t.Fatal("the old workspace must remain missing")
	}
	if err := manager.Shutdown.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// An unfenced orphaned hold is the actor's to release, but a session-gate
// holder defers it without dropping the connection. Dropping the gate lets
// the actor release the hold and reopen the sub-agent queue. Sync and the
// initial tick may race to establish the connection.
//
// Hard-won: #1722: an explicit sync lost deferred admission repair.
func TestUnfencedHoldWaitsForABusyGateThenReleasesAndReopensAdmission(t *testing.T) {
	const child = "MJ_TEST_ORPHANED_HOLD_GATE_CHILD"
	if !smIsChild(child) {
		smRunInIsolatedChild(t, child, "TestUnfencedHoldWaitsForABusyGateThenReleasesAndReopensAdmission")
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	RegisterLeasedRelaySession()
	relayRoot := filepath.Join(t.TempDir(), "relay")
	if err := os.MkdirAll(relayRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	admissionPath := filepath.Join(relayRoot, "subagent-admission.json")
	admissionOpen := func() bool {
		data, err := os.ReadFile(admissionPath)
		if err != nil {
			return false
		}
		var state struct {
			Open bool `json:"open"`
		}
		return json.Unmarshal(data, &state) == nil && state.Open
	}
	hold := func() *core.InPlaceMoveHold {
		snapshot, err := worker.ReadRelaySnapshot(relayRoot)
		if err != nil {
			t.Fatal(err)
		}
		operational := snapshot.OperationalState()
		return operational.InPlaceMoveHold
	}
	func() {
		relay, err := worker.DurableRelayOpen(relayRoot, core.LeasedRelaySession, "1.0.0")
		if err != nil {
			t.Fatal(err)
		}
		// The relay is dropped at the end of this block, which releases the
		// journal for the stand-in relay's own process.
		defer relay.Shutdown()
		operational := relay.OperationalState()
		response := relay.Handle(core.RelayRequestEnvelope{
			RequestID:       "seed-orphaned-hold",
			ProtocolVersion: core.RelayProtocolVersion,
			Request:         core.RelayRequestHoldInPlaceMoveDispatch{OperationID: "orphaned-move", ExpectedStoreID: *operational.StoreID},
		})
		if _, ok := response.Body.(core.RelayResponseBodyOk); !ok {
			t.Fatalf("%+v", response)
		}
	}()
	manager := SpawnSessionManagerForTest(t, context.Background(), nil, nil)
	// Hold the gate before the actor can attempt its first repair.
	heldGate, refusal := manager.Control.SessionGate.TryStart(core.LeasedRelaySession, core.BackgroundWorkWorkerObservation)
	if refusal != nil {
		t.Fatalf("hold the session gate: %v", refusal.Holders)
	}
	manager.Targets.SendReplace([]sessiontypes.RelaySessionTarget{LeasedRelayTarget(relayRoot)})
	session, err := manager.Control.WaitForSession(context.Background(), core.LeasedRelaySession, 5*time.Second)
	if err != nil {
		t.Fatalf("manager registered the relay actor: %v", err)
	}
	if err := session.SyncNow(context.Background()); err != nil {
		t.Fatalf("relay actor established a live connection: %v", err)
	}
	if !session.CurrentView().Connected {
		t.Fatal("the actor is not connected")
	}
	// The busy gate deferred the repair: the connection stayed and the hold
	// and the closed admission are untouched.
	time.Sleep(150 * time.Millisecond)
	if hold() == nil {
		t.Fatal("a busy session gate must defer the orphaned-hold release")
	}
	if admissionOpen() {
		t.Fatal("the deferred repair reopened admission")
	}

	heldGate.Release()
	smEventually(t, 5*time.Second, "the released gate did not resume the orphaned-hold repair", func() bool {
		return hold() == nil && admissionOpen()
	})
	if !session.CurrentView().Connected {
		t.Fatal("the actor kept its connection")
	}
	shutdown, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := manager.Shutdown.Shutdown(shutdown); err != nil {
		t.Fatalf("manager shutdown task completed cleanly: %v", err)
	}
}

func TestSessionManagerShutdownJoinsALiveRelayActor(t *testing.T) {
	const child = "MJ_TEST_MANAGER_SHUTDOWN_CHILD"
	if !smIsChild(child) {
		smRunInIsolatedChild(t, child, "TestSessionManagerShutdownJoinsALiveRelayActor")
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	RegisterLeasedRelaySession()
	relayRoot := t.TempDir()
	manager := SpawnSessionManagerForTest(t, context.Background(), nil, nil)
	manager.Targets.SendReplace([]sessiontypes.RelaySessionTarget{LeasedRelayTarget(relayRoot)})
	session, err := manager.Control.WaitForSession(context.Background(), core.LeasedRelaySession, 2*time.Second)
	if err != nil {
		t.Fatalf("manager registered the relay actor: %v", err)
	}
	if err := session.SyncNow(context.Background()); err != nil {
		t.Fatalf("relay actor established a live connection: %v", err)
	}
	if !session.CurrentView().Connected {
		t.Fatal("the actor is not connected")
	}
	// Handoff closes background admission before the last caller joins.
	manager.Control.SessionGate.Close()
	shutdown, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := session.SyncNow(shutdown); err != nil {
		t.Fatalf("explicit sync during shutdown: %v", err)
	}
	if err := manager.Shutdown.Shutdown(shutdown); err != nil {
		t.Fatalf("manager shutdown stayed within its deadline: %v", err)
	}
}

// Hard-won: 2b74434f9: stale delivery batches and reconnects could restore pre-clear mailbox messages.
func TestMailboxDeliverySerializesClearCompletionAndRechecksStaleBatches(t *testing.T) {
	const child = "MJ_TEST_CLEAR_MAILBOX_ACTOR"
	if !smIsChild(child) {
		smRunInIsolatedChild(t, child, "TestMailboxDeliverySerializesClearCompletionAndRechecksStaleBatches")
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	RegisterLeasedRelaySession()
	root := t.TempDir()
	target := LeasedRelayTarget(root)
	target.Spec.Env[core.RelaySessionConfigured] = "1"
	target.Spec.Env[core.ClearMailboxControl] = "1"
	commandsTx, commandsRx := async.NewMpsc[ActorCommand](8)
	releases := async.NewUnbounded[ReturnedConnection]()
	_, retirementRx := async.NewWatch(false)
	viewTx := async.NewWatchCell(client.ManagedSessionView{})
	view := viewTx.Reader()
	updates, _ := CoalescedUpdateChannel()
	_, recoveryRx := async.NewWatch(target.WorkerRecovery)
	actorDone := make(chan struct{})
	ctx, stopActor := context.WithCancel(context.Background())
	t.Cleanup(func() {
		stopActor()
		<-actorDone
		WaitForRelayProxiesForTest(t)
	})
	go func() {
		defer close(actorDone)
		RunSessionActor(ctx, target, commandsRx, releases, retirementRx, viewTx, updates, recoveryRx)
	}()
	handle := &ManagedSessionHandle{SessionID: core.LeasedRelaySession, Commands: commandsTx, Releases: releases, View: view}
	if err := handle.SyncNow(ctx); err != nil {
		t.Fatal(err)
	}
	enqueue := func(key string) core.MailboxEvent {
		event := core.MailboxEvent{Key: key, Source: "test", Wake: false, CreatedAtMs: 1, Body: core.MailboxEventBodyPlainText{Text: key}}
		encoded, err := core.SerdeJSON(event)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.EnqueueMailboxEvent(key, core.LeasedRelaySession, string(encoded), false, false); err != nil {
			t.Fatal(err)
		}
		return event
	}
	before := enqueue("actor-before-clear")
	if _, err := handle.Submit(ctx, "clear-request", core.RelayCommandClearContext{}); err != nil {
		t.Fatal(err)
	}
	during := enqueue("actor-during-clear")
	delivery, err := handle.DeliverMailboxEvent(ctx, during)
	if err != nil {
		t.Fatal(err)
	}
	if _, pending := delivery.(store.MailboxEventDeliveryPending); !pending {
		t.Fatalf("delivery during clear = %#v, want Pending", delivery)
	}
	if err := os.WriteFile(filepath.Join(root, "complete-clear"), []byte("complete"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := handle.SyncNow(ctx); err != nil {
		t.Fatal(err)
	}
	for _, event := range []core.MailboxEvent{before, during} {
		delivery, err := handle.DeliverMailboxEvent(ctx, event)
		if err != nil {
			t.Fatal(err)
		}
		if _, discarded := delivery.(store.MailboxEventDeliveryDiscarded); !discarded {
			t.Fatalf("delivery of %s after clear = %#v, want Discarded", event.Key, delivery)
		}
	}
	after := enqueue("actor-after-clear")
	delivery, err = handle.DeliverMailboxEvent(ctx, after)
	if err != nil {
		t.Fatal(err)
	}
	accepted, ok := delivery.(store.MailboxEventDeliveryAccepted)
	if !ok {
		t.Fatalf("fresh event was not delivered: %#v", delivery)
	}
	ordinal := accepted.Value
	command := store.MailboxCommandID(after.Key)
	if started, err := store.BeginMailboxAttempt(after.Key, command, "test-attempt"); err != nil || !started {
		t.Fatalf("begin mailbox attempt: %v %v", started, err)
	}
	if err := store.MarkMailboxEventAcceptedForAttempt(after.Key, command, ordinal, "test-attempt"); err != nil {
		t.Fatal(err)
	}
	uncertain := enqueue("actor-uncertain")
	// rusqlite waits up to five seconds for a writer by default. A plain
	// database/sql connection does not wait at all, and the actor's own write
	// can be in flight when this one starts.
	database, err := sql.Open("sqlite", store.DatabasePath()+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := database.Exec("INSERT INTO mailbox_delivery_attempts(event_key,attempt_id,command_id,uncertain_reason) VALUES (?1,'attempt','command','lost acknowledgement')", uncertain.Key); err != nil {
		t.Fatal(err)
	}
	if err := database.Close(); err != nil {
		t.Fatal(err)
	}
	// Dropping the handle ends the actor.
	stopActor()
	select {
	case <-actorDone:
	case <-time.After(5 * time.Second):
		t.Fatal("the actor did not stop")
	}
	// A fresh controller connection replays the same worker journal and must
	// still skip the old batch and return the original accepted receipt.
	var connection *StandaloneSession
	gate := store.WorkerTestGate()
	if _, err := SubmitActorCommand(context.Background(), gate, &target, &connection, store.MailboxCommandID(before.Key),
		core.RelayCommandDeliverMailboxEvent{Event: before}, smActorSync(gate, &target, &connection)); err == nil {
		t.Fatal("a discarded event was delivered again")
	}
	got, err := SubmitActorCommand(context.Background(), gate, &target, &connection, store.MailboxCommandID(after.Key),
		core.RelayCommandDeliverMailboxEvent{Event: after}, smActorSync(gate, &target, &connection))
	if err != nil {
		t.Fatal(err)
	}
	if got != ordinal {
		t.Fatalf("ordinal = %d, want %d", got, ordinal)
	}
	if connection == nil {
		t.Fatal("mailbox state is checked only after relay synchronization")
	}
	if _, err := SyncActorConnection(context.Background(), gate, &target, &connection); err != nil {
		t.Fatal(err)
	}
	hold := gate.AcquireCloseKind(core.LeasedRelaySession, core.CloseKindClose)
	latestOrdinal := func() uint64 { return connection.OperationalState().LatestOrdinal }
	beforeHold := latestOrdinal()
	_, fenced := SubmitActorCommand(context.Background(), gate, &target, &connection, "held-mailbox",
		core.RelayCommandDeliverMailboxEvent{Event: uncertain}, smActorSync(gate, &target, &connection))
	var deferred mailboxAdmissionDeferred
	if !errors.As(fenced, &deferred) || !IsSubmissionFenced(fenced) {
		t.Fatalf("held submission error = %v", fenced)
	}
	if got := latestOrdinal(); got != beforeHold {
		t.Fatalf("latest ordinal %d, want %d", got, beforeHold)
	}
	hold.Release()
	freshGate := store.WorkerTestGate()
	_, uncertainErr := SubmitActorCommand(context.Background(), freshGate, &target, &connection, "uncertain-command",
		core.RelayCommandDeliverMailboxEvent{Event: uncertain}, smActorSync(freshGate, &target, &connection))
	if !errors.As(uncertainErr, &deferred) {
		t.Fatalf("uncertain submission error = %v", uncertainErr)
	}
	if got := latestOrdinal(); got != beforeHold {
		t.Fatalf("latest ordinal %d, want %d", got, beforeHold)
	}
	failure := SubmitFailureOf(uncertainErr)
	if failure.Failure.Unconfirmed || failure.Failure.Refused || failure.submissionFenced {
		t.Fatalf("failure = %+v", failure)
	}
	if !strings.Contains(failure.Failure.Message, "session lifecycle or mailbox state prevents submission") {
		t.Fatalf("message = %q", failure.Failure.Message)
	}
	_, snapshotErr := SubmitActorCommand(context.Background(), freshGate, &target, &connection, "missing-outbox-command",
		core.RelayCommandDeliverMailboxEvent{Event: core.MailboxEvent{
			Key: "missing-outbox-row", Source: "test", Wake: true, CreatedAtMs: 1,
			Body: core.MailboxEventBodyParentMessage{Text: "must not send"},
		}}, smActorSync(freshGate, &target, &connection))
	snapshotFailure := SubmitFailureOf(snapshotErr)
	if snapshotErr == nil || snapshotFailure.Failure.Unconfirmed || snapshotFailure.Failure.Refused {
		t.Fatalf("snapshot failure = %v, %+v", snapshotErr, snapshotFailure)
	}
	if err := connection.Detach(context.Background()); err != nil {
		t.Fatal(err)
	}
	// Detach drops the connection and returns; the proxy process that owns the
	// relay database exits on its own afterwards, and the relay opens with no
	// busy timeout, so wait for that owner to leave.
	var relay *worker.DurableRelay
	relayOwnerDeadline := time.Now().Add(30 * time.Second)
	for {
		relay, err = worker.DurableRelayOpen(root, core.LeasedRelaySession, "test")
		if err == nil {
			break
		}
		if !strings.Contains(err.Error(), "database is locked") || time.Now().After(relayOwnerDeadline) {
			t.Fatal(err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	defer relay.Shutdown()
	drained, err := relay.DrainMailbox("PostToolBatch", nil)
	if err != nil {
		t.Fatal(err)
	}
	mailbox, ok := drained.(core.RelayResponsePayloadMailboxDrained)
	if !ok {
		t.Fatalf("unexpected drain: %#v", drained)
	}
	if mailbox.Count != 1 {
		t.Fatalf("count = %d, want 1", mailbox.Count)
	}
	if mailbox.Text == nil || !strings.Contains(*mailbox.Text, "actor-after-clear") {
		t.Fatalf("drained text = %v", mailbox.Text)
	}
}

// Hard-won: 82e4c8a44: an oversized delegation reply also prevented idle worker replacement.
func TestBrokenDelegationTransportPreservesWorkerControlAndIdleReservation(t *testing.T) {
	const child = "MJ_TEST_DELEGATION_CONTROL_ISOLATION"
	if !smIsChild(child) {
		smRunInIsolatedChild(t, child, "TestBrokenDelegationTransportPreservesWorkerControlAndIdleReservation")
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	RegisterLeasedRelaySession()
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "disconnect-subagent-queue"), []byte("disconnect every queue poll"), 0o644); err != nil {
		t.Fatal(err)
	}
	target := LeasedRelayTarget(root)
	target.Spec.Env[core.RelaySessionConfigured] = "1"
	ctx := context.Background()
	connection, err := ConnectStandaloneSession(ctx, &target)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		connection.Close()
		WaitForRelayProxiesForTest(t)
	})
	connection.StartObserving(ctx, &target)
	deadline := time.Now().Add(10 * time.Second)
	for {
		snapshot, err := connection.Sync(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if snapshot.SubagentQueueError != nil && strings.Contains(*snapshot.SubagentQueueError, "synchronization failed") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("queue failure was not reported")
		}
		time.Sleep(20 * time.Millisecond)
	}
	reserved, err := connection.ReserveIdle(ctx, "idle-despite-delegation-failure", false)
	if err != nil || !reserved {
		t.Fatalf("delegation failures must not block the worker's atomic idle reservation: %v %v", reserved, err)
	}
	if _, err := connection.Sync(ctx); err != nil {
		t.Fatalf("control sync must remain usable: %v", err)
	}
	if err := connection.Detach(ctx); err != nil {
		t.Fatal(err)
	}
}

// smSetSubagentPolicy sets the leased relay session's sub-agent policy.
func smSetSubagentPolicy(t *testing.T, policy core.SubagentPolicy) {
	t.Helper()
	record, err := store.LoadSessionRecord(core.LeasedRelaySession)
	if err != nil || record == nil {
		t.Fatalf("leased relay session record: %v %v", record, err)
	}
	record.Subagents = &policy
	if err := store.SaveSession(record); err != nil {
		t.Fatal(err)
	}
}

func smAdmissionState(t *testing.T, relayRoot string) (open bool, calls int) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(relayRoot, "subagent-admission.json"))
	if err != nil {
		t.Fatal(err)
	}
	var state struct {
		Open  bool `json:"open"`
		Calls int  `json:"calls"`
	}
	if err := json.Unmarshal(data, &state); err != nil {
		t.Fatalf("%s: %v", data, err)
	}
	return state.Open, state.Calls
}

// Hard-won: AFK review #1/#2: equal availability hid missed transitions on reconnect.
func TestReconnectRetriesSubagentAdmissionAfterLostOpenReply(t *testing.T) {
	const child = "MJ_TEST_SUBAGENT_ADMISSION_RECONNECT_CHILD"
	if !smIsChild(child) {
		targets.NewIsolatedTest(targets.TestName("session_manager::tests", "TestReconnectRetriesSubagentAdmissionAfterLostOpenReply")).
			Env(child, "1").
			Env(core.DropAdmissionOpenReply, "1").
			IsolatedStore(t.TempDir()).
			Run(t)
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	RegisterLeasedRelaySession()
	smSetSubagentPolicy(t, core.SubagentPolicy{Mode: core.SubagentPolicyMjolnir})

	relayRoot := t.TempDir()
	target := LeasedRelayTarget(relayRoot)
	waitProxies := smTrackReconnectProxies(t, &target)
	defer waitProxies()
	if _, err := store.SetOperatorAway(true, 0); err != nil {
		t.Fatal(err)
	}
	var connection *StandaloneSession
	defer smDetachReconnect(t, &connection)
	gate := store.WorkerTestGate()
	ctx := context.Background()
	if _, err := SyncActorConnection(ctx, gate, &target, &connection); err == nil {
		t.Fatal("the first worker lost the open reply")
	}
	if connection != nil {
		t.Fatal("the failed connection must be abandoned")
	}
	if _, err := os.Stat(filepath.Join(relayRoot, "drop-admission-open-reply-once")); err != nil {
		t.Fatal(err)
	}

	// The worker misses off/on. Reconnect must deliver revision3 although the
	// last availability value it received was already true.
	for _, away := range []bool{false, true} {
		if _, err := store.SetOperatorAway(away, 0); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := SyncActorConnection(ctx, gate, &target, &connection); err != nil {
		t.Fatalf("the next relay connection repairs the gate: %v", err)
	}
	// A still-connected actor must also send a new revision with the same bool.
	for _, away := range []bool{false, true} {
		if _, err := store.SetOperatorAway(away, 0); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := SyncActorConnection(ctx, gate, &target, &connection); err != nil {
		t.Fatal(err)
	}
	log, err := os.ReadFile(filepath.Join(relayRoot, "operator-presence.log"))
	if err != nil {
		t.Fatal(err)
	}
	if string(log) != "1 true\n3 true\n5 true\n" {
		t.Fatalf("operator presence log = %q", log)
	}
	if connection == nil {
		t.Fatal("the connection was not kept")
	}
	if open, calls := smAdmissionState(t, relayRoot); !open || calls != 2 {
		t.Fatalf("admission open=%v calls=%d, want open after 2 calls", open, calls)
	}
	smWaitReconnectObserver(t, relayRoot)
}

func TestReconnectRetriesMessageOnlyAdmissionAfterLostOpenReply(t *testing.T) {
	const child = "MJ_TEST_MESSAGE_ONLY_ADMISSION_RECONNECT_CHILD"
	if !smIsChild(child) {
		targets.NewIsolatedTest(targets.TestName("session_manager::tests", "TestReconnectRetriesMessageOnlyAdmissionAfterLostOpenReply")).
			Env(child, "1").
			Env(core.DropAdmissionOpenReply, "1").
			IsolatedStore(t.TempDir()).
			Run(t)
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	if _, _, err := core.ConfigUpdate(func(config *core.Config) (struct{}, error) {
		config.Github.Watch.Enabled = true
		config.Jev.Enabled = true
		return struct{}{}, nil
	}); err != nil {
		t.Fatal(err)
	}
	RegisterLeasedRelaySession()
	smSetSubagentPolicy(t, core.SubagentPolicy{Mode: core.SubagentPolicyNative})

	relayRoot := t.TempDir()
	target := LeasedRelayTarget(relayRoot)
	waitProxies := smTrackReconnectProxies(t, &target)
	defer waitProxies()
	var connection *StandaloneSession
	defer smDetachReconnect(t, &connection)
	gate := store.WorkerTestGate()
	ctx := context.Background()
	if _, err := SyncActorConnection(ctx, gate, &target, &connection); err == nil {
		t.Fatal("the first worker lost the open reply")
	}
	if connection != nil {
		t.Fatal("the failed connection must be abandoned")
	}
	if _, err := os.Stat(filepath.Join(relayRoot, "drop-admission-open-reply-once")); err != nil {
		t.Fatal(err)
	}

	if _, err := SyncActorConnection(ctx, gate, &target, &connection); err != nil {
		t.Fatalf("the next relay connection repairs the message-only gate: %v", err)
	}
	if connection == nil {
		t.Fatal("the connection was not kept")
	}
	if open, calls := smAdmissionState(t, relayRoot); !open || calls != 2 {
		t.Fatalf("admission open=%v calls=%d, want open after 2 calls", open, calls)
	}
	smWaitReconnectObserver(t, relayRoot)
}

// The observer and main relay must stop before their proxy processes are joined.
func smDetachReconnect(t *testing.T, connection **StandaloneSession) {
	t.Helper()
	if *connection != nil {
		(*connection).StopObserving(context.Background())
		if err := (*connection).Detach(context.Background()); err != nil {
			t.Errorf("detach relay: %v", err)
		}
	}
}

func smWaitReconnectObserver(t *testing.T, relayRoot string) {
	t.Helper()
	smEventually(t, 30*time.Second, "observer connected", func() bool {
		log, _ := os.ReadFile(filepath.Join(relayRoot, core.RelayRequestLog))
		return strings.Contains(string(log), "poll_subagent_queue\n")
	})
}

func TestShutdownSuppressesAutomaticTicksButAllowsFinalReconnect(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		target := smTarget("sh")
		_, recovery := async.NewWatch(target.WorkerRecovery)
		commands, rx := async.NewMpsc[ActorCommand](1)
		_, retirement := async.NewWatch(false)
		view := async.NewWatchCell(client.ManagedSessionView{})
		updates, _ := CoalescedUpdateChannel()
		actor := newSessionActor(t.Context(), target, NewActorCommandQueue(rx, target.SessionID),
			async.NewUnbounded[ReturnedConnection](), retirement, view, updates, recovery)
		defer actor.stopStorage()
		actor.memoryPending = true
		actor.handleCommand(ActorCommandTriggerLiveSync{Trigger: "refs_changed"})
		updates.SessionGate.Close()
		if actor.beginPass() || actor.livePending != nil || actor.memoryPending {
			t.Fatal("expected a live actor with no automatic sync pending")
		}
		// The initial tick is overdue. Only the later command should wake us.
		time.AfterFunc(time.Second, func() {
			if err := commands.Send(t.Context(), ActorCommandTriggerLiveSync{Trigger: "later"}); err != nil {
				t.Error(err)
			}
		})
		event := actor.nextEvent()
		if _, ok := event.(evCommand); !ok {
			t.Fatalf("expected command after shutdown, got %T", event)
		}
		actor.finalPending = []pendingFinalSync{{}}
		event = actor.nextEvent()
		if _, ok := event.(evTick); !ok {
			t.Fatalf("expected reconnect for final sync, got %T", event)
		}
	})
}

func TestTriggerLiveSyncSchedulesWithoutDisturbingFinal(t *testing.T) {
	manager, managerRx := async.NewMpsc[ManagerCommand](1)
	commands, commandsRx := async.NewMpsc[ActorCommand](1)
	control := SessionManagerControl{Commands: manager}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	done := make(chan bool, 1)
	go func() { done <- control.TriggerLiveSync(ctx, "session-1", "spot") }()
	request, ok := managerRx.Recv(ctx)
	if !ok {
		t.Fatal("missing manager lookup")
	}
	request.(ManagerCommandSession).Reply.Send(&ManagedSessionHandle{Commands: commands})
	if !<-done {
		t.Fatal("trigger not sent")
	}
	command, ok := commandsRx.Recv(ctx)
	if !ok {
		t.Fatal("missing actor command")
	}
	target := smTarget("sh")
	recovery, recoveryRx := async.NewWatch(target.WorkerRecovery)
	_ = recovery
	_, actorRx := async.NewMpsc[ActorCommand](1)
	releases := async.NewUnbounded[ReturnedConnection]()
	_, retirement := async.NewWatch(false)
	view := async.NewWatchCell(client.ManagedSessionView{})
	updates, _ := CoalescedUpdateChannel()
	actor := newSessionActor(ctx, target, NewActorCommandQueue(actorRx, "session-1"), releases, retirement, view, updates, recoveryRx)
	defer actor.stopStorage()
	actor.liveRetryAt = time.Now().Add(time.Hour)
	actor.handleCommand(command)
	if actor.livePending == nil || *actor.livePending != "spot" || !actor.liveRetryAt.IsZero() || !actor.liveSyncReady(time.Now()) {
		t.Fatal("trigger did not clear retry backoff")
	}
	actor.livePending = nil
	actor.finalPending = []pendingFinalSync{{}}
	actor.liveRetryAt = time.Now().Add(time.Hour)
	actor.handleCommand(ActorCommandTriggerLiveSync{Trigger: "later"})
	if actor.livePending != nil || len(actor.finalPending) != 1 || actor.liveRetryAt.IsZero() {
		t.Fatal("trigger disturbed final sync")
	}
	if (SessionManagerControl{}).TriggerLiveSync(ctx, "none", "x") {
		t.Fatal("zero manager accepted trigger")
	}
}

func TestKeepS3SyncProviderRunsOnlyForPublishedNonFinalProtocol120Syncs(t *testing.T) {
	for _, test := range []struct {
		name      string
		protocol  uint32
		isFinal   bool
		receipt   bool
		resultErr error
		provider  bool
		wantCalls int
	}{
		{name: "non-final", protocol: core.RelayKeepS3Protocol, receipt: true, provider: true, wantCalls: 1},
		{name: "newer protocol", protocol: core.RelayKeepS3Protocol + 1, receipt: true, provider: true, wantCalls: 1},
		{name: "final", protocol: core.RelayKeepS3Protocol, isFinal: true, receipt: true, provider: true},
		{name: "old protocol", protocol: core.RelayKeepS3Protocol - 1, receipt: true, provider: true},
		{name: "stale publication", protocol: core.RelayKeepS3Protocol, provider: true},
		{name: "publication failed", protocol: core.RelayKeepS3Protocol, receipt: true, resultErr: errors.New("publish failed"), provider: true},
		{name: "not installed", protocol: core.RelayKeepS3Protocol, receipt: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			client := &RelayClient{protocolVersion: test.protocol}
			calls := 0
			var provider KeepS3SyncProvider
			if test.provider {
				provider = func(_ context.Context, sessionID string, got *RelayClient) error {
					calls++
					if sessionID != "session" || got != client {
						t.Fatalf("provider arguments %q %p", sessionID, got)
					}
					return errors.New("keep upload failed")
				}
			}
			var receipt *SyncPublication
			if test.receipt {
				receipt = &SyncPublication{Generation: 1}
			}
			err := syncKeepS3AfterPublication(t.Context(), "session", client, test.isFinal, receipt, test.resultErr, provider)
			var keepErr *keepS3SyncError
			if (errors.As(err, &keepErr)) != (test.wantCalls > 0) {
				t.Fatalf("unexpected error: %v", err)
			}
			if calls != test.wantCalls {
				t.Fatalf("provider calls = %d, want %d", calls, test.wantCalls)
			}
		})
	}
}

func TestKeepS3RetryPreservesUrgentTrigger(t *testing.T) {
	for _, urgent := range []bool{false, true} {
		t.Run(fmt.Sprint(urgent), func(t *testing.T) {
			previous := "old mirror failure"
			_, actorRx := async.NewMpsc[ActorCommand](1)
			releases := async.NewUnbounded[ReturnedConnection]()
			_, retirement := async.NewWatch(false)
			view := async.NewWatchCell(client.ManagedSessionView{})
			updates, _ := CoalescedUpdateChannel()
			target := smTarget("sh")
			_, recovery := async.NewWatch(target.WorkerRecovery)
			actor := newSessionActor(t.Context(), target, NewActorCommandQueue(actorRx, "session-1"), releases, retirement, view, updates, recovery)
			defer actor.stopStorage()
			actor.liveLastError.value = &previous
			client := &RelayClient{protocolVersion: core.RelayKeepS3Protocol}
			calls := 0
			started, finish := make(chan struct{}), make(chan struct{})
			provider := func(context.Context, string, *RelayClient) error {
				calls++
				if calls == 1 {
					close(started)
					<-finish
					return errors.New("upload failed")
				}
				return nil
			}
			receipt := &SyncPublication{Generation: 1}
			complete := func(err error) {
				tx, rx := async.NewOneshot[async.Result[*FinalSyncReceipt]]()
				tx.Send(async.Result[*FinalSyncReceipt]{Err: err})
				actor.liveResult = rx
				actor.handleMemoryDone(nil)
			}
			result := make(chan error, 1)
			go func() {
				result <- syncKeepS3AfterPublication(t.Context(), "session", client, false, receipt, nil, provider)
			}()
			<-started
			if urgent {
				actor.liveRetryAt = time.Now().Add(time.Hour)
				actor.handleCommand(ActorCommandTriggerLiveSync{Trigger: "ec2_spot_interruption"})
			}
			close(finish)
			err := <-result
			actor.reportLiveSyncOutcome("session", err, true)
			complete(err)
			if actor.liveLastError.value != nil {
				t.Fatal("keep error was reported as a mirror error")
			}
			if actor.livePending == nil || actor.liveFailures != 1 {
				t.Fatal("retry not scheduled")
			}
			if urgent {
				if *actor.livePending != "ec2_spot_interruption" || !actor.liveRetryAt.IsZero() {
					t.Fatal("urgent trigger was delayed")
				}
			} else {
				if *actor.livePending != "keep_s3_retry" || actor.liveRetryAt.IsZero() || actor.liveSyncReady(time.Now()) {
					t.Fatal("backoff not scheduled")
				}
				if !actor.liveSyncReady(actor.liveRetryAt.Add(time.Nanosecond)) {
					t.Fatal("retry never becomes ready")
				}
			}
			actor.livePending = nil
			err = syncKeepS3AfterPublication(t.Context(), "session", client, false, receipt, nil, provider)
			if err != nil || calls != 2 {
				t.Fatalf("retry: calls=%d error=%v", calls, err)
			}
			actor.reportLiveSyncOutcome("session", err, true)
			complete(err)
			if actor.liveFailures != 0 || !actor.liveRetryAt.IsZero() || actor.lastKeepS3Error != "" {
				t.Fatal("success did not clear retry")
			}
		})
	}
}

// lockedLog is a log destination that goroutines write while the test reads.
type lockedLog struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *lockedLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *lockedLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

func TestUnreachableActorGithubDeliveryTurn(t *testing.T) {
	for _, scenario := range []string{"cancel during write", "success", "cancel before claim"} {
		t.Run(scenario, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				target := smTarget("unused-relay")
				commands, rx := async.NewMpsc[ActorCommand](1)
				_, retirement := async.NewWatch(false)
				_, recovery := async.NewWatch(target.WorkerRecovery)
				updates, _ := CoalescedUpdateChannel()
				view := async.NewWatchCell(client.ManagedSessionView{Error: viewUnreachable("worker stopped")})
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				actor := newSessionActor(ctx, target, NewActorCommandQueue(rx, target.SessionID), async.NewUnbounded[ReturnedConnection](), retirement, view, updates, recovery)
				defer actor.stopStorage()
				handle := ManagedSessionHandle{SessionID: target.SessionID, Commands: commands}
				var registry DeliveryRegistry
				path := filepath.Join(t.TempDir(), "token")
				rotate := func(token string) {
					if err := os.WriteFile(path, []byte(token), 0600); err != nil {
						t.Fatal(err)
					}
				}
				rotate("original")
				cleanup := make(chan struct{})
				release := sync.OnceFunc(func() { close(cleanup) })
				defer release()
				var reads int
				var writes []string
				var firstWrite context.Context
				push := func(caller context.Context) <-chan error {
					result := make(chan error, 1)
					go func() {
						result <- registry.DeliverGithubToken(caller, target.SessionID, func() (core.GithubConfig, error) {
							reads++
							return core.GithubConfig{SessionTokenPath: &path}, nil
						}, func(ctx context.Context, token *string) error {
							return handle.SyncGithubToken(ctx, token, func(write context.Context, _ *core.ForegroundAdmission) error {
								// As in the daemon, either caller or actor can cancel the write.
								combined, cancel := context.WithCancel(ctx)
								defer cancel()
								stop := context.AfterFunc(write, cancel)
								defer stop()
								if token == nil {
									return errors.New("missing token")
								}
								writes = append(writes, *token)
								if len(writes) == 1 {
									firstWrite = combined
									<-cleanup
								}
								return combined.Err()
							})
						})
					}()
					synctest.Wait()
					return result
				}
				// Drive commands independently of completion events, including the interval
				// after the task exits but before the actor reaps it.
				process := func() {
					t.Helper()
					command, ok, _ := rx.TryRecv()
					if !ok {
						t.Fatal("no queued command")
					}
					actor.handleCommand(command)
					synctest.Wait()
				}
				checkResult := func(result <-chan error, want error) {
					t.Helper()
					select {
					case err := <-result:
						if !errors.Is(err, want) {
							t.Errorf("push returned %v, want %v", err, want)
						}
					default:
						t.Error("push still waiting")
					}
				}
				reap := func() {
					t.Helper()
					if actor.rootWriteRunning() {
						t.Fatal("root write still running")
					}
					synctest.Wait()
				}
				caller, stop := context.WithCancel(ctx)
				defer stop()
				first := push(caller)
				if scenario == "cancel before claim" {
					stop()
					synctest.Wait()
					checkResult(first, context.Canceled)
					process()
					if actor.rootWrite.task != nil || updates.SessionGate.IsBusy(target.SessionID) || len(writes) != 0 {
						t.Error("actor admitted canceled queued write")
					}
					release()
					synctest.Wait()
					reap()
					return
				}
				process()
				if firstWrite == nil || writes[0] != "original" {
					t.Fatalf("first write: %v", writes)
				}
				var second <-chan error
				var want error
				if scenario == "cancel during write" {
					stop()
					synctest.Wait()
					want = context.Canceled
					if firstWrite.Err() != want {
						t.Error("caller cancellation did not reach root write")
					}
					probe, answer := async.NewOneshot[error]()
					if err := commands.TrySend(ActorCommandSync{Reply: probe}); err != nil {
						t.Fatal(err)
					}
					process()
					var deferred *RelayJobDeferred
					if refusal, pending, err := answer.TryRecv(); pending || err != nil || !errors.As(refusal, &deferred) || deferred.Reason != RelayJobReconnecting {
						t.Errorf("sync during cleanup: %v pending=%v err=%v", refusal, pending, err)
					}
					second = push(ctx)
					if reads != 1 {
						t.Error("second push resolved source during cleanup")
					}
				}
				release()
				synctest.Wait()
				if len(first) != 0 {
					t.Error("first push returned before actor reaped completed write")
				}
				if reads != 1 {
					t.Error("second push resolved source before actor reap")
				}
				rotate("rotated")
				reap()
				checkResult(first, want)
				if second == nil {
					second = push(ctx)
				}
				process()
				reap()
				checkResult(second, nil)
				if reads != 2 || len(writes) != 2 || writes[1] != "rotated" {
					t.Errorf("reads=%d writes=%v", reads, writes)
				}
			})
		})
	}
}

func TestUnreachableActorGithubUpgradeAdmission(t *testing.T) {
	const marker = "MJ_TEST_GITHUB_UPGRADE_ADMISSION"
	if os.Getenv(marker) != "1" {
		smRunInIsolatedChild(t, marker, t.Name())
		return
	}
	synctest.Test(t, func(t *testing.T) {
		target := smTarget("unused-relay")
		commands, rx := async.NewMpsc[ActorCommand](1)
		_, retirement := async.NewWatch(false)
		_, recovery := async.NewWatch(target.WorkerRecovery)
		updates, _ := CoalescedUpdateChannel()
		view := async.NewWatchCell(client.ManagedSessionView{Error: viewUnreachable("worker stopped")})
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		actor := newSessionActor(ctx, target, NewActorCommandQueue(rx, target.SessionID), async.NewUnbounded[ReturnedConnection](), retirement, view, updates, recovery)
		defer actor.stopStorage()
		handle := ManagedSessionHandle{SessionID: target.SessionID, Commands: commands}
		var registry DeliveryRegistry
		path := filepath.Join(t.TempDir(), "token")
		if err := os.WriteFile(path, []byte("original"), 0600); err != nil {
			t.Fatal(err)
		}
		cleanup := make(chan struct{})
		release := sync.OnceFunc(func() { close(cleanup) })
		defer release()
		var writeCtx context.Context
		result := make(chan error, 1)
		push := func() {
			go func() {
				result <- registry.DeliverGithubToken(ctx, target.SessionID, func() (core.GithubConfig, error) {
					return core.GithubConfig{SessionTokenPath: &path}, nil
				}, func(ctx context.Context, token *string) error {
					return handle.SyncGithubToken(ctx, token, func(write context.Context, _ *core.ForegroundAdmission) error {
						writeCtx = write
						<-write.Done()
						<-cleanup
						return write.Err()
					})
				})
			}()
			synctest.Wait()
			command, ok, _ := rx.TryRecv()
			if !ok {
				t.Fatal("push did not acquire delivery turn and enqueue")
			}
			actor.handleCommand(command)
			synctest.Wait()
		}
		gate := core.UpgradeGate()
		gate.BeginDraining()
		push()
		if actor.rootWrite.task != nil || writeCtx != nil || len(result) != 1 || <-result == nil {
			t.Fatal("draining failed to refuse write before spawn")
		}
		// A second push can prove both reservations were released only after drain lapses.
		gate.ExpireDrainForTest()
		push()
		if writeCtx == nil || writeCtx.Err() != nil {
			t.Fatal("write did not start after drain")
		}
		checkBlocked := func(stage string) {
			labels := gate.ActiveLabels()
			if gate.TryClose() || len(labels) != 1 || labels[0] != "session GitHub token refresh" {
				t.Errorf("handoff must wait for session GitHub token refresh during %s, blockers %v", stage, labels)
			}
		}
		checkBlocked("write")
		cancel()
		synctest.Wait()
		if writeCtx.Err() != context.Canceled {
			t.Fatal("actor cancellation missed write")
		}
		checkBlocked("cleanup")
		release()
		synctest.Wait()
		if actor.rootWriteRunning() || !gate.TryClose() {
			t.Fatalf("handoff still blocked after cleanup: %v", gate.ActiveLabels())
		}
	})
}
