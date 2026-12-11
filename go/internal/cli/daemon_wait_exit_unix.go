//go:build unix

// Port of mj-cli/src/daemon/wait_exit.rs: the Unix parts.

package cli

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"syscall"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// lockFileMatchesPath is whether file is still the file at path: one that
// was unlinked or replaced is no longer the launch's waiter lock.
func lockFileMatchesPath(file *os.File, path string) (bool, error) {
	pathInfo, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("inspect daemon launch waiter path: %w", err) //l10n:ignore the waiter is internal: what it reports goes to the daemon log
	}
	fileInfo, err := file.Stat()
	if err != nil {
		return false, fmt.Errorf("inspect daemon launch waiter file: %w", err) //l10n:ignore the waiter is internal: what it reports goes to the daemon log
	}
	return os.SameFile(fileInfo, pathInfo), nil
}

// configureWaiterChild has nothing to add on Unix.
func configureWaiterChild(*exec.Cmd) {}

// waiterExitSignal is the signal that ended the daemon, its name, and
// whether it dumped core; all nil for a daemon that exited.
func waiterExitSignal(status *os.ProcessState) (*int32, *string, *bool) {
	wait, ok := status.Sys().(syscall.WaitStatus)
	if !ok || !wait.Signaled() {
		return nil, nil, nil
	}
	signal := int32(wait.Signal())
	var name *string
	if text, ok := core.UnixSignalName(signal); ok {
		name = &text
	}
	dumped := wait.CoreDump()
	return &signal, name, &dumped
}
