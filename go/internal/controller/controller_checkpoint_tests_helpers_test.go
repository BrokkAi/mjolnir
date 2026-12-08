// Go-only: the command executors the checkpoint tests of
// mj-controller/src/controller/checkpoint/tests.rs build.
//
// Each Rust test that needs a command executor writes its own `impl
// CommandExecutor` with the same forwarding methods. Go has no trait
// defaults, so one executor built around functions stands in for all of them;
// a test sets only what it overrides, and the Rust defaults hold for the rest.

package controller

import (
	"io"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

type checkpointTestsExecutor struct {
	core.CommandExecutorDefaults
	execute          func(command *core.CommandSpec) (core.CommandOutput, error)
	executeWithStdin func(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error)
	cancelled        func() bool
	beginResumable   func() error
	endResumable     func(label string) error
	stageStarted     func(stage core.ProvisionStage)
}

func (e *checkpointTestsExecutor) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	return e.execute(command)
}

func (e *checkpointTestsExecutor) ExecuteWithStdin(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	if e.executeWithStdin == nil {
		return e.CommandExecutorDefaults.ExecuteWithStdin(command, input)
	}
	return e.executeWithStdin(command, input)
}

func (e *checkpointTestsExecutor) ExecuteCleanup(command *core.CommandSpec) (core.CommandOutput, error) {
	return e.Execute(command)
}

func (e *checkpointTestsExecutor) ExecuteCleanupWithTimeout(command *core.CommandSpec, _ time.Duration) (core.CommandOutput, error) {
	return e.ExecuteCleanup(command)
}

func (e *checkpointTestsExecutor) PauseDeadline() *core.DeadlinePause {
	return core.DeadlinePauseNone()
}

func (e *checkpointTestsExecutor) CancellationRequested() bool {
	return e.cancelled != nil && e.cancelled()
}

func (e *checkpointTestsExecutor) CancellationRequestedWithoutDeadline() bool {
	return e.CancellationRequested()
}

func (e *checkpointTestsExecutor) ExecuteWithoutDeadline(command *core.CommandSpec) (core.CommandOutput, error) {
	return e.Execute(command)
}

func (e *checkpointTestsExecutor) ExecuteWithStdinWithoutDeadline(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	return e.ExecuteWithStdin(command, input)
}

func (e *checkpointTestsExecutor) BeginResumableWork() error {
	if e.beginResumable == nil {
		return nil
	}
	return e.beginResumable()
}

func (e *checkpointTestsExecutor) EndResumableWork(label string) error {
	if e.endResumable == nil {
		return nil
	}
	return e.endResumable(label)
}

func (e *checkpointTestsExecutor) StageStarted(stage core.ProvisionStage) {
	if e.stageStarted != nil {
		e.stageStarted(stage)
	}
}

// skipUntilStubPorted skips t while probe still reaches a stub another unit
// has to fill ("unported: ..."). It is for a test whose flow reaches the stub
// on a goroutine of its own, where skipWhenUnported cannot catch the panic: the
// probe calls the stub with empty arguments on the test's goroutine. Once the
// stub has a body, the probe panics some other way, or returns, and the test
// runs.
func skipUntilStubPorted(t *testing.T, owner string, probe func()) {
	t.Helper()
	unported := ""
	func() {
		defer func() {
			if recovered := recover(); recovered != nil {
				if message, ok := recovered.(string); ok && strings.HasPrefix(message, "unported: ") {
					unported = strings.TrimPrefix(message, "unported: ")
				}
			}
		}()
		probe()
	}()
	if unported != "" {
		t.Skipf("needs %s (%s; not yet ported)", unported, owner)
	}
}
