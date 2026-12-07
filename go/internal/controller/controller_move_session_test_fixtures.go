// Port of mj-controller/src/controller/move_session/test_fixtures.rs.

// Fixtures shared by the move tests here and in mj-daemon, which reaches
// them through the `test-support` feature.

package controller

import (
	"context"
	"io"
	"sync/atomic"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
)

const MoveQueueSessionID = "0123456789abcdef0123456789abcdef"

func IsolatedTestChild(testName string, marker string) bool {
	panic("unported: mj-controller/src/controller/move_session/test_fixtures.rs isolated_test_child")
}

// Rust: #[cfg(unix)]
func ShellLiteral(path string) string {
	panic("unported: mj-controller/src/controller/move_session/test_fixtures.rs shell_literal")
}

// A fixture owns every pipeline launched by its reconnect command. Register
// atomically before spawning the pipeline; shutdown closes registration first.
// Rust: #[cfg(unix)]
type TestProxyGroupGuard struct {
	directory string
}

// Rust: `TestProxyGroupGuard::new`.
func NewTestProxyGroupGuard(root string) TestProxyGroupGuard {
	panic("unported: mj-controller/src/controller/move_session/test_fixtures.rs TestProxyGroupGuard::new")
}

func (t *TestProxyGroupGuard) RegistrationScript() string {
	panic("unported: mj-controller/src/controller/move_session/test_fixtures.rs TestProxyGroupGuard::registration_script")
}

func (t *TestProxyGroupGuard) RegisteredGroup() int32 {
	panic("unported: mj-controller/src/controller/move_session/test_fixtures.rs TestProxyGroupGuard::registered_group")
}

// Rust: `TestProxyGroupGuard::group_exists`.
func TestProxyGroupGuardGroupExists(group int32) (bool, error) {
	panic("unported: mj-controller/src/controller/move_session/test_fixtures.rs TestProxyGroupGuard::group_exists")
}

// Rust: `Drop::drop`.
func (t *TestProxyGroupGuard) Drop() {
	panic("unported: mj-controller/src/controller/move_session/test_fixtures.rs TestProxyGroupGuard::drop")
}

func SourceRecoveryOperation(session *core.SessionRecord) core.MoveOperation {
	panic("unported: mj-controller/src/controller/move_session/test_fixtures.rs source_recovery_operation")
}

// A `CommandExecutor` that really runs what it is given and remembers the
// purpose of every command. An in-place move is judged by what it did *not*
// run, so the commands have to be real and the record complete.
// Rust: #[cfg(unix)]
type RecordingProcessExecutor struct {
	// The worker's checkpoint restore and export, run in this process.
	Worker        WorkerCheckpoint
	PurposesField Mutex[[]string]
	// Every command line, so a test can prove which paths were never named.
	CommandLinesField  Mutex[[]string]
	NoticesField       Mutex[[]string]
	MoveStopCallsField atomic.Uint64
	// Purpose substring whose command fails instead of running.
	FailPurpose  *string
	TestLiveness *string
	Cancelled    atomic.Bool
	DrainWait    *Notify
	HandoffGate  *core.Gate
	HandoffWork  Mutex[*core.UpgradeWork]
	Shutdown     atomic.Bool
	// Resumable work under this label cannot reacquire admission, as when a
	// daemon handoff has closed it.
	RefuseResume *string
}

// The worker's checkpoint operations, which mj-controller cannot name outside
// its own tests: each test binary passes mj-worker's.
// Rust: #[cfg(unix)]
type WorkerCheckpoint struct {
	Restore func(string) error
	// Export from the spec on the reader and return the checkpoint as JSON.
	Export func(*io.Reader) ([]byte, error)
}

// Rust: `RecordingProcessExecutor::new`.
func NewRecordingProcessExecutor(worker WorkerCheckpoint) RecordingProcessExecutor {
	panic("unported: mj-controller/src/controller/move_session/test_fixtures.rs RecordingProcessExecutor::new")
}

func (r *RecordingProcessExecutor) Purposes() []string {
	panic("unported: mj-controller/src/controller/move_session/test_fixtures.rs RecordingProcessExecutor::purposes")
}

func (r *RecordingProcessExecutor) Notices() []string {
	panic("unported: mj-controller/src/controller/move_session/test_fixtures.rs RecordingProcessExecutor::notices")
}

func (r *RecordingProcessExecutor) CommandLines() []string {
	panic("unported: mj-controller/src/controller/move_session/test_fixtures.rs RecordingProcessExecutor::command_lines")
}

func (r *RecordingProcessExecutor) MoveStopCalls() int {
	panic("unported: mj-controller/src/controller/move_session/test_fixtures.rs RecordingProcessExecutor::move_stop_calls")
}

func (r *RecordingProcessExecutor) Record(command *core.CommandSpec) {
	panic("unported: mj-controller/src/controller/move_session/test_fixtures.rs RecordingProcessExecutor::record")
}

// Rust: `CommandExecutor::begin_resumable_work`.
func (r *RecordingProcessExecutor) BeginResumableWork() error {
	panic("unported: mj-controller/src/controller/move_session/test_fixtures.rs RecordingProcessExecutor::begin_resumable_work")
}

// Rust: `CommandExecutor::end_resumable_work`.
func (r *RecordingProcessExecutor) EndResumableWork(label string) error {
	panic("unported: mj-controller/src/controller/move_session/test_fixtures.rs RecordingProcessExecutor::end_resumable_work")
}

// Rust: `CommandExecutor::shutdown_interrupted`.
func (r *RecordingProcessExecutor) ShutdownInterrupted() bool {
	panic("unported: mj-controller/src/controller/move_session/test_fixtures.rs RecordingProcessExecutor::shutdown_interrupted")
}

// Rust: `CommandExecutor::pause_deadline`.
func (r *RecordingProcessExecutor) PauseDeadline() core.DeadlinePause {
	panic("unported: mj-controller/src/controller/move_session/test_fixtures.rs RecordingProcessExecutor::pause_deadline")
}

// Rust: `CommandExecutor::cancellation_requested`.
func (r *RecordingProcessExecutor) CancellationRequested() bool {
	panic("unported: mj-controller/src/controller/move_session/test_fixtures.rs RecordingProcessExecutor::cancellation_requested")
}

// Rust: `CommandExecutor::cancellation_requested_without_deadline`.
func (r *RecordingProcessExecutor) CancellationRequestedWithoutDeadline() bool {
	panic("unported: mj-controller/src/controller/move_session/test_fixtures.rs RecordingProcessExecutor::cancellation_requested_without_deadline")
}

// Rust: `CommandExecutor::execute_without_deadline`.
func (r *RecordingProcessExecutor) ExecuteWithoutDeadline(command *core.CommandSpec) (core.CommandOutput, error) {
	panic("unported: mj-controller/src/controller/move_session/test_fixtures.rs RecordingProcessExecutor::execute_without_deadline")
}

// Rust: `CommandExecutor::execute_with_stdin_without_deadline`.
func (r *RecordingProcessExecutor) ExecuteWithStdinWithoutDeadline(command *core.CommandSpec, input *io.Reader) (core.CommandOutput, error) {
	panic("unported: mj-controller/src/controller/move_session/test_fixtures.rs RecordingProcessExecutor::execute_with_stdin_without_deadline")
}

// Rust: `CommandExecutor::execute`.
func (r *RecordingProcessExecutor) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	panic("unported: mj-controller/src/controller/move_session/test_fixtures.rs RecordingProcessExecutor::execute")
}

// Rust: `CommandExecutor::execute_with_stdin`.
func (r *RecordingProcessExecutor) ExecuteWithStdin(command *core.CommandSpec, input *io.Reader) (core.CommandOutput, error) {
	panic("unported: mj-controller/src/controller/move_session/test_fixtures.rs RecordingProcessExecutor::execute_with_stdin")
}

// Rust: `CommandExecutor::notify_notice`.
func (r *RecordingProcessExecutor) NotifyNotice(notice string) {
	panic("unported: mj-controller/src/controller/move_session/test_fixtures.rs RecordingProcessExecutor::notify_notice")
}

// Rust: `CommandExecutor::stop_borrowed_workers_before_quiesce`.
func (r *RecordingProcessExecutor) StopBorrowedWorkersBeforeQuiesce(ctx context.Context) error {
	panic("unported: mj-controller/src/controller/move_session/test_fixtures.rs RecordingProcessExecutor::stop_borrowed_workers_before_quiesce")
}

// Install the stand-in worker binary for a LocalBare in-place move.
//
// The controller installs whatever `MJ_WORKER_BINARY` names as
// `<worker_root>/hel`, and the checked-in fake dispatcher reads its behaviour
// from `<worker_root>/hel.script`. The in-place reset unlinks `hel` but not
// `hel.script`, so one script serves the harness before and after the swap:
// `worker proxy` becomes the relay server the controller reconnects to, and
// `worker restore-checkpoint` leaves the relay seed a real restore would.
// Rust: #[cfg(unix)]
func InstallInPlaceWorkerScript(workerRoot string, frontier uint64, digest string) {
	panic("unported: mj-controller/src/controller/move_session/test_fixtures.rs install_in_place_worker_script")
}

// The state an in-place move starts its destination half from: the source
// sealed, its checkpoint installed, and its target still on the record. That
// is exactly what `an_in_place_move_close_seals_the_source_and_keeps_its_target`
// proves a retained close leaves behind.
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

// Rust: #[cfg(unix)]
const InPlaceSourceProfile = "claude-source"

// Rust: #[cfg(unix)]
const InPlaceDestinationProfile = "claude-destination"

// Rust: #[cfg(unix)]
func TestFixturesInPlaceFixture(destinationKind core.HarnessKind, sourceKind core.HarnessKind) InPlaceFixture {
	panic("unported: mj-controller/src/controller/move_session/test_fixtures.rs in_place_fixture")
}

// Rust: #[cfg(unix)]
func InPlaceOperation(controller *Controller, destinationProfile string) core.MoveOperation {
	panic("unported: mj-controller/src/controller/move_session/test_fixtures.rs in_place_operation")
}

// A session manager serving the source relay. One of these is one daemon
// lifetime, so a test models a restart by shutting one down and starting the
// next against the same journal.
// Rust: #[cfg(unix)]
func StartSourceRelayManager(sourceRelay string) sessionruntime.SessionManagerChannels {
	panic("unported: mj-controller/src/controller/move_session/test_fixtures.rs start_source_relay_manager")
}

// The path of the checked-in fake command dispatcher, which these tests hand
// the controller as the worker binary to install.
// Rust: #[cfg(unix)]
func FakeWorkerDispatcher() string {
	panic("unported: mj-controller/src/controller/move_session/test_fixtures.rs fake_worker_dispatcher")
}
