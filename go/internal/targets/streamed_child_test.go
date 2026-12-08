// Port of the tests in mj-targets/src/streamed_child.rs.

package targets

import (
	"bytes"
	"io"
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
