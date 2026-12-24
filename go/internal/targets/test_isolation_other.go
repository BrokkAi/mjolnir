// Port of the non-Unix parts of mj-targets/src/test_isolation.rs.

//go:build !unix && !windows

package targets

import (
	"context"
	"os/exec"
)

func runIsolated(ctx context.Context, command *exec.Cmd) error {
	if err := command.Start(); err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() { done <- command.Wait() }()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		_ = command.Process.Kill()
		<-done
		return ctx.Err()
	}
}

// MakeTreeWritable does nothing off Unix: a read-only file is removed there
// without changing its permissions first.
func MakeTreeWritable(string) {}
