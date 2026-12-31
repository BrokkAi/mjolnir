//go:build windows

// Port of mj-targets/src/streamed_child.rs: Windows has no process group to
// set (Rust sets one only under `cfg(unix)`).

package targets

import (
	"errors"
	"os"
	"os/exec"
	"syscall"

	"golang.org/x/sys/windows"
)

func setProxyProcessGroup(*exec.Cmd) {}

// killProxyProcess kills the proxy's process. TerminateProcess refuses a
// process that is already terminating, or that has terminated and that Wait
// has not reaped yet, with ERROR_ACCESS_DENIED. Nothing else refuses it here:
// os.Process.Kill opened the termination handle from the one CreateProcess
// returned for this child. Once Wait has reaped the process, Kill answers
// EINVAL: on Windows os.Process.Wait releases the process (statusReleased)
// where Unix marks it done, and nothing else releases this one. Either way the
// process has ended or is ending, which is what os.ErrProcessDone says on Unix.
func killProxyProcess(process *os.Process) error {
	err := process.Kill()
	if errors.Is(err, syscall.EINVAL) {
		return os.ErrProcessDone
	}
	var syscallErr *os.SyscallError
	if errors.As(err, &syscallErr) && syscallErr.Syscall == "TerminateProcess" && errors.Is(syscallErr.Err, windows.ERROR_ACCESS_DENIED) {
		return os.ErrProcessDone
	}
	return err
}
