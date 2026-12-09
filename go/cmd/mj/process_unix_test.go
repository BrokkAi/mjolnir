//go:build unix

package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// processExistsOnOtherPlatform is processExists where there is no /proc: the
// process answers signal 0, and `ps` does not report it as a zombie.
func processExistsOnOtherPlatform(pid uint32) bool {
	if err := syscall.Kill(int(pid), 0); err != nil && !errors.Is(err, syscall.EPERM) {
		return false
	}
	output, err := core.RunWithInput(exec.Command("ps", "-o", "stat=", "-p", strconv.FormatUint(uint64(pid), 10)), nil)
	if err != nil || !output.Status.Success() {
		return false
	}
	return !strings.HasPrefix(strings.TrimSpace(string(output.Stdout)), "Z")
}

// groupStatus is how a groupChild ended.
type groupStatus struct{ status syscall.WaitStatus }

func (s *groupStatus) Success() bool { return s.status.Exited() && s.status.ExitStatus() == 0 }

func (s *groupStatus) String() string {
	switch {
	case s.status.Exited():
		return fmt.Sprintf("exit status %d", s.status.ExitStatus())
	case s.status.Signaled():
		return "signal: " + s.status.Signal().String()
	default:
		return fmt.Sprintf("wait status %#x", uint32(s.status))
	}
}

// groupChild is a process in a group of its own, killed with its group when
// the test ends (Rust's ReapChild and process group guards).
//
// It is reaped by Wait4 under mu and nowhere else: no goroutine waits for it,
// so a process that has exited stays an unreaped zombie until tryWait or
// killGroup reaps it, and its pid, which is its group's id, cannot be reused
// before killGroup signals the group. Once reaped it is never signalled.
// os.Process is not used to wait or signal after the spawn, so the command's
// standard streams must be files (or nil): any other writer or reader makes
// exec start a copying goroutine that only Cmd.Wait stops.
type groupChild struct {
	command *exec.Cmd
	// pid is recorded at the spawn: os.Process.Release resets its own Pid.
	pid int

	mu     sync.Mutex
	reaped bool
	status *groupStatus
}

// startGroup starts command in its own process group.
func startGroup(t testing.TB, command *exec.Cmd) *groupChild {
	t.Helper()
	for name, stream := range map[string]any{"Stdin": command.Stdin, "Stdout": command.Stdout, "Stderr": command.Stderr} {
		if _, isFile := stream.(*os.File); stream != nil && !isFile {
			t.Fatalf("%s of %s is a %T: a group child's streams must be files", name, command.Path, stream)
		}
	}
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := core.SpawnChild(command); err != nil {
		t.Fatalf("spawn %s: %v", command.Path, err)
	}
	group := &groupChild{command: command, pid: command.Process.Pid}
	t.Cleanup(group.killGroup)
	return group
}

func (g *groupChild) id() uint32 { return uint32(g.pid) }

// finishReapLocked records the end of the process the caller just reaped.
func (g *groupChild) finishReapLocked(status syscall.WaitStatus) {
	g.reaped = true
	g.status = &groupStatus{status: status}
	_ = g.command.Process.Release()
}

// tryWait is the exit status when the process has exited, nil while it runs.
func (g *groupChild) tryWait() *groupStatus {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.reaped {
		return g.status
	}
	for {
		var status syscall.WaitStatus
		reaped, err := syscall.Wait4(g.pid, &status, syscall.WNOHANG, nil)
		switch {
		case errors.Is(err, syscall.EINTR):
			continue
		case err != nil:
			// mu makes this the only reaper, so the child cannot be gone.
			panic(fmt.Sprintf("wait4 %d: %v", g.pid, err))
		case reaped == 0:
			return nil
		}
		g.finishReapLocked(status)
		return g.status
	}
}

// killGroup kills what is left of the group and reaps its leader. The group
// is signalled even when the leader has already exited, as long as nobody has
// reaped it: a child it started (git-upload-pack under git daemon, a hook's
// process) stays in the group and must not outlive the test. The leader is
// still a zombie then, so its group id is still its own.
func (g *groupChild) killGroup() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.reaped {
		return
	}
	core.TerminateProcessGroup(g.pid, syscall.SIGKILL)
	for {
		var status syscall.WaitStatus
		_, err := syscall.Wait4(g.pid, &status, 0, nil)
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		if err != nil {
			panic(fmt.Sprintf("wait4 %d: %v", g.pid, err))
		}
		g.finishReapLocked(status)
		return
	}
}
