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
	"slices"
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
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

// A container upgrade closes its connection to the replacement worker on
// every exit, except when it hands the connection to the session actor.
func TestContainerUpgradeClosesOrHandsOnItsWorkerConnection(t *testing.T) { //nolint:tparallel // the child runs serially with process-global state; only its parent runs subtests in parallel
	const childCase = "MJ_TEST_UPGRADE_CONNECTION_CHILD"
	cases := map[string]upgradeConnectionCase{
		"committed retry, healthy worker":        {},
		"committed retry, failed harness":        {retryFailed: true},
		"committed retry, needs preparation":     {retryFailed: true, needsPreparation: true},
		"committed retry, missing image worker":  {retryFailed: true, missingImage: true},
		"committed retry, stop fails":            {retryFailed: true, stopFails: true},
		"committed retry, unserved root":         {retryFailed: true, unserved: true},
		"committed retry, private stop fails":    {retryFailed: true, unserved: true, directStopFails: true},
		"no reservation, harness fails":          {harnessFails: true},
		"no reservation, finishing record fails": {finishFails: true},
		"reserved, replacement fails":            {reserved: true, replacementFails: true},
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
	target := upgradeConnectionTarget(t, true)
	manager, handle := startUpgradeSessionActor(ctx, t, target)
	admission := store.SessionAdmission(session.ID)
	defer admission.Release()
	lease, reserved, err := idleWorkspaceLeaseAcquireForReplacement(ctx, &admission, handle, session.HarnessKind, core.WorkerReplacementOther)
	requireNoError(t, err)
	if !reserved {
		t.Fatal("the idle worker was not reserved")
	}
	requireNoError(t, manager.Shutdown.Shutdown(ctx))
	replacement, err := sessionruntime.ConnectCommand(ctx, &target.Spec, session.ID)
	requireNoError(t, err)
	lease.finishReplacement(*replacement)
	requireRelayProxiesEnded(t)
}

type upgradeConnectionCase struct {
	replacementFails bool
	reserved         bool // The source worker is reserved while idle, so there is a lease.
	retryFailed      bool // A previous boot failed, but the next boot will succeed.
	needsPreparation bool
	missingImage     bool
	stopFails        bool
	// The retained root's worker answers status 78 to every installed control,
	// so the replacement's private pin must run them directly.
	unserved        bool
	directStopFails bool
	harnessFails    bool // The replacement's harness never becomes ready.
	finishFails     bool // The store refuses to finish the worker restart.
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
	target := upgradeConnectionTarget(t, tc.reserved)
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
	if !tc.reserved {
		controller.Config = launchRegistrationConfig(t)
	}
	record := controller.State.Sessions.GetMut(id)
	plan := targets.ContainerUpgradeTestPlan(id)
	plan.SourceID = fixtureEngineID
	plan.ControlStateRestored = !tc.reserved
	_, err = store.BeginContainerUpgrade(id, plan.OperationID, new(atomic.Bool), plan, nil)
	requireNoError(t, err)
	if !tc.reserved {
		committed, err := store.TryCommitContainerUpgrade(id, plan.OperationID, nil)
		requireNoError(t, err)
		if !committed.IsCommitted() {
			t.Fatal("the upgrade did not commit")
		}
	}
	backend, err := targets.BackendLocator(record.Target, record, &controller.Config)
	requireNoError(t, err)
	workerRoot, err := core.WorkerRoot(&backend, id)
	requireNoError(t, err)
	admission := store.SessionAdmission(id)
	defer admission.Release()

	preparation := filepath.Join(target.Spec.Env[core.LeasedRelayRoot], "preparation.json")
	if tc.harnessFails || tc.retryFailed {
		failed, err := core.SerdeJSON(core.HarnessPreparationFailed{Step: "prepare", Error: "broken harness", AtMs: 1})
		requireNoError(t, err)
		requireNoError(t, os.WriteFile(preparation, failed, 0o666))
	}
	if tc.retryFailed || tc.finishFails {
		owner, err := store.WorkerPermitAcquire(ctx, id, &admission)
		requireNoError(t, err)
		requireNoError(t, owner.BeginRestart(owner.Scope(ctx), record.Target, ""))
		owner.Release()
	}
	if tc.finishFails {
		db, err := store.OpenConnection(store.DatabasePath())
		requireNoError(t, err)
		_, err = db.Exec(`CREATE TRIGGER refuse_finish BEFORE DELETE ON worker_restart_intents BEGIN SELECT RAISE(ABORT, 'injected'); END`)
		requireNoError(t, err)
		requireNoError(t, db.Close())
	}

	// Without a reservation the replacement already exists: this is the
	// upgrade that a restarted daemon recovers.
	replaced := !tc.reserved
	var actions []string
	alive := !tc.harnessFails
	var stopped bool
	var candidatePath string
	direct := func(command *core.CommandSpec, subcommand string) error {
		want := []string{candidatePath, "worker", subcommand, "--root", workerRoot}
		if n := len(command.Args); n < len(want) || !slices.Equal(command.Args[n-len(want):], want) {
			t.Errorf("%s ran %v, want it to end with %v", command.Purpose, command.Args, want)
			return errors.New("not the private candidate's direct command")
		}
		return nil
	}
	engine := &checkpointTestsExecutor{}
	engine.execute = func(command *core.CommandSpec) (core.CommandOutput, error) {
		switch command.Purpose {
		case "read the container image's worker build":
			return core.CommandOutput{Stdout: []byte("absent\n")}, nil
		case "inspect worker launch state":
			return core.CommandOutput{Status: 1, Stdout: []byte("absent\n")}, nil
		case "link image worker and collect store", "link shared Mjolnir worker into session", "install the prepared Mjolnir control worker":
			if candidatePath != "" {
				t.Errorf("%s: unexpected worker staging after the private candidate", command.Purpose)
				return core.CommandOutput{}, errors.New("unexpected worker staging")
			}
		case "install the prepared Mjolnir worker":
			if tc.unserved {
				actions = append(actions, "promote")
			}
		case "stop Mjolnir worker daemon":
			if tc.unserved {
				actions = append(actions, "installed stop 78")
				return core.CommandOutput{Status: targets.WorkerControlUnstagedStatus}, nil
			}
			actions = append(actions, "stop")
			if tc.stopFails {
				return core.CommandOutput{}, errors.New("injected stop failure")
			}
			alive = tc.reserved // The reserved case stops the source worker only.
		case "start detached Mjolnir worker":
			actions = append(actions, "start")
			alive = true
			if tc.retryFailed {
				return core.CommandOutput{}, os.Remove(preparation)
			}
		case "stop failed replacement worker":
			actions = append(actions, "direct stop")
			if err := direct(command, "stop"); err != nil {
				return core.CommandOutput{}, err
			}
			if tc.directStopFails {
				return core.CommandOutput{Status: 1, Stderr: []byte("injected direct stop failure")}, nil
			}
			stopped, alive = true, false
		case "probe Mjolnir worker daemon liveness", "probe replacement worker liveness":
			if command.Purpose == "probe replacement worker liveness" {
				actions = append(actions, "direct probe")
				if err := direct(command, "liveness"); err != nil {
					return core.CommandOutput{}, err
				}
			} else if tc.unserved && !stopped {
				actions = append(actions, "probe 78")
				return core.CommandOutput{Status: targets.WorkerControlUnstagedStatus}, nil
			}
			if !alive {
				return core.CommandOutput{Stdout: []byte("dead\n")}, nil
			}
			return core.CommandOutput{Stdout: []byte("alive\n")}, nil
		}
		container := plan.SourceID
		if replaced {
			container = strings.Repeat("b", 64)
		}
		if command.Purpose == "check for Mjolnir session container" {
			return podmanListingWithID(t, id, id, "running", container), nil
		}
		if !strings.HasPrefix(command.Purpose, "inspect ") {
			return core.CommandOutput{}, nil
		}
		labels := map[string]string{"dev.mj.managed": "true", "dev.mj.session": id}
		if replaced {
			labels["dev.mj.container-upgrade"] = plan.OperationID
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
		if tc.replacementFails {
			plan.PreparedImage = nil
		} else {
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
	executor := newFenceFixtureExecutor(t, engine)
	replacement := LifecycleWorker{Request: errors.New("prepare replacement worker")}
	if !tc.needsPreparation {
		replacement.Prepared = &PreparedWorker{Backend: backend, ImageWorker: tc.missingImage}
	}
	if tc.unserved {
		candidate, err := workerstaging.StageWorkerBinaryForUpgrade(executor, &backend, id, workerstaging.WorkerInstallImage{})
		requireNoError(t, err)
		replacement.Prepared.Candidate = candidate
		defer replacement.Prepared.Close()
		candidatePath, err = candidate.Executable()
		requireNoError(t, err)
	}
	envID, err := store.AdmitEnvironmentWorkerID(id, record.Target)
	requireNoError(t, err)
	cache := workerstaging.CatalogCacheFor(&backend)
	cache.WithEnvironment(envID).Store("profile", "key", "source")
	var upgraded bool
	// An attempt gives way to a sync that is running.
	for !upgraded && err == nil && ctx.Err() == nil {
		upgraded, err = controller.upgradeContainerWorkerAttempt(ctx, &admission, record, record.Target, &backend, workerRoot, &target.Spec, &plan, true, executor, control, commit, replacement)
	}
	if _, hit := cache.Load("profile", "key"); hit != (!tc.reserved || tc.replacementFails) {
		t.Fatalf("catalog cache hit = %v after replacement attempt (err = %v)", hit, err)
	}
	var wantActions []string
	switch {
	case tc.replacementFails:
		if upgraded || err == nil || !strings.Contains(err.Error(), "container image has not been prepared") {
			t.Fatalf("expected replacement failure, got %v, %v", upgraded, err)
		}
	case tc.needsPreparation || tc.missingImage:
		if upgraded || !errors.Is(err, replacement.Request) {
			t.Fatalf("the upgrade returned %v, %v; want the preparation request", upgraded, err)
		}
	case tc.stopFails:
		wantActions = []string{"stop"}
		if upgraded || err == nil || !strings.Contains(err.Error(), "injected stop failure") {
			t.Fatalf("the upgrade returned %v, %v; want the stop failure", upgraded, err)
		}
	case tc.directStopFails:
		wantActions = []string{"probe 78", "direct probe", "installed stop 78", "direct stop"}
		if upgraded || err == nil || !strings.Contains(err.Error(), "injected direct stop failure") {
			t.Fatalf("the upgrade returned %v, %v; want the direct stop failure", upgraded, err)
		}
	case tc.harnessFails:
		wantActions = []string{"start"}
		if err == nil || !strings.Contains(err.Error(), "broken harness") {
			t.Fatalf("the upgrade returned %v, %v; want the harness failure", upgraded, err)
		}
	case tc.finishFails:
		if err == nil || !strings.Contains(err.Error(), "injected") {
			t.Fatalf("the upgrade returned %v, %v; want the store failure", upgraded, err)
		}
	case err != nil || !upgraded:
		t.Fatalf("the upgrade returned %v, %v", upgraded, err)
	case tc.unserved:
		wantActions = []string{"probe 78", "direct probe", "installed stop 78", "direct stop", "promote", "start"}
	case tc.retryFailed:
		wantActions = []string{"stop", "start"}
	}
	if !tc.reserved && !slices.Equal(actions, wantActions) {
		t.Fatalf("replacement worker actions = %v, want %v", actions, wantActions)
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

// upgradeConnectionTarget returns a stand-in relay. Only the latch relay
// grants an idle reservation, and only the leased relay reports a failed
// harness.
func upgradeConnectionTarget(t *testing.T, reservable bool) sessiontypes.RelaySessionTarget {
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
	target.Spec.Env[core.RelaySessionConfigured] = "1"
	return target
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
