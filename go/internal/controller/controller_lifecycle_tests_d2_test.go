// Port of mj-controller/src/controller/lifecycle/tests.rs, lines 7218-9138 at
// Rust 1087a9799 (part D, second half): the Podman wire fake, the wait for a
// cancelled stop, the remote preflight, the report roots and the parked
// rollback. The shared fakes' helpers are in controller_lifecycle_tests_d1_test.go.

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

// podmanContainerWireFake is Rust's `ContainerWireFake` of
// `podman_managed_workspace_origin_delta_and_cutoff_quiescence_routes_through_container_exec`.
type podmanContainerWireFake struct {
	core.CommandExecutorDefaults
	files                 *lifecycleDWireFiles
	commands              async.Mutex[[]lifecycleDWireCommand]
	workerAlive           atomic.Bool
	writeReceiptOnQuiesce bool
}

func newPodmanContainerWireFake() *podmanContainerWireFake {
	return &podmanContainerWireFake{files: newLifecycleDWireFiles(nil)}
}

func (f *podmanContainerWireFake) recordedCommands() []lifecycleDWireCommand {
	var commands []lifecycleDWireCommand
	f.commands.With(func(recorded *[]lifecycleDWireCommand) { commands = slices.Clone(*recorded) })
	return commands
}

func (f *podmanContainerWireFake) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	return f.ExecuteWithoutDeadline(command)
}

func (f *podmanContainerWireFake) ExecuteCleanup(command *core.CommandSpec) (core.CommandOutput, error) {
	return f.Execute(command)
}

func (f *podmanContainerWireFake) ExecuteCleanupWithTimeout(command *core.CommandSpec, _ time.Duration) (core.CommandOutput, error) {
	return f.ExecuteCleanup(command)
}

func (f *podmanContainerWireFake) ExecuteWithStdinWithoutDeadline(command *core.CommandSpec, _ io.Reader) (core.CommandOutput, error) {
	return f.ExecuteWithoutDeadline(command)
}

func (f *podmanContainerWireFake) CancellationRequestedWithoutDeadline() bool { return false }

func (f *podmanContainerWireFake) PauseDeadline() *core.DeadlinePause {
	return core.DeadlinePauseNone()
}

func (f *podmanContainerWireFake) ExecuteWithoutDeadline(command *core.CommandSpec) (core.CommandOutput, error) {
	f.commands.With(func(recorded *[]lifecycleDWireCommand) {
		*recorded = append(*recorded, lifecycleDWireCommand{program: command.Program, args: slices.Clone(command.Args)})
	})
	joined := strings.Join(command.Args, " ")
	if answer, ok := batchedSuspendProbeAnswer(
		command,
		f.files.get,
		f.workerAlive.Load,
		"https://example.com/app.git",
	); ok {
		return answer, nil
	}
	if strings.Contains(joined, "worker identity-alive") {
		return lifecycleDAliveAnswer(f.workerAlive.Load()), nil
	}
	if strings.Contains(joined, "worker quiesce") {
		operationIndex := slices.Index(command.Args, "--operation")
		if operationIndex < 0 {
			panic("called `Option::unwrap()` on a `None` value")
		}
		operation := command.Args[operationIndex+1]
		checkoutIndex := slices.Index(command.Args, "--checkout")
		if checkoutIndex < 0 {
			panic("called `Option::unwrap()` on a `None` value")
		}
		checkout := command.Args[checkoutIndex+1]
		if checkout != "/workspace/0123456789abcdef0123456789abcde2" {
			panic(fmt.Sprintf("assertion `left == right` failed\n  left: %s\n right: %s",
				core.RustDebugString(checkout), core.RustDebugString("/workspace/0123456789abcdef0123456789abcde2")))
		}
		f.files.put(core.WorkerSuspendRequest, lifecycleDSerdeJSON(core.SuspendRequest{
			Operation:     operation,
			Worker:        core.WorkerIdentity{Pid: 17, Start: 55},
			Checkout:      checkout,
			ChildSessions: []string{},
		}))
		f.workerAlive.Store(false)
		return lifecycleDEmptyOutput(), nil
	}
	if answer, ok := lifecycleDServeWireFile(f.files, command, joined, []string{
		core.WorkerSuspendAccepted,
		core.WorkerSuspendCapability,
		core.WorkerSuspendRequest,
		core.WorkerSuspendReceipt,
		core.WorkerSuspendProgress,
		core.WorkerSuspendRestart,
	}); ok {
		return answer, nil
	}
	_ = f.writeReceiptOnQuiesce
	return core.CommandOutput{}, fmt.Errorf("unexpected command: %s %s", command.Program, lifecycleDDebugStrings(command.Args))
}

func TestPodmanManagedWorkspaceOriginDeltaAndCutoffQuiescenceRoutesThroughContainerExec(t *testing.T) {
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	ctx := t.Context()

	sessionID := "0123456789abcdef0123456789abcde2"
	containerID, err := core.ResourceName(sessionID)
	requireNoError(t, err)
	volume := containerID + "-workspace"
	session := store.CheckpointTestSession(sessionID)
	session.TargetTemplateID = "local-podman"
	session.BundleID = "bundle"
	session.Target = core.TargetLocatorLocalPodman{
		BorrowedFrom:     nil,
		ContainerID:      containerID,
		WorkspaceStorage: core.PodmanWorkspaceLocatorVolume{Name: volume},
	}
	workspace := "/workspace/" + sessionID
	session.ContainerWorkspace = &workspace
	config := core.DefaultConfig()
	config.Targets["local-podman"] = lifecycleDPodmanTemplate()
	if config.Bundles == nil {
		config.Bundles = map[string]core.ProjectBundle{}
	}
	github := "owner/app"
	config.Bundles["bundle"] = core.ProjectBundle{
		PrimaryRepo: "app",
		Repositories: []core.ProjectRepository{{
			ID:           "app",
			Github:       &github,
			MbxNamespace: nil,
			Local:        nil,
			Destination:  "app",
			GitRef:       nil,
		}},
	}
	controller := lifecycleDController(cloneConfigForTest(config), session)

	fake := newPodmanContainerWireFake()
	fake.workerAlive.Store(true)
	fake.files.put(core.WorkerSuspendCapability, lifecycleDSerdeJSON(core.WorkerIdentity{Pid: 17, Start: 55}))

	policy, err := controller.explicitSuspendExportPolicyWithExecutor(sessionID, fake)
	requireNoError(t, err)
	if policy != checkpointExportPolicyOriginDelta {
		t.Fatalf("export policy = %v, want OriginDelta", policy)
	}

	attempt, err := originDeltaSuspendLoad(&controller, sessionID, fake)
	requireNoError(t, err)
	capable, err := attempt.workerCapable(fake)
	requireNoError(t, err)
	if !capable {
		t.Fatal("the worker is not capable")
	}
	requireNoError(t, attempt.accept(fake, false, false))
	requireNoError(t, attempt.requestStop(fake))
	// The worker exited without proving quiescence. The capture worker,
	// which holds the root lock, owns that proof.
	requireNoError(t, attempt.waitForStop(ctx, fake))
	if receipt, present, err := attempt.receipt(fake); err != nil || present {
		t.Fatalf("receipt = %+v, present = %v, err = %v; want none", receipt, present, err)
	}

	commands := fake.recordedCommands()
	if len(commands) == 0 {
		t.Fatal("no command ran")
	}
	for _, command := range commands {
		if command.program != "podman" || len(command.args) == 0 || command.args[0] != "exec" {
			t.Fatalf("expected all commands via podman exec, got: %v", commands)
		}
	}

	// History-cutoff container session selects OriginDeltaCutoff and still loads OriginDeltaSuspend.
	cutoffSession := session
	cutoffSession.Checkout = &core.ExactCheckout{
		RepositoryID:   "app",
		Commit:         "0123456789abcdef0123456789abcdef01234567",
		Branch:         nil,
		NoLaterHistory: true,
	}
	cutoffController := lifecycleDController(config, cutoffSession)
	cutoffPolicy, err := cutoffController.explicitSuspendExportPolicyWithExecutor(sessionID, fake)
	requireNoError(t, err)
	if cutoffPolicy != checkpointExportPolicyOriginDeltaCutoff {
		t.Fatalf("cutoff export policy = %v, want OriginDeltaCutoff", cutoffPolicy)
	}
	cutoffAttempt, err := originDeltaSuspendLoad(&cutoffController, sessionID, fake)
	requireNoError(t, err)
	if !cutoffAttempt.accepted() {
		t.Fatal("the cutoff attempt does not read the accepted suspend")
	}
}

func TestSuspendWaitIsWorkerOwnedReturnsTrueWithoutIoForUnreachableSshAndPodmanTargets(t *testing.T) {
	sshID := "0123456789abcdef0123456789abcde3"
	sshSession := store.CheckpointTestSession(sshID)
	sshSession.State = core.SessionStateClosing
	sshSession.TargetTemplateID = "ssh-bare"
	sshSession.Target = core.TargetLocatorSshBare{Host: "192.0.2.1", Workspace: "/unreachable/clone", WorkerID: &sshID}
	unreachableClone := "/unreachable/clone"
	sshSession.ProjectDirectory = &unreachableClone
	sshSession.ManagedWorktree = lifecycleDSSHClone("/unreachable/repo", "/unreachable/clone", "mj/test", "user@192.0.2.1")

	podmanID := "0123456789abcdef0123456789abcde4"
	containerID, err := core.ResourceName(podmanID)
	requireNoError(t, err)
	podmanSession := store.CheckpointTestSession(podmanID)
	podmanSession.State = core.SessionStateClosing
	podmanSession.TargetTemplateID = "local-podman"
	podmanSession.BundleID = "bundle"
	podmanSession.Target = core.TargetLocatorLocalPodman{
		BorrowedFrom:     nil,
		ContainerID:      containerID,
		WorkspaceStorage: core.PodmanWorkspaceLocatorVolume{Name: containerID + "-workspace"},
	}

	config := core.DefaultConfig()
	config.Targets["ssh-bare"] = lifecycleDSSHBareTemplate("192.0.2.1", "user")
	config.Targets["local-podman"] = lifecycleDPodmanTemplate()
	controller := lifecycleDController(config, sshSession, podmanSession)

	// Must decide from daemon state alone without touching unreachable SSH/Podman targets.
	if !controller.SuspendWaitIsWorkerOwned(sshID) {
		t.Fatal("the SSH clone's suspend wait is not worker-owned")
	}
	if !controller.SuspendWaitIsWorkerOwned(podmanID) {
		t.Fatal("the Podman session's suspend wait is not worker-owned")
	}
	controller.State.Sessions.IndexMut(sshID).ManagedWorktree = nil
	if !controller.SuspendWaitIsWorkerOwned(sshID) {
		t.Fatal("the SSH session without a managed worktree is not worker-owned")
	}
}

// waitForStopUncancelledTargetFake is Rust's `UncancelledTargetFake` of
// `wait_for_stop_runs_shutdown_only_commands_after_cancellation_on_non_local_target`:
// a target whose supervisor was cancelled by a person. It refuses every
// command except those marked shutdown-only.
type waitForStopUncancelledTargetFake struct {
	core.CommandExecutorDefaults
	files      *lifecycleDWireFiles
	alivePolls *atomic.Int64
	cancelled  bool
	// Daemon shutdown, which `shutdownAfterFirstPoll` starts while the first
	// liveness poll runs.
	shutdown               *atomic.Bool
	shutdownAfterFirstPoll bool
}

func newWaitForStopUncancelledTargetFake() *waitForStopUncancelledTargetFake {
	return &waitForStopUncancelledTargetFake{
		files:      newLifecycleDWireFiles(nil),
		alivePolls: new(atomic.Int64),
		shutdown:   new(atomic.Bool),
	}
}

func (f *waitForStopUncancelledTargetFake) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	return f.ExecuteWithoutDeadline(command)
}

func (f *waitForStopUncancelledTargetFake) ExecuteCleanup(command *core.CommandSpec) (core.CommandOutput, error) {
	return f.Execute(command)
}

func (f *waitForStopUncancelledTargetFake) ExecuteCleanupWithTimeout(command *core.CommandSpec, _ time.Duration) (core.CommandOutput, error) {
	return f.ExecuteCleanup(command)
}

func (f *waitForStopUncancelledTargetFake) ExecuteWithStdinWithoutDeadline(command *core.CommandSpec, _ io.Reader) (core.CommandOutput, error) {
	return f.ExecuteWithoutDeadline(command)
}

func (f *waitForStopUncancelledTargetFake) CancellationRequested() bool { return f.cancelled }

func (f *waitForStopUncancelledTargetFake) CancellationRequestedWithoutDeadline() bool {
	return f.cancelled
}

func (f *waitForStopUncancelledTargetFake) ShutdownInterrupted() bool { return f.shutdown.Load() }

func (f *waitForStopUncancelledTargetFake) PauseDeadline() *core.DeadlinePause {
	return core.DeadlinePauseNone()
}

func (f *waitForStopUncancelledTargetFake) ExecuteWithoutDeadline(command *core.CommandSpec) (core.CommandOutput, error) {
	if f.cancelled && !command.IsShutdownOnly() {
		return core.CommandOutput{}, errors.New("cancelled executor must not run target commands")
	}
	if f.shutdown.Load() {
		return core.CommandOutput{}, errors.New("interrupted by daemon shutdown")
	}
	joined := strings.Join(command.Args, " ")
	if answer, ok := batchedSuspendProbeAnswer(
		command,
		f.files.get,
		// Alive on the first bounded wait, dead on the second.
		func() bool {
			first := f.alivePolls.Add(1)-1 == 0
			if f.shutdownAfterFirstPoll {
				f.shutdown.Store(true)
			}
			return first
		},
		"",
	); ok {
		// Shutdown that begins while the command runs kills it.
		if f.shutdown.Load() {
			return core.CommandOutput{}, errors.New("interrupted by daemon shutdown")
		}
		return answer, nil
	}
	if answer, ok := lifecycleDServeWireFile(f.files, command, joined, []string{
		core.WorkerSuspendAccepted,
		core.WorkerSuspendRequest,
		core.WorkerSuspendReceipt,
		core.WorkerSuspendProgress,
		core.WorkerSuspendRestart,
	}); ok {
		return answer, nil
	}
	return core.CommandOutput{}, fmt.Errorf("unexpected command: %s %s", command.Program, lifecycleDDebugStrings(command.Args))
}

func TestWaitForStopRunsShutdownOnlyCommandsAfterCancellationOnNonLocalTarget(t *testing.T) {
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	ctx := t.Context()

	sessionID := "0123456789abcdef0123456789abcde5"
	clone := "/remote/repo/.mj/clones/" + sessionID
	session := store.CheckpointTestSession(sessionID)
	session.State = core.SessionStateClosing
	session.TargetTemplateID = "ssh-bare"
	session.Target = core.TargetLocatorSshBare{Host: "remote.example", Workspace: clone, WorkerID: &sessionID}
	session.ProjectDirectory = &clone
	session.ManagedWorktree = lifecycleDSSHClone("/remote/repo", clone, "mj/cancel-test", "user@remote.example")
	config := core.DefaultConfig()
	config.Targets["ssh-bare"] = lifecycleDSSHBareTemplate("remote.example", "user")
	controller := lifecycleDController(config, session)
	PersistControllerFixture(&controller)

	operation := "origin-delta-suspend-cancel-1"
	targetFake := newWaitForStopUncancelledTargetFake()
	// `UncancelledTargetFake { cancelled: true, ..target_fake.clone() }`
	cancelledFake := *targetFake
	cancelledFake.cancelled = true
	targetFake.files.put(core.WorkerSuspendAccepted, lifecycleDSerdeJSON(operation))
	targetFake.files.put(core.WorkerSuspendRequest, lifecycleDSerdeJSON(core.SuspendRequest{
		Operation:     operation,
		Worker:        core.WorkerIdentity{Pid: 9001, Start: 77},
		Checkout:      clone,
		ChildSessions: []string{},
	}))
	targetFake.files.put(core.WorkerSuspendProgress, lifecycleDSerdeJSON(core.SuspendProgress{
		Operation:     operation,
		RemainingPids: []uint32{9002},
	}))
	targetFake.files.put(core.WorkerSuspendReceipt, lifecycleDSerdeJSON(core.SuspendReceipt{Operation: operation, Error: nil}))

	attempt, err := originDeltaSuspendLoad(&controller, sessionID, targetFake)
	requireNoError(t, err)
	requireNoError(t, attempt.waitForStop(ctx, &cancelledFake))
	receipt, present, err := attempt.receipt(targetFake)
	requireNoError(t, err)
	if !present || receipt.Error != nil {
		t.Fatalf("receipt = %+v, present = %v; want a receipt without an error", receipt, present)
	}
	if polls := targetFake.alivePolls.Load(); polls != 2 {
		t.Fatalf("alive polls = %d, want 2", polls)
	}
	if attempt.restart == nil || *attempt.restart != "operation was cancelled" {
		t.Fatal("lost restart reason")
	}

	// Shutdown arriving after the person's cancel interrupts the wait at its
	// next command, leaving the accepted request for the next daemon.
	interruptedFake := &waitForStopUncancelledTargetFake{
		files:                  newLifecycleDWireFiles(targetFake.files.snapshot()),
		alivePolls:             new(atomic.Int64),
		cancelled:              true,
		shutdown:               new(atomic.Bool),
		shutdownAfterFirstPoll: true,
	}
	loader := *interruptedFake
	loader.cancelled = false
	loader.shutdownAfterFirstPoll = false
	interrupted, err := originDeltaSuspendLoad(&controller, sessionID, &loader)
	requireNoError(t, err)
	waitErr := interrupted.waitForStop(ctx, interruptedFake)
	if waitErr == nil {
		t.Fatal("the wait ended without the shutdown interrupting it")
	}
	if !strings.Contains(alternateErrorText(waitErr), "interrupted by daemon shutdown") {
		t.Fatalf("the error does not name the shutdown: %s", alternateErrorText(waitErr))
	}
	if !hasLifecycleFailureReason(waitErr, sessiontypes.LifecycleFailureReasonSuspendPending) {
		t.Fatalf("the error does not carry SuspendPending: %s", alternateErrorText(waitErr))
	}
	if !interruptedFake.files.has(core.WorkerSuspendRequest) {
		t.Fatal("the accepted request did not survive the interrupted wait")
	}
}

type remotePreflightStageFake struct {
	core.CommandExecutorDefaults
	oldPreflightCalls       async.Mutex[int]
	stagedPreflightBinaries async.Mutex[[]string]
	cleanedPaths            async.Mutex[[]string]
}

func (f *remotePreflightStageFake) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	if command.Purpose == "identify worker preflight protocol" {
		return core.CommandOutput{Stdout: []byte("older-build\n")}, nil
	}
	joined := strings.Join(command.Args, " ")
	if answer, ok := batchedSuspendProbeAnswer(
		command,
		func(string) ([]byte, bool) { return nil, false },
		func() bool { return false },
		"https://example.com/org/repo.git",
	); ok {
		return answer, nil
	}
	if strings.Contains(joined, "uname") {
		return core.CommandOutput{Status: 0, Stdout: []byte("Linux x86_64\n"), Stderr: []byte{}}, nil
	}
	if strings.HasPrefix(command.Purpose, "read suspend record ") {
		return core.CommandOutput{Status: 44, Stdout: []byte{}, Stderr: []byte{}}, nil
	}
	if command.Purpose == "discard private worker staging" {
		f.cleanedPaths.With(func(cleaned *[]string) { *cleaned = append(*cleaned, joined) })
		return lifecycleDEmptyOutput(), nil
	}
	return lifecycleDEmptyOutput(), nil
}

func (f *remotePreflightStageFake) ExecuteCleanup(command *core.CommandSpec) (core.CommandOutput, error) {
	return f.Execute(command)
}

func (f *remotePreflightStageFake) ExecuteCleanupWithTimeout(command *core.CommandSpec, _ time.Duration) (core.CommandOutput, error) {
	return f.ExecuteCleanup(command)
}

func (f *remotePreflightStageFake) ExecuteWithStdin(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	stdinBytes, err := io.ReadAll(input)
	if err != nil {
		return core.CommandOutput{}, err
	}
	if command.Purpose == "suspend preflight target" {
		var spec core.WorkerSuspendPreflightSpec
		if err := json.Unmarshal(stdinBytes, &spec); err != nil {
			panic(fmt.Sprintf("called `Result::unwrap()` on an `Err` value: %v", err))
		}
		if spec.SessionID != "remote-old-worker" {
			panic(fmt.Sprintf("assertion `left == right` failed\n  left: %s\n right: %s",
				core.RustDebugString(spec.SessionID), core.RustDebugString("remote-old-worker")))
		}
		if index := slices.IndexFunc(command.Args, func(argument string) bool { return strings.Contains(argument, "hel.prepared-") }); index >= 0 {
			staged := command.Args[index]
			f.stagedPreflightBinaries.With(func(binaries *[]string) { *binaries = append(*binaries, staged) })
		} else {
			f.oldPreflightCalls.With(func(calls *int) { *calls++ })
		}
		result := core.WorkerSuspendPreflightResult{
			AcceptedOrigins: map[string]*string{},
			Untracked:       []core.UntrackedPath{{Checkout: core.DefaultCheckoutKey(), Path: "scratch.txt"}},
			Blockers: []core.SuspendBlocker{{
				Kind:      core.SuspendBlockerUncopyableKeepFiles,
				Paths:     []string{".mj/keep/" + spec.SessionID + "/cache/socket"},
				SkipPaths: []string{"cache/socket"},
			}},
			// A Windows target's paths, read by a daemon on any system.
			KeepDirs: []core.KeepDir{
				{Checkout: core.DefaultCheckoutKey(), Path: `C:\repo\.mj\keep`},
				{Checkout: core.DefaultCheckoutKey(), SessionID: spec.SessionID, Path: `C:\repo\.mj\keep\` + spec.SessionID},
				{Checkout: core.CheckoutKey{RepositoryID: "docs"}, SessionID: spec.SessionID, Path: `C:\docs\.mj\keep\` + spec.SessionID},
			},
		}
		for _, repo := range spec.Repositories {
			result.AcceptedOrigins[repo.ID] = nil
		}
		return core.CommandOutput{Stdout: lifecycleDSerdeJSON(result)}, nil
	}
	return lifecycleDEmptyOutput(), nil
}

func (f *remotePreflightStageFake) ExecuteWithoutDeadline(command *core.CommandSpec) (core.CommandOutput, error) {
	return f.Execute(command)
}

func (f *remotePreflightStageFake) ExecuteWithStdinWithoutDeadline(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	return f.ExecuteWithStdin(command, input)
}

func (f *remotePreflightStageFake) CancellationRequestedWithoutDeadline() bool { return false }

func (f *remotePreflightStageFake) PauseDeadline() *core.DeadlinePause {
	return core.DeadlinePauseNone()
}

func TestRemoteSuspendPreflightStagesCurrentWorkerWhenInstalledBuildIsOlder(t *testing.T) {
	const child = "MJ_TEST_REMOTE_PREFLIGHT_STAGED_WORKER"
	var directory string
	if _, ok := os.LookupEnv(child); !ok {
		directory = t.TempDir()
		workerBin := filepath.Join(directory, "fake-current-worker")
		requireNoError(t, os.WriteFile(workerBin, []byte(fmt.Sprintf("#!/bin/sh\n# %s\nexit 0\n", core.WorkerBuildStamp())), 0o666))
		requireNoError(t, os.Chmod(workerBin, 0o755))
	}
	if !lifecycleDRunChild(t, child, directory, func(test *targets.IsolatedTest) {
		test.Env("MJ_INSTANCE", "remote-preflight-staged").
			Env("MJ_WORKER_BINARY", filepath.Join(directory, "fake-current-worker"))
	}) {
		return
	}

	sessionID := "remote-old-worker"
	clone := "/home/dev/repo/.mj/clones/remote-old-worker"
	session := store.CheckpointTestSession(sessionID)
	session.State = core.SessionStateRunning
	session.TargetTemplateID = "ssh-dev"
	session.Target = core.TargetLocatorSshBare{Host: "example.test", Workspace: clone, WorkerID: &sessionID}
	session.ProjectDirectory = &clone
	session.ManagedWorktree = lifecycleDSSHClone("/home/dev/repo", clone, "mj/remote-old-worker", "dev@example.test")
	config := core.DefaultConfig()
	config.Targets["ssh-dev"] = lifecycleDSSHBareTemplate("example.test", "dev")
	controller := lifecycleDController(config, session)

	fake := &remotePreflightStageFake{}
	preflight, err := controller.SuspendPreflight(sessionID, false, false, false, fake)
	if err != nil {
		t.Fatalf("preflight must succeed by staging current worker when installed build is older: %v", err)
	}
	if len(preflight.Blockers) != 1 || !slices.Equal(preflight.Blockers[0].SkipPaths, []string{"cache/socket"}) {
		t.Fatalf("lost source skip paths in preflight: %+v", preflight.Blockers)
	}
	var oldCalls int
	fake.oldPreflightCalls.With(func(calls *int) { oldCalls = *calls })
	if oldCalls != 0 {
		t.Fatalf("old preflight calls = %d, want 0", oldCalls)
	}
	var staged []string
	fake.stagedPreflightBinaries.With(func(binaries *[]string) { staged = slices.Clone(*binaries) })
	if len(staged) != 1 {
		t.Fatalf("expected one staged preflight invocation, got %d", len(staged))
	}
	stagedStart := strings.Index(staged[0], "hel.prepared-")
	if stagedStart < 0 {
		t.Fatal("expected hel.prepared- in staged command")
	}
	var stagedName strings.Builder
	for _, character := range staged[0][stagedStart:] {
		isASCIIAlphanumeric := character >= '0' && character <= '9' || character >= 'a' && character <= 'z' || character >= 'A' && character <= 'Z'
		if !(isASCIIAlphanumeric || character == '.' || character == '-' || character == '_') {
			break
		}
		stagedName.WriteRune(character)
	}
	if !strings.HasPrefix(stagedName.String(), "hel.prepared-") {
		t.Fatalf("staged name = %q", stagedName.String())
	}
	var cleaned []string
	fake.cleanedPaths.With(func(paths *[]string) { cleaned = slices.Clone(*paths) })
	if !slices.ContainsFunc(cleaned, func(command string) bool { return strings.Contains(command, stagedName.String()) }) {
		t.Fatalf("expected drop guard to clean up staged binary %s", stagedName.String())
	}
	if len(preflight.Untracked) != 1 {
		t.Fatalf("untracked = %d, want 1", len(preflight.Untracked))
	}
	if preflight.Untracked[0].Path != "scratch.txt" {
		t.Fatalf("untracked path = %q, want scratch.txt", preflight.Untracked[0].Path)
	}
	if len(preflight.KeepDirs) != 3 || preflight.KeepDirs[0].Title != "workspace: Loose files in .mj/keep" ||
		preflight.KeepDirs[1].Title != "workspace: This session" || preflight.KeepDirs[2].Title != "docs: This session" {
		t.Fatalf("keep directory titles: %+v", preflight.KeepDirs)
	}
}

func TestCheckpointReportRootsFollowTheEnvironmentBindingAfterOwnedChildRegistration(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	root := t.TempDir()
	borrowedID := "0123456789abcdef0123456789abcdef"
	ownedID := "123456789abcdef0123456789abcdef0"
	controller := failedSubagentController(filepath.Join(root, borrowedID), borrowedID)
	borrowedRoot := seedChildReports(t, &controller, borrowedID, root)
	parentID := controller.State.Subagents.Index(borrowedID).ParentSessionID
	relation := failedSubagentRelation(ownedID)
	relation.ParentSessionID = parentID
	relation.RequestKey = "own-environment-report"
	relation.Orchestrator = true
	owned := store.CheckpointTestSession(ownedID)
	project := filepath.Join(root, "owned-project")
	requireNoError(t, os.Mkdir(project, 0o777))
	owned.TargetTemplateID = "local"
	owned.Target = core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(root, ownedID)}
	owned.ProjectDirectory = &project
	requireNoError(t, store.RegisterSubagentWithStartup(&owned, &relation, []store.StartupDelivery{}, nil, nil, true))
	loaded, err := store.LoadState()
	requireNoError(t, err)
	controller.State = loaded
	backend, _, err := controller.workerPlacement(t.Context(), ownedID)
	requireNoError(t, err)
	requireNoError(t, controller.prepareSubagentReportDir(ownedID, &backend, core.ProcessExecutor{}))
	registered, err := store.LoadSubagentReport(ownedID)
	requireNoError(t, err)
	if registered.ReportDir == nil {
		t.Fatal("the owned child has no report directory")
	}
	report := *registered.ReportDir
	if info, err := os.Stat(report); err != nil || !info.IsDir() {
		t.Fatalf("report directory %q: %v", report, err)
	}
	requireReportDirectories := func(sessionID string, want []string, message string) {
		t.Helper()
		inputs, err := controller.LiveSyncInputs(sessionID, core.ProcessExecutor{}, nil)
		requireNoError(t, err)
		if !slices.Equal(inputs.ReportDirectories, want) {
			t.Fatalf("%s: report directories of %s = %v, want %v", message, sessionID, inputs.ReportDirectories, want)
		}
	}
	borrowedReport := filepath.Join(borrowedRoot, borrowedID)
	requireReportDirectories(parentID, []string{borrowedReport}, "before the move")
	requireReportDirectories(ownedID, []string{report}, "before the move")
	// Moving the owning child to a new workspace layout (as Resume does) refreshes
	// its persisted report_dir and launch env before staging worker files.
	movedProject := filepath.Join(root, "resumed-owned-project")
	requireNoError(t, os.Mkdir(movedProject, 0o777))
	moved := *controller.State.Sessions.Index(ownedID)
	moved.ProjectDirectory = &movedProject
	requireNoError(t, store.SaveSession(&moved))
	loaded, err = store.LoadState()
	requireNoError(t, err)
	controller.State = loaded
	movedBackend, _, err := controller.workerPlacement(t.Context(), ownedID)
	requireNoError(t, err)
	requireNoError(t, controller.prepareSubagentReportDir(ownedID, &movedBackend, core.ProcessExecutor{}))
	movedRecord, err := store.LoadSubagentReport(ownedID)
	requireNoError(t, err)
	if movedRecord.ReportDir == nil {
		t.Fatal("the moved child has no report directory")
	}
	movedReport := *movedRecord.ReportDir
	canonicalMoved, err := core.EvalSymlinks(movedProject)
	requireNoError(t, err)
	if !core.PathStartsWith(movedReport, canonicalMoved) {
		t.Fatalf("moved report %q does not start with %q", movedReport, canonicalMoved)
	}
	if info, err := os.Stat(movedReport); err != nil || !info.IsDir() {
		t.Fatalf("moved report directory %q: %v", movedReport, err)
	}
	controller.Config.Profiles["codex"] = core.NewHarnessProfile(core.HarnessKindCodex, filepath.Join(root, "codex-profile"))
	launch, _, _, err := controller.sessionLaunchConfig(ownedID, &movedBackend, workerstaging.LaunchHistoryStored{})
	requireNoError(t, err)
	if got, ok := launch.Environment[core.ChildReportDirEnv]; !ok || got != movedReport {
		t.Fatalf("%s = %q, present = %v; want %q", core.ChildReportDirEnv, got, ok, movedReport)
	}
	requireNoError(t, store.DeleteSession(borrowedID))
	loaded, err = store.LoadState()
	requireNoError(t, err)
	controller.State = loaded
	requireReportDirectories(parentID, []string{borrowedReport},
		"the environment retains the borrower report after the borrower is stopped and removed")
}

// Hard-won: #1714: a Restart after a failed in-place Move re-recorded the
// child's unchanged report directory; the `subagent_handbacks` upsert fired the
// report trigger, whose `INSERT OR IGNORE` still raised the environment
// ledger's UNIQUE constraint and left the session in Error.
func TestRestartAfterAFailedInPlaceMoveRecordsAnUnchangedReportDirectoryOnce(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	root := t.TempDir()
	// This borrowed child republishes the parent environment the owned child
	// below registers under.
	borrowedID := "0123456789abcdef0123456789abcdef"
	childID := "123456789abcdef0123456789abcdef0"
	controller := failedSubagentController(filepath.Join(root, borrowedID), borrowedID)
	seedChildReports(t, &controller, borrowedID, root)
	parentID := controller.State.Subagents.Index(borrowedID).ParentSessionID
	relation := failedSubagentRelation(childID)
	relation.ParentSessionID = parentID
	relation.RequestKey = "restart-after-failed-move"
	child := store.CheckpointTestSession(childID)
	project := filepath.Join(root, "project-owned")
	requireNoError(t, os.Mkdir(project, 0o777))
	child.TargetTemplateID = "local"
	child.Target = core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(root, childID)}
	child.ProjectDirectory = &project
	requireNoError(t, store.RegisterSubagentWithStartup(&child, &relation, []store.StartupDelivery{}, nil, nil, true))
	loaded, err := store.LoadState()
	requireNoError(t, err)
	controller.State = loaded
	backend, _, err := controller.workerPlacement(t.Context(), childID)
	requireNoError(t, err)
	requireNoError(t, controller.prepareSubagentReportDir(childID, &backend, core.ProcessExecutor{}))
	registered, err := store.LoadSubagentReport(childID)
	requireNoError(t, err)
	if registered.ReportDir == nil {
		t.Fatal("the child has no report directory")
	}
	report := *registered.ReportDir
	if info, err := os.Stat(report); err != nil || !info.IsDir() {
		t.Fatalf("report directory %q: %v", report, err)
	}
	failed := SourceRecoveryOperation(controller.State.Sessions.Index(childID))
	failed.InPlace = true
	failed.Phase = core.MovePhaseFailed
	failure := "Directory not empty (os error 39)"
	failed.Error = &failure
	requireNoError(t, store.SaveMoveOperation(&failed))
	// The step Restart's in-place restore reaches after resetting the worker
	// root: the report directory the failed Move left in place is prepared
	// again. A retried restore may prepare it once more.
	requireNoError(t, controller.prepareSubagentReportDir(childID, &backend, core.ProcessExecutor{}))
	requireNoError(t, controller.prepareSubagentReportDir(childID, &backend, core.ProcessExecutor{}))
	environment, err := store.SessionEnvironment(childID)
	requireNoError(t, err)
	if environment == nil {
		t.Fatal("the child has no environment")
	}
	reports, err := store.EnvironmentReports(environment.ID)
	requireNoError(t, err)
	if want := [][2]string{{childID, report}}; !slices.Equal(reports, want) {
		t.Fatalf("an unchanged report directory is one environment obligation: reports = %v, want %v", reports, want)
	}
}

// parkingQuiescentSessionProbe is Rust's `Probe` of
// `parking_a_quiescent_session_yields_admission_and_stops_bounded_before_any_write`.
type parkingQuiescentSessionProbe struct {
	core.CommandExecutorDefaults
	events async.Mutex[[]string]
}

func (p *parkingQuiescentSessionProbe) push(event string) {
	p.events.With(func(events *[]string) { *events = append(*events, event) })
}

func (p *parkingQuiescentSessionProbe) recorded() []string {
	events := []string{}
	p.events.With(func(recorded *[]string) { events = append(events, *recorded...) })
	return events
}

func (p *parkingQuiescentSessionProbe) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	p.push(fmt.Sprintf("stop shutdown_only=%t", command.IsShutdownOnly()))
	return lifecycleDEmptyOutput(), nil
}

func (p *parkingQuiescentSessionProbe) ExecuteCleanup(command *core.CommandSpec) (core.CommandOutput, error) {
	return p.Execute(command)
}

func (p *parkingQuiescentSessionProbe) ExecuteCleanupWithTimeout(*core.CommandSpec, time.Duration) (core.CommandOutput, error) {
	p.push("bounded")
	return core.CommandOutput{}, errors.New("no fixed deadline may bound the worker stop")
}

func (p *parkingQuiescentSessionProbe) BeginResumableWork() error {
	p.push("yield admission")
	return nil
}

func (p *parkingQuiescentSessionProbe) EndResumableWork(string) error {
	p.push("readmit")
	return errors.New("the daemon handoff closed admission")
}

func (p *parkingQuiescentSessionProbe) ExecuteWithStdin(command *core.CommandSpec, _ io.Reader) (core.CommandOutput, error) {
	return p.Execute(command)
}

func (p *parkingQuiescentSessionProbe) ExecuteWithoutDeadline(command *core.CommandSpec) (core.CommandOutput, error) {
	return p.Execute(command)
}

func (p *parkingQuiescentSessionProbe) ExecuteWithStdinWithoutDeadline(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	return p.ExecuteWithStdin(command, input)
}

func (p *parkingQuiescentSessionProbe) CancellationRequestedWithoutDeadline() bool { return false }

func (p *parkingQuiescentSessionProbe) PauseDeadline() *core.DeadlinePause {
	return core.DeadlinePauseNone()
}

// Parking a quiescent session after a refused suspend stops its worker under
// the shutdown-only view with no fixed deadline, yields admission around
// the stop, and requires the readmission before anything durable is written:
// a handoff that closed admission leaves `Parked` unwritten for the next
// daemon.
func TestParkingAQuiescentSessionYieldsAdmissionAndStopsBeforeAnyWrite(t *testing.T) {
	const sessionID = "parked-rollback-bounds"
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)

	controller := StoppedPodmanCleanupController(sessionID)
	controller.State.Sessions.IndexMut(sessionID).State = core.SessionStateClosing
	PersistControllerFixture(&controller)
	admission := store.SessionAdmission(sessionID)
	probe := &parkingQuiescentSessionProbe{}
	cleanup := core.NewShutdownOnly(probe)
	refused := errors.New("suspend refused")
	_, outcome := store.RunAdmitted(t.Context(), &admission, sessionID, func(ctx context.Context) (struct{}, error) {
		return struct{}{}, controller.parkQuiescentSession(ctx, sessionID, probe, cleanup, refused)
	})
	if outcome == nil {
		t.Fatal("parking succeeded although the readmission was refused")
	}

	if !strings.Contains(alternateErrorText(outcome), "the daemon handoff closed admission") {
		t.Fatalf("outcome: %s", alternateErrorText(outcome))
	}
	if got, want := probe.recorded(), []string{
		"yield admission",
		"stop shutdown_only=true",
		"readmit",
	}; !slices.Equal(got, want) {
		t.Fatalf("events = %q, want %q", got, want)
	}
	if got := controller.State.Sessions.Index(sessionID).State; got != core.SessionStateClosing {
		t.Fatalf("a refused readmission leaves the record for the next daemon: state = %q, want Closing", got)
	}
}

func TestSuspendStartsStoppedErrorTargetBeforeAcceptance(t *testing.T) {
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	const id = "0123456789abcdef0123456789abcde2"
	ctl := StoppedPodmanCleanupController(id)
	PersistControllerFixture(&ctl)
	admission := store.SessionAdmission(id)
	for _, tc := range []struct {
		state       core.SessionState
		historyOnly bool
	}{{core.SessionStateError, false}, {core.SessionStateError, true}, {core.SessionStateParked, true}, {core.SessionStateRunning, true}} {
		historyOnly := tc.historyOnly
		t.Run(fmt.Sprintf("%s/historyOnly=%t", tc.state, historyOnly), func(t *testing.T) {
			ctl.State.Sessions.IndexMut(id).State = tc.state
			wire := newPodmanContainerWireFake()
			status := "stopped"
			probed := false
			executor := &checkpointTestsExecutor{execute: func(cmd *core.CommandSpec) (core.CommandOutput, error) {
				switch cmd.Purpose {
				case "check for Mjolnir session container":
					return podmanListing(t, id, id, status), nil
				case "inspect Mjolnir session container":
					return recoveryInspect(t, id, id, status), nil
				case "start stopped Mjolnir session container":
					status = "running"
					return core.CommandOutput{}, nil
				}
				if status != "running" {
					t.Fatalf("%s before target startup", cmd.Purpose)
				}
				switch cmd.Purpose {
				case "probe running Mjolnir session container":
					return core.CommandOutput{}, nil
				case "probe retained environment directory":
					probed = true
					if historyOnly {
						return core.CommandOutput{Status: 255}, nil
					}
					return core.CommandOutput{Stdout: []byte("absent")}, nil
				}
				return wire.Execute(cmd)
			}}
			_, err := ctl.PreflightOriginDeltaSuspension(t.Context(), &admission, id, &core.SuspendConsent{HistoryOnly: historyOnly}, CheckpointRetryWithoutCheckpoint, executor)
			requireNoError(t, err)
			if tc.state == core.SessionStateRunning {
				// A live worker records its own history-only stop.
				if probed {
					t.Fatal("history-only depended on directory probe")
				}
				return
			}
			requireNoError(t, ctl.RecordOriginDeltaSuspendAcceptance(id, tc.state, &core.SuspendConsent{HistoryOnly: historyOnly}, executor))
			if _, ok := wire.files.get(core.WorkerSuspendAccepted); !ok || probed == historyOnly {
				t.Fatal("missing checkout was not probed and accepted")
			}
		})
	}
}
