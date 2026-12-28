//go:build darwin

// Port of mj-core/src/subprocess.rs: the macOS parts (the descriptor
// listing and kern.maxfilesperproc).

package core

import "golang.org/x/sys/unix"

// ProcessIsZombie reports whether a non-child process has exited but not yet
// been reaped (see the Linux version for why this matters). On macOS this
// asks the kernel for the one process's state. The Rust build's process
// table library cannot be used: its lookups skip zombies, so it reports an
// exited, unreaped process as absent rather than as a zombie, and
// `kill(pid, 0)` then calls it alive forever.
//
// The kernel's process table, read by `kern.proc.pid`, includes zombies;
// Rust reads the same state through proc_pidinfo's PROC_PIDTBSDINFO.
func ProcessIsZombie(pid uint32) bool {
	if pid > 1<<31-1 {
		return false
	}
	info, err := unix.SysctlKinfoProc("kern.proc.pid", int(pid))
	if err != nil || info == nil || info.Proc.P_pid != int32(pid) {
		return false
	}
	return info.Proc.P_stat == darwinSZOMB
}

// markRangeCloexec has no macOS equivalent of Linux's close_range.
func markRangeCloexec() bool { return false }

// markListedDescriptorsCloexec marks the descriptors /dev/fd lists for this
// process. Rust reads proc_pidinfo because it runs after fork, where
// opendir is not safe; the Go intermediate is an ordinary process.
func markListedDescriptorsCloexec() bool {
	return markListedDescriptors("/dev/fd")
}

// openFileLimitTarget is the soft limit to ask for given the hard limit.
// macOS reports an unlimited hard limit but refuses a soft limit above
// kern.maxfilesperproc; Go's runtime applies the same ceiling.
func openFileLimitTarget(hard uint64) (uint64, error) {
	perProcess, err := unix.SysctlUint32("kern.maxfilesperproc")
	if err != nil {
		return 0, err
	}
	return min(hard, uint64(perProcess)), nil
}

// blockSIGTTOU ignores SIGTTOU until the returned function restores it.
func blockSIGTTOU() func() { return blockSIGTTOUByIgnoring() }
