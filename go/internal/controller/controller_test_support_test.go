// The `#[cfg(test)]` items of mj-controller/src/controller/test_support.rs.

package controller

import (
	"io"
	"slices"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// git231Executor: Git 2.31 does not support NUL-delimited worktree lists.
type git231Executor struct {
	core.CommandExecutorDefaults
}

func git231Refusal(command *core.CommandSpec) (core.CommandOutput, bool) {
	has := func(option string) bool { return slices.Contains(command.Args, option) }
	if !has("worktree") || !has("-z") {
		return core.CommandOutput{}, false
	}
	return core.CommandOutput{
		Status: 129,
		Stdout: []byte{},
		Stderr: []byte("error: unknown switch `z'"),
	}, true
}

func (git231Executor) PauseDeadline() *core.DeadlinePause {
	return core.DeadlinePauseNone()
}

func (e git231Executor) CancellationRequestedWithoutDeadline() bool {
	return e.CancellationRequested()
}

func (e git231Executor) ExecuteWithoutDeadline(command *core.CommandSpec) (core.CommandOutput, error) {
	return e.Execute(command)
}

func (e git231Executor) ExecuteWithStdinWithoutDeadline(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	return e.ExecuteWithStdin(command, input)
}

func (e git231Executor) ExecuteCleanup(command *core.CommandSpec) (core.CommandOutput, error) {
	return e.Execute(command)
}

func (e git231Executor) ExecuteCleanupWithTimeout(command *core.CommandSpec, _ time.Duration) (core.CommandOutput, error) {
	return e.ExecuteCleanup(command)
}

func (git231Executor) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	if refused, ok := git231Refusal(command); ok {
		return refused, nil
	}
	return core.ProcessExecutor{}.Execute(command)
}

func (git231Executor) ExecuteWithStdin(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	if refused, ok := git231Refusal(command); ok {
		return refused, nil
	}
	return core.ProcessExecutor{}.ExecuteWithStdin(command, input)
}
