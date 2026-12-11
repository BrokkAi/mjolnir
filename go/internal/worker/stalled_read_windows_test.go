// The Windows form of the stalled read the worker's tests build: Windows has
// no FIFOs in the file system, but a named pipe blocks a reader the same way
// (stalled_read_unix_test.go has the Unix form).

package worker

import (
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"sync/atomic"
	"testing"

	"golang.org/x/sys/windows"
)

var testStalledReadPipes atomic.Uint64

// testStalledReadPipe is the server end of a named pipe that never writes.
type testStalledReadPipe struct {
	handle windows.Handle
	closed sync.Once
}

// Close ends the client's read. A closed handle's value can be reused, so
// it is closed once.
func (p *testStalledReadPipe) Close() error {
	var err error
	p.closed.Do(func() { err = windows.CloseHandle(p.handle) })
	return err
}

// testStalledRead is a path whose read blocks until the test ends it: a
// named pipe in place of the FIFO a Unix test puts at path. awaitReader
// waits until something has opened it for reading and returns the server
// end, whose Close ends the read.
func testStalledRead(t *testing.T, _ string) (string, func() io.Closer) {
	t.Helper()
	path := fmt.Sprintf(`\\.\pipe\mj-worker-test-%d-%d`, os.Getpid(), testStalledReadPipes.Add(1))
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	handle, err := windows.CreateNamedPipe(name, windows.PIPE_ACCESS_OUTBOUND,
		windows.PIPE_TYPE_BYTE|windows.PIPE_WAIT|windows.PIPE_REJECT_REMOTE_CLIENTS, 1, 0, 0, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	server := &testStalledReadPipe{handle: handle}
	t.Cleanup(func() { _ = server.Close() })
	return path, func() io.Closer {
		// ConnectNamedPipe waits for the reader's open, or reports that it
		// has already happened.
		if err := windows.ConnectNamedPipe(handle, nil); err != nil && !errors.Is(err, windows.ERROR_PIPE_CONNECTED) {
			t.Fatal(err)
		}
		return server
	}
}
