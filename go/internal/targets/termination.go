// Port of mj-targets/src/termination.rs.
//
// Process-wide graceful termination coordination.
//
// The first termination signal cancels all subscribers so callers can unwind
// through their normal cleanup paths. A second signal exits without waiting
// for them, after the one function the installer named for that exit. On
// Unix the immediate exit status follows the conventional `128 + signal`
// convention (SIGINT 130, SIGHUP 129, SIGTERM 143); Windows uses 1.
//
// Rust's CancellationToken is a context.Context with its CancelFunc here.

package targets

import (
	"context"
	"os"
	"sync/atomic"
)

type signalAction int

const (
	signalActionGraceful signalAction = iota
	signalActionForce
)

var suppressedInterrupts atomic.Int64

// SuppressInterruptGuard keeps a foreground child process's Ctrl-C from also
// terminating Hel.
//
// The child remains in the terminal's foreground process group and receives
// the signal normally; only Mjolnir's process-wide graceful shutdown is
// suspended until the guard ends.
type SuppressInterruptGuard struct {
	ended atomic.Bool
}

func SuppressInterrupts() *SuppressInterruptGuard {
	suppressedInterrupts.Add(1)
	return &SuppressInterruptGuard{}
}

// End is Rust's Drop: interrupts reach Mjolnir again once every guard has
// ended. Ending a guard twice has no further effect.
func (g *SuppressInterruptGuard) End() {
	if g.ended.CompareAndSwap(false, true) {
		suppressedInterrupts.Add(-1)
	}
}

// nextSignalAction is the pure, testable signal transition. The side effect
// for Force belongs to the listener, never to this state machine.
func nextSignalAction(signalsSeen *atomic.Uint32) signalAction {
	if signalsSeen.Add(1)-1 == 0 {
		return signalActionGraceful
	}
	return signalActionForce
}

type Coordinator struct {
	token       context.Context
	cancel      context.CancelFunc
	signalsSeen *atomic.Uint32
	login       bool
	// beforeForcedExit runs before a repeated signal ends the process. It is
	// set before the listener starts and never changes.
	beforeForcedExit func()
	// beforeHangupExit runs before a hangup ends the process. It is set as
	// beforeForcedExit is.
	beforeHangupExit func()
}

// CoordinatorInstall handles this process's termination signals.
// beforeForcedExit runs just before a repeated signal ends the process, and
// beforeHangupExit just before a hangup does; either may be nil. They run on
// the signal listener while the rest of the process still runs, so they must
// not wait for work that may never end. The terminal is usually gone at a
// hangup, so beforeHangupExit must not write to it.
func CoordinatorInstall(beforeForcedExit, beforeHangupExit func()) *Coordinator {
	return coordinatorInstallMode(false, beforeForcedExit, beforeHangupExit)
}

// CoordinatorInstallLogin: login owns preparation groups and must unwind on
// hangup, including repeated signals. The dashboard retains its immediate
// hangup behavior.
func CoordinatorInstallLogin() *Coordinator {
	return coordinatorInstallMode(true, nil, nil)
}

func coordinatorInstallMode(login bool, beforeForcedExit, beforeHangupExit func()) *Coordinator {
	token, cancel := context.WithCancel(context.Background())
	coordinator := &Coordinator{
		token:            token,
		cancel:           cancel,
		signalsSeen:      &atomic.Uint32{},
		login:            login,
		beforeForcedExit: beforeForcedExit,
		beforeHangupExit: beforeHangupExit,
	}
	// installPlatformSignals is install_unix_signals on Unix and the
	// Windows listener (with the login close handler) on Windows.
	installPlatformSignals(coordinator)
	return coordinator
}

// Token is cancelled by the first termination signal.
func (c *Coordinator) Token() context.Context {
	return c.token
}

// terminationSignal is a request to end this process, named the same way on
// every platform, so the coordinator decides each one in one place
// (receivedSignal) whichever platform listener delivered it.
type terminationSignal int

const (
	// signalInterrupt is Ctrl-C: SIGINT, or CTRL_C_EVENT on Windows. It is
	// the only request a SuppressInterruptGuard holds back.
	signalInterrupt terminationSignal = iota
	// signalTerminate asks the process to stop: SIGTERM, or Ctrl-Break
	// (CTRL_BREAK_EVENT) on Windows.
	signalTerminate
	// signalHangup is SIGHUP: the controlling terminal is gone. A closed
	// Windows console is CTRL_CLOSE_EVENT, which only login handles
	// (installLoginCloseHandler); elsewhere Windows ends the process.
	signalHangup
)

// receivedSignal is the one decision on a termination request. A Ctrl-C
// meant for a foreground child does not reach Mjolnir; login cancels on
// every other request and never exits; otherwise a hangup exits at once,
// the first request cancels gracefully and a later one exits.
func (c *Coordinator) receivedSignal(signal terminationSignal) {
	if signal == signalInterrupt && suppressedInterrupts.Load() > 0 {
		return
	}
	if c.login {
		c.cancel()
		return
	}
	// SIGHUP means the controlling terminal is gone. A graceful cancel cannot
	// work then: the UI may never observe the token on the dead tty and the
	// process survives as a headless CPU spinner. Exit immediately; detached
	// workers are unaffected and child proxies exit on EOF. A hangup sent
	// by hand may leave the terminal open, which is what beforeHangupExit is
	// for.
	if signal == signalHangup {
		if c.beforeHangupExit != nil {
			c.beforeHangupExit()
		}
		os.Exit(exitCode(signal))
	}
	switch nextSignalAction(c.signalsSeen) {
	case signalActionGraceful:
		c.cancel()
	case signalActionForce:
		if c.beforeForcedExit != nil {
			c.beforeForcedExit()
		}
		os.Exit(exitCode(signal))
	}
}

// Interrupt is a Ctrl-C that reached this process as a key, because raw mode
// keeps the terminal from sending SIGINT for it. It cancels as a first SIGINT
// does, so a signal that follows ends the process at once. Once any request
// has been seen it does nothing: keys typed before that request may still be
// read after it, and must not end the process as a repeated signal does.
func (c *Coordinator) Interrupt() {
	if suppressedInterrupts.Load() > 0 {
		return
	}
	if c.login || c.signalsSeen.CompareAndSwap(0, 1) {
		c.cancel()
	}
}

func (c *Coordinator) FinishLogin() {
	finishLoginPlatform(c)
}
