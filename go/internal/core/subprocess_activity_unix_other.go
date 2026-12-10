//go:build unix && !linux

package core

import (
	"bytes"
	"context"
	"os/exec"
	"strconv"
	"strings"
)

// processGroupActivity is the CPU time, in hundredths of a second, of each
// process in group, by PID. Hosts without /proc (macOS, the BSDs) answer
// through POSIX `ps -A -o pid=,pgid=,time=`, so a Git that computes silently
// still shows that it is working. A failed read counts nothing.
func processGroupActivity(ctx context.Context, group int) map[int]uint64 {
	output, err := CaptureWithStdoutFile(ctx, exec.Command("ps", "-A", "-o", "pid=,pgid=,time="))
	if err != nil || !output.Status.Success() {
		return nil
	}
	work := map[int]uint64{}
	for _, line := range bytes.Split(output.Stdout, []byte{'\n'}) {
		fields := strings.Fields(string(line))
		if len(fields) != 3 {
			continue
		}
		pid, err := strconv.Atoi(fields[0])
		if err != nil {
			continue
		}
		if pgid, err := strconv.Atoi(fields[1]); err != nil || pgid != group {
			continue
		}
		work[pid] = psCPUTime(fields[2])
	}
	return work
}

// psCPUTime parses ps's cumulative CPU time, POSIX `[dd-]hh:mm:ss` or the
// BSD `mm:ss.ss`, into hundredths of a second. Unreadable text is 0.
func psCPUTime(text string) uint64 {
	var days uint64
	if day, rest, found := strings.Cut(text, "-"); found {
		parsed, err := strconv.ParseUint(day, 10, 64)
		if err != nil {
			return 0
		}
		days, text = parsed, rest
	}
	parts := strings.Split(text, ":")
	if len(parts) < 2 || len(parts) > 3 {
		return 0
	}
	whole, fraction, _ := strings.Cut(parts[len(parts)-1], ".")
	seconds, err := strconv.ParseUint(whole, 10, 64)
	if err != nil {
		return 0
	}
	var hundredths uint64
	if fraction != "" {
		fraction = (fraction + "00")[:2]
		if hundredths, err = strconv.ParseUint(fraction, 10, 64); err != nil {
			return 0
		}
	}
	var unit uint64 = 60
	for index := len(parts) - 2; index >= 0; index-- {
		value, err := strconv.ParseUint(parts[index], 10, 64)
		if err != nil {
			return 0
		}
		seconds += value * unit
		unit *= 60
	}
	return ((days*86400)+seconds)*100 + hundredths
}
