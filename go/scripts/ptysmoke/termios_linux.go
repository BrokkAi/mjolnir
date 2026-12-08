package main

import (
	"os"

	"golang.org/x/sys/unix"
)

// termiosOf is the terminal modes of the pseudo-terminal behind f, without
// the flags the driver changes by itself.
func termiosOf(f *os.File) (unix.Termios, error) {
	state, err := unix.IoctlGetTermios(int(f.Fd()), unix.TCGETS)
	if err != nil {
		return unix.Termios{}, err
	}
	// PENDIN is set while input typed in one mode waits to be reprocessed
	// for another; Rust's test masks it out too.
	state.Lflag &^= unix.PENDIN
	return *state, nil
}
