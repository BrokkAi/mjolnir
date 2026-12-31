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

// testShortTempRoot is where a test makes a directory short enough for a
// socket path: /tmp, because macOS's own temporary directory is long and its
// sun_path holds 104 bytes.
func testShortTempRoot() string { return "/tmp" }

// testHostPath is an absolute path on this host spelled from a POSIX one.
func testHostPath(posix string) string { return posix }

// testShellCommand is the program, arguments and added environment that
// run script in a POSIX shell: `/bin/sh -c script`.
func testShellCommand(t *testing.T, script string) (string, []string, map[string]string) {
	t.Helper()
	return "/bin/sh", []string{"-c", script}, map[string]string{}
}

// testKillProcess kills pid at once.
func testKillProcess(pid int) error {
	return syscall.Kill(pid, syscall.SIGKILL)
}

// testStreamConn is one end of a local stream, as core's local sockets make
// it on this platform.
type testStreamConn = net.UnixConn

// testUnixStreamPair is tokio's UnixStream::pair: two connected Unix stream
// sockets.
func testUnixStreamPair(t *testing.T) (*testStreamConn, *testStreamConn) {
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

// testLinkWorkerImage hard-links this test's own executable at path.
func testLinkWorkerImage(t *testing.T, path string) {
	t.Helper()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Link(executable, path); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(path) })
}
