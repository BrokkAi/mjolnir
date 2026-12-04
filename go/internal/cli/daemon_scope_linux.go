// Port of mj-cli/src/daemon.rs: the Linux user manager probe's process
// group (`process_group(0)`).

package cli

import (
	"os/exec"
	"syscall"
)

// putInOwnProcessGroup starts command in a process group of its own.
func putInOwnProcessGroup(command *exec.Cmd) {
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}
