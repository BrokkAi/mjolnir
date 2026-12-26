package controller

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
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
		targets.NewIsolatedTest(targets.TestName("controller::tests", t.Name())).IsolatedStore(t.TempDir()).Env(marker, "1").Run(t)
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
		prepared := controller.PrepareWake(ctx, id, executor)
		prepared.Close()
		finished <- prepared.Err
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
	err = controller.UnparkSession(ctx, &admission, id, nil, nil, executor, nil)
	if err == nil || !strings.Contains(err.Error(), "not prepared") {
		t.Fatalf("unprepared Windows wake: %v", err)
	}
	select {
	case <-probe:
		t.Fatal("unprepared wake attempted target work")
	default:
	}
}

// Hard-won: #2185: a woken child's settings were published before its prepared worker replaced the stale one.
func TestWindowsWakePromotesThePreparedWorkerBeforePublishingSettings(t *testing.T) {
	const marker = "MJ_TEST_WINDOWS_WAKE_WORKER_ORDER"
	if os.Getenv(marker) == "" {
		targets.NewIsolatedTest(targets.TestName("controller::tests", t.Name())).IsolatedStore(t.TempDir()).Env(marker, "1").Run(t)
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	const id, parentID = "0123456789abcdef0123456789abcdef", "fedcba9876543210fedcba9876543210"
	ssh := core.SshConnection{Host: "win.test", Os: core.SshHostOsWindows}
	template := core.TargetTemplateSshBare{SSH: ssh, WorkspacePrefix: ".local/share/hel/workspaces"}
	runtime := core.TargetRuntimeSettingsFromTemplate(template)
	config := core.DefaultConfig()
	config.Targets["windows"] = template
	config.Profiles["codex"] = core.NewHarnessProfile(core.HarnessKindCodex, t.TempDir())
	project := `C:\work\repo`
	record := func(id string) core.SessionRecord {
		session := store.CheckpointTestSession(id)
		session.LastProfile, session.HarnessKind = "codex", core.HarnessKindCodex
		session.NativeSessionID = nil
		session.TargetTemplateID, session.TargetRuntime = "windows", &runtime
		session.Target = core.TargetLocatorSshBare{Host: "win.test", Workspace: "workspace/" + id}
		session.ProjectDirectory = &project
		session.NoProjectMemory = true
		return session
	}
	parent, child := record(parentID), record(id)
	requireNoError(t, store.SaveSession(&parent))
	relation := core.SubagentRecord{ChildSessionID: id, ParentSessionID: parentID, TaskName: "test", ProfileID: "codex",
		WorkingDirectory: project, RequestKey: "wake-order", CreatedAt: child.CreatedAt, Kind: core.SubagentKindWorker, InitialPrompt: "test"}
	requireNoError(t, store.RegisterSubagentWithStartup(&child, &relation, nil, nil, nil, false))
	child.State = core.SessionStateParked
	requireNoError(t, store.SaveSession(&child))
	state, err := store.LoadState()
	requireNoError(t, err)
	controller := Controller{Config: config, State: state}

	const publish = "upload private worker file"
	var purposes []string
	refused := errors.New("the target refused the settings")
	executor := &checkpointTestsExecutor{
		execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
			purposes = append(purposes, command.Purpose)
			switch command.Purpose {
			case "detect target platform":
				return core.CommandOutput{Stdout: []byte("AMD64\n")}, nil
			case "inspect worker launch state":
				return core.CommandOutput{Status: 1, Stdout: []byte(core.WindowsHomeEntered + "\r\n")}, nil
			}
			return core.CommandOutput{Stderr: []byte("hel-run-start\n\nhel-run-exit: 0\n")}, nil
		},
		executeWithStdin: func(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
			purposes = append(purposes, command.Purpose)
			if command.Purpose == publish {
				return core.CommandOutput{}, refused
			}
			_, err := io.Copy(io.Discard, input)
			return core.CommandOutput{}, err
		},
	}
	backend, _, err := controller.workerPlacement(context.Background(), id)
	requireNoError(t, err)
	source := filepath.Join(t.TempDir(), "hel.exe")
	requireNoError(t, os.WriteFile(source, []byte(core.WorkerBuildStamp()), 0600))
	workerstaging.PinnedWorkerBinarySources.Set(&workerstaging.WorkerBinarySourceSnapshot{Entries: map[workerstaging.WorkerBinarySourceKey]workerstaging.WorkerBinarySourceResult{
		{Arch: "x86_64", Requirement: workerstaging.WorkerBinaryRequirementWindows}: {Availability: workerstaging.WorkerBinaryAvailabilityLocal{Path: source}},
	}})
	candidate, err := workerstaging.StageWorkerBinaryForUpgrade(executor, &backend, id, workerstaging.WorkerInstallHost{Path: source})
	requireNoError(t, err)
	prepared := &PreparedWorker{Backend: backend, Candidate: candidate}
	defer prepared.Close()
	purposes = nil
	admission := store.SessionAdmission(id)
	defer admission.Release()
	err = controller.UnparkSession(context.Background(), &admission, id, nil, nil, executor, prepared)
	if !errors.Is(err, refused) {
		t.Fatalf("wake: %v after %q", err, purposes)
	}
	promoted := slices.Index(purposes, "install the prepared Mjolnir worker")
	if promoted < 0 || slices.Index(purposes, publish) < promoted {
		t.Fatalf("the settings were due before the prepared worker: %q", purposes)
	}
}
