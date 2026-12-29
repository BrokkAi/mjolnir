// Fixtures of the CPU counter tests for Linux and macOS, where the counter
// reads the process tree's rusage.

//go:build linux || darwin

package worker

import (
	"syscall"
	"testing"
	"time"
)

// assignCpuTestWorkerJob does nothing here: only Windows accounts a worker
// through a job.
func assignCpuTestWorkerJob(*testing.T) {}

func ownCPUTime(t *testing.T) time.Duration {
	var usage syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &usage); err != nil {
		t.Fatalf("read own CPU time: %v", err)
	}
	return time.Duration(usage.Utime.Nano() + usage.Stime.Nano())
}
