//go:build windows

// Port of mj-cli/src/daemon/wait_exit.rs: the Windows parts.

package cli

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"syscall"

	"golang.org/x/sys/windows"
)

// lockFileMatchesPath is whether the waiter lock still exists at path;
// Windows does not compare identities.
func lockFileMatchesPath(file *os.File, path string) (bool, error) {
	if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
		return false, nil
	} else if err != nil {
		return false, fmt.Errorf("inspect daemon launch waiter path: %w", err) //l10n:ignore the waiter is internal: what it reports goes to the daemon log
	}
	return true, nil
}

// configureWaiterChild keeps the daemon in its own hidden console and
// process group: the creation flags of spawn_detached are not inherited by
// this child.
func configureWaiterChild(command *exec.Cmd) {
	command.SysProcAttr = &syscall.SysProcAttr{
		CreationFlags: windows.CREATE_NO_WINDOW | windows.CREATE_NEW_PROCESS_GROUP,
	}
}

// waiterExitSignal is always nil on Windows, which has no signals.
func waiterExitSignal(*os.ProcessState) (*int32, *string, *bool) {
	return nil, nil, nil
}
