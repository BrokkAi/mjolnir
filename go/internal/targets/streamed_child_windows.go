//go:build windows

// Port of mj-targets/src/streamed_child.rs: Windows has no process group to
// set (Rust sets one only under `cfg(unix)`).

package targets

import (
	"errors"
	"os"
	"os/exec"

	"golang.org/x/sys/windows"
)

func setProxyProcessGroup(*exec.Cmd) {}

// killProxyProcess kills the proxy's process. TerminateProcess refuses a
// process that is already terminating, or that has terminated and that Wait
// has not reaped yet, with ERROR_ACCESS_DENIED. Nothing else refuses it here:
// os.Process.Kill opened the termination handle from the one CreateProcess
// returned for this child. The process is ending on its own, which is what
// os.ErrProcessDone says once Wait has reaped it.
func killProxyProcess(process *os.Process) error {
	err := process.Kill()
	var syscallErr *os.SyscallError
	if errors.As(err, &syscallErr) && syscallErr.Syscall == "TerminateProcess" && errors.Is(syscallErr.Err, windows.ERROR_ACCESS_DENIED) {
		return os.ErrProcessDone
	}
	return err
}
