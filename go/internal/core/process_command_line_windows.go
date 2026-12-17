package core

import (
	"unsafe"

	"golang.org/x/sys/windows"
)

// ProcessCommandLine is a process's arguments, from the command line the
// process was started with (ProcessCommandLineInformation), split as the
// C runtime splits it. False when the process cannot be read.
func ProcessCommandLine(pid uint32) ([]string, bool) {
	handle, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return nil, false
	}
	defer windows.CloseHandle(handle)
	var needed uint32
	buffer := make([]byte, 4096)
	for {
		err := windows.NtQueryInformationProcess(handle, windows.ProcessCommandLineInformation,
			unsafe.Pointer(&buffer[0]), uint32(len(buffer)), &needed)
		if err == nil {
			break
		}
		if needed <= uint32(len(buffer)) {
			return nil, false
		}
		buffer = make([]byte, needed)
	}
	text := (*windows.NTUnicodeString)(unsafe.Pointer(&buffer[0])).String()
	if text == "" {
		return []string{}, true
	}
	arguments, err := windows.DecomposeCommandLine(text)
	if err != nil {
		return nil, false
	}
	return arguments, true
}
