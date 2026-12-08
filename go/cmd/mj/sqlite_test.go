// SQLite access of the integration tests: Rust opens the store with
// rusqlite; here it is database/sql over the driver the store itself uses.

package main

import (
	"database/sql"
	"testing"

	_ "modernc.org/sqlite"
)

// openSQLite opens the SQLite database at path on a single connection, so
// that pragmas and open transactions of one test step reach the next.
func openSQLite(t testing.TB, path string) *sql.DB {
	t.Helper()
	database, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("open %s: %v", path, err)
	}
	database.SetMaxOpenConns(1)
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
