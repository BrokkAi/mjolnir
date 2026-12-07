// Port of mj-worker-launch/src/lib.rs's test setup.

package workerlaunch

import (
	"io"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// Rust: `#[cfg(test)] mj_core::enable_test_fixtures_on_startup!();`.
func init() { core.EnableTestFixtures() }

// scriptedExecutor is a CommandExecutor whose Execute is the given function.
// Its other methods are what Rust's hand-written test executors give them:
// no deadline to pause, no cancellation, and the no-deadline variants run
// Execute.
type scriptedExecutor struct {
	core.CommandExecutorDefaults
	execute func(*core.CommandSpec) (core.CommandOutput, error)
}

func (e scriptedExecutor) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	return e.execute(command)
}

func (e scriptedExecutor) ExecuteCleanup(command *core.CommandSpec) (core.CommandOutput, error) {
	return e.Execute(command)
}

func (e scriptedExecutor) ExecuteCleanupWithTimeout(command *core.CommandSpec, _ time.Duration) (core.CommandOutput, error) {
	return e.ExecuteCleanup(command)
}

func (e scriptedExecutor) PauseDeadline() *core.DeadlinePause { return core.DeadlinePauseNone() }

func (e scriptedExecutor) CancellationRequestedWithoutDeadline() bool {
	return e.CancellationRequested()
}

func (e scriptedExecutor) ExecuteWithoutDeadline(command *core.CommandSpec) (core.CommandOutput, error) {
	return e.Execute(command)
}

func (e scriptedExecutor) ExecuteWithStdinWithoutDeadline(command *core.CommandSpec, _ io.Reader) (core.CommandOutput, error) {
	return e.Execute(command)
}

func (e scriptedExecutor) ExecuteWithStdin(command *core.CommandSpec, _ io.Reader) (core.CommandOutput, error) {
	return e.Execute(command)
}
