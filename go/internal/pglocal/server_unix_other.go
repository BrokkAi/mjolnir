//go:build unix && !linux

package pglocal

import "syscall"

// allowPassage has no counterpart here: a data directory the server's user
// cannot reach is reported by the server's own programs.
func allowPassage(*syscall.SysProcAttr) {}

func staysReadable() {}
