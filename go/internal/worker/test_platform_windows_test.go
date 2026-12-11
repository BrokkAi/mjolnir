// The Windows forms of the process probes the worker's tests share
// (test_platform_unix_test.go has the Unix forms).

package worker

import (
	"net"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/windows"

	"github.com/BrokkAi/mjolnir/go/internal/client"
)

// testProcessExists reports whether pid names a running process.
func testProcessExists(pid int) bool {
	return client.ProcessIsAlive(uint32(pid))
}

// testKillProcess terminates pid at once.
func testKillProcess(pid int) error {
	process, err := windows.OpenProcess(windows.PROCESS_TERMINATE, false, uint32(pid))
	if err != nil {
		return err
	}
	defer windows.CloseHandle(process)
	return windows.TerminateProcess(process, 1)
}

// testUnixStreamPair is tokio's UnixStream::pair: two connected Unix stream
// sockets. Windows has AF_UNIX stream sockets but no socketpair, so one end
// is accepted from a listener that is gone once they are connected.
func testUnixStreamPair(t *testing.T) (*net.UnixConn, *net.UnixConn) {
	t.Helper()
	// A socket's path is limited to 108 bytes; a test's own temporary
	// directory can be longer.
	directory, err := os.MkdirTemp("", "mjsp")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(directory)
	address := &net.UnixAddr{Name: filepath.Join(directory, "s"), Net: "unix"}
	listener, err := net.ListenUnix("unix", address)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	type accepted struct {
		conn *net.UnixConn
		err  error
	}
	accepts := make(chan accepted, 1)
	go func() {
		conn, err := listener.AcceptUnix()
		accepts <- accepted{conn, err}
	}()
	dialed, err := net.DialUnix("unix", nil, address)
	if err != nil {
		t.Fatal(err)
	}
	server := <-accepts
	if server.err != nil {
		dialed.Close()
		t.Fatal(server.err)
	}
	return server.conn, dialed
}
