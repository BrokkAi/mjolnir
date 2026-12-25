//go:build unix

package core

import (
	"errors"
	"io/fs"
	"math"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// The guard relays the request, both outputs and the exit status. The request
// and each output are larger than a pipe's buffer and are not UTF-8.
func TestAGuardedCommandReportsWhatItWroteAndHowItEnded(t *testing.T) {
	big, argument := strings.Repeat("x", 100*1024)+"\xff", "\xfe"
	const write = `printf %s "$BIG$1" >&2; printf %s "$BIG$1"; `
	for end, status := range map[string]int{"exit 7": 7, "kill -9 $$": 128 + 9} {
		command := exec.Command("sh", "-c", write+end, "sh", argument)
		command.Env = []string{"PATH=/usr/bin:/bin", "BIG=" + big}
		output, err := CaptureUntilOwnerExits(t.Context(), command, math.MaxInt)
		if err != nil {
			t.Fatalf("%s: %v", end, err)
		}
		if want := big + argument; string(output.Stdout) != want || string(output.Stderr) != want {
			t.Fatalf("%s: read %d and %d bytes: %.200q", end, len(output.Stdout), len(output.Stderr), output.Stderr)
		}
		if output.Status.ExitCode() != status {
			t.Fatalf("%s: %s", end, output.Status)
		}
	}
}

// An empty environment stays empty: the guard's own would make every copy of
// this program that the command starts a guard.
func TestAGuardedCommandDoesNotGetTheGuardsEnvironment(t *testing.T) {
	command := exec.Command("/usr/bin/env")
	command.Env = []string{}
	output, err := CaptureUntilOwnerExits(t.Context(), command, math.MaxInt)
	if err != nil || !output.Status.Success() || len(output.Stdout) != 0 {
		t.Fatalf("%s: %q, %v", output.Status, output.Stdout, err)
	}
}

// The guard starts before the command, so a command that cannot start must
// take its guard with it.
func TestACommandThatCannotStartLeavesNoGuard(t *testing.T) {
	command := exec.Command(filepath.Join(t.TempDir(), "missing"))
	command.Dir = t.TempDir()
	if _, err := CaptureUntilOwnerExits(t.Context(), command, math.MaxInt); !errors.Is(err, fs.ErrNotExist) {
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

func TestReexecHelperEnvDisablesRaceExitSleep(t *testing.T) {
	t.Setenv("GORACE", "")
	if got, want := reexecHelperEnv("A=1"), []string{"GORACE=atexit_sleep_ms=0", "A=1"}; !slices.Equal(got, want) {
		t.Fatalf("unset GORACE: got %q, want %q", got, want)
	}
	t.Setenv("GORACE", "halt_on_error=1")
	if got, want := reexecHelperEnv("A=1"), []string{"GORACE=halt_on_error=1 atexit_sleep_ms=0", "A=1"}; !slices.Equal(got, want) {
		t.Fatalf("set GORACE: got %q, want %q", got, want)
	}
}
