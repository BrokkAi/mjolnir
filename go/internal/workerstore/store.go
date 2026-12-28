// Package workerstore owns the Windows worker's filesystem store.
package workerstore

import "errors"

// WindowsStoreDigestMismatchExitCode is the POSIX publisher's digest mismatch status.
const WindowsStoreDigestMismatchExitCode = 77

// ErrWindowsStoreDigestMismatch identifies a repairable store digest mismatch.
var ErrWindowsStoreDigestMismatch = errors.New("Windows worker digest mismatch")
