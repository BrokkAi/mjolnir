//go:build unix

package core

import (
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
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

// The owner exits without cleanup. The command never reads stdin, so only
// the guard can stop it when the owner goes away.
func TestGuardStopsPipedChildOnOwnerExit(t *testing.T) {
	const marker = "MJ_TEST_PIPE_OWNER"
	if dir := os.Getenv(marker); dir != "" {
		command := exec.Command("sh", "-c", "echo $$; exec sleep 300")
		command.Dir = dir
		child, err := SupervisedPipeChildSpawnUntilOwnerExits(command)
		if err != nil {
			t.Fatal(err)
		}
		var pid int
		if _, err := fmt.Fscanln(child.TakeStdout(), &pid); err != nil {
			t.Fatal(err)
		}
		fmt.Println(pid)
		return
	}

	owner := exec.Command(RunningProgram(), "-test.run=^"+t.Name()+"$")
	owner.Env = append(os.Environ(), marker+"="+t.TempDir())
	output, err := owner.CombinedOutput()
	if err != nil {
		t.Fatalf("owner: %v: %s", err, output)
	}
	var pid uint32
	if _, err := fmt.Sscanln(string(output), &pid); err != nil {
		t.Fatalf("child PID: %v: %s", err, output)
	}
	for deadline := time.Now().Add(10 * time.Second); ProcessIsAlive(pid); {
		if time.Now().After(deadline) {
			t.Fatalf("child %d survived its owner", pid)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
