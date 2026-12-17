// Port of mj-cli/src/daemon.rs: sysinfo's process table on macOS, read
// through sysctl.

package cli

import (
	"golang.org/x/sys/unix"
)

// childProcessIDs is every process whose parent is pid.
func childProcessIDs(pid uint32) []uint32 {
	processes, err := unix.SysctlKinfoProcSlice("kern.proc.all")
	if err != nil {
		return nil
	}
	var children []uint32
	for _, process := range processes {
		if process.Eproc.Ppid == int32(pid) && process.Proc.P_pid > 0 {
			children = append(children, uint32(process.Proc.P_pid))
		}
	}
	return children
}
