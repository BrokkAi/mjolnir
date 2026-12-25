//go:build linux

package core

import (
	"fmt"
	"os"
	"strconv"
	"strings"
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

// ParseProcStat reads one /proc/<pid>/stat text. The command name may hold
// spaces and parentheses, so fields are counted from the last `)`. The tail
// starts at field 3 (state): ppid is field 4, pgrp 5, num_threads 20 and
// starttime 22. A process caught mid-exit reads as an empty stat or as state
// `X` with placeholder (-1) fields; either way it is gone, and the second
// result is false.
func ParseProcStat(pid uint32, text string) (ProcStat, bool, error) {
	if text == "" {
		return ProcStat{}, false, nil
	}
	// Name the content so an unexpected format can be diagnosed from the log.
	invalid := func() error {
		shown := []rune(text)
		if len(shown) > 200 {
			shown = shown[:200]
		}
		return fmt.Errorf("bad /proc/%d/stat: %s", pid, RustDebugString(string(shown)))
	}
	end := strings.LastIndexByte(text, ')')
	if end < 0 {
		return ProcStat{}, false, invalid()
	}
	fields := strings.Fields(text[end+1:])
	number := func(index int, bits int) (uint64, error) {
		if index >= len(fields) {
			return 0, invalid()
		}
		value, err := strconv.ParseUint(fields[index], 10, bits)
		if err != nil {
			return 0, invalid()
		}
		return value, nil
	}
	if len(fields) == 0 || len(fields[0]) != 1 {
		return ProcStat{}, false, invalid()
	}
	state := fields[0][0]
	if state == 'X' {
		return ProcStat{}, false, nil
	}
	ppid, err := number(1, 32)
	if err != nil {
		return ProcStat{}, false, err
	}
	pgrp, err := number(2, 32)
	if err != nil {
		return ProcStat{}, false, err
	}
	threads, err := number(17, 32)
	if err != nil {
		return ProcStat{}, false, err
	}
	start, err := number(19, 64)
	if err != nil {
		return ProcStat{}, false, err
	}
	return ProcStat{
		State:   state,
		Ppid:    uint32(ppid),
		Pgrp:    uint32(pgrp),
		Threads: uint32(threads),
		Start:   start,
	}, true, nil
}
