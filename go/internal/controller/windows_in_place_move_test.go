package controller

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

// windowsInPlaceMoveFixture is a live session with project memory on a Windows
// host reached over SSH, and an unfenced in-place Move of it.
func windowsInPlaceMoveFixture(t *testing.T) (Controller, core.MoveOperation, core.TargetsTargetLocator, string) {
	t.Helper()
	installIsolatedWriter(t)
	const id = "0123456789abcdef0123456789abcdef"
	template := core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "win.test", Os: core.SshHostOsWindows}, WorkspacePrefix: ".local/share/hel/workspaces"}
	runtime := core.TargetRuntimeSettingsFromTemplate(template)
	config := core.DefaultConfig()
	config.Targets["windows"] = template
	config.Profiles["codex"] = loggedInCodexProfile(t, t.TempDir())
	project := `C:\work\repo`
	session := store.CheckpointTestSession(id)
	session.TargetTemplateID, session.TargetRuntime = "windows", &runtime
	session.Target = core.TargetLocatorSshBare{Host: "win.test", Workspace: "workspace/" + id}
	session.ProjectDirectory = &project
	session.NoProjectMemory = false
	requireNoError(t, store.SaveSession(&session))
	state, err := store.LoadState()
	requireNoError(t, err)
	controller := Controller{Config: config, State: state}
	backend, root, err := controller.workerPlacement(context.Background(), id)
	requireNoError(t, err)
	operation := core.MoveOperation{
		OperationID: "move-windows-in-place",
		InPlace:     true,
		InPlaceState: core.InPlaceMoveState{
			Kind: core.InPlaceMoveStateUnfenced,
		},
		Selection: core.MoveSelection{SessionID: id},
	}
	return controller, operation, backend, root
}

// A Windows in-place Move needs its project memory helper published before the
// session permit, so the Move asks its lifecycle for it before it touches the
// source (#1794).
func TestWindowsInPlaceMoveAsksForItsMemoryHelperBeforeTouchingTheSource(t *testing.T) {
	const marker = "MJ_TEST_WINDOWS_IN_PLACE_MOVE_SEED_REQUEST"
	if os.Getenv(marker) == "" {
		targets.NewIsolatedTest(targets.TestName("controller::tests", t.Name())).IsolatedStore(t.TempDir()).Env(marker, "1").Run(t)
		return
	}
	controller, operation, backend, _ := windowsInPlaceMoveFixture(t)
	id := operation.Selection.SessionID
	admission := store.SessionAdmission(id)
	defer admission.Release()
	asked := errors.New("the lifecycle prepares the helper")
	failed := errors.New("the helper could not be published")
	for _, tc := range []struct {
		name   string
		worker LifecycleWorker
		want   error
	}{
		{"not prepared yet", LifecycleWorker{Request: asked}, asked},
		{"preparation failed", LifecycleWorker{Request: asked, Prepared: &PreparedWorker{Err: failed}}, failed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// No relay or session manager exists: the Move must stop first.
			err := controller.ExecuteMove(t.Context(), &admission, &operation, nil, core.ProcessExecutor{}, nil, MoveSourceRelay{}, tc.worker)
			if !errors.Is(err, tc.want) {
				t.Fatalf("ExecuteMove = %v, want %v", err, tc.want)
			}
		})
	}
	// Prepared for this placement, the Move hands the helper on to staging.
	helper := filepath.Join(t.TempDir(), "hel.exe")
	requireNoError(t, os.WriteFile(helper, []byte(core.WorkerBuildStamp()), 0o600))
	seed, err := workerstaging.NewWindowsStoreRunnerReadOnly(core.ProcessExecutor{}, &backend, helper)
	requireNoError(t, err)
	got, err := controller.inPlaceMemorySeed(&operation, LifecycleWorker{Prepared: &PreparedWorker{Backend: backend, Seed: seed}})
	if err != nil || got != seed {
		t.Fatalf("prepared helper = %v, %v", got, err)
	}
}

// Staging the reload candidate of a Windows session with project memory fails
// without the prepared helper, and goes on to the target with it (Gap A of
// #1794).
func TestWindowsInPlaceReloadStagesWithThePreparedMemoryHelper(t *testing.T) {
	const marker = "MJ_TEST_WINDOWS_IN_PLACE_RELOAD_SEED"
	if os.Getenv(marker) == "" {
		targets.NewIsolatedTest(targets.TestName("controller::tests", t.Name())).IsolatedStore(t.TempDir()).Env(marker, "1").Run(t)
		return
	}
	controller, operation, backend, root := windowsInPlaceMoveFixture(t)
	id := operation.Selection.SessionID
	reached := errors.New("staging reached the target")
	executor := &checkpointTestsExecutor{execute: func(*core.CommandSpec) (core.CommandOutput, error) {
		return core.CommandOutput{}, reached
	}}
	helper := filepath.Join(t.TempDir(), "hel.exe")
	requireNoError(t, os.WriteFile(helper, []byte(core.WorkerBuildStamp()), 0o600))
	seed, err := workerstaging.NewWindowsStoreRunnerReadOnly(executor, &backend, helper)
	requireNoError(t, err)
	previous := *controller.State.Sessions.GetShared(id)
	reload := func(seed *workerstaging.WindowsStoreRunner) error {
		state := &inPlacePostHoldState{id: id, expectedStoreID: "store", protocolVersion: core.RelayProtocolVersion, memorySeed: seed}
		var candidate *string
		state.candidateID = &candidate
		return store.WorkerTestScope(t.Context(), id, func(ctx context.Context) error {
			return controller.executeInPlaceReload(ctx, &operation, executor, nil, state, &previous, &backend, root)
		})
	}
	if err := reload(nil); !errors.Is(err, workerstaging.ErrWindowsWorkerNeedsPreparation) {
		t.Fatalf("without the helper: %v", err)
	}
	if err := reload(seed); errors.Is(err, workerstaging.ErrWindowsWorkerNeedsPreparation) || err == nil {
		t.Fatalf("with the helper: %v", err)
	}
}
