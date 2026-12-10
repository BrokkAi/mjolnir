//go:build unix

package core

import (
	"errors"
	"os/exec"
	"syscall"

	"github.com/charmbracelet/x/xpty"
	"golang.org/x/sys/unix"
)

// StartOnPTY opens a pseudo-terminal of the given size and starts command on
// it as a session leader with the terminal as its controlling terminal. The
// parent keeps only the controlling side.
func StartOnPTY(command *exec.Cmd, cols, rows uint16) (PTY, error) {
	pty, err := xpty.NewUnixPty(int(cols), int(rows))
	if err != nil {
		return nil, err
	}
	slave := pty.Slave()
	command.Stdin, command.Stdout, command.Stderr = slave, slave, slave
	if command.SysProcAttr == nil {
		command.SysProcAttr = &syscall.SysProcAttr{}
	}
	command.SysProcAttr.Setsid = true
	command.SysProcAttr.Setctty = true
	// The controlling terminal is the child's stdin.
	command.SysProcAttr.Ctty = 0
	if err := command.Start(); err != nil {
		_ = pty.Close()
		return nil, err
	}
	// Once the child holds the slave the parent drops its copy, so the master
	// reports the end of output when the last process on the terminal exits.
	_ = slave.Close()
	return &unixPTY{pty: pty}, nil
}

// unixPTY is the master alone: the slave was closed after the spawn, so
// closing the PTY closes only the master.
type unixPTY struct {
	pty *xpty.UnixPty
}

func (m *unixPTY) Read(buffer []byte) (int, error)  { return m.pty.Master().Read(buffer) }
func (m *unixPTY) Write(buffer []byte) (int, error) { return m.pty.Master().Write(buffer) }
func (m *unixPTY) Close() error                     { return m.pty.Master().Close() }
func (m *unixPTY) Resize(cols, rows int) error      { return m.pty.Resize(cols, rows) }

// ForegroundProcessGroup is the process group the terminal's input goes to.
func (m *unixPTY) ForegroundProcessGroup() (int, error) {
	connection, err := m.pty.Master().SyscallConn()
	if err != nil {
		return 0, err
	}
	var group int
	var failure error
	if err := connection.Control(func(fd uintptr) {
		group, failure = unix.IoctlGetInt(int(fd), unix.TIOCGPGRP)
	}); err != nil {
		return 0, err
	}
	return group, failure
}

// PTYReadEnded reports whether a read error is the end of the terminal's
// output: Linux reports EIO when the last PTY slave closes.
func PTYReadEnded(err error) bool {
	return errors.Is(err, syscall.EIO)
}
