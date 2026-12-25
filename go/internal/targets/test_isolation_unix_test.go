// Port of the tests in mj-targets/src/test_isolation.rs (Unix only, as in
// Rust).

//go:build unix

package targets

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// Hard-won: #1625: isolated tests leaked surviving process-group members on exit.
func TestIsolatedTestTerminatesItsProcessGroupOnExit(t *testing.T) {
	checkIsolatedProcessGroup(t, false)
}

// #2421: even a stopped child cannot outlive the parent test deadline.
func TestIsolatedTestTerminatesItsProcessGroupOnTimeout(t *testing.T) {
	checkIsolatedProcessGroup(t, true)
}

func checkIsolatedProcessGroup(t *testing.T, stop bool) {
	t.Helper()
	const socket = "MJ_TEST_ISOLATED_PGID_LEAK_SOCKET"
	if socketPath, ok := os.LookupEnv(socket); ok {
		stream, err := net.Dial("unix", socketPath)
		if err != nil {
			t.Fatalf("connect leak sentinel: %v", err)
		}
		descriptor, err := stream.(*net.UnixConn).File()
		if err != nil {
			t.Fatal(err)
		}
		command := exec.Command("sleep", "600")
		command.Stdin = descriptor
		// Intentionally left running without Wait to verify IsolatedTest
		// teardown.
		if err := command.Start(); err != nil {
			t.Fatalf("spawn sleep in isolated process group: %v", err)
		}
		if stop {
			fmt.Println("stopping child")
			fmt.Fprintln(os.Stderr, "sleep started")
			if err := syscall.Kill(os.Getpid(), syscall.SIGSTOP); err != nil {
				t.Fatal(err)
			}
			// The kernel may stop another thread first, so this one could
			// finish the test and exit before the stop takes effect (#2673).
			time.Sleep(time.Hour)
		}
		return
	}
	socketPath := filepath.Join(core.ShortTempDir(t), "sentinel.sock")
	listener, err := net.Listen("unix", socketPath)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	test := NewIsolatedTest(t.Name()).Env(socket, socketPath)
	if stop {
		recorder := &fatalRecorder{T: t, deadline: time.Now().Add(6 * time.Second)}
		failure := recorder.run(test)
		if time.Now().After(recorder.deadline) || !strings.Contains(failure, context.DeadlineExceeded.Error()) ||
			!strings.Contains(failure, "stopping child") || !strings.Contains(failure, "sleep started") {
			t.Fatalf("expected hard timeout with child output before parent deadline, got %q", failure)
		}
	} else {
		test.Run(t)
	}
	if err := listener.(*net.UnixListener).SetDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	sentinel, err := listener.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer sentinel.Close()
	// The kernel closes all file descriptors of a killed process even if
	// container PID 1 does not reap zombies, so EOF confirms termination.
	if err := sentinel.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	var byte [1]byte
	read, err := sentinel.Read(byte[:])
	if err != nil && !errors.Is(err, io.EOF) {
		t.Fatalf("isolated process-group member should be terminated on exit: %v", err)
	}
	if read != 0 {
		t.Fatal("sentinel stream must hit EOF once sleep is killed")
	}
}
