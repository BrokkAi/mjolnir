// Port of mj-daemon/src/daemon/tests.rs, lines 657-710 (dmn-t, D1): the
// process liveness probes. The macOS-only process-group test is in
// daemon_tests_process_darwin_test.go.

package daemon

import (
	"io"
	"os/exec"
	"runtime"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/client"
)

// A process that has exited but has not been reaped still answers
// `kill(pid, 0)`. The daemon-specific probe may reap its own child;
// platform process tables do not all expose a reliable Zombie status.
func TestAProcessThatExitedButWasNotReapedCountsAsGone(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the Rust test is unix only")
	}
	child := exec.Command("true")
	if err := child.Start(); err != nil {
		t.Fatalf("spawn a process that exits immediately: %v", err)
	}
	pid := uint32(child.Process.Pid)

	deadline := time.Now().Add(5 * time.Second)
	gone := false
	for {
		if !client.DaemonProcessIsAlive(pid) {
			gone = true
			break
		}
		if !time.Now().Before(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !gone {
		t.Error("an exited but unreaped process was reported as running")
	}
	// `DaemonProcessIsAlive` performed the waitpid reap. This explicit wait
	// fails with ECHILD, which is harmless here and documents that no Child
	// is abandoned.
	_ = child.Wait()
}

func TestAttachmentLivenessProbeDoesNotReapChildren(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the Rust test is unix only")
	}
	child := exec.Command("true")
	stdout, err := child.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := child.Start(); err != nil {
		t.Fatalf("spawn a process that exits immediately: %v", err)
	}
	pid := uint32(child.Process.Pid)
	if _, err := io.ReadAll(stdout); err != nil {
		t.Fatalf("observe child exit: %v", err)
	}

	_ = client.ProcessIsAlive(pid)
	if err := child.Wait(); err != nil {
		t.Fatalf("attachment probe left child waitable: %v", err)
	}
	if !child.ProcessState.Success() {
		t.Fatalf("the child did not succeed: %v", child.ProcessState)
	}
}
