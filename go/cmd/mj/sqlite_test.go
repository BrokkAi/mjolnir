// Direct access of the integration tests to a fixture's records: to the store,
// which is in PostgreSQL, and to SQLite files (the store of a release before
// that, and session history).

package main

import (
	"database/sql"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	_ "modernc.org/sqlite"

	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// openStore connects to the store of the data directory, past the checks of
// the store's own code.
func openStore(t testing.TB, directory string) *sql.DB {
	t.Helper()
	config, err := pgx.ParseConfig(os.Getenv("MJ_TEST_DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	config.RuntimeParams["search_path"] = store.TestSchema(directory)
	database := stdlib.OpenDB(*config)
	t.Cleanup(func() { _ = database.Close() })
	return database
}

// busyTimeout is rusqlite's default busy timeout: a connection that finds the
// database locked by a running daemon waits for it rather than failing at once.
const busyTimeout = 5 * time.Second

// openSQLite opens the SQLite database at path on a single connection, so
// that pragmas and open transactions of one test step reach the next. Like
// rusqlite's Connection::open it waits up to busyTimeout for a lock held by
// another process, such as the daemon indexing session history in the same
// store.
func openSQLite(t testing.TB, path string) *sql.DB {
	t.Helper()
	database, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("open %s: %v", path, err)
	}
	database.SetMaxOpenConns(1)
	// The one connection carries the timeout; a pragma, unlike a URI, leaves
	// a Windows drive path as it is.
	if _, err := database.Exec(fmt.Sprintf("PRAGMA busy_timeout = %d", busyTimeout.Milliseconds())); err != nil {
		_ = database.Close()
		t.Fatalf("configure busy timeout on %s: %v", path, err)
	}
	t.Cleanup(func() { _ = database.Close() })
	return database
}

// executeBatch is rusqlite's Connection::execute_batch: every statement of
// script, in order.
func executeBatch(t testing.TB, database *sql.DB, script string) {
	t.Helper()
	if _, err := database.Exec(script); err != nil {
		t.Fatalf("execute %q: %v", script, err)
	}
}

// queryInt64 is the one integer a query returns.
func queryInt64(t testing.TB, database *sql.DB, query string, args ...any) int64 {
	t.Helper()
	var value int64
	if err := database.QueryRow(query, args...).Scan(&value); err != nil {
		t.Fatalf("query %q: %v", query, err)
	}
	return value
}

// queryString is the one string a query returns.
func queryString(t testing.TB, database *sql.DB, query string, args ...any) string {
	t.Helper()
	var value string
	if err := database.QueryRow(query, args...).Scan(&value); err != nil {
		t.Fatalf("query %q: %v", query, err)
	}
	return value
}
