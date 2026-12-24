package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"testing"
	"time"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

// Only SQLite failing to do the work is a store outage. A daemon that is
// stopping does not take its own cancellation for one, and a broken constraint
// is an answer, also under its extended code.
func TestOnlyWorkThatSQLiteCouldNotDoIsALocalFailure(t *testing.T) {
	connection, err := OpenConnection(t.TempDir() + "/failures.db")
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close()
	run := func(ctx context.Context, query string) error {
		var count int
		return connection.conn.QueryRowContext(ctx, query).Scan(&count)
	}
	if _, err := connection.Exec(`CREATE TABLE full (id INTEGER PRIMARY KEY, body BLOB); INSERT INTO full(id) VALUES (1);
		CREATE TRIGGER refuse BEFORE DELETE ON full BEGIN SELECT RAISE(ABORT, 'refused'); END; PRAGMA max_page_count = 4;`); err != nil {
		t.Fatal(err)
	}
	for _, failure := range []struct {
		query string
		code  int
		local bool
	}{
		{"SELECT count(*) FROM missing", sqlite3.SQLITE_ERROR, true},
		{"INSERT INTO full(body) VALUES (zeroblob(1000000)) RETURNING id", sqlite3.SQLITE_FULL, true},
		{"INSERT INTO full(id) VALUES (1) RETURNING id", sqlite3.SQLITE_CONSTRAINT_PRIMARYKEY, false},
		{"DELETE FROM full RETURNING id", sqlite3.SQLITE_CONSTRAINT_TRIGGER, false},
	} {
		err := run(t.Context(), failure.query)
		var code *sqlite.Error
		if !errors.As(err, &code) || code.Code() != failure.code || IsLocalFailure(err) != failure.local {
			t.Errorf("%s = %v; local failure = %v, want code %d and %v", failure.query, err, IsLocalFailure(err), failure.code, failure.local)
		}
	}
	if err := run(t.Context(), "SELECT id FROM full WHERE id = 2"); !errors.Is(err, sql.ErrNoRows) || IsLocalFailure(err) {
		t.Errorf("a missing row = %v, want no local failure", err)
	}

	const endless = "WITH RECURSIVE n(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM n) SELECT count(*) FROM n"
	stopped, stop := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer stop()
	if err := run(stopped, endless); err == nil || IsLocalFailure(err) {
		t.Errorf("a read that was stopped while it ran = %v, want no local failure", err)
	}
	if err := run(stopped, endless); !errors.Is(err, context.DeadlineExceeded) || IsLocalFailure(err) {
		t.Errorf("a read that was stopped before it ran = %v, want no local failure", err)
	}
	if err := fmt.Errorf("%w: %w", context.Canceled, run(t.Context(), "SELECT count(*) FROM missing")); IsLocalFailure(err) {
		t.Errorf("a failure of cancelled work = %v, want no local failure", err)
	}
}
