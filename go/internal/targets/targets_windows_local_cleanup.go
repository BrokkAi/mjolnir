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
	"io"
	"log/slog"
	"os"
	"os/exec"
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
// cancelled run stops partway through and leaves the rest in place; running
// the cleanup again removes what is left.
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
		if cancelled() {
			return nil, core.ErrOperationCancelled
		}
		if err := removeLocalWindowsTree(ctx, executor, path); err != nil {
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
// which ends when the worker's connection closes. Removal is retried while
// one of those refusals lasts, for the local cleanup, managed clones on this
// machine and `hel.exe worker windows-cleanup` on an SSH host, within one
// bound (WindowsCleanupAttempts, WindowsCleanupRetryMs); a path still held
// after the last attempt fails, naming the path and the error.
func RemoveWindowsTree(path string) error {
	return retryHeldPath("remove", path, func() error { return os.RemoveAll(path) })
}

// localWindowsRemoveArg is the argument that makes this program, run again,
// remove the tree whose path it reads on stdin (removeLocalWindowsTree). A
// test points it at a child that stops at a known place.
var localWindowsRemoveArg = "mj-remove-local-windows-tree"

func init() {
	if len(os.Args) == 2 && os.Args[1] == localWindowsRemoveArg {
		os.Exit(runLocalWindowsRemove())
	}
}

// runLocalWindowsRemove is the child of removeLocalWindowsTree.
func runLocalWindowsRemove() int {
	path, err := io.ReadAll(os.Stdin)
	if err == nil && len(path) == 0 {
		err = errors.New("no path to remove on stdin")
	}
	if err == nil {
		err = RemoveWindowsTree(string(path))
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}

// removeLocalWindowsTree is RemoveWindowsTree for a session's own worker or
// profile root, which a destroy or reset may cancel while it runs. No
// recursive removal can be asked to stop, so it runs in a child: this
// program again, started in the directory that holds it, which exists while
// it runs and lies outside every session root. Cancelling ctx or the
// executor ends the child and waits for it to exit, so nothing is removed
// after this returns, and the next cleanup removes what is left.
func removeLocalWindowsTree(ctx context.Context, executor core.CommandExecutor, path string) (err error) {
	// The child runs elsewhere, so a relative path is resolved here first.
	absolute, err := filepath.Abs(path)
	if err != nil {
		return fmt.Errorf("cannot remove %s: %w", path, err)
	}
	program, err := os.Executable()
	if err != nil {
		return fmt.Errorf("cannot remove %s: %w", path, err)
	}
	ctx, finish := core.CommandExecutorCancellationContext(ctx, executor, "remove "+path)
	defer finish(&err)
	command := exec.Command(program, localWindowsRemoveArg)
	command.Dir = filepath.Dir(program)
	output, err := core.CaptureWithInput(ctx, command, []byte(absolute))
	if err != nil {
		return fmt.Errorf("cannot remove %s: %w", path, err)
	}
	if !output.Status.Success() {
		return fmt.Errorf("remove %s: %s: %s", path, output.Status, strings.TrimSpace(string(output.Stderr)))
	}
	return nil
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
