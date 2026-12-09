//go:build unix && !linux

package cli

import "golang.org/x/sys/unix"

// fread is FREAD from <sys/fcntl.h>, which x/sys/unix does not export. It is
// 0x0001 on macOS, FreeBSD, NetBSD, OpenBSD and DragonFly.
const fread = 0x0001

// flushTerminalInput is tcflush(fd, TCIFLUSH), which macOS and the BSDs
// implement as TIOCFLUSH with FREAD.
func flushTerminalInput(fd int) { _ = unix.IoctlSetPointerInt(fd, unix.TIOCFLUSH, fread) }
