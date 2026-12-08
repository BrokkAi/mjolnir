//go:build !unix

// Port of mj-cli/src/acp.rs: the signal `mj acp` listens for where there is
// only an interrupt.

package cli

import (
	"os"
	"os/signal"
)

// acpTermination answers, once, when the process is asked to stop.
func acpTermination() <-chan string {
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, os.Interrupt)
	named := make(chan string, 1)
	go func() {
		<-signals
		named <- "interrupt"
	}()
	return named
}

// acpIgnoreBrokenPipe has nothing to do where a closed pipe is no signal.
func acpIgnoreBrokenPipe() {}
