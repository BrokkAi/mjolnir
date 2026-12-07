// Port of mj-controller/src/controller/lifecycle/test_fixtures.rs.

// Fixtures shared by the lifecycle tests here and in mj-daemon, which reaches
// them through the `test-support` feature.

package controller

import (
	"io"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

type DeferredCleanupExecutor struct {
	Statuses Mutex[[]int32]
}

// Rust: `CommandExecutor::pause_deadline`.
func (d *DeferredCleanupExecutor) PauseDeadline() core.DeadlinePause {
	panic("unported: mj-controller/src/controller/lifecycle/test_fixtures.rs DeferredCleanupExecutor::pause_deadline")
}

// Rust: `CommandExecutor::cancellation_requested_without_deadline`.
func (d *DeferredCleanupExecutor) CancellationRequestedWithoutDeadline() bool {
	panic("unported: mj-controller/src/controller/lifecycle/test_fixtures.rs DeferredCleanupExecutor::cancellation_requested_without_deadline")
}

// Rust: `CommandExecutor::execute_without_deadline`.
func (d *DeferredCleanupExecutor) ExecuteWithoutDeadline(command *core.CommandSpec) (core.CommandOutput, error) {
	panic("unported: mj-controller/src/controller/lifecycle/test_fixtures.rs DeferredCleanupExecutor::execute_without_deadline")
}

// Rust: `CommandExecutor::execute_with_stdin_without_deadline`.
func (d *DeferredCleanupExecutor) ExecuteWithStdinWithoutDeadline(command *core.CommandSpec, input *io.Reader) (core.CommandOutput, error) {
	panic("unported: mj-controller/src/controller/lifecycle/test_fixtures.rs DeferredCleanupExecutor::execute_with_stdin_without_deadline")
}

// Rust: `CommandExecutor::execute`.
func (d *DeferredCleanupExecutor) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	panic("unported: mj-controller/src/controller/lifecycle/test_fixtures.rs DeferredCleanupExecutor::execute")
}

func StoppedPodmanCleanupController(sessionID string) Controller {
	panic("unported: mj-controller/src/controller/lifecycle/test_fixtures.rs stopped_podman_cleanup_controller")
}

const IsolatedStoreChild = "MJ_LIFECYCLE_ISOLATED_STORE_CHILD"

// Resource fixtures publish the same durable ownership as real provisioning.
func PersistControllerFixture(controller *Controller) {
	panic("unported: mj-controller/src/controller/lifecycle/test_fixtures.rs persist_controller_fixture")
}

// Run `test` alone in a child with its own store; true in that child.
// `module_path` is the calling test module's `module_path`.
func InIsolatedStoreAt(modulePath string, test string) bool {
	panic("unported: mj-controller/src/controller/lifecycle/test_fixtures.rs in_isolated_store_at")
}
