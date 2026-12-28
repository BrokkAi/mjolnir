package core

import (
	"cmp"
	"context"
	"encoding/gob"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// enterDirectoryName is the argv[0] that makes this program, run again, enter
// a directory and then become another program.
const enterDirectoryName = "mj-enter-directory"

// directoryEntered is what this program reports once it is in the directory.
const directoryEntered = "entered "

func init() {
	if len(os.Args) > 0 && os.Args[0] == enterDirectoryName {
		runEnterDirectory()
	}
}

// SpawnChildInDirectory is SpawnChild for a command whose Dir may be on a file
// system that does not answer, such as a session's checkout.
//
// Go's child changes directory before it starts its program, and until then
// the thread that started it is stopped in the kernel. The garbage collector
// waits for that thread, and in a worker so does every other start. Here the
// child is this program again: it changes directory itself and then becomes the
// command. So the command keeps the process ID, the standard streams, the
// process group and the exit status it would have had.
//
// The child runs the command only after this process has sent it the command's
// environment, and that is not sent once ctx has ended. So a cancelled start
// never ran the command, and a command that did start is the caller's to stop
// and reap. If ctx ends once the command may run, the call returns nil at once,
// and the caller finds a command that could not start only by reaping it. The
// kernel may not let a child go that waits for a file system, so a cancelled
// start does not wait for its end.
func SpawnChildInDirectory(ctx context.Context, command *exec.Cmd) error {
	started := false
	err := StartInDirectory(ctx, command, func(cmd *exec.Cmd) error {
		err := SpawnChild(cmd)
		started = err == nil
		return err
	})
	if err != nil && started {
		_ = command.Process.Kill()
		if ctx.Err() != nil {
			go func() { _ = command.Wait() }()
		} else {
			_ = command.Wait()
		}
	}
	return err
}

// StartInDirectory lets a process with its own reaper register the child at
// start, before it waits for the directory. A successful start transfers all
// reaping to that owner, even when the helper later reports a failure.
// Other callers use SpawnChildInDirectory.
func StartInDirectory(ctx context.Context, command *exec.Cmd, start func(*exec.Cmd) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	// Start refuses a variable with a NUL before it starts anything, and
	// Environ would leave that variable out.
	refused := command.Err != nil ||
		slices.ContainsFunc(command.Env, func(variable string) bool { return strings.Contains(variable, "\x00") })
	if command.Dir == "" || refused {
		return start(command)
	}
	reportRead, reportWrite, err := os.Pipe()
	if err != nil {
		return err
	}
	defer reportRead.Close() //nolint:errcheck // pipe end: closing it cannot lose data
	environmentRead, environmentWrite, err := os.Pipe()
	if err != nil {
		_ = reportWrite.Close()
		return err
	}
	path, args, asked, directory, files := command.Path, command.Args, command.Env, command.Dir, command.ExtraFiles
	argv := args
	if len(argv) == 0 {
		argv = []string{path}
	}
	// Environ adds PWD where Start would, so it comes before Dir is cleared.
	target := command.Environ()
	// The command's variables, such as GODEBUG, must not change what this
	// program does or prints, so they go through a pipe.
	command.Env = reexecHelperEnv()
	command.Args = append([]string{enterDirectoryName, strconv.Itoa(3 + len(files)), directory, path}, argv...)
	command.Path, command.Dir = RunningProgram(), ""
	command.ExtraFiles = append(slices.Clip(files), reportWrite, environmentRead)
	err = start(command)
	command.Path, command.Args, command.Env, command.Dir, command.ExtraFiles = path, args, asked, directory, files
	_ = reportWrite.Close()
	_ = environmentRead.Close()
	if err != nil {
		_ = environmentWrite.Close()
		// Not wrapped: a caller must not take a missing helper for a missing
		// command.
		return fmt.Errorf("start the process that enters %s: %v", directory, err)
	}
	defer environmentWrite.Close() //nolint:errcheck // pipe end: closing it cannot lose data
	defer context.AfterFunc(ctx, func() { _ = reportRead.SetReadDeadline(time.Now()) })()
	// An error report is at least as long.
	entered := make([]byte, len(directoryEntered))
	read, _ := io.ReadFull(reportRead, entered)
	if err := ctx.Err(); err != nil {
		return err
	}
	if string(entered[:read]) != directoryEntered {
		rest, _ := io.ReadAll(reportRead)
		err := spawnReportError(string(entered[:read]) + string(rest))
		// Before "entered", only chdir can report an errno.
		var errno syscall.Errno
		if errors.As(err, &errno) {
			err = &fs.PathError{Op: "chdir", Path: directory, Err: errno}
		}
		return cmp.Or(ctx.Err(), err)
	}
	// The command may run from here on. The child is reading, so sending does
	// not wait for a file system, but the command's program can be on one.
	sendErr := gob.NewEncoder(environmentWrite).Encode(target)
	_ = environmentWrite.Close()
	report, err := io.ReadAll(reportRead)
	switch {
	case err != nil && ctx.Err() != nil:
		return nil // the caller has the process to stop, wherever it is by now
	case len(report) > 0:
		// The directory was entered, so the helper's own ENOENT is the
		// command's exec failing. (The report of a failed environment read
		// carries EINVAL.)
		err = spawnReportError(string(report))
		if errors.Is(err, syscall.ENOENT) {
			err = ProgramNotFoundError{Err: err}
		}
	case err == nil && sendErr == nil:
		return nil
	default:
		err = fmt.Errorf("start %s in %s: %w", path, directory, cmp.Or(sendErr, err))
	}
	return err
}

// runEnterDirectory is the child SpawnChildInDirectory starts. It becomes the
// command, or reports why it could not.
func runEnterDirectory() {
	reportFD, err := strconv.Atoi(os.Args[1])
	if err != nil {
		os.Exit(1)
	}
	directory, program, argv := os.Args[2], os.Args[3], os.Args[4:]
	// The command gets neither pipe, so the report ends when it starts.
	syscall.CloseOnExec(reportFD)
	syscall.CloseOnExec(reportFD + 1)
	report := os.NewFile(uintptr(reportFD), "enter directory report")
	if err := os.Chdir(directory); err != nil {
		reportSpawnFailure(report, err)
		os.Exit(1)
	}
	_, _ = io.WriteString(report, directoryEntered)
	// The environment is the permission to run the command. The pipe ends
	// without it when the start was cancelled or the process that asked has
	// ended.
	//
	// gob keeps every byte of a variable; JSON would replace those that are not
	// UTF-8.
	var environment []string
	if err := gob.NewDecoder(os.NewFile(uintptr(reportFD+1), "command environment")).Decode(&environment); err != nil {
		reportSpawnFailure(report, fmt.Errorf("read the command's environment: %w", err))
		os.Exit(1)
	}
	err = syscall.Exec(program, argv, environment)
	reportSpawnFailure(report, &fs.PathError{Op: "fork/exec", Path: program, Err: err})
	os.Exit(1)
}
