// Port of mj-client/src/executable.rs (Linux).

package client

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strconv"
	"strings"
)

// ProcessRunsThisExecutable is whether process pid runs the same executable
// file as this process.
//
// Nil means the question could not be answered: the process is gone, or this
// platform does not expose a process's executable.
func ProcessRunsThisExecutable(pid uint32) (*bool, error) {
	current, err := ExecutableFileIdentityOf("/proc/self/exe")
	if err != nil {
		return nil, fmt.Errorf("inspect this process's executable: %w", err)
	}
	processPath := fmt.Sprintf("/proc/%d/exe", pid)
	other, err := ExecutableFileIdentityOf(processPath)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("inspect process %d executable via %s: %w", pid, processPath, err)
	}
	same := current == other
	return &same, nil
}

// processExecutablePath reads /proc/<pid>/exe.
func processExecutablePath(pid uint32) (string, bool) {
	path, err := os.Readlink(fmt.Sprintf("/proc/%d/exe", pid))
	return path, err == nil
}

// clockTicksPerSecond is `sysconf(_SC_CLK_TCK)`, which is 100 on every Linux
// ABI Mjolnir targets (USER_HZ is fixed by the kernel interface).
const clockTicksPerSecond = 100

// processStartTime adds the start ticks in /proc/<pid>/stat, which count from
// boot, to the boot time.
func processStartTime(pid uint32) (int64, bool) {
	stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return 0, false
	}
	// The command name may hold spaces and parentheses; the fields after the
	// last `)` start with the state.
	text := string(stat)
	fields := strings.Fields(text[strings.LastIndexByte(text, ')')+1:])
	if len(fields) <= 19 {
		return 0, false
	}
	ticks, err := strconv.ParseInt(fields[19], 10, 64)
	if err != nil {
		return 0, false
	}
	boot, ok := bootTimeSeconds()
	return boot + ticks/clockTicksPerSecond, ok
}

// bootTimeSeconds is the `btime` line of /proc/stat.
func bootTimeSeconds() (int64, bool) {
	contents, err := os.ReadFile("/proc/stat")
	if err != nil {
		return 0, false
	}
	for _, line := range strings.Split(string(contents), "\n") {
		if value, found := strings.CutPrefix(line, "btime "); found {
			seconds, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64)
			return seconds, err == nil
		}
	}
	return 0, false
}

// runningExecutablePath reads /proc/self/exe.
func runningExecutablePath() (string, bool) {
	path, err := os.Readlink("/proc/self/exe")
	return path, err == nil
}
