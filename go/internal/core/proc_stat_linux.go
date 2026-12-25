//go:build linux

package core

import (
	"fmt"
	"os"
)

// ReadProcStat reads pid's /proc/<pid>/stat. The second result is false
// when the process is gone: its directory is gone, it was collected between
// the open and the read, or ParseProcStat finds it gone.
func ReadProcStat(pid uint32) (ProcStat, bool, error) {
	text, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if procGone(err) {
		return ProcStat{}, false, nil
	}
	if err != nil {
		return ProcStat{}, false, err
	}
	return ParseProcStat(pid, string(text))
}
