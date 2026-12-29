//go:build windows

package core

import (
	"errors"

	"golang.org/x/sys/windows"
)

// WindowsOnlineCPUs is the number of logical processors this machine has
// active, across all processor groups.
func WindowsOnlineCPUs() (uint32, error) {
	count := windows.GetActiveProcessorCount(windows.ALL_PROCESSOR_GROUPS)
	if count == 0 {
		return 0, errors.New("could not read the machine's online CPU count")
	}
	return count, nil
}
