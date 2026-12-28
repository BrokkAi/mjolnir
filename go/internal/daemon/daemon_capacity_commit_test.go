package daemon

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/profilecatalog"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

type capacityCommitFixture struct {
	state   *RuntimeState
	session core.SessionRecord
	config  core.Config
}

func newCapacityCommitFixture(t *testing.T, phase core.SessionState) *capacityCommitFixture {
	t.Helper()
	return configuredCapacityCommitFixture(t, phase, nil)
}

func configuredCapacityCommitFixture(t *testing.T, phase core.SessionState, configure func(*core.Config, *core.SessionRecord)) *capacityCommitFixture {
	t.Helper()
	supplyLaunchWorker(t)
	installIsolatedWriter(t)
	config := core.DefaultConfig()
	config.Profiles["codex"] = core.NewHarnessProfile(core.HarnessKindCodex, filepath.Join(t.TempDir(), "profile"))
	template := core.TargetTemplateLocalPodman{ContainerTemplate: core.ContainerTemplate{Image: "original", MemoryHardLimit: ptrTo(true)}}
	config.Targets["podman"] = template

	workspace, err := store.CreateWorkspace("Launch admission")
	resumeMust(t, err)
	session := runtimeTestSession("11111111111111111111111111111111", workspace.ID, phase)
	session.TargetTemplateID = "podman"
	runtime := core.TargetRuntimeSettingsFromTemplate(template)
	session.TargetRuntime = &runtime
	session.ResourceAllocation = container(8, 16<<30)
	if phase == core.SessionStateRunning {
		session.Target = podmanSource(session.ID).Target
		session.Subagents = &core.SubagentPolicy{Mode: core.SubagentPolicyMjolnir, Orchestrators: true}
	}
	if configure != nil {
		configure(&config, &session)
	}
	resumeMust(t, config.Save())
	resumeSaveSession(t, &session)
	state := testRuntimeStateFollowingStore(t)
	state.profileCatalog.Set(profilecatalog.NewProfileCatalog(t.Context()))
	target := core.DeploymentCapacityTarget{ID: "local", Host: "local", TargetIDs: []string{"podman"}, Kind: core.DeploymentCapacityKindHost, Local: true}
	probes, _ := async.NewWatch(capacityProbeSet{targets: []core.DeploymentCapacityTarget{target}})
	_, states := async.NewWatch(capacityReadings{"local": capacityReadingOf(target, 64)})
	refresh, _ := async.NewWatch(uint64(0))
	if !state.capacity.Set(capacityFeed{targets: probes.Subscribe(), states: states, refresh: refresh}) {
		t.Fatal("capacity feed already set")
	}
	return &capacityCommitFixture{state, session, config}
}

func (f *capacityCommitFixture) changeImage() error {
	f.config.Targets["podman"] = core.TargetTemplateLocalPodman{ContainerTemplate: core.ContainerTemplate{Image: "replacement", MemoryHardLimit: ptrTo(true)}}
	return f.config.Save()
}

func (f *capacityCommitFixture) loadChangedDestination() (controller.Controller, error) {
	if err := f.changeImage(); err != nil {
		return controller.Controller{}, err
	}
	return controller.ControllerLoad()
}

func (f *capacityCommitFixture) checkRefusal(t *testing.T, err error) {
	t.Helper()
	if refusal, ok := core.RefusalOf(err); !ok || refusal.Kind() != core.RefusalKindPrecondition || !strings.Contains(refusal.Message(), "Target podman configuration changed during launch admission") {
		t.Fatalf("expected a target change refusal, got %v", err)
	}
	if _, ok := f.state.containerAdmission.TryLock(); !ok {
		t.Fatal("admission guard still held")
	}
	f.state.containerAdmission.Unlock()
	if reservations := f.state.containerCapacityReservations(); len(reservations) != 0 {
		t.Fatalf("reservations left: %+v", reservations)
	}
	after, err := store.LoadState()
	resumeMust(t, err)
	intents, err := store.LoadSessionCreateIntents()
	resumeMust(t, err)
	if len(intents) != 0 {
		t.Fatalf("refused launch still recoverable: %+v", intents)
	}
	moves, err := store.LoadMoveOperations()
	resumeMust(t, err)
	record := after.Sessions.GetShared(f.session.ID)
	if after.Sessions.Len() != 1 || record == nil || record.State != f.session.State || len(moves) != 0 {
		t.Fatalf("refusal left %d sessions, record %+v and moves %+v", after.Sessions.Len(), record, moves)
	}
}

func TestOrchestratorConfigChanged(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	f := newCapacityCommitFixture(t, core.SessionStateRunning)
	f.state.controllerLoader = f.loadChangedDestination
	repos := []string{"https://github.com/example/p1.git"}
	request := core.SubagentToolRequest{
		RequestID: "spawn",
		Action: core.SubagentToolActionSpawnOrchestrator{
			TaskName: "orchestrate", Instructions: "coordinate", Target: ptrTo("podman"), Repos: &repos,
		},
	}
	prepared := store.PreparedDelegation{Spawn: &store.PreparedSpawn{ProfileID: "codex"}}
	_, err := f.state.startOrchestratorSession(t.Context(), f.session.ID, request, &prepared)
	f.checkRefusal(t, err)
}

func (f *capacityCommitFixture) resume(ctx context.Context) error {
	return f.state.ResumeSession(ctx, resumeRequest(f.session.ID, f.session.WorkspaceID, "codex", "podman"))
}

func TestRetryConfigChanged(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	f := newCapacityCommitFixture(t, core.SessionStateStartupCleanup)
	const hook = "failed_create_retry_after_capacity"
	root := t.TempDir()
	core.EnableTestHooks()
	t.Setenv("MJ_CHAOS_ISOLATED", "1")
	t.Setenv("MJ_TEST_HOOK", hook)
	t.Setenv("MJ_TEST_HOOK_DIR", root)
	ctx, cancel := context.WithTimeout(t.Context(), daemonTestWait)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- f.resume(ctx) }()
	pollDaemonTest(t, daemonTestWait, "retry admission", func() bool {
		select {
		case err := <-done:
			t.Fatalf("retry ended before capacity hook: %v", err)
		default:
		}
		_, err := os.Stat(filepath.Join(root, hook+".reached"))
		return err == nil
	})
	resumeMust(t, f.changeImage())
	resumeMust(t, os.WriteFile(filepath.Join(root, hook+".continue"), nil, 0600))
	f.checkRefusal(t, <-done)
}

func TestRetryAfterAcceptanceConfigChanged(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	f := newCapacityCommitFixture(t, core.SessionStateError)
	f.state.controllerLoader = func() (controller.Controller, error) {
		record, err := store.ReadDurableSessionRecord(f.session.ID)
		if err != nil {
			return controller.Controller{}, err
		}
		if record.State == core.SessionStateProvisioning {
			return f.loadChangedDestination()
		}
		return controller.ControllerLoad()
	}
	f.checkRefusal(t, f.resume(t.Context()))
}

func checkRetryTargetRemoved(t *testing.T, afterAcceptance bool) {
	t.Helper()
	if !inIsolatedParkedTest(t) {
		return
	}
	f := newCapacityCommitFixture(t, core.SessionStateError)
	f.state.controllerLoader = func() (controller.Controller, error) {
		loaded, err := controller.ControllerLoad()
		if err != nil {
			return controller.Controller{}, err
		}
		record, err := store.ReadDurableSessionRecord(f.session.ID)
		if err != nil {
			return controller.Controller{}, err
		}
		if !afterAcceptance || record.State == core.SessionStateProvisioning {
			delete(loaded.Config.Targets, "podman")
		}
		return loaded, nil
	}
	f.checkRefusal(t, f.resume(t.Context()))
}

func TestRetryTargetRemovedBeforeAcceptance(t *testing.T) {
	checkRetryTargetRemoved(t, false)
}

func TestRetryTargetRemovedAfterAcceptance(t *testing.T) {
	checkRetryTargetRemoved(t, true)
}

func TestResumeConfigChanged(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	f := newCapacityCommitFixture(t, core.SessionStateStopped)
	change := func(context.Context) {
		if err := f.changeImage(); err != nil {
			t.Error(err)
		}
	}
	resumeProvisioningTestHook.Store(&change)
	defer resumeProvisioningTestHook.Store(nil)
	f.checkRefusal(t, f.resume(t.Context()))
}

func TestMoveConfigChanged(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	f := newCapacityCommitFixture(t, core.SessionStateRunning)
	selection := core.MoveSelection{SessionID: f.session.ID, TargetTemplateID: ptrTo("podman"), ProfileID: ptrTo("other")}
	// A missing profile stops the in-place Move at the controller's provider
	// check, past capacity admission, without starting an actual worker.
	request := core.MoveSessionRequest{Preparation: core.MovePreparation{Selection: selection, InPlace: true, OperationID: "in-place"}, ExpectedProvider: core.QuotaProviderOpenAI{}}
	_, err := f.state.MoveSession(t.Context(), request)
	refusal, _ := core.RefusalOf(err)
	if code, _ := refusal.Code(); code != core.MoveProviderChangedCode {
		t.Fatalf("in-place Move did not reach provider check: %v", err)
	}
	f.state.controllerLoader = f.loadChangedDestination
	request.Preparation.InPlace = false
	request.Preparation.OperationID = "resize"
	request.Preparation.Selection.ResourceAllocation = container(4, 8<<30)
	_, err = f.state.MoveSession(t.Context(), request)
	f.checkRefusal(t, err)
}
