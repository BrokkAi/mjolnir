//go:build !unix

// Port of mj-cli/src/acp.rs: the signal `mj acp` listens for where there is
// only an interrupt.

package cli

import (
	"os"
	"os/signal"
)

// acpTermination names each signal that asks the process to stop, as it
// arrives. The signals stay claimed until the returned func gives them back
// their default action, so meanwhile acpServeOn alone decides what each one
// does.
func acpTermination() (<-chan string, func()) {
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, os.Interrupt)
	named := make(chan string)
	go func() {
		for range signals {
			named <- "interrupt"
		}
	}()
	return named, func() { signal.Stop(signals) }
}

// acpIgnoreBrokenPipe has nothing to do where a closed pipe is no signal.
func acpIgnoreBrokenPipe() {}
