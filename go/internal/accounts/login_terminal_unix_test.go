//go:build unix

// Port of the tests in mj-accounts/src/login_terminal.rs (Rust:
// `#[cfg(all(test, unix))]`).

package accounts

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// Hard-won: 29354e991: a disconnect left the root blocked writing to a full PTY while cleanup waited for its exit.
func TestDisconnectCleanupDrainsOutputTheExitingRootWrites(t *testing.T) {
	// The input sender stays alive for the whole test (Rust's `_input`).
	input := make(chan client.TerminalInput, 1)
	output := make(chan client.TerminalOutput, 1)
	outputClosed := make(chan struct{})
	// On hangup the root writes far more than the one-chunk channel and the
	// PTY buffer hold, as a root's exit output can when nobody reads it.
	command := exec.Command("/bin/sh", "-c",
		"trap 'head -c 1048576 /dev/zero | tr \"\\000\" x; exit 0' HUP; "+
			"printf ready; while :; do sleep 0.05; done")
	serving := make(chan error, 1)
	go func() {
		serving <- LoginTerminalServeChannels(context.Background(), input, output, outputClosed, command, 80, 24)
	}()
	transcript := []byte{}
	for !bytes.HasSuffix(transcript, []byte("ready")) {
		frame := <-output
		chunk, ok := frame.(client.TerminalOutputBytes)
		if !ok {
			t.Fatalf("login ended before it was ready: %#v", frame)
		}
		transcript = append(transcript, chunk.Bytes...)
	}
	close(outputClosed)
	// Bounds only the hang this test exists to catch; cleanup itself takes
	// milliseconds.
	select {
	case err := <-serving:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("disconnect cleanup waited on a root blocked writing its output")
	}
}

// A session terminal is this runner with core.LocatorTerminalCommand on it.
// With a real shell on a real pseudo-terminal: the shell starts in the
// session's directory even when its name needs quoting, sees the terminal
// type the viewer emulates, takes typed input, and its exit is reported.
func TestSessionTerminalCommandIsALoginShellInTheSessionDirectoryOnAPTY(t *testing.T) {
	const sessionID = "5fba45289b6f84202b2844adb5b5405b"
	// A login shell reads the account's startup files; give it an empty home.
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("SHELL", "/bin/sh")
	t.Setenv("ENV", "")
	directory := filepath.Join(home, "it's a dir")
	if err := os.Mkdir(directory, 0o755); err != nil {
		t.Fatal(err)
	}
	locator := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: filepath.Join(home, "workers", sessionID)}
	spec, err := core.LocatorTerminalCommand(&locator, sessionID, directory)
	if err != nil {
		t.Fatal(err)
	}
	command := exec.Command(spec.Program, spec.Args...)
	command.Env = os.Environ()
	for name, value := range spec.Env {
		command.Env = append(command.Env, name+"="+value)
	}

	input := make(chan client.TerminalInput, 1)
	output := make(chan client.TerminalOutput, 1)
	outputClosed := make(chan struct{})
	defer close(outputClosed)
	serving := make(chan error, 1)
	go func() {
		serving <- LoginTerminalServeChannels(context.Background(), input, output, outputClosed, command, 80, 24)
		close(output)
	}()
	input <- client.TerminalInputBytes{Bytes: []byte("echo \"at=$PWD term=$TERM\"; exit 7\n")}
	var transcript []byte
	var exit *uint32
	deadline := time.After(30 * time.Second)
	for exit == nil {
		select {
		case frame, ok := <-output:
			if !ok {
				t.Fatalf("the terminal ended without reporting an exit: %q", transcript)
			}
			switch frame := frame.(type) {
			case client.TerminalOutputBytes:
				transcript = append(transcript, frame.Bytes...)
			case client.TerminalOutputExited:
				exit = &frame.Code
			case client.TerminalOutputFailed:
				t.Fatalf("the terminal failed: %s", frame.Message)
			}
		case <-deadline:
			t.Fatalf("the shell did not exit: %q", transcript)
		}
	}
	if *exit != 7 {
		t.Fatalf("exit = %d, want the shell's own 7: %q", *exit, transcript)
	}
	if want := "at=" + directory + " term=" + core.TerminalType; !strings.Contains(string(transcript), want) {
		t.Fatalf("output %q does not contain %q", transcript, want)
	}
	if err := <-serving; err != nil {
		t.Fatal(err)
	}
}
