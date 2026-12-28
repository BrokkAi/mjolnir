//go:build unix && !linux && !darwin

// Port of mj-core/src/subprocess.rs: other Unix systems take the bounded
// descriptor scan and keep their hard open-file limit.

package core

import (
	"context"
	"os/exec"
	"strconv"
	"strings"
)

// ProcessIsZombie reports whether a non-child process has exited but not yet
// been reaped (see the Linux version for why this matters). The Rust build
// asks its process table library for the one process's status; these
// systems share no process-table interface in Go, so this asks ps(1), whose
// state column starts with Z for a zombie.
func ProcessIsZombie(pid uint32) bool {
	output, err := Capture(context.Background(),
		exec.Command("ps", "-o", "stat=", "-p", strconv.FormatUint(uint64(pid), 10)))
	if err != nil || !output.Status.Success() {
		return false
	}
	return strings.HasPrefix(strings.TrimSpace(string(output.Stdout)), "Z")
}

func markRangeCloexec() bool { return false }

func markListedDescriptorsCloexec() bool { return false }

func openFileLimitTarget(hard uint64) (uint64, error) { return hard, nil }

// blockSIGTTOU ignores SIGTTOU until the returned function restores it.
func blockSIGTTOU() func() { return blockSIGTTOUByIgnoring() }
