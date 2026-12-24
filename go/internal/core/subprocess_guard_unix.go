//go:build unix

package core

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// childGuardVariable marks the guard process of CaptureUntilOwnerExits: a copy
// of this program that never reaches main, as spawnDetached's intermediate is.
const childGuardVariable = "MJ_GO_CHILD_GUARD"

// childGuardReportFD is where the guard says whether the command started.
const childGuardReportFD = 3

// childGuardStarted is the guard's report for a command that started. Any
// other report is a failure, as reportSpawnFailure writes it.
const childGuardStarted = "started"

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
// after every process of the group has stopped. A descendant that starts a
// session of its own is not covered, as in Capture.
//
// The guard's arguments name command's working directory, so the process list
// shows the directory as long as the group can still write to it. A command
// that a signal ended reports exit status 128 plus the signal, as a shell does.
func CaptureUntilOwnerExits(ctx context.Context, command *exec.Cmd) (ProcessOutput, error) {
	if command.Err != nil {
		return ProcessOutput{}, fmt.Errorf("start captured subprocess: %w", command.Err)
	}
	request, err := json.Marshal(spawnDetachedSpec{
		Path: command.Path, Args: command.Args, Dir: command.Dir, Env: command.Environ(),
	})
	if err != nil {
		return ProcessOutput{}, fmt.Errorf("start captured subprocess: %w", err)
	}
	input, lifeline, err := os.Pipe()
	if err != nil {
		return ProcessOutput{}, fmt.Errorf("start captured subprocess: %w", err)
	}
	defer lifeline.Close() //nolint:errcheck // pipe end: closing it cannot lose data
	reportRead, reportWrite, err := os.Pipe()
	if err != nil {
		_ = input.Close()
		return ProcessOutput{}, fmt.Errorf("start captured subprocess: %w", err)
	}
	defer reportRead.Close() //nolint:errcheck // pipe end: closing it cannot lose data
	var stdout, stderr bytes.Buffer
	guard := exec.Command(spawnDetachedProgram())
	guard.Args = []string{"mj-child-guard", command.Dir}
	// The command's environment can hold credentials, so it goes through the
	// pipe and never into the guard's own.
	guard.Env = []string{childGuardVariable + "=1"}
	guard.Stdin, guard.Stdout, guard.Stderr = input, &stdout, &stderr
	guard.ExtraFiles = []*os.File{reportWrite}
	// A signal to this process's group must not end the guard early.
	prepareOwnedGroup(guard)
	err = SpawnChild(guard)
	_ = input.Close()
	_ = reportWrite.Close()
	if err != nil {
		return ProcessOutput{}, fmt.Errorf("start the subprocess guard: %w", err)
	}
	waited := make(chan waitResult, 1)
	go func() { waited <- waitForExit(guard) }()

	// The guard reads the whole request before it writes anything. If it ends
	// first, the missing report says so.
	_, _ = lifeline.Write(append(request, '\n'))
	report, err := io.ReadAll(reportRead)
	if err == nil && string(report) != childGuardStarted {
		err = spawnReportError(string(report))
	}
	if err != nil {
		_ = lifeline.Close()
		<-waited
		return ProcessOutput{}, fmt.Errorf("start captured subprocess: %w", err)
	}
	select {
	case outcome := <-waited:
		if outcome.err != nil {
			return ProcessOutput{}, fmt.Errorf("capture subprocess output: %w", outcome.err)
		}
		return ProcessOutput{Status: outcome.state, Stdout: stdout.Bytes(), Stderr: stderr.Bytes()}, nil
	case <-ctx.Done():
		_ = lifeline.Close()
		<-waited
		return ProcessOutput{}, ctx.Err()
	}
}

// runChildGuard is the guard. It starts the command its input describes, and
// ends with the command's exit status once nothing of the command's process
// group runs any more.
func runChildGuard() {
	// The command must not keep the report open.
	syscall.CloseOnExec(childGuardReportFD)
	report := os.NewFile(childGuardReportFD, "subprocess guard report")
	input := bufio.NewReader(os.Stdin)
	request, err := input.ReadBytes('\n')
	var target spawnDetachedSpec
	if err == nil {
		err = json.Unmarshal(request, &target)
	}
	if err != nil {
		// The owner died before it had sent the whole request.
		reportSpawnFailure(report, fmt.Errorf("read the guarded command: %w", err))
		os.Exit(1)
	}
	command := &exec.Cmd{
		Path: target.Path, Args: target.Args, Dir: target.Dir, Env: target.Env,
		Stdout: os.Stdout, Stderr: os.Stderr,
	}
	prepareOwnedGroup(command)
	if err := command.Start(); err != nil {
		reportSpawnFailure(report, err)
		os.Exit(1)
	}
	_, _ = io.WriteString(report, childGuardStarted)
	_ = report.Close()

	ownerGone, stop := ContextUntilInputCloses(context.Background(), input)
	defer stop()
	exited := make(chan waitResult, 1)
	go func() { exited <- waitForExit(command) }()
	group := command.Process.Pid
	var outcome waitResult
	select {
	case outcome = <-exited:
		killProcessGroup(group)
	case <-ownerGone.Done():
		killProcessGroup(group)
		outcome = <-exited
	}
	for processGroupRuns(group) {
		time.Sleep(time.Millisecond)
	}
	if outcome.state == nil {
		fmt.Fprintf(os.Stderr, "wait for the guarded command: %v\n", outcome.err)
		os.Exit(1)
	}
	if status, ok := outcome.state.Sys().(syscall.WaitStatus); ok && status.Signaled() {
		os.Exit(128 + int(status.Signal()))
	}
	os.Exit(outcome.state.ExitCode())
}

// processGroupRuns is whether a process of group can still do something. A
// zombie cannot, and nobody may ever reap it: some containers have no init that
// does.
func processGroupRuns(group int) bool {
	// Darwin does not count zombies here.
	if err := syscall.Kill(-group, 0); err != nil {
		return false
	}
	// Linux does, so look at each member. Without /proc, or when a member has
	// ended since, the caller asks again.
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return true
	}
	ended := false
	for _, entry := range entries {
		if _, err := strconv.Atoi(entry.Name()); err != nil {
			continue
		}
		stat, err := os.ReadFile("/proc/" + entry.Name() + "/stat")
		if err != nil {
			continue
		}
		// The command name may hold any bytes; the fields after its closing
		// parenthesis start with the state, the parent and the group.
		text := string(stat)
		fields := strings.Fields(text[strings.LastIndex(text, ")")+1:])
		if len(fields) < 18 || fields[2] != strconv.Itoa(group) {
			continue
		}
		// A process whose first thread has ended is shown as a zombie while
		// other threads still run; the 18th field counts the threads.
		if (fields[0] != "Z" && fields[0] != "X") || (fields[17] != "0" && fields[17] != "1") {
			return true
		}
		ended = true
	}
	return !ended
}

// reportSpawnFailure tells the process that asked for a spawn why it failed.
// spawnReportError reads it.
func reportSpawnFailure(report io.Writer, err error) {
	var errno syscall.Errno
	if !errors.As(err, &errno) {
		errno = syscall.EINVAL
	}
	_, _ = fmt.Fprintf(report, "error %d %s", int(errno), err)
}

// spawnReportError is the failure in a report that names no started process.
func spawnReportError(report string) error {
	kind, rest, _ := strings.Cut(report, " ")
	number, message, _ := strings.Cut(rest, " ")
	errno, err := strconv.Atoi(number)
	if kind != "error" || err != nil {
		return fmt.Errorf("unexpected report %q from the process that starts it", report)
	}
	return &spawnDetachedError{message: message, errno: syscall.Errno(errno)}
}
