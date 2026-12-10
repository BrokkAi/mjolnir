//go:build linux

package core

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// processGroupActivity is the work counter of each process in group, by
// PID: CPU ticks (utime+stime) plus bytes read and written (rchar+wchar).
func processGroupActivity(ctx context.Context, group int) map[int]uint64 {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil
	}
	work := map[int]uint64{}
	for _, entry := range entries {
		if ctx.Err() != nil {
			return work
		}
		pid, err := strconv.Atoi(entry.Name())
		if err != nil {
			continue
		}
		dir := filepath.Join("/proc", entry.Name())
		stat, err := os.ReadFile(filepath.Join(dir, "stat"))
		if err != nil {
			continue
		}
		end := strings.LastIndexByte(string(stat), ')')
		if end < 0 {
			continue
		}
		fields := strings.Fields(string(stat[end+1:]))
		if len(fields) < 13 {
			continue
		}
		pg, err := strconv.Atoi(fields[2])
		if err != nil || pg != group {
			continue
		}
		var total uint64
		for _, i := range []int{11, 12} {
			n, _ := strconv.ParseUint(fields[i], 10, 64)
			total += n
		}
		data, err := os.ReadFile(filepath.Join(dir, "io"))
		if err == nil {
			for _, line := range strings.Split(string(data), "\n") {
				f := strings.Fields(line)
				if len(f) == 2 && (f[0] == "rchar:" || f[0] == "wchar:") {
					n, _ := strconv.ParseUint(f[1], 10, 64)
					total += n
				}
			}
		}
		work[pid] = total
	}
	return work
}
