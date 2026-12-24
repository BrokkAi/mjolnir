//go:build !unix

// Port of mj-cli/src/acp.rs: the signal `mj acp` listens for where there is
// only an interrupt.

package cli

import (
	"os"
	"os/signal"
)

// acpTermination names each signal that asks the process to stop, as it
// arrives. The signals stay claimed for the life of the process, so
// acpServeOn alone decides what each one does, and a late duplicate cannot
// kill an adapter that is already leaving.
func acpTermination() <-chan string {
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, os.Interrupt)
	named := make(chan string)
	go func() {
		for range signals {
			named <- "interrupt"
		}
	}()
	return named
}

// acpIgnoreBrokenPipe has nothing to do where a closed pipe is no signal.
func acpIgnoreBrokenPipe() {}
