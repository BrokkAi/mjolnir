//go:build unix

package cli

import "golang.org/x/sys/unix"

// Linux and macOS check for a background job and send SIGTTOU before
// validating the process group in TIOCSPGRP. Group -1 is invalid, so
// even on restart in the foreground this changes neither the foreground
// group nor the terminal modes. Actual terminal errors surface in MakeRaw.
func stopIfBackground(fd uintptr) {
	_ = retryTerminalOperation(func() error {
		return unix.IoctlSetPointerInt(int(fd), unix.TIOCSPGRP, -1)
	})
}
