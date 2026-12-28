package daemon

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

func TestWindowsCreateInventoryIncludesProspectiveOwnedHost(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	workspace, err := store.CreateWorkspace("Windows create destinations")
	if err != nil {
		t.Fatal(err)
	}
	config := core.DefaultConfig()
	config.Targets["winbox"] = core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "new.test", Os: core.SshHostOsWindows}, Permissions: core.PermissionModeGuardian, WorkspacePrefix: ".local/share/hel/workspaces"}
	if err := config.Save(); err != nil {
		t.Fatal(err)
	}
	for _, hasOldHost := range []bool{false, true} {
		id := "create-without-old-host"
		if hasOldHost {
			id = "create-with-old-host"
		}
		session := runtimeTestSession(id, workspace.ID, core.SessionStateProvisioning)
		session.TargetTemplateID = "winbox"
		if hasOldHost {
			session.Target = core.TargetLocatorSshBare{Host: "old.test", Workspace: `.local\share\hel\workspaces\` + id}
			old := core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "old.test", Os: core.SshHostOsWindows}}
			runtime := core.TargetRuntimeSettingsFromTemplate(old)
			session.TargetRuntime = &runtime
		}
		if err := store.SaveNewSession(&session, nil, nil, false); err != nil {
			t.Fatal(err)
		}
		hosts, err := windowsCreateHosts(t.Context(), id)
		if err != nil {
			t.Fatal(err)
		}
		if hosts.prospective == nil || hosts.prospective.SSH.Destination != "new.test" {
			t.Fatalf("old=%v: prospective=%+v", hasOldHost, hosts.prospective)
		}
		if hasOldHost && (len(hosts.recorded) != 1 || hosts.recorded[0].SSH.Destination != "old.test") {
			t.Fatalf("recorded hosts=%+v", hosts.recorded)
		}
		if !hasOldHost && len(hosts.recorded) != 0 {
			t.Fatalf("unexpected recorded hosts=%+v", hosts.recorded)
		}
		if _, err := loadPreparedCreateController(t.Context(), id, hosts); err != nil {
			t.Fatalf("prepared host rejected: %v", err)
		}
		config.Targets["winbox"] = core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "repointed.test", Os: core.SshHostOsWindows}, Permissions: core.PermissionModeGuardian, WorkspacePrefix: ".local/share/hel/workspaces"}
		if err := config.Save(); err != nil {
			t.Fatal(err)
		}
		if _, err := loadPreparedCreateController(t.Context(), id, hosts); !errors.Is(err, errWindowsCreateDestinationChanged) {
			t.Fatalf("repointed host: %v", err)
		}
		config.Targets["winbox"] = core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "new.test", Os: core.SshHostOsWindows}, Permissions: core.PermissionModeGuardian, WorkspacePrefix: ".local/share/hel/workspaces"}
		if err := config.Save(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestFailedLaunchRequestValidationPrecedesPreparation(t *testing.T) {
	record := core.SessionRecord{WorkspaceID: "workspace", LastProfile: "profile", TargetTemplateID: "target"}
	request := client.ResumeSessionRequest{WorkspaceID: "workspace", ProfileID: "profile", TargetTemplateID: "different"}
	if err := validateFailedLaunchRequest(request, &record); err == nil {
		t.Fatal("changed target was accepted")
	}
}

type pausedWindowsCleanupProbe struct {
	core.ProcessExecutor
	entered chan struct{}
	release chan struct{}
}

type failedWindowsCleanupProbe struct {
	core.ProcessExecutor
	err       error
	cancelled bool
}

func (e *failedWindowsCleanupProbe) Execute(*core.CommandSpec) (core.CommandOutput, error) {
	return core.CommandOutput{}, e.err
}

func (e *failedWindowsCleanupProbe) CancellationRequested() bool { return e.cancelled }

func TestWindowsCleanupPreparationLogsOnlyUnexpectedFailure(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	defer slog.SetDefault(previous)
	locator := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: &core.SshTarget{Destination: "test", Os: core.SshHostOsWindows}}
	for _, tc := range []struct {
		name      string
		failure   error
		want      error
		cancelled bool
		warn      bool
	}{
		{"context", context.Canceled, context.Canceled, false, false},
		{"executor", core.ErrOperationCancelled, core.ErrOperationCancelled, false, false},
		{"flag", errors.New("interrupted command"), core.ErrOperationCancelled, true, false},
		{"unreachable", errors.New("host unreachable"), nil, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs.Reset()
			err := prepareWindowsCleanupHostsUsing(t.Context(), []core.TargetsTargetLocator{locator}, &failedWindowsCleanupProbe{err: tc.failure, cancelled: tc.cancelled})
			if tc.warn && err != nil {
				t.Fatalf("best-effort host failure: %v", err)
			}
			if !tc.warn && !errors.Is(err, tc.want) {
				t.Fatalf("cancellation: %v", err)
			}
			if got := strings.Contains(logs.String(), "level=WARN"); got != tc.warn {
				t.Fatalf("warnings: %s", logs.String())
			}
		})
	}
}

func TestWindowsCleanupInventoryUsesRecordedHost(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	workspace, err := store.CreateWorkspace("Recorded cleanup host")
	if err != nil {
		t.Fatal(err)
	}
	session := runtimeTestSession("recorded-cleanup-host", workspace.ID, core.SessionStateRunning)
	session.TargetTemplateID = "winbox"
	session.Target = core.TargetLocatorSshBare{Host: "original.test", Workspace: `.local\share\hel\workspaces\` + session.ID}
	original := core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "original.test", Os: core.SshHostOsWindows}, WorkspacePrefix: ".local/share/hel/workspaces"}
	runtime := core.TargetRuntimeSettingsFromTemplate(original)
	session.TargetRuntime = &runtime
	project := `C:\repo`
	session.ProjectDirectory = &project
	if err := store.SaveSession(&session); err != nil {
		t.Fatal(err)
	}
	for _, removed := range []bool{false, true} {
		config := core.DefaultConfig()
		if !removed {
			config.Targets["winbox"] = core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "other.test", Os: core.SshHostOsWindows}, Permissions: core.PermissionModeGuardian, WorkspacePrefix: ".local/share/hel/workspaces"}
		}
		if err := config.Save(); err != nil {
			t.Fatal(err)
		}
		hosts, err := windowsCleanupHosts(t.Context(), session.ID)
		if err != nil || len(hosts) != 1 || hosts[0].SSH == nil || hosts[0].SSH.Destination != "original.test" {
			t.Fatalf("removed=%v hosts=%+v err=%v", removed, hosts, err)
		}
	}
	// Leave only the physical inventory, without a launch record.
	movesMust(t, store.RetireTestHarness(session.ID))
	env, err := store.SessionEnvironment(session.ID)
	movesMust(t, err)
	_, _, err = store.BeginEnvironmentRetirement(env.ID)
	movesMust(t, err)
	hosts, err := windowsCleanupHosts(t.Context(), session.ID)
	if err != nil || len(hosts) != 1 {
		t.Fatalf("retiring hosts=%+v err=%v", hosts, err)
	}
	movesMust(t, store.FinishEnvironmentRetirement(env.ID))
	hosts, err = windowsCleanupHosts(t.Context(), session.ID)
	if err != nil || len(hosts) != 0 {
		t.Fatalf("reclaimed hosts=%+v err=%v", hosts, err)
	}
}

func (e *pausedWindowsCleanupProbe) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	if command.Purpose == "detect target platform" {
		return core.CommandOutput{Stdout: []byte("AMD64\n")}, nil
	}
	close(e.entered)
	<-e.release
	return core.CommandOutput{Stderr: []byte("hel-run-start\n\nhel-run-exit: 0\n")}, nil
}

func TestWindowsCleanupPreparationDoesNotHoldAdmission(t *testing.T) {
	const isolated = "MJ_TEST_CLEANUP_NO_ADMISSION"
	if os.Getenv(isolated) == "" {
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName("daemon::tests", t.Name())).Env(isolated, "1").IsolatedStore(t.TempDir()))
		return
	}
	source := filepath.Join(t.TempDir(), "hel.exe")
	if err := os.WriteFile(source, []byte(core.WorkerBuildStamp()), 0600); err != nil {
		t.Fatal(err)
	}
	workerstaging.PinnedWorkerBinarySources.Set(&workerstaging.WorkerBinarySourceSnapshot{Entries: map[workerstaging.WorkerBinarySourceKey]workerstaging.WorkerBinarySourceResult{
		{Arch: "x86_64", Requirement: workerstaging.WorkerBinaryRequirementWindows}: {Availability: workerstaging.WorkerBinaryAvailabilityLocal{Path: source}},
	}})
	executor := &pausedWindowsCleanupProbe{entered: make(chan struct{}), release: make(chan struct{})}
	locator := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: &core.SshTarget{Destination: "test", Os: core.SshHostOsWindows}}
	done := make(chan error, 1)
	go func() {
		done <- prepareWindowsCleanupHostsUsing(context.Background(), []core.TargetsTargetLocator{locator}, executor)
	}()
	select {
	case <-executor.entered:
	case err := <-done:
		t.Fatalf("preparation ended before probing: %v", err)
	}
	labels := core.UpgradeGate().ActiveLabels()
	close(executor.release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if len(labels) != 0 {
		t.Fatalf("host preparation held upgrade admission: %v", labels)
	}
}

func runningWindowsSessionWithFailingSSH(t *testing.T) (*RuntimeState, core.SessionRecord, string) {
	t.Helper()
	workspace, err := store.CreateWorkspace("Windows preparation")
	if err != nil {
		t.Fatal(err)
	}
	session := runtimeTestSession("windows-before-probe", workspace.ID, core.SessionStateRunning)
	session.LastProfile = "codex-a"
	session.HarnessKind = core.HarnessKindCodex
	config := core.DefaultConfig()
	config.Profiles[session.LastProfile] = core.NewHarnessProfile(session.HarnessKind, t.TempDir())
	if err := config.Save(); err != nil {
		t.Fatal(err)
	}
	session.Target = core.TargetLocatorSshBare{Host: "win.test", Workspace: `.local\share\hel\workspaces\` + session.ID}
	settings := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "win.test", Os: core.SshHostOsWindows}, WorkspacePrefix: `.local\share\hel\workspaces`})
	session.TargetRuntime = &settings
	if err := store.SaveSession(&session); err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(t.TempDir(), "hel.exe")
	if err := os.WriteFile(source, []byte(core.WorkerBuildStamp()), 0600); err != nil {
		t.Fatal(err)
	}
	workerstaging.PinnedWorkerBinarySources.Set(&workerstaging.WorkerBinarySourceSnapshot{Entries: map[workerstaging.WorkerBinarySourceKey]workerstaging.WorkerBinarySourceResult{
		{Arch: "x86_64", Requirement: workerstaging.WorkerBinaryRequirementWindows}: {Availability: workerstaging.WorkerBinaryAvailabilityLocal{Path: source}},
	}})
	bin := t.TempDir()
	marker := filepath.Join(bin, "ssh-was-called")
	installWindowsCleanupPreparationProbe(t, bin, marker)
	state := testRuntimeStateLoadingTheStore(t)
	return state, session, marker
}

func TestWindowsParkPreparesBeforeAdmission(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	state, session, marker := runningWindowsSessionWithFailingSSH(t)
	stop := func(context.Context, *RuntimeState, string, LifecycleControl, core.SessionAdmission) (daemonLifecycleResult, error) {
		return daemonLifecycleResultPark{value: core.ParkOutcomeParked}, nil
	}
	check := func(got daemonLifecycleResult, err error) {
		t.Helper()
		if err != nil || got != (daemonLifecycleResultPark{value: core.ParkOutcomeParked}) {
			t.Errorf("park after failed preparation = %v, %v", got, err)
		}
		if err := os.Remove(marker); err != nil {
			t.Fatalf("missing SSH attempt: %v", err)
		}
	}
	check(state.runHousekeepingPark(t.Context(), session.ID, stop))
	check(state.runFailedStartPark(t.Context(), session.ID, stop))

	core.UpgradeGate().BeginDraining()
	defer core.UpgradeGate().ExpireDrainForTest()
	var deferred *parkDeferred
	if _, err := state.runHousekeepingPark(t.Context(), session.ID, stop); !errors.As(err, &deferred) {
		t.Fatalf("draining housekeeping park = %v", err)
	}
	if _, err := state.runFailedStartPark(t.Context(), session.ID, stop); !isUpgradeHandoffRefusal(err) {
		t.Fatalf("draining failed start = %v", err)
	}
}

func TestWindowsSuspendPreparesBeforeAdmission(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	state, session, marker := runningWindowsSessionWithFailingSSH(t)
	// Parent invocations carry preparation in context. Exercise the admitted
	// path with none to ensure it cannot commit a Windows close.
	started, err := state.startSuspendSessionOrigin(t.Context(), session.ID, core.SuspendConsent{}, NewLifecycleControl(), suspendInvocationParent)
	if err != nil {
		t.Fatal(err)
	}
	_, err = waitStartedLifecycle(t.Context(), started)
	if err == nil || !strings.Contains(err.Error(), "placement changed during suspension preparation") {
		t.Fatalf("unprepared Windows suspend = %v", err)
	}
	if refusal, ok := core.RefusalOf(err); !ok || !refusal.IsFinal() {
		t.Fatalf("refusal invites a retry: %v", err)
	}
	snapshot, err := store.ActorSubmissionCheck(session.ID, nil)
	if err != nil || snapshot.State == nil || *snapshot.State != core.SessionStateRunning || snapshot.CloseKind != nil {
		t.Fatalf("unprepared suspend wrote an intent: %+v, %v", snapshot, err)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("unprepared suspend contacted the target: %v", err)
	}
	err = state.SuspendSession(t.Context(), session.ID)
	if err == nil {
		t.Fatal("unreachable helper host succeeded")
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("helper not prepared: %v", err)
	}
	saved := resumeDurableRecord(t, session.ID)
	if saved.State != core.SessionStateRunning {
		t.Fatalf("state changed before preparation: %v", saved.State)
	}
}

func TestSuspendReportsMissingTargetTemplate(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	workspace, err := store.CreateWorkspace("missing target")
	if err != nil {
		t.Fatal(err)
	}
	session := runtimeTestSession("missing-template-suspend", workspace.ID, core.SessionStateRunning)
	session.TargetTemplateID = "removed-ssh-target"
	session.Target = core.TargetLocatorSshBare{Host: "posix.test", Workspace: "/tmp/workspaces/" + session.ID}
	session.TargetRuntime = nil
	if err := store.SaveSession(&session); err != nil {
		t.Fatal(err)
	}
	state := testRuntimeStateLoadingTheStore(t)
	err = state.SuspendSession(t.Context(), session.ID)
	if err == nil || !strings.Contains(err.Error(), "no recorded target access settings") || strings.Contains(err.Error(), "Windows targets") || strings.Contains(err.Error(), "mj destroy") {
		t.Fatalf("suspend resolution error = %v", err)
	}
}

type missingCleanupWorkerExecutor struct {
	core.ProcessExecutor
	missing chan struct{}
	publish chan struct{}
}

func (e *missingCleanupWorkerExecutor) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	if command.Purpose == "detect target platform" {
		return core.CommandOutput{Stdout: []byte("AMD64\n")}, nil
	}
	line := strings.Join(command.Args, " ")
	if strings.Contains(line, "build-id") || command.Purpose == "verify shared Mjolnir worker" {
		return core.CommandOutput{Status: 1}, nil
	}
	return core.CommandOutput{}, nil
}

func (e *missingCleanupWorkerExecutor) ExecuteWithStdin(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	if command.Purpose != "stage replacement Mjolnir worker" {
		return core.CommandOutput{}, fmt.Errorf("unexpected streamed command %s", command.Purpose)
	}
	if _, err := io.Copy(io.Discard, input); err != nil {
		return core.CommandOutput{}, err
	}
	close(e.missing)
	<-e.publish
	return core.CommandOutput{}, nil
}
func (e *missingCleanupWorkerExecutor) ExecuteWithStdinWithoutDeadline(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	return e.ExecuteWithStdin(command, input)
}

func TestInterruptedWindowsCreatePreparesAfterStartupAndCleansUp(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	workspace, err := store.CreateWorkspace("Interrupted Windows create")
	if err != nil {
		t.Fatal(err)
	}
	session := runtimeTestSession("interrupted-windows-create", workspace.ID, core.SessionStateProvisioning)
	session.Target = core.TargetLocatorSshBare{Host: "win.test", Workspace: `.local\share\hel\workspaces\` + session.ID}
	settings := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "win.test", Os: core.SshHostOsWindows}, WorkspacePrefix: `.local\share\hel\workspaces`})
	session.TargetRuntime = &settings
	if err := store.SaveNewSession(&session, nil, nil, false); err != nil {
		t.Fatal(err)
	}
	intents, err := store.LoadSessionCreateIntents()
	if err != nil || len(intents) != 1 {
		t.Fatalf("intents=%v err=%v", intents, err)
	}
	state := testRuntimeStateLoadingTheStore(t)
	startup, err := core.UpgradeStartupRecovery()
	if err != nil {
		t.Fatal(err)
	}
	defer startup.Release()
	shutdown, stop := context.WithCancel(t.Context())
	defer stop()
	root := filepath.Join(t.TempDir(), "owned-root")
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(t.TempDir(), "hel.exe")
	if err := os.WriteFile(source, []byte(core.WorkerBuildStamp()), 0600); err != nil {
		t.Fatal(err)
	}
	workerstaging.PinnedWorkerBinarySources.Set(&workerstaging.WorkerBinarySourceSnapshot{Entries: map[workerstaging.WorkerBinarySourceKey]workerstaging.WorkerBinarySourceResult{
		{Arch: "x86_64", Requirement: workerstaging.WorkerBinaryRequirementWindows}: {Availability: workerstaging.WorkerBinaryAvailabilityLocal{Path: source}},
	}})
	missingHelper := make(chan struct{})
	publish := make(chan struct{})
	executor := &missingCleanupWorkerExecutor{missing: missingHelper, publish: publish}
	locator := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: &core.SshTarget{Destination: "win.test", Os: core.SshHostOsWindows}}
	completed := make(chan error, 1)
	start := func(ctx context.Context, id string, _ LifecycleControl, _ createInputs, operationID *string) error {
		// Drive the real missing-helper preparation with a fake SSH target;
		// the upload blocks until this test allows publication to finish.
		if err := prepareWindowsCleanupHostsUsing(ctx, []core.TargetsTargetLocator{locator}, executor); err != nil {
			return err
		}
		activity, err := core.UpgradeActivity("test recovered create cleanup")
		if err != nil {
			return err
		}
		defer activity.Release()
		if err := worker.WindowsCleanup(root, false, []string{root}); err != nil {
			return err
		}
		err = store.DiscardSessionCreateIntent(id, *operationID)
		completed <- err
		return err
	}
	owned, err := state.recoverCreatesUsing(t.Context(), shutdown, intents, start)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := owned[session.ID]; !ok {
		t.Fatal("interrupted create not reserved for recovery")
	}
	select {
	case <-missingHelper:
		t.Fatal("host preparation ran under startup admission")
	default:
	}
	if _, err := os.Stat(root); err != nil {
		t.Fatalf("cleanup ran before startup finished: %v", err)
	}
	startup.Release()
	select {
	case <-missingHelper:
	case <-time.After(daemonTestWait):
		t.Fatal("background preparation did not start")
	}
	for _, label := range core.UpgradeGate().ActiveLabels() {
		if strings.Contains(label, "startup recovery") {
			t.Fatalf("upload holds startup admission: %v", label)
		}
	}
	close(publish)
	select {
	case err := <-completed:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(daemonTestWait):
		t.Fatal("background cleanup did not finish")
	}
	if _, err := os.Stat(root); !os.IsNotExist(err) {
		t.Fatalf("cleanup left owned root: %v", err)
	}
	remaining, err := store.LoadSessionCreateIntents()
	if err != nil || len(remaining) != 0 {
		t.Fatalf("intents=%v err=%v", remaining, err)
	}
}

func TestInterruptedWindowsCreatePreparationHandoff(t *testing.T) {
	for _, outcome := range []string{"lapse", "gate_close", "shutdown", "starter_refusal", "settlement_close", "settlement_retry"} {
		t.Run(outcome, func(t *testing.T) {
			if !isolatedTestStore(t, daemonTestsModule) {
				return
			}
			workspace, err := store.CreateWorkspace("Interrupted Windows create handoff")
			if err != nil {
				t.Fatal(err)
			}
			session := runtimeTestSession("interrupted-windows-handoff", workspace.ID, core.SessionStateProvisioning)
			session.Target = core.TargetLocatorSshBare{Host: "win.test", Workspace: `.local\share\hel\workspaces\` + session.ID}
			settings := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "win.test", Os: core.SshHostOsWindows}, WorkspacePrefix: `.local\share\hel\workspaces`})
			session.TargetRuntime = &settings
			if err := store.SaveNewSession(&session, nil, nil, false); err != nil {
				t.Fatal(err)
			}
			intents, err := store.LoadSessionCreateIntents()
			if err != nil || len(intents) != 1 {
				t.Fatalf("intents=%v err=%v", intents, err)
			}
			state := testRuntimeStateLoadingTheStore(t)
			shutdown, stop := context.WithCancel(t.Context())
			defer stop()
			gate := core.UpgradeGate()
			root := t.TempDir()
			if strings.HasPrefix(outcome, "settlement_") {
				core.InstallScriptOnlyFake(root, "ssh", "#!/bin/sh\nexit 1\n")
				t.Setenv("PATH", root+string(os.PathListSeparator)+os.Getenv("PATH"))
			}
			admission := make(chan struct{})
			resume := make(chan struct{})
			switch outcome {
			case "settlement_close":
				core.EnableTestHooks()
				t.Setenv("MJ_CHAOS_ISOLATED", "1")
				t.Setenv("MJ_TEST_HOOK", "windows_create_settle_before_admission")
				t.Setenv("MJ_TEST_HOOK_DIR", root)
			case "settlement_retry":
				lifecycleAdmissionPassStarted = func(id string) {
					if id == session.ID {
						gate.BeginDraining()
						close(admission)
						<-resume
					}
				}
				defer func() { lifecycleAdmissionPassStarted = nil }()
			}
			entered, cancelled := make(chan struct{}), make(chan struct{})
			var calls atomic.Int32
			start := func(ctx context.Context, id string, _ LifecycleControl, _ createInputs, operationID *string) error {
				if calls.Add(1) == 1 {
					if strings.HasPrefix(outcome, "settlement_") {
						return errors.New("preparation failed")
					}
					if outcome == "starter_refusal" {
						// The drain has already lapsed by the time the caller sees the refusal.
						return fmt.Errorf("admit create: %w", core.UpgradeHandoffWaitingRefusal())
					}
					close(entered)
					<-ctx.Done()
					close(cancelled)
					return ctx.Err()
				}
				if ctx.Err() != nil || core.UpgradeIsDraining() || id != session.ID || operationID == nil || *operationID != intents[0].OperationID {
					t.Errorf("invalid retry: ctx=%v draining=%v session=%s operation=%v", ctx.Err(), core.UpgradeIsDraining(), id, operationID)
					return errors.New("invalid retry")
				}
				if found, err := matchesCreateIntent(id, *operationID); err != nil || !found {
					t.Errorf("intent missing before retry: %v", err)
					return errors.New("missing create intent")
				}
				return store.DiscardSessionCreateIntent(id, *operationID)
			}
			if _, err := state.recoverCreatesUsing(t.Context(), shutdown, intents, start); err != nil {
				t.Fatal(err)
			}
			checkIntent := func() {
				t.Helper()
				remaining, err := store.LoadSessionCreateIntents()
				if err != nil || len(remaining) != 1 || remaining[0].OperationID != intents[0].OperationID {
					t.Fatalf("intent lost during handoff: %v, %v", remaining, err)
				}
				if record := resumeDurableRecord(t, session.ID); record == nil || record.State != core.SessionStateProvisioning {
					t.Fatalf("create settled during handoff: %+v", record)
				}
			}
			switch outcome {
			case "settlement_close":
				pollDaemonTest(t, daemonTestWait, "settlement admission hook", func() bool {
					_, err := os.Stat(filepath.Join(root, "windows_create_settle_before_admission.reached"))
					return err == nil
				})
				gate.BeginDraining()
				if !gate.TryClose() {
					t.Errorf("settlement blocked handoff: %v", gate.ActiveLabels())
				}
				if err := os.WriteFile(filepath.Join(root, "windows_create_settle_before_admission.continue"), nil, 0600); err != nil {
					t.Fatal(err)
				}
			case "settlement_retry":
				select {
				case <-admission:
				case <-time.After(daemonTestWait):
					t.Fatal("settlement did not reach admission")
				}
				// Dropping the admission ticket publishes a revision after the decision.
				revisions := state.revisions.subscribe()
				defer revisions.Close()
				close(resume)
				ctx, cancel := context.WithTimeout(t.Context(), daemonTestWait)
				defer cancel()
				if err := revisions.Changed(ctx); err != nil {
					t.Fatal(err)
				}
				if withOwner(state, func(owner *runtimeStateOwner) bool { return owner.lifecycle[session.ID] != nil }) {
					t.Error("settlement admitted during drain")
				}
				gate.ExpireDrainForTest()
			case "starter_refusal":
			default:
				select {
				case <-entered:
				case <-time.After(daemonTestWait):
					t.Fatal("preparation did not start")
				}
				gate.BeginDraining()
				select {
				case <-cancelled:
				case <-time.After(daemonTestWait):
					t.Fatal("handoff did not cancel preparation")
				}
				checkIntent()
				switch outcome {
				case "lapse":
					gate.ExpireDrainForTest()
				case "gate_close":
					if !gate.TryClose() {
						t.Fatalf("recovery blocked handoff: %v", gate.ActiveLabels())
					}
				case "shutdown":
					stop()
				}
			}
			ctx, cancel := context.WithTimeout(t.Context(), daemonTestWait)
			defer cancel()
			if err := state.joinStartupCreateRecovery(ctx); err != nil {
				t.Fatal(err)
			}
			if outcome == "gate_close" || outcome == "shutdown" || outcome == "settlement_close" {
				checkIntent()
				if n := calls.Load(); n != 1 {
					t.Fatalf("preparation ran %d times, want no retry", n)
				}
				return
			}
			if n := calls.Load(); n != 2 {
				t.Fatalf("preparation ran %d times, want one same-daemon retry", n)
			}
			if present, err := store.HasSessionCreateIntent(session.ID); err != nil || present {
				t.Fatalf("intent after retry: %v, %v", present, err)
			}
		})
	}
}

func TestWindowsFailedCreateCleanupPreparesOnceAndLeavesDurableRetryOnHandoff(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	workspace, err := store.CreateWorkspace("Failed Windows create")
	if err != nil {
		t.Fatal(err)
	}
	session := runtimeTestSession("windows-startup-cleanup", workspace.ID, core.SessionStateStartupCleanup)
	session.Target = core.TargetLocatorSshBare{Host: "win.test", Workspace: `.local\share\hel\workspaces\` + session.ID}
	settings := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "win.test", Os: core.SshHostOsWindows}, WorkspacePrefix: `.local\share\hel\workspaces`})
	session.TargetRuntime = &settings
	if err := store.SaveSession(&session); err != nil {
		t.Fatal(err)
	}
	state := testRuntimeStateLoadingTheStore(t)
	startup, err := core.UpgradeStartupRecovery()
	if err != nil {
		t.Fatal(err)
	}
	defer startup.Release()
	ctx, cancel := context.WithCancel(t.Context())
	state.resumeStartupCleanups(ctx, ctx, true)
	state.resumeStartupCleanups(ctx, ctx, true)
	if second, refusal := state.sessionGate().TryStart(session.ID, core.BackgroundWorkWorkerPreparation); refusal == nil {
		second.Release()
		t.Fatal("the retry tick did not reserve a single preparation")
	}
	cancel()
	pollDaemonTest(t, daemonTestWait, "release cancelled preparation", func() bool {
		attempt, refusal := state.sessionGate().TryStart(session.ID, core.BackgroundWorkWorkerPreparation)
		if refusal != nil {
			return false
		}
		attempt.Release()
		return true
	})
	current, err := store.LoadSessionRecord(session.ID)
	if err != nil || current == nil || current.State != core.SessionStateStartupCleanup {
		t.Fatalf("durable cleanup changed: %+v, %v", current, err)
	}
}

func TestInterruptedWindowsClosePreparationFailureCanBeDestroyed(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	workspace, err := store.CreateWorkspace("Interrupted Windows close")
	if err != nil {
		t.Fatal(err)
	}
	session := runtimeTestSession("interrupted-windows-close", workspace.ID, core.SessionStateClosing)
	session.Target = core.TargetLocatorSshBare{Host: "win.test", Workspace: `.local\share\hel\workspaces\` + session.ID}
	source := filepath.Join(t.TempDir(), "hel.exe")
	if err := os.WriteFile(source, []byte(core.WorkerBuildStamp()), 0600); err != nil {
		t.Fatal(err)
	}
	workerstaging.PinnedWorkerBinarySources.Set(&workerstaging.WorkerBinarySourceSnapshot{Entries: map[workerstaging.WorkerBinarySourceKey]workerstaging.WorkerBinarySourceResult{{Arch: "x86_64", Requirement: workerstaging.WorkerBinaryRequirementWindows}: {Availability: workerstaging.WorkerBinaryAvailabilityLocal{Path: source}}}})
	bin := t.TempDir()
	core.InstallScriptOnlyFake(bin, "ssh", "#!/bin/sh\nexit 1\n")
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	settings := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "win.test", Os: core.SshHostOsWindows}, WorkspacePrefix: `.local\share\hel\workspaces`})
	session.TargetRuntime = &settings
	if err := store.SaveSession(&session); err != nil {
		t.Fatal(err)
	}
	state := testRuntimeStateLoadingTheStore(t)
	_, err = state.recoverSuspension(t.Context(), session.ID, nil)
	if err == nil {
		t.Fatal("recovery succeeded after preparation failed")
	}
	current, err := store.LoadSessionRecord(session.ID)
	if err != nil || current == nil || current.State != core.SessionStateClosing {
		t.Fatalf("interrupted record changed: %+v, %v", current, err)
	}
	if err := state.ForceDestroySession(t.Context(), session.ID, controller.BranchDispositionKeep); err != nil {
		t.Fatalf("destroy after refusal: %v", err)
	}
	current, err = store.LoadSessionRecord(session.ID)
	if err != nil || current != nil {
		t.Fatalf("session remains after destroy: %+v, %v", current, err)
	}
}

func TestInterruptedCreateSettlesAfterCompetingLifecycleCancelsPreparation(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	config := core.DefaultConfig()
	config.Targets["winbox"] = core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "win.test", Os: core.SshHostOsWindows}, Permissions: core.PermissionModeGuardian, WorkspacePrefix: ".local/share/hel/workspaces"}
	if err := config.Save(); err != nil {
		t.Fatal(err)
	}
	workspace, err := store.CreateWorkspace("competing create recovery")
	if err != nil {
		t.Fatal(err)
	}
	session := runtimeTestSession("competing-create", workspace.ID, core.SessionStateProvisioning)
	session.TargetTemplateID = "winbox"
	if err := store.SaveNewSession(&session, nil, nil, false); err != nil {
		t.Fatal(err)
	}
	intents, err := store.LoadSessionCreateIntents()
	if err != nil || len(intents) != 1 {
		t.Fatalf("intents=%v err=%v", intents, err)
	}
	state := testRuntimeStateLoadingTheStore(t)
	entered, cancelled := make(chan struct{}), make(chan struct{})
	start := func(ctx context.Context, _ string, control LifecycleControl, _ createInputs, _ *string) error {
		close(entered)
		for !control.Cancelled.Load() {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(10 * time.Millisecond):
			}
		}
		close(cancelled)
		return errors.New("preparation cancelled")
	}
	if _, err := state.recoverCreatesUsing(t.Context(), t.Context(), intents, start); err != nil {
		t.Fatal(err)
	}
	select {
	case <-entered:
	case <-time.After(daemonTestWait):
		t.Fatal("preparation did not start")
	}
	competitorEntered, release := make(chan struct{}), make(chan struct{})
	competitor, err := state.startAutomaticLifecycle(t.Context(), session.ID, lifecycleKindCleanup,
		func(ctx context.Context, _ *RuntimeState, _ string, _ LifecycleControl, _ core.SessionAdmission) (daemonLifecycleResult, error) {
			close(competitorEntered)
			select {
			case <-release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			return daemonLifecycleResultDone{}, nil
		})
	if err != nil {
		t.Fatal(err)
	}
	defer competitor.Close()
	select {
	case <-cancelled:
	case <-time.After(daemonTestWait):
		t.Fatal("competitor did not cancel preparation")
	}
	select {
	case <-competitorEntered:
	case <-time.After(daemonTestWait):
		t.Fatal("competitor did not enter")
	}
	if present, err := store.HasSessionCreateIntent(session.ID); err != nil || !present {
		t.Fatalf("intent changed before competitor finished: %v, %v", present, err)
	}
	close(release)
	pollDaemonTest(t, daemonTestWait, "failed create settlement", func() bool {
		record, err := store.ReadDurableSessionRecord(session.ID)
		return err == nil && record != nil && (record.State == core.SessionStateStartupCleanup || record.State == core.SessionStateError)
	})
	if present, err := store.HasSessionCreateIntent(session.ID); err != nil || present {
		t.Fatalf("intent after settlement: %v, %v", present, err)
	}
}

func TestInterruptedCreateSettlementQueuesBehindPerson(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	root := t.TempDir()
	core.EnableTestHooks()
	t.Setenv("MJ_CHAOS_ISOLATED", "1")
	t.Setenv("MJ_TEST_HOOK", "windows_create_settle_before_admission")
	t.Setenv("MJ_TEST_HOOK_DIR", root)
	config := core.DefaultConfig()
	config.Targets["winbox"] = core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "win.test", Os: core.SshHostOsWindows}, Permissions: core.PermissionModeGuardian, WorkspacePrefix: ".local/share/hel/workspaces"}
	if err := config.Save(); err != nil {
		t.Fatal(err)
	}
	workspace, err := store.CreateWorkspace("queued create settlement")
	if err != nil {
		t.Fatal(err)
	}
	session := runtimeTestSession("queued-create", workspace.ID, core.SessionStateProvisioning)
	session.TargetTemplateID = "winbox"
	if err := store.SaveNewSession(&session, nil, nil, false); err != nil {
		t.Fatal(err)
	}
	intents, err := store.LoadSessionCreateIntents()
	if err != nil || len(intents) != 1 {
		t.Fatalf("intents=%v err=%v", intents, err)
	}
	state := testRuntimeStateLoadingTheStore(t)
	start := func(context.Context, string, LifecycleControl, createInputs, *string) error {
		return errors.New("preparation failed")
	}
	if _, err := state.recoverCreatesUsing(t.Context(), t.Context(), intents, start); err != nil {
		t.Fatal(err)
	}
	pollDaemonTest(t, daemonTestWait, "settlement admission hook", func() bool {
		_, err := os.Stat(filepath.Join(root, "windows_create_settle_before_admission.reached"))
		return err == nil
	})
	entered, release := make(chan struct{}), make(chan struct{})
	person, err := state.startOrJoinLifecycle(t.Context(), session.ID, lifecycleKindCleanup,
		func(ctx context.Context, _ *RuntimeState, _ string, _ LifecycleControl, _ core.SessionAdmission) (daemonLifecycleResult, error) {
			close(entered)
			select {
			case <-release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			return daemonLifecycleResultDone{}, nil
		})
	if err != nil {
		t.Fatal(err)
	}
	defer person.Close()
	select {
	case <-entered:
	case <-time.After(daemonTestWait):
		t.Fatal("person did not enter")
	}
	queuedDone := make(chan error, 1)
	go func() {
		watch, err := state.startOrJoinLifecycle(t.Context(), session.ID, lifecycleKindRestart,
			func(context.Context, *RuntimeState, string, LifecycleControl, core.SessionAdmission) (daemonLifecycleResult, error) {
				return daemonLifecycleResultDone{}, nil
			})
		if err == nil {
			defer watch.Close()
			_, err = runtimeStateWaitLifecycleResult(t.Context(), watch)
		}
		queuedDone <- err
	}()
	pollDaemonTest(t, daemonTestWait, "person queued", func() bool {
		return withOwner(state, func(owner *runtimeStateOwner) bool { return len(owner.lifecycleIntents[session.ID]) != 0 })
	})
	if err := os.WriteFile(filepath.Join(root, "windows_create_settle_before_admission.continue"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	pollDaemonTest(t, daemonTestWait, "settlement queued", func() bool {
		return withOwner(state, func(owner *runtimeStateOwner) bool { return len(owner.lifecycleIntents[session.ID]) >= 2 })
	})
	if present, err := store.HasSessionCreateIntent(session.ID); err != nil || !present {
		t.Fatalf("intent before release: %v, %v", present, err)
	}
	close(release)
	select {
	case err := <-queuedDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(daemonTestWait):
		t.Fatal("queued person did not finish")
	}
	pollDaemonTest(t, daemonTestWait, "create settled", func() bool { present, err := store.HasSessionCreateIntent(session.ID); return err == nil && !present })
}

func TestInterruptedPosixCreateRepointedToWindowsDoesNotBlockStartup(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	config := core.DefaultConfig()
	config.Targets["machine"] = core.TargetTemplateLocalBare{}
	if err := config.Save(); err != nil {
		t.Fatal(err)
	}
	workspace, err := store.CreateWorkspace("repointed replay")
	if err != nil {
		t.Fatal(err)
	}
	session := runtimeTestSession("repointed-replay", workspace.ID, core.SessionStateProvisioning)
	session.TargetTemplateID = "machine"
	if err := store.SaveNewSession(&session, nil, nil, false); err != nil {
		t.Fatal(err)
	}
	intents, err := store.LoadSessionCreateIntents()
	if err != nil || len(intents) != 1 {
		t.Fatalf("intents=%v err=%v", intents, err)
	}
	state := testRuntimeStateLoadingTheStore(t)
	start := func(ctx context.Context, id string, control LifecycleControl, inputs createInputs, operation *string) error {
		config.Targets["machine"] = core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "win.test", Os: core.SshHostOsWindows}, Permissions: core.PermissionModeGuardian, WorkspacePrefix: ".local/share/hel/workspaces"}
		if err := config.Save(); err != nil {
			return err
		}
		return state.startCreateLifecycle(ctx, id, control, inputs, operation)
	}
	startup, err := core.UpgradeStartupRecovery()
	if err != nil {
		t.Fatal(err)
	}
	defer startup.Release()
	if _, err := state.recoverCreatesUsing(t.Context(), t.Context(), intents, start); err != nil {
		t.Fatalf("one session blocked startup: %v", err)
	}
	if present, err := store.HasSessionCreateIntent(session.ID); err != nil || !present {
		t.Fatalf("settled before startup released: %v, %v", present, err)
	}
	startup.Release()
	pollDaemonTest(t, daemonTestWait, "repointed create failed-startup settlement", func() bool {
		record, err := store.ReadDurableSessionRecord(session.ID)
		return err == nil && record != nil && store.FailedFirstLaunch(record, false, nil)
	})
	if present, err := store.HasSessionCreateIntent(session.ID); err != nil || present {
		t.Fatalf("intent after settlement: %v, %v", present, err)
	}
}

func TestWindowsResumePreparesBeforeAdmission(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	workspace, err := store.CreateWorkspace("Windows resume preparation")
	if err != nil {
		t.Fatal(err)
	}
	template := core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "win.test", Os: core.SshHostOsWindows}, Permissions: core.PermissionModeGuardian, WorkspacePrefix: `.local\share\hel\workspaces`}
	config := core.DefaultConfig()
	config.Targets["winbox"] = template
	if err := config.Save(); err != nil {
		t.Fatal(err)
	}
	session := runtimeTestSession("windows-resume-before-probe", workspace.ID, core.SessionStateStopped)
	session.TargetTemplateID = "winbox"
	settings := core.TargetRuntimeSettingsFromTemplate(template)
	session.TargetRuntime = &settings
	if err := store.SaveSession(&session); err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	marker := filepath.Join(bin, "ssh-was-called")
	installWindowsCleanupPreparationProbe(t, bin, marker)
	state := testRuntimeStateLoadingTheStore(t)
	request := client.ResumeSessionRequest{SessionID: session.ID, WorkspaceID: workspace.ID, ProfileID: session.LastProfile, TargetTemplateID: "winbox"}
	t.Run("missing worker", func(t *testing.T) {
		t.Setenv("MJ_WORKER_BINARY", filepath.Join(t.TempDir(), "missing-worker"))
		_, err := state.ResumeRepositoryPreflight(t.Context(), client.ResumeRepositoryPreflightRequest{
			SessionID: session.ID, ProfileID: &request.ProfileID, TargetID: request.TargetTemplateID,
		})
		want, ok := core.RefusalOf(err)
		if !ok || !strings.Contains(want.Message(), "Fix or unset MJ_WORKER_BINARY") {
			t.Fatalf("worker preflight: %v", err)
		}
		err = state.ResumeSession(t.Context(), request)
		if got, ok := core.RefusalOf(err); !ok || !got.Equal(want) {
			t.Errorf("Resume returned %v, want %v", err, want)
		}
		if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("unexpected SSH before worker refusal: stat = %v", err)
		}
	})
	source := filepath.Join(t.TempDir(), "hel.exe")
	if err := os.WriteFile(source, []byte(core.WorkerBuildStamp()), 0600); err != nil {
		t.Fatal(err)
	}
	workerstaging.PinnedWorkerBinarySources.Set(&workerstaging.WorkerBinarySourceSnapshot{Entries: map[workerstaging.WorkerBinarySourceKey]workerstaging.WorkerBinarySourceResult{{Arch: "x86_64", Requirement: workerstaging.WorkerBinaryRequirementWindows}: {Availability: workerstaging.WorkerBinaryAvailabilityLocal{Path: source}}}})
	err = state.ResumeSession(t.Context(), request)
	if err == nil {
		t.Fatal("unreachable helper host succeeded")
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("helper not prepared: %v", err)
	}
	saved := resumeDurableRecord(t, session.ID)
	if saved.State != core.SessionStateStopped {
		t.Fatalf("state changed before preparation: %v", saved.State)
	}
}

func TestWindowsPreparationCacheSharesAHostAndRunsOthers(t *testing.T) {
	cache := &windowsPreparationCache{}
	enteredA, enteredB := make(chan struct{}), make(chan struct{})
	releaseA := make(chan struct{})
	defer func() {
		select {
		case <-releaseA:
		default:
			close(releaseA)
		}
	}()
	results := make(chan error, 3)
	var calls atomic.Int32
	go func() {
		results <- cache.prepare(t.Context(), "host-a", func() error { calls.Add(1); close(enteredA); <-releaseA; return nil })
	}()
	<-enteredA
	go func() {
		results <- cache.prepare(t.Context(), "host-a", func() error { calls.Add(1); return errors.New("duplicate host preparation") })
	}()
	go func() { results <- cache.prepare(t.Context(), "host-b", func() error { close(enteredB); return nil }) }()
	select {
	case <-enteredB:
	case <-time.After(daemonTestWait):
		t.Fatal("unrelated host waited for host-a")
	}
	close(releaseA)
	for range 3 {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("host-a prepared %d times", calls.Load())
	}
}

func TestWindowsSuspendPreflightStaysReadOnly(t *testing.T) {
	for _, tc := range []struct {
		name              string
		dryRun            bool
		withoutCheckpoint bool
		historyOnly       bool
	}{
		{name: "dry_run", dryRun: true, withoutCheckpoint: true},
		{name: "without_checkpoint", withoutCheckpoint: true},
		{name: "history_only", historyOnly: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if !isolatedTestStore(t, daemonTestsModule) {
				return
			}
			workspace, err := store.CreateWorkspace("Windows read-only preflight")
			if err != nil {
				t.Fatal(err)
			}
			session := runtimeTestSession("windows-preflight-"+tc.name, workspace.ID, core.SessionStateRunning)
			session.Target = core.TargetLocatorSshBare{Host: "win.test", Workspace: `.local\share\hel\workspaces\` + session.ID}
			settings := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "win.test", Os: core.SshHostOsWindows}, WorkspacePrefix: `.local\share\hel\workspaces`})
			session.TargetRuntime = &settings
			if err := store.SaveSession(&session); err != nil {
				t.Fatal(err)
			}
			source := filepath.Join(t.TempDir(), "hel.exe")
			if err := os.WriteFile(source, []byte(core.WorkerBuildStamp()), 0600); err != nil {
				t.Fatal(err)
			}
			workerstaging.PinnedWorkerBinarySources.Set(&workerstaging.WorkerBinarySourceSnapshot{Entries: map[workerstaging.WorkerBinarySourceKey]workerstaging.WorkerBinarySourceResult{
				{Arch: "x86_64", Requirement: workerstaging.WorkerBinaryRequirementWindows}: {Availability: workerstaging.WorkerBinaryAvailabilityLocal{Path: source}},
			}})
			bin := t.TempDir()
			marker := filepath.Join(bin, "ssh-called")
			installWindowsCleanupPreparationProbe(t, bin, marker)
			state := testRuntimeStateLoadingTheStore(t)
			if _, err := state.SuspendPreflight(t.Context(), session.ID, tc.dryRun, tc.withoutCheckpoint, tc.historyOnly); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(marker); !os.IsNotExist(err) {
				t.Fatalf("read-only preflight contacted Windows: %v", err)
			}
		})
	}
}

// A parent's cascade suspends each owned child with the preparation it made
// for the tree. A child whose cleanup helper could not be staged is refused
// with that failure before its close is admitted.
func TestParentCascadeRefusesChildWhosePreparationFailed(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	workspace, err := store.CreateWorkspace("Windows cascade preparation failure")
	if err != nil {
		t.Fatal(err)
	}
	parent := runtimeTestSession("cascade-parent", workspace.ID, core.SessionStateRunning)
	resumeSaveSession(t, &parent)
	child := runtimeTestSession("cascade-child", workspace.ID, core.SessionStateRunning)
	child.Target = core.TargetLocatorSshBare{Host: "win.test", Workspace: `.local\share\hel\workspaces\` + child.ID}
	settings := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "win.test", Os: core.SshHostOsWindows}, WorkspacePrefix: `.local\share\hel\workspaces`})
	child.TargetRuntime = &settings
	// A child on Windows borrows its parent's placement (#1791).
	resumeRegisterSubagent(t, &child, runtimeTestSubagent(child.ID, parent.ID), false)
	hosts, err := suspendPreparationHosts(t.Context(), child.ID)
	if err != nil || len(hosts) == 0 {
		t.Fatalf("child preparation hosts = %v, %v", hosts, err)
	}
	staging := errors.New("staging the cleanup helper failed")
	prepared := suspendPreparation{child.ID: {hosts: hosts, err: staging}}
	state := testRuntimeStateLoadingTheStore(t)
	ctx := context.WithValue(t.Context(), suspendPreparationKey{}, prepared)
	_, err = state.startSuspendSessionOrigin(ctx, child.ID, core.SuspendConsent{}, NewLifecycleControl(), suspendInvocationParent)
	if !errors.Is(err, staging) {
		t.Fatalf("cascade suspend of the child = %v, want its preparation failure", err)
	}
	if withOwner(state, func(owner *runtimeStateOwner) bool { return owner.lifecycle[child.ID] != nil }) {
		t.Fatal("the child's close was admitted despite its failed preparation")
	}
	if saved := resumeDurableRecord(t, child.ID); saved.State != core.SessionStateRunning {
		t.Fatalf("child after the refused cascade = %s", saved.State)
	}
}

func TestWindowsSuspendPreparationUsesAdmittedParticipants(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	workspace, err := store.CreateWorkspace("Windows suspend participants")
	if err != nil {
		t.Fatal(err)
	}
	parent := runtimeTestSession("participant-parent", workspace.ID, core.SessionStateRunning)
	resumeSaveSession(t, &parent)
	child := runtimeTestSession("participant-child", workspace.ID, core.SessionStateStopped)
	child.Target = core.TargetLocatorSshBare{Host: "nonparticipant.test", Workspace: `.local\share\hel\workspaces\` + child.ID}
	settings := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "nonparticipant.test", Os: core.SshHostOsWindows}, WorkspacePrefix: `.local\share\hel\workspaces`})
	child.TargetRuntime = &settings
	resumeRegisterSubagent(t, &child, runtimeTestSubagent(child.ID, parent.ID), true)
	bin := t.TempDir()
	marker := filepath.Join(bin, "ssh-called")
	installWindowsCleanupPreparationProbe(t, bin, marker)
	control := NewLifecycleControl()
	prepared, err := prepareWindowsSuspendTree(t.Context(), parent.ID, true, &control, &windowsPreparationCache{})
	if err != nil {
		t.Fatal(err)
	}
	if len(prepared) != 1 || prepared[child.ID].err != nil {
		t.Fatalf("preparation included a stopped child: %+v", prepared)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("stopped child contacted Windows: %v", err)
	}
	ctx := context.WithValue(t.Context(), suspendPreparationKey{}, prepared)
	if err := checkSuspendPreparation(ctx, parent.ID, true); err != nil {
		t.Fatalf("nonparticipant changed the recheck: %v", err)
	}
	// A newly eligible POSIX child needs no preparation entry.
	posix := runtimeTestSession("posix-participant", workspace.ID, core.SessionStateProvisioning)
	resumeRegisterSubagent(t, &posix, runtimeTestSubagent(posix.ID, parent.ID), true)
	if err := checkSuspendPreparation(ctx, parent.ID, true); err != nil {
		t.Fatalf("new POSIX participant was refused: %v", err)
	}
	child.State = core.SessionStateRunning
	if err := store.SaveSession(&child); err != nil {
		t.Fatal(err)
	}
	if err := checkSuspendPreparation(ctx, parent.ID, true); !errors.Is(err, errWindowsCreateDestinationChanged) {
		t.Fatalf("new participant was not rechecked: %v", err)
	}
}

func TestDeferredCreateReplayAdmissionDrainLapse(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	workspace, err := store.CreateWorkspace("Deferred replay admission")
	if err != nil {
		t.Fatal(err)
	}
	session := runtimeTestSession("deferred-replay", workspace.ID, core.SessionStateProvisioning)
	if err := store.SaveNewSession(&session, nil, nil, false); err != nil {
		t.Fatal(err)
	}
	intents, err := store.LoadSessionCreateIntents()
	if err != nil || len(intents) != 1 {
		t.Fatalf("intents=%v err=%v", intents, err)
	}
	state := testRuntimeStateLoadingTheStore(t)
	operation := intents[0].OperationID
	// A superseded replay exits after registration without contacting a target.
	if err := store.DiscardSessionCreateIntent(session.ID, operation); err != nil {
		t.Fatal(err)
	}
	gate := core.UpgradeGate()
	passes := 0
	lifecycleAdmissionPassStarted = func(id string) {
		if id == session.ID {
			passes++
			if passes == 1 {
				gate.BeginDraining()
			}
		}
	}
	defer func() { lifecycleAdmissionPassStarted = nil }()
	report, err := runStartupRecovery(t.Context(), t.Context(), true, nil, func(ctx context.Context, _ *core.UpgradeWork) error {
		inputs := createInputs{releasePreparation: func() {}}
		err := state.startCreateLifecycle(ctx, session.ID, NewLifecycleControl(), inputs, &operation)
		if passes == 1 {
			if !isUpgradeHandoffRefusal(err) {
				t.Errorf("first replay admission = %v, want drain refusal", err)
			}
			gate.ExpireDrainForTest()
		}
		return err
	})
	if !report || err != nil || passes != 2 {
		t.Fatalf("replay report=%v err=%v passes=%d, want successful retry", report, err, passes)
	}
	result := withOwner(state, func(owner *runtimeStateOwner) lifecycleWatch {
		return owner.lifecycle[session.ID].result.Clone()
	})
	waitLifecycleDone(t, t.Context(), result)
}
