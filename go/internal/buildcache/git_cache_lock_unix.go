//go:build unix

package buildcache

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

// A lock is a file created exclusively that records its owner's PID and start
// time: the format the shell scripts of earlier releases read and write, so
// that a cache shared with one of them stays locked.

func tryCacheLock(executor core.CommandExecutor, file string) (*cacheLock, bool, error) {
	owner, err := os.OpenFile(file, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, fs.ErrExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	// An owner that could not be recorded counts as abandoned to waiters, so
	// these failures need no handling of their own.
	start, _ := processStart(executor, os.Getpid())
	_, _ = fmt.Fprintf(owner, "%d\n%s\n", os.Getpid(), start)
	_ = owner.Close()
	return &cacheLock{unlock: func() error { return os.Remove(file) }}, true, nil
}

// cacheLockOwnerRunning is whether the process recorded in the lock is still
// running. The start time must match too, so a reused PID cannot keep waiters
// forever.
func cacheLockOwnerRunning(executor core.CommandExecutor, file string) (bool, error) {
	contents, err := os.ReadFile(file)
	if err != nil {
		return false, nil
	}
	lines := strings.Split(string(contents), "\n")
	if len(lines) < 2 || lines[1] == "" {
		return false, nil
	}
	pid, err := strconv.Atoi(lines[0])
	if err != nil || pid <= 0 || syscall.Kill(pid, 0) != nil {
		return false, nil
	}
	start, err := processStart(executor, pid)
	if err != nil {
		return false, err
	}
	return start == lines[1], nil
}

// processStart is `ps -o lstart=` for pid, empty when ps cannot say.
func processStart(executor core.CommandExecutor, pid int) (string, error) {
	command := core.NewCommandSpec("ps", []string{"-o", "lstart=", "-p", strconv.Itoa(pid)}).
		WithPurpose("identify a clone-cache lock owner")
	output, err := executor.Execute(&command)
	if err != nil || output.Status != 0 {
		return "", err
	}
	return strings.TrimRight(string(output.Stdout), "\n"), nil
}
