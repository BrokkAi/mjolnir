// Tests of mj-session-runtime/src/session_manager/tests.rs that exercise
// recovery.rs against a session record in an isolated store: each runs in a
// child of the test binary with its own data directory.

//go:build unix

package sessionruntime

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

// The producing side of the same contract: a proxy that dies without
// serving the handshake must ask for a worker restart, whatever its
// failure happens to read like.
func TestAProxyThatDiesBeforeHelloRequestsAWorkerRestart(t *testing.T) {
	if !isolatedProjectionChild(t, "MJ_TEST_A_PROXY_THAT_DIES_BEFORE_HELLO_REQUESTS_A_WORKER_RESTART") {
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	dead := smTarget("sh")
	dead.Spec = core.NewCommandSpec("sh", []string{"-c", "exit 1"}).WithPurpose("dead relay proxy fixture")

	_, err := ConnectStandaloneSession(context.Background(), &dead)
	if err == nil {
		t.Fatal("a proxy that exits cannot serve a session")
	}

	if !WorkerConnectNeedsRestart(err) {
		t.Fatalf("%v does not request a restart", err)
	}
	if !WorkerConnectAllowsLiveRestart(err) {
		t.Fatalf("%v does not allow a live restart", err)
	}
}

// A lease answer crosses a channel. Formatting the failure into a string
// there would strip the cause and silently cost the checkpoint path its
// restart decision, so prove the typed cause survives the handoff.
func TestAFailedLeaseKeepsTheCauseThatDecidesAWorkerRestart(t *testing.T) {
	if !isolatedProjectionChild(t, "MJ_TEST_A_FAILED_LEASE_KEEPS_THE_CAUSE_THAT_DECIDES_A_WORKER_RESTART") {
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	dead := smTarget("sh")
	dead.Spec = core.NewCommandSpec("sh", []string{"-c", "exit 1"}).WithPurpose("dead relay proxy fixture")
	actor := smStartActor(t, dead)

	reply, response := async.NewOneshot[async.Result[*ManagedSessionLease]]()
	if err := actor.commands.Send(context.Background(), ActorCommandLease{
		Returns:   actor.releases,
		Admission: store.RelayAdmission(core.LeasedRelaySession),
		Reply:     reply,
		Mode:      LeaseModeNormal{},
	}); err != nil {
		t.Fatal(err)
	}
	answer, err := response.Recv(context.Background())
	if err != nil {
		t.Fatalf("the actor did not answer the lease request: %v", err)
	}
	if answer.Err == nil {
		t.Fatal("a dead proxy cannot be leased")
	}

	if !WorkerConnectNeedsRestart(answer.Err) {
		t.Fatalf("%v does not request a restart", answer.Err)
	}
}

// Hard-won: 58e37a647: A disconnected session with a marked exit kept polling.
func TestRecoveryStopsAtAMarkedHarnessStartupFailure(t *testing.T) {
	if !isolatedProjectionChild(t, "MJ_STARTUP_FAILURE_RECOVERY_CHILD") {
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	RegisterLeasedRelaySession()
	id := core.LeasedRelaySession
	record, err := store.ReadDurableSessionRecord(id)
	if err != nil || record == nil {
		t.Fatalf("read the registered session: %v, %v", record, err)
	}
	record.Target = smRecoverySourceTarget()

	directory := t.TempDir()
	workerRoot := filepath.Join(directory, "worker root")
	backend := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: workerRoot}
	exitRecord := workerstaging.WorkerExitRecordReadOf(backend, workerRoot, core.WorkerRootLayouts(true))
	executor := core.ProcessExecutor{}
	absent, err := exitRecord.Read(executor)
	if err != nil {
		t.Fatal(err)
	}
	if absentRecord, err := workerstaging.ReadWorkerExitRecord(absent); err != nil || absentRecord != nil {
		t.Fatalf("an absent exit record read as %+v, %v", absentRecord, err)
	}
	if err := os.Mkdir(workerRoot, 0o755); err != nil {
		t.Fatal(err)
	}

	restarted := filepath.Join(directory, "worker-restarted")
	cause := "ACP runtime failed: fixture transient load failure"
	target := smMissingWorkspaceTarget(t, "", restarted)
	plan := *target.WorkerRecovery
	plan.Workspace = nil
	// The exit and launch records belong to the same fenced worker root.
	exitPath := filepath.Join(plan.LaunchRoot, core.FencedWorkerExitFile)
	exitRecord = workerstaging.WorkerExitRecordReadOf(&plan.LaunchLocator, plan.LaunchRoot, core.WorkerRootLayouts(true))
	if err := os.WriteFile(filepath.Join(plan.LaunchRoot, core.WorkerLaunchStateFile), []byte(`{"revision":1,"operation_id":"old","state":"accepted"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	plan.ExitRecord = &exitRecord
	plan.LivenessProbe = smControlPlan(core.NewCommandSpec("printf", []string{"dead"}))
	record.Target = plan.SourceTarget

	recoverControlled := func() (WorkerRecoveryOutcome, error) {
		return RecoverWorkerControlled(context.Background(), plan, false, &id, executor)
	}
	for _, state := range []core.SessionState{core.SessionStateRunning, core.SessionStateDisconnected} {
		record.State = state
		if err := store.SaveSession(record); err != nil {
			t.Fatal(err)
		}

		if err := os.Mkdir(exitPath, 0o755); err != nil {
			t.Fatal(err)
		}
		if _, err := recoverControlled(); err == nil {
			t.Fatal("a failed read must defer recovery")
		}
		if err := os.Remove(exitPath); err != nil {
			t.Fatal(err)
		}
		mustNotExist(t, restarted, "a failed read restarted the worker")

		// An interrupted write cannot repair itself, and a legacy record
		// with the same cause supplies no typed startup marker.
		legacy, err := json.Marshal(map[string]string{"reason": cause})
		if err != nil {
			t.Fatal(err)
		}
		for _, content := range []string{`{"reason":"interrupted`, string(legacy)} {
			if err := os.WriteFile(exitPath, []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
			outcome, err := recoverControlled()
			if err != nil {
				t.Fatal(err)
			}
			if outcome.Kind != WorkerRecoveryOutcomeKindRestartedDead {
				t.Fatalf("outcome = %+v", outcome)
			}
			if intent, err := store.LoadWorkerRestart(id); err != nil || intent == nil {
				t.Fatalf("no restart intent was recorded: %v, %v", intent, err)
			}
			smEventually(t, 5*time.Second, "fenced worker did not start", func() bool { _, err := os.Stat(restarted); return err == nil })
			if err := os.Remove(restarted); err != nil {
				t.Fatal(err)
			}
		}

		intent, err := store.LoadWorkerRestart(id)
		if err != nil || intent == nil {
			t.Fatalf("missing launch intent: %v", err)
		}
		marked, err := json.Marshal(map[string]any{
			"launch_id":               intent.OperationID,
			"reason":                  "worker exited",
			"harness_startup_failure": map[string]string{"message": cause},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(exitPath, marked, 0o644); err != nil {
			t.Fatal(err)
		}
		outcome, err := recoverControlled()
		if err != nil {
			t.Fatal(err)
		}
		if outcome.Kind != WorkerRecoveryOutcomeKindHarnessStartupFailed {
			t.Fatalf("outcome = %+v", outcome)
		}
		mustNotExist(t, restarted, "a marked startup failure restarted the worker")
		failed, err := store.ReadDurableSessionRecord(id)
		if err != nil || failed == nil {
			t.Fatalf("read the failed session: %v, %v", failed, err)
		}
		if failed.State != core.SessionStateError {
			t.Fatalf("state = %s", failed.State)
		}
		if failed.LastError == nil || *failed.LastError != cause {
			t.Fatalf("last error = %v", failed.LastError)
		}
		if SessionTargetIsPollable(failed) {
			t.Fatal("a failed session is still pollable")
		}
		if intent, err := store.LoadWorkerRestart(id); err != nil || intent != nil {
			t.Fatalf("a restart intent survived the failure: %v, %v", intent, err)
		}
		outcome, err = recoverControlled()
		if err != nil {
			t.Fatal(err)
		}
		if outcome.Kind != WorkerRecoveryOutcomeKindSuppressed {
			t.Fatalf("outcome = %+v", outcome)
		}
		mustNotExist(t, restarted, "a suppressed recovery restarted the worker")
		if err := os.Remove(exitPath); err != nil {
			t.Fatal(err)
		}
	}
}

func probeAndRestartPlan() sessiontypes.WorkerRecoveryPlan {
	return sessiontypes.WorkerRecoveryPlan{
		SourceTarget:  smRecoverySourceTarget(),
		LivenessProbe: smControlPlan(core.NewCommandSpec("probe", nil)),
		Restart:       recoveryRestartPlan("restart", core.NewCommandSpec("restart", nil)),
	}
}

func TestStaleRecoveryChecksDurableStateUnderTargetOwnership(t *testing.T) {
	if !isolatedProjectionChild(t, "MJ_STALE_RECOVERY_TEST_CHILD") {
		return
	}
	ctx := context.Background()
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	RegisterLeasedRelaySession()
	state, err := store.LoadState()
	if err != nil {
		t.Fatal(err)
	}
	stored := state.Sessions.GetShared(core.LeasedRelaySession)
	if stored == nil {
		t.Fatal("the leased relay session is not registered")
	}
	record := *stored
	record.Target = smRecoverySourceTarget()
	plan := probeAndRestartPlan()
	root := smRecoverySourceTarget().(core.TargetLocatorLocalBare).WorkerRoot
	plan.LaunchRoot = root
	plan.LaunchLocator = core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: root}
	plan.LaunchRefresh = &sessiontypes.WorkerLaunchRefreshPlan{Settings: []byte("{}")}
	executor := newFencedRestartExecutor(false)
	expect := func(sessionID string, kind WorkerRecoveryOutcomeKind) {
		t.Helper()
		outcome, err := RecoverWorkerControlled(ctx, plan, true, &sessionID, executor)
		if err != nil {
			t.Fatal(err)
		}
		if outcome.Kind != kind {
			t.Fatalf("outcome = %+v, want kind %d", outcome, kind)
		}
	}
	save := func(session *core.SessionRecord) {
		t.Helper()
		if err := store.SaveSession(session); err != nil {
			t.Fatal(err)
		}
	}
	for _, sessionState := range []core.SessionState{
		core.SessionStateDestroying,
		core.SessionStateStopped,
		// A parked sub-agent's worker was stopped on purpose; recovery must
		// not start it again.
		core.SessionStateParked,
		core.SessionStateLost,
		core.SessionStateError,
		core.SessionStateProvisioning,
		core.SessionStateDestroyedWithDataLoss,
	} {
		record.State = sessionState
		cleanup := "cleanup is safely retryable"
		record.LastError = &cleanup
		save(&record)
		expect(record.ID, WorkerRecoveryOutcomeKindSuppressed)
	}
	record.State = core.SessionStateRunning
	for _, target := range []core.TargetLocator{
		nil,
		core.TargetLocatorLocalBare{WorkerRoot: core.LocalPathFixture(filepath.Join("/replacement-worker", core.LeasedRelaySession))},
	} {
		record.Target = target
		save(&record)
		expect(record.ID, WorkerRecoveryOutcomeKindSuppressed)
	}
	expect("removed-session", WorkerRecoveryOutcomeKindSuppressed)
	if commands := executor.commands; len(commands) != 0 {
		t.Fatalf("commands ran: %v", commands)
	}

	record.Target = smRecoverySourceTarget()
	for _, sessionState := range []core.SessionState{
		core.SessionStateRunning,
		core.SessionStateDisconnected,
		core.SessionStateCheckpointing,
		core.SessionStateClosing,
	} {
		record.State = sessionState
		save(&record)
		executor = newFencedRestartExecutor(false)
		expect(record.ID, WorkerRecoveryOutcomeKindRestartedDead)
	}
	executor = newFencedRestartExecutor(false)

	// A plan queued while Closing must read Destroying only after cleanup
	// releases ownership, rather than use the actor's old observation.
	guard, err := store.WorkerTestPermit(ctx, record.ID, "test destruction")
	if err != nil || guard == nil {
		t.Fatalf("no worker permit: %v, %v", guard, err)
	}
	expect(record.ID, WorkerRecoveryOutcomeKindSuppressed)
	destroying := record
	destroying.State = core.SessionStateDestroying
	save(&destroying)
	guard.Release()
	expect(record.ID, WorkerRecoveryOutcomeKindSuppressed)
	if commands := executor.commands; len(commands) != 0 {
		t.Fatalf("commands ran: %v", commands)
	}

	// A storage failure also refuses recovery before touching the target.
	connection, err := sql.Open("sqlite", store.DatabasePath())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := connection.Exec("DROP TABLE sessions"); err != nil {
		t.Fatal(err)
	}
	if err := connection.Close(); err != nil {
		t.Fatal(err)
	}
	sessionID := record.ID
	_, err = RecoverWorkerControlled(ctx, plan, true, &sessionID, executor)
	if err == nil || !strings.Contains(err.Error(), "read durable session before worker recovery") {
		t.Fatalf("error = %v", err)
	}
	if commands := executor.commands; len(commands) != 0 {
		t.Fatalf("commands ran: %v", commands)
	}
}

// A worker that dies again after every automatic restart is restarted with a
// growing wait, and the view keeps saying why it stopped, without the bridge's
// stderr tail (raw harness output that must not reach a client).
func TestAWorkerThatKeepsDyingBacksOffAndNamesItsExit(t *testing.T) {
	if !isolatedProjectionChild(t, "MJ_RESTART_STREAK_CHILD") {
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	smRegisterWithRecoveryTarget(t)
	id := core.LeasedRelaySession
	directory := t.TempDir()
	restarted := filepath.Join(directory, "worker-restarted")
	target := smMissingWorkspaceTarget(t, "", restarted)
	plan := *target.WorkerRecovery
	plan.Workspace = nil
	exitPath := filepath.Join(plan.LaunchRoot, core.FencedWorkerExitFile)
	exitRecord := workerstaging.WorkerExitRecordReadOf(&plan.LaunchLocator, plan.LaunchRoot, core.WorkerRootLayouts(true))
	if err := os.WriteFile(filepath.Join(plan.LaunchRoot, core.WorkerLaunchStateFile), []byte(`{"revision":1,"operation_id":"old","state":"accepted"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	plan.ExitRecord = &exitRecord
	target.WorkerRecovery = &plan

	recovery, recoveryRx := async.NewWatch(&plan)
	_ = recovery
	_, commandsRx := async.NewMpsc[ActorCommand](1)
	_, retirementRx := async.NewWatch(false)
	viewTx := async.NewWatchCell(client.ManagedSessionView{})
	updates, _ := CoalescedUpdateChannel()
	a := newSessionActor(t.Context(), target, NewActorCommandQueue(commandsRx, id), async.NewUnbounded[ReturnedConnection](), retirementRx, viewTx, updates, recoveryRx)
	defer a.stopStorage()
	a.reconnectInterval = time.Hour

	launch := func() string {
		intent, err := store.LoadWorkerRestart(id)
		if err != nil {
			t.Fatal(err)
		}
		if intent == nil {
			return "old"
		}
		return intent.OperationID
	}
	message := func() string {
		if view := a.viewTx.Borrow(); view.Error != nil {
			return view.Error.Message
		}
		return ""
	}
	// crash is one more failed connect to a worker that exited out of memory,
	// elapsed after the previous probe. It reports whether the actor restarted
	// the worker.
	crash := func(elapsed time.Duration) bool {
		t.Helper()
		data, err := json.Marshal(map[string]any{
			"launch_id": launch(),
			"reason":    "worker exited: out of memory\nACP bridge stderr: SECRET-TAIL",
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(exitPath, data, 0o644); err != nil {
			t.Fatal(err)
		}
		if !a.lastRecoveryProbe.IsZero() {
			a.lastRecoveryProbe = a.lastRecoveryProbe.Add(-elapsed)
		}
		before := launch()
		a.failures = unreachableFailureThreshold - 1
		if a.tickFailed(NewRelayTransportDead("relay proxy exited")) {
			t.Fatal("the actor stopped")
		}
		if launch() == before {
			return false
		}
		smEventually(t, 5*time.Second, "fenced worker did not start", func() bool { _, err := os.Stat(restarted); return err == nil })
		if err := os.Remove(restarted); err != nil {
			t.Fatal(err)
		}
		return true
	}

	restart := func(elapsed time.Duration, what string) string {
		t.Helper()
		if !crash(elapsed) {
			t.Fatalf("%s: the worker was not restarted", what)
		}
		text := message()
		t.Logf("%s: %s", what, text)
		return text
	}
	wait := func(elapsed time.Duration, what string) string {
		t.Helper()
		if crash(elapsed) {
			t.Fatalf("%s: the worker was restarted before its wait ended", what)
		}
		text := message()
		t.Logf("%s: %s", what, text)
		return text
	}
	// requireCause is the exit named, and the stderr tail hidden.
	requireCause := func(text string, wants ...string) {
		t.Helper()
		for _, want := range append(wants, "out of memory") {
			if !strings.Contains(text, want) {
				t.Errorf("message lacks %q: %q", want, text)
			}
		}
		if strings.Contains(text, "SECRET-TAIL") {
			t.Errorf("message leaks the bridge's stderr tail: %q", text)
		}
	}

	// The first restart reads as it always did. Until its wait of 60 seconds
	// ends the actor only reports, and says why the worker keeps dying.
	if text := restart(0, "restart 1"); text != "relay proxy exited; confirmed the relay worker was dead and restarted it" {
		t.Errorf("the first restart's message changed: %q", text)
	}
	requireCause(wait(workerRestartCooldown-time.Second, "waiting after restart 1"), "stopped after an automatic restart without staying up", "waits 1 minute")
	// Each restart doubles the next wait: 60, 120, 240 seconds.
	requireCause(restart(time.Second, "restart 2"), "automatic restart 2 in a row", "if it stops again, the next automatic restart waits 2 minutes")
	requireCause(wait(2*workerRestartCooldown-time.Second, "waiting after restart 2"), "stopped after 2 automatic restarts in a row", "waits 2 minutes")
	requireCause(restart(time.Second, "restart 3"), "automatic restart 3 in a row", "waits 4 minutes")
	wait(4*workerRestartCooldown-time.Second, "waiting after restart 3")
	requireCause(restart(time.Second, "restart 4"), "automatic restart 4 in a row", "waits 8 minutes")

	// One sync inside the wait proves nothing: a worker that connects and
	// dies again (out of memory while loading the harness) keeps backing off.
	a.tickSucceeded(tickSync{})
	requireCause(wait(workerRestartCooldown, "crash after a sync inside the wait"), "stopped after 4 automatic restarts in a row")

	// A worker that stayed reachable through the whole wait is a new start.
	a.lastRecoveryProbe = a.lastRecoveryProbe.Add(-8 * workerRestartCooldown)
	a.tickSucceeded(tickSync{})
	if text := restart(0, "restart after a sync past the wait"); strings.Contains(text, "in a row") {
		t.Errorf("the streak was not cleared: %q", text)
	}
	wait(workerRestartCooldown-time.Second, "waiting after the cleared streak")
	restart(time.Second, "restart 2 of the new streak")
}
