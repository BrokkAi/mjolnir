// Tests of mj-session-runtime/src/session_manager/tests.rs that exercise
// recovery.rs against a session record in an isolated store: each runs in a
// child of the test binary with its own data directory.

//go:build unix

package sessionruntime

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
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

func markedDirectoryFailure(t *testing.T, directory string) (*ownedRecoveryFixture, string) {
	t.Helper()
	root := filepath.Join(t.TempDir(), core.LeasedRelaySession)
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	owned := newOwnedRecoveryFixture(t, sessiontypes.WorkerRecoveryPlan{
		SourceTarget:     core.TargetLocatorLocalBare{WorkerRoot: root},
		LivenessProbe:    smControlPlan(core.NewCommandSpec("printf", []string{"dead\n"})),
		ReadExitFromRoot: true,
	})
	owned.deferRestart = true
	owned.initial = worker.LaunchRecord{Revision: 1, OperationID: "current", State: worker.LaunchAccepted}
	launch, err := json.Marshal(owned.initial)
	if err != nil {
		t.Fatal(err)
	}
	diagnostic := "worker working directory " + directory + " is unavailable: no such file or directory"
	exit := fmt.Sprintf(`{"launch_id":"current","reason":%q,"harness_startup_failure":{"message":%q,"kind":"working_directory_unavailable","no_space":false}}`, diagnostic, diagnostic)
	if err := os.WriteFile(filepath.Join(root, core.WorkerLaunchStateFile), launch, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, core.FencedWorkerExitFile), []byte(exit), 0o600); err != nil {
		t.Fatal(err)
	}
	return owned, diagnostic
}

type failedDirectoryProbe struct {
	core.CommandExecutor
	purpose string
	err     error
}

func (e failedDirectoryProbe) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	if command.Purpose == e.purpose {
		return core.CommandOutput{}, e.err
	}
	return e.CommandExecutor.Execute(command)
}

func TestPOSIXRecoveryRechecksMarkedWorkingDirectory(t *testing.T) {
	if !ownedRecoveryChild(t) {
		return
	}
	directory := filepath.Join(t.TempDir(), "private checkout")
	owned, _ := markedDirectoryFailure(t, directory)
	owned.plan.Workspace = &sessiontypes.WorkerWorkspace{Target: core.ManagedWorktreeTargetLocal{}, Directory: directory}
	var observations []MissingTargetObservation
	owned.missingTarget = func(_ context.Context, _ string, obs MissingTargetObservation) (bool, func(), error) {
		observations = append(observations, obs)
		return true, nil, nil
	}
	before, err := store.ReadDurableSessionRecord(core.LeasedRelaySession)
	if err != nil || before == nil {
		t.Fatalf("session: %v", err)
	}

	// The same launch and session revision can outlive changes on disk.
	if err := os.Mkdir(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	outcome, err := owned.run(false)
	if err != nil || outcome.Kind != WorkerRecoveryOutcomeKindRestartDeferred || !outcome.ExitCause.IsZero() || len(observations) != 0 {
		t.Fatalf("restored directory: %+v, %v, observations %+v", outcome, err, observations)
	}
	if err := os.Remove(directory); err != nil {
		t.Fatal(err)
	}
	probeErr := errors.New("directory probe interrupted")
	probe := workerstaging.DirectoryPresenceCommand(&owned.plan.LaunchLocator, directory)
	owned.wrap = func(executor core.CancellableProcessExecutor) core.CommandExecutor {
		return failedDirectoryProbe{executor, probe.Purpose, probeErr}
	}
	if outcome, err := owned.run(false); !errors.Is(err, probeErr) || len(observations) != 0 {
		t.Fatalf("failed probe: %+v, %v, observations %+v", outcome, err, observations)
	}
	owned.wrap = nil
	after, err := store.ReadDurableSessionRecord(core.LeasedRelaySession)
	if err != nil || after == nil || after.UpdatedAt != before.UpdatedAt || after.State != before.State || !before.Target.SameResource(after.Target) || after.LastError != nil {
		t.Fatalf("session changed after failed probe: %+v, %v", after, err)
	}
	outcome, err = owned.run(false)
	want := MissingTargetObservation{WorkspaceMissing: true, ObservedRevision: before.UpdatedAt}
	if err != nil || outcome.Kind != WorkerRecoveryOutcomeKindWorkspaceMissing || outcome.WorkspaceMissing != directory || len(observations) != 1 || observations[0] != want {
		t.Fatalf("missing directory: %+v, %v, observations %+v, want %+v", outcome, err, observations, want)
	}
}

func TestPOSIXRecoveryStopsAtObstructedWorkingDirectory(t *testing.T) {
	for _, obstruction := range []string{"regular_file", "file_ancestor", "dangling_link"} {
		t.Run(obstruction, func(t *testing.T) {
			if !ownedRecoveryChild(t) {
				return
			}
			t.Setenv("MJ_INSTANCE", "directory-failure")
			path := filepath.Join(t.TempDir(), "private checkout")
			directory := path
			if obstruction == "file_ancestor" {
				directory = filepath.Join(path, "project")
			}
			owned, diagnostic := markedDirectoryFailure(t, directory)
			if obstruction == "dangling_link" {
				if err := os.Symlink("missing-destination", path); err != nil {
					t.Fatal(err)
				}
			} else if err := os.WriteFile(path, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			owned.plan.Workspace = &sessiontypes.WorkerWorkspace{Target: core.ManagedWorktreeTargetLocal{}, Directory: directory}
			expectPrivateDirectoryFailure(t, owned, directory, diagnostic)
		})
	}
}

func TestMarkedDirectoryFailureWithoutWorkspaceKeepsDiagnosticInDaemonLog(t *testing.T) {
	if !ownedRecoveryChild(t) {
		return
	}
	t.Setenv("MJ_INSTANCE", "directory-failure")
	const directory = "/private/checkout"
	owned, diagnostic := markedDirectoryFailure(t, directory)
	expectPrivateDirectoryFailure(t, owned, directory, diagnostic)
}

func expectPrivateDirectoryFailure(t *testing.T, owned *ownedRecoveryFixture, directory, diagnostic string) {
	t.Helper()
	owned.missingTarget = func(_ context.Context, _ string, obs MissingTargetObservation) (bool, func(), error) {
		return false, nil, fmt.Errorf("unexpected missing target observation: %+v", obs)
	}
	logs := &smLockedLog{}
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, nil)))
	defer slog.SetDefault(previous)
	owned.expect(false, WorkerRecoveryOutcomeKindHarnessStartupFailed)
	id := core.LeasedRelaySession
	failed, err := store.ReadDurableSessionRecord(id)
	if err != nil || failed == nil || failed.State != core.SessionStateError || failed.LastError == nil {
		t.Fatalf("failed session: %+v, %v", failed, err)
	}
	if !owned.plan.SourceTarget.SameResource(failed.Target) {
		t.Fatalf("failed session lost its placement: %+v", failed.Target)
	}
	want := workerstaging.WorkspaceMissingDetail(id)
	var obstruction string
	if owned.plan.Workspace != nil {
		want = workerstaging.WorkspaceObstructedDetail(id)
		obstruction = "not a directory: " + core.RustDebugString(directory)
	}
	trace := "mj --instance=directory-failure trace --session " + id
	if *failed.LastError != want || strings.Contains(*failed.LastError, directory) || !strings.Contains(*failed.LastError, trace) {
		t.Fatalf("last error = %q, want path-free %q with %q", *failed.LastError, want, trace)
	}
	checkDirectoryFailureWarning(t, logs, id, diagnostic, obstruction)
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

func smRecoveryActor(t *testing.T) (*sessionActor, *async.WatchSender[*sessiontypes.WorkerRecoveryPlan], string) {
	t.Helper()
	id := core.LeasedRelaySession
	directory := t.TempDir()
	restarted := filepath.Join(directory, "worker-restarted")
	target := smMissingWorkspaceTarget(t, "", restarted)
	plan := *target.WorkerRecovery
	plan.Workspace = nil
	exitRecord := workerstaging.WorkerExitRecordReadOf(&plan.LaunchLocator, plan.LaunchRoot, core.WorkerRootLayouts(true))
	if err := os.WriteFile(filepath.Join(plan.LaunchRoot, core.WorkerLaunchStateFile), []byte(`{"revision":1,"operation_id":"old","state":"accepted"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	plan.ExitRecord = &exitRecord
	target.WorkerRecovery = &plan

	tx, recoveryRx := async.NewWatch(&plan)
	_, commandsRx := async.NewMpsc[ActorCommand](1)
	_, retirementRx := async.NewWatch(false)
	viewTx := async.NewWatchCell(client.ManagedSessionView{})
	updates, _ := CoalescedUpdateChannel()
	a := newSessionActor(t.Context(), target, NewActorCommandQueue(commandsRx, id), async.NewUnbounded[ReturnedConnection](), retirementRx, viewTx, updates, recoveryRx)
	t.Cleanup(a.stopStorage)
	a.reconnectInterval = time.Hour
	return a, tx, restarted
}

// clock puts the last restart and the last probe that long ago.
func (a *sessionActor) recoveryClock(sinceRestart, sinceProbe time.Duration) {
	now := time.Now()
	if !a.launch.attempted.at.IsZero() {
		shift := now.Add(-sinceRestart).Sub(a.launch.attempted.at)
		a.launch.attempted.at = a.launch.attempted.at.Add(shift)
		if !a.launch.confirmed.at.IsZero() {
			a.launch.confirmed.at = a.launch.confirmed.at.Add(shift)
		}
	}
	if !a.lastRecoveryProbe.IsZero() {
		a.lastRecoveryProbe = now.Add(-sinceProbe)
	}
}

func TestRecoveryPlanKeepsConfirmedLaunchDeadline(t *testing.T) {
	for _, tc := range []struct {
		name                      string
		firstFailed, secondFailed bool
	}{
		{"ack then failure", false, true},
		{"failure then ack", true, false},
		{"lost ack then brief sync", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if !isolatedProjectionChild(t, "MJ_RECOVERY_PLAN_CHILD") {
				return
			}
			writer := store.InstallIsolatedTestWriter()
			defer writer.Shutdown()
			smRegisterWithRecoveryTarget(t)
			a, tx, restarted := smRecoveryActor(t)
			crash := func() {
				t.Helper()
				a.failures = unreachableFailureThreshold - 1
				if a.tickFailed(NewRelayTransportDead("relay proxy exited")) {
					t.Fatal("the actor stopped")
				}
			}
			a.launch.record(!tc.firstFailed)
			a.recoveryClock(time.Minute, time.Minute)
			a.launch.record(!tc.secondFailed)
			a.recoveryClock(5*time.Second, 5*time.Second)
			latest := a.launch.attempted.at
			if tc.firstFailed && tc.secondFailed {
				// Only the latest dispatch can explain the newly reachable worker.
				a.connection = minimalConnection(&RelayClient{protocolVersion: core.RelayProtocolVersion}, core.RelayOperationalState{})
				a.connection.connectionGeneration = nextConnectionGeneration()
				a.tickSucceeded(tickSync{})
				a.tickSucceeded(tickSync{})
				crash()
			}
			confirmedAt := latest
			if !tc.firstFailed {
				confirmedAt = a.launch.confirmed.at
			}
			next := *a.target.WorkerRecovery
			next.LivenessProbe = smControlPlan(core.NewCommandSpec("printf", []string{"dead"}))
			tx.SendReplace(&next)
			a.applyRecoveryUpdate()
			if a.launch.confirmed.count != 1 || a.launch.attempted != a.launch.confirmed || !a.restartDueAt().Equal(confirmedAt.Add(time.Minute)) {
				t.Fatalf("plan change lost the confirmed launch at %v: %+v", confirmedAt, a.launch)
			}
			if tc.firstFailed {
				crash()
				if a.launch.attempted.count != 1 {
					t.Fatalf("early retry: %+v", a.launch)
				}
				a.recoveryClock(time.Minute, 55*time.Second)
			}
			crash()
			smEventually(t, 5*time.Second, "worker did not start", func() bool { _, err := os.Stat(restarted); return err == nil })
			if a.launch.confirmed.count != 2 {
				t.Fatalf("retry did not confirm restart 2: %+v", a.launch)
			}
		})
	}
}

func TestFailedReconnectShowsCurrentRecoveryHolder(t *testing.T) {
	if !isolatedProjectionChild(t, "MJ_RECOVERY_HOLDER_CHILD") {
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	smRegisterWithRecoveryTarget(t)
	a, _, _ := smRecoveryActor(t)
	a.failures = unreachableFailureThreshold - 1
	check := func(want string) {
		t.Helper()
		if a.tickFailed(NewRelayTransportDead("SSH failed on private-host")) {
			t.Fatal("the actor stopped")
		}
		view := a.viewTx.Borrow()
		if view.Error == nil || view.Error.Detail() != want {
			t.Errorf("after %d failures: got %v, want %q", a.failures, view.Error, want)
		}
	}
	// A new operation can take the session before the actor sees a release.
	for _, label := range []l10n.Text{"move", "suspend"} {
		owner, refusal := a.updates.SessionGate.TryEnterForeground(a.target.SessionID, label, core.LifecycleOriginPerson)
		if refusal != nil {
			t.Fatalf("%s refused: %v", label, refusal)
		}
		want := "The relay worker is unreachable. Waiting for " + string(label) + " to finish before recovery."
		check(want)
		check(want)
		owner.Release()
	}
	check("The relay worker is unreachable. Retrying the connection.")
}

// Count the actual failing commands. Recovery may still probe a dead worker
// while dispatch of its pending launch is deferred.
func TestRecoveryErrorsBackOff(t *testing.T) {
	if !isolatedProjectionChild(t, "MJ_RECOVERY_ERRORS_CHILD") {
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	smRegisterWithRecoveryTarget(t)
	for _, stage := range []string{"probe", "launch"} {
		t.Run(stage, func(t *testing.T) {
			a, tx, restarted := smRecoveryActor(t)
			dir := t.TempDir()
			attempts := filepath.Join(dir, "attempts")
			t.Setenv("MJ_ATTEMPTS", attempts)
			if stage == "probe" {
				a.target.WorkerRecovery.LivenessProbe = smControlPlan(core.NewCommandSpec("sh", []string{"-c", `echo probe >> "$MJ_ATTEMPTS"; echo /private/probe >&2; exit 1`}))
			} else {
				const wrapper = `#!/bin/sh
case "$*" in
 *hel_launch_log*) log=${*#*hel_launch_log=}; echo "${log%%;*}" >> "$MJ_ATTEMPTS"; exit 1 ;;
 *) exec /bin/sh "$@" ;;
esac
`
				if err := os.WriteFile(filepath.Join(dir, "sh"), []byte(wrapper), 0o755); err != nil {
					t.Fatal(err)
				}
				t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
			}
			var pending string
			check := func(elapsed time.Duration, want int) {
				t.Helper()
				a.recoveryClock(elapsed, elapsed)
				a.failures = unreachableFailureThreshold - 1
				if a.tickFailed(NewRelayTransportDead("relay proxy exited")) {
					t.Fatal("the actor stopped")
				}
				data, err := os.ReadFile(attempts)
				if err != nil {
					t.Fatalf("read attempts: %v, view: %+v", err, a.viewTx.Borrow().Error)
				}
				got := strings.Count(string(data), "\n")
				if stage == "launch" {
					intent, err := store.LoadWorkerRestart(core.LeasedRelaySession)
					if err != nil || intent == nil {
						t.Fatalf("missing pending launch: %v", err)
					}
					if pending == "" {
						pending = intent.OperationID
					}
					got = strings.Count(string(data), core.WorkerLaunchLogName(pending))
					// A fresh start retries once after checking the fence. Each pending redispatch runs once.
					want++
					t.Logf("after %v: %d start commands for pending launch %s", elapsed, got, pending)
					if intent.OperationID != pending {
						t.Fatalf("pending launch changed to %s from %s", intent.OperationID, pending)
					}
				}
				if got != want {
					t.Fatalf("after %v: got %d attempts, want %d, view: %+v", elapsed, got, want, a.viewTx.Borrow().Error)
				}
			}
			check(0, 1)
			check(time.Minute, 2)
			step := "automatic relay worker recovery failed"
			if stage == "launch" {
				step = "the relay worker start command failed"
			}
			prior := a.viewTx.Borrow().Error.Detail()
			for source, detail := range map[string]string{"view": prior, "cached retry": a.recoveryDetail.English()} {
				if strings.Contains(detail, "relay proxy exited") || strings.Contains(detail, "/private/probe") ||
					!strings.Contains(detail, step) || !strings.Contains(detail, "Mjolnir will try again 2 minutes after the last attempt") {
					t.Errorf("%s should explain recovery and timing without raw causes: %q", source, detail)
				}
			}
			check(30*time.Second, 2)
			if got := a.viewTx.Borrow().Error.Message; got != prior {
				t.Fatalf("failure during backoff changed from %q to %q", prior, got)
			}
			check(time.Minute, 2)
			if stage == "launch" {
				message := a.viewTx.Borrow().Error.Message
				if !strings.Contains(message, pendingLaunchCause.English()) || strings.Contains(message, "unreachable after") {
					t.Fatalf("expected a probe of the pending launch during the wait, got %q", message)
				}
			}
			check(2*time.Minute, 3)

			a.connection = minimalConnection(&RelayClient{protocolVersion: core.RelayProtocolVersion}, core.RelayOperationalState{})
			a.connection.connectionGeneration = nextConnectionGeneration()
			due := a.restartDueAt()
			a.tickSucceeded(tickSync{})
			if stage == "launch" {
				if a.launch.attempted.count != 3 || !a.restartDueAt().Equal(due) {
					t.Fatalf("first sync changed launch streak or deadline: %d, %v (was %v)", a.launch.attempted.count, a.restartDueAt(), due)
				}
				a.reachableSince = a.reachableSince.Add(-4 * time.Minute)
				a.tickSucceeded(tickSync{})
			}
			if a.probeErrorStreak != 0 || a.launch.attempted.count != 0 {
				t.Fatalf("after recovery: probe streak %d, restart streak %d", a.probeErrorStreak, a.launch.attempted.count)
			}
			check(time.Minute, 4)
			check(time.Minute, 5)

			next := *a.target.WorkerRecovery
			original := next.LivenessProbe
			next.LivenessProbe = smControlPlan(core.NewCommandSpec("sh", []string{"-c", `echo changed >> "$MJ_ATTEMPTS"; exit 1`}))
			tx.SendReplace(&next)
			a.applyRecoveryUpdate()
			if a.probeErrorStreak != 0 || a.launch.attempted.count != 0 || !a.launch.attempted.at.IsZero() {
				t.Fatalf("new plan kept probe streak %d or restart streak %d at %v", a.probeErrorStreak, a.launch.attempted.count, a.launch.attempted.at)
			}
			a.failures = unreachableFailureThreshold - 1
			a.tickFailed(NewRelayTransportDead("relay proxy exited"))
			if data, err := os.ReadFile(attempts); err != nil || !strings.HasSuffix(string(data), "changed\n") {
				t.Fatalf("changed recovery plan did not run: %v", err)
			}
			a.recoveryClock(time.Minute, time.Minute)
			a.failures = unreachableFailureThreshold - 1
			if stage == "probe" {
				a.target.WorkerRecovery.LivenessProbe = smControlPlan(core.NewCommandSpec("printf", []string{"alive"}))
				a.tickFailed(NewRelayTransportDead("relay proxy exited"))
				if msg := a.viewTx.Borrow().Error.Message; !strings.Contains(msg, "still alive") || a.launch.attempted.count != 0 || a.probeErrorStreak != 0 {
					t.Fatalf("after alive probe: %q, restart streak %d, probe error streak %d", msg, a.launch.attempted.count, a.probeErrorStreak)
				}
				return
			}
			a.target.WorkerRecovery.LivenessProbe = original
			a.tickFailed(NewRelayTransportDead("relay proxy exited"))
			a.recoveryClock(time.Minute, time.Minute)
			a.failures = unreachableFailureThreshold - 1
			if err := os.Remove(filepath.Join(dir, "sh")); err != nil {
				t.Fatal(err)
			}
			logs := &smLockedLog{}
			previous := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(logs, nil)))
			defer slog.SetDefault(previous)
			a.tickFailed(NewRelayTransportDead("relay proxy exited"))
			if msg := a.viewTx.Borrow().Error.Message; !strings.Contains(msg, "automatic recovery attempt 2") || logs.count("WARN", "backing off") != 1 {
				t.Fatalf("expected a warning on the second attempt, got %q", msg)
			}
			smEventually(t, 5*time.Second, "fenced worker did not start", func() bool { _, err := os.Stat(restarted); return err == nil })
		})
	}
}

// A worker that dies again after every automatic restart is restarted with a
// growing wait, measured from the restart, while probes keep their own
// 60 second cadence: the view names the exit of the worker that stopped last
// (never the one before, and never the bridge's stderr tail, which is raw
// harness output), and a marked startup failure ends recovery without waiting
// for the restart. Only a worker that stayed reachable for its whole wait
// starts a new streak.
func TestAWorkerThatKeepsDyingBacksOffAndNamesItsExit(t *testing.T) {
	if !isolatedProjectionChild(t, "MJ_RESTART_STREAK_CHILD") {
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	smRegisterWithRecoveryTarget(t)
	logs := &smLockedLog{}
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	defer slog.SetDefault(previous)
	id := core.LeasedRelaySession
	a, _, restarted := smRecoveryActor(t)
	plan := a.target.WorkerRecovery
	exitPath := filepath.Join(plan.LaunchRoot, core.FencedWorkerExitFile)
	clock := a.recoveryClock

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
	// exits writes the exit record of the current launch.
	exits := func(record map[string]any) {
		t.Helper()
		record["launch_id"] = launch()
		data, err := json.Marshal(record)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(exitPath, data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// stops records that the current launch ran out of memory, naming it by
	// cause, with a stderr tail no client may see.
	stops := func(cause string) {
		t.Helper()
		exits(map[string]any{"reason": "worker exited: " + cause + "\nACP bridge stderr: SECRET-TAIL"})
	}
	// handshake makes the next failed connects a handshake the worker did
	// not serve, which allows restarting a live worker.
	handshake := false
	connect := func() {
		a.connection = minimalConnection(&RelayClient{protocolVersion: core.RelayProtocolVersion}, core.RelayOperationalState{})
		a.connection.connectionGeneration = nextConnectionGeneration()
	}
	// crash is one more failed connect to the worker. It returns the view's
	// message and whether the actor restarted the worker.
	crash := func(what string) (string, bool) {
		t.Helper()
		before := a.launch.attempted.at
		a.failures = unreachableFailureThreshold - 1
		failure := NewRelayTransportDead("relay proxy exited")
		failure.HandshakeFailed = handshake
		if a.tickFailed(failure) {
			t.Fatal("the actor stopped")
		}
		text := message()
		t.Logf("%s: %s", what, text)
		if text == "" || strings.Contains(text, "relay proxy exited") || strings.Contains(text, "SECRET-TAIL") {
			t.Errorf("%s: missing or unsanitized message: %q", what, text)
		}
		if a.launch.attempted.at.Equal(before) {
			return text, false
		}
		smEventually(t, 5*time.Second, "fenced worker did not start", func() bool { _, err := os.Stat(restarted); return err == nil })
		if err := os.Remove(restarted); err != nil {
			t.Fatal(err)
		}
		return text, true
	}
	expect := func(what string, restart bool, wants []string, unwanted ...string) {
		t.Helper()
		text, restarted := crash(what)
		if restarted != restart {
			t.Fatalf("%s: restarted = %v, want %v", what, restarted, restart)
		}
		for _, want := range wants {
			if !strings.Contains(text, want) {
				t.Errorf("%s: message lacks %q: %q", what, want, text)
			}
		}
		for _, not := range unwanted {
			if strings.Contains(text, not) {
				t.Errorf("%s: message has %q: %q", what, not, text)
			}
		}
	}

	// The first restart reads as it always did.
	stops("cause-0")
	if text, restarted := crash("restart 1"); !restarted || !strings.Contains(text, "confirmed the relay worker had stopped and restarted it") {
		t.Errorf("the first restart changed: restarted = %v, %q", restarted, text)
	}
	// Until a probe finds the replacement stopped, a failed connect is only
	// that: the view claims no stop and names no cause.
	stops("cause-1")
	clock(30*time.Second, 30*time.Second)
	expect("before the probe", false, nil, "relay proxy exited", "unreachable after", "cause-0", "exit record")
	// The probe runs on its own cadence and reads the replacement's exit
	// even though its restart is not due yet.
	clock(59*time.Second, workerRestartCooldown)
	expect("probe before the restart is due", false, []string{"(last cause: worker exited: cause-1). The next automatic restart is due 1 minute"}, "cause-0")
	// The restart becomes due between probes, and runs then.
	clock(workerRestartCooldown, time.Second)
	expect("restart 2", true, []string{"automatic restart 2 in a row (last cause: worker exited: cause-1). If it stops again, the next automatic restart comes 2 minutes after this one"})
	stops("cause-2")
	clock(2*workerRestartCooldown-time.Second, workerRestartCooldown)
	expect("probe in the second wait", false, []string{"unreachable after 2 automatic restarts in a row (last cause: worker exited: cause-2). The next automatic restart is due 2 minutes"}, "cause-1")
	// Probe errors back off independently, even past the restart deadline.
	dead := plan.LivenessProbe
	plan.LivenessProbe = smControlPlan(core.NewCommandSpec("printf", []string{"unknown"}))
	clock(2*workerRestartCooldown, workerRestartCooldown)
	start, due := a.launch.attempted.at, a.restartDueAt()
	checkDeadline := func() {
		t.Helper()
		if !a.launch.attempted.at.Equal(start) || !a.restartDueAt().Equal(due) {
			t.Fatalf("restart interval changed from %v–%v to %v–%v", start, due, a.launch.attempted.at, a.restartDueAt())
		}
	}
	probeError := func(elapsed time.Duration, wait string) {
		t.Helper()
		a.lastRecoveryProbe = time.Now().Add(-elapsed)
		expect("probe error between restarts", false, []string{"Mjolnir will try again " + wait + " after the last attempt"}, "unreachable after")
		checkDeadline()
	}
	probeError(time.Minute, "1 minute")
	probeError(time.Minute, "2 minutes")
	a.lastRecoveryProbe = time.Now().Add(-time.Minute)
	expect("probe skipped during backoff", false, []string{"Mjolnir will try again 2 minutes after the last attempt"}, "unreachable after")
	checkDeadline()
	probeError(2*time.Minute, "4 minutes")
	connect()
	a.tickSucceeded(tickSync{})
	checkDeadline()
	if a.probeErrorStreak != 0 {
		t.Fatalf("probe error streak after reconnect = %d", a.probeErrorStreak)
	}
	// A probe that finds the worker alive withdraws the claim that it stopped.
	plan.LivenessProbe = smControlPlan(core.NewCommandSpec("printf", []string{"alive"}))
	clock(2*workerRestartCooldown-time.Second, workerRestartCooldown)
	expect("probe finds the worker alive", false, []string{"still alive"}, "unreachable after")
	clock(2*workerRestartCooldown-time.Second, time.Second)
	expect("failed connect after an alive probe", false, nil, "relay proxy exited", "unreachable after", "cause-2")
	// The restart of a worker that is alive but serves no handshake waits as
	// well, and says why. Once the worker answers again that cause is out of
	// date, though the streak waits for uptime.
	handshake = true
	clock(2*workerRestartCooldown-time.Second, workerRestartCooldown)
	expect("probe finds the worker not serving handshakes", false, []string{"unreachable after 2 automatic restarts in a row (last cause: the relay worker stopped serving handshakes)"})
	handshake = false
	connect()
	a.tickSucceeded(tickSync{})
	if !a.recoveryDetail.IsZero() || a.launch.attempted.count != 2 {
		t.Fatalf("after the worker answered: cause %v, streak %d", a.recoveryDetail, a.launch.attempted.count)
	}
	clock(2*workerRestartCooldown-time.Second, time.Second)
	expect("failed connect after the worker answered", false, nil, "relay proxy exited", "unreachable after", "handshakes")
	plan.LivenessProbe = dead
	// A projection integrity failure is not one recovery acts on, and the
	// worker answered the sync that found it: the view neither tells the
	// stopped launch's history nor brings its cause back on the next failed
	// connect.
	clock(2*workerRestartCooldown-time.Second, workerRestartCooldown)
	expect("probe finds the worker stopped again", false, []string{"(last cause: worker exited: cause-2)"})
	if a.tickFailed(fmt.Errorf("sync: %w", core.ProjectionIntegrityError("projection row out of order"))) {
		t.Fatal("the actor stopped")
	}
	if text := message(); !strings.Contains(text, "projection row out of order") || strings.Contains(text, "unreachable after") || strings.Contains(text, "cause-2") {
		t.Errorf("integrity failure after a deferred restart: %q", text)
	}
	clock(2*workerRestartCooldown-time.Second, time.Second)
	expect("failed connect after the integrity failure", false, nil, "relay proxy exited", "unreachable after", "cause-2")
	clock(2*workerRestartCooldown, time.Second)
	expect("restart 3", true, []string{"automatic restart 3 in a row (last cause: worker exited: cause-2)", "comes 4 minutes after this one"})

	// Uptime counts on one connection: its first sync starts the clock, and
	// only a sync on the same connection a whole wait later ends the streak.
	// A connection lost without a failed tick (an event sync that fails
	// drops it through dropConnectionAfter) takes its clock with it.
	keeps := func(what string) {
		t.Helper()
		if a.launch.attempted.count != 3 {
			t.Fatalf("%s cleared the streak: %d", what, a.launch.attempted.count)
		}
	}
	wait := 4 * workerRestartCooldown
	connect()
	a.tickSucceeded(tickSync{})
	a.reachableSince = a.reachableSince.Add(-(wait - time.Second))
	a.tickSucceeded(tickSync{})
	keeps("a connection reachable for less than its wait")
	dropConnectionAfter(errors.New("event sync failed"), &a.connection)
	a.reachableSince = a.reachableSince.Add(-time.Hour)
	a.tickSucceeded(tickSync{})
	keeps("a sync with no connection")
	connect()
	a.tickSucceeded(tickSync{})
	keeps("the first sync on a new connection")
	a.reachableSince = a.reachableSince.Add(-(wait - time.Second))
	a.tickSucceeded(tickSync{})
	keeps("a new connection reachable for less than its wait")
	a.reachableSince = a.reachableSince.Add(-time.Second)
	a.tickSucceeded(tickSync{})
	if a.launch.attempted.count != 0 || !a.recoveryDetail.IsZero() {
		t.Fatalf("a worker that stayed up kept its streak: %d, %v", a.launch.attempted.count, a.recoveryDetail)
	}
	stops("cause-3")
	clock(0, workerRestartCooldown)
	if text, restarted := crash("restart after the streak ended"); !restarted || !strings.Contains(text, "confirmed the relay worker had stopped and restarted it") {
		t.Errorf("the streak did not start again: restarted = %v, %q", restarted, text)
	}
	if err := os.Remove(exitPath); err != nil {
		t.Fatal(err)
	}
	clock(workerRestartCooldown, workerRestartCooldown)
	expect("restart of a worker without an exit record", true, []string{"automatic restart 2 in a row (it left no exit record)"})

	// Each restart that lengthens the wait warns. At the ceiling, a restart
	// for the cause the last warning named changes nothing worth a WARN; a new
	// cause warns again.
	warned := func() int {
		return logs.count("WARN", `msg="automatic relay worker recovery needed repeated attempts; backing off"`)
	}
	before := warned()
	// Restarts 2 and 3 of the first streak warned, and restart 2 of the
	// streak that began after the worker stayed up warned again.
	if before != 3 {
		t.Errorf("warnings before the ceiling = %d, want 3", before)
	}
	for streak := uint32(3); streak <= 7; streak++ {
		stops("cause-ceiling")
		clock(a.restartCooldown(), workerRestartCooldown)
		expect(fmt.Sprintf("restart %d", streak), true, []string{fmt.Sprintf("automatic restart %d in a row", streak)})
	}
	if got := warned() - before; got != 4 {
		t.Errorf("restarts 3 to 7 warned %d times, want 4 (not the one at the ceiling)", got)
	}
	if got := logs.count("DEBUG", `msg="automatic relay worker recovery staying at backoff ceiling"`); got != 1 {
		t.Errorf("restarts at the ceiling logged at DEBUG %d times, want 1", got)
	}
	stops("cause-other")
	clock(a.restartCooldown(), workerRestartCooldown)
	expect("restart 8", true, []string{"automatic restart 8 in a row (last cause: worker exited: cause-other)", "comes 30 minutes after this one"})
	if got := warned() - before; got != 5 {
		t.Errorf("a new cause at the ceiling did not warn: %d warnings, want 5", got)
	}

	// A marked startup failure is read on the probe's cadence, long before
	// the restart would be due, and ends recovery.
	cause := "ACP runtime failed: fixture load failure"
	exits(map[string]any{"reason": "worker exited", "harness_startup_failure": map[string]string{"message": cause}})
	clock(workerRestartCooldown, workerRestartCooldown)
	expect("marked startup failure", false, nil)
	failed, err := store.ReadDurableSessionRecord(id)
	if err != nil || failed == nil {
		t.Fatalf("read the session: %v, %v", failed, err)
	}
	if failed.State != core.SessionStateError || failed.LastError == nil || *failed.LastError != cause {
		t.Fatalf("state = %s, last error = %v", failed.State, failed.LastError)
	}
}

func TestMissingWorkspaceActorRetriesUnrecordedLoss(t *testing.T) {
	if !isolatedProjectionChild(t, "MJ_RECOVERY_UNRECORDED_LOSS_CHILD") {
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	smRegisterWithRecoveryTarget(t)
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"rejected", nil},
		{"error", errors.New("recording failed")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, _, _ := smRecoveryActor(t)
			dir := t.TempDir()
			probes := filepath.Join(dir, "probes")
			t.Setenv("MJ_PROBES", probes)
			plan := a.target.WorkerRecovery
			plan.Workspace = &sessiontypes.WorkerWorkspace{Target: core.ManagedWorktreeTargetLocal{}, Directory: filepath.Join(dir, "missing")}
			plan.LivenessProbe = smControlPlan(core.NewCommandSpec("sh", []string{"-c", `echo probe >> "$MJ_PROBES"; echo dead`}))
			calls, finishes := 0, 0
			a.updates.MissingTarget.Set(func(_ context.Context, id string, obs MissingTargetObservation) (bool, func(), error) {
				calls++
				if !obs.WorkspaceMissing || !a.updates.SessionGate.IsBusy(id) {
					t.Errorf("expected workspace loss under recovery admission, got %+v", obs)
				}
				if calls == 1 {
					return false, nil, tc.err
				}
				return true, func() {
					finishes++
					if a.updates.SessionGate.IsBusy(id) || a.targetMissing() {
						t.Error("finish must run after admission release and before terminal publication")
					}
				}, nil
			})
			fail := func() {
				t.Helper()
				if a.tickFailed(NewRelayTransportDead("relay proxy exited")) {
					t.Fatal("actor stopped")
				}
			}
			a.failures = unreachableFailureThreshold - 1
			start := time.Now()
			fail()
			delay := reconnectDelay(a.reconnectDelayBase(), a.failures)
			if calls != 1 || a.targetMissing() || a.schedule.deadline.Before(start.Add(delay)) {
				t.Fatalf("first loss: calls=%d view=%v reconnect in %v, want at least %v", calls, a.viewTx.Borrow().Error, a.schedule.deadline.Sub(start), delay)
			}
			if tc.err != nil {
				if a.probeErrorStreak != 1 || a.recoveryProbeCooledDown() {
					t.Fatal("recording error did not back off the probe")
				}
				fail()
				if calls != 1 || a.targetMissing() {
					t.Fatal("retried loss during probe cooldown")
				}
				a.recoveryClock(0, restartCooldownFor(1))
			} else if !a.lastRecoveryProbe.IsZero() {
				t.Fatal("rejected observation delayed the next probe")
			}
			fail()
			if calls != 2 || finishes != 1 || !a.targetMissing() || smFileLines(t, probes) != 2 {
				t.Fatalf("retry: calls=%d finishes=%d view=%v probes=%d", calls, finishes, a.viewTx.Borrow().Error, smFileLines(t, probes))
			}
		})
	}
}
