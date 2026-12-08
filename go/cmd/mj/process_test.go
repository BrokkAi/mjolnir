// Helpers of the integration tests for the processes they start and the
// files they wait on (the std::process::Child and polling loops of
// mj-cli/tests).

package main

import (
	"net"
	"net/netip"
	"os"
	"os/exec"
	"testing"
	"time"
)

// child is a process a test started and keeps watching: Rust's
// std::process::Child with try_wait, wait and kill.
type child struct {
	command *exec.Cmd
	done    chan struct{}
	state   *os.ProcessState
}

// spawn starts command and reaps it however the test ends: a daemon under
// test is a real process, killed when the test is over (Rust's ReapChild and
// OldDaemon drop guards).
func spawn(t testing.TB, command *exec.Cmd) *child {
	t.Helper()
	if err := command.Start(); err != nil {
		t.Fatalf("spawn %s: %v", command.Path, err)
	}
	started := &child{command: command, done: make(chan struct{})}
	go func() {
		_ = command.Wait()
		started.state = command.ProcessState
		close(started.done)
	}()
	t.Cleanup(started.kill)
	return started
}

func (c *child) id() uint32 { return uint32(c.command.Process.Pid) }

// tryWait is the exit status when the process has exited, nil while it runs.
func (c *child) tryWait() *os.ProcessState {
	select {
	case <-c.done:
		return c.state
	default:
		return nil
	}
}

// wait waits for the process to exit.
func (c *child) wait() *os.ProcessState {
	<-c.done
	return c.state
}

// kill kills the process when it still runs, then reaps it.
func (c *child) kill() {
	if c.tryWait() == nil {
		_ = c.command.Process.Kill()
	}
	<-c.done
}

// waitUntil polls ready every interval until it holds, and fails the test
// with the message when deadline passes first.
func waitUntil(t testing.TB, deadline time.Time, interval time.Duration, ready func() bool, message string, args ...any) {
	t.Helper()
	for !ready() {
		if !time.Now().Before(deadline) {
			t.Fatalf(message, args...)
		}
		time.Sleep(interval)
	}
}

// exists is whether path names something.
func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// unusedLoopbackAddress is an address that refused connections a moment ago:
// one a listener held and gave up.
func unusedLoopbackAddress(t testing.TB) netip.AddrPort {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	bound := listener.Addr().(*net.TCPAddr).AddrPort()
	_ = listener.Close()
	return netip.AddrPortFrom(bound.Addr().Unmap(), bound.Port())
}
