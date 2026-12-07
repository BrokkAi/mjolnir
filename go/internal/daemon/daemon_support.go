// Port of mj-daemon/src/daemon/support.rs.

package daemon

import (
	"context"
	"io"
	"iter"
	"os"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// Publication is deliberately synchronous: I/O settles in the coordinators.
func publishBackgroundResults(state *RuntimeState, upgrades iter.Seq[WorkerUpgradeResult]) {
	panic("unported: mj-daemon/src/daemon/support.rs publish_background_results")
}

// Log one finished worker upgrade, and tell the surfaces about the one that
// changed something.
func reportWorkerUpgrade(state *RuntimeState, result *WorkerUpgradeResult) {
	panic("unported: mj-daemon/src/daemon/support.rs report_worker_upgrade")
}

type daemonStageReportingExecutor[E any] struct {
	inner       E
	state       *RuntimeState
	sessionID   string
	operationID *string
}

// Rust: `DaemonStageReportingExecutor::new`.
func newDaemonStageReportingExecutor[E any](inner E, state *RuntimeState, sessionID string) daemonStageReportingExecutor[E] {
	panic("unported: mj-daemon/src/daemon/support.rs DaemonStageReportingExecutor::new")
}

func (d *daemonStageReportingExecutor[E]) stagedStream(command *core.CommandSpec, run func(*core.CommandSpec) (core.CommandOutput, error)) (core.CommandOutput, error) {
	panic("unported: mj-daemon/src/daemon/support.rs DaemonStageReportingExecutor::staged_stream")
}

// Hold the command's lifecycle stage while `run` executes it, and log the
// outcome.
func (d *daemonStageReportingExecutor[E]) staged(command *core.CommandSpec, finished string, run func() (core.CommandOutput, error)) (core.CommandOutput, error) {
	panic("unported: mj-daemon/src/daemon/support.rs DaemonStageReportingExecutor::staged")
}

// Rust: `CommandExecutor::execute_to_file`.
func (d *daemonStageReportingExecutor[E]) ExecuteToFile(command *core.CommandSpec, output *os.File) (core.CommandOutput, error) {
	panic("unported: mj-daemon/src/daemon/support.rs DaemonStageReportingExecutor::execute_to_file")
}

// Rust: `CommandExecutor::pause_deadline`.
func (d *daemonStageReportingExecutor[E]) PauseDeadline() core.DeadlinePause {
	panic("unported: mj-daemon/src/daemon/support.rs DaemonStageReportingExecutor::pause_deadline")
}

// Rust: `CommandExecutor::cancellation_requested_without_deadline`.
func (d *daemonStageReportingExecutor[E]) CancellationRequestedWithoutDeadline() bool {
	panic("unported: mj-daemon/src/daemon/support.rs DaemonStageReportingExecutor::cancellation_requested_without_deadline")
}

// Rust: `CommandExecutor::execute_cleanup`.
func (d *daemonStageReportingExecutor[E]) ExecuteCleanup(command *core.CommandSpec) (core.CommandOutput, error) {
	panic("unported: mj-daemon/src/daemon/support.rs DaemonStageReportingExecutor::execute_cleanup")
}

// Rust: `CommandExecutor::execute_cleanup_with_timeout`.
func (d *daemonStageReportingExecutor[E]) ExecuteCleanupWithTimeout(command *core.CommandSpec, timeout time.Duration) (core.CommandOutput, error) {
	panic("unported: mj-daemon/src/daemon/support.rs DaemonStageReportingExecutor::execute_cleanup_with_timeout")
}

// Rust: `CommandExecutor::execute`.
func (d *daemonStageReportingExecutor[E]) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	panic("unported: mj-daemon/src/daemon/support.rs DaemonStageReportingExecutor::execute")
}

// Rust: `CommandExecutor::execute_with_stdin`.
func (d *daemonStageReportingExecutor[E]) ExecuteWithStdin(command *core.CommandSpec, input *io.Reader) (core.CommandOutput, error) {
	panic("unported: mj-daemon/src/daemon/support.rs DaemonStageReportingExecutor::execute_with_stdin")
}

// Rust: `CommandExecutor::execute_without_deadline`.
func (d *daemonStageReportingExecutor[E]) ExecuteWithoutDeadline(command *core.CommandSpec) (core.CommandOutput, error) {
	panic("unported: mj-daemon/src/daemon/support.rs DaemonStageReportingExecutor::execute_without_deadline")
}

// Rust: `CommandExecutor::execute_with_stdin_without_deadline`.
func (d *daemonStageReportingExecutor[E]) ExecuteWithStdinWithoutDeadline(command *core.CommandSpec, input *io.Reader) (core.CommandOutput, error) {
	panic("unported: mj-daemon/src/daemon/support.rs DaemonStageReportingExecutor::execute_with_stdin_without_deadline")
}

// Rust: `CommandExecutor::cancellation_requested`.
func (d *daemonStageReportingExecutor[E]) CancellationRequested() bool {
	panic("unported: mj-daemon/src/daemon/support.rs DaemonStageReportingExecutor::cancellation_requested")
}

// Rust: `CommandExecutor::stage_started`.
func (d *daemonStageReportingExecutor[E]) StageStarted(stage core.ProvisionStage) {
	panic("unported: mj-daemon/src/daemon/support.rs DaemonStageReportingExecutor::stage_started")
}

// Rust: `CommandExecutor::stage_finished`.
func (d *daemonStageReportingExecutor[E]) StageFinished(stage core.ProvisionStage) {
	panic("unported: mj-daemon/src/daemon/support.rs DaemonStageReportingExecutor::stage_finished")
}

// Rust: `CommandExecutor::shutdown_interrupted`.
func (d *daemonStageReportingExecutor[E]) ShutdownInterrupted() bool {
	panic("unported: mj-daemon/src/daemon/support.rs DaemonStageReportingExecutor::shutdown_interrupted")
}

// Rust: `CommandExecutor::begin_resumable_work`.
func (d *daemonStageReportingExecutor[E]) BeginResumableWork() error {
	panic("unported: mj-daemon/src/daemon/support.rs DaemonStageReportingExecutor::begin_resumable_work")
}

// Rust: `CommandExecutor::yield_admission_if_resumable`.
func (d *daemonStageReportingExecutor[E]) YieldAdmissionIfResumable() bool {
	panic("unported: mj-daemon/src/daemon/support.rs DaemonStageReportingExecutor::yield_admission_if_resumable")
}

// Rust: `CommandExecutor::end_resumable_work`.
func (d *daemonStageReportingExecutor[E]) EndResumableWork(label string) error {
	panic("unported: mj-daemon/src/daemon/support.rs DaemonStageReportingExecutor::end_resumable_work")
}

// Rust: `CommandExecutor::stop_borrowed_workers_before_quiesce`.
func (d *daemonStageReportingExecutor[E]) StopBorrowedWorkersBeforeQuiesce(ctx context.Context) error {
	panic("unported: mj-daemon/src/daemon/support.rs DaemonStageReportingExecutor::stop_borrowed_workers_before_quiesce")
}

// Rust: `CommandExecutor::reserve_move_destination`.
func (d *daemonStageReportingExecutor[E]) ReserveMoveDestination() {
	panic("unported: mj-daemon/src/daemon/support.rs DaemonStageReportingExecutor::reserve_move_destination")
}

// Rust: `CommandExecutor::notify_notice`.
func (d *daemonStageReportingExecutor[E]) NotifyNotice(notice string) {
	panic("unported: mj-daemon/src/daemon/support.rs DaemonStageReportingExecutor::notify_notice")
}

func epochSeconds() uint64 {
	panic("unported: mj-daemon/src/daemon/support.rs epoch_seconds")
}

// Rust notes: const generic N is the parameter n
func randomHex(n int) (string, error) {
	panic("unported: mj-daemon/src/daemon/support.rs random_hex")
}

func writeMetadata(path string, metadata any) error {
	panic("unported: mj-daemon/src/daemon/support.rs write_metadata")
}
