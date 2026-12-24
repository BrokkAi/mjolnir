// Go-only: which side closes the worker connection that a container upgrade
// opens to the replacement container.

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
)

// A container upgrade closes its connection to the replacement worker on
// every exit, except when it hands the connection to the session actor.
func TestContainerUpgradeClosesOrHandsOnItsWorkerConnection(t *testing.T) { //nolint:tparallel // the child runs serially with process-global state; only its parent runs subtests in parallel
	const childCase = "MJ_TEST_UPGRADE_CONNECTION_CHILD"
	cases := map[string]upgradeConnectionCase{
		"no reservation":                         {},
		"no reservation, harness fails":          {harnessFails: true},
		"no reservation, finishing record fails": {finishFails: true},
		"reserved":                               {reserved: true},
		"reserved, finishing record fails":       {reserved: true, finishFails: true},
	}
	if name, child := os.LookupEnv(childCase); child {
		checkUpgradeConnection(t, cases[name])
		return
	}
	t.Parallel()
	for name := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			directory := t.TempDir()
			runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName("controller::session_runtime_tests", "TestContainerUpgradeClosesOrHandsOnItsWorkerConnection")).
				Env(childCase, name).
				Env("MJ_DATA_DIR", directory).
				Env("MJ_CONFIG_DIR", filepath.Join(directory, "config")))
		})
	}
}

// A session actor can stop between the idle reservation and the handoff. The
// connection it no longer takes must not outlive the lease.
func TestFinishedReplacementClosesItsConnectionWhenTheActorHasStopped(t *testing.T) {
	const child = "MJ_TEST_STOPPED_ACTOR_CONNECTION_CHILD"
	if _, isChild := os.LookupEnv(child); !isChild {
		directory := t.TempDir()
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName("controller::session_runtime_tests", t.Name())).
			Env(child, "1").
			Env("MJ_DATA_DIR", directory).
			Env("MJ_CONFIG_DIR", filepath.Join(directory, "config")))
		return
	}
	defer debug.SetGCPercent(debug.SetGCPercent(-1))
	installIsolatedWriter(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	session := store.CheckpointTestSession(core.LatchRelaySession)
	requireNoError(t, store.SaveSession(&session))
	target, starts := upgradeConnectionTarget(t, true)
	manager, handle := startUpgradeSessionActor(ctx, t, target)
	admission := store.SessionAdmission(session.ID)
	defer admission.Release()
	lease, reserved, err := idleWorkspaceLeaseAcquireForReplacement(ctx, &admission, handle, session.HarnessKind, core.WorkerReplacementOther)
	requireNoError(t, err)
	if !reserved {
		t.Fatal("the idle worker was not reserved")
	}
	killStandInRelays(t, starts)
	requireNoError(t, manager.Shutdown.Shutdown(ctx))
	replacement, err := sessionruntime.ConnectCommand(ctx, &target.Spec, session.ID)
	requireNoError(t, err)
	lease.finishReplacement(*replacement)
	requireRelayProxiesEnded(t)
}

type upgradeConnectionCase struct {
	reserved     bool // The source worker is reserved while idle, so there is a lease.
	harnessFails bool // The replacement's harness never becomes ready.
	finishFails  bool // The store refuses to finish the worker restart.
}

func checkUpgradeConnection(t *testing.T, tc upgradeConnectionCase) {
	// A collected connection ends its proxy too, which would hide a leak.
	defer debug.SetGCPercent(debug.SetGCPercent(-1))
	installIsolatedWriter(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	id := core.LeasedRelaySession
	if tc.reserved {
		id = core.LatchRelaySession
		session := store.CheckpointTestSession(id)
		requireNoError(t, store.SaveSession(&session))
	} else {
		sessionruntime.RegisterLeasedRelaySession()
	}
	target, starts := upgradeConnectionTarget(t, tc.reserved)
	name, err := core.ResourceName(id)
	requireNoError(t, err)
	saved, err := store.ReadDurableSessionRecord(id)
	requireNoError(t, err)
	saved.State = core.SessionStateRunning
	saved.Target = core.TargetLocatorLocalPodman{ContainerID: name, WorkspaceStorage: core.PodmanWorkspaceLocatorVolume{Name: name + "-workspace"}}
	settings := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateLocalPodman{})
	saved.TargetRuntime = &settings
	requireNoError(t, store.SaveSession(saved))
	controller, err := ControllerLoad()
	requireNoError(t, err)
	record := controller.State.Sessions.GetMut(id)
	plan := targets.ContainerUpgradeTestPlan(id)
	_, err = store.BeginContainerUpgrade(id, plan.OperationID, new(atomic.Bool), plan, nil)
	requireNoError(t, err)
	backend, err := targets.BackendLocator(record.Target, record, &controller.Config)
	requireNoError(t, err)
	workerRoot, err := core.WorkerRoot(&backend, id)
	requireNoError(t, err)
	admission := store.SessionAdmission(id)
	defer admission.Release()

	if tc.harnessFails {
		failed, err := core.SerdeJSON(core.HarnessPreparationFailed{Step: "prepare", Error: "broken harness", AtMs: 1})
		requireNoError(t, err)
		requireNoError(t, os.WriteFile(filepath.Join(target.Spec.Env[core.LeasedRelayRoot], "preparation.json"), failed, 0o666))
	}
	if tc.finishFails {
		owner, err := store.WorkerPermitAcquire(ctx, id, &admission)
		requireNoError(t, err)
		requireNoError(t, owner.BeginRestart(owner.Scope(ctx), record.Target, ""))
		owner.Release()
		db, err := store.OpenConnection(store.DatabasePath())
		requireNoError(t, err)
		_, err = db.Exec(`CREATE TRIGGER refuse_finish BEFORE DELETE ON worker_restart_intents BEGIN SELECT RAISE(ABORT, 'injected'); END`)
		requireNoError(t, err)
		requireNoError(t, db.Close())
	}

	// Without a reservation the replacement already exists: this is the
	// upgrade that a restarted daemon recovers.
	replaced := !tc.reserved
	engine := &checkpointTestsExecutor{}
	engine.execute = func(command *core.CommandSpec) (core.CommandOutput, error) {
		if command.Purpose == "probe Mjolnir worker daemon liveness" {
			return core.CommandOutput{Stdout: []byte("alive\n")}, nil
		}
		if !strings.HasPrefix(command.Purpose, "inspect ") {
			return core.CommandOutput{}, nil
		}
		labels := map[string]string{"dev.mj.managed": "true", "dev.mj.session": id}
		container := plan.SourceID
		if replaced {
			labels["dev.mj.container-upgrade"] = plan.OperationID
			container = "replacement"
		}
		output, err := json.Marshal([]map[string]any{{
			"Id": container, "Name": name, "Image": "sha256:source", "ImageName": "session-base",
			"Config":     map[string]any{"Image": "session-base", "Labels": labels},
			"HostConfig": map[string]any{}, "Mounts": []any{},
			"State": map[string]any{"Running": true, "Status": "running"},
		}})
		return core.CommandOutput{Stdout: output}, err
	}
	commit := func() (bool, error) {
		if !replaced {
			// Replacing the container ends every process in the old one.
			killStandInRelays(t, starts)
			replaced = true
		}
		return true, nil
	}

	var control *sessionruntime.SessionManagerControl
	var manager *sessionruntime.SessionManagerChannels
	var handle *sessionruntime.ManagedSessionHandle
	var before uint64
	if tc.reserved {
		manager, handle = startUpgradeSessionActor(ctx, t, target)
		control = &manager.Control
		before = handle.CurrentView().ConnectionGeneration
	}
	upgraded, err := controller.upgradeContainerWorkerAttempt(ctx, &admission, record, record.Target, &backend, workerRoot, &target.Spec, &plan, true, engine, control, commit,
		LifecycleWorker{Prepared: &PreparedWorker{Backend: backend, ImageWorker: true}, Request: errors.New("the test already prepared a worker")})
	switch {
	case tc.harnessFails:
		if err == nil || !strings.Contains(err.Error(), "broken harness") {
			t.Fatalf("the upgrade returned %v, %v; want the harness failure", upgraded, err)
		}
	case tc.finishFails:
		if err == nil || !strings.Contains(err.Error(), "injected") {
			t.Fatalf("the upgrade returned %v, %v; want the store failure", upgraded, err)
		}
	case err != nil || !upgraded:
		t.Fatalf("the upgrade returned %v, %v", upgraded, err)
	}
	if tc.reserved {
		if err == nil {
			// The actor keeps the connection it was handed: a closed one
			// would make it reconnect, which starts another generation.
			for range 2 {
				requireNoError(t, handle.SyncNow(ctx))
				if view := handle.CurrentView(); !view.Connected || view.ConnectionGeneration != before+1 {
					t.Fatalf("connected = %v, generation = %d after handing on generation %d", view.Connected, view.ConnectionGeneration, before+1)
				}
			}
		}
		requireNoError(t, manager.Shutdown.Shutdown(ctx))
	}
	requireRelayProxiesEnded(t)
}

// upgradeConnectionTarget returns a stand-in relay and the file that lists
// the process IDs it has started. Only the latch relay grants an idle
// reservation, and only the leased relay reports a failed harness.
func upgradeConnectionTarget(t *testing.T, reservable bool) (sessiontypes.RelaySessionTarget, string) {
	t.Helper()
	directory := t.TempDir()
	var target sessiontypes.RelaySessionTarget
	if reservable {
		root := filepath.Join(directory, core.LatchRelaySession)
		requireNoError(t, os.Mkdir(root, 0o777))
		target = LatchRelayTarget(root, nil, ReleaseSupportSupported, false)
		target.Spec.Env[core.LatchRelayMaxProtocol] = strconv.FormatUint(uint64(core.RelayProtocolVersion), 10)
	} else {
		root := filepath.Join(directory, core.LeasedRelaySession)
		requireNoError(t, os.Mkdir(root, 0o777))
		seed, err := worker.DurableRelayOpen(root, core.LeasedRelaySession, "1.0.0")
		requireNoError(t, err)
		recordLatchSessionOpened(t, seed, "native")
		recordLatchSessionUpdate(t, seed, `{"sessionUpdate":"session_info_update","_meta":{"goal":null,"execution":{"version":1,"status":"idle"}}}`)
		seed.Shutdown()
		requireNoError(t, os.WriteFile(filepath.Join(root, "report-acp-ready"), nil, 0o666))
		target = sessionruntime.LeasedRelayTarget(root)
	}
	starts := filepath.Join(directory, "starts")
	target.Spec.Env[core.RelaySessionConfigured] = "1"
	target.Spec.Env[core.StandInRelayStarts] = starts
	return target, starts
}

func startUpgradeSessionActor(ctx context.Context, t *testing.T, target sessiontypes.RelaySessionTarget) (*sessionruntime.SessionManagerChannels, *sessionruntime.ManagedSessionHandle) {
	t.Helper()
	manager, err := sessionruntime.SpawnSessionManager(ctx)
	requireNoError(t, err)
	requireNoError(t, manager.Targets.Send([]sessiontypes.RelaySessionTarget{target}))
	handle, err := manager.Control.WaitForSession(ctx, target.SessionID, time.Minute)
	requireNoError(t, err)
	requireNoError(t, handle.SyncNow(ctx))
	return manager, handle
}

func killStandInRelays(t *testing.T, starts string) {
	t.Helper()
	started, err := os.ReadFile(starts)
	requireNoError(t, err)
	for _, line := range strings.Fields(string(started)) {
		pid, err := strconv.Atoi(line)
		requireNoError(t, err)
		// A stand-in that has already ended is as good as killed.
		if process, err := os.FindProcess(pid); err == nil {
			_ = process.Kill()
		}
	}
}

// requireRelayProxiesEnded fails when a connection was left open: its relay
// proxy keeps running. Turn garbage collection off first, because collecting
// a connection ends its proxy too.
func requireRelayProxiesEnded(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := sessionruntime.RelayProxiesEndedForTest(ctx); err != nil {
		t.Errorf("a worker connection was left open: %v", err)
	}
}
