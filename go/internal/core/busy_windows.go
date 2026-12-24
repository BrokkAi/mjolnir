//go:build windows

package core

import (
	"errors"
	"time"

	"golang.org/x/sys/windows"
)

// RetryWhileBusy repeats an operation Windows refuses while another process,
// often a virus scanner reading a file just written, holds a handle on it, for
// up to two seconds, as Go's own toolchain does (cmd/go's robustio).
func RetryWhileBusy(operation func() error) error {
	deadline := time.Now().Add(2 * time.Second)
	wait := time.Millisecond
	for {
		err := operation()
		busy := errors.Is(err, windows.ERROR_ACCESS_DENIED) || errors.Is(err, windows.ERROR_SHARING_VIOLATION)
		if !busy || time.Now().After(deadline) {
			return err
		}
		time.Sleep(wait)
		wait = min(2*wait, 100*time.Millisecond)
	}
}
