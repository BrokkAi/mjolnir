// Port of mj-cli/src/daemon.rs: sysinfo's process table on Linux, read
// from /proc.

package cli

import (
	"os"
	"strconv"
	"strings"
)

// childProcessIDs is every process whose parent is pid.
func childProcessIDs(pid uint32) []uint32 {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil
	}
	var children []uint32
	for _, entry := range entries {
		child, err := strconv.ParseUint(entry.Name(), 10, 32)
		if err != nil {
			continue
		}
		stat, err := os.ReadFile("/proc/" + entry.Name() + "/stat")
		if err != nil {
			continue
		}
		// The command name may hold spaces and parentheses; the fields
		// after the last `)` are state, then the parent PID.
		closing := strings.LastIndexByte(string(stat), ')')
		if closing < 0 {
			continue
		}
		fields := strings.Fields(string(stat[closing+1:]))
		if len(fields) < 2 {
			continue
		}
		if parent, err := strconv.ParseUint(fields[1], 10, 32); err == nil && uint32(parent) == pid {
			children = append(children, uint32(child))
		}
	}
	return children
}
