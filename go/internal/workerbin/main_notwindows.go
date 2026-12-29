// Part of the port of mj-worker-bin/src/main.rs: the arms `cfg(windows)`
// leaves out elsewhere.

//go:build !windows

package workerbin

import (
	"errors"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

// setupWorkerJob does nothing without Windows job objects.
func setupWorkerJob() error { return nil }

// finishAcpSupervisor returns the supervisor's result unchanged.
func finishAcpSupervisor(err error) error { return err }

// workerLaunchLeaf declares nothing: `worker launch` exists only on Windows.
func workerLaunchLeaf(
	_ func(name, about string, hidden bool, declare func(flags *pflag.FlagSet), command func() workerCommand) *cobra.Command,
	_ func(flags *pflag.FlagSet, target *string, id, help string),
	_ func(flags *pflag.FlagSet, target *string, id, help string),
	_ func(flags *pflag.FlagSet, target *bool, id, help string, hidden bool),
	_ *workerCommandLaunch,
) *cobra.Command {
	return nil
}

// launchDetachedWorker is unreachable: the command is never parsed here.
func launchDetachedWorker(workerCommandLaunch) error {
	return errors.New("worker launch requires Windows")
}

// runWindowsHostCapacity is unreachable in use: only Windows hosts are asked.
func runWindowsHostCapacity() error {
	return errors.New("windows-host-capacity requires Windows")
}
