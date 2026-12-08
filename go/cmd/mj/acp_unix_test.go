//go:build unix

// Port of the Unix-only test of mj-cli/tests/acp.rs.

package main

import (
	"bufio"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// A consumer that stops its agent with a signal rather than closing the pipe
// still gets its exit policy, and an adapter that created nothing has nothing
// to retire, so it leaves promptly and successfully without reaching for a
// daemon.
func TestATerminatedAdapterAppliesItsExitPolicyAndExitsCleanly(t *testing.T) {
	storage := t.TempDir()
	data := filepath.Join(storage, "data")
	config := filepath.Join(storage, "config")
	storeWithEditorWorkspace(t, data)
	command := mjCommand(t, "acp", "--workspace", "editor", "--on-exit", "destroy")
	setEnv(command, "MJ_DATA_DIR", data)
	setEnv(command, "MJ_CONFIG_DIR", config)
	stdin, err := command.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := command.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	adapter := spawn(t, command)
	// One small request and one line of answer: the handshake proves the
	// adapter is serving, and so is already listening for the signal.
	if _, err := stdin.Write([]byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1}}` + "\n")); err != nil {
		t.Fatal(err)
	}
	answered := make(chan string, 1)
	go func() {
		line, _ := bufio.NewReader(stdout).ReadString('\n')
		answered <- line
	}()
	var answer string
	select {
	case answer = <-answered:
	case <-time.After(30 * time.Second):
		t.Fatal("the adapter answers the handshake")
	}
	if !strings.Contains(answer, `"id":1`) {
		t.Fatalf("answer = %q", answer)
	}

	if err := syscall.Kill(int(adapter.id()), syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case <-adapter.done:
	case <-time.After(30 * time.Second):
		t.Fatal("the adapter leaves after the signal")
	}
	if status := adapter.wait(); !status.Success() {
		t.Fatalf("the signal ends the adapter through its exit path, not by killing it: %v", status)
	}

	if exists(filepath.Join(data, "daemon.json")) {
		t.Fatal("an adapter with no sessions has nothing to retire and no daemon to reach")
	}
	_ = stdin.Close()
}
