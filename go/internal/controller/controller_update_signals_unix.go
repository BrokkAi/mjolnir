//go:build !windows

package controller

import (
	"os"
	"syscall"
)

// updateHeldSignals are the signals that wait while an update replaces files.
var updateHeldSignals = []os.Signal{os.Interrupt, syscall.SIGTERM, syscall.SIGHUP}
