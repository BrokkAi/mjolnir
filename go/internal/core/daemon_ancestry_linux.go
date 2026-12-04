// Port of mj-core/src/daemon_ancestry.rs: the Linux worker_ancestor.

package core

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"unicode/utf8"
)

// FindWorkerAncestor finds a worker among a process's ancestors (Rust's
// worker_ancestor).
func FindWorkerAncestor(pid uint32) (WorkerAncestor, bool) {
	for pid > 1 {
		stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
		if err == nil && !utf8.Valid(stat) {
			// fs::read_to_string refuses what is not UTF-8.
			err = errors.New("stream did not contain valid UTF-8")
		}
		if err != nil {
			slog.Debug("could not read process ancestry", "pid", pid, "error", err.Error())
			return WorkerAncestor{}, false
		}
		text := string(stat)
		close := strings.LastIndex(text, ")")
		if close < 0 {
			return WorkerAncestor{}, false
		}
		fields := strings.Fields(text[close+1:])
		if len(fields) < 2 {
			return WorkerAncestor{}, false
		}
		parent, err := strconv.ParseUint(fields[1], 10, 32)
		if err != nil {
			return WorkerAncestor{}, false
		}
		pid = uint32(parent)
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
