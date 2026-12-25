//go:build linux

package core

import (
	"fmt"
	"os"
	"strconv"
	"strings"
)

// ProcStat is the fields Mjolnir reads from one /proc/<pid>/stat text.
type ProcStat struct {
	// State is the thread-group leader's state letter, not the process's.
	State byte
	Ppid  uint32
	Pgrp  uint32
	// Threads is num_threads.
	Threads uint32
	// Start is starttime, in clock ticks since boot.
	Start uint64
}

// Zombie is whether the process has finished exiting and waits only to be
// reaped.
//
// The state is the thread-group leader's. A leader that has exited reads `Z`
// while the process's other threads still run and hold its files, sockets
// and locks, so a process is a zombie only once the leader is the last
// thread left: each other thread leaves the count only after it has closed
// its files (exit_files comes before exit_notify in the kernel's do_exit).
func (s ProcStat) Zombie() bool {
	return s.State == 'Z' && s.Threads <= 1
}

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
