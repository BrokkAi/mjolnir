// Port of the `native_id_tests` module in brokk-sessionwiki 0.34.30
// src/index.rs.

package brokksessionwiki

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// Realistic native store paths: a Codex rollout (uuid trails a timestamp) and
// a Claude Code transcript (uuid IS the filename), plus a subagent transcript.
const (
	nativeIDCodex        = "/home/u/.codex/sessions/2025/05/13/rollout-2025-05-13T18-19-30-0a000000-0000-4000-8000-000000000001.jsonl"
	nativeIDCodexUUID    = "0a000000-0000-4000-8000-000000000001"
	nativeIDClaude       = "/home/u/.claude/projects/-home-u-proj/1b111111-1111-4111-8111-111111111111.jsonl"
	nativeIDClaudeUUID   = "1b111111-1111-4111-8111-111111111111"
	nativeIDSubagent     = "/home/u/.claude/projects/-x/1b111111-1111-4111-8111-111111111111/subagents/agent-2c222222-2222-4222-8222-222222222222.jsonl"
	nativeIDSubagentUUID = "2c222222-2222-4222-8222-222222222222"
)

func qryMem(t *testing.T) *store.Connection {
	t.Helper()
	conn, err := store.OpenConnection(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	if _, err := conn.Exec(`CREATE TABLE files(
                 path TEXT PRIMARY KEY, mtime INTEGER NOT NULL DEFAULT 0,
                 size INTEGER NOT NULL DEFAULT 0, session_id TEXT NOT NULL,
                 tool TEXT NOT NULL, project TEXT NOT NULL DEFAULT '',
                 title TEXT NOT NULL DEFAULT '', started TEXT, ended TEXT,
                 msg_count INTEGER NOT NULL DEFAULT 0,
                 kind TEXT NOT NULL DEFAULT 'main', archived_at TEXT);
             CREATE TABLE summaries(session_id TEXT PRIMARY KEY, summary TEXT NOT NULL, created TEXT NOT NULL);
             CREATE TABLE tags(session_id TEXT NOT NULL, tag TEXT NOT NULL, PRIMARY KEY(session_id, tag));`); err != nil {
		t.Fatal(err)
	}
	return conn
}

// qrySeed inserts a files row and returns the sessionwiki short id it was
// keyed by.
func qrySeed(t *testing.T, conn *store.Connection, tool, path string) string {
	t.Helper()
	sid := ShortID(path)
	if _, err := conn.Exec("INSERT INTO files(path, session_id, tool, msg_count) VALUES(?1,?2,?3,3)", path, sid, tool); err != nil {
		t.Fatal(err)
	}
	return sid
}

func qryResolve(t *testing.T, conn store.Queryer, prefix string) []SessionRow {
	t.Helper()
	rows, err := ResolveOrdered(conn, prefix)
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

func TestNativeIDExtractedPerTool(t *testing.T) {
	expect := func(path, want string, wantOK bool) {
		t.Helper()
		got, ok := NativeIDOf(path)
		if ok != wantOK || got != want {
			t.Fatalf("NativeIDOf(%q) = %q, %v; want %q, %v", path, got, ok, want, wantOK)
		}
	}
	expect(nativeIDCodex, nativeIDCodexUUID, true)
	expect(nativeIDClaude, nativeIDClaudeUUID, true)
	// A subagent transcript resolves to its OWN uuid (scanned from the file
	// name), not the parent uuid in the directory above it.
	expect(nativeIDSubagent, nativeIDSubagentUUID, true)
	// Files with no uuid in the name have no native id (not every tool keys
	// sessions this way).
	expect("/x/opencode.db#session-42", "", false)
}

func TestNativeIDUppercaseIsNormalizedToLowercase(t *testing.T) {
	p := "/a/b/AB000000-0000-4000-8000-0000000000FF.jsonl"
	got, ok := NativeIDOf(p)
	if !ok || got != "ab000000-0000-4000-8000-0000000000ff" {
		t.Fatalf("got %q, %v", got, ok)
	}
	harness, id, ok := ResolveWikiNative("codex", p, nil, nil)
	if !ok || harness != core.HarnessKindCodex || id != "AB000000-0000-4000-8000-0000000000FF" {
		t.Fatalf("literal fallback: %s %q %v", harness, id, ok)
	}

}

func TestResolveByFullNativeID(t *testing.T) {
	c := qryMem(t)
	sid := qrySeed(t, c, "codex", nativeIDCodex)
	hits := qryResolve(t, c, nativeIDCodexUUID)
	if len(hits) != 1 {
		t.Fatalf("full native uuid resolves: %d hits", len(hits))
	}
	if hits[0].SessionID != sid {
		t.Fatalf("got %q, want %q", hits[0].SessionID, sid)
	}
}

func TestResolveByNativePrefixHexAndDashed(t *testing.T) {
	c := qryMem(t)
	sid := qrySeed(t, c, "claude-code", nativeIDClaude)
	// First-group (8 hex) prefix.
	a := qryResolve(t, c, "1b111111")
	if len(a) != 1 {
		t.Fatalf("8-hex native prefix resolves: %d hits", len(a))
	}
	if a[0].SessionID != sid {
		t.Fatalf("got %q, want %q", a[0].SessionID, sid)
	}
	// Dashed prefix past the first group.
	b := qryResolve(t, c, "1b111111-1111")
	if len(b) != 1 {
		t.Fatalf("dashed native prefix resolves: %d hits", len(b))
	}
	if b[0].SessionID != sid {
		t.Fatalf("got %q, want %q", b[0].SessionID, sid)
	}
}

func TestResolveByStoredNativeID(t *testing.T) {
	c := qryMem(t)
	if _, err := c.Exec("ALTER TABLE files ADD COLUMN native_id TEXT"); err != nil {
		t.Fatal(err)
	}
	sid := qrySeed(t, c, "codex", "/source/other.jsonl")
	if _, err := c.Exec("UPDATE files SET native_id = 'DSH-Literal' WHERE session_id = ?", sid); err != nil {
		t.Fatal(err)
	}
	rows := qryResolve(t, c, "DSH-Literal")
	if len(rows) != 1 || rows[0].SessionID != sid || rows[0].NativeID == nil || *rows[0].NativeID != "DSH-Literal" {
		t.Fatalf("stored native identity: %+v", rows)
	}
	if got := qryResolve(t, c, "dsh-lite"); len(got) != 0 {
		t.Fatalf("non-native prefix matched: %+v", got)
	}
	for i, item := range []struct{ tool, id string }{{"dsh", "ProjectAlpha"}, {"opencode", "ses_AbCd1234"}, {"opencode", "ses_abcd1234"}, {"dsh", "Dsh:ID"}, {"dsh", "dsh:ID"}} {
		path := fmt.Sprintf("/source/%d", i)
		sid := qrySeed(t, c, item.tool, path)
		if _, err := c.Exec("UPDATE files SET native_id=? WHERE session_id=?", item.id, sid); err != nil {
			t.Fatal(err)
		}
		hits := qryResolve(t, c, item.id)
		if len(hits) != 1 || hits[0].SessionID != sid {
			t.Fatalf("literal %q = %+v, want %s", item.id, hits, sid)
		}
	}
	if got := qryResolve(t, c, "projecta"); len(got) != 0 {
		t.Fatalf("arbitrary prefix matched: %+v", got)
	}

	// Raw matches retain each kind; shared ordering selects the exact session ID.
	if _, err := c.Exec("INSERT INTO files(path, session_id, tool, native_id) VALUES('/source/session', 'Case:ID', 'dsh', NULL)"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Exec("INSERT INTO files(path, session_id, tool, native_id) VALUES('/source/native', 'other', 'dsh', 'Case:ID')"); err != nil {
		t.Fatal(err)
	}
	raw, err := Resolve(c, "Case:ID")
	if err != nil {
		t.Fatal(err)
	}
	var foundShort, foundLiteral bool
	for _, hit := range raw {
		foundShort = foundShort || hit.Row.SessionID == "Case:ID" && hit.Kind == ResolveExactSessionID
		foundLiteral = foundLiteral || hit.Row.SessionID == "other" && hit.Kind == ResolveNativeLiteral
	}
	if !foundShort || !foundLiteral {
		t.Fatalf("raw resolve omitted match kinds: %+v", raw)
	}
	ordered := SelectResolveMatches(raw)
	if len(ordered) != 1 || ordered[0].SessionID != "Case:ID" {
		t.Fatalf("ordered resolve: %+v", ordered)
	}

	upper := "ABCDEF12-3456-4789-ABCD-0123456789AB"
	upperSID := qrySeed(t, c, "codex", "/archive/"+upper+".jsonl")
	lowerSID := qrySeed(t, c, "codex", "/live/"+strings.ToLower(upper)+".jsonl")
	if _, err := c.Exec("UPDATE files SET archived_at='now' WHERE session_id=?", upperSID); err != nil {
		t.Fatal(err)
	}
	hits := qryResolve(t, c, upper)
	if len(hits) != 1 || hits[0].SessionID != upperSID || !hits[0].Archived {
		t.Fatalf("literal path UUID vs %s: %+v", lowerSID, hits)
	}

	if _, err := c.Exec("INSERT INTO files(path, session_id, tool, native_id) VALUES('/source/short', 'ab-other', 'dsh', NULL), ('/source/dsh-ab', 'dsh-ab', 'dsh', 'ab')"); err != nil {
		t.Fatal(err)
	}
	ordered = qryResolve(t, c, "ab")
	if len(ordered) != 1 || ordered[0].SessionID != "dsh-ab" {
		t.Fatalf("literal over short: %+v", ordered)
	}
	if _, err := c.Exec("INSERT INTO files(path, session_id, tool) VALUES('/source/exact-ab', 'ab', 'dsh')"); err != nil {
		t.Fatal(err)
	}
	ordered = qryResolve(t, c, "ab")
	if len(ordered) != 1 || ordered[0].SessionID != "ab" {
		t.Fatalf("exact session over literal: %+v", ordered)
	}

	pathID := "ses_short:with+punctuation"
	pathSID := qrySeed(t, c, "opencode", "/source/opencode.db\x1f"+pathID)
	got := qryResolve(t, c, pathID)
	if len(got) != 1 || got[0].SessionID != pathSID {
		t.Fatalf("literal NULL path ID: %+v", got)
	}

}

func TestResolveStillMatchesShortIDUnchanged(t *testing.T) {
	c := qryMem(t)
	sid := qrySeed(t, c, "codex", nativeIDCodex)
	// Full short id and a short-id prefix both resolve (existing behavior).
	if got := qryResolve(t, c, sid); len(got) != 1 {
		t.Fatalf("full short id: %d hits", len(got))
	}
	if got := qryResolve(t, c, sid[:6]); got[0].SessionID != sid {
		t.Fatalf("short id prefix: %q", got[0].SessionID)
	}
}

func TestShortIDLookupDoesNotRunTheNativeScan(t *testing.T) {
	// A 12-hex, dash-free string is short-id-shaped and must never trigger a
	// native scan (which would be a needless path scan and could add a
	// spurious collision). Guard the gate that governs it directly.
	if looksLikeNativePrefix("abcdef012345") {
		t.Fatal("a short id must not look native")
	}
	// ... while genuine native shapes do pass.
	for _, q := range []string{"0a000000", "0a000000-0000-4000-8000-000000000001", "0a000000-0000"} {
		if !looksLikeNativePrefix(q) {
			t.Fatalf("%q must look native", q)
		}
	}
	// Non-hex, too short, or empty never look native.
	for _, q := range []string{"zzz", "a1", ""} {
		if looksLikeNativePrefix(q) {
			t.Fatalf("%q must not look native", q)
		}
	}
}

func TestNativePrefixNeverHidesAnExistingShortIDMatch(t *testing.T) {
	// A plain-hex prefix that already matched a short id stays short-id-only:
	// even if some other session's native uuid also starts with those hex
	// digits, the plain-hex query keeps the established (short-id) result.
	c := qryMem(t)
	// Seed a session whose SHORT id begins with the same 8 hex as another
	// session's native uuid, and the native one too.
	nativePath := "/home/u/.codex/sessions/2025/01/01/rollout-2025-01-01T00-00-00-deadbeef-0000-4000-8000-000000000009.jsonl"
	qrySeed(t, c, "codex", nativePath)
	// Force a files row whose short id we control to start with "deadbeef".
	if _, err := c.Exec("INSERT INTO files(path, session_id, tool, msg_count) VALUES('/synthetic', 'deadbeef1234', 'codex', 1)"); err != nil {
		t.Fatal(err)
	}
	hits := qryResolve(t, c, "deadbeef")
	// Short id matched, so the query stays short-id-only: exactly the one row.
	if len(hits) != 1 {
		t.Fatalf("got %d hits", len(hits))
	}
	if hits[0].SessionID != "deadbeef1234" {
		t.Fatalf("got %q", hits[0].SessionID)
	}
}

func TestSessionRowSerializesNativeIDNotPath(t *testing.T) {
	row := SessionRow{
		SessionID: "abc123def456",
		Tool:      "codex",
		Path:      nativeIDCodex,
		Project:   "proj",
		Title:     "t",
		MsgCount:  3,
		Kind:      "main",
	}
	encode := func(row SessionRow) map[string]any {
		t.Helper()
		data, err := json.Marshal(row)
		if err != nil {
			t.Fatal(err)
		}
		var object map[string]any
		if err := json.Unmarshal(data, &object); err != nil {
			t.Fatal(err)
		}
		return object
	}
	v := encode(row)
	if v["id"] != "abc123def456" {
		t.Fatalf("id = %v", v["id"])
	}
	if v["native_id"] != nativeIDCodexUUID {
		t.Fatalf("native_id present in JSON: %v", v["native_id"])
	}
	if _, present := v["path"]; present {
		t.Fatal("the absolute path is never serialized")
	}
	// A pathless/uuid-less session serializes native_id as null, never a guess.
	row2 := row
	row2.Path = "/x/opencode.db#s1"
	v2 := encode(row2)
	if value, present := v2["native_id"]; !present || value != nil {
		t.Fatalf("native_id = %v, %v; want null", value, present)
	}
}
