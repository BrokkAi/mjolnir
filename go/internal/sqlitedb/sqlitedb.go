// Package sqlitedb opens SQLite files on one connection.
//
// Mjolnir reads SQLite files that belong to something else: a harness's own
// history, and the store of an installation from before PostgreSQL. A
// *sql.DB is a pool, while pragmas, the busy timeout and an open transaction
// belong to one connection, so this wraps a pinned *sql.Conn.
package sqlitedb

import (
	"context"
	"database/sql"
	"errors"

	// The pure-Go SQLite driver, registered as "sqlite".
	_ "modernc.org/sqlite"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// Connection is one SQLite connection, rusqlite's Connection. Its methods
// have the shape of *sql.DB's, without contexts, and all run on the same
// underlying connection.
type Connection struct {
	db   *sql.DB
	conn *sql.Conn
	// immediate is rusqlite's transaction behaviour for Begin: true for
	// TransactionBehavior::Immediate, false for the Deferred default.
	immediate bool
}

// Transaction is rusqlite's Transaction. Dropping a Rust transaction rolls
// it back; Go callers defer Rollback, which does nothing after Commit.
type Transaction struct {
	*sql.Tx
}

// Queryer is what a function that takes Rust's `&Connection` needs when it
// only runs statements: *Connection and *Transaction both provide it.
type Queryer interface {
	Exec(query string, args ...any) (sql.Result, error)
	Query(query string, args ...any) (*sql.Rows, error)
	QueryRow(query string, args ...any) *sql.Row
	Prepare(query string) (*sql.Stmt, error)
}

// TransactionBehavior is rusqlite's TransactionBehavior: how a transaction
// begins.
type TransactionBehavior int

const (
	// TransactionDeferred begins with a plain BEGIN, SQLite's default.
	TransactionDeferred TransactionBehavior = iota
	// TransactionImmediate begins with BEGIN IMMEDIATE, taking the write
	// lock at once, where the busy handler applies.
	TransactionImmediate
)

// Open is rusqlite's Connection::open: path read-write, created
// when missing, with the defaults of Rust's bundled SQLite (deferred
// transactions, no busy timeout, foreign keys enforced).
func Open(path string) (*Connection, error) {
	return openConnectionWith(path, "mode=rwc")
}

// OpenReadOnly is rusqlite's Connection::open_with_flags with
// SQLITE_OPEN_READ_ONLY: an existing database, never written or created.
func OpenReadOnly(path string) (*Connection, error) {
	return openConnectionWith(path, "mode=ro")
}

// OpenReadWrite is rusqlite's Connection::open_with_flags with
// SQLITE_OPEN_READ_WRITE and no SQLITE_OPEN_CREATE: an existing database.
func OpenReadWrite(path string) (*Connection, error) {
	return openConnectionWith(path, "mode=rw")
}

// openConnectionWith opens path on one pinned connection. query holds
// SQLite URI parameters (mode=ro, mode=rwc). Every connection is opened with
// modernc.org/sqlite's `_txlock=immediate`, under which a transaction begun
// with sql.TxOptions{ReadOnly: true} still issues a plain BEGIN, so Begin
// and BeginWith choose the behaviour per transaction as rusqlite does. Every
// connection enforces foreign keys from the start: Rust's bundled SQLite is
// compiled with SQLITE_DEFAULT_FOREIGN_KEYS=1 (libsqlite3-sys 0.40.0
// build.rs:171), so every rusqlite connection does.
func openConnectionWith(path string, query string) (*Connection, error) {
	db, err := sql.Open("sqlite", core.SQLiteFileURI(path, query+"&_txlock=immediate&_pragma=foreign_keys(1)"))
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	conn, err := db.Conn(context.Background())
	if err != nil {
		db.Close()
		return nil, err
	}
	return &Connection{db: db, conn: conn}, nil
}

// Exec runs one or more statements without results: rusqlite's execute and
// execute_batch.
func (c *Connection) Exec(query string, args ...any) (sql.Result, error) {
	return c.conn.ExecContext(context.Background(), query, args...)
}

// Query runs a statement returning rows.
func (c *Connection) Query(query string, args ...any) (*sql.Rows, error) {
	return c.conn.QueryContext(context.Background(), query, args...)
}

// QueryRow runs a statement returning at most one row: rusqlite's
// query_row, whose missing row is sql.ErrNoRows from Scan.
func (c *Connection) QueryRow(query string, args ...any) *sql.Row {
	return c.conn.QueryRowContext(context.Background(), query, args...)
}

// Prepare compiles a statement on this connection.
func (c *Connection) Prepare(query string) (*sql.Stmt, error) {
	return c.conn.PrepareContext(context.Background(), query)
}

// Begin starts a transaction with the connection's behaviour: rusqlite's
// transaction and unchecked_transaction.
func (c *Connection) Begin() (*Transaction, error) {
	behavior := TransactionDeferred
	if c.immediate {
		behavior = TransactionImmediate
	}
	return c.BeginWith(behavior)
}

// BeginWith starts a transaction with behavior: rusqlite's
// transaction_with_behavior.
func (c *Connection) BeginWith(behavior TransactionBehavior) (*Transaction, error) {
	transaction, err := c.conn.BeginTx(context.Background(), &sql.TxOptions{ReadOnly: behavior == TransactionDeferred})
	if err != nil {
		return nil, err
	}
	return &Transaction{Tx: transaction}, nil
}

// SetTransactionBehavior is rusqlite's set_transaction_behavior: the
// behaviour of later Begin calls.
func (c *Connection) SetTransactionBehavior(behavior TransactionBehavior) {
	c.immediate = behavior == TransactionImmediate
}

// Raw runs f with the driver's connection, for modernc.org/sqlite features
// database/sql does not expose.
func (c *Connection) Raw(f func(driverConn any) error) error {
	return c.conn.Raw(f)
}

// Close closes the connection. Every transaction and result set begun on it
// must be finished first.
func (c *Connection) Close() error {
	return errors.Join(c.conn.Close(), c.db.Close())
}
