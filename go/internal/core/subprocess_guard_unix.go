//go:build unix

package core

import (
	"bufio"
	"cmp"
	"context"
	"encoding/gob"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
)

// childGuardVariable marks the subprocess guard: a copy
// of this program that never reaches main, as spawnDetached's intermediate is.
const childGuardVariable = "MJ_GO_CHILD_GUARD"

// childGuardReportFD is where the guard says whether the command started.
const childGuardReportFD = 3

// Keep the control pipe separate from the command's stdin.
const childGuardLifelineFD = 4

// childGuardStarted is the guard's report for a command that started. Any
// other report is a failure, as reportSpawnFailure writes it.
const childGuardStarted = "started"

// spawnReportMissingProgram is the kind of a failure report that says the
// command's program does not exist (ProgramNotFoundError); any other failure
// is an "error" report.
const spawnReportMissingProgram = "missing-program"

func init() {
	if os.Getenv(childGuardVariable) == "1" {
		runChildGuard()
	}
}

// CaptureUntilOwnerExits is Capture for a command that must not outlive this
// process, however this process ends. Use it for a program that does not watch
// for its caller's death itself.
//
// A guard process starts the command and owns its process group. This process
// holds the only write end of the guard's input, so the input closes when ctx
// is cancelled here and however this process ends. The guard then kills the
// group. It does the same when the command exits, and in each case ends only
// after every process of the group has stopped. A descendant that leaves the
// group is not covered, as in Capture; one that starts a session of its own
// does so.
//
// The guard's arguments name command's working directory, so the process list
// shows the directory as long as the group can still write to it. A command
// that a signal ended reports exit status 128 plus the signal, as a shell does.
//
// Once stdout or stderr passes maxBytes, the group is killed and the call
// fails.
func CaptureUntilOwnerExits(ctx context.Context, command *exec.Cmd, maxBytes int) (ProcessOutput, error) {
	// An ended ctx starts nothing, as in CaptureWithInput.
	if err := ctx.Err(); err != nil {
		return ProcessOutput{}, err
	}
	running, stop := context.WithCancel(ctx)
	defer stop()
	stdout := limitedOutput{max: maxBytes, stop: stop}
	stderr := limitedOutput{max: maxBytes, stop: stop}
	guard, lifeline, err := startChildGuard(command, nil, &stdout, &stderr)
	if err != nil {
		return ProcessOutput{}, err
	}
	defer lifeline.Close() //nolint:errcheck // pipe end: closing it cannot lose data
	waited := make(chan waitResult, 1)
	go func() { waited <- waitForExit(guard) }()

	select {
	case outcome := <-waited:
		if err := cmp.Or(stdout.err, stderr.err, outcome.err); err != nil {
			return ProcessOutput{}, fmt.Errorf("capture subprocess output: %w", err)
		}
		return ProcessOutput{Status: outcome.state, Stdout: stdout.buffer.Bytes(), Stderr: stderr.buffer.Bytes()}, nil
	case <-running.Done():
		_ = lifeline.Close()
		<-waited
		return ProcessOutput{}, cmp.Or(ctx.Err(), stdout.err, stderr.err)
	}
}

// SupervisedPipeChildSpawnUntilOwnerExits also stops the command's group
// if this process exits without running cleanup.
func SupervisedPipeChildSpawnUntilOwnerExits(command *exec.Cmd) (*SupervisedPipeChild, error) {
	return spawnPipeChild(command, startGuardedPipeChild)
}

func startGuardedPipeChild(command *exec.Cmd) (*exec.Cmd, func(bool), error) {
	guard, lifeline, err := startChildGuard(command, command.Stdin, command.Stdout, command.Stderr)
	if err != nil {
		return nil, nil, err
	}
	// Only the guard can reap the group. Never signal the guard itself.
	return guard, func(bool) { _ = lifeline.Close() }, nil
}

func startChildGuard(command *exec.Cmd, stdin io.Reader, stdout, stderr io.Writer) (*exec.Cmd, *os.File, error) {
	if command.Err != nil {
		// As Start would return it, and as SpawnChild marks it.
		return nil, nil, fmt.Errorf("start guarded subprocess: %w", ClassifyStartFailure(command, command.Err))
	}
	environment := command.Env
	if environment == nil {
		environment = command.Environ()
	}
	input, lifeline, err := os.Pipe()
	if err != nil {
		return nil, nil, fmt.Errorf("start guarded subprocess: %w", err)
	}

	reportRead, reportWrite, err := os.Pipe()
	if err != nil {
		_ = input.Close()
		_ = lifeline.Close()
		return nil, nil, fmt.Errorf("start guarded subprocess: %w", err)
	}
	defer reportRead.Close() //nolint:errcheck // pipe end: closing it cannot lose data
	guard := exec.Command(RunningProgram())
	guard.Args = []string{"mj-child-guard", command.Dir}
	// The command's environment can hold credentials, so it goes through the
	// pipe and never into the guard's own.
	guard.Env = reexecHelperEnv(childGuardVariable + "=1")
	guard.Stdin, guard.Stdout, guard.Stderr = stdin, stdout, stderr
	guard.ExtraFiles = []*os.File{reportWrite, input}
	// A descendant that left the group can hold the output pipes for as long
	// as it runs.
	guard.WaitDelay = ioDrainTimeout
	// A signal to this process's group must not end the guard early.
	targetsSetProcessGroup(guard, command.SysProcAttr != nil && command.SysProcAttr.Setsid)
	err = SpawnChild(guard)
	_ = input.Close()
	_ = reportWrite.Close()
	if err != nil {
		_ = lifeline.Close()
		// Not wrapped: a caller must not take a missing guard program for a
		// missing command.
		return nil, nil, fmt.Errorf("start the subprocess guard: %v", err)
	}
	// gob keeps every byte of a path, an argument or a variable; JSON would
	// replace those that are not UTF-8. The guard reads the whole request
	// before it writes anything.
	sendErr := gob.NewEncoder(lifeline).Encode(spawnDetachedSpec{
		Path: command.Path, Args: command.Args, Dir: command.Dir, Env: environment,
	})
	if sendErr != nil {
		// The guard must not wait for the rest.
		_ = lifeline.Close()
	}
	report, err := io.ReadAll(reportRead)
	if err == nil && string(report) != childGuardStarted {
		err = spawnReportError(string(report))
	}
	if err = errors.Join(err, sendErr); err != nil {
		_ = lifeline.Close()
		_ = guard.Wait()
		return nil, nil, fmt.Errorf("start guarded subprocess: %w", err)
	}
	return guard, lifeline, nil
}

// runChildGuard is the guard. It starts the command its input describes, and
// ends with the command's exit status once nothing of the command's process
// group runs any more.
func runChildGuard() {
	// The command must not keep the report open.
	syscall.CloseOnExec(childGuardReportFD)
	report := os.NewFile(childGuardReportFD, "subprocess guard report")
	fail := func(err error) {
		reportSpawnFailure(report, err)
		os.Exit(1)
	}
	syscall.CloseOnExec(childGuardLifelineFD)
	input := bufio.NewReader(os.NewFile(childGuardLifelineFD, "subprocess guard lifeline"))
	var target spawnDetachedSpec
	if err := gob.NewDecoder(input).Decode(&target); err != nil {
		// The owner died before it had sent the whole request.
		fail(fmt.Errorf("read the guarded command: %w", err))
	}
	if target.Env == nil {
		// gob does not send an empty list, and nil would mean the guard's own
		// environment.
		target.Env = []string{}
	}
	if err := adoptOrphans(); err != nil {
		fail(fmt.Errorf("prepare to wait for the guarded command: %w", err))
	}
	command := &exec.Cmd{
		Path: target.Path, Args: target.Args, Dir: target.Dir, Env: target.Env,
		Stdin: os.Stdin, Stdout: os.Stdout, Stderr: os.Stderr,
	}
	prepareOwnedGroup(command)
	if err := command.Start(); err != nil {
		fail(ClassifyStartFailure(command, err))
	}
	// Only the command should hold the protocol pipes open.
	_ = os.Stdin.Close()
	_ = os.Stdout.Close()
	_, _ = io.WriteString(report, childGuardStarted)
	_ = report.Close()

	ownerGone, stop := ContextUntilInputCloses(context.Background(), input)
	defer stop()
	// The command is not reaped here, so its process ID keeps naming its group
	// until stopOwnedGroup has killed the group.
	leader := command.Process.Pid
	exited := make(chan error, 1)
	go func() { exited <- WaitForExitWithoutReaping(leader) }()
	var watchErr error
	select {
	case watchErr = <-exited:
	case <-ownerGone.Done():
	}
	status, err := stopOwnedGroup(leader)
	if err = errors.Join(watchErr, err); err != nil {
		fmt.Fprintf(os.Stderr, "wait for the guarded command: %v\n", err)
		os.Exit(1)
	}
	if status.Signaled() {
		os.Exit(128 + int(status.Signal()))
	}
	os.Exit(status.ExitStatus())
}

// reportSpawnFailure tells the process that asked for a spawn why it failed,
// keeping the mark of a missing program. spawnReportError reads it.
func reportSpawnFailure(report io.Writer, err error) {
	var errno syscall.Errno
	if !errors.As(err, &errno) {
		errno = syscall.EINVAL
	}
	kind := "error"
	if IsProgramNotFound(err) {
		kind = spawnReportMissingProgram
	}
	_, _ = fmt.Fprintf(report, "%s %d %s", kind, int(errno), err)
}

// spawnReportError is the failure in a report that names no started process.
func spawnReportError(report string) error {
	kind, rest, _ := strings.Cut(report, " ")
	number, message, _ := strings.Cut(rest, " ")
	errno, err := strconv.Atoi(number)
	if (kind != "error" && kind != spawnReportMissingProgram) || err != nil {
		return fmt.Errorf("unexpected report %q from the process that starts it", report)
	}
	failure := &spawnDetachedError{message: message, errno: syscall.Errno(errno)}
	if kind == spawnReportMissingProgram {
		return ProgramNotFoundError{Err: failure}
	}
	return failure
}
