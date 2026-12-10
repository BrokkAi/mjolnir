//go:build windows

package core

import (
	"errors"
	"os/exec"

	"github.com/charmbracelet/x/xpty"
	"golang.org/x/sys/windows"
)

// StartOnPTY opens a ConPTY of the given size and starts command on it.
func StartOnPTY(command *exec.Cmd, cols, rows uint16) (PTY, error) {
	pty, err := xpty.NewConPty(int(cols), int(rows))
	if err != nil {
		return nil, err
	}
	if err := pty.Start(command); err != nil {
		_ = pty.Close()
		return nil, err
	}
	return pty, nil
}

// PTYReadEnded reports whether a read error is the end of the terminal's
// output: a closed ConPTY output pipe.
func PTYReadEnded(err error) bool {
	return errors.Is(err, windows.ERROR_BROKEN_PIPE)
}
