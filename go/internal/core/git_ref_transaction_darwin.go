package core

import "golang.org/x/sys/unix"

func refLeaderExited(pid int) bool {
	info, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	return err == nil && info.Proc.P_stat == darwinSZOMB
}

func (c *targetChild) refMembers() ([]WorkerIdentity, error) {
	processes, err := unix.SysctlKinfoProcSlice("kern.proc.all")
	if err != nil {
		return nil, err
	}
	var members []WorkerIdentity
	for _, info := range processes {
		if info.Eproc.Pgid == int32(c.pid()) && info.Proc.P_stat != darwinSZOMB {
			started := info.Proc.P_starttime
			members = append(members, WorkerIdentity{Pid: uint32(info.Proc.P_pid), Start: uint64(started.Sec)*1_000_000 + uint64(started.Usec)})
		}
	}
	return members, nil
}

func (c *targetChild) stopRefHelper(member WorkerIdentity) error {
	pid := int(member.Pid)
	group, err := unix.Getpgid(pid)
	if err != nil || group != c.pid() {
		return refHelperError(err)
	}
	if alive, err := member.IsAlive(); err != nil || !alive {
		return err
	}
	return refHelperError(unix.Kill(pid, unix.SIGKILL))
}
