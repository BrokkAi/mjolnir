//go:build unix

// Port of the tests in brokk-sessionwiki 0.34.30 tests/sync_guard.rs.
//
// A partial directory walk (an unreadable project dir) must not archive live
// sessions: `Discovered::had_error` makes sync skip deletion reconciliation
// until a clean walk, mirroring the shared-store `Store::had_error` guard.

package brokksessionwiki

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func syncGuardArchived(t *testing.T, conn store.Queryer, like string) (archived, found bool) {
	t.Helper()
	err := conn.QueryRow("SELECT archived_at IS NOT NULL FROM files WHERE path LIKE ?1", "%"+like+"%").Scan(&archived)
	if err != nil {
		return false, false
	}
	return archived, true
}

func syncGuardChmod(t *testing.T, path string, mode os.FileMode) {
	t.Helper()
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

// syncGuardFixture copies the claude-code fixture session into projectDir.
func syncGuardFixture(t *testing.T, projectDir string) string {
	t.Helper()
	data, err := os.ReadFile("testdata/claude-code/proj-a/0a000000-0000-4000-8000-000000000001.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	session := filepath.Join(projectDir, "0a000000-0000-4000-8000-000000000001.jsonl")
	if err := os.WriteFile(session, data, 0o644); err != nil {
		t.Fatal(err)
	}
	return session
}

// captureStderr runs f with os.Stderr redirected into a pipe and returns what
// it wrote. The Rust test reads the child process's stderr.
func captureStderr(t *testing.T, f func()) string {
	t.Helper()
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	original := os.Stderr
	os.Stderr = writer
	collected := make(chan string, 1)
	go func() {
		data, _ := io.ReadAll(reader)
		collected <- string(data)
	}()
	func() {
		defer func() {
			os.Stderr = original
			writer.Close()
		}()
		f()
	}()
	text := <-collected
	reader.Close()
	return text
}

func TestPartialWalkDoesNotArchiveLiveSessions(t *testing.T) {
	// Root can read through 000 permissions, which would void the scenario.
	if os.Geteuid() == 0 {
		t.Skip("running as root")
	}

	// Isolated HOME (the claude-code root is derived from it) + isolated
	// index.
	home := filepath.Join(t.TempDir(), "sessionwiki-test-sync-guard")
	proj := filepath.Join(home, ".claude", "projects", "proj-a")
	if err := os.MkdirAll(proj, 0o755); err != nil {
		t.Fatal(err)
	}
	session := syncGuardFixture(t, proj)

	t.Setenv("HOME", home)
	t.Setenv("SESSIONWIKI_DATA", filepath.Join(home, "data"))

	tool := "claude-code"
	// Clean sync: the session is indexed and live.
	conn, err := Open()
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := Sync(conn, &tool); err != nil {
		t.Fatal(err)
	}
	if archived, found := syncGuardArchived(t, conn, "0a000000"); !found || archived {
		t.Fatal("session indexed live after the first sync")
	}

	// Make the project dir unreadable: the walk still runs but cannot descend,
	// so the listing is partial. Without the guard this sync would archive the
	// session as if the tool had deleted it.
	syncGuardChmod(t, proj, 0o000)
	err = Sync(conn, &tool)
	syncGuardChmod(t, proj, 0o755) // restore before asserting so cleanup always works
	if err != nil {
		t.Fatal(err)
	}
	if archived, found := syncGuardArchived(t, conn, "0a000000"); !found || archived {
		t.Fatal("a partial walk must not archive live sessions")
	}

	// Clean walk again: still live.
	if err := Sync(conn, &tool); err != nil {
		t.Fatal(err)
	}
	if archived, found := syncGuardArchived(t, conn, "0a000000"); !found || archived {
		t.Fatal("still live after a clean walk")
	}

	// Control: a genuine deletion on a CLEAN walk still archives - the guard
	// must not have disabled reconciliation altogether.
	if err := os.Remove(session); err != nil {
		t.Fatal(err)
	}
	if err := Sync(conn, &tool); err != nil {
		t.Fatal(err)
	}
	if archived, found := syncGuardArchived(t, conn, "0a000000"); !found || !archived {
		t.Fatal("real deletions still archive on a clean walk")
	}
}

func TestParseFailuresAreWarnedAndCountedNotSwallowed(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("running as root")
	}

	home := filepath.Join(t.TempDir(), "sessionwiki-test-sync-warn")
	proj := filepath.Join(home, ".claude", "projects", "proj-a")
	if err := os.MkdirAll(proj, 0o755); err != nil {
		t.Fatal(err)
	}
	syncGuardFixture(t, proj)
	// A session file that exists (discover lists it) but cannot be opened:
	// parse must fail loudly, not vanish from the corpus in silence.
	bad := filepath.Join(proj, "0b000000-0000-4000-8000-000000000002.jsonl")
	if err := os.WriteFile(bad, []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	syncGuardChmod(t, bad, 0o000)

	// The Rust test runs `sessionwiki sync --tool claude-code` as a child
	// process; this runs the same sync in process and reads the stderr it
	// writes.
	t.Setenv("HOME", home)
	t.Setenv("SESSIONWIKI_DATA", filepath.Join(home, "data"))
	conn, err := Open()
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	tool := "claude-code"
	var syncErr error
	stderr := captureStderr(t, func() { syncErr = Sync(conn, &tool) })
	syncGuardChmod(t, bad, 0o644) // restore for cleanup
	if syncErr != nil {
		t.Fatalf("sync must not die: %v\n%s", syncErr, stderr)
	}
	if !strings.Contains(stderr, "failed to parse") {
		t.Fatalf("the failure must be warned: %s", stderr)
	}
	if !strings.Contains(stderr, "(1 failed to parse)") {
		t.Fatalf("the count line must be honest: %s", stderr)
	}
	if !strings.Contains(stderr, "indexed 1/2") {
		t.Fatalf("only the good session counts as indexed: %s", stderr)
	}
}
