package core

import (
	"os"
	"strconv"

	"golang.org/x/sys/unix"
)

func refLeaderExited(pid int) bool {
	stat, found, err := ReadProcStat(uint32(pid))
	return err == nil && found && stat.Zombie()
}

func (c *targetChild) refMembers() ([]WorkerIdentity, error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil, err
	}
	var members []WorkerIdentity
	for _, entry := range entries {
		pid, err := strconv.ParseUint(entry.Name(), 10, 32)
		if err != nil {
			continue
		}
		group, err := unix.Getpgid(int(pid))
		if err != nil {
			if refHelperError(err) != nil {
				return nil, err
			}
			continue
		}
		if group != c.pid() {
			continue
		}
		stat, found, err := ReadProcStat(uint32(pid))
		if err != nil {
			return nil, err
		}
		if found && stat.Pgrp == uint32(c.pid()) && !stat.Zombie() {
			members = append(members, WorkerIdentity{Pid: uint32(pid), Start: stat.Start})
		}
	}
	return members, nil
}

func (c *targetChild) stopRefHelper(member WorkerIdentity) error {
	fd, err := unix.PidfdOpen(int(member.Pid), 0)
	if err != nil {
		return c.retryRefHelperByPID(member, err)
	}
	defer unix.Close(fd) //nolint:errcheck // pidfd
	if match, err := c.matchesRefHelper(member); err != nil || !match {
		return err
	}
	if err := unix.PidfdSendSignal(fd, unix.SIGKILL, nil, 0); err != nil {
		return c.retryRefHelperByPID(member, err)
	}
	return nil
}

// An older kernel or a syscall filter may deny either pidfd operation.
// Recheck birth and group immediately before the unpinned signal.
func (c *targetChild) retryRefHelperByPID(member WorkerIdentity, cause error) error {
	if cause != unix.ENOSYS && cause != unix.EPERM {
		return refHelperError(cause)
	}
	if match, err := c.matchesRefHelper(member); err != nil || !match {
		return err
	}
	return refHelperError(unix.Kill(int(member.Pid), unix.SIGKILL))
}

func (c *targetChild) matchesRefHelper(member WorkerIdentity) (bool, error) {
	stat, found, err := ReadProcStat(member.Pid)
	return found && stat.Start == member.Start && stat.Pgrp == uint32(c.pid()) && !stat.Zombie(), err
}
