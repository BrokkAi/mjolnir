//go:build unix || windows

// Port of the #[cfg(unix)] test of mj-worker/src/relay/journal/tests.rs.

package worker

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// The journal holds the full session transcript, so every file and directory
// it creates must be owner-only (#1409).
func TestRelayJournalFilesAndDirectoriesAreOwnerOnly(t *testing.T) {
	skipOnWindows(t, windowsLacksOwnerOnlyModes)
	temp := t.TempDir()
	root := filepath.Join(temp, "worker")
	relay := journalTestOpen(t, root, session, "1.0.0")
	journalTestWarning(t, relay, "transcript content")

	mode := func(path string) os.FileMode {
		t.Helper()
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		return info.Mode().Perm()
	}
	if got := mode(root); got != 0o700 {
		t.Fatalf("worker root mode %o", got)
	}
	for _, name := range []string{"relay.db", "relay.db-wal", core.RelayStateFile} {
		path := filepath.Join(root, name)
		if _, err := os.Stat(path); name != "relay.db-wal" || err == nil {
			if got := mode(path); got&0o077 != 0 {
				t.Fatalf("%s mode %o", path, got)
			}
		}
	}
}
