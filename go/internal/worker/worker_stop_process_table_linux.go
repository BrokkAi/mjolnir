// Port of the Linux `imp` of mj-worker/src/worker_stop/process_table.rs.

package worker

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strconv"
	"strings"
	"syscall"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// processTableLookup is pid's entry; false when no such process exists. A
// process can vanish between listing and reading it.
func processTableLookup(pid uint32) (processEntry, bool, error) {
	text, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ESRCH) {
			return processEntry{}, false, nil
		}
		return processEntry{}, false, err
	}
	return processTableParse(pid, string(text))
}

// processTableList is every process the kernel shows in /proc.
func processTableList() ([]processEntry, error) {
	directory, err := os.Open("/proc")
	if err != nil {
		return nil, err
	}
	defer directory.Close() //nolint:errcheck // directory handle: nothing is written through it
	names, err := directory.Readdirnames(-1)
	if err != nil {
		return nil, err
	}
	var entries []processEntry
	for _, name := range names {
		pid, err := strconv.ParseUint(name, 10, 32)
		if err != nil {
			continue
		}
		entry, found, err := processTableLookup(uint32(pid))
		if err != nil {
			return nil, err
		}
		if found {
			entries = append(entries, entry)
		}
	}
	return entries, nil
}

// processTableParse reads one /proc/<pid>/stat text. The command name may
// hold spaces and parentheses, so fields are counted from the last `)`. The
// tail starts at field 3 (state): ppid is field 4, pgrp 5, num_threads 20 and
// starttime 22. A process caught mid-exit reads as an empty stat or as state
// `X` with placeholder (-1) fields; either way it is gone, and the second
// result is false.
//
// The state is the thread-group leader's. A leader that has exited reads `Z`
// while the process's other threads still run and hold its files, so a
// process is a zombie only once the leader is the last thread left: each
// other thread leaves the count only after it has closed its files
// (exit_files comes before exit_notify in the kernel's do_exit).
func processTableParse(pid uint32, text string) (processEntry, bool, error) {
	if text == "" {
		return processEntry{}, false, nil
	}
	// Name the content so an unexpected format can be diagnosed from the log.
	invalid := func() error {
		shown := []rune(text)
		if len(shown) > 200 {
			shown = shown[:200]
		}
		return fmt.Errorf("bad /proc/%d/stat: %s", pid, core.RustDebugString(string(shown)))
	}
	end := strings.LastIndexByte(text, ')')
	if end < 0 {
		return processEntry{}, false, invalid()
	}
	fields := strings.Fields(text[end+1:])
	field := func(index int) (string, bool) {
		if index >= len(fields) {
			return "", false
		}
		return fields[index], true
	}
	number := func(index int, bits int) (uint64, error) {
		text, ok := field(index)
		if !ok {
			return 0, invalid()
		}
		value, err := strconv.ParseUint(text, 10, bits)
		if err != nil {
			return 0, invalid()
		}
		return value, nil
	}
	state, ok := field(0)
	if !ok {
		return processEntry{}, false, invalid()
	}
	if state == "X" {
		return processEntry{}, false, nil
	}
	ppid, err := number(1, 32)
	if err != nil {
		return processEntry{}, false, err
	}
	pgid, err := number(2, 32)
	if err != nil {
		return processEntry{}, false, err
	}
	threads, err := number(17, 32)
	if err != nil {
		return processEntry{}, false, err
	}
	start, err := number(19, 64)
	if err != nil {
		return processEntry{}, false, err
	}
	return processEntry{
		pid:          pid,
		ppid:         uint32(ppid),
		pgid:         uint32(pgid),
		start:        start,
		zombie:       state == "Z" && threads <= 1,
		leaderExited: state == "Z" && threads > 1,
	}, true, nil
}

// threadDirectories are the /proc directories of the process's threads other
// than its leader, for a caller whose read of the process's own directory
// was refused, missing or empty. Those files are the leader thread's: once
// it has exited they read that way, while the other threads still share the
// process's memory and, unless they unshared them, its files.
//
// Whether the leader has exited is decided by a stat read taken after that
// failed read, never by an earlier one alone: a leader that exited before
// the failed read shows as exited in any later read, so no ordering of the
// exit and the reads leaves a running thread unread. A later stat that shows
// a different process (its start changed) or none has nothing to add.
func (e *processEntry) threadDirectories() ([]string, error) {
	if !e.leaderExited {
		fresh, found, err := processTableLookup(e.pid)
		if err != nil {
			return nil, err
		}
		if !found || fresh.start != e.start || !fresh.leaderExited {
			return nil, nil
		}
	}
	own := fmt.Sprintf("/proc/%d", e.pid)
	// A listing that fails finds the process gone.
	threads, _ := os.ReadDir(own + "/task")
	var directories []string
	for _, thread := range threads {
		if thread.Name() != strconv.FormatUint(uint64(e.pid), 10) {
			directories = append(directories, own+"/task/"+thread.Name())
		}
	}
	return directories, nil
}
