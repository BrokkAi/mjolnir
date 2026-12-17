// Filling a new store's tables in one go.

package store

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// bulkLoad fills the tables of a store that nobody uses yet, inside one
// transaction.
type bulkLoad struct {
	ctx context.Context
	to  pgx.Tx
	// progress hears how many percent are done, about once a second.
	progress func(percent int64)
	// total is about how much there is to write, and done how much is.
	total, done int64
	reported    time.Time
	// filled is the tables' names as SQL writes them.
	filled []string
}

func quoted(name string) string { return pgx.Identifier{name}.Sanitize() }

func (l *bulkLoad) exec(query string, args ...any) error {
	_, err := l.to.Exec(l.ctx, query, args...)
	return err
}

// advance counts what was written and says now and then how far it is.
func (l *bulkLoad) advance(written int64) {
	l.done += written
	if time.Since(l.reported) < time.Second {
		return
	}
	l.reported = time.Now()
	percent := int64(0)
	if l.total > 0 {
		percent = min(100*l.done/l.total, 100)
	}
	l.progress(percent)
}

// takeDown drops what a bulk copy does without, empties the tables, and
// returns the statements that put everything back (restore).
//
// Indexes and foreign keys are made after the rows, which is several times
// faster than keeping them up to date row by row, and no trigger may see a
// copied row as a change.
func (l *bulkLoad) takeDown(tables []string) (restore []string, err error) {
	rows, err := l.to.Query(l.ctx, `
		SELECT format('ALTER TABLE %s DROP CONSTRAINT %I', conrelid::regclass, conname),
			format('ALTER TABLE %s ADD CONSTRAINT %I %s', conrelid::regclass, conname, pg_get_constraintdef(oid)), 1
		FROM pg_constraint WHERE connamespace = current_schema()::regnamespace AND contype = 'f'
		UNION ALL
		SELECT format('DROP INDEX %s', i.indexrelid::regclass), pg_get_indexdef(i.indexrelid), 0
		FROM pg_index i JOIN pg_class t ON t.oid = i.indrelid
		WHERE t.relnamespace = current_schema()::regnamespace AND t.relname NOT LIKE 'mj\_%'
			AND NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conindid = i.indexrelid)
		ORDER BY 3, 2`)
	if err != nil {
		return nil, err
	}
	var drop []string
	for rows.Next() {
		var down, up string
		var order int
		if err := rows.Scan(&down, &up, &order); err != nil {
			rows.Close()
			return nil, err
		}
		drop, restore = append(drop, down), append(restore, up)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// A foreign key may rest on an index, so the keys go first. They are last
	// in the list, as they come back.
	slices.Reverse(drop)
	for _, statement := range drop {
		if err := l.exec(statement); err != nil {
			return nil, err
		}
	}
	for _, table := range tables {
		l.filled = append(l.filled, quoted(table))
		if err := l.exec("ALTER TABLE " + quoted(table) + " DISABLE TRIGGER USER"); err != nil {
			return nil, err
		}
		restore = append(restore, "ALTER TABLE "+quoted(table)+" ENABLE TRIGGER USER")
	}
	return restore, l.exec("TRUNCATE " + strings.Join(l.filled, ", "))
}

func (l *bulkLoad) restore(statements []string) error {
	for _, statement := range statements {
		if err := l.exec(statement); err != nil {
			return fmt.Errorf("finish the new store's tables: %s: %w", statement, err)
		}
	}
	return nil
}

// analyze gathers statistics on the filled tables, of which the planner knows
// nothing until then. The transaction has committed.
func (l *bulkLoad) analyze(connection *pgx.Conn) {
	if _, err := connection.Exec(l.ctx, "ANALYZE "+strings.Join(l.filled, ", ")); err != nil {
		slog.Warn("could not gather statistics on the filled store; PostgreSQL does it by itself later", "error", err)
	}
}
