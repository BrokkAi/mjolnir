//go:build windows

package main

import "golang.org/x/sys/windows"

// stillActive is the exit code of a process that has not exited.
const stillActive = 259

// processExistsOnOtherPlatform is processExists on Windows: the process can
// be opened and has no exit code yet.
func processExistsOnOtherPlatform(pid uint32) bool {
	handle, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return false
	}
	defer windows.CloseHandle(handle)
	var code uint32
	if err := windows.GetExitCodeProcess(handle, &code); err != nil {
		return false
	}
	return code == stillActive
}
