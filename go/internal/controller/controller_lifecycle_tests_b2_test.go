// Port of the tests of mj-controller/src/controller/lifecycle/tests.rs from
// `closing_a_child_recovers_a_turn_that_never_settles_after_cancellation`
// through `final_sync_failure_retains_the_stopped_checkout` (part B, second
// third): closing a child, suspending without a checkpoint and the suspend
// preflight.

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// Answers every command as a present target, except the platform probe,
// which runs for real, and records the purpose of each command and every
// notice. Rust: `ClosingExecutor`, a struct local to
// `closing_a_child_recovers_a_turn_that_never_settles_after_cancellation`.
type closingChildClosingExecutor struct {
	core.CommandExecutorDefaults
	purposes async.Mutex[[]string]
	notices  async.Mutex[[]string]
}

func (e *closingChildClosingExecutor) recordedPurposes() []string {
	purposes := []string{}
	e.purposes.With(func(recorded *[]string) { purposes = append(purposes, *recorded...) })
	return purposes
}

func (e *closingChildClosingExecutor) recordedNotices() []string {
	notices := []string{}
	e.notices.With(func(recorded *[]string) { notices = append(notices, *recorded...) })
	return notices
}

func (e *closingChildClosingExecutor) PauseDeadline() *core.DeadlinePause {
	return core.DeadlinePauseNone()
}

func (e *closingChildClosingExecutor) CancellationRequestedWithoutDeadline() bool { return false }

func (e *closingChildClosingExecutor) ExecuteWithoutDeadline(command *core.CommandSpec) (core.CommandOutput, error) {
	return e.Execute(command)
}

func (e *closingChildClosingExecutor) ExecuteWithStdinWithoutDeadline(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	return e.ExecuteWithStdin(command, input)
}

func (e *closingChildClosingExecutor) ExecuteCleanup(command *core.CommandSpec) (core.CommandOutput, error) {
	return e.Execute(command)
}

func (e *closingChildClosingExecutor) ExecuteCleanupWithTimeout(command *core.CommandSpec, _ time.Duration) (core.CommandOutput, error) {
	return e.ExecuteCleanup(command)
}

func (e *closingChildClosingExecutor) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	e.purposes.With(func(recorded *[]string) { *recorded = append(*recorded, command.Purpose) })
	if command.Purpose == "detect target platform" {
		return core.ProcessExecutor{}.Execute(command)
	}
	return core.CommandOutput{Status: 0, Stdout: []byte("present\n"), Stderr: []byte{}}, nil
}

func (e *closingChildClosingExecutor) ExecuteWithStdin(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	if _, err := io.Copy(io.Discard, input); err != nil {
		return core.CommandOutput{}, err
	}
	return e.Execute(command)
}

func (e *closingChildClosingExecutor) NotifyNotice(message l10n.Message) {
	e.notices.With(func(recorded *[]string) { *recorded = append(*recorded, message.English()) })
}

// Hard-won: #1565: a sub-agent whose turn never settled after cancellation could not be suspended and was left in error with its worker running
func TestClosingAChildRecoversATurnThatNeverSettlesAfterCancellation(t *testing.T) { //nolint:tparallel // the child runs serially with process-global state; only its parent runs subtests in parallel
	skipLocalBareOnWindows(t)
	const child = "MJ_TEST_UNSETTLED_CHILD_CLOSE"
	caseName, inChild := os.LookupEnv(child)
	if !inChild {
		t.Parallel()
		testName := t.Name()
		for _, name := range []string{"reject", "commit", "handoff"} {
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				directory := t.TempDir()
				source := filepath.Join(directory, "worker-source")
				requireNoError(t, os.WriteFile(source, []byte(core.WorkerBuildStamp()), 0o666))
				runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(lifecycleTestsModule, testName)).
					Env(child, name).
					Env("MJ_INSTANCE", "child-close-unsettled").
					Env("MJ_WORKER_BINARY", source).
					Env(core.LatchRelayJournalsBeforeClose, "notification").
					IsolatedStore(directory))
			})
		}
		return
	}
	checkpointBarrierCancelTimeout = 250 * time.Millisecond
	installIsolatedWriter(t)
	ctx := context.Background()
	data, set := os.LookupEnv("MJ_DATA_DIR")
	if !set {
		t.Fatal("MJ_DATA_DIR is not set")
	}
	requireNoError(t, os.MkdirAll(filepath.Join(data, "relay"), 0o777))
	requireNoError(t, os.WriteFile(filepath.Join(data, "relay/unsettled-cancellation"), []byte("keep running"), 0o666))
	relation := failedSubagentRelation(core.LatchRelaySession)
	parent := store.CheckpointTestSession(relation.ParentSessionID)
	projectDirectory := filepath.Join(data, "project")
	parent.ProjectDirectory = &projectDirectory
	requireNoError(t, store.SaveSession(&parent))
	controller, channels, handle := CloseCutControllerForChild(t, ctx, core.SessionStateRunning, true, &relation)
	controller.Config.Targets["local"] = core.TargetTemplateLocalBare{}
	session := controller.State.Sessions.GetMut(core.LatchRelaySession)
	session.Checkpoint = nil
	session.ProjectDirectory = &projectDirectory
	PersistControllerFixture(&controller)
	workerRoot := filepath.Join(data, "workers", core.LatchRelaySession)
	requireNoError(t, os.MkdirAll(workerRoot, 0o777))
	requireNoError(t, os.WriteFile(filepath.Join(workerRoot, "private"), []byte("keep until synced"), 0o666))
	// Reconnect uses the existing relay fake in checkpoint-only mode, reading
	// the same durable journal after the old connection is stopped.
	executable, err := os.Executable()
	requireNoError(t, err)
	launcher := fmt.Sprintf(
		"#!/bin/sh\nexport %s=%s\nexport %s=1\n%s -test.run %s\n",
		core.LatchRelayRoot, core.PosixQuote(filepath.Join(data, "relay")),
		core.LatchCheckpointOnly,
		core.PosixQuote(executable), core.PosixQuote("^"+LatchRelayChildTest+"$"),
	)
	requireNoError(t, os.WriteFile(filepath.Join(workerRoot, "hel"), []byte(launcher), 0o666))
	requireNoError(t, os.Chmod(filepath.Join(workerRoot, "hel"), 0o755))

	executor := &closingChildClosingExecutor{}
	var beforeCloseCalls atomic.Int64
	rejectClose := caseName == "reject"
	consent := core.SuspendConsent{Interrupt: true}
	requireNoError(t, store.SaveSuspensionIntent(session, nil, &consent))
	session.State = core.SessionStateClosing
	beforeClose := func(context.Context) error {
		if calls := beforeCloseCalls.Add(1) - 1; calls != 0 {
			panic(fmt.Sprintf("before_close ran %d times before", calls))
		}
		if _, err := os.Stat(filepath.Join(data, "relay/cancellation-accepted")); err != nil {
			panic(fmt.Sprintf("the cancellation was not accepted before the close: %v", err))
		}
		if slices.Contains(executor.recordedPurposes(), "stop Mjolnir worker daemon") {
			panic("close must commit before any worker stop")
		}
		if caseName == "handoff" {
			// Release the session updates a daemon would have consumed.
			channels.Updates.Wake.Close()
			for {
				if _, ok := channels.Updates.PopPending(); !ok {
					break
				}
			}
			gate := core.UpgradeGate()
			gate.BeginDraining()
			if !gate.TryClose() {
				return fmt.Errorf("upgrade admission held by %v", core.UpgradeActiveLabels())
			}
			work, err := gate.EnterAfterDraining("continue parent suspend after children")
			work.Release()
			return err
		}
		if rejectClose {
			return errors.New("close rejected before escalation")
		}
		return nil
	}
	originalTarget := controller.State.Sessions.Index(core.LatchRelaySession).Target
	log := core.NewCapturedLog()
	slog.SetDefault(slog.New(log))
	admission := store.SessionAdmission(core.LatchRelaySession)
	_, err = controller.SuspendSubagentControlled(ctx, &admission, core.LatchRelaySession, newFenceFixtureExecutor(t, executor), &channels.Control, beforeClose)
	if got := beforeCloseCalls.Load(); got != 1 {
		t.Fatalf("before_close ran %d times", got)
	}
	if _, statErr := os.Stat(filepath.Join(data, "relay/cancellation-accepted")); statErr != nil {
		t.Fatalf("the cancellation was not accepted: %v", statErr)
	}
	if caseName == "handoff" {
		shutdownLatchSessionManager(ctx, t, channels)
		reason, _ := core.RefusalOf(err)
		if code, _ := reason.Code(); code != core.HandoffRefusalCode {
			t.Fatalf("expected handoff refusal, got %v", err)
		}
		live, err := store.LoadSessionRecord(core.LatchRelaySession)
		requireNoError(t, err)
		saved, err := store.LoadClosingConsent(core.LatchRelaySession)
		requireNoError(t, err)
		if live.State != core.SessionStateClosing || !reflect.DeepEqual(live.Target, originalTarget) || !reflect.DeepEqual(saved, &consent) {
			t.Fatalf("interrupted child close: state=%v target=%v consent=%+v", live.State, live.Target, saved)
		}
		return
	}
	if rejectClose {
		if err == nil {
			t.Fatal("a rejected close succeeded")
		}
		if !strings.Contains(alternateErrorText(err), "close rejected before escalation") {
			t.Fatalf("%v", alternateErrorText(err))
		}
		live, err := store.LoadSessionRecord(core.LatchRelaySession)
		requireNoError(t, err)
		if live == nil {
			t.Fatal("the session record is gone")
		}
		if live.State != core.SessionStateRunning {
			t.Fatalf("state = %v", live.State)
		}
		if !reflect.DeepEqual(live.Target, originalTarget) {
			t.Fatalf("target = %#v, want %#v", live.Target, originalTarget)
		}
		WaitUntilTheActorServesAgain(ctx, handle)
		snapshot := handle.CurrentView().Snapshot
		if snapshot == nil {
			t.Fatal("the session has no snapshot")
		}
		operational := snapshot.Operational.Get()
		if operational.CheckpointBarrier != nil {
			t.Fatalf("aborted close retained its barrier: %s", *operational.CheckpointBarrier)
		}
		if operational.CheckpointOnly {
			t.Fatal("the worker is still checkpoint-only")
		}
		if !operational.NativeSessionIsReady() {
			t.Fatal("the native session is not ready")
		}
		if operational.NativeSessionID == nil || *operational.NativeSessionID != "native-session" {
			t.Fatalf("native session id = %v", operational.NativeSessionID)
		}
		if purposes := executor.recordedPurposes(); len(purposes) != 0 {
			t.Fatalf("rejected close must not stop, reinstall or start its original worker: %q", purposes)
		}
		contents, err := os.ReadFile(filepath.Join(workerRoot, "hel"))
		requireNoError(t, err)
		if string(contents) != launcher {
			t.Fatalf("the launcher changed: %q", contents)
		}
		contents, err = os.ReadFile(filepath.Join(workerRoot, "private"))
		requireNoError(t, err)
		if string(contents) != "keep until synced" {
			t.Fatalf("the private state changed: %q", contents)
		}
		if notices := executor.recordedNotices(); len(notices) != 0 {
			t.Fatalf("%q", notices)
		}
		if slices.ContainsFunc(log.At(slog.LevelWarn), func(message string) bool {
			return strings.Contains(message, "checkpoint requires a worker restart")
		}) {
			t.Fatalf("a rejected close restarted the worker: %q", log.At(slog.LevelWarn))
		}
		shutdownLatchSessionManager(ctx, t, channels)
		return
	}
	requireNoError(t, err)
	closed, err := store.LoadSessionRecord(core.LatchRelaySession)
	requireNoError(t, err)
	if closed == nil {
		t.Fatal("the session record is gone")
	}
	if closed.State != core.SessionStateStopped {
		t.Fatalf("state = %v", closed.State)
	}
	if closed.Target != nil {
		t.Fatalf("target = %#v", closed.Target)
	}
	history, err := store.LoadMaterializedSession(core.LatchRelaySession)
	requireNoError(t, err)
	if history == nil {
		t.Fatal("the session has no history")
	}
	if _, closedExecution := history.Execution.(core.MaterializedExecutionStateClosed); !closedExecution {
		t.Fatalf("execution = %#v", history.Execution)
	}
	purposes := executor.recordedPurposes()
	firstStop := slices.Index(purposes, "stop Mjolnir worker daemon")
	start := slices.Index(purposes, "start detached Mjolnir worker")
	finalStop := -1
	for index, purpose := range purposes {
		if purpose == "stop Mjolnir worker daemon" {
			finalStop = index
		}
	}
	if firstStop < 0 || start < 0 || finalStop < 0 {
		t.Fatalf("stop, start and stop are all expected: %q", purposes)
	}
	if !(firstStop < start && start < finalStop) {
		t.Fatalf("stop the wedged worker before recovery, then stop the sealed worker: %q", purposes)
	}
	if !slices.ContainsFunc(executor.recordedNotices(), func(notice string) bool {
		return strings.Contains(notice, "unresponsive worker")
	}) {
		t.Fatalf("%q", executor.recordedNotices())
	}
	if !slices.ContainsFunc(log.At(slog.LevelWarn), func(message string) bool {
		return strings.Contains(message, "checkpoint requires a worker restart")
	}) {
		t.Fatalf("%q", log.At(slog.LevelWarn))
	}
	shutdownLatchSessionManager(ctx, t, channels)
}

func TestRawGitSessionUsesOriginDeltaRawPolicyAndRemovesLaunchRecordOnDestroy(t *testing.T) {
	// The suspend preflight reads the session's Move from the store.
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	temp := t.TempDir()
	repo := filepath.Join(temp, "repo")
	requireNoError(t, os.MkdirAll(repo, 0o777))
	author := []string{
		"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.com",
	}
	runGit := func(args ...string) {
		t.Helper()
		lifecycleBGit(t, "", author, append([]string{"-C", repo}, args...)...)
	}
	runGit("init", "--initial-branch=main")
	requireNoError(t, os.WriteFile(filepath.Join(repo, "README.md"), []byte("hello\n"), 0o666))
	runGit("add", "README.md")
	runGit("commit", "-m", "initial")

	requireNoError(t, checkpoint.RecordLaunchIfAbsent(checkpoint.SystemGit{}, repo, "raw-session"))
	requireNoError(t, checkpoint.RecordLaunchIfAbsent(checkpoint.SystemGit{}, repo, "sibling-session"))

	config := core.DefaultConfig()
	config.Targets["local-bare"] = core.TargetTemplateLocalBare{}

	rawSession := store.CheckpointTestSession("raw-session")
	rawSession.TargetTemplateID = "local-bare"
	rawSession.Target = core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(t.TempDir(), rawSession.ID)}
	rawSession.ProjectDirectory = &repo
	rawSession.State = core.SessionStateRunning

	plainSession := store.CheckpointTestSession("plain-session")
	plainSession.TargetTemplateID = "local-bare"
	plainSession.ProjectDirectory = &temp
	var plainProject core.ProjectBundleSnapshot
	plainJSON, err := json.Marshal(map[string]any{
		"bundle": map[string]any{
			"primary_repo": "plain",
			"repositories": []any{map[string]any{
				"id":          "plain",
				"local":       temp,
				"destination": "plain",
			}},
		},
		"identities": map[string]any{
			"plain": map[string]any{"local": temp},
		},
		"plain_directories": []string{"plain"},
		"network_sources":   map[string]any{},
	})
	requireNoError(t, err)
	requireNoError(t, json.Unmarshal(plainJSON, &plainProject))
	plainSession.Project = &plainProject
	plainSession.State = core.SessionStateRunning

	state := core.NewStateState()
	state.EnvironmentOwners.Insert("raw-session", "raw-session")
	state.EnvironmentOwners.Insert("plain-session", "plain-session")
	state.Sessions.Insert("raw-session", rawSession)
	state.Sessions.Insert("plain-session", plainSession)
	controller := Controller{Config: config, State: state}

	policy, err := controller.explicitSuspendExportPolicy("raw-session")
	requireNoError(t, err)
	if policy != checkpointExportPolicyOriginDeltaRaw {
		t.Fatalf("raw policy = %v", policy)
	}
	scratch := filepath.Join(repo, "scratch.txt")
	requireNoError(t, os.WriteFile(scratch, []byte("local work\n"), 0o666))
	// The preflight runs as a bare SSH session: a local one is a Windows session
	// on a Windows host, which refuses suspend.
	sshSession := rawSession
	sshSession.TargetTemplateID = "ssh-bare"
	sshSession.Target = core.TargetLocatorSshBare{Host: "example.test", Workspace: "/workers/raw-session"}
	sshState := core.NewStateState()
	sshState.EnvironmentOwners.Insert("raw-session", "raw-session")
	sshState.Sessions.Insert("raw-session", sshSession)
	sshConfig := cloneConfigForTest(config)
	sshConfig.Targets["ssh-bare"] = core.TargetTemplateSshBare{
		SSH:             core.SshConnection{Host: "example.test", Os: core.SshHostOsPosix},
		Permissions:     core.PermissionModeGuardian,
		WorkspacePrefix: ".local/share/hel/workspaces",
	}
	sshController := Controller{Config: sshConfig, State: sshState}
	for _, live := range []*Controller{&sshController, &controller} {
		_, err := live.checkOriginDeltaPreflight(rawSession.ID, &core.SuspendConsent{HistoryOnly: true}, nil, nil, CheckpointRetryWithoutCheckpoint, core.ProcessExecutor{})
		got := live.State.Sessions.Index(rawSession.ID)
		if refusal, ok := core.RefusalOf(err); !ok || !strings.Contains(refusal.Message(), "no recorded network origin") || got.State != core.SessionStateRunning || got.Target == nil {
			t.Errorf("%s history-only without an origin: expected refusal before closing, state %v, error %v", got.TargetTemplateID, got.State, err)
		}
	}
	_, err = sshController.SuspendPreflight(rawSession.ID, false, false, true, newPreflightHereExecutor())
	if refusal, ok := core.RefusalOf(err); !ok || !strings.Contains(refusal.Message(), "no recorded network origin") {
		t.Errorf("SSH history-only preflight without an origin: expected refusal, got %v", err)
	}
	rawPreflight, err := sshController.SuspendPreflight("raw-session", false, false, false, newPreflightHereExecutor())
	requireNoError(t, err)
	if paths := rawPreflight.UntrackedDisplayPaths(); !slices.Equal(paths, []string{"project:scratch.txt"}) {
		t.Fatalf("untracked display paths = %q", paths)
	}
	if shown := rawPreflight.ShownConsent(); !reflect.DeepEqual(shown, core.SuspendConsent{}) {
		t.Fatalf("shown consent = %+v", shown)
	}
	if _, err := os.Stat(scratch); err != nil {
		t.Fatalf("the preflight removed the scratch file: %v", err)
	}
	// A path that stopped being copyable after the Move was accepted must refuse
	// the Move before the source stops. Suspend does not copy it.
	keep := core.MoveKeepSpec{Directory: filepath.Join(t.TempDir(), ".mj", "keep", "raw-session")}
	requireNoError(t, os.MkdirAll(keep.Directory, 0o777))
	_, err = sshController.checkOriginDeltaPreflight("raw-session", &core.SuspendConsent{}, &keep, nil, CheckpointRetryAfterRepair, newPreflightHereExecutor())
	requireNoError(t, err)
	requireNoError(t, os.Remove(keep.Directory))
	requireNoError(t, os.WriteFile(keep.Directory, nil, 0o666))
	_, err = sshController.checkOriginDeltaPreflight("raw-session", &core.SuspendConsent{DiscardUntracked: true}, &keep, nil, CheckpointRetryAfterRepair, newPreflightHereExecutor())
	if stated, ok := core.RefusalOf(err); !ok || !strings.HasPrefix(stated.Message(), "cannot move until") || !strings.Contains(stated.Message(), keep.Directory) {
		t.Fatalf("the Move preflight did not refuse a keep directory it cannot copy: %v", err)
	}
	_, err = sshController.checkOriginDeltaPreflight("raw-session", &core.SuspendConsent{}, nil, nil, CheckpointRetryWithoutCheckpoint, newPreflightHereExecutor())
	requireNoError(t, err)
	policy, err = controller.explicitSuspendExportPolicy("plain-session")
	requireNoError(t, err)
	if policy != checkpointExportPolicyReuseUnchangedArchive {
		t.Fatalf("plain policy = %v", policy)
	}

	cutoffSession := rawSession
	cutoffSession.ID = "cutoff-session"
	cutoffSession.Target = core.TargetLocatorLocalBare{WorkerRoot: t.TempDir()}
	cutoffSession.Project = nil
	cutoffSession.ProjectDirectory = nil
	cutoffSession.Checkout = &core.ExactCheckout{
		RepositoryID:   "repo",
		Commit:         "0123456789abcdef0123456789abcdef01234567",
		Branch:         nil,
		NoLaterHistory: true,
	}
	cutoffState := core.NewStateState()
	cutoffState.EnvironmentOwners.Insert("cutoff-session", "cutoff-session")
	cutoffState.Sessions.Insert("cutoff-session", cutoffSession)
	cutoffController := Controller{Config: cloneConfigForTest(controller.Config), State: cutoffState}
	policy, err = cutoffController.explicitSuspendExportPolicy("cutoff-session")
	requireNoError(t, err)
	if policy != checkpointExportPolicyOriginDeltaCutoff {
		t.Fatalf("cutoff policy = %v", policy)
	}

	// A sub-agent that works in the checkout starts where its owner did.
	child := rawSession
	child.ID = "raw-child"
	controller.State.Sessions.Insert(child.ID, child)
	controller.State.EnvironmentOwners.Insert(child.ID, "raw-session")
	for _, id := range []string{"raw-session", child.ID} {
		layout, err := controller.SessionExportLayout(id, core.ProcessExecutor{})
		requireNoError(t, err)
		if layout.BaseWorktree != nil || layout.LaunchRecordSession != "raw-session" {
			t.Fatalf("%s: launch record of %q", id, layout.LaunchRecordSession)
		}
	}

	// An ordinary folder has no launch record to remove.
	plainSession.Target = core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(t.TempDir(), plainSession.ID)}
	requireNoError(t, controller.removeRawLaunchRecord(&plainSession, core.ProcessExecutor{}))
	// A checkout whose repository cannot be reached may still have one.
	gone, goneSession := t.TempDir(), plainSession
	requireNoError(t, os.WriteFile(filepath.Join(gone, ".git"), []byte("gitdir: "+filepath.Join(gone, "missing")+"\n"), 0o666))
	goneSession.ProjectDirectory = &gone
	if err := controller.removeRawLaunchRecord(&goneSession, core.ProcessExecutor{}); err == nil {
		t.Fatal("a checkout that Git could not read counted as one without a launch record")
	}
	requireNoError(t, controller.removeRawLaunchRecord(&rawSession, core.ProcessExecutor{}))
	record, err := checkpoint.ReadLaunchRecord(checkpoint.SystemGit{}, repo, "raw-session")
	requireNoError(t, err)
	if record != nil {
		t.Fatalf("the raw session's launch record was not removed: %+v", record)
	}
	record, err = checkpoint.ReadLaunchRecord(checkpoint.SystemGit{}, repo, "sibling-session")
	requireNoError(t, err)
	if record == nil {
		t.Fatal("the sibling session's launch record went")
	}
}

// Stands in for an SSH host that is this machine: it answers the worker build
// probe and runs the worker's own suspend preflight on the spec it is sent.
type preflightHereExecutor struct{ *ctlTestExecutor }

func newPreflightHereExecutor() preflightHereExecutor {
	return preflightHereExecutor{&ctlTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
		if command.Purpose == "probe retained environment directory" {
			return core.CommandOutput{Stdout: []byte("present")}, nil
		}

		return core.CommandOutput{Stdout: []byte(core.WorkerBuildID())}, nil
	}}}
}

func (preflightHereExecutor) ExecuteWithStdin(_ *core.CommandSpec, stdin io.Reader) (core.CommandOutput, error) {
	var spec core.WorkerSuspendPreflightSpec
	if err := json.NewDecoder(stdin).Decode(&spec); err != nil {
		return core.CommandOutput{}, err
	}
	result, err := checkpoint.SuspendPreflight(&spec, checkpoint.SystemGit{})
	if err != nil {
		return core.CommandOutput{}, err
	}
	stdout, err := json.Marshal(result)
	return core.CommandOutput{Stdout: stdout}, err
}

// Fails every command and reports the supervisor as cancelled. Rust:
// `CancellingFailingExecutor`, a struct local to
// `suspend_without_checkpoint_respects_cancellation_without_settling_stopped`.
type suspendCancellingFailingExecutor struct {
	core.CommandExecutorDefaults
}

func (suspendCancellingFailingExecutor) Execute(*core.CommandSpec) (core.CommandOutput, error) {
	return core.CommandOutput{}, errors.New("cancelled cleanup")
}

func (e suspendCancellingFailingExecutor) ExecuteWithoutDeadline(command *core.CommandSpec) (core.CommandOutput, error) {
	return e.Execute(command)
}

func (e suspendCancellingFailingExecutor) ExecuteWithStdinWithoutDeadline(command *core.CommandSpec, _ io.Reader) (core.CommandOutput, error) {
	return e.Execute(command)
}

func (e suspendCancellingFailingExecutor) ExecuteCleanup(command *core.CommandSpec) (core.CommandOutput, error) {
	return e.Execute(command)
}

func (e suspendCancellingFailingExecutor) ExecuteCleanupWithTimeout(command *core.CommandSpec, _ time.Duration) (core.CommandOutput, error) {
	return e.ExecuteCleanup(command)
}

func (suspendCancellingFailingExecutor) PauseDeadline() *core.DeadlinePause {
	return core.DeadlinePauseNone()
}

func (suspendCancellingFailingExecutor) CancellationRequested() bool { return true }

func (suspendCancellingFailingExecutor) CancellationRequestedWithoutDeadline() bool { return true }

func TestSuspendWithoutCheckpointRespectsCancellationWithoutSettlingStopped(t *testing.T) {
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)

	sessionID := "cancelled-without-checkpoint"
	session := store.CheckpointTestSession(sessionID)
	session.State = core.SessionStateRunning
	session.TargetTemplateID = "local"
	session.Target = core.TargetLocatorLocalBare{WorkerRoot: core.LocalPathFixture("/workers/" + sessionID)}
	config := core.DefaultConfig()
	config.Targets["local"] = core.TargetTemplateLocalBare{}
	if runtime.GOOS == "windows" {
		// A Windows controller suspends its own machine's worker directly, not
		// through the executor that cancels here, so the session sits on a POSIX
		// SSH host.
		session.Target = core.TargetLocatorSshBare{Host: "box.example.test", Workspace: "/workspace/" + sessionID}
		config.Targets["local"] = core.TargetTemplateSshBare{
			SSH:             core.SshConnection{Host: "box.example.test"},
			Permissions:     core.PermissionModeYolo,
			WorkspacePrefix: ".local/share/hel/workspaces",
		}
	}
	state := core.NewStateState()
	state.Sessions.Insert(sessionID, session)
	controller := Controller{Config: config, State: state}
	PersistControllerFixture(&controller)
	childID := "closed-child"
	child := *controller.State.Sessions.Index(sessionID)
	child.ID = childID
	child.State = core.SessionStateStopped
	child.Target = nil
	relation := failedSubagentRelation(childID)
	relation.ParentSessionID = sessionID
	requireNoError(t, store.SaveSubagentSession(&child, &relation))
	data := core.CurrentDataLayout().Root()
	_, err := store.AppendToolDetail(data, childID, "detail", "{}")
	requireNoError(t, err)
	err = store.WorkerTestScope(context.Background(), sessionID, func(ctx context.Context) error {
		owner, err := store.Require(ctx, sessionID)
		requireNoError(t, err)
		guard, err := holdLiveSyncOnBlockingThread(ctx, owner)
		requireNoError(t, err)
		defer guard.Release()
		_, err = controller.SuspendWithoutCheckpoint(ctx, sessionID, true, suspendCancellingFailingExecutor{}, guard)
		return err
	})
	if err == nil {
		t.Fatal("a cancelled suspend succeeded")
	}
	if !strings.Contains(alternateErrorText(err), "cancelled cleanup") {
		t.Fatalf("%v", alternateErrorText(err))
	}
	if got := controller.State.Sessions.Index(sessionID).State; got != core.SessionStateRunning {
		t.Fatalf("state = %v", got)
	}
	if controller.State.Sessions.Index(sessionID).Target == nil {
		t.Fatal("the session lost its target")
	}
	record, err := store.LoadSessionRecord(childID)
	requireNoError(t, err)
	if record == nil {
		t.Fatal("the closed child's record went")
	}
	if _, err := os.Stat(filepath.Join(data, "tool-details/closed-child.mjtd")); err != nil {
		t.Fatalf("the closed child's tool details went: %v", err)
	}
}

func TestSuspendPreflightInventoriesOriginDeltaCutoffAndKeepDir(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	directory := t.TempDir()
	sessionID := "cutoff-preflight-session"
	repo := filepath.Join(directory, sessionID)
	requireNoError(t, os.MkdirAll(repo, 0o777))
	git := func(args ...string) string {
		t.Helper()
		return lifecycleBGit(t, repo, nil, args...)
	}
	git("init", "-b", "main")
	git("config", "user.name", "Test")
	git("config", "user.email", "test@example.com")
	requireNoError(t, os.WriteFile(filepath.Join(repo, "tracked.txt"), []byte("hello\n"), 0o666))
	git("add", "tracked.txt")
	git("commit", "-m", "initial")
	head := git("rev-parse", "HEAD")

	// Add untracked file, session keep-dir file, and an in-progress merge marker.
	requireNoError(t, os.WriteFile(filepath.Join(repo, ".git/info/exclude"), []byte("/.mj/keep/\n"), 0o666))
	requireNoError(t, os.WriteFile(filepath.Join(repo, "scratch.txt"), []byte("untracked\n"), 0o666))
	keepDir := filepath.Join(repo, ".mj/keep", sessionID)
	requireNoError(t, os.MkdirAll(keepDir, 0o777))
	requireNoError(t, os.WriteFile(filepath.Join(keepDir, "note.txt"), []byte("keep-me\n"), 0o666))
	requireNoError(t, os.WriteFile(filepath.Join(repo, ".git/MERGE_HEAD"), []byte(head+"\n"), 0o666))

	session := store.CheckpointTestSession(sessionID)
	session.State = core.SessionStateRunning
	session.TargetTemplateID = "local"
	session.Project = nil
	session.ProjectDirectory = nil
	session.ManagedWorktree = nil
	session.Checkout = &core.ExactCheckout{
		RepositoryID:   "workspace",
		Commit:         head,
		Branch:         nil,
		NoLaterHistory: true,
	}
	session.Target = core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(directory, sessionID)}
	launchBase := head
	session.LaunchBase = &launchBase
	config := core.DefaultConfig()
	config.Targets["local"] = core.TargetTemplateLocalBare{}
	state := core.NewStateState()
	state.Sessions.Insert(sessionID, session)
	controller := Controller{Config: config, State: state}
	PersistControllerFixture(&controller)

	preflight, err := controller.SuspendPreflight(sessionID, true, false, false, core.ProcessExecutor{})
	requireNoError(t, err)
	if len(preflight.Untracked) != 1 {
		t.Fatalf("keep_dir files must not be duplicated into untracked: %+v", preflight.Untracked)
	}
	if preflight.Untracked[0].Path != "scratch.txt" {
		t.Fatalf("untracked path = %q", preflight.Untracked[0].Path)
	}
	if len(preflight.KeepDirs) != 1 {
		t.Fatalf("keep-dir entries = %+v", preflight.KeepDirs)
	}
	if want := keepDir; preflight.KeepDirs[0].Path != want || preflight.KeepDirs[0].Title != "workspace: This session" {
		t.Fatalf("keep-dir path = %q, want %q", preflight.KeepDirs[0].Path, want)
	}
	if preflight.UntrackedCount() != 2 {
		t.Fatalf("untracked count = %d", preflight.UntrackedCount())
	}
	if preflight.KeepDirBytes == 0 {
		t.Fatal("keep_dir_bytes is zero")
	}
	if len(preflight.Operations) != 1 {
		t.Fatalf("operations = %+v", preflight.Operations)
	}
	if preflight.Operations[0].Kind != core.GitOperationKindMerge {
		t.Fatalf("operation kind = %v", preflight.Operations[0].Kind)
	}
	if preflight.DryRun == nil {
		t.Fatal("dry_run estimate")
	}
	dryRun := *preflight.DryRun
	if dryRun.SessionStateBytes != nil {
		t.Fatalf("session_state_bytes = %d", *dryRun.SessionStateBytes)
	}
	if dryRun.GitDeltaUnavailableReason == nil || !strings.Contains(*dryRun.GitDeltaUnavailableReason, "merge") {
		t.Fatalf("git_delta_unavailable_reason = %v", dryRun.GitDeltaUnavailableReason)
	}
	git("update-index", "--skip-worktree", "--", "tracked.txt")
	history, err := controller.SuspendPreflight(sessionID, true, false, true, core.ProcessExecutor{})
	requireNoError(t, err)
	if history.HasBlockers() {
		t.Fatalf("blockers = %+v", history.Blockers)
	}
	if len(history.Operations) != 0 {
		t.Fatalf("operations = %+v", history.Operations)
	}
	if history.UntrackedCount() != 0 {
		t.Fatalf("untracked count = %d", history.UntrackedCount())
	}
	fixed, err := controller.ResolveSuspendBlockers(sessionID, nil, core.ProcessExecutor{})
	requireNoError(t, err)
	if len(fixed.ClearedHiddenPaths) != 1 {
		t.Fatalf("cleared hidden paths = %q", fixed.ClearedHiddenPaths)
	}
	if slices.ContainsFunc(fixed.Preflight.Blockers, func(blocker core.SuspendBlocker) bool {
		return blocker.Kind == "hidden_tracked_edits"
	}) {
		t.Fatalf("blockers = %+v", fixed.Preflight.Blockers)
	}
	if !strings.HasPrefix(git("ls-files", "-v"), "H ") {
		t.Fatalf("ls-files -v = %q", git("ls-files", "-v"))
	}
}

func TestSuspendPreflightManagedWorktreeUsesCaptureRepositoryID(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	directory := t.TempDir()
	origin := filepath.Join(directory, "origin.git")
	source := filepath.Join(directory, "source")
	sessionID := "preflight-shown-consent-repo-id"
	cloneRoot := filepath.Join(source, ".mj/clones", sessionID)

	runGit := func(cwd string, args ...string) string {
		t.Helper()
		return lifecycleBGit(t, cwd, nil, args...)
	}
	requireNoError(t, os.MkdirAll(origin, 0o777))
	runGit(origin, "init", "--bare", "-b", "main")
	requireNoError(t, os.MkdirAll(source, 0o777))
	runGit(source, "init", "-b", "main")
	runGit(source, "config", "user.name", "Test")
	runGit(source, "config", "user.email", "test@example.com")
	requireNoError(t, os.WriteFile(filepath.Join(source, "tracked.txt"), []byte("base\n"), 0o666))
	runGit(source, "add", "tracked.txt")
	runGit(source, "commit", "-m", "initial")
	runGit(source, "remote", "add", "origin", origin)
	runGit(source, "push", "-u", "origin", "main")

	requireNoError(t, os.MkdirAll(filepath.Dir(cloneRoot), 0o777))
	runGit(directory, "clone", origin, cloneRoot)
	runGit(cloneRoot, "config", "user.name", "Test")
	runGit(cloneRoot, "config", "user.email", "test@example.com")
	head := runGit(cloneRoot, "rev-parse", "HEAD")
	requireNoError(t, os.WriteFile(filepath.Join(cloneRoot, ".git/info/exclude"), []byte("/.mj/keep/\n"), 0o666))
	requireNoError(t, os.WriteFile(filepath.Join(cloneRoot, "conflict-note.txt"), []byte("untracked\n"), 0o666))
	keepDir := filepath.Join(cloneRoot, ".mj/keep", sessionID)
	requireNoError(t, os.MkdirAll(keepDir, 0o777))
	requireNoError(t, os.WriteFile(filepath.Join(keepDir, "note.txt"), []byte("keep-me\n"), 0o666))
	requireNoError(t, os.WriteFile(filepath.Join(cloneRoot, ".git/MERGE_HEAD"), []byte(head+"\n"), 0o666))

	session := store.CheckpointTestSession(sessionID)
	session.State = core.SessionStateRunning
	session.TargetTemplateID = "local"
	session.ProjectDirectory = &cloneRoot
	session.ManagedWorktree = &core.ManagedWorktree{
		Kind:                   core.ManagedCheckoutKindClone,
		SourceProjectDirectory: source,
		SourceRepository:       source,
		WorktreeRoot:           cloneRoot,
		Branch:                 "main",
		Target:                 core.ManagedWorktreeTargetLocal{},
		BaseCommit:             &head,
	}
	session.Target = core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(directory, "workers", sessionID)}
	config := core.DefaultConfig()
	config.Targets["local"] = core.TargetTemplateLocalBare{}
	state := core.NewStateState()
	state.Sessions.Insert(sessionID, session)
	controller := Controller{Config: config, State: state}
	PersistControllerFixture(&controller)

	preflight, err := controller.SuspendPreflight(sessionID, false, false, false, core.ProcessExecutor{})
	requireNoError(t, err)
	layout, err := controller.SessionExportLayout(sessionID, core.ProcessExecutor{})
	requireNoError(t, err)
	expectedRepositoryID := layout.Repositories[0].ID
	if expectedRepositoryID != HostCheckoutRepository {
		t.Fatalf("repository id = %q, want %q", expectedRepositoryID, HostCheckoutRepository)
	}
	if len(preflight.Untracked) != 1 {
		t.Fatalf("untracked = %+v", preflight.Untracked)
	}
	if preflight.Untracked[0].Checkout.RepositoryID != expectedRepositoryID {
		t.Fatalf("untracked checkout = %+v", preflight.Untracked[0].Checkout)
	}
	if len(preflight.KeepDirs) != 1 {
		t.Fatalf("keep-dir entries = %+v", preflight.KeepDirs)
	}
	if preflight.KeepDirs[0].Checkout.RepositoryID != expectedRepositoryID {
		t.Fatalf("keep-dir checkout = %+v", preflight.KeepDirs[0].Checkout)
	}
	if len(preflight.Operations) != 1 {
		t.Fatalf("operations = %+v", preflight.Operations)
	}
	if preflight.Operations[0].Checkout.RepositoryID != expectedRepositoryID {
		t.Fatalf("operation checkout = %+v", preflight.Operations[0].Checkout)
	}

	input, err := checkpoint.ManagedCloneSnapshotInput(
		expectedRepositoryID,
		cloneRoot,
		&sessionID,
		filepath.Join(directory, "snapshot.pack"),
		nil,
	)
	requireNoError(t, err)
	consent := preflight.ShownConsent()
	captureConsent := checkpoint.SessionCaptureConsent{
		Repositories: map[string]checkpoint.CaptureConsent{
			expectedRepositoryID: consent.CaptureConsent(),
		},
	}
	if _, err := checkpoint.CaptureSessionSnapshot(checkpoint.SystemGit{}, []checkpoint.RepositoryInput{input}, captureConsent); err != nil {
		t.Fatalf("capture with consent: %v", err)
	}
}

func TestSuspendWithoutCheckpointRefusesCorruptArchiveWithoutConfirmNoCheckpoint(t *testing.T) {
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	directory := t.TempDir()
	sessionID := "corrupt-archive-refusal"
	archivePath := filepath.Join(directory, "corrupt.zip")
	requireNoError(t, os.WriteFile(archivePath, []byte("corrupted bytes"), 0o666))

	session := store.CheckpointTestSession(sessionID)
	session.State = core.SessionStateRunning
	session.TargetTemplateID = "local"
	session.Target = core.TargetLocatorLocalBare{WorkerRoot: core.LocalPathFixture("/workers/" + sessionID)}
	session.Checkpoint = &core.CheckpointMetadata{
		ArchivePath:   archivePath,
		Sha256:        "0000000000000000000000000000000000000000000000000000000000000000",
		CreatedAt:     "2026-11-21T00:00:00Z",
		EventFrontier: 1,
	}
	config := core.DefaultConfig()
	config.Targets["local"] = core.TargetTemplateLocalBare{}
	state := core.NewStateState()
	state.Sessions.Insert(sessionID, session)
	controller := Controller{Config: config, State: state}
	PersistControllerFixture(&controller)

	err := store.WorkerTestScope(context.Background(), sessionID, func(ctx context.Context) error {
		_, err := controller.suspendWithoutCheckpointWith(ctx, sessionID, false, failingExecutor{}, true, func(*core.SessionRecord) error { return nil })
		return err
	})
	if err == nil {
		t.Fatal("a suspend without confirmation accepted a corrupt archive")
	}
	if !strings.Contains(alternateErrorText(err), "No verified checkpoint exists") {
		t.Fatalf("expected refusal, got: %v", alternateErrorText(err))
	}
	// The refusal names the confirmation itself.
	if refusal, ok := core.RefusalOf(err); !ok || !refusal.IsFinal() {
		t.Fatalf("refusal invites a retry: %v", err)
	}
	if got := controller.State.Sessions.Index(sessionID).State; got != core.SessionStateRunning {
		t.Fatalf("state = %v", got)
	}
	if controller.State.Sessions.Index(sessionID).Target == nil {
		t.Fatal("the session lost its target")
	}
}

func TestSuspendWithoutCheckpointRequiresConfirmationForCorruptMirror(t *testing.T) {
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	sessionID := "corrupt-mirror-refusal"
	session := store.CheckpointTestSession(sessionID)
	session.State = core.SessionStateRunning
	state := core.NewStateState()
	state.Sessions.Insert(sessionID, session)
	controller := Controller{Config: core.DefaultConfig(), State: state}
	PersistControllerFixture(&controller)
	_, err := store.PublishTestGeneration(sessionID, 1, 0, "one", "{}", false)
	requireNoError(t, err)
	lifecycleBInScope(sessionID, func(ctx context.Context) {
		owner, err := store.Require(ctx, sessionID)
		requireNoError(t, err)
		guard, err := holdLiveSyncOnBlockingThread(ctx, owner)
		requireNoError(t, err)
		defer guard.Release()
		err = controller.EnsureWithoutCheckpointAllowed(sessionID, false, core.ProcessExecutor{}, guard)
		if err == nil {
			t.Fatal("a corrupt mirror was allowed without confirmation")
		}
		if !strings.Contains(alternateErrorText(err), "No verified checkpoint exists") {
			t.Fatalf("%v", alternateErrorText(err))
		}
		requireNoError(t, controller.EnsureWithoutCheckpointAllowed(sessionID, true, core.ProcessExecutor{}, guard))
	})
}

func TestSuspendWithoutCheckpointFallsBackToVerifiedArchive(t *testing.T) {
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	directory := t.TempDir()
	id := "fallback-archive"
	session := store.CheckpointTestSession(id)
	session.State = core.SessionStateRunning
	projectDirectory := filepath.Join(directory, "checkout")
	session.ProjectDirectory = &projectDirectory
	archive := WriteNetworkCheckpointArchive(directory, id, 7)
	archive.CreatedAt = "2020-01-01T00:00:00Z"
	archiveCopy := archive
	session.Checkpoint = &archiveCopy
	state := core.NewStateState()
	state.Sessions.Insert(id, session)
	controller := Controller{Config: core.DefaultConfig(), State: state}
	PersistControllerFixture(&controller)
	manifest := checkpoint.Manifest{
		Files: []checkpoint.ManifestFile{{
			Path:        "missing",
			SyncType:    core.SyncTypeWholeFile,
			Inode:       nil,
			Storage:     "missing",
			Len:         1,
			Sha256:      nil,
			ChunkHashes: []string{},
			TailSha256:  nil,
			PageSize:    nil,
			PageHashes:  []string{},
			Patches:     []checkpoint.SqlitePatch{},
		}},
		RepositoriesCovered: []string{},
		PrimaryRepository:   nil,
		WorkerFieldsOrdinal: 0,
		Trigger:             "suspend",
		Git:                 core.GitCaptureBorrowed{},
		GitOrdinal:          nil,
		GitOrdinals:         map[string]uint64{},
		RetainedCheckouts:   map[string]string{},
		GitCaptureTimes:     nil,
		HistoryOnly:         false,
		GitNotices:          []string{},
	}
	manifestJSON, err := core.SerdeJSON(manifest)
	requireNoError(t, err)
	_, err = store.PublishTestGeneration(id, 1, 0, "missing-payload", string(manifestJSON), false)
	requireNoError(t, err)
	_, err = controller.verifyExistingCheckpointForWithoutCheckpoint(id, false, core.ProcessExecutor{})
	requireNoError(t, err)
	selection, err := selectRestoreSource(&session, &controller.Config, restoreScopeFullRestore, nil)
	requireNoError(t, err)
	requireLegacyArchiveSource(t, selection)
	if chosen := selection.Source.(restoreSourceLegacyArchive).value; chosen.Sha256 != archive.Sha256 {
		t.Fatalf("selected %q, want %q", chosen.Sha256, archive.Sha256)
	}
}

func TestConfirmedSuspendKeepsVerifiedPartialArchive(t *testing.T) {
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	directory := t.TempDir()
	id := "partial-archive-suspend"
	session := store.CheckpointTestSession(id)
	session.State = core.SessionStateRunning
	session.TargetTemplateID = "local"
	session.Target = core.TargetLocatorLocalBare{WorkerRoot: core.LocalPathFixture("/workers/" + id)}
	archive := WriteNetworkCheckpointArchive(directory, id, 7)
	archiveCopy := archive
	session.Checkpoint = &archiveCopy
	config := core.DefaultConfig()
	config.Targets["local"] = core.TargetTemplateLocalBare{}
	bundle := store.LocalBundle(directory)
	second := bundle.Repositories[0]
	second.ID = "second"
	second.Destination = "second"
	bundle.Repositories = append(bundle.Repositories, second)
	if config.Bundles == nil {
		config.Bundles = map[string]core.ProjectBundle{}
	}
	config.Bundles[session.BundleID] = bundle
	state := core.NewStateState()
	state.Sessions.Insert(id, session)
	controller := Controller{Config: config, State: state}
	PersistControllerFixture(&controller)
	if _, err := controller.verifyExistingCheckpointForWithoutCheckpoint(id, false, failingExecutor{}); err == nil {
		t.Fatal("the partial archive was verified without confirmation")
	}
	err := store.WorkerTestScope(context.Background(), id, func(ctx context.Context) error {
		_, err := controller.suspendWithoutCheckpointWith(ctx, id, true, failingExecutor{}, true, func(*core.SessionRecord) error { return nil })
		return err
	})
	requireNoError(t, err)
	kept := controller.State.Sessions.Index(id).Checkpoint
	if kept == nil {
		t.Fatal("the suspend dropped the archive")
	}
	if kept.Sha256 != archive.Sha256 {
		t.Fatalf("kept %q, want %q", kept.Sha256, archive.Sha256)
	}
}

func TestFinalSyncFailureRetainsTheStoppedCheckout(t *testing.T) {
	skipLocalBareOnWindows(t)
	const child = "MJ_FINAL_SUSPEND_FAILURE_CHILD"
	mode, inChild := os.LookupEnv(child)
	if !inChild {
		for _, mode := range []string{"normal", "history", "upgrade"} {
			protocol := uint64(core.RelayManagedWorktreeSyncProtocol)
			if mode == "upgrade" {
				protocol--
			}
			runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(lifecycleTestsModule, t.Name())).
				Env(child, mode).
				Env("MJ_INSTANCE", "final-suspend-failure").
				Env(core.LatchRelayMaxProtocol, strconv.FormatUint(protocol, 10)).
				IsolatedStore(t.TempDir()))
		}
		return
	}
	installIsolatedWriter(t)
	ctx := context.Background()
	data, set := os.LookupEnv("MJ_DATA_DIR")
	if !set {
		t.Fatal("MJ_DATA_DIR is not set")
	}
	origin, checkout := initManagedCloneWithOrigin(t, data, core.LatchRelaySession)
	controller, channels, handle := CloseCutControllerWith(t, ctx, core.SessionStateParked, false)
	admission := store.SessionAdmission(core.LatchRelaySession)
	lease, err := handle.LeaseConnection(ctx, &admission)
	requireNoError(t, err)
	_, err = lease.ConnectionMut().Sync(ctx)
	requireNoError(t, err)
	lease.Release()
	channels.Control.InstallSyncRepositoryProvider(func(string, *[]core.SyncRepository) (sessionruntime.SyncInputs, error) {
		return sessionruntime.SyncInputs{}, nil
	})
	controller.Config.Targets["local"] = core.TargetTemplateLocalBare{}
	session := controller.State.Sessions.GetMut(core.LatchRelaySession)
	session.TargetTemplateID = "local"
	session.Checkpoint = nil
	attachLocalManagedClone(session, checkout, origin)
	local, isLocal := session.Target.(core.TargetLocatorLocalBare)
	if !isLocal {
		t.Fatal("expected local worker")
	}
	workerRoot := local.WorkerRoot
	requireNoError(t, os.MkdirAll(workerRoot, 0o777))
	PersistControllerFixture(&controller)
	backend, _, err := controller.workerPlacement(ctx, core.LatchRelaySession)
	requireNoError(t, err)
	launch, err := controller.currentWorkerLaunchConfig(core.LatchRelaySession, &backend)
	requireNoError(t, err)
	// An interrupted Suspend left its scoped worker running.
	scope := core.SuspendCapture{Operation: "parked-origin-delta-suspend-interrupted", Checkout: checkout}
	requireNoError(t, core.WorkerSuspendWrite(workerRoot, core.WorkerSuspendAccepted, scope))
	launch.SuspendCapture = &scope
	launch.RunMode = core.WorkerRunModeCheckpointOnly
	requireNoError(t, launch.Write(filepath.Join(workerRoot, "launch.json")))
	proxy := LatchRelayProxyCommand(filepath.Join(data, "relay"))
	script := fmt.Sprintf(
		"#!/bin/sh\nif [ \"$3\" = --help ]; then exit 0; fi\ncase \"$1 $2\" in\n'worker liveness') echo alive;;\n'worker stop') exit 0;;\n'worker proxy') MJ_TEST_LATCH_CHECKPOINT_ONLY=1 %s;;\n*) exit 1;;\nesac\n",
		proxy)
	core.InstallScriptOnlyFake(workerRoot, "hel", script)
	admission = store.SessionAdmission(core.LatchRelaySession)
	log := core.NewCapturedLog()
	slog.SetDefault(slog.New(log))
	// Rust drops the suspend after 30 seconds; the deadline ends it here.
	suspendCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	historyOnly := mode == "history"
	stopped := false
	yielded, probed, prepared := false, false, false
	executor := &checkpointTestsExecutor{
		beginResumable: func() error {
			if yielded {
				t.Fatal("nested yield")
			}
			yielded = true
			probed = false
			return nil
		},
		endResumable: func(label string) error {
			if label == "prepare final suspend sync" {
				prepared = yielded && probed != historyOnly
			}
			yielded = false
			return nil
		},
		execute: func(cmd *core.CommandSpec) (core.CommandOutput, error) {
			if mode == "upgrade" && cmd.Purpose == "stop Mjolnir worker daemon" && !stopped {
				stopped = true
				slot := channels.Control.SessionGate.ProjectMemorySyncSlot(core.LatchRelaySession)
				if guard, free := slot.TryExclusive(); free {
					guard.Release()
					t.Error("live sync could start while replacing the checkpoint worker")
				}
				return core.CommandOutput{Status: 1}, nil
			}
			if cmd.Purpose == "probe retained environment directory" {
				probed = true
			}
			return core.ProcessExecutor{}.Execute(cmd)
		},
	}
	_, err = controller.suspendSessionControlledWithManager(
		suspendCtx,
		&admission,
		core.LatchRelaySession,
		executor,
		&channels.Control,
		nil,
		SourceTargetDispositionDestroy,
		&core.SuspendConsent{HistoryOnly: historyOnly},
		nil,
		nil,
		nil,
		SuspendSettlementSuspend,
		CheckpointRetryWithoutCheckpoint,
	)
	if suspendCtx.Err() != nil {
		t.Fatalf("suspend must finish: %v", log.Events())
	}
	if err == nil {
		t.Fatal("the suspend succeeded")
	}
	if mode == "upgrade" {
		if !prepared || !stopped {
			t.Fatalf("expected checkpoint worker replacement after final sync preparation: %v", alternateErrorText(err))
		}
	} else if !strings.Contains(alternateErrorText(err), "connection-only requests must be handled by the live relay transport") {
		t.Fatalf("%v", alternateErrorText(err))
	}
	if !prepared || yielded {
		t.Fatalf("unexpected probe or admission state for %s", mode)
	}
	if info, err := os.Stat(checkout); err != nil || !info.IsDir() {
		t.Fatalf("the stopped checkout was not retained: %v", err)
	}
	retained := controller.State.Sessions.Index(core.LatchRelaySession)
	if retained.State != core.SessionStateParked {
		t.Fatalf("state = %v", retained.State)
	}
	if retained.Target == nil {
		t.Fatal("the session lost its target")
	}
	if retained.Checkpoint != nil {
		t.Fatalf("checkpoint = %+v", retained.Checkpoint)
	}
	shutdownLatchSessionManager(ctx, t, channels)
}

// Hard-won: #1873: an environment-owning sub-agent's final sync captured no repositories
func TestFinalCheckpointWorkerProtocolRequiresBorrowedProtocolOnlyForOwningSubagents(t *testing.T) {
	const childID = "owned-child"
	const parentID = "parent-session"
	owning := failedSubagentController(core.LocalPathFixture("/workers/"+childID), childID)
	topLevel := failedSubagentController(core.LocalPathFixture("/workers/"+childID), childID)
	topLevel.State.Subagents.Remove(childID)
	borrowing := failedSubagentController(core.LocalPathFixture("/workers/"+childID), childID)
	borrowing.State.EnvironmentOwners.Insert(childID, parentID)
	borrowing.State.Sessions.Insert(parentID, store.CheckpointTestSession(parentID))
	unbound := failedSubagentController(core.LocalPathFixture("/workers/"+childID), childID)
	unbound.State.EnvironmentOwners.Remove(childID)

	// A worker kept across a daemon upgrade at the protocol before
	// borrowed existed: the gate must replace it for an owning
	// sub-agent and leave every other session's worker alone.
	const keptWorker = core.RelaySyncRepositoryBorrowedProtocol - 1
	captured := []core.SyncRepository{{ID: "repo"}}
	borrowedOnly := []core.SyncRepository{{ID: "repo", Borrowed: true}}
	empty := []core.SyncRepository{}
	for _, tc := range []struct {
		name         string
		controller   *Controller
		repositories *[]core.SyncRepository
		historyOnly  bool
		operation    bool
		want         uint32
	}{
		{"owning sub-agent resolves repositories", &owning, nil, false, false, core.RelaySyncRepositoryBorrowedProtocol},
		{"owning sub-agent sends a captured repository", &owning, &captured, false, false, core.RelaySyncRepositoryBorrowedProtocol},
		{"top-level session", &topLevel, nil, false, false, core.RelayManagedWorktreeSyncProtocol},
		{"borrowing sub-agent", &borrowing, nil, false, false, core.RelayManagedWorktreeSyncProtocol},
		{"owning sub-agent history-only", &owning, nil, true, false, core.RelayManagedWorktreeSyncProtocol},
		{"owning sub-agent sends no repository", &owning, &empty, false, false, core.RelayManagedWorktreeSyncProtocol},
		{"owning sub-agent sends only borrowed repositories", &owning, &borrowedOnly, false, false, core.RelayManagedWorktreeSyncProtocol},
		{"owning sub-agent without ownership binding", &unbound, nil, false, false, core.RelayManagedWorktreeSyncProtocol},
		{"top-level session with a Git operation", &topLevel, nil, false, true, core.RelayMergeAutostashProtocol},
		{"owning sub-agent with a Git operation", &owning, &captured, false, true, core.RelayMergeAutostashProtocol},
		{"sub-agent with only its parent's checkout and a Git operation", &borrowing, &borrowedOnly, false, true, core.RelayManagedWorktreeSyncProtocol},
		{"history-only with a Git operation", &topLevel, nil, true, true, core.RelayManagedWorktreeSyncProtocol},
	} {
		got := tc.controller.finalCheckpointWorkerProtocol(childID, tc.repositories, tc.historyOnly, tc.operation)
		if got != tc.want {
			t.Fatalf("%s: required protocol %d, want %d", tc.name, got, tc.want)
		}
		if upgrade := keptWorker < got; upgrade != (tc.want != core.RelayManagedWorktreeSyncProtocol) {
			t.Fatalf("%s: protocol %d worker upgrade decision %v, want %v", tc.name, keptWorker, upgrade, tc.want != core.RelayManagedWorktreeSyncProtocol)
		}
	}
}
