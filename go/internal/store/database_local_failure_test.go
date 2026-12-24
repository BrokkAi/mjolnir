package store

import (
	"context"
	"errors"
	"testing"
	"time"
)

// A read that its caller stopped is no store outage, so a daemon that is
// stopping does not take its own cancellation for one.
func TestAnInterruptedReadIsNoLocalFailure(t *testing.T) {
	connection, err := OpenConnection(t.TempDir() + "/interrupted.db")
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close()
	read := func(ctx context.Context, query string) (err error) {
		defer markLocalFailure(&err)
		var count int
		return connection.conn.QueryRowContext(ctx, query).Scan(&count)
	}
	if err := read(t.Context(), "SELECT count(*) FROM missing"); !IsLocalFailure(err) {
		t.Fatalf("a read that SQLite could not do = %v, want a local failure", err)
	}
	const endless = "WITH RECURSIVE n(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM n) SELECT count(*) FROM n"
	stopped, stop := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer stop()
	if err := read(stopped, endless); err == nil || IsLocalFailure(err) {
		t.Fatalf("a read that was stopped while it ran = %v, want no local failure", err)
	}
	if err := read(stopped, endless); !errors.Is(err, context.DeadlineExceeded) || IsLocalFailure(err) {
		t.Fatalf("a read that was stopped before it ran = %v, want no local failure", err)
	}
}
