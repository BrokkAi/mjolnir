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
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/workerstore"
)

// testProcessExists reports whether pid names a running process.
func testProcessExists(pid int) bool {
	return client.ProcessIsAlive(uint32(pid))
}

// testShortTempRoot is where a test makes a directory short enough for a
// socket path: the temporary directory, which Windows keeps short.
func testShortTempRoot() string { return os.TempDir() }

// testHostPath is an absolute path on this host spelled from a POSIX one:
// on the temporary directory's drive, since a Windows path without one is
// not absolute.
func testHostPath(posix string) string {
	return filepath.VolumeName(os.TempDir()) + filepath.FromSlash(posix)
}

// testShellScriptEnv carries a script to Git's shell: the MSYS runtime
// rewrites quotes and backslashes on its Windows command line, so a script
// travels in the environment instead.
const testShellScriptEnv = "MJ_TEST_SHELL_SCRIPT"

// testShellCommand is the program, arguments and added environment that
// run script in a POSIX shell: Git for Windows' sh (core.POSIXShell).
func testShellCommand(t *testing.T, script string) (string, []string, map[string]string) {
	t.Helper()
	shell, err := core.POSIXShell()
	if err != nil {
		t.Fatal(err)
	}
	return shell, []string{"-c", `eval "$` + testShellScriptEnv + `"`}, map[string]string{testShellScriptEnv: script}
}

// testKillProcess terminates pid at once.
func testKillProcess(pid int) error {
	process, err := windows.OpenProcess(windows.PROCESS_TERMINATE, false, uint32(pid))
	if err != nil {
		return err
	}
	defer func() { _ = windows.CloseHandle(process) }()
	return windows.TerminateProcess(process, 1)
}

// testStreamConn is one end of a local stream, as core's local sockets make
// it on this platform.
type testStreamConn = net.TCPConn

// testUnixStreamPair is two connected local streams: a loopback TCP pair, as
// core's Windows sockets are. Windows' own AF_UNIX sockets are no stand-in: a
// read that starts just as the peer closes can wait forever (6 of 18,700
// closes on a CI runner, and none of 20,600 over TCP).
func testUnixStreamPair(t *testing.T) (*testStreamConn, *testStreamConn) {
	t.Helper()
	listener, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	dialed, err := net.DialTCP("tcp4", nil, listener.Addr().(*net.TCPAddr))
	if err != nil {
		t.Fatal(err)
	}
	server, err := listener.AcceptTCP()
	if err != nil {
		dialed.Close()
		t.Fatal(err)
	}
	return server, dialed
}

// testLinkWorkerImage hard-links this test's own executable at path. Windows
// deletes a link to a running image only with POSIX semantics, as the
// worker store does.
func testLinkWorkerImage(t *testing.T, path string) {
	t.Helper()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Link(executable, path); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := workerstore.RemoveWindowsWorkerPin("", path); err != nil {
			t.Errorf("remove worker image link: %v", err)
		}
	})
}
