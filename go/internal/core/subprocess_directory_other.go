//go:build !linux

package core

import (
	"context"
	"os/exec"
)

// SpawnChildInDirectory is SpawnChild for a command whose Dir may be on a file
// system that does not answer. Only on Linux does a child that is still
// changing directory stop the garbage collector.
func SpawnChildInDirectory(ctx context.Context, command *exec.Cmd) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return SpawnChild(command)
}
