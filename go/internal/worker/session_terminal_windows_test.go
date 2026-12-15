//go:build windows

package worker

import (
	"context"
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// On Windows the session terminal is PowerShell on a ConPTY: it starts in
// the session's directory even when the name needs quoting, takes what is
// typed, and its exit status is reported with the last of its output.
func TestSessionTerminalIsPowerShellInTheSessionDirectoryOnAConPTY(t *testing.T) {
	directory := filepath.Join(t.TempDir(), "it's a dir")
	if err := os.Mkdir(directory, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "marker.txt"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	terminals := NewSessionTerminals(directory, func(core.RelaySessionTerminalOperation) (func(), error) { return func() {}, nil })
	defer terminals.Close()
	serve := func(request core.RelayRequestSessionTerminal) core.RelayResponsePayloadSessionTerminal {
		t.Helper()
		answer, err := terminals.Serve(context.Background(), request)
		if err != nil {
			t.Fatalf("%s: %v", request.Operation, err)
		}
		return answer
	}
	// Wide enough that the answer is not wrapped across rows.
	id := serve(core.RelayRequestSessionTerminal{Operation: core.RelaySessionTerminalEnsure, Cols: 200, Rows: 30}).TerminalID
	// The typed line is echoed with `$(...)` in it; only its answer reads
	// "here=True".
	typed := "Write-Output \"here=$(Test-Path -LiteralPath .\\marker.txt)\"; exit 7\r"
	serve(core.RelayRequestSessionTerminal{Operation: core.RelaySessionTerminalWrite, TerminalID: id, Data: base64.StdEncoding.EncodeToString([]byte(typed))})
	var text strings.Builder
	var next uint64
	deadline := time.Now().Add(3 * time.Minute)
	for {
		if time.Now().After(deadline) {
			t.Fatalf("PowerShell did not exit; read %q", text.String())
		}
		answer := serve(core.RelayRequestSessionTerminal{Operation: core.RelaySessionTerminalRead, TerminalID: id, After: next})
		data, err := base64.StdEncoding.DecodeString(answer.Data)
		if err != nil {
			t.Fatal(err)
		}
		text.Write(data)
		next = answer.Offset + uint64(len(data))
		if answer.Exited {
			if answer.ExitCode != 7 {
				t.Fatalf("exit = %d, want PowerShell's own 7; read %q", answer.ExitCode, text.String())
			}
			break
		}
	}
	if !strings.Contains(text.String(), "here=True") {
		t.Fatalf("PowerShell did not start in the session's directory; read %q", text.String())
	}
}
