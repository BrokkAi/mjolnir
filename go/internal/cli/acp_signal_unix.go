//go:build unix

// Port of mj-cli/src/acp.rs: the Unix signals `mj acp` listens for.

package cli

import (
	"os"
	"os/signal"
	"syscall"
)

// acpTermination answers, once, when the process is asked to stop, naming the
// signal. The signals stay claimed for the life of the process, as tokio's
// handlers do, so a second one during the exit policy does not end the
// adapter where it stands.
func acpTermination() <-chan string {
	signals := make(chan os.Signal, 3)
	signal.Notify(signals, syscall.SIGTERM, syscall.SIGHUP, os.Interrupt)
	named := make(chan string, 1)
	go func() {
		switch <-signals {
		case syscall.SIGTERM:
			named <- "terminate"
		case syscall.SIGHUP:
			named <- "hangup"
		default:
			named <- "interrupt"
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
