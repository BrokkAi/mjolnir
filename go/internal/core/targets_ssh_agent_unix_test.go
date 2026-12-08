//go:build unix

// Port of the tests in mj-core/src/targets/ssh_agent.rs.

package core

import (
	"net"
	"os"
	"path/filepath"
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
