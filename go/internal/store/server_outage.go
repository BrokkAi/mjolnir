// What the store does while its PostgreSQL server is away.
//
// A server that restarts is back in moments, but every connection to it ends.
// A commit whose answer was on the way then may or may not have happened, and
// only the server knows, so it is asked once it is back.

package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// longestOutage is how long a write waits for a server that does not answer.
// PostgreSQL's own pg_ctl waits as long for one to stop or to start.
const longestOutage = time.Minute

// serverAway reports whether err says that the server is gone, stopping or
// starting, rather than that it refused something.
func serverAway(err error) bool {
	var answered *pgconn.PgError
	if errors.As(err, &answered) {
		// admin_shutdown, crash_shutdown, cannot_connect_now
		return postgresErrorIs(err, "57P01", "57P02", "57P03")
	}
	return err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded)
}

// untilAnswered runs ask, and again while the server is away. One that has
// been away for longestOutage fails the writes that wait for it, and each
// later one at once, until it answers again. One that says it is starting is
// waited for: only it knows how much it has to recover.
func (d *Database) untilAnswered(ctx context.Context, ask func() error) error {
	started := time.Now()
	for wait := 20 * time.Millisecond; ; wait = min(2*wait, time.Second) {
		err := ask()
		if !serverAway(err) {
			d.away.Store(false)
			return err
		}
		if !postgresErrorIs(err, "57P03") && (d.away.Load() || time.Since(started) > longestOutage) {
			d.away.Store(true)
			return fmt.Errorf("the PostgreSQL server does not answer: %w", err)
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(wait):
		}
	}
}

// CommitUnknown is a change that may or may not be stored: the server went
// away while it committed and did not come back to say. Nothing that belongs
// to the change may be undone.
type CommitUnknown struct{ Cause error }

func (e CommitUnknown) Error() string {
	return fmt.Sprintf("the PostgreSQL server went away during a commit, so the change may or may not be stored: %v", e.Cause)
}

func (e CommitUnknown) Unwrap() error { return e.Cause }

// commitAnswered commits a transaction that has the number written, empty for
// one that wrote nothing, and finds out what became of it when the answer is
// lost.
func (d *Database) commitAnswered(transaction *sql.Tx, written string) error {
	err := transaction.Commit()
	var answered *pgconn.PgError
	switch {
	case err == nil, written == "", errors.Is(err, pgx.ErrTxCommitRollback):
		return err
	case errors.As(err, &answered) && answered.SeverityUnlocalized == "ERROR":
		// A FATAL one ended the connection, perhaps after the commit.
		return err
	}
	stored, unknown := d.committed(context.Background(), written)
	if unknown != nil {
		return CommitUnknown{Cause: errors.Join(err, unknown)}
	}
	slog.Warn("lost the PostgreSQL connection during a commit and asked the server what became of it",
		"committed", stored, "error", err)
	if stored {
		return nil
	}
	return err
}

// committed asks whether the transaction with this number was committed. One
// that still runs belongs to the connection that was lost and cannot get its
// commit any more, so it is ended.
func (d *Database) committed(ctx context.Context, number string) (bool, error) {
	for wait := 10 * time.Millisecond; ; wait = min(2*wait, time.Second) {
		var status *string
		if err := d.untilAnswered(ctx, func() error {
			return d.pool.QueryRowContext(ctx, "SELECT pg_xact_status($1::text::xid8)", number).Scan(&status)
		}); err != nil {
			return false, err
		}
		if status == nil {
			return false, errors.New("the PostgreSQL server no longer knows the transaction")
		}
		if *status != "in progress" {
			return *status == "committed", nil
		}
		if err := d.untilAnswered(ctx, func() error {
			_, err := d.pool.ExecContext(ctx,
				"SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE backend_xid = $1::text::xid8::xid", number)
			return err
		}); err != nil {
			return false, err
		}
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-time.After(wait):
		}
	}
}
