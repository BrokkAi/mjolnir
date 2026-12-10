//go:build windows

package core

import (
	"bytes"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

// targetsDescendantScript starts a Python process that starts a descendant
// holding the same stdout and stderr, writes the descendant's id to argv[1],
// and then either prints "hi" and exits 3 or, with argv[2] == "wait", waits.
const targetsDescendantScript = `import subprocess, sys, time
child = subprocess.Popen([sys.executable, "-c", "import time; time.sleep(300)"], stdout=sys.stdout, stderr=sys.stderr)
with open(sys.argv[1], "w") as pid:
    pid.write(str(child.pid))
if sys.argv[2] == "wait":
    time.sleep(300)
sys.stdout.buffer.write(b"hi\n")
sys.stdout.flush()
sys.exit(3)
`

// targetsDescendant waits for the id the script writes and opens the process,
// so its id cannot be reused before the test has seen it end.
func targetsDescendant(t *testing.T, pidFile string) windows.Handle {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		if text, err := os.ReadFile(pidFile); err == nil && len(text) > 0 {
			pid, err := strconv.Atoi(strings.TrimSpace(string(text)))
			if err != nil {
				t.Fatal(err)
			}
			handle, err := windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_TERMINATE, false, uint32(pid))
			if err != nil {
				t.Fatalf("open the descendant: %v", err)
			}
			t.Cleanup(func() {
				_ = windows.TerminateProcess(handle, 1)
				_ = windows.CloseHandle(handle)
			})
			return handle
		}
		if time.Now().After(deadline) {
			t.Fatal("the command did not start its descendant")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func targetsAwaitExit(t *testing.T, handle windows.Handle, failure string) {
	t.Helper()
	if event, err := windows.WaitForSingleObject(handle, 30_000); err != nil || event != windows.WAIT_OBJECT_0 {
		t.Fatalf("%s: %d, %v", failure, event, err)
	}
}

// A cancelled command's descendants end with it, as its process group's do
// on Unix, and the cancel returns although a descendant held the pipes: the
// command and what it starts share a job object.
func TestCancellingACommandStopsADescendantThatHoldsItsPipes(t *testing.T) {
	for _, streamed := range []bool{false, true} {
		pidFile := filepath.Join(t.TempDir(), "descendant")
		command := NewCommandSpec("python3", []string{"-c", targetsDescendantScript, pidFile, "wait"})
		cancelled := &atomic.Bool{}
		executor := NewCancellableProcessExecutor(cancelled)
		result := make(chan error, 1)
		go func() {
			var err error
			if streamed {
				_, err = executor.ExecuteWithStdin(&command, bytes.NewReader([]byte("input")))
			} else {
				_, err = executor.Execute(&command)
			}
			result <- err
		}()
		descendant := targetsDescendant(t, pidFile)
		cancelled.Store(true)
		select {
		case err := <-result:
			if err == nil || !strings.Contains(err.Error(), "operation cancelled") {
				t.Fatalf("streamed=%v: %v", streamed, err)
			}
		case <-time.After(30 * time.Second):
			t.Fatalf("streamed=%v: the cancelled command did not return", streamed)
		}
		targetsAwaitExit(t, descendant, "the descendant outlived the cancelled command")
	}
}

// A command completes when its leader exits, although a descendant still
// holds its pipes, and the descendant does not outlive it.
func TestCommandsCompleteAtLeaderExitWhenADescendantHoldsThePipesOnWindows(t *testing.T) {
	for _, streamed := range []bool{false, true} {
		pidFile := filepath.Join(t.TempDir(), "descendant")
		command := NewCommandSpec("python3", []string{"-c", targetsDescendantScript, pidFile, "exit"})
		executor := CancellableProcessExecutorWithTimeout(60 * time.Second)
		type finished struct {
			output CommandOutput
			err    error
		}
		result := make(chan finished, 1)
		started := time.Now()
		go func() {
			var outcome finished
			if streamed {
				outcome.output, outcome.err = executor.ExecuteWithStdin(&command, bytes.NewReader([]byte("input")))
			} else {
				outcome.output, outcome.err = executor.Execute(&command)
			}
			result <- outcome
		}()
		descendant := targetsDescendant(t, pidFile)
		var outcome finished
		select {
		case outcome = <-result:
		case <-time.After(30 * time.Second):
			t.Fatalf("streamed=%v: the command did not complete at its leader's exit", streamed)
		}
		if outcome.err != nil {
			t.Fatalf("streamed=%v: %v", streamed, outcome.err)
		}
		if elapsed := time.Since(started); elapsed >= 20*time.Second {
			t.Fatalf("streamed=%v took %v", streamed, elapsed)
		}
		if outcome.output.Status != 3 || string(outcome.output.Stdout) != "hi\n" {
			t.Fatalf("streamed=%v: status %d stdout %q", streamed, outcome.output.Status, outcome.output.Stdout)
		}
		targetsAwaitExit(t, descendant, "the completed command left its descendant running")
	}
}
