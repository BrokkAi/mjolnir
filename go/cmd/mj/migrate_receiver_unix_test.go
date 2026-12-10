//go:build unix

package main

import (
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"syscall"
	"time"
)

const (
	// receiverSupervisorEnv puts this test binary in supervisor mode: the
	// receiver script runs it in place of `mj` for every destination receiver.
	receiverSupervisorEnv = "MJ_TEST_RECEIVER_SUPERVISOR"
	// receiverMJEnv names the `mj` the supervisor runs.
	receiverMJEnv = "MJ_TEST_RECEIVER_MJ"
	// receiverControlEnv is the address of the control server the test owns,
	// baked into the receiver script by newWorld.
	receiverControlEnv = "MJ_TEST_RECEIVER_CONTROL"

	// The control protocol is one byte each way: the test grants the start
	// (controlGo) or asks for the kill (controlKill), and the supervisor reports
	// the receiver gone and reaped (controlDone) as its last act.
	controlGo   byte = 'g'
	controlKill byte = 'k'
	controlDone byte = 'd'
)

func init() { receiverSupervisor = runReceiverSupervisor }

// runReceiverSupervisor runs `mj` with the arguments it was given, as a child
// in a process group of its own, and kills that group when the test asks over
// the control connection (or when the connection ends). It exits as the child
// did, or non-zero if it was killed, which is how a destination dying looks to
// the migration on the other end of the ssh session.
//
// It fails closed: connecting to the test's control server and being granted
// the start come before anything else, and a supervisor that cannot connect, or
// whose connection ends without the grant (the server closing is how it
// refuses), exits without starting a receiver.
// The test closes the server before it removes the storage the receiver would
// work in, so a supervisor sshd launches late can never start one then.
//
// Once a receiver started, controlDone is written on every way out, a receiver
// that exited by itself included, after the group has been killed and the child
// reaped.
func runReceiverSupervisor() int {
	fail := func(err error) int {
		_, _ = os.Stderr.WriteString("receiver supervisor: " + err.Error() + "\n")
		return 1
	}
	conn, err := net.Dial("tcp", os.Getenv(receiverControlEnv))
	if err != nil {
		return fail(err)
	}
	defer func() { _ = conn.Close() }()
	var grant [1]byte
	if _, err := io.ReadFull(conn, grant[:]); err != nil {
		return fail(err)
	}
	if grant[0] != controlGo {
		return fail(errors.New("the start was not granted"))
	}
	// The test sends no more than a kill, so any read result, a byte or the end
	// of the stream, is the request. The test closes its end once it has read
	// controlDone, which ends this read too.
	closed := make(chan struct{})
	killed := make(chan struct{})
	go func() {
		defer close(closed)
		var request [1]byte
		_, _ = conn.Read(request[:])
		close(killed)
		// Drain until the test closes its end after reading controlDone, even
		// when the first read returned controlKill.
		_, _ = io.Copy(io.Discard, conn)
	}()
	// controlDone goes out last and the write side is closed after it, so the
	// test's own kill, racing a receiver that has just exited, never turns it
	// into a reset that could discard it: the supervisor leaves only once the
	// test has closed its end.
	defer func() {
		_, _ = conn.Write([]byte{controlDone})
		if tcp, ok := conn.(*net.TCPConn); ok {
			_ = tcp.CloseWrite()
		}
		<-closed
	}()

	command := exec.Command(os.Getenv(receiverMJEnv), os.Args[1:]...)
	command.Stdin, command.Stdout, command.Stderr = os.Stdin, os.Stdout, os.Stderr
	command.Env = slicesWithout(os.Environ(), receiverSupervisorEnv, receiverMJEnv, receiverControlEnv)
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := command.Start(); err != nil {
		return fail(err)
	}
	// Nothing waits for the child beside this loop: it stays, when it has
	// exited, an unreaped zombie until the group is signalled, so its pid, which
	// is its group's id, cannot be reused first. leaderExited asks without
	// reaping. Descendants in the group end with it.
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-killed:
			_ = endGroup(command) // Wait reports the kill itself
			return 1
		case <-tick.C:
			if leaderExited(command.Process.Pid) {
				return exitCode(endGroup(command))
			}
		}
	}
}

// endGroup kills the child's group, then reaps the child.
func endGroup(command *exec.Cmd) error {
	_ = syscall.Kill(-command.Process.Pid, syscall.SIGKILL)
	return command.Wait()
}

func exitCode(err error) int {
	if err == nil {
		return 0
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() > 0 {
		return exit.ExitCode()
	}
	return 1
}
