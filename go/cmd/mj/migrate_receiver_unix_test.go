//go:build unix

package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"time"
)

const (
	// receiverSupervisorEnv puts this test binary in supervisor mode: the
	// receiver script runs it, in place of `mj`, for a receiver a hook pauses.
	receiverSupervisorEnv = "MJ_TEST_RECEIVER_SUPERVISOR"
	// receiverMJEnv names the `mj` the supervisor runs.
	receiverMJEnv = "MJ_TEST_RECEIVER_MJ"
	// receiverKillSuffix and receiverExitedSuffix name, beside the hook's
	// marker, the file a test creates to have the receiver killed and the one
	// the supervisor writes once it is gone.
	receiverKillSuffix    = ".kill"
	receiverExitedSuffix  = ".exited"
	receiverStartedSuffix = ".started"
)

func init() { receiverSupervisor = runReceiverSupervisor }

// runReceiverSupervisor runs `mj` with the arguments it was given, as a child
// it owns, and kills it when the test asks (`<hook>.kill` appears in the hook
// directory). os.Process.Kill is the safe way to do it: it signals the child
// the runtime has not yet reaped and never a pid the system has reused. It
// writes `<hook>.exited` once the child is gone, and exits as the child did,
// or non-zero if it was killed, which is how a destination dying looks to the
// migration on the other end of the ssh session.
//
// It writes `<hook>.started` first, and a test that failed before the receiver
// ran creates `<hook>.kill` beforehand: seeing it, the supervisor exits
// without starting `mj`. `<hook>.exited` is written on every way out.
func runReceiverSupervisor() int {
	hookDir := os.Getenv("MJ_TEST_HOOK_DIR")
	hook := os.Getenv("MJ_TEST_HOOK")
	file := func(suffix string) string { return filepath.Join(hookDir, hook+suffix) }
	if err := os.WriteFile(file(receiverStartedSuffix), nil, 0o666); err != nil {
		_, _ = os.Stderr.WriteString("receiver supervisor: " + err.Error() + "\n")
		return 1
	}
	defer func() { _ = os.WriteFile(file(receiverExitedSuffix), nil, 0o666) }()
	if exists(file(receiverKillSuffix)) {
		return 1
	}
	command := exec.Command(os.Getenv(receiverMJEnv), os.Args[1:]...)
	command.Stdin, command.Stdout, command.Stderr = os.Stdin, os.Stdout, os.Stderr
	command.Env = slicesWithout(os.Environ(), receiverSupervisorEnv, receiverMJEnv)
	if err := command.Start(); err != nil {
		_, _ = os.Stderr.WriteString("receiver supervisor: " + err.Error() + "\n")
		return 1
	}
	waited := make(chan error, 1)
	go func() { waited <- command.Wait() }()
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case err := <-waited:
			return exitCode(err)
		case <-tick.C:
			if !exists(file(receiverKillSuffix)) {
				continue
			}
			_ = command.Process.Kill()
			<-waited
			return 1
		}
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
