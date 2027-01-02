// Port of mj-store/src/database/schema.rs (its #[cfg(test)] items).

package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// minimumCompatibleVersion is the expected compatibility floor shared by
// migration regressions. Compatible migrations advance the revision without
// changing this contract.
const minimumCompatibleVersion int64 = snapshotMachineRevision

// forgetVerifiedSchema forgets that this process verified a database's
// schema. Only tests need it: they simulate a store written by an older
// build by editing the schema of a database this process has already opened,
// which no controller can do.
func forgetVerifiedSchema(path string) {
	verifiedSchemas.Lock()
	defer verifiedSchemas.Unlock()
	delete(verifiedSchemas.paths, schemaCacheKey(path))
}

func dropToolDetailTracking(t testing.TB, connection *Connection) {
	t.Helper()
	schemaTestExec(t, connection, `DROP TRIGGER IF EXISTS tool_detail_insert;
 DROP TRIGGER IF EXISTS tool_detail_update;
 DROP TABLE IF EXISTS tool_detail_pending;
 DROP TABLE IF EXISTS tool_detail_backfill;`)
}

func restorePre153TranscriptLayout(t testing.TB, connection *Connection) {
	t.Helper()
	dropToolDetailTracking(t, connection)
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
	forgetVerifiedSchema(path)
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

func schemaTestOptionalInt(t testing.TB, connection Queryer, query string, args ...any) *int64 {
	t.Helper()
	var value sql.NullInt64
	schemaTestRow(t, connection, query, args, &value)
	if !value.Valid {
		return nil
	}
	return &value.Int64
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
	if !connection.isAutocommit() {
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

func schemaTestSaveSession(t testing.TB, path string, record core.SessionRecord) {
	t.Helper()
	if err := SaveSessionTo(path, &record); err != nil {
		t.Fatal(err)
	}
}

func schemaTestLoadState(t testing.TB, path string) core.StateState {
	t.Helper()
	state, err := LoadStateFrom(path)
	if err != nil {
		t.Fatal(err)
	}
	return state
}

func schemaTestSession(t testing.TB, state core.StateState, id string) core.SessionRecord {
	t.Helper()
	record, ok := state.Sessions.Get(id)
	if !ok {
		t.Fatalf("session %s is missing", id)
	}
	return record
}

func schemaTestJSON(t testing.TB, value any) string {
	t.Helper()
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded)
}

func TestSchema152FoldsOnlyMjolnirPoliciesAndFencesRevision151(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "orchestrator-policies.sqlite")
	schemaTestWriter(t, path).Close()
	stampSchemaVersion(t, path, 151)
	connection := schemaTestOpen(t, path)
	// This fixture reads and writes sessions with current code but stops
	// before the placement, AWS provider and Destroy migrations.
	schemaTestExec(t, connection, "ALTER TABLE sessions ADD COLUMN launched_aws_provider TEXT;")
	schemaTestExec(t, connection, "ALTER TABLE sessions ADD COLUMN destroy_started INTEGER NOT NULL DEFAULT 0")
	for _, table := range []string{"session_targets", "environment_workers"} {
		schemaTestExec(t, connection, "ALTER TABLE "+table+" ADD COLUMN machine_id TEXT; ALTER TABLE "+table+" ADD COLUMN data_root BLOB;")
	}
	mjolnir := `{"mode":"mjolnir","subtle":{"model":"preserved","effort":"high"}}`
	native := `{"mode":"native"}`
	none := `{"mode":"none"}`
	transaction, err := connection.Begin()
	schemaTestMust(t, err)
	defer transaction.Rollback()
	// The current session writer references the later close-kind column.
	schemaTestExec(t, transaction, "ALTER TABLE sessions ADD COLUMN close_kind TEXT;")
	for _, c := range []struct {
		id      string
		policy  *string
		enabled bool
	}{
		{"mjolnir", &mjolnir, true},
		{"disabled", &mjolnir, false},
		{"native", &native, true},
		{"none", &none, true},
		{"absent", nil, true},
	} {
		record := session(c.id, "project")
		schemaTestMust(t, insertSession(transaction, &record, configuredSessionsRoot()))
		schemaTestExec(t, transaction, `UPDATE sessions SET subagents = ?2, supervisors = ?3 WHERE session_id = ?1`, c.id, c.policy, c.enabled)
		schemaTestExec(t, transaction, `INSERT INTO supervisor_preference(profile_id, enabled) VALUES (?1, ?2)`, c.id, c.enabled)
		if c.policy != nil {
			schemaTestExec(t, transaction, `INSERT INTO subagent_preference(profile_id, policy) VALUES (?1, ?2)`, c.id, *c.policy)
		}
	}
	schemaTestExec(t, transaction, "ALTER TABLE sessions DROP COLUMN close_kind;")
	schemaTestExec(t, transaction, `CREATE TRIGGER interrupt_152 BEFORE INSERT ON schema_migrations WHEN NEW.version=152
             BEGIN SELECT RAISE(ABORT, 'fixture interruption'); END;
             CREATE TRIGGER stop_at_152 BEFORE INSERT ON schema_migrations WHEN NEW.version > 152
             BEGIN SELECT RAISE(ABORT, 'fixture revision 152 boundary'); END;`)
	schemaTestMust(t, transaction.Commit())

	schemaTestMustFail(t, migrateSchema(connection, nil), "the interrupted migration")
	before := schemaTestState(t, connection)
	schemaTestExpectState(t, before, 151, 151)
	previous, err := LoadStateWith(connection, configuredSessionsRoot())
	schemaTestMust(t, err)
	if policy := schemaTestSession(t, previous, "mjolnir").Subagents; policy == nil ||
		policy.Mode != core.SubagentPolicyMjolnir || policy.Orchestrators {
		t.Fatalf("revision 151 policy %#v", policy)
	}
	schemaTestExec(t, connection, "DROP TRIGGER interrupt_152")
	err = migrateSchema(connection, nil)
	if err == nil || !strings.Contains(err.Error(), "fixture revision 152 boundary") {
		t.Fatalf("migration to the boundary: %v", err)
	}

	schema := schemaTestState(t, connection)
	schemaTestExpectState(t, schema, 152, 152)
	schemaTestMustFail(t, schema.ensureSupportedBy(151), "a revision-151 build")
	state, err := LoadStateWith(connection, configuredSessionsRoot())
	schemaTestMust(t, err)
	migrated := schemaTestSession(t, state, "mjolnir").Subagents
	if migrated == nil || migrated.Mode != core.SubagentPolicyMjolnir || !migrated.Orchestrators {
		t.Fatalf("migrated policy %#v", migrated)
	}
	if choice := migrated.OverrideChoice(core.SubagentTaskTypeSubtle); choice == nil || choice.Model != "preserved" {
		t.Fatalf("subtle choice %#v", choice)
	}
	if remembered := state.LastSubagentPolicies["mjolnir"]; !reflect.DeepEqual(remembered, *migrated) {
		t.Fatalf("remembered policy %#v, want %#v", remembered, *migrated)
	}
	for _, id := range []string{"native", "none", "disabled", "absent"} {
		if !reflect.DeepEqual(schemaTestSession(t, state, id).Subagents, schemaTestSession(t, previous, id).Subagents) {
			t.Fatalf("session %s policy changed", id)
		}
		now, nowOK := state.LastSubagentPolicies[id]
		was, wasOK := previous.LastSubagentPolicies[id]
		if nowOK != wasOK || !reflect.DeepEqual(now, was) {
			t.Fatalf("remembered policy %s changed", id)
		}
	}
}

// schemaTestRowValues is every column of the one row query returns, as
// rusqlite::types::Value.
func schemaTestRowValues(t testing.TB, connection Queryer, query string) []any {
	t.Helper()
	rows, err := connection.Query(query)
	schemaTestMust(t, err)
	defer rows.Close()
	columns, err := rows.Columns()
	schemaTestMust(t, err)
	if !rows.Next() {
		t.Fatalf("no row: %v", rows.Err())
	}
	values := make([]any, len(columns))
	pointers := make([]any, len(columns))
	for i := range values {
		pointers[i] = &values[i]
	}
	schemaTestMust(t, rows.Scan(pointers...))
	return values
}

// Hard-won: unknown harness rows were erased by full snapshot saves.
func TestUnknownHarnessSurvivesMigrationAndSnapshotSave(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "future.sqlite3")
	connection := schemaTestOpen(t, path)
	schemaTestMust(t, createLegacyBaselineSchema(connection))
	schemaTestExec(t, connection, `CREATE TRIGGER stop_harness BEFORE INSERT ON schema_migrations WHEN NEW.version > 125 BEGIN SELECT RAISE(ABORT, 'boundary'); END;`)
	schemaTestMustFail(t, migrateSchema(connection, nil), "the migration to the boundary")
	schemaTestExec(t, connection, `DROP TRIGGER stop_harness;
        INSERT INTO session_contexts(session_id,bundle_id,created_at) VALUES ('kept','project','now');
        INSERT INTO sessions(session_id,title,harness_kind,last_profile,target_template_id,state,updated_at) VALUES ('kept','kept','codex','codex','target','stopped','now');
        CREATE INDEX harness_fixture_index ON sessions(title);
        CREATE TRIGGER harness_external_trigger AFTER UPDATE ON session_contexts BEGIN SELECT count(*) FROM sessions; END;
        CREATE TRIGGER harness_fixture_trigger AFTER UPDATE OF title ON sessions BEGIN SELECT 1; END;`)
	schemaTestMust(t, migrateSchema(connection, nil))
	schemaTestExec(t, connection, `UPDATE sessions SET harness_kind='future-harness'; INSERT INTO hidden_native_sessions VALUES ('future-harness','native','now');`)
	snapshot := func() []any {
		return schemaTestRowValues(t, connection, "SELECT * FROM sessions WHERE session_id='kept'")
	}
	before := snapshot()
	state := schemaTestLoadState(t, path)
	if state.Sessions.ContainsKey("kept") {
		t.Fatal("a session with an unknown harness was loaded")
	}
	schemaTestMust(t, SaveStateTo(path, &state))
	if after := snapshot(); !reflect.DeepEqual(before, after) {
		t.Fatalf("snapshot save changed the row:\n%#v\n%#v", before, after)
	}
	if kind := schemaTestText(t, connection, `SELECT harness_kind FROM sessions WHERE session_id='kept'`); kind != "future-harness" {
		t.Fatalf("harness %q", kind)
	}
	if count := schemaTestInt(t, connection, `SELECT count(*) FROM hidden_native_sessions WHERE harness_kind='future-harness'`); count != 1 {
		t.Fatalf("hidden native sessions %d", count)
	}
	if count := schemaTestInt(t, connection, `SELECT count(*) FROM sqlite_schema WHERE name IN ('harness_fixture_index','harness_fixture_trigger')`); count != 2 {
		t.Fatalf("fixture objects %d", count)
	}
	if schemaTestExists(t, connection, "PRAGMA foreign_key_check") {
		t.Fatal("foreign key violation")
	}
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

func TestMemoryKeySidecarUpgrades163AndRaisesCompatibilityFloor(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "upgrade.sqlite3")
	schemaTestSaveSession(t, path, session("kept", "project"))
	stampSchemaVersion(t, path, 163)
	connection := schemaTestOpen(t, path)
	schemaTestExec(t, connection, "PRAGMA foreign_keys=ON")
	schemaTestMust(t, migrateSchema(connection, nil))
	state := schemaTestState(t, connection)
	schemaTestExpectState(t, state, schemaVersion, minimumCompatibleVersion)
	schemaTestMustFail(t, state.ensureSupportedBy(163), "a revision-163 build")
	schemaTestMust(t, state.ensureSupportedBy(schemaVersion))
	schemaTestMust(t, pinSessionMemoryKeyWith(connection, "kept", "pinned"))
	expectKey := func(want *string) {
		t.Helper()
		got, err := readPinnedMemoryKeyWith(connection, "kept")
		schemaTestMust(t, err)
		if (got == nil) != (want == nil) || (got != nil && *got != *want) {
			t.Fatalf("pinned key %v, want %v", got, want)
		}
	}
	pinned := "pinned"
	expectKey(&pinned)
	schemaTestExec(t, connection, "UPDATE sessions SET title='old writer' WHERE session_id='kept'")
	expectKey(&pinned)
	schemaTestExec(t, connection, "DELETE FROM sessions WHERE session_id='kept'")
	expectKey(nil)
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

func assertDivergentHistoryUpgrades(t *testing.T, revisionNumber int64, projectHistory bool, interrupt bool) {
	t.Helper()
	revision := strconv.FormatInt(revisionNumber, 10)
	directory := t.TempDir()
	path := filepath.Join(directory, "divergent-history.sqlite")
	connection := schemaTestOpen(t, path)
	schemaTestMust(t, createLegacyBaselineSchema(connection))
	schemaTestExec(t, connection, `INSERT INTO session_contexts(session_id,bundle_id,created_at)
                 VALUES ('kept','project','now');
             INSERT INTO sessions(session_id,title,harness_kind,last_profile,target_template_id,state,updated_at,project_directory)
                 VALUES ('kept','Keep my work','codex','codex','local','error','now',X'2F7265706F');
             INSERT INTO materialized_sessions(session_id) VALUES ('kept');
             INSERT INTO session_turn_usage VALUES ('kept','turn',1,1,'{"command_id":"turn","completed_ordinal":1,"completed_at_ms":100,"outcome":{"kind":"completed","stop_reason":"EndTurn"}}');
             INSERT INTO session_provider_cost VALUES ('kept','{"amount":1}');
             CREATE TRIGGER stop_at_revision BEFORE INSERT ON schema_migrations
                 WHEN NEW.version > `+revision+`
                 BEGIN SELECT RAISE(ABORT,'fixture migration boundary'); END;`)
	schemaTestMustFail(t, migrateSchema(connection, nil), "the migration to the boundary")
	schemaTestRollbackIfOpen(t, connection)
	schemaTestExec(t, connection, "DROP TRIGGER stop_at_revision")
	if found := schemaTestState(t, connection).revision; found != revisionNumber {
		t.Fatalf("revision %d", found)
	}
	if projectHistory {
		schemaTestExec(t, connection, projectCatalogV67SQL)
		schemaTestExec(t, connection, `INSERT INTO project_catalog VALUES ('project','key','{}',0);
                 INSERT INTO project_aliases VALUES ('alias','project','{}',1);
                 INSERT INTO project_session_aliases VALUES ('kept','alias');
                 UPDATE sessions SET project_json='{"kept":true}';`)
	}
	if interrupt {
		schemaTestExec(t, connection, `CREATE TRIGGER interrupt_reconciliation BEFORE INSERT ON schema_migrations
                 WHEN NEW.version=69 BEGIN SELECT RAISE(ABORT,'interrupted reconciliation'); END;`)
		schemaTestMustFail(t, migrateSchema(connection, nil), "the interrupted reconciliation")
		schemaTestMust(t, connection.Close())
		connection := schemaTestOpen(t, path)
		if found := schemaTestState(t, connection).revision; found != 68 {
			t.Fatalf("revision %d", found)
		}
		schemaTestExec(t, connection, "DROP TRIGGER interrupt_reconciliation")
		schemaTestMust(t, connection.Close())
	} else {
		schemaTestMust(t, connection.Close())
	}

	writer := schemaTestWriter(t, path)
	state := schemaTestState(t, writer)
	if state.revision != schemaVersion {
		t.Fatalf("revision %d", state.revision)
	}
	schemaTestMustFail(t, state.ensureSupportedBy(68), "a revision-68 build")
	schemaTestMustFail(t, state.ensureSupportedBy(67), "a revision-67 build")
	if projectHistory {
		if snapshot := schemaTestText(t, writer, `SELECT project_json FROM sessions WHERE session_id='kept'`); snapshot != `{"kept":true}` {
			t.Fatalf("snapshot %s", snapshot)
		}
		var canonical string
		var pending int64
		schemaTestRow(t, writer, `SELECT canonical_id,config_pending FROM project_aliases WHERE bundle_id='alias'`, nil, &canonical, &pending)
		if canonical != "project" || pending != 1 {
			t.Fatalf("alias (%q, %d)", canonical, pending)
		}
	}
	// Rebuilding sessions must retain discovery triggers and admit the new state.
	schemaTestExec(t, writer, `UPDATE sessions SET state='startup-cleanup',project_directory=X'2F6E6577' WHERE session_id='kept';
             INSERT INTO session_turn_selections(session_id,command_id,model,effort) VALUES ('kept','turn','model','high');`)
	var changed []byte
	schemaTestRow(t, writer, `SELECT directory FROM project_discovery_changes ORDER BY sequence DESC LIMIT 1`, nil, &changed)
	if string(changed) != "/new" {
		t.Fatalf("changed directory %q", changed)
	}
	schemaTestExec(t, writer, "DELETE FROM sessions WHERE session_id='kept'")
	usage := schemaTestText(t, writer, "SELECT body FROM session_turn_usage")
	turn, err := deserializeTurnOutcome(usage)
	schemaTestMust(t, err)
	if turn.CommandID != "turn" {
		t.Fatalf("turn %q", turn.CommandID)
	}
	if cost := schemaTestText(t, writer, "SELECT body FROM session_provider_cost"); cost != `{"amount":1}` {
		t.Fatalf("cost %s", cost)
	}
	if schemaTestExists(t, writer, "PRAGMA foreign_key_check") {
		t.Fatal("foreign key violation")
	}
	schemaTestMust(t, writer.Close())
	forgetVerifiedSchema(path)
	if found := schemaTestState(t, schemaTestWriter(t, path)).revision; found != schemaVersion {
		t.Fatalf("revision %d", found)
	}
}

func TestDivergentAccountingRevision67PreservesUsageAndAddsProjects(t *testing.T) {
	assertDivergentHistoryUpgrades(t, 67, false, false)
}

func TestDivergentCleanupRevision68PreservesUsageAndAddsProjects(t *testing.T) {
	assertDivergentHistoryUpgrades(t, 68, false, false)
}

func TestDivergentProjectRevision67PreservesAliasesSnapshotsAndUsage(t *testing.T) {
	assertDivergentHistoryUpgrades(t, 66, true, false)
}

func TestDivergentProjectReconciliationResumesAfterInterruption(t *testing.T) {
	assertDivergentHistoryUpgrades(t, 66, true, true)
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
	forgetVerifiedSchema(path)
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
	forgetVerifiedSchema(path)
	schemaTestMust(t, schemaTestWriter(t, path).Close())
}

func TestInterruptedTitleMigrationRollsBackTitlesAndRevision(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "title-migration-interrupted.sqlite3")
	schemaTestSaveSession(t, path, session("old", "project"))
	stampSchemaVersion(t, path, 69)
	original := strings.Repeat("word ", 20_000)
	old := schemaTestOpen(t, path)
	schemaTestExec(t, old, "UPDATE sessions SET acp_session_title=?1", original)
	schemaTestExec(t, old, `CREATE TRIGGER stop_title_migration BEFORE INSERT ON schema_migrations
             WHEN NEW.version=70 BEGIN SELECT RAISE(ABORT,'fixture boundary'); END;`)
	schemaTestMustFail(t, migrateSchema(old, nil), "the migration to the boundary")
	if revision := schemaTestState(t, old).revision; revision != 69 {
		t.Fatalf("revision %d", revision)
	}
	if stored := schemaTestText(t, old, "SELECT acp_session_title FROM sessions"); stored != original {
		t.Fatal("the interrupted migration changed a title")
	}
	schemaTestExec(t, old, "DROP TRIGGER stop_title_migration")
	schemaTestMust(t, old.Close())
	schemaTestMust(t, schemaTestWriter(t, path).Close())
	title := schemaTestSession(t, schemaTestLoadState(t, path), "old").ACPSessionTitle
	if title == nil || len([]rune(*title)) > 256 {
		t.Fatalf("title %v", title)
	}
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

func TestRevision169InPlaceDestinationCommittedRoundTripsAndRefusesRevision168(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "169.sqlite3")
	record := session("cross-harness", "project")
	schemaTestSaveSession(t, path, record)
	stampSchemaVersion(t, path, 168)
	connection := schemaTestWriter(t, path)
	state := schemaTestState(t, connection)
	schemaTestExpectState(t, state, schemaVersion, minimumCompatibleVersion)
	schemaTestMustFail(t, state.ensureSupportedBy(168), "a revision-168 build")

	operation := moveTestOperation(&record)
	operation.InPlace = true
	operation.InPlaceState.FenceDispatch("store-1")
	operation.InPlaceState.MarkDestinationCommitted()
	encoded, err := json.Marshal(&operation)
	schemaTestMust(t, err)
	schemaTestExec(t, connection, "INSERT INTO session_moves(session_id, operation_id, operation_json) VALUES (?1, ?2, ?3)",
		record.ID, operation.OperationID, string(encoded))
	stored := schemaTestText(t, connection, "SELECT operation_json FROM session_moves WHERE session_id=?1", record.ID)
	var decoded core.MoveOperation
	schemaTestMust(t, json.Unmarshal([]byte(stored), &decoded))
	if !core.ValueEqual(decoded, operation) {
		t.Fatalf("decoded %+v != %+v", decoded, operation)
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
	forgetVerifiedSchema(path)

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

func TestRecentRevisionsUpgradeDirectlyAndPreserveUserData(t *testing.T) {
	// Keep the exhaustive interruption matrix focused on the newest
	// migration history. Replaying every revision from revision 1 turned
	// this into the slowest test in the suite by far on a slow disk; the
	// complete revision-1 path has its own uninterrupted test below.
	const testRevisionFloor int64 = schemaVersion - 10
	for revisionNumber := testRevisionFloor; revisionNumber < schemaVersion; revisionNumber++ {
		revision := strconv.FormatInt(revisionNumber, 10)
		directory := t.TempDir()
		path := filepath.Join(directory, "mj.sqlite3")
		copyStoreTemplate(t, path, true)
		connection := schemaTestOpen(t, path)
		// Building the store as it stood at `revision` is fixture work
		// that only this process reads. Flushed, it is one disk flush per
		// historical step for every revision.
		schemaTestExec(t, connection, "PRAGMA synchronous = OFF;")
		schemaTestExec(t, connection, `INSERT INTO session_contexts(session_id,bundle_id,created_at) VALUES ('old-session', 'project', '2026-01-01T00:00:00Z');
                 INSERT INTO sessions(session_id, title, harness_kind, last_profile,
                     target_template_id, state, updated_at, native_session_id)
                     VALUES ('old-session', 'Keep my work', 'codex', 'codex', 'local', 'error',
                         '2026-01-01T00:00:00Z', 'native-original');
                 INSERT INTO prompt_history(session_id, event_ordinal, submitted_at, text)
                     VALUES ('old-session', 1, '2026-01-01T00:00:00Z', 'Keep my prompt');`)
		// Interrupt at each historical transaction boundary. Closing the
		// connection rolls back the interrupted step, exactly as a killed
		// updater would. Reopening must resume without manual cleanup.
		schemaTestExec(t, connection, `CREATE TRIGGER stop_at_revision BEFORE INSERT ON schema_migrations
                 WHEN NEW.version > `+revision+`
                 BEGIN SELECT RAISE(ABORT, 'fixture migration boundary'); END;`)
		schemaTestMustFail(t, migrateSchema(connection, nil), "the migration to the boundary")
		schemaTestMust(t, connection.Close())
		connection = schemaTestOpen(t, path)
		if found := schemaTestInt(t, connection, "PRAGMA user_version"); found != revisionNumber {
			t.Fatalf("revision %d: found %d", revisionNumber, found)
		}
		schemaTestExec(t, connection, "DROP TRIGGER stop_at_revision")
		schemaTestExec(t, connection, `INSERT INTO startup_steps(session_id, command_id, step_json, phase) VALUES('old-session','legacy-startup',?1,'pending')`, `{"Prompt":{"text":"Keep my queued prompt","inherited_draft":null}}`)
		schemaTestMust(t, connection.Close())

		writer, err := openWriter(path)
		if err != nil {
			t.Fatalf("revision %d: %v", revisionNumber, err)
		}
		schema := schemaTestState(t, writer)
		schemaTestExpectState(t, schema, schemaVersion, minimumCompatibleVersion)
		schemaTestMustFail(t, schema.ensureSupportedBy(minimumCompatibleVersion-1), "the previous floor")
		if integrity := schemaTestText(t, writer, "PRAGMA integrity_check"); integrity != "ok" {
			t.Fatalf("revision %d: integrity %s", revisionNumber, integrity)
		}
		if schemaTestExists(t, writer, "PRAGMA foreign_key_check") {
			t.Fatalf("revision %d: foreign key violation", revisionNumber)
		}
		schemaTestMust(t, writer.Close())
		reader := schemaTestReader(t, path)
		if prompt := schemaTestText(t, reader, "SELECT text FROM prompt_history"); prompt != "Keep my prompt" {
			t.Fatalf("revision %d: prompt %q", revisionNumber, prompt)
		}
		pending := schemaTestText(t, reader, `SELECT step_json FROM startup_steps WHERE command_id='legacy-startup'`)
		step, err := UnmarshalStartupStep([]byte(pending))
		schemaTestMust(t, err)
		prompt, ok := step.(StartupStepPrompt)
		if !ok || prompt.Prompt != nil || prompt.EncodedDraft != nil || prompt.Text != "Keep my queued prompt" {
			t.Fatalf("revision %d: startup step %#v", revisionNumber, step)
		}
		state := schemaTestLoadState(t, path)
		record := schemaTestSession(t, state, "old-session")
		if record.Title != "Keep my work" {
			t.Fatalf("revision %d: title %q", revisionNumber, record.Title)
		}
		if record.NativeSessionID == nil || *record.NativeSessionID != "native-original" {
			t.Fatalf("revision %d: native session %v", revisionNumber, record.NativeSessionID)
		}
		reader.Close()
		// A fresh writer process must not apply any migration twice.
		forgetVerifiedSchema(path)
		schemaTestMust(t, schemaTestWriter(t, path).Close())
	}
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
	forgetVerifiedSchema(path)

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

func TestAccountingMigrationPreservesUsageAndChangesItsDeletionOwner(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "migration.sqlite")
	connection := schemaTestOpen(t, path)
	schemaTestExec(t, connection, legacyV1SQL)
	schemaTestExec(t, connection, `INSERT INTO session_contexts(session_id,bundle_id,created_at) VALUES ('old-session','project','2026-01-01T00:00:00Z');
            INSERT INTO sessions(session_id,title,harness_kind,last_profile,target_template_id,state,updated_at)
            VALUES ('old-session','Retain usage','codex','codex','local','error','2026-01-01T00:00:00Z');
            CREATE TRIGGER stop_before_accounting BEFORE INSERT ON schema_migrations WHEN NEW.version=67
            BEGIN SELECT RAISE(ABORT,'fixture boundary'); END;`)
	schemaTestMust(t, migrateToBaseline(connection))
	schemaTestMustFail(t, migrateSchema(connection, nil), "the migration to the boundary")
	schemaTestExec(t, connection, `ROLLBACK; DROP TRIGGER stop_before_accounting;
            INSERT INTO session_turn_usage VALUES ('old-session','turn',7,1,'{"command_id":"turn","completed_ordinal":7,"completed_at_ms":100,"outcome":{"kind":"completed","stop_reason":"EndTurn"}}');
            INSERT INTO session_provider_cost VALUES ('old-session','{"amount":1}');`)
	schemaTestMust(t, connection.Close())
	writer := schemaTestWriter(t, path)
	schemaTestExec(t, writer, `DELETE FROM sessions WHERE session_id='old-session'`)
	for _, table := range []string{"session_turn_usage", "session_provider_cost"} {
		if count := schemaTestInt(t, writer, fmt.Sprintf("SELECT COUNT(*) FROM %s", table)); count != 1 {
			t.Fatalf("%s: %d", table, count)
		}
	}
	body := schemaTestText(t, writer, "SELECT body FROM session_turn_usage")
	turn, err := deserializeTurnOutcome(body)
	schemaTestMust(t, err)
	if turn.CommandID != "turn" {
		t.Fatalf("turn %q", turn.CommandID)
	}
	if schemaTestExists(t, writer, "PRAGMA foreign_key_check") {
		t.Fatal("foreign key violation")
	}
	if floor := schemaTestFloor(schemaTestState(t, writer)); floor != minimumCompatibleVersion {
		t.Fatalf("floor %d", floor)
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

func checkpointArchiveColumn(t testing.TB, connection Queryer, id string) string {
	t.Helper()
	var blob []byte
	schemaTestRow(t, connection, "SELECT archive_path FROM session_checkpoints WHERE session_id = ?1", []any{id}, &blob)
	return blobToPath(blob)
}

func checkpointSession(id, archive string) core.SessionRecord {
	record := session(id, "project")
	record.Checkpoint = &core.CheckpointMetadata{
		ArchivePath:   archive,
		Sha256:        strings.Repeat("a", 64),
		CreatedAt:     "2026-11-25T00:00:00Z",
		EventFrontier: 3,
	}
	return record
}

// Integration: the fence is read before the schema is migrated. A fenced
// store one revision behind this build is refused and left at that revision,
// where a check after verifySchemaOnce would have migrated it first. An
// unfenced store at the same revision upgrades and raises the floor, so a
// build without the fence cannot open it.
func TestStoreFenceRefusesBeforeMigrationAndAnUnfencedStoreRaisesTheFloor(t *testing.T) {
	directory := t.TempDir()
	fenced := filepath.Join(directory, "fenced", "mj.sqlite3")
	unfenced := filepath.Join(directory, "unfenced", "mj.sqlite3")
	for _, path := range []string{fenced, unfenced} {
		schemaTestSaveSession(t, path, session("kept", "project"))
		stampSchemaVersion(t, path, 161)
	}
	previous := schemaTestOpen(t, fenced)
	schemaTestExec(t, previous, `CREATE TABLE store_fence (
                     singleton INTEGER PRIMARY KEY CHECK(singleton = 1),
                     destination TEXT NOT NULL,
                     fenced_at TEXT NOT NULL,
                     fenced_host TEXT NOT NULL,
                     fenced_data_dir BLOB NOT NULL,
                     note TEXT
                 ) STRICT;
                 INSERT INTO store_fence
                     VALUES (1, 'ssh://b', '2026-11-25T00:00:00Z', 'a', X'2f7372762f6d6a', NULL);`)
	schemaTestMust(t, previous.Close())

	_, err := openWriter(fenced)
	var refusal core.StoreFenced
	if !errors.As(err, &refusal) {
		t.Fatalf("the refusal is a typed StoreFenced: %v", err)
	}
	if refusal.Destination != "ssh://b" || !refusal.IsCopy {
		t.Fatalf("refusal %+v", refusal)
	}
	raw := schemaTestOpen(t, fenced)
	var revision int64
	schemaTestMust(t, raw.QueryRow("PRAGMA user_version").Scan(&revision))
	schemaTestMust(t, raw.Close())
	if revision != 161 {
		t.Fatalf("refused before migrating: revision %d", revision)
	}
	// Readers still open a fenced store.
	if fence, err := readStoreFenceAt(fenced); err != nil || fence == nil {
		t.Fatalf("fence %v, %v", fence, err)
	}

	upgraded := schemaTestWriter(t, unfenced)
	state := schemaTestState(t, upgraded)
	schemaTestExpectState(t, state, schemaVersion, minimumCompatibleVersion)
	if state.ensureSupportedBy(161) == nil {
		t.Fatal("the previous revision can still open the store")
	}
	if fence, err := readStoreFence(upgraded); err != nil || fence != nil {
		t.Fatalf("fence %v, %v", fence, err)
	}
}

func TestRevision160RelativizesOnlyManagedCheckpointArchivesAndRefusesRevision159(t *testing.T) {
	directory := t.TempDir()
	// Writers store the configured `data_dir/sessions`, so the store must
	// derive its root from the path it was opened with. Go's filepath.Join
	// cleans the path where Rust's join is lexical, so the store is opened
	// through the raw non-normalized path and the writer-side root is the
	// cleaned join, as SessionsDir builds it.
	schemaTestMust(t, os.Mkdir(filepath.Join(directory, "lexical"), 0o755))
	separator := string(filepath.Separator)
	dataDir := directory + separator + "lexical" + separator + ".."
	path := dataDir + separator + "mj.sqlite3"
	sessions := filepath.Join(dataDir, "sessions")
	external := filepath.Join(os.TempDir(), "elsewhere", "external.hel.zip")
	legacy := filepath.Join("sessions", "legacy.hel.zip")
	nested := filepath.Join(sessions, "nested", "deep.hel.zip")
	for _, row := range []struct{ id, archive string }{
		{"managed", filepath.Join(sessions, "managed.hel.zip")},
		{"external", external},
		{"nested", nested},
		{"legacy", legacy},
		{"symlinked", filepath.Join(sessions, "symlinked.hel.zip")},
	} {
		schemaTestSaveSession(t, path, checkpointSession(row.id, row.archive))
	}
	stampSchemaVersion(t, path, 159)
	// Revision 159 stored the raw absolute path for every row.
	previous := schemaTestOpen(t, path)
	schemaTestExec(t, previous, "UPDATE session_checkpoints SET archive_path = ?2 WHERE session_id = ?1",
		"managed", pathToBlob(filepath.Join(sessions, "managed.hel.zip")))
	// A revision-159 row written through a symlinked spelling of the data
	// directory misses the lexical match but names the same directory.
	symlinks := runtime.GOOS != "windows"
	if symlinks {
		schemaTestMust(t, os.MkdirAll(sessions, 0o777))
		alias := filepath.Join(directory, "alias")
		schemaTestMust(t, os.Symlink(directory, alias))
		schemaTestExec(t, previous, "UPDATE session_checkpoints SET archive_path = ?2 WHERE session_id = ?1",
			"symlinked", pathToBlob(filepath.Join(alias, "sessions", "symlinked.hel.zip")))
	}
	schemaTestMust(t, previous.Close())

	upgraded := schemaTestWriter(t, path)
	state := schemaTestState(t, upgraded)
	schemaTestExpectState(t, state, schemaVersion, minimumCompatibleVersion)
	if symlinks {
		if got := checkpointArchiveColumn(t, upgraded, "symlinked"); got != "symlinked.hel.zip" {
			t.Fatalf("symlinked column %q", got)
		}
	}
	if state.ensureSupportedBy(159) == nil {
		t.Fatal("revision 159 can still open the store")
	}
	if got := checkpointArchiveColumn(t, upgraded, "managed"); got != "managed.hel.zip" {
		t.Fatalf("managed column %q", got)
	}
	if got := checkpointArchiveColumn(t, upgraded, "external"); got != external {
		t.Fatalf("external column %q", got)
	}
	if got := checkpointArchiveColumn(t, upgraded, "nested"); got != nested {
		t.Fatalf("nested column %q", got)
	}
	loaded, err := LoadStateFrom(path)
	schemaTestMust(t, err)
	archive := func(id string) string {
		record, ok := loaded.Sessions.Get(id)
		if !ok || record.Checkpoint == nil {
			t.Fatalf("session %s has no checkpoint", id)
		}
		return record.Checkpoint.ArchivePath
	}
	if got := archive("managed"); got != filepath.Join(sessions, "managed.hel.zip") {
		t.Fatalf("managed archive %q", got)
	}
	if got := archive("external"); got != external {
		t.Fatalf("external archive %q", got)
	}
	if got := archive("nested"); got != nested {
		t.Fatalf("nested archive %q", got)
	}
	// A legacy relative multi-component value loads as stored; it never
	// fails the whole state load. Resume rejects it for that session.
	if got := archive("legacy"); got != legacy {
		t.Fatalf("legacy archive %q", got)
	}
}

func TestCopiedDataDirectoryResolvesAndSwapsManagedCheckpointArchives(t *testing.T) {
	first := t.TempDir()
	firstDB := filepath.Join(first, "mj.sqlite3")
	archivePath := filepath.Join(first, "sessions", "moved.hel.zip")
	schemaTestSaveSession(t, firstDB, checkpointSession("moved", archivePath))
	opened := schemaTestWriter(t, firstDB)
	schemaTestMust(t, opened.Close())

	second := t.TempDir()
	entries, err := os.ReadDir(first)
	schemaTestMust(t, err)
	for _, entry := range entries {
		if !entry.Type().IsRegular() {
			continue
		}
		data, err := os.ReadFile(filepath.Join(first, entry.Name()))
		schemaTestMust(t, err)
		schemaTestMust(t, os.WriteFile(filepath.Join(second, entry.Name()), data, 0o600))
	}
	// The copy is opened through a non-normalized path, as a relative or
	// symlinked MJ_DATA_DIR would be.
	schemaTestMust(t, os.Mkdir(filepath.Join(second, "lexical"), 0o755))
	separator := string(filepath.Separator)
	secondData := second + separator + "lexical" + separator + ".."
	secondDB := secondData + separator + "mj.sqlite3"
	loaded, err := LoadStateFrom(secondDB)
	schemaTestMust(t, err)
	record, ok := loaded.Sessions.Get("moved")
	if !ok || record.Checkpoint == nil {
		t.Fatal("the copied store lost the checkpoint")
	}
	moved := *record.Checkpoint
	if want := filepath.Join(secondData, "sessions", "moved.hel.zip"); moved.ArchivePath != want {
		t.Fatalf("archive %q, want %q", moved.ArchivePath, want)
	}

	replacement := moved
	replacement.ArchivePath = filepath.Join(secondData, "sessions", "swapped.hel.zip")
	replacement.Sha256 = strings.Repeat("b", 64)
	connection := schemaTestWriter(t, secondDB)
	swapped, err := replaceCheckpointArchiveIfCurrentOn(connection, "moved", moved.ArchivePath, moved.Sha256, &replacement, sessionsRootFor(secondDB))
	schemaTestMust(t, err)
	if !swapped {
		t.Fatal("the swap did not match the copied row")
	}
	if got := checkpointArchiveColumn(t, connection, "moved"); got != "swapped.hel.zip" {
		t.Fatalf("swapped column %q", got)
	}
	// The original store still holds its own, unswapped row.
	if got := checkpointArchiveColumn(t, schemaTestWriter(t, firstDB), "moved"); got != "moved.hel.zip" {
		t.Fatalf("original column %q", got)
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
	forgetVerifiedSchema(path)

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

func TestRevision157ScrubsReviewerEnvironmentCatalogsPathlessCheckoutsAndRefusesRevision156(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "mj.sqlite3")
	_, child := subagentPair(t, path)
	discoveries := func(connection Queryer) int64 {
		t.Helper()
		return schemaTestInt(t, connection, "SELECT count(*) FROM project_discovery_changes")
	}
	// A reviewer launch as revision 156 recorded it: with the profile's
	// resolved environment, which may hold a secret.
	connection := schemaTestOpen(t, path)
	stored := schemaTestText(t, connection, "SELECT record_json FROM subagent_sessions WHERE child_session_id=?1", child.ID)
	var record core.SubagentRecord
	schemaTestMust(t, json.Unmarshal([]byte(stored), &record))
	record.ReviewerLaunch = &core.ReviewerLaunchConfig{
		Role:                core.ReviewChildRoleReviewer,
		ProfileID:           "reviewer",
		Harness:             core.HarnessKindCodex,
		BridgeCommand:       "review-bridge",
		BridgeArgs:          []string{},
		Environment:         map[string]string{},
		ExcludedEnvironment: []string{},
		ExecutionPolicy:     core.ExecutionPolicyConfiguredApprovals,
		Generation:          0,
		MCPServers:          []core.ReviewMcpServer{},
	}
	schemaTestExec(t, connection, `UPDATE subagent_sessions
                    SET record_json=json_insert(?2,'$.reviewer_launch.environment',
                                                json('{"API_KEY":"sk-secret-value"}'))
                  WHERE child_session_id=?1`, child.ID, schemaTestJSON(t, record))
	schemaTestMust(t, connection.Close())
	stampSchemaVersion(t, path, 156)
	previous := schemaTestOpen(t, path)
	schemaTestExec(t, previous, `DROP TRIGGER project_discovery_insert;
                 DROP TRIGGER project_discovery_update;
                 CREATE TRIGGER project_discovery_insert AFTER INSERT ON sessions
                    WHEN NEW.project_directory IS NOT NULL BEGIN
                        INSERT INTO project_discovery_changes(session_id,directory,managed_worktree,target_template_id)
                        VALUES(NEW.session_id,NEW.project_directory,NEW.managed_worktree,NEW.target_template_id);
                    END;
                 CREATE TRIGGER project_discovery_update AFTER UPDATE OF project_directory,managed_worktree,target_template_id ON sessions
                    WHEN NEW.project_directory IS NOT NULL AND
                        (NEW.project_directory IS NOT OLD.project_directory
                        OR NEW.managed_worktree IS NOT OLD.managed_worktree
                        OR NEW.target_template_id IS NOT OLD.target_template_id) BEGIN
                        INSERT INTO project_discovery_changes(session_id,directory,managed_worktree,target_template_id)
                        VALUES(NEW.session_id,NEW.project_directory,NEW.managed_worktree,NEW.target_template_id);
                    END;`)
	schemaTestMust(t, schemaTestState(t, previous).ensureSupportedBy(156))
	// Revision 156 ignores a managed checkout that records no path.
	before := discoveries(previous)
	schemaTestExec(t, previous, "UPDATE sessions SET managed_worktree='{}' WHERE session_id=?1", child.ID)
	if got := discoveries(previous); got != before {
		t.Fatalf("revision 156 queued %d discoveries, want %d", got, before)
	}
	schemaTestExec(t, previous, "UPDATE sessions SET managed_worktree=NULL WHERE session_id=?1", child.ID)
	schemaTestMust(t, previous.Close())

	upgraded := schemaTestWriter(t, path)
	state := schemaTestState(t, upgraded)
	if state.revision != schemaVersion {
		t.Fatalf("revision %d, want %d", state.revision, schemaVersion)
	}
	schemaTestIncompatible(t, state.ensureSupportedBy(156), minimumCompatibleVersion)
	var environment sql.NullString
	var profile string
	schemaTestRow(t, upgraded, `SELECT json_type(record_json,'$.reviewer_launch.environment'),
                        json_extract(record_json,'$.reviewer_launch.profile_id')
                   FROM subagent_sessions WHERE child_session_id=?1`, []any{child.ID}, &environment, &profile)
	if environment.Valid || profile != "reviewer" {
		t.Fatalf("(%v, %q), want (None, \"reviewer\")", environment, profile)
	}
	// The secret is gone from the files too, not only from the row: the page
	// that held it is zeroed and the log frames with its earlier image are
	// truncated.
	for _, suffix := range []string{"", "-wal"} {
		bytes, _ := os.ReadFile(path + suffix)
		if strings.Contains(string(bytes), "sk-secret-value") {
			t.Fatalf("the reviewer secret survives in the %q file", suffix)
		}
	}
	// The store held sessions, so the daemon repairs its recorded runtimes
	// once; a store created at this revision has nothing to repair.
	pending := func(connection Queryer) int64 {
		t.Helper()
		return schemaTestInt(t, connection, "SELECT count(*) FROM target_secret_scrub_pending")
	}
	if got := pending(upgraded); got != 1 {
		t.Fatalf("%d pending scrubs after the upgrade", got)
	}
	fresh := schemaTestWriter(t, filepath.Join(directory, "fresh.sqlite3"))
	if got := pending(fresh); got != 0 {
		t.Fatalf("%d pending scrubs in a new store", got)
	}
	if !schemaTestLoadState(t, path).Subagents.ContainsKey(child.ID) {
		t.Fatal("the reviewer's record no longer loads")
	}

	// A managed checkout stores no project directory: its path derives from
	// the descriptor, and the new triggers still queue it.
	managed := session("managed", "project")
	source := core.LocalPathFixture("/srv/project")
	managed.ProjectDirectory = nil
	managed.ManagedWorktree = &core.ManagedWorktree{
		Kind:                   core.ManagedCheckoutKindClone,
		SourceProjectDirectory: core.Join(source, "app"),
		SourceRepository:       source,
		WorktreeRoot:           core.Join(source, ".mj/clones/managed"),
		Branch:                 "main",
		Target:                 core.ManagedWorktreeTargetLocal{},
		BaseCommit:             nil,
	}
	queued := discoveries(upgraded)
	schemaTestSaveSession(t, path, managed)
	if got := discoveries(upgraded); got != queued+1 {
		t.Fatalf("%d discoveries, want %d", got, queued+1)
	}
	var queuedDirectory []byte
	schemaTestRow(t, upgraded, "SELECT directory FROM project_discovery_changes ORDER BY sequence DESC LIMIT 1", nil, &queuedDirectory)
	if queuedDirectory != nil {
		t.Fatalf("queued directory %q, want None", queuedDirectory)
	}
	loaded, err := loadSessionWith(upgraded, "managed", configuredSessionsRoot())
	schemaTestMust(t, err)
	if loaded == nil {
		t.Fatal("the managed session is missing")
	}
	if loaded.ProjectDirectory != nil {
		t.Fatalf("project directory %q, want None", *loaded.ProjectDirectory)
	}
	if got, ok := loaded.RecordCheckout().ProjectDirectory(); !ok || got != core.Join(source, ".mj/clones/managed/app") {
		t.Fatalf("checkout directory (%q, %v)", got, ok)
	}
	schemaTestExec(t, upgraded, "UPDATE sessions SET managed_worktree='{}' WHERE session_id=?1", child.ID)
	if got := discoveries(upgraded); got != queued+2 {
		t.Fatalf("%d discoveries, want %d", got, queued+2)
	}
}

func TestRevision155PersistsStagedAwsProfileAndRefusesRevision154(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "mj.sqlite3")
	pinned := session("pinned", "project")
	schemaTestSaveSession(t, path, pinned)
	stampSchemaVersion(t, path, 154)
	previous := schemaTestOpen(t, path)
	schemaTestExec(t, previous, `ALTER TABLE sessions DROP COLUMN staged_aws_profile;
                            ALTER TABLE worker_restart_intents DROP COLUMN staged_aws_profile;`)
	schemaTestMust(t, schemaTestState(t, previous).ensureSupportedBy(154))
	if schemaTestHasColumn(t, previous, "sessions", "staged_aws_profile") {
		t.Fatal("sessions.staged_aws_profile survived the rewind")
	}
	if schemaTestHasColumn(t, previous, "worker_restart_intents", "staged_aws_profile") {
		t.Fatal("worker_restart_intents.staged_aws_profile survived the rewind")
	}
	schemaTestMust(t, previous.Close())

	upgraded := schemaTestWriter(t, path)
	state := schemaTestState(t, upgraded)
	if state.revision != schemaVersion {
		t.Fatalf("revision %d, want %d", state.revision, schemaVersion)
	}
	schemaTestIncompatible(t, state.ensureSupportedBy(154), minimumCompatibleVersion)
	load := func() *string {
		t.Helper()
		record, err := loadSessionWith(upgraded, pinned.ID, configuredSessionsRoot())
		schemaTestMust(t, err)
		if record == nil {
			t.Fatal("the pinned session is missing")
		}
		return record.StagedAwsProfile
	}
	if got := load(); got != nil {
		t.Fatalf("staged profile %q after the upgrade, want None", *got)
	}
	team := "team"
	pinned.StagedAwsProfile = &team
	schemaTestSaveSession(t, path, pinned)
	if got := load(); got == nil || *got != "team" {
		t.Fatalf("staged profile %v, want Some(team)", got)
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

// rewindSchemaMetadata restores the ledger and compatibility floor when
// a fixture has already restored the earlier schema on an open connection.
func rewindSchemaMetadata(t testing.TB, connection Queryer, version int64) {
	t.Helper()
	schemaTestExec(t, connection, fmt.Sprintf("PRAGMA user_version = %d;", version))
	schemaTestExec(t, connection, "DELETE FROM schema_migrations WHERE version > ?1", version)
	if version >= loginRecoveryMoveRevision && version < snapshotMachineRevision {
		schemaTestExec(t, connection, "UPDATE schema_compatibility SET minimum_compatible_version=?1", loginRecoveryMoveRevision)
	} else if version >= carriedCommandsRevision && version < loginRecoveryMoveRevision {
		schemaTestExec(t, connection, "UPDATE schema_compatibility SET minimum_compatible_version=?1", carriedCommandsRevision)
	} else if version >= resumeIntentRevision && version < carriedCommandsRevision {
		schemaTestExec(t, connection, "UPDATE schema_compatibility SET minimum_compatible_version=?1", resumeIntentRevision)
	} else if version >= sourceStateRevision && version < resumeIntentRevision {
		schemaTestExec(t, connection, "UPDATE schema_compatibility SET minimum_compatible_version=?1", sourceStateRevision)
	} else if version >= rollbackReasonRevision && version < sourceStateRevision {
		schemaTestExec(t, connection, "UPDATE schema_compatibility SET minimum_compatible_version=?1", rollbackReasonRevision)
	} else if version >= decisionArtifactsRevision && version < rollbackReasonRevision {
		schemaTestExec(t, connection, "UPDATE schema_compatibility SET minimum_compatible_version=?1", decisionArtifactsRevision)
	} else if version >= unconfirmedResizeRevision && version < decisionArtifactsRevision {
		schemaTestExec(t, connection, "UPDATE schema_compatibility SET minimum_compatible_version=?1", unconfirmedResizeRevision)
	} else if version >= launchedAwsProviderRevision && version < closingCancelRevision {
		schemaTestExec(t, connection, "UPDATE schema_compatibility SET minimum_compatible_version=?1", launchedAwsProviderRevision)
	} else if version >= moveRefusalRevision && version < launchedAwsProviderRevision {
		schemaTestExec(t, connection, "UPDATE schema_compatibility SET minimum_compatible_version=?1", moveRefusalRevision)
	} else if version >= mirrorManifestRevision && version < moveRefusalRevision {
		schemaTestExec(t, connection, "UPDATE schema_compatibility SET minimum_compatible_version=?1", mirrorManifestRevision)
	} else if version >= compatibilityMetadataVersion {
		schemaTestExec(t, connection, `UPDATE schema_compatibility SET minimum_compatible_version=min(minimum_compatible_version, ?1)`, version)
	}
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
	if version < exportedCreateCommandRevision {
		schemaTestExecWhenColumn(t, connection, "session_create_commands", "exported", "ALTER TABLE session_create_commands DROP COLUMN exported")
	}
	if version < createCommandRevision {
		schemaTestExec(t, connection, "DROP TABLE IF EXISTS session_create_commands")
	}
	if version < snapshotMachineRevision {
		schemaTestExecWhenColumn(t, connection, "host_snapshot_cache", "machine_id", "ALTER TABLE host_snapshot_cache DROP COLUMN machine_id")
	}
	if version < configResultWordsRevision {
		schemaTestExecWhenColumn(t, connection, "api_config_results", "words", "ALTER TABLE api_config_results DROP COLUMN words")
	}
	if version < resumeIntentRevision {
		schemaTestExec(t, connection, "DROP TABLE IF EXISTS session_resume_intents")
	}
	if version < finishReportIndexRevision {
		schemaTestExec(t, connection, "DROP INDEX IF EXISTS mailbox_finish_child")
	}
	if version < pendingFormRevision {
		schemaTestExec(t, connection, "DROP TRIGGER IF EXISTS pending_form_event; DROP TABLE IF EXISTS pending_form_raises")
	}
	if version < decisionArtifactsRevision {
		schemaTestExec(t, connection, "DROP TRIGGER IF EXISTS decision_artifacts_card_closed")
		schemaTestExec(t, connection, "DROP TABLE IF EXISTS decision_artifacts")
	}
	if version < ec2DestroyRequestsRevision {
		schemaTestExec(t, connection, "DROP TABLE IF EXISTS ec2_destroy_requests")
	}
	if version < destroyStartedRevision {
		schemaTestExecWhenColumn(t, connection, "sessions", "destroy_started", "ALTER TABLE sessions DROP COLUMN destroy_started")
	}
	if version < launchedAwsProviderRevision {
		for _, table := range []string{"sessions", "worker_restart_intents"} {
			schemaTestExecWhenColumn(t, connection, table, "launched_aws_provider", "ALTER TABLE "+table+" DROP COLUMN launched_aws_provider")
		}
	}
	if version < writerGenerationRevision {
		schemaTestExec(t, connection, "DROP TABLE IF EXISTS writer_generation")
	}
	if version < mirrorCaptureRevision {
		schemaTestExec(t, connection, "DROP TABLE IF EXISTS session_mirror_captures")
	}
	if version < harnessTouchRevision {
		for _, column := range []string{"harness_touch_ordinal", "harness_touch_digest", "harness_touch_base_ordinal", "harness_touch_base_digest"} {
			schemaTestExecWhenColumn(t, connection, "materialized_sessions", column, "ALTER TABLE materialized_sessions DROP COLUMN "+column)
		}
	}
	if version < acceptedCommandKindRevision {
		schemaTestExecWhenColumn(t, connection, "materialized_accepted_commands", "command_kind", "ALTER TABLE materialized_accepted_commands DROP COLUMN command_kind")
	}
	if version < unplacedWorkersIndexRevision {
		schemaTestExec(t, connection, "DROP INDEX IF EXISTS environment_workers_unplaced")
	}
	if version < mirrorManifestRevision {
		schemaTestExecWhenColumn(t, connection, "session_mirrors", "manifest_sha256", "ALTER TABLE session_mirrors DROP COLUMN manifest_sha256")
	}
	if version < toolDetailPendingRevision {
		dropToolDetailTracking(t, connection)
	}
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
	rewindSchemaMetadata(t, connection, version)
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
	forgetVerifiedSchema(path)
}

// Revision 146 adds nullable category columns without moving the floor.
// Rows written at 145 stay, with category NULL. A new registration and
// its turn selection record the category, a session with no accounting
// row is `primary`, and a named insert or update that omits the column
// leaves an existing value alone.
func TestCategoryColumnMigrationPreservesRowsAndRecordsNewCategories(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "category.sqlite3")
	parent := session("parent", "project")
	oldChild := session("old-child", "project")
	newChild := session("new-child", "project")
	top := session("top", "project")
	legacyWriter := session("legacy-writer", "project")
	for _, record := range []core.SessionRecord{parent, oldChild, newChild, top, legacyWriter} {
		schemaTestSaveSession(t, path, record)
	}
	stampSchemaVersion(t, path, 149)

	connection := schemaTestOpen(t, path)
	schemaTestExec(t, connection, `INSERT INTO subagent_accounting(child_session_id, parent_session_id, task_name)
                     VALUES ('old-child', 'parent', 'legacy task');
                 INSERT INTO session_turn_selections(session_id, command_id, model, effort)
                     VALUES ('old-child', 'legacy-turn', 'claude-opus', 'high');
                 INSERT INTO session_turn_selections(session_id, command_id, model, effort)
                     VALUES ('top', 'legacy-top', 'gpt-6', 'medium');`)
	schemaTestMust(t, connection.Close())

	connection, err := open(path)
	schemaTestMust(t, err)
	t.Cleanup(func() { _ = connection.Close() })
	state := schemaTestState(t, connection)
	schemaTestExpectState(t, state, schemaVersion, minimumCompatibleVersion)
	if migrated := schemaTestInt(t, connection, `SELECT count(*) FROM schema_migrations WHERE version = 150`); migrated != 1 {
		t.Fatalf("revision 150 recorded %d times", migrated)
	}

	category := func(query string) *string {
		return schemaTestOptionalText(t, connection, query)
	}
	expectText := func(value *string, expected *string, what string) {
		t.Helper()
		if !reflect.DeepEqual(value, expected) {
			t.Fatalf("%s: %v, want %v", what, value, expected)
		}
	}
	text := func(value string) *string { return &value }
	expectText(category(`SELECT category FROM subagent_accounting WHERE child_session_id='old-child'`), nil, "a row written before the column exists stays NULL")
	expectText(category(`SELECT task_name FROM subagent_accounting WHERE child_session_id='old-child'`), text("legacy task"), "task name")
	expectText(category(`SELECT category FROM session_turn_selections
                 WHERE session_id='old-child' AND command_id='legacy-turn'`), nil, "legacy turn category")
	expectText(category(`SELECT model FROM session_turn_selections
                 WHERE session_id='old-child' AND command_id='legacy-turn'`), text("claude-opus"), "legacy turn model")

	relation := core.SubagentRecord{
		ResumeWithParent: false,
		Kind:             core.SubagentKindWorker,
		ReviewerLaunch:   nil,
		ChildSessionID:   newChild.ID,
		ParentSessionID:  parent.ID,
		TaskName:         "subtle probe",
		ProfileID:        "codex",
		Model:            text("claude-opus-5-5"),
		Effort:           text("high"),
		WorkingDirectory: "",
		InitialPrompt:    "look carefully",
		RequestKey:       "subtle-1",
		CreatedAt:        newChild.CreatedAt,
		NoticedTurn:      nil,
		ReportedFinish:   nil,
		HandbackTool:     false,
		Orchestrator:     false,
	}
	schemaTestMust(t, recordChildAccounting(connection, &relation, text("subtle")))
	schemaTestMust(t, recordChildAccounting(connection, &relation, text("oracle")))
	expectText(category(`SELECT category FROM subagent_accounting WHERE child_session_id='new-child'`), text("subtle"), "a replay does not replace the category already stored")
	var configuration core.SessionConfiguration
	schemaTestMust(t, json.Unmarshal([]byte(`{"model": "claude-opus-5-5", "effort": "high"}`), &configuration))
	schemaTestMust(t, recordTurnSelection(connection, "new-child", "turn-1", &configuration))
	schemaTestMust(t, recordTurnSelection(connection, "new-child", "turn-1", &configuration))
	expectText(category(`SELECT category FROM session_turn_selections
                 WHERE session_id='new-child' AND command_id='turn-1'`), text("subtle"), "child turn category")
	// The accounting row exists and its category is NULL, so the turn
	// copies NULL instead of becoming primary.
	schemaTestMust(t, recordTurnSelection(connection, "old-child", "after-migration", &configuration))
	expectText(category(`SELECT category FROM session_turn_selections
                 WHERE session_id='old-child' AND command_id='after-migration'`), nil, "turn of a legacy child")
	schemaTestMust(t, recordTurnSelection(connection, "top", "turn-primary", &configuration))
	expectText(category(`SELECT category FROM session_turn_selections
                 WHERE session_id='top' AND command_id='turn-primary'`), text("primary"), "top-level turn")
	expectText(category(`SELECT category FROM session_turn_selections
                 WHERE session_id='top' AND command_id='legacy-top'`), nil, "the turn written before the column exists is not backfilled")

	schemaTestExec(t, connection, `UPDATE subagent_accounting SET task_name='renamed' WHERE child_session_id='new-child'`)
	schemaTestExec(t, connection, `UPDATE session_turn_selections SET model='other-model'
                 WHERE session_id='new-child' AND command_id='turn-1'`)
	expectText(category(`SELECT category FROM subagent_accounting WHERE child_session_id='new-child'`), text("subtle"), "a named update keeps the accounting category")
	expectText(category(`SELECT category FROM session_turn_selections
                 WHERE session_id='new-child' AND command_id='turn-1'`), text("subtle"), "a named update keeps the turn category")
	schemaTestExec(t, connection, `INSERT INTO subagent_accounting(child_session_id, parent_session_id, task_name)
                     VALUES ('legacy-writer', 'parent', 'omitted');
                 INSERT INTO session_turn_selections(session_id, command_id, model, effort)
                     VALUES ('legacy-writer', 'omitted-turn', 'model', 'high');`)
	expectText(category(`SELECT category FROM subagent_accounting WHERE child_session_id='legacy-writer'`), nil, "an older accounting insert")
	expectText(category(`SELECT category FROM session_turn_selections
                 WHERE session_id='legacy-writer' AND command_id='omitted-turn'`), nil, "an older turn insert")
}

func TestOracleMigrationEnablesExistingSessionsAndPersistsOverride(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "oracle.sqlite3")
	record := session("existing", "project")
	schemaTestSaveSession(t, path, record)
	connection := schemaTestOpen(t, path)
	restoreGithubV166Schema(t, connection)
	restorePre153TranscriptLayout(t, connection)
	dropEnvironmentSchema(t, connection)
	restorePre145ReviewColumns(t, connection)
	schemaTestExec(t, connection, `ALTER TABLE sessions DROP COLUMN no_github_credentials;
             ALTER TABLE sessions DROP COLUMN oracle_choice;
             ALTER TABLE sessions DROP COLUMN oracle;
             DROP TABLE oracle_preference;
             ALTER TABLE turn_review_state DROP COLUMN declined_findings;
             DROP TRIGGER IF EXISTS temp.mj_observe_materialized_sessions_UPDATE; ALTER TABLE materialized_sessions DROP COLUMN last_command_result_json; ALTER TABLE sessions DROP COLUMN close_kind; DELETE FROM schema_migrations WHERE version >= 111;
             UPDATE schema_compatibility SET minimum_compatible_version = 110 WHERE singleton = 1;
             PRAGMA user_version = 110;`)
	schemaTestMust(t, connection.Close())
	forgetVerifiedSchema(path)
	connection = schemaTestWriter(t, path)
	schemaTestMustFail(t, schemaTestState(t, connection).ensureSupportedBy(110), "a revision-110 build")
	schemaTestMust(t, connection.Close())
	effort := "high"
	record.OracleChoice = &core.SubagentChoice{Model: "advisor", Effort: &effort}
	schemaTestSaveSession(t, path, record)
	loaded := schemaTestSession(t, schemaTestLoadState(t, path), "existing")
	if !reflect.DeepEqual(loaded.OracleChoice, record.OracleChoice) {
		t.Fatalf("oracle choice %#v", loaded.OracleChoice)
	}
}

func TestSubagentPolicyMigrationPreservesLegacyChoicesAndRefusesOldWriters(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "subagent-policy.sqlite3")
	for _, id := range []string{"all", "native", "unset"} {
		schemaTestSaveSession(t, path, session(id, "project"))
	}
	connection := schemaTestOpen(t, path)
	restoreGithubV166Schema(t, connection)
	restorePre153TranscriptLayout(t, connection)
	restoreGithubV84Schema(t, connection)
	restorePre101SubagentPreference(t, connection)
	restoreReviewStateSchema(t, connection, 55)
	schemaTestExec(t, connection, `UPDATE sessions SET mjolnir_subagents = 1 WHERE session_id = 'all';
             UPDATE sessions SET mjolnir_subagents = 0 WHERE session_id = 'native';
             ALTER TABLE sessions DROP COLUMN subagents;
             DROP TABLE subagent_preference;
             DROP TRIGGER IF EXISTS temp.mj_observe_materialized_sessions_UPDATE; ALTER TABLE materialized_sessions DROP COLUMN last_command_result_json; ALTER TABLE sessions DROP COLUMN close_kind; DELETE FROM schema_migrations WHERE version >= 56;
             UPDATE schema_compatibility SET minimum_compatible_version = 55;
             DROP TABLE IF EXISTS operator_away_requests; DROP TABLE IF EXISTS operator_away_workers; DROP TABLE IF EXISTS operator_away; DROP TABLE IF EXISTS subagent_accounting; DROP TABLE IF EXISTS session_turn_selections; ALTER TABLE subagent_sessions DROP COLUMN notification_epoch; ALTER TABLE session_restart_intents DROP COLUMN automatic; ALTER TABLE session_restart_intents DROP COLUMN container_upgrade_json; ALTER TABLE mailbox_outbox DROP COLUMN failure; PRAGMA writable_schema=ON; UPDATE sqlite_schema SET sql=replace(sql, '''startup-cleanup'',', '') WHERE type='table' AND name='sessions'; PRAGMA writable_schema=RESET; PRAGMA user_version = 55;`)
	schemaTestMust(t, connection.Close())
	forgetVerifiedSchema(path)
	upgraded := schemaTestWriter(t, path)
	schemaTestMustFail(t, schemaTestState(t, upgraded).ensureSupportedBy(55), "a revision-55 build")
	schemaTestMust(t, upgraded.Close())
	state := schemaTestLoadState(t, path)
	if policy := schemaTestSession(t, state, "all").Subagents; !reflect.DeepEqual(policy, &core.SubagentPolicy{Mode: core.SubagentPolicyMjolnir}) {
		t.Fatalf("all: %#v", policy)
	}
	if policy := schemaTestSession(t, state, "native").Subagents; !reflect.DeepEqual(policy, &core.SubagentPolicy{Mode: core.SubagentPolicyNative}) {
		t.Fatalf("native: %#v", policy)
	}
	if policy := schemaTestSession(t, state, "unset").Subagents; policy != nil {
		t.Fatalf("unset: %#v", policy)
	}
	if policy := state.LastSubagentPolicyFor("codex"); !reflect.DeepEqual(policy, core.SubagentPolicy{Mode: core.SubagentPolicyNative}) {
		t.Fatalf("remembered %#v", policy)
	}
}

func TestQuotaHistoryMigrationIsAtomicAndPreservesCompatibilityWithPreviousWriters(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "quota-history.sqlite3")
	schemaTestMust(t, schemaTestWriter(t, path).Close())
	stampSchemaVersion(t, path, 102)
	connection := schemaTestOpen(t, path)
	schemaTestExec(t, connection, `INSERT INTO quota_reset_cache VALUES ('account', '{"windows":[]}');
             CREATE TRIGGER fail_quota_history BEFORE INSERT ON schema_migrations WHEN NEW.version=103
                 BEGIN SELECT RAISE(ABORT,'quota history migration'); END;`)
	schemaTestMustFail(t, migrateSchema(connection, nil), "the interrupted migration")
	schemaTestExec(t, connection, "ROLLBACK; DROP TRIGGER fail_quota_history;")
	if revision := schemaTestState(t, connection).revision; revision != 102 {
		t.Fatalf("revision %d", revision)
	}
	if schemaTestBool(t, connection, `SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE name='quota_history')`) {
		t.Fatal("the interrupted migration left quota_history")
	}
	schemaTestMust(t, migrateSchema(connection, nil))
	schema := schemaTestState(t, connection)
	schemaTestExpectState(t, schema, schemaVersion, minimumCompatibleVersion)
	schemaTestMust(t, schema.ensureSupportedBy(minimumCompatibleVersion))
	if body := schemaTestText(t, connection, `SELECT body FROM quota_reset_cache WHERE identity='account'`); body != `{"windows":[]}` {
		t.Fatalf("cache %s", body)
	}

	// Revision 102 writes this cache and session state, but never history.
	// Observations have no foreign keys to operational records.
	schemaTestExec(t, connection, `INSERT INTO quota_history(identity,profile_id,harness,sampled_at_epoch_seconds,body)
                 VALUES ('account','codex','codex',123,'{"windows":[]}');
             UPDATE quota_reset_cache SET body='{}' WHERE identity='account';`)
	record := TestSession("kept", "project")
	schemaTestSaveSession(t, path, record)
	record.Title = "Updated by the existing writer"
	schemaTestSaveSession(t, path, record)
	schemaTestExec(t, connection, "DELETE FROM sessions WHERE session_id=?1", record.ID)
	if body := schemaTestText(t, connection, "SELECT body FROM quota_history"); body != `{"windows":[]}` {
		t.Fatalf("history %s", body)
	}
}

func TestRestartHandoffMigrationPreservesLegacyIntentsAndRefusesOldRecovery(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "restart-handoff.sqlite3")
	schemaTestMust(t, schemaTestWriter(t, path).Close())
	stampSchemaVersion(t, path, 101)
	connection := schemaTestOpen(t, path)
	schemaTestExec(t, connection, `INSERT INTO session_contexts(session_id,bundle_id,created_at) VALUES ('kept','project','now');
             INSERT INTO sessions(session_id,title,harness_kind,last_profile,target_template_id,state,updated_at)
                 VALUES ('kept','Keep my work','codex','codex','podman','closing','now');
             INSERT INTO session_restart_intents(session_id,operation_id,phase,updated_at,checkpoint_sha256,checkpoint_started)
                 VALUES ('kept','restart-kept','stopping','now','sealed-sha',1);
             CREATE TRIGGER fail_restart_handoff BEFORE INSERT ON schema_migrations WHEN NEW.version=102
                 BEGIN SELECT RAISE(ABORT,'restart handoff migration'); END;`)
	schemaTestMustFail(t, migrateSchema(connection, nil), "the interrupted migration")
	schemaTestExec(t, connection, "ROLLBACK; DROP TRIGGER fail_restart_handoff;")
	schema := schemaTestState(t, connection)
	schemaTestExpectState(t, schema, 101, 101)
	if schemaTestHasColumn(t, connection, "session_restart_intents", "handoff_json") {
		t.Fatal("the interrupted migration added handoff_json")
	}
	schemaTestMust(t, migrateSchema(connection, nil))
	schema = schemaTestState(t, connection)
	schemaTestExpectState(t, schema, schemaVersion, minimumCompatibleVersion)
	schemaTestMustFail(t, schema.ensureSupportedBy(101), "a revision-101 build")
	intent, err := loadSessionRestartWith(connection, "kept")
	schemaTestMust(t, err)
	if intent == nil {
		t.Fatal("the restart intent is gone")
	}
	if intent.OperationID != "restart-kept" || intent.CheckpointSHA256 == nil || *intent.CheckpointSHA256 != "sealed-sha" ||
		intent.Handoff != nil || !intent.CheckpointStarted {
		t.Fatalf("intent %#v", intent)
	}
}

func TestProfileSubagentPreferenceMigrationPreservesFallbackAndRefusesOldWriters(t *testing.T) {
	native := core.SubagentPolicy{Mode: core.SubagentPolicyNative}
	for _, c := range []struct {
		name             string
		remembered       *core.SubagentPolicy
		failFirstAttempt bool
	}{
		{"populated", &native, true},
		{"empty", nil, false},
	} {
		directory := t.TempDir()
		path := filepath.Join(directory, c.name+".sqlite3")
		schemaTestMust(t, schemaTestWriter(t, path).Close())
		stampSchemaVersion(t, path, 100)
		legacy := schemaTestOpen(t, path)
		if c.remembered != nil {
			schemaTestExec(t, legacy, `INSERT INTO subagent_preference(singleton, policy) VALUES(1, ?1)`, schemaTestJSON(t, *c.remembered))
		}
		if c.failFirstAttempt {
			schemaTestExec(t, legacy, `CREATE TRIGGER fail_profile_preference_migration
                     BEFORE INSERT ON schema_migrations WHEN NEW.version=101
                     BEGIN SELECT RAISE(ABORT,'profile preference migration'); END;`)
			schemaTestMustFail(t, migrateSchema(legacy, nil), "the interrupted migration")
			schemaTestExec(t, legacy, `ROLLBACK; DROP TRIGGER fail_profile_preference_migration;`)
			interrupted := schemaTestState(t, legacy)
			schemaTestExpectState(t, interrupted, 100, 100)
			if schemaTestHasColumn(t, legacy, "subagent_preference", "profile_id") {
				t.Fatal("the interrupted migration added profile_id")
			}
		}
		schemaTestMust(t, migrateSchema(legacy, nil))
		schema := schemaTestState(t, legacy)
		schemaTestExpectState(t, schema, schemaVersion, minimumCompatibleVersion)
		schemaTestMustFail(t, schema.ensureSupportedBy(100), "a revision-100 build")
		if !schemaTestHasColumn(t, legacy, "subagent_preference", "profile_id") {
			t.Fatal("profile_id is missing")
		}
		if schemaTestHasColumn(t, legacy, "subagent_preference", "singleton") {
			t.Fatal("singleton remains")
		}
		schemaTestMust(t, legacy.Close())

		state := schemaTestLoadState(t, path)
		remembered, ok := state.LastSubagentPolicies[""]
		if ok != (c.remembered != nil) || (ok && !reflect.DeepEqual(remembered, *c.remembered)) {
			t.Fatalf("%s: remembered %#v", c.name, remembered)
		}
	}
}

func TestSteeringMigrationRefusesBuildsThatCannotReadReturnedSteers(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "steering-migration.sqlite3")
	record := session("steered-session", "project")
	schemaTestSaveSession(t, path, record)
	connection := schemaTestOpen(t, path)
	restoreGithubV166Schema(t, connection)
	restorePre153TranscriptLayout(t, connection)
	restoreGithubV84Schema(t, connection)
	restorePre101SubagentPreference(t, connection)
	restoreReviewStateSchema(t, connection, 47)
	schemaTestExec(t, connection, `DROP TRIGGER IF EXISTS temp.mj_observe_materialized_sessions_UPDATE; ALTER TABLE materialized_sessions DROP COLUMN last_command_result_json; ALTER TABLE sessions DROP COLUMN close_kind; DELETE FROM schema_migrations WHERE version >= 48;
             UPDATE schema_compatibility SET minimum_compatible_version = 47;
             DROP TABLE IF EXISTS operator_away_requests; DROP TABLE IF EXISTS operator_away_workers; DROP TABLE IF EXISTS operator_away; DROP TABLE IF EXISTS subagent_accounting; DROP TABLE IF EXISTS session_turn_selections; ALTER TABLE subagent_sessions DROP COLUMN notification_epoch; ALTER TABLE session_restart_intents DROP COLUMN automatic; ALTER TABLE session_restart_intents DROP COLUMN container_upgrade_json; ALTER TABLE mailbox_outbox DROP COLUMN failure; PRAGMA writable_schema=ON; UPDATE sqlite_schema SET sql=replace(sql, '''startup-cleanup'',', '') WHERE type='table' AND name='sessions'; PRAGMA writable_schema=RESET; PRAGMA user_version = 47;`)
	schemaTestMust(t, connection.Close())
	forgetVerifiedSchema(path)
	upgraded := schemaTestWriter(t, path)
	schema := schemaTestState(t, upgraded)
	schemaTestExpectState(t, schema, schemaVersion, minimumCompatibleVersion)
	schemaTestIncompatible(t, schema.ensureSupportedBy(47), minimumCompatibleVersion)
	schemaTestMust(t, upgraded.Close())
	// The upgrade records `local` on a local placement, and the priority
	// redesign migration discards a stopped session's decisions once.
	local := core.MachineID(core.LocalMachineID)
	record.MachineID = &local
	record.DecisionsEpoch = 1
	if loaded := schemaTestSession(t, schemaTestLoadState(t, path), record.ID); !reflect.DeepEqual(loaded, record) {
		t.Fatalf("loaded %#v\nwant %#v", loaded, record)
	}
}

func TestDurableTargetMigrationPreservesSessionsAndRefusesPreviousBuilds(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "target-migration.sqlite3")
	record := session("preserved-session", "project")
	schemaTestSaveSession(t, path, record)
	connection := schemaTestOpen(t, path)
	restoreGithubV166Schema(t, connection)
	restorePre153TranscriptLayout(t, connection)
	restoreGithubV84Schema(t, connection)
	restorePre101SubagentPreference(t, connection)
	restoreReviewStateSchema(t, connection, 45)
	schemaTestExec(t, connection, `ALTER TABLE sessions DROP COLUMN target_runtime_json;
             DROP TRIGGER IF EXISTS temp.mj_observe_materialized_sessions_UPDATE; ALTER TABLE materialized_sessions DROP COLUMN last_command_result_json; ALTER TABLE sessions DROP COLUMN close_kind; DELETE FROM schema_migrations WHERE version >= 46;
             UPDATE schema_compatibility SET minimum_compatible_version = 44;
             DROP TABLE IF EXISTS operator_away_requests; DROP TABLE IF EXISTS operator_away_workers; DROP TABLE IF EXISTS operator_away; DROP TABLE IF EXISTS subagent_accounting; DROP TABLE IF EXISTS session_turn_selections; ALTER TABLE subagent_sessions DROP COLUMN notification_epoch; ALTER TABLE session_restart_intents DROP COLUMN automatic; ALTER TABLE session_restart_intents DROP COLUMN container_upgrade_json; ALTER TABLE mailbox_outbox DROP COLUMN failure; PRAGMA writable_schema=ON; UPDATE sqlite_schema SET sql=replace(sql, '''startup-cleanup'',', '') WHERE type='table' AND name='sessions'; PRAGMA writable_schema=RESET; PRAGMA user_version = 45;`)
	forgetVerifiedSchema(path)
	upgraded := schemaTestWriter(t, path)
	schema := schemaTestState(t, upgraded)
	schemaTestExpectState(t, schema, schemaVersion, minimumCompatibleVersion)
	schemaTestIncompatible(t, schema.ensureSupportedBy(45), minimumCompatibleVersion)
	schemaTestMust(t, upgraded.Close())
	// The upgrade records `local` on a local placement, and the priority
	// redesign migration discards a stopped session's decisions once.
	local := core.MachineID(core.LocalMachineID)
	record.MachineID = &local
	record.DecisionsEpoch = 1
	if restored := schemaTestSession(t, schemaTestLoadState(t, path), record.ID); !reflect.DeepEqual(restored, record) {
		t.Fatalf("restored %#v\nwant %#v", restored, record)
	}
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

func TestPermissionCallIdsRaiseTheStoreCompatibilityFloor(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "mj.sqlite3")
	record := session("approval", "project")
	record.State = core.SessionStateStopped
	schemaTestSaveSession(t, path, record)
	request, err := core.ElicitationRequestFromACPParams("tool-permission-0", json.RawMessage(`{
		"mode": "form", "sessionId": "approval", "message": "Run it?",
		"requestedSchema": {"type":"object", "required":["choice"],"properties":{
			"choice":{"type":"string", "oneOf":[{"const":"approved", "title":"Yes"}]}}}
	}`))
	schemaTestMust(t, err)
	request.ToolPermission = &core.ToolPermissionForm{Skip: true, ToolCallID: nil}
	materialized := MaterializedSession("approval")
	materialized.PendingElicitations = []core.ElicitationRequest{request}
	schemaTestMust(t, SaveMaterializedSessionTo(path, &materialized))

	stampSchemaVersion(t, path, 142)
	previous := schemaTestState(t, schemaTestOpen(t, path))
	if schemaTestFloor(previous) != 142 {
		t.Fatalf("floor %d", schemaTestFloor(previous))
	}
	schemaTestMust(t, previous.ensureSupportedBy(142))
	upgraded := schemaTestWriter(t, path)
	schema := schemaTestState(t, upgraded)
	if schema.revision != schemaVersion {
		t.Fatalf("revision %d", schema.revision)
	}
	// A later breaking revision can raise the floor further.
	schemaTestIncompatible(t, schema.ensureSupportedBy(142), minimumCompatibleVersion)
	schemaTestMust(t, upgraded.Close())

	load := func() *core.MaterializedSession {
		loaded, err := LoadMaterializedSessionFrom(path, "approval")
		schemaTestMust(t, err)
		if loaded == nil {
			t.Fatal("the materialized session is gone")
		}
		return loaded
	}
	if pending := load().PendingElicitations; !reflect.DeepEqual(pending, []core.ElicitationRequest{request}) {
		t.Fatalf("pending %#v", pending)
	}
	callID := "call-1"
	request.ToolPermission.ToolCallID = &callID
	materialized.PendingElicitations = []core.ElicitationRequest{request}
	schemaTestMust(t, SaveMaterializedSessionTo(path, &materialized))
	if pending := load().PendingElicitations; !reflect.DeepEqual(pending, []core.ElicitationRequest{request}) {
		t.Fatalf("pending %#v", pending)
	}
}

// A revision-218 store keeps its pending question in English. A question saved
// or projected later keeps its words until it is answered, and words an older
// daemon left behind when it replaced the question do not count.
func TestPendingQuestionWordsForwardMigration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.sqlite3")
	record := session("asking", "project")
	schemaTestMust(t, SaveSessionTo(path, &record))
	saved := MaterializedSession("asking")
	schemaTestMust(t, SaveMaterializedSessionTo(path, &saved))
	previous := schemaTestOpen(t, path)
	schemaTestExec(t, previous, "ALTER TABLE materialized_sessions DROP COLUMN pending_elicitation_words")
	rewindSchemaMetadata(t, previous, elicitationWordsRevision-1)
	schemaTestMust(t, previous.Close())
	connection := schemaTestWriter(t, path)
	schemaTestExpectState(t, schemaTestState(t, connection), schemaVersion, minimumCompatibleVersion)

	message := l10n.Msg("Review failed: %s", "the reviewer stopped")
	worded := core.ElicitationRequest{ID: "form-1", Message: message.English(), Fields: []core.ElicitationField{}, Words: &core.ElicitationWords{Message: &message}}
	french := l10n.For("fr")
	expect := func(when string, want ...string) {
		t.Helper()
		loaded, err := LoadMaterializedSessionFrom(path, "asking")
		schemaTestMust(t, err)
		var shown []string
		for _, request := range loaded.QuestionsIn(french).PendingElicitations {
			shown = append(shown, request.Message)
		}
		if !slices.Equal(shown, want) {
			t.Fatalf("%s: the questions read in French %q, want %q", when, shown, want)
		}
	}
	expect("after the migration", "Choose one")

	saved.PendingElicitations = append(saved.PendingElicitations, worded)
	schemaTestMust(t, SaveMaterializedSessionTo(path, &saved))
	expect("saved whole", "Choose one", message.In(french))

	ordinal := saved.AppliedEventOrdinal
	digest := saved.AppliedEventDigest
	project := func(pending ...core.ElicitationRequest) {
		t.Helper()
		if pending == nil {
			pending = []core.ElicitationRequest{}
		}
		ordinal++
		_, err := applyProjectionEventTest(path, "asking", ordinal, digest, EventDigest(ordinal), &core.MaterializedSessionMutation{PendingElicitations: &pending})
		schemaTestMust(t, err)
		digest = EventDigest(ordinal)
	}
	project()
	expect("answered")
	if left := schemaTestInt(t, connection, "SELECT count(*) FROM materialized_sessions WHERE pending_elicitation_words IS NOT NULL"); left != 0 {
		t.Fatal("the answered question left its words behind")
	}
	project(worded)
	expect("projected", message.In(french))

	schemaTestExec(t, connection, `UPDATE materialized_sessions SET pending_elicitations_json=replace(pending_elicitations_json, 'Review failed', 'Backup failed')`)
	expect("replaced by an older daemon", "Backup failed: the reviewer stopped")
	schemaTestExec(t, connection, `UPDATE materialized_sessions SET pending_elicitation_words='{"form-1":7}'`)
	expect("words that cannot be read", "Backup failed: the reviewer stopped")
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

func TestCompatibleFailureReceiptsAreInvalidatedByFailureWriters(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "mj.sqlite3")
	record := session("failure", "project")
	record.State = core.SessionStateStopped
	failure := "resume failed"
	record.LastError = &failure
	schemaTestSaveSession(t, path, record)
	stampSchemaVersion(t, path, 130)
	connection := schemaTestWriter(t, path)
	if floor := schemaTestFloor(schemaTestState(t, connection)); floor != minimumCompatibleVersion {
		t.Fatalf("floor %d", floor)
	}
	receipt := schemaTestJSON(t, core.FailureIdentityOf(&record))
	schemaTestExec(t, connection, `UPDATE sessions SET dismissed_failure_json=?1 WHERE session_id='failure'`, receipt)
	// The real upsert names state/error even when only unrelated fields
	// change; it must preserve the receipt for that same failure.
	record.Title = "renamed"
	record.DraftInput = "draft"
	schemaTestSaveSession(t, path, record)
	if dismissed := schemaTestSession(t, schemaTestLoadState(t, path), "failure").DismissedFailure; !reflect.DeepEqual(dismissed, core.FailureIdentityOf(&record)) {
		t.Fatalf("dismissed %#v", dismissed)
	}
	// A retry passes through a different state before failing identically.
	record.State = core.SessionStateProvisioning
	schemaTestSaveSession(t, path, record)
	record.State = core.SessionStateStopped
	schemaTestSaveSession(t, path, record)
	if dismissed := schemaTestSession(t, schemaTestLoadState(t, path), "failure").DismissedFailure; dismissed != nil {
		t.Fatalf("dismissed %#v", dismissed)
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
			Run(t)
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

func TestCreateIntentMigrationKeepsOlderWritersWorkingAndSettlesWithTheSession(t *testing.T) {
	const name = "TestCreateIntentMigrationKeepsOlderWritersWorkingAndSettlesWithTheSession"
	const child = "MJ_TEST_CREATE_INTENT_MIGRATION"
	if _, ok := os.LookupEnv(child); !ok {
		directory := t.TempDir()
		targets.NewIsolatedTest(targets.TestName("store::database::schema::reader_tests", name)).
			IsolatedStore(directory).
			Env(child, "1").
			Run(t)
		return
	}
	path := filepath.Join(core.CurrentDataLayout().Root(), "create-intent-compat.sqlite3")
	existing := session("existing", "project")
	existing.State = core.SessionStateProvisioning
	schemaTestSaveSession(t, path, existing)
	stampSchemaVersion(t, path, 133)
	// A revision-133 daemon fails the provisioning session and rewrites the row.
	old := schemaTestOpen(t, path)
	schemaTestExec(t, old, `UPDATE sessions SET state='error' WHERE session_id='existing'`)
	schemaTestMust(t, old.Close())
	writer := schemaTestWriter(t, path)
	schemaTestExpectState(t, schemaTestState(t, writer), schemaVersion, minimumCompatibleVersion)
	schemaTestMust(t, writer.Close())
	intents := func(path string) []string {
		connection := schemaTestOpen(t, path)
		defer connection.Close()
		return schemaTestTexts(t, connection, `SELECT session_id FROM session_create_intents ORDER BY session_id`)
	}
	if found := intents(path); len(found) != 0 {
		t.Fatalf("intents %v", found)
	}
	created := session("created", "project")
	created.State = core.SessionStateProvisioning
	schemaTestMust(t, saveNewSessionTo(path, &created, nil, true, false))
	if found := intents(path); !slices.Equal(found, []string{"created"}) {
		t.Fatalf("intents %v", found)
	}
	// Provisioning writes keep it, including the move to Disconnected.
	created.State = core.SessionStateDisconnected
	schemaTestSaveSession(t, path, created)
	schemaTestMust(t, saveLifecycleSessionTo(path, &created))
	if found := intents(path); !slices.Equal(found, []string{"created"}) {
		t.Fatalf("intents %v", found)
	}
	// Committing or failing for good settles it with the same write.
	created.State = core.SessionStateRunning
	_, err := markSessionWorkerConnectedTo(path, "created", nil, "now", false)
	schemaTestMust(t, err)
	if found := intents(path); len(found) != 0 {
		t.Fatalf("intents %v", found)
	}
	failed := session("failed", "project")
	failed.State = core.SessionStateProvisioning
	schemaTestMust(t, saveNewSessionTo(path, &failed, nil, false, false))
	failed.State = core.SessionStateError
	schemaTestMust(t, saveLifecycleSessionTo(path, &failed))
	if found := intents(path); len(found) != 0 {
		t.Fatalf("intents %v", found)
	}
}

func TestSpawnProvenanceUpgradePreservesHistoricalChildrenAndRefusesOlderWriters(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "spawn-provenance.sqlite3")
	_, child := subagentPair(t, path)
	stampSchemaVersion(t, path, 175)
	connection := schemaTestOpen(t, path)
	state := schemaTestState(t, connection)
	schemaTestMust(t, state.ensureSupportedBy(175))
	schemaTestMust(t, migrateSchema(connection, nil))
	state = schemaTestState(t, connection)
	if state.revision != schemaVersion {
		t.Fatalf("revision %d", state.revision)
	}
	schemaTestMustFail(t, state.ensureSupportedBy(175), "a revision-175 build")
	schemaTestMustFail(t, state.ensureSupportedBy(interruptConsentRevision), "a revision-184 build")
	schemaTestMust(t, state.ensureSupportedBy(schemaVersion))
	var encoded string
	schemaTestRow(t, connection, "SELECT record_json FROM subagent_sessions WHERE child_session_id=?1", []any{child.ID}, &encoded)
	var record core.SubagentRecord
	schemaTestMust(t, json.Unmarshal([]byte(encoded), &record))
	if record.SpawnWorktree != nil {
		t.Fatalf("spawn_worktree %+v", record.SpawnWorktree)
	}
	if record.TaskType != nil {
		t.Fatalf("task_type %q", *record.TaskType)
	}
	if record.InitialPrompt != "say ready" {
		t.Fatalf("initial_prompt %q", record.InitialPrompt)
	}
}

func TestHistoryOnlySuspendIntentMigrationRefusesOlderReaders(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "store.sqlite")
	record := session("history-intent", "project")
	schemaTestMust(t, SaveSessionTo(path, &record))
	connection := schemaTestOpen(t, path)
	schemaTestExec(t, connection, `ALTER TABLE session_suspend_generations DROP COLUMN history_only;
            INSERT INTO session_suspend_generations(session_id, generation) VALUES ('history-intent', 1);`)
	schemaTestMust(t, connection.Close())
	stampSchemaVersion(t, path, mirrorSealRevision)
	connection = schemaTestWriter(t, path)
	state := schemaTestState(t, connection)
	schemaTestExpectState(t, state, schemaVersion, minimumCompatibleVersion)
	schemaTestMustFail(t, state.ensureSupportedBy(historyOnlyIntentRevision-1), "a pre-178 build")
	var history bool
	schemaTestRow(t, connection, "SELECT history_only FROM session_suspend_generations WHERE session_id='history-intent'", nil, &history)
	if history {
		t.Fatal("a migrated intent is not history-only")
	}
	schemaTestExec(t, connection, "UPDATE session_suspend_generations SET history_only=1 WHERE session_id='history-intent'")
	schemaTestExec(t, connection, "INSERT INTO session_suspend_generations(session_id, generation) VALUES ('history-intent', 2) ON CONFLICT(session_id) DO UPDATE SET generation=excluded.generation")
	schemaTestRow(t, connection, "SELECT history_only FROM session_suspend_generations WHERE session_id='history-intent'", nil, &history)
	if !history {
		t.Fatal("an older writer's upsert cleared history_only")
	}
}

func TestProjectionGenerationMigrationDefaultsExistingRowsAndRefusesRevision180(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "store.sqlite")
	record := session("projection-generation", "project")
	schemaTestMust(t, saveNewSessionTo(path, &record, nil, false, false))
	connection := schemaTestOpen(t, path)
	schemaTestExec(t, connection, "ALTER TABLE materialized_sessions DROP COLUMN projection_generation;")
	schemaTestMust(t, connection.Close())
	stampSchemaVersion(t, path, lifecycleMirrorIntentRevision)
	connection = schemaTestWriter(t, path)
	var generation int64
	schemaTestRow(t, connection, "SELECT projection_generation FROM materialized_sessions WHERE session_id='projection-generation'", nil, &generation)
	if generation != 0 {
		t.Fatalf("generation %d", generation)
	}
	state := schemaTestState(t, connection)
	schemaTestExpectState(t, state, schemaVersion, minimumCompatibleVersion)
	schemaTestMustFail(t, state.ensureSupportedBy(lifecycleMirrorIntentRevision), "a revision-180 build")
}

func TestTurnSelectionStartMigrationPreservesLegacyWrites(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "selection-start.sqlite")
	record := session("root", "project")
	nativeSessionID := "native-root"
	record.NativeSessionID = &nativeSessionID
	schemaTestMust(t, SaveSessionTo(path, &record))
	connection := schemaTestOpen(t, path)
	schemaTestExec(t, connection, "INSERT INTO session_turn_selections(session_id,command_id) VALUES ('root','legacy'); ALTER TABLE session_turn_selections DROP COLUMN started_at_ms;")
	schemaTestMust(t, connection.Close())
	stampSchemaVersion(t, path, ProjectionGenerationRevision)
	connection = schemaTestWriter(t, path)
	state := schemaTestState(t, connection)
	schemaTestExpectState(t, state, schemaVersion, minimumCompatibleVersion)
	schemaTestMustFail(t, state.ensureSupportedBy(ProjectionGenerationRevision), "a revision-181 build")
	start := schemaTestOptionalInt(t, connection, "SELECT started_at_ms FROM session_turn_selections WHERE session_id='root' AND command_id='legacy'")
	if start != nil {
		t.Fatalf("start %d", *start)
	}
	// The conversation log is backfilled from the rows that already named a
	// conversation, so a session that is not running keeps its own.
	logged := schemaTestTexts(t, connection, "SELECT native_session_id FROM session_native_conversations WHERE session_id='root'")
	if !slices.Equal(logged, []string{"native-root"}) {
		t.Fatalf("logged %v", logged)
	}
	schemaTestExec(t, connection, "INSERT INTO session_turn_selections(session_id,command_id) VALUES ('root','older-writer')")
	schemaTestExec(t, connection, "UPDATE session_turn_selections SET model='model' WHERE session_id='root' AND command_id='legacy'")
}

func TestLifecycleMirrorIntentMigrationRefusesOlderReaders(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "store.sqlite")
	record := session("lifecycle-intent", "project")
	schemaTestMust(t, SaveSessionTo(path, &record))
	connection := schemaTestOpen(t, path)
	schemaTestExec(t, connection, "INSERT INTO session_suspend_generations(session_id, generation) VALUES ('lifecycle-intent', 1)")
	schemaTestMust(t, connection.Close())
	stampSchemaVersion(t, path, mailboxAttemptRevision)
	connection = schemaTestWriter(t, path)
	state := schemaTestState(t, connection)
	schemaTestExpectState(t, state, schemaVersion, minimumCompatibleVersion)
	schemaTestMustFail(t, state.ensureSupportedBy(lifecycleMirrorIntentRevision-1), "a pre-180 build")
	generation := schemaTestInt(t, connection, "SELECT generation FROM session_suspend_generations WHERE session_id='lifecycle-intent'")
	if generation != 1 {
		t.Fatalf("generation %d", generation)
	}
}

func TestMirrorOnlyStoppedSessionSurvivesBreakingSealMigration(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "store.sqlite")
	record := session("mirror-floor", "project")
	record.State = core.SessionStateStopped
	schemaTestSaveSession(t, path, record)
	connection := schemaTestOpen(t, path)
	schemaTestExec(t, connection, "INSERT INTO session_mirrors (session_id,generation,capture_ordinal,published_at,build_dir,manifest_json) VALUES ('mirror-floor', 7, 3, 'now', 'build', '{}')")
	schemaTestExec(t, connection, "DROP TABLE session_mirror_seals")
	schemaTestMust(t, connection.Close())
	stampSchemaVersion(t, path, 172)
	connection = schemaTestWriter(t, path)
	state := schemaTestState(t, connection)
	if state.revision != schemaVersion {
		t.Fatalf("revision %d", state.revision)
	}
	if state.minimumCompatible == nil || *state.minimumCompatible != minimumCompatibleVersion {
		t.Fatalf("minimum compatible %v", state.minimumCompatible)
	}
	schemaTestMustFail(t, state.ensureSupportedBy(172), "a revision-172 build")
	var generation int64
	var buildDir string
	schemaTestRow(t, connection, "SELECT generation, build_dir FROM session_mirrors WHERE session_id='mirror-floor'", nil, &generation, &buildDir)
	if generation != 7 || buildDir != "build" {
		t.Fatalf("stored (%d, %q)", generation, buildDir)
	}
	if has, err := hasCheckpointWith(connection, "mirror-floor"); err != nil || !has {
		t.Fatalf("has checkpoint %v, %v", has, err)
	}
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
	schemaTestExec(t, connection, "INSERT INTO session_mirrors (session_id,generation,capture_ordinal,published_at,build_dir,manifest_json) VALUES ('mirror-migration', 1, 2, 'now', 'build', '{}')")
	schemaTestExec(t, connection, "UPDATE sessions SET title='old writer' WHERE session_id='mirror-migration'")
	if title := schemaTestText(t, connection, "SELECT title FROM sessions WHERE session_id='mirror-migration'"); title != "old writer" {
		t.Fatalf("title %q", title)
	}
	if build := schemaTestText(t, connection, "SELECT build_dir FROM session_mirrors WHERE session_id='mirror-migration'"); build != "build" {
		t.Fatalf("build %q", build)
	}
}

func TestOlderReadersAndReopenedWritersPreserveACompatibleFutureSchema(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "mj.sqlite3")
	connection := schemaTestWriter(t, path)
	schemaTestExec(t, connection, `CREATE TABLE future_feature(value TEXT NOT NULL);
                 INSERT INTO future_feature VALUES ('preserve me');`)
	schemaTestMust(t, connection.Close())
	advanceTestSchema(t, path, schemaVersion+1, schemaVersion)

	reader := schemaTestReader(t, path)
	if value := schemaTestText(t, reader, "SELECT value FROM future_feature"); value != "preserve me" {
		t.Fatalf("value %q", value)
	}
	if _, err := reader.Exec("DELETE FROM future_feature"); err == nil {
		t.Fatal("a reader deleted rows")
	}
	reader.Close()

	// A repair would recreate this deliberately removed trigger. A future
	// schema is authoritative even when it differs from our own repairs.
	raw := schemaTestOpen(t, path)
	schemaTestExec(t, raw, "DROP TRIGGER session_contexts_workspace_update;")
	schemaTestMust(t, raw.Close())
	writer := schemaTestWriter(t, path)
	if schemaTestBool(t, writer, `SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE name = 'session_contexts_workspace_update')`) {
		t.Fatal("a writer repaired a future schema")
	}
	if value := schemaTestText(t, writer, "SELECT value FROM future_feature"); value != "preserve me" {
		t.Fatalf("value %q", value)
	}
	state := schemaTestState(t, writer)
	schemaTestExpectState(t, state, schemaVersion+1, schemaVersion)
}

// schemaTestValue is a JSON object or value as serde_json::Value, for the
// fixtures below that edit stored JSON the way an older build wrote it.
func schemaTestValue(t testing.TB, value any) map[string]any {
	t.Helper()
	var object map[string]any
	schemaTestMust(t, json.Unmarshal([]byte(schemaTestJSON(t, value)), &object))
	return object
}

func schemaTestClone(t testing.TB, value map[string]any) map[string]any {
	t.Helper()
	return schemaTestValue(t, value)
}

func TestOutcomeFactsMigrationRaisesTheFloor(t *testing.T) {
	// Exercise the removed-column migration against the previous writer's data,
	// including its applied snapshot, before checking older-store refusal.
	text := func(value string) *string { return &value }
	sizes := func(cpus uint64, memory uint64) *[2]uint64 { return &[2]uint64{cpus, memory} }
	cases := []struct {
		id         string
		cpus       *string
		memory     *string
		allocation core.SessionResourceAllocation
		expected   *[2]uint64
	}{
		{"whole", text("4"), text("8g"), nil, sizes(4, 8<<30)},
		{"fraction", text("1.5"), text("700m"), nil, sizes(2, 700<<20)},
		{"partial", text("6"), nil, core.SessionResourceAllocationContainer{Cpus: 2, MemoryBytes: 4 << 30}, sizes(6, 4<<30)},
		{"missing", text("6"), nil, nil, nil},
		{"invalid", nil, text("lots"), nil, nil},
		{"ec2", text("4"), text("8g"), core.SessionResourceAllocationAwsEc2{InstanceType: "m5.large", Vcpus: 2, MemoryBytes: 8 << 30}, nil},
	}
	fixture := t.TempDir()
	oldPath := filepath.Join(fixture, "sizes.sqlite3")
	for _, c := range cases {
		record := session(c.id, "project")
		record.ResourceAllocation = c.allocation
		schemaTestSaveSession(t, oldPath, record)
	}
	stampSchemaVersion(t, oldPath, 130)
	raw := schemaTestOpen(t, oldPath)
	for _, c := range cases {
		schemaTestExec(t, raw, `UPDATE sessions SET container_cpus=?2,container_memory=?3 WHERE session_id=?1`, c.id, c.cpus, c.memory)
	}
	schemaTestExec(t, raw, "UPDATE sessions SET target_runtime_json=?1 WHERE session_id='whole'",
		`{"kind":"local-podman","container_settings":{"additional_mounts":[],"resource_allocation":null,"cpus":"3","memory":"6g"}}`)
	runtimeValue := schemaTestValue(t, core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateLocalBare{}))
	runtimeValue["environment"].(map[string]any)["container_cpus"] = "keep-this-variable"
	runtimeValue["container_settings"] = map[string]any{"additional_mounts": []any{}, "resource_allocation": nil, "cpus": "3", "memory": "6g"}
	recovery := schemaTestValue(t, session("whole", "project"))
	recovery["resource_allocation"] = map[string]any{"kind": "container", "cpus": 2, "memory_bytes": uint64(4) << 30}
	recovery["container_cpus"] = "1.5"
	recovery["container_memory"] = "700m"
	recovery["target_runtime"] = runtimeValue
	transferSource := schemaTestClone(t, recovery)
	transferSource["container_cpus"] = "6"
	delete(transferSource, "container_memory")
	prepared := map[string]any{"launch_args": []any{}, "runtime": runtimeValue, "state": map[string]any{"phase": "launch_pending"}}
	operation := map[string]any{
		"operation_id": "legacy-size-move", "selection": map[string]any{"session_id": "whole"},
		"source_profile_id": "codex", "source_target_template_id": "local",
		"source_target": nil, "source_native_session_id": nil, "source_additional_mounts": []any{},
		"source_resource_allocation": nil, "destination_target": nil,
		"destination_native_session_id": nil, "destination_store_id": nil,
		"configuration_fingerprint": "kept", "checkpoint": nil, "recovery_session": recovery,
		"prepared_destination": prepared, "queue": "start", "phase": "capturing",
		"queue_admission_started": false, "queue_admission_finished": false,
		"cancellation_requested": false, "created_at": "created", "updated_at": "updated", "error": nil,
	}
	schemaTestExec(t, raw, `INSERT INTO session_moves(session_id,operation_id,operation_json) VALUES('whole','legacy-size-move',?1)`, schemaTestJSON(t, operation))
	schemaTestExec(t, raw, `INSERT INTO retained_move_sources(operation_id,session_id,source_json,exclusions_json,created_at) VALUES('legacy-size-move','whole',?1,'[]','created')`, schemaTestJSON(t, transferSource))
	var environmentID, placementJSON string
	schemaTestRow(t, raw, `SELECT e.environment_id,e.placement_json FROM environments e JOIN environment_bindings b USING(environment_id) WHERE b.session_id='whole'`, nil, &environmentID, &placementJSON)
	var placement map[string]any
	schemaTestMust(t, json.Unmarshal([]byte(placementJSON), &placement))
	placement["runtime"] = runtimeValue
	placement["prepared_destination"] = map[string]any{"operation_id": "legacy-size-move", "destination": prepared}
	schemaTestExec(t, raw, `UPDATE environments SET placement_json=?2 WHERE environment_id=?1`, environmentID, schemaTestJSON(t, placement))
	schemaTestExec(t, raw, `UPDATE environment_workers SET runtime_json=?1 WHERE worker_session_id='whole'`, schemaTestJSON(t, runtimeValue))
	preparing := schemaTestClone(t, operation)
	preparing["operation_id"] = "preparing-size-move"
	preparing["selection"].(map[string]any)["session_id"] = "partial"
	preparing["recovery_session"] = nil
	preparing["prepared_destination"] = nil
	preparing["source_resource_allocation"] = map[string]any{"kind": "container", "cpus": 2, "memory_bytes": uint64(4) << 30}
	schemaTestExec(t, raw, `INSERT INTO session_moves(session_id,operation_id,operation_json) VALUES('partial','preparing-size-move',?1)`, schemaTestJSON(t, preparing))
	changes, err := migrate(raw)
	schemaTestMust(t, err)
	if len(changes) != len(cases)+5 {
		t.Fatalf("changes %d", len(changes))
	}
	if schemaTestHasColumn(t, raw, "sessions", "container_cpus") || schemaTestHasColumn(t, raw, "sessions", "container_memory") {
		t.Fatal("the legacy size columns remain")
	}
	for _, c := range cases {
		var allocation core.SessionResourceAllocation
		if stored := schemaTestOptionalText(t, raw, `SELECT resource_allocation FROM sessions WHERE session_id=?1`, c.id); stored != nil {
			allocation, err = core.UnmarshalSessionResourceAllocationJSON([]byte(*stored))
			schemaTestMust(t, err)
		}
		expected := c.allocation
		if c.expected != nil {
			expected = core.SessionResourceAllocationContainer{Cpus: c.expected[0], MemoryBytes: c.expected[1]}
		}
		if allocation != expected {
			t.Fatalf("%s: allocation %#v, want %#v", c.id, allocation, expected)
		}
	}
	var runtime map[string]any
	schemaTestMust(t, json.Unmarshal([]byte(schemaTestText(t, raw, `SELECT target_runtime_json FROM sessions WHERE session_id='whole'`)), &runtime))
	settings := runtime["container_settings"].(map[string]any)
	if _, ok := settings["cpus"]; ok {
		t.Fatal("cpus remains")
	}
	if _, ok := settings["memory"]; ok {
		t.Fatal("memory remains")
	}
	if allocation := schemaTestJSON(t, settings["resource_allocation"]); allocation != `{"cpus":3,"kind":"container","memory_bytes":6442450944}` {
		t.Fatalf("snapshot allocation %s", allocation)
	}
	preparingMove, err := loadMoveOperationWith(raw, "partial")
	schemaTestMust(t, err)
	if preparingMove == nil || preparingMove.SourceResourceAllocation != (core.SessionResourceAllocationContainer{Cpus: 6, MemoryBytes: 4 << 30}) {
		t.Fatalf("preparing move %#v", preparingMove)
	}
	moved, err := loadMoveOperationWith(raw, "whole")
	schemaTestMust(t, err)
	// Hard-won: #1538: a pre-upgrade Move intent with override keys stopped decoding
	if moved == nil {
		t.Fatal("the migrated durable Move must remain recoverable")
	}
	converted := core.SessionResourceAllocationContainer{Cpus: 2, MemoryBytes: 700 << 20}
	if moved.SourceResourceAllocation != converted {
		t.Fatalf("source allocation %#v", moved.SourceResourceAllocation)
	}
	if moved.RecoverySession.ResourceAllocation != converted {
		t.Fatalf("recovery allocation %#v", moved.RecoverySession.ResourceAllocation)
	}
	expectedSnapshot := core.SessionResourceAllocationContainer{Cpus: 3, MemoryBytes: 6 << 30}
	for _, runtime := range []*core.TargetRuntimeSettings{
		moved.RecoverySession.TargetRuntime,
		&moved.PreparedDestination.Runtime,
	} {
		if runtime.Environment["container_cpus"] != "keep-this-variable" {
			t.Fatalf("environment %v", runtime.Environment)
		}
		if runtime.ContainerSettings.ResourceAllocation != expectedSnapshot {
			t.Fatalf("snapshot %#v", runtime.ContainerSettings.ResourceAllocation)
		}
	}
	var retained core.SessionRecord
	schemaTestMust(t, json.Unmarshal([]byte(schemaTestText(t, raw, `SELECT source_json FROM retained_move_sources WHERE operation_id='legacy-size-move'`)), &retained))
	if retained.ResourceAllocation != (core.SessionResourceAllocationContainer{Cpus: 6, MemoryBytes: 4 << 30}) {
		t.Fatalf("retained allocation %#v", retained.ResourceAllocation)
	}
	if retained.TargetRuntime.ContainerSettings.ResourceAllocation != expectedSnapshot {
		t.Fatalf("retained snapshot %#v", retained.TargetRuntime.ContainerSettings.ResourceAllocation)
	}
	// This store is mid-migration, before `machine_id` exists.
	environment, err := readEnvironmentBeforeMachineID(raw, environmentID)
	schemaTestMust(t, err)
	if environment == nil {
		t.Fatal("the environment is gone")
	}
	if environment.Placement.Runtime.ContainerSettings.ResourceAllocation != expectedSnapshot {
		t.Fatalf("placement snapshot %#v", environment.Placement.Runtime.ContainerSettings.ResourceAllocation)
	}
	if environment.Placement.PreparedDestination.Destination.Runtime.ContainerSettings.ResourceAllocation != expectedSnapshot {
		t.Fatal("prepared destination snapshot")
	}
	var workerRuntime core.TargetRuntimeSettings
	schemaTestMust(t, json.Unmarshal([]byte(schemaTestText(t, raw, `SELECT runtime_json FROM environment_workers WHERE worker_session_id='whole'`)), &workerRuntime))
	if workerRuntime.ContainerSettings.ResourceAllocation != expectedSnapshot {
		t.Fatalf("worker snapshot %#v", workerRuntime.ContainerSettings.ResourceAllocation)
	}
	schema := schemaTestState(t, raw)
	if schemaTestFloor(schema) != 132 {
		t.Fatalf("floor %d", schemaTestFloor(schema))
	}
	schemaTestIncompatible(t, schema.ensureSupportedBy(131), 132)
	directory := t.TempDir()
	path := filepath.Join(directory, "mj.sqlite3")
	schemaTestSaveSession(t, path, session("facts-upgrade", "project"))
	stampSchemaVersion(t, path, 117)
	connection := schemaTestWriter(t, path)
	state := schemaTestState(t, connection)
	schemaTestExpectState(t, state, schemaVersion, minimumCompatibleVersion)
	// A revision-117 build is refused: its decoder of a stored outcome
	// rejects the field a sub-agent's worker adds.
	schemaTestMustFail(t, state.ensureSupportedBy(117), "a revision-117 build")
	schemaTestMustFail(t, state.ensureSupportedBy(118), "a revision-118 build")
	schemaTestMust(t, state.ensureSupportedBy(schemaVersion))
}

func TestGithubCredentialPolicySurvivesMigrationAndRefusesOlderWriters(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "mj.sqlite3")
	record := session("credential-upgrade", "project")
	schemaTestSaveSession(t, path, record)
	stampSchemaVersion(t, path, 118)
	connection := schemaTestWriter(t, path)
	schemaTestMustFail(t, schemaTestState(t, connection).ensureSupportedBy(118), "a revision-118 build")
	schemaTestMust(t, connection.Close())
	if schemaTestSession(t, schemaTestLoadState(t, path), record.ID).NoGithubCredentials {
		t.Fatal("the migration withheld credentials")
	}
	record.NoGithubCredentials = true
	schemaTestSaveSession(t, path, record)
	if !schemaTestSession(t, schemaTestLoadState(t, path), record.ID).NoGithubCredentials {
		t.Fatal("the credential policy was lost")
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
	forgetVerifiedSchema(path)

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

func TestPromptSearchMatchesStoredPromptsAsDrawnAndKeepsThemAsWritten(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mj.sqlite3")
	connection := schemaTestWriter(t, path)
	// Rewind to the revision before, whose index read the prompt as written.
	schemaTestExec(t, connection, `DROP TRIGGER prompt_history_text_insert;
                 DROP TRIGGER prompt_history_text_delete;
                 DROP TRIGGER prompt_history_text_update;
                 DROP TABLE prompt_history_text;
                 ALTER TABLE prompt_history DROP COLUMN search_text;
                 ALTER TABLE prompt_history DROP COLUMN drawn_text;
                 CREATE VIRTUAL TABLE prompt_history_text USING fts5(
                     text, content='prompt_history', content_rowid='history_id',
                     tokenize='trigram');
                 CREATE TRIGGER prompt_history_text_insert
                     AFTER INSERT ON prompt_history BEGIN
                         INSERT INTO prompt_history_text(rowid, text)
                             VALUES (new.history_id, new.text);
                     END;
                 CREATE TRIGGER prompt_history_text_delete
                     AFTER DELETE ON prompt_history BEGIN
                         INSERT INTO prompt_history_text(prompt_history_text, rowid, text)
                             VALUES ('delete', old.history_id, old.text);
                     END;
                 CREATE TRIGGER prompt_history_text_update
                     AFTER UPDATE OF text ON prompt_history BEGIN
                         INSERT INTO prompt_history_text(prompt_history_text, rowid, text)
                             VALUES ('delete', old.history_id, old.text);
                         INSERT INTO prompt_history_text(rowid, text)
                             VALUES (new.history_id, new.text);
                     END;`)
	rewindSchemaMetadata(t, connection, promptHistoryDrawnRevision-1)
	// What the older build stores, in plain SQL.
	insert := func(ordinal int64, text string) {
		t.Helper()
		schemaTestExec(t, connection, `INSERT INTO prompt_history(session_id, event_ordinal, submitted_at, text)
                     VALUES ('top', ?1, 'now', ?2)`, ordinal, text)
	}
	written := "find the nee\x1b[31mdle\x1b[0m in \u05e9\u200f.txt"
	schemaTestExec(t, connection, `INSERT INTO session_contexts(session_id, bundle_id, created_at)
                     VALUES ('top', 'project', 'now');
                 INSERT INTO sessions(session_id, title, harness_kind, last_profile,
                                      target_template_id, state, updated_at)
                     VALUES ('top', 'top', 'codex', 'codex', 'local', 'error', 'now');`)
	insert(1, written)
	insert(2, "plain haystack")
	schemaTestMust(t, connection.Close())
	forgetVerifiedSchema(path)

	connection = schemaTestWriter(t, path)
	state := schemaTestState(t, connection)
	if state.revision != schemaVersion {
		t.Fatalf("revision %d", state.revision)
	}
	if err := state.ensureSupportedBy(minimumCompatibleVersion); err != nil {
		t.Fatalf("the store is readable at the compatibility floor: %v", err)
	}
	expectMatching := func(query string, expected ...string) {
		t.Helper()
		found := schemaTestTexts(t, connection, `SELECT p.text FROM prompt_history_text f
                     JOIN prompt_history p ON p.history_id = f.rowid
                     WHERE prompt_history_text MATCH ?1 ORDER BY f.rowid`, query)
		if !slices.Equal(found, expected) {
			t.Fatalf("%s matched %q, want %q", query, found, expected)
		}
	}
	// Stored prompts keep their text and are found by the words they draw.
	expectMatching(`"needle"`, written)
	expectMatching("\"\u05e9.txt\"", written)
	expectMatching(`"[31m"`)
	expectMatching(`"haystack"`, "plain haystack")
	if drawn := schemaTestTexts(t, connection, `SELECT COALESCE(drawn_text, 'NULL') FROM prompt_history ORDER BY history_id`); !slices.Equal(drawn, []string{"find the needle in \u05e9.txt", "NULL"}) {
		t.Fatalf("drawn_text = %q", drawn)
	}

	// An older build's insert leaves drawn_text empty and is found as
	// written; its delete removes the index entry of a prompt stored drawn.
	insert(3, "older build's nee\x1b[1mdle")
	expectMatching(`"older"`, "older build's nee\x1b[1mdle")
	schemaTestExec(t, connection, `DELETE FROM prompt_history WHERE event_ordinal = 1`)
	expectMatching(`"needle"`)
	if _, err := connection.Exec(`INSERT INTO prompt_history_text(prompt_history_text, rank) VALUES ('integrity-check', 1)`); err != nil {
		t.Fatalf("the index agrees with prompt_history: %v", err)
	}
	// Destroying the session removes the rest from the index.
	schemaTestExec(t, connection, `DELETE FROM sessions WHERE session_id = 'top'`)
	expectMatching(`"older"`)
	expectMatching(`"haystack"`)
}

// The backfill reads the history in batches; every batch boundary falls
// between prompts that need a drawn form and prompts that do not.
func TestPromptDrawnBackfillCoversEveryBatch(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mj.sqlite3")
	connection := schemaTestWriter(t, path)
	schemaTestExec(t, connection, `INSERT INTO session_contexts(session_id, bundle_id, created_at)
                     VALUES ('top', 'project', 'now');
                 INSERT INTO sessions(session_id, title, harness_kind, last_profile,
                                      target_template_id, state, updated_at)
                     VALUES ('top', 'top', 'codex', 'codex', 'local', 'error', 'now');`)
	prompts := []string{
		"plain one",
		"nee\x1b[31mdle two",
		"plain three",
		"nee\u200fdle four",
		"nee\x1b]0;title\x07dle five",
		"plain six",
		"nee\x1b[1mdle seven",
	}
	// As an older build stores them, without drawn_text.
	for ordinal, text := range prompts {
		schemaTestExec(t, connection, `INSERT INTO prompt_history(session_id, event_ordinal, submitted_at, text)
                     VALUES ('top', ?1, 'now', ?2)`, ordinal+1, text)
	}
	tx, err := connection.BeginWith(TransactionImmediate)
	schemaTestMust(t, err)
	schemaTestMust(t, backfillPromptDrawnText(tx, 2))
	schemaTestMust(t, tx.Commit())

	drawn := schemaTestTexts(t, connection, `SELECT COALESCE(drawn_text, 'NULL') FROM prompt_history ORDER BY history_id`)
	want := []string{"NULL", "needle two", "NULL", "needle four", "needle five", "NULL", "needle seven"}
	if !slices.Equal(drawn, want) {
		t.Fatalf("drawn_text = %q, want %q", drawn, want)
	}
	found := schemaTestTexts(t, connection, `SELECT p.text FROM prompt_history_text f
                 JOIN prompt_history p ON p.history_id = f.rowid
                 WHERE prompt_history_text MATCH '"needle"' ORDER BY f.rowid`)
	if !slices.Equal(found, []string{prompts[1], prompts[3], prompts[4], prompts[6]}) {
		t.Fatalf("needle matched %q", found)
	}
	if _, err := connection.Exec(`INSERT INTO prompt_history_text(prompt_history_text, rank) VALUES ('integrity-check', 1)`); err != nil {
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
	forgetVerifiedSchema(path)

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

func TestInvalidCompatibilityMetadataRefusesReadersAndWriters(t *testing.T) {
	for _, alteration := range []string{
		"DROP TABLE schema_compatibility",
		"DELETE FROM schema_compatibility",
		`PRAGMA ignore_check_constraints = ON; UPDATE schema_compatibility SET minimum_compatible_version = 0`,
		`UPDATE schema_compatibility SET minimum_compatible_version = 99999`,
		`PRAGMA ignore_check_constraints = ON; UPDATE schema_compatibility SET singleton = 2`,
		`PRAGMA ignore_check_constraints = ON; INSERT INTO schema_compatibility VALUES (2, 30)`,
		`DROP TABLE schema_compatibility; CREATE TABLE schema_compatibility(singleton, minimum_compatible_version); INSERT INTO schema_compatibility VALUES (1, 'invalid')`,
		`DELETE FROM schema_migrations WHERE version = (SELECT max(version) FROM schema_migrations)`,
	} {
		for _, future := range []bool{false, true} {
			directory := t.TempDir()
			path := filepath.Join(directory, "mj.sqlite3")
			schemaTestMust(t, schemaTestWriter(t, path).Close())
			if future {
				advanceTestSchema(t, path, schemaVersion+1, schemaVersion)
			}
			raw := schemaTestOpen(t, path)
			dropEnvironmentSchema(t, raw)
			dropEnvironmentSchema(t, raw)
			schemaTestExec(t, raw, alteration)
			before := schemaTestInt(t, raw, "PRAGMA schema_version")
			// Exercise the cached path as well as a fresh writer open.
			_, readerErr := openReaderStrict(path)
			_, writerErr := openWriter(path)
			for _, err := range []error{readerErr, writerErr} {
				schemaTestMustFail(t, err, alteration)
				if reason := schemaTestMismatch(t, err).Reason; reason != (core.StoreSchemaMismatchReasonInvalidCompatibilityMetadata{}) {
					t.Fatalf("%s: reason %#v", alteration, reason)
				}
			}
			forgetVerifiedSchema(path)
			if writer, err := openWriter(path); err == nil {
				writer.Close()
				t.Fatalf("%s: a writer opened the store", alteration)
			}
			if after := schemaTestInt(t, raw, "PRAGMA schema_version"); before != after {
				t.Fatalf("a rejected open repaired schema: %s", alteration)
			}
		}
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
	if !connection.isAutocommit() {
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

// A store ahead of this build cannot be fixed by starting a daemon of
// this build, so the reader must not say so. This is the message the
// incident in #24 printed twice a second for an hour.
func TestOperatorAwayMigrationRefusesPreviousReadersAndWriters(t *testing.T) {
	const child = "MJ_OPERATOR_AWAY_MIGRATION_CHILD"
	if _, ok := os.LookupEnv(child); !ok {
		directory := t.TempDir()
		targets.NewIsolatedTest(targets.TestName("store::database::schema::reader_tests",
			"TestOperatorAwayMigrationRefusesPreviousReadersAndWriters")).
			Env(child, "1").
			IsolatedStore(directory).
			Run(t)
		return
	}
	root := t.TempDir()
	path := filepath.Join(root, "away-migration.sqlite")
	schemaTestSaveSession(t, path, session("session", "project"))
	stampSchemaVersion(t, path, 98)
	connection := schemaTestOpen(t, path)
	schemaTestExec(t, connection, `CREATE TRIGGER fail_away_migration BEFORE INSERT ON schema_migrations WHEN NEW.version=99 BEGIN SELECT RAISE(ABORT,'away migration'); END;`)
	schemaTestMustFail(t, migrateSchema(connection, nil), "the interrupted migration")
	schemaTestExec(t, connection, "ROLLBACK; DROP TRIGGER fail_away_migration;")
	before := schemaTestState(t, connection)
	schemaTestExpectState(t, before, 98, 98)
	if schemaTestHasColumn(t, connection, "materialized_sessions", "operator_away_event_frontier") {
		t.Fatal("the interrupted migration added the frontier")
	}
	schemaTestExec(t, connection, `CREATE TRIGGER stop_before_profile_preference BEFORE INSERT ON schema_migrations WHEN NEW.version=101 BEGIN SELECT RAISE(ABORT,'profile preference migration'); END;`)
	schemaTestMustFail(t, migrateSchema(connection, nil), "the migration to the boundary")
	schemaTestExec(t, connection, `ROLLBACK; DROP TRIGGER stop_before_profile_preference;`)
	revision100 := schemaTestState(t, connection)
	schemaTestExpectState(t, revision100, 100, 100)
	if !schemaTestBool(t, connection, `SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='trigger' AND name='startup_steps_session_deleted')`) {
		t.Fatal("the startup step trigger is missing")
	}
	schemaTestExec(t, connection, `CREATE TRIGGER stop_before_stored_answers BEFORE INSERT ON schema_migrations WHEN NEW.version=113 BEGIN SELECT RAISE(ABORT,'stored answers migration'); END;`)
	schemaTestMustFail(t, migrateSchema(connection, nil), "the migration to the boundary")
	schemaTestExec(t, connection, "ROLLBACK; DROP TRIGGER stop_before_stored_answers;")
	beforeAnswers := schemaTestState(t, connection)
	schemaTestExpectState(t, beforeAnswers, 112, 111)
	schemaTestMust(t, beforeAnswers.ensureSupportedBy(112))
	schemaTestMust(t, migrateSchema(connection, nil))
	schema := schemaTestState(t, connection)
	schemaTestExpectState(t, schema, schemaVersion, minimumCompatibleVersion)
	schemaTestIncompatible(t, schema.ensureSupportedBy(112), minimumCompatibleVersion)
	schemaTestIncompatible(t, schema.ensureSupportedBy(98), minimumCompatibleVersion)
	if schemaTestFloor(schema) != minimumCompatibleVersion {
		t.Fatalf("floor %d", schemaTestFloor(schema))
	}
	schemaTestExec(t, connection, "UPDATE operator_away SET away=1,revision=7")
	schemaTestExec(t, connection, `UPDATE materialized_sessions SET operator_away_event_frontier=20 WHERE session_id='session'`)
	// New writers preserve the durable flag and replay frontier across ordinary session updates.
	schemaTestExec(t, connection, `UPDATE materialized_sessions SET applied_event_ordinal=2,pending_elicitations_json='[]' WHERE session_id='session'`)
	if frontier := schemaTestInt(t, connection, `SELECT operator_away_event_frontier FROM materialized_sessions WHERE session_id='session'`); frontier != 20 {
		t.Fatalf("frontier %d", frontier)
	}
	if !schemaTestLoadState(t, path).OperatorPresence.Away {
		t.Fatal("the operator is not away")
	}
	if revision := schemaTestInt(t, connection, "SELECT revision FROM operator_away"); revision != 7 {
		t.Fatalf("revision %d", revision)
	}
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

func TestStrictReaderReportsANewerStoreWithoutBlamingTheDaemon(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "mj.sqlite3")
	schemaTestMust(t, schemaTestWriter(t, path).Close())
	stampSchemaVersion(t, path, schemaVersion+1)

	_, err := openReaderStrict(path)

	schemaTestMustFail(t, err, "a newer store")
	mismatch := schemaTestMismatch(t, err)
	if mismatch.Found != schemaVersion+1 || mismatch.Supported != schemaVersion {
		t.Fatalf("mismatch %#v", mismatch)
	}
	message := mismatch.Error()
	if !strings.Contains(message, "upgrade Mjolnir") {
		t.Fatalf("got %s", message)
	}
	if strings.Contains(message, "start the Mjolnir daemon") {
		t.Fatalf("got %s", message)
	}
}

// A store behind this build keeps the advice that works, verbatim, so
// existing log greps and runbooks keep matching.
func TestStrictReaderKeepsTheMigrateAdviceWhenTheStoreIsBehind(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "mj.sqlite3")
	schemaTestMust(t, schemaTestWriter(t, path).Close())
	raw := schemaTestOpen(t, path)
	schemaTestExec(t, raw, strings.ReplaceAll(`UPDATE schema_compatibility SET minimum_compatible_version = {0};
             DELETE FROM schema_migrations WHERE version > {0};
             INSERT OR IGNORE INTO schema_migrations(version, applied_at) VALUES ({0}, 'test');
             PRAGMA user_version = {0};`, "{0}", strconv.FormatInt(schemaVersion-1, 10)))
	schemaTestMust(t, raw.Close())

	_, err := openReaderStrict(path)

	schemaTestMustFail(t, err, "an older store")
	expected := fmt.Sprintf("Mjolnir database schema %d is not the supported schema %d; "+
		"start the Mjolnir daemon to migrate it", schemaVersion-1, schemaVersion)
	if message := schemaTestMismatch(t, err).Error(); message != expected {
		t.Fatalf("got %s", message)
	}
}

func TestStrictReaderRejectsMutation(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "mj.sqlite3")
	schemaTestMust(t, schemaTestWriter(t, path).Close())

	reader := schemaTestReader(t, path)
	defer reader.Close()
	_, err := reader.Exec("CREATE TABLE forbidden(value TEXT)")
	var failure *sqlite.Error
	if !errors.As(err, &failure) || failure.Code()&0xff != sqlite3.SQLITE_READONLY {
		t.Fatalf("unexpected mutation error: %v", err)
	}
}

func hasWorkspace(t testing.TB, reader Queryer, name string) bool {
	t.Helper()
	return schemaTestBool(t, reader, `SELECT EXISTS(SELECT 1 FROM workspaces WHERE name = ?1)`, name)
}

func addWorkspace(t testing.TB, path string, name string) {
	t.Helper()
	writer := schemaTestWriter(t, path)
	defer writer.Close()
	schemaTestExec(t, writer, `INSERT INTO workspaces(workspace_id, name, name_key, created_at, last_opened_at)
                 VALUES (?1, ?1, ?1, 'now', 'now')`, name)
}

// schemaTestReader is open_reader_strict(path).unwrap(). A strict reader
// goes back to the idle set when it is closed, on every platform, and an idle
// connection holds the store open; the set is emptied when the test ends so
// that Windows can remove the test's directory.
func schemaTestReader(t testing.TB, path string) *reader {
	t.Helper()
	reader, err := openReaderStrict(path)
	schemaTestMust(t, err)
	t.Cleanup(func() { discardIdleReaders(path) })
	return reader
}

// Reads reuse an idle connection instead of opening one and parsing the
// schema again, and still see every write committed since.
func TestStrictReadersAreReusedAndSeeLaterCommits(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "mj.sqlite3")
	// openReaderStrict pools on every OS; discard the idle handles so the
	// temp directory can be removed (Windows holds pooled files open).
	t.Cleanup(func() { discardIdleReaders(path) })
	schemaTestMust(t, schemaTestWriter(t, path).Close())
	before := openedReaders.Load()
	reader := schemaTestReader(t, path)
	if hasWorkspace(t, reader, "later") {
		t.Fatal("the workspace exists before it is added")
	}
	reader.Close()
	addWorkspace(t, path, "later")
	for range 20 {
		reader := schemaTestReader(t, path)
		if !hasWorkspace(t, reader, "later") {
			t.Fatal("a reused reader missed a later commit")
		}
		reader.Close()
	}
	if opened := openedReaders.Load() - before; opened != 1 {
		t.Fatalf("one connection served every read: opened %d", opened)
	}

	// Two readers at once need two connections; both are kept afterwards.
	first := schemaTestReader(t, path)
	second := schemaTestReader(t, path)
	first.Close()
	second.Close()
	if opened := openedReaders.Load() - before; opened != 2 {
		t.Fatalf("opened %d", opened)
	}
	schemaTestReader(t, path).Close()
	schemaTestReader(t, path).Close()
	if opened := openedReaders.Load() - before; opened != 2 {
		t.Fatalf("opened %d", opened)
	}

	// A connection given back inside a transaction is not reused.
	reader = schemaTestReader(t, path)
	schemaTestExec(t, reader, "BEGIN")
	reader.Close()
	first, second = schemaTestReader(t, path), schemaTestReader(t, path)
	if !first.isAutocommit() || !second.isAutocommit() {
		t.Fatal("a reader was handed out inside a transaction")
	}
	first.Close()
	second.Close()
	if opened := openedReaders.Load() - before; opened != 3 {
		t.Fatalf("opened %d", opened)
	}
}

// An idle connection must not outlive the store it was opened on, and
// must not hide a migration another build made while it sat idle.
func TestIdleReadersFollowStoreReplacementAndSchemaChanges(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("#1299: Windows file locking and directory times")
	}
	directory := t.TempDir()
	path := filepath.Join(directory, "mj.sqlite3")
	t.Cleanup(func() { discardIdleReaders(path) })
	schemaTestMust(t, schemaTestWriter(t, path).Close())
	addWorkspace(t, path, "old store")
	schemaTestReader(t, path).Close()

	for _, suffix := range []string{"", "-wal", "-shm"} {
		file := path + suffix
		if _, err := os.Stat(file); err == nil {
			schemaTestMust(t, os.Remove(file))
		}
	}
	forgetVerifiedSchema(path)
	schemaTestMust(t, schemaTestWriter(t, path).Close())
	addWorkspace(t, path, "new store")
	reader := schemaTestReader(t, path)
	if !hasWorkspace(t, reader, "new store") || hasWorkspace(t, reader, "old store") {
		t.Fatal("a reader read the replaced store")
	}
	reader.Close()

	schemaTestReader(t, path).Close()
	stampSchemaVersion(t, path, schemaVersion+1)
	_, err := openReaderStrict(path)
	var mismatch core.StoreSchemaMismatch
	if !errors.As(err, &mismatch) {
		t.Fatalf("a reused connection checks compatibility like a new one: %v", err)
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
	forgetVerifiedSchema(path)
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
	forgetVerifiedSchema(path)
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
	forgetVerifiedSchema(path)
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
	if !connection.isAutocommit() {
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

func init() {
	// Migration fixtures load historical schemas before sessions.close_kind
	// exists (Rust's cfg(test) branch of load_state_with).
	closeKindColumnMayBeMissing = true
}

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

// Breaking: a daemon older than revision 187 rewrites a session's runtime
// without `os`, and the session would then run POSIX commands on a Windows
// host.
func TestWindowsTargetMigrationRefusesOlderDaemonsAndTheHostsSystemStaysInTheRuntime(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "windows-target.sqlite3")
	template := func(os core.SshHostOs) core.TargetTemplate {
		return core.TargetTemplateSshBare{
			SSH:             core.SshConnection{Host: "win.test", Os: os},
			Permissions:     core.PermissionModeGuardian,
			WorkspacePrefix: ".local/share/hel/workspaces",
		}
	}
	for _, host := range []struct {
		id string
		os core.SshHostOs
	}{{"posix-session", core.SshHostOsPosix}, {"windows-session", core.SshHostOsWindows}} {
		record := session(host.id, "project")
		runtime := core.TargetRuntimeSettingsFromTemplate(template(host.os))
		record.TargetRuntime = &runtime
		// Each host spells its workspace its own way.
		workspace := ".local/share/hel/workspaces/" + host.id
		if host.os.IsWindows() {
			workspace = `.local\share\hel\workspaces\` + host.id
		}
		record.Target = core.TargetLocatorSshBare{Host: "win.test", Workspace: workspace}
		schemaTestSaveSession(t, path, record)
	}
	stampSchemaVersion(t, path, closeKindRevision)
	connection := schemaTestOpen(t, path)
	if revision := schemaTestState(t, connection).revision; revision != closeKindRevision {
		t.Fatalf("revision %d", revision)
	}
	schemaTestMust(t, migrateSchema(connection, nil))
	state := schemaTestState(t, connection)
	if state.revision != schemaVersion || windowsSSHTargetRevision != 187 {
		t.Fatalf("revision %d", state.revision)
	}
	schemaTestExpectState(t, state, schemaVersion, minimumCompatibleVersion)
	schemaTestMustFail(t, state.ensureSupportedBy(closeKindRevision), "a revision-186 build")
	schemaTestMust(t, state.ensureSupportedBy(schemaVersion))

	// The system is in the stored runtime of the session and of its
	// environment worker; a POSIX one stores nothing new.
	for _, expected := range []struct {
		id      string
		windows bool
	}{{"posix-session", false}, {"windows-session", true}} {
		for _, query := range []string{
			"SELECT target_runtime_json FROM sessions WHERE session_id=?1",
			"SELECT runtime_json FROM environment_workers WHERE worker_session_id=?1",
		} {
			stored := schemaTestText(t, connection, query, expected.id)
			if strings.Contains(stored, `"os":"windows"`) != expected.windows {
				t.Fatalf("%s: %s", expected.id, stored)
			}
			if strings.Contains(stored, `"os":"posix"`) {
				t.Fatalf("%s: %s", expected.id, stored)
			}
		}
	}
	loaded := schemaTestLoadState(t, path)
	if schemaTestSession(t, loaded, "windows-session").TargetRuntime.HostOS() != core.SshHostOsWindows {
		t.Fatal("windows host system lost")
	}
	if schemaTestSession(t, loaded, "posix-session").TargetRuntime.HostOS() != core.SshHostOsPosix {
		t.Fatal("posix host system changed")
	}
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

// The bubble probe openReaderStrict uses to keep pooled connections'
// database/sql opener goroutines out of synctest bubbles: false in the
// ordinary test goroutine, true inside a bubble.
func TestInSynctestBubbleDetectsOnlyBubbles(t *testing.T) {
	if inSynctestBubble() {
		t.Fatal("reported a bubble outside one")
	}
	synctest.Test(t, func(t *testing.T) {
		if !inSynctestBubble() {
			t.Fatal("did not report the bubble it runs in")
		}
	})
}

func TestDiscardIdleReadersClosesPooledHandles(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pooled.sqlite3")
	writer, err := openWriter(path)
	if err != nil {
		t.Fatal(err)
	}
	_ = writer.Close()

	reader, err := openReaderStrict(path)
	if err != nil {
		t.Fatal(err)
	}
	reader.Close()
	discardIdleReaders(path)

	idleReaders.Lock()
	remaining := len(idleReaders.byPath[path])
	idleReaders.Unlock()
	if remaining != 0 {
		t.Fatalf("discardIdleReaders left %d pooled readers, want 0", remaining)
	}
}

func TestIdleReaderPoolSweepsDeletedTempStores(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows holds open SQLite files until closed")
	}
	deletedPath := filepath.Join(t.TempDir(), "deleted.sqlite3")
	writer, err := openWriter(deletedPath)
	if err != nil {
		t.Fatal(err)
	}
	_ = writer.Close()
	reader, err := openReaderStrict(deletedPath)
	if err != nil {
		t.Fatal(err)
	}
	reader.Close()
	for _, suffix := range []string{"", "-wal", "-shm"} {
		_ = os.Remove(deletedPath + suffix)
	}

	freshPath := filepath.Join(t.TempDir(), "fresh.sqlite3")
	t.Cleanup(func() { discardIdleReaders(freshPath) })
	writer, err = openWriter(freshPath)
	if err != nil {
		t.Fatal(err)
	}
	_ = writer.Close()
	reader, err = openReaderStrict(freshPath)
	if err != nil {
		t.Fatal(err)
	}
	reader.Close()

	idleReaders.Lock()
	_, stillPresent := idleReaders.byPath[deletedPath]
	idleReaders.Unlock()
	if stillPresent {
		t.Fatalf("idleReaders still retained deleted store %s after a newer store closed", deletedPath)
	}
}

func TestOpenReaderBootstrapsMissingAndUnmigratedTestStoreThenPools(t *testing.T) {
	missingPath := filepath.Join(t.TempDir(), "nested", "mj.sqlite3")
	t.Cleanup(func() { discardIdleReaders(missingPath) })
	first, err := openReader(missingPath)
	if err != nil {
		t.Fatalf("first openReader on missing test store failed: %v", err)
	}
	if first.home != nil {
		first.Close()
		t.Fatal("bootstrap reader must not return a writable handle to idleReaders")
	}
	first.Close()

	before := openedReaders.Load()
	second, err := openReader(missingPath)
	if err != nil {
		t.Fatalf("second openReader failed: %v", err)
	}
	second.Close()
	third, err := openReader(missingPath)
	if err != nil {
		t.Fatalf("third openReader failed: %v", err)
	}
	third.Close()
	if runtime.GOOS != "windows" {
		if delta := openedReaders.Load() - before; delta != 1 {
			t.Fatalf("subsequent openReader calls opened %d connections, want 1 (reused from pool)", delta)
		}
	}

	concurrentPath := filepath.Join(t.TempDir(), "concurrent", "mj.sqlite3")
	t.Cleanup(func() { discardIdleReaders(concurrentPath) })
	const concurrentReaders = 8
	start := make(chan struct{})
	errs := make(chan error, concurrentReaders+1)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		<-start
		w, err := openWriter(concurrentPath)
		if err != nil {
			errs <- err
			return
		}
		_ = w.Close()
	}()
	for range concurrentReaders {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			r, err := openReader(concurrentPath)
			if err != nil {
				errs <- err
				return
			}
			r.Close()
		}()
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent openWriter/openReader on fresh test store failed: %v", err)
	}

	// Replacing a previously verified store at the same path with an empty or
	// unmigrated file must still bootstrap cleanly instead of trusting a stale
	// verifiedSchemas entry.
	discardIdleReaders(missingPath)
	for _, suffix := range []string{"", "-wal", "-shm"} {
		_ = os.Remove(missingPath + suffix)
	}
	recreatedMissing, err := openReader(missingPath)
	if err != nil {
		t.Fatalf("openReader after removing verified store failed: %v", err)
	}
	recreatedMissing.Close()
	discardIdleReaders(missingPath)
	for _, suffix := range []string{"", "-wal", "-shm"} {
		_ = os.Remove(missingPath + suffix)
	}
	rawReplaced, err := OpenConnection(missingPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rawReplaced.Exec("PRAGMA user_version = 0"); err != nil {
		_ = rawReplaced.Close()
		t.Fatal(err)
	}
	_ = rawReplaced.Close()
	recreatedUnmigrated, err := openReader(missingPath)
	if err != nil {
		t.Fatalf("openReader after replacing verified store with unmigrated DB failed: %v", err)
	}
	recreatedUnmigrated.Close()

	unmigratedPath := filepath.Join(t.TempDir(), "unmigrated.sqlite3")
	t.Cleanup(func() { discardIdleReaders(unmigratedPath) })
	raw, err := OpenConnection(unmigratedPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec("PRAGMA user_version = 0"); err != nil {
		_ = raw.Close()
		t.Fatal(err)
	}
	_ = raw.Close()
	migrated, err := openReader(unmigratedPath)
	if err != nil {
		t.Fatalf("openReader on unmigrated test store failed: %v", err)
	}
	migrated.Close()

	futurePath := filepath.Join(t.TempDir(), "future.sqlite3")
	t.Cleanup(func() { discardIdleReaders(futurePath) })
	writer, err := openWriter(futurePath)
	if err != nil {
		t.Fatal(err)
	}
	futureRev := schemaVersion + 1
	if _, err := writer.Exec(
		fmt.Sprintf(
			"INSERT INTO schema_migrations(version, applied_at) VALUES (%d, '2026-01-01T00:00:00Z'); "+
				"UPDATE schema_compatibility SET minimum_compatible_version = %d; "+
				"PRAGMA user_version = %d;",
			futureRev, futureRev, futureRev,
		),
	); err != nil {
		_ = writer.Close()
		t.Fatal(err)
	}
	_ = writer.Close()
	if reader, err := openReader(futurePath); err == nil {
		reader.Close()
		t.Fatal("openReader must still refuse a future incompatible schema")
	} else {
		var mismatch core.StoreSchemaMismatch
		if !errors.As(err, &mismatch) {
			t.Fatalf("future schema error = %v, want StoreSchemaMismatch", err)
		}
		if _, incompatible := mismatch.Reason.(core.StoreSchemaMismatchReasonIncompatible); !incompatible {
			t.Fatalf("future schema reason = %T, want Incompatible", mismatch.Reason)
		}
	}

	// Holding store A's init lock must not block opening an independent store B.
	storeAPath := filepath.Join(t.TempDir(), "store-a.sqlite3")
	storeBPath := filepath.Join(t.TempDir(), "store-b.sqlite3")
	t.Cleanup(func() { discardIdleReaders(storeBPath) })
	initA, releaseA := acquireStoreInitLock(schemaCacheKey(storeAPath))
	initA.Lock()
	readerB, err := openReader(storeBPath)
	initA.Unlock()
	releaseA()
	if err != nil {
		t.Fatalf("openReader on independent store B failed while store A init lock was held: %v", err)
	}
	readerB.Close()

	verifiedSchemas.Lock()
	leakedLocks := len(verifiedSchemas.locks)
	verifiedSchemas.Unlock()
	if leakedLocks != 0 {
		t.Fatalf("verifiedSchemas.locks retained %d entries after all opens finished, want 0", leakedLocks)
	}
}

func TestReusedStrictReaderRejectsCompatibilityEdit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mj.sqlite3")
	t.Cleanup(func() { discardIdleReaders(path) })
	schemaTestMust(t, schemaTestWriter(t, path).Close())
	schemaTestReader(t, path).Close()
	reader := schemaTestReader(t, path)
	if reader.home.dataVersion < 0 {
		t.Fatal("reused reader did not record a validated data version")
	}
	version := reader.home.dataVersion
	reader.Close()
	reader = schemaTestReader(t, path)
	if reader.home.dataVersion != version {
		t.Fatal("unchanged database lost its validated data version")
	}
	reader.Close()
	writer := schemaTestWriter(t, path)
	schemaTestExec(t, writer, "DELETE FROM schema_compatibility")
	schemaTestMust(t, writer.Close())
	reader, err := openReaderStrict(path)
	if err == nil {
		reader.Close()
		t.Fatal("reused reader accepted invalid compatibility metadata")
	}
	var mismatch core.StoreSchemaMismatch
	if !errors.As(err, &mismatch) {
		t.Fatalf("expected schema mismatch, got %v", err)
	}
}

func TestFinishedPinForwardMigration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.sqlite3")
	connection := schemaTestWriter(t, path)
	record := session("legacy-finish-pin", "project")
	schemaTestMust(t, SaveSessionTo(path, &record))
	schemaTestExec(t, connection, "INSERT INTO mailbox_delivery_state(session_id,event_key,accepted_ordinal,updated_at_ms) VALUES ('legacy-finish-pin','subagent-finished-old',4,0)")
	schemaTestExec(t, connection, "INSERT INTO materialized_sessions(session_id,last_agent_text_at_ms) VALUES ('legacy-finish-pin',42) ON CONFLICT(session_id) DO UPDATE SET last_agent_text_at_ms=42")
	stampSchemaVersion(t, path, finishedPinRevision-1)
	connection.Close()
	migrated := schemaTestWriter(t, path)
	defer migrated.Close()
	var count int
	schemaTestRow(t, migrated, "SELECT count(*) FROM pragma_table_info('mailbox_delivery_state') WHERE name='pin_id'", nil, &count)
	if count != 1 {
		t.Fatalf("pin_id columns = %d", count)
	}
	schemaTestExpectState(t, schemaTestState(t, migrated), schemaVersion, minimumCompatibleVersion)
	var accepted int64
	var pin sql.NullString
	schemaTestRow(t, migrated, "SELECT accepted_ordinal,pin_id FROM mailbox_delivery_state WHERE session_id='legacy-finish-pin'", nil, &accepted, &pin)
	if accepted != 4 || pin.Valid {
		t.Fatalf("legacy receipt = %d, %v", accepted, pin)
	}
	if got := schemaTestInt(t, migrated, "SELECT last_agent_text_at_ms FROM materialized_sessions WHERE session_id='legacy-finish-pin'"); got != 42 {
		t.Fatalf("watermark = %d", got)
	}
}

// A revision-193 store gains the nullable words column without touching a
// queued row, and the older daemon's four-column INSERT keeps working on the
// migrated store: the compatibility floor stays where it was.
func TestSessionNoticeWordsForwardMigration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.sqlite3")
	connection := schemaTestWriter(t, path)
	record := session("legacy-notice-words", "project")
	schemaTestMust(t, SaveSessionTo(path, &record))
	stampSchemaVersion(t, path, sessionNoticeWordsRevision-1)
	schemaTestExec(t, connection, `INSERT INTO session_notices(command_id, session_id, text, created_at_ms)
         VALUES ('action-notice-legacy', 'legacy-notice-words', 'Restart failed: nope', 1)`)
	connection.Close()

	migrated := schemaTestWriter(t, path)
	schemaTestExpectState(t, schemaTestState(t, migrated), schemaVersion, minimumCompatibleVersion)
	if got := schemaTestInt(t, migrated, "SELECT count(*) FROM pragma_table_info('session_notices') WHERE name='words'"); got != 1 {
		t.Fatalf("words columns = %d", got)
	}
	// A revision-193 build names the columns it knows, so its row has no words.
	schemaTestExec(t, migrated, `INSERT INTO session_notices(command_id, session_id, text, created_at_ms)
         VALUES ('action-notice-older', 'legacy-notice-words', 'Suspend failed: nope', 2)`)
	words := l10n.Msg("Review failed: %s", "the reviewer stopped")
	if _, err := insertSessionNotice(migrated, "legacy-notice-words", words.English(), &words); err != nil {
		t.Fatal(err)
	}

	notices, err := loadSessionNoticesFrom(migrated, "legacy-notice-words")
	schemaTestMust(t, err)
	if len(notices) != 3 {
		t.Fatalf("notices = %+v", notices)
	}
	for _, plain := range notices[:2] {
		if plain.Words != nil {
			t.Fatalf("a row written without words has them: %+v", plain)
		}
	}
	recorded := notices[2]
	if recorded.Text != "Review failed: the reviewer stopped" || recorded.Words == nil {
		t.Fatalf("the row with words = %+v", recorded)
	}
	if got := recorded.Words.In(l10n.For("fr")); got != "Échec de la relecture : the reviewer stopped" {
		t.Fatalf("the words in French = %q", got)
	}
}

// A revision-194 store told a session's failure by how its sentence began.
// The migration gives those rows a kind, a raw error gets none, and when an
// older daemon then replaces last_error the kind stops counting: the
// compatibility floor stays where it was.
func TestSessionFailureFactsForwardMigration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.sqlite3")
	connection := schemaTestWriter(t, path)
	moved, raw := session("legacy-move-failure", "project"), session("legacy-raw-failure", "project")
	schemaTestMust(t, SaveSessionTo(path, &moved))
	schemaTestMust(t, SaveSessionTo(path, &raw))
	stampSchemaVersion(t, path, sessionFailureFactsRevision-1)
	schemaTestExec(t, connection, `UPDATE sessions SET last_error='the move did not finish while restoring the destination. Resume it. The daemon log records the reason under reference op-1'
         WHERE session_id='legacy-move-failure';
         UPDATE sessions SET last_error='ssh: connect to host build-7 port 22: Connection refused' WHERE session_id='legacy-raw-failure'`)
	connection.Close()

	migrated := schemaTestWriter(t, path)
	schemaTestExpectState(t, schemaTestState(t, migrated), schemaVersion, minimumCompatibleVersion)
	kindOf := func(id string) core.SessionFailureKind {
		t.Helper()
		state, err := LoadStateFrom(path)
		schemaTestMust(t, err)
		return state.Sessions.Index(id).FailureKind()
	}
	if got := kindOf("legacy-move-failure"); got != core.SessionFailureMove {
		t.Fatalf("a failed Move from before the table has kind %q", got)
	}
	if got := kindOf("legacy-raw-failure"); got != "" {
		t.Fatalf("a raw error was given the kind %q", got)
	}
	// A revision-194 build writes last_error alone.
	schemaTestExec(t, migrated, "UPDATE sessions SET last_error='container could not start' WHERE session_id='legacy-move-failure'")
	if got := kindOf("legacy-move-failure"); got != "" {
		t.Fatalf("an older build's new error kept the kind %q of the failure it replaced", got)
	}
}

// A revision-229 store told the archive refusal by how its sentence began. The
// migration gives those rows their kind, replacing a fact left from an earlier
// text but not one that belongs to the current text, and leaves other rows
// alone: the compatibility floor stays where it was.
func TestArchiveRecoveryFailureForwardMigration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.sqlite3")
	connection := schemaTestWriter(t, path)
	ids := []string{"legacy-archive", "legacy-archive-stale", "legacy-kinded", "legacy-raw"}
	for _, id := range ids {
		record := session(id, "project")
		schemaTestMust(t, SaveSessionTo(path, &record))
	}
	stampSchemaVersion(t, path, archiveRecoveryFailureRevision-1)
	const refusal = "Archive kept this session and its recovery data because the recovery check failed: exit status 128"
	schemaTestExec(t, connection, `UPDATE sessions SET last_error=?1 WHERE session_id IN ('legacy-archive', 'legacy-archive-stale');
         UPDATE sessions SET last_error=?2 WHERE session_id='legacy-kinded';
         UPDATE sessions SET last_error='ssh: connect to host build-7 port 22: Connection refused' WHERE session_id='legacy-raw';
         INSERT INTO session_failure_facts(session_id, kind, text) VALUES
             ('legacy-archive-stale', 'move', 'the move did not finish'),
             ('legacy-kinded', 'deferred_cleanup', ?2)`,
		refusal, "Archive kept this session and its recovery data because of a cleanup that failed")
	connection.Close()

	migrated := schemaTestWriter(t, path)
	schemaTestExpectState(t, schemaTestState(t, migrated), schemaVersion, minimumCompatibleVersion)
	state, err := LoadStateFrom(path)
	schemaTestMust(t, err)
	want := map[string]core.SessionFailureKind{
		"legacy-archive":       core.SessionFailureArchiveRecovery,
		"legacy-archive-stale": core.SessionFailureArchiveRecovery,
		"legacy-kinded":        core.SessionFailureDeferredCleanup,
		"legacy-raw":           "",
	}
	for _, id := range ids {
		if got := state.Sessions.Index(id).FailureKind(); got != want[id] {
			t.Fatalf("session %s has kind %q after the migration, want %q", id, got, want[id])
		}
	}
}

// A failure sentence made in pieces is stored in pieces, so a reader words it
// in their own language; when anything replaces last_error alone, the pieces
// of the sentence it replaced stop counting with its kind.
func TestAFailureSentenceIsStoredInPiecesAndBelongsToItsText(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.sqlite3")
	connection := schemaTestWriter(t, path)
	record := session("worded-failure", "project")
	record.SetLastFailureWords(core.SessionFailureMove, l10n.Msg("%s. %s The daemon log records the reason under reference %s",
		core.SessionFailureMove.PrefixWords(), l10n.Msg("Source retained and still running. Retry Move when ready."), "op-1"))
	schemaTestMust(t, SaveSessionTo(path, &record))
	load := func() *core.SessionRecord {
		t.Helper()
		state, err := LoadStateFrom(path)
		schemaTestMust(t, err)
		return state.Sessions.Index("worded-failure")
	}
	loaded := load()
	words := loaded.LastErrorWords()
	if words == nil || loaded.FailureKind() != core.SessionFailureMove {
		t.Fatalf("the stored failure lost its kind or its words: %+v", loaded.LastFailure)
	}
	if english := words.English(); english != *loaded.LastError {
		t.Fatalf("the words read %q, the stored text %q", english, *loaded.LastError)
	}
	if french := words.In(l10n.For("fr")); !strings.HasPrefix(french, "le déplacement ne s'est pas terminé. Source conservée") {
		t.Fatalf("the sentence in French is %q", french)
	}
	schemaTestExec(t, connection, "UPDATE sessions SET last_error='container could not start' WHERE session_id='worded-failure'")
	if replaced := load(); replaced.LastErrorWords() != nil || replaced.FailureKind() != "" {
		t.Fatalf("a replaced error kept the facts of the sentence before it: %+v", replaced.LastFailure)
	}
}

func TestDescendantInterruptsForwardMigration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.sqlite3")
	connection := schemaTestWriter(t, path)
	defer connection.Close()
	schemaTestExec(t, connection, `DROP TABLE descendant_interrupts;
DELETE FROM schema_migrations WHERE version > ?1;`, sessionKeepS3Revision)
	schemaTestExec(t, connection, fmt.Sprintf("PRAGMA user_version = %d", sessionKeepS3Revision))
	schemaTestExec(t, connection, "UPDATE schema_compatibility SET minimum_compatible_version=?1", harnessScopedChoicesRevision)
	schemaTestExec(t, connection, `CREATE TRIGGER fail_interrupt_migration BEFORE INSERT ON schema_migrations
BEGIN SELECT RAISE(ABORT, 'injected migration failure'); END;`)
	if err := migrateSchema(connection, nil); err == nil {
		t.Fatal("migration unexpectedly succeeded")
	}
	if got := schemaTestInt(t, connection, `SELECT count(*) FROM sqlite_master WHERE type='table' AND name='descendant_interrupts'`); got != 0 {
		t.Fatalf("table survived rollback: %d", got)
	}
	schemaTestExpectState(t, schemaTestState(t, connection), sessionKeepS3Revision, harnessScopedChoicesRevision)
	schemaTestExec(t, connection, "DROP TRIGGER fail_interrupt_migration")
	schemaTestMust(t, migrateSchema(connection, nil))
	state := schemaTestState(t, connection)
	schemaTestExpectState(t, state, schemaVersion, minimumCompatibleVersion)
	schemaTestIncompatible(t, state.ensureSupportedBy(sessionKeepS3Revision), minimumCompatibleVersion)
	parent := session("interrupt-parent", "project")
	child := session("interrupt-child", "project")
	schemaTestMust(t, SaveSessionTo(path, &parent))
	schemaTestMust(t, SaveSessionTo(path, &child))
	schemaTestExec(t, connection, `INSERT INTO subagent_sessions(child_session_id,parent_session_id,request_key,record_json)
VALUES ('interrupt-child','interrupt-parent','request','{}');
INSERT INTO descendant_interrupts(child_id,turn_id,command_id) VALUES ('interrupt-child','turn','cancel');`)
	if _, err := connection.Exec(`INSERT INTO descendant_interrupts(child_id,turn_id,command_id) VALUES ('interrupt-child','turn','cancel')`); err == nil {
		t.Fatal("duplicate interrupt was accepted")
	}
	schemaTestExec(t, connection, `DELETE FROM subagent_sessions WHERE child_session_id='interrupt-child'`)
	if got := schemaTestInt(t, connection, `SELECT count(*) FROM descendant_interrupts`); got != 0 {
		t.Fatalf("interrupts after child deletion = %d", got)
	}
}

func TestAcceptedCommandsForwardMigration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.sqlite3")
	connection := schemaTestWriter(t, path)
	record := session("legacy-accepted-command", "project")
	schemaTestMust(t, SaveSessionTo(path, &record))
	schemaTestExec(t, connection, "DROP TABLE materialized_accepted_commands")
	stampSchemaVersion(t, path, phoneEligibleRevision)
	connection.Close()
	migrated := schemaTestWriter(t, path)
	defer migrated.Close()
	schemaTestExpectState(t, schemaTestState(t, migrated), schemaVersion, minimumCompatibleVersion)
	schemaTestExec(t, migrated, `INSERT INTO materialized_accepted_commands(session_id,command_id,accepted_ordinal,command_digest) VALUES ('legacy-accepted-command','command',1,'digest')`)
	if got := schemaTestText(t, migrated, `SELECT command_digest FROM materialized_accepted_commands WHERE session_id='legacy-accepted-command'`); got != "digest" {
		t.Fatal(got)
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
		query     string
		want      []string
		arguments []any
	}{
		{pruneLegacyStartupStepsSQL, []string{"SCAN startup_steps USING INDEX startup_steps_session_sequence"}, nil},
		{pruneSupersededStartupStepsSQL, []string{"SCAN old USING COVERING INDEX startup_steps_session_sequence", "SEARCH latest USING COVERING INDEX startup_steps_session_sequence"}, nil},
		{nextStartupStepSessionSQL, []string{"SEARCH step USING COVERING INDEX startup_steps_session_sequence (session_id>?)"}, []any{""}},
		{pruneOrphanedStartupStepsSQL, []string{"SEARCH startup_steps USING COVERING INDEX startup_steps_session_sequence (session_id=?)"}, []any{"", 1}},
		// The prune starts from pending rows and probes sessions by key: its cost must not grow with the stopped sessions ever created.
		{stoppedChildrenWithPendingMessagesSQL, []string{"SCAN mailbox_outbox USING INDEX mailbox_outbox_pending_target", "SEARCH s USING INDEX sqlite_autoindex_sessions_1 (session_id=?)", "SEARCH o EXISTS USING INDEX mailbox_outbox_pending_target (target_session_id=?)"}, nil},
		{"SELECT report.event_key FROM mailbox_outbox AS report WHERE " + finishReportForChild, []string{"SEARCH report USING INDEX mailbox_finish_child (<expr>=? AND target_session_id=?)"}, []any{"parent", "child"}},
	} {
		rows, err := connection.Query("EXPLAIN QUERY PLAN "+tc.query, tc.arguments...)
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
		if strings.Contains(plan, "TEMP B-TREE") {
			t.Fatalf("query sorts its rows: %s", plan)
		}
		for _, want := range tc.want {
			if !strings.Contains(plan, want) {
				t.Fatalf("query plan missing %q: %s", want, plan)
			}
		}
	}
}

func TestHarnessScopedChoicesForwardMigration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.sqlite3")
	for _, id := range []string{"moved", "deleted", "new"} {
		schemaTestSaveSession(t, path, session(id, "project"))
	}
	stampSchemaVersion(t, path, acceptedCommandsRevision)
	old := schemaTestOpen(t, path)
	schemaTestExec(t, old, `INSERT INTO session_turn_selections(session_id, command_id) VALUES ('moved','old'), ('deleted','old');
		UPDATE sessions SET harness_kind='claude' WHERE session_id IN ('moved','new');
		DELETE FROM sessions WHERE session_id='deleted';`)
	schemaTestMust(t, old.Close())
	forgetVerifiedSchema(path)
	c := schemaTestWriter(t, path)
	defer c.Close()
	state := schemaTestState(t, c)
	schemaTestExpectState(t, state, schemaVersion, minimumCompatibleVersion)
	schemaTestIncompatible(t, state.ensureSupportedBy(acceptedCommandsRevision), minimumCompatibleVersion)
	if got := schemaTestInt(t, c, `SELECT count(*) FROM session_turn_selections WHERE command_id='old' AND harness_kind IS NULL`); got != 2 {
		t.Fatalf("legacy unknown harness rows = %d", got)
	}
	configuration := usageConfiguration(t, map[string]string{"model": "opus"})
	configuration.ModelIdentity = &core.SessionModelIdentity{Value: "opus", Identity: "claude-opus-5-5"}
	schemaTestMust(t, recordTurnSelectionAt(c, "new", "new-turn", configuration, nil))
	if got := schemaTestOptionalText(t, c, `SELECT model_identity FROM session_turn_selections WHERE session_id='new'`); got == nil || *got != "claude-opus-5-5" {
		t.Fatalf("identity snapshot = %v", got)
	}
	if got := schemaTestInt(t, c, `SELECT count(*) FROM session_turn_selections WHERE command_id='old' AND model_identity IS NULL`); got != 2 {
		t.Fatalf("legacy unknown identities = %d", got)
	}
	schemaTestExec(t, c, `UPDATE sessions SET harness_kind='codex' WHERE session_id='new';`)
	if got := schemaTestOptionalText(t, c, `SELECT harness_kind FROM session_turn_selections WHERE session_id='new'`); got == nil || *got != "claude" {
		t.Fatalf("snapshot after move = %v", got)
	}
	schemaTestExec(t, c, `DELETE FROM sessions WHERE session_id='new';`)
	if got := schemaTestOptionalText(t, c, `SELECT harness_kind FROM session_turn_selections WHERE session_id='new'`); got == nil || *got != "claude" {
		t.Fatalf("snapshot after delete = %v", got)
	}

	kind := core.HarnessKindClaude
	choice := core.SubagentChoice{Harness: &kind, Model: "model"}
	choices := []core.SubagentChoice{choice}
	record := session("qualified", "project")
	record.Subagents = &core.SubagentPolicy{Mode: core.SubagentPolicyMjolnir, Straightforward: &choice}
	var review core.SessionReview = core.SessionReviewPush{Reviewers: &choices}
	record.Review = &review
	record.OracleChoice = &choice
	schemaTestMust(t, SaveSessionTo(path, &record))
	loaded := schemaTestSession(t, schemaTestLoadState(t, path), "qualified")
	if !reflect.DeepEqual(loaded.Subagents, record.Subagents) || !reflect.DeepEqual(loaded.Review, record.Review) || !reflect.DeepEqual(loaded.OracleChoice, record.OracleChoice) {
		t.Fatalf("qualified choices did not round trip: %+v", loaded)
	}
	encoded, err := json.Marshal(choice)
	schemaTestMust(t, err)
	schemaTestExec(t, c, `INSERT INTO oracle_pool_rounds(owner_session_id,request_id,created_at_ms) VALUES ('qualified','request',0)`)
	schemaTestExec(t, c, `INSERT INTO oracle_pool_members(owner_session_id,request_id,ordinal,choice_json,dispatch_key) VALUES ('qualified','request',0,?1,'dispatch')`, string(encoded))
	round, found, err := readOraclePoolRound(c, "qualified", "request")
	schemaTestMust(t, err)
	if !found || len(round.Members) != 1 || !reflect.DeepEqual(round.Members[0].Choice, choice) {
		t.Fatalf("qualified pool choice = %+v", round)
	}
}

func TestPreparedSpawnHarnessJSON(t *testing.T) {
	legacy := []byte(`{"profile_id":"p","model":"m","fast_mode":false,"prompt":"task"}`)
	var spawn PreparedSpawn
	schemaTestMust(t, json.Unmarshal(legacy, &spawn))
	if spawn.Harness != nil {
		t.Fatalf("legacy harness = %v", spawn.Harness)
	}
	kind := core.HarnessKindClaude
	spawn.Harness = &kind
	spawn.ReplacesOracle = "oracle-1"
	encoded, err := json.Marshal(spawn)
	schemaTestMust(t, err)
	var restored PreparedSpawn
	schemaTestMust(t, json.Unmarshal(encoded, &restored))
	if !reflect.DeepEqual(spawn, restored) {
		t.Fatalf("restored spawn = %+v, want %+v", restored, spawn)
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

func TestToolDetailMigrationTracksOlderWritersAndResumesWithoutRewritingBodies(t *testing.T) {
	path := dtDatabase(t, "mj.sqlite3")
	const id = "history"
	record := TestSession(id, "project")
	dtOK(t, SaveSessionTo(path, &record))
	m := core.MaterializedSessionEmpty(id)
	m.AppliedEventOrdinal = 100
	m.AppliedEventDigest = EventDigest(100)
	dtOK(t, SaveMaterializedSessionTo(path, &m))
	stampSchemaVersion(t, path, toolDetailPendingRevision-1)
	c := schemaTestOpen(t, path)
	defer c.Close()
	// The first page has two matches and the first key on the next page
	// must also be visited. The text fits in 4096 characters but not bytes.
	body := string(dtMust(databaseMarshalJSON(core.TranscriptBodyTerminalOutputOf(core.TerminalOutputRecord{
		TerminalID: "x", Output: core.NewPackedText(strings.Repeat("界", 2000)),
	}))))
	dtExec(t, c, `WITH RECURSIVE seq(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM seq WHERE n<?1)
 INSERT INTO materialized_transcript_items(session_id,stable_id,position,created_at_ms,last_changed_at_ms,body_json,item_kind,settled,update_ordinal)
 SELECT 'history',printf('%03d',n),n,n,n,CASE WHEN n IN (1,2,3) THEN ?2 ELSE '{}' END,'terminal_output',1,n FROM seq`, retentionBatchItems+1, body)
	dtExec(t, c, `CREATE TRIGGER stop_index BEFORE INSERT ON schema_migrations BEGIN SELECT RAISE(ABORT,'interrupted'); END`)
	schemaTestMustFail(t, migrateSchema(c, nil), "interrupted tool detail migration")
	dtEqual(t, schemaTestState(t, c).revision, toolDetailPendingRevision-1)
	dtEqual(t, dtQuery[int](t, c, "SELECT count(*) FROM sqlite_schema WHERE name LIKE 'tool_detail_%'"), 0)
	dtExec(t, c, "DROP TRIGGER stop_index")
	dtOK(t, migrateSchema(c, nil))
	dtOK(t, schemaTestState(t, c).ensureSupportedBy(minimumCompatibleVersion))
	pending := func() int { return dtQuery[int](t, c, "SELECT count(*) FROM tool_detail_pending") }
	dtEqual(t, pending(), 0)
	keys, next, err := readToolDetailPage(c, nil)
	dtOK(t, err)
	dtEqual(t, len(keys), 2)
	dtEqual(t, next.stableID, "001")
	// A live update and a deletion between read and commit take precedence.
	dtExec(t, c, "UPDATE materialized_transcript_items SET body_json=?1 WHERE stable_id='003'", body)
	serial := dtQuery[int](t, c, "SELECT pending_id FROM tool_detail_pending")
	dtExec(t, c, "DELETE FROM materialized_transcript_items WHERE stable_id='002'")
	dtExec(t, c, `INSERT INTO materialized_transcript_items(session_id,stable_id,position,created_at_ms,last_changed_at_ms,body_json,item_kind,settled,update_ordinal)
 VALUES('history','002',2,2,2,'{}','terminal_output',1,2)`)
	dtExec(t, c, `CREATE TRIGGER fail_progress BEFORE UPDATE ON tool_detail_backfill BEGIN SELECT RAISE(ABORT,'stop'); END`)
	dtTrue(t, indexToolDetailKeys(c, keys, next) != nil)
	dtExec(t, c, "DROP TRIGGER fail_progress")
	replayed, again, err := readToolDetailPage(c, nil)
	dtOK(t, err)
	dtEqual(t, len(replayed), 1)
	dtOK(t, indexToolDetailKeys(c, replayed, again))
	dtEqual(t, pending(), 1)
	dtEqual(t, dtQuery[int](t, c, "SELECT pending_id FROM tool_detail_pending"), serial)
	dtExec(t, c, "UPDATE materialized_transcript_items SET detail_offset=0,detail_len=10 WHERE stable_id='003'")
	dtEqual(t, pending(), 0)
	keys, next, err = readToolDetailPage(c, nil)
	dtOK(t, err)
	dtTrue(t, next == nil)
	dtOK(t, indexToolDetailKeys(c, keys, next))
	dtEqual(t, pending(), 1)
	dtEqual(t, dtQuery[string](t, c, "SELECT stable_id FROM tool_detail_pending"), "001")
	dtEqual(t, dtQuery[int](t, c, "SELECT count(*) FROM tool_detail_backfill"), 0)
	dtExec(t, c, "UPDATE materialized_transcript_items SET settled=0 WHERE stable_id='001'")
	dtEqual(t, pending(), 0)
	dtExec(t, c, "UPDATE materialized_transcript_items SET settled=1 WHERE stable_id='001'")
	dtEqual(t, pending(), 1)
	dtExec(t, c, "DELETE FROM materialized_sessions WHERE session_id='history'")
	dtEqual(t, pending(), 0)
}

func TestPendingTreeRemovalsForwardMigration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.sqlite3")
	db := schemaTestWriter(t, path)
	schemaTestExec(t, db, "DROP TABLE pending_tree_removals")
	schemaTestMust(t, db.Close())
	stampSchemaVersion(t, path, pendingTreeRemovalsRevision-1)
	db = schemaTestWriter(t, path)
	defer db.Close()
	schemaTestExpectState(t, schemaTestState(t, db), schemaVersion, minimumCompatibleVersion)
	schemaTestExec(t, db, "INSERT INTO pending_tree_removals(path,recorded_at) VALUES ('retired',1)")
}

func TestAdoptedWorkspaceGuessForwardMigration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.sqlite3")
	schemaTestSaveSession(t, path, session("kept", "project"))
	db := schemaTestOpen(t, path)
	fresh := schemaTestObjects(t, db)
	schemaTestExec(t, db, "DROP TRIGGER clear_placement_loss")
	schemaTestExec(t, db, "ALTER TABLE sessions DROP COLUMN placement_loss")
	schemaTestExec(t, db, "ALTER TABLE sessions DROP COLUMN adopted_workspace_guess")
	schemaTestMust(t, db.Close())
	stampSchemaVersion(t, path, adoptedWorkspaceGuessRevision-1)
	db = schemaTestWriter(t, path)
	defer db.Close()
	schemaTestExpectState(t, schemaTestState(t, db), schemaVersion, minimumCompatibleVersion)
	if !reflect.DeepEqual(fresh, schemaTestObjects(t, db)) {
		t.Fatal("migrated store differs from fresh schema")
	}
	kept, err := loadSessionWith(db, "kept", sessionsRootFor(path))
	schemaTestMust(t, err)
	if kept == nil || kept.AdoptedWorkspaceGuess != "" || kept.PlacementLoss != "" {
		t.Fatalf("the session saved before the upgrade reads %+v", kept)
	}
}

// Revision 236 adds sessions.placement_loss and the trigger that clears it
// when a worker returns. A session saved before it reads no loss, including
// one that had already failed (#3213); a later failure that rewrites
// last_error keeps a recorded loss, and only a worker state clears it
// (#3152).
func TestPlacementLossForwardMigration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.sqlite3")
	kept := session("kept", "project")
	kept.State = core.SessionStateRunning
	schemaTestSaveSession(t, path, kept)
	db := schemaTestOpen(t, path)
	fresh := schemaTestObjects(t, db)
	schemaTestExec(t, db, "DROP TRIGGER clear_placement_loss")
	schemaTestExec(t, db, "ALTER TABLE sessions DROP COLUMN placement_loss")
	schemaTestMust(t, db.Close())
	stampSchemaVersion(t, path, placementLossRevision-1)
	db = schemaTestWriter(t, path)
	defer db.Close()
	schemaTestExpectState(t, schemaTestState(t, db), schemaVersion, minimumCompatibleVersion)
	if !reflect.DeepEqual(fresh, schemaTestObjects(t, db)) {
		t.Fatal("migrated store differs from fresh schema")
	}
	read := func() *core.SessionRecord {
		t.Helper()
		record, err := loadSessionWith(db, "kept", sessionsRootFor(path))
		schemaTestMust(t, err)
		if record == nil {
			t.Fatal("the session saved before the upgrade is missing")
		}
		return record
	}
	if loaded := read(); loaded.PlacementLoss != "" || !loaded.HasLiveCheckout(&core.Config{}) {
		t.Fatalf("the session saved before the upgrade reads %+v", loaded)
	}
	state, changed, err := markSessionTargetMissingWith(db, "kept", "managed target is missing", "2026-12-26T00:00:01Z", nil, "", core.SessionFailureTargetMissing)
	schemaTestMust(t, err)
	if !changed || state != core.SessionStateError {
		t.Fatalf("marking the target missing = %v (changed %v), want Error", state, changed)
	}
	schemaTestExec(t, db, "UPDATE sessions SET state='closing' WHERE session_id='kept'")
	schemaTestExec(t, db, "UPDATE sessions SET state='error', last_error='the suspension did not finish' WHERE session_id='kept'")
	if loaded := read(); loaded.PlacementLoss != core.SessionFailureTargetMissing || loaded.HasLiveCheckout(&core.Config{}) {
		t.Fatalf("a failed close cleared the placement loss: %+v", loaded)
	}
	schemaTestExec(t, db, "UPDATE sessions SET state='running', last_error=NULL WHERE session_id='kept'")
	if loaded := read(); loaded.PlacementLoss != "" || !loaded.HasLiveCheckout(&core.Config{}) {
		t.Fatalf("a returned worker kept the placement loss: %+v", loaded)
	}
}

// Revision 237 records the placement loss of a Lost session that a build
// before revision 236 marked for a missing target, while its failure fact
// still names last_error (#3227). A later failure that replaced the text,
// and a host removed from configuration, leave no evidence of a missing
// target.
func TestLostPlacementLossForwardMigration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.sqlite3")
	ids := []string{"marked", "replaced", "removed"}
	for _, id := range ids {
		running := session(id, "project")
		running.State = core.SessionStateRunning
		running.Checkpoint = nil
		schemaTestSaveSession(t, path, running)
	}
	db := schemaTestOpen(t, path)
	fresh := schemaTestObjects(t, db)
	for _, id := range []string{"marked", "replaced"} {
		if state, changed, err := markSessionTargetMissingWith(db, id, "managed target is missing", "2026-12-27T00:00:01Z", nil, "", core.SessionFailureTargetMissing); err != nil || !changed || state != core.SessionStateLost {
			t.Fatalf("marking %s missing = %v (changed %v): %v", id, state, changed, err)
		}
	}
	schemaTestExec(t, db, "UPDATE sessions SET last_error='the destruction did not finish' WHERE session_id='replaced'")
	if state, changed, err := markSessionMissingWith(db, "removed", "Session target was removed from configuration", "2026-12-27T00:00:01Z", nil, core.SessionFailureHostRemoved, core.RemovedHostOutcome, false); err != nil || !changed || state != core.SessionStateLost {
		t.Fatalf("retiring the removed host = %v (changed %v): %v", state, changed, err)
	}
	// What a build before revision 236 stored.
	schemaTestExec(t, db, "UPDATE sessions SET placement_loss=NULL")
	schemaTestMust(t, db.Close())
	stampSchemaVersion(t, path, lostPlacementLossRevision-1)
	db = schemaTestWriter(t, path)
	defer db.Close()
	schemaTestExpectState(t, schemaTestState(t, db), schemaVersion, minimumCompatibleVersion)
	if !reflect.DeepEqual(fresh, schemaTestObjects(t, db)) {
		t.Fatal("migrated store differs from fresh schema")
	}
	want := map[string]core.SessionFailureKind{"marked": core.SessionFailureTargetMissing, "replaced": "", "removed": ""}
	for _, id := range ids {
		record, err := loadSessionWith(db, id, sessionsRootFor(path))
		schemaTestMust(t, err)
		if record == nil || record.State != core.SessionStateLost || record.PlacementLoss != want[id] {
			t.Fatalf("%s after the upgrade = %+v, want Lost with placement loss %q", id, record, want[id])
		}
	}
}

// Revision 238 records the kind of each accepted command. A row written
// before it keeps no kind, and a mirror restore leaves such a row alone: only
// a row whose kind is known can be settled as interrupted. The migration gives
// the kind to the shell commands and /clears still open at the upgrade, which
// a keyed transcript row proves, and to nothing else.
func TestAcceptedCommandKindForwardMigration(t *testing.T) {
	const child = "MJ_TEST_ACCEPTED_COMMAND_KIND_MIGRATION"
	if _, ok := os.LookupEnv(child); !ok {
		targets.NewIsolatedTest(targets.TestName("store", "TestAcceptedCommandKindForwardMigration")).Env(child, "1").IsolatedStore(t.TempDir()).Run(t)
		return
	}
	path := DatabasePath()
	schemaTestSaveSession(t, path, session("kept", "project"))
	schemaTestSaveSession(t, path, session("other", "project"))
	db := schemaTestOpen(t, path)
	fresh := schemaTestObjects(t, db)
	schemaTestExec(t, db, "INSERT OR IGNORE INTO materialized_sessions(session_id) VALUES ('kept'), ('other')")
	schemaTestExec(t, db, "UPDATE materialized_sessions SET applied_event_ordinal=10, applied_event_digest=?1 WHERE session_id='kept'", EventDigest(10))
	schemaTestExec(t, db, "ALTER TABLE materialized_accepted_commands DROP COLUMN command_kind")
	// What a build before revision 238 wrote: the columns it names, no kind.
	schemaTestExec(t, db, `INSERT INTO materialized_accepted_commands(session_id, command_id, accepted_ordinal, command_digest, terminal_ordinal, discarded) VALUES
 ('kept', 'open-shell', 3, 'digest', NULL, 0),
 ('kept', 'open-clear', 4, 'digest', NULL, 0),
 ('kept', 'settled-shell', 5, 'digest', 8, 0),
 ('kept', 'discarded-clear', 6, 'digest', NULL, 1),
 ('kept', 'open-steer', 7, 'digest', NULL, 0),
 ('kept', 'foreign-shell', 7, 'digest', NULL, 0)`)
	schemaTestExec(t, db, `INSERT INTO materialized_transcript_items(session_id, stable_id, position, created_at_ms, last_changed_at_ms, body_json) VALUES
 ('kept', 'shell:open-shell', 3, 1, 1, '{"kind":"system","text":"x"}'),
 ('kept', 'clear-queued:open-clear', 4, 1, 1, '{"kind":"system","text":"x"}'),
 ('kept', 'shell:settled-shell', 5, 1, 1, '{"kind":"system","text":"x"}'),
 ('kept', 'clear-queued:discarded-clear', 6, 1, 1, '{"kind":"system","text":"x"}'),
 ('other', 'shell:foreign-shell', 7, 1, 1, '{"kind":"system","text":"x"}')`)
	schemaTestMust(t, db.Close())
	stampSchemaVersion(t, path, acceptedCommandKindRevision-1)
	db = schemaTestWriter(t, path)
	defer db.Close()
	schemaTestExpectState(t, schemaTestState(t, db), schemaVersion, minimumCompatibleVersion)
	if !reflect.DeepEqual(fresh, schemaTestObjects(t, db)) {
		t.Fatal("migrated store differs from fresh schema")
	}
	want := map[string]*core.RelayCommandKind{
		"open-shell":      ptrTo(core.RelayCommandKindRunUserShell),
		"open-clear":      ptrTo(core.RelayCommandKindClearContext),
		"settled-shell":   nil,
		"discarded-clear": nil,
		"open-steer":      nil,
		"foreign-shell":   nil,
	}
	for commandID, wantKind := range want {
		var kind *string
		schemaTestRow(t, db, "SELECT command_kind FROM materialized_accepted_commands WHERE session_id='kept' AND command_id=?1", []any{commandID}, &kind)
		if (kind == nil) != (wantKind == nil) || (kind != nil && core.RelayCommandKind(*kind) != *wantKind) {
			t.Fatalf("%s: kind %v, want %v", commandID, kind, wantKind)
		}
	}
	cut, err := LoadMaterializedCut("kept", nil)
	schemaTestMust(t, err)
	wantUnfinished := []CutCommand{
		{CommandID: "open-shell", Kind: core.RelayCommandKindRunUserShell},
		{CommandID: "open-clear", Kind: core.RelayCommandKindClearContext},
	}
	if !reflect.DeepEqual(cut.Unfinished, wantUnfinished) {
		t.Fatalf("unfinished = %v, want %v", cut.Unfinished, wantUnfinished)
	}
	// The lookup of each open row must seek the transcript by its primary key:
	// the table can hold many gigabytes, and a scan per row would stall startup.
	plan, err := db.Query("EXPLAIN QUERY PLAN "+backfillOpenAcceptedCommandKindSQL, "run_user_shell", core.UserShellItemPrefix)
	schemaTestMust(t, err)
	defer plan.Close()
	seek := false
	for plan.Next() {
		var id, parent, unused int
		var detail string
		schemaTestMust(t, plan.Scan(&id, &parent, &unused, &detail))
		if strings.Contains(detail, "materialized_transcript_items") {
			if !strings.HasPrefix(detail, "SEARCH") || !strings.Contains(detail, "stable_id=?") {
				t.Fatalf("the transcript lookup is %q, want a SEARCH on its primary key (session_id, stable_id)", detail)
			}
			seek = true
		}
	}
	schemaTestMust(t, plan.Err())
	if !seek {
		t.Fatal("the plan of the backfill never reads the transcript")
	}
}

func TestEc2TerminatedOperationsForwardMigration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.sqlite3")
	db := schemaTestWriter(t, path)
	fresh := schemaTestObjects(t, db)
	schemaTestExec(t, db, "DROP TABLE ec2_terminated_operations")
	schemaTestMust(t, db.Close())
	stampSchemaVersion(t, path, ec2TerminatedOperationsRevision-1)
	db = schemaTestWriter(t, path)
	defer db.Close()
	schemaTestExpectState(t, schemaTestState(t, db), schemaVersion, minimumCompatibleVersion)
	if !reflect.DeepEqual(fresh, schemaTestObjects(t, db)) {
		t.Fatal("migrated store differs from fresh schema")
	}
}

// A Move may now record its refusal, which older strict Move decoders reject,
// so the migration raises the floor past every build that cannot read it.
func TestMoveRefusalForwardMigration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.sqlite3")
	db := schemaTestWriter(t, path)
	fresh := schemaTestObjects(t, db)
	schemaTestMust(t, db.Close())
	stampSchemaVersion(t, path, moveRefusalRevision-1)
	db = schemaTestWriter(t, path)
	defer db.Close()
	state := schemaTestState(t, db)
	schemaTestExpectState(t, state, schemaVersion, minimumCompatibleVersion)
	schemaTestIncompatible(t, state.ensureSupportedBy(moveRefusalRevision-1), minimumCompatibleVersion)
	if !reflect.DeepEqual(fresh, schemaTestObjects(t, db)) {
		t.Fatal("migrated store differs from fresh schema")
	}
}

func TestEc2ReplacementFencedForwardMigration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.sqlite3")
	db := schemaTestWriter(t, path)
	fresh := schemaTestObjects(t, db)
	schemaTestExec(t, db, "ALTER TABLE ec2_terminated_operations DROP COLUMN replacement_fenced")
	schemaTestExec(t, db, "INSERT INTO ec2_terminated_operations VALUES ('old','','','','spot','now'), ('manual','','','','other','now')")
	schemaTestExec(t, db, "INSERT INTO ec2_host_replacements ("+ec2ReplacementColumns+") VALUES ('spot','rep','old','i','region','account',NULL,NULL,0,NULL,NULL,?,'now','now','[]','[]','{}','[]',NULL)", core.Ec2ReplacementPhaseCompleted)
	schemaTestMust(t, db.Close())
	stampSchemaVersion(t, path, 228)
	db = schemaTestWriter(t, path)
	defer db.Close()
	schemaTestExpectState(t, schemaTestState(t, db), schemaVersion, minimumCompatibleVersion)
	if !reflect.DeepEqual(fresh, schemaTestObjects(t, db)) {
		t.Fatal("migrated store differs from fresh schema")
	}
	for _, op := range []string{"old", "manual"} {
		row, found, err := loadEc2TerminatedOperationWith(db, op)
		if err != nil || !found || row.ReplacementFenced != (op == "old") {
			t.Fatalf("%s: %+v %v", op, row, err)
		}
	}
}

func TestProjectOriginCredentialsForwardMigration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.sqlite3")
	db := schemaTestWriter(t, path)
	const fetch = "https://user:secret@Example.COM:443/org/./repo.git"
	const push = "ssh://git:secret@example.com/~/../org/repo.git"
	const ssh = "ssh://git@example.com/~/../org/repo.git"
	const scp = "git@example.com:org/repo.git"
	const format = `{"bundle":{"primary_repo":"repo","repositories":[{"id":"repo","destination":"repo","github":"org/repo"},{"id":"other","destination":"other","github":%q,"extra":true}]},"identities":{},"extra":{"keep":42},"network_sources":{"repo":{"fetch_url":%q,"push_urls":[%q,%q,%q]}}}`
	raw := fmt.Sprintf(format, push, fetch, push, ssh, scp)
	schemaTestExec(t, db, "INSERT INTO project_catalog(bundle_id,project_key,snapshot_json) VALUES('project','key',?)", raw)
	schemaTestExec(t, db, "INSERT INTO project_aliases(bundle_id,canonical_id,snapshot_json) VALUES('alias','project',?)", raw)
	schemaTestExec(t, db, "INSERT INTO session_contexts(session_id,bundle_id,created_at) VALUES('session','project','now')")
	schemaTestExec(t, db, `INSERT INTO sessions(session_id,title,harness_kind,last_profile,target_template_id,state,updated_at,project_json)
 VALUES('session','session','codex','codex','local','stopped','now',?)`, raw)
	schemaTestMust(t, db.Close())
	stampSchemaVersion(t, path, projectOriginCredentialsRevision-1)
	db = schemaTestWriter(t, path)
	defer db.Close()
	var want map[string]any
	schemaTestMust(t, json.Unmarshal([]byte(fmt.Sprintf(format, ssh, "https://Example.COM:443/org/./repo.git", ssh, ssh, scp)), &want))
	for _, query := range []string{"SELECT project_json FROM sessions", "SELECT snapshot_json FROM project_catalog", "SELECT snapshot_json FROM project_aliases"} {
		var got map[string]any
		schemaTestMust(t, json.Unmarshal([]byte(schemaTestText(t, db, query)), &got))
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s: got %v, want %v", query, got, want)
		}
	}
}

// The harness touch is trusted only at the frontier it was recorded at. A
// store from before revision 239, or an older daemon that advanced the
// frontier, recorded none there, so every event through it counts. Rolling a
// projection back to the frontier it was installed at returns the value
// pinned there, whatever later pages recorded. A command's start counts by
// the kind the command was accepted with, in the same page or an earlier
// one; a start whose kind is not known counts.
func TestHarnessTouchFollowsTheFrontierItWasRecordedAt(t *testing.T) {
	const child = "MJ_TEST_HARNESS_TOUCH_FRONTIER"
	if _, ok := os.LookupEnv(child); !ok {
		targets.NewIsolatedTest(targets.TestName("store", "TestHarnessTouchFollowsTheFrontierItWasRecordedAt")).Env(child, "1").IsolatedStore(t.TempDir()).Run(t)
		return
	}
	path := DatabasePath()
	schemaTestSaveSession(t, path, session("kept", "project"))
	db := schemaTestOpen(t, path)
	fresh := schemaTestObjects(t, db)
	schemaTestExec(t, db, "INSERT OR IGNORE INTO materialized_sessions(session_id) VALUES ('kept')")
	schemaTestExec(t, db, "UPDATE materialized_sessions SET applied_event_ordinal=10, applied_event_digest=?1 WHERE session_id='kept'", EventDigest(10))
	schemaTestMust(t, db.Close())
	stampSchemaVersion(t, path, harnessTouchRevision-1)
	db = schemaTestWriter(t, path)
	defer db.Close()
	schemaTestExpectState(t, schemaTestState(t, db), schemaVersion, minimumCompatibleVersion)
	if !reflect.DeepEqual(fresh, schemaTestObjects(t, db)) {
		t.Fatal("migrated store differs from fresh schema")
	}
	writer := InstallIsolatedTestWriter()
	defer func() { schemaTestMust(t, writer.Shutdown()) }()
	expect := func(step string, want uint64) {
		t.Helper()
		cut, err := LoadMaterializedCut("kept", nil)
		schemaTestMust(t, err)
		if cut.HarnessTouchOrdinal != want {
			t.Fatalf("%s: harness touch %d, want %d", step, cut.HarnessTouchOrdinal, want)
		}
	}
	outside := core.MaterializedSessionMutation{OutsideHarness: true}
	touch := core.MaterializedSessionMutation{}
	apply := func(mutations ...core.MaterializedSessionMutation) {
		t.Helper()
		projection, generation, err := LoadMaterializedSessionWithGeneration("kept")
		schemaTestMust(t, err)
		_, err = ApplyProjectionPage("kept", generation, func(page *ProjectionPage) (struct{}, error) {
			for index, mutation := range mutations {
				ordinal := projection.AppliedEventOrdinal + uint64(index) + 1
				outcome, err := page.Apply(ordinal, "", EventDigest(ordinal), &mutation)
				if err != nil {
					return struct{}{}, err
				}
				if outcome != core.ProjectionApplyOutcomeApplied {
					return struct{}{}, fmt.Errorf("event %d: %v", ordinal, outcome)
				}
			}
			return struct{}{}, nil
		})
		schemaTestMust(t, err)
	}
	expect("a row from before revision 239", 10)
	apply(outside)
	expect("an event outside the harness", 10)
	apply(touch, outside)
	expect("an event that may reach the harness", 12)
	advanced, err := AdvanceProjectionGenerationIfFrontier("kept", 13, EventDigest(13), nil)
	schemaTestMust(t, err)
	if !advanced {
		t.Fatal("the install at 13 did not match the frontier")
	}
	apply(touch, touch)
	expect("events after the install", 15)
	rolledBack, err := LoadMaterializedSession("kept")
	schemaTestMust(t, err)
	rolledBack.AppliedEventOrdinal, rolledBack.AppliedEventDigest = 13, EventDigest(13)
	schemaTestMust(t, SaveRestoredMaterializedSession(rolledBack, false, nil, nil))
	expect("a rollback to the install's frontier", 12)
	// An older daemon names its columns and leaves the touch behind.
	schemaTestExec(t, db, "UPDATE materialized_sessions SET applied_event_ordinal=14, applied_event_digest=?1 WHERE session_id='kept'", EventDigest(14))
	expect("a frontier an older daemon advanced", 14)
	schemaTestExec(t, db, `INSERT INTO materialized_accepted_commands(session_id, command_id, accepted_ordinal, command_digest, terminal_ordinal, discarded, command_kind) VALUES
 ('kept', 'shell', 14, 'digest', NULL, 0, 'run_user_shell'),
 ('kept', 'legacy-shell', 14, 'digest', NULL, 0, NULL)`)
	apply(core.MaterializedSessionMutation{StartedCommandID: "shell"})
	expect("a shell command's start", 14)
	apply(core.MaterializedSessionMutation{StartedCommandID: "legacy-shell"})
	expect("the start of a command accepted with no kind", 16)
	apply(core.MaterializedSessionMutation{StartedCommandID: "unknown"})
	expect("the start of a command never accepted", 17)
	apply(core.MaterializedSessionMutation{OutsideHarness: true, AcceptedCommands: []core.MaterializedAcceptedCommand{
		{CommandID: "cancel", AcceptedOrdinal: 18, CommandDigest: "digest", Kind: core.RelayCommandKindCancelUserShell},
	}}, core.MaterializedSessionMutation{StartedCommandID: "cancel"})
	expect("a shell cancellation accepted and started in one page", 17)
}

// A mirror generation keeps the harness and profile its session named when it
// was published, through later changes of the session and through a Rename.
// The mirrors from before revision 240 take the session's at the upgrade. A
// generation an older daemon published records none and reads as before.
func TestMirrorCaptureFollowsTheGenerationItWasRecordedAt(t *testing.T) {
	const child = "MJ_TEST_MIRROR_CAPTURE_GENERATION"
	if _, ok := os.LookupEnv(child); !ok {
		targets.NewIsolatedTest(targets.TestName("store", "TestMirrorCaptureFollowsTheGenerationItWasRecordedAt")).Env(child, "1").IsolatedStore(t.TempDir()).Run(t)
		return
	}
	path := DatabasePath()
	record := session("kept", "project")
	schemaTestSaveSession(t, path, record)
	db := schemaTestOpen(t, path)
	fresh := schemaTestObjects(t, db)
	schemaTestExec(t, db, "INSERT INTO session_mirrors(session_id, generation, capture_ordinal, published_at, build_dir, manifest_json) VALUES ('kept', 1, 0, '2026-01-01T00:00:00Z', 'one', '{}')")
	schemaTestMust(t, db.Close())
	stampSchemaVersion(t, path, mirrorCaptureRevision-1)
	db = schemaTestWriter(t, path)
	defer db.Close()
	schemaTestExpectState(t, schemaTestState(t, db), schemaVersion, minimumCompatibleVersion)
	if !reflect.DeepEqual(fresh, schemaTestObjects(t, db)) {
		t.Fatal("migrated store differs from fresh schema")
	}
	writer := InstallIsolatedTestWriter()
	defer func() { schemaTestMust(t, writer.Shutdown()) }()
	expect := func(step string, want *MirrorCapture) {
		t.Helper()
		mirror, err := LoadPublishedGeneration("kept")
		schemaTestMust(t, err)
		if !reflect.DeepEqual(mirror.Capture, want) {
			t.Fatalf("%s: capture %+v, want %+v", step, mirror.Capture, want)
		}
	}
	original := &MirrorCapture{HarnessKind: string(record.HarnessKind), ProfileID: record.LastProfile}
	expect("a mirror from before revision 240", original)
	changed := record
	changed.HarnessKind = core.HarnessKindClaude
	changed.LastProfile = "claude"
	schemaTestSaveSession(t, path, changed)
	expect("after the session changed profile", original)
	_, err := PublishGeneration("kept", 2, 0, "two", MirrorManifestSHA256([]byte("{}")), false)
	schemaTestMust(t, err)
	expect("a generation published under the new profile", &MirrorCapture{HarnessKind: string(core.HarnessKindClaude), ProfileID: "claude"})
	_, err = RenameProfileReferences("claude", "renamed")
	schemaTestMust(t, err)
	expect("after a rename", &MirrorCapture{HarnessKind: string(core.HarnessKindClaude), ProfileID: "renamed"})
	// An older daemon publishes without naming the new table.
	schemaTestExec(t, db, "UPDATE session_mirrors SET generation=3, build_dir='three' WHERE session_id='kept'")
	expect("a generation an older daemon published", nil)
}

func TestLaunchedAwsProviderForwardMigration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.sqlite3")
	record := session("pinned", "project")
	record.HarnessKind = core.HarnessKindClaude
	record.LastProfile = "claude"
	team := "team"
	record.StagedAwsProfile = &team
	schemaTestSaveSession(t, path, record)
	stampSchemaVersion(t, path, writerGenerationRevision)
	db := schemaTestOpen(t, path)
	if schemaTestHasColumn(t, db, "sessions", "launched_aws_provider") || schemaTestHasColumn(t, db, "worker_restart_intents", "launched_aws_provider") {
		t.Fatal("launch provider survived the rewind")
	}
	schemaTestMust(t, schemaTestState(t, db).ensureSupportedBy(writerGenerationRevision))
	schemaTestMust(t, db.Close())

	db = schemaTestWriter(t, path)
	defer db.Close()
	state := schemaTestState(t, db)
	schemaTestExpectState(t, state, schemaVersion, minimumCompatibleVersion)
	schemaTestIncompatible(t, state.ensureSupportedBy(writerGenerationRevision), minimumCompatibleVersion)
	if !schemaTestHasColumn(t, db, "worker_restart_intents", "launched_aws_provider") {
		t.Fatal("missing restart intent launch provider")
	}
	load := func() *string {
		t.Helper()
		got, err := loadSessionWith(db, record.ID, configuredSessionsRoot())
		schemaTestMust(t, err)
		if got == nil {
			t.Fatal("missing session")
		}
		return got.LaunchedAwsProvider
	}
	if got := load(); got != nil {
		t.Fatalf("unexpected backfill %q", *got)
	}
	for _, provider := range []string{"CLAUDE_CODE_USE_BEDROCK", ""} {
		record.LaunchedAwsProvider = &provider
		schemaTestSaveSession(t, path, record)
		if got := load(); got == nil || *got != provider {
			t.Fatalf("launch provider did not round-trip %q", provider)
		}
	}
	schemaTestExec(t, db, "UPDATE sessions SET launched_aws_provider='unknown'")
	_, err := loadSessionWith(db, record.ID, configuredSessionsRoot())
	schemaTestMustFail(t, err, "unknown launch provider")
}

func TestDestroyStartedRequiresExplicitBeginAfterMigration(t *testing.T) {
	const child = "MJ_TEST_DESTROY_STARTED_MIGRATION"
	if _, ok := os.LookupEnv(child); !ok {
		targets.NewIsolatedTest(targets.TestName("store", "TestDestroyStartedRequiresExplicitBeginAfterMigration")).Env(child, "1").IsolatedStore(t.TempDir()).Run(t)
		return
	}
	path := DatabasePath()
	schemaTestSaveSession(t, path, session("kept", "project"))
	stampSchemaVersion(t, path, launchedAwsProviderRevision)
	db := schemaTestOpen(t, path)
	schemaTestExec(t, db, "UPDATE sessions SET state='destroying', close_kind='close' WHERE session_id='kept'")
	schemaTestMust(t, db.Close())

	db = schemaTestWriter(t, path)
	defer db.Close()
	schemaTestExpectState(t, schemaTestState(t, db), schemaVersion, minimumCompatibleVersion)
	const query = "SELECT destroy_started FROM sessions WHERE session_id='kept'"
	if got := schemaTestInt(t, db, query); got != 0 {
		t.Fatalf("destroy_started after migration = %d, want 0", got)
	}
	writer := InstallIsolatedTestWriter()
	defer func() { schemaTestMust(t, writer.Shutdown()) }()
	_, err := BeginSessionDestroy("kept")
	schemaTestMust(t, err)
	if got := schemaTestInt(t, db, query); got != 1 {
		t.Fatalf("destroy_started after BeginSessionDestroy = %d, want 1", got)
	}
}

func TestClosingCancelForwardMigration(t *testing.T) {
	path := dtDatabase(t, "store.sqlite3")
	dtOK(t, schemaTestWriter(t, path).Close())
	stampSchemaVersion(t, path, destroyStartedRevision)
	db := schemaTestOpen(t, path)
	schemaTestExpectState(t, schemaTestState(t, db), destroyStartedRevision, launchedAwsProviderRevision)
	schemaTestMust(t, db.Close())

	db = schemaTestWriter(t, path)
	defer db.Close()
	state := schemaTestState(t, db)
	schemaTestExpectState(t, state, schemaVersion, minimumCompatibleVersion)
	schemaTestIncompatible(t, state.ensureSupportedBy(destroyStartedRevision), minimumCompatibleVersion)
}

func TestUnconfirmedResizeForwardMigration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.sqlite3")
	record := session("resizing", "project")
	runtime := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateLocalPodman{})
	applied := dtContainerAllocation(2, 4<<30)
	runtime.ContainerSettings = &core.ContainerSettings{ResourceAllocation: applied}
	record.TargetRuntime = &runtime
	schemaTestSaveSession(t, path, record)
	stampSchemaVersion(t, path, closingCancelRevision)
	db := schemaTestOpen(t, path)
	schemaTestExpectState(t, schemaTestState(t, db), closingCancelRevision, closingCancelRevision)
	schemaTestMust(t, db.Close())

	db = schemaTestWriter(t, path)
	defer db.Close()
	state := schemaTestState(t, db)
	schemaTestExpectState(t, state, schemaVersion, minimumCompatibleVersion)
	schemaTestIncompatible(t, state.ensureSupportedBy(unconfirmedResizeRevision-1), minimumCompatibleVersion)

	load := func() *core.SessionRecord {
		t.Helper()
		got, err := loadSessionWith(db, record.ID, configuredSessionsRoot())
		schemaTestMust(t, err)
		if got == nil || got.TargetRuntime == nil || got.TargetRuntime.ContainerSettings == nil {
			t.Fatal("missing applied container settings")
		}
		return got
	}
	got := load()
	settings := got.TargetRuntime.ContainerSettings
	if settings.ResourceAllocation != applied || settings.UnconfirmedResize != nil {
		t.Fatalf("unexpected migrated settings: %+v", settings)
	}
	pending := core.SessionResourceAllocationContainer{Cpus: 4, MemoryBytes: 8 << 30}
	settings.UnconfirmedResize = &pending
	schemaTestSaveSession(t, path, *got)
	settings = load().TargetRuntime.ContainerSettings
	if settings.ResourceAllocation != applied || settings.UnconfirmedResize == nil || *settings.UnconfirmedResize != pending {
		t.Fatalf("resize did not round-trip: %+v", settings)
	}
}

func TestSchemaEc2DestroyRequestsCompatibleMigration(t *testing.T) {
	path := dtDatabase(t, "store.sqlite3")
	dtOK(t, schemaTestWriter(t, path).Close())
	stampSchemaVersion(t, path, unconfirmedResizeRevision)
	db := schemaTestOpen(t, path)
	schemaTestExpectState(t, schemaTestState(t, db), unconfirmedResizeRevision, unconfirmedResizeRevision)
	dtOK(t, db.Close())
	db = schemaTestWriter(t, path)
	defer db.Close()
	schemaTestExpectState(t, schemaTestState(t, db), schemaVersion, minimumCompatibleVersion)
	schemaTestExec(t, db, "SELECT operation, target_name, requested_at FROM ec2_destroy_requests")
}

func TestSchemaRollbackReasonMigration(t *testing.T) {
	path := dtDatabase(t, "store.sqlite3")
	dtOK(t, schemaTestWriter(t, path).Close())
	stampSchemaVersion(t, path, 249)
	db := schemaTestOpen(t, path)
	schemaTestExpectState(t, schemaTestState(t, db), 249, 247)
	dtOK(t, db.Close())
	db = schemaTestWriter(t, path)
	defer db.Close()
	state := schemaTestState(t, db)
	schemaTestExpectState(t, state, schemaVersion, minimumCompatibleVersion)
	schemaTestIncompatible(t, state.ensureSupportedBy(249), minimumCompatibleVersion)
}

func TestSchemaSourceStateMigration(t *testing.T) {
	previous := sourceStateRevision - 1
	path := dtDatabase(t, "store.sqlite3")
	dtOK(t, schemaTestWriter(t, path).Close())
	stampSchemaVersion(t, path, previous)
	db := schemaTestOpen(t, path)
	schemaTestExpectState(t, schemaTestState(t, db), previous, previous)
	dtOK(t, db.Close())
	db = schemaTestWriter(t, path)
	defer db.Close()
	state := schemaTestState(t, db)
	schemaTestExpectState(t, state, schemaVersion, minimumCompatibleVersion)
	schemaTestIncompatible(t, state.ensureSupportedBy(previous), minimumCompatibleVersion)
}

func TestSchemaResumeIntentMigration(t *testing.T) {
	path := dtDatabase(t, "store.sqlite3")
	dtOK(t, schemaTestWriter(t, path).Close())
	prev := resumeIntentRevision - 1
	stampSchemaVersion(t, path, prev)
	db := schemaTestOpen(t, path)
	schemaTestExpectState(t, schemaTestState(t, db), prev, prev)
	dtOK(t, db.Close())
	db = schemaTestWriter(t, path)
	defer db.Close()
	state := schemaTestState(t, db)
	schemaTestExpectState(t, state, schemaVersion, minimumCompatibleVersion)
	schemaTestIncompatible(t, state.ensureSupportedBy(prev), minimumCompatibleVersion)
	var tables int
	schemaTestRow(t, db, "SELECT count(*) FROM sqlite_master WHERE type='table' AND name='session_resume_intents'", nil, &tables)
	if tables != 1 {
		t.Fatal("migration must create session_resume_intents")
	}
}

// A Move may now record the failed turn a login recovery carries, which
// older strict Move decoders reject, so the migration raises the floor past
// every build that cannot read it.
func TestSchemaLoginRecoveryMoveMigration(t *testing.T) {
	path := dtDatabase(t, "store.sqlite3")
	dtOK(t, schemaTestWriter(t, path).Close())
	prev := loginRecoveryMoveRevision - 1
	stampSchemaVersion(t, path, prev)
	db := schemaTestOpen(t, path)
	schemaTestExpectState(t, schemaTestState(t, db), prev, carriedCommandsRevision)
	dtOK(t, db.Close())
	db = schemaTestWriter(t, path)
	defer db.Close()
	state := schemaTestState(t, db)
	schemaTestExpectState(t, state, schemaVersion, minimumCompatibleVersion)
	schemaTestIncompatible(t, state.ensureSupportedBy(prev), minimumCompatibleVersion)
}

func TestSchemaCarriedCommandsMigrationRaisesTheFloor(t *testing.T) {
	path := dtDatabase(t, "store.sqlite3")
	dtOK(t, schemaTestWriter(t, path).Close())
	prev := carriedCommandsRevision - 1
	stampSchemaVersion(t, path, prev)
	db := schemaTestOpen(t, path)
	schemaTestExpectState(t, schemaTestState(t, db), prev, resumeIntentRevision)
	dtOK(t, db.Close())
	db = schemaTestWriter(t, path)
	defer db.Close()
	state := schemaTestState(t, db)
	schemaTestExpectState(t, state, schemaVersion, minimumCompatibleVersion)
	schemaTestIncompatible(t, state.ensureSupportedBy(prev), minimumCompatibleVersion)
}

func TestSchemaConfigResultWordsMigration(t *testing.T) {
	path := dtDatabase(t, "store.sqlite3")
	dtOK(t, schemaTestWriter(t, path).Close())
	stampSchemaVersion(t, path, configResultWordsRevision-1)
	db := schemaTestWriter(t, path)
	defer db.Close()
	schemaTestExpectState(t, schemaTestState(t, db), schemaVersion, minimumCompatibleVersion)
	schemaTestExec(t, db, "SELECT error,words FROM api_config_results")
}

// Host snapshot cache rows record the machine that holds the archive, and a
// Move's granted keys carry it too; older daemons strictly decode the Move
// record, so the migration raises the floor past them. Rows written before
// the column keep NULL, and a fixture that rewinds the version while the
// column is still present migrates again.
func TestSchemaSnapshotMachineMigrationKeepsOldRowsAndRaisesTheFloor(t *testing.T) {
	t.Setenv("MJ_DATA_DIR", t.TempDir())
	path := DatabasePath()
	t.Cleanup(func() { discardIdleReaders(path) })
	dtOK(t, schemaTestWriter(t, path).Close())
	prev := snapshotMachineRevision - 1
	stampSchemaVersion(t, path, prev)
	old := schemaTestOpen(t, path)
	schemaTestExpectState(t, schemaTestState(t, old), prev, loginRecoveryMoveRevision)
	if schemaTestHasColumn(t, old, "host_snapshot_cache", "machine_id") {
		t.Fatal("the rewound store must not have host_snapshot_cache.machine_id")
	}
	schemaTestExec(t, old, `INSERT INTO host_snapshot_cache(session_id,host,sha256,path,written_at)
 VALUES('old','local','sha-old','/cache/old.hel.zip','2027-01-01T00:00:00Z')`)
	dtOK(t, old.Close())

	db := schemaTestWriter(t, path)
	state := schemaTestState(t, db)
	schemaTestExpectState(t, state, schemaVersion, minimumCompatibleVersion)
	schemaTestIncompatible(t, state.ensureSupportedBy(prev), minimumCompatibleVersion)
	var column string
	schemaTestRow(t, db, "SELECT type FROM pragma_table_info('host_snapshot_cache') WHERE name='machine_id'", nil, &column)
	dtEqual(t, column, "TEXT")
	var retained *string
	schemaTestRow(t, db, "SELECT machine_id FROM host_snapshot_cache WHERE session_id='old'", nil, &retained)
	dtTrue(t, retained == nil)

	machine := core.MachineID("machine-a")
	id, err := RecordHostSnapshotCacheEntry("new", "local", "sha-new", "/cache/new.hel.zip", "2027-01-02T00:00:00Z", &machine)
	dtOK(t, err)
	_, err = RecordHostSnapshotCacheEntry("none", "local", "sha-none", "/cache/none.hel.zip", "2027-01-03T00:00:00Z", nil)
	dtOK(t, err)
	entries, err := ListAllHostSnapshotCacheEntries()
	dtOK(t, err)
	dtEqual(t, len(entries), 3)
	dtTrue(t, entries[0].SessionID == "old" && entries[0].MachineID == nil)
	dtTrue(t, entries[1].ID == id && entries[1].MachineID != nil && *entries[1].MachineID == machine)
	dtTrue(t, entries[2].SessionID == "none" && entries[2].MachineID == nil)

	// The column may already exist when a fixture rewinds the version.
	rewound := schemaTestOpen(t, path)
	rewindSchemaMetadata(t, rewound, prev)
	dtOK(t, rewound.Close())
	forgetVerifiedSchema(path)
	again := schemaTestWriter(t, path)
	schemaTestExpectState(t, schemaTestState(t, again), schemaVersion, minimumCompatibleVersion)
	schemaTestRow(t, again, "SELECT machine_id FROM host_snapshot_cache WHERE id=?1", []any{id}, &retained)
	dtTrue(t, retained != nil && *retained == "machine-a")
}

func TestGrantedMoveKeyMachineIDRoundTripsStrictlyAndIsOmittedWhenAbsent(t *testing.T) {
	machine := "machine-a"
	with := core.GrantedMoveKey{Host: "box", Comment: "key", MachineID: &machine}
	text, err := json.Marshal(with)
	dtOK(t, err)
	dtEqual(t, string(text), `{"host":"box","comment":"key","machine_id":"machine-a"}`)
	var decoded core.GrantedMoveKey
	dtOK(t, json.Unmarshal(text, &decoded))
	dtTrue(t, reflect.DeepEqual(decoded, with))
	text, err = json.Marshal(core.GrantedMoveKey{Host: "box", Comment: "key"})
	dtOK(t, err)
	dtEqual(t, string(text), `{"host":"box","comment":"key"}`)
	dtTrue(t, json.Unmarshal([]byte(`{"host":"box","comment":"key","machine_id":"a","extra":1}`), &decoded) != nil)
}
