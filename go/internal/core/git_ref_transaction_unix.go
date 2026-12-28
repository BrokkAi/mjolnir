//go:build unix

package core

import (
	"errors"
	"log/slog"
	"slices"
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

// Only live processes enter the table. A launcher can start Git in its
// own session, and a hook can do the same after Git takes its locks.
type refProcess struct {
	parent, group uint32
	start         uint64
}

type refProcessTree struct {
	group uint32
	live  map[uint32]refProcess
}

func (c *targetChild) refMembers(owners []WorkerIdentity) ([]WorkerIdentity, error) {
	live, err := liveRefProcesses()
	if err != nil {
		return nil, err
	}
	tree := refProcessTree{group: uint32(c.pid()), live: live}
	var members []WorkerIdentity
	var first error
	for pid, process := range live {
		path := tree.path(pid)
		member := WorkerIdentity{Pid: pid, Start: process.start}
		if path == nil || slices.Contains(owners, member) {
			continue
		}
		// At admission, record all owners. During cancellation, verify
		// every helper before stopping any. Stopping a parent can erase
		// the only link between Git and a child in another session.
		if owners != nil {
			match, err := tree.matchesRefHelper(path)
			if err != nil && first == nil {
				first = err
			}
			if !match {
				continue
			}
		}
		members = append(members, member)
	}
	return members, first
}

// path follows live parents to the pinned process group. A chain longer
// than the table necessarily revisits a PID.
func (tree refProcessTree) path(pid uint32) []uint32 {
	var path []uint32
	for len(path) < len(tree.live) {
		process, ok := tree.live[pid]
		if !ok {
			return nil
		}
		path = append(path, pid)
		if process.group == tree.group {
			return path
		}
		parent, ok := tree.live[process.parent]
		if !ok || parent.start > process.start {
			return nil
		}
		pid = process.parent
	}
	return nil
}

// Recheck every link against the scan, ending with the candidate itself.
func (tree refProcessTree) matchesRefHelper(path []uint32) (bool, error) {
	for i := len(path) - 1; i >= 0; i-- {
		pid := path[i]
		if current, found, err := lookupRefProcess(pid); err != nil || !found || current != tree.live[pid] {
			return false, err
		}
	}
	return true, nil
}

// Once verified, a helper remains ours even if its parent exits or it
// changes groups. Check only that the PID still names the same process.
func liveRefHelper(member WorkerIdentity) (bool, error) {
	current, found, err := lookupRefProcess(member.Pid)
	return found && current.start == member.Start, err
}
