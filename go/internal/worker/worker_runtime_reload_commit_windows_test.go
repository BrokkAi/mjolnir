package worker

import (
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/windows"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// A reload record found at startup may be one whose publication never
// flushed. Windows has no directory sync, so replay flushes the record
// itself first, and a record it cannot flush leaves the live profile alone.
func TestReloadReplayFailsClosedWhenTheRecordCannotBeFlushed(t *testing.T) {
	root := t.TempDir()
	pending := reloadCommitFixture(t, root)
	if err := commitPendingReload(root, &pending); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(root, core.PendingReloadFile)
	name, err := windows.UTF16PtrFromString(marker)
	if err != nil {
		t.Fatal(err)
	}
	// Readers may share the record; nobody may open it for writing.
	held, err := windows.CreateFile(name, windows.GENERIC_READ, windows.FILE_SHARE_READ, nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, replayErr := RollForwardPendingReloadIfAny(root)
	if err := windows.CloseHandle(held); err != nil {
		t.Fatal(err)
	}
	if replayErr == nil || !strings.Contains(replayErr.Error(), "flush reload record") {
		t.Fatalf("replay with an unflushable record: %v", replayErr)
	}
	home := filepath.Join(root, "home")
	if got := reloadCommitRead(t, filepath.Join(home, "config.toml")); got != "source" {
		t.Fatalf("live config changed before the record was durable: %q", got)
	}
	if got := reloadCommitRead(t, filepath.Join(home, "history.jsonl")); got != "native history" {
		t.Fatalf("live history %q", got)
	}
	reloadCommitRead(t, marker)
	reloadCommitRead(t, filepath.Join(root, "reload-candidates/candidate/manifest.json"))

	if _, err := RollForwardPendingReloadIfAny(root); err != nil {
		t.Fatal(err)
	}
	if got := reloadCommitRead(t, filepath.Join(home, "config.toml")); got != "destination" {
		t.Fatalf("live config after the retry %q", got)
	}
}
