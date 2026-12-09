//go:build unix

// Port of the tests in mj-core/src/targets/ssh_agent.rs.

package core

import (
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
)

// sshAgentTestLock: the socket is process-wide state, so the tests that
// change it take turns.
var sshAgentTestLock sync.Mutex

// resetSSHAgentForTest forgets the recorded client socket.
func resetSSHAgentForTest() {
	sshAgentClientSocketMu.Lock()
	defer sshAgentClientSocketMu.Unlock()
	sshAgentClientSocket = nil
}

func TestALiveClientSocketWinsUntilTheAgentGoesAway(t *testing.T) {
	sshAgentTestLock.Lock()
	defer sshAgentTestLock.Unlock()
	resetSSHAgentForTest()
	// A short directory keeps the socket path inside the Unix limit.
	directory, err := os.MkdirTemp("/tmp", "agent")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(directory)
	socket := filepath.Join(directory, "agent.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	listener.(*net.UnixListener).SetUnlinkOnClose(false)
	// The agent accepts, so a connect proves it is reachable.
	go func() {
		for {
			connection, err := listener.Accept()
			if err != nil {
				return
			}
			connection.Close()
		}
	}()

	if !RecordClientSocket(socket) {
		t.Fatal("a live socket was not recorded")
	}
	if got, ok := ResolvedSocket(); !ok || got != socket {
		t.Fatalf("resolved = %q, %v", got, ok)
	}

	// A path that is not a socket never replaces the live one.
	regular := filepath.Join(directory, "not-a-socket")
	if err := os.WriteFile(regular, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if RecordClientSocket(regular) {
		t.Fatal("a regular file was recorded")
	}
	if got, ok := ResolvedSocket(); !ok || got != socket {
		t.Fatalf("resolved = %q, %v", got, ok)
	}

	// Once the agent is gone the recorded path is not offered again.
	listener.Close()
	if err := os.Remove(socket); err != nil {
		t.Fatal(err)
	}
	if got, ok := ResolvedSocket(); ok && got == socket {
		t.Fatalf("a dead socket %q was offered", got)
	}

	resetSSHAgentForTest()
}

// liveAgentSocketForTest starts a listening Unix socket agent.sock accepts
// connections on and returns its path; the caller closes the listener.
func liveAgentSocketForTest(t *testing.T) (*net.UnixListener, string) {
	t.Helper()
	directory, err := os.MkdirTemp("/tmp", "agent")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(directory) })
	socket := filepath.Join(directory, "agent.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	unixListener := listener.(*net.UnixListener)
	unixListener.SetUnlinkOnClose(false)
	go func() {
		for {
			connection, err := listener.Accept()
			if err != nil {
				return
			}
			connection.Close()
		}
	}()
	return unixListener, socket
}

// An ssh child with no explicit environment still inherits this process's
// environment when the agent socket is layered over it: appending
// SSH_AUTH_SOCK to a nil env gave the child only that one variable (#1881).
// A stale inherited SSH_AUTH_SOCK is replaced, not duplicated, as Rust's
// Command::env does.
func TestAnSSHChildInheritsTheEnvironmentWhenTheAgentSocketIsLayeredOverIt(t *testing.T) {
	sshAgentTestLock.Lock()
	defer sshAgentTestLock.Unlock()
	resetSSHAgentForTest()
	defer resetSSHAgentForTest()

	listener, socket := liveAgentSocketForTest(t)
	defer listener.Close()
	if !RecordClientSocket(socket) {
		t.Fatal("a live socket was not recorded")
	}
	t.Setenv("SSH_AUTH_SOCK", "/stale/agent.sock")
	// A test-owned sentinel stands in for the inherited environment: its
	// survival proves inheritance without ever printing inherited values
	// (which could carry host or CI credentials) into a failure.
	t.Setenv("MJ_TEST_SSH_AGENT_SENTINEL", "1")

	// Failure messages below name variables and counts only, never values
	// or the child's whole environment.
	assertChildEnvironment := func(spec *CommandSpec) {
		t.Helper()
		process := configuredCommand(spec)
		sockets, sentinels, stale := 0, 0, 0
		for _, entry := range process.Env {
			switch entry {
			case "SSH_AUTH_SOCK=" + socket:
				sockets++
			case "SSH_AUTH_SOCK=/stale/agent.sock":
				stale++
			case "MJ_TEST_SSH_AGENT_SENTINEL=1":
				sentinels++
			}
		}
		if sockets != 1 || stale != 0 {
			t.Fatalf("child SSH_AUTH_SOCK: %d live-socket entries, %d stale entries, want 1 and 0", sockets, stale)
		}
		if sentinels != 1 {
			t.Fatalf("child inherited MJ_TEST_SSH_AGENT_SENTINEL entries = %d, want exactly one", sentinels)
		}
		missing := 0
		for _, entry := range os.Environ() {
			name, _, _ := strings.Cut(entry, "=")
			if name == "SSH_AUTH_SOCK" {
				continue
			}
			if !slices.Contains(process.Env, entry) {
				missing++
			}
		}
		if missing != 0 {
			t.Fatalf("child environment lost %d inherited entries, want none", missing)
		}
	}

	assertChildEnvironment(&CommandSpec{Program: "ssh"})
	assertChildEnvironment(&CommandSpec{Program: "scp", Env: map[string]string{"MJ_TEST_MARKER": "1"}})
	if process := configuredCommand(&CommandSpec{Program: "scp", Env: map[string]string{"MJ_TEST_MARKER": "1"}}); !slices.Contains(process.Env, "MJ_TEST_MARKER=1") {
		t.Fatal("child environment lost the explicit MJ_TEST_MARKER entry")
	}
}
