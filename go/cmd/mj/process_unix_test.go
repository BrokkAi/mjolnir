//go:build unix

package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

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
// One rule owns the group: killAndReapLocked is the only place that reaps the
// leader, and it signals the group first. Until then the leader is at worst a
// zombie, so its pid, which is its group's id, stays reserved and the signal
// cannot reach another process, and nothing the leader started in its group
// outlives it. tryWait only asks, without reaping (leaderExited), whether the
// leader has exited. Nothing waits for the child in a goroutine, so the
// command's standard streams must be files (or nil): any other writer or
// reader makes exec start a copying goroutine that only Cmd.Wait stops.
// Everything runs under mu.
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

// killAndReapLocked kills the group, then reaps the leader. The caller holds
// mu and has not seen reaped.
func (g *groupChild) killAndReapLocked() {
	core.TerminateProcessGroup(g.pid, syscall.SIGKILL)
	for {
		var status syscall.WaitStatus
		_, err := syscall.Wait4(g.pid, &status, 0, nil)
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		if err != nil {
			// mu makes this the only reaper, so the child cannot be gone.
			panic(fmt.Sprintf("wait4 %d: %v", g.pid, err))
		}
		g.reaped = true
		g.status = &groupStatus{status: status}
		_ = g.command.Process.Release()
		return
	}
}

// tryWait is the exit status when the leader has exited, nil while it runs.
// Seeing the exit ends the group: what the leader started in it is killed
// before the leader is reaped.
func (g *groupChild) tryWait() *groupStatus {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.reaped {
		return g.status
	}
	if !leaderExited(g.pid) {
		return nil
	}
	g.killAndReapLocked()
	return g.status
}

// killGroup kills what is left of the group and reaps its leader, whether or
// not the leader has exited.
func (g *groupChild) killGroup() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.reaped {
		g.killAndReapLocked()
	}
}

// A leader that exits while what it started in its group still runs (git
// daemon and the git-upload-pack it forked) must not leave that behind once
// tryWait has seen the exit.
func TestGroupChildKillsTheGroupWhenItsLeaderHasExited(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "descendant.pid")
	leader := startGroup(t, newCommand("sh", "-c", `sleep 300 & printf '%d\n' "$!" > "$1.tmp" && mv "$1.tmp" "$1"; exit 0`, "sh", pidFile))
	var descendant uint32
	waitUntil(t, time.Now().Add(10*time.Second), 10*time.Millisecond, func() bool {
		body, err := os.ReadFile(pidFile)
		pid, parseErr := strconv.ParseUint(strings.TrimSpace(string(body)), 10, 32)
		descendant = uint32(pid)
		return err == nil && parseErr == nil && pid > 0
	}, "the leader did not start its descendant")
	if !processExists(descendant) {
		t.Fatal("the descendant is not running before the leader's exit is seen")
	}
	var status *groupStatus
	waitUntil(t, time.Now().Add(10*time.Second), 10*time.Millisecond, func() bool {
		status = leader.tryWait()
		return status != nil
	}, "the leader did not exit")
	if !status.Success() {
		t.Fatalf("the leader's own status was lost: %s", status)
	}
	waitUntil(t, time.Now().Add(10*time.Second), 10*time.Millisecond, func() bool { return !processExists(descendant) },
		"the descendant outlived the leader's exit being seen")
}
