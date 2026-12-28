// Removing a local Windows session's state, in Go.
//
// On a Windows SSH host, the cleanup worker stops the worker and removes
// the session's directories through the pinned helper. A local Windows root is a
// directory of this machine, so the same steps run here: the worker's own
// `hel.exe worker stop` ends its job first, and only then are the files
// removed (a surviving writer would recreate what was removed under it).

package targets

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// localStop is how a localWindowsCleanup stops the worker before removing
// its files.
type localStop int

const (
	// localStopNone: the caller holds proof the worker already stopped.
	localStopNone localStop = iota
	// localStopKill: `worker stop --kill`, for a root that is removed next.
	localStopKill
)

// localWindowsCleanup is the step of a WorkerControlPlan that stops a local
// Windows worker and removes files of the session on this machine.
type localWindowsCleanup struct {
	root    string
	stop    localStop
	purpose string
	// remove is every path removed after the stop, with what is under it.
	remove []string
}

// run stops the worker, when the root has one, then removes the paths. A
// cancelled run stops between filesystem operations and leaves the rest in
// place; running the cleanup again removes what is left.
func (c *localWindowsCleanup) run(ctx context.Context, executor core.CommandExecutor, stager ControlWorkerStager) ([]core.CommandOutput, error) {
	cancelled := func() bool { return ctx.Err() != nil || executor.CancellationRequested() }
	var outputs []core.CommandOutput
	if c.stop != localStopNone {
		if cancelled() {
			return nil, core.ErrOperationCancelled
		}
		control := ControlCommand{
			command:     WindowsTarget{}.ControlCommand(c.root, "stop", c.stop == localStopKill).WithPurpose(c.purpose),
			localWorker: &localWorkerControl{root: c.root},
		}

		output, answered, err := control.localWorker.answerWithoutWorker(stager)
		fallback := false
		if err != nil {
			present, existsErr := LocalWorkerBinaryExists(c.root)
			fallback = (!present && existsErr == nil) || errors.Is(existsErr, errLocalWorkerNotRegular)
		} else if !answered {
			output, err = executor.Execute(&control.command)
			if err != nil {
				fallback = isUnstartableLocalWindowsWorker(control.command.Program, err)
			} else {
				output, err = core.CheckedCommandOutput(&control.command, output)
			}
		}
		if err != nil {
			if errors.Is(err, core.ErrOperationCancelled) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || cancelled() {
				return nil, err
			}
			if !fallback || c.stop != localStopKill || stager == nil {
				return nil, err
			}
			output = core.CommandOutput{}
		}
		if cancelled() {
			return nil, core.ErrOperationCancelled
		}
		if c.stop == localStopKill {
			if stager == nil {
				return nil, errors.New("cannot stop the local Windows worker without a control stager")
			}
			if stopErr := stager.StopLocalWindowsOwner(c.root); stopErr != nil {
				return nil, fmt.Errorf("%s: %w", c.purpose, stopErr)
			}
			if cancelled() {
				return nil, core.ErrOperationCancelled
			}
		}

		outputs = append(outputs, output)
	}
	for _, path := range c.remove {
		if err := removeLocalWindowsTree(path, cancelled); err != nil {
			return nil, fmt.Errorf("%s: %w", c.purpose, err)
		}
	}
	return outputs, nil
}

// A failed process start can be repaired by stopping the owner in-process.
// Do not interpret failures after the worker started as an unloadable image.
func isUnstartableLocalWindowsWorker(executable string, err error) bool {
	var pathErr *os.PathError
	if !errors.As(err, &pathErr) || !strings.EqualFold(filepath.Clean(pathErr.Path), filepath.Clean(executable)) {
		return false
	}
	// ERROR_BAD_EXE_FORMAT is 193 and ERROR_EXE_MACHINE_TYPE_MISMATCH
	// is 216 in the Windows system error codes.
	return errors.Is(pathErr, os.ErrNotExist) || errors.Is(pathErr, os.ErrPermission) || errors.Is(pathErr, syscall.Errno(193)) || errors.Is(pathErr, syscall.Errno(216))
}

// RemoveWindowsTree removes path and everything under it, a path that is
// already gone included, with os.RemoveAll.
//
// Windows refuses to delete a file another process still has open, or an
// executable a process still runs. Once `worker stop` has ended the worker's
// job, the processes still holding files in the root are ones that are
// exiting, such as the daemon's `hel.exe worker proxy` for the session,
// which ends when the worker's connection closes. Removal of what is left is
// retried while one of those refusals lasts, for the local cleanup, managed
// clones on this machine and `hel.exe worker windows-cleanup` on an SSH
// host, within one bound (WindowsCleanupAttempts, WindowsCleanupRetryMs); a
// path still held after the last attempt fails, naming the path and the
// error.
func RemoveWindowsTree(path string) error {
	return retryHeldPath("remove", path, nil, func() error { return os.RemoveAll(path) })
}

// removeLocalWindowsTree is RemoveWindowsTree for a session's own worker or
// profile root, which a destroy or reset may cancel: it asks cancelled
// before each filesystem operation (core.RemoveTreeUnless) and during each
// wait.
func removeLocalWindowsTree(path string, cancelled func() bool) error {
	return retryHeldPath("remove", path, cancelled, func() error { return core.RemoveTreeUnless(path, cancelled) })
}

// RenameRetiredTree waits for transient Windows handles just like deletion.
// On other hosts heldByAnotherProcess is always false.
func RenameRetiredTree(path, destination string) error {
	return retryHeldPath("rename", path, nil, func() error { return os.Rename(path, destination) })
}

// retryHeldPath runs work again while Windows reports a held handle. A
// cancellation, whether work reports it or cancelled (nil: never) answers it
// during a wait, is returned as it is.
func retryHeldPath(action, path string, cancelled func() bool, work func() error) error {
	if cancelled == nil {
		cancelled = func() bool { return false }
	}
	for attempt := 1; ; attempt++ {
		err := work()
		if err == nil {
			if attempt > 1 {
				slog.Debug("completed local Windows cleanup after retrying", "action", action,
					"path", path, "attempts", attempt)
			}
			return nil
		}
		if errors.Is(err, core.ErrOperationCancelled) {
			return err
		}
		if !heldByAnotherProcess(err) || attempt == WindowsCleanupAttempts {
			return fmt.Errorf("cannot %s %s: %w", action, path, err)
		}
		if !core.SleepUnlessCancelled(WindowsCleanupRetryMs*time.Millisecond, cancelled) {
			return core.ErrOperationCancelled
		}
	}
}
