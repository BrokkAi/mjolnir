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

func lookupRefProcess(pid uint32) (refProcess, bool, error) {
	stat, found, err := ReadProcStat(pid)
	return refProcess{parent: stat.Ppid, group: stat.Pgrp, start: stat.Start}, found && !stat.Zombie(), err
}

func liveRefProcesses() (map[uint32]refProcess, error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil, err
	}
	live := make(map[uint32]refProcess)
	for _, entry := range entries {
		pid, err := strconv.ParseUint(entry.Name(), 10, 32)
		if err != nil {
			continue
		}
		// Processes outside our tree may be inaccessible. A missing
		// link cannot establish ownership of any of its descendants.
		if process, found, err := lookupRefProcess(uint32(pid)); err == nil && found {
			live[uint32(pid)] = process
		}
	}
	return live, nil
}

func (tree refProcessTree) stopRefHelper(member WorkerIdentity) error {
	fd, err := unix.PidfdOpen(int(member.Pid), 0)
	if err != nil {
		return tree.retryRefHelperByPID(member, err)
	}
	defer unix.Close(fd) //nolint:errcheck // pidfd
	if match, err := tree.matchesRefHelper(member); err != nil || !match {
		return err
	}
	if err := unix.PidfdSendSignal(fd, unix.SIGKILL, nil, 0); err != nil {
		return tree.retryRefHelperByPID(member, err)
	}
	return nil
}

// An older kernel or a syscall filter may deny either pidfd operation.
// Recheck birth and ownership immediately before the unpinned signal.
func (tree refProcessTree) retryRefHelperByPID(member WorkerIdentity, cause error) error {
	if cause != unix.ENOSYS && cause != unix.EPERM {
		return refHelperError(cause)
	}
	if match, err := tree.matchesRefHelper(member); err != nil || !match {
		return err
	}
	return refHelperError(unix.Kill(int(member.Pid), unix.SIGKILL))
}
