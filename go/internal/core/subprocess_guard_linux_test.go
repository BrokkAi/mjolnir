package core

import (
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// A path on Linux is bytes, not text. Darwin refuses such a name.
func TestAGuardedCommandKeepsAPathThatIsNotUTF8(t *testing.T) {
	directory := filepath.Join(t.TempDir(), "data\xff")
	if err := os.Mkdir(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	program := filepath.Join(directory, "shell\xfe")
	if err := os.Symlink("/bin/sh", program); err != nil {
		t.Fatal(err)
	}
	command := exec.Command(program, "-c", "pwd -P")
	command.Dir = directory
	output, err := CaptureUntilOwnerExits(t.Context(), command, math.MaxInt)
	if err != nil || strings.TrimSuffix(string(output.Stdout), "\n") != directory {
		t.Fatalf("ran in %q, not %q: %v", output.Stdout, directory, err)
	}
}

// The guard adopts every orphan of the command, and must not wait for one that
// left the group, even one that keeps the output open: nothing ends it.
func TestAGuardDoesNotWaitForADescendantThatLeftTheGroup(t *testing.T) {
	report := filepath.Join(t.TempDir(), "escaped")
	command := exec.Command("sh", "-c", `
setsid sh -c 'echo $$ > "$1.new"; mv "$1.new" "$1"; exec sleep 300' sh "$1" &
while [ ! -e "$1" ]; do sleep 0.01; done`, "sh", report)
	ended := make(chan error, 1)
	go func() {
		_, err := CaptureUntilOwnerExits(t.Context(), command, math.MaxInt)
		ended <- err
	}()
	select {
	case err := <-ended:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(30 * time.Second):
		t.Error("the guard still waits")
	}
	text, err := os.ReadFile(report)
	if err != nil {
		t.Fatal(err)
	}
	escaped, err := strconv.Atoi(strings.TrimSpace(string(text)))
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Kill(escaped, 0); err != nil {
		t.Fatalf("the descendant did not outlive the command: %v", err)
	}
	t.Cleanup(func() { _ = syscall.Kill(escaped, syscall.SIGKILL) })
}
