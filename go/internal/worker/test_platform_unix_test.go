// The Unix forms of the process probes the worker's tests share: a signal
// to a pid, and a connected pair of Unix stream sockets from socketpair(2).
// test_platform_windows_test.go has the Windows forms.

//go:build unix

package worker

import (
	"fmt"
	"net"
	"os"
	"syscall"
	"testing"
)

// testProcessExists reports whether pid names a process: signal 0 only
// probes, and a zombie still exists.
func testProcessExists(pid int) bool {
	return syscall.Kill(pid, 0) == nil
}

// testKillProcess kills pid at once.
func testKillProcess(pid int) error {
	return syscall.Kill(pid, syscall.SIGKILL)
}

// testUnixStreamPair is tokio's UnixStream::pair: two connected Unix stream
// sockets.
func testUnixStreamPair(t *testing.T) (*net.UnixConn, *net.UnixConn) {
	t.Helper()
	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	conns := make([]*net.UnixConn, 2)
	for index, fd := range fds {
		syscall.CloseOnExec(fd)
		file := os.NewFile(uintptr(fd), fmt.Sprintf("socketpair-%d", index))
		conn, err := net.FileConn(file)
		file.Close()
		if err != nil {
			t.Fatal(err)
		}
		conns[index] = conn.(*net.UnixConn)
	}
	return conns[0], conns[1]
}
