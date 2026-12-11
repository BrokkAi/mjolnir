// The Unix forms of the stalled reads the worker's tests build: FIFOs in the
// file system, which Windows does not have (stalled_read_windows_test.go
// uses a named pipe; acp_tests_nonunix_test.go says there are no FIFOs).

//go:build unix

package worker

import (
	"io"
	"os"
	"syscall"
	"testing"
)

// acpTestsHasFifos says whether this platform has the FIFOs the fifo-load
// phase stalls a read on (Rust: cfg(unix)).
const acpTestsHasFifos = true

func acpTestsMkfifo(path string) error {
	return syscall.Mkfifo(path, 0o600)
}

// testStalledRead is a path whose read blocks until the test ends it, here a
// FIFO at path. awaitReader waits until something has opened it for reading
// and returns the writer, whose Close ends the read.
func testStalledRead(t *testing.T, path string) (string, func() io.Closer) {
	t.Helper()
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Fatal(err)
	}
	return path, func() io.Closer {
		// Opening the write end waits for the reader's open.
		writer, err := os.OpenFile(path, os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		return writer
	}
}
