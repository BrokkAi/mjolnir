// Port of mj-daemon/src/daemon/tests.rs, lines 1126-1149 (dmn-t, D1): the
// macOS-only process-group probe (the Rust test is `#[cfg(target_os = "macos")]`).

//go:build darwin

package daemon

import (
	"io"
	"os/exec"
	"syscall"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/client"
)

func TestZombieOnlyDaemonGroupCountsAsGone(t *testing.T) {
	child := exec.Command("true")
	child.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	stdout, err := child.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := child.Start(); err != nil {
		t.Fatalf("spawn process-group leader that exits immediately: %v", err)
	}
	pid := child.Process.Pid
	if _, err := io.ReadAll(stdout); err != nil {
		t.Fatalf("observe child exit: %v", err)
	}

	if client.OwnedDaemonGroupIsAlive(pid) {
		t.Error("a process group holding only a zombie leader counts as alive")
	}
	if err := child.Wait(); err != nil {
		t.Fatalf("reap process-group leader: %v", err)
	}
}
