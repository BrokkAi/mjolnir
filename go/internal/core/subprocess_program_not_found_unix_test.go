//go:build unix

package core

import (
	"errors"
	"fmt"
	"io/fs"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
)

// Only a command whose own program cannot be found is a missing program. A
// working directory that does not exist fails the same system call with the
// same "no such file or directory", and once SysProcAttr is set (macOS always,
// Linux for every owned group) Go does not tell the two apart, so SpawnChild
// asks the file system.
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
		for _, owned := range []bool{false, true} {
			command := test.command()
			if owned {
				prepareOwnedGroup(command)
			}
			err := SpawnChild(command)
			if err == nil {
				_ = command.Process.Kill()
				_ = command.Wait()
				t.Errorf("%s (owned group %t): started", name, owned)
				continue
			}
			if got := IsProgramNotFound(err); got != test.missing {
				t.Errorf("%s (owned group %t): IsProgramNotFound(%v) = %t", name, owned, err, got)
			}
			var chdir *fs.PathError
			if test.chdir && (!errors.As(err, &chdir) || chdir.Op != "chdir" || chdir.Path != missingDirectory || chdir.Err != syscall.ENOENT) {
				t.Errorf("%s (owned group %t): %v does not name the missing directory", name, owned, err)
			}
			if test.missing && !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, exec.ErrNotFound) {
				t.Errorf("%s (owned group %t): %v lost its cause", name, owned, err)
			}
		}
	}
}
