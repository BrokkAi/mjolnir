// Port of the tool_output_tests of brokk-sessionwiki 0.34.30 src/index.rs.

package brokksessionwiki

import (
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/store"
)

const toolOutputTestOutput = "fulloutputneedle: private tool result\nsecond diagnostic"

func toolOutputSession(id, path string) *Session {
	output := toolOutputTestOutput
	isError := false
	lines := 2
	return &Session{
		ID:      id,
		Tool:    "codex",
		Path:    path,
		Project: "/project",
		Title:   "tool output test",
		Messages: []Message{{
			Role: RoleTool,
			Text: "→ Bash(cargo test) ⇒ ok · 2 lines",
			Tool: &ToolEventSummary{Summary: ToolSummary{
				Name:    "Bash",
				Args:    jsonvalue.Object{{Key: "command", Value: "cargo test"}},
				Output:  &output,
				IsError: &isError,
				Lines:   &lines,
			}},
		}},
	}
}

func insertToolSession(t *testing.T, conn *store.Connection, id, path string) {
	t.Helper()
	session := toolOutputSession(id, path)
	tx, err := conn.Begin()
	if err != nil {
		t.Fatal(err)
	}
	mode, err := ReadToolOutputMode(tx)
	if err != nil {
		t.Fatal(err)
	}
	if err := indexOne(tx, session, path, 123, 456, mode, nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

func optionalColumn(t *testing.T, conn store.Queryer, query string) *string {
	t.Helper()
	var value *string
	if err := conn.QueryRow(query).Scan(&value); err != nil {
		t.Fatal(err)
	}
	return value
}

func summaryOutput(t *testing.T, session *Session) *string {
	t.Helper()
	summary, ok := session.Messages[0].Tool.(*ToolEventSummary)
	if !ok {
		t.Fatal("indexed output must be a summary")
	}
	return summary.Summary.Output
}

func TestFullModeArchivesAndRehydratesOutputWithoutAddingItToFts(t *testing.T) {
	conn := openMemory(t)
	if err := createCacheSchema(conn); err != nil {
		t.Fatal(err)
	}
	if changed, err := SetToolOutputMode(conn, ToolOutputModeFull); err != nil || !changed {
		t.Fatalf("set full: %v, %v", changed, err)
	}
	if mode, err := ReadToolOutputMode(conn); err != nil || mode != ToolOutputModeFull {
		t.Fatalf("mode: %q, %v", mode, err)
	}
	insertToolSession(t, conn, "full-session", "/gone/full-session.jsonl")

	stored, err := queryString(conn, "SELECT full_text FROM messages WHERE session_id = 'full-session'")
	if err != nil {
		t.Fatal(err)
	}
	if stored != toolOutputTestOutput {
		t.Fatalf("stored: %q", stored)
	}
	ftsHits, err := queryInt(conn, "SELECT count(*) FROM msgs WHERE msgs MATCH 'fulloutputneedle'")
	if err != nil {
		t.Fatal(err)
	}
	if ftsHits != 0 {
		t.Fatalf("full output must not be indexed by FTS: %d", ftsHits)
	}

	if err := archiveSession(conn, "/gone/full-session.jsonl", "full-session"); err != nil {
		t.Fatal(err)
	}
	transcript, err := queryString(conn, "SELECT transcript FROM archive WHERE session_id = 'full-session'")
	if err != nil {
		t.Fatal(err)
	}
	archived, err := decodeArchiveTranscript(transcript)
	if err != nil {
		t.Fatal(err)
	}
	if archived[0].fullText == nil || *archived[0].fullText != toolOutputTestOutput {
		t.Fatalf("archived full text: %v", archived[0].fullText)
	}

	// Rehydrate is the archive path used after a schema rebuild.
	if err := rehydrateArchive(conn); err != nil {
		t.Fatal(err)
	}
	rows, err := ResolveOrdered(conn, "full-session")
	if err != nil {
		t.Fatal(err)
	}
	session, err := SessionFromIndex(conn, &rows[0])
	if err != nil {
		t.Fatal(err)
	}
	if output := summaryOutput(t, session); output == nil || *output != toolOutputTestOutput {
		t.Fatalf("stored output: %v", output)
	}
}

func TestFreshIndexDefaultsToSummaryMode(t *testing.T) {
	conn := openMemory(t)
	if err := createCacheSchema(conn); err != nil {
		t.Fatal(err)
	}
	if mode, err := ReadToolOutputMode(conn); err != nil || mode != ToolOutputModeSummary {
		t.Fatalf("mode: %q, %v", mode, err)
	}
}

func TestSummaryModePreservesArchivedOutputAndFullModeMarksLiveRowsStale(t *testing.T) {
	conn := openMemory(t)
	if err := createCacheSchema(conn); err != nil {
		t.Fatal(err)
	}
	if changed, err := SetToolOutputMode(conn, ToolOutputModeFull); err != nil || !changed {
		t.Fatalf("set full: %v, %v", changed, err)
	}
	insertToolSession(t, conn, "archived", "/gone/archived.jsonl")
	insertToolSession(t, conn, "live", "/live/live.jsonl")
	if err := archiveSession(conn, "/gone/archived.jsonl", "archived"); err != nil {
		t.Fatal(err)
	}

	if changed, err := SetToolOutputMode(conn, ToolOutputModeSummary); err != nil || !changed {
		t.Fatalf("set summary: %v, %v", changed, err)
	}
	if mode, err := ReadToolOutputMode(conn); err != nil || mode != ToolOutputModeSummary {
		t.Fatalf("mode: %q, %v", mode, err)
	}
	if live := optionalColumn(t, conn, "SELECT full_text FROM messages WHERE session_id = 'live'"); live != nil {
		t.Fatalf("live output is cleared: %q", *live)
	}
	archivedOutput := optionalColumn(t, conn, "SELECT full_text FROM messages WHERE session_id = 'archived'")
	if archivedOutput == nil || *archivedOutput != toolOutputTestOutput {
		t.Fatalf("archived output: %v", archivedOutput)
	}
	transcript, err := queryString(conn, "SELECT transcript FROM archive WHERE session_id = 'archived'")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(transcript, "fulloutputneedle") {
		t.Fatalf("transcript: %s", transcript)
	}
	archivedMessages, err := decodeArchiveTranscript(transcript)
	if err != nil {
		t.Fatal(err)
	}
	if archivedMessages[0].fullText == nil || *archivedMessages[0].fullText != toolOutputTestOutput {
		t.Fatalf("archived full text: %v", archivedMessages[0].fullText)
	}
	var mtime, size int64
	if err := conn.QueryRow("SELECT mtime, size FROM files WHERE session_id = 'archived'").Scan(&mtime, &size); err != nil {
		t.Fatal(err)
	}
	if mtime != 123 || size != 456 {
		t.Fatalf("archived token before rehydrate: (%d, %d)", mtime, size)
	}

	// Rehydrating after a schema rebuild preserves the archived copy in
	// messages as well, so indexed readers can still return --full output.
	if err := rehydrateArchive(conn); err != nil {
		t.Fatal(err)
	}
	rehydrated := optionalColumn(t, conn, "SELECT full_text FROM messages WHERE session_id = 'archived'")
	if rehydrated == nil || *rehydrated != toolOutputTestOutput {
		t.Fatalf("rehydrated output: %v", rehydrated)
	}
	rows, err := ResolveOrdered(conn, "archived")
	if err != nil {
		t.Fatal(err)
	}
	archivedSession, err := SessionFromIndex(conn, &rows[0])
	if err != nil {
		t.Fatal(err)
	}
	if shown := summaryOutput(t, archivedSession); shown == nil || *shown != toolOutputTestOutput {
		t.Fatalf("shown output: %v", shown)
	}

	// Newly indexed sessions follow the changed mode.
	insertToolSession(t, conn, "summary-new", "/live/summary-new.jsonl")
	if newOutput := optionalColumn(t, conn, "SELECT full_text FROM messages WHERE session_id = 'summary-new'"); newOutput != nil {
		t.Fatalf("new output: %q", *newOutput)
	}
	if err := archiveSession(conn, "/live/summary-new.jsonl", "summary-new"); err != nil {
		t.Fatal(err)
	}
	newArchive, err := queryString(conn, "SELECT transcript FROM archive WHERE session_id = 'summary-new'")
	if err != nil {
		t.Fatal(err)
	}
	newMessages, err := decodeArchiveTranscript(newArchive)
	if err != nil {
		t.Fatal(err)
	}
	if len(newMessages) != 1 {
		t.Fatalf("archived messages: %d", len(newMessages))
	}
	if newMessages[0].text != "→ Bash(cargo test) ⇒ ok · 2 lines" {
		t.Fatalf("text: %q", newMessages[0].text)
	}
	if newMessages[0].fullText != nil {
		t.Fatalf("full text: %q", *newMessages[0].fullText)
	}
	if strings.Contains(newArchive, "fulloutputneedle") {
		t.Fatalf("archive carries the output: %s", newArchive)
	}

	if changed, err := SetToolOutputMode(conn, ToolOutputModeFull); err != nil || !changed {
		t.Fatalf("set full: %v, %v", changed, err)
	}
	if err := conn.QueryRow("SELECT mtime, size FROM files WHERE session_id = 'live'").Scan(&mtime, &size); err != nil {
		t.Fatal(err)
	}
	if mtime != -1 || size != -1 {
		t.Fatalf("live row must be reparsed on next sync: (%d, %d)", mtime, size)
	}
	var archivedAt *string
	if err := conn.QueryRow("SELECT mtime, size, archived_at FROM files WHERE session_id = 'archived'").Scan(&mtime, &size, &archivedAt); err != nil {
		t.Fatal(err)
	}
	if mtime != 0 || size != 0 {
		t.Fatalf("archived token: (%d, %d)", mtime, size)
	}
	if archivedAt == nil {
		t.Fatal("archived row stays archived")
	}
	afterFull := optionalColumn(t, conn, "SELECT full_text FROM messages WHERE session_id = 'archived'")
	if afterFull == nil || *afterFull != toolOutputTestOutput {
		t.Fatalf("archived rows keep their prior contents: %v", afterFull)
	}
}

// countedStore is the test's shared-store adapter that counts its parses.
type countedStore struct {
	AdapterDefaults
	parses *int
}

func (a countedStore) Name() string { return "tool-output-sync-test" }

func (a countedStore) Root() (string, bool) {
	directory, err := os.Getwd()
	return directory, err == nil
}

func (a countedStore) Discover() Discovered { return Discovered{} }

func (a countedStore) Parse(string) (*Session, error) {
	return nil, errors.New("shared-store adapter")
}

func (a countedStore) Store() *Store {
	return &Store{Keys: []StoreKey{{Key: "/store/forced-session", Token: 42}}}
}

func (a countedStore) ParseKey(key string) (*Session, error) {
	*a.parses++
	return toolOutputSession("forced-session", key), nil
}

func TestEnablingFullReparsesStaleSessionsDuringABoundedSync(t *testing.T) {
	conn := openMemory(t)
	if err := createCacheSchema(conn); err != nil {
		t.Fatal(err)
	}
	parses := 0
	adapters := []Adapter{countedStore{parses: &parses}}
	if err := SyncWith(conn, adapters, nil); err != nil {
		t.Fatal(err)
	}
	if parses != 1 {
		t.Fatalf("parses: %d", parses)
	}

	if _, err := SetToolOutputMode(conn, ToolOutputModeSummary); err != nil {
		t.Fatal(err)
	}
	if _, err := SetToolOutputMode(conn, ToolOutputModeFull); err != nil {
		t.Fatal(err)
	}
	cutoff := int64(1<<63 - 1)
	if err := SyncWith(conn, adapters, &cutoff); err != nil {
		t.Fatal(err)
	}

	if parses != 2 {
		t.Fatalf("forced sync re-parses despite its cutoff: %d", parses)
	}
	fullText := optionalColumn(t, conn, "SELECT full_text FROM messages WHERE session_id = 'forced-session'")
	if fullText == nil || *fullText != toolOutputTestOutput {
		t.Fatalf("full text: %v", fullText)
	}
}
