// Port of mj-store/src/database/schema.rs (its #[cfg(test)] items).

package sqliteimport

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// minimumCompatibleVersion is the expected compatibility floor shared by
// migration regressions. Compatible migrations advance the revision without
// changing this contract.
const minimumCompatibleVersion int64 = historyStoreRevision

func restorePre153TranscriptLayout(t testing.TB, connection *Connection) {
	t.Helper()
	schemaTestExecWhenColumn(t, connection, "materialized_transcript_items", "detail_offset", `DROP INDEX materialized_transcript_update_ordinal;
         DROP INDEX materialized_transcript_unsettled;
         ALTER TABLE materialized_transcript_items DROP COLUMN detail_offset;
         ALTER TABLE materialized_transcript_items DROP COLUMN detail_len;
         ALTER TABLE materialized_transcript_items DROP COLUMN item_kind;
         ALTER TABLE materialized_transcript_items DROP COLUMN settled;
         ALTER TABLE materialized_transcript_items DROP COLUMN update_ordinal;`)
}

func advanceTestSchema(t testing.TB, path string, revision int64, minimumCompatible int64) {
	t.Helper()
	connection := schemaTestOpen(t, path)
	defer connection.Close()
	transaction, err := connection.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer transaction.Rollback()
	schemaTestExec(t, transaction, "UPDATE schema_compatibility SET minimum_compatible_version = ?1", minimumCompatible)
	schemaTestExec(t, transaction, "INSERT INTO schema_migrations(version, applied_at) VALUES (?1, 'test')", revision)
	schemaTestExec(t, transaction, fmt.Sprintf("PRAGMA user_version = %d", revision))
	if err := transaction.Commit(); err != nil {
		t.Fatal(err)
	}
}

// dropEnvironmentSchema rewinds environment ownership and removes indexes on
// the columns it added.
func dropEnvironmentSchema(t testing.TB, connection *Connection) {
	t.Helper()
	// These historical fixtures also predate removal of the size columns.
	if err := ensureSessionContainerOverrideColumns(connection); err != nil {
		t.Fatal(err)
	}
	schemaTestExec(t, connection, `DROP INDEX IF EXISTS session_moves_source_environment;
             DROP INDEX IF EXISTS retained_move_sources_environment;`)
	for _, column := range [][2]string{
		{"session_moves", "source_environment_id"},
		{"retained_move_sources", "environment_id"},
	} {
		table, column := column[0], column[1]
		schemaTestExecWhenColumn(t, connection, table, column, fmt.Sprintf("ALTER TABLE %s DROP COLUMN %s;", table, column))
	}
	schemaTestExec(t, connection, `DROP TRIGGER IF EXISTS environment_report_registered;
        DROP TRIGGER IF EXISTS environment_report_updated;
        DROP TRIGGER IF EXISTS reclaimed_environment_owner_deleted;
        DROP TRIGGER IF EXISTS reclaimed_environment_binding_deleted;
        DROP TABLE IF EXISTS environment_reports;
        DROP TABLE IF EXISTS environment_bindings;
        DROP TABLE IF EXISTS environment_workers;
        DROP TABLE IF EXISTS environments;`)
}

func dropSessionRowTriggers(t testing.TB, connection *Connection) {
	t.Helper()
	dropEnvironmentSchema(t, connection)
	if _, err := connection.Exec(`DROP TRIGGER IF EXISTS subagent_accounting_kind_insert;
             DROP TRIGGER IF EXISTS subagent_accounting_kind_update;
             DROP TRIGGER IF EXISTS session_rows_deleted;
             DROP TRIGGER IF EXISTS session_rows_destroyed;
             DROP TRIGGER IF EXISTS mailbox_outbox_live_target;
             DROP TRIGGER IF EXISTS github_watch_items_live_creator;
             DROP TRIGGER IF EXISTS github_watch_classifications_live_session;
             DROP TRIGGER IF EXISTS github_watch_classification_failures_live_session;`); err != nil {
		t.Fatal(err)
	}
}

// restoreGithubV166Schema rewinds revision 167 in a current-schema
// database: creator and lifecycle columns on the watch, and the
// classification tables in place of subscriptions, tool cursors and
// self-actions.
func restoreGithubV166Schema(t testing.TB, connection *Connection) {
	t.Helper()
	restorePre188GithubQuery(t, connection)
	var exists bool
	if err := connection.QueryRow("SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='github_watch_subscriptions')").Scan(&exists); err != nil {
		t.Fatal(err)
	}
	if !exists {
		return
	}
	if _, err := connection.Exec(`DROP TRIGGER IF EXISTS session_rows_deleted;
        DROP TRIGGER IF EXISTS session_rows_destroyed;
        DROP TRIGGER IF EXISTS github_watch_subscriptions_live_session;
        DROP TRIGGER IF EXISTS github_watch_self_actions_live_session;
        ALTER TABLE github_watch_items ADD COLUMN creator_session_id TEXT;
        ALTER TABLE github_watch_items ADD COLUMN lifecycle_event_key TEXT;
        ALTER TABLE github_watch_items ADD COLUMN lifecycle_event_json TEXT;
        ALTER TABLE github_watch_items ADD COLUMN lifecycle_at TEXT;
        UPDATE github_watch_items SET creator_session_id=(SELECT session_id FROM github_watch_subscriptions s WHERE s.owner=github_watch_items.owner AND s.repo=github_watch_items.repo AND s.number=github_watch_items.number AND s.role='creator' LIMIT 1);
        DROP TABLE github_watch_subscriptions;
        DROP TABLE github_watch_self_actions;
        DROP TABLE github_watch_tool_cursors;
        CREATE TABLE github_watch_classifications(owner TEXT NOT NULL,repo TEXT NOT NULL,number INTEGER NOT NULL,session_id TEXT NOT NULL,kind TEXT NOT NULL,title TEXT NOT NULL,url TEXT NOT NULL,created_at TEXT NOT NULL,interested INTEGER NOT NULL,created INTEGER NOT NULL,PRIMARY KEY(owner,repo,number,session_id)) STRICT;
        CREATE TABLE github_watch_classification_failures(owner TEXT NOT NULL,repo TEXT NOT NULL,number INTEGER NOT NULL,session_id TEXT NOT NULL,attempts INTEGER NOT NULL,last_attempt_at_ms INTEGER NOT NULL,next_attempt_at_ms INTEGER NOT NULL,PRIMARY KEY(owner,repo,number,session_id)) STRICT;`); err != nil {
		t.Fatal(err)
	}
}

func restoreGithubV84Schema(t testing.TB, connection *Connection) {
	t.Helper()
	restoreGithubV166Schema(t, connection)
	dropSessionRowTriggers(t, connection)
	schemaTestExecWhenColumn(t, connection, "github_watch_items", "timeline_at", `DROP TRIGGER IF EXISTS github_watch_subscriptions_live_session;
             DROP TRIGGER IF EXISTS github_watch_self_actions_live_session;
             DROP TABLE IF EXISTS github_watch_subscriptions;
             DROP TABLE IF EXISTS github_watch_self_actions;
             DROP TABLE IF EXISTS github_watch_tool_cursors;
             CREATE TABLE IF NOT EXISTS github_watch_classifications(owner TEXT NOT NULL,repo TEXT NOT NULL,number INTEGER NOT NULL,session_id TEXT NOT NULL,kind TEXT NOT NULL,title TEXT NOT NULL,url TEXT NOT NULL,created_at TEXT NOT NULL,interested INTEGER NOT NULL,created INTEGER NOT NULL,PRIMARY KEY(owner,repo,number,session_id)) STRICT;
             DROP TABLE IF EXISTS github_watch_classification_failures;
             DROP TABLE IF EXISTS github_seen_items;
             ALTER TABLE github_watch_cursors RENAME TO github_watch_cursors_new;
             CREATE TABLE github_watch_cursors (owner TEXT NOT NULL, repo TEXT NOT NULL,
                items_watermark_at TEXT, items_watermark_id INTEGER, items_etag TEXT, comments_cursor TEXT,
                PRIMARY KEY(owner, repo)) STRICT;
             INSERT INTO github_watch_cursors(owner, repo) SELECT owner, repo FROM github_watch_cursors_new;
             DROP TABLE github_watch_cursors_new;
             ALTER TABLE github_watch_items DROP COLUMN timeline_at;
             ALTER TABLE github_watch_items DROP COLUMN timeline_id;
             ALTER TABLE github_watch_items DROP COLUMN review_comments_at;
             ALTER TABLE github_watch_items DROP COLUMN review_comments_id;
             ALTER TABLE github_watch_items DROP COLUMN processed_at;
             ALTER TABLE github_watch_items ADD COLUMN pull_request_etag TEXT;
             ALTER TABLE github_watch_items ADD COLUMN pull_request_state TEXT;`)
}

// schemaTestExecWhenColumn runs batch on connection when table has column,
// the shape of the rewind helpers below.
func schemaTestExecWhenColumn(t testing.TB, connection *Connection, table string, column string, batch string) {
	t.Helper()
	has, err := tableHasColumn(connection, table, column)
	if err != nil {
		t.Fatal(err)
	}
	if !has {
		return
	}
	if _, err := connection.Exec(batch); err != nil {
		t.Fatal(err)
	}
}

// restorePre145ReviewColumns rewinds revision 145 in a current-schema
// database: the single `active` and `active_group` columns and a single
// `push_findings` object return, and `open_reviews` goes, so a historical
// fixture has the shape older builds wrote. Does nothing to a store that
// already has that shape.
func restorePre145ReviewColumns(t testing.TB, connection *Connection) {
	t.Helper()
	schemaTestExecWhenColumn(t, connection, "turn_review_state", "open_reviews", `ALTER TABLE turn_review_state ADD COLUMN active TEXT;
             ALTER TABLE turn_review_state ADD COLUMN active_group TEXT;
             UPDATE turn_review_state SET
                 active = json_extract(open_reviews, '$[0].active'),
                 active_group = json_extract(open_reviews, '$[0].group');
             UPDATE turn_review_state SET push_findings = json_extract(push_findings, '$[0]')
                 WHERE push_findings IS NOT NULL;
             ALTER TABLE turn_review_state DROP COLUMN open_reviews;`)
}

// restorePre194SessionNoticeWords rewinds revision 194: the words column of
// the queued session notices. Does nothing to a store that already has that
// shape.
func restorePre194SessionNoticeWords(t testing.TB, connection *Connection) {
	t.Helper()
	schemaTestExecWhenColumn(t, connection, "session_notices", "words", "ALTER TABLE session_notices DROP COLUMN words")
}

// restoreBeforeFinishedPin rewinds the finished-pin revision: the pin
// identity column of the mailbox restore. Does nothing to a store that
// already has that shape.
func restoreBeforeFinishedPin(t testing.TB, connection *Connection) {
	t.Helper()
	restorePre194SessionNoticeWords(t, connection)
	schemaTestExecWhenColumn(t, connection, "mailbox_delivery_state", "pin_id", "ALTER TABLE mailbox_delivery_state DROP COLUMN pin_id")
}

// restorePre192AgentTextWatermark rewinds revision 192: the agent text
// watermark column. Does nothing to a store that already has that shape.
func restorePre192AgentTextWatermark(t testing.TB, connection *Connection) {
	t.Helper()
	restorePre194SessionNoticeWords(t, connection)
	restoreBeforeFinishedPin(t, connection)
	if schemaTestExists(t, connection, "SELECT 1 FROM pragma_table_info('materialized_sessions') WHERE name='last_agent_text_at_ms'") {
		schemaTestExec(t, connection, "ALTER TABLE materialized_sessions DROP COLUMN last_agent_text_at_ms;")
	}
}

// restorePre191SubagentReportMarks rewinds revision 191: the report counters
// and every trigger that moves them. Does nothing to a store that already has
// that shape.
func restorePre191SubagentReportMarks(t testing.TB, connection *Connection) {
	t.Helper()
	for _, name := range subagentReportMarkTriggerNames() {
		schemaTestExec(t, connection, "DROP TRIGGER IF EXISTS "+name+";")
	}
	schemaTestExec(t, connection, "DROP INDEX IF EXISTS subagent_report_marks_unchecked; DROP TABLE IF EXISTS subagent_report_marks;")
}

func restorePre190ReviewCheckinCards(t testing.TB, connection *Connection) {
	t.Helper()
	if !schemaTestExists(t, connection, "SELECT 1 FROM pragma_table_info('decision_cards') WHERE name='kind'") {
		return
	}
	schemaTestExec(t, connection, `DROP INDEX IF EXISTS idx_decision_cards_open_review_gate;
 ALTER TABLE decision_cards DROP COLUMN kind;
 ALTER TABLE decision_cards DROP COLUMN review_root;
 ALTER TABLE decision_cards DROP COLUMN review_round;`)
}

func restorePre189DecisionCards(t testing.TB, connection *Connection) {
	t.Helper()
	restorePre192AgentTextWatermark(t, connection)
	if !schemaTestExists(t, connection, "SELECT 1 FROM sqlite_schema WHERE type='table' AND name='decision_cards'") {
		return
	}
	schemaTestExec(t, connection, `DROP TRIGGER IF EXISTS session_rows_deleted; DROP TRIGGER IF EXISTS session_rows_destroyed;
 DROP TABLE decision_card_appends; DROP TABLE decision_cards; DROP TABLE IF EXISTS decision_card_sequence;`)
	schemaTestExec(t, connection, "CREATE TRIGGER session_rows_deleted AFTER DELETE ON sessions BEGIN "+goneSessionRowsV188SQL("OLD")+" END;"+"CREATE TRIGGER session_rows_destroyed AFTER UPDATE OF state ON sessions WHEN NEW.state = 'destroyed-with-data-loss' BEGIN "+goneSessionRowsV188SQL("NEW")+" END;")
}

// restorePre188GithubQuery rewinds revision 188 in a current-schema database:
// the query subscription table and the widened session triggers. Does nothing
// to a store that already has that shape.
func restorePre188GithubQuery(t testing.TB, connection *Connection) {
	t.Helper()
	restorePre189DecisionCards(t, connection)
	if !schemaTestExists(t, connection, "SELECT 1 FROM sqlite_schema WHERE type='table' AND name='github_query_subscriptions'") {
		return
	}
	schemaTestExec(t, connection, `DROP TRIGGER IF EXISTS session_rows_deleted;
             DROP TRIGGER IF EXISTS session_rows_destroyed;
             DROP TABLE github_query_subscriptions;
             DROP TABLE IF EXISTS github_query_cancellations;
             DROP TABLE IF EXISTS github_query_requests;`)
	if schemaTestExists(t, connection, "SELECT 1 FROM sqlite_schema WHERE type='table' AND name='github_watch_subscriptions'") {
		schemaTestExec(t, connection, "CREATE TRIGGER session_rows_deleted AFTER DELETE ON sessions BEGIN "+goneSessionRowsV167SQL("OLD")+" END;"+
			" CREATE TRIGGER session_rows_destroyed AFTER UPDATE OF state ON sessions WHEN NEW.state = 'destroyed-with-data-loss' BEGIN "+goneSessionRowsV167SQL("NEW")+" END;")
	}
}

func restorePre186CloseKind(t testing.TB, connection *Connection) {
	t.Helper()
	restorePre188GithubQuery(t, connection)
	has, err := tableHasColumn(connection, "sessions", "close_kind")
	schemaTestMust(t, err)
	if has {
		schemaTestExec(t, connection, "ALTER TABLE sessions DROP COLUMN close_kind;")
	}
}

// restorePre185MaterializedSessions rewinds the revision 185 and 186 columns
// for historical fixtures. Does nothing to a store that already has that
// shape.
func restorePre185MaterializedSessions(t testing.TB, connection *Connection) {
	t.Helper()
	restorePre186CloseKind(t, connection)
	schemaTestExecWhenColumn(t, connection, "materialized_sessions", "last_command_result_json", `DROP TRIGGER IF EXISTS temp.mj_observe_materialized_sessions_UPDATE;
             ALTER TABLE materialized_sessions DROP COLUMN last_command_result_json;`)
}

// restorePre101SubagentPreference rewinds the preference table in a
// current-schema database so an ad-hoc historical fixture has the singleton
// shape that existed before revision 101.
func restorePre101SubagentPreference(t testing.TB, connection *Connection) {
	t.Helper()
	schemaTestExecWhenColumn(t, connection, "subagent_preference", "profile_id", `ALTER TABLE subagent_preference RENAME TO subagent_preference_profiled;
             CREATE TABLE subagent_preference (singleton INTEGER PRIMARY KEY CHECK(singleton = 1), policy TEXT NOT NULL CHECK(json_valid(policy)));
             INSERT INTO subagent_preference(singleton, policy)
                 SELECT 1, policy FROM subagent_preference_profiled WHERE profile_id='';
             DROP TABLE subagent_preference_profiled;`)
}

// restoreReviewStateSchema: historical fixtures must remove review columns
// introduced afterward.
func restoreReviewStateSchema(t testing.TB, connection *Connection, version int64) {
	t.Helper()
	if version < 145 {
		restorePre145ReviewColumns(t, connection)
	}
	// Rewinding the ledger must also restore the constraint removed by 126,
	// otherwise historical harness-admission migrations see a modern table.
	if version < 126 {
		schemaTestExec(t, connection, `PRAGMA writable_schema=ON;
            UPDATE sqlite_schema SET sql=replace(sql, 'harness_kind TEXT NOT NULL',
                'harness_kind TEXT NOT NULL CHECK(harness_kind IN (''codex'',''claude'',''kimi'',''grok'',''deepseek'',''muse'',''opencode'',''mimo'',''dsh''))')
            WHERE name IN ('sessions','hidden_native_sessions') AND sql NOT LIKE '%CHECK(harness_kind IN (%';
            PRAGMA writable_schema=RESET;`)
	}

	if version < 122 {
		dropEnvironmentSchema(t, connection)
	}
	if version < 121 {
		dropSessionRowTriggers(t, connection)
	}
	if version < 119 {
		schemaTestExecWhenColumn(t, connection, "sessions", "no_github_credentials",
			"ALTER TABLE sessions DROP COLUMN no_github_credentials;")
	}
	restorePre116PromptHistory(t, connection, version)
	if version < 114 {
		schemaTestExecWhenColumn(t, connection, "turn_review_state", "declined_findings",
			"ALTER TABLE turn_review_state DROP COLUMN declined_findings;")
	}
	if version < 109 {
		for _, column := range []string{"pending_followup", "forward_attempts"} {
			schemaTestExecWhenColumn(t, connection, "turn_review_state", column,
				fmt.Sprintf("ALTER TABLE turn_review_state DROP COLUMN %s;", column))
		}
	}
	if version < 106 {
		schemaTestExecWhenColumn(t, connection, "turn_review_state", "active_group",
			"ALTER TABLE turn_review_state DROP COLUMN active_group;")
	}
	if version < 104 {
		schemaTestExecWhenColumn(t, connection, "turn_review_state", "push_findings",
			"ALTER TABLE turn_review_state DROP COLUMN push_findings;")
	}
}

// restorePre116PromptHistory: historical fixtures must remove revision 116's
// prompt-history triggers and index. Revision 77 recreates `prompt_history`,
// and SQLite refuses that rename while triggers on other tables still name
// the dropped table.
func restorePre116PromptHistory(t testing.TB, connection *Connection, version int64) {
	t.Helper()
	if version < 116 {
		schemaTestExec(t, connection, `DROP TRIGGER IF EXISTS prompt_history_top_level_only;
                 DROP TRIGGER IF EXISTS prompt_history_child_registered;
                 DROP TRIGGER IF EXISTS prompt_history_session_destroyed;
                 DROP TRIGGER IF EXISTS prompt_history_text_insert;
                 DROP TRIGGER IF EXISTS prompt_history_text_delete;
                 DROP TRIGGER IF EXISTS prompt_history_text_update;
                 DROP TABLE IF EXISTS prompt_history_text;
                 DROP INDEX IF EXISTS prompt_history_command;`)
		schemaTestExecWhenColumn(t, connection, "prompt_history", "command_id",
			"ALTER TABLE prompt_history DROP COLUMN command_id;")
	}
}

// --- helpers for the reader_tests port ---

// schemaTestOpen is rusqlite's Connection::open for a test.
func schemaTestOpen(t testing.TB, path string) *Connection {
	t.Helper()
	connection, err := OpenConnection(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = connection.Close() })
	return connection
}

// schemaTestWriter is open_writer(path).unwrap().
func schemaTestWriter(t testing.TB, path string) *Connection {
	t.Helper()
	connection, err := openWriter(path)
	if err != nil {
		t.Fatalf("open writer %s: %v", path, err)
	}
	t.Cleanup(func() { _ = connection.Close() })
	return connection
}

func schemaTestExec(t testing.TB, connection Queryer, query string, args ...any) {
	t.Helper()
	if _, err := connection.Exec(query, args...); err != nil {
		t.Fatalf("%v\n%s", err, query)
	}
}

// schemaTestRow scans the one row query returns into targets.
func schemaTestRow(t testing.TB, connection Queryer, query string, args []any, targets ...any) {
	t.Helper()
	if err := connection.QueryRow(query, args...).Scan(targets...); err != nil {
		t.Fatalf("%v\n%s", err, query)
	}
}

func schemaTestInt(t testing.TB, connection Queryer, query string, args ...any) int64 {
	t.Helper()
	var value int64
	schemaTestRow(t, connection, query, args, &value)
	return value
}

func schemaTestText(t testing.TB, connection Queryer, query string, args ...any) string {
	t.Helper()
	var value string
	schemaTestRow(t, connection, query, args, &value)
	return value
}

func schemaTestOptionalText(t testing.TB, connection Queryer, query string, args ...any) *string {
	t.Helper()
	var value sql.NullString
	schemaTestRow(t, connection, query, args, &value)
	if !value.Valid {
		return nil
	}
	return &value.String
}

func schemaTestBool(t testing.TB, connection Queryer, query string, args ...any) bool {
	t.Helper()
	var value bool
	schemaTestRow(t, connection, query, args, &value)
	return value
}

func schemaTestTexts(t testing.TB, connection Queryer, query string, args ...any) []string {
	t.Helper()
	rows, err := connection.Query(query, args...)
	if err != nil {
		t.Fatalf("%v\n%s", err, query)
	}
	values := []string{}
	for rows.Next() {
		var value string
		if err := rows.Scan(&value); err != nil {
			t.Fatal(err)
		}
		values = append(values, value)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		t.Fatal(err)
	}
	return values
}

func schemaTestExists(t testing.TB, connection Queryer, query string, args ...any) bool {
	t.Helper()
	exists, err := schemaRowExists(connection, query, args...)
	if err != nil {
		t.Fatalf("%v\n%s", err, query)
	}
	return exists
}

func schemaTestHasColumn(t testing.TB, connection Queryer, table string, column string) bool {
	t.Helper()
	has, err := tableHasColumn(connection, table, column)
	if err != nil {
		t.Fatal(err)
	}
	return has
}

func schemaTestState(t testing.TB, connection *Connection) schemaState {
	t.Helper()
	state, err := readSchemaState(connection)
	if err != nil {
		t.Fatal(err)
	}
	return state
}

// schemaTestFloor is a schema state's floor, or -1 when it has none.
func schemaTestFloor(state schemaState) int64 {
	if state.minimumCompatible == nil {
		return -1
	}
	return *state.minimumCompatible
}

// schemaTestExpectState fails unless state is (revision, Some(floor)), or
// (revision, None) for a negative floor.
func schemaTestExpectState(t testing.TB, state schemaState, revision int64, floor int64) {
	t.Helper()
	if state.revision != revision || schemaTestFloor(state) != floor {
		t.Fatalf("schema state (%d, %d), want (%d, %d)", state.revision, schemaTestFloor(state), revision, floor)
	}
}

// schemaTestRollbackIfOpen is `if !connection.is_autocommit() { ROLLBACK }`.
func schemaTestRollbackIfOpen(t testing.TB, connection *Connection) {
	t.Helper()
	if !isAutocommit(connection) {
		schemaTestExec(t, connection, "ROLLBACK")
	}
}

// schemaTestMismatch is `error.downcast_ref::<StoreSchemaMismatch>()`, and
// `error.chain().find_map(...)`: Go's errors.As walks the whole chain.
func schemaTestMismatch(t testing.TB, err error) core.StoreSchemaMismatch {
	t.Helper()
	var mismatch core.StoreSchemaMismatch
	if !errors.As(err, &mismatch) {
		t.Fatalf("expected a StoreSchemaMismatch, got %v", err)
	}
	return mismatch
}

// schemaTestIncompatible fails unless err is a mismatch whose reason is
// Incompatible { minimum_compatible: floor }.
func schemaTestIncompatible(t testing.TB, err error, floor int64) {
	t.Helper()
	if reason := schemaTestMismatch(t, err).Reason; reason != (core.StoreSchemaMismatchReasonIncompatible{MinimumCompatible: floor}) {
		t.Fatalf("mismatch reason %#v, want Incompatible{%d}", reason, floor)
	}
}

// schemaTestExpectFixtureBoundary expects the migration a fixture trigger
// stopped.
func schemaTestExpectFixtureBoundary(t testing.TB, err error) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), "fixture boundary") {
		t.Fatalf("migration error %v, want the fixture boundary", err)
	}
}

func schemaTestMustFail(t testing.TB, err error, what string) {
	t.Helper()
	if err == nil {
		t.Fatalf("%s: expected an error", what)
	}
}

func schemaTestMust(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func schemaTestJSON(t testing.TB, value any) string {
	t.Helper()
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded)
}

func TestTerminalDraftMigrationPreservesArchivesAndAdmitsTombstones(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "upgrade.sqlite3")
	connection := schemaTestOpen(t, path)
	schemaTestMust(t, createLegacyBaselineSchema(connection))
	schemaTestExec(t, connection, `CREATE TRIGGER stop_before_terminal_drafts BEFORE INSERT ON schema_migrations
                 WHEN NEW.version > 122 BEGIN SELECT RAISE(ABORT, 'fixture migration boundary'); END;`)
	schemaTestMustFail(t, migrateSchema(connection, nil), "the migration to the boundary")
	schemaTestRollbackIfOpen(t, connection)
	if version := schemaTestInt(t, connection, "PRAGMA user_version"); version != 122 {
		t.Fatalf("revision %d", version)
	}
	schemaTestExec(t, connection, `DROP TRIGGER stop_before_terminal_drafts;
                 INSERT INTO workspaces(workspace_id,name,name_key,created_at,last_opened_at)
                     VALUES ('workspace','Workspace','workspace','now','now');
                 INSERT INTO session_contexts(session_id,bundle_id,created_at,workspace_id)
                     VALUES ('session','project','now','workspace');
                 INSERT INTO detached_drafts(
                     draft_id,workspace_id,session_id,source,owner_pid,saved_at,text,recovered_at
                 ) VALUES ('archive','workspace','session','terminal',123,'then','old archive','recovered');`)

	schemaTestMust(t, migrateSchema(connection, nil))

	var text, recoveredAt string
	var ownerPID int64
	var revision sql.NullInt64
	schemaTestRow(t, connection, `SELECT text, owner_pid, recovered_at, revision FROM detached_drafts
                  WHERE draft_id='archive'`, nil, &text, &ownerPID, &recoveredAt, &revision)
	if text != "old archive" || ownerPID != 123 || recoveredAt != "recovered" || revision.Valid {
		t.Fatalf("archive (%q, %d, %q, %v)", text, ownerPID, recoveredAt, revision)
	}
	schemaTestExec(t, connection, `INSERT INTO detached_drafts(
                     draft_id,workspace_id,session_id,source,owner_pid,saved_at,text,revision
                 ) VALUES ('tombstone','workspace','session','terminal',123,'now','',1)`)
	if errors := schemaTestInt(t, connection, "SELECT count(*) FROM pragma_foreign_key_check"); errors != 0 {
		t.Fatalf("foreign key errors %d", errors)
	}
}

func TestRoleAssignmentMigration166Preserves165Compatibility(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "upgrade.sqlite3")
	schemaTestSaveSession(t, path, session("kept", "project"))
	stampSchemaVersion(t, path, 165)
	connection := schemaTestOpen(t, path)
	schemaTestExec(t, connection, "DROP TABLE role_assignment_state; DROP TABLE role_assignment_changes;")
	schemaTestExec(t, connection, "CREATE TRIGGER stop_before_167 BEFORE INSERT ON schema_migrations WHEN NEW.version=167 BEGIN SELECT RAISE(ABORT,'fixture boundary'); END;")
	schemaTestExpectFixtureBoundary(t, migrateSchema(connection, nil))
	schemaTestExec(t, connection, "DROP TRIGGER stop_before_167;")
	state := schemaTestState(t, connection)
	schemaTestExpectState(t, state, 166, 165)
	schemaTestMust(t, state.ensureSupportedBy(165))
	schemaTestMust(t, migrateSchema(connection, nil))
	state = schemaTestState(t, connection)
	schemaTestExpectState(t, state, schemaVersion, minimumCompatibleVersion)
	schemaTestMustFail(t, state.ensureSupportedBy(164), "a 164 build")
	schemaTestMust(t, state.ensureSupportedBy(schemaVersion))
	schemaTestExec(t, connection, "INSERT INTO role_assignment_state VALUES (1, '{}', 1)")
	if count := schemaTestInt(t, connection, "SELECT count(*) FROM sessions WHERE session_id='kept'"); count != 1 {
		t.Fatalf("count = %d", count)
	}
}

func TestReportTriggerRemovalAt165RaisesTheCompatibilityFloor(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "upgrade.sqlite3")
	schemaTestSaveSession(t, path, session("kept", "project"))
	stampSchemaVersion(t, path, 164)
	connection := schemaTestOpen(t, path)
	schemaTestExec(t, connection, "PRAGMA foreign_keys=ON")
	reportTriggers := func() int64 {
		t.Helper()
		var count int64
		schemaTestRow(t, connection, `SELECT count(*) FROM sqlite_schema
                      WHERE type='trigger' AND name IN
                            ('environment_report_registered','environment_report_updated')`, nil, &count)
		return count
	}
	if got := reportTriggers(); got != 2 {
		t.Fatalf("a 164 store mirrors report directories with triggers: %d", got)
	}
	schemaTestMust(t, migrateSchema(connection, nil))
	if got := reportTriggers(); got != 0 {
		t.Fatalf("the report-dir writer owns the environment ledger: %d triggers", got)
	}
	state := schemaTestState(t, connection)
	schemaTestExpectState(t, state, schemaVersion, minimumCompatibleVersion)
	schemaTestMustFail(t, state.ensureSupportedBy(164), "a 164 build")
	schemaTestMust(t, state.ensureSupportedBy(schemaVersion))
}

func TestHostBareMigrationPreservesLeasesAndRejectsInvalidRows(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "upgrade.sqlite3")
	connection := schemaTestOpen(t, path)
	schemaTestExec(t, connection, "PRAGMA foreign_keys=ON;")
	schemaTestMust(t, createLegacyBaselineSchema(connection))
	schemaTestExec(t, connection, "CREATE TRIGGER stop_before_163 BEFORE INSERT ON schema_migrations WHEN NEW.version=163 BEGIN SELECT RAISE(ABORT,'fixture boundary'); END;")
	schemaTestMustFail(t, migrateSchema(connection, nil), "the migration to the boundary")
	if state := schemaTestState(t, connection); state.revision != 162 {
		t.Fatalf("revision %d", state.revision)
	}
	foreignKeys := func() int64 {
		t.Helper()
		var enabled int64
		schemaTestRow(t, connection, "PRAGMA foreign_keys", nil, &enabled)
		return enabled
	}
	for _, table := range []string{"session_targets", "environment_workers"} {
		present, err := tableHasColumn(connection, table, "data_root")
		schemaTestMust(t, err)
		if present {
			t.Fatalf("%s already has data_root", table)
		}
		var definition string
		schemaTestRow(t, connection, "SELECT sql FROM sqlite_schema WHERE type='table' AND name=?1", []any{table}, &definition)
		if !strings.Contains(definition, "CHECK(kind IN") {
			t.Fatal(definition)
		}
	}
	if enabled := foreignKeys(); enabled != 1 {
		t.Fatalf("foreign_keys %d", enabled)
	}
	schemaTestExec(t, connection, `DROP TRIGGER stop_before_163;
            INSERT INTO session_contexts(session_id,bundle_id,created_at) VALUES ('old','project','now'),('new','project','now');
            INSERT INTO sessions(session_id,title,harness_kind,last_profile,target_template_id,state,updated_at) VALUES ('old','old','codex','codex','target','stopped','now'),('new','new','codex','codex','target','stopped','now');
            INSERT INTO session_targets(session_id,kind,workspace) VALUES ('old','local-bare',X'2F746D702F6F6C64');
            INSERT INTO environments(environment_id,owner_session_id,phase,placement_json) VALUES ('environment','old','active','{}');
            INSERT INTO environment_workers(lease_id,environment_id,worker_session_id,kind,workspace,target_template_id) VALUES ('lease','environment','old','local-bare',X'2F746D702F6F6C64','target');
            UPDATE environments SET target_lease_id='lease' WHERE environment_id='environment';`)
	schemaTestMust(t, migrateSchema(connection, nil))
	if floor := schemaTestFloor(schemaTestState(t, connection)); floor != minimumCompatibleVersion {
		t.Fatalf("floor %d", floor)
	}
	if enabled := foreignKeys(); enabled != 1 {
		t.Fatalf("foreign_keys %d", enabled)
	}
	violated, err := hasForeignKeyViolationForTables(connection, []string{"session_targets", "environment_workers", "environments"})
	schemaTestMust(t, err)
	if violated {
		t.Fatal("a foreign key is violated")
	}
	if lease := schemaTestOptionalText(t, connection, "SELECT target_lease_id FROM environments WHERE environment_id='environment'"); lease == nil || *lease != "lease" {
		t.Fatalf("lease %v", lease)
	}
	for _, index := range []string{"environment_worker_identity", "environment_workers_environment"} {
		var count int64
		schemaTestRow(t, connection, "SELECT count(*) FROM sqlite_schema WHERE type='index' AND name=?1", []any{index}, &count)
		if count != 1 {
			t.Fatalf("index %s: %d", index, count)
		}
	}
	names := func(query string, column int, width int) []string {
		t.Helper()
		rows, err := connection.Query(query)
		schemaTestMust(t, err)
		defer rows.Close()
		var names []string
		for rows.Next() {
			row, err := scanSQLRow(rows, width)
			schemaTestMust(t, err)
			name, err := sqlRowText(row, column)
			schemaTestMust(t, err)
			names = append(names, name)
		}
		schemaTestMust(t, rows.Err())
		return names
	}
	if columns := names("PRAGMA index_info(environment_workers_environment)", 2, 3); !slices.Equal(columns, []string{"environment_id", "worker_session_id", "lease_id"}) {
		t.Fatalf("%q", columns)
	}
	if columns := names("PRAGMA table_info(environment_workers)", 1, 6); len(columns) == 0 || columns[len(columns)-1] != "runtime_json" {
		t.Fatalf("%q", columns)
	}
	target := core.TargetLocatorSshHostBare{Host: "source", DataRoot: "/old"}
	tx, err := connection.Begin()
	schemaTestMust(t, err)
	invalid := core.TargetLocatorSshHostBare{Host: "source", DataRoot: "/"}
	if err := insertTarget(tx, "new", invalid, nil); err == nil {
		t.Fatal("a host-bare target rooted at / was stored")
	}
	schemaTestMust(t, insertTarget(tx, "new", target, nil))
	fields, err := storedTargetValues(target)
	schemaTestMust(t, err)
	if _, err := tx.Exec("INSERT INTO environment_workers(lease_id,environment_id,worker_session_id,target_template_id,kind,host,data_root) VALUES ('new-lease','environment','new','target',?1,?2,?3)",
		fields.Kind, fields.Host, blobColumn(fields.DataRoot)); err != nil {
		t.Fatal(err)
	}
	schemaTestMust(t, tx.Commit())
	newID := "new"
	read, err := readTargets(connection, &newID)
	schemaTestMust(t, err)
	if got, ok := read["new"].(core.TargetLocatorSshHostBare); !ok || got != target {
		t.Fatalf("read %#v", read["new"])
	}
	rows, err := connection.Query("SELECT kind,host,resource_id,address,workspace,worker_id,workspace_storage,borrowed_from,data_root FROM environment_workers WHERE lease_id='new-lease'")
	schemaTestMust(t, err)
	if !rows.Next() {
		t.Fatal("the new lease is missing")
	}
	row, err := scanSQLRow(rows, 9)
	schemaTestMust(t, err)
	schemaTestMust(t, rows.Close())
	loaded, err := decodeTarget(row, 0, "new")
	schemaTestMust(t, err)
	if got, ok := loaded.(core.TargetLocatorSshHostBare); !ok || got != target {
		t.Fatalf("loaded %#v", loaded)
	}
	for _, update := range []string{
		"UPDATE session_targets SET kind='unknown' WHERE session_id='new'",
		"UPDATE session_targets SET kind='ssh-host-bare',data_root=NULL WHERE session_id='new'",
		"UPDATE session_targets SET data_root=X'2f6f6c64',resource_id='unexpected' WHERE session_id='new'",
	} {
		schemaTestExec(t, connection, update)
		_, err := readTargets(connection, &newID)
		if err == nil || !strings.Contains(err.Error(), "new") {
			t.Fatalf("%s: %v", update, err)
		}
	}
}

func TestNitroTargetKindMigrationKeepsRowsAdmitsTheKindAndRaisesTheFloor(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "upgrade.sqlite3")
	connection := schemaTestOpen(t, path)
	schemaTestMust(t, createLegacyBaselineSchema(connection))
	schemaTestExec(t, connection, `CREATE TRIGGER stop_before_nitro BEFORE INSERT ON schema_migrations
                 WHEN NEW.version > 123 BEGIN SELECT RAISE(ABORT, 'fixture migration boundary'); END;`)
	schemaTestMustFail(t, migrateSchema(connection, nil), "the migration to the boundary")
	schemaTestRollbackIfOpen(t, connection)
	released := schemaTestState(t, connection)
	schemaTestExpectState(t, released, 123, 123)
	for _, id := range []string{"apple", "nitro", "no-host"} {
		schemaTestExec(t, connection, `INSERT INTO session_contexts(session_id,bundle_id,created_at) VALUES ('`+id+`','project','now');
                     INSERT INTO sessions(session_id,title,harness_kind,last_profile,target_template_id,state,updated_at)
                         VALUES ('`+id+`','`+id+`','codex','codex','target','stopped','now');`)
	}
	// The revision-123 table refuses the new kind, which is what keeps an
	// older daemon from storing a row it could not read back.
	insertNitro := `INSERT INTO session_targets(session_id, kind, host, resource_id)
                            VALUES ('nitro', 'ssh-nitro', 'ec2.example.test', 'mj-nitro')`
	if _, err := connection.Exec(insertNitro); err == nil {
		t.Fatal("the revision-123 table admitted ssh-nitro")
	}
	schemaTestExec(t, connection, `DROP TRIGGER stop_before_nitro;
                 INSERT INTO session_targets(session_id, kind, host, resource_id, borrowed_from)
                     VALUES ('apple', 'ssh-apple-container', 'mac.example.test', 'mj-apple', 'parent');
                 INSERT INTO environments(environment_id, owner_session_id, phase, placement_json)
                     VALUES ('environment', 'apple', 'active', '{}');
                 INSERT INTO environment_workers(lease_id, environment_id, worker_session_id, kind, host, resource_id, target_template_id)
                     VALUES ('lease', 'environment', 'apple', 'ssh-apple-container', 'mac.example.test', 'mj-apple', 'target');
                 UPDATE environments SET target_lease_id = 'lease' WHERE environment_id = 'environment';`)

	schemaTestMust(t, migrateSchema(connection, nil))

	var kind, host, resource string
	var borrowed sql.NullString
	schemaTestRow(t, connection, `SELECT kind, host, resource_id, borrowed_from FROM session_targets
                  WHERE session_id='apple'`, nil, &kind, &host, &resource, &borrowed)
	if kind != "ssh-apple-container" || host != "mac.example.test" || resource != "mj-apple" ||
		!borrowed.Valid || borrowed.String != "parent" {
		t.Fatalf("kept target (%q, %q, %q, %v)", kind, host, resource, borrowed)
	}
	schemaTestExec(t, connection, insertNitro)
	// The physical ownership ledger admits the kind too, and rebuilding
	// its table did not clear the lease that points at it (the foreign
	// key is `ON DELETE SET NULL`).
	if lease := schemaTestOptionalText(t, connection, `SELECT target_lease_id FROM environments WHERE environment_id = 'environment'`); lease == nil || *lease != "lease" {
		t.Fatalf("lease %v", lease)
	}
	schemaTestExec(t, connection, `INSERT INTO environment_workers(lease_id, environment_id, worker_session_id, kind, host, resource_id, target_template_id)
                 VALUES ('nitro-lease', 'environment', 'nitro', 'ssh-nitro', 'ec2.example.test', 'mj-nitro', 'target')`)
	// Revision 163 moves kind-shape validation into the Rust reader.
	schemaTestExec(t, connection, `INSERT INTO session_targets(session_id, kind, resource_id) VALUES ('no-host', 'ssh-nitro', 'mj-nitro')`)
	noHost := "no-host"
	if _, err := readTargets(connection, &noHost); err == nil {
		t.Fatal("a sandbox without a host was read back")
	}
	state := schemaTestState(t, connection)
	schemaTestExpectState(t, state, schemaVersion, minimumCompatibleVersion)
	schemaTestMustFail(t, state.ensureSupportedBy(123), "a revision-123 build")
}

// schemaTestTables is every table's name and stored SQL, by name.
func schemaTestTables(t testing.TB, database Queryer) [][2]string {
	t.Helper()
	rows, err := database.Query(`SELECT name, sql FROM sqlite_schema WHERE type='table' ORDER BY name`)
	schemaTestMust(t, err)
	tables := [][2]string{}
	for rows.Next() {
		var name, sql string
		schemaTestMust(t, rows.Scan(&name, &sql))
		tables = append(tables, [2]string{name, sql})
	}
	schemaTestMust(t, errors.Join(rows.Err(), rows.Close()))
	return tables
}

func TestRemovedPlanReviewTablesRaiseTheFloorAndPreserveTurnReviews(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "upgrade.sqlite3")
	connection := schemaTestOpen(t, path)
	schemaTestMust(t, createLegacyBaselineSchema(connection))
	schemaTestExec(t, connection, `CREATE TRIGGER stop_before_removal BEFORE INSERT ON schema_migrations
             WHEN NEW.version > 94 BEGIN SELECT RAISE(ABORT, 'fixture migration boundary'); END;`)
	schemaTestMustFail(t, migrateSchema(connection, nil), "the migration to the boundary")
	schemaTestRollbackIfOpen(t, connection)
	released := schemaTestState(t, connection)
	schemaTestExpectState(t, released, 94, 92)
	schemaTestExec(t, connection, `DROP TRIGGER stop_before_removal;
             INSERT INTO session_contexts(session_id,bundle_id,created_at) VALUES ('kept','project','now');
             INSERT INTO sessions(session_id,title,harness_kind,last_profile,target_template_id,state,updated_at)
                 VALUES ('kept','Keep my work','codex','codex','local','error','now');
             INSERT INTO turn_review_state(session_id,baselines,reviewed_through_ordinal)
                 VALUES ('kept','{"/repo":"tree"}',42);`)
	schemaTestMust(t, migrateSchema(connection, nil))
	state := schemaTestState(t, connection)
	schemaTestMustFail(t, state.ensureSupportedBy(minimumCompatibleVersion-1), "the previous floor")
	schemaTestExpectState(t, state, schemaVersion, minimumCompatibleVersion)
	revisions := []int64{}
	for _, text := range schemaTestTexts(t, connection, `SELECT version FROM schema_migrations WHERE version >= 93 ORDER BY version`) {
		revision, err := strconv.ParseInt(text, 10, 64)
		schemaTestMust(t, err)
		revisions = append(revisions, revision)
	}
	expected := []int64{}
	for revision := int64(93); revision <= schemaVersion; revision++ {
		expected = append(expected, revision)
	}
	if !slices.Equal(revisions, expected) {
		t.Fatalf("revisions %v", revisions)
	}
	fresh := schemaTestOpen(t, ":memory:")
	schemaTestMust(t, migrateSchema(fresh, nil))
	if upgraded, created := schemaTestTables(t, connection), schemaTestTables(t, fresh); !reflect.DeepEqual(upgraded, created) {
		t.Fatalf("upgraded schema differs from a fresh one:\n%v\n%v", upgraded, created)
	}
	schemaTestMustFail(t, state.ensureSupportedBy(94), "a revision-94 build")
	schemaTestMustFail(t, state.ensureSupportedBy(92), "a revision-92 build")
	// Both legacy tables have been removed, while the independent turn-review state remains.
	for _, name := range schemaTestTexts(t, connection, "SELECT name FROM sqlite_schema WHERE type='table'") {
		if strings.HasPrefix(name, "second_") {
			t.Fatalf("legacy table %s remains", name)
		}
	}
	var baselines string
	var reviewedThrough int64
	schemaTestRow(t, connection, `SELECT baselines,reviewed_through_ordinal FROM turn_review_state WHERE session_id='kept'`, nil, &baselines, &reviewedThrough)
	if baselines != `{"/repo":"tree"}` || reviewedThrough != 42 {
		t.Fatalf("retained (%q, %d)", baselines, reviewedThrough)
	}
}

func TestRestartIntentSchemaMatchesForFreshAndUpgradedStores(t *testing.T) {
	directory := t.TempDir()
	fresh := schemaTestOpen(t, filepath.Join(directory, "fresh.sqlite3"))
	schemaTestMust(t, migrateSchema(fresh, nil))

	upgraded := schemaTestOpen(t, filepath.Join(directory, "upgraded.sqlite3"))
	schemaTestMust(t, createLegacyBaselineSchema(upgraded))
	schemaTestExec(t, upgraded, `CREATE TRIGGER stop_before_restart_migration BEFORE INSERT ON schema_migrations
                 WHEN NEW.version > 82
                 BEGIN SELECT RAISE(ABORT, 'fixture migration boundary'); END;`)
	schemaTestMustFail(t, migrateSchema(upgraded, nil), "the migration to the boundary")
	schemaTestRollbackIfOpen(t, upgraded)
	schemaTestExec(t, upgraded, `INSERT INTO session_contexts(session_id,bundle_id,created_at) VALUES ('kept','project','now');
             INSERT INTO sessions(session_id,title,harness_kind,last_profile,target_template_id,state,updated_at)
                 VALUES ('kept','Keep my work','codex','codex','podman','closing','now');
             INSERT INTO session_restart_intents(session_id,operation_id,phase,updated_at,checkpoint_sha256,checkpoint_started)
                 VALUES ('kept','restart-kept','stopping','now','sealed-sha',1);`)
	schemaTestMustFail(t, migrateSchema(upgraded, nil), "the migration to the boundary")
	schemaTestRollbackIfOpen(t, upgraded)
	var operation, sha string
	schemaTestRow(t, upgraded, `SELECT operation_id,checkpoint_sha256 FROM session_restart_intents WHERE session_id='kept'`, nil, &operation, &sha)
	if operation != "restart-kept" || sha != "sealed-sha" {
		t.Fatalf("retained (%q, %q)", operation, sha)
	}
	schemaTestExec(t, upgraded, "DROP TRIGGER stop_before_restart_migration")
	if revision := schemaTestState(t, upgraded).revision; revision != 82 {
		t.Fatalf("revision %d", revision)
	}
	schemaTestMust(t, migrateSchema(upgraded, nil))

	upgradedSchema := schemaTestState(t, upgraded)
	if schemaTestFloor(upgradedSchema) != minimumCompatibleVersion {
		t.Fatalf("floor %d", schemaTestFloor(upgradedSchema))
	}
	schemaTestMustFail(t, upgradedSchema.ensureSupportedBy(82), "a revision-82 build")
	schemaTestExec(t, upgraded, `UPDATE session_restart_intents SET phase='recreating_container' WHERE session_id='kept'`)
	var started bool
	schemaTestRow(t, upgraded, `SELECT operation_id,checkpoint_sha256,checkpoint_started FROM session_restart_intents WHERE session_id='kept'`, nil, &operation, &sha, &started)
	if operation != "restart-kept" || sha != "sealed-sha" || !started {
		t.Fatalf("retained (%q, %q, %v)", operation, sha, started)
	}

	tableSQL := func(connection *Connection) string {
		return schemaTestText(t, connection, `SELECT sql FROM sqlite_schema WHERE type='table' AND name='session_restart_intents'`)
	}
	if tableSQL(fresh) != tableSQL(upgraded) {
		t.Fatalf("restart intent tables differ:\n%s\n%s", tableSQL(fresh), tableSQL(upgraded))
	}
	if revision := schemaTestState(t, fresh).revision; revision != schemaVersion {
		t.Fatalf("fresh revision %d", revision)
	}
	if revision := schemaTestState(t, upgraded).revision; revision != schemaVersion {
		t.Fatalf("upgraded revision %d", revision)
	}
}

// Hard-won: 0d648876: web New saved generated placeholders as manual overrides.
func TestDefaultTitleOverrideRepairRunsOnceAndPreservesManualNames(t *testing.T) {
	connection := schemaTestOpen(t, ":memory:")
	schemaTestMust(t, createLegacyBaselineSchema(connection))
	schemaTestExec(t, connection, `CREATE TRIGGER stop_repair BEFORE INSERT ON schema_migrations WHEN NEW.version=112 BEGIN SELECT RAISE(ABORT,'fixture boundary'); END;`)
	schemaTestMustFail(t, migrateSchema(connection, nil), "the migration to the boundary")
	schemaTestRollbackIfOpen(t, connection)
	schemaTestExec(t, connection, "DROP TRIGGER stop_repair;")
	projectDirectory := "/work/repo/.mj/clones/session-id/"
	for _, c := range []struct {
		id, title, manual string
		directory         *string
	}{
		{"project", "repo via fake", "repo via fake", &projectDirectory},
		{"bundle", "bundle via fake", "bundle via fake", nil},
		{"rename", "bundle via fake", "My manual name", nil},
		{"custom", "Fix the parser", "Fix the parser", nil},
		{"moved", "bundle via original", "bundle via original", nil},
		{"words", "a b via c", "a b via c", nil},
		{"repeated", "a via b via c", "a via b via c", nil},
		{"unicode", "a via b c", "a via b c", nil},
		{"empty", "a via ", "a via ", nil},
		{"child", "bundle via fake", "bundle via fake", nil},
	} {
		var directory any
		if c.directory != nil {
			directory = pathToBlob(*c.directory)
		}
		schemaTestExec(t, connection, `INSERT INTO session_contexts(session_id,bundle_id,created_at) VALUES (?1,'bundle','now')`, c.id)
		schemaTestExec(t, connection, `INSERT INTO sessions(session_id,title,session_title_override,harness_kind,last_profile,target_template_id,state,updated_at,project_directory) VALUES (?1,?2,?3,'codex','fake','local','error','now',?4)`, c.id, c.title, c.manual, directory)
	}
	schemaTestExec(t, connection, `INSERT INTO subagent_sessions(child_session_id,parent_session_id,request_key,record_json) VALUES ('child','project','task','{}');`)
	schemaTestMust(t, migrateSchema(connection, nil))
	type override struct {
		id     string
		manual *string
	}
	overrides := func() []override {
		rows, err := connection.Query(`SELECT session_id,session_title_override FROM sessions ORDER BY session_id`)
		schemaTestMust(t, err)
		values := []override{}
		for rows.Next() {
			var id string
			var manual sql.NullString
			schemaTestMust(t, rows.Scan(&id, &manual))
			value := override{id: id}
			if manual.Valid {
				value.manual = &manual.String
			}
			values = append(values, value)
		}
		schemaTestMust(t, errors.Join(rows.Err(), rows.Close()))
		return values
	}
	text := func(value string) *string { return &value }
	expected := []override{
		{"bundle", nil},
		{"child", text("bundle via fake")},
		{"custom", text("Fix the parser")},
		{"empty", text("a via ")},
		{"moved", nil},
		{"project", nil},
		{"rename", text("My manual name")},
		{"repeated", text("a via b via c")},
		{"unicode", text("a via b c")},
		{"words", text("a b via c")},
	}
	if got := overrides(); !reflect.DeepEqual(got, expected) {
		t.Fatalf("overrides %v", got)
	}
	if touched := schemaTestTexts(t, connection, `SELECT session_id FROM sessions WHERE updated_at <> 'now' ORDER BY session_id`); !slices.Equal(touched, []string{"bundle", "moved", "project"}) {
		t.Fatalf("touched %v", touched)
	}
	schema := schemaTestState(t, connection)
	schemaTestExpectState(t, schema, schemaVersion, minimumCompatibleVersion)
	schemaTestExec(t, connection, `UPDATE sessions SET session_title_override=title WHERE session_id='bundle'`)
	before := overrides()
	schemaTestMust(t, migrateSchema(connection, nil))
	if after := overrides(); !reflect.DeepEqual(after, before) {
		t.Fatalf("a second repair changed overrides: %v", after)
	}
}

func TestMoveOwnershipUpgradeRetainsSourcesAndRefusesPreviousDaemons(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "move.sqlite")
	connection := schemaTestWriter(t, path)
	restoreGithubV166Schema(t, connection)
	restorePre153TranscriptLayout(t, connection)
	restoreGithubV84Schema(t, connection)
	restorePre101SubagentPreference(t, connection)
	restoreReviewStateSchema(t, connection, 63)
	schemaTestExec(t, connection, `DROP TABLE retained_move_sources; DROP TRIGGER IF EXISTS temp.mj_observe_materialized_sessions_UPDATE; ALTER TABLE materialized_sessions DROP COLUMN last_command_result_json; ALTER TABLE sessions DROP COLUMN close_kind; DELETE FROM schema_migrations WHERE version>=64; UPDATE schema_compatibility SET minimum_compatible_version=63 WHERE singleton=1; DROP TABLE IF EXISTS operator_away_requests; DROP TABLE IF EXISTS operator_away_workers; DROP TABLE IF EXISTS operator_away; DROP TABLE IF EXISTS subagent_accounting; DROP TABLE IF EXISTS session_turn_selections; ALTER TABLE subagent_sessions DROP COLUMN notification_epoch; ALTER TABLE session_restart_intents DROP COLUMN automatic; ALTER TABLE session_restart_intents DROP COLUMN container_upgrade_json; ALTER TABLE mailbox_outbox DROP COLUMN failure; PRAGMA writable_schema=ON; UPDATE sqlite_schema SET sql=replace(sql, '''startup-cleanup'',', '') WHERE type='table' AND name='sessions'; PRAGMA writable_schema=RESET; PRAGMA user_version=63;`)
	schemaTestMust(t, connection.Close())
	upgraded := schemaTestWriter(t, path)
	schema := schemaTestState(t, upgraded)
	schemaTestMustFail(t, schema.ensureSupportedBy(63), "a revision-63 build")
	schemaTestExec(t, upgraded, `INSERT INTO retained_move_sources(operation_id,session_id,source_json,exclusions_json,created_at) VALUES ('move-one','session-one','{}','[]','now')`)
	schemaTestMust(t, upgraded.Close())
	reopened := schemaTestWriter(t, path)
	if count := schemaTestInt(t, reopened, "SELECT count(*) FROM retained_move_sources"); count != 1 {
		t.Fatalf("retained sources %d", count)
	}
}

func TestEc2MoveOwnershipUpgradeIsAtomicAndPreservesExistingMoves(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "ec2-move-migration.sqlite3")
	schemaTestSaveSession(t, path, session("source", "project"))
	stampSchemaVersion(t, path, 70)
	old := schemaTestOpen(t, path)
	schemaTestExec(t, old, `UPDATE schema_compatibility SET minimum_compatible_version=69;
             INSERT INTO session_moves(session_id,operation_id,operation_json)
                 VALUES('source','existing-move','{"operation_id":"existing-move"}');
             CREATE TRIGGER stop_ec2_move_migration BEFORE INSERT ON schema_migrations
             WHEN NEW.version=71 BEGIN SELECT RAISE(ABORT,'fixture boundary'); END;`)
	schemaTestMustFail(t, migrateSchema(old, nil), "the migration to the boundary")
	state := schemaTestState(t, old)
	schemaTestExpectState(t, state, 70, 69)
	schemaTestExec(t, old, "DROP TRIGGER stop_ec2_move_migration")
	schemaTestMust(t, old.Close())
	upgraded := schemaTestWriter(t, path)
	state = schemaTestState(t, upgraded)
	schemaTestExpectState(t, state, schemaVersion, minimumCompatibleVersion)
	schemaTestMustFail(t, state.ensureSupportedBy(70), "a revision-70 build")
	schemaTestMust(t, state.ensureSupportedBy(minimumCompatibleVersion))
	schemaTestMustFail(t, state.ensureSupportedBy(minimumCompatibleVersion-1), "the previous floor")
	if intent := schemaTestOptionalText(t, upgraded, `SELECT close_requested_operation_id FROM session_moves WHERE session_id='source'`); intent != nil {
		t.Fatalf("close intent %v", *intent)
	}
	if preserved := schemaTestText(t, upgraded, `SELECT operation_json FROM session_moves WHERE session_id='source'`); preserved != `{"operation_id":"existing-move"}` {
		t.Fatalf("operation %s", preserved)
	}
	if count := schemaTestInt(t, upgraded, `SELECT count(*) FROM sessions WHERE session_id='source'`); count != 1 {
		t.Fatalf("sessions %d", count)
	}
}

func TestTitleMigrationCapsOldTitlesPreservesShortTitlesAndIsCompatible(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "title-migration.sqlite3")
	long := strings.Repeat("word ", 20_000)
	unicodeTitle := strings.Repeat("界", 257)
	exact := strings.Repeat("界", 256)
	short := "  Keep\nthis title  "
	titles := []struct {
		id    string
		title *string
	}{
		{"long", &long},
		{"unicode", &unicodeTitle},
		{"exact", &exact},
		{"short", &short},
		{"unset", nil},
	}
	for _, c := range titles {
		record := session(c.id, "project")
		record.State = core.SessionStateStopped
		schemaTestSaveSession(t, path, record)
	}
	stampSchemaVersion(t, path, 69)
	old := schemaTestOpen(t, path)
	schemaTestExec(t, old, `UPDATE schema_compatibility SET minimum_compatible_version=69;
             CREATE TRIGGER stop_after_title_migration BEFORE INSERT ON schema_migrations
             WHEN NEW.version=71 BEGIN SELECT RAISE(ABORT,'fixture boundary'); END;`)
	for _, c := range titles {
		schemaTestExec(t, old, `UPDATE sessions SET acp_session_title=?2 WHERE session_id=?1`, c.id, c.title)
	}
	schemaTestMustFail(t, migrateSchema(old, nil), "the migration to the boundary")
	upgraded := old
	state := schemaTestState(t, upgraded)
	schemaTestExpectState(t, state, 70, 69)
	schemaTestMust(t, state.ensureSupportedBy(69))
	for _, c := range titles {
		stored := schemaTestOptionalText(t, upgraded, `SELECT acp_session_title FROM sessions WHERE session_id=?1`, c.id)
		expected := c.title
		switch c.id {
		case "long":
			text := strings.Repeat("word ", 50) + "word…"
			expected = &text
		case "unicode":
			text := strings.Repeat("界", 255) + "…"
			expected = &text
		}
		if !reflect.DeepEqual(stored, expected) {
			t.Fatalf("session %s: %v", c.id, stored)
		}
		if stored != nil && len([]rune(*stored)) > 256 {
			t.Fatalf("session %s title is %d characters", c.id, len([]rune(*stored)))
		}
	}
	schemaTestExec(t, upgraded, "DROP TRIGGER stop_after_title_migration")
	schemaTestMust(t, upgraded.Close())
	schemaTestMust(t, schemaTestWriter(t, path).Close())
}

func TestGithubTimelineMigrationResetsProgressAndKeepsWatches(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "github-migration.sqlite3")
	schemaTestMust(t, schemaTestWriter(t, path).Close())
	schemaTestSaveSession(t, path, session("creator", "project"))
	stampSchemaVersion(t, path, 84)
	connection := schemaTestOpen(t, path)
	schemaTestExec(t, connection, `INSERT INTO github_watch_cursors(owner,repo,items_watermark_at,items_watermark_id,items_etag,comments_cursor)
                 VALUES ('acme','repo','2020-01-01T00:00:00Z',1,'etag','2020-01-01T00:00:00Z');
             INSERT INTO github_watch_items(owner,repo,number,creator_session_id,kind,title,url,created_at,pull_request_etag,pull_request_state)
                 VALUES ('acme','repo',42,'creator','pull_request','keep title','https://example.com/42','2020-01-01T00:00:00Z','etag','closed');
             INSERT INTO github_watch_classifications(owner,repo,number,session_id,kind,title,url,created_at,interested,created)
                 VALUES ('acme','repo',42,'creator','pull_request','keep title','https://example.com/42','2020-01-01T00:00:00Z',1,1);`)
	schemaTestMust(t, connection.Close())
	before := time.Now().UnixMilli()
	writer := schemaTestWriter(t, path)
	var cursor, start string
	schemaTestRow(t, writer, `SELECT updated_at, watch_started_at FROM github_watch_cursors`, nil, &cursor, &start)
	if cursor != start {
		t.Fatalf("cursor %s, start %s", cursor, start)
	}
	if reconciled := schemaTestText(t, writer, `SELECT reconciled_through FROM github_watch_cursors`); reconciled != start {
		t.Fatalf("reconciled through %s", reconciled)
	}
	var lastReconciled sql.NullInt64
	schemaTestRow(t, writer, `SELECT last_reconciled_at_ms FROM github_watch_cursors`, nil, &lastReconciled)
	if lastReconciled.Valid {
		t.Fatalf("last reconciled %d", lastReconciled.Int64)
	}
	parsed, err := time.Parse(time.RFC3339Nano, cursor)
	schemaTestMust(t, err)
	if parsed.UnixMilli() < before {
		t.Fatalf("cursor %s predates the migration", cursor)
	}
	var title, timeline, processed string
	var id int64
	schemaTestRow(t, writer, `SELECT title,timeline_at,processed_at,timeline_id FROM github_watch_items`, nil, &title, &timeline, &processed, &id)
	if title != "keep title" {
		t.Fatalf("title %q", title)
	}
	if timeline != start || processed != start || id != 0 {
		t.Fatalf("timeline (%q, %q, %d)", timeline, processed, id)
	}
	if subscriber := schemaTestText(t, writer, "SELECT session_id FROM github_watch_subscriptions"); subscriber != "creator" {
		t.Fatalf("subscriber %q", subscriber)
	}
	state := schemaTestState(t, writer)
	schemaTestExpectState(t, state, schemaVersion, minimumCompatibleVersion)
	schemaTestMustFail(t, state.ensureSupportedBy(84), "a revision-84 build")
}

func TestRevision170PreferencesAreAdditiveAndSurviveReopening(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "170.sqlite3")
	connection, err := openWriter(path)
	schemaTestMust(t, err)
	restorePre188GithubQuery(t, connection)
	schemaTestExec(t, connection, "DROP TABLE quota_preferred_profiles; DROP TABLE guardian_reviews; DROP TRIGGER IF EXISTS temp.mj_observe_materialized_sessions_UPDATE; ALTER TABLE materialized_sessions DROP COLUMN last_command_result_json; ALTER TABLE sessions DROP COLUMN close_kind; DELETE FROM schema_migrations WHERE version>=170; UPDATE schema_compatibility SET minimum_compatible_version=169; PRAGMA user_version=169;")
	schemaTestMust(t, migrateSchema(connection, nil))
	state := schemaTestState(t, connection)
	schemaTestExpectState(t, state, schemaVersion, minimumCompatibleVersion)
	schemaTestMustFail(t, state.ensureSupportedBy(169), "a revision-169 build")
	schemaTestExec(t, connection, "INSERT INTO quota_preferred_profiles(profile_id) VALUES (?1)", "pinned")
	schemaTestMust(t, connection.Close())
	connection = schemaTestWriter(t, path)
	if profile := schemaTestText(t, connection, "SELECT profile_id FROM quota_preferred_profiles"); profile != "pinned" {
		t.Fatalf("profile %q", profile)
	}
}

func TestMigration168PreservesSessionsAndRefusesRevision167(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "168.sqlite3")
	schemaTestSaveSession(t, path, session("kept", "project"))
	connection := schemaTestOpen(t, path)
	restorePre188GithubQuery(t, connection)
	schemaTestExec(t, connection, "DROP TABLE mailbox_delivery_state; DROP TABLE subagent_turn_handbacks; DROP TRIGGER IF EXISTS temp.mj_observe_materialized_sessions_UPDATE; ALTER TABLE materialized_sessions DROP COLUMN last_command_result_json; ALTER TABLE sessions DROP COLUMN close_kind; DELETE FROM schema_migrations WHERE version>=168; UPDATE schema_compatibility SET minimum_compatible_version=167; PRAGMA user_version=167;")
	schemaTestMust(t, migrateSchema(connection, nil))
	state := schemaTestState(t, connection)
	schemaTestExpectState(t, state, schemaVersion, minimumCompatibleVersion)
	schemaTestMustFail(t, state.ensureSupportedBy(167), "a revision-167 build")
	if count := schemaTestInt(t, connection, "SELECT count(*) FROM sessions WHERE session_id='kept'"); count != 1 {
		t.Fatalf("sessions %d", count)
	}
	schemaTestExec(t, connection, "PRAGMA foreign_keys=ON; INSERT INTO mailbox_delivery_state(session_id,event_key,updated_at_ms) VALUES ('kept','key',1); DELETE FROM sessions WHERE session_id='kept';")
	if count := schemaTestInt(t, connection, "SELECT count(*) FROM mailbox_delivery_state"); count != 0 {
		t.Fatalf("mailbox delivery rows %d", count)
	}
}

func TestGithubRevision167MigratesCreatorsAndSeedsToolCursors(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "github-167.sqlite3")
	schemaTestSaveSession(t, path, session("creator", "project"))
	schemaTestSaveSession(t, path, session("follower", "project"))
	c := schemaTestOpen(t, path)
	restoreGithubV166Schema(t, c)
	schemaTestExec(t, c, `INSERT INTO github_watch_items(owner,repo,number,kind,title,url,created_at,creator_session_id) VALUES ('a','b',1,'issue','title','url','2026','creator'),('a','b',2,'pull_request','title','url','2026',NULL);
            INSERT INTO github_watch_classifications VALUES ('a','b',2,'follower','pull_request','title','url','2026',1,0);
            INSERT INTO materialized_sessions(session_id,applied_event_ordinal) VALUES ('creator',42) ON CONFLICT(session_id) DO UPDATE SET applied_event_ordinal=42;
            INSERT INTO mailbox_reset_frontiers VALUES ('creator',12) ON CONFLICT(session_id) DO UPDATE SET through_ordinal=12;
            DROP TABLE mailbox_delivery_state; DROP TABLE subagent_turn_handbacks;
            DROP TRIGGER IF EXISTS temp.mj_observe_materialized_sessions_UPDATE; ALTER TABLE materialized_sessions DROP COLUMN last_command_result_json; ALTER TABLE sessions DROP COLUMN close_kind; DELETE FROM schema_migrations WHERE version>=167;
            UPDATE schema_compatibility SET minimum_compatible_version=165;
            PRAGMA user_version=166;`)
	schemaTestMust(t, migrateSchema(c, nil))
	if count := schemaTestInt(t, c, "SELECT count(*) FROM github_watch_items"); count != 1 {
		t.Fatalf("watches %d", count)
	}
	if subscriber := schemaTestText(t, c, "SELECT session_id FROM github_watch_subscriptions"); subscriber != "creator" {
		t.Fatalf("subscriber %q", subscriber)
	}
	var scanned, cleared int64
	schemaTestRow(t, c, "SELECT scanned_update_ordinal,clear_ordinal FROM github_watch_tool_cursors WHERE session_id='creator'", nil, &scanned, &cleared)
	if scanned != 42 || cleared != 12 {
		t.Fatalf("tool cursor (%d, %d)", scanned, cleared)
	}
	for _, name := range []string{"github_watch_classifications", "github_watch_classification_failures"} {
		if count := schemaTestInt(t, c, "SELECT count(*) FROM sqlite_schema WHERE type='table' AND name=?1", name); count != 0 {
			t.Fatalf("%s still exists", name)
		}
	}
	for _, insert := range []string{
		"INSERT INTO github_watch_subscriptions VALUES ('a','b',3,'missing','participant','2026')",
		"INSERT INTO github_watch_self_actions VALUES ('a','b',3,'missing','tool',NULL,NULL,1,2)",
	} {
		result, err := c.Exec(insert)
		schemaTestMust(t, err)
		if changed, err := result.RowsAffected(); err != nil || changed != 0 {
			t.Fatalf("%s: %d rows, %v", insert, changed, err)
		}
	}
	if floor := schemaTestFloor(schemaTestState(t, c)); floor != minimumCompatibleVersion {
		t.Fatalf("floor %d", floor)
	}
}

func TestOriginDeltaArchiveMigrationFencesLegacyReadersAndWriters(t *testing.T) {
	connection := schemaTestOpen(t, ":memory:")
	schemaTestExec(t, connection, `CREATE TABLE schema_compatibility (
                singleton INTEGER PRIMARY KEY,
                minimum_compatible_version INTEGER NOT NULL
            );
            INSERT INTO schema_compatibility VALUES (1, 137);
            CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY, applied_at TEXT);
            INSERT INTO schema_migrations VALUES (143, 'previous release');
            PRAGMA user_version = 143;`)
	schemaTestMust(t, schemaTestState(t, connection).ensureSupportedBy(143))

	schemaTestMust(t, migrateOriginDeltaArchives(connection))

	state := schemaTestState(t, connection)
	if schemaTestFloor(state) != 144 {
		t.Fatalf("floor %d", schemaTestFloor(state))
	}
	schemaTestMustFail(t, state.ensureSupportedBy(143), "a revision-143 build")
	schemaTestMust(t, state.ensureSupportedBy(144))
}

// Revision 130 is breaking. Build a store at revision 129 with a watch, its
// triggers and queued mail, migrate it, and check what survives and what an
// older build is told.
func TestWatchFollowersMigrationKeepsRowsAndRefusesOlderBuilds(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "watch-followers.sqlite3")
	schemaTestMust(t, schemaTestWriter(t, path).Close())
	for _, id := range []string{"creator", "follower"} {
		schemaTestSaveSession(t, path, session(id, "project"))
	}
	// Rebuild the table as revision 129 had it: a creator is required, and
	// there are no lifecycle columns. Rewinding the ledger makes the next
	// open apply revision 130.
	connection := schemaTestOpen(t, path)
	restoreGithubV166Schema(t, connection)
	restorePre153TranscriptLayout(t, connection)
	schemaTestMust(t, ensureSessionContainerOverrideColumns(connection))
	schemaTestExec(t, connection, `DROP TRIGGER IF EXISTS session_rows_deleted;
                 DROP TRIGGER IF EXISTS session_rows_destroyed;
                 DROP TRIGGER IF EXISTS github_watch_items_live_creator;
                 DROP TABLE github_watch_items;
                 CREATE TABLE github_watch_items (
                     owner TEXT NOT NULL, repo TEXT NOT NULL, number INTEGER NOT NULL,
                     creator_session_id TEXT NOT NULL,
                     kind TEXT NOT NULL CHECK(kind IN ('issue', 'pull_request')),
                     title TEXT NOT NULL, url TEXT NOT NULL, created_at TEXT NOT NULL,
                     timeline_at TEXT NOT NULL DEFAULT '', timeline_id INTEGER NOT NULL DEFAULT 0,
                     review_comments_at TEXT NOT NULL DEFAULT '', review_comments_id INTEGER NOT NULL DEFAULT 0,
                     processed_at TEXT NOT NULL DEFAULT '',
                     PRIMARY KEY(owner, repo, number)
                 ) STRICT;
                 CREATE TRIGGER session_rows_deleted AFTER DELETE ON sessions BEGIN
                     DELETE FROM mailbox_outbox WHERE target_session_id = OLD.session_id;
                     DELETE FROM github_watch_items WHERE creator_session_id = OLD.session_id;
                     DELETE FROM github_watch_classifications WHERE session_id = OLD.session_id;
                     DELETE FROM github_watch_classification_failures WHERE session_id = OLD.session_id;
                 END;
                 CREATE TRIGGER session_rows_destroyed
                     AFTER UPDATE OF state ON sessions
                     WHEN NEW.state = 'destroyed-with-data-loss' BEGIN
                     DELETE FROM mailbox_outbox WHERE target_session_id = NEW.session_id;
                     DELETE FROM github_watch_items WHERE creator_session_id = NEW.session_id;
                     DELETE FROM github_watch_classifications WHERE session_id = NEW.session_id;
                     DELETE FROM github_watch_classification_failures WHERE session_id = NEW.session_id;
                 END;
                 CREATE TRIGGER github_watch_items_live_creator
                     BEFORE INSERT ON github_watch_items
                     WHEN NOT EXISTS (SELECT 1 FROM sessions WHERE session_id = NEW.creator_session_id AND state <> 'destroyed-with-data-loss')
                     BEGIN SELECT RAISE(IGNORE); END;
                 INSERT INTO github_watch_items(owner,repo,number,creator_session_id,kind,title,url,created_at,
                         timeline_at,timeline_id,review_comments_at,review_comments_id,processed_at)
                     VALUES ('acme','repo',7,'creator','pull_request','kept','https://example.com/7','c',
                         't1',11,'r1',12,'p1');
                 INSERT INTO github_watch_classifications(owner,repo,number,session_id,kind,title,url,created_at,interested,created)
                     VALUES ('acme','repo',7,'follower','pull_request','kept','https://example.com/7','c',1,0);
                 INSERT INTO github_watch_classifications(owner,repo,number,session_id,kind,title,url,created_at,interested,created)
                     VALUES ('acme','repo',9,'follower','pull_request','batch','https://example.com/9','2020-01-01T00:00:00Z',1,0),
                            ('acme','repo',10,'follower','issue','not a PR','https://example.com/10','c',1,0),
                            ('acme','repo',11,'follower','pull_request','not interested','https://example.com/11','c',0,0);
                 INSERT INTO mailbox_outbox(event_key,target_session_id,event_json,wake,created_at)
                     VALUES ('queued','creator','{}',1,'c');
                 DROP TRIGGER IF EXISTS temp.mj_observe_materialized_sessions_UPDATE; ALTER TABLE materialized_sessions DROP COLUMN last_command_result_json; ALTER TABLE sessions DROP COLUMN close_kind; DELETE FROM schema_migrations WHERE version >= 130;
                 UPDATE schema_compatibility SET minimum_compatible_version = 126;
                 PRAGMA user_version = 129;`)
	schemaTestMust(t, connection.Close())

	writer := schemaTestOpen(t, path)
	schemaTestExec(t, writer, "CREATE TRIGGER stop_before_167 BEFORE INSERT ON schema_migrations WHEN NEW.version=167 BEGIN SELECT RAISE(ABORT,'fixture boundary'); END;")
	schemaTestExpectFixtureBoundary(t, migrateSchema(writer, nil))
	schemaTestExec(t, writer, "DROP TRIGGER stop_before_167;")
	state := schemaTestState(t, writer)
	schemaTestExpectState(t, state, 166, 165)
	// A revision-129 build must refuse to read or write the store.
	schemaTestMustFail(t, state.ensureSupportedBy(129), "a revision-129 build")
	var creator, timelineAt, reviewCommentsAt, processedAt string
	var timelineID, reviewCommentsID int64
	var lifecycleKey sql.NullString
	schemaTestRow(t, writer, `SELECT creator_session_id, timeline_at, timeline_id, review_comments_at,
                        review_comments_id, processed_at, lifecycle_event_key
                 FROM github_watch_items WHERE number = 7`, nil, &creator, &timelineAt, &timelineID, &reviewCommentsAt, &reviewCommentsID, &processedAt, &lifecycleKey)
	if creator != "creator" || timelineAt != "t1" || timelineID != 11 || reviewCommentsAt != "r1" ||
		reviewCommentsID != 12 || processedAt != "p1" || lifecycleKey.Valid {
		t.Fatalf("kept watch (%q, %q, %d, %q, %d, %q, %v)", creator, timelineAt, timelineID, reviewCommentsAt, reviewCommentsID, processedAt, lifecycleKey)
	}
	// A PR a session was told about before the upgrade is watched from the
	// migration on, with no creator; an issue or an uninterested pair is not.
	rows, err := writer.Query(`SELECT number, creator_session_id, created_at, timeline_at > '2026'
                 FROM github_watch_items WHERE number <> 7 ORDER BY number`)
	schemaTestMust(t, err)
	type backfill struct {
		number    int64
		creator   sql.NullString
		createdAt string
		recent    bool
	}
	backfilled := []backfill{}
	for rows.Next() {
		var row backfill
		schemaTestMust(t, rows.Scan(&row.number, &row.creator, &row.createdAt, &row.recent))
		backfilled = append(backfilled, row)
	}
	schemaTestMust(t, errors.Join(rows.Err(), rows.Close()))
	if !reflect.DeepEqual(backfilled, []backfill{{9, sql.NullString{}, "2020-01-01T00:00:00Z", true}}) {
		t.Fatalf("backfilled %v", backfilled)
	}
	for _, c := range []struct {
		table    string
		expected int64
	}{{"mailbox_outbox", 1}, {"github_watch_classifications", 4}} {
		if count := schemaTestInt(t, writer, fmt.Sprintf("SELECT count(*) FROM %s", c.table)); count != c.expected {
			t.Fatalf("%s: %d", c.table, count)
		}
	}
	// The rebuilt table accepts a watch with no creator, and its triggers
	// work: the follower keeps the watch alive when the creator goes.
	schemaTestExec(t, writer, `INSERT INTO github_watch_items(owner,repo,number,creator_session_id,kind,title,url,created_at)
                 VALUES ('acme','repo',8,NULL,'pull_request','batch','u','c')`)
	schemaTestExec(t, writer, "DELETE FROM sessions WHERE session_id = 'creator'")
	rows, err = writer.Query(`SELECT number, creator_session_id FROM github_watch_items ORDER BY number`)
	schemaTestMust(t, err)
	type watch struct {
		number  int64
		creator sql.NullString
	}
	creators := []watch{}
	for rows.Next() {
		var row watch
		schemaTestMust(t, rows.Scan(&row.number, &row.creator))
		creators = append(creators, row)
	}
	schemaTestMust(t, errors.Join(rows.Err(), rows.Close()))
	if !reflect.DeepEqual(creators, []watch{{7, sql.NullString{}}, {8, sql.NullString{}}, {9, sql.NullString{}}}) {
		t.Fatalf("creators %v", creators)
	}
	if count := schemaTestInt(t, writer, "SELECT count(*) FROM mailbox_outbox"); count != 0 {
		t.Fatalf("mail addressed to the deleted creator goes with it: %d", count)
	}
	schemaTestMust(t, migrateSchema(writer, nil))
	state = schemaTestState(t, writer)
	schemaTestExpectState(t, state, schemaVersion, minimumCompatibleVersion)
}

// schemaTestColumnTexts is column index of every row query returns.
func schemaTestColumnTexts(t testing.TB, connection Queryer, query string, index int) []string {
	t.Helper()
	rows, err := connection.Query(query)
	schemaTestMust(t, err)
	columns, err := rows.Columns()
	schemaTestMust(t, err)
	values := []string{}
	for rows.Next() {
		row := make([]any, len(columns))
		pointers := make([]any, len(columns))
		for i := range row {
			pointers[i] = &row[i]
		}
		schemaTestMust(t, rows.Scan(pointers...))
		text, ok := row[index].(string)
		if !ok {
			t.Fatalf("column %d is %T", index, row[index])
		}
		values = append(values, text)
	}
	schemaTestMust(t, errors.Join(rows.Err(), rows.Close()))
	return values
}

func TestRevision77MakesPromptOrdinalsNullableAndPreservesHistory(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "mj.sqlite3")
	connection := schemaTestOpen(t, path)
	schemaTestMust(t, createLegacyBaselineSchema(connection))
	schemaTestMust(t, migrateSchema(connection, nil))
	schemaTestExec(t, connection, `INSERT INTO session_contexts(session_id, bundle_id, created_at)
                     VALUES ('old-session', 'project', '2026-01-01T00:00:00Z');
                 INSERT INTO sessions(session_id, title, harness_kind, last_profile,
                                      target_template_id, state, updated_at)
                     VALUES ('old-session', 'Keep history', 'codex', 'codex', 'local',
                             'error', '2026-01-01T00:00:00Z');`)
	schemaTestExec(t, connection, `INSERT INTO prompt_history(session_id, event_ordinal, submitted_at, text)
                 VALUES ('old-session', 11, '2026-01-01T00:00:00Z', 'kept prompt')`)
	restoreGithubV84Schema(t, connection)
	restorePre101SubagentPreference(t, connection)
	restoreReviewStateSchema(t, connection, 76)
	restoreGithubV166Schema(t, connection)
	restorePre153TranscriptLayout(t, connection)
	// Restore the previous table definition and migration ledger, retaining
	// a real row so the forward migration proves it copies existing data.
	schemaTestExec(t, connection, `DROP TABLE IF EXISTS operator_away_requests; DROP TABLE IF EXISTS operator_away_workers; DROP TABLE IF EXISTS operator_away;
                 CREATE TABLE prompt_history_v76 (
                     history_id INTEGER PRIMARY KEY,
                     session_id TEXT NOT NULL REFERENCES session_contexts(session_id),
                     event_ordinal INTEGER NOT NULL CHECK(event_ordinal >= 0),
                     submitted_at TEXT NOT NULL,
                     text TEXT NOT NULL CHECK(length(trim(text)) > 0),
                     UNIQUE(session_id, event_ordinal)
                 ) STRICT;
                 INSERT INTO prompt_history_v76
                     SELECT history_id, session_id, event_ordinal, submitted_at, text
                     FROM prompt_history;
                 DROP TABLE prompt_history;
                 ALTER TABLE prompt_history_v76 RENAME TO prompt_history;
                 CREATE INDEX prompt_history_session_recent
                     ON prompt_history(session_id, history_id DESC);
                 CREATE INDEX prompt_history_recent ON prompt_history(history_id DESC);
                 ALTER TABLE subagent_sessions DROP COLUMN notification_epoch; ALTER TABLE session_restart_intents DROP COLUMN automatic; ALTER TABLE session_restart_intents DROP COLUMN container_upgrade_json;
                 ALTER TABLE session_turn_selections DROP COLUMN profile;
                 DROP TRIGGER IF EXISTS temp.mj_observe_materialized_sessions_UPDATE; ALTER TABLE materialized_sessions DROP COLUMN last_command_result_json; ALTER TABLE sessions DROP COLUMN close_kind; DELETE FROM schema_migrations WHERE version >= 77;
                 UPDATE schema_compatibility SET minimum_compatible_version = 74;
                 PRAGMA user_version = 76;`)
	schemaTestMust(t, connection.Close())

	migrated := schemaTestWriter(t, path)
	if revision := schemaTestState(t, migrated).revision; revision != schemaVersion {
		t.Fatalf("revision %d", revision)
	}
	var historyID, ordinal int64
	var text string
	schemaTestRow(t, migrated, `SELECT history_id, event_ordinal, text FROM prompt_history`, nil, &historyID, &ordinal, &text)
	if historyID != 1 || ordinal != 11 || text != "kept prompt" {
		t.Fatalf("preserved (%d, %d, %q)", historyID, ordinal, text)
	}
	if notNull := schemaTestInt(t, migrated, `SELECT "notnull" FROM pragma_table_info('prompt_history')
                 WHERE name = 'event_ordinal'`); notNull != 0 {
		t.Fatalf("event_ordinal notnull %d", notNull)
	}
	indexes := schemaTestColumnTexts(t, migrated, "PRAGMA index_list('prompt_history')", 1)
	if !slices.Contains(indexes, "prompt_history_session_recent") || !slices.Contains(indexes, "prompt_history_recent") {
		t.Fatalf("indexes %v", indexes)
	}
}

func TestRevision156AddsEc2MoveGrantsRegionAndProfileAndRefusesRevision155(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "mj.sqlite3")
	schemaTestSaveSession(t, path, session("grants", "project"))
	stampSchemaVersion(t, path, 155)
	previous := schemaTestOpen(t, path)
	for _, column := range []string{"region", "aws_profile"} {
		if schemaTestHasColumn(t, previous, "ec2_move_grants", column) {
			t.Fatalf("ec2_move_grants.%s survived the rewind", column)
		}
	}
	schemaTestExec(t, previous, `INSERT INTO ec2_move_grants(
                     security_group_id, cidr_ip, port, state, users_json, absent_checks,
                     attempt_id, updated_at
                 ) VALUES ('sg-old', '203.0.113.7/32', 22, 'active', '["move"]', 0, 1,
                           '2026-11-24T00:00:00Z')`)
	schemaTestMust(t, schemaTestState(t, previous).ensureSupportedBy(155))
	schemaTestMust(t, previous.Close())

	upgraded := schemaTestWriter(t, path)
	state := schemaTestState(t, upgraded)
	if state.revision != schemaVersion {
		t.Fatalf("revision %d, want %d", state.revision, schemaVersion)
	}
	schemaTestIncompatible(t, state.ensureSupportedBy(155), minimumCompatibleVersion)
	for _, column := range []string{"region", "aws_profile"} {
		if !schemaTestHasColumn(t, upgraded, "ec2_move_grants", column) {
			t.Fatalf("ec2_move_grants.%s is missing", column)
		}
	}
	var group string
	var region, profile *string
	schemaTestMust(t, upgraded.QueryRow("SELECT security_group_id, region, aws_profile FROM ec2_move_grants").Scan(&group, &region, &profile))
	if group != "sg-old" || region != nil || profile != nil {
		t.Fatalf("preserved (%q, %v, %v)", group, region, profile)
	}
}

// Revision 161 gives every local placement `local` and leaves SSH and legacy
// EC2 placements unknown for the daemon to fill, and raises the floor because
// older binaries rewrite `session_targets` without the column.
func TestRevision161RecordsLocalMachinesAndLeavesRemotePlacementsUnknown(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "machines.sqlite3")
	for _, id := range []string{"local-bare", "local-podman", "ssh-podman", "ssh-bare"} {
		schemaTestSaveSession(t, path, session(id, "project"))
	}
	stampSchemaVersion(t, path, 160)
	raw := schemaTestOpen(t, path)
	for _, table := range []string{"session_targets", "environment_workers"} {
		present, err := tableHasColumn(raw, table, "machine_id")
		schemaTestMust(t, err)
		if present {
			t.Fatalf("%s still has machine_id", table)
		}
	}
	schemaTestExec(t, raw, `DELETE FROM environment_workers;
             DELETE FROM session_targets;
             INSERT INTO session_targets(session_id, kind, host, resource_id, workspace)
                 VALUES ('local-bare', 'local-bare', NULL, NULL, x'2f77'),
                        ('local-podman', 'local-podman', NULL, 'container-1', NULL),
                        ('ssh-podman', 'ssh-podman', 'builder.test', 'container-2', NULL),
                        ('ssh-bare', 'ssh-bare', 'builder.test', NULL, x'2f77');
             INSERT INTO environments(environment_id, owner_session_id, phase, placement_json)
                 VALUES ('environment', 'local-bare', 'active', '{}');
             INSERT INTO environment_workers(lease_id, environment_id, worker_session_id, kind, host, resource_id, workspace, target_template_id)
                 VALUES ('lease-local', 'environment', 'local-bare', 'local-docker', NULL, 'container-3', NULL, 'docker'),
                        ('lease-ssh', 'environment', 'ssh-podman', 'ssh-podman', 'builder.test', 'container-2', NULL, 'podman');`)
	schemaTestMust(t, raw.Close())

	connection := schemaTestWriter(t, path)
	state := schemaTestState(t, connection)
	schemaTestExpectState(t, state, schemaVersion, minimumCompatibleVersion)
	if state.ensureSupportedBy(160) == nil {
		t.Fatal("revision 160 can still open the store")
	}
	type placement struct {
		key     string
		machine *string
	}
	machines := func(table, key string) []placement {
		rows, err := connection.Query(fmt.Sprintf("SELECT %s, machine_id FROM %s ORDER BY %s", key, table, key))
		schemaTestMust(t, err)
		defer rows.Close()
		var result []placement
		for rows.Next() {
			var row placement
			schemaTestMust(t, rows.Scan(&row.key, &row.machine))
			result = append(result, row)
		}
		schemaTestMust(t, rows.Err())
		return result
	}
	local := "local"
	expect := func(table string, got, want []placement) {
		t.Helper()
		if len(got) != len(want) {
			t.Fatalf("%s placements %v, want %v", table, got, want)
		}
		for index := range want {
			if got[index].key != want[index].key ||
				(got[index].machine == nil) != (want[index].machine == nil) ||
				got[index].machine != nil && *got[index].machine != *want[index].machine {
				t.Fatalf("%s placement %d: %+v, want %+v", table, index, got[index], want[index])
			}
		}
	}
	expect("session_targets", machines("session_targets", "session_id"), []placement{
		{"local-bare", &local},
		{"local-podman", &local},
		{"ssh-bare", nil},
		{"ssh-podman", nil},
	})
	expect("environment_workers", machines("environment_workers", "lease_id"), []placement{
		{"lease-local", &local},
		{"lease-ssh", nil},
	})
}

func TestRevision184InterruptConsentRoundTripsAndRefusesRevision183(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "mj.sqlite3")
	schemaTestSaveSession(t, path, session("history", "project"))
	stampSchemaVersion(t, path, nativeConversationLogRevision)
	connection := schemaTestWriter(t, path)
	state := schemaTestState(t, connection)
	schemaTestExpectState(t, state, schemaVersion, minimumCompatibleVersion)
	schemaTestMustFail(t, state.ensureSupportedBy(nativeConversationLogRevision), "a revision-183 build")
	consent := core.SuspendConsent{Interrupt: true}
	encoded, err := json.Marshal(consent)
	if err != nil {
		t.Fatal(err)
	}
	schemaTestExec(t, connection, "UPDATE sessions SET closing_consent = ?1 WHERE session_id = 'history'", string(encoded))
	var stored string
	schemaTestRow(t, connection, "SELECT closing_consent FROM sessions WHERE session_id = 'history'", nil, &stored)
	var decoded core.SuspendConsent
	schemaTestMust(t, json.Unmarshal([]byte(stored), &decoded))
	if !reflect.DeepEqual(decoded, consent) {
		t.Fatalf("%+v", decoded)
	}
}

func TestRevision159HistoryOnlyConsentRoundTripsAndRefusesRevision158(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "mj.sqlite3")
	schemaTestSaveSession(t, path, session("history", "project"))
	stampSchemaVersion(t, path, 158)
	connection := schemaTestWriter(t, path)
	state := schemaTestState(t, connection)
	schemaTestExpectState(t, state, schemaVersion, minimumCompatibleVersion)
	if state.ensureSupportedBy(158) == nil {
		t.Fatal("revision 158 can still open the store")
	}
	consent := core.SuspendConsent{HistoryOnly: true}
	encoded, err := json.Marshal(consent)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := connection.Exec("UPDATE sessions SET closing_consent = ?1 WHERE session_id = 'history'", string(encoded)); err != nil {
		t.Fatal(err)
	}
	var stored string
	if err := connection.QueryRow("SELECT closing_consent FROM sessions WHERE session_id = 'history'").Scan(&stored); err != nil {
		t.Fatal(err)
	}
	var decoded core.SuspendConsent
	if err := json.Unmarshal([]byte(stored), &decoded); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(decoded, consent) {
		t.Fatalf("%+v", decoded)
	}
}

func TestRevision158RetiredLoginAuthorityIsCompatibleAndCascades(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "mj.sqlite3")
	schemaTestSaveSession(t, path, session("source", "project"))
	stampSchemaVersion(t, path, 157)
	upgraded := schemaTestWriter(t, path)
	state := schemaTestState(t, upgraded)
	schemaTestExpectState(t, state, schemaVersion, minimumCompatibleVersion)
	if state.ensureSupportedBy(158) == nil {
		t.Fatal("revision 158 can still open the store")
	}
	schemaTestExec(t, upgraded, "INSERT INTO pending_retired_logins VALUES ('source','move','profile','codex','store')")
	// New harness identifiers never require rebuilding this table.
	schemaTestExec(t, upgraded, "INSERT INTO pending_retired_logins VALUES ('source','future','profile','future-harness','store')")
	if _, err := upgraded.Exec("INSERT INTO pending_retired_logins VALUES ('missing','move','profile','codex','store')"); err == nil {
		t.Fatal("a row for a missing session was accepted")
	}
	if _, err := upgraded.Exec("INSERT INTO pending_retired_logins VALUES ('source',' ','profile','codex','store')"); err == nil {
		t.Fatal("a blank operation id was accepted")
	}
	schemaTestExec(t, upgraded, "DELETE FROM sessions WHERE session_id='source'")
	if count := schemaTestInt(t, upgraded, "SELECT count(*) FROM pending_retired_logins"); count != 0 {
		t.Fatalf("%d rows outlived their session", count)
	}
}

func TestRevision153BackfillsTranscriptMetadataAndRefusesRevision152(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "mj.sqlite3")
	schemaTestSaveSession(t, path, session("details", "project"))
	stampSchemaVersion(t, path, 152)
	previous := schemaTestOpen(t, path)
	before := schemaTestState(t, previous)
	schemaTestExpectState(t, before, 152, 152)
	schemaTestMust(t, before.ensureSupportedBy(152))
	ordinal := func(value int64) *int64 { return &value }
	oversizedTool := `{"kind":"tool","call":{"status":"completed","rawOutput":"` + strings.Repeat("x", 96*1024) + `"}}`
	cases := []struct {
		json    string
		ordinal *int64
		kind    string
		settled bool
	}{
		{`{"kind":"agent","chunks":[],"streaming":true}`, ordinal(10), "agent", false},
		{`{"kind":"agent","chunks":[],"streaming":false}`, ordinal(11), "agent", true},
		{`{"kind":"thought","chunks":[],"streaming":true}`, nil, "thought", false},
		{`{"kind":"tool","call":{"status":"in_progress"}}`, nil, "tool", false},
		{`{"kind":"tool","call":{}}`, nil, "tool", false},
		{`{"kind":"tool"}`, nil, "tool", false},
		{`{"kind":"tool","call":{"status":null}}`, nil, "tool", false},
		{`{"kind":"tool","call":{"status":"completed"}}`, nil, "tool", true},
		{oversizedTool, ordinal(20), "tool", true},
		{`{"kind":"terminal_output","record":{}}`, nil, "terminal_output", true},
		{"not-json", nil, "", true},
		{`["not","an","object"]`, nil, "", true},
	}
	for i, c := range cases {
		position := int64(i + 1)
		schemaTestExec(t, previous, `INSERT INTO materialized_transcript_items(
                     session_id, stable_id, position, latest_content_event_ordinal,
                     created_at_ms, last_changed_at_ms, body_json
                 ) VALUES ('details', ?1, ?2, ?3, 1, 1, ?4)`, strconv.FormatInt(position, 10), position, c.ordinal, c.json)
	}
	schemaTestMust(t, previous.Close())
	upgraded := schemaTestWriter(t, path)
	state := schemaTestState(t, upgraded)
	schemaTestExpectState(t, state, schemaVersion, minimumCompatibleVersion)
	schemaTestIncompatible(t, state.ensureSupportedBy(152), minimumCompatibleVersion)
	for i, c := range cases {
		position := int64(i + 1)
		var body, kind string
		var settled bool
		var updateOrdinal int64
		var detailOffset, detailLen sql.NullInt64
		schemaTestRow(t, upgraded, `SELECT body_json, item_kind, settled, update_ordinal, detail_offset, detail_len
                 FROM materialized_transcript_items WHERE session_id = 'details' AND position = ?1`, []any{position}, &body, &kind, &settled, &updateOrdinal, &detailOffset, &detailLen)
		expectedOrdinal := position
		if c.ordinal != nil {
			expectedOrdinal = *c.ordinal
		}
		if body != c.json || kind != c.kind || settled != c.settled || updateOrdinal != expectedOrdinal ||
			detailOffset.Valid || detailLen.Valid {
			t.Fatalf("position %d: (%q, %q, %v, %d, %v, %v)", position, body, kind, settled, updateOrdinal, detailOffset, detailLen)
		}
	}
}

func TestRevision154OnlyRetiresExactDuplicateLegacyDrafts(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "mj.sqlite3")
	for _, id := range []string{"untouched", "cleared", "saved", "deleted"} {
		schemaTestSaveSession(t, path, session(id, "project"))
	}
	stampSchemaVersion(t, path, 153)
	previous := schemaTestOpen(t, path)
	schemaTestExec(t, previous, `DELETE FROM sessions WHERE session_id = 'deleted';
             INSERT INTO detached_drafts
                (draft_id, workspace_id, session_id, source, saved_at, text, revision, recovered_at)
             VALUES
                ('orphan', 'default', 'deleted', 'terminal', '01', 'lost', NULL, NULL),
                ('cleared-legacy', 'default', 'cleared', 'terminal', '01', 'old', NULL, NULL),
                ('cleared-marker', 'default', 'cleared', 'terminal', '02', '', 3, NULL),
                ('saved-legacy', 'default', 'saved', 'terminal', '01', 'old', NULL, NULL),
                ('saved-draft', 'default', 'saved', 'terminal', '02', 'current', 2, NULL),
                ('saved-copy', 'default', 'saved', 'other terminal', '03', 'current', NULL, NULL),
                ('hidden-draft', 'default', 'saved', 'hidden terminal', '02', 'hidden', 1, '03'),
                ('hidden-legacy', 'default', 'saved', 'legacy terminal', '01', 'hidden', NULL, NULL),
                ('untouched', 'default', 'untouched', 'terminal', '02', 'unique', NULL, NULL),
                ('dup-by-time', 'default', NULL, 'terminal', '01', 'dup', NULL, NULL),
                ('dup-a', 'default', NULL, 'terminal', '02', 'dup', NULL, NULL),
                ('dup-z', 'default', NULL, 'another terminal', '02', 'dup', NULL, NULL),
                ('recovered', 'default', 'deleted', 'terminal', '01', 'old', NULL, '02');`)
	schemaTestMust(t, previous.Close())
	upgraded := schemaTestWriter(t, path)
	state := schemaTestState(t, upgraded)
	schemaTestExpectState(t, state, schemaVersion, minimumCompatibleVersion)
	schemaTestMust(t, state.ensureSupportedBy(minimumCompatibleVersion))
	rows, err := upgraded.Query("SELECT draft_id FROM detached_drafts ORDER BY draft_id")
	schemaTestMust(t, err)
	defer rows.Close()
	remaining := []string{}
	for rows.Next() {
		var id string
		schemaTestMust(t, rows.Scan(&id))
		remaining = append(remaining, id)
	}
	schemaTestMust(t, rows.Err())
	want := []string{
		"cleared-legacy",
		"cleared-marker",
		"dup-z",
		"hidden-draft",
		"hidden-legacy",
		"orphan",
		"recovered",
		"saved-draft",
		"saved-legacy",
		"untouched",
	}
	if !slices.Equal(remaining, want) {
		t.Fatalf("remaining drafts %q, want %q", remaining, want)
	}
}

func restoreV162Targets(t testing.TB, connection *Connection) {
	t.Helper()
	present, err := tableHasColumn(connection, "session_targets", "data_root")
	if err != nil {
		t.Fatal(err)
	}
	if !present {
		return
	}
	schemaTestExec(t, connection, `PRAGMA foreign_keys=OFF;
            CREATE TABLE session_targets_old (
                session_id TEXT PRIMARY KEY REFERENCES sessions(session_id) ON DELETE CASCADE,
                kind TEXT NOT NULL CHECK(kind IN ('local-bare','local-podman','local-docker','apple-container','aws-ec2','ssh-bare','ssh-podman','ssh-docker','ssh-apple-container','ssh-nitro')),
                host TEXT,resource_id TEXT,address TEXT,workspace BLOB,worker_id TEXT,workspace_storage TEXT,borrowed_from TEXT,machine_id TEXT,
                CHECK((kind='local-bare' AND workspace IS NOT NULL AND host IS NULL AND resource_id IS NULL AND address IS NULL AND worker_id IS NULL)
                OR (kind IN ('local-podman','local-docker','apple-container') AND resource_id IS NOT NULL AND host IS NULL AND address IS NULL AND workspace IS NULL AND worker_id IS NULL)
                OR (kind='aws-ec2' AND resource_id IS NOT NULL AND host IS NULL AND workspace IS NULL AND worker_id IS NULL)
                OR (kind='ssh-bare' AND host IS NOT NULL AND workspace IS NOT NULL AND resource_id IS NULL AND address IS NULL)
                OR (kind IN ('ssh-podman','ssh-docker','ssh-apple-container','ssh-nitro') AND host IS NOT NULL AND resource_id IS NOT NULL AND address IS NULL AND workspace IS NULL AND worker_id IS NULL))) STRICT;
            INSERT INTO session_targets_old SELECT session_id,kind,host,resource_id,address,workspace,worker_id,workspace_storage,borrowed_from,machine_id FROM session_targets;
            DROP TABLE session_targets; ALTER TABLE session_targets_old RENAME TO session_targets;
            CREATE TABLE environment_workers_old (
                lease_id TEXT PRIMARY KEY,environment_id TEXT NOT NULL REFERENCES environments(environment_id) ON DELETE CASCADE,
                worker_session_id TEXT NOT NULL,kind TEXT NOT NULL CHECK(kind IN ('local-bare','local-podman','local-docker','apple-container','aws-ec2','ssh-bare','ssh-podman','ssh-docker','ssh-apple-container','ssh-nitro')),
                host TEXT,resource_id TEXT,address TEXT,workspace BLOB,worker_id TEXT,workspace_storage TEXT,borrowed_from TEXT,
                target_template_id TEXT NOT NULL,runtime_json TEXT CHECK(runtime_json IS NULL OR json_valid(runtime_json)),machine_id TEXT,
                CHECK((kind='local-bare' AND workspace IS NOT NULL) OR (kind='ssh-bare' AND host IS NOT NULL AND workspace IS NOT NULL)
                OR (kind IN ('local-podman','local-docker','apple-container','aws-ec2') AND resource_id IS NOT NULL)
                OR (kind IN ('ssh-podman','ssh-docker','ssh-apple-container','ssh-nitro') AND host IS NOT NULL AND resource_id IS NOT NULL))) STRICT;
            INSERT INTO environment_workers_old SELECT lease_id,environment_id,worker_session_id,kind,host,resource_id,address,workspace,worker_id,workspace_storage,borrowed_from,target_template_id,runtime_json,machine_id FROM environment_workers;
            DROP TABLE environment_workers; ALTER TABLE environment_workers_old RENAME TO environment_workers;
            CREATE INDEX environment_worker_identity ON environment_workers(worker_session_id);
            CREATE INDEX environment_workers_environment ON environment_workers(environment_id, worker_session_id, lease_id);
            PRAGMA foreign_keys=ON;`)
}

// stampSchemaVersion rewrites a store's recorded schema version the way
// another build's migration ladder would, and forgets that this process
// verified it.
func stampSchemaVersion(t testing.TB, path string, version int64) {
	t.Helper()
	if version > schemaVersion {
		advanceTestSchema(t, path, version, version)
		return
	}
	connection := schemaTestOpen(t, path)
	if version < harnessScopedChoicesRevision {
		schemaTestExecWhenColumn(t, connection, "session_turn_selections", "model_identity", "ALTER TABLE session_turn_selections DROP COLUMN model_identity;")
		schemaTestExecWhenColumn(t, connection, "session_turn_selections", "harness_kind", "ALTER TABLE session_turn_selections DROP COLUMN harness_kind;")
		if version >= finishedPinRevision {
			schemaTestExec(t, connection, "UPDATE schema_compatibility SET minimum_compatible_version=193 WHERE singleton=1")
		}
	}
	if version < sessionNoticeWordsRevision {
		restorePre194SessionNoticeWords(t, connection)
	}
	if version < finishedPinRevision {
		restoreBeforeFinishedPin(t, connection)
	}
	if version < agentTextWatermarkRevision {
		restorePre192AgentTextWatermark(t, connection)
	}
	if version < subagentReportMarksRevision {
		restorePre191SubagentReportMarks(t, connection)
	}
	if version < reviewCheckinCardsRevision {
		restorePre190ReviewCheckinCards(t, connection)
	}
	if version < decisionCardsRevision {
		restorePre189DecisionCards(t, connection)
	}
	if version < githubQueryRevision {
		restorePre188GithubQuery(t, connection)
	}
	if version < closeKindRevision {
		restorePre186CloseKind(t, connection)
	}
	if version < commandResultsRevision {
		restorePre185MaterializedSessions(t, connection)
	}
	if version < 168 {
		schemaTestExec(t, connection, "DROP TABLE IF EXISTS mailbox_delivery_state; DROP TABLE IF EXISTS subagent_turn_handbacks;")
	}
	if version >= 85 && version < 167 {
		restoreGithubV166Schema(t, connection)
	}
	// A pre-165 store mirrors report directories with these triggers.
	if version < 165 {
		handbacks, err := tableHasColumn(connection, "subagent_handbacks", "report_dir")
		schemaTestMust(t, err)
		reports, err := tableHasColumn(connection, "environment_reports", "report_dir")
		schemaTestMust(t, err)
		if handbacks && reports {
			schemaTestExec(t, connection, `CREATE TRIGGER IF NOT EXISTS environment_report_registered
                     AFTER INSERT ON subagent_handbacks
                     WHEN NEW.report_dir IS NOT NULL BEGIN
                         INSERT OR IGNORE INTO environment_reports
                             SELECT environment_id,NEW.child_session_id,NEW.report_dir
                               FROM environment_bindings WHERE session_id=NEW.child_session_id;
                     END;
                     CREATE TRIGGER IF NOT EXISTS environment_report_updated
                     AFTER UPDATE OF report_dir ON subagent_handbacks
                     WHEN NEW.report_dir IS NOT NULL BEGIN
                         INSERT OR IGNORE INTO environment_reports
                             SELECT environment_id,NEW.child_session_id,NEW.report_dir
                               FROM environment_bindings WHERE session_id=NEW.child_session_id;
                     END;`)
		}
	}
	if version < 164 {
		schemaTestExec(t, connection, "DROP TABLE IF EXISTS session_memory_keys;")
	}
	if version < 163 {
		restoreV162Targets(t, connection)
	}
	if version < 162 {
		schemaTestExec(t, connection, "DROP TABLE IF EXISTS store_fence;")
	}
	if version < 161 {
		for _, table := range []string{"session_targets", "environment_workers"} {
			schemaTestExecWhenColumn(t, connection, table, "machine_id", "ALTER TABLE "+table+" DROP COLUMN machine_id;")
		}
	}
	if version < 158 {
		schemaTestExec(t, connection, "DROP TABLE IF EXISTS pending_retired_logins;")
	}
	if version < 157 {
		schemaTestExec(t, connection, "DROP TABLE IF EXISTS target_secret_scrub_pending;")
	}
	if version < 156 {
		for _, column := range []string{"region", "aws_profile"} {
			schemaTestExecWhenColumn(t, connection, "ec2_move_grants", column,
				fmt.Sprintf("ALTER TABLE ec2_move_grants DROP COLUMN %s;", column))
		}
	}
	if version < 153 {
		restoreGithubV166Schema(t, connection)
		restorePre153TranscriptLayout(t, connection)
	}
	if version < 146 {
		for _, column := range [][2]string{
			{"session_turn_selections", "category"},
			{"subagent_accounting", "category"},
		} {
			table, column := column[0], column[1]
			schemaTestExecWhenColumn(t, connection, table, column, fmt.Sprintf("ALTER TABLE %s DROP COLUMN %s;", table, column))
		}
	}
	if version < 145 {
		restorePre145ReviewColumns(t, connection)
	}
	if version < 137 {
		schemaTestExec(t, connection, `DROP TRIGGER IF EXISTS review_reports_session_destroyed;
                     DROP TABLE IF EXISTS review_reports;`)
	}
	if version < 135 {
		schemaTestExec(t, connection, `DROP TRIGGER IF EXISTS subagent_accounting_kind_insert; DROP TRIGGER IF EXISTS subagent_accounting_kind_update;`)
		schemaTestExecWhenColumn(t, connection, "subagent_accounting", "kind", "ALTER TABLE subagent_accounting DROP COLUMN kind;")
	}
	if version < 134 {
		schemaTestExec(t, connection, "DROP TABLE IF EXISTS session_create_intents;")
	}
	if version < 133 {
		schemaTestExecWhenColumn(t, connection, "session_moves", "close_requested_operation_id", `DROP TRIGGER IF EXISTS invalidate_move_close_intent; ALTER TABLE session_moves DROP COLUMN close_requested_operation_id;`)
	}
	if version < 132 {
		for _, column := range []string{"container_cpus", "container_memory"} {
			if !schemaTestHasColumn(t, connection, "sessions", column) {
				schemaTestExec(t, connection, fmt.Sprintf("ALTER TABLE sessions ADD COLUMN %s TEXT;", column))
			}
		}
	}
	if version < 131 {
		schemaTestExecWhenColumn(t, connection, "sessions", "dismissed_failure_json", `DROP TRIGGER IF EXISTS clear_dismissed_failure; ALTER TABLE sessions DROP COLUMN dismissed_failure_json; ALTER TABLE sessions DROP COLUMN failure_generation;`)
	}
	if version < 129 {
		schemaTestExecWhenColumn(t, connection, "sessions", "notifications_ignored", `ALTER TABLE sessions DROP COLUMN notifications_ignored;`)
	}
	if version < 122 {
		dropEnvironmentSchema(t, connection)
	}
	if version < 111 {
		schemaTestExec(t, connection, `ALTER TABLE sessions DROP COLUMN oracle_choice;
                ALTER TABLE sessions DROP COLUMN oracle;
                DROP TABLE IF EXISTS oracle_preference;`)
	}
	if version < 86 {
		schemaTestExec(t, connection, "DROP TABLE IF EXISTS mailbox_reset_frontiers;")
	}
	if version < 67 {
		schemaTestExec(t, connection, `DROP TABLE IF EXISTS operator_away_requests; DROP TABLE IF EXISTS operator_away_workers; DROP TABLE IF EXISTS operator_away; DROP TABLE IF EXISTS subagent_accounting; DROP TABLE IF EXISTS session_turn_selections; PRAGMA writable_schema=ON; UPDATE sqlite_schema SET sql=replace(sql, '''startup-cleanup'',', '') WHERE type='table' AND name='sessions'; PRAGMA writable_schema=RESET;`)
	}
	if version < 85 {
		restoreGithubV84Schema(t, connection)
	}
	if version < 99 {
		schemaTestExec(t, connection, `DROP TABLE IF EXISTS operator_away_requests; DROP TABLE IF EXISTS operator_away_workers; DROP TABLE IF EXISTS operator_away;`)
		schemaTestExecWhenColumn(t, connection, "materialized_sessions", "operator_away_event_frontier", `ALTER TABLE materialized_sessions DROP COLUMN operator_away_event_frontier;`)
	}
	if version < 100 {
		schemaTestExec(t, connection, `DROP TRIGGER IF EXISTS startup_steps_session_deleted;`)
	}
	if version < 101 {
		restorePre101SubagentPreference(t, connection)
	}
	if version < 102 {
		schemaTestExec(t, connection, `ALTER TABLE session_restart_intents DROP COLUMN handoff_json;`)
	}
	if version < 103 {
		schemaTestExec(t, connection, "DROP TABLE IF EXISTS quota_history;")
	}
	restoreReviewStateSchema(t, connection, version)
	// Historical fixtures must remove columns introduced by later revisions.
	if version < 94 {
		schemaTestExecWhenColumn(t, connection, "materialized_sessions", "input_required_event_frontier", `ALTER TABLE materialized_sessions DROP COLUMN input_required_event_frontier;`)
	}
	if version < 89 {
		schemaTestExecWhenColumn(t, connection, "session_restart_intents", "automatic", `ALTER TABLE session_restart_intents DROP COLUMN automatic; ALTER TABLE session_restart_intents DROP COLUMN container_upgrade_json;`)
	}
	if version < 91 {
		schemaTestExecWhenColumn(t, connection, "session_restart_intents", "container_upgrade_json", `ALTER TABLE session_restart_intents DROP COLUMN container_upgrade_json;`)
	}
	if version < 84 {
		schemaTestExecWhenColumn(t, connection, "subagent_sessions", "notification_epoch", `ALTER TABLE subagent_sessions DROP COLUMN notification_epoch;`)
	}
	if version < 76 {
		schemaTestExecWhenColumn(t, connection, "mailbox_outbox", "failure", "ALTER TABLE mailbox_outbox DROP COLUMN failure;")
	}
	if version < 93 {
		schemaTestExecWhenColumn(t, connection, "session_turn_selections", "profile", `ALTER TABLE session_turn_selections DROP COLUMN profile;`)
	}
	schemaTestExec(t, connection, fmt.Sprintf("PRAGMA user_version = %d;", version))
	schemaTestExec(t, connection, "DELETE FROM schema_migrations WHERE version > ?1", version)
	if version >= compatibilityMetadataVersion {
		schemaTestExec(t, connection, `UPDATE schema_compatibility SET minimum_compatible_version=min(minimum_compatible_version, ?1)`, version)
	}
	// Rewinding before the brief-writer fence restores the historical
	// floor, including compatible revisions 133 through 135.
	if 132 <= version && version < 136 {
		schemaTestExec(t, connection, `UPDATE schema_compatibility SET minimum_compatible_version=132 WHERE singleton=1`)
	}
	if 137 <= version && version < 142 {
		schemaTestExec(t, connection, `UPDATE schema_compatibility SET minimum_compatible_version=137 WHERE singleton=1`)
	}
	if version == 30 {
		schemaTestExec(t, connection, `UPDATE schema_compatibility SET minimum_compatible_version = 30 WHERE singleton = 1`)
	}
	if version == 69 || version == 70 {
		schemaTestExec(t, connection, `UPDATE schema_compatibility SET minimum_compatible_version=69 WHERE singleton=1`)
	}
	schemaTestMust(t, connection.Close())
}

func TestNativeAgentsAndUnstructuredInputRaiseTheStoreCompatibilityFloor(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "mj.sqlite3")
	connection := schemaTestWriter(t, path)
	restoreGithubV166Schema(t, connection)
	restorePre153TranscriptLayout(t, connection)
	restoreGithubV84Schema(t, connection)
	restorePre101SubagentPreference(t, connection)
	restoreReviewStateSchema(t, connection, 38)
	schemaTestExec(t, connection, `BEGIN IMMEDIATE;
             DROP TABLE quota_reset_cache;
             DROP TABLE native_agent_transcript;
             DROP TABLE native_agents;
             DROP TABLE native_agent_replay;
             DROP TRIGGER IF EXISTS temp.mj_observe_materialized_sessions_UPDATE; ALTER TABLE materialized_sessions DROP COLUMN last_command_result_json; ALTER TABLE sessions DROP COLUMN close_kind; DELETE FROM schema_migrations WHERE version >= 39;
             UPDATE schema_compatibility SET minimum_compatible_version = 32;
             DROP TABLE IF EXISTS operator_away_requests; DROP TABLE IF EXISTS operator_away_workers; DROP TABLE IF EXISTS operator_away; DROP TABLE IF EXISTS subagent_accounting; DROP TABLE IF EXISTS session_turn_selections; ALTER TABLE subagent_sessions DROP COLUMN notification_epoch; ALTER TABLE session_restart_intents DROP COLUMN automatic; ALTER TABLE session_restart_intents DROP COLUMN container_upgrade_json; ALTER TABLE mailbox_outbox DROP COLUMN failure; PRAGMA writable_schema=ON; UPDATE sqlite_schema SET sql=replace(sql, '''startup-cleanup'',', '') WHERE type='table' AND name='sessions'; PRAGMA writable_schema=RESET; PRAGMA user_version = 38;
             COMMIT;`)
	schemaTestMust(t, migrateSchema(connection, nil))
	state := schemaTestState(t, connection)
	schemaTestExpectState(t, state, schemaVersion, minimumCompatibleVersion)
	turnID := uint64(1)
	event := core.ApiEventDataInputRequired{Request: nil, TurnID: &turnID}
	encoded, err := core.MarshalApiEventData(event)
	schemaTestMust(t, err)
	var envelope struct {
		Data json.RawMessage `json:"data"`
	}
	schemaTestMust(t, json.Unmarshal(encoded, &envelope))
	// A legacy reader requires the structured request.
	var legacy struct {
		Request *json.RawMessage `json:"request"`
	}
	schemaTestMust(t, json.Unmarshal(envelope.Data, &legacy))
	var request core.ElicitationRequest
	if legacy.Request != nil && json.Unmarshal(*legacy.Request, &request) == nil {
		t.Fatal("a legacy reader decoded an input event without a request")
	}
}

func TestNativeUseArchiveMigrationFencesRevision145(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "mj.sqlite3")
	schemaTestMust(t, schemaTestWriter(t, path).Close())

	stampSchemaVersion(t, path, 145)
	previous := schemaTestState(t, schemaTestOpen(t, path))
	schemaTestExpectState(t, previous, 145, 145)
	schemaTestMust(t, previous.ensureSupportedBy(145))

	upgraded := schemaTestWriter(t, path)
	schema := schemaTestState(t, upgraded)
	schemaTestExpectState(t, schema, schemaVersion, minimumCompatibleVersion)
	reason := schemaTestMismatch(t, schema.ensureSupportedBy(145)).Reason
	if incompatible, ok := reason.(core.StoreSchemaMismatchReasonIncompatible); !ok || incompatible.MinimumCompatible < 146 {
		t.Fatalf("reason %#v", reason)
	}
}

func TestMoveCloseIntentMigrationPreservesOlderColumnWrites(t *testing.T) {
	const name = "TestMoveCloseIntentMigrationPreservesOlderColumnWrites"
	const child = "MJ_TEST_MOVE_CLOSE_MIGRATION"
	if _, ok := os.LookupEnv(child); !ok {
		directory := t.TempDir()
		targets.NewIsolatedTest(targets.TestName("store::database::schema::reader_tests", name)).
			IsolatedStore(directory).
			Env(child, "1").
			Run()
		return
	}
	path := filepath.Join(core.CurrentDataLayout().Root(), "move-close-compat.sqlite3")
	for _, id := range []string{"source", "later"} {
		schemaTestSaveSession(t, path, session(id, "project"))
	}
	stampSchemaVersion(t, path, 132)
	// Exact explicit-column UPSERT a revision-132 writer issues. It still
	// preserves the later column mechanically; revision 134 refuses such
	// a writer outright because it cannot record finished review output.
	olderWrite := func(connection *Connection, sessionID string, operation string) {
		t.Helper()
		operationJSON := schemaTestJSON(t, map[string]any{"operation_id": operation, "cancellation_requested": true})
		schemaTestExec(t, connection, `INSERT INTO session_moves(session_id, operation_id, operation_json,source_environment_id)
                VALUES (?1,?2,?3,(SELECT environment_id FROM environment_bindings WHERE session_id=?1))
                ON CONFLICT(session_id) DO UPDATE SET source_environment_id=CASE WHEN session_moves.operation_id=excluded.operation_id THEN session_moves.source_environment_id ELSE excluded.source_environment_id END,
                operation_id=excluded.operation_id,
                operation_json=CASE WHEN session_moves.operation_id=excluded.operation_id AND json_extract(session_moves.operation_json, '$.cancellation_requested')=1
                    THEN json_set(excluded.operation_json, '$.cancellation_requested', json('true')) ELSE excluded.operation_json END`, sessionID, operation, operationJSON)
	}
	old := schemaTestOpen(t, path)
	olderWrite(old, "source", "old-move")
	schemaTestExec(t, old, `CREATE TRIGGER reject_close_migration BEFORE INSERT ON schema_migrations WHEN NEW.version=133 BEGIN SELECT RAISE(ABORT,'injected migration failure'); END;`)
	schemaTestMustFail(t, migrateSchema(old, nil), "the interrupted migration")
	schemaTestExpectState(t, schemaTestState(t, old), 132, 132)
	if schemaTestHasColumn(t, old, "session_moves", "close_requested_operation_id") {
		t.Fatal("the interrupted migration added the close intent")
	}
	schemaTestExec(t, old, "DROP TRIGGER reject_close_migration")
	schemaTestMust(t, old.Close())
	writer := schemaTestWriter(t, path)
	schema := schemaTestState(t, writer)
	if schema.revision != schemaVersion {
		t.Fatalf("revision %d", schema.revision)
	}
	// The later fences refuse older daemons; the column preservation
	// checks below still exercise revision-132 SQL.
	if schemaTestFloor(schema) != minimumCompatibleVersion {
		t.Fatalf("floor %d", schemaTestFloor(schema))
	}
	schemaTestMustFail(t, schema.ensureSupportedBy(132), "a revision-132 build")
	schemaTestMust(t, schema.ensureSupportedBy(minimumCompatibleVersion))
	intent := func(sessionID string) *string {
		return schemaTestOptionalText(t, writer, `SELECT close_requested_operation_id FROM session_moves WHERE session_id=?1`, sessionID)
	}
	expectIntent := func(sessionID string, expected *string) {
		t.Helper()
		if got := intent(sessionID); !reflect.DeepEqual(got, expected) {
			t.Fatalf("%s close intent %v, want %v", sessionID, got, expected)
		}
	}
	oldMove := "old-move"
	expectIntent("source", nil)
	schemaTestExec(t, writer, `UPDATE session_moves SET close_requested_operation_id=operation_id WHERE session_id='source'`)
	olderWrite(writer, "source", "old-move")
	schemaTestExec(t, writer, `UPDATE session_moves SET operation_json=json_set(operation_json,'$.cancellation_requested',json('true')), source_environment_id=source_environment_id WHERE session_id='source'`)
	expectIntent("source", &oldMove)
	olderWrite(writer, "later", "inserted-move")
	expectIntent("later", nil)
	olderWrite(writer, "source", "new-move")
	expectIntent("source", nil)
	schemaTestExec(t, writer, `UPDATE session_moves SET close_requested_operation_id='old-move' WHERE session_id='source'`)
	if schemaTestBool(t, writer, `SELECT close_requested_operation_id=operation_id FROM session_moves WHERE session_id='source'`) {
		t.Fatal("a stale close intent matches the new operation")
	}
	schemaTestExec(t, writer, `UPDATE session_moves SET close_requested_operation_id=operation_id WHERE session_id='source'`)
	// Older retry code reuses the operation ID, but explicitly resetting
	// cancellation invalidates the previous request in the same transaction.
	schemaTestExec(t, writer, `UPDATE session_moves SET operation_json=json_set(operation_json,'$.cancellation_requested',json('false')) WHERE session_id='source'`)
	expectIntent("source", nil)
}

func TestSessionMirrorMigrationPreservesOlderWrites(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "store.sqlite")
	record := session("mirror-migration", "project")
	schemaTestSaveSession(t, path, record)
	connection := schemaTestOpen(t, path)
	schemaTestExec(t, connection, "DROP TABLE session_mirrors")
	schemaTestMust(t, connection.Close())
	stampSchemaVersion(t, path, 171)
	connection = schemaTestWriter(t, path)
	schemaTestMustFail(t, schemaTestState(t, connection).ensureSupportedBy(171), "a revision-171 build")
	schemaTestExec(t, connection, "INSERT INTO session_mirrors VALUES ('mirror-migration', 1, 2, 'now', 'build', '{}')")
	schemaTestExec(t, connection, "UPDATE sessions SET title='old writer' WHERE session_id='mirror-migration'")
	if title := schemaTestText(t, connection, "SELECT title FROM sessions WHERE session_id='mirror-migration'"); title != "old writer" {
		t.Fatalf("title %q", title)
	}
	if build := schemaTestText(t, connection, "SELECT build_dir FROM session_mirrors WHERE session_id='mirror-migration'"); build != "build" {
		t.Fatalf("build %q", build)
	}
}

func TestMailboxResetMigrationSeedsExistingFrontiersAndPreservesCompatibility(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "mj.sqlite3")
	record := session("mailbox-upgrade", "project")
	schemaTestSaveSession(t, path, record)
	stampSchemaVersion(t, path, 85)
	connection := schemaTestOpen(t, path)
	schemaTestExec(t, connection, `UPDATE materialized_sessions SET applied_event_ordinal=42 WHERE session_id=?1`, record.ID)
	schemaTestMust(t, connection.Close())
	connection = schemaTestWriter(t, path)
	schemaTestMust(t, schemaTestState(t, connection).ensureSupportedBy(minimumCompatibleVersion))
	frontier := schemaTestInt(t, connection, `SELECT through_ordinal FROM mailbox_reset_frontiers WHERE session_id=?1`, record.ID)
	if frontier != 42 {
		t.Fatalf("frontier %d", frontier)
	}
	schemaTestMust(t, connection.Close())
	schemaTestSaveSession(t, path, record)
	connection = schemaTestWriter(t, path)
	if preserved := schemaTestInt(t, connection, `SELECT through_ordinal FROM mailbox_reset_frontiers WHERE session_id=?1`, record.ID); preserved != frontier {
		t.Fatalf("preserved %d", preserved)
	}
	schemaTestExec(t, connection, "DELETE FROM sessions WHERE session_id=?1", record.ID)
	if schemaTestExists(t, connection, `SELECT 1 FROM mailbox_reset_frontiers WHERE session_id=?1`, record.ID) {
		t.Fatal("the frontier outlived its session")
	}
}

func TestPromptHistoryKeepsTopLevelPromptsAndItsIndexFollowsPreviousWriters(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "mj.sqlite3")
	connection := schemaTestWriter(t, path)
	restoreGithubV166Schema(t, connection)
	restorePre153TranscriptLayout(t, connection)
	dropEnvironmentSchema(t, connection)
	// Rewind to revision 115, then store what a revision-115 build kept:
	// a top-level prompt, a child's spawn instructions and a destroyed
	// session's prompt.
	restorePre116PromptHistory(t, connection, 115)
	schemaTestExec(t, connection, `ALTER TABLE sessions DROP COLUMN no_github_credentials;
                 DROP TRIGGER IF EXISTS temp.mj_observe_materialized_sessions_UPDATE; ALTER TABLE materialized_sessions DROP COLUMN last_command_result_json; ALTER TABLE sessions DROP COLUMN close_kind; DELETE FROM schema_migrations WHERE version >= 116;
                 UPDATE schema_compatibility SET minimum_compatible_version = 114;
                 PRAGMA user_version = 115;`)
	sessionSQL := func(id string) string {
		return `INSERT INTO session_contexts(session_id, bundle_id, created_at)
                     VALUES ('` + id + `', 'project', 'now');
                 INSERT INTO sessions(session_id, title, harness_kind, last_profile,
                                      target_template_id, state, updated_at)
                     VALUES ('` + id + `', '` + id + `', 'codex', 'codex', 'local', 'error', 'now');`
	}
	prompt := func(id string, ordinal int64, text string) string {
		return fmt.Sprintf(`INSERT INTO prompt_history(session_id, event_ordinal, submitted_at, text)
                     VALUES ('%s', %d, 'now', '%s');`, id, ordinal, text)
	}
	schemaTestExec(t, connection, fmt.Sprintf(`%s%s%s
                 INSERT INTO subagent_sessions(child_session_id, parent_session_id,
                                               request_key, record_json)
                     VALUES ('child', 'top', 'child', '{}');
                 INSERT INTO session_contexts(session_id, bundle_id, created_at)
                     VALUES ('destroyed', 'project', 'now');
                 %s%s%s`,
		sessionSQL("top"),
		sessionSQL("child"),
		sessionSQL("other"),
		prompt("top", 1, "Fix the Parser"),
		prompt("child", 1, "parser instructions for a child"),
		prompt("destroyed", 1, "parser prompt of a destroyed session"),
	))
	schemaTestMust(t, connection.Close())

	connection = schemaTestWriter(t, path)
	state := schemaTestState(t, connection)
	if state.revision != schemaVersion {
		t.Fatalf("revision %d", state.revision)
	}
	if err := state.ensureSupportedBy(minimumCompatibleVersion); err != nil {
		t.Fatalf("the store is readable at the compatibility floor: %v", err)
	}
	matching := func(query string) []string {
		return schemaTestTexts(t, connection, `SELECT p.text FROM prompt_history_text f
                     JOIN prompt_history p ON p.history_id = f.rowid
                     WHERE prompt_history_text MATCH ?1 ORDER BY f.rowid`, query)
	}
	stored := func() int64 {
		return schemaTestInt(t, connection, "SELECT count(*) FROM prompt_history")
	}
	expectMatching := func(query string, expected ...string) {
		t.Helper()
		if found := matching(query); !slices.Equal(found, expected) {
			t.Fatalf("%s matched %v, want %v", query, found, expected)
		}
	}
	expectMatching(`"the parser"`, "Fix the Parser")
	if count := stored(); count != 1 {
		t.Fatalf("child and destroyed-session prompts are deleted: %d", count)
	}

	// The writes a revision-115 build makes, in plain SQL.
	schemaTestExec(t, connection, fmt.Sprintf(`%s%s
                 UPDATE prompt_history SET text = 'renamed prompt'
                     WHERE session_id = 'top' AND event_ordinal = 1;`,
		prompt("child", 2, "parser follow-up for a child"),
		prompt("top", 2, "parser follow-up"),
	))
	expectMatching(`"parser"`, "parser follow-up")
	expectMatching(`"renamed"`, "renamed prompt")
	if count := stored(); count != 2 {
		t.Fatalf("a child's prompt is never stored: %d", count)
	}

	// A prompt stored before its session became a child goes when it does.
	schemaTestExec(t, connection, fmt.Sprintf(`%s%s
                 INSERT INTO subagent_sessions(child_session_id, parent_session_id,
                                               request_key, record_json)
                     VALUES ('late', 'top', 'late', '{}');`,
		sessionSQL("late"),
		prompt("late", 1, "parser instructions stored early"),
	))
	expectMatching(`"parser"`, "parser follow-up")

	// Destroying a session removes its prompts and their index entries.
	schemaTestExec(t, connection, fmt.Sprintf(`%s
                 DELETE FROM sessions WHERE session_id = 'other';`,
		prompt("other", 1, "parser prompt of another session"),
	))
	expectMatching(`"parser"`, "parser follow-up")
	if count := stored(); count != 2 {
		t.Fatalf("stored %d", count)
	}
	// Hard-won: a58ad7eb8: a stale chat's abandoned prompt was stored after its session was destroyed
	schemaTestExec(t, connection, prompt("other", 2, "parser prompt after destroy")+
		prompt("destroyed", 2, "parser prompt with only a context"))
	if count := stored(); count != 2 {
		t.Fatalf("a destroyed session's prompt is not stored: %d", count)
	}
	if _, err := connection.Exec(`INSERT INTO prompt_history_text(prompt_history_text) VALUES ('integrity-check')`); err != nil {
		t.Fatalf("the index agrees with prompt_history: %v", err)
	}
}

func TestStoppedTargetlessSessionsLoseTheirWorkerRestartIntentsAndOthersKeepThem(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "mj.sqlite3")
	connection := schemaTestWriter(t, path)
	restoreGithubV166Schema(t, connection)
	restorePre153TranscriptLayout(t, connection)
	dropEnvironmentSchema(t, connection)
	// Rewind to revision 116 and store what a revision-116 build left:
	// intents of a closed child, of a stopped session that still names a
	// container, of a failed child and of a live session.
	schemaTestExec(t, connection, `ALTER TABLE sessions DROP COLUMN no_github_credentials;
                 DROP TRIGGER IF EXISTS temp.mj_observe_materialized_sessions_UPDATE; ALTER TABLE materialized_sessions DROP COLUMN last_command_result_json; ALTER TABLE sessions DROP COLUMN close_kind; DELETE FROM schema_migrations WHERE version >= 117;
                 UPDATE schema_compatibility SET minimum_compatible_version = 114;
                 PRAGMA user_version = 116;`)
	for _, c := range []struct {
		id, state, phase string
		target           bool
	}{
		{"closed-child", "stopped", "swapping", false},
		{"kept-container", "stopped", "awaiting_readiness", true},
		{"failed-child", "error", "awaiting_readiness", false},
		{"live", "running", "swapping", false},
	} {
		id, state, phase := c.id, c.state, c.phase
		schemaTestExec(t, connection, `INSERT INTO session_contexts(session_id, bundle_id, created_at)
                         VALUES ('`+id+`', 'project', 'now');
                     INSERT INTO sessions(session_id, title, harness_kind, last_profile,
                                          target_template_id, state, updated_at)
                         VALUES ('`+id+`', '`+id+`', 'codex', 'codex', 'local', '`+state+`', 'now');
                     INSERT INTO worker_restart_intents(session_id, operation_id, target_json,
                                                        desired_build, phase)
                         VALUES ('`+id+`', 'op-`+id+`', '{}', '', '`+phase+`');`)
		if c.target {
			schemaTestExec(t, connection, `INSERT INTO session_targets(session_id, kind, resource_id)
                         VALUES (?1, 'local-podman', 'container')`, id)
		}
	}
	schemaTestMust(t, connection.Close())

	connection = schemaTestWriter(t, path)
	state := schemaTestState(t, connection)
	if state.revision != schemaVersion {
		t.Fatalf("revision %d", state.revision)
	}
	if err := state.ensureSupportedBy(minimumCompatibleVersion); err != nil {
		t.Fatalf("a revision-116 build still reads and writes the store: %v", err)
	}
	if remaining := schemaTestTexts(t, connection, `SELECT session_id FROM worker_restart_intents ORDER BY session_id`); !slices.Equal(remaining, []string{"failed-child", "kept-container", "live"}) {
		t.Fatalf("remaining %v", remaining)
	}
}

func TestTurnProfileMigrationBackfillsLiveSessionsAndStaysCompatible(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "mj.sqlite3")
	for _, c := range [][2]string{{"kept", "codex2"}, {"destroyed", "codex"}} {
		record := session(c[0], "project")
		record.LastProfile = c[1]
		schemaTestSaveSession(t, path, record)
	}
	stampSchemaVersion(t, path, 92)
	old := schemaTestOpen(t, path)
	schemaTestExec(t, old, `INSERT INTO session_turn_selections(session_id,command_id,model,effort)
                 VALUES ('kept','one','sol','high'),('destroyed','one','luna','low');
             DELETE FROM sessions WHERE session_id='destroyed';`)
	schemaTestMust(t, old.Close())
	boundary := schemaTestOpen(t, path)
	schemaTestExec(t, boundary, `CREATE TRIGGER released_boundary BEFORE INSERT ON schema_migrations WHEN NEW.version=95 BEGIN SELECT RAISE(ABORT,'released boundary'); END;`)
	schemaTestMustFail(t, migrateSchema(boundary, nil), "the migration to the boundary")
	schemaTestExec(t, boundary, "ROLLBACK")
	upgraded := boundary
	state := schemaTestState(t, upgraded)
	if state.revision != 94 {
		t.Fatalf("revision %d", state.revision)
	}
	schemaTestMust(t, state.ensureSupportedBy(92))
	// A revision-92 daemon names its columns and leaves the profile unknown.
	schemaTestExec(t, upgraded, `INSERT INTO session_turn_selections(session_id,command_id,model,effort)
                 VALUES ('kept','two','sol','high');`)
	rows, err := upgraded.Query(`SELECT session_id, command_id, profile FROM session_turn_selections ORDER BY 1, 2`)
	schemaTestMust(t, err)
	type selection struct {
		session, command string
		profile          sql.NullString
	}
	profiles := []selection{}
	for rows.Next() {
		var row selection
		schemaTestMust(t, rows.Scan(&row.session, &row.command, &row.profile))
		profiles = append(profiles, row)
	}
	schemaTestMust(t, errors.Join(rows.Err(), rows.Close()))
	expected := []selection{
		{"destroyed", "one", sql.NullString{}},
		{"kept", "one", sql.NullString{String: "codex2", Valid: true}},
		{"kept", "two", sql.NullString{}},
	}
	if !reflect.DeepEqual(profiles, expected) {
		t.Fatalf("profiles %v", profiles)
	}
}

func TestAFailedBaselineLeavesAnEmptyStoreThatARetryCreates(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "mj.sqlite3")
	connection := schemaTestOpen(t, path)
	// A table the baseline also creates makes its batch fail part way.
	schemaTestExec(t, connection, "CREATE TABLE workspaces(conflict TEXT)")

	err := migrateSchema(connection, nil)

	if err == nil || !strings.Contains(err.Error(), "create baseline database schema") {
		t.Fatalf("migration error %v", err)
	}
	if !isAutocommit(connection) {
		t.Fatal("the failed baseline left a transaction open")
	}
	if revision := schemaTestState(t, connection).revision; revision != 0 {
		t.Fatalf("revision %d", revision)
	}
	if tables := schemaTestInt(t, connection, `SELECT count(*) FROM sqlite_schema WHERE type = 'table'`); tables != 1 {
		t.Fatalf("only the conflicting table remains: %d", tables)
	}

	schemaTestExec(t, connection, "DROP TABLE workspaces")
	schemaTestMust(t, connection.Close())
	writer := schemaTestWriter(t, path)
	schemaTestExpectState(t, schemaTestState(t, writer), schemaVersion, minimumCompatibleVersion)
}

func TestQuestionFrontierMigrationIsAtomicAndPreservedByPreviousWriters(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "question-frontier.sqlite")
	schemaTestSaveSession(t, path, session("child", "project"))
	connection := schemaTestOpen(t, path)
	schemaTestExec(t, connection, `UPDATE materialized_sessions SET applied_event_ordinal=7 WHERE session_id='child'`)
	schemaTestMust(t, connection.Close())
	stampSchemaVersion(t, path, 92)
	connection = schemaTestOpen(t, path)
	schemaTestExec(t, connection, `CREATE TRIGGER stop_question_migration BEFORE INSERT ON schema_migrations WHEN NEW.version=94 BEGIN SELECT RAISE(ABORT,'question frontier fixture'); END;`)
	schemaTestMustFail(t, migrateSchema(connection, nil), "the interrupted migration")
	schemaTestExec(t, connection, "ROLLBACK; DROP TRIGGER stop_question_migration;")
	if schemaTestHasColumn(t, connection, "materialized_sessions", "input_required_event_frontier") {
		t.Fatal("the interrupted migration added the frontier")
	}
	if revision := schemaTestState(t, connection).revision; revision != 93 {
		t.Fatalf("revision %d", revision)
	}
	schemaTestExec(t, connection, `CREATE TRIGGER released_boundary BEFORE INSERT ON schema_migrations WHEN NEW.version=95 BEGIN SELECT RAISE(ABORT,'released boundary'); END;`)
	schemaTestMustFail(t, migrateSchema(connection, nil), "the migration to the boundary")
	schemaTestExec(t, connection, "ROLLBACK")
	state := schemaTestState(t, connection)
	schemaTestExpectState(t, state, 94, 92)
	schemaTestMust(t, state.ensureSupportedBy(92))
	// The old writer names only the old projection columns. Its update
	// must not erase the new build's already-delivered question frontier.
	schemaTestExec(t, connection, `UPDATE materialized_sessions SET applied_event_ordinal=2, pending_elicitations_json='[]' WHERE session_id='child'`)
	if frontier := schemaTestInt(t, connection, `SELECT input_required_event_frontier FROM materialized_sessions WHERE session_id='child'`); frontier != 7 {
		t.Fatalf("frontier %d", frontier)
	}
}

func TestClosingConsentMigrationPersistsConsentAndRefusesRevision146(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "mj.sqlite3")
	func() {
		connection := schemaTestWriter(t, path)
		defer connection.Close()
		restoreGithubV166Schema(t, connection)
		restorePre153TranscriptLayout(t, connection)
		schemaTestExec(t, connection, `ALTER TABLE sessions DROP COLUMN closing_consent;
                     UPDATE schema_compatibility SET minimum_compatible_version = 146 WHERE singleton = 1;
                     DROP TRIGGER IF EXISTS temp.mj_observe_materialized_sessions_UPDATE; ALTER TABLE materialized_sessions DROP COLUMN last_command_result_json; ALTER TABLE sessions DROP COLUMN close_kind; DELETE FROM schema_migrations WHERE version >= 147;
                     PRAGMA user_version = 146;`)
	}()
	connection := schemaTestWriter(t, path)
	if !schemaTestHasColumn(t, connection, "sessions", "closing_consent") {
		t.Fatal("migration 147 must add sessions.closing_consent")
	}
	state := schemaTestState(t, connection)
	schemaTestExpectState(t, state, schemaVersion, minimumCompatibleVersion)
	schemaTestIncompatible(t, state.ensureSupportedBy(146), minimumCompatibleVersion)
}

func TestHostSnapshotCacheMigration148CreatesTable(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "mj.sqlite3")
	func() {
		connection := schemaTestWriter(t, path)
		defer connection.Close()
		restoreGithubV166Schema(t, connection)
		restorePre153TranscriptLayout(t, connection)
		schemaTestExec(t, connection, `DROP TABLE host_snapshot_cache;
                     UPDATE schema_compatibility SET minimum_compatible_version = 147 WHERE singleton = 1;
                     DROP TRIGGER IF EXISTS temp.mj_observe_materialized_sessions_UPDATE; ALTER TABLE materialized_sessions DROP COLUMN last_command_result_json; ALTER TABLE sessions DROP COLUMN close_kind; DELETE FROM schema_migrations WHERE version >= 148;
                     PRAGMA user_version = 147;`)
	}()
	connection := schemaTestWriter(t, path)
	if !schemaTestBool(t, connection, `SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = 'host_snapshot_cache')`) {
		t.Fatal("migration 148 must create host_snapshot_cache")
	}
	state := schemaTestState(t, connection)
	schemaTestExpectState(t, state, schemaVersion, minimumCompatibleVersion)
}

func TestMoveOriginDeltaMigration149AddsGrantsAndRefusesRevision148(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "mj.sqlite3")
	func() {
		connection := schemaTestWriter(t, path)
		defer connection.Close()
		restoreGithubV166Schema(t, connection)
		restorePre153TranscriptLayout(t, connection)
		schemaTestExec(t, connection, `DROP TABLE ec2_move_grants;
                     DROP TABLE daemon_instance_metadata;
                     UPDATE schema_compatibility SET minimum_compatible_version = 147 WHERE singleton = 1;
                     DROP TRIGGER IF EXISTS temp.mj_observe_materialized_sessions_UPDATE; ALTER TABLE materialized_sessions DROP COLUMN last_command_result_json; ALTER TABLE sessions DROP COLUMN close_kind; DELETE FROM schema_migrations WHERE version >= 149;
                     PRAGMA user_version = 148;`)
	}()
	connection := schemaTestWriter(t, path)
	if grants := schemaTestInt(t, connection, `SELECT count(*) FROM sqlite_master WHERE type='table' AND name='ec2_move_grants'`); grants != 1 {
		t.Fatalf("migration 149 must create ec2_move_grants: %d", grants)
	}
	if metadata := schemaTestInt(t, connection, `SELECT count(*) FROM sqlite_master WHERE type='table' AND name='daemon_instance_metadata'`); metadata != 1 {
		t.Fatalf("migration 149 must create daemon_instance_metadata: %d", metadata)
	}
	state := schemaTestState(t, connection)
	schemaTestExpectState(t, state, schemaVersion, minimumCompatibleVersion)
	schemaTestIncompatible(t, state.ensureSupportedBy(148), minimumCompatibleVersion)
}

func schemaTestPragma(t testing.TB, connection *Connection, name string) int64 {
	t.Helper()
	var value int64
	if err := connection.QueryRow("PRAGMA " + name).Scan(&value); err != nil {
		t.Fatalf("PRAGMA %s: %v", name, err)
	}
	return value
}

func TestMigrationTuningGuardRestoresPragmasOnSuccessAndAbortedMigration(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "mj.sqlite3")
	connection := schemaTestWriter(t, path)
	expectedCache := schemaTestPragma(t, connection, "cache_size")
	expectedTemp := schemaTestPragma(t, connection, "temp_store")
	expectedMmap := schemaTestPragma(t, connection, "mmap_size")
	expectedThreads := schemaTestPragma(t, connection, "threads")
	expectedSync := schemaTestPragma(t, connection, "synchronous")
	if expectedSync != 2 {
		t.Fatalf("open_writer starts with synchronous=%d, want FULL", expectedSync)
	}

	restoreGithubV166Schema(t, connection)
	// Rewind to revision 154 and abort inside its transaction; the release
	// must restore cache/mmap/threads while in-transaction.
	schemaTestExec(t, connection, `ALTER TABLE sessions DROP COLUMN staged_aws_profile;
             ALTER TABLE worker_restart_intents DROP COLUMN staged_aws_profile;
             DROP TRIGGER IF EXISTS temp.mj_observe_materialized_sessions_UPDATE; ALTER TABLE materialized_sessions DROP COLUMN last_command_result_json; ALTER TABLE sessions DROP COLUMN close_kind; DELETE FROM schema_migrations WHERE version >= 155;
             UPDATE schema_compatibility SET minimum_compatible_version = 153 WHERE singleton = 1;
             PRAGMA user_version = 154;
             CREATE TRIGGER abort_v155 BEFORE INSERT ON schema_migrations WHEN NEW.version = 155
                 BEGIN SELECT RAISE(ABORT, 'injected failure'); END;`)
	if err := migrateSchema(connection, nil); err == nil {
		t.Fatal("the injected failure did not fail the migration")
	}
	if !isAutocommit(connection) {
		schemaTestExec(t, connection, "ROLLBACK")
	}
	for _, check := range []struct {
		name string
		want int64
	}{{"cache_size", expectedCache}, {"mmap_size", expectedMmap}, {"threads", expectedThreads}} {
		if got := schemaTestPragma(t, connection, check.name); got != check.want {
			t.Fatalf("after the failed migration %s = %d, want %d", check.name, got, check.want)
		}
	}

	// Removing the trigger and rerunning restores every PRAGMA including
	// synchronous=FULL and temp_store.
	schemaTestExec(t, connection, "DROP TRIGGER abort_v155; PRAGMA synchronous = FULL;")
	schemaTestMust(t, migrateSchema(connection, nil))
	for _, check := range []struct {
		name string
		want int64
	}{
		{"cache_size", expectedCache},
		{"temp_store", expectedTemp},
		{"mmap_size", expectedMmap},
		{"threads", expectedThreads},
		{"synchronous", expectedSync},
	} {
		if got := schemaTestPragma(t, connection, check.name); got != check.want {
			t.Fatalf("after the migration %s = %d, want %d", check.name, got, check.want)
		}
	}
}

func TestScopedForeignKeyCheckDetectsRelatedViolationsAndSkipsUnrelatedTables(t *testing.T) {
	connection := schemaTestOpen(t, ":memory:")
	schemaTestExec(t, connection, `PRAGMA foreign_keys = OFF;
             CREATE TABLE parent_a (id TEXT PRIMARY KEY) STRICT;
             CREATE TABLE child_a (id TEXT PRIMARY KEY, parent_id TEXT NOT NULL REFERENCES parent_a(id)) STRICT;
             CREATE TABLE parent_b (id TEXT PRIMARY KEY) STRICT;
             CREATE TABLE child_b (id TEXT PRIMARY KEY, parent_id TEXT NOT NULL REFERENCES parent_b(id)) STRICT;
             INSERT INTO parent_a VALUES ('a1');
             INSERT INTO child_a VALUES ('ca1', 'a1');
             INSERT INTO child_b VALUES ('cb1', 'missing-b');`)
	violated := func(tables ...string) bool {
		t.Helper()
		found, err := hasForeignKeyViolationForTables(connection, tables)
		schemaTestMust(t, err)
		return found
	}
	// Unrelated table `child_b` has a violation, so checking `parent_a` must
	// not flag it.
	if violated("parent_a") {
		t.Fatal("an unrelated violation was flagged")
	}
	// Checking `parent_b` (referenced by `child_b`) or `child_b` itself
	// catches it.
	if !violated("parent_b") || !violated("child_b") {
		t.Fatal("a related violation was missed")
	}
	// Introducing an orphan in `child_a` is caught when checking `parent_a`.
	schemaTestExec(t, connection, "INSERT INTO child_a VALUES ('ca2', 'missing-a')")
	if !violated("parent_a") {
		t.Fatal("an orphan of parent_a was missed")
	}
}

// legacyBaselineMinimumCompatibleVersion is the compatibility floor the
// historical baseline records. Migration 32 (ZCode) was the last breaking
// change before it.
const legacyBaselineMinimumCompatibleVersion int64 = 32

// createLegacyBaselineSchema creates a store at the historical revision-33
// baseline. Migration tests use it to replay the shipped ladder from the
// point that baseline introduced; production code only reaches revision 33
// through migrateToBaseline.
func createLegacyBaselineSchema(connection *Connection) error {
	if _, err := connection.Exec("BEGIN IMMEDIATE;"); err != nil {
		return err
	}
	created := func() error {
		var version int64
		if err := connection.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
			return err
		}
		if version != 0 {
			return nil
		}
		if _, err := connection.Exec(baselineV33SQL); err != nil {
			return err
		}
		// Reconstruct the historical revision before traversing its migrations.
		if _, err := connection.Exec(`ALTER TABLE sessions ADD COLUMN container_cpus TEXT;
            ALTER TABLE sessions ADD COLUMN container_memory TEXT;`); err != nil {
			return err
		}
		if _, err := connection.Exec(`INSERT INTO schema_compatibility(singleton, minimum_compatible_version) VALUES (1, ?1)`, legacyBaselineMinimumCompatibleVersion); err != nil {
			return err
		}
		if _, err := connection.Exec(`INSERT INTO schema_migrations(version, applied_at)
             VALUES (?1, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'))`, legacyBaselineSchemaVersion); err != nil {
			return err
		}
		_, err := connection.Exec(fmt.Sprintf("PRAGMA user_version = %d", legacyBaselineSchemaVersion))
		return err
	}()
	if created == nil {
		if _, err := connection.Exec("COMMIT;"); err != nil {
			return fmt.Errorf("commit legacy baseline database schema: %w", err)
		}
		return nil
	}
	if _, rollback := connection.Exec("ROLLBACK;"); rollback != nil {
		slog.Warn("could not roll back a failed legacy baseline schema", "rollback", rollback)
	}
	return fmt.Errorf("create legacy baseline database schema: %w", created)
}

func TestCloseKindMigrationBackfillsStoppedAndDestroyingSessions(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "close-kind.sqlite3")
	for _, id := range []string{
		"parent", "resumable", "closed", "destroying", "destroying-suspend", "destroying-closed-child",
		"destroying-archive", "destroying-resumable-child", "destroying-nonresumable-child",
		"destroying-with-checkpoint-retiring", "closing-closed", "closing-resumable", "running",
	} {
		schemaTestSaveSession(t, path, session(id, "project"))
	}
	stampSchemaVersion(t, path, commandResultsRevision)
	connection := schemaTestOpen(t, path)
	schemaTestExec(t, connection, `DELETE FROM session_checkpoints; UPDATE sessions SET state='stopped' WHERE session_id IN ('parent','resumable','closed'); UPDATE sessions SET state='destroying' WHERE session_id IN ('destroying','destroying-suspend','destroying-closed-child','destroying-archive','destroying-with-checkpoint-retiring','destroying-resumable-child','destroying-nonresumable-child'); UPDATE sessions SET state='closing' WHERE session_id IN ('closing-closed','closing-resumable'); UPDATE sessions SET state='running' WHERE session_id='running'; INSERT INTO subagent_sessions(child_session_id,parent_session_id,request_key,record_json) VALUES ('resumable','parent','r','{"resume_with_parent":true}'), ('closed','parent','c','{}'), ('destroying-closed-child','parent','dc','{}'), ('destroying-resumable-child','parent','dr','{"resume_with_parent":true}'), ('destroying-nonresumable-child','parent','dn','{}'), ('closing-closed','parent','cc','{}'), ('closing-resumable','parent','cr','{"resume_with_parent":true}'); INSERT INTO session_suspend_generations(session_id, generation) VALUES ('destroying-suspend', 1), ('destroying-closed-child', 1); INSERT INTO session_checkpoints(session_id, archive_path, sha256, created_at, event_frontier) VALUES ('destroying-archive', CAST('archive' AS BLOB), 'aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa', 'now', 1), ('destroying-with-checkpoint-retiring', CAST('archive' AS BLOB), 'aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa', 'now', 1); INSERT INTO environments(environment_id, owner_session_id, phase, placement_json) VALUES ('retiring-env','destroying-with-checkpoint-retiring','retiring','{}');`)
	schemaTestMust(t, migrateSchema(connection, nil))
	suspend, closed := "suspend", "close"
	for _, expected := range []struct {
		id   string
		kind *string
	}{
		{"parent", &suspend}, {"resumable", &suspend}, {"closed", &closed}, {"destroying", &closed},
		{"destroying-suspend", &suspend}, {"destroying-closed-child", &suspend}, {"destroying-archive", &suspend},
		{"destroying-resumable-child", &suspend}, {"destroying-nonresumable-child", &closed},
		{"destroying-with-checkpoint-retiring", &closed}, {"closing-closed", nil}, {"closing-resumable", nil},
		{"running", nil},
	} {
		actual := schemaTestOptionalText(t, connection, "SELECT close_kind FROM sessions WHERE session_id=?1", expected.id)
		if !reflect.DeepEqual(actual, expected.kind) {
			t.Fatalf("%s: close kind %v, want %v", expected.id, actual, expected.kind)
		}
	}
	schemaTestExpectState(t, schemaTestState(t, connection), schemaVersion, minimumCompatibleVersion)
}

func TestLegacyV1UpgradesToCurrentInOnePassAndPreservesUserData(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "mj.sqlite3")
	connection := schemaTestOpen(t, path)
	schemaTestExec(t, connection, "PRAGMA synchronous = OFF;")
	schemaTestExec(t, connection, legacyV1SQL)
	schemaTestExec(t, connection, `INSERT INTO session_contexts(session_id,bundle_id,created_at)
                     VALUES ('old-session', 'project', '2026-01-01T00:00:00Z');
                 INSERT INTO sessions(session_id, title, harness_kind, last_profile,
                     target_template_id, state, updated_at, native_session_id)
                     VALUES ('old-session', 'Keep my work', 'codex', 'codex', 'local', 'error',
                         '2026-01-01T00:00:00Z', 'native-original');
                 INSERT INTO prompt_history(session_id, event_sequence, submitted_at, text)
                     VALUES ('old-session', 1, '2026-01-01T00:00:00Z', 'Keep my prompt');`)
	schemaTestMust(t, migrateToBaseline(connection))
	schemaTestMust(t, migrateSchema(connection, nil))
	schemaTestExpectState(t, schemaTestState(t, connection), schemaVersion, minimumCompatibleVersion)
	if integrity := schemaTestText(t, connection, "PRAGMA integrity_check"); integrity != "ok" {
		t.Fatalf("integrity %s", integrity)
	}
	if schemaTestExists(t, connection, "PRAGMA foreign_key_check") {
		t.Fatal("foreign key violation")
	}
	if prompt := schemaTestText(t, connection, "SELECT text FROM prompt_history"); prompt != "Keep my prompt" {
		t.Fatalf("prompt %q", prompt)
	}
	var title string
	var native *string
	schemaTestRow(t, connection, "SELECT title, native_session_id FROM sessions WHERE session_id='old-session'", nil, &title, &native)
	if title != "Keep my work" || native == nil || *native != "native-original" {
		t.Fatalf("preserved %q %v", title, native)
	}
}

func TestConsolidatedBaselineMatchesTheReplayedMigrationLadder(t *testing.T) {
	// Fresh stores start from baseline.sql at the newest consolidated
	// revision; existing stores replay the same migrations from the
	// revision-33 baseline. Both must build the same schema.
	fresh := schemaTestOpen(t, filepath.Join(t.TempDir(), "fresh.sqlite3"))
	schemaTestMust(t, migrateSchema(fresh, nil))
	replayed := schemaTestOpen(t, filepath.Join(t.TempDir(), "replayed.sqlite3"))
	schemaTestMust(t, createLegacyBaselineSchema(replayed))
	schemaTestMust(t, migrateSchema(replayed, nil))
	if schemaTestState(t, fresh).revision != schemaTestState(t, replayed).revision {
		t.Fatal("revisions differ")
	}
	if !reflect.DeepEqual(schemaTestObjects(t, fresh), schemaTestObjects(t, replayed)) {
		t.Fatal("fresh and replayed schemas differ")
	}
}

func schemaTestObjects(t testing.TB, connection *Connection) [][4]string {
	t.Helper()
	rows, err := connection.Query(`SELECT type, name, tbl_name, sql FROM sqlite_schema
                 WHERE sql IS NOT NULL AND name NOT LIKE 'sqlite_%'
                 ORDER BY type, name`)
	schemaTestMust(t, err)
	defer rows.Close()
	var objects [][4]string
	for rows.Next() {
		var object [4]string
		schemaTestMust(t, rows.Scan(&object[0], &object[1], &object[2], &object[3]))
		objects = append(objects, object)
	}
	schemaTestMust(t, rows.Err())
	return objects
}

// Revision 188 is breaking: a revision-187 daemon is refused, and the new
// table leaves existing rows alone.
func TestRevision188AddsGithubQueryStateBesideExistingWatchRows(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "mj.sqlite3")
	schemaTestSaveSession(t, path, session("owner", "project"))
	seeded := schemaTestOpen(t, path)
	schemaTestExec(t, seeded, `INSERT INTO github_seen_items(owner, repo, number, kind, title, url, author, body, created_at, updated_at)
                     VALUES ('acme', 'repo', 7, 'issue', 'kept', 'https://example.com/7', 'alice', 'body', 'c', 'u');`)
	schemaTestMust(t, seeded.Close())
	stampSchemaVersion(t, path, closeKindRevision)
	connection := schemaTestWriter(t, path)
	state := schemaTestState(t, connection)
	schemaTestExpectState(t, state, schemaVersion, minimumCompatibleVersion)
	schemaTestMustFail(t, state.ensureSupportedBy(windowsSSHTargetRevision), "a revision-187 build")
	if title := schemaTestText(t, connection, "SELECT title FROM github_seen_items WHERE number = 7"); title != "kept" {
		t.Fatalf("title %q", title)
	}
	if count := schemaTestInt(t, connection, "SELECT count(*) FROM github_query_subscriptions"); count != 0 {
		t.Fatalf("subscriptions %d", count)
	}
	// The session-removal triggers carry the new rows away with the session.
	schemaTestExec(t, connection, `INSERT INTO github_query_subscriptions(session_id, owner, repo, follow, clear_ordinal, created_at, query)
                 VALUES ('owner', 'acme', 'repo', 0, 0, 'c', 'repo:acme/repo')`)
	schemaTestExec(t, connection, "INSERT INTO github_query_cancellations(session_id, subscription_id) VALUES ('owner', 9)")
	schemaTestExec(t, connection, "INSERT INTO github_query_requests(session_id, request_id, subscription_id) VALUES ('owner', 'r', 9)")
	schemaTestExec(t, connection, "DELETE FROM sessions WHERE session_id = 'owner'")
	for _, table := range []string{"github_query_subscriptions", "github_query_cancellations", "github_query_requests"} {
		if rows := schemaTestInt(t, connection, "SELECT count(*) FROM "+table); rows != 0 {
			t.Fatalf("%s: %d", table, rows)
		}
	}
}

func TestStartupStepsMetadataIndexMigration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.sqlite3")
	connection := schemaTestWriter(t, path)
	defer connection.Close()
	schemaTestExec(t, connection, `INSERT INTO startup_steps(session_id,group_id,command_id,step_json,phase)
VALUES ('session','group','command','{"payload":"preserved"}','failed');
DROP INDEX startup_steps_session_sequence;
CREATE INDEX startup_steps_session_sequence ON startup_steps(session_id, sequence);
DELETE FROM schema_migrations WHERE version > ?1;`, harnessScopedChoicesRevision)
	schemaTestExec(t, connection, fmt.Sprintf("PRAGMA user_version = %d", harnessScopedChoicesRevision))
	schemaTestExec(t, connection, "UPDATE schema_compatibility SET minimum_compatible_version=?1", harnessScopedChoicesRevision)
	// Abort after the index replacement to prove DDL and the ledger roll back together.
	schemaTestExec(t, connection, `CREATE TRIGGER fail_metadata_index_migration BEFORE INSERT ON schema_migrations
BEGIN SELECT RAISE(ABORT, 'injected migration failure'); END;`)
	if err := migrateSchema(connection, nil); err == nil {
		t.Fatal("migration unexpectedly succeeded")
	}
	columns := func() string {
		t.Helper()
		return schemaTestText(t, connection, "SELECT group_concat(name, ',') FROM pragma_index_info('startup_steps_session_sequence')")
	}
	if got := columns(); got != "session_id,sequence" {
		t.Fatalf("index after rollback = %q", got)
	}
	schemaTestExpectState(t, schemaTestState(t, connection), harnessScopedChoicesRevision, harnessScopedChoicesRevision)
	schemaTestExec(t, connection, "DROP TRIGGER fail_metadata_index_migration")
	schemaTestMust(t, migrateSchema(connection, nil))
	state := schemaTestState(t, connection)
	schemaTestExpectState(t, state, schemaVersion, minimumCompatibleVersion)
	schemaTestIncompatible(t, state.ensureSupportedBy(harnessScopedChoicesRevision), minimumCompatibleVersion)
	if got := columns(); got != "session_id,sequence,group_id,phase" {
		t.Fatalf("index after migration = %q", got)
	}
	if got := schemaTestText(t, connection, "SELECT step_json FROM startup_steps WHERE command_id='command' AND group_id='group' AND phase='failed'"); got != `{"payload":"preserved"}` {
		t.Fatalf("preserved row = %q", got)
	}
	for _, tc := range []struct {
		query string
		want  []string
	}{
		{pruneLegacyStartupStepsSQL, []string{"SCAN startup_steps USING INDEX startup_steps_session_sequence"}},
		{pruneSupersededStartupStepsSQL, []string{"SCAN old USING COVERING INDEX startup_steps_session_sequence", "SEARCH latest USING COVERING INDEX startup_steps_session_sequence"}},
	} {
		rows, err := connection.Query("EXPLAIN QUERY PLAN " + tc.query)
		schemaTestMust(t, err)
		var details []string
		for rows.Next() {
			var id, parent, unused int
			var detail string
			schemaTestMust(t, rows.Scan(&id, &parent, &unused, &detail))
			details = append(details, detail)
		}
		schemaTestMust(t, rows.Err())
		schemaTestMust(t, rows.Close())
		plan := strings.Join(details, "\n")
		for _, want := range tc.want {
			if !strings.Contains(plan, want) {
				t.Fatalf("query plan missing %q: %s", want, plan)
			}
		}
	}
}

func TestReviewRunsForwardMigration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db.sqlite")
	conn := schemaTestWriter(t, path)
	defer conn.Close()
	schemaTestExec(t, conn, `DROP TABLE review_runs;
 ALTER TABLE decision_cards DROP COLUMN review_id;
 DELETE FROM schema_migrations WHERE version>=?1`, reviewRunsRevision)
	schemaTestExec(t, conn, fmt.Sprintf("PRAGMA user_version=%d", reviewRunsRevision-1))
	schemaTestExec(t, conn, "UPDATE schema_compatibility SET minimum_compatible_version=?1", harnessScopedChoicesRevision)
	schemaTestExec(t, conn, `CREATE TRIGGER fail_run BEFORE INSERT ON schema_migrations BEGIN SELECT RAISE(ABORT,'injected'); END;`)
	if err := migrateSchema(conn, nil); err == nil {
		t.Fatal("migration succeeded")
	}
	if ok, err := tableHasColumn(conn, "decision_cards", "review_id"); err != nil || ok {
		t.Fatalf("column survived rollback: %v", err)
	}
	schemaTestExec(t, conn, "DROP TRIGGER fail_run")
	schemaTestMust(t, migrateSchema(conn, nil))
	schemaTestExpectState(t, schemaTestState(t, conn), schemaVersion, minimumCompatibleVersion)
	if schemaTestInt(t, conn, `SELECT count(*) FROM sqlite_master WHERE name='review_runs_finished_at_ms'`) != 1 {
		t.Fatal("missing history index")
	}
}

func TestDecisionQuestionsForwardMigration(t *testing.T) {
	conn := schemaTestWriter(t, filepath.Join(t.TempDir(), "db.sqlite"))
	defer conn.Close()
	schemaTestExec(t, conn, `ALTER TABLE decision_card_appends DROP COLUMN user_question;
 DELETE FROM schema_migrations WHERE version>=?1`, decisionCardQuestionsRevision)
	schemaTestExec(t, conn, fmt.Sprintf("PRAGMA user_version=%d", decisionCardQuestionsRevision-1))
	schemaTestExec(t, conn, "UPDATE schema_compatibility SET minimum_compatible_version=?1", harnessScopedChoicesRevision)
	schemaTestMust(t, migrateSchema(conn, nil))
	schemaTestExpectState(t, schemaTestState(t, conn), schemaVersion, minimumCompatibleVersion)
	if ok, err := tableHasColumn(conn, "decision_card_appends", "user_question"); err != nil || !ok {
		t.Fatalf("question column: %v", err)
	}
}
