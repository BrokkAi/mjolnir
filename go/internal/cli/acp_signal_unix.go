//go:build unix

// Port of mj-cli/src/acp.rs: the Unix signals `mj acp` listens for.

package cli

import (
	"os"
	"os/signal"
	"syscall"
)

// acpTermination names each signal that asks the process to stop, as it
// arrives. The signals stay claimed for the life of the process, so
// acpServeOn alone decides what each one does, and a late duplicate cannot
// kill an adapter that is already leaving.
func acpTermination() <-chan string {
	signals := make(chan os.Signal, 3)
	signal.Notify(signals, syscall.SIGTERM, syscall.SIGHUP, os.Interrupt)
	named := make(chan string)
	go func() {
		for received := range signals {
			switch received {
			case syscall.SIGTERM:
				named <- "terminate"
			case syscall.SIGHUP:
				named <- "hangup"
			default:
				named <- "interrupt"
			}
		}
	}()
	return named
}

// acpIgnoreBrokenPipe keeps a write to a closed standard output an error the
// adapter reads, not a signal that kills it (Rust's runtime ignores SIGPIPE).
// The signal is claimed, not ignored, so a daemon this process starts gets the
// default disposition back, as it does from Rust's Command.
func acpIgnoreBrokenPipe() {
	signal.Notify(make(chan os.Signal, 1), syscall.SIGPIPE)
}
