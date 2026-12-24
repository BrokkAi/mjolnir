//go:build unix

package cli

import (
	uv "github.com/charmbracelet/ultraviolet"
	"golang.org/x/sys/unix"
)

// anotherJobHasTheTerminal is whether a process group other than this
// process's is in the foreground of console's terminal. A terminal that
// cannot say, because it is gone or does not control this process, has no
// other job that would mind.
func anotherJobHasTheTerminal(console uv.Console) bool {
	input, err := consoleInput(console)
	if err != nil {
		return false
	}
	foreground, err := unix.IoctlGetInt(input, unix.TIOCGPGRP)
	return err == nil && foreground != unix.Getpgrp()
}
