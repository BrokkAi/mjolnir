//go:build linux || darwin

package core

import (
	"errors"
	"fmt"
	"math"
	"os"
	"syscall"
)

// CurrentWorkerIdentity returns the calling process's PID and native start time.
func CurrentWorkerIdentity() (WorkerIdentity, error) {
	pid := uint32(os.Getpid())
	current, found, err := lookupRefProcess(pid)
	if err != nil {
		return WorkerIdentity{}, err
	}
	if !found || current.start == 0 {
		return WorkerIdentity{}, fmt.Errorf("start time unavailable for current process %d", pid)
	}
	return WorkerIdentity{Pid: pid, Start: current.start}, nil
}

func workerIdentityIsAlive(w WorkerIdentity) (bool, error) {
	if w.Pid > math.MaxInt32 {
		return false, fmt.Errorf("invalid process ID %d", w.Pid)
	}
	current, found, err := lookupRefProcess(w.Pid)
	if found && err == nil && current.start != 0 {
		return current.start == w.Start, nil
	}
	// The live process table excludes zombies, but a missing entry can
	// also mean the process is hidden. Confirm exit before reporting it.
	if !found && err == nil && ProcessIsZombie(w.Pid) {
		return false, nil
	}
	if probe := syscall.Kill(int(w.Pid), 0); errors.Is(probe, syscall.ESRCH) {
		return false, nil
	} else if probe != nil {
		return false, probe
	}
	if err != nil {
		return false, err
	}
	return false, fmt.Errorf("start time unavailable for process %d", w.Pid)
}
