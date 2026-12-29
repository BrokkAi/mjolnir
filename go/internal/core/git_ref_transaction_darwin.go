package core

import "golang.org/x/sys/unix"

// darwinSZOMB is the process status of a zombie (sys/proc.h SZOMB).
const darwinSZOMB = 5

func refLeaderExited(pid int) bool {
	info, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	return err == nil && info.Proc.P_stat == darwinSZOMB
}

func darwinRefProcess(info *unix.KinfoProc) refProcess {
	started := info.Proc.P_starttime
	return refProcess{
		parent: uint32(info.Eproc.Ppid),
		group:  uint32(info.Eproc.Pgid),
		start:  uint64(started.Sec)*1_000_000 + uint64(started.Usec),
	}
}

func lookupRefProcess(pid uint32) (refProcess, bool, error) {
	info, err := unix.SysctlKinfoProc("kern.proc.pid", int(pid))
	if err != nil || info.Proc.P_pid != int32(pid) || info.Proc.P_stat == darwinSZOMB {
		return refProcess{}, false, refHelperError(err)
	}
	return darwinRefProcess(info), true, nil
}

func liveRefProcesses() (map[uint32]refProcess, error) {
	processes, err := unix.SysctlKinfoProcSlice("kern.proc.all")
	if err != nil {
		return nil, err
	}
	live := make(map[uint32]refProcess, len(processes))
	for i := range processes {
		info := &processes[i]
		if info.Proc.P_pid > 0 && info.Proc.P_stat != darwinSZOMB {
			live[uint32(info.Proc.P_pid)] = darwinRefProcess(info)
		}
	}
	return live, nil
}

func (*targetChild) stopRefHelper(member WorkerIdentity) error {
	if match, err := liveRefHelper(member); err != nil || !match {
		return err
	}
	return refHelperError(unix.Kill(int(member.Pid), unix.SIGKILL))
}
