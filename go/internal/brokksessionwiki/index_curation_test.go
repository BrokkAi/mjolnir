// Port of brokk-sessionwiki 0.34.30 tests/curation.rs: the curation /
// session-engineering layer (tags, notes, related sessions, the project/stats
// rollups), archive survival and the CJK search paths.
//
// These build a small index in a throwaway data directory (no real session
// stores involved) by inserting rows the same way `sync` would, then exercise
// the public query API.

package brokksessionwiki

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func qryCurationSeed(t *testing.T, conn store.Queryer, id, tool, project, title, started string) {
	t.Helper()
	qryExec(t, conn, `INSERT OR REPLACE INTO files
         (path, mtime, size, session_id, tool, project, title, started, ended, msg_count, kind)
         VALUES (?1, 0, 0, ?2, ?3, ?4, ?5, ?6, ?6, 2, 'main')`,
		fmt.Sprintf("/fake/%s.jsonl", id), id, tool, project, title, started)
	// one assistant message so message-derived columns have something to read
	qryExec(t, conn, "INSERT INTO messages(session_id, role, text) VALUES (?1, 'assistant', ?2)",
		id, fmt.Sprintf("outcome for %s", title))
}

func qryCurationFresh(t *testing.T) *store.Connection {
	t.Helper()
	t.Setenv("SESSIONWIKI_DATA", t.TempDir())
	conn, err := Open()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	qryExec(t, conn, `DELETE FROM files; DELETE FROM messages; DELETE FROM tags;
         DELETE FROM notes; DELETE FROM archive;`)
	return conn
}

// qryReopen closes conn and opens the index again.
func qryReopen(t *testing.T, conn *store.Connection) *store.Connection {
	t.Helper()
	conn.Close()
	reopened, err := Open()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { reopened.Close() })
	return reopened
}

// qryCurationSeedMsg is a session with explicit message text. LIKE (the
// short-query path) reads messages.text directly, so the FTS `msgs` table is
// irrelevant here.
func qryCurationSeedMsg(t *testing.T, conn store.Queryer, id, project, title, started, text string) {
	t.Helper()
	qryExec(t, conn, `INSERT OR REPLACE INTO files
         (path, mtime, size, session_id, tool, project, title, started, ended, msg_count, kind)
         VALUES (?1, 0, 0, ?2, 'codex', ?3, ?4, ?5, ?5, 1, 'main')`,
		fmt.Sprintf("/fake/%s.jsonl", id), id, project, title, started)
	qryExec(t, conn, "INSERT INTO messages(session_id, role, text) VALUES (?1, 'user', ?2)", id, text)
}

// qryNfdHoesa is explicit NFD (decomposed) "회사" spelled by codepoint so the
// source file's own encoding can't silently re-compose it: 회 = U+1112 U+116C,
// 사 = U+1109 U+1161.
func qryNfdHoesa() string {
	return string([]rune{0x1112, 0x116C, 0x1109, 0x1161})
}

func qryTagCounts(t *testing.T, conn store.Queryer) []TagCount {
	t.Helper()
	counts, err := TagCounts(conn)
	if err != nil {
		t.Fatal(err)
	}
	return counts
}

func qryHasTagCount(counts []TagCount, tag string, count int64) bool {
	return slices.ContainsFunc(counts, func(c TagCount) bool { return c.Tag == tag && c.Count == count })
}

func qryHasTag(counts []TagCount, tag string) bool {
	return slices.ContainsFunc(counts, func(c TagCount) bool { return c.Tag == tag })
}

func qryMust(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestTagsRoundTripAndCounts(t *testing.T) {
	conn := qryCurationFresh(t)
	qryCurationSeed(t, conn, "a1", "codex", "/proj/api", "fix auth", "2026-06-10T10:00:00+00:00")

	qryMust(t, AddTag(conn, "a1", "Auth")) // case-folded on write
	qryMust(t, AddTag(conn, "a1", "bug"))
	qryMust(t, AddTag(conn, "a1", "auth")) // dup ignored

	counts := qryTagCounts(t, conn)
	if !qryHasTagCount(counts, "auth", 1) {
		t.Fatalf("%v", counts)
	}
	if !qryHasTagCount(counts, "bug", 1) {
		t.Fatalf("%v", counts)
	}

	removed, err := RemoveTag(conn, "a1", "bug")
	if err != nil || removed != 1 {
		t.Fatalf("removed %d, %v", removed, err)
	}
	if counts := qryTagCounts(t, conn); qryHasTag(counts, "bug") {
		t.Fatalf("%v", counts)
	}
}

// A comma inside a tag would corrupt the JSON/web `tags` array (it splits on
// ','), and an empty tag would emit [""]. Both are rejected at the boundary.
func TestAddTagRejectsCommaAndEmpty(t *testing.T) {
	conn := qryCurationFresh(t)
	qryCurationSeed(t, conn, "t1", "codex", "/p", "x", "2026-06-10T10:00:00+00:00")
	if err := AddTag(conn, "t1", "foo,bar"); err == nil {
		t.Fatal("comma rejected")
	}
	if err := AddTag(conn, "t1", "   "); err == nil {
		t.Fatal("empty rejected")
	}
	qryMust(t, AddTag(conn, "t1", "Perf")) // valid still works (case-folded)
	counts := qryTagCounts(t, conn)
	if !qryHasTagCount(counts, "perf", 1) {
		t.Fatalf("%v", counts)
	}
	for _, c := range counts {
		if strings.Contains(c.Tag, ",") || c.Tag == "" {
			t.Fatalf("%v", counts)
		}
	}
}

func TestNotesRoundTrip(t *testing.T) {
	conn := qryCurationFresh(t)
	qryCurationSeed(t, conn, "n1", "codex", "/proj/api", "task", "2026-06-10T10:00:00+00:00")
	note := func() *string {
		t.Helper()
		value, err := NoteFor(conn, "n1")
		qryMust(t, err)
		return value
	}
	if note() != nil {
		t.Fatal("no note yet")
	}
	qryMust(t, SetNote(conn, "n1", "revisit the retry logic"))
	if got := note(); got == nil || *got != "revisit the retry logic" {
		t.Fatalf("got %v", got)
	}
	qryMust(t, SetNote(conn, "n1", "done")) // replace
	if got := note(); got == nil || *got != "done" {
		t.Fatalf("got %v", got)
	}
}

func qryRelatedIDs(t *testing.T, conn store.Queryer, id string) []string {
	t.Helper()
	rel, err := Related(conn, id, 10)
	qryMust(t, err)
	ids := []string{}
	for _, row := range rel {
		ids = append(ids, row.SessionID)
	}
	return ids
}

func TestRelatedPrefersSameProjectThenSharedTags(t *testing.T) {
	conn := qryCurationFresh(t)
	qryCurationSeed(t, conn, "p1", "codex", "/proj/api", "cors fix", "2026-06-10T10:00:00+00:00")
	qryCurationSeed(t, conn, "p2", "codex", "/proj/api", "rate limiter", "2026-06-09T10:00:00+00:00")
	qryCurationSeed(t, conn, "p3", "claude-code", "/proj/web", "ui work", "2026-06-08T10:00:00+00:00")
	qryCurationSeed(t, conn, "p4", "gemini", "/proj/other", "unrelated", "2026-06-07T10:00:00+00:00")

	// same project => p2 is related to p1; p3/p4 are not (no shared project/tag)
	ids := qryRelatedIDs(t, conn, "p1")
	if !slices.Contains(ids, "p2") {
		t.Fatal("same-project session should be related")
	}
	if slices.Contains(ids, "p4") {
		t.Fatal("unrelated project should not appear")
	}

	// shared tag links across projects: tag p1 and p3 the same
	qryMust(t, AddTag(conn, "p1", "spike"))
	qryMust(t, AddTag(conn, "p3", "spike"))
	ids = qryRelatedIDs(t, conn, "p1")
	if !slices.Contains(ids, "p3") {
		t.Fatal("shared-tag session should now be related")
	}
	if slices.Contains(ids, "p1") {
		t.Fatal("a session is never related to itself")
	}
}

func TestProjectsAndStatsRollups(t *testing.T) {
	conn := qryCurationFresh(t)
	qryCurationSeed(t, conn, "s1", "codex", "/proj/api", "a", "2026-06-10T10:00:00+00:00")
	qryCurationSeed(t, conn, "s2", "codex", "/proj/api", "b", "2026-05-10T10:00:00+00:00")
	qryCurationSeed(t, conn, "s3", "gemini", "/proj/web", "c", "2026-06-10T10:00:00+00:00")

	projects, err := Projects(conn)
	qryMust(t, err)
	apiIndex := slices.IndexFunc(projects, func(p ProjectRow) bool { return p.Project == "/proj/api" })
	if apiIndex < 0 {
		t.Fatalf("%v", projects)
	}
	if projects[apiIndex].Sessions != 2 {
		t.Fatalf("sessions = %d", projects[apiIndex].Sessions)
	}
	if projects[0].Project != "/proj/api" { // busiest first
		t.Fatalf("first = %q", projects[0].Project)
	}

	st, err := ReadStats(conn)
	qryMust(t, err)
	if st.TotalSessions != 3 {
		t.Fatalf("total sessions = %d", st.TotalSessions)
	}
	if st.Projects != 2 {
		t.Fatalf("projects = %d", st.Projects)
	}
	if !slices.ContainsFunc(st.PerTool, func(p ToolStats) bool { return p.Tool == "codex" && p.Sessions == 2 }) {
		t.Fatalf("%v", st.PerTool)
	}
	if !slices.ContainsFunc(st.PerMonth, func(m MonthStats) bool { return m.Month == "2026-06" }) {
		t.Fatalf("%v", st.PerMonth)
	}
}

// The crux of archive mode: the durable `archive` table must survive a schema
// bump (which drops the disposable cache) and rehydrate the cache, or a
// version bump would silently destroy exactly the sessions that cannot be
// re-derived from disk. This test forces a bump and asserts an archived
// session comes back fully - listable, searchable, readable.
func TestArchiveSurvivesSchemaBumpRehydration(t *testing.T) {
	conn := qryCurationFresh(t)
	qryExec(t, conn, `INSERT INTO archive
         (session_id, path, mtime, size, tool, project, title, started, ended,
          msg_count, kind, transcript, touched, archived_at)
         VALUES ('arc1','/gone/s.jsonl',0,0,'codex','/proj/api','rate limiter fix',
                 '2026-06-10T10:00:00+00:00','2026-06-10T10:05:00+00:00',2,'main',
                 ?1, '[]', '2026-06-12T00:00:00Z')`,
		`[["user","why does the rate limiter go negative"],["assistant","fixed the off-by-one in rate_limiter.rs"]]`)
	conn.Close()

	// Pretend the on-disk schema is stale, forcing a drop-and-rebuild on reopen.
	stale, err := Open()
	qryMust(t, err)
	qryExec(t, stale, "PRAGMA user_version = 0")
	stale.Close()
	conn, err = Open()
	qryMust(t, err)
	t.Cleanup(func() { conn.Close() })

	// Back in the live cache, flagged archived.
	rows, err := Resolve(conn, "arc1")
	qryMust(t, err)
	if len(rows) != 1 {
		t.Fatalf("got %d rows", len(rows))
	}
	if !rows[0].Archived {
		t.Fatal("rehydrated session must be flagged archived")
	}
	if rows[0].Title != "rate limiter fix" {
		t.Fatalf("title = %q", rows[0].Title)
	}

	// Transcript survived: search still finds it, and it reads back.
	hits, err := Search(conn, "negative", 10, nil, nil)
	qryMust(t, err)
	if !slices.Contains(qryHitIDs(hits), "arc1") {
		t.Fatal("archived transcript must stay searchable after a rebuild")
	}
	sess, err := SessionFromIndex(conn, &rows[0])
	qryMust(t, err)
	if len(sess.Messages) != 2 {
		t.Fatalf("got %d messages", len(sess.Messages))
	}
	if sess.Tool != "codex" {
		t.Fatalf("tool = %q", sess.Tool)
	}
}

// End-to-end: a real session on disk is indexed, the tool deletes it, the next
// sync archives it (does not lose it), it stays searchable/readable from the
// index, and `forget` finally removes it.
func TestArchiveOnPruneServesAndForgets(t *testing.T) {
	home := filepath.Join(t.TempDir(), "sessionwiki-test-arc-home")
	proj := filepath.Join(home, ".claude/projects/myproj")
	qryMust(t, os.MkdirAll(proj, 0o755))
	sess := filepath.Join(proj, "aaaaaaaa-0000-4000-8000-000000000abc.jsonl")
	qryMust(t, os.WriteFile(sess, []byte(
		`{"type":"summary","summary":"Fix the login bug","leafUuid":"x"}`+"\n"+
			`{"type":"user","cwd":"/home/dev/app","timestamp":"2026-06-10T10:00:00.000Z","message":{"role":"user","content":"login throws on empty password"}}`+"\n"+
			`{"type":"assistant","cwd":"/home/dev/app","timestamp":"2026-06-10T10:00:05.000Z","message":{"role":"assistant","content":[{"type":"tool_use","name":"Edit","input":{"file_path":"/home/dev/app/src/login.rs"}}]}}`+"\n"+
			`{"type":"assistant","cwd":"/home/dev/app","timestamp":"2026-06-10T10:00:10.000Z","message":{"role":"assistant","content":[{"type":"text","text":"Guarded the empty-password case."}]}}`+"\n"), 0o644))

	t.Setenv("HOME", home)
	t.Setenv("SESSIONWIKI_DATA", filepath.Join(t.TempDir(), "sessionwiki-test-arc-data"))
	if err := os.MkdirAll(os.Getenv("SESSIONWIKI_DATA"), 0o755); err != nil {
		t.Fatal(err)
	}

	conn, err := Open()
	qryMust(t, err)
	t.Cleanup(func() { conn.Close() })
	claude := "claude-code"
	qryMust(t, Sync(conn, &claude))

	rows, err := Recent(conn, 50, nil, nil, nil, false)
	qryMust(t, err)
	var sid string
	for _, row := range rows {
		if strings.Contains(row.Title, "login") {
			sid = row.SessionID
			break
		}
	}
	if sid == "" {
		t.Fatal("session indexed")
	}
	for _, row := range rows {
		if row.SessionID == sid && row.Archived {
			t.Fatal("a live session is not archived")
		}
	}

	// The tool prunes the session.
	qryMust(t, os.Remove(sess))
	qryMust(t, Sync(conn, &claude))

	// Kept, flagged archived; search still works.
	resolved, err := Resolve(conn, sid)
	qryMust(t, err)
	if len(resolved) == 0 {
		t.Fatal("pruned session must be kept")
	}
	r := resolved[0]
	if !r.Archived {
		t.Fatal("pruned session must be archived, not deleted")
	}
	hits, err := Search(conn, "empty password", 10, nil, nil)
	qryMust(t, err)
	if !slices.Contains(qryHitIDs(hits), sid) {
		t.Fatal("search must survive the prune")
	}

	// Readable from the index even though the file is gone.
	obj, err := SessionFromIndex(conn, &r)
	qryMust(t, err)
	if !slices.ContainsFunc(obj.Messages, func(m Message) bool { return strings.Contains(m.Text, "empty-password") }) {
		t.Fatal("the archived transcript must read back")
	}

	// forget removes it for good.
	qryMust(t, Forget(conn, sid))
	if after, err := Resolve(conn, sid); err != nil || len(after) != 0 {
		t.Fatalf("got %d rows, %v", len(after), err)
	}
}

// --- CJK: NFC normalization + short-query (2-syllable Korean) search ---

func TestNfdFixtureIsActuallyDecomposed(t *testing.T) {
	nfd := qryNfdHoesa()
	composed := NFC(nfd)
	if nfd == composed {
		t.Fatal("fixture must differ from its NFC form")
	}
	if len([]rune(composed)) != 2 {
		t.Fatal("NFC 회사 is two syllables")
	}
	if composed != "회사" {
		t.Fatal("NFC form must be the composed word")
	}
	if NFC("회사") != "회사" { // NFC is idempotent
		t.Fatal("NFC must be idempotent")
	}
}

// The #1 bug from the user eval: Korean stored on disk as NFD (macOS) must be
// found by an NFC query. We index it through the same NFC-on-write the fixed
// sync uses, starting from explicit NFD bytes, then search the composed
// literal. Padded to >=3 chars so this exercises the trigram FTS path
// specifically.
func TestNfdMessageIsFoundByNfcQueryViaFts(t *testing.T) {
	conn := qryCurationFresh(t)
	nfdText := qryNfdHoesa() + " 프로젝트" // "회사 프로젝트", 회사 is NFD
	text := NFC(nfdText)
	qryExec(t, conn, `INSERT OR REPLACE INTO files
         (path, mtime, size, session_id, tool, project, title, started, ended, msg_count, kind)
         VALUES ('/fake/k.jsonl', 0, 0, 'k1', 'codex', '/p', 't', NULL, NULL, 1, 'main')`)
	qryExec(t, conn, "INSERT INTO messages(session_id, role, text) VALUES ('k1','user',?1)", text)
	qryExec(t, conn, "INSERT INTO msgs(rowid, text) VALUES (last_insert_rowid(), ?1)", text)

	hits := qrySearch(t, conn, "회사 프로젝트")
	if !slices.Contains(qryHitIDs(hits), "k1") {
		t.Fatal("NFC query must find the NFD-sourced message")
	}
	// A decomposed query is normalized too, so it also matches.
	nfdQuery := qryNfdHoesa() + " 프로젝트"
	if !slices.Contains(qryHitIDs(qrySearch(t, conn, nfdQuery)), "k1") {
		t.Fatal("a decomposed query must match too")
	}
}

// Archived sessions: a pre-fix archive holds an NFD transcript; rehydrate on a
// schema bump must re-normalize it, or archived Korean sessions silently
// vanish from search on the very upgrade that ships this fix.
func TestArchivedNfdTranscriptSearchableAfterRehydrate(t *testing.T) {
	conn := qryCurationFresh(t)
	transcript, err := json.Marshal([][2]string{
		{"user", "korean question"},
		{"assistant", qryNfdHoesa() + " 프로젝트"},
	})
	qryMust(t, err)
	qryExec(t, conn, `INSERT INTO archive
         (session_id, path, mtime, size, tool, project, title, started, ended,
          msg_count, kind, transcript, touched, archived_at)
         VALUES ('arcK','/gone/k.jsonl',0,0,'codex','/p','korean archived',
                 NULL, NULL, 2, 'main', ?1, '[]', '2026-06-12T00:00:00Z')`, string(transcript))
	conn.Close()
	stale, err := Open()
	qryMust(t, err)
	qryExec(t, stale, "PRAGMA user_version = 0")
	stale.Close()
	conn, err = Open()
	qryMust(t, err)
	t.Cleanup(func() { conn.Close() })
	if !slices.Contains(qryHitIDs(qrySearch(t, conn, "회사 프로젝트")), "arcK") {
		t.Fatal("rehydrate must re-normalize archived NFD text to NFC")
	}
}

func qrySearchLike(t *testing.T, conn store.Queryer, query string) []Hit {
	t.Helper()
	hits, err := SearchLike(conn, query, 10, nil, nil)
	qryMust(t, err)
	return hits
}

// 2-syllable Korean (회사) is below the trigram floor and unsearchable by FTS;
// search_like finds it. This is the headline bug the user eval flagged.
func TestShortKoreanQueryMatchesViaLike(t *testing.T) {
	conn := qryCurationFresh(t)
	qryCurationSeedMsg(t, conn, "k1", "/p", "company", "2026-06-10T10:00:00+00:00", "우리 회사 온보딩 절차")
	qryCurationSeedMsg(t, conn, "k2", "/p", "other", "2026-06-09T10:00:00+00:00", "rate limiter off-by-one")
	hits := qrySearchLike(t, conn, "회사")
	ids := qryHitIDs(hits)
	if !slices.Contains(ids, "k1") {
		t.Fatal("2-char Korean must match via LIKE")
	}
	if slices.Contains(ids, "k2") {
		t.Fatal("k2 must not match")
	}
	h := hits[slices.Index(ids, "k1")]
	if !strings.Contains(h.Snippet, "\u0002회사\u0003") {
		t.Fatalf("match must be delimited like FTS: %q", h.Snippet)
	}
	if h.Role != "user" {
		t.Fatalf("role = %q", h.Role)
	}
	// A decomposed 2-char query is normalized and matches the same row.
	if !slices.Contains(qryHitIDs(qrySearchLike(t, conn, qryNfdHoesa())), "k1") {
		t.Fatal("a decomposed query must match too")
	}
}

func TestShortLatinQueryMatchesViaLike(t *testing.T) {
	conn := qryCurationFresh(t)
	qryCurationSeedMsg(t, conn, "l1", "/p", "db", "2026-06-10T10:00:00+00:00", "the DB connection pool leaked")
	if !slices.Contains(qryHitIDs(qrySearchLike(t, conn, "db")), "l1") {
		t.Fatal("db must match")
	}
	if hits := qrySearchLike(t, conn, "zz"); len(hits) != 0 {
		t.Fatalf("got %d hits", len(hits))
	}
}

func TestShortQueryEscapesLikeWildcards(t *testing.T) {
	conn := qryCurationFresh(t)
	// e1 contains the literal "9%x"; e2 contains "9zx". A query of "9%x" must
	// match only e1. If % were treated as a wildcard, "9%x" would also match
	// "9zx" (9, any, x) and let e2 through - so this distinguishes literal from
	// wildcard. (search_like is called directly, bypassing the 3-char routing.)
	qryCurationSeedMsg(t, conn, "e1", "/p", "lit", "2026-06-10T10:00:00+00:00", "rate was 9%x today")
	qryCurationSeedMsg(t, conn, "e2", "/p", "wild", "2026-06-09T10:00:00+00:00", "rate was 9zx today")
	ids := qryHitIDs(qrySearchLike(t, conn, "9%x"))
	if !slices.Equal(ids, []string{"e1"}) {
		t.Fatalf("%% must be escaped to a literal, not a wildcard: %v", ids)
	}
}

func TestShortQueryOrdersByRecency(t *testing.T) {
	conn := qryCurationFresh(t)
	qryCurationSeedMsg(t, conn, "r_old", "/p", "old", "2026-06-01T10:00:00+00:00", "회사 A")
	qryCurationSeedMsg(t, conn, "r_new", "/p", "new", "2026-06-15T10:00:00+00:00", "회사 B")
	ids := qryHitIDs(qrySearchLike(t, conn, "회사"))
	if !slices.Equal(ids, []string{"r_new", "r_old"}) {
		t.Fatalf("newest session first (LIKE has no rank): %v", ids)
	}
}

func TestLongQueryStillUsesFtsUnchanged(t *testing.T) {
	conn := qryCurationFresh(t)
	qryExec(t, conn, `INSERT OR REPLACE INTO files
         (path, mtime, size, session_id, tool, project, title, started, ended, msg_count, kind)
         VALUES ('/fake/g1.jsonl', 0, 0, 'g1', 'codex', '/p', 'fts', ?1, ?1, 1, 'main')`, "2026-06-10T10:00:00+00:00")
	qryExec(t, conn, "INSERT INTO messages(session_id, role, text) VALUES ('g1','assistant','negative balance bug')")
	qryExec(t, conn, "INSERT INTO msgs(rowid, text) VALUES (last_insert_rowid(), 'negative balance bug')")
	if !slices.Contains(qryHitIDs(qrySearch(t, conn, "negative")), "g1") {
		t.Fatal("a long query must still find g1")
	}
}

func TestTagsAreNfcNormalizedOnAddFilterAndRemove(t *testing.T) {
	conn := qryCurationFresh(t)
	qryCurationSeed(t, conn, "nfc1", "codex", "/proj/api", "accent tag", "2026-06-10T10:00:00+00:00")
	// "cafe" + combining acute accent = the decomposed (NFD) form of "café",
	// as produced by macOS IMEs. All entry points must converge on NFC.
	nfd := "café"
	nfc := "café"
	qryMust(t, AddTag(conn, "nfc1", nfd))
	if !qryHasTag(qryTagCounts(t, conn), nfc) {
		t.Fatal("stored tag must be the composed (NFC) form")
	}
	// The list filter matches whichever form the user types.
	for _, form := range []string{nfd, nfc} {
		form := form
		rows, err := Recent(conn, 10, nil, nil, &form, false)
		qryMust(t, err)
		if len(rows) != 1 {
			t.Fatalf("tag filter must match form %q: %d rows", form, len(rows))
		}
	}
	// And removal accepts the decomposed form too.
	removed, err := RemoveTag(conn, "nfc1", nfd)
	qryMust(t, err)
	if removed != 1 {
		t.Fatalf("removed %d", removed)
	}
	if counts := qryTagCounts(t, conn); len(counts) != 0 {
		t.Fatalf("%v", counts)
	}
}
