// Port of mj-controller/src/controller/move_session/test_fixtures.rs.

// Fixtures shared by the move tests here and in mj-daemon, which reaches
// them through the `test-support` feature.

package controller

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

const MoveQueueSessionID = "0123456789abcdef0123456789abcdef"

// Run `test_name` alone in a child with its own store and the test worker
// binary; true in that child. `marker` is the environment variable that tells
// the child apart from the parent.
//
// `test_name` selects the Go test of the calling binary, as `targets.TestName`
// builds it.
func IsolatedTestChild(testName string, marker string) bool {
	if _, set := os.LookupEnv(marker); set {
		return true
	}
	directory, err := os.MkdirTemp("", "mj-move-isolated-child-")
	fixturePanic(err)
	defer os.RemoveAll(directory) //nolint:errcheck // a test fixture: the isolated child has exited, and the directory is under the system temporary directory
	targets.NewIsolatedTest(testName).
		Env(marker, "1").
		IsolatedStore(directory).
		Env("MJ_WORKER_BINARY", core.TestWorkerExecutable()).
		Run()
	return false
}

// Rust: #[cfg(unix)]
func ShellLiteral(path string) string {
	return "'" + strings.ReplaceAll(path, "'", `'\''`) + "'"
}

// A fixture owns every pipeline launched by its reconnect command. Register
// atomically before spawning the pipeline; shutdown closes registration first.
//
// Rust releases it on drop: a test calls `defer guard.Drop()`.
// Rust: #[cfg(unix)]
type TestProxyGroupGuard struct {
	directory string
}

// Rust: `TestProxyGroupGuard::new`.
func NewTestProxyGroupGuard(root string) TestProxyGroupGuard {
	directory := filepath.Join(root, "proxy-groups")
	fixturePanic(os.MkdirAll(directory, 0o777))
	return TestProxyGroupGuard{directory: directory}
}

func (t *TestProxyGroupGuard) RegistrationScript() string {
	return fmt.Sprintf(
		"set -e\nproxy_groups=%s\nprintf '%%s\\n' \"$$\" > \"$proxy_groups/$$.pending\"\nmv \"$proxy_groups/$$.pending\" \"$proxy_groups/$$\"\n",
		ShellLiteral(t.directory),
	)
}

func (t *TestProxyGroupGuard) RegisteredGroup() int32 {
	entries, err := os.ReadDir(t.directory)
	fixturePanic(err)
	for _, entry := range entries {
		if group, err := strconv.ParseInt(entry.Name(), 10, 32); err == nil {
			return int32(group)
		}
	}
	panic("proxy registered its group before answering hello")
}

// Rust: `TestProxyGroupGuard::group_exists`.
func TestProxyGroupGuardGroupExists(group int32) (bool, error) {
	return testProxyGroupExists(group)
}

// Rust: `Drop::drop`.
func (t *TestProxyGroupGuard) Drop() {
	// `Path::with_extension("reaping")` of `<root>/proxy-groups`, which has no
	// extension to replace.
	closed := t.directory + ".reaping"
	if err := os.Rename(t.directory, closed); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return
		}
		slog.Error("close test proxy registration", "error", err)
		return
	}
	groups, err := func() ([]int32, error) {
		entries, err := os.ReadDir(closed)
		if err != nil {
			return nil, err
		}
		groups := []int32{}
		for _, entry := range entries {
			if pid, err := strconv.ParseInt(entry.Name(), 10, 32); err == nil && pid > 1 {
				groups = append(groups, int32(pid))
			}
		}
		return groups, nil
	}()
	if err != nil {
		slog.Error("read test proxy groups", "error", err)
		return
	}
	// Kill every owned group before waiting or removing fixture files.
	for _, group := range groups {
		core.TerminateProcessGroup(int(group), syscall.SIGKILL)
	}
	for _, group := range groups {
		for {
			exists, err := TestProxyGroupGuardGroupExists(group)
			if err != nil {
				slog.Error("wait for test proxy reaping", "group", group, "error", err)
				break
			}
			if !exists {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	// RelayClient's existing reaper remains the sole Child/waitpid owner.
	if err := os.RemoveAll(closed); err != nil {
		slog.Error("remove stopped test proxy registrations", "error", err)
	}
}

func SourceRecoveryOperation(session *core.SessionRecord) core.MoveOperation {
	return core.MoveOperation{
		AcceptedOrigins:              nil,
		QuotaStopReason:              nil,
		QuotaCompletedCommandID:      nil,
		QuotaContinuation:            nil,
		PreparedDestination:          nil,
		AcceptedPreparation:          nil,
		AcknowledgeInterruption:      false,
		TransferRoute:                nil,
		Consent:                      core.SuspendConsent{},
		SkipKeepPaths:                []string{},
		GrantedKeys:                  []core.GrantedMoveKey{},
		GrantedEc2Rules:              []core.GrantedEc2Rule{},
		InPlaceContinuationCommandID: nil,
		InPlaceState:                 core.InPlaceMoveState{Kind: core.InPlaceMoveStateUnfenced},
		DeferredEnvironmentChanges:   []string{},
		SourceSnapshot:               nil,
		InPlace:                      false,
		SourceCheckpointOnly:         false,
		OperationID:                  "move-source-recovery",
		Selection: core.MoveSelection{
			OracleChoice:            nil,
			Subagents:               nil,
			Consent:                 core.SuspendConsent{},
			SkipKeepPaths:           []string{},
			ClearResourceAllocation: false,
			SessionID:               session.ID,
			ProfileID:               fixtureStr("destination"),
			TargetTemplateID:        fixtureStr("local-bare"),
			AdditionalMounts:        nil,
			ResourceAllocation:      nil,
		},
		SourceProfileID:             session.LastProfile,
		SourceTargetTemplateID:      session.TargetTemplateID,
		SourceTarget:                session.Target,
		SourceNativeSessionID:       fixtureStrCopy(session.NativeSessionID),
		InheritedResourceAllocation: nil,
		InheritedAdditionalMounts:   []core.AdditionalMount{},
		SourceAdditionalMounts:      []core.AdditionalMount{},
		SourceResourceAllocation:    nil,
		DestinationTarget:           nil,
		DestinationNativeSessionID:  nil,
		DestinationStoreID:          nil,
		ConfigurationFingerprint:    "source-recovery-test",
		Checkpoint:                  nil,
		RecoverySession:             nil,
		Queue:                       core.ResumeQueueDispositionDiscard,
		Phase:                       core.MovePhaseCapturing,
		QueueAdmissionStarted:       false,
		QueueAdmissionFinished:      false,
		CancellationRequested:       false,
		CreatedAt:                   session.CreatedAt,
		UpdatedAt:                   session.UpdatedAt,
		Error:                       nil,
	}
}

func fixtureStr(value string) *string { return &value }

func fixtureStrCopy(value *string) *string {
	if value == nil {
		return nil
	}
	return fixtureStr(*value)
}

// A `CommandExecutor` that really runs what it is given and remembers the
// purpose of every command. An in-place move is judged by what it did *not*
// run, so the commands have to be real and the record complete.
//
// It is built by `NewRecordingProcessExecutor`, which returns a pointer, and a
// test sets the exported fields on that pointer where Rust writes
// `RecordingProcessExecutor { field: .., ..executor() }`. The slices the
// executor records are read through `Purposes`, `Notices` and `CommandLines`;
// `PurposesField` and its siblings are Rust's `pub` fields, for the tests that
// lock them.
//
// Changed from the generated declaration: it embeds
// `core.CommandExecutorDefaults` and its methods take the types of
// `core.CommandExecutor`, so it implements that interface.
// Rust: #[cfg(unix)]
type RecordingProcessExecutor struct {
	core.CommandExecutorDefaults
	// The worker's checkpoint restore and export, run in this process.
	Worker        WorkerCheckpoint
	PurposesField async.Mutex[[]string]
	// Every command line, so a test can prove which paths were never named.
	CommandLinesField  async.Mutex[[]string]
	NoticesField       async.Mutex[[]string]
	MoveStopCallsField atomic.Uint64
	// Purpose substring whose command fails instead of running.
	FailPurpose  *string
	TestLiveness *string
	Cancelled    atomic.Bool
	DrainWait    *async.Notify
	HandoffGate  *core.Gate
	HandoffWork  async.Mutex[*core.UpgradeWork]
	Shutdown     atomic.Bool
	// Resumable work under this label cannot reacquire admission, as when a
	// daemon handoff has closed it.
	RefuseResume *string
}

var _ core.CommandExecutor = (*RecordingProcessExecutor)(nil)

// The worker's checkpoint operations, which mj-controller cannot name outside
// its own tests: each test binary passes mj-worker's.
// Rust: #[cfg(unix)]
type WorkerCheckpoint struct {
	// Restore the checkpoint named by the spec file at the path.
	Restore func(string) error
	// Export from the spec on the reader and return the checkpoint as JSON.
	Export func(io.Reader) ([]byte, error)
}

// Rust: `RecordingProcessExecutor::new`.
func NewRecordingProcessExecutor(worker WorkerCheckpoint) *RecordingProcessExecutor {
	return &RecordingProcessExecutor{Worker: worker}
}

func (r *RecordingProcessExecutor) Purposes() []string {
	var purposes []string
	r.PurposesField.With(func(recorded *[]string) { purposes = append([]string{}, *recorded...) })
	return purposes
}

func (r *RecordingProcessExecutor) Notices() []string {
	var notices []string
	r.NoticesField.With(func(recorded *[]string) { notices = append([]string{}, *recorded...) })
	return notices
}

func (r *RecordingProcessExecutor) CommandLines() []string {
	var lines []string
	r.CommandLinesField.With(func(recorded *[]string) { lines = append([]string{}, *recorded...) })
	return lines
}

func (r *RecordingProcessExecutor) MoveStopCalls() int {
	return int(r.MoveStopCallsField.Load())
}

func (r *RecordingProcessExecutor) Record(command *core.CommandSpec) {
	r.PurposesField.With(func(purposes *[]string) { *purposes = append(*purposes, command.Purpose) })
	r.CommandLinesField.With(func(lines *[]string) {
		*lines = append(*lines, fmt.Sprintf("%s %s", command.Program, strings.Join(command.Args, " ")))
	})
}

// Rust: `CommandExecutor::begin_resumable_work`.
func (r *RecordingProcessExecutor) BeginResumableWork() error {
	r.HandoffWork.With(func(work **core.UpgradeWork) {
		// Dropping the taken work releases its admission.
		(*work).Release()
		*work = nil
	})
	return nil
}

// Rust: `CommandExecutor::end_resumable_work`.
func (r *RecordingProcessExecutor) EndResumableWork(label string) error {
	if r.RefuseResume != nil && *r.RefuseResume == label {
		return errors.New("daemon upgrade handoff is underway")
	}
	if r.HandoffGate != nil {
		work, err := r.HandoffGate.EnterUnlessDraining(label)
		if err != nil {
			return err
		}
		r.HandoffWork.With(func(current **core.UpgradeWork) {
			// Assigning over the work drops the one it replaces.
			(*current).Release()
			*current = work
		})
	}
	return nil
}

// Rust: `CommandExecutor::shutdown_interrupted`.
func (r *RecordingProcessExecutor) ShutdownInterrupted() bool {
	return r.Shutdown.Load()
}

// Rust: `CommandExecutor::pause_deadline`.
func (r *RecordingProcessExecutor) PauseDeadline() *core.DeadlinePause {
	return core.DeadlinePauseNone()
}

// Rust: `CommandExecutor::cancellation_requested`.
func (r *RecordingProcessExecutor) CancellationRequested() bool {
	return r.Cancelled.Load()
}

// Rust: `CommandExecutor::cancellation_requested_without_deadline`.
func (r *RecordingProcessExecutor) CancellationRequestedWithoutDeadline() bool {
	return r.CancellationRequested()
}

// Rust: `CommandExecutor::execute_without_deadline`.
func (r *RecordingProcessExecutor) ExecuteWithoutDeadline(command *core.CommandSpec) (core.CommandOutput, error) {
	return r.Execute(command)
}

// Rust: `CommandExecutor::execute_with_stdin_without_deadline`.
func (r *RecordingProcessExecutor) ExecuteWithStdinWithoutDeadline(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	return r.ExecuteWithStdin(command, input)
}

// Rust: the trait default of `CommandExecutor::execute_cleanup`.
func (r *RecordingProcessExecutor) ExecuteCleanup(command *core.CommandSpec) (core.CommandOutput, error) {
	return r.Execute(command)
}

// Rust: the trait default of `CommandExecutor::execute_cleanup_with_timeout`.
func (r *RecordingProcessExecutor) ExecuteCleanupWithTimeout(command *core.CommandSpec, _ time.Duration) (core.CommandOutput, error) {
	return r.ExecuteCleanup(command)
}

// Rust: `CommandExecutor::execute`.
func (r *RecordingProcessExecutor) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	r.Record(command)
	if command.Purpose == "probe Mjolnir worker daemon liveness" && r.TestLiveness != nil {
		return core.CommandOutput{
			Status: 0,
			Stdout: []byte(*r.TestLiveness + "\n"),
			Stderr: []byte{},
		}, nil
	}
	if r.FailPurpose != nil && strings.Contains(command.Purpose, *r.FailPurpose) {
		return core.CommandOutput{}, fmt.Errorf("%s failed in this test", command.Purpose)
	}
	if command.Purpose == "restore target checkpoint" {
		if len(command.Args) == 0 {
			panic("restore spec path")
		}
		spec := command.Args[len(command.Args)-1]
		if err := r.Worker.Restore(spec); err != nil {
			return core.CommandOutput{}, err
		}
		return core.CommandOutput{Status: 0, Stdout: []byte{}, Stderr: []byte{}}, nil
	}
	return core.ProcessExecutor{}.Execute(command)
}

// Rust: `CommandExecutor::execute_with_stdin`.
func (r *RecordingProcessExecutor) ExecuteWithStdin(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	r.Record(command)
	if command.Purpose == "export target checkpoint" {
		exported, err := r.Worker.Export(input)
		if err != nil {
			return core.CommandOutput{}, err
		}
		return core.CommandOutput{Status: 0, Stdout: exported, Stderr: []byte{}}, nil
	}
	return core.ProcessExecutor{}.ExecuteWithStdin(command, input)
}

// Rust: `CommandExecutor::notify_notice`.
func (r *RecordingProcessExecutor) NotifyNotice(notice string) {
	r.NoticesField.With(func(notices *[]string) { *notices = append(*notices, notice) })
	if notice == "Waiting for subagent requests to finish" && r.DrainWait != nil {
		r.DrainWait.NotifyOne()
	}
}

// Rust: `CommandExecutor::stop_borrowed_workers_before_quiesce`.
func (r *RecordingProcessExecutor) StopBorrowedWorkersBeforeQuiesce(ctx context.Context) error {
	r.MoveStopCallsField.Add(1)
	return nil
}

// Install the stand-in worker binary for a LocalBare in-place move.
//
// The controller installs whatever `MJ_WORKER_BINARY` names as
// `<worker_root>/hel`, and the checked-in fake dispatcher reads its behaviour
// from `<worker_root>/hel.script`. The in-place reset unlinks `hel` but not
// `hel.script`, so one script serves the harness before and after the swap:
// `worker proxy` becomes the relay server the controller reconnects to, and
// `worker restore-checkpoint` leaves the relay seed a real restore would.
//
// The relay is this test binary run again as `LatchRelayChildTest` (Rust runs
// `--exact <child test> --nocapture`).
// Rust: #[cfg(unix)]
func InstallInPlaceWorkerScript(workerRoot string, frontier uint64, digest string) {
	binary, err := os.Executable()
	fixturePanic(err)
	root := ShellLiteral(workerRoot)
	script := fmt.Sprintf(`case "${2:-}" in
build-id)
    if [ -f %[1]s/worker-build ]; then cat %[1]s/worker-build; else printf '%%s\n' '%[2]s'; fi
    ;;
proxy)
    unset %[3]s MJ_TEST_LATCH_RELAY_MAX_PROTOCOL
    %[4]s=%[1]s
    export %[4]s
    %[5]s -test.run %[6]s -test.v | grep --line-buffered '^{'
    ;;
restore-checkpoint)
    cat >%[1]s/relay-seed.json <<'SEED'
{"event_frontier":%[7]d,"event_frontier_digest":"%[8]s","queued_prompts":[]}
SEED
    ;;
esac
exit 0
`,
		root,
		core.WorkerBuildID(),
		core.LatchCheckpointOnly,
		core.LatchRelayRoot,
		ShellLiteral(binary),
		ShellLiteral("^"+LatchRelayChildTest+"$"),
		frontier,
		digest,
	)
	core.InstallFakeCommand(workerRoot, "hel", script)
}

// The state an in-place move starts its destination half from: the source
// sealed, its checkpoint installed, and its target still on the record. That
// is exactly what `an_in_place_move_close_seals_the_source_and_keeps_its_target`
// proves a retained close leaves behind.
//
// Rust holds the fixture's directory as a `TempDir` that its drop removes: a
// test calls `defer fixture.Drop()`.
// Rust: #[cfg(unix)]
type InPlaceFixture struct {
	Directory       string
	WorkerRoot      string
	Checkout        string
	SourceHome      string
	DestinationHome string
	Checkpoint      core.CheckpointMetadata
	Controller      Controller
}

// Remove the fixture's directory, as the drop of Rust's `TempDir` does.
func (i *InPlaceFixture) Drop() {
	if err := os.RemoveAll(i.Directory); err != nil {
		slog.Warn("could not remove the in-place fixture directory", "path", i.Directory, "error", err)
	}
}

// Rust: #[cfg(unix)]
const InPlaceSourceProfile = "claude-source"

// Rust: #[cfg(unix)]
const InPlaceDestinationProfile = "claude-destination"

// Rust: `in_place_fixture`. It writes the session and its projection to the
// store of the running test, so the caller runs in an isolated store.
// Rust: #[cfg(unix)]
func TestFixturesInPlaceFixture(destinationKind core.HarnessKind, sourceKind core.HarnessKind) InPlaceFixture {
	return inPlaceFixture(destinationKind, sourceKind, nil)
}

// TestFixturesInPlaceFixtureInContainer is `in_place_fixture` with the source
// in a Docker container, a target every controller runs (a Windows one runs
// no local bare sessions). The container's file system is the directory
// containerRoot of this machine: the fixture writes the worker root and the
// checkout there, at their paths in the container, where a stand-in engine
// that maps the container's paths onto containerRoot finds them. The
// container's worker is its image's, so no stand-in `hel` is installed.
// WorkerRoot and Checkout are where those are on this machine.
func TestFixturesInPlaceFixtureInContainer(destinationKind core.HarnessKind, sourceKind core.HarnessKind, containerRoot string) InPlaceFixture {
	return inPlaceFixture(destinationKind, sourceKind, &containerRoot)
}

// inPlaceFixture is `in_place_fixture` on a local bare worker, or in the
// container whose file system is containerRoot when that is not nil.
func inPlaceFixture(destinationKind core.HarnessKind, sourceKind core.HarnessKind, containerRoot *string) InPlaceFixture {
	directory, err := os.MkdirTemp("", "mj-in-place-fixture-")
	fixturePanic(err)
	// A LocalBare worker root has to end in the session id.
	workerRoot := filepath.Join(directory, core.LatchRelaySession)
	checkout := filepath.Join(directory, "checkout")
	targetTemplateID := "local-bare"
	var targetTemplate core.TargetTemplate = core.TargetTemplateLocalBare{}
	var target core.TargetLocator = core.TargetLocatorLocalBare{WorkerRoot: workerRoot}
	projectDirectory := checkout
	if containerRoot != nil {
		container, err := core.ResourceName(core.LatchRelaySession)
		fixturePanic(err)
		targetTemplateID = "docker"
		targetTemplate = core.TargetTemplateLocalDocker{ContainerTemplate: core.ContainerTemplate{
			Image:            core.DefaultSessionImage,
			PullPolicy:       core.ImagePullPolicyAuto,
			WorkspaceStorage: core.PodmanWorkspaceStoragePodmanVolume{},
		}}
		target = core.TargetLocatorLocalDocker{ContainerID: container}
		backend, err := core.TargetsTargetLocatorFromRecordedTarget(core.RecordedTarget{Locator: target, SessionID: core.LatchRelaySession})
		fixturePanic(err)
		containerWorkerRoot, err := core.WorkerRoot(&backend, core.LatchRelaySession)
		fixturePanic(err)
		workerRoot = filepath.Join(*containerRoot, filepath.FromSlash(containerWorkerRoot))
		projectDirectory = core.ContainerWorkspace
		checkout = filepath.Join(*containerRoot, filepath.FromSlash(projectDirectory))
	}
	archives := filepath.Join(directory, "archives")
	sourceHome := filepath.Join(directory, "source-profile")
	destinationHome := filepath.Join(directory, "destination-profile")
	for _, path := range []string{workerRoot, checkout, archives, sourceHome, destinationHome} {
		fixturePanic(os.MkdirAll(path, 0o777))
	}
	git := func(args ...string) { store.TestGit(checkout, args) }
	git("init", "-b", "main")
	git("config", "user.email", "move@example.invalid")
	git("config", "user.name", "Move test")
	git("commit", "--allow-empty", "-m", "fixture")
	git("remote", "add", "origin", "https://github.com/example/project.git")
	// `stage_profile` copies an allowlist per harness kind, so the file that
	// tells the two profiles apart has to be one of those names.
	for _, profile := range []struct{ home, owner string }{
		{sourceHome, "source"},
		{destinationHome, "destination"},
	} {
		fixturePanic(os.WriteFile(filepath.Join(profile.home, "settings.json"), []byte(fmt.Sprintf(`{"profile":"%s"}`, profile.owner)), 0o666))
		fixturePanic(os.WriteFile(filepath.Join(profile.home, "auth.json"), []byte(fmt.Sprintf(`{"profile":"%s"}`, profile.owner)), 0o666))
	}
	// Work the swap must not touch: an untracked file beside the project and
	// anything else the session left in its worker root.
	fixturePanic(os.WriteFile(filepath.Join(checkout, "untracked.txt"), []byte("agent work"), 0o666))
	fixturePanic(os.WriteFile(filepath.Join(workerRoot, "build-cache.txt"), []byte("warm cache"), 0o666))
	// What the sealed source left installed in the worker root.
	fixturePanic(os.MkdirAll(filepath.Join(workerRoot, "profile"), 0o777))
	fixturePanic(os.WriteFile(filepath.Join(workerRoot, "profile", "settings.json"), []byte(`{"profile":"source"}`), 0o666))
	// Nothing copies this file and nothing overwrites it: only removing the
	// previous profile home can make it disappear.
	fixturePanic(os.WriteFile(filepath.Join(workerRoot, "profile", "source-only.txt"), []byte("old harness state"), 0o666))
	fixturePanic(os.WriteFile(filepath.Join(workerRoot, "launch.json"), []byte("{}"), 0o666))
	ownership, err := core.SerdeJSON(map[string]any{"profile_id": InPlaceSourceProfile})
	fixturePanic(err)
	fixturePanic(os.WriteFile(filepath.Join(workerRoot, "ownership.json"), ownership, 0o666))
	fixturePanic(os.WriteFile(filepath.Join(workerRoot, core.RelayStateFile), []byte("{}"), 0o666))
	fixturePanic(os.MkdirAll(filepath.Join(workerRoot, core.RelayJournalDir), 0o777))

	checkpoint := writeCheckpointGateArchiveForHarness(
		archives,
		core.LatchRelaySession,
		2,
		sourceKind,
		InPlaceSourceProfile,
		// The source has a conversation, which a same-harness move continues.
		true,
	)
	if containerRoot == nil {
		InstallInPlaceWorkerScript(workerRoot, checkpoint.EventFrontier, strings.Repeat("a", 64))
	}

	// `validate_move_checkpoint` re-reads the configuration from disk, so the
	// controller's configuration has to be the persisted one.
	config, _, err := core.ConfigUpdate(func(config *core.Config) (struct{}, error) {
		for _, profile := range []struct {
			id   string
			kind core.HarnessKind
			home string
		}{
			{InPlaceSourceProfile, sourceKind, sourceHome},
			{InPlaceDestinationProfile, destinationKind, destinationHome},
		} {
			config.Profiles[profile.id] = core.NewHarnessProfile(profile.kind, profile.home)
		}
		config.Targets[targetTemplateID] = targetTemplate
		return struct{}{}, nil
	})
	fixturePanic(err)

	session := store.CheckpointTestSession(core.LatchRelaySession)
	session.HarnessKind = sourceKind
	session.LastProfile = InPlaceSourceProfile
	session.TargetTemplateID = targetTemplateID
	session.Target = target
	session.ProjectDirectory = &projectDirectory
	session.State = core.SessionStateRunning
	session.Checkpoint = &checkpoint
	fixturePanic(store.SaveSession(&session))
	materialized := core.MaterializedSessionEmpty(core.LatchRelaySession)
	fixturePanic(store.SaveMaterializedSession(&materialized))

	state := core.NewStateState()
	state.EnvironmentOwners.Insert(core.LatchRelaySession, core.LatchRelaySession)
	state.Sessions.Insert(core.LatchRelaySession, session)
	controller := Controller{Config: config, State: state}
	backend, _, err := controller.workerPlacement(context.Background(), core.LatchRelaySession)
	fixturePanic(err)
	launch, err := controller.currentWorkerLaunchConfig(core.LatchRelaySession, &backend)
	fixturePanic(err)
	fixturePanic(launch.Write(filepath.Join(workerRoot, "launch.json")))
	ownership, err = core.SerdeJSON(map[string]any{
		"version":            3,
		"session_id":         core.LatchRelaySession,
		"profile_id":         InPlaceSourceProfile,
		"bundle_id":          "bundle",
		"target_template_id": targetTemplateID,
	})
	fixturePanic(err)
	fixturePanic(os.WriteFile(filepath.Join(workerRoot, "ownership.json"), ownership, 0o666))
	return InPlaceFixture{
		Directory:       directory,
		WorkerRoot:      workerRoot,
		Checkout:        checkout,
		SourceHome:      sourceHome,
		DestinationHome: destinationHome,
		Checkpoint:      checkpoint,
		Controller:      controller,
	}
}

// The Move stays on the source's target template, as an in-place Move does;
// Rust names `local-bare`, the template of `in_place_fixture`'s source.
func InPlaceOperation(controller *Controller, destinationProfile string) core.MoveOperation {
	source := controller.State.Sessions.GetShared(core.LatchRelaySession)
	if source == nil {
		panic(fmt.Sprintf("session %s is not in the fixture state", core.LatchRelaySession))
	}
	additionalMounts := []core.AdditionalMount{}
	selection := core.MoveSelection{
		OracleChoice:            nil,
		Subagents:               nil,
		Consent:                 core.SuspendConsent{},
		SkipKeepPaths:           []string{},
		ClearResourceAllocation: false,
		SessionID:               core.LatchRelaySession,
		ProfileID:               fixtureStr(destinationProfile),
		TargetTemplateID:        fixtureStr(source.TargetTemplateID),
		AdditionalMounts:        &additionalMounts,
		ResourceAllocation:      nil,
	}
	fingerprint, err := controller.moveConfigurationFingerprint(&selection)
	fixturePanic(err)
	return core.MoveOperation{
		AcceptedOrigins:              nil,
		QuotaStopReason:              nil,
		QuotaCompletedCommandID:      nil,
		QuotaContinuation:            nil,
		PreparedDestination:          nil,
		AcceptedPreparation:          nil,
		AcknowledgeInterruption:      false,
		TransferRoute:                nil,
		Consent:                      core.SuspendConsent{},
		SkipKeepPaths:                []string{},
		GrantedKeys:                  []core.GrantedMoveKey{},
		GrantedEc2Rules:              []core.GrantedEc2Rule{},
		InPlaceContinuationCommandID: nil,
		InPlaceState:                 core.InPlaceMoveState{Kind: core.InPlaceMoveStateUnfenced},
		DeferredEnvironmentChanges:   []string{},
		SourceSnapshot:               nil,
		InPlace:                      true,
		SourceCheckpointOnly:         false,
		OperationID:                  "move-in-place",
		ConfigurationFingerprint:     fingerprint,
		Selection:                    selection,
		SourceProfileID:              source.LastProfile,
		SourceTargetTemplateID:       source.TargetTemplateID,
		SourceTarget:                 source.Target,
		SourceNativeSessionID:        fixtureStrCopy(source.NativeSessionID),
		InheritedResourceAllocation:  nil,
		InheritedAdditionalMounts:    []core.AdditionalMount{},
		SourceAdditionalMounts:       []core.AdditionalMount{},
		SourceResourceAllocation:     nil,
		DestinationTarget:            nil,
		DestinationNativeSessionID:   nil,
		DestinationStoreID:           nil,
		Checkpoint:                   nil,
		RecoverySession:              nil,
		Queue:                        core.ResumeQueueDispositionDiscard,
		Phase:                        core.MovePhaseCapturing,
		QueueAdmissionStarted:        false,
		QueueAdmissionFinished:       false,
		CancellationRequested:        false,
		CreatedAt:                    "2026-09-17T12:00:00Z",
		UpdatedAt:                    "2026-09-17T12:00:00Z",
		Error:                        nil,
	}
}

// A session manager serving the source relay. One of these is one daemon
// lifetime, so a test models a restart by shutting one down and starting the
// next against the same journal.
//
// Changed from the generated declaration: Go's session manager runs under a
// context, and the channels are returned by pointer as `SpawnSessionManager`
// returns them.
// Rust: #[cfg(unix)]
func StartSourceRelayManager(ctx context.Context, sourceRelay string) *sessionruntime.SessionManagerChannels {
	channels, err := sessionruntime.SpawnSessionManager(ctx)
	fixturePanic(err)
	fixturePanic(channels.Targets.Send([]sessiontypes.RelaySessionTarget{
		LatchRelayTarget(sourceRelay, nil, ReleaseSupportSupported, false),
	}))
	return channels
}

// The path of the checked-in fake command dispatcher, which these tests hand
// the controller as the worker binary to install.
// Rust: #[cfg(unix)]
func FakeWorkerDispatcher() string {
	return core.FakeWorkerDispatcher()
}

// FinishMoveResultInTest settles a Move with the test lifecycle's worker permit.
func FinishMoveResultInTest(ctx context.Context, c *Controller, operation *core.MoveOperation, result async.Result[struct{}], executor core.CommandExecutor) (MoveResult, error) {
	return c.finishMoveResult(ctx, operation, result, executor)
}
