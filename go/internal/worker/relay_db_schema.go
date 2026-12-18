// Port of mj-worker/src/relay/db/schema.rs.
//
// The relay database's connection settings and tables.

package worker

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	_ "modernc.org/sqlite"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// relayDBConnection is one pinned connection to the relay database: the
// exclusive locking mode and WAL belong to the connection, so every
// statement runs on it (rusqlite's Connection).
type relayDBConnection struct {
	db   *sql.DB
	conn *sql.Conn
}

// relayDBExecer is what runs statements: a connection or a transaction.
type relayDBExecer interface {
	Exec(query string, args ...any) (sql.Result, error)
	Query(query string, args ...any) (*sql.Rows, error)
	QueryRow(query string, args ...any) *sql.Row
}

func (c *relayDBConnection) Exec(query string, args ...any) (sql.Result, error) {
	return c.conn.ExecContext(context.Background(), query, args...)
}

func (c *relayDBConnection) Query(query string, args ...any) (*sql.Rows, error) {
	return c.conn.QueryContext(context.Background(), query, args...)
}

func (c *relayDBConnection) QueryRow(query string, args ...any) *sql.Row {
	return c.conn.QueryRowContext(context.Background(), query, args...)
}

// begin starts a transaction. Every connection is opened with
// modernc.org/sqlite's `_txlock=immediate`, under which a transaction begun
// read-only still issues a plain BEGIN: immediate is rusqlite's
// TransactionBehavior::Immediate, and the deferred one its default.
func (c *relayDBConnection) begin(immediate bool) (*sql.Tx, error) {
	return c.conn.BeginTx(context.Background(), &sql.TxOptions{ReadOnly: !immediate})
}

func (c *relayDBConnection) Close() error {
	return errors.Join(c.conn.Close(), c.db.Close())
}

// relayDBOpenConnection establishes exclusive WAL before issuing any other
// SQL statement.
func relayDBOpenConnection(root string) (*relayDBConnection, error) {
	return relayDBOpenConnectionAt(filepath.Join(root, core.RelayDBFile))
}

// relayDBOpenConnectionAt establishes exclusive WAL on an explicit database
// path (live or staged).
func relayDBOpenConnectionAt(path string) (*relayDBConnection, error) {
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	if runtime.GOOS != "windows" {
		if err := file.Chmod(0o600); err != nil {
			file.Close() //nolint:errcheck // already failing; the earlier error is reported
			return nil, err
		}
	}
	file.Close() //nolint:errcheck // opened only to create and chmod the file; nothing is written
	// Rust's bundled SQLite enforces foreign keys on every connection; the
	// option sets the flag when the connection opens, which reads no file.
	db, err := sql.Open("sqlite", core.SQLiteFileURI(path, "mode=rwc&_txlock=immediate&_pragma=foreign_keys(1)"))
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	pinned, err := db.Conn(context.Background())
	if err != nil {
		db.Close()
		return nil, err
	}
	conn := &relayDBConnection{db: db, conn: pinned}
	fail := func(err error) (*relayDBConnection, error) {
		conn.Close()
		return nil, err
	}
	if _, err := conn.Exec("PRAGMA locking_mode = EXCLUSIVE;"); err != nil {
		return fail(err)
	}
	var journalMode string
	if err := conn.QueryRow("PRAGMA journal_mode = WAL").Scan(&journalMode); err != nil {
		return fail(err)
	}
	if !strings.EqualFold(journalMode, "wal") {
		return fail(fmt.Errorf("relay database did not enter WAL mode: %s", journalMode))
	}
	if _, err := conn.Exec("PRAGMA synchronous = FULL; PRAGMA wal_autocheckpoint = 1000; PRAGMA busy_timeout = 0;"); err != nil {
		return fail(err)
	}
	return conn, nil
}

// relayDBOpenInspection opens the database file at path for an inspection:
// one connection, with only the options in query (the modes `mode=rwc` and
// `mode=ro&immutable=1`) and none of the relay's own settings.
func relayDBOpenInspection(path string, query string) (*relayDBConnection, error) {
	db, err := sql.Open("sqlite", core.SQLiteFileURI(path, query))
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	pinned, err := db.Conn(context.Background())
	if err != nil {
		db.Close()
		return nil, err
	}
	return &relayDBConnection{db: db, conn: pinned}, nil
}

// The additive table is empty for relays created before message ratings.
// Current writers install it on open. Inspection of old files is read-only.
const relayDBRatingsSchema = `CREATE TABLE IF NOT EXISTS message_ratings (
	message_id TEXT PRIMARY KEY, pending_json TEXT, published_json TEXT
);`

func relayDBCreateSchema(conn relayDBExecer) error {
	_, err := conn.Exec(`
        CREATE TABLE meta (
            id INTEGER PRIMARY KEY CHECK (id = 1),
            schema_version INTEGER NOT NULL,
            migration_state TEXT NOT NULL,
            import_source_digest TEXT,
            store_id TEXT,
            session_id TEXT NOT NULL,
            latest_ordinal INTEGER NOT NULL,
            latest_digest TEXT NOT NULL,
            acknowledged_through INTEGER NOT NULL,
            acknowledged_digest TEXT NOT NULL,
            recovery_floor_ordinal INTEGER NOT NULL,
            recovery_floor_digest TEXT NOT NULL
        );
        CREATE TABLE state_parts (part TEXT PRIMARY KEY, payload_json TEXT NOT NULL);
        CREATE TABLE commands (command_id TEXT PRIMARY KEY, handled_json TEXT, dispatch_json TEXT);
        CREATE TABLE mailbox_delivered (event_key TEXT PRIMARY KEY, delivered_ordinal INTEGER NOT NULL);
        CREATE INDEX idx_mailbox_delivered_ord ON mailbox_delivered(delivered_ordinal);
        CREATE TABLE elicitations (elicitation_id TEXT PRIMARY KEY, request_json TEXT);
        CREATE TABLE native_agents (agent_id TEXT PRIMARY KEY, agent_json TEXT, replay_json TEXT);
        ` + relayDBRatingsSchema + `
        CREATE TABLE outbox_events (
            ordinal INTEGER PRIMARY KEY, format INTEGER NOT NULL,
            previous_digest TEXT NOT NULL, digest TEXT NOT NULL,
            recorded_at_ms INTEGER NOT NULL, command_id TEXT, payload BLOB NOT NULL
        );
        PRAGMA user_version = 1;
    `)
	return err
}
