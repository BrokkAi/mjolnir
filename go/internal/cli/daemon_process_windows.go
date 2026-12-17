// Port of mj-cli/src/daemon.rs: sysinfo's process table and the daemon
// termination on Windows.

package cli

import (
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

// childProcessIDs is every process whose parent is pid.
func childProcessIDs(pid uint32) []uint32 {
	snapshot, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return nil
	}
	defer windows.CloseHandle(snapshot)
	var entry windows.ProcessEntry32
	entry.Size = uint32(unsafe.Sizeof(entry))
	var children []uint32
	for err = windows.Process32First(snapshot, &entry); err == nil; err = windows.Process32Next(snapshot, &entry) {
		if entry.ParentProcessID == pid && entry.ProcessID != pid {
			children = append(children, entry.ProcessID)
		}
	}
	return children
}

// signalHostDaemon terminates the daemon metadata records: Windows has no
// SIGTERM, and the daemon has no console to receive Ctrl-Break. Windows does
// not reuse a PID while a handle to its process is open, so the process
// checked is the one terminated.
func signalHostDaemon(metadata *client.DaemonMetadata) error {
	handle, err := windows.OpenProcess(windows.PROCESS_TERMINATE, false, metadata.Pid)
	if err != nil {
		daemon, checkErr := hostPIDIsDaemon(metadata)
		if checkErr != nil {
			return checkErr
		}
		if daemon {
			return l10n.Errorf("open superseded Mjolnir daemon: %w", err)
		}
		return nil
	}
	defer windows.CloseHandle(handle)
	daemon, err := hostPIDIsDaemon(metadata)
	if err != nil {
		return err
	}
	if daemon {
		if err := windows.TerminateProcess(handle, 1); err != nil {
			return l10n.Errorf("stop superseded Mjolnir daemon: %w", err)
		}
	}
	return nil
}
