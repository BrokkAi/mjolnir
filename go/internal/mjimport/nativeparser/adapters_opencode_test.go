// Port of the tests in brokk-sessionwiki 0.34.30 src/adapters/opencode/tests.rs
// and of the `parses_a_sqlite_session` and `an_edit_that_ended_in_error_edited_nothing`
// tests in src/adapters/opencode/v1.rs.

package nativeparser

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/sqlitedb"
)

const ocTestSID = "ses_v2_sanitized_001"

// ocFixture reads one of tests/fixtures/opencode's SQL files, which Rust
// `include_str!`s.
func ocFixture(t testing.TB, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "fixtures", "opencode", name))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func ocTestV1(t testing.TB) string { return ocFixture(t, "v1.sql") }
func ocTestV2(t testing.TB) string { return ocFixture(t, "v2_1_1.sql") }

// ocTestOpen is `Connection::open(path)`: a read-write connection that
// creates the file.
func ocTestOpen(t testing.TB, path string) *sqlitedb.Connection {
	t.Helper()
	conn, err := sqlitedb.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return conn
}

func ocTestExec(t testing.TB, conn *sqlitedb.Connection, query string, args ...any) {
	t.Helper()
	if _, err := conn.Exec(query, args...); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}

// ocTestDatabase is `database(sql)`: a new opencode.db holding the batch.
func ocTestDatabase(t testing.TB, batch string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "opencode.db")
	conn, err := sqlitedb.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(batch); err != nil {
		t.Fatal(err)
	}
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

func ocTestKeys(keys ...StoreKey) []StoreKey { return keys }

func ocTestMillis(millis int64) time.Time { return time.UnixMilli(millis).UTC() }

func ocTestRoles(session *Session) []string {
	roles := []string{}
	for _, message := range session.Messages {
		roles = append(roles, message.Role.Label())
	}
	return roles
}

func ocTestMustStore(t testing.TB, reader *OpenCode, paths ...string) *Store {
	t.Helper()
	found := reader.storeIn(paths)
	if found == nil {
		t.Fatal("no store")
	}
	return found
}

func ocTestMustParseKey(t testing.TB, reader *OpenCode, key string) *Session {
	t.Helper()
	session, err := reader.ParseKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return session
}

func TestV1DiscoveryAndDecodingRemainSupported(t *testing.T) {
	db := ocTestDatabase(t, ocTestV1(t))
	found := ocTestMustStore(t, OpenCodeDefault(), db)
	if found.HadError {
		t.Fatal("the scan reported an error")
	}
	if want := ocTestKeys(StoreKey{Key: ocMakeKey(db, "ses_v1"), Token: 2000}); !slices.Equal(found.Keys, want) {
		t.Fatalf("got %v, want %v", found.Keys, want)
	}
	session := ocTestMustParseKey(t, OpenCodeDefault(), found.Keys[0].Key)
	if session.Title != "Legacy title" {
		t.Fatalf("got %q", session.Title)
	}
	if session.Messages[0].Text != "legacy search marker" {
		t.Fatalf("got %q", session.Messages[0].Text)
	}
}

func TestV2FixtureHasStructuredToolsResultsAndEditEvidence(t *testing.T) {
	db := ocTestDatabase(t, ocTestV2(t))
	found := ocTestMustStore(t, OpenCodeDefault(), db)
	if found.HadError {
		t.Fatal("the scan reported an error")
	}
	created, updated, messageUpdated := int64(1718630400000), int64(1718630500000), int64(1718630440000)
	want := ocTestKeys(StoreKey{Key: ocMakeKey(db, ocTestSID), Token: ocV2Token(&created, &updated, &messageUpdated)})
	if !slices.Equal(found.Keys, want) {
		t.Fatalf("got %v, want %v", found.Keys, want)
	}
	session := ocTestMustParseKey(t, OpenCodeDefault(), found.Keys[0].Key)
	wantRoles := []string{"user", "assistant", "tool", "tool", "assistant", "tool", "tool", "tool", "tool"}
	if got := ocTestRoles(session); !slices.Equal(got, wantRoles) {
		t.Fatalf("got %v, want %v", got, wantRoles)
	}
	summaries, err := ParseSessionKey(OpenCodeDefault(), ocMakeKey(db, ocTestSID))
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"apply_patch", "patch"} {
		found := false
		for _, message := range summaries.Messages {
			if summary, ok := message.Tool.(*ToolEventSummary); ok &&
				summary.Summary.Name == name && summary.Summary.Output != nil && *summary.Summary.Output == "Patch applied" {
				found = true
			}
		}
		if !found {
			t.Fatalf("no %s summary with its output", name)
		}
	}
}

func TestMixedInventoryPrefersV2AndKeepsV1OnlySessions(t *testing.T) {
	db := ocTestDatabase(t, ocTestV2(t))
	conn := ocTestOpen(t, db)
	ocTestExec(t, conn, ocTestV1(t))
	ocTestExec(t, conn, "INSERT INTO session VALUES(?1,NULL,'p1','/old','Stale legacy title',1000,9999)", ocTestSID)
	found := ocTestMustStore(t, OpenCodeDefault(), db)
	if found.HadError {
		t.Fatal("the scan reported an error")
	}
	if len(found.Keys) != 2 {
		t.Fatalf("got %v", found.Keys)
	}
	count := 0
	for _, key := range found.Keys {
		if key.Key == ocMakeKey(db, ocTestSID) {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("got %d keys for the v2 session", count)
	}
	if title := ocTestMustParseKey(t, OpenCodeDefault(), ocMakeKey(db, ocTestSID)).Title; title != "Migrate authentication to JWT" {
		t.Fatalf("got %q", title)
	}
	if title := ocTestMustParseKey(t, OpenCodeDefault(), ocMakeKey(db, "ses_v1")).Title; title != "Legacy title" {
		t.Fatalf("got %q", title)
	}
	// An empty v2 table must still permit a genuinely v1-only session.
	ocTestExec(t, conn, "DELETE FROM session_v2")
	if title := ocTestMustParseKey(t, OpenCodeDefault(), ocMakeKey(db, ocTestSID)).Title; title != "Stale legacy title" {
		t.Fatalf("got %q", title)
	}
}

func TestNativeIdsInDifferentDatabasesRemainDistinct(t *testing.T) {
	first := ocTestDatabase(t, ocTestV2(t))
	second := ocTestDatabase(t, ocTestV2(t))
	found := ocTestMustStore(t, OpenCodeDefault(), first, second)
	if found.HadError {
		t.Fatal("the scan reported an error")
	}
	if len(found.Keys) != 2 {
		t.Fatalf("got %v", found.Keys)
	}
	if found.Keys[0].Key == found.Keys[1].Key {
		t.Fatal("the keys must differ")
	}
	a := ocTestMustParseKey(t, OpenCodeDefault(), found.Keys[0].Key)
	b := ocTestMustParseKey(t, OpenCodeDefault(), found.Keys[1].Key)
	if a.ID == b.ID {
		t.Fatalf("both sessions are %q", a.ID)
	}
}

func TestV2JSONAndRowErrorsDoNotFallBackToAValidV1Copy(t *testing.T) {
	for _, data := range []string{"'not valid JSON'", "CAST(x'ff' AS BLOB)"} {
		db := ocTestDatabase(t, ocTestV2(t))
		conn := ocTestOpen(t, db)
		ocTestExec(t, conn, ocTestV1(t))
		ocTestExec(t, conn, "UPDATE session SET id=?1", ocTestSID)
		ocTestExec(t, conn, fmt.Sprintf("UPDATE session_message SET data=%s WHERE type='user'", data))
		_, err := OpenCodeDefault().ParseKey(ocMakeKey(db, ocTestSID))
		if err == nil {
			t.Fatalf("%s: expected an error", data)
		}
		detail := err.Error()
		if !strings.Contains(detail, "malformed message json") && !strings.Contains(detail, "data") {
			t.Fatalf("%s: %s", data, detail)
		}
	}
}

func TestV2SchemaAndMessageQueryErrorsDoNotTriggerV1Fallback(t *testing.T) {
	for _, ddl := range []string{
		"ALTER TABLE session_v2 RENAME COLUMN id TO missing_id",
		"DROP TABLE session_message",
	} {
		db := ocTestDatabase(t, ocTestV2(t))
		conn := ocTestOpen(t, db)
		ocTestExec(t, conn, ocTestV1(t))
		ocTestExec(t, conn, "UPDATE session SET id=?1", ocTestSID)
		ocTestExec(t, conn, ddl)
		_, err := OpenCodeDefault().ParseKey(ocMakeKey(db, ocTestSID))
		if err == nil {
			t.Fatalf("%s: expected an error", ddl)
		}
		detail := err.Error()
		if !strings.Contains(detail, "session_v2") && !strings.Contains(detail, "session_message") {
			t.Fatalf("%s: %s", ddl, detail)
		}
	}
}

func TestBothSchemaScansKeepSQLAndRowFailuresVisible(t *testing.T) {
	for _, broken := range []string{"session_v2", "session"} {
		good := "session"
		if broken == "session" {
			good = "session_v2"
		}
		for _, fault := range []string{"row", "sql"} {
			db := ocTestDatabase(t, "")
			conn := ocTestOpen(t, db)
			ocTestExec(t, conn, fmt.Sprintf(
				`CREATE TABLE %[1]s(id TEXT, time_updated INTEGER, time_created INTEGER);
                 CREATE TABLE %[2]s(id TEXT, time_updated INTEGER, time_created INTEGER);
                 INSERT INTO %[2]s VALUES('good',7,NULL);
                 INSERT INTO %[1]s VALUES('bad','not a timestamp',NULL);`, broken, good))
			if fault == "sql" {
				ocTestExec(t, conn, fmt.Sprintf("ALTER TABLE %s DROP COLUMN time_updated", broken))
			}
			found := ocTestMustStore(t, OpenCodeDefault(), db)
			label := broken + "/" + fault
			if !found.HadError {
				t.Fatalf("%s: the scan must be partial", label)
			}
			token := int64(7)
			if good == "session_v2" {
				updated := int64(7)
				token = ocV2Token(nil, &updated, nil)
			}
			want := ocTestKeys(StoreKey{Key: ocMakeKey(db, "good"), Token: token})
			if !slices.Equal(found.Keys, want) {
				t.Fatalf("%s: got %v, want %v", label, found.Keys, want)
			}
		}
	}
}

func TestUnreadableV2TimestampsReserveTheIDWithoutHidingHealthyV1Rows(t *testing.T) {
	db := ocTestDatabase(t, ocTestV2(t))
	conn := ocTestOpen(t, db)
	ocTestExec(t, conn, ocTestV1(t))
	ocTestExec(t, conn, "INSERT INTO session SELECT * FROM session_v2")
	ocTestExec(t, conn, "UPDATE session_v2 SET time_updated='bad timestamp'")

	reader := OpenCodeDefault()
	found := ocTestMustStore(t, reader, db)
	if !found.HadError {
		t.Fatal("the scan must be partial")
	}
	want := ocTestKeys(StoreKey{Key: ocMakeKey(db, "ses_v1"), Token: 2000})
	if !slices.Equal(found.Keys, want) {
		t.Fatalf("got %v, want %v", found.Keys, want)
	}
}

func TestUnknownAndCorruptDatabasesArePartialStoresNotJSONFallbacks(t *testing.T) {
	db := ocTestDatabase(t, "CREATE TABLE unrelated(id TEXT)")
	if !ocTestMustStore(t, OpenCodeDefault(), db).HadError {
		t.Fatal("an unknown schema must be a partial store")
	}
	if err := os.WriteFile(db, []byte("not a SQLite database"), 0o644); err != nil {
		t.Fatal(err)
	}
	if !ocTestMustStore(t, OpenCodeDefault(), db).HadError {
		t.Fatal("a corrupt database must be a partial store")
	}
	if _, err := OpenCodeDefault().ParseKey(ocMakeKey(db, ocTestSID)); err == nil {
		t.Fatal("a corrupt database must not parse")
	}
	if err := os.Remove(db); err != nil {
		t.Fatal(err)
	}
	if found := OpenCodeDefault().storeIn([]string{db}); found != nil {
		t.Fatalf("got %v", found)
	}
}

func TestV2FailedToolsKeepTheError(t *testing.T) {
	db := ocTestDatabase(t, ocTestV2(t))
	conn := ocTestOpen(t, db)
	content := museJSON(t, map[string]any{"content": []any{
		map[string]any{"type": "tool", "name": "write", "id": "ok", "state": map[string]any{"status": "completed", "input": map[string]any{"path": "ok.ts", "content": "ok"}, "content": []any{map[string]any{"type": "text", "text": "written"}}}},
		map[string]any{"type": "tool", "name": "edit", "id": "bad", "state": map[string]any{"status": "error", "input": map[string]any{"path": "bad.ts", "newString": "bad"}, "content": []any{}, "error": map[string]any{"message": "permission denied"}}},
		map[string]any{"type": "tool", "name": "write", "id": "failed", "state": map[string]any{"status": "failed", "input": map[string]any{"path": "failed.ts", "content": "bad"}}},
		map[string]any{"type": "tool", "name": "write", "id": "pending", "state": map[string]any{"status": "pending", "input": map[string]any{"path": "pending.ts", "content": "bad"}}},
		map[string]any{"type": "tool", "name": "edit", "id": "running", "state": map[string]any{"status": "running", "input": map[string]any{"path": "running.ts", "newString": "bad"}}},
	}})
	ocTestExec(t, conn, "DELETE FROM session_message WHERE id IN ('msg_003', 'msg_004')")
	ocTestExec(t, conn, "UPDATE session_message SET data=?1 WHERE id='msg_002'", content)
	session := ocTestMustParseKey(t, OpenCodeDefault(), ocMakeKey(db, ocTestSID))
	found := false
	for _, message := range session.Messages {
		if part, ok := message.Tool.(*ToolEventPart); ok {
			if result, ok := part.Part.(ToolPartResult); ok && result.Result.IsError && strings.Contains(result.Result.Text, "permission denied") {
				found = true
			}
		}
	}
	if !found {
		t.Fatal("the failed tool's error is missing")
	}
}

func TestV2MessageSequenceControlsOrderAndFallbackTitle(t *testing.T) {
	db := ocTestDatabase(t, ocTestV2(t))
	conn := ocTestOpen(t, db)
	ocTestExec(t, conn, "UPDATE session_v2 SET title='', parent_id='parent'")
	ocTestExec(t, conn, "INSERT INTO session_message VALUES('last-id',?1,'user',0,1999999999999,NULL,?2)",
		ocTestSID, `{"text":"First by sequence"}`)
	session := ocTestMustParseKey(t, OpenCodeDefault(), ocMakeKey(db, ocTestSID))
	if !session.Subagent {
		t.Fatal("a session with a parent is a subagent")
	}
	if session.Title != "First by sequence" {
		t.Fatalf("got %q", session.Title)
	}
	if session.Messages[0].Text != "First by sequence" {
		t.Fatalf("got %q", session.Messages[0].Text)
	}
}

// ocTestShellSummary is the folded summary of the first tool named name.
func ocTestShellSummary(session *Session, name string) *ToolSummary {
	for _, message := range session.Messages {
		if summary, ok := message.Tool.(*ToolEventSummary); ok && summary.Summary.Name == name {
			return &summary.Summary
		}
	}
	return nil
}

func TestV2MaskedShellCommandRetainsOnlyExecutableInPreview(t *testing.T) {
	db := ocTestDatabase(t, ocTestV2(t))
	conn := ocTestOpen(t, db)
	data := museJSON(t, map[string]any{
		"shellID": "shell1", "command": "curl --token example --output report.json", "status": "exited", "exit": 0,
	})
	ocTestExec(t, conn, "INSERT INTO session_message VALUES('shell-row',?1,'shell',3,1718630500000,NULL,?2)", ocTestSID, data)
	session, err := ParseSessionKey(OpenCodeDefault(), ocMakeKey(db, ocTestSID))
	if err != nil {
		t.Fatal(err)
	}
	shell := ocTestShellSummary(session, "shell")
	if shell == nil {
		t.Fatal("no shell summary")
	}
	body, err := shell.CompactNativeTool(0)
	if err != nil {
		t.Fatal(err)
	}
	if preview := body.Presentation.CommandPreview; preview == nil || *preview != "curl [redacted:credential]" {
		t.Fatalf("unexpected imported preview %+v", body.Presentation)
	}
}

func TestV2ShellCommandsAndPagedOutputSurviveNormalization(t *testing.T) {
	db := ocTestDatabase(t, ocTestV2(t))
	conn := ocTestOpen(t, db)
	data := museJSON(t, map[string]any{
		"shellID": "shell1", "command": "cargo check", "status": "exited", "exit": 1,
		"output": map[string]any{"output": "missing dependency", "cursor": 18, "size": 18, "truncated": false},
	})
	ocTestExec(t, conn, "INSERT INTO session_message VALUES('shell-row',?1,'shell',3,1718630500000,NULL,?2)", ocTestSID, data)
	session, err := ParseSessionKey(OpenCodeDefault(), ocMakeKey(db, ocTestSID))
	if err != nil {
		t.Fatal(err)
	}
	shell := ocTestShellSummary(session, "shell")
	if shell == nil {
		t.Fatal("no shell summary")
	}
	if got := jsIndex(shell.Args, "command"); got != "cargo check" {
		t.Fatalf("got %v", got)
	}
	if shell.Output == nil || *shell.Output != "missing dependency" {
		t.Fatalf("got %v", shell.Output)
	}
	if shell.IsError == nil || !*shell.IsError {
		t.Fatalf("got %v", shell.IsError)
	}
}

// ocTestSource is the `Source` adapter of `schema_tokens_are_distinct_but_activity_dates_remain_real`.
type ocTestSource struct {
	AdapterDefaults
	db     string
	reader *OpenCode
}

func (s *ocTestSource) Name() string                        { return "opencode" }
func (s *ocTestSource) Root() (string, bool)                { return filepath.Dir(s.db), true }
func (s *ocTestSource) Discover() Discovered                { return Discovered{} }
func (s *ocTestSource) Store() *Store                       { return s.reader.storeIn([]string{s.db}) }
func (s *ocTestSource) Parse(path string) (*Session, error) { return OpenCodeDefault().Parse(path) }
func (s *ocTestSource) ModifiedAt(key string) (time.Time, bool) {
	return s.reader.ModifiedAt(key)
}

func TestSchemaTokensAreDistinctButActivityDatesRemainReal(t *testing.T) {
	db := ocTestDatabase(t, ocTestV2(t))
	key := ocMakeKey(db, ocTestSID)
	found := ocTestMustStore(t, OpenCodeDefault(), db)
	if found.Keys[0].Token == 1718630500000 {
		t.Fatalf("the v2 token is a plain timestamp: %d", found.Keys[0].Token)
	}
	want := ocTestMillis(1718630500000)
	if got, ok := OpenCodeDefault().ModifiedAt(key); !ok || !got.Equal(want) {
		t.Fatalf("got %v, %v", got, ok)
	}
	report := Report(&ocTestSource{db: db, reader: OpenCodeDefault()})
	if report == nil {
		t.Fatal("no report")
	}
	if report.Oldest == nil || !report.Oldest.Equal(want) {
		t.Fatalf("got %v", report.Oldest)
	}
	if report.Newest == nil || !report.Newest.Equal(*report.Oldest) {
		t.Fatalf("got %v", report.Newest)
	}
}

func TestV2ShellTimeoutIsAnErrorEvenWithoutOutputOrExitCode(t *testing.T) {
	db := ocTestDatabase(t, ocTestV2(t))
	conn := ocTestOpen(t, db)
	data := museJSON(t, map[string]any{"shellID": "timeout1", "command": "long command", "status": "timeout"})
	ocTestExec(t, conn, "INSERT INTO session_message VALUES('timeout-row',?1,'shell',3,1718630500000,NULL,?2)", ocTestSID, data)
	session, err := ParseSessionKey(OpenCodeDefault(), ocMakeKey(db, ocTestSID))
	if err != nil {
		t.Fatal(err)
	}
	shell := ocTestShellSummary(session, "shell")
	if shell == nil || shell.IsError == nil || !*shell.IsError {
		t.Fatalf("got %v", shell)
	}
}

func TestV2ShellErrorWithoutOutputEmitsAFailedToolResult(t *testing.T) {
	db := ocTestDatabase(t, ocTestV2(t))
	conn := ocTestOpen(t, db)
	data := museJSON(t, map[string]any{"shellID": "shell-error", "command": "make verify", "status": "error"})
	ocTestExec(t, conn, "INSERT INTO session_message VALUES('shell-error',?1,'shell',5,1718630500000,NULL,?2)", ocTestSID, data)

	session := ocTestMustParseKey(t, OpenCodeDefault(), ocMakeKey(db, ocTestSID))
	found := false
	for _, message := range session.Messages {
		if part, ok := message.Tool.(*ToolEventPart); ok {
			if result, ok := part.Part.(ToolPartResult); ok &&
				result.Result.CallID != nil && *result.Result.CallID == "shell-error" && result.Result.IsError {
				found = true
			}
		}
	}
	if !found {
		t.Fatal("no failed result for the shell")
	}
}

func TestActivityQueriesReuseTheInventorySnapshotAndRefreshOnTheNextScan(t *testing.T) {
	db := ocTestDatabase(t, ocTestV2(t))
	reader := OpenCodeDefault()
	found := ocTestMustStore(t, reader, db)
	key := found.Keys[0].Key
	// No connection or query per key: all metadata remains available from the
	// inventory even if the source disappears before its dates are read.
	if err := os.Remove(db); err != nil {
		t.Fatal(err)
	}
	if got, ok := reader.ModifiedAt(key); !ok || !got.Equal(ocTestMillis(1718630500000)) {
		t.Fatalf("got %v, %v", got, ok)
	}
	if reader.storeIn([]string{db}) != nil {
		t.Fatal("a missing database has no store")
	}
	if got, ok := reader.ModifiedAt(key); ok {
		t.Fatalf("got %v", got)
	}
	recreated := ocTestOpen(t, db)
	ocTestExec(t, recreated, ocTestV2(t))
	ocTestExec(t, recreated, "UPDATE session_v2 SET time_updated=1800000000000")
	ocTestMustStore(t, reader, db)
	if got, ok := reader.ModifiedAt(key); !ok || !got.Equal(ocTestMillis(1800000000000)) {
		t.Fatalf("got %v, %v", got, ok)
	}
}

func ocTestMigrationMarker(t testing.TB, conn *sqlitedb.Connection, state map[string]any) {
	t.Helper()
	ocTestExec(t, conn, "CREATE TABLE kv(key TEXT PRIMARY KEY, value TEXT NOT NULL)")
	ocTestExec(t, conn, "INSERT INTO kv VALUES('migration.v1-v2',?1)", museJSON(t, state))
}

func ocTestCount(t testing.TB, conn *sqlitedb.Connection, query string, args ...any) int64 {
	t.Helper()
	var count int64
	if err := conn.QueryRow(query, args...).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

// ocTestLegacyPolicy is `LegacyPolicy::read` over a fresh read connection.
func ocTestLegacyPolicy(t testing.TB, db string) (ocLegacyPolicy, error) {
	t.Helper()
	conn, err := ocOpenRO(db)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.close()
	return ocReadLegacyPolicy(conn)
}

func TestCompletedMigrationDoesNotResurrectDeletedV2SessionsFromLegacyRows(t *testing.T) {
	db := ocTestDatabase(t, ocTestV2(t))
	conn := ocTestOpen(t, db)
	ocTestExec(t, conn, ocTestV1(t))
	ocTestExec(t, conn, "INSERT INTO session SELECT id,parent_id,project_id,directory,title,time_created,time_updated FROM session_v2")
	ocTestExec(t, conn, "INSERT INTO session_v2 SELECT id,parent_id,project_id,directory,title,time_created,time_updated FROM session WHERE id='ses_v1'")
	ocTestMigrationMarker(t, conn, map[string]any{"phase": "completed"})
	ocTestExec(t, conn, "DELETE FROM session_v2 WHERE id=?1", ocTestSID)
	found := ocTestMustStore(t, OpenCodeDefault(), db)
	if found.HadError {
		t.Fatal("the scan reported an error")
	}
	if len(found.Keys) != 1 {
		t.Fatalf("got %v", found.Keys)
	}
	if found.Keys[0].Key != ocMakeKey(db, "ses_v1") {
		t.Fatalf("got %q", found.Keys[0].Key)
	}
	if _, err := OpenCodeDefault().ParseKey(ocMakeKey(db, ocTestSID)); err == nil {
		t.Fatal("a deleted migrated session must not come back from its legacy row")
	}
	if got := ocTestCount(t, conn, "SELECT count(*) FROM session WHERE id=?1", ocTestSID); got != 1 {
		t.Fatalf("got %d", got)
	}
}

func TestMigrationCursorPreservesUnprocessedV1SessionsOnly(t *testing.T) {
	db := ocTestDatabase(t, ocTestV2(t))
	conn := ocTestOpen(t, db)
	ocTestExec(t, conn, ocTestV1(t))
	ocTestExec(t, conn, "INSERT INTO session SELECT id,parent_id,project_id,directory,title,time_created,time_updated FROM session_v2")
	ocTestMigrationMarker(t, conn, map[string]any{"phase": "sessions", "cursor": ocTestSID})
	ocTestExec(t, conn, "DELETE FROM session_v2")
	found := ocTestMustStore(t, OpenCodeDefault(), db)
	if found.HadError {
		t.Fatal("the scan reported an error")
	}
	want := ocTestKeys(StoreKey{Key: ocMakeKey(db, "ses_v1"), Token: 2000})
	if !slices.Equal(found.Keys, want) {
		t.Fatalf("got %v, want %v", found.Keys, want)
	}
	if title := ocTestMustParseKey(t, OpenCodeDefault(), ocMakeKey(db, "ses_v1")).Title; title != "Legacy title" {
		t.Fatalf("got %q", title)
	}
	if _, err := OpenCodeDefault().ParseKey(ocMakeKey(db, ocTestSID)); err == nil {
		t.Fatal("a session at the cursor was migrated and must not parse from v1")
	}
}

func TestUnstartedMigrationKeepsV1SessionsLiveWithAnExistingKvTable(t *testing.T) {
	for _, entry := range [][2]string{
		{"migration.v1-v2", `{"phase":"sessions"}`},
		{"unrelated", "{}"},
	} {
		key, value := entry[0], entry[1]
		db := ocTestDatabase(t, ocTestV2(t))
		conn := ocTestOpen(t, db)
		ocTestExec(t, conn, ocTestV1(t))
		ocTestExec(t, conn, "CREATE TABLE kv(key TEXT PRIMARY KEY,value TEXT NOT NULL)")
		ocTestExec(t, conn, "INSERT INTO kv VALUES(?1,?2)", key, value)
		policy, err := ocTestLegacyPolicy(t, db)
		if err != nil {
			t.Fatal(err)
		}
		if policy.kind != ocLegacyAll {
			t.Fatalf("%s: got %v", key, policy)
		}

		reader := OpenCodeDefault()
		found := ocTestMustStore(t, reader, db)
		if found.HadError {
			t.Fatalf("%s: the scan reported an error", key)
		}
		legacy := ocMakeKey(db, "ses_v1")
		if !slices.Contains(found.Keys, StoreKey{Key: legacy, Token: 2000}) {
			t.Fatalf("%s: got %v", key, found.Keys)
		}
		if title := ocTestMustParseKey(t, reader, legacy).Title; title != "Legacy title" {
			t.Fatalf("%s: got %q", key, title)
		}
	}
}

func TestMigrationMarkersRequireTheV2SessionTable(t *testing.T) {
	for _, phase := range []string{"sessions", "completed"} {
		db := ocTestDatabase(t, ocTestV1(t))
		conn := ocTestOpen(t, db)
		ocTestMigrationMarker(t, conn, map[string]any{"phase": phase})
		if _, err := ocTestLegacyPolicy(t, db); err == nil {
			t.Fatalf("%s: expected an error", phase)
		}

		reader := OpenCodeDefault()
		found := ocTestMustStore(t, reader, db)
		if !found.HadError {
			t.Fatalf("%s: the scan must be partial", phase)
		}
		if len(found.Keys) != 0 {
			t.Fatalf("%s: got %v", phase, found.Keys)
		}
		_, err := reader.ParseKey(ocMakeKey(db, "ses_v1"))
		if err == nil || !strings.Contains(err.Error(), "OpenCode migration state without session_v2") {
			t.Fatalf("%s: got %v", phase, err)
		}
	}
}

func TestBothV2WatermarksChangeTheTokenEvenBelowTheLatestActivity(t *testing.T) {
	db := ocTestDatabase(t, ocTestV2(t))
	conn := ocTestOpen(t, db)
	reader := OpenCodeDefault()
	key := ocMakeKey(db, ocTestSID)
	scan := func() (int64, time.Time) {
		found := ocTestMustStore(t, reader, db)
		if found.HadError {
			t.Fatal("the scan reported an error")
		}
		if len(found.Keys) != 1 {
			t.Fatalf("got %v", found.Keys)
		}
		if found.Keys[0].Key != key {
			t.Fatalf("got %q", found.Keys[0].Key)
		}
		activity, ok := reader.ModifiedAt(key)
		if !ok {
			t.Fatal("no activity time")
		}
		return found.Keys[0].Token, activity
	}
	firstToken, firstActivity := scan()
	if firstToken == 0 {
		t.Fatal("the token is zero")
	}

	ocTestExec(t, conn, "UPDATE session_message SET time_updated=1718630450000 WHERE id='msg_004'")
	secondToken, secondActivity := scan()
	if firstToken == secondToken {
		t.Fatal("the token did not change")
	}
	if !firstActivity.Equal(secondActivity) {
		t.Fatalf("%v != %v", firstActivity, secondActivity)
	}

	ocTestExec(t, conn, "UPDATE session_message SET time_updated=1718630600000 WHERE id='msg_004'")
	_, thirdActivity := scan()
	if !thirdActivity.After(secondActivity) {
		t.Fatalf("%v is not after %v", thirdActivity, secondActivity)
	}
	thirdToken, _ := scan()

	ocTestExec(t, conn, "UPDATE session_v2 SET time_updated=1718630550000")
	fourthToken, fourthActivity := scan()
	if thirdToken == fourthToken {
		t.Fatal("the token did not change")
	}
	if !thirdActivity.Equal(fourthActivity) {
		t.Fatalf("%v != %v", thirdActivity, fourthActivity)
	}
}

func TestV2ActivityHandlesEmptyMessagesNullTimesAndOlderSchemas(t *testing.T) {
	for _, query := range []string{
		"DELETE FROM session_message",
		"UPDATE session_message SET time_updated=NULL",
		"ALTER TABLE session_message DROP COLUMN time_updated",
	} {
		db := ocTestDatabase(t, ocTestV2(t))
		conn := ocTestOpen(t, db)
		ocTestExec(t, conn, query)
		ocTestExec(t, conn, "UPDATE session_v2 SET time_updated=NULL")
		key := ocMakeKey(db, ocTestSID)
		expected := ocTestMillis(1718630400000)
		reader := OpenCodeDefault()
		if got, ok := reader.ModifiedAt(key); !ok || !got.Equal(expected) {
			t.Fatalf("%s: got %v, %v", query, got, ok)
		}
		found := ocTestMustStore(t, reader, db)
		if found.HadError {
			t.Fatalf("%s: the scan reported an error", query)
		}
		if len(found.Keys) != 1 {
			t.Fatalf("%s: got %v", query, found.Keys)
		}
		if got, ok := reader.ModifiedAt(key); !ok || !got.Equal(expected) {
			t.Fatalf("%s: got %v, %v", query, got, ok)
		}
		session := ocTestMustParseKey(t, reader, key)
		if session.Ended == nil || !session.Ended.Equal(expected) {
			t.Fatalf("%s: got %v", query, session.Ended)
		}
	}
}

func TestInvalidMigrationStateKeepsDiscoveryPartialWithoutLosingValidV2Rows(t *testing.T) {
	for _, value := range []string{
		"invalid json",
		`{"phase":"future"}`,
		`{"phase":"sessions","cursor":42}`,
	} {
		db := ocTestDatabase(t, ocTestV2(t))
		conn := ocTestOpen(t, db)
		ocTestExec(t, conn, ocTestV1(t))
		ocTestExec(t, conn, "CREATE TABLE kv(key TEXT PRIMARY KEY,value TEXT NOT NULL)")
		ocTestExec(t, conn, "INSERT INTO kv VALUES('migration.v1-v2',?1)", value)
		found := ocTestMustStore(t, OpenCodeDefault(), db)
		if !found.HadError {
			t.Fatalf("%s: the scan must be partial", value)
		}
		if len(found.Keys) != 1 {
			t.Fatalf("%s: got %v", value, found.Keys)
		}
		if found.Keys[0].Key != ocMakeKey(db, ocTestSID) {
			t.Fatalf("%s: got %q", value, found.Keys[0].Key)
		}
		if _, err := OpenCodeDefault().ParseKey(ocMakeKey(db, "ses_v1")); err == nil {
			t.Fatalf("%s: the v1 row must not parse", value)
		}
	}
}

// Tests of src/adapters/opencode/v1.rs.

func TestParsesASQLiteSession(t *testing.T) {
	// Build a minimal opencode.db (session/message/part) and read one session
	// back out of it through the SQLite path.
	db := filepath.Join(t.TempDir(), fmt.Sprintf("sw-oc-%d.db", os.Getpid()))
	conn := ocTestOpen(t, db)
	ocTestExec(t, conn,
		`CREATE TABLE session(id TEXT PRIMARY KEY, parent_id TEXT, project_id TEXT,
             directory TEXT, title TEXT, time_created INTEGER, time_updated INTEGER);
         CREATE TABLE message(id TEXT PRIMARY KEY, session_id TEXT, time_created INTEGER, data TEXT);
         CREATE TABLE part(id TEXT PRIMARY KEY, message_id TEXT, session_id TEXT, time_created INTEGER, data TEXT);`)
	ocTestExec(t, conn, "INSERT INTO session VALUES ('ses1', NULL, 'p1', '/home/dev/app', 'Add retry', 1718630400000, 1718630500000)")
	ocTestExec(t, conn, `INSERT INTO message VALUES ('m1','ses1',1718630400000,'{"role":"user"}')`)
	ocTestExec(t, conn, `INSERT INTO message VALUES ('m2','ses1',1718630450000,'{"role":"assistant"}')`)
	ocTestExec(t, conn, `INSERT INTO part VALUES ('pa','m1','ses1',1718630400000,'{"type":"text","text":"add retry to the client"}')`)
	ocTestExec(t, conn, `INSERT INTO part VALUES ('pb','m2','ses1',1718630450000,'{"type":"text","text":"I will add it."}')`)
	ocTestExec(t, conn, `INSERT INTO part VALUES ('pc','m2','ses1',1718630451000,'{"type":"tool","tool":"edit","state":{"input":{"filePath":"src/client.ts"}}}')`)

	key := ocMakeKey(db, "ses1")
	s := ocTestMustParseKey(t, OpenCodeDefault(), key)

	if s.Tool != "opencode" {
		t.Fatalf("got %q", s.Tool)
	}
	if s.Project != "/home/dev/app" {
		t.Fatalf("got %q", s.Project)
	}
	if s.Title != "Add retry" {
		t.Fatalf("got %q", s.Title)
	}
	if s.Subagent {
		t.Fatal("a session without a parent is not a subagent")
	}
	if got, want := ocTestRoles(s), []string{"user", "assistant", "tool"}; !slices.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	if want := []string{"src/client.ts"}; !slices.Equal(s.OperationalEditedPaths, want) {
		t.Fatalf("got %v", s.OperationalEditedPaths)
	}
	if s.Started == nil || !s.Started.Equal(ocTestMillis(1718630400000)) {
		t.Fatalf("got %v", s.Started)
	}
	if s.Ended == nil || !s.Ended.Equal(ocTestMillis(1718630500000)) {
		t.Fatalf("got %v", s.Ended)
	}
}

// An edit that ended in error changed nothing: OpenCode records the user
// rejecting the permission and a failed match ("oldString not found") as
// `status: "error"`. A call still running has no outcome yet and keeps its
// file, as a finished one does.
func TestAnEditThatEndedInErrorEditedNothing(t *testing.T) {
	part := func(path string, state map[string]any) any {
		state["input"] = map[string]any{"filePath": path}
		return museValue(t, map[string]any{"type": "tool", "tool": "edit", "callID": path, "state": state})
	}
	parts := []any{
		part("done.ts", map[string]any{"status": "completed", "output": "ok"}),
		part("running.ts", map[string]any{"status": "running"}),
		part("rejected.ts", map[string]any{"status": "error", "error": "The user rejected permission to use this specific tool call."}),
		part("nomatch.ts", map[string]any{"status": "error", "error": "oldString not found in content"}),
		part("unstated.ts", map[string]any{"error": "failed"}),
		part("bare.ts", map[string]any{"status": "error"}),
	}
	var messages []Message
	var touched []string
	for _, p := range parts {
		ocEmitToolPart(p, nil, &messages, &touched)
	}
	if want := []string{"done.ts", "running.ts"}; !slices.Equal(touched, want) {
		t.Fatalf("got %v, want %v", touched, want)
	}
}
