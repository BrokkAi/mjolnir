// Package workerstore owns the Windows worker's filesystem store.
package workerstore

import (
	"errors"
	"strings"
)

// WindowsStoreDigestMismatchExitCode is the POSIX publisher's digest mismatch status.
const WindowsStoreDigestMismatchExitCode = 77

// ErrWindowsStoreDigestMismatch identifies a repairable store digest mismatch.
var ErrWindowsStoreDigestMismatch = errors.New("Windows worker digest mismatch")

// IsTransferDirectory identifies a private upload or transport directory
// in a worker binary store.
func IsTransferDirectory(name string) bool {
	return strings.HasPrefix(name, ".upload-") || strings.HasPrefix(name, ".transport-")
}
