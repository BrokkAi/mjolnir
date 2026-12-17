package core

import (
	"os"
	"strconv"
	"strings"
)

// ProcessCommandLine is a process's arguments, as sysinfo's `cmd()` reads
// them from /proc/<pid>/cmdline; false when the process cannot be read.
func ProcessCommandLine(pid uint32) ([]string, bool) {
	body, err := os.ReadFile("/proc/" + strconv.FormatUint(uint64(pid), 10) + "/cmdline")
	if err != nil {
		return nil, false
	}
	text := strings.TrimSuffix(string(body), "\x00")
	if text == "" {
		return []string{}, true
	}
	return strings.Split(text, "\x00"), true
}
