//go:build unix

// Port of the Unix-only test of mj-cli/tests/acp.rs.

package main

import (
	"bufio"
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
	// Registered before the adapter's own cleanup, so the lock is let go only
	// once the adapter is gone and cannot start a daemon with it.
	t.Cleanup(func() { _ = lock.Close() })
	if locked, err := core.TryLockFile(lock, false); err != nil || !locked {
		t.Fatalf("hold the daemon startup lock: %t, %v", locked, err)
	}
	command := ownTestDaemons(mjCommand(t, "acp", "--workspace", "editor", "--on-exit", "destroy"))
	setEnv(command, "MJ_DATA_DIR", data)
	setEnv(command, "MJ_CONFIG_DIR", filepath.Join(storage, "config"))
	stdin, err := command.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer stdin.Close()
	stdoutLog, stderrLog := filepath.Join(storage, "stdout.log"), filepath.Join(storage, "stderr.log")
	stdout, err := os.Create(stdoutLog)
	if err != nil {
		t.Fatal(err)
	}
	defer stdout.Close()
	stderr, err := os.Create(stderrLog)
	if err != nil {
		t.Fatal(err)
	}
	defer stderr.Close()
	command.Stdout, command.Stderr = stdout, stderr
	adapter := spawn(t, command)
	written := func(log string) string {
		t.Helper()
		text, err := os.ReadFile(log)
		if err != nil {
			t.Fatal(err)
		}
		return string(text)
	}
	request := func(line, log, answer string) {
		t.Helper()
		if _, err := stdin.Write([]byte(line + "\n")); err != nil {
			t.Fatal(err)
		}
		waitUntil(t, time.Now().Add(60*time.Second), 20*time.Millisecond, func() bool {
			if status := adapter.tryWait(); status != nil {
				t.Fatalf("the adapter exited before it wrote %q: %v\n%s", answer, status, written(stderrLog))
			}
			return strings.Contains(written(log), answer)
		}, "the adapter did not write %q", answer)
	}
	request(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1}}`, stdoutLog, `"id":1`)
	// The notice is the evidence that the creation is stuck on the lock.
	request(`{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/work/project","mcpServers":[]}}`, stderrLog, startLockNotice)

	terminate := func() {
		t.Helper()
		if err := syscall.Kill(int(adapter.id()), syscall.SIGTERM); err != nil {
			t.Fatal(err)
		}
	}
	// The npm launcher delivers one stop twice, back to back.
	terminate()
	terminate()
	// Longer than the second in which the same signal counts as a duplicate.
	select {
	case <-adapter.done:
		t.Fatalf("one stop must leave the policy its wait: %v\n%s", adapter.wait(), written(stderrLog))
	case <-time.After(1500 * time.Millisecond):
	}
	terminate()
	select {
	case <-adapter.done:
	case <-time.After(10 * time.Second):
		t.Fatal("the repeated signal did not end the adapter")
	}
	said := written(stderrLog)
	if status := adapter.wait(); status.ExitCode() != 1 {
		t.Fatalf("exit = %v, want status 1\n%s", status, said)
	}
	if !strings.Contains(said, "before the --on-exit destroy policy completed") {
		t.Fatalf("stderr does not say the policy was cut short:\n%s", said)
	}
}
