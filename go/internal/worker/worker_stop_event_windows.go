//go:build windows

package worker

import (
	"fmt"
	"log/slog"
	"os"
	"syscall"

	"golang.org/x/sys/windows"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// workerStopEvent is this worker's stop event (core.WorkerStopEventName): a
// graceful `worker stop` sets it where Unix sends SIGTERM. Like the worker's
// job it is never closed. The kernel closes it as the process ends, so the
// name stays valid for as long as this process can hold its root's lock, and
// a stop that finds no event knows the worker predates it.
var workerStopEvent windows.Handle

// CreateWorkerStopEvent creates the stop event of the worker with this pid
// and process birth, the running process. A worker calls it before it writes
// the startup record that lets a stop find the event's name.
func CreateWorkerStopEvent(pid uint32, birth string) error {
	event, err := core.CreateNamedEvent(core.WorkerStopEventName(pid, birth))
	if err != nil {
		return fmt.Errorf("create worker stop event: %w", err)
	}
	workerStopEvent = event
	return nil
}

// notifyExternalStop delivers SIGTERM to stops once the stop event is set,
// as signal.Notify would, until the returned function is called. A process
// without a stop event never delivers one. The event is manual-reset, so a
// stop requested before this call is delivered at once.
func notifyExternalStop(stops chan<- os.Signal) (func(), error) {
	if workerStopEvent == 0 {
		return func() {}, nil
	}
	quit, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		return nil, fmt.Errorf("create the stop event listener: %w", err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		event, err := windows.WaitForMultipleObjects([]windows.Handle{workerStopEvent, quit}, false, windows.INFINITE)
		switch {
		case err != nil:
			// A stop now waits out its grace and terminates the job.
			slog.Error("failed to wait for the worker stop event", "error", err)
		case event == windows.WAIT_OBJECT_0:
			select {
			case stops <- syscall.SIGTERM:
			default:
				// A full channel already holds a stop.
			}
		}
	}()
	return func() {
		if err := windows.SetEvent(quit); err != nil {
			slog.Error("failed to end the stop event listener", "error", err)
			return
		}
		<-done
		_ = windows.CloseHandle(quit)
	}, nil
}
