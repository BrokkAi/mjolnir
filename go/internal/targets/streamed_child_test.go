// Port of the tests in mj-targets/src/streamed_child.rs.

package targets

import (
	"bytes"
	"errors"
	"io"
	"runtime"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// The relay's stdout reader strips the marker even when it arrives in
// pieces, passes the protocol bytes after it through whole (past a pipe's
// worth), and reports the start before any protocol byte is read.
func TestTheStartMarkerIsStrippedFromARelayStreamSplitAcrossWrites(t *testing.T) {
	// `\n` after a POSIX shell's `printf`, `\r\n` after `cmd.exe`'s `echo`,
	// which also arrives split between its `\r` and `\n`.
	name := strings.TrimRight(core.SSHStartMarker, " \t\r\n")
	for _, marker := range []struct {
		text  string
		split int
	}{
		{core.SSHStartMarker, 9},
		{name + "\r\n", 9},
		{name + "\r\n", len(name) + 1},
	} {
		reader, writer := io.Pipe()
		gate := core.StartGateStandalone()
		stripped := &stripStart{inner: reader, scan: core.NewStartScan(), gate: gate}
		payload := make([]byte, 200_000)
		for n := range payload {
			payload[n] = byte(n % 251)
		}
		expected := bytes.Clone(payload)
		fed := make(chan error, 1)
		go func() {
			bytesOfMarker := []byte(marker.text)
			head, tail := bytesOfMarker[:marker.split], bytesOfMarker[marker.split:]
			if _, err := writer.Write(head); err != nil {
				fed <- err
				return
			}
			if _, err := writer.Write(tail); err != nil {
				fed <- err
				return
			}
			_, err := writer.Write(payload)
			fed <- err
			_ = writer.Close()
		}()
		received, err := io.ReadAll(stripped)
		if err != nil {
			t.Fatal(err)
		}
		if err := <-fed; err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(received, expected) {
			t.Fatalf("split at %d: received %d bytes that differ from the %d sent", marker.split, len(received), len(expected))
		}
		if phase := gate.Phase(); phase != core.StartPhaseStarted {
			t.Fatalf("phase = %v, want Started", phase)
		}
	}
}

// Hard-won: #1851: StartKill reported a just-reaped proxy as exited while
// TryWait still said it was running, so the relay logged "could not stop
// dropped relay proxy" for a proxy that was already gone.
func TestAProxyThatStartKillReportsExitedIsExitedForTryWait(t *testing.T) {
	// StartKill and TryWait are two readings of one fact. The window between
	// them is the few instructions after the operating system reaps the child,
	// so spin on a child that exits at once, many times. On Windows the first
	// StartKill usually terminates the child, and the next ones meet a child
	// that is terminating, which TerminateProcess refuses.
	quick := &core.CommandSpec{Program: "true", Purpose: "test"}
	if runtime.GOOS == "windows" {
		quick = &core.CommandSpec{Program: "cmd.exe", Args: []string{"/d", "/c", "exit"}, Purpose: "test"}
	}
	for attempt := 0; attempt < 300; attempt++ {
		spawned, err := SpawnProxy(quick)
		if err != nil {
			t.Fatal(err)
		}
		child := spawned.Child
		for {
			err := child.StartKill()
			if err == nil {
				continue
			}
			if !errors.Is(err, errExitedProcess) {
				t.Fatalf("attempt %d: StartKill: %v", attempt, err)
			}
			exit, waitErr := child.TryWait()
			if waitErr != nil {
				t.Fatal(waitErr)
			}
			if exit == nil {
				t.Fatalf("attempt %d: StartKill reported the proxy exited but TryWait reported it running", attempt)
			}
			break
		}
		child.Close()
		_ = spawned.Stdin.Close()
		_ = spawned.Stdout.Close()
		_ = spawned.Stderr.Close()
	}
}
