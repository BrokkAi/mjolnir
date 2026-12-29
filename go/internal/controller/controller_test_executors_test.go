// Go-only: the executors the controller tests build.
//
// Each Rust test that needs a command executor writes its own `impl
// CommandExecutor` with the same five forwarding methods. Go has no trait
// defaults, so one executor built around functions stands in for all of
// them; a test sets only what it overrides.

package controller

import (
	"io"
	"slices"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

// ctlTestExecutor is a core.CommandExecutor whose behaviour is the functions a
// test sets. The Rust defaults hold for everything it leaves unset:
// cancellation is not requested, notices are dropped and streamed stdin is
// refused.
// gitSSHCommandUnset answers the read core.UnattendedNetworkGit makes before
// a network Git command, as Git does when no core.sshCommand is configured.
func gitSSHCommandUnset(command *core.CommandSpec) (core.CommandOutput, bool) {
	if n := len(command.Args); n < 3 || !slices.Equal(command.Args[n-3:], []string{"config", "--get", "core.sshCommand"}) {
		return core.CommandOutput{}, false
	}
	return core.CommandOutput{Status: 1, Stdout: []byte{}, Stderr: []byte{}}, true
}

type ctlTestExecutor struct {
	core.CommandExecutorDefaults
	execute   func(command *core.CommandSpec) (core.CommandOutput, error)
	cancelled func() bool
	// expired reports that the executor's deadline passed, which stops it
	// without a cancel.
	expired func() bool
	// shutdown reports that the daemon is yielding the operation.
	shutdown func() bool
	notice   func(notice string)
}

func (e *ctlTestExecutor) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	return e.execute(command)
}

func (e *ctlTestExecutor) ExecuteCleanup(command *core.CommandSpec) (core.CommandOutput, error) {
	return e.Execute(command)
}

func (e *ctlTestExecutor) ExecuteCleanupWithTimeout(command *core.CommandSpec, _ time.Duration) (core.CommandOutput, error) {
	return e.ExecuteCleanup(command)
}

func (e *ctlTestExecutor) CancellationRequested() bool {
	return e.CancellationRequestedWithoutDeadline() || e.expired != nil && e.expired()
}

func (e *ctlTestExecutor) ShutdownInterrupted() bool {
	return e.shutdown != nil && e.shutdown()
}

func (e *ctlTestExecutor) CancellationRequestedWithoutDeadline() bool {
	return e.cancelled != nil && e.cancelled()
}

func (e *ctlTestExecutor) NotifyNotice(notice l10n.Message) {
	if e.notice != nil {
		e.notice(notice.English())
	}
}

func (e *ctlTestExecutor) ExecuteWithoutDeadline(command *core.CommandSpec) (core.CommandOutput, error) {
	return e.Execute(command)
}

func (e *ctlTestExecutor) ExecuteWithStdinWithoutDeadline(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	return e.ExecuteWithStdin(command, input)
}

func (e *ctlTestExecutor) PauseDeadline() *core.DeadlinePause {
	return core.DeadlinePauseNone()
}
