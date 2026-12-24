//go:build unix

// Port of the Unix-only test of mj-cli/tests/acp.rs.

package main

import (
	"bufio"
	"io"
	"os"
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

// Hard-won: #2281: every signal after the first was swallowed, so an exit
// policy that could not reach a daemon kept the adapter alive until SIGKILL.
func TestARepeatedSignalEndsAnAdapterWhoseExitPolicyIsStuck(t *testing.T) {
	t.Parallel()
	storage := t.TempDir()
	data := filepath.Join(storage, "data")
	storeWithEditorWorkspace(t, data)
	// Another client holds the daemon startup lock and never lets go, so the
	// creation below cannot reach a daemon and the policy waits for it.
	lock, err := os.OpenFile(core.DataLayoutAt(data).DaemonStartLock(), os.O_CREATE|os.O_RDWR, 0o666)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if locked, err := core.TryLockFile(lock, false); err != nil || !locked {
		t.Fatalf("hold the daemon startup lock: %t, %v", locked, err)
	}
	command := mjCommand(t, "acp", "--workspace", "editor", "--on-exit", "destroy")
	setEnv(command, "MJ_DATA_DIR", data)
	setEnv(command, "MJ_CONFIG_DIR", filepath.Join(storage, "config"))
	stdin, err := command.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer stdin.Close()
	stdout, err := command.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	// Not StderrPipe: spawn reaps the adapter at once, which closes that pipe
	// and can lose the last line. Reaping waits for this one to be read.
	stderrPipe, stderrWriter := io.Pipe()
	command.Stderr = stderrWriter
	adapter := spawn(t, command)
	// A test that fails stops reading, which must not hold up the reaping.
	t.Cleanup(func() { _ = stderrPipe.Close() })
	go func() {
		<-adapter.done
		_ = stderrWriter.Close()
	}()
	request := func(line string) {
		t.Helper()
		if _, err := stdin.Write([]byte(line + "\n")); err != nil {
			t.Fatal(err)
		}
	}
	request(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1}}`)
	if line, err := bufio.NewReader(stdout).ReadString('\n'); err != nil || !strings.Contains(line, `"id":1`) {
		t.Fatalf("answer = %q, %v", line, err)
	}
	request(`{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/work/project","mcpServers":[]}}`)
	// The adapter says it is waiting for the lock once it has waited a few
	// seconds, which is how the creation is known to be stuck on it.
	stderr := bufio.NewReader(stderrPipe)
	if line, err := stderr.ReadString('\n'); err != nil || !strings.Contains(line, "waiting for another client") {
		t.Fatalf("stderr = %q, %v", line, err)
	}
	reported := make(chan string, 1)
	go func() {
		rest, _ := io.ReadAll(stderr)
		reported <- string(rest)
	}()

	terminate := func() {
		t.Helper()
		if err := syscall.Kill(int(adapter.id()), syscall.SIGTERM); err != nil {
			t.Fatal(err)
		}
	}
	terminate()
	select {
	case <-adapter.done:
		t.Fatalf("one signal must leave the policy its wait: %v\n%s", adapter.wait(), <-reported)
	case <-time.After(time.Second):
	}
	terminate()
	select {
	case <-adapter.done:
	case <-time.After(10 * time.Second):
		t.Fatal("the repeated signal did not end the adapter")
	}
	said := <-reported
	if status := adapter.wait(); status.ExitCode() != 1 {
		t.Fatalf("exit = %v, want status 1\n%s", status, said)
	}
	if !strings.Contains(said, "before the --on-exit destroy policy completed") {
		t.Fatalf("stderr does not say the policy was cut short:\n%s", said)
	}
}
