//go:build unix

// Port of the tests in mj-accounts/src/login_terminal.rs (Rust:
// `#[cfg(all(test, unix))]`).

package accounts

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"os/signal"
	"syscall"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/client"
)

// Hard-won: 29354e991: a disconnect left the root blocked writing to a full PTY while cleanup waited for its exit.
func TestDisconnectCleanupDrainsOutputTheExitingRootWrites(t *testing.T) {
	// The daemon handles SIGHUP, so a login root starts with its default
	// action. Without this, a test started under nohup would pass its ignored
	// SIGHUP on to the root, and a shell cannot trap a signal it was started
	// ignoring.
	hangups := make(chan os.Signal, 1)
	signal.Notify(hangups, syscall.SIGHUP)
	defer signal.Stop(hangups)
	// The input sender stays alive for the whole test (Rust's `_input`).
	input := make(chan client.TerminalInput, 1)
	output := make(chan client.TerminalOutput, 1)
	outputClosed := make(chan struct{})
	// On hangup the root writes far more than the one-chunk channel and the
	// PTY buffer hold, as a root's exit output can when nobody reads it. It
	// also leaves when its terminal is gone, so it never outlives this
	// process, however that ends.
	command := exec.Command("/bin/sh", "-c",
		"trap 'head -c 1048576 /dev/zero | tr \"\\000\" x; exit 0' HUP; "+
			"printf ready; while [ -t 0 ]; do sleep 0.05; done")
	serving := make(chan error, 1)
	go func() {
		serving <- LoginTerminalServeChannels(context.Background(), input, output, outputClosed, command, 80, 24)
	}()
	transcript := []byte{}
	for !bytes.HasSuffix(transcript, []byte("ready")) {
		// A login that never prints blocks until go test's own deadline
		// ends the process, and the root leaves with its terminal.
		frame := <-output
		chunk, ok := frame.(client.TerminalOutputBytes)
		if !ok {
			t.Fatalf("login ended before it was ready: %#v", frame)
		}
		if len(transcript) == 0 {
			// The root has started. Killing it makes the runner, which owns
			// its process group, kill the group. Once the runner has reaped
			// the root this does nothing.
			t.Cleanup(func() { _ = command.Process.Kill() })
		}
		transcript = append(transcript, chunk.Bytes...)
	}
	close(outputClosed)
	// Nine tenths of the time left before go test's deadline, so the cleanup
	// above still runs; no deadline (-timeout 0) waits as long as it takes.
	var expired <-chan time.Time
	if deadline, ok := t.Deadline(); ok {
		expired = time.After(time.Until(deadline) * 9 / 10)
	}
	select {
	case err := <-serving:
		if err != nil {
			t.Fatal(err)
		}
	case <-expired:
		t.Fatal("disconnect cleanup waited on a root blocked writing its output")
	}
}
