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
		return refHelperError(err)
	}
	defer unix.Close(fd) //nolint:errcheck // pidfd
	stat, found, err := ReadProcStat(member.Pid)
	if err != nil || !found || stat.Start != member.Start || stat.Pgrp != uint32(c.pid()) {
		return err
	}
	return refHelperError(unix.PidfdSendSignal(fd, unix.SIGKILL, nil, 0))
}
