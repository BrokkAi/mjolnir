// Port of mj-core/src/daemon_ancestry.rs: the Linux worker_ancestor.

package core

import (
	"bytes"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"unicode/utf8"
)

// FindWorkerAncestor finds a worker among a process's ancestors (Rust's
// worker_ancestor).
func FindWorkerAncestor(pid uint32) (WorkerAncestor, bool) {
	for pid > 1 {
		stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
		if err != nil {
			slog.Debug("could not read process ancestry", "pid", pid, "error", err.Error())
			return WorkerAncestor{}, false
		}
		parent, ok := parentPID(stat)
		if !ok {
			return WorkerAncestor{}, false
		}
		pid = parent
		if pid <= 1 {
			break
		}
		command, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
		if err != nil {
			slog.Debug("could not read ancestor command", "pid", pid, "error", err.Error())
			return WorkerAncestor{}, false
		}
		if root, ok := workerRootFromCommand(command); ok {
			return WorkerAncestor{PID: pid, Root: root}, true
		}
	}
	return WorkerAncestor{}, false
}

// parentPID reads the parent PID after the task name, which may hold any
// bytes, including `)`.
func parentPID(stat []byte) (uint32, bool) {
	end := bytes.LastIndexByte(stat, ')')
	if end < 0 {
		return 0, false
	}
	fields := bytes.FieldsFunc(stat[end+1:], func(r rune) bool {
		// u8::is_ascii_whitespace.
		return r == ' ' || r == '\t' || r == '\n' || r == '\f' || r == '\r'
	})
	if len(fields) < 2 || !utf8.Valid(fields[1]) {
		return 0, false
	}
	parent, err := strconv.ParseUint(string(fields[1]), 10, 32)
	return uint32(parent), err == nil
}

func workerRootFromCommand(command []byte) (string, bool) {
	args := bytes.Split(command, []byte{0})
	for index := 0; index+3 <= len(args); index++ {
		if string(args[index]) == "worker" && string(args[index+1]) == "run" && string(args[index+2]) == "--root" {
			if index+3 >= len(args) || len(args[index+3]) == 0 {
				return "", false
			}
			return string(args[index+3]), true
		}
	}
	return "", false
}
