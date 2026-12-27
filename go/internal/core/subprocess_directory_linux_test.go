package core

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// A command started in its directory by SpawnChildInDirectory is the process
// SpawnChild would have started, down to what a failed start is.
func TestSpawnChildInDirectoryStartsTheSameCommandAsSpawnChild(t *testing.T) {
	directory := t.TempDir()
	t.Setenv("MJ_TEST_INHERITED", "yes")
	file := filepath.Join(directory, "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/bin/sh", filepath.Join(directory, "shell")); err != nil {
		t.Fatal(err)
	}
	const describe = `
[ "$$" = "$(ps -o pgid= -p $$ | tr -d ' ')" ] && echo leads its group
pwd -P; cat; printf '%s\n' "$0" "$@"; ls /dev/fd/ | wc -l; ulimit -n; trap; env | sort; echo problem >&2; `
	big := strings.Repeat("x", 100*1024)
	for name, command := range map[string]func() *exec.Cmd{
		"exits":       func() *exec.Cmd { return exec.Command("/bin/sh", "-c", describe+"exit 7", "", "a b\xff", "") },
		"is killed":   func() *exec.Cmd { return exec.Command("/bin/sh", "-c", describe+"kill -9 $$") },
		"is relative": func() *exec.Cmd { return exec.Command("./shell", "-c", describe) },
		"has no env":  func() *exec.Cmd { c := exec.Command("/usr/bin/env"); c.Env = []string{}; return c },
		"has own env": func() *exec.Cmd { c := exec.Command("/usr/bin/env"); c.Env = []string{"A=\xfe", "A=" + big}; return c },
		"has a big env": func() *exec.Cmd {
			c := exec.Command("/usr/bin/env")
			c.Env = []string{"A=" + big, "B=" + big}
			return c
		},
		"has a NUL in its env": func() *exec.Cmd {
			c := exec.Command("/usr/bin/env")
			c.Env = []string{"A=1", "B=\x002"}
			return c
		},
		"configures Go": func() *exec.Cmd {
			c := exec.Command("/bin/sh", "-c", "env")
			c.Env = []string{"GODEBUG=inittrace=1"}
			return c
		},
		"is missing":  func() *exec.Cmd { return exec.Command(filepath.Join(directory, "missing")) },
		"is no file":  func() *exec.Cmd { return exec.Command(directory) },
		"nowhere":     func() *exec.Cmd { c := exec.Command("/bin/sh"); c.Dir = filepath.Join(directory, "gone"); return c },
		"in a file":   func() *exec.Cmd { c := exec.Command("/bin/sh"); c.Dir = file; return c },
		"not on PATH": func() *exec.Cmd { return exec.Command("mj-test-no-such-command") },
	} {
		run := func(start func(*exec.Cmd) error) string {
			command := command()
			if command.Dir == "" {
				command.Dir = directory
			}
			prepareOwnedGroup(command)
			var stdout, stderr strings.Builder
			command.Stdin, command.Stdout, command.Stderr = strings.NewReader(big), &stdout, &stderr
			if err := start(command); err != nil {
				var errno syscall.Errno
				errors.As(err, &errno)
				return fmt.Sprintf("errno %d, no command %t, program missing %t", errno, errors.Is(err, exec.ErrNotFound), IsProgramNotFound(err))
			}
			_ = command.Wait()
			return command.ProcessState.String() + "\n" + stdout.String() + stderr.String()
		}
		want := run(SpawnChild)
		got := run(func(command *exec.Cmd) error { return SpawnChildInDirectory(context.Background(), command) })
		if got != want {
			t.Errorf("a command that %s:\n%.3000s\nwant\n%.3000s", name, got, want)
		}
		// Only a program that cannot be found is a missing program: not a
		// working directory that is gone or is no directory, nor a program
		// that is no file.
		if missing := strings.HasSuffix(want, "program missing true"); missing != (name == "is missing" || name == "not on PATH") {
			t.Errorf("a command that %s: %q", name, want)
		}
	}
}
