//go:build unix

// Port of the Unix parts of mj-core/src/targets.rs.

package core

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"os/exec"
	"syscall"
)

// targetsSetProcessGroup starts the child in a process group of its own, so
// cancellation can kill the whole group (Rust: process_group(0)). A child
// started without a terminal gets a session of its own instead, which is
// also a process group whose ID is the child's PID.
func targetsSetProcessGroup(process *exec.Cmd, withoutTerminal bool) {
	if process.SysProcAttr == nil {
		process.SysProcAttr = &syscall.SysProcAttr{}
	}
	if withoutTerminal {
		process.SysProcAttr.Setsid = true
		return
	}
	process.SysProcAttr.Setpgid = true
	process.SysProcAttr.Pgid = 0
}

// targetsKillChild kills a cancelled command: only its leader when its
// children are preserved, otherwise its whole process group.
func targetsKillChild(child *targetChild, preserveChildren bool) {
	if preserveChildren {
		if err := child.process.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
			slog.Warn("could not terminate cancelled command", "pid", child.pid(), "error", err)
		}
		return
	}
	if err := SignalProcessGroup(child.pid(), syscall.SIGKILL); err != nil {
		// A group that is already gone is the wanted outcome, not a failure.
		slog.Warn("could not terminate cancelled command process group", "pid", child.pid(), "error", err)
	}
}

// targetTree is nothing on Unix: a target child leads its own process group
// (targetsSetProcessGroup), which holds what it starts.
type targetTree struct{}

func startTargetProcess(process *exec.Cmd, _ bool, isCancelled func() bool) (targetTree, error) {
	if process.Dir == "" {
		return targetTree{}, SpawnChild(process)
	}
	// A helper process enters the working directory, such as an account's
	// home, so one on a file system that does not answer cannot stop this
	// process (#2617), and a cancelled start stops waiting for it.
	ctx, stop := ContextCancelledWhen(context.Background(), isCancelled)
	defer stop()
	if err := SpawnChildInDirectory(ctx, process); err != nil {
		if ctx.Err() != nil {
			return targetTree{}, ErrOperationCancelled
		}
		return targetTree{}, err
	}
	return targetTree{}, nil
}

// outputPipe is the pipe a target child writes its output to.
func outputPipe() (read, write *os.File, err error) { return os.Pipe() }

// killTree stops the command's process group.
func (c *targetChild) killTree() { NewProcessGroupGuard(c.pid()).Kill() }

// releaseTree stops what is left of the process group once the command is
// done with.
func (c *targetChild) releaseTree() { NewProcessGroupGuard(c.pid()).Close() }
