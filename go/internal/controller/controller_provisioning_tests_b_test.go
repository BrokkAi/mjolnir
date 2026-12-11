// Port of the tests of mj-controller/src/controller/provisioning/tests.rs, lines 1117-1822.

package controller

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// provBSSHDockerFailureChild is `SSH_DOCKER_FAILURE_CHILD` (defined in the
// range of the other group's tests): the marker of the child that runs a
// test of a session whose SSH target cannot start.
const provBSSHDockerFailureChild = "MJ_TEST_SSH_DOCKER_FAILURE_CHILD"

// provBLaunchOptions are the launch options of a session on a raw project
// directory, as the Rust tests write them out.
func provBLaunchOptions() SessionLaunchOptions {
	options := launchOptions([]core.AdditionalMount{})
	options.ProjectDirectory = ctlStr("/srv/project")
	return options
}

// provBGuardianSSHBare is the raw SSH target the Rust tests register their
// session on.
func provBGuardianSSHBare() core.TargetTemplate {
	return core.TargetTemplateSshBare{
		SSH: core.SshConnection{
			Host:         "builder",
			User:         ctlStr("agent"),
			IdentityFile: nil,
			ExtraArgs:    []string{},
		},
		Permissions:     core.PermissionModeGuardian,
		WorkspacePrefix: ".local/share/hel/workspaces",
	}
}

func TestFailedNodePreflightRetainsErrorBeforeProvisioning(t *testing.T) {
	if _, ok := os.LookupEnv(provBSSHDockerFailureChild); !ok {
		directory := t.TempDir()
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName("controller::provisioning::tests", t.Name())).
			Env("MJ_WORKER_BINARY", core.TestWorkerExecutable()).
			Env(provBSSHDockerFailureChild, "1").
			Env("MJ_DATA_DIR", directory).
			Env("MJ_CONFIG_DIR", directory))
		return
	}

	installIsolatedWriter(t)
	config := sshDockerRegistrationConfig()
	config.Targets["docker"] = provBGuardianSSHBare()
	requireNoError(t, config.Save())
	controller := &Controller{Config: config, State: core.NewStateState()}
	registration, err := controller.registerSessionWithExecutor(
		"codex",
		"project",
		"docker",
		"missing Node",
		provBLaunchOptions(),
		rawRegistrationExecutor{},
	)
	requireNoError(t, err)
	sessionID := registration.ID
	loaded, err := store.LoadState()
	requireNoError(t, err)
	if !loaded.Sessions.ContainsKey(sessionID) {
		t.Fatalf("the registered session %s is not in the stored state", sessionID)
	}

	executor := provRecordingExecutorFailing("preflight managed harness Node.js")
	err = store.WorkerTestScopeAsync(context.Background(), sessionID, func(ctx context.Context) error {
		return controller.provisionSessionWithFailureDisposition(
			ctx,
			sessionID,
			executor,
			nil,
			provisioningFailureDispositionDiscard,
			repositorySeedConfiguredBundle{},
		)
	})
	if err == nil {
		t.Fatal("called unwrap_err on an Ok value: the provisioning succeeded")
	}
	reported := alternateErrorText(err)
	if !strings.Contains(reported, "use a target where Mjolnir's managed runtime can run") {
		t.Fatal(reported)
	}
	if executor.createdTarget.Load() {
		t.Fatal("preflight must fail before provisioning")
	}
	retained := controller.State.Sessions.Index(sessionID)
	if retained.State != core.SessionStateError {
		t.Fatalf("state = %v, want Error", retained.State)
	}
	if retained.Target != nil {
		t.Fatalf("target = %v, want none", retained.Target)
	}

	reloaded, err := ControllerLoad()
	requireNoError(t, err)
	retained = reloaded.State.Sessions.Index(sessionID)
	if retained.State != core.SessionStateError {
		t.Fatalf("reloaded state = %v, want Error", retained.State)
	}
	if retained.Target != nil {
		t.Fatalf("reloaded target = %v, want none", retained.Target)
	}
	if retained.LastError == nil {
		t.Fatal("the reloaded session has no last error")
	}
}

func TestFailedNewWorkerStartRetainsSessionOnlyAfterTargetCleanup(t *testing.T) {
	sessionID := "0123456789abcdef0123456789abcdef"
	template, err := core.UnmarshalTargetTemplateJSON([]byte(
		`{"kind":"ssh-bare","host":"builder","user":"original","permissions":"yolo","workspace_prefix":"workspaces"}`))
	requireNoError(t, err)
	targetRuntime := core.TargetRuntimeSettingsFromTemplate(template)
	session := core.SessionRecord{
		PublishedMirrorAtMs:       nil,
		LifecycleGenerationPinned: false,
		OracleChoice:              nil,

		NotificationsIgnored:  false,
		Project:               nil,
		TargetRuntime:         &targetRuntime,
		MachineID:             nil,
		LaunchBase:            nil,
		LaunchBranch:          nil,
		Checkout:              nil,
		Publication:           nil,
		BuildCache:            nil,
		ContainerWorkspace:    nil,
		Subagents:             nil,
		CreateManagedWorktree: nil,
		WorkspaceID:           core.DefaultWorkspaceID,
		Archived:              false,
		ID:                    sessionID,
		Title:                 "new session",
		HarnessKind:           core.HarnessKindKimi,
		LastProfile:           "kimi",
		StagedAwsProfile:      nil,
		BundleID:              "raw-project",
		ProjectDirectory:      ctlStr("/srv/project"),
		ManagedWorktree:       nil,
		Review:                nil,
		NoProjectMemory:       false,
		NoGithubEvents:        false,
		NoGithubCredentials:   false,
		TargetTemplateID:      "remote",
		AdditionalMounts:      []core.AdditionalMount{},
		State:                 core.SessionStateDisconnected,
		Target: core.TargetLocatorSshBare{
			Host:      "builder",
			Workspace: ".local/share/hel/workspaces/" + sessionID,
			WorkerID:  nil,
		},
		NativeSessionID:           nil,
		ACPSessionTitle:           nil,
		SessionTitleOverride:      nil,
		CreatedAt:                 "2026-08-12T00:00:00Z",
		UpdatedAt:                 "2026-08-12T00:00:00Z",
		ViewedThroughEventOrdinal: 0,
		DraftInput:                "",
		LastError:                 nil,
		DismissedFailure:          nil,
		FailureGeneration:         0,
		LastCheckpointError:       nil,
		Checkpoint:                nil,
	}
	runtimeSettings := session.TargetRuntime
	cleaned := core.NewStateState()
	cleaned.Sessions.Insert(sessionID, session)

	original := "create ACP session: Authentication required\nACP bridge stderr:\ninitialize ACP bridge: invalid_grant"
	recorded := "worker bootstrap failed: " + original
	home := t.TempDir()
	config := core.DefaultConfig()
	config.Profiles["kimi"] = core.NewHarnessProfile(core.HarnessKindKimi, home)
	failureText := launchFailureText(&config, "kimi", original, "retry the launch")
	failure := applyFailedNewSessionRollback(&cleaned, sessionID, failureText, nil)

	retained := cleaned.Sessions.Index(sessionID)
	if retained.State != core.SessionStateError {
		t.Fatalf("state = %v, want Error", retained.State)
	}
	if retained.Target != nil {
		t.Fatalf("target = %v, want none", retained.Target)
	}
	if retained.LastError == nil || *retained.LastError != recorded {
		t.Fatalf("last error = %v, want %q", retained.LastError, recorded)
	}
	if !strings.Contains(failure.Error(), "failed session retained") {
		t.Fatalf("failure = %q", failure.Error())
	}

	session.State = core.SessionStateDisconnected
	cleanupFailed := core.NewStateState()
	cleanupFailed.Sessions.Insert(sessionID, session)
	authError := "create ACP session (" + core.PromptAuthRequiredMarker + "): Authentication required"
	failureText = launchFailureText(&config, "kimi", authError, "retry the launch")
	failure = applyFailedNewSessionRollback(&cleanupFailed, sessionID, failureText, ctlStr("ssh unavailable"))
	retained = cleanupFailed.Sessions.GetShared(sessionID)
	if retained == nil {
		t.Fatal("called unwrap on None: the session is gone")
	}
	if retained.State != core.SessionStateStartupCleanup {
		t.Fatalf("state = %v, want StartupCleanup", retained.State)
	}
	if retained.Target == nil {
		t.Fatal("the target was dropped although its cleanup failed")
	}
	// `runtimeSettings` shares its pointer with the record, as Rust's Arc
	// does, so the settings are also compared with ones built apart from it.
	if !reflect.DeepEqual(retained.TargetRuntime, runtimeSettings) {
		t.Fatalf("target runtime = %+v, want %+v", retained.TargetRuntime, runtimeSettings)
	}
	rebuilt := core.TargetRuntimeSettingsFromTemplate(template)
	if retained.TargetRuntime == nil || !reflect.DeepEqual(*retained.TargetRuntime, rebuilt) {
		t.Fatalf("target runtime = %+v, want %+v", retained.TargetRuntime, rebuilt)
	}
	if !strings.Contains(failure.Error(), "cleanup") {
		t.Fatalf("failure = %q", failure.Error())
	}
	if !strings.Contains(failure.Error(), "mj login --profile kimi") {
		t.Fatalf("failure = %q", failure.Error())
	}
	want := "worker bootstrap failed: " + failure.Error()
	if retained.LastError == nil || *retained.LastError != want {
		t.Fatalf("last error = %v, want %q", retained.LastError, want)
	}
}

// R2-2: `mj daemon restart` while a new session was starting left it
// disconnected for good. The stopping daemon cancels the launch, and the
// rollback removes the worker and its files before it records the failure.
// That removal can outlast the daemon's shutdown, so the daemon exited with
// the record still saying "provisioned, worker not attached yet", and every
// later daemon reconnected to a worker that no longer existed. The failure
// has to be on record before anything the record points at is removed.
//
// Hard-won: 5f732831: rollback removed the target before recording the startup failure state
func TestAFailedLaunchIsRecordedBeforeItsTargetIsRemoved(t *testing.T) {
	if !checkpointTestsInChild(t, "MJ_TEST_LAUNCH_ROLLBACK_ORDER_CHILD", func(test *targets.IsolatedTest, root string) {
		test.IsolatedStore(root)
	}) {
		return
	}

	installIsolatedWriter(t)
	config := sshDockerRegistrationConfig()
	config.Targets["remote"] = provBGuardianSSHBare()
	requireNoError(t, config.Save())
	controller := &Controller{Config: config, State: core.NewStateState()}
	registration, err := controller.registerSessionWithExecutor(
		"codex",
		"project",
		"remote",
		"cancelled launch",
		provBLaunchOptions(),
		rawRegistrationExecutor{},
	)
	requireNoError(t, err)
	sessionID := registration.ID
	// Provisioning has finished: the record names its target, and the worker
	// has not attached yet.
	requireNoError(t, applyNewSessionProvisioningResult(
		&controller.State,
		sessionID,
		async.Result[core.TargetLocator]{
			Value: core.TargetLocatorSshBare{
				Host:      "builder",
				Workspace: ".local/share/hel/workspaces/" + sessionID,
				WorkerID:  nil,
			},
		},
	))
	requireNoError(t, controller.persistSessionState(sessionID))

	ctx := context.Background()
	cleanup := &durableStateAtCleanup{sessionID: sessionID}
	requireNoError(t, store.WorkerTestScope(ctx, sessionID, func(ctx context.Context) error {
		failure, err := controller.rollbackFailedNewSessionWith(
			ctx,
			sessionID,
			core.RefusalPrecondition("operation cancelled while connecting to the worker relay"),
			cleanup,
		)
		if err == nil {
			if _, exposed := core.RefusalOf(failure); exposed {
				t.Fatal("rollback exposed a startup refusal that was previously text-only")
			}
		}
		return err
	}))

	seen := cleanup.observed()
	if len(seen) == 0 {
		t.Fatal("the rollback removes the target")
	}
	for _, observation := range seen {
		if observation.state != core.SessionStateStartupCleanup {
			t.Fatalf("the target was removed while the record still said %v", observation.state)
		}
		if observation.lastError == nil || !strings.Contains(*observation.lastError, "operation cancelled") {
			t.Fatalf("the record says why the launch failed: %v", observation.lastError)
		}
	}
	reloaded, err := ControllerLoad()
	requireNoError(t, err)
	retained := reloaded.State.Sessions.Index(sessionID)
	if retained.State != core.SessionStateError {
		t.Fatalf("reloaded state = %v, want Error", retained.State)
	}
	if retained.Target != nil {
		t.Fatalf("reloaded target = %v, want none", retained.Target)
	}

	var stops atomic.Int64
	refused := &ctlTestExecutor{execute: func(*core.CommandSpec) (core.CommandOutput, error) {
		stops.Add(1)
		return core.CommandOutput{}, errors.New("target stop failed")
	}}
	checkout := filepath.Join("/srv/project/.mj/clones", sessionID)
	record := controller.State.Sessions.GetMut(sessionID)
	record.Target = core.TargetLocatorSshBare{
		Host:      "builder",
		Workspace: ".local/share/hel/workspaces/" + sessionID,
		WorkerID:  nil,
	}
	record.ProjectDirectory = &checkout
	record.ManagedWorktree = &core.ManagedWorktree{
		Kind:                   core.ManagedCheckoutKindClone,
		SourceProjectDirectory: "/srv/project",
		SourceRepository:       "/srv/project",
		WorktreeRoot:           checkout,
		Branch:                 "main",
		Target:                 core.ManagedWorktreeTargetLocal{},
		BaseCommit:             nil,
	}
	requireNoError(t, controller.persistSessionState(sessionID))
	requireNoError(t, store.WorkerTestScope(ctx, sessionID, func(ctx context.Context) error {
		failure, err := controller.rollbackFailedNewSessionWith(
			ctx,
			sessionID,
			context.Canceled,
			refused,
		)
		if err == nil {
			composed, ok := failure.(*core.CleanupError)
			if !ok || !errors.Is(composed.Primary, context.Canceled) || composed.Cleanup == nil {
				t.Fatalf("rollback failure lost cancellation or cleanup cause: %#v", failure)
			}
		}
		return err
	}))
	if got := stops.Load(); got != 1 {
		t.Fatalf("stop commands = %d, want 1: failed stop must prevent checkout cleanup", got)
	}
	reloaded, err = ControllerLoad()
	requireNoError(t, err)
	if state := reloaded.State.Sessions.Index(sessionID).State; state != core.SessionStateStartupCleanup {
		t.Fatalf("reloaded state = %v, want StartupCleanup", state)
	}
	if reloaded.State.Sessions.Index(sessionID).ManagedWorktree == nil {
		t.Fatal("the managed worktree was dropped although the stop failed")
	}
}

func TestLaunchFailureIsPersistedSeparatelyFromSessionState(t *testing.T) {
	directory := t.TempDir()
	sessionID := "0123456789abcdef0123456789abcdef"
	detail := "specific startup cause\n" + strings.Repeat("x", maxLaunchDiagnosticBytes) + "\nstderr tail survives"

	path, err := persistLaunchFailureTo(directory, sessionID, detail)
	requireNoError(t, err)
	contents, err := os.ReadFile(path)
	requireNoError(t, err)
	saved := string(contents)

	if !strings.Contains(saved, "specific startup cause") {
		t.Fatalf("the saved diagnostic lost the first line: %.200s", saved)
	}
	if !strings.Contains(saved, "launch diagnostic truncated") {
		t.Fatalf("the saved diagnostic is not marked truncated: %.200s", saved)
	}
	if !strings.Contains(saved, "stderr tail survives") {
		t.Fatalf("the saved diagnostic lost its tail: %.200s", saved)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(directory)
		requireNoError(t, err)
		if mode := info.Mode().Perm(); mode != 0o700 {
			t.Fatalf("diagnostics directory mode = %o, want 700", mode)
		}
	}
}

// Hard-won: be5abcca: launch errors lost their actionable SSH cause and diagnostic file
func TestNotingALaunchFailureWritesTheDiagnosticAndReturnsTheReason(t *testing.T) {
	directory := t.TempDir()
	sessionID := "0123456789abcdef0123456789abcdef"
	err := fmt.Errorf("Connection closed by 10.0.0.1 port 22: %w", errors.New("connect worker"))

	detail := noteNewSessionLaunchFailureIn(directory, sessionID, err)

	if !strings.Contains(detail, "Connection closed by 10.0.0.1 port 22") {
		t.Fatalf("the returned reason keeps the underlying error text: %q", detail)
	}
	if !strings.Contains(detail, "full diagnostic saved to") {
		t.Fatalf("the reason points at the saved diagnostic: %q", detail)
	}
	contents, err := os.ReadFile(filepath.Join(directory, sessionID+"-launch-error.txt"))
	requireNoError(t, err)
	saved := string(contents)
	if !strings.Contains(saved, "Connection closed by 10.0.0.1 port 22") {
		t.Fatalf("the saved diagnostic lost the cause: %q", saved)
	}
	// The file a person opens is headed with the product's name, not the
	// internal "Hel" (launch finding R13-9).
	if !strings.HasPrefix(saved, "Mjolnir session launch failure\nsession: "+sessionID+"\n") {
		t.Fatal(saved)
	}
}

func TestPodmanInheritedGitSettingsUseGlobalScopeForEverySavedUser(t *testing.T) {
	ssh := &core.SshTarget{
		Destination: "worker@example.test",
		SSHArgs:     []string{},
	}
	podmanTargets := []*core.TargetsTargetLocator{
		{
			Kind:             core.TargetsTargetLocatorLocalPodman,
			BorrowedFrom:     nil,
			ContainerID:      "abcdef012345",
			WorkspaceStorage: core.TargetsPodmanWorkspaceLocator{},
		},
		{
			Kind:             core.TargetsTargetLocatorSshPodman,
			BorrowedFrom:     nil,
			SSH:              ssh,
			ContainerID:      "abcdef012347",
			WorkspaceStorage: core.TargetsPodmanWorkspaceLocator{},
		},
	}
	for _, locator := range podmanTargets {
		commands, err := inheritedGitSettingCommands(
			locator,
			"018f9dd2-a3b4-7c8d-9000-123456789abc",
			map[string]string{"user.email": "agent@example.test"},
		)
		requireNoError(t, err)
		if len(commands) != 1 {
			t.Fatalf("%s: %d commands, want 1", locator.Kind, len(commands))
		}
		args := strings.Join(commands[0].Args, "\n")
		if !strings.Contains(args, "--global") {
			t.Fatal(args)
		}
		if strings.Contains(args, "--system") {
			t.Fatal(args)
		}
		if strings.Contains(args, "id -u") {
			t.Fatal(args)
		}
		if !strings.Contains(args, "user.email") {
			t.Fatal(args)
		}
		if !strings.Contains(args, "agent@example.test") {
			t.Fatal(args)
		}
	}
}

func TestInheritedGitSettingsTargetOnlyIsolatedWorkers(t *testing.T) {
	ssh := &core.SshTarget{
		Destination: "worker@example.test",
		SSHArgs:     []string{"-p", "2222"},
	}
	ephemeral := []*core.TargetsTargetLocator{
		{
			Kind:             core.TargetsTargetLocatorLocalPodman,
			BorrowedFrom:     nil,
			ContainerID:      "abcdef012345",
			WorkspaceStorage: core.TargetsPodmanWorkspaceLocator{},
		},
		{
			Kind:         core.TargetsTargetLocatorAppleContainer,
			BorrowedFrom: nil,
			ContainerID:  "abcdef012346",
		},
		{
			Kind:       core.TargetsTargetLocatorAwsEc2,
			Profile:    "default",
			Region:     "us-east-1",
			InstanceID: "i-1234567890abcdef0",
			SSH:        ssh,
			Workspace:  ".local/share/hel/workspaces/018f9dd2-a3b4-7c8d-9000-123456789abc",
		},
		{
			Kind:             core.TargetsTargetLocatorSshPodman,
			BorrowedFrom:     nil,
			SSH:              ssh,
			ContainerID:      "abcdef012347",
			WorkspaceStorage: core.TargetsPodmanWorkspaceLocator{},
		},
	}
	for _, locator := range ephemeral {
		if !inheritsControllerGitSettings(locator) {
			t.Fatalf("%s does not inherit the controller's Git settings", locator.Kind)
		}
		commands, err := inheritedGitSettingCommands(
			locator,
			"018f9dd2-a3b4-7c8d-9000-123456789abc",
			map[string]string{"user.name": "- Agent O'Brien 日本語"},
		)
		requireNoError(t, err)
		if len(commands) != 1 {
			t.Fatalf("%s: %d commands, want 1", locator.Kind, len(commands))
		}
		anyArgument := func(match func(argument string) bool) bool {
			for _, argument := range commands[0].Args {
				if match(argument) {
					return true
				}
			}
			return false
		}
		if !anyArgument(func(argument string) bool { return strings.Contains(argument, "user.name") }) {
			t.Fatalf("%s: no argument names user.name: %q", locator.Kind, commands[0].Args)
		}
		if !anyArgument(func(argument string) bool {
			return strings.Contains(argument, "Agent") && strings.Contains(argument, "日本語")
		}) {
			t.Fatalf("%s: no argument carries the value: %q", locator.Kind, commands[0].Args)
		}
		if locator.Kind == core.TargetsTargetLocatorLocalPodman || locator.Kind == core.TargetsTargetLocatorSshPodman {
			joined := strings.Join(commands[0].Args, "\n")
			if !strings.Contains(joined, "--global") {
				t.Fatalf("%s: %q", locator.Kind, joined)
			}
			if strings.Contains(joined, "--system") {
				t.Fatalf("%s: %q", locator.Kind, joined)
			}
		} else {
			if !strings.Contains(strings.Join(commands[0].Args, "\n"), "--global") {
				t.Fatalf("%s: %q", locator.Kind, commands[0].Args)
			}
		}
	}

	persistent := &core.TargetsTargetLocator{
		Kind:      core.TargetsTargetLocatorSshBare,
		WorkerID:  nil,
		SSH:       ssh,
		Workspace: "/srv/hel/018f9dd2-a3b4-7c8d-9000-123456789abc",
	}
	local := &core.TargetsTargetLocator{
		Kind:       core.TargetsTargetLocatorLocalBare,
		WorkerRoot: "/var/lib/hel/workers/018f9dd2-a3b4-7c8d-9000-123456789abc",
	}
	if inheritsControllerGitSettings(persistent) {
		t.Fatal("a persistent SSH worker inherits the controller's Git settings")
	}
	if inheritsControllerGitSettings(local) {
		t.Fatal("a local bare worker inherits the controller's Git settings")
	}
	commands, err := inheritedGitSettingCommands(
		persistent,
		"018f9dd2-a3b4-7c8d-9000-123456789abc",
		map[string]string{"user.name": "Agent"},
	)
	requireNoError(t, err)
	if len(commands) != 0 {
		t.Fatalf("a persistent SSH worker got commands: %v", commands)
	}
}

func TestRawSSHTargetsSelectPermissionsAndSSHPodmanIsUnconstrained(t *testing.T) {
	ssh := core.SshConnection{
		Host:         "builder",
		User:         nil,
		IdentityFile: nil,
		ExtraArgs:    []string{},
	}
	guardian := core.TargetTemplateSshBare{
		SSH:             ssh,
		Permissions:     core.PermissionModeGuardian,
		WorkspacePrefix: ".local/share/hel/workspaces",
	}
	podman := core.TargetTemplateSshPodman{
		SSH: ssh,
		ContainerTemplate: core.ContainerTemplate{
			Gpus:             nil,
			ShmSize:          nil,
			MemoryHardLimit:  nil,
			BuildCache:       nil,
			Image:            "example.invalid/agent:latest",
			PullPolicy:       core.ImagePullPolicyAuto,
			Platform:         nil,
			CPUs:             nil,
			Memory:           nil,
			Environment:      core.NewEnvironment(),
			WorkspaceStorage: core.PodmanWorkspaceStoragePodmanVolume{},
		},
	}
	yolo := core.TargetTemplateSshBare{
		SSH:             ssh,
		Permissions:     core.PermissionModeYolo,
		WorkspacePrefix: ".local/share/hel/workspaces",
	}

	if got := (core.TargetTemplateLocalBare{}).ExecutionPolicy(); got != core.ExecutionPolicyConfiguredApprovals {
		t.Fatalf("local bare policy = %v", got)
	}
	if got := guardian.ExecutionPolicy(); got != core.ExecutionPolicyConfiguredApprovals {
		t.Fatalf("guardian SSH bare policy = %v", got)
	}
	if got := podman.ExecutionPolicy(); got != core.ExecutionPolicyUnconstrained {
		t.Fatalf("SSH Podman policy = %v", got)
	}
	if got := yolo.ExecutionPolicy(); got != core.ExecutionPolicyUnconstrained {
		t.Fatalf("yolo SSH bare policy = %v", got)
	}
}
