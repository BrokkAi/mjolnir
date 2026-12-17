package pglocal

import (
	"syscall"

	"golang.org/x/sys/unix"
)

func allowPassage(attributes *syscall.SysProcAttr) {
	attributes.AmbientCaps = []uintptr{unix.CAP_DAC_OVERRIDE}
}
