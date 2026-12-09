//go:build unix

package main

import (
	"errors"
	"io"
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

// groupChild is a process in a group of its own, killed with its group when
// the test ends (Rust's ReapChild and process group guards).
//
// Nothing waits for it beside the decisions made here. It holds the write end
// of a pipe (the last of its ExtraFiles) for as long as it or a descendant
// lives, and the end of that pipe is how its exit is seen, so a process that
// has exited stays an unreaped zombie until a decision reaps it: its pid,
// which is its group's id, cannot be reused, and signalling the group is safe.
// A Wait running beside those decisions would free the pid first. All of them
// run under mu, so one owner decides whether the process is reaped.
type groupChild struct {
	command *exec.Cmd
	// exited is closed when the process and its descendants have closed the
	// pipe, which for a process that closed nothing by hand is when they are
	// all gone.
	exited chan struct{}

	mu     sync.Mutex
	reaped bool
	state  *os.ProcessState
}

// startGroup starts command in its own process group.
func startGroup(t testing.TB, command *exec.Cmd) *groupChild {
	t.Helper()
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	doneR, doneW, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe for %s: %v", command.Path, err)
	}
	command.ExtraFiles = append(command.ExtraFiles, doneW)
	err = core.SpawnChild(command)
	_ = doneW.Close()
	if err != nil {
		_ = doneR.Close()
		t.Fatalf("spawn %s: %v", command.Path, err)
	}
	group := &groupChild{command: command, exited: make(chan struct{})}
	go func() {
		_, _ = io.Copy(io.Discard, doneR)
		_ = doneR.Close()
		close(group.exited)
	}()
	t.Cleanup(group.killGroup)
	return group
}

func (g *groupChild) id() uint32 { return uint32(g.command.Process.Pid) }

// reapLocked reaps the process once. The caller holds mu, and has either seen
// exited close or signalled the group, so Wait returns promptly.
func (g *groupChild) reapLocked() {
	if g.reaped {
		return
	}
	_ = g.command.Wait()
	g.state = g.command.ProcessState
	g.reaped = true
}

// tryWait is the exit status when the process has exited, nil while it runs.
func (g *groupChild) tryWait() *os.ProcessState {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.reaped {
		return g.state
	}
	select {
	case <-g.exited:
		g.reapLocked()
		return g.state
	default:
		return nil
	}
}

// killGroup kills what is left of the group and reaps its leader. The group
// is signalled even when the leader has already exited, as long as nobody has
// reaped it: a child it started (git-upload-pack under git daemon, a hook's
// process) stays in the group and must not outlive the test. The leader is
// still a zombie then, so its group id is still its own. Once reaped, the
// group is not signalled: its id may belong to another process.
func (g *groupChild) killGroup() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.reaped {
		return
	}
	core.TerminateProcessGroup(int(g.id()), syscall.SIGKILL)
	g.reapLocked()
}
