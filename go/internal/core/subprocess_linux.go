//go:build linux

// Port of mj-core/src/subprocess.rs: the Linux parts (pidfd exit watches,
// close_range, /proc/self/fd and fs.nr_open).

package core

import (
	"errors"
	"os"
	"runtime"
	"strconv"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// NewExitWatch must be called before the child is reaped, so the pid cannot
// be reused.
func NewExitWatch(process *os.Process) *ExitWatch {
	fd, err := unix.PidfdOpen(process.Pid, 0)
	if err != nil {
		fd = -1
	}
	return &ExitWatch{pidfd: fd}
}

// ProcessIsZombie reports whether a non-child process has exited but not yet
// been reaped.
//
// A zombie still answers `kill(pid, 0)`, because its process-table entry
// survives until its parent waits for it — so an existence probe alone calls
// it alive forever and anything waiting for it to leave waits forever. That
// is exactly the shape of `mj daemon restart` refusing to restart a daemon
// that had already stopped: spawning detached used to leave the daemon a
// child of a long-lived Mjolnir process that never reaped it. It now
// double-forks, so the daemon is init's to reap, but any other unreaped child
// of this process would look the same, and the check stays cheap.
//
// Treating a zombie as gone is also safe in the direction that matters: a
// zombie's PID cannot be reused until it is reaped, so nothing else can be
// occupying that number while this returns true.
//
// A daemon whose leader thread has exited while its other threads still run
// and hold its socket and store lock is not a zombie yet (core.ProcStat's
// Zombie).
//
// On Linux this reads the one `/proc/<pid>/stat` file, not a scan of every
// process: this probe runs every 250 ms while an upgrade waits on an older
// daemon.
func ProcessIsZombie(pid uint32) bool {
	stat, found, err := ReadProcStat(pid)
	return err == nil && found && stat.Zombie()
}

// Wait sleeps up to timeout, returning early once the child exits. Returns
// whether the child may have exited.
func (w *ExitWatch) Wait(timeout time.Duration) bool {
	if w.pidfd >= 0 {
		deadline := time.Now().Add(timeout)
		for {
			remaining := max(time.Until(deadline), 0)
			millis := int(min(remaining.Milliseconds(), int64(^uint32(0)>>1)))
			poll := []unix.PollFd{{Fd: int32(w.pidfd), Events: unix.POLLIN}}
			ready, err := unix.Poll(poll, millis)
			if err == nil {
				return ready != 0
			}
			if errors.Is(err, unix.EINTR) {
				// A handled signal: keep waiting for the rest of the time.
				continue
			}
			// A poll refused outright (for example by a syscall filter) keeps
			// the plain pace and reports a possible exit, so the caller reaps
			// instead of spinning on a descriptor it cannot use.
			time.Sleep(max(time.Until(deadline), 0))
			return true
		}
	}
	if timeout > 0 {
		time.Sleep(timeout)
	}
	return true
}

// Close releases the pidfd.
func (w *ExitWatch) Close() {
	if w.pidfd >= 0 {
		_ = unix.Close(w.pidfd)
		w.pidfd = -1
	}
}

// markRangeCloexec marks the whole range in one close_range call (Linux
// 5.11+). Older kernels reject it.
func markRangeCloexec() bool {
	return unix.CloseRange(3, ^uint(0), unix.CLOSE_RANGE_CLOEXEC) == nil
}

// markListedDescriptorsCloexec marks the descriptors the kernel lists for
// this process, and only those. Returns false when the listing was
// unavailable, so the caller must scan by number instead.
func markListedDescriptorsCloexec() bool {
	return markListedDescriptors("/proc/self/fd")
}

// openFileLimitTarget is the soft limit to ask for given the hard limit.
// Linux refuses anything above fs.nr_open, which is what an unlimited hard
// limit really means there.
func openFileLimitTarget(hard uint64) (uint64, error) {
	if hard != rlimitInfinity {
		return hard, nil
	}
	text, err := os.ReadFile("/proc/sys/fs/nr_open")
	if err != nil {
		return 0, err
	}
	return strconv.ParseUint(strings.TrimSpace(string(text)), 10, 64)
}

// blockSIGTTOU blocks SIGTTOU on this thread until the returned function
// restores the thread's mask.
func blockSIGTTOU() func() {
	runtime.LockOSThread()
	var blocked, previous unix.Sigset_t
	bits := uint(unsafe.Sizeof(blocked.Val[0]) * 8)
	signal := uint(unix.SIGTTOU) - 1
	blocked.Val[signal/bits] |= 1 << (signal % bits)
	if err := unix.PthreadSigmask(unix.SIG_BLOCK, &blocked, &previous); err != nil {
		runtime.UnlockOSThread()
		return blockSIGTTOUByIgnoring()
	}
	return func() {
		_ = unix.PthreadSigmask(unix.SIG_SETMASK, &previous, nil)
		runtime.UnlockOSThread()
	}
}
