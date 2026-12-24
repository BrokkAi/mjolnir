//go:build windows

package targets

import (
	"context"
	"os/exec"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func runIsolated(ctx context.Context, command *exec.Cmd) error {
	job, err := core.SpawnOwnedChild(command)
	if err != nil {
		return err
	}
	defer job.Close()
	done := make(chan error, 1)
	go func() { done <- command.Wait() }()
	wait := command.WaitDelay
	if wait <= 0 {
		wait = time.Second
	}
	select {
	case err := <-done:
		_ = job.TerminateAndWait(1, wait)
		return err
	case <-ctx.Done():
		_ = job.TerminateAndWait(1, wait)
		<-done
		return ctx.Err()
	}
}

// MakeTreeWritable does nothing off Unix: a read-only file is removed there
// without changing its permissions first.
func MakeTreeWritable(string) {}
