// Port of brokk-sessionwiki 0.34.30 tests/search.rs: search semantics and
// tokenizer configuration against a disposable index.
//
// Not ported: cli_rejects_roles_the_index_does_not_store and
// cli_accepts_comma_separated_search_roles, which run the `sessionwiki`
// binary (src/main.rs is not part of this port). The role check the first one
// reaches is covered by TestParseRoleRejectsRolesTheIndexDoesNotStore.

package brokksessionwiki

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// qrySearchFresh opens a new index in a throwaway data directory. Rust shares
// one process-global SESSIONWIKI_DATA under a lock; each Go test sets its own.
func qrySearchFresh(t *testing.T) (*store.Connection, string) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("SESSIONWIKI_DATA", dir)
	conn, err := Open()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return conn, dir
}

func qryExec(t *testing.T, conn store.Queryer, query string, args ...any) {
	t.Helper()
	if _, err := conn.Exec(query, args...); err != nil {
		t.Fatal(err)
	}
}

func qrySeedMessage(t *testing.T, conn store.Queryer, id, text string) {
	t.Helper()
	qrySeedRoleMessage(t, conn, id, RoleUser, text)
}

func qrySeedRoleMessage(t *testing.T, conn store.Queryer, id string, role Role, text string) {
	t.Helper()
	qryExec(t, conn, `INSERT OR REPLACE INTO files
         (path, mtime, size, session_id, tool, project, title, started, ended, msg_count, kind)
         VALUES (?1, 0, 0, ?2, 'codex', '/search', ?2, '2026-06-10T10:00:00+00:00',
                 '2026-06-10T10:00:00+00:00', 1, 'main')`, fmt.Sprintf("/fake/%s.jsonl", id), id)
	result, err := conn.Exec("INSERT INTO messages(session_id, role, text) VALUES (?1, ?2, ?3)", id, role.Label(), text)
	if err != nil {
		t.Fatal(err)
	}
	messageID, err := result.LastInsertId()
	if err != nil {
		t.Fatal(err)
	}
	qryExec(t, conn, "INSERT INTO msgs(rowid, text) VALUES (?1, ?2)", messageID, text)
}

func qrySearch(t *testing.T, conn store.Queryer, query string) []Hit {
	t.Helper()
	hits, err := Search(conn, query, 10, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	return hits
}

func qrySearchRoles(t *testing.T, conn store.Queryer, query string, roles ...Role) []Hit {
	t.Helper()
	hits, err := SearchWithRoles(conn, query, 10, nil, nil, &roles)
	if err != nil {
		t.Fatal(err)
	}
	return hits
}

func qryHitIDs(hits []Hit) []string {
	ids := []string{}
	for _, hit := range hits {
		ids = append(ids, hit.Row.SessionID)
	}
	return ids
}

func qryExpectIDs(t *testing.T, hits []Hit, want []string, why string) {
	t.Helper()
	if got := qryHitIDs(hits); !slices.Equal(got, want) {
		t.Fatalf("%s: got %v, want %v", why, got, want)
	}
}

func qryQueryString(t *testing.T, conn store.Queryer, query string, args ...any) string {
	t.Helper()
	var value string
	if err := conn.QueryRow(query, args...).Scan(&value); err != nil {
		t.Fatal(err)
	}
	return value
}

func qryQueryInt(t *testing.T, conn store.Queryer, query string, args ...any) int64 {
	t.Helper()
	var value int64
	if err := conn.QueryRow(query, args...).Scan(&value); err != nil {
		t.Fatal(err)
	}
	return value
}

func TestParseRoleRejectsRolesTheIndexDoesNotStore(t *testing.T) {
	_, err := ParseRole("system")
	if err == nil || !strings.Contains(err.Error(), "role must be user, assistant, or tool") {
		t.Fatalf("got %v", err)
	}
}

func TestRoleFilterExcludesToolOnlyMatchesAndLeavesDefaultSearchUnchanged(t *testing.T) {
	conn, _ := qrySearchFresh(t)
	qrySeedRoleMessage(t, conn, "tool-only", RoleTool, "unique needle from command output")

	hits := qrySearch(t, conn, "unique needle")
	if len(hits) != 1 {
		t.Fatalf("got %d hits", len(hits))
	}
	if hits[0].Role != "tool" {
		t.Fatalf("role = %q", hits[0].Role)
	}

	if got := qrySearchRoles(t, conn, "unique needle", RoleUser, RoleAssistant); len(got) != 0 {
		t.Fatalf("got %d hits", len(got))
	}
}

func TestRoleFilterReturnsTheBestAllowedMessageForEachSession(t *testing.T) {
	conn, _ := qrySearchFresh(t)
	qrySeedRoleMessage(t, conn, "mixed-roles", RoleTool, "beacon")
	qrySeedRoleMessage(t, conn, "mixed-roles", RoleAssistant, "assistant beacon")

	unfiltered := qrySearch(t, conn, "beacon")
	if unfiltered[0].Role != "tool" {
		t.Fatalf("role = %q", unfiltered[0].Role)
	}

	hits := qrySearchRoles(t, conn, "beacon", RoleUser, RoleAssistant)
	if len(hits) != 1 {
		t.Fatalf("got %d hits", len(hits))
	}
	if hits[0].Row.SessionID != "mixed-roles" {
		t.Fatalf("session = %q", hits[0].Row.SessionID)
	}
	if hits[0].Role != "assistant" {
		t.Fatalf("role = %q", hits[0].Role)
	}
	if !strings.Contains(hits[0].Snippet, "assistant") {
		t.Fatalf("%q", hits[0].Snippet)
	}
}

func TestRoleFilterRunsBeforeTheFtsCandidateCap(t *testing.T) {
	conn, _ := qrySearchFresh(t)
	tx, err := conn.Begin()
	if err != nil {
		t.Fatal(err)
	}
	insertFile, err := tx.Prepare(`INSERT INTO files
             (path, mtime, size, session_id, tool, project, title, started, ended, msg_count, kind)
             VALUES (?1, 0, 0, ?2, 'codex', '/search', ?2, '2026-06-10T10:00:00+00:00',
                     '2026-06-10T10:00:00+00:00', 1, 'main')`)
	if err != nil {
		t.Fatal(err)
	}
	insertMessage, err := tx.Prepare("INSERT INTO messages(session_id, role, text) VALUES (?1, 'tool', 'rankneedle')")
	if err != nil {
		t.Fatal(err)
	}
	insertFts, err := tx.Prepare("INSERT INTO msgs(rowid, text) VALUES (?1, 'rankneedle')")
	if err != nil {
		t.Fatal(err)
	}
	for n := 0; n < 4_001; n++ {
		id := fmt.Sprintf("tool-overflow-%04d", n)
		if _, err := insertFile.Exec(fmt.Sprintf("/fake/%s.jsonl", id), id); err != nil {
			t.Fatal(err)
		}
		result, err := insertMessage.Exec(id)
		if err != nil {
			t.Fatal(err)
		}
		rowid, err := result.LastInsertId()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := insertFts.Exec(rowid); err != nil {
			t.Fatal(err)
		}
	}
	insertFts.Close()
	insertMessage.Close()
	insertFile.Close()
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	longContext := strings.Repeat("background ", 500) + "rankneedle"
	qrySeedRoleMessage(t, conn, "assistant-after-cap", RoleAssistant, longContext)

	for _, hit := range qrySearch(t, conn, "rankneedle") {
		if hit.Row.SessionID == "assistant-after-cap" {
			t.Fatal("the unfiltered search must not reach the session past the cap")
		}
	}

	filtered := qrySearchRoles(t, conn, "rankneedle", RoleAssistant)
	if len(filtered) != 1 {
		t.Fatalf("got %d hits", len(filtered))
	}
	if filtered[0].Row.SessionID != "assistant-after-cap" {
		t.Fatalf("session = %q", filtered[0].Row.SessionID)
	}
}

func TestRoleFilterAppliesToTheShortTermLikePath(t *testing.T) {
	conn, _ := qrySearchFresh(t)
	qrySeedRoleMessage(t, conn, "short-term", RoleAssistant, "xy in the assistant reply")
	qrySeedRoleMessage(t, conn, "short-term", RoleTool, "xy in newer tool output")

	hits := qrySearchRoles(t, conn, "xy", RoleAssistant)
	if len(hits) != 1 {
		t.Fatalf("got %d hits", len(hits))
	}
	if hits[0].Role != "assistant" {
		t.Fatalf("role = %q", hits[0].Role)
	}
	if !strings.Contains(hits[0].Snippet, "assistant reply") {
		t.Fatalf("%q", hits[0].Snippet)
	}
}

func TestNewIndexDefaultsToTrigramAndCreatesExternalContentFts(t *testing.T) {
	conn, _ := qrySearchFresh(t)

	spec, err := TokenizerSpec(conn)
	if err != nil {
		t.Fatal(err)
	}
	if spec != "trigram" {
		t.Fatalf("spec = %q", spec)
	}
	ddl := qryQueryString(t, conn, "SELECT sql FROM sqlite_master WHERE name = 'msgs'")
	for _, want := range []string{"content='messages'", "content_rowid='id'", "tokenize='trigram'"} {
		if !strings.Contains(ddl, want) {
			t.Fatalf("%s missing from %s", want, ddl)
		}
	}
	if version := qryQueryInt(t, conn, "PRAGMA user_version"); version != SchemaVersion {
		t.Fatalf("user_version = %d", version)
	}
}

func TestOpeningCurrentIndexSucceedsWhileAnotherConnectionHoldsWriteLock(t *testing.T) {
	conn, _ := qrySearchFresh(t)
	qrySeedMessage(t, conn, "writer-lock", "searchable result")

	path, err := DBPath()
	if err != nil {
		t.Fatal(err)
	}
	blocker, err := store.OpenConnection(path)
	if err != nil {
		t.Fatal(err)
	}
	defer blocker.Close()
	qryExec(t, blocker, "PRAGMA busy_timeout = 5000")
	qryExec(t, blocker, "BEGIN IMMEDIATE")

	hits, openErr := func() ([]Hit, error) {
		reopened, err := Open()
		if err != nil {
			return nil, err
		}
		defer reopened.Close()
		return Search(reopened, "searchable result", 10, nil, nil)
	}()
	qryExec(t, blocker, "ROLLBACK")

	if openErr != nil {
		t.Fatalf("current index open and search should not need a write lock: %v", openErr)
	}
	if !slices.Contains(qryHitIDs(hits), "writer-lock") {
		t.Fatalf("got %v", qryHitIDs(hits))
	}
}

func TestUnquotedTermsMatchWhenSeparatedInOneMessage(t *testing.T) {
	conn, _ := qrySearchFresh(t)
	qrySeedMessage(t, conn, "separated", "alpha appears early; the matching word comes much later: beta.")

	hits := qrySearch(t, conn, "alpha beta")
	if len(hits) != 1 {
		t.Fatalf("got %d hits", len(hits))
	}
	if hits[0].Row.SessionID != "separated" {
		t.Fatalf("session = %q", hits[0].Row.SessionID)
	}
}

func TestTrigramPhrasesPreserveWhitespaceAndRequireAdjacency(t *testing.T) {
	conn, _ := qrySearchFresh(t)
	qrySeedMessage(t, conn, "wrapped", "before alpha\n  beta after")
	qrySeedMessage(t, conn, "adjacent", "before alpha beta after")
	qrySeedMessage(t, conn, "apart", "before alpha elsewhere beta after")

	qryExpectIDs(t, qrySearch(t, conn, `"alpha beta"`), []string{"adjacent"}, "quoted phrase")
	qryExpectIDs(t, qrySearch(t, conn, `"alpha beta`), []string{"adjacent"}, "an unmatched quote opens a phrase to end")
	qryExpectIDs(t, qrySearch(t, conn, "\"alpha\n  beta\""), []string{"wrapped"}, "phrase whitespace")
}

func TestTermsInDifferentMessagesOfOneSessionDoNotMatch(t *testing.T) {
	conn, _ := qrySearchFresh(t)
	qrySeedMessage(t, conn, "split", "alpha is in this message")
	qrySeedMessage(t, conn, "split", "beta is in another message")

	if hits := qrySearch(t, conn, "alpha beta"); len(hits) != 0 {
		t.Fatalf("got %d hits", len(hits))
	}
}

func TestMixedShortLongAndAllShortTermsAreAnded(t *testing.T) {
	conn, _ := qrySearchFresh(t)
	qrySeedMessage(t, conn, "mixed", "the DB reconnect can retry")
	hits := qrySearch(t, conn, "DB retry")
	if len(hits) != 1 {
		t.Fatalf("got %d hits", len(hits))
	}
	if hits[0].Row.SessionID != "mixed" {
		t.Fatalf("session = %q", hits[0].Row.SessionID)
	}

	qrySeedMessage(t, conn, "all-short", "use db with id")
	qrySeedMessage(t, conn, "split-short", "db in one message")
	qrySeedMessage(t, conn, "split-short", "id in another message")
	qryExpectIDs(t, qrySearch(t, conn, "db id"), []string{"all-short"}, "all short terms")
}

func TestQuotesAndFtsOperatorWordsAreSearchedAsText(t *testing.T) {
	conn, _ := qrySearchFresh(t)
	qrySeedMessage(t, conn, "operators", `literal AND OR NEAR * marker; say "hello" here`)

	hits := qrySearch(t, conn, `AND "OR" NEAR *`)
	if len(hits) != 1 {
		t.Fatalf("got %d hits", len(hits))
	}
	if hits[0].Row.SessionID != "operators" {
		t.Fatalf("session = %q", hits[0].Row.SessionID)
	}

	hits = qrySearch(t, conn, `"say ""hello"""`)
	if len(hits) != 1 {
		t.Fatalf("escaped quotes remain searchable text: %d hits", len(hits))
	}
	if hits[0].Row.SessionID != "operators" {
		t.Fatalf("session = %q", hits[0].Row.SessionID)
	}
}

func TestSnippetsHighlightAllShortTermsOnTheLikePath(t *testing.T) {
	conn, _ := qrySearchFresh(t)
	qrySeedMessage(t, conn, "snippet", "first words db among records and id near the end")

	hits := qrySearch(t, conn, "db id")
	if len(hits) != 1 {
		t.Fatalf("got %d hits", len(hits))
	}
	if !strings.Contains(hits[0].Snippet, "\u0002db\u0003") {
		t.Fatalf("%q", hits[0].Snippet)
	}
	if !strings.Contains(hits[0].Snippet, "\u0002id\u0003") {
		t.Fatalf("%q", hits[0].Snippet)
	}
}

func TestFtsSnippetsHighlightTermsAndExactPhraseWhitespace(t *testing.T) {
	conn, _ := qrySearchFresh(t)
	qrySeedMessage(t, conn, "snippet-fts", "first alpha\n  beta")

	hits := qrySearch(t, conn, "first \"alpha\n  beta\"")
	if len(hits) != 1 {
		t.Fatalf("got %d hits", len(hits))
	}
	if !strings.Contains(hits[0].Snippet, "\u0002first\u0003") {
		t.Fatalf("%q", hits[0].Snippet)
	}
	if !strings.Contains(hits[0].Snippet, "\u0002alpha\n  beta\u0003") {
		t.Fatalf("%q", hits[0].Snippet)
	}
}

// searchAdapter is the test's one-file adapter.
type searchAdapter struct {
	AdapterDefaults
	source string
	parses *atomic.Int64
}

func (a *searchAdapter) Name() string { return "search-fixture" }

func (a *searchAdapter) Root() (string, bool) { return filepath.Dir(a.source), true }

func (a *searchAdapter) Discover() Discovered { return Discovered{Files: []string{a.source}} }

func (a *searchAdapter) Parse(path string) (*Session, error) {
	a.parses.Add(1)
	text, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return &Session{
		ID:      "reindexed-session",
		Tool:    a.Name(),
		Path:    path,
		Project: "/search",
		Title:   "reindex fixture",
		Messages: []Message{{
			Role: RoleUser,
			Text: string(text),
		}},
	}, nil
}

func qrySearchAdapters(source string, parses *atomic.Int64) []Adapter {
	return []Adapter{&searchAdapter{source: source, parses: parses}}
}

func TestUnicode61PersistsRebuildsFtsWithoutParsingAndMatchesWrappedPhrase(t *testing.T) {
	conn, dir := qrySearchFresh(t)
	source := filepath.Join(dir, "session.txt")
	if err := os.WriteFile(source, []byte("before alpha\n  beta after"), 0o644); err != nil {
		t.Fatal(err)
	}
	parses := new(atomic.Int64)
	adapters := qrySearchAdapters(source, parses)

	if err := SyncWith(conn, adapters, nil); err != nil {
		t.Fatal(err)
	}
	parseCount := parses.Load()
	if parseCount != 1 {
		t.Fatalf("parse count = %d", parseCount)
	}
	changed, err := SetTokenizerSpec(conn, "unicode61")
	if err != nil || !changed {
		t.Fatalf("first set = %v, %v", changed, err)
	}
	changed, err = SetTokenizerSpec(conn, "unicode61")
	if err != nil || changed {
		t.Fatalf("second set = %v, %v", changed, err)
	}
	if parses.Load() != parseCount {
		t.Fatalf("parse count moved to %d", parses.Load())
	}

	raw := qryQueryString(t, conn, "SELECT text FROM messages WHERE session_id = 'reindexed-session'")
	if raw != "before alpha\n  beta after" {
		t.Fatalf("raw = %q", raw)
	}
	conn.Close()

	conn, err = Open()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	spec, err := TokenizerSpec(conn)
	if err != nil || spec != "unicode61" {
		t.Fatalf("spec = %q, %v", spec, err)
	}
	hits := qrySearch(t, conn, `"alpha beta"`)
	if len(hits) != 1 {
		t.Fatalf("got %d hits", len(hits))
	}
	if hits[0].Row.SessionID != "reindexed-session" {
		t.Fatalf("session = %q", hits[0].Row.SessionID)
	}
}

func TestUnicode61FindsShortWordsThroughFtsNotSubstringLike(t *testing.T) {
	conn, _ := qrySearchFresh(t)
	qrySeedMessage(t, conn, "word", "the id is here")
	qrySeedMessage(t, conn, "substring", "identity is here")
	if _, err := SetTokenizerSpec(conn, "unicode61"); err != nil {
		t.Fatal(err)
	}

	qryExpectIDs(t, qrySearch(t, conn, "id"), []string{"word"}, "short word")
}

func TestUnicode61TokenlessPunctuationTermReturnsNoHitsWithoutSqlError(t *testing.T) {
	conn, _ := qrySearchFresh(t)
	qrySeedMessage(t, conn, "punctuation", "ordinary searchable words")
	if _, err := SetTokenizerSpec(conn, "unicode61"); err != nil {
		t.Fatal(err)
	}

	if hits := qrySearch(t, conn, "***"); len(hits) != 0 {
		t.Fatalf("got %d hits", len(hits))
	}
}

func TestInvalidTokenizerLeavesExistingIndexAndSettingUnchanged(t *testing.T) {
	conn, _ := qrySearchFresh(t)
	qrySeedMessage(t, conn, "preserved", "searchable words remain")
	ddl := qryQueryString(t, conn, "SELECT sql FROM sqlite_master WHERE name = 'msgs'")

	if _, err := SetTokenizerSpec(conn, "unicode61 unknown_option"); err == nil {
		t.Fatal("an unknown tokenizer option must be refused")
	}
	if spec, err := TokenizerSpec(conn); err != nil || spec != "trigram" {
		t.Fatalf("spec = %q, %v", spec, err)
	}
	if after := qryQueryString(t, conn, "SELECT sql FROM sqlite_master WHERE name = 'msgs'"); after != ddl {
		t.Fatalf("ddl changed: %s", after)
	}
	if hits := qrySearch(t, conn, "searchable words"); len(hits) != 1 {
		t.Fatalf("got %d hits", len(hits))
	}
}

func TestTokenizerSpecWithQuotesCannotInjectSql(t *testing.T) {
	conn, _ := qrySearchFresh(t)
	qrySeedMessage(t, conn, "preserved", "searchable words remain")

	malicious := "trigram'); DROP TABLE messages; --"
	if _, err := SetTokenizerSpec(conn, malicious); err == nil {
		t.Fatal("a malicious spec must be refused")
	}
	if spec, err := TokenizerSpec(conn); err != nil || spec != "trigram" {
		t.Fatalf("spec = %q, %v", spec, err)
	}
	if messages := qryQueryInt(t, conn, "SELECT count(*) FROM messages"); messages != 1 {
		t.Fatalf("messages = %d", messages)
	}

	quoted := "unicode61 tokenchars '._-'"
	if changed, err := SetTokenizerSpec(conn, quoted); err != nil || !changed {
		t.Fatalf("set = %v, %v", changed, err)
	}
	if spec, err := TokenizerSpec(conn); err != nil || spec != quoted {
		t.Fatalf("spec = %q, %v", spec, err)
	}
	if messages := qryQueryInt(t, conn, "SELECT count(*) FROM messages"); messages != 1 {
		t.Fatalf("messages = %d", messages)
	}
}

func TestCacheRebuildUsesTheStoredTokenizer(t *testing.T) {
	conn, _ := qrySearchFresh(t)
	if _, err := SetTokenizerSpec(conn, "unicode61"); err != nil {
		t.Fatal(err)
	}
	qryExec(t, conn, "PRAGMA user_version = 0")
	conn.Close()

	conn, err := Open()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	if spec, err := TokenizerSpec(conn); err != nil || spec != "unicode61" {
		t.Fatalf("spec = %q, %v", spec, err)
	}
	ddl := qryQueryString(t, conn, "SELECT sql FROM sqlite_master WHERE name = 'msgs'")
	if !strings.Contains(ddl, "tokenize='unicode61'") {
		t.Fatal(ddl)
	}
}

func TestMcpShortQueryGuardDependsOnTokenizer(t *testing.T) {
	conn, _ := qrySearchFresh(t)
	guard := func(query string) bool {
		t.Helper()
		_, rejected, err := McpSearchGuard(conn, query)
		if err != nil {
			t.Fatal(err)
		}
		return rejected
	}
	if !guard("xy") {
		t.Fatal("xy must be refused under trigram")
	}
	if guard("xyz") {
		t.Fatal("xyz must be accepted under trigram")
	}
	if !guard("   ") {
		t.Fatal("a blank query must be refused")
	}

	if _, err := SetTokenizerSpec(conn, "unicode61"); err != nil {
		t.Fatal(err)
	}
	if guard("xy") {
		t.Fatal("xy must be accepted under unicode61")
	}
	if !guard("   ") {
		t.Fatal("a blank query must be refused")
	}
}

func TestReindexingASessionRemovesItsOldExternalContentRows(t *testing.T) {
	conn, dir := qrySearchFresh(t)
	source := filepath.Join(dir, "session.txt")
	if err := os.WriteFile(source, []byte("old material phrase"), 0o644); err != nil {
		t.Fatal(err)
	}
	adapters := qrySearchAdapters(source, new(atomic.Int64))

	if err := SyncWith(conn, adapters, nil); err != nil {
		t.Fatal(err)
	}
	if hits := qrySearch(t, conn, "old phrase"); len(hits) != 1 {
		t.Fatalf("got %d hits", len(hits))
	}
	if err := os.WriteFile(source, []byte("new material now"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := SyncWith(conn, adapters, nil); err != nil {
		t.Fatal(err)
	}

	if hits := qrySearch(t, conn, "old phrase"); len(hits) != 0 {
		t.Fatalf("got %d hits", len(hits))
	}
	if hits := qrySearch(t, conn, "new material"); len(hits) != 1 {
		t.Fatalf("got %d hits", len(hits))
	}
}

// `--project` is a substring of the folder, taken literally: `_` in a name
// such as `my_app` is an underscore, not any character, and `%` is a percent
// sign rather than "every project".
func TestTheProjectFilterMatchesItsTextLiterally(t *testing.T) {
	conn, _ := qrySearchFresh(t)
	for _, entry := range [][2]string{{"under", "/w/my_app"}, {"dash", "/w/my-app"}} {
		id, project := entry[0], entry[1]
		qryExec(t, conn, `INSERT OR REPLACE INTO files
             (path, mtime, size, session_id, tool, project, title, started, ended, msg_count, kind)
             VALUES (?1, 0, 0, ?2, 'codex', ?3, ?2, '2026-06-10T10:00:00+00:00',
                     '2026-06-10T10:00:00+00:00', 1, 'main')`, fmt.Sprintf("/fake/%s.jsonl", id), id, project)
		result, err := conn.Exec("INSERT INTO messages(session_id, role, text) VALUES (?1, 'user', 'deploy ab')", id)
		if err != nil {
			t.Fatal(err)
		}
		mid, err := result.LastInsertId()
		if err != nil {
			t.Fatal(err)
		}
		qryExec(t, conn, "INSERT INTO msgs(rowid, text) VALUES (?1, 'deploy ab')", mid)
	}
	recent := func(project string) []string {
		t.Helper()
		rows, err := Recent(conn, 10, nil, &project, nil, false)
		if err != nil {
			t.Fatal(err)
		}
		ids := []string{}
		for _, row := range rows {
			ids = append(ids, row.SessionID)
		}
		return ids
	}
	search := func(query, project string) []string {
		t.Helper()
		hits, err := Search(conn, query, 10, nil, &project)
		if err != nil {
			t.Fatal(err)
		}
		return qryHitIDs(hits)
	}
	if got := recent("my_app"); !slices.Equal(got, []string{"under"}) {
		t.Fatalf("got %v", got)
	}
	if got := recent("%"); len(got) != 0 {
		t.Fatalf("got %v", got)
	}
	if got := search("deploy", "my_app"); !slices.Equal(got, []string{"under"}) {
		t.Fatalf("full-text path: got %v", got)
	}
	if got := search("ab", "my_app"); !slices.Equal(got, []string{"under"}) {
		t.Fatalf("short-term path: got %v", got)
	}
}
