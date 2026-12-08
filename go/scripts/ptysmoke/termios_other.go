//go:build unix && !linux

package main

import (
	"os"

	"golang.org/x/sys/unix"
)

// termiosOf is the terminal modes of the pseudo-terminal behind f, without
// the flags the driver changes by itself.
func termiosOf(f *os.File) (unix.Termios, error) {
	state, err := unix.IoctlGetTermios(int(f.Fd()), unix.TIOCGETA)
	if err != nil {
		return unix.Termios{}, err
	}
	state.Lflag &^= unix.PENDIN
	return *state, nil
}
