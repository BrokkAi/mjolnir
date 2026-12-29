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
	temp := t.TempDir()
	root := filepath.Join(temp, "worker")
	relay := journalTestOpen(t, root, session, "1.0.0")
	journalTestWarning(t, relay, "transcript content")

	if err := core.CheckOwnerOnlyPath(root, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"relay.db", "relay.db-wal", core.RelayStateFile} {
		path := filepath.Join(root, name)
		if _, err := os.Stat(path); name != "relay.db-wal" || err == nil {
			if err := core.CheckOwnerOnlyPath(path, 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
}
