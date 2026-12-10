// Port of the Unix parts of mj-targets/src/termination.rs.

//go:build unix

package targets

import (
	"os"
	"os/signal"
	"syscall"
)

func installPlatformSignals(coordinator *Coordinator) {
	installUnixSignals(coordinator)
}

// finishLoginPlatform: only Windows holds a close handler for login.
func finishLoginPlatform(*Coordinator) {}

// installUnixSignals delivers SIGINT, SIGTERM and SIGHUP to the coordinator,
// which decides each one (receivedSignal). Rust ran those decisions in
// signal handlers and woke a listener thread through a self-pipe; Go's
// os/signal already delivers signals to a goroutine, one at a time.
func installUnixSignals(coordinator *Coordinator) {
	delivered := make(chan os.Signal, 8)
	// Outside login SIGHUP is registered too, so it exits with 128 + SIGHUP
	// rather than Go's default termination.
	signal.Notify(delivered, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	go func() {
		for received := range delivered {
			switch received {
			case syscall.SIGINT:
				coordinator.receivedSignal(signalInterrupt)
			case syscall.SIGTERM:
				coordinator.receivedSignal(signalTerminate)
			case syscall.SIGHUP:
				coordinator.receivedSignal(signalHangup)
			}
		}
	}()
}

// exitCode is the conventional 128 + signal number.
func exitCode(signal terminationSignal) int {
	switch signal {
	case signalInterrupt:
		return 128 + int(syscall.SIGINT)
	case signalTerminate:
		return 128 + int(syscall.SIGTERM)
	default:
		return 128 + int(syscall.SIGHUP)
	}
}
