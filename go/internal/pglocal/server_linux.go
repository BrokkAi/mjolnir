package pglocal

import (
	"log/slog"
	"syscall"

	"golang.org/x/sys/unix"
)

func allowPassage(attributes *syscall.SysProcAttr) {
	attributes.AmbientCaps = []uintptr{unix.CAP_DAC_OVERRIDE}
}

// dumpable is whether this process was dumpable before it ran anything.
var dumpable, _ = unix.PrctlRetInt(unix.PR_GET_DUMPABLE, 0, 0, 0, 0)

// staysReadable undoes what starting a program as another user does to this
// process. The child shares its memory until the program runs, so the kernel
// marks that memory, and with it this process, as not dumpable. Others could
// then not read which program this is, which is how Mjolnir knows a daemon.
func staysReadable() {
	if dumpable != 1 {
		return
	}
	if err := unix.Prctl(unix.PR_SET_DUMPABLE, 1, 0, 0, 0); err != nil {
		slog.Warn("other processes cannot tell that this one is Mjolnir", "error", err)
	}
}
