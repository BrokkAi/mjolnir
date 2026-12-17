// The connections the store's functions run on.
//
// A statement run on a Connection while a transaction is open on it runs
// inside that transaction, so a writer's Connection is one PostgreSQL
// connection taken out of the pool. A reader needs no such thing between
// transactions, and its statements go to whichever connection is free.

package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
)

// statements is what runs a statement: a pool, a connection taken out of it,
// and a transaction.
type statements interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
	PrepareContext(ctx context.Context, query string) (*sql.Stmt, error)
}

// Connection runs statements on one store. Use it from one goroutine.
type Connection struct {
	database *Database
	// pinned is the connection a writer took out of the pool; nil for a
	// reader.
	pinned *sql.Conn
	// open is the transaction in progress, nil outside one.
	open *Transaction
	// held keeps daemons off the store while the connection is open; usually
	// nil.
	held *leadership
}

// Transaction is one transaction. Callers defer Rollback, which does nothing
// after Commit.
//
// After a statement fails, PostgreSQL refuses every later one in the same
// transaction. Code that expects a statement to fail runs it in a Savepoint.
type Transaction struct {
	*sql.Tx
	connection *Connection
	// snapshot is a transaction that only reads.
	snapshot bool
	// operation is the writer job the transaction belongs to: the one in
	// progress on its store when it began, or nil.
	operation *writerOperation
}

// Exec runs one or more statements without results. Several statements at
// once take no arguments.
func (t *Transaction) Exec(query string, args ...any) (sql.Result, error) {
	return execStatements(context.Background(), t.Tx, query, args)
}

// ExecContext is Exec, cancelled with ctx.
func (t *Transaction) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	return execStatements(ctx, t.Tx, query, args)
}

// Savepoint runs work, and undoes what it wrote when it fails, leaving the
// transaction usable.
func (t *Transaction) Savepoint(work func() error) error {
	if _, err := t.Exec("SAVEPOINT mj_savepoint"); err != nil {
		return err
	}
	if err := work(); err != nil {
		if _, undo := t.Exec("ROLLBACK TO SAVEPOINT mj_savepoint; RELEASE SAVEPOINT mj_savepoint"); undo != nil {
			return errors.Join(err, undo)
		}
		return err
	}
	_, err := t.Exec("RELEASE SAVEPOINT mj_savepoint")
	return err
}

// Commit commits the transaction. Inside a writer job it first checks the
// state the job would publish, and rolls back when that state is invalid.
func (t *Transaction) Commit() error {
	defer t.ended()
	return t.connection.commitChecked(t)
}

// Rollback undoes the transaction; after Commit it does nothing.
func (t *Transaction) Rollback() error {
	defer t.ended()
	return t.Tx.Rollback()
}

func (t *Transaction) ended() {
	if t.connection.open == t {
		t.connection.open = nil
	}
}

// Queryer is what a function needs that only runs statements: *Connection,
// *Transaction and the store's readers all provide it.
type Queryer interface {
	Exec(query string, args ...any) (sql.Result, error)
	Query(query string, args ...any) (*sql.Rows, error)
	QueryRow(query string, args ...any) *sql.Row
	Prepare(query string) (*sql.Stmt, error)
}

// WithContext binds statements in this transaction to ctx.
// Prepared statements must still be executed with a context.
func (t *Transaction) WithContext(ctx context.Context) Queryer {
	return contextQueryer{transaction: t, ctx: ctx}
}

type contextQueryer struct {
	transaction *Transaction
	ctx         context.Context
}

func (q contextQueryer) Exec(query string, args ...any) (sql.Result, error) {
	return q.transaction.ExecContext(q.ctx, query, args...)
}
func (q contextQueryer) Query(query string, args ...any) (*sql.Rows, error) {
	return q.transaction.QueryContext(q.ctx, query, args...)
}
func (q contextQueryer) QueryRow(query string, args ...any) *sql.Row {
	return q.transaction.QueryRowContext(q.ctx, query, args...)
}
func (q contextQueryer) Prepare(query string) (*sql.Stmt, error) {
	return q.transaction.PrepareContext(q.ctx, query)
}
func (q contextQueryer) ExecContext(_ context.Context, query string, args ...any) (sql.Result, error) {
	return q.Exec(query, args...)
}
func (q contextQueryer) QueryContext(_ context.Context, query string, args ...any) (*sql.Rows, error) {
	return q.Query(query, args...)
}
func (q contextQueryer) QueryRowContext(_ context.Context, query string, args ...any) *sql.Row {
	return q.QueryRow(query, args...)
}
func (q contextQueryer) PrepareContext(_ context.Context, query string) (*sql.Stmt, error) {
	return q.Prepare(query)
}

// execStatements runs a script through the simple protocol, the one that
// takes several statements, and a statement with arguments as usual.
func execStatements(ctx context.Context, on statements, query string, args []any) (sql.Result, error) {
	if len(args) == 0 {
		return on.ExecContext(ctx, query, pgx.QueryExecModeSimpleProtocol)
	}
	return on.ExecContext(ctx, query, args...)
}

// current is where the next statement runs.
func (c *Connection) current() statements {
	switch {
	case c.open != nil:
		return c.open.Tx
	case c.pinned != nil:
		return c.pinned
	}
	return c.database.readers
}

// Exec runs one or more statements without results. Outside a transaction a
// writer begins one for them, so that its Commit can check them.
func (c *Connection) Exec(query string, args ...any) (sql.Result, error) {
	if c.open != nil || c.pinned == nil {
		return execStatements(context.Background(), c.current(), query, args)
	}
	transaction, err := c.Begin()
	if err != nil {
		return nil, err
	}
	defer transaction.Rollback()
	result, err := transaction.Exec(query, args...)
	if err != nil {
		return nil, err
	}
	if err := transaction.Commit(); err != nil {
		return nil, err
	}
	return result, nil
}

// Query runs a statement returning rows. On a writer or in a transaction,
// finish with them before running another statement: one connection carries
// one result at a time.
func (c *Connection) Query(query string, args ...any) (*sql.Rows, error) {
	return c.current().QueryContext(context.Background(), query, args...)
}

// QueryRow runs a statement returning at most one row; Scan reports a missing
// one as sql.ErrNoRows.
func (c *Connection) QueryRow(query string, args ...any) *sql.Row {
	return c.current().QueryRowContext(context.Background(), query, args...)
}

// Prepare compiles a statement.
func (c *Connection) Prepare(query string) (*sql.Stmt, error) {
	return c.current().PrepareContext(context.Background(), query)
}

// Begin starts a transaction. A writer's is the only one writing the store
// until it ends, in this process or any other, so what it reads cannot change
// before it writes. A reader's is a snapshot.
func (c *Connection) Begin() (*Transaction, error) {
	if c.pinned == nil {
		return c.BeginSnapshot()
	}
	// Each statement sees what is committed when it starts. Taking a snapshot
	// first would freeze the store as it was before the wait for the lock.
	begun, err := c.pinned.BeginTx(context.Background(), &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return nil, err
	}
	var epoch *int64
	if leader := c.database.leader; leader != nil {
		epoch = &leader.epoch
	}
	if _, err := begun.Exec("SELECT mj_begin_write($1, $2)", c.database.writeLock, epoch); err != nil {
		return nil, errors.Join(fmt.Errorf("start writing the store: %w", err), begun.Rollback())
	}
	c.open = &Transaction{Tx: begun, connection: c, operation: c.writerOperation()}
	return c.open, nil
}

// BeginSnapshot starts a transaction that reads the store as it is now,
// whatever others commit meanwhile. The server refuses writes in it.
func (c *Connection) BeginSnapshot() (*Transaction, error) {
	options := &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true}
	var begun *sql.Tx
	var err error
	if c.pinned != nil {
		begun, err = c.pinned.BeginTx(context.Background(), options)
	} else {
		begun, err = c.database.readers.BeginTx(context.Background(), options)
	}
	if err != nil {
		return nil, err
	}
	c.open = &Transaction{Tx: begun, connection: c, snapshot: true}
	return c.open, nil
}

// lost reports whether the server, or the network, ended a writer's
// connection.
func (c *Connection) lost() bool {
	return c.pinned.Raw(func(connection any) error {
		if connection.(*stdlib.Conn).Conn().IsClosed() {
			return driver.ErrBadConn
		}
		return nil
	}) != nil
}

// reconnect replaces a writer's lost connection.
func (c *Connection) reconnect() error {
	_ = c.pinned.Close()
	fresh, err := c.database.newWriter()
	if err != nil {
		return err
	}
	c.pinned, c.open = fresh.pinned, nil
	return nil
}

// Close gives the connection back. A transaction still open on it is undone.
func (c *Connection) Close() error {
	var err error
	if c.open != nil {
		err = c.open.Rollback()
	}
	if c.pinned != nil {
		err = errors.Join(err, c.pinned.Close())
	}
	c.held.release()
	if c.database.single {
		err = errors.Join(err, c.database.Close())
	}
	return err
}

// reader is a Connection that may not write; the server refuses it.
type reader struct {
	*Connection
}

// Close ends the reader.
func (r *reader) Close() {
	_ = r.Connection.Close()
}
