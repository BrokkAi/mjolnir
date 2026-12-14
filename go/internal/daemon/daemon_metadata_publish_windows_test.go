//go:build windows

package daemon

import (
	"path/filepath"
	"testing"

	"golang.org/x/sys/windows"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// Hard-won: #1310: a daemon could not publish daemon.json while a waiting
// client was reading it, and exited before it was ready.
func TestDaemonMetadataReplacesARecordAClientHoldsOpen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "daemon.json")
	if err := writeMetadata(path, "previous"); err != nil {
		t.Fatal(err)
	}
	// The handle core.ReadSharedFile holds while it reads.
	held, err := core.OpenWindowsFile(path, windows.GENERIC_READ, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close() //nolint:errcheck // read-only handle
	if err := writeMetadata(path, "current"); err != nil {
		t.Fatal(err)
	}
	body, err := core.ReadSharedFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(body) != `"current"` {
		t.Fatalf("record = %s", body)
	}
}
