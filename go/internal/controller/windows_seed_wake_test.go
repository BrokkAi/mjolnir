package controller

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

func TestWindowsWakePreparesSeedHelperBeforeSessionPermit(t *testing.T) {
	const marker = "MJ_TEST_WINDOWS_WAKE_SEED_PREPARATION"
	if os.Getenv(marker) == "" {
		targets.NewIsolatedTest(targets.TestName("controller::tests", t.Name())).IsolatedStore(t.TempDir()).Env(marker, "1").Run()
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	const id = "0123456789abcdef0123456789abcdef"
	ssh := core.SshConnection{Host: "win.test", Os: core.SshHostOsWindows}
	template := core.TargetTemplateSshBare{SSH: ssh, WorkspacePrefix: ".local/share/hel/workspaces"}
	config := core.DefaultConfig()
	config.Targets["windows"] = template
	session := store.CheckpointTestSession(id)
	session.State = core.SessionStateParked
	session.TargetTemplateID = "windows"
	session.Target = core.TargetLocatorSshBare{Host: "win.test", Workspace: "workspace/" + id}
	session.NoProjectMemory = false
	runtime := core.TargetRuntimeSettingsFromTemplate(template)
	session.TargetRuntime = &runtime
	state := core.NewStateState()
	state.Sessions.Insert(id, session)
	controller := Controller{Config: config, State: state}
	source := filepath.Join(t.TempDir(), "hel.exe")
	if err := os.WriteFile(source, []byte(core.WorkerBuildStamp()), 0600); err != nil {
		t.Fatal(err)
	}
	workerstaging.PinnedWorkerBinarySources.Set(&workerstaging.WorkerBinarySourceSnapshot{Entries: map[workerstaging.WorkerBinarySourceKey]workerstaging.WorkerBinarySourceResult{
		{Arch: "x86_64", Requirement: workerstaging.WorkerBinaryRequirementWindows}: {Availability: workerstaging.WorkerBinaryAvailabilityLocal{Path: source}},
	}})
	owner, err := store.WorkerTestPermit(context.Background(), id, "hold session permit")
	if err != nil || owner == nil {
		t.Fatalf("hold permit: %v", err)
	}
	defer owner.Release()
	probe := make(chan struct{}, 1)
	executor := &checkpointTestsExecutor{execute: func(*core.CommandSpec) (core.CommandOutput, error) {
		probe <- struct{}{}
		return core.CommandOutput{}, errors.New("stop after preparation begins")
	}}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	finished := make(chan error, 1)
	go func() {
		prepared, err := controller.PrepareWindowsWake(ctx, id, executor)
		prepared.Close()
		finished <- err
	}()
	select {
	case <-probe:
	case <-ctx.Done():
		t.Fatal("helper preparation waited for the session permit")
	}
	if err := <-finished; err == nil {
		t.Fatal("preparation error was lost")
	}
	admission := store.SessionAdmission(id)
	defer admission.Release()
	err = controller.UnparkSubagentWorker(ctx, &admission, id, nil, executor, nil)
	if err == nil || !strings.Contains(err.Error(), "not prepared") {
		t.Fatalf("unprepared Windows wake: %v", err)
	}
	select {
	case <-probe:
		t.Fatal("unprepared wake attempted target work")
	default:
	}
}
