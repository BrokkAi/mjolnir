// Port of mj-core/src/subprocess.rs.

// Shared helpers for running child processes.
//
// Starting a child, writing all of its stdin and only then reading its
// output deadlocks once the child writes enough to stdout or stderr to fill
// the OS pipe buffer (commonly 64KB) before it has consumed all of stdin: the
// child blocks writing its output, so it stops reading stdin, so the parent's
// write blocks on the full stdin pipe, and neither side can make progress.
// RunWithInput avoids this by writing stdin from its own goroutine while the
// output pipes drain concurrently.
//
// Every call site runs children through these helpers instead of handling
// os/exec pipes itself.
//
// Rust's std::process::Command and tokio::process::Command are both
// *exec.Cmd here; an ExitStatus is the finished command's *os.ProcessState.
// Async helpers take a context.Context whose cancellation ends the command's
// process group.
//
// The platform parts live in subprocess_unix.go, subprocess_linux.go,
// subprocess_darwin.go, subprocess_unix_other.go, subprocess_exitwatch.go
// and subprocess_windows.go.

package core

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// preparationCancellationKey is the context key of the preparation
// cancellation token (Rust's task-local CANCELLATION).
type preparationCancellationKey struct{}

// SpawnChild starts command. On Linux, in a worker that reaps adopted
// children, it registers the child so the reaper leaves its wait to its
// owner (Rust's spawn_child and spawn_async_child).
func SpawnChild(command *exec.Cmd) error {
	return ClassifyStartFailure(command, spawnChild(command))
}

// ProgramNotFoundError marks the failure to start a command because its
// program does not exist. It is the only evidence that a program is missing:
// a bare "no such file or directory" can also name a missing working
// directory, a missing device or a missing file the command's caller opened.
// The message and the wrapped error are the start failure's own.
type ProgramNotFoundError struct{ Err error }

func (e ProgramNotFoundError) Error() string { return e.Err.Error() }
func (e ProgramNotFoundError) Unwrap() error { return e.Err }

// IsProgramNotFound reports whether err, at any depth of its wrapped chain,
// is a command that could not start because its program does not exist. Only
// SpawnChild, SpawnChildInDirectory, CaptureUntilOwnerExits and
// ClassifyStartFailure say so; other errors, such as one that merely wraps
// fs.ErrNotExist, are not evidence.
func IsProgramNotFound(err error) bool {
	var missing ProgramNotFoundError
	return errors.As(err, &missing)
}

// ClassifyStartFailure marks the failure of command's own start as a missing
// program when Go's error says so, and reports a missing working directory as
// a *fs.PathError with Op "chdir" that names it. It reads only the error the
// start returned, not what an error wraps, so a failure that an earlier step
// stored in command.Err is not taken for a missing program. SpawnChild applies
// it; a caller that must start command another way, such as the microVM guest
// agent's spawners, applies it to that start's error.
func ClassifyStartFailure(command *exec.Cmd, err error) error {
	switch failure := err.(type) {
	case nil:
		return nil
	case *exec.Error:
		// The program was not found by name.
		if errors.Is(failure.Err, exec.ErrNotFound) || errors.Is(failure.Err, fs.ErrNotExist) {
			return ProgramNotFoundError{Err: err}
		}
	case *fs.PathError:
		if failure.Op != "fork/exec" || !errors.Is(failure.Err, fs.ErrNotExist) {
			return err
		}
		if command.Dir == "" {
			return ProgramNotFoundError{Err: err}
		}
		// Go reports the working directory's chdir and the program's exec alike
		// once SysProcAttr is set, and off Linux always, so ask the file system
		// which one was missing.
		info, statErr := os.Stat(command.Dir)
		var statPath *fs.PathError
		switch {
		case statErr == nil && info.IsDir():
			return ProgramNotFoundError{Err: err}
		case errors.As(statErr, &statPath) && errors.Is(statErr, fs.ErrNotExist):
			return &fs.PathError{Op: "chdir", Path: command.Dir, Err: statPath.Err}
		}
	}
	return err
}

// WithPreparationCancellation gives all preparation commands run under the
// returned context the same owner: token. Blocking work receives
// PreparationCancellation(ctx) explicitly before being spawned. The caller
// cancels token when the preparation ends, as Rust's drop guard does.
func WithPreparationCancellation(ctx context.Context, token context.Context) context.Context {
	return context.WithValue(ctx, preparationCancellationKey{}, token)
}

// PreparationCancelled is the error of a preparation stopped because its
// cancellation token fired. It is a type, not a message, so callers that
// treat a failed probe or command as grounds to repair or remove something
// can tell "the probe said the thing is broken" from "the probe was cut
// short" and must propagate the latter.
type PreparationCancelled struct{}

func (PreparationCancelled) Error() string { return "preparation cancelled" }

// IsPreparationCancelled reports whether err, at any depth of its wrapped
// chain, is a cancelled preparation.
func IsPreparationCancelled(err error) bool {
	var cancelled PreparationCancelled
	return errors.As(err, &cancelled)
}

// PreparationCancellation is the preparation token of ctx, or one that never
// fires.
func PreparationCancellation(ctx context.Context) context.Context {
	if token, ok := ctx.Value(preparationCancellationKey{}).(context.Context); ok {
		return token
	}
	return context.Background()
}

// ExitWatch waits for a started child's exit without polling waitpid.
//
// wait4 on a multithreaded process scans the children of every thread, so a
// daemon with hundreds of threads paid for that on each 25 ms poll of every
// running command. On Linux a pidfd becomes readable once the child exits:
// the loop sleeps in poll on it and reaps only after it fires. Without a
// pidfd (other systems, or a kernel older than 5.3) every check reports a
// possible exit, so callers reap on each tick as before.
type ExitWatch struct {
	// pidfd is the child's pidfd on Linux, or -1.
	pidfd int
}

// ProcessGroupGuard owns a child-created process group through all of its
// I/O and cleanup. The group can outlive its leader, so reaping the child
// does not disarm it; Close (Rust's Drop) kills the group.
type ProcessGroupGuard struct {
	// pid is the group's leader, or 0 for none.
	pid int
}

// NewProcessGroupGuard guards the group led by pid; 0 (Rust's None), 1 and
// negative pids guard nothing.
func NewProcessGroupGuard(pid int) *ProcessGroupGuard {
	if pid <= 1 {
		pid = 0
	}
	return &ProcessGroupGuard{pid: pid}
}

// Kill kills the guarded group (Unix only).
func (g *ProcessGroupGuard) Kill() {
	if g.pid != 0 {
		killProcessGroup(g.pid)
	}
}

// Terminate asks the guarded group to end, and gives all of its processes up to
// captureStopGrace to clean up. The leader can end before a process it started,
// so the wait is for the group. Windows has no such request.
func (g *ProcessGroupGuard) Terminate() {
	if g.pid != 0 {
		terminateProcessGroup(g.pid, captureStopGrace)
	}
}

// Close is the guard's Drop: it kills the group.
func (g *ProcessGroupGuard) Close() { g.Kill() }

// SupervisedChild is a long-lived child whose supervisor owns termination
// and reaping. Close (Rust's Drop) requests cleanup; Terminate also waits
// for cleanup to finish.
type SupervisedChild struct {
	stopOnce sync.Once
	stop     chan struct{}
	// done is closed once the supervisor has reaped the child and set state
	// or failure.
	done    chan struct{}
	state   *os.ProcessState
	failure string
	stderrM sync.Mutex
	stderr  []byte
}

// SupervisedChildSpawn starts command with null stdin/stdout and
// concurrently captured stderr.
func SupervisedChildSpawn(command *exec.Cmd) (*SupervisedChild, error) {
	child, _, _, err := supervisedChildSpawnWithStdio(command, false, startSupervisedChild)
	return child, err
}

// A supervised start returns the process to wait for and its cleanup.
// Cleanup runs after reaping and also with stop=true to request termination.
type supervisedStart func(*exec.Cmd) (*exec.Cmd, func(stop bool), error)

func startSupervisedChild(command *exec.Cmd) (*exec.Cmd, func(bool), error) {
	prepareOwnedGroup(command)
	job, err := spawnOwnedChild(command)
	if err != nil {
		return nil, nil, err
	}
	group := NewProcessGroupGuard(command.Process.Pid)
	return command, func(stop bool) {
		group.Close()
		job.close()
		if stop {
			if err := command.Process.Kill(); err != nil {
				slog.Debug("supervised subprocess already exited during termination", "error", err)
			}
		}
	}, nil
}

// supervisedChildSpawnWithStdio starts command with concurrently captured
// stderr and, when piped, the caller's ends of its stdin and stdout pipes.
func supervisedChildSpawnWithStdio(command *exec.Cmd, piped bool, start supervisedStart) (*SupervisedChild, *os.File, *os.File, error) {
	command.Stdin = nil
	command.Stdout = nil
	// childEnds are closed in this process once the child holds them.
	var childEnds []*os.File
	var stdin, stdout *os.File
	closeAll := func(files ...*os.File) {
		for _, file := range files {
			if file != nil {
				_ = file.Close()
			}
		}
	}
	if piped {
		stdinReader, stdinWriter, err := os.Pipe()
		if err != nil {
			return nil, nil, nil, fmt.Errorf("start supervised subprocess: %w", err)
		}
		stdoutReader, stdoutWriter, err := os.Pipe()
		if err != nil {
			closeAll(stdinReader, stdinWriter)
			return nil, nil, nil, fmt.Errorf("start supervised subprocess: %w", err)
		}
		command.Stdin, command.Stdout = stdinReader, stdoutWriter
		childEnds = append(childEnds, stdinReader, stdoutWriter)
		stdin, stdout = stdinWriter, stdoutReader
	}
	reader, writer, err := os.Pipe()
	if err != nil {
		closeAll(append(childEnds, stdin, stdout)...)
		return nil, nil, nil, fmt.Errorf("start supervised subprocess: %w", err)
	}
	command.Stderr = writer
	command, cleanup, err := start(command)
	_ = writer.Close()
	closeAll(childEnds...)
	if err != nil {
		closeAll(reader, stdin, stdout)
		return nil, nil, nil, fmt.Errorf("start supervised subprocess: %w", err)
	}
	child := &SupervisedChild{stop: make(chan struct{}), done: make(chan struct{})}
	readDone := make(chan error, 1)
	go func() {
		defer reader.Close() //nolint:errcheck // pipe end: closing it cannot lose data
		chunk := make([]byte, 8192)
		for {
			count, err := reader.Read(chunk)
			if count > 0 {
				child.stderrM.Lock()
				child.stderr = append(child.stderr, chunk[:count]...)
				child.stderrM.Unlock()
			}
			if errors.Is(err, io.EOF) {
				readDone <- nil
				return
			}
			if err != nil {
				readDone <- err
				return
			}
		}
	}()
	waited := make(chan waitResult, 1)
	go func() { waited <- waitForExit(command) }()
	go func() {
		var outcome waitResult
		select {
		case outcome = <-waited:
			if outcome.err != nil {
				outcome.err = fmt.Errorf("wait for supervised subprocess: %w", outcome.err)
			}
		case <-child.stop:
			cleanup(true)
			outcome = <-waited
			if outcome.err != nil {
				outcome.err = fmt.Errorf("reap supervised subprocess: %w", outcome.err)
			}
		}
		cleanup(false)
		if err := <-readDone; err != nil && outcome.err == nil {
			outcome.err = fmt.Errorf("read supervised stderr: %w", err)
		}
		if outcome.err != nil {
			child.failure = outcome.err.Error()
			slog.Warn("supervised subprocess failed", "error", child.failure)
		} else {
			child.state = outcome.state
		}
		close(child.done)
	}()
	return child, stdin, stdout, nil
}

// Stderr is the diagnostics captured so far, including output received
// before exit.
func (c *SupervisedChild) Stderr() []byte {
	c.stderrM.Lock()
	defer c.stderrM.Unlock()
	return append([]byte(nil), c.stderr...)
}

// TryExited is the exit outcome if the supervisor has already reaped the
// child; exited is false while it runs.
func (c *SupervisedChild) TryExited() (state *os.ProcessState, err error, exited bool) {
	select {
	case <-c.done:
		if c.failure != "" {
			return nil, errors.New(c.failure), true
		}
		return c.state, nil, true
	default:
		return nil, nil, false
	}
}

// Wait observes exit without cancelling the child if this wait is
// cancelled.
func (c *SupervisedChild) Wait(ctx context.Context) (*os.ProcessState, error) {
	select {
	case <-c.done:
		if c.failure != "" {
			return nil, errors.New(c.failure)
		}
		return c.state, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// Terminate kills and reaps the child before returning.
func (c *SupervisedChild) Terminate(ctx context.Context) (*os.ProcessState, error) {
	c.Close()
	return c.Wait(ctx)
}

// Close requests cleanup without waiting for it (Rust's Drop).
func (c *SupervisedChild) Close() {
	c.stopOnce.Do(func() { close(c.stop) })
}

// SupervisedPipeChild is a SupervisedChild with piped stdin and stdout for
// full-duplex streaming. Stderr is drained concurrently, so a child that
// writes diagnostics while the caller streams through stdin and stdout
// cannot stall on a full pipe. Close (Rust's Drop) kills the child's
// process group.
type SupervisedPipeChild struct {
	child  *SupervisedChild
	stdin  *os.File
	stdout *os.File
}

// SupervisedPipeChildSpawn starts command with piped stdin and stdout.
func SupervisedPipeChildSpawn(command *exec.Cmd) (*SupervisedPipeChild, error) {
	return spawnPipeChild(command, startSupervisedChild)
}

func spawnPipeChild(command *exec.Cmd, start supervisedStart) (*SupervisedPipeChild, error) {
	child, stdin, stdout, err := supervisedChildSpawnWithStdio(command, true, start)
	if err != nil {
		return nil, err
	}
	return &SupervisedPipeChild{child: child, stdin: stdin, stdout: stdout}, nil
}

// TakeStdin hands over the child's stdin; nil once taken.
func (c *SupervisedPipeChild) TakeStdin() io.WriteCloser {
	if c.stdin == nil {
		return nil
	}
	stdin := c.stdin
	c.stdin = nil
	return stdin
}

// TakeStdout hands over the child's stdout; nil once taken.
func (c *SupervisedPipeChild) TakeStdout() io.ReadCloser {
	if c.stdout == nil {
		return nil
	}
	stdout := c.stdout
	c.stdout = nil
	return stdout
}

// Stderr is the diagnostics captured so far, including output received
// before exit.
func (c *SupervisedPipeChild) Stderr() []byte { return c.child.Stderr() }

// TryExited is the exit outcome if the child has already exited and been
// reaped.
func (c *SupervisedPipeChild) TryExited() (*os.ProcessState, error, bool) {
	return c.child.TryExited()
}

// Wait observes exit without cancelling the child if this wait is
// cancelled.
func (c *SupervisedPipeChild) Wait(ctx context.Context) (*os.ProcessState, error) {
	return c.child.Wait(ctx)
}

// Terminate kills the process group and reaps the child before returning.
func (c *SupervisedPipeChild) Terminate(ctx context.Context) (*os.ProcessState, error) {
	if c.stdin != nil {
		_ = c.stdin.Close()
		c.stdin = nil
	}
	return c.child.Terminate(ctx)
}

// Close kills the child's process group without waiting for it, and closes
// the pipe ends not handed over (Rust's Drop).
func (c *SupervisedPipeChild) Close() {
	for _, file := range []*os.File{c.stdin, c.stdout} {
		if file != nil {
			_ = file.Close()
		}
	}
	c.stdin, c.stdout = nil, nil
	c.child.Close()
}

// ProcessBirthScript is a process birth identity, shared with remote
// teardown's POSIX shell. Linux uses boot identity and kernel start ticks;
// other Unix hosts use ps's process start timestamp in UTC and the C locale.
// Recording and checking must not depend on their callers' environments. A
// PID alone is not an identity.
const ProcessBirthScript = `mj_process_birth() {
    if [ -r "/proc/$1/stat" ] && [ -r /proc/sys/kernel/random/boot_id ]; then
        mj_stat=$(cat "/proc/$1/stat") || return 1
        mj_stat=${mj_stat##*) }
        mj_ticks=$(printf '%s\n' "$mj_stat" | awk '{print $20}') || return 1
        [ -n "$mj_ticks" ] || return 1
        mj_boot=$(cat /proc/sys/kernel/random/boot_id) || return 1
        printf '%s:%s\n' "$mj_boot" "$mj_ticks"
    else
        TZ=UTC LC_ALL=C ps -o lstart= -p "$1" | awk '{$1=$1; print}'
    fi
}
`

// processBirthIdentityShell is the birth identity of process pid, read with
// the POSIX shell script. Windows reads the process's creation time instead.
func processBirthIdentityShell(pid uint32) (string, error) {
	output, err := RunWithInput(exec.Command("sh", "-c",
		ProcessBirthScript+"\nmj_process_birth \"$1\"", "mj-process-birth", strconv.FormatUint(uint64(pid), 10)), nil)
	if err != nil {
		return "", err
	}
	identity := strings.TrimSpace(string(output.Stdout))
	if !output.Status.Success() || identity == "" {
		return "", fmt.Errorf("process birth identity is unavailable for %d", pid)
	}
	return identity, nil
}

// ioDrainTimeout is how long a bounded command's output may keep arriving
// after its leader exits. A backgrounded descendant that inherited the pipes
// would otherwise hold a finished command until the whole-command timeout.
// The same bound as Codex's IO_DRAIN_TIMEOUT_MS. The owned process group is
// terminated after.
const ioDrainTimeout = 2 * time.Second

// ProcessOutput is a finished command's exit status and captured output
// (Rust's std::process::Output).
type ProcessOutput struct {
	Status *os.ProcessState
	Stdout []byte
	Stderr []byte
}

// waitResult is a reaped child's status, or why it could not be waited for.
type waitResult struct {
	state *os.ProcessState
	err   error
}

// waitForExit waits for command. A nonzero exit or a signal is a status, as
// Rust's ExitStatus is, not an error. Nor is it an error that a descendant kept
// the output open past command.WaitDelay: the command itself has ended.
func waitForExit(command *exec.Cmd) waitResult {
	return commandWaitResult(command, command.Wait())
}

func commandWaitResult(command *exec.Cmd, err error) waitResult {
	var exit *exec.ExitError
	if err == nil || errors.As(err, &exit) || errors.Is(err, exec.ErrWaitDelay) {
		return waitResult{state: command.ProcessState}
	}
	if command.ProcessState != nil {
		// The child was reaped, but copying its standard streams failed.
		return waitResult{state: command.ProcessState, err: err}
	}
	return waitResult{err: err}
}

// boundedOutput is pipe output owned by the caller: a reader abandoned at
// the drain deadline leaves what it read so far.
type boundedOutput struct {
	mu      sync.Mutex
	bytes   []byte
	observe CommandOutputObserver
}

func (o *boundedOutput) take() []byte {
	o.mu.Lock()
	defer o.mu.Unlock()
	taken := o.bytes
	o.bytes = nil
	if taken == nil {
		taken = []byte{}
	}
	return taken
}

// readBounded reads pipe into output until end of file, failing once the
// output passes max bytes.
func readBounded(pipe io.Reader, output *boundedOutput, max int) error {
	chunk := make([]byte, 8192)
	for {
		count, err := pipe.Read(chunk)
		if count > 0 {
			output.mu.Lock()
			output.bytes = append(output.bytes, chunk[:count]...)
			over := len(output.bytes) > max
			output.mu.Unlock()
			if over {
				return outputLimitError(max)
			}
			if output.observe != nil {
				output.observe(chunk[:count])
			}
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

// spawnWithOutputPipes gives a file-only launcher the output copying
// normally provided by Cmd.Start. Call wait before reading either buffer.
func spawnWithOutputPipes(command *exec.Cmd) (job *childJob, wait func() error, err error) {
	type stream struct {
		reader *os.File
		to     io.Writer
	}
	var streams []stream
	closeReaders := func() {
		for _, s := range streams {
			_ = s.reader.Close()
		}
	}
	defer func() {
		if err != nil {
			closeReaders()
		}
	}()
	stdout, stderr := command.Stdout, command.Stderr
	defer func() { command.Stdout, command.Stderr = stdout, stderr }()
	for _, dst := range []*io.Writer{&command.Stdout, &command.Stderr} {
		if _, file := (*dst).(*os.File); *dst == nil || file {
			continue
		}
		// As in os/exec, a shared writer has one pipe and one copier.
		if dst == &command.Stderr && reflect.ValueOf(stderr).Comparable() && stderr == stdout {
			command.Stderr = command.Stdout
			continue
		}
		read, write, err := outputPipe()
		if err != nil {
			return nil, nil, err
		}
		defer write.Close() //nolint:errcheck // the child holds its own copy after start
		streams = append(streams, stream{read, *dst})
		*dst = write
	}
	job, err = spawnOwnedChild(command)
	if err != nil {
		return nil, nil, err
	}
	if len(streams) == 0 {
		return job, command.Wait, nil
	}
	done := make(chan error, len(streams))
	for _, s := range streams {
		go func() {
			_, err := io.Copy(s.to, s.reader)
			_ = s.reader.Close()
			done <- err
		}()
	}
	// Without Cmd.Start, Cmd.Wait reaps command.Process and records the
	// exit status, but knows nothing about the copies. Give all readers
	// one drain deadline, joining them even on timeout or copy failure.
	return job, func() error {
		err := command.Wait()
		var deadline <-chan time.Time
		if delay := command.WaitDelay; delay != 0 && len(done) < len(streams) {
			timer := time.NewTimer(delay)
			defer timer.Stop()
			deadline = timer.C
		}
		var copyErr error
		for pending := len(streams); pending > 0; {
			select {
			case e := <-done:
				pending--
				copyErr = cmp.Or(copyErr, e)
			case <-deadline:
				deadline = nil
				closeReaders()
				copyErr = cmp.Or(copyErr, exec.ErrWaitDelay)
			}
		}
		return cmp.Or(err, copyErr)
	}, nil
}

func startCapturedChild(command *exec.Cmd) (*childJob, <-chan waitResult, error) {
	job, wait, err := SpawnChildWithOutput(command)
	if err != nil {
		return nil, nil, err
	}
	waited := make(chan waitResult, 1)
	go func() { waited <- commandWaitResult(command, wait()) }()
	return job, waited, nil
}

// outputPipes makes the stdout and stderr pipes of command, whose write ends
// go to the child and are closed here once it has started.
type outputPipes struct {
	stdoutRead, stdoutWrite *os.File
	stderrRead, stderrWrite *os.File
}

func newOutputPipes(command *exec.Cmd) (*outputPipes, error) {
	stdoutRead, stdoutWrite, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	stderrRead, stderrWrite, err := os.Pipe()
	if err != nil {
		_ = stdoutRead.Close()
		_ = stdoutWrite.Close()
		return nil, err
	}
	command.Stdout, command.Stderr = stdoutWrite, stderrWrite
	return &outputPipes{stdoutRead, stdoutWrite, stderrRead, stderrWrite}, nil
}

func (p *outputPipes) closeWriteEnds() {
	_ = p.stdoutWrite.Close()
	_ = p.stderrWrite.Close()
}

// closeReadEnds closes our ends, which ends any reader still waiting on a
// descendant that holds the pipes.
func (p *outputPipes) closeReadEnds() {
	_ = p.stdoutRead.Close()
	_ = p.stderrRead.Close()
}

// readBoth drains both pipes concurrently; the result is the first failure,
// or nil once both reached end of file.
func (p *outputPipes) readBoth(stdout, stderr *boundedOutput, max int) <-chan error {
	results := make(chan error, 2)
	go func() { results <- readBounded(p.stdoutRead, stdout, max) }()
	go func() { results <- readBounded(p.stderrRead, stderr, max) }()
	done := make(chan error, 1)
	go func() {
		first := <-results
		if first != nil {
			done <- first
			return
		}
		done <- <-results
	}()
	return done
}

func outputLimitError(max int) error {
	return fmt.Errorf("subprocess output exceeds %d bytes", max)
}

// limitedOutput collects one output stream of a command. Once the stream
// passes max bytes it keeps err and calls stop, which must end the command.
// The fields may be read once the command has been waited for.
type limitedOutput struct {
	// Not embedded: its ReadFrom would bypass Write.
	buffer bytes.Buffer
	max    int
	stop   func()
	err    error
}

func (o *limitedOutput) Write(chunk []byte) (int, error) {
	if len(chunk) > o.max-o.buffer.Len() {
		o.err = outputLimitError(o.max)
		o.stop()
		return 0, o.err
	}
	return o.buffer.Write(chunk)
}

// ContextCancelledWhen is a context that ends with parent, or once cancelled
// reports true, which it is asked every 25 ms until stop is called. It takes
// a cancellation flag to work that wants a context.
func ContextCancelledWhen(parent context.Context, cancelled func() bool) (context.Context, context.CancelFunc) {
	return contextCancelledWhen(parent, 25*time.Millisecond, cancelled, nil)
}

func contextCancelledWhen(parent context.Context, interval time.Duration, cancelled func() bool, beforeCancel func()) (context.Context, context.CancelFunc) {
	derived, stop := context.WithCancel(parent)
	if cancelled() {
		stop()
		return derived, stop
	}
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-derived.Done():
				return
			case <-ticker.C:
				if cancelled() {
					if beforeCancel != nil {
						beforeCancel()
					}
					stop()
					return
				}
			}
		}
	}()
	return derived, stop
}

// FixtureOwnerEnv names the test process responsible for a local fixture.
// It is never set to the daemon PID. Workers outlive daemon replacement.
const FixtureOwnerEnv = "MJ_DAEMON_OWNER_PID"

// ContextUntilFixtureOwnerExits rejects launches whose test has already
// exited and cancels live ones when it exits without running cleanup.
// beforeCancel runs only on observed owner death after the initial check.
// It lets a worker snapshot descendants before shutdown orphans them.
func ContextUntilFixtureOwnerExits(beforeCancel func()) (context.Context, context.CancelFunc, error) {
	value, ok := os.LookupEnv(FixtureOwnerEnv)
	if !ok {
		return context.Background(), func() {}, nil
	}
	pid, ok := parseRustU32(value)
	if !ok {
		return nil, nil, fmt.Errorf("MJ_DAEMON_OWNER_PID must be a process id, but it is %s", RustDebugString(value))
	}
	ctx, cancel := contextCancelledWhen(context.Background(), 500*time.Millisecond, func() bool {
		if ProcessIsAlive(pid) {
			return false
		}
		slog.Info("fixture owner process exited; shutting down", "owner_pid", pid)
		return true
	}, beforeCancel)
	if ctx.Err() != nil {
		cancel()
		return nil, nil, fmt.Errorf("MJ_DAEMON_OWNER_PID names process %d, which is not running", pid)
	}
	return ctx, cancel, nil
}

// parseRustU32 is `value.trim().parse::<u32>()`: decimal digits with an
// optional leading plus sign.
func parseRustU32(value string) (uint32, bool) {
	digits := strings.TrimPrefix(strings.TrimSpace(value), "+")
	if digits == "" || digits[0] == '-' || digits[0] == '+' {
		return 0, false
	}
	parsed, err := strconv.ParseUint(digits, 10, 32)
	if err != nil {
		return 0, false
	}
	return uint32(parsed), true
}

// ContextUntilInputCloses is a context that ends with parent, or once input
// closes. A helper whose caller holds the other end (see
// CommandSpec.WithKeepStdinOpen) learns this way that the caller gave up or
// died, on every platform. It reads and discards what is left of input.
func ContextUntilInputCloses(parent context.Context, input io.Reader) (context.Context, context.CancelFunc) {
	derived, stop := context.WithCancel(parent)
	go func() {
		_, _ = io.Copy(io.Discard, input)
		stop()
	}()
	return derived, stop
}

// Capture captures a finite command without an application-imposed deadline
// or size limit. Cancelling ctx kills its process group; output pipes drain
// concurrently.
func Capture(ctx context.Context, command *exec.Cmd) (ProcessOutput, error) {
	return captureLimited(ctx, command, math.MaxInt)
}

// captureLimited is Capture that kills the process group and fails once stdout
// or stderr passes maxBytes.
func captureLimited(ctx context.Context, command *exec.Cmd, maxBytes int) (ProcessOutput, error) {
	running, stop := context.WithCancel(ctx)
	defer stop()
	stdout := limitedOutput{max: maxBytes, stop: stop}
	stderr := limitedOutput{max: maxBytes, stop: stop}
	command.Stdin = nil
	command.Stdout, command.Stderr = &stdout, &stderr
	prepareOwnedGroup(command)
	job, waited, err := startCapturedChild(command)
	if err != nil {
		return ProcessOutput{}, fmt.Errorf("start captured subprocess: %w", err)
	}
	defer job.close()
	group := NewProcessGroupGuard(command.Process.Pid)
	defer group.Close()
	select {
	case outcome := <-waited:
		if err := cmp.Or(stdout.err, stderr.err, outcome.err); err != nil {
			return ProcessOutput{}, fmt.Errorf("capture subprocess output: %w", err)
		}
		return ProcessOutput{Status: outcome.state, Stdout: stdout.buffer.Bytes(), Stderr: stderr.buffer.Bytes()}, nil
	case <-running.Done():
		// On Windows the job, not the group, holds what the command started,
		// and a descendant that keeps an output pipe open would hold the wait.
		group.Kill()
		job.close()
		_ = command.Process.Kill()
		<-waited
		return ProcessOutput{}, cmp.Or(ctx.Err(), stdout.err, stderr.err)
	}
}

// DeadlineOutput is the output of RunWithDeadline. Status is nil when the
// command outlived its deadline and was killed.
type DeadlineOutput struct {
	Status *os.ProcessState
	Stdout []byte
	Stderr []byte
}

// CaptureWithInput is Capture for a child that reads input on stdin. The
// input is written while stdout and stderr drain, so a child that answers
// before it has read everything cannot deadlock against a full pipe. Stdin
// is closed once the input is written (or the child stops reading it) so the
// child sees EOF. There is no deadline or size limit. Cancelling ctx asks the
// child's process group to end, and kills what is left of it after
// captureStopGrace: SystemGit runs Git here, and a killed Git leaves its lock
// files behind, which stop the next command that needs them (#2487).
func CaptureWithInput(ctx context.Context, command *exec.Cmd, input []byte) (ProcessOutput, error) {
	return captureWithInputStdio(ctx, command, input, nil)
}

// CaptureWithInputToFile is CaptureWithInput with stdout written directly to
// output rather than buffered in memory. The returned Stdout is empty, and
// the caller keeps owning output.
func CaptureWithInputToFile(ctx context.Context, command *exec.Cmd, input []byte, output *os.File) (ProcessOutput, error) {
	return captureWithInputStdio(ctx, command, input, output)
}

// captureStopGrace is how long the group of a stopped capture or target command
// has to clean up before it is killed. Git removes its lock files within
// milliseconds; the worker gives a harness bridge's group the same time after
// SIGTERM.
const captureStopGrace = 2 * time.Second

// captureWithInputStdio captures stdout when output is nil and sends it to
// output otherwise; the unused stdout pipe then reads end of file at once.
func captureWithInputStdio(ctx context.Context, command *exec.Cmd, input []byte, output *os.File) (ProcessOutput, error) {
	// An ended ctx starts nothing: a caller that recovers from one command's
	// cancellation must not get a fresh child for its next.
	if err := ctx.Err(); err != nil {
		return ProcessOutput{}, err
	}
	stdinRead, stdinWrite, err := os.Pipe()
	if err != nil {
		return ProcessOutput{}, fmt.Errorf("start captured subprocess: %w", err)
	}
	command.Stdin = stdinRead
	pipes, err := newOutputPipes(command)
	if err != nil {
		_ = stdinRead.Close()
		_ = stdinWrite.Close()
		return ProcessOutput{}, fmt.Errorf("start captured subprocess: %w", err)
	}
	if output != nil {
		command.Stdout = output
	}
	prepareOwnedGroup(command)
	job, err := spawnOwnedChild(command)
	_ = stdinRead.Close()
	pipes.closeWriteEnds()
	defer pipes.closeReadEnds()
	if err != nil {
		_ = stdinWrite.Close()
		return ProcessOutput{}, fmt.Errorf("start captured subprocess: %w", err)
	}
	defer job.close()
	group := NewProcessGroupGuard(command.Process.Pid)
	defer group.Close()

	finished := make(chan error, 3)
	go func() {
		_, err := stdinWrite.Write(input)
		// A child that exits or closes stdin early is not a write failure.
		if err != nil && isBrokenPipe(err) {
			err = nil
		}
		// Closing the pipe is what sends EOF.
		_ = stdinWrite.Close()
		if err != nil {
			err = fmt.Errorf("write captured subprocess stdin: %w", err)
		}
		finished <- err
	}()
	var stdout, stderr boundedOutput
	if HasLiveSyncProgress(ctx) {
		// Git streams results on stdout, or pack progress on stderr when
		// writing directly to a file. Leave cancellation to the supervisor
		// so both pipes keep draining while the child cleans up on SIGTERM.
		progress := &stdout
		if output != nil {
			progress = &stderr
		}
		progress.observe = func([]byte) { _ = LiveSyncProgress(ctx) }
	}
	go func() {
		if err := readBounded(pipes.stdoutRead, &stdout, math.MaxInt); err != nil {
			finished <- fmt.Errorf("read captured stdout: %w", err)
			return
		}
		finished <- nil
	}()
	go func() {
		if err := readBounded(pipes.stderrRead, &stderr, math.MaxInt); err != nil {
			finished <- fmt.Errorf("read captured stderr: %w", err)
			return
		}
		finished <- nil
	}()
	waited := make(chan waitResult, 1)
	go func() { waited <- waitForExit(command) }()

	var status *os.ProcessState
	var failure error
	reaped := false
	for pending := 4; pending > 0 && failure == nil; pending-- {
		select {
		case outcome := <-waited:
			reaped = true
			status = outcome.state
			if outcome.err != nil {
				failure = fmt.Errorf("wait for captured subprocess: %w", outcome.err)
			}
		case err := <-finished:
			failure = err
		case <-ctx.Done():
			failure = ctx.Err()
		}
	}
	if failure == nil {
		return ProcessOutput{Status: status, Stdout: stdout.take(), Stderr: stderr.take()}, nil
	}
	// Any failure ends the whole capture. The input stays open while the group
	// has time to clean up: Git takes its end as the end of a complete request.
	group.Terminate()
	// What is left of the group goes, the input pipe closes, and the child is
	// reaped.
	group.Kill()
	_ = stdinWrite.Close()
	if !reaped {
		_ = command.Process.Kill()
		<-waited
	}
	return ProcessOutput{}, failure
}

// CaptureWithStdoutFile captures stdout in an unnamed file. Inbox Win32
// OpenSSH 9.5p2 can hang at channel EOF in `chan_shutdown_write` while
// closing a piped stdout handle (PowerShell/Win32-OpenSSH#1748 and #2305).
// A regular file avoids `FILE_TYPE_PIPE` and leaves no file behind.
func CaptureWithStdoutFile(ctx context.Context, command *exec.Cmd) (ProcessOutput, error) {
	stdoutFile, err := subprocessAnonymousFile()
	if err != nil {
		return ProcessOutput{}, fmt.Errorf("create subprocess stdout file: %w", err)
	}
	defer stdoutFile.Close() //nolint:errcheck // unnamed scratch file, already read back
	var stderr bytes.Buffer
	command.Stdin = nil
	command.Stdout, command.Stderr = stdoutFile, &stderr
	prepareOwnedGroup(command)
	job, waited, err := startCapturedChild(command)
	if err != nil {
		return ProcessOutput{}, fmt.Errorf("start captured subprocess: %w", err)
	}
	defer job.close()
	group := NewProcessGroupGuard(command.Process.Pid)
	defer group.Close()
	var status *os.ProcessState
	select {
	case outcome := <-waited:
		if outcome.err != nil {
			return ProcessOutput{}, fmt.Errorf("capture subprocess stderr and exit status: %w", outcome.err)
		}
		status = outcome.state
	case <-ctx.Done():
		group.Kill()
		job.close()
		_ = command.Process.Kill()
		<-waited
		return ProcessOutput{}, ctx.Err()
	}
	if _, err := stdoutFile.Seek(0, io.SeekStart); err != nil {
		return ProcessOutput{}, fmt.Errorf("read subprocess stdout file: %w", err)
	}
	stdout, err := io.ReadAll(stdoutFile)
	if err != nil {
		return ProcessOutput{}, fmt.Errorf("read subprocess stdout file: %w", err)
	}
	return ProcessOutput{Status: status, Stdout: stdout, Stderr: stderr.Bytes()}, nil
}

// forwardedStderr forwards a child's stderr to this process's stderr as it
// arrives. The child writes to a pipe so forwarding can finish before
// the caller returns.
type forwardedStderr struct{}

func (forwardedStderr) Write(chunk []byte) (int, error) {
	written, err := os.Stderr.Write(chunk)
	if err != nil {
		return written, fmt.Errorf("forward subprocess stderr: %w", err)
	}
	return written, nil
}

// RunForwardedWithOptionalStdoutFile forwards output while the child runs,
// spooling redirected stdout to an unnamed file to avoid the Win32 OpenSSH
// stdout pipe hang.
func RunForwardedWithOptionalStdoutFile(ctx context.Context, command *exec.Cmd, inheritStdout, inheritStderr bool) (*os.ProcessState, error) {
	var stdoutFile *os.File
	if inheritStdout {
		command.Stdout = os.Stdout
	} else {
		file, err := subprocessAnonymousFile()
		if err != nil {
			return nil, fmt.Errorf("create subprocess stdout file: %w", err)
		}
		defer file.Close() //nolint:errcheck // unnamed scratch file, already read back
		stdoutFile = file
		command.Stdout = file
	}
	if inheritStderr {
		command.Stderr = os.Stderr
	} else {
		command.Stderr = forwardedStderr{}
	}
	command.Stdin = nil
	prepareOwnedGroup(command)
	job, waited, err := startCapturedChild(command)
	if err != nil {
		return nil, fmt.Errorf("start forwarded subprocess: %w", err)
	}
	defer job.close()
	group := NewProcessGroupGuard(command.Process.Pid)
	defer group.Close()
	var status *os.ProcessState
	select {
	case outcome := <-waited:
		if outcome.err != nil {
			return nil, fmt.Errorf("wait for forwarded subprocess: %w", outcome.err)
		}
		status = outcome.state
	case <-ctx.Done():
		group.Kill()
		job.close()
		_ = command.Process.Kill()
		<-waited
		return nil, ctx.Err()
	}
	if stdoutFile != nil {
		if _, err := stdoutFile.Seek(0, io.SeekStart); err != nil {
			return nil, fmt.Errorf("forward subprocess stdout: %w", err)
		}
		if _, err := io.Copy(os.Stdout, stdoutFile); err != nil {
			return nil, fmt.Errorf("forward subprocess stdout: %w", err)
		}
	}
	return status, nil
}

// RunToFileAsync streams combined output straight to a log without a
// deadline or pipe buffers. Cancelling ctx kills the process group, including
// package-manager children. As in RunBoundedObserved, spawned receives
// the PID before the wait starts.
func RunToFileAsync(ctx context.Context, command *exec.Cmd, output *os.File, spawned func(int)) (*os.ProcessState, error) {
	command.Stdin = nil
	command.Stdout, command.Stderr = output, output
	prepareOwnedGroup(command)
	job, err := spawnOwnedChild(command)
	if err != nil {
		return nil, fmt.Errorf("start logged subprocess: %w", err)
	}
	defer job.close()
	group := NewProcessGroupGuard(command.Process.Pid)
	defer group.Close()
	if spawned != nil {
		spawned(command.Process.Pid)
	}
	waited := make(chan waitResult, 1)
	go func() { waited <- waitForExit(command) }()
	select {
	case outcome := <-waited:
		if outcome.err != nil {
			return nil, fmt.Errorf("wait for logged subprocess: %w", outcome.err)
		}
		return outcome.state, nil
	case <-ctx.Done():
		group.Kill()
		_ = command.Process.Kill()
		<-waited
		return nil, ctx.Err()
	}
}

// RunBounded captures a process with byte/time bounds, draining both pipes
// concurrently. It kills the process group before returning on overflow,
// timeout, or cancellation.
func RunBounded(ctx context.Context, command *exec.Cmd, maxBytes int, timeout time.Duration) (ProcessOutput, error) {
	return RunBoundedObserved(ctx, command, maxBytes, timeout, func(int) {})
}

// errSubprocessTimedOut stands for the elapsed deadline of a bounded command.
var errSubprocessTimedOut = errors.New("subprocess timed out")

// RunBoundedObserved is RunBounded that tells spawned the child's process ID
// as soon as it exists, before anything is read from it. A caller that must
// know which processes it started (to tell them from the work it observes)
// records the ID there.
func RunBoundedObserved(ctx context.Context, command *exec.Cmd, maxBytes int, timeout time.Duration, spawned func(pid int)) (ProcessOutput, error) {
	cancellation := PreparationCancellation(ctx)
	if cancellation.Err() != nil {
		return ProcessOutput{}, PreparationCancelled{}
	}
	command.Stdin = nil
	pipes, err := newOutputPipes(command)
	if err != nil {
		return ProcessOutput{}, fmt.Errorf("start bounded subprocess: %w", err)
	}
	prepareOwnedGroup(command)
	job, err := spawnOwnedChild(command)
	pipes.closeWriteEnds()
	defer pipes.closeReadEnds()
	if err != nil {
		return ProcessOutput{}, fmt.Errorf("start bounded subprocess: %w", err)
	}
	spawned(command.Process.Pid)
	group := NewProcessGroupGuard(command.Process.Pid)
	var stdout, stderr boundedOutput
	readers := pipes.readBoth(&stdout, &stderr, maxBytes)
	waited := make(chan waitResult, 1)
	go func() { waited <- waitForExit(command) }()
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()

	var status *os.ProcessState
	var failure error
	reaped := false
	select {
	case err := <-readers:
		if err != nil {
			failure = err
			break
		}
		select {
		case outcome := <-waited:
			reaped = true
			status, failure = outcome.state, outcome.err
		case <-deadline.C:
			failure = errSubprocessTimedOut
		case <-cancellation.Done():
			failure = PreparationCancelled{}
		case <-ctx.Done():
			failure = ctx.Err()
		}
	case outcome := <-waited:
		// The command completes when its leader exits. A descendant that
		// keeps the pipes open only gets the drain bound.
		reaped = true
		status, failure = outcome.state, outcome.err
		if failure != nil {
			break
		}
		drain := time.NewTimer(ioDrainTimeout)
		select {
		case err := <-readers:
			failure = err
		case <-drain.C:
		case <-deadline.C:
			failure = errSubprocessTimedOut
		case <-cancellation.Done():
			failure = PreparationCancelled{}
		case <-ctx.Done():
			failure = ctx.Err()
		}
		drain.Stop()
	case <-deadline.C:
		failure = errSubprocessTimedOut
	case <-cancellation.Done():
		failure = PreparationCancelled{}
	case <-ctx.Done():
		failure = ctx.Err()
	}
	if failure == nil {
		// Completed pipes do not authorize a background descendant to keep
		// running after this bounded command releases ownership.
		group.Close()
		job.close()
		pipes.closeReadEnds()
		return ProcessOutput{Status: status, Stdout: stdout.take(), Stderr: stderr.take()}, nil
	}
	group.Close()
	job.close()
	if !reaped {
		if err := command.Process.Kill(); err != nil {
			slog.Debug("bounded subprocess already exited during termination", "error", err)
		}
		// The operation deadline stops execution, not cleanup ownership.
		// Callers may remove working files as soon as this returns.
		if outcome := <-waited; outcome.err != nil && outcome.state == nil {
			return ProcessOutput{}, fmt.Errorf("reap terminated bounded subprocess: %w", outcome.err)
		}
	}
	return ProcessOutput{}, failure
}

// RunBoundedWithInput captures a process with byte and time bounds while
// writing its complete stdin concurrently. This avoids filling either output
// pipe while a child is still consuming a large input.
func RunBoundedWithInput(ctx context.Context, command *exec.Cmd, input []byte, maxBytes int, timeout time.Duration) (ProcessOutput, error) {
	stdinRead, stdinWrite, err := os.Pipe()
	if err != nil {
		return ProcessOutput{}, fmt.Errorf("start bounded subprocess: %w", err)
	}
	command.Stdin = stdinRead
	pipes, err := newOutputPipes(command)
	if err != nil {
		_ = stdinRead.Close()
		_ = stdinWrite.Close()
		return ProcessOutput{}, fmt.Errorf("start bounded subprocess: %w", err)
	}
	prepareOwnedGroup(command)
	err = SpawnChild(command)
	_ = stdinRead.Close()
	pipes.closeWriteEnds()
	defer pipes.closeReadEnds()
	if err != nil {
		_ = stdinWrite.Close()
		return ProcessOutput{}, fmt.Errorf("start bounded subprocess: %w", err)
	}
	group := NewProcessGroupGuard(command.Process.Pid)
	var stdout, stderr boundedOutput
	readers := pipes.readBoth(&stdout, &stderr, maxBytes)
	written := make(chan error, 1)
	go func() {
		_, err := stdinWrite.Write(input)
		_ = stdinWrite.Close()
		if err != nil && isBrokenPipe(err) {
			err = nil
		}
		written <- err
	}()
	waited := make(chan waitResult, 1)
	go func() { waited <- waitForExit(command) }()
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()

	var status *os.ProcessState
	var failure error
	reaped := false
	for pending := 3; pending > 0 && failure == nil; pending-- {
		select {
		case outcome := <-waited:
			reaped = true
			status, failure = outcome.state, outcome.err
		case err := <-written:
			failure = err
		case err := <-readers:
			failure = err
		case <-deadline.C:
			failure = errSubprocessTimedOut
		case <-ctx.Done():
			failure = ctx.Err()
		}
	}
	group.Close()
	if failure == nil {
		return ProcessOutput{Status: status, Stdout: stdout.take(), Stderr: stderr.take()}, nil
	}
	_ = stdinWrite.Close()
	if !reaped {
		if err := command.Process.Kill(); err != nil {
			slog.Debug("bounded subprocess already exited during termination", "error", err)
		}
		if outcome := <-waited; outcome.err != nil && outcome.state == nil {
			return ProcessOutput{}, fmt.Errorf("reap terminated bounded subprocess: %w", outcome.err)
		}
	}
	return ProcessOutput{}, failure
}

// SpawnDetached launches a long-lived background process with no inherited
// terminal streams, appending its output to logPath.
//
// The process is genuinely detached: on Unix it is a grandchild reparented
// to init, not a child of the caller, because the caller starts a daemon
// that outlives the spawner and uses the PID for liveness checks. The
// returned PID is the real process rather than an intermediate, and that
// process leads its own session and process group, so group termination
// works. Exec errors are reported before this returns; it is not an
// application-readiness barrier.
func SpawnDetached(command *exec.Cmd, logPath string) (uint32, error) {
	if parent := filepath.Dir(logPath); parent != "" {
		if err := os.MkdirAll(parent, 0o777); err != nil {
			return 0, fmt.Errorf("create detached process log directory %s: %w", parent, err)
		}
	}
	log, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return 0, fmt.Errorf("open detached process log %s: %w", logPath, err)
	}
	defer log.Close() //nolint:errcheck // the child writes its own copy; this process writes nothing here
	command.Stdin = nil
	command.Stdout, command.Stderr = log, log
	return spawnDetachedPlatform(command)
}

// RaiseOpenFileLimit raises this process's soft open-file limit as far as
// the system allows, so it and every child it starts (children inherit the
// limit) can hold many descriptors. A launcher's soft limit is often 1024,
// which a process holding a few descriptors per child exhausts at a few
// hundred children.
//
// Call this first in every binary's main. A failure is reported on stderr
// and otherwise ignored: the limit stays what it was and startup continues.
func RaiseOpenFileLimit() {
	if err := raiseOpenFileLimitImpl(); err != nil {
		fmt.Fprintf(os.Stderr, "warning: could not raise the open file limit: %v\n", err)
	}
}

// RunWithInput runs command with input written to its stdin, returning the
// captured output.
//
// It writes input from a separate goroutine (closing stdin when the write
// finishes or fails) while stdout and stderr drain. A write failure is never
// silently discarded -- except a broken pipe, which just means the child
// exited (or closed stdin) before consuming all of input; then the child's
// real exit status and stderr are more useful to the caller than a generic
// I/O error, so the output is still returned.
func RunWithInput(command *exec.Cmd, input []byte) (ProcessOutput, error) {
	return runWithInputStdio(command, input, nil)
}

// RunWithInputToFile runs a child with stdin fed concurrently with stderr
// draining, writing stdout directly to output without buffering it in
// memory. A broken pipe on stdin is handled the same way as RunWithInput.
func RunWithInputToFile(command *exec.Cmd, input []byte, output *os.File) (ProcessOutput, error) {
	return runWithInputStdio(command, input, output)
}

// runWithInputStdio captures stdout when output is nil and sends it to
// output otherwise.
func runWithInputStdio(command *exec.Cmd, input []byte, output *os.File) (ProcessOutput, error) {
	stdinRead, stdinWrite, err := os.Pipe()
	if err != nil {
		return ProcessOutput{}, fmt.Errorf("spawn child process: %w", err)
	}
	var stdout, stderr bytes.Buffer
	command.Stdin = stdinRead
	command.Stdout, command.Stderr = &stdout, &stderr
	if output != nil {
		command.Stdout = output
	}
	err = SpawnChild(command)
	_ = stdinRead.Close()
	if err != nil {
		_ = stdinWrite.Close()
		return ProcessOutput{}, fmt.Errorf("spawn child process: %w", err)
	}
	written := make(chan error, 1)
	go func() {
		_, err := stdinWrite.Write(input)
		// Close stdin whether or not the write succeeded, so a child that is
		// blocked reading stdin (e.g. waiting for EOF) can proceed.
		_ = stdinWrite.Close()
		written <- err
	}()
	outcome := waitForExit(command)
	writeErr := <-written
	if outcome.err != nil {
		return ProcessOutput{}, fmt.Errorf("wait for child process: %w", outcome.err)
	}
	if writeErr != nil && !isBrokenPipe(writeErr) {
		// The child exited, or otherwise stopped reading, before we finished
		// writing: that is a broken pipe and reports the child's status.
		// Anything else is a real failure.
		return ProcessOutput{}, fmt.Errorf("write child process stdin: %w", writeErr)
	}
	return ProcessOutput{Status: outcome.state, Stdout: stdout.Bytes(), Stderr: stderr.Bytes()}, nil
}

// RunCapturingStdoutCancellable captures an interactive answer while
// retaining cancellation ownership of the command's group. Cancellation
// finishes cleanup before the caller returns.
func RunCapturingStdoutCancellable(ctx context.Context, command *exec.Cmd) (ProcessOutput, error) {
	cancellation := PreparationCancellation(ctx)
	if cancellation.Err() != nil {
		return ProcessOutput{}, PreparationCancelled{}
	}
	var stdout bytes.Buffer
	command.Stdin, command.Stdout, command.Stderr = os.Stdin, &stdout, os.Stderr
	prepareOwnedGroup(command)
	foreground, err := foregroundGroupPrepare(command)
	if err != nil {
		return ProcessOutput{}, err
	}
	if foreground != nil {
		defer foreground.Close()
	}
	job, waited, err := startCapturedChild(command)
	if err != nil {
		return ProcessOutput{}, fmt.Errorf("spawn interactive command: %w", err)
	}
	group := NewProcessGroupGuard(command.Process.Pid)
	var outcome waitResult
	cancelled := false
	select {
	case outcome = <-waited:
	case <-cancellation.Done():
		outcome.err, cancelled = PreparationCancelled{}, true
	case <-ctx.Done():
		outcome.err, cancelled = ctx.Err(), true
	}
	group.Close()
	job.close()
	if cancelled {
		if err := command.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
			<-waited
			return ProcessOutput{}, fmt.Errorf("terminate interactive command: %w", err)
		}
		if reaped := <-waited; reaped.err != nil && reaped.state == nil {
			return ProcessOutput{}, fmt.Errorf("reap interactive command: %w", reaped.err)
		}
		return ProcessOutput{}, outcome.err
	}
	if outcome.err != nil {
		return ProcessOutput{}, outcome.err
	}
	return ProcessOutput{Status: outcome.state, Stdout: stdout.Bytes(), Stderr: []byte{}}, nil
}

// RunCapturingStdout runs a foreground child that talks to the terminal but
// whose stdout the caller needs to read.
//
// An interactive login prints its prompts and progress on stderr and its one
// machine-readable answer on stdout. Inheriting stdin and stderr keeps the
// prompts and any typed reply on the real terminal, while stdout is captured.
func RunCapturingStdout(command *exec.Cmd) (ProcessOutput, error) {
	var stdout bytes.Buffer
	command.Stdin, command.Stdout, command.Stderr = os.Stdin, &stdout, os.Stderr
	if err := SpawnChild(command); err != nil {
		return ProcessOutput{}, fmt.Errorf("spawn child process: %w", err)
	}
	outcome := waitForExit(command)
	if outcome.err != nil {
		return ProcessOutput{}, fmt.Errorf("wait for child process: %w", outcome.err)
	}
	return ProcessOutput{Status: outcome.state, Stdout: stdout.Bytes(), Stderr: []byte{}}, nil
}

// RunInherited runs a foreground child with no stdin and with its output
// inherited.
func RunInherited(command *exec.Cmd) (*os.ProcessState, error) {
	command.Stdin, command.Stdout, command.Stderr = nil, os.Stdout, os.Stderr
	return runForStatus(command, "run child process")
}

// RunToFile runs a noninteractive child with stdout sent directly to a file.
// No payload pipe or in-memory output buffer is created.
func RunToFile(command *exec.Cmd, output *os.File) (*os.ProcessState, error) {
	command.Stdin, command.Stdout, command.Stderr = nil, output, os.Stderr
	return runForStatus(command, "run child process with file output")
}

// RunInteractive transfers the terminal to a foreground child, including its
// input. Used for process replacement on platforms without exec; the caller
// must have released its own terminal event reader before waiting here.
func RunInteractive(command *exec.Cmd) (*os.ProcessState, error) {
	command.Stdin, command.Stdout, command.Stderr = os.Stdin, os.Stdout, os.Stderr
	return runForStatus(command, "run interactive child process")
}

// runForStatus is Rust's `spawn_child(command)?.wait().context(...)`: a
// spawn failure is returned as it is.
func runForStatus(command *exec.Cmd, context string) (*os.ProcessState, error) {
	if err := SpawnChild(command); err != nil {
		return nil, err
	}
	outcome := waitForExit(command)
	if outcome.err != nil {
		return nil, fmt.Errorf("%s: %w", context, outcome.err)
	}
	return outcome.state, nil
}

// TerminateProcessGroup signals a whole process group. Terminals reuse this
// so process-group termination lives in one place. A group that is already
// gone counts as success; anything else is logged rather than dropped.
func TerminateProcessGroup(pid int, signal syscall.Signal) {
	if err := SignalProcessGroup(pid, signal); err != nil {
		slog.Warn("could not signal process group", "pid", pid, "signal", int(signal), "error", err)
	}
}
