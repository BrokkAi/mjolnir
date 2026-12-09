//go:build unix

package main

import (
	"errors"
	"os/exec"
	"strconv"
	"strings"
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
type groupChild struct {
	*child
}

// startGroup starts command in its own process group.
func startGroup(t testing.TB, command *exec.Cmd) *groupChild {
	t.Helper()
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := core.SpawnChild(command); err != nil {
		t.Fatalf("spawn %s: %v", command.Path, err)
	}
	started := &child{command: command, done: make(chan struct{})}
	go func() {
		_ = command.Wait()
		started.state = command.ProcessState
		close(started.done)
	}()
	group := &groupChild{started}
	t.Cleanup(group.killGroup)
	return group
}

// killGroup kills what is left of the group and reaps its leader. The group
// is signalled even when the leader has already exited: a child it started
// (git-upload-pack under git daemon) stays in the group and must not outlive
// the test. A group with no member left is already gone, which
// TerminateProcessGroup counts as success.
func (g *groupChild) killGroup() {
	core.TerminateProcessGroup(int(g.id()), syscall.SIGKILL)
	<-g.done
}
