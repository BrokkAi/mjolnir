//go:build unix

package main

import (
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"syscall"
)

const (
	// receiverSupervisorEnv puts this test binary in supervisor mode: the
	// receiver script runs it, in place of `mj`, for a receiver a hook pauses.
	receiverSupervisorEnv = "MJ_TEST_RECEIVER_SUPERVISOR"
	// receiverMJEnv names the `mj` the supervisor runs.
	receiverMJEnv = "MJ_TEST_RECEIVER_MJ"
	// receiverControlEnv is the address of the control server the test owns.
	// Its presence, in the environment sshd gives the receiver script, is what
	// makes the script run the supervisor.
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
// Once a receiver started, controlDone is written on every way out, after the
// child has been reaped.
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
	defer func() { _, _ = conn.Write([]byte{controlDone}) }()

	// The child holds the write end of a pipe (fd 3) for as long as it or a
	// descendant lives. Its end is how the supervisor learns the receiver has
	// exited without waiting for it, so the child stays an unreaped zombie
	// until the supervisor decides: its pid, which is its group's id, cannot
	// be reused, and the group can be signalled without risk. A Wait running
	// beside the decision would free the pid first.
	doneR, doneW, err := os.Pipe()
	if err != nil {
		return fail(err)
	}
	defer func() { _ = doneR.Close() }()
	command := exec.Command(os.Getenv(receiverMJEnv), os.Args[1:]...)
	command.Stdin, command.Stdout, command.Stderr = os.Stdin, os.Stdout, os.Stderr
	command.Env = slicesWithout(os.Environ(), receiverSupervisorEnv, receiverMJEnv, receiverControlEnv)
	command.ExtraFiles = []*os.File{doneW}
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	err = command.Start()
	_ = doneW.Close()
	if err != nil {
		return fail(err)
	}
	exited := make(chan struct{})
	go func() {
		_, _ = io.Copy(io.Discard, doneR)
		close(exited)
	}()
	// The test sends no more than the kill, so any read result, a byte or the
	// end of the stream, is the request.
	killed := make(chan struct{})
	go func() {
		var request [1]byte
		_, _ = conn.Read(request[:])
		close(killed)
	}()
	select {
	case <-exited:
		return exitCode(command.Wait())
	case <-killed:
		_ = syscall.Kill(-command.Process.Pid, syscall.SIGKILL)
		_ = command.Wait()
		return 1
	}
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
