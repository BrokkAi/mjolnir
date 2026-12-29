// Port of the platform-independent parts of
// mj-worker/src/worker_runtime/unix/supervisor.rs: the ACP supervisor's
// forwarding and retirement of a bridge and its process tree. The bridge's
// launch and tree ownership are in worker_runtime_unix_supervisor.go (process
// groups) and worker_runtime_supervisor_windows.go (job objects).

package worker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"sync/atomic"
	"time"
)

// supervisedBridge is a spawned ACP bridge and the process tree it owns
// (Rust's SupervisedBridgeTree).
type supervisedBridge struct {
	command *exec.Cmd
	// stdin and stdout are the supervisor's ends of the bridge's pipes.
	stdin  *os.File
	stdout *os.File
	// requestGracefulStop asks the tree to stop; forceTerminate kills what
	// remains; waitTreeGone waits for the tree to vanish.
	requestGracefulStop func()
	forceTerminate      func()
	waitTreeGone        func() error
	// reapsAfterForce is whether the leader is reaped right after
	// forceTerminate (a killed process group); a job's leader goes with the
	// job's termination in finishCleanup.
	reapsAfterForce bool
	// release drops the tree's guards and any leases.
	release func()
}

// supervisorCompletion is what ended the supervisor's forwarding.
type supervisorCompletion int

const (
	supervisorInputEnded supervisorCompletion = iota
	supervisorOutputEnded
	supervisorChildExited
)

// stoppableWriter forwards writes until stop, then drops them, so a bridge's
// late output cannot reach a parent that already moved on.
type stoppableWriter struct {
	target  io.Writer
	stopped atomic.Bool
}

func (w *stoppableWriter) Write(data []byte) (int, error) {
	if w.stopped.Load() {
		return len(data), nil
	}
	return w.target.Write(data)
}

func runACPSupervisorWithStreams(ctx context.Context, spec AcpSupervisorSpec, parentStdin io.Reader, parentStdout io.Writer) error {
	_, err := runACPSupervisorWithStreamsOutcome(ctx, spec, parentStdin, parentStdout)
	return err
}

// runACPSupervisorWithStreamsOutcome is the supervisor's result and, when
// the bridge ended and its output drained, the deadline by which the
// parent's output must be flushed.
func runACPSupervisorWithStreamsOutcome(ctx context.Context, spec AcpSupervisorSpec, parentStdin io.Reader, parentStdout io.Writer) (*time.Time, error) {
	outcome, err := runACPSupervisorWithStreamsInner(ctx, spec, parentStdin, parentStdout)
	if err != nil {
		return nil, err
	}
	return outcome.deadline, outcome.result
}

// supervisorOutcome is what a finished supervision settled: its result and
// the flush deadline.
type supervisorOutcome struct {
	result   error
	deadline *time.Time
}

func (s AcpSupervisorSpec) bridgeCommand(inherited map[string]string) (*exec.Cmd, error) {
	if err := s.prepareBridgeProcess(inherited); err != nil {
		return nil, err
	}
	command := exec.Command(s.Command, s.Args...)
	command.Env = workerRuntimeEnvironmentList(s.Environment)
	command.Dir = s.Cwd
	command.Stderr = os.Stderr
	return command, nil
}

func runACPSupervisorWithStreamsInner(ctx context.Context, spec AcpSupervisorSpec, parentStdin io.Reader, parentStdoutWriter io.Writer) (supervisorOutcome, error) {
	var none supervisorOutcome
	bridge, err := startSupervisedBridge(ctx, &spec)
	if err != nil {
		return none, err
	}
	defer bridge.release()
	command, childStdin, childStdout := bridge.command, bridge.stdin, bridge.stdout
	defer childStdout.Close() //nolint:errcheck // pipe end: closing it cannot lose data
	exited := make(chan supervisorWaitOutcome, 1)
	go func() {
		err := command.Wait()
		exited <- supervisorWaitOutcome{state: command.ProcessState, err: err}
	}()
	var reaped *supervisorWaitOutcome
	// Rust's kill_on_drop: a supervisor that returns early still reaps its
	// child.
	defer func() {
		if reaped == nil {
			_ = command.Process.Kill()
			<-exited
		}
	}()
	// The tree is what the bridge started; finishCleanup ends it once.
	treeLive := true
	requestGracefulStop := bridge.requestGracefulStop
	forceTerminate := bridge.forceTerminate
	// The leader can exit on TERM while a descendant ignores it.
	finishCleanup := func() error {
		treeLive = false
		forceTerminate()
		return bridge.waitTreeGone()
	}

	parentStdout := &stoppableWriter{target: parentStdoutWriter}
	inputEnded := make(chan error, 1)
	go func() {
		_, err := io.Copy(childStdin, parentStdin)
		inputEnded <- err
	}()
	outputEnded := make(chan error, 1)
	go func() {
		_, err := io.Copy(parentStdout, childStdout)
		outputEnded <- err
	}()
	var completion supervisorCompletion
	var forwardingErr error
	var drainTimeoutErr error
	var exitStatus *os.ProcessState
	select {
	case err := <-inputEnded:
		completion = supervisorInputEnded
		if err != nil {
			forwardingErr = fmt.Errorf("forward ACP supervisor input: %w", err)
		}
	case err := <-outputEnded:
		completion = supervisorOutputEnded
		if err != nil {
			forwardingErr = fmt.Errorf("forward ACP supervisor output: %w", err)
		}
	case outcome := <-exited:
		reaped = &outcome
		completion = supervisorChildExited
		if outcome.state == nil {
			// A broken wait must still terminate the owned harness group.
			completion = supervisorInputEnded
			forwardingErr = fmt.Errorf("wait for supervised ACP bridge: %w", outcome.err)
		} else {
			exitStatus = outcome.state
		}
	}
	if completion != supervisorChildExited {
		closed := make(chan error, 1)
		go func() { closed <- childStdin.Close() }()
		timer := time.NewTimer(bridgeStdinShutdownWait)
		select {
		case err := <-closed:
			timer.Stop()
			if err != nil {
				slog.Debug("could not close ACP bridge stdin before termination",
					"operation", "acp_supervisor_shutdown", "error", err)
			}
		case <-timer.C:
			slog.Warn("timed out closing ACP bridge stdin before termination",
				"operation", "acp_supervisor_shutdown")
		}
	} else {
		_ = childStdin.Close()
	}
	if treeLive {
		requestGracefulStop()
	}
	deadline := time.Now().Add(bridgeGraceWait)
	var bridgeEnded bool
	switch completion {
	case supervisorChildExited:
		if err := finishCleanup(); err != nil {
			return none, err
		}
		deadline = time.Now().Add(bridgeGraceWait)
		timer := time.NewTimer(time.Until(deadline))
		select {
		case err := <-outputEnded:
			timer.Stop()
			if err != nil && forwardingErr == nil {
				forwardingErr = fmt.Errorf("forward ACP supervisor output: %w", err)
			}
		case <-timer.C:
			drainTimeoutErr = errors.New("timed out draining ACP supervisor output after bridge exit")
		}
		bridgeEnded = true
	case supervisorInputEnded, supervisorOutputEnded:
		// On InputEnded (e.g. planned reload), the caller may already have
		// closed stdout; stop forwarding late output and only wait for the
		// bridge tree to retire.
		bridgeEnded = completion == supervisorOutputEnded
		// A wait that already failed has nothing left to reap.
		if reaped == nil {
			timer := time.NewTimer(time.Until(deadline))
			select {
			case outcome := <-exited:
				timer.Stop()
				reaped = &outcome
				if outcome.state == nil {
					if forwardingErr == nil {
						forwardingErr = fmt.Errorf("wait for supervised ACP bridge: %w", outcome.err)
					}
				} else {
					exitStatus = outcome.state
				}
			case <-timer.C:
			}
		}
	}
	// The block's end drops the output copy in Rust: stop forwarding.
	parentStdout.stopped.Store(true)
	if bridgeEnded && forwardingErr == nil {
		if flusher, ok := parentStdoutWriter.(interface{ Flush() error }); ok {
			flushed := make(chan error, 1)
			go func() { flushed <- flusher.Flush() }()
			timer := time.NewTimer(time.Until(deadline))
			select {
			case err := <-flushed:
				timer.Stop()
				if err != nil {
					forwardingErr = fmt.Errorf("flush ACP supervisor output: %w", err)
				}
			case <-timer.C:
				if drainTimeoutErr == nil {
					drainTimeoutErr = errors.New("timed out flushing ACP supervisor output")
				}
			}
		}
	}
	if exitStatus == nil {
		if treeLive {
			forceTerminate()
		}
		if reaped == nil && bridge.reapsAfterForce {
			outcome := <-exited
			reaped = &outcome
			if outcome.state == nil && forwardingErr == nil {
				forwardingErr = fmt.Errorf("reap supervised ACP bridge: %w", outcome.err)
			}
		}
	}
	if treeLive {
		if err := finishCleanup(); err != nil {
			return none, err
		}
	}
	outcome := supervisorOutcome{}
	if bridgeEnded && drainTimeoutErr == nil {
		outcome.deadline = &deadline
	}
	switch {
	case forwardingErr != nil:
		outcome.result = forwardingErr
	case bridgeEnded && exitStatus != nil && !exitStatus.Success():
		outcome.result = fmt.Errorf("supervised ACP bridge exited with %s", workFactsExitStatus(exitStatus))
	case bridgeEnded && exitStatus == nil:
		outcome.result = errors.New("supervised ACP bridge did not exit after closing stdout")
	case drainTimeoutErr != nil:
		outcome.result = drainTimeoutErr
	}
	return outcome, nil
}

// supervisorWaitOutcome is a reaped child's state, or why waiting for it failed.
type supervisorWaitOutcome struct {
	state *os.ProcessState
	err   error
}
