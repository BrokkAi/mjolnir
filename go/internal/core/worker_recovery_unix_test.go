//go:build unix

package core

import (
	"os"
	"path/filepath"
	"testing"
)

// A link where peer.json should be is not a missing peer.json, even when it
// names nothing: the records say it cannot be read, so that recovery does not
// guess a bare SSH worker's workspace (#3117).
func TestWorkerRecoveryRecordsReportsALinkToNoPeerMetadata(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "ownership.json"), []byte(`{"version":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("peer.missing", filepath.Join(root, WorkerPeerFile)); err != nil {
		t.Fatal(err)
	}
	if records, err := WorkerRecoveryRecords(root); err != nil || string(records) != "{\"version\":1}\n\"unreadable\"\n" {
		t.Fatalf("records = %q, err = %v", records, err)
	}
}
