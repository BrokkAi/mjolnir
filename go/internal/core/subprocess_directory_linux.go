package core

import (
	"cmp"
	"context"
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
// a directory and then become another program. It is not a variable, because
// that program gets this process's environment as it is.
const enterDirectoryName = "mj-enter-directory"

// directoryEntered is what this program reports before it becomes the other
// one.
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
// The call returns once the command runs or has failed to start. When ctx ends
// first, the child is killed. The kernel may not let a child go that waits for
// a file system, so the call does not wait for its end.
func SpawnChildInDirectory(ctx context.Context, command *exec.Cmd) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if command.Dir == "" || command.Err != nil {
		return SpawnChild(command)
	}
	reportRead, reportWrite, err := os.Pipe()
	if err != nil {
		return err
	}
	defer reportRead.Close() //nolint:errcheck // pipe end: closing it cannot lose data
	path, args, environment, directory, files := command.Path, command.Args, command.Env, command.Dir, command.ExtraFiles
	argv := args
	if len(argv) == 0 {
		argv = []string{path}
	}
	// Environ adds PWD where Start would, so it comes before Dir is cleared.
	command.Env = command.Environ()
	command.Args = append([]string{enterDirectoryName, strconv.Itoa(3 + len(files)), directory, path}, argv...)
	command.Path, command.Dir = spawnDetachedProgram(), ""
	command.ExtraFiles = append(slices.Clip(files), reportWrite)
	err = SpawnChild(command)
	command.Path, command.Args, command.Env, command.Dir, command.ExtraFiles = path, args, environment, directory, files
	_ = reportWrite.Close()
	if err != nil {
		// Not wrapped: a caller must not take a missing helper for a missing
		// command.
		return fmt.Errorf("start the process that enters %s: %v", directory, err)
	}
	defer context.AfterFunc(ctx, func() { _ = reportRead.SetReadDeadline(time.Now()) })()
	report, err := io.ReadAll(reportRead)
	if err != nil {
		if command.SysProcAttr != nil && command.SysProcAttr.Setpgid {
			killProcessGroup(command.Process.Pid)
		} else {
			_ = command.Process.Kill()
		}
		go func() { _ = command.Wait() }()
		return cmp.Or(ctx.Err(), err)
	}
	if string(report) == directoryEntered {
		return nil
	}
	_ = command.Wait()
	return spawnReportError(strings.TrimPrefix(string(report), directoryEntered))
}

// runEnterDirectory is the child SpawnChildInDirectory starts. It becomes the
// command, or reports why it could not.
func runEnterDirectory() {
	reportFD, err := strconv.Atoi(os.Args[1])
	if err != nil {
		os.Exit(1)
	}
	directory, program, argv := os.Args[2], os.Args[3], os.Args[4:]
	// The report ends when the command starts.
	syscall.CloseOnExec(reportFD)
	report := os.NewFile(uintptr(reportFD), "enter directory report")
	if err := os.Chdir(directory); err != nil {
		reportSpawnFailure(report, err)
		os.Exit(1)
	}
	// This fails when the process that asked has ended. Nobody owns the command
	// then, so it must not run.
	if _, err := io.WriteString(report, directoryEntered); err != nil {
		os.Exit(1)
	}
	err = syscall.Exec(program, argv, os.Environ())
	reportSpawnFailure(report, &fs.PathError{Op: "fork/exec", Path: program, Err: err})
	os.Exit(1)
}
