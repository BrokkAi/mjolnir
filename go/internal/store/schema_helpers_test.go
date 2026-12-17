// Helpers several of the store's tests share.

package store

import (
	"errors"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// advanceTestSchema records revisions up to revision as applied, the way a
// newer build would leave the store.
func advanceTestSchema(t testing.TB, path string, revision int64, minimumCompatible int64) {
	t.Helper()
	database, err := databaseAt(path, true)
	if err != nil {
		t.Fatal(err)
	}
	for next := postgresRevision + 1; next <= revision; next++ {
		if _, err := database.pool.Exec("INSERT INTO mj_schema_migrations(revision, name) VALUES ($1, 'test') ON CONFLICT DO NOTHING", next); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := database.pool.Exec("UPDATE mj_metadata SET revision = $1, minimum_compatible_revision = $2", revision, minimumCompatible); err != nil {
		t.Fatal(err)
	}
}

// schemaTestWriter is openWritable, closed when the test ends.
func schemaTestWriter(t testing.TB, path string) *Connection {
	return schemaTestOpen(t, path)
}

// schemaTestOpen is a writer of the store at path, fenced or not, closed when
// the test ends.
func schemaTestOpen(t testing.TB, path string) *Connection {
	return dtRaw(t, path)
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

// schemaTestPlan is how the server runs query when reading a whole table costs
// too much, which shows the indexes it can use: it reads a table this small
// whole otherwise.
func schemaTestPlan(t testing.TB, connection *Connection, query string, args ...any) string {
	t.Helper()
	transaction, err := connection.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer transaction.Rollback()
	schemaTestExec(t, transaction, "SET LOCAL enable_seqscan = off")
	return strings.Join(schemaTestTexts(t, transaction, "EXPLAIN "+query, args...), "\n")
}

// schemaTestDropConstraints drops table's constraints of one pg_constraint
// kind ('c' for checks, 'f' for references), so a test can store what only an
// older revision could.
func schemaTestDropConstraints(t testing.TB, connection *Connection, table, kind string) {
	t.Helper()
	for _, name := range schemaTestTexts(t, connection,
		"SELECT conname::text FROM pg_constraint WHERE conrelid = $1::text::regclass AND contype = $2::text::\"char\"", table, kind) {
		schemaTestExec(t, connection, "ALTER TABLE "+table+" DROP CONSTRAINT "+name)
	}
}
