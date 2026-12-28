// Port of the Linux `imp` of mj-worker/src/worker_stop/process_table.rs.

package worker

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strconv"
	"syscall"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// processTableLookup is pid's entry; false when no such process exists. A
// process can vanish between listing and reading it.
func processTableLookup(pid uint32) (processEntry, bool, error) {
	text, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		if processGone(err) {
			return processEntry{}, false, nil
		}
		return processEntry{}, false, err
	}
	return processTableParse(pid, string(text))
}

// processGone is whether a failed /proc read means the process no longer
// exists: its directory is gone, or it was collected between the open and
// the read, which procfs reports as ESRCH.
func processGone(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ESRCH)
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

// processTableParse reads one /proc/<pid>/stat text; the second result is
// false when the process is gone (core.ParseProcStat).
func processTableParse(pid uint32, text string) (processEntry, bool, error) {
	stat, found, err := core.ParseProcStat(pid, text)
	if err != nil || !found {
		return processEntry{}, false, err
	}
	return processEntry{
		pid:        pid,
		ppid:       stat.Ppid,
		pgid:       stat.Pgrp,
		start:      stat.Start,
		zombie:     stat.Zombie(),
		kernelWait: stat.State == 'D',
	}, true, nil
}

// threadDirectories are the /proc directories of pid's threads other than
// its leader, for a caller whose read of /proc/<pid> came back refused,
// missing or empty. Those files are the leader thread's, and the kernel
// takes them away as soon as the leader starts to exit, before its stat
// shows it as a zombie, while the other threads run on with the process's
// memory and, unless they unshared them, its files (#2855). So no state of
// the leader decides whether to look: the thread listing, taken after the
// failed read, does.
//
// Another user's threads refuse reads as its leader does, so they are not
// listed unless this worker is root. A thread that starts or exits while
// the listing is read can be missed, and a thread with a file table of its
// own is not read while the leader's files still are.
func threadDirectories(pid uint32) ([]string, error) {
	own := fmt.Sprintf("/proc/%d", pid)
	if euid := os.Geteuid(); euid != 0 {
		info, err := os.Stat(own)
		if processGone(err) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		if stat, ok := info.Sys().(*syscall.Stat_t); !ok || stat.Uid != uint32(euid) {
			return nil, nil
		}
	}
	threads, err := os.ReadDir(own + "/task")
	if processGone(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var directories []string
	for _, thread := range threads {
		if thread.Name() != strconv.FormatUint(uint64(pid), 10) {
			directories = append(directories, own+"/task/"+thread.Name())
		}
	}
	return directories, nil
}
