// Port of the non-test items of mj-controller/src/controller/lifecycle/tests.rs.

// The helpers, executors and constants the lifecycle tests share. The tests
// themselves live in the files that port that module. The items Rust
// re-exports from `test_fixtures` (`DeferredCleanupExecutor`,
// `stopped_podman_cleanup_controller`, `persist_controller_fixture`,
// `ISOLATED_STORE_CHILD`, `in_isolated_store_at`) are in
// controller_lifecycle_test_fixtures.go; `branch_exists` is
// `branchExists` in controller_worktree_test.go, which runs the same
// `git show-ref --verify` on the same ref.
//
// Go-only changes:
//
//   - A Rust helper that asserts or unwraps takes the test, so a failure
//     fails that test. The executors cannot take it: they panic where Rust
//     asserts, as the other ports of this package do.
//   - `in_isolated_store` takes the test instead of its name: the child
//     selects its Go test by `t.Name()`, and a skipped child skips its
//     parent.
//   - Go has no trait defaults, so each executor embeds
//     `core.CommandExecutorDefaults` and writes the forwarding methods
//     Rust's trait supplies.
//   - A Rust `Mutex<Vec<_>>` field is a `Mutex[[]_]`; `recorded` returns a
//     copy of it taken under the lock.
//   - Rust's `#[cfg(unix)]` on a helper only records that its tests are Unix
//     tests. Every helper here compiles everywhere, so none has a build
//     constraint; the Unix-only parts of a body check `runtime.GOOS`.

package controller

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// lifecycleTestsModule is `module_path!()` of the Rust tests module.
const lifecycleTestsModule = "mj_controller::controller::lifecycle::tests"

// A sub-agent whose first prompt was refused for good was recorded as
// failed on a bare target, with its worker stopped.
func failedSubagentRelation(sessionID string) core.SubagentRecord {
	model := "haiku"
	return core.SubagentRecord{
		TaskType:         nil,
		SpawnWorktree:    nil,
		ResumeWithParent: false,
		Kind:             core.SubagentKindWorker,
		ReviewerLaunch:   nil,
		ChildSessionID:   sessionID,
		ParentSessionID:  "parent-1",
		TaskName:         "count lines",
		ProfileID:        "claude",
		Model:            &model,
		Effort:           nil,
		WorkingDirectory: "",
		InitialPrompt:    "count lines",
		RequestKey:       "request-1",
		CreatedAt:        "2026-09-29T00:00:00Z",
		NoticedTurn:      nil,
		ReportedFinish:   nil,
		HandbackTool:     true,
		Orchestrator:     false,
	}
}

func failedSubagentController(workerRoot string, sessionID string) Controller {
	session := store.CheckpointTestSession(sessionID)
	session.State = core.SessionStateError
	lastError := "this agent does not offer high as a effort"
	session.LastError = &lastError
	session.Checkpoint = nil
	session.TargetTemplateID = "local"
	session.Target = core.TargetLocatorLocalBare{WorkerRoot: workerRoot}
	relation := failedSubagentRelation(sessionID)
	config := core.DefaultConfig()
	config.Targets["local"] = core.TargetTemplateLocalBare{}
	state := core.NewStateState()
	state.EnvironmentOwners.Insert(sessionID, sessionID)
	state.Sessions.Insert(sessionID, session)
	state.Subagents.Insert(sessionID, core.SubagentMetadataFrom(&relation))
	return Controller{Config: config, State: state}
}

// seedChildReports gives the child a running parent and a report directory
// next to an unrelated one, and returns the directory that holds both.
func seedChildReports(t *testing.T, controller *Controller, childID string, directory string) string {
	t.Helper()
	parentID := "abcdefabcdefabcdefabcdefabcdefab"
	parent := store.CheckpointTestSession(parentID)
	parent.State = core.SessionStateRunning
	parent.TargetTemplateID = "local"
	projectDirectory := filepath.Join(directory, "project")
	parent.ProjectDirectory = &projectDirectory
	parent.Target = core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(directory, parentID)}
	requireNoError(t, store.SaveSession(&parent))
	controller.State.Sessions.Insert(parentID, parent)
	relation := failedSubagentRelation(childID)
	relation.ParentSessionID = parentID
	controller.State.Subagents.Insert(childID, core.SubagentMetadataFrom(&relation))
	requireNoError(t, store.SaveSubagentSession(controller.State.Sessions.Index(childID), &relation))
	root := filepath.Join(directory, "project", ".mj", "agents")
	requireNoError(t, os.MkdirAll(filepath.Join(root, childID), 0o777))
	requireNoError(t, os.MkdirAll(filepath.Join(root, "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"), 0o777))
	requireNoError(t, os.WriteFile(filepath.Join(root, childID, "report.log"), []byte("durable report"), 0o666))
	requireNoError(t, store.RecordSubagentReportDir(childID, filepath.Join(root, childID)))
	return root
}

// Rust: #[cfg(unix)]
type refusePrivateRootRemoval struct {
	core.CommandExecutorDefaults
}

func (refusePrivateRootRemoval) PauseDeadline() *core.DeadlinePause { return core.DeadlinePauseNone() }

func (refusePrivateRootRemoval) CancellationRequestedWithoutDeadline() bool { return false }

func (e refusePrivateRootRemoval) ExecuteWithoutDeadline(command *core.CommandSpec) (core.CommandOutput, error) {
	return e.Execute(command)
}

func (refusePrivateRootRemoval) ExecuteWithStdinWithoutDeadline(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	return core.ProcessExecutor{}.ExecuteWithStdinWithoutDeadline(command, input)
}

func (e refusePrivateRootRemoval) ExecuteCleanup(command *core.CommandSpec) (core.CommandOutput, error) {
	return e.Execute(command)
}

func (e refusePrivateRootRemoval) ExecuteCleanupWithTimeout(command *core.CommandSpec, _ time.Duration) (core.CommandOutput, error) {
	return e.ExecuteCleanup(command)
}

func (refusePrivateRootRemoval) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	if command.Purpose == "remove a stopped borrowed-target sub-agent's private worker state" {
		return core.CommandOutput{}, errors.New("injected private root removal failure")
	}
	return core.ProcessExecutor{}.Execute(command)
}

// Records the purpose of every command. The worker-root probe either runs
// for real or fails as if SSH or Podman were unreachable; every other command
// fails, so a close that tries to restart a worker is visible. A close first
// tries the relay, which is not an executor command: a root without a worker
// binary, or whose binary exits at once, is a dead relay transport.
type rootProbeExecutor struct {
	core.CommandExecutorDefaults
	probeFails bool
	// What the worker liveness probe answers.
	worker   string
	purposes async.Mutex[[]string]
}

// recorded is a copy of the purposes run so far.
func (e *rootProbeExecutor) recorded() []string {
	var purposes []string
	e.purposes.With(func(recorded *[]string) { purposes = slices.Clone(*recorded) })
	if purposes == nil {
		purposes = []string{}
	}
	return purposes
}

func (e *rootProbeExecutor) PauseDeadline() *core.DeadlinePause { return core.DeadlinePauseNone() }

func (e *rootProbeExecutor) CancellationRequestedWithoutDeadline() bool {
	return e.CancellationRequested()
}

func (e *rootProbeExecutor) ExecuteWithoutDeadline(command *core.CommandSpec) (core.CommandOutput, error) {
	return e.Execute(command)
}

func (e *rootProbeExecutor) ExecuteWithStdinWithoutDeadline(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	return e.ExecuteWithStdin(command, input)
}

func (e *rootProbeExecutor) ExecuteCleanup(command *core.CommandSpec) (core.CommandOutput, error) {
	return e.Execute(command)
}

func (e *rootProbeExecutor) ExecuteCleanupWithTimeout(command *core.CommandSpec, _ time.Duration) (core.CommandOutput, error) {
	return e.ExecuteCleanup(command)
}

func (e *rootProbeExecutor) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	e.purposes.With(func(recorded *[]string) { *recorded = append(*recorded, command.Purpose) })
	switch {
	case command.Purpose == "probe Mjolnir worker root" && e.probeFails:
		return core.CommandOutput{}, errors.New("ssh: connect to host morannon: connection timed out")
	case command.Purpose == "probe Mjolnir worker daemon liveness":
		return core.CommandOutput{Status: 0, Stdout: []byte(e.worker + "\n"), Stderr: []byte{}}, nil
	case command.Purpose == "probe Mjolnir worker root",
		command.Purpose == "stop Mjolnir worker daemon",
		command.Purpose == "remove a stopped borrowed-target sub-agent's private worker state":
		return core.ProcessExecutor{}.Execute(command)
	default:
		return core.CommandOutput{}, fmt.Errorf("unexpected command: %s", command.Purpose)
	}
}

// partialRootClose is what `closeChildWithPartialRoot` reports. Rust returns
// it as the tuple `(purposes, ok, state, relay_state_kept, intent_left)`.
type partialRootClose struct {
	// The commands the close ran.
	purposes []string
	// Whether the close succeeded.
	ok bool
	// The child's state after the close.
	state core.SessionState
	// Whether the relay state file survived.
	relayStateKept bool
	// Whether the restart intent survived.
	intentLeft bool
}

// Close a Closing child whose root holds the binary and an exit record, plus
// relay state when `hasState`. The child carries the restart intent a failed
// checkpoint-only restart left behind. Returns the commands run, the result,
// the final state, whether the relay state survived and whether the intent
// did; nil in the parent of the isolated run, where Rust returns `None`.
//
// Rust takes the test's name here; the test is `t`.
func closeChildWithPartialRoot(t *testing.T, hasState bool, worker string) *partialRootClose {
	t.Helper()
	if !inIsolatedStore(t) {
		return nil
	}
	installIsolatedWriter(t)
	directory := t.TempDir()
	sessionID := "0123456789abcdef0123456789abcdef"
	workerRoot := filepath.Join(directory, sessionID)
	requireNoError(t, os.MkdirAll(workerRoot, 0o777))
	// A worker binary that exits at once: its relay proxy disconnects during
	// hello, which is how a dead worker looks from the controller. Stopping the
	// dead worker is a no-op that succeeds, as the real `hel worker stop` is.
	hel := filepath.Join(workerRoot, "hel")
	// Rust writes the script directly. A Go test binary forks from other
	// goroutines, and a child forked while the file is open for writing keeps
	// it busy past the close (ETXTBSY, #1036), so the write holds the fork
	// lock.
	func() {
		syscall.ForkLock.Lock()
		defer syscall.ForkLock.Unlock()
		requireNoError(t, os.WriteFile(hel, []byte("#!/bin/sh\n[ \"$2\" = stop ] && exit 0\nexit 1\n"), 0o666))
	}()
	if runtime.GOOS != "windows" {
		requireNoError(t, os.Chmod(hel, 0o755))
		// Control commands run a control worker staged in the root; this
		// stand-in answers them.
		control := targets.ControlWorkerPath(workerRoot)
		core.InstallFakeCommand(filepath.Dir(control), filepath.Base(control), "")
	}
	requireNoError(t, os.WriteFile(filepath.Join(workerRoot, "worker-exit.json"), []byte("{}"), 0o666))
	if hasState {
		requireNoError(t, os.WriteFile(filepath.Join(workerRoot, core.RelayStateFile), []byte("{}"), 0o666))
	}
	controller := failedSubagentController(workerRoot, sessionID)
	controller.State.Sessions.IndexMut(sessionID).State = core.SessionStateClosing
	seedChildReports(t, &controller, sessionID, directory)
	intent := store.WorkerRestartIntent{
		OperationID:  "failed-checkpoint-only-restart",
		Target:       controller.State.Sessions.Index(sessionID).Target,
		DesiredBuild: "",
	}
	_, err := store.WorkerTestRunBlocking(t.Context(), sessionID, "seed intent", core.ProcessExecutor{}, func(ctx context.Context) (struct{}, error) {
		if err := store.BeginWorkerRestart(ctx, sessionID, &intent); err != nil {
			return struct{}{}, err
		}
		return struct{}{}, store.AdvanceWorkerRestart(ctx, sessionID, intent.OperationID, store.WorkerRestartPhaseSwapping)
	})
	requireNoError(t, err)
	executor := &rootProbeExecutor{probeFails: false, worker: worker}
	PersistControllerFixture(&controller)
	admission := store.SessionAdmission(sessionID)
	_, suspendErr := controller.SuspendSubagentControlled(t.Context(), &admission, sessionID, executor, nil, nil)
	purposes := executor.recorded()
	restart, err := store.LoadWorkerRestart(sessionID)
	requireNoError(t, err)
	_, statErr := os.Stat(filepath.Join(workerRoot, core.RelayStateFile))
	return &partialRootClose{
		purposes:       purposes,
		ok:             suspendErr == nil,
		state:          controller.State.Sessions.Index(sessionID).State,
		relayStateKept: statErr == nil,
		intentLeft:     restart != nil,
	}
}

type failingExecutor struct {
	core.CommandExecutorDefaults
}

func (failingExecutor) PauseDeadline() *core.DeadlinePause { return core.DeadlinePauseNone() }

func (e failingExecutor) CancellationRequestedWithoutDeadline() bool {
	return e.CancellationRequested()
}

func (e failingExecutor) ExecuteWithoutDeadline(command *core.CommandSpec) (core.CommandOutput, error) {
	return e.Execute(command)
}

func (e failingExecutor) ExecuteWithStdinWithoutDeadline(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	return e.ExecuteWithStdin(command, input)
}

func (e failingExecutor) ExecuteCleanup(command *core.CommandSpec) (core.CommandOutput, error) {
	return e.Execute(command)
}

func (e failingExecutor) ExecuteCleanupWithTimeout(command *core.CommandSpec, _ time.Duration) (core.CommandOutput, error) {
	return e.ExecuteCleanup(command)
}

func (failingExecutor) Execute(*core.CommandSpec) (core.CommandOutput, error) {
	return core.CommandOutput{Status: 1, Stdout: []byte{}, Stderr: []byte("teardown unavailable")}, nil
}

// Run the calling test alone, with a data directory of its own: destroying a
// session removes its attachment store under the data directory. Returns
// whether this process is that run.
//
// Rust takes the test's name; the test is `t`. In the parent a failing child
// fails `t`, and a skipping child skips it.
func inIsolatedStore(t *testing.T) bool {
	t.Helper()
	if _, ok := os.LookupEnv(IsolatedStoreChild); ok {
		return true
	}
	runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(lifecycleTestsModule, t.Name())).
		Env(IsolatedStoreChild, "1").
		IsolatedStore(t.TempDir()))
	return false
}

// -- releasing mbx build state when a workspace goes -----------------------

// The `$0` the mbx release script runs under.
const releaseLabel = "mj-mbx-release"

func isRelease(command *core.CommandSpec) bool {
	return slices.ContainsFunc(command.Args, func(argument string) bool {
		return strings.Contains(argument, releaseLabel)
	})
}

// releaseRecord is one mbx release `realTargetsRecordedRelease` answered.
// Rust stores it as the tuple `(command, checkout_present)`.
type releaseRecord struct {
	command core.CommandSpec
	// Whether the checkout still existed when the release ran.
	checkoutPresent bool
}

// Runs every command for real except the mbx release, which it records and
// answers with `releaseStatus`. It also notes whether the checkout still
// existed when the release ran.
//
// Rust: #[cfg(unix)]
type realTargetsRecordedRelease struct {
	core.CommandExecutorDefaults
	releaseStatus int
	checkout      string
	releases      async.Mutex[[]releaseRecord]
}

// recorded is a copy of the releases answered so far.
func (e *realTargetsRecordedRelease) recorded() []releaseRecord {
	releases := []releaseRecord{}
	e.releases.With(func(recorded *[]releaseRecord) { releases = append(releases, *recorded...) })
	return releases
}

func (e *realTargetsRecordedRelease) PauseDeadline() *core.DeadlinePause {
	return core.DeadlinePauseNone()
}

func (e *realTargetsRecordedRelease) CancellationRequestedWithoutDeadline() bool {
	return e.CancellationRequested()
}

func (e *realTargetsRecordedRelease) ExecuteWithoutDeadline(command *core.CommandSpec) (core.CommandOutput, error) {
	return e.Execute(command)
}

func (e *realTargetsRecordedRelease) ExecuteWithStdinWithoutDeadline(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	return e.ExecuteWithStdin(command, input)
}

func (e *realTargetsRecordedRelease) ExecuteCleanup(command *core.CommandSpec) (core.CommandOutput, error) {
	return e.Execute(command)
}

func (e *realTargetsRecordedRelease) ExecuteCleanupWithTimeout(command *core.CommandSpec, _ time.Duration) (core.CommandOutput, error) {
	return e.ExecuteCleanup(command)
}

func (e *realTargetsRecordedRelease) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	if !isRelease(command) {
		return core.ProcessExecutor{}.Execute(command)
	}
	_, statErr := os.Stat(e.checkout)
	e.releases.With(func(recorded *[]releaseRecord) {
		*recorded = append(*recorded, releaseRecord{command: command.Clone(), checkoutPresent: statErr == nil})
	})
	stderr := []byte{}
	if e.releaseStatus != 0 {
		stderr = []byte("mbx: permission denied")
	}
	return core.CommandOutput{Status: e.releaseStatus, Stdout: []byte{}, Stderr: stderr}, nil
}

// Answers every command with success and records them in order.
type recordingTargets struct {
	core.CommandExecutorDefaults
	commands async.Mutex[[]core.CommandSpec]
}

// recorded is a copy of the commands run so far, in order.
func (e *recordingTargets) recorded() []core.CommandSpec {
	commands := []core.CommandSpec{}
	e.commands.With(func(recorded *[]core.CommandSpec) { commands = append(commands, *recorded...) })
	return commands
}

func (e *recordingTargets) releases() []core.CommandSpec {
	releases := []core.CommandSpec{}
	for _, command := range e.recorded() {
		if isRelease(&command) {
			releases = append(releases, command)
		}
	}
	return releases
}

// The position of the first command whose arguments mention `needle`.
func (e *recordingTargets) position(needle string) (int, bool) {
	for index, command := range e.recorded() {
		if slices.ContainsFunc(command.Args, func(argument string) bool { return strings.Contains(argument, needle) }) {
			return index, true
		}
	}
	return 0, false
}

func (e *recordingTargets) PauseDeadline() *core.DeadlinePause { return core.DeadlinePauseNone() }

func (e *recordingTargets) CancellationRequestedWithoutDeadline() bool {
	return e.CancellationRequested()
}

func (e *recordingTargets) ExecuteWithoutDeadline(command *core.CommandSpec) (core.CommandOutput, error) {
	return e.Execute(command)
}

func (e *recordingTargets) ExecuteWithStdinWithoutDeadline(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	return e.ExecuteWithStdin(command, input)
}

func (e *recordingTargets) ExecuteCleanup(command *core.CommandSpec) (core.CommandOutput, error) {
	return e.Execute(command)
}

func (e *recordingTargets) ExecuteCleanupWithTimeout(command *core.CommandSpec, _ time.Duration) (core.CommandOutput, error) {
	return e.ExecuteCleanup(command)
}

func (e *recordingTargets) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	e.commands.With(func(recorded *[]core.CommandSpec) { *recorded = append(*recorded, command.Clone()) })
	return core.CommandOutput{Status: 0, Stdout: []byte{}, Stderr: []byte{}}, nil
}

// The arguments the release script receives after its `$0`.
func releaseArguments(t *testing.T, release *core.CommandSpec) []string {
	t.Helper()
	label := slices.Index(release.Args, releaseLabel)
	if label < 0 {
		t.Fatal("the release script's $0")
	}
	return release.Args[label+1:]
}

// The repositories of the bundle the release tests' sessions check out.
func twoRepositoryBundle() core.ProjectBundle {
	repository := func(id string) core.ProjectRepository {
		github := "owner/" + id
		return core.ProjectRepository{
			ID:           id,
			Github:       &github,
			MbxNamespace: nil,
			Local:        nil,
			Destination:  id,
			GitRef:       nil,
		}
	}
	return core.ProjectBundle{
		PrimaryRepo:  "app",
		Repositories: []core.ProjectRepository{repository("app"), repository("lib")},
	}
}

// A running local managed clone session whose worker root is `workerRoot`.
//
// Rust: #[cfg(unix)]
func runningManagedCloneController(repository string, workerRoot string, sessionID string) Controller {
	session := ManagedCloneSession(repository, sessionID)
	session.State = core.SessionStateRunning
	session.TargetTemplateID = "local"
	session.Target = core.TargetLocatorLocalBare{WorkerRoot: workerRoot}
	session.Checkpoint = nil
	config := core.DefaultConfig()
	config.Targets["local"] = core.TargetTemplateLocalBare{}
	state := core.NewStateState()
	state.EnvironmentOwners.Insert(sessionID, sessionID)
	state.Sessions.Insert(sessionID, session)
	return Controller{Config: config, State: state}
}

// A stopped Podman session, with or without the shared build cache.
func stoppedCachedPodmanController(t *testing.T, sessionID string, cached bool) Controller {
	t.Helper()
	controller := StoppedPodmanCleanupController(sessionID)
	if controller.Config.Bundles == nil {
		controller.Config.Bundles = map[string]core.ProjectBundle{}
	}
	controller.Config.Bundles["project"] = twoRepositoryBundle()
	session := controller.State.Sessions.IndexMut(sessionID)
	workspace, err := core.NewContainerWorkspace(sessionID)
	requireNoError(t, err)
	session.ContainerWorkspace = &workspace
	session.BuildCache = nil
	if cached {
		session.BuildCache = &core.SessionBuildCache{
			Host:       "local",
			Directory:  "/srv/mbx-cache",
			MaxSize:    nil,
			TargetRoot: nil,
		}
	}
	return controller
}

// A bare origin with one commit on `main`, and the clone of it a managed
// session owns under `.mj/clones`. Returns the origin and the clone.
//
// Rust: #[cfg(unix)]
func initManagedCloneWithOrigin(t *testing.T, temp string, sessionID string) (string, string) {
	t.Helper()
	origin := filepath.Join(temp, "origin.git")
	seed := filepath.Join(temp, "seed")
	clone := filepath.Join(origin, ".mj", "clones", sessionID)
	requireNoError(t, os.MkdirAll(filepath.Dir(clone), 0o777))
	_ = os.RemoveAll(clone)
	runGit := func(directory string, args ...string) {
		t.Helper()
		argv := args
		if directory != "" {
			argv = append([]string{"-C", directory}, args...)
		}
		command := exec.Command("git", argv...)
		command.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.com")
		output, err := core.Capture(context.Background(), command)
		requireNoError(t, err)
		if !output.Status.Success() {
			t.Fatalf("git %q: %s", args, core.LossyUTF8(output.Stderr))
		}
	}
	runGit("", "init", "--bare", "--initial-branch=main", origin)
	runGit("", "init", "--initial-branch=main", seed)
	requireNoError(t, os.WriteFile(filepath.Join(seed, "README.md"), []byte("hello\n"), 0o666))
	runGit(seed, "add", "README.md")
	runGit(seed, "commit", "-m", "initial")
	runGit(seed, "remote", "add", "origin", origin)
	runGit(seed, "push", "origin", "main")
	runGit("", "clone", origin, clone)
	return origin, clone
}

// Rust: #[cfg(unix)]
func attachLocalManagedClone(session *core.SessionRecord, clone string, origin string) {
	projectDirectory := clone
	session.ProjectDirectory = &projectDirectory
	baseCommit := "0123456789abcdef0123456789abcdef01234567"
	session.ManagedWorktree = &core.ManagedWorktree{
		Kind:                   core.ManagedCheckoutKindClone,
		SourceProjectDirectory: origin,
		SourceRepository:       origin,
		WorktreeRoot:           clone,
		Branch:                 "main",
		Target:                 core.ManagedWorktreeTargetLocal{},
		BaseCommit:             &baseCommit,
	}
}

// A closing local bare session whose worker root exists, and that root.
//
// Rust: #[cfg(unix)]
func interruptedLocalSuspendFixture(t *testing.T, directory string, sessionID string) (Controller, string) {
	t.Helper()
	workerRoot := filepath.Join(directory, "workers", sessionID)
	requireNoError(t, os.MkdirAll(workerRoot, 0o777))
	session := store.CheckpointTestSession(sessionID)
	session.State = core.SessionStateClosing
	session.TargetTemplateID = "local"
	session.Target = core.TargetLocatorLocalBare{WorkerRoot: workerRoot}
	config := core.DefaultConfig()
	config.Targets["local"] = core.TargetTemplateLocalBare{}
	state := core.NewStateState()
	state.Sessions.Insert(sessionID, session)
	return Controller{Config: config, State: state}, workerRoot
}

// Cancels the executor's supervisor when the worker liveness probe runs, and
// runs every other command for real. Rust: `CancelOnWorkerProbe(AtomicBool)`,
// whose field `0` is `cancelled`.
//
// Rust: #[cfg(unix)]
type cancelOnWorkerProbe struct {
	core.CommandExecutorDefaults
	cancelled atomic.Bool
}

func (e *cancelOnWorkerProbe) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	if command.Purpose == "probe Mjolnir worker daemon liveness" {
		e.cancelled.Store(true)
		return core.CommandOutput{}, errors.New("cancelled during worker observation")
	}
	return core.ProcessExecutor{}.Execute(command)
}

func (e *cancelOnWorkerProbe) ExecuteCleanup(command *core.CommandSpec) (core.CommandOutput, error) {
	return e.Execute(command)
}

func (e *cancelOnWorkerProbe) ExecuteCleanupWithTimeout(command *core.CommandSpec, _ time.Duration) (core.CommandOutput, error) {
	return e.ExecuteCleanup(command)
}

func (e *cancelOnWorkerProbe) ExecuteWithoutDeadline(command *core.CommandSpec) (core.CommandOutput, error) {
	return e.Execute(command)
}

func (e *cancelOnWorkerProbe) ExecuteWithStdinWithoutDeadline(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	return core.ProcessExecutor{}.ExecuteWithStdinWithoutDeadline(command, input)
}

func (e *cancelOnWorkerProbe) CancellationRequested() bool { return e.cancelled.Load() }

func (e *cancelOnWorkerProbe) CancellationRequestedWithoutDeadline() bool {
	return e.CancellationRequested()
}

func (e *cancelOnWorkerProbe) PauseDeadline() *core.DeadlinePause { return core.DeadlinePauseNone() }

// Runs git and uname for real, answers a liveness probe as a dead worker and
// every other command with success, and refuses a new checkpoint export.
//
// Rust: #[cfg(unix)]
type noExportExecutor struct {
	core.CommandExecutorDefaults
}

func (noExportExecutor) PauseDeadline() *core.DeadlinePause { return core.DeadlinePauseNone() }

func (noExportExecutor) CancellationRequestedWithoutDeadline() bool { return false }

func (e noExportExecutor) ExecuteWithoutDeadline(command *core.CommandSpec) (core.CommandOutput, error) {
	return e.Execute(command)
}

func (e noExportExecutor) ExecuteWithStdinWithoutDeadline(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	return e.ExecuteWithStdin(command, input)
}

func (e noExportExecutor) ExecuteCleanup(command *core.CommandSpec) (core.CommandOutput, error) {
	return e.Execute(command)
}

func (e noExportExecutor) ExecuteCleanupWithTimeout(command *core.CommandSpec, _ time.Duration) (core.CommandOutput, error) {
	return e.ExecuteCleanup(command)
}

func (noExportExecutor) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	if command.Purpose == "export target checkpoint" {
		panic(fmt.Sprintf("assertion `left != right` failed: sealed legacy close must not run a new export\n  left: %s\n right: %s",
			core.RustDebugString(command.Purpose), core.RustDebugString("export target checkpoint")))
	}
	if command.Program == "git" || command.Program == "uname" ||
		slices.ContainsFunc(command.Args, func(argument string) bool { return strings.Contains(argument, "uname") }) {
		return core.ProcessExecutor{}.Execute(command)
	}
	stdout := []byte{}
	if strings.Contains(command.Purpose, "liveness") {
		stdout = []byte("dead\n")
	}
	return core.CommandOutput{Status: 0, Stdout: stdout, Stderr: []byte{}}, nil
}

func (e noExportExecutor) ExecuteWithStdin(command *core.CommandSpec, _ io.Reader) (core.CommandOutput, error) {
	return e.Execute(command)
}

// Answer the batched suspend probes as the target's shell would, so fakes
// check what the controller parses instead of a second copy of the framing.
// `file` is the target's wire directory, `workerAlive` the worker's state at
// the moment of the call, and `origin` what `git config --get
// remote.origin.url` prints in every checkout. Returns false for any other
// command.
//
// Rust: #[cfg(unix)]
func batchedSuspendProbeAnswer(command *core.CommandSpec, file func(name string) ([]byte, bool), workerAlive func() bool, origin string) (core.CommandOutput, bool) {
	return batchedSuspendProbeAnswerReading(command, func(name string) targets.ProbeFixture {
		if bytes, ok := file(name); ok {
			return targets.ProbeFixture{Name: name, Status: 0, Stdout: core.LossyUTF8(bytes), Stderr: ""}
		}
		return targets.ProbeFixture{Name: name, Status: 44, Stdout: "", Stderr: ""}
	}, workerAlive, origin)
}

// batchedSuspendProbeAnswerReading is batchedSuspendProbeAnswer for a target
// that can also hold a file its shell cannot read: read gives the frame.
func batchedSuspendProbeAnswerReading(command *core.CommandSpec, read func(name string) targets.ProbeFixture, workerAlive func() bool, origin string) (core.CommandOutput, bool) {
	if command.Purpose == "probe retained environment directory" {
		return core.CommandOutput{Stdout: []byte("present")}, true
	}

	joined := strings.Join(command.Args, " ")
	after := func(marker string) ([]string, bool) {
		_, rest, found := strings.Cut(joined, marker)
		if !found {
			return nil, false
		}
		tokens := []string{}
		for _, token := range strings.Fields(rest) {
			if token = strings.Trim(token, "'"); token != "" {
				tokens = append(tokens, token)
			}
		}
		return tokens, true
	}
	var frames []targets.ProbeFixture
	if arguments, ok := after("mj-read-suspend-records"); ok {
		for _, name := range arguments[1:] {
			frames = append(frames, read(name))
		}
	} else if arguments, ok := after("mj-read-suspend-origins"); ok {
		accepted := read(core.WorkerSuspendAccepted)
		frames = []targets.ProbeFixture{{Name: "accepted", Status: accepted.Status, Stdout: accepted.Stdout, Stderr: ""}}
		if accepted.Status != 0 {
			if len(arguments) == 0 {
				panic("attempt to subtract with overflow")
			}
			for index := 0; index < len(arguments)-1; index++ {
				frames = append(frames, targets.ProbeFixture{Name: fmt.Sprintf("origin%d", index), Status: 0, Stdout: origin, Stderr: ""})
			}
		}
	} else if _, ok := after("mj-wait-suspend-worker"); ok {
		if workerAlive() {
			progress := read(core.WorkerSuspendProgress)
			frames = []targets.ProbeFixture{
				{Name: "alive", Status: 0, Stdout: "alive", Stderr: ""},
				{Name: "progress", Status: progress.Status, Stdout: progress.Stdout, Stderr: ""},
			}
		} else {
			frames = []targets.ProbeFixture{{Name: "alive", Status: 0, Stdout: "dead", Stderr: ""}}
		}
	} else {
		return core.CommandOutput{}, false
	}
	return core.CommandOutput{Status: 0, Stdout: targets.SSHPodmanProbeFixture(frames), Stderr: []byte{}}, true
}
