// Port of mj-cli/src/daemon.rs's run_bounded, the Linux systemd client
// commands' bounded run.

package core

import (
	"fmt"
	"math"
	"os"
	"os/exec"
	"time"
)

// RunWithDeadline runs a short-lived client command, draining both output
// pipes while it runs and killing its process group when timeout elapses. A
// command that outlives its deadline is an outcome, not an error: the output
// read so far comes back with a nil Status. what names the command in
// errors.
//
// It stays apart from RunBounded on purpose. It is mj-cli/src/daemon.rs's
// run_bounded, which Rust keeps private to the Linux systemd launch code:
// it returns the partial output of a timed-out command and, after the
// leader exits, kills the group and joins both readers, where RunBounded
// reports a timeout as an error without output and bounds the drain after
// the leader exits. Folding it into RunBounded would change RunBounded for
// its other callers. It is Linux-only because only the systemd client
// commands use it; it does not attach a Windows job object.
//
// Stdin is closed immediately: these commands never read input, and a child
// that blocks while output fills one pipe cannot make the parent wait on it.
func RunWithDeadline(command *exec.Cmd, timeout time.Duration, what string) (DeadlineOutput, error) {
	command.Stdin = nil
	pipes, err := newOutputPipes(command)
	if err != nil {
		return DeadlineOutput{}, fmt.Errorf("spawn %s: %w", what, err)
	}
	prepareOwnedGroup(command)
	err = SpawnChild(command)
	pipes.closeWriteEnds()
	defer pipes.closeReadEnds()
	if err != nil {
		return DeadlineOutput{}, fmt.Errorf("spawn %s: %w", what, err)
	}
	group := NewProcessGroupGuard(command.Process.Pid)
	defer group.Close()
	var stdout, stderr boundedOutput
	stdoutDone := make(chan error, 1)
	stderrDone := make(chan error, 1)
	go func() { stdoutDone <- readBounded(pipes.stdoutRead, &stdout, math.MaxInt) }()
	go func() { stderrDone <- readBounded(pipes.stderrRead, &stderr, math.MaxInt) }()
	joinDrain := func(done <-chan error, stream string) error {
		if err := <-done; err != nil {
			return fmt.Errorf("read %s %s: %w", what, stream, err)
		}
		return nil
	}
	waited := make(chan waitResult, 1)
	go func() { waited <- waitForExit(command) }()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	var status *os.ProcessState
	select {
	case outcome := <-waited:
		if outcome.err != nil {
			group.Kill()
			// The killed child closes its pipes, so the readers finish and
			// report their own failures instead of being left behind.
			_ = joinDrain(stdoutDone, "stdout")
			_ = joinDrain(stderrDone, "stderr")
			return DeadlineOutput{}, fmt.Errorf("wait for %s: %w", what, outcome.err)
		}
		status = outcome.state
	case <-timer.C:
		group.Kill()
		if outcome := <-waited; outcome.err != nil && outcome.state == nil {
			return DeadlineOutput{}, fmt.Errorf("reap timed out %s: %w", what, outcome.err)
		}
	}
	// A client may exit while a descendant still holds an output pipe.
	group.Kill()
	if err := joinDrain(stdoutDone, "stdout"); err != nil {
		return DeadlineOutput{}, err
	}
	if err := joinDrain(stderrDone, "stderr"); err != nil {
		return DeadlineOutput{}, err
	}
	return DeadlineOutput{Status: status, Stdout: stdout.take(), Stderr: stderr.take()}, nil
}
