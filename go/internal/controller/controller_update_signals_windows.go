package controller

import (
	"os"
	"syscall"
)

// updateHeldSignals are the signals that wait while an update replaces files.
// Go reports a closed console, a logoff and a shutdown as SIGTERM.
var updateHeldSignals = []os.Signal{os.Interrupt, syscall.SIGTERM}
