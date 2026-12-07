// Port of mj-controller/src/controller/move_session/destination.rs.

// Cleanup of a recorded EC2 destination; no provisioning or Move recovery.

package controller

import (
	"io"
	"os"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// One bounded cleanup attempt; the daemon retries durable failures with backoff.
func (c *Controller) CleanupPreparedMoveDestination(operation *core.MoveOperation, executor core.CommandExecutor) error {
	panic("unported: mj-controller/src/controller/move_session/destination.rs Controller::cleanup_prepared_move_destination")
}

func destroyPreparedEnvironment(authority *reclamation, sessionID string, destination *core.PreparedMoveDestination, executor core.CommandExecutor) error {
	panic("unported: mj-controller/src/controller/move_session/destination.rs destroy_prepared_environment")
}

type moveCleanupExecutor[E any] struct {
	value E
}

// Rust: `CommandExecutor::execute_to_file`.
func (m *moveCleanupExecutor[E]) ExecuteToFile(command *core.CommandSpec, output *os.File) (core.CommandOutput, error) {
	panic("unported: mj-controller/src/controller/move_session/destination.rs MoveCleanupExecutor::execute_to_file")
}

// Rust: `CommandExecutor::pause_deadline`.
func (m *moveCleanupExecutor[E]) PauseDeadline() core.DeadlinePause {
	panic("unported: mj-controller/src/controller/move_session/destination.rs MoveCleanupExecutor::pause_deadline")
}

// Rust: `CommandExecutor::cancellation_requested_without_deadline`.
func (m *moveCleanupExecutor[E]) CancellationRequestedWithoutDeadline() bool {
	panic("unported: mj-controller/src/controller/move_session/destination.rs MoveCleanupExecutor::cancellation_requested_without_deadline")
}

// Rust: `CommandExecutor::execute_without_deadline`.
func (m *moveCleanupExecutor[E]) ExecuteWithoutDeadline(command *core.CommandSpec) (core.CommandOutput, error) {
	panic("unported: mj-controller/src/controller/move_session/destination.rs MoveCleanupExecutor::execute_without_deadline")
}

// Rust: `CommandExecutor::execute_with_stdin_without_deadline`.
func (m *moveCleanupExecutor[E]) ExecuteWithStdinWithoutDeadline(command *core.CommandSpec, input *io.Reader) (core.CommandOutput, error) {
	panic("unported: mj-controller/src/controller/move_session/destination.rs MoveCleanupExecutor::execute_with_stdin_without_deadline")
}

// Rust: `CommandExecutor::execute`.
func (m *moveCleanupExecutor[E]) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	panic("unported: mj-controller/src/controller/move_session/destination.rs MoveCleanupExecutor::execute")
}

// Rust: `CommandExecutor::shutdown_interrupted`.
func (m *moveCleanupExecutor[E]) ShutdownInterrupted() bool {
	panic("unported: mj-controller/src/controller/move_session/destination.rs MoveCleanupExecutor::shutdown_interrupted")
}

func argument(args []string, key string) (string, error) {
	panic("unported: mj-controller/src/controller/move_session/destination.rs argument")
}

func awsAccess(runtimeArg *core.TargetRuntimeSettings) (string, string, error) {
	panic("unported: mj-controller/src/controller/move_session/destination.rs aws_access")
}

func pendingInstanceID(sessionID string, destination *core.PreparedMoveDestination, executor core.CommandExecutor) (string, error) {
	panic("unported: mj-controller/src/controller/move_session/destination.rs pending_instance_id")
}
