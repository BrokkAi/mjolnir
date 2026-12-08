//go:build unix

// Port of the Unix-only test of mj-cli/tests/acp.rs.

package main

import (
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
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
	command := exec.Command(mjExecutable, "acp", "--workspace", "editor", "--on-exit", "destroy")
	command.Env = isolatedEnvironment(data, config)
	stdin, err := command.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := command.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := core.SpawnChild(command); err != nil {
		t.Fatalf("start the adapter: %v", err)
	}
	t.Cleanup(func() {
		_ = command.Process.Kill()
		_ = command.Wait()
	})
	// One small request and one line of answer: the handshake proves the
	// adapter is serving, and so is already listening for the signal.
	if _, err := stdin.Write([]byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1}}` + "\n")); err != nil {
		t.Fatal(err)
	}
	answered := make(chan string, 1)
	go func() {
		line := make([]byte, 0, 512)
		one := make([]byte, 1)
		for {
			n, err := stdout.Read(one)
			if n == 1 {
				line = append(line, one[0])
				if one[0] == '\n' {
					break
				}
			}
			if err != nil {
				break
			}
		}
		answered <- string(line)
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

	if err := syscall.Kill(command.Process.Pid, syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	exited := make(chan error, 1)
	go func() { exited <- command.Wait() }()
	select {
	case err := <-exited:
		if err != nil {
			t.Fatalf("the signal ends the adapter through its exit path, not by killing it: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the adapter leaves after the signal")
	}

	if exists(filepath.Join(data, "daemon.json")) {
		t.Fatal("an adapter with no sessions has nothing to retire and no daemon to reach")
	}
	_ = stdin.Close()
}
