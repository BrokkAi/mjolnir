//go:build unix

// Port of mj-targets/src/streamed_child.rs: the Unix process group (Rust's
// `process_group(0)`).

package targets

import (
	"os"
	"os/exec"
	"syscall"
)

// setProxyProcessGroup starts the proxy in a process group of its own.
func setProxyProcessGroup(command *exec.Cmd) {
	if command.SysProcAttr == nil {
		command.SysProcAttr = &syscall.SysProcAttr{}
	}
	command.SysProcAttr.Setpgid = true
	command.SysProcAttr.Pgid = 0
}

// killProxyProcess kills the proxy's process. A process that has exited is
// still signalled until Wait reaps it, so only a reaped one is
// os.ErrProcessDone.
func killProxyProcess(process *os.Process) error {
	return process.Kill()
}
