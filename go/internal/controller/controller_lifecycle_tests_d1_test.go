// Port of mj-controller/src/controller/lifecycle/tests.rs, lines 7218-9138 at
// Rust 1087a9799 (part D, first half): the helpers the whole part shares, the
// sub-agent close and the SSH origin-delta quiescence test. The rest of the part
// is in controller_lifecycle_tests_d2_test.go.
//
// Go-only changes:
//
//   - Every test of this part is `#[cfg(unix)]` in Rust; each skips on Windows
//     through `partDRequireUnix`.
//   - A Rust `Arc<Mutex<HashMap<..>>>` file map is a `*lifecycleDWireFiles`, and
//     `RecordedCommands` is a `Mutex[[]lifecycleDWireCommand]`; the fakes are
//     used by pointer, so a test edits `lose_stop_reply` and the like in place
//     where Rust edits its owned copy.
//   - Items Rust declares inside a test body are package-level types with the
//     test's abbreviation in their names, because Go cannot put methods on a
//     function-local type.
//   - An executor panics where Rust asserts or unwraps, as the other ports of
//     this package do.

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// lifecycleDRunChild runs the calling test alone in an exact child with its
// own store and `marker` set (Rust: `IsolatedTest::new(test_name(module_path!(),
// NAME)).env(CHILD, "1")...isolated_store(directory.path()).run()`), and
// reports whether this is that child. `configure` adds the test's own
// variables; `directory` is the child's store root.
func lifecycleDRunChild(t *testing.T, marker string, directory string, configure func(test *targets.IsolatedTest)) bool {
	t.Helper()
	if _, ok := os.LookupEnv(marker); ok {
		return true
	}
	test := targets.NewIsolatedTest(targets.TestName(lifecycleTestsModule, t.Name())).Env(marker, "1")
	if configure != nil {
		configure(test)
	}
	runIsolatedChild(t, test.IsolatedStore(directory))
	return false
}

// lifecycleDSerdeJSON is `serde_json::to_vec(..).unwrap()`.
func lifecycleDSerdeJSON(value any) []byte {
	encoded, err := core.SerdeJSON(value)
	if err != nil {
		panic(fmt.Sprintf("called `Result::unwrap()` on an `Err` value: %v", err))
	}
	return encoded
}

// lifecycleDDebugStrings is the `{:?}` of a `Vec<String>`.
func lifecycleDDebugStrings(values []string) string {
	quoted := make([]string, 0, len(values))
	for _, value := range values {
		quoted = append(quoted, core.RustDebugString(value))
	}
	return "[" + strings.Join(quoted, ", ") + "]"
}

var lifecycleDEmptyOutput = func() core.CommandOutput {
	return core.CommandOutput{Status: 0, Stdout: []byte{}, Stderr: []byte{}}
}

// lifecycleDWireFiles is the target's wire directory: Rust's
// `Arc<Mutex<HashMap<String, Vec<u8>>>>`.
type lifecycleDWireFiles struct {
	files async.Mutex[map[string][]byte]
}

func newLifecycleDWireFiles(initial map[string][]byte) *lifecycleDWireFiles {
	wire := &lifecycleDWireFiles{}
	wire.files.With(func(files *map[string][]byte) {
		*files = map[string][]byte{}
		for name, bytes := range initial {
			(*files)[name] = slices.Clone(bytes)
		}
	})
	return wire
}

// get is `files.get(name).cloned()`.
func (w *lifecycleDWireFiles) get(name string) (bytes []byte, ok bool) {
	w.files.With(func(files *map[string][]byte) {
		if found, present := (*files)[name]; present {
			bytes, ok = slices.Clone(found), true
		}
	})
	return bytes, ok
}

func (w *lifecycleDWireFiles) put(name string, bytes []byte) {
	w.files.With(func(files *map[string][]byte) { (*files)[name] = slices.Clone(bytes) })
}

func (w *lifecycleDWireFiles) remove(name string) {
	w.files.With(func(files *map[string][]byte) { delete(*files, name) })
}

func (w *lifecycleDWireFiles) has(name string) bool {
	_, ok := w.get(name)
	return ok
}

// snapshot is `files.lock().unwrap().clone()`.
func (w *lifecycleDWireFiles) snapshot() map[string][]byte {
	copied := map[string][]byte{}
	w.files.With(func(files *map[string][]byte) {
		for name, bytes := range *files {
			copied[name] = slices.Clone(bytes)
		}
	})
	return copied
}

// lifecycleDServeWireFile answers a wire read or write the way the fakes'
// `for name in [..] { if joined.contains(name) { .. } }` loop does: a command
// carrying sensitive stdin writes the file, any other reads it, and a missing
// file reads as status 44. It reports false when the command names none of
// `names`.
func lifecycleDServeWireFile(files *lifecycleDWireFiles, command *core.CommandSpec, joined string, names []string) (core.CommandOutput, bool) {
	for _, name := range names {
		if !strings.Contains(joined, name) {
			continue
		}
		if stdin, ok := command.SensitiveStdin(); ok {
			files.put(name, stdin)
			return lifecycleDEmptyOutput(), true
		}
		if bytes, ok := files.get(name); ok {
			return core.CommandOutput{Status: 0, Stdout: bytes, Stderr: []byte{}}, true
		}
		return core.CommandOutput{Status: 44, Stdout: []byte{}, Stderr: []byte{}}, true
	}
	return core.CommandOutput{}, false
}

// lifecycleDAliveAnswer is the `alive\n` or `dead\n` a liveness probe prints.
func lifecycleDAliveAnswer(alive bool) core.CommandOutput {
	stdout := []byte("dead\n")
	if alive {
		stdout = []byte("alive\n")
	}
	return core.CommandOutput{Status: 0, Stdout: stdout, Stderr: []byte{}}
}

// lifecycleDWireCommand is one recorded command: Rust's `(program, args)`.
type lifecycleDWireCommand struct {
	program string
	args    []string
}

// lifecycleDQuiesceArgument is the first word after `'--flag' ` in the last
// argument of a quiesce command, or `fallback`, as the Rust fake parses it with
// `s.split("'--flag' ").nth(1)` and `split_whitespace().next()`.
func lifecycleDQuiesceArgument(command *core.CommandSpec, flag string, fallback string) string {
	if len(command.Args) == 0 {
		return fallback
	}
	parts := strings.Split(command.Args[len(command.Args)-1], "'"+flag+"' ")
	if len(parts) < 2 {
		return fallback
	}
	words := strings.Fields(parts[1])
	if len(words) == 0 {
		return fallback
	}
	return strings.Trim(words[0], "'")
}

func lifecycleDSSHBareTemplate(host string, user string) core.TargetTemplateSshBare {
	return core.TargetTemplateSshBare{
		SSH:             core.SshConnection{Host: host, User: &user, IdentityFile: nil, ExtraArgs: []string{}},
		Permissions:     core.PermissionModeYolo,
		WorkspacePrefix: ".local/share/hel/workspaces",
	}
}

func lifecycleDPodmanTemplate() core.TargetTemplateLocalPodman {
	return core.TargetTemplateLocalPodman{
		ContainerTemplate: core.ContainerTemplate{
			Gpus:             nil,
			ShmSize:          nil,
			MemoryHardLimit:  nil,
			BuildCache:       nil,
			Image:            "session-base:latest",
			PullPolicy:       core.ImagePullPolicyAuto,
			Platform:         nil,
			CPUs:             nil,
			Memory:           nil,
			Environment:      core.NewEnvironment(),
			WorkspaceStorage: core.PodmanWorkspaceStoragePodmanVolume{},
		},
	}
}

// lifecycleDSSHClone is the managed clone the SSH tests' sessions own.
func lifecycleDSSHClone(source string, root string, branch string, destination string) *core.ManagedWorktree {
	return &core.ManagedWorktree{
		Kind:                   core.ManagedCheckoutKindClone,
		SourceProjectDirectory: source,
		SourceRepository:       source,
		WorktreeRoot:           root,
		Branch:                 branch,
		Target:                 core.ManagedWorktreeTargetSsh{Destination: destination, SSHArgs: []string{}},
		BaseCommit:             nil,
	}
}

// lifecycleDController is `Controller { config, state: State { environment_owners,
// sessions, ..State::default() } }` for the given sessions, each owning its own
// environment.
func lifecycleDController(config core.Config, sessions ...core.SessionRecord) Controller {
	state := core.NewStateState()
	for _, session := range sessions {
		state.EnvironmentOwners.Insert(session.ID, session.ID)
		state.Sessions.Insert(session.ID, session)
	}
	return Controller{Config: config, State: state}
}

func TestLegacyClosingAndDestroyingSubagentRoutesThroughArchiveFreeCompletion(t *testing.T) {
	skipLocalBareOnWindows(t)
	const child = "MJ_TEST_LEGACY_SUBAGENT_CLOSE"
	if !lifecycleDRunChild(t, child, t.TempDir(), func(test *targets.IsolatedTest) {
		test.Env("MJ_INSTANCE", "legacy-subagent-close")
	}) {
		return
	}
	installIsolatedWriter(t)
	for _, state := range []core.SessionState{core.SessionStateClosing, core.SessionStateDestroying} {
		temp := t.TempDir()
		sessionID := "legacy-destroying-subagent"
		if state == core.SessionStateClosing {
			sessionID = "legacy-closing-subagent"
		}
		workerRoot := filepath.Join(temp, "workers", sessionID)
		controller := failedSubagentController(workerRoot, sessionID)
		controller.State.Sessions.IndexMut(sessionID).State = state
		controller.State.Sessions.IndexMut(sessionID).Checkpoint = nil
		relation := failedSubagentRelation(sessionID)
		relation.RequestKey = "close-" + sessionID
		parent := store.CheckpointTestSession(relation.ParentSessionID)
		parent.TargetTemplateID = "local"
		requireNoError(t, store.SaveSession(&parent))
		requireNoError(t, store.SaveSubagentSession(controller.State.Sessions.Index(sessionID), &relation))
		PersistControllerFixture(&controller)

		admission := store.SessionAdmission(sessionID)
		requireNoError(t, controller.SuspendSessionControlled(t.Context(), &admission, sessionID, core.ProcessExecutor{}))
		if got := controller.State.Sessions.Index(sessionID).State; got != core.SessionStateStopped {
			t.Fatalf("session %s in %q ended %q, want %q", sessionID, state, got, core.SessionStateStopped)
		}
	}
}

// sshBareTargetWireFake is Rust's `TargetWireFake` of
// `ssh_bare_origin_delta_quiescence_routes_all_wire_and_process_ops_through_target_locator`:
// an SSH target whose wire directory and worker the test owns.
type sshBareTargetWireFake struct {
	core.CommandExecutorDefaults
	files       *lifecycleDWireFiles
	commands    async.Mutex[[]lifecycleDWireCommand]
	workerAlive atomic.Bool
	// What the stop's records read as once the worker has accepted it.
	loseStopReply         bool
	failedStopObservation *string
}

func newSSHBareTargetWireFake() *sshBareTargetWireFake {
	return &sshBareTargetWireFake{files: newLifecycleDWireFiles(nil)}
}

func (f *sshBareTargetWireFake) recordedCommands() []lifecycleDWireCommand {
	var commands []lifecycleDWireCommand
	f.commands.With(func(recorded *[]lifecycleDWireCommand) { commands = slices.Clone(*recorded) })
	return commands
}

func (f *sshBareTargetWireFake) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	return f.ExecuteWithoutDeadline(command)
}

func (f *sshBareTargetWireFake) ExecuteCleanup(command *core.CommandSpec) (core.CommandOutput, error) {
	return f.Execute(command)
}

func (f *sshBareTargetWireFake) ExecuteCleanupWithTimeout(command *core.CommandSpec, _ time.Duration) (core.CommandOutput, error) {
	return f.ExecuteCleanup(command)
}

func (f *sshBareTargetWireFake) ExecuteWithStdinWithoutDeadline(command *core.CommandSpec, _ io.Reader) (core.CommandOutput, error) {
	return f.ExecuteWithoutDeadline(command)
}

func (f *sshBareTargetWireFake) CancellationRequestedWithoutDeadline() bool { return false }

func (f *sshBareTargetWireFake) PauseDeadline() *core.DeadlinePause { return core.DeadlinePauseNone() }

func (f *sshBareTargetWireFake) ExecuteWithoutDeadline(command *core.CommandSpec) (core.CommandOutput, error) {
	f.commands.With(func(recorded *[]lifecycleDWireCommand) {
		*recorded = append(*recorded, lifecycleDWireCommand{program: command.Program, args: slices.Clone(command.Args)})
	})
	joined := strings.Join(command.Args, " ")
	if command.Purpose == "inspect worker launch state" {
		if f.files.has(core.WorkerLaunchStateFile) {
			return core.CommandOutput{}, nil
		}
		return core.CommandOutput{Status: 1, Stdout: []byte("absent\n")}, nil
	}
	if command.Purpose == "read worker launch state" {
		data, found := f.files.get(core.WorkerLaunchStateFile)
		if !found {
			data = []byte(`{"revision":0}`)
		}
		return core.CommandOutput{Stdout: data}, nil
	}
	if f.failedStopObservation != nil && *f.failedStopObservation == command.Purpose &&
		(!f.loseStopReply || f.files.has(core.WorkerSuspendRequest)) {
		return core.CommandOutput{}, fmt.Errorf("SSH failed during %s", command.Purpose)
	}
	if answer, ok := batchedSuspendProbeAnswer(
		command,
		f.files.get,
		f.workerAlive.Load,
		"https://example.com/repo.git",
	); ok {
		return answer, nil
	}
	if strings.Contains(joined, "identity-alive") || command.Purpose == "probe Mjolnir worker daemon liveness" {
		return lifecycleDAliveAnswer(f.workerAlive.Load()), nil
	}
	if command.Purpose == "stop Mjolnir worker daemon" {
		f.workerAlive.Store(false)
		return lifecycleDEmptyOutput(), nil
	}
	if strings.Contains(joined, "quiesce") {
		// Extract --operation and --checkout and record request + receipt, then mark dead.
		operation := lifecycleDQuiesceArgument(command, "--operation", "op")
		checkout := lifecycleDQuiesceArgument(command, "--checkout", "/remote/clone")
		f.files.put(core.WorkerSuspendRequest, lifecycleDSerdeJSON(core.SuspendRequest{
			Operation:     operation,
			Worker:        core.WorkerIdentity{Pid: 4242, Start: 99},
			Checkout:      checkout,
			ChildSessions: []string{},
		}))
		if f.loseStopReply {
			return core.CommandOutput{}, errors.New("SSH lost the worker's stop reply")
		}
		f.files.put(core.WorkerSuspendReceipt, lifecycleDSerdeJSON(core.SuspendReceipt{Operation: operation, Error: nil}))
		f.workerAlive.Store(false)
		return lifecycleDEmptyOutput(), nil
	}
	if strings.Contains(joined, "'rm'") && strings.Contains(joined, "'-f'") {
		for _, name := range []string{
			core.WorkerSuspendAccepted,
			core.WorkerSuspendRequest,
			core.WorkerSuspendReceipt,
			core.WorkerSuspendProgress,
			core.WorkerSuspendRestart,
		} {
			if strings.Contains(joined, name) {
				f.files.remove(name)
			}
		}
		return lifecycleDEmptyOutput(), nil
	}
	// Wire read/write via sh -c
	if answer, ok := lifecycleDServeWireFile(f.files, command, joined, []string{
		core.WorkerSuspendAccepted,
		core.WorkerSuspendCapability,
		core.WorkerSuspendRequest,
		core.WorkerSuspendReceipt,
		core.WorkerSuspendProgress,
		core.WorkerSuspendRestart,
		"launch.json",
	}); ok {
		return answer, nil
	}
	return core.CommandOutput{}, fmt.Errorf("unexpected command: %s %s", command.Program, lifecycleDDebugStrings(command.Args))
}

func TestSshBareOriginDeltaQuiescenceRoutesAllWireAndProcessOpsThroughTargetLocator(t *testing.T) {
	const readRequest = "read suspend record suspend-request.json"
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	ctx := t.Context()

	sessionID := "0123456789abcdef0123456789abcde1"
	source := "/remote/repo"
	checkout := core.Join(source, ".mj/clones/"+sessionID)
	session := store.CheckpointTestSession(sessionID)
	session.TargetTemplateID = "ssh-bare"
	session.Target = core.TargetLocatorSshBare{Host: "remote.example", Workspace: checkout, WorkerID: &sessionID}
	session.ProjectDirectory = &checkout
	session.ManagedWorktree = lifecycleDSSHClone(source, checkout, "mj/ssh-origin-delta", "user@remote.example")
	config := core.DefaultConfig()
	config.Targets["ssh-bare"] = lifecycleDSSHBareTemplate("remote.example", "user")
	controller := lifecycleDController(config, session)

	fake := newSSHBareTargetWireFake()
	fake.workerAlive.Store(true)
	fake.files.put(core.WorkerSuspendCapability, lifecycleDSerdeJSON(core.WorkerIdentity{Pid: 4242, Start: 99}))

	policy, err := controller.explicitSuspendExportPolicyWithExecutor(sessionID, fake)
	requireNoError(t, err)
	if policy != checkpointExportPolicyOriginDelta {
		t.Fatalf("export policy = %v, want OriginDelta", policy)
	}

	load := func() (originDeltaSuspend, error) { return originDeltaSuspendLoad(&controller, sessionID, fake) }
	attempt, err := load()
	requireNoError(t, err)
	if attempt.accepted() {
		t.Fatal("a fresh attempt is accepted")
	}
	capable, err := attempt.workerCapable(fake)
	requireNoError(t, err)
	if !capable {
		t.Fatal("the worker is not capable")
	}

	requireNoError(t, attempt.accept(fake, false, false))
	if !attempt.accepted() {
		t.Fatal("the attempt is not accepted")
	}
	requireNoError(t, attempt.requestStop(fake))
	if !attempt.requestRecorded() {
		t.Fatal("the stop request was not recorded")
	}

	requireNoError(t, attempt.waitForStop(ctx, fake))
	receipt, present, err := attempt.receipt(fake)
	requireNoError(t, err)
	if !present || receipt.Error != nil {
		t.Fatalf("receipt = %+v, present = %v; want a receipt without an error", receipt, present)
	}

	// The original stop recorded borrowers before their live bindings vanished.
	// Its scope must feed the replacement launch, even after a daemon reload.
	var persisted core.SuspendRequest
	recordedRequest, ok := fake.files.get(core.WorkerSuspendRequest)
	if !ok {
		t.Fatal("the stop request file is missing")
	}
	requireNoError(t, json.Unmarshal(recordedRequest, &persisted))
	originalOperation := persisted.Operation
	storeRequest := func(request *core.SuspendRequest) {
		fake.files.put(core.WorkerSuspendRequest, lifecycleDSerdeJSON(*request))
	}
	fake.files.put(core.WorkerSuspendAccepted, lifecycleDSerdeJSON(originalOperation))
	persisted.ChildSessions = []string{"stopped-borrower"}
	storeRequest(&persisted)
	reloaded, err := load()
	requireNoError(t, err)
	if scope := reloaded.captureScope(); !slices.Equal(scope.ChildSessions, persisted.ChildSessions) {
		t.Fatalf("child sessions = %v, want %v", scope.ChildSessions, persisted.ChildSessions)
	}
	if scope := reloaded.captureScope(); scope.Checkout != checkout {
		t.Fatalf("checkout = %q, want %q", scope.Checkout, checkout)
	}
	if scope := reloaded.captureScope(); scope.Operation != originalOperation {
		t.Fatalf("operation = %q, want %q", scope.Operation, originalOperation)
	}

	fake.files.remove(core.WorkerSuspendRequest)
	reloaded, err = load()
	requireNoError(t, err)
	if reloaded.requestRecorded() {
		t.Fatal("a removed request reads as recorded")
	}
	persisted.Operation = "older-suspend"
	storeRequest(&persisted)
	reloaded, err = load()
	requireNoError(t, err)
	if reloaded.requestRecorded() {
		t.Fatal("an older operation's request reads as recorded")
	}
	fake.files.remove(core.WorkerSuspendReceipt)
	reloaded, err = load()
	requireNoError(t, err)
	if reloaded.requestRecorded() {
		t.Fatal("a request without its receipt reads as recorded")
	}
	if scope := reloaded.captureScope(); len(scope.ChildSessions) != 0 {
		t.Fatalf("child sessions = %v, want none", scope.ChildSessions)
	}

	persisted.Operation = originalOperation
	persisted.Checkout = filepath.Join(checkout, "wrong")
	storeRequest(&persisted)
	_, err = load()
	requireErrorContains(t, err, "different checkout")

	scope := attempt.captureScope()
	scope.ChildSessions = []string{"retained-child", "other-child"}
	persisted.Operation = originalOperation
	persisted.Checkout = checkout
	persisted.ChildSessions = []string{"other-child", "retained-child"}
	storeRequest(&persisted)
	fake.files.put(core.WorkerSuspendAccepted, lifecycleDSerdeJSON(scope))
	reloaded, err = load()
	requireNoError(t, err)
	if !reloaded.requestRecorded() {
		t.Fatal("the scoped request does not read as recorded")
	}
	if got := reloaded.captureScope(); !slices.Equal(got.ChildSessions, scope.ChildSessions) {
		t.Fatalf("child sessions = %v, want %v", got.ChildSessions, scope.ChildSessions)
	}
	// Same-operation scope disagreements fail closed for both scoped and legacy acceptances.
	persisted.ChildSessions = persisted.ChildSessions[:len(persisted.ChildSessions)-1]
	storeRequest(&persisted)
	_, err = load()
	requireErrorContains(t, err, "different child sessions")
	persisted.Checkout = filepath.Join(checkout, "wrong")
	storeRequest(&persisted)
	_, err = load()
	requireErrorContains(t, err, "request belongs to a different checkout")
	fake.files.remove(core.WorkerSuspendRequest)
	fake.files.put(core.WorkerSuspendAccepted, lifecycleDSerdeJSON(scope))
	reloaded, err = load()
	requireNoError(t, err)
	if reloaded.requestRecorded() {
		t.Fatal("an accepted scope without a request reads as recorded")
	}
	if got := reloaded.captureScope(); !slices.Equal(got.ChildSessions, scope.ChildSessions) {
		t.Fatalf("child sessions = %v, want %v", got.ChildSessions, scope.ChildSessions)
	}
	scope.Checkout = filepath.Join(checkout, "wrong")
	fake.files.put(core.WorkerSuspendAccepted, lifecycleDSerdeJSON(scope))
	_, err = load()
	requireErrorContains(t, err, "different checkout")

	fake.files.put(core.WorkerSuspendAccepted, lifecycleDSerdeJSON(attempt.captureScope()))
	fake.files.put(core.WorkerSuspendRestart, lifecycleDSerdeJSON(core.SuspendReceipt{Operation: "other", Error: ctlStr("stale")}))
	attempt, err = load()
	requireNoError(t, err)
	before := len(fake.recordedCommands())
	requireNoError(t, attempt.recordRestart(errors.New("cancelled"), fake))
	requireNoError(t, attempt.recordRestart(errors.New("retry"), fake))
	if n := len(fake.recordedCommands()) - before; n != 1 {
		t.Fatalf("rollback issued %d commands, want just the first write", n)
	}
	attempt, err = load()
	requireNoError(t, err)
	requireNoError(t, attempt.recordRestart(errors.New("takeover"), fake))
	attempt, err = load()
	requireNoError(t, err)
	if attempt.restart == nil || *attempt.restart != "cancelled" {
		t.Fatal("lost restart reason")
	}
	requireNoError(t, attempt.clearAfterRestart(fake))

	// Every single command must have been dispatched via `ssh`, never host-local.
	commands := fake.recordedCommands()
	if len(commands) == 0 {
		t.Fatal("no command ran")
	}
	for _, command := range commands {
		if command.program != "ssh" {
			t.Fatalf("expected all commands via ssh, got: %v", commands)
		}
	}
	// CAPABILITY file must be preserved while the 5 suspend wire files are removed.
	if !fake.files.has(core.WorkerSuspendCapability) {
		t.Fatal("the capability file was removed")
	}
	for _, name := range []string{core.WorkerSuspendAccepted, core.WorkerSuspendRequest, core.WorkerSuspendReceipt, core.WorkerSuspendRestart} {
		if fake.files.has(name) {
			t.Fatalf("%s survived the clear", name)
		}
	}

	// Simulate a handoff after borrower teardown and before the dead
	// original worker could write REQUEST. A stopped borrower can still
	// have detached writers in the parent's checkout.
	PersistControllerFixture(&controller)
	borrowerID := "bound-stopped-borrower"
	borrower := store.CheckpointTestSession(borrowerID)
	borrower.TargetTemplateID = "ssh-bare"
	borrower.ProjectDirectory = &checkout
	borrower.Target = core.TargetLocatorSshBare{Host: "remote.example", Workspace: checkout, WorkerID: &borrowerID}
	relation := failedSubagentRelation(borrowerID)
	relation.ParentSessionID = sessionID
	requireNoError(t, store.SaveSubagentSession(&borrower, &relation))
	borrower.State = core.SessionStateStopped
	borrower.Target = nil
	requireNoError(t, store.SaveLifecycleSession(&borrower))

	parent := controller.State.Sessions.IndexMut(sessionID)
	parent.State = core.SessionStateClosing
	requireNoError(t, store.SaveLifecycleSession(parent))
	loaded, err := store.LoadState()
	requireNoError(t, err)
	controller = Controller{Config: controller.Config, State: loaded}
	if got := controller.State.Sessions.Index(borrowerID).State; got != core.SessionStateStopped {
		t.Fatalf("borrower state = %q, want Stopped", got)
	}
	if borrowers := controller.State.ActiveBorrowers(sessionID); len(borrowers) != 0 {
		t.Fatalf("active borrowers = %v, want none", borrowers)
	}

	// Exercise the host stop command over SSH. Idle-only stops use the
	// checked relay request instead.
	consent := core.SuspendConsent{Interrupt: true, DiscardUntracked: true}
	closing := controller.State.Sessions.Index(sessionID)
	requireNoError(t, store.SaveSuspensionIntent(closing, nil, &consent))
	target := closing.Target
	operation := "origin-delta-suspend-interrupted-wait"
	request := core.SuspendRequest{
		Operation:     operation,
		Worker:        core.WorkerIdentity{Pid: 4242, Start: 99},
		Checkout:      checkout,
		ChildSessions: []string{},
	}
	controller.Config.Profiles["codex"] = core.NewHarnessProfile(core.HarnessKindCodex, "/remote/profile")
	backend, _, err := controller.workerPlacement(ctx, sessionID)
	requireNoError(t, err)
	launch, err := controller.currentWorkerLaunchConfig(sessionID, &backend)
	requireNoError(t, err)
	fake.files.put(core.WorkerSuspendAccepted, lifecycleDSerdeJSON(operation))
	fake.files.put("launch.json", lifecycleDSerdeJSON(launch))
	reloaded, err = load()
	requireNoError(t, err)
	if reloaded.requestRecorded() {
		t.Fatal("a handoff before the request reads as recorded")
	}
	if _, running, err := reloaded.liveWorkerMode(fake); err != nil || running {
		t.Fatalf("live worker mode: running = %v, err = %v; want no live worker", running, err)
	}
	if got := reloaded.captureScope().ChildSessions; !slices.Equal(got, []string{borrowerID}) {
		t.Fatalf("child sessions = %v, want [%s]", got, borrowerID)
	}

	// StopSubagent can delete the operational row and binding. Teardown
	// retains the worker lease so recovery can still find detached writers.
	environment, err := store.SessionEnvironment(sessionID)
	requireNoError(t, err)
	if environment == nil {
		t.Fatal("the session has no environment")
	}
	requireNoError(t, store.DeleteSession(borrowerID))
	loaded, err = store.LoadState()
	requireNoError(t, err)
	controller.State = loaded
	if controller.State.Sessions.ContainsKey(borrowerID) {
		t.Fatal("the deleted borrower is still in the state")
	}
	borrowerEnvironment, err := store.SessionEnvironment(borrowerID)
	requireNoError(t, err)
	if borrowerEnvironment != nil {
		t.Fatalf("the deleted borrower still has an environment: %+v", borrowerEnvironment)
	}
	workers, err := store.EnvironmentWorkers(environment.ID)
	requireNoError(t, err)
	if !slices.ContainsFunc(workers, func(worker store.EnvironmentWorker) bool { return worker.SessionID == borrowerID }) {
		t.Fatalf("the environment lost the borrower's worker lease: %+v", workers)
	}
	reloaded, err = load()
	requireNoError(t, err)
	if reloaded.requestRecorded() {
		t.Fatal("a handoff before the request reads as recorded after the borrower's removal")
	}
	if got := reloaded.captureScope().ChildSessions; !slices.Equal(got, []string{borrowerID}) {
		t.Fatalf("child sessions = %v, want [%s]", got, borrowerID)
	}

	// The worker can accept a stop while SSH loses both its reply and the
	// readback. Lost observations during stop and capture also keep Closing.
	fake.workerAlive.Store(true)
	manager, err := sessionruntime.SpawnSessionManager(ctx)
	requireNoError(t, err)
	admission := store.SessionAdmission(sessionID)
	for _, step := range []struct {
		workerAlive   bool
		command       string
		loseStopReply bool
	}{
		{false, "read suspend acceptance, request and restart", false},
		{true, readRequest, true},
		{true, "wait for suspend worker exit", false},
		{false, "probe Mjolnir worker daemon liveness", false},
	} {
		command := step.command
		fake.workerAlive.Store(step.workerAlive)
		fake.loseStopReply = step.loseStopReply
		fake.failedStopObservation = &command
		beforeClose := BeforeClose(func(context.Context) error { panic("pending stop entered teardown") })
		var closeErr error
		if fake.loseStopReply {
			_, closeErr = controller.suspendSessionControlledWithManager(
				ctx,
				&admission,
				sessionID,
				fake,
				nil,
				nil,
				SourceTargetDispositionDestroy,
				&consent,
				beforeClose,
				nil,
				nil,
				SuspendSettlementSuspend,
				CheckpointRetryWithoutCheckpoint,
			)
		} else {
			_, closeErr = controller.RecoverInterruptedCloseManaged(
				ctx,
				&admission,
				sessionID,
				fake,
				&manager.Control,
				&consent,
				beforeClose,
				SuspendSettlementSuspend,
			)
		}
		if closeErr == nil {
			t.Fatalf("the close during %q succeeded", command)
		}
		var failure sessiontypes.LifecycleFailureReason
		found := errors.As(closeErr, &failure)
		if !found || failure != sessiontypes.LifecycleFailureReasonSuspendPending {
			t.Fatalf("reason = %v, found = %v, want SuspendPending: %s", failure, found, alternateErrorText(closeErr))
		}
		if !strings.Contains(alternateErrorText(closeErr), fmt.Sprintf("SSH failed during %s", command)) {
			t.Fatalf("the error does not name the failed observation %q: %s", command, alternateErrorText(closeErr))
		}
		if fake.loseStopReply && !strings.Contains(alternateErrorText(closeErr), "SSH lost the worker's stop reply") {
			t.Fatalf("the error does not name the lost reply: %s", alternateErrorText(closeErr))
		}
		if got := controller.State.Sessions.Index(sessionID).State; got != core.SessionStateClosing {
			t.Fatalf("state = %q, want Closing", got)
		}

		public := fmt.Sprintf("%s: %s Reference lifecycle-test.", core.CloseFailurePrefix, failure.String())
		_, err := controller.RecordFailedClose(sessionID, core.SessionFailureClose, l10n.Msg("%s", public), &failure)
		requireNoError(t, err)
		retained, err := store.ReadDurableSessionRecord(sessionID)
		requireNoError(t, err)
		if retained == nil {
			t.Fatal("the closing session has no durable record")
		}
		if retained.State != core.SessionStateClosing {
			t.Fatalf("retained state = %q, want Closing", retained.State)
		}
		if !reflect.DeepEqual(retained.Target, target) {
			t.Fatalf("retained target = %+v, want %+v", retained.Target, target)
		}
		if publicError, ok := retained.PublicError(); !ok || publicError != public {
			t.Fatalf("public error = %q, %v; want %q", publicError, ok, public)
		}
		closingConsent, err := store.LoadClosingConsent(sessionID)
		requireNoError(t, err)
		if closingConsent == nil || !reflect.DeepEqual(*closingConsent, consent) {
			t.Fatalf("closing consent = %+v, want %+v", closingConsent, consent)
		}
		accepted, ok := fake.files.get(core.WorkerSuspendAccepted)
		if !ok {
			t.Fatal("the accepted operation file disappeared")
		}
		var acceptedSuspend core.AcceptedSuspend
		requireNoError(t, json.Unmarshal(accepted, &acceptedSuspend))
		if acceptedSuspend.Operation() != operation {
			t.Fatalf("accepted operation = %q, want %q", acceptedSuspend.Operation(), operation)
		}
		if recorded, ok := fake.files.get(core.WorkerSuspendRequest); ok {
			if want := lifecycleDSerdeJSON(request); !slices.Equal(recorded, want) {
				t.Fatalf("recorded request = %s, want %s", recorded, want)
			}
		} else if !(command == "read suspend acceptance, request and restart" && !step.loseStopReply) {
			t.Fatalf("the recorded stop disappeared during %s", command)
		}
	}
	fake.failedStopObservation = nil

	// The stop was refused. A missing profile will make restart fail
	// before it can issue a new launch.
	clear(controller.Config.Profiles)
	refusal := "worker could not drain a checkout holder"
	fake.files.put(core.WorkerSuspendReceipt, lifecycleDSerdeJSON(core.SuspendReceipt{Operation: operation, Error: &refusal}))

	// The daemon can fail to observe a restart while a live harness
	// already owns the checkout. Only a later, confirmed exit permits cleanup.
	attempt, err = load()
	requireNoError(t, err)
	fake.workerAlive.Store(true)
	_, err = store.RunAdmitted(ctx, &admission, sessionID, func(ctx context.Context) (struct{}, error) {
		capture := &suspendCapture{manager: &manager.Control}
		defer capture.release()
		return struct{}{}, controller.restartAfterRefusedOriginDelta(ctx, &admission, sessionID, fake, capture, &attempt, closing, core.RefusalPrecondition(refusal))
	})
	cancel, reason, loadErr := store.LoadClosingRollback(sessionID)
	requireNoError(t, loadErr)
	if !fake.workerAlive.Load() || fake.files.has(core.WorkerSuspendRestart) || !cancel || !strings.Contains(reason, refusal) {
		t.Fatal("failed observation stopped the live harness or cleared the restart")
	}
	requireErrorContains(t, err, "session profile is missing")
	lifecycleCRequireDurableState(t, sessionID, core.SessionStateClosing, err.Error())
	fake.workerAlive.Store(false)
	_, closeErr := controller.RecoverInterruptedCloseManaged(
		ctx,
		&admission,
		sessionID,
		fake,
		&manager.Control,
		&consent,
		BeforeClose(func(context.Context) error { panic("refused stop entered teardown") }),
		SuspendSettlementSuspend,
	)
	if closeErr == nil {
		t.Fatal("the retried close succeeded")
	}
	requireNoError(t, manager.Shutdown.Shutdown(ctx))
	refused, ok := core.RefusalOf(closeErr)
	if !ok {
		t.Fatal(alternateErrorText(closeErr))
	}
	record := lifecycleCRequireDurableState(t, sessionID, core.SessionStateError, closeErr.Error())
	requireRepairAdvice(t, refused.Message())
	if record.LastError == nil || record.LastCheckpointError == nil ||
		!strings.Contains(*record.LastCheckpointError, refusal) || !strings.Contains(*record.LastCheckpointError, "session profile is missing") {
		t.Fatalf("lost refusal or failed restart: %s", alternateErrorText(closeErr))
	}
	requireRepairAdvice(t, *record.LastError)
	if _, ok := fake.files.get(core.WorkerSuspendRestart); ok {
		t.Fatal("failed restart left a retry record")
	}
}

func TestOriginDeltaMoveCannotReuseAttachedSuspend(t *testing.T) {
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	id := originDeltaSession
	checkout := "/remote/repo"
	session := store.CheckpointTestSession(id)
	session.TargetTemplateID = "ssh-bare"
	session.Target = core.TargetLocatorSshBare{Host: "remote.example", Workspace: checkout, WorkerID: &id}
	session.ProjectDirectory = &checkout
	session.ManagedWorktree = nil
	config := core.DefaultConfig()
	config.Profiles["codex"] = core.NewHarnessProfile(core.HarnessKindCodex, "/remote/profile")
	config.Targets["ssh-bare"] = lifecycleDSSHBareTemplate("remote.example", "user")
	controller := lifecycleDController(config, session)
	fake := newSSHBareTargetWireFake()
	load := func() originDeltaSuspend {
		attempt, err := originDeltaSuspendLoad(&controller, id, fake)
		requireNoError(t, err)
		return attempt
	}
	attempt := load()
	requireNoError(t, attempt.accept(fake, false, true))
	original := attempt.operation
	attempt = load()
	if !attempt.skipCheckoutHolders {
		t.Fatal("attached Suspend lost its policy")
	}
	_, err := loadMoveSuspend(&controller, id, fake)
	requireErrorContains(t, err, "skips checkout holders")
	requireErrorContains(t, attempt.reconcileAcceptancePolicy(fake, core.SessionStateClosing, false), "in-flight")
	fake.files.put(core.WorkerSuspendRequest, lifecycleDSerdeJSON(core.SuspendRequest{Operation: original, Checkout: checkout}))
	attempt = load()
	requireErrorContains(t, attempt.reconcileAcceptancePolicy(fake, core.SessionStateRunning, false), "in-flight")
	requireRecorded := func() {
		t.Helper()
		got := load()
		if got.operation != original || !got.accepted() || !got.requestRecorded() {
			t.Fatal("in-flight suspend records lost")
		}
	}
	requireRecorded()
	requireErrorContains(t, attempt.reconcileAcceptancePolicy(fake, core.SessionStateClosing, false), "in-flight")
	requireRecorded()
	fake.workerAlive.Store(true)
	launch, err := controller.currentWorkerLaunchConfig(id, &attempt.backend)
	requireNoError(t, err)
	launch.RunMode = core.WorkerRunModeHarness
	fake.files.put("launch.json", lifecycleDSerdeJSON(launch))
	requireErrorContains(t, attempt.reconcileAcceptancePolicy(fake, core.SessionStateParked, false), "worker is still running")
	requireRecorded()
	launch.RunMode = core.WorkerRunModeCheckpointOnly
	fake.files.put("launch.json", lifecycleDSerdeJSON(launch))
	requireErrorContains(t, attempt.reconcileAcceptancePolicy(fake, core.SessionStateParked, false), "during checkpoint capture")
	requireRecorded()
	fake.workerAlive.Store(false)
	requireNoError(t, attempt.reconcileAcceptancePolicy(fake, core.SessionStateParked, false))
	if attempt.accepted() || attempt.requestRecorded() || fake.files.has(core.WorkerSuspendAccepted) || fake.files.has(core.WorkerSuspendRequest) {
		t.Fatal("stale running suspend survived")
	}
	requireNoError(t, attempt.accept(fake, true, false))
	if parked := load(); !parked.accepted() || !parked.alreadyQuiescent() || parked.operation == original {
		t.Fatal("expected a fresh parked acceptance")
	}

	requireNoError(t, attempt.clearAfterRestart(fake))
	attempt = load()
	requireNoError(t, attempt.accept(fake, false, true))
	original = attempt.operation
	fake.workerAlive.Store(true)
	launch.RunMode = core.WorkerRunModeCheckpointOnly
	fake.files.put("launch.json", lifecycleDSerdeJSON(launch))
	requireErrorContains(t, attempt.reconcileAcceptancePolicy(fake, core.SessionStateRunning, false), "during checkpoint capture")
	if load().operation != original {
		t.Fatal("in-flight operation replaced")
	}

	fake.workerAlive.Store(false)
	requireNoError(t, attempt.reconcileAcceptancePolicy(fake, core.SessionStateRunning, false))
	if attempt.accepted() || fake.files.has(core.WorkerSuspendAccepted) {
		t.Fatal("stale acceptance survived")
	}
	requireNoError(t, attempt.accept(fake, false, false))
	strict, err := loadMoveSuspend(&controller, id, fake)
	requireNoError(t, err)
	if !strict.accepted() || strict.operation == original || strict.skipCheckoutHolders {
		t.Fatalf("Move reused attached Suspend: %+v", strict)
	}
	fake.files.put(core.WorkerSuspendAccepted, lifecycleDSerdeJSON(original))
	if load().skipCheckoutHolders {
		t.Fatal("legacy acceptance became permissive")
	}
	controller.State.Sessions.IndexMut(id).ManagedWorktree = lifecycleDSSHClone("/remote", checkout, "mj/managed", "user@remote.example")
	fake.files.put(core.WorkerSuspendAccepted, lifecycleDSerdeJSON(core.SuspendCapture{Operation: original, Checkout: checkout, SkipCheckoutHolders: true}))
	_, err = originDeltaSuspendLoad(&controller, id, fake)
	requireErrorContains(t, err, "managed checkout")
}

// Hard-won: #3443: recovery, Close, Stop and Move offered a Suspend-only retry.
func requireRepairAdvice(t *testing.T, text string) {
	t.Helper()
	if text == "" || strings.Contains(strings.ToLower(text), "suspend") || strings.Contains(text, "--history-only") {
		t.Fatalf("want repair advice without a Suspend retry, got %q", text)
	}
}
