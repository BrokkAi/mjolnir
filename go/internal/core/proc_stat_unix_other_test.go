//go:build unix && !linux

package core

import (
	"os/exec"
	"strconv"
	"strings"
	"testing"
)

// testProcStat is pid's state and parent as ps(1) reports them, or false
// once the process is gone. These systems have no /proc/<pid>/stat. Their
// ps state is the process's own, not its leader thread's, so the process is
// counted as one thread and Zombie reads the state alone.
func testProcStat(t *testing.T, pid int) (ProcStat, bool) {
	t.Helper()
	output, _ := exec.Command("ps", "-o", "stat=,ppid=", "-p", strconv.Itoa(pid)).Output()
	fields := strings.Fields(string(output))
	if len(fields) < 2 {
		return ProcStat{}, false
	}
	parent, err := strconv.ParseUint(fields[1], 10, 32)
	if err != nil {
		t.Fatalf("ps reported pid %d as %q", pid, output)
	}
	return ProcStat{State: fields[0][0], Ppid: uint32(parent), Threads: 1}, true
}
