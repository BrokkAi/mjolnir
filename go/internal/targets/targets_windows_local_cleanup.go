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
	// recreate is a directory created again afterwards, or "".
	recreate string
}

// run stops the worker, when the root has one, then removes the paths.
func (c *localWindowsCleanup) run(executor core.CommandExecutor, stager ControlWorkerStager) ([]core.CommandOutput, error) {
	var outputs []core.CommandOutput
	if c.stop != localStopNone {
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
			if errors.Is(err, core.ErrOperationCancelled) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || executor.CancellationRequested() {
				return nil, err
			}
			if !fallback || c.stop != localStopKill || stager == nil {
				return nil, err
			}
			output = core.CommandOutput{}
		}
		if executor.CancellationRequested() {
			return nil, core.ErrOperationCancelled
		}
		if c.stop == localStopKill {
			if stager == nil {
				return nil, errors.New("cannot stop the local Windows worker without a control stager")
			}
			if stopErr := stager.StopLocalWindowsOwner(c.root); stopErr != nil {
				return nil, fmt.Errorf("%s: %w", c.purpose, stopErr)
			}
			if executor.CancellationRequested() {
				return nil, core.ErrOperationCancelled
			}
		}

		outputs = append(outputs, output)
	}
	for _, path := range c.remove {
		if executor.CancellationRequested() {
			return nil, core.ErrOperationCancelled
		}
		if err := removeLocalWindowsTree(path); err != nil {
			return nil, fmt.Errorf("%s: %w", c.purpose, err)
		}
	}
	if c.recreate != "" {
		if err := os.MkdirAll(c.recreate, 0o700); err != nil {
			return nil, fmt.Errorf("%s: recreate %s: %w", c.purpose, c.recreate, err)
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

// removeLocalWindowsTree removes path and everything under it; a path that
// is already gone is removed.
//
// Windows refuses to delete a file another process still has open, or an
// executable a process still runs. Once `worker stop` has ended the worker's
// job, the processes still holding files in the root are ones that are
// exiting, such as this daemon's `hel.exe worker proxy` for the session,
// which ends when the worker's connection closes. Removal is retried while
// one of those refusals lasts, as the SSH cleanup retries it, within the
// same bound (WindowsCleanupAttempts, WindowsCleanupRetryMs); a path still
// held after the last attempt fails, naming the path and the error.
func removeLocalWindowsTree(path string) error {
	return retryHeldPath("remove", path, func() error { return os.RemoveAll(path) })
}

// RenameRetiredTree waits for transient Windows handles just like deletion.
// On other hosts heldByAnotherProcess is always false.
func RenameRetiredTree(path, destination string) error {
	return retryHeldPath("rename", path, func() error { return os.Rename(path, destination) })
}

func retryHeldPath(action, path string, work func() error) error {
	for attempt := 1; ; attempt++ {
		err := work()
		if err == nil {
			if attempt > 1 {
				slog.Debug("completed local Windows cleanup after retrying", "action", action,
					"path", path, "attempts", attempt)
			}
			return nil
		}
		if !heldByAnotherProcess(err) || attempt == WindowsCleanupAttempts {
			return fmt.Errorf("cannot %s %s: %w", action, path, err)
		}
		time.Sleep(WindowsCleanupRetryMs * time.Millisecond)
	}
}
