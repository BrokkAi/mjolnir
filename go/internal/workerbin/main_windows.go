// Part of the port of mj-worker-bin/src/main.rs: its `cfg(windows)` arms.

//go:build windows

package workerbin

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
)

// workerJob is the job holding this worker process. It is never closed: the
// kernel closes it at process teardown, and closing it here would kill this
// process before its exit record and status are out (Rust `mem::forget`).
var workerJob *core.OwnedJob

// setupWorkerJob puts the worker in its own named kill-on-close job and
// creates its stop event, before the startup record, so a failure leaves an
// exit record naming the step.
func setupWorkerJob() error {
	pid := uint32(os.Getpid())
	birth, err := core.ProcessBirthIdentity(pid)
	if err != nil {
		return err
	}
	job, err := core.OwnedJobAssignCurrentProcessNamed(core.WorkerJobName(pid, birth))
	if err != nil {
		return err
	}
	workerJob = job
	if err := worker.CreateWorkerStopEvent(pid, birth); err != nil {
		return err
	}
	core.EnableWindowsWorkerSpawnGate()
	return nil
}

// finishAcpSupervisor ends the process with the supervisor's result: the
// stdin reader of a finished supervisor can outlive a child that exited
// first, so returning into shutdown could hang.
func finishAcpSupervisor(err error) error {
	if err != nil {
		slog.Error("ACP supervisor failed", "error", err.Error())
		os.Exit(1)
	}
	os.Exit(0)
	return nil
}

// workerLaunchLeaf declares `worker launch`, which exists only on Windows.
func workerLaunchLeaf(
	leaf func(name, about string, hidden bool, declare func(flags *pflag.FlagSet), command func() workerCommand) *cobra.Command,
	path func(flags *pflag.FlagSet, target *string, id, help string),
	text func(flags *pflag.FlagSet, target *string, id, help string),
	flag func(flags *pflag.FlagSet, target *bool, id, help string, hidden bool),
	launch *workerCommandLaunch,
) *cobra.Command {
	return leaf("launch", "Launch a detached native worker", false,
		func(flags *pflag.FlagSet) {
			path(flags, &launch.root, "root", "")
			path(flags, &launch.config, "config", "")
			text(flags, &launch.launchID, "launch_id", "")
			text(flags, &launch.launchRevision, "launch_revision", "")
			flag(flags, &launch.acceptEnclosingJob, "accept-enclosing-job",
				"Start the worker inside the enclosing job when the job does not allow breakaway", false)
		}, func() workerCommand { return *launch })
}

// launchDetachedWorker starts `worker run` detached and prints its pid.
func launchDetachedWorker(launch workerCommandLaunch) error {
	if !worker.ValidLaunchID(launch.launchID) {
		return fmt.Errorf("valid launch ID is required")
	}
	log := filepath.Join(launch.root, core.WorkerLaunchLogName(launch.launchID))
	executable, err := os.Executable()
	if err != nil {
		return err
	}
	args := []string{"worker", "run", "--root", launch.root, "--config", launch.config}
	if launch.launchID != "" {
		args = append(args, "--launch-id", launch.launchID, "--launch-revision", launch.launchRevision)
	}
	command := exec.Command(executable, args...)
	pid, stayedInJob, err := core.SpawnDetachedWorkerWindows(command, log, launch.acceptEnclosingJob)
	if err != nil {
		return err
	}
	if stayedInJob {
		slog.Warn("the Windows job around this launch does not allow breakaway, so the worker runs inside it and ends with it",
			"pid", pid)
	}
	return writeStdout([]byte(fmt.Sprintf("%d\n", pid)))
}

// acquireRootOwner takes ownership of a worker run's root. Windows has no
// login re-exec, so no descriptor or attempt to adopt.
func acquireRootOwner(root string, _ *int32, _ string) (*worker.WorkerRootOwner, error) {
	owner, err := worker.WorkerRootOwnerAcquirePublished(root)
	if err != nil {
		return nil, err
	}
	return owner, nil
}

func prepareRootOwner(owner *worker.WorkerRootOwner, _ bool) error {
	owner.ClearStartupRecords()
	return nil
}

// bootstrapLoginEnvironmentReexec is unreachable: bootstrapLoginEnvironment
// returns before it on Windows, which has no login re-exec.
func bootstrapLoginEnvironmentReexec(context.Context, workerCommand, bool, *worker.WorkerRootOwner) error {
	return nil
}
