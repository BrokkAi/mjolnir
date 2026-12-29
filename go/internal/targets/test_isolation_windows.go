//go:build windows

package targets

import (
	"fmt"
	"os"
	"os/exec"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"golang.org/x/sys/windows"
)

type isolatedJob struct {
	job *core.OwnedJob
}

func startIsolatedTree(command *exec.Cmd) (*isolatedJob, func() error, error) {
	job, wait, err := core.SpawnChildWithOutput(command)
	if err != nil {
		return nil, nil, err
	}
	return &isolatedJob{job: job}, wait, nil
}

func waitForIsolatedExit(process *os.Process) error {
	var event uint32
	var waitErr error
	err := process.WithHandle(func(h uintptr) {
		event, waitErr = windows.WaitForSingleObject(windows.Handle(h), windows.INFINITE)
	})
	if err != nil {
		return fmt.Errorf("access isolated child handle: %w", err)
	}
	if waitErr != nil {
		return fmt.Errorf("wait for isolated child: %w", waitErr)
	}
	if event != windows.WAIT_OBJECT_0 {
		return fmt.Errorf("wait for isolated child: unexpected result %d", event)
	}
	return nil
}

func (j *isolatedJob) kill(waitDelay time.Duration) error {
	if waitDelay <= 0 {
		waitDelay = 2 * time.Second
	}
	// Trigger kill-on-close even if termination failed, before joining
	// the exit observer or waiting for inherited output handles.
	defer j.close()
	return j.job.TerminateAndWait(1, waitDelay)
}

func (j *isolatedJob) close() { j.job.Close() }

// MakeTreeWritable does nothing on Windows: a read-only file is removed
// there without changing its permissions first.
func MakeTreeWritable(string) {}
