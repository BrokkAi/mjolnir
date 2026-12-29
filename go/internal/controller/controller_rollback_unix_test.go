//go:build unix

package controller

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/profilecatalog"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

func TestRecoverMoveCutFailure(t *testing.T) {
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	c, id, op := cleanMoveCaptureFixture(t)
	db, err := sql.Open("sqlite", store.DatabasePath())
	requireNoError(t, err)
	defer db.Close()
	_, err = db.Exec("CREATE TRIGGER refuse_cut BEFORE INSERT ON session_moves BEGIN SELECT RAISE(ABORT,'cut refused'); END")
	requireNoError(t, err)
	ctx := t.Context()
	m, err := sessionruntime.SpawnSessionManager(ctx)
	requireNoError(t, err)
	defer shutdownLatchSessionManager(ctx, t, m)
	a := store.SessionAdmission(id)
	_, err = store.RunAdmitted(ctx, &a, id, func(ctx context.Context) (struct{}, error) {
		return struct{}{}, c.recoverMoveFinalCapture(ctx, &a, id, &op, core.ProcessExecutor{}, &m.Control)
	})
	requireErrorContains(t, err, "cut refused")
	if op.RecoverySession != nil {
		t.Fatal("uncommitted source cut leaked into finalization")
	}
}

func TestRecoverMovePinnedRollback(t *testing.T) {
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	ctx := t.Context()
	id := "pinned-rollback"
	c, root := interruptedLocalSuspendFixture(t, t.TempDir(), id)
	checkout := t.TempDir()
	c.State.Sessions.GetMut(id).ProjectDirectory = &checkout
	PersistControllerFixture(&c)
	exec := core.ProcessExecutor{}
	attempt, err := originDeltaSuspendLoad(&c, id, exec)
	requireNoError(t, err)
	requireNoError(t, attempt.accept(exec, true, false))
	requireNoError(t, attempt.recordRestart(errors.New("first refusal"), exec))
	_, err = store.PublishGeneration(id, 1, 0, "one", store.MirrorManifestSHA256([]byte("{}")), false)
	requireNoError(t, err)
	requireNoError(t, store.RecordSuspendGeneration(id, 1, false))
	op := SourceRecoveryOperation(c.State.Sessions.Index(id))
	requireNoError(t, store.SaveMoveOperation(&op))
	m, err := sessionruntime.SpawnSessionManager(ctx)
	requireNoError(t, err)
	defer shutdownLatchSessionManager(ctx, t, m)
	a := store.SessionAdmission(id)
	recoverMove := func(e core.CommandExecutor) {
		t.Helper()
		out, err := c.RecoverMoveManagedControlled(ctx, &a, op, e, &m.Control, LifecycleWorker{})
		requireNoError(t, err)
		saved, err := store.LoadMoveOperation(id)
		requireNoError(t, err)
		op = *saved
		t.Log(out.Outcome, op.Phase)
	}
	pending := func() {
		t.Helper()
		generation, err := store.LoadSuspendGeneration(id)
		requireNoError(t, err)
		if generation == nil || op.Phase != core.MovePhaseCapturing || op.Error == nil || *op.Error != "first refusal" || op.RecoverySession != nil {
			t.Fatalf("lost pinned rollback: generation %v, phase %v, error %v", generation, op.Phase, op.Error)
		}
	}
	recoverMove(&moveHandoffExecutor{at: "settle stopped worker"})
	pending()
	accepted := filepath.Join(root, core.WorkerSuspendAccepted)
	requireNoError(t, os.Rename(accepted, accepted+".saved"))
	requireNoError(t, os.Mkdir(accepted, 0700))
	recoverMove(exec)
	pending()
	requireNoError(t, os.Remove(accepted))
	requireNoError(t, os.Rename(accepted+".saved", accepted))
	recoverMove(exec)
	lifecycleCRequireDurableState(t, id, core.SessionStateParked, "")
	if op.IsActive() || op.DestinationTarget != nil || op.HoldsSourceEnvironment() {
		t.Fatal("Move did not release its source")
	}
	lifecycleCRequireAbsent(t, filepath.Join(root, core.WorkerSuspendRestart), "legacy restart")
}

func TestSuspendRecoveryRollback(t *testing.T) {
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	for _, parked := range []bool{true, false} {
		for _, pin := range []bool{true, false} {
			id := fmt.Sprintf("rollback-%t-%t", parked, pin)
			c, root := interruptedLocalSuspendFixture(t, t.TempDir(), id)
			checkout := t.TempDir()
			c.State.Sessions.GetMut(id).ProjectDirectory = &checkout
			PersistControllerFixture(&c)
			exec := core.ProcessExecutor{}
			attempt, err := originDeltaSuspendLoad(&c, id, exec)
			requireNoError(t, err)
			requireNoError(t, attempt.accept(exec, parked, true))
			if pin {
				_, err = store.PublishGeneration(id, 1, 0, "one", store.MirrorManifestSHA256([]byte("{}")), false)
				requireNoError(t, err)
				requireNoError(t, store.RecordSuspendGeneration(id, 1, false))
			}
			a := store.SessionAdmission(id)
			previous := *c.State.Sessions.Index(id)
			for _, msg := range []string{"first refusal", "other refusal"} {
				attempt, err = originDeltaSuspendLoad(&c, id, exec)
				requireNoError(t, err)
				_, err = store.RunAdmitted(t.Context(), &a, id, func(ctx context.Context) (struct{}, error) {
					return struct{}{}, c.restartAfterRefusedOriginDelta(ctx, &a, id, &moveHandoffExecutor{armed: true}, &suspendCapture{}, &attempt, &previous, errors.New(msg))
				})
				if err == nil {
					t.Fatal("handoff unexpectedly settled")
				}
			}
			lifecycleCRequireAbsent(t, filepath.Join(root, core.WorkerSuspendRestart), "new restart record")
			attempt, err = originDeltaSuspendLoad(&c, id, exec)
			requireNoError(t, err)
			requireNoError(t, attempt.loadClosingCancellation())
			if attempt.restart == nil || *attempt.restart != "first refusal" {
				t.Fatalf("%s lost first veto", id)
			}
		}
	}
}

// A pre-250 controller wrote the refusal to the target and the user's
// cancellation to SQLite without a reason. Promotion keeps the refusal.
func TestSuspendRecoveryLegacyRefusalWithCancel(t *testing.T) {
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	id := "legacy-refusal-cancel"
	c, _ := interruptedLocalSuspendFixture(t, t.TempDir(), id)
	checkout := t.TempDir()
	c.State.Sessions.GetMut(id).ProjectDirectory = &checkout
	PersistControllerFixture(&c)
	exec := core.ProcessExecutor{}
	attempt, err := originDeltaSuspendLoad(&c, id, exec)
	requireNoError(t, err)
	requireNoError(t, attempt.accept(exec, true, true))
	requireNoError(t, attempt.recordRestart(errors.New("first refusal"), exec))
	requireNoError(t, store.RecordClosingCancelRequested(c.State.Sessions.Index(id)))
	attempt, err = originDeltaSuspendLoad(&c, id, exec)
	requireNoError(t, err)
	requireNoError(t, attempt.loadClosingCancellation())
	requireNoError(t, attempt.promoteRestart())
	cancelled, reason, err := store.LoadClosingRollback(id)
	requireNoError(t, err)
	if !cancelled || reason != "first refusal" {
		t.Fatalf("stored rollback = %v %q, want the legacy refusal", cancelled, reason)
	}
}

// An acceptance can outlive a failed cleanup. A new stop that has not
// reached Closing cannot owe a rollback merely because the file exists.
func TestSuspendRecoveryBeforeClosing(t *testing.T) {
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	checkout := CommittedRepository(t)
	for _, id := range []string{"parked-cancel", "parked-preflight", "running-preflight"} {
		c, root := interruptedLocalSuspendFixture(t, t.TempDir(), id)
		session := c.State.Sessions.GetMut(id)
		parked := id != "running-preflight"
		session.State = core.SessionStateRunning
		if parked {
			session.State = core.SessionStateParked
		}
		previous := session.State
		session.ProjectDirectory = &checkout
		PersistControllerFixture(&c)
		attempt, err := originDeltaSuspendLoad(&c, id, core.ProcessExecutor{})
		requireNoError(t, err)
		requireNoError(t, attempt.accept(core.ProcessExecutor{}, parked, false))
		var cancelled atomic.Bool
		want := errHistoryOnlyOrigin
		if id == "parked-cancel" {
			cancelled.Store(true)
			want = core.ErrOperationCancelled
		}
		a := store.SessionAdmission(id)
		_, err = c.suspendSessionControlledWithManager(t.Context(), &a, id,
			core.NewCancellableProcessExecutor(&cancelled), nil, nil, SourceTargetDispositionDestroy,
			&core.SuspendConsent{HistoryOnly: true}, nil, nil, nil, SuspendSettlementTemporaryStop, CheckpointRetryAfterRepair)
		if !errors.Is(err, want) || strings.Contains(err.Error(), "no longer owns") {
			t.Errorf("%s lost original refusal: %v", id, err)
		}
		lifecycleCRequireDurableState(t, id, previous, "")
		if teExists(filepath.Join(root, core.WorkerSuspendAccepted)) {
			t.Errorf("%s left the stale acceptance", id)
		}
	}
}

func TestRecoverMoveParkedBeforeClosing(t *testing.T) {
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	ctx := t.Context()
	checkout := CommittedRepository(t)
	for _, stale := range []bool{true, false} {
		id := fmt.Sprintf("parked-move-%t", stale)
		c, root := interruptedLocalSuspendFixture(t, t.TempDir(), id)
		session := c.State.Sessions.GetMut(id)
		session.State = core.SessionStateParked
		session.ProjectDirectory = &checkout
		PersistControllerFixture(&c)
		op := SourceRecoveryOperation(session)
		op.OperationID = id
		requireNoError(t, store.SaveMoveOperation(&op))
		attempt, err := originDeltaSuspendLoad(&c, id, core.ProcessExecutor{})
		requireNoError(t, err)
		// A failed cleanup before an idle park can leave a running acceptance.
		requireNoError(t, attempt.accept(core.ProcessExecutor{}, !stale, false))
		if stale {
			exec := core.ProcessExecutor{}
			for name, record := range map[string]any{
				core.WorkerSuspendRequest:  core.SuspendRequest{Operation: attempt.operation, Checkout: attempt.checkout, ChildSessions: attempt.childSessions},
				core.WorkerSuspendReceipt:  core.SuspendReceipt{Operation: attempt.operation},
				core.WorkerSuspendProgress: core.SuspendProgress{Operation: attempt.operation},
			} {
				requireNoError(t, writeWire(&attempt.backend, id, root, name, record, exec))
			}
			requireNoError(t, attempt.recordRestart(errors.New("old refusal"), exec))
		}
		a := store.SessionAdmission(id)
		_, err = c.suspendSessionControlledWithManager(ctx, &a, id,
			&moveHandoffExecutor{at: "persist source stop", next: true}, nil, &moveSourceCapture{operation: &op},
			SourceTargetDispositionRetainForInPlaceSwap, &core.SuspendConsent{HistoryOnly: true}, nil, nil, nil,
			SuspendSettlementTemporaryStop, CheckpointRetryAfterRepair)
		if !errors.Is(err, errHistoryOnlyOrigin) {
			t.Fatalf("expected preflight refusal: %v", err)
		}
		stored, err := store.LoadMoveOperation(id)
		requireNoError(t, err)
		if stale {
			lifecycleCRequireDurableState(t, id, core.SessionStateParked, "a stale live identity is not a parked stop")
			for _, name := range allSuspendWireFiles {
				lifecycleCRequireAbsent(t, filepath.Join(root, name), "stale "+name)
			}
			cancelled, reason, err := store.LoadClosingRollback(id)
			requireNoError(t, err)
			if cancelled || reason != "" || stored.Error != nil {
				t.Fatalf("unexpected rollback %v %q or Move error %v", cancelled, reason, stored.Error)
			}
			continue
		}
		lifecycleCRequireDurableState(t, id, core.SessionStateClosing, "")
		if stored.Error == nil {
			t.Fatal("parked refusal missing")
		}
		m, err := sessionruntime.SpawnSessionManager(ctx)
		requireNoError(t, err)
		defer shutdownLatchSessionManager(ctx, t, m)
		out, err := c.RecoverMoveManagedControlled(ctx, &a, *stored, core.ProcessExecutor{}, &m.Control, LifecycleWorker{})
		requireNoError(t, err)
		lifecycleCRequireDurableState(t, id, core.SessionStateParked, out.Outcome)
		lifecycleCRequireAbsent(t, filepath.Join(root, core.WorkerSuspendAccepted), "accepted parked stop")
	}
}

type refusedMoveStopExecutor struct {
	noticeRecorder
	at            string
	held, refused bool
	t             *testing.T
}

func (e *refusedMoveStopExecutor) Execute(cmd *core.CommandSpec) (core.CommandOutput, error) {
	if slices.Contains(cmd.Args, "--show-toplevel") {
		return core.CommandOutput{}, errors.New("keep directory refused")
	}
	return e.ProcessExecutor.Execute(cmd)
}

func (e *refusedMoveStopExecutor) HoldsUpgradeAdmission() bool { return e.held }

func (e *refusedMoveStopExecutor) BeginResumableWork() error {
	if e.refused {
		e.t.Fatal("continued work after refused readmission")
	}
	e.held = false
	return nil
}

func (e *refusedMoveStopExecutor) EndResumableWork(label string) error {
	if label == e.at {
		e.refused = true
		return errors.New("lifecycle entry changed")
	}
	e.held = true
	return nil
}

func TestRefusedMoveStopWaitKeepsLostAdmission(t *testing.T) {
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	for _, tc := range []struct{ kind, at string }{
		{"managed", "record suspend quiescence outcome"},
		{"parked-managed", "settle stopped worker"},
		{"parked-attached", "clear suspend records"},
	} {
		t.Run(tc.at, func(t *testing.T) {
			ctl, _, op, _, _ := missingMoveSourceFixture(t, tc.kind)
			executor := &refusedMoveStopExecutor{t: t, held: true, at: tc.at}
			id := op.Selection.SessionID
			a := store.SessionAdmission(id)
			if tc.kind == "parked-attached" {
				previous := *ctl.State.Sessions.Index(id)
				restarted, err := store.RunAdmitted(t.Context(), &a, id, func(ctx context.Context) (bool, error) {
					return ctl.restartRetainedMoveSource(ctx, &a, &op, &previous, executor)
				})
				if restarted || err == nil {
					t.Errorf("Move allowed to continue: restarted=%v err=%v", restarted, err)
				}
			} else {
				_, failure := ctl.suspendSessionControlledWithManager(t.Context(), &a, id, executor, nil, &moveSourceCapture{operation: &op},
					SourceTargetDispositionRetainForInPlaceSwap, &op.Consent, nil, nil, nil,
					SuspendSettlementTemporaryStop, CheckpointRetryAfterRepair)

				if failure == nil || !strings.Contains(failure.Error(), "keep directory refused") {
					t.Errorf("lost preflight refusal: %v", failure)
				}
			}
			if !executor.refused || executor.held {
				t.Fatal("did not lose admission")
			}
			before, err := store.LoadMoveOperation(id)
			requireNoError(t, err)
			session, err := store.LoadSessionRecord(id)
			requireNoError(t, err)
			out, err := ctl.FinishMoveResult(&op, async.Result[struct{}]{Err: errors.New("keep directory refused")}, executor)
			requireNoError(t, err)
			saved, err := store.LoadMoveOperation(id)
			requireNoError(t, err)
			after, err := store.LoadSessionRecord(id)
			requireNoError(t, err)
			if out.Outcome != "interrupted" || !reflect.DeepEqual(before, saved) || !reflect.DeepEqual(session, after) {
				t.Fatalf("lost admission settled Move: %s, %v, %v", out.Outcome, saved.Phase, after.State)
			}
			if tc.kind != "parked-attached" && (saved.Error == nil || !strings.Contains(*saved.Error, "keep directory refused")) {
				t.Fatal("missing preflight rollback reason")
			}
		})
	}
}

func TestRecoverMovePinnedMissingCheckout(t *testing.T) {
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	ctx := t.Context()
	manager, err := sessionruntime.SpawnSessionManager(ctx)
	requireNoError(t, err)
	defer shutdownLatchSessionManager(ctx, t, manager)
	for _, kind := range []string{"deleted", "live", "snapshot", "cancel"} {
		t.Run(kind, func(t *testing.T) {
			c, root, op, path, advice := missingMoveSourceFixture(t, kind)
			id := op.Selection.SessionID
			op.Error = ctlStr("first refusal")
			switch kind {
			case "live":
				core.InstallScriptOnlyFake(root, "hel", teRestartScript("echo alive", "exit 1", "exit 1"))
				requireNoError(t, os.WriteFile(filepath.Join(root, "launch.json"), teLaunchJSON(t, id), 0600))
			case "snapshot":
				op.SourceSnapshot = &core.MoveSourceSnapshot{ArchivePath: filepath.Join(root, "source.tar"), Sha256: strings.Repeat("c", 64)}
			case "cancel":
				op.CancellationRequested = true
			}
			_, err := store.PublishTestGeneration(id, 1, 0, "first", "{}", false)
			requireNoError(t, err)
			requireNoError(t, store.RecordSuspendGeneration(id, 1, false))
			requireNoError(t, store.SaveMoveOperation(&op))
			exec := &noticeRecorder{}
			out, saved, session, _ := recoverMissingMoveSource(t, &c, manager, op, exec, exec)
			generation, err := store.LoadSuspendGeneration(id)
			requireNoError(t, err)
			if kind == "live" || kind == "snapshot" {
				if generation == nil || (kind == "live" && saved.Phase != core.MovePhaseCapturing) || session.State != core.SessionStateClosing || !reflect.DeepEqual(saved.SourceSnapshot, op.SourceSnapshot) {
					t.Fatalf("lost protected source: %s %v %v", out.Outcome, saved.Phase, session.State)
				}
				return
			}
			if kind == "cancel" {
				if saved.Phase != core.MovePhaseCancelled || session.State != core.SessionStateError || saved.Refusal == nil || !saved.Refusal.IsRecovery {
					t.Fatalf("cancel left Move %v, session %v, refusal %v", saved.Phase, session.State, saved.Refusal)
				}
			} else {
				requireMissingMoveSourceSettled(t, 1, &saved, session, path, advice)
			}
			if generation != nil {
				t.Fatal("suspend generation still pinned")
			}
			for _, name := range []string{core.WorkerSuspendAccepted, core.WorkerSuspendRequest} {
				lifecycleCRequireAbsent(t, filepath.Join(root, name), name)
			}
			_, err = c.PrepareMoveSessionControlled(ctx, profilecatalog.NewProfileCatalog(ctx), op.Selection, exec, nil, nil)
			if err != nil && strings.Contains(alternateErrorText(err), "still being reconciled") {
				t.Fatal(err)
			}
		})
	}
}

func TestLiveStopRollback(t *testing.T) {
	const child = "MJ_TEST_LIVE_STOP_ROLLBACK"
	mode := os.Getenv(child)
	if mode == "" {
		name := targets.TestName(lifecycleTestsModule, t.Name())
		for _, mode := range []string{"suspend-idle", "move-idle", "suspend-interrupt", "move-interrupt", "suspend-interrupt-error", "suspend-interrupt-lost"} {
			t.Run(mode, func(t *testing.T) {
				hook := filepath.Join(t.TempDir(), "hook")
				requireNoError(t, os.WriteFile(hook+".release", nil, 0o600))
				runIsolatedChild(t, targets.NewIsolatedTest(name).
					Env(child, mode).
					Env(core.LatchRelayMaxProtocol, fmt.Sprint(core.RelayProtocolVersion)).
					Env("MJ_INSTANCE", "live-stop-rollback").
					Env("MJ_TEST_CUT_QUIESCE_HOOK", hook).
					Env("MJ_TEST_CUT_QUIESCE_MODE", "invalid").
					IsolatedStore(t.TempDir()))
			})
		}
		return
	}
	c, ch, _ := liveStopFixture(t)
	ctx := t.Context()
	const id = core.LatchRelaySession
	root := c.State.Sessions.Index(id).Target.(core.TargetLocatorLocalBare).WorkerRoot
	a := store.SessionAdmission(id)
	db, err := sql.Open("sqlite", store.DatabasePath())
	requireNoError(t, err)
	defer db.Close()
	_, err = db.Exec("CREATE TRIGGER refuse_restore BEFORE UPDATE ON sessions WHEN OLD.state='closing' AND NEW.state IN ('running','error','lost') BEGIN SELECT RAISE(ABORT,'restore refused'); END")
	requireNoError(t, err)
	moving := strings.HasPrefix(mode, "move")
	idle := strings.HasSuffix(mode, "idle")
	exec := NewRecordingProcessExecutor(WorkerCheckpoint{})
	consent := &core.SuspendConsent{Interrupt: !idle}
	// A session in Error or Lost that still has a live harness: the Suspend
	// is accepted from that state, and the rollback of its refused stop sees
	// the harness and must run the session again, whatever the close's source.
	var failed core.SessionState
	switch mode {
	case "suspend-interrupt-error":
		failed = core.SessionStateError
	case "suspend-interrupt-lost":
		failed = core.SessionStateLost
	}
	if failed != "" {
		record := c.State.Sessions.IndexMut(id)
		record.State = failed
		record.SetLastFailure(core.SessionFailureDestruction, "destroy failed")
		requireNoError(t, store.SaveLifecycleSession(record))
		requireNoError(t, store.SaveSuspensionIntent(record, nil, consent))
	}
	if moving {
		op := SourceRecoveryOperation(c.State.Sessions.Index(id))
		op.AcknowledgeInterruption = !idle
		requireNoError(t, store.SaveMoveOperation(&op))
		err = c.ExecuteMove(ctx, &a, &op, nil, exec, &ch.Control, MoveSourceRelay{}, LifecycleWorker{})
	} else {
		var held *SuspendRelayReservation
		if idle {
			r, e := ReserveSuspendIdle(ctx, &a, &ch.Control, id, false)
			requireNoError(t, e)
			held = &r
		}
		_, err = c.SuspendSessionManagedControlledReserved(ctx, &a, id, exec, &ch.Control, consent, nil, SuspendSettlementSuspend, CheckpointRetryAfterRepair, held)
	}
	requireErrorContains(t, err, "restore refused")
	if CheckpointWasDeferred(err) != idle {
		t.Fatal(err)
	}
	*c.State.Sessions.IndexMut(id) = *lifecycleCRequireDurableState(t, id, core.SessionStateClosing, "")
	lifecycleCRequireAbsent(t, filepath.Join(root, core.WorkerSuspendRestart), "restart file")
	lifecycleCRequireAbsent(t, filepath.Join(root, "restarted"), "relaunch")
	requested := filepath.Join(root, "quiesced")
	want := "injected quiescence refusal"
	if idle {
		requested = os.Getenv("MJ_TEST_CUT_QUIESCE_HOOK") + ".requested"
		deferred := CheckpointDeferredHarnessBusy()
		want = deferred.Error()
	}
	requireNoError(t, os.Remove(requested))
	op, e := store.LoadMoveOperation(id)
	requireNoError(t, e)
	if moving {
		if op == nil || op.Error == nil || *op.Error != want {
			t.Fatalf("lost Move veto %q for %v", want, err)
		}
	} else {
		cancel, reason, e := store.LoadClosingRollback(id)
		requireNoError(t, e)
		if !cancel || reason != want {
			t.Fatalf("got veto %q, want %q for %v", reason, want, err)
		}
	}
	_, e = db.Exec("DROP TRIGGER refuse_restore")
	requireNoError(t, e)
	if moving {
		_, e = c.RecoverMoveManagedControlled(ctx, &a, *op, exec, &ch.Control, LifecycleWorker{})
		requireNoError(t, e)
		op, e = store.LoadMoveOperation(id)
		requireNoError(t, e)
		if op.IsActive() || op.Error == nil || !strings.Contains(*op.Error, want) {
			t.Fatalf("Move resumed: %+v", op)
		}
	} else {
		_, e = c.RecoverInterruptedCloseManaged(ctx, &a, id, exec, &ch.Control, consent, func(context.Context) error { return nil }, SuspendSettlementSuspend)
		requireErrorContains(t, e, want)
	}
	lifecycleCRequireAbsent(t, requested, "second stop")
	lifecycleCRequireAbsent(t, filepath.Join(root, "restarted"), "relaunch")
	if after := lifecycleCRequireDurableState(t, id, core.SessionStateRunning, ""); failed != "" && after.LastError != nil {
		t.Fatalf("the running session still shows the failure it left: %q", *after.LastError)
	}
}
