// Port of mj-client/src/executable.rs (Windows).

package client

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// ProcessRunsThisExecutable is whether process pid runs the same executable
// file as this process.
//
// Nil means the question could not be answered: the process is gone, or this
// platform does not expose a process's executable. A file at the process's
// pathname newer than the process's start also means a different build.
func ProcessRunsThisExecutable(pid uint32) (*bool, error) {
	started, path, ok := processExecutableAndStart(pid)
	if !ok || path == "" {
		return nil, nil
	}
	current, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("find this process's executable: %w", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			different := false
			return &different, nil
		}
		return nil, fmt.Errorf("inspect process executable: %w", err)
	}
	modified := info.ModTime().Unix()
	if modified < 0 {
		return nil, fmt.Errorf("inspect process executable: modification time %v is before the Unix epoch", info.ModTime())
	}
	same, err := sameExecutableFile(current, path)
	if err != nil {
		return nil, err
	}
	answer := same && uint64(modified) <= started
	return &answer, nil
}

// sameExecutableFile compares canonical paths. Windows refuses to overwrite
// or remove a running executable and only lets it be renamed, so a process's
// own pathname still names its file unless a newer file was put there, which
// the caller's time check catches.
func sameExecutableFile(current, other string) (bool, error) {
	left, err := core.Canonicalize(current)
	if err != nil {
		return false, err
	}
	right, err := core.Canonicalize(other)
	if err != nil {
		return false, err
	}
	return left == right, nil
}

// processExecutableAndStart is process pid's executable pathname and its
// start in Unix seconds, as sysinfo reports them; false when the process
// cannot be opened.
func processExecutableAndStart(pid uint32) (uint64, string, bool) {
	handle, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return 0, "", false
	}
	defer windows.CloseHandle(handle)
	var creation, exit, kernel, user windows.Filetime
	if err := windows.GetProcessTimes(handle, &creation, &exit, &kernel, &user); err != nil {
		return 0, "", false
	}
	nanos := creation.Nanoseconds()
	var started uint64
	if nanos > 0 {
		started = uint64(nanos / 1_000_000_000)
	}
	buffer := make([]uint16, windows.MAX_LONG_PATH)
	size := uint32(len(buffer))
	if err := windows.QueryFullProcessImageName(handle, 0, &buffer[0], &size); err != nil {
		return started, "", true
	}
	return started, windows.UTF16ToString(buffer[:size]), true
}

// processStartTime reads the system's process table. Opening the process
// instead is refused for those of other users and for protected ones.
func processStartTime(pid uint32) (int64, bool) {
	table := make([]byte, 1<<20)
	for {
		var needed uint32
		err := windows.NtQuerySystemInformation(windows.SystemProcessInformation,
			unsafe.Pointer(&table[0]), uint32(len(table)), &needed)
		if err == nil {
			break
		}
		if !errors.Is(err, windows.STATUS_INFO_LENGTH_MISMATCH) {
			return 0, false
		}
		// Processes can start between the two calls.
		table = make([]byte, max(int(needed), 2*len(table)))
	}
	for offset := uint32(0); ; {
		process := (*windows.SYSTEM_PROCESS_INFORMATION)(unsafe.Pointer(&table[offset]))
		if process.UniqueProcessID == uintptr(pid) {
			created := windows.Filetime{
				LowDateTime:  uint32(process.CreateTime),
				HighDateTime: uint32(process.CreateTime >> 32),
			}
			return created.Nanoseconds() / 1_000_000_000, process.CreateTime > 0
		}
		if process.NextEntryOffset == 0 {
			return 0, false
		}
		offset += process.NextEntryOffset
	}
}

// processExecutablePath asks the operating system for the process's
// executable pathname (Rust reads it through sysinfo).
func processExecutablePath(pid uint32) (string, bool) {
	_, path, ok := processExecutableAndStart(pid)
	return path, ok && path != ""
}

func runningExecutablePath() (string, bool) {
	path, err := os.Executable()
	return path, err == nil
}
