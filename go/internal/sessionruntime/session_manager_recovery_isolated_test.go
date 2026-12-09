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
	"sync"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

// The producing side of the same contract: a proxy that dies without
// serving the handshake must ask for a worker restart, whatever its
// failure happens to read like.
func TestAProxyThatDiesBeforeHelloRequestsAWorkerRestart(t *testing.T) {
	skipRecoveryOnWindows(t)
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
	skipRecoveryOnWindows(t)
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
	skipRecoveryOnWindows(t)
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
	exitPath := filepath.Join(workerRoot, core.WorkerExitFile)
	backend := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: workerRoot}
	exitRecord := workerstaging.WorkerExitRecordCommand(backend, workerRoot)
	executor := core.ProcessExecutor{}
	absent, err := executor.Execute(&exitRecord)
	if err != nil {
		t.Fatal(err)
	}
	if absent.Status != 0 {
		t.Fatalf("status = %d", absent.Status)
	}
	if absentRecord, err := workerstaging.ReadWorkerExitRecord(absent.Stdout); err != nil || absentRecord != nil {
		t.Fatalf("an absent exit record read as %+v, %v", absentRecord, err)
	}
	if err := os.Mkdir(workerRoot, 0o755); err != nil {
		t.Fatal(err)
	}

	restarted := filepath.Join(directory, "worker-restarted")
	cause := "ACP runtime failed: fixture transient load failure"
	plan := sessiontypes.WorkerRecoveryPlan{
		SourceTarget:  smRecoverySourceTarget(),
		ExitRecord:    &exitRecord,
		LivenessProbe: smControlPlan(core.NewCommandSpec("printf", []string{"dead"})),
		Restart:       recoveryRestartPlan("restart test worker", core.NewCommandSpec("touch", []string{restarted})),
	}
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
			if err := os.Remove(restarted); err != nil {
				t.Fatal(err)
			}
		}

		marked, err := json.Marshal(map[string]any{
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

// recordingProbeExecutor answers every command with a liveness line and
// records the programs it was asked to run.
type recordingProbeExecutor struct {
	ctExecutor
	live     bool
	mu       sync.Mutex
	programs []string
}

func newRecordingProbeExecutor(live bool) *recordingProbeExecutor {
	executor := &recordingProbeExecutor{live: live}
	executor.execute = func(command *core.CommandSpec) (core.CommandOutput, error) {
		executor.mu.Lock()
		executor.programs = append(executor.programs, command.Program)
		executor.mu.Unlock()
		stdout := []byte("dead\n")
		if executor.live {
			stdout = []byte("alive\n")
		}
		return core.CommandOutput{Status: 0, Stdout: stdout, Stderr: []byte{}}, nil
	}
	return executor
}

func (e *recordingProbeExecutor) commands() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string{}, e.programs...)
}

func (e *recordingProbeExecutor) forget() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.programs = nil
}

func probeAndRestartPlan() sessiontypes.WorkerRecoveryPlan {
	return sessiontypes.WorkerRecoveryPlan{
		SourceTarget:  smRecoverySourceTarget(),
		LivenessProbe: smControlPlan(core.NewCommandSpec("probe", nil)),
		Restart:       recoveryRestartPlan("restart", core.NewCommandSpec("restart", nil)),
	}
}

func TestStaleRecoveryChecksDurableStateUnderTargetOwnership(t *testing.T) {
	skipRecoveryOnWindows(t)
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
	executor := newRecordingProbeExecutor(false)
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
		core.TargetLocatorLocalBare{WorkerRoot: filepath.Join("/replacement-worker", core.LeasedRelaySession)},
	} {
		record.Target = target
		save(&record)
		expect(record.ID, WorkerRecoveryOutcomeKindSuppressed)
	}
	expect("removed-session", WorkerRecoveryOutcomeKindSuppressed)
	if commands := executor.commands(); len(commands) != 0 {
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
		expect(record.ID, WorkerRecoveryOutcomeKindRestartedDead)
	}
	executor.forget()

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
	if commands := executor.commands(); len(commands) != 0 {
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
	if commands := executor.commands(); len(commands) != 0 {
		t.Fatalf("commands ran: %v", commands)
	}
}
