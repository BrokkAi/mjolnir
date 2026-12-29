package core

import (
	"errors"
	"fmt"
	"os"
	"time"

	"golang.org/x/sys/windows"
)

// CurrentWorkerIdentity returns the current worker's process identity. Start
// is the Windows creation FILETIME in 100-nanosecond intervals since 1601.
func CurrentWorkerIdentity() (WorkerIdentity, error) {
	pid := uint32(os.Getpid())
	start, err := processCreationTime(windows.CurrentProcess())
	if err != nil {
		return WorkerIdentity{}, fmt.Errorf("get current process creation time: %w", err)
	}
	if start == 0 {
		return WorkerIdentity{}, errors.New("current process creation time unavailable")
	}
	return WorkerIdentity{Pid: pid, Start: start}, nil
}

func workerIdentityIsAlive(w WorkerIdentity) (bool, error) {
	handle, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, w.Pid)
	if errors.Is(err, windows.ERROR_INVALID_PARAMETER) || errors.Is(err, windows.ERROR_NOT_FOUND) {
		return false, nil
	}
	// Access denied is unknown, not proof of exit; report it to the caller.
	if err != nil {
		return false, fmt.Errorf("open process %d: %w", w.Pid, err)
	}
	defer windows.CloseHandle(handle)
	start, err := processCreationTime(handle)
	if err != nil {
		return false, fmt.Errorf("get process times: %w", err)
	}
	if start == 0 {
		return false, fmt.Errorf("creation time unavailable for process %d", w.Pid)
	}
	if start != w.Start {
		return false, nil
	}
	var creation, exit, kernel, user windows.Filetime
	if err := windows.GetProcessTimes(handle, &creation, &exit, &kernel, &user); err != nil {
		return false, fmt.Errorf("get process exit time: %w", err)
	}
	return exit.HighDateTime == 0 && exit.LowDateTime == 0, nil
}

// WindowsWorkerIdentity parses the birth identity published in a worker's control record.
func WindowsWorkerIdentity(pid uint32, birth string) (WorkerIdentity, error) {
	start, ok := parseWindowsBirthFiletime(birth)
	if !ok || pid == 0 || start == 0 {
		return WorkerIdentity{}, errors.New("invalid Windows worker process identity")
	}
	return WorkerIdentity{Pid: pid, Start: start}, nil
}

// WaitWorkerExit waits up to timeout for the process w names to exit, and
// returns nil when it exits or the timeout passes. A process that is gone, or
// whose pid now names a later process, has exited.
func WaitWorkerExit(w WorkerIdentity, timeout time.Duration) error {
	handle, err := windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_QUERY_LIMITED_INFORMATION, false, w.Pid)
	if errors.Is(err, windows.ERROR_INVALID_PARAMETER) || errors.Is(err, windows.ERROR_NOT_FOUND) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("open process %d: %w", w.Pid, err)
	}
	defer func() { _ = windows.CloseHandle(handle) }()
	start, err := processCreationTime(handle)
	if err != nil {
		return fmt.Errorf("get process times: %w", err)
	}
	if start != w.Start {
		return nil
	}
	millis := uint32(min(max(timeout, 0).Milliseconds(), int64(windows.INFINITE-1)))
	event, err := windows.WaitForSingleObject(handle, millis)
	switch {
	case err != nil:
		return fmt.Errorf("wait for process %d: %w", w.Pid, err)
	case event == windows.WAIT_OBJECT_0, event == uint32(windows.WAIT_TIMEOUT):
		return nil
	default:
		return fmt.Errorf("wait for process %d: unexpected wait result %d", w.Pid, event)
	}
}
