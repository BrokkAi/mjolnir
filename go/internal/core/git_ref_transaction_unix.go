//go:build unix

package core

import (
	"errors"
	"log/slog"
	"syscall"
	"time"
)

// Leave the leader unreaped until the last group operation. If the exit
// watch fails, a zombie still confirms exit with the group ID pinned.
func (c *targetChild) watchRefExit() {
	if err := WaitForExitWithoutReaping(c.pid()); err != nil {
		slog.Warn("cannot watch Git exit, polling process status", "error", err)
		for !refLeaderExited(c.pid()) {
			time.Sleep(refProcessPoll)
		}
	}
	close(c.exited)
}

func (c *targetChild) finishRefExit() {
	c.releaseTree()
	c.reap()
}

func refHelperError(err error) error {
	if errors.Is(err, syscall.ESRCH) {
		return nil
	}
	return err
}
