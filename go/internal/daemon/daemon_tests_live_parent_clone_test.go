// Port of the quiesced-clone tests of mj-daemon/src/daemon/tests.rs lines
// 11502-11585 and 11773-12016 (dmn-t): accepted_stop_observation_failure_stays_closing_until_recovery,
// legacy_archive_restore_preserves_a_clones_unpushed_work,
// sealed_suspend_retains_its_checkpoint_when_capture_contact_fails and
// legacy_archive_restore_preserves_a_published_clones_durable_review_refs.
// `repeated_error_close_preserves_error_and_resume_repairs` is in
// daemon_resume_test.go.

package daemon

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// liveTimeout is the bound `tokio::time::timeout` puts on a wait: the
// returned context ends the wait with an error that fails the test.
func liveTimeout(t *testing.T, duration time.Duration) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), duration)
	t.Cleanup(cancel)
	return ctx
}

// liveDurableSession is `read_durable_session_record(id).unwrap().unwrap()`.
func liveDurableSession(t *testing.T, id string) core.SessionRecord {
	t.Helper()
	record, err := store.ReadDurableSessionRecord(id)
	liveMust(t, err)
	if record == nil {
		t.Fatalf("session %s has no durable record", id)
	}
	return *record
}

// liveAcceptedSuspend is `wire::read::<AcceptedSuspend>(root, ACCEPTED)`.
func liveAcceptedSuspend(t *testing.T, root string) (core.AcceptedSuspend, bool) {
	t.Helper()
	accepted, present, err := core.WorkerSuspendRead[core.AcceptedSuspend](root, core.WorkerSuspendAccepted)
	liveMust(t, err)
	return accepted, present
}

func TestAcceptedStopObservationFailureStaysClosingUntilRecovery(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !inIsolatedLiveParentTest(t, "accepted_stop_observation_failure_stays_closing_until_recovery") {
		return
	}
	installIsolatedWriter(t)
	enableFencedWorkerFixture(t)
	clone := quiescedCloneWithAnUnpushedCommit(t)
	root := filepath.Join(clone.directory, core.LatchRelaySession)
	marker := filepath.Join(root, "started")
	fault := filepath.Join(root, "observation-fault")
	liveMust(t, os.WriteFile(fault, []byte("fail observation"), 0o666))
	proxy := controller.LatchRelayProxyCommand(clone.relayRoot)
	core.InstallFakeWorker(root, "hel",
		"case \"$1 $2\" in\n"+
			"'worker identity-alive') if [ -e '"+fault+"' ]; then exit 1; fi; echo dead;;\n"+
			"'worker liveness') if [ -e '"+marker+"' ]; then echo alive; else echo dead; fi;;\n"+
			"'worker run') touch '"+marker+"';;\n"+
			"'worker proxy') unset MJ_TEST_LATCH_CHECKPOINT_ONLY; "+proxy+";;\n"+
			"*) exit 1;;\nesac\n")
	session := liveDurableSession(t, core.LatchRelaySession)
	session.State = core.SessionStateRunning
	liveMust(t, store.SaveSession(&session))
	liveMust(t, clone.state.ReloadController(t.Context()))

	if err := clone.state.SuspendSession(liveTimeout(t, 60*time.Second), core.LatchRelaySession); err == nil {
		t.Fatal("the suspend succeeded while its stop could not be observed")
	}
	retained := liveDurableSession(t, core.LatchRelaySession)
	if retained.State != core.SessionStateClosing {
		t.Fatalf("state = %v, want Closing", retained.State)
	}
	generation, err := store.LoadSuspendGeneration(core.LatchRelaySession)
	liveMust(t, err)
	if generation != nil {
		t.Fatalf("suspend generation = %+v, want none", generation)
	}
	liveMust(t, os.Remove(fault))
	accepted, present := liveAcceptedSuspend(t, root)
	if !present {
		t.Fatal("the accepted suspend is gone")
	}
	operation := accepted.Operation()
	rollback := "retry rollback"
	liveMust(t, core.WorkerSuspendWrite(root, core.WorkerSuspendRestart, core.SuspendReceipt{
		Operation: operation,
		Error:     &rollback,
	}))
	if err := clone.state.SuspendSession(liveTimeout(t, 60*time.Second), core.LatchRelaySession); err == nil {
		t.Fatal("the suspend succeeded after a restart receipt reported its rollback")
	}
	restored := liveDurableSession(t, core.LatchRelaySession)
	if restored.State != core.SessionStateRunning {
		t.Fatalf("state = %v, want Running", restored.State)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("the worker was not started again: %v", err)
	}
	liveMust(t, clone.channels.Shutdown.Shutdown(t.Context()))
}

// Legacy archives preserve commits available only in the session clone.
func TestLegacyArchiveRestorePreservesAClonesUnpushedWork(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !inIsolatedLiveParentTest(t, "legacy_archive_restore_preserves_a_clones_unpushed_work") {
		return
	}
	installIsolatedWriter(t)
	clone := quiescedCloneWithAnUnpushedCommit(t)
	workspace := t.TempDir()
	restored := clone.restoreLegacyArchive(t, workspace)
	if head := store.TestGit(restored, []string{"rev-parse", "HEAD"}); head != clone.unpushedCommit {
		t.Fatalf("restored HEAD = %s, want %s", head, clone.unpushedCommit)
	}
	contents, err := os.ReadFile(filepath.Join(restored, "session.txt"))
	liveMust(t, err)
	if string(contents) != "work\n" {
		t.Fatalf("session.txt = %q, want %q", contents, "work\n")
	}
	liveMust(t, clone.channels.Shutdown.Shutdown(t.Context()))
}

func TestSealedSuspendRetainsItsCheckpointWhenCaptureContactFails(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !inIsolatedLiveParentTest(t, "sealed_suspend_retains_its_checkpoint_when_capture_contact_fails") {
		return
	}
	installIsolatedWriter(t)
	clone := quiescedCloneWithAnUnpushedCommit(t)
	handle, err := clone.channels.Control.Session(t.Context(), core.LatchRelaySession)
	liveMust(t, err)
	admission := store.SessionAdmission(core.LatchRelaySession)
	lease, err := handle.LeaseConnection(t.Context(), &admission)
	liveMust(t, err)
	barrier, err := core.NewCommandID("sealed-capture")
	liveMust(t, err)
	relay := lease.ConnectionMut()
	_, err = relay.Submit(t.Context(), barrier, core.RelayCommandBeginCheckpoint{Reason: nil, PreservesUncertainSteering: false})
	liveMust(t, err)
	readyContext := liveTimeout(t, 10*time.Second)
	var ready core.RelayCursor
	for {
		snapshot, err := relay.Sync(readyContext)
		liveMust(t, err)
		if cursor := snapshot.Operational.Get().CheckpointReady; cursor != nil {
			ready = *cursor
			break
		}
		select {
		case <-readyContext.Done():
			t.Fatalf("the checkpoint barrier never became ready: %v", readyContext.Err())
		case <-time.After(20 * time.Millisecond):
		}
	}
	checkpoint := controller.WriteCheckpointGateArchive(clone.directory, core.LatchRelaySession, ready.Ordinal)
	session := liveDurableSession(t, core.LatchRelaySession)
	installed := checkpoint
	session.Checkpoint = &installed
	liveMust(t, store.SaveCheckpointedSession(&session))
	closeID, err := core.NewCommandID("close")
	liveMust(t, err)
	_, err = relay.Submit(t.Context(), closeID, core.RelayCommandClose{BarrierCommandID: barrier, Expected: ready})
	liveMust(t, err)
	completeID, err := core.NewCommandID("checkpoint-complete")
	liveMust(t, err)
	_, err = relay.Submit(t.Context(), completeID, core.RelayCommandCompleteCheckpoint{BarrierCommandID: barrier})
	liveMust(t, err)
	lease.Release()
	if !relaySealed(t, clone.relayRoot) {
		t.Fatal("the close did not seal the relay")
	}

	root := filepath.Join(clone.directory, core.LatchRelaySession)
	accepted, present := liveAcceptedSuspend(t, root)
	if !present {
		t.Fatal("the accepted suspend is gone")
	}
	operation := accepted.Operation()
	fault := filepath.Join(root, "withhold-reattach")
	liveMust(t, os.WriteFile(fault, []byte("fail capture observation"), 0o666))
	_, err = clone.state.recoverSuspension(liveTimeout(t, 60*time.Second), core.LatchRelaySession, nil)
	if err == nil {
		t.Fatal("the recovery succeeded while the capture could not reach the relay")
	}
	if !strings.Contains(errorChainText(err), "transient capture contact failure") {
		t.Fatalf("error = %s", errorChainText(err))
	}
	retained := liveDurableSession(t, core.LatchRelaySession)
	if retained.State != core.SessionStateClosing {
		t.Fatalf("state = %v, want Closing", retained.State)
	}
	if !reflect.DeepEqual(retained.Checkpoint, &checkpoint) {
		t.Fatalf("checkpoint = %+v, want %+v", retained.Checkpoint, checkpoint)
	}
	public, hasPublic := retained.PublicError()
	if !hasPublic || !strings.Contains(public, "Try again to continue") {
		t.Fatalf("public error = %q (present %v), want a Try again instruction", public, hasPublic)
	}
	stillAccepted, present := liveAcceptedSuspend(t, root)
	if !present || stillAccepted.Operation() != operation {
		t.Fatalf("accepted suspend = %q (present %v), want %q", stillAccepted.Operation(), present, operation)
	}
	if _, restarted, err := core.WorkerSuspendRead[core.SuspendReceipt](root, core.WorkerSuspendRestart); err != nil || restarted {
		t.Fatalf("a restart receipt exists (%v, %v)", restarted, err)
	}
	if _, err := os.Stat(clone.checkout); err != nil {
		t.Fatalf("the checkout is gone: %v", err)
	}

	liveMust(t, os.Remove(fault))
	consent := core.SuspendConsent{}
	beforeClose := func() controller.BeforeClose {
		return func(context.Context) error {
			return errors.New("sealed Suspend replayed its close callback")
		}
	}
	// A known seal still requires an installed archive before Destroying.
	// Force that precondition failure, then restore metadata and finish the
	// same close without polling its callback.
	session.Checkpoint = nil
	liveMust(t, store.SaveCheckpointedSession(&session))
	loaded, err := controller.ControllerLoad()
	liveMust(t, err)
	previousLogger := slog.Default()
	logs := &lifecycleLogBuffer{}
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	defer slog.SetDefault(previousLogger)
	control := NewLifecycleControl()
	started, release := make(chan struct{}), make(chan struct{})
	watch, err := clone.state.startOrJoinLifecycleControlled(t.Context(), core.LatchRelaySession, lifecycleKindSuspend, nil, nil, &control,
		func(ctx context.Context, _ *RuntimeState, id string, _ LifecycleControl, admission core.SessionAdmission) (daemonLifecycleResult, error) {
			close(started)
			<-release
			_, err := loaded.RecoverInterruptedCloseManaged(ctx, &admission, id, core.ProcessExecutor{}, &clone.channels.Control, &consent, beforeClose(), controller.SuspendSettlementSuspend)
			return nil, err
		})
	liveMust(t, err)
	<-started
	if !control.RequestCancel("person") {
		t.Fatal("cancel refused")
	}
	close(release)
	_, err = runtimeStateWaitLifecycleResult(t.Context(), watch)
	if err == nil {
		t.Fatal("the recovery succeeded without a verified checkpoint")
	}
	if !strings.Contains(errorChainText(err), "sealed relay has no verified checkpoint") {
		t.Fatalf("error = %s", errorChainText(err))
	}
	var reason sessiontypes.LifecycleFailureReason
	hasReason := errors.As(err, &reason)
	if !hasReason || reason != sessiontypes.LifecycleFailureReasonSuspendPending {
		t.Fatalf("failure reason = %v (present %v), want SuspendPending", reason, hasReason)
	}
	if !strings.Contains(logs.String(), "level=WARN msg=\"lifecycle operation left a suspension pending\"") {
		t.Fatalf("missing unresolved cancellation warning: %s", logs.String())
	}
	_, err = loaded.RecordFailedClose(core.LatchRelaySession, core.SessionFailureClose, l10n.Msg("%s", "sealed cleanup pending"), &reason)
	liveMust(t, err)
	session = liveDurableSession(t, core.LatchRelaySession)
	if session.State != core.SessionStateClosing {
		t.Fatalf("state = %v, want Closing", session.State)
	}
	if _, err := os.Stat(clone.checkout); err != nil {
		t.Fatalf("the checkout is gone: %v", err)
	}
	installed = checkpoint
	session.Checkpoint = &installed
	liveMust(t, store.SaveCheckpointedSession(&session))
	loaded, err = controller.ControllerLoad()
	liveMust(t, err)
	_, err = loaded.RecoverInterruptedCloseManaged(t.Context(), &admission, core.LatchRelaySession, core.ProcessExecutor{},
		&clone.channels.Control, &consent, beforeClose(), controller.SuspendSettlementSuspend)
	liveMust(t, err)
	stopped := liveDurableSession(t, core.LatchRelaySession)
	if stopped.State != core.SessionStateStopped {
		t.Fatalf("state = %v, want Stopped", stopped.State)
	}
	if !reflect.DeepEqual(stopped.Checkpoint, &checkpoint) {
		t.Fatalf("checkpoint = %+v, want %+v", stopped.Checkpoint, checkpoint)
	}
	if _, err := os.Stat(clone.checkout); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the checkout survived the suspend: %v", err)
	}
	liveMust(t, clone.channels.Shutdown.Shutdown(t.Context()))
}

// Legacy archives restore durable review refs while omitting the obsolete
// review-baseline pin.
func TestLegacyArchiveRestorePreservesAPublishedClonesDurableReviewRefs(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !inIsolatedLiveParentTest(t, "legacy_archive_restore_preserves_a_published_clones_durable_review_refs") {
		return
	}
	installIsolatedWriter(t)
	clone := quiescedCloneWithAnUnpushedCommit(t)
	store.TestGit(clone.checkout, []string{"push", "origin", "HEAD:refs/heads/session"})
	tree := store.TestGit(clone.checkout, []string{"rev-parse", "HEAD^{tree}"})
	reviewed := "refs/mj/reviewed/" + tree
	store.TestGit(clone.checkout, []string{"update-ref", "refs/mj/review-baseline", tree})
	store.TestGit(clone.checkout, []string{"update-ref", reviewed, clone.unpushedCommit})

	workspace := t.TempDir()
	restored := clone.restoreLegacyArchive(t, workspace)
	if got := store.TestGit(restored, []string{"rev-parse", reviewed}); got != clone.unpushedCommit {
		t.Fatalf("%s = %s, want %s", reviewed, got, clone.unpushedCommit)
	}
	if baseline := store.TestGit(restored, []string{"for-each-ref", "refs/mj/review-baseline"}); baseline != "" {
		t.Fatalf("the obsolete review-baseline pin was restored: %q", baseline)
	}
	liveMust(t, clone.channels.Shutdown.Shutdown(t.Context()))
}

func TestOfflineOwnerSuspendAcceptance(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	workspace, err := store.CreateWorkspace("owner")
	liveMust(t, err)
	for _, tc := range []struct {
		name    string
		state   core.SessionState
		history bool
	}{
		{"lost origins", core.SessionStateLost, false},
		{"error history", core.SessionStateError, true},
		{"lost history", core.SessionStateLost, true},
		{"parked history", core.SessionStateParked, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id, err := core.NewCommandID("offline")
			liveMust(t, err)
			session := controller.ManagedCloneSession(controller.CommittedRepository(t), id)
			session.WorkspaceID = workspace.ID
			session.State = tc.state
			// A missing worker root prevents writing ACCEPTED but allows clearing it.
			session.Target = core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(t.TempDir(), id)}
			liveMust(t, store.SaveSession(&session))
			state := testRuntimeStateLoadingTheStore(t)
			accepted := false
			hook := func(context.Context) {
				accepted = true
				if !tc.history {
					origins, e := store.LoadClosingAcceptedOrigins(id)
					if e != nil || len(origins) == 0 {
						t.Errorf("origins at acceptance = %v, %v", origins, e)
					}
				}
			}
			suspendAfterAcceptanceTestHook.Store(&hook)
			defer suspendAfterAcceptanceTestHook.Store(nil)
			err = state.SuspendSessionWithConsent(t.Context(), id, core.SuspendConsent{HistoryOnly: tc.history})
			if err == nil || accepted != (tc.state != core.SessionStateParked) {
				t.Fatalf("accepted=%v, err=%v", accepted, err)
			}
			if got := liveDurableSession(t, id).State; got != tc.state {
				t.Fatalf("state=%v, want %v (%v)", got, tc.state, err)
			}
		})
	}
}

// A Suspend accepted from a Lost or Error session that stops before sealing the
// relay, then crashes and is recovered, ends in the state it started from. The
// recovery sees only the Closing row, and Running would erase a Lost session's
// confirmed-missing target.
func TestRecoveredSuspendOfALostOrErrorSessionRestoresItsState(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	workspace, err := store.CreateWorkspace("owner")
	liveMust(t, err)
	for _, tc := range []struct {
		name       string
		checkpoint bool
		want       core.SessionState
	}{
		{"lost", false, core.SessionStateLost},
		{"error", true, core.SessionStateError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id, err := core.NewCommandID("recovered-" + tc.name)
			liveMust(t, err)
			session := controller.ManagedCloneSession(controller.CommittedRepository(t), id)
			session.WorkspaceID = workspace.ID
			session.State = core.SessionStateRunning
			if !tc.checkpoint {
				session.Checkpoint = nil
			} else {
				session.Checkpoint = store.TestSession(id, "project").Checkpoint
			}
			session.Target = core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(t.TempDir(), id)}
			liveMust(t, store.SaveSession(&session))
			marked, found, err := store.MarkSessionTargetMissing(id, "managed container is missing", core.FormatChronoRFC3339(time.Now()))
			liveMust(t, err)
			if !found || marked != tc.want {
				t.Fatalf("marked missing = %v, %v; want %v", marked, found, tc.want)
			}
			// The accepted Suspend, then prepareCheckpointStop's Closing write.
			liveMust(t, store.SaveSuspensionIntent(&session, nil, &core.SuspendConsent{}))
			closing := liveDurableSession(t, id)
			closing.State = core.SessionStateClosing
			liveMust(t, store.SaveLifecycleSession(&closing))

			state := testRuntimeStateLoadingTheStore(t)
			if _, err := state.recoverSuspension(t.Context(), id, nil); err == nil {
				t.Fatal("the recovery succeeded without a worker")
			}
			got := liveDurableSession(t, id)
			if got.State != tc.want || got.PlacementLoss != core.SessionFailureTargetMissing {
				t.Fatalf("after the refused recovery: state %v, placement loss %q; want %v and target_missing",
					got.State, got.PlacementLoss, tc.want)
			}
		})
	}
}
