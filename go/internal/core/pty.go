// A child process on a pseudo-terminal: what makes a shell believe a person
// is at a terminal. The daemon's login terminal and the worker's session
// terminal both start their child here.

package core

import "io"

// PTY is the controlling side of a pseudo-terminal a child runs on: what the
// child prints is read from it, what the person types is written to it, and
// Resize tells the child the size of the person's window.
type PTY interface {
	io.ReadWriteCloser
	Resize(cols, rows int) error
}

// PTYForeground is a PTY that can say which process group has the terminal:
// the shell's own while it waits at its prompt, a job's while one runs. A
// ConPTY cannot.
type PTYForeground interface {
	ForegroundProcessGroup() (int, error)
}
