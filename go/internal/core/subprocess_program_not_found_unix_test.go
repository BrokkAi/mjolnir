//go:build unix

package core

import (
	"errors"
	"fmt"
	"io/fs"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// Only a command whose own program cannot be found is a missing program. A
// working directory that does not exist fails the same system call with the
// same "no such file or directory", and once SysProcAttr is set (macOS always,
// Linux for every owned group) Go does not tell the two apart, so SpawnChild
// asks the file system. The subprocess guard of CaptureUntilOwnerExits starts
// the command in another process, and its report says the same.
func TestSpawnChildSaysWhichPartOfACommandWasMissing(t *testing.T) {
	directory := t.TempDir()
	missingDirectory := filepath.Join(directory, "gone")
	for name, test := range map[string]struct {
		command func() *exec.Cmd
		missing bool
		chdir   bool
	}{
		"a program that is not on PATH":         {command: func() *exec.Cmd { return exec.Command("mj-test-no-such-command") }, missing: true},
		"a program given by a missing path":     {command: func() *exec.Cmd { return exec.Command(filepath.Join(directory, "absent")) }, missing: true},
		"a missing program in a directory":      {command: func() *exec.Cmd { return &exec.Cmd{Path: filepath.Join(directory, "absent"), Dir: directory} }, missing: true},
		"a program that exists, in no such dir": {command: func() *exec.Cmd { return &exec.Cmd{Path: "/bin/sh", Dir: missingDirectory} }, chdir: true},
		"a missing program in no such dir":      {command: func() *exec.Cmd { return &exec.Cmd{Path: filepath.Join(directory, "absent"), Dir: missingDirectory} }, chdir: true},
		// An earlier step's failure stored in Cmd.Err is that step's, not the
		// program's.
		"a failure the caller stored": {command: func() *exec.Cmd {
			return &exec.Cmd{Path: "/bin/sh", Err: fmt.Errorf("choose a connection: %w", &exec.Error{Name: "podman", Err: exec.ErrNotFound})}
		}},
		// A bare wrapped fs.ErrNotExist is not evidence either.
		"another missing file": {command: func() *exec.Cmd {
			return &exec.Cmd{Path: "/bin/sh", Err: fmt.Errorf("open login terminal: %w", fs.ErrNotExist)}
		}},
	} {
		for _, start := range []string{"SpawnChild", "SpawnChild in an owned group", "CaptureUntilOwnerExits"} {
			command := test.command()
			var err error
			switch start {
			case "CaptureUntilOwnerExits":
				// The guard starts the command in a process of its own and
				// reports the failure over a pipe.
				_, err = CaptureUntilOwnerExits(t.Context(), command, 1024)
				if err == nil {
					t.Errorf("%s (%s): started", name, start)
					continue
				}
			default:
				if start != "SpawnChild" {
					prepareOwnedGroup(command)
				}
				if err = SpawnChild(command); err == nil {
					_ = command.Process.Kill()
					_ = command.Wait()
					t.Errorf("%s (%s): started", name, start)
					continue
				}
			}
			if got := IsProgramNotFound(err); got != test.missing {
				t.Errorf("%s (%s): IsProgramNotFound(%v) = %t", name, start, err, got)
			}
			var chdir *fs.PathError
			switch {
			case !test.chdir:
			case start == "CaptureUntilOwnerExits":
				// Only the message and the error number cross the pipe.
				if !errors.Is(err, syscall.ENOENT) || !strings.Contains(err.Error(), "chdir "+missingDirectory+": ") {
					t.Errorf("%s (%s): %v does not name the missing directory", name, start, err)
				}
			case !errors.As(err, &chdir) || chdir.Op != "chdir" || chdir.Path != missingDirectory || chdir.Err != syscall.ENOENT:
				t.Errorf("%s (%s): %v does not name the missing directory", name, start, err)
			}
			if test.missing && !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, exec.ErrNotFound) {
				t.Errorf("%s (%s): %v lost its cause", name, start, err)
			}
		}
	}
}
