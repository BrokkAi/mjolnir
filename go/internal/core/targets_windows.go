//go:build windows

// Port of the Windows parts of mj-core/src/targets.rs.

package core

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"

	"golang.org/x/sys/windows"
)

// targetsSetProcessGroup does nothing on Windows: process groups are a Unix
// feature. A target child's tree lives in a job object instead
// (startTargetProcess).
func targetsSetProcessGroup(*exec.Cmd, bool) {}

// targetTree is the kill-on-close job object a target child was started in
// when its caller owns what it starts, the Windows counterpart of the Unix
// process group. Nothing else ties a Windows process to its descendants, so
// without the job a cancelled command's descendants would outlive it and
// keep its output pipes open.
type targetTree struct {
	job *OwnedJob
}

// startTargetProcess starts process; with ownTree it starts inside a job of
// its own before it runs, so nothing it starts escapes the job.
func startTargetProcess(process *exec.Cmd, ownTree bool, _ func() bool) (targetTree, error) {
	if !ownTree {
		return targetTree{}, SpawnChild(process)
	}
	job, err := SpawnChildInJob(process)
	if err != nil {
		return targetTree{}, err
	}
	return targetTree{job: job}, nil
}

// targetsKillChild kills a cancelled command: only its process when its
// children are preserved, otherwise everything in its job, the command's own
// process included. Killing that process again after its job would fail:
// TerminateProcess refuses a process that is already terminating.
func targetsKillChild(child *targetChild, preserveChildren bool) {
	if !preserveChildren && child.tree.job != nil {
		err := child.tree.job.Terminate(1)
		if err == nil {
			return
		}
		slog.Warn("could not terminate cancelled command's job", "pid", child.pid(), "error", err)
	}
	if err := child.process.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
		slog.Warn("could not terminate cancelled command", "pid", child.pid(), "error", err)
	}
}

// killTree stops everything in the command's job.
func (c *targetChild) killTree() {
	if c.tree.job == nil {
		return
	}
	if err := c.tree.job.Terminate(1); err != nil {
		slog.Warn("could not terminate a command's job", "pid", c.pid(), "error", err)
	}
}

// releaseTree closes the command's job, which stops what is left in it.
func (c *targetChild) releaseTree() {
	if c.tree.job != nil {
		c.tree.job.Close()
	}
}

// outputPipeBuffer is the room an output pipe has for output nobody has read
// yet: 64 KiB, as a Linux pipe has. With 0 every write depends on a read that
// waits at that moment, and Git's POSIX tools (the Cygwin runtime) are known
// not to handle such a pipe.
const outputPipeBuffer = 64 << 10

// outputPipe is a pipe for a target child's output. The child's end is an
// ordinary synchronous handle. This process's end is overlapped, so the
// runtime poller serves it and its reads take deadlines: an anonymous pipe's
// reads do not on Windows, and a reader blocked on one could not be stopped
// while a process that outlived the command (a preserved or detached child)
// holds the other end. It is a named pipe because only those can be
// overlapped. The name is random and the pipe has one instance, so once this
// process has opened the other end nobody else can.
func outputPipe() (read, write *os.File, err error) {
	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		return nil, nil, fmt.Errorf("name an output pipe: %w", err)
	}
	name := `\\.\pipe\mj-output-` + hex.EncodeToString(random[:])
	name16, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return nil, nil, err
	}
	server, err := windows.CreateNamedPipe(name16,
		windows.PIPE_ACCESS_INBOUND|windows.FILE_FLAG_OVERLAPPED|windows.FILE_FLAG_FIRST_PIPE_INSTANCE,
		windows.PIPE_TYPE_BYTE|windows.PIPE_READMODE_BYTE|windows.PIPE_WAIT|windows.PIPE_REJECT_REMOTE_CLIENTS,
		1, 0, outputPipeBuffer, 0, nil)
	if err != nil {
		return nil, nil, fmt.Errorf("create output pipe: %w", err)
	}
	client, err := windows.CreateFile(name16, windows.GENERIC_WRITE|windows.FILE_READ_ATTRIBUTES, 0, nil,
		windows.OPEN_EXISTING, 0, 0)
	if err != nil {
		_ = windows.CloseHandle(server)
		return nil, nil, fmt.Errorf("open output pipe: %w", err)
	}
	return os.NewFile(uintptr(server), name), os.NewFile(uintptr(client), name), nil
}
