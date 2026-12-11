//go:build windows

package main

import (
	"fmt"
	"golang.org/x/sys/windows"
	"unsafe"
)

type processMemoryCounters struct {
	cb, pageFaultCount                                                                                 uint32
	peakWorkingSetSize, workingSetSize, quotaPeakPagedPoolUsage, quotaPagedPoolUsage                   uintptr
	quotaPeakNonPagedPoolUsage, quotaNonPagedPoolUsage, pagefileUsage, peakPagefileUsage, privateUsage uintptr
}

func hostMemory() (string, uint64, error) {
	var counters processMemoryCounters
	counters.cb = uint32(unsafe.Sizeof(counters))
	proc := windows.NewLazySystemDLL("psapi.dll").NewProc("GetProcessMemoryInfo")
	result, _, err := proc.Call(uintptr(windows.CurrentProcess()), uintptr(unsafe.Pointer(&counters)), uintptr(counters.cb))
	if result == 0 {
		return "", 0, fmt.Errorf("GetProcessMemoryInfo: %w", err)
	}
	return "host_private_added_at_load_mib", uint64(counters.privateUsage), nil
}
