//go:build unix

package core

import (
	"errors"
	"io/fs"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The guard relays the request, both outputs and the exit status. The request
// and each output are larger than a pipe's buffer.
func TestAGuardedCommandReportsWhatItWroteAndHowItEnded(t *testing.T) {
	big := strings.Repeat("x", 100*1024)
	for script, status := range map[string]int{
		`printf %s "$BIG" >&2; printf %s "$BIG"; exit 7`:     7,
		`printf %s "$BIG" >&2; printf %s "$BIG"; kill -9 $$`: 128 + 9,
	} {
		command := exec.Command("sh", "-c", script)
		command.Env = []string{"PATH=/usr/bin:/bin", "BIG=" + big}
		output, err := CaptureUntilOwnerExits(t.Context(), command)
		if err != nil {
			t.Fatalf("%s: %v", script, err)
		}
		if string(output.Stdout) != big || string(output.Stderr) != big {
			t.Fatalf("%s: read %d and %d bytes: %.200s", script, len(output.Stdout), len(output.Stderr), output.Stderr)
		}
		if output.Status.ExitCode() != status {
			t.Fatalf("%s: %s", script, output.Status)
		}
	}
}

// The guard starts before the command, so a command that cannot start must
// take its guard with it.
func TestACommandThatCannotStartLeavesNoGuard(t *testing.T) {
	command := exec.Command(filepath.Join(t.TempDir(), "missing"))
	command.Dir = t.TempDir()
	if _, err := CaptureUntilOwnerExits(t.Context(), command); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("error = %v", err)
	}
	running, err := exec.Command("ps", "-A", "-ww", "-o", "args=").Output()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(running), command.Dir) {
		t.Fatalf("the guard is still there:\n%s", running)
	}
}
